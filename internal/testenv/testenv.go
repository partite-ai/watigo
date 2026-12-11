//go:build (arm64 || amd64) && (darwin || linux || windows)

// Package testenv finds and loads the test programs in internal/testdata,
// for tests of any package.
package testenv

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/internal/rt"
)

// Dir is internal/testdata: $WATIGO_TESTDATA if set, as when test
// binaries run on another machine, else found from this source file.
var Dir = func() string {
	if d := os.Getenv("WATIGO_TESTDATA"); d != "" {
		return d
	}
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "testdata")
}()

// Path is the path of file name in internal/testdata.
func Path(name string) string { return filepath.Join(Dir, name) }

// CWasm is the path of test program name precompiled for this
// architecture.
func CWasm(name string) string { return Path(name + rt.ArtifactSuffix + ".cwasm") }

// Engine is an engine shared by tests.
var Engine = sync.OnceValues(func() (*watigo.Engine, error) { return watigo.NewEngine() })

// MustEngine is Engine, failing t on error.
func MustEngine(t testing.TB) *watigo.Engine {
	t.Helper()
	e, err := Engine()
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// LoadComponent loads test component name: compiled from name.wasm when
// the build has the compiler, else its precompiled artifact.
func LoadComponent(e *watigo.Engine, name string) (*component.Component, error) {
	if watigo.HasCompiler {
		b, err := os.ReadFile(Path(name + ".wasm"))
		if err != nil {
			return nil, err
		}
		return component.Compile(e, b)
	}
	b, err := os.ReadFile(CWasm(name))
	if err != nil {
		return nil, err
	}
	return component.Deserialize(e, b)
}

// Component is LoadComponent, failing t on error.
func Component(t testing.TB, e *watigo.Engine, name string) *component.Component {
	t.Helper()
	c, err := LoadComponent(e, name)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Components are the test components with artifacts: the ones
// TestWriteArtifacts regenerates.
var Components = []string{"guest", "resguest", "worldguest", "wasicmd", "httpproxy", "sockcmd"}
