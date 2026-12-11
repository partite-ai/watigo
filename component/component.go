//go:build (arm64 || amd64) && (darwin || linux || windows)

// Package component runs WebAssembly components.
//
// Load a component with Compile or Deserialize, define what it imports in
// a Linker, and pre-instantiate it once with Linker.InstantiatePre. Then
// instantiate it in a watigo.Store per request or per goroutine, and call
// its exports.
//
// There are three ways to call and implement functions:
//   - Code generated from WIT by cmd/witgen: typed, and as fast as calls
//     get. It is built on the next.
//   - The call API: Func.Begin, Frame, HostCall, Writer and Reader write
//     and read values in order, with no reflection or allocation.
//   - Bind and Define bind ordinary Go functions by reflection, following
//     one set of rules for mapping component-model types to Go types.
//     A function with any in its signature takes and returns any value.
//
// Values Go has no type for are Option, Result, Variant and Error.
// Resources are Handles.
package component

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component/types"
	"github.com/partite-ai/watigo/internal/rt"
)

// Values cross between Go and the blob as tapes of 64-bit slots (see
// blob/src/component.rs for the format).

func init() {
	rt.Hooks.ComponentCall = hostCall
	rt.Hooks.ResourceDrop = func(t *rt.Thread, rep uint32) error { return t.Store.Component.(*store).dropGoResource(rep) }
	rt.Hooks.Panicked = func(t *rt.Thread, id uintptr) {
		if s, ok := t.Store.Component.(*store); ok {
			s.hostCallAt(t.Depth).endScope()
		}
	}
}

// store is component's state for a watigo.Store.
type store struct {
	*rt.Store
	pub *watigo.Store

	// Calls nest: a host function may call back into the store. Each depth
	// has its own Frame and HostCall, reused by every call at that depth.
	frames [rt.MaxDepth + 1]*Frame
	frame0 Frame // frames[0], part of the store: most stores never nest
	hcs    []*HostCall

	pres []*InstancePre // of its instances: each holds one reference

	// Resources (resource.go).
	res     []goRes     // Go implementations of resources, by rep
	resFree []uint32    // free reps
	guest   []guestType // guest resource types, by the blob's number
	unread  []uint64    // guest own handles Go never read, to drop (dropUnread)
}

// storeOf is s's component state.
func storeOf(s *watigo.Store) (*store, error) {
	r := rt.StoreOf(s)
	if r.Ptr == 0 {
		return nil, watigo.ErrClosed
	}
	if c, ok := r.Component.(*store); ok {
		return c, nil
	}
	c := &store{Store: r, pub: s}
	r.Component = c
	return c, nil
}

// releaseHostRefs releases what the results of host calls at depth d and
// deeper pointed to.
func (s *store) releaseHostRefs(d int) {
	for _, h := range s.hcs[min(d, len(s.hcs)):] {
		h.refs.release()
	}
}

// Free runs when the store closes (rt.StoreExt). Its tapes are freed
// already. It returns the Drop calls of the Go resources still live.
func (s *store) Free(t *rt.Thread) (after func()) {
	for _, c := range s.frames {
		if c != nil {
			c.refs.release()
			c.lent = c.lent[:0]
		}
	}
	s.releaseHostRefs(0)
	for _, c := range s.frames {
		if c != nil && len(c.moving) != 0 {
			c.unmove() // a frame never called: its owns are still Go's
		}
	}
	for _, c := range s.frames {
		if c != nil && c.arena != 0 {
			t.Call1(rt.Sym.ArenaFree, c.arena)
			c.arena = 0
		}
	}
	drops := s.closeResources()
	for _, p := range s.pres {
		p.release()
	}
	s.pres, s.hcs, s.frames, s.frame0 = nil, nil, [rt.MaxDepth + 1]*Frame{}, Frame{}
	return drops
}

func (s *store) frameAt(depth int) *Frame {
	if c := s.frames[depth]; c != nil {
		return c
	}
	c := &s.frame0
	if depth > 0 {
		c = new(Frame)
	}
	// The cursors' state that never changes; Begin resets the rest.
	c.es = encState{store: s, frame: c}
	c.ds = decState{store: s, own: c}
	s.frames[depth] = c
	return c
}

func (s *store) hostCallAt(depth int) *HostCall {
	for len(s.hcs) <= depth {
		h := &HostCall{store: s}
		// The cursors' state that never changes; hostCall resets the rest.
		h.es = encState{store: s, hc: h}
		h.ds = decState{store: s, hc: h}
		s.hcs = append(s.hcs, h)
	}
	return s.hcs[depth]
}

// SetHostcallFuel limits how many bytes of strings and lists (and list
// elements) one call may read out of an instance in s: the arguments of a
// host function call, or an export's results. Data referenced more than
// once counts each time. A call over the limit traps. The default, as in
// wasmtime, is 128 MiB.
func SetHostcallFuel(s *watigo.Store, n int) error {
	cs, err := storeOf(s)
	if err != nil {
		return err
	}
	cs.With(func(t *rt.Thread) { t.Call2(rt.Sym.StoreSetHostcallFuel, cs.Ptr, uintptr(n)) })
	return nil
}

// --- Components ------------------------------------------------------------

// Component is a compiled component. It holds its code, about the size of
// its precompiled artifact, until Close; every load of the same component
// is a copy of its own, on one engine or several. Load a component once and
// share it: it runs only in stores and linkers of the engine it was compiled
// for, any number of them, from any goroutines.
type Component struct {
	mu  sync.RWMutex // held for reading while in use; Close takes it
	ptr uintptr
}

func engine(e *watigo.Engine) (uintptr, error) {
	p := rt.EngineOf(e)
	if p == 0 {
		return 0, watigo.ErrClosed
	}
	return p, nil
}

// Deserialize loads a component precompiled by Precompile, with a
// compatible build.
func Deserialize(e *watigo.Engine, b []byte) (*Component, error) {
	ep, err := engine(e)
	if err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return nil, errors.New("component: empty artifact")
	}
	t := rt.AcquireThread()
	defer rt.ReleaseThread(t)
	out := t.Out()
	p := t.Call4(rt.Sym.ComponentDeserialize, ep, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), out.Addr())
	runtime.KeepAlive(b)
	if p == 0 {
		return nil, rt.TakeError(t, out[0])
	}
	return &Component{ptr: p}, nil
}

// Compile compiles a component (binary format). It needs the compiler,
// which -tags watigo_nocompiler leaves out, or the engine's cache to have it
// (see watigo.WithCache).
func Compile(e *watigo.Engine, wasm []byte) (*Component, error) {
	if len(wasm) == 0 {
		return nil, errors.New("component: empty component")
	}
	var c *Component
	if ok, err := rt.Compiled(e, "component", wasm, func() ([]byte, error) { return precompile(e, wasm) }, func(b []byte) (err error) {
		c, err = Deserialize(e, b)
		return err
	}); ok {
		return c, err
	}
	if !watigo.HasCompiler {
		return nil, watigo.ErrNoCompiler
	}
	ep, err := engine(e)
	if err != nil {
		return nil, err
	}
	t := rt.AcquireThread()
	defer rt.ReleaseThread(t)
	out := t.Out()
	t.SetCompileWorkers(rt.CompileWorkersOf(e))
	p := t.Call4(rt.Sym.ComponentCompile, ep, uintptr(unsafe.Pointer(&wasm[0])), uintptr(len(wasm)), out.Addr())
	runtime.KeepAlive(wasm)
	if p == 0 {
		return nil, rt.TakeError(t, out[0])
	}
	return &Component{ptr: p}, nil
}

// Precompile compiles a component to an artifact for Deserialize. It needs
// the compiler, which -tags watigo_nocompiler leaves out, or the engine's
// cache to have it (see watigo.WithCache).
func Precompile(e *watigo.Engine, wasm []byte) ([]byte, error) {
	if len(wasm) == 0 {
		return nil, errors.New("component: empty component")
	}
	var art []byte
	if ok, err := rt.Compiled(e, "component", wasm, func() ([]byte, error) { return precompile(e, wasm) }, func(b []byte) error {
		art = b
		return rt.CheckArtifact(b, rt.ArtifactComponent)
	}); ok {
		return art, err
	}
	return precompile(e, wasm)
}

// precompile compiles a component to an artifact, without the cache.
func precompile(e *watigo.Engine, wasm []byte) ([]byte, error) {
	if !watigo.HasCompiler {
		return nil, watigo.ErrNoCompiler
	}
	ep, err := engine(e)
	if err != nil {
		return nil, err
	}
	t := rt.AcquireThread()
	defer rt.ReleaseThread(t)
	out := t.Out()
	t.SetCompileWorkers(rt.CompileWorkersOf(e))
	p := t.Call5(rt.Sym.ComponentPrecompile, ep, uintptr(unsafe.Pointer(&wasm[0])), uintptr(len(wasm)), out.Addr(), out.Addr()+8)
	runtime.KeepAlive(wasm)
	if p == 0 {
		return nil, rt.TakeError(t, out[1])
	}
	return rt.Bytes(t, rt.Sym.BytesFree, p, out[0]), nil
}

// Close frees the component. Instances and pre-instantiations made from it
// are unaffected: they keep what they need.
func (c *Component) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ptr == 0 {
		return nil
	}
	t := rt.AcquireThread()
	defer rt.ReleaseThread(t)
	t.Call1(rt.Sym.ComponentFree, c.ptr)
	c.ptr = 0
	return nil
}

// --- Host functions --------------------------------------------------------

// HostFunc implements a host function with the call API: it reads its
// arguments from h.Args and writes its results to h.Results. ctx is the
// context of the call into the guest that called it. Returning an error
// traps the guest, as does a panic; the call into the guest returns the
// error, or a *watigo.Trap holding the panic.
type HostFunc func(ctx context.Context, h *HostCall) error

// HostCall is a call of a host function. It is valid only during the call.
type HostCall struct {
	params, results []uint64 // the call's tapes, in native memory; results start zeroed
	buf             rt.Tape  // results' storage
	refs            tapeRefs // Go memory the results tape points to
	store           *store
	scope           *borrowScope // the call's borrows, once it has any
	es              encState
	ds              decState
}

// Store is the store calling the host function.
func (h *HostCall) Store() *watigo.Store { return h.store.pub }

func (h *HostCall) endScope() {
	if h.scope != nil {
		h.scope.done, h.scope = true, nil
	}
}

type componentHost struct {
	fn       HostFunc
	nresults int   // results tape slots
	refs     int32 // holders: a linker, pre-instantiations; under componentHostsMu
}

// Component host functions, by id. Copy-on-write: the host-call path reads
// it without locking. An id is freed when nothing that can call it is left:
// its linker, and every InstancePre made from it (hostSet), the same objects
// that hold it on the Rust side. Freed ids are reused.
var (
	componentHostsMu   sync.Mutex
	componentHosts     atomic.Pointer[[]*componentHost]
	componentHostsFree []uintptr
)

// registerComponentHost registers h, held once: by its linker.
func registerComponentHost(h *componentHost) uintptr {
	componentHostsMu.Lock()
	defer componentHostsMu.Unlock()
	var old []*componentHost
	if p := componentHosts.Load(); p != nil {
		old = *p
	}
	h.refs = 1
	n := append([]*componentHost(nil), old...)
	var id uintptr
	if k := len(componentHostsFree); k > 0 {
		id = componentHostsFree[k-1]
		componentHostsFree = componentHostsFree[:k-1]
		n[id] = h
	} else {
		id = uintptr(len(n))
		n = append(n, h)
	}
	componentHosts.Store(&n)
	return id
}

func retainComponentHosts(ids []uintptr) {
	if len(ids) == 0 {
		return // and the table may not exist yet
	}
	componentHostsMu.Lock()
	defer componentHostsMu.Unlock()
	hs := *componentHosts.Load()
	for _, id := range ids {
		hs[id].refs++
	}
}

func releaseComponentHosts(ids []uintptr) {
	if len(ids) == 0 {
		return
	}
	componentHostsMu.Lock()
	defer componentHostsMu.Unlock()
	var n []*componentHost
	for _, id := range ids {
		h := (*componentHosts.Load())[id]
		if h.refs--; h.refs == 0 {
			if n == nil {
				n = append([]*componentHost(nil), *componentHosts.Load()...)
			}
			n[id] = nil
			componentHostsFree = append(componentHostsFree, id)
		}
	}
	if n != nil {
		componentHosts.Store(&n)
	}
}

// hostCallFrame mirrors HostCallFrame in blob/src/component.rs. Go points
// results at a tape of its own, which the blob reads after the host function
// returns.
type hostCallFrame struct {
	params  *uint64
	nparams uintptr
	results uintptr // a tape in native memory (rt.Tape)
	owns    **uint64
	nowns   uintptr // the own handles in params, dropped unless read
}

func hostCall(t *rt.Thread, framep, id uintptr) error {
	s := t.Store.Component.(*store)
	fr := (*hostCallFrame)(rt.NativePtr(framep))
	h := (*componentHosts.Load())[id]
	hc := s.hostCallAt(t.Depth)
	hc.params = unsafe.Slice(fr.params, fr.nparams)
	// The results tape is reused per depth: the previous host call at this
	// depth has been lowered by now, so what it pointed to is free to go.
	hc.results = s.Tape(t, &hc.buf, h.nresults)
	clear(hc.results)
	fr.results = hc.buf.Addr()
	hc.refs.release()
	// Args and Results set up hc.ds and hc.es; only their errors carry over,
	// from a host function that panicked.
	if hc.es.err != nil || hc.ds.err != nil {
		hc.es.err, hc.ds.err = nil, nil
	}
	err := h.fn(s.Context(t.Depth), hc)
	if fr.nowns != 0 {
		// The arguments' own handles the host function didn't read. (A
		// Drop that panics traps the guest, once the others have run.)
		dropAll(s.dropUnread(unsafe.Slice(fr.owns, fr.nowns)))
	}
	if err == nil {
		err = hc.es.err
	}
	if err == nil {
		err = hc.ds.err
	}
	hc.endScope()
	return err
}

// --- Linking ---------------------------------------------------------------

// Linker defines what components import: host functions and resources.
// Safe for concurrent use. Changing a linker doesn't affect
// pre-instantiations already made with it.
type Linker struct {
	mu    sync.Mutex
	ptr   uintptr
	hosts []uintptr // the host functions it defines, by registry id

	resources map[string]*types.Resource // defined with DefineResource, by iface\x00name
}

// NewLinker creates a linker for components of e.
func NewLinker(e *watigo.Engine) *Linker {
	l := &Linker{}
	if ep := rt.EngineOf(e); ep != 0 {
		t := rt.AcquireThread()
		defer rt.ReleaseThread(t)
		l.ptr = t.Call1(rt.Sym.LinkerNew, ep)
	}
	return l
}

// DefineFunc defines function name of instance iface (the root if empty)
// as fn, with type t. Pre-instantiation fails if a component imports it
// with a different type.
func (l *Linker) DefineFunc(iface, name string, t *types.Func, fn HostFunc) error {
	ft, err := lowerFunc(t)
	if err != nil {
		return fmt.Errorf("component: DefineFunc %s: %w", qualified(iface, name), err)
	}
	return l.defineFunc(iface, name, string(ft.descriptor()), &componentHost{fn: fn, nresults: ft.resultSlots()})
}

// DefineModule defines core module name of instance iface (the root if
// empty) as m, for components that import a core module: a component
// linked from separately compiled modules imports them, so that each is
// compiled once and shared. m must be compiled by the linker's engine; the
// linker keeps it, so m may be closed afterwards. Pre-instantiation fails
// if a component imports it with a type m doesn't match.
func (l *Linker) DefineModule(iface, name string, m *watigo.Module) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	mp := rt.ModuleOf(m)
	if l.ptr == 0 || mp == 0 {
		return watigo.ErrClosed
	}
	t := rt.AcquireThread()
	defer rt.ReleaseThread(t)
	out := t.Out()
	if t.Call4(rt.Sym.LinkerModule, l.ptr, t.NativeStrs(iface, name), mp, out.Addr()) == 0 {
		return fmt.Errorf("component: DefineModule %s: %w", qualified(iface, name), rt.TakeError(t, out[0]))
	}
	return nil
}

// defineFunc defines a host function in the blob. desc is its type's
// descriptor.
func (l *Linker) defineFunc(iface, name, desc string, h *componentHost) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ptr == 0 {
		return watigo.ErrClosed
	}
	id := registerComponentHost(h)
	t := rt.AcquireThread()
	defer rt.ReleaseThread(t)
	out := t.Out()
	if t.Call4(rt.Sym.LinkerFunc, l.ptr, t.NativeStrs(iface, name, desc), id, out.Addr()) == 0 {
		releaseComponentHosts([]uintptr{id})
		return rt.TakeError(t, out[0])
	}
	l.hosts = append(l.hosts, id)
	return nil
}

// Close frees the linker. Pre-instantiations and instances made from it are
// unaffected, and keep the host functions they use.
func (l *Linker) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ptr == 0 {
		return nil
	}
	t := rt.AcquireThread()
	defer rt.ReleaseThread(t)
	t.Call1(rt.Sym.LinkerFree, l.ptr)
	l.ptr = 0
	releaseComponentHosts(l.hosts)
	l.hosts = nil
	return nil
}

func qualified(iface, name string) string {
	if iface == "" {
		return name
	}
	return iface + "#" + name
}

// --- Pre-instantiation -----------------------------------------------------

// InstancePre is a component with its imports type-checked and resolved
// against a linker, once. Safe for concurrent use: any number of goroutines
// may instantiate it, each into its own store.
type InstancePre struct {
	mu     sync.Mutex
	ptr    uintptr // freed when refs reaches 0
	refs   int     // Close, and the stores of its instances, release one each
	closed bool
	hosts  []uintptr // host functions, held while ptr is

	resources sync.Map                   // iface\x00name -> *types.Resource
	bindings  sync.Map                   // key -> *bindingEntry
	imported  map[string]*types.Resource // the linker's resources, by iface\x00name
}

// InstantiatePre type-checks c's imports against l's definitions and
// resolves them. Later changes to l don't affect the result.
func (l *Linker) InstantiatePre(c *Component) (*InstancePre, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c.mu.RLock()
	defer c.mu.RUnlock()
	if l.ptr == 0 || c.ptr == 0 {
		return nil, watigo.ErrClosed
	}
	t := rt.AcquireThread()
	defer rt.ReleaseThread(t)
	out := t.Out()
	p := t.Call3(rt.Sym.LinkerInstantiatePre, l.ptr, c.ptr, out.Addr())
	if p == 0 {
		return nil, rt.TakeError(t, out[0])
	}
	hosts := append([]uintptr(nil), l.hosts...)
	retainComponentHosts(hosts)
	imported := make(map[string]*types.Resource, len(l.resources))
	for k, r := range l.resources {
		imported[k] = r
	}
	return &InstancePre{ptr: p, refs: 1, hosts: hosts, imported: imported}, nil
}

// Instantiate instantiates c in s: InstantiatePre followed by
// InstancePre.Instantiate. To instantiate a component more than once, use
// those, which check and resolve its imports only once.
func (l *Linker) Instantiate(ctx context.Context, s *watigo.Store, c *Component) (*Instance, error) {
	p, err := l.InstantiatePre(c)
	if err != nil {
		return nil, err
	}
	defer p.Close()
	return p.Instantiate(ctx, s)
}

// retain takes a reference to p's native state, if it is still alive.
func (p *InstancePre) retain() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ptr == 0 {
		return false
	}
	p.refs++
	return true
}

func (p *InstancePre) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.refs--; p.refs > 0 {
		return
	}
	t := rt.AcquireThread()
	defer rt.ReleaseThread(t)
	t.Call1(rt.Sym.PreFree, p.ptr)
	p.ptr = 0
	releaseComponentHosts(p.hosts)
	p.hosts = nil
}

// Close releases the InstancePre: it can't be instantiated again.
// Instances made from it are unaffected, and its Func and Resource keep
// working while they exist.
func (p *InstancePre) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.mu.Unlock()
	p.release()
	return nil
}

// Instantiate creates an instance in s, running its start functions under
// ctx.
func (p *InstancePre) Instantiate(ctx context.Context, s *watigo.Store) (*Instance, error) {
	cs, err := storeOf(s)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.closed || p.ptr == 0 {
		p.mu.Unlock()
		return nil, watigo.ErrClosed
	}
	p.refs++ // held by the store from here
	p.mu.Unlock()
	t, err := cs.Enter(ctx)
	if err != nil {
		p.release()
		return nil, err
	}
	out := t.Out()
	ip := t.Call3(rt.Sym.PreInstantiate, cs.Ptr, p.ptr, out.Addr())
	if ip == 0 {
		err = cs.Result(t, out[0])
	}
	if err = cs.Leave(t, err); err != nil {
		p.release()
		return nil, err
	}
	cs.pres = append(cs.pres, p)
	cs.Own(rt.Sym.CInstanceFree, ip)
	return &Instance{store: cs, ptr: ip, pre: p}, nil
}

// FuncIndex is an exported function, looked up and typed once for every
// instance of an InstancePre. It is plain data, valid for as long as it is
// held.
type FuncIndex struct {
	idx             [2]uint64 // a copy of wasmtime's ComponentExportIndex
	ty              *funcType
	nparam, nresult int
}

// Func looks up exported function name, in exported instance iface unless
// it is empty.
func (p *InstancePre) Func(iface, name string) (*FuncIndex, error) {
	if !p.retain() {
		return nil, watigo.ErrClosed
	}
	defer p.release()
	t := rt.AcquireThread()
	defer rt.ReleaseThread(t)
	out := t.Out()
	x := &FuncIndex{}
	if t.Call4(rt.Sym.PreFunc, p.ptr, t.NativeStrs(iface, name), out.Addr(), uintptr(unsafe.Pointer(&x.idx))) == 0 {
		return nil, fmt.Errorf("component: no exported function %q", qualified(iface, name))
	}
	desc := rt.Bytes(t, rt.Sym.CBytesFree, out[0], out[1])
	ty, err := decodeFuncType(desc)
	if err != nil {
		return nil, fmt.Errorf("component: %s: %w", qualified(iface, name), err)
	}
	x.ty, x.nparam, x.nresult = ty, ty.paramSlots(), ty.resultSlots()
	return x, nil
}

// Type is the function's type. Handles' resource types are set for
// resources implemented in Go, and nil for ones a guest implements.
func (x *FuncIndex) Type() *types.Func { return x.ty.public() }

// Check reports whether the function has type t. Handles' resource types
// are checked when handles are passed.
func (x *FuncIndex) Check(t *types.Func) error {
	return checkType(x.ty, t)
}

func checkType(have *funcType, want *types.Func) error {
	ft, err := lowerFunc(want)
	if err != nil {
		return err
	}
	if string(have.shape()) != string(ft.shape()) {
		return fmt.Errorf("component: function has type %v, expected %v", have, want)
	}
	return nil
}

// Close of a FuncIndex isn't needed: it holds nothing.

// --- Instances -------------------------------------------------------------

// Instance is an instantiated component. It belongs to its store, and is
// freed when the store closes.
type Instance struct {
	store    *store
	ptr      uintptr
	pre      *InstancePre
	funcs    map[[2]uint64]*Func // bound functions' (funcAt)
	bindings []binding           // few: one per generated interface in use
}

// Store is the store the instance belongs to.
func (i *Instance) Store() *watigo.Store { return i.store.pub }

// Pre is the InstancePre the instance was made from.
func (i *Instance) Pre() *InstancePre { return i.pre }

// Func looks up exported function name, in exported instance iface unless
// it is empty.
func (i *Instance) Func(iface, name string) (*Func, error) {
	s := i.store
	if s.Ptr == 0 {
		return nil, watigo.ErrClosed
	}
	var p uintptr
	var desc []byte
	s.With(func(t *rt.Thread) {
		out := t.Out()
		p = t.Call4(rt.Sym.CInstanceFunc, s.Ptr, i.ptr, t.NativeStrs(iface, name), out.Addr())
		if p != 0 {
			desc = rt.Bytes(t, rt.Sym.CBytesFree, out[0], out[1])
		}
	})
	if p == 0 {
		return nil, fmt.Errorf("component: no exported function %q", qualified(iface, name))
	}
	s.Own(rt.Sym.CFuncFree, p)
	ty, err := decodeFuncType(desc)
	if err != nil {
		return nil, fmt.Errorf("component: %s: %w", qualified(iface, name), err)
	}
	return &Func{store: s, inst: i, ptr: p, ty: ty, nparam: ty.paramSlots(), nresult: ty.resultSlots()}, nil
}

// FuncAt is the function x in i, without a lookup by name. x must come from
// the InstancePre i was made from; it panics otherwise. If i's store is
// closed, calls of the function return ErrClosed.
func (i *Instance) FuncAt(x *FuncIndex) *Func {
	s := i.store
	f := &Func{store: s, inst: i, ty: x.ty, nparam: x.nparam, nresult: x.nresult}
	if s.Ptr == 0 {
		return f
	}
	s.With(func(t *rt.Thread) {
		f.ptr = t.Call3(rt.Sym.CInstanceFuncAt, s.Ptr, i.ptr, uintptr(unsafe.Pointer(&x.idx)))
	})
	if f.ptr == 0 {
		panic("component: FuncAt: the FuncIndex belongs to another component")
	}
	s.Own(rt.Sym.CFuncFree, f.ptr)
	return f
}

// funcAt is FuncAt, once per instance.
func (i *Instance) funcAt(x *FuncIndex) *Func {
	if f := i.funcs[x.idx]; f != nil {
		return f
	}
	f := i.FuncAt(x)
	if i.funcs == nil {
		i.funcs = map[[2]uint64]*Func{}
	}
	i.funcs[x.idx] = f
	return f
}

// Bindings returns the value bind makes from i, made once per key and
// instance. Generated code keeps an interface's bindings here, to find them
// for a handle the instance implements.
func (i *Instance) Bindings(key any, bind func(*Instance) (any, error)) (any, error) {
	for _, b := range i.bindings {
		if b.key == key {
			return b.v, nil
		}
	}
	v, err := bind(i)
	if err != nil {
		return nil, err
	}
	i.bindings = append(i.bindings, binding{key, v})
	return v, nil
}

// binding is an entry in Instance.Bindings.
type binding struct{ key, v any }

type bindingEntry struct {
	once sync.Once
	v    any
	err  error
}

// Bindings returns the value bind makes from p, made once per key. Safe for
// concurrent use. Generated code keeps an interface's looked-up exports
// here.
func (p *InstancePre) Bindings(key any, bind func(*InstancePre) (any, error)) (any, error) {
	e, _ := p.bindings.LoadOrStore(key, &bindingEntry{})
	be := e.(*bindingEntry)
	be.once.Do(func() { be.v, be.err = bind(p) })
	return be.v, be.err
}

// --- Calls -----------------------------------------------------------------

// Func is an exported function of an instance.
type Func struct {
	store           *store
	inst            *Instance
	ptr             uintptr
	ty              *funcType
	nparam, nresult int // tape slots
}

// Type is the function's type. Handles' resource types are set for
// resources implemented in Go, and nil for ones a guest implements.
func (f *Func) Type() *types.Func { return f.ty.public() }

// Check reports whether the function has type t. Handles' resource types
// are checked when handles are passed.
func (f *Func) Check(t *types.Func) error { return checkType(f.ty, t) }

// Frame is a call being made: write its arguments with Args, Call, then
// read its results with Results. A store has a frame per nesting depth,
// reused by every call at that depth: by its calls, and by the calls each
// host function makes.
//
// Strings and packed lists in results are copied out of the instance before
// its post-return call, into buffers the frame owns. Their pointer slot holds
// the buffer's index rather than its address, since Go may not turn an
// integer back into a pointer to its own memory. Readers return the buffers
// without copying: nothing else uses them.
type Frame struct {
	f               *Func
	params, results []uint64  // in tape
	tape            rt.Tape   // native memory, which the blob reads and writes across exits
	arena           uintptr   // the blob's, for results; made at the first call
	refs            tapeRefs  // Go memory the params tape points to, until the call returns
	lent            []uint32  // reps of Go resources lent to the call, until it returns
	moving          []*handle // own handles passed to the call, moved once it runs
	owned           [][]byte
	es              encState
	ds              decState
}

// Begin starts a call of f. The frame is valid until the next call at the
// same depth: the store's next call, or, inside a host function, the host
// function's next call.
func (f *Func) Begin() (*Frame, error) {
	s := f.store
	if s.Ptr == 0 {
		return nil, watigo.ErrClosed
	}
	t := s.Begin()
	c := s.frameAt(t.Depth)
	// The last call's results are going: drop the own handles in them that
	// weren't read. (The rest is for a frame whose call never ran.) The Go
	// implementations' Drop methods run once the frame is reset, before
	// it's set up for f: one may make a call that uses the frame, and
	// leaves its own results in it, so this repeats.
	for {
		var impls []any
		if c.arena != 0 {
			if a := (*arenaHeader)(rt.NativePtr(c.arena)); a.nowns != 0 {
				impls = s.dropUnread(unsafe.Slice((**uint64)(rt.NativePtr(a.owns)), a.nowns))
				a.nowns = 0
			}
		}
		c.refs.release()
		if len(c.lent) != 0 {
			s.endLends(&c.lent)
		}
		if len(c.moving) != 0 {
			c.unmove()
		}
		if len(c.owned) != 0 {
			c.release()
		}
		if len(impls) == 0 {
			break
		}
		dropAll(impls)
		if s.Ptr == 0 {
			return nil, watigo.ErrClosed // a Drop closed the store
		}
	}
	c.f = f
	if c.es.err != nil || c.ds.err != nil {
		c.es.err, c.ds.err = nil, nil
	}
	n := f.nparam + f.nresult
	tape := s.Tape(t, &c.tape, n)
	c.params, c.results = tape[:f.nparam:f.nparam], tape[f.nparam:n]
	return c, nil
}

// arenaHeader mirrors the start of the blob's Arena: the fixups of the last
// export call's results, whether the call is waiting for Go to copy them
// before its post-return call, and the own handles in them.
type arenaHeader struct {
	fix        uintptr
	nfix       uintptr
	unfinished uintptr
	owns       uintptr // **uint64
	nowns      uintptr
}

// fixup is a results tape slot holding a pointer to bytes in the instance's
// memory (or the arena), mirroring the blob's Fix.
type fixup struct {
	slot  *uint64
	bytes uint64
}

// own copies the memory the results' strings and packed lists point to into
// buffers the frame owns, and replaces each pointer with its buffer's index.
// Go's allocations of a multiple of an element's size are aligned for it.
// Large results still point into the instance's memory: the call finishes
// once they are copied. It returns the blob's error, if any.
//
//go:noinline
func (c *Frame) own(t *rt.Thread) uintptr {
	s := c.f.store
	a := (*arenaHeader)(rt.NativePtr(c.arena))
	for _, x := range unsafe.Slice((*fixup)(rt.NativePtr(a.fix)), a.nfix) {
		// append, unlike make and copy, doesn't zero the bytes it copies.
		b := append([]byte(nil), tapeBytes(*x.slot, x.bytes)...)
		*x.slot = uint64(len(c.owned))
		c.owned = append(c.owned, b)
	}
	if a.unfinished != 0 {
		return t.Call2(rt.Sym.CFuncFinish, s.Ptr, c.f.ptr)
	}
	return 0
}

// release drops the last call's result buffers. One at a time: clearing the
// slice would take a bulk write barrier.
func (c *Frame) release() {
	for i := range c.owned {
		c.owned[i] = nil
	}
	c.owned = c.owned[:0]
}

// Call runs the call under ctx (see watigo.Store). It returns the first
// error the argument writer recorded, such as a moved handle, without
// calling. Own handles in the arguments move to the guest only if the call
// gets that far: if it fails before, for one of those errors, because ctx
// is done, or because a guest destructor the call ran first trapped, they
// are still the caller's. So are those of a frame never called.
func (c *Frame) Call(ctx context.Context) error {
	f := c.f
	s := f.store
	if s.Ptr == 0 {
		return watigo.ErrClosed
	}
	if c.es.err != nil {
		c.endCall()
		return c.es.err
	}
	t, err := s.Enter(ctx)
	if err != nil {
		c.endCall()
		return err
	}
	if c.arena == 0 {
		c.arena = t.Call0(rt.Sym.ArenaNew)
	}
	if len(s.unread) != 0 {
		if errp := s.dropUnreadGuests(t); errp != 0 {
			c.endCall()
			return s.Leave(t, s.Result(t, errp))
		}
	}
	// From here the guest has the own handles, even if it traps.
	for i := range c.moving {
		c.moving[i] = nil
	}
	c.moving = c.moving[:0]
	pp := c.tape.Addr()
	errp := t.Call5(rt.Sym.CFuncCall, s.Ptr, f.ptr, pp, pp+8*uintptr(len(c.params)), c.arena)
	// Native code is done with the arguments, and with the results of the
	// host calls nested in this one.
	c.endCall()
	s.releaseHostRefs(t.Depth + 1)
	if errp == 0 && (*arenaHeader)(rt.NativePtr(c.arena)).nfix != 0 {
		errp = c.own(t)
	}
	if errp != 0 || s.Pending != nil {
		return s.Leave(t, s.Result(t, errp))
	}
	return s.Leave(t, nil)
}

// endCall ends what the arguments hold while the call may use them: the Go
// memory they point to, and the lends of Go resources.
func (c *Frame) endCall() {
	c.refs.release()
	if len(c.lent) != 0 {
		c.f.store.endLends(&c.lent)
	}
	if len(c.moving) != 0 {
		c.unmove()
	}
}

// unmove gives the own handles passed to a call that never ran back to
// their owner.
func (c *Frame) unmove() {
	for i, h := range c.moving {
		c.moving[i] = nil
		h.state = handleOwned
		if !h.guest() {
			h.store.res[uint32(h.slot)].owner = h
		}
	}
	c.moving = c.moving[:0]
}

// tapeBytes is the memory a tape's (pointer, length) pair refers to. Tapes
// Go reads hold native pointers only: Go's own memory goes into the tapes it
// writes, which it never reads back.
func tapeBytes(p, n uint64) []byte {
	if n == 0 {
		return nil
	}
	return unsafe.Slice((*byte)(rt.NativePtr(uintptr(p))), n)
}

// tapeSlice is the packed array a tape's (pointer, count) pair refers to.
func tapeSlice[T any](p, n uint64) []T {
	if n == 0 {
		return nil
	}
	return unsafe.Slice((*T)(rt.NativePtr(uintptr(p))), n)
}

// copySlice copies the packed array a tape's (pointer, count) pair refers
// to.
func copySlice[T any](p, n uint64) []T {
	return append([]T(nil), tapeSlice[T](p, n)...)
}
