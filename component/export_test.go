//go:build (arm64 || amd64) && (darwin || linux || windows)

package component

import "github.com/partite-ai/watigo/internal/rt"

// Internals for bind_test.go and lifetime_test.go.

// DropAll is dropAll.
var DropAll = dropAll

// BLLiveHostFuncs counts registered host functions not yet freed.
func BLLiveHostFuncs() int {
	componentHostsMu.Lock()
	defer componentHostsMu.Unlock()
	p := componentHosts.Load()
	if p == nil {
		return 0
	}
	n := 0
	for _, h := range *p {
		if h != nil {
			n++
		}
	}
	return n
}

// BLHostRegistrySize is the size of the host function registry, freed ids
// included.
func BLHostRegistrySize() int {
	componentHostsMu.Lock()
	defer componentHostsMu.Unlock()
	if p := componentHosts.Load(); p != nil {
		return len(*p)
	}
	return 0
}

// BLBlobMappings is the number of native memory mappings the blob holds.
func BLBlobMappings() int { return rt.Mappings() }

// BLPooledThreads is the number of native stacks in the pool.
func BLPooledThreads() int { return rt.PooledThreads() }
