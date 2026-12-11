// Package types describes component-model types, as plain data.
//
// Composite types are structs, built with literals:
//
//	file := &types.Resource{Name: "file"}
//	open := &types.Func{
//		Params: []types.Param{{Name: "path", Type: types.String}},
//		Result: types.Result{Ok: types.Own{Resource: file}, Err: types.String},
//	}
//
// The runtime copies what it needs whenever it is handed a type, so
// changing one afterwards has no effect.
package types

import (
	"fmt"
	"strings"
)

// Type is any component-model type. Implemented only by this package's
// types.
type Type interface {
	isType()
	fmt.Stringer
}

// Primitive is a type with no components.
type Primitive uint8

const (
	Bool Primitive = iota
	S8
	U8
	S16
	U16
	S32
	U32
	S64
	U64
	F32
	F64
	Char
	String
)

type (
	// List is list<Elem>.
	List struct{ Elem Type }
	// Option is option<Elem>.
	Option struct{ Elem Type }
	// Result is result<Ok, Err>. Ok and Err are nil when that case has no
	// payload.
	Result struct{ Ok, Err Type }
	// Tuple is tuple<Elems...>.
	Tuple struct{ Elems []Type }
	// Record is a record. Its name is optional; type checks ignore it.
	Record struct {
		Name   string
		Fields []Field
	}
	// Variant is a variant.
	Variant struct {
		Name  string
		Cases []Case
	}
	// Enum is an enum.
	Enum struct {
		Name  string
		Cases []string
	}
	// Flags is a flags type.
	Flags struct {
		Name  string
		Flags []string
	}
	// Own is own<Resource>: a handle the receiver owns.
	Own struct{ Resource *Resource }
	// Borrow is borrow<Resource>: a handle lent for a call.
	Borrow struct{ Resource *Resource }
)

// Field is a record field.
type Field struct {
	Name string
	Type Type
}

// Case is a variant case. Type is nil if the case has no payload.
type Case struct {
	Name string
	Type Type
}

// Resource is a resource type. Resources are compared by identity: two are
// the same type only if they are the same pointer. Name is for printing.
type Resource struct{ Name string }

// Func is a function type.
type Func struct {
	Params []Param
	Result Type // nil: no result
}

// Param is a function parameter.
type Param struct {
	Name string
	Type Type
}

func (Primitive) isType() {}
func (List) isType()      {}
func (Option) isType()    {}
func (Result) isType()    {}
func (Tuple) isType()     {}
func (Record) isType()    {}
func (Variant) isType()   {}
func (Enum) isType()      {}
func (Flags) isType()     {}
func (Own) isType()       {}
func (Borrow) isType()    {}

// Equal reports whether a and b are the same type: structurally, ignoring
// the names of records, variants, enums and flags, as the component model
// does, and by identity for resources. Two nil types are equal.
func Equal(a, b Type) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	switch a := a.(type) {
	case Primitive:
		b, ok := b.(Primitive)
		return ok && a == b
	case List:
		b, ok := b.(List)
		return ok && Equal(a.Elem, b.Elem)
	case Option:
		b, ok := b.(Option)
		return ok && Equal(a.Elem, b.Elem)
	case Result:
		b, ok := b.(Result)
		return ok && Equal(a.Ok, b.Ok) && Equal(a.Err, b.Err)
	case Tuple:
		b, ok := b.(Tuple)
		if !ok || len(a.Elems) != len(b.Elems) {
			return false
		}
		for i := range a.Elems {
			if !Equal(a.Elems[i], b.Elems[i]) {
				return false
			}
		}
		return true
	case Record:
		b, ok := b.(Record)
		if !ok || len(a.Fields) != len(b.Fields) {
			return false
		}
		for i := range a.Fields {
			if a.Fields[i].Name != b.Fields[i].Name || !Equal(a.Fields[i].Type, b.Fields[i].Type) {
				return false
			}
		}
		return true
	case Variant:
		b, ok := b.(Variant)
		if !ok || len(a.Cases) != len(b.Cases) {
			return false
		}
		for i := range a.Cases {
			if a.Cases[i].Name != b.Cases[i].Name || !Equal(a.Cases[i].Type, b.Cases[i].Type) {
				return false
			}
		}
		return true
	case Enum:
		b, ok := b.(Enum)
		return ok && equalNames(a.Cases, b.Cases)
	case Flags:
		b, ok := b.(Flags)
		return ok && equalNames(a.Flags, b.Flags)
	case Own:
		b, ok := b.(Own)
		return ok && a.Resource == b.Resource
	case Borrow:
		b, ok := b.(Borrow)
		return ok && a.Resource == b.Resource
	}
	return false
}

// EqualFunc reports whether a and b are the same function type: their
// parameters' names and types, and their results.
func EqualFunc(a, b *Func) bool {
	if len(a.Params) != len(b.Params) {
		return false
	}
	for i := range a.Params {
		if a.Params[i].Name != b.Params[i].Name || !Equal(a.Params[i].Type, b.Params[i].Type) {
			return false
		}
	}
	return Equal(a.Result, b.Result)
}

func equalNames(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// String methods print WIT syntax. Named types print as their name.

var primNames = [...]string{"bool", "s8", "u8", "s16", "u16", "s32", "u32", "s64", "u64", "f32", "f64", "char", "string"}

func (p Primitive) String() string {
	if int(p) < len(primNames) {
		return primNames[p]
	}
	return fmt.Sprintf("Primitive(%d)", p)
}

func (t List) String() string   { return "list<" + str(t.Elem) + ">" }
func (t Option) String() string { return "option<" + str(t.Elem) + ">" }

func (t Result) String() string {
	switch {
	case t.Ok == nil && t.Err == nil:
		return "result"
	case t.Err == nil:
		return "result<" + str(t.Ok) + ">"
	case t.Ok == nil:
		return "result<_, " + str(t.Err) + ">"
	}
	return "result<" + str(t.Ok) + ", " + str(t.Err) + ">"
}

func (t Tuple) String() string {
	s := make([]string, len(t.Elems))
	for i, e := range t.Elems {
		s[i] = str(e)
	}
	return "tuple<" + strings.Join(s, ", ") + ">"
}

func (t Record) String() string {
	if t.Name != "" {
		return t.Name
	}
	s := make([]string, len(t.Fields))
	for i, f := range t.Fields {
		s[i] = f.Name + ": " + str(f.Type)
	}
	return "record { " + strings.Join(s, ", ") + " }"
}

func (t Variant) String() string {
	if t.Name != "" {
		return t.Name
	}
	s := make([]string, len(t.Cases))
	for i, c := range t.Cases {
		s[i] = c.Name
		if c.Type != nil {
			s[i] += "(" + str(c.Type) + ")"
		}
	}
	return "variant { " + strings.Join(s, ", ") + " }"
}

func (t Enum) String() string {
	if t.Name != "" {
		return t.Name
	}
	return "enum { " + strings.Join(t.Cases, ", ") + " }"
}

func (t Flags) String() string {
	if t.Name != "" {
		return t.Name
	}
	return "flags { " + strings.Join(t.Flags, ", ") + " }"
}

func (t Own) String() string    { return resName(t.Resource) }
func (t Borrow) String() string { return "borrow<" + resName(t.Resource) + ">" }

func (f *Func) String() string {
	s := make([]string, len(f.Params))
	for i, p := range f.Params {
		s[i] = p.Name + ": " + str(p.Type)
	}
	r := "func(" + strings.Join(s, ", ") + ")"
	if f.Result != nil {
		r += " -> " + f.Result.String()
	}
	return r
}

func str(t Type) string {
	if t == nil {
		return "_"
	}
	return t.String()
}

func resName(r *Resource) string {
	if r == nil || r.Name == "" {
		return "resource"
	}
	return r.Name
}
