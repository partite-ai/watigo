//go:build (arm64 || amd64) && windows

package rt

import (
	"syscall"
	"unsafe"
)

// Native memory, through VirtualAlloc.

var (
	kernel32           = syscall.NewLazyDLL("kernel32.dll")
	procVirtualAlloc   = kernel32.NewProc("VirtualAlloc")
	procVirtualFree    = kernel32.NewProc("VirtualFree")
	procVirtualProtect = kernel32.NewProc("VirtualProtect")
	procVirtualQuery   = kernel32.NewProc("VirtualQuery")
)

// MEMORY_BASIC_INFORMATION, 64-bit.
type memoryBasicInformation struct {
	BaseAddress       uintptr
	AllocationBase    uintptr
	AllocationProtect uint32
	PartitionID       uint16
	_                 uint16
	RegionSize        uintptr
	State             uint32
	Protect           uint32
	Type              uint32
	_                 uint32
}

const (
	_MEM_COMMIT   = 0x1000
	_MEM_RESERVE  = 0x2000
	_MEM_DECOMMIT = 0x4000
	_MEM_RELEASE  = 0x8000

	_PAGE_NOACCESS          = 0x01
	_PAGE_READONLY          = 0x02
	_PAGE_READWRITE         = 0x04
	_PAGE_EXECUTE_READ      = 0x20
	_PAGE_EXECUTE_READWRITE = 0x40
)

func virtualAlloc(addr, size uintptr, typ, protect uint32) (uintptr, error) {
	p, _, err := procVirtualAlloc.Call(addr, size, uintptr(typ), uintptr(protect))
	if p == 0 {
		return 0, err
	}
	return p, nil
}

// mapMem maps size bytes of zeroed read/write memory.
func mapMem(size uintptr) ([]byte, error) {
	p, err := virtualAlloc(0, size, _MEM_COMMIT|_MEM_RESERVE, _PAGE_READWRITE)
	if err != nil {
		return nil, err
	}
	return unsafe.Slice((*byte)(NativePtr(p)), size), nil
}

// mapAligned maps size bytes of zeroed read/write memory at an address
// aligned to align (a power of two), returning the whole mapping, for
// unmapMem, and the aligned address. It reserves size+align bytes and
// commits only the aligned window: Windows charges committed memory
// whether or not it is touched.
func mapAligned(size, align uintptr) (mem []byte, base uintptr, err error) {
	p, err := virtualAlloc(0, size+align, _MEM_RESERVE, _PAGE_NOACCESS)
	if err != nil {
		return nil, 0, err
	}
	base = alignUp(p, align)
	if _, err := virtualAlloc(base, size, _MEM_COMMIT, _PAGE_READWRITE); err != nil {
		procVirtualFree.Call(p, 0, _MEM_RELEASE)
		return nil, 0, err
	}
	return unsafe.Slice((*byte)(NativePtr(p)), size+align), base, nil
}

// unmapMem frees a mapping made by mapMem or mapAligned: all of it.
func unmapMem(b []byte) error {
	if r, _, err := procVirtualFree.Call(addrOf(b), 0, _MEM_RELEASE); r == 0 {
		return err
	}
	return nil
}

// protectMem sets the protection of b, which is page aligned. It may span
// mappings, which dlmalloc merges when they happen to be adjacent: unlike
// mprotect, VirtualProtect doesn't cross allocations, so it goes region by
// region.
func protectMem(b []byte, p prot) error { return protectRegions(b, p, false) }

func winProt(p prot) uint32 {
	switch p {
	case 0:
		return _PAGE_NOACCESS
	case protRead:
		return _PAGE_READONLY
	case protRead | protWrite:
		return _PAGE_READWRITE
	case protRead | protExec:
		return _PAGE_EXECUTE_READ
	default:
		return _PAGE_EXECUTE_READWRITE
	}
}

// protectRegions sets the protection of each region of b. With
// committedOnly, it skips regions that are only reserved.
func protectRegions(b []byte, p prot, committedOnly bool) error {
	wp := uintptr(winProt(p))
	for addr, end := addrOf(b), addrOf(b)+uintptr(len(b)); addr < end; {
		var mbi memoryBasicInformation
		if r, _, err := procVirtualQuery.Call(addr, uintptr(unsafe.Pointer(&mbi)), unsafe.Sizeof(mbi)); r == 0 {
			return err
		}
		n := min(end, mbi.BaseAddress+mbi.RegionSize) - addr
		if committedOnly && mbi.State != _MEM_COMMIT {
			addr += n
			continue
		}
		var old uint32
		if r, _, err := procVirtualProtect.Call(addr, n, wp, uintptr(unsafe.Pointer(&old))); r == 0 {
			return err
		}
		addr += n
	}
	return nil
}

// reserveMem reserves size bytes of address space. With no access it
// commits nothing: commitMem commits what is made accessible. Otherwise it
// commits it all, zeroed, with protection p.
func reserveMem(size uintptr, p prot) ([]byte, error) {
	typ := uint32(_MEM_RESERVE)
	if p != 0 {
		typ |= _MEM_COMMIT
	}
	a, err := virtualAlloc(0, size, typ, winProt(p))
	if err != nil {
		return nil, err
	}
	return unsafe.Slice((*byte)(NativePtr(a)), size), nil
}

// commitMem sets the protection of b, part of a reserveMem mapping:
// committing it (zeroed where it wasn't committed) to make it accessible,
// or making its committed pages inaccessible, as mprotect would, keeping
// their contents.
func commitMem(b []byte, p prot) error {
	if p == 0 {
		return protectRegions(b, 0, true)
	}
	_, err := virtualAlloc(addrOf(b), uintptr(len(b)), _MEM_COMMIT, winProt(p))
	return err
}

// resetMem makes b, part of a reserveMem mapping, fresh zero pages with
// protection p: decommitted, and committed again if accessible.
func resetMem(b []byte, p prot) error {
	if r, _, err := procVirtualFree.Call(addrOf(b), uintptr(len(b)), _MEM_DECOMMIT); r == 0 {
		return err
	}
	if p == 0 {
		return nil
	}
	return commitMem(b, p)
}
