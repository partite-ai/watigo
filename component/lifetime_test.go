//go:build (arm64 || amd64) && (darwin || linux || windows)

package component_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/component/types"
	"github.com/partite-ai/watigo/internal/testenv"
)

// Lifetimes: closing linkers, pre-instantiations and stores, and what
// outlives what.

var (
	blPointType = types.Record{Name: "point", Fields: []types.Field{{Name: "x", Type: types.S32}, {Name: "y", Type: types.S32}}}

	blTypeHostLog    = &types.Func{Params: []types.Param{{Name: "msg", Type: types.String}}}
	blTypeHostScale  = &types.Func{Params: []types.Param{{Name: "p", Type: blPointType}, {Name: "k", Type: types.S32}}, Result: blPointType}
	blTypeHostAddOne = &types.Func{Params: []types.Param{{Name: "x", Type: types.U32}}, Result: types.U32}

	blTypeAPIAdd        = &types.Func{Params: []types.Param{{Name: "a", Type: types.U32}, {Name: "b", Type: types.U32}}, Result: types.U32}
	blTypeAPIGreet      = &types.Func{Params: []types.Param{{Name: "name", Type: types.String}}, Result: types.String}
	blTypeAPISum        = &types.Func{Params: []types.Param{{Name: "xs", Type: types.List{Elem: types.U32}}}, Result: types.U64}
	blTypeAPIEchoBytes  = &types.Func{Params: []types.Param{{Name: "b", Type: types.List{Elem: types.U8}}}, Result: types.List{Elem: types.U8}}
	blTypeAPICallAddOne = &types.Func{Params: []types.Param{{Name: "n", Type: types.U32}}, Result: types.U32}
	blTypeAPICallLog    = &types.Func{Params: []types.Param{{Name: "msg", Type: types.String}, {Name: "n", Type: types.U32}}}
	blTypeAPITransform  = &types.Func{Params: []types.Param{{Name: "p", Type: blPointType}, {Name: "k", Type: types.S32}}, Result: blPointType}
	blTypeAPIDescribe   = &types.Func{
		Params: []types.Param{
			{Name: "c", Type: types.Enum{Name: "color", Cases: []string{"red", "green", "blue"}}},
			{Name: "s", Type: types.Variant{Name: "shape", Cases: []types.Case{{Name: "circle", Type: types.F64}, {Name: "square", Type: types.F64}, {Name: "none"}}}},
			{Name: "p", Type: types.Flags{Name: "perms", Flags: []string{"read", "write", "exec"}}},
			{Name: "o", Type: types.Option{Elem: types.String}},
		},
		Result: types.Result{Ok: types.String, Err: types.U32},
	}
)

// blAPIExports are watigo:test/api's functions other than the echo ones,
// with their types.
var blAPIExports = []struct {
	name string
	ty   *types.Func
}{
	{"add", blTypeAPIAdd},
	{"greet", blTypeAPIGreet},
	{"sum", blTypeAPISum},
	{"echo-bytes", blTypeAPIEchoBytes},
	{"call-add-one", blTypeAPICallAddOne},
	{"call-log", blTypeAPICallLog},
	{"transform", blTypeAPITransform},
	{"describe", blTypeAPIDescribe},
}

// blAPI is watigo:test/api bound to one instance with the call API, as
// generated code does.
type blAPI struct {
	add, greet, sum, echoBytes, callAddOne, callLog, transform, describe *component.Func
}

func (a *blAPI) fields() []**component.Func {
	return []**component.Func{&a.add, &a.greet, &a.sum, &a.echoBytes, &a.callAddOne, &a.callLog, &a.transform, &a.describe}
}

// blBindAPI looks up and checks the instance's exports by name.
func blBindAPI(inst *component.Instance) (*blAPI, error) {
	a := &blAPI{}
	for i, dst := range a.fields() {
		x := blAPIExports[i]
		f, err := inst.Func(blAPIIface, x.name)
		if err != nil {
			return nil, err
		}
		if err := f.Check(x.ty); err != nil {
			return nil, fmt.Errorf("%s#%s: %w", blAPIIface, x.name, err)
		}
		*dst = f
	}
	return a, nil
}

func (a *blAPI) Add(ctx context.Context, x, y uint32) (uint32, error) {
	fr, err := a.add.Begin()
	if err != nil {
		return 0, err
	}
	w := fr.Args()
	w.U32(x)
	w.U32(y)
	if err := fr.Call(context.Background()); err != nil {
		return 0, err
	}
	r := fr.Results()
	return r.U32(), nil
}

func (a *blAPI) Greet(ctx context.Context, name string) (string, error) {
	fr, err := a.greet.Begin()
	if err != nil {
		return "", err
	}
	w := fr.Args()
	w.String(name)
	if err := fr.Call(context.Background()); err != nil {
		return "", err
	}
	r := fr.Results()
	return r.String(), nil
}

func (a *blAPI) CallAddOne(ctx context.Context, n uint32) (uint32, error) {
	fr, err := a.callAddOne.Begin()
	if err != nil {
		return 0, err
	}
	w := fr.Args()
	w.U32(n)
	if err := fr.Call(context.Background()); err != nil {
		return 0, err
	}
	r := fr.Results()
	return r.U32(), nil
}

// blAPIPre is watigo:test/api looked up and type-checked once, for every
// instance of an InstancePre: the two-stage shape generated bindings use.
type blAPIPre struct {
	xs [8]*component.FuncIndex
}

func blNewAPIPre(pre *component.InstancePre) (*blAPIPre, error) {
	p := &blAPIPre{}
	for i, e := range blAPIExports {
		x, err := pre.Func(blAPIIface, e.name)
		if err != nil {
			return nil, err
		}
		if err := x.Check(e.ty); err != nil {
			return nil, fmt.Errorf("%s#%s: %w", blAPIIface, e.name, err)
		}
		p.xs[i] = x
	}
	return p, nil
}

// Bind binds the functions of one instance: no lookups, no type checks.
func (p *blAPIPre) Bind(inst *component.Instance) *blAPI {
	a := &blAPI{}
	for i, dst := range a.fields() {
		*dst = inst.FuncAt(p.xs[i])
	}
	return a
}

// blDefineStateless defines log, scale and add-one with the call API.
func blDefineStateless(tb testing.TB, l *component.Linker, addOne component.HostFunc) {
	tb.Helper()
	for _, err := range []error{
		l.DefineFunc(blHostIface, "log", blTypeHostLog, func(context.Context, *component.HostCall) error { return nil }),
		l.DefineFunc(blHostIface, "scale", blTypeHostScale, func(ctx context.Context, h *component.HostCall) error {
			r, w := h.Args(), h.Results()
			x, y, k := r.S32(), r.S32(), r.S32()
			w.S32(x * k)
			w.S32(y * k)
			return nil
		}),
		l.DefineFunc(blHostIface, "add-one", blTypeHostAddOne, addOne),
	} {
		if err != nil {
			tb.Fatal(err)
		}
	}
}

func blAddOne(ctx context.Context, h *component.HostCall) error {
	r, w := h.Args(), h.Results()
	w.U32(r.U32() + 1)
	return nil
}

// blStatelessLinker defines the guest's imports with functions that keep no
// state, so the linker can be shared by goroutines.
func blStatelessLinker(tb testing.TB, e *watigo.Engine) *component.Linker {
	tb.Helper()
	l := component.NewLinker(e)
	blDefineStateless(tb, l, blAddOne)
	// The echo functions and take-strings keep no state.
	blDefineHost(tb, l, &blBindHost{}, "log", "scale", "add-one")
	return l
}

func blNewPre(tb testing.TB, e *watigo.Engine, l *component.Linker) (*component.InstancePre, *blAPIPre) {
	tb.Helper()
	c := testenv.Component(tb, e, "guest")
	defer c.Close()
	pre, err := l.InstantiatePre(c)
	if err != nil {
		tb.Fatal(err)
	}
	ap, err := blNewAPIPre(pre)
	if err != nil {
		tb.Fatal(err)
	}
	return pre, ap
}

func TestInstancePre(t *testing.T) {
	e := testenv.MustEngine(t)
	l := blStatelessLinker(t, e)
	pre, ap := blNewPre(t, e, l)
	// The linker isn't needed after pre-instantiation.
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		s := watigo.NewStore(e)
		inst, err := pre.Instantiate(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		if inst.Pre() != pre || inst.Store() != s {
			t.Fatal("Pre or Store")
		}
		api := ap.Bind(inst)
		if r, err := api.Add(context.Background(), 40, 2); err != nil || r != 42 {
			t.Fatal(r, err)
		}
		if r, err := api.Greet(context.Background(), "pre"); err != nil || r != "hello, pre!" {
			t.Fatal(r, err)
		}
		if r, err := api.CallAddOne(context.Background(), 10); err != nil || r != 10 { // calls the host
			t.Fatal(r, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}

	// A type mismatch is reported once, at lookup.
	x, err := pre.Func(blAPIIface, "add")
	if err != nil {
		t.Fatal(err)
	}
	if err := x.Check(blTypeAPIGreet); err == nil {
		t.Fatal("Check accepted the wrong type")
	}
	if !types.EqualFunc(x.Type(), blTypeAPIAdd) {
		t.Fatal(x.Type())
	}
	if _, err := pre.Func(blAPIIface, "nope"); err == nil {
		t.Fatal("found a function that doesn't exist")
	}

	// An instance outlives its InstancePre, and the InstancePre's lookups
	// keep working while it does.
	s := watigo.NewStore(e)
	defer s.Close()
	inst, err := pre.Instantiate(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if err := pre.Close(); err != nil {
		t.Fatal(err)
	}
	if err := pre.Close(); err != nil {
		t.Fatal("second Close:", err)
	}
	api := ap.Bind(inst) // FuncIndexes stay valid
	if r, err := api.CallAddOne(context.Background(), 5); err != nil || r != 5 {
		t.Fatal(r, err)
	}
	s2 := watigo.NewStore(e)
	defer s2.Close()
	if _, err := pre.Instantiate(context.Background(), s2); !errors.Is(err, watigo.ErrClosed) {
		t.Fatal(err)
	}
	if _, err := pre.Func(blAPIIface, "add"); err != nil {
		t.Fatal("Func with an instance left:", err)
	}
	add, err := component.Bind[func(context.Context, *component.Instance, uint32, uint32) (uint32, error)](pre, blAPIIface, "add")
	if err != nil {
		t.Fatal("Bind with an instance left:", err)
	}
	if r, err := add(context.Background(), inst, 1, 2); err != nil || r != 3 {
		t.Fatal(r, err)
	}
	// Once the last instance's store closes, the InstancePre is gone.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := pre.Func(blAPIIface, "add"); !errors.Is(err, watigo.ErrClosed) {
		t.Fatal(err)
	}
	if _, err := add(context.Background(), inst, 1, 2); !errors.Is(err, watigo.ErrClosed) {
		t.Fatal(err)
	}
}

func TestStoreClose(t *testing.T) {
	e := testenv.MustEngine(t)
	l := blStatelessLinker(t, e)
	defer l.Close()
	c := testenv.Component(t, e, "guest")
	defer c.Close()
	s := watigo.NewStore(e)
	inst, err := l.Instantiate(context.Background(), s, c)
	if err != nil {
		t.Fatal(err)
	}
	api, err := blBindAPI(inst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.Greet(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	x, err := inst.Pre().Func(blAPIIface, "add")
	if err != nil {
		t.Fatal(err)
	}
	add, err := component.Bind[func(context.Context, *component.Instance, uint32, uint32) (uint32, error)](inst.Pre(), blAPIIface, "add")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal("second Close:", err)
	}
	if _, err := api.Add(context.Background(), 1, 2); !errors.Is(err, watigo.ErrClosed) {
		t.Fatal(err)
	}
	if _, err := add(context.Background(), inst, 1, 2); !errors.Is(err, watigo.ErrClosed) {
		t.Fatal(err)
	}
	if _, err := inst.FuncAt(x).Begin(); !errors.Is(err, watigo.ErrClosed) {
		t.Fatal(err)
	}
	if _, err := inst.Func(blAPIIface, "add"); !errors.Is(err, watigo.ErrClosed) {
		t.Fatal(err)
	}
	if _, err := l.Instantiate(context.Background(), s, c); !errors.Is(err, watigo.ErrClosed) {
		t.Fatal(err)
	}
	if err := component.SetHostcallFuel(s, 1); !errors.Is(err, watigo.ErrClosed) {
		t.Fatal(err)
	}
}

// Closing a store from inside one of its host functions is refused.
func TestStoreCloseInHostCall(t *testing.T) {
	e := testenv.MustEngine(t)
	l := component.NewLinker(e)
	defer l.Close()
	var closeErr error
	var called *watigo.Store
	blDefineStateless(t, l, func(ctx context.Context, h *component.HostCall) error {
		called = h.Store()
		closeErr = h.Store().Close()
		return blAddOne(ctx, h)
	})
	blDefineHost(t, l, &blBindHost{}, "log", "scale", "add-one")
	c := testenv.Component(t, e, "guest")
	defer c.Close()
	s := watigo.NewStore(e)
	defer s.Close()
	inst, err := l.Instantiate(context.Background(), s, c)
	if err != nil {
		t.Fatal(err)
	}
	api, err := blBindAPI(inst)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := api.CallAddOne(context.Background(), 1); err != nil || r != 1 {
		t.Fatal(r, err)
	}
	if called != s {
		t.Fatal("HostCall.Store isn't the calling store")
	}
	if !errors.Is(closeErr, watigo.ErrStoreBusy) {
		t.Fatal("Close inside a host call:", closeErr)
	}
	if r, err := api.Add(context.Background(), 1, 2); err != nil || r != 3 { // still open
		t.Fatal(r, err)
	}
}

// Host functions are freed once nothing that can call them is left, and
// their ids are reused.
func TestComponentHostsFreed(t *testing.T) {
	e := testenv.MustEngine(t)
	before := component.BLLiveHostFuncs()
	l := blStatelessLinker(t, e)
	defined := component.BLLiveHostFuncs() - before
	if defined == 0 {
		t.Fatal("no host functions registered")
	}
	pre, ap := blNewPre(t, e, l)
	s := watigo.NewStore(e)
	inst, err := pre.Instantiate(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	pre.Close()
	if n := component.BLLiveHostFuncs() - before; n != defined {
		t.Fatalf("%d host functions live with a store still open, want %d", n, defined)
	}
	if r, err := ap.Bind(inst).CallAddOne(context.Background(), 3); err != nil || r != 3 {
		t.Fatal(r, err)
	}
	s.Close()
	if n := component.BLLiveHostFuncs() - before; n != 0 {
		t.Fatalf("%d host functions live after closing everything", n)
	}

	// Ids are reused: the registry doesn't grow.
	size := component.BLHostRegistrySize()
	for range 10 {
		blStatelessLinker(t, e).Close()
	}
	if n := component.BLHostRegistrySize(); n != size {
		t.Fatalf("registry grew from %d to %d", size, n)
	}
}

// A store's memory is returned when it is closed.
func TestStoreCloseFreesMemory(t *testing.T) {
	e := testenv.MustEngine(t)
	l := blStatelessLinker(t, e)
	defer l.Close()
	pre, ap := blNewPre(t, e, l)
	defer pre.Close()
	cycle := func() {
		s := watigo.NewStore(e)
		inst, err := pre.Instantiate(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ap.Bind(inst).Greet(context.Background(), "x"); err != nil {
			t.Fatal(err)
		}
		s.Close()
	}
	for range 10 { // warm up pools and caches
		cycle()
	}
	m0, threads0 := component.BLBlobMappings(), component.BLPooledThreads()
	if m0 == 0 || threads0 == 0 { // the counters see internal/rt's state
		t.Fatalf("%d blob mappings, %d pooled native stacks after 10 stores", m0, threads0)
	}
	for range 500 {
		cycle()
	}
	if m, n := component.BLBlobMappings(), component.BLPooledThreads(); m > m0+4 || n > threads0+1 {
		t.Fatalf("after 500 stores: %d blob mappings (was %d), %d pooled native stacks (was %d)", m, m0, n, threads0)
	}
}

// Many goroutines instantiate one InstancePre.
func TestInstancePreConcurrent(t *testing.T) {
	e := testenv.MustEngine(t)
	l := blStatelessLinker(t, e)
	pre, ap := blNewPre(t, e, l)
	defer pre.Close()
	l.Close()
	greet, err := component.Bind[func(context.Context, *component.Instance, string) (string, error)](pre, blAPIIface, "greet")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 20 {
				s := watigo.NewStore(e)
				inst, err := pre.Instantiate(context.Background(), s)
				if err != nil {
					t.Error(err)
					return
				}
				api := ap.Bind(inst)
				if r, err := api.Greet(context.Background(), "x"); err != nil || r != "hello, x!" {
					t.Error(r, err)
				}
				if r, err := api.CallAddOne(context.Background(), 100); err != nil || r != 100 {
					t.Error(r, err)
				}
				if r, err := greet(context.Background(), inst, "y"); err != nil || r != "hello, y!" {
					t.Error(r, err)
				}
				s.Close()
			}
		})
	}
	wg.Wait()
}

// BenchmarkInstantiate is one request's setup: a store, an instance and its
// eight exports, then Close.
func BenchmarkInstantiate(b *testing.B) {
	e := testenv.MustEngine(b)
	l := blStatelessLinker(b, e)
	defer l.Close()
	c := testenv.Component(b, e, "guest")
	defer c.Close()
	b.Run("direct", func(b *testing.B) {
		for b.Loop() {
			s := watigo.NewStore(e)
			inst, err := l.Instantiate(context.Background(), s, c)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := blBindAPI(inst); err != nil {
				b.Fatal(err)
			}
			s.Close()
		}
	})
	b.Run("pre", func(b *testing.B) {
		pre, ap := blNewPre(b, e, l)
		defer pre.Close()
		for b.Loop() {
			s := watigo.NewStore(e)
			inst, err := pre.Instantiate(context.Background(), s)
			if err != nil {
				b.Fatal(err)
			}
			ap.Bind(inst)
			s.Close()
		}
	})
}

// An index from one component, used with another's instance, panics with a
// clear message instead of finding the wrong function.
func TestFuncAtOtherComponent(t *testing.T) {
	e := testenv.MustEngine(t)
	l := blStatelessLinker(t, e)
	defer l.Close()
	preA, apA := blNewPre(t, e, l)
	defer preA.Close()
	preB, _ := blNewPre(t, e, l) // the same file, loaded again: another component
	defer preB.Close()
	s := watigo.NewStore(e)
	defer s.Close()
	inst, err := preB.Instantiate(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if r, _ := recover().(string); !strings.Contains(r, "another component") {
			t.Fatal("recovered:", r)
		}
	}()
	inst.FuncAt(apA.xs[0])
}
