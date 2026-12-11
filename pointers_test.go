//go:build (arm64 || amd64) && (darwin || linux || windows)

package watigo

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// Go memory reaches native code only where it stays put and alive for as
// long as native code may use it:
//   - as uintptr(unsafe.Pointer(p)) written in the argument list of a call
//     that keeps p on the heap and alive (go:uintptrescapes: rt's
//     Thread.Call0 to Call6, syscall's LazyProc.Call; or an assembly
//     function: the syscalls);
//   - in a tape, through component's tapeRefs, which holds it until the call
//     returns (taperefs_*.go).
//
// Any other conversion must be of native memory, which nothing moves; the
// functions that make them are listed here. A pointer converted anywhere
// else may be on a goroutine stack that an exit moves (docs/runtime.md).
var nativeConversions = map[string]bool{
	"internal/rt/blob.go:addrOf":      true, // mmap'd memory
	"internal/rt/blob.go:Addr":        true, // OutSlot: the native header page
	"internal/rt/store.go:NativeStrs": true, // the native header page
}

// callsKeepingPointers are the calls whose argument lists may convert Go
// pointers.
var callsKeepingPointers = map[string]bool{
	"Call":        true, // syscall's LazyProc.Call
	"Call0":       true, // rt's Thread.Call0 to Call6
	"Call1":       true,
	"Call2":       true,
	"Call3":       true,
	"Call4":       true,
	"Call5":       true,
	"Call6":       true,
	"rawSyscall":  true, // assembly (darwin's libc trampoline)
	"RawSyscall6": true, // assembly
	// syscall's Syscall and Syscall6: unsafe.Pointer's rule 4 keeps p
	// alive, and a goroutine's stack doesn't move while it's in a system
	// call.
	"Syscall":  true,
	"Syscall6": true,
}

func TestGoPointersReachNativeCodeSafely(t *testing.T) {
	fset := token.NewFileSet()
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch path {
			case "bench", "docs", "blob", "tools":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		for _, v := range badConversions(fset, filepath.ToSlash(path), f) {
			t.Error(v)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The check finds a conversion outside a call, and only that.
func TestBadConversionsFound(t *testing.T) {
	src := `package p
func f(t *Thread, b []byte, s string) {
	t.Call1(sym, uintptr(unsafe.Pointer(&b[0])))
	p := uintptr(unsafe.Pointer(unsafe.StringData(s)))
	t.Call1(sym, p)
	keep(uintptr(unsafe.Pointer(&b[0])))
}`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if v := badConversions(fset, "p.go", f); len(v) != 2 {
		t.Fatalf("found %q; want the conversions on lines 4 and 6", v)
	}
}

// badConversions lists f's pointer conversions that break the rule.
func badConversions(fset *token.FileSet, path string, f *ast.File) []string {
	var bad []string
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		if nativeConversions[path+":"+fn.Name.Name] {
			continue
		}
		// Conversions that are a call's argument, by the call's name.
		allowed := map[ast.Expr]bool{}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !callsKeepingPointers[callName(call)] {
				return true
			}
			for _, a := range call.Args {
				allowed[a] = true
			}
			return true
		})
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if e, ok := n.(ast.Expr); ok && isPointerToUintptr(e) && !allowed[e] {
				bad = append(bad, fmt.Sprintf("%s: %s converts a pointer to uintptr outside a call that keeps it", fset.Position(e.Pos()), fn.Name.Name))
			}
			return true
		})
	}
	return bad
}

// isPointerToUintptr reports whether e is uintptr(unsafe.Pointer(...)).
func isPointerToUintptr(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return false
	}
	if id, ok := call.Fun.(*ast.Ident); !ok || id.Name != "uintptr" {
		return false
	}
	inner, ok := call.Args[0].(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := inner.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Pointer" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "unsafe"
}

func callName(call *ast.CallExpr) string {
	switch f := call.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}
