// Command core runs a core wasm module (shout.wat): it calls the module's
// exports, passes it a string through its memory, implements the function
// it imports, and handles a trap.
//
//	go run ./examples/core
//
// Core modules are wasm's low level: functions take and return numbers.
// Components (package component, and the other examples) add strings,
// records and the rest, and are the main way to use watigo.
package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log"

	"github.com/partite-ai/watigo"
)

//go:generate wasm-tools parse shout.wat -o shout.wasm

//go:embed shout.wasm
var wasm []byte

func main() {
	ctx := context.Background()
	// An engine is a configuration: share one among everything that uses it.
	engine, err := watigo.NewEngine()
	if err != nil {
		log.Fatal(err)
	}
	module, err := engine.CompileModule(wasm)
	if err != nil {
		log.Fatal(err)
	}
	defer module.Close()

	// A store holds instances and their state, and is used by one goroutine
	// at a time.
	store := watigo.NewStore(engine)
	defer store.Close()

	// The module imports one function, env.log(ptr, len i32), to log a
	// string in its memory. A linker gives a module its imports by name.
	// A host function has a wasm type, and a Go function checked against
	// it once, here: an i32 is an int32 or a uint32.
	var memory *watigo.Memory // set once the module is instantiated
	linker := watigo.NewLinker()
	logType := watigo.FuncType{Params: []watigo.ValType{watigo.I32, watigo.I32}}
	if err := linker.DefineFunc("env", "log", logType, func(ptr, n uint32) {
		fmt.Printf("guest logs %q\n", memory.Data()[ptr:ptr+n])
	}); err != nil {
		log.Fatal(err)
	}

	inst, err := linker.Instantiate(ctx, store, module)
	if err != nil {
		log.Fatal(err)
	}
	if memory, err = inst.Memory("memory"); err != nil {
		log.Fatal(err)
	}

	// Look up exports once, and call them any number of times. A call
	// takes its arguments in a stack, as a host function does, and leaves
	// its results there: reusing the stack, calls allocate nothing.
	fib, err := inst.Func("fib")
	if err != nil {
		log.Fatal(err)
	}
	var stack [2]uint64
	for _, n := range []int64{10, 50, 90} {
		stack[0] = uint64(n)
		if err := fib.Call(ctx, stack[:]); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("fib(%d) = %d\n", n, int64(stack[0]))
	}

	// Strings and bytes go through the module's memory: allocate room in
	// it, copy the string in, and pass a pointer and a length.
	alloc, err := inst.Func("alloc")
	if err != nil {
		log.Fatal(err)
	}
	shout, err := inst.Func("shout")
	if err != nil {
		log.Fatal(err)
	}
	msg := "hello from go"
	stack[0] = uint64(len(msg))
	if err := alloc.Call(ctx, stack[:]); err != nil {
		log.Fatal(err)
	}
	ptr := uint32(stack[0])
	copy(memory.Data()[ptr:], msg)
	stack = [2]uint64{uint64(ptr), uint64(len(msg))}
	if err := shout.Call(ctx, stack[:]); err != nil {
		log.Fatal(err)
	}
	// shout changed the string in place.
	fmt.Printf("memory now holds %q\n", memory.Data()[ptr:ptr+uint32(len(msg))])

	// A fault in the guest is a *watigo.Trap, not a crash: here, a string
	// past the end of memory.
	stack = [2]uint64{uint64(len(memory.Data()) - 4), 8}
	err = shout.Call(ctx, stack[:])
	if trap, ok := errors.AsType[*watigo.Trap](err); ok {
		fmt.Println("trap:", trap.Code)
	} else {
		log.Fatal("no trap: ", err)
	}
}
