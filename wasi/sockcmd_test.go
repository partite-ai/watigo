//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/internal/testenv"
	"github.com/partite-ai/watigo/wasi"
)

// The sockets test command is tools/sockcomp: a Rust program using
// std::net, built for wasm32-wasip2. Its first argument chooses what it
// does; it prints errors as "error <kind>".

type sockCmd struct {
	e   *watigo.Engine
	pre *component.InstancePre
	cmd *wasi.Command
}

func newSockCmd(t *testing.T) *sockCmd {
	e := testenv.MustEngine(t)
	c := testenv.Component(t, e, "sockcmd")
	l := component.NewLinker(e)
	t.Cleanup(func() { l.Close() })
	if err := wasi.Define(l); err != nil {
		t.Fatal(err)
	}
	pre, err := l.InstantiatePre(c)
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := wasi.NewCommand(pre)
	if err != nil {
		t.Fatal(err)
	}
	return &sockCmd{e: e, pre: pre, cmd: cmd}
}

// run runs the command under ctx with cfg, and closes its store. Unless
// cfg has a Stdout, it returns what the program printed.
func (c *sockCmd) run(t *testing.T, ctx context.Context, cfg wasi.Config, args ...string) (string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	cfg.Args = append([]string{"sockcmd"}, args...)
	if cfg.Stdout == nil {
		cfg.Stdout = &out
	}
	cfg.Stderr = &errOut
	s := watigo.NewStore(c.e, wasi.WithConfig(cfg))
	defer s.Close()
	inst, err := c.pre.Instantiate(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	code, err := c.cmd.Run(ctx, inst)
	if err == nil && code != 0 {
		t.Fatalf("%v: exit code %d, stderr %q", args, code, errOut.String())
	}
	return strings.TrimSuffix(out.String(), "\n"), err
}

func (c *sockCmd) ok(t *testing.T, cfg wasi.Config, args ...string) string {
	t.Helper()
	out, err := c.run(t, context.Background(), cfg, args...)
	if err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	return out
}

// loopbackOnly is the host's network, limited to its loopback addresses.
var loopbackOnly = func() wasi.Network {
	loopback := wasi.AllowPrefixes(netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128"))
	return filterNetwork(wasi.HostNetwork{}, wasi.NetworkFilterPolicy{Bind: loopback, Connect: loopback, Accept: loopback})
}()

// filterNetwork is wasi.NewFilteredNetwork's network, which n mustn't be
// nil for.
func filterNetwork(n wasi.Network, policy wasi.NetworkFilterPolicy) wasi.Network {
	f, err := wasi.NewFilteredNetwork(n, policy)
	if err != nil {
		panic(err)
	}
	return f
}

// sockFamilies are the loopback addresses to test: IPv6's if the host
// has it.
func sockFamilies() []string {
	if ln, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		ln.Close()
		return []string{"127.0.0.1", "::1"}
	}
	return []string{"127.0.0.1"}
}

func tcpEcho(t *testing.T, ip string) string {
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				io.Copy(c, c)
				c.(*net.TCPConn).CloseWrite()
			}()
		}
	}()
	return ln.Addr().String()
}

func udpEcho(t *testing.T, ip string) string {
	pc, err := net.ListenPacket("udp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		b := make([]byte, 1<<16)
		for {
			n, from, err := pc.ReadFrom(b)
			if err != nil {
				return
			}
			pc.WriteTo(b[:n], from)
		}
	}()
	return pc.LocalAddr().String()
}

// lineWriter passes on what's written to it, line by line.
type lineWriter struct {
	mu    sync.Mutex
	buf   []byte
	lines chan string
}

func (w *lineWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, b...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			return len(b), nil
		}
		w.lines <- string(w.buf[:i])
		w.buf = w.buf[i+1:]
	}
}

func (w *lineWriter) next(t *testing.T) string {
	t.Helper()
	select {
	case l := <-w.lines:
		return l
	case <-time.After(10 * time.Second):
		t.Fatal("no line from the program")
		return ""
	}
}

func TestSocketsCommand(t *testing.T) {
	c := newSockCmd(t)
	for _, ip := range sockFamilies() {
		t.Run("tcp-echo "+ip, func(t *testing.T) {
			if out := c.ok(t, wasi.Config{Network: loopbackOnly}, "tcp-echo", tcpEcho(t, ip), "hello"); out != "hello true true" {
				t.Errorf("%q", out)
			}
		})
		t.Run("udp-echo "+ip, func(t *testing.T) {
			if out := c.ok(t, wasi.Config{Network: loopbackOnly}, "udp-echo", net.JoinHostPort(ip, "0"), udpEcho(t, ip), "ping"); out != "ping true ping!" {
				t.Errorf("%q", out)
			}
		})
		t.Run("tcp-serve "+ip, func(t *testing.T) {
			lines := &lineWriter{lines: make(chan string, 4)}
			done := make(chan error, 1)
			go func() {
				_, err := c.run(t, context.Background(), wasi.Config{Network: loopbackOnly, Stdout: lines}, "tcp-serve", net.JoinHostPort(ip, "0"))
				done <- err
			}()
			addr, ok := strings.CutPrefix(lines.next(t), "listening ")
			if !ok {
				t.Fatal("not listening")
			}
			conn, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.Write([]byte("abc"))
			conn.(*net.TCPConn).CloseWrite()
			if b, err := io.ReadAll(conn); string(b) != "ABC" || err != nil {
				t.Errorf("read %q, %v", b, err)
			}
			if l := lines.next(t); l != "served 3 from "+ip {
				t.Errorf("%q", l)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("denied", func(t *testing.T) {
		addr := tcpEcho(t, "127.0.0.1")
		for _, args := range [][]string{
			{"tcp-connect", addr},
			{"tcp-bind", "127.0.0.1:0"},
			{"udp-send", "127.0.0.1:0", "127.0.0.1:9"},
		} {
			if out := c.ok(t, wasi.Config{}, args...); out != "error PermissionDenied" {
				t.Errorf("%v without a network: %q", args, out)
			}
		}
		// loopbackOnly allows binding, listening and sending only on
		// loopback.
		if out := c.ok(t, wasi.Config{Network: loopbackOnly}, "tcp-bind", "0.0.0.0:0"); out != "error PermissionDenied" {
			t.Errorf("tcp-bind 0.0.0.0: %q", out)
		}
		if out := c.ok(t, wasi.Config{Network: loopbackOnly}, "udp-send", "0.0.0.0:0", "192.0.2.1:9"); out != "error PermissionDenied" {
			t.Errorf("udp-send 192.0.2.1: %q", out)
		}
		if out := c.ok(t, wasi.Config{Network: loopbackOnly}, "tcp-bind", "127.0.0.1:0"); out != "ok 127.0.0.1" {
			t.Errorf("tcp-bind 127.0.0.1: %q", out)
		}
	})
	t.Run("refused", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		ln.Close()
		if out := c.ok(t, wasi.Config{Network: loopbackOnly}, "tcp-connect", addr); out != "error ConnectionRefused" {
			t.Errorf("%q", out)
		}
	})
	t.Run("lookup", func(t *testing.T) {
		n := &namedNetwork{hosts: map[string][]netip.Addr{
			"db.test": {netip.MustParseAddr("10.0.0.7"), netip.MustParseAddr("2001:db8::7")},
		}}
		cfg := wasi.Config{Network: filterNetwork(n, wasi.NetworkFilterPolicy{Lookup: func(context.Context, string) error { return nil }})}
		if out := c.ok(t, cfg, "lookup", "db.test"); out != "10.0.0.7,2001:db8::7" {
			t.Errorf("db.test: %q", out)
		}
		if out := c.ok(t, cfg, "lookup", "127.0.0.1"); out != "127.0.0.1" {
			t.Errorf("127.0.0.1: %q", out)
		}
		if out := c.ok(t, cfg, "lookup", "nope.test"); !strings.HasPrefix(out, "error ") {
			t.Errorf("nope.test: %q", out)
		}
		if out := c.ok(t, wasi.Config{Network: filterNetwork(n, wasi.NetworkFilterPolicy{})}, "lookup", "db.test"); !strings.HasPrefix(out, "error ") {
			t.Errorf("denied: %q", out)
		}
	})
	t.Run("limit", func(t *testing.T) {
		cfg := wasi.Config{Network: loopbackOnly, Limits: wasi.Limits{Sockets: wasi.SocketLimits{MaxOpen: 3}}}
		if out := c.ok(t, cfg, "tcp-many", tcpEcho(t, "127.0.0.1"), "5"); !strings.HasPrefix(out, "3 error ") {
			t.Errorf("%q", out)
		}
	})
	// A listener the program holds is closed with its store.
	t.Run("store close", func(t *testing.T) {
		lines := &lineWriter{lines: make(chan string, 4)}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := c.run(t, ctx, wasi.Config{Network: loopbackOnly, Stdout: lines}, "tcp-serve", "127.0.0.1:0")
			done <- err
		}()
		addr, _ := strings.CutPrefix(lines.next(t), "listening ")
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("run: %v, want it cancelled", err)
		}
		if conn, err := net.Dial("tcp", addr); err == nil {
			conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, err := bufio.NewReader(conn).ReadByte()
			conn.Close()
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				t.Error("the listener outlived its store")
			}
		}
	})
}

// namedNetwork is the host's network with names of its own.
type namedNetwork struct {
	wasi.HostNetwork
	hosts map[string][]netip.Addr
}

func (n *namedNetwork) LookupNetIP(ctx context.Context, host string) ([]netip.Addr, error) {
	if a, ok := n.hosts[host]; ok {
		return a, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}
