package wasi

import (
	"context"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	fstypes "github.com/partite-ai/watigo/wasi/bindings/wasi/filesystem/types"
	httptypes "github.com/partite-ai/watigo/wasi/bindings/wasi/http/types"
)

// A program that finishes a body while a background read of it is in
// progress gets the trailers as they were then (a copy), not net/http's
// map, which the read writes when it reaches the end: reading that map
// while it did crashed the process (concurrent map read and map write).
func TestTrailersAreCopied(t *testing.T) {
	keys := []string{"X-A", "X-B", "X-C", "X-D"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Trailer", "X-A, X-B, X-C, X-D")
		w.Write([]byte("hello"))
		w.(http.Flusher).Flush()
		time.Sleep(100 * time.Millisecond)
		for _, k := range keys {
			w.Header().Set(k, "v")
		}
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	r := &incomingResponse{resp: resp, end: func() {}}
	ib, ok := okOf(r.Consume(ctx))
	if !ok {
		t.Fatal("consume failed")
	}
	body := ib.Impl().(*incomingBody)
	rs := newReaderStream(body.body, closerFunc(body.close), httpErr)
	if _, err := res1(rs.BlockingRead(ctx, 100)); err != nil {
		t.Fatal(err)
	}
	rs.Read(ctx, 100) // starts a background read, which reaches the trailers
	// finish, then read the trailers while the background read goes on.
	f := &fields{m: receivedFieldMap(body.trailer()).ref(), immutable: true}
	for deadline := time.Now().Add(300 * time.Millisecond); time.Now().Before(deadline); {
		f.Entries(ctx)
	}
	rs.Drop()
	// Read to the end, the trailers are complete.
	if got := body.trailer(); len(got) != len(keys) {
		t.Errorf("trailers after the end: %v", got)
	}
}

// Headers a program may not set stay out of a request even through a
// response's immutable headers, which it may pass on.
func TestForbiddenHeadersFromImmutableFields(t *testing.T) {
	h := http.Header{}
	for _, k := range []string{"Connection", "Upgrade", "Keep-Alive", "Proxy-Connection", "Te",
		"Proxy-Authorization", "Proxy-Authenticate", "Http2-Settings", "X-Ok"} {
		h.Set(k, "v")
	}
	ctx := context.Background()
	w := (*httpTypesImpl)(Config{}.newState())
	r := w.NewOutgoingRequest(ctx, fieldsOf(nil, receivedFieldMap(h), true)).(*outgoingRequest)
	if len(r.msg.header.h) != 1 || r.msg.header.h.Get("X-Ok") != "v" {
		t.Fatalf("request headers %v, want only X-Ok", r.msg.header.h)
	}
}

// An outparam the program kept from a request that has been handled can't
// be set later, in another request: its ResponseWriter is done with.
func TestStaleOutparam(t *testing.T) {
	rec := httptest.NewRecorder()
	out := &responseOutparam{w: rec}
	out.end() // Handle returned without a response
	resp := &outgoingResponse{status: 200, msg: testMessage(new(atomic.Int64)), sink: &responseSink{}}
	defer func() {
		if recover() == nil {
			t.Error("setting a stale outparam didn't fail")
		}
		if rec.Code != http.StatusOK || rec.Body.Len() != 0 || out.done {
			t.Errorf("stale outparam wrote a response: %d %q", rec.Code, rec.Body)
		}
	}()
	out.set(context.Background(), component.Result[httptypes.OutgoingResponse, httptypes.ErrorCode]{Ok: httptypes.NewOutgoingResponse(resp)})
}

// Each store counts its own programs' holdings, though one option gave
// them both WASI: one store at a limit leaves another its own.
func TestLimitsPerStore(t *testing.T) {
	ctx := context.Background()
	e, err := watigo.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	cfg := Config{Limits: Limits{HTTP: HTTPLimits{MaxOpenFields: 1}}}
	opt := WithConfig(cfg) // reused: each store's WASI is its own all the same
	a, b := watigo.NewStore(e, opt), watigo.NewStore(e, opt)
	defer a.Close()
	defer b.Close()
	if storeStateOf(a) != storeStateOf(a) || storeStateOf(a) == storeStateOf(b) {
		t.Fatal("a store's state isn't its own")
	}
	(*httpTypesImpl)(storeStateOf(a)).NewFields(ctx)
	if p := trapOf(func() { (*httpTypesImpl)(storeStateOf(a)).NewFields(ctx) }); p != errTooManyFields {
		t.Fatalf("store a's second fields trapped with %v, want the limit", p)
	}
	if p := trapOf(func() { (*httpTypesImpl)(storeStateOf(b)).NewFields(ctx) }); p != nil {
		t.Fatalf("store b's first fields trapped with %v", p)
	}
}

// A program can't hold more than Limits.Files.MaxOpen open: opening one more fails
// with quota, and closing one makes room. get-directories, which can't
// fail, traps if it must open a preopen past the limit.
func TestMaxOpenFiles(t *testing.T) {
	ctx := context.Background()
	if n := (Config{}.newState()).cfg.Limits.Files.MaxOpen; n != DefaultMaxOpenFiles {
		t.Errorf("Limits.Files.MaxOpen defaults to %d", n)
	}
	dir := t.TempDir()
	for _, n := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	w := Config{Preopens: []Preopen{{Path: "/", FS: os.DirFS(dir)}}, Limits: Limits{Files: FileLimits{MaxOpen: 2}}}.newState()
	root := (*preopensImpl)(w).GetDirectories(ctx)[0].F0.Impl().(*descriptor)
	a := open(t, root, "a", 0, fstypes.DescriptorFlagsRead)
	if _, err := res1(root.OpenAt(ctx, 0, "b", 0, fstypes.DescriptorFlagsRead)); err != fstypes.ErrorCodeQuota {
		t.Fatalf("third open = %v, want quota", err)
	}
	a.Drop()
	sub := open(t, root, ".", fstypes.OpenFlagsDirectory, fstypes.DescriptorFlagsRead)
	t.Cleanup(sub.Drop)
	root.Drop() // the preopen is closed
	b := open(t, sub, "b", 0, fstypes.DescriptorFlagsRead)
	t.Cleanup(b.Drop)
	defer func() {
		if recover() == nil {
			t.Error("get-directories past the limit didn't fail")
		}
		if n := w.openFiles.Load(); n != 2 {
			t.Errorf("%d files counted open, want 2", n)
		}
	}()
	(*preopensImpl)(w).GetDirectories(ctx)
}

// openCounter is an FS that counts its Opens.
type openCounter struct {
	fs.FS
	opens *int
}

func (c openCounter) Open(name string) (fs.File, error) {
	*c.opens++
	return c.FS.Open(name)
}

// get-directories opens each preopen once, however often it's called, and
// closes it when the program has dropped every descriptor for it.
func TestGetDirectoriesShares(t *testing.T) {
	ctx := context.Background()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	opens := 0
	w := Config{Preopens: []Preopen{{Path: "/", FS: openCounter{RootFS(root), &opens}}}}.newState()
	var ds []*descriptor
	for range 1000 {
		ds = append(ds, (*preopensImpl)(w).GetDirectories(ctx)[0].F0.Impl().(*descriptor))
	}
	if opens != 1 || w.openFiles.Load() != 1 {
		t.Fatalf("1000 calls opened the preopen %d times; %d files counted open", opens, w.openFiles.Load())
	}
	for _, d := range ds {
		d.Drop()
	}
	if w.openFiles.Load() != 0 || w.preopens[0].file.refs.Load() != 0 {
		t.Fatalf("the preopen is still open after its descriptors were dropped")
	}
	d := (*preopensImpl)(w).GetDirectories(ctx)[0].F0.Impl().(*descriptor)
	t.Cleanup(d.Drop)
	if opens != 2 {
		t.Errorf("get-directories after the last was dropped opened %d times in all, want 2", opens)
	}
}

// Each of a program's fields holds at most MaxFieldsBytes: adding more
// traps. Clones of received fields may start past it, but can't grow.
func TestMaxFieldsBytes(t *testing.T) {
	ctx := context.Background()
	w := Config{Limits: Limits{HTTP: HTTPLimits{MaxFieldsBytes: 100}}}.newState()
	ht := (*httpTypesImpl)(w)
	v := func(n int) []byte { return []byte(strings.Repeat("v", n)) }
	traps := func(what string, f func()) {
		t.Helper()
		if p := trapOf(f); p != errFieldsLimit {
			t.Errorf("%s: trapped with %v, want the limit", what, p)
		}
	}

	f := ht.NewFields(ctx).(*fields)
	if err := res0(f.Append(ctx, "a", v(59))); err != nil { // 60 bytes
		t.Fatal(err)
	}
	traps("append past the limit", func() { f.Append(ctx, "b", v(40)) })
	if f.m.size != 60 || f.m.h.Get("b") != "" {
		t.Fatalf("a trapped append changed the fields: %d bytes", f.m.size)
	}
	// Each fields has its own limit.
	g := ht.NewFields(ctx).(*fields)
	if err := res0(g.Append(ctx, "a", v(99))); err != nil {
		t.Fatalf("a second fields: %v", err)
	}
	// Set replaces: a's bytes count once.
	if err := res0(f.Set(ctx, "a", [][]byte{v(99)})); err != nil {
		t.Fatalf("set in place: %v", err)
	}
	traps("set past the limit", func() { f.Set(ctx, "a", [][]byte{v(99), v(1)}) })
	if err := res0(f.Delete(ctx, "a")); err != nil || f.m.size != 0 {
		t.Fatalf("delete: %v, %d bytes left", err, f.m.size)
	}
	traps("from-list past the limit", func() {
		ht.FieldsFromList(ctx, []struct {
			F0 httptypes.FieldName
			F1 httptypes.FieldValue
		}{{"a", v(59)}, {"b", v(59)}})
	})

	// A clone of received fields keeps their headers, and the limit.
	received := fieldsOf(w, receivedFieldMap(http.Header{"X-A": {string(v(997))}}), true) // 1000 bytes
	c := received.Impl().Clone(ctx).Impl().(*fields)
	if c.m.size != 1000 {
		t.Fatalf("clone of received fields: %d bytes, want 1000", c.m.size)
	}
	traps("append to a clone past the limit", func() { c.Append(ctx, "b", nil) })
	if err := res0(c.Delete(ctx, "X-A")); err != nil {
		t.Fatal(err)
	}
	if err := res0(c.Append(ctx, "b", v(99))); err != nil {
		t.Fatalf("append to the clone once it's emptied: %v", err)
	}
	// So does a clone of a request's headers.
	r := ht.NewOutgoingRequest(ctx, httptypes.NewFields(g)).(*outgoingRequest)
	rc := r.Headers(ctx).Impl().Clone(ctx).Impl().(*fields)
	traps("append to a clone of a request's headers", func() { rc.Append(ctx, "b", nil) })
}

// A program holds at most MaxOpenFields field maps: each counts once,
// until nothing refers to it: no fields handle, and no request or response
// whose headers it is.
func TestMaxOpenFields(t *testing.T) {
	ctx := context.Background()
	w := Config{Limits: Limits{HTTP: HTTPLimits{MaxOpenFields: 3, MaxFieldsBytes: 100}}}.newState()
	ht := (*httpTypesImpl)(w)
	open := func(want int64, when string) {
		t.Helper()
		if n := w.openFields.Load(); n != want {
			t.Errorf("%s: %d fields open, want %d", when, n, want)
		}
	}
	newFields := func() httptypes.Fields { return httptypes.NewFields(ht.NewFields(ctx)) }

	a, b, c := newFields(), newFields(), newFields()
	if p := trapOf(func() { ht.NewFields(ctx) }); p != errTooManyFields {
		t.Fatalf("a fourth fields trapped with %v, want the limit", p)
	}
	if p := trapOf(func() { a.Impl().Clone(ctx) }); p != errTooManyFields {
		t.Fatalf("a clone past the limit trapped with %v, want the limit", p)
	}
	c.Close(ctx)
	open(2, "one dropped")
	// A from-list that traps holds nothing.
	trapOf(func() {
		ht.FieldsFromList(ctx, []struct {
			F0 httptypes.FieldName
			F1 httptypes.FieldValue
		}{{"a", make([]byte, 200)}})
	})
	open(2, "from-list trapped")

	// a's map is now the request's, still counted once. A handle to the
	// request's headers refers to the same map, which counts until both
	// are dropped, in either order.
	req := httptypes.NewOutgoingRequest(ht.NewOutgoingRequest(ctx, a))
	open(2, "a's map in a request")
	h1, h2 := req.Impl().(*outgoingRequest).Headers(ctx), req.Impl().(*outgoingRequest).Headers(ctx)
	open(2, "two handles to the request's headers")
	req.Close(ctx)
	h1.Close(ctx)
	open(2, "the request and a handle dropped, a handle held")
	h2.Close(ctx)
	open(1, "the request and its handles dropped")

	// Trailers count until the body is finished: then they're the
	// transport's, and no resource refers to them.
	req = httptypes.NewOutgoingRequest(ht.NewOutgoingRequest(ctx, newFields()))
	open(2, "a second request")
	body, _ := okOf(req.Impl().(*outgoingRequest).Body(ctx))
	if err := res0(ht.OutgoingBodyFinish(ctx, body, component.Some(b))); err != nil {
		t.Fatal(err)
	}
	open(1, "b's map sent as trailers")
	req.Close(ctx)
	open(0, "the request dropped")

	// A response's headers count until it's set, and a handle to them
	// until that's dropped too.
	resp := httptypes.NewOutgoingResponse(ht.NewOutgoingResponse(ctx, newFields()))
	headers := resp.Impl().(*outgoingResponse).Headers(ctx)
	open(1, "a response's headers")
	ht.ResponseOutparamSet(ctx, httptypes.NewResponseOutparam(&responseOutparam{w: httptest.NewRecorder()}), component.ResultOK[httptypes.ErrorCode](resp))
	open(1, "the response set, a handle to its headers held")
	headers.Close(ctx)
	open(0, "the handle dropped")

	// Received headers aren't counted: their HTTP client or server limits
	// them. A clone of them is the program's.
	received := fieldsOf(w, receivedFieldMap(http.Header{"X-A": {"v"}}), true)
	open(0, "received headers")
	clone := received.Impl().Clone(ctx)
	open(1, "a clone of received headers")
	clone.Close(ctx)
	received.Close(ctx)

	// Set after its request was handled, which traps, it's dropped all the
	// same: Go mustn't keep it, and its fields counted, for good.
	resp = httptypes.NewOutgoingResponse(ht.NewOutgoingResponse(ctx, newFields()))
	ended := &responseOutparam{w: httptest.NewRecorder(), ended: true}
	if p := trapOf(func() {
		ht.ResponseOutparamSet(ctx, httptypes.NewResponseOutparam(ended), component.ResultOK[httptypes.ErrorCode](resp))
	}); p == nil {
		t.Fatal("a late set didn't trap")
	}
	open(0, "a late set trapped")
}

// A request's or response's message, its headers and its place in its
// limit, lives until both it and its body are gone, in either order: the
// body, which buffers, may outlive it, and its headers stay counted.
func TestBodyHoldsMessage(t *testing.T) {
	ctx := context.Background()
	w := Config{}.newState()
	ht := (*httpTypesImpl)(w)
	check := func(count *atomic.Int64, wantOpen, wantFields int64, when string) {
		t.Helper()
		if n, f := count.Load(), w.openFields.Load(); n != wantOpen || f != wantFields {
			t.Errorf("%s: %d open and %d fields, want %d and %d", when, n, f, wantOpen, wantFields)
		}
	}
	req := ht.NewOutgoingRequest(ctx, httptypes.NewFields(ht.NewFields(ctx))).(*outgoingRequest)
	reqBody, _ := okOf(req.Body(ctx))
	req.Drop()
	check(&w.outgoingRequests, 1, 1, "request dropped, its body held")
	reqBody.Close(ctx)
	check(&w.outgoingRequests, 0, 0, "request and body dropped")
	if req.msg.header != nil {
		t.Error("a request's message keeps its headers once it's gone")
	}

	resp := ht.NewOutgoingResponse(ctx, httptypes.NewFields(ht.NewFields(ctx))).(*outgoingResponse)
	respBody, _ := okOf(resp.Body(ctx))
	respBody.Close(ctx)
	check(&w.outgoingResponses, 1, 1, "response's body dropped, it held")
	resp.Drop()
	check(&w.outgoingResponses, 0, 0, "response and body dropped")
}

// A response's Content-Length reaches the client only as one value of
// digits: two that disagree, or one that isn't a number, are dropped.
func TestResponseContentLength(t *testing.T) {
	ctx := context.Background()
	ht := (*httpTypesImpl)(Config{}.newState())
	for _, c := range []struct{ set, want []string }{
		{[]string{"0", "44"}, nil},
		{[]string{"+5"}, nil},
		{[]string{"5"}, []string{"5"}},
	} {
		f := ht.NewFields(ctx).(*fields)
		var vs [][]byte
		for _, v := range c.set {
			vs = append(vs, []byte(v))
		}
		if err := res0(f.Set(ctx, "Content-Length", vs)); err != nil {
			t.Fatal(err)
		}
		resp := httptypes.NewOutgoingResponse(ht.NewOutgoingResponse(ctx, httptypes.NewFields(f)))
		rec := httptest.NewRecorder()
		ht.ResponseOutparamSet(ctx, httptypes.NewResponseOutparam(&responseOutparam{w: rec}), component.ResultOK[httptypes.ErrorCode](resp))
		if got := rec.Header()["Content-Length"]; !slices.Equal(got, c.want) {
			t.Errorf("Content-Length %q sent as %q, want %q", c.set, got, c.want)
		}
	}
}

// Every descriptor of a shared preopen lists the whole directory, also of
// a plain fs.FS, whose open directory reads on from where it left off.
func TestSharedPreopenLists(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f"), nil, 0o644)
	w := Config{Preopens: []Preopen{{Path: "/", FS: os.DirFS(dir)}}}.newState()
	for i := range 3 {
		d := (*preopensImpl)(w).GetDirectories(ctx)[0].F0.Impl().(*descriptor)
		t.Cleanup(d.Drop)
		s, err := res1(d.ReadDirectory(ctx))
		if err != nil {
			t.Fatal(err)
		}
		if e, _ := res1(s.Impl().(*dirStream).ReadDirectoryEntry(ctx)); !e.Some {
			t.Fatalf("listing %d is empty", i)
		}
	}
}

// An outgoing response counts against MaxOutgoingResponses from when it's
// made until it and its body are both dropped (setting it drops it). Past
// the limit, making one traps: the constructor can't fail.
func TestMaxOutgoingResponses(t *testing.T) {
	ctx := context.Background()
	if n := (Config{}.newState()).cfg.Limits.HTTP.MaxOutgoingResponses; n != DefaultMaxOutgoingResponses {
		t.Errorf("MaxOutgoingResponses defaults to %d", n)
	}
	w := Config{Limits: Limits{HTTP: HTTPLimits{MaxOutgoingResponses: 2}}}.newState()
	ht := (*httpTypesImpl)(w)
	open := func(want int64, when string) {
		t.Helper()
		if n := w.outgoingResponses.Load(); n != want {
			t.Fatalf("%s: %d responses open, want %d", when, n, want)
		}
	}
	newResponse := func() httptypes.OutgoingResponse {
		return httptypes.NewOutgoingResponse(ht.NewOutgoingResponse(ctx, httptypes.NewFields(ht.NewFields(ctx))))
	}
	body := func(r httptypes.OutgoingResponse) httptypes.OutgoingBody {
		t.Helper()
		b, ok := okOf(r.Impl().(*outgoingResponse).Body(ctx))
		if !ok {
			t.Fatal("no body")
		}
		return b
	}

	r1, r2 := newResponse(), newResponse()
	open(2, "two made")
	if p := trapOf(func() { newResponse() }); p != errTooManyResponses {
		t.Fatalf("a third trapped with %v, want the limit", p)
	}
	if n := w.openFields.Load(); n != 2 {
		t.Errorf("the trapped one's headers are still held: %d fields open", n)
	}
	open(2, "past the limit")

	// The first is open until both it and its body are dropped.
	b1 := body(r1)
	r1.Close(ctx)
	open(2, "dropped, its body held")
	b1.Close(ctx)
	open(1, "it and its body dropped")

	// One set, as a Proxy does: open until its body is finished.
	b2 := body(r2)
	ht.ResponseOutparamSet(ctx, httptypes.NewResponseOutparam(&responseOutparam{w: httptest.NewRecorder()}), component.ResultOK[httptypes.ErrorCode](r2))
	open(1, "set, its body held")
	if err := res0(ht.OutgoingBodyFinish(ctx, b2, component.None[httptypes.Fields]())); err != nil {
		t.Fatal(err)
	}
	open(0, "set and finished")
}

// An outgoing request counts against MaxOutgoingRequests from when it's made
// until it and its body are both dropped (sending it drops it): not while
// it's in flight. Past the limit, making one traps: the constructor can't
// fail.
func TestMaxOutgoingRequests(t *testing.T) {
	ctx := context.Background()
	if n := (Config{}.newState()).cfg.Limits.HTTP.MaxOutgoingRequests; n != DefaultMaxOutgoingRequests {
		t.Errorf("MaxOutgoingRequests defaults to %d", n)
	}
	doer := doerFunc(func(r *http.Request) (*http.Response, error) {
		io.Copy(io.Discard, r.Body)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})
	w := Config{HTTPClient: doer, Limits: Limits{HTTP: HTTPLimits{MaxOutgoingRequests: 2}}}.newState()
	ht, handler := (*httpTypesImpl)(w), (*outgoingHandlerImpl)(w)
	open := func(want int64, when string) {
		t.Helper()
		if n := w.outgoingRequests.Load(); n != want {
			t.Fatalf("%s: %d requests open, want %d", when, n, want)
		}
	}
	newRequest := func() httptypes.OutgoingRequest {
		r := ht.NewOutgoingRequest(ctx, httptypes.NewFields(ht.NewFields(ctx)))
		r.(*outgoingRequest).authority = component.Some("example.com")
		return httptypes.NewOutgoingRequest(r)
	}
	body := func(r httptypes.OutgoingRequest) httptypes.OutgoingBody {
		t.Helper()
		b, ok := okOf(r.Impl().(*outgoingRequest).Body(ctx))
		if !ok {
			t.Fatal("no body")
		}
		return b
	}
	none := component.None[httptypes.RequestOptions]()

	r1, r2 := newRequest(), newRequest()
	open(2, "two made")
	if p := trapOf(func() { newRequest() }); p != errTooManyRequests {
		t.Fatalf("a third trapped with %v, want the limit", p)
	}
	if n := w.openFields.Load(); n != 2 {
		t.Errorf("the trapped one's headers are still held: %d fields open", n)
	}

	// The first is open until both it and its body are dropped.
	b1 := body(r1)
	r1.Close(ctx)
	open(2, "dropped, its body held")
	b1.Close(ctx)
	open(1, "it and its body dropped")

	// The second is sent, which drops it: open until its body is finished,
	// and not while the response is on its way or held.
	b2 := body(r2)
	fut, err := res1(handler.Handle(ctx, r2, none))
	if err != nil {
		t.Fatal(err)
	}
	open(1, "sent, its body held")
	if err := res0(ht.OutgoingBodyFinish(ctx, b2, component.None[httptypes.Fields]())); err != nil {
		t.Fatal(err)
	}
	open(0, "sent and its body finished")
	<-fut.Impl().(*futureResponse).done
	r3, r4 := newRequest(), newRequest()
	open(2, "two more made, a response held")
	fut.Close(ctx)
	r3.Close(ctx)
	r4.Close(ctx)
	open(0, "all dropped")
}

// A file stream refers to its file as a descriptor does: it keeps working
// after its descriptor is dropped, as in wasmtime, and keeps the file open
// and counted until it's dropped too.
func TestStreamHoldsFile(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	w := Config{Preopens: []Preopen{{Path: "/", FS: RootFS(root)}}}.newState()
	pre := (*preopensImpl)(w).GetDirectories(ctx)[0].F0
	f, err := res1(pre.Impl().(*descriptor).OpenAt(ctx, 0, "f", 0, fstypes.DescriptorFlagsRead|fstypes.DescriptorFlagsWrite))
	if err != nil {
		t.Fatal(err)
	}
	pre.Close(ctx)
	d := f.Impl().(*descriptor)
	in, err := res1(d.ReadViaStream(ctx, 0))
	if err != nil {
		t.Fatal(err)
	}
	out, err := res1(d.AppendViaStream(ctx))
	if err != nil {
		t.Fatal(err)
	}
	f.Close(ctx)
	if n := w.openFiles.Load(); n != 1 {
		t.Fatalf("descriptors dropped, streams held: %d files open, want 1", n)
	}
	if b, err := res1(in.Impl().BlockingRead(ctx, 10)); err != nil || string(b) != "hello" {
		t.Fatalf("a read after the descriptor was dropped: %q, %v", b, err)
	}
	if _, err := res1(out.Impl().BlockingWriteAndFlush(ctx, []byte(" world"))); err != nil {
		t.Fatalf("an append after the descriptor was dropped: %v", err)
	}
	in.Close(ctx)
	if n := w.openFiles.Load(); n != 1 {
		t.Fatalf("an append stream held: %d files open, want 1", n)
	}
	out.Close(ctx)
	if n := w.openFiles.Load(); n != 0 {
		t.Fatalf("everything dropped: %d files open, want 0", n)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "f")); string(b) != "hello world" {
		t.Fatalf("the file holds %q", b)
	}
}

// blockingFile is a file whose reads wait for release, and which records
// whether it was closed during one.
type blockingFile struct {
	fs.File
	reading, release, closed chan struct{}
	closedReading            atomic.Bool
	inRead                   atomic.Bool
}

func (f *blockingFile) ReadAt(b []byte, off int64) (int, error) {
	f.inRead.Store(true)
	defer f.inRead.Store(false)
	close(f.reading)
	<-f.release
	return copy(b, "x"), io.EOF
}

func (f *blockingFile) Close() error {
	f.closedReading.Store(f.inRead.Load())
	close(f.closed)
	return nil
}

// A read running on in the background keeps its file open, though its
// stream and descriptor are dropped: the last of them to finish closes it.
func TestBackgroundReadHoldsFile(t *testing.T) {
	ctx := context.Background()
	w := Config{}.newState()
	bf := &blockingFile{reading: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
	if !w.openingFile() {
		t.Fatal("no room for a file")
	}
	d := &descriptor{w: w, file: newOpenFile(w, bf), flags: fstypes.DescriptorFlagsRead}
	in, err := res1(d.ReadViaStream(ctx, 0))
	if err != nil {
		t.Fatal(err)
	}
	in.Impl().Read(ctx, 10) // starts a read in the background
	<-bf.reading
	in.Close(ctx)
	d.Drop()
	select {
	case <-bf.closed:
		t.Fatal("the file was closed during a read")
	case <-time.After(10 * time.Millisecond):
	}
	if n := w.openFiles.Load(); n != 1 {
		t.Fatalf("a read running: %d files open, want 1", n)
	}
	close(bf.release)
	<-bf.closed
	if bf.closedReading.Load() {
		t.Fatal("the file was closed during a read")
	}
	if n := w.openFiles.Load(); n != 0 {
		t.Fatalf("the read done: %d files open, want 0", n)
	}
}
