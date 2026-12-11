//go:build (arm64 || amd64) && (darwin || linux || windows)

// Package rt is watigo's bridge to wasmtime: the real wasmtime runtime,
// built as a self-contained native code image (see /blob), run from Go
// without cgo.
//
// The image has no imports and makes no system calls. Go loads it (copy,
// relocate, protect), gives it a table of host functions (memory mapping,
// code publishing, host function calls), and calls its exported C functions
// on native stacks it owns. Calls run in syscall mode: the goroutine is in
// a system call while native code runs (syscall_mode.go).
//
// The package is shared by watigo (engines, stores, core modules) and
// component. Its exported names are for them only.
package rt

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"debug/elf"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/debug"
	"sync"
	"syscall"
	"unsafe"
)

// Assembly (asm_arm64.s, asm_amd64.s).
func enterNative(c *callCtx)
func exitEntry() uintptr

// The blob's stack switches (blob/src/go.rs), for the assembly: wg_enter,
// which calls a native function on its native stack, and wg_resume, which
// returns from an exit into native code.
var nativeEnter, nativeResume uintptr

// Memory protections, for protectMem (mem_unix.go, mem_windows.go).
type prot int

const (
	protRead prot = 1 << iota
	protWrite
	protExec
)

func addrOf(b []byte) uintptr { return uintptr(unsafe.Pointer(&b[0])) }

// callCtx is shared with assembly, and goSP with the blob, which reads it
// first (blob/src/go.rs). It lives in the native stack mapping, at ctxOffset
// from its base, never in the Go heap.
type callCtx struct {
	goSP, goFP, goLR, g uintptr
	nativeSP, stackTop  uintptr
	fn                  uintptr
	a0, a1, a2, a3      uintptr
	a4, a5              uintptr
	status              uintptr // 0 = returned, 1 = exited to Go
	ret                 uintptr
	kind                uintptr // exit kind
	x0, x1, x2, x3      uintptr
	x4, x5, x6, x7      uintptr
	thread              *Thread // whose native stack this is
	resumed             bool    // exitNative re-entered syscall mode
}

const (
	nativeStackSize = 8 << 20 // must match blob/src/platform.rs and asm
	ctxOffset       = 128     // after the header pointer, wasmtime's 4 TLS slots and the blob's slots (blob/src/platform.rs)
	// The blob's COMPILE_WORKERS_SLOT (blob/src/platform.rs): after the
	// header pointer, wasmtime's 4 slots and the blob's slots 4 and 5.
	compileWorkersOffset = 56
	guardOffset          = 16 << 10

	// Then the out-parameter slots (Thread.Out), and the rest of the
	// stack's header page, up to the guard page, holds names for lookups
	// (NativeStrs).
	outsOffset = 512
	argOffset  = 1024

	exitMmap      = 1
	exitMunmap    = 2
	exitPublish   = 3
	exitUnpublish = 4
	exitHostCall  = 5
	exitAbort     = 6
	exitVM        = 7
	exitParallel  = 8
	exitWait      = 9
	exitWake      = 10
)

// The call context ends before the out slots.
var _ = [1]struct{}{}[(ctxOffset+unsafe.Sizeof(callCtx{})-1)/outsOffset]
var _ = [1]struct{}{}[(outsOffset+(MaxDepth+1)*unsafe.Sizeof(OutSlot{})-1)/argOffset]

// The blob reads goSP at the start of the call context.
var _ = [1]struct{}{}[unsafe.Offsetof(callCtx{}.goSP)]

// hostTable mirrors HostTable in blob/src/lib.rs.
type hostTable struct {
	pageSize    uintptr
	cpuFeatures uint64
	goExit      uintptr // where the blob's exit stubs jump: exitToGo
}

// Symbols are the blob's exported functions. Probe and compiler symbols are
// zero when the build lacks them.
type Symbols struct {
	Init, ErrorFree, StackFree                        uintptr
	EngineNew, EngineFree, EngineClone                uintptr
	BuildID                                           uintptr
	EngineIncrementEpoch                              uintptr
	ModuleDeserialize, ModuleFree                     uintptr
	StoreNew, StoreFree, StoreMemoryUsed, PlanEntries uintptr
	Instantiate, InstanceFree, InstanceFunc, FuncFree uintptr
	HostFuncNew, ArtifactKind                         uintptr
	InstanceMemory, MemoryFree, MemoryData, FuncCall  uintptr
	ExternRefNew, ExternRefValue, RefRelease, RefKeep uintptr
	RefsDead                                          uintptr
	SignalsInit, Signal, Exception, ExceptionContinue uintptr

	// Core exports of every kind (blob/src/externs.rs).
	InstanceExport, InstanceExports, ModuleImports, ModuleExports uintptr
	FuncType, GlobalType, GlobalGet, GlobalSet, GlobalFree        uintptr
	GlobalGetV128, GlobalSetV128                                  uintptr
	TableSize, TableGrow, TableFree, TagFree                      uintptr

	// The compiler (absent with -tags watigo_nocompiler).
	ModuleCompile, Precompile, BytesFree  uintptr
	ComponentCompile, ComponentPrecompile uintptr
	ParallelWork                          uintptr

	// The component model.
	ComponentDeserialize, ComponentFree                     uintptr
	LinkerNew, LinkerFree, LinkerFunc, LinkerModule         uintptr
	LinkerInstantiate, LinkerInstantiatePre, LinkerResource uintptr
	PreFree, PreInstantiate, PreFunc, PreResource           uintptr
	CInstanceFree, CInstanceFunc, CInstanceFuncAt           uintptr
	CInstanceResource, CInstanceResourceName                uintptr
	CFuncFree, CFuncCall, CFuncFinish                       uintptr
	ArenaNew, ArenaFree, CBytesFree                         uintptr
	WordsNew, WordsFree                                     uintptr
	StoreSetHostcallFuel, StoreResourceDrop                 uintptr
}

var (
	blobOnce sync.Once
	blobErr  error
	// All of the image's exported symbols, by name.
	allSymbols map[string]uintptr

	// Sym are the blob's symbols, once Load has succeeded.
	Sym Symbols
	// SignalTraps is whether engines use signals-based traps: the blob's
	// signal handler is installed (signals_unix.go). Set by Load.
	SignalTraps bool
	pageSize    = uintptr(syscall.Getpagesize())

	// Native memory handed out to the blob, by address, so it can be
	// unmapped.
	mappingsMu sync.Mutex
	mappings   = map[uintptr][]byte{}

	theHostTable *hostTable

	// BlobStats describes the loaded image.
	BlobStats struct {
		ImageBytes                          int // the ELF image
		EmbeddedBytes                       int // the image as embedded, compressed
		MappedBytes, TextBytes, Relocations int
		ReadOnlyAfterRelocation             int // PT_GNU_RELRO's pages
	}
)

// inflate decompresses the embedded image. The build scripts gzip it, to
// 40% of its size; decompressing it costs about 25 ms (arm64 with the
// compiler), once per process.
func inflate(gz []byte) ([]byte, error) {
	if len(gz) < 4 {
		return nil, errors.New("blob: truncated image")
	}
	r, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, fmt.Errorf("blob: %w", err)
	}
	// A gzip stream ends with its uncompressed size, mod 2^32.
	img := make([]byte, binary.LittleEndian.Uint32(gz[len(gz)-4:]))
	if _, err := io.ReadFull(r, img); err != nil {
		return nil, fmt.Errorf("blob: %w", err)
	}
	// Reading on to the end checks the stream's checksum.
	if n, err := r.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		return nil, fmt.Errorf("blob: bad image: %v", err)
	}
	return img, nil
}

// Load loads the blob, once. Everything else needs it loaded. If loading
// panics, as when there's no memory for a native stack, the blob stays
// unusable: the panic is Load's error, for good.
func Load() error {
	blobOnce.Do(func() {
		defer func() {
			if v := recover(); v != nil {
				blobErr = fmt.Errorf("blob: loading failed: %v", v)
			}
		}()
		blobErr = doLoadBlob()
	})
	return blobErr
}

func doLoadBlob() error {
	img, err := inflate(blobImage)
	if err != nil {
		return err
	}
	f, err := elf.NewFile(bytes.NewReader(img))
	if err != nil {
		return err
	}
	if f.Machine != elfMachine || f.Type != elf.ET_DYN {
		return fmt.Errorf("blob: unexpected ELF %v %v", f.Machine, f.Type)
	}
	var span uint64
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD {
			span = max(span, p.Vaddr+p.Memsz)
			// Segments must not share a host page (W^X protections).
			if uintptr(p.Align) < pageSize {
				return fmt.Errorf("blob: segment alignment %#x < page size %#x (link with a larger -z max-page-size)", p.Align, pageSize)
			}
		}
	}
	size := alignUp(uintptr(span), pageSize)
	mem, err := mapMem(size)
	if err != nil {
		return err
	}
	base := addrOf(mem)
	for _, p := range f.Progs {
		if p.Type != elf.PT_LOAD {
			continue
		}
		if _, err := p.ReadAt(mem[p.Vaddr:p.Vaddr+p.Filesz], 0); err != nil {
			return err
		}
	}

	// Apply relocations. A -Bsymbolic shared object with no imports has only
	// relative relocations (R_AARCH64_RELATIVE, R_X86_64_RELATIVE); anything
	// else means the build went wrong.
	rela := f.Section(".rela.dyn")
	if rela != nil {
		data, err := rela.Data()
		if err != nil {
			return err
		}
		for i := 0; i+24 <= len(data); i += 24 {
			off := binary.LittleEndian.Uint64(data[i:])
			info := binary.LittleEndian.Uint64(data[i+8:])
			addend := binary.LittleEndian.Uint64(data[i+16:])
			if uint32(info) != relocRelative {
				return fmt.Errorf("blob: unsupported relocation type %d", uint32(info))
			}
			binary.LittleEndian.PutUint64(mem[off:], uint64(base)+addend)
			BlobStats.Relocations++
		}
	}

	// Final protections, W^X.
	for _, p := range f.Progs {
		if p.Type != elf.PT_LOAD {
			continue
		}
		start := alignDown(uintptr(p.Vaddr), pageSize)
		end := alignUp(uintptr(p.Vaddr+p.Memsz), pageSize)
		pr := protRead
		if p.Flags&elf.PF_W != 0 {
			pr |= protWrite
		}
		if p.Flags&elf.PF_X != 0 {
			pr |= protExec
			BlobStats.TextBytes += int(p.Memsz)
		}
		if err := protectMem(mem[start:end], pr); err != nil {
			return err
		}
		if p.Flags&elf.PF_X != 0 {
			flushICache(base+start, base+end)
		}
	}
	// What only relocation writes (PT_GNU_RELRO: vtables, function pointers,
	// the GOT) is read-only from now on, as a dynamic loader makes it: its
	// whole pages, which with pages larger than the linker's may be none.
	for _, p := range f.Progs {
		if p.Type != elf.PT_GNU_RELRO {
			continue
		}
		start := alignDown(uintptr(p.Vaddr), pageSize)
		end := alignDown(uintptr(p.Vaddr+p.Memsz), pageSize)
		if end > start {
			if err := protectMem(mem[start:end], protRead); err != nil {
				return err
			}
			BlobStats.ReadOnlyAfterRelocation += int(end - start)
		}
	}
	BlobStats.ImageBytes = len(img)
	BlobStats.EmbeddedBytes = len(blobImage)
	BlobStats.MappedBytes = int(size)

	dyn, err := f.DynamicSymbols()
	if err != nil {
		return err
	}
	addrs := map[string]uintptr{}
	for _, s := range dyn {
		addrs[s.Name] = base + uintptr(s.Value)
	}
	allSymbols = addrs
	need := func(name string, dst *uintptr) {
		if a, ok := addrs[name]; ok {
			*dst = a
		} else if err == nil {
			err = fmt.Errorf("blob: missing symbol %s", name)
		}
	}
	for name, dst := range map[string]*uintptr{
		"wg_enter": &nativeEnter, "wg_resume": &nativeResume,
		"wg_init": &Sym.Init, "wg_error_free": &Sym.ErrorFree,
		"wg_stack_free": &Sym.StackFree,
		"wg_engine_new": &Sym.EngineNew, "wg_engine_free": &Sym.EngineFree,
		"wg_engine_clone": &Sym.EngineClone, "wg_engine_increment_epoch": &Sym.EngineIncrementEpoch,
		"wg_build_id":           &Sym.BuildID,
		"wg_module_deserialize": &Sym.ModuleDeserialize, "wg_module_free": &Sym.ModuleFree,
		"wg_store_new": &Sym.StoreNew, "wg_store_free": &Sym.StoreFree,
		"wg_store_memory_used": &Sym.StoreMemoryUsed, "wg_plan_entries": &Sym.PlanEntries,
		"wg_instantiate": &Sym.Instantiate, "wg_instance_free": &Sym.InstanceFree,
		"wg_instance_func": &Sym.InstanceFunc, "wg_func_free": &Sym.FuncFree, "wg_host_func_new": &Sym.HostFuncNew, "wg_artifact_kind": &Sym.ArtifactKind,
		"wg_instance_memory": &Sym.InstanceMemory, "wg_memory_free": &Sym.MemoryFree,
		"wg_memory_data": &Sym.MemoryData, "wg_func_call": &Sym.FuncCall,
		"wg_externref_new": &Sym.ExternRefNew, "wg_externref_value": &Sym.ExternRefValue,
		"wg_ref_release": &Sym.RefRelease, "wg_ref_keep": &Sym.RefKeep, "wg_refs_dead": &Sym.RefsDead,
		"wg_signals_init": &Sym.SignalsInit, "wg_signal": &Sym.Signal,
		"wg_exception": &Sym.Exception, "wg_exception_continue": &Sym.ExceptionContinue,
		"wg_instance_export": &Sym.InstanceExport, "wg_instance_exports": &Sym.InstanceExports,
		"wg_module_imports": &Sym.ModuleImports, "wg_module_exports": &Sym.ModuleExports,
		"wg_func_type": &Sym.FuncType, "wg_global_type": &Sym.GlobalType, "wg_global_get": &Sym.GlobalGet,
		"wg_global_set": &Sym.GlobalSet, "wg_global_free": &Sym.GlobalFree,
		"wg_global_get_v128": &Sym.GlobalGetV128, "wg_global_set_v128": &Sym.GlobalSetV128,
		"wg_table_size": &Sym.TableSize, "wg_table_grow": &Sym.TableGrow, "wg_table_free": &Sym.TableFree,
		"wg_tag_free": &Sym.TagFree,

		"wg_component_deserialize": &Sym.ComponentDeserialize, "wg_component_free": &Sym.ComponentFree,
		"wg_clinker_new": &Sym.LinkerNew, "wg_clinker_free": &Sym.LinkerFree,
		"wg_clinker_func":        &Sym.LinkerFunc,
		"wg_clinker_module":      &Sym.LinkerModule,
		"wg_clinker_instantiate": &Sym.LinkerInstantiate, "wg_clinker_instantiate_pre": &Sym.LinkerInstantiatePre,
		"wg_clinker_resource": &Sym.LinkerResource,
		"wg_cpre_resource":    &Sym.PreResource,
		"wg_cpre_free":        &Sym.PreFree, "wg_cpre_instantiate": &Sym.PreInstantiate, "wg_cpre_func": &Sym.PreFunc,
		"wg_cinstance_free": &Sym.CInstanceFree, "wg_cinstance_func": &Sym.CInstanceFunc,
		"wg_cinstance_func_at": &Sym.CInstanceFuncAt, "wg_cinstance_resource": &Sym.CInstanceResource,
		"wg_cinstance_resource_name": &Sym.CInstanceResourceName,
		"wg_cfunc_free":              &Sym.CFuncFree, "wg_cfunc_call": &Sym.CFuncCall, "wg_cfunc_finish": &Sym.CFuncFinish,
		"wg_arena_new": &Sym.ArenaNew, "wg_arena_free": &Sym.ArenaFree, "wg_cbytes_free": &Sym.CBytesFree,
		"wg_words_new": &Sym.WordsNew, "wg_words_free": &Sym.WordsFree,
		"wg_store_set_hostcall_fuel": &Sym.StoreSetHostcallFuel, "wg_store_resource_drop": &Sym.StoreResourceDrop,
	} {
		need(name, dst)
	}
	if HasCompiler {
		for name, dst := range map[string]*uintptr{
			"wg_module_compile": &Sym.ModuleCompile, "wg_precompile": &Sym.Precompile,
			"wg_bytes_free": &Sym.BytesFree, "wg_component_compile": &Sym.ComponentCompile,
			"wg_component_precompile": &Sym.ComponentPrecompile,
			"wg_parallel_work":        &Sym.ParallelWork,
		} {
			need(name, dst)
		}
	}
	if err != nil {
		return err
	}

	theHostTable = &hostTable{
		pageSize:    pageSize,
		cpuFeatures: cpuFeatures(),
		goExit:      exitEntry(),
	}
	t := AcquireThread()
	defer ReleaseThread(t)
	t.Call1(Sym.Init, uintptr(unsafe.Pointer(theHostTable)))
	// WATIGO_SIGNAL_TRAPS=0 leaves the platform's fault handling alone, and
	// engines check bounds explicitly instead. Artifacts of one mode don't
	// load in the other (ArtifactVersion).
	SignalTraps = os.Getenv("WATIGO_SIGNAL_TRAPS") != "0" && installSignalHandlers(t)
	return nil
}

func alignUp(x, a uintptr) uintptr   { return (x + a - 1) &^ (a - 1) }
func alignDown(x, a uintptr) uintptr { return x &^ (a - 1) }

// Thread is a native stack plus its call context. Every call into the blob
// runs on one; a call made from inside a host function (nested) continues on
// the same one, below the frames of the call it is nested in.
type Thread struct {
	mem    []byte
	base   uintptr // of the native stack, in mem
	names  []byte  // the rest of its header page (NativeStrs)
	ctx    *callCtx
	Depth  int    // calls in progress on it
	Store  *Store // the store it runs calls into, if any
	Broken bool   // a call on it was abandoned (abandon)

	// Native memory for names too long for names, until the thread is
	// released (NativeStrs).
	longNames []byte

	// How many native stacks a compile call on this one may use at once
	// (SetCompileWorkers): a word in its header, which the blob reads.
	workers *uintptr

	// Receives a wakeup while parked on a blob lock (park.go).
	wake chan struct{}

	// Out-parameters for calls, per depth, in the header page: native
	// memory, which nothing moves while native code holds a pointer to it.
	outs *[MaxDepth + 1]OutSlot

	// Pins the Thread, whose address its call context, in native memory,
	// holds (callCtx.thread): unpinned when the stack is freed.
	pin runtime.Pinner
}

// MaxDepth is how deeply host and wasm calls may nest.
const MaxDepth = 16

// ValRaw is a core wasm value as wasmtime passes it.
type ValRaw [2]uint64

// OutSlot is two words native code writes out-parameters to.
type OutSlot [2]uintptr

func (o *OutSlot) Addr() uintptr { return uintptr(unsafe.Pointer(o)) }

// Out returns a zeroed out-parameter slot for a call at the current depth.
func (t *Thread) Out() *OutSlot {
	o := &t.outs[t.Depth]
	*o = OutSlot{}
	return o
}

var (
	threadsMu sync.Mutex
	threads   []*Thread
)

// AcquireThread takes a thread from the pool, or makes one.
func AcquireThread() *Thread {
	threadsMu.Lock()
	if n := len(threads); n > 0 {
		t := threads[n-1]
		threads = threads[:n-1]
		threadsMu.Unlock()
		return t
	}
	threadsMu.Unlock()
	return newThread()
}

// ReleaseThread returns t to the pool, unless it is in a call. A Broken
// thread is freed instead.
func ReleaseThread(t *Thread) {
	if t.Depth != 0 {
		return
	}
	t.freeLongNames()
	if t.Broken {
		t.free()
		return
	}
	t.Store = nil
	*t.workers = 0
	threadsMu.Lock()
	threads = append(threads, t)
	threadsMu.Unlock()
}

// free unmaps t's stack, which nothing runs on again, once the blob has
// freed what it keeps for it.
func (t *Thread) free() {
	if t.mem == nil {
		return
	}
	w := AcquireThread()
	w.Call1(Sym.StackFree, t.base)
	ReleaseThread(w)
	unmapMem(t.mem)
	t.mem, t.names, t.ctx, t.workers, t.outs = nil, nil, nil, nil, nil
	t.pin.Unpin()
}

func newThread() *Thread {
	// The stack is aligned to its size: native code finds its base, and
	// the header there, by masking its stack pointer.
	mem, base, err := mapAligned(nativeStackSize, nativeStackSize)
	if err != nil {
		panic(err)
	}
	off := base - addrOf(mem)
	g := alignUp(guardOffset, pageSize) // 64 KiB-page kernels: past the header page
	guard := mem[off+g : off+g+pageSize]
	if err := protectMem(guard, 0); err != nil {
		panic(err)
	}
	hdr := mem[off : off+guardOffset]
	*(*uintptr)(unsafe.Pointer(&hdr[0])) = base // a main stack is its own header
	t := &Thread{
		mem:   mem,
		base:  base,
		names: hdr[argOffset:],
		outs:  (*[MaxDepth + 1]OutSlot)(unsafe.Pointer(&hdr[outsOffset])),
		ctx:   (*callCtx)(unsafe.Pointer(&hdr[ctxOffset])),

		workers: (*uintptr)(unsafe.Pointer(&hdr[compileWorkersOffset])),
		wake:    make(chan struct{}, 1),
	}
	t.ctx.stackTop = base + nativeStackSize
	t.pin.Pin(t)
	t.ctx.thread = t
	return t
}

// Call0 to Call6 run fn with their arguments on this thread's native stack
// and return its result, serving exits to Go until it returns.
//
// An argument may be Go memory, as uintptr(unsafe.Pointer(p)) written in the
// call's argument list: Go code that runs during an exit can move the
// goroutine's stack, so the compiler puts what p points to on the heap, and
// keeps it alive until the call returns (go:uintptrescapes, as cgo's calls
// do). Converted anywhere else, p gets neither. Plain integers cost nothing
// (a go:uintptrescapes function isn't inlined, which costs 0.3 ns).

//go:uintptrescapes
func (t *Thread) Call0(fn uintptr) uintptr { return t.call(fn, 0, 0, 0, 0, 0, 0) }

//go:uintptrescapes
func (t *Thread) Call1(fn, a0 uintptr) uintptr { return t.call(fn, a0, 0, 0, 0, 0, 0) }

//go:uintptrescapes
func (t *Thread) Call2(fn, a0, a1 uintptr) uintptr { return t.call(fn, a0, a1, 0, 0, 0, 0) }

//go:uintptrescapes
func (t *Thread) Call3(fn, a0, a1, a2 uintptr) uintptr { return t.call(fn, a0, a1, a2, 0, 0, 0) }

//go:uintptrescapes
func (t *Thread) Call4(fn, a0, a1, a2, a3 uintptr) uintptr {
	return t.call(fn, a0, a1, a2, a3, 0, 0)
}

//go:uintptrescapes
func (t *Thread) Call5(fn, a0, a1, a2, a3, a4 uintptr) uintptr {
	return t.call(fn, a0, a1, a2, a3, a4, 0)
}

//go:uintptrescapes
func (t *Thread) Call6(fn, a0, a1, a2, a3, a4, a5 uintptr) uintptr {
	return t.call(fn, a0, a1, a2, a3, a4, a5)
}

// call is every call: it runs an outermost call itself, which saves a call
// on the hot path. Its arguments must not be Go memory (see Call0).
func (t *Thread) call(fn, a0, a1, a2, a3, a4, a5 uintptr) uintptr {
	c := t.ctx
	c.fn, c.a0, c.a1, c.a2, c.a3, c.a4, c.a5 = fn, a0, a1, a2, a3, a4, a5
	if t.Depth != 0 || t.Broken {
		return t.runNested()
	}
	// Outermost call: from the top of the native stack.
	c.stackTop = t.base + nativeStackSize
	t.Depth = 1
	returned := false
	defer func() {
		if !returned {
			t.abandon()
		}
	}()
	enterNativeSyscall(c)
	returned = true
	t.Depth = 0
	return c.ret
}

// runNested runs a call made while another is suspended in an exit (a host
// function calling back into wasm): it continues below the suspended frames.
func (t *Thread) runNested() uintptr {
	if t.Broken {
		panic("watigo: native stack is unusable after an abandoned call")
	}
	// Calls into wasm, which Store.Enter begins, stop at MaxDepth with
	// ErrTooDeep. The other calls, such as Memory.Data or a lookup by name
	// from a host function at MaxDepth, run no wasm and call no host
	// function: they go one deeper, as no call can be nested in them.
	if t.Depth > MaxDepth {
		panic(ErrTooDeep)
	}
	c := t.ctx
	sp, top := c.nativeSP, c.stackTop
	c.stackTop = sp
	t.Depth++
	returned := false
	defer func() {
		if !returned {
			t.abandon()
		}
	}()
	enterNativeSyscall(c)
	returned = true
	t.Depth--
	// The suspended call resumes from sp; a call nested in it later starts
	// there too.
	c.nativeSP, c.stackTop = sp, top
	return c.ret
}

// abandon runs when a panic or runtime.Goexit leaves a call on t before it
// returns: a panic in Go code that runs during an exit and isn't a host
// function's own. (A blob panic ends the process: see exitAbort.) The call's native frames are
// never resumed, and wasmtime's state, on the stack and in the store, still
// refers to them. So t is Broken, every call it is nested in is abandoned
// too (hostCall), and the store is closed once none is left.
func (t *Thread) abandon() {
	t.Broken = true
	t.Depth--
	if s := t.Store; s != nil {
		s.abandon(t.Depth)
	}
}

func (t *Thread) handleExit() uintptr {
	c := t.ctx
	switch c.kind {
	case exitMmap:
		size := int(c.x0)
		b, err := mapMem(uintptr(size))
		if err != nil {
			return 0
		}
		p := addrOf(b)
		mappingsMu.Lock()
		mappings[p] = b
		mappingsMu.Unlock()
		return p
	case exitMunmap:
		// Every mapping in the range: dlmalloc merges segments that happen
		// to be adjacent, and frees them together.
		start, end := c.x0, c.x0+c.x1
		var freed [][]byte
		mappingsMu.Lock()
		for base, b := range mappings {
			if start <= base && base < end {
				freed = append(freed, b)
				delete(mappings, base)
			}
		}
		mappingsMu.Unlock()
		for _, b := range freed {
			unmapMem(b)
		}
		return 0
	case exitPublish, exitUnpublish:
		if c.x1 == 0 {
			return 0 // a component without code of its own
		}
		start := alignDown(c.x0, pageSize)
		end := alignUp(c.x0+c.x1, pageSize)
		region := unsafe.Slice((*byte)(NativePtr(start)), end-start)
		pr := protRead | protWrite
		if c.kind == exitPublish {
			pr = protRead | protExec
		}
		if err := protectMem(region, pr); err != nil {
			return 1
		}
		if c.kind == exitPublish {
			flushICache(start, end)
		}
		return 0
	case exitVM:
		return vmOp(c.x0, c.x1, c.x2, prot(c.x3))
	case exitWait:
		t.park(c.x0, uint32(c.x1))
		return 0
	case exitWake:
		unpark(c.x0)
		return 0
	case exitParallel:
		// Read before the nested calls, which reuse the context.
		return t.runParallel(c.x0, int(c.x1))
	case exitAbort:
		// A blob panic ends the process, as one in wasmtime built with
		// panic = "abort" does: nothing unwinds, so a lock the panicking
		// code held stays held, and what it was changing stays half
		// changed, in the store and in state all stores share (the
		// allocator, the engine's registries). Going on would hang, or
		// run on corrupt state.
		msg := string(unsafe.Slice((*byte)(NativePtr(c.x0)), c.x1))
		if c.x2 != 0 {
			fatal("wasmtime: wasm accessed memory it shouldn't have: " + msg)
		}
		fatal("watigo: the wasmtime blob panicked: " + msg)
	}
	panic(fmt.Sprintf("watigo: unknown exit kind %d", c.kind))
}

// fatal ends the process with msg: a panic no one can recover, in a
// goroutine of its own, while this one waits.
func fatal(msg string) {
	go panic(msg)
	select {}
}

// SetCompileWorkers lets compile calls on t use up to n native stacks at
// once (blob/src/parallel.rs): t's and n-1 others. 0 or 1 compiles on t
// alone. ReleaseThread resets it.
func (t *Thread) SetCompileWorkers(n int) {
	*t.workers = uintptr(max(n, 0))
}

// runParallel serves exitParallel: wg_parallel_work(job) on workers native
// stacks at once, t's included, nested in the suspended call. The job lives
// on t's native stack, so it waits for every worker, even if t's own work
// panics; a worker's panic is raised on t afterwards.
func (t *Thread) runParallel(job uintptr, workers int) uintptr {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failed any
	for range workers - 1 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Without memory for another native stack, the other threads
			// do this one's share of the job.
			w := func() (w *Thread) {
				defer func() { recover() }()
				return AcquireThread()
			}()
			if w == nil {
				return
			}
			defer ReleaseThread(w)
			defer func() {
				if v := recover(); v != nil {
					mu.Lock()
					if failed == nil {
						failed = v
					}
					mu.Unlock()
				}
			}()
			w.Call1(Sym.ParallelWork, job)
		}()
	}
	func() {
		defer wg.Wait()
		t.Call1(Sym.ParallelWork, job)
	}()
	if failed != nil {
		t.Broken = true
		panic(failed)
	}
	return 0
}

// Host function ids: the high bits say whose they are.
const (
	ComponentHostFn = 1 << 63 // component host functions, by id
	ResourceDropFn  = 1 << 62 // Go resources' destructors
)

// Hooks are set at init by the packages that serve host calls.
var Hooks struct {
	// CoreCall runs core module host function id (watigo).
	CoreCall func(t *Thread, caller, id uintptr, vals []ValRaw) error
	// ComponentCall runs component host function id (component).
	ComponentCall func(t *Thread, frame, id uintptr) error
	// ResourceDrop runs when a guest drops a Go resource (component).
	ResourceDrop func(t *Thread, rep uint32) error
	// Panicked runs after a host function panicked, before the guest traps
	// (component: its borrows end).
	Panicked func(t *Thread, id uintptr)
	// Trap makes the error for a trap: code is wasmtime's, or TrapHostPanic
	// for a panic in a host function, with its value and stack (watigo).
	Trap func(code int, msg string, panicked any, stack []byte) error
	// Interrupted returns err, the error of a call that the context error
	// cause may have interrupted, with cause added if it did (watigo).
	Interrupted func(err, cause error) error
}

// TrapHostPanic is the trap code of a panic in a host function.
const TrapHostPanic = -1

func (t *Thread) hostCall(caller, funcID, vals uintptr, n int) (rc uintptr) {
	s := t.Store
	if s == nil {
		panic("watigo: host call without an active store")
	}
	obs := s.Observer
	var ctx context.Context
	if obs != nil {
		ctx = s.Context(t.Depth)
		obs.EnterHost(ctx)
	}
	// A panic in a host function traps the guest: the call into the guest
	// returns it as a trap. (returned: no recover call when there is none.)
	returned := false
	defer func() {
		if obs != nil {
			obs.ExitHost(ctx)
		}
		if !returned {
			r := recover()
			if t.Broken {
				// A call the host function made was abandoned, so this
				// one is: its native frames are gone with the stack.
				// (r is nil for runtime.Goexit, which goes on by itself.)
				if r != nil {
					panic(r)
				}
				return
			}
			t.hostPanicked(funcID, r)
			rc = 1
		}
	}()
	var err error
	switch {
	case funcID&ComponentHostFn != 0:
		err = Hooks.ComponentCall(t, caller, funcID&^ComponentHostFn)
	case funcID&ResourceDropFn != 0:
		err = Hooks.ResourceDrop(t, uint32(*(*uint64)(NativePtr(vals))))
	default:
		err = Hooks.CoreCall(t, caller, funcID, unsafe.Slice((*ValRaw)(NativePtr(vals)), n))
	}
	returned = true
	if t.Broken {
		// The host function recovered the panic of an abandoned call it
		// made: this call can't resume either.
		panic(errAbandoned)
	}
	if err != nil {
		t.Store.Pending = err
		return 1
	}
	return 0
}

var errAbandoned = errors.New("watigo: a call into wasm was abandoned by a panic, and with it the calls it was nested in")

func (t *Thread) hostPanicked(funcID uintptr, r any) {
	if funcID&ComponentHostFn != 0 && Hooks.Panicked != nil {
		Hooks.Panicked(t, funcID&^ComponentHostFn)
	}
	t.Store.Pending = Hooks.Trap(TrapHostPanic, fmt.Sprintf("host function panicked: %v", r), r, debug.Stack())
}

// Mappings is the number of native memory mappings the blob holds, for
// tests that check memory is freed.
func Mappings() int {
	mappingsMu.Lock()
	defer mappingsMu.Unlock()
	return len(mappings)
}

// MappedBytes is the size of the native memory handed out to the blob, for
// tests: the allocator's, and the accessible part of wasmtime's
// reservations (linear memories, GC heaps and code).
func MappedBytes() int {
	mappingsMu.Lock()
	n := 0
	for _, m := range mappings {
		n += len(m)
	}
	mappingsMu.Unlock()
	return n + vmUsedBytes()
}

// PooledThreads is the number of native stacks in the pool, for tests.
func PooledThreads() int {
	threadsMu.Lock()
	defer threadsMu.Unlock()
	return len(threads)
}

// BuildID is the blob's build id (blob/build_id.rs), which the artifacts
// it makes are tagged with: it loads no others. The blob must be loaded.
func BuildID() string {
	buildID.once.Do(func() {
		t := AcquireThread()
		defer ReleaseThread(t)
		out := t.Out()
		p := t.Call1(Sym.BuildID, out.Addr())
		buildID.id = string(unsafe.Slice((*byte)(NativePtr(p)), out[0]))
		version := func(cpuFeatures uint64) string {
			h := sha256.New()
			fmt.Fprintf(h, "%s\x00%s\x00%x\x00%t", buildID.id, NativeTarget, cpuFeatures, SignalTraps)
			return hex.EncodeToString(h.Sum(nil)[:16])
		}
		buildID.version = version(theHostTable.cpuFeatures)
		buildID.baselineVersion = version(0)
	})
	return buildID.id
}

// HostCPUFeatures reports the optional CPU features this host has, of
// those wasmtime asks about, as a bitmask (cpu_*.go). Load must have run.
func HostCPUFeatures() uint64 { return theHostTable.cpuFeatures }

// ArtifactVersion identifies the artifacts this process's engines make and
// load: by the blob's build id, the target, the CPU features they may use
// (this host's, or with baseline none beyond the architecture's), and
// whether they trap with signals. Artifacts of another version may not
// load. The blob must be loaded.
func ArtifactVersion(baseline bool) string {
	BuildID()
	if baseline {
		return buildID.baselineVersion
	}
	return buildID.version
}

var buildID struct {
	once                         sync.Once
	id, version, baselineVersion string
}
