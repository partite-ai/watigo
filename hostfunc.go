//go:build (arm64 || amd64) && (darwin || linux || windows)

package watigo

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
)

// HostFunc is a core host function: a wasm function type, and the Go
// function that runs it. Make one with NewHostFunc. It satisfies an import
// of the same type, in any number of instances and stores.
type HostFunc struct {
	t  FuncType
	fn func(ctx context.Context, c *Caller, stack []uint64) error
}

// Type is the function's wasm type.
func (h *HostFunc) Type() FuncType {
	return FuncType{slices.Clone(h.t.Params), slices.Clone(h.t.Results)}
}

// NewHostFunc makes a host function of type t that runs fn, after checking
// that fn fits t. fn is one of:
//
//	func(ctx context.Context, c *Caller, stack []uint64) error
//	func([context.Context,] [*Caller,] P1, ..., Pn) (R1, ..., Rm[, error])
//
// The first, the stack form, is the fast one: fn reads the parameters from
// stack and writes the results over them, as Func.Call's stack holds them:
// in order, one 64-bit slot each and two for a v128, with integers
// zero-extended, floats as their bits, and values of reference types as
// Refs. stack has room for the larger of the parameters and the results,
// and its slots past the parameters start zeroed. As the results overwrite
// the parameters, read every parameter before writing a result. stack is
// valid only until fn returns.
//
// The second takes and returns Go values, one per parameter and result of
// t, through reflection:
//
//	i32                int32 or uint32
//	i64                int64 or uint64
//	f32                float32
//	f64                float64
//	v128               Vec128
//	a reference type   Ref
//
// The context is the one the call into wasm was made with.
//
// fn's error, or a panic, traps the call.
//
// A ValType names no one concrete reference type, such as (ref null $t)
// for a type the module defines. In t, NullableConcreteRef and NonNullRef
// stand for the reference type the import has at that position, which
// must be of that kind.
func NewHostFunc(t FuncType, fn any) (*HostFunc, error) {
	h, err := newCheckedHostFunc(t, fn)
	if err != nil {
		return nil, fmt.Errorf("watigo: NewHostFunc: %w", err)
	}
	return h, nil
}

// newCheckedHostFunc is NewHostFunc, with errors that don't name it.
func newCheckedHostFunc(t FuncType, fn any) (*HostFunc, error) {
	for _, v := range slices.Concat(t.Params, t.Results) {
		if !v.known() {
			return nil, fmt.Errorf("%v is not a value type", v)
		}
	}
	h := &HostFunc{t: FuncType{slices.Clone(t.Params), slices.Clone(t.Results)}}
	if fv := reflect.ValueOf(fn); fv.IsValid() && fv.Type().ConvertibleTo(stackFormType) {
		if fv.IsNil() {
			return nil, errors.New("fn is nil")
		}
		h.fn = fv.Convert(stackFormType).Interface().(func(context.Context, *Caller, []uint64) error)
		return h, nil
	}
	f, err := typedHostFunc(h.t, fn)
	if err != nil {
		return nil, err
	}
	h.fn = f
	return h, nil
}

func (t ValType) known() bool { return t.String() != fmt.Sprintf("ValType(%#x)", uint8(t)) }

var (
	contextType = reflect.TypeFor[context.Context]()
	callerType  = reflect.TypeFor[*Caller]()
	errorType   = reflect.TypeFor[error]()
	refType     = reflect.TypeFor[Ref]()
	v128Type    = reflect.TypeFor[Vec128]()

	stackFormType = reflect.TypeFor[func(context.Context, *Caller, []uint64) error]()
)

// typedHostFunc is fn, a Go function of t's parameters and results, as the
// stack form.
func typedHostFunc(t FuncType, fn any) (func(context.Context, *Caller, []uint64) error, error) {
	fv := reflect.ValueOf(fn)
	if fv.Kind() != reflect.Func || fv.IsNil() {
		return nil, fmt.Errorf("%T is not a function", fn)
	}
	ft := fv.Type()
	if ft.IsVariadic() {
		return nil, errors.New("fn is variadic")
	}
	in := 0
	var withCtx, withCaller bool
	if in < ft.NumIn() && ft.In(in) == contextType {
		withCtx = true
		in++
	}
	if in < ft.NumIn() && ft.In(in) == callerType {
		withCaller = true
		in++
	}
	if got := ft.NumIn() - in; got != len(t.Params) {
		return nil, fmt.Errorf("fn takes %d values, and the function type has %d parameters", got, len(t.Params))
	}
	for i, v := range t.Params {
		if err := fitsValType(ft.In(in+i), v); err != nil {
			return nil, fmt.Errorf("parameter %d: %w", i, err)
		}
	}
	nout := ft.NumOut()
	withErr := nout > 0 && ft.Out(nout-1) == errorType
	if withErr {
		nout--
	}
	if nout != len(t.Results) {
		return nil, fmt.Errorf("fn returns %d values, and the function type has %d results", nout, len(t.Results))
	}
	for i, v := range t.Results {
		if err := fitsValType(ft.Out(i), v); err != nil {
			return nil, fmt.Errorf("result %d: %w", i, err)
		}
	}
	params := make([]reflect.Type, len(t.Params))
	for i := range params {
		params[i] = ft.In(in + i)
	}
	return func(ctx context.Context, c *Caller, stack []uint64) error {
		args := make([]reflect.Value, 0, ft.NumIn())
		if withCtx {
			args = append(args, reflect.ValueOf(ctx))
		}
		if withCaller {
			args = append(args, reflect.ValueOf(c))
		}
		k := 0
		for i, v := range t.Params {
			x := reflect.New(params[i]).Elem()
			k += slotsToValue(x, v, stack[k:])
			args = append(args, x)
		}
		out := fv.Call(args)
		if withErr {
			if err := out[nout]; !err.IsNil() {
				return err.Interface().(error)
			}
		}
		k = 0
		for i, v := range t.Results {
			k += valueToSlots(out[i], v, stack[k:])
		}
		return nil
	}, nil
}

// fitsValType reports whether gt holds values of v.
func fitsValType(gt reflect.Type, v ValType) error {
	var ok bool
	var want string
	switch v {
	case I32:
		ok, want = gt.Kind() == reflect.Int32 || gt.Kind() == reflect.Uint32, "int32 or uint32"
	case I64:
		ok, want = gt.Kind() == reflect.Int64 || gt.Kind() == reflect.Uint64, "int64 or uint64"
	case F32:
		ok, want = gt.Kind() == reflect.Float32, "float32"
	case F64:
		ok, want = gt.Kind() == reflect.Float64, "float64"
	case V128:
		ok, want = gt == v128Type, "Vec128"
	default: // reference types
		ok, want = gt == refType, "Ref"
	}
	if !ok {
		return fmt.Errorf("%v is %v; %v needs %s", gt, gt.Kind(), v, want)
	}
	return nil
}

// slotsToValue sets x, of a Go type fitsValType accepted for v, from the
// slots at the start of s, and reports how many it read.
func slotsToValue(x reflect.Value, v ValType, s []uint64) int {
	switch v {
	case I32:
		if x.Kind() == reflect.Int32 {
			x.SetInt(int64(int32(s[0])))
		} else {
			x.SetUint(uint64(uint32(s[0])))
		}
	case I64:
		if x.Kind() == reflect.Int64 {
			x.SetInt(int64(s[0]))
		} else {
			x.SetUint(s[0])
		}
	case F32:
		x.SetFloat(float64(math.Float32frombits(uint32(s[0]))))
	case F64:
		x.SetFloat(math.Float64frombits(s[0]))
	case V128:
		x.Set(reflect.ValueOf(v128FromSlots(s[0], s[1])))
		return 2
	default:
		x.SetUint(s[0])
	}
	return 1
}

// valueToSlots writes x, a value slotsToValue reads for v, to the slots at
// the start of s, and reports how many it wrote.
func valueToSlots(x reflect.Value, v ValType, s []uint64) int {
	switch v {
	case I32:
		if x.Kind() == reflect.Int32 {
			s[0] = uint64(uint32(x.Int()))
		} else {
			s[0] = uint64(uint32(x.Uint()))
		}
	case I64:
		if x.Kind() == reflect.Int64 {
			s[0] = uint64(x.Int())
		} else {
			s[0] = x.Uint()
		}
	case F32:
		s[0] = uint64(math.Float32bits(float32(x.Float())))
	case F64:
		s[0] = math.Float64bits(x.Float())
	case V128:
		s[0], s[1] = x.Interface().(Vec128).slots()
		return 2
	default:
		s[0] = x.Uint()
	}
	return 1
}
