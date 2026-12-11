// Command dynamic runs the same component as examples/component, without
// generated code: it implements the imports with plain Go functions of
// given WIT types (component.Define), and binds the exports to Go function
// types (component.Bind), whose WIT types come from the component. Values
// map between WIT and Go by the same rules as in generated code, checked
// once, when a function is bound or defined.
//
//	go run ./examples/dynamic
package main

import (
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/component/types"
	"github.com/partite-ai/watigo/examples/plugin"
)

const (
	hostIface    = "example:plugin/host"
	greeterIface = "example:plugin/greeter"
)

// Stats is greeter's record stats { words: u32, letters: u32 }: a struct
// whose fields match the record's by name.
type Stats struct {
	Words   uint32
	Letters uint32
}

func main() {
	ctx := context.Background()
	engine, err := watigo.NewEngine()
	if err != nil {
		log.Fatal(err)
	}
	c, err := component.Compile(engine, plugin.Wasm)
	if err != nil {
		log.Fatal(err)
	}
	defer c.Close()

	// Define each imported function as a Go function, with its WIT type. An
	// enum may be a string (its case's name) or an integer (its index);
	// option<T> is component.Option[T].
	linker := component.NewLinker(engine)
	defer linker.Close()
	settings := map[string]string{"greeting": "Hi"}
	logType := &types.Func{Params: []types.Param{
		{Name: "level", Type: types.Enum{Name: "level", Cases: []string{"debug", "info", "warn"}}},
		{Name: "msg", Type: types.String},
	}}
	if err := component.Define(linker, hostIface, "log", logType, func(level, msg string) {
		fmt.Printf("  [%s] %s\n", level, msg)
	}); err != nil {
		log.Fatal(err)
	}
	settingType := &types.Func{
		Params: []types.Param{{Name: "key", Type: types.String}},
		Result: types.Option{Elem: types.String},
	}
	if err := component.Define(linker, hostIface, "setting", settingType, func(key string) component.Option[string] {
		v, ok := settings[key]
		return component.Option[string]{Some: ok, Val: v}
	}); err != nil {
		log.Fatal(err)
	}

	// Pre-instantiation resolves the imports, and checks their types against
	// the definitions', once for any number of instances.
	pre, err := linker.InstantiatePre(c)
	if err != nil {
		log.Fatal(err)
	}
	defer pre.Close()

	// A component describes its exports' types.
	x, err := pre.Func(greeterIface, "analyze")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("analyze:", x.Type())

	// Bind an export to a Go function type: the instance, then the
	// parameters; the results, then an error. A result<T, E> is T and an
	// error: E as a component.Error[E].
	greet, err := component.Bind[func(context.Context, *component.Instance, string) (string, error)](pre, greeterIface, "greet")
	if err != nil {
		log.Fatal(err)
	}
	analyze, err := component.Bind[func(context.Context, *component.Instance, string) (Stats, error)](pre, greeterIface, "analyze")
	if err != nil {
		log.Fatal(err)
	}
	// A mismatched type is an error here, not at the call.
	if _, err := component.Bind[func(context.Context, *component.Instance, int) (string, error)](pre, greeterIface, "greet"); err != nil {
		fmt.Println("bad binding:", err)
	}

	store := watigo.NewStore(engine)
	defer store.Close()
	inst, err := pre.Instantiate(ctx, store)
	if err != nil {
		log.Fatal(err)
	}

	s, err := greet(ctx, inst, "Gopher")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(s)
	stats, err := analyze(ctx, inst, "jumps over the lazy dog")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%d words, %d letters\n", stats.Words, stats.Letters)
	_, err = analyze(ctx, inst, "")
	if e, ok := errors.AsType[component.Error[string]](err); ok {
		fmt.Println("analyze failed:", e.Value)
	} else {
		log.Fatal("analyze: ", err)
	}

	// For types known only at run time, ...any takes arguments of any Go
	// type that maps, and the result decodes to a default Go type: a
	// record to a map[string]any.
	anyAnalyze, err := component.Bind[func(context.Context, *component.Instance, ...any) (any, error)](pre, greeterIface, "analyze")
	if err != nil {
		log.Fatal(err)
	}
	v, err := anyAnalyze(ctx, inst, "pack my box")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%T %v\n", v, v)
}
