//go:build (arm64 || amd64) && (darwin || linux || windows) && !watigo_nocompiler

package watigo

import (
	"context"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
)

// Linking instances together, as a dynamic linker links a shared library
// against a program: internal/testdata/linkmain.wat and linklib.wat.

func compileTestdata(t *testing.T, name string) *Module {
	t.Helper()
	e, err := engine()
	if err != nil {
		t.Fatal(err)
	}
	wasm, err := os.ReadFile("internal/testdata/" + name)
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

func TestLinking(t *testing.T) {
	mainMod, libMod := compileTestdata(t, "linkmain.wasm"), compileTestdata(t, "linklib.wasm")
	e, _ := engine()
	s := NewStore(e)
	defer s.Close()
	main, err := s.Instantiate(context.Background(), mainMod, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Introspection.
	wantImports := []ImportType{
		{"main", "memory", ExternMemory}, {"main", "table", ExternTable},
		{"main", "stack_pointer", ExternGlobal}, {"main", "data_base", ExternGlobal},
		{"main", "oops", ExternTag}, {"main", "load", ExternFunc}, {"host", "seven", ExternFunc},
	}
	if got := libMod.Imports(); !slices.Equal(got, wantImports) {
		t.Errorf("lib imports:\n got %v\nwant %v", got, wantImports)
	}
	if got, want := fmt.Sprint(main.Exports()), fmt.Sprint(mainMod.Exports()); got != want || !strings.Contains(got, "{oops tag}") {
		t.Errorf("main exports %s, module exports %s", got, want)
	}
	if main.Export("nope") != nil {
		t.Error("Export of a missing name isn't nil")
	}
	if main.Export("load") != main.Export("load") {
		t.Error("Export twice gives different Externs")
	}
	if ft := main.Export("catch_thrown").(*Func).Type(); fmt.Sprint(ft) != "{[i32 i32] [i32]}" {
		t.Errorf("catch_thrown: type %v", ft)
	}
	sp := main.Export("stack_pointer").(*Global)
	if gt := sp.Type(); gt != (GlobalType{I32, true}) {
		t.Errorf("stack_pointer: type %v", gt)
	}
	pi := main.Export("pi").(*Global)
	if v, err := pi.Get(); err != nil || math.Float64frombits(v) != 3.5 {
		t.Errorf("pi = %v, %v", v, err)
	}
	if err := pi.Set(0); err == nil {
		t.Error("setting an immutable global didn't fail")
	}

	// lib imports main's exports by name, and a host function.
	l := NewLinker()
	if err := l.DefineInstance("main", main); err != nil {
		t.Fatal(err)
	}
	if err := l.DefineFunc("host", "seven", FuncType{Results: []ValType{I32}}, func() int32 { return 7 }); err != nil {
		t.Fatal(err)
	}
	// Linking fails until main's table has room for lib's elements.
	if _, err := l.Instantiate(context.Background(), s, libMod); err == nil {
		t.Fatal("lib's elements fit in a table too small for them")
	}
	table := main.Export("table").(*Table)
	if old, err := table.Grow(2); err != nil || old != 2 || table.Size() != 4 {
		t.Fatalf("Grow(2) = %d, %v; size %d", old, err, table.Size())
	}
	lib, err := l.Instantiate(context.Background(), s, libMod)
	if err != nil {
		t.Fatal(err)
	}

	// lib's data segment went to main's memory at data_base, and its
	// functions to main's table.
	if got := main.Export("memory").(*Memory).Data()[1024]; got != 42 {
		t.Errorf("memory[1024] = %d", got)
	}
	r := []uint64{2}
	if err := main.Export("call_answer").(*Func).Call(context.Background(), r); err != nil || r[0] != 49 {
		t.Errorf("call_answer(2) = %d, %v", r[0], err)
	}
	// An exception lib throws with main's tag, main catches.
	r = []uint64{3, 99}
	if err := main.Export("catch_thrown").(*Func).Call(context.Background(), r); err != nil || r[0] != 99 {
		t.Errorf("catch_thrown(3, 99) = %d, %v", r[0], err)
	}
	// lib moves main's stack pointer.
	r = []uint64{16}
	if err := lib.Export("push").(*Func).Call(context.Background(), r); err != nil || r[0] != 4080 {
		t.Errorf("push(16) = %d, %v", r[0], err)
	}
	if v, _ := sp.Get(); v != 4080 {
		t.Errorf("main's stack pointer: %d", v)
	}
	if err := sp.Set(8192); err != nil {
		t.Fatal(err)
	}
	r = []uint64{1}
	if err := lib.Export("push").(*Func).Call(context.Background(), r); err != nil || r[0] != 8191 {
		t.Errorf("push(1) after Set = %d, %v", r[0], err)
	}
	if v, _ := lib.Export("lib_data").(*Global).Get(); v != 2048 {
		t.Errorf("lib_data = %d", v)
	}
}

func TestLinkingErrors(t *testing.T) {
	mainMod, libMod := compileTestdata(t, "linkmain.wasm"), compileTestdata(t, "linklib.wasm")
	e, _ := engine()
	s, other := NewStore(e), NewStore(e)
	defer s.Close()
	defer other.Close()
	main, err := s.Instantiate(context.Background(), mainMod, nil)
	if err != nil {
		t.Fatal(err)
	}
	main.Export("table").(*Table).Grow(2)
	otherMain, err := other.Instantiate(context.Background(), mainMod, nil)
	if err != nil {
		t.Fatal(err)
	}
	seven := mustHostFunc(FuncType{Results: []ValType{I32}}, func() int32 { return 7 })
	good := []Extern{ // in libMod's import order
		main.Export("memory"), main.Export("table"), main.Export("stack_pointer"), main.Export("data_base"),
		main.Export("oops"), main.Export("load"), seven,
	}

	for _, c := range []struct {
		name    string
		imports []Extern
		want    string
	}{
		{"too few", good[:3], "module has 7 imports, given 3"},
		{"wrong kind", slices.Replace(slices.Clone(good), 0, 1, Extern(main.Export("table"))), "import main::memory: a memory is needed"},
		{"wrong type", slices.Replace(slices.Clone(good), 3, 4, Extern(main.Export("pi"))), "global"},
		{"another store", slices.Replace(slices.Clone(good), 0, 1, otherMain.Export("memory")), "another store"},
		{"nil", slices.Replace(slices.Clone(good), 6, 7, Extern(nil)), "import 6 is nil"},
	} {
		if _, err := s.Instantiate(context.Background(), libMod, c.imports); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %v, want %q", c.name, err, c.want)
		}
	}

	// The same through a Linker, which names the import.
	link := func(f func(l *Linker)) *Linker {
		l := NewLinker()
		f(l)
		return l
	}
	// full defines lib's imports, except those already defined.
	full := func(l *Linker) {
		for _, x := range main.Exports() {
			l.Define("main", x.Name, main.Export(x.Name))
		}
		l.Define("host", "seven", seven)
	}
	for _, c := range []struct {
		name string
		l    *Linker
		want string
	}{
		{"undefined", link(func(l *Linker) { l.DefineInstance("main", main) }), "import host.seven (function) is not defined"},
		{"wrong kind", link(func(l *Linker) { l.Define("main", "memory", main.Export("table")); full(l) }), "import main.memory is a memory, and is defined as a table"},
		{"wrong type", link(func(l *Linker) { l.Define("main", "data_base", main.Export("pi")); full(l) }), "data_base"},
		{"another store", link(func(l *Linker) { l.Define("main", "memory", otherMain.Export("memory")); full(l) }), "import main.memory: " + errOtherStore.Error()},
		{"host function's type", link(func(l *Linker) {
			l.DefineFunc("host", "seven", FuncType{Params: []ValType{I32}, Results: []ValType{I32}}, func(x int32) int32 { return x })
			full(l)
		}), "incompatible import type for `host::seven`"},
	} {
		if _, err := c.l.Instantiate(context.Background(), s, libMod); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Linker, %s: error %v, want %q", c.name, err, c.want)
		}
	}
	l := NewLinker()
	if err := l.Define("host", "seven", seven); err != nil {
		t.Fatal(err)
	}
	if err := l.Define("host", "seven", seven); err == nil || !strings.Contains(err.Error(), "host.seven is already defined") {
		t.Errorf("defining a name twice: %v", err)
	}
}
