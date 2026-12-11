package wasi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/partite-ai/watigo/component"
	types "github.com/partite-ai/watigo/wasi/bindings/wasi/filesystem/types"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/io/streams"
)

// streamFile is a file that can only be read in order, as a zip
// archive's are.
type streamFile struct {
	io.Reader
	fs.File
}

func (f streamFile) Read(b []byte) (int, error) { return f.Reader.Read(b) }

// A file with neither ReadAt nor Seek reads at its position and past
// it, and refuses to read behind it.
func TestSequentialFile(t *testing.T) {
	mf, err := fstest.MapFS{"f": {Data: []byte("x")}}.Open("f")
	if err != nil {
		t.Fatal(err)
	}
	f := sequentialIfNeeded(streamFile{Reader: strings.NewReader("abcdefgh"), File: mf})
	if _, ok := f.(*sequentialFile); !ok {
		t.Fatalf("a file that can only be read in order is %T", f)
	}
	read := func(n, off int64) (string, error) {
		b := make([]byte, n)
		k, err := readAt(f, b, off)
		return string(b[:k]), err
	}
	if s, err := read(3, 0); s != "abc" || err != nil {
		t.Errorf("read(3, 0) = %q, %v; want abc", s, err)
	}
	if s, err := read(2, 5); s != "fg" || err != nil {
		t.Errorf("read(2, 5) = %q, %v; want fg (skipping de)", s, err)
	}
	if _, err := read(1, 0); !errors.Is(err, syscall.ESPIPE) {
		t.Errorf("reading behind the position gives %v, want ESPIPE", err)
	}
	if s, err := read(4, 7); s != "h" || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("read(4, 7) = %q, %v; want h and a short read", s, err)
	}
	if _, ok := As[fs.File](f); !ok {
		t.Error("the wrapped file is not reachable through As")
	}

	// A file with ReadAt is used as is.
	if g := sequentialIfNeeded(mf); g != mf {
		t.Errorf("a file with ReadAt was wrapped: %T", g)
	}
}

// streamFS is fsys with files that can only be read in order.
type streamFS struct{ fsys fs.FS }

func (s streamFS) Open(name string) (fs.File, error) {
	f, err := s.fsys.Open(name)
	if err != nil {
		return nil, err
	}
	if fi, err := f.Stat(); err == nil && fi.IsDir() {
		return f, nil
	}
	return streamFile{Reader: f, File: f}, nil
}

// preopen is the descriptor of a preopen of fsys.
func preopen(t *testing.T, fsys fs.FS) *descriptor {
	t.Helper()
	ds := (*preopensImpl)(Config{Preopens: []Preopen{{Path: "/", FS: fsys}}}.newState()).GetDirectories(context.Background())
	return ds[0].F0.Impl().(*descriptor)
}

func open(t *testing.T, d *descriptor, p string, of types.OpenFlags, flags types.DescriptorFlags) *descriptor {
	t.Helper()
	f, err := res1(d.OpenAt(context.Background(), 0, p, of, flags))
	if err != nil {
		t.Fatalf("open-at %s: %v", p, err)
	}
	return f.Impl().(*descriptor)
}

// Files that can only be read in order can be read through a preopen of
// a plain fs.FS, and through ReadOnlyFS.
func TestStreamOnlyFiles(t *testing.T) {
	fsys := streamFS{fstest.MapFS{"f": {Data: []byte("hello")}}}
	for name, p := range map[string]fs.FS{
		"plain":           fsys,
		"read-only":       ReadOnlyFS(ImmutableFS{FS: fsys}),
		"read-only plain": ReadOnlyFS(fsys),
	} {
		f := open(t, preopen(t, p), "f", 0, types.DescriptorFlagsRead)
		b, eof, err := res2(f.Read(context.Background(), 10, 0))
		if string(b) != "hello" || !eof || err != nil {
			t.Errorf("%s: read = %q, %v, %v; want hello at the end", name, b, eof, err)
		}
	}
}

// sinkDir's files can only be written, in order.
type sinkDir struct{ out *bytes.Buffer }

func (d sinkDir) Open(string) (fs.File, error)                     { return d, nil }
func (sinkDir) Stat() (fs.FileInfo, error)                         { return dirInfo{}, nil }
func (sinkDir) Read([]byte) (int, error)                           { return 0, io.EOF }
func (sinkDir) Close() error                                       { return nil }
func (d sinkDir) OpenAt(string, int, fs.FileMode) (fs.File, error) { return sink(d), nil }

type sink sinkDir

func (sink) Stat() (fs.FileInfo, error)    { return fileInfo{}, nil }
func (sink) Read([]byte) (int, error)      { return 0, io.EOF }
func (sink) Close() error                  { return nil }
func (s sink) Write(b []byte) (int, error) { return s.out.Write(b) }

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

// A file that is only a writer is written through streams, in order.
func TestWriteOnlyFiles(t *testing.T) {
	ctx := context.Background()
	var out bytes.Buffer
	f := open(t, preopen(t, sinkDir{&out}), "f", types.OpenFlagsCreate, types.DescriptorFlagsWrite)
	w, err := res1(f.WriteViaStream(ctx, 0))
	if err != nil {
		t.Fatal(err)
	}
	if err := res0(w.Impl().BlockingWriteAndFlush(ctx, []byte("ab"))); err != nil {
		t.Fatalf("write: %v", err)
	}
	a, err := res1(f.AppendViaStream(ctx))
	if err != nil {
		t.Fatal(err)
	}
	if err := res0(a.Impl().BlockingWriteAndFlush(ctx, []byte("cd"))); err != nil {
		t.Fatalf("append: %v", err)
	}
	if out.String() != "abcd" {
		t.Errorf("wrote %q, want abcd", out.String())
	}
	if _, err := res1(f.Write(ctx, []byte("x"), 0)); err != types.ErrorCodeInvalidSeek {
		t.Errorf("writing behind the end gives %v, want invalid-seek", err)
	}
}

// Files without inodes are told apart by path: same-named files of the
// same size and time are not the same.
func TestMetadataHashByPath(t *testing.T) {
	ctx := context.Background()
	d := preopen(t, ImmutableFS{FS: fstest.MapFS{"a/__init__.py": {}, "b/__init__.py": {}}})
	a, err1 := res1(d.MetadataHashAt(ctx, 0, "a/__init__.py"))
	b, err2 := res1(d.MetadataHashAt(ctx, 0, "b/__init__.py"))
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	if a == b {
		t.Error("two files have the same metadata hash")
	}
	fa := open(t, d, "a/__init__.py", 0, types.DescriptorFlagsRead)
	if h, _ := res1(fa.MetadataHash(ctx)); h != a {
		t.Error("a file's hash differs from its hash by path")
	}
	fb := open(t, d, "b/__init__.py", 0, types.DescriptorFlagsRead)
	if fa.IsSameObject(ctx, types.NewDescriptor(fb)) {
		t.Error("two files are the same object")
	}
}

// "." and ".." name a directory, not an entry of it to remove or replace.
func TestDotEntries(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	d := open(t, preopen(t, RootFS(root)), "a", types.OpenFlagsDirectory, types.DescriptorFlagsRead|types.DescriptorFlagsMutateDirectory)
	if err := res0(d.RemoveDirectoryAt(ctx, "..")); err != types.ErrorCodeNotPermitted {
		t.Errorf("remove-directory-at .. gives %v, want not-permitted: it climbs out", err)
	}
	for _, p := range []string{".", "b/..", "b/."} {
		if err := res0(d.RemoveDirectoryAt(ctx, p)); err != types.ErrorCodeInvalid {
			t.Errorf("remove-directory-at %q gives %v, want invalid", p, err)
		}
		if err := res0(d.RenameAt(ctx, p, types.NewDescriptor(d), "c")); err != types.ErrorCodeInvalid {
			t.Errorf("rename-at %q gives %v, want invalid", p, err)
		}
	}
	if err := res0(d.CreateDirectoryAt(ctx, ".")); err != types.ErrorCodeExist {
		t.Errorf("create-directory-at . gives %v, want exist", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a", "b")); err != nil {
		t.Errorf("a/b is gone: %v", err)
	}
	if _, err := res1(d.OpenAt(ctx, 0, "c", types.OpenFlagsCreate|types.OpenFlagsDirectory, types.DescriptorFlagsRead)); err != types.ErrorCodeInvalid {
		t.Errorf("open-at with create and directory gives %v, want invalid", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a", "c")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("open-at with create and directory made a/c: %v", err)
	}
}

// Numbers past what Go's signed offsets and times hold are errors, not
// wrapped around.
func TestOutOfRangeNumbers(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	f := open(t, preopen(t, RootFS(root)), "f", 0, types.DescriptorFlagsRead|types.DescriptorFlagsWrite)
	if _, _, err := res2(f.Read(ctx, 1, 1<<63)); err != types.ErrorCodeInvalid {
		t.Errorf("read at 2^63 gives %v, want invalid", err)
	}
	huge := types.NewTimestampTimestamp{Value: types.Datetime{Seconds: math.MaxUint64}}
	if err := res0(f.SetTimes(ctx, huge, huge)); err != types.ErrorCodeOverflow {
		t.Errorf("set-times to 2^64-1 s gives %v, want overflow", err)
	}

	st, err := res1(f.Stat(ctx))
	if err != nil {
		t.Fatal(err)
	}
	if !st.DataAccessTimestamp.Some || !st.StatusChangeTimestamp.Some {
		t.Errorf("stat has no access or status-change time: %+v", st)
	}

	r := open(t, preopen(t, ReadOnlyFS(RootFS(root))), "f", 0, types.DescriptorFlagsRead)
	if err := res0(r.Sync(ctx)); err != nil {
		t.Errorf("sync of a read-only file: %v", err)
	}
}

// A plain fs.FS made read-only opens files in its directories, as the
// plain fs.FS does.
func TestReadOnlyPlainFS(t *testing.T) {
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "sub", "f"), []byte("hello"), 0o644)
	d := preopen(t, ReadOnlyFS(os.DirFS(dir)))
	t.Cleanup(d.Drop)
	sub := open(t, d, "sub", types.OpenFlagsDirectory, types.DescriptorFlagsRead)
	t.Cleanup(sub.Drop)
	f := open(t, sub, "f", 0, types.DescriptorFlagsRead)
	t.Cleanup(f.Drop)
	if b, _, err := res2(f.Read(context.Background(), 10, 0)); string(b) != "hello" || err != nil {
		t.Fatalf("read = %q, %v", b, err)
	}
	if _, err := res1(d.OpenAt(context.Background(), 0, "g", types.OpenFlagsCreate, types.DescriptorFlagsWrite)); err == nil {
		t.Error("created a file in a read-only filesystem")
	}
}

// Truncating a file opened only to read is invalid, and leaves it whole.
func TestReadOnlyTruncate(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f"), []byte("hello"), 0o644)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	d := preopen(t, RootFS(root))
	t.Cleanup(d.Drop)
	if _, err := res1(d.OpenAt(context.Background(), 0, "f", types.OpenFlagsTruncate, types.DescriptorFlagsRead)); err != types.ErrorCodeInvalid {
		t.Errorf("open-at to read with truncate = %v, want invalid", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "f")); string(b) != "hello" {
		t.Errorf("the file is %q after", b)
	}
}

// A descriptor does only what its flags say: reads if opened to read,
// writes if opened to write, and changes a directory only if its preopen
// may be changed.
func TestDescriptorFlags(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f"), []byte("hello"), 0o644)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })

	d := preopen(t, RootFS(root))
	if fl, _ := res1(d.GetFlags(ctx)); fl != types.DescriptorFlagsRead|types.DescriptorFlagsMutateDirectory {
		t.Errorf("a preopen's flags are %v, want read and mutate-directory", fl)
	}
	r := open(t, d, "f", 0, types.DescriptorFlagsRead)
	if fl, _ := res1(r.GetFlags(ctx)); fl != types.DescriptorFlagsRead {
		t.Errorf("a file opened to read has flags %v", fl)
	}
	if _, err := res1(r.Write(ctx, []byte("x"), 0)); err != types.ErrorCodeBadDescriptor {
		t.Errorf("writing a file opened to read gives %v, want bad-descriptor", err)
	}
	if _, err := res1(r.WriteViaStream(ctx, 0)); err != types.ErrorCodeBadDescriptor {
		t.Errorf("write-via-stream of a file opened to read gives %v", err)
	}
	if _, err := res1(r.AppendViaStream(ctx)); err != types.ErrorCodeBadDescriptor {
		t.Errorf("append-via-stream of a file opened to read gives %v", err)
	}
	if err := res0(r.SetSize(ctx, 0)); err != types.ErrorCodeBadDescriptor {
		t.Errorf("set-size of a file opened to read gives %v", err)
	}
	w := open(t, d, "f", 0, types.DescriptorFlagsWrite)
	if _, _, err := res2(w.Read(ctx, 1, 0)); err != types.ErrorCodeBadDescriptor {
		t.Errorf("reading a file opened to write gives %v, want bad-descriptor", err)
	}
	if _, err := res1(w.ReadViaStream(ctx, 0)); err != types.ErrorCodeBadDescriptor {
		t.Errorf("read-via-stream of a file opened to write gives %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "f")); string(b) != "hello" {
		t.Fatalf("the file was changed: %q", b)
	}

	// Read-only: the preopen, what's opened from it, and its files.
	ro := preopen(t, ReadOnlyFS(RootFS(root)))
	if fl, _ := res1(ro.GetFlags(ctx)); fl != types.DescriptorFlagsRead {
		t.Errorf("a read-only preopen's flags are %v, want read", fl)
	}
	sub := open(t, ro, ".", types.OpenFlagsDirectory, types.DescriptorFlagsRead)
	for name, d := range map[string]*descriptor{"preopen": ro, "subdirectory": sub} {
		for op, err := range map[string]error{
			"create-directory-at": res0(d.CreateDirectoryAt(ctx, "x")),
			"unlink-file-at":      res0(d.UnlinkFileAt(ctx, "f")),
			"symlink-at":          res0(d.SymlinkAt(ctx, "f", "l")),
			"rename-at":           res0(d.RenameAt(ctx, "f", types.NewDescriptor(d), "g")),
			"set-times-at":        res0(d.SetTimesAt(ctx, 0, "f", types.NewTimestampNow{}, types.NewTimestampNow{})),
		} {
			if err != types.ErrorCodeReadOnly {
				t.Errorf("%s of a read-only %s gives %v, want read-only", op, name, err)
			}
		}
		if _, err := res1(d.OpenAt(ctx, 0, "f", 0, types.DescriptorFlagsWrite)); err != types.ErrorCodeReadOnly {
			t.Errorf("opening a file to write in a read-only %s gives %v", name, err)
		}
	}
	rf := open(t, ro, "f", 0, types.DescriptorFlagsRead)
	if err := res0(rf.SetTimes(ctx, types.NewTimestampNow{}, types.NewTimestampNow{})); err != types.ErrorCodeReadOnly {
		t.Errorf("set-times of a read-only file gives %v, want read-only", err)
	}
	// A change to a writable directory, from a read-only one, too.
	if err := res0(ro.RenameAt(ctx, "f", types.NewDescriptor(d), "g")); err != types.ErrorCodeReadOnly {
		t.Errorf("renaming out of a read-only directory gives %v", err)
	}
	if err := res0(d.RenameAt(ctx, "f", types.NewDescriptor(ro), "g")); err != types.ErrorCodeReadOnly {
		t.Errorf("renaming into a read-only directory gives %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "f")); err != nil {
		t.Fatal(err)
	}
}

// markedFS is a filesystem marked read-only that would change: its
// descriptors' own checks must refuse.
type markedFS struct{ fs.FS }

func (m markedFS) Open(name string) (fs.File, error) {
	f, err := m.FS.Open(name)
	if err != nil {
		return nil, err
	}
	return markedDir{f}, nil
}

type markedDir struct{ fs.File }

func (d markedDir) Unwrap() fs.File { return d.File }
func (markedDir) readOnly()         {}

// What's opened from a read-only preopen is read-only by its flags, not
// only by its filesystem.
func TestReadOnlyInherited(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "f"), nil, 0o644)
	old := time.Unix(1e9, 0)
	os.Chtimes(filepath.Join(dir, "f"), old, old)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	d := preopen(t, markedFS{RootFS(root)})
	sub := open(t, d, "sub", types.OpenFlagsDirectory, types.DescriptorFlagsRead)
	if fl, _ := res1(sub.GetFlags(ctx)); fl != types.DescriptorFlagsRead {
		t.Errorf("a read-only preopen's subdirectory has flags %v", fl)
	}
	if err := res0(sub.CreateDirectoryAt(ctx, "x")); err != types.ErrorCodeReadOnly {
		t.Errorf("create-directory-at in it gives %v, want read-only", err)
	}
	f := open(t, d, "f", 0, types.DescriptorFlagsRead)
	if err := res0(f.SetTimes(ctx, types.NewTimestampNow{}, types.NewTimestampNow{})); err != types.ErrorCodeReadOnly {
		t.Errorf("set-times of its file gives %v, want read-only", err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "f")); !fi.ModTime().Equal(old) {
		t.Error("its file's times were set")
	}
}

// Without symlink-follow, open-at doesn't open a symlink's target.
func TestOpenNoFollow(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f"), []byte("hello"), 0o644)
	os.Symlink("f", filepath.Join(dir, "l"))
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	d := preopen(t, RootFS(root))
	if _, err := res1(d.OpenAt(ctx, 0, "l", 0, types.DescriptorFlagsRead)); err != types.ErrorCodeLoop {
		t.Errorf("opening a symlink without following it gives %v, want loop", err)
	}
	f, err := res1(d.OpenAt(ctx, types.PathFlagsSymlinkFollow, "l", 0, types.DescriptorFlagsRead))
	if err != nil {
		t.Fatal(err)
	}
	if b, _, _ := res2(f.Impl().Read(ctx, 10, 0)); string(b) != "hello" {
		t.Errorf("read %q through the symlink", b)
	}
}

// newTempRoot is a temporary directory with files (name to contents; a
// name ending in / is a directory), and an os.Root of it, closed when the
// test ends.
func newTempRoot(t *testing.T, files map[string]string) (string, *os.Root) {
	t.Helper()
	dir := t.TempDir()
	for name, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return dir, root
}

// preopenHeld is preopen's descriptor, dropped when the test ends (before
// its directory is removed, which Windows needs).
func preopenHeld(t *testing.T, fsys fs.FS) *descriptor {
	t.Helper()
	d := preopen(t, fsys)
	t.Cleanup(d.Drop)
	return d
}

// openHeld is open's descriptor, dropped when the test ends.
func openHeld(t *testing.T, d *descriptor, p string, of types.OpenFlags, flags types.DescriptorFlags) *descriptor {
	t.Helper()
	f := open(t, d, p, of, flags)
	t.Cleanup(f.Drop)
	return f
}

// symlinkOrSkip makes a symlink, or skips the test where the host can't
// (Windows without the privilege).
func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("can't make symlinks here: %v", err)
		}
		t.Fatal(err)
	}
}

const rw = types.DescriptorFlagsRead | types.DescriptorFlagsWrite

// Paths are relative, slash-separated and don't climb out: the descriptor
// rejects others before the filesystem sees them.
func TestPathRules(t *testing.T) {
	ctx := context.Background()
	_, root := newTempRoot(t, map[string]string{"a/f": "x"})
	d := preopenHeld(t, RootFS(root))
	for _, p := range []string{"/a/f", "/", "..", "../x", "a/../../x", "a/../..", "../" + filepath.Base(t.TempDir())} {
		if _, err := res1(d.StatAt(ctx, 0, p)); err != types.ErrorCodeNotPermitted {
			t.Errorf("stat-at %q gives %v, want not-permitted", p, err)
		}
		if _, err := res1(d.OpenAt(ctx, 0, p, 0, types.DescriptorFlagsRead)); err != types.ErrorCodeNotPermitted {
			t.Errorf("open-at %q gives %v, want not-permitted", p, err)
		}
		if err := res0(d.CreateDirectoryAt(ctx, p)); err != types.ErrorCodeNotPermitted {
			t.Errorf("create-directory-at %q gives %v, want not-permitted", p, err)
		}
	}
	if _, err := res1(d.StatAt(ctx, 0, "")); err != types.ErrorCodeNoEntry {
		t.Errorf("stat-at of an empty path gives %v, want no-entry", err)
	}
	for _, p := range []string{"a/../a/f", "./a/f", "a//f", "a/./f"} {
		if st, err := res1(d.StatAt(ctx, 0, p)); err != nil || st.Size != 1 {
			t.Errorf("stat-at %q = %+v, %v", p, st, err)
		}
	}
	// A path is relative to a directory: a file has none.
	f := openHeld(t, d, "a/f", 0, types.DescriptorFlagsRead)
	if _, err := res1(f.StatAt(ctx, 0, "x")); err != types.ErrorCodeNotDirectory {
		t.Errorf("stat-at in a file gives %v, want not-directory", err)
	}
	if _, err := res1(f.OpenAt(ctx, 0, "x", 0, types.DescriptorFlagsRead)); err != types.ErrorCodeNotDirectory {
		t.Errorf("open-at in a file gives %v, want not-directory", err)
	}
	// A backslash is part of a name, not a separator.
	for p, want := range map[string]bool{"a\\b": true, "..\\x": true, "a/..\\..": true, "a\\..\\..\\..": true, "/a": false, "a/../..": false, "": true} {
		if isLocal(p) != want {
			t.Errorf("isLocal(%q) = %v, want %v", p, !want, want)
		}
	}
	if runtime.GOOS != "windows" {
		dir, root := newTempRoot(t, nil)
		d := preopenHeld(t, RootFS(root))
		if err := res0(d.CreateDirectoryAt(ctx, `a\b`)); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Stat(filepath.Join(dir, `a\b`)); err != nil || !fi.IsDir() {
			t.Errorf(`a\b isn't a directory named so: %v`, err)
		}
	}
}

// open-at's flags: create, exclusive, truncate, directory; and the
// descriptor's flags, as opened.
func TestOpenAtFlags(t *testing.T) {
	ctx := context.Background()
	dir, root := newTempRoot(t, map[string]string{"f": "hello", "sub/": ""})
	d := preopenHeld(t, RootFS(root))
	if _, err := res1(d.OpenAt(ctx, 0, "f", types.OpenFlagsCreate|types.OpenFlagsExclusive, rw)); err != types.ErrorCodeExist {
		t.Errorf("exclusive create of an existing file gives %v, want exist", err)
	}
	if _, err := res1(d.OpenAt(ctx, 0, "missing", 0, types.DescriptorFlagsRead)); err != types.ErrorCodeNoEntry {
		t.Errorf("opening a missing file gives %v, want no-entry", err)
	}
	n := openHeld(t, d, "new", types.OpenFlagsCreate|types.OpenFlagsExclusive, types.DescriptorFlagsWrite)
	if fl, _ := res1(n.GetFlags(ctx)); fl != types.DescriptorFlagsWrite {
		t.Errorf("a file created to write has flags %v", fl)
	}
	if _, err := os.Stat(filepath.Join(dir, "new")); err != nil {
		t.Errorf("exclusive create: %v", err)
	}
	if _, err := res1(d.OpenAt(ctx, 0, "f", types.OpenFlagsDirectory, types.DescriptorFlagsRead)); err != types.ErrorCodeNotDirectory {
		t.Errorf("opening a file as a directory gives %v, want not-directory", err)
	}
	// Opened with neither read nor write, a file reads (O_RDONLY).
	o := openHeld(t, d, "f", 0, 0)
	if fl, _ := res1(o.GetFlags(ctx)); fl != types.DescriptorFlagsRead {
		t.Errorf("a file opened with neither read nor write has flags %v, want read", fl)
	}
	if b, _, err := res2(o.Read(ctx, 5, 0)); string(b) != "hello" || err != nil {
		t.Errorf("read = %q, %v", b, err)
	}
	// Other flags are kept as asked; mutate-directory only for a directory
	// whose own directory has it.
	sync := types.DescriptorFlagsFileIntegritySync | types.DescriptorFlagsDataIntegritySync | types.DescriptorFlagsRequestedWriteSync
	s := openHeld(t, d, "f", 0, types.DescriptorFlagsWrite|sync|types.DescriptorFlagsMutateDirectory)
	if fl, _ := res1(s.GetFlags(ctx)); fl != types.DescriptorFlagsWrite|sync {
		t.Errorf("a file opened with sync flags has flags %v", fl)
	}
	sub := openHeld(t, d, "sub", types.OpenFlagsDirectory, types.DescriptorFlagsRead)
	if fl, _ := res1(sub.GetFlags(ctx)); fl != types.DescriptorFlagsRead|types.DescriptorFlagsMutateDirectory {
		t.Errorf("a subdirectory has flags %v, want read and mutate-directory", fl)
	}
	// Truncate, with write.
	tr := openHeld(t, d, "f", types.OpenFlagsTruncate, types.DescriptorFlagsWrite)
	if st, _ := res1(tr.Stat(ctx)); st.Size != 0 {
		t.Errorf("truncated, the file has %d bytes", st.Size)
	}
}

// openDir is a directory whose OpenAt opens whatever files says, with any
// flags: the descriptor's own checks must hold.
type openDir struct {
	files map[string]func(flag int) (fs.File, error)
}

func (d *openDir) Open(name string) (fs.File, error) {
	if name != "." {
		return nil, fs.ErrNotExist
	}
	return d, nil
}
func (d *openDir) Stat() (fs.FileInfo, error) { return dirInfo{}, nil }
func (d *openDir) Read([]byte) (int, error)   { return 0, io.EOF }
func (d *openDir) Close() error               { return nil }

func (d *openDir) OpenAt(name string, flag int, perm fs.FileMode) (fs.File, error) {
	if name == "." {
		return d, nil
	}
	f, ok := d.files[name]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return f(flag)
}

// bareDir is a directory with no methods but Stat: it can't open what's in it.
type bareDir struct{}

func (bareDir) Stat() (fs.FileInfo, error) { return dirInfo{}, nil }
func (bareDir) Read([]byte) (int, error)   { return 0, io.EOF }
func (bareDir) Close() error               { return nil }

// statFails is a file whose Stat fails.
type statFails struct{ closed *bool }

func (statFails) Stat() (fs.FileInfo, error) { return nil, syscall.EIO }
func (statFails) Read([]byte) (int, error)   { return 0, io.EOF }
func (s statFails) Close() error             { *s.closed = true; return nil }

// The descriptor checks what it opened: a directory opened to write is
// is-directory, whatever the filesystem allowed; a file it can't stat is
// closed again.
func TestOpenAtChecksResult(t *testing.T) {
	ctx := context.Background()
	closed := false
	st := Config{Preopens: []Preopen{{Path: "/", FS: &openDir{files: map[string]func(int) (fs.File, error){
		"dir":   func(int) (fs.File, error) { return bareDir{}, nil },
		"stat":  func(int) (fs.File, error) { return statFails{&closed}, nil },
		"perm":  func(int) (fs.File, error) { return nil, &fs.PathError{Op: "open", Path: "perm", Err: fs.ErrPermission} },
		"other": func(int) (fs.File, error) { return nil, errors.New("something else") },
	}}}}}.newState()
	d := (*preopensImpl)(st).GetDirectories(ctx)[0].F0.Impl().(*descriptor)
	defer d.Drop()
	if _, err := res1(d.OpenAt(ctx, 0, "dir", 0, types.DescriptorFlagsWrite)); err != types.ErrorCodeIsDirectory {
		t.Errorf("opening a directory to write gives %v, want is-directory", err)
	}
	if _, err := res1(d.OpenAt(ctx, 0, "stat", 0, types.DescriptorFlagsRead)); err != types.ErrorCodeIo || !closed {
		t.Errorf("a file whose stat fails gives %v (closed %v), want io and closed", err, closed)
	}
	if _, err := res1(d.OpenAt(ctx, 0, "perm", 0, types.DescriptorFlagsRead)); err != types.ErrorCodeAccess {
		t.Errorf("an fs.ErrPermission gives %v, want access", err)
	}
	if _, err := res1(d.OpenAt(ctx, 0, "other", 0, types.DescriptorFlagsRead)); err != types.ErrorCodeIo {
		t.Errorf("another error gives %v, want io", err)
	}
	if n := st.openFiles.Load(); n != 1 {
		t.Errorf("after failed opens, %d files are counted open, want the preopen", n)
	}
	// A directory without OpenAt can't open what's in it.
	sub := open(t, d, "dir", types.OpenFlagsDirectory, types.DescriptorFlagsRead)
	defer sub.Drop()
	if _, err := res1(sub.OpenAt(ctx, 0, "x", 0, types.DescriptorFlagsRead)); err != types.ErrorCodeUnsupported {
		t.Errorf("open-at in a directory without OpenAt gives %v, want unsupported", err)
	}
	for name, err := range map[string]error{
		"stat-at":             res0(sub.StatAt(ctx, 0, "x")),
		"readlink-at":         res0(sub.ReadlinkAt(ctx, "x")),
		"create-directory-at": res0(sub.CreateDirectoryAt(ctx, "x")),
		"remove-directory-at": res0(sub.RemoveDirectoryAt(ctx, "x")),
		"unlink-file-at":      res0(sub.UnlinkFileAt(ctx, "x")),
		"symlink-at":          res0(sub.SymlinkAt(ctx, "t", "x")),
		"set-times-at":        res0(sub.SetTimesAt(ctx, 0, "x", types.NewTimestampNow{}, types.NewTimestampNow{})),
		"link-at":             res0(sub.LinkAt(ctx, 0, "x", types.NewDescriptor(sub), "y")),
		"rename-at":           res0(sub.RenameAt(ctx, "x", types.NewDescriptor(sub), "y")),
		"read-directory":      res0(sub.ReadDirectory(ctx)),
		"set-times":           res0(sub.SetTimes(ctx, types.NewTimestampNow{}, types.NewTimestampNow{})),
	} {
		if err != types.ErrorCodeUnsupported {
			t.Errorf("%s in a directory without the method gives %v, want unsupported", name, err)
		}
	}
}

// What a directory descriptor can't do as a file, and a file as a
// directory.
func TestDescriptorKinds(t *testing.T) {
	ctx := context.Background()
	_, root := newTempRoot(t, map[string]string{"f": "x"})
	d := preopenHeld(t, RootFS(root))
	f := openHeld(t, d, "f", 0, rw)
	for name, err := range map[string]error{
		"read":              res0(d.Read(ctx, 1, 0)),
		"write":             res0(d.Write(ctx, []byte("x"), 0)),
		"read-via-stream":   res0(d.ReadViaStream(ctx, 0)),
		"write-via-stream":  res0(d.WriteViaStream(ctx, 0)),
		"append-via-stream": res0(d.AppendViaStream(ctx)),
		"set-size":          res0(d.SetSize(ctx, 0)),
	} {
		if err != types.ErrorCodeIsDirectory {
			t.Errorf("%s of a directory gives %v, want is-directory", name, err)
		}
	}
	if err := res0(f.ReadDirectory(ctx)); err != types.ErrorCodeNotDirectory {
		t.Errorf("read-directory of a file gives %v, want not-directory", err)
	}
	if ty, err := res1(d.GetType(ctx)); ty != types.DescriptorTypeDirectory || err != nil {
		t.Errorf("get-type of a directory = %v, %v", ty, err)
	}
	if ty, err := res1(f.GetType(ctx)); ty != types.DescriptorTypeRegularFile || err != nil {
		t.Errorf("get-type of a file = %v, %v", ty, err)
	}
	// Offsets past what Go's signed ones hold are invalid.
	huge := uint64(1) << 63
	for name, err := range map[string]error{
		"write":            res0(f.Write(ctx, []byte("x"), huge)),
		"read-via-stream":  res0(f.ReadViaStream(ctx, huge)),
		"write-via-stream": res0(f.WriteViaStream(ctx, huge)),
		"set-size":         res0(f.SetSize(ctx, huge)),
	} {
		if err != types.ErrorCodeInvalid {
			t.Errorf("%s at 2^63 gives %v, want invalid", name, err)
		}
	}
	// advise does nothing, for files and directories alike.
	if err := res0(f.Advise(ctx, 0, 1, types.AdviceDontNeed)); err != nil {
		t.Errorf("advise: %v", err)
	}
	if err := res0(d.Advise(ctx, 0, 0, types.AdviceNormal)); err != nil {
		t.Errorf("advise of a directory: %v", err)
	}
}

// get-type's types, from a file's mode.
func TestTypeOf(t *testing.T) {
	for m, want := range map[fs.FileMode]types.DescriptorType{
		fs.ModeDir | 0o755:                   types.DescriptorTypeDirectory,
		fs.ModeSymlink:                       types.DescriptorTypeSymbolicLink,
		0o644:                                types.DescriptorTypeRegularFile,
		fs.ModeNamedPipe:                     types.DescriptorTypeFifo,
		fs.ModeSocket:                        types.DescriptorTypeSocket,
		fs.ModeDevice | fs.ModeCharDevice:    types.DescriptorTypeCharacterDevice,
		fs.ModeDevice:                        types.DescriptorTypeBlockDevice,
		fs.ModeIrregular:                     types.DescriptorTypeUnknown,
		fs.ModeIrregular | fs.ModeTemporary:  types.DescriptorTypeUnknown,
		fs.ModeCharDevice | fs.ModeIrregular: types.DescriptorTypeCharacterDevice,
	} {
		if got := typeOf(m); got != want {
			t.Errorf("typeOf(%v) = %v, want %v", m, got, want)
		}
	}
}

// read returns at most 1 MiB, and says whether it reached the end.
func TestReadLimit(t *testing.T) {
	ctx := context.Background()
	_, root := newTempRoot(t, map[string]string{"big": strings.Repeat("x", 2<<20)})
	f := openHeld(t, preopenHeld(t, RootFS(root)), "big", 0, types.DescriptorFlagsRead)
	b, eof, err := res2(f.Read(ctx, 2<<20, 0))
	if len(b) != 1<<20 || eof || err != nil {
		t.Errorf("a read of 2 MiB = %d bytes, end %v, %v; want 1 MiB", len(b), eof, err)
	}
	b, eof, err = res2(f.Read(ctx, 2<<20, 2<<20-10))
	if len(b) != 10 || !eof || err != nil {
		t.Errorf("a read of the last 10 bytes = %d bytes, end %v, %v", len(b), eof, err)
	}
	b, eof, err = res2(f.Read(ctx, 10, 3<<20))
	if len(b) != 0 || !eof || err != nil {
		t.Errorf("a read past the end = %d bytes, end %v, %v", len(b), eof, err)
	}
	b, eof, err = res2(f.Read(ctx, 0, 0))
	if len(b) != 0 || eof || err != nil {
		t.Errorf("a read of nothing = %d bytes, end %v, %v", len(b), eof, err)
	}
}

// Writes and streams of a host file, at offsets and appending.
func TestFileWritesAndStreams(t *testing.T) {
	ctx := context.Background()
	dir, root := newTempRoot(t, map[string]string{"f": "0123456789"})
	f := openHeld(t, preopenHeld(t, RootFS(root)), "f", 0, rw)
	if n, err := res1(f.Write(ctx, []byte("ab"), 2)); n != 2 || err != nil {
		t.Fatalf("write = %d, %v", n, err)
	}
	out, err := res1(f.WriteViaStream(ctx, 8))
	if err != nil {
		t.Fatal(err)
	}
	if err := res0(out.Impl().BlockingWriteAndFlush(ctx, []byte("XYZ"))); err != nil {
		t.Fatal(err)
	}
	out.Close(ctx)
	app, err := res1(f.AppendViaStream(ctx))
	if err != nil {
		t.Fatal(err)
	}
	app.Impl().BlockingWriteAndFlush(ctx, []byte("!"))
	app.Impl().BlockingWriteAndFlush(ctx, []byte("?"))
	app.Close(ctx)
	if b, _ := os.ReadFile(filepath.Join(dir, "f")); string(b) != "01ab4567XYZ!?" {
		t.Errorf("the file holds %q", b)
	}
	// A read stream reads from its offset to the end, then is closed.
	in, err := res1(f.ReadViaStream(ctx, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close(ctx)
	if b, err := res1(in.Impl().BlockingRead(ctx, 4)); string(b) != "1ab4" || err != nil {
		t.Errorf("read-via-stream at 1 = %q, %v", b, err)
	}
	if b, err := res1(in.Impl().BlockingRead(ctx, 100)); string(b) != "567XYZ!?" || err != nil {
		t.Errorf("the rest = %q, %v", b, err)
	}
	if _, err := res1(in.Impl().BlockingRead(ctx, 100)); !errors.As(err, new(streams.StreamErrorClosed)) {
		t.Errorf("at the end: %v, want closed", err)
	}
}

// failingReadFile's reads fail.
type failingReadFile struct{ fileInfo }

func (f failingReadFile) Stat() (fs.FileInfo, error) { return f.fileInfo, nil }
func (failingReadFile) Read([]byte) (int, error)     { return 0, syscall.EIO }
func (failingReadFile) ReadAt([]byte, int64) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: "f", Err: syscall.EIO}
}
func (failingReadFile) Close() error                       { return nil }
func (failingReadFile) WriteAt([]byte, int64) (int, error) { return 0, syscall.ENOSPC }
func (failingReadFile) Truncate(int64) error               { return syscall.EFBIG }
func (failingReadFile) Chtimes(time.Time, time.Time) error { return syscall.EPERM }
func (failingReadFile) Sync() error                        { return syscall.EIO }

// A file's errors reach the program as its filesystem's error codes,
// through descriptors and streams alike.
func TestFileErrors(t *testing.T) {
	ctx := context.Background()
	d := preopenHeld(t, &openDir{files: map[string]func(int) (fs.File, error){
		"f": func(int) (fs.File, error) { return failingReadFile{}, nil },
	}})
	f := openHeld(t, d, "f", 0, rw)
	if _, _, err := res2(f.Read(ctx, 1, 0)); err != types.ErrorCodeIo {
		t.Errorf("a failed read gives %v, want io", err)
	}
	if _, err := res1(f.Write(ctx, []byte("x"), 0)); err != types.ErrorCodeInsufficientSpace {
		t.Errorf("a failed write gives %v, want insufficient-space", err)
	}
	if err := res0(f.SetSize(ctx, 1)); err != types.ErrorCodeFileTooLarge {
		t.Errorf("a failed set-size gives %v, want file-too-large", err)
	}
	if err := res0(f.SetTimes(ctx, types.NewTimestampNow{}, types.NewTimestampNoChange{})); err != types.ErrorCodeNotPermitted {
		t.Errorf("a failed set-times gives %v, want not-permitted", err)
	}
	if err := res0(f.Sync(ctx)); err != types.ErrorCodeIo {
		t.Errorf("a failed sync gives %v, want io", err)
	}
	if err := res0(f.SyncData(ctx)); err != types.ErrorCodeIo {
		t.Errorf("a failed sync-data gives %v, want io", err)
	}
	in, _ := res1(f.ReadViaStream(ctx, 0))
	defer in.Close(ctx)
	_, err := res1(in.Impl().BlockingRead(ctx, 1))
	var failed streams.StreamErrorLastOperationFailed
	if !errors.As(err, &failed) {
		t.Fatalf("a failed stream read gives %v", err)
	}
	if c := (fsImpl{}).FilesystemErrorCode(ctx, failed.Value); !c.Some || c.Val != types.ErrorCodeIo {
		t.Errorf("its filesystem-error-code is %+v, want io", c)
	}
	out, _ := res1(f.WriteViaStream(ctx, 0))
	defer out.Close(ctx)
	if !errors.As(res0(out.Impl().BlockingWriteAndFlush(ctx, []byte("x"))), &failed) {
		t.Fatal("a failed stream write isn't last-operation-failed")
	}
	if c := (fsImpl{}).FilesystemErrorCode(ctx, failed.Value); !c.Some || c.Val != types.ErrorCodeInsufficientSpace {
		t.Errorf("its filesystem-error-code is %+v, want insufficient-space", c)
	}
}

// syncFile counts its syncs.
type syncFile struct {
	fileInfo
	syncs *int
}

func (f syncFile) Stat() (fs.FileInfo, error) { return f.fileInfo, nil }
func (syncFile) Read([]byte) (int, error)     { return 0, io.EOF }
func (syncFile) Close() error                 { return nil }
func (f syncFile) Sync() error                { *f.syncs++; return nil }

// sync and sync-data both call Sync. Without it, they succeed on
// directories and on files not opened to write, and are unsupported
// otherwise.
func TestSync(t *testing.T) {
	ctx := context.Background()
	syncs := 0
	d := preopenHeld(t, &openDir{files: map[string]func(int) (fs.File, error){
		"sync":  func(int) (fs.File, error) { return syncFile{syncs: &syncs}, nil },
		"plain": func(int) (fs.File, error) { return failingReadFile{}.asPlain(), nil },
	}})
	s := openHeld(t, d, "sync", 0, types.DescriptorFlagsRead)
	if err := res0(s.Sync(ctx)); err != nil || syncs != 1 {
		t.Errorf("sync: %v, %d syncs", err, syncs)
	}
	if err := res0(s.SyncData(ctx)); err != nil || syncs != 2 {
		t.Errorf("sync-data: %v, %d syncs", err, syncs)
	}
	for _, sync := range []func(*descriptor) error{
		func(d *descriptor) error { return res0(d.Sync(ctx)) },
		func(d *descriptor) error { return res0(d.SyncData(ctx)) },
	} {
		if err := sync(d); err != nil {
			t.Errorf("sync of a directory without Sync: %v", err)
		}
		if err := sync(openHeld(t, d, "plain", 0, types.DescriptorFlagsRead)); err != nil {
			t.Errorf("sync of a file without Sync, opened to read: %v", err)
		}
		if err := sync(openHeld(t, d, "plain", 0, types.DescriptorFlagsWrite)); err != types.ErrorCodeUnsupported {
			t.Errorf("sync of a file without Sync, opened to write, gives %v, want unsupported", err)
		}
	}
	// A host file opened to write syncs.
	_, root := newTempRoot(t, map[string]string{"f": "x"})
	f := openHeld(t, preopenHeld(t, RootFS(root)), "f", 0, rw)
	if err := res0(f.Sync(ctx)); err != nil {
		t.Errorf("sync of a host file: %v", err)
	}
	if err := res0(f.SyncData(ctx)); err != nil {
		t.Errorf("sync-data of a host file: %v", err)
	}
}

// plainFile is a file with only fs.File's methods.
type plainFile struct{ fileInfo }

func (f plainFile) Stat() (fs.FileInfo, error) { return f.fileInfo, nil }
func (plainFile) Read([]byte) (int, error)     { return 0, io.EOF }
func (plainFile) Close() error                 { return nil }

func (f failingReadFile) asPlain() fs.File { return plainFile{f.fileInfo} }

// set-size truncates or extends a file opened to write.
func TestSetSize(t *testing.T) {
	ctx := context.Background()
	dir, root := newTempRoot(t, map[string]string{"f": "hello"})
	d := preopenHeld(t, RootFS(root))
	f := openHeld(t, d, "f", 0, types.DescriptorFlagsWrite)
	if err := res0(f.SetSize(ctx, 2)); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "f")); string(b) != "he" {
		t.Errorf("truncated to 2: %q", b)
	}
	if err := res0(f.SetSize(ctx, 4)); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "f")); string(b) != "he\x00\x00" {
		t.Errorf("extended to 4: %q", b)
	}
	// A file without Truncate can't.
	p := preopenHeld(t, &openDir{files: map[string]func(int) (fs.File, error){
		"plain": func(int) (fs.File, error) { return plainFile{}, nil },
	}})
	if err := res0(openHeld(t, p, "plain", 0, types.DescriptorFlagsWrite).SetSize(ctx, 0)); err != types.ErrorCodeUnsupported {
		t.Errorf("set-size of a file without Truncate gives %v, want unsupported", err)
	}
}

// set-times and set-times-at set a file's times: to a timestamp, to now,
// or leave one as it is.
func TestSetTimes(t *testing.T) {
	ctx := context.Background()
	dir, root := newTempRoot(t, map[string]string{"f": "x", "g": "y", "sub/": ""})
	old := time.Unix(1e9, 0)
	for _, n := range []string{"f", "g"} {
		if err := os.Chtimes(filepath.Join(dir, n), old, old); err != nil {
			t.Fatal(err)
		}
	}
	at := func(s uint64, ns uint32) types.NewTimestamp {
		return types.NewTimestampTimestamp{Value: types.Datetime{Seconds: s, Nanoseconds: ns}}
	}
	mtime := func(n string) time.Time {
		t.Helper()
		fi, err := os.Stat(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		return fi.ModTime()
	}
	d := preopenHeld(t, RootFS(root))
	f := openHeld(t, d, "f", 0, types.DescriptorFlagsRead)

	// A file's times may be set though it was opened only to read: its
	// directory may be changed.
	if err := res0(f.SetTimes(ctx, types.NewTimestampNoChange{}, at(2e9, 5000))); err != nil {
		t.Fatal(err)
	}
	if m := mtime("f"); !m.Equal(time.Unix(2e9, 5000)) {
		t.Errorf("set-times to 2e9 s 5000 ns: the file's mtime is %v", m)
	}
	st, err := res1(f.Stat(ctx))
	if err != nil {
		t.Fatal(err)
	}
	if st.DataModificationTimestamp.Val != (types.Datetime{Seconds: 2e9, Nanoseconds: 5000}) {
		t.Errorf("stat's mtime is %+v", st.DataModificationTimestamp)
	}
	if a := st.DataAccessTimestamp; !a.Some || a.Val.Seconds != 1e9 {
		t.Errorf("no-change changed the access time: %+v", a)
	}
	// Now, for the access time; the modification time unchanged.
	before := time.Now().Add(-time.Second)
	if err := res0(f.SetTimes(ctx, types.NewTimestampNow{}, types.NewTimestampNoChange{})); err != nil {
		t.Fatal(err)
	}
	st, _ = res1(f.Stat(ctx))
	if a := st.DataAccessTimestamp; !a.Some || int64(a.Val.Seconds) < before.Unix() {
		t.Errorf("set-times to now: the access time is %+v, before %v", a, before)
	}
	if m := mtime("f"); !m.Equal(time.Unix(2e9, 5000)) {
		t.Errorf("set-times of the access time changed the mtime to %v", m)
	}

	// set-times-at, by path, also in a subdirectory's.
	if err := res0(d.SetTimesAt(ctx, 0, "g", at(3e9, 0), at(3e9, 0))); err != nil {
		t.Fatal(err)
	}
	if m := mtime("g"); !m.Equal(time.Unix(3e9, 0)) {
		t.Errorf("set-times-at: g's mtime is %v", m)
	}
	sub := openHeld(t, d, "sub", types.OpenFlagsDirectory, types.DescriptorFlagsRead)
	if err := res0(sub.SetTimesAt(ctx, 0, "../g", types.NewTimestampNoChange{}, types.NewTimestampNow{})); err != types.ErrorCodeNotPermitted {
		t.Errorf("set-times-at ../g from a subdirectory gives %v, want not-permitted", err)
	}
	if err := res0(sub.SetTimes(ctx, at(4e9, 0), at(4e9, 0))); err != nil {
		t.Errorf("set-times of a directory: %v", err)
	}
	if m := mtime("sub"); !m.Equal(time.Unix(4e9, 0)) {
		t.Errorf("set-times of a directory: its mtime is %v", m)
	}
	if err := res0(d.SetTimesAt(ctx, 0, "missing", types.NewTimestampNow{}, types.NewTimestampNow{})); err != types.ErrorCodeNoEntry {
		t.Errorf("set-times-at of a missing file gives %v, want no-entry", err)
	}
	huge := types.NewTimestampTimestamp{Value: types.Datetime{Seconds: math.MaxUint64}}
	if err := res0(d.SetTimesAt(ctx, 0, "g", types.NewTimestampNow{}, huge)); err != types.ErrorCodeOverflow {
		t.Errorf("set-times-at to 2^64-1 s gives %v, want overflow", err)
	}

	// A file without Chtimes can't.
	p := preopenHeld(t, &openDir{files: map[string]func(int) (fs.File, error){
		"plain": func(int) (fs.File, error) { return plainFile{}, nil },
	}})
	if err := res0(openHeld(t, p, "plain", 0, types.DescriptorFlagsRead).SetTimes(ctx, types.NewTimestampNow{}, types.NewTimestampNow{})); err != types.ErrorCodeUnsupported {
		t.Errorf("set-times of a file without Chtimes gives %v, want unsupported", err)
	}
}

// set-times-at without symlink-follow sets a symlink's own times, wherever
// it points, and with it, or with a final slash, those of what it links
// to, inside the filesystem only.
func TestSetTimesAtSymlink(t *testing.T) {
	ctx := context.Background()
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	dir, root := newTempRoot(t, map[string]string{"f": "x", "sub/": ""})
	symlinkOrSkip(t, "f", filepath.Join(dir, "l"))
	symlinkOrSkip(t, filepath.Join("..", "f"), filepath.Join(dir, "sub", "l"))
	symlinkOrSkip(t, "missing", filepath.Join(dir, "dangling"))
	symlinkOrSkip(t, outside, filepath.Join(dir, "out"))
	symlinkOrSkip(t, "sub", filepath.Join(dir, "dl"))
	old := time.Unix(1e9, 0)
	for _, p := range []string{outside, filepath.Join(dir, "f"), filepath.Join(dir, "sub")} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	d := preopenHeld(t, RootFS(root))
	at := func(s uint64) types.NewTimestamp {
		return types.NewTimestampTimestamp{Value: types.Datetime{Seconds: s}}
	}
	// times are p's access and modification times, in seconds, not
	// following a symlink.
	times := func(p string) [2]uint64 {
		t.Helper()
		st, err := res1(d.StatAt(ctx, 0, p))
		if err != nil {
			t.Fatalf("stat-at %s: %v", p, err)
		}
		return [2]uint64{st.DataAccessTimestamp.Val.Seconds, st.DataModificationTimestamp.Val.Seconds}
	}
	set := func(pf types.PathFlags, p string, atime, mtime types.NewTimestamp) error {
		t.Helper()
		return res0(d.SetTimesAt(ctx, pf, p, atime, mtime))
	}
	follow := types.PathFlagsSymlinkFollow

	if err := set(0, "l", at(5e9), at(5e9)); err != nil {
		t.Fatal(err)
	}
	if got := times("l"); got != [2]uint64{5e9, 5e9} {
		t.Errorf("l's own times are %v", got)
	}
	if got := times("f"); got != [2]uint64{1e9, 1e9} {
		t.Errorf("setting l's times set f's to %v", got)
	}
	// Unchanged, the access time stays.
	if err := set(0, "l", types.NewTimestampNoChange{}, at(4e9)); err != nil {
		t.Fatal(err)
	}
	if got := times("l"); got != [2]uint64{5e9, 4e9} {
		t.Errorf("l's times are %v, the access time unchanged", got)
	}
	// Following l reads it, which may set its access time (Linux's
	// relatime does): only its modification time stays.
	if err := set(follow, "l", at(6e9), at(6e9)); err != nil {
		t.Fatal(err)
	}
	if got, l := times("f"), times("l"); got != [2]uint64{6e9, 6e9} || l[1] != 4e9 {
		t.Errorf("following l: f's times are %v, l's %v", got, l)
	}
	// In a subdirectory.
	if err := set(0, "sub/l", at(7e9), at(7e9)); err != nil {
		t.Fatal(err)
	}
	if got, f := times("sub/l"), times("f"); got != [2]uint64{7e9, 7e9} || f != [2]uint64{6e9, 6e9} {
		t.Errorf("sub/l's times are %v, f's %v", got, f)
	}
	// A symlink to nothing has times of its own.
	if err := set(0, "dangling", at(8e9), at(8e9)); err != nil {
		t.Fatal(err)
	}
	if got := times("dangling"); got != [2]uint64{8e9, 8e9} {
		t.Errorf("dangling's times are %v", got)
	}
	if err := set(follow, "dangling", at(8e9), at(8e9)); err != types.ErrorCodeNoEntry {
		t.Errorf("following dangling gives %v, want no-entry", err)
	}
	// A symlink out of the filesystem has times of its own, and what it
	// links to is out of reach.
	if err := set(0, "out", at(9e9), at(9e9)); err != nil {
		t.Fatal(err)
	}
	if got := times("out"); got != [2]uint64{9e9, 9e9} {
		t.Errorf("out's times are %v", got)
	}
	if err := set(follow, "out", at(9e9), at(9e9)); err == nil {
		t.Error("following out succeeded")
	}
	if fi, err := os.Stat(outside); err != nil || !fi.ModTime().Equal(old) {
		t.Errorf("the file outside: %v, mtime %v", err, fi.ModTime())
	}
	// A final slash follows.
	if err := set(0, "dl/", at(3e9), at(3e9)); err != nil {
		t.Fatal(err)
	}
	if got := times("sub"); got != [2]uint64{3e9, 3e9} {
		t.Errorf("dl/ set sub's times to %v", got)
	}
	// So does a final ".".
	if err := set(0, "dl/.", at(25e8), at(25e8)); err != nil {
		t.Fatal(err)
	}
	if got := times("sub"); got != [2]uint64{25e8, 25e8} {
		t.Errorf("dl/. set sub's times to %v", got)
	}
	// What a path ending in a slash or "." names must be a directory.
	for _, p := range []string{"f/", "f/.", "l/"} {
		for _, pf := range []types.PathFlags{0, follow} {
			if err := set(pf, p, at(2e9), at(2e9)); err != types.ErrorCodeNotDirectory {
				t.Errorf("set-times-at %s (flags %v) gives %v, want not-directory", p, pf, err)
			}
		}
	}
	if got := times("f"); got != [2]uint64{6e9, 6e9} {
		t.Errorf("f's times are %v, after failing to set them", got)
	}
	// Not a symlink, its times are set either way.
	if err := set(0, "f", at(2e9), at(2e9)); err != nil {
		t.Fatal(err)
	}
	if got := times("f"); got != [2]uint64{2e9, 2e9} {
		t.Errorf("f's times are %v", got)
	}

	// Without LchtimesAt, a symlink's own times can't be set; a file's are.
	d = preopenHeld(t, noLchtimesFS{RootFS(root)})
	if err := set(0, "l", at(5e9), at(5e9)); err != types.ErrorCodeUnsupported {
		t.Errorf("without LchtimesAt, set-times-at of a symlink gives %v, want unsupported", err)
	}
	if err := set(0, "f", at(3e9), at(3e9)); err != nil {
		t.Fatal(err)
	}
	if got := times("f"); got != [2]uint64{3e9, 3e9} {
		t.Errorf("without LchtimesAt, f's times are %v", got)
	}

	// A wrapper overriding ChtimesAt isn't gone around through the
	// LchtimesAt of what it wraps.
	d = preopenHeld(t, denyChtimesFS{RootFS(root)})
	if err := set(0, "f", at(1e9), at(1e9)); err != types.ErrorCodeNotPermitted {
		t.Errorf("set-times-at of a file, ChtimesAt denying, gives %v, want not-permitted", err)
	}
	if err := set(0, "l", at(1e9), at(1e9)); err != types.ErrorCodeUnsupported {
		t.Errorf("set-times-at of a symlink, ChtimesAt denying, gives %v, want unsupported", err)
	}
	if f, l := times("f"), times("l"); f != [2]uint64{3e9, 3e9} || l[1] != 4e9 {
		t.Errorf("ChtimesAt denying, f's times are %v, l's %v", f, l)
	}
}

// denyChtimesFS is a filesystem whose directories deny ChtimesAt, and
// otherwise are what they wrap.
type denyChtimesFS struct{ fs.FS }

func (n denyChtimesFS) Open(name string) (fs.File, error) {
	f, err := n.FS.Open(name)
	if err != nil {
		return nil, err
	}
	return denyChtimesDir{f}, nil
}

type denyChtimesDir struct{ fs.File }

func (d denyChtimesDir) Unwrap() fs.File                            { return d.File }
func (denyChtimesDir) ChtimesAt(string, time.Time, time.Time) error { return syscall.EPERM }

// noLchtimesFS is a filesystem whose directories have its own
// directories' methods but LchtimesAt.
type noLchtimesFS struct{ fs.FS }

func (n noLchtimesFS) Open(name string) (fs.File, error) {
	f, err := n.FS.Open(name)
	if err != nil {
		return nil, err
	}
	return noLchtimesDir{f}, nil
}

type noLchtimesDir struct{ fs.File }

func (d noLchtimesDir) OpenAt(name string, flag int, perm fs.FileMode) (fs.File, error) {
	return d.File.(OpenAter).OpenAt(name, flag, perm)
}
func (d noLchtimesDir) StatAt(name string) (fs.FileInfo, error) {
	return d.File.(StatAter).StatAt(name)
}
func (d noLchtimesDir) LstatAt(name string) (fs.FileInfo, error) {
	return d.File.(LstatAter).LstatAt(name)
}
func (d noLchtimesDir) ChtimesAt(name string, atime, mtime time.Time) error {
	return d.File.(ChtimesAter).ChtimesAt(name, atime, mtime)
}

// stat and stat-at: a file's type, size, links and times; stat-at follows
// a symlink only if asked to.
func TestStat(t *testing.T) {
	ctx := context.Background()
	dir, root := newTempRoot(t, map[string]string{"f": "hello", "sub/": ""})
	d := preopenHeld(t, RootFS(root))
	st, err := res1(d.StatAt(ctx, 0, "f"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Type != types.DescriptorTypeRegularFile || st.Size != 5 || st.LinkCount != 1 || !st.DataModificationTimestamp.Some || !st.StatusChangeTimestamp.Some || !st.DataAccessTimestamp.Some {
		t.Errorf("stat-at f = %+v", st)
	}
	if st, _ := res1(d.StatAt(ctx, 0, "sub")); st.Type != types.DescriptorTypeDirectory {
		t.Errorf("stat-at sub: type %v", st.Type)
	}
	if _, err := res1(d.StatAt(ctx, 0, "missing")); err != types.ErrorCodeNoEntry {
		t.Errorf("stat-at of a missing file gives %v, want no-entry", err)
	}
	if runtime.GOOS != "windows" {
		// Hard links count where the host has them.
		if err := os.Link(filepath.Join(dir, "f"), filepath.Join(dir, "f2")); err != nil {
			t.Fatal(err)
		}
		if st, _ := res1(d.StatAt(ctx, 0, "f")); st.LinkCount != 2 {
			t.Errorf("a file with two links has link count %d", st.LinkCount)
		}
	}
	symlinkOrSkip(t, "f", filepath.Join(dir, "l"))
	if st, _ := res1(d.StatAt(ctx, 0, "l")); st.Type != types.DescriptorTypeSymbolicLink {
		t.Errorf("stat-at of a symlink, not followed: type %v", st.Type)
	}
	if st, _ := res1(d.StatAt(ctx, types.PathFlagsSymlinkFollow, "l")); st.Type != types.DescriptorTypeRegularFile || st.Size != 5 {
		t.Errorf("stat-at of a symlink, followed: %+v", st)
	}
}

// A file whose times the filesystem doesn't know: only its modification
// time, as each; before 1970, none.
func TestStatWithoutTimes(t *testing.T) {
	st := statOf(fileInfo{})
	if st.DataAccessTimestamp.Some || st.DataModificationTimestamp.Some || st.StatusChangeTimestamp.Some {
		t.Errorf("a file of year 1 has times: %+v", st)
	}
	if st.LinkCount != 1 || st.Type != types.DescriptorTypeRegularFile {
		t.Errorf("stat = %+v", st)
	}
	mt := time.Unix(1e9, 7)
	st = statOf(timedInfo{mt})
	for name, ts := range map[string]component.Option[types.Datetime]{"access": st.DataAccessTimestamp, "modification": st.DataModificationTimestamp, "status change": st.StatusChangeTimestamp} {
		if !ts.Some || ts.Val != (types.Datetime{Seconds: 1e9, Nanoseconds: 7}) {
			t.Errorf("%s time = %+v, want the modification time", name, ts)
		}
	}
}

type timedInfo struct{ mtime time.Time }

func (timedInfo) Name() string         { return "x" }
func (timedInfo) Size() int64          { return 0 }
func (timedInfo) Mode() fs.FileMode    { return 0o644 }
func (i timedInfo) ModTime() time.Time { return i.mtime }
func (timedInfo) IsDir() bool          { return false }
func (timedInfo) Sys() any             { return nil }

// wrappedDescriptor is a descriptor's implementation that isn't a
// *descriptor.
type wrappedDescriptor struct{ *descriptor }

// metadata-hash identifies a file by device and inode where the host has
// them: two descriptors of one file are the same object.
func TestMetadataHashHost(t *testing.T) {
	ctx := context.Background()
	_, root := newTempRoot(t, map[string]string{"f": "x", "g": "y"})
	d := preopenHeld(t, RootFS(root))
	f1 := openHeld(t, d, "f", 0, types.DescriptorFlagsRead)
	f2 := openHeld(t, d, "./f", 0, types.DescriptorFlagsRead)
	g := openHeld(t, d, "g", 0, types.DescriptorFlagsRead)
	h1, err1 := res1(f1.MetadataHash(ctx))
	h2, err2 := res1(d.MetadataHashAt(ctx, 0, "f"))
	hg, err3 := res1(g.MetadataHash(ctx))
	if err1 != nil || err2 != nil || err3 != nil {
		t.Fatal(err1, err2, err3)
	}
	if h1 != h2 {
		t.Error("a file's hash differs from its hash by path")
	}
	if h1 == hg {
		t.Error("two files have the same hash")
	}
	if !f1.IsSameObject(ctx, types.NewDescriptor(f2)) {
		t.Error("two descriptors of one file aren't the same object")
	}
	if f1.IsSameObject(ctx, types.NewDescriptor(g)) {
		t.Error("descriptors of two files are the same object")
	}
	if f1.IsSameObject(ctx, types.NewDescriptor(wrappedDescriptor{f2})) {
		t.Error("a descriptor not of this package is the same object")
	}
	if _, err := res1(d.MetadataHashAt(ctx, 0, "missing")); err != types.ErrorCodeNoEntry {
		t.Errorf("metadata-hash-at of a missing file gives %v", err)
	}
	if runtime.GOOS == "windows" {
		return // os.FileInfo has no file IDs there: files are hashed by path
	}
	// A file renamed is the same file.
	if err := res0(d.RenameAt(ctx, "g", types.NewDescriptor(d), "g2")); err != nil {
		t.Fatal(err)
	}
	if h, _ := res1(d.MetadataHashAt(ctx, 0, "g2")); h != hg {
		t.Error("a renamed host file hashes differently")
	}
}

// read-directory lists a directory, from the start each time, with each
// entry's type.
func TestReadDirectory(t *testing.T) {
	ctx := context.Background()
	dir, root := newTempRoot(t, map[string]string{"f": "x", "sub/": ""})
	d := preopenHeld(t, RootFS(root))
	want := map[string]types.DescriptorType{"f": types.DescriptorTypeRegularFile, "sub": types.DescriptorTypeDirectory}
	if err := os.Symlink("f", filepath.Join(dir, "l")); err == nil {
		want["l"] = types.DescriptorTypeSymbolicLink
	}
	for i := range 2 {
		s, err := res1(d.ReadDirectory(ctx))
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]types.DescriptorType{}
		for {
			e, err := res1(s.Impl().ReadDirectoryEntry(ctx))
			if err != nil {
				t.Fatal(err)
			}
			if !e.Some {
				break
			}
			got[e.Val.Name] = e.Val.Type
		}
		s.Close(ctx)
		if !maps.Equal(got, want) {
			t.Errorf("listing %d: %v, want %v", i, got, want)
		}
	}
}

// create-directory-at, remove-directory-at and unlink-file-at, and the
// errors the host gives.
func TestDirectoryChanges(t *testing.T) {
	ctx := context.Background()
	dir, root := newTempRoot(t, map[string]string{"f": "x", "full/f": "x", "empty/": ""})
	d := preopenHeld(t, RootFS(root))
	if err := res0(d.CreateDirectoryAt(ctx, "new")); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "new")); err != nil || !fi.IsDir() {
		t.Errorf("create-directory-at: %v", err)
	}
	for name, c := range map[string]struct {
		err  error
		want types.ErrorCode
	}{
		"create-directory-at of an existing one": {res0(d.CreateDirectoryAt(ctx, "new")), types.ErrorCodeExist},
		"create-directory-at in a missing one":   {res0(d.CreateDirectoryAt(ctx, "missing/x")), types.ErrorCodeNoEntry},
		"create-directory-at ..":                 {res0(d.CreateDirectoryAt(ctx, "new/..")), types.ErrorCodeExist},
		"remove-directory-at of a full one":      {res0(d.RemoveDirectoryAt(ctx, "full")), types.ErrorCodeNotEmpty},
		"remove-directory-at of a file":          {res0(d.RemoveDirectoryAt(ctx, "f")), types.ErrorCodeNotDirectory},
		"remove-directory-at of a missing one":   {res0(d.RemoveDirectoryAt(ctx, "missing")), types.ErrorCodeNoEntry},
		"unlink-file-at of a directory":          {res0(d.UnlinkFileAt(ctx, "empty")), types.ErrorCodeIsDirectory},
		"unlink-file-at of a missing file":       {res0(d.UnlinkFileAt(ctx, "missing")), types.ErrorCodeNoEntry},
		"unlink-file-at .":                       {res0(d.UnlinkFileAt(ctx, ".")), types.ErrorCodeInvalid},
		"unlink-file-at ..":                      {res0(d.UnlinkFileAt(ctx, "empty/..")), types.ErrorCodeInvalid},
		"symlink-at ..":                          {res0(d.SymlinkAt(ctx, "f", "empty/..")), types.ErrorCodeExist},
	} {
		if c.err != c.want {
			t.Errorf("%s gives %v, want %v", name, c.err, c.want)
		}
	}
	if err := res0(d.RemoveDirectoryAt(ctx, "empty")); err != nil {
		t.Errorf("remove-directory-at: %v", err)
	}
	if err := res0(d.UnlinkFileAt(ctx, "f")); err != nil {
		t.Errorf("unlink-file-at: %v", err)
	}
	for _, n := range []string{"empty", "f", "full/f"} {
		_, err := os.Stat(filepath.Join(dir, n))
		if want := n == "full/f"; (err == nil) != want {
			t.Errorf("%s exists: %v, want %v", n, err == nil, want)
		}
	}
}

// symlink-at and readlink-at.
func TestSymlinks(t *testing.T) {
	ctx := context.Background()
	dir, root := newTempRoot(t, map[string]string{"f": "hello"})
	symlinkOrSkip(t, "f", filepath.Join(dir, "probe"))
	d := preopenHeld(t, RootFS(root))
	if err := res0(d.SymlinkAt(ctx, "f", "l")); err != nil {
		t.Fatal(err)
	}
	if s, err := res1(d.ReadlinkAt(ctx, "l")); s != "f" || err != nil {
		t.Errorf("readlink-at = %q, %v", s, err)
	}
	if err := res0(d.SymlinkAt(ctx, "f", "l")); err != types.ErrorCodeExist {
		t.Errorf("symlink-at over a symlink gives %v, want exist", err)
	}
	if _, err := res1(d.ReadlinkAt(ctx, "missing")); err != types.ErrorCodeNoEntry {
		t.Errorf("readlink-at of a missing file gives %v, want no-entry", err)
	}
	if runtime.GOOS != "windows" {
		if _, err := res1(d.ReadlinkAt(ctx, "f")); err != types.ErrorCodeInvalid {
			t.Errorf("readlink-at of a file gives %v, want invalid", err)
		}
	}
	// open-at follows it if asked to; else it's a loop, as O_NOFOLLOW has it.
	if _, err := res1(d.OpenAt(ctx, 0, "l", 0, types.DescriptorFlagsRead)); err != types.ErrorCodeLoop {
		t.Errorf("open-at of a symlink, not followed, gives %v, want loop", err)
	}
	if g, err := res1(d.OpenAt(ctx, types.PathFlagsSymlinkFollow, "l", 0, types.DescriptorFlagsRead)); err != nil {
		t.Error(err)
	} else {
		g.Close(ctx)
	}
	// unlink-file-at removes the link, not its target.
	if err := res0(d.UnlinkFileAt(ctx, "l")); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "f")); string(b) != "hello" || err != nil {
		t.Errorf("the target is %q, %v", b, err)
	}
}

// link-at and rename-at, within a filesystem and across filesystems.
func TestLinkAndRename(t *testing.T) {
	ctx := context.Background()
	dir, root := newTempRoot(t, map[string]string{"f": "hello", "sub/": "", "g": "g"})
	_, other := newTempRoot(t, nil)
	d := preopenHeld(t, RootFS(root))
	sub := openHeld(t, d, "sub", types.OpenFlagsDirectory, types.DescriptorFlagsRead)
	od := preopenHeld(t, RootFS(other))
	ro := preopenHeld(t, ReadOnlyFS(RootFS(root)))

	if err := res0(d.LinkAt(ctx, 0, "f", types.NewDescriptor(sub), "f-link")); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "sub", "f-link")); string(b) != "hello" || err != nil {
		t.Errorf("the link reads %q, %v", b, err)
	}
	if err := res0(sub.RenameAt(ctx, "f-link", types.NewDescriptor(d), "moved")); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "moved")); string(b) != "hello" || err != nil {
		t.Errorf("the renamed link reads %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sub", "f-link")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the link is still there after rename: %v", err)
	}
	for name, c := range map[string]struct {
		err  error
		want types.ErrorCode
	}{
		"link-at to another filesystem":         {res0(d.LinkAt(ctx, 0, "f", types.NewDescriptor(od), "x")), types.ErrorCodeCrossDevice},
		"rename-at to another filesystem":       {res0(d.RenameAt(ctx, "f", types.NewDescriptor(od), "x")), types.ErrorCodeCrossDevice},
		"link-at to a read-only directory":      {res0(d.LinkAt(ctx, 0, "f", types.NewDescriptor(ro), "x")), types.ErrorCodeReadOnly},
		"link-at from a read-only directory":    {res0(ro.LinkAt(ctx, 0, "f", types.NewDescriptor(d), "x")), types.ErrorCodeReadOnly},
		"link-at over a file":                   {res0(d.LinkAt(ctx, 0, "f", types.NewDescriptor(d), "g")), types.ErrorCodeExist},
		"link-at of a missing file":             {res0(d.LinkAt(ctx, 0, "missing", types.NewDescriptor(d), "x")), types.ErrorCodeNoEntry},
		"link-at to ..":                         {res0(d.LinkAt(ctx, 0, "f", types.NewDescriptor(sub), "x/..")), types.ErrorCodeInvalid},
		"link-at of .":                          {res0(d.LinkAt(ctx, 0, ".", types.NewDescriptor(sub), "x")), types.ErrorCodeInvalid},
		"link-at out of the filesystem":         {res0(d.LinkAt(ctx, 0, "f", types.NewDescriptor(sub), "../../x")), types.ErrorCodeNotPermitted},
		"link-at to a descriptor not of wasi's": {res0(d.LinkAt(ctx, 0, "f", types.NewDescriptor(wrappedDescriptor{sub}), "x")), types.ErrorCodeBadDescriptor},
		"rename-at to ..":                       {res0(d.RenameAt(ctx, "f", types.NewDescriptor(sub), "x/..")), types.ErrorCodeInvalid},
		"rename-at of a missing file":           {res0(d.RenameAt(ctx, "missing", types.NewDescriptor(d), "x")), types.ErrorCodeNoEntry},
	} {
		if c.err != c.want {
			t.Errorf("%s gives %v, want %v", name, c.err, c.want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "x")); err == nil {
		t.Error("a failed link or rename made x")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "g")); string(b) != "g" {
		t.Errorf("g holds %q", b)
	}
}
