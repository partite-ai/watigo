//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/partite-ai/watigo/component"
	wallclock "github.com/partite-ai/watigo/wasi/bindings/wasi/clocks/wall-clock"
	types "github.com/partite-ai/watigo/wasi/bindings/wasi/filesystem/types"
	errorpkg "github.com/partite-ai/watigo/wasi/bindings/wasi/io/error"
	"github.com/partite-ai/watigo/wasi/bindings/wasi/io/streams"
)

type preopensImpl storeState

func (w *preopensImpl) GetDirectories(ctx context.Context) []struct {
	F0 types.Descriptor
	F1 string
} {
	held := make([]*descriptor, 0, len(w.cfg.Preopens))
	for i := range w.cfg.Preopens {
		d, err := (*storeState)(w).preopen(i)
		if err != nil {
			for _, d := range held {
				d.Drop()
			}
			panic(err)
		}
		held = append(held, d)
	}
	ds := make([]struct {
		F0 types.Descriptor
		F1 string
	}, len(held))
	for i, d := range held {
		ds[i].F0, ds[i].F1 = types.NewDescriptor(d), w.cfg.Preopens[i].Path
	}
	return ds
}

// preopenDir is a preopen's directory in one store. get-directories opens
// it once and shares it among the descriptors it returns, until it's
// closed: it is one open file however often get-directories is called.
type preopenDir struct {
	file  *openFile // nil until opened; closed once nothing refers to it
	flags types.DescriptorFlags
}

// preopen is a new descriptor for preopen i's directory, opening it if
// nothing refers to it already.
func (w *storeState) preopen(i int) (*descriptor, error) {
	p, pd := w.cfg.Preopens[i], &w.preopens[i]
	if pd.file == nil || !pd.file.tryRef() {
		if !w.openingFile() {
			return nil, errTooManyFiles
		}
		f, err := p.FS.Open(".")
		if err == nil {
			if _, ok := As[OpenAter](f); !ok {
				// A plain fs.FS: its files are found by path.
				f.Close()
				f, err = openImmutable(p.FS, ".")
			}
		}
		if err != nil {
			w.closedFile()
			return nil, fmt.Errorf("wasi: preopen %s: %w", p.Path, err)
		}
		pd.file = newOpenFile(w, f)
		pd.flags = types.DescriptorFlagsRead | types.DescriptorFlagsMutateDirectory
		if _, ok := As[readOnly](f); ok {
			pd.flags = types.DescriptorFlagsRead
		}
	}
	return &descriptor{w: w, file: pd.file, dir: true, path: path.Clean(p.Path), flags: pd.flags}, nil
}

// openFile is a file the program has open, apart from what refers to it:
// descriptors, which share a preopen's directory; the streams on them,
// which may outlive them; and those streams' reads and writes, which may
// run on in the background. It counts against Limits.Files.MaxOpen until
// the last is gone, which closes it.
//
// Its references are atomic, unlike a fieldMap's: a background read or
// write lets go of its own on its goroutine.
type openFile struct {
	f       fs.File
	refs    atomic.Int32
	counted *storeState // nil: not counted
}

// newOpenFile is f, which openingFile counted in w, referred to once.
func newOpenFile(w *storeState, f fs.File) *openFile {
	o := &openFile{f: f, counted: w}
	o.refs.Store(1)
	return o
}

func (o *openFile) ref() *openFile {
	o.refs.Add(1)
	return o
}

// tryRef refers to o once more, unless it's closed: nothing referred to it.
func (o *openFile) tryRef() bool {
	for {
		n := o.refs.Load()
		if n == 0 {
			return false
		}
		if o.refs.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// unref lets go of a reference; the last closes o.
func (o *openFile) unref() {
	if o.refs.Add(-1) == 0 {
		o.f.Close()
		o.counted.closedFile()
	}
}

type fsImpl struct{}

func (fsImpl) FilesystemErrorCode(ctx context.Context, err errorpkg.Error) component.Option[types.ErrorCode] {
	if e, ok := err.Impl().(*ioError); ok && e.kind == fsErr {
		return component.Some(codeOf(e.err))
	}
	return component.None[types.ErrorCode]()
}

// descriptor is an open file or directory.
//
// Its flags are what it may do, which it checks itself rather than trust its
// filesystem to: read and write, for a file, as it was opened; and
// mutate-directory, for a directory whose preopen may be changed, as the
// directories opened from it may. A file opened from one may have its times
// set (mutable).
type descriptor struct {
	w       *storeState // its program's, which counts its open files
	file    *openFile
	dir     bool
	path    string // the program's path to it: its identity, if its filesystem has no inodes
	flags   types.DescriptorFlags
	mutable bool // a file in a directory with mutate-directory
	scratch []byte
}

// readable and writable check that file d was opened to read, or write.
func (d *descriptor) readable() error {
	if d.flags&types.DescriptorFlagsRead == 0 {
		return types.ErrorCodeBadDescriptor
	}
	return nil
}

func (d *descriptor) writable() error {
	if d.flags&types.DescriptorFlagsWrite == 0 {
		return types.ErrorCodeBadDescriptor
	}
	return nil
}

// mutates checks that directory d may be changed. Only a read-only
// filesystem's directories may not: read-only, as the filesystem would say.
// (wasmtime says not-permitted.)
func (d *descriptor) mutates() error {
	if d.flags&types.DescriptorFlagsMutateDirectory == 0 {
		return types.ErrorCodeReadOnly
	}
	return nil
}

func (d *descriptor) Drop() {
	releaseScratch(&d.scratch)
	d.file.unref()
}

var errTooManyFiles = errors.New("wasi: the program has Limits.Files.MaxOpen files open")

// openingFile counts a file the program is opening, unless it has
// Limits.Files.MaxOpen open already. w may be nil: nothing is counted.
func (w *storeState) openingFile() bool {
	return w == nil || addWithinLimit(&w.openFiles, w.cfg.Limits.Files.MaxOpen)
}

// closedFile counts a file closed, or one openingFile counted that failed to
// open.
func (w *storeState) closedFile() {
	if w != nil {
		w.openFiles.Add(-1)
	}
}

// at checks path, relative to directory d.
func (d *descriptor) at(path string) error {
	switch {
	case !d.dir:
		return types.ErrorCodeNotDirectory
	case path == "":
		return types.ErrorCodeNoEntry
	case !isLocal(path):
		return types.ErrorCodeNotPermitted
	}
	return nil
}

// isLocal is whether p, a slash-separated path, is relative and doesn't
// climb out with "..". The host's own rules for names, such as Windows's
// for device names, are its filesystem's to apply.
func isLocal(p string) bool {
	if strings.HasPrefix(p, "/") {
		return false
	}
	c := path.Clean(p)
	return c != ".." && !strings.HasPrefix(c, "../")
}

// lastElem is the last element of p, a path: "." or ".." name the
// directory itself or its parent, not an entry to remove or replace.
func lastElem(p string) string {
	p = strings.TrimRight(p, "/")
	return p[strings.LastIndex(p, "/")+1:]
}

// namesDirectory is whether p, a path, can only name a directory: it ends
// in a slash, ".", or "..".
func namesDirectory(p string) bool {
	e := lastElem(p)
	return strings.HasSuffix(p, "/") || e == "." || e == ".."
}

// entryAt checks path for an operation on the entry it names: one that
// names a directory by "." or ".." is invalid, as POSIX has it.
func (d *descriptor) entryAt(p string) error {
	if err := d.at(p); err != nil {
		return err
	}
	if e := lastElem(p); e == "." || e == ".." {
		return types.ErrorCodeInvalid
	}
	return nil
}

// fileOffset is a file offset or size; Go's are signed.
func fileOffset(n types.Filesize) (int64, error) {
	if n > math.MaxInt64 {
		return 0, types.ErrorCodeInvalid
	}
	return int64(n), nil
}

// dirOp finds directory d's method T for path.
func dirOp[T any](d *descriptor, path string) (T, error) {
	var zero T
	if err := d.at(path); err != nil {
		return zero, err
	}
	op, ok := As[T](d.file.f)
	if !ok {
		return zero, types.ErrorCodeUnsupported
	}
	return op, nil
}

// changeOp finds directory d's method T for a change at path. d must have
// mutate-directory, whether or not its filesystem has the method: a
// read-only filesystem's directories lack both, and are read-only.
func changeOp[T any](d *descriptor, path string) (T, error) {
	if err := d.at(path); err != nil {
		var zero T
		return zero, err
	}
	if err := d.mutates(); err != nil {
		var zero T
		return zero, err
	}
	return dirOp[T](d, path)
}

// fileOp finds file d's method T.
func fileOp[T any](d *descriptor) (T, error) {
	var zero T
	if d.dir {
		return zero, types.ErrorCodeIsDirectory
	}
	op, ok := As[T](d.file.f)
	if !ok {
		return zero, types.ErrorCodeUnsupported
	}
	return op, nil
}

func (d *descriptor) stat(path string, pf types.PathFlags) (fs.FileInfo, error) {
	if pf&types.PathFlagsSymlinkFollow == 0 {
		if l, err := dirOp[LstatAter](d, path); err == nil {
			return l.LstatAt(path)
		}
	}
	s, err := dirOp[StatAter](d, path)
	if err != nil {
		return nil, err
	}
	return s.StatAt(path)
}

func (d *descriptor) OpenAt(ctx context.Context, pf types.PathFlags, p string, of types.OpenFlags, flags types.DescriptorFlags) component.Result[types.Descriptor, types.ErrorCode] {
	o, err := dirOp[OpenAter](d, p)
	if err != nil {
		return component.ResultError[types.Descriptor](codeOf(err))
	}
	mode := os.O_RDONLY
	switch {
	case flags&types.DescriptorFlagsRead != 0 && flags&types.DescriptorFlagsWrite != 0:
		mode = os.O_RDWR
	case flags&types.DescriptorFlagsWrite != 0:
		mode = os.O_WRONLY
	}
	if of&types.OpenFlagsCreate != 0 {
		if of&types.OpenFlagsDirectory != 0 {
			return component.ResultError[types.Descriptor](types.ErrorCodeInvalid) // open-at doesn't make directories
		}
		mode |= os.O_CREATE
	}
	if of&types.OpenFlagsExclusive != 0 {
		mode |= os.O_EXCL
	}
	if of&types.OpenFlagsTruncate != 0 {
		if flags&types.DescriptorFlagsWrite == 0 {
			// Truncating writes, and the descriptor wouldn't be writable.
			// (POSIX leaves O_RDONLY|O_TRUNC undefined, and Windows
			// refuses it. wasmtime opens the file to write as well.)
			return component.ResultError[types.Descriptor](types.ErrorCodeInvalid)
		}
		mode |= os.O_TRUNC
	}
	if mode&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC) != 0 {
		if err := d.mutates(); err != nil {
			return component.ResultError[types.Descriptor](codeOf(err))
		}
	}
	if pf&types.PathFlagsSymlinkFollow == 0 {
		// Don't open a symlink's target, as O_NOFOLLOW doesn't. (It stays
		// inside the filesystem either way.)
		if l, ok := As[LstatAter](d.file.f); ok {
			if fi, err := l.LstatAt(p); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
				return component.ResultError[types.Descriptor](types.ErrorCodeLoop)
			}
		}
	}
	if !d.w.openingFile() {
		return component.ResultError[types.Descriptor](types.ErrorCodeQuota)
	}
	f, fi, err := openChecked(o, p, mode, of, flags)
	if err != nil {
		d.w.closedFile()
		return component.ResultError[types.Descriptor](codeOf(err))
	}
	nd := &descriptor{w: d.w, dir: fi.IsDir(), path: path.Join(d.path, p)}
	nd.flags = flags &^ (types.DescriptorFlagsRead | types.DescriptorFlagsWrite | types.DescriptorFlagsMutateDirectory)
	if nd.dir {
		nd.flags |= types.DescriptorFlagsRead | d.flags&types.DescriptorFlagsMutateDirectory
	} else {
		f = sequentialIfNeeded(f)
		nd.flags |= flags & types.DescriptorFlagsWrite
		if flags&types.DescriptorFlagsRead != 0 || flags&types.DescriptorFlagsWrite == 0 {
			nd.flags |= types.DescriptorFlagsRead // as opened: O_RDONLY without either
		}
		nd.mutable = d.flags&types.DescriptorFlagsMutateDirectory != 0
	}
	nd.file = newOpenFile(d.w, f)
	return component.ResultOK[types.ErrorCode](types.NewDescriptor(nd))
}

// openChecked opens p in o, and checks that it is what of and flags ask for.
func openChecked(o OpenAter, p string, mode int, of types.OpenFlags, flags types.DescriptorFlags) (fs.File, fs.FileInfo, error) {
	f, err := o.OpenAt(p, mode, 0o666)
	if err != nil {
		return nil, nil, errorCode(err)
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, errorCode(err)
	}
	switch {
	case of&types.OpenFlagsDirectory != 0 && !fi.IsDir():
		f.Close()
		return nil, nil, types.ErrorCodeNotDirectory
	case fi.IsDir() && flags&types.DescriptorFlagsWrite != 0:
		f.Close()
		return nil, nil, types.ErrorCodeIsDirectory
	}
	return f, fi, nil
}

// readResult is what Read returns: the bytes read, and whether it reached
// the end of the file.
type readResult = struct {
	F0 []uint8
	F1 bool
}

func (d *descriptor) Read(ctx context.Context, length, off types.Filesize) component.Result[readResult, types.ErrorCode] {
	if d.dir {
		return component.ResultError[readResult](types.ErrorCodeIsDirectory)
	}
	if err := d.readable(); err != nil {
		return component.ResultError[readResult](codeOf(err))
	}
	o, err := fileOffset(off)
	if err != nil {
		return component.ResultError[readResult](codeOf(err))
	}
	b := scratchFor(&d.scratch, length)
	n, err := readAt(d.file.f, b, o)
	eof := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
	if err != nil && !eof {
		return component.ResultError[readResult](codeOf(err))
	}
	return component.ResultOK[types.ErrorCode](readResult{b[:n], eof})
}

func readAt(f fs.File, b []byte, off int64) (int, error) {
	if ra, ok := As[io.ReaderAt](f); ok {
		return ra.ReadAt(b, off)
	}
	if s, ok := As[io.Seeker](f); ok {
		if _, err := s.Seek(off, io.SeekStart); err != nil {
			return 0, err
		}
		return io.ReadFull(f, b)
	}
	return 0, errors.ErrUnsupported
}

func (d *descriptor) Write(ctx context.Context, b []uint8, off types.Filesize) component.Result[types.Filesize, types.ErrorCode] {
	if d.dir {
		return component.ResultError[types.Filesize](types.ErrorCodeIsDirectory)
	}
	if err := d.writable(); err != nil {
		return component.ResultError[types.Filesize](codeOf(err))
	}
	o, err := fileOffset(off)
	if err != nil {
		return component.ResultError[types.Filesize](codeOf(err))
	}
	n, err := writeAt(d.file.f, b, o)
	if err != nil {
		return component.ResultError[types.Filesize](codeOf(err))
	}
	return component.ResultOK[types.ErrorCode](uint64(n))
}

func writeAt(f fs.File, b []byte, off int64) (int, error) {
	if wa, ok := As[io.WriterAt](f); ok {
		return wa.WriteAt(b, off)
	}
	s, ok1 := As[io.Seeker](f)
	w, ok2 := As[io.Writer](f)
	if !ok1 || !ok2 {
		return 0, errors.ErrUnsupported
	}
	if _, err := s.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	return w.Write(b)
}

// sequentialFile is a file that can only be read or written in order —
// one with neither ReadAt nor Seek, such as a zip archive's, or a writer
// with neither WriteAt nor Seek — given the offsets reads and writes
// take. It reads from its current position on, or past it by skipping
// what's between, and writes at its position. Going back is an invalid
// seek. Programs mostly read and write files in order, so this is enough
// for a plain fs.FS or a sink.
type sequentialFile struct {
	fs.File
	mu  sync.Mutex // reads may run in the background
	pos int64
}

// sequentialIfNeeded returns f, or f as a sequentialFile if it can't
// otherwise be read, or written, at an offset.
func sequentialIfNeeded(f fs.File) fs.File {
	if _, ok := As[io.Seeker](f); ok {
		return f
	}
	_, readsAt := As[io.ReaderAt](f)
	_, writes := As[io.Writer](f)
	_, writesAt := As[io.WriterAt](f)
	if readsAt && (writesAt || !writes) {
		return f
	}
	return &sequentialFile{File: f}
}

func (s *sequentialFile) Unwrap() fs.File { return s.File }

func (s *sequentialFile) ReadAt(b []byte, off int64) (int, error) {
	if ra, ok := As[io.ReaderAt](s.File); ok {
		return ra.ReadAt(b, off)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if off < s.pos {
		return 0, syscall.ESPIPE
	}
	if off > s.pos {
		n, err := io.CopyN(io.Discard, s.File, off-s.pos)
		s.pos += n
		if err != nil {
			return 0, err
		}
	}
	n, err := io.ReadFull(s.File, b)
	s.pos += int64(n)
	return n, err
}

func (s *sequentialFile) WriteAt(b []byte, off int64) (int, error) {
	if wa, ok := As[io.WriterAt](s.File); ok {
		return wa.WriteAt(b, off)
	}
	w, ok := As[io.Writer](s.File)
	if !ok {
		return 0, errors.ErrUnsupported
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if off != s.pos {
		return 0, syscall.ESPIPE
	}
	n, err := w.Write(b)
	s.pos += int64(n)
	return n, err
}

// end is where an append to s writes, if s is written in order.
func (s *sequentialFile) end() (int64, bool) {
	if _, ok := As[io.WriterAt](s.File); ok {
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pos, true
}

// atWriter writes a file from an offset on; append writes at its end. It
// refers to the file until closed, and each write, which may run on in the
// background after that, refers to it while it runs.
type atWriter struct {
	f      *openFile
	off    int64
	append bool
}

func (a *atWriter) Write(b []byte) (int, error) {
	if !a.f.tryRef() {
		return 0, fs.ErrClosed
	}
	defer a.f.unref()
	if a.append {
		end, err := endOf(a.f.f)
		if err != nil {
			return 0, err
		}
		a.off = end
	}
	n, err := writeAt(a.f.f, b, a.off)
	a.off += int64(n)
	return n, err
}

func (a *atWriter) Close() error {
	a.f.unref()
	return nil
}

// endOf is where an append to f writes.
func endOf(f fs.File) (int64, error) {
	if s, ok := f.(*sequentialFile); ok {
		if end, ok := s.end(); ok {
			return end, nil
		}
	}
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// atReader reads a file from an offset on. Like an atWriter, it refers to
// the file until closed, and each read while it runs.
type atReader struct {
	f   *openFile
	off int64
}

func (a *atReader) Close() error {
	a.f.unref()
	return nil
}

func (a *atReader) Read(b []byte) (int, error) {
	if !a.f.tryRef() {
		return 0, fs.ErrClosed
	}
	defer a.f.unref()
	n, err := readAt(a.f.f, b, a.off)
	a.off += int64(n)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}
	if n > 0 && err == io.EOF {
		err = nil
	}
	return n, err
}

func (d *descriptor) ReadViaStream(ctx context.Context, off types.Filesize) component.Result[streams.InputStream, types.ErrorCode] {
	if d.dir {
		return component.ResultError[streams.InputStream](types.ErrorCodeIsDirectory)
	}
	if err := d.readable(); err != nil {
		return component.ResultError[streams.InputStream](codeOf(err))
	}
	o, err := fileOffset(off)
	if err != nil {
		return component.ResultError[streams.InputStream](codeOf(err))
	}
	r := &atReader{f: d.file.ref(), off: o}
	return component.ResultOK[types.ErrorCode](streams.NewInputStream(newReaderStream(r, r, fsErr)))
}

func (d *descriptor) WriteViaStream(ctx context.Context, off types.Filesize) component.Result[streams.OutputStream, types.ErrorCode] {
	if d.dir {
		return component.ResultError[streams.OutputStream](types.ErrorCodeIsDirectory)
	}
	if err := d.writable(); err != nil {
		return component.ResultError[streams.OutputStream](codeOf(err))
	}
	o, err := fileOffset(off)
	if err != nil {
		return component.ResultError[streams.OutputStream](codeOf(err))
	}
	aw := &atWriter{f: d.file.ref(), off: o}
	return component.ResultOK[types.ErrorCode](streams.NewOutputStream(&writerStream{w: aw, c: aw, kind: fsErr}))
}

func (d *descriptor) AppendViaStream(ctx context.Context) component.Result[streams.OutputStream, types.ErrorCode] {
	if d.dir {
		return component.ResultError[streams.OutputStream](types.ErrorCodeIsDirectory)
	}
	if err := d.writable(); err != nil {
		return component.ResultError[streams.OutputStream](codeOf(err))
	}
	aw := &atWriter{f: d.file.ref(), append: true}
	return component.ResultOK[types.ErrorCode](streams.NewOutputStream(&writerStream{w: aw, c: aw, kind: fsErr}))
}

func (d *descriptor) Advise(ctx context.Context, offset, length types.Filesize, advice types.Advice) component.Result[struct{}, types.ErrorCode] {
	return emptyOK[types.ErrorCode]()
}

func (d *descriptor) SyncData(ctx context.Context) component.Result[struct{}, types.ErrorCode] {
	return d.Sync(ctx)
}

func (d *descriptor) Sync(ctx context.Context) component.Result[struct{}, types.ErrorCode] {
	s, ok := As[Syncer](d.file.f)
	if !ok {
		if d.dir || d.flags&types.DescriptorFlagsWrite == 0 {
			return emptyOK[types.ErrorCode]() // nothing written to sync
		}
		return component.ResultError[struct{}](types.ErrorCodeUnsupported)
	}
	return fsResult(s.Sync())
}

func (d *descriptor) GetFlags(ctx context.Context) component.Result[types.DescriptorFlags, types.ErrorCode] {
	return component.ResultOK[types.ErrorCode](d.flags)
}

func (d *descriptor) GetType(ctx context.Context) component.Result[types.DescriptorType, types.ErrorCode] {
	fi, err := d.file.f.Stat()
	if err != nil {
		return component.ResultError[types.DescriptorType](codeOf(err))
	}
	return component.ResultOK[types.ErrorCode](typeOf(fi.Mode()))
}

func (d *descriptor) SetSize(ctx context.Context, size types.Filesize) component.Result[struct{}, types.ErrorCode] {
	if d.dir {
		return component.ResultError[struct{}](types.ErrorCodeIsDirectory)
	}
	if err := d.writable(); err != nil {
		return fsResult(err)
	}
	t, err := fileOp[Truncater](d)
	if err != nil {
		return fsResult(err)
	}
	n, err := fileOffset(size)
	if err != nil {
		return fsResult(err)
	}
	return fsResult(t.Truncate(n))
}

func (d *descriptor) SetTimes(ctx context.Context, atime, mtime types.NewTimestamp) component.Result[struct{}, types.ErrorCode] {
	if d.dir {
		if err := d.mutates(); err != nil {
			return fsResult(err)
		}
	} else if !d.mutable {
		return component.ResultError[struct{}](types.ErrorCodeReadOnly)
	}
	c, ok := As[Chtimeser](d.file.f)
	if !ok {
		return component.ResultError[struct{}](types.ErrorCodeUnsupported)
	}
	a, m, err := timesOf(atime, mtime)
	if err != nil {
		return fsResult(err)
	}
	return fsResult(c.Chtimes(a, m))
}

func (d *descriptor) SetTimesAt(ctx context.Context, pf types.PathFlags, path string, atime, mtime types.NewTimestamp) component.Result[struct{}, types.ErrorCode] {
	c, err := changeOp[ChtimesAter](d, path)
	if err != nil {
		return fsResult(err)
	}
	a, m, err := timesOf(atime, mtime)
	if err != nil {
		return fsResult(err)
	}
	// A path ending in a slash, "." or ".." names a directory, following
	// a symlink there, as in POSIX: what it names must be one.
	if namesDirectory(path) {
		if fi, err := d.stat(path, types.PathFlagsSymlinkFollow); err == nil && !fi.IsDir() {
			return component.ResultError[struct{}](types.ErrorCodeNotDirectory)
		}
		return fsResult(c.ChtimesAt(path, a, m))
	}
	// Without symlink-follow, a symlink's own times are set. LchtimesAt is
	// taken only from what has the ChtimesAt found, so that a wrapper
	// overriding ChtimesAt isn't gone around through what it wraps.
	if pf&types.PathFlagsSymlinkFollow == 0 {
		if l, ok := c.(LchtimesAter); ok {
			return fsResult(l.LchtimesAt(path, a, m))
		}
		if fi, err := d.stat(path, 0); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
			return component.ResultError[struct{}](types.ErrorCodeUnsupported)
		}
	}
	return fsResult(c.ChtimesAt(path, a, m))
}

// timesOf is atime and mtime for Chtimes: the zero time leaves a time
// unchanged.
func timesOf(atime, mtime types.NewTimestamp) (time.Time, time.Time, error) {
	a, err := timeOf(atime)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	m, err := timeOf(mtime)
	return a, m, err
}

func timeOf(t types.NewTimestamp) (time.Time, error) {
	switch t := t.(type) {
	case types.NewTimestampNow:
		return time.Now(), nil
	case types.NewTimestampTimestamp:
		if t.Value.Seconds > math.MaxInt64 {
			return time.Time{}, types.ErrorCodeOverflow
		}
		return time.Unix(int64(t.Value.Seconds), int64(t.Value.Nanoseconds)), nil
	}
	return time.Time{}, nil
}

func (d *descriptor) Stat(ctx context.Context) component.Result[types.DescriptorStat, types.ErrorCode] {
	fi, err := d.file.f.Stat()
	if err != nil {
		return component.ResultError[types.DescriptorStat](codeOf(err))
	}
	return component.ResultOK[types.ErrorCode](statOf(fi))
}

func (d *descriptor) StatAt(ctx context.Context, pf types.PathFlags, path string) component.Result[types.DescriptorStat, types.ErrorCode] {
	fi, err := d.stat(path, pf)
	if err != nil {
		return component.ResultError[types.DescriptorStat](codeOf(err))
	}
	return component.ResultOK[types.ErrorCode](statOf(fi))
}

func (d *descriptor) MetadataHash(ctx context.Context) component.Result[types.MetadataHashValue, types.ErrorCode] {
	fi, err := d.file.f.Stat()
	if err != nil {
		return component.ResultError[types.MetadataHashValue](codeOf(err))
	}
	return component.ResultOK[types.ErrorCode](hashOf(fi, d.path))
}

func (d *descriptor) MetadataHashAt(ctx context.Context, pf types.PathFlags, p string) component.Result[types.MetadataHashValue, types.ErrorCode] {
	fi, err := d.stat(p, pf)
	if err != nil {
		return component.ResultError[types.MetadataHashValue](codeOf(err))
	}
	return component.ResultOK[types.ErrorCode](hashOf(fi, path.Join(d.path, p)))
}

func (d *descriptor) IsSameObject(ctx context.Context, other types.Descriptor) bool {
	o, ok := other.Impl().(*descriptor)
	if !ok {
		return false
	}
	a, b := d.MetadataHash(ctx), o.MetadataHash(ctx)
	return !a.IsErr && !b.IsErr && a.Ok == b.Ok
}

func (d *descriptor) ReadDirectory(ctx context.Context) component.Result[types.DirectoryEntryStream, types.ErrorCode] {
	if !d.dir {
		return component.ResultError[types.DirectoryEntryStream](types.ErrorCodeNotDirectory)
	}
	// Read a fresh handle, so each listing starts at the beginning.
	f := d.file.f
	if o, ok := As[OpenAter](f); ok {
		// g may be f itself, unless its type can't be compared.
		if g, err := o.OpenAt(".", os.O_RDONLY, 0); err == nil && (!reflect.TypeOf(g).Comparable() || g != f) {
			defer g.Close()
			f = g
		}
	}
	rd, ok := As[fs.ReadDirFile](f)
	if !ok {
		return component.ResultError[types.DirectoryEntryStream](types.ErrorCodeUnsupported)
	}
	es, err := rd.ReadDir(-1)
	if err != nil {
		return component.ResultError[types.DirectoryEntryStream](codeOf(err))
	}
	return component.ResultOK[types.ErrorCode](types.NewDirectoryEntryStream(&dirStream{es: es}))
}

type dirStream struct{ es []fs.DirEntry }

func (s *dirStream) ReadDirectoryEntry(ctx context.Context) component.Result[component.Option[types.DirectoryEntry], types.ErrorCode] {
	if len(s.es) == 0 {
		return component.ResultOK[types.ErrorCode](component.None[types.DirectoryEntry]())
	}
	e := s.es[0]
	s.es = s.es[1:]
	return component.ResultOK[types.ErrorCode](component.Some(types.DirectoryEntry{Type: typeOf(e.Type()), Name: e.Name()}))
}

func (d *descriptor) CreateDirectoryAt(ctx context.Context, path string) component.Result[struct{}, types.ErrorCode] {
	m, err := changeOp[MkdirAter](d, path)
	if err != nil {
		return fsResult(err)
	}
	if e := lastElem(path); e == "." || e == ".." {
		return component.ResultError[struct{}](types.ErrorCodeExist)
	}
	return fsResult(m.MkdirAt(path, 0o777))
}

func (d *descriptor) RemoveDirectoryAt(ctx context.Context, path string) component.Result[struct{}, types.ErrorCode] {
	r, err := changeOp[RmdirAter](d, path)
	if err != nil {
		return fsResult(err)
	}
	if err := d.entryAt(path); err != nil {
		return fsResult(err)
	}
	return fsResult(r.RmdirAt(path))
}

func (d *descriptor) UnlinkFileAt(ctx context.Context, path string) component.Result[struct{}, types.ErrorCode] {
	u, err := changeOp[UnlinkAter](d, path)
	if err != nil {
		return fsResult(err)
	}
	if err := d.entryAt(path); err != nil {
		return fsResult(err)
	}
	return fsResult(u.UnlinkAt(path))
}

func (d *descriptor) ReadlinkAt(ctx context.Context, path string) component.Result[string, types.ErrorCode] {
	r, err := dirOp[ReadlinkAter](d, path)
	if err != nil {
		return component.ResultError[string](codeOf(err))
	}
	s, err := r.ReadlinkAt(path)
	if err != nil {
		return component.ResultError[string](codeOf(err))
	}
	return component.ResultOK[types.ErrorCode](s)
}

func (d *descriptor) SymlinkAt(ctx context.Context, target, path string) component.Result[struct{}, types.ErrorCode] {
	s, err := changeOp[SymlinkAter](d, path)
	if err != nil {
		return fsResult(err)
	}
	if e := lastElem(path); e == "." || e == ".." {
		return component.ResultError[struct{}](types.ErrorCodeExist)
	}
	return fsResult(s.SymlinkAt(target, path))
}

// linkDestination is the directory and path a link or rename goes to.
func linkDestination(o types.Descriptor, path string) (fs.File, error) {
	od, ok := o.Impl().(*descriptor)
	if !ok {
		return nil, types.ErrorCodeBadDescriptor
	}
	if err := od.entryAt(path); err != nil {
		return nil, err
	}
	if err := od.mutates(); err != nil {
		return nil, err
	}
	return od.file.f, nil
}

func (d *descriptor) LinkAt(ctx context.Context, pf types.PathFlags, oldPath string, newDir types.Descriptor, newPath string) component.Result[struct{}, types.ErrorCode] {
	l, err := changeOp[LinkAter](d, oldPath)
	if err != nil {
		return fsResult(err)
	}
	if err := d.entryAt(oldPath); err != nil {
		return fsResult(err)
	}
	to, err := linkDestination(newDir, newPath)
	if err != nil {
		return fsResult(err)
	}
	return fsResult(l.LinkAt(oldPath, to, newPath))
}

func (d *descriptor) RenameAt(ctx context.Context, oldPath string, newDir types.Descriptor, newPath string) component.Result[struct{}, types.ErrorCode] {
	r, err := changeOp[RenameAter](d, oldPath)
	if err != nil {
		return fsResult(err)
	}
	if err := d.entryAt(oldPath); err != nil {
		return fsResult(err)
	}
	to, err := linkDestination(newDir, newPath)
	if err != nil {
		return fsResult(err)
	}
	return fsResult(r.RenameAt(oldPath, to, newPath))
}

func typeOf(m fs.FileMode) types.DescriptorType {
	switch {
	case m.IsDir():
		return types.DescriptorTypeDirectory
	case m&fs.ModeSymlink != 0:
		return types.DescriptorTypeSymbolicLink
	case m.IsRegular():
		return types.DescriptorTypeRegularFile
	case m&fs.ModeNamedPipe != 0:
		return types.DescriptorTypeFifo
	case m&fs.ModeSocket != 0:
		return types.DescriptorTypeSocket
	case m&fs.ModeCharDevice != 0:
		return types.DescriptorTypeCharacterDevice
	case m&fs.ModeDevice != 0:
		return types.DescriptorTypeBlockDevice
	}
	return types.DescriptorTypeUnknown
}

func statOf(fi fs.FileInfo) types.DescriptorStat {
	st := types.DescriptorStat{Type: typeOf(fi.Mode()), LinkCount: 1, Size: uint64(fi.Size())}
	if n, ok := linkCount(fi); ok {
		st.LinkCount = n
	}
	mtime := fi.ModTime()
	atime, ctime, ok := fileTimes(fi)
	if !ok {
		atime, ctime = mtime, mtime
	}
	st.DataAccessTimestamp = datetime(atime)
	st.DataModificationTimestamp = datetime(mtime)
	st.StatusChangeTimestamp = datetime(ctime)
	return st
}

// datetime is t, if the program's clock can express it: not before 1970.
func datetime(t time.Time) component.Option[wallclock.Datetime] {
	if t.Unix() < 0 {
		return component.None[wallclock.Datetime]()
	}
	return component.Some(wallclock.Datetime{Seconds: uint64(t.Unix()), Nanoseconds: uint32(t.Nanosecond())})
}

// hashOf identifies a file: by device and inode when the filesystem has
// them, else by a hash of the program's path to it, p. Then a file is the
// same as another only if its path is, and a file renamed is another.
func hashOf(fi fs.FileInfo, p string) types.MetadataHashValue {
	if ino, dev, ok := fileID(fi); ok {
		return types.MetadataHashValue{Lower: ino, Upper: dev}
	}
	h := fnv.New128a()
	io.WriteString(h, p)
	sum := h.Sum(nil)
	return types.MetadataHashValue{Lower: le64(sum[:8]), Upper: le64(sum[8:])}
}

// fsResult is err as a filesystem function's result: ok if err is nil,
// and otherwise its error code.
func fsResult(err error) component.Result[struct{}, types.ErrorCode] {
	if err == nil {
		return emptyOK[types.ErrorCode]()
	}
	return component.ResultError[struct{}](codeOf(err))
}

// errorCode is err as a filesystem error code; nil stays nil.
func errorCode(err error) error {
	if err == nil {
		return nil
	}
	return codeOf(err)
}

func codeOf(err error) types.ErrorCode {
	var code types.ErrorCode
	if errors.As(err, &code) {
		return code
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		if c, ok := errnoCodes[errno]; ok {
			return c
		}
	}
	var pe *fs.PathError
	if errors.As(err, &pe) && pe.Err.Error() == "path escapes from parent" { // os.Root's, unexported
		return types.ErrorCodeNotPermitted
	}
	switch {
	case errors.Is(err, errors.ErrUnsupported):
		return types.ErrorCodeUnsupported
	case errors.Is(err, fs.ErrNotExist):
		return types.ErrorCodeNoEntry
	case errors.Is(err, fs.ErrExist):
		return types.ErrorCodeExist
	case errors.Is(err, fs.ErrPermission):
		return types.ErrorCodeAccess
	case errors.Is(err, fs.ErrInvalid):
		return types.ErrorCodeInvalid
	}
	return types.ErrorCodeIo
}

var errnoCodes = map[syscall.Errno]types.ErrorCode{
	syscall.EACCES:       types.ErrorCodeAccess,
	syscall.EAGAIN:       types.ErrorCodeWouldBlock,
	syscall.EALREADY:     types.ErrorCodeAlready,
	syscall.EBADF:        types.ErrorCodeBadDescriptor,
	syscall.EBUSY:        types.ErrorCodeBusy,
	syscall.EDEADLK:      types.ErrorCodeDeadlock,
	syscall.EDQUOT:       types.ErrorCodeQuota,
	syscall.EEXIST:       types.ErrorCodeExist,
	syscall.EFBIG:        types.ErrorCodeFileTooLarge,
	syscall.EILSEQ:       types.ErrorCodeIllegalByteSequence,
	syscall.EINPROGRESS:  types.ErrorCodeInProgress,
	syscall.EINTR:        types.ErrorCodeInterrupted,
	syscall.EINVAL:       types.ErrorCodeInvalid,
	syscall.EIO:          types.ErrorCodeIo,
	syscall.EISDIR:       types.ErrorCodeIsDirectory,
	syscall.ELOOP:        types.ErrorCodeLoop,
	syscall.EMLINK:       types.ErrorCodeTooManyLinks,
	syscall.EMSGSIZE:     types.ErrorCodeMessageSize,
	syscall.ENAMETOOLONG: types.ErrorCodeNameTooLong,
	syscall.ENODEV:       types.ErrorCodeNoDevice,
	syscall.ENOENT:       types.ErrorCodeNoEntry,
	syscall.ENOLCK:       types.ErrorCodeNoLock,
	syscall.ENOMEM:       types.ErrorCodeInsufficientMemory,
	syscall.ENOSPC:       types.ErrorCodeInsufficientSpace,
	syscall.ENOTDIR:      types.ErrorCodeNotDirectory,
	syscall.ENOTEMPTY:    types.ErrorCodeNotEmpty,
	syscall.ENOTSUP:      types.ErrorCodeUnsupported,
	syscall.ENOTTY:       types.ErrorCodeNoTty,
	syscall.ENXIO:        types.ErrorCodeNoSuchDevice,
	syscall.EOVERFLOW:    types.ErrorCodeOverflow,
	syscall.EPERM:        types.ErrorCodeNotPermitted,
	syscall.EPIPE:        types.ErrorCodePipe,
	syscall.EROFS:        types.ErrorCodeReadOnly,
	syscall.ESPIPE:       types.ErrorCodeInvalidSeek,
	syscall.ETXTBSY:      types.ErrorCodeTextFileBusy,
	syscall.EXDEV:        types.ErrorCodeCrossDevice,
}
