//go:build (arm64 || amd64) && (darwin || linux || windows)

package watigo

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
)

// A Go function of every value type's Go types, and the slots it reads
// and writes: integers zero-extended, floats as their bits, a v128 in two
// slots, little-endian.
func TestTypedHostFunc(t *testing.T) {
	type ctxKey struct{}
	ctx := context.WithValue(context.Background(), ctxKey{}, "the call's")
	var caller *Caller
	h, err := NewHostFunc(
		FuncType{
			Params:  []ValType{I32, I32, I64, I64, F32, F64, V128, ExternRef},
			Results: []ValType{V128, F64, F32, I32, I64, ExternRef},
		},
		func(ctx context.Context, c *Caller, a int32, b uint32, x int64, y uint64, f float32, d float64, v Vec128, r Ref) (Vec128, float64, float32, int32, uint64, Ref, error) {
			if ctx.Value(ctxKey{}) != "the call's" || c != caller {
				t.Errorf("context %v, caller %p", ctx.Value(ctxKey{}), c)
			}
			if a != -1 || b != 1<<31 || x != -2 || y != 1<<63 || f != 1.5 || d != -2.25 || v != (Vec128{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}) || r != 5 {
				t.Errorf("params %v %v %v %v %v %v %v %v", a, b, x, y, f, d, v, r)
			}
			slices.Reverse(v[:])
			return v, d * 2, f * 2, a * 3, y + 1, r + 1, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	caller = &Caller{}
	stack := []uint64{
		0xffffffff, 1 << 31, ^uint64(1), 1 << 63, uint64(math.Float32bits(1.5)), math.Float64bits(-2.25), 0x0807060504030201, 0x100f0e0d0c0b0a09, 5,
	}
	if err := h.fn(ctx, caller, stack); err != nil {
		t.Fatal(err)
	}
	want := []uint64{0x090a0b0c0d0e0f10, 0x0102030405060708, math.Float64bits(-4.5), uint64(math.Float32bits(3)), 0xfffffffd, 1<<63 + 1, 6}
	for i, w := range want {
		if stack[i] != w {
			t.Errorf("result slot %d = %#x, want %#x", i, stack[i], w)
		}
	}
	if ft := h.Type(); len(ft.Params) != 8 || len(ft.Results) != 6 {
		t.Errorf("Type() = %v", ft)
	}
}

// A typed host function's error traps the call; through a Linker, a typed
// function runs as an import.
func TestTypedHostFuncInModule(t *testing.T) {
	e, err := engine()
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.DeserializeModule(readFile(t, cwasm("basic")))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	refused := errors.New("refused")
	l := NewLinker()
	if err := l.DefineFunc("host", "add_one", FuncType{[]ValType{I32}, []ValType{I32}}, func(x uint32) (uint32, error) {
		if x == 0xdead {
			return 0, refused
		}
		return x + 1, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := l.DefineFunc("host", "gc_and_grow", FuncType{[]ValType{I32}, []ValType{I32}}, gcAndGrow); err != nil {
		t.Fatal(err)
	}
	s := NewStore(e)
	defer s.Close()
	inst, err := l.Instantiate(context.Background(), s, m)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := inst.Func("call_host")
	r := []uint64{5}
	if err := f.Call(context.Background(), r); err != nil || r[0] != 7 {
		t.Fatalf("call_host(5) = %d, %v", r[0], err)
	}
	r[0] = 0xdead
	if err := f.Call(context.Background(), r); !errors.Is(err, refused) {
		t.Fatalf("call_host(0xdead) = %v, want the host function's error", err)
	}
}

// fn must fit the function type: NewHostFunc says how it doesn't.
func TestHostFuncChecked(t *testing.T) {
	i32 := FuncType{[]ValType{I32}, []ValType{I32}}
	for _, c := range []struct {
		name string
		t    FuncType
		fn   any
		want string
	}{
		{"not a function", i32, 7, "int is not a function"},
		{"nil stack form", i32, (func(context.Context, *Caller, []uint64) error)(nil), "fn is nil"},
		{"nil function", i32, (func(int32) int32)(nil), "is not a function"},
		{"too few parameters", i32, func() int32 { return 0 }, "fn takes 0 values, and the function type has 1 parameters"},
		{"too many results", i32, func(int32) (int32, int32) { return 0, 0 }, "fn returns 2 values, and the function type has 1 results"},
		{"wrong parameter type", i32, func(int64) int32 { return 0 }, "parameter 0: int64 is int64; i32 needs int32 or uint32"},
		{"wrong result type", i32, func(int32) float32 { return 0 }, "result 0: float32 is float32; i32 needs int32 or uint32"},
		{"uint64 for a reference", FuncType{Params: []ValType{ExternRef}}, func(uint64) {}, "externref needs Ref"},
		{"variadic", i32, func(...int32) int32 { return 0 }, "variadic"},
		{"caller before context", i32, func(*Caller, context.Context, int32) int32 { return 0 }, "fn takes 2 values"},
		{"not a value type", FuncType{Params: []ValType{0x42}}, func(context.Context, *Caller, []uint64) error { return nil }, "ValType(0x42) is not a value type"},
	} {
		if _, err := NewHostFunc(c.t, c.fn); err == nil || !strings.Contains(err.Error(), c.want) || !strings.HasPrefix(err.Error(), "watigo: NewHostFunc: ") {
			t.Errorf("%s: %v; want an error with %q", c.name, err, c.want)
		}
	}
	if _, err := NewHostFunc(i32, func(ctx context.Context, c *Caller, s []uint64) error { return nil }); err != nil {
		t.Errorf("the stack form: %v", err)
	}
	type stackForm func(context.Context, *Caller, []uint64) error
	if _, err := NewHostFunc(i32, stackForm(func(ctx context.Context, c *Caller, s []uint64) error { return nil })); err != nil {
		t.Errorf("the stack form, as a named type: %v", err)
	}
}
