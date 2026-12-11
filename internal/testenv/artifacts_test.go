//go:build (arm64 || amd64) && (darwin || linux || windows) && !watigo_nocompiler

package testenv_test

import (
	"bytes"
	"os"
	"runtime"
	"sync"
	"testing"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/internal/testenv"
)

// Compiling on several threads makes the test components' artifacts, which
// TestWriteArtifacts compiles on one, byte for byte. Several engines compile
// at once, each on as many threads as there are cores: more threads than
// cores share the blob's allocator, whose lock parks waiting threads.
func TestParallelArtifacts(t *testing.T) {
	const engines = 4
	var wg sync.WaitGroup
	for range engines {
		e, err := watigo.NewEngine(watigo.WithBaselineCPU(), watigo.WithParallelCompilation(runtime.NumCPU()))
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close()
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, name := range testenv.Components {
				wasm, err := os.ReadFile(testenv.Path(name + ".wasm"))
				if err != nil {
					t.Error(err)
					return
				}
				got, err := component.Precompile(e, wasm)
				if err != nil {
					t.Error(err)
					return
				}
				want, err := os.ReadFile(testenv.CWasm(name))
				if err != nil {
					t.Error(err)
					return
				}
				if !bytes.Equal(got, want) {
					t.Errorf("%s: artifact differs from one compiled on one thread", name)
				}
			}
		}()
	}
	wg.Wait()
}

// TestWriteArtifacts regenerates the precompiled test components the
// runtime-only build uses, for one architecture:
//
//	WATIGO_WRITE_ARTIFACTS=1 go test -run TestWriteArtifacts ./internal/testenv
//	WATIGO_WRITE_ARTIFACTS=1 GOARCH=amd64 go test -run TestWriteArtifacts ./internal/testenv
func TestWriteArtifacts(t *testing.T) {
	if os.Getenv("WATIGO_WRITE_ARTIFACTS") == "" {
		t.Skip("set WATIGO_WRITE_ARTIFACTS=1 to regenerate the test components' artifacts")
	}
	// For the baseline CPU: the artifacts load on every host of the
	// architecture.
	e, err := watigo.NewEngine(watigo.WithBaselineCPU())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	for _, name := range testenv.Components {
		wasm, err := os.ReadFile(testenv.Path(name + ".wasm"))
		if err != nil {
			t.Fatal(err)
		}
		art, err := component.Precompile(e, wasm)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(testenv.CWasm(name), art, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: wrote %d bytes", name, len(art))
	}
}
