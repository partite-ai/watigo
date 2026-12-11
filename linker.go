//go:build (arm64 || amd64) && (darwin || linux || windows)

package watigo

import (
	"context"
	"fmt"
	"sync"
)

// Linker gives modules their imports by name. Define each import a module
// needs, by its module and name, as a host function or as an export of
// another instance; Instantiate looks up each of the module's imports in
// it. A Linker is safe for concurrent use, and can serve any number of
// modules and stores, but an export of an instance can only be imported in
// that instance's store.
type Linker struct {
	mu   sync.Mutex
	defs map[importName]Extern
}

type importName struct{ module, name string }

func (n importName) String() string { return n.module + "." + n.name }

// NewLinker makes an empty linker.
func NewLinker() *Linker { return &Linker{defs: map[importName]Extern{}} }

// Define defines import module.name as x: a host function, or an export of
// an instance. Defining a name twice is an error.
func (l *Linker) Define(module, name string, x Extern) error {
	if x == nil {
		return fmt.Errorf("watigo: Linker.Define %s.%s: nil", module, name)
	}
	k := importName{module, name}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.defs[k]; ok {
		return fmt.Errorf("watigo: Linker.Define: %v is already defined", k)
	}
	l.defs[k] = x
	return nil
}

// DefineFunc defines import module.name as a host function of type t
// that runs fn, as NewHostFunc makes it.
func (l *Linker) DefineFunc(module, name string, t FuncType, fn any) error {
	h, err := newCheckedHostFunc(t, fn)
	if err != nil {
		return fmt.Errorf("watigo: Linker.DefineFunc %s.%s: %w", module, name, err)
	}
	return l.Define(module, name, h)
}

// DefineInstance defines every export of inst as an import of module: an
// instance's exports, as another module imports them by name.
func (l *Linker) DefineInstance(module string, inst *Instance) error {
	for _, e := range inst.Exports() {
		if err := l.Define(module, e.Name, inst.Export(e.Name)); err != nil {
			return err
		}
	}
	return nil
}

// Instantiate instantiates m in s, giving it the imports l defines under
// the names m imports them by, and running its start function under ctx.
// An import l doesn't define, or defines as something of another kind,
// is an error, and so is one of another type.
func (l *Linker) Instantiate(ctx context.Context, s *Store, m *Module) (*Instance, error) {
	want := m.Imports()
	imports := make([]Extern, len(want))
	names := make([]importName, len(want))
	l.mu.Lock()
	for k, imp := range want {
		names[k] = importName{imp.Module, imp.Name}
		imports[k] = l.defs[names[k]]
	}
	l.mu.Unlock()
	for k, imp := range want {
		switch x := imports[k]; {
		case x == nil:
			return nil, fmt.Errorf("watigo: import %v (%v) is not defined", names[k], imp.Kind)
		case x.Kind() != imp.Kind:
			return nil, fmt.Errorf("watigo: import %v is a %v, and is defined as a %v", names[k], imp.Kind, x.Kind())
		}
	}
	return s.instantiateNamed(ctx, m, imports, func(k int) string { return names[k].String() })
}
