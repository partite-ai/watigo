//go:build (arm64 || amd64) && (darwin || linux || windows)

package component_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/component/types"
	"github.com/partite-ai/watigo/internal/testenv"
)

// Tests of resources, with the test component resguest (tools/rescomp):
// the host implements counter, and the guest implements acc.

const (
	resHost = "watigo:res/host"
	resAPI  = "watigo:res/api"
)

var resCounterType = &types.Resource{Name: "counter"}

var (
	resTypeCounterNew = &types.Func{Params: []types.Param{{Name: "start", Type: types.U32}}, Result: types.Own{Resource: resCounterType}}
	resTypeCounterAdd = &types.Func{Params: []types.Param{{Name: "self", Type: types.Borrow{Resource: resCounterType}}, {Name: "n", Type: types.U32}}, Result: types.U32}
	resTypeCounterGet = &types.Func{Params: []types.Param{{Name: "self", Type: types.Borrow{Resource: resCounterType}}}, Result: types.U32}
	resTypeParse      = &types.Func{Params: []types.Param{{Name: "s", Type: types.String}}, Result: types.Result{Ok: types.U32, Err: types.String}}
	resTypeCheck      = &types.Func{Params: []types.Param{{Name: "ok", Type: types.Bool}}, Result: types.Result{}}
)

// Layouts of list elements. A handle's layout doesn't depend on its type.
var (
	resOwnLayout    = component.LayoutOf(types.Own{Resource: resCounterType})
	resBorrowLayout = component.LayoutOf(types.Borrow{Resource: resCounterType})
)

// resCounter is the Go implementation of resource counter.
type resCounter struct {
	n     uint32
	drops *int
}

func (c *resCounter) Drop() { *c.drops++ }

var _ component.Dropper = (*resCounter)(nil)

type resEnv struct {
	t     *testing.T
	e     *watigo.Engine
	l     *component.Linker
	c     *component.Component
	pre   *component.InstancePre
	drops int
	kept  component.Handle // a borrow a host function kept
	onAdd func()           // runs, once, in the next counter.add
}

func newResEnv(t *testing.T) *resEnv {
	t.Helper()
	r := &resEnv{t: t, e: testenv.MustEngine(t)}
	r.c = testenv.Component(t, r.e, "resguest")
	t.Cleanup(func() { r.c.Close() })
	r.l = component.NewLinker(r.e)
	t.Cleanup(func() { r.l.Close() })
	newCounter := func(ctx context.Context, h *component.HostCall) error {
		a, w := h.Args(), h.Results()
		w.Own(component.NewResource(resCounterType, &resCounter{n: a.U32(), drops: &r.drops}))
		return w.Err()
	}
	// self reads the self argument.
	self := func(a *component.Reader) (*resCounter, error) {
		b := a.Borrow()
		if err := a.Err(); err != nil {
			return nil, err
		}
		if !b.Borrowed() || b.Type() != resCounterType || b.Instance() != nil {
			return nil, errors.New("self is not a borrowed Go counter")
		}
		r.kept = b
		return b.Impl().(*resCounter), nil
	}
	for _, err := range []error{
		resDefineParse(r.l),
		r.l.DefineResource(resHost, resCounterType),
		r.l.DefineFunc(resHost, "[constructor]counter", resTypeCounterNew, newCounter),
		r.l.DefineFunc(resHost, "make-counter", resTypeCounterNew, newCounter),
		r.l.DefineFunc(resHost, "[method]counter.add", resTypeCounterAdd, func(ctx context.Context, h *component.HostCall) error {
			a := h.Args()
			c, err := self(&a)
			if err != nil {
				return err
			}
			if f := r.onAdd; f != nil {
				r.onAdd = nil
				f()
			}
			c.n += a.U32()
			w := h.Results()
			w.U32(c.n)
			return nil
		}),
		// get reads self with BorrowImpl, as generated bindings do; add
		// reads it with Borrow.
		r.l.DefineFunc(resHost, "[method]counter.get", resTypeCounterGet, func(ctx context.Context, h *component.HostCall) error {
			a := h.Args()
			c, ok := a.BorrowImpl().(*resCounter)
			if err := a.Err(); err != nil {
				return err
			}
			if !ok {
				return errors.New("self is not a Go counter")
			}
			w := h.Results()
			w.U32(c.n)
			return nil
		}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	pre, err := r.l.InstantiatePre(r.c)
	if err != nil {
		t.Fatal(err)
	}
	r.pre = pre
	t.Cleanup(func() { pre.Close() })
	return r
}

// resDefineParse defines host.parse and host.check, which resguest
// imports.
func resDefineParse(l *component.Linker) error {
	if err := component.Define(l, resHost, "parse", resTypeParse, func(s string) component.Result[uint32, string] {
		n, err := strconv.Atoi(s)
		if err != nil {
			return component.ResultError[uint32]("bad: " + s)
		}
		return component.ResultOK[string](uint32(n))
	}); err != nil {
		return err
	}
	return component.Define(l, resHost, "check", resTypeCheck, func(ok bool) bool { return ok })
}

func (r *resEnv) store() *watigo.Store {
	s := watigo.NewStore(r.e)
	r.t.Cleanup(func() { s.Close() })
	return s
}

// instance makes an instance of r.pre in a new store.
func (r *resEnv) instance() (*watigo.Store, *component.Instance) {
	r.t.Helper()
	s := r.store()
	inst, err := r.pre.Instantiate(context.Background(), s)
	if err != nil {
		r.t.Fatal(err)
	}
	return s, inst
}

// resCall calls export name of resAPI; set, if not nil, writes the
// arguments.
func resCall(inst *component.Instance, name string, set func(w *component.Writer)) (*component.Frame, error) {
	f, err := inst.Func(resAPI, name)
	if err != nil {
		return nil, err
	}
	fr, err := f.Begin()
	if err != nil {
		return nil, err
	}
	if set != nil {
		w := fr.Args()
		set(&w)
	}
	return fr, fr.Call(context.Background())
}

func resMustCall(t *testing.T, inst *component.Instance, name string, set func(w *component.Writer)) *component.Frame {
	t.Helper()
	fr, err := resCall(inst, name, set)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return fr
}

// resU32, resU64 and resOwn read a call's one result.
func resU32(fr *component.Frame) uint32 { r := fr.Results(); return r.U32() }
func resU64(fr *component.Frame) uint64 { r := fr.Results(); return r.U64() }

func resOwn(t *testing.T, fr *component.Frame) component.Handle {
	t.Helper()
	r := fr.Results()
	h := r.Own()
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
	return h
}

// resNewAcc calls acc's constructor.
func resNewAcc(t *testing.T, inst *component.Instance, start uint64) component.Handle {
	t.Helper()
	return resOwn(t, resMustCall(t, inst, "[constructor]acc", func(w *component.Writer) { w.U64(start) }))
}

func TestResourceHostBorrow(t *testing.T) {
	r := newResEnv(t)
	_, inst := r.instance()
	h := component.NewResource(resCounterType, &resCounter{n: 10, drops: &r.drops})
	if h.Type() != resCounterType || h.Instance() != nil || h.Borrowed() {
		t.Fatalf("new handle: %v %v %v", h.Type(), h.Instance(), h.Borrowed())
	}
	fr := resMustCall(t, inst, "bump", func(w *component.Writer) { w.Borrow(h); w.U32(5) })
	if n := resU32(fr); n != 20 || h.Impl().(*resCounter).n != 20 {
		t.Fatalf("bump: %d, counter %d", n, h.Impl().(*resCounter).n)
	}
	// The borrow the host function kept has expired; h is still Go's.
	if r.kept.IsZero() {
		t.Fatal("no borrow kept")
	}
	if _, err := resCall(inst, "bump", func(w *component.Writer) { w.Borrow(r.kept); w.U32(1) }); !errors.Is(err, component.ErrBorrowExpired) {
		t.Fatalf("expired borrow: %v", err)
	}
	if h.Borrowed() {
		t.Fatal("h is borrowed")
	}
	if r.drops != 0 {
		t.Fatalf("drops = %d after a borrow", r.drops)
	}
	if err := h.Close(context.Background()); err != nil || r.drops != 1 {
		t.Fatal(err, r.drops)
	}
	if err := h.Close(context.Background()); err != nil || r.drops != 1 {
		t.Fatalf("second Close: %v, drops %d", err, r.drops)
	}
	if _, err := resCall(inst, "bump", func(w *component.Writer) { w.Borrow(h); w.U32(1) }); !errors.Is(err, watigo.ErrClosed) {
		t.Fatalf("closed handle: %v", err)
	}
	// A failed argument doesn't break the instance: the call never ran.
	h2 := component.NewResource(resCounterType, &resCounter{drops: &r.drops})
	if n := resU32(resMustCall(t, inst, "bump", func(w *component.Writer) { w.Borrow(h2); w.U32(3) })); n != 6 {
		t.Fatalf("bump after failed calls: %d", n)
	}
	// A borrow can't be passed as an own.
	if _, err := resCall(inst, "keep", func(w *component.Writer) { w.Own(r.kept) }); err == nil {
		t.Fatal("expired borrow passed as an own")
	}
	if _, err := resCall(inst, "keep", func(w *component.Writer) { w.Own(component.Handle{}) }); err == nil {
		t.Fatal("the zero Handle passed as an own")
	}
}

func TestHandleValue(t *testing.T) {
	var z component.Handle
	if !z.IsZero() || z.Type() != nil || z.Impl() != nil || z.Instance() != nil || z.Borrowed() {
		t.Fatalf("zero Handle: %v %v %v %v", z.Type(), z.Impl(), z.Instance(), z.Borrowed())
	}
	if err := z.Close(context.Background()); err != nil {
		t.Fatalf("Close of the zero Handle: %v", err)
	}
	r := newResEnv(t)
	_, inst := r.instance()
	if _, err := resCall(inst, "bump", func(w *component.Writer) { w.Borrow(z); w.U32(1) }); err == nil {
		t.Fatal("the zero Handle passed as a borrow")
	}
	// Copies are the same handle: moving one moves them all.
	h := component.NewResource(resCounterType, &resCounter{drops: &r.drops})
	c := h
	if h.IsZero() || c != h || h == component.NewResource(resCounterType, nil) {
		t.Fatal("handle equality")
	}
	resMustCall(t, inst, "keep", func(w *component.Writer) { w.Own(c) })
	if _, err := resCall(inst, "bump", func(w *component.Writer) { w.Borrow(h); w.U32(1) }); !errors.Is(err, component.ErrMoved) {
		t.Fatalf("copy of a moved handle: %v", err)
	}
	// Closing a copy closes the handle.
	h2 := component.NewResource(resCounterType, &resCounter{drops: &r.drops})
	c2 := h2
	if err := c2.Close(context.Background()); err != nil || r.drops != 1 {
		t.Fatal(err, r.drops)
	}
	if _, err := resCall(inst, "bump", func(w *component.Writer) { w.Borrow(h2); w.U32(1) }); !errors.Is(err, watigo.ErrClosed) {
		t.Fatalf("copy of a closed handle: %v", err)
	}
}

func TestResourceHostOwn(t *testing.T) {
	r := newResEnv(t)
	_, inst := r.instance()
	h := component.NewResource(resCounterType, &resCounter{n: 1, drops: &r.drops})
	resMustCall(t, inst, "keep", func(w *component.Writer) { w.Own(h) })
	if _, err := resCall(inst, "keep", func(w *component.Writer) { w.Own(h) }); !errors.Is(err, component.ErrMoved) {
		t.Fatalf("moved handle: %v", err)
	}
	if err := h.Close(context.Background()); !errors.Is(err, component.ErrMoved) {
		t.Fatalf("close after move: %v", err)
	}
	if r.drops != 0 {
		t.Fatal("dropped while the guest holds it")
	}
	resMustCall(t, inst, "drop-kept", nil)
	if r.drops != 1 {
		t.Fatalf("drops = %d after the guest dropped it", r.drops)
	}

	// Own in, own out: the same implementation comes back.
	impl := &resCounter{n: 7, drops: &r.drops}
	back := resOwn(t, resMustCall(t, inst, "pass", func(w *component.Writer) { w.Own(component.NewResource(resCounterType, impl)) }))
	if back.Impl() != impl || back.Type() != resCounterType || back.Borrowed() || back.Instance() != nil {
		t.Fatalf("pass returned %+v", back)
	}
	if r.drops != 1 {
		t.Fatalf("drops = %d after pass", r.drops)
	}
	if err := back.Close(context.Background()); err != nil || r.drops != 2 {
		t.Fatal(err, r.drops)
	}

	// Made by the guest, with the constructor and with a host function.
	for _, name := range []string{"make", "make2"} {
		h := resOwn(t, resMustCall(t, inst, name, func(w *component.Writer) { w.U32(40) }))
		want := uint32(40)
		if name == "make" {
			want = 41
		}
		if h.Type() != resCounterType || h.Instance() != nil || h.Borrowed() {
			t.Fatalf("%s: handle %+v", name, h)
		}
		if n := h.Impl().(*resCounter).n; n != want {
			t.Fatalf("%s: counter is %d, want %d", name, n, want)
		}
		if err := h.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if r.drops != 4 {
		t.Fatalf("drops = %d", r.drops)
	}
}

func TestResourceGuest(t *testing.T) {
	r := newResEnv(t)
	s, inst := r.instance()
	acc, err := inst.Resource(resAPI, "acc")
	if err != nil {
		t.Fatal(err)
	}
	if acc.Name != "acc" {
		t.Fatalf("name %q", acc.Name)
	}
	if again, _ := inst.Resource(resAPI, "acc"); again != acc {
		t.Fatal("Resource returned a different type")
	}
	if _, err := inst.Resource(resAPI, "nope"); err == nil {
		t.Fatal("unknown resource")
	}
	// api re-exports host's counter.
	if ct, err := inst.Resource(resAPI, "counter"); err != nil || ct != resCounterType {
		t.Fatalf("counter: %v %v", ct, err)
	}
	live := func() uint32 { return resU32(resMustCall(t, inst, "live", nil)) }

	a := resNewAcc(t, inst, 5)
	if a.Type() != acc || a.Impl() != nil || a.Borrowed() || a.Instance() != inst {
		t.Fatalf("acc handle %+v", a)
	}
	resMustCall(t, inst, "[method]acc.push", func(w *component.Writer) { w.Borrow(a); w.U64(7) })
	if n := resU64(resMustCall(t, inst, "[method]acc.total", func(w *component.Writer) { w.Borrow(a) })); n != 12 {
		t.Fatalf("total %d", n)
	}
	if n := resU64(resMustCall(t, inst, "total-of", func(w *component.Writer) { w.Borrow(a) })); n != 12 {
		t.Fatalf("total-of %d", n)
	}
	if n := live(); n != 1 {
		t.Fatalf("live %d", n)
	}
	if n := resU64(resMustCall(t, inst, "consume", func(w *component.Writer) { w.Own(a) })); n != 12 {
		t.Fatalf("consume %d", n)
	}
	if err := a.Close(context.Background()); !errors.Is(err, component.ErrMoved) {
		t.Fatalf("close after move: %v", err)
	}
	if n := live(); n != 0 {
		t.Fatalf("live %d after consume", n)
	}

	// Closing runs the guest's destructor.
	b := resNewAcc(t, inst, 0)
	if n := live(); n != 1 {
		t.Fatalf("live %d", n)
	}
	if err := b.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := live(); n != 0 {
		t.Fatalf("live %d after Close", n)
	}
	if err := b.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := resCall(inst, "total-of", func(w *component.Writer) { w.Borrow(b) }); !errors.Is(err, watigo.ErrClosed) {
		t.Fatalf("closed handle: %v", err)
	}

	// Handles don't cross stores, or outlive theirs.
	d := resNewAcc(t, inst, 0)
	_, inst2 := r.instance()
	if _, err := resCall(inst2, "total-of", func(w *component.Writer) { w.Borrow(d) }); err == nil || !strings.Contains(err.Error(), "another store") {
		t.Fatalf("other store: %v", err)
	}
	s.Close()
	if err := d.Close(context.Background()); !errors.Is(err, watigo.ErrClosed) {
		t.Fatalf("close after store close: %v", err)
	}
}

// A handle of the wrong type fails the call. The blob checks types as it
// lowers them, inside the call, and, as in wasmtime, a call that fails
// leaves the instance unusable.
func TestResourceMismatch(t *testing.T) {
	r := newResEnv(t)
	s, inst := r.instance()
	other, err := r.pre.Instantiate(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	a := resNewAcc(t, inst, 0)
	if _, err := resCall(inst, "bump", func(w *component.Writer) { w.Borrow(a); w.U32(1) }); err == nil || !strings.Contains(err.Error(), "mismatched resource types") {
		t.Fatalf("acc as counter: %v", err)
	}
	if _, err := resCall(inst, "live", nil); err == nil {
		t.Fatal("the instance is usable after a failed call")
	}
	// wasmtime 51 poisons the whole store, not only the instance.
	if _, err := resCall(other, "live", nil); err == nil {
		t.Fatal("another instance in the store is usable after a failed call")
	}
}

// Guest resource types are the InstancePre's: every instance of one
// InstancePre reports the same type, and another InstancePre of the same
// component its own. wasmtime still keeps instances apart: a handle goes
// back only to the instance that made it.
func TestResourceGuestTypePerPre(t *testing.T) {
	r := newResEnv(t)
	if _, err := r.pre.Resource(resAPI, "nope"); err == nil {
		t.Fatal("pre: unknown resource")
	}
	if _, err := r.pre.Resource("watigo:res/nope", "acc"); err == nil {
		t.Fatal("pre: unknown interface")
	}
	pt, err := r.pre.Resource(resAPI, "acc")
	if err != nil {
		t.Fatal(err)
	}
	if pt.Name != "acc" {
		t.Fatalf("name %q", pt.Name)
	}
	if again, err := r.pre.Resource(resAPI, "acc"); again != pt || err != nil {
		t.Fatal("pre.Resource returned a different type", err)
	}

	s := r.store()
	i1, err := r.pre.Instantiate(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	i2, err := r.pre.Instantiate(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if i1.Pre() != r.pre || i2.Pre() != r.pre {
		t.Fatal("Pre")
	}
	// A handle before inst.Resource: its type is already the pre's.
	a := resNewAcc(t, i1, 1)
	if a.Type() != pt || a.Instance() != i1 {
		t.Fatalf("a: type %p (want %p), instance %p (want %p)", a.Type(), pt, a.Instance(), i1)
	}
	t1, err1 := i1.Resource(resAPI, "acc")
	t2, err2 := i2.Resource(resAPI, "acc")
	if err1 != nil || err2 != nil || t1 != pt || t2 != pt {
		t.Fatalf("types %p %p, pre's %p: %v %v", t1, t2, pt, err1, err2)
	}
	b := resNewAcc(t, i2, 2)
	if b.Type() != pt || b.Instance() != i2 {
		t.Fatalf("b: type %p (want %p), instance %p (want %p)", b.Type(), pt, b.Instance(), i2)
	}

	// Another InstancePre of the same component has its own type.
	pre2, err := r.l.InstantiatePre(r.c)
	if err != nil {
		t.Fatal(err)
	}
	defer pre2.Close()
	pt2, err := pre2.Resource(resAPI, "acc")
	if err != nil {
		t.Fatal(err)
	}
	if pt2 == pt {
		t.Fatal("two InstancePres share a type")
	}
	i3, err := pre2.Instantiate(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	c := resNewAcc(t, i3, 3)
	if t3, err := i3.Resource(resAPI, "acc"); err != nil || t3 != pt2 || c.Type() != pt2 || c.Instance() != i3 {
		t.Fatalf("i3: %p %p, want %p: %v", t3, c.Type(), pt2, err)
	}
	// Each handle works with its own instance.
	for _, x := range []struct {
		inst *component.Instance
		h    component.Handle
		want uint64
	}{{i1, a, 1}, {i2, b, 2}, {i3, c, 3}} {
		if n := resU64(resMustCall(t, x.inst, "total-of", func(w *component.Writer) { w.Borrow(x.h) })); n != x.want {
			t.Fatalf("total-of %d, want %d", n, x.want)
		}
	}

	// A handle from i1 passed to i2: same type, other instance. As any
	// failed call, it poisons the store: wasmtime 51 marks the whole store
	// trapped, not just the instance.
	if _, err := resCall(i2, "total-of", func(w *component.Writer) { w.Borrow(a) }); err == nil || !strings.Contains(err.Error(), "mismatched resource types") {
		t.Fatalf("acc of another instance: %v", err)
	}
	if _, err := resCall(i1, "total-of", func(w *component.Writer) { w.Borrow(a) }); err == nil {
		t.Fatal("the store is usable after a failed call")
	}

	// From another InstancePre's instance, in a new store.
	s2 := r.store()
	j1, err := r.pre.Instantiate(context.Background(), s2)
	if err != nil {
		t.Fatal(err)
	}
	j2, err := pre2.Instantiate(context.Background(), s2)
	if err != nil {
		t.Fatal(err)
	}
	d := resNewAcc(t, j1, 4)
	if d.Type() != pt || d.Instance() != j1 {
		t.Fatal("j1's handle")
	}
	if _, err := resCall(j2, "total-of", func(w *component.Writer) { w.Borrow(d) }); err == nil || !strings.Contains(err.Error(), "mismatched resource types") {
		t.Fatalf("acc of another InstancePre: %v", err)
	}
}

// pre.Resource of a Go type the component re-exports (api uses
// host.counter) agrees with inst.Resource: both return the Go type.
func TestResourcePreReexportedGoType(t *testing.T) {
	r := newResEnv(t)
	_, inst := r.instance()
	it, err := inst.Resource(resAPI, "counter")
	if err != nil || it != resCounterType {
		t.Fatalf("inst: %p %v", it, err)
	}
	if pt, err := r.pre.Resource(resAPI, "counter"); err == nil && pt != it {
		t.Fatalf("pre.Resource(counter) = %p %+v, inst.Resource = %p", pt, pt, it)
	}
}

// pre.Resource works after the InstancePre is closed while its instances
// live, and fails once nothing holds it.
func TestResourcePreClosed(t *testing.T) {
	r := newResEnv(t)
	pre, err := r.l.InstantiatePre(r.c)
	if err != nil {
		t.Fatal(err)
	}
	s := r.store()
	inst, err := pre.Instantiate(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	pre.Close()
	if _, err := pre.Instantiate(context.Background(), s); !errors.Is(err, watigo.ErrClosed) {
		t.Fatalf("Instantiate after Close: %v", err)
	}
	it, err := inst.Resource(resAPI, "acc")
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := pre.Resource(resAPI, "acc"); err != nil || pt != it {
		t.Fatalf("pre.Resource while an instance lives: %p %v, want %p", pt, err, it)
	}
	if h := resNewAcc(t, inst, 0); h.Type() != it || h.Instance() != inst {
		t.Fatal("handle of a closed InstancePre's instance")
	}
}

// Closing a store drops the Go implementations its guests own, and detaches
// those Go owns.
func TestResourceStoreClose(t *testing.T) {
	r := newResEnv(t)
	s, inst := r.instance()
	mine := component.NewResource(resCounterType, &resCounter{drops: &r.drops})
	resMustCall(t, inst, "bump", func(w *component.Writer) { w.Borrow(mine); w.U32(0) })
	resMustCall(t, inst, "keep", func(w *component.Writer) {
		w.Own(component.NewResource(resCounterType, &resCounter{drops: &r.drops}))
	})
	if r.drops != 0 {
		t.Fatalf("drops = %d before Close", r.drops)
	}
	s.Close()
	if r.drops != 1 {
		t.Fatalf("drops = %d, want 1 (the guest's)", r.drops)
	}
	if _, err := resCall(inst, "live", nil); !errors.Is(err, watigo.ErrClosed) {
		t.Fatalf("call after store close: %v", err)
	}
	// mine still works, in another store.
	_, inst2 := r.instance()
	if n := resU32(resMustCall(t, inst2, "bump", func(w *component.Writer) { w.Borrow(mine); w.U32(1) })); n != 2 {
		t.Fatalf("bump in the second store: %d", n)
	}
	if err := mine.Close(context.Background()); err != nil || r.drops != 2 {
		t.Fatal(err, r.drops)
	}
}

// Handles in lists: lowered and lifted through memory.
func TestResourceLists(t *testing.T) {
	r := newResEnv(t)
	s, inst := r.instance()
	acc, err := inst.Resource(resAPI, "acc")
	if err != nil {
		t.Fatal(err)
	}
	// readOwns reads a list<own<_>> result.
	readOwns := func(fr *component.Frame) []component.Handle {
		t.Helper()
		rd := fr.Results()
		n, er := rd.List(resOwnLayout)
		var hs []component.Handle
		for range n {
			hs = append(hs, er.Own())
		}
		if err := rd.Err(); err != nil {
			t.Fatal(err)
		}
		return hs
	}

	// Guest resources.
	accs := readOwns(resMustCall(t, inst, "make-accs", func(w *component.Writer) { w.U32(4) }))
	if len(accs) != 4 {
		t.Fatalf("make-accs: %d", len(accs))
	}
	for _, h := range accs {
		if h.Type() != acc || h.Instance() != inst || h.Borrowed() || h.Impl() != nil {
			t.Fatalf("acc %+v", h)
		}
	}
	fr := resMustCall(t, inst, "sum-accs", func(w *component.Writer) {
		ew := w.List(resBorrowLayout, len(accs))
		for _, h := range accs {
			ew.Borrow(h)
		}
	})
	if n := resU64(fr); n != 0+1+2+3 {
		t.Fatalf("sum-accs %d", n)
	}
	if n := resU64(resMustCall(t, inst, "sum-accs", func(w *component.Writer) { w.List(resBorrowLayout, 0) })); n != 0 {
		t.Fatalf("sum-accs of none %d", n)
	}
	for _, h := range accs {
		if err := h.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := resU32(resMustCall(t, inst, "live", nil)); n != 0 {
		t.Fatalf("live %d", n)
	}

	// Go implementations.
	ctrs := readOwns(resMustCall(t, inst, "make-counters", func(w *component.Writer) { w.U32(3) }))
	if len(ctrs) != 3 {
		t.Fatalf("make-counters: %d", len(ctrs))
	}
	for i, h := range ctrs {
		if h.Type() != resCounterType || h.Instance() != nil || h.Impl().(*resCounter).n != uint32(i) {
			t.Fatalf("counter %d: %+v", i, h)
		}
	}
	fr = resMustCall(t, inst, "sum-counters", func(w *component.Writer) {
		ew := w.List(resOwnLayout, len(ctrs))
		for _, h := range ctrs {
			ew.Own(h)
		}
	})
	if n := resU32(fr); n != 0+1+2 || r.drops != 3 {
		t.Fatalf("sum-counters %d, drops %d", n, r.drops)
	}
	for _, h := range ctrs {
		if err := h.Close(context.Background()); !errors.Is(err, component.ErrMoved) {
			t.Fatalf("close after move: %v", err)
		}
	}
	// A moved handle in a list fails the call before it is made.
	if _, err := resCall(inst, "sum-counters", func(w *component.Writer) {
		ew := w.List(resOwnLayout, 1)
		ew.Own(ctrs[0])
	}); !errors.Is(err, component.ErrMoved) {
		t.Fatalf("moved handle in a list: %v", err)
	}
	// Nothing is left in the store to drop: each was dropped once.
	s.Close()
	if r.drops != 3 {
		t.Fatalf("drops = %d after the store closed", r.drops)
	}
}

// An empty list in an export's results has the dangling pointer 8 in its
// tape slot (wasmtime/Rust's aligned non-null pointer for an empty list).
// Reader.List turns it into an unsafe.Pointer whatever the length, which
// checkptr (-race, -d=checkptr) rejects with a fatal "pointer arithmetic
// computed bad pointer value". Writer.List special-cases n == 0; Reader.List
// should too.
func TestResourceListsEmptyResult(t *testing.T) {
	r := newResEnv(t)
	_, inst := r.instance()
	fr := resMustCall(t, inst, "make-accs", func(w *component.Writer) { w.U32(0) })
	rd := fr.Results()
	if n, _ := rd.List(resOwnLayout); n != 0 || rd.Err() != nil {
		t.Fatalf("make-accs 0: %d %v", n, rd.Err())
	}
}

// An own handle is read once: the first read takes it, and a second fails,
// rather than making a second owner.
func TestResourceOwnReadOnce(t *testing.T) {
	r := newResEnv(t)
	_, inst := r.instance()
	ctx := context.Background()

	// Implemented in Go.
	fr := resMustCall(t, inst, "pass", func(w *component.Writer) {
		w.Own(component.NewResource(resCounterType, &resCounter{n: 7, drops: &r.drops}))
	})
	r1, r2 := fr.Results(), fr.Results()
	h := r1.Own()
	if err := r1.Err(); err != nil {
		t.Fatal(err)
	}
	if r2.Own(); r2.Err() == nil || !strings.Contains(r2.Err().Error(), "read twice") {
		t.Fatalf("second read: %v", r2.Err())
	}
	if err := h.Close(ctx); err != nil || r.drops != 1 {
		t.Fatalf("close: %v, drops %d", err, r.drops)
	}

	// Implemented by the guest.
	fr = resMustCall(t, inst, "[constructor]acc", func(w *component.Writer) { w.U64(5) })
	r1, r2 = fr.Results(), fr.Results()
	a := r1.Own()
	if r2.Own(); r2.Err() == nil {
		t.Fatal("a guest handle read twice")
	}
	if err := a.Close(ctx); err != nil {
		t.Fatal(err)
	}
	c := resNewAcc(t, inst, 1000) // may reuse a's slot
	if n := resU64(resMustCall(t, inst, "total-of", func(w *component.Writer) { w.Borrow(c) })); n != 1000 {
		t.Fatalf("total-of = %d", n)
	}

	// Through the reflective decoder: what it reads is Go's, so the next
	// call doesn't drop it as unread.
	newAcc, err := component.Bind[func(context.Context, *component.Instance, uint64) (component.Handle, error)](r.pre, resAPI, "[constructor]acc")
	if err != nil {
		t.Fatal(err)
	}
	d, err := newAcc(ctx, inst, 9)
	if err != nil {
		t.Fatal(err)
	}
	if n := resU64(resMustCall(t, inst, "total-of", func(w *component.Writer) { w.Borrow(d) })); n != 9 {
		t.Fatalf("total-of a decoded acc = %d", n)
	}
}

// A Go resource lent to a call as a borrow can't be closed, or passed as an
// own, until the call returns; nor can a guest drop it.
func TestResourceLent(t *testing.T) {
	r := newResEnv(t)
	_, inst := r.instance()
	ctx := context.Background()
	var dropsA int
	a := component.NewResource(resCounterType, &resCounter{n: 100, drops: &dropsA})
	var closeErr, ownErr error
	r.onAdd = func() {
		closeErr = a.Close(ctx)
		_, ownErr = resCall(inst, "keep", func(w *component.Writer) { w.Own(a) })
	}
	n := resU32(resMustCall(t, inst, "bump", func(w *component.Writer) { w.Borrow(a); w.U32(1) }))
	if !errors.Is(closeErr, component.ErrLent) || !errors.Is(ownErr, component.ErrLent) {
		t.Fatalf("while lent: close %v, own %v", closeErr, ownErr)
	}
	if n != 102 || dropsA != 0 {
		t.Fatalf("bump = %d, drops %d", n, dropsA)
	}
	// The call returned: the lend is over.
	if err := a.Close(ctx); err != nil || dropsA != 1 {
		t.Fatalf("close after the call: %v, drops %d", err, dropsA)
	}

	// A call that never runs lends nothing.
	b := component.NewResource(resCounterType, &resCounter{drops: &dropsA})
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	f, err := inst.Func(resAPI, "bump")
	if err != nil {
		t.Fatal(err)
	}
	fr, err := f.Begin()
	if err != nil {
		t.Fatal(err)
	}
	w := fr.Args()
	w.Borrow(b)
	w.U32(1)
	if err := fr.Call(cctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := b.Close(ctx); err != nil {
		t.Fatalf("close after a call that didn't run: %v", err)
	}
}

// An own passed to a call that never reaches the guest is still the
// caller's.
func TestResourceOwnKeptByFailedCall(t *testing.T) {
	r := newResEnv(t)
	s, inst := r.instance()
	ctx := context.Background()
	done, cancel := context.WithCancel(ctx)
	cancel()
	// begin starts a call of name with an own argument, h.
	begin := func(name string, h component.Handle) *component.Frame {
		t.Helper()
		f, err := inst.Func(resAPI, name)
		if err != nil {
			t.Fatal(err)
		}
		fr, err := f.Begin()
		if err != nil {
			t.Fatal(err)
		}
		w := fr.Args()
		w.Own(h)
		return fr
	}
	newCounter := func() component.Handle {
		return component.NewResource(resCounterType, &resCounter{drops: &r.drops})
	}

	// The context is done: the guest never gets h, and h can be passed
	// again.
	h := newCounter()
	if err := begin("keep", h).Call(done); !errors.Is(err, context.Canceled) {
		t.Fatalf("keep under a done context: %v", err)
	}
	resMustCall(t, inst, "keep", func(w *component.Writer) { w.Own(h) })
	resMustCall(t, inst, "drop-kept", nil)
	if r.drops != 1 {
		t.Fatalf("drops = %d after the guest dropped it", r.drops)
	}

	// The same for a guest's resource.
	a := resNewAcc(t, inst, 4)
	if err := begin("consume", a).Call(done); !errors.Is(err, context.Canceled) {
		t.Fatalf("consume under a done context: %v", err)
	}
	if n := resU64(resMustCall(t, inst, "consume", func(w *component.Writer) { w.Own(a) })); n != 4 {
		t.Fatalf("consume = %d", n)
	}

	// A later argument doesn't encode: here, the same handle again.
	h = newCounter()
	if _, err := resCall(inst, "sum-counters", func(w *component.Writer) {
		ew := w.List(resOwnLayout, 2)
		ew.Own(h)
		ew.Own(h)
	}); !errors.Is(err, component.ErrMoved) {
		t.Fatalf("the same own twice: %v", err)
	}
	if err := h.Close(ctx); err != nil || r.drops != 2 {
		t.Fatalf("close after the call failed: %v, drops %d", err, r.drops)
	}

	// A frame never called gives its owns back at the next call.
	h = newCounter()
	begin("keep", h)
	resMustCall(t, inst, "live", nil)
	if err := h.Close(ctx); err != nil || r.drops != 3 {
		t.Fatalf("close after an abandoned call: %v, drops %d", err, r.drops)
	}

	// A frame never called gives its owns back when the store closes too:
	// they stay Go's, and usable.
	h = newCounter()
	begin("keep", h)

	// Nothing else was left in the store.
	s.Close()
	if r.drops != 3 {
		t.Fatalf("drops = %d after the store closed", r.drops)
	}
	if err := h.Close(ctx); err != nil || r.drops != 4 {
		t.Fatalf("close of an own in a frame never called, after the store closed: %v, drops %d", err, r.drops)
	}
}

type panicDropper struct{}

func (panicDropper) Drop() { panic("drop") }

// A Drop that panics doesn't keep the others from running: the panic goes
// on once they have.
func TestDropAllAfterPanic(t *testing.T) {
	var drops int
	c := &resCounter{drops: &drops}
	p := func() (p any) {
		defer func() { p = recover() }()
		component.DropAll([]any{c, panicDropper{}, c, panicDropper{}, c})
		return nil
	}()
	if p != "drop" || drops != 3 {
		t.Fatalf("panic %v, %d drops; want the Drop's panic, and 3 drops", p, drops)
	}
}

// Own handles in results that Go never reads are dropped once the results
// go away: at the next call at the same depth.
func TestResourceUnreadResultsDropped(t *testing.T) {
	r := newResEnv(t)
	_, inst := r.instance()
	ctx := context.Background()
	for range 100 {
		resMustCall(t, inst, "[constructor]acc", func(w *component.Writer) { w.U64(1) })
		resMustCall(t, inst, "pass", func(w *component.Writer) {
			w.Own(component.NewResource(resCounterType, &resCounter{drops: &r.drops}))
		})
	}
	if n := resU32(resMustCall(t, inst, "live", nil)); n != 0 {
		t.Fatalf("%d accs alive", n)
	}
	if r.drops != 100 {
		t.Fatalf("%d counters dropped", r.drops)
	}

	// Lists, read in part: the elements are in the blob's arena.
	r.drops = 0
	fr := resMustCall(t, inst, "make-accs", func(w *component.Writer) { w.U32(5) })
	rd := fr.Results()
	_, el := rd.List(resOwnLayout)
	first := el.Own()
	fr = resMustCall(t, inst, "make-counters", func(w *component.Writer) { w.U32(5) })
	rd = fr.Results()
	_, el = rd.List(resOwnLayout)
	el.Own()
	if n := resU32(resMustCall(t, inst, "live", nil)); n != 1 {
		t.Fatalf("%d accs alive, want the one read", n)
	}
	if r.drops != 4 {
		t.Fatalf("%d counters dropped, want the 4 unread", r.drops)
	}
	if err := first.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// dropHook is a Go resource whose Drop runs f, once.
type dropHook struct{ f func() }

func (d *dropHook) Drop() {
	if f := d.f; f != nil {
		d.f = nil
		f()
	}
}

// A Drop that Begin runs, for an own the last call returned unread, may call
// into the store: the call Begin starts still runs its own function.
func TestDropReentersBegin(t *testing.T) {
	r := newResEnv(t)
	_, inst := r.instance()
	var called bool
	resMustCall(t, inst, "pass", func(w *component.Writer) {
		w.Own(component.NewResource(resCounterType, &dropHook{func() {
			resMustCall(t, inst, "live", nil)
			called = true
		}}))
	})
	fr := resMustCall(t, inst, "make", func(w *component.Writer) { w.U32(41) })
	h := resOwn(t, fr)
	if !called {
		t.Error("the Drop didn't call live")
	}
	if h.Type() != resCounterType {
		t.Errorf("make returned %v, want a counter", h.Type())
	}
}

// A Drop that Close runs, for a Go resource a guest still owns, finds the
// store closed if it calls into it.
func TestDropDuringClose(t *testing.T) {
	r := newResEnv(t)
	s, inst := r.instance()
	resMustCall(t, inst, "live", nil) // the frame has an arena and a tape
	var err error
	resMustCall(t, inst, "keep", func(w *component.Writer) {
		w.Own(component.NewResource(resCounterType, &dropHook{func() {
			_, err = resCall(inst, "make-accs", func(w *component.Writer) { w.U32(50) })
		}}))
	})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(err, watigo.ErrClosed) {
		t.Errorf("a call from Drop during Close: %v, want ErrClosed", err)
	}
}

// A Drop that panics during Close leaves the store closed: closing it again
// does nothing.
func TestCloseAfterDropPanics(t *testing.T) {
	r := newResEnv(t)
	s, inst := r.instance()
	resMustCall(t, inst, "keep", func(w *component.Writer) {
		w.Own(component.NewResource(resCounterType, &dropHook{func() { panic("drop failed") }}))
	})
	func() {
		defer func() {
			if recover() == nil {
				t.Error("Close didn't pass on the Drop's panic")
			}
		}()
		s.Close()
	}()
	if err := s.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if _, err := resCall(inst, "live", nil); !errors.Is(err, watigo.ErrClosed) {
		t.Errorf("call after Close: %v, want ErrClosed", err)
	}
}

// A Drop may close the store it's dropped from: it's closed already.
func TestCloseFromDrop(t *testing.T) {
	r := newResEnv(t)
	s, inst := r.instance()
	var err error
	resMustCall(t, inst, "keep", func(w *component.Writer) {
		w.Own(component.NewResource(resCounterType, &dropHook{func() { err = s.Close() }}))
	})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err != nil {
		t.Errorf("Close from Drop: %v", err)
	}
}

// Limits.Handles caps the handles a store's instances hold: making more
// fails the call.
func TestResourceHandleLimit(t *testing.T) {
	r := newResEnv(t)
	s := watigo.NewStore(r.e, watigo.WithLimits(watigo.Limits{Handles: 10}))
	defer s.Close()
	inst, err := r.pre.Instantiate(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	var made int
	for ; made < 20; made++ {
		fr, err := resCall(inst, "[constructor]acc", func(w *component.Writer) { w.U64(0) })
		if err != nil {
			if !strings.Contains(err.Error(), "handle limit") {
				t.Fatalf("constructor %d: %v, want the handle limit", made, err)
			}
			break
		}
		resOwn(t, fr)
	}
	if made == 0 || made == 20 {
		t.Fatalf("made %d resources under a limit of 10 handles", made)
	}
	// Without the limit, the default allows them.
	_, inst = r.instance()
	for range 20 {
		resNewAcc(t, inst, 0)
	}
}
