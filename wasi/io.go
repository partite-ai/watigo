//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync"
	"time"

	"github.com/partite-ai/watigo/component"
	errorpkg "github.com/partite-ai/watigo/wasi/bindings/wasi/io/error"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/io/poll"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/io/streams"
)

// Streams follow WASI's rules: read and write return promptly, and a
// stream's pollable is ready when it can make progress. A read that finds
// nothing buffered starts one read in the background, as wasmtime's
// streams do: a non-blocking read returns at once, and the stream's
// pollable is ready when it ends; a blocking read waits for it on the
// calling goroutine. Nothing is read until the program asks for data.

// pollable is ready at a time (a timer), or when the channel its ready
// function returns is closed. Calling ready may start the work it waits
// for.
type pollable struct {
	at    time.Time
	ready func() <-chan struct{}
}

func (p *pollable) Ready(ctx context.Context) bool {
	if p.ready != nil {
		return isClosed(p.ready())
	}
	return !time.Now().Before(p.at)
}

func (p *pollable) Block(ctx context.Context) { waitReady(ctx, []*pollable{p}) }

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

var closedChan = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

var alwaysReady = &pollable{}

func readyPollable() poll.Pollable { return poll.NewPollable(alwaysReady) }

// donePollable is ready once done is closed.
func donePollable(done <-chan struct{}) poll.Pollable {
	return poll.NewPollable(&pollable{ready: func() <-chan struct{} { return done }})
}

type pollImpl struct{}

func (pollImpl) Poll(ctx context.Context, in []poll.Pollable) []uint32 {
	if len(in) == 0 {
		panic(errors.New("wasi: poll of no pollables"))
	}
	ps := make([]*pollable, len(in))
	for i, p := range in {
		pp, ok := p.Impl().(*pollable)
		if !ok {
			panic(errors.New("wasi: poll of a pollable not made by wasi"))
		}
		ps[i] = pp
	}
	return waitReady(ctx, ps)
}

// maxPollCases is how many channels wait can wait on at once: as many as
// reflect.Select takes.
const maxPollCases = 65536

// waitReady blocks until at least one of ps is ready, and returns the ready
// ones' indexes. If ctx ends first, it panics with ctx's error, which
// traps the guest: poll has no error to return.
func waitReady(ctx context.Context, ps []*pollable) []uint32 {
	for {
		var out []uint32
		var first time.Time
		var cases []reflect.SelectCase
		for i, p := range ps {
			if p.ready != nil {
				if c := p.ready(); isClosed(c) {
					out = append(out, uint32(i))
				} else {
					cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(c)})
				}
				continue
			}
			switch {
			case p.Ready(ctx):
				out = append(out, uint32(i))
			case first.IsZero() || p.at.Before(first):
				first = p.at
			}
		}
		if len(out) > 0 {
			return out
		}
		var t *time.Timer
		if !first.IsZero() {
			t = time.NewTimer(time.Until(first))
			cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(t.C)})
		}
		done := ctx.Done()
		if done != nil {
			cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(done)})
		}
		if len(cases) > maxPollCases {
			panic(fmt.Errorf("wasi: poll of %d pollables, of which %d must be waited for: at most %d can be", len(ps), len(cases), maxPollCases))
		}
		i, _, _ := reflect.Select(cases)
		if t != nil {
			t.Stop()
		}
		if done != nil && i == len(cases)-1 {
			panic(ctx.Err())
		}
	}
}

// errKind is which interface's error codes an I/O error has.
type errKind uint8

const (
	plainErr errKind = iota
	fsErr            // wasi:filesystem's filesystem-error-code
	httpErr          // wasi:http's http-error-code
)

// ioError is a wasi:io/error.
type ioError struct {
	err  error
	kind errKind
}

func (e *ioError) ToDebugString(ctx context.Context) string { return e.err.Error() }

// streamError is err as a stream-error: closed for EOF, else failed.
func streamError(err error, kind errKind) streams.StreamError {
	if errors.Is(err, io.EOF) {
		return streams.StreamErrorClosed{}
	}
	return streams.StreamErrorLastOperationFailed{Value: errorpkg.NewError(&ioError{err: err, kind: kind})}
}

// source is what input streams read: a reader, and a read of it in the
// background, if one was started. Stdin's is shared by every stdin stream
// of its store.
type source struct {
	mu     sync.Mutex
	r      io.Reader
	kind   errKind
	shared bool // by more than one stream, as stdin's is: take returns copies

	pending *bgRead // a read in the background
	buf     []byte  // data a background read got, not yet returned
	err     error   // how the reader ended, once it has: io.EOF for the end
	bgbuf   []byte  // background reads' buffer
}

type bgRead struct {
	done chan struct{}
	n    int
	err  error
}

func newSource(r io.Reader, kind errKind) *source { return &source{r: r, kind: kind} }

// collect takes a finished background read's result.
func (s *source) collect() {
	p := s.pending
	s.pending = nil
	s.buf = s.bgbuf[:p.n]
	if p.err != nil {
		s.err = p.err
	}
}

// start reads up to n bytes in the background. The read ends with at
// least one byte or an error: a reader may return neither, which is no
// news to report.
func (s *source) start(n uint64) {
	n = min(max(n, 4096), pooledSize)
	b := scratchFor(&s.bgbuf, n)
	p := &bgRead{done: make(chan struct{})}
	s.pending = p
	go func() {
		for p.n == 0 && p.err == nil {
			p.n, p.err = s.r.Read(b)
		}
		close(p.done)
	}()
}

// take returns up to n bytes, nil if none are ready (unless block), or the
// error the reader ended with. Unless s is shared, what it returns is
// valid until the next call: a host function's result is copied into the
// program before then, and a background read only starts in a call that
// returns nothing or once a call has collected what it returns. If ctx
// ends while it blocks, it panics with ctx's error, as wait does; the read
// carries on.
func (s *source) take(ctx context.Context, n uint64, block bool) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		if p := s.pending; p != nil {
			if !isClosed(p.done) {
				if !block {
					return nil, nil
				}
				s.mu.Unlock()
				select {
				case <-p.done:
					s.mu.Lock()
				case <-ctx.Done():
					s.mu.Lock()
					panic(ctx.Err())
				}
				if s.pending != p {
					continue // another store took it
				}
			}
			s.collect()
		}
		if len(s.buf) > 0 {
			k := min(n, uint64(len(s.buf)))
			b := s.buf[:k]
			s.buf = s.buf[k:]
			if s.shared {
				b = bytes.Clone(b)
			}
			return b, nil
		}
		if s.err != nil {
			return nil, s.err
		}
		if n == 0 {
			return nil, nil
		}
		s.start(n)
		if !block {
			return nil, nil
		}
	}
}

// readable is a channel closed once a read would return something,
// starting a background read if none has.
func (s *source) readable() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending != nil {
		return s.pending.done
	}
	if len(s.buf) > 0 || s.err != nil {
		return closedChan
	}
	s.start(pooledSize)
	return s.pending.done
}

// release returns s's buffer to the pool, unless a read abandoned in the
// background may still fill it.
func (s *source) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil || isClosed(s.pending.done) {
		releaseScratch(&s.bgbuf)
	}
}

// readerStream is an input stream of a source. Dropping it closes c, if
// set, and releases its source unless it's shared.
type readerStream struct {
	src    *source
	c      io.Closer
	shared bool
	closed bool // the program was told so
}

func newReaderStream(r io.Reader, c io.Closer, kind errKind) *readerStream {
	return &readerStream{src: newSource(r, kind), c: c}
}

func (s *readerStream) Drop() {
	if !s.shared {
		s.src.release()
	}
	if s.c != nil {
		s.c.Close()
	}
}

func (s *readerStream) read(ctx context.Context, n uint64, block bool) component.Result[[]uint8, streams.StreamError] {
	if s.closed {
		return component.ResultError[[]uint8, streams.StreamError](streams.StreamErrorClosed{})
	}
	b, err := s.src.take(ctx, n, block)
	if err != nil {
		s.closed = true
		return component.ResultError[[]uint8, streams.StreamError](streamError(err, s.src.kind))
	}
	return component.ResultOK[streams.StreamError](b)
}

func (s *readerStream) Read(ctx context.Context, n uint64) component.Result[[]uint8, streams.StreamError] {
	return s.read(ctx, n, false)
}
func (s *readerStream) BlockingRead(ctx context.Context, n uint64) component.Result[[]uint8, streams.StreamError] {
	return s.read(ctx, n, true)
}

func (s *readerStream) Skip(ctx context.Context, n uint64) component.Result[uint64, streams.StreamError] {
	return readAsSkip(s.read(ctx, n, false))
}

func (s *readerStream) BlockingSkip(ctx context.Context, n uint64) component.Result[uint64, streams.StreamError] {
	return readAsSkip(s.read(ctx, n, true))
}

// readAsSkip is a read's result as a skip's: how much was read.
func readAsSkip(r component.Result[[]uint8, streams.StreamError]) component.Result[uint64, streams.StreamError] {
	return resultOf(uint64(len(r.Ok)), r.Err, !r.IsErr)
}

// Subscribe's pollable is ready when a read would return something: at
// once if the stream is closed (as a socket's shut down for receiving is).
func (s *readerStream) Subscribe(ctx context.Context) poll.Pollable {
	return poll.NewPollable(&pollable{ready: func() <-chan struct{} {
		if s.closed {
			return closedChan
		}
		return s.src.readable()
	}})
}

// writerStream is an output stream writing w. Dropping it closes c, if
// set.
type writerStream struct {
	w      io.Writer
	c      io.Closer
	kind   errKind
	closed bool // by an error: later operations report it closed

	// granted is what the last check-write permitted, less what was
	// written since: a write may take that much even if there's less room
	// by now.
	granted uint64

	// pending is a write or flush the program stopped waiting for when
	// its call's context ended. It finishes on its own; the next one
	// waits for it, so that the stream's bytes stay in order.
	pending *bgWrite
}

type bgWrite struct {
	done chan struct{}
	err  error
}

// do runs op, a write or flush of s.w. If ctx can end, op runs in the
// background, and if ctx ends first, do panics with ctx's error, which
// traps the program, as a blocked read does. An abandoned write keeps its
// buffer, so b must not be reused once a write is given it: a host
// function's argument is the function's own copy.
func (s *writerStream) do(ctx context.Context, op func() error) component.Result[struct{}, streams.StreamError] {
	if s.closed {
		return component.ResultError[struct{}, streams.StreamError](streams.StreamErrorClosed{})
	}
	err := s.run(ctx, op)
	if err != nil {
		s.closed = true
		return component.ResultError[struct{}, streams.StreamError](streamError(err, s.kind))
	}
	return emptyOK[streams.StreamError]()
}

func (s *writerStream) run(ctx context.Context, op func() error) error {
	done := ctx.Done()
	if p := s.pending; p != nil {
		select {
		case <-p.done:
		case <-done:
			panic(ctx.Err())
		}
		s.pending = nil
		if p.err != nil {
			return p.err
		}
	}
	if done == nil {
		return op()
	}
	p := &bgWrite{done: make(chan struct{})}
	go func() {
		p.err = op()
		close(p.done)
	}()
	select {
	case <-p.done:
	case <-done:
		s.pending = p
		panic(ctx.Err())
	}
	return p.err
}

func (s *writerStream) Drop() {
	if s.c != nil {
		s.c.Close()
	}
}

// maxWrite is what check-write permits: the guest writes at most this much
// per write.
const maxWrite = 1 << 20

// writeReadier is a writer with room for only so much: a request body.
type writeReadier interface {
	checkWrite() (uint64, error)
	writable() <-chan struct{}
}

func (s *writerStream) CheckWrite(ctx context.Context) component.Result[uint64, streams.StreamError] {
	if s.closed {
		return component.ResultError[uint64, streams.StreamError](streams.StreamErrorClosed{})
	}
	if r, ok := s.w.(writeReadier); ok {
		n, err := r.checkWrite()
		if err != nil {
			s.closed = true
			return component.ResultError[uint64, streams.StreamError](streamError(err, s.kind))
		}
		s.granted = n
		return component.ResultOK[streams.StreamError](n)
	}
	return component.ResultOK[streams.StreamError, uint64](maxWrite)
}

// Write writes b, which must fit in what check-write permits, as it says
// now or said last: a write that doesn't traps, as in wasmtime.
func (s *writerStream) Write(ctx context.Context, b []uint8) component.Result[struct{}, streams.StreamError] {
	if !s.closed {
		permit := uint64(maxWrite)
		if r, ok := s.w.(writeReadier); ok {
			permit, _ = r.checkWrite() // an error is the write's
			permit = max(permit, s.granted)
			s.granted -= min(s.granted, uint64(len(b)))
		}
		if uint64(len(b)) > permit {
			panic(fmt.Errorf("wasi: write of %d bytes, more than check-write permits (%d)", len(b), permit))
		}
	}
	return s.write(ctx, b)
}

func (s *writerStream) write(ctx context.Context, b []uint8) component.Result[struct{}, streams.StreamError] {
	return s.do(ctx, func() error {
		n, err := s.w.Write(b)
		if err == nil && n < len(b) {
			err = io.ErrShortWrite
		}
		return err
	})
}

// maxBlockingWrite is what blocking-write-and-flush takes at most: more
// traps, as in wasmtime.
const maxBlockingWrite = 4096

// BlockingWriteAndFlush writes b, waiting for room, then flushes.
func (s *writerStream) BlockingWriteAndFlush(ctx context.Context, b []uint8) component.Result[struct{}, streams.StreamError] {
	if len(b) > maxBlockingWrite {
		panic(fmt.Errorf("wasi: blocking-write-and-flush of %d bytes, more than %d", len(b), maxBlockingWrite))
	}
	if r := s.write(ctx, b); r.IsErr {
		return r
	}
	return s.BlockingFlush(ctx)
}

func (s *writerStream) Flush(ctx context.Context) component.Result[struct{}, streams.StreamError] {
	f, ok := s.w.(interface{ Flush() error })
	if !ok {
		return emptyOK[streams.StreamError]()
	}
	return s.do(ctx, f.Flush)
}

// blockingFlusher is a writer whose Flush doesn't wait for what it
// buffers to be written, as a connection's doesn't, and blockingFlush
// does.
type blockingFlusher interface {
	blockingFlush() error
}

func (s *writerStream) BlockingFlush(ctx context.Context) component.Result[struct{}, streams.StreamError] {
	if f, ok := s.w.(blockingFlusher); ok {
		return s.do(ctx, f.blockingFlush)
	}
	return s.Flush(ctx)
}

// WriteZeroes writes n zeroes. Like any write, it may write only what
// check-write permits, and the host allocates them: more traps.
func (s *writerStream) WriteZeroes(ctx context.Context, n uint64) component.Result[struct{}, streams.StreamError] {
	return s.Write(ctx, zeroes(n))
}

func (s *writerStream) BlockingWriteZeroesAndFlush(ctx context.Context, n uint64) component.Result[struct{}, streams.StreamError] {
	if n > maxBlockingWrite {
		panic(fmt.Errorf("wasi: blocking-write-zeroes-and-flush of %d bytes, more than %d", n, maxBlockingWrite))
	}
	return s.BlockingWriteAndFlush(ctx, zeroes(n))
}

func zeroes(n uint64) []byte {
	if n > maxWrite {
		panic(fmt.Errorf("wasi: write-zeroes of %d bytes, more than check-write permits (%d)", n, maxWrite))
	}
	return make([]byte, n)
}

func (s *writerStream) Splice(ctx context.Context, src streams.InputStream, n uint64) component.Result[uint64, streams.StreamError] {
	return s.splice(ctx, src, n, false)
}

func (s *writerStream) BlockingSplice(ctx context.Context, src streams.InputStream, n uint64) component.Result[uint64, streams.StreamError] {
	return s.splice(ctx, src, n, true)
}

func (s *writerStream) splice(ctx context.Context, src streams.InputStream, n uint64, block bool) component.Result[uint64, streams.StreamError] {
	in := src.Impl()
	if in == nil {
		return component.ResultError[uint64, streams.StreamError](streams.StreamErrorClosed{})
	}
	// Read only what the destination has room for, so that what is read
	// isn't lost, nor a write block that mustn't.
	permit := s.CheckWrite(ctx)
	for !permit.IsErr && permit.Ok == 0 {
		if !block {
			return permit
		}
		waitReady(ctx, []*pollable{{ready: s.w.(writeReadier).writable}})
		permit = s.CheckWrite(ctx)
	}
	if permit.IsErr {
		return permit
	}
	read := in.Read
	if block {
		read = in.BlockingRead
	}
	r := read(ctx, min(n, permit.Ok))
	if r.IsErr {
		return component.ResultError[uint64](r.Err)
	}
	b := r.Ok
	if ctx.Done() != nil {
		// The read's buffer is the source's, reused by its next read: an
		// abandoned write needs its own.
		b = bytes.Clone(b)
	}
	if w := s.Write(ctx, b); w.IsErr {
		return component.ResultError[uint64](w.Err)
	}
	return component.ResultOK[streams.StreamError](uint64(len(b)))
}

func (s *writerStream) Subscribe(ctx context.Context) poll.Pollable {
	if r, ok := s.w.(writeReadier); ok {
		return poll.NewPollable(&pollable{ready: r.writable})
	}
	return readyPollable()
}

// scratchFor returns a buffer for a read of up to n bytes, to return to
// the program. It is reused: what a host function returns is copied into
// the program before the next call. Buffers of the common size are pooled:
// releaseScratch returns one when its stream or file is dropped.
func scratchFor(buf *[]byte, n uint64) []byte {
	n = min(n, 1<<20)
	if uint64(cap(*buf)) < n {
		if n <= pooledSize && *buf == nil {
			*buf = *scratchPool.Get().(*[]byte)
		} else {
			releaseScratch(buf)
			*buf = make([]byte, n)
		}
	}
	return (*buf)[:n]
}

const pooledSize = 64 << 10

var scratchPool = sync.Pool{New: func() any { b := make([]byte, pooledSize); return &b }}

func releaseScratch(buf *[]byte) {
	if cap(*buf) == pooledSize {
		b := (*buf)[:pooledSize]
		scratchPool.Put(&b)
	}
	*buf = nil
}
