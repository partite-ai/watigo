//go:build (arm64 || amd64) && (darwin || linux || windows)

package cache_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/cache"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/internal/testenv"
)

var _ watigo.Cache = cache.Dir("")

func TestDir(t *testing.T) {
	d := cache.Dir(t.TempDir())
	if _, ok := d.Get(nil, "v1", "k"); ok {
		t.Fatal("an empty cache has an entry")
	}
	d.Put("v1", "k", []byte("one"))
	d.Put("v2", "k", []byte("two"))
	for v, want := range map[string]string{"v1": "one", "v2": "two"} {
		if b, ok := d.Get(nil, v, "k"); !ok || string(b) != want {
			t.Fatalf("Get(%s, k) = %q, %v; want %q", v, b, ok, want)
		}
	}
	d.Put("v1", "k", []byte("again"))
	if b, _ := d.Get(nil, "v1", "k"); string(b) != "again" {
		t.Fatalf("Put didn't replace the entry: %q", b)
	}
	// Get appends to dst, and leaves it alone on a miss.
	dst := make([]byte, 0, 64)
	if b, ok := d.Get(append(dst, "had "...), "v1", "k"); !ok || string(b) != "had again" || &b[0] != &dst[:1][0] {
		t.Fatalf("Get(dst) = %q, %v; want %q in dst", b, ok, "had again")
	}
	if b, ok := d.Get([]byte("had "), "v3", "k"); ok || string(b) != "had " {
		t.Fatalf("Get(dst) of nothing = %q, %v; want %q, false", b, ok, "had ")
	}
	// Each version is a directory, so an old one can be removed whole.
	if err := os.RemoveAll(filepath.Join(string(d), "v1")); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.Get(nil, "v1", "k"); ok {
		t.Fatal("the removed version's entry is still there")
	}
	// No temporary files are left behind.
	left, _ := filepath.Glob(filepath.Join(string(d), "*", ".tmp-*"))
	if len(left) > 0 {
		t.Fatalf("left behind: %v", left)
	}
}

// Put removes the temporary files a crashed writer left, but not one
// another writer may still be writing.
func TestDirRemovesStaleTemp(t *testing.T) {
	d := cache.Dir(t.TempDir())
	d.Put("v", "k", []byte("one"))
	stale := filepath.Join(string(d), "v", ".tmp-stale")
	fresh := filepath.Join(string(d), "v", ".tmp-fresh")
	for _, p := range []string{stale, fresh} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	d.Put("v", "k2", []byte("two"))
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("the stale temporary file is still there")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("Put removed a temporary file another writer may be writing")
	}
}

// Names that could reach outside the directory, or aren't watigo's, are
// neither read nor written.
func TestDirRejectsOtherNames(t *testing.T) {
	root := t.TempDir()
	d := cache.Dir(filepath.Join(root, "cache"))
	for _, name := range []string{"", "..", "../x", "a/b", `a\b`, "A", ".tmp-x"} {
		d.Put(name, "k", []byte("x"))
		d.Put("v", name, []byte("x"))
		if _, ok := d.Get(nil, name, "k"); ok {
			t.Errorf("Get(%q, k) found an entry", name)
		}
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 0 {
		t.Fatalf("wrote %d entries", len(entries))
	}
}

// A component compiled through a Dir is loaded from it by another engine.
func TestDirComponent(t *testing.T) {
	if !watigo.HasCompiler {
		t.Skip("the build lacks the compiler")
	}
	d := cache.Dir(t.TempDir())
	wasm, err := os.ReadFile(testenv.Path("guest.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	var saved []os.FileInfo
	for range 2 {
		e, err := watigo.NewEngine(watigo.WithCache(d))
		if err != nil {
			t.Fatal(err)
		}
		c, err := component.Compile(e, wasm)
		if err != nil {
			t.Fatal(err)
		}
		c.Close()
		files, _ := filepath.Glob(filepath.Join(string(d), e.ArtifactVersion(), "component-*.cwasm"))
		if len(files) != 1 {
			t.Fatalf("%d artifacts in the cache, want 1", len(files))
		}
		fi, err := os.Stat(files[0])
		if err != nil {
			t.Fatal(err)
		}
		saved = append(saved, fi)
		e.Close()
	}
	// A compile would have saved a new file in its place.
	if !os.SameFile(saved[0], saved[1]) {
		t.Fatal("the second engine compiled the component again")
	}
}
