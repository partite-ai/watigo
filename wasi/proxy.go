//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/partite-ai/watigo/component"
	incominghandler "github.com/partite-ai/watigo/wasi/bindings/wasi/http/incoming-handler"
	httptypes "github.com/partite-ai/watigo/wasi/bindings/wasi/http/types"
)

// Proxy is a pre-instantiated HTTP proxy: a component that exports
// wasi:http/incoming-handler.
type Proxy struct{ h *incominghandler.Pre }

// NewProxy finds pre's wasi:http/incoming-handler.
func NewProxy(pre *component.InstancePre) (*Proxy, error) {
	h, err := incominghandler.NewPre(pre)
	if err != nil {
		return nil, err
	}
	return &Proxy{h: h}, nil
}

// Handle serves r with inst, an instance of the proxy, writing the
// response to w as the program produces it. If the program fails before
// it responds, Handle responds 500; err is its failure. So does a store
// without WASI (see WithConfig), before running anything. If it leaves the
// response's body unfinished, as it does if it fails while writing it,
// the response is cut short and err matches http.ErrAbortHandler: an
// http.Handler should panic with it, so that the client sees the
// response is incomplete rather than a short one.
//
// An instance serves one request at a time. Making one per request, from
// the same InstancePre, is cheap.
func (p *Proxy) Handle(ctx context.Context, inst *component.Instance, w http.ResponseWriter, r *http.Request) error {
	// The program may read the request's body while it writes the response,
	// as wasi:http has it. Without this, HTTP/1 can't: a response's header
	// waits for any read of the body in progress, which waits for the
	// client, which may be waiting for the response. (A read still waiting
	// when the program returns, net/http ends itself.)
	st := storeStates.Get(inst.Store())
	if st == nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return errNoWASI
	}
	http.NewResponseController(w).EnableFullDuplex()
	out := &responseOutparam{w: w}
	req := httptypes.NewIncomingRequest(&incomingRequest{r: r, w: st})
	err := p.h.Bind(inst).Handle(ctx, req, httptypes.NewResponseOutparam(out))
	out.end()
	if out.sink != nil {
		out.sink.close(w)
		if !out.sink.complete() {
			if err == nil {
				err = errors.New("wasi: the program left its response body unfinished")
			}
			return fmt.Errorf("%w: %w", http.ErrAbortHandler, err)
		}
	}
	if !out.done {
		if err == nil {
			err = errors.New("wasi: the program returned without a response")
		}
		http.Error(w, "the program failed to respond", http.StatusInternalServerError)
		return err
	}
	if err == nil {
		err = out.err
	}
	return err
}

// incomingRequest is a request the program receives.
type incomingRequest struct {
	r        *http.Request
	w        *storeState // the program's, whose limits apply to copies of r's headers
	consumed bool
}

func (q *incomingRequest) Method(ctx context.Context) httptypes.Method { return methodFrom(q.r.Method) }

func (q *incomingRequest) PathWithQuery(ctx context.Context) component.Option[string] {
	return component.Some(q.r.URL.RequestURI())
}

func (q *incomingRequest) Scheme(ctx context.Context) component.Option[httptypes.Scheme] {
	if q.r.TLS != nil {
		return component.Some[httptypes.Scheme](httptypes.SchemeHTTPS{})
	}
	return component.Some[httptypes.Scheme](httptypes.SchemeHTTP{})
}

func (q *incomingRequest) Authority(ctx context.Context) component.Option[string] {
	return component.Some(q.r.Host)
}

func (q *incomingRequest) Headers(ctx context.Context) httptypes.Fields {
	return fieldsOf(q.w, receivedFieldMap(q.r.Header), true)
}

func (q *incomingRequest) Consume(ctx context.Context) component.Result[httptypes.IncomingBody, struct{}] {
	if q.consumed {
		return component.ResultError[httptypes.IncomingBody](struct{}{})
	}
	q.consumed = true
	r := q.r
	body := &trailerReader{r: r.Body, src: func() http.Header { return r.Trailer }}
	return component.ResultOK[struct{}](httptypes.NewIncomingBody(&incomingBody{
		body:    body,
		trailer: body.trailers,
	}))
}

// responseOutparam is where the program puts its response.
type responseOutparam struct {
	w    http.ResponseWriter
	done bool
	err  error         // the program's error-code, if it set one
	sink *responseSink // the response's body, once it's set

	// ended is set once Handle has returned: w is no longer the
	// program's to write, though it may have kept the outparam to set in
	// a later call.
	mu    sync.Mutex
	ended bool
}

func (p *responseOutparam) end() {
	p.mu.Lock()
	p.ended = true
	p.mu.Unlock()
}

func (p *responseOutparam) set(ctx context.Context, response component.Result[httptypes.OutgoingResponse, httptypes.ErrorCode]) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ended {
		panic(errors.New("wasi: response-outparam set after its request was handled"))
	}
	p.done = true
	if response.IsErr {
		p.err = fmt.Errorf("wasi: the program responded with an error: %w", response.Err)
		http.Error(p.w, "the program failed: "+response.Err.Error(), http.StatusInternalServerError)
		return
	}
	resp, ok := response.Ok.Impl().(*outgoingResponse)
	if !ok {
		panic(errors.New("wasi: not a wasi outgoing-response"))
	}
	h := p.w.Header()
	for k, vs := range resp.msg.header.h {
		h[k] = vs
	}
	if !validContentLength(h["Content-Length"]) {
		h.Del("Content-Length")
	}
	p.w.WriteHeader(int(resp.status))
	p.sink = resp.sink
	resp.sink.commit(p.w)
}

// validContentLength is whether vs, a response's Content-Length values,
// are none, or one of digits only, which net/http then holds the body to:
// a write past it fails, and a short body closes the connection. Any
// other is dropped, so that a response can't carry two lengths that
// disagree, of which a lenient proxy in front might read either.
func validContentLength(vs []string) bool {
	switch {
	case len(vs) == 0:
		return true
	case len(vs) > 1 || vs[0] == "":
		return false
	}
	for _, c := range []byte(vs[0]) {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// outgoingResponse is a response the program builds, to send.
type outgoingResponse struct {
	w      *storeState
	status httptypes.StatusCode
	msg    *outgoingMessage
	sink   *responseSink
	body   bool
}

// Drop lets go of r's message: it was set as a response
// (response-outparam.set consumes it) or the program dropped it.
func (r *outgoingResponse) Drop() { r.msg.unref() }

func (r *outgoingResponse) StatusCode(ctx context.Context) httptypes.StatusCode { return r.status }

func (r *outgoingResponse) SetStatusCode(ctx context.Context, code httptypes.StatusCode) bool {
	if code < 100 || code > 999 {
		return false
	}
	r.status = code
	return true
}

func (r *outgoingResponse) Headers(ctx context.Context) httptypes.Fields {
	return fieldsOf(r.w, r.msg.header, true)
}

func (r *outgoingResponse) Body(ctx context.Context) component.Result[httptypes.OutgoingBody, struct{}] {
	if r.body {
		return component.ResultError[httptypes.OutgoingBody](struct{}{})
	}
	r.body = true
	r.sink.taken = true
	return component.ResultOK[struct{}](httptypes.NewOutgoingBody(&outgoingBody{sink: r.sink, msg: r.msg.ref()}))
}

// responseSink is a response's body: buffered until the response is set,
// up to pipeLimit, then written to the client. Writes may run in the
// background (see writerStream.do), so they're locked, and close stops
// them once the handler is done with w.
type responseSink struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	w        http.ResponseWriter
	closed   bool
	trailers http.Header   // finished before the response was set
	wake     chan struct{} // closed when the response is set, or closed

	taken    bool // the program took the body to write
	finished bool
	aborted  bool
}

func (s *responseSink) commit(w http.ResponseWriter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.w = w
	s.wakeWriter()
	if s.buf.Len() > 0 {
		w.Write(s.buf.Bytes())
		s.buf = bytes.Buffer{}
	}
	if s.finished {
		s.sendTrailers(s.trailers)
	}
}

var errResponseDone = errors.New("wasi: the response is done")

func (s *responseSink) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.full() {
		wake := s.wakeChan()
		s.mu.Unlock()
		<-wake
		s.mu.Lock()
	}
	switch {
	case s.closed:
		return 0, errResponseDone
	case s.w == nil:
		return s.buf.Write(b)
	}
	return s.w.Write(b)
}

// full is whether the program must wait to write: the response isn't set
// yet, and what it buffers until then is at pipeLimit. Locked.
func (s *responseSink) full() bool {
	return s.w == nil && !s.closed && s.buf.Len() >= pipeLimit
}

func (s *responseSink) checkWrite() (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closed:
		return 0, errResponseDone
	case s.w == nil:
		return uint64(max(pipeLimit-s.buf.Len(), 0)), nil
	}
	return maxWrite, nil
}

func (s *responseSink) writable() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.full() {
		return closedChan
	}
	return s.wakeChan()
}

// wakeChan is closed when s may be written again. Locked.
func (s *responseSink) wakeChan() chan struct{} {
	if s.wake == nil {
		s.wake = make(chan struct{})
	}
	return s.wake
}

// wakeWriter wakes writes waiting for room. Locked.
func (s *responseSink) wakeWriter() {
	if s.wake != nil {
		close(s.wake)
		s.wake = nil
	}
}

func (s *responseSink) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.w.(http.Flusher); ok && !s.closed {
		f.Flush()
	}
	return nil
}

func (s *responseSink) finish(trailers http.Header) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finished = true
	if s.w == nil {
		s.trailers = trailers
		return nil
	}
	s.sendTrailers(trailers)
	return nil
}

// sendTrailers sends trailers after the body. Locked.
func (s *responseSink) sendTrailers(trailers http.Header) {
	if len(trailers) == 0 || s.closed {
		return
	}
	// Send what's buffered, so the response is chunked, as trailers need:
	// else a short body is sent with its length, and no trailers.
	if f, ok := s.w.(http.Flusher); ok {
		f.Flush()
	}
	for k, vs := range trailers {
		for _, v := range vs {
			s.w.Header().Add(http.TrailerPrefix+k, v)
		}
	}
}

func (s *responseSink) abort() {
	s.mu.Lock()
	s.aborted = true
	s.mu.Unlock()
}

// complete is whether the response's body is whole: it was finished, or
// never taken.
func (s *responseSink) complete() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.aborted && (s.finished || !s.taken)
}

// close stops writes to the client, once the handler is done with it. A
// write abandoned in the background, as a program is stopped, may still
// be blocked on the client: its deadline is moved up to end it.
func (s *responseSink) close(w http.ResponseWriter) {
	if !s.mu.TryLock() {
		http.NewResponseController(w).SetWriteDeadline(time.Now())
		s.mu.Lock()
	}
	s.closed = true
	s.wakeWriter()
	s.mu.Unlock()
}
