//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/netip"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/partite-ai/watigo/component"
	monotonicclock "github.com/partite-ai/watigo/wasi/bindings/wasi/clocks/monotonic-clock"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/io/poll"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/io/streams"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/network"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/tcp"
)

// A TCP socket follows wasmtime's state machine, with one difference:
// binding is deferred. Go's net package binds a socket as it listens or
// connects (net.ListenConfig.Listen, net.Dialer with a LocalAddr), so
// start-bind checks the address, and the socket is bound to it by
// start-listen or the connect. Errors binding (in use, not bindable,
// denied) come from there.

type tcpState uint8

const (
	tcpUnbound    tcpState = iota
	tcpBound               // to laddr, which listen or connect binds
	tcpConnecting          // dial runs
	tcpConnected           // conn
	tcpListening           // ln
	tcpClosed              // err says why
)

// sockOp is what a start- function began, for its finish- function.
type sockOp uint8

const (
	opNone sockOp = iota
	opBind
	opConnect
	opListen
)

// tcpSocket is a tcp-socket. Its count against MaxOpen is held by the
// socket itself, except while it is listening, connecting or connected:
// then by its listener, dial or connection, which may outlive it.
type tcpSocket struct {
	st      *storeState
	v6      bool
	state   tcpState
	op      sockOp
	err     network.ErrorCode // why it's closed
	laddr   netip.AddrPort    // as bound; the host's once listening or connected
	raddr   netip.AddrPort
	opts    sockOptions
	slot    bool // the socket holds its count itself
	dial    *tcpDial
	conn    *tcpConn
	in      *readerStream // the input stream, for shutdown
	ln      *tcpListener
	dropped bool
}

func (s *tcpSocket) StartBind(ctx context.Context, _ network.Network, local network.IpSocketAddress) component.Result[struct{}, network.ErrorCode] {
	if s.op != opNone {
		return sockFail[struct{}](network.ErrorCodeConcurrencyConflict)
	}
	if s.state != tcpUnbound {
		return sockFail[struct{}](network.ErrorCodeInvalidState)
	}
	a := addrPortFromWIT(local)
	if !validUnicast(a.Addr()) || !validFamily(a.Addr(), s.v6) {
		return sockFail[struct{}](network.ErrorCodeInvalidArgument)
	}
	s.laddr, s.state, s.op = a, tcpBound, opBind
	return sockDone(nil)
}

func (s *tcpSocket) FinishBind(ctx context.Context) component.Result[struct{}, network.ErrorCode] {
	if s.op != opBind {
		return sockFail[struct{}](network.ErrorCodeNotInProgress)
	}
	s.op = opNone
	return sockDone(nil)
}

// StartConnect starts a dial in the background. It lives until the
// connection is made or fails, or the program drops the socket: not the
// call's context, as a socket may be used across calls. A denial comes
// from the network, on the dial's goroutine, so from finish-connect, as
// in wasmtime.
func (s *tcpSocket) StartConnect(ctx context.Context, _ network.Network, remote network.IpSocketAddress) component.Result[struct{}, network.ErrorCode] {
	if s.op != opNone {
		return sockFail[struct{}](network.ErrorCodeConcurrencyConflict)
	}
	if s.state != tcpUnbound && s.state != tcpBound {
		return sockFail[struct{}](network.ErrorCodeInvalidState)
	}
	a := addrPortFromWIT(remote)
	if !validUnicast(a.Addr()) || !validRemote(a) || !validFamily(a.Addr(), s.v6) {
		return sockFail[struct{}](network.ErrorCodeInvalidArgument)
	}
	dctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	d := &tcpDial{done: make(chan struct{}), cancel: cancel}
	go d.run(dctx, s.st, s.v6, s.state == tcpBound, s.laddr, a)
	s.slot = false // the dial holds it
	s.dial, s.state, s.op = d, tcpConnecting, opConnect
	return sockDone(nil)
}

func (s *tcpSocket) FinishConnect(ctx context.Context) component.Result[struct {
	F0 streams.InputStream
	F1 streams.OutputStream
}, network.ErrorCode] {
	type pair = struct {
		F0 streams.InputStream
		F1 streams.OutputStream
	}
	if s.op != opConnect {
		return sockFail[pair](network.ErrorCodeNotInProgress)
	}
	d := s.dial
	if !isClosed(d.done) {
		return sockFail[pair](network.ErrorCodeWouldBlock)
	}
	d.cancel()
	s.dial, s.op = nil, opNone
	if d.err != nil {
		// Closed, the socket holds its count until it's dropped.
		s.state, s.err, s.slot = tcpClosed, errOf[network.ErrorCode](d.err), true
		return sockFail[pair](s.err)
	}
	s.connected(d.conn)
	in, out := s.streams()
	return sockOK(pair{in, out})
}

// connected makes s a connected socket of c, which holds its count.
func (s *tcpSocket) connected(c net.Conn) {
	s.conn = newTCPConn(s.st, c)
	s.state = tcpConnected
	s.laddr, s.raddr = addrPortOf(c.LocalAddr(), s.v6), addrPortOf(c.RemoteAddr(), s.v6)
	s.opts.apply(c, s.v6)
}

// streams are a connected socket's input and output streams, which share
// its connection: the last of the three to be dropped closes it.
func (s *tcpSocket) streams() (streams.InputStream, streams.OutputStream) {
	c := s.conn
	s.in = &readerStream{src: newSource(c.c, plainErr), c: closerFunc(c.ref().unref)}
	out := &writerStream{w: c, c: closerFunc(c.ref().unref)}
	return streams.NewInputStream(s.in), streams.NewOutputStream(out)
}

// StartListen binds the socket and listens, which, unlike in POSIX, the
// program must have bound first.
func (s *tcpSocket) StartListen(ctx context.Context) component.Result[struct{}, network.ErrorCode] {
	if s.op != opNone {
		return sockFail[struct{}](network.ErrorCodeConcurrencyConflict)
	}
	if s.state != tcpBound {
		return sockFail[struct{}](network.ErrorCodeInvalidState)
	}
	ln, err := s.st.cfg.Network.Listen(ctx, netName("tcp", s.v6), s.laddr, s.opts.backlog)
	if err != nil {
		// As in wasmtime, a socket that fails to listen is closed.
		s.state, s.err = tcpClosed, bindErrorCode(err)
		return sockFail[struct{}](s.err)
	}
	s.ln = &tcpListener{st: s.st, ln: ln, v6: s.v6}
	s.slot = false // the listener holds it
	s.laddr = addrPortOf(ln.Addr(), s.v6)
	s.state, s.op = tcpListening, opListen
	return sockDone(nil)
}

func (s *tcpSocket) FinishListen(ctx context.Context) component.Result[struct{}, network.ErrorCode] {
	if s.op != opListen {
		return sockFail[struct{}](network.ErrorCodeNotInProgress)
	}
	s.op = opNone
	return sockDone(nil)
}

// Accept takes the connection the listener accepted ahead, if it has. It
// inherits the listener's options.
func (s *tcpSocket) Accept(ctx context.Context) component.Result[struct {
	F0 tcp.TcpSocket
	F1 streams.InputStream
	F2 streams.OutputStream
}, network.ErrorCode] {
	type triple = struct {
		F0 tcp.TcpSocket
		F1 streams.InputStream
		F2 streams.OutputStream
	}
	if s.state != tcpListening {
		return sockFail[triple](network.ErrorCodeInvalidState)
	}
	c, err := s.ln.accept()
	if err != nil {
		return sockFail[triple](errOf[network.ErrorCode](err))
	}
	a := &tcpSocket{st: s.st, v6: s.v6, opts: s.opts}
	a.opts.backlog = defaultBacklog
	a.connected(c)
	in, out := a.streams()
	return sockOK(triple{tcp.NewTcpSocket(a), in, out})
}

func (s *tcpSocket) LocalAddress(ctx context.Context) component.Result[network.IpSocketAddress, network.ErrorCode] {
	switch s.state {
	case tcpUnbound, tcpConnecting:
		return sockFail[network.IpSocketAddress](network.ErrorCodeInvalidState)
	case tcpClosed:
		return sockFail[network.IpSocketAddress](s.err)
	}
	return sockOK(addrPortToWIT(s.laddr))
}

func (s *tcpSocket) RemoteAddress(ctx context.Context) component.Result[network.IpSocketAddress, network.ErrorCode] {
	switch s.state {
	case tcpConnected:
		return sockOK(addrPortToWIT(s.raddr))
	case tcpClosed:
		return sockFail[network.IpSocketAddress](s.err)
	}
	return sockFail[network.IpSocketAddress](network.ErrorCodeInvalidState)
}

func (s *tcpSocket) IsListening(ctx context.Context) bool { return s.state == tcpListening }

func (s *tcpSocket) AddressFamily(ctx context.Context) network.IpAddressFamily {
	return familyOf(s.v6)
}

// Subscribe's pollable is ready when the connect in progress, or the
// listener's next connection, is: and otherwise at once.
func (s *tcpSocket) Subscribe(ctx context.Context) poll.Pollable {
	return poll.NewPollable(&pollable{ready: s.readyChan})
}

func (s *tcpSocket) readyChan() <-chan struct{} {
	switch {
	case s.dropped:
	case s.state == tcpConnecting:
		return s.dial.done
	case s.state == tcpListening && s.op == opNone:
		return s.ln.readable()
	}
	return closedChan
}

// Shutdown shuts the connection down: receive closes the input stream,
// dropping what was received and not read; send closes the output stream
// once what it buffered is sent, and then the connection's sending side.
func (s *tcpSocket) Shutdown(ctx context.Context, how tcp.ShutdownType) component.Result[struct{}, network.ErrorCode] {
	if s.state != tcpConnected {
		return sockFail[struct{}](network.ErrorCodeInvalidState)
	}
	if how != tcp.ShutdownTypeSend {
		s.in.closed = true
		s.conn.closeRead()
	}
	if how != tcp.ShutdownTypeReceive {
		s.conn.shutdownWrite()
	}
	return sockDone(nil)
}

func (s *tcpSocket) Drop() {
	s.dropped = true
	switch {
	case s.dial != nil:
		s.dial.abandon(s.st)
	case s.conn != nil:
		s.conn.unref()
	case s.ln != nil:
		s.ln.close()
	case s.slot:
		s.st.releaseSocket()
	}
}

// ---------------------------------------------------------------------------
// Options. They're stored, and applied to the host socket once there is
// one (see sockOptions); a socket connecting has none to apply them to,
// and fails with invalid-state, as in wasmtime.

// usable is nil if the socket's options may be read and set.
func (s *tcpSocket) usable() error {
	switch s.state {
	case tcpConnecting:
		return network.ErrorCodeInvalidState
	case tcpClosed:
		return s.err
	}
	return nil
}

// getOption is v, unless the options can't be read now.
func getOption[T any](s *tcpSocket, v T) component.Result[T, network.ErrorCode] {
	if err := s.usable(); err != nil {
		return sockFail[T](errOf[network.ErrorCode](err))
	}
	return sockOK(v)
}

// setOption sets an option with set, if the options can be set now, and
// applies them to the connection.
func (s *tcpSocket) setOption(set func()) component.Result[struct{}, network.ErrorCode] {
	if err := s.usable(); err != nil {
		return sockDone(err)
	}
	set()
	if s.conn != nil {
		s.opts.apply(s.conn.c, s.v6)
	}
	return sockDone(nil)
}

// SetListenBacklogSize clamps the backlog, as wasmtime does, and sets it
// again on a listener, where the OS allows (Linux and BSDs do).
func (s *tcpSocket) SetListenBacklogSize(ctx context.Context, v uint64) component.Result[struct{}, network.ErrorCode] {
	if v == 0 {
		return sockFail[struct{}](network.ErrorCodeInvalidArgument)
	}
	n := int(min(v, math.MaxInt32))
	switch s.state {
	case tcpUnbound, tcpBound:
	case tcpListening:
		if setListenBacklog(s.ln.ln, n) != nil {
			return sockFail[struct{}](network.ErrorCodeNotSupported)
		}
	case tcpClosed:
		return sockFail[struct{}](s.err)
	default:
		return sockFail[struct{}](network.ErrorCodeInvalidState)
	}
	s.opts.backlog = n
	return sockDone(nil)
}

func (s *tcpSocket) KeepAliveEnabled(ctx context.Context) component.Result[bool, network.ErrorCode] {
	return getOption(s, s.opts.keepAlive)
}

func (s *tcpSocket) SetKeepAliveEnabled(ctx context.Context, v bool) component.Result[struct{}, network.ErrorCode] {
	return s.setOption(func() { s.opts.keepAlive, s.opts.keepSet = v, true })
}

func (s *tcpSocket) KeepAliveIdleTime(ctx context.Context) component.Result[monotonicclock.Duration, network.ErrorCode] {
	return getOption(s, s.opts.keepIdle)
}

// SetKeepAliveIdleTime clamps the time to whole seconds, from 1 to
// 32767, as wasmtime does.
func (s *tcpSocket) SetKeepAliveIdleTime(ctx context.Context, v monotonicclock.Duration) component.Result[struct{}, network.ErrorCode] {
	if v == 0 {
		return sockFail[struct{}](network.ErrorCodeInvalidArgument)
	}
	return s.setOption(func() { s.opts.keepIdle, s.opts.keepSet = clampKeepTime(v), true })
}

func (s *tcpSocket) KeepAliveInterval(ctx context.Context) component.Result[monotonicclock.Duration, network.ErrorCode] {
	return getOption(s, s.opts.keepInterval)
}

func (s *tcpSocket) SetKeepAliveInterval(ctx context.Context, v monotonicclock.Duration) component.Result[struct{}, network.ErrorCode] {
	if v == 0 {
		return sockFail[struct{}](network.ErrorCodeInvalidArgument)
	}
	return s.setOption(func() { s.opts.keepInterval, s.opts.keepSet = clampKeepTime(v), true })
}

func (s *tcpSocket) KeepAliveCount(ctx context.Context) component.Result[uint32, network.ErrorCode] {
	return getOption(s, s.opts.keepCount)
}

// SetKeepAliveCount clamps the count to Linux's maximum, 127, as
// wasmtime does.
func (s *tcpSocket) SetKeepAliveCount(ctx context.Context, v uint32) component.Result[struct{}, network.ErrorCode] {
	if v == 0 {
		return sockFail[struct{}](network.ErrorCodeInvalidArgument)
	}
	return s.setOption(func() { s.opts.keepCount, s.opts.keepSet = min(v, math.MaxInt8), true })
}

func (s *tcpSocket) HopLimit(ctx context.Context) component.Result[uint8, network.ErrorCode] {
	return getOption(s, s.opts.hopLimitOr())
}

func (s *tcpSocket) SetHopLimit(ctx context.Context, v uint8) component.Result[struct{}, network.ErrorCode] {
	if err := s.usable(); err != nil {
		return sockDone(err)
	}
	if v == 0 {
		return sockFail[struct{}](network.ErrorCodeInvalidArgument)
	}
	return s.setOption(func() { s.opts.hopLimit = v })
}

func (s *tcpSocket) ReceiveBufferSize(ctx context.Context) component.Result[uint64, network.ErrorCode] {
	return getOption(s, bufferOr(s.opts.recvBuf))
}

func (s *tcpSocket) SetReceiveBufferSize(ctx context.Context, v uint64) component.Result[struct{}, network.ErrorCode] {
	if err := s.usable(); err != nil {
		return sockDone(err)
	}
	if v == 0 {
		return sockFail[struct{}](network.ErrorCodeInvalidArgument)
	}
	return s.setOption(func() { s.opts.recvBuf = clampBuffer(v) })
}

func (s *tcpSocket) SendBufferSize(ctx context.Context) component.Result[uint64, network.ErrorCode] {
	return getOption(s, bufferOr(s.opts.sendBuf))
}

func (s *tcpSocket) SetSendBufferSize(ctx context.Context, v uint64) component.Result[struct{}, network.ErrorCode] {
	if err := s.usable(); err != nil {
		return sockDone(err)
	}
	if v == 0 {
		return sockFail[struct{}](network.ErrorCodeInvalidArgument)
	}
	return s.setOption(func() { s.opts.sendBuf = clampBuffer(v) })
}

// ---------------------------------------------------------------------------
// Connecting.

// tcpDial is a connect in progress, which holds the socket's count until
// its connection takes it.
type tcpDial struct {
	done   chan struct{} // closed when conn or err is set
	cancel context.CancelFunc

	mu        sync.Mutex
	conn      net.Conn
	err       error // a network.ErrorCode
	abandoned bool  // the socket was dropped: the dial closes what it made
}

func (d *tcpDial) run(ctx context.Context, st *storeState, v6, bound bool, laddr, raddr netip.AddrPort) {
	c, err := dialRemote(ctx, st, v6, bound, laddr, raddr)
	d.mu.Lock()
	d.conn, d.err = c, err
	abandoned := d.abandoned
	close(d.done)
	d.mu.Unlock()
	if abandoned {
		d.discard(st)
	}
}

// dialRemote asks the network for a connection to raddr from laddr (if
// bound). Its error is a network.ErrorCode.
func dialRemote(ctx context.Context, st *storeState, v6, bound bool, laddr, raddr netip.AddrPort) (net.Conn, error) {
	if !bound {
		laddr = netip.AddrPort{}
	}
	c, err := st.cfg.Network.Dial(ctx, netName("tcp", v6), laddr, raddr)
	if err != nil {
		return nil, sockErrorCode(err)
	}
	return c, nil
}

// abandon is the socket dropped while connecting: the dial is cancelled,
// and what it made closed.
func (d *tcpDial) abandon(st *storeState) {
	d.cancel()
	d.mu.Lock()
	d.abandoned = true
	done := isClosed(d.done)
	d.mu.Unlock()
	if done {
		d.discard(st)
	}
}

func (d *tcpDial) discard(st *storeState) {
	if d.conn != nil {
		d.conn.Close()
	}
	st.releaseSocket()
}

// ---------------------------------------------------------------------------
// Connections.

// sockWriteLimit is what a connection's output stream buffers: what
// check-write permits, as wasmtime's writes take at most 64KiB at a time.
const sockWriteLimit = 64 << 10

// orphanLinger is how long a connection the program has dropped has to
// send what it still buffers, before it's closed regardless.
const orphanLinger = 10 * time.Second

// tcpConn is a connection, shared by a socket and its two streams. Each
// holds a reference, and the last to let go closes it, which releases its
// count against MaxOpen. The program's writes are buffered (up to
// sockWriteLimit) and sent by a goroutine, so that a write doesn't wait
// for the peer: the output stream's writer is the tcpConn.
type tcpConn struct {
	st   *storeState
	c    net.Conn
	refs int // the store's goroutine counts them

	mu       sync.Mutex
	cond     sync.Cond     // signalled when sending makes progress
	buf      []byte        // written, waiting to be sent
	out      []byte        // being sent
	sending  bool          // a goroutine sends buf
	failed   error         // sending failed, or the connection is closed
	shut     bool          // shut down for sending: no more writes
	orphaned bool          // let go of by the program while sending: close once sent
	wake     chan struct{} // closed when there's room
	readShut bool
	closed   sync.Once
}

func newTCPConn(st *storeState, c net.Conn) *tcpConn {
	t := &tcpConn{st: st, c: c, refs: 1}
	t.cond.L = &t.mu
	return t
}

func (t *tcpConn) ref() *tcpConn {
	t.refs++
	return t
}

// unref lets go of a reference. The last closes the connection, once it
// has sent what it buffered, for at most orphanLinger.
func (t *tcpConn) unref() {
	if t.refs--; t.refs > 0 {
		return
	}
	t.mu.Lock()
	if t.sending && t.failed == nil {
		t.orphaned = true
		t.c.SetWriteDeadline(time.Now().Add(orphanLinger))
		t.mu.Unlock()
		return
	}
	t.mu.Unlock()
	t.close()
}

func (t *tcpConn) close() {
	t.closed.Do(func() {
		t.c.Close()
		t.mu.Lock()
		if t.failed == nil {
			t.failed = net.ErrClosed
		}
		t.buf = nil
		t.cond.Broadcast()
		t.signal()
		t.mu.Unlock()
		t.st.releaseSocket()
	})
}

func (t *tcpConn) room() int { return sockWriteLimit - len(t.buf) - len(t.out) }

// signal wakes the output stream's pollable. Locked.
func (t *tcpConn) signal() {
	if t.wake != nil {
		close(t.wake)
		t.wake = nil
	}
}

// Write buffers b to send, waiting for room: a write within what
// check-write permitted needn't.
func (t *tcpConn) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for len(b) > 0 {
		for !t.shut && t.failed == nil && t.room() == 0 {
			t.cond.Wait()
		}
		switch {
		case t.shut:
			return n, io.EOF
		case t.failed != nil:
			return n, t.failed
		}
		k := min(len(b), t.room())
		t.buf = append(t.buf, b[:k]...)
		b, n = b[k:], n+k
		if !t.sending {
			t.sending = true
			go t.send()
		}
	}
	return n, nil
}

// send sends what's buffered until there's nothing left, then shuts the
// sending side down if that was asked, or closes an orphaned connection.
func (t *tcpConn) send() {
	t.mu.Lock()
	for len(t.buf) > 0 && t.failed == nil {
		t.out, t.buf = t.buf, t.out[:0]
		out := t.out
		t.mu.Unlock()
		_, err := t.c.Write(out)
		t.mu.Lock()
		t.out = t.out[:0]
		if err != nil && t.failed == nil {
			t.failed = sendError(err)
		}
		t.cond.Broadcast()
		t.signal()
	}
	t.sending = false
	if t.shut && t.failed == nil {
		closeWrite(t.c)
	}
	orphaned := t.orphaned
	t.cond.Broadcast()
	t.signal()
	t.mu.Unlock()
	if orphaned {
		t.close()
	}
}

// sendError is a failed write's error, for the output stream: a broken
// connection closes it, as in wasmtime.
func sendError(err error) error {
	var errno syscall.Errno
	if errors.As(err, &errno) && slices.Contains(errsBroken, errno) {
		return io.EOF
	}
	return err
}

func closeWrite(c net.Conn) {
	if cw, ok := unwrapSocket[interface{ CloseWrite() error }](c); ok {
		cw.CloseWrite()
	}
}

// checkWrite is the room left in the buffer.
func (t *tcpConn) checkWrite() (uint64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case t.shut:
		return 0, io.EOF
	case t.failed != nil:
		return 0, t.failed
	}
	return uint64(t.room()), nil
}

func (t *tcpConn) writable() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.shut || t.failed != nil || t.room() > 0 {
		return closedChan
	}
	if t.wake == nil {
		t.wake = make(chan struct{})
	}
	return t.wake
}

// Flush doesn't wait: what's buffered is sent as soon as it can be, as
// in wasmtime. It reports how sending went.
func (t *tcpConn) Flush() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.shut {
		return io.EOF
	}
	return t.failed
}

// blockingFlush waits until what's buffered is sent.
func (t *tcpConn) blockingFlush() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for t.sending && t.failed == nil {
		t.cond.Wait()
	}
	if t.shut {
		return io.EOF
	}
	return t.failed
}

// shutdownWrite closes the output stream, and the sending side once
// what's buffered is sent.
func (t *tcpConn) shutdownWrite() {
	t.mu.Lock()
	if t.shut {
		t.mu.Unlock()
		return
	}
	t.shut = true
	sending := t.sending
	t.cond.Broadcast()
	t.signal()
	t.mu.Unlock()
	if !sending {
		closeWrite(t.c)
	}
}

func (t *tcpConn) closeRead() {
	if t.readShut {
		return
	}
	t.readShut = true
	if cr, ok := unwrapSocket[interface{ CloseRead() error }](t.c); ok {
		cr.CloseRead()
	}
}

// ---------------------------------------------------------------------------
// Listening.

// tcpListener is a listening socket's listener. It accepts one
// connection at a time in the background, when the program asks (accept,
// or polling the socket), and holds it until accept takes it, as
// wasmtime does: the rest wait in the OS's backlog. The listener holds
// the socket's count, and the connection it waits for has one of its own
// from when the wait starts.
type tcpListener struct {
	st *storeState
	ln net.Listener
	v6 bool

	mu      sync.Mutex
	ahead   net.Conn // accepted for the program, not yet taken
	err     error    // why accepting failed, for the program's next accept
	waiting bool     // a goroutine is accepting
	closed  bool
	wake    chan struct{} // closed when ahead or err is set
}

// start starts accepting a connection in the background, unless one is
// waiting to be taken or being accepted. If MaxOpen leaves no room for
// it, the next accept fails with new-socket-limit. Locked.
func (l *tcpListener) start() {
	if l.waiting || l.ahead != nil || l.err != nil || l.closed {
		return
	}
	if !l.st.reserveSocket() {
		l.err = network.ErrorCodeNewSocketLimit
		l.signal()
		return
	}
	l.waiting = true
	go l.acceptAhead()
}

func (l *tcpListener) acceptAhead() {
	var c net.Conn
	var err error
	c, err = l.ln.Accept()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.waiting = false
	switch {
	case l.closed:
		if err == nil {
			c.Close()
		}
		l.st.releaseSocket()
	case err != nil:
		l.err = sockErrorCode(err)
		l.st.releaseSocket()
	default:
		l.ahead = c
	}
	l.signal()
}

// resetConn closes a connection with a reset, as wasmtime does to those
// it denies.
func resetConn(c net.Conn) {
	if l, ok := unwrapSocket[interface{ SetLinger(int) error }](c); ok {
		l.SetLinger(0)
	}
	c.Close()
}

// accept takes the connection accepted ahead, or the error accepting it
// failed with, or else starts accepting one and fails with would-block.
func (l *tcpListener) accept() (net.Conn, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if c := l.ahead; c != nil {
		l.ahead = nil
		return c, nil
	}
	l.start()
	if err := l.err; err != nil {
		l.err = nil
		return nil, err
	}
	return nil, network.ErrorCodeWouldBlock
}

// readable is a channel closed once accept has something to return.
func (l *tcpListener) readable() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.start()
	if l.ahead != nil || l.err != nil || l.closed {
		return closedChan
	}
	if l.wake == nil {
		l.wake = make(chan struct{})
	}
	return l.wake
}

func (l *tcpListener) signal() {
	if l.wake != nil {
		close(l.wake)
		l.wake = nil
	}
}

// close closes the listener and the connection accepted ahead, if any.
func (l *tcpListener) close() {
	l.mu.Lock()
	l.closed = true
	c := l.ahead
	l.ahead = nil
	l.signal()
	l.mu.Unlock()
	l.ln.Close()
	if c != nil {
		c.Close()
		l.st.releaseSocket()
	}
	l.st.releaseSocket()
}
