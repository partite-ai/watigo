//go:build (arm64 || amd64) && (darwin || linux || windows)

package rt

import (
	"slices"
	"sync"
	"unsafe"
)

// Virtual memory for wasmtime (blob/src/platform.rs, wasmtime_mmap_new and
// the rest): a linear memory reserves its whole range up front and grows by
// making more of it accessible, so it never moves and growing never copies.
// Keep the operations in sync with the blob's VM_* constants.
const (
	vmMap     = 0 // reserve size bytes, accessible with prot (none: reserved only)
	vmProtect = 1 // set the protection of part of a mapping, committing it if needed
	vmRemap   = 2 // replace part of a mapping with fresh zero pages with prot
	vmUnmap   = 3 // free a whole mapping
)

// A vmMapping is one reservation. used is how much of it, from its base,
// has been made accessible: wasmtime grows memories from the base and never
// shrinks them, so this is what the mapping costs in memory.
type vmMapping struct {
	mem  []byte // what reserveMem returned
	used uintptr
}

var (
	vmMu       sync.Mutex
	vmMappings []*vmMapping // by base address
)

// vmFind returns the index of the mapping holding addr, or -1. vmMu is
// held.
func vmFind(addr uintptr) int {
	i, found := slices.BinarySearchFunc(vmMappings, addr, func(m *vmMapping, a uintptr) int {
		switch base := addrOf(m.mem); {
		case a < base:
			return 1
		case a >= base+uintptr(len(m.mem)):
			return -1
		}
		return 0
	})
	if !found {
		return -1
	}
	return i
}

// vmOp runs a virtual-memory operation for the blob. vmMap returns the
// mapping's address, or 0 if it failed; the others return 0 on success.
func vmOp(op, addr, size uintptr, p prot) uintptr {
	switch op {
	case vmMap:
		b, err := reserveMem(size, p)
		if err != nil {
			return 0
		}
		m := &vmMapping{mem: b}
		if p != 0 {
			m.used = size
		}
		vmMu.Lock()
		i, _ := slices.BinarySearchFunc(vmMappings, addrOf(b), func(m *vmMapping, a uintptr) int {
			return compareAddr(addrOf(m.mem), a)
		})
		vmMappings = slices.Insert(vmMappings, i, m)
		vmMu.Unlock()
		return addrOf(b)
	case vmProtect:
		if err := commitMem(nativeBytes(addr, size), p); err != nil {
			return 1
		}
		if p != 0 {
			vmMu.Lock()
			if i := vmFind(addr); i >= 0 {
				m := vmMappings[i]
				m.used = max(m.used, addr+size-addrOf(m.mem))
			}
			vmMu.Unlock()
		}
		return 0
	case vmRemap:
		return errStatus(resetMem(nativeBytes(addr, size), p))
	case vmUnmap:
		vmMu.Lock()
		i := vmFind(addr)
		var m *vmMapping
		if i >= 0 && addrOf(vmMappings[i].mem) == addr && uintptr(len(vmMappings[i].mem)) == size {
			m = vmMappings[i]
			vmMappings = slices.Delete(vmMappings, i, i+1)
		}
		vmMu.Unlock()
		if m == nil {
			return 1 // wasmtime only frees whole mappings
		}
		return errStatus(unmapMem(m.mem))
	}
	return 1
}

// nativeBytes is native memory, size bytes at addr.
func nativeBytes(addr, size uintptr) []byte {
	return unsafe.Slice((*byte)(NativePtr(addr)), size)
}

// errStatus is err as the blob's status: 0 for success, 1 for failure.
func errStatus(err error) uintptr {
	if err != nil {
		return 1
	}
	return 0
}

func compareAddr(a, b uintptr) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// vmUsedBytes is how much of the reservations is accessible.
func vmUsedBytes() int {
	vmMu.Lock()
	defer vmMu.Unlock()
	n := 0
	for _, m := range vmMappings {
		n += int(m.used)
	}
	return n
}
