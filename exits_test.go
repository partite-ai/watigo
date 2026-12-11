//go:build (arm64 || amd64) && (darwin || linux || windows)

package watigo

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

// While native code runs, the goroutine is in syscall mode, and the runtime
// reads its stack from the frame entersyscall recorded. After the first exit
// of a call, that frame is exitNative's, which has returned but is intact
// (internal/rt/syscall_mode.go). These tests run exits that nest and move
// the goroutine stack while each of the runtime's readers of that frame
// looks at the goroutines.

// Exits nest, and move the goroutine stack (growing it and, under GC,
// shrinking it), while the GC scans the goroutines, often while they are in
// native code after an exit.
func TestExitsUnderGCPressure(t *testing.T) {
	stop := make(chan struct{})
	var gc sync.WaitGroup
	gc.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				runtime.GC()
			}
		}
	})
	defer gc.Wait()
	defer close(stop)
	runExits(t, 30, 100, 20_000) // ~10 µs at a time in native code
}

// A goroutine held in native code after an exit, while each of the
// runtime's readers of the recorded frame looks at it: the GC scans its
// stack, runtime.Stack and the goroutine profile unwind it from the recorded
// PC and SP, and the execution tracer from the recorded frame pointer. It is
// held at nesting depths 0 to 2 (an exit's host function calling into wasm
// again), on a stack that each host call grew, and so moved. Each stack must
// unwind through every call into native code to the goroutine's function.
func TestRuntimeReadersInNative(t *testing.T) {
	for depth := range 3 {
		t.Run(fmt.Sprintf("depth=%d", depth), func(t *testing.T) {
			holdInNative(t, depth)

			// The GC scans the held goroutine's stack from the recorded
			// frame: a bad one crashes it.
			runtime.GC()
			runtime.GC()

			buf := make([]byte, 1<<20)
			g := stackOf(string(buf[:runtime.Stack(buf, true)]), "\n\n", heldFunc)
			if !strings.Contains(g, "[syscall") {
				t.Errorf("runtime.Stack: the held goroutine isn't in a syscall:\n%s", g)
			}
			checkHeld(t, "runtime.Stack", g, depth)

			var b bytes.Buffer
			pprof.Lookup("goroutine").WriteTo(&b, 1)
			checkHeld(t, "goroutine profile", stackOf(b.String(), "\n\n", heldFunc), depth)

			// The goroutine is in native code from the trace's start to its
			// stop, so the tracer records its stack when it stops.
			tb := new(bytes.Buffer)
			if err := trace.Start(tb); err != nil {
				t.Logf("not tracing: %v", err) // e.g. go test -trace
				return
			}
			trace.Stop()
			out, ok := parseTrace(t, tb.Bytes())
			if !ok {
				return
			}
			held := ""
			for _, s := range traceStacks(out) {
				if strings.Contains(s, heldFunc) && strings.Contains(s, "Undetermined->Syscall") {
					held = s
				}
			}
			checkHeld(t, "trace", held, depth)
		})
	}
}

// The readers again, sampling, while goroutines run exits that nest and move
// their stacks: they find what a goroutine held still can't, such as a
// reader racing an exit. Every stack they record of a goroutine in native
// code must unwind to the goroutine's function. How many they catch in
// native code after an exit varies with the machine's timing, so it is only
// logged: TestRuntimeReadersInNative makes sure each sees one.
func TestRuntimeReadersDuringExits(t *testing.T) {
	stop := make(chan struct{})
	var readers sync.WaitGroup
	var once sync.Once
	halt := func() {
		once.Do(func() { close(stop) })
		readers.Wait()
	}
	defer halt()
	running := func() bool {
		select {
		case <-stop:
			return false
		default:
			return true
		}
	}

	// Execution traces, stopped as soon as they start: a goroutine's stack is
	// recorded from the frame pointer only if it is in native code for the
	// whole trace.
	var traces [][]byte
	readers.Go(func() {
		for running() {
			b := new(bytes.Buffer)
			if err := trace.Start(b); err != nil {
				t.Logf("not tracing: %v", err) // e.g. go test -trace
				return
			}
			trace.Stop()
			traces = append(traces, b.Bytes())
			time.Sleep(20 * time.Millisecond)
		}
	})

	var stacks, profiles []string
	readers.Go(func() {
		buf := make([]byte, 1<<20)
		for running() {
			stacks = append(stacks, string(buf[:runtime.Stack(buf, true)]))
			var b bytes.Buffer
			pprof.Lookup("goroutine").WriteTo(&b, 1)
			profiles = append(profiles, b.String())
			time.Sleep(time.Millisecond)
		}
	})

	time.Sleep(10 * time.Millisecond) // let a trace start first
	// ~2 ms at a time in native code: longer than these readers keep the
	// world stopped, so they often find goroutines still in it.
	runExits(t, 10, 20, 5_000_000)
	halt()

	// runtime.Stack: "goroutine N [syscall]:" blocks, then frames.
	resumed := 0
	for _, s := range stacks {
		for _, g := range strings.Split(s, "\n\n") {
			if !strings.Contains(g, "rt.enterNativeSyscall") {
				continue
			}
			checkUnwound(t, "runtime.Stack", g, "watigo.runExits")
			if strings.Contains(g, "[syscall") && strings.Contains(g, "rt.exitNative") {
				resumed++
			}
		}
	}

	// Goroutine profiles: stacks separated by blank lines.
	profiled := 0
	for _, p := range profiles {
		for _, rec := range strings.Split(p, "\n\n") {
			if !strings.Contains(rec, "rt.enterNativeSyscall") {
				continue
			}
			checkUnwound(t, "goroutine profile", rec, "watigo.runExits")
			if strings.Contains(rec, "rt.exitNative") && !strings.Contains(rec, "rt.(*Thread).serveExit") {
				profiled++ // in native code after an exit, not serving one
			}
		}
	}

	inNative, parsed := 0, true
	for _, b := range traces {
		out, ok := parseTrace(t, b)
		if !ok {
			parsed = false
			break
		}
		for _, s := range traceStacks(out) {
			if !strings.Contains(s, "rt.enterNativeSyscall") {
				continue
			}
			checkUnwound(t, "trace", s, "watigo.runExits")
			if strings.Contains(s, "Undetermined->Syscall") {
				inNative++
			}
		}
	}
	traced := fmt.Sprintf("%d goroutines through the whole of %d traces", inNative, len(traces))
	if !parsed {
		traced = fmt.Sprintf("%d traces not checked", len(traces))
	}
	t.Logf("in native code after an exit: %d goroutines in %d stack snapshots, %d stacks in %d goroutine profiles, %s",
		resumed, len(stacks), profiled, len(profiles), traced)
}

// heldFunc is the function of the goroutine holdInNative holds, which its
// stacks must unwind to.
const heldFunc = "watigo.spinInNative"

// spinAddr is where exit_then_spin's two words are, past basic.wat's data:
// the first is set once it spins, and it spins until the second is.
const spinAddr = 1024

// holdInNative calls exit_then_spin on a goroutine of its own, through depth
// nested calls into wasm from host functions, and returns once that
// goroutine is back in native code after its innermost exit. The goroutine
// spins there until the test ends.
func holdInNative(t *testing.T, depth int) {
	t.Helper()
	var spin *Func
	v := newEnvWith(t, func(ctx context.Context, c *Caller, stack []uint64) error {
		_ = grow(2000) // grow, and so move, the goroutine stack
		if d := uint32(stack[0]); d > 0 {
			r := [2]uint64{uint64(d - 1), spinAddr}
			if err := spin.Call(context.Background(), r[:]); err != nil {
				return err
			}
		}
		stack[0] = 0
		return nil
	})
	var err error
	if spin, err = v.inst.Func("exit_then_spin"); err != nil {
		t.Fatal(err)
	}
	// The words are the guest's memory, written by native code: Go reads
	// and writes them atomically.
	words := v.mem.Data()[spinAddr : spinAddr+8]
	spinning := (*uint32)(unsafe.Pointer(&words[0]))
	release := (*uint32)(unsafe.Pointer(&words[4]))

	done := make(chan error, 1)
	go spinInNative(spin, depth, done)
	t.Cleanup(func() {
		atomic.StoreUint32(release, 1)
		if err := <-done; err != nil {
			t.Errorf("exit_then_spin: %v", err)
		}
	})
	deadline := time.Now().Add(time.Minute)
	for atomic.LoadUint32(spinning) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("exit_then_spin didn't get back into native code")
		}
		time.Sleep(100 * time.Microsecond)
	}
}

// spinInNative is the goroutine holdInNative holds.
func spinInNative(spin *Func, depth int, done chan<- error) {
	r := [2]uint64{uint64(depth), spinAddr}
	done <- spin.Call(context.Background(), r[:])
}

// checkHeld checks stack, of the goroutine holdInNative holds at depth: in
// native code after an exit (the recorded frame is exitNative's), it
// unwinds through the depth+1 calls into native code to spinInNative.
func checkHeld(t *testing.T, what, stack string, depth int) {
	t.Helper()
	if stack == "" {
		t.Errorf("%s: no stack of the held goroutine", what)
		return
	}
	checkUnwound(t, what, stack, heldFunc)
	if n := strings.Count(stack, "rt.enterNativeSyscall"); n != depth+1 {
		t.Errorf("%s: %d calls into native code, want %d:\n%s", what, n, depth+1, stack)
	}
	if !strings.Contains(stack, "rt.exitNative") {
		t.Errorf("%s: not in native code after an exit:\n%s", what, stack)
	}
}

// stackOf returns the stack, of those in s separated by sep, that contains
// fn.
func stackOf(s, sep, fn string) string {
	for _, st := range strings.Split(s, sep) {
		if strings.Contains(st, fn) {
			return st
		}
	}
	return ""
}

// parseTrace returns `go tool trace -d=parsed` of trace b, or false if there
// is no go command to run it.
func parseTrace(t *testing.T, b []byte) ([]byte, bool) {
	t.Helper()
	goCmd, err := exec.LookPath("go")
	if err != nil {
		t.Logf("not checking traces: %v", err)
		return nil, false
	}
	name := filepath.Join(t.TempDir(), "trace")
	if err := os.WriteFile(name, b, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(goCmd, "tool", "trace", "-d=parsed", name).CombinedOutput()
	if err != nil {
		t.Fatalf("go tool trace -d=parsed: %v\n%s", err, lastLines(out, 20))
	}
	return out, true
}

// traceStacks returns the events with stacks in `go tool trace -d=parsed`
// output, each its event line followed by its stack's lines.
func traceStacks(out []byte) []string {
	var stacks []string
	var event string
	var stack []string
	flush := func() {
		if len(stack) > 0 {
			stacks = append(stacks, event+"\n"+strings.Join(stack, "\n"))
		}
		stack = stack[:0]
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "\t"):
			stack = append(stack, line)
		case strings.HasSuffix(line, "Stack="):
			flush()
		case line != "":
			flush()
			event = line
		}
	}
	flush()
	return stacks
}

// checkUnwound fails unless stack, of a goroutine in a call into native
// code, unwinds through to the goroutine's function, fn.
func checkUnwound(t *testing.T, what, stack, fn string) {
	t.Helper()
	if !strings.Contains(stack, fn) || strings.Contains(stack, "???") {
		t.Errorf("%s: stack does not unwind to the goroutine's function:\n%s", what, stack)
	}
}

func lastLines(b []byte, n int) []byte {
	lines := bytes.Split(b, []byte("\n"))
	return bytes.Join(lines[max(0, len(lines)-n):], []byte("\n"))
}

// runExits runs call_host_n_busy(n, busy) rounds times on each of 4
// goroutines, each with its own store: n calls into Go, each followed by busy
// iterations of compute in wasm (about 0.5 ns each), so the goroutines spend
// most of their time in native code after an exit. Every host call grows the
// goroutine stack by a varying amount, and some call back into wasm
// (call_host_n(20)), nesting up to 3 deep.
func runExits(t *testing.T, rounds, n int, busy int64) {
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			var callN, busyN *Func
			depth := 0
			// call_host_n(n) calls this with 0, 1, ..., n-1.
			v := newEnvWith(t, func(ctx context.Context, c *Caller, stack []uint64) error {
				x := uint32(stack[0])
				_ = grow(int(x%5) * 300)
				if x%10 == 3 && depth < 3 {
					depth++
					r := [1]uint64{20}
					err := callN.Call(context.Background(), r[:])
					depth--
					if err != nil {
						return err
					}
					if uint32(r[0]) != 20 {
						return fmt.Errorf("nested call_host_n(20) = %d", r[0])
					}
				}
				stack[0] = uint64(x + 1)
				return nil
			})
			var err error
			if callN, err = v.inst.Func("call_host_n"); err != nil {
				t.Error(err)
				return
			}
			if busyN, err = v.inst.Func("call_host_n_busy"); err != nil {
				t.Error(err)
				return
			}
			for range rounds {
				r := [2]uint64{uint64(n), uint64(busy)}
				if err := busyN.Call(context.Background(), r[:]); err != nil || uint32(r[0]) != uint32(n) {
					t.Errorf("call_host_n_busy(%d, %d) = %d, %v", n, busy, r[0], err)
					return
				}
			}
		})
	}
	wg.Wait()
}
