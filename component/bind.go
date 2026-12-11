//go:build (arm64 || amd64) && (darwin || linux || windows)

package component

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/partite-ai/watigo/component/types"
)

// Binding Go functions to component functions by reflection. Generated code
// does the same work without reflection, for speed.

// slotCodec is one value's codec and where it sits on a tape.
type slotCodec struct {
	gt  reflect.Type
	off int
	enc encoder
	dec decoder
}

// resultCodecs maps a function's result, of type t (nil for none), to Go results
// outs: none, one Go value for the whole result, or one per element of a
// tuple. off is the result's first slot.
func resultCodecs(outs []reflect.Type, t *ctype, off int, decode bool) ([]slotCodec, error) {
	var parts []*ctype
	switch {
	case len(outs) == 0 && t == nil:
		return nil, nil
	case len(outs) == 1 && t != nil:
		parts = []*ctype{t}
	case len(outs) > 1 && t != nil && t.kind == kTuple && len(t.Members) == len(outs):
		for _, m := range t.Members {
			parts = append(parts, m.Type)
		}
	default:
		if t == nil {
			return nil, fmt.Errorf("%d Go results for no result", len(outs))
		}
		return nil, fmt.Errorf("%d Go results for result %v", len(outs), t)
	}
	cs := make([]slotCodec, len(parts))
	for i, pt := range parts {
		c := slotCodec{gt: outs[i], off: off}
		var err error
		if decode {
			c.dec, err = newDecoder(outs[i], pt)
		} else {
			c.enc, err = newEncoder(outs[i], pt)
		}
		if err != nil {
			return nil, fmt.Errorf("result %d: %w", i, err)
		}
		cs[i] = c
		off += pt.slots
	}
	return cs, nil
}

func outTypes(ft reflect.Type) []reflect.Type {
	outs := make([]reflect.Type, ft.NumOut())
	for i := range outs {
		outs[i] = ft.Out(i)
	}
	return outs
}

// ---------------------------------------------------------------------------
// Calling exports.

// Bind binds export name of interface iface (the root if empty) to a Go
// function of type F:
//
//	func(context.Context, *Instance, P1, ..., Pn) (R1, ..., Rm, error)
//
// The call runs under the context (see watigo.Store).
//
// Parameters and results follow the mapping rules. The results are the
// function's result, or the elements of a tuple result. For a result<T, E>,
// they are T's, and the error is the err case: Error[E'], where E' is E's
// default Go type (Error[any] for lists and tuples). The error is also any
// failure of the call: a trap, a closed store, or a handle that can't be
// passed.
//
// F may also be func(context.Context, *Instance, ...any) (any, error): the arguments are
// encoded by their dynamic types, and the result decoded to its default Go
// type (nil for no result).
//
// F is checked against the function's type here, once. The bound function
// works with every instance of pre.
func Bind[F any](pre *InstancePre, iface, name string) (F, error) {
	var zero F
	ft := reflect.TypeFor[F]()
	x, err := pre.Func(iface, name)
	if err != nil {
		return zero, err
	}
	call, err := bindExport(ft, x)
	if err != nil {
		return zero, fmt.Errorf("component: Bind %s: %w", qualified(iface, name), err)
	}
	return reflect.MakeFunc(ft, call).Interface().(F), nil
}

func bindExport(ft reflect.Type, x *FuncIndex) (func([]reflect.Value) []reflect.Value, error) {
	ty := x.ty
	if ft.Kind() != reflect.Func {
		return nil, fmt.Errorf("%v is not a function", ft)
	}
	// func(context.Context, *Instance, ...any) (any, error): any arguments,
	// by their dynamic types.
	variadic := ft.IsVariadic()
	if variadic && (ft.NumIn() != 3 || ft.In(2) != anysType) {
		return nil, fmt.Errorf("%v: a variadic function's parameters must be ...any", ft)
	}
	if ft.NumIn() < 2 || ft.In(0) != contextType || ft.In(1) != instanceType || !variadic && ft.NumIn() != 2+len(ty.Params) {
		return nil, fmt.Errorf("%v: want context.Context, *Instance and %d parameters, for %v", ft, len(ty.Params), ty)
	}
	if ft.NumOut() == 0 || ft.Out(ft.NumOut()-1) != errorType {
		return nil, fmt.Errorf("%v: the last result must be error", ft)
	}
	params := make([]slotCodec, len(ty.Params))
	off := 0
	for i, p := range ty.Params {
		gt := anyType
		if !variadic {
			gt = ft.In(2 + i)
		}
		enc, err := newEncoder(gt, p.Type)
		if err != nil {
			return nil, fmt.Errorf("parameter %s: %w", p.Name, err)
		}
		params[i] = slotCodec{gt: gt, off: off, enc: enc}
		off += p.Type.slots
	}
	outs := outTypes(ft)
	outs = outs[:len(outs)-1]
	var rt *ctype
	if len(ty.Results) > 0 {
		rt = ty.Results[0]
	}
	// An any result for no result is nil.
	noResult := rt == nil && len(outs) == 1 && outs[0] == anyType
	if noResult {
		outs = nil
	}
	var results []slotCodec
	var errDec decoder
	var errType reflect.Type
	var err error
	if rt != nil && rt.kind == kResult {
		if results, err = resultCodecs(outs, rt.Ok, 1, true); err != nil {
			return nil, err
		}
		errType = errorTypes[reflect.TypeFor[struct{}]()]
		if rt.Err != nil {
			var ok bool
			if errType, ok = errorTypes[defaultType(rt.Err)]; !ok {
				errType = reflect.TypeFor[Error[any]]()
			}
			if errDec, err = newDecoder(errType.Field(0).Type, rt.Err); err != nil {
				return nil, err
			}
		}
	} else if results, err = resultCodecs(outs, rt, 0, true); err != nil {
		return nil, err
	}
	isResult := rt != nil && rt.kind == kResult

	nout := ft.NumOut() - 1
	fail := func(err error) []reflect.Value {
		ret := make([]reflect.Value, nout+1)
		for i := range nout {
			ret[i] = reflect.Zero(ft.Out(i))
		}
		ret[nout] = reflect.ValueOf(&err).Elem()
		return ret
	}
	return func(args []reflect.Value) []reflect.Value {
		ctx, _ := args[0].Interface().(context.Context)
		inst := (*Instance)(args[1].UnsafePointer())
		if inst == nil {
			return fail(errors.New("component: nil instance"))
		}
		f := inst.funcAt(x)
		c, err := f.Begin()
		if err != nil {
			return fail(err)
		}
		es := &c.es
		*es = encState{store: inst.store, frame: c}
		if variadic {
			vs := args[2]
			if vs.Len() != len(params) {
				return fail(fmt.Errorf("component: %d arguments for %v", vs.Len(), ty))
			}
			args = make([]reflect.Value, 2+len(params))
			for i := range params {
				args[2+i] = vs.Index(i)
			}
		}
		for i, p := range params {
			if err := p.enc(es, args[2+i], c.params[p.off:]); err != nil {
				c.endCall() // the call won't run: give back what's lent or moved
				return fail(fmt.Errorf("component: argument %s: %w", ty.Params[i].Name, err))
			}
		}
		if err := c.Call(ctx); err != nil {
			return fail(err)
		}
		ds := &c.ds
		*ds = decState{store: inst.store, own: c, inst: inst}
		if isResult && c.results[0] != 0 {
			ev := reflect.New(errType).Elem()
			if errDec != nil {
				if err := errDec(ds, c.results[1:], ev.Field(0)); err != nil {
					return fail(err)
				}
			}
			return fail(ev.Interface().(error))
		}
		ret := make([]reflect.Value, nout+1)
		if noResult {
			ret[0] = reflect.Zero(anyType)
		}
		for i, r := range results {
			v := reflect.New(r.gt).Elem()
			if err := r.dec(ds, c.results[r.off:], v); err != nil {
				return fail(err)
			}
			ret[i] = v
		}
		ret[nout] = reflect.Zero(errorType)
		return ret
	}, nil
}

// ---------------------------------------------------------------------------
// Implementing imports.

// definedFunc is a host function defined with Define.
type definedFunc struct {
	fn       reflect.Value
	ctx      bool // fn takes the call's context.Context first
	store    bool // fn takes the calling *Store (after the context, if any)
	variadic bool // fn takes ...any
	noResult bool // fn returns an any for no result
	params   []slotCodec
	results  []slotCodec // the result's, or its tuple's elements'
	hasErr   bool        // fn returns an error last
	result   *ctype      // the function's result, nil for none
}

// Define defines function name of instance iface (the root if empty), of
// type t, as fn:
//
//	func([context.Context,] [*watigo.Store,] P1, ..., Pn) (R1, ..., Rm[, error])
//
// The context is the one the call into the guest was made with.
//
// Parameters and results follow the mapping rules; the results are the
// function's result, or the elements of a tuple result. A result is a
// Result, with struct{} for a missing case's value, and a bare result is a
// bool, true for ok:
//
//	result<T, E>  Result[T, E]
//	result<T>     Result[T, struct{}]
//	result<_, E>  Result[struct{}, E]
//	result        bool
//
// A panic traps the guest, as does a non-nil error; the call into the
// guest returns a *Trap holding the panic, or the error.
//
// fn may also take ...any after the context and store, if any, for all of
// the function's parameters, decoded to their default Go types. It may
// return an any for the result (nil for none), a Result[any, any] for a
// result, and an error.
//
// fn is checked against t here, once. As with DefineFunc, pre-instantiation
// fails if a component imports the function with a different type.
func Define(l *Linker, iface, name string, t *types.Func, fn any) error {
	fv := reflect.ValueOf(fn)
	if fv.Kind() != reflect.Func {
		return fmt.Errorf("component: Define %s: %T is not a function", qualified(iface, name), fn)
	}
	if ft := fv.Type(); ft.IsVariadic() && ft.In(ft.NumIn()-1) != anysType {
		return fmt.Errorf("component: Define %s: a variadic function's parameters must be ...any", qualified(iface, name))
	}
	ty, err := lowerFunc(t)
	if err != nil {
		return fmt.Errorf("component: Define %s: %w", qualified(iface, name), err)
	}
	d := &definedFunc{fn: fv}
	if err := d.resolve(ty); err != nil {
		return fmt.Errorf("component: Define %s: %w", qualified(iface, name), err)
	}
	return l.defineFunc(iface, name, string(ty.descriptor()), &componentHost{fn: d.call, nresults: ty.resultSlots()})
}

// resolve checks d's function against ty, and makes its codecs.
func (d *definedFunc) resolve(ty *funcType) error {
	ft := d.fn.Type()
	in := 0
	if ft.NumIn() > in && ft.In(in) == contextType {
		d.ctx, in = true, in+1
	}
	if ft.NumIn() > in && ft.In(in) == storeType {
		d.store, in = true, in+1
	}
	d.variadic = ft.IsVariadic()
	if d.variadic && ft.NumIn()-in != 1 {
		return fmt.Errorf("%v: a variadic function's parameters must be ...any", ft)
	}
	if !d.variadic && ft.NumIn()-in != len(ty.Params) {
		return fmt.Errorf("%v has %d parameters, the import %v has %d", ft, ft.NumIn()-in, ty, len(ty.Params))
	}
	off := 0
	for i, p := range ty.Params {
		gt := anyType
		if !d.variadic {
			gt = ft.In(in + i)
		}
		dec, err := newDecoder(gt, p.Type)
		if err != nil {
			return fmt.Errorf("parameter %s: %w", p.Name, err)
		}
		d.params = append(d.params, slotCodec{gt: gt, off: off, dec: dec})
		off += p.Type.slots
	}
	outs := outTypes(ft)
	if n := len(outs); n > 0 && outs[n-1] == errorType {
		d.hasErr, outs = true, outs[:n-1]
	}
	if len(ty.Results) > 0 {
		d.result = ty.Results[0]
	}
	if d.result == nil && len(outs) == 1 && outs[0] == anyType {
		d.noResult, outs = true, nil
	}
	if r := d.result; r != nil && r.kind == kResult && r.Ok == nil && r.Err == nil && len(outs) == 1 && outs[0].Kind() == reflect.Bool {
		d.results = []slotCodec{{gt: outs[0], enc: encodeOK}}
		return nil
	}
	var err error
	d.results, err = resultCodecs(outs, d.result, 0, false)
	if err != nil && d.result != nil && d.result.kind == kResult {
		return fmt.Errorf("%w (a result<T, E> is a component.Result[T, E], with struct{} for a missing case's value)", err)
	}
	return err
}

// encodeOK encodes a bare result from a bool, true for ok.
func encodeOK(_ *encState, v reflect.Value, dst []uint64) error {
	dst[0] = 0
	if !v.Bool() {
		dst[0] = 1
	}
	return nil
}

// call runs the function for a host call.
func (d *definedFunc) call(ctx context.Context, hc *HostCall) error {
	in := 0
	args := make([]reflect.Value, 2+len(d.params))
	if d.ctx {
		args[in] = reflect.ValueOf(ctx)
		in++
	}
	if d.store {
		args[in] = reflect.ValueOf(hc.store.pub)
		in++
	}
	args = args[:in+len(d.params)]
	ds := &hc.ds
	*ds = decState{store: hc.store, hc: hc}
	for i, p := range d.params {
		v := reflect.New(p.gt).Elem()
		if err := p.dec(ds, hc.params[p.off:], v); err != nil {
			return err
		}
		args[in+i] = v
	}
	var outs []reflect.Value
	if d.variadic {
		vs := reflect.MakeSlice(anysType, len(d.params), len(d.params))
		for i := range d.params {
			vs.Index(i).Set(args[in+i])
		}
		outs = d.fn.CallSlice(append(args[:in], vs))
	} else {
		outs = d.fn.Call(args)
	}
	if d.noResult {
		outs = outs[1:]
	}
	var err error
	if d.hasErr {
		if e := outs[len(outs)-1]; !e.IsNil() {
			err = e.Interface().(error)
		}
		outs = outs[:len(outs)-1]
	}
	if err != nil {
		return err // traps
	}
	es := &hc.es
	*es = encState{store: hc.store, hc: hc}
	for i, r := range d.results {
		if err := r.enc(es, outs[i], hc.results[r.off:]); err != nil {
			return fmt.Errorf("component: result %d: %w", i, err)
		}
	}
	return nil
}
