//go:build (arm64 || amd64) && (darwin || linux || windows)

package watigo

import (
	"encoding/binary"
	"errors"
	"fmt"
	"unsafe"

	"github.com/partite-ai/watigo/internal/rt"
)

// ExternKind is the kind of an import or export, numbered as in the wasm
// binary format.
type ExternKind uint8

const (
	ExternFunc ExternKind = iota
	ExternTable
	ExternMemory
	ExternGlobal
	ExternTag
)

func (k ExternKind) String() string {
	switch k {
	case ExternFunc:
		return "function"
	case ExternTable:
		return "table"
	case ExternMemory:
		return "memory"
	case ExternGlobal:
		return "global"
	case ExternTag:
		return "tag"
	}
	return fmt.Sprintf("ExternKind(%d)", uint8(k))
}

// Extern is what an instance exports, and what satisfies an import: a
// *Func, *Table, *Memory, *Global or *Tag, or a HostFunc.
type Extern interface {
	Kind() ExternKind
	extern() // only this package's types are Externs
}

func (*Func) Kind() ExternKind     { return ExternFunc }
func (*Table) Kind() ExternKind    { return ExternTable }
func (*Memory) Kind() ExternKind   { return ExternMemory }
func (*Global) Kind() ExternKind   { return ExternGlobal }
func (*Tag) Kind() ExternKind      { return ExternTag }
func (*HostFunc) Kind() ExternKind { return ExternFunc }

func (*Func) extern()     {}
func (*Table) extern()    {}
func (*Memory) extern()   {}
func (*Global) extern()   {}
func (*Tag) extern()      {}
func (*HostFunc) extern() {}

// ImportType describes an import of a module.
type ImportType struct {
	Module, Name string
	Kind         ExternKind
}

// ExportType describes an export of a module or instance.
type ExportType struct {
	Name string
	Kind ExternKind
}

// ValType is a core wasm value type, as its binary encoding.
type ValType uint8

const (
	I32  ValType = 0x7f
	I64  ValType = 0x7e
	F32  ValType = 0x7d
	F64  ValType = 0x7c
	V128 ValType = 0x7b

	// Nullable references to abstract heap types.
	NullExnRef    ValType = 0x74
	NullFuncRef   ValType = 0x73
	NullExternRef ValType = 0x72
	NullRef       ValType = 0x71
	FuncRef       ValType = 0x70
	ExternRef     ValType = 0x6f
	AnyRef        ValType = 0x6e
	EqRef         ValType = 0x6d
	I31Ref        ValType = 0x6c
	StructRef     ValType = 0x6b
	ArrayRef      ValType = 0x6a
	ExnRef        ValType = 0x69

	// Other reference types: a nullable reference to a concrete type, and
	// any non-nullable reference.
	NullableConcreteRef ValType = 0x63
	NonNullRef          ValType = 0x64
)

// Vec128 is a v128 value: its 16 bytes in wasm's order, which is
// little-endian, as linear memory holds it. Lane i of an i32x4 is
// binary.LittleEndian.Uint32(v[4*i:]). In a stack of 64-bit slots, as
// Func.Call takes, a v128 is two slots: bytes 0-7, then bytes 8-15, each
// read as a little-endian uint64.
type Vec128 [16]byte

// v128FromSlots is the Vec128 in slots lo and hi.
func v128FromSlots(lo, hi uint64) Vec128 {
	var v Vec128
	binary.LittleEndian.PutUint64(v[:8], lo)
	binary.LittleEndian.PutUint64(v[8:], hi)
	return v
}

// slots is v as two stack slots: its low 64 bits, then its high.
func (v Vec128) slots() (lo, hi uint64) {
	return binary.LittleEndian.Uint64(v[:8]), binary.LittleEndian.Uint64(v[8:])
}

func (t ValType) String() string {
	switch t {
	case I32:
		return "i32"
	case I64:
		return "i64"
	case F32:
		return "f32"
	case F64:
		return "f64"
	case V128:
		return "v128"
	case NullExnRef:
		return "nullexnref"
	case NullFuncRef:
		return "nullfuncref"
	case NullExternRef:
		return "nullexternref"
	case NullRef:
		return "nullref"
	case FuncRef:
		return "funcref"
	case ExternRef:
		return "externref"
	case AnyRef:
		return "anyref"
	case EqRef:
		return "eqref"
	case I31Ref:
		return "i31ref"
	case StructRef:
		return "structref"
	case ArrayRef:
		return "arrayref"
	case ExnRef:
		return "exnref"
	case NullableConcreteRef:
		return "(ref null $t)"
	case NonNullRef:
		return "(ref $t)"
	}
	return fmt.Sprintf("ValType(%#x)", uint8(t))
}

// FuncType is a function's type.
type FuncType struct{ Params, Results []ValType }

// GlobalType is a global's type.
type GlobalType struct {
	Val     ValType
	Mutable bool
}

// Table is an exported table.
type Table struct {
	store *Store
	ptr   uintptr
}

// Global is an exported global.
type Global struct {
	store *Store
	ptr   uintptr
}

// Tag is an exported exception tag.
type Tag struct {
	store *Store
	ptr   uintptr
}

// Export looks up export name of the instance: nil if there is none, or
// the store is closed. Looking up a name again gives the same Extern.
func (i *Instance) Export(name string) Extern {
	s := i.store
	if s.rt.Ptr == 0 {
		return nil
	}
	if e, ok := i.exports[name]; ok {
		return e
	}
	var p uintptr
	var kind ExternKind
	s.rt.With(func(t *rt.Thread) {
		np, nl := t.NativeStr(name)
		out := t.Out()
		p = t.Call5(rt.Sym.InstanceExport, s.rt.Ptr, i.ptr, np, nl, out.Addr())
		kind = ExternKind(out[0])
	})
	var e Extern
	if p != 0 {
		switch kind {
		case ExternFunc:
			e = s.newFunc(p)
		case ExternTable:
			s.rt.Own(rt.Sym.TableFree, p)
			e = &Table{store: s, ptr: p}
		case ExternMemory:
			s.rt.Own(rt.Sym.MemoryFree, p)
			e = &Memory{store: s, ptr: p}
		case ExternGlobal:
			s.rt.Own(rt.Sym.GlobalFree, p)
			e = &Global{store: s, ptr: p}
		case ExternTag:
			s.rt.Own(rt.Sym.TagFree, p)
			e = &Tag{store: s, ptr: p}
		}
	}
	if i.exports == nil {
		i.exports = map[string]Extern{}
	}
	i.exports[name] = e
	return e
}

// Exports lists the instance's exports.
func (i *Instance) Exports() []ExportType {
	s := i.store
	if s.rt.Ptr == 0 {
		return nil
	}
	var b []byte
	s.rt.With(func(t *rt.Thread) {
		out := t.Out()
		p := t.Call3(rt.Sym.InstanceExports, s.rt.Ptr, i.ptr, out.Addr())
		b = takeBytes(t, p, out[0])
	})
	return decodeExports(b)
}

// Imports lists the module's imports, in order: what Instantiate is given.
func (m *Module) Imports() []ImportType {
	b := m.list(rt.Sym.ModuleImports)
	var out []ImportType
	for len(b) > 0 {
		var it ImportType
		it.Kind = ExternKind(b[0])
		it.Module, b = readStr(b[1:])
		it.Name, b = readStr(b)
		out = append(out, it)
	}
	return out
}

// Exports lists the module's exports.
func (m *Module) Exports() []ExportType { return decodeExports(m.list(rt.Sym.ModuleExports)) }

func (m *Module) list(sym uintptr) []byte {
	if m.ptr == 0 {
		return nil
	}
	t := rt.AcquireThread()
	defer rt.ReleaseThread(t)
	out := t.Out()
	p := t.Call2(sym, m.ptr, out.Addr())
	return takeBytes(t, p, out[0])
}

// takeBytes copies and frees a buffer the blob made.
func takeBytes(t *rt.Thread, p, n uintptr) []byte {
	b := append([]byte(nil), unsafe.Slice((*byte)(rt.NativePtr(p)), n)...)
	t.Call2(rt.Sym.CBytesFree, p, n)
	return b
}

func readStr(b []byte) (string, []byte) {
	n := binary.LittleEndian.Uint32(b)
	return string(b[4 : 4+n]), b[4+n:]
}

func decodeExports(b []byte) []ExportType {
	var out []ExportType
	for len(b) > 0 {
		var et ExportType
		et.Kind = ExternKind(b[0])
		et.Name, b = readStr(b[1:])
		out = append(out, et)
	}
	return out
}

// Type is the function's type.
func (f *Func) Type() FuncType {
	s := f.store
	if s.rt.Ptr == 0 {
		return FuncType{}
	}
	var b []byte
	s.rt.With(func(t *rt.Thread) {
		out := t.Out()
		p := t.Call3(rt.Sym.FuncType, s.rt.Ptr, f.ptr, out.Addr())
		b = takeBytes(t, p, out[0])
	})
	var ft FuncType
	ft.Params, b = readTypes(b)
	ft.Results, _ = readTypes(b)
	return ft
}

func readTypes(b []byte) ([]ValType, []byte) {
	n := binary.LittleEndian.Uint32(b)
	ts := make([]ValType, n)
	for k := range ts {
		ts[k] = ValType(b[4+k])
	}
	return ts, b[4+n:]
}

// Type is the global's type.
func (g *Global) Type() GlobalType {
	s := g.store
	if s.rt.Ptr == 0 {
		return GlobalType{}
	}
	var v uintptr
	s.rt.With(func(t *rt.Thread) { v = t.Call2(rt.Sym.GlobalType, s.rt.Ptr, g.ptr) })
	return GlobalType{Val: ValType(v), Mutable: v&0x100 != 0}
}

// Get is the global's value, as Func.Call gives values: integers
// zero-extended, floats as their bits, a value of a reference type as a
// new Ref. A v128 global is read with GetV128.
func (g *Global) Get() (uint64, error) {
	s := g.store
	if s.rt.Ptr == 0 {
		return 0, ErrClosed
	}
	var v uint64
	var err error
	s.rt.With(func(t *rt.Thread) {
		out := t.Out()
		err = rt.TakeError(t, t.Call3(rt.Sym.GlobalGet, s.rt.Ptr, g.ptr, out.Addr()))
		v = uint64(out[0])
	})
	return v, err
}

// Set sets the global, which must be mutable, to v, given as Get gives it.
// A v128 global is set with SetV128.
func (g *Global) Set(v uint64) error {
	s := g.store
	if s.rt.Ptr == 0 {
		return ErrClosed
	}
	var err error
	s.rt.With(func(t *rt.Thread) { err = rt.TakeError(t, t.Call3(rt.Sym.GlobalSet, s.rt.Ptr, g.ptr, uintptr(v))) })
	return err
}

// GetV128 is the value of the global, which must be a v128.
func (g *Global) GetV128() (Vec128, error) {
	s := g.store
	if s.rt.Ptr == 0 {
		return Vec128{}, ErrClosed
	}
	var v Vec128
	var err error
	s.rt.With(func(t *rt.Thread) {
		out := t.Out()
		err = rt.TakeError(t, t.Call3(rt.Sym.GlobalGetV128, s.rt.Ptr, g.ptr, out.Addr()))
		v = v128FromSlots(uint64(out[0]), uint64(out[1]))
	})
	return v, err
}

// SetV128 sets the global, which must be a mutable v128, to v.
func (g *Global) SetV128(v Vec128) error {
	s := g.store
	if s.rt.Ptr == 0 {
		return ErrClosed
	}
	lo, hi := v.slots()
	var err error
	s.rt.With(func(t *rt.Thread) {
		err = rt.TakeError(t, t.Call4(rt.Sym.GlobalSetV128, s.rt.Ptr, g.ptr, uintptr(lo), uintptr(hi)))
	})
	return err
}

// Size is the table's number of elements.
func (t *Table) Size() uint64 {
	s := t.store
	if s.rt.Ptr == 0 {
		return 0
	}
	var n uintptr
	s.rt.With(func(th *rt.Thread) { n = th.Call2(rt.Sym.TableSize, s.rt.Ptr, t.ptr) })
	return uint64(n)
}

// Grow adds delta null elements to the table, and returns its old size.
func (t *Table) Grow(delta uint64) (uint64, error) {
	s := t.store
	if s.rt.Ptr == 0 {
		return 0, ErrClosed
	}
	var old uintptr
	var err error
	s.rt.With(func(th *rt.Thread) {
		out := th.Out()
		out[0] = 0
		old = th.Call4(rt.Sym.TableGrow, s.rt.Ptr, t.ptr, uintptr(delta), out.Addr())
		if out[0] != 0 {
			err = rt.TakeError(th, out[0])
		}
	})
	return uint64(old), err
}

var errOtherStore = errors.New("watigo: an import from another store")

// importPairs encodes imports for the blob's wg_instantiate: a (kind,
// value) pair each.
func (s *Store) importPairs(imports []Extern, name func(int) string) ([][2]uint64, error) {
	pairs := make([][2]uint64, len(imports))
	for k, e := range imports {
		var st *Store
		var p uintptr
		switch e := e.(type) {
		case *HostFunc:
			if e == nil {
				return nil, fmt.Errorf("watigo: import %s is nil", name(k))
			}
			// Instantiate makes the function, with this id. The entry stays
			// until the store closes, even if instantiation fails: element
			// segments, or a start function that then traps, may already
			// have put the function where wasm can still call it, and its id
			// must not run another.
			pairs[k] = [2]uint64{0, uint64(len(s.hosts))}
			s.hosts = append(s.hosts, hostFunc{e.fn, newStackLayout(e.t)})
			continue
		case *Func:
			st, p = e.store, e.ptr
		case *Table:
			st, p = e.store, e.ptr
		case *Memory:
			st, p = e.store, e.ptr
		case *Global:
			st, p = e.store, e.ptr
		case *Tag:
			st, p = e.store, e.ptr
		default:
			return nil, fmt.Errorf("watigo: import %s is nil", name(k))
		}
		if st != s {
			return nil, fmt.Errorf("import %s: %w", name(k), errOtherStore)
		}
		pairs[k] = [2]uint64{uint64(e.Kind()), uint64(p)}
	}
	return pairs, nil
}
