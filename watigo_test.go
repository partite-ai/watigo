//go:build (arm64 || amd64) && (darwin || linux || windows)

package watigo

import (
	"context"
	"errors"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/partite-ai/watigo/internal/rt"
)

var engine = sync.OnceValues(func() (*Engine, error) { return NewEngine() })

// cwasm is the path of a precompiled test program for this architecture
// (internal/testdata/generate.sh).
func cwasm(name string) string { return "internal/testdata/" + name + rt.ArtifactSuffix + ".cwasm" }

//go:noinline
func grow(n int) int {
	var buf [256]byte
	buf[n%256] = byte(n)
	if n == 0 {
		return int(buf[0])
	}
	return grow(n-1) + int(buf[n%256])
}

type env struct {
	s    *Store
	inst *Instance
	mem  *Memory
	add  *Func // for nested calls from host functions
}

func newEnv(t testing.TB) *env {
	t.Helper()
	return newEnvWith(t, gcAndGrow)
}

// gcAndGrow is host.gc_and_grow: x+1, collecting garbage and growing the
// stack on the way.
func gcAndGrow(ctx context.Context, c *Caller, stack []uint64) error {
	x := uint32(stack[0])
	if x%50 == 0 {
		runtime.GC()
	}
	if x%7 == 0 {
		_ = grow(2000)
	}
	stack[0] = uint64(x + 1)
	return nil
}

type hostFn = func(ctx context.Context, c *Caller, stack []uint64) error

// mustHostFunc is NewHostFunc, panicking on an error.
func mustHostFunc(ft FuncType, fn any) *HostFunc {
	h, err := NewHostFunc(ft, fn)
	if err != nil {
		panic(err)
	}
	return h
}

// i32Func is fn as a host function of type (i32) -> i32.
func i32Func(fn hostFn) *HostFunc {
	return mustHostFunc(FuncType{[]ValType{I32}, []ValType{I32}}, fn)
}

// newEnvWith is newEnv with another host.gc_and_grow.
func newEnvWith(t testing.TB, gcAndGrow hostFn, opts ...StoreOption) *env {
	t.Helper()
	e, err := engine()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(cwasm("basic"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.DeserializeModule(b)
	if err != nil {
		t.Fatal(err)
	}
	return newEnvOf(t, e, m, gcAndGrow, opts...)
}

// newEnvOf instantiates m, a build of internal/testdata/basic.wasm made by
// e, as newEnvWith does.
func newEnvOf(t testing.TB, e *Engine, m *Module, gcAndGrow hostFn, opts ...StoreOption) *env {
	t.Helper()
	var err error
	v := &env{s: NewStore(e, opts...)}
	v.inst, err = v.s.Instantiate(context.Background(), m, []Extern{
		// host.add_one: x+1, or an error for 0xdead. 0xbeef calls back into
		// wasm: add(x, 1000).
		i32Func(func(ctx context.Context, c *Caller, stack []uint64) error {
			switch uint32(stack[0]) {
			case 0xdead:
				return errors.New("host refused")
			case 0xbeef:
				r := [2]uint64{0xbeef, 1000}
				if err := v.add.Call(ctx, r[:]); err != nil {
					return err
				}
				// And read memory from inside the call.
				if string(v.mem.Data()[16:21]) != "hello" {
					return errors.New("bad memory from a host function")
				}
				stack[0] = r[0]
				return nil
			}
			stack[0] = uint64(uint32(stack[0]) + 1)
			return nil
		}),
		i32Func(gcAndGrow),
	})
	if err != nil {
		t.Fatal(err)
	}
	if v.mem, err = v.inst.Memory("memory"); err != nil {
		t.Fatal(err)
	}
	if v.add, err = v.inst.Func("add"); err != nil {
		t.Fatal(err)
	}
	return v
}

// call calls name(args...), which has at most one result, and returns it.
func (v *env) call(t testing.TB, name string, args ...uint64) (uint64, error) {
	t.Helper()
	return v.callCtx(t, context.Background(), name, args...)
}

func (v *env) callCtx(t testing.TB, ctx context.Context, name string, args ...uint64) (uint64, error) {
	t.Helper()
	f, err := v.inst.Func(name)
	if err != nil {
		t.Fatal(err)
	}
	stack := make([]uint64, max(len(args), 1))
	copy(stack, args)
	err = f.Call(ctx, stack)
	return stack[0], err
}

func TestLoad(t *testing.T) {
	if _, err := engine(); err != nil {
		t.Fatal(err)
	}
	t.Logf("blob: %+v", rt.BlobStats)
}

func TestAdd(t *testing.T) {
	v := newEnv(t)
	if r, err := v.call(t, "add", 40, 2); err != nil || uint32(r) != 42 {
		t.Fatalf("add = %d, %v", r, err)
	}
}

func TestHostCall(t *testing.T) {
	v := newEnv(t)
	if r, err := v.call(t, "call_host", 10); err != nil || uint32(r) != 12 {
		t.Fatalf("call_host = %d, %v", r, err)
	}
}

func TestHostError(t *testing.T) {
	v := newEnv(t)
	_, err := v.call(t, "call_host", 0xdead)
	if err == nil || err.Error() != "host refused" {
		t.Fatalf("want host error, got %v", err)
	}
	if r, err := v.call(t, "add", 1, 2); err != nil || uint32(r) != 3 {
		t.Fatalf("after host error: %d, %v", r, err)
	}
}

func TestNestedCallThroughCaller(t *testing.T) {
	v := newEnv(t)
	// call_host(x) = add_one(x) + 1; add_one(0xbeef) = add(0xbeef, 1000).
	r, err := v.call(t, "call_host", 0xbeef)
	if err != nil || uint32(r) != 0xbeef+1000+1 {
		t.Fatalf("nested = %#x, %v", r, err)
	}
}

func TestHostCallbacksWithGCAndStackGrowth(t *testing.T) {
	v := newEnv(t)
	if r, err := v.call(t, "call_host_n", 1000); err != nil || uint32(r) != 1000 {
		t.Fatalf("call_host_n = %d, %v", r, err)
	}
}

func TestDataSegmentAndMemoryGrow(t *testing.T) {
	v := newEnv(t)
	if got := string(v.mem.Data()[16:31]); got != "hello from wasm" {
		t.Fatalf("data segment = %q", got)
	}
	base := &v.mem.Data()[0]
	if old, err := v.call(t, "grow", 3); err != nil || old != 1 {
		t.Fatalf("grow = %d, %v", old, err)
	}
	if n := len(v.mem.Data()); n != 4*65536 {
		t.Fatalf("size after grow = %d", n)
	}
	if &v.mem.Data()[0] != base {
		t.Fatal("memory moved when it grew")
	}
	if r, err := v.call(t, "load8", 17); err != nil || byte(r) != 'e' {
		t.Fatalf("load8 after grow = %d, %v", r, err)
	}
	if _, err := v.call(t, "store32", 3*65536+100, 0x01020304); err != nil {
		t.Fatal(err)
	}
	if v.mem.Data()[3*65536+100] != 4 {
		t.Fatal("store into grown memory not visible from Go")
	}
	if r, err := v.call(t, "grow", 1000); err != nil || int32(r) != -1 {
		t.Fatalf("grow past max = %d, %v", int32(r), err)
	}
	v.s.Close()
	if d := v.mem.Data(); d != nil {
		t.Fatalf("a closed store's memory has %d bytes", len(d))
	}
}

// Closing a store gives its memory back, however large it grew.
func TestCloseFreesMemory(t *testing.T) {
	v := newEnv(t)
	before := rt.MappedBytes()                       // with the engine, and the allocator's first segment
	if _, err := v.call(t, "grow", 99); err != nil { // to 100 pages
		t.Fatal(err)
	}
	grown := rt.MappedBytes() - before
	if grown < 99*65536 {
		t.Fatalf("growing by 99 pages mapped %d KiB", grown>>10)
	}
	if err := v.s.Close(); err != nil {
		t.Fatal(err)
	}
	if left := rt.MappedBytes() - before; left > 0 {
		t.Fatalf("closing the store left %d of %d KiB mapped", left>>10, grown>>10)
	}
}

func TestTraps(t *testing.T) {
	v := newEnv(t)
	cases := []struct {
		name string
		args []uint64
		code TrapCode
	}{
		{"trap_unreachable", nil, TrapUnreachable},
		{"div", []uint64{1, 0}, TrapIntegerDivisionByZero},
		{"div", []uint64{0x80000000, 0xffffffff}, TrapIntegerOverflow},
		{"load8", []uint64{10 << 20}, TrapMemoryOutOfBounds},
		{"recurse", []uint64{0}, TrapStackOverflow},
	}
	for _, c := range cases {
		_, err := v.call(t, c.name, c.args...)
		var trap *Trap
		if !errors.As(err, &trap) || trap.Code != c.code {
			t.Errorf("%s%v: got %v, want trap %v", c.name, c.args, err, c.code)
		}
		if r, err := v.call(t, "add", 2, 3); err != nil || uint32(r) != 5 {
			t.Fatalf("after %s: add = %d, %v", c.name, r, err)
		}
	}
}

// interrupted reports whether err is an interrupt trap caused by want.
func interrupted(err, want error) bool {
	var trap *Trap
	return errors.As(err, &trap) && trap.Code == TrapInterrupt && errors.Is(err, want)
}

// Spinning wasm must not hold up GC, and must end with its context.
func TestDeadlineInterruptsAndGCLatency(t *testing.T) {
	v := newEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := v.callCtx(t, ctx, "spin")
		done <- err
	}()
	time.Sleep(5 * time.Millisecond)
	var worst time.Duration
	for i := 0; i < 10; i++ {
		start := time.Now()
		runtime.GC()
		worst = max(worst, time.Since(start))
	}
	t.Logf("worst runtime.GC() while wasm spins: %v", worst)
	select {
	case err := <-done:
		if !interrupted(err, context.DeadlineExceeded) {
			t.Fatalf("spin: got %v, want an interrupt by the deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("spin was not interrupted")
	}
	// The store carries on.
	if r, err := v.call(t, "add", 2, 3); err != nil || r != 5 {
		t.Fatalf("add after the interrupt = %d, %v", r, err)
	}
}

// A call whose context is done already doesn't run.
func TestCancelledBeforeCall(t *testing.T) {
	v := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := v.callCtx(t, ctx, "spin"); err != context.Canceled {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}

// What an engine made keeps working after the engine closes: its module,
// stores and instances, their calls and memory, and cancellation, which
// advances the epoch through the store's own handle to the engine.
func TestUseAfterEngineClose(t *testing.T) {
	e, err := NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.DeserializeModule(readFile(t, cwasm("basic")))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	v := newEnvOf(t, e, m, gcAndGrow)
	defer v.s.Close()
	e.Close()
	if r, err := v.call(t, "add", 2, 3); err != nil || r != 5 {
		t.Fatalf("add = %d, %v", r, err)
	}
	if r, err := v.call(t, "call_host", 0xbeef); err != nil || uint32(r) != 0xbeef+1000+1 {
		t.Fatalf("a host function calling back into wasm = %#x, %v", r, err)
	}
	if string(v.mem.Data()[16:21]) != "hello" {
		t.Fatal("memory")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if _, err := v.callCtx(t, ctx, "spin"); !interrupted(err, context.DeadlineExceeded) {
		t.Fatalf("spin = %v, want an interrupt", err)
	}
}

// Cancelling one store's call advances the engine's epoch, which every
// store sees; only the cancelled one may trap.
func TestCancelIsPerStore(t *testing.T) {
	busy, spinner := newEnv(t), newEnv(t)
	const n = 300_000_000 // a few hundred ms of sum_to
	done := make(chan error, 1)
	go func() {
		r, err := busy.call(t, "sum_to", n)
		if err == nil && r != n*(n+1)/2 {
			err = errors.New("wrong sum")
		}
		done <- err
	}()
	cancels := 0
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("the uncancelled store: %v", err)
			}
			if cancels < 3 {
				t.Fatalf("only %d cancellations ran while the other store was busy", cancels)
			}
			t.Logf("%d cancellations while the other store ran", cancels)
			return
		default:
		}
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(2*time.Millisecond, cancel)
		_, err := spinner.callCtx(t, ctx, "spin")
		var trap *Trap
		switch {
		case interrupted(err, context.Canceled):
			cancels++
		case errors.Is(err, context.Canceled) && !errors.As(err, &trap):
			// On a slow machine the timer can fire before the call
			// starts, which then doesn't run: no cancellation to count.
		default:
			t.Fatalf("spin: got %v, want an interrupt by cancellation", err)
		}
	}
}

// A host function gets its call's context, and passes it on: cancelling
// the outer call interrupts the wasm the host function called.
func TestContextReachesNestedCall(t *testing.T) {
	type key struct{}
	var v *env
	var spin *Func
	v = newEnvWith(t, func(ctx context.Context, c *Caller, stack []uint64) error {
		if ctx.Value(key{}) != "outer" {
			return errors.New("host function got the wrong context")
		}
		return spin.Call(ctx, nil)
	})
	var err error
	if spin, err = v.inst.Func("spin"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), key{}, "outer"), 20*time.Millisecond)
	defer cancel()
	if _, err := v.callCtx(t, ctx, "call_host_n", 1); !interrupted(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want an interrupt by the outer deadline", err)
	}
	// A nested call with a context of its own ends without ending the
	// outer one.
	v2 := newEnvWith(t, func(ctx context.Context, c *Caller, stack []uint64) error {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Millisecond)
		defer cancel()
		if err := spin.Call(ctx, nil); !interrupted(err, context.DeadlineExceeded) {
			return errors.New("nested spin was not interrupted")
		}
		stack[0]++
		return nil
	})
	if spin, err = v2.inst.Func("spin"); err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if r, err := v2.callCtx(t, ctx2, "call_host_n", 3); err != nil || r != 3 {
		t.Fatalf("call_host_n(3) with interrupted nested calls = %d, %v", r, err)
	}
}

type countingObserver struct{ enter, exit int }

func (o *countingObserver) EnterHost(ctx context.Context) { o.enter++ }
func (o *countingObserver) ExitHost(ctx context.Context)  { o.exit++ }

func TestHostCallObserver(t *testing.T) {
	var o countingObserver
	v := newEnvWith(t, gcAndGrow, WithHostCallObserver(&o))
	if _, err := v.call(t, "call_host_n", 10); err != nil {
		t.Fatal(err)
	}
	if o.enter != 10 || o.exit != 10 {
		t.Fatalf("observed %d enters, %d exits; want 10 of each", o.enter, o.exit)
	}
	if _, err := newEnv(t).call(t, "call_host_n", 10); err != nil || o.enter != 10 {
		t.Fatalf("another store's host calls were observed: %d, %v", o.enter, err)
	}
}

func TestConcurrentStores(t *testing.T) {
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v := newEnv(t)
			for i := 0; i < 20; i++ {
				if r, err := v.call(t, "call_host_n", 200); err != nil || uint32(r) != 200 {
					t.Errorf("call_host_n = %d, %v", r, err)
					return
				}
				if _, err := v.call(t, "trap_unreachable"); err == nil {
					t.Error("expected trap")
					return
				}
			}
		}()
	}
	wg.Wait()
}

func BenchmarkCallAdd(b *testing.B) {
	v := newEnv(b)
	var r [2]uint64
	for b.Loop() {
		r = [2]uint64{1, 2}
		if err := v.add.Call(context.Background(), r[:]); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCallHostRoundTrip(b *testing.B) {
	v := newEnv(b)
	f, _ := v.inst.Func("call_host")
	var r [1]uint64
	for b.Loop() {
		r[0] = 1
		if err := f.Call(context.Background(), r[:]); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHostCallbacks1000(b *testing.B) {
	v := newEnv(b)
	v.s.hosts[1].fn = func(ctx context.Context, c *Caller, stack []uint64) error { stack[0]++; return nil }
	f, _ := v.inst.Func("call_host_n")
	var r [1]uint64
	for b.Loop() {
		r[0] = 1000
		if err := f.Call(context.Background(), r[:]); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkHostCallbacks1000 with a typed host function (NewHostFunc's
// reflection) in place of the stack form.
func BenchmarkTypedHostCallbacks1000(b *testing.B) {
	v := newEnv(b)
	h, err := NewHostFunc(FuncType{[]ValType{I32}, []ValType{I32}}, func(x uint32) uint32 { return x + 1 })
	if err != nil {
		b.Fatal(err)
	}
	v.s.hosts[1].fn = h.fn
	f, _ := v.inst.Func("call_host_n")
	var r [1]uint64
	b.ReportAllocs()
	for b.Loop() {
		r[0] = 1000
		if err := f.Call(context.Background(), r[:]); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkComputeSumTo1M(b *testing.B) {
	v := newEnv(b)
	f, _ := v.inst.Func("sum_to")
	var r [1]uint64
	for b.Loop() {
		r[0] = 1_000_000
		if err := f.Call(context.Background(), r[:]); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMemoryData(b *testing.B) {
	v := newEnv(b)
	for b.Loop() {
		_ = v.mem.Data()
	}
}

// A call with too short a stack fails without calling, and a trap leaves
// the store usable.
func TestCallErrors(t *testing.T) {
	v := newEnv(t)
	r := []uint64{1}
	if err := v.add.Call(context.Background(), r); err == nil {
		t.Fatal("a stack too short for the arguments was accepted")
	}
	div, _ := v.inst.Func("div")
	if err := div.Call(context.Background(), []uint64{1, 0}); err == nil {
		t.Fatal("division by zero did not trap")
	}
	r = []uint64{2, 3}
	if err := v.add.Call(context.Background(), r); err != nil || r[0] != 5 {
		t.Fatalf("add after a trap = %d, %v", r[0], err)
	}
}

// A store's memory limit stops memory.grow, and instantiation, past it;
// MemoryUsed counts what the memories have.
func TestMemoryLimit(t *testing.T) {
	// basic.wasm: one memory of 1 page, at most 100
	v := newEnvWith(t, gcAndGrow, WithLimits(Limits{MemoryBytes: 4 * 65536}))
	used, err := v.s.MemoryUsed()
	if err != nil || used != 65536 {
		t.Fatalf("used %d, %v", used, err)
	}
	if old, err := v.call(t, "grow", 3); err != nil || old != 1 {
		t.Fatalf("grow to the limit = %d, %v", int32(old), err)
	}
	if r, err := v.call(t, "grow", 1); err != nil || int32(r) != -1 {
		t.Fatalf("grow past the limit = %d, %v", int32(r), err)
	}
	if used, _ := v.s.MemoryUsed(); used != 4*65536 {
		t.Fatalf("used %d, want %d", used, 4*65536)
	}

	// Past the memory's own maximum: refused, and not counted.
	u := newEnvWith(t, gcAndGrow, WithLimits(Limits{MemoryBytes: -1}))
	if r, err := u.call(t, "grow", 1000); err != nil || int32(r) != -1 {
		t.Fatalf("grow past the maximum = %d, %v", int32(r), err)
	}
	if used, _ := u.s.MemoryUsed(); used != 65536 {
		t.Fatalf("used %d after a refused growth, want %d", used, 65536)
	}

	// Instantiating past it fails.
	e, _ := engine()
	b, err := os.ReadFile(cwasm("basic"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.DeserializeModule(b)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	echo := i32Func(func(context.Context, *Caller, []uint64) error { return nil })
	if _, err := v.s.Instantiate(context.Background(), m, []Extern{echo, echo}); err == nil {
		t.Fatal("instantiated past the limit")
	}
}

// A Local is a value per store: made on a store's first Get, the same
// after, and let go of when the store closes.
func TestLocal(t *testing.T) {
	e, err := engine()
	if err != nil {
		t.Fatal(err)
	}
	made := 0
	l := NewLocal(func(*Store) *int { made++; return new(int) })
	a, b := NewStore(e), NewStore(e)
	defer b.Close()
	if l.Get(a) != l.Get(a) {
		t.Error("a store's value changed")
	}
	if l.Get(a) == l.Get(b) {
		t.Error("two stores share a value")
	}
	if made != 2 {
		t.Errorf("made %d values for two stores", made)
	}
	a.Close()
	if a.locals != nil {
		t.Error("a closed store keeps its values")
	}
	if l.Get(a) != nil || made != 2 || a.locals != nil {
		t.Error("a closed store made a value")
	}
}

// A store's value is the one WithLocal gave it, if any; a Local with no
// new has none otherwise.
func TestWithLocal(t *testing.T) {
	e, err := engine()
	if err != nil {
		t.Fatal(err)
	}
	made := 0
	l := NewLocal(func(*Store) *int { made++; return new(int) })
	none := NewLocal[int](nil)
	v := 7
	s := NewStore(e, WithLocal(l, &v))
	defer s.Close()
	if p := l.Get(s); p != &v || made != 0 {
		t.Fatalf("Get is %v, made %d, want the value given", p, made)
	}
	if none.Get(s) != nil {
		t.Fatal("a value no one gave")
	}
	s2 := NewStore(e, WithLocal(none, &v))
	defer s2.Close()
	if none.Get(s2) != &v || l.Get(s2) == &v {
		t.Fatal("WithLocal gave the wrong Local a value")
	}
}

func BenchmarkLocalGet(b *testing.B) {
	e, err := engine()
	if err != nil {
		b.Fatal(err)
	}
	ls := []*Local[int]{NewLocal[int](nil), NewLocal[int](nil), NewLocal[int](nil)}
	v := 1
	s := NewStore(e, WithLocal(ls[0], &v), WithLocal(ls[1], &v), WithLocal(ls[2], &v))
	defer s.Close()
	l := ls[1]
	for b.Loop() {
		if l.Get(s) == nil {
			b.Fatal("no value")
		}
	}
}
