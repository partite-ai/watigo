//go:build (arm64 || amd64) && (darwin || linux || windows)

package component_test

// Bindings for the test guest (internal/testdata/guest.wasm, from
// tools/testcomp/wit/guest.wit), written by hand in the shape cmd/witgen
// emits: Go types for the WIT types, a typed wrapper for the exported
// interface, and a function that defines the imported interface from a Go
// implementation. They read and write values with the cursor API; no
// reflection is involved.

import (
	"context"
	"errors"
	"fmt"

	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/component/types"
)

// watigo:test/host

type corePoint struct{ X, Y int32 }

var coreTypePoint = types.Record{Name: "point", Fields: []types.Field{{Name: "x", Type: types.S32}, {Name: "y", Type: types.S32}}}

type coreHost interface {
	Log(ctx context.Context, msg string)
	Scale(ctx context.Context, p corePoint, k int32) corePoint
	AddOne(ctx context.Context, x uint32) uint32
}

var (
	coreTypeHostLog    = &types.Func{Params: []types.Param{{Name: "msg", Type: types.String}}}
	coreTypeHostScale  = &types.Func{Params: []types.Param{{Name: "p", Type: coreTypePoint}, {Name: "k", Type: types.S32}}, Result: coreTypePoint}
	coreTypeHostAddOne = &types.Func{Params: []types.Param{{Name: "x", Type: types.U32}}, Result: types.U32}
)

func coreDefineHost(l *component.Linker, impl coreHost) error {
	const iface = "watigo:test/host"
	if err := l.DefineFunc(iface, "log", coreTypeHostLog, func(ctx context.Context, h *component.HostCall) error {
		r := h.Args()
		impl.Log(ctx, r.String())
		return nil
	}); err != nil {
		return err
	}
	if err := l.DefineFunc(iface, "scale", coreTypeHostScale, func(ctx context.Context, h *component.HostCall) error {
		r := h.Args()
		p := corePoint{X: r.S32(), Y: r.S32()}
		k := r.S32()
		res := impl.Scale(ctx, p, k)
		w := h.Results()
		w.S32(res.X)
		w.S32(res.Y)
		return nil
	}); err != nil {
		return err
	}
	return l.DefineFunc(iface, "add-one", coreTypeHostAddOne, func(ctx context.Context, h *component.HostCall) error {
		r, w := h.Args(), h.Results()
		w.U32(impl.AddOne(ctx, r.U32()))
		return nil
	})
}

// watigo:test/api

type coreColor uint8

const (
	coreColorRed coreColor = iota
	coreColorGreen
	coreColorBlue
)

// coreShape is variant shape { circle(f64), square(f64), none }: a sealed
// interface with one struct per case, registered so Bind and Define accept
// it too.
type coreShape interface{ isCoreShape() }

type (
	coreShapeCircle struct{ Value float64 }
	coreShapeSquare struct{ Value float64 }
	coreShapeNone   struct{}
)

func (coreShapeCircle) isCoreShape() {}
func (coreShapeSquare) isCoreShape() {}
func (coreShapeNone) isCoreShape()   {}

func init() {
	component.RegisterVariant[coreShape](coreShapeCircle{}, coreShapeSquare{}, coreShapeNone{})
}

type corePerms uint8

const (
	corePermsRead corePerms = 1 << iota
	corePermsWrite
	corePermsExec
)

var (
	coreTypeColor = types.Enum{Name: "color", Cases: []string{"red", "green", "blue"}}
	coreTypeShape = types.Variant{Name: "shape", Cases: []types.Case{{Name: "circle", Type: types.F64}, {Name: "square", Type: types.F64}, {Name: "none"}}}
	coreTypePerms = types.Flags{Name: "perms", Flags: []string{"read", "write", "exec"}}

	coreTypeAPIAdd        = &types.Func{Params: []types.Param{{Name: "a", Type: types.U32}, {Name: "b", Type: types.U32}}, Result: types.U32}
	coreTypeAPIGreet      = &types.Func{Params: []types.Param{{Name: "name", Type: types.String}}, Result: types.String}
	coreTypeAPISum        = &types.Func{Params: []types.Param{{Name: "xs", Type: types.List{Elem: types.U32}}}, Result: types.U64}
	coreTypeAPIEchoBytes  = &types.Func{Params: []types.Param{{Name: "b", Type: types.List{Elem: types.U8}}}, Result: types.List{Elem: types.U8}}
	coreTypeAPICallAddOne = &types.Func{Params: []types.Param{{Name: "n", Type: types.U32}}, Result: types.U32}
	coreTypeAPICallLog    = &types.Func{Params: []types.Param{{Name: "msg", Type: types.String}, {Name: "n", Type: types.U32}}}
	coreTypeAPITransform  = &types.Func{Params: []types.Param{{Name: "p", Type: coreTypePoint}, {Name: "k", Type: types.S32}}, Result: coreTypePoint}
	coreTypeAPIDescribe   = &types.Func{
		Params: []types.Param{
			{Name: "c", Type: coreTypeColor}, {Name: "s", Type: coreTypeShape},
			{Name: "p", Type: coreTypePerms}, {Name: "o", Type: types.Option{Elem: types.String}},
		},
		Result: types.Result{Ok: types.String, Err: types.U32},
	}

	// Layouts, made once at init.
	coreLayoutShape     = component.LayoutOf(coreTypeShape)
	coreLayoutOptString = component.LayoutOf(types.Option{Elem: types.String})
	coreLayoutDescribe  = component.LayoutOf(coreTypeAPIDescribe.Result)
)

type coreAPI struct {
	add, greet, sum, echoBytes, callAddOne, callLog, transform, describe *component.Func
}

// coreAPIFuncs lists the functions of watigo:test/api, for the two ways of
// binding them.
func coreAPIFuncs[T any](a *[8]*T) []struct {
	dst  **T
	name string
	ty   *types.Func
} {
	return []struct {
		dst  **T
		name string
		ty   *types.Func
	}{
		{&a[0], "add", coreTypeAPIAdd},
		{&a[1], "greet", coreTypeAPIGreet},
		{&a[2], "sum", coreTypeAPISum},
		{&a[3], "echo-bytes", coreTypeAPIEchoBytes},
		{&a[4], "call-add-one", coreTypeAPICallAddOne},
		{&a[5], "call-log", coreTypeAPICallLog},
		{&a[6], "transform", coreTypeAPITransform},
		{&a[7], "describe", coreTypeAPIDescribe},
	}
}

// coreBindAPI looks up and type-checks the functions of one instance.
func coreBindAPI(inst *component.Instance) (*coreAPI, error) {
	const iface = "watigo:test/api"
	var fs [8]*component.Func
	for _, b := range coreAPIFuncs(&fs) {
		f, err := inst.Func(iface, b.name)
		if err != nil {
			return nil, err
		}
		if err := f.Check(b.ty); err != nil {
			return nil, fmt.Errorf("%s#%s: %w", iface, b.name, err)
		}
		*b.dst = f
	}
	return &coreAPI{fs[0], fs[1], fs[2], fs[3], fs[4], fs[5], fs[6], fs[7]}, nil
}

func (a *coreAPI) Add(ctx context.Context, x, y uint32) (uint32, error) {
	c, err := a.add.Begin()
	if err != nil {
		return 0, err
	}
	w := c.Args()
	w.U32(x)
	w.U32(y)
	if err := c.Call(context.Background()); err != nil {
		return 0, err
	}
	r := c.Results()
	return r.U32(), nil
}

func (a *coreAPI) Greet(ctx context.Context, name string) (string, error) {
	c, err := a.greet.Begin()
	if err != nil {
		return "", err
	}
	w := c.Args()
	w.String(name)
	if err := c.Call(context.Background()); err != nil {
		return "", err
	}
	r := c.Results()
	return r.String(), nil
}

func (a *coreAPI) Sum(ctx context.Context, xs []uint32) (uint64, error) {
	c, err := a.sum.Begin()
	if err != nil {
		return 0, err
	}
	w := c.Args()
	component.PutSlice(&w, xs)
	if err := c.Call(context.Background()); err != nil {
		return 0, err
	}
	r := c.Results()
	return r.U64(), nil
}

func (a *coreAPI) EchoBytes(ctx context.Context, b []byte) ([]byte, error) {
	c, err := a.echoBytes.Begin()
	if err != nil {
		return nil, err
	}
	w := c.Args()
	component.PutSlice(&w, b)
	if err := c.Call(context.Background()); err != nil {
		return nil, err
	}
	r := c.Results()
	return component.Slice[byte](&r), nil
}

func (a *coreAPI) CallAddOne(ctx context.Context, n uint32) (uint32, error) {
	c, err := a.callAddOne.Begin()
	if err != nil {
		return 0, err
	}
	w := c.Args()
	w.U32(n)
	if err := c.Call(context.Background()); err != nil {
		return 0, err
	}
	r := c.Results()
	return r.U32(), nil
}

func (a *coreAPI) CallLog(ctx context.Context, msg string, n uint32) error {
	c, err := a.callLog.Begin()
	if err != nil {
		return err
	}
	w := c.Args()
	w.String(msg)
	w.U32(n)
	return c.Call(context.Background())
}

func (a *coreAPI) Transform(ctx context.Context, p corePoint, k int32) (corePoint, error) {
	c, err := a.transform.Begin()
	if err != nil {
		return corePoint{}, err
	}
	w := c.Args()
	w.S32(p.X)
	w.S32(p.Y)
	w.S32(k)
	if err := c.Call(context.Background()); err != nil {
		return corePoint{}, err
	}
	r := c.Results()
	return corePoint{X: r.S32(), Y: r.S32()}, nil
}

// Describe returns the err case of its result<string, u32> as a
// component.Error[uint32], as generated code does.
func (a *coreAPI) Describe(ctx context.Context, col coreColor, s coreShape, p corePerms, o component.Option[string]) (string, error) {
	c, err := a.describe.Begin()
	if err != nil {
		return "", err
	}
	w := c.Args()
	w.U32(uint32(col))
	switch s := s.(type) {
	case coreShapeCircle:
		w.Case(coreLayoutShape, 0)
		w.F64(s.Value)
		w.EndCase(coreLayoutShape, 0)
	case coreShapeSquare:
		w.Case(coreLayoutShape, 1)
		w.F64(s.Value)
		w.EndCase(coreLayoutShape, 1)
	case coreShapeNone:
		w.Case(coreLayoutShape, 2)
		w.EndCase(coreLayoutShape, 2)
	default:
		w.Fail(errors.New("nil or unknown shape"))
	}
	w.U64(uint64(p))
	if o.Some {
		w.Case(coreLayoutOptString, 1)
		w.String(o.Val)
		w.EndCase(coreLayoutOptString, 1)
	} else {
		w.Case(coreLayoutOptString, 0)
		w.EndCase(coreLayoutOptString, 0)
	}
	if err := c.Call(context.Background()); err != nil {
		return "", err
	}
	r := c.Results()
	if tag := r.Case(coreLayoutDescribe); tag == 1 {
		e := r.U32()
		r.EndCase(coreLayoutDescribe, tag)
		return "", component.Error[uint32]{Value: e}
	}
	v := r.String()
	r.EndCase(coreLayoutDescribe, 0)
	return v, nil
}

// coreAPIPre is watigo:test/api looked up and type-checked once, for every
// instance of an InstancePre: the two-stage shape generated bindings use.
type coreAPIPre struct {
	add, greet, sum, echoBytes, callAddOne, callLog, transform, describe *component.FuncIndex
}

func newCoreAPIPre(pre *component.InstancePre) (*coreAPIPre, error) {
	const iface = "watigo:test/api"
	var xs [8]*component.FuncIndex
	for _, b := range coreAPIFuncs(&xs) {
		x, err := pre.Func(iface, b.name)
		if err != nil {
			return nil, err
		}
		if err := x.Check(b.ty); err != nil {
			return nil, fmt.Errorf("%s#%s: %w", iface, b.name, err)
		}
		*b.dst = x
	}
	return &coreAPIPre{xs[0], xs[1], xs[2], xs[3], xs[4], xs[5], xs[6], xs[7]}, nil
}

// Bind binds the functions of one instance: no lookups, no type checks.
func (p *coreAPIPre) Bind(inst *component.Instance) *coreAPI {
	return &coreAPI{
		add: inst.FuncAt(p.add), greet: inst.FuncAt(p.greet), sum: inst.FuncAt(p.sum),
		echoBytes: inst.FuncAt(p.echoBytes), callAddOne: inst.FuncAt(p.callAddOne),
		callLog: inst.FuncAt(p.callLog), transform: inst.FuncAt(p.transform),
		describe: inst.FuncAt(p.describe),
	}
}
