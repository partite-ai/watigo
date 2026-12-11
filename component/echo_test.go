//go:build (arm64 || amd64) && (darwin || linux || windows)

package component_test

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/component/types"
)

// Round trips through the guest's api.echo*, which pass their arguments to
// the host's host.echo* and return what the host returns. Each call lowers
// and lifts the values in both directions: Go -> guest (export arguments),
// guest -> Go (host function arguments), Go -> guest (host results) and
// guest -> Go (export results).

var (
	coreTypeWide       = types.Flags{Name: "wide", Flags: coreWideNames()}
	coreTypeMixed      = types.Variant{Name: "mixed", Cases: []types.Case{{Name: "a", Type: types.F32}, {Name: "b", Type: types.S64}, {Name: "c", Type: types.String}, {Name: "d"}}}
	coreTypeEverything = types.Record{Name: "everything", Fields: []types.Field{
		{Name: "a", Type: types.Bool}, {Name: "b", Type: types.S8}, {Name: "c", Type: types.U8},
		{Name: "d", Type: types.S16}, {Name: "e", Type: types.U16}, {Name: "f", Type: types.S32},
		{Name: "g", Type: types.U32}, {Name: "h", Type: types.S64}, {Name: "i", Type: types.U64},
		{Name: "j", Type: types.F32}, {Name: "k", Type: types.F64}, {Name: "l", Type: types.Char},
		{Name: "m", Type: types.String}, {Name: "n", Type: types.List{Elem: coreTypePoint}},
		{Name: "o", Type: types.List{Elem: types.String}}, {Name: "p", Type: types.Option{Elem: coreTypePoint}},
		{Name: "q", Type: types.Result{Err: types.String}}, {Name: "r", Type: coreTypeWide},
		{Name: "s", Type: types.Tuple{Elems: []types.Type{types.U8, types.String}}},
		{Name: "t", Type: coreTypeMixed}, {Name: "u", Type: types.List{Elem: types.List{Elem: types.S16}}},
	}}
	coreTypeEcho      = &types.Func{Params: []types.Param{{Name: "v", Type: coreTypeEverything}}, Result: coreTypeEverything}
	coreTypeEchoMixed = &types.Func{
		Params: []types.Param{{Name: "m", Type: coreTypeMixed}, {Name: "n", Type: types.Option{Elem: types.F32}}},
		Result: types.Tuple{Elems: []types.Type{coreTypeMixed, types.Option{Elem: types.F32}}},
	}
	coreTypeEchoScalars = &types.Func{
		Params: []types.Param{
			{Name: "a", Type: types.Bool}, {Name: "b", Type: types.S8}, {Name: "c", Type: types.U16},
			{Name: "d", Type: types.S64}, {Name: "e", Type: types.F32}, {Name: "f", Type: types.F64}, {Name: "g", Type: types.Char},
		},
		Result: types.Tuple{Elems: []types.Type{types.Bool, types.S8, types.U16, types.S64, types.F32, types.F64, types.Char}},
	}
	coreTypeTakeStrings = &types.Func{Params: []types.Param{{Name: "s", Type: types.List{Elem: types.String}}}, Result: types.U64}
	coreEchoTypes       = map[string]*types.Func{
		"echo": coreTypeEcho, "echo-mixed": coreTypeEchoMixed, "echo-scalars": coreTypeEchoScalars, "take-strings": coreTypeTakeStrings,
	}
)

func coreWideNames() []string {
	n := make([]string, 32)
	for i := range n {
		n[i] = fmt.Sprintf("w%d", i)
	}
	return n
}

// coreMixed is variant mixed { a(f32), b(s64), c(string), d }.
type coreMixed interface{ isCoreMixed() }

type (
	coreMixedA struct{ Value float32 }
	coreMixedB struct{ Value int64 }
	coreMixedC struct{ Value string }
	coreMixedD struct{}
)

func (coreMixedA) isCoreMixed() {}
func (coreMixedB) isCoreMixed() {}
func (coreMixedC) isCoreMixed() {}
func (coreMixedD) isCoreMixed() {}

func init() {
	component.RegisterVariant[coreMixed](coreMixedA{}, coreMixedB{}, coreMixedC{}, coreMixedD{})
}

// coreEverything is record everything, with the Go types generated code
// uses.
type coreEverything struct {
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
	N []corePoint
	O []string
	P component.Option[corePoint]
	Q component.Result[struct{}, string]
	R uint32 // flags wide
	S struct {
		F0 uint8
		F1 string
	}
	T coreMixed
	U [][]int16
}

// coreDefineEchoHost defines host.echo* and host.take-strings with Define:
// each echo returns its arguments. typed picks concrete Go types; otherwise
// ...any, decoding to the default Go types.
func coreDefineEchoHost(l *component.Linker, typed bool) error {
	const iface = coreHostIface
	takeStrings := func(s []string) uint64 {
		var n uint64
		for _, x := range s {
			n += uint64(len(x))
		}
		return n
	}
	if typed {
		for name, fn := range map[string]any{
			"echo": func(v coreEverything) coreEverything { return v },
			"echo-mixed": func(m coreMixed, n component.Option[float32]) (coreMixed, component.Option[float32]) {
				return m, n
			},
			"echo-scalars": func(a bool, b int8, c uint16, d int64, e float32, f float64, g rune) (bool, int8, uint16, int64, float32, float64, rune) {
				return a, b, c, d, e, f, g
			},
			"take-strings": takeStrings,
		} {
			if err := component.Define(l, iface, name, coreEchoTypes[name], fn); err != nil {
				return err
			}
		}
		return nil
	}
	if err := component.Define(l, iface, "echo", coreTypeEcho, func(args ...any) (any, error) {
		return args[0], nil
	}); err != nil {
		return err
	}
	if err := component.Define(l, iface, "echo-mixed", coreTypeEchoMixed, func(args ...any) (any, error) {
		return struct{ F0, F1 any }{args[0], args[1]}, nil
	}); err != nil {
		return err
	}
	if err := component.Define(l, iface, "echo-scalars", coreTypeEchoScalars, func(args ...any) (any, error) {
		return struct{ F0, F1, F2, F3, F4, F5, F6 any }{args[0], args[1], args[2], args[3], args[4], args[5], args[6]}, nil
	}); err != nil {
		return err
	}
	return component.Define(l, iface, "take-strings", coreTypeTakeStrings, func(args ...any) (any, error) {
		return takeStrings(args[0].([]string)), nil
	})
}

// coreEverythingDyn is an everything with the default Go types, as the
// dynamic API decodes it. Empty lists of numbers decode to nil.
func coreEverythingDyn(i int) map[string]any {
	point := func(x, y int32) map[string]any { return map[string]any{"x": x, "y": y} }
	mixed := []component.Variant{
		{Case: "a", Value: float32(-1.25)},
		{Case: "b", Value: int64(math.MinInt64 + 1)},
		{Case: "c", Value: "mixed ✓"},
		{Case: "d"},
	}[i%4]
	opt := component.Some[any](point(-7, 8))
	res := component.Result[any, any]{IsErr: true, Err: "bad"}
	if i%2 == 1 {
		opt, res = component.Option[any]{}, component.Result[any, any]{}
	}
	return map[string]any{
		"a": i%2 == 0, "b": -5 - int8(i), "c": uint8(250), "d": int16(-30000),
		"e": uint16(65000), "f": int32(-2_000_000_000), "g": uint32(4_000_000_000),
		"h": int64(-9_000_000_000_000_000_000), "i": uint64(18_000_000_000_000_000_000),
		"j": float32(-1.5), "k": math.Pi, "l": '🦀', "m": "héllo",
		"n": []map[string]any{point(1, -2), point(math.MaxInt32, math.MinInt32)},
		"o": []string{"a", "", "ccc"},
		"p": opt, "q": res,
		"r": []string{"w0", "w17", "w31"},
		"s": struct {
			F0 uint8
			F1 string
		}{255, "tup"},
		"t": mixed,
		"u": [][]int16{{-1, 2}, nil, {math.MinInt16}},
	}
}

// coreEverythingTyped is coreEverythingDyn(i) as a coreEverything.
func coreEverythingTyped(i int) coreEverything {
	mixed := []coreMixed{coreMixedA{-1.25}, coreMixedB{math.MinInt64 + 1}, coreMixedC{"mixed ✓"}, coreMixedD{}}[i%4]
	opt := component.Some(corePoint{-7, 8})
	res := component.Result[struct{}, string]{IsErr: true, Err: "bad"}
	if i%2 == 1 {
		opt, res = component.None[corePoint](), component.Result[struct{}, string]{}
	}
	v := coreEverything{
		A: i%2 == 0, B: -5 - int8(i), C: 250, D: -30000, E: 65000, F: -2_000_000_000, G: 4_000_000_000,
		H: -9_000_000_000_000_000_000, I: 18_000_000_000_000_000_000, J: -1.5, K: math.Pi, L: '🦀', M: "héllo",
		N: []corePoint{{1, -2}, {math.MaxInt32, math.MinInt32}},
		O: []string{"a", "", "ccc"},
		P: opt, Q: res,
		R: 1<<0 | 1<<17 | 1<<31,
		T: mixed,
		U: [][]int16{{-1, 2}, nil, {math.MinInt16}},
	}
	v.S.F0, v.S.F1 = 255, "tup"
	return v
}

func TestComponentRoundTrip(t *testing.T) {
	for _, typedHost := range []bool{false, true} {
		t.Run(fmt.Sprintf("typedHost=%v", typedHost), func(t *testing.T) {
			kind := coreDynamicHost
			if typedHost {
				kind = coreBoundHost
			}
			g := newCoreGuest(t, kind)
			for name, ty := range map[string]*types.Func{"echo": coreTypeEcho, "echo-mixed": coreTypeEchoMixed, "echo-scalars": coreTypeEchoScalars} {
				f, err := g.inst.Func(coreAPIIface, name)
				if err != nil {
					t.Fatal(err)
				}
				if err := f.Check(ty); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
			}

			// The dynamic API: values of the default Go types come back
			// as they went.
			call := func(name string, args ...any) any {
				t.Helper()
				f := coreBind[coreDyn](t, g.pre, name)
				// Twice: the first call builds the codecs of the arguments'
				// dynamic types.
				var r any
				for range 2 {
					var err error
					if r, err = f(context.Background(), g.inst, args...); err != nil {
						t.Fatalf("%s: %v", name, err)
					}
				}
				return r
			}
			type mixedTuple = struct {
				F0 component.Variant
				F1 component.Option[any]
			}
			for i := range 4 {
				v := coreEverythingDyn(i)
				if got := call("echo", v); !reflect.DeepEqual(got, v) {
					t.Fatalf("echo %d:\n got %#v\nwant %#v", i, got, v)
				}
				m := v["t"].(component.Variant)
				for _, n := range []component.Option[any]{{}, component.Some[any](float32(math.Inf(-1)))} {
					want := mixedTuple{m, n}
					if got := call("echo-mixed", m, n); !reflect.DeepEqual(got, want) {
						t.Fatalf("echo-mixed:\n got %#v\nwant %#v", got, want)
					}
				}
			}
			type scalars = struct {
				F0 bool
				F1 int8
				F2 uint16
				F3 int64
				F4 float32
				F5 float64
				F6 rune
			}
			sv := scalars{true, -128, 65535, -1, 3.5, -0.25, 'é'}
			args := []any{sv.F0, sv.F1, sv.F2, sv.F3, sv.F4, sv.F5, sv.F6}
			if got := call("echo-scalars", args...); got != sv {
				t.Fatalf("echo-scalars:\n got %#v\nwant %#v", got, sv)
			}

			// The same with concrete Go types.
			echo := coreBind[func(context.Context, *component.Instance, coreEverything) (coreEverything, error)](t, g.pre, "echo")
			echoMixed := coreBind[func(context.Context, *component.Instance, coreMixed, component.Option[float32]) (coreMixed, component.Option[float32], error)](t, g.pre, "echo-mixed")
			echoScalars := coreBind[func(context.Context, *component.Instance, bool, int8, uint16, int64, float32, float64, rune) (bool, int8, uint16, int64, float32, float64, rune, error)](t, g.pre, "echo-scalars")
			for i := range 4 {
				v := coreEverythingTyped(i)
				if got, err := echo(context.Background(), g.inst, v); err != nil || !reflect.DeepEqual(got, v) {
					t.Fatalf("typed echo %d: %v\n got %#v\nwant %#v", i, err, got, v)
				}
				for _, n := range []component.Option[float32]{{}, component.Some(float32(math.Inf(-1)))} {
					if m, o, err := echoMixed(context.Background(), g.inst, v.T, n); err != nil || m != v.T || o != n {
						t.Fatalf("typed echo-mixed: %#v %#v %v", m, o, err)
					}
				}
			}
			if a, b, c, d, e, f, gg, err := echoScalars(context.Background(), g.inst, sv.F0, sv.F1, sv.F2, sv.F3, sv.F4, sv.F5, sv.F6); err != nil ||
				(scalars{a, b, c, d, e, f, gg}) != sv {
				t.Fatalf("typed echo-scalars: %v %v %v %v %v %v %v %v", a, b, c, d, e, f, gg, err)
			}

			// Binding rejects invalid values before calling, so the
			// instance stays usable.
			bad := append([]any(nil), args...)
			bad[6] = rune(0xd800)
			if _, err := coreBind[coreDyn](t, g.pre, "echo-scalars")(context.Background(), g.inst, bad...); err == nil {
				t.Fatal("surrogate char accepted")
			}
			if _, _, _, _, _, _, _, err := echoScalars(context.Background(), g.inst, sv.F0, sv.F1, sv.F2, sv.F3, sv.F4, sv.F5, 0xd800); err == nil {
				t.Fatal("surrogate char accepted by a typed binding")
			}
			if got := call("echo-scalars", args...); got != sv {
				t.Fatalf("echo-scalars after error:\n got %#v", got)
			}
			// So does the runtime, for values the call API writes unchecked.
			// A failed lowering leaves the instance trapped, as in wasmtime.
			f, err := g.inst.Func(coreAPIIface, "echo-scalars")
			if err != nil {
				t.Fatal(err)
			}
			fr, err := f.Begin()
			if err != nil {
				t.Fatal(err)
			}
			w := fr.Args()
			w.Bool(true)
			w.S8(-128)
			w.U16(65535)
			w.S64(-1)
			w.F32(0)
			w.F64(0)
			w.Char(0xd800)
			if err := fr.Call(context.Background()); err == nil || !strings.Contains(err.Error(), "invalid char") {
				t.Fatalf("runtime accepted a surrogate char: %v", err)
			}
			if _, err := g.api.Add(context.Background(), 1, 2); err == nil {
				t.Fatal("instance usable after a failed lowering")
			}
		})
	}
}

// A component can pass or return many references to the same memory, which
// costs it nothing and the host a copy each. Hostcall fuel bounds the bytes
// one call may lift, counting each reference, as in wasmtime.
func TestComponentHostcallFuel(t *testing.T) {
	const fuelErr = "fuel allocated for hostcalls has been exhausted"
	call := func(t *testing.T, fuel int, name string, n, size uint32) (any, error) {
		t.Helper()
		g := newCoreGuest(t, coreCursorHost)
		if fuel != 0 {
			if err := component.SetHostcallFuel(g.store, fuel); err != nil {
				t.Fatal(err)
			}
		}
		return coreBind[coreDyn](t, g.pre, name)(context.Background(), g.inst, n, size)
	}
	// Host function arguments: 100 references to 1000 bytes fit; 1000
	// references to 1 MiB (1000 MiB) exceed the default 128 MiB.
	if r, err := call(t, 0, "alias-in", 100, 1000); err != nil || r != uint64(100_000) {
		t.Fatalf("alias-in within the default: %v %v", r, err)
	}
	if _, err := call(t, 0, "alias-in", 1000, 1<<20); err == nil || !strings.Contains(err.Error(), fuelErr) {
		t.Fatalf("alias-in over the default: %v", err)
	}
	// A configured limit.
	if _, err := call(t, 1<<20, "alias-in", 1000, 1000); err != nil {
		t.Fatalf("alias-in within 1 MiB: %v", err)
	}
	if _, err := call(t, 1<<20, "alias-in", 1100, 1000); err == nil || !strings.Contains(err.Error(), fuelErr) {
		t.Fatalf("alias-in over 1 MiB: %v", err)
	}
	// Export results.
	if _, err := call(t, 0, "alias-out", 200, 1<<20); err == nil || !strings.Contains(err.Error(), fuelErr) {
		t.Fatalf("alias-out over the default: %v", err)
	}
}

// Export results are copied into Go memory, and returned without a further
// copy; later calls must not change them. Small and large results take
// different paths (copied before or after the instance's post-return call).
func TestComponentResultsOwned(t *testing.T) {
	g := newCoreGuest(t, coreCursorHost)
	greet := coreBind[coreDyn](t, g.pre, "greet")
	echoBytes := coreBind[func(context.Context, *component.Instance, []byte) ([]byte, error)](t, g.pre, "echo-bytes")
	big := strings.Repeat("x", 4000)
	bigBytes := make([]byte, 5000)
	for i := range bigBytes {
		bigBytes[i] = byte(i)
	}
	names := []string{"a", big, "b", big + "y"}
	var greets, dyn []string
	var echoes, bound [][]byte
	for _, name := range names {
		r, err := g.api.Greet(context.Background(), name)
		if err != nil {
			t.Fatal(err)
		}
		greets = append(greets, r)
		d, err := greet(context.Background(), g.inst, name)
		if err != nil {
			t.Fatal(err)
		}
		dyn = append(dyn, d.(string))
		e, err := g.api.EchoBytes(context.Background(), bigBytes[:len(name)])
		if err != nil {
			t.Fatal(err)
		}
		echoes = append(echoes, e)
		b, err := echoBytes(context.Background(), g.inst, bigBytes[:len(name)])
		if err != nil {
			t.Fatal(err)
		}
		bound = append(bound, b)
	}
	g.api.Greet(context.Background(), strings.Repeat("z", 3000))
	g.api.EchoBytes(context.Background(), make([]byte, 3000))
	runtime.GC()
	for i, name := range names {
		want := "hello, " + name + "!"
		if greets[i] != want || dyn[i] != want ||
			string(echoes[i]) != string(bigBytes[:len(name)]) || string(bound[i]) != string(bigBytes[:len(name)]) {
			t.Fatalf("result %d changed", i)
		}
	}
}
