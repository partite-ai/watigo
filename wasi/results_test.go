package wasi

import "github.com/partite-ai/watigo/component"

// Tests check a result's err case as an error: these turn a
// component.Result back into (T..., error), nil if ok.

func res0[T any, E error](r component.Result[T, E]) error {
	if !r.IsErr {
		return nil
	}
	return r.Err
}

func res1[T any, E error](r component.Result[T, E]) (T, error) {
	return r.Ok, res0(r)
}

func res2[T, U any, E error](r component.Result[struct {
	F0 T
	F1 U
}, E]) (T, U, error) {
	return r.Ok.F0, r.Ok.F1, res0(r)
}

// okOf is r's ok value, and whether it's ok: for a result<T> without E.
func okOf[T, E any](r component.Result[T, E]) (T, bool) {
	return r.Ok, !r.IsErr
}

// trapOf runs f and returns what it panicked with, which traps a program.
func trapOf(f func()) (p any) {
	defer func() { p = recover() }()
	f()
	return nil
}
