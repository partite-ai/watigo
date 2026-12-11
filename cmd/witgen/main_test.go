package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// generate runs witgen on wit into a package inside this module, which it
// builds, and returns the generated Go source.
func generate(t *testing.T, wit string) string {
	t.Helper()
	if _, err := exec.LookPath("wasm-tools"); err != nil {
		t.Skip("needs wasm-tools")
	}
	in := filepath.Join(t.TempDir(), "x.wit")
	if err := os.WriteFile(in, []byte(wit), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := os.MkdirTemp(".", "gentest-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(out) })
	if err := run(in, out, "github.com/partite-ai/watigo/cmd/witgen/"+filepath.Base(out)); err != nil {
		t.Fatal(err)
	}
	if b, err := exec.Command("go", "vet", "./"+out+"/...").CombinedOutput(); err != nil {
		t.Fatalf("the generated code doesn't build: %v\n%s", err, b)
	}
	var src strings.Builder
	filepath.WalkDir(out, func(p string, d os.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(p, ".go") {
			b, _ := os.ReadFile(p)
			src.Write(b)
		}
		return nil
	})
	return src.String()
}

// A variant case, enum case or flag whose Go name a type has, or another
// member has, gets a "_": the type keeps its name.
func TestMemberNameCollisions(t *testing.T) {
	src := generate(t, `package x:y;

interface i {
  record shape-circle { r: f64 }
  variant shape { circle(f64), square }
  enum mode-a { x }
  enum mode { a, b }
  flags perm-r { w }
  flags perm { r }
  f: func(s: shape, c: shape-circle, m: mode, n: mode-a, p: perm, q: perm-r) -> u32;
}
`)
	for _, want := range []string{
		"type ShapeCircle struct",  // the record
		"type ShapeCircle_ struct", // the case
		"type ModeA uint8",
		"ModeA_ Mode = iota",
		"type PermR uint8",
		"PermR_ Perm = 1 << iota",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("no %q", want)
		}
	}
}

// Two types, or a type and a resource's generated names, with one Go name
// are an error, naming both.
func TestTypeNameCollision(t *testing.T) {
	if _, err := exec.LookPath("wasm-tools"); err != nil {
		t.Skip("needs wasm-tools")
	}
	in := filepath.Join(t.TempDir(), "x.wit")
	os.WriteFile(in, []byte(`package x:y;

interface i {
  resource counter;
  record counter-resource { n: u32 }
}
`), 0o644)
	err := run(in, t.TempDir(), "example.com/x")
	if err == nil || !strings.Contains(err.Error(), "CounterResource") {
		t.Fatalf("got %v, want an error naming CounterResource", err)
	}
}
