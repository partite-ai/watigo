// Package watigobench runs bench/SCENARIOS.md on watigo, through the
// generated bindings (cmd/witgen) that a watigo user would call.
package watigobench

import (
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	resapi "github.com/partite-ai/watigo/internal/gentest/watigo/res/api"
	reshost "github.com/partite-ai/watigo/internal/gentest/watigo/res/host"
	"github.com/partite-ai/watigo/internal/gentest/watigo/test/api"
	"github.com/partite-ai/watigo/internal/gentest/watigo/test/host"
	"github.com/partite-ai/watigo/internal/testenv"
	"github.com/partite-ai/watigo/wasi"
)

func BenchmarkWatigo(b *testing.B) {
	g := newGuest(b)
	b.Run("add", func(b *testing.B) {
		check(b, "add", must(g.Add(context.Background(), 1, 2)), uint32(3))
		b.ReportAllocs()
		for b.Loop() {
			g.Add(context.Background(), 1, 2)
		}
	})
	b.Run("greet", func(b *testing.B) {
		check(b, "greet", must(g.Greet(context.Background(), "go")), "hello, go!")
		b.ReportAllocs()
		for b.Loop() {
			g.Greet(context.Background(), "go")
		}
	})
	b.Run("transform", func(b *testing.B) {
		p := host.Point{X: 1, Y: 2}
		check(b, "transform", must(g.Transform(context.Background(), p, 3)), host.Point{X: 3, Y: 6})
		b.ReportAllocs()
		for b.Loop() {
			g.Transform(context.Background(), p, 3)
		}
	})
	b.Run("host-call", func(b *testing.B) {
		check(b, "call-add-one", must(g.CallAddOne(context.Background(), 100)), uint32(100))
		b.ReportAllocs()
		for b.Loop() {
			g.CallAddOne(context.Background(), 100)
		}
		b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/100, "ns/hostcall")
	})
	b.Run("sum-list", func(b *testing.B) {
		xs := make([]uint32, 1000)
		for i := range xs {
			xs[i] = uint32(i)
		}
		check(b, "sum", must(g.Sum(context.Background(), xs)), uint64(499500))
		b.ReportAllocs()
		for b.Loop() {
			g.Sum(context.Background(), xs)
		}
	})
	b.Run("echo-bytes", func(b *testing.B) {
		in := make([]byte, 4096)
		for i := range in {
			in[i] = byte(i % 251)
		}
		check(b, "echo-bytes", must(g.EchoBytes(context.Background(), in)), in)
		b.ReportAllocs()
		for b.Loop() {
			g.EchoBytes(context.Background(), in)
		}
	})
	b.Run("echo", func(b *testing.B) {
		v := everything()
		check(b, "echo", must(g.Echo(context.Background(), v)), v)
		b.ReportAllocs()
		for b.Loop() {
			g.Echo(context.Background(), v)
		}
	})

	r := newResGuest(b)
	b.Run("bump", func(b *testing.B) {
		c := reshost.NewCounter(&counter{})
		check(b, "bump", must(r.Bump(context.Background(), c, 1)), uint32(2))
		b.ReportAllocs()
		for b.Loop() {
			r.Bump(context.Background(), c, 1)
		}
	})
	b.Run("acc-push", func(b *testing.B) {
		a := must(r.NewAcc(context.Background(), 0))
		defer a.Close(context.Background())
		b.ReportAllocs()
		for b.Loop() {
			a.Push(context.Background(), 1)
		}
		check(b, "acc total", must(a.Total(context.Background())), uint64(b.N))
	})
	b.Run("acc-lifecycle", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			a, _ := r.NewAcc(context.Background(), 0)
			a.Close(context.Background())
		}
		check(b, "live accs", must(r.Live(context.Background())), uint32(0))
	})

	b.Run("http-echo", func(b *testing.B) {
		p := newProxy(b)
		serve := func() (int, string) {
			s := watigo.NewStore(p.e, wasi.WithConfig(wasi.Config{}))
			defer s.Close()
			inst, err := p.pre.Instantiate(context.Background(), s)
			if err != nil {
				b.Fatal(err)
			}
			req := httptest.NewRequest("POST", "/echo", strings.NewReader("hello"))
			req.Header.Set("X-In", "v")
			rec := httptest.NewRecorder()
			if err := p.proxy.Handle(context.Background(), inst, rec, req); err != nil {
				b.Fatal(err)
			}
			resp := rec.Result()
			body, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(body)
		}
		code, body := serve()
		check(b, "http-echo", strconv.Itoa(code)+" "+body, "200 HELLO")
		b.ReportAllocs()
		for b.Loop() {
			serve()
		}
	})
	b.Run("command", func(b *testing.B) {
		c := newCommand(b)
		var out bytes.Buffer
		run := func() int {
			out.Reset()
			s := watigo.NewStore(c.e, wasi.WithConfig(wasi.Config{Args: []string{"wasicmd", "hello"}, Stdout: &out}))
			defer s.Close()
			inst, err := c.pre.Instantiate(context.Background(), s)
			if err != nil {
				b.Fatal(err)
			}
			code, err := c.cmd.Run(context.Background(), inst)
			if err != nil {
				b.Fatal(err)
			}
			return code
		}
		code := run()
		check(b, "command", strconv.Itoa(code)+" "+out.String(), "0 hello from wasi\n")
		b.ReportAllocs()
		for b.Loop() {
			run()
		}
	})
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func check[T any](b *testing.B, what string, got, want T) {
	b.Helper()
	if !reflect.DeepEqual(got, want) {
		b.Fatalf("%s = %#v, want %#v", what, got, want)
	}
}

func everything() host.Everything {
	v := host.Everything{
		A: true, B: -8, C: 200, D: -1600, E: 60000, F: -320000, G: 4000000000,
		H: -1 << 40, I: 1 << 63, J: 1.5, K: -2.25, L: 'é', M: "everything",
		N: []host.Point{{X: 1, Y: 2}, {X: -3, Y: 4}}, O: []string{"x", "", "zz"},
		P: component.Some(host.Point{X: 5, Y: 6}), Q: component.Result[struct{}, string]{IsErr: true, Err: "bad"},
		R: host.WideW31 | host.WideW0 | host.WideW2, T: host.MixedC{Value: "payload"}, U: [][]int16{{1, -2}, nil, {3}}, // an empty list lifts to nil
	}
	v.S.F0, v.S.F1 = 9, "nine"
	return v
}

// watigo:test/host, as SCENARIOS.md describes it.
type testHost struct{}

func (testHost) AddOne(ctx context.Context, x uint32) uint32                 { return x + 1 }
func (testHost) Echo(ctx context.Context, v host.Everything) host.Everything { return v }
func (testHost) EchoMixed(ctx context.Context, m host.Mixed, n component.Option[float32]) (host.Mixed, component.Option[float32]) {
	return m, n
}
func (testHost) EchoScalars(ctx context.Context, a bool, b int8, c uint16, d int64, e float32, f float64, g rune) (bool, int8, uint16, int64, float32, float64, rune) {
	return a, b, c, d, e, f, g
}
func (testHost) Log(context.Context, string) {}
func (testHost) Scale(ctx context.Context, p host.Point, k int32) host.Point {
	return host.Point{X: p.X * k, Y: p.Y * k}
}
func (testHost) TakeStrings(ctx context.Context, s []string) uint64 {
	n := 0
	for _, x := range s {
		n += len(x)
	}
	return uint64(n)
}

// watigo:res/host.
type counter struct{ n uint32 }

func (c *counter) Add(ctx context.Context, n uint32) uint32 { c.n += n; return c.n }
func (c *counter) Get(ctx context.Context) uint32           { return c.n }

type resHost struct{}

func (resHost) NewCounter(ctx context.Context, start uint32) reshost.CounterImpl {
	return &counter{n: start}
}
func (resHost) MakeCounter(ctx context.Context, start uint32) reshost.Counter {
	return reshost.NewCounter(&counter{n: start})
}
func (resHost) Parse(ctx context.Context, s string) component.Result[uint32, string] {
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return component.ResultError[uint32](s)
	}
	return component.ResultOK[string](uint32(n))
}
func (resHost) Check(ctx context.Context, ok bool) bool { return ok }

// instantiate compiles (or loads) guest name, defines its imports and
// instantiates it in a new store.
func instantiate(b *testing.B, name string, define func(*component.Linker) error) (*component.InstancePre, *component.Instance) {
	e := testenv.MustEngine(b)
	l := component.NewLinker(e)
	b.Cleanup(func() { l.Close() })
	if err := define(l); err != nil {
		b.Fatal(err)
	}
	pre, err := l.InstantiatePre(testenv.Component(b, e, name))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { pre.Close() })
	s := watigo.NewStore(e)
	b.Cleanup(func() { s.Close() })
	inst, err := pre.Instantiate(context.Background(), s)
	if err != nil {
		b.Fatal(err)
	}
	return pre, inst
}

func newGuest(b *testing.B) *api.Instance {
	pre, inst := instantiate(b, "guest", func(l *component.Linker) error {
		return host.Define(l, func(*watigo.Store) host.Impl { return testHost{} })
	})
	p, err := api.NewPre(pre)
	if err != nil {
		b.Fatal(err)
	}
	return p.Bind(inst)
}

func newResGuest(b *testing.B) *resapi.Instance {
	_, inst := instantiate(b, "resguest", func(l *component.Linker) error {
		return reshost.Define(l, func(*watigo.Store) reshost.Impl { return resHost{} })
	})
	r, err := resapi.Bind(inst)
	if err != nil {
		b.Fatal(err)
	}
	return r
}

type wasiGuest struct {
	e   *watigo.Engine
	pre *component.InstancePre
}

func newWASIGuest(b *testing.B, name string) wasiGuest {
	e := testenv.MustEngine(b)
	l := component.NewLinker(e)
	b.Cleanup(func() { l.Close() })
	if err := wasi.Define(l); err != nil {
		b.Fatal(err)
	}
	pre, err := l.InstantiatePre(testenv.Component(b, e, name))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { pre.Close() })
	return wasiGuest{e, pre}
}

type proxy struct {
	wasiGuest
	proxy *wasi.Proxy
}

func newProxy(b *testing.B) proxy {
	g := newWASIGuest(b, "httpproxy")
	p, err := wasi.NewProxy(g.pre)
	if err != nil {
		b.Fatal(err)
	}
	return proxy{g, p}
}

type command struct {
	wasiGuest
	cmd *wasi.Command
}

func newCommand(b *testing.B) command {
	g := newWASIGuest(b, "wasicmd")
	c, err := wasi.NewCommand(g.pre)
	if err != nil {
		b.Fatal(err)
	}
	return command{g, c}
}
