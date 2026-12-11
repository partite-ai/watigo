//go:build (arm64 || amd64) && (darwin || linux || windows) && !watigo_nocompiler

package watigo

import (
	"bytes"
	"context"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/partite-ai/watigo/internal/rt"
)

// typedEnv is internal/testdata/typed.wat, instantiated with host functions
// that pick from refs and apply a funcref by calling back into wasm.
type typedEnv struct {
	s    *Store
	inst *Instance
	refs [2]Ref // the host's functions, for pick
}

func newTypedEnv(t *testing.T, opts ...StoreOption) *typedEnv {
	t.Helper()
	m := compileTestdata(t, "typed.wasm")
	e, _ := engine()
	v := &typedEnv{s: NewStore(e, opts...)}
	t.Cleanup(func() { v.s.Close() })
	pick := mustHostFunc(FuncType{[]ValType{I32}, []ValType{FuncRef}}, func(ctx context.Context, _ *Caller, stack []uint64) error {
		stack[0] = uint64(v.refs[stack[0]])
		return nil
	})
	apply := mustHostFunc(FuncType{[]ValType{FuncRef, I32}, []ValType{I32}}, func(ctx context.Context, c *Caller, stack []uint64) error {
		return v.fn(t, "call").Call(ctx, stack)
	})
	var err error
	if v.inst, err = v.s.Instantiate(context.Background(), m, []Extern{pick, apply}); err != nil {
		t.Fatal(err)
	}
	return v
}

func (v *typedEnv) fn(t *testing.T, name string) *Func {
	t.Helper()
	f, err := v.inst.Func(name)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// Funcrefs pass to and from Go as Refs: from exports, globals and host
// functions' arguments, and back to wasm, which calls them.
func TestFuncRefs(t *testing.T) {
	v := newTypedEnv(t)
	ctx := context.Background()
	get, call := v.fn(t, "get"), v.fn(t, "call")
	r := make([]uint64, 2)
	for i := range v.refs {
		r[0] = uint64(i)
		if err := get.Call(ctx, r); err != nil || r[0] == 0 {
			t.Fatalf("get(%d) = %#x, %v", i, r[0], err)
		}
		v.refs[i] = Ref(r[0])
	}
	r[0], r[1] = uint64(v.refs[1]), 5
	if err := call.Call(ctx, r); err != nil || r[0] != 15 {
		t.Fatalf("call(triple, 5) = %d, %v", r[0], err)
	}
	// Through the host: pick returns a Ref, apply gets one.
	via := v.fn(t, "via_host")
	r[0], r[1] = 0, 21
	if err := via.Call(ctx, r); err != nil || r[0] != 42 {
		t.Fatalf("via_host(double, 21) = %d, %v", r[0], err)
	}

	// A global's funcref.
	g := v.inst.Export("fn").(*Global)
	fn, err := g.Get()
	if err != nil || fn == 0 {
		t.Fatalf("fn = %#x, %v", fn, err)
	}
	r[0], r[1] = fn, 4
	if err := call.Call(ctx, r); err != nil || r[0] != 8 {
		t.Fatalf("call(fn, 4) = %d, %v", r[0], err)
	}
	if err := g.Set(uint64(v.refs[1])); err != nil {
		t.Fatal(err)
	}
	fn, _ = g.Get()
	r[0], r[1] = fn, 4
	if err := call.Call(ctx, r); err != nil || r[0] != 12 {
		t.Fatalf("call(fn, 4) after setting it = %d", r[0])
	}

	// A value that isn't a Ref is an error, not a pointer to call.
	if err := call.Call(ctx, []uint64{0xdead_beef, 1}); err == nil || !strings.Contains(err.Error(), "released") {
		t.Fatalf("calling a made-up funcref: %v", err)
	}
	// So is a Ref of another kind.
	ext, err := v.s.NewExternRef("x")
	if err != nil {
		t.Fatal(err)
	}
	if err := call.Call(ctx, []uint64{uint64(ext), 1}); err == nil || !strings.Contains(err.Error(), "externref") {
		t.Fatalf("calling an externref: %v", err)
	}
}

// 32-bit results reach Go zero-extended, though wasm writes only 4 bytes
// over the 8 of the first argument's slot.
func TestNarrowResults(t *testing.T) {
	v := newTypedEnv(t)
	r := []uint64{math.MaxUint64, 5}
	if err := v.fn(t, "narrow").Call(context.Background(), r); err != nil || r[0] != 5 {
		t.Fatalf("narrow = %#x, %v; want 5", r[0], err)
	}
	bits := uint64(math.Float32bits(1.5))
	r = []uint64{math.MaxUint64, bits}
	if err := v.fn(t, "narrow_f32").Call(context.Background(), r); err != nil || r[0] != bits {
		t.Fatalf("narrow_f32 = %#x, %v; want %#x", r[0], err, bits)
	}
}

// A host function's declared type is checked against its import's.
func TestHostFuncTypeChecked(t *testing.T) {
	m := compileTestdata(t, "typed.wasm")
	e, _ := engine()
	none := func(context.Context, *Caller, []uint64) error { return nil }
	pick := mustHostFunc(FuncType{[]ValType{I32}, []ValType{FuncRef}}, none)
	for _, c := range []struct {
		name  string
		apply *HostFunc
		want  string
	}{
		{"wrong type", mustHostFunc(FuncType{[]ValType{I32}, []ValType{I32}}, none), "incompatible import type"},
		{"no concrete type there", mustHostFunc(FuncType{[]ValType{NullableConcreteRef, I32}, []ValType{I32}}, none), "(ref null $t)"},
		{"v128", mustHostFunc(FuncType{[]ValType{V128, I32}, []ValType{I32}}, none), "v128"},
	} {
		s := NewStore(e)
		_, err := s.Instantiate(context.Background(), m, []Extern{pick, c.apply})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v; want an error with %q", c.name, err, c.want)
		}
		s.Close()
	}
}

// Tables count toward Limits.MemoryBytes, 8 bytes an element.
func TestTableGrowthCounted(t *testing.T) {
	const used = 3 * 8 // $fns and $scratch
	v := newTypedEnv(t, WithLimits(Limits{MemoryBytes: used + 100*8}))
	if n, _ := v.s.MemoryUsed(); n != used {
		t.Fatalf("MemoryUsed = %d with 3 table elements; want %d", n, used)
	}
	grow := v.fn(t, "grow")
	r := []uint64{100}
	if err := grow.Call(context.Background(), r); err != nil || r[0] != 0 {
		t.Fatalf("grow(100) = %d, %v", int32(r[0]), err)
	}
	r[0] = 1
	if err := grow.Call(context.Background(), r); err != nil || int32(r[0]) != -1 {
		t.Fatalf("grow(1) past the limit = %d, %v; want -1", int32(r[0]), err)
	}
	if _, err := v.inst.Export("growable").(*Table).Grow(1); err == nil {
		t.Fatal("Table.Grow past the limit succeeded")
	}
	if now, _ := v.s.MemoryUsed(); now != used+100*8 {
		t.Fatalf("MemoryUsed = %d; want %d", now, used+100*8)
	}
}

// junkCache returns junk for every artifact.
type junkCache struct{ puts int }

func (c *junkCache) Get(dst []byte, version, key string) ([]byte, bool) {
	return append(dst, "\x7fELF not really"...), true
}
func (c *junkCache) Put(version, key string, artifact []byte) { c.puts++ }

// Precompile doesn't return a cached artifact that isn't one: it compiles
// again.
func TestPrecompileChecksCachedArtifact(t *testing.T) {
	c := &junkCache{}
	e, err := NewEngine(WithCache(c))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	wasm, err := os.ReadFile("internal/testdata/basic.wasm")
	if err != nil {
		t.Fatal(err)
	}
	art, err := e.Precompile(wasm)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.HasPrefix(art, []byte("\x7fELF not")) || c.puts != 1 {
		t.Fatalf("got the cached junk (puts %d)", c.puts)
	}
	if err := rt.CheckArtifact(art, rt.ArtifactModule); err != nil {
		t.Fatal(err)
	}
	if err := rt.CheckArtifact(art, rt.ArtifactComponent); err == nil {
		t.Fatal("a module's artifact passes as a component's")
	}
	m, err := e.DeserializeModule(art)
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
}
