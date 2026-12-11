//go:build (arm64 || amd64) && (darwin || linux || windows) && !watigo_nocompiler

package watigo

import (
	"bytes"
	"sync"
	"testing"
)

func TestCacheMissCompilesAndSaves(t *testing.T) {
	e, c := cachedEngine(t)
	wasm := readFile(t, "internal/testdata/basic.wasm")
	for i := range 2 {
		m, err := e.CompileModule(wasm)
		if err != nil {
			t.Fatal(err)
		}
		if !hasExport(m, "add") {
			t.Fatal("the module lacks its export add")
		}
		m.Close()
		if gets, puts := c.counts(); gets != i+1 || puts != 1 {
			t.Fatalf("after compile %d: %d gets, %d puts; want %d, 1", i+1, gets, puts, i+1)
		}
	}
}

func TestCacheReplacesBadArtifact(t *testing.T) {
	e, c := cachedEngine(t)
	wasm := readFile(t, "internal/testdata/basic.wasm")
	c.Put(e.ArtifactVersion(), moduleKey(wasm), []byte("not an artifact"))
	m, err := e.CompileModule(wasm)
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
	b, _ := c.Get(nil, e.ArtifactVersion(), moduleKey(wasm))
	if _, err := e.DeserializeModule(b); err != nil {
		t.Fatalf("the bad artifact wasn't replaced: %v", err)
	}
}

func TestCachePrecompile(t *testing.T) {
	e, c := cachedEngine(t)
	wasm := readFile(t, "internal/testdata/basic.wasm")
	a, err := e.Precompile(wasm)
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.Precompile(wasm)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("the second Precompile didn't return the saved artifact")
	}
	if _, puts := c.counts(); puts != 1 {
		t.Fatalf("%d puts, want 1", puts)
	}
}

// What Precompile returns is the caller's, whether it was compiled or came
// from the cache: changing it doesn't change what the cache holds.
func TestCachePrecompileDoesNotShare(t *testing.T) {
	e, c := cachedEngine(t)
	wasm := readFile(t, "internal/testdata/basic.wasm")
	saved := func() []byte {
		b, _ := c.Get(nil, e.ArtifactVersion(), moduleKey(wasm))
		return b
	}
	for _, how := range []string{"compiled", "cached"} {
		a, err := e.Precompile(wasm)
		if err != nil {
			t.Fatal(err)
		}
		want := bytes.Clone(a)
		clear(a)
		if !bytes.Equal(saved(), want) {
			t.Fatalf("clearing the %s artifact changed the cache's", how)
		}
	}
}

func TestCacheCompilesOnceConcurrently(t *testing.T) {
	e, c := cachedEngine(t)
	wasm := readFile(t, "internal/testdata/basic.wasm")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			m, err := e.CompileModule(wasm)
			if err != nil {
				t.Error(err)
				return
			}
			m.Close()
		})
	}
	wg.Wait()
	if _, puts := c.counts(); puts != 1 {
		t.Fatalf("%d puts, want 1", puts)
	}
}
