//go:build (arm64 || amd64) && (darwin || linux || windows) && !watigo_nocompiler

package watigo

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/partite-ai/watigo/internal/rt"
)

// nestWasm calls back and forth through a host function h:
//
//	(module
//	  (import "env" "h" (func $h (param i32) (result i32)))
//	  (func $down (export "down") (param i32) (result i32)
//	    (if (result i32) (i32.eqz (local.get 0))
//	      (then (call $h (i32.const 0)))
//	      (else (call $down (i32.sub (local.get 0) (i32.const 1))))))
//	  (func (export "inner") (param i32) (result i32) (call $h (local.get 0))))
var nestWasm = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x06, 0x01, 0x60, 0x01, 0x7f, 0x01, 0x7f,
	0x02, 0x09, 0x01, 0x03, 0x65, 0x6e, 0x76, 0x01, 0x68, 0x00, 0x00, 0x03, 0x03, 0x02, 0x00, 0x00,
	0x07, 0x10, 0x02, 0x04, 0x64, 0x6f, 0x77, 0x6e, 0x00, 0x01, 0x05, 0x69, 0x6e, 0x6e, 0x65, 0x72,
	0x00, 0x02, 0x0a, 0x1d, 0x02, 0x14, 0x00, 0x20, 0x00, 0x45, 0x04, 0x7f, 0x41, 0x00, 0x10, 0x00,
	0x05, 0x20, 0x00, 0x41, 0x01, 0x6b, 0x10, 0x01, 0x0b, 0x0b, 0x06, 0x00, 0x20, 0x00, 0x10, 0x00,
	0x0b, 0x00, 0x11, 0x04, 0x6e, 0x61, 0x6d, 0x65, 0x01, 0x0a, 0x02, 0x00, 0x01, 0x68, 0x01, 0x04,
	0x64, 0x6f, 0x77, 0x6e,
}

type nest struct {
	s           *Store
	inst        *Instance
	down, inner *Func
}

// newNest instantiates nestWasm with h as its import.
func newNest(t *testing.T, h func(ctx context.Context, n *nest, c *Caller, x uint32) (uint32, error)) *nest {
	t.Helper()
	e, _ := engine()
	m, err := e.CompileModule(nestWasm)
	if err != nil {
		t.Fatal(err)
	}
	n := &nest{s: NewStore(e)}
	t.Cleanup(func() { n.s.Close() })
	inst, err := n.s.Instantiate(context.Background(), m, []Extern{i32Func(func(ctx context.Context, c *Caller, stack []uint64) error {
		r, err := h(ctx, n, c, uint32(stack[0]))
		stack[0] = uint64(r)
		return err
	})})
	if err != nil {
		t.Fatal(err)
	}
	n.inst = inst
	n.down, _ = inst.Func("down")
	n.inner, _ = inst.Func("inner")
	return n
}

// call calls f(x) on n's store.
func (n *nest) call(ctx context.Context, f *Func, x uint32) (uint32, error) {
	r := []uint64{uint64(x)}
	err := f.Call(ctx, r)
	return uint32(r[0]), err
}

// A call nested in a host function leaves the native stack as it found it:
// each outermost call starts from the top. Deep wasm under a nested call
// used to take its stack from every later call, until one overflowed.
func TestNestedCallsKeepStack(t *testing.T) {
	n := newNest(t, func(ctx context.Context, n *nest, c *Caller, x uint32) (uint32, error) {
		if x == 0 {
			return n.call(ctx, n.inner, 1)
		}
		return 7, nil
	})
	for i := range 300 {
		r, err := n.call(context.Background(), n.down, 5000)
		if err != nil || r != 7 {
			t.Fatalf("call %d: %d, %v", i, r, err)
		}
	}
}

// runtime.Goexit in a host function, directly or under a nested call,
// abandons the call: its wasm frames can't resume, so the store closes.
func TestGoexitClosesStore(t *testing.T) {
	for _, nested := range []bool{false, true} {
		n := newNest(t, func(ctx context.Context, n *nest, c *Caller, x uint32) (uint32, error) {
			if x == 0 && nested {
				return n.call(ctx, n.inner, 1)
			}
			runtime.Goexit()
			return 0, nil
		})
		done := make(chan struct{})
		go func() {
			defer close(done)
			n.call(context.Background(), n.down, 10)
		}()
		<-done
		if _, err := n.call(context.Background(), n.down, 0); !errors.Is(err, ErrClosed) {
			t.Fatalf("nested %v: call after Goexit = %v, want ErrClosed", nested, err)
		}
		if err := n.s.Close(); err != nil {
			t.Fatalf("nested %v: Close = %v", nested, err)
		}
	}
	// The runtime is fine.
	n := newNest(t, func(context.Context, *nest, *Caller, uint32) (uint32, error) { return 7, nil })
	if r, err := n.call(context.Background(), n.down, 3); err != nil || r != 7 {
		t.Fatalf("new store: %d, %v", r, err)
	}
}

// A host function as deeply nested as calls go can still use the store in
// ways that run no wasm, such as looking up an export.
func TestLookupAtMaxDepth(t *testing.T) {
	// The host function is called at depth x.
	looked, tooDeep := 0, 0
	n := newNest(t, func(ctx context.Context, n *nest, c *Caller, x uint32) (uint32, error) {
		if f, err := n.inst.Func("down"); err != nil || f == nil {
			return 0, fmt.Errorf("lookup at depth %d: %v", x, err)
		}
		looked = int(x)
		r, err := n.call(ctx, n.inner, x+1)
		if errors.Is(err, ErrTooDeep) && tooDeep == 0 {
			tooDeep = int(x)
			return 7, nil
		}
		return r, err
	})
	if r, err := n.call(context.Background(), n.inner, 1); err != nil || r != 7 {
		t.Fatalf("call: %d, %v", r, err)
	}
	if looked != rt.MaxDepth || tooDeep != rt.MaxDepth {
		t.Fatalf("looked up at depth %d, too deep at %d; want both %d", looked, tooDeep, rt.MaxDepth)
	}
}

// Calls nested too deeply fail with ErrTooDeep, and leave nothing behind: a
// context of theirs that ends later doesn't interrupt the store.
func TestTooDeep(t *testing.T) {
	n := newNest(t, func(ctx context.Context, n *nest, c *Caller, x uint32) (uint32, error) {
		if x == 1000 {
			return 7, nil
		}
		return n.call(ctx, n.inner, x+1)
	})
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := n.call(ctx, n.inner, 1); !errors.Is(err, ErrTooDeep) {
		t.Fatalf("deep call = %v, want ErrTooDeep", err)
	}
	cancel()
	if r, err := n.call(context.Background(), n.inner, 1000); err != nil || r != 7 {
		t.Fatalf("call after the deep one's context ended: %d, %v", r, err)
	}
}

// zeroWasm calls set(42), then returns what none returns:
//
//	(module
//	  (import "env" "set" (func $set (param i64) (result i64)))
//	  (import "env" "none" (func $none (result i64)))
//	  (func (export "run") (result i64)
//	    (drop (call $set (i64.const 42)))
//	    (call $none)))
var zeroWasm = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x0a, 0x02, 0x60, 0x01, 0x7e, 0x01, 0x7e,
	0x60, 0x00, 0x01, 0x7e, 0x02, 0x16, 0x02, 0x03, 0x65, 0x6e, 0x76, 0x03, 0x73, 0x65, 0x74, 0x00,
	0x00, 0x03, 0x65, 0x6e, 0x76, 0x04, 0x6e, 0x6f, 0x6e, 0x65, 0x00, 0x01, 0x03, 0x02, 0x01, 0x01,
	0x07, 0x07, 0x01, 0x03, 0x72, 0x75, 0x6e, 0x00, 0x02, 0x0a, 0x0b, 0x01, 0x09, 0x00, 0x42, 0x2a,
	0x10, 0x00, 0x1a, 0x10, 0x01, 0x0b, 0x00, 0x13, 0x04, 0x6e, 0x61, 0x6d, 0x65, 0x01, 0x0c, 0x02,
	0x00, 0x03, 0x73, 0x65, 0x74, 0x01, 0x04, 0x6e, 0x6f, 0x6e, 0x65,
}

// A host function's stack slots past its parameters start zeroed: a
// result it doesn't write isn't the previous call's. (set leaves 42 in the
// slot, as its result; none's result is in the same slot.)
func TestHostResultsStartZeroed(t *testing.T) {
	e, _ := engine()
	m, err := e.CompileModule(zeroWasm)
	if err != nil {
		t.Fatal(err)
	}
	s := NewStore(e)
	defer s.Close()
	set := mustHostFunc(FuncType{[]ValType{I64}, []ValType{I64}}, func(ctx context.Context, c *Caller, stack []uint64) error { return nil })
	none := mustHostFunc(FuncType{nil, []ValType{I64}}, func(context.Context, *Caller, []uint64) error { return nil })
	inst, err := s.Instantiate(context.Background(), m, []Extern{set, none})
	if err != nil {
		t.Fatal(err)
	}
	run, _ := inst.Func("run")
	r := make([]uint64, 1)
	if err := run.Call(context.Background(), r); err != nil || r[0] != 0 {
		t.Fatalf("run = %d, %v; want 0", r[0], err)
	}
}

func TestEmptyInput(t *testing.T) {
	e, _ := engine()
	if _, err := e.CompileModule(nil); err == nil {
		t.Error("CompileModule(nil) succeeded")
	}
	if _, err := e.Precompile(nil); err == nil {
		t.Error("Precompile(nil) succeeded")
	}
	if _, err := e.DeserializeModule(nil); err == nil {
		t.Error("DeserializeModule(nil) succeeded")
	}
}

// A closed engine's methods return ErrClosed, and a store made with it
// starts closed.
func TestClosedEngine(t *testing.T) {
	e, err := NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	art, err := e.Precompile(nestWasm)
	if err != nil {
		t.Fatal(err)
	}
	e.Close()
	if _, err := e.CompileModule(nestWasm); !errors.Is(err, ErrClosed) {
		t.Errorf("CompileModule = %v", err)
	}
	if _, err := e.Precompile(nestWasm); !errors.Is(err, ErrClosed) {
		t.Errorf("Precompile = %v", err)
	}
	if _, err := e.DeserializeModule(art); !errors.Is(err, ErrClosed) {
		t.Errorf("DeserializeModule = %v", err)
	}
	s := NewStore(e)
	if _, err := s.MemoryUsed(); !errors.Is(err, ErrClosed) {
		t.Errorf("a new store's MemoryUsed = %v", err)
	}
	if err := s.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
}

// v128Wasm passes v128 values to and from Go:
//
//	(module
//	  (import "env" "mix" (func $mix (param i32 v128 i64) (result v128 i32)))
//	  (func (export "v") (result v128) (v128.const i64x2 1 2))
//	  (func (export "high") (param v128) (result i64) (i64x2.extract_lane 1 (local.get 0)))
//	  (func (export "mix") (param i32 v128 i64) (result v128 i32)
//	    (call $mix (local.get 0) (local.get 1) (local.get 2))))
var v128Wasm = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x12, 0x03, 0x60, 0x03, 0x7f, 0x7b, 0x7e,
	0x02, 0x7b, 0x7f, 0x60, 0x00, 0x01, 0x7b, 0x60, 0x01, 0x7b, 0x01, 0x7e, 0x02, 0x0b, 0x01, 0x03,
	0x65, 0x6e, 0x76, 0x03, 0x6d, 0x69, 0x78, 0x00, 0x00, 0x03, 0x04, 0x03, 0x01, 0x02, 0x00, 0x07,
	0x12, 0x03, 0x01, 0x76, 0x00, 0x01, 0x04, 0x68, 0x69, 0x67, 0x68, 0x00, 0x02, 0x03, 0x6d, 0x69,
	0x78, 0x00, 0x03, 0x0a, 0x29, 0x03, 0x14, 0x00, 0xfd, 0x0c, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x00, 0x00, 0x02, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x0b, 0x07, 0x00, 0x20, 0x00, 0xfd,
	0x1d, 0x01, 0x0b, 0x0a, 0x00, 0x20, 0x00, 0x20, 0x01, 0x20, 0x02, 0x10, 0x00, 0x0b,
}

// A v128 takes two slots of the stack, its low 64 bits then its high,
// both ways: as arguments and results of calls, and of host functions.
func TestV128(t *testing.T) {
	e, _ := engine()
	m, err := e.CompileModule(v128Wasm)
	if err != nil {
		t.Fatal(err)
	}
	s := NewStore(e)
	defer s.Close()
	// mix(a, v, b) = (v with its halves swapped and a and b added to them, a+b)
	mix := mustHostFunc(FuncType{[]ValType{I32, V128, I64}, []ValType{V128, I32}}, func(ctx context.Context, _ *Caller, stack []uint64) error {
		if len(stack) != 4 {
			return fmt.Errorf("stack has %d slots, want 4", len(stack))
		}
		a, lo, hi, b := stack[0], stack[1], stack[2], stack[3]
		stack[0], stack[1], stack[2] = hi+a, lo+b, uint64(uint32(a+b))
		return nil
	})
	inst, err := s.Instantiate(context.Background(), m, []Extern{mix})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	v, _ := inst.Func("v")
	r := make([]uint64, 2)
	if err := v.Call(ctx, r); err != nil || r[0] != 1 || r[1] != 2 {
		t.Errorf("v = %d, %v; want [1 2]", r, err)
	}
	if err := v.Call(ctx, r[:1]); err == nil || !strings.Contains(err.Error(), "stack") {
		t.Errorf("v with a 1-slot stack: %v", err)
	}
	high, _ := inst.Func("high")
	r = []uint64{3, 4}
	if err := high.Call(ctx, r); err != nil || r[0] != 4 {
		t.Errorf("high([3 4]) = %d, %v; want 4", r[0], err)
	}
	f, _ := inst.Func("mix")
	r = []uint64{10, 1, 2, 20, 99}
	if err := f.Call(ctx, r); err != nil || r[0] != 12 || r[1] != 21 || r[2] != 30 {
		t.Errorf("mix(10, [1 2], 20) = %d, %v; want [12 21 30]", r[:3], err)
	}
	if r[3] != 20 || r[4] != 99 {
		t.Errorf("Call wrote past the results: %d", r[3:])
	}
}

// v128GlobalWasm has v128 globals:
//
//	(module
//	  (global $g (export "g") (mut v128) (v128.const i32x4 0x04030201 0x08070605 0x0c0b0a09 0x100f0e0d))
//	  (global (export "c") v128 (v128.const i64x2 0 0))
//	  (global (export "i") (mut i32) (i32.const 0))
//	  ;; byte i of $g
//	  (func (export "byte") (param i32) (result i32)
//	    (i8x16.extract_lane_u 15 (i8x16.swizzle (global.get $g) (i8x16.splat (local.get 0))))))
var v128GlobalWasm = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x06, 0x01, 0x60, 0x01, 0x7f, 0x01, 0x7f,
	0x03, 0x02, 0x01, 0x00, 0x06, 0x30, 0x03, 0x7b, 0x01, 0xfd, 0x0c, 0x01, 0x02, 0x03, 0x04, 0x05,
	0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10, 0x0b, 0x7b, 0x00, 0xfd, 0x0c,
	0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x0b, 0x7f, 0x01, 0x41, 0x00, 0x0b, 0x07, 0x14, 0x04, 0x01, 0x67, 0x03, 0x00, 0x01, 0x63, 0x03,
	0x01, 0x01, 0x69, 0x03, 0x02, 0x04, 0x62, 0x79, 0x74, 0x65, 0x00, 0x00, 0x0a, 0x0f, 0x01, 0x0d,
	0x00, 0x23, 0x00, 0x20, 0x00, 0xfd, 0x0f, 0xfd, 0x0e, 0xfd, 0x16, 0x0f, 0x0b, 0x00, 0x0b, 0x04,
	0x6e, 0x61, 0x6d, 0x65, 0x07, 0x04, 0x01, 0x00, 0x01, 0x67,
}

// A v128 global is read and set as a Vec128, its bytes in wasm's order;
// Get and Set refuse it, and GetV128 and SetV128 refuse other globals.
func TestV128Global(t *testing.T) {
	e, _ := engine()
	m, err := e.CompileModule(v128GlobalWasm)
	if err != nil {
		t.Fatal(err)
	}
	s := NewStore(e)
	defer s.Close()
	ctx := context.Background()
	inst, err := s.Instantiate(ctx, m, nil)
	if err != nil {
		t.Fatal(err)
	}
	g := inst.Export("g").(*Global)
	c := inst.Export("c").(*Global)
	i := inst.Export("i").(*Global)
	byteOf, _ := inst.Func("byte")

	v, err := g.GetV128()
	if want := (Vec128{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}); err != nil || v != want {
		t.Fatalf("GetV128 = %v, %v; want %v", v, err, want)
	}
	slices.Reverse(v[:])
	if err := g.SetV128(v); err != nil {
		t.Fatal(err)
	}
	for k := range 16 {
		r := []uint64{uint64(k)}
		if err := byteOf.Call(ctx, r); err != nil || r[0] != uint64(16-k) {
			t.Errorf("byte %d after SetV128 = %d, %v; want %d", k, r[0], err, 16-k)
		}
	}
	if got, err := g.GetV128(); err != nil || got != v {
		t.Errorf("GetV128 after SetV128 = %v, %v; want %v", got, err, v)
	}

	if _, err := g.Get(); err == nil || !strings.Contains(err.Error(), "v128") {
		t.Errorf("Get of a v128 global: %v", err)
	}
	if err := g.Set(1); err == nil || !strings.Contains(err.Error(), "v128") {
		t.Errorf("Set of a v128 global: %v", err)
	}
	if _, err := i.GetV128(); err == nil || !strings.Contains(err.Error(), "isn't a v128") {
		t.Errorf("GetV128 of an i32 global: %v", err)
	}
	if err := i.SetV128(Vec128{}); err == nil || !strings.Contains(err.Error(), "isn't a v128") {
		t.Errorf("SetV128 of an i32 global: %v", err)
	}
	if err := c.SetV128(Vec128{}); err == nil {
		t.Error("SetV128 of an immutable global succeeded")
	}
	s.Close()
	if _, err := g.GetV128(); !errors.Is(err, ErrClosed) {
		t.Errorf("GetV128 after Close: %v", err)
	}
}

// longNameWasm is a module exporting a function, which does nothing, by
// name.
func longNameWasm(name string) []byte {
	uleb := func(b []byte, n int) []byte {
		for ; n >= 0x80; n >>= 7 {
			b = append(b, byte(n)|0x80)
		}
		return append(b, byte(n))
	}
	b := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x04, 0x01, 0x60, 0x00, 0x00, 0x03, 0x02, 0x01, 0x00}
	export := append(uleb([]byte{0x01}, len(name)), name...)
	export = append(export, 0x00, 0x00)
	b = append(uleb(append(b, 0x07), len(export)), export...)
	return append(b, 0x0a, 0x04, 0x01, 0x02, 0x00, 0x0b)
}

// Exports are found by name however long it is: longer than the page
// names are passed in.
func TestLongExportName(t *testing.T) {
	e, _ := engine()
	name := strings.Repeat("x", 100_000)
	m, err := e.CompileModule(longNameWasm(name))
	if err != nil {
		t.Fatal(err)
	}
	s := NewStore(e)
	defer s.Close()
	inst, err := s.Instantiate(context.Background(), m, nil)
	if err != nil {
		t.Fatal(err)
	}
	f, err := inst.Func(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Call(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if inst.Export(name) == nil {
		t.Error("Export didn't find it")
	}
}
