// Package gentest holds bindings cmd/witgen generates for the test
// components, and tests of them.
package gentest

//go:generate rm -rf watigo
//go:generate go run ../../cmd/witgen -wit ../../tools/testcomp/wit -out . -pkg github.com/partite-ai/watigo/internal/gentest
//go:generate go run ../../cmd/witgen -wit ../../tools/rescomp/wit -out . -pkg github.com/partite-ai/watigo/internal/gentest
//go:generate go run ../../cmd/witgen -wit ../../tools/worldcomp/wit -out . -pkg github.com/partite-ai/watigo/internal/gentest
