//go:build (arm64 || amd64) && (darwin || linux || windows)

package wasi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	types "github.com/partite-ai/watigo/wasi/bindings/wasi/filesystem/types"
)

// rootDirOf is RootFS(root)'s directory, closed when the test ends.
func rootDirOf(t *testing.T, root *os.Root) *rootDir {
	t.Helper()
	f, err := RootFS(root).Open(".")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f.(*rootDir)
}

// RootFS's directories do every operation on paths inside them, and only
// there.
func TestRootFS(t *testing.T) {
	dir, root := newTempRoot(t, map[string]string{"sub/f": "x", "empty/": ""})
	rd := rootDirOf(t, root)
	sf, err := rd.OpenAt("sub", os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer sf.Close()
	sub := sf.(*rootDir)
	at := time.Unix(1e9, 0)
	if err := sub.ChtimesAt("f", at, at); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "sub", "f")); !fi.ModTime().Equal(at) {
		t.Errorf("ChtimesAt: mtime %v", fi.ModTime())
	}
	f, err := sub.OpenAt("f", os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	later := time.Unix(2e9, 0)
	if err := f.(Chtimeser).Chtimes(time.Time{}, later); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "sub", "f")); !fi.ModTime().Equal(later) {
		t.Errorf("Chtimes of a file opened in a subdirectory: mtime %v", fi.ModTime())
	}
	if fi, err := sub.StatAt("f"); err != nil || fi.Size() != 1 {
		t.Errorf("StatAt: %v", err)
	}
	if err := rd.RmdirAt("sub/f"); !errors.Is(err, types.ErrorCodeNotDirectory) {
		t.Errorf("RmdirAt of a file: %v", err)
	}
	if err := rd.UnlinkAt("empty"); !errors.Is(err, types.ErrorCodeIsDirectory) {
		t.Errorf("UnlinkAt of a directory: %v", err)
	}
	for name, err := range map[string]error{"RmdirAt": rd.RmdirAt("missing"), "UnlinkAt": rd.UnlinkAt("missing")} {
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s of a missing file: %v", name, err)
		}
	}
	// No path leads out of the root.
	if _, err := rd.OpenAt("../x", os.O_RDONLY, 0); codeOf(err) != types.ErrorCodeNotPermitted {
		t.Errorf("OpenAt ../x: %v", err)
	}
	symlinkOrSkip(t, "sub/f", filepath.Join(dir, "probe"))
	if err := rd.SymlinkAt("../../outside", "out"); err != nil {
		t.Fatal(err)
	}
	if s, err := rd.ReadlinkAt("out"); s != "../../outside" || err != nil {
		t.Errorf("ReadlinkAt = %q, %v", s, err)
	}
	if _, err := rd.OpenAt("out", os.O_RDONLY, 0); codeOf(err) != types.ErrorCodeNotPermitted {
		t.Errorf("opening a symlink out of the root: %v, want not-permitted", err)
	}
	if fi, err := rd.LstatAt("out"); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		t.Errorf("LstatAt of a symlink: %v", err)
	}
}

// changers are the methods that change a filesystem.
func changers(f fs.File) map[string]func() error {
	m := map[string]func() error{}
	if c, ok := f.(Chtimeser); ok {
		m["Chtimes"] = func() error { return c.Chtimes(time.Now(), time.Now()) }
	}
	if c, ok := f.(ChtimesAter); ok {
		m["ChtimesAt"] = func() error { return c.ChtimesAt("f", time.Now(), time.Now()) }
	}
	if c, ok := f.(LchtimesAter); ok {
		m["LchtimesAt"] = func() error { return c.LchtimesAt("f", time.Now(), time.Now()) }
	}
	if c, ok := f.(MkdirAter); ok {
		m["MkdirAt"] = func() error { return c.MkdirAt("d", 0o755) }
	}
	if c, ok := f.(RmdirAter); ok {
		m["RmdirAt"] = func() error { return c.RmdirAt("sub") }
	}
	if c, ok := f.(UnlinkAter); ok {
		m["UnlinkAt"] = func() error { return c.UnlinkAt("f") }
	}
	if c, ok := f.(SymlinkAter); ok {
		m["SymlinkAt"] = func() error { return c.SymlinkAt("f", "l") }
	}
	if c, ok := f.(Truncater); ok {
		m["Truncate"] = func() error { return c.Truncate(0) }
	}
	if c, ok := f.(io.WriterAt); ok {
		m["WriteAt"] = func() error { _, err := c.WriteAt([]byte("x"), 0); return err }
	}
	if c, ok := f.(RenameAter); ok {
		m["RenameAt"] = func() error { return c.RenameAt("f", f, "g") }
	}
	if c, ok := f.(LinkAter); ok {
		m["LinkAt"] = func() error { return c.LinkAt("f", f, "g") }
	}
	if c, ok := f.(OpenAter); ok {
		for _, flag := range []int{os.O_WRONLY, os.O_RDWR, os.O_RDONLY | os.O_CREATE, os.O_RDONLY | os.O_TRUNC, os.O_RDONLY | os.O_APPEND} {
			m[fmt.Sprintf("OpenAt with flags %#x", flag)] = func() error {
				g, err := c.OpenAt("f", flag, 0o644)
				if err == nil {
					g.Close()
				}
				return err
			}
		}
	}
	return m
}

// ReadOnlyFS over a writable filesystem: what would change it fails with
// EROFS, what reads it works, and the file it wraps can't be reached.
func TestReadOnlyFSOverRoot(t *testing.T) {
	dir, root := newTempRoot(t, map[string]string{"f": "hello", "sub/": ""})
	symlinkErr := os.Symlink("f", filepath.Join(dir, "l"))
	ro := ReadOnlyFS(RootFS(root))
	d, err := ro.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	f, err := d.(OpenAter).OpenAt("f", os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, file := range []fs.File{d, f} {
		cs := changers(file)
		if len(cs) < 10 {
			t.Errorf("a ReadOnlyFS file has only %d of the methods that change files", len(cs))
		}
		for name, change := range cs {
			if err := change(); !errors.Is(err, syscall.EROFS) {
				t.Errorf("%s gives %v, want EROFS", name, err)
			}
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "f")); string(b) != "hello" {
		t.Errorf("f holds %q", b)
	}
	if fi, err := os.Stat(filepath.Join(dir, "sub")); err != nil || !fi.IsDir() {
		t.Errorf("sub: %v", err)
	}
	// Reads.
	b := make([]byte, 3)
	if n, err := f.(io.ReaderAt).ReadAt(b, 2); string(b[:n]) != "llo" || err != nil {
		t.Errorf("ReadAt = %q, %v", b[:n], err)
	}
	if n, err := f.Read(b); string(b[:n]) != "hel" || err != nil {
		t.Errorf("Read = %q, %v", b[:n], err)
	}
	if fi, err := d.(StatAter).StatAt("f"); err != nil || fi.Size() != 5 {
		t.Errorf("StatAt: %v", err)
	}
	es, err := d.(fs.ReadDirFile).ReadDir(-1)
	if err != nil || len(es) < 2 {
		t.Errorf("ReadDir = %v, %v", es, err)
	}
	if symlinkErr == nil {
		if s, err := d.(ReadlinkAter).ReadlinkAt("l"); s != "f" || err != nil {
			t.Errorf("ReadlinkAt = %q, %v", s, err)
		}
		if fi, err := d.(LstatAter).LstatAt("l"); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			t.Errorf("LstatAt of a symlink: %v", err)
		}
	}
	// What it wraps can't be found through it.
	for name, file := range map[string]fs.File{"directory": d, "file": f} {
		if _, ok := As[*rootDir](file); ok {
			t.Errorf("a ReadOnlyFS %s's RootFS directory is reachable", name)
		}
		if _, ok := As[*os.File](file); ok {
			t.Errorf("a ReadOnlyFS %s's *os.File is reachable", name)
		}
		if _, ok := As[readOnly](file); !ok {
			t.Errorf("a ReadOnlyFS %s isn't read-only", name)
		}
	}
	if _, err := ro.Open("missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open of a missing file: %v", err)
	}
}

// ReadOnlyFS passes on what the filesystem it wraps can't do as
// unsupported.
func TestReadOnlyFSLacking(t *testing.T) {
	d, err := ReadOnlyFS(&openDir{files: map[string]func(int) (fs.File, error){
		"f": func(int) (fs.File, error) { return plainFile{}, nil },
	}}).Open(".")
	if err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"StatAt":     second(d.(StatAter).StatAt("f")),
		"LstatAt":    second(d.(LstatAter).LstatAt("f")),
		"ReadlinkAt": second(d.(ReadlinkAter).ReadlinkAt("f")),
		"ReadDir":    second(d.(fs.ReadDirFile).ReadDir(-1)),
	} {
		if !errors.Is(err, errors.ErrUnsupported) {
			t.Errorf("%s gives %v, want unsupported", name, err)
		}
	}
	f, err := d.(OpenAter).OpenAt("f", os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	// A plain file, wrapped, can't open anything.
	if _, err := f.(OpenAter).OpenAt("x", os.O_RDONLY, 0); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("OpenAt in a file gives %v, want unsupported", err)
	}
	if _, err := d.(OpenAter).OpenAt("missing", os.O_RDONLY, 0); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("OpenAt of a missing file gives %v", err)
	}
}

// second is the error of a call returning a value and an error.
func second[T any](_ T, err error) error { return err }

// memFS is an immutable filesystem with a directory, files and symlinks.
func memFS() fstest.MapFS {
	return fstest.MapFS{
		"f":       {Data: []byte("hello"), ModTime: time.Unix(1e9, 0)},
		"sub/g":   {Data: []byte("in sub")},
		"link":    {Data: []byte("f"), Mode: fs.ModeSymlink},
		"sublink": {Data: []byte("sub"), Mode: fs.ModeSymlink},
	}
}

// ImmutableFS, and ReadOnlyFS over a plain fs.FS, read an fs.FS through
// descriptors, following its symlinks or not, and refuse every change
// with read-only.
func TestImmutableFSDescriptors(t *testing.T) {
	ctx := context.Background()
	for name, fsys := range map[string]fs.FS{
		"ImmutableFS":         ImmutableFS{FS: memFS()},
		"ReadOnlyFS":          ReadOnlyFS(memFS()),
		"plain":               memFS(),
		"ReadOnlyFS of Immut": ReadOnlyFS(ImmutableFS{FS: memFS()}),
	} {
		t.Run(name, func(t *testing.T) {
			d := preopenHeld(t, fsys)
			if fl, _ := res1(d.GetFlags(ctx)); fl != types.DescriptorFlagsRead {
				t.Errorf("the preopen's flags are %v, want read", fl)
			}
			if st, err := res1(d.StatAt(ctx, 0, "link")); err != nil || st.Type != types.DescriptorTypeSymbolicLink {
				t.Errorf("stat-at of a symlink = %+v, %v", st, err)
			}
			if st, err := res1(d.StatAt(ctx, types.PathFlagsSymlinkFollow, "link")); err != nil || st.Type != types.DescriptorTypeRegularFile || st.Size != 5 {
				t.Errorf("stat-at of a symlink, followed = %+v, %v", st, err)
			}
			if s, err := res1(d.ReadlinkAt(ctx, "link")); s != "f" || err != nil {
				t.Errorf("readlink-at = %q, %v", s, err)
			}
			if _, err := res1(d.OpenAt(ctx, 0, "link", 0, types.DescriptorFlagsRead)); err != types.ErrorCodeLoop {
				t.Errorf("open-at of a symlink, not followed, gives %v, want loop", err)
			}
			fd, err := res1(d.OpenAt(ctx, types.PathFlagsSymlinkFollow, "link", 0, 0))
			if err != nil {
				t.Fatal(err)
			}
			defer fd.Close(ctx)
			f := fd.Impl().(*descriptor)
			if b, _, err := res2(f.Read(ctx, 10, 0)); string(b) != "hello" || err != nil {
				t.Errorf("reading through a symlink = %q, %v", b, err)
			}
			sub := openHeld(t, d, "sub", types.OpenFlagsDirectory, types.DescriptorFlagsRead)
			if fl, _ := res1(sub.GetFlags(ctx)); fl != types.DescriptorFlagsRead {
				t.Errorf("a subdirectory's flags are %v", fl)
			}
			g := openHeld(t, sub, "g", 0, types.DescriptorFlagsRead)
			if b, _, err := res2(g.Read(ctx, 10, 3)); string(b) != "sub" || err != nil {
				t.Errorf("reading sub/g at 3 = %q, %v", b, err)
			}
			if st, err := res1(sub.StatAt(ctx, 0, "g")); err != nil || st.Size != 6 {
				t.Errorf("stat-at in a subdirectory = %+v, %v", st, err)
			}
			if _, err := res1(sub.StatAt(ctx, 0, "../f")); err != types.ErrorCodeNotPermitted {
				t.Errorf("stat-at ../f in a subdirectory gives %v, want not-permitted", err)
			}
			for i := range 2 {
				s, err := res1(d.ReadDirectory(ctx))
				if err != nil {
					t.Fatal(err)
				}
				var names []string
				for {
					e, _ := res1(s.Impl().ReadDirectoryEntry(ctx))
					if !e.Some {
						break
					}
					names = append(names, e.Val.Name)
				}
				s.Close(ctx)
				slices.Sort(names)
				if !slices.Equal(names, []string{"f", "link", "sub", "sublink"}) {
					t.Errorf("listing %d: %v", i, names)
				}
			}
			for op, err := range map[string]error{
				"create-directory-at": res0(d.CreateDirectoryAt(ctx, "x")),
				"remove-directory-at": res0(d.RemoveDirectoryAt(ctx, "sub")),
				"unlink-file-at":      res0(sub.UnlinkFileAt(ctx, "g")),
				"symlink-at":          res0(d.SymlinkAt(ctx, "f", "l2")),
				"link-at":             res0(d.LinkAt(ctx, 0, "f", types.NewDescriptor(sub), "h")),
				"rename-at":           res0(d.RenameAt(ctx, "f", types.NewDescriptor(sub), "h")),
				"set-times-at":        res0(d.SetTimesAt(ctx, 0, "f", types.NewTimestampNow{}, types.NewTimestampNow{})),
				"set-times":           res0(g.SetTimes(ctx, types.NewTimestampNow{}, types.NewTimestampNow{})),
				"set-times of a dir":  res0(sub.SetTimes(ctx, types.NewTimestampNow{}, types.NewTimestampNow{})),
				"open-at to create":   res0(d.OpenAt(ctx, 0, "new", types.OpenFlagsCreate, types.DescriptorFlagsWrite)),
				"open-at to write":    res0(d.OpenAt(ctx, 0, "f", 0, types.DescriptorFlagsWrite)),
				"open-at to truncate": res0(d.OpenAt(ctx, 0, "f", types.OpenFlagsTruncate, rw)),
			} {
				if err != types.ErrorCodeReadOnly {
					t.Errorf("%s gives %v, want read-only", op, err)
				}
			}
			if _, err := res1(g.Write(ctx, []byte("x"), 0)); err != types.ErrorCodeBadDescriptor {
				t.Errorf("writing a file opened to read gives %v, want bad-descriptor", err)
			}
		})
	}
}

// ImmutableFS's directories look paths up from its root: none climbs out.
func TestImmutableFSDirectly(t *testing.T) {
	d, err := ImmutableFS{FS: memFS()}.Open("sub")
	if err != nil {
		t.Fatal(err)
	}
	id := d.(*immutableDir)
	if _, err := id.OpenAt("../../f", os.O_RDONLY, 0); codeOf(err) != types.ErrorCodeNotPermitted {
		t.Errorf("OpenAt ../../f: %v, want EPERM", err)
	}
	for name, err := range map[string]error{
		"StatAt":     second(id.StatAt("../../f")),
		"LstatAt":    second(id.LstatAt("../../f")),
		"ReadlinkAt": second(id.ReadlinkAt("../../link")),
	} {
		if !errors.Is(err, syscall.EPERM) {
			t.Errorf("%s ../: %v, want EPERM", name, err)
		}
	}
	// Out of the directory but not the FS is the FS's.
	if fi, err := id.StatAt("../f"); err != nil || fi.Size() != 5 {
		t.Errorf("StatAt ../f: %v", err)
	}
	if _, err := id.OpenAt("g", os.O_WRONLY, 0); !errors.Is(err, syscall.EROFS) {
		t.Errorf("OpenAt to write: %v, want EROFS", err)
	}
	if f, err := id.OpenAt("g", os.O_RDONLY, 0); err != nil {
		t.Error(err)
	} else {
		f.Close()
	}
	if id.Unwrap() == nil {
		t.Error("an ImmutableFS directory doesn't unwrap")
	}
	// A directory file that can't list itself is listed through the FS.
	hd, err := ImmutableFS{FS: noReadDirFS{memFS()}}.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	if es, err := hd.(fs.ReadDirFile).ReadDir(-1); err != nil || len(es) != 4 {
		t.Errorf("ReadDir through the FS = %v, %v", es, err)
	}
	// A file that can't be stat'ed isn't opened.
	closed := false
	if _, err := (ImmutableFS{FS: statFailsFS{&closed}}).Open("x"); !errors.Is(err, syscall.EIO) || !closed {
		t.Errorf("Open of a file whose Stat fails: %v (closed %v)", err, closed)
	}
	if _, err := (ImmutableFS{FS: memFS()}).Open("missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open of a missing file: %v", err)
	}
}

// noReadDirFS hides its directories' ReadDir.
type noReadDirFS struct{ fsys fs.FS }

func (n noReadDirFS) Open(name string) (fs.File, error) {
	f, err := n.fsys.Open(name)
	if err != nil {
		return nil, err
	}
	return struct{ fs.File }{f}, nil
}

// ReadDir and ReadDirFS pass through to the wrapped FS for fs.ReadDir.
func (n noReadDirFS) ReadDir(name string) ([]fs.DirEntry, error) { return fs.ReadDir(n.fsys, name) }

type statFailsFS struct{ closed *bool }

func (s statFailsFS) Open(string) (fs.File, error) { return statFails{s.closed}, nil }

// valueDir is a directory whose OpenAt(".") returns itself, by value, of a
// type that can't be compared.
type valueDir struct{ entries []fs.DirEntry }

func (valueDir) Stat() (fs.FileInfo, error)                         { return dirInfo{}, nil }
func (valueDir) Read([]byte) (int, error)                           { return 0, io.EOF }
func (valueDir) Close() error                                       { return nil }
func (d valueDir) ReadDir(int) ([]fs.DirEntry, error)               { return d.entries, nil }
func (d valueDir) OpenAt(string, int, fs.FileMode) (fs.File, error) { return d, nil }

type valueDirFS struct{ d valueDir }

func (v valueDirFS) Open(string) (fs.File, error) { return v.d, nil }

// A directory of any type can be listed, even one whose values can't be
// compared.
func TestReadDirectoryUncomparable(t *testing.T) {
	ctx := context.Background()
	es, _ := fs.ReadDir(memFS(), ".")
	d := preopenHeld(t, valueDirFS{valueDir{es}})
	var s types.DirectoryEntryStream
	if p := trapOf(func() { s, _ = res1(d.ReadDirectory(ctx)) }); p != nil {
		t.Fatalf("read-directory trapped: %v", p)
	}
	defer s.Close(ctx)
	if e, _ := res1(s.Impl().ReadDirectoryEntry(ctx)); !e.Some || e.Val.Name != "f" {
		t.Errorf("the first entry is %+v", e)
	}
}
