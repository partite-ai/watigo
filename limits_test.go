//go:build (arm64 || amd64) && (darwin || linux || windows) && !watigo_nocompiler

package watigo

import (
	"context"
	"strings"
	"testing"
)

// limitWasm grows its memories and tables:
//
//	(module
//	  (memory 1)
//	  (memory $m64 i64 1)
//	  (table $t 0 funcref)
//	  (table $t64 i64 1 funcref)
//	  (func (export "grow_memory") (param i32) (result i32) (memory.grow (local.get 0)))
//	  (func (export "grow_table") (param i32) (result i32) (table.grow $t (ref.null func) (local.get 0)))
//	  (func (export "overflow_table") (result i64) (table.grow $t64 (ref.null func) (i64.const -1)))
//	  (func (export "grow_memory64") (param i64) (result i64) (memory.grow $m64 (local.get 0))))
var limitWasm = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x0f, 0x03, 0x60, 0x01, 0x7f, 0x01, 0x7f,
	0x60, 0x00, 0x01, 0x7e, 0x60, 0x01, 0x7e, 0x01, 0x7e, 0x03, 0x05, 0x04, 0x00, 0x00, 0x01, 0x02,
	0x04, 0x07, 0x02, 0x70, 0x00, 0x00, 0x70, 0x04, 0x01, 0x05, 0x05, 0x02, 0x00, 0x01, 0x04, 0x01,
	0x07, 0x3d, 0x04, 0x0b, 0x67, 0x72, 0x6f, 0x77, 0x5f, 0x6d, 0x65, 0x6d, 0x6f, 0x72, 0x79, 0x00,
	0x00, 0x0a, 0x67, 0x72, 0x6f, 0x77, 0x5f, 0x74, 0x61, 0x62, 0x6c, 0x65, 0x00, 0x01, 0x0e, 0x6f,
	0x76, 0x65, 0x72, 0x66, 0x6c, 0x6f, 0x77, 0x5f, 0x74, 0x61, 0x62, 0x6c, 0x65, 0x00, 0x02, 0x0d,
	0x67, 0x72, 0x6f, 0x77, 0x5f, 0x6d, 0x65, 0x6d, 0x6f, 0x72, 0x79, 0x36, 0x34, 0x00, 0x03, 0x0a,
	0x23, 0x04, 0x06, 0x00, 0x20, 0x00, 0x40, 0x00, 0x0b, 0x09, 0x00, 0xd0, 0x70, 0x20, 0x00, 0xfc,
	0x0f, 0x00, 0x0b, 0x09, 0x00, 0xd0, 0x70, 0x42, 0x7f, 0xfc, 0x0f, 0x01, 0x0b, 0x06, 0x00, 0x20,
	0x00, 0x40, 0x01, 0x0b,
}

// A growth wasmtime fails without asking the limiter first, a table.grow
// whose size overflows, doesn't give back the growth before it: memories
// and tables stay within Limits.MemoryBytes however the two alternate.
func TestMemoryLimitAfterUnaskedFailure(t *testing.T) {
	e, _ := engine()
	m, err := e.CompileModule(limitWasm)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	// instantiate makes an instance of m in a new store with limits l, and
	// returns a function that calls its exports.
	instantiate := func(t *testing.T, l Limits) (*Store, func(name string, arg ...uint64) uint64) {
		s := NewStore(e, WithLimits(l))
		t.Cleanup(func() { s.Close() })
		inst, err := s.Instantiate(context.Background(), m, nil)
		if err != nil {
			t.Fatal(err)
		}
		return s, func(name string, arg ...uint64) uint64 {
			f, err := inst.Func(name)
			if err != nil {
				t.Fatal(err)
			}
			stack := make([]uint64, 1)
			copy(stack, arg)
			if err := f.Call(context.Background(), stack); err != nil {
				t.Fatal(err)
			}
			return stack[0]
		}
	}
	for _, c := range []struct {
		grow  string
		delta uint64 // pages, or elements
		bytes int
	}{
		{"grow_memory", 1, 65536},
		{"grow_table", 1024, 1024 * 8},
	} {
		t.Run(c.grow, func(t *testing.T) {
			const limit = 1 << 20
			s, call := instantiate(t, Limits{MemoryBytes: limit})
			start, _ := s.MemoryUsed()
			grown := 0
			for range 200 {
				if int32(call(c.grow, c.delta)) != -1 {
					grown += c.bytes
				}
				if r := call("overflow_table"); int64(r) != -1 {
					t.Fatalf("overflowing table.grow = %d", int64(r))
				}
			}
			if start+grown > limit {
				t.Errorf("grew %d bytes from %d: past the limit of %d", grown, start, limit)
			}
			if used, _ := s.MemoryUsed(); used > limit || used < start+grown {
				t.Errorf("MemoryUsed = %d; grown to %d", used, start+grown)
			}
		})
	}

	// A 64-bit memory can't grow past its reservation: that's refused, not
	// counted.
	t.Run("grow_memory64", func(t *testing.T) {
		s, call := instantiate(t, Limits{MemoryBytes: -1})
		before, _ := s.MemoryUsed()
		if r := call("grow_memory64", 1<<16); int64(r) != -1 {
			t.Fatalf("grow_memory64 past 4GiB = %d", int64(r))
		}
		if used, _ := s.MemoryUsed(); used != before {
			t.Errorf("a refused growth past the reservation counted %d bytes", used-before)
		}
	})
}

// A table can't grow past DefaultTableElements unless the store's limits
// say otherwise.
func TestTableElementsLimit(t *testing.T) {
	e, _ := engine()
	m, err := e.CompileModule(limitWasm)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	grow := func(t *testing.T, l Limits, n uint64) int32 {
		s := NewStore(e, WithLimits(l))
		defer s.Close()
		inst, err := s.Instantiate(context.Background(), m, nil)
		if err != nil {
			t.Fatal(err)
		}
		f, err := inst.Func("grow_table")
		if err != nil {
			t.Fatal(err)
		}
		stack := []uint64{n}
		if err := f.Call(context.Background(), stack); err != nil {
			t.Fatal(err)
		}
		return int32(stack[0])
	}
	for _, c := range []struct {
		name string
		l    Limits
		max  int
	}{
		{"default", Limits{}, DefaultTableElements},
		{"set", Limits{TableElements: 10}, 10},
	} {
		if r := grow(t, c.l, uint64(c.max)); r != 0 {
			t.Errorf("%s: growing a table to %d = %d", c.name, c.max, r)
		}
		if r := grow(t, c.l, uint64(c.max)+1); r != -1 {
			t.Errorf("%s: growing a table to %d = %d; want -1", c.name, c.max+1, r)
		}
	}
	if r := grow(t, Limits{TableElements: -1}, DefaultTableElements+1); r != 0 {
		t.Errorf("no limit: growing a table to %d = %d", DefaultTableElements+1, r)
	}
}

// wasmModule assembles a module from its sections, each an id and its
// contents.
func wasmModule(sections ...[]byte) []byte {
	b := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	for _, sec := range sections {
		b = append(b, sec[0])
		b = appendLEB(b, len(sec)-1)
		b = append(b, sec[1:]...)
	}
	return b
}

func appendLEB(b []byte, n int) []byte {
	for n >= 0x80 {
		b = append(b, byte(n)|0x80)
		n >>= 7
	}
	return append(b, byte(n))
}

// countsWasm defines memories empty memories and tables empty tables.
func countsWasm(memories, tables int) []byte {
	var secs [][]byte
	if tables > 0 {
		sec := appendLEB([]byte{4}, tables)
		for range tables {
			sec = append(sec, 0x70, 0x00, 0x00) // funcref, min 0
		}
		secs = append(secs, sec)
	}
	if memories > 0 {
		sec := appendLEB([]byte{5}, memories)
		for range memories {
			sec = append(sec, 0x00, 0x00) // min 0
		}
		secs = append(secs, sec)
	}
	return wasmModule(secs...)
}

// A store can make only so many instances, memories and tables, however
// small: each memory reserves 4 GiB of address space. A store has the
// defaults unless WithLimits sets them.
func TestCountLimits(t *testing.T) {
	e, _ := engine()
	ctx := context.Background()
	compile := func(t *testing.T, wasm []byte) *Module {
		m, err := e.CompileModule(wasm)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { m.Close() })
		return m
	}
	// instantiate makes n instances of m in s, and says whether one more
	// fails with an error about count.
	instantiate := func(t *testing.T, s *Store, m *Module, n int, count string) {
		t.Helper()
		for i := range n {
			if _, err := s.Instantiate(ctx, m, nil); err != nil {
				t.Fatalf("instance %d: %v", i+1, err)
			}
		}
		_, err := s.Instantiate(ctx, m, nil)
		if err == nil || !strings.Contains(err.Error(), count+" count too high") {
			t.Fatalf("instance %d: %v; want an error about the %s count", n+1, err, count)
		}
	}
	for _, c := range []struct {
		count       string
		def         int
		wasm        func(n int) []byte
		limits      func(n int) Limits
		perInstance bool // the module defines n of what's counted
	}{
		{"instance", DefaultInstances, func(int) []byte { return wasmModule() },
			func(n int) Limits { return Limits{Instances: n} }, false},
		{"memory", DefaultMemories, func(n int) []byte { return countsWasm(n, 0) },
			func(n int) Limits { return Limits{Memories: n} }, true},
		{"table", DefaultTables, func(n int) []byte { return countsWasm(0, n) },
			func(n int) Limits { return Limits{Tables: n} }, true},
	} {
		t.Run(c.count, func(t *testing.T) {
			// n of the counted thing, in instances of a module.
			check := func(t *testing.T, s *Store, n int) {
				t.Helper()
				if c.perInstance {
					// One instance has all n; one more, of a module with
					// one, is too many.
					if _, err := s.Instantiate(ctx, compile(t, c.wasm(n)), nil); err != nil {
						t.Fatalf("a module with %d: %v", n, err)
					}
					instantiate(t, s, compile(t, c.wasm(1)), 0, c.count)
				} else {
					instantiate(t, s, compile(t, c.wasm(0)), n, c.count)
				}
			}
			t.Run("default", func(t *testing.T) {
				s := NewStore(e)
				defer s.Close()
				check(t, s, c.def)
			})
			t.Run("set", func(t *testing.T) {
				s := NewStore(e, WithLimits(c.limits(3)))
				defer s.Close()
				check(t, s, 3)
			})
			t.Run("zero_is_default", func(t *testing.T) {
				s := NewStore(e, WithLimits(Limits{MemoryBytes: 1 << 30}))
				defer s.Close()
				check(t, s, c.def)
			})
			t.Run("unlimited", func(t *testing.T) {
				s := NewStore(e, WithLimits(c.limits(-1)))
				defer s.Close()
				n := c.def + 1
				if c.perInstance {
					if _, err := s.Instantiate(ctx, compile(t, c.wasm(n)), nil); err != nil {
						t.Fatalf("a module with %d: %v", n, err)
					}
					return
				}
				m := compile(t, c.wasm(0))
				for i := range n {
					if _, err := s.Instantiate(ctx, m, nil); err != nil {
						t.Fatalf("instance %d: %v", i+1, err)
					}
				}
			})
		})
	}
}
