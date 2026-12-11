//go:build (arm64 || amd64) && (darwin || linux || windows) && !watigo_nocompiler

package watigo

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/partite-ai/watigo/internal/rt"
)

// The artifact compiled by Cranelift inside the blob must be byte-identical
// to native wasmtime's (tools/refcompile, same configuration: the baseline
// CPU).
func TestPrecompileMatchesNative(t *testing.T) {
	e, err := NewEngine(WithBaselineCPU())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	wasm, err := os.ReadFile("internal/testdata/basic.wasm")
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Precompile(wasm)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(cwasm("basic"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("artifact differs from native: %d vs %d bytes", len(got), len(want))
	}
}

// An engine compiles for the host's CPU features unless it's for the
// baseline CPU, and its artifacts have their own version. A host engine
// loads baseline artifacts.
func TestHostCPUFeatures(t *testing.T) {
	host, err := engine()
	if err != nil {
		t.Fatal(err)
	}
	base, err := NewEngine(WithBaselineCPU())
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	wasm := readFile(t, "internal/testdata/basic.wasm")
	hostArt, err := host.Precompile(wasm)
	if err != nil {
		t.Fatal(err)
	}
	baseArt, err := base.Precompile(wasm)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := host.DeserializeModule(baseArt); err != nil {
		t.Errorf("host engine, baseline artifact: %v", err)
	}
	if rt.HostCPUFeatures() == 0 {
		t.Skip("this host has none of the optional CPU features")
	}
	if bytes.Equal(hostArt, baseArt) || host.ArtifactVersion() == base.ArtifactVersion() {
		t.Fatal("the host engine compiled for the baseline CPU")
	}
}

// Compile in-process, then instantiate and call through a host function.
func TestCompileAndRun(t *testing.T) {
	e, _ := engine()
	wasm, err := os.ReadFile("internal/testdata/basic.wasm")
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.CompileModule(wasm)
	if err != nil {
		t.Fatal(err)
	}
	s := NewStore(e)
	addOne := i32Func(func(ctx context.Context, c *Caller, stack []uint64) error { stack[0]++; return nil })
	inst, err := s.Instantiate(context.Background(), m, []Extern{addOne, addOne})
	if err != nil {
		t.Fatal(err)
	}
	f, _ := inst.Func("call_host_n")
	r := []uint64{100}
	if err := f.Call(context.Background(), r); err != nil || r[0] != 100 {
		t.Fatalf("call_host_n = %d, %v", r[0], err)
	}
}

// growWasm is a module with a memory of one page and no maximum, exporting
// it and grow(pages) = memory.grow.
var growWasm = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
	0x01, 0x06, 0x01, 0x60, 0x01, 0x7f, 0x01, 0x7f, // type: (i32) -> i32
	0x03, 0x02, 0x01, 0x00, // func 0
	0x05, 0x03, 0x01, 0x00, 0x01, // memory: min 1, no max
	0x07, 0x11, 0x02, // exports
	0x04, 'g', 'r', 'o', 'w', 0x00, 0x00,
	0x06, 'm', 'e', 'm', 'o', 'r', 'y', 0x02, 0x00,
	0x0a, 0x08, 0x01, 0x06, 0x00, 0x20, 0x00, 0x40, 0x00, 0x0b, // local.get 0; memory.grow
}

// Compiling on several threads makes the same artifact as compiling on one
// (refcompile's, for the baseline CPU), and code that runs, with Cranelift
// and with Winch.
func TestParallelCompilation(t *testing.T) {
	wasm := readFile(t, "internal/testdata/basic.wasm")
	e, err := NewEngine(WithBaselineCPU(), WithParallelCompilation(4))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	got, err := e.Precompile(wasm)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, readFile(t, cwasm("basic"))) {
		t.Fatal("artifact differs from one compiled on one thread")
	}
	m, err := e.CompileModule(wasm)
	if err != nil {
		t.Fatal(err)
	}
	v := newEnvOf(t, e, m, gcAndGrow)
	if r, err := v.call(t, "add", 40, 2); err != nil || uint32(r) != 42 {
		t.Fatalf("add = %d, %v", r, err)
	}

	t.Run("Winch", func(t *testing.T) {
		want, err := winch(t).Precompile(wasm)
		if err != nil {
			t.Fatal(err)
		}
		e, err := NewEngine(WithCompiler(Winch), WithParallelCompilation(4))
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close()
		got, err := e.Precompile(wasm)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatal("artifact differs from one compiled on one thread")
		}
		m, err := e.CompileModule(wasm)
		if err != nil {
			t.Fatal(err)
		}
		v := newEnvOf(t, e, m, gcAndGrow)
		if r, err := v.call(t, "add", 40, 2); err != nil || uint32(r) != 42 {
			t.Fatalf("add = %d, %v", r, err)
		}
	})
}

// atomicWasm uses an atomic read-modify-write (the threads proposal):
// (func (param i32 i32) (result i32) local.get 0 local.get 1
// i32.atomic.rmw.add) with a memory of one page.
var atomicWasm = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
	0x01, 0x07, 0x01, 0x60, 0x02, 0x7f, 0x7f, 0x01, 0x7f, // type: (i32, i32) -> i32
	0x03, 0x02, 0x01, 0x00, // func 0
	0x05, 0x03, 0x01, 0x00, 0x01, // memory: min 1, no max
	0x0a, 0x0c, 0x01, 0x0a, 0x00, 0x20, 0x00, 0x20, 0x01, 0xfe, 0x1e, 0x02, 0x00, 0x0b,
}

// Wasm atomics must stay unsupported: without LSE, Cranelift compiles them
// to loops that use x28, which Go's linux/arm64 signal handler reads as the
// current goroutine (see blob/patches/cranelift-reserve-x28.patch).
func TestRejectsAtomics(t *testing.T) {
	e, _ := engine()
	if _, err := e.CompileModule(atomicWasm); err == nil || !strings.Contains(err.Error(), "threads") {
		t.Fatalf("CompileModule = %v, want a threads error", err)
	}
}

// A memory grows within its reservation: it never moves, so growing
// never copies, up to the 4GiB a 32-bit memory can address.
func TestMemoryGrowsInPlace(t *testing.T) {
	e, _ := engine()
	m, err := e.CompileModule(growWasm)
	if err != nil {
		t.Fatal(err)
	}
	s := NewStore(e)
	defer s.Close()
	inst, err := s.Instantiate(context.Background(), m, nil)
	if err != nil {
		t.Fatal(err)
	}
	mem, err := inst.Memory("memory")
	if err != nil {
		t.Fatal(err)
	}
	grow, _ := inst.Func("grow")
	base := &mem.Data()[0]
	r := make([]uint64, 1)
	const step = 1024 // pages: 64MiB
	for pages := 1; pages < 16384; pages += step {
		r[0] = step
		if err := grow.Call(context.Background(), r); err != nil || int32(r[0]) != int32(pages) {
			t.Fatalf("grow from %d pages = %d, %v", pages, int32(r[0]), err)
		}
		if &mem.Data()[0] != base {
			t.Fatalf("memory moved growing to %d pages", pages+step)
		}
	}
	d := mem.Data()
	d[len(d)-1] = 7 // the last page is usable
	r[0] = 65536
	if err := grow.Call(context.Background(), r); err != nil || int32(r[0]) != -1 {
		t.Fatalf("grow past 4GiB = %d, %v", int32(r[0]), err)
	}
}
