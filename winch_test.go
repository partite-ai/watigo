//go:build (arm64 || amd64) && (darwin || linux || windows)

package watigo

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/partite-ai/watigo/internal/rt"
)

// Engines that compile with Winch (WithCompiler).

var winchEngine = sync.OnceValues(func() (*Engine, error) { return NewEngine(WithCompiler(Winch)) })

// winch returns the Winch engine, skipping the test where there is none.
func winch(t testing.TB) *Engine {
	t.Helper()
	if !HasCompiler {
		t.Skip("no compiler")
	}
	if err := rt.Load(); err != nil {
		t.Fatal(err)
	}
	if !rt.SignalTraps {
		t.Skip("Winch needs watigo's signal handlers")
	}
	e, err := winchEngine()
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// winchCompile compiles internal/testdata/name.wasm with the Winch engine.
func winchCompile(t testing.TB, name string) (*Module, error) {
	t.Helper()
	e := winch(t)
	wasm, err := os.ReadFile("internal/testdata/" + name + ".wasm")
	if err != nil {
		t.Fatal(err)
	}
	return e.CompileModule(wasm)
}

var winchBasic struct {
	once sync.Once
	m    *Module
	err  error
}

// newWinchEnv is newEnv for basic.wasm compiled by Winch.
func newWinchEnv(t testing.TB) *env {
	t.Helper()
	e := winch(t)
	winchBasic.once.Do(func() { winchBasic.m, winchBasic.err = winchCompile(t, "basic") })
	if winchBasic.err != nil {
		t.Fatal(winchBasic.err)
	}
	return newEnvOf(t, e, winchBasic.m, gcAndGrow)
}

func TestWinch(t *testing.T) {
	v := newWinchEnv(t)
	if r, err := v.call(t, "add", 40, 2); err != nil || uint32(r) != 42 {
		t.Fatalf("add = %d, %v", r, err)
	}
	// Through the host and back into wasm: add_one(0xbeef) is add(0xbeef, 1000).
	if r, err := v.call(t, "call_host", 0xbeef); err != nil || uint32(r) != 0xbeef+1000+1 {
		t.Fatalf("call_host(0xbeef) = %#x, %v", r, err)
	}
	if r, err := v.call(t, "call_host_n", 200); err != nil || uint32(r) != 200 {
		t.Fatalf("call_host_n(200) = %d, %v", r, err)
	}
	trapAll(t, v)
	goFaults(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := v.callCtx(t, ctx, "spin"); !interrupted(err, context.DeadlineExceeded) {
		t.Fatalf("spin: got %v, want an interrupt by the deadline", err)
	}
	if r, err := v.call(t, "add", 2, 3); err != nil || uint32(r) != 5 {
		t.Fatalf("add after the interrupt = %d, %v", r, err)
	}
}

// SIGPROF arrives while Winch's code runs: on linux/arm64 Go's handler reads
// the goroutine from x28, which Winch must leave alone.
func TestWinchTrapsWhileProfiling(t *testing.T) {
	winch(t)
	trapsWhileProfiling(t, newWinchEnv)
}

func TestWinchExceptions(t *testing.T) {
	m, err := winchCompile(t, "exceptions")
	if err != nil {
		t.Fatal(err)
	}
	inst, err := NewStore(winch(t)).Instantiate(context.Background(), m, nil)
	if err != nil {
		t.Fatal(err)
	}
	catch, err := inst.Func("catch")
	if err != nil {
		t.Fatal(err)
	}
	throw, err := inst.Func("throw")
	if err != nil {
		t.Fatal(err)
	}
	r := []uint64{41}
	if err := catch.Call(context.Background(), r); err != nil || r[0] != 42 {
		t.Fatalf("catch(41) = %d, %v", r[0], err)
	}
	if err := throw.Call(context.Background(), []uint64{7}); err == nil || !strings.Contains(err.Error(), "thrown Wasm exception") {
		t.Fatalf("throw: %v", err)
	}
}

// Winch doesn't compile Wasm GC.
func TestWinchRejectsGC(t *testing.T) {
	if _, err := winchCompile(t, "gc"); err == nil || !strings.Contains(err.Error(), "GC proposal") {
		t.Fatalf("compiling gc.wasm: %v, want an error naming the GC proposal", err)
	}
}

// Each compiler's engines load only their own artifacts.
func TestWinchArtifactsAreSeparate(t *testing.T) {
	w := winch(t)
	c, err := engine()
	if err != nil {
		t.Fatal(err)
	}
	if w.ArtifactVersion() == c.ArtifactVersion() {
		t.Fatalf("both engines have ArtifactVersion %q", w.ArtifactVersion())
	}
	art, err := w.Precompile(readFile(t, "internal/testdata/basic.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeserializeModule(art); err == nil {
		t.Error("a Cranelift engine loaded Winch's artifact")
	}
	if _, err := w.DeserializeModule(readFile(t, cwasm("basic"))); err == nil {
		t.Error("a Winch engine loaded Cranelift's artifact")
	}
}

func TestWinchNeedsCompiler(t *testing.T) {
	if HasCompiler {
		t.Skip("this build has the compiler")
	}
	if _, err := NewEngine(WithCompiler(Winch)); !errors.Is(err, ErrNoCompiler) {
		t.Fatalf("NewEngine(WithCompiler(Winch)) = %v, want ErrNoCompiler", err)
	}
}
