//go:build (arm64 || amd64) && (darwin || linux || windows) && !watigo_nocompiler

package watigo

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/partite-ai/watigo/internal/rt"
)

// Wasm GC and exceptions (internal/testdata/gc.wat).

type gcEnv struct {
	s                     *Store
	inst                  *Instance
	churn, list, cycles   *Func
	catch, throw, catchIn *Func
	nest                  func(depth int) error // run by the module's nest import
	depth                 int
}

func newGCEnv(t *testing.T) *gcEnv {
	t.Helper()
	e, err := engine()
	if err != nil {
		t.Fatal(err)
	}
	wasm, err := os.ReadFile("internal/testdata/gc.wasm")
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.CompileModule(wasm)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	v := &gcEnv{s: NewStore(e)}
	t.Cleanup(func() { v.s.Close() })
	nest := func(context.Context, *Caller, []uint64) error {
		v.depth++
		defer func() { v.depth-- }()
		return v.nest(v.depth)
	}
	if v.inst, err = v.s.Instantiate(context.Background(), m, []Extern{mustHostFunc(FuncType{Params: []ValType{I32}}, nest)}); err != nil {
		t.Fatal(err)
	}
	fn := func(name string) *Func {
		f, err := v.inst.Func(name)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	v.churn, v.list, v.cycles = fn("churn"), fn("list"), fn("cycles")
	v.catch, v.throw, v.catchIn = fn("catch"), fn("throw"), fn("catch_nest")
	return v
}

// A list held only by a wasm frame survives collections that run while Go
// host functions make nested calls, at several depths, which allocate
// enough garbage to need many collections; Go collects and moves stacks
// meanwhile.
func TestGCNestedCollections(t *testing.T) {
	v := newGCEnv(t)
	v.nest = func(depth int) error {
		if err := v.churn.Call(context.Background(), []uint64{20_000}); err != nil { // ~1.6 MB of garbage
			return err
		}
		runtime.GC()
		grow(100)
		if depth < 2 {
			r := [2]uint64{500, 100}
			if err := v.list.Call(context.Background(), r[:]); err != nil {
				return err
			}
			if r[0] != 500*501/2 {
				t.Errorf("nested list at depth %d: sum %d", depth, r[0])
			}
		}
		return nil
	}
	before := rt.MappedBytes()
	for range 5 {
		r := []uint64{5000, 250}
		if err := v.list.Call(context.Background(), r); err != nil {
			t.Fatal(err)
		}
		if r[0] != 5000*5001/2 {
			t.Fatalf("list: sum %d", r[0])
		}
	}
	// About 1 GB was allocated, nearly all garbage.
	grew := rt.MappedBytes() - before
	t.Logf("native memory grew %d KiB", grew>>10)
	if grew > 128<<20 {
		t.Fatalf("native memory grew %d MiB: garbage isn't collected", grew>>20)
	}
}

// DRC can't collect cycles: they live until the store is closed, which
// frees them.
func TestGCCyclesFreedByClose(t *testing.T) {
	v := newGCEnv(t)
	before := rt.MappedBytes() // with the module's code, which outlives the store
	for range 5 {
		if err := v.cycles.Call(context.Background(), []uint64{200_000}); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("cycles: native memory grew %d KiB", (rt.MappedBytes()-before)>>10)
	if err := v.s.Close(); err != nil {
		t.Fatal(err)
	}
	if after := rt.MappedBytes(); after > before {
		t.Fatalf("closing the store left %d KiB mapped", (after-before)>>10)
	}
}

func TestExceptions(t *testing.T) {
	v := newGCEnv(t)
	r := []uint64{41}
	if err := v.catch.Call(context.Background(), r); err != nil || r[0] != 42 {
		t.Fatalf("catch(41) = %d, %v", r[0], err)
	}
	// An exception that leaves wasm is an error.
	if err := v.throw.Call(context.Background(), []uint64{7}); err == nil || !strings.Contains(err.Error(), "thrown Wasm exception") {
		t.Fatalf("throw: %v", err)
	}
	// It doesn't cross Go: thrown in a call nested in a host function, it
	// is the host function's error, which traps the caller, try_table or not.
	v.nest = func(int) error { return v.throw.Call(context.Background(), []uint64{9}) }
	if err := v.catchIn.Call(context.Background(), []uint64{1}); err == nil || !strings.Contains(err.Error(), "thrown Wasm exception") {
		t.Fatalf("catch_nest: %v", err)
	}
}

// Func finds only exported functions.
func TestFuncNotFound(t *testing.T) {
	v := newGCEnv(t)
	if _, err := v.inst.Func("nope"); err == nil || !strings.Contains(err.Error(), "no exported function") {
		t.Errorf("Func(\"nope\") = %v", err)
	}
}
