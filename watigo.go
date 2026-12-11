//go:build (arm64 || amd64) && (darwin || linux || windows)

// Package watigo runs WebAssembly with wasmtime, from Go, without cgo. It
// runs core modules; package component runs components.
//
// An Engine is a configuration, which the code compiled for it and the
// stores made with it share. A Module is code compiled for an engine. A
// Store holds instances and their state, for one goroutine at a time: make
// one per request or per goroutine, and close it when done.
//
// Wasmtime runs as a native code image embedded in the binary, with the
// Cranelift compiler. Build with -tags watigo_nocompiler to leave the
// compiler out: the binary is about 2 MB (arm64) to 3 MB (amd64) smaller,
// and runs only code precompiled with Precompile or component.Precompile.
package watigo

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"sync/atomic"
	"unsafe"

	"github.com/partite-ai/watigo/internal/rt"
)

var (
	// ErrClosed is returned by any use of a closed object.
	ErrClosed = rt.ErrClosed
	// ErrStoreBusy is returned by Store.Close inside a call into the store,
	// as from a host function.
	ErrStoreBusy = rt.ErrStoreBusy
	// ErrNoCompiler is returned for compiling in a build without the
	// compiler (-tags watigo_nocompiler).
	ErrNoCompiler = rt.ErrNoCompiler
	// ErrTooDeep is returned by a call into wasm from a host function that
	// 16 nested calls are already in progress under (Store).
	ErrTooDeep = rt.ErrTooDeep
)

// HasCompiler reports whether this build can compile wasm, rather than only
// run precompiled code.
const HasCompiler = rt.HasCompiler

// Target is the target triple wasm is compiled for: precompiled artifacts
// must be compiled for it. One artifact serves every OS on an architecture.
const Target = rt.NativeTarget

func init() {
	rt.StoreOf = func(s any) *rt.Store { return &s.(*Store).rt }
	rt.EngineOf = func(e any) uintptr { return e.(*Engine).ptr }
	rt.CompileWorkersOf = func(e any) int { return e.(*Engine).workers }
	rt.ModuleOf = func(m any) uintptr { return m.(*Module).ptr }
	rt.Compiled = func(e any, kind string, wasm []byte, precompile func() ([]byte, error), load func([]byte) error) (bool, error) {
		return e.(*Engine).compiled(kind, wasm, precompile, load)
	}
	rt.Hooks.Trap = func(code int, msg string, panicked any, stack []byte) error {
		return &Trap{Code: TrapCode(code), Msg: msg, Panic: panicked, Stack: stack}
	}
	rt.Hooks.Interrupted = func(err, cause error) error {
		var t *Trap
		if errors.As(err, &t) && t.Code == TrapInterrupt && t.Cause == nil {
			t.Cause = cause
		}
		return err
	}
	rt.Hooks.CoreCall = coreCall
}

// Trap is a wasm trap: an error the guest ran into, such as an out of
// bounds access; a panic in a host function, which traps the guest; or the
// end of the call's context, which interrupts it.
type Trap struct {
	Code TrapCode
	Msg  string // wasmtime's message, with the guest's backtrace

	// A panic in a host function: its value, and the stack it was raised on.
	Panic any
	Stack []byte

	// Cause is the error of the context that interrupted the call
	// (TrapInterrupt), such as context.Canceled.
	Cause error
}

// TrapCode is the kind of a trap.
type TrapCode int

// Trap codes: wasmtime's, and TrapHostPanic.
const (
	TrapStackOverflow TrapCode = iota
	TrapMemoryOutOfBounds
	TrapHeapMisaligned
	TrapTableOutOfBounds
	TrapIndirectCallToNull
	TrapBadSignature
	TrapIntegerOverflow
	TrapIntegerDivisionByZero
	TrapBadConversionToInteger
	TrapUnreachable
	TrapInterrupt // the call's context ended
	TrapOutOfFuel

	// TrapOther is any other trap: Msg says which.
	TrapOther TrapCode = 100
	// TrapHostPanic is a trap raised by a panicking host function.
	TrapHostPanic TrapCode = rt.TrapHostPanic
)

var trapNames = [...]string{
	TrapStackOverflow:          "call stack exhausted",
	TrapMemoryOutOfBounds:      "out of bounds memory access",
	TrapHeapMisaligned:         "misaligned memory access",
	TrapTableOutOfBounds:       "out of bounds table access",
	TrapIndirectCallToNull:     "indirect call to null",
	TrapBadSignature:           "indirect call type mismatch",
	TrapIntegerOverflow:        "integer overflow",
	TrapIntegerDivisionByZero:  "integer divide by zero",
	TrapBadConversionToInteger: "invalid conversion to integer",
	TrapUnreachable:            "unreachable instruction executed",
	TrapInterrupt:              "interrupt",
	TrapOutOfFuel:              "all fuel consumed",
}

// String describes the trap code, as wasmtime does.
func (c TrapCode) String() string {
	switch {
	case c == TrapHostPanic:
		return "host function panicked"
	case c >= 0 && int(c) < len(trapNames):
		return trapNames[c]
	}
	return fmt.Sprintf("trap %d", int(c))
}

func (t *Trap) Error() string { return t.Msg }

// Unwrap is the value a host function panicked with, if it is an error (a
// host function can end a call with a particular error, such as WASI's
// exit, by panicking with it), and Cause.
func (t *Trap) Unwrap() []error {
	var errs []error
	if err, ok := t.Panic.(error); ok {
		errs = append(errs, err)
	}
	if t.Cause != nil {
		errs = append(errs, t.Cause)
	}
	return errs
}

// Compiler is the code generator an engine compiles wasm with.
type Compiler int

const (
	// Cranelift, the default, is wasmtime's optimizing compiler.
	Cranelift Compiler = iota
	// Winch is wasmtime's baseline compiler. It compiles 3-7x faster than
	// Cranelift, to code that runs 1.2-3x slower: for wasm that runs too
	// briefly to repay Cranelift's compile time, or that has to start before
	// Cranelift could compile it.
	//
	// It compiles WebAssembly 2.0, with exceptions, memory64 and multiple
	// memories, but not Wasm GC, typed function references or relaxed SIMD:
	// compiling a module or component that uses them fails.
	Winch
)

func (c Compiler) String() string {
	switch c {
	case Cranelift:
		return "Cranelift"
	case Winch:
		return "Winch"
	}
	return fmt.Sprintf("Compiler(%d)", int(c))
}

// An EngineOption configures an engine made by NewEngine.
type EngineOption func(*engineConfig)

type engineConfig struct {
	cache    Cache
	compiler Compiler
	workers  int
	baseline bool
}

// WithCompiler makes the engine compile with c rather than Cranelift. An
// engine loads only artifacts its own compiler made: they have their own
// ArtifactVersion.
//
// A Winch engine needs the compiler, and watigo's signal handlers, which
// trap wasm by its faults: NewEngine fails without them, with ErrNoCompiler
// in a build without the compiler, and in a process run with
// WATIGO_SIGNAL_TRAPS=0.
func WithCompiler(c Compiler) EngineOption {
	return func(cfg *engineConfig) { cfg.compiler = c }
}

// WithBaselineCPU makes the engine compile code that uses only the CPU
// architecture's baseline features (ARMv8.0 on arm64, SSE2 on amd64), so
// that its artifacts load on any host of the architecture. Without it, an
// engine compiles for this host's CPU, using whatever optional features it
// has, such as LSE atomics on arm64 or AVX2 on amd64; its artifacts load
// only on hosts that have them all.
//
// Use it to precompile artifacts for other machines. Either kind of engine
// loads baseline artifacts. Without the compiler, it only selects the
// ArtifactVersion a Cache is read under.
func WithBaselineCPU() EngineOption {
	return func(cfg *engineConfig) { cfg.baseline = true }
}

// WithParallelCompilation makes the engine compile a module's or
// component's functions on up to n threads at once; n <= 0 means
// GOMAXPROCS. Without it, an engine compiles on one thread, the caller's.
//
// It speeds up compiling large modules, at the cost of more memory while
// compiling: each thread holds the compiler's state for one function. The
// artifacts are the same either way. It applies to Cranelift and Winch
// alike, and has no effect without the compiler.
func WithParallelCompilation(n int) EngineOption {
	return func(cfg *engineConfig) {
		if n <= 0 {
			n = runtime.GOMAXPROCS(0)
		}
		cfg.workers = n
	}
}

// Engine is a wasmtime engine: a configuration, which the modules,
// components and stores made with it share. Safe for concurrent use.
//
// Code compiled for an engine runs only in its stores: instantiating it in
// another engine's store is an error. Share one engine among everything with
// the same configuration, and make one per configuration you need. An engine
// itself is cheap; the compiled code is in the modules and components.
type Engine struct {
	ptr       uintptr
	cache     Cache    // WithCache's, or nil
	compiling keyLocks // by cache key, while compiling through the cache
	compiler  Compiler // WithCompiler's
	workers   int      // WithParallelCompilation's; 0 without it
	baseline  bool     // WithBaselineCPU's
}

// NewEngine creates an engine, configured by opts.
func NewEngine(opts ...EngineOption) (*Engine, error) {
	var cfg engineConfig
	for _, o := range opts {
		o(&cfg)
	}
	if err := rt.Load(); err != nil {
		return nil, err
	}
	var winch uintptr
	switch cfg.compiler {
	case Cranelift:
	case Winch:
		if !HasCompiler {
			return nil, fmt.Errorf("watigo: Winch: %w", ErrNoCompiler)
		}
		if !rt.SignalTraps {
			return nil, errors.New("watigo: Winch needs watigo's signal handlers, which this process doesn't have")
		}
		winch = 1
	default:
		return nil, fmt.Errorf("watigo: unknown compiler %v", cfg.compiler)
	}
	t := rt.AcquireThread()
	defer rt.ReleaseThread(t)
	tp, tl := t.NativeStr(Target)
	out := t.Out()
	var signalTraps uintptr
	if rt.SignalTraps {
		signalTraps = 1
	}
	var hostFeatures uintptr = 1
	if cfg.baseline {
		hostFeatures = 0
	}
	p := t.Call6(rt.Sym.EngineNew, tp, tl, signalTraps, winch, hostFeatures, out.Addr())
	if p == 0 {
		return nil, rt.TakeError(t, out[0])
	}
	return &Engine{ptr: p, cache: cfg.cache, compiler: cfg.compiler, workers: cfg.workers, baseline: cfg.baseline}, nil
}

// Close frees the engine. What was made with it before is unaffected:
// modules, components, linkers, pre-instantiations and stores hold the
// engine's configuration themselves, and go on instantiating and calling
// as before. Using the engine afterwards returns
// ErrClosed, and a store or linker made with it starts closed. Close must
// not run concurrently with any other use of the engine: that may crash
// the process.
func (e *Engine) Close() error {
	if e.ptr == 0 {
		return nil
	}
	t := rt.AcquireThread()
	defer rt.ReleaseThread(t)
	t.Call1(rt.Sym.EngineFree, e.ptr)
	e.ptr = 0
	return nil
}

// Store holds instances and everything they create. Close frees it all. It
// is not safe for concurrent use.
//
// Every call into wasm takes a context: the host functions it reaches get
// it, and if it ends, the call traps (TrapInterrupt, with the context's
// error as Cause) at its next function call or loop iteration.
//
// Host functions may use the store they are called from, as any other code
// does: call back into its instances, look up their exports, instantiate.
// Such calls nest in the call that is running the host function, up to 16
// deep (ErrTooDeep).
//
// A panic in a host function traps the call it is in. A call that ends
// without returning any other way, as by runtime.Goexit in a host function
// or a panic inside the runtime itself, leaves wasm frames that can never
// resume: it closes the store.
type Store struct {
	rt rt.Store

	// Core modules.
	hosts   []hostFunc
	bufs    [rt.MaxDepth + 1]rt.Tape // call buffers, per nesting depth
	callers *[rt.MaxDepth]Caller

	// Go values of externrefs (NewExternRef), by id.
	externs  map[uint64]any
	externID uint64
	sweepAt  int      // sweep externs, for collected ones, at this many
	deadBuf  []uint64 // ids of collected ones, from the blob

	locals []unsafe.Pointer // Local values, *T by Local index
}

// NewStore creates a store in e. Without WithLimits, the store has Limits'
// defaults. Host functions find their state in it by Locals, which
// WithLocal gives values.
func NewStore(e *Engine, opts ...StoreOption) *Store {
	var c storeConfig
	for _, o := range opts {
		o(&c)
	}
	s := &Store{locals: c.locals}
	l := c.limits.native()
	s.rt.Init(e.ptr, &l)
	s.rt.Public = s
	s.rt.Observer = c.observer
	if s.rt.Ptr == 0 {
		s.locals = nil // closed: Get returns nil
	}
	return s
}

// Local is a value each store keeps for whoever made the Local: a host
// implementation's state, such as what its functions reach in the store,
// apart from any other's. One implementation, defined once in a linker,
// may serve many stores, each with its own. A store's value is the one
// WithLocal gave it, or else what the Local's new makes on its first Get;
// the store lets go of it when it is closed.
//
// Make Locals once, as package-level variables, as context keys are: each
// is a slot, for good, in the stores that use it.
type Local[T any] struct {
	i   int // its slot in a store's locals
	new func(*Store) *T
}

// localSlots counts the Locals made: the next one's slot.
var localSlots atomic.Int64

// NewLocal is a Local whose values new makes, for stores WithLocal didn't
// give one. With a nil new, such a store has none: Get returns nil.
func NewLocal[T any](new func(*Store) *T) *Local[T] {
	return &Local[T]{i: int(localSlots.Add(1) - 1), new: new}
}

// Get is s's value, or nil if s is closed. Like the store's other
// methods, it is for one goroutine at a time.
func (l *Local[T]) Get(s *Store) *T {
	if l.i < len(s.locals) {
		if p := s.locals[l.i]; p != nil {
			return (*T)(p) // only l writes slot l.i, and only a *T
		}
	}
	if l.new == nil || s.rt.Ptr == 0 {
		return nil
	}
	v := l.new(s)
	s.locals = setLocal(s.locals, l.i, unsafe.Pointer(v))
	return v
}

// WithLocal gives a store v as its value of l. Every store made with the
// option has that v: reused, it shares v among them.
func WithLocal[T any](l *Local[T], v *T) StoreOption {
	return func(c *storeConfig) { c.locals = setLocal(c.locals, l.i, unsafe.Pointer(v)) }
}

// setLocal sets slot i of locals to p, growing it to hold i.
func setLocal(locals []unsafe.Pointer, i int, p unsafe.Pointer) []unsafe.Pointer {
	if i >= len(locals) {
		locals = append(locals, make([]unsafe.Pointer, i+1-len(locals))...)
	}
	locals[i] = p
	return locals
}

// HostCallObserver is notified when a call into wasm enters a host function or
// a Go resource's destructor, and when it leaves it, with the call's
// context: for measuring the time a call spends in wasm rather than in the
// host. Its methods run on the call's goroutine.
type HostCallObserver interface {
	EnterHost(ctx context.Context)
	ExitHost(ctx context.Context)
}

// Limits caps what the programs in a store may allocate. A zero field is
// its default, and a negative one no limit. The defaults let any 32-bit
// program use all the memory it can address, and keep a store from
// reserving more than 40 GiB of address space, so a process has room for
// thousands of stores.
type Limits struct {
	// MemoryBytes is the most bytes the store's linear memories, GC heaps
	// and tables may have in all, counting 8 bytes per table element. A
	// memory.grow or table.grow that would pass it fails, returning -1 as
	// at a maximum; instantiating a module or component whose memories and
	// tables start out larger than what is left fails.
	//
	// Growth is counted when it is allowed, and stays counted if it then
	// fails, as when the OS can't provide the memory, or when a later part
	// of an instantiation fails: the count may be more than the store has,
	// never less.
	MemoryBytes int
	// TableElements is the most elements any one table may have.
	TableElements int

	// Instances, Memories and Tables are the most module instances, linear
	// memories and tables the store may ever have, counting each core
	// instance a component makes, and the memories and tables each
	// defines. They never go down: what the store has made counts until it
	// is closed. An instantiation that would pass one fails.
	//
	// The counts matter because size doesn't count all a memory costs:
	// each reserves 4 GiB of address space, to make bounds checks free, so
	// a store with many empty memories could use up the process's address
	// space and fail every other store's.
	Instances int
	Memories  int
	Tables    int

	// Handles is the most resource handles the store's component
	// instances may hold at once, in all their tables: owned and borrowed
	// handles, to resources components or Go implement. Making one past
	// it fails, which traps a guest. It bounds what a program can make the
	// host hold through handles, such as WASI's streams and HTTP fields.
	// A table never shrinks, so the count is the most the tables have
	// held at once, until the store is closed.
	Handles int
}

// The defaults of Limits' fields.
const (
	// DefaultMemoryBytes is all a 32-bit memory can address.
	DefaultMemoryBytes = 4 << 30
	// DefaultTableElements is far more than the function tables of
	// language runtimes we know of, which have some tens of thousands.
	DefaultTableElements = 1_000_000
	// DefaultInstances, DefaultMemories and DefaultTables are enough for
	// any component we know of, which have one memory, a few tables and
	// some dozens of core instances.
	DefaultInstances = 1000
	DefaultMemories  = 10
	DefaultTables    = 100
	// DefaultHandles is wasmtime's default.
	DefaultHandles = 100_000
)

// StoreOption configures a store, for NewStore.
type StoreOption func(*storeConfig)

type storeConfig struct {
	limits   Limits
	locals   []unsafe.Pointer
	observer HostCallObserver
}

// WithLimits sets the store's limits. A store's limits are fixed when it
// is created.
func WithLimits(l Limits) StoreOption {
	return func(c *storeConfig) { c.limits = l }
}

// WithHostCallObserver makes o observe the store's host calls, for the
// store's life.
func WithHostCallObserver(o HostCallObserver) StoreOption {
	return func(c *storeConfig) { c.observer = o }
}

// native is l with its defaults, as the blob takes it: ^uintptr(0) for no
// limit.
func (l Limits) native() rt.Limits {
	limit := func(n, def int) uintptr {
		switch {
		case n == 0:
			return uintptr(def)
		case n < 0:
			return ^uintptr(0)
		}
		return uintptr(n)
	}
	return rt.Limits{
		MemoryBytes:   limit(l.MemoryBytes, DefaultMemoryBytes),
		TableElements: limit(l.TableElements, DefaultTableElements),
		Instances:     limit(l.Instances, DefaultInstances),
		Memories:      limit(l.Memories, DefaultMemories),
		Tables:        limit(l.Tables, DefaultTables),
		Handles:       limit(l.Handles, DefaultHandles),
	}
}

// MemoryUsed is how many bytes the store's linear memories, GC heaps and
// tables have been allowed to grow to: what Limits.MemoryBytes caps. It never
// shrinks, and it counts growth that was allowed and then failed.
func (s *Store) MemoryUsed() (int, error) {
	if s.rt.Ptr == 0 {
		return 0, ErrClosed
	}
	var n uintptr
	s.rt.With(func(t *rt.Thread) { n = t.Call1(rt.Sym.StoreMemoryUsed, s.rt.Ptr) })
	return int(n), nil
}

// Close frees the store and everything in it: its instances, their memories
// and functions, and its native stack. Resources the store's guests own
// whose Go implementations have Drop methods are dropped. Later use returns
// ErrClosed, but a slice from Memory.Data must not be used at all: its
// memory is freed. Close again does nothing. Inside a call into the store,
// as from a host function, it returns ErrStoreBusy.
func (s *Store) Close() error {
	if err := s.rt.Close(); err != nil {
		return err
	}
	s.hosts, s.callers = nil, nil
	s.externs, s.deadBuf = nil, nil
	s.locals = nil
	return nil
}

// --- Core modules ----------------------------------------------------------

// Module is a compiled core wasm module. It holds its code, about the size
// of its precompiled artifact, until Close; every load of the same wasm is
// a copy of its own, on one engine or several. Load a module once and share
// it: any number of stores of its engine can instantiate it, from any
// goroutines.
type Module struct{ ptr uintptr }

// DeserializeModule loads a module precompiled by Precompile, with a
// compatible build.
func (e *Engine) DeserializeModule(b []byte) (*Module, error) {
	if len(b) == 0 {
		return nil, errors.New("watigo: empty artifact")
	}
	if e.ptr == 0 {
		return nil, ErrClosed
	}
	t := rt.AcquireThread()
	defer rt.ReleaseThread(t)
	out := t.Out()
	p := t.Call4(rt.Sym.ModuleDeserialize, e.ptr, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), out.Addr())
	runtime.KeepAlive(b)
	if p == 0 {
		return nil, rt.TakeError(t, out[0])
	}
	return &Module{ptr: p}, nil
}

// CompileModule compiles wasm (binary format). It needs the compiler, or
// the engine's cache to have it (see WithCache).
func (e *Engine) CompileModule(wasm []byte) (*Module, error) {
	if len(wasm) == 0 {
		return nil, errEmptyModule
	}
	var m *Module
	if ok, err := e.compiled("module", wasm, func() ([]byte, error) { return e.precompile(wasm) }, func(b []byte) (err error) {
		m, err = e.DeserializeModule(b)
		return err
	}); ok {
		return m, err
	}
	if !HasCompiler {
		return nil, ErrNoCompiler
	}
	if e.ptr == 0 {
		return nil, ErrClosed
	}
	t := rt.AcquireThread()
	defer rt.ReleaseThread(t)
	out := t.Out()
	t.SetCompileWorkers(e.workers)
	p := t.Call4(rt.Sym.ModuleCompile, e.ptr, uintptr(unsafe.Pointer(&wasm[0])), uintptr(len(wasm)), out.Addr())
	runtime.KeepAlive(wasm)
	if p == 0 {
		return nil, rt.TakeError(t, out[0])
	}
	return &Module{ptr: p}, nil
}

// Precompile compiles wasm to an artifact for DeserializeModule. It needs
// the compiler, or the engine's cache to have it (see WithCache).
func (e *Engine) Precompile(wasm []byte) ([]byte, error) {
	if len(wasm) == 0 {
		return nil, errEmptyModule
	}
	var art []byte
	if ok, err := e.compiled("module", wasm, func() ([]byte, error) { return e.precompile(wasm) }, func(b []byte) error {
		art = b
		return rt.CheckArtifact(b, rt.ArtifactModule)
	}); ok {
		return art, err
	}
	return e.precompile(wasm)
}

var errEmptyModule = errors.New("watigo: empty module")

// precompile compiles wasm to an artifact, without the cache.
func (e *Engine) precompile(wasm []byte) ([]byte, error) {
	if !HasCompiler {
		return nil, ErrNoCompiler
	}
	if e.ptr == 0 {
		return nil, ErrClosed
	}
	t := rt.AcquireThread()
	defer rt.ReleaseThread(t)
	out := t.Out()
	t.SetCompileWorkers(e.workers)
	p := t.Call5(rt.Sym.Precompile, e.ptr, uintptr(unsafe.Pointer(&wasm[0])), uintptr(len(wasm)), out.Addr(), out.Addr()+8)
	runtime.KeepAlive(wasm)
	if p == 0 {
		return nil, rt.TakeError(t, out[1])
	}
	return rt.Bytes(t, rt.Sym.BytesFree, p, out[0]), nil
}

// Close frees the module. Instances made from it are unaffected.
func (m *Module) Close() error {
	if m.ptr == 0 {
		return nil
	}
	t := rt.AcquireThread()
	defer rt.ReleaseThread(t)
	t.Call1(rt.Sym.ModuleFree, m.ptr)
	m.ptr = 0
	return nil
}

// Instance is a core module instance.
type Instance struct {
	store   *Store
	ptr     uintptr
	exports map[string]Extern // looked up by Export
}

// Instantiate instantiates m, running its start function under ctx.
// imports gives the module's imports, in the order Module.Imports lists
// them: host functions, or exports of other instances in the store, of the
// kind and type each import needs. A Linker gives them by name instead.
func (s *Store) Instantiate(ctx context.Context, m *Module, imports []Extern) (*Instance, error) {
	return s.instantiateNamed(ctx, m, imports, strconv.Itoa)
}

// instantiateNamed is Instantiate, naming import k name(k) in errors.
func (s *Store) instantiateNamed(ctx context.Context, m *Module, imports []Extern, name func(int) string) (*Instance, error) {
	if s.rt.Ptr == 0 || m.ptr == 0 {
		return nil, ErrClosed
	}
	pairs, err := s.importPairs(imports, name)
	if err != nil {
		return nil, err
	}
	t, err := s.rt.Enter(ctx)
	if err != nil {
		return nil, err
	}
	p, err := s.instantiate(t, m, imports, pairs, name)
	if err = s.rt.Leave(t, err); err != nil {
		return nil, err
	}
	s.rt.Own(rt.Sym.InstanceFree, p)
	return &Instance{store: s, ptr: p}, nil
}

// instantiate makes the host functions among imports, which pairs leaves
// for it, and instantiates m.
func (s *Store) instantiate(t *rt.Thread, m *Module, imports []Extern, pairs [][2]uint64, name func(int) string) (uintptr, error) {
	out := t.Out()
	var hosts []uintptr // freed after instantiating: the instance keeps the functions
	free := func() {
		for _, f := range hosts {
			t.Call1(rt.Sym.FuncFree, f)
		}
	}
	for k, e := range imports {
		h, ok := e.(*HostFunc)
		if !ok {
			continue
		}
		params, results := valTypes(h.t.Params), valTypes(h.t.Results)
		f := t.Call6(rt.Sym.HostFuncNew, s.rt.Ptr, uintptr(pairs[k][1]), t.NativeStrs(params, results), m.ptr, uintptr(k), out.Addr())
		if f == 0 {
			free()
			return 0, fmt.Errorf("import %s: %w", name(k), rt.TakeError(t, out[0]))
		}
		hosts = append(hosts, f)
		pairs[k] = [2]uint64{uint64(ExternFunc), uint64(f)}
	}
	p := t.Call5(rt.Sym.Instantiate, s.rt.Ptr, m.ptr, uintptr(unsafe.Pointer(unsafe.SliceData(pairs))), uintptr(len(pairs)), out.Addr())
	var err error
	if p == 0 {
		err = s.rt.Result(t, out[0])
	}
	free()
	return p, err
}

// valTypes is ts as their codes, for the blob.
func valTypes(ts []ValType) string {
	b := make([]byte, len(ts))
	for i, t := range ts {
		b[i] = byte(t)
	}
	return string(b)
}

// Func is an exported core function.
type Func struct {
	store *Store
	ptr   uintptr
	stack stackLayout
}

// Func looks up an exported function.
func (i *Instance) Func(name string) (*Func, error) {
	s := i.store
	if s.rt.Ptr == 0 {
		return nil, ErrClosed
	}
	var p uintptr
	var err error
	s.rt.With(func(t *rt.Thread) {
		np, nl := t.NativeStr(name)
		out := t.Out()
		p = t.Call5(rt.Sym.InstanceFunc, s.rt.Ptr, i.ptr, np, nl, out.Addr())
		if p == 0 {
			err = rt.TakeError(t, out[0])
		}
	})
	if err != nil {
		return nil, err
	}
	return s.newFunc(p), nil
}

// newFunc is the Func of p, a function the blob gave Go, which the store
// then owns.
func (s *Store) newFunc(p uintptr) *Func {
	s.rt.Own(rt.Sym.FuncFree, p)
	f := &Func{store: s, ptr: p}
	f.stack = newStackLayout(f.Type())
	return f
}

// stackLayout is where a function's values are in the stack of 64-bit
// slots that Func.Call and host functions use: in order, one slot each, and
// two for a v128 (its low 64 bits, then its high).
type stackLayout struct {
	nParams, nResults int // values
	paramSlots        int
	size              int // slots: the larger of the parameters' and the results'
	// The types, if any is a v128; without one, each value's slot is its
	// index.
	params, results []ValType
}

func newStackLayout(ft FuncType) stackLayout {
	l := stackLayout{nParams: len(ft.Params), nResults: len(ft.Results)}
	l.paramSlots = stackSlots(ft.Params)
	resultSlots := stackSlots(ft.Results)
	l.size = max(l.paramSlots, resultSlots)
	if l.paramSlots != l.nParams || resultSlots != l.nResults {
		l.params, l.results = ft.Params, ft.Results
	}
	return l
}

// stackSlots is the slots values of types ts take in a stack.
func stackSlots(ts []ValType) int {
	n := len(ts)
	for _, t := range ts {
		if t == V128 {
			n++
		}
	}
	return n
}

// toRaw copies n values of types ts (nil: none is a v128) from stack to
// raw, wasmtime's 16-byte values.
func toRaw(raw []rt.ValRaw, stack []uint64, n int, ts []ValType) {
	if ts == nil {
		for i, v := range stack[:n] {
			raw[i] = rt.ValRaw{v, 0}
		}
		return
	}
	j := 0
	for i, t := range ts {
		if t == V128 {
			raw[i] = rt.ValRaw{stack[j], stack[j+1]}
			j += 2
		} else {
			raw[i] = rt.ValRaw{stack[j], 0}
			j++
		}
	}
}

// fromRaw copies n values of types ts (nil: none is a v128) from raw to
// stack.
func fromRaw(stack []uint64, raw []rt.ValRaw, n int, ts []ValType) {
	if ts == nil {
		for i := range n {
			stack[i] = raw[i][0]
		}
		return
	}
	j := 0
	for i, t := range ts {
		stack[j] = raw[i][0]
		j++
		if t == V128 {
			stack[j] = raw[i][1]
			j++
		}
	}
}

// buf is the call buffer for a call at t's depth: n values in native
// memory, where the blob reads arguments and writes results.
func (s *Store) buf(t *rt.Thread, n int) []rt.ValRaw {
	w := s.rt.Tape(t, &s.bufs[t.Depth], 2*n)
	return unsafe.Slice((*rt.ValRaw)(unsafe.Pointer(unsafe.SliceData(w))), n)
}

// Call calls the function under ctx, with the parameters in stack, and
// leaves its results there. stack holds 64-bit values in order, one slot
// each, and two for a v128 (its low 64 bits, then its high): integers
// zero-extended, floats as their bits, and values of reference types as
// Refs. It must
// have room for the larger of the parameters and the results; if it
// hasn't, Call returns an error and calls nothing. If the call fails,
// stack is left as it was.
//
// It allocates nothing: a stack reused across calls makes calling cheap.
func (f *Func) Call(ctx context.Context, stack []uint64) error {
	l := &f.stack
	if len(stack) < l.size {
		return fmt.Errorf("watigo: the stack has %d slots; the function needs %d", len(stack), l.size)
	}
	s := &f.store.rt
	if s.Ptr == 0 {
		return ErrClosed
	}
	t, err := s.Enter(ctx)
	if err != nil {
		return err
	}
	buf := f.store.buf(t, max(l.nParams, l.nResults, 1))
	toRaw(buf, stack, l.nParams, l.params)
	errp := t.Call4(rt.Sym.FuncCall, s.Ptr, f.ptr, f.store.bufs[t.Depth].Addr(), uintptr(len(buf)))
	if errp != 0 || s.Pending != nil {
		return s.Leave(t, s.Result(t, errp))
	}
	s.Leave(t, nil)
	fromRaw(stack, buf, l.nResults, l.results)
	return nil
}

// Memory is an exported memory.
type Memory struct {
	store *Store
	ptr   uintptr
}

// Memory looks up an exported memory.
func (i *Instance) Memory(name string) (*Memory, error) {
	s := i.store
	if s.rt.Ptr == 0 {
		return nil, ErrClosed
	}
	var p uintptr
	s.rt.With(func(t *rt.Thread) {
		np, nl := t.NativeStr(name)
		p = t.Call4(rt.Sym.InstanceMemory, s.rt.Ptr, i.ptr, np, nl)
	})
	if p == 0 {
		return nil, fmt.Errorf("watigo: no exported memory %q", name)
	}
	s.rt.Own(rt.Sym.MemoryFree, p)
	return &Memory{store: s, ptr: p}, nil
}

// Data returns the memory's current contents, or nil if the store is
// closed. The slice must not be used after the store is closed, which
// frees the memory.
func (m *Memory) Data() []byte {
	if m.store.rt.Ptr == 0 {
		return nil
	}
	t := m.store.rt.Begin()
	out := t.Out()
	p := t.Call3(rt.Sym.MemoryData, m.store.rt.Ptr, m.ptr, out.Addr())
	return unsafe.Slice((*byte)(rt.NativePtr(p)), out[0])
}

// Caller is passed to core host functions; it is valid only during the call.
type Caller struct {
	store *Store
	stack []uint64 // the stack passed to the host function
}

// Store is the store calling the host function.
func (c *Caller) Store() *Store { return c.store }

// coreCall runs core host function id.
func coreCall(t *rt.Thread, _, id uintptr, raw []rt.ValRaw) error {
	s := t.Store.Public.(*Store)
	if id >= uintptr(len(s.hosts)) {
		panic("watigo: unknown host function")
	}
	if s.callers == nil {
		s.callers = new([rt.MaxDepth]Caller)
	}
	h := &s.hosts[id]
	l := &h.stack
	// Per-depth state: a host function may call into wasm, which may call
	// another host function before this one returns.
	cl := &s.callers[t.Depth-1]
	if cap(cl.stack) < l.size {
		cl.stack = make([]uint64, l.size)
	}
	stack := cl.stack[:l.size]
	fromRaw(stack, raw, l.nParams, l.params)
	// Results the function doesn't write are zero, not an earlier call's.
	clear(stack[l.paramSlots:])
	cl.store = s
	err := h.fn(s.rt.Context(t.Depth), cl, stack)
	if err != nil {
		return err
	}
	toRaw(raw, stack, l.nResults, l.results)
	return nil
}

// hostFunc is a HostFunc a store's instance imports.
type hostFunc struct {
	fn    func(ctx context.Context, c *Caller, stack []uint64) error
	stack stackLayout
}
