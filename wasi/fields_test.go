//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	httptypes "github.com/partite-ai/watigo/wasi/bindings/wasi/http/types"
)

// fieldEntries is a list of name/value pairs for from-list.
type fieldEntries = []struct {
	F0 httptypes.FieldName
	F1 httptypes.FieldValue
}

// entryStrings is f's entries as "name: value" strings.
func entryStrings(f *fields) []string {
	var out []string
	for _, e := range f.Entries(context.Background()) {
		out = append(out, e.F0+": "+string(e.F1))
	}
	return out
}

// Fields: get, has, set, append and delete; entries in name order,
// lower-cased.
func TestFieldsOperations(t *testing.T) {
	ctx := context.Background()
	ht := (*httpTypesImpl)(Config{}.newState())
	f := ht.NewFields(ctx).(*fields)
	defer f.Drop()
	for _, kv := range [][2]string{{"X-B", "2"}, {"x-a", "1"}, {"X-B", "3"}, {"Content-Type", "text/plain"}} {
		if err := res0(f.Append(ctx, kv[0], []byte(kv[1]))); err != nil {
			t.Fatal(err)
		}
	}
	if got := entryStrings(f); !slices.Equal(got, []string{"content-type: text/plain", "x-a: 1", "x-b: 2", "x-b: 3"}) {
		t.Errorf("entries = %q", got)
	}
	if vs := f.Get(ctx, "x-b"); len(vs) != 2 || string(vs[0]) != "2" || string(vs[1]) != "3" {
		t.Errorf("get x-b = %q", vs)
	}
	if !f.Has(ctx, "X-A") || f.Has(ctx, "x-c") {
		t.Error("has is wrong")
	}
	if vs := f.Get(ctx, "x-c"); len(vs) != 0 {
		t.Errorf("get of a missing field = %q", vs)
	}
	if err := res0(f.Set(ctx, "x-b", [][]byte{[]byte("4")})); err != nil {
		t.Fatal(err)
	}
	if vs := f.Get(ctx, "X-B"); len(vs) != 1 || string(vs[0]) != "4" {
		t.Errorf("after set, x-b = %q", vs)
	}
	if err := res0(f.Set(ctx, "x-b", nil)); err != nil || f.Has(ctx, "x-b") {
		t.Errorf("set to no values: %v, has %v", err, f.Has(ctx, "x-b"))
	}
	if err := res0(f.Delete(ctx, "x-a")); err != nil || f.Has(ctx, "x-a") {
		t.Errorf("delete: %v", err)
	}
	if err := res0(f.Delete(ctx, "missing")); err != nil {
		t.Errorf("delete of a missing field: %v", err)
	}
	if f.m.size != len("Content-Type")+len("text/plain") {
		t.Errorf("the fields count %d bytes", f.m.size)
	}
	if got := entryStrings(&fields{m: newFieldMap(nil, http.Header{})}); len(got) != 0 {
		t.Errorf("empty fields have entries %q", got)
	}
}

// Names are HTTP tokens; values have no control characters but tab.
// Anything else is invalid-syntax.
func TestFieldsSyntax(t *testing.T) {
	ctx := context.Background()
	ht := (*httpTypesImpl)(Config{}.newState())
	f := ht.NewFields(ctx).(*fields)
	defer f.Drop()
	for _, name := range []string{"", "a b", "a:b", "a\tb", "é", "a\x7f", "a(b)", "a/b", "a@b", "a\"b", "{a}", "a\x00"} {
		if err := res0(f.Append(ctx, name, []byte("v"))); !errors.As(err, new(httptypes.HeaderErrorInvalidSyntax)) {
			t.Errorf("append of name %q gives %v, want invalid-syntax", name, err)
		}
		if err := res0(f.Set(ctx, name, [][]byte{[]byte("v")})); !errors.As(err, new(httptypes.HeaderErrorInvalidSyntax)) {
			t.Errorf("set of name %q gives %v, want invalid-syntax", name, err)
		}
	}
	for _, name := range []string{"x", "X-Custom_1", "a!#$%&'*+-.^_`|~z", "0"} {
		if err := res0(f.Append(ctx, name, []byte("v"))); err != nil {
			t.Errorf("append of name %q: %v", name, err)
		}
	}
	for _, v := range []string{"a\nb", "a\rb", "\x00", "a\x7f", "\x1b[0m"} {
		if err := res0(f.Append(ctx, "x", []byte(v))); !errors.As(err, new(httptypes.HeaderErrorInvalidSyntax)) {
			t.Errorf("append of value %q gives %v, want invalid-syntax", v, err)
		}
		if err := res0(f.Set(ctx, "x", [][]byte{[]byte("ok"), []byte(v)})); !errors.As(err, new(httptypes.HeaderErrorInvalidSyntax)) {
			t.Errorf("set of value %q gives %v, want invalid-syntax", v, err)
		}
	}
	for _, v := range []string{"", "a\tb", "ünï", " spaced ", "\x80\xff"} {
		if err := res0(f.Append(ctx, "y", []byte(v))); err != nil {
			t.Errorf("append of value %q: %v", v, err)
		}
	}
	_, err := res1(ht.FieldsFromList(ctx, fieldEntries{{"ok", []byte("1")}, {"bad name", []byte("2")}}))
	if !errors.As(err, new(httptypes.HeaderErrorInvalidSyntax)) {
		t.Errorf("from-list with a bad name gives %v", err)
	}
}

// Forbidden headers are wasmtime's list plus trailer and te: setting one
// is silently ignored, and clones and copies of received fields leave
// them out.
func TestForbiddenHeaders(t *testing.T) {
	ctx := context.Background()
	st := Config{}.newState()
	ht := (*httpTypesImpl)(st)
	forbidden := []string{"Host", "connection", "TRANSFER-ENCODING", "upgrade", "keep-alive", "proxy-connection",
		"proxy-authorization", "proxy-authenticate", "http2-settings", "trailer", "te"}
	f := ht.NewFields(ctx).(*fields)
	defer f.Drop()
	for _, name := range forbidden {
		if err := res0(f.Append(ctx, name, []byte("v"))); err != nil {
			t.Errorf("append of %s: %v, want it ignored", name, err)
		}
		if err := res0(f.Set(ctx, name, [][]byte{[]byte("v")})); err != nil {
			t.Errorf("set of %s: %v, want it ignored", name, err)
		}
		if f.Has(ctx, name) {
			t.Errorf("%s was set", name)
		}
	}
	if f.m.size != 0 {
		t.Errorf("ignored headers count %d bytes", f.m.size)
	}
	l, err := res1(ht.FieldsFromList(ctx, fieldEntries{{"host", []byte("evil")}, {"x-ok", []byte("1")}}))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close(ctx)
	if got := entryStrings(l.Impl().(*fields)); !slices.Equal(got, []string{"x-ok: 1"}) {
		t.Errorf("from-list kept %q", got)
	}

	// Received fields hold them; a clone, or a constructor's copy, doesn't.
	h := http.Header{"X-Ok": {"1"}}
	for _, name := range forbidden {
		h.Set(name, "v")
	}
	received := fieldsOf(st, receivedFieldMap(h), true)
	defer received.Close(ctx)
	if !received.Impl().Has(ctx, "Host") {
		t.Error("received fields lost their host header")
	}
	c := received.Impl().Clone(ctx)
	defer c.Close(ctx)
	if got := entryStrings(c.Impl().(*fields)); !slices.Equal(got, []string{"x-ok: 1"}) {
		t.Errorf("a clone of received fields holds %q", got)
	}
	resp := ht.NewOutgoingResponse(ctx, fieldsOf(st, receivedFieldMap(h), true)).(*outgoingResponse)
	defer resp.Drop()
	if got := entryStrings(resp.Headers(ctx).Impl().(*fields)); !slices.Equal(got, []string{"x-ok: 1"}) {
		t.Errorf("a response made from received fields holds %q", got)
	}
}

// A request's or response's headers, and received fields, are immutable.
func TestFieldsImmutable(t *testing.T) {
	ctx := context.Background()
	st := Config{}.newState()
	ht := (*httpTypesImpl)(st)
	req := ht.NewOutgoingRequest(ctx, httptypes.NewFields(ht.NewFields(ctx))).(*outgoingRequest)
	defer req.Drop()
	resp := ht.NewOutgoingResponse(ctx, httptypes.NewFields(ht.NewFields(ctx))).(*outgoingResponse)
	defer resp.Drop()
	for name, h := range map[string]httptypes.Fields{
		"a request's headers":  req.Headers(ctx),
		"a response's headers": resp.Headers(ctx),
		"received fields":      fieldsOf(st, receivedFieldMap(http.Header{"X-A": {"1"}}), true),
	} {
		f := h.Impl()
		for op, err := range map[string]error{
			"append": res0(f.Append(ctx, "x", []byte("v"))),
			"set":    res0(f.Set(ctx, "x", [][]byte{[]byte("v")})),
			"delete": res0(f.Delete(ctx, "x-a")),
		} {
			if !errors.As(err, new(httptypes.HeaderErrorImmutable)) {
				t.Errorf("%s of %s gives %v, want immutable", op, name, err)
			}
		}
		// A clone is mutable, and its own.
		c := f.Clone(ctx)
		if err := res0(c.Impl().Append(ctx, "x-new", []byte("v"))); err != nil {
			t.Errorf("append to a clone of %s: %v", name, err)
		}
		if f.Has(ctx, "x-new") {
			t.Errorf("appending to a clone of %s changed it", name)
		}
		c.Close(ctx)
		h.Close(ctx)
	}
}

// Limits on fields: a negative MaxOpenFields is none; fields not of this
// package given to a constructor are none.
func TestFieldsLimitEdges(t *testing.T) {
	ctx := context.Background()
	st := Config{Limits: Limits{HTTP: HTTPLimits{MaxOpenFields: -1}}}.newState()
	ht := (*httpTypesImpl)(st)
	var fs []httptypes.Fields
	for range DefaultMaxOpenFields + 10 {
		fs = append(fs, httptypes.NewFields(ht.NewFields(ctx)))
	}
	if n := st.openFields.Load(); n != DefaultMaxOpenFields+10 {
		t.Errorf("%d fields open, want %d", n, DefaultMaxOpenFields+10)
	}
	for _, f := range fs {
		f.Close(ctx)
	}
	if n := st.openFields.Load(); n != 0 {
		t.Errorf("%d fields open after all were dropped", n)
	}
	if n := (Config{}.newState()).cfg.Limits.HTTP.MaxOpenFields; n != DefaultMaxOpenFields {
		t.Errorf("MaxOpenFields defaults to %d", n)
	}
	// Received fields don't count, nor does their copy until a constructor
	// takes it.
	m := takeFields(ctx, st, httptypes.NewFields(otherFields{}))
	if len(m.h) != 0 || m.counted != nil {
		t.Errorf("fields not of wasi's become %v, counted %v", m.h, m.counted != nil)
	}
}

// otherFields is fields not made by package wasi.
type otherFields struct{ httptypes.FieldsImpl }

// MaxOutgoingRequests and MaxOutgoingResponses: negative is no limit.
func TestOutgoingLimitsUnlimited(t *testing.T) {
	ctx := context.Background()
	st := Config{Limits: Limits{HTTP: HTTPLimits{MaxOutgoingRequests: -1, MaxOutgoingResponses: -1}}}.newState()
	ht := (*httpTypesImpl)(st)
	var drops []func()
	for range DefaultMaxOutgoingRequests + 1 {
		r := ht.NewOutgoingRequest(ctx, httptypes.NewFields(ht.NewFields(ctx))).(*outgoingRequest)
		drops = append(drops, r.Drop)
	}
	for range DefaultMaxOutgoingResponses + 1 {
		r := ht.NewOutgoingResponse(ctx, httptypes.NewFields(ht.NewFields(ctx))).(*outgoingResponse)
		drops = append(drops, r.Drop)
	}
	if st.outgoingRequests.Load() != DefaultMaxOutgoingRequests+1 || st.outgoingResponses.Load() != DefaultMaxOutgoingResponses+1 {
		t.Errorf("%d requests and %d responses open", st.outgoingRequests.Load(), st.outgoingResponses.Load())
	}
	for _, d := range drops {
		d()
	}
	if st.outgoingRequests.Load() != 0 || st.outgoingResponses.Load() != 0 || st.openFields.Load() != 0 {
		t.Error("something is still counted after everything was dropped")
	}
}
