//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi

import (
	"context"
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

// noSockets is wasi:sockets, as a stub: every operation reports
// not-supported. It is there so that components importing wasi:sockets
// link. instance-network gives a network handle, which has no methods;
// creating a socket and resolving a name fail with not-supported, so no
// socket or resolve-address-stream ever exists whose methods could be
// called.
type noSockets struct{}

// noNetwork is the network instance-network gives.
type noNetwork struct{}

// defineSockets defines the wasi:sockets stub in l.
func defineSockets(l *component.Linker) error {
	for _, err := range []error{
		network.Define(l, func(*watigo.Store) network.Impl { return noSockets{} }),
		instancenetwork.Define(l, func(*watigo.Store) instancenetwork.Impl { return noSockets{} }),
		tcp.Define(l, func(*watigo.Store) tcp.Impl { return noSockets{} }),
		tcpcreatesocket.Define(l, func(*watigo.Store) tcpcreatesocket.Impl { return noSockets{} }),
		udp.Define(l, func(*watigo.Store) udp.Impl { return noSockets{} }),
		udpcreatesocket.Define(l, func(*watigo.Store) udpcreatesocket.Impl { return noSockets{} }),
		ipnamelookup.Define(l, func(*watigo.Store) ipnamelookup.Impl { return noSockets{} }),
	} {
		if err != nil {
			return err
		}
	}
	return nil
}

func (noSockets) InstanceNetwork(ctx context.Context) network.Network {
	return network.NewNetwork(noNetwork{})
}

func (noSockets) CreateTcpSocket(context.Context, network.IpAddressFamily) component.Result[tcp.TcpSocket, network.ErrorCode] {
	return component.ResultError[tcp.TcpSocket](network.ErrorCodeNotSupported)
}

func (noSockets) CreateUdpSocket(context.Context, network.IpAddressFamily) component.Result[udp.UdpSocket, network.ErrorCode] {
	return component.ResultError[udp.UdpSocket](network.ErrorCodeNotSupported)
}

func (noSockets) ResolveAddresses(context.Context, network.Network, string) component.Result[ipnamelookup.ResolveAddressStream, network.ErrorCode] {
	return component.ResultError[ipnamelookup.ResolveAddressStream](network.ErrorCodeNotSupported)
}
