//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi

import (
	"io/fs"
	"time"
)

// Filesystems. A preopen is an fs.FS: the program sees the fs.File its
// Open(".") returns, and the files reachable from it. A plain fs.FS is
// enough to read files: if that directory has no OpenAt, the preopen is
// the FS as an ImmutableFS. Every other operation is an optional method of
// the fs.File, and is unsupported for files that lack it.
//
// A file's methods are found on it, or on a file it wraps: one with an
// Unwrap() fs.File method, or an As(target any) bool method like
// errors.As's. As[T] does the same lookup.
//
// The methods for a file's contents are those of *os.File: io.ReaderAt (or
// io.Seeker and Read), io.WriterAt (or io.Seeker and io.Writer),
// fs.ReadDirFile, and the Syncer, Truncater and Chtimeser below. A file
// with only Read, or only io.Writer, is read, or written, in order:
// going back is an invalid seek.
//
// The *At methods are a directory's operations on a path within it, which
// has been checked to be relative and not to climb out with "..": a
// symlink is the implementation's to keep inside the filesystem. Paths are
// slash-separated, as in io/fs, on every host: a backslash is part of a
// name, and the host's naming rules are the implementation's to apply. One
// that makes host paths of them does it as os.DirFS does, with
// filepath.Localize, which refuses what the host can't name.
//
// RootFS adapts an *os.Root, with every method. ImmutableFS adapts any
// fs.FS that doesn't change, such as an embed.FS. ReadOnlyFS hides the
// methods that change a filesystem.
//
// Errors are reported to the program by their syscall.Errno, or else by
// io/fs's sentinel errors; errors.ErrUnsupported is unsupported.

// Preopen is a directory the program may use. Its FS's Open(".") is opened
// once in each store and shared by every descriptor get-directories
// returns there, until nothing refers to it. A Config may serve many
// stores, so FS and its files' methods may be called from more than one
// goroutine at once, as an *os.Root's may.
type Preopen struct {
	Path string // what the program calls it, such as "/" or "/data"
	FS   fs.FS
}

// Syncer is a file that can be synced to storage.
type Syncer interface{ Sync() error }

// Truncater is a file whose size can be set.
type Truncater interface{ Truncate(size int64) error }

// Chtimeser is a file whose times can be set. A zero time leaves its time
// unchanged.
type Chtimeser interface {
	Chtimes(atime, mtime time.Time) error
}

// OpenAter is a directory that can open a file in it, with os.OpenFile's
// flags.
type OpenAter interface {
	OpenAt(name string, flag int, perm fs.FileMode) (fs.File, error)
}

// StatAter is a directory that can stat a file in it, following symlinks.
type StatAter interface {
	StatAt(name string) (fs.FileInfo, error)
}

// LstatAter is a directory that can stat a file in it without following a
// final symlink. Without it, StatAt is used.
type LstatAter interface {
	LstatAt(name string) (fs.FileInfo, error)
}

// ReadlinkAter is a directory that can read a symlink in it.
type ReadlinkAter interface {
	ReadlinkAt(name string) (string, error)
}

// ChtimesAter is a directory that can set the times of a file in it. A
// zero time leaves its time unchanged.
type ChtimesAter interface {
	ChtimesAt(name string, atime, mtime time.Time) error
}

// LchtimesAter is a directory that can set the times of a file in it
// without following a final symlink: a symlink's own times. A zero time
// leaves its time unchanged. It is used only on the ChtimesAter itself,
// not found through what that wraps. Without it, set-times-at without
// symlink-follow sets the times of a file that isn't a symlink with
// ChtimesAt, and fails with unsupported on one that is.
type LchtimesAter interface {
	LchtimesAt(name string, atime, mtime time.Time) error
}

// MkdirAter is a directory that can make a directory in it.
type MkdirAter interface {
	MkdirAt(name string, perm fs.FileMode) error
}

// RmdirAter is a directory that can remove an empty directory in it.
type RmdirAter interface{ RmdirAt(name string) error }

// UnlinkAter is a directory that can remove a non-directory in it.
type UnlinkAter interface{ UnlinkAt(name string) error }

// SymlinkAter is a directory that can make a symlink in it.
type SymlinkAter interface {
	SymlinkAt(target, linkName string) error
}

// RenameAter is a directory that can move one of its entries into
// another directory, newDir: the fs.File behind the destination, possibly
// wrapped (see As). Only the implementation can tell whether newDir is
// one of its own; if it isn't, it returns an error matching syscall.EXDEV.
type RenameAter interface {
	RenameAt(oldName string, newDir fs.File, newName string) error
}

// LinkAter is a directory that can hard-link one of its entries into
// another directory, as RenameAter moves one.
type LinkAter interface {
	LinkAt(oldName string, newDir fs.File, newName string) error
}

// As reports whether f, or a file it wraps, is a T, and returns it.
func As[T any](f fs.File) (T, bool) {
	var x any = f
	for x != nil {
		if v, ok := x.(T); ok {
			return v, true
		}
		if a, ok := x.(interface{ As(any) bool }); ok {
			var v T
			if a.As(&v) {
				return v, true
			}
		}
		u, ok := x.(interface{ Unwrap() fs.File })
		if !ok {
			break
		}
		x = u.Unwrap()
	}
	var zero T
	return zero, false
}
