//go:build (arm64 || amd64) && (darwin || linux || windows)

package watigo

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"regexp"
	"sync"
	"testing"

	"github.com/partite-ai/watigo/internal/rt"
)

// memCache is a Cache in memory, counting what's asked of it.
type memCache struct {
	mu         sync.Mutex
	m          map[string][]byte
	gets, puts int
}

func (c *memCache) Get(dst []byte, version, key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gets++
	b, ok := c.m[version+"/"+key]
	return append(dst, b...), ok
}

func (c *memCache) Put(version, key string, artifact []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.puts++
	if c.m == nil {
		c.m = map[string][]byte{}
	}
	c.m[version+"/"+key] = artifact
}

func (c *memCache) counts() (gets, puts int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gets, c.puts
}

func cachedEngine(t *testing.T) (*Engine, *memCache) {
	t.Helper()
	c := &memCache{}
	e, err := NewEngine(WithCache(c))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	return e, c
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func moduleKey(wasm []byte) string {
	sum := sha256.Sum256(wasm)
	return "module-" + hex.EncodeToString(sum[:])
}

func hasExport(m *Module, name string) bool {
	for _, x := range m.Exports() {
		if x.Name == name {
			return true
		}
	}
	return false
}

func TestArtifactVersion(t *testing.T) {
	e, err := engine()
	if err != nil {
		t.Fatal(err)
	}
	v := e.ArtifactVersion()
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(v) {
		t.Fatalf("ArtifactVersion = %q", v)
	}
	if !regexp.MustCompile(`^watigo-[0-9a-f]{32}$`).MatchString(rt.BuildID()) {
		t.Fatalf("BuildID = %q", rt.BuildID())
	}
}

// A cached artifact loads in a build without the compiler, as in one with.
func TestCacheHit(t *testing.T) {
	e, c := cachedEngine(t)
	wasm := readFile(t, "internal/testdata/basic.wasm")
	c.Put(e.ArtifactVersion(), moduleKey(wasm), readFile(t, cwasm("basic")))
	m, err := e.CompileModule(wasm)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if !hasExport(m, "add") {
		t.Fatal("the module lacks its export add")
	}
	if _, puts := c.counts(); puts != 1 {
		t.Fatalf("%d puts, want only the test's", puts)
	}
}

func TestCacheMissWithoutCompiler(t *testing.T) {
	if HasCompiler {
		t.Skip("the build has the compiler")
	}
	e, _ := cachedEngine(t)
	if _, err := e.CompileModule(readFile(t, "internal/testdata/basic.wasm")); !errors.Is(err, ErrNoCompiler) {
		t.Fatalf("CompileModule: %v, want ErrNoCompiler", err)
	}
}

// An artifact tagged with another build's id doesn't load: wasmtime's own
// version, which our patches don't change, isn't what's checked.
func TestArtifactOfOtherBuild(t *testing.T) {
	e, err := engine()
	if err != nil {
		t.Fatal(err)
	}
	art := readFile(t, cwasm("basic"))
	if _, err := e.DeserializeModule(art); err != nil {
		t.Fatalf("the artifact doesn't load: %v", err)
	}
	id := []byte(rt.BuildID())
	i := bytes.Index(art, id)
	if i < 0 {
		t.Fatal("the artifact isn't tagged with the build id")
	}
	other := bytes.Clone(art)
	other[i+len(id)-1] ^= 1 // still a hex digit's worth of difference
	if _, err := e.DeserializeModule(other); err == nil {
		t.Fatal("an artifact of another build loaded")
	}
}
