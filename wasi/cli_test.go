//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/internal/testenv"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/io/streams"
)

// The CLI as Config describes it: arguments, environment and working
// directory.
func TestEnvironment(t *testing.T) {
	ctx := context.Background()
	e := (*envImpl)(Config{
		Args: []string{"prog", "-v", ""},
		Env:  []string{"A=1", "B=x=y", "EMPTY=", "NOVALUE"},
	}.newState())
	if got := e.GetArguments(ctx); len(got) != 3 || got[0] != "prog" || got[1] != "-v" || got[2] != "" {
		t.Errorf("get-arguments = %q", got)
	}
	want := []struct{ F0, F1 string }{{"A", "1"}, {"B", "x=y"}, {"EMPTY", ""}, {"NOVALUE", ""}}
	got := e.GetEnvironment(ctx)
	if len(got) != len(want) {
		t.Fatalf("get-environment = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("get-environment[%d] = %q, want %q: a key without = has an empty value", i, got[i], want[i])
		}
	}
	if cwd := e.InitialCwd(ctx); cwd.Some {
		t.Errorf("initial-cwd without Cwd = %q, want none", cwd.Val)
	}
	e = (*envImpl)(Config{Cwd: "/data"}.newState())
	if cwd := e.InitialCwd(ctx); !cwd.Some || cwd.Val != "/data" {
		t.Errorf("initial-cwd = %+v, want /data", cwd)
	}
	if got := e.GetEnvironment(ctx); len(got) != 0 {
		t.Errorf("get-environment of no Env = %q", got)
	}
	if got := e.GetArguments(ctx); len(got) != 0 {
		t.Errorf("get-arguments of no Args = %q", got)
	}
}

// wasi:cli/exit ends the call with an *ExitError: exit's result is 0 or
// 1, exit-with-code's code is passed through.
func TestExitPanics(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		f    func()
		want int
	}{
		{"exit(ok)", func() { exitImpl{}.Exit(ctx, component.Result[struct{}, struct{}]{}) }, 0},
		{"exit(err)", func() { exitImpl{}.Exit(ctx, component.Result[struct{}, struct{}]{IsErr: true}) }, 1},
		{"exit-with-code(0)", func() { exitImpl{}.ExitWithCode(ctx, 0) }, 0},
		{"exit-with-code(7)", func() { exitImpl{}.ExitWithCode(ctx, 7) }, 7},
		{"exit-with-code(255)", func() { exitImpl{}.ExitWithCode(ctx, 255) }, 255},
	} {
		p := trapOf(c.f)
		e, ok := p.(*ExitError)
		if !ok || e.Code != c.want {
			t.Errorf("%s panicked with %v, want an *ExitError of %d", c.name, p, c.want)
			continue
		}
		if want := "exit status " + strconv.Itoa(c.want); e.Error() != want {
			t.Errorf("%s: Error() = %q, want %q", c.name, e.Error(), want)
		}
	}
}

// A standard stream is a terminal if its IsTerminal method says so, or
// else if its host descriptor is one.
func TestTerminals(t *testing.T) {
	ctx := context.Background()
	terminals := func(c Config) [3]bool {
		t.Helper()
		w := (*terminalImpl)(c.newState())
		return [3]bool{w.GetTerminalStdin(ctx).Some, w.GetTerminalStdout(ctx).Some, w.GetTerminalStderr(ctx).Some}
	}
	if got := terminals(Config{}); got != [3]bool{} {
		t.Errorf("no streams: %v", got)
	}
	if got := terminals(Config{Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}}); got != [3]bool{} {
		t.Errorf("in-memory streams: %v", got)
	}
	if got := terminals(Config{Stdin: terminalSays(true), Stdout: terminalSays(false), Stderr: terminalSays(true)}); got != [3]bool{true, false, true} {
		t.Errorf("streams with IsTerminal: %v", got)
	}

	// Host files that aren't terminals: a pipe, and the null device (which
	// is a character device).
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	if got := terminals(Config{Stdin: r, Stdout: w, Stderr: null}); got != [3]bool{} {
		t.Errorf("a pipe and the null device: %v", got)
	}

	// A host terminal, unless IsTerminal says otherwise.
	tty := openTestTerminal(t)
	if got := terminals(Config{Stdin: tty, Stdout: tty, Stderr: tty}); got != [3]bool{true, true, true} {
		t.Errorf("a terminal: %v", got)
	}
	if got := terminals(Config{Stdout: notTerminal{tty}}); got[1] {
		t.Error("a terminal whose IsTerminal says it isn't is one")
	}
}

// terminalSays is a stream (empty, or discarding) whose IsTerminal is it.
type terminalSays bool

func (terminalSays) Read([]byte) (int, error)    { return 0, io.EOF }
func (terminalSays) Write(b []byte) (int, error) { return len(b), nil }
func (s terminalSays) IsTerminal() bool          { return bool(s) }

// notTerminal is a file whose IsTerminal says it isn't a terminal.
type notTerminal struct{ *os.File }

func (notTerminal) IsTerminal() bool { return false }

// flushWriter records writes and flushes.
type flushWriter struct {
	bytes.Buffer
	flushes int
	err     error
}

func (w *flushWriter) Flush() error {
	w.flushes++
	return w.err
}

// Stdout and stderr are the Config's writers; one with Flush is flushed
// when the program flushes. Nil ones discard.
func TestStdoutStderr(t *testing.T) {
	ctx := context.Background()
	out, errOut := &flushWriter{}, &flushWriter{}
	w := (*stdioImpl)(Config{Stdout: out, Stderr: errOut}.newState())
	so, se := w.GetStdout(ctx).Impl(), w.GetStderr(ctx).Impl()
	if err := res0(so.BlockingWriteAndFlush(ctx, []byte("out"))); err != nil {
		t.Fatal(err)
	}
	if err := res0(se.Write(ctx, []byte("err"))); err != nil {
		t.Fatal(err)
	}
	if out.String() != "out" || errOut.String() != "err" {
		t.Errorf("stdout %q, stderr %q", out.String(), errOut.String())
	}
	if out.flushes != 1 || errOut.flushes != 0 {
		t.Errorf("flushes: stdout %d, stderr %d; want 1, 0", out.flushes, errOut.flushes)
	}
	if err := res0(se.BlockingFlush(ctx)); err != nil || errOut.flushes != 1 {
		t.Errorf("blocking-flush: %v, %d flushes", err, errOut.flushes)
	}
	// A flush that fails is the stream's error, and closes it.
	errOut.err = errors.New("disk full")
	if err := res0(se.Flush(ctx)); !errors.As(err, new(streams.StreamErrorLastOperationFailed)) {
		t.Errorf("a failed flush gives %v, want last-operation-failed", err)
	}
	if err := res0(se.Write(ctx, []byte("x"))); !errors.As(err, new(streams.StreamErrorClosed)) {
		t.Errorf("a write after a failed flush gives %v, want closed", err)
	}

	// Nil writers discard, and are always ready.
	w = (*stdioImpl)(Config{}.newState())
	for _, s := range []streams.OutputStream{w.GetStdout(ctx), w.GetStderr(ctx)} {
		if err := res0(s.Impl().BlockingWriteAndFlush(ctx, []byte("gone"))); err != nil {
			t.Errorf("writing a nil stream: %v", err)
		}
		if !s.Impl().Subscribe(ctx).Impl().Ready(ctx) {
			t.Error("a stdout stream isn't ready")
		}
	}
}

// A nil stdin is empty: the first read finds its end.
func TestNilStdin(t *testing.T) {
	ctx := context.Background()
	in := (*stdioImpl)(Config{}.newState()).GetStdin(ctx).Impl()
	if _, err := res1(in.BlockingRead(ctx, 10)); !errors.As(err, new(streams.StreamErrorClosed)) {
		t.Errorf("reading a nil stdin gives %v, want closed", err)
	}
}

// Every stdin stream of a store reads one source: what a read started for
// one stream gets isn't lost when the program drops it, and nothing is
// read until the program asks.
func TestStdinStreamsShareSource(t *testing.T) {
	ctx := context.Background()
	r := &countingReader{r: strings.NewReader("hello")}
	w := (*stdioImpl)(Config{Stdin: r}.newState())
	a := w.GetStdin(ctx)
	if r.reads != 0 {
		t.Fatalf("stdin was read %d times before the program asked", r.reads)
	}
	// A read that finds nothing starts one in the background, and returns
	// nothing; the stream's pollable is ready when it ends.
	if b, err := res1(a.Impl().Read(ctx, 3)); len(b) != 0 || err != nil {
		t.Fatalf("the first read = %q, %v; want nothing yet", b, err)
	}
	waitReady(ctx, []*pollable{a.Impl().Subscribe(ctx).Impl().(*pollable)})
	a.Close(ctx)
	b := w.GetStdin(ctx)
	got, err := res1(b.Impl().Read(ctx, 3))
	if string(got) != "hel" || err != nil {
		t.Fatalf("a second stream reads %q, %v; want hel", got, err)
	}
	got, err = res1(b.Impl().BlockingRead(ctx, 10))
	if string(got) != "lo" || err != nil {
		t.Fatalf("then %q, %v; want lo", got, err)
	}
	if _, err := res1(w.GetStdin(ctx).Impl().BlockingRead(ctx, 10)); !errors.As(err, new(streams.StreamErrorClosed)) {
		t.Fatalf("at the end, a third stream reads %v, want closed", err)
	}
}

type countingReader struct {
	r     io.Reader
	reads int
}

func (c *countingReader) Read(b []byte) (int, error) {
	c.reads++
	return c.r.Read(b)
}

// The monotonic clock counts nanoseconds from the store's first WASI
// call; both clocks have a resolution of 1 ns.
func TestClocks(t *testing.T) {
	ctx := context.Background()
	before := time.Now()
	st := Config{}.newState()
	m := (*monotonicImpl)(st)
	a := m.Now(ctx)
	if limit := uint64(time.Since(before)); uint64(a) > limit {
		t.Errorf("the monotonic clock starts at %d ns, more than the %d since the store's state was made", a, limit)
	}
	if b := m.Now(ctx); b < a {
		t.Errorf("the monotonic clock went back: %d, then %d", a, b)
	}
	if r := m.Resolution(ctx); r != 1 {
		t.Errorf("monotonic resolution = %d, want 1", r)
	}
	w := (*wallImpl)(st)
	if r := w.Resolution(ctx); r.Seconds != 0 || r.Nanoseconds != 1 {
		t.Errorf("wall-clock resolution = %+v, want 1 ns", r)
	}

	// A subscription to an instant counts from the clock's zero; one to a
	// duration from now. Those past are ready at once.
	if p := m.SubscribeInstant(ctx, 0).Impl(); !p.Ready(ctx) {
		t.Error("a pollable for instant 0 isn't ready")
	}
	if p := m.SubscribeDuration(ctx, 0).Impl(); !p.Ready(ctx) {
		t.Error("a pollable for 0 ns isn't ready")
	}
	if p := m.SubscribeDuration(ctx, uint64(time.Hour)).Impl(); p.Ready(ctx) {
		t.Error("a pollable for an hour is ready")
	}
	if p := m.SubscribeInstant(ctx, uint64(time.Hour)).Impl(); p.Ready(ctx) {
		t.Error("a pollable for an hour after the zero is ready")
	}
	start := time.Now()
	m.SubscribeDuration(ctx, uint64(time.Millisecond)).Impl().Block(ctx)
	if d := time.Since(start); d < time.Millisecond {
		t.Errorf("block of a 1 ms pollable returned after %v", d)
	}
}

// Config.Now is the wall clock, to the nanosecond; time.Now by default.
func TestWallClockNow(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2030, 1, 2, 3, 4, 5, 678, time.UTC)
	w := (*wallImpl)(Config{Now: func() time.Time { return at }}.newState())
	if d := w.Now(ctx); d.Seconds != uint64(at.Unix()) || d.Nanoseconds != 678 {
		t.Errorf("now = %+v, want %d s 678 ns", d, at.Unix())
	}
	// Before 1970, even by a nanosecond, it reads 0.
	w = (*wallImpl)(Config{Now: func() time.Time { return time.Unix(0, -1) }}.newState())
	if d := w.Now(ctx); d.Seconds != 0 || d.Nanoseconds != 0 {
		t.Errorf("now before 1970 = %+v, want 0", d)
	}
	before := time.Now().Unix()
	d := (*wallImpl)(Config{}.newState()).Now(ctx)
	if after := time.Now().Unix(); int64(d.Seconds) < before || int64(d.Seconds) > after {
		t.Errorf("the default wall clock reads %d, not between %d and %d", d.Seconds, before, after)
	}
}

// Config.Rand is the source of random bytes, secure and insecure alike.
func TestRandomSource(t *testing.T) {
	ctx := context.Background()
	src := bytes.NewReader([]byte{
		1, 2, 3, // get-random-bytes(3)
		1, 2, 3, 4, 5, 6, 7, 8, // get-random-u64
		9, 10, // get-insecure-random-bytes(2)
		0xff, 0, 0, 0, 0, 0, 0, 0, // get-insecure-random-u64
		1, 0, 0, 0, 0, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0, 0, // insecure-seed
	})
	r := (*randomImpl)(Config{Rand: src}.newState())
	if b := r.GetRandomBytes(ctx, 3); !bytes.Equal(b, []byte{1, 2, 3}) {
		t.Errorf("get-random-bytes = %v", b)
	}
	if v := r.GetRandomU64(ctx); v != 0x0807060504030201 {
		t.Errorf("get-random-u64 = %#x, want the bytes little-endian", v)
	}
	if b := r.GetInsecureRandomBytes(ctx, 2); !bytes.Equal(b, []byte{9, 10}) {
		t.Errorf("get-insecure-random-bytes = %v", b)
	}
	if v := r.GetInsecureRandomU64(ctx); v != 0xff {
		t.Errorf("get-insecure-random-u64 = %#x", v)
	}
	if a, b := r.InsecureSeed(ctx); a != 1 || b != 2 {
		t.Errorf("insecure-seed = %d, %d", a, b)
	}
	if b := r.GetRandomBytes(ctx, 0); len(b) != 0 {
		t.Errorf("get-random-bytes(0) = %v", b)
	}
	// A source that fails traps: random functions have no error.
	if p, _ := trapOf(func() { r.GetRandomBytes(ctx, 1) }).(error); !errors.Is(p, io.EOF) {
		t.Errorf("a failed source trapped with %v, want its error", p)
	}

	// The default is crypto/rand. 64 MiB is the most one call returns.
	r = (*randomImpl)(Config{}.newState())
	if b := r.GetRandomBytes(ctx, 32); len(b) != 32 || bytes.Equal(b, make([]byte, 32)) {
		t.Errorf("get-random-bytes from crypto/rand = %v", b)
	}
	if p := trapOf(func() { r.GetRandomBytes(ctx, maxRandom) }); p != nil {
		t.Errorf("get-random-bytes of 64 MiB trapped: %v", p)
	}
	if p, _ := trapOf(func() { r.GetRandomBytes(ctx, maxRandom+1) }).(error); p == nil || !strings.Contains(p.Error(), "more than") {
		t.Errorf("get-random-bytes of 64 MiB + 1 trapped with %v", p)
	}
	if p := trapOf(func() { r.GetInsecureRandomBytes(ctx, maxRandom+1) }); p == nil {
		t.Error("get-insecure-random-bytes of 64 MiB + 1 didn't trap")
	}
}

// Define defines every WASI import once: defining them again fails.
func TestDefineTwice(t *testing.T) {
	l := component.NewLinker(testenv.MustEngine(t))
	defer l.Close()
	if err := Define(l); err != nil {
		t.Fatal(err)
	}
	if err := Define(l); err == nil {
		t.Error("defining WASI twice in one linker succeeded")
	}
}
