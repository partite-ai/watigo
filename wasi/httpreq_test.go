package wasi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/partite-ai/watigo/component"
	httptypes "github.com/partite-ai/watigo/wasi/bindings/wasi/http/types"
)

type doerFunc func(*http.Request) (*http.Response, error)

func (f doerFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

func newRequest(path string) *outgoingRequest {
	w := Config{}.newState()
	return &outgoingRequest{
		w:         w,
		method:    http.MethodPost,
		authority: component.Some("api.example.com"),
		path:      component.Some(path),
		msg:       testMessage(&w.outgoingRequests),
	}
}

// testMessage is a message with no headers, counted in *count.
func testMessage(count *atomic.Int64) *outgoingMessage {
	count.Add(1)
	return &outgoingMessage{header: newFieldMap(nil, http.Header{}).ref(), refs: 1, counted: count}
}

// A path can't change the host a request goes to.
func TestPathCantChangeHost(t *testing.T) {
	ctx := context.Background()
	for _, p := range []string{"@evil.com/x", ".evil.com/x", ":8443/x", "foo", "*", "/x#y"} {
		if newRequest("/").SetPathWithQuery(ctx, component.Some(p)) {
			t.Errorf("set-path-with-query %q succeeded", p)
		}
	}
	req, err := newRequest("//evil.com/x?a=1").httpRequest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if req.URL.Host != "api.example.com" || req.URL.Path != "//evil.com/x" || req.URL.RawQuery != "a=1" {
		t.Errorf("the request is for %s", req.URL)
	}
}

// send sends r with doer and returns the result handle-and-get gives.
func send(t *testing.T, r *outgoingRequest, opts *requestOptions, doer HTTPDoer) (*http.Response, error) {
	t.Helper()
	ctx := context.Background()
	h := (*outgoingHandlerImpl)(Config{HTTPClient: doer}.newState())
	o := component.None[httptypes.RequestOptions]()
	if opts != nil {
		o = component.Some(httptypes.NewRequestOptions(opts))
	}
	fut, err := res1(h.Handle(ctx, httptypes.NewOutgoingRequest(r), o))
	if err != nil {
		return nil, err
	}
	f := fut.Impl().(*futureResponse)
	select {
	case <-f.done:
	case <-time.After(10 * time.Second):
		t.Fatal("no response")
	}
	return f.resp, f.err
}

// A request-options timeout gives a timeout error code, not a cancel.
func TestRequestTimeoutCode(t *testing.T) {
	slow := doerFunc(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	ms := component.Some[httptypes.Duration](uint64(time.Millisecond))
	_, err := send(t, newRequest("/"), &requestOptions{connect: ms}, slow)
	if _, ok := httpCode(err).(httptypes.ErrorCodeConnectionTimeout); !ok {
		t.Errorf("a timed-out request gives %v, want connection-timeout", httpCode(err))
	}
}

// capture is a doer that records the request and its body.
func capture(got **http.Request, body *string) HTTPDoer {
	return doerFunc(func(r *http.Request) (*http.Response, error) {
		*got = r
		if r.Body != nil {
			b, _ := io.ReadAll(r.Body)
			*body = string(b)
		}
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})
}

// A body finished before the request is sent goes with its length, or as
// no body if it's empty, with its trailers; one finished later goes with
// the content-length the program declared.
func TestRequestBodies(t *testing.T) {
	ctx := context.Background()
	var got *http.Request
	var body string

	r := newRequest("/")
	ob, _ := okOf(r.Body(ctx))
	if err := ob.Impl().(*outgoingBody).sink.finish(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := send(t, r, nil, capture(&got, &body)); err != nil {
		t.Fatal(err)
	}
	if got.Body != http.NoBody || got.ContentLength != 0 {
		t.Errorf("an empty body is sent as %v, length %d", got.Body, got.ContentLength)
	}

	r = newRequest("/")
	ob, _ = okOf(r.Body(ctx))
	sink := ob.Impl().(*outgoingBody).sink
	sink.Write([]byte("hello"))
	sink.finish(http.Header{"X-Sum": {"1"}})
	if _, err := send(t, r, nil, capture(&got, &body)); err != nil {
		t.Fatal(err)
	}
	if body != "hello" || got.Trailer.Get("X-Sum") != "1" {
		t.Errorf("sent %q with trailers %v", body, got.Trailer)
	}

	r = newRequest("/")
	r.msg.header.h.Set("Content-Length", "5")
	ob, _ = okOf(r.Body(ctx))
	sink = ob.Impl().(*outgoingBody).sink
	go func() {
		sink.Write([]byte("hello"))
		sink.finish(nil)
	}()
	if _, err := send(t, r, nil, capture(&got, &body)); err != nil {
		t.Fatal(err)
	}
	if got.ContentLength != 5 || body != "hello" {
		t.Errorf("a declared body is sent as %q, length %d", body, got.ContentLength)
	}
}

// A body must be as long as the content-length the program declared.
func TestRequestBodySize(t *testing.T) {
	ctx := context.Background()
	r := newRequest("/")
	r.msg.header.h.Set("Content-Length", "3")
	ob, _ := okOf(r.Body(ctx))
	sink := ob.Impl().(*outgoingBody).sink
	if _, err := sink.Write([]byte("hello")); !errors.As(err, new(httptypes.ErrorCodeHTTPRequestBodySize)) {
		t.Errorf("writing past the length gives %v, want http-request-body-size", err)
	}
	sink.Write([]byte("hi"))
	if err := sink.finish(nil); !errors.As(err, new(httptypes.ErrorCodeHTTPRequestBodySize)) {
		t.Errorf("finishing short of the length gives %v, want http-request-body-size", err)
	}
}

// Header values have no control characters but tab, and clones have no
// headers a program may not set.
func TestFieldChecks(t *testing.T) {
	ctx := context.Background()
	f := &fields{m: newFieldMap(nil, http.Header{}).ref()}
	if err := res0(f.Append(ctx, "x", []byte("a\x01b"))); err == nil {
		t.Error("a value with a control character was appended")
	}
	if err := res0(f.Append(ctx, "x", []byte("a\tb"))); err != nil {
		t.Errorf("a value with a tab: %v", err)
	}
	in := &fields{m: receivedFieldMap(http.Header{"Connection": {"close"}, "X-A": {"1"}}).ref(), immutable: true}
	c := in.Clone(ctx).Impl().(*fields)
	if c.m.h.Get("Connection") != "" || c.m.h.Get("X-A") != "1" {
		t.Errorf("clone = %v", c.m.h)
	}
}

// A response's trailers reach the client even when its body is short
// enough to have been sent with a length.
func TestResponseTrailersShortBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := &responseSink{taken: true}
		w.WriteHeader(200)
		s.commit(w)
		s.Write([]byte("hello"))
		s.finish(http.Header{"X-Sum": {"1"}})
		s.close(w)
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if string(b) != "hello" || resp.Trailer.Get("X-Sum") != "1" {
		t.Errorf("got %q with trailers %v", b, resp.Trailer)
	}
}

// A body taken and not finished, or aborted, is incomplete; writes after
// close fail.
func TestResponseCompleteness(t *testing.T) {
	if !(&responseSink{}).complete() {
		t.Error("a response whose body wasn't taken is incomplete")
	}
	if (&responseSink{taken: true}).complete() {
		t.Error("a body taken and not finished is complete")
	}
	s := &responseSink{taken: true, finished: true}
	s.abort()
	if s.complete() {
		t.Error("an aborted body is complete")
	}
	s = &responseSink{}
	s.close(httptest.NewRecorder())
	if _, err := s.Write([]byte("x")); err == nil {
		t.Error("a write after close succeeded")
	}
}

// A scheme is a URI scheme: nothing that would read as more of the URL.
func TestSchemeChecked(t *testing.T) {
	ctx := context.Background()
	r := newRequest("/")
	for _, bad := range []string{"", "1http", "ht tp", "http://evil.example/x?", "a/b", "h:"} {
		if ok := r.SetScheme(ctx, component.Some[httptypes.Scheme](httptypes.SchemeOther{Value: bad})); ok {
			t.Errorf("scheme %q was accepted", bad)
		}
	}
	for _, ok := range []string{"git+ssh", "ws", "x-y.z"} {
		if !r.SetScheme(ctx, component.Some[httptypes.Scheme](httptypes.SchemeOther{Value: ok})) {
			t.Errorf("scheme %q was refused", ok)
		}
	}
}
