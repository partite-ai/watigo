// Command component runs a component through Go bindings that cmd/witgen
// generated from its WIT (examples/plugin/wit/plugin.wit). It implements
// the interface the component imports, example:plugin/host, as a Go type,
// and calls the interface it exports, example:plugin/greeter, as Go
// methods.
//
//	go run ./examples/component
//
// examples/dynamic does the same without generated code.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/examples/plugin"
	"github.com/partite-ai/watigo/examples/plugin/bindings/example/plugin/greeter"
	"github.com/partite-ai/watigo/examples/plugin/bindings/example/plugin/host"
)

// pluginHost implements example:plugin/host: host.Impl, which witgen
// generated from
//
//	interface host {
//	  enum level { debug, info, warn }
//	  log: func(level: level, msg: string);
//	  setting: func(key: string) -> option<string>;
//	}
type pluginHost struct {
	settings map[string]string
}

func (h *pluginHost) Log(ctx context.Context, level host.Level, msg string) {
	fmt.Printf("  [%v] %s\n", level, msg)
}

func (h *pluginHost) Setting(ctx context.Context, key string) component.Option[string] {
	v, ok := h.settings[key]
	return component.Option[string]{Some: ok, Val: v}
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

	// A linker provides the component's imports. host.Define defines
	// example:plugin/host; its argument returns the implementation for a
	// store, here always the same one.
	linker := component.NewLinker(engine)
	defer linker.Close()
	h := &pluginHost{settings: map[string]string{"greeting": "Howdy"}}
	if err := host.Define(linker, func(*watigo.Store) host.Impl { return h }); err != nil {
		log.Fatal(err)
	}

	store := watigo.NewStore(engine)
	defer store.Close()
	inst, err := linker.Instantiate(ctx, store, c)
	if err != nil {
		log.Fatal(err)
	}

	// greeter.Bind finds and type-checks example:plugin/greeter's exports
	// in the instance.
	g, err := greeter.Bind(inst)
	if err != nil {
		log.Fatal(err)
	}

	// Calls take and return Go values. Each can fail, if the guest traps.
	for _, name := range []string{"Gopher", "Ferris"} {
		s, err := g.Greet(ctx, name)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(s)
	}

	// analyze returns result<stats, string>: Stats, or the string as a
	// component.Error[string].
	stats, err := g.Analyze(ctx, "the quick brown fox")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%d words, %d letters\n", stats.Words, stats.Letters)

	_, err = g.Analyze(ctx, "   ")
	if e, ok := errors.AsType[component.Error[string]](err); ok {
		fmt.Println("analyze failed:", e.Value)
	} else {
		log.Fatal("analyze: ", err)
	}

	// The instance keeps its state between calls.
	n, err := g.Greeted(ctx)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("greeted", n)
}
