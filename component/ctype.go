//go:build (arm64 || amd64) && (darwin || linux || windows)

package component

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/partite-ai/watigo/component/types"
)

// kind is a component-model value type's kind. The values are the tags of
// the type descriptors shared with the blob (encode_type in
// blob/src/component.rs).
type kind uint8

const (
	kBool kind = iota
	kS8
	kU8
	kS16
	kU16
	kS32
	kU32
	kS64
	kU64
	kF32
	kF64
	kChar
	kString
	kList
	kRecord
	kTuple
	kVariant
	kEnum
	kOption
	kResult
	kFlags
	kOwn
	kBorrow
)

// ctype is the runtime's form of a types.Type: with its size on a tape, and
// encoded as the blob encodes types. Immutable.
type ctype struct {
	kind    kind
	Elem    *ctype   // list, option
	Members []member // record fields, tuple elements (unnamed), variant cases
	Names   []string // enum cases, flags
	Ok, Err *ctype   // result; nil for no payload
	// Resource is own's and borrow's resource type, nil if unknown (as in
	// types decoded from a component). Not part of the descriptor: the blob
	// checks handles' types when it lowers them.
	Resource *types.Resource
	name     string // records, variants, enums, flags: for printing

	slots int // size of a value on a tape, see blob/src/component.rs
}

// member is a record field, a tuple element (no name) or a variant case
// (Type nil if it has no payload).
type member struct {
	Name string
	Type *ctype
}

var (
	cBool   = primType(kBool)
	cS8     = primType(kS8)
	cU8     = primType(kU8)
	cS16    = primType(kS16)
	cU16    = primType(kU16)
	cS32    = primType(kS32)
	cU32    = primType(kU32)
	cS64    = primType(kS64)
	cU64    = primType(kU64)
	cF32    = primType(kF32)
	cF64    = primType(kF64)
	cChar   = primType(kChar)
	cString = &ctype{kind: kString, slots: 2}
)

func primType(k kind) *ctype { return &ctype{kind: k, slots: 1} }

func ownOf(r *types.Resource) *ctype    { return &ctype{kind: kOwn, Resource: r, slots: 1} }
func borrowOf(r *types.Resource) *ctype { return &ctype{kind: kBorrow, Resource: r, slots: 1} }

func listOf(elem *ctype) *ctype { return &ctype{kind: kList, Elem: elem, slots: 2} }

func optionOf(elem *ctype) *ctype { return &ctype{kind: kOption, Elem: elem, slots: 1 + elem.slots} }

func recordOf(fields ...member) *ctype {
	t := &ctype{kind: kRecord, Members: fields}
	for _, f := range fields {
		t.slots += f.Type.slots
	}
	return t
}

func tupleOf(elems ...*ctype) *ctype {
	t := &ctype{kind: kTuple}
	for _, e := range elems {
		t.Members = append(t.Members, member{Type: e})
		t.slots += e.slots
	}
	return t
}

func variantOf(cases ...member) *ctype {
	t := &ctype{kind: kVariant, Members: cases}
	m := 0
	for _, c := range cases {
		if c.Type != nil {
			m = max(m, c.Type.slots)
		}
	}
	t.slots = 1 + m
	return t
}

func enumOf(names ...string) *ctype { return &ctype{kind: kEnum, Names: names, slots: 1} }

func flagsOf(names ...string) *ctype {
	return &ctype{kind: kFlags, Names: names, slots: (len(names) + 63) / 64}
}

func resultOf(ok, err *ctype) *ctype {
	t := &ctype{kind: kResult, Ok: ok, Err: err}
	if ok != nil {
		t.slots = ok.slots
	}
	if err != nil {
		t.slots = max(t.slots, err.slots)
	}
	t.slots++
	return t
}

// packedSize is the element size of lists stored as packed native arrays on
// tapes (integers and floats), or 0.
func (t *ctype) packedSize() int {
	switch t.kind {
	case kU8, kS8:
		return 1
	case kU16, kS16:
		return 2
	case kU32, kS32, kF32:
		return 4
	case kU64, kS64, kF64:
		return 8
	}
	return 0
}

func (t *ctype) String() string { return t.public().String() }

// funcType is a component function's type.
type funcType struct {
	Params  []member
	Results []*ctype
}

func (f *funcType) String() string { return f.public().String() }

func (f *funcType) paramSlots() int {
	n := 0
	for _, p := range f.Params {
		n += p.Type.slots
	}
	return n
}

func (f *funcType) resultSlots() int {
	n := 0
	for _, r := range f.Results {
		n += r.slots
	}
	return n
}

// Descriptors: a byte encoding of types, compared with the blob's encoding of
// the component's types to check that Go's view of a function matches. An
// own or borrow names its resource type by its id as a type implemented in
// Go (goID), or 0 for one a guest implements.

// descriptor is f's descriptor: what the blob checks a host function's
// imports against. Its resource types are registered as implemented in Go.
func (f *funcType) descriptor() []byte { return f.encode(true) }

// shape is f's descriptor with every resource type 0: f's type, up to
// which resources its handles are.
func (f *funcType) shape() []byte { return f.encode(false) }

func (f *funcType) encode(ids bool) []byte {
	var b bytes.Buffer
	putUleb(&b, len(f.Params))
	for _, p := range f.Params {
		putName(&b, p.Name)
		p.Type.encode(&b, ids)
	}
	putUleb(&b, len(f.Results))
	for _, r := range f.Results {
		r.encode(&b, ids)
	}
	return b.Bytes()
}

func putUleb(b *bytes.Buffer, v int) {
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if v == 0 {
			b.WriteByte(c)
			return
		}
		b.WriteByte(c | 0x80)
	}
}

func putName(b *bytes.Buffer, s string) {
	putUleb(b, len(s))
	b.WriteString(s)
}

func (t *ctype) encode(b *bytes.Buffer, ids bool) {
	b.WriteByte(byte(t.kind))
	switch t.kind {
	case kList, kOption:
		t.Elem.encode(b, ids)
	case kRecord, kVariant:
		putUleb(b, len(t.Members))
		for _, m := range t.Members {
			putName(b, m.Name)
			if t.kind == kVariant {
				encodeOpt(b, m.Type, ids)
			} else {
				m.Type.encode(b, ids)
			}
		}
	case kTuple:
		putUleb(b, len(t.Members))
		for _, m := range t.Members {
			m.Type.encode(b, ids)
		}
	case kEnum, kFlags:
		putUleb(b, len(t.Names))
		for _, n := range t.Names {
			putName(b, n)
		}
	case kResult:
		encodeOpt(b, t.Ok, ids)
		encodeOpt(b, t.Err, ids)
	case kOwn, kBorrow:
		var id uint32
		if ids && t.Resource != nil {
			// With too many resource types, 0: no import matches.
			id, _ = goID(t.Resource)
		}
		putUleb(b, int(id))
	}
}

func encodeOpt(b *bytes.Buffer, t *ctype, ids bool) {
	if t == nil {
		b.WriteByte(0)
		return
	}
	b.WriteByte(1)
	t.encode(b, ids)
}

var errDescriptor = errors.New("component: malformed type descriptor")

type descReader struct {
	b   []byte
	err error
}

func (r *descReader) byte() byte {
	if len(r.b) == 0 {
		r.err = errDescriptor
		return 0
	}
	c := r.b[0]
	r.b = r.b[1:]
	return c
}

func (r *descReader) uleb() int {
	v, shift := 0, 0
	for r.err == nil {
		c := r.byte()
		v |= int(c&0x7f) << shift
		if c&0x80 == 0 {
			break
		}
		shift += 7
	}
	return v
}

func (r *descReader) name() string {
	n := r.uleb()
	if n > len(r.b) {
		r.err = errDescriptor
		return ""
	}
	s := string(r.b[:n])
	r.b = r.b[n:]
	return s
}

func (r *descReader) typ() *ctype {
	if r.err != nil {
		return cU8
	}
	k := kind(r.byte())
	switch k {
	case kString:
		return cString
	case kList:
		return listOf(r.typ())
	case kOption:
		return optionOf(r.typ())
	case kRecord, kVariant:
		n := r.uleb()
		ms := make([]member, 0, n)
		for range n {
			if r.err != nil {
				break
			}
			m := member{Name: r.name()}
			if k == kVariant {
				m.Type = r.opt()
			} else {
				m.Type = r.typ()
			}
			ms = append(ms, m)
		}
		if k == kRecord {
			return recordOf(ms...)
		}
		return variantOf(ms...)
	case kTuple:
		n := r.uleb()
		ts := make([]*ctype, 0, n)
		for range n {
			if r.err != nil {
				break
			}
			ts = append(ts, r.typ())
		}
		return tupleOf(ts...)
	case kEnum, kFlags:
		n := r.uleb()
		names := make([]string, 0, n)
		for range n {
			if r.err != nil {
				break
			}
			names = append(names, r.name())
		}
		if k == kEnum {
			return enumOf(names...)
		}
		return flagsOf(names...)
	case kResult:
		ok := r.opt()
		return resultOf(ok, r.opt())
	case kOwn, kBorrow:
		t := &ctype{kind: k, slots: 1}
		if id := r.uleb(); id != 0 && r.err == nil {
			t.Resource, r.err = goType(uint32(id))
		}
		return t
	}
	if k <= kChar {
		return primType(k)
	}
	r.err = fmt.Errorf("component: unsupported type (descriptor tag %d)", k)
	return cU8
}

func (r *descReader) opt() *ctype {
	if r.byte() == 0 {
		return nil
	}
	return r.typ()
}

func decodeFuncType(b []byte) (*funcType, error) {
	r := &descReader{b: b}
	f := &funcType{}
	n := r.uleb()
	for range n {
		if r.err != nil {
			break
		}
		name := r.name()
		f.Params = append(f.Params, member{Name: name, Type: r.typ()})
	}
	n = r.uleb()
	for range n {
		if r.err != nil {
			break
		}
		f.Results = append(f.Results, r.typ())
	}
	if r.err == nil && len(r.b) != 0 {
		r.err = errDescriptor
	}
	return f, r.err
}

// Converting types.

// lowerType is t's runtime form.
func lowerType(t types.Type) (*ctype, error) {
	switch t := t.(type) {
	case types.Primitive:
		if t > types.String {
			return nil, fmt.Errorf("component: unknown primitive type %d", t)
		}
		if t == types.String {
			return cString, nil
		}
		return primType(kind(t)), nil
	case types.List:
		e, err := lowerType(t.Elem)
		if err != nil {
			return nil, err
		}
		return listOf(e), nil
	case types.Option:
		e, err := lowerType(t.Elem)
		if err != nil {
			return nil, err
		}
		return optionOf(e), nil
	case types.Result:
		ok, err := lowerOpt(t.Ok)
		if err != nil {
			return nil, err
		}
		e, err := lowerOpt(t.Err)
		if err != nil {
			return nil, err
		}
		return resultOf(ok, e), nil
	case types.Tuple:
		es := make([]*ctype, len(t.Elems))
		for i, e := range t.Elems {
			var err error
			if es[i], err = lowerType(e); err != nil {
				return nil, err
			}
		}
		return tupleOf(es...), nil
	case types.Record:
		ms := make([]member, len(t.Fields))
		for i, f := range t.Fields {
			ft, err := lowerType(f.Type)
			if err != nil {
				return nil, fmt.Errorf("field %s: %w", f.Name, err)
			}
			ms[i] = member{Name: f.Name, Type: ft}
		}
		r := recordOf(ms...)
		r.name = t.Name
		return r, nil
	case types.Variant:
		ms := make([]member, len(t.Cases))
		for i, c := range t.Cases {
			ct, err := lowerOpt(c.Type)
			if err != nil {
				return nil, fmt.Errorf("case %s: %w", c.Name, err)
			}
			ms[i] = member{Name: c.Name, Type: ct}
		}
		v := variantOf(ms...)
		v.name = t.Name
		return v, nil
	case types.Enum:
		e := enumOf(t.Cases...)
		e.name = t.Name
		return e, nil
	case types.Flags:
		f := flagsOf(t.Flags...)
		f.name = t.Name
		return f, nil
	case types.Own:
		if t.Resource == nil {
			return nil, errors.New("component: own of a nil resource")
		}
		return ownOf(t.Resource), nil
	case types.Borrow:
		if t.Resource == nil {
			return nil, errors.New("component: borrow of a nil resource")
		}
		return borrowOf(t.Resource), nil
	case nil:
		return nil, errors.New("component: nil type")
	}
	return nil, fmt.Errorf("component: unknown type %T", t)
}

func lowerOpt(t types.Type) (*ctype, error) {
	if t == nil {
		return nil, nil
	}
	return lowerType(t)
}

func lowerFunc(f *types.Func) (*funcType, error) {
	if f == nil {
		return nil, errors.New("component: nil function type")
	}
	ft := &funcType{}
	for _, p := range f.Params {
		t, err := lowerType(p.Type)
		if err != nil {
			return nil, fmt.Errorf("parameter %s: %w", p.Name, err)
		}
		ft.Params = append(ft.Params, member{Name: p.Name, Type: t})
	}
	if f.Result != nil {
		t, err := lowerType(f.Result)
		if err != nil {
			return nil, fmt.Errorf("result: %w", err)
		}
		ft.Results = []*ctype{t}
	}
	return ft, nil
}

// public is t as a types.Type. The resources of handles in types decoded
// from a component are nil.
func (t *ctype) public() types.Type {
	if t == nil {
		return nil
	}
	switch t.kind {
	case kList:
		return types.List{Elem: t.Elem.public()}
	case kOption:
		return types.Option{Elem: t.Elem.public()}
	case kResult:
		return types.Result{Ok: t.Ok.public(), Err: t.Err.public()}
	case kTuple:
		es := make([]types.Type, len(t.Members))
		for i, m := range t.Members {
			es[i] = m.Type.public()
		}
		return types.Tuple{Elems: es}
	case kRecord:
		fs := make([]types.Field, len(t.Members))
		for i, m := range t.Members {
			fs[i] = types.Field{Name: m.Name, Type: m.Type.public()}
		}
		return types.Record{Name: t.name, Fields: fs}
	case kVariant:
		cs := make([]types.Case, len(t.Members))
		for i, m := range t.Members {
			cs[i] = types.Case{Name: m.Name, Type: m.Type.public()}
		}
		return types.Variant{Name: t.name, Cases: cs}
	case kEnum:
		return types.Enum{Name: t.name, Cases: t.Names}
	case kFlags:
		return types.Flags{Name: t.name, Flags: t.Names}
	case kOwn:
		return types.Own{Resource: t.Resource}
	case kBorrow:
		return types.Borrow{Resource: t.Resource}
	}
	return types.Primitive(t.kind)
}

func (f *funcType) public() *types.Func {
	p := &types.Func{}
	for _, m := range f.Params {
		p.Params = append(p.Params, types.Param{Name: m.Name, Type: m.Type.public()})
	}
	if len(f.Results) > 0 {
		p.Result = f.Results[0].public()
	}
	return p
}
