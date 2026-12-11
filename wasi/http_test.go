//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/internal/testenv"
	"github.com/partite-ai/watigo/wasi"
	httptypes "github.com/partite-ai/watigo/wasi/bindings/wasi/http/types"
)

// The test proxy is tools/httpcomp: a Rust component exporting
// wasi:http/incoming-handler. Its routes are documented there.

type proxyTest struct {
	e     *watigo.Engine
	pre   *component.InstancePre
	proxy *wasi.Proxy
}

func newProxyTest(t testing.TB) *proxyTest {
	e := testenv.MustEngine(t)
	c := testenv.Component(t, e, "httpproxy")
	l := component.NewLinker(e)
	t.Cleanup(func() { l.Close() })
	if err := wasi.Define(l); err != nil {
		t.Fatal(err)
	}
	pre, err := l.InstantiatePre(c)
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := wasi.NewProxy(pre)
	if err != nil {
		t.Fatal(err)
	}
	return &proxyTest{e: e, pre: pre, proxy: proxy}
}

// serve serves r with a new instance, configured by cfg.
func (p *proxyTest) serve(t testing.TB, cfg wasi.Config, r *http.Request) (*http.Response, string, error) {
	t.Helper()
	s := watigo.NewStore(p.e, wasi.WithConfig(cfg))
	defer s.Close()
	inst, err := p.pre.Instantiate(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	err = p.proxy.Handle(context.Background(), inst, rec, r)
	resp := rec.Result()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b), err
}

// A store's limits apply to the copies the program makes of the request's
// headers.
func TestProxyClonedHeadersLimited(t *testing.T) {
	p := newProxyTest(t)
	cfg := wasi.Config{Limits: wasi.Limits{HTTP: wasi.HTTPLimits{MaxFieldsBytes: 100}}}
	clone := func(size string) *http.Request {
		r := httptest.NewRequest("GET", "/clone", nil)
		r.Header.Set("X-Size", size)
		return r
	}
	if resp, _, err := p.serve(t, cfg, clone("10")); err != nil || resp.StatusCode != 200 {
		t.Fatalf("a clone within the limit: %v", err)
	}
	if _, _, err := p.serve(t, cfg, clone("200")); err == nil || !strings.Contains(err.Error(), "MaxFieldsBytes") {
		t.Fatalf("a clone grown past the limit: %v, want a trap", err)
	}
}

// A store WithConfig didn't give WASI can't serve a request.
func TestProxyWithoutWASI(t *testing.T) {
	p := newProxyTest(t)
	s := watigo.NewStore(p.e)
	defer s.Close()
	inst, err := p.pre.Instantiate(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	err = p.proxy.Handle(context.Background(), inst, rec, httptest.NewRequest("GET", "/", nil))
	if err == nil || !strings.Contains(err.Error(), "no WASI") {
		t.Fatalf("Handle in a store without WASI: %v", err)
	}
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("Handle in a store without WASI responded %d, want 500", rec.Code)
	}
}

func TestProxyIncoming(t *testing.T) {
	p := newProxyTest(t)
	t.Run("echo", func(t *testing.T) {
		r := httptest.NewRequest("POST", "/echo?q=1", strings.NewReader("hello"))
		r.Header.Set("X-In", "v")
		resp, body, err := p.serve(t, wasi.Config{}, r)
		if err != nil || resp.StatusCode != 200 || body != "HELLO" {
			t.Fatal(resp.StatusCode, body, err)
		}
		for k, want := range map[string]string{"X-Method": "POST", "X-Path": "/echo?q=1", "X-In": "v"} {
			if got := resp.Header.Get(k); got != want {
				t.Errorf("%s: %q, want %q", k, got, want)
			}
		}
	})
	t.Run("early", func(t *testing.T) {
		resp, body, err := p.serve(t, wasi.Config{}, httptest.NewRequest("GET", "/early", nil))
		if err != nil || resp.StatusCode != 200 || body != "written early" {
			t.Fatal(resp.StatusCode, body, err)
		}
	})
	t.Run("trailers", func(t *testing.T) {
		resp, body, err := p.serve(t, wasi.Config{}, httptest.NewRequest("GET", "/trailers", nil))
		if err != nil || body != "one two three" || resp.Trailer.Get("X-Trailer") != "done" {
			t.Fatal(resp.StatusCode, body, resp.Trailer, err)
		}
	})
	t.Run("not found", func(t *testing.T) {
		resp, _, err := p.serve(t, wasi.Config{}, httptest.NewRequest("GET", "/nope", nil))
		if err != nil || resp.StatusCode != 404 {
			t.Fatal(resp.StatusCode, err)
		}
	})
	t.Run("error-code", func(t *testing.T) {
		resp, _, err := p.serve(t, wasi.Config{}, httptest.NewRequest("GET", "/fail", nil))
		var code httptypes.ErrorCodeInternalError
		if resp.StatusCode != 500 || !errors.As(err, &code) || code.Value.Val != "boom" {
			t.Fatal(resp.StatusCode, err)
		}
	})
	t.Run("trap", func(t *testing.T) {
		resp, _, err := p.serve(t, wasi.Config{}, httptest.NewRequest("GET", "/trap", nil))
		var trap *watigo.Trap
		if resp.StatusCode != 500 || !errors.As(err, &trap) {
			t.Fatal(resp.StatusCode, err)
		}
	})
}

// doerFunc is an HTTPDoer.
type doerFunc func(*http.Request) (*http.Response, error)

func (f doerFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestProxyOutgoing(t *testing.T) {
	p := newProxyTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Header.Get("X-Test") != "from-guest" {
			http.Error(w, "missing x-test", 400)
			return
		}
		w.Header().Set("X-Test", "up")
		w.WriteHeader(201)
		fmt.Fprintf(w, "%s %s %d:%.10s", r.Method, r.URL.Path, len(b), b)
	}))
	defer upstream.Close()

	fetch := func(cfg wasi.Config, method, target, body string) (*http.Response, string) {
		t.Helper()
		r := httptest.NewRequest(method, "/fetch", strings.NewReader(body))
		r.Header.Set("X-Target", target)
		resp, b, err := p.serve(t, cfg, r)
		if err != nil {
			t.Fatal(err)
		}
		return resp, b
	}

	cfg := wasi.Config{HTTPClient: upstream.Client()}
	t.Run("get", func(t *testing.T) {
		resp, body := fetch(cfg, "GET", upstream.URL+"/a/b", "")
		if resp.StatusCode != 201 || resp.Header.Get("X-Upstream") != "up" || body != "GET /a/b 0:" {
			t.Fatal(resp.StatusCode, resp.Header, body)
		}
	})
	t.Run("post", func(t *testing.T) {
		big := strings.Repeat("0123456789", 300_000) // 3 MB, more than a pipe holds
		resp, body := fetch(cfg, "POST", upstream.URL+"/up", big)
		if resp.StatusCode != 201 || body != "POST /up 3000000:0123456789" {
			t.Fatal(resp.StatusCode, body)
		}
	})
	t.Run("denied by default", func(t *testing.T) {
		resp, body := fetch(wasi.Config{}, "GET", upstream.URL, "")
		if resp.StatusCode != 502 || body != "ErrorCode::HttpRequestDenied" {
			t.Fatal(resp.StatusCode, body)
		}
	})
	t.Run("policy", func(t *testing.T) {
		var seen string
		policy := doerFunc(func(r *http.Request) (*http.Response, error) {
			seen = r.URL.String()
			if strings.Contains(r.URL.Path, "secret") {
				return nil, fmt.Errorf("policy: %w", httptypes.ErrorCodeDestinationIPProhibited{})
			}
			return upstream.Client().Do(r)
		})
		resp, body := fetch(wasi.Config{HTTPClient: policy}, "GET", upstream.URL+"/secret", "")
		if resp.StatusCode != 502 || body != "ErrorCode::DestinationIpProhibited" || seen != upstream.URL+"/secret" {
			t.Fatal(resp.StatusCode, body, seen)
		}
		if resp, _ := fetch(wasi.Config{HTTPClient: policy}, "GET", upstream.URL+"/public", ""); resp.StatusCode != 201 {
			t.Fatal(resp.StatusCode)
		}
	})
	t.Run("refused", func(t *testing.T) {
		closed := httptest.NewServer(http.NotFoundHandler())
		url := closed.URL
		closed.Close()
		resp, body := fetch(wasi.Config{HTTPClient: http.DefaultClient}, "GET", url, "")
		if resp.StatusCode != 502 || body != "ErrorCode::ConnectionRefused" {
			t.Fatal(resp.StatusCode, body)
		}
	})
}

// Streams that don't block: a program polls them, as async runtimes do.
// Each case fails, or hangs, with streams that are always ready and block
// in read.
func TestProxyNonBlocking(t *testing.T) {
	p := newProxyTest(t)

	t.Run("poll times out", func(t *testing.T) {
		// Stdin never has data: the timer wins.
		pr, pw := io.Pipe()
		defer pw.Close()
		resp, body, err := p.serve(t, wasi.Config{Stdin: pr}, httptest.NewRequest("GET", "/poll-stdin", nil))
		if err != nil || resp.StatusCode != 200 || body != "timer" {
			t.Fatal(resp.StatusCode, body, err)
		}
		// Stdin with data: stdin wins, and the read returns it.
		_, body, err = p.serve(t, wasi.Config{Stdin: strings.NewReader("typed")}, httptest.NewRequest("GET", "/poll-stdin", nil))
		if err != nil || body != "stdin:typed" {
			t.Fatal(body, err)
		}
	})

	t.Run("two responses", func(t *testing.T) {
		// a's body comes only once b's server has sent all of its, more
		// than the connection holds: only once the program has read it.
		// The program asks for a first: reading a's body would block it
		// before it reads b's, and neither would end.
		const size = 4 << 20
		bDone := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			switch r.URL.Path {
			case "/a":
				<-bDone
				io.WriteString(w, "late")
			case "/b":
				w.Write(bytes.Repeat([]byte("x"), size))
				w.(http.Flusher).Flush()
				close(bDone)
			}
		}))
		defer upstream.Close()
		r := httptest.NewRequest("GET", "/two", nil)
		r.Header.Set("X-Target-A", upstream.URL+"/a")
		r.Header.Set("X-Target-B", upstream.URL+"/b")
		_, body, err := p.serve(t, wasi.Config{HTTPClient: upstream.Client()}, r)
		if err != nil || !strings.HasPrefix(body, "b:") || strings.Count(body, ",a:late") != 1 || strings.Count(body, "x") != size {
			t.Fatalf("%.40q...%q, %d x, %v", body, body[max(len(body)-20, 0):], strings.Count(body, "x"), err)
		}
	})

	t.Run("duplex", func(t *testing.T) {
		// The upstream echoes each chunk of the request as it comes. The
		// program writes a chunk only when it has read the last: reading
		// before writing would wait forever.
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			rc.EnableFullDuplex()
			w.WriteHeader(200)
			rc.Flush()
			buf := make([]byte, 100)
			for {
				n, err := r.Body.Read(buf)
				if n > 0 {
					w.Write(buf[:n])
					rc.Flush()
				}
				if err != nil {
					return
				}
			}
		}))
		defer upstream.Close()
		r := httptest.NewRequest("GET", "/duplex", nil)
		r.Header.Set("X-Target", upstream.URL)
		_, body, err := p.serve(t, wasi.Config{HTTPClient: upstream.Client()}, r)
		if err != nil || body != "ping1ping2ping3" {
			t.Fatal(body, err)
		}
	})
}

func BenchmarkProxyEcho(b *testing.B) {
	p := newProxyTest(b)
	for b.Loop() {
		r := httptest.NewRequest("POST", "/echo", strings.NewReader("hello"))
		if resp, _, err := p.serve(b, wasi.Config{}, r); err != nil || resp.StatusCode != 200 {
			b.Fatal(resp.StatusCode, err)
		}
	}
}

// A program may respond while a read of the request's body waits for the
// client: the response doesn't wait for the read (HTTP/1 is half-duplex in
// net/http by default), and once the program returns, the connection
// closes, as it does after any handler that leaves much of a body unread.
func TestProxyPendingBodyRead(t *testing.T) {
	p := newProxyTest(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := watigo.NewStore(p.e, wasi.WithConfig(wasi.Config{}))
		defer s.Close()
		inst, err := p.pre.Instantiate(r.Context(), s)
		if err != nil {
			t.Error(err)
			return
		}
		if err := p.proxy.Handle(r.Context(), inst, w, r); err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// A large body, of which the client sends nothing yet: the program's
	// read waits for it.
	fmt.Fprintf(conn, "POST /peek HTTP/1.1\r\nHost: x\r\nContent-Length: 1000000\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(resp.Body); string(b) != "peeked" {
		t.Fatalf("%q", b)
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := br.ReadByte(); err != io.EOF {
		t.Fatalf("the server kept the connection: %v", err)
	}
}

// How Handle ends when the program does: a response left unfinished is
// cut short (http.ErrAbortHandler), one never set is a 500, and an
// outparam kept to set in a later call traps then.
func TestProxyHandleEndings(t *testing.T) {
	p := newProxyTest(t)
	t.Run("unfinished", func(t *testing.T) {
		resp, body, err := p.serve(t, wasi.Config{}, httptest.NewRequest("GET", "/unfinished", nil))
		if !errors.Is(err, http.ErrAbortHandler) || resp.StatusCode != 200 || body != "partial" {
			t.Fatalf("%d %q, %v", resp.StatusCode, body, err)
		}
		if !strings.Contains(err.Error(), "unfinished") {
			t.Errorf("the error doesn't say why: %v", err)
		}
	})
	t.Run("trap while writing", func(t *testing.T) {
		resp, body, err := p.serve(t, wasi.Config{}, httptest.NewRequest("GET", "/unfinished-trap", nil))
		var trap *watigo.Trap
		if !errors.Is(err, http.ErrAbortHandler) || !errors.As(err, &trap) || resp.StatusCode != 200 || body != "partial" {
			t.Fatalf("%d %q, %v", resp.StatusCode, body, err)
		}
	})
	t.Run("no response", func(t *testing.T) {
		resp, _, err := p.serve(t, wasi.Config{}, httptest.NewRequest("GET", "/no-response", nil))
		if err == nil || !strings.Contains(err.Error(), "without a response") || resp.StatusCode != 500 {
			t.Fatalf("%d, %v", resp.StatusCode, err)
		}
	})
	t.Run("set after return", func(t *testing.T) {
		s := watigo.NewStore(p.e, wasi.WithConfig(wasi.Config{}))
		defer s.Close()
		inst, err := p.pre.Instantiate(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		if err := p.proxy.Handle(context.Background(), inst, rec, httptest.NewRequest("GET", "/keep", nil)); err == nil || rec.Code != 500 {
			t.Fatalf("keep: %d, %v", rec.Code, err)
		}
		first := rec.Body.String()
		rec2 := httptest.NewRecorder()
		err = p.proxy.Handle(context.Background(), inst, rec2, httptest.NewRequest("GET", "/set-kept", nil))
		var trap *watigo.Trap
		if !errors.As(err, &trap) || !strings.Contains(err.Error(), "after its request was handled") || rec2.Code != 500 {
			t.Fatalf("setting a kept outparam: %d, %v", rec2.Code, err)
		}
		if rec.Body.String() != first {
			t.Errorf("the first request's response changed: %q", rec.Body.String())
		}
	})
}

// The incoming request as the program sees it: scheme http, or https with
// TLS; authority r.Host; any method.
func TestProxyRequestInfo(t *testing.T) {
	p := newProxyTest(t)
	r := httptest.NewRequest("PROPFIND", "http://example.com:8080/info", nil)
	_, body, err := p.serve(t, wasi.Config{}, r)
	if err != nil || body != `Some(Scheme::Http) Some("example.com:8080") PROPFIND` {
		t.Errorf("%q, %v", body, err)
	}
	r = httptest.NewRequest("PUT", "https://secure.example/info", nil)
	_, body, err = p.serve(t, wasi.Config{}, r)
	if err != nil || body != `Some(Scheme::Https) Some("secure.example") PUT` {
		t.Errorf("with TLS: %q, %v", body, err)
	}
}

// A content-length from the program is kept only as one value of digits;
// net/http holds the body to it.
func TestProxyContentLength(t *testing.T) {
	p := newProxyTest(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := watigo.NewStore(p.e, wasi.WithConfig(wasi.Config{}))
		defer s.Close()
		inst, err := p.pre.Instantiate(r.Context(), s)
		if err != nil {
			t.Error(err)
			return
		}
		if err := p.proxy.Handle(r.Context(), inst, w, r); err != nil {
			if errors.Is(err, http.ErrAbortHandler) {
				panic(http.ErrAbortHandler)
			}
			t.Error(err)
		}
	}))
	defer srv.Close()
	get := func(cl string) (*http.Response, string, error) {
		req, _ := http.NewRequest("GET", srv.URL+"/content-length", nil)
		req.Header.Set("X-Cl", cl)
		resp, err := srv.Client().Do(req)
		if err != nil {
			return nil, "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return resp, string(b), err
	}
	if resp, body, err := get("5"); err != nil || resp.ContentLength != 5 || body != "hello" {
		t.Errorf("content-length 5: %v, %q, %v", resp, body, err)
	}
	for _, cl := range []string{"5,5", "4,6", "+5", "five", ""} {
		resp, body, err := get(cl)
		if err != nil || resp.ContentLength != -1 || body != "hello" {
			t.Errorf("content-length %q: kept as %d, %q, %v", cl, resp.ContentLength, body, err)
		}
	}
	// A length the body doesn't match: net/http holds the body to it, so
	// the client sees a short or cut-off response, not a longer one.
	if _, body, err := get("3"); err == nil && body != "hel" {
		t.Errorf("content-length 3: %q, %v", body, err)
	}
}
