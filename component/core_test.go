//go:build (arm64 || amd64) && (darwin || linux || windows)

package component_test

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/component/types"
	"github.com/partite-ai/watigo/internal/testenv"
)

const (
	coreHostIface = "watigo:test/host"
	coreAPIIface  = "watigo:test/api"
)

// coreDyn is the fully dynamic form of a bound export.
type coreDyn = func(context.Context, *component.Instance, ...any) (any, error)

// coreTestHost implements watigo:test/host.
type coreTestHost struct {
	logs  []string
	adds  int
	gc    bool  // collect garbage in Scale
	fail  error // AddOne's error, for the hosts that can return one
	panic any   // AddOne panics with it, if not nil
}

func (h *coreTestHost) Log(ctx context.Context, m string) { h.logs = append(h.logs, m) }

func (h *coreTestHost) Scale(ctx context.Context, p corePoint, k int32) corePoint {
	if h.gc {
		runtime.GC()
	}
	return corePoint{p.X * k, p.Y * k}
}

func (h *coreTestHost) AddOne(ctx context.Context, x uint32) uint32 {
	if h.panic != nil {
		panic(h.panic)
	}
	h.adds++
	return x + 1
}

// coreHostKind is how the host interface is defined.
type coreHostKind int

const (
	coreCursorHost  coreHostKind = iota // hand-written, with the call API (coreDefineHost)
	coreBoundHost                       // Define, with concrete Go types
	coreDynamicHost                     // Define, with ...any
)

var coreHostKinds = []coreHostKind{coreCursorHost, coreBoundHost, coreDynamicHost}

func (k coreHostKind) String() string {
	return [...]string{"cursor", "bound", "dynamic"}[k]
}

// coreDefineBoundHost defines the host interface with Define and concrete
// Go types.
func coreDefineBoundHost(l *component.Linker, h *coreTestHost) error {
	if err := component.Define(l, coreHostIface, "log", coreTypeHostLog, h.Log); err != nil {
		return err
	}
	if err := component.Define(l, coreHostIface, "scale", coreTypeHostScale, h.Scale); err != nil {
		return err
	}
	return component.Define(l, coreHostIface, "add-one", coreTypeHostAddOne, func(x uint32) (uint32, error) {
		if h.fail != nil {
			return 0, h.fail
		}
		return h.AddOne(context.Background(), x), nil
	})
}

// coreDefineDynamicHost defines the host interface with Define and ...any:
// arguments arrive as their default Go types.
func coreDefineDynamicHost(l *component.Linker, h *coreTestHost) error {
	if err := component.Define(l, coreHostIface, "log", coreTypeHostLog, func(args ...any) (any, error) {
		h.Log(context.Background(), args[0].(string))
		return nil, nil
	}); err != nil {
		return err
	}
	if err := component.Define(l, coreHostIface, "scale", coreTypeHostScale, func(args ...any) (any, error) {
		r := args[0].(map[string]any)
		p := h.Scale(context.Background(), corePoint{r["x"].(int32), r["y"].(int32)}, args[1].(int32))
		return map[string]any{"x": p.X, "y": p.Y}, nil
	}); err != nil {
		return err
	}
	return component.Define(l, coreHostIface, "add-one", coreTypeHostAddOne, func(args ...any) (any, error) {
		if h.fail != nil {
			return nil, h.fail
		}
		return h.AddOne(context.Background(), args[0].(uint32)), nil
	})
}

type coreGuest struct {
	store *watigo.Store
	pre   *component.InstancePre
	inst  *component.Instance
	api   *coreAPI
	host  *coreTestHost
}

// newCoreGuest instantiates the test guest in a new store, with its host
// interface defined as kind says.
func newCoreGuest(tb testing.TB, kind coreHostKind) *coreGuest {
	tb.Helper()
	e := testenv.MustEngine(tb)
	c := testenv.Component(tb, e, "guest")
	defer c.Close()
	l := component.NewLinker(e)
	defer l.Close()
	h := &coreTestHost{}
	var err error
	switch kind {
	case coreCursorHost:
		err = coreDefineHost(l, h)
	case coreBoundHost:
		err = coreDefineBoundHost(l, h)
	case coreDynamicHost:
		err = coreDefineDynamicHost(l, h)
	}
	if err == nil {
		err = coreDefineEchoHost(l, kind == coreBoundHost)
	}
	if err != nil {
		tb.Fatal(err)
	}
	pre, err := l.InstantiatePre(c)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { pre.Close() })
	s := watigo.NewStore(e)
	tb.Cleanup(func() { s.Close() })
	inst, err := pre.Instantiate(context.Background(), s)
	if err != nil {
		tb.Fatal(err)
	}
	api, err := coreBindAPI(inst)
	if err != nil {
		tb.Fatal(err)
	}
	return &coreGuest{store: s, pre: pre, inst: inst, api: api, host: h}
}

// coreBind binds export name of watigo:test/api to F.
func coreBind[F any](tb testing.TB, pre *component.InstancePre, name string) F {
	tb.Helper()
	f, err := component.Bind[F](pre, coreAPIIface, name)
	if err != nil {
		tb.Fatal(err)
	}
	return f
}

func TestComponentTyped(t *testing.T) {
	for _, kind := range coreHostKinds {
		t.Run("host="+kind.String(), func(t *testing.T) {
			g := newCoreGuest(t, kind)
			a := g.api
			if r, err := a.Add(context.Background(), 40, 2); err != nil || r != 42 {
				t.Fatalf("add: %v %v", r, err)
			}
			if r, err := a.Greet(context.Background(), "wasm"); err != nil || r != "hello, wasm!" {
				t.Fatalf("greet: %q %v", r, err)
			}
			if r, err := a.Greet(context.Background(), ""); err != nil || r != "hello, !" {
				t.Fatalf("greet empty: %q %v", r, err)
			}
			xs := make([]uint32, 1000)
			want := uint64(0)
			for i := range xs {
				xs[i] = uint32(i * 7919)
				want += uint64(xs[i])
			}
			if r, err := a.Sum(context.Background(), xs); err != nil || r != want {
				t.Fatalf("sum: %v %v, want %v", r, err, want)
			}
			if r, err := a.Sum(context.Background(), nil); err != nil || r != 0 {
				t.Fatalf("sum nil: %v %v", r, err)
			}
			big := bytes.Repeat([]byte("0123456789abcdef"), 1<<14)
			if r, err := a.EchoBytes(context.Background(), big); err != nil || !bytes.Equal(r, big) {
				t.Fatalf("echo-bytes: %d bytes, %v", len(r), err)
			}
			if r, err := a.CallAddOne(context.Background(), 1000); err != nil || r != 1000 || g.host.adds != 1000 {
				t.Fatalf("call-add-one: %v %v (adds %d)", r, err, g.host.adds)
			}
			if err := a.CallLog(context.Background(), "héllo ✓", 3); err != nil || len(g.host.logs) != 3 || g.host.logs[2] != "héllo ✓" {
				t.Fatalf("call-log: %v %q", err, g.host.logs)
			}
			g.host.gc = true
			if r, err := a.Transform(context.Background(), corePoint{3, -4}, 5); err != nil || r != (corePoint{15, -20}) {
				t.Fatalf("transform: %v %v", r, err)
			}

			// The hand-written method's signature binds with Bind too, to
			// the same results.
			bound := coreBind[func(context.Context, *component.Instance, coreColor, coreShape, corePerms, component.Option[string]) (string, error)](t, g.pre, "describe")
			for _, describe := range []func(context.Context, coreColor, coreShape, corePerms, component.Option[string]) (string, error){
				a.Describe,
				func(ctx context.Context, c coreColor, s coreShape, p corePerms, o component.Option[string]) (string, error) {
					return bound(ctx, g.inst, c, s, p, o)
				},
			} {
				r, err := describe(context.Background(), coreColorBlue, coreShapeSquare{2.5}, corePermsRead|corePermsExec, component.Some("opt"))
				if want := `Color::Blue Shape::Square(2.5) Perms { bits: 5 } Some("opt")`; err != nil || r != want {
					t.Fatalf("describe: %q %v, want %q", r, err, want)
				}
				r, err = describe(context.Background(), coreColorGreen, coreShapeCircle{1}, corePermsWrite, component.None[string]())
				if want := `Color::Green Shape::Circle(1.0) Perms { bits: 2 } None`; err != nil || r != want {
					t.Fatalf("describe: %q %v, want %q", r, err, want)
				}
				var ev component.Error[uint32]
				_, err = describe(context.Background(), coreColorRed, coreShapeNone{}, 0, component.None[string]())
				if !errors.As(err, &ev) || ev.Value != 7 {
					t.Fatalf("describe err: %v", err)
				}
				// A nil variant fails without calling.
				if _, err := describe(context.Background(), coreColorRed, nil, 0, component.None[string]()); err == nil {
					t.Fatal("nil shape accepted")
				}
			}
			if r, err := a.Add(context.Background(), 5, 6); err != nil || r != 11 {
				t.Fatalf("add after a failed call: %v %v", r, err)
			}
		})
	}
}

func TestComponentDynamic(t *testing.T) {
	g := newCoreGuest(t, coreDynamicHost)
	call := func(name string, args ...any) any {
		t.Helper()
		f := coreBind[coreDyn](t, g.pre, name)
		r, err := f(context.Background(), g.inst, args...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return r
	}
	check := func(got, want any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %#v, want %#v", got, want)
		}
	}
	check(call("add", uint32(1), uint32(2)), uint32(3))
	check(call("greet", "val"), "hello, val!")
	check(call("sum", []uint32{1, 2, 3}), uint64(6))
	check(call("sum", []any{uint32(1), uint32(2), uint32(3)}), uint64(6))
	check(call("echo-bytes", []uint8{1, 255}), []uint8{1, 255})
	check(call("call-log", "x", uint32(2)), nil)
	check(call("transform", map[string]any{"x": int32(1), "y": int32(-2)}, int32(-3)),
		map[string]any{"x": int32(-3), "y": int32(6)})
	check(call("describe", "green", component.Variant{Case: "circle", Value: float64(1)}, []string{"write"}, component.Option[any]{}),
		"Color::Green Shape::Circle(1.0) Perms { bits: 2 } None")

	describe := coreBind[coreDyn](t, g.pre, "describe")
	_, err := describe(context.Background(), g.inst, "green", component.Variant{Case: "none"}, []string{}, component.Some[any]("x"))
	var ev component.Error[uint32]
	if !errors.As(err, &ev) || ev.Value != 7 {
		t.Fatalf("describe err: %#v", err)
	}

	f, err := g.inst.Func(coreAPIIface, "describe")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := f.Type().String(), "func(c: enum { red, green, blue }, s: variant { circle(f64), square(f64), none }, p: flags { read, write, exec }, o: option<string>) -> result<string, u32>"; got != want {
		t.Errorf("type:\n got %s\nwant %s", got, want)
	}
	if !types.EqualFunc(f.Type(), coreTypeAPIDescribe) {
		t.Errorf("type %v is not %v", f.Type(), coreTypeAPIDescribe)
	}
	if _, err := describe(context.Background(), g.inst, uint32(1)); err == nil {
		t.Error("wrong arity accepted")
	}
	if _, err := describe(context.Background(), g.inst, "purple", component.Variant{Case: "none"}, []string{}, component.Option[any]{}); err == nil || !strings.Contains(err.Error(), "purple") {
		t.Errorf("bad enum: %v", err)
	}
	if _, err := describe(context.Background(), g.inst, "red", component.Variant{Case: "none"}, []string{"sudo"}, component.Option[any]{}); err == nil || !strings.Contains(err.Error(), "sudo") {
		t.Errorf("bad flag: %v", err)
	}
	if _, err := describe(context.Background(), g.inst, "red", component.Variant{Case: "none"}, []string{}, uint32(1)); err == nil {
		t.Error("u32 accepted for option<string>")
	}
	// The store is still usable.
	check(call("add", uint32(5), uint32(6)), uint32(11))
}

func TestComponentHostError(t *testing.T) {
	sentinel := errors.New("no more ones")
	for _, kind := range coreHostKinds {
		t.Run("host="+kind.String(), func(t *testing.T) {
			if kind != coreCursorHost { // coreHost.AddOne has no error
				g := newCoreGuest(t, kind)
				g.host.fail = sentinel
				if _, err := g.api.CallAddOne(context.Background(), 3); !errors.Is(err, sentinel) {
					t.Fatalf("got %v, want %v", err, sentinel)
				}
			}
			g := newCoreGuest(t, kind)
			g.host.panic = "boom"
			_, err := g.api.CallAddOne(context.Background(), 3)
			var trap *watigo.Trap
			if !errors.As(err, &trap) || trap.Code != watigo.TrapHostPanic || trap.Panic != "boom" {
				t.Fatalf("panic: got %v", err)
			}
		})
	}
}

func TestComponentTypeChecks(t *testing.T) {
	e := testenv.MustEngine(t)
	c := testenv.Component(t, e, "guest")
	defer c.Close()
	l := component.NewLinker(e)
	defer l.Close()
	h := &coreTestHost{}
	if err := coreDefineHost(l, h); err != nil {
		t.Fatal(err)
	}
	if err := coreDefineEchoHost(l, false); err != nil {
		t.Fatal(err)
	}
	// Redefine add-one with the wrong type: instantiation must fail.
	nop := func(context.Context, *component.HostCall) error { return nil }
	l2 := component.NewLinker(e)
	defer l2.Close()
	if err := coreDefineEchoHost(l2, false); err != nil {
		t.Fatal(err)
	}
	l2.DefineFunc(coreHostIface, "log", coreTypeHostLog, nop)
	l2.DefineFunc(coreHostIface, "scale", coreTypeHostScale, nop)
	l2.DefineFunc(coreHostIface, "add-one", &types.Func{Params: []types.Param{{Name: "x", Type: types.U64}}, Result: types.U32}, nop)
	s2 := watigo.NewStore(e)
	defer s2.Close()
	if _, err := l2.Instantiate(context.Background(), s2, c); err == nil || !strings.Contains(err.Error(), "add-one") {
		t.Fatalf("mismatched host function type: %v", err)
	}
	// A Go function that doesn't map to its type isn't defined.
	l3 := component.NewLinker(e)
	defer l3.Close()
	if err := component.Define(l3, coreHostIface, "add-one", coreTypeHostAddOne, func(x uint64) uint32 { return 0 }); err == nil || !strings.Contains(err.Error(), "add-one") {
		t.Fatalf("mismatched Define: %v", err)
	}

	s := watigo.NewStore(e)
	defer s.Close()
	inst, err := l.Instantiate(context.Background(), s, c)
	if err != nil {
		t.Fatal(err)
	}
	f, err := inst.Func(coreAPIIface, "add")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Check(coreTypeAPIAdd); err != nil {
		t.Fatal(err)
	}
	if err := f.Check(coreTypeAPIGreet); err == nil {
		t.Fatal("Check accepted the wrong type")
	}
	if _, err := inst.Func(coreAPIIface, "nope"); err == nil {
		t.Fatal("found a missing export")
	}
	// The same through an InstancePre, and Bind.
	pre := inst.Pre()
	x, err := pre.Func(coreAPIIface, "add")
	if err != nil {
		t.Fatal(err)
	}
	if err := x.Check(coreTypeAPIGreet); err == nil {
		t.Fatal("FuncIndex.Check accepted the wrong type")
	}
	if _, err := pre.Func(coreAPIIface, "nope"); err == nil {
		t.Fatal("InstancePre found a missing export")
	}
	if _, err := component.Bind[func(context.Context, *component.Instance, string) (string, error)](pre, coreAPIIface, "add"); err == nil {
		t.Fatal("Bind accepted the wrong signature")
	}
	if _, err := component.Bind[func(context.Context, *component.Instance, uint32, uint32) (uint32, error)](pre, coreAPIIface, "nope"); err == nil {
		t.Fatal("Bind found a missing export")
	}
}

func BenchmarkComponent(b *testing.B) {
	// typed: the hand-written bindings, calling and called with the call API.
	// bind: Bind and Define with concrete Go types. dynamic: with ...any.
	modes := []struct {
		name string
		host coreHostKind
	}{{"typed", coreCursorHost}, {"bind", coreBoundHost}, {"dynamic", coreDynamicHost}}
	for _, mode := range modes {
		g := newCoreGuest(b, mode.host)
		b.Run("Add/"+mode.name, func(b *testing.B) {
			switch mode.host {
			case coreCursorHost:
				for b.Loop() {
					if _, err := g.api.Add(context.Background(), 1, 2); err != nil {
						b.Fatal(err)
					}
				}
			case coreBoundHost:
				f := coreBind[func(context.Context, *component.Instance, uint32, uint32) (uint32, error)](b, g.pre, "add")
				for b.Loop() {
					if _, err := f(context.Background(), g.inst, 1, 2); err != nil {
						b.Fatal(err)
					}
				}
			case coreDynamicHost:
				f := coreBind[coreDyn](b, g.pre, "add")
				for b.Loop() {
					if _, err := f(context.Background(), g.inst, uint32(1), uint32(2)); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
		b.Run("Greet/"+mode.name, func(b *testing.B) {
			switch mode.host {
			case coreCursorHost:
				for b.Loop() {
					if _, err := g.api.Greet(context.Background(), "world"); err != nil {
						b.Fatal(err)
					}
				}
			case coreBoundHost:
				f := coreBind[func(context.Context, *component.Instance, string) (string, error)](b, g.pre, "greet")
				for b.Loop() {
					if _, err := f(context.Background(), g.inst, "world"); err != nil {
						b.Fatal(err)
					}
				}
			case coreDynamicHost:
				f := coreBind[coreDyn](b, g.pre, "greet")
				for b.Loop() {
					if _, err := f(context.Background(), g.inst, "world"); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
		xs := make([]uint32, 1000)
		b.Run("Sum1000/"+mode.name, func(b *testing.B) {
			switch mode.host {
			case coreCursorHost:
				for b.Loop() {
					if _, err := g.api.Sum(context.Background(), xs); err != nil {
						b.Fatal(err)
					}
				}
			case coreBoundHost:
				f := coreBind[func(context.Context, *component.Instance, []uint32) (uint64, error)](b, g.pre, "sum")
				for b.Loop() {
					if _, err := f(context.Background(), g.inst, xs); err != nil {
						b.Fatal(err)
					}
				}
			case coreDynamicHost:
				f := coreBind[coreDyn](b, g.pre, "sum")
				for b.Loop() {
					if _, err := f(context.Background(), g.inst, xs); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
		// Host callbacks: the guest calls host add-one 1000 times, through
		// the hand-written export; the host side is the mode's.
		b.Run("HostCallbacks1000/"+mode.name, func(b *testing.B) {
			for b.Loop() {
				if _, err := g.api.CallAddOne(context.Background(), 1000); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*1000), "ns/callback")
		})
		b.Run("HostLog100/"+mode.name, func(b *testing.B) {
			for b.Loop() {
				if err := g.api.CallLog(context.Background(), "a log message", 100); err != nil {
					b.Fatal(err)
				}
				g.host.logs = g.host.logs[:0]
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*100), "ns/callback")
		})
	}
	g := newCoreGuest(b, coreCursorHost)
	data := make([]byte, 64<<10)
	b.Run("EchoBytes64K/typed", func(b *testing.B) {
		b.SetBytes(int64(len(data)))
		for b.Loop() {
			if _, err := g.api.EchoBytes(context.Background(), data); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("EchoBytes64K/bind", func(b *testing.B) {
		f := coreBind[func(context.Context, *component.Instance, []byte) ([]byte, error)](b, g.pre, "echo-bytes")
		b.SetBytes(int64(len(data)))
		for b.Loop() {
			if _, err := f(context.Background(), g.inst, data); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// Many goroutines, one store each, sharing the engine, component, linker and
// pre-instantiation.
func TestComponentConcurrentStores(t *testing.T) {
	e := testenv.MustEngine(t)
	c := testenv.Component(t, e, "guest")
	defer c.Close()
	l := component.NewLinker(e)
	defer l.Close()
	// Stateless host functions: the linker is shared by every goroutine.
	nop := func(context.Context, *component.HostCall) error { return nil }
	l.DefineFunc(coreHostIface, "log", coreTypeHostLog, nop)
	l.DefineFunc(coreHostIface, "scale", coreTypeHostScale, nop)
	l.DefineFunc(coreHostIface, "add-one", coreTypeHostAddOne, func(ctx context.Context, h *component.HostCall) error {
		r, w := h.Args(), h.Results()
		w.U32(r.U32() + 1)
		return nil
	})
	if err := coreDefineEchoHost(l, false); err != nil {
		t.Fatal(err)
	}
	pre, err := l.InstantiatePre(c)
	if err != nil {
		t.Fatal(err)
	}
	defer pre.Close()
	ap, err := newCoreAPIPre(pre)
	if err != nil {
		t.Fatal(err)
	}
	add := coreBind[func(context.Context, *component.Instance, uint32, uint32) (uint32, error)](t, pre, "add")
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Go(func() {
			for range 20 {
				if !coreConcurrentRound(t, e, c, l, pre, ap, add, g%2 == 1) {
					return
				}
			}
		})
	}
	wg.Wait()
}

// coreConcurrentRound instantiates the guest in a new store and calls it:
// with the linker, looking the functions up by name, or sharing pre and its
// lookups.
func coreConcurrentRound(t *testing.T, e *watigo.Engine, c *component.Component, l *component.Linker, pre *component.InstancePre,
	ap *coreAPIPre, add func(context.Context, *component.Instance, uint32, uint32) (uint32, error), shared bool) bool {
	s := watigo.NewStore(e)
	defer s.Close()
	var api *coreAPI
	var inst *component.Instance
	var err error
	if !shared {
		if inst, err = l.Instantiate(context.Background(), s, c); err == nil {
			api, err = coreBindAPI(inst)
		}
	} else if inst, err = pre.Instantiate(context.Background(), s); err == nil {
		api = ap.Bind(inst)
	}
	if err != nil {
		t.Error(err)
		return false
	}
	if r, err := api.Greet(context.Background(), "x"); err != nil || r != "hello, x!" {
		t.Error(r, err)
		return false
	}
	if r, err := api.CallAddOne(context.Background(), 100); err != nil || r != 100 {
		t.Error(r, err)
		return false
	}
	if shared {
		if r, err := add(context.Background(), inst, 2, 3); err != nil || r != 5 {
			t.Error(r, err)
			return false
		}
	}
	return true
}
