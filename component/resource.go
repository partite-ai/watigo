//go:build (arm64 || amd64) && (darwin || linux || windows)

package component

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component/types"
	"github.com/partite-ai/watigo/internal/rt"
)

// Resources.
//
// A handle is one tape slot (see blob/src/component.rs):
//   - implemented in Go: rep | type id << 32, where rep indexes the store's
//     table of Go implementations (store.res) and the type id is the
//     resource type's, registered with the linker;
//   - implemented by a guest (slotGuest): the store's number for the type
//     << 32 | the handle's index in the blob's table of handles, or, for a
//     borrow (slotBorrow), its rep.
//
// Ownership of an own handle that a call hands Go moves to Go when Go reads
// it, which marks its slot slotTaken: a second read fails, rather than
// making a second owner. The blob lists the own handles it lifts; those Go
// hasn't read when the values go away are dropped (dropUnread).

const (
	slotGuest   = 1 << 63
	slotBorrow  = 1 << 62
	slotTypeMax = 1<<30 - 1
	// slotTaken marks an own slot Go has read: no handle is a borrow and an
	// own at once.
	slotTaken = 1<<64 - 1
)

var errTaken = errors.New("component: an own handle read twice: the first read took it")

var (
	// ErrMoved is returned for a handle that was passed to a call as an
	// own, which moved it.
	ErrMoved = errors.New("component: handle was moved into a call")
	// ErrBorrowExpired is returned for a borrowed handle used after the
	// host call it was passed to returned.
	ErrBorrowExpired = errors.New("component: borrowed handle used after its call returned")
	// ErrLent is returned for closing a Go resource, or passing it as an
	// own, while it is lent to a call as a borrow, until the call returns.
	ErrLent = errors.New("component: resource is lent to a call in progress")
)

// Dropper is implemented by Go implementations of resources that need to
// know when the resource is dropped.
type Dropper interface{ Drop() }

// goResources are the resource types implemented in Go, by id. Like Go
// types, they live as long as the program.
var goResources struct {
	mu   sync.RWMutex
	byID []*types.Resource // [0] is unused
	ids  map[*types.Resource]uint32
	// published is byID as of the last registration, for goType to read
	// without the lock. Entries are only ever appended.
	published atomic.Pointer[[]*types.Resource]
}

// goID is r's id as a type implemented in Go, registering it.
func goID(r *types.Resource) (uint32, error) {
	if r == nil {
		return 0, errors.New("component: nil resource type")
	}
	goResources.mu.RLock()
	id := goResources.ids[r]
	goResources.mu.RUnlock()
	if id != 0 {
		return id, nil
	}
	goResources.mu.Lock()
	defer goResources.mu.Unlock()
	if id := goResources.ids[r]; id != 0 {
		return id, nil
	}
	n := len(goResources.byID)
	if n == 0 {
		n = 1
		goResources.byID = append(goResources.byID, nil)
		goResources.ids = map[*types.Resource]uint32{}
	}
	if n > slotTypeMax {
		return 0, errors.New("component: too many resource types")
	}
	goResources.byID = append(goResources.byID, r)
	goResources.ids[r] = uint32(n)
	byID := goResources.byID
	goResources.published.Store(&byID)
	return uint32(n), nil
}

// goType is the type implemented in Go with id.
func goType(id uint32) (*types.Resource, error) {
	if p := goResources.published.Load(); p != nil && id != 0 && int(id) < len(*p) {
		return (*p)[id], nil
	}
	return nil, fmt.Errorf("component: unknown resource type id %d", id)
}

// DefineResource defines resource t, implemented in Go, as t.Name in
// instance iface (the root if empty). When a guest drops a handle to one,
// its implementation's Drop method runs, if it has one.
func (l *Linker) DefineResource(iface string, t *types.Resource) error {
	id, err := goID(t)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ptr == 0 {
		return watigo.ErrClosed
	}
	th := rt.AcquireThread()
	defer rt.ReleaseThread(th)
	out := th.Out()
	if th.Call4(rt.Sym.LinkerResource, l.ptr, th.NativeStrs(iface, t.Name), uintptr(id), out.Addr()) == 0 {
		return rt.TakeError(th, out[0])
	}
	if l.resources == nil {
		l.resources = map[string]*types.Resource{}
	}
	l.resources[iface+"\x00"+t.Name] = t
	return nil
}

// Resource returns the type of resource name that the component exports in
// interface iface (the root if empty). If the component implements it,
// every instance of p implements it, each on its own: wasmtime checks that
// a handle goes back to the instance it came from. Handles from p's
// instances have this type. If the component re-exports a resource Go
// implements, it is the Go type.
func (p *InstancePre) Resource(iface, name string) (*types.Resource, error) {
	key := iface + "\x00" + name
	if r, ok := p.resources.Load(key); ok {
		return r.(*types.Resource), nil
	}
	if !p.retain() {
		return nil, watigo.ErrClosed
	}
	defer p.release()
	t := rt.AcquireThread()
	defer rt.ReleaseThread(t)
	out := t.Out()
	switch t.Call3(rt.Sym.PreResource, p.ptr, t.NativeStrs(iface, name), out.Addr()) {
	case 0:
		return nil, fmt.Errorf("component: no exported resource %q", qualified(iface, name))
	case 2: // a re-exported import
		imp := string(rt.Bytes(t, rt.Sym.CBytesFree, out[0], out[1]))
		r := p.imported[imp]
		if r == nil {
			return nil, fmt.Errorf("component: exported resource %q is an import the linker doesn't define", qualified(iface, name))
		}
		p.resources.Store(key, r)
		return r, nil
	}
	r, _ := p.resources.LoadOrStore(key, &types.Resource{Name: name})
	return r.(*types.Resource), nil
}

// resource is p's type of exported resource iface#name, which it exports.
func (p *InstancePre) resource(iface, name string) *types.Resource {
	r, _ := p.resources.LoadOrStore(iface+"\x00"+name, &types.Resource{Name: name})
	return r.(*types.Resource)
}

// Resource returns the type of resource name exported by interface iface
// (the root if empty) of the instance: the InstancePre's for a resource
// the component implements, or the Go type it re-exports.
func (i *Instance) Resource(iface, name string) (*types.Resource, error) {
	s := i.store
	if s.Ptr == 0 {
		return nil, watigo.ErrClosed
	}
	var k int64
	s.With(func(t *rt.Thread) {
		k = int64(t.Call3(rt.Sym.CInstanceResource, s.Ptr, i.ptr, t.NativeStrs(iface, name)))
	})
	switch {
	case k < 0:
		return nil, fmt.Errorf("component: no exported resource %q", qualified(iface, name))
	case k>>32 != 0: // implemented in Go
		return goType(uint32(k))
	}
	g := s.guestAt(uint32(k))
	if g.typ == nil {
		g.typ, g.inst = i.pre.resource(iface, name), i
	}
	return g.typ, nil
}

// guestType is a store's guest resource type: the instance implementing
// it, and its type, the InstancePre's for the export.
type guestType struct {
	typ  *types.Resource
	inst *Instance
}

func (s *store) guestAt(k uint32) *guestType {
	for len(s.guest) <= int(k) {
		s.guest = append(s.guest, guestType{})
	}
	return &s.guest[k]
}

// guestType is the type the blob numbers k in s, of a handle inst returned
// (nil if unknown). A guest handle only ever comes from the exports of the
// instance that implements its type: guests can only import resources Go
// implements.
func (s *store) guestType(k uint32, inst *Instance) *guestType {
	g := s.guestAt(k)
	if g.typ != nil || inst == nil {
		if g.typ == nil {
			g.typ = &types.Resource{} // unknown, as yet
		}
		return g
	}
	g.inst = inst
	var name []byte
	s.With(func(t *rt.Thread) {
		out := t.Out()
		if t.Call5(rt.Sym.CInstanceResourceName, s.Ptr, inst.pre.ptr, inst.ptr, uintptr(k), out.Addr()) != 0 {
			name = rt.Bytes(t, rt.Sym.CBytesFree, out[0], out[1])
		}
	})
	if iface, res, ok := strings.Cut(string(name), "\x00"); ok {
		g.typ = inst.pre.resource(iface, res)
	} else {
		g.typ = &types.Resource{}
	}
	return g
}

// Handle is one resource: implemented in Go (backed by a Go value) or by a
// component instance, and owned or borrowed.
//
// A Handle is a small value. Its copies are the same handle and share its
// state: closing or moving one closes or moves them all. == reports whether
// two are the same handle. The zero Handle is no handle.
type Handle struct{ p *handle }

// handle is a Handle's state.
type handle struct {
	typ   *types.Resource
	impl  any       // implemented in Go
	inst  *Instance // implemented by a guest
	store *store    // nil for a Go implementation not yet passed to a store
	slot  uint64    // valid with store
	state handleState
	scope *borrowScope // borrowed: the host call it was passed to
}

type handleState uint8

const (
	handleOwned handleState = iota
	handleBorrowed
	handleMoved
	handleClosed
)

// borrowScope is a host call borrowed handles were passed to.
type borrowScope struct{ done bool }

// NewResource creates a resource of type t, implemented in Go by impl, and
// owned by the caller. It is bound to a store when first passed into a
// call.
func NewResource(t *types.Resource, impl any) Handle {
	return Handle{&handle{typ: t, impl: impl}}
}

// IsZero reports whether h is the zero Handle: no handle.
func (h Handle) IsZero() bool { return h.p == nil }

// Type is the handle's resource type.
func (h Handle) Type() *types.Resource {
	if h.p == nil {
		return nil
	}
	return h.p.typ
}

// Impl is the Go value implementing the resource, or nil if a component
// implements it.
func (h Handle) Impl() any {
	if h.p == nil {
		return nil
	}
	return h.p.impl
}

// Instance is the instance implementing the resource, or nil if Go
// implements it.
func (h Handle) Instance() *Instance {
	if h.p == nil {
		return nil
	}
	return h.p.inst
}

// Borrowed reports whether the handle is a borrow.
func (h Handle) Borrowed() bool { return h.p != nil && h.p.state == handleBorrowed }

func (h *handle) guest() bool { return h.slot&slotGuest != 0 }

func (h *handle) check() error {
	switch h.state {
	case handleMoved:
		return ErrMoved
	case handleClosed:
		return watigo.ErrClosed
	case handleBorrowed:
		if h.scope.done {
			return ErrBorrowExpired
		}
	}
	if h.store != nil && h.store.Ptr == 0 {
		return watigo.ErrClosed
	}
	return nil
}

// Close drops an owned handle: a Go implementation's Drop method runs, or,
// for a guest's, the guest's destructor, under ctx. Closing a borrow ends
// it. Closing a closed handle does nothing. A Go implementation lent to a
// call in progress, as a borrow, can't be closed until the call returns
// (ErrLent). Closing the zero Handle does nothing.
func (h Handle) Close(ctx context.Context) error {
	if h.p == nil {
		return nil
	}
	return h.p.close(ctx)
}

func (h *handle) close(ctx context.Context) error {
	if h.state == handleClosed {
		return nil
	}
	if err := h.check(); err != nil && err != ErrBorrowExpired {
		return err
	}
	if h.state == handleBorrowed {
		h.state = handleClosed
		return nil
	}
	s := h.store
	if !h.guest() {
		if s != nil {
			if s.res[uint32(h.slot)].lends != 0 {
				return ErrLent
			}
			s.freeRep(uint32(h.slot))
		}
		h.state = handleClosed
		dropImpl(h.impl)
		return nil
	}
	t, err := s.Enter(ctx)
	if err != nil {
		return err // still open
	}
	h.state = handleClosed
	return s.Leave(t, s.Result(t, t.Call2(rt.Sym.StoreResourceDrop, s.Ptr, uintptr(h.slot))))
}

func dropImpl(impl any) {
	if d, ok := impl.(Dropper); ok {
		d.Drop()
	}
}

// goRes is an entry in a store's table of Go implementations: a resource the
// store's guests own or borrow, or that Go has passed to them.
type goRes struct {
	impl  any
	owner *handle // Go's owned handle, if Go owns it
	live  bool
	lends int32 // calls in progress it is lent to as a borrow (lend)
}

func (s *store) newRep(h *handle) (uint32, error) {
	var rep uint32
	if n := len(s.resFree); n > 0 {
		rep = s.resFree[n-1]
		s.resFree = s.resFree[:n-1]
	} else {
		if len(s.res) > 1<<32-1 {
			return 0, errors.New("component: too many resources")
		}
		rep = uint32(len(s.res))
		s.res = append(s.res, goRes{})
	}
	s.res[rep] = goRes{impl: h.impl, owner: h, live: true}
	return rep, nil
}

func (s *store) freeRep(rep uint32) {
	if !s.res[rep].live {
		return // never on the free list twice
	}
	s.res[rep] = goRes{}
	s.resFree = append(s.resFree, rep)
}

// lowerHandle returns the slot for h, passed to s as an own (moving h) or a
// borrow.
func (s *store) lowerHandle(h *handle, own bool) (uint64, error) {
	if h == nil {
		return 0, errors.New("component: the zero Handle passed as a resource")
	}
	if err := h.check(); err != nil {
		return 0, err
	}
	if h.store != nil && h.store != s {
		return 0, errors.New("component: resource handle belongs to another store")
	}
	if own && h.state == handleBorrowed {
		return 0, errors.New("component: a borrowed handle can't be passed as an own")
	}
	if h.store == nil { // a Go implementation, new to the store
		id, err := goID(h.typ)
		if err != nil {
			return 0, err
		}
		rep, err := s.newRep(h)
		if err != nil {
			return 0, err
		}
		h.store, h.slot = s, uint64(rep)|uint64(id)<<32
	}
	if own {
		if !h.guest() && s.res[uint32(h.slot)].lends != 0 {
			return 0, ErrLent
		}
		h.state = handleMoved
		if !h.guest() {
			s.res[uint32(h.slot)].owner = nil
		}
	}
	return h.slot, nil
}

// lowerHandle is store.lowerHandle for an encoder. For an export call's
// arguments, it counts the lends of Go resources, in c.lent until the call
// returns, and keeps the own handles it moves in c.moving, to give back if
// the call never runs. (A host function's results can't hold borrows.)
func (e *encState) lowerHandle(h *handle, own bool) (uint64, error) {
	v, err := e.store.lowerHandle(h, own)
	if err != nil || e.frame == nil {
		return v, err
	}
	if own {
		e.frame.moving = append(e.frame.moving, h)
	} else if v&slotGuest == 0 {
		e.store.res[uint32(v)].lends++
		e.frame.lent = append(e.frame.lent, uint32(v))
	}
	return v, err
}

// endLends ends the lends of reps.
func (s *store) endLends(reps *[]uint32) {
	for _, rep := range *reps {
		if int(rep) < len(s.res) {
			s.res[rep].lends--
		}
	}
	*reps = (*reps)[:0]
}

// dropUnread drops the own handles in slots that Go never read (slotTaken).
// A guest's is dropped at the start of the store's next export call, under
// its context (Frame.Call). A Go implementation is freed at once, and
// returned for the caller to drop (dropAll) once it is done with slots and
// its frame: a Drop method may call into the store.
func (s *store) dropUnread(slots []*uint64) (impls []any) {
	for _, p := range slots {
		v := *p
		if v == slotTaken {
			continue
		}
		*p = slotTaken
		if v&slotGuest != 0 {
			s.unread = append(s.unread, v)
			continue
		}
		rep := uint32(v)
		if int(rep) < len(s.res) && s.res[rep].live && s.res[rep].owner == nil {
			impls = append(impls, s.res[rep].impl)
			s.freeRep(rep)
		}
	}
	return impls
}

// dropAll drops each of impls, which dropUnread returned, as their
// entries are freed already. One whose Drop panics doesn't keep the rest
// from dropping: the first panic goes on once they all have.
func dropAll(impls []any) {
	var first any
	panicked := false
	for _, impl := range impls {
		func() {
			defer func() {
				if p := recover(); p != nil && !panicked {
					first, panicked = p, true
				}
			}()
			dropImpl(impl)
		}()
	}
	if panicked {
		panic(first)
	}
}

// dropUnreadGuests runs the destructors of the guest resources dropUnread
// left; it returns the blob's error for the first that fails.
func (s *store) dropUnreadGuests(t *rt.Thread) uintptr {
	for len(s.unread) > 0 {
		v := s.unread[len(s.unread)-1]
		s.unread = s.unread[:len(s.unread)-1]
		if errp := t.Call2(rt.Sym.StoreResourceDrop, s.Ptr, uintptr(v)); errp != 0 {
			return errp
		}
	}
	return 0
}

// liftHandle returns the handle for slot v, passed to Go as an own or a
// borrow (in host call scope sc), returned by inst (nil if passed to a host
// function).
func (s *store) liftHandle(v uint64, own bool, sc *borrowScope, inst *Instance) (*handle, error) {
	if own && v == slotTaken {
		return nil, errTaken
	}
	h := &handle{store: s, slot: v}
	if !own {
		h.state, h.scope = handleBorrowed, sc
	}
	if v&slotGuest != 0 {
		g := s.guestType(uint32(v>>32)&slotTypeMax, inst)
		h.typ, h.inst = g.typ, g.inst
		return h, nil
	}
	rep := uint32(v)
	if int(rep) >= len(s.res) || !s.res[rep].live {
		return nil, fmt.Errorf("component: unknown resource rep %d", rep)
	}
	e := &s.res[rep]
	h.impl = e.impl
	t, err := goType(uint32(v>>32) & slotTypeMax)
	if err != nil {
		return nil, err
	}
	h.typ = t
	if own {
		e.owner = h
	}
	return h, nil
}

// goImpl is the Go implementation of the resource with slot v, or nil for
// one a guest implements.
func (s *store) goImpl(v uint64) (any, error) {
	if v&slotGuest != 0 {
		return nil, nil
	}
	rep := uint32(v)
	if int(rep) >= len(s.res) || !s.res[rep].live {
		return nil, fmt.Errorf("component: unknown resource rep %d", rep)
	}
	return s.res[rep].impl, nil
}

// dropGoResource runs when a guest drops a Go implementation it owns. An
// error traps the guest.
func (s *store) dropGoResource(rep uint32) error {
	if int(rep) >= len(s.res) || !s.res[rep].live {
		panic(fmt.Sprintf("component: guest dropped unknown resource rep %d", rep))
	}
	if s.res[rep].lends != 0 {
		return ErrLent
	}
	impl := s.res[rep].impl
	s.freeRep(rep)
	dropImpl(impl)
	return nil
}

// closeResources runs when the store closes. Go implementations owned by
// its guests are to be dropped, by the function it returns, which runs
// once the store is freed; those Go owns stay usable, detached from it.
func (s *store) closeResources() (drops func()) {
	var impls []any
	for i := range s.res {
		e := s.res[i]
		if !e.live {
			continue
		}
		if e.owner != nil {
			e.owner.store, e.owner.slot = nil, 0
		} else {
			impls = append(impls, e.impl)
		}
	}
	s.res, s.resFree, s.guest, s.unread = nil, nil, nil, nil
	if len(impls) == 0 {
		return nil
	}
	return func() { dropAll(impls) }
}

// borrow lifts a borrowed handle passed to the host call.
func (h *HostCall) borrow(v uint64) (*handle, error) {
	if h.scope == nil {
		h.scope = &borrowScope{}
	}
	return h.store.liftHandle(v, false, h.scope, nil)
}
