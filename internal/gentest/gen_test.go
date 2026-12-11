//go:build (arm64 || amd64) && (darwin || linux || windows)

package gentest

import (
	"context"
	"errors"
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
	"github.com/partite-ai/watigo/internal/gentest/watigo/worlds/factory"
	"github.com/partite-ai/watigo/internal/gentest/watigo/worlds/things"
	"github.com/partite-ai/watigo/internal/gentest/watigo/worlds/worldguest"
	"github.com/partite-ai/watigo/internal/gentest/watigo/worlds/worldguest/counters"
	"github.com/partite-ai/watigo/internal/testenv"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// setup instantiates testdata component name, with define defining its
// imports, and returns the pre-instantiation, store and instance.
func setup(tb testing.TB, name string, define func(*component.Linker) error) (*component.InstancePre, *watigo.Store, *component.Instance) {
	tb.Helper()
	e := testenv.MustEngine(tb)
	c := testenv.Component(tb, e, name)
	l := component.NewLinker(e)
	tb.Cleanup(func() { l.Close() })
	if err := define(l); err != nil {
		tb.Fatal(err)
	}
	pre, err := l.InstantiatePre(c)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { pre.Close() })
	s := watigo.NewStore(e)
	tb.Cleanup(func() { s.Close() })
	inst, err := pre.Instantiate(context.Background(), s)
	if err != nil {
		tb.Fatal(err)
	}
	return pre, s, inst
}

// What an engine made keeps working after the engine closes: a component,
// linker and store made before Close pre-instantiate, instantiate and call
// after it. A linker made after Close is closed.
func TestUseAfterEngineClose(t *testing.T) {
	e, err := watigo.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	c := testenv.Component(t, e, "guest")
	defer c.Close()
	l := component.NewLinker(e)
	defer l.Close()
	h := &testHost{}
	if err := host.Define(l, func(*watigo.Store) host.Impl { return h }); err != nil {
		t.Fatal(err)
	}
	s := watigo.NewStore(e)
	defer s.Close()
	e.Close()

	pre, err := l.InstantiatePre(c)
	if err != nil {
		t.Fatal(err)
	}
	defer pre.Close()
	p, err := api.NewPre(pre)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := range 2 {
		inst, err := pre.Instantiate(ctx, s)
		if err != nil {
			t.Fatalf("instance %d: %v", i, err)
		}
		if n, err := p.Bind(inst).CallAddOne(ctx, 5); err != nil || n != 5 {
			t.Fatalf("instance %d: call-add-one = %d, %v", i, n, err)
		}
	}
	if _, err := component.NewLinker(e).InstantiatePre(c); !errors.Is(err, watigo.ErrClosed) {
		t.Fatalf("a linker made after Close: %v", err)
	}
}

// testHost implements watigo:test/host.
type testHost struct{ logs []string }

func (h *testHost) AddOne(ctx context.Context, x uint32) uint32                 { return x + 1 }
func (h *testHost) Echo(ctx context.Context, v host.Everything) host.Everything { return v }
func (h *testHost) EchoMixed(ctx context.Context, m host.Mixed, n component.Option[float32]) (host.Mixed, component.Option[float32]) {
	return m, n
}
func (h *testHost) EchoScalars(ctx context.Context, a bool, b int8, c uint16, d int64, e float32, f float64, g rune) (bool, int8, uint16, int64, float32, float64, rune) {
	return a, b, c, d, e, f, g
}
func (h *testHost) Log(ctx context.Context, msg string) { h.logs = append(h.logs, msg) }
func (h *testHost) Scale(ctx context.Context, p host.Point, k int32) host.Point {
	return host.Point{X: p.X * k, Y: p.Y * k}
}
func (h *testHost) TakeStrings(ctx context.Context, s []string) uint64 {
	n := 0
	for _, x := range s {
		n += len(x)
	}
	return uint64(n)
}

func everything() host.Everything {
	v := host.Everything{
		A: true, B: -8, C: 200, D: -1600, E: 60000, F: -320000, G: 4000000000,
		H: -1 << 40, I: 1 << 63, J: 1.5, K: -2.25, L: 'é', M: "everything",
		N: []host.Point{{X: 1, Y: 2}, {X: -3, Y: 4}}, O: []string{"x", "", "zz"},
		P: component.Some(host.Point{X: 5, Y: 6}), Q: component.Result[struct{}, string]{IsErr: true, Err: "bad"},
		R: host.WideW31 | host.WideW0 | host.WideW2, T: host.MixedC{Value: "payload"}, U: [][]int16{{1, -2}, nil, {3}},
	}
	v.S.F0, v.S.F1 = 9, "nine"
	return v
}

func newTestGuest(tb testing.TB) (*testHost, *api.Instance) {
	h := &testHost{}
	pre, _, inst := setup(tb, "guest", func(l *component.Linker) error {
		return host.Define(l, func(*watigo.Store) host.Impl { return h })
	})
	p, err := api.NewPre(pre)
	if err != nil {
		tb.Fatal(err)
	}
	return h, p.Bind(inst)
}

func TestGenerated(t *testing.T) {
	h, g := newTestGuest(t)
	if n, err := g.Add(context.Background(), 40, 2); n != 42 || err != nil {
		t.Fatal(n, err)
	}
	if s, err := g.Greet(context.Background(), "go"); s != "hello, go!" || err != nil {
		t.Fatal(s, err)
	}
	if n, err := g.Sum(context.Background(), []uint32{1, 2, 3}); n != 6 || err != nil {
		t.Fatal(n, err)
	}
	if b, err := g.EchoBytes(context.Background(), []byte("bytes")); string(b) != "bytes" || err != nil {
		t.Fatal(b, err)
	}
	if n, err := g.CallAddOne(context.Background(), 5); n != 5 || err != nil {
		t.Fatal(n, err)
	}
	if err := g.CallLog(context.Background(), "hi", 2); err != nil || len(h.logs) != 2 || h.logs[1] != "hi" {
		t.Fatal(err, h.logs)
	}
	if p, err := g.Transform(context.Background(), host.Point{X: 1, Y: -2}, 3); p != (host.Point{X: 3, Y: -6}) || err != nil {
		t.Fatal(p, err)
	}
	want := everything()
	if got, err := g.Echo(context.Background(), want); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("echo:\n got %+v\nwant %+v\n%v", got, want, err)
	}
	for _, m := range []host.Mixed{host.MixedA{Value: 1.5}, host.MixedB{Value: -7}, host.MixedC{Value: "c"}, host.MixedD{}} {
		gm, gn, err := g.EchoMixed(context.Background(), m, component.Some[float32](2))
		if err != nil || gm != m || gn != component.Some[float32](2) {
			t.Fatal(gm, gn, err)
		}
	}
	if _, _, err := g.EchoMixed(context.Background(), nil, component.None[float32]()); err == nil || !strings.Contains(err.Error(), "nil or unknown") {
		t.Fatal("a nil variant:", err)
	}
	if a, b, c, d, e, f, r, err := g.EchoScalars(context.Background(), true, -1, 65535, -5, 0.5, 1e300, '🦀'); !a || b != -1 || c != 65535 || d != -5 || e != 0.5 || f != 1e300 || r != '🦀' || err != nil {
		t.Fatal(a, b, c, d, e, f, r, err)
	}
	if n, err := g.AliasIn(context.Background(), 3, 10); n != 30 || err != nil {
		t.Fatal(n, err)
	}
	s, err := g.Describe(context.Background(), api.ColorBlue, api.ShapeSquare{Value: 2}, api.PermsRead|api.PermsExec, component.Some("o"))
	if err != nil || !strings.Contains(s, "Blue Shape::Square(2.0)") {
		t.Fatal(s, err)
	}
	_, err = g.Describe(context.Background(), api.ColorRed, api.ShapeNone{}, 0, component.None[string]())
	var e7 component.Error[uint32]
	if !errors.As(err, &e7) || e7.Value != 7 {
		t.Fatalf("describe's err case: %v", err)
	}
	if api.ColorGreen.String() != "green" {
		t.Fatal(api.ColorGreen.String())
	}
}

// An enum case or flag the type doesn't have fails the call before it
// runs: the store stays usable.
func TestGeneratedEnumFlagsChecked(t *testing.T) {
	_, g := newTestGuest(t)
	ctx := context.Background()
	if _, err := g.Describe(ctx, api.Color(3), api.ShapeNone{}, 0, component.None[string]()); err == nil || !strings.Contains(err.Error(), "enum case 3 of 3") {
		t.Fatalf("an enum case past the last: %v", err)
	}
	if _, err := g.Describe(ctx, api.ColorRed, api.ShapeNone{}, 1<<3, component.None[string]()); err == nil || !strings.Contains(err.Error(), "more than 3 flags") {
		t.Fatalf("a flag past the last: %v", err)
	}
	if s, err := g.Describe(ctx, api.ColorBlue, api.ShapeSquare{Value: 2}, api.PermsRead, component.Some("o")); err != nil || !strings.Contains(s, "Blue") {
		t.Fatalf("a call after: %q, %v", s, err)
	}
}

// The generated host side, called directly: Define's functions decode what
// the guest passes, and the generated Bind of the same interface encodes it.
func TestGeneratedNotExported(t *testing.T) {
	pre, _, _ := setup(t, "guest", func(l *component.Linker) error {
		return host.Define(l, func(*watigo.Store) host.Impl { return &testHost{} })
	})
	if _, err := host.NewPre(pre); err == nil {
		t.Fatal("the guest doesn't export watigo:test/host")
	}
}

// counter implements watigo:res/host's counter.
type counter struct {
	n     uint32
	drops *int
}

func (c *counter) Add(ctx context.Context, n uint32) uint32 { c.n += n; return c.n }
func (c *counter) Get(ctx context.Context) uint32           { return c.n }
func (c *counter) Drop()                                    { *c.drops++ }

type resHost struct{ drops int }

func (h *resHost) NewCounter(ctx context.Context, start uint32) reshost.CounterImpl {
	return &counter{n: start, drops: &h.drops}
}
func (h *resHost) MakeCounter(ctx context.Context, start uint32) reshost.Counter {
	return reshost.NewCounter(&counter{n: start * 10, drops: &h.drops})
}
func (h *resHost) Parse(ctx context.Context, s string) component.Result[uint32, string] {
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return component.ResultError[uint32]("not a number: " + s)
	}
	return component.ResultOK[string](uint32(n))
}
func (h *resHost) Check(ctx context.Context, ok bool) bool { return ok }

func newResGuest(tb testing.TB) (*resHost, *resapi.Instance) {
	h := &resHost{}
	pre, _, inst := setup(tb, "resguest", func(l *component.Linker) error {
		return reshost.Define(l, func(*watigo.Store) reshost.Impl { return h })
	})
	_ = pre
	g, err := resapi.Bind(inst)
	if err != nil {
		tb.Fatal(err)
	}
	return h, g
}

func TestGeneratedResources(t *testing.T) {
	h, g := newResGuest(t)

	// A Go counter, borrowed by the guest.
	c := reshost.NewCounter(&counter{n: 1, drops: &h.drops})
	if n, err := g.Bump(context.Background(), c, 2); n != 5 || err != nil {
		t.Fatal(n, err)
	}
	if n, err := c.Add(context.Background(), 1); n != 6 || err != nil {
		t.Fatal(n, err)
	}
	// Moved to the guest, and back.
	back, err := g.Pass(context.Background(), c)
	if err != nil || back.Impl() != c.Impl() {
		t.Fatal(back, err)
	}
	if _, err := g.Bump(context.Background(), c, 1); !errors.Is(err, component.ErrMoved) {
		t.Fatal("bump with a moved counter:", err)
	}
	// Made by the guest through the generated constructor and make-counter.
	m := must(g.Make(context.Background(), 7))
	if n := must(m.Get(context.Background())); n != 8 {
		t.Fatal(n)
	}
	if n := must(must(g.Make2(context.Background(), 3)).Get(context.Background())); n != 30 {
		t.Fatal(n)
	}
	// Kept by the guest, then dropped by it: the Go destructor runs.
	drops := h.drops
	must(0, g.Keep(context.Background(), m))
	must(0, g.DropKept(context.Background()))
	if h.drops != drops+1 {
		t.Fatal("drops", h.drops, drops)
	}
	if err := back.Close(context.Background()); err != nil || h.drops != drops+2 {
		t.Fatal(err, h.drops)
	}

	// Guest accs: methods dispatch to the guest.
	a := must(g.NewAcc(context.Background(), 10))
	must(0, a.Push(context.Background(), 2))
	if n := must(a.Total(context.Background())); n != 12 {
		t.Fatal(n)
	}
	if a.Impl() != nil {
		t.Fatal("a guest acc has a Go implementation")
	}
	if n := must(g.TotalOf(context.Background(), a)); n != 12 {
		t.Fatal(n)
	}
	if n := must(g.Live(context.Background())); n != 1 {
		t.Fatal("live", n)
	}
	if n := must(g.Consume(context.Background(), a)); n != 12 {
		t.Fatal(n)
	}
	if n := must(g.Live(context.Background())); n != 0 {
		t.Fatal("live", n)
	}

	// Lists of resources.
	accs := must(g.MakeAccs(context.Background(), 3))
	if n := must(g.SumAccs(context.Background(), accs)); n != 3 {
		t.Fatal(n)
	}
	if n := must(accs[2].Total(context.Background())); n != 2 {
		t.Fatal(n)
	}
	for _, a := range accs {
		a.Close(context.Background())
	}
	if n := must(g.Live(context.Background())); n != 0 {
		t.Fatal("live", n)
	}
	cs := must(g.MakeCounters(context.Background(), 4))
	if cs[3].Impl().(*counter).n != 3 {
		t.Fatal(cs[3].Impl())
	}
	drops = h.drops
	if n := must(g.SumCounters(context.Background(), cs)); n != 6 || h.drops != drops+4 {
		t.Fatal(n, h.drops-drops)
	}

	// Results: the guest's err case through the host's.
	if n, err := g.TryParse(context.Background(), "41"); n != 42 || err != nil {
		t.Fatal(n, err)
	}
	_, err = g.TryParse(context.Background(), "x")
	var es component.Error[string]
	if !errors.As(err, &es) || es.Value != "not a number: x" {
		t.Fatal(err)
	}
	if err := g.TryCheck(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if err := g.TryCheck(context.Background(), false); !errors.As(err, new(component.Error[struct{}])) {
		t.Fatal(err)
	}
}

func BenchmarkGenerated(b *testing.B) {
	_, g := newTestGuest(b)
	b.Run("Add", func(b *testing.B) {
		for b.Loop() {
			g.Add(context.Background(), 1, 2)
		}
	})
	b.Run("Transform", func(b *testing.B) {
		for b.Loop() {
			g.Transform(context.Background(), host.Point{X: 1, Y: 2}, 3)
		}
	})
	b.Run("Greet", func(b *testing.B) {
		for b.Loop() {
			g.Greet(context.Background(), "go")
		}
	})
	b.Run("HostAddOne", func(b *testing.B) { // per host call
		for b.Loop() {
			g.CallAddOne(context.Background(), 100)
		}
		b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/100, "ns/hostcall")
	})
	ev := everything()
	b.Run("Echo", func(b *testing.B) {
		for b.Loop() {
			g.Echo(context.Background(), ev)
		}
	})
	_, r := newResGuest(b)
	b.Run("BumpBorrow", func(b *testing.B) {
		c := reshost.NewCounter(&counter{drops: new(int)})
		for b.Loop() {
			r.Bump(context.Background(), c, 1)
		}
	})
}

// shouter implements the worldguest world's imports.
type shouter struct{ felt []worldguest.Mood }

func (s *shouter) Shout(ctx context.Context, p worldguest.Pair) worldguest.Pair {
	return worldguest.Pair{A: p.A * 2, B: strings.ToUpper(p.B) + "!"}
}
func (s *shouter) Feel(ctx context.Context, m worldguest.Mood) worldguest.Mood {
	s.felt = append(s.felt, m)
	return (m + 1) % 3
}

func newWorldGuest(tb testing.TB) (*shouter, *component.InstancePre, *component.Instance) {
	h := &shouter{}
	pre, _, inst := setup(tb, "worldguest", func(l *component.Linker) error {
		return worldguest.Define(l, func(*watigo.Store) worldguest.Impl { return h })
	})
	return h, pre, inst
}

// A world's own functions and types, and an interface declared in it.
func TestGeneratedWorld(t *testing.T) {
	h, _, inst := newWorldGuest(t)
	w := must(worldguest.Bind(inst))
	if p := must(w.Twice(context.Background(), worldguest.Pair{A: 3, B: "hi"})); p != (worldguest.Pair{A: 12, B: "HI!!"}) {
		t.Fatal(p)
	}
	if m := must(w.Ask(context.Background(), worldguest.MoodBored)); m != worldguest.MoodHappy || len(h.felt) != 1 || h.felt[0] != worldguest.MoodBored {
		t.Fatal(m, h.felt)
	}
	if n := must(w.Measure(context.Background(), worldguest.ShapeLine{Value: 7})); n != 7 {
		t.Fatal(n)
	}
	if n := must(w.Measure(context.Background(), worldguest.ShapeDot{})); n != 0 {
		t.Fatal(n)
	}
	if w2 := must(worldguest.Bind(inst)); w2 != w {
		t.Fatal("Bind made new bindings for the same instance")
	}
	c := must(counters.Bind(inst))
	for want := uint32(1); want <= 3; want++ {
		if n := must(c.Next(context.Background())); n != want {
			t.Fatal(n, want)
		}
	}
	// Reflection agrees with the generated types.
	pre := inst.Pre()
	ask := must(component.Bind[func(context.Context, *component.Instance, worldguest.Mood) (worldguest.Mood, error)](pre, "", "ask"))
	if m := must(ask(context.Background(), inst, worldguest.MoodHappy)); m != worldguest.MoodSad {
		t.Fatal(m)
	}
}

// A resource implemented by the guest and returned through another
// interface than its own: its methods find their bindings through the
// handle's instance.
func TestGeneratedCrossInterfaceResource(t *testing.T) {
	_, pre, inst := newWorldGuest(t)
	f := must(factory.Bind(inst))
	th := must(f.Make(context.Background(), "one"))
	if n := must(th.Name(context.Background())); n != "one" {
		t.Fatal(n)
	}
	must(0, th.Rename(context.Background(), "uno"))
	if n := must(f.NameOf(context.Background(), th)); n != "uno" {
		t.Fatal(n)
	}
	many := must(f.MakeMany(context.Background(), []string{"a", "b"}))
	if n := must(many[1].Name(context.Background())); n != "b" {
		t.Fatal(n)
	}
	// The handle's type is the pre's, as the generated Pre reports it.
	tp := must(things.NewPre(pre))
	rt := must(tp.ThingResource())
	if th.Handle().Type() != rt || many[0].Handle().Type() != rt || rt == things.ThingResource {
		t.Fatal("thing's type", th.Handle().Type(), rt)
	}
	if th.Handle().Instance() != inst {
		t.Fatal("thing's instance")
	}
	// The things bindings were made once, and shared.
	tb := must(things.Bind(inst))
	g := must(tb.NewThing(context.Background(), "made"))
	if n := must(f.NameOf(context.Background(), g)); n != "made" {
		t.Fatal(n)
	}
	for _, x := range append(many, th, g) {
		if err := x.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := th.Name(context.Background()); err == nil {
		t.Fatal("a closed thing's method worked")
	}

	// In another instance of the same pre, the same type; the bindings are
	// that instance's.
	s2 := watigo.NewStore(testenv.MustEngine(t))
	defer s2.Close()
	inst2 := must(pre.Instantiate(context.Background(), s2))
	th2 := must(must(factory.Bind(inst2)).Make(context.Background(), "two"))
	if th2.Handle().Type() != rt || th2.Handle().Instance() != inst2 {
		t.Fatal("second instance's thing")
	}
	if n := must(th2.Name(context.Background())); n != "two" {
		t.Fatal(n)
	}
}

// Re-exported Go resources have Go's type at the pre level too.
func TestGeneratedPreResource(t *testing.T) {
	h := &resHost{}
	pre, _, _ := setup(t, "resguest", func(l *component.Linker) error {
		return reshost.Define(l, func(*watigo.Store) reshost.Impl { return h })
	})
	p := must(resapi.NewPre(pre))
	if r := must(p.AccResource()); r == resapi.AccResource || r == nil {
		t.Fatal("acc", r)
	}
	if r := must(pre.Resource("watigo:res/api", "counter")); r != reshost.CounterResource {
		t.Fatal("counter, re-exported:", r)
	}
}

// ctxHost is a testHost whose add-one records the context it was called
// with.
type ctxHost struct {
	testHost
	got context.Context
}

func (h *ctxHost) AddOne(ctx context.Context, x uint32) uint32 {
	h.got = ctx
	return x + 1
}

type ctxKey struct{}

// The context of a call into the guest reaches the Go functions the guest
// calls; an ended context refuses the call without spoiling the instance.
func TestContext(t *testing.T) {
	h := &ctxHost{}
	_, _, inst := setup(t, "guest", func(l *component.Linker) error {
		return host.Define(l, func(*watigo.Store) host.Impl { return h })
	})
	g := must(api.Bind(inst))

	ctx := context.WithValue(context.Background(), ctxKey{}, "call")
	// call-add-one(n) is n calls of add-one.
	if r, err := g.CallAddOne(ctx, 2); err != nil || r != 2 {
		t.Fatal(r, err)
	}
	if h.got == nil || h.got.Value(ctxKey{}) != "call" {
		t.Fatalf("host got %v", h.got)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	h.got = nil
	if _, err := g.CallAddOne(cancelled, 1); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if h.got != nil {
		t.Fatal("the host was called")
	}
	if r, err := g.CallAddOne(context.Background(), 3); err != nil || r != 3 {
		t.Fatal(r, err)
	}
}
