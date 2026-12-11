//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"

	types "github.com/partite-ai/watigo/wasi/bindings/wasi/filesystem/types"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/io/streams"
)

// seekReadFile is a file with Seek and Read, but no ReadAt.
type seekReadFile struct {
	fileInfo
	r *strings.Reader
}

func (f seekReadFile) Stat() (fs.FileInfo, error)                { return f.fileInfo, nil }
func (f seekReadFile) Read(b []byte) (int, error)                { return f.r.Read(b) }
func (f seekReadFile) Seek(off int64, whence int) (int64, error) { return f.r.Seek(off, whence) }
func (seekReadFile) Close() error                                { return nil }

// seekWriteFile is a file with Seek and Write, but no WriteAt.
type seekWriteFile struct {
	fileInfo
	b   []byte
	pos int64
}

func (f *seekWriteFile) Stat() (fs.FileInfo, error) { return f.fileInfo, nil }
func (f *seekWriteFile) Read([]byte) (int, error)   { return 0, io.EOF }
func (f *seekWriteFile) Close() error               { return nil }
func (f *seekWriteFile) Seek(off int64, whence int) (int64, error) {
	if whence != io.SeekStart || off < 0 {
		return 0, syscall.EINVAL
	}
	f.pos = off
	return off, nil
}
func (f *seekWriteFile) Write(b []byte) (int, error) {
	if need := f.pos + int64(len(b)); need > int64(len(f.b)) {
		f.b = append(f.b, make([]byte, need-int64(len(f.b)))...)
	}
	n := copy(f.b[f.pos:], b)
	f.pos += int64(n)
	return n, nil
}

// readAtWriteFile can be read at an offset, but only written in order.
type readAtWriteFile struct {
	fileInfo
	data string
	out  *bytes.Buffer
}

func (f readAtWriteFile) Stat() (fs.FileInfo, error) { return f.fileInfo, nil }
func (f readAtWriteFile) Read([]byte) (int, error)   { return 0, io.EOF }
func (f readAtWriteFile) ReadAt(b []byte, off int64) (int, error) {
	return strings.NewReader(f.data).ReadAt(b, off)
}
func (f readAtWriteFile) Write(b []byte) (int, error) { return f.out.Write(b) }
func (readAtWriteFile) Close() error                  { return nil }

// writeAtReadFile can be written at an offset, but only read in order.
type writeAtReadFile struct {
	sizedInfo
	r   io.Reader
	out []byte
}

func (f *writeAtReadFile) Stat() (fs.FileInfo, error) { return f.sizedInfo, nil }
func (f *writeAtReadFile) Read(b []byte) (int, error) { return f.r.Read(b) }
func (f *writeAtReadFile) WriteAt(b []byte, off int64) (int, error) {
	if need := off + int64(len(b)); need > int64(len(f.out)) {
		f.out = append(f.out, make([]byte, need-int64(len(f.out)))...)
	}
	return copy(f.out[off:], b), nil
}
func (*writeAtReadFile) Close() error { return nil }

// sizedInfo is a file of a size.
type sizedInfo struct {
	fileInfo
	size int64
}

func (s sizedInfo) Size() int64 { return s.size }

// What a file can do follows from its methods: reads and writes at an
// offset use ReadAt and WriteAt, or Seek; a file without either is read
// or written in order.
func TestFileCapabilities(t *testing.T) {
	ctx := context.Background()
	sw := &seekWriteFile{}
	var seqOut bytes.Buffer
	wr := &writeAtReadFile{r: strings.NewReader("in order"), sizedInfo: sizedInfo{size: 3}}
	d := preopenHeld(t, &openDir{files: map[string]func(int) (fs.File, error){
		"seek-read":  func(int) (fs.File, error) { return seekReadFile{r: strings.NewReader("0123456789")}, nil },
		"seek-write": func(int) (fs.File, error) { return sw, nil },
		"read-at":    func(int) (fs.File, error) { return readAtWriteFile{data: "abcdef", out: &seqOut}, nil },
		"write-at":   func(int) (fs.File, error) { return wr, nil },
		"plain":      func(int) (fs.File, error) { return plainFile{}, nil },
	}})

	// Seek and Read: any offset, back as well as forward.
	f := openHeld(t, d, "seek-read", 0, types.DescriptorFlagsRead)
	if _, ok := f.file.f.(*sequentialFile); ok {
		t.Error("a file with Seek is read in order")
	}
	for _, c := range []struct {
		off  uint64
		want string
	}{{5, "567"}, {1, "123"}, {8, "89"}} {
		if b, _, err := res2(f.Read(ctx, 3, c.off)); string(b) != c.want || err != nil {
			t.Errorf("read at %d = %q, %v; want %q", c.off, b, err, c.want)
		}
	}

	// Seek and Write.
	f = openHeld(t, d, "seek-write", 0, types.DescriptorFlagsWrite)
	f.Write(ctx, []byte("world"), 6)
	f.Write(ctx, []byte("hello "), 0)
	if string(sw.b) != "hello world" {
		t.Errorf("writes at offsets made %q", sw.b)
	}

	// ReadAt, but only Write: reads at any offset, writes in order. An
	// append writes at the position.
	f = openHeld(t, d, "read-at", 0, rw)
	if b, _, err := res2(f.Read(ctx, 2, 3)); string(b) != "de" || err != nil {
		t.Errorf("read at 3 = %q, %v", b, err)
	}
	if n, err := res1(f.Write(ctx, []byte("ab"), 0)); n != 2 || err != nil {
		t.Errorf("write at 0 = %d, %v", n, err)
	}
	if _, err := res1(f.Write(ctx, []byte("x"), 5)); err != types.ErrorCodeInvalidSeek {
		t.Errorf("a write ahead of the position gives %v, want invalid-seek", err)
	}
	if _, err := res1(f.Write(ctx, []byte("x"), 0)); err != types.ErrorCodeInvalidSeek {
		t.Errorf("a write behind the position gives %v, want invalid-seek", err)
	}
	app, _ := res1(f.AppendViaStream(ctx))
	if err := res0(app.Impl().BlockingWriteAndFlush(ctx, []byte("cd"))); err != nil {
		t.Errorf("append: %v", err)
	}
	app.Close(ctx)
	if seqOut.String() != "abcd" {
		t.Errorf("wrote %q in order", seqOut.String())
	}

	// WriteAt, but only Read: written at offsets, read in order. An
	// append writes at the end its Stat gives.
	f = openHeld(t, d, "write-at", 0, rw)
	if b, _, err := res2(f.Read(ctx, 2, 0)); string(b) != "in" || err != nil {
		t.Errorf("read at 0 = %q, %v", b, err)
	}
	if b, _, err := res2(f.Read(ctx, 2, 3)); string(b) != "or" || err != nil {
		t.Errorf("read at 3, skipping ahead = %q, %v", b, err)
	}
	if _, _, err := res2(f.Read(ctx, 2, 0)); err != types.ErrorCodeInvalidSeek {
		t.Errorf("a read behind the position gives %v, want invalid-seek", err)
	}
	f.Write(ctx, []byte("xyz"), 0)
	app, _ = res1(f.AppendViaStream(ctx))
	app.Impl().BlockingWriteAndFlush(ctx, []byte("!"))
	app.Close(ctx)
	if string(wr.out) != "xyz!" {
		t.Errorf("wrote %q at offsets", wr.out)
	}

	// Neither Write nor WriteAt: a file opened to write can't be written.
	f = openHeld(t, d, "plain", 0, types.DescriptorFlagsWrite)
	if _, err := res1(f.Write(ctx, []byte("x"), 0)); err != types.ErrorCodeUnsupported {
		t.Errorf("writing a file without Write gives %v, want unsupported", err)
	}
	out, _ := res1(f.WriteViaStream(ctx, 0))
	defer out.Close(ctx)
	var failed streams.StreamErrorLastOperationFailed
	if !errors.As(res0(out.Impl().BlockingWriteAndFlush(ctx, []byte("x"))), &failed) {
		t.Fatal("a stream write to a file without Write didn't fail")
	}
	if c := (fsImpl{}).FilesystemErrorCode(ctx, failed.Value); c.Val != types.ErrorCodeUnsupported {
		t.Errorf("its code is %v, want unsupported", c.Val)
	}
}

// unwrapFile wraps a file through Unwrap; asFile through an As method.
type unwrapFile struct{ fs.File }

func (u unwrapFile) Unwrap() fs.File { return u.File }

type asFile struct {
	fs.File
	inner fs.File
}

func (a asFile) As(target any) bool {
	switch p := target.(type) {
	case *OpenAter:
		v, ok := a.inner.(OpenAter)
		*p = v
		return ok
	case **rootDir:
		v, ok := a.inner.(*rootDir)
		*p = v
		return ok
	}
	return false
}

// As finds a method on a file, or on one it wraps through Unwrap or an As
// method, as errors.As does.
func TestAs(t *testing.T) {
	_, root := newTempRoot(t, nil)
	dir, err := RootFS(root).Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if _, ok := As[OpenAter](dir); !ok {
		t.Error("a RootFS directory has no OpenAt")
	}
	wrapped := unwrapFile{unwrapFile{dir}}
	if d, ok := As[*rootDir](wrapped); !ok || d != dir {
		t.Errorf("As through two Unwraps = %v, %v", d, ok)
	}
	if _, ok := As[*os.File](wrapped); ok {
		t.Error("As found an *os.File embedded in a file, which it doesn't wrap")
	}
	byAs := asFile{File: plainFile{}, inner: dir}
	if o, ok := As[OpenAter](byAs); !ok || o != OpenAter(dir.(*rootDir)) {
		t.Errorf("As through an As method = %v, %v", o, ok)
	}
	if _, ok := As[Syncer](byAs); ok {
		t.Error("As found a Syncer its As method doesn't give")
	}
	if _, ok := As[Syncer](plainFile{}); ok {
		t.Error("As found a Syncer in a plain file")
	}
	if _, ok := As[Syncer](nil); ok {
		t.Error("As found a Syncer in nil")
	}

	// RenameAt and LinkAt recognize their own directories, wrapped.
	ctx := context.Background()
	d := preopenHeld(t, wrapFS{RootFS(root)})
	if err := res0(d.CreateDirectoryAt(ctx, "sub")); err != nil {
		t.Fatal(err)
	}
	sub := openHeld(t, d, "sub", types.OpenFlagsDirectory, types.DescriptorFlagsRead)
	if _, ok := sub.file.f.(unwrapFile); !ok {
		t.Fatalf("the subdirectory is a %T", sub.file.f)
	}
	if _, err := res1(d.OpenAt(ctx, 0, "f", types.OpenFlagsCreate, types.DescriptorFlagsWrite)); err != nil {
		t.Fatal(err)
	}
	if err := res0(d.RenameAt(ctx, "f", types.NewDescriptor(sub), "g")); err != nil {
		t.Errorf("rename-at into a wrapped directory: %v", err)
	}
	if err := res0(sub.LinkAt(ctx, 0, "g", types.NewDescriptor(d), "h")); err != nil {
		t.Errorf("link-at into a wrapped directory: %v", err)
	}
	// Through an As method too.
	rd := dir.(*rootDir)
	if err := rd.RenameAt("h", asFile{File: plainFile{}, inner: dir}, "i"); err != nil {
		t.Errorf("RenameAt into a directory found by As: %v", err)
	}
	// Not one of its own: EXDEV.
	if err := rd.RenameAt("i", plainFile{}, "j"); !errors.Is(err, syscall.EXDEV) {
		t.Errorf("RenameAt into another filesystem's directory gives %v, want EXDEV", err)
	}
	if err := rd.LinkAt("i", plainFile{}, "j"); !errors.Is(err, syscall.EXDEV) {
		t.Errorf("LinkAt into another filesystem's directory gives %v, want EXDEV", err)
	}
}

// wrapFS wraps its directories' files, so that methods are found through
// Unwrap.
type wrapFS struct{ fsys fs.FS }

func (w wrapFS) Open(name string) (fs.File, error) {
	f, err := w.fsys.Open(name)
	if err != nil {
		return nil, err
	}
	return wrapDir{unwrapFile{f}}, nil
}

type wrapDir struct{ unwrapFile }

func (w wrapDir) OpenAt(name string, flag int, perm fs.FileMode) (fs.File, error) {
	o, _ := As[OpenAter](w.File)
	f, err := o.OpenAt(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return unwrapFile{f}, nil
}

// Errors reach the program by their syscall.Errno, or else by io/fs's
// sentinel errors; errors.ErrUnsupported is unsupported, an error-code is
// passed through, and anything else is io.
func TestErrorCodes(t *testing.T) {
	_, root := newTempRoot(t, nil)
	_, escape := root.Open("../x") // os.Root's own error
	if escape == nil {
		t.Fatal("os.Root opened ../x")
	}
	cases := []struct {
		err  error
		want types.ErrorCode
	}{
		{syscall.EACCES, types.ErrorCodeAccess},
		{syscall.EAGAIN, types.ErrorCodeWouldBlock},
		{syscall.EALREADY, types.ErrorCodeAlready},
		{syscall.EBADF, types.ErrorCodeBadDescriptor},
		{syscall.EBUSY, types.ErrorCodeBusy},
		{syscall.EDEADLK, types.ErrorCodeDeadlock},
		{syscall.EDQUOT, types.ErrorCodeQuota},
		{syscall.EEXIST, types.ErrorCodeExist},
		{syscall.EFBIG, types.ErrorCodeFileTooLarge},
		{syscall.EILSEQ, types.ErrorCodeIllegalByteSequence},
		{syscall.EINPROGRESS, types.ErrorCodeInProgress},
		{syscall.EINTR, types.ErrorCodeInterrupted},
		{syscall.EINVAL, types.ErrorCodeInvalid},
		{syscall.EIO, types.ErrorCodeIo},
		{syscall.EISDIR, types.ErrorCodeIsDirectory},
		{syscall.ELOOP, types.ErrorCodeLoop},
		{syscall.EMLINK, types.ErrorCodeTooManyLinks},
		{syscall.EMSGSIZE, types.ErrorCodeMessageSize},
		{syscall.ENAMETOOLONG, types.ErrorCodeNameTooLong},
		{syscall.ENODEV, types.ErrorCodeNoDevice},
		{syscall.ENOENT, types.ErrorCodeNoEntry},
		{syscall.ENOLCK, types.ErrorCodeNoLock},
		{syscall.ENOMEM, types.ErrorCodeInsufficientMemory},
		{syscall.ENOSPC, types.ErrorCodeInsufficientSpace},
		{syscall.ENOTEMPTY, types.ErrorCodeNotEmpty},
		{syscall.ENOTSUP, types.ErrorCodeUnsupported},
		{syscall.ENOTTY, types.ErrorCodeNoTty},
		{syscall.ENXIO, types.ErrorCodeNoSuchDevice},
		{syscall.EOVERFLOW, types.ErrorCodeOverflow},
		{syscall.EPERM, types.ErrorCodeNotPermitted},
		{syscall.EPIPE, types.ErrorCodePipe},
		{syscall.EROFS, types.ErrorCodeReadOnly},
		{syscall.ESPIPE, types.ErrorCodeInvalidSeek},
		{syscall.ETXTBSY, types.ErrorCodeTextFileBusy},
		{syscall.EXDEV, types.ErrorCodeCrossDevice},
		{&fs.PathError{Op: "open", Path: "x", Err: syscall.ENOENT}, types.ErrorCodeNoEntry},
		{fmt.Errorf("deep: %w", &os.LinkError{Op: "link", Old: "a", New: "b", Err: syscall.EXDEV}), types.ErrorCodeCrossDevice},
		{fs.ErrNotExist, types.ErrorCodeNoEntry},
		{fs.ErrExist, types.ErrorCodeExist},
		{fs.ErrPermission, types.ErrorCodeAccess},
		{fs.ErrInvalid, types.ErrorCodeInvalid},
		{fs.ErrClosed, types.ErrorCodeIo},
		{&fs.PathError{Op: "open", Path: "x", Err: fs.ErrNotExist}, types.ErrorCodeNoEntry},
		{errors.ErrUnsupported, types.ErrorCodeUnsupported},
		{fmt.Errorf("no: %w", errors.ErrUnsupported), types.ErrorCodeUnsupported},
		{types.ErrorCodeLoop, types.ErrorCodeLoop},
		{fmt.Errorf("policy: %w", types.ErrorCodeNotRecoverable), types.ErrorCodeNotRecoverable},
		{&fs.PathError{Op: "rmdir", Path: "x", Err: types.ErrorCodeNotDirectory}, types.ErrorCodeNotDirectory},
		{escape, types.ErrorCodeNotPermitted},
		{errors.New("anything else"), types.ErrorCodeIo},
		{io.ErrUnexpectedEOF, types.ErrorCodeIo},
		{syscall.Errno(0xfffff), types.ErrorCodeIo}, // an errno not in the table
	}
	// On Windows, ENOTDIR is ERROR_PATH_NOT_FOUND, which is no-entry.
	notDir := types.ErrorCodeNotDirectory
	if runtime.GOOS == "windows" {
		notDir = types.ErrorCodeNoEntry
	}
	cases = append(cases, struct {
		err  error
		want types.ErrorCode
	}{syscall.ENOTDIR, notDir})
	for _, c := range cases {
		if got := codeOf(c.err); got != c.want {
			t.Errorf("codeOf(%v) = %v, want %v", c.err, got, c.want)
		}
	}
	if errorCode(nil) != nil {
		t.Error("errorCode(nil) isn't nil")
	}
}

// Files.MaxOpen: a negative limit is none, and a preopen that fails to
// open traps get-directories, which holds nothing after.
func TestMaxOpenFilesEdges(t *testing.T) {
	ctx := context.Background()
	mem := fstest.MapFS{"f": {Data: []byte("x")}}
	w := Config{Preopens: []Preopen{{Path: "/", FS: ImmutableFS{FS: mem}}}, Limits: Limits{Files: FileLimits{MaxOpen: -1}}}.newState()
	root := (*preopensImpl)(w).GetDirectories(ctx)[0].F0.Impl().(*descriptor)
	defer root.Drop()
	var held []*descriptor
	for range DefaultMaxOpenFiles + 10 {
		held = append(held, open(t, root, "f", 0, types.DescriptorFlagsRead))
	}
	if n := w.openFiles.Load(); n != DefaultMaxOpenFiles+11 {
		t.Errorf("%d files counted open, want %d", n, DefaultMaxOpenFiles+11)
	}
	for _, d := range held {
		d.Drop()
	}

	broken := errors.New("can't open")
	w = Config{Preopens: []Preopen{
		{Path: "/a", FS: ImmutableFS{FS: mem}},
		{Path: "/b", FS: failingFS{broken}},
	}}.newState()
	p, _ := trapOf(func() { (*preopensImpl)(w).GetDirectories(ctx) }).(error)
	if !errors.Is(p, broken) || !strings.Contains(p.Error(), "/b") {
		t.Errorf("get-directories with a preopen that fails trapped with %v", p)
	}
	if n := w.openFiles.Load(); n != 0 {
		t.Errorf("after the trap, %d files are counted open, want 0", n)
	}
}

type failingFS struct{ err error }

func (f failingFS) Open(string) (fs.File, error) { return nil, f.err }

// get-directories returns the preopens in Config order, by the names the
// program sees.
func TestGetDirectoriesOrder(t *testing.T) {
	ctx := context.Background()
	mem := ImmutableFS{FS: fstest.MapFS{"f": {}}}
	w := Config{Preopens: []Preopen{{Path: "/z", FS: mem}, {Path: "/a", FS: mem}, {Path: "/", FS: mem}}}.newState()
	ds := (*preopensImpl)(w).GetDirectories(ctx)
	var names []string
	for _, d := range ds {
		names = append(names, d.F1)
		d.F0.Close(ctx)
	}
	if strings.Join(names, ",") != "/z,/a,/" {
		t.Errorf("get-directories = %v", names)
	}
	if ds := (*preopensImpl)(Config{}.newState()).GetDirectories(ctx); len(ds) != 0 {
		t.Errorf("get-directories without preopens = %v", ds)
	}
}

// statLater is a file whose Stat works once, when it's opened, and then
// fails; its ReadDir fails too.
type statLater struct {
	stats *int
	dir   bool
}

func (s statLater) Stat() (fs.FileInfo, error) {
	if *s.stats++; *s.stats > 1 {
		return nil, syscall.EIO
	}
	if s.dir {
		return dirInfo{}, nil
	}
	return fileInfo{}, nil
}
func (statLater) Read([]byte) (int, error)               { return 0, io.EOF }
func (statLater) WriteAt(b []byte, _ int64) (int, error) { return len(b), nil }
func (statLater) ReadDir(int) ([]fs.DirEntry, error)     { return nil, syscall.EACCES }
func (statLater) Close() error                           { return nil }

// What fails to stat an open file, or list a directory, is the
// operation's error.
func TestStatFailsLater(t *testing.T) {
	ctx := context.Background()
	fileStats, dirStats := new(int), new(int)
	d := preopenHeld(t, &openDir{files: map[string]func(int) (fs.File, error){
		"f": func(int) (fs.File, error) { *fileStats = 0; return statLater{stats: fileStats}, nil },
		"d": func(int) (fs.File, error) { *dirStats = 0; return statLater{stats: dirStats, dir: true}, nil },
	}})
	f := openHeld(t, d, "f", 0, rw)
	for name, err := range map[string]error{
		"get-type":      res0(f.GetType(ctx)),
		"stat":          res0(f.Stat(ctx)),
		"metadata-hash": res0(f.MetadataHash(ctx)),
	} {
		if err != types.ErrorCodeIo {
			t.Errorf("%s of a file that fails to stat gives %v, want io", name, err)
		}
	}
	a, _ := res1(f.AppendViaStream(ctx))
	defer a.Close(ctx)
	if err := res0(a.Impl().BlockingWriteAndFlush(ctx, []byte("x"))); !errors.As(err, new(streams.StreamErrorLastOperationFailed)) {
		t.Errorf("appending to a file whose end can't be found gives %v", err)
	}
	sub := openHeld(t, d, "d", types.OpenFlagsDirectory, types.DescriptorFlagsRead)
	if err := res0(sub.ReadDirectory(ctx)); err != types.ErrorCodeAccess {
		t.Errorf("read-directory that fails gives %v, want access", err)
	}
}
