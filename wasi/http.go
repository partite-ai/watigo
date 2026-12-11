//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/partite-ai/watigo/component"
	httptypes "github.com/partite-ai/watigo/wasi/bindings/wasi/http/types"
	errorpkg "github.com/partite-ai/watigo/wasi/bindings/wasi/io/error"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/io/poll"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/io/streams"
)

// HTTPDoer sends a program's outgoing HTTP requests. It may change a
// request, or refuse it. Its error reaches the program as a wasi:http
// error-code: an httptypes.ErrorCode in its chain is passed on as
// it is, such as httptypes.ErrorCodeHTTPRequestDenied{}; other errors are
// classified (DNS, TLS, connection, timeout) or else internal-error.
type HTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

// ---------------------------------------------------------------------------
// Fields.

// forbiddenHeaders are those a program may not set: they are the
// transport's. Setting one is silently ignored. They are wasmtime's, and
// trailer and te. A request's content-length is the length of its body,
// which the program must then write; a response's is checked by Proxy
// (see validContentLength) and held to by net/http.
var forbiddenHeaders = map[string]bool{
	"host": true, "connection": true, "transfer-encoding": true, "upgrade": true,
	"trailer": true, "te": true, "keep-alive": true, "proxy-connection": true,
	"proxy-authorization": true, "proxy-authenticate": true, "http2-settings": true,
}

// withoutForbidden is h without the headers a program may not set.
func withoutForbidden(h http.Header) http.Header {
	c := make(http.Header, len(h))
	for k, vs := range h {
		if !forbiddenHeaders[strings.ToLower(k)] {
			c[k] = slices.Clone(vs)
		}
	}
	return c
}

// fieldMap is a refcounted set of headers or trailers. A map the program
// makes counts against its store's MaxOpenFields until the last of them
// lets it go. Only a mutable fields changes its map, which nothing else
// refers to: a request or response takes it from the handle, which that drops.
type fieldMap struct {
	h       http.Header
	size    int         // the bytes of h's names and values
	refs    int         // what refers to it
	counted *storeState // whose MaxOpenFields it counts against, if any

	// received is whether the program received it, a request's or
	// response's: it may hold headers the program may not set.
	received bool
}

var (
	errFieldsLimit   = errors.New("wasi: fields would hold more than Limits.HTTP.MaxFieldsBytes")
	errTooManyFields = errors.New("wasi: the program has Limits.HTTP.MaxOpenFields fields open")
)

// newFieldMap is a map of h, counted against st's MaxOpenFields (st nil:
// not counted), trapping past it.
func newFieldMap(st *storeState, h http.Header) *fieldMap {
	m := &fieldMap{h: h, size: headerSize(h)}
	if st != nil {
		if !addWithinLimit(&st.openFields, st.cfg.Limits.HTTP.MaxOpenFields) {
			panic(errTooManyFields)
		}
		m.counted = st
	}
	return m
}

// receivedFieldMap is a map of headers or trailers the program received.
// It isn't counted: their HTTP client or server limits them.
func receivedFieldMap(h http.Header) *fieldMap {
	return &fieldMap{h: h, size: headerSize(h), received: true}
}

func (m *fieldMap) ref() *fieldMap {
	m.refs++
	return m
}

// unref lets go of a reference; the last frees m's count.
func (m *fieldMap) unref() {
	if m.refs--; m.refs == 0 && m.counted != nil {
		m.counted.openFields.Add(-1)
		m.counted = nil
	}
}

// fields is a handle to a field map. Those a request or response returns
// are immutable.
type fields struct {
	m         *fieldMap
	st        *storeState // whose limits apply to it and its clones (nil: none)
	immutable bool
}

// fieldsOf is a new handle to m.
func fieldsOf(st *storeState, m *fieldMap, immutable bool) httptypes.Fields {
	return httptypes.NewFields(&fields{m: m.ref(), st: st, immutable: immutable})
}

func (f *fields) Drop() { f.m.unref() }

// grow counts n more bytes (n < 0: fewer). Past MaxFieldsBytes it traps,
// as in wasmtime: wasi:http 0.2's header-error has no case for it.
func (f *fields) grow(n int) {
	if n > 0 && f.st != nil && f.st.cfg.Limits.HTTP.MaxFieldsBytes > 0 && f.m.size+n > f.st.cfg.Limits.HTTP.MaxFieldsBytes {
		panic(errFieldsLimit)
	}
	f.m.size += n
}

// sizeOf is the bytes of field name's values in f, as they are counted.
func (f *fields) sizeOf(name string) int {
	n := 0
	for _, v := range f.m.h.Values(name) {
		n += len(name) + len(v)
	}
	return n
}

// headerSize is the bytes of h's names and values, as they are counted.
func headerSize(h http.Header) int {
	n := 0
	for k, vs := range h {
		for _, v := range vs {
			n += len(k) + len(v)
		}
	}
	return n
}

// takeFields is the map an owned fields handle gives a request, response
// or body as its headers or trailers, referred to for it; it drops the
// handle. A received map may hold headers the program may not set, so it
// gets a copy without them, counted against st.
func takeFields(ctx context.Context, st *storeState, f httptypes.Fields) *fieldMap {
	defer f.Close(ctx)
	impl, ok := f.Impl().(*fields)
	if !ok {
		return newFieldMap(nil, http.Header{}).ref()
	}
	if impl.m.received {
		return newFieldMap(st, withoutForbidden(impl.m.h)).ref()
	}
	return impl.m.ref()
}

func validName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c <= ' ' || c >= 0x7f || strings.IndexByte(`"(),/:;<=>?@[\]{}`, c) >= 0 {
			return false
		}
	}
	return true
}

// validValue is whether v is a field value: no control characters but
// tab.
func validValue(v []byte) bool {
	for _, c := range v {
		if c < ' ' && c != '\t' || c == 0x7f {
			return false
		}
	}
	return true
}

func (f *fields) check(name string, values ...[]byte) error {
	if f.immutable {
		return httptypes.HeaderErrorImmutable{}
	}
	if !validName(name) {
		return httptypes.HeaderErrorInvalidSyntax{}
	}
	for _, v := range values {
		if !validValue(v) {
			return httptypes.HeaderErrorInvalidSyntax{}
		}
	}
	return nil
}

func (f *fields) Append(ctx context.Context, name httptypes.FieldName, value httptypes.FieldValue) component.Result[struct{}, httptypes.HeaderError] {
	if err := f.check(name, value); err != nil {
		return errCase[httptypes.HeaderError](err)
	}
	if forbiddenHeaders[strings.ToLower(name)] {
		return emptyOK[httptypes.HeaderError]()
	}
	f.grow(len(name) + len(value))
	f.m.h.Add(name, string(value))
	return emptyOK[httptypes.HeaderError]()
}

func (f *fields) Set(ctx context.Context, name httptypes.FieldName, values []httptypes.FieldValue) component.Result[struct{}, httptypes.HeaderError] {
	if err := f.check(name, values...); err != nil {
		return errCase[httptypes.HeaderError](err)
	}
	if forbiddenHeaders[strings.ToLower(name)] {
		return emptyOK[httptypes.HeaderError]()
	}
	n := 0
	for _, v := range values {
		n += len(name) + len(v)
	}
	f.grow(n - f.sizeOf(name))
	f.m.h.Del(name)
	for _, v := range values {
		f.m.h.Add(name, string(v))
	}
	return emptyOK[httptypes.HeaderError]()
}

func (f *fields) Delete(ctx context.Context, name httptypes.FieldName) component.Result[struct{}, httptypes.HeaderError] {
	if f.immutable {
		return component.ResultError[struct{}, httptypes.HeaderError](httptypes.HeaderErrorImmutable{})
	}
	f.grow(-f.sizeOf(name))
	f.m.h.Del(name)
	return emptyOK[httptypes.HeaderError]()
}

func (f *fields) Get(ctx context.Context, name httptypes.FieldName) []httptypes.FieldValue {
	var vs []httptypes.FieldValue
	for _, v := range f.m.h.Values(name) {
		vs = append(vs, []byte(v))
	}
	return vs
}

func (f *fields) Has(ctx context.Context, name httptypes.FieldName) bool {
	return len(f.m.h.Values(name)) > 0
}

// Clone is mutable, so it has only the headers a program may set. A clone
// of fields the program received may hold more than the limit, as in
// wasmtime: it can't grow, but it can shrink.
func (f *fields) Clone(ctx context.Context) httptypes.Fields {
	return fieldsOf(f.st, newFieldMap(f.st, withoutForbidden(f.m.h)), false)
}

// Entries are in order of name, lower-cased as HTTP/2 has them.
func (f *fields) Entries(ctx context.Context) []struct {
	F0 httptypes.FieldName
	F1 httptypes.FieldValue
} {
	names := make([]string, 0, len(f.m.h))
	for k := range f.m.h {
		names = append(names, k)
	}
	sort.Strings(names)
	var es []struct {
		F0 httptypes.FieldName
		F1 httptypes.FieldValue
	}
	for _, k := range names {
		for _, v := range f.m.h[k] {
			es = append(es, struct {
				F0 httptypes.FieldName
				F1 httptypes.FieldValue
			}{strings.ToLower(k), []byte(v)})
		}
	}
	return es
}

// ---------------------------------------------------------------------------
// wasi:http/types' functions.

type httpTypesImpl storeState

func (w *httpTypesImpl) NewFields(ctx context.Context) httptypes.FieldsImpl {
	st := (*storeState)(w)
	return &fields{m: newFieldMap(st, http.Header{}).ref(), st: st}
}

func (w *httpTypesImpl) FieldsFromList(ctx context.Context, entries []struct {
	F0 httptypes.FieldName
	F1 httptypes.FieldValue
}) component.Result[httptypes.Fields, httptypes.HeaderError] {
	// Built uncounted, so that an Append that traps leaves nothing counted.
	st := (*storeState)(w)
	f := &fields{m: newFieldMap(nil, http.Header{}), st: st}
	for _, kv := range entries {
		if r := f.Append(ctx, kv.F0, kv.F1); r.IsErr {
			return component.ResultError[httptypes.Fields](r.Err)
		}
	}
	return component.ResultOK[httptypes.HeaderError](fieldsOf(st, newFieldMap(st, f.m.h), false))
}

// NewOutgoingRequest traps if the program has MaxOutgoingRequests
// requests open: the constructor can't fail.
func (w *httpTypesImpl) NewOutgoingRequest(ctx context.Context, headers httptypes.Fields) httptypes.OutgoingRequestImpl {
	st := (*storeState)(w)
	msg := newOutgoingMessage(ctx, st, headers, &st.outgoingRequests, st.cfg.Limits.HTTP.MaxOutgoingRequests, errTooManyRequests)
	return &outgoingRequest{w: st, msg: msg, method: http.MethodGet}
}

func (w *httpTypesImpl) NewRequestOptions(ctx context.Context) httptypes.RequestOptionsImpl {
	return &requestOptions{}
}

// NewOutgoingResponse traps if the program has MaxOutgoingResponses
// responses open: the constructor can't fail.
func (w *httpTypesImpl) NewOutgoingResponse(ctx context.Context, headers httptypes.Fields) httptypes.OutgoingResponseImpl {
	st := (*storeState)(w)
	msg := newOutgoingMessage(ctx, st, headers, &st.outgoingResponses, st.cfg.Limits.HTTP.MaxOutgoingResponses, errTooManyResponses)
	return &outgoingResponse{w: st, msg: msg, status: http.StatusOK, sink: &responseSink{}}
}

func (w *httpTypesImpl) OutgoingBodyFinish(ctx context.Context, body httptypes.OutgoingBody, trailers component.Option[httptypes.Fields]) component.Result[struct{}, httptypes.ErrorCode] {
	defer body.Close(ctx)
	// The trailers go to the body's sink, to send: no resource refers to
	// them after, so they aren't counted, but the body's request or
	// response, which holds them, is.
	var t http.Header
	if trailers.Some {
		m := takeFields(ctx, (*storeState)(w), trailers.Val)
		t = m.h
		m.unref()
	}
	b, ok := body.Impl().(*outgoingBody)
	if !ok {
		return component.ResultError[struct{}, httptypes.ErrorCode](httptypes.ErrorCodeInternalError{Value: component.Some("not a wasi outgoing-body")})
	}
	b.finished = true
	return errCase[httptypes.ErrorCode](b.sink.finish(t))
}

func (w *httpTypesImpl) IncomingBodyFinish(ctx context.Context, body httptypes.IncomingBody) httptypes.FutureTrailers {
	defer body.Close(ctx)
	var t http.Header
	if b, ok := body.Impl().(*incomingBody); ok && b.trailer != nil {
		t = b.trailer()
	}
	return httptypes.NewFutureTrailers(&futureTrailers{w: (*storeState)(w), h: t})
}

func (w *httpTypesImpl) ResponseOutparamSet(ctx context.Context, param httptypes.ResponseOutparam, response component.Result[httptypes.OutgoingResponse, httptypes.ErrorCode]) {
	defer param.Close(ctx)
	if !response.IsErr {
		// Dropped however set ends: a trap mustn't leave Go owning it,
		// and its fields counted, for good.
		defer response.Ok.Close(ctx)
	}
	p, ok := param.Impl().(*responseOutparam)
	if !ok {
		panic(errors.New("wasi: not a wasi response-outparam"))
	}
	p.set(ctx, response)
}

func (w *httpTypesImpl) HttpErrorCode(ctx context.Context, err errorpkg.Error) component.Option[httptypes.ErrorCode] {
	if e, ok := err.Impl().(*ioError); ok && e.kind == httpErr {
		return component.Some(httpCode(e.err))
	}
	return component.None[httptypes.ErrorCode]()
}

// ---------------------------------------------------------------------------
// Requests.

func methodOf(m httptypes.Method) string {
	switch m := m.(type) {
	case httptypes.MethodGet:
		return http.MethodGet
	case httptypes.MethodHead:
		return http.MethodHead
	case httptypes.MethodPost:
		return http.MethodPost
	case httptypes.MethodPut:
		return http.MethodPut
	case httptypes.MethodDelete:
		return http.MethodDelete
	case httptypes.MethodConnect:
		return http.MethodConnect
	case httptypes.MethodOptions:
		return http.MethodOptions
	case httptypes.MethodTrace:
		return http.MethodTrace
	case httptypes.MethodPatch:
		return http.MethodPatch
	case httptypes.MethodOther:
		return m.Value
	}
	return ""
}

func methodFrom(s string) httptypes.Method {
	switch s {
	case http.MethodGet, "":
		return httptypes.MethodGet{}
	case http.MethodHead:
		return httptypes.MethodHead{}
	case http.MethodPost:
		return httptypes.MethodPost{}
	case http.MethodPut:
		return httptypes.MethodPut{}
	case http.MethodDelete:
		return httptypes.MethodDelete{}
	case http.MethodConnect:
		return httptypes.MethodConnect{}
	case http.MethodOptions:
		return httptypes.MethodOptions{}
	case http.MethodTrace:
		return httptypes.MethodTrace{}
	case http.MethodPatch:
		return httptypes.MethodPatch{}
	}
	return httptypes.MethodOther{Value: s}
}

func schemeOf(s httptypes.Scheme) string {
	switch s := s.(type) {
	case httptypes.SchemeHTTP:
		return "http"
	case httptypes.SchemeHTTPS:
		return "https"
	case httptypes.SchemeOther:
		return s.Value
	}
	return ""
}

func schemeFrom(s string) httptypes.Scheme {
	switch s {
	case "http":
		return httptypes.SchemeHTTP{}
	case "https":
		return httptypes.SchemeHTTPS{}
	}
	return httptypes.SchemeOther{Value: s}
}

// outgoingRequest is a request the program builds, to send.
type outgoingRequest struct {
	w         *storeState
	method    string
	scheme    component.Option[httptypes.Scheme]
	authority component.Option[string]
	path      component.Option[string]
	msg       *outgoingMessage
	body      *bodyPipe
}

// Drop lets go of r's message: it was sent (outgoing-handler consumes it)
// or the program dropped it.
func (r *outgoingRequest) Drop() { r.msg.unref() }

var (
	errTooManyRequests  = errors.New("wasi: the program has Limits.HTTP.MaxOutgoingRequests requests open")
	errTooManyResponses = errors.New("wasi: the program has Limits.HTTP.MaxOutgoingResponses responses open")
)

// outgoingMessage is an outgoing request or response the program builds,
// apart from the resources that refer to it: the outgoing-request or
// -response, and its outgoing-body, which may outlive it and buffers. It
// counts against MaxOutgoingRequests or MaxOutgoingResponses, and its
// headers against MaxOpenFields, until both are gone.
type outgoingMessage struct {
	header  *fieldMap
	refs    int
	counted *atomic.Int64 // the count it's one of
}

// newOutgoingMessage is a message with headers' map, counted in *count,
// and referred to once, for its request or response. Past limit it traps
// with errTooMany: the constructors can't fail.
func newOutgoingMessage(ctx context.Context, st *storeState, headers httptypes.Fields, count *atomic.Int64, limit int, errTooMany error) *outgoingMessage {
	header := takeFields(ctx, st, headers) // first: it drops headers
	if !addWithinLimit(count, limit) {
		header.unref()
		panic(errTooMany)
	}
	return &outgoingMessage{header: header, refs: 1, counted: count}
}

func (m *outgoingMessage) ref() *outgoingMessage {
	m.refs++
	return m
}

// unref lets go of a reference; the last lets go of m's count and headers.
func (m *outgoingMessage) unref() {
	if m.refs--; m.refs == 0 {
		m.counted.Add(-1)
		m.header.unref()
		m.header = nil
	}
}

func (r *outgoingRequest) Method(ctx context.Context) httptypes.Method { return methodFrom(r.method) }

func (r *outgoingRequest) SetMethod(ctx context.Context, m httptypes.Method) bool {
	s := methodOf(m)
	if !validName(s) {
		return false
	}
	r.method = s
	return true
}

func (r *outgoingRequest) Scheme(ctx context.Context) component.Option[httptypes.Scheme] {
	return r.scheme
}

func (r *outgoingRequest) SetScheme(ctx context.Context, s component.Option[httptypes.Scheme]) bool {
	if s.Some && !validScheme(schemeOf(s.Val)) {
		return false
	}
	r.scheme = s
	return true
}

// validScheme is whether s is a URI scheme (RFC 3986): a letter, then
// letters, digits, "+", "-" and ".". As in wasmtime, which takes what the
// http crate does, at most 64 bytes.
func validScheme(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i, c := range []byte(s) {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z':
		case i > 0 && ('0' <= c && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return false
		}
	}
	return true
}

func (r *outgoingRequest) Authority(ctx context.Context) component.Option[string] { return r.authority }

func (r *outgoingRequest) SetAuthority(ctx context.Context, a component.Option[string]) bool {
	if a.Some && strings.ContainsAny(a.Val, "/?#@ ") {
		return false
	}
	r.authority = a
	return true
}

func (r *outgoingRequest) PathWithQuery(ctx context.Context) component.Option[string] { return r.path }

func (r *outgoingRequest) SetPathWithQuery(ctx context.Context, p component.Option[string]) bool {
	if p.Some && p.Val != "" {
		if _, err := pathOf(p.Val); err != nil {
			return false
		}
	}
	r.path = p
	return true
}

// pathOf parses p, a path with a query. It is only that: it can't change
// the request's host.
func pathOf(p string) (*url.URL, error) {
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "# ") {
		return nil, errors.New("not a path")
	}
	return url.ParseRequestURI(p)
}

func (r *outgoingRequest) Headers(ctx context.Context) httptypes.Fields {
	return fieldsOf(r.w, r.msg.header, true)
}

// Body fails if it was taken already.
func (r *outgoingRequest) Body(ctx context.Context) component.Result[httptypes.OutgoingBody, struct{}] {
	if r.body != nil {
		return component.ResultError[httptypes.OutgoingBody](struct{}{})
	}
	length := int64(-1)
	if v := r.msg.header.h.Get("Content-Length"); v != "" {
		n, err := strconv.ParseUint(v, 10, 63)
		if err != nil {
			return component.ResultError[httptypes.OutgoingBody](struct{}{})
		}
		length = int64(n)
	}
	r.body = newBodyPipe(length)
	return component.ResultOK[struct{}](httptypes.NewOutgoingBody(&outgoingBody{sink: r.body, msg: r.msg.ref()}))
}

// httpRequest is r, to send.
func (r *outgoingRequest) httpRequest(ctx context.Context) (*http.Request, error) {
	if !r.authority.Some || r.authority.Val == "" {
		return nil, httptypes.ErrorCodeHTTPRequestURIInvalid{}
	}
	scheme := "https"
	if r.scheme.Some {
		scheme = schemeOf(r.scheme.Val)
	}
	u := &url.URL{Scheme: scheme, Host: r.authority.Val, Path: "/"}
	if r.path.Some && r.path.Val != "" {
		pu, err := pathOf(r.path.Val)
		if err != nil {
			return nil, httptypes.ErrorCodeHTTPRequestURIInvalid{}
		}
		u.Path, u.RawPath, u.RawQuery = pu.Path, pu.RawPath, pu.RawQuery
	}
	req, err := http.NewRequestWithContext(ctx, r.method, u.String(), nil)
	if err != nil {
		// set-method took only a token, so the URL is what's invalid: an
		// authority that isn't a host, such as one with a port that isn't
		// a number.
		return nil, httptypes.ErrorCodeHTTPRequestURIInvalid{}
	}
	if req.URL.Scheme != u.Scheme || req.URL.Host != u.Host {
		// The parts set apart must not read differently put together.
		return nil, httptypes.ErrorCodeHTTPRequestURIInvalid{}
	}
	req.Header = r.msg.header.h.Clone()
	req.Header.Del("Content-Length")
	if r.body != nil {
		r.body.attach(req)
	}
	return req, nil
}

type requestOptions struct {
	connect, firstByte, betweenBytes component.Option[httptypes.Duration]
}

func (o *requestOptions) ConnectTimeout(ctx context.Context) component.Option[httptypes.Duration] {
	return o.connect
}
func (o *requestOptions) FirstByteTimeout(ctx context.Context) component.Option[httptypes.Duration] {
	return o.firstByte
}
func (o *requestOptions) BetweenBytesTimeout(ctx context.Context) component.Option[httptypes.Duration] {
	return o.betweenBytes
}
func (o *requestOptions) SetConnectTimeout(ctx context.Context, d component.Option[httptypes.Duration]) bool {
	o.connect = d
	return true
}
func (o *requestOptions) SetFirstByteTimeout(ctx context.Context, d component.Option[httptypes.Duration]) bool {
	o.firstByte = d
	return true
}
func (o *requestOptions) SetBetweenBytesTimeout(ctx context.Context, d component.Option[httptypes.Duration]) bool {
	o.betweenBytes = d
	return true
}

// ---------------------------------------------------------------------------
// Outgoing bodies.

// bodySink is where an outgoing body goes.
type bodySink interface {
	io.Writer
	finish(trailers http.Header) error
	abort()
}

// outgoingBody is a request's or response's body, which the program
// writes.
type outgoingBody struct {
	sink     bodySink
	msg      *outgoingMessage // its request's or response's
	written  bool
	finished bool
}

func (b *outgoingBody) Write(ctx context.Context) component.Result[streams.OutputStream, struct{}] {
	if b.written {
		return component.ResultError[streams.OutputStream](struct{}{})
	}
	b.written = true
	return component.ResultOK[struct{}](streams.NewOutputStream(&writerStream{w: b.sink, kind: httpErr}))
}

// Drop without finish: the body is incomplete.
func (b *outgoingBody) Drop() {
	if !b.finished {
		b.sink.abort()
	}
	b.msg.unref()
}

// pipeLimit bounds what an outgoing body buffers: a request's until the
// HTTP client reads it, and a response's until the response is set. Past
// it, check-write permits nothing, and the stream isn't ready, until the
// body is read: as in wasmtime, whose bodies buffer two chunks of up to
// 1MiB each. A program that writes more before sending a request, or
// before setting a response, waits until its call's context ends.
const pipeLimit = 1 << 20

// bodyPipe is a request body: the program writes it, the HTTP client
// reads it.
type bodyPipe struct {
	mu      sync.Mutex
	cond    sync.Cond
	buf     []byte
	done    bool          // the program finished it
	err     error         // the program abandoned it
	reading bool          // the client is reading
	rclosed bool          // the client is done with it
	wake    chan struct{} // closed when there's room again

	length   int64 // the content-length the program declared, or -1
	written  int64
	trailers http.Header
}

// newBodyPipe is a body of length bytes, or of any length if it's -1.
func newBodyPipe(length int64) *bodyPipe {
	p := &bodyPipe{length: length}
	p.cond.L = &p.mu
	return p
}

func (p *bodyPipe) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.full() && p.err == nil {
		p.cond.Wait()
	}
	switch {
	case p.rclosed:
		return 0, io.ErrClosedPipe
	case p.err != nil:
		return 0, p.err
	}
	if p.length >= 0 && p.written+int64(len(b)) > p.length {
		return 0, httptypes.ErrorCodeHTTPRequestBodySize{Value: component.Some(uint64(p.written + int64(len(b))))}
	}
	p.buf = append(p.buf, b...)
	p.written += int64(len(b))
	p.cond.Broadcast()
	return len(b), nil
}

func (p *bodyPipe) Read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reading = true
	for len(p.buf) == 0 && !p.done && p.err == nil && !p.rclosed {
		p.cond.Wait()
	}
	if p.rclosed {
		return 0, io.ErrClosedPipe
	}
	if len(p.buf) > 0 {
		n := copy(b, p.buf)
		p.buf = p.buf[n:]
		p.cond.Broadcast()
		p.wakeWriter()
		return n, nil
	}
	if p.err != nil {
		return 0, p.err
	}
	return 0, io.EOF
}

func (p *bodyPipe) Close() error {
	p.mu.Lock()
	p.rclosed = true
	p.cond.Broadcast()
	p.wakeWriter()
	p.mu.Unlock()
	return nil
}

func (p *bodyPipe) wakeWriter() {
	if p.wake != nil {
		close(p.wake)
		p.wake = nil
	}
}

// full is whether the program must wait to write (pipeLimit), until the
// client reads.
func (p *bodyPipe) full() bool { return !p.rclosed && len(p.buf) >= pipeLimit }

func (p *bodyPipe) checkWrite() (uint64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rclosed {
		return 0, io.ErrClosedPipe
	}
	return uint64(max(pipeLimit-len(p.buf), 0)), nil
}

func (p *bodyPipe) writable() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.full() || p.err != nil {
		return closedChan
	}
	if p.wake == nil {
		p.wake = make(chan struct{})
	}
	return p.wake
}

// finish ends the body. If the request isn't sent yet, its trailers go
// with it; once it is, it's too late to declare them, and they're
// dropped.
func (p *bodyPipe) finish(trailers http.Header) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.length >= 0 && p.written != p.length {
		p.err = httptypes.ErrorCodeHTTPRequestBodySize{Value: component.Some(uint64(p.written))}
		p.cond.Broadcast()
		return p.err
	}
	p.done = true
	p.trailers = trailers
	p.cond.Broadcast()
	return nil
}

// attach makes p req's body, when it's sent. A body finished before then
// is sent whole: with its length, or as none if it's empty, and with its
// trailers. Else its length is the content-length the program declared,
// if any.
func (p *bodyPipe) attach(req *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.done && len(p.trailers) > 0:
		req.Trailer = p.trailers
		req.ContentLength = -1
	case p.done && len(p.buf) == 0:
		req.Body, req.ContentLength = http.NoBody, 0
		return
	case p.done:
		req.ContentLength = int64(len(p.buf))
	case p.length >= 0:
		req.ContentLength = p.length
	default:
		req.ContentLength = -1
	}
	req.Body = p
}

func (p *bodyPipe) abort() {
	p.mu.Lock()
	if !p.done {
		p.err = io.ErrUnexpectedEOF
	}
	p.cond.Broadcast()
	p.mu.Unlock()
}

// ---------------------------------------------------------------------------
// Sending: wasi:http/outgoing-handler.

type outgoingHandlerImpl storeState

func (w *outgoingHandlerImpl) Handle(ctx context.Context, request httptypes.OutgoingRequest, options component.Option[httptypes.RequestOptions]) component.Result[httptypes.FutureIncomingResponse, httptypes.ErrorCode] {
	defer request.Close(ctx)
	r, ok := request.Impl().(*outgoingRequest)
	if !ok {
		return component.ResultError[httptypes.FutureIncomingResponse, httptypes.ErrorCode](httptypes.ErrorCodeInternalError{Value: component.Some("not a wasi outgoing-request")})
	}
	var timeout time.Duration // until the response's headers
	if options.Some {
		defer options.Val.Close(ctx)
		if o, ok := options.Val.Impl().(*requestOptions); ok {
			for _, d := range []component.Option[httptypes.Duration]{o.connect, o.firstByte} {
				if d.Some {
					timeout += min(duration(d.Val), math.MaxInt64-timeout)
				}
			}
		}
	}
	if w.cfg.HTTPClient == nil {
		return component.ResultError[httptypes.FutureIncomingResponse, httptypes.ErrorCode](httptypes.ErrorCodeHTTPRequestDenied{})
	}
	// The request lives as long as the call that made it, or until the
	// program drops it: the response, or its body, ends it (end).
	ctx, end := context.WithCancel(ctx)
	req, err := r.httpRequest(ctx)
	if err != nil {
		end()
		return component.ResultError[httptypes.FutureIncomingResponse, httptypes.ErrorCode](errOf[httptypes.ErrorCode](err))
	}
	f := &futureResponse{w: (*storeState)(w), done: make(chan struct{}), end: end}
	client := w.cfg.HTTPClient
	go func() {
		var t *time.Timer
		if timeout > 0 {
			t = time.AfterFunc(timeout, end)
		}
		resp, err := client.Do(req)
		if t != nil && !t.Stop() {
			// The timeout cancelled the request, whatever Do made of it.
			if err == nil {
				resp.Body.Close()
				resp = nil
			}
			err = httptypes.ErrorCodeConnectionTimeout{}
		}
		f.mu.Lock()
		f.resp, f.err = resp, err
		close(f.done) // locked, so that Drop sees it done or sets dropped
		dropped := f.dropped
		f.mu.Unlock()
		if dropped {
			f.discard()
		}
	}()
	return component.ResultOK[httptypes.ErrorCode](httptypes.NewFutureIncomingResponse(f))
}

// futureResponse is a response on its way.
type futureResponse struct {
	w    *storeState
	done chan struct{}
	end  func() // ends the request: cancels it

	mu      sync.Mutex
	resp    *http.Response
	err     error
	taken   bool
	dropped bool
}

func (f *futureResponse) Subscribe(ctx context.Context) poll.Pollable { return donePollable(f.done) }

func (f *futureResponse) Get(ctx context.Context) component.Option[component.Result[component.Result[httptypes.IncomingResponse, httptypes.ErrorCode], struct{}]] {
	type inner = component.Result[httptypes.IncomingResponse, httptypes.ErrorCode]
	type outer = component.Result[inner, struct{}]
	select {
	case <-f.done:
	default:
		return component.None[outer]()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.taken {
		return component.Some(outer{IsErr: true})
	}
	f.taken = true
	if f.err != nil {
		f.end()
		return component.Some(outer{Ok: inner{IsErr: true, Err: httpCode(f.err)}})
	}
	resp := &incomingResponse{w: f.w, resp: f.resp, end: f.end}
	return component.Some(outer{Ok: inner{Ok: httptypes.NewIncomingResponse(resp)}})
}

// Drop before the response is taken abandons it.
func (f *futureResponse) Drop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.taken {
		return
	}
	f.dropped = true
	select {
	case <-f.done:
		f.discard()
	default:
		f.end()
	}
}

func (f *futureResponse) discard() {
	if f.resp != nil {
		f.resp.Body.Close()
	}
	f.end()
}

// incomingResponse is a response the program receives.
type incomingResponse struct {
	w        *storeState
	resp     *http.Response
	end      func() // as futureResponse's
	consumed bool
}

func (r *incomingResponse) Status(ctx context.Context) httptypes.StatusCode {
	return uint16(r.resp.StatusCode)
}
func (r *incomingResponse) Headers(ctx context.Context) httptypes.Fields {
	return fieldsOf(r.w, receivedFieldMap(r.resp.Header), true)
}

func (r *incomingResponse) Consume(ctx context.Context) component.Result[httptypes.IncomingBody, struct{}] {
	if r.consumed {
		return component.ResultError[httptypes.IncomingBody](struct{}{})
	}
	r.consumed = true
	resp, end := r.resp, r.end
	body := &trailerReader{r: resp.Body, src: func() http.Header { return resp.Trailer }}
	return component.ResultOK[struct{}](httptypes.NewIncomingBody(&incomingBody{
		body:    body,
		close:   func() { resp.Body.Close(); end() },
		trailer: body.trailers,
	}))
}

func (r *incomingResponse) Drop() {
	if !r.consumed {
		r.resp.Body.Close()
		r.end()
	}
}

// incomingBody is a request's or response's body, which the program
// reads. Its stream closes it; without one, dropping it does.
type incomingBody struct {
	body     io.Reader
	close    func()
	trailer  func() http.Header
	streamed bool
}

func (b *incomingBody) Stream(ctx context.Context) component.Result[streams.InputStream, struct{}] {
	if b.streamed {
		return component.ResultError[streams.InputStream](struct{}{})
	}
	b.streamed = true
	return component.ResultOK[struct{}](streams.NewInputStream(newReaderStream(b.body, closerFunc(b.close), httpErr)))
}

func (b *incomingBody) Drop() {
	if !b.streamed && b.close != nil {
		b.close()
	}
}

// trailerReader reads a body and, at its end, copies the trailers that
// net/http has just filled in, on the goroutine that read the end, which may
// be a background read's. The program gets the copy: net/http writes the
// trailers map while a read is in progress.
type trailerReader struct {
	r   io.Reader
	src func() http.Header // the trailers, complete at the end of r

	mu sync.Mutex
	h  http.Header
}

func (t *trailerReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err == io.EOF {
		h := t.src().Clone()
		t.mu.Lock()
		t.h = h
		t.mu.Unlock()
	}
	return n, err
}

// trailers is a copy of the trailers, once the body has been read to its
// end; nil before.
func (t *trailerReader) trailers() http.Header {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.h
}

type closerFunc func()

func (f closerFunc) Close() error {
	if f != nil {
		f()
	}
	return nil
}

// futureTrailers are a body's trailers, which are known once it's been
// read to its end: none if it hadn't been when it was finished.
type futureTrailers struct {
	w     *storeState
	h     http.Header
	taken bool
}

func (f *futureTrailers) Subscribe(ctx context.Context) poll.Pollable { return readyPollable() }

func (f *futureTrailers) Get(ctx context.Context) component.Option[component.Result[component.Result[component.Option[httptypes.Fields], httptypes.ErrorCode], struct{}]] {
	type inner = component.Result[component.Option[httptypes.Fields], httptypes.ErrorCode]
	type outer = component.Result[inner, struct{}]
	if f.taken {
		return component.Some(outer{IsErr: true})
	}
	f.taken = true
	var t component.Option[httptypes.Fields]
	if len(f.h) > 0 {
		t = component.Some(fieldsOf(f.w, receivedFieldMap(f.h), true))
	}
	return component.Some(outer{Ok: inner{Ok: t}})
}

// httpCode classifies err as a wasi:http error-code.
func httpCode(err error) httptypes.ErrorCode {
	var code httptypes.ErrorCode
	if errors.As(err, &code) {
		return code
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return httptypes.ErrorCodeConnectionTimeout{}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		switch {
		case dnsErr.IsTimeout:
			return httptypes.ErrorCodeDNSTimeout{}
		case dnsErr.IsNotFound:
			return httptypes.ErrorCodeDestinationNotFound{}
		}
		return httptypes.ErrorCodeDNSError{Value: httptypes.DNSErrorPayload{Rcode: component.Some(dnsErr.Err)}}
	}
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return httptypes.ErrorCodeTLSCertificateError{}
	}
	var recordErr tls.RecordHeaderError
	if errors.As(err, &recordErr) {
		return httptypes.ErrorCodeTLSProtocolError{}
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if opErr.Timeout() {
			switch opErr.Op {
			case "read":
				return httptypes.ErrorCodeConnectionReadTimeout{}
			case "write":
				return httptypes.ErrorCodeConnectionWriteTimeout{}
			}
			return httptypes.ErrorCodeConnectionTimeout{}
		}
		var errno syscall.Errno
		if errors.As(opErr.Err, &errno) {
			switch {
			case slices.Contains(errsRefused, errno):
				return httptypes.ErrorCodeConnectionRefused{}
			case slices.Contains(errsTerminated, errno):
				return httptypes.ErrorCodeConnectionTerminated{}
			case slices.Contains(errsTimedOut, errno):
				return httptypes.ErrorCodeConnectionTimeout{}
			case slices.Contains(errsUnroutable, errno):
				return httptypes.ErrorCodeDestinationIPUnroutable{}
			}
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return httptypes.ErrorCodeConnectionTimeout{}
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return httptypes.ErrorCodeHTTPResponseIncomplete{}
	}
	return httptypes.ErrorCodeInternalError{Value: component.Some(err.Error())}
}
