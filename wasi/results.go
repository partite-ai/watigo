package wasi

import (
	"errors"

	"github.com/partite-ai/watigo/component"
)

// A Go implementation returns a result<T, E> as a component.Result. The
// code here works with errors, which these turn into E's values.

// errOf is err as a result's error type E: the zero E for nil. An error
// that isn't an E is a bug here, so it traps: errOf panics with it.
func errOf[E error](err error) E {
	var e E
	if err != nil && !errors.As(err, &e) {
		panic(err)
	}
	return e
}

// errCase is err as a result<_, E>: ok if err is nil, and otherwise its E
// (see errOf).
func errCase[E error](err error) component.Result[struct{}, E] {
	if err == nil {
		return emptyOK[E]()
	}
	return component.ResultError[struct{}](errOf[E](err))
}

// emptyOK is a result<_, E>'s ok case.
func emptyOK[E any]() component.Result[struct{}, E] { return component.Result[struct{}, E]{} }

// resultOf is a result<T, E>: v, or e if not ok.
func resultOf[T, E any](v T, e E, ok bool) component.Result[T, E] {
	return component.Result[T, E]{IsErr: !ok, Ok: v, Err: e}
}
