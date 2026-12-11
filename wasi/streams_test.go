package wasi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/partite-ai/watigo/wasi/bindings/wasi/io/streams"
)

// emptyReads is a reader whose first reads return neither data nor error.
type emptyReads struct {
	empty int
	r     io.Reader
}

func (e *emptyReads) Read(b []byte) (int, error) {
	if e.empty > 0 {
		e.empty--
		return 0, nil
	}
	return e.r.Read(b)
}

// A blocking read waits past reads that return nothing, rather than
// returning nothing, which a program takes for the end.
func TestBlockingReadSkipsEmptyReads(t *testing.T) {
	cancelable, cancel := context.WithCancel(context.Background())
	defer cancel()
	for name, ctx := range map[string]context.Context{"background": context.Background(), "cancelable": cancelable} {
		s := newReaderStream(&emptyReads{empty: 3, r: strings.NewReader("hi")}, nil, plainErr)
		b, err := res1(s.BlockingRead(ctx, 10))
		if string(b) != "hi" || err != nil {
			t.Errorf("%s: BlockingRead = %q, %v; want hi", name, b, err)
		}
		if _, err := res1(s.BlockingRead(ctx, 10)); !errors.As(err, new(streams.StreamErrorClosed)) {
			t.Errorf("%s: at the end, BlockingRead gives %v, want closed", name, err)
		}
	}
}

// What a shared source returns is the caller's own, not its buffer,
// which another store's read may fill meanwhile.
func TestSharedSourceReturnsCopies(t *testing.T) {
	s := newSource(strings.NewReader("abcdef"), plainErr)
	s.shared = true
	b, err := s.take(context.Background(), 3, true)
	if string(b) != "abc" || err != nil {
		t.Fatalf("take = %q, %v", b, err)
	}
	if &b[0] == &s.bgbuf[0] {
		t.Error("a shared source returned its own buffer")
	}
}

type failingWriter struct{ writes int }

func (w *failingWriter) Write(b []byte) (int, error) {
	w.writes++
	return 0, errors.New("broken")
}

// After an operation fails, the stream is closed: the writer isn't
// written again.
func TestOutputStreamClosedAfterFailure(t *testing.T) {
	w := &failingWriter{}
	s := &writerStream{w: w, kind: plainErr}
	ctx := context.Background()
	if err := res0(s.Write(ctx, []byte("x"))); !errors.As(err, new(streams.StreamErrorLastOperationFailed)) {
		t.Fatalf("a failed write gives %v, want last-operation-failed", err)
	}
	if _, err := res1(s.CheckWrite(ctx)); !errors.As(err, new(streams.StreamErrorClosed)) {
		t.Errorf("after a failure, check-write gives %v, want closed", err)
	}
	if err := res0(s.Write(ctx, []byte("y"))); !errors.As(err, new(streams.StreamErrorClosed)) {
		t.Errorf("after a failure, write gives %v, want closed", err)
	}
	if w.writes != 1 {
		t.Errorf("the writer was written %d times, want 1", w.writes)
	}
}

type shortWriter struct{}

func (shortWriter) Write(b []byte) (int, error) { return len(b) / 2, nil }

func TestShortWriteFails(t *testing.T) {
	s := &writerStream{w: shortWriter{}, kind: plainErr}
	if err := res0(s.Write(context.Background(), []byte("abcd"))); err == nil {
		t.Error("a short write succeeded")
	}
}

func mustTrap(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Errorf("%s didn't trap", what)
		}
	}()
	f()
}

// The host doesn't allocate whatever a program asks for.
func TestHugeAllocationsTrap(t *testing.T) {
	ctx := context.Background()
	s := &writerStream{w: io.Discard, kind: plainErr}
	mustTrap(t, "write-zeroes past check-write", func() { s.WriteZeroes(ctx, 1<<44) })
	mustTrap(t, "blocking-write-zeroes-and-flush past check-write", func() { s.BlockingWriteZeroesAndFlush(ctx, 1<<44) })
	if err := res0(s.WriteZeroes(ctx, maxWrite)); err != nil {
		t.Errorf("write-zeroes of what check-write permits: %v", err)
	}
	r := (*randomImpl)(Config{}.newState())
	mustTrap(t, "get-random-bytes of 16 TiB", func() { r.GetRandomBytes(ctx, 1<<44) })
	mustTrap(t, "get-insecure-random-bytes of 16 TiB", func() { r.GetInsecureRandomBytes(ctx, 1<<44) })
}

// Splicing into a stream with no room reads nothing, and doesn't block.
func TestSpliceIntoFullStream(t *testing.T) {
	p := newBodyPipe(-1)
	p.reading = true
	p.buf = make([]byte, pipeLimit)
	s := &writerStream{w: p, kind: httpErr}
	r := strings.NewReader("data")
	src := streams.NewInputStream(newReaderStream(r, nil, plainErr))
	n, err := res1(s.Splice(context.Background(), src, 4))
	if n != 0 || err != nil {
		t.Errorf("Splice = %d, %v; want 0, nil", n, err)
	}
	if r.Len() != 4 {
		t.Errorf("the source was read: %d bytes left of 4", r.Len())
	}
}

// Wall-clock time before 1970, which it can't express, is 1970.
func TestWallClockBefore1970(t *testing.T) {
	w := (*wallImpl)(Config{Now: func() time.Time { return time.Time{} }}.newState())
	if d := w.Now(context.Background()); d.Seconds != 0 || d.Nanoseconds != 0 {
		t.Errorf("Now = %+v, want 0", d)
	}
}

// A store's stdin streams share one source: each gets its own copy of
// what it reads.
func TestStdinShared(t *testing.T) {
	if w := (Config{Stdin: strings.NewReader("x")}.newState()); !w.stdin.shared {
		t.Error("stdin isn't shared")
	}
}

// A write must fit in what check-write permits, as wasmtime has it: more
// traps rather than wait, or buffer without bound.
func TestWriteBudget(t *testing.T) {
	ctx := context.Background()
	s := &writerStream{w: io.Discard, kind: plainErr}
	mustTrap(t, "a write past check-write", func() { s.Write(ctx, make([]byte, maxWrite+1)) })
	mustTrap(t, "a blocking-write-and-flush of more than 4096 bytes", func() { s.BlockingWriteAndFlush(ctx, make([]byte, 4097)) })
	mustTrap(t, "a blocking-write-zeroes-and-flush of more than 4096 bytes", func() { s.BlockingWriteZeroesAndFlush(ctx, 4097) })
	if err := res0(s.BlockingWriteAndFlush(ctx, make([]byte, 4096))); err != nil {
		t.Error(err)
	}

	// A body being sent has room for what's left of its buffer.
	p := newBodyPipe(-1)
	p.reading = true
	p.buf = make([]byte, pipeLimit-10)
	s = &writerStream{w: p, kind: httpErr}
	mustTrap(t, "a write past a body's room", func() { s.Write(ctx, make([]byte, 11)) })
	if err := res0(s.Write(ctx, make([]byte, 10))); err != nil {
		t.Error(err)
	}

	// A body not yet sent has the same room, as in wasmtime: full, it
	// permits nothing, and isn't ready until the client reads it.
	p = newBodyPipe(-1)
	p.buf = make([]byte, pipeLimit)
	s = &writerStream{w: p, kind: httpErr}
	if n, err := res1(s.CheckWrite(ctx)); n != 0 || err != nil {
		t.Fatalf("check-write of a full body = %d, %v", n, err)
	}
	ready := p.writable()
	select {
	case <-ready:
		t.Fatal("a full body is ready to write")
	default:
	}
	if _, err := p.Read(make([]byte, 10)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("reading the body didn't make it ready")
	}
	if n, _ := res1(s.CheckWrite(ctx)); n != 10 {
		t.Fatalf("check-write = %d after the client read 10 bytes", n)
	}
}

// A write waiting for room in a body ends when the body is abandoned,
// rather than wait for a client that will never read it.
func TestBodyPipeAbortWakesWrite(t *testing.T) {
	p := newBodyPipe(-1)
	p.buf = make([]byte, pipeLimit)
	done := make(chan error)
	go func() {
		_, err := p.Write([]byte("x"))
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("a write to a full body didn't wait: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	p.abort()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a write to an abandoned body succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("abandoning the body didn't end the write")
	}
}

// A proxy's response body buffers pipeLimit until the response is set:
// then it permits nothing, and a write waits for the response.
func TestResponseSinkLimit(t *testing.T) {
	ctx := context.Background()
	sink := &responseSink{}
	s := &writerStream{w: sink, kind: httpErr}
	if err := res0(s.Write(ctx, make([]byte, pipeLimit))); err != nil {
		t.Fatal(err)
	}
	if n, err := res1(s.CheckWrite(ctx)); n != 0 || err != nil {
		t.Fatalf("check-write of a full response body = %d, %v", n, err)
	}
	ready := sink.writable()
	done := make(chan error)
	go func() {
		_, err := sink.Write([]byte("x"))
		done <- err
	}()
	select {
	case <-ready:
		t.Fatal("a full response body is ready to write")
	case err := <-done:
		t.Fatalf("a write to a full response body didn't wait: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	rec := httptest.NewRecorder()
	sink.commit(rec)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("setting the response didn't end the write")
	}
	<-ready
	if rec.Body.Len() != pipeLimit+1 {
		t.Fatalf("the client got %d bytes, want %d", rec.Body.Len(), pipeLimit+1)
	}
	if n, _ := res1(s.CheckWrite(ctx)); n == 0 {
		t.Fatal("check-write permits nothing once the response is set")
	}
}

// A request body's reader, once closed, reads nothing, rather than wait
// for the program.
func TestBodyPipeReadAfterClose(t *testing.T) {
	p := newBodyPipe(-1)
	p.Close()
	done := make(chan error)
	go func() {
		_, err := p.Read(make([]byte, 1))
		done <- err
	}()
	select {
	case err := <-done:
		if err != io.ErrClosedPipe {
			t.Errorf("read = %v, want io.ErrClosedPipe", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a read of a closed body waits")
	}
}

// A poll of more pollables than can be waited for at once traps with an
// error that says so.
func TestPollTooMany(t *testing.T) {
	ps := make([]*pollable, maxPollCases+1)
	never := func() <-chan struct{} { return nil }
	for i := range ps {
		ps[i] = &pollable{ready: never}
	}
	defer func() {
		err, _ := recover().(error)
		if err == nil || !strings.Contains(err.Error(), "pollables") {
			t.Errorf("poll trapped with %v", err)
		}
	}()
	waitReady(context.Background(), ps)
}

// sizeRecorder records the size of each read asked of it.
type sizeRecorder struct {
	r     io.Reader
	sizes []int
}

func (s *sizeRecorder) Read(b []byte) (int, error) {
	s.sizes = append(s.sizes, len(b))
	return s.r.Read(b)
}

// An input stream's read returns what's been read already, or starts one
// read in the background, of what was asked between 4 KiB and 64 KiB, and
// returns nothing; its pollable is ready when that read ends.
func TestInputStreamReads(t *testing.T) {
	ctx := context.Background()
	rec := &sizeRecorder{r: strings.NewReader(strings.Repeat("x", 100<<10))}
	s := newReaderStream(rec, nil, plainErr)
	if b, err := res1(s.Read(ctx, 10)); len(b) != 0 || err != nil {
		t.Fatalf("the first read = %d bytes, %v; want none yet", len(b), err)
	}
	p := s.Subscribe(ctx).Impl()
	p.Block(ctx)
	if !p.Ready(ctx) {
		t.Fatal("the stream isn't ready after Block")
	}
	if b, err := res1(s.Read(ctx, 10)); len(b) != 10 || err != nil {
		t.Fatalf("a read once ready = %d bytes, %v; want 10", len(b), err)
	}
	// The rest of the 4 KiB read is returned before more is read.
	if b, err := res1(s.BlockingRead(ctx, 1<<20)); len(b) != 4096-10 || err != nil {
		t.Fatalf("a blocking read = %d bytes, %v; want the rest of 4 KiB", len(b), err)
	}
	if b, err := res1(s.BlockingRead(ctx, 1<<20)); len(b) != 64<<10 || err != nil {
		t.Fatalf("a blocking read of 1 MiB = %d bytes, %v; want 64 KiB", len(b), err)
	}
	if !slices.Equal(rec.sizes, []int{4096, 64 << 10}) {
		t.Errorf("reads of %v bytes, want 4 KiB then 64 KiB", rec.sizes)
	}
	// A read of 0 returns nothing and reads nothing.
	if b, err := res1(s.Read(ctx, 0)); len(b) != 0 || err != nil || len(rec.sizes) != 2 {
		t.Fatalf("read(0) = %d bytes, %v; %d reads", len(b), err, len(rec.sizes))
	}
	// Skip and blocking-skip are reads whose bytes are dropped.
	if n, err := res1(s.BlockingSkip(ctx, 1000)); n != 1000 || err != nil {
		t.Fatalf("blocking-skip = %d, %v", n, err)
	}
	if n, err := res1(s.Skip(ctx, 1<<20)); n != 4096-1000 || err != nil {
		t.Fatalf("skip = %d, %v; want the rest of the 4 KiB read", n, err)
	}
	if n, err := res1(s.Skip(ctx, 1)); n != 0 || err != nil {
		t.Fatalf("skip of nothing buffered = %d, %v; want 0 and a read started", n, err)
	}
	s.Subscribe(ctx).Impl().Block(ctx)
	total := uint64(0)
	for {
		n, err := res1(s.BlockingSkip(ctx, 1<<20))
		if err != nil {
			// At the end: closed.
			if n != 0 || !errors.As(err, new(streams.StreamErrorClosed)) {
				t.Fatalf("blocking-skip at the end = %d, %v; want closed", n, err)
			}
			break
		}
		total += n
	}
	if want := uint64(100<<10 - 4096 - 64<<10 - 4096); total != want {
		t.Errorf("skipped %d bytes to the end, want %d", total, want)
	}
	reads := len(rec.sizes)
	if _, err := res1(s.BlockingSkip(ctx, 1)); !errors.As(err, new(streams.StreamErrorClosed)) {
		t.Errorf("blocking-skip after the end gives %v, want closed", err)
	}
	if _, err := res1(s.Read(ctx, 1)); !errors.As(err, new(streams.StreamErrorClosed)) {
		t.Errorf("read after the end gives %v, want closed", err)
	}
	if len(rec.sizes) != reads {
		t.Error("the reader was read after its end")
	}
	// A closed stream is ready: a read returns at once.
	if !s.Subscribe(ctx).Impl().Ready(ctx) {
		t.Error("a stream at its end isn't ready")
	}
	s.Drop()
}

// A reader's error is last-operation-failed, of the stream's kind, and
// closes the stream; data read before it is returned first.
func TestInputStreamError(t *testing.T) {
	ctx := context.Background()
	broken := errors.New("broken")
	s := newReaderStream(io.MultiReader(strings.NewReader("ab"), iotest.ErrReader(broken)), nil, fsErr)
	if b, err := res1(s.BlockingRead(ctx, 10)); string(b) != "ab" || err != nil {
		t.Fatalf("blocking-read = %q, %v", b, err)
	}
	_, err := res1(s.BlockingRead(ctx, 10))
	var failed streams.StreamErrorLastOperationFailed
	if !errors.As(err, &failed) {
		t.Fatalf("a failed read gives %v, want last-operation-failed", err)
	}
	if e := failed.Value.Impl().(*ioError); e.err != broken || e.kind != fsErr {
		t.Errorf("the error is %v of kind %d", e.err, e.kind)
	}
	if _, err := res1(s.Read(ctx, 10)); !errors.As(err, new(streams.StreamErrorClosed)) {
		t.Errorf("after a failure, read gives %v, want closed", err)
	}
}

// A blocking read ends when the call's context does, trapping with its
// error; the read carries on, and the next read collects it.
func TestBlockingReadContext(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	s := newReaderStream(pr, nil, plainErr)
	ctx, cancel := context.WithCancel(context.Background())
	go cancel()
	if p, _ := trapOf(func() { s.BlockingRead(ctx, 10) }).(error); !errors.Is(p, context.Canceled) {
		t.Fatalf("a blocking read trapped with %v, want context.Canceled", p)
	}
	go pw.Write([]byte("late"))
	if b, err := res1(s.BlockingRead(context.Background(), 10)); string(b) != "late" || err != nil {
		t.Fatalf("the next read = %q, %v; want what the abandoned read got", b, err)
	}
}

// Dropping a stream closes what it reads, if anything.
func TestInputStreamDropCloses(t *testing.T) {
	closed := false
	s := newReaderStream(strings.NewReader(""), closerFunc(func() { closed = true }), plainErr)
	s.Drop()
	if !closed {
		t.Error("dropping the stream didn't close its reader")
	}
	closed = false
	w := &writerStream{w: io.Discard, c: closerFunc(func() { closed = true })}
	w.Drop()
	if !closed {
		t.Error("dropping the output stream didn't close its writer")
	}
}

// check-write permits 1 MiB on a writer without a limit, and writes may
// take that much; write-zeroes too.
func TestOutputStreamPermits(t *testing.T) {
	ctx := context.Background()
	var buf bytes.Buffer
	s := &writerStream{w: &buf}
	if n, err := res1(s.CheckWrite(ctx)); n != maxWrite || err != nil {
		t.Fatalf("check-write = %d, %v; want 1 MiB", n, err)
	}
	if err := res0(s.Write(ctx, make([]byte, maxWrite))); err != nil {
		t.Fatal(err)
	}
	if err := res0(s.WriteZeroes(ctx, 3)); err != nil {
		t.Fatal(err)
	}
	if err := res0(s.BlockingWriteZeroesAndFlush(ctx, 4096)); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != maxWrite+3+4096 || bytes.ContainsFunc(buf.Bytes(), func(r rune) bool { return r != 0 }) {
		t.Errorf("wrote %d bytes", buf.Len())
	}
	if err := res0(s.Flush(ctx)); err != nil {
		t.Errorf("flush of a writer without Flush: %v", err)
	}
	if !s.Subscribe(ctx).Impl().Ready(ctx) {
		t.Error("a writer without a limit isn't ready")
	}
	// Under a context that can end, writes run on another goroutine, with
	// the same result.
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := res0(s.BlockingWriteAndFlush(cctx, []byte("x"))); err != nil || buf.Len() != maxWrite+3+4096+1 {
		t.Errorf("a write under a cancelable context: %v", err)
	}
}

// A write that fails or is short closes the stream, under any context.
func TestOutputStreamErrorUnderContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &writerStream{w: &failingWriter{}, kind: fsErr}
	err := res0(s.BlockingWriteAndFlush(ctx, []byte("x")))
	var failed streams.StreamErrorLastOperationFailed
	if !errors.As(err, &failed) {
		t.Fatalf("a failed write gives %v", err)
	}
	if e := failed.Value.Impl().(*ioError); e.kind != fsErr {
		t.Errorf("the error's kind is %d", e.kind)
	}
	if err := res0(s.BlockingWriteAndFlush(ctx, []byte("x"))); !errors.As(err, new(streams.StreamErrorClosed)) {
		t.Errorf("after a failure: %v, want closed", err)
	}
	if err := res0(s.Flush(ctx)); err != nil {
		// A writer without Flush has nothing to flush, closed or not.
		t.Errorf("flush: %v", err)
	}
	// A write abandoned in the background that then fails is the next
	// write's error.
	w := &gateWriter{gate: make(chan struct{}), started: make(chan struct{})}
	fw := &writerStream{w: errAfterGate{w}}
	cctx, ccancel := context.WithCancel(context.Background())
	go func() {
		<-w.started
		ccancel()
	}()
	if p := trapOf(func() { fw.Write(cctx, []byte("x")) }); p != context.Canceled {
		t.Fatalf("the write trapped with %v", p)
	}
	close(w.gate)
	if err := res0(fw.Write(ctx, []byte("y"))); !errors.As(err, new(streams.StreamErrorLastOperationFailed)) {
		t.Errorf("the write after one that failed in the background gives %v", err)
	}
	// And a write waiting for an abandoned one ends with its own context.
	w = &gateWriter{gate: make(chan struct{}), started: make(chan struct{})}
	fw = &writerStream{w: w}
	cctx, ccancel = context.WithCancel(context.Background())
	go func() {
		<-w.started
		ccancel()
	}()
	trapOf(func() { fw.Write(cctx, []byte("x")) })
	if p := trapOf(func() { fw.Write(cctx, []byte("y")) }); p != context.Canceled {
		t.Errorf("a write waiting for an abandoned one, under an ended context, trapped with %v", p)
	}
	close(w.gate)
}

// errAfterGate fails each write once its gateWriter has let it through.
type errAfterGate struct{ w *gateWriter }

func (e errAfterGate) Write(b []byte) (int, error) {
	e.w.Write(b)
	return 0, errors.New("failed late")
}

// splice reads only what the destination has room for, then writes it;
// blocking-splice waits for the source, and for room.
func TestSplice(t *testing.T) {
	ctx := context.Background()
	var buf bytes.Buffer
	dst := &writerStream{w: &buf}
	src := streams.NewInputStream(newReaderStream(strings.NewReader("hello world"), nil, plainErr))
	// Nothing read yet: splice starts a read and moves nothing.
	if n, err := res1(dst.Splice(ctx, src, 5)); n != 0 || err != nil {
		t.Fatalf("splice = %d, %v; want 0 at first", n, err)
	}
	src.Impl().Subscribe(ctx).Impl().Block(ctx)
	if n, err := res1(dst.Splice(ctx, src, 5)); n != 5 || err != nil || buf.String() != "hello" {
		t.Fatalf("splice = %d, %v, wrote %q", n, err, buf.String())
	}
	if n, err := res1(dst.BlockingSplice(ctx, src, 100)); n != 6 || err != nil || buf.String() != "hello world" {
		t.Fatalf("blocking-splice = %d, %v, wrote %q", n, err, buf.String())
	}
	if _, err := res1(dst.BlockingSplice(ctx, src, 100)); !errors.As(err, new(streams.StreamErrorClosed)) {
		t.Fatalf("blocking-splice at the source's end gives %v, want closed", err)
	}
	// A source that isn't a stream of this package's is closed.
	if _, err := res1(dst.Splice(ctx, streams.InputStream{}, 1)); !errors.As(err, new(streams.StreamErrorClosed)) {
		t.Errorf("splice from no stream gives %v, want closed", err)
	}
	// A destination that failed reports it, and reads nothing.
	failed := &writerStream{w: &failingWriter{}}
	failed.Write(ctx, []byte("x"))
	r := strings.NewReader("data")
	src = streams.NewInputStream(newReaderStream(r, nil, plainErr))
	if _, err := res1(failed.BlockingSplice(ctx, src, 4)); !errors.As(err, new(streams.StreamErrorClosed)) {
		t.Errorf("splice into a closed stream gives %v, want closed", err)
	}
	if r.Len() != 4 {
		t.Error("splice into a closed stream read its source")
	}
	// A write that fails is splice's error.
	src = streams.NewInputStream(newReaderStream(strings.NewReader("data"), nil, plainErr))
	if _, err := res1((&writerStream{w: &failingWriter{}}).BlockingSplice(ctx, src, 4)); !errors.As(err, new(streams.StreamErrorLastOperationFailed)) {
		t.Errorf("splice whose write fails gives %v", err)
	}
	// Under a context that can end, what's written is a copy of what was read.
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	buf.Reset()
	src = streams.NewInputStream(newReaderStream(strings.NewReader("copy"), nil, plainErr))
	if n, err := res1(dst.BlockingSplice(cctx, src, 4)); n != 4 || err != nil || buf.String() != "copy" {
		t.Errorf("blocking-splice under a cancelable context = %d, %v, wrote %q", n, err, buf.String())
	}
}

// blocking-splice into a full body waits for room, then moves only what
// fits.
func TestBlockingSpliceWaitsForRoom(t *testing.T) {
	ctx := context.Background()
	p := newBodyPipe(-1)
	p.reading = true
	p.buf = make([]byte, pipeLimit)
	dst := &writerStream{w: p, kind: httpErr}
	r := strings.NewReader("abcdef")
	src := streams.NewInputStream(newReaderStream(r, nil, plainErr))
	go func() {
		got := make([]byte, 3)
		io.ReadFull(p, got) // room for 3
	}()
	n, err := res1(dst.BlockingSplice(ctx, src, 6))
	if err != nil || n != 3 {
		t.Fatalf("blocking-splice = %d, %v; want the 3 bytes there is room for", n, err)
	}
	if !bytes.HasSuffix(p.buf, []byte("abcdef"[:n])) {
		t.Errorf("the body ends %q", p.buf[max(len(p.buf)-6, 0):])
	}
	// A body whose client is gone fails check-write, and so splice.
	p.Close()
	if _, err := res1(dst.BlockingSplice(ctx, src, 1)); !errors.As(err, new(streams.StreamErrorLastOperationFailed)) {
		t.Errorf("splice into a body whose reader closed gives %v", err)
	}
	if _, err := res1(dst.CheckWrite(ctx)); !errors.As(err, new(streams.StreamErrorClosed)) {
		t.Errorf("check-write after that gives %v, want closed", err)
	}
}

// The ready function of an input stream's pollable starts a read if none
// has, and is closed at once when there's data or an error.
func TestSourceReadable(t *testing.T) {
	ctx := context.Background()
	s := newSource(strings.NewReader("abc"), plainErr)
	<-s.readable() // starts a read, which ends
	if b, err := s.take(ctx, 1, false); string(b) != "a" || err != nil {
		t.Fatalf("take = %q, %v", b, err)
	}
	if c := s.readable(); c != closedChan {
		t.Error("a source with data isn't readable at once")
	}
	s.take(ctx, 10, false)
	<-s.readable() // reads the end
	if c := s.readable(); !isClosed(c) {
		t.Error("a source at its end isn't readable")
	}
	s.release()
	if s.bgbuf != nil {
		t.Error("release kept the buffer")
	}
}
