//go:build (arm64 || amd64) && (darwin || linux || windows)

package rt

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"unsafe"
)

// A thread a call was abandoned on is freed when released: its stack
// unmapped, after the blob freed its allocation cache (filled here by an
// engine's allocations), rather than kept forever.
func TestBrokenThreadFreed(t *testing.T) {
	if err := Load(); err != nil {
		t.Fatal(err)
	}
	th := AcquireThread()
	engine(th)
	th.Broken = true
	ReleaseThread(th)
	if th.mem != nil {
		t.Fatal("the stack is still mapped")
	}
	ReleaseThread(th) // again: nothing happens
	// The blob is fine.
	th = AcquireThread()
	defer ReleaseThread(th)
	engine(th)
}

// engine makes an engine for the host on th, and frees it.
func engine(th *Thread) {
	tp, tl := th.NativeStr("")
	out := th.Out()
	if p := th.Call6(Sym.EngineNew, tp, tl, 0, 0, 1, out.Addr()); p != 0 {
		th.Call1(Sym.EngineFree, p)
	} else {
		TakeError(th, out[0])
	}
}

// What only relocation writes is read-only.
func TestRelocatedDataReadOnly(t *testing.T) {
	if err := Load(); err != nil {
		t.Fatal(err)
	}
	if BlobStats.ReadOnlyAfterRelocation == 0 && pageSize <= 16<<10 {
		t.Error("no read-only data after relocation")
	}
}

// A blob panic ends the process: nothing unwinds in
// the blob, so going on could hang on a lock it held. The panic runs in a
// child process, which must die with the message, out of reach of the
// recover here.
func TestBlobPanicIsFatal(t *testing.T) {
	const msg = "blob test panic"
	if os.Getenv("WATIGO_TEST_BLOB_PANIC") == "1" {
		if err := Load(); err != nil {
			t.Fatal(err)
		}
		th := AcquireThread()
		b := []byte(msg)
		c := th.ctx
		c.kind, c.x0, c.x1, c.x2 = exitAbort, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), 0
		defer func() { recover() }()
		th.handleExit()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestBlobPanicIsFatal$", "-test.count=1")
	cmd.Env = append(os.Environ(), "WATIGO_TEST_BLOB_PANIC=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("the child process survived a blob panic:\n%s", out)
	}
	if !strings.Contains(string(out), "watigo: the wasmtime blob panicked: "+msg) {
		t.Fatalf("the child process didn't die with the panic's message:\n%s", out)
	}
}
