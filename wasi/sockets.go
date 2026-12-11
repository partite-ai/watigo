//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"syscall"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	instancenetwork "github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/instance-network"
	ipnamelookup "github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/ip-name-lookup"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/network"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/tcp"
	tcpcreatesocket "github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/tcp-create-socket"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/udp"
	udpcreatesocket "github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/udp-create-socket"
)

// Network is the network a program's sockets use: the host's (HostNetwork),
// a userspace network stack, or a fake for tests, as Config.Network gives
// it. A Network decides what the program may reach: HostNetwork reaches
// whatever the host does, and a filtered one wrapping it
// (NewFilteredNetwork) reaches what its policy allows. An error with a
// network.ErrorCode in its chain reaches the program as that code, so a
// Network refusing something returns, for example,
// fmt.Errorf("policy: %w", network.ErrorCodeAccessDenied).
//
// network is "tcp4", "tcp6", "udp4" or "udp6", matching the addresses'
// family. The program's IPv6 sockets are IPv6 only, as WASI has them
// (IPV6_V6ONLY): a Network mustn't reach IPv4 addresses through them, as
// Go's do for "tcp6" and "udp6". Its methods are called from background
// goroutines, so it must be safe for concurrent use. ctx carries the
// values of the program's call that started the operation; it may end
// before the operation does, which is cancelled through ctx only when the
// program drops what it was for.
//
// What the program sets of a socket's options is applied to a connection,
// listener or packet connection through its optional methods, as
// *net.TCPConn has them (SetKeepAliveConfig, SetReadBuffer,
// SetWriteBuffer, and SyscallConn for the hop limit and the backlog), or
// those of what it wraps, found through an Unwrap method returning a
// net.Conn, net.Listener or net.PacketConn. CloseRead and CloseWrite shut
// a connection down, and SetLinger(0) resets one. One without them still
// works.
type Network interface {
	// Dial connects to raddr, from laddr if it is valid (with an ephemeral
	// port if its port is 0) and from any local address if not.
	Dial(ctx context.Context, network string, laddr, raddr netip.AddrPort) (net.Conn, error)
	// Listen listens on laddr, with an ephemeral port if its port is 0.
	// backlog is the length of its queue of connections not yet accepted.
	Listen(ctx context.Context, network string, laddr netip.AddrPort, backlog int) (net.Listener, error)
	// ListenPacket binds a datagram socket to laddr.
	ListenPacket(ctx context.Context, network string, laddr netip.AddrPort) (net.PacketConn, error)
	// LookupNetIP looks up host's IP addresses. host is a host name in
	// ASCII (IDNA's form), lower-cased: IP addresses the program gives as
	// names aren't looked up.
	LookupNetIP(ctx context.Context, host string) ([]netip.Addr, error)
}

// HostNetwork is the host's network, through package net, unfiltered: a
// program given it reaches whatever the host does. NewFilteredNetwork
// limits that. Its connections have TCP keep-alive off (Go's dialers and
// listeners would turn it on), as the program sees them until it sets it.
// Its UDP sockets can't broadcast (Go's would), as wasmtime's can't:
// sending to a broadcast address fails with access-denied.
type HostNetwork struct{}

func (HostNetwork) Dial(ctx context.Context, network string, laddr, raddr netip.AddrPort) (net.Conn, error) {
	d := net.Dialer{KeepAlive: -1}
	if laddr.IsValid() {
		d.LocalAddr = net.TCPAddrFromAddrPort(laddr)
		if laddr.Port() != 0 {
			d.Control = reuseAddrControl
		}
	}
	return d.DialContext(ctx, network, raddr.String())
}

func (HostNetwork) Listen(ctx context.Context, network string, laddr netip.AddrPort, backlog int) (net.Listener, error) {
	lc := net.ListenConfig{KeepAlive: -1}
	ln, err := lc.Listen(ctx, network, laddr.String())
	if err != nil {
		return nil, err
	}
	// Go listens with the system's maximum backlog; listening again sets
	// the program's, where the OS allows.
	setListenBacklog(ln, backlog)
	return ln, nil
}

func (HostNetwork) ListenPacket(ctx context.Context, network string, laddr netip.AddrPort) (net.PacketConn, error) {
	lc := net.ListenConfig{Control: noBroadcastControl}
	return lc.ListenPacket(ctx, network, laddr.String())
}

// noBroadcastControl is a net.ListenConfig's Control turning off an IPv4
// UDP socket's SO_BROADCAST, which Go turns on (IPv6 has no broadcast).
func noBroadcastControl(network, address string, c syscall.RawConn) error {
	if network != "udp4" {
		return nil
	}
	var err error
	if cerr := c.Control(func(fd uintptr) { err = clearBroadcast(fd) }); cerr != nil {
		return cerr
	}
	return err
}

func (HostNetwork) LookupNetIP(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// AddrCheck is whether a program may use addr over network ("tcp4",
// "tcp6", "udp4" or "udp6"): nil allows it, and an error denies it. The
// program sees a denial as the network.ErrorCode in the error's chain if
// there is one, and otherwise as access-denied. It is called from
// background goroutines, so it must be safe for concurrent use.
type AddrCheck func(ctx context.Context, network string, addr netip.AddrPort) error

// NetworkFilterPolicy is what a filtered network (NewFilteredNetwork)
// allows: a nil check denies everything it checks, so a program reaches
// only what it is explicitly given. The checks run before the network is
// asked.
type NetworkFilterPolicy struct {
	// Bind checks the local addresses the program binds to: every
	// address it listens on, and an address it binds to before connecting
	// or sending datagrams, unless it is the unspecified address (0.0.0.0
	// or ::) with port 0, which is what a client binds to and reaches
	// nothing by itself.
	Bind AddrCheck
	// Connect checks the remote addresses the program reaches: those it
	// connects to, and each datagram's destination.
	Connect AddrCheck
	// Accept checks the remote addresses the program hears from: each
	// connection's, as it is accepted, and each datagram's sender. A
	// connection it denies is reset, and a datagram it denies dropped:
	// the program never sees them. With a nil Accept, listening fails, as
	// no connection could be accepted.
	Accept AddrCheck
	// Lookup checks the names the program looks up (see
	// Network.LookupNetIP). A denial with no network.ErrorCode in its
	// chain is permanent-resolver-failure, as wasmtime's denial is. A
	// name's lookups reach the host's resolver, and through it DNS
	// servers beyond the network's checks: a program allowed every
	// lookup can send what it likes in the names it looks up.
	Lookup func(ctx context.Context, name string) error
}

// errNilNetwork is NewFilteredNetwork's error for a nil network.
var errNilNetwork = errors.New("wasi: NewFilteredNetwork: the network is nil")

// NewFilteredNetwork returns n, limited to what policy allows:
//
//	cfg.Network, err = wasi.NewFilteredNetwork(wasi.HostNetwork{}, wasi.NetworkFilterPolicy{
//		Connect: wasi.AllowPrefixes(netip.MustParsePrefix("10.0.0.0/8")),
//	})
//
// It fails if n is nil.
func NewFilteredNetwork(n Network, policy NetworkFilterPolicy) (Network, error) {
	if n == nil {
		return nil, errNilNetwork
	}
	return &filteredNetwork{n: n, policy: policy}, nil
}

// filteredNetwork is NewFilteredNetwork's network.
type filteredNetwork struct {
	n      Network
	policy NetworkFilterPolicy
}

// errUnchecked is a filtered network's nil check's denial.
var errUnchecked = errors.New("wasi: the network filter policy has no check for it")

// checkAddr runs check, nil denying, and makes a denial an error with a
// network.ErrorCode in its chain: its own, or def.
func checkAddr(ctx context.Context, check AddrCheck, nw string, addr netip.AddrPort, def network.ErrorCode) error {
	err := errUnchecked
	if check != nil {
		err = check(ctx, nw, addr)
	}
	return withDenialCode(err, def)
}

// withDenialCode is err, if nil or with a network.ErrorCode in its chain,
// and otherwise err with def.
func withDenialCode(err error, def network.ErrorCode) error {
	var code network.ErrorCode
	if err == nil || errors.As(err, &code) {
		return err
	}
	return fmt.Errorf("%w: %w", def, err)
}

// clientBind is whether laddr is what a client binds to: none, or the
// unspecified address with port 0.
func clientBind(laddr netip.AddrPort) bool {
	return !laddr.IsValid() || laddr.Addr().IsUnspecified() && laddr.Port() == 0
}

func (f *filteredNetwork) Dial(ctx context.Context, nw string, laddr, raddr netip.AddrPort) (net.Conn, error) {
	if !clientBind(laddr) {
		if err := checkAddr(ctx, f.policy.Bind, nw, laddr, network.ErrorCodeAccessDenied); err != nil {
			return nil, err
		}
	}
	if err := checkAddr(ctx, f.policy.Connect, nw, raddr, network.ErrorCodeAccessDenied); err != nil {
		return nil, err
	}
	return f.n.Dial(ctx, nw, laddr, raddr)
}

func (f *filteredNetwork) Listen(ctx context.Context, nw string, laddr netip.AddrPort, backlog int) (net.Listener, error) {
	if err := checkAddr(ctx, f.policy.Bind, nw, laddr, network.ErrorCodeAccessDenied); err != nil {
		return nil, err
	}
	if f.policy.Accept == nil {
		return nil, withDenialCode(errUnchecked, network.ErrorCodeAccessDenied)
	}
	ln, err := f.n.Listen(ctx, nw, laddr, backlog)
	if err != nil {
		return nil, err
	}
	return &filteredListener{Listener: ln, ctx: context.WithoutCancel(ctx), nw: nw, accept: f.policy.Accept}, nil
}

func (f *filteredNetwork) ListenPacket(ctx context.Context, nw string, laddr netip.AddrPort) (net.PacketConn, error) {
	if !clientBind(laddr) {
		if err := checkAddr(ctx, f.policy.Bind, nw, laddr, network.ErrorCodeAccessDenied); err != nil {
			return nil, err
		}
	}
	pc, err := f.n.ListenPacket(ctx, nw, laddr)
	if err != nil {
		return nil, err
	}
	return &filteredPacketConn{PacketConn: pc, ctx: context.WithoutCancel(ctx), nw: nw, connect: f.policy.Connect, accept: f.policy.Accept}, nil
}

func (f *filteredNetwork) LookupNetIP(ctx context.Context, host string) ([]netip.Addr, error) {
	err := errUnchecked
	if f.policy.Lookup != nil {
		err = f.policy.Lookup(ctx, host)
	}
	if err != nil {
		return nil, withDenialCode(err, network.ErrorCodePermanentResolverFailure)
	}
	return f.n.LookupNetIP(ctx, host)
}

// filteredListener is a filtered network's listener: it resets the
// connections its Accept check denies, as wasmtime does, and returns the
// next.
type filteredListener struct {
	net.Listener
	ctx    context.Context // the Listen call's values
	nw     string
	accept AddrCheck
}

func (l *filteredListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		raddr := addrPortOf(c.RemoteAddr(), l.nw == "tcp6")
		if l.accept(l.ctx, l.nw, raddr) == nil {
			return c, nil
		}
		resetConn(c)
	}
}

func (l *filteredListener) Unwrap() net.Listener { return l.Listener }

// filteredPacketConn is a filtered network's packet connection: it sends
// only to destinations its Connect check allows, and drops datagrams from
// senders its Accept check denies.
type filteredPacketConn struct {
	net.PacketConn
	ctx             context.Context // the ListenPacket call's values
	nw              string
	connect, accept AddrCheck
}

func (pc *filteredPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		n, from, err := pc.PacketConn.ReadFrom(b)
		if err != nil {
			return n, from, err
		}
		if pc.accept != nil && pc.accept(pc.ctx, pc.nw, addrPortOf(from, pc.nw == "udp6")) == nil {
			return n, from, nil
		}
	}
}

func (pc *filteredPacketConn) WriteTo(b []byte, to net.Addr) (int, error) {
	if err := checkAddr(pc.ctx, pc.connect, pc.nw, addrPortOf(to, pc.nw == "udp6"), network.ErrorCodeAccessDenied); err != nil {
		return 0, err
	}
	return pc.PacketConn.WriteTo(b, to)
}

func (pc *filteredPacketConn) Unwrap() net.PacketConn { return pc.PacketConn }

// AllowPrefixes is an AddrCheck allowing the addresses in prefixes (any
// zone ignored) and denying others. With 0.0.0.0/0 and ::/0, it allows
// every address.
func AllowPrefixes(prefixes ...netip.Prefix) AddrCheck {
	prefixes = slices.Clone(prefixes)
	return func(ctx context.Context, network string, addr netip.AddrPort) error {
		a := addr.Addr().WithZone("")
		for _, pfx := range prefixes {
			if pfx.Contains(a) {
				return nil
			}
		}
		return errPrefixDenied
	}
}

var errPrefixDenied = errors.New("wasi: the address is in none of the allowed prefixes")

// ---------------------------------------------------------------------------
// The store's network.

// noNetwork is a nil Config.Network's: every use is denied.
type noNetwork struct{}

var errNoNetwork = errors.New("wasi: the program has no network: see Config.Network")

func (noNetwork) Dial(context.Context, string, netip.AddrPort, netip.AddrPort) (net.Conn, error) {
	return nil, withDenialCode(errNoNetwork, network.ErrorCodeAccessDenied)
}

func (noNetwork) Listen(context.Context, string, netip.AddrPort, int) (net.Listener, error) {
	return nil, withDenialCode(errNoNetwork, network.ErrorCodeAccessDenied)
}

func (noNetwork) ListenPacket(context.Context, string, netip.AddrPort) (net.PacketConn, error) {
	return nil, withDenialCode(errNoNetwork, network.ErrorCodeAccessDenied)
}

func (noNetwork) LookupNetIP(context.Context, string) ([]netip.Addr, error) {
	return nil, withDenialCode(errNoNetwork, network.ErrorCodePermanentResolverFailure)
}

// unwrapSocket finds T on c (a connection, listener or packet connection),
// or on what it wraps, through Unwrap methods.
func unwrapSocket[T any](c any) (T, bool) {
	for c != nil {
		if t, ok := c.(T); ok {
			return t, true
		}
		switch u := c.(type) {
		case interface{ Unwrap() net.Conn }:
			c = u.Unwrap()
		case interface{ Unwrap() net.Listener }:
			c = u.Unwrap()
		case interface{ Unwrap() net.PacketConn }:
			c = u.Unwrap()
		default:
			c = nil
		}
	}
	var zero T
	return zero, false
}

// reserveSocket counts one more socket against MaxOpen, if there's room.
// Whatever holds the socket at the end (the socket, its connection,
// listener or dial, a connection accepted ahead) calls releaseSocket once.
func (st *storeState) reserveSocket() bool {
	return addWithinLimit(&st.sockets, st.cfg.Limits.Sockets.MaxOpen)
}

func (st *storeState) releaseSocket() { st.sockets.Add(-1) }

// sockErrorCode classifies a network error as an error-code, as wasmtime
// classifies OS errors.
func sockErrorCode(err error) network.ErrorCode {
	var code network.ErrorCode
	if errors.As(err, &code) {
		return code
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		for _, c := range []struct {
			errs []syscall.Errno
			code network.ErrorCode
		}{
			{errsAccess, network.ErrorCodeAccessDenied},
			{errsAddrInUse, network.ErrorCodeAddressInUse},
			{errsAddrNotAvail, network.ErrorCodeAddressNotBindable},
			{errsTimedOut, network.ErrorCodeTimeout},
			{errsRefused, network.ErrorCodeConnectionRefused},
			{errsReset, network.ErrorCodeConnectionReset},
			{errsAborted, network.ErrorCodeConnectionAborted},
			{errsUnroutable, network.ErrorCodeRemoteUnreachable},
			{errsDown, network.ErrorCodeRemoteUnreachable},
			{errsMsgSize, network.ErrorCodeDatagramTooLarge},
			{errsNoMemory, network.ErrorCodeOutOfMemory},
			{errsNoSockets, network.ErrorCodeNewSocketLimit},
			{errsNotSupported, network.ErrorCodeNotSupported},
			{errsInvalid, network.ErrorCodeInvalidArgument},
			{errsNotConnected, network.ErrorCodeInvalidState},
		} {
			if slices.Contains(c.errs, errno) {
				return c.code
			}
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return network.ErrorCodeTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return network.ErrorCodeTimeout
	}
	return network.ErrorCodeUnknown
}

// bindErrorCode is sockErrorCode for binding: running out of ephemeral
// ports is address-in-use, and an address of the wrong family (which the
// checks before should have caught) is invalid-argument, as in wasmtime.
func bindErrorCode(err error) network.ErrorCode {
	var errno syscall.Errno
	if errors.As(err, &errno) && slices.Contains(errsNoPorts, errno) {
		return network.ErrorCodeAddressInUse
	}
	if code := sockErrorCode(err); code != network.ErrorCodeNotSupported {
		return code
	}
	return network.ErrorCodeInvalidArgument
}

// controlSocket runs f with c's host socket, if c (a connection, listener
// or packet connection) has one.
func controlSocket(c any, f func(fd uintptr) error) error {
	sc, ok := unwrapSocket[syscall.Conn](c)
	if !ok {
		return errors.ErrUnsupported
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return err
	}
	var ferr error
	if err := rc.Control(func(fd uintptr) { ferr = f(fd) }); err != nil {
		return err
	}
	return ferr
}

// ---------------------------------------------------------------------------
// Addresses.

// addrPortFromWIT is a WIT socket address as Go's. An IPv6 address's scope
// is its zone, by number; its flow label is dropped, as Go has no place
// for it.
func addrPortFromWIT(a network.IpSocketAddress) netip.AddrPort {
	switch a := a.(type) {
	case network.IpSocketAddressIpv4:
		v := a.Value.Address
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte{v.F0, v.F1, v.F2, v.F3}), a.Value.Port)
	case network.IpSocketAddressIpv6:
		ip := ipv6FromWIT(a.Value.Address)
		if a.Value.ScopeId != 0 {
			ip = ip.WithZone(strconv.FormatUint(uint64(a.Value.ScopeId), 10))
		}
		return netip.AddrPortFrom(ip, a.Value.Port)
	}
	return netip.AddrPort{}
}

func ipv6FromWIT(v network.Ipv6Address) netip.Addr {
	var b [16]byte
	for i, x := range []uint16{v.F0, v.F1, v.F2, v.F3, v.F4, v.F5, v.F6, v.F7} {
		b[2*i], b[2*i+1] = byte(x>>8), byte(x)
	}
	return netip.AddrFrom16(b)
}

// addrPortToWIT is a Go socket address as WIT's. A zone that isn't a
// number is looked up as an interface's name.
func addrPortToWIT(a netip.AddrPort) network.IpSocketAddress {
	ip := a.Addr()
	if ip.Is4() {
		b := ip.As4()
		return network.IpSocketAddressIpv4{Value: network.Ipv4SocketAddress{
			Port: a.Port(), Address: network.Ipv4Address{F0: b[0], F1: b[1], F2: b[2], F3: b[3]},
		}}
	}
	var scope uint32
	if z := ip.Zone(); z != "" {
		if n, err := strconv.ParseUint(z, 10, 32); err == nil {
			scope = uint32(n)
		} else if ifi, err := net.InterfaceByName(z); err == nil {
			scope = uint32(ifi.Index)
		}
	}
	return network.IpSocketAddressIpv6{Value: network.Ipv6SocketAddress{
		Port: a.Port(), Address: ipv6ToWIT(ip), ScopeId: scope,
	}}
}

func ipv6ToWIT(ip netip.Addr) network.Ipv6Address {
	b := ip.As16()
	w := func(i int) uint16 { return uint16(b[2*i])<<8 | uint16(b[2*i+1]) }
	return network.Ipv6Address{F0: w(0), F1: w(1), F2: w(2), F3: w(3), F4: w(4), F5: w(5), F6: w(6), F7: w(7)}
}

// ipToWIT is an IP address as WIT's, IPv4 if it is an IPv4-mapped one.
func ipToWIT(ip netip.Addr) network.IpAddress {
	ip = ip.Unmap()
	if ip.Is4() {
		b := ip.As4()
		return network.IpAddressIpv4{Value: network.Ipv4Address{F0: b[0], F1: b[1], F2: b[2], F3: b[3]}}
	}
	return network.IpAddressIpv6{Value: ipv6ToWIT(ip)}
}

// addrPortOf is a net.Addr's IP and port, unmapped on an IPv4 socket.
func addrPortOf(a net.Addr, v6 bool) netip.AddrPort {
	var ap netip.AddrPort
	switch a := a.(type) {
	case *net.TCPAddr:
		ap = a.AddrPort()
	case *net.UDPAddr:
		ap = a.AddrPort()
	case nil:
	default:
		ap, _ = netip.ParseAddrPort(a.String())
	}
	if !v6 {
		ap = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	}
	return ap
}

// validFamily is whether ip is of a socket's family. An IPv6 socket
// takes neither IPv4-mapped addresses nor the deprecated IPv4-compatible
// ones (::a.b.c.d), as in wasmtime.
func validFamily(ip netip.Addr, v6 bool) bool {
	if !v6 {
		return ip.Is4()
	}
	if !ip.Is6() || ip.Is4In6() {
		return false
	}
	b := ip.As16()
	compat := [12]byte(b[:12]) == [12]byte{}
	return !compat || ip.WithZone("") == netip.IPv6Unspecified() || ip.WithZone("") == netip.IPv6Loopback()
}

// validUnicast is whether ip is neither multicast nor IPv4's broadcast.
func validUnicast(ip netip.Addr) bool {
	ip = ip.Unmap()
	return !ip.IsMulticast() && ip != netip.AddrFrom4([4]byte{255, 255, 255, 255})
}

// validRemote is whether a is an address to connect or send to: neither
// unspecified nor port 0.
func validRemote(a netip.AddrPort) bool {
	return !a.Addr().Unmap().IsUnspecified() && a.Port() != 0
}

func familyOf(v6 bool) network.IpAddressFamily {
	if v6 {
		return network.IpAddressFamilyIpv6
	}
	return network.IpAddressFamilyIpv4
}

// netName is the Go network for a protocol, "tcp" or "udp", in a family.
func netName(proto string, v6 bool) string {
	if v6 {
		return proto + "6"
	}
	return proto + "4"
}

// ---------------------------------------------------------------------------
// Results.

func sockFail[T any](code network.ErrorCode) component.Result[T, network.ErrorCode] {
	return component.ResultError[T](code)
}

func sockOK[T any](v T) component.Result[T, network.ErrorCode] {
	return component.ResultOK[network.ErrorCode](v)
}

// sockDone is a result<_, error-code>: ok if err is nil, else its code.
func sockDone(err error) component.Result[struct{}, network.ErrorCode] {
	return errCase[network.ErrorCode](err)
}

// ---------------------------------------------------------------------------
// Socket options, as the program sets them.

// Socket options' defaults, which the program reads until it sets them:
// Linux's.
const (
	defaultBacklog      = 128 // Rust's and wasmtime's
	defaultKeepIdle     = 2 * 3600 * 1e9
	defaultKeepInterval = 75 * 1e9
	defaultKeepCount    = 9
	defaultHopLimit     = 64
	defaultSocketBuffer = 64 << 10
)

// sockOptions are what the program set of a socket's options. A socket
// reports them as set, rather than as the OS has them: the OS may not
// have the socket yet (binding waits for listen or connect), or round
// them. They're applied to the host socket when there is one.
type sockOptions struct {
	backlog      int
	keepAlive    bool
	keepSet      bool // a keep-alive option was set: apply them
	keepIdle     uint64
	keepInterval uint64
	keepCount    uint32
	hopLimit     uint8 // 0: not set
	recvBuf      uint64
	sendBuf      uint64
}

func newSockOptions() sockOptions {
	return sockOptions{backlog: defaultBacklog, keepIdle: defaultKeepIdle, keepInterval: defaultKeepInterval, keepCount: defaultKeepCount}
}

func (o *sockOptions) hopLimitOr() uint8 {
	if o.hopLimit == 0 {
		return defaultHopLimit
	}
	return o.hopLimit
}

func bufferOr(v uint64) uint64 {
	if v == 0 {
		return defaultSocketBuffer
	}
	return v
}

// clampKeepTime clamps a keep-alive time to what every OS takes, whole
// seconds from 1 to Linux's maximum, as wasmtime does.
func clampKeepTime(ns uint64) uint64 {
	s := min(max(ns/1e9, 1), math.MaxInt16)
	return s * 1e9
}

// clampBuffer clamps a buffer size to what setsockopt takes.
func clampBuffer(v uint64) uint64 { return min(v, math.MaxInt32) }

// apply applies what the program set to c, a connection, as far as c
// supports it. Errors are ignored: the options are hints.
func (o *sockOptions) apply(c net.Conn, v6 bool) {
	if o.keepSet {
		if k, ok := unwrapSocket[interface {
			SetKeepAliveConfig(net.KeepAliveConfig) error
		}](c); ok {
			k.SetKeepAliveConfig(net.KeepAliveConfig{
				Enable:   o.keepAlive,
				Idle:     duration(o.keepIdle),
				Interval: duration(o.keepInterval),
				Count:    int(o.keepCount),
			})
		}
	}
	if o.hopLimit != 0 {
		setHopLimit(c, v6, int(o.hopLimit))
	}
	applyBuffers(c, o.recvBuf, o.sendBuf)
}

// applyBuffers sets c's buffer sizes, those that are set (not 0).
func applyBuffers(c any, recv, send uint64) {
	if r, ok := unwrapSocket[interface{ SetReadBuffer(int) error }](c); ok && recv != 0 {
		r.SetReadBuffer(int(recv))
	}
	if w, ok := unwrapSocket[interface{ SetWriteBuffer(int) error }](c); ok && send != 0 {
		w.SetWriteBuffer(int(send))
	}
}

// ---------------------------------------------------------------------------
// The interfaces.

// defineSockets defines wasi:sockets in l.
func defineSockets(l *component.Linker) error {
	for _, err := range []error{
		network.Define(l, func(*watigo.Store) network.Impl { return nil }),
		instancenetwork.Define(l, func(*watigo.Store) instancenetwork.Impl { return instanceNetworkImpl{} }),
		tcp.Define(l, func(*watigo.Store) tcp.Impl { return nil }),
		tcpcreatesocket.Define(l, func(s *watigo.Store) tcpcreatesocket.Impl { return (*createSocketImpl)(storeStateOf(s)) }),
		udp.Define(l, func(*watigo.Store) udp.Impl { return nil }),
		udpcreatesocket.Define(l, func(s *watigo.Store) udpcreatesocket.Impl { return (*createSocketImpl)(storeStateOf(s)) }),
		ipnamelookup.Define(l, func(s *watigo.Store) ipnamelookup.Impl { return (*nameLookupImpl)(storeStateOf(s)) }),
	} {
		if err != nil {
			return err
		}
	}
	return nil
}

// sockNetwork is the network instance-network gives: there is one, what
// Config.Network gives the store. It is a capability only in name: the
// Network decides what the program may do.
type sockNetwork struct{}

type instanceNetworkImpl struct{}

func (instanceNetworkImpl) InstanceNetwork(ctx context.Context) network.Network {
	return network.NewNetwork(sockNetwork{})
}

// createSocketImpl is tcp-create-socket and udp-create-socket.
type createSocketImpl storeState

// CreateTcpSocket makes a socket, counted against MaxOpen: past it, it
// fails with new-socket-limit. Its host socket is made when it listens or
// connects.
func (w *createSocketImpl) CreateTcpSocket(ctx context.Context, family network.IpAddressFamily) component.Result[tcp.TcpSocket, network.ErrorCode] {
	st := (*storeState)(w)
	if family > network.IpAddressFamilyIpv6 {
		return sockFail[tcp.TcpSocket](network.ErrorCodeNotSupported)
	}
	if !st.reserveSocket() {
		return sockFail[tcp.TcpSocket](network.ErrorCodeNewSocketLimit)
	}
	s := &tcpSocket{st: st, v6: family == network.IpAddressFamilyIpv6, slot: true, opts: newSockOptions()}
	return sockOK(tcp.NewTcpSocket(s))
}

// CreateUdpSocket makes a socket, counted against MaxOpen: past it, it
// fails with new-socket-limit. Its host socket is made when it's bound.
func (w *createSocketImpl) CreateUdpSocket(ctx context.Context, family network.IpAddressFamily) component.Result[udp.UdpSocket, network.ErrorCode] {
	st := (*storeState)(w)
	if family > network.IpAddressFamilyIpv6 {
		return sockFail[udp.UdpSocket](network.ErrorCodeNotSupported)
	}
	if !st.reserveSocket() {
		return sockFail[udp.UdpSocket](network.ErrorCodeNewSocketLimit)
	}
	s := &udpSocket{st: st, v6: family == network.IpAddressFamilyIpv6, opts: newSockOptions()}
	return sockOK(udp.NewUdpSocket(s))
}
