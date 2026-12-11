// Package cache keeps an engine's compiled code in a directory: see
// watigo.WithCache.
//
//	base, err := os.UserCacheDir()
//	...
//	e, err := watigo.NewEngine(watigo.WithCache(cache.Dir(filepath.Join(base, "myapp"))))
package cache

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Dir is a watigo.Cache in a directory. Each version's artifacts are in a
// subdirectory named by the version, each in a file named by its key, so an
// old version's can be removed by removing its directory. Files are written
// whole, synced, and renamed into place, so processes may share the
// directory and a crash leaves no partial artifact.
//
// The directory is trusted: what's in it is loaded as native code. It must
// be one only the user running the program can write, such as one under
// os.UserCacheDir, and never a shared one such as a directory in
// os.TempDir, where another user could make it first and fill it.
type Dir string

// staleTemp is how old a temporary file must be for Put to remove it: one a
// crashed process left. Another process's write is done in far less.
const staleTemp = time.Hour

// Get appends the artifact saved under version and key to dst and returns
// the result, and whether there is one; if there isn't, it returns dst and
// false.
func (d Dir) Get(dst []byte, version, key string) ([]byte, bool) {
	if !validName(version) || !validName(key) {
		return dst, false
	}
	f, err := os.Open(d.path(version, key))
	if err != nil {
		return dst, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return dst, false
	}
	// Files are renamed into place whole, so the size doesn't change.
	n := len(dst)
	b := slices.Grow(dst, int(fi.Size()))[:n+int(fi.Size())]
	if _, err := io.ReadFull(f, b[n:]); err != nil {
		return dst, false
	}
	return b, true
}

// Put saves artifact under version and key, if it can.
func (d Dir) Put(version, key string, artifact []byte) {
	if !validName(version) || !validName(key) {
		return
	}
	dir := filepath.Join(string(d), version)
	if os.MkdirAll(dir, 0o755) != nil {
		return
	}
	removeStale(dir)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return
	}
	_, err = f.Write(artifact)
	if err == nil {
		// The data must be on disk before the rename can be: else a crash
		// could leave the artifact's name on a file that isn't all there.
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), d.path(version, key))
	}
	if err != nil {
		os.Remove(f.Name())
	}
}

// removeStale removes the temporary files in dir that crashed writers left.
func removeStale(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".tmp-") {
			continue
		}
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > staleTemp {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func (d Dir) path(version, key string) string {
	return filepath.Join(string(d), version, key+".cwasm")
}

// validName reports whether s is a version or key watigo makes: lower-case
// letters, digits and '-'. Anything else could name another file.
func validName(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}
