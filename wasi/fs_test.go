package wasi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	types "github.com/partite-ai/watigo/wasi/bindings/wasi/filesystem/types"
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
