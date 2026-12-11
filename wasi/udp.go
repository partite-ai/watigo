//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"

	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/io/poll"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/network"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/udp"
)

// A UDP socket is a net.PacketConn, from start-bind on. A stream limited
// to a remote address doesn't connect it (a PacketConn can't): sends go
// to that address, and datagrams from others are dropped, as wasmtime
// also drops them.

const (
	// maxDatagrams is how many datagrams check-send permits, and receive
	// returns at most, as in wasmtime.
	maxDatagrams = 16
	// maxDatagramSize is the largest datagram sent or received: UDP's.
	maxDatagramSize = 1<<16 - 1
	// maxReceiveBytes bounds what a receive returns, and what a socket
	// holds received and not yet returned: past it, it reads no more
	// until the program receives. A datagram over it is still received
	// whole, alone.
	maxReceiveBytes = 64 << 10
)

// udpSocket is a udp-socket. It holds its count against MaxOpen until
// it's dropped, which closes its PacketConn.
type udpSocket struct {
	st      *storeState
	v6      bool
	op      sockOp
	opts    sockOptions
	pc      net.PacketConn // once bound
	laddr   netip.AddrPort
	remote  netip.AddrPort // the streams' remote address, if any
	rx      *udpReceiver
	streams int // the latest streams the program holds
}

func (s *udpSocket) StartBind(ctx context.Context, _ network.Network, local network.IpSocketAddress) component.Result[struct{}, network.ErrorCode] {
	if s.op != opNone {
		return sockFail[struct{}](network.ErrorCodeConcurrencyConflict)
	}
	if s.pc != nil {
		return sockFail[struct{}](network.ErrorCodeInvalidState)
	}
	a := addrPortFromWIT(local)
	if !validFamily(a.Addr(), s.v6) {
		return sockFail[struct{}](network.ErrorCodeInvalidArgument)
	}
	pc, err := s.st.cfg.Network.ListenPacket(ctx, netName("udp", s.v6), a)
	if err != nil {
		return sockFail[struct{}](bindErrorCode(err))
	}
	if s.opts.hopLimit != 0 {
		setHopLimit(pc, s.v6, int(s.opts.hopLimit))
	}
	applyBuffers(pc, s.opts.recvBuf, s.opts.sendBuf)
	s.pc, s.laddr = pc, addrPortOf(pc.LocalAddr(), s.v6)
	s.rx = &udpReceiver{st: s.st, pc: pc, v6: s.v6}
	s.op = opBind
	return sockDone(nil)
}

func (s *udpSocket) FinishBind(ctx context.Context) component.Result[struct{}, network.ErrorCode] {
	if s.op != opBind {
		return sockFail[struct{}](network.ErrorCodeNotInProgress)
	}
	s.op = opNone
	return sockDone(nil)
}

var errStreamsHeld = errors.New("wasi: udp-socket.stream called before the previous streams were dropped")

// Stream returns the socket's streams, limited to remote if it's given.
// The program must have dropped those it returned before: if not, it
// traps, as in wasmtime.
func (s *udpSocket) Stream(ctx context.Context, remote component.Option[network.IpSocketAddress]) component.Result[struct {
	F0 udp.IncomingDatagramStream
	F1 udp.OutgoingDatagramStream
}, network.ErrorCode] {
	type pair = struct {
		F0 udp.IncomingDatagramStream
		F1 udp.OutgoingDatagramStream
	}
	if s.streams > 0 {
		panic(errStreamsHeld)
	}
	if s.pc == nil {
		return sockFail[pair](network.ErrorCodeInvalidState)
	}
	var to netip.AddrPort
	if remote.Some {
		to = addrPortFromWIT(remote.Val)
		if !validFamily(to.Addr(), s.v6) || !validRemote(to) {
			return sockFail[pair](network.ErrorCodeInvalidArgument)
		}
	}
	s.remote = to
	s.rx.limitTo(to)
	s.streams = 2
	return sockOK(pair{
		udp.NewIncomingDatagramStream(&incomingDatagrams{s: s}),
		udp.NewOutgoingDatagramStream(&outgoingDatagrams{s: s, remote: to}),
	})
}

func (s *udpSocket) LocalAddress(ctx context.Context) component.Result[network.IpSocketAddress, network.ErrorCode] {
	if s.pc == nil {
		return sockFail[network.IpSocketAddress](network.ErrorCodeInvalidState)
	}
	return sockOK(addrPortToWIT(s.laddr))
}

func (s *udpSocket) RemoteAddress(ctx context.Context) component.Result[network.IpSocketAddress, network.ErrorCode] {
	if !s.remote.IsValid() {
		return sockFail[network.IpSocketAddress](network.ErrorCodeInvalidState)
	}
	return sockOK(addrPortToWIT(s.remote))
}

func (s *udpSocket) AddressFamily(ctx context.Context) network.IpAddressFamily {
	return familyOf(s.v6)
}

func (s *udpSocket) UnicastHopLimit(ctx context.Context) component.Result[uint8, network.ErrorCode] {
	return sockOK(s.opts.hopLimitOr())
}

func (s *udpSocket) SetUnicastHopLimit(ctx context.Context, v uint8) component.Result[struct{}, network.ErrorCode] {
	if v == 0 {
		return sockFail[struct{}](network.ErrorCodeInvalidArgument)
	}
	s.opts.hopLimit = v
	if s.pc != nil {
		setHopLimit(s.pc, s.v6, int(v))
	}
	return sockDone(nil)
}

func (s *udpSocket) ReceiveBufferSize(ctx context.Context) component.Result[uint64, network.ErrorCode] {
	return sockOK(bufferOr(s.opts.recvBuf))
}

func (s *udpSocket) SetReceiveBufferSize(ctx context.Context, v uint64) component.Result[struct{}, network.ErrorCode] {
	if v == 0 {
		return sockFail[struct{}](network.ErrorCodeInvalidArgument)
	}
	s.opts.recvBuf = clampBuffer(v)
	applyBuffers(s.pc, s.opts.recvBuf, 0)
	return sockDone(nil)
}

func (s *udpSocket) SendBufferSize(ctx context.Context) component.Result[uint64, network.ErrorCode] {
	return sockOK(bufferOr(s.opts.sendBuf))
}

func (s *udpSocket) SetSendBufferSize(ctx context.Context, v uint64) component.Result[struct{}, network.ErrorCode] {
	if v == 0 {
		return sockFail[struct{}](network.ErrorCodeInvalidArgument)
	}
	s.opts.sendBuf = clampBuffer(v)
	applyBuffers(s.pc, 0, s.opts.sendBuf)
	return sockDone(nil)
}

// Subscribe's pollable is ready at once: none of a UDP socket's own
// operations wait.
func (s *udpSocket) Subscribe(ctx context.Context) poll.Pollable { return readyPollable() }

func (s *udpSocket) Drop() {
	if s.pc != nil {
		s.rx.close()
		s.pc.Close()
	}
	s.st.releaseSocket()
}

// ---------------------------------------------------------------------------
// Receiving.

// datagram is a datagram received and not yet returned.
type datagram struct {
	data []byte
	from netip.AddrPort
}

// udpReceiver receives a socket's datagrams in the background, when the
// program asks (receive, or polling the stream), until it holds
// maxDatagrams or maxReceiveBytes of them. Its read buffer is a pooled one,
// which it holds while it reads.
type udpReceiver struct {
	st *storeState
	pc net.PacketConn
	v6 bool

	mu      sync.Mutex
	queue   []datagram
	queued  int            // bytes in queue
	err     error          // why receiving failed, for the program's next receive
	remote  netip.AddrPort // only datagrams from it, if valid
	reading bool           // a goroutine is receiving
	closed  bool
	wake    chan struct{} // closed when queue or err is set
}

func (r *udpReceiver) full() bool {
	return len(r.queue) >= maxDatagrams || r.queued >= maxReceiveBytes
}

// start starts receiving in the background, unless there's no room or an
// error is waiting. Locked.
func (r *udpReceiver) start() {
	if r.reading || r.closed || r.err != nil || r.full() {
		return
	}
	r.reading = true
	go r.receive()
}

func (r *udpReceiver) receive() {
	bp := scratchPool.Get().(*[]byte)
	defer scratchPool.Put(bp)
	b := *bp
	r.mu.Lock()
	defer r.mu.Unlock()
	for !r.closed && r.err == nil && !r.full() {
		r.mu.Unlock()
		n, from, err := r.pc.ReadFrom(b)
		ap := addrPortOf(from, r.v6)
		r.mu.Lock()
		switch {
		case r.closed:
		case err != nil:
			r.err = sockErrorCode(err)
		case !r.remote.IsValid() || ap == r.remote:
			r.queue = append(r.queue, datagram{data: append([]byte(nil), b[:n]...), from: ap})
			r.queued += n
		default:
			continue
		}
		r.signal()
	}
	r.reading = false
}

// limitTo limits the datagrams the program receives to those from a, if
// it's valid, dropping others already received.
func (r *udpReceiver) limitTo(a netip.AddrPort) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.remote = a
	if !a.IsValid() {
		return
	}
	q := r.queue[:0]
	r.queued = 0
	for _, d := range r.queue {
		if d.from == a {
			q = append(q, d)
			r.queued += len(d.data)
		}
	}
	clear(r.queue[len(q):])
	r.queue = q
}

// take returns up to n datagrams received, at most maxReceiveBytes of
// them (but at least one), or the error receiving failed with, and starts
// receiving more.
func (r *udpReceiver) take(n int) ([]datagram, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k, size := 0, 0
	for k < min(n, len(r.queue)) && size < maxReceiveBytes {
		size += 1 + len(r.queue[k].data)
		k++
	}
	ds := r.queue[:k:k]
	r.queue = r.queue[k:]
	r.queued -= size - k
	if len(r.queue) == 0 {
		r.queue = nil
	}
	if k == 0 && r.err != nil {
		err := r.err
		r.err = nil
		r.start()
		return nil, err
	}
	r.start()
	return ds, nil
}

func (r *udpReceiver) readable() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.start()
	if len(r.queue) > 0 || r.err != nil || r.closed {
		return closedChan
	}
	if r.wake == nil {
		r.wake = make(chan struct{})
	}
	return r.wake
}

func (r *udpReceiver) signal() {
	if r.wake != nil {
		close(r.wake)
		r.wake = nil
	}
}

func (r *udpReceiver) close() {
	r.mu.Lock()
	r.closed = true
	r.queue = nil
	r.signal()
	r.mu.Unlock()
}

// incomingDatagrams is an incoming-datagram-stream.
type incomingDatagrams struct{ s *udpSocket }

func (in *incomingDatagrams) Receive(ctx context.Context, maxResults uint64) component.Result[[]udp.IncomingDatagram, network.ErrorCode] {
	if maxResults == 0 {
		return sockOK[[]udp.IncomingDatagram](nil)
	}
	ds, err := in.s.rx.take(int(min(maxResults, maxDatagrams)))
	if err != nil {
		return sockFail[[]udp.IncomingDatagram](errOf[network.ErrorCode](err))
	}
	out := make([]udp.IncomingDatagram, len(ds))
	for i, d := range ds {
		out[i] = udp.IncomingDatagram{Data: d.data, RemoteAddress: addrPortToWIT(d.from)}
	}
	return sockOK(out)
}

func (in *incomingDatagrams) Subscribe(ctx context.Context) poll.Pollable {
	return poll.NewPollable(&pollable{ready: in.s.rx.readable})
}

func (in *incomingDatagrams) Drop() { in.s.streams-- }

// ---------------------------------------------------------------------------
// Sending.

// outgoingDatagrams is an outgoing-datagram-stream. Sending a datagram
// doesn't wait (the OS takes it, or drops it), so check-send always
// permits maxDatagrams, and its pollable is always ready.
type outgoingDatagrams struct {
	s      *udpSocket
	remote netip.AddrPort // the only address it sends to, if valid
	permit uint64         // what check-send last permitted
}

func (out *outgoingDatagrams) CheckSend(ctx context.Context) component.Result[uint64, network.ErrorCode] {
	out.permit = maxDatagrams
	return sockOK[uint64](maxDatagrams)
}

var errSendNotPermitted = errors.New("wasi: send of more datagrams than check-send permitted")

// Send sends datagrams until one fails. More than check-send permitted
// traps, as WASI asks.
func (out *outgoingDatagrams) Send(ctx context.Context, datagrams []udp.OutgoingDatagram) component.Result[uint64, network.ErrorCode] {
	if len(datagrams) == 0 {
		return sockOK[uint64](0)
	}
	if uint64(len(datagrams)) > out.permit {
		panic(errSendNotPermitted)
	}
	out.permit = 0
	var n uint64
	for _, d := range datagrams {
		if err := out.send(ctx, d); err != nil {
			if n > 0 {
				break
			}
			return sockFail[uint64](errOf[network.ErrorCode](err))
		}
		n++
	}
	return sockOK(n)
}

func (out *outgoingDatagrams) send(ctx context.Context, d udp.OutgoingDatagram) error {
	if len(d.Data) > maxDatagramSize {
		return network.ErrorCodeDatagramTooLarge
	}
	to := out.remote
	if d.RemoteAddress.Some {
		a := addrPortFromWIT(d.RemoteAddress.Val)
		if !validRemote(a) || !validFamily(a.Addr(), out.s.v6) || out.remote.IsValid() && a != out.remote {
			return network.ErrorCodeInvalidArgument
		}
		to = a
	}
	if !to.IsValid() {
		return network.ErrorCodeInvalidArgument
	}
	if _, err := out.s.pc.WriteTo(d.Data, net.UDPAddrFromAddrPort(to)); err != nil {
		return sockErrorCode(err)
	}
	return nil
}

func (out *outgoingDatagrams) Subscribe(ctx context.Context) poll.Pollable { return readyPollable() }

func (out *outgoingDatagrams) Drop() { out.s.streams-- }
