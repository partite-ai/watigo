//go:build (arm64 || amd64) && (darwin || linux || windows) && !watigo_nocompiler

package watigo

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"
)

// GC references as Refs (internal/testdata/refs.wat).

type refsEnv struct {
	t    *testing.T
	s    *Store
	inst *Instance
	// The module's imports.
	echo func(r Ref) (Ref, error)
	node func(v int64) (Ref, error)
}

func newRefsEnv(t *testing.T) *refsEnv {
	t.Helper()
	e, err := engine()
	if err != nil {
		t.Fatal(err)
	}
	wasm, err := os.ReadFile("internal/testdata/refs.wasm")
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.CompileModule(wasm)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	v := &refsEnv{t: t, s: NewStore(e)}
	t.Cleanup(func() { v.s.Close() })
	echo := func(ctx context.Context, _ *Caller, stack []uint64) (err error) {
		r, err := v.echo(Ref(stack[0]))
		stack[0] = uint64(r)
		return err
	}
	node := func(ctx context.Context, _ *Caller, stack []uint64) error {
		r, err := v.node(int64(stack[0]))
		stack[0] = uint64(r)
		return err
	}
	if v.inst, err = v.s.Instantiate(context.Background(), m, []Extern{
		mustHostFunc(FuncType{[]ValType{ExternRef}, []ValType{ExternRef}}, echo),
		mustHostFunc(FuncType{[]ValType{I64}, []ValType{NullableConcreteRef}}, node),
	}); err != nil {
		t.Fatal(err)
	}
	return v
}

// call calls export name, which has at most one result, and returns it.
func (v *refsEnv) call(name string, args ...uint64) (uint64, error) {
	f, err := v.inst.Func(name)
	if err != nil {
		v.t.Fatal(err)
	}
	stack := make([]uint64, max(len(args), 1))
	copy(stack, args)
	err = f.Call(context.Background(), stack)
	return stack[0], err
}

func (v *refsEnv) must(name string, args ...uint64) uint64 {
	v.t.Helper()
	r, err := v.call(name, args...)
	if err != nil {
		v.t.Fatalf("%s: %v", name, err)
	}
	return r
}

func (v *refsEnv) newExtern(x any) Ref {
	v.t.Helper()
	r, err := v.s.NewExternRef(x)
	if err != nil {
		v.t.Fatal(err)
	}
	return r
}

func wantErr(t *testing.T, what string, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s: error %v, want %q", what, err, want)
	}
}

type thing struct{ n int }

func TestExternRef(t *testing.T) {
	v := newRefsEnv(t)
	x := &thing{1}
	r := v.newExtern(x)
	r2 := Ref(v.must("same", uint64(r)))
	if r2 == 0 || r2 == r {
		t.Fatalf("same(%#x) = %#x, want a new Ref", r, r2)
	}
	if got, err := v.s.ExternValue(r2); err != nil || got != x {
		t.Fatalf("ExternValue = %v, %v", got, err)
	}
	if err := v.s.Release(r2); err != nil {
		t.Fatal(err)
	}
	_, err := v.s.ExternValue(r2)
	wantErr(t, "ExternValue after Release", err, "released")
	_, err = v.call("same", uint64(r2))
	wantErr(t, "passing a released Ref", err, "argument 0: Ref")
	wantErr(t, "Release twice", v.s.Release(r2), "released")
	if got, err := v.s.ExternValue(r); err != nil || got != x {
		t.Fatalf("the first Ref: ExternValue = %v, %v", got, err)
	}
	if got := v.must("same", 0); got != 0 {
		t.Errorf("same(null) = %#x", got)
	}
	_, err = v.s.ExternValue(0)
	wantErr(t, "ExternValue(null)", err, "null")
}

// A Go value stays while wasm holds its externref, and is forgotten once
// wasm has collected it.
func TestExternRefHeldByWasm(t *testing.T) {
	v := newRefsEnv(t)
	x := &thing{2}
	r := v.newExtern(x)
	v.must("hold", uint64(r))
	if err := v.s.Release(r); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	v.must("churn", 100_000)
	held := Ref(v.must("held"))
	if got, err := v.s.ExternValue(held); err != nil || got != x {
		t.Fatalf("held: ExternValue = %v, %v", got, err)
	}
	v.s.Release(held)
	v.must("hold", 0)
	v.must("churn", 100_000)
	for i := range 1000 {
		r := v.newExtern(i)
		v.s.Release(r)
		if i%100 == 0 {
			v.must("churn", 10_000)
		}
	}
	t.Logf("%d Go values in the store's table, of 1001 made", len(v.s.externs))
	if _, ok := v.s.externs[1]; ok {
		t.Error("the Go value wasm dropped is still in the store's table")
	}
	if n := len(v.s.externs); n > 300 {
		t.Errorf("%d Go values in the store's table, of 1000 released", n)
	}
}

func TestRefTypes(t *testing.T) {
	v := newRefsEnv(t)
	n := uint64(v.must("make_node", 7))
	if got := v.must("val", n); got != 7 {
		t.Errorf("val = %d", got)
	}
	if got := v.must("val_nn", n); got != 7 {
		t.Errorf("val_nn = %d", got)
	}
	o := v.must("make_other")
	x := uint64(v.newExtern("x"))
	e := v.must("caught", 5)

	_, err := v.call("val", o)
	wantErr(t, "val(other struct)", err, "argument 0: an anyref that isn't")
	_, err = v.call("val", x)
	wantErr(t, "val(externref)", err, "argument 0: an externref that isn't")
	_, err = v.call("val", e)
	wantErr(t, "val(exnref)", err, "argument 0: an exnref that isn't")
	_, err = v.call("val_nn", 0)
	wantErr(t, "val_nn(null)", err, "argument 0: null")
	if _, err = v.call("val", 0); err == nil {
		t.Error("val(null) didn't trap")
	}
	_, err = v.call("is_null", x)
	wantErr(t, "is_null(externref)", err, "isn't")
	for _, c := range []struct {
		r    uint64
		want uint64
	}{{0, 1}, {n, 0}, {o, 0}} {
		if got := v.must("is_null", c.r); got != c.want {
			t.Errorf("is_null(%#x) = %d", c.r, got)
		}
	}
	_, err = v.s.ExternValue(Ref(n))
	wantErr(t, "ExternValue(struct)", err, "not an externref")
	_, err = v.call("same", 0xdead<<32|1)
	wantErr(t, "a made-up Ref", err, "released")
}

func TestExnRef(t *testing.T) {
	v := newRefsEnv(t)
	e := v.must("caught", 5)
	if got := v.must("payload", e); got != 5 {
		t.Errorf("payload = %d", got)
	}
	_, err := v.call("rethrow", e)
	wantErr(t, "rethrow", err, "thrown Wasm exception")
}

// A host function gets and returns Refs. Those made during it are released
// when it returns, unless kept.
func TestRefsInHostFunctions(t *testing.T) {
	v := newRefsEnv(t)
	v.echo = func(r Ref) (Ref, error) {
		x, err := v.s.ExternValue(r)
		if err != nil {
			return 0, err
		}
		return v.s.NewExternRef(x.(string) + "!")
	}
	y := Ref(v.must("via_echo", uint64(v.newExtern("hi"))))
	if got, err := v.s.ExternValue(y); err != nil || got != "hi!" {
		t.Fatalf("via_echo: ExternValue = %v, %v", got, err)
	}

	// node's result is a Ref returned by a call it makes.
	v.node = func(x int64) (Ref, error) {
		r, err := v.call("make_node", uint64(x))
		return Ref(r), err
	}
	if got := v.must("sum_nodes", 1000); got != 1000*1001/2 {
		t.Fatalf("sum_nodes = %d", got)
	}
	// The thousand Refs were released as each call returned: a new Ref
	// takes one of the first few slots.
	if r := v.newExtern(nil); uint32(r) > 4 {
		t.Errorf("new Ref %#x: its slot, %d, should have been reused", r, uint32(r)-1)
	}

	var kept, dropped Ref
	v.node = func(x int64) (Ref, error) {
		r, err := v.call("make_node", uint64(x))
		if x == 1 {
			kept = Ref(r)
			err = v.s.Keep(kept)
		} else {
			dropped = Ref(r)
		}
		return Ref(r), err
	}
	if got := v.must("sum_nodes", 2); got != 3 {
		t.Fatalf("sum_nodes = %d", got)
	}
	if got := v.must("val", uint64(kept)); got != 1 {
		t.Errorf("kept: val = %d", got)
	}
	_, err := v.call("val", uint64(dropped))
	wantErr(t, "a Ref from a host function, not kept", err, "released")

	// Results are type checked.
	x, o := v.newExtern("x"), Ref(v.must("make_other"))
	for _, c := range []struct {
		r    Ref
		want string
	}{{x, "result 0: an externref that isn't"}, {o, "result 0: an anyref that isn't"}, {dropped, "result 0: Ref"}} {
		v.node = func(int64) (Ref, error) { return c.r, nil }
		_, err := v.call("sum_nodes", 1)
		wantErr(t, "node returning "+c.want, err, c.want)
	}
	v.node = func(int64) (Ref, error) { return 0, nil }
	if _, err := v.call("sum_nodes", 1); err == nil {
		t.Error("sum_nodes with a null node didn't trap")
	}
}

// A call passing and returning an externref, and releasing the result.
func BenchmarkRefCall(b *testing.B) {
	v := newRefsEnv(&testing.T{})
	defer v.s.Close()
	same, _ := v.inst.Func("same")
	r, _ := v.s.NewExternRef(1)
	var res [1]uint64
	for b.Loop() {
		res[0] = uint64(r)
		if err := same.Call(context.Background(), res[:]); err != nil {
			b.Fatal(err)
		}
		v.s.Release(Ref(res[0]))
	}
}

// A host function getting and returning an externref, through wasm.
func BenchmarkRefHostCall(b *testing.B) {
	v := newRefsEnv(&testing.T{})
	defer v.s.Close()
	v.echo = func(r Ref) (Ref, error) { return r, nil }
	via, _ := v.inst.Func("via_echo")
	r, _ := v.s.NewExternRef(1)
	var res [1]uint64
	for b.Loop() {
		res[0] = uint64(r)
		if err := via.Call(context.Background(), res[:]); err != nil {
			b.Fatal(err)
		}
		v.s.Release(Ref(res[0]))
	}
}
