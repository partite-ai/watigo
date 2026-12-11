//go:build (arm64 || amd64) && (darwin || linux || windows)

package component

import (
	"fmt"
	"math"
	"math/bits"
	"reflect"
	"strings"
	"sync"
	"unicode/utf8"
	"unsafe"
)

// Codecs between Go values and tapes, built by reflection from a Go type
// and a component type, following the rules in docs/component.md. Built
// once per binding; any values are encoded by their dynamic type, with
// codecs cached per (Go type, component type).

// encState is where an encoder's values go: an export call's arguments or a
// host function's results.
type encState struct {
	store *store
	frame *Frame    // arguments
	hc    *HostCall // results
	err   error     // a Writer's first error
}

// ptr returns p, Go memory the tape points to, as a tape slot: the only way
// a Go pointer gets into a tape (tapeRefs).
func (e *encState) ptr(p unsafe.Pointer) uint64 {
	if e.frame != nil {
		return e.frame.refs.hold(p)
	}
	return e.hc.refs.hold(p)
}

// decState is where a decoder's values come from: an export call's results,
// whose strings and packed lists the frame owns, or a host function's
// arguments, which point into the instance and are copied.
type decState struct {
	store *store
	own   *Frame
	hc    *HostCall
	inst  *Instance // the instance whose results these are
	err   error     // a Reader's first error
}

func (d *decState) str(p, n uint64) string {
	if d.own != nil {
		if n == 0 {
			return ""
		}
		return unsafe.String(unsafe.SliceData(d.own.owned[p]), n)
	}
	return string(tapeBytes(p, n))
}

// bytes returns the n bytes of a packed list; shared reports whether they
// belong to the frame already, rather than to the instance.
func (d *decState) bytes(p, n uint64) (b []byte, shared bool) {
	if n == 0 {
		return nil, false
	}
	if d.own != nil {
		return d.own.owned[p], true
	}
	return tapeBytes(p, n), false
}

type (
	encoder func(e *encState, v reflect.Value, dst []uint64) error
	decoder func(d *decState, src []uint64, out reflect.Value) error
)

func mismatchError(gt reflect.Type, t *ctype) error {
	return fmt.Errorf("Go type %v does not map to %v", gt, t)
}

var signedKinds = map[kind]reflect.Kind{kS8: reflect.Int8, kS16: reflect.Int16, kS32: reflect.Int32, kS64: reflect.Int64}
var unsignedKinds = map[kind]reflect.Kind{kU8: reflect.Uint8, kU16: reflect.Uint16, kU32: reflect.Uint32, kU64: reflect.Uint64}

func isInt(k reflect.Kind) bool  { return k >= reflect.Int && k <= reflect.Int64 }
func isUint(k reflect.Kind) bool { return k >= reflect.Uint && k <= reflect.Uintptr }

// holdsCases reports whether gt, an integer type, holds every case number
// of an enum of n cases: 0 to n-1.
func holdsCases(gt reflect.Type, n int) bool {
	bits := gt.Bits()
	if isInt(gt.Kind()) {
		bits--
	}
	return bits >= 63 || uint64(n-1) < 1<<bits
}

// goKind is the reflect kind a scalar component type maps to exactly.
func goKind(t *ctype) (reflect.Kind, bool) {
	if k, ok := signedKinds[t.kind]; ok {
		return k, true
	}
	if k, ok := unsignedKinds[t.kind]; ok {
		return k, true
	}
	switch t.kind {
	case kF32:
		return reflect.Float32, true
	case kF64:
		return reflect.Float64, true
	}
	return 0, false
}

// defaultType is the Go type a value of type t decodes to as an any.
func defaultType(t *ctype) reflect.Type {
	switch t.kind {
	case kBool:
		return reflect.TypeFor[bool]()
	case kS8:
		return reflect.TypeFor[int8]()
	case kU8:
		return reflect.TypeFor[uint8]()
	case kS16:
		return reflect.TypeFor[int16]()
	case kU16:
		return reflect.TypeFor[uint16]()
	case kS32:
		return reflect.TypeFor[int32]()
	case kU32:
		return reflect.TypeFor[uint32]()
	case kS64:
		return reflect.TypeFor[int64]()
	case kU64:
		return reflect.TypeFor[uint64]()
	case kF32:
		return reflect.TypeFor[float32]()
	case kF64:
		return reflect.TypeFor[float64]()
	case kChar:
		return reflect.TypeFor[rune]()
	case kString, kEnum:
		return reflect.TypeFor[string]()
	case kList:
		return reflect.SliceOf(defaultType(t.Elem))
	case kTuple:
		fs := make([]reflect.StructField, len(t.Members))
		for i, m := range t.Members {
			fs[i] = reflect.StructField{Name: fmt.Sprintf("F%d", i), Type: defaultType(m.Type)}
		}
		return reflect.StructOf(fs)
	case kRecord:
		return mapType
	case kFlags:
		return stringsType
	case kVariant:
		return variantType
	case kOption:
		return reflect.TypeFor[Option[any]]()
	case kResult:
		return reflect.TypeFor[Result[any, any]]()
	case kOwn, kBorrow:
		return handleType
	}
	panic(fmt.Sprintf("component: no default Go type for %v", t))
}

// witName is the component name a Go field matches: its wit tag, or its
// name in kebab case (FileSize: file-size).
func fieldMatches(f reflect.StructField, name string) bool {
	if tag, ok := f.Tag.Lookup("wit"); ok {
		return tag == name
	}
	return f.Name == camel(name)
}

func camel(name string) string {
	var b strings.Builder
	for _, part := range strings.Split(name, "-") {
		if part == "" {
			continue
		}
		b.WriteString(strings.ToUpper(part[:1]))
		b.WriteString(part[1:])
	}
	return b.String()
}

// recordFields finds the struct field for each of t's fields.
func recordFields(gt reflect.Type, t *ctype) ([]int, error) {
	idx := make([]int, len(t.Members))
outer:
	for k, m := range t.Members {
		for i := range gt.NumField() {
			f := gt.Field(i)
			if f.IsExported() && !f.Anonymous && fieldMatches(f, m.Name) {
				idx[k] = i
				continue outer
			}
		}
		return nil, fmt.Errorf("%v has no field for %v's field %q", gt, t, m.Name)
	}
	return idx, nil
}

func tupleFields(gt reflect.Type, t *ctype) bool {
	if gt.Kind() != reflect.Struct || gt.NumField() != len(t.Members) {
		return false
	}
	for i := range gt.NumField() {
		if !gt.Field(i).IsExported() {
			return false
		}
	}
	return true
}

func isStringSlice(gt reflect.Type) bool {
	return gt.Kind() == reflect.Slice && gt.Elem().Kind() == reflect.String
}

func isStringMap(gt reflect.Type) bool {
	return gt.Kind() == reflect.Map && gt.Key().Kind() == reflect.String
}

// payloadFields finds Option's and Result's fields.
func fieldIndex(gt reflect.Type, name string) int {
	f, _ := gt.FieldByName(name)
	return f.Index[0]
}

// ---------------------------------------------------------------------------
// Encoding.

func newEncoder(gt reflect.Type, t *ctype) (encoder, error) {
	if gt.Kind() == reflect.Interface {
		if t.kind == kVariant {
			if vi := lookupVariant(gt); vi != nil {
				return variantEncoder(gt, vi, t)
			}
		}
		if gt.NumMethod() == 0 {
			return dynEncoder(t), nil
		}
		return nil, mismatchError(gt, t)
	}
	k := gt.Kind()
	switch t.kind {
	case kBool:
		if k == reflect.Bool {
			return func(_ *encState, v reflect.Value, dst []uint64) error {
				dst[0] = 0
				if v.Bool() {
					dst[0] = 1
				}
				return nil
			}, nil
		}
	case kS8, kS16, kS32, kS64:
		if k == signedKinds[t.kind] {
			return func(_ *encState, v reflect.Value, dst []uint64) error { dst[0] = uint64(v.Int()); return nil }, nil
		}
	case kU8, kU16, kU32, kU64:
		if k == unsignedKinds[t.kind] {
			return func(_ *encState, v reflect.Value, dst []uint64) error { dst[0] = v.Uint(); return nil }, nil
		}
	case kF32:
		if k == reflect.Float32 {
			return func(_ *encState, v reflect.Value, dst []uint64) error {
				dst[0] = uint64(math.Float32bits(float32(v.Float())))
				return nil
			}, nil
		}
	case kF64:
		if k == reflect.Float64 {
			return func(_ *encState, v reflect.Value, dst []uint64) error {
				dst[0] = math.Float64bits(v.Float())
				return nil
			}, nil
		}
	case kChar:
		if k == reflect.Int32 {
			return func(_ *encState, v reflect.Value, dst []uint64) error {
				r := rune(v.Int())
				if !utf8.ValidRune(r) {
					return fmt.Errorf("char %#x is not a Unicode scalar value", r)
				}
				dst[0] = uint64(uint32(r))
				return nil
			}, nil
		}
	case kString:
		if k == reflect.String {
			return func(e *encState, v reflect.Value, dst []uint64) error {
				s := v.String()
				p := unsafe.StringData(s)
				dst[0], dst[1] = e.ptr(unsafe.Pointer(p)), uint64(len(s))
				return nil
			}, nil
		}
	case kList:
		if k == reflect.Slice {
			return listEncoder(gt, t)
		}
	case kRecord:
		if k == reflect.Struct {
			return recordEncoder(gt, t)
		}
		if isStringMap(gt) {
			return mapEncoder(gt, t)
		}
	case kTuple:
		if tupleFields(gt, t) {
			idx := make([]int, len(t.Members))
			for i := range idx {
				idx[i] = i
			}
			return fieldsEncoder(gt, t, idx)
		}
	case kEnum:
		n := uint64(len(t.Names))
		if isInt(k) {
			return func(_ *encState, v reflect.Value, dst []uint64) error {
				x := v.Int()
				if x < 0 || uint64(x) >= n {
					return fmt.Errorf("%d is not a case of %v", x, t)
				}
				dst[0] = uint64(x)
				return nil
			}, nil
		}
		if isUint(k) {
			return func(_ *encState, v reflect.Value, dst []uint64) error {
				if v.Uint() >= n {
					return fmt.Errorf("%d is not a case of %v", v.Uint(), t)
				}
				dst[0] = v.Uint()
				return nil
			}, nil
		}
		if k == reflect.String {
			return func(_ *encState, v reflect.Value, dst []uint64) error {
				s := v.String()
				for i, name := range t.Names {
					if name == s {
						dst[0] = uint64(i)
						return nil
					}
				}
				return fmt.Errorf("%q is not a case of %v", s, t)
			}, nil
		}
	case kFlags:
		if isUint(k) && len(t.Names) <= gt.Bits() {
			n := len(t.Names)
			return func(_ *encState, v reflect.Value, dst []uint64) error {
				x := v.Uint()
				if n < 64 && x>>n != 0 {
					return fmt.Errorf("%#x sets flags %v doesn't have", x, t)
				}
				dst[0] = x
				return nil
			}, nil
		}
		if isStringSlice(gt) {
			return func(_ *encState, v reflect.Value, dst []uint64) error {
				clear(dst[:t.slots])
			flags:
				for i := range v.Len() {
					s := v.Index(i).String()
					for k, name := range t.Names {
						if name == s {
							dst[k/64] |= 1 << (k % 64)
							continue flags
						}
					}
					return fmt.Errorf("%q is not a flag of %v", s, t)
				}
				return nil
			}, nil
		}
	case kVariant:
		if gt == variantType {
			return variantStructEncoder(t), nil
		}
	case kOption:
		if gt.Implements(optionMarker) {
			some, val := fieldIndex(gt, "Some"), fieldIndex(gt, "Val")
			ve, err := newEncoder(gt.Field(val).Type, t.Elem)
			if err != nil {
				return nil, err
			}
			return func(e *encState, v reflect.Value, dst []uint64) error {
				clear(dst[:t.slots])
				if !v.Field(some).Bool() {
					return nil
				}
				dst[0] = 1
				return ve(e, v.Field(val), dst[1:])
			}, nil
		}
	case kResult:
		if gt.Implements(resultMarker) {
			isErr, ok, er := fieldIndex(gt, "IsErr"), fieldIndex(gt, "Ok"), fieldIndex(gt, "Err")
			var oe, ee encoder
			var err error
			if t.Ok != nil {
				if oe, err = newEncoder(gt.Field(ok).Type, t.Ok); err != nil {
					return nil, err
				}
			}
			if t.Err != nil {
				if ee, err = newEncoder(gt.Field(er).Type, t.Err); err != nil {
					return nil, err
				}
			}
			return func(e *encState, v reflect.Value, dst []uint64) error {
				clear(dst[:t.slots])
				if v.Field(isErr).Bool() {
					dst[0] = 1
					if ee != nil {
						return ee(e, v.Field(er), dst[1:])
					}
					return nil
				}
				if oe != nil {
					return oe(e, v.Field(ok), dst[1:])
				}
				return nil
			}, nil
		}
	case kOwn, kBorrow:
		own := t.kind == kOwn
		if gt == handleType {
			return func(e *encState, v reflect.Value, dst []uint64) error {
				x, err := e.lowerHandle(v.Interface().(Handle).p, own)
				dst[0] = x
				return err
			}, nil
		}
		if hw, ok := lookupHandle(gt); ok {
			return func(e *encState, v reflect.Value, dst []uint64) error {
				x, err := e.lowerHandle(hw.unwrap(v.Interface()).p, own)
				dst[0] = x
				return err
			}, nil
		}
	default:
		return nil, fmt.Errorf("component: values of type %v are not supported yet", t)
	}
	return nil, mismatchError(gt, t)
}

// dynEncoder encodes an any by its dynamic type. It keeps the encoders it
// makes, by Go type, for as long as it is kept.
func dynEncoder(t *ctype) encoder {
	var encs sync.Map // reflect.Type -> encoder
	return func(e *encState, v reflect.Value, dst []uint64) error {
		if v.IsNil() {
			return fmt.Errorf("nil value for %v", t)
		}
		v = v.Elem()
		enc, ok := encs.Load(v.Type())
		if !ok {
			ne, err := newEncoder(v.Type(), t)
			if err != nil {
				return err
			}
			enc, _ = encs.LoadOrStore(v.Type(), ne)
		}
		return enc.(encoder)(e, v, dst)
	}
}

func listEncoder(gt reflect.Type, t *ctype) (encoder, error) {
	et := t.Elem
	size := et.packedSize()
	if k, ok := goKind(et); ok && size != 0 && gt.Elem().Kind() == k {
		// The slice's memory is the list's: pass it as is.
		return func(e *encState, v reflect.Value, dst []uint64) error {
			dst[0], dst[1] = 0, uint64(v.Len())
			if v.Len() > 0 {
				dst[0] = e.ptr(v.UnsafePointer())
			}
			return nil
		}, nil
	}
	ee, err := newEncoder(gt.Elem(), et)
	if err != nil {
		return nil, err
	}
	if size != 0 {
		return func(e *encState, v reflect.Value, dst []uint64) error {
			n := v.Len()
			dst[0], dst[1] = 0, uint64(n)
			if n == 0 {
				return nil
			}
			buf := make([]byte, size*n)
			var tmp [1]uint64
			for i := range n {
				if err := ee(e, v.Index(i), tmp[:]); err != nil {
					return err
				}
				for b := range size {
					buf[i*size+b] = byte(tmp[0] >> (8 * b))
				}
			}
			dst[0] = e.ptr(unsafe.Pointer(&buf[0]))
			return nil
		}, nil
	}
	es := et.slots
	return func(e *encState, v reflect.Value, dst []uint64) error {
		n := v.Len()
		dst[0], dst[1] = 0, uint64(n)
		if n == 0 {
			return nil
		}
		buf := make([]uint64, es*n)
		for i := range n {
			if err := ee(e, v.Index(i), buf[i*es:]); err != nil {
				return err
			}
		}
		dst[0] = e.ptr(unsafe.Pointer(&buf[0]))
		return nil
	}, nil
}

func recordEncoder(gt reflect.Type, t *ctype) (encoder, error) {
	idx, err := recordFields(gt, t)
	if err != nil {
		return nil, err
	}
	return fieldsEncoder(gt, t, idx)
}

// fieldsEncoder encodes t's members from gt's fields idx.
func fieldsEncoder(gt reflect.Type, t *ctype, idx []int) (encoder, error) {
	encs := make([]encoder, len(idx))
	offs := make([]int, len(idx))
	off := 0
	for k, m := range t.Members {
		e, err := newEncoder(gt.Field(idx[k]).Type, m.Type)
		if err != nil {
			return nil, fmt.Errorf("field %s: %w", m.Name, err)
		}
		encs[k], offs[k] = e, off
		off += m.Type.slots
	}
	return func(e *encState, v reflect.Value, dst []uint64) error {
		for k, enc := range encs {
			if err := enc(e, v.Field(idx[k]), dst[offs[k]:]); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

func mapEncoder(gt reflect.Type, t *ctype) (encoder, error) {
	encs := make([]encoder, len(t.Members))
	for k, m := range t.Members {
		e, err := newEncoder(gt.Elem(), m.Type)
		if err != nil {
			return nil, fmt.Errorf("field %s: %w", m.Name, err)
		}
		encs[k] = e
	}
	return func(e *encState, v reflect.Value, dst []uint64) error {
		off := 0
		for k, m := range t.Members {
			fv := v.MapIndex(reflect.ValueOf(m.Name).Convert(gt.Key()))
			if !fv.IsValid() {
				return fmt.Errorf("no field %q for %v", m.Name, t)
			}
			if err := encs[k](e, fv, dst[off:]); err != nil {
				return err
			}
			off += m.Type.slots
		}
		return nil
	}, nil
}

func variantEncoder(gt reflect.Type, vi *variantInfo, t *ctype) (encoder, error) {
	if len(vi.cases) != len(t.Members) {
		return nil, fmt.Errorf("%v has %d registered cases, %v has %d", gt, len(vi.cases), t, len(t.Members))
	}
	encs := make([]encoder, len(vi.cases))
	for i, ct := range vi.cases {
		pt := t.Members[i].Type
		switch {
		case pt == nil && ct.NumField() == 0:
		case pt != nil && ct.NumField() == 1:
			e, err := newEncoder(ct.Field(0).Type, pt)
			if err != nil {
				return nil, fmt.Errorf("case %s: %w", t.Members[i].Name, err)
			}
			encs[i] = e
		default:
			return nil, fmt.Errorf("case %v of %v doesn't match %v's case %s", ct, gt, t, t.Members[i].Name)
		}
	}
	return func(e *encState, v reflect.Value, dst []uint64) error {
		if v.IsNil() {
			return fmt.Errorf("nil %v", gt)
		}
		v = v.Elem()
		i, ok := vi.index[v.Type()]
		if !ok {
			return fmt.Errorf("%v is not a registered case of %v", v.Type(), gt)
		}
		clear(dst[:t.slots])
		dst[0] = uint64(i)
		if encs[i] != nil {
			return encs[i](e, v.Field(0), dst[1:])
		}
		return nil
	}, nil
}

func variantStructEncoder(t *ctype) encoder {
	encs := make([]encoder, len(t.Members))
	for i, m := range t.Members {
		if m.Type != nil {
			encs[i] = dynEncoder(m.Type)
		}
	}
	return func(e *encState, v reflect.Value, dst []uint64) error {
		x := v.Interface().(Variant)
		for i, m := range t.Members {
			if m.Name != x.Case {
				continue
			}
			clear(dst[:t.slots])
			dst[0] = uint64(i)
			switch {
			case encs[i] == nil && x.Value != nil:
				return fmt.Errorf("case %s of %v has no payload", m.Name, t)
			case encs[i] != nil:
				return encs[i](e, v.Field(1), dst[1:])
			}
			return nil
		}
		return fmt.Errorf("%q is not a case of %v", x.Case, t)
	}
}

// ---------------------------------------------------------------------------
// Decoding.

func newDecoder(gt reflect.Type, t *ctype) (decoder, error) {
	if gt.Kind() == reflect.Interface {
		if t.kind == kVariant {
			if vi := lookupVariant(gt); vi != nil {
				return variantDecoder(gt, vi, t)
			}
		}
		if gt.NumMethod() == 0 {
			return dynDecoder(t)
		}
		return nil, mismatchError(gt, t)
	}
	k := gt.Kind()
	switch t.kind {
	case kBool:
		if k == reflect.Bool {
			return func(_ *decState, src []uint64, out reflect.Value) error { out.SetBool(src[0] != 0); return nil }, nil
		}
	case kS8, kS16, kS32, kS64:
		if k == signedKinds[t.kind] {
			return func(_ *decState, src []uint64, out reflect.Value) error { out.SetInt(int64(src[0])); return nil }, nil
		}
	case kU8, kU16, kU32, kU64:
		if k == unsignedKinds[t.kind] {
			return func(_ *decState, src []uint64, out reflect.Value) error { out.SetUint(src[0]); return nil }, nil
		}
	case kF32:
		if k == reflect.Float32 {
			return func(_ *decState, src []uint64, out reflect.Value) error {
				out.SetFloat(float64(math.Float32frombits(uint32(src[0]))))
				return nil
			}, nil
		}
	case kF64:
		if k == reflect.Float64 {
			return func(_ *decState, src []uint64, out reflect.Value) error {
				out.SetFloat(math.Float64frombits(src[0]))
				return nil
			}, nil
		}
	case kChar:
		if k == reflect.Int32 {
			return func(_ *decState, src []uint64, out reflect.Value) error { out.SetInt(int64(int32(src[0]))); return nil }, nil
		}
	case kString:
		if k == reflect.String {
			return func(d *decState, src []uint64, out reflect.Value) error {
				out.SetString(d.str(src[0], src[1]))
				return nil
			}, nil
		}
	case kList:
		if k == reflect.Slice {
			return listDecoder(gt, t)
		}
	case kRecord:
		if k == reflect.Struct {
			idx, err := recordFields(gt, t)
			if err != nil {
				return nil, err
			}
			return fieldsDecoder(gt, t, idx)
		}
		if isStringMap(gt) {
			return mapDecoder(gt, t)
		}
	case kTuple:
		if tupleFields(gt, t) {
			idx := make([]int, len(t.Members))
			for i := range idx {
				idx[i] = i
			}
			return fieldsDecoder(gt, t, idx)
		}
	case kEnum:
		if (isInt(k) || isUint(k)) && !holdsCases(gt, len(t.Names)) {
			// Setting a narrower integer would drop the case number's
			// high bits: another case, silently.
			return nil, fmt.Errorf("Go type %v can't hold the case numbers of an enum of %d cases", gt, len(t.Names))
		}
		switch {
		case isInt(k):
			return func(_ *decState, src []uint64, out reflect.Value) error { out.SetInt(int64(src[0])); return nil }, nil
		case isUint(k):
			return func(_ *decState, src []uint64, out reflect.Value) error { out.SetUint(src[0]); return nil }, nil
		case k == reflect.String:
			return func(_ *decState, src []uint64, out reflect.Value) error { out.SetString(t.Names[src[0]]); return nil }, nil
		}
	case kFlags:
		if isUint(k) && len(t.Names) <= gt.Bits() {
			return func(_ *decState, src []uint64, out reflect.Value) error { out.SetUint(src[0]); return nil }, nil
		}
		if isStringSlice(gt) {
			return func(_ *decState, src []uint64, out reflect.Value) error {
				n := 0
				for w := range t.slots {
					n += bits.OnesCount64(src[w])
				}
				s := reflect.MakeSlice(gt, 0, n)
				for i, name := range t.Names {
					if src[i/64]&(1<<(i%64)) != 0 {
						s = reflect.Append(s, reflect.ValueOf(name).Convert(gt.Elem()))
					}
				}
				out.Set(s)
				return nil
			}, nil
		}
	case kVariant:
		if gt == variantType {
			return variantStructDecoder(t)
		}
	case kOption:
		if gt.Implements(optionMarker) {
			some, val := fieldIndex(gt, "Some"), fieldIndex(gt, "Val")
			vd, err := newDecoder(gt.Field(val).Type, t.Elem)
			if err != nil {
				return nil, err
			}
			return func(d *decState, src []uint64, out reflect.Value) error {
				out.SetZero()
				if src[0] == 0 {
					return nil
				}
				out.Field(some).SetBool(true)
				return vd(d, src[1:], out.Field(val))
			}, nil
		}
	case kResult:
		if gt.Implements(resultMarker) {
			isErr, ok, er := fieldIndex(gt, "IsErr"), fieldIndex(gt, "Ok"), fieldIndex(gt, "Err")
			var od, ed decoder
			var err error
			if t.Ok != nil {
				if od, err = newDecoder(gt.Field(ok).Type, t.Ok); err != nil {
					return nil, err
				}
			}
			if t.Err != nil {
				if ed, err = newDecoder(gt.Field(er).Type, t.Err); err != nil {
					return nil, err
				}
			}
			return func(d *decState, src []uint64, out reflect.Value) error {
				out.SetZero()
				if src[0] != 0 {
					out.Field(isErr).SetBool(true)
					if ed != nil {
						return ed(d, src[1:], out.Field(er))
					}
					return nil
				}
				if od != nil {
					return od(d, src[1:], out.Field(ok))
				}
				return nil
			}, nil
		}
	case kOwn, kBorrow:
		own := t.kind == kOwn
		// lift reads the handle in src[0], marking an own taken.
		lift := func(d *decState, src []uint64) (*handle, error) {
			if own {
				h, err := d.store.liftHandle(src[0], true, nil, d.inst)
				if err == nil {
					src[0] = slotTaken
				}
				return h, err
			}
			if d.hc == nil {
				return nil, fmt.Errorf("component: a borrow outside a host call")
			}
			return d.hc.borrow(src[0])
		}
		if gt == handleType {
			return func(d *decState, src []uint64, out reflect.Value) error {
				h, err := lift(d, src)
				if err != nil {
					return err
				}
				out.Set(reflect.ValueOf(Handle{h}))
				return nil
			}, nil
		}
		if hw, ok := lookupHandle(gt); ok {
			return func(d *decState, src []uint64, out reflect.Value) error {
				h, err := lift(d, src)
				if err != nil {
					return err
				}
				out.Set(reflect.ValueOf(hw.wrap(Handle{h})))
				return nil
			}, nil
		}
	default:
		return nil, fmt.Errorf("component: values of type %v are not supported yet", t)
	}
	return nil, mismatchError(gt, t)
}

// dynDecoder decodes into an any, as the type's default.
func dynDecoder(t *ctype) (decoder, error) {
	dt := defaultType(t)
	dd, err := newDecoder(dt, t)
	if err != nil {
		return nil, err
	}
	return func(d *decState, src []uint64, out reflect.Value) error {
		v := reflect.New(dt).Elem()
		if err := dd(d, src, v); err != nil {
			return err
		}
		out.Set(v)
		return nil
	}, nil
}

func listDecoder(gt reflect.Type, t *ctype) (decoder, error) {
	et := t.Elem
	size := et.packedSize()
	if k, ok := goKind(et); ok && size != 0 && gt.Elem().Kind() == k {
		return func(d *decState, src []uint64, out reflect.Value) error {
			n := int(src[1])
			b, shared := d.bytes(src[0], uint64(n*size))
			if n == 0 {
				out.SetZero()
				return nil
			}
			if shared {
				// The frame's copy is the slice's memory.
				out.Set(reflect.SliceAt(gt.Elem(), unsafe.Pointer(&b[0]), n).Convert(gt))
				return nil
			}
			s := reflect.MakeSlice(gt, n, n)
			copy(unsafe.Slice((*byte)(s.UnsafePointer()), n*size), b)
			out.Set(s)
			return nil
		}, nil
	}
	ed, err := newDecoder(gt.Elem(), et)
	if err != nil {
		return nil, err
	}
	if size != 0 {
		signed := et.kind == kS8 || et.kind == kS16 || et.kind == kS32
		return func(d *decState, src []uint64, out reflect.Value) error {
			n := int(src[1])
			b, _ := d.bytes(src[0], uint64(n*size))
			s := reflect.MakeSlice(gt, n, n)
			var tmp [1]uint64
			for i := range n {
				var v uint64
				for k := range size {
					v |= uint64(b[i*size+k]) << (8 * k)
				}
				if signed {
					shift := 64 - 8*size
					v = uint64(int64(v<<shift) >> shift)
				}
				tmp[0] = v
				if err := ed(d, tmp[:], s.Index(i)); err != nil {
					return err
				}
			}
			out.Set(s)
			return nil
		}, nil
	}
	es := et.slots
	return func(d *decState, src []uint64, out reflect.Value) error {
		n := int(src[1])
		elems := tapeSlice[uint64](src[0], uint64(n*es))
		s := reflect.MakeSlice(gt, n, n)
		for i := range n {
			if err := ed(d, elems[i*es:], s.Index(i)); err != nil {
				return err
			}
		}
		out.Set(s)
		return nil
	}, nil
}

func fieldsDecoder(gt reflect.Type, t *ctype, idx []int) (decoder, error) {
	decs := make([]decoder, len(idx))
	offs := make([]int, len(idx))
	off := 0
	for k, m := range t.Members {
		d, err := newDecoder(gt.Field(idx[k]).Type, m.Type)
		if err != nil {
			return nil, fmt.Errorf("field %s: %w", m.Name, err)
		}
		decs[k], offs[k] = d, off
		off += m.Type.slots
	}
	return func(d *decState, src []uint64, out reflect.Value) error {
		for k, dec := range decs {
			if err := dec(d, src[offs[k]:], out.Field(idx[k])); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

func mapDecoder(gt reflect.Type, t *ctype) (decoder, error) {
	decs := make([]decoder, len(t.Members))
	for k, m := range t.Members {
		d, err := newDecoder(gt.Elem(), m.Type)
		if err != nil {
			return nil, fmt.Errorf("field %s: %w", m.Name, err)
		}
		decs[k] = d
	}
	return func(d *decState, src []uint64, out reflect.Value) error {
		m := reflect.MakeMapWithSize(gt, len(t.Members))
		off := 0
		for k, f := range t.Members {
			v := reflect.New(gt.Elem()).Elem()
			if err := decs[k](d, src[off:], v); err != nil {
				return err
			}
			m.SetMapIndex(reflect.ValueOf(f.Name).Convert(gt.Key()), v)
			off += f.Type.slots
		}
		out.Set(m)
		return nil
	}, nil
}

func variantDecoder(gt reflect.Type, vi *variantInfo, t *ctype) (decoder, error) {
	if _, err := variantEncoder(gt, vi, t); err != nil { // the same checks
		return nil, err
	}
	decs := make([]decoder, len(vi.cases))
	for i, ct := range vi.cases {
		if t.Members[i].Type != nil {
			d, err := newDecoder(ct.Field(0).Type, t.Members[i].Type)
			if err != nil {
				return nil, err
			}
			decs[i] = d
		}
	}
	return func(d *decState, src []uint64, out reflect.Value) error {
		i := src[0]
		v := reflect.New(vi.cases[i]).Elem()
		if decs[i] != nil {
			if err := decs[i](d, src[1:], v.Field(0)); err != nil {
				return err
			}
		}
		out.Set(v)
		return nil
	}, nil
}

func variantStructDecoder(t *ctype) (decoder, error) {
	decs := make([]decoder, len(t.Members))
	for i, m := range t.Members {
		if m.Type != nil {
			d, err := dynDecoder(m.Type)
			if err != nil {
				return nil, err
			}
			decs[i] = d
		}
	}
	return func(d *decState, src []uint64, out reflect.Value) error {
		i := src[0]
		out.SetZero()
		out.Field(0).SetString(t.Members[i].Name)
		if decs[i] != nil {
			return decs[i](d, src[1:], out.Field(1))
		}
		return nil
	}, nil
}
