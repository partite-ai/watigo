//go:build (arm64 || amd64) && (darwin || linux || windows) && !watigo_nocompiler

package component_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/component/types"
	"github.com/partite-ai/watigo/internal/testenv"
)

// compileTest compiles test component name (internal/testdata/name.wasm).
func compileTest(t *testing.T, e *watigo.Engine, name string) *component.Component {
	t.Helper()
	wasm, err := os.ReadFile(testenv.Path(name + ".wasm"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := component.Compile(e, wasm)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// callU32 instantiates c with l and calls its export name, which returns a
// u32.
func callU32(t *testing.T, e *watigo.Engine, l *component.Linker, c *component.Component, name string) uint32 {
	t.Helper()
	s := watigo.NewStore(e)
	t.Cleanup(func() { s.Close() })
	inst, err := l.Instantiate(context.Background(), s, c)
	if err != nil {
		t.Fatal(err)
	}
	f, err := inst.Func("", name)
	if err != nil {
		t.Fatal(err)
	}
	fr, err := f.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := fr.Call(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := fr.Results()
	return r.U32()
}

var (
	resR = &types.Resource{Name: "r"}
	resQ = &types.Resource{Name: "q"}
)

// resourceLinker defines test:x/i: resources r and q, mk and mq making one
// of each, and f, which takes a borrow of an r.
func resourceLinker(t *testing.T, e *watigo.Engine) *component.Linker {
	t.Helper()
	l := component.NewLinker(e)
	t.Cleanup(func() { l.Close() })
	const iface = "test:x/i"
	mk := func(r *types.Resource) component.HostFunc {
		return func(ctx context.Context, h *component.HostCall) error {
			w := h.Results()
			w.Own(component.NewResource(r, r.Name))
			return w.Err()
		}
	}
	for _, err := range []error{
		l.DefineResource(iface, resR),
		l.DefineResource(iface, resQ),
		l.DefineFunc(iface, "mk", &types.Func{Result: types.Own{Resource: resR}}, mk(resR)),
		l.DefineFunc(iface, "mq", &types.Func{Result: types.Own{Resource: resQ}}, mk(resQ)),
		l.DefineFunc(iface, "f", &types.Func{Params: []types.Param{{Name: "x", Type: types.Borrow{Resource: resR}}}, Result: types.U32}, func(ctx context.Context, h *component.HostCall) error {
			a := h.Args()
			b := a.Borrow()
			if err := a.Err(); err != nil {
				return err
			}
			if b.Type() != resR {
				t.Errorf("f got a handle of %s", b.Type().Name)
			}
			w := h.Results()
			w.U32(7)
			return nil
		}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	return l
}

// A host function linked into components whose handle tables differ uses
// each one's: the second used to get the first's, and the handle was
// looked up in the wrong table (or past the end of the tables).
func TestHostFuncInComponentsWithDifferentTables(t *testing.T) {
	e := testenv.MustEngine(t)
	l := resourceLinker(t, e)
	for _, name := range []string{"restables_b", "restables_a", "restables_b"} {
		if got := callU32(t, e, l, compileTest(t, e, name), "run"); got != 7 {
			t.Errorf("%s: run = %d, want 7", name, got)
		}
	}
}

// A host function declared with a borrow of one resource type doesn't link
// to an import of it with a borrow of another.
func TestImportResourceTypesChecked(t *testing.T) {
	e := testenv.MustEngine(t)
	l := resourceLinker(t, e)
	_, err := l.InstantiatePre(compileTest(t, e, "restables_q"))
	if err == nil || !strings.Contains(err.Error(), "declared type does not match") {
		t.Fatalf("InstantiatePre = %v, want a type mismatch", err)
	}
}

// A host function found through a semver-compatible name is type-checked
// like one found by its exact name.
func TestSemverImportTypeChecked(t *testing.T) {
	e := testenv.MustEngine(t)
	l := component.NewLinker(e)
	defer l.Close()
	f := &types.Func{Params: []types.Param{{Name: "x", Type: types.U32}}, Result: types.U32}
	if err := l.DefineFunc("test:x/i@0.1.0", "f", f, func(ctx context.Context, h *component.HostCall) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := l.InstantiatePre(compileTest(t, e, "semver_u32")); err != nil {
		t.Errorf("same type, @0.1.1: %v", err)
	}
	if _, err := l.InstantiatePre(compileTest(t, e, "semver_string")); err == nil {
		t.Error("different type, @0.1.1: instantiated")
	}
}

// A function defined with Define has the type it was given, whatever the
// components linked before imported it as. Its type used to come from the
// first component pre-instantiated, so one importing it as another type
// that the Go function also fits (as ...any fits any) shut out the rest.
func TestDefineTypeIsGiven(t *testing.T) {
	e := testenv.MustEngine(t)
	l := component.NewLinker(e)
	defer l.Close()
	f := &types.Func{Params: []types.Param{{Name: "x", Type: types.U32}}, Result: types.U32}
	if err := component.Define(l, "test:x/i@0.1.0", "f", f, func(args ...any) (any, error) { return args[0], nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := l.InstantiatePre(compileTest(t, e, "semver_string")); err == nil {
		t.Error("an import of another type instantiated")
	}
	if _, err := l.InstantiatePre(compileTest(t, e, "semver_u32")); err != nil {
		t.Errorf("an import of the type, after one of another: %v", err)
	}
}

// Lifting follows the canonical ABI: flags' unused bits are ignored, and a
// latin1+utf16 string is 2-byte aligned whichever encoding it is in.
func TestLifting(t *testing.T) {
	e := testenv.MustEngine(t)
	l := component.NewLinker(e)
	defer l.Close()
	c := compileTest(t, e, "lifting")
	s := watigo.NewStore(e)
	defer s.Close()
	inst, err := l.Instantiate(context.Background(), s, c)
	if err != nil {
		t.Fatal(err)
	}
	call := func(name string) (*component.Frame, error) {
		f, err := inst.Func("", name)
		if err != nil {
			t.Fatal(err)
		}
		fr, err := f.Begin()
		if err != nil {
			t.Fatal(err)
		}
		return fr, fr.Call(context.Background())
	}
	fr, err := call("flags")
	if err != nil {
		t.Fatal(err)
	}
	r := fr.Results()
	if got := r.U64(); got != 0b11 {
		t.Errorf("flags = %#b, want 0b11", got)
	}
	if _, err := call("latin1-utf16"); err == nil || !strings.Contains(err.Error(), "aligned") {
		t.Errorf("a latin1 string at an odd address: %v, want an alignment error", err)
	}
}

// Own handles a host function is passed and doesn't read are dropped when it
// returns.
func TestResourceUnreadArgsDropped(t *testing.T) {
	e := testenv.MustEngine(t)
	c := compileTest(t, e, "ownargs")
	l := component.NewLinker(e)
	t.Cleanup(func() { l.Close() })
	const iface = "test:x/own"
	drops, read := 0, false
	var kept component.Handle
	for _, err := range []error{
		l.DefineResource(iface, resR),
		l.DefineFunc(iface, "mk", &types.Func{Result: types.Own{Resource: resR}}, func(ctx context.Context, h *component.HostCall) error {
			w := h.Results()
			w.Own(component.NewResource(resR, &resCounter{drops: &drops}))
			return w.Err()
		}),
		l.DefineFunc(iface, "take", &types.Func{Params: []types.Param{{Name: "x", Type: types.Own{Resource: resR}}}}, func(ctx context.Context, h *component.HostCall) error {
			if read {
				a := h.Args()
				kept = a.Own()
				return a.Err()
			}
			return nil
		}),
		l.DefineFunc(iface, "take-list", &types.Func{Params: []types.Param{{Name: "xs", Type: types.List{Elem: types.Own{Resource: resR}}}}}, func(ctx context.Context, h *component.HostCall) error {
			return nil
		}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	s := watigo.NewStore(e)
	t.Cleanup(func() { s.Close() })
	inst, err := l.Instantiate(context.Background(), s, c)
	if err != nil {
		t.Fatal(err)
	}
	call := func(name string, set func(w *component.Writer)) {
		t.Helper()
		f, err := inst.Func("", name)
		if err != nil {
			t.Fatal(err)
		}
		fr, err := f.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if set != nil {
			w := fr.Args()
			set(&w)
		}
		if err := fr.Call(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	call("one", nil)
	if drops != 1 {
		t.Fatalf("drops = %d after an unread argument", drops)
	}
	call("list", func(w *component.Writer) { w.U32(5) })
	if drops != 6 {
		t.Fatalf("drops = %d after an unread list of 5", drops)
	}
	read = true
	call("one", nil)
	if drops != 6 || kept.IsZero() {
		t.Fatalf("drops = %d after a read argument", drops)
	}
	if err := kept.Close(context.Background()); err != nil || drops != 7 {
		t.Fatal(err, drops)
	}
}
