//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/partite-ai/watigo"
	"github.com/partite-ai/watigo/component"
	"github.com/partite-ai/watigo/internal/testenv"
	"github.com/partite-ai/watigo/wasi"
)

// The test command is tools/wasicomp: a Rust program built for
// wasm32-wasip2. Its first argument chooses what it does.

type cmdTest struct {
	e   *watigo.Engine
	pre *component.InstancePre
	cmd *wasi.Command
}

func newCmdTest(t testing.TB) *cmdTest {
	e := testenv.MustEngine(t)
	c := testenv.Component(t, e, "wasicmd")
	l := component.NewLinker(e)
	t.Cleanup(func() { l.Close() })
	if err := wasi.Define(l); err != nil {
		t.Fatal(err)
	}
	pre, err := l.InstantiatePre(c)
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := wasi.NewCommand(pre)
	if err != nil {
		t.Fatal(err)
	}
	return &cmdTest{e: e, pre: pre, cmd: cmd}
}

type result struct {
	code           int
	stdout, stderr string
	err            error
}

// run runs the command with cfg, with args after the program's name.
func (c *cmdTest) run(t testing.TB, cfg wasi.Config, args ...string) result {
	t.Helper()
	return c.runCtx(t, context.Background(), cfg, args...)
}

// runCtx is run under ctx.
func (c *cmdTest) runCtx(t testing.TB, ctx context.Context, cfg wasi.Config, args ...string) result {
	t.Helper()
	var out, errOut bytes.Buffer
	cfg.Args = append([]string{"wasicmd"}, args...)
	if cfg.Stdout == nil {
		cfg.Stdout = &out
	}
	cfg.Stderr = &errOut
	s := watigo.NewStore(c.e, wasi.WithConfig(cfg))
	defer s.Close()
	inst, err := c.pre.Instantiate(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	code, err := c.cmd.Run(ctx, inst)
	return result{code, out.String(), errOut.String(), err}
}

func (c *cmdTest) ok(t *testing.T, cfg wasi.Config, args ...string) string {
	t.Helper()
	r := c.run(t, cfg, args...)
	if r.err != nil || r.code != 0 {
		t.Fatalf("%v: code %d, err %v, stderr %q", args, r.code, r.err, r.stderr)
	}
	return r.stdout
}

func TestCommand(t *testing.T) {
	c := newCmdTest(t)
	t.Run("hello", func(t *testing.T) {
		if out := c.ok(t, wasi.Config{}, "hello"); out != "hello from wasi\n" {
			t.Fatalf("%q", out)
		}
	})
	t.Run("args", func(t *testing.T) {
		if out := c.ok(t, wasi.Config{}, "args", "a", "b c", "ü"); out != "a,b c,ü\n" {
			t.Fatalf("%q", out)
		}
	})
	t.Run("env", func(t *testing.T) {
		if out := c.ok(t, wasi.Config{Env: []string{"B=2", "A=1=x"}}, "env"); out != "A=1=x;B=2\n" {
			t.Fatalf("%q", out)
		}
	})
	t.Run("stdio", func(t *testing.T) {
		in := strings.Repeat("abc\n", 50000) // more than one read
		r := c.run(t, wasi.Config{Stdin: strings.NewReader(in)}, "cat")
		if r.err != nil || r.code != 0 || r.stdout != strings.ToUpper(in) || r.stderr != "read 200000 bytes\n" {
			t.Fatalf("code %d, err %v, %d bytes out, stderr %q", r.code, r.err, len(r.stdout), r.stderr)
		}
	})
	// WASI 0.2's exit takes a result: any code but 0 is failure, 1.
	t.Run("exit", func(t *testing.T) {
		for code, want := range map[int]int{0: 0, 3: 1, 255: 1} {
			if r := c.run(t, wasi.Config{}, "exit", strconv.Itoa(code)); r.code != want || r.err != nil {
				t.Fatalf("exit %d: code %d, err %v", code, r.code, r.err)
			}
		}
		if r := c.run(t, wasi.Config{}, "bogus"); r.code != 1 || !strings.Contains(r.stderr, "unknown command") {
			t.Fatal(r)
		}
	})
	t.Run("panic", func(t *testing.T) {
		r := c.run(t, wasi.Config{}, "panic")
		var trap *watigo.Trap
		if !errors.As(r.err, &trap) || !strings.Contains(r.stderr, "guest panic") {
			t.Fatalf("err %v, stderr %q", r.err, r.stderr)
		}
	})
	t.Run("clock", func(t *testing.T) {
		at := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
		out := c.ok(t, wasi.Config{Now: func() time.Time { return at }}, "clock")
		if out != strconv.FormatInt(at.Unix(), 10)+" 1\n" {
			t.Fatalf("%q", out)
		}
	})
	t.Run("random", func(t *testing.T) {
		if out := c.ok(t, wasi.Config{}, "random"); out != "4 1\n" {
			t.Fatalf("%q", out)
		}
	})
	// A program blocked reading stdin stops when the call's context ends.
	t.Run("deadline", func(t *testing.T) {
		stdin, w := io.Pipe() // nothing is ever written
		defer w.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		r := c.runCtx(t, ctx, wasi.Config{Stdin: stdin}, "cat")
		var trap *watigo.Trap
		if !errors.As(r.err, &trap) || !errors.Is(r.err, context.DeadlineExceeded) {
			t.Fatalf("code %d, err %v", r.code, r.err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("took %v", d)
		}
	})
	// So does one blocked writing stdout.
	t.Run("deadline-write", func(t *testing.T) {
		r, stdout := io.Pipe() // nothing ever reads
		defer r.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		res := c.runCtx(t, ctx, wasi.Config{Stdout: stdout}, "hello")
		var trap *watigo.Trap
		if !errors.As(res.err, &trap) || !errors.Is(res.err, context.DeadlineExceeded) {
			t.Fatalf("code %d, err %v", res.code, res.err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("took %v", d)
		}
	})
}

// openRoot opens dir as an os.Root, closed when the test ends.
func openRoot(t *testing.T, dir string) *os.Root {
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func TestFiles(t *testing.T) {
	c := newCmdTest(t)
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	os.Mkdir(data, 0o755)
	os.WriteFile(filepath.Join(data, "in.txt"), []byte("contents"), 0o644)
	os.WriteFile(filepath.Join(dir, "secret"), []byte("secret"), 0o644)
	root := openRoot(t, data)
	cfg := wasi.Config{Preopens: []wasi.Preopen{{Path: "/data", FS: wasi.RootFS(root)}}}

	out := c.ok(t, cfg, "files")
	if out != "in.txt,out.txt,sub 5 NotFound 2\n" {
		t.Fatalf("%q", out)
	}
	if b, _ := os.ReadFile(filepath.Join(data, "out.txt")); string(b) != "CONTENTS" {
		t.Fatalf("out.txt: %q", b)
	}
	if out := c.ok(t, cfg, "escape"); out != "Some(PermissionDenied)\n" {
		t.Fatalf("escape: %q", out)
	}
	// A symlink out of the preopen doesn't lead out either. The command
	// unwraps the error: a panic, so a trap.
	os.Remove(filepath.Join(data, "out.txt"))
	os.Remove(filepath.Join(data, "in.txt"))
	os.Symlink("../secret", filepath.Join(data, "in.txt"))
	r := c.run(t, cfg, "files")
	if r.err == nil || !strings.Contains(r.stderr, "PermissionDenied") {
		t.Fatalf("read through a symlink out: code %d, err %v, stderr %q", r.code, r.err, r.stderr)
	}

	// Read-only.
	os.Remove(filepath.Join(data, "in.txt"))
	os.WriteFile(filepath.Join(data, "in.txt"), []byte("contents"), 0o644)
	cfg.Preopens[0].FS = wasi.ReadOnlyFS(wasi.RootFS(root))
	r = c.run(t, cfg, "files")
	if r.err == nil || !strings.Contains(r.stderr, "ReadOnlyFilesystem") {
		t.Fatalf("read-only: code %d, err %v, stderr %q", r.code, r.err, r.stderr)
	}
	if _, err := os.Stat(filepath.Join(data, "out.txt")); err == nil {
		t.Fatal("wrote to a read-only directory")
	}
}

// Filesystems other than the host's: an in-memory one, and one of the
// test's own that only has the methods it needs.
func TestFilesPlugged(t *testing.T) {
	c := newCmdTest(t)
	mem := fstest.MapFS{"in.txt": {Data: []byte("from memory")}}
	cfg := wasi.Config{
		Preopens: []wasi.Preopen{{Path: "/mem", FS: wasi.ImmutableFS{FS: mem}}},
	}
	if out := c.ok(t, cfg, "cat-file", "/mem/in.txt"); out != "from memory" {
		t.Fatalf("%q", out)
	}
	// Writing is refused.
	if r := c.run(t, cfg, "files"); r.err == nil {
		t.Fatal("files in an immutable FS")
	}

	// A filesystem of the test's: one directory, whose files are
	// recorded, and which can't list itself.
	rec := &recordFS{files: map[string]*bytes.Buffer{}}
	cfg = wasi.Config{Preopens: []wasi.Preopen{{Path: "/rec", FS: rec}}}
	if out := c.ok(t, cfg, "write-file", "/rec/a.txt", "hello"); out != "" {
		t.Fatalf("%q", out)
	}
	if got := rec.files["a.txt"].String(); got != "hello" {
		t.Fatalf("recorded %q", got)
	}
	// Listing is unsupported: the command reports the error.
	r := c.run(t, cfg, "ls", "/rec")
	if !strings.Contains(r.stderr, "Unsupported") {
		t.Fatalf("ls: code %d, err %v, stderr %q", r.code, r.err, r.stderr)
	}
}

// recordFS is a directory that keeps what's written to its files.
type recordFS struct{ files map[string]*bytes.Buffer }

func (r *recordFS) Open(name string) (fs.File, error) {
	if name != "." {
		return nil, fs.ErrNotExist
	}
	return &recordDir{r}, nil
}

type recordDir struct{ fs *recordFS }

func (d *recordDir) Stat() (fs.FileInfo, error) { return dirInfo{}, nil }
func (d *recordDir) Read([]byte) (int, error)   { return 0, io.EOF }
func (d *recordDir) Close() error               { return nil }

func (d *recordDir) OpenAt(name string, flag int, perm fs.FileMode) (fs.File, error) {
	if name == "." {
		return d, nil
	}
	if flag&os.O_CREATE == 0 {
		return nil, fs.ErrNotExist
	}
	b := &bytes.Buffer{}
	d.fs.files[name] = b
	return &recordFile{b}, nil
}

type recordFile struct{ b *bytes.Buffer }

func (f *recordFile) Stat() (fs.FileInfo, error)  { return fileInfo{}, nil }
func (f *recordFile) Read([]byte) (int, error)    { return 0, io.EOF }
func (f *recordFile) Write(b []byte) (int, error) { return f.b.Write(b) }
func (f *recordFile) Seek(off int64, whence int) (int64, error) {
	return int64(f.b.Len()), nil // appends only
}
func (f *recordFile) Close() error { return nil }

type dirInfo struct{ fileInfo }

func (dirInfo) IsDir() bool       { return true }
func (dirInfo) Mode() fs.FileMode { return fs.ModeDir | 0o755 }

type fileInfo struct{}

func (fileInfo) Name() string       { return "x" }
func (fileInfo) Size() int64        { return 0 }
func (fileInfo) Mode() fs.FileMode  { return 0o644 }
func (fileInfo) ModTime() time.Time { return time.Time{} }
func (fileInfo) IsDir() bool        { return false }
func (fileInfo) Sys() any           { return nil }

func BenchmarkCommand(b *testing.B) {
	c := newCmdTest(b)
	for b.Loop() {
		if r := c.run(b, wasi.Config{}, "hello"); r.code != 0 {
			b.Fatal(r)
		}
	}
}

// A command in a store WithConfig didn't give WASI traps at its first
// WASI call.
func TestCommandWithoutWASI(t *testing.T) {
	c := newCmdTest(t)
	s := watigo.NewStore(c.e)
	defer s.Close()
	inst, err := c.pre.Instantiate(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.cmd.Run(context.Background(), inst); err == nil || !strings.Contains(err.Error(), "no WASI") {
		t.Fatalf("a command without WASI: %v, want a trap", err)
	}
}

// countingRand is a random source of the bytes 0, 1, 2, …
type countingRand struct{ next byte }

func (c *countingRand) Read(b []byte) (int, error) {
	for i := range b {
		b[i] = c.next
		c.next++
	}
	return len(b), nil
}

// What Rust's std doesn't reach, through the wasip2 crate: the command's
// exit code, initial-cwd and terminals, the clocks and wasi:random
// directly, and streams' skip and splice.
func TestCommandDirect(t *testing.T) {
	c := newCmdTest(t)
	// exit-with-code passes its code through; a run that returns failure
	// is 1.
	for _, code := range []int{0, 7, 255} {
		if r := c.run(t, wasi.Config{}, "exit-code", strconv.Itoa(code)); r.code != code || r.err != nil {
			t.Errorf("exit-with-code %d: code %d, err %v", code, r.code, r.err)
		}
	}
	if r := c.run(t, wasi.Config{}, "main-fail"); r.code != 1 || r.err != nil || r.stderr != "failing\n" {
		t.Errorf("main returning failure: code %d, err %v, stderr %q", r.code, r.err, r.stderr)
	}
	if out := c.ok(t, wasi.Config{Cwd: "/data"}, "cli"); out != "cwd=Some(\"/data\") terminals=false,false,false\n" {
		t.Errorf("cli: %q", out)
	}
	if out := c.ok(t, wasi.Config{}, "cli"); out != "cwd=None terminals=false,false,false\n" {
		t.Errorf("cli without Cwd: %q", out)
	}
	var tty ttyBuffer
	if r := c.run(t, wasi.Config{Stdin: ttyReader{strings.NewReader("")}, Stdout: &tty}, "cli"); r.err != nil || tty.String() != "cwd=None terminals=true,true,false\n" {
		t.Errorf("cli with terminals: %q, %v", tty.String(), r.err)
	}
	at := time.Unix(2e9, 123)
	if out := c.ok(t, wasi.Config{Now: func() time.Time { return at }}, "clocks"); out != "1 0.1 true 2000000000000000123\n" {
		t.Errorf("clocks: %q", out)
	}
	// Each random function reads Config.Rand, little-endian for numbers:
	// insecure-seed first, then the rest in order.
	if out := c.ok(t, wasi.Config{Rand: &countingRand{}}, "random-raw"); out != "101112 1a19181716151413 1b1c 24232221201f1e1d 706050403020100 f0e0d0c0b0a0908\n" {
		t.Errorf("random-raw: %q", out)
	}
	if out := c.ok(t, wasi.Config{}, "random-bytes", strconv.Itoa(64<<20)); out != strconv.Itoa(64<<20)+"\n" {
		t.Errorf("64 MiB of random bytes: %q", out)
	}
	r := c.run(t, wasi.Config{}, "random-bytes", strconv.Itoa(64<<20+1))
	var trap *watigo.Trap
	if !errors.As(r.err, &trap) || !strings.Contains(r.err.Error(), "more than") {
		t.Errorf("64 MiB + 1 of random bytes: code %d, err %v", r.code, r.err)
	}
	if out := c.ok(t, wasi.Config{Stdin: strings.NewReader("skip:hello world")}, "splice", "5"); out != "hello world\x00\x00\x00" {
		t.Errorf("splice: %q", out)
	}
}

// Filesystem operations Rust's std doesn't reach, on a host directory.
func TestFilesDirect(t *testing.T) {
	c := newCmdTest(t)
	dir := t.TempDir()
	root := openRoot(t, dir)
	out := c.ok(t, wasi.Config{Preopens: []wasi.Preopen{{Path: "/data", FS: wasi.RootFS(root)}}}, "fsops")
	symlink := `symlink "f" SymbolicLink RegularFile loop`
	list := "c:RegularFile,f:RegularFile,h:RegularFile,l:SymbolicLink,sub:Directory"
	if lines := strings.Split(out, "\n"); len(lines) > 4 && !strings.HasPrefix(lines[4], `symlink "`) && runtime.GOOS == "windows" {
		symlink, list = lines[4], "c:RegularFile,f:RegularFile,h:RegularFile,sub:Directory" // no symlinks here
	}
	// Windows' FileInfo has no file index, so a hard link's hash is its
	// path's, which differs from the file's.
	link := "link true true ([104, 101, 108, 108, 111], true)"
	if runtime.GOOS == "windows" {
		link = "link false false ([104, 101, 108, 108, 111], true)"
	}
	want := strings.Join([]string{
		"file true true 5",
		"times 1000000000 1000000000",
		link,
		"rename no-entry Ok(5)",
		symlink,
		`streams 3 "llo"`,
		"list " + list,
		"errors exist not-directory is-directory not-permitted",
		"left true",
		"",
	}, "\n")
	if out != want {
		t.Errorf("fsops:\n%s\nwant:\n%s", out, want)
	}
}

// failingFS is a directory whose files fail to read with EIO.
type failingFS struct{}

func (failingFS) Open(name string) (fs.File, error) { return failingFS{}, nil }
func (failingFS) Stat() (fs.FileInfo, error)        { return dirInfo{}, nil }
func (failingFS) Read([]byte) (int, error)          { return 0, io.EOF }
func (failingFS) Close() error                      { return nil }
func (failingFS) OpenAt(string, int, fs.FileMode) (fs.File, error) {
	return failingFile{}, nil
}

type failingFile struct{ fileInfo }

func (f failingFile) Stat() (fs.FileInfo, error) { return f.fileInfo, nil }
func (failingFile) Read([]byte) (int, error)     { return 0, syscall.EIO }
func (failingFile) Close() error                 { return nil }

// A file that fails to read reaches the program as a stream error, whose
// filesystem-error-code is the errno's.
func TestFilesStreamError(t *testing.T) {
	c := newCmdTest(t)
	out := c.ok(t, wasi.Config{Preopens: []wasi.Preopen{{Path: "/data", FS: failingFS{}}}}, "stream-error", "f")
	if want := `Some("io") ` + syscall.EIO.Error() + "\n"; out != want {
		t.Errorf("stream-error: %q, want %q", out, want)
	}
}

// NewCommand needs wasi:cli/run, and NewProxy wasi:http/incoming-handler.
func TestWrongWorld(t *testing.T) {
	c, p := newCmdTest(t), newProxyTest(t)
	if _, err := wasi.NewCommand(p.pre); err == nil {
		t.Error("NewCommand of a proxy succeeded")
	}
	if _, err := wasi.NewProxy(c.pre); err == nil {
		t.Error("NewProxy of a command succeeded")
	}
}

// ttyBuffer and ttyReader are streams that say they're terminals.
type ttyBuffer struct{ bytes.Buffer }

func (*ttyBuffer) IsTerminal() bool { return true }

type ttyReader struct{ io.Reader }

func (ttyReader) IsTerminal() bool { return true }
