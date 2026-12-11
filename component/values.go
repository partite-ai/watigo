//go:build (arm64 || amd64) && (darwin || linux || windows)

package component

import (
	"context"
	"fmt"
	"reflect"
	"sync"

	"github.com/partite-ai/watigo"
)

// Go values for component-model types that have no Go equivalent. See
// docs/component.md for the rules that map the others.

// Option is option<T>. Some distinguishes an empty option from one holding
// T's zero value, so option<option<T>> is Option[Option[T]].
type Option[T any] struct {
	Some bool
	Val  T
}

// Some is an option holding v.
func Some[T any](v T) Option[T] { return Option[T]{Some: true, Val: v} }

// None is an empty option.
func None[T any]() Option[T] { return Option[T]{} }

func (Option[T]) isOption() {}

// Result is a result<T, E>, with struct{} for a missing case's value:
// result<T> is Result[T, struct{}]. A function's result, when it's called
// rather than implemented, is (T, error) instead (Bind).
type Result[T, E any] struct {
	IsErr bool
	Ok    T
	Err   E
}

// ResultOK is the ok case of a result<T, E>, with v. E, which can't be
// inferred, comes first: ResultOK[MyError](v).
func ResultOK[E, T any](v T) Result[T, E] { return Result[T, E]{Ok: v} }

// ResultError is the err case of a result<T, E>, with e. T, which can't be
// inferred, comes first: ResultError[uint32](e).
func ResultError[T, E any](e E) Result[T, E] { return Result[T, E]{IsErr: true, Err: e} }

func (Result[T, E]) isResult() {}

// Variant is a variant's value when no Go interface is registered for it
// (RegisterVariant).
type Variant struct {
	Case  string
	Value any // nil if the case has no payload
}

// Error is the err case of a function's result<T, E>, as an error, when E
// is not a type that implements error itself, as generated error types do.
type Error[E any] struct{ Value E }

func (e Error[E]) Error() string { return fmt.Sprintf("component error: %v", e.Value) }

var (
	optionMarker = reflect.TypeFor[interface{ isOption() }]()
	resultMarker = reflect.TypeFor[interface{ isResult() }]()
	anyType      = reflect.TypeFor[any]()
	anysType     = reflect.TypeFor[[]any]()
	errorType    = reflect.TypeFor[error]()
	handleType   = reflect.TypeFor[Handle]()
	storeType    = reflect.TypeFor[*watigo.Store]()
	contextType  = reflect.TypeFor[context.Context]()
	instanceType = reflect.TypeFor[*Instance]()
	variantType  = reflect.TypeFor[Variant]()
	stringsType  = reflect.TypeFor[[]string]()
	mapType      = reflect.TypeFor[map[string]any]()
)

// Errors with these payload types decode, in reflective binding, to
// Error[payload]: Go can't instantiate Error for a type at run time. Other
// payloads decode to Error[any].
var errorTypes = func() map[reflect.Type]reflect.Type {
	m := map[reflect.Type]reflect.Type{}
	for _, e := range []error{
		Error[bool]{}, Error[int8]{}, Error[uint8]{}, Error[int16]{}, Error[uint16]{},
		Error[int32]{}, Error[uint32]{}, Error[int64]{}, Error[uint64]{},
		Error[float32]{}, Error[float64]{}, Error[string]{}, Error[[]string]{},
		Error[map[string]any]{}, Error[Variant]{}, Error[Option[any]]{},
		Error[Result[any, any]]{}, Error[Handle]{}, Error[struct{}]{}, Error[any]{},
	} {
		t := reflect.TypeOf(e)
		m[t.Field(0).Type] = t
	}
	return m
}()

// variantInfo is a registered variant interface.
type variantInfo struct {
	cases []reflect.Type       // wrapper structs, in case order
	index map[reflect.Type]int // case by wrapper
}

var registry struct {
	mu       sync.RWMutex
	variants map[reflect.Type]*variantInfo
	handles  map[reflect.Type]handleWrapper
}

type handleWrapper struct {
	wrap   func(Handle) any
	unwrap func(any) Handle
}

// RegisterVariant registers interface I as a variant type, with one wrapper
// type per case, in the variant's case order. A wrapper is a struct with one
// field, the payload, or none if the case has no payload:
//
//	type Shape interface{ isShape() }
//	type ShapeCircle struct{ Value float64 }
//	type ShapeNone struct{}
//
//	RegisterVariant[Shape](ShapeCircle{}, ShapeNone{})
//
// Reflection can't list the types that implement an interface, so binding
// can't decode a variant into I without this.
func RegisterVariant[I any](cases ...I) {
	it := reflect.TypeFor[I]()
	if it.Kind() != reflect.Interface {
		panic(fmt.Sprintf("component: RegisterVariant: %v is not an interface", it))
	}
	vi := &variantInfo{index: map[reflect.Type]int{}}
	for i, c := range cases {
		ct := reflect.TypeOf(c)
		if ct == nil || ct.Kind() != reflect.Struct || ct.NumField() > 1 {
			panic(fmt.Sprintf("component: RegisterVariant: case %d of %v is not a struct with at most one field", i, it))
		}
		if ct.NumField() == 1 && !ct.Field(0).IsExported() {
			panic(fmt.Sprintf("component: RegisterVariant: the payload field of %v is not exported", ct))
		}
		vi.cases = append(vi.cases, ct)
		vi.index[ct] = i
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.variants == nil {
		registry.variants = map[reflect.Type]*variantInfo{}
	}
	registry.variants[it] = vi
}

// RegisterHandle lets T, a wrapper of a Handle such as a generated
// resource type, stand for own and borrow in bound functions.
func RegisterHandle[T any](wrap func(Handle) T, unwrap func(T) Handle) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.handles == nil {
		registry.handles = map[reflect.Type]handleWrapper{}
	}
	registry.handles[reflect.TypeFor[T]()] = handleWrapper{
		wrap:   func(h Handle) any { return wrap(h) },
		unwrap: func(v any) Handle { return unwrap(v.(T)) },
	}
}

func lookupVariant(t reflect.Type) *variantInfo {
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	return registry.variants[t]
}

func lookupHandle(t reflect.Type) (handleWrapper, bool) {
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	h, ok := registry.handles[t]
	return h, ok
}
