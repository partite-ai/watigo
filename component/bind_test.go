//go:build (arm64 || amd64) && (darwin || linux || windows)

package component_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/component/types"
	"github.com/partite-ai/watigo/internal/testenv"
)

// Binding by reflection: Define and Bind, with the Go types the rules map.

const (
	blHostIface = "watigo:test/host"
	blAPIIface  = "watigo:test/api"
	blResHost   = "watigo:res/host"
	blResAPI    = "watigo:res/api"
)

type blPoint struct{ X, Y int32 }

// mixed: variant mixed { a(f32), b(s64), c(string), d }
type blMixed interface{ isBLMixed() }
type (
	blMixedA struct{ Value float32 }
	blMixedB struct{ Value int64 }
	blMixedC struct{ Value string }
	blMixedD struct{}
)

func (blMixedA) isBLMixed() {}
func (blMixedB) isBLMixed() {}
func (blMixedC) isBLMixed() {}
func (blMixedD) isBLMixed() {}

// shape: variant shape { circle(f64), square(f64), none }
type blShape interface{ isBLShape() }
type (
	blShapeCircle struct{ R float64 }
	blShapeSquare struct{ Side float64 }
	blShapeNone   struct{}
)

func (blShapeCircle) isBLShape() {}
func (blShapeSquare) isBLShape() {}
func (blShapeNone) isBLShape()   {}

func init() {
	component.RegisterVariant[blMixed](blMixedA{}, blMixedB{}, blMixedC{}, blMixedD{})
	component.RegisterVariant[blShape](blShapeCircle{}, blShapeSquare{}, blShapeNone{})
}

type blEverything struct {
	A bool
	B int8
	C uint8
	D int16
	E uint16
	F int32
	G uint32
	H int64
	I uint64
	J float32
	K float64
	L rune
	M string
	N []blPoint
	O []string
	P component.Option[blPoint]
	Q component.Result[struct{}, string]
	R uint32 // flags wide, 32 flags
	S struct {
		F0 uint8
		F1 string
	}
	T blMixed
	U [][]int16
}

func blEverythingValue() blEverything {
	v := blEverything{
		A: true, B: -8, C: 200, D: -1600, E: 60000, F: -320000, G: 4000000000,
		H: -1 << 40, I: 1 << 63, J: 1.5, K: -2.25, L: 'é', M: "everything",
		N: []blPoint{{1, 2}, {-3, 4}}, O: []string{"x", "", "zz"},
		P: component.Some(blPoint{5, 6}), Q: component.Result[struct{}, string]{IsErr: true, Err: "bad"},
		R: 1<<31 | 5, T: blMixedC{"payload"}, U: [][]int16{{1, -2}, nil, {3}},
	}
	v.S.F0, v.S.F1 = 9, "nine"
	return v
}

type blBindHost struct {
	logs []string
}

// blHostTypes are the test guest's imports' types.
var blHostTypes = map[string]*types.Func{
	"log": coreTypeHostLog, "scale": coreTypeHostScale, "add-one": coreTypeHostAddOne,
	"echo": coreTypeEcho, "echo-mixed": coreTypeEchoMixed, "echo-scalars": coreTypeEchoScalars, "take-strings": coreTypeTakeStrings,
}

// blDefineHost defines the test guest's imports, but for those in except.
func blDefineHost(tb testing.TB, l *component.Linker, h *blBindHost, except ...string) {
	tb.Helper()
	def := func(name string, fn any) error {
		for _, x := range except {
			if x == name {
				return nil
			}
		}
		return component.Define(l, blHostIface, name, blHostTypes[name], fn)
	}
	for _, err := range []error{
		def("log", func(msg string) { h.logs = append(h.logs, msg) }),
		def("scale", func(p blPoint, k int32) blPoint { return blPoint{p.X * k, p.Y * k} }),
		def("add-one", func(x uint32) uint32 { return x + 1 }),
		def("echo", func(v blEverything) blEverything { return v }),
		def("echo-mixed", func(m blMixed, n component.Option[float32]) (blMixed, component.Option[float32]) { return m, n }),
		def("echo-scalars", func(a bool, b int8, c uint16, d int64, e float32, f float64, g rune) (bool, int8, uint16, int64, float32, float64, rune) {
			return a, b, c, d, e, f, g
		}),
		def("take-strings", func(s *watigo.Store, xs []string) uint64 {
			if s == nil {
				panic("no store")
			}
			n := 0
			for _, x := range xs {
				n += len(x)
			}
			return uint64(n)
		}),
	} {
		if err != nil {
			tb.Fatal(err)
		}
	}
}

func blCheck(err error) {
	if err != nil {
		panic(err)
	}
}

// blMust returns v, panicking (failing the test) if err isn't nil.
func blMust[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func blPre(tb testing.TB, l *component.Linker, c *component.Component) *component.InstancePre {
	tb.Helper()
	pre, err := l.InstantiatePre(c)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { pre.Close() })
	return pre
}

func blInstance(tb testing.TB, e *watigo.Engine, pre *component.InstancePre) *component.Instance {
	tb.Helper()
	s := watigo.NewStore(e)
	tb.Cleanup(func() { s.Close() })
	return blMust(pre.Instantiate(context.Background(), s))
}

func TestBind(t *testing.T) {
	e := testenv.MustEngine(t)
	l := component.NewLinker(e)
	defer l.Close()
	h := &blBindHost{}
	blDefineHost(t, l, h)
	pre := blPre(t, l, testenv.Component(t, e, "guest"))
	inst := blInstance(t, e, pre)

	add := blMust(component.Bind[func(context.Context, *component.Instance, uint32, uint32) (uint32, error)](pre, blAPIIface, "add"))
	if n, err := add(context.Background(), inst, 40, 2); n != 42 || err != nil {
		t.Fatal(n, err)
	}
	greet := blMust(component.Bind[func(context.Context, *component.Instance, string) (string, error)](pre, blAPIIface, "greet"))
	if s, err := greet(context.Background(), inst, "go"); s != "hello, go!" || err != nil {
		t.Fatal(s, err)
	}
	sum := blMust(component.Bind[func(context.Context, *component.Instance, []uint32) (uint64, error)](pre, blAPIIface, "sum"))
	if n, err := sum(context.Background(), inst, []uint32{1, 2, 3}); n != 6 || err != nil {
		t.Fatal(n, err)
	}
	echoBytes := blMust(component.Bind[func(context.Context, *component.Instance, []byte) ([]byte, error)](pre, blAPIIface, "echo-bytes"))
	if b, err := echoBytes(context.Background(), inst, []byte("bytes")); string(b) != "bytes" || err != nil {
		t.Fatal(b, err)
	}
	callAddOne := blMust(component.Bind[func(context.Context, *component.Instance, uint32) (uint32, error)](pre, blAPIIface, "call-add-one"))
	if n, err := callAddOne(context.Background(), inst, 5); n != 5 || err != nil {
		t.Fatal(n, err)
	}
	callLog := blMust(component.Bind[func(context.Context, *component.Instance, string, uint32) error](pre, blAPIIface, "call-log"))
	if err := callLog(context.Background(), inst, "hi", 2); err != nil || len(h.logs) != 2 || h.logs[1] != "hi" {
		t.Fatal(err, h.logs)
	}
	transform := blMust(component.Bind[func(context.Context, *component.Instance, blPoint, int32) (blPoint, error)](pre, blAPIIface, "transform"))
	if p, err := transform(context.Background(), inst, blPoint{1, -2}, 3); p != (blPoint{3, -6}) || err != nil {
		t.Fatal(p, err)
	}
	echo := blMust(component.Bind[func(context.Context, *component.Instance, blEverything) (blEverything, error)](pre, blAPIIface, "echo"))
	want := blEverythingValue()
	if got, err := echo(context.Background(), inst, want); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("echo:\n got %+v\nwant %+v\n%v", got, want, err)
	}
	echoMixed := blMust(component.Bind[func(context.Context, *component.Instance, blMixed, component.Option[float32]) (blMixed, component.Option[float32], error)](pre, blAPIIface, "echo-mixed"))
	for _, m := range []blMixed{blMixedA{1.5}, blMixedB{-7}, blMixedC{"c"}, blMixedD{}} {
		gm, gn, err := echoMixed(context.Background(), inst, m, component.Some[float32](2))
		if err != nil || gm != m || gn != component.Some[float32](2) {
			t.Fatal(gm, gn, err)
		}
	}
	echoScalars := blMust(component.Bind[func(context.Context, *component.Instance, bool, int8, uint16, int64, float32, float64, rune) (bool, int8, uint16, int64, float32, float64, rune, error)](pre, blAPIIface, "echo-scalars"))
	if a, b, c, d, e, f, g, err := echoScalars(context.Background(), inst, true, -1, 65535, -5, 0.5, 1e300, '🦀'); !a || b != -1 || c != 65535 || d != -5 || e != 0.5 || f != 1e300 || g != '🦀' || err != nil {
		t.Fatal(a, b, c, d, e, f, g, err)
	}

	// enum as an integer, variant as a registered interface, flags as an
	// integer, and result<string, u32>'s err case as Error[uint32].
	describe := blMust(component.Bind[func(context.Context, *component.Instance, uint8, blShape, uint8, component.Option[string]) (string, error)](pre, blAPIIface, "describe"))
	if s, err := describe(context.Background(), inst, 2, blShapeSquare{2}, 1, component.Some("o")); err != nil || !strings.Contains(s, "Blue Shape::Square(2.0)") {
		t.Fatal(s, err)
	}
	_, err := describe(context.Background(), inst, 0, blShapeNone{}, 0, component.None[string]())
	var e7 component.Error[uint32]
	if !errors.As(err, &e7) || e7.Value != 7 {
		t.Fatalf("describe's err case: %v", err)
	}
	// enum as a string, flags as []string.
	describe2 := blMust(component.Bind[func(context.Context, *component.Instance, string, blShape, []string, component.Option[string]) (string, error)](pre, blAPIIface, "describe"))
	if s, err := describe2(context.Background(), inst, "green", blShapeCircle{1}, []string{"read", "exec"}, component.None[string]()); err != nil || !strings.Contains(s, "Green Shape::Circle(1.0)") {
		t.Fatal(s, err)
	}
	if _, err := describe2(context.Background(), inst, "purple", blShapeNone{}, nil, component.None[string]()); err == nil || !strings.Contains(err.Error(), `"purple"`) {
		t.Fatal(err)
	}
}

// Values as any: encoded by their dynamic types, decoded to the defaults.
func TestBindDynamic(t *testing.T) {
	e := testenv.MustEngine(t)
	l := component.NewLinker(e)
	defer l.Close()
	blDefineHost(t, l, &blBindHost{})
	pre := blPre(t, l, testenv.Component(t, e, "guest"))
	inst := blInstance(t, e, pre)

	echoMixed := blMust(component.Bind[func(context.Context, *component.Instance, any, any) (any, any, error)](pre, blAPIIface, "echo-mixed"))
	vhi := component.Variant{Case: "c", Value: "hi"}
	m, n, err := echoMixed(context.Background(), inst, vhi, component.Some[float32](1.5))
	if err != nil || m != vhi || n != (component.Option[any]{Some: true, Val: float32(1.5)}) {
		t.Fatal(m, n, err)
	}
	if _, _, err := echoMixed(context.Background(), inst, component.Variant{Case: "c", Value: 5}, component.None[float32]()); err == nil {
		t.Fatal("an int for a string payload")
	}

	echo := blMust(component.Bind[func(context.Context, *component.Instance, any) (any, error)](pre, blAPIIface, "echo"))
	got, err := echo(context.Background(), inst, blEverythingValue())
	if err != nil {
		t.Fatal(err)
	}
	r := got.(map[string]any)
	if r["m"] != "everything" || r["l"] != 'é' || r["t"] != (component.Variant{Case: "c", Value: "payload"}) {
		t.Fatalf("%v", r)
	}
	if n := r["n"].([]map[string]any); len(n) != 2 || n[1]["x"] != int32(-3) {
		t.Fatalf("n: %v", r["n"])
	}
	if u := r["u"].([][]int16); !reflect.DeepEqual(u, [][]int16{{1, -2}, nil, {3}}) {
		t.Fatalf("u: %#v", u)
	}
	if f := r["r"].([]string); !reflect.DeepEqual(f, []string{"w0", "w2", "w31"}) {
		t.Fatalf("r: %v", f)
	}
	if p := r["p"].(component.Option[any]); !p.Some || p.Val.(map[string]any)["y"] != int32(6) {
		t.Fatalf("p: %v", p)
	}
	if q := r["q"].(component.Result[any, any]); !q.IsErr || q.Err != "bad" {
		t.Fatalf("q: %v", q)
	}
	if s := reflect.ValueOf(r["s"]); s.Field(0).Interface() != uint8(9) || s.Field(1).Interface() != "nine" {
		t.Fatalf("s: %v", r["s"])
	}
	// The defaults encode back.
	again, err := echo(context.Background(), inst, got)
	if err != nil || !reflect.DeepEqual(again, got) {
		t.Fatalf("%v\n%v\n%v", again, got, err)
	}

	// The variadic form: arguments by their dynamic types, one result.
	add := blMust(component.Bind[func(context.Context, *component.Instance, ...any) (any, error)](pre, blAPIIface, "add"))
	if v, err := add(context.Background(), inst, uint32(40), uint32(2)); v != uint32(42) || err != nil {
		t.Fatal(v, err)
	}
	if _, err := add(context.Background(), inst, uint32(1)); err == nil {
		t.Fatal("one argument for two parameters")
	}
	if _, err := add(context.Background(), inst, 1, 2); err == nil {
		t.Fatal("ints for u32s")
	}
}

func TestBindMismatch(t *testing.T) {
	e := testenv.MustEngine(t)
	l := component.NewLinker(e)
	defer l.Close()
	blDefineHost(t, l, &blBindHost{})
	pre := blPre(t, l, testenv.Component(t, e, "guest"))
	for _, c := range []struct {
		bind func() error
		want string
	}{
		{func() error {
			_, err := component.Bind[func(context.Context, *component.Instance, int, uint32) (uint32, error)](pre, blAPIIface, "add")
			return err
		}, "int does not map to u32"},
		{func() error {
			_, err := component.Bind[func(context.Context, *component.Instance, uint32) (uint32, error)](pre, blAPIIface, "add")
			return err
		}, "2 parameters"},
		{func() error {
			_, err := component.Bind[func(context.Context, *component.Instance, uint32, uint32) uint32](pre, blAPIIface, "add")
			return err
		}, "must be error"},
		{func() error {
			_, err := component.Bind[func(context.Context, *component.Instance, struct{ X, Z int32 }, int32) (blPoint, error)](pre, blAPIIface, "transform")
			return err
		}, `field for`},
		{func() error {
			_, err := component.Bind[func(context.Context, *component.Instance) error](pre, blAPIIface, "nope")
			return err
		}, "no exported function"},
	} {
		if err := c.bind(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("got %v, want %q", err, c.want)
		}
	}

	// Define checks the Go function against the type it is given.
	l2 := component.NewLinker(e)
	defer l2.Close()
	if err := component.Define(l2, blHostIface, "add-one", coreTypeHostAddOne, func(x int64) uint32 { return 0 }); err == nil || !strings.Contains(err.Error(), "int64 does not map to u32") {
		t.Fatal(err)
	}
	// A result<T, E> is a component.Result[T, E]: an error is never its err
	// case, so (T, error) doesn't define one.
	type parseResult = component.Result[uint32, string]
	for _, c := range []struct {
		t    *types.Func
		fn   any
		want string
	}{
		{resTypeParse, func(s string) (uint32, error) { return 0, nil }, "a result<T, E> is a component.Result[T, E]"},
		{resTypeParse, func(s string) (uint32, string, bool) { return 0, "", true }, "3 Go results for result"},
		{resTypeParse, func(s string) component.Result[string, string] { return component.Result[string, string]{} }, "Go type string does not map to u32"},
		{resTypeParse, func(s string) component.Result[uint32, int] { return component.Result[uint32, int]{} }, "Go type int does not map to string"},
		{resTypeParse, func(s string) (parseResult, bool) { return parseResult{}, true }, "2 Go results for result"},
		{resTypeCheck, func(ok bool) error { return nil }, "0 Go results for result"},
		{resTypeCheck, func(ok bool) (struct{}, bool) { return struct{}{}, ok }, "2 Go results for result"},
	} {
		if err := component.Define(l2, blResHost, "parse", c.t, c.fn); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%T: got %v, want %q", c.fn, err, c.want)
		}
	}
	// An enum's Go integer type must hold every case number: a narrower
	// one would turn a high case into a low one.
	enumOf := func(n int) *types.Func {
		cases := make([]string, n)
		for i := range cases {
			cases[i] = fmt.Sprintf("c%d", i)
		}
		return &types.Func{Params: []types.Param{{Name: "e", Type: types.Enum{Name: "big", Cases: cases}}}}
	}
	for i, c := range []struct {
		n  int
		fn any
		ok bool
	}{
		{256, func(uint8) {}, true},
		{257, func(uint8) {}, false},
		{257, func(uint16) {}, true},
		{128, func(int8) {}, true},
		{129, func(int8) {}, false},
		{129, func(int16) {}, true},
		{65537, func(uint16) {}, false},
		{65537, func(int) {}, true},
	} {
		err := component.Define(l2, blResHost, fmt.Sprintf("enum%d", i), enumOf(c.n), c.fn)
		if ok := err == nil; ok != c.ok {
			t.Errorf("%d cases, %T: %v", c.n, c.fn, err)
		} else if !ok && !strings.Contains(err.Error(), "can't hold the case numbers") {
			t.Errorf("%d cases, %T: %v", c.n, c.fn, err)
		}
	}
}

// A panic in a host function traps the guest; so does an error where the
// function's result isn't a result.
func TestBindHostFailure(t *testing.T) {
	e := testenv.MustEngine(t)
	for _, mode := range []string{"panic", "error"} {
		l := component.NewLinker(e)
		defer l.Close()
		blDefineHost(t, l, &blBindHost{}, "add-one")
		nope := errors.New("nope")
		if mode == "panic" {
			blCheck(component.Define(l, blHostIface, "add-one", coreTypeHostAddOne, func(x uint32) uint32 { panic("boom") }))
		} else {
			blCheck(component.Define(l, blHostIface, "add-one", coreTypeHostAddOne, func(x uint32) (uint32, error) { return 0, nope }))
		}
		pre := blPre(t, l, testenv.Component(t, e, "guest"))
		callAddOne := blMust(component.Bind[func(context.Context, *component.Instance, uint32) (uint32, error)](pre, blAPIIface, "call-add-one"))
		_, err := callAddOne(context.Background(), blInstance(t, e, pre), 1)
		var trap *watigo.Trap
		switch {
		case mode == "panic" && (!errors.As(err, &trap) || trap.Code != watigo.TrapHostPanic || trap.Panic != "boom" || len(trap.Stack) == 0):
			t.Fatalf("panic: %v", err)
		case mode == "error" && !errors.Is(err, nope):
			t.Fatalf("error: %v", err)
		}
		// A new instance works, as long as it doesn't call add-one.
		if n, err := callAddOne(context.Background(), blInstance(t, e, pre), 0); err != nil || n != 0 {
			t.Fatal(n, err)
		}
	}
}

// A defined function may take the call's context first, then the store.
func TestDefineContext(t *testing.T) {
	type key struct{}
	e := testenv.MustEngine(t)
	for _, withStore := range []bool{false, true} {
		l := component.NewLinker(e)
		defer l.Close()
		blDefineHost(t, l, &blBindHost{}, "add-one")
		var got context.Context
		var gotStore *watigo.Store
		if withStore {
			blCheck(component.Define(l, blHostIface, "add-one", coreTypeHostAddOne, func(ctx context.Context, s *watigo.Store, x uint32) uint32 {
				got, gotStore = ctx, s
				return x + 1
			}))
		} else {
			blCheck(component.Define(l, blHostIface, "add-one", coreTypeHostAddOne, func(ctx context.Context, x uint32) uint32 {
				got = ctx
				return x + 1
			}))
		}
		pre := blPre(t, l, testenv.Component(t, e, "guest"))
		callAddOne := blMust(component.Bind[func(context.Context, *component.Instance, uint32) (uint32, error)](pre, blAPIIface, "call-add-one"))
		inst := blInstance(t, e, pre)
		ctx := context.WithValue(context.Background(), key{}, "v")
		if n, err := callAddOne(ctx, inst, 2); err != nil || n != 2 {
			t.Fatal(n, err)
		}
		if got == nil || got.Value(key{}) != "v" {
			t.Fatalf("store %v: context %v", withStore, got)
		}
		if withStore && gotStore != inst.Store() {
			t.Fatalf("store %v, want %v", gotStore, inst.Store())
		}
	}
}

// --- With the resource guest -----------------------------------------------

var blCounterType = &types.Resource{Name: "counter"}

// The types of counter's functions, with blCounterType.
var (
	blTypeCounterNew = &types.Func{Params: []types.Param{{Name: "start", Type: types.U32}}, Result: types.Own{Resource: blCounterType}}
	blTypeCounterAdd = &types.Func{Params: []types.Param{{Name: "self", Type: types.Borrow{Resource: blCounterType}}, {Name: "n", Type: types.U32}}, Result: types.U32}
	blTypeCounterGet = &types.Func{Params: []types.Param{{Name: "self", Type: types.Borrow{Resource: blCounterType}}}, Result: types.U32}
)

// blCounterImpl is the Go implementation of resource counter.
type blCounterImpl struct {
	n     uint32
	drops *int
}

func (c *blCounterImpl) Drop() { *c.drops++ }

// blCounter is a typed wrapper of counter handles, as generated code has.
type blCounter struct{ h component.Handle }

func init() {
	component.RegisterHandle(func(h component.Handle) *blCounter { return &blCounter{h} }, func(c *blCounter) component.Handle { return c.h })
}

// blDefineParse defines host.parse and host.check.
func blDefineParse(l *component.Linker) error {
	if err := component.Define(l, blResHost, "parse", resTypeParse, func(s string) (component.Result[uint32, string], error) {
		switch s {
		case "empty":
			return component.ResultError[uint32](""), nil // the err case, whatever its value
		case "ignored":
			// The ok case, whatever Err holds.
			return component.Result[uint32, string]{Ok: 7, Err: "not the err case"}, nil
		case "trap":
			// An error traps, even one holding a value for E.
			return component.Result[uint32, string]{}, fmt.Errorf("context: %w", component.Error[string]{Value: "trap"})
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return component.ResultError[uint32]("bad: " + s), nil
		}
		return component.ResultOK[string](uint32(n)), nil
	}); err != nil {
		return err
	}
	return component.Define(l, blResHost, "check", resTypeCheck, func(ok bool) bool { return ok })
}

// blResLinker defines the resource guest's imports with Define. drops
// counts dropped counters.
func blResLinker(t *testing.T, e *watigo.Engine, drops *int) *component.Linker {
	t.Helper()
	l := component.NewLinker(e)
	t.Cleanup(func() { l.Close() })
	newCounter := func(start uint32) component.Handle {
		return component.NewResource(blCounterType, &blCounterImpl{n: start, drops: drops})
	}
	for _, err := range []error{
		blDefineParse(l),
		l.DefineResource(blResHost, blCounterType),
		component.Define(l, blResHost, "[constructor]counter", blTypeCounterNew, newCounter),
		component.Define(l, blResHost, "make-counter", blTypeCounterNew, newCounter),
		component.Define(l, blResHost, "[method]counter.add", blTypeCounterAdd, func(self *blCounter, n uint32) uint32 {
			c := self.h.Impl().(*blCounterImpl)
			c.n += n
			return c.n
		}),
		component.Define(l, blResHost, "[method]counter.get", blTypeCounterGet, func(self component.Handle) uint32 {
			if !self.Borrowed() || self.Type() != blCounterType {
				panic("self is not a borrowed counter")
			}
			return self.Impl().(*blCounterImpl).n
		}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	return l
}

func TestBindResult(t *testing.T) {
	e := testenv.MustEngine(t)
	var drops int
	l := blResLinker(t, e, &drops)
	pre := blPre(t, l, testenv.Component(t, e, "resguest"))
	inst := blInstance(t, e, pre)
	tryParse := blMust(component.Bind[func(context.Context, *component.Instance, string) (uint32, error)](pre, blResAPI, "try-parse"))
	if n, err := tryParse(context.Background(), inst, "41"); n != 42 || err != nil {
		t.Fatal(n, err)
	}
	if n, err := tryParse(context.Background(), inst, "ignored"); n != 8 || err != nil {
		t.Fatal(n, err)
	}
	for in, want := range map[string]string{"x": "bad: x", "empty": ""} {
		_, err := tryParse(context.Background(), inst, in)
		var e component.Error[string]
		if !errors.As(err, &e) || e.Value != want {
			t.Fatalf("%s: %v", in, err)
		}
	}
	tryCheck := blMust(component.Bind[func(context.Context, *component.Instance, bool) error](pre, blResAPI, "try-check"))
	if err := tryCheck(context.Background(), inst, true); err != nil {
		t.Fatal(err)
	}
	if err := tryCheck(context.Background(), inst, false); !errors.As(err, new(component.Error[struct{}])) {
		t.Fatal(err)
	}
	// An error traps: it is never the err case.
	if _, err := tryParse(context.Background(), inst, "trap"); err == nil || err.Error() != "context: component error: trap" {
		t.Fatal(err)
	}
}

func TestBindHandles(t *testing.T) {
	e := testenv.MustEngine(t)
	drops := 0
	l := blResLinker(t, e, &drops)
	pre := blPre(t, l, testenv.Component(t, e, "resguest"))
	inst := blInstance(t, e, pre)

	mk := blMust(component.Bind[func(context.Context, *component.Instance, uint32) (component.Handle, error)](pre, blResAPI, "make"))
	bump := blMust(component.Bind[func(context.Context, *component.Instance, *blCounter, uint32) (uint32, error)](pre, blResAPI, "bump"))
	pass := blMust(component.Bind[func(context.Context, *component.Instance, *blCounter) (*blCounter, error)](pre, blResAPI, "pass"))
	h := blMust(mk(context.Background(), inst, 10))
	if h.Impl().(*blCounterImpl).n != 11 || h.Type() != blCounterType || h.Instance() != nil || h.Borrowed() {
		t.Fatal(h.Impl(), h.Type(), h.Instance(), h.Borrowed())
	}
	if n, err := bump(context.Background(), inst, &blCounter{h}, 2); n != 15 || err != nil {
		t.Fatal(n, err)
	}
	back, err := pass(context.Background(), inst, &blCounter{h})
	if err != nil || back.h.Impl() != h.Impl() {
		t.Fatal(back, err)
	}
	if _, err := bump(context.Background(), inst, &blCounter{h}, 1); !errors.Is(err, component.ErrMoved) {
		t.Fatal(err)
	}
	if drops != 0 {
		t.Fatal("drops:", drops)
	}
	if err := back.h.Close(context.Background()); err != nil || drops != 1 {
		t.Fatal(err, drops)
	}

	// Guest resources.
	accType := blMust(pre.Resource(blResAPI, "acc"))
	newAcc := blMust(component.Bind[func(context.Context, *component.Instance, uint64) (component.Handle, error)](pre, blResAPI, "[constructor]acc"))
	push := blMust(component.Bind[func(context.Context, *component.Instance, component.Handle, uint64) error](pre, blResAPI, "[method]acc.push"))
	consume := blMust(component.Bind[func(context.Context, *component.Instance, component.Handle) (uint64, error)](pre, blResAPI, "consume"))
	makeAccs := blMust(component.Bind[func(context.Context, *component.Instance, uint32) ([]component.Handle, error)](pre, blResAPI, "make-accs"))
	sumAccs := blMust(component.Bind[func(context.Context, *component.Instance, []component.Handle) (uint64, error)](pre, blResAPI, "sum-accs"))
	a := blMust(newAcc(context.Background(), inst, 1))
	if a.Type() != accType || a.Instance() != inst || a.Impl() != nil || a.Borrowed() {
		t.Fatal(a.Type(), a.Instance(), a.Impl(), a.Borrowed())
	}
	if err := push(context.Background(), inst, a, 2); err != nil {
		t.Fatal(err)
	}
	if n, err := consume(context.Background(), inst, a); n != 3 || err != nil {
		t.Fatal(n, err)
	}
	if err := push(context.Background(), inst, a, 2); !errors.Is(err, component.ErrMoved) {
		t.Fatal(err)
	}
	accs := blMust(makeAccs(context.Background(), inst, 3))
	if len(accs) != 3 || accs[2].Type() != accType || accs[2].Instance() != inst {
		t.Fatal(accs)
	}
	if n, err := sumAccs(context.Background(), inst, accs); n != 3 || err != nil {
		t.Fatal(n, err)
	}
}

// A bound call that fails before reaching the guest leaves its owns with
// the caller, and its borrows unlent.
func TestBindOwnKeptByFailedCall(t *testing.T) {
	e := testenv.MustEngine(t)
	drops := 0
	l := blResLinker(t, e, &drops)
	pre := blPre(t, l, testenv.Component(t, e, "resguest"))
	inst := blInstance(t, e, pre)
	ctx := context.Background()
	done, cancel := context.WithCancel(ctx)
	cancel()
	pass := blMust(component.Bind[func(context.Context, *component.Instance, *blCounter) (*blCounter, error)](pre, blResAPI, "pass"))
	sum := blMust(component.Bind[func(context.Context, *component.Instance, []*blCounter) (uint32, error)](pre, blResAPI, "sum-counters"))
	h := component.NewResource(blCounterType, &blCounterImpl{n: 5, drops: &drops})

	if _, err := pass(done, inst, &blCounter{h}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	// The second element is h again, which doesn't encode.
	if _, err := sum(ctx, inst, []*blCounter{{h}, {h}}); !errors.Is(err, component.ErrMoved) {
		t.Fatal(err)
	}
	if n, err := sum(ctx, inst, []*blCounter{{h}}); n != 5 || err != nil || drops != 1 {
		t.Fatal(n, err, drops)
	}
}

func BenchmarkBind(b *testing.B) {
	e := testenv.MustEngine(b)
	l := component.NewLinker(e)
	defer l.Close()
	blDefineHost(b, l, &blBindHost{})
	pre := blPre(b, l, testenv.Component(b, e, "guest"))
	inst := blInstance(b, e, pre)
	add := blMust(component.Bind[func(context.Context, *component.Instance, uint32, uint32) (uint32, error)](pre, blAPIIface, "add"))
	transform := blMust(component.Bind[func(context.Context, *component.Instance, blPoint, int32) (blPoint, error)](pre, blAPIIface, "transform"))
	callAddOne := blMust(component.Bind[func(context.Context, *component.Instance, uint32) (uint32, error)](pre, blAPIIface, "call-add-one"))
	b.Run("Add", func(b *testing.B) {
		for b.Loop() {
			add(context.Background(), inst, 1, 2)
		}
	})
	b.Run("Transform", func(b *testing.B) {
		for b.Loop() {
			transform(context.Background(), inst, blPoint{1, 2}, 3)
		}
	})
	b.Run("HostAddOne", func(b *testing.B) { // per host call
		for b.Loop() {
			callAddOne(context.Background(), inst, 100)
		}
		b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/100, "ns/hostcall")
	})
}
