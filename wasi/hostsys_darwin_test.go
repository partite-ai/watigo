package wasi

import (
	"bytes"
	"os"
	"syscall"
	"testing"
	"unsafe"
)

// openTestTerminal opens a pseudo-terminal's terminal end, closed when the
// test ends.
func openTestTerminal(t *testing.T) *os.File {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no pseudo-terminals: %v", err)
	}
	t.Cleanup(func() { m.Close() })
	var name [128]byte
	for _, req := range []struct {
		op  uintptr
		arg unsafe.Pointer
	}{
		{0x20007454, nil},                   // TIOCPTYGRANT
		{0x20007452, nil},                   // TIOCPTYUNLK
		{0x40807453, unsafe.Pointer(&name)}, // TIOCPTYGNAME
	} {
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, m.Fd(), req.op, uintptr(req.arg)); errno != 0 {
			t.Fatalf("ioctl %#x: %v", req.op, errno)
		}
	}
	s, err := os.OpenFile(string(name[:bytes.IndexByte(name[:], 0)]), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
