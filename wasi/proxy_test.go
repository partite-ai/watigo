//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/internal/testenv"
	httptypes "github.com/partite-ai/watigo/wasi/bindings/wasi/http/types"
)

// The incoming request: its method, scheme (https only with TLS),
// authority (r.Host), path (r.URL.RequestURI()) and headers.
func TestIncomingRequest(t *testing.T) {
	ctx := context.Background()
	st := Config{}.newState()
	r := httptest.NewRequest("PROPFIND", "http://example.com:8080/a%20b/c?q=1&r", strings.NewReader("body"))
	r.Header.Set("X-In", "v")
	r.Header.Set("Connection", "keep-alive")
	q := &incomingRequest{r: r, w: st}
	if m := q.Method(ctx); m != (httptypes.MethodOther{Value: "PROPFIND"}) {
		t.Errorf("method %v", m)
	}
	if s := q.Scheme(ctx); !s.Some || s.Val != (httptypes.SchemeHTTP{}) {
		t.Errorf("scheme without TLS = %+v, want http", s)
	}
	if a := q.Authority(ctx); !a.Some || a.Val != "example.com:8080" {
		t.Errorf("authority = %+v", a)
	}
	if p := q.PathWithQuery(ctx); !p.Some || p.Val != "/a%20b/c?q=1&r" {
		t.Errorf("path-with-query = %+v", p)
	}
	h := q.Headers(ctx).Impl().(*fields)
	if !h.immutable || h.m.h.Get("X-In") != "v" || h.m.h.Get("Connection") != "keep-alive" || h.m.counted != nil {
		t.Errorf("headers: immutable %v, %v, counted %v", h.immutable, h.m.h, h.m.counted != nil)
	}
	r.TLS = &tls.ConnectionState{}
	if s := q.Scheme(ctx); s.Val != (httptypes.SchemeHTTPS{}) {
		t.Errorf("scheme with TLS = %v, want https", s.Val)
	}
	for m, want := range map[string]httptypes.Method{
		"GET": httptypes.MethodGet{}, "HEAD": httptypes.MethodHead{}, "POST": httptypes.MethodPost{},
		"PUT": httptypes.MethodPut{}, "DELETE": httptypes.MethodDelete{}, "CONNECT": httptypes.MethodConnect{},
		"OPTIONS": httptypes.MethodOptions{}, "TRACE": httptypes.MethodTrace{}, "PATCH": httptypes.MethodPatch{}, "": httptypes.MethodGet{},
	} {
		if got := (&incomingRequest{r: &http.Request{Method: m}}).Method(ctx); got != want {
			t.Errorf("method %q is %v", m, got)
		}
	}
	b, ok := okOf(q.Consume(ctx))
	if !ok {
		t.Fatal("consume failed")
	}
	if _, ok := okOf(q.Consume(ctx)); ok {
		t.Error("a second consume succeeded")
	}
	s, _ := okOf(b.Impl().(*incomingBody).Stream(ctx))
	defer s.Close(ctx)
	if got, err := res1(s.Impl().BlockingRead(ctx, 10)); string(got) != "body" || err != nil {
		t.Errorf("the body reads %q, %v", got, err)
	}
}

// An outgoing response's status is 100 to 999, 200 by default; its body
// can be taken once.
func TestOutgoingResponse(t *testing.T) {
	ctx := context.Background()
	ht := (*httpTypesImpl)(Config{}.newState())
	r := ht.NewOutgoingResponse(ctx, httptypes.NewFields(ht.NewFields(ctx))).(*outgoingResponse)
	defer r.Drop()
	if r.StatusCode(ctx) != 200 {
		t.Errorf("a new response's status is %d", r.StatusCode(ctx))
	}
	for code, ok := range map[uint16]bool{0: false, 99: false, 100: true, 404: true, 999: true, 1000: false} {
		if r.SetStatusCode(ctx, code) != ok {
			t.Errorf("set-status-code %d: %v, want %v", code, !ok, ok)
		}
		if ok && r.StatusCode(ctx) != code {
			t.Errorf("set-status-code %d reads back %d", code, r.StatusCode(ctx))
		}
	}
	b, ok := okOf(r.Body(ctx))
	if !ok {
		t.Fatal("body failed")
	}
	defer b.Close(ctx)
	if _, ok := okOf(r.Body(ctx)); ok {
		t.Error("a second body succeeded")
	}
}

// Setting an error-code responds 500 and is Handle's error; an outparam
// or response not of wasi's traps.
func TestResponseOutparamSet(t *testing.T) {
	ctx := context.Background()
	ht := (*httpTypesImpl)(Config{}.newState())
	rec := httptest.NewRecorder()
	out := &responseOutparam{w: rec}
	ht.ResponseOutparamSet(ctx, httptypes.NewResponseOutparam(out), component.ResultError[httptypes.OutgoingResponse, httptypes.ErrorCode](httptypes.ErrorCodeConnectionRefused{}))
	if rec.Code != 500 || !out.done || !errors.As(out.err, new(httptypes.ErrorCodeConnectionRefused)) {
		t.Errorf("an error-code set: %d, done %v, %v", rec.Code, out.done, out.err)
	}
	if !strings.Contains(rec.Body.String(), "connection-refused") {
		t.Errorf("the 500 says %q", rec.Body.String())
	}
	if p := trapOf(func() {
		ht.ResponseOutparamSet(ctx, httptypes.NewResponseOutparam(otherOutparam{}), component.ResultError[httptypes.OutgoingResponse, httptypes.ErrorCode](httptypes.ErrorCodeInternalError{}))
	}); p == nil {
		t.Error("an outparam not of wasi's didn't trap")
	}
	if p := trapOf(func() {
		ht.ResponseOutparamSet(ctx, httptypes.NewResponseOutparam(&responseOutparam{w: httptest.NewRecorder()}), component.ResultOK[httptypes.ErrorCode](httptypes.NewOutgoingResponse(otherResponse{})))
	}); p == nil {
		t.Error("a response not of wasi's didn't trap")
	}
	// The response's status, headers and buffered body are written when
	// it's set.
	resp := ht.NewOutgoingResponse(ctx, httptypes.NewFields(ht.NewFields(ctx))).(*outgoingResponse)
	resp.SetStatusCode(ctx, 201)
	resp.msg.header.h.Set("X-Out", "1")
	b, _ := okOf(resp.Body(ctx))
	resp.sink.Write([]byte("early"))
	rec = httptest.NewRecorder()
	out = &responseOutparam{w: rec}
	ht.ResponseOutparamSet(ctx, httptypes.NewResponseOutparam(out), component.ResultOK[httptypes.ErrorCode](httptypes.NewOutgoingResponse(resp)))
	if rec.Code != 201 || rec.Header().Get("X-Out") != "1" || rec.Body.String() != "early" || out.sink != resp.sink {
		t.Errorf("set: %d %v %q", rec.Code, rec.Header(), rec.Body.String())
	}
	b.Close(ctx)
}

type otherOutparam struct{ httptypes.ResponseOutparamImpl }
type otherResponse struct{ httptypes.OutgoingResponseImpl }

// flushRecorder is a recorder that counts flushes.
type flushRecorder struct {
	*httptest.ResponseRecorder
	flushes int
}

func (f *flushRecorder) Flush() { f.flushes++; f.ResponseRecorder.Flush() }

// A response body: flushes reach the client once set; trailers finished
// before it's set are sent when it is; once closed, nothing is.
func TestResponseSink(t *testing.T) {
	s := &responseSink{taken: true}
	if err := s.Flush(); err != nil {
		t.Errorf("flush before the response is set: %v", err)
	}
	s.Write([]byte("ab"))
	s.finish(http.Header{"X-Sum": {"1"}})
	rec := &flushRecorder{ResponseRecorder: httptest.NewRecorder()}
	s.commit(rec)
	if rec.Body.String() != "ab" || rec.Header().Get(http.TrailerPrefix+"X-Sum") != "1" {
		t.Errorf("set after finish: %q, %v", rec.Body.String(), rec.Header())
	}
	if !s.complete() {
		t.Error("a finished body is incomplete")
	}
	n := rec.flushes
	s.Flush()
	if rec.flushes != n+1 {
		t.Error("flush didn't reach the client")
	}
	if c, err := s.checkWrite(); c != maxWrite || err != nil {
		t.Errorf("check-write once set = %d, %v", c, err)
	}
	if c := s.writable(); c != closedChan {
		t.Error("a set response isn't writable")
	}
	s.close(rec)
	n = rec.flushes
	s.Flush()
	s.finish(http.Header{"X-Late": {"1"}})
	if rec.flushes != n || rec.Header().Get(http.TrailerPrefix+"X-Late") != "" {
		t.Error("a closed response was flushed, or sent trailers")
	}
	if _, err := s.checkWrite(); err == nil {
		t.Error("check-write of a closed response succeeded")
	}
	// Trailers finished after the response is set, and no trailers.
	s = &responseSink{taken: true}
	rec = &flushRecorder{ResponseRecorder: httptest.NewRecorder()}
	s.commit(rec)
	s.finish(http.Header{"X-After": {"2"}})
	if rec.Header().Get(http.TrailerPrefix+"X-After") != "2" {
		t.Errorf("trailers after set: %v", rec.Header())
	}
	s = &responseSink{taken: true}
	rec = &flushRecorder{ResponseRecorder: httptest.NewRecorder()}
	s.commit(rec)
	s.finish(nil)
	if rec.flushes != 0 {
		t.Error("finishing without trailers flushed")
	}
}

// deadlineRecorder records SetWriteDeadline, which ResponseController
// calls.
type deadlineRecorder struct {
	*httptest.ResponseRecorder
	set chan struct{}
}

func (d *deadlineRecorder) SetWriteDeadline(time.Time) error {
	close(d.set)
	return nil
}

// Closing a response under a write still running (abandoned in the
// background, blocked on the client) moves its write deadline up to end it.
func TestResponseSinkCloseUnderWrite(t *testing.T) {
	s := &responseSink{}
	rec := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder(), set: make(chan struct{})}
	s.mu.Lock() // as a write blocked on the client holds it
	closed := make(chan struct{})
	go func() {
		s.close(rec)
		close(closed)
	}()
	<-rec.set
	s.mu.Unlock()
	<-closed
	if _, err := s.Write([]byte("x")); err != errResponseDone {
		t.Errorf("a write after close gives %v", err)
	}
}

// A store WithConfig didn't give WASI traps at its first WASI call.
func TestStoreStateWithoutConfig(t *testing.T) {
	s := watigo.NewStore(testenv.MustEngine(t))
	defer s.Close()
	if p := trapOf(func() { storeStateOf(s) }); p != errNoWASI {
		t.Errorf("a store without WASI trapped with %v", p)
	}
}

// A request finished early with trailers is sent chunked with them,
// through an HTTP client.
func TestRequestTrailersSent(t *testing.T) {
	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- string(b) + " " + r.Trailer.Get("X-Sum")
	}))
	defer srv.Close()
	r := newRequest("/")
	r.scheme = component.Some[httptypes.Scheme](httptypes.SchemeHTTP{})
	r.authority = component.Some(strings.TrimPrefix(srv.URL, "http://"))
	ob, _ := okOf(r.Body(context.Background()))
	sink := ob.Impl().(*outgoingBody).sink
	sink.Write([]byte("data"))
	sink.finish(http.Header{"X-Sum": {"7"}})
	resp, err := send(t, r, nil, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if g := <-got; g != "data 7" {
		t.Errorf("the server got %q", g)
	}
}
