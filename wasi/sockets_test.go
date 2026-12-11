//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/internal/testenv"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/io/poll"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/io/streams"
	instancenetwork "github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/instance-network"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/network"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/tcp"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/udp"
)

// These tests drive the wasi:sockets implementation directly, against
// loopback servers; sockcmd_test.go runs a Rust program through it.

var (
	sockAllowAll = AllowPrefixes(netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("::/0"))
	sockLoopback = AllowPrefixes(netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128"))
	sockCtx      = context.Background()
	anyNet       network.Network // the network argument, which the implementation doesn't use
)

// sockNet is n (the host's network, if nil) limited to the addresses
// check allows, and any name.
func sockNet(n Network, check AddrCheck) Network {
	if n == nil {
		n = HostNetwork{}
	}
	return sockFilter(n, NetworkFilterPolicy{Bind: check, Connect: check, Accept: check, Lookup: func(context.Context, string) error { return nil }})
}

// sockFilter is NewFilteredNetwork's network, which n mustn't be nil for.
func sockFilter(n Network, policy NetworkFilterPolicy) Network {
	f, err := NewFilteredNetwork(n, policy)
	if err != nil {
		panic(err)
	}
	return f
}

// sockTestFamilies are the address families to test, by their loopback address:
// IPv6's if the host has it.
func sockTestFamilies(t *testing.T) []string {
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		return []string{"127.0.0.1"}
	}
	ln.Close()
	return []string{"127.0.0.1", "::1"}
}

func sockAddr(ip string, port uint16) netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr(ip), port)
}

func sockWITAddr(ip string, port uint16) network.IpSocketAddress {
	return addrPortToWIT(sockAddr(ip, port))
}

func wantSockCode(t *testing.T, what string, err error, want network.ErrorCode) {
	t.Helper()
	var code network.ErrorCode
	if !errors.As(err, &code) || code != want {
		t.Errorf("%s: got %v, want %v", what, err, want)
	}
}

func sockMustOK(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

// waitFor waits for p, failing t after 10s.
func sockWaitReady(t *testing.T, p poll.Pollable) {
	t.Helper()
	defer p.Close(sockCtx)
	ctx, cancel := context.WithTimeout(sockCtx, 10*time.Second)
	defer cancel()
	if v := trapOf(func() { waitReady(ctx, []*pollable{p.Impl().(*pollable)}) }); v != nil {
		t.Fatalf("waiting: %v", v)
	}
}

func sockIsReady(p poll.Pollable) bool {
	defer p.Close(sockCtx)
	return p.Impl().(*pollable).Ready(sockCtx)
}

func newTCP(t *testing.T, st *storeState, v6 bool) *tcpSocket {
	t.Helper()
	s, err := res1((*createSocketImpl)(st).CreateTcpSocket(sockCtx, familyOf(v6)))
	sockMustOK(t, "create-tcp-socket", err)
	return s.Impl().(*tcpSocket)
}

func newUDP(t *testing.T, st *storeState, v6 bool) *udpSocket {
	t.Helper()
	s, err := res1((*createSocketImpl)(st).CreateUdpSocket(sockCtx, familyOf(v6)))
	sockMustOK(t, "create-udp-socket", err)
	return s.Impl().(*udpSocket)
}

// connectTCP connects a socket to raddr, failing t if it can't.
func connectTCP(t *testing.T, st *storeState, raddr netip.AddrPort) (*tcpSocket, *readerStream, *writerStream) {
	t.Helper()
	s := newTCP(t, st, raddr.Addr().Is6())
	sockMustOK(t, "start-connect", res0(s.StartConnect(sockCtx, anyNet, addrPortToWIT(raddr))))
	sockWaitReady(t, s.Subscribe(sockCtx))
	in, out, err := res2(s.FinishConnect(sockCtx))
	sockMustOK(t, "finish-connect", err)
	return s, in.Impl().(*readerStream), out.Impl().(*writerStream)
}

// readToEnd reads s until it's closed.
func sockReadAll(t *testing.T, s *readerStream) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(sockCtx, 10*time.Second)
	defer cancel()
	var b []byte
	for {
		var r component.Result[[]uint8, streams.StreamError]
		if v := trapOf(func() { r = s.BlockingRead(ctx, 1<<16) }); v != nil {
			t.Fatalf("reading: %v", v)
		}
		if r.IsErr {
			if _, ok := r.Err.(streams.StreamErrorClosed); !ok {
				t.Fatalf("reading: %v", r.Err)
			}
			return string(b)
		}
		b = append(b, r.Ok...)
	}
}

// writeAll writes b to s as a program does: as much as check-write
// permits, waiting for room.
func sockWriteAll(t *testing.T, s *writerStream, b []byte) {
	t.Helper()
	for len(b) > 0 {
		n, err := res1(s.CheckWrite(sockCtx))
		sockMustOK(t, "check-write", err)
		if n == 0 {
			sockWaitReady(t, s.Subscribe(sockCtx))
			continue
		}
		k := min(int(n), len(b))
		sockMustOK(t, "write", res0(s.Write(sockCtx, b[:k])))
		b = b[k:]
	}
}

// echoServer serves TCP on ip: it sends back what it receives, and shuts
// down sending once the client has.
func tcpEchoServer(t *testing.T, ip string) netip.AddrPort {
	t.Helper()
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
	return ln.Addr().(*net.TCPAddr).AddrPort()
}

// freePort is a port nothing listens on, on ip.
func sockFreePort(t *testing.T, ip string) netip.AddrPort {
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	a := ln.Addr().(*net.TCPAddr).AddrPort()
	ln.Close()
	return a
}

// fakeNetwork is the host's network, recording what it's asked, with
// names of its own to look up. With hold set, Dial and LookupNetIP wait
// for it to be closed, or for their context.
type fakeNetwork struct {
	HostNetwork
	hosts map[string][]netip.Addr
	hold  chan struct{}

	mu       sync.Mutex
	calls    []string
	canceled int // calls that ended with their context
}

func (n *fakeNetwork) record(call string) {
	n.mu.Lock()
	n.calls = append(n.calls, call)
	n.mu.Unlock()
}

func (n *fakeNetwork) held(ctx context.Context) error {
	if n.hold == nil {
		return nil
	}
	select {
	case <-n.hold:
		return nil
	case <-ctx.Done():
		n.mu.Lock()
		n.canceled++
		n.mu.Unlock()
		return ctx.Err()
	}
}

func (n *fakeNetwork) Dial(ctx context.Context, network string, laddr, raddr netip.AddrPort) (net.Conn, error) {
	n.record("dial " + raddr.String())
	if err := n.held(ctx); err != nil {
		return nil, err
	}
	return n.HostNetwork.Dial(ctx, network, laddr, raddr)
}

func (n *fakeNetwork) Listen(ctx context.Context, network string, laddr netip.AddrPort, backlog int) (net.Listener, error) {
	n.record(fmt.Sprintf("listen %v %d", laddr, backlog))
	return n.HostNetwork.Listen(ctx, network, laddr, backlog)
}

func (n *fakeNetwork) ListenPacket(ctx context.Context, network string, laddr netip.AddrPort) (net.PacketConn, error) {
	n.record("listen-packet " + laddr.String())
	return n.HostNetwork.ListenPacket(ctx, network, laddr)
}

func (n *fakeNetwork) LookupNetIP(ctx context.Context, host string) ([]netip.Addr, error) {
	n.record("lookup " + host)
	if err := n.held(ctx); err != nil {
		return nil, err
	}
	if a, ok := n.hosts[host]; ok {
		return a, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

func (n *fakeNetwork) callsMade() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.calls)
}

func (n *fakeNetwork) cancels() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.canceled
}

// waitSockets waits for st to hold n sockets: closing them may finish in
// the background.
func waitSockets(t *testing.T, st *storeState, n int64) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); st.sockets.Load() != n; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the store holds %d sockets, want %d", st.sockets.Load(), n)
		}
	}
}

// ---------------------------------------------------------------------------

func TestSocketsDefine(t *testing.T) {
	l := component.NewLinker(testenv.MustEngine(t))
	defer l.Close()
	if err := Define(l); err != nil {
		t.Fatal(err)
	}
	// The sockets interfaces are defined: defining one again fails.
	if err := instancenetwork.Define(l, func(*watigo.Store) instancenetwork.Impl { return instanceNetworkImpl{} }); err == nil {
		t.Error("wasi:sockets/instance-network was not defined")
	}
}

// sockListen binds s to addr and listens, returning listen's error.
func sockListen(t *testing.T, s *tcpSocket, addr network.IpSocketAddress) error {
	t.Helper()
	sockMustOK(t, "start-bind", res0(s.StartBind(sockCtx, anyNet, addr)))
	sockMustOK(t, "finish-bind", res0(s.FinishBind(sockCtx)))
	if err := res0(s.StartListen(sockCtx)); err != nil {
		return err
	}
	return res0(s.FinishListen(sockCtx))
}

// sockConnectErr starts connecting s to addr, and returns finish-connect's
// error.
func sockConnectErr(t *testing.T, s *tcpSocket, addr network.IpSocketAddress) error {
	t.Helper()
	sockMustOK(t, "start-connect", res0(s.StartConnect(sockCtx, anyNet, addr)))
	sockWaitReady(t, s.Subscribe(sockCtx))
	_, _, err := res2(s.FinishConnect(sockCtx))
	return err
}

// Without a network, every use of it is denied.
func TestSocketsNoNetwork(t *testing.T) {
	st := Config{}.newState()

	s := newTCP(t, st, false)
	wantSockCode(t, "listen", sockListen(t, s, sockWITAddr("127.0.0.1", 0)), network.ErrorCodeAccessDenied)
	s.Drop()
	s = newTCP(t, st, false)
	wantSockCode(t, "connect", sockConnectErr(t, s, sockWITAddr("127.0.0.1", 80)), network.ErrorCodeAccessDenied)
	wantSockCode(t, "local-address after", res0(s.LocalAddress(sockCtx)), network.ErrorCodeAccessDenied)
	s.Drop()

	u := newUDP(t, st, false)
	wantSockCode(t, "udp start-bind", res0(u.StartBind(sockCtx, anyNet, sockWITAddr("0.0.0.0", 0))), network.ErrorCodeAccessDenied)
	u.Drop()

	_, err := resolveAll(t, st, "example.com")
	wantSockCode(t, "lookup", err, network.ErrorCodePermanentResolverFailure)
	waitSockets(t, st, 0)
}

// A filtered network's nil checks deny what they check, before its
// network is asked; a client's bind isn't checked.
func TestFilteredNetworkNilChecks(t *testing.T) {
	fake := &fakeNetwork{}
	st := Config{Network: sockFilter(fake, NetworkFilterPolicy{})}.newState()

	s := newTCP(t, st, false)
	wantSockCode(t, "listen", sockListen(t, s, sockWITAddr("127.0.0.1", 0)), network.ErrorCodeAccessDenied)
	s.Drop()
	s = newTCP(t, st, false)
	wantSockCode(t, "connect", sockConnectErr(t, s, sockWITAddr("127.0.0.1", 80)), network.ErrorCodeAccessDenied)
	s.Drop()

	u := newUDP(t, st, false)
	wantSockCode(t, "udp bind to an address", res0(u.StartBind(sockCtx, anyNet, sockWITAddr("127.0.0.1", 0))), network.ErrorCodeAccessDenied)
	u.Drop()

	// Bound as a client, a UDP socket sends nothing and hears nothing.
	srv, _ := udpEchoServer(t, "127.0.0.1")
	u = newUDP(t, st, false)
	defer u.Drop()
	sockMustOK(t, "udp client bind", res0(u.StartBind(sockCtx, anyNet, sockWITAddr("0.0.0.0", 0))))
	sockMustOK(t, "finish-bind", res0(u.FinishBind(sockCtx)))
	in, out, err := res2(u.Stream(sockCtx, component.None[network.IpSocketAddress]()))
	sockMustOK(t, "stream", err)
	defer in.Close(sockCtx)
	defer out.Close(sockCtx)
	o := out.Impl().(*outgoingDatagrams)
	o.CheckSend(sockCtx)
	_, err = sockSendTo(o, []byte("x"), component.Some(addrPortToWIT(srv)))
	wantSockCode(t, "send", err, network.ErrorCodeAccessDenied)
	la, _ := res1(u.LocalAddress(sockCtx))
	if c, err := net.Dial("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(addrPortFromWIT(la).Port())))); err == nil {
		c.Write([]byte("unheard"))
		c.Close()
	}
	if ds, _ := res1(in.Impl().(*incomingDatagrams).Receive(sockCtx, 1)); len(ds) != 0 {
		t.Errorf("received %q", ds[0].Data)
	}

	_, err = resolveAll(t, st, "example.com")
	wantSockCode(t, "lookup", err, network.ErrorCodePermanentResolverFailure)

	if calls := fake.callsMade(); !slices.Equal(calls, []string{"listen-packet 0.0.0.0:0"}) {
		t.Errorf("the network was asked %q, want only the client bind", calls)
	}
}

// A filtered network needs a network to filter.
func TestNewFilteredNetworkNil(t *testing.T) {
	if n, err := NewFilteredNetwork(nil, NetworkFilterPolicy{Connect: sockAllowAll}); err == nil || n != nil {
		t.Errorf("NewFilteredNetwork(nil): %v, %v; want an error", n, err)
	}
}

// Listening needs an Accept check: without one, no connection could be
// accepted.
func TestFilteredNetworkListenNeedsAccept(t *testing.T) {
	st := Config{Network: sockFilter(HostNetwork{}, NetworkFilterPolicy{Bind: sockLoopback})}.newState()
	s := newTCP(t, st, false)
	defer s.Drop()
	wantSockCode(t, "listen", sockListen(t, s, sockWITAddr("127.0.0.1", 0)), network.ErrorCodeAccessDenied)
}

// A check's error-code reaches the program as it is.
func TestFilteredNetworkErrorCode(t *testing.T) {
	deny := func(ctx context.Context, nw string, addr netip.AddrPort) error {
		return fmt.Errorf("no %s to %v: %w", nw, addr, network.ErrorCodeRemoteUnreachable)
	}
	st := Config{Network: sockFilter(HostNetwork{}, NetworkFilterPolicy{
		Bind:    deny,
		Connect: deny,
		Lookup: func(ctx context.Context, name string) error {
			return fmt.Errorf("no: %w", network.ErrorCodeTemporaryResolverFailure)
		},
	})}.newState()
	s := newTCP(t, st, false)
	wantSockCode(t, "listen", sockListen(t, s, sockWITAddr("127.0.0.1", 0)), network.ErrorCodeRemoteUnreachable)
	s.Drop()
	s = newTCP(t, st, false)
	wantSockCode(t, "connect", sockConnectErr(t, s, sockWITAddr("127.0.0.1", 80)), network.ErrorCodeRemoteUnreachable)
	s.Drop()
	_, err := resolveAll(t, st, "example.com")
	wantSockCode(t, "lookup", err, network.ErrorCodeTemporaryResolverFailure)
}

// sockChecks allow everything, recording what they're asked.
type sockChecks struct {
	mu    sync.Mutex
	asked []string
}

func (c *sockChecks) record(what string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked = append(c.asked, what)
}

func (c *sockChecks) check(kind string) AddrCheck {
	return func(ctx context.Context, nw string, addr netip.AddrPort) error {
		c.record(kind + " " + nw + " " + addr.String())
		return nil
	}
}

func (c *sockChecks) network(n Network) Network {
	return sockFilter(n, NetworkFilterPolicy{
		Bind:    c.check("bind"),
		Connect: c.check("connect"),
		Accept:  c.check("accept"),
		Lookup: func(ctx context.Context, name string) error {
			c.record("lookup " + name)
			return nil
		},
	})
}

func (c *sockChecks) takeAsked() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := c.asked
	c.asked = nil
	return a
}

// Each use is checked once, by what it is: a client's bind isn't.
func TestFilteredNetworkChecks(t *testing.T) {
	checks := &sockChecks{}
	st := Config{Network: checks.network(HostNetwork{})}.newState()
	srv := tcpEchoServer(t, "127.0.0.1")

	// Connecting unbound, or bound as a client, checks only the remote.
	s, in, out := connectTCP(t, st, srv)
	in.Drop()
	out.Drop()
	s.Drop()
	if got, want := checks.takeAsked(), []string{"connect tcp4 " + srv.String()}; !slices.Equal(got, want) {
		t.Errorf("connect asked %q, want %q", got, want)
	}
	s = newTCP(t, st, false)
	sockMustOK(t, "start-bind", res0(s.StartBind(sockCtx, anyNet, sockWITAddr("127.0.0.1", 0))))
	sockMustOK(t, "finish-bind", res0(s.FinishBind(sockCtx)))
	sockMustOK(t, "connect", sockConnectErr(t, s, addrPortToWIT(srv)))
	s.Drop()
	if got, want := checks.takeAsked(), []string{"bind tcp4 127.0.0.1:0", "connect tcp4 " + srv.String()}; !slices.Equal(got, want) {
		t.Errorf("bound connect asked %q, want %q", got, want)
	}

	// Listening checks the local address; each connection, its peer.
	s = newTCP(t, st, false)
	defer s.Drop()
	sockMustOK(t, "listen", sockListen(t, s, sockWITAddr("127.0.0.1", 0)))
	la, _ := res1(s.LocalAddress(sockCtx))
	c, err := net.Dial("tcp", addrPortFromWIT(la).String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	sockWaitReady(t, s.Subscribe(sockCtx))
	a, ain, aout, err := sockRes3(s.Accept(sockCtx))
	sockMustOK(t, "accept", err)
	a.Close(sockCtx)
	ain.Close(sockCtx)
	aout.Close(sockCtx)
	if got, want := checks.takeAsked(), []string{"bind tcp4 127.0.0.1:0", "accept tcp4 " + c.LocalAddr().String()}; !slices.Equal(got, want) {
		t.Errorf("listen asked %q, want %q", got, want)
	}

	// Each datagram is checked: where it goes, and where it came from.
	usrv, _ := udpEchoServer(t, "127.0.0.1")
	u := newUDP(t, st, false)
	defer u.Drop()
	sockMustOK(t, "udp bind", res0(u.StartBind(sockCtx, anyNet, sockWITAddr("0.0.0.0", 0))))
	sockMustOK(t, "finish-bind", res0(u.FinishBind(sockCtx)))
	uin, uout, err := res2(u.Stream(sockCtx, component.None[network.IpSocketAddress]()))
	sockMustOK(t, "stream", err)
	defer uin.Close(sockCtx)
	defer uout.Close(sockCtx)
	o := uout.Impl().(*outgoingDatagrams)
	o.CheckSend(sockCtx)
	if n, err := sockSendTo(o, []byte("ping"), component.Some(addrPortToWIT(usrv))); n != 1 || err != nil {
		t.Fatalf("send = %d, %v", n, err)
	}
	sockReceiveOne(t, uin.Impl().(*incomingDatagrams))
	if got, want := checks.takeAsked(), []string{"connect udp4 " + usrv.String(), "accept udp4 " + usrv.String()}; !slices.Equal(got, want) {
		t.Errorf("udp asked %q, want %q", got, want)
	}
}

// A socket's options reach the host socket through a filtered network's
// wrappers.
func TestFilteredNetworkUnwraps(t *testing.T) {
	f := sockNet(nil, sockLoopback)
	ln, err := f.Listen(sockCtx, "tcp4", sockAddr("127.0.0.1", 0), 8)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	pc, err := f.ListenPacket(sockCtx, "udp4", sockAddr("127.0.0.1", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	for _, c := range []any{ln, pc} {
		if _, ok := c.(syscall.Conn); ok {
			t.Errorf("%T is a syscall.Conn itself", c)
		}
		if _, ok := unwrapSocket[syscall.Conn](c); !ok {
			t.Errorf("%T doesn't unwrap to a syscall.Conn", c)
		}
	}
	if _, ok := unwrapSocket[interface{ SetReadBuffer(int) error }](pc); !ok {
		t.Errorf("%T doesn't unwrap to SetReadBuffer", pc)
	}
	if _, ok := unwrapSocket[syscall.Conn](struct{ net.Conn }{}); ok {
		t.Error("a struct without the method unwraps to it")
	}
}

// HostNetwork's IPv4 UDP sockets can't broadcast, as wasmtime's can't.
func TestHostNetworkNoBroadcast(t *testing.T) {
	pc, err := HostNetwork{}.ListenPacket(sockCtx, "udp4", sockAddr("127.0.0.1", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	var on bool
	if err := controlSocket(pc, func(fd uintptr) (err error) {
		on, err = broadcastOn(fd)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if on {
		t.Error("SO_BROADCAST is on")
	}
}

func TestTCPConnect(t *testing.T) {
	for _, ip := range sockTestFamilies(t) {
		t.Run(ip, func(t *testing.T) {
			st := Config{Network: sockNet(nil, sockLoopback)}.newState()
			srv := tcpEchoServer(t, ip)
			s, in, out := connectTCP(t, st, srv)
			if r, err := res1(s.RemoteAddress(sockCtx)); err != nil || addrPortFromWIT(r) != srv {
				t.Errorf("remote-address = %v, %v; want %v", r, err, srv)
			}
			if l, err := res1(s.LocalAddress(sockCtx)); err != nil || addrPortFromWIT(l).Addr() != srv.Addr() || addrPortFromWIT(l).Port() == 0 {
				t.Errorf("local-address = %v, %v", l, err)
			}
			msg := strings.Repeat("hello ", 50000) // more than the write buffer
			sockWriteAll(t, out, []byte(msg))
			sockMustOK(t, "blocking-flush", res0(out.BlockingFlush(sockCtx)))
			sockMustOK(t, "shutdown", res0(s.Shutdown(sockCtx, tcp.ShutdownTypeSend)))
			if _, err := res1(out.CheckWrite(sockCtx)); !errors.As(err, new(streams.StreamErrorClosed)) {
				t.Errorf("check-write after shutdown: %v, want closed", err)
			}
			if got := sockReadAll(t, in); got != msg {
				t.Errorf("echoed %d bytes, want %d", len(got), len(msg))
			}
			if st.sockets.Load() != 1 {
				t.Errorf("the store holds %d sockets, want 1", st.sockets.Load())
			}
			in.Drop()
			out.Drop()
			s.Drop()
			waitSockets(t, st, 0)
		})
	}
}

func TestTCPListenAccept(t *testing.T) {
	for _, ip := range sockTestFamilies(t) {
		t.Run(ip, func(t *testing.T) {
			fake := &fakeNetwork{}
			st := Config{Network: sockNet(fake, sockLoopback)}.newState()
			v6 := ip == "::1"
			s := newTCP(t, st, v6)
			sockMustOK(t, "set-listen-backlog-size", res0(s.SetListenBacklogSize(sockCtx, 7)))
			sockMustOK(t, "set-keep-alive-enabled", res0(s.SetKeepAliveEnabled(sockCtx, true)))
			sockMustOK(t, "start-bind", res0(s.StartBind(sockCtx, anyNet, sockWITAddr(ip, 0))))
			sockMustOK(t, "finish-bind", res0(s.FinishBind(sockCtx)))
			// Bound, the socket isn't yet: its port is 0 until it listens.
			if l, err := res1(s.LocalAddress(sockCtx)); err != nil || addrPortFromWIT(l) != sockAddr(ip, 0) {
				t.Errorf("local-address bound = %v, %v", l, err)
			}
			sockMustOK(t, "start-listen", res0(s.StartListen(sockCtx)))
			if !s.IsListening(sockCtx) {
				t.Error("not listening")
			}
			sockMustOK(t, "finish-listen", res0(s.FinishListen(sockCtx)))
			if calls := fake.callsMade(); len(calls) != 1 || !strings.HasSuffix(calls[0], " 7") {
				t.Errorf("network calls %q, want a listen with backlog 7", calls)
			}
			la, err := res1(s.LocalAddress(sockCtx))
			sockMustOK(t, "local-address", err)
			lap := addrPortFromWIT(la)
			if lap.Port() == 0 {
				t.Fatalf("listening on %v", lap)
			}

			_, _, _, err = sockRes3(s.Accept(sockCtx))
			wantSockCode(t, "accept before a client", err, network.ErrorCodeWouldBlock)
			c, err := net.Dial("tcp", lap.String())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			sockWaitReady(t, s.Subscribe(sockCtx))
			a, ain, aout, err := sockRes3(s.Accept(sockCtx))
			sockMustOK(t, "accept", err)
			as := a.Impl().(*tcpSocket)
			if r, _ := res1(as.RemoteAddress(sockCtx)); addrPortFromWIT(r) != c.LocalAddr().(*net.TCPAddr).AddrPort() {
				t.Errorf("accepted remote-address %v, want %v", r, c.LocalAddr())
			}
			if on, _ := res1(as.KeepAliveEnabled(sockCtx)); !on || as.AddressFamily(sockCtx) != familyOf(v6) {
				t.Error("the accepted socket didn't inherit the listener's options")
			}
			if st.sockets.Load() != 2 {
				t.Errorf("the store holds %d sockets, want 2", st.sockets.Load())
			}
			c.Write([]byte("hi"))
			c.(*net.TCPConn).CloseWrite()
			if got := sockReadAll(t, ain.Impl().(*readerStream)); got != "hi" {
				t.Errorf("read %q", got)
			}
			sockWriteAll(t, aout.Impl().(*writerStream), []byte("yo"))
			a.Close(sockCtx)
			ain.Close(sockCtx)
			aout.Close(sockCtx)
			if b, err := io.ReadAll(c); string(b) != "yo" || err != nil {
				t.Errorf("client read %q, %v", b, err)
			}
			s.Drop()
			waitSockets(t, st, 0)
		})
	}
}

func sockRes3[T, U, V any, E error](r component.Result[struct {
	F0 T
	F1 U
	F2 V
}, E]) (T, U, V, error) {
	return r.Ok.F0, r.Ok.F1, r.Ok.F2, res0(r)
}

// The state machine's errors, as wasmtime gives them.
func TestTCPStates(t *testing.T) {
	st := Config{Network: sockNet(nil, sockLoopback)}.newState()
	s := newTCP(t, st, false)
	defer s.Drop()
	wantSockCode(t, "finish-bind first", res0(s.FinishBind(sockCtx)), network.ErrorCodeNotInProgress)
	wantSockCode(t, "finish-connect first", res0(s.FinishConnect(sockCtx)), network.ErrorCodeNotInProgress)
	wantSockCode(t, "finish-listen first", res0(s.FinishListen(sockCtx)), network.ErrorCodeNotInProgress)
	wantSockCode(t, "start-listen unbound", res0(s.StartListen(sockCtx)), network.ErrorCodeInvalidState)
	wantSockCode(t, "local-address unbound", res0(s.LocalAddress(sockCtx)), network.ErrorCodeInvalidState)
	wantSockCode(t, "remote-address unconnected", res0(s.RemoteAddress(sockCtx)), network.ErrorCodeInvalidState)
	wantSockCode(t, "shutdown unconnected", res0(s.Shutdown(sockCtx, tcp.ShutdownTypeBoth)), network.ErrorCodeInvalidState)
	_, _, _, err := sockRes3(s.Accept(sockCtx))
	wantSockCode(t, "accept unlistening", err, network.ErrorCodeInvalidState)
	for _, a := range []string{"::1", "224.0.0.1", "255.255.255.255"} {
		wantSockCode(t, "start-bind "+a, res0(s.StartBind(sockCtx, anyNet, sockWITAddr(a, 0))), network.ErrorCodeInvalidArgument)
	}
	for _, a := range []netip.AddrPort{sockAddr("127.0.0.1", 0), sockAddr("0.0.0.0", 80), sockAddr("224.0.0.1", 80)} {
		wantSockCode(t, "start-connect "+a.String(), res0(s.StartConnect(sockCtx, anyNet, addrPortToWIT(a))), network.ErrorCodeInvalidArgument)
	}
	sockMustOK(t, "start-bind", res0(s.StartBind(sockCtx, anyNet, sockWITAddr("127.0.0.1", 0))))
	wantSockCode(t, "start-bind again", res0(s.StartBind(sockCtx, anyNet, sockWITAddr("127.0.0.1", 0))), network.ErrorCodeConcurrencyConflict)
	wantSockCode(t, "start-connect binding", res0(s.StartConnect(sockCtx, anyNet, sockWITAddr("127.0.0.1", 1))), network.ErrorCodeConcurrencyConflict)
	wantSockCode(t, "finish-connect binding", res0(s.FinishConnect(sockCtx)), network.ErrorCodeNotInProgress)
	sockMustOK(t, "finish-bind", res0(s.FinishBind(sockCtx)))
	wantSockCode(t, "start-bind bound", res0(s.StartBind(sockCtx, anyNet, sockWITAddr("127.0.0.1", 0))), network.ErrorCodeInvalidState)

	// A refused connection closes the socket, which reports why.
	sockMustOK(t, "start-connect", res0(s.StartConnect(sockCtx, anyNet, addrPortToWIT(sockFreePort(t, "127.0.0.1")))))
	wantSockCode(t, "start-listen connecting", res0(s.StartListen(sockCtx)), network.ErrorCodeConcurrencyConflict)
	wantSockCode(t, "options connecting", res0(s.KeepAliveEnabled(sockCtx)), network.ErrorCodeInvalidState)
	sockWaitReady(t, s.Subscribe(sockCtx))
	_, _, err = res2(s.FinishConnect(sockCtx))
	wantSockCode(t, "finish-connect", err, network.ErrorCodeConnectionRefused)
	wantSockCode(t, "start-connect closed", res0(s.StartConnect(sockCtx, anyNet, sockWITAddr("127.0.0.1", 1))), network.ErrorCodeInvalidState)
	wantSockCode(t, "remote-address closed", res0(s.RemoteAddress(sockCtx)), network.ErrorCodeConnectionRefused)
	wantSockCode(t, "options closed", res0(s.HopLimit(sockCtx)), network.ErrorCodeConnectionRefused)
	if st.sockets.Load() != 1 {
		t.Errorf("a closed socket: the store holds %d sockets, want 1", st.sockets.Load())
	}

	// IPv6 sockets take neither IPv4-mapped nor IPv4-compatible addresses.
	s6 := newTCP(t, st, true)
	defer s6.Drop()
	for _, a := range []string{"127.0.0.1", "::ffff:127.0.0.1", "::7f00:1", "ff02::1"} {
		wantSockCode(t, "v6 start-bind "+a, res0(s6.StartBind(sockCtx, anyNet, sockWITAddr(a, 0))), network.ErrorCodeInvalidArgument)
	}
}

// Options are checked and clamped as wasmtime does, and read back as set.
func TestTCPOptions(t *testing.T) {
	st := Config{Network: sockNet(nil, sockLoopback)}.newState()
	s := newTCP(t, st, false)
	defer s.Drop()
	get := func(name string, r component.Result[uint64, network.ErrorCode], want uint64) {
		t.Helper()
		if v, err := res1(r); err != nil || v != want {
			t.Errorf("%s = %d, %v; want %d", name, v, err, want)
		}
	}
	get("keep-alive-idle-time", s.KeepAliveIdleTime(sockCtx), defaultKeepIdle)
	get("receive-buffer-size", s.ReceiveBufferSize(sockCtx), defaultSocketBuffer)
	if v, _ := res1(s.HopLimit(sockCtx)); v != defaultHopLimit {
		t.Errorf("hop-limit = %d", v)
	}
	for name, r := range map[string]component.Result[struct{}, network.ErrorCode]{
		"set-keep-alive-idle-time 0": s.SetKeepAliveIdleTime(sockCtx, 0),
		"set-keep-alive-interval 0":  s.SetKeepAliveInterval(sockCtx, 0),
		"set-keep-alive-count 0":     s.SetKeepAliveCount(sockCtx, 0),
		"set-hop-limit 0":            s.SetHopLimit(sockCtx, 0),
		"set-receive-buffer-size 0":  s.SetReceiveBufferSize(sockCtx, 0),
		"set-send-buffer-size 0":     s.SetSendBufferSize(sockCtx, 0),
		"set-listen-backlog-size 0":  s.SetListenBacklogSize(sockCtx, 0),
	} {
		wantSockCode(t, name, res0(r), network.ErrorCodeInvalidArgument)
	}
	sockMustOK(t, "set-keep-alive-idle-time", res0(s.SetKeepAliveIdleTime(sockCtx, 1)))
	get("keep-alive-idle-time", s.KeepAliveIdleTime(sockCtx), 1e9)
	sockMustOK(t, "set-keep-alive-interval", res0(s.SetKeepAliveInterval(sockCtx, 1<<62)))
	get("keep-alive-interval", s.KeepAliveInterval(sockCtx), 32767e9)
	sockMustOK(t, "set-keep-alive-count", res0(s.SetKeepAliveCount(sockCtx, 1000)))
	if v, _ := res1(s.KeepAliveCount(sockCtx)); v != 127 {
		t.Errorf("keep-alive-count = %d, want 127", v)
	}
	sockMustOK(t, "set-send-buffer-size", res0(s.SetSendBufferSize(sockCtx, 1<<40)))
	get("send-buffer-size", s.SendBufferSize(sockCtx), 1<<31-1)
	sockMustOK(t, "set-listen-backlog-size", res0(s.SetListenBacklogSize(sockCtx, 1<<40)))
	if s.opts.backlog != 1<<31-1 {
		t.Errorf("backlog %d", s.opts.backlog)
	}

	// Set on a connected socket, options apply to its connection.
	srv := tcpEchoServer(t, "127.0.0.1")
	c, in, out := connectTCP(t, st, srv)
	defer func() { in.Drop(); out.Drop(); c.Drop() }()
	sockMustOK(t, "set-hop-limit", res0(c.SetHopLimit(sockCtx, 9)))
	if v, _ := res1(c.HopLimit(sockCtx)); v != 9 {
		t.Errorf("hop-limit = %d, want 9", v)
	}
	wantSockCode(t, "set-listen-backlog-size connected", res0(c.SetListenBacklogSize(sockCtx, 1)), network.ErrorCodeInvalidState)
}

// shutdown(receive) closes the input stream at once.
func TestTCPShutdownReceive(t *testing.T) {
	st := Config{Network: sockNet(nil, sockLoopback)}.newState()
	s, in, out := connectTCP(t, st, tcpEchoServer(t, "127.0.0.1"))
	defer func() { in.Drop(); out.Drop(); s.Drop() }()
	in.Read(sockCtx, 10) // starts a read
	sockMustOK(t, "shutdown", res0(s.Shutdown(sockCtx, tcp.ShutdownTypeReceive)))
	sockMustOK(t, "shutdown again", res0(s.Shutdown(sockCtx, tcp.ShutdownTypeReceive)))
	if !sockIsReady(in.Subscribe(sockCtx)) {
		t.Error("the input stream isn't ready")
	}
	if _, err := res1(in.Read(sockCtx, 10)); !errors.As(err, new(streams.StreamErrorClosed)) {
		t.Errorf("read after shutdown: %v, want closed", err)
	}
	sockMustOK(t, "write", res0(out.Write(sockCtx, []byte("x")))) // sending still works
}

// Writes don't wait for the peer to read: they buffer up to
// sockWriteLimit, and check-write says what's left. What's buffered is
// sent after the program drops the connection.
func TestTCPWritesDontWait(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	st := Config{Network: sockNet(nil, sockLoopback)}.newState()
	s, in, out := connectTCP(t, st, ln.Addr().(*net.TCPAddr).AddrPort())
	peer, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	// Write until the OS's buffers and ours are full: the peer doesn't
	// read.
	chunk := make([]byte, sockWriteLimit)
	written := 0
	for deadline := time.Now().Add(10 * time.Second); ; {
		n, err := res1(out.CheckWrite(sockCtx))
		sockMustOK(t, "check-write", err)
		if n == 0 {
			if sockIsReady(out.Subscribe(sockCtx)) {
				continue
			}
			// Full a while: sending is stuck on the peer.
			time.Sleep(50 * time.Millisecond)
			if n, _ := res1(out.CheckWrite(sockCtx)); n == 0 {
				break
			}
			continue
		}
		start := time.Now()
		sockMustOK(t, "write", res0(out.Write(sockCtx, chunk[:n])))
		if time.Since(start) > time.Second {
			t.Fatal("a write waited")
		}
		written += int(n)
		if time.Now().After(deadline) {
			t.Fatal("check-write never said full")
		}
	}
	if out.Flush(sockCtx).IsErr {
		t.Fatal("flush failed")
	}
	// Dropped, the connection still sends what it buffered, then closes.
	in.Drop()
	out.Drop()
	s.Drop()
	n, err := io.Copy(io.Discard, peer)
	if err != nil || int(n) != written {
		t.Errorf("the peer read %d bytes, %v; want %d", n, err, written)
	}
	waitSockets(t, st, 0)
}

// A listener's connection accepted ahead, which the program never takes,
// is closed with it.
func TestTCPDropClosesAccepted(t *testing.T) {
	st := Config{Network: sockNet(nil, sockLoopback)}.newState()
	s := newTCP(t, st, false)
	sockMustOK(t, "start-bind", res0(s.StartBind(sockCtx, anyNet, sockWITAddr("127.0.0.1", 0))))
	sockMustOK(t, "finish-bind", res0(s.FinishBind(sockCtx)))
	sockMustOK(t, "start-listen", res0(s.StartListen(sockCtx)))
	sockMustOK(t, "finish-listen", res0(s.FinishListen(sockCtx)))
	la, _ := res1(s.LocalAddress(sockCtx))
	c, err := net.Dial("tcp", addrPortFromWIT(la).String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	sockWaitReady(t, s.Subscribe(sockCtx)) // accepted ahead
	if st.sockets.Load() != 2 {
		t.Errorf("the store holds %d sockets, want 2", st.sockets.Load())
	}
	s.Drop()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var netErr net.Error
	if _, err := c.Read(make([]byte, 1)); err == nil || errors.As(err, &netErr) && netErr.Timeout() {
		t.Errorf("the client's read gave %v, want the connection closed", err)
	}
	waitSockets(t, st, 0)
}

// A dial in progress ends when the program drops its socket.
func TestTCPDropWhileConnecting(t *testing.T) {
	fake := &fakeNetwork{hold: make(chan struct{})}
	st := Config{Network: sockNet(fake, sockLoopback)}.newState()
	s := newTCP(t, st, false)
	sockMustOK(t, "start-connect", res0(s.StartConnect(sockCtx, anyNet, sockWITAddr("127.0.0.1", 9))))
	wantSockCode(t, "finish-connect", res0(s.FinishConnect(sockCtx)), network.ErrorCodeWouldBlock)
	if sockIsReady(s.Subscribe(sockCtx)) {
		t.Error("ready while connecting")
	}
	s.Drop()
	waitSockets(t, st, 0)
	if fake.cancels() != 1 {
		t.Errorf("%d dials cancelled, want 1", fake.cancels())
	}
}

// A connection the Accept check denies is reset, unseen by the program.
func TestTCPAcceptDenied(t *testing.T) {
	st := Config{Network: sockNet(nil, AllowPrefixes(netip.MustParsePrefix("127.0.0.1/32")))}.newState()
	s := newTCP(t, st, false)
	defer s.Drop()
	sockMustOK(t, "start-bind", res0(s.StartBind(sockCtx, anyNet, sockWITAddr("127.0.0.1", 0))))
	sockMustOK(t, "finish-bind", res0(s.FinishBind(sockCtx)))
	sockMustOK(t, "start-listen", res0(s.StartListen(sockCtx)))
	sockMustOK(t, "finish-listen", res0(s.FinishListen(sockCtx)))
	la, _ := res1(s.LocalAddress(sockCtx))
	// The client connects from 127.0.0.2: on Linux it can; elsewhere only
	// 127.0.0.1 is local, and the test can only check the allowed case.
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 2)}}
	if c, err := d.Dial("tcp", addrPortFromWIT(la).String()); err == nil {
		defer c.Close()
		_, _, _, err := sockRes3(s.Accept(sockCtx))
		wantSockCode(t, "accept", err, network.ErrorCodeWouldBlock)
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := c.Read(make([]byte, 1)); err == nil {
			t.Error("the denied client read something")
		}
	}
	c, err := net.Dial("tcp", addrPortFromWIT(la).String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	sockWaitReady(t, s.Subscribe(sockCtx))
	a, in, out, err := sockRes3(s.Accept(sockCtx))
	sockMustOK(t, "accept", err)
	a.Close(sockCtx)
	in.Close(sockCtx)
	out.Close(sockCtx)
}

func TestSocketLimits(t *testing.T) {
	st := Config{Network: sockNet(nil, sockLoopback), Limits: Limits{Sockets: SocketLimits{MaxOpen: 2}}}.newState()
	a, b := newTCP(t, st, false), newUDP(t, st, false)
	_, err := res1((*createSocketImpl)(st).CreateTcpSocket(sockCtx, network.IpAddressFamilyIpv4))
	wantSockCode(t, "third socket", err, network.ErrorCodeNewSocketLimit)
	_, err = res1((*createSocketImpl)(st).CreateUdpSocket(sockCtx, network.IpAddressFamilyIpv4))
	wantSockCode(t, "third socket", err, network.ErrorCodeNewSocketLimit)
	b.Drop()

	// A listener at the limit can't accept: it has no room to.
	sockMustOK(t, "start-bind", res0(a.StartBind(sockCtx, anyNet, sockWITAddr("127.0.0.1", 0))))
	sockMustOK(t, "finish-bind", res0(a.FinishBind(sockCtx)))
	sockMustOK(t, "start-listen", res0(a.StartListen(sockCtx)))
	sockMustOK(t, "finish-listen", res0(a.FinishListen(sockCtx)))
	c := newTCP(t, st, false)
	sockWaitReady(t, a.Subscribe(sockCtx))
	_, _, _, err = sockRes3(a.Accept(sockCtx))
	wantSockCode(t, "accept at the limit", err, network.ErrorCodeNewSocketLimit)
	c.Drop()
	_, _, _, err = sockRes3(a.Accept(sockCtx))
	wantSockCode(t, "accept with room", err, network.ErrorCodeWouldBlock)
	a.Drop()
	waitSockets(t, st, 0)

	// Lookups in flight.
	fake := &fakeNetwork{hold: make(chan struct{}), hosts: map[string][]netip.Addr{"a.test": {netip.MustParseAddr("10.0.0.1")}}}
	st = Config{Network: sockNet(fake, sockAllowAll), Limits: Limits{Sockets: SocketLimits{MaxLookups: 1}}}.newState()
	lookup := (*nameLookupImpl)(st)
	r1, err := res1(lookup.ResolveAddresses(sockCtx, anyNet, "a.test"))
	sockMustOK(t, "lookup", err)
	_, err = res1(lookup.ResolveAddresses(sockCtx, anyNet, "a.test"))
	wantSockCode(t, "second lookup", err, network.ErrorCodeTemporaryResolverFailure)
	if r, err := res1(lookup.ResolveAddresses(sockCtx, anyNet, "10.1.2.3")); err != nil {
		t.Errorf("an address, at the limit: %v", err)
	} else {
		r.Close(sockCtx)
	}
	close(fake.hold)
	sockWaitReady(t, r1.Impl().Subscribe(sockCtx))
	if st.lookups.Load() != 0 {
		t.Errorf("%d lookups in flight", st.lookups.Load())
	}
	r1.Close(sockCtx)
	r2, err := res1(lookup.ResolveAddresses(sockCtx, anyNet, "a.test"))
	sockMustOK(t, "lookup after", err)
	r2.Close(sockCtx)
}

// A lookup whose stream is dropped ends.
func TestLookupDropped(t *testing.T) {
	fake := &fakeNetwork{hold: make(chan struct{})}
	st := Config{Network: sockNet(fake, sockAllowAll)}.newState()
	r, err := res1((*nameLookupImpl)(st).ResolveAddresses(sockCtx, anyNet, "a.test"))
	sockMustOK(t, "lookup", err)
	r.Close(sockCtx)
	for deadline := time.Now().Add(5 * time.Second); st.lookups.Load() != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the lookup didn't end")
		}
	}
	if fake.cancels() != 1 {
		t.Errorf("%d lookups cancelled", fake.cancels())
	}
}

func resolveAll(t *testing.T, st *storeState, name string) ([]string, error) {
	t.Helper()
	r, err := res1((*nameLookupImpl)(st).ResolveAddresses(sockCtx, anyNet, name))
	if err != nil {
		return nil, err
	}
	defer r.Close(sockCtx)
	sockWaitReady(t, r.Impl().Subscribe(sockCtx))
	var out []string
	for {
		a, err := res1(r.Impl().(*resolveStream).ResolveNextAddress(sockCtx))
		if err != nil {
			return out, err
		}
		if !a.Some {
			return out, nil
		}
		switch a := a.Val.(type) {
		case network.IpAddressIpv4:
			out = append(out, netip.AddrFrom4([4]byte{a.Value.F0, a.Value.F1, a.Value.F2, a.Value.F3}).String())
		case network.IpAddressIpv6:
			out = append(out, ipv6FromWIT(a.Value).String())
		}
	}
}

func TestLookup(t *testing.T) {
	many := make([]netip.Addr, 300)
	for i := range many {
		many[i] = netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)})
	}
	fake := &fakeNetwork{hosts: map[string][]netip.Addr{
		"a.test":                {netip.MustParseAddr("::ffff:10.0.0.1"), netip.MustParseAddr("2001:db8::1")},
		"xn--bcher-kva.example": {netip.MustParseAddr("10.0.0.2")},
		"many.test":             many,
	}}
	checks := &sockChecks{}
	st := Config{Network: checks.network(fake)}.newState()
	longestLabel := strings.Repeat("a", 63) + ".test"
	longestName := strings.Repeat(strings.Repeat("a", 63)+".", 3) + strings.Repeat("a", 61) // 253 bytes
	for name, want := range map[string]string{
		"a.test":              "10.0.0.1,2001:db8::1", // IPv4-mapped addresses come unmapped
		"A.Test.":             "",                     // looked up as a.test.: not a fake host
		"Bücher.example":      "10.0.0.2",
		"b%C3%BCcher.example": "10.0.0.2",
		"127.0.0.1":           "127.0.0.1",
		"127.1":               "127.0.0.1",
		"0x7f.0.0.1":          "127.0.0.1",
		"2130706433":          "127.0.0.1",
		"::1":                 "::1",
		"[::1]":               "::1",
		"::ffff:1.2.3.4":      "1.2.3.4",
		// An IPv4 address may be longer than a DNS name.
		"0x" + strings.Repeat("0", 300) + "7f000001": "127.0.0.1",
		// DNS's longest label and name are looked up.
		longestLabel: "",
		longestName:  "",
	} {
		got, err := resolveAll(t, st, name)
		if name == "A.Test." || strings.HasPrefix(name, "aaa") {
			wantSockCode(t, name, err, network.ErrorCodeNameUnresolvable)
			continue
		}
		if err != nil || strings.Join(got, ",") != want {
			t.Errorf("%q: %q, %v; want %q", name, got, err, want)
		}
	}
	for _, name := range []string{"", "a b", "a/b", "exa%zzmple", "[::1", "[1.2.3.4]", "1.2.3.256", "1.2.3.4.5", "example.0x", "fe80::1%en0", "a\x00b"} {
		_, err := resolveAll(t, st, name)
		wantSockCode(t, fmt.Sprintf("%q", name), err, network.ErrorCodeInvalidArgument)
	}
	// Names too long for DNS are unresolvable without being looked up, nor
	// encoded: encoding this label would take minutes.
	var long strings.Builder
	for r := rune(0x4e00); r < 0x4e00+300_000; r++ {
		long.WriteRune(r)
	}
	for _, name := range []string{
		strings.Repeat("a", 64) + ".test",
		longestName + "a",
		strings.Repeat("ü", 64) + ".test",
		long.String() + ".test",
	} {
		_, err := resolveAll(t, st, name)
		wantSockCode(t, fmt.Sprintf("%.20q...", name), err, network.ErrorCodeNameUnresolvable)
	}
	_, err := resolveAll(t, st, "a/"+long.String())
	wantSockCode(t, "a long name with a slash", err, network.ErrorCodeInvalidArgument)
	if got, _ := resolveAll(t, st, "many.test"); len(got) != maxResolvedAddresses {
		t.Errorf("%d addresses, want %d", len(got), maxResolvedAddresses)
	}
	for _, name := range checks.takeAsked() {
		if !slices.Contains([]string{"lookup a.test", "lookup a.test.", "lookup xn--bcher-kva.example", "lookup many.test", "lookup " + longestLabel, "lookup " + longestName}, name) {
			t.Errorf("the Lookup check was asked %q", name)
		}
	}
	if slices.ContainsFunc(fake.callsMade(), func(c string) bool { return strings.Contains(c, "127") || strings.Contains(c, "::") }) {
		t.Errorf("addresses were looked up: %q", fake.callsMade())
	}

	// Before the answer, would-block.
	fake.hold = make(chan struct{})
	r, err := res1((*nameLookupImpl)(st).ResolveAddresses(sockCtx, anyNet, "a.test"))
	sockMustOK(t, "lookup", err)
	_, err = res1(r.Impl().(*resolveStream).ResolveNextAddress(sockCtx))
	wantSockCode(t, "resolve-next-address", err, network.ErrorCodeWouldBlock)
	close(fake.hold)
	sockWaitReady(t, r.Impl().Subscribe(sockCtx))
	r.Close(sockCtx)
}

func TestLookupErrorCode(t *testing.T) {
	for _, c := range []struct {
		err  error
		want network.ErrorCode
	}{
		{&net.DNSError{IsNotFound: true}, network.ErrorCodeNameUnresolvable},
		{&net.DNSError{IsTemporary: true}, network.ErrorCodeTemporaryResolverFailure},
		{&net.DNSError{IsTimeout: true}, network.ErrorCodeTemporaryResolverFailure},
		{fmt.Errorf("x: %w", network.ErrorCodePermanentResolverFailure), network.ErrorCodePermanentResolverFailure},
		{errors.New("other"), network.ErrorCodeNameUnresolvable},
	} {
		if got := lookupErrorCode(c.err); got != c.want {
			t.Errorf("%v: %v, want %v", c.err, got, c.want)
		}
	}
}

func TestPunycode(t *testing.T) {
	for in, want := range map[string]string{
		"bücher":     "bcher-kva",
		"münchen":    "mnchen-3ya",
		"ü":          "tda",
		"例え":         "r8jz45g",
		"παράδειγμα": "hxajbheg2az3al",
	} {
		if got, ok := punycode(in); !ok || got != want {
			t.Errorf("punycode(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
}

func TestSockErrorCode(t *testing.T) {
	op := func(errno syscall.Errno) error {
		return &net.OpError{Op: "dial", Err: fmt.Errorf("wrapped: %w", errno)}
	}
	for _, c := range []struct {
		err  error
		want network.ErrorCode
	}{
		{op(errsRefused[0]), network.ErrorCodeConnectionRefused},
		{op(errsReset[0]), network.ErrorCodeConnectionReset},
		{op(errsAborted[0]), network.ErrorCodeConnectionAborted},
		{op(errsTimedOut[0]), network.ErrorCodeTimeout},
		{op(errsUnroutable[0]), network.ErrorCodeRemoteUnreachable},
		{op(errsUnroutable[1]), network.ErrorCodeRemoteUnreachable},
		{op(errsDown[0]), network.ErrorCodeRemoteUnreachable},
		{op(errsAddrInUse[0]), network.ErrorCodeAddressInUse},
		{op(errsAddrNotAvail[0]), network.ErrorCodeAddressNotBindable},
		{op(errsAccess[0]), network.ErrorCodeAccessDenied},
		{op(errsMsgSize[0]), network.ErrorCodeDatagramTooLarge},
		{op(errsNoSockets[0]), network.ErrorCodeNewSocketLimit},
		{op(errsNoMemory[0]), network.ErrorCodeOutOfMemory},
		{op(errsNotSupported[0]), network.ErrorCodeNotSupported},
		{op(errsInvalid[0]), network.ErrorCodeInvalidArgument},
		{op(errsNotConnected[0]), network.ErrorCodeInvalidState},
		{context.DeadlineExceeded, network.ErrorCodeTimeout},
		{fmt.Errorf("policy: %w", network.ErrorCodeRemoteUnreachable), network.ErrorCodeRemoteUnreachable},
		{errors.New("other"), network.ErrorCodeUnknown},
	} {
		if got := sockErrorCode(c.err); got != c.want {
			t.Errorf("%v: %v, want %v", c.err, got, c.want)
		}
	}
	if got := bindErrorCode(op(errsNotSupported[len(errsNotSupported)-1])); got != network.ErrorCodeInvalidArgument {
		t.Errorf("binding, EAFNOSUPPORT is %v, want invalid-argument", got)
	}
	if errors.Is(sendError(op(errsBroken[0])), io.EOF) != true {
		t.Error("a broken connection's write doesn't close the stream")
	}
}

func TestAllowPrefixes(t *testing.T) {
	prefixes := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fe80::/10")}
	check := AllowPrefixes(prefixes...)
	prefixes[0] = netip.MustParsePrefix("11.0.0.0/8") // AllowPrefixes keeps its own copy
	for addr, ok := range map[string]bool{
		"10.1.1.1:80":         true,
		"11.1.1.1:80":         false,
		"0.0.0.0:0":           false,
		"[fe80::1%3]:53":      true, // the zone is ignored
		"[2001:db8::1]:53":    false,
		"[::ffff:10.0.0.1]:1": false, // an IPv4-mapped address isn't an IPv4 one
	} {
		if err := check(sockCtx, "tcp4", netip.MustParseAddrPort(addr)); (err == nil) != ok {
			t.Errorf("%s: %v", addr, err)
		}
	}
}

// udpEchoServer sends back each datagram it receives, to its sender.
func udpEchoServer(t *testing.T, ip string) (netip.AddrPort, net.PacketConn) {
	t.Helper()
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
	return pc.LocalAddr().(*net.UDPAddr).AddrPort(), pc
}

func sockReceiveOne(t *testing.T, in *incomingDatagrams) udp.IncomingDatagram {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		sockWaitReady(t, in.Subscribe(sockCtx))
		ds, err := res1(in.Receive(sockCtx, 5))
		sockMustOK(t, "receive", err)
		if len(ds) > 0 {
			return ds[0]
		}
	}
	t.Fatal("nothing received")
	return udp.IncomingDatagram{}
}

func sockSendTo(out *outgoingDatagrams, b []byte, to component.Option[network.IpSocketAddress]) (uint64, error) {
	out.CheckSend(sockCtx)
	return res1(out.Send(sockCtx, []udp.OutgoingDatagram{{Data: b, RemoteAddress: to}}))
}

func TestUDP(t *testing.T) {
	for _, ip := range sockTestFamilies(t) {
		t.Run(ip, func(t *testing.T) {
			st := Config{Network: sockNet(nil, sockLoopback)}.newState()
			srv, _ := udpEchoServer(t, ip)
			s := newUDP(t, st, ip == "::1")
			defer s.Drop()
			_, _, err := res2(s.Stream(sockCtx, component.None[network.IpSocketAddress]()))
			wantSockCode(t, "stream unbound", err, network.ErrorCodeInvalidState)
			wantSockCode(t, "local-address unbound", res0(s.LocalAddress(sockCtx)), network.ErrorCodeInvalidState)
			sockMustOK(t, "start-bind", res0(s.StartBind(sockCtx, anyNet, sockWITAddr(ip, 0))))
			wantSockCode(t, "start-bind again", res0(s.StartBind(sockCtx, anyNet, sockWITAddr(ip, 0))), network.ErrorCodeConcurrencyConflict)
			sockMustOK(t, "finish-bind", res0(s.FinishBind(sockCtx)))
			wantSockCode(t, "start-bind bound", res0(s.StartBind(sockCtx, anyNet, sockWITAddr(ip, 0))), network.ErrorCodeInvalidState)
			if l, _ := res1(s.LocalAddress(sockCtx)); addrPortFromWIT(l).Port() == 0 {
				t.Errorf("local-address %v", l)
			}

			// Unlimited: each datagram goes to an address of its own.
			in, out, err := res2(s.Stream(sockCtx, component.None[network.IpSocketAddress]()))
			sockMustOK(t, "stream", err)
			if v := trapOf(func() { s.Stream(sockCtx, component.None[network.IpSocketAddress]()) }); v == nil {
				t.Error("stream with streams held didn't trap")
			}
			o := out.Impl().(*outgoingDatagrams)
			i := in.Impl().(*incomingDatagrams)
			if v := trapOf(func() { o.Send(sockCtx, []udp.OutgoingDatagram{{Data: []byte("x")}}) }); v == nil {
				t.Error("send without check-send didn't trap")
			}
			if n, _ := res1(o.CheckSend(sockCtx)); n != maxDatagrams {
				t.Errorf("check-send = %d", n)
			}
			if v := trapOf(func() { o.Send(sockCtx, make([]udp.OutgoingDatagram, maxDatagrams+1)) }); v == nil {
				t.Error("send of more than permitted didn't trap")
			}
			_, err = sockSendTo(o, []byte("x"), component.None[network.IpSocketAddress]())
			wantSockCode(t, "send without an address", err, network.ErrorCodeInvalidArgument)
			_, err = sockSendTo(o, []byte("x"), component.Some(addrPortToWIT(netip.AddrPortFrom(srv.Addr(), 0))))
			wantSockCode(t, "send to port 0", err, network.ErrorCodeInvalidArgument)
			_, err = sockSendTo(o, make([]byte, maxDatagramSize+1), component.Some(addrPortToWIT(srv)))
			wantSockCode(t, "send too large", err, network.ErrorCodeDatagramTooLarge)
			_, err = sockSendTo(o, []byte("x"), component.Some(sockWITAddr(map[bool]string{false: "10.0.0.1", true: "2001:db8::1"}[ip == "::1"], 9)))
			wantSockCode(t, "send denied", err, network.ErrorCodeAccessDenied)
			if ds, err := res1(i.Receive(sockCtx, 0)); len(ds) != 0 || err != nil {
				t.Errorf("receive 0 = %v, %v", ds, err)
			}
			if n, err := sockSendTo(o, []byte("ping"), component.Some(addrPortToWIT(srv))); n != 1 || err != nil {
				t.Fatalf("send = %d, %v", n, err)
			}
			d := sockReceiveOne(t, i)
			if string(d.Data) != "ping" || addrPortFromWIT(d.RemoteAddress) != srv {
				t.Errorf("received %q from %v", d.Data, d.RemoteAddress)
			}
			wantSockCode(t, "remote-address unlimited", res0(s.RemoteAddress(sockCtx)), network.ErrorCodeInvalidState)
			in.Close(sockCtx)
			out.Close(sockCtx)

			// Limited to the server: others' datagrams are dropped.
			in, out, err = res2(s.Stream(sockCtx, component.Some(addrPortToWIT(srv))))
			sockMustOK(t, "stream to the server", err)
			defer in.Close(sockCtx)
			defer out.Close(sockCtx)
			if r, err := res1(s.RemoteAddress(sockCtx)); err != nil || addrPortFromWIT(r) != srv {
				t.Errorf("remote-address %v, %v", r, err)
			}
			o, i = out.Impl().(*outgoingDatagrams), in.Impl().(*incomingDatagrams)
			_, err = sockSendTo(o, []byte("x"), component.Some(addrPortToWIT(sockFreePort(t, ip))))
			wantSockCode(t, "send elsewhere", err, network.ErrorCodeInvalidArgument)
			other, err := net.ListenPacket("udp", net.JoinHostPort(ip, "0"))
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			la, _ := res1(s.LocalAddress(sockCtx))
			other.WriteTo([]byte("stranger"), net.UDPAddrFromAddrPort(addrPortFromWIT(la)))
			time.Sleep(10 * time.Millisecond)
			if n, err := sockSendTo(o, []byte("pong"), component.None[network.IpSocketAddress]()); n != 1 || err != nil {
				t.Fatalf("send = %d, %v", n, err)
			}
			if d := sockReceiveOne(t, i); string(d.Data) != "pong" {
				t.Errorf("received %q", d.Data)
			}
		})
	}
}

// A UDP socket holds what it receives up to its bounds, and no more.
func TestUDPReceiveBounded(t *testing.T) {
	st := Config{Network: sockNet(nil, sockLoopback)}.newState()
	s := newUDP(t, st, false)
	defer s.Drop()
	sockMustOK(t, "start-bind", res0(s.StartBind(sockCtx, anyNet, sockWITAddr("127.0.0.1", 0))))
	in, out, err := res2(s.Stream(sockCtx, component.None[network.IpSocketAddress]()))
	sockMustOK(t, "stream", err)
	defer in.Close(sockCtx)
	defer out.Close(sockCtx)
	la, _ := res1(s.LocalAddress(sockCtx))
	c, err := net.Dial("udp", addrPortFromWIT(la).String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	waitReceived := func(n int) {
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			s.rx.mu.Lock()
			got, reading := len(s.rx.queue), s.rx.reading
			s.rx.mu.Unlock()
			if got == n && !reading {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("holding %d datagrams (reading %v), want %d", got, reading, n)
			}
		}
	}
	i := in.Impl().(*incomingDatagrams)
	i.Subscribe(sockCtx).Impl().(*pollable).Ready(sockCtx) // starts receiving
	for range 2 * maxDatagrams {
		c.Write([]byte("d"))
	}
	waitReceived(maxDatagrams)
	ds, err := res1(i.Receive(sockCtx, 1000))
	if err != nil || len(ds) != maxDatagrams {
		t.Fatalf("received %d, %v", len(ds), err)
	}
	waitReceived(maxDatagrams) // the rest, received once there was room
}

// A UDP socket's options are checked and clamped as a TCP socket's are,
// and apply to its host socket once it is bound.
func TestUDPOptions(t *testing.T) {
	st := Config{Network: sockNet(nil, sockLoopback)}.newState()
	s := newUDP(t, st, false)
	defer s.Drop()
	if f := s.AddressFamily(sockCtx); f != network.IpAddressFamilyIpv4 {
		t.Errorf("address-family = %v, want ipv4", f)
	}
	if v, _ := res1(s.UnicastHopLimit(sockCtx)); v != defaultHopLimit {
		t.Errorf("unicast-hop-limit = %d, want %d", v, defaultHopLimit)
	}
	for name, r := range map[string]component.Result[uint64, network.ErrorCode]{
		"receive-buffer-size": s.ReceiveBufferSize(sockCtx),
		"send-buffer-size":    s.SendBufferSize(sockCtx),
	} {
		if v, err := res1(r); err != nil || v != defaultSocketBuffer {
			t.Errorf("%s = %d, %v; want %d", name, v, err, defaultSocketBuffer)
		}
	}
	for name, r := range map[string]component.Result[struct{}, network.ErrorCode]{
		"set-unicast-hop-limit 0":   s.SetUnicastHopLimit(sockCtx, 0),
		"set-receive-buffer-size 0": s.SetReceiveBufferSize(sockCtx, 0),
		"set-send-buffer-size 0":    s.SetSendBufferSize(sockCtx, 0),
	} {
		wantSockCode(t, name, res0(r), network.ErrorCodeInvalidArgument)
	}

	// Set before binding, they're kept; set after, they reach the socket.
	sockMustOK(t, "set-unicast-hop-limit", res0(s.SetUnicastHopLimit(sockCtx, 7)))
	sockMustOK(t, "set-receive-buffer-size", res0(s.SetReceiveBufferSize(sockCtx, 1<<40)))
	sockMustOK(t, "start-bind", res0(s.StartBind(sockCtx, anyNet, sockWITAddr("127.0.0.1", 0))))
	sockMustOK(t, "finish-bind", res0(s.FinishBind(sockCtx)))
	wantSockCode(t, "finish-bind again", res0(s.FinishBind(sockCtx)), network.ErrorCodeNotInProgress)
	sockMustOK(t, "set-unicast-hop-limit bound", res0(s.SetUnicastHopLimit(sockCtx, 9)))
	sockMustOK(t, "set-send-buffer-size bound", res0(s.SetSendBufferSize(sockCtx, 4096)))
	if v, _ := res1(s.UnicastHopLimit(sockCtx)); v != 9 {
		t.Errorf("unicast-hop-limit = %d, want 9", v)
	}
	if v, _ := res1(s.ReceiveBufferSize(sockCtx)); v != 1<<31-1 {
		t.Errorf("receive-buffer-size = %d, want %d", v, 1<<31-1)
	}
	if v, _ := res1(s.SendBufferSize(sockCtx)); v != 4096 {
		t.Errorf("send-buffer-size = %d, want 4096", v)
	}

	// None of a UDP socket's own operations wait, nor does sending.
	if p := s.Subscribe(sockCtx); !sockIsReady(p) {
		t.Error("udp-socket's pollable isn't ready")
	}
	in, out, err := res2(s.Stream(sockCtx, component.None[network.IpSocketAddress]()))
	sockMustOK(t, "stream", err)
	defer in.Close(sockCtx)
	defer out.Close(sockCtx)
	if p := out.Impl().(*outgoingDatagrams).Subscribe(sockCtx); !sockIsReady(p) {
		t.Error("outgoing-datagram-stream's pollable isn't ready")
	}
}

// A connection the Accept check denies is reset and never reaches the
// program; the listener goes on to the next.
func TestFilteredNetworkAcceptReset(t *testing.T) {
	var accepts atomic.Int32
	denyFirst := func(ctx context.Context, nw string, addr netip.AddrPort) error {
		if accepts.Add(1) == 1 {
			return errors.New("not the first")
		}
		return nil
	}
	st := Config{Network: sockFilter(HostNetwork{}, NetworkFilterPolicy{Bind: sockLoopback, Accept: denyFirst})}.newState()
	s := newTCP(t, st, false)
	defer s.Drop()
	sockMustOK(t, "listen", sockListen(t, s, sockWITAddr("127.0.0.1", 0)))
	la, _ := res1(s.LocalAddress(sockCtx))
	denied, err := net.Dial("tcp", addrPortFromWIT(la).String())
	if err != nil {
		t.Fatal(err)
	}
	defer denied.Close()
	_, _, _, err = sockRes3(s.Accept(sockCtx))
	wantSockCode(t, "accept before any is allowed", err, network.ErrorCodeWouldBlock)
	denied.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := denied.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("the denied client's read: %v, want a reset or EOF", err)
	}
	allowed, err := net.Dial("tcp", addrPortFromWIT(la).String())
	if err != nil {
		t.Fatal(err)
	}
	defer allowed.Close()
	sockWaitReady(t, s.Subscribe(sockCtx))
	a, in, out, err := sockRes3(s.Accept(sockCtx))
	sockMustOK(t, "accept", err)
	if r, _ := res1(a.Impl().(*tcpSocket).RemoteAddress(sockCtx)); addrPortFromWIT(r).String() != allowed.LocalAddr().String() {
		t.Errorf("accepted %v, want %v", r, allowed.LocalAddr())
	}
	a.Close(sockCtx)
	in.Close(sockCtx)
	out.Close(sockCtx)
}
