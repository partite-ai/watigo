package wasi

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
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

// An outgoing request's method round-trips, other methods included; one
// that isn't a token is refused.
func TestRequestMethod(t *testing.T) {
	ctx := context.Background()
	r := newRequest("/")
	for _, m := range []httptypes.Method{
		httptypes.MethodGet{}, httptypes.MethodHead{}, httptypes.MethodPost{}, httptypes.MethodPut{},
		httptypes.MethodDelete{}, httptypes.MethodConnect{}, httptypes.MethodOptions{}, httptypes.MethodTrace{},
		httptypes.MethodPatch{}, httptypes.MethodOther{Value: "PROPFIND"}, httptypes.MethodOther{Value: "get"},
	} {
		if !r.SetMethod(ctx, m) {
			t.Errorf("set-method %v refused", m)
			continue
		}
		if got := r.Method(ctx); got != m {
			t.Errorf("set-method %v, then method is %v", m, got)
		}
	}
	r.SetMethod(ctx, httptypes.MethodGet{})
	for _, bad := range []string{"", "BAD METHOD", "GET\r\n", "A/B", "Ü"} {
		if r.SetMethod(ctx, httptypes.MethodOther{Value: bad}) {
			t.Errorf("set-method %q accepted", bad)
		}
	}
	if r.Method(ctx) != (httptypes.MethodGet{}) {
		t.Errorf("a refused method changed it to %v", r.Method(ctx))
	}
	// A new request is a GET; an "other" spelled as a standard method is it.
	ht := (*httpTypesImpl)(Config{}.newState())
	nr := ht.NewOutgoingRequest(ctx, httptypes.NewFields(ht.NewFields(ctx))).(*outgoingRequest)
	defer nr.Drop()
	if nr.Method(ctx) != (httptypes.MethodGet{}) {
		t.Errorf("a new request's method is %v", nr.Method(ctx))
	}
	nr.SetMethod(ctx, httptypes.MethodOther{Value: "DELETE"})
	if nr.Method(ctx) != (httptypes.MethodDelete{}) {
		t.Errorf("other DELETE reads back as %v", nr.Method(ctx))
	}
	if methodOf(nil) != "" || schemeOf(nil) != "" {
		t.Error("no method or scheme has a name")
	}
}

// The URL's parts: scheme, authority and path, each checked on its own.
func TestRequestURLParts(t *testing.T) {
	ctx := context.Background()
	ht := (*httpTypesImpl)(Config{}.newState())
	r := ht.NewOutgoingRequest(ctx, httptypes.NewFields(ht.NewFields(ctx))).(*outgoingRequest)
	defer r.Drop()
	if r.Scheme(ctx).Some || r.Authority(ctx).Some || r.PathWithQuery(ctx).Some {
		t.Errorf("a new request has a scheme, authority or path: %v %v %v", r.Scheme(ctx), r.Authority(ctx), r.PathWithQuery(ctx))
	}
	for _, s := range []httptypes.Scheme{httptypes.SchemeHTTP{}, httptypes.SchemeHTTPS{}, httptypes.SchemeOther{Value: "ws"}} {
		if !r.SetScheme(ctx, component.Some(s)) || r.Scheme(ctx).Val != s {
			t.Errorf("set-scheme %v: reads back %v", s, r.Scheme(ctx))
		}
	}
	if long := strings.Repeat("a", 65); r.SetScheme(ctx, component.Some[httptypes.Scheme](httptypes.SchemeOther{Value: long})) {
		t.Error("a scheme of 65 bytes was accepted")
	}
	if !r.SetScheme(ctx, component.Some[httptypes.Scheme](httptypes.SchemeOther{Value: strings.Repeat("a", 64)})) {
		t.Error("a scheme of 64 bytes was refused")
	}
	if !r.SetScheme(ctx, component.None[httptypes.Scheme]()) || r.Scheme(ctx).Some {
		t.Error("set-scheme none")
	}
	if got := schemeFrom("http"); got != (httptypes.SchemeHTTP{}) {
		t.Errorf("schemeFrom(http) = %v", got)
	}
	if got := schemeFrom("https"); got != (httptypes.SchemeHTTPS{}) {
		t.Errorf("schemeFrom(https) = %v", got)
	}
	if got := schemeFrom("ftp"); got != (httptypes.SchemeOther{Value: "ftp"}) {
		t.Errorf("schemeFrom(ftp) = %v", got)
	}

	for _, a := range []string{"example.com", "example.com:8080", "[::1]:80", "127.0.0.1", ""} {
		if !r.SetAuthority(ctx, component.Some(a)) || r.Authority(ctx).Val != a {
			t.Errorf("set-authority %q refused", a)
		}
	}
	for _, a := range []string{"user@example.com", "example.com/x", "example.com?q", "example.com#f", "exa mple.com"} {
		if r.SetAuthority(ctx, component.Some(a)) {
			t.Errorf("set-authority %q accepted", a)
		}
	}
	if !r.SetAuthority(ctx, component.None[string]()) || r.Authority(ctx).Some {
		t.Error("set-authority none")
	}

	for _, p := range []string{"/", "/a/b?x=1&y=2", "/%20", ""} {
		if !r.SetPathWithQuery(ctx, component.Some(p)) || r.PathWithQuery(ctx).Val != p {
			t.Errorf("set-path-with-query %q refused", p)
		}
	}
	for _, p := range []string{"a", "/a b", "/a#b", "http://x/"} {
		if r.SetPathWithQuery(ctx, component.Some(p)) {
			t.Errorf("set-path-with-query %q accepted", p)
		}
	}
	if !r.SetPathWithQuery(ctx, component.None[string]()) || r.PathWithQuery(ctx).Some {
		t.Error("set-path-with-query none")
	}
}

// The request sent: https by default, the path / by default, and the
// program's headers but its content-length, which is its body's.
func TestHTTPRequestBuilt(t *testing.T) {
	ctx := context.Background()
	r := newRequest("")
	r.path = component.None[string]()
	r.msg.header.h.Set("X-A", "1")
	r.msg.header.h.Set("Content-Length", "0")
	req, err := r.httpRequest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if req.URL.String() != "https://api.example.com/" || req.Method != "POST" || req.Header.Get("X-A") != "1" || req.Header.Get("Content-Length") != "" {
		t.Errorf("sent %s %s with %v", req.Method, req.URL, req.Header)
	}
	if req.Body != nil {
		t.Error("a request without a body has one")
	}
	r.scheme = component.Some[httptypes.Scheme](httptypes.SchemeHTTP{})
	r.path = component.Some("/a%2Fb?q=1")
	if req, _ = r.httpRequest(ctx); req.URL.String() != "http://api.example.com/a%2Fb?q=1" {
		t.Errorf("sent to %s", req.URL)
	}

	// No authority, or one that isn't a host, is an invalid URI.
	for _, a := range []component.Option[string]{component.None[string](), component.Some(""), component.Some("example.com:port"), component.Some("[::1")} {
		r := newRequest("/")
		r.authority = a
		if _, err := r.httpRequest(ctx); !errors.As(err, new(httptypes.ErrorCodeHTTPRequestURIInvalid)) {
			t.Errorf("authority %+v gives %v, want HTTP-request-URI-invalid", a, err)
		}
	}
	// A path that got past the setter some other way is checked again.
	r = newRequest("/")
	r.path = component.Some("not a path")
	if _, err := r.httpRequest(ctx); !errors.As(err, new(httptypes.ErrorCodeHTTPRequestURIInvalid)) {
		t.Errorf("an invalid path gives %v", err)
	}
}

// request-options: the timeouts read back as set.
func TestRequestOptions(t *testing.T) {
	ctx := context.Background()
	o := (*httpTypesImpl)(Config{}.newState()).NewRequestOptions(ctx).(*requestOptions)
	if o.ConnectTimeout(ctx).Some || o.FirstByteTimeout(ctx).Some || o.BetweenBytesTimeout(ctx).Some {
		t.Error("new options have timeouts")
	}
	if !o.SetConnectTimeout(ctx, component.Some[uint64](1)) || !o.SetFirstByteTimeout(ctx, component.Some[uint64](2)) || !o.SetBetweenBytesTimeout(ctx, component.Some[uint64](3)) {
		t.Error("a timeout was refused")
	}
	if o.ConnectTimeout(ctx).Val != 1 || o.FirstByteTimeout(ctx).Val != 2 || o.BetweenBytesTimeout(ctx).Val != 3 {
		t.Errorf("timeouts read back %v %v %v", o.ConnectTimeout(ctx), o.FirstByteTimeout(ctx), o.BetweenBytesTimeout(ctx))
	}
	o.SetConnectTimeout(ctx, component.None[uint64]())
	if o.ConnectTimeout(ctx).Some {
		t.Error("a timeout set to none is some")
	}
}

// connect-timeout and first-byte-timeout add up to one deadline for the
// response's headers; between-bytes-timeout is ignored.
func TestRequestTimeouts(t *testing.T) {
	ms := func(n int) component.Option[httptypes.Duration] {
		return component.Some[httptypes.Duration](uint64(time.Duration(n) * time.Millisecond))
	}
	// The deadline is the sum: a request that takes more than either, but
	// less than both, isn't cut off.
	started := make(chan time.Time, 1)
	waitsForCtx := doerFunc(func(r *http.Request) (*http.Response, error) {
		start := time.Now()
		<-r.Context().Done()
		started <- start
		return nil, r.Context().Err()
	})
	_, err := send(t, newRequest("/"), &requestOptions{connect: ms(30), firstByte: ms(30)}, waitsForCtx)
	if d := time.Since(<-started); d < 60*time.Millisecond {
		t.Errorf("connect 30 ms + first byte 30 ms cut the request off after %v", d)
	}
	if _, ok := httpCode(err).(httptypes.ErrorCodeConnectionTimeout); !ok {
		t.Errorf("the timeout gives %v", httpCode(err))
	}

	// A doer that ignores the cancel and responds after it: the response
	// is closed, and it's a timeout all the same.
	closed := make(chan struct{})
	late := doerFunc(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return &http.Response{StatusCode: 200, Body: closeNotifier{closed}}, nil
	})
	resp, err := send(t, newRequest("/"), &requestOptions{firstByte: ms(1)}, late)
	if resp != nil || !errors.As(err, new(httptypes.ErrorCodeConnectionTimeout)) {
		t.Errorf("a response after the timeout: %v, %v", resp, err)
	}
	<-closed

	// between-bytes-timeout alone sets no deadline.
	quick := doerFunc(func(r *http.Request) (*http.Response, error) {
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(20 * time.Millisecond):
			return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
		}
	})
	if resp, err := send(t, newRequest("/"), &requestOptions{betweenBytes: ms(1)}, quick); err != nil || resp.StatusCode != 204 {
		t.Errorf("with only between-bytes-timeout: %v, %v", resp, err)
	}
	// Huge timeouts saturate rather than wrap into the past.
	huge := component.Some[httptypes.Duration](math.MaxUint64)
	if resp, err := send(t, newRequest("/"), &requestOptions{connect: huge, firstByte: huge}, quick); err != nil || resp.StatusCode != 204 {
		t.Errorf("with the longest timeouts: %v, %v", resp, err)
	}
}

// closeNotifier is a body that says when it's closed.
type closeNotifier struct{ closed chan struct{} }

func (closeNotifier) Read([]byte) (int, error) { return 0, io.EOF }
func (c closeNotifier) Close() error           { close(c.closed); return nil }

// Without an HTTPClient every request is denied; a request or options not
// made by package wasi are an internal error or ignored.
func TestOutgoingHandlerEdges(t *testing.T) {
	ctx := context.Background()
	h := (*outgoingHandlerImpl)(Config{}.newState())
	_, err := res1(h.Handle(ctx, httptypes.NewOutgoingRequest(newRequest("/")), component.None[httptypes.RequestOptions]()))
	if !errors.As(err, new(httptypes.ErrorCodeHTTPRequestDenied)) {
		t.Errorf("a nil HTTPClient gives %v, want HTTP-request-denied", err)
	}
	called := false
	h = (*outgoingHandlerImpl)(Config{HTTPClient: doerFunc(func(*http.Request) (*http.Response, error) {
		called = true
		return nil, errors.New("no")
	})}.newState())
	_, err = res1(h.Handle(ctx, httptypes.NewOutgoingRequest(otherRequest{}), component.None[httptypes.RequestOptions]()))
	if !errors.As(err, new(httptypes.ErrorCodeInternalError)) {
		t.Errorf("a request not of wasi's gives %v", err)
	}
	r := newRequest("/")
	r.authority = component.None[string]()
	_, err = res1(h.Handle(ctx, httptypes.NewOutgoingRequest(r), component.Some(httptypes.NewRequestOptions(otherOptions{}))))
	if !errors.As(err, new(httptypes.ErrorCodeHTTPRequestURIInvalid)) {
		t.Errorf("a request without authority gives %v", err)
	}
	if called {
		t.Error("an invalid request was sent")
	}
}

type otherRequest struct{ httptypes.OutgoingRequestImpl }
type otherOptions struct{ httptypes.RequestOptionsImpl }

// A request is cancelled when the program drops its future, its response
// or the response's body, and when the call that sent it ends.
func TestRequestLifetime(t *testing.T) {
	type sent struct {
		ctx  context.Context
		body *closeTracker
	}
	newDoer := func(ch chan sent) HTTPDoer {
		return doerFunc(func(r *http.Request) (*http.Response, error) {
			b := &closeTracker{closed: make(chan struct{})}
			ch <- sent{r.Context(), b}
			return &http.Response{StatusCode: 200, Header: http.Header{"X-A": {"1"}}, Body: b, Trailer: http.Header{}}, nil
		})
	}
	start := func(ctx context.Context, doer HTTPDoer) *futureResponse {
		h := (*outgoingHandlerImpl)(Config{HTTPClient: doer}.newState())
		fut, err := res1(h.Handle(ctx, httptypes.NewOutgoingRequest(newRequest("/")), component.None[httptypes.RequestOptions]()))
		if err != nil {
			t.Fatal(err)
		}
		return fut.Impl().(*futureResponse)
	}
	ctx := context.Background()

	// The future dropped before the response: cancelled; the response,
	// when it comes, closed.
	ch := make(chan sent)
	gate := make(chan struct{})
	f := start(ctx, doerFunc(func(r *http.Request) (*http.Response, error) {
		<-gate
		return newDoer(ch).Do(r)
	}))
	if got := f.Get(ctx); got.Some {
		t.Error("get before the response is some")
	}
	f.Drop()
	close(gate)
	s := <-ch
	<-s.body.closed
	<-s.ctx.Done()

	// Dropped after it came, not taken: closed and cancelled.
	ch = make(chan sent, 1)
	f = start(ctx, newDoer(ch))
	<-f.done
	f.Drop()
	s = <-ch
	<-s.body.closed
	<-s.ctx.Done()

	// Taken, then the response dropped without its body consumed.
	f = start(ctx, newDoer(ch))
	<-f.done
	got := f.Get(ctx)
	if !got.Some || got.Val.IsErr || got.Val.Ok.IsErr {
		t.Fatalf("get = %+v", got)
	}
	if again := f.Get(ctx); !again.Some || !again.Val.IsErr {
		t.Errorf("a second get = %+v, want an error", again)
	}
	f.Drop() // taken: does nothing
	resp := got.Val.Ok.Ok.Impl().(*incomingResponse)
	if resp.Status(ctx) != 200 {
		t.Errorf("status %d", resp.Status(ctx))
	}
	hs := resp.Headers(ctx).Impl().(*fields)
	if !hs.immutable || hs.m.h.Get("X-A") != "1" || hs.m.counted != nil {
		t.Errorf("the response's headers: immutable %v, %v, counted %v", hs.immutable, hs.m.h, hs.m.counted != nil)
	}
	s = <-ch
	select {
	case <-s.ctx.Done():
		t.Fatal("the request was cancelled while its response is held")
	default:
	}
	resp.Drop()
	<-s.body.closed
	<-s.ctx.Done()

	// Its body consumed: the body, then its stream, hold the request.
	f = start(ctx, newDoer(ch))
	<-f.done
	resp = f.Get(ctx).Val.Ok.Ok.Impl().(*incomingResponse)
	ib, ok := okOf(resp.Consume(ctx))
	if !ok {
		t.Fatal("consume failed")
	}
	if _, ok := okOf(resp.Consume(ctx)); ok {
		t.Error("a second consume succeeded")
	}
	resp.Drop()
	s = <-ch
	body := ib.Impl().(*incomingBody)
	stream, ok := okOf(body.Stream(ctx))
	if !ok {
		t.Fatal("stream failed")
	}
	if _, ok := okOf(body.Stream(ctx)); ok {
		t.Error("a second stream succeeded")
	}
	body.Drop() // the stream holds it
	select {
	case <-s.ctx.Done():
		t.Fatal("the request was cancelled while its body's stream is held")
	default:
	}
	stream.Close(ctx)
	<-s.body.closed
	<-s.ctx.Done()

	// A body dropped without a stream ends the request.
	f = start(ctx, newDoer(ch))
	<-f.done
	resp = f.Get(ctx).Val.Ok.Ok.Impl().(*incomingResponse)
	ib, _ = okOf(resp.Consume(ctx))
	s = <-ch
	ib.Impl().(*incomingBody).Drop()
	<-s.body.closed
	<-s.ctx.Done()

	// The call's context ending cancels the request.
	cctx, cancel := context.WithCancel(ctx)
	f = start(cctx, newDoer(ch))
	s = <-ch
	cancel()
	<-s.ctx.Done()
	<-f.done
	f.Drop()

	// A failed request's error is the future's, and ends it.
	ended := make(chan struct{})
	f = start(ctx, doerFunc(func(r *http.Request) (*http.Response, error) {
		go func() { <-r.Context().Done(); close(ended) }()
		return nil, io.ErrUnexpectedEOF
	}))
	<-f.done
	if got := f.Get(ctx); !got.Some || !got.Val.Ok.IsErr || got.Val.Ok.Err != (httptypes.ErrorCodeHTTPResponseIncomplete{}) {
		t.Errorf("a failed request: %+v", got)
	}
	<-ended
	if !f.Subscribe(ctx).Impl().Ready(ctx) {
		t.Error("a future with its response isn't ready")
	}
}

// closeTracker is an empty body that says when it's closed.
type closeTracker struct {
	closed chan struct{}
	once   sync.Once
}

func (c *closeTracker) Read([]byte) (int, error) { return 0, io.EOF }
func (c *closeTracker) Close() error             { c.once.Do(func() { close(c.closed) }); return nil }

// An incoming body's trailers are known once it has been read to its
// end: finished before that, it has none.
func TestIncomingTrailers(t *testing.T) {
	ctx := context.Background()
	ht := (*httpTypesImpl)(Config{}.newState())
	newBody := func() (*incomingBody, *http.Response) {
		resp := &http.Response{Body: io.NopCloser(strings.NewReader("data")), Trailer: http.Header{}}
		r := &incomingResponse{resp: resp, end: func() {}}
		ib, _ := okOf(r.Consume(ctx))
		resp.Trailer.Set("X-Sum", "1") // as net/http fills them in, at the end
		return ib.Impl().(*incomingBody), resp
	}
	get := func(b *incomingBody) component.Option[httptypes.Fields] {
		t.Helper()
		ft := ht.IncomingBodyFinish(ctx, httptypes.NewIncomingBody(b)).Impl().(*futureTrailers)
		if !ft.Subscribe(ctx).Impl().Ready(ctx) {
			t.Error("future-trailers isn't ready")
		}
		got := ft.Get(ctx)
		if !got.Some || got.Val.IsErr || got.Val.Ok.IsErr {
			t.Fatalf("get = %+v", got)
		}
		if again := ft.Get(ctx); !again.Some || !again.Val.IsErr {
			t.Errorf("a second get = %+v, want an error", again)
		}
		return got.Val.Ok.Ok
	}

	b, _ := newBody()
	if tr := get(b); tr.Some {
		t.Errorf("trailers of a body not read: %v", tr.Val.Impl().(*fields).m.h)
	}
	b, _ = newBody()
	s, _ := okOf(b.Stream(ctx))
	for {
		if _, err := res1(s.Impl().BlockingRead(ctx, 100)); err != nil {
			break
		}
	}
	tr := get(b)
	if !tr.Some {
		t.Fatal("no trailers after the end")
	}
	f := tr.Val.Impl().(*fields)
	if f.m.h.Get("X-Sum") != "1" || !f.immutable || f.m.counted != nil {
		t.Errorf("trailers %v, immutable %v, counted %v", f.m.h, f.immutable, f.m.counted != nil)
	}
	s.Close(ctx)

	// A body not of wasi's has none.
	ft := ht.IncomingBodyFinish(ctx, httptypes.NewIncomingBody(otherIncomingBody{})).Impl().(*futureTrailers)
	if got := ft.Get(ctx); got.Val.Ok.Ok.Some {
		t.Error("a body not of wasi's has trailers")
	}
}

type otherIncomingBody struct{ httptypes.IncomingBodyImpl }

// outgoing-body: write once; finish of a body not of wasi's is an
// internal error.
func TestOutgoingBodyEdges(t *testing.T) {
	ctx := context.Background()
	st := Config{}.newState()
	ht := (*httpTypesImpl)(st)
	r := ht.NewOutgoingRequest(ctx, httptypes.NewFields(ht.NewFields(ctx))).(*outgoingRequest)
	ob, ok := okOf(r.Body(ctx))
	if !ok {
		t.Fatal("body failed")
	}
	if _, ok := okOf(r.Body(ctx)); ok {
		t.Error("a second body succeeded")
	}
	b := ob.Impl().(*outgoingBody)
	w, ok := okOf(b.Write(ctx))
	if !ok {
		t.Fatal("write failed")
	}
	defer w.Close(ctx)
	if _, ok := okOf(b.Write(ctx)); ok {
		t.Error("a second write succeeded")
	}
	if err := res0(ht.OutgoingBodyFinish(ctx, httptypes.NewOutgoingBody(otherOutgoingBody{}), component.None[httptypes.Fields]())); !errors.As(err, new(httptypes.ErrorCodeInternalError)) {
		t.Errorf("finish of a body not of wasi's gives %v", err)
	}
	if err := res0(ht.OutgoingBodyFinish(ctx, ob, component.Some(httptypes.NewFields(ht.NewFields(ctx))))); err != nil {
		t.Error(err)
	}
	r.Drop()
	if st.openFields.Load() != 0 || st.outgoingRequests.Load() != 0 {
		t.Errorf("%d fields and %d requests open", st.openFields.Load(), st.outgoingRequests.Load())
	}

	// A content-length that isn't a number: no body.
	r = ht.NewOutgoingRequest(ctx, httptypes.NewFields(ht.NewFields(ctx))).(*outgoingRequest)
	defer r.Drop()
	r.msg.header.h.Set("Content-Length", "ten")
	if _, ok := okOf(r.Body(ctx)); ok {
		t.Error("a body with content-length ten")
	}
}

type otherOutgoingBody struct{ httptypes.OutgoingBodyImpl }

// A request body: what the client reads, how it's attached, and what
// abandoning it or closing it does.
func TestBodyPipe(t *testing.T) {
	p := newBodyPipe(-1)
	if c := p.writable(); c != closedChan {
		t.Error("an empty body isn't writable")
	}
	p.Write([]byte("abc"))
	req := &http.Request{}
	p.attach(req)
	if req.ContentLength != -1 || req.Body != p {
		t.Errorf("an unfinished body of no declared length is sent with length %d", req.ContentLength)
	}
	p = newBodyPipe(3)
	p.attach(req)
	if req.ContentLength != 3 {
		t.Errorf("a declared body is sent with length %d", req.ContentLength)
	}
	p = newBodyPipe(-1)
	p.Write([]byte("abc"))
	p.finish(nil)
	p.attach(req)
	if req.ContentLength != 3 {
		t.Errorf("a finished body is sent with length %d", req.ContentLength)
	}
	b, err := io.ReadAll(p)
	if string(b) != "abc" || err != nil {
		t.Errorf("read %q, %v", b, err)
	}
	// Abandoned: the client reads an incomplete body.
	p = newBodyPipe(-1)
	p.Write([]byte("ab"))
	p.abort()
	b, err = io.ReadAll(p)
	if string(b) != "ab" || err != io.ErrUnexpectedEOF {
		t.Errorf("an abandoned body reads %q, %v", b, err)
	}
	if _, err := p.Write([]byte("x")); err == nil {
		t.Error("a write to an abandoned body succeeded")
	}
	// Abandoned after it was finished: whole.
	p = newBodyPipe(-1)
	p.finish(nil)
	p.abort()
	if _, err := p.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("a finished body, then abandoned, reads %v", err)
	}
	// Closed by the client: writes and check-write fail.
	p = newBodyPipe(-1)
	p.Close()
	if _, err := p.Write([]byte("x")); err != io.ErrClosedPipe {
		t.Errorf("a write after the client closed gives %v", err)
	}
	if _, err := p.checkWrite(); err != io.ErrClosedPipe {
		t.Errorf("check-write after the client closed gives %v", err)
	}
}

// What an HTTPDoer's error tells the program: an error-code in its chain
// as it is; DNS, TLS, connection, timeout and incomplete-response errors
// classified; anything else internal-error.
func TestHTTPCode(t *testing.T) {
	opErr := func(op string, err error) error { return &net.OpError{Op: op, Net: "tcp", Err: err} }
	cases := []struct {
		err  error
		want httptypes.ErrorCode
	}{
		{httptypes.ErrorCodeDestinationIPProhibited{}, httptypes.ErrorCodeDestinationIPProhibited{}},
		{fmt.Errorf("policy: %w", httptypes.ErrorCodeHTTPRequestDenied{}), httptypes.ErrorCodeHTTPRequestDenied{}},
		{&url.Error{Op: "Get", URL: "x", Err: httptypes.ErrorCodeConnectionLimitReached{}}, httptypes.ErrorCodeConnectionLimitReached{}},
		{context.DeadlineExceeded, httptypes.ErrorCodeConnectionTimeout{}},
		{&url.Error{Op: "Get", URL: "x", Err: context.DeadlineExceeded}, httptypes.ErrorCodeConnectionTimeout{}},
		{&net.DNSError{Err: "timeout", Name: "x", IsTimeout: true}, httptypes.ErrorCodeDNSTimeout{}},
		{&net.DNSError{Err: "no such host", Name: "x", IsNotFound: true}, httptypes.ErrorCodeDestinationNotFound{}},
		{&net.DNSError{Err: "server misbehaving", Name: "x"}, httptypes.ErrorCodeDNSError{Value: httptypes.DNSErrorPayload{Rcode: component.Some("server misbehaving")}}},
		{&tls.CertificateVerificationError{Err: errors.New("bad cert")}, httptypes.ErrorCodeTLSCertificateError{}},
		{tls.RecordHeaderError{Msg: "not tls"}, httptypes.ErrorCodeTLSProtocolError{}},
		{opErr("read", os.ErrDeadlineExceeded), httptypes.ErrorCodeConnectionReadTimeout{}},
		{opErr("write", os.ErrDeadlineExceeded), httptypes.ErrorCodeConnectionWriteTimeout{}},
		{opErr("dial", os.ErrDeadlineExceeded), httptypes.ErrorCodeConnectionTimeout{}},
		{opErr("dial", os.NewSyscallError("connect", testErrnoRefused)), httptypes.ErrorCodeConnectionRefused{}},
		{opErr("read", os.NewSyscallError("read", testErrnoReset)), httptypes.ErrorCodeConnectionTerminated{}},
		{opErr("dial", os.NewSyscallError("connect", testErrnoTimedOut)), httptypes.ErrorCodeConnectionTimeout{}},
		{opErr("dial", os.NewSyscallError("connect", testErrnoUnreachable)), httptypes.ErrorCodeDestinationIPUnroutable{}},
		{opErr("dial", errors.New("other")), httptypes.ErrorCodeInternalError{Value: component.Some("dial tcp: other")}},
		{timeoutError{}, httptypes.ErrorCodeConnectionTimeout{}},
		{io.ErrUnexpectedEOF, httptypes.ErrorCodeHTTPResponseIncomplete{}},
		{fmt.Errorf("body: %w", io.ErrUnexpectedEOF), httptypes.ErrorCodeHTTPResponseIncomplete{}},
		{errors.New("boom"), httptypes.ErrorCodeInternalError{Value: component.Some("boom")}},
	}
	for _, c := range cases {
		if got := httpCode(c.err); got != c.want {
			t.Errorf("httpCode(%v) = %v, want %v", c.err, got, c.want)
		}
	}
	// A real refused connection.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	if _, err := net.Dial("tcp", addr); err == nil {
		t.Skip("a closed port accepted a connection")
	} else if got := httpCode(err); got != (httptypes.ErrorCodeConnectionRefused{}) {
		t.Errorf("a refused connection: %v gives %v", err, got)
	}
}

// timeoutError is a net.Error that timed out, not a net.OpError.
type timeoutError struct{}

func (timeoutError) Error() string   { return "timed out" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return false }
