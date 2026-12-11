//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi

import (
	"context"
	"errors"
	"testing"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/internal/testenv"
	instancenetwork "github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/instance-network"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/sockets/network"
)

// The test components don't import wasi:sockets, so the stub is tested
// directly: Define defines it, and its functions fail with not-supported.

func TestSocketsDefine(t *testing.T) {
	l := component.NewLinker(testenv.MustEngine(t))
	defer l.Close()
	if err := Define(l); err != nil {
		t.Fatal(err)
	}
	// The sockets interfaces are defined: defining one again fails.
	if err := instancenetwork.Define(l, func(*watigo.Store) instancenetwork.Impl { return noSockets{} }); err == nil {
		t.Error("wasi:sockets/instance-network was not defined")
	}
}

func TestSocketsNotSupported(t *testing.T) {
	var s noSockets
	n := s.InstanceNetwork(context.Background())
	if _, ok := n.Impl().(noNetwork); !ok {
		t.Errorf("instance-network: got %T, want noNetwork", n.Impl())
	}
	check := func(name string, err error) {
		t.Helper()
		var code network.ErrorCode
		if !errors.As(err, &code) || code != network.ErrorCodeNotSupported {
			t.Errorf("%s: got %v, want not-supported", name, err)
		}
	}
	tcp, err := res1(s.CreateTcpSocket(context.Background(), network.IpAddressFamilyIpv4))
	if !tcp.IsZero() {
		t.Errorf("create-tcp-socket: got a socket")
	}
	check("create-tcp-socket", err)
	udp, err := res1(s.CreateUdpSocket(context.Background(), network.IpAddressFamilyIpv6))
	if !udp.IsZero() {
		t.Errorf("create-udp-socket: got a socket")
	}
	check("create-udp-socket", err)
	stream, err := res1(s.ResolveAddresses(context.Background(), n, "example.com"))
	if !stream.IsZero() {
		t.Errorf("resolve-addresses: got a stream")
	}
	check("resolve-addresses", err)
}
