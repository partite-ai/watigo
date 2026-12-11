//go:build (arm64 || amd64) && (darwin || linux || windows)

package watigo

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"sync"

	"github.com/partite-ai/watigo/internal/rt"
)

// Cache stores compiled code for an engine (see WithCache). Before compiling
// wasm, the engine looks for its artifact in the cache, and it saves there
// what it compiles: a later process with the same cache loads in
// milliseconds what took seconds to compile. Package cache has a Cache in a
// directory.
//
// An artifact is saved under the engine's ArtifactVersion and a key naming
// the wasm. Both are made of lower-case letters, digits and '-', so they can
// be used as file names. Artifacts of another version are of no use to the
// engine: a cache may keep each version's apart, so that an old version's
// can be removed together.
//
// What a cache holds is loaded as native code, and checked only for having
// been made by a compatible build: a Cache must be trusted.
//
// The engine and a cache never share memory: Get copies out, and Put is
// given a copy.
//
// A Cache's methods may be called concurrently.
type Cache interface {
	// Get appends the artifact saved under version and key to dst and
	// returns the result, and whether there is one; if there isn't, it
	// returns dst and false. The result is the caller's: Get must not keep
	// it.
	Get(dst []byte, version, key string) ([]byte, bool)
	// Put saves artifact under version and key. The artifact is the cache's
	// to keep: the engine doesn't use it again. Put is best-effort: the
	// engine doesn't need it to succeed.
	Put(version, key string, artifact []byte)
}

// WithCache makes the engine compile through c: CompileModule, Precompile,
// component.Compile and component.Precompile take what they would compile
// from c when it's there, and save it there when it isn't. An artifact in c
// that fails to load is compiled again and replaced. In a build without the
// compiler, they load what c has and fail with ErrNoCompiler otherwise.
func WithCache(c Cache) EngineOption {
	return func(cfg *engineConfig) { cfg.cache = c }
}

// ArtifactVersion identifies the artifacts the engine makes and loads: those
// of builds of watigo from the same sources, for the same CPU architecture
// and features, by the same compiler. Artifacts of another version may not
// load. It is the version a Cache saves the engine's artifacts under.
func (e *Engine) ArtifactVersion() string {
	v := rt.ArtifactVersion(e.baseline)
	if e.compiler == Winch {
		return v + "-winch"
	}
	return v
}

// compiled loads, with load, the artifact of wasm (kind is "module" or
// "component"), from e's cache if it holds one that loads, or else made
// with precompile and a copy saved there. load is given a slice of its own,
// which it may keep. Concurrent calls for the same wasm
// compile it once. Without a cache it reports false and does nothing.
func (e *Engine) compiled(kind string, wasm []byte, precompile func() ([]byte, error), load func([]byte) error) (bool, error) {
	if e.cache == nil {
		return false, nil
	}
	if e.ptr == 0 {
		return true, ErrClosed
	}
	sum := sha256.Sum256(wasm)
	version, key := e.ArtifactVersion(), kind+"-"+hex.EncodeToString(sum[:])
	defer e.compiling.lock(key)()
	if b, ok := e.cache.Get(nil, version, key); ok && len(b) > 0 && load(b) == nil {
		return true, nil
	}
	b, err := precompile()
	if err != nil {
		return true, err
	}
	e.cache.Put(version, key, bytes.Clone(b))
	return true, load(b)
}

// keyLocks are mutexes by key, each kept while it's held or waited for.
type keyLocks struct {
	mu sync.Mutex
	m  map[string]*keyLock
}

type keyLock struct {
	mu   sync.Mutex
	refs int
}

// lock locks key, and returns the function that unlocks it.
func (k *keyLocks) lock(key string) func() {
	k.mu.Lock()
	if k.m == nil {
		k.m = map[string]*keyLock{}
	}
	l := k.m[key]
	if l == nil {
		l = &keyLock{}
		k.m[key] = l
	}
	l.refs++
	k.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		k.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
}
