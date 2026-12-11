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

// The same, while the execution tracer (which unwinds by frame pointers,
// from the recorded frame pointer), runtime.Stack and the goroutine profile
// (which unwind from the recorded PC and SP) record the goroutines' stacks.
// Each stack of a goroutine in native code must unwind through to the
// goroutine's own function.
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

	// Execution traces: each start records every goroutine's state and
	// stack, so a goroutine that is in native code then is unwound from the
	// recorded frame pointer. They're kept in memory until the readers
	// stop, so that no file I/O slows them.
	var traceBufs []*bytes.Buffer
	var nTraces, nStacks atomic.Int32
	var notTracing atomic.Bool
	readers.Go(func() {
		for running() {
			b := new(bytes.Buffer)
			if err := trace.Start(b); err != nil {
				t.Logf("not tracing: %v", err) // e.g. go test -trace
				notTracing.Store(true)
				return
			}
			time.Sleep(time.Millisecond)
			trace.Stop()
			traceBufs = append(traceBufs, b)
			nTraces.Add(1)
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
			nStacks.Add(1)
			time.Sleep(time.Millisecond)
		}
	})

	time.Sleep(10 * time.Millisecond) // let a trace start first
	// ~2 ms at a time in native code: longer than these readers keep the
	// world stopped, so they find goroutines still in it. Each reader only
	// samples, so the exits run until there are enough samples, however
	// slow the machine (a round is ~0.6 s on a laptop, and many times that
	// on a small CI runner), for at most a minute.
	deadline := time.Now().Add(time.Minute)
	for {
		runExits(t, 10, 20, 5_000_000)
		enough := nStacks.Load() >= 50 && (notTracing.Load() || nTraces.Load() >= 10)
		if enough || t.Failed() || time.Now().After(deadline) {
			break
		}
	}
	halt()
	dir := t.TempDir()
	var traces []string
	for i, b := range traceBufs {
		name := filepath.Join(dir, fmt.Sprintf("%d.trace", i))
		if err := os.WriteFile(name, b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		traces = append(traces, name)
	}

	// runtime.Stack: "goroutine N [syscall]:" blocks, then frames.
	resumed := 0
	for _, s := range stacks {
		for _, g := range strings.Split(s, "\n\n") {
			if !strings.Contains(g, "rt.enterNativeSyscall") {
				continue
			}
			checkUnwound(t, "runtime.Stack", g)
			if strings.Contains(g, "[syscall") && strings.Contains(g, "rt.exitNative") {
				resumed++
			}
		}
	}
	if resumed == 0 {
		t.Errorf("runtime.Stack: no goroutine caught in native code after an exit, in %d snapshots", len(stacks))
	}

	// Goroutine profiles: stacks separated by blank lines.
	profiled := 0
	for _, p := range profiles {
		for _, rec := range strings.Split(p, "\n\n") {
			if !strings.Contains(rec, "rt.enterNativeSyscall") {
				continue
			}
			checkUnwound(t, "goroutine profile", rec)
			if strings.Contains(rec, "rt.exitNative") && !strings.Contains(rec, "rt.(*Thread).serveExit") {
				profiled++ // in native code after an exit, not serving one
			}
		}
	}
	if profiled == 0 {
		t.Errorf("goroutine profile: no goroutine caught in native code after an exit, in %d profiles", len(profiles))
	}

	if len(traces) == 0 {
		return
	}
	goCmd, err := exec.LookPath("go")
	if err != nil {
		t.Logf("not checking traces: %v", err)
		return
	}
	inNative := 0
	for _, name := range traces {
		out, err := exec.Command(goCmd, "tool", "trace", "-d=parsed", name).CombinedOutput()
		if err != nil {
			t.Fatalf("go tool trace -d=parsed %s: %v\n%s", name, err, lastLines(out, 20))
		}
		inNative += checkTraceStacks(t, out)
	}
	if inNative == 0 {
		t.Errorf("traces: no goroutine was in native code when a trace started, in %d traces", len(traces))
	}
	t.Logf("in native code after an exit: %d goroutines in %d stack snapshots, %d stacks in %d goroutine profiles, %d goroutines at the start of %d traces",
		resumed, len(stacks), profiled, len(profiles), inNative, len(traces))
}

// checkTraceStacks checks the stacks in `go tool trace -d=parsed` output and
// returns how many were recorded for a goroutine already in native code when
// the trace started (Undetermined->Syscall): those come from the recorded
// frame pointer.
func checkTraceStacks(t *testing.T, out []byte) (inNative int) {
	t.Helper()
	var event string
	var stack []string
	flush := func() {
		if s := strings.Join(stack, "\n"); strings.Contains(s, "rt.enterNativeSyscall") {
			checkUnwound(t, "trace", event+"\n"+s)
			if strings.Contains(event, "Undetermined->Syscall") {
				inNative++
			}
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
	return inNative
}

// checkUnwound fails unless stack, of a goroutine in a call into native
// code, unwinds through to the goroutine's function.
func checkUnwound(t *testing.T, what, stack string) {
	t.Helper()
	if !strings.Contains(stack, "watigo.runExits") || strings.Contains(stack, "???") {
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
