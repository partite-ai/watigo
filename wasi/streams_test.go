package wasi

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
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
