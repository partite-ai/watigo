package wasi

import (
	"os"
	"testing"
)

// openTestTerminal opens the process's console, closed when the test ends.
func openTestTerminal(t *testing.T) *os.File {
	t.Helper()
	f, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no console: %v", err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}
