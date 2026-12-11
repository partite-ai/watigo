//go:build (arm64 || amd64) && (darwin || linux)

package rt

import "syscall"

// Native memory, through mmap.

// mapMem maps size bytes of zeroed read/write memory.
func mapMem(size uintptr) ([]byte, error) {
	return syscall.Mmap(-1, 0, int(size), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
}

// mapAligned maps size bytes of zeroed read/write memory at an address
// aligned to align (a power of two), returning the whole mapping, for
// unmapMem, and the aligned address. It maps size+align bytes; the part
// outside the window is never touched, so costs only address space.
func mapAligned(size, align uintptr) (mem []byte, base uintptr, err error) {
	mem, err = mapMem(size + align)
	if err != nil {
		return nil, 0, err
	}
	return mem, alignUp(addrOf(mem), align), nil
}

func unmapMem(b []byte) error { return syscall.Munmap(b) }

// protectMem sets the protection of b, which is page aligned.
func protectMem(b []byte, p prot) error { return syscall.Mprotect(b, unixProt(p)) }

func unixProt(p prot) int {
	var mp int
	if p&protRead != 0 {
		mp |= syscall.PROT_READ
	}
	if p&protWrite != 0 {
		mp |= syscall.PROT_WRITE
	}
	if p&protExec != 0 {
		mp |= syscall.PROT_EXEC
	}
	return mp
}

// reserveMem maps size bytes of zeroed memory with protection p. With no
// access, it costs only address space until commitMem makes part of it
// accessible.
func reserveMem(size uintptr, p prot) ([]byte, error) {
	return syscall.Mmap(-1, 0, int(size), unixProt(p), syscall.MAP_ANON|syscall.MAP_PRIVATE)
}

// commitMem sets the protection of b, part of a reserveMem mapping. Pages
// are backed by memory when first touched.
func commitMem(b []byte, p prot) error { return protectMem(b, p) }

// resetMem makes b, part of a reserveMem mapping, zero pages with
// protection p. On Linux madvise drops the pages, which then read as zero;
// elsewhere they're cleared. (Wasmtime uses this only for copy-on-write
// images and the pooling allocator, which watigo doesn't enable.)
func resetMem(b []byte, p prot) error {
	if dropPages(b) {
		return protectMem(b, p)
	}
	if err := protectMem(b, protRead|protWrite); err != nil {
		return err
	}
	clear(b)
	return protectMem(b, p)
}
