package wasi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	fstypes "github.com/partite-ai/watigo/wasi/bindings/wasi/filesystem/types"
	httptypes "github.com/partite-ai/watigo/wasi/bindings/wasi/http/types"
	errorpkg "github.com/partite-ai/watigo/wasi/bindings/wasi/io/error"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/io/poll"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/io/streams"
)

// gateWriter's first write waits until gate is closed.
type gateWriter struct {
	gate    chan struct{}
	started chan struct{}
	buf     bytes.Buffer
	first   bool
}

func (w *gateWriter) Write(b []byte) (int, error) {
	if !w.first {
		w.first = true
		close(w.started)
		<-w.gate
	}
	return w.buf.Write(b)
}

// A write abandoned when its context ends finishes on its own, before the
// stream's next write.
func TestAbandonedWriteKeepsOrder(t *testing.T) {
	w := &gateWriter{gate: make(chan struct{}), started: make(chan struct{})}
	s := &writerStream{w: w}
	ctx, cancel := context.WithCancel(context.Background())
	func() {
		defer func() {
			if r := recover(); r != context.Canceled {
				t.Fatalf("recovered %v", r)
			}
		}()
		go func() {
			<-w.started
			cancel()
		}()
		s.Write(ctx, []byte("first "))
		t.Fatal("the write returned")
	}()
	close(w.gate)
	if err := res0(s.Write(context.Background(), []byte("second"))); err != nil {
		t.Fatal(err)
	}
	if got := w.buf.String(); got != "first second" {
		t.Fatalf("%q", got)
	}
}

// A wait for the longest duration a program can ask for, as programs do
// to wait forever, lies in the future rather than wrapping around to
// the past.
func TestLongestDurationIsTheFuture(t *testing.T) {
	m := (*monotonicImpl)(Config{}.newState())
	ctx := context.Background()
	for _, d := range []uint64{1 << 63, math.MaxUint64} {
		if m.SubscribeDuration(ctx, d).Impl().(*pollable).Ready(ctx) {
			t.Errorf("a pollable for %d ns is ready at once", d)
		}
		if m.SubscribeInstant(ctx, d).Impl().(*pollable).Ready(ctx) {
			t.Errorf("a pollable for instant %d is ready at once", d)
		}
	}
}

// otherPollable is a pollable not made by package wasi.
type otherPollable struct{}

func (otherPollable) Block(context.Context)      {}
func (otherPollable) Ready(context.Context) bool { return true }

// never is a ready function whose channel never closes.
func never() <-chan struct{} { return nil }

// poll returns the ready pollables' indexes, in order, waiting for the
// first if none is; it traps for what it can't wait on.
func TestPoll(t *testing.T) {
	ctx := context.Background()
	var p pollImpl
	newTimer := func(d time.Duration) poll.Pollable {
		return poll.NewPollable(&pollable{at: time.Now().Add(d)})
	}
	if p := trapOf(func() { p.Poll(ctx, nil) }); p == nil {
		t.Error("poll of no pollables didn't trap")
	}
	if p := trapOf(func() { p.Poll(ctx, []poll.Pollable{readyPollable(), poll.NewPollable(otherPollable{})}) }); p == nil {
		t.Error("poll of a pollable not made by wasi didn't trap")
	}

	// Ready ones, in the order given.
	closed := donePollable(closedChan)
	if got := p.Poll(ctx, []poll.Pollable{newTimer(time.Hour), readyPollable(), poll.NewPollable(&pollable{ready: never}), closed}); !slices.Equal(got, []uint32{1, 3}) {
		t.Errorf("poll = %v, want [1 3]", got)
	}
	// None ready: the earliest timer.
	if got := p.Poll(ctx, []poll.Pollable{newTimer(time.Hour), newTimer(time.Millisecond), newTimer(2 * time.Hour)}); !slices.Equal(got, []uint32{1}) {
		t.Errorf("poll of timers = %v, want [1]", got)
	}
	// A channel closing while poll waits.
	done := make(chan struct{})
	go close(done)
	if got := p.Poll(ctx, []poll.Pollable{newTimer(time.Hour), donePollable(done)}); !slices.Equal(got, []uint32{1}) {
		t.Errorf("poll = %v, want [1] once its channel closed", got)
	}
}

// A poll that waits ends when the call's context does, trapping with the
// context's error: poll has none to return.
func TestPollContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	never := poll.NewPollable(&pollable{ready: never})
	go cancel()
	if p, _ := trapOf(func() { pollImpl{}.Poll(ctx, []poll.Pollable{never}) }).(error); !errors.Is(p, context.Canceled) {
		t.Errorf("poll trapped with %v, want context.Canceled", p)
	}
	ctx, cancel = context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	timer := poll.NewPollable(&pollable{at: time.Now().Add(time.Hour)})
	if p, _ := trapOf(func() { timer.Impl().Block(ctx) }).(error); !errors.Is(p, context.DeadlineExceeded) {
		t.Errorf("block trapped with %v, want context.DeadlineExceeded", p)
	}
	// Ready pollables don't wait, so don't see the context.
	if got := (pollImpl{}).Poll(ctx, []poll.Pollable{readyPollable()}); !slices.Equal(got, []uint32{0}) {
		t.Errorf("poll of a ready pollable under an ended context = %v", got)
	}
}

// Only pollables that must be waited on count toward the limit: timers
// and ready ones don't.
func TestPollLimitCountsWaits(t *testing.T) {
	ps := make([]*pollable, maxPollCases+10)
	for i := range ps {
		ps[i] = &pollable{ready: func() <-chan struct{} { return closedChan }}
	}
	if got := waitReady(context.Background(), ps); len(got) != len(ps) {
		t.Errorf("%d ready pollables: %d returned", len(ps), len(got))
	}
	for i := range ps {
		ps[i] = &pollable{at: time.Now().Add(time.Duration(i) * time.Hour)}
	}
	ps[len(ps)-1] = &pollable{}
	if got := waitReady(context.Background(), ps); !slices.Equal(got, []uint32{0, uint32(len(ps) - 1)}) {
		t.Errorf("timers: %v ready", got)
	}
}

// An I/O error's debug string is its error's; filesystem-error-code and
// http-error-code read the code from errors of their own kind only.
func TestIOErrorCodes(t *testing.T) {
	ctx := context.Background()
	fsErrStream := streamError(&fs.PathError{Op: "read", Path: "f", Err: syscall.EISDIR}, fsErr)
	httpErrStream := streamError(io.ErrUnexpectedEOF, httpErr)
	plainErrStream := streamError(errors.New("pipe broke"), plainErr)
	errOfStream := func(e streams.StreamError) errorpkg.Error {
		t.Helper()
		f, ok := e.(streams.StreamErrorLastOperationFailed)
		if !ok {
			t.Fatalf("%v is not last-operation-failed", e)
		}
		return f.Value
	}
	if _, ok := streamError(io.EOF, fsErr).(streams.StreamErrorClosed); !ok {
		t.Error("EOF isn't closed")
	}
	if _, ok := streamError(fmt.Errorf("x: %w", io.EOF), plainErr).(streams.StreamErrorClosed); !ok {
		t.Error("a wrapped EOF isn't closed")
	}
	fe, he, pe := errOfStream(fsErrStream), errOfStream(httpErrStream), errOfStream(plainErrStream)
	if s := pe.Impl().ToDebugString(ctx); s != "pipe broke" {
		t.Errorf("to-debug-string = %q", s)
	}
	if s := fe.Impl().ToDebugString(ctx); !strings.Contains(s, "read f") {
		t.Errorf("to-debug-string = %q", s)
	}

	var fsi fsImpl
	if c := fsi.FilesystemErrorCode(ctx, fe); !c.Some || c.Val != fstypes.ErrorCodeIsDirectory {
		t.Errorf("filesystem-error-code = %+v, want is-directory", c)
	}
	for name, e := range map[string]errorpkg.Error{"an http error": he, "a plain error": pe, "another error": errorpkg.NewError(otherError{})} {
		if c := fsi.FilesystemErrorCode(ctx, e); c.Some {
			t.Errorf("filesystem-error-code of %s = %v, want none", name, c.Val)
		}
	}
	ht := (*httpTypesImpl)(Config{}.newState())
	if c := ht.HttpErrorCode(ctx, he); !c.Some || c.Val != (httptypes.ErrorCodeHTTPResponseIncomplete{}) {
		t.Errorf("http-error-code = %+v, want HTTP-response-incomplete", c)
	}
	for name, e := range map[string]errorpkg.Error{"a filesystem error": fe, "a plain error": pe, "another error": errorpkg.NewError(otherError{})} {
		if c := ht.HttpErrorCode(ctx, e); c.Some {
			t.Errorf("http-error-code of %s = %v, want none", name, c.Val)
		}
	}
}

type otherError struct{}

func (otherError) ToDebugString(context.Context) string { return "other" }

// The results helpers: errOf traps for an error of the wrong type, which is
// a bug here, not the program's.
func TestResultHelpers(t *testing.T) {
	if p := trapOf(func() { errOf[fstypes.ErrorCode](errors.New("not a code")) }); p == nil {
		t.Error("errOf of another error didn't trap")
	}
	if e := errOf[fstypes.ErrorCode](fmt.Errorf("wrapped: %w", fstypes.ErrorCodeLoop)); e != fstypes.ErrorCodeLoop {
		t.Errorf("errOf of a wrapped code = %v", e)
	}
	if r := errCase[fstypes.ErrorCode](nil); r.IsErr {
		t.Error("errCase(nil) is an error")
	}
	if r := resultOf(3, fstypes.ErrorCodeIo, false); !r.IsErr || r.Err != fstypes.ErrorCodeIo {
		t.Errorf("resultOf(…, false) = %+v", r)
	}
	if r := resultOf(3, fstypes.ErrorCodeIo, true); r.IsErr || r.Ok != 3 {
		t.Errorf("resultOf(…, true) = %+v", r)
	}
}
