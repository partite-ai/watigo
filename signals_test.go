//go:build (arm64 || amd64) && (darwin || linux || windows)

package watigo

import (
	"context"
	"errors"
	"io"
	"os"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/partite-ai/watigo/internal/rt"
)

// Signals-based traps (internal/rt/signals_*.go): wasm traps by faulting,
// and the blob's signal handler (on Windows, its vectored exception
// handler) passes every fault that isn't wasm's to Go.

func TestSignalTrapsEnabled(t *testing.T) {
	if err := rt.Load(); err != nil {
		t.Fatal(err)
	}
	want := os.Getenv("WATIGO_SIGNAL_TRAPS") != "0"
	if rt.SignalTraps != want {
		t.Fatalf("SignalTraps = %v, want %v", rt.SignalTraps, want)
	}
}

// wantTrap reports an error unless err is a trap with code. (The helpers
// here report with Errorf: they run on goroutines of their own too.)
func wantTrap(t testing.TB, what string, err error, code TrapCode) *Trap {
	t.Helper()
	var trap *Trap
	if !errors.As(err, &trap) || trap.Code != code {
		t.Errorf("%s: got %v, want trap %v", what, err, code)
		return nil
	}
	return trap
}

var nilPtr *int

// goFaults runs Go code that faults (a nil dereference, and an integer
// division by zero, which faults on amd64) and checks that each becomes a
// panic.
func goFaults(t testing.TB) {
	t.Helper()
	panics := func(f func()) (r any) {
		defer func() { r = recover() }()
		f()
		return nil
	}
	if r := panics(func() { *nilPtr = 1 }); r == nil || !strings.Contains(r.(error).Error(), "nil pointer") {
		t.Errorf("nil dereference: recovered %v", r)
	}
	zero := len(os.Args) - len(os.Args)
	if r := panics(func() { _ = 1 / zero }); r == nil || !strings.Contains(r.(error).Error(), "divide by zero") {
		t.Errorf("division by zero: recovered %v", r)
	}
}

// trapAll raises each kind of trap in v, checking each.
func trapAll(t testing.TB, v *env) {
	t.Helper()
	_, err := v.call(t, "load8", 10<<20)
	wantTrap(t, "load8", err, TrapMemoryOutOfBounds)
	_, err = v.call(t, "load8", 0xffffffff)
	wantTrap(t, "load8 at 4GiB-1", err, TrapMemoryOutOfBounds)
	_, err = v.call(t, "trap_unreachable")
	wantTrap(t, "unreachable", err, TrapUnreachable)
	_, err = v.call(t, "div", 1, 0)
	wantTrap(t, "div", err, TrapIntegerDivisionByZero)
	_, err = v.call(t, "recurse", 0)
	wantTrap(t, "recurse", err, TrapStackOverflow)
	if r, err := v.call(t, "add", 2, 3); err != nil || uint32(r) != 5 {
		t.Errorf("after traps: add = %d, %v", r, err)
	}
}

// A thread that has handled wasm traps must still turn Go's faults into
// panics: the handler must return through the kernel, which restores the
// thread's signal mask, rather than jump out of the signal.
func TestGoFaultsAfterTrapsOnSameThread(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	v := newEnv(t)
	for range 100 {
		trapAll(t, v)
		goFaults(t)
	}
}

// A fault in a host function is Go's, though wasm is on the stack below it:
// it becomes the host function's panic, and so a TrapHostPanic.
func TestFaultInHostFunction(t *testing.T) {
	divide := false
	v := newEnvWith(t, func(ctx context.Context, c *Caller, stack []uint64) error {
		if divide {
			zero := len(os.Args) - len(os.Args)
			stack[0] = uint64(1 / zero)
		} else {
			*nilPtr = 1
		}
		return nil
	})
	for i := range 100 {
		divide = i%2 == 1
		_, err := v.call(t, "call_host_n", 1)
		trap := wantTrap(t, "fault in a host function", err, TrapHostPanic)
		if trap == nil {
			return
		}
		want := map[bool]string{false: "nil pointer", true: "divide by zero"}[divide]
		if e, ok := trap.Panic.(runtime.Error); !ok || !strings.Contains(e.Error(), want) {
			t.Fatalf("panic value %v, want a runtime error %q", trap.Panic, want)
		}
		trapAll(t, v)
	}
}

func TestConcurrentTrapsAndGoFaults(t *testing.T) {
	var wg sync.WaitGroup
	for range 4 * runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			v := newEnv(t)
			for range 50 {
				trapAll(t, v)
				goFaults(t)
			}
		})
	}
	wg.Wait()
}

// SIGPROF arrives while threads run wasm and handle traps.
func TestTrapsWhileProfiling(t *testing.T) {
	trapsWhileProfiling(t, newEnv)
}

// trapsWhileProfiling runs TestTrapsWhileProfiling in the envs newEnv makes.
func trapsWhileProfiling(t *testing.T, newEnv func(testing.TB) *env) {
	if err := pprof.StartCPUProfile(io.Discard); err != nil {
		t.Skip(err)
	}
	defer pprof.StopCPUProfile()
	var wg sync.WaitGroup
	deadline := time.Now().Add(300 * time.Millisecond)
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			v := newEnv(t)
			for time.Now().Before(deadline) {
				trapAll(t, v)
				goFaults(t)
				if _, err := v.call(t, "sum_to", 100000); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
}
