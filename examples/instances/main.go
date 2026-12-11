// Command instances compiles a component once, then runs a fresh instance
// of it for each of several requests, concurrently: the way to serve
// requests with a component.
//
//	go run ./examples/instances
//
// Compiling and linking happen once: component.Compile, then
// Linker.InstantiatePre, which resolves and type-checks the imports. Each
// request then gets its own store and instance, which are cheap to make
// and keep requests apart: an instance has its own memory and state, and a
// store is used by one goroutine at a time. The engine, component and
// InstancePre are safe for concurrent use.
package main

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/examples/plugin"
	"github.com/partite-ai/watigo/examples/plugin/bindings/example/plugin/greeter"
	"github.com/partite-ai/watigo/examples/plugin/bindings/example/plugin/host"
)

// request is one request's state, and its implementation of
// example:plugin/host: its own greeting, and its own log.
// requests is each store's request: the one it was made for.
var requests = watigo.NewLocal[request](nil)

type request struct {
	greeting string
	names    []string
	log      strings.Builder
}

func (r *request) Log(ctx context.Context, level host.Level, msg string) {
	fmt.Fprintf(&r.log, "  [%v] %s\n", level, msg)
}

func (r *request) Setting(ctx context.Context, key string) component.Option[string] {
	if key == "greeting" {
		return component.Some(r.greeting)
	}
	return component.None[string]()
}

func main() {
	engine, err := watigo.NewEngine()
	if err != nil {
		log.Fatal(err)
	}

	// Once: compile, link and look up the exports.
	c, err := component.Compile(engine, plugin.Wasm)
	if err != nil {
		log.Fatal(err)
	}
	defer c.Close()
	linker := component.NewLinker(engine)
	defer linker.Close()
	// The host implementation for a store is the request the store was
	// made for.
	if err := host.Define(linker, requests.Get); err != nil {
		log.Fatal(err)
	}
	pre, err := linker.InstantiatePre(c)
	if err != nil {
		log.Fatal(err)
	}
	defer pre.Close()
	greeterPre, err := greeter.NewPre(pre)
	if err != nil {
		log.Fatal(err)
	}
	srv := &server{engine: engine, pre: pre, greeter: greeterPre}

	requests := []*request{
		{greeting: "Hello", names: []string{"Ada"}},
		{greeting: "Bonjour", names: []string{"Claude", "Simone"}},
		{greeting: "Hola", names: []string{"Frida", "Pablo", "Rosalía"}},
		{greeting: "Hallo", names: []string{"Grete", "Max", "Emmy", "Kurt"}},
	}
	var wg sync.WaitGroup
	for _, r := range requests {
		wg.Go(func() {
			if err := srv.serve(context.Background(), r); err != nil {
				log.Fatal(err)
			}
		})
	}
	wg.Wait()

	for i, r := range requests {
		fmt.Printf("request %d:\n%s", i, r.log.String())
	}
}

// server is what all requests share, made once.
type server struct {
	engine  *watigo.Engine
	pre     *component.InstancePre
	greeter *greeter.Pre // greeter's exports, looked up once
}

// serve handles one request, in a store and an instance of its own.
func (s *server) serve(ctx context.Context, r *request) error {
	store := watigo.NewStore(s.engine, watigo.WithLocal(requests, r))
	defer store.Close() // frees the instance, its memory and all
	inst, err := s.pre.Instantiate(ctx, store)
	if err != nil {
		return err
	}
	g := s.greeter.Bind(inst)

	for _, name := range r.names {
		msg, err := g.Greet(ctx, name)
		if err != nil {
			return err
		}
		fmt.Fprintf(&r.log, "  %s\n", msg)
	}
	// Each instance counts only its own greetings.
	n, err := g.Greeted(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(&r.log, "  greeted %d\n", n)
	return nil
}
