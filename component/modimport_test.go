//go:build (arm64 || amd64) && (darwin || linux || windows) && !watigo_nocompiler

package component_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/internal/testenv"
)

func compileCore(t *testing.T, e *watigo.Engine, name string) *watigo.Module {
	t.Helper()
	wasm, err := os.ReadFile(testenv.Path(name + ".wasm"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.CompileModule(wasm)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return m
}

// A component that imports its core modules (internal/testdata/modimport.wat),
// one linked against the other's memory.
func TestDefineModule(t *testing.T) {
	e := testenv.MustEngine(t)
	c := testenv.Component(t, e, "modimport")
	defer c.Close()
	a, b := compileCore(t, e, "modimport_a"), compileCore(t, e, "modimport_b")

	l := component.NewLinker(e)
	defer l.Close()
	if err := l.DefineModule("", "a", a); err != nil {
		t.Fatal(err)
	}
	if err := l.DefineModule("", "b", b); err != nil {
		t.Fatal(err)
	}
	pre, err := l.InstantiatePre(c)
	if err != nil {
		t.Fatal(err)
	}
	defer pre.Close()
	poke, err := component.Bind[func(context.Context, *component.Instance, uint32, uint32) error](pre, "", "poke")
	if err != nil {
		t.Fatal(err)
	}
	load, err := component.Bind[func(context.Context, *component.Instance, uint32) (uint32, error)](pre, "", "load")
	if err != nil {
		t.Fatal(err)
	}
	// Two stores share the compiled modules, and each gets its own memory.
	for k := range uint32(2) {
		s := watigo.NewStore(e)
		defer s.Close()
		inst, err := pre.Instantiate(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		if err := poke(context.Background(), inst, 64, 0x5eed+k); err != nil {
			t.Fatal(err)
		}
		if v, err := load(context.Background(), inst, 64); err != nil || v != 0x5eed+k {
			t.Errorf("store %d: load = %#x, %v", k, v, err)
		}
	}

	// Closing a module after defining it is fine: the linker keeps it.
	a.Close()
	if _, err := l.InstantiatePre(c); err != nil {
		t.Errorf("after closing a defined module: %v", err)
	}
	if err := l.DefineModule("", "c", a); err == nil {
		t.Error("defining a closed module succeeded")
	}

	// The wrong module for an import fails pre-instantiation.
	l2 := component.NewLinker(e)
	defer l2.Close()
	l2.DefineModule("", "a", b)
	l2.DefineModule("", "b", b)
	if _, err := l2.InstantiatePre(c); err == nil || !strings.Contains(err.Error(), "module") {
		t.Errorf("mismatched module: %v", err)
	}
}
