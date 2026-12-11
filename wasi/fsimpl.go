//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"syscall"
	"time"

	types "github.com/partite-ai/watigo/wasi/bindings/wasi/filesystem/types"
)

// RootFS is a directory of the host's, writable, with every method: no
// path or symlink leads out of root. The caller closes root, after the
// stores using it.
func RootFS(root *os.Root) fs.FS { return rootFS{root} }

type rootFS struct{ root *os.Root }

func (r rootFS) Open(name string) (fs.File, error) {
	return openRoot(r.root, name, os.O_RDONLY, 0)
}

func openRoot(root *os.Root, name string, flag int, perm fs.FileMode) (fs.File, error) {
	f, err := root.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if fi.IsDir() {
		return &rootDir{rootFile{File: f, root: root, path: name}}, nil
	}
	return &rootFile{File: f, root: root, path: name}, nil
}

// rootFile is a file of a RootFS.
type rootFile struct {
	*os.File
	root *os.Root
	path string
}

func (f *rootFile) Chtimes(atime, mtime time.Time) error {
	return f.root.Chtimes(f.path, atime, mtime)
}

// rootDir is a directory of a RootFS.
type rootDir struct{ rootFile }

func (d *rootDir) join(name string) string { return filepath.Join(d.path, name) }

func (d *rootDir) OpenAt(name string, flag int, perm fs.FileMode) (fs.File, error) {
	return openRoot(d.root, d.join(name), flag, perm)
}

func (d *rootDir) StatAt(name string) (fs.FileInfo, error)  { return d.root.Stat(d.join(name)) }
func (d *rootDir) LstatAt(name string) (fs.FileInfo, error) { return d.root.Lstat(d.join(name)) }

// ReadlinkAt gives the target slash-separated, as the program's paths are:
// on Windows, the host stores it with backslashes.
func (d *rootDir) ReadlinkAt(name string) (string, error) {
	target, err := d.root.Readlink(d.join(name))
	return filepath.ToSlash(target), err
}

func (d *rootDir) ChtimesAt(name string, atime, mtime time.Time) error {
	return d.root.Chtimes(d.join(name), atime, mtime)
}

// LchtimesAt sets the times of name itself: a symlink's own, which
// os.Root has no method for.
func (d *rootDir) LchtimesAt(name string, atime, mtime time.Time) error {
	p := d.join(name)
	fi, err := d.root.Lstat(p)
	if err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink == 0 {
		// Not a symlink: its own times are those Chtimes sets.
		return d.root.Chtimes(p, atime, mtime)
	}
	if err := lchtimesInRoot(d.root, p, atime, mtime); err != nil {
		return &fs.PathError{Op: "lchtimes", Path: name, Err: err}
	}
	return nil
}

func (d *rootDir) MkdirAt(name string, perm fs.FileMode) error {
	return d.root.Mkdir(d.join(name), perm)
}

func (d *rootDir) RmdirAt(name string) error {
	fi, err := d.root.Lstat(d.join(name))
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return &fs.PathError{Op: "rmdir", Path: name, Err: types.ErrorCodeNotDirectory}
	}
	return d.root.Remove(d.join(name))
}

func (d *rootDir) UnlinkAt(name string) error {
	fi, err := d.root.Lstat(d.join(name))
	if err != nil {
		return err
	}
	if fi.IsDir() {
		return &fs.PathError{Op: "unlink", Path: name, Err: types.ErrorCodeIsDirectory}
	}
	return d.root.Remove(d.join(name))
}

func (d *rootDir) SymlinkAt(target, name string) error {
	return d.root.Symlink(target, d.join(name))
}

// sameRoot is newDir, if it's a directory of the same root.
func (d *rootDir) sameRoot(newDir fs.File) (*rootDir, error) {
	nd, ok := As[*rootDir](newDir)
	if !ok || nd.root != d.root {
		return nil, syscall.EXDEV
	}
	return nd, nil
}

func (d *rootDir) RenameAt(oldName string, newDir fs.File, newName string) error {
	nd, err := d.sameRoot(newDir)
	if err != nil {
		return err
	}
	return d.root.Rename(d.join(oldName), nd.join(newName))
}

func (d *rootDir) LinkAt(oldName string, newDir fs.File, newName string) error {
	nd, err := d.sameRoot(newDir)
	if err != nil {
		return err
	}
	return d.root.Link(d.join(oldName), nd.join(newName))
}

// ReadOnlyFS is fsys without the methods that change it: they fail as a
// read-only filesystem, and its descriptors have no write or
// mutate-directory flags. If fsys's directories have no OpenAt, as a plain
// fs.FS's don't, files open by path from fsys's root, as they do in a
// preopen of fsys itself.
func ReadOnlyFS(fsys fs.FS) fs.FS { return readOnlyFS{fsys} }

type readOnlyFS struct{ fsys fs.FS }

func (r readOnlyFS) Open(name string) (fs.File, error) {
	f, err := r.fsys.Open(name)
	if err != nil {
		return nil, err
	}
	if _, ok := As[OpenAter](f); !ok {
		if fi, err := f.Stat(); err == nil && fi.IsDir() {
			// A plain fs.FS's directory, which can't open what's in it:
			// find its entries by path, through r, so they are read-only
			// too (as GetDirectories does with a plain fs.FS).
			return &immutableDir{fsys: r, path: name, File: &readOnlyFile{f}}, nil
		}
	}
	return &readOnlyFile{sequentialIfNeeded(f)}, nil
}

// ReadLink and Lstat are fsys's, so that a plain fs.FS's symlinks are
// seen through r, as through fsys (fs.ReadLinkFS).
func (r readOnlyFS) ReadLink(name string) (string, error)   { return fs.ReadLink(r.fsys, name) }
func (r readOnlyFS) Lstat(name string) (fs.FileInfo, error) { return fs.Lstat(r.fsys, name) }

// readOnlyFile is a file of a ReadOnlyFS. The file it wraps can be read
// at an offset, if need be as a sequentialFile. It has no Unwrap: the file it
// wraps must not be found.
type readOnlyFile struct{ f fs.File }

func (r *readOnlyFile) Stat() (fs.FileInfo, error) { return r.f.Stat() }
func (r *readOnlyFile) readOnly()                  {}
func (r *readOnlyFile) Read(b []byte) (int, error) { return r.f.Read(b) }
func (r *readOnlyFile) Close() error               { return r.f.Close() }

func (r *readOnlyFile) ReadAt(b []byte, off int64) (int, error) { return readAt(r.f, b, off) }

func (r *readOnlyFile) ReadDir(n int) ([]fs.DirEntry, error) {
	rd, ok := As[fs.ReadDirFile](r.f)
	if !ok {
		return nil, errors.ErrUnsupported
	}
	return rd.ReadDir(n)
}

func (r *readOnlyFile) OpenAt(name string, flag int, perm fs.FileMode) (fs.File, error) {
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0 {
		return nil, &fs.PathError{Op: "open", Path: name, Err: syscall.EROFS}
	}
	o, ok := As[OpenAter](r.f)
	if !ok {
		return nil, errors.ErrUnsupported
	}
	f, err := o.OpenAt(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &readOnlyFile{sequentialIfNeeded(f)}, nil
}

func (r *readOnlyFile) StatAt(name string) (fs.FileInfo, error) {
	s, ok := As[StatAter](r.f)
	if !ok {
		return nil, errors.ErrUnsupported
	}
	return s.StatAt(name)
}

func (r *readOnlyFile) LstatAt(name string) (fs.FileInfo, error) {
	if l, ok := As[LstatAter](r.f); ok {
		return l.LstatAt(name)
	}
	return r.StatAt(name)
}

func (r *readOnlyFile) ReadlinkAt(name string) (string, error) {
	l, ok := As[ReadlinkAter](r.f)
	if !ok {
		return "", errors.ErrUnsupported
	}
	return l.ReadlinkAt(name)
}

var errReadOnly = syscall.EROFS

func (r *readOnlyFile) Chtimes(atime, mtime time.Time) error                 { return errReadOnly }
func (r *readOnlyFile) ChtimesAt(name string, atime, mtime time.Time) error  { return errReadOnly }
func (r *readOnlyFile) LchtimesAt(name string, atime, mtime time.Time) error { return errReadOnly }
func (r *readOnlyFile) MkdirAt(name string, perm fs.FileMode) error          { return errReadOnly }
func (r *readOnlyFile) RmdirAt(name string) error                            { return errReadOnly }
func (r *readOnlyFile) UnlinkAt(name string) error                           { return errReadOnly }
func (r *readOnlyFile) SymlinkAt(target, name string) error                  { return errReadOnly }
func (r *readOnlyFile) Truncate(size int64) error                            { return errReadOnly }
func (r *readOnlyFile) WriteAt(b []byte, off int64) (int, error)             { return 0, errReadOnly }

func (r *readOnlyFile) RenameAt(oldName string, newDir fs.File, newName string) error {
	return errReadOnly
}

func (r *readOnlyFile) LinkAt(oldName string, newDir fs.File, newName string) error {
	return errReadOnly
}

// ImmutableFS is an fs.FS that never changes, such as an embed.FS or an
// fstest.MapFS, as a read-only filesystem. Its directories look paths up
// from FS's root each time, which is only safe because FS doesn't change.
type ImmutableFS struct{ FS fs.FS }

func (i ImmutableFS) Open(name string) (fs.File, error) { return openImmutable(i.FS, name) }

func openImmutable(fsys fs.FS, name string) (fs.File, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, err
	}
	if d, ok := f.(*immutableDir); ok {
		return d, nil // a ReadOnlyFS's
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !fi.IsDir() {
		return f, nil
	}
	return &immutableDir{fsys: fsys, path: name, File: f}, nil
}

type immutableDir struct {
	fs.File
	fsys fs.FS
	path string
}

func (d *immutableDir) Unwrap() fs.File { return d.File }
func (d *immutableDir) readOnly()       {}

// readOnly is a file of a filesystem that can't be changed (ReadOnlyFS,
// ImmutableFS): its preopen's descriptors are read-only.
type readOnly interface{ readOnly() }

// join resolves name within d; a path climbing out of the FS fails.
func (d *immutableDir) join(name string) (string, error) {
	p := path.Join(d.path, name)
	if !fs.ValidPath(p) {
		return "", &fs.PathError{Op: "open", Path: name, Err: syscall.EPERM}
	}
	return p, nil
}

func (d *immutableDir) ReadDir(n int) ([]fs.DirEntry, error) {
	if rd, ok := d.File.(fs.ReadDirFile); ok {
		return rd.ReadDir(n)
	}
	return fs.ReadDir(d.fsys, d.path)
}

func (d *immutableDir) OpenAt(name string, flag int, _ fs.FileMode) (fs.File, error) {
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0 {
		return nil, &fs.PathError{Op: "open", Path: name, Err: syscall.EROFS}
	}
	p, err := d.join(name)
	if err != nil {
		return nil, err
	}
	return openImmutable(d.fsys, p)
}

func (d *immutableDir) StatAt(name string) (fs.FileInfo, error) {
	p, err := d.join(name)
	if err != nil {
		return nil, err
	}
	return fs.Stat(d.fsys, p)
}

func (d *immutableDir) LstatAt(name string) (fs.FileInfo, error) {
	p, err := d.join(name)
	if err != nil {
		return nil, err
	}
	return fs.Lstat(d.fsys, p)
}

func (d *immutableDir) ReadlinkAt(name string) (string, error) {
	p, err := d.join(name)
	if err != nil {
		return "", err
	}
	return fs.ReadLink(d.fsys, p)
}

var _ io.ReaderAt = (*readOnlyFile)(nil)
