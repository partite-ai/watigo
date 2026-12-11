//go:build (arm64 || amd64) && (darwin || linux || windows)

package gentest

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"runtime"
	"sync"
	"testing"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	resapi "github.com/partite-ai/watigo/internal/gentest/watigo/res/api"
	reshost "github.com/partite-ai/watigo/internal/gentest/watigo/res/host"
	"github.com/partite-ai/watigo/internal/gentest/watigo/test/api"
	"github.com/partite-ai/watigo/internal/gentest/watigo/test/host"
)

// Host functions may call back into the store they are called from, through
// the same bindings as any other code: exports, and the methods of resources
// the guest implements. The calls nest in the call running the host
// function, to any depth.

// maxNest is how deeply the tests' host functions nest calls.
const maxNest = 4

// nestHost's host functions call back into the instance calling them.
type nestHost struct {
	testHost
	t       testing.TB
	inst    *api.Instance
	depth   int
	deepest int    // the deepest echo
	big     []byte // larger than the results the blob copies before post-return
}

// AddOne nests call-add-one, which calls it, maxNest deep.
func (h *nestHost) AddOne(ctx context.Context, x uint32) uint32 {
	if x == 0 && h.depth < maxNest {
		h.depth++
		if n, err := h.inst.CallAddOne(context.Background(), 3); n != 3 || err != nil {
			h.t.Errorf("call-add-one(3) at depth %d = %d, %v", h.depth, n, err)
		}
		h.depth--
	}
	return x + 1
}

// Echo nests echo, which calls it, maxNest deep, and makes calls with
// strings and lists in their results at every depth: each depth's results
// must survive the calls nested in it.
func (h *nestHost) Echo(ctx context.Context, v host.Everything) host.Everything {
	h.deepest = max(h.deepest, h.depth)
	if h.depth < maxNest {
		h.depth++
		if got, err := h.inst.Echo(context.Background(), api.Everything(v)); err != nil || !reflect.DeepEqual(host.Everything(got), v) {
			h.t.Errorf("echo at depth %d: %v\n got %#v", h.depth, err, got)
		}
		h.depth--
	}
	if s, err := h.inst.Greet(context.Background(), "nested"); s != "hello, nested!" || err != nil {
		h.t.Errorf("greet at depth %d = %q, %v", h.depth, s, err)
	}
	if b, err := h.inst.EchoBytes(context.Background(), h.big); !bytes.Equal(b, h.big) || err != nil {
		h.t.Errorf("echo-bytes at depth %d: %v", h.depth, err)
	}
	return v
}

// Log("panic") panics; Log("nest") makes a call whose host function panics.
func (h *nestHost) Log(ctx context.Context, msg string) {
	switch msg {
	case "panic":
		panic("boom")
	case "nest":
		var trap *watigo.Trap
		if err := h.inst.CallLog(context.Background(), "panic", 1); !errors.As(err, &trap) || trap.Panic != "boom" {
			h.t.Errorf("nested call of a panicking host function: %v", err)
		}
	}
}

func newNestGuest(t *testing.T) (*nestHost, *watigo.Store) {
	h := &nestHost{t: t, big: bytes.Repeat([]byte("nested"), 1000)}
	pre, s, inst := setup(t, "guest", func(l *component.Linker) error {
		return host.Define(l, func(*watigo.Store) host.Impl { return h })
	})
	h.inst = must(api.NewPre(pre)).Bind(inst)
	return h, s
}

// gcHammer collects garbage until the test ends: calls must survive a GC,
// and stacks moving, at any point.
func gcHammer(t *testing.T) {
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				runtime.GC()
			}
		}
	})
	t.Cleanup(func() { close(stop); wg.Wait() })
}

func TestNestedCalls(t *testing.T) {
	gcHammer(t)
	h, _ := newNestGuest(t)
	want := everything()
	for range 50 {
		if n, err := h.inst.CallAddOne(context.Background(), 5); n != 5 || err != nil {
			t.Fatalf("call-add-one(5) = %d, %v", n, err)
		}
		if got, err := h.inst.Echo(context.Background(), api.Everything(want)); err != nil || !reflect.DeepEqual(host.Everything(got), want) {
			t.Fatalf("echo: %v\n got %#v", err, got)
		}
		if t.Failed() {
			return
		}
	}
	if h.deepest != maxNest {
		t.Fatalf("echo nested %d deep, not %d", h.deepest, maxNest)
	}
}

// A trap in a nested call is the host function's error; the instance is
// then trapped for the calls it is nested in too, as in wasmtime.
func TestNestedTrap(t *testing.T) {
	h, s := newNestGuest(t)
	if err := h.inst.CallLog(context.Background(), "nest", 1); err == nil {
		t.Fatal("call-log continued in a trapped instance")
	}
	if _, err := h.inst.Add(context.Background(), 1, 2); err == nil {
		t.Fatal("trapped instance still usable")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

// nestCounter calls back into the guest when the guest adds to it: the
// methods, constructor and destructor of a resource the guest implements.
type nestCounter struct {
	counter
	t   testing.TB
	g   *resapi.Instance
	acc resapi.Acc
}

func (c *nestCounter) Add(ctx context.Context, n uint32) uint32 {
	if err := c.acc.Push(context.Background(), uint64(n)); err != nil {
		c.t.Error("push:", err)
	}
	a, err := c.g.NewAcc(context.Background(), 7)
	if err != nil {
		c.t.Fatal("new acc:", err)
	}
	if n, err := a.Total(context.Background()); n != 7 || err != nil {
		c.t.Error("total:", n, err)
	}
	if n, err := c.g.Live(context.Background()); n != 2 || err != nil {
		c.t.Error("live:", n, err)
	}
	if err := a.Close(context.Background()); err != nil { // the guest's destructor
		c.t.Error("close:", err)
	}
	return c.counter.Add(context.Background(), n)
}

func TestNestedGuestResources(t *testing.T) {
	gcHammer(t)
	h, g := newResGuest(t)
	acc := must(g.NewAcc(context.Background(), 0))
	c := &nestCounter{counter: counter{drops: &h.drops}, t: t, g: g, acc: acc}
	rc := reshost.NewCounter(c)
	for i := range 20 {
		// bump adds to the counter twice.
		if n, err := g.Bump(context.Background(), rc, 2); n != uint32(4*(i+1)) || err != nil {
			t.Fatalf("bump = %d, %v", n, err)
		}
	}
	if n := must(acc.Total(context.Background())); n != 80 { // the nested pushes
		t.Fatal("total", n)
	}
	if n := must(rc.Get(context.Background())); n != 80 {
		t.Fatal("total", n)
	}
	if n := must(g.Live(context.Background())); n != 1 {
		t.Fatal("live", n)
	}
}
