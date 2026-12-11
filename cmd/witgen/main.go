// Command witgen generates Go bindings for WIT: one package per interface,
// for Go implementing it (Define) and for calling a component that exports
// it (Bind). It reads WIT through wasm-tools:
//
//	witgen -wit path/to/wit -out dir -pkg import/path/of/dir
//
// Interface ns:pkg/name becomes package name in dir/ns/pkg/name. A world's
// own functions and types become package world in dir/ns/pkg/world, and an
// interface declared inline in a world, package name in
// dir/ns/pkg/world/name. The generated code uses package component's call
// API.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/format"
	"go/token"
	gotypes "go/types"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const (
	watigoPath    = "github.com/partite-ai/watigo"
	componentPath = "github.com/partite-ai/watigo/component"
	typesPath     = "github.com/partite-ai/watigo/component/types"
)

func main() {
	wit := flag.String("wit", "", "WIT directory or file (or a component), passed to wasm-tools")
	out := flag.String("out", "", "output directory")
	pkg := flag.String("pkg", "", "import path of the output directory")
	flag.Parse()
	if *wit == "" || *out == "" || *pkg == "" {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*wit, *out, *pkg); err != nil {
		fmt.Fprintln(os.Stderr, "witgen:", err)
		os.Exit(1)
	}
}

func run(wit, out, root string) error {
	cmd := exec.Command("wasm-tools", "component", "wit", "--json", wit)
	cmd.Stderr = os.Stderr
	js, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("wasm-tools: %w", err)
	}
	var res resolve
	if err := json.Unmarshal(js, &res); err != nil {
		return err
	}
	g := &gen{res: &res, root: root, errTypes: map[int]bool{}, ifaceUnit: map[int]int{}, worldUnit: map[int]int{}, memberNames: map[int]map[string]string{}}
	if err := g.makeUnits(); err != nil {
		return err
	}
	if err := g.nameMembers(); err != nil {
		return err
	}
	g.findErrTypes()
	for _, u := range g.units {
		pkgNames[u.pkg] = true
	}
	dirs := map[string]string{}
	for k, u := range g.units {
		if prev, ok := dirs[u.dir]; ok {
			return fmt.Errorf("%s and %s would both be generated in %s", prev, u.desc, u.dir)
		}
		dirs[u.dir] = u.desc
		src, err := g.generateUnit(k)
		if err != nil {
			return fmt.Errorf("%s: %w", u.desc, err)
		}
		dir := filepath.Join(out, filepath.FromSlash(u.dir))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, u.pkg+".go"), src, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// wasm-tools' JSON.

type resolve struct {
	Interfaces []iface    `json:"interfaces"`
	Types      []typeDef  `json:"types"`
	Packages   []wpackage `json:"packages"`
	Worlds     []world    `json:"worlds"`
}

type world struct {
	Name    string               `json:"name"`
	Imports map[string]worldItem `json:"imports"`
	Exports map[string]worldItem `json:"exports"`
	Package int                  `json:"package"`
	Docs    docs                 `json:"docs"`
}

// worldItem is one of a world's imports or exports.
type worldItem struct {
	Interface *struct {
		ID int `json:"id"`
	} `json:"interface"`
	Function *function `json:"function"`
	Type     *int      `json:"type"`
}

type wpackage struct {
	Name string `json:"name"`
}

type docs struct {
	Contents string `json:"contents"`
}

type iface struct {
	Name      *string             `json:"name"`
	Types     map[string]int      `json:"types"`
	Functions map[string]function `json:"functions"`
	Package   *int                `json:"package"`
	Docs      docs                `json:"docs"`
}

type function struct {
	Name   string          `json:"name"`
	Kind   json.RawMessage `json:"kind"`
	Params []param         `json:"params"`
	Result *tref           `json:"result"`
	Docs   docs            `json:"docs"`
}

type param struct {
	Name string `json:"name"`
	Type tref   `json:"type"`
}

type typeDef struct {
	Name  *string         `json:"name"`
	Kind  json.RawMessage `json:"kind"`
	Owner struct {
		Interface *int `json:"interface"`
		World     *int `json:"world"`
	} `json:"owner"`
	Docs docs `json:"docs"`
}

// tref is a type reference: a primitive's name, or a type's index.
type tref struct {
	prim string
	id   int
}

func (t *tref) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		t.id = -1
		return json.Unmarshal(b, &t.prim)
	}
	t.prim = ""
	return json.Unmarshal(b, &t.id)
}

// kind is a typeDef's kind, decoded.
type kind struct {
	resource bool
	alias    *tref
	record   []param // fields
	variant  []vcase
	enum     []string
	flags    []string
	tuple    []tref
	list     *tref
	option   *tref
	result   *[2]*tref // ok, err
	own      *int
	borrow   *int
	other    string
}

type vcase struct {
	Name string `json:"name"`
	Type *tref  `json:"type"`
}

func decodeKind(raw json.RawMessage) (kind, error) {
	var k kind
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if s == "resource" {
			k.resource = true
		} else {
			k.other = s
		}
		return k, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return k, err
	}
	for name, v := range m {
		var err error
		switch name {
		case "type":
			k.alias = new(tref)
			err = json.Unmarshal(v, k.alias)
		case "record":
			var r struct {
				Fields []param `json:"fields"`
			}
			err = json.Unmarshal(v, &r)
			k.record = r.Fields
		case "variant":
			var r struct {
				Cases []vcase `json:"cases"`
			}
			err = json.Unmarshal(v, &r)
			k.variant = r.Cases
		case "enum":
			var r struct {
				Cases []struct{ Name string } `json:"cases"`
			}
			err = json.Unmarshal(v, &r)
			for _, c := range r.Cases {
				k.enum = append(k.enum, c.Name)
			}
		case "flags":
			var r struct {
				Flags []struct{ Name string } `json:"flags"`
			}
			err = json.Unmarshal(v, &r)
			for _, c := range r.Flags {
				k.flags = append(k.flags, c.Name)
			}
		case "tuple":
			var r struct {
				Types []tref `json:"types"`
			}
			err = json.Unmarshal(v, &r)
			k.tuple = r.Types
		case "list":
			k.list = new(tref)
			err = json.Unmarshal(v, k.list)
		case "option":
			k.option = new(tref)
			err = json.Unmarshal(v, k.option)
		case "result":
			var r struct {
				Ok  *tref `json:"ok"`
				Err *tref `json:"err"`
			}
			err = json.Unmarshal(v, &r)
			k.result = &[2]*tref{r.Ok, r.Err}
		case "handle":
			var r struct {
				Own    *int `json:"own"`
				Borrow *int `json:"borrow"`
			}
			err = json.Unmarshal(v, &r)
			k.own, k.borrow = r.Own, r.Borrow
		default:
			k.other = name
		}
		if err != nil {
			return k, err
		}
	}
	return k, nil
}

// ---------------------------------------------------------------------------
// Names.

func camel(name string) string {
	var b strings.Builder
	for _, part := range strings.Split(name, "-") {
		if part == "" {
			continue
		}
		b.WriteString(strings.ToUpper(part[:1]))
		b.WriteString(part[1:])
	}
	return b.String()
}

var keywords = map[string]bool{
	"break": true, "case": true, "chan": true, "const": true, "continue": true, "default": true,
	"defer": true, "else": true, "fallthrough": true, "for": true, "func": true, "go": true, "goto": true,
	"if": true, "import": true, "interface": true, "map": true, "package": true, "range": true,
	"return": true, "select": true, "struct": true, "switch": true, "type": true, "var": true,
	// Predeclared names generated code uses.
	"error": true, "string": true, "len": true, "make": true, "nil": true, "true": true, "false": true,
	"component": true, "types": true, "watigo": true, "errors": true, "fmt": true,
	"context": true, "ctx": true,
}

// pkgNames are the generated packages' names, which locals mustn't shadow.
var pkgNames = map[string]bool{}

// goParamName is a WIT name as a Go parameter. Generated locals contain an
// underscore, which WIT names can't.
func goParamName(name string) string {
	c := camel(name)
	s := strings.ToLower(c[:1]) + c[1:]
	if keywords[s] || pkgNames[s] {
		s += "_"
	}
	return s
}

func lowerFirst(s string) string { return strings.ToLower(s[:1]) + s[1:] }

func writeDocComment(b *bytes.Buffer, d docs, indent string) {
	if d.Contents == "" {
		return
	}
	for _, line := range strings.Split(strings.TrimRight(d.Contents, "\n"), "\n") {
		fmt.Fprintf(b, "%s// %s\n", indent, line)
	}
}

// ---------------------------------------------------------------------------
// The generator.

type gen struct {
	res       *resolve
	root      string
	errTypes  map[int]bool // named types used as a function's error payload
	units     []*unit
	ifaceUnit map[int]int // interface -> unit
	worldUnit map[int]int // world -> the unit of its own functions and types
	// memberNames are the Go names of variant cases, enum cases and flags,
	// by type and WIT name (see nameMembers).
	memberNames map[int]map[string]string
}

// unit is what one generated package is generated from: an interface, or
// a world's own functions and types.
type unit struct {
	desc  string // for messages: "interface ns:pkg/name"
	name  string // the instance it is at run time; "" for a world's root
	dir   string // relative to the output directory
	pkg   string
	docs  docs
	types map[string]int
	// An interface's functions are both: Go may implement them, or call a
	// component's. A world's own imports are for Go to implement, and its
	// exports for Go to call.
	imports, exports map[string]function
	iface            bool
}

func (g *gen) pkgPath(pkg int) (name, version string) {
	name = g.res.Packages[pkg].Name
	if at := strings.IndexByte(name, '@'); at >= 0 {
		return name[:at], name[at:]
	}
	return name, ""
}

// goPkg is a WIT name as a Go package name.
func goPkg(name string) string {
	n := strings.ReplaceAll(name, "-", "")
	if token.IsKeyword(n) || gotypes.Universe.Lookup(n) != nil || n == "main" {
		n += "pkg"
	}
	return n
}

// nameMembers names each unit's variant cases, enum cases and flags: the
// type's name and the member's, such as ShapeCircle, unless that is
// already a name in the package, as record shape-circle's would be; then
// with "_" appended until it isn't. (WIT names have no "_".) Types keep
// their names: two types, or a type and a resource's generated names, that
// would have the same Go name are an error.
func (g *gen) nameMembers() error {
	for _, u := range g.units {
		taken := map[string]string{} // Go name -> what has it, for messages
		take := func(n, what string) error {
			if prev, ok := taken[n]; ok {
				return fmt.Errorf("%s: %s and %s would both be Go's %s", u.desc, prev, what, n)
			}
			taken[n] = what
			return nil
		}
		ids := sortedIDs(u.types)
		for _, id := range ids {
			wit := *g.res.Types[id].Name
			n := camel(wit)
			if err := take(n, "type "+wit); err != nil {
				return err
			}
			if g.kind(id).resource {
				for _, d := range []string{n + "Resource", "Wrap" + n} {
					if err := take(d, "resource "+wit+"'s "+d); err != nil {
						return err
					}
				}
			}
		}
		for _, id := range ids {
			k := g.kind(id)
			members := append(append([]string(nil), k.enum...), k.flags...)
			for _, c := range k.variant {
				members = append(members, c.Name)
			}
			if len(members) == 0 {
				continue
			}
			wit := *g.res.Types[id].Name
			names := map[string]string{}
			for _, c := range members {
				n := camel(wit) + camel(c)
				for taken[n] != "" {
					n += "_"
				}
				taken[n] = wit + "'s " + c
				names[c] = n
			}
			g.memberNames[id] = names
		}
	}
	return nil
}

func (g *gen) makeUnits() error {
	add := func(u *unit) int {
		g.units = append(g.units, u)
		return len(g.units) - 1
	}
	for id := range g.res.Interfaces {
		it := &g.res.Interfaces[id]
		if it.Name == nil {
			continue
		}
		pkg, ver := g.pkgPath(*it.Package)
		name := pkg + "/" + *it.Name + ver
		g.ifaceUnit[id] = add(&unit{
			desc: "interface " + name, name: name,
			dir: strings.ReplaceAll(pkg, ":", "/") + "/" + *it.Name, pkg: goPkg(*it.Name),
			docs: it.Docs, types: it.Types, imports: it.Functions, exports: it.Functions, iface: true,
		})
	}
	for wid := range g.res.Worlds {
		w := &g.res.Worlds[wid]
		pkg, _ := g.pkgPath(w.Package)
		wdir := strings.ReplaceAll(pkg, ":", "/") + "/" + w.Name
		root := &unit{
			desc: "world " + pkg + "/" + w.Name, dir: wdir, pkg: goPkg(w.Name), docs: w.Docs,
			types: map[string]int{}, imports: map[string]function{}, exports: map[string]function{},
		}
		for _, side := range []struct {
			items map[string]worldItem
			funcs map[string]function
		}{{w.Imports, root.imports}, {w.Exports, root.exports}} {
			for key, item := range side.items {
				switch {
				case item.Function != nil:
					side.funcs[key] = *item.Function
				case item.Type != nil:
					if o := g.res.Types[*item.Type].Owner.World; o != nil && *o == wid {
						root.types[key] = *item.Type
					}
				case item.Interface != nil:
					id := item.Interface.ID
					it := &g.res.Interfaces[id]
					if it.Name != nil {
						continue
					}
					// Declared inline: an interface named by its key.
					g.ifaceUnit[id] = add(&unit{
						desc: "interface " + key + " of world " + w.Name, name: key,
						dir: wdir + "/" + key, pkg: goPkg(key),
						docs: it.Docs, types: it.Types, imports: it.Functions, exports: it.Functions, iface: true,
					})
				}
			}
		}
		if len(root.types)+len(root.imports)+len(root.exports) > 0 {
			g.worldUnit[wid] = add(root)
		}
	}
	return nil
}

func (g *gen) kind(id int) kind {
	k, err := decodeKind(g.res.Types[id].Kind)
	if err != nil {
		panic(err)
	}
	return k
}

// resolveAlias follows type aliases.
func (g *gen) resolveAlias(t tref) tref {
	for t.prim == "" {
		k := g.kind(t.id)
		if k.alias == nil {
			break
		}
		t = *k.alias
	}
	return t
}

// resourceOf is the resource a handle's type index (possibly an alias)
// refers to.
func (g *gen) resourceOf(id int) int { return g.resolveAlias(tref{id: id}).id }

func (g *gen) findErrTypes() {
	for _, u := range g.units {
		for _, f := range allFuncs(u) {
			if f.Result == nil {
				continue
			}
			r := g.resolveAlias(*f.Result)
			if r.prim != "" {
				continue
			}
			if k := g.kind(r.id); k.result != nil && k.result[1] != nil {
				e := g.resolveAlias(*k.result[1])
				if e.prim == "" && g.res.Types[e.id].Name != nil {
					if ek := g.kind(e.id); ek.record != nil || ek.variant != nil || ek.enum != nil {
						g.errTypes[e.id] = true
					}
				}
			}
		}
	}
}

// allFuncs is u's functions, those Go implements and those it calls.
func allFuncs(u *unit) []function {
	var fs []function
	for _, f := range u.imports {
		fs = append(fs, f)
	}
	if !u.iface {
		for _, f := range u.exports {
			fs = append(fs, f)
		}
	}
	return fs
}

// file is one unit's generated package.
type file struct {
	g       *gen
	id      int // unit
	u       *unit
	hasCall bool // it calls exports: it has Pre and Instance
	imports map[string]string
	n       int // temporaries
	decls   bytes.Buffer
	helpers map[string]bool // generated helper names
	queue   []func()        // helpers to generate
	vars    map[string]string
	varDecl bytes.Buffer
}

func (g *gen) generateUnit(id int) ([]byte, error) {
	u := g.units[id]
	f := &file{g: g, id: id, u: u, hasCall: u.iface || len(u.exports) > 0,
		imports: map[string]string{}, helpers: map[string]bool{}, vars: map[string]string{}}
	src, err := f.generate()
	if err != nil {
		return nil, err
	}
	out, ferr := format.Source(src)
	if ferr != nil {
		return src, fmt.Errorf("%w (unformatted source written)", ferr)
	}
	return out, nil
}

func (f *file) tmp(prefix string) string {
	f.n++
	return fmt.Sprintf("%s_%d", prefix, f.n)
}

// qual qualifies a name defined in interface owner.
func (f *file) qual(owner int, name string) string {
	if owner == f.id {
		return name
	}
	ou := f.g.units[owner]
	path := f.g.root + "/" + ou.dir
	if a, ok := f.imports[path]; ok {
		return a + "." + name
	}
	taken := func(a string) bool {
		if keywords[a] {
			return true
		}
		for _, b := range f.imports {
			if a == b {
				return true
			}
		}
		return false
	}
	alias := ou.pkg
	if taken(alias) {
		// wasi:http/types as httptypes.
		parts := strings.Split(ou.dir, "/")
		if len(parts) >= 2 {
			alias = goPkg(parts[len(parts)-2]) + alias
		}
		for n := 2; taken(alias); n++ {
			alias = fmt.Sprintf("%s%d", ou.pkg, n)
		}
	}
	f.imports[path] = alias
	return alias + "." + name
}

// owner is the unit a named type belongs to.
func (f *file) owner(id int) int {
	td := &f.g.res.Types[id]
	if o := td.Owner.Interface; o != nil {
		if u, ok := f.g.ifaceUnit[*o]; ok {
			return u
		}
	}
	if o := td.Owner.World; o != nil {
		if u, ok := f.g.worldUnit[*o]; ok {
			return u
		}
	}
	panic(fmt.Sprintf("type %d has no owner", id))
}

func (f *file) named(id int) bool { return f.g.res.Types[id].Name != nil }

// goName is a named type's Go name, qualified.
func (f *file) goName(id int) string {
	return f.qual(f.owner(id), camel(*f.g.res.Types[id].Name))
}

var primGo = map[string]string{
	"bool": "bool", "s8": "int8", "u8": "uint8", "s16": "int16", "u16": "uint16", "s32": "int32",
	"u32": "uint32", "s64": "int64", "u64": "uint64", "f32": "float32", "f64": "float64",
	"char": "rune", "string": "string",
}

var primMethod = map[string]string{
	"bool": "Bool", "s8": "S8", "u8": "U8", "s16": "S16", "u16": "U16", "s32": "S32",
	"u32": "U32", "s64": "S64", "u64": "U64", "f32": "F32", "f64": "F64",
	"char": "Char", "string": "String",
}

var primDesc = map[string]string{
	"bool": "Bool", "s8": "S8", "u8": "U8", "s16": "S16", "u16": "U16", "s32": "S32",
	"u32": "U32", "s64": "S64", "u64": "U64", "f32": "F32", "f64": "F64",
	"char": "Char", "string": "String",
}

func packedPrim(p string) bool {
	switch p {
	case "s8", "u8", "s16", "u16", "s32", "u32", "s64", "u64", "f32", "f64":
		return true
	}
	return false
}

// goType is t's Go type.
func (f *file) goType(t tref) string {
	if t.prim != "" {
		return primGo[t.prim]
	}
	if f.named(t.id) {
		return f.goName(t.id)
	}
	return f.structural(f.g.kind(t.id))
}

// structural is the Go type of a kind that isn't a declared Go type.
func (f *file) structural(k kind) string {
	switch {
	case k.alias != nil:
		return f.goType(*k.alias)
	case k.list != nil:
		return "[]" + f.goType(*k.list)
	case k.option != nil:
		return "component.Option[" + f.goType(*k.option) + "]"
	case k.result != nil:
		return "component.Result[" + f.optGoType(k.result[0]) + ", " + f.optGoType(k.result[1]) + "]"
	case k.tuple != nil:
		return f.tupleType(k.tuple)
	case k.own != nil:
		return f.goType(tref{id: f.g.resourceOf(*k.own)})
	case k.borrow != nil:
		return f.goType(tref{id: f.g.resourceOf(*k.borrow)})
	}
	panic(fmt.Sprintf("unsupported type %+v", k))
}

func (f *file) optGoType(t *tref) string {
	if t == nil {
		return "struct{}"
	}
	return f.goType(*t)
}

func (f *file) tupleType(ts []tref) string {
	var b strings.Builder
	b.WriteString("struct {")
	for i, t := range ts {
		fmt.Fprintf(&b, " F%d %s;", i, f.goType(t))
	}
	b.WriteString(" }")
	return b.String()
}

// desc is a Go expression for t's types.Type.
func (f *file) desc(t tref) string {
	if t.prim != "" {
		return "types." + primDesc[t.prim]
	}
	k := f.g.kind(t.id)
	if k.alias != nil {
		return f.desc(*k.alias)
	}
	key := fmt.Sprintf("type%d", t.id)
	if v, ok := f.vars[key]; ok {
		return v
	}
	name := ""
	if f.named(t.id) {
		name = fmt.Sprintf("Name: %q, ", *f.g.res.Types[t.id].Name)
	}
	var e string
	switch {
	case k.record != nil:
		var ms []string
		for _, fl := range k.record {
			ms = append(ms, fmt.Sprintf("{Name: %q, Type: %s}", fl.Name, f.desc(fl.Type)))
		}
		e = "types.Record{" + name + "Fields: []types.Field{" + strings.Join(ms, ", ") + "}}"
	case k.variant != nil:
		var ms []string
		for _, c := range k.variant {
			if c.Type != nil {
				ms = append(ms, fmt.Sprintf("{Name: %q, Type: %s}", c.Name, f.desc(*c.Type)))
			} else {
				ms = append(ms, fmt.Sprintf("{Name: %q}", c.Name))
			}
		}
		e = "types.Variant{" + name + "Cases: []types.Case{" + strings.Join(ms, ", ") + "}}"
	case k.enum != nil:
		e = "types.Enum{" + name + "Cases: []string{" + quoteAll(k.enum) + "}}"
	case k.flags != nil:
		e = "types.Flags{" + name + "Flags: []string{" + quoteAll(k.flags) + "}}"
	case k.tuple != nil:
		var es []string
		for _, x := range k.tuple {
			es = append(es, f.desc(x))
		}
		e = "types.Tuple{Elems: []types.Type{" + strings.Join(es, ", ") + "}}"
	case k.list != nil:
		e = "types.List{Elem: " + f.desc(*k.list) + "}"
	case k.option != nil:
		e = "types.Option{Elem: " + f.desc(*k.option) + "}"
	case k.result != nil:
		var parts []string
		if k.result[0] != nil {
			parts = append(parts, "Ok: "+f.desc(*k.result[0]))
		}
		if k.result[1] != nil {
			parts = append(parts, "Err: "+f.desc(*k.result[1]))
		}
		e = "types.Result{" + strings.Join(parts, ", ") + "}"
	case k.own != nil:
		e = "types.Own{Resource: " + f.resourceVar(f.g.resourceOf(*k.own)) + "}"
	case k.borrow != nil:
		e = "types.Borrow{Resource: " + f.resourceVar(f.g.resourceOf(*k.borrow)) + "}"
	default:
		panic(fmt.Sprintf("unsupported type %s", f.g.res.Types[t.id].Kind))
	}
	f.vars[key] = key
	fmt.Fprintf(&f.varDecl, "\t%s types.Type = %s\n", key, e)
	return key
}

func quoteAll(ss []string) string {
	q := make([]string, len(ss))
	for i, s := range ss {
		q[i] = fmt.Sprintf("%q", s)
	}
	return strings.Join(q, ", ")
}

// layout is a variable holding t's *component.Layout.
func (f *file) layout(t tref) string {
	d := f.desc(t)
	key := "layout_" + strings.TrimPrefix(d, "types.")
	if v, ok := f.vars[key]; ok {
		return v
	}
	f.vars[key] = key
	fmt.Fprintf(&f.varDecl, "\t%s = component.LayoutOf(%s)\n", key, d)
	return key
}

func (f *file) resourceVar(res int) string {
	return f.qual(f.owner(res), camel(*f.g.res.Types[res].Name)+"Resource")
}

// ---------------------------------------------------------------------------
// Writing and reading values.

// put writes statements that write val, of type t, with writer w (a
// *component.Writer).
func (f *file) put(b *bytes.Buffer, t tref, val, w string) {
	if t.prim != "" {
		fmt.Fprintf(b, "%s.%s(%s)\n", w, primMethod[t.prim], val)
		return
	}
	k := f.g.kind(t.id)
	switch {
	case k.alias != nil:
		f.put(b, *k.alias, val, w)
	case k.record != nil, k.variant != nil:
		fmt.Fprintf(b, "%s(%s, %s)\n", f.putHelper(t.id), w, val)
	case k.enum != nil:
		fmt.Fprintf(b, "%s.Enum(uint32(%s), %d)\n", w, val, len(k.enum))
	case k.flags != nil:
		fmt.Fprintf(b, "%s.Flags(uint64(%s), %d)\n", w, val, len(k.flags))
	case k.tuple != nil:
		for i, x := range k.tuple {
			f.put(b, x, fmt.Sprintf("%s.F%d", val, i), w)
		}
	case k.list != nil:
		e := f.g.resolveAlias(*k.list)
		if e.prim != "" && packedPrim(e.prim) {
			fmt.Fprintf(b, "component.PutSlice(%s, %s)\n", w, val)
			return
		}
		ew, x := f.tmp("ew"), f.tmp("e")
		fmt.Fprintf(b, "{\n%sv := %s.List(%s, len(%s))\n%s := &%sv\nfor _, %s := range %s {\n", ew, w, f.layout(*k.list), val, ew, ew, x, val)
		f.put(b, *k.list, x, ew)
		b.WriteString("}\n}\n")
	case k.option != nil:
		l := f.layout(t)
		fmt.Fprintf(b, "if %s.Some {\n%s.Case(%s, 1)\n", val, w, l)
		f.put(b, *k.option, val+".Val", w)
		fmt.Fprintf(b, "%s.EndCase(%s, 1)\n} else {\n%s.Case(%s, 0)\n%s.EndCase(%s, 0)\n}\n", w, l, w, l, w, l)
	case k.result != nil:
		l := f.layout(t)
		fmt.Fprintf(b, "if %s.IsErr {\n%s.Case(%s, 1)\n", val, w, l)
		if k.result[1] != nil {
			f.put(b, *k.result[1], val+".Err", w)
		}
		fmt.Fprintf(b, "%s.EndCase(%s, 1)\n} else {\n%s.Case(%s, 0)\n", w, l, w, l)
		if k.result[0] != nil {
			f.put(b, *k.result[0], val+".Ok", w)
		}
		fmt.Fprintf(b, "%s.EndCase(%s, 0)\n}\n", w, l)
	case k.own != nil:
		fmt.Fprintf(b, "%s.Own(%s.Handle())\n", w, val)
	case k.borrow != nil:
		fmt.Fprintf(b, "%s.Borrow(%s.Handle())\n", w, val)
	default:
		panic(fmt.Sprintf("unsupported type %s", f.g.res.Types[t.id].Kind))
	}
}

// get writes statements that read a value of type t into lv with reader r
// (a *component.Reader).
func (f *file) get(b *bytes.Buffer, t tref, lv, r string) {
	if t.prim != "" {
		fmt.Fprintf(b, "%s = %s.%s()\n", lv, r, primMethod[t.prim])
		return
	}
	k := f.g.kind(t.id)
	switch {
	case k.alias != nil:
		f.get(b, *k.alias, lv, r)
	case k.record != nil, k.variant != nil:
		fmt.Fprintf(b, "%s = %s(%s)\n", lv, f.getHelper(t.id), r)
	case k.enum != nil:
		fmt.Fprintf(b, "%s = %s(%s.U32())\n", lv, f.goType(t), r)
	case k.flags != nil:
		fmt.Fprintf(b, "%s = %s(%s.U64())\n", lv, f.goType(t), r)
	case k.tuple != nil:
		for i, x := range k.tuple {
			f.get(b, x, fmt.Sprintf("%s.F%d", lv, i), r)
		}
	case k.list != nil:
		e := f.g.resolveAlias(*k.list)
		if e.prim != "" && packedPrim(e.prim) {
			fmt.Fprintf(b, "%s = component.Slice[%s](%s)\n", lv, primGo[e.prim], r)
			return
		}
		n, er, i := f.tmp("n"), f.tmp("er"), f.tmp("i")
		fmt.Fprintf(b, "{\n%s, %sv := %s.List(%s)\n%s := &%sv\n%s = make(%s, %s)\nfor %s := range %s {\n",
			n, er, r, f.layout(*k.list), er, er, lv, f.goType(t), n, i, lv)
		f.get(b, *k.list, lv+"["+i+"]", er)
		b.WriteString("}\n}\n")
	case k.option != nil:
		l, c := f.layout(t), f.tmp("c")
		fmt.Fprintf(b, "{\n%s := %s.Case(%s)\nif %s == 1 {\n%s.Some = true\n", c, r, l, c, lv)
		f.get(b, *k.option, lv+".Val", r)
		fmt.Fprintf(b, "}\n%s.EndCase(%s, %s)\n}\n", r, l, c)
	case k.result != nil:
		l, c := f.layout(t), f.tmp("c")
		fmt.Fprintf(b, "{\n%s := %s.Case(%s)\nif %s == 1 {\n%s.IsErr = true\n", c, r, l, c, lv)
		if k.result[1] != nil {
			f.get(b, *k.result[1], lv+".Err", r)
		}
		b.WriteString("} else {\n")
		if k.result[0] != nil {
			f.get(b, *k.result[0], lv+".Ok", r)
		}
		fmt.Fprintf(b, "}\n%s.EndCase(%s, %s)\n}\n", r, l, c)
	case k.own != nil:
		fmt.Fprintf(b, "%s = %s\n", lv, f.wrap(f.g.resourceOf(*k.own), r+".Own()"))
	case k.borrow != nil:
		fmt.Fprintf(b, "%s = %s\n", lv, f.wrap(f.g.resourceOf(*k.borrow), r+".Borrow()"))
	default:
		panic(fmt.Sprintf("unsupported type %s", f.g.res.Types[t.id].Kind))
	}
}

// wrap wraps handle expression h as resource res's Go type.
func (f *file) wrap(res int, h string) string {
	if f.owner(res) == f.id {
		return fmt.Sprintf("%s{h: %s}", camel(*f.g.res.Types[res].Name), h)
	}
	return fmt.Sprintf("%s(%s)", f.qual(f.owner(res), "Wrap"+camel(*f.g.res.Types[res].Name)), h)
}

func (f *file) putHelper(id int) string {
	name := fmt.Sprintf("putT%d", id)
	if !f.helpers[name] {
		f.helpers[name] = true
		f.queue = append(f.queue, func() {
			var b bytes.Buffer
			gt := f.goType(tref{id: id})
			fmt.Fprintf(&b, "func %s(w_ *component.Writer, v_ %s) {\n", name, gt)
			k := f.g.kind(id)
			if k.record != nil {
				for _, fl := range k.record {
					f.put(&b, fl.Type, "v_."+camel(fl.Name), "w_")
				}
			} else {
				l := f.layout(tref{id: id})
				payload := false
				for _, c := range k.variant {
					payload = payload || c.Type != nil
				}
				if payload {
					b.WriteString("switch x_ := v_.(type) {\n")
				} else {
					b.WriteString("switch v_.(type) {\n")
				}
				for i, c := range k.variant {
					fmt.Fprintf(&b, "case %s:\n%s.Case(%s, %d)\n", f.caseType(id, c.Name), "w_", l, i)
					if c.Type != nil {
						f.put(&b, *c.Type, "x_.Value", "w_")
					}
					fmt.Fprintf(&b, "w_.EndCase(%s, %d)\n", l, i)
				}
				fmt.Fprintf(&b, "default:\nw_.Fail(errors.New(%q))\n}\n", fmt.Sprintf("%s: nil or unknown %s", f.u.pkg, gt))
			}
			b.WriteString("}\n\n")
			f.decls.Write(b.Bytes())
		})
	}
	return name
}

func (f *file) getHelper(id int) string {
	name := fmt.Sprintf("getT%d", id)
	if !f.helpers[name] {
		f.helpers[name] = true
		f.queue = append(f.queue, func() {
			var b bytes.Buffer
			gt := f.goType(tref{id: id})
			fmt.Fprintf(&b, "func %s(r_ *component.Reader) %s {\nvar v_ %s\n", name, gt, gt)
			k := f.g.kind(id)
			if k.record != nil {
				for _, fl := range k.record {
					f.get(&b, fl.Type, "v_."+camel(fl.Name), "r_")
				}
			} else {
				l := f.layout(tref{id: id})
				fmt.Fprintf(&b, "c_ := r_.Case(%s)\nswitch c_ {\n", l)
				for i, c := range k.variant {
					ct := f.caseType(id, c.Name)
					fmt.Fprintf(&b, "case %d:\n", i)
					if c.Type != nil {
						fmt.Fprintf(&b, "var x_ %s\n", ct)
						f.get(&b, *c.Type, "x_.Value", "r_")
						b.WriteString("v_ = x_\n")
					} else {
						fmt.Fprintf(&b, "v_ = %s{}\n", ct)
					}
				}
				fmt.Fprintf(&b, "}\nr_.EndCase(%s, c_)\n", l)
			}
			b.WriteString("return v_\n}\n\n")
			f.decls.Write(b.Bytes())
		})
	}
	return name
}

// caseType is the Go type of a variant's case.
func (f *file) caseType(id int, c string) string {
	return f.qual(f.owner(id), f.g.memberNames[id][c])
}

// ---------------------------------------------------------------------------
// Declarations.

// reserved are the generated packages' own names, which WIT types mustn't
// take.
var reserved = map[string]bool{"Impl": true, "Define": true, "Pre": true, "NewPre": true, "Instance": true, "Bind": true}

func (f *file) typeDecls(b *bytes.Buffer) error {
	ids := sortedIDs(f.u.types)
	for _, id := range ids {
		if n := camel(*f.g.res.Types[id].Name); reserved[n] {
			return fmt.Errorf("type %s would be Go's %s, which the bindings use", *f.g.res.Types[id].Name, n)
		}
	}
	var registers []string
	for _, id := range ids {
		td := &f.g.res.Types[id]
		name := camel(*td.Name)
		k := f.g.kind(id)
		if !k.resource {
			writeDocComment(b, td.Docs, "")
		}
		switch {
		case k.alias != nil:
			target := f.g.resolveAlias(*k.alias)
			if target.prim == "" && f.g.kind(target.id).resource {
				fmt.Fprintf(b, "type %s = %s\n\n", name, f.goType(target))
				res := target.id
				fmt.Fprintf(b, "// %sResource is the %s resource type.\nvar %sResource = %s\n\n", name, *td.Name, name, f.resourceVar(res))
				continue
			}
			fmt.Fprintf(b, "type %s = %s\n\n", name, f.goType(*k.alias))
		case k.record != nil:
			fmt.Fprintf(b, "type %s struct {\n", name)
			for _, fl := range k.record {
				fmt.Fprintf(b, "\t%s %s\n", camel(fl.Name), f.goType(fl.Type))
			}
			b.WriteString("}\n\n")
			if f.g.errTypes[id] {
				fmt.Fprintf(b, "func (e %s) Error() string { return fmt.Sprintf(\"%s %%+v\", struct{ %s }(e)) }\n\n", name, *td.Name, f.fieldsOf(k.record))
			}
		case k.tuple != nil:
			fmt.Fprintf(b, "type %s = %s\n\n", name, f.tupleType(k.tuple))
		case k.list != nil, k.option != nil, k.result != nil, k.own != nil, k.borrow != nil:
			fmt.Fprintf(b, "type %s = %s\n\n", name, f.structural(k))
		case k.enum != nil:
			fmt.Fprintf(b, "type %s %s\n\nconst (\n", name, uintFor(len(k.enum)))
			for i, c := range k.enum {
				if i == 0 {
					fmt.Fprintf(b, "\t%s %s = iota\n", f.g.memberNames[id][c], name)
				} else {
					fmt.Fprintf(b, "\t%s\n", f.g.memberNames[id][c])
				}
			}
			b.WriteString(")\n\n")
			fmt.Fprintf(b, "var names%s = [...]string{%s}\n\n", name, quoteAll(k.enum))
			fmt.Fprintf(b, "func (e %s) String() string {\nif int(e) < len(names%s) {\nreturn names%s[e]\n}\nreturn fmt.Sprintf(\"%s(%%d)\", uint32(e))\n}\n\n", name, name, name, *td.Name)
			if f.g.errTypes[id] {
				fmt.Fprintf(b, "func (e %s) Error() string { return \"%s: \" + e.String() }\n\n", name, *td.Name)
			}
		case k.flags != nil:
			if len(k.flags) > 64 {
				panic("flags with more than 64 flags are not supported")
			}
			fmt.Fprintf(b, "type %s %s\n\nconst (\n", name, flagsUint(len(k.flags)))
			for i, c := range k.flags {
				if i == 0 {
					fmt.Fprintf(b, "\t%s %s = 1 << iota\n", f.g.memberNames[id][c], name)
				} else {
					fmt.Fprintf(b, "\t%s\n", f.g.memberNames[id][c])
				}
			}
			b.WriteString(")\n\n")
		case k.variant != nil:
			embed := ""
			if f.g.errTypes[id] {
				embed = "; error"
			}
			fmt.Fprintf(b, "// %s is variant %s: one of", name, *td.Name)
			for i, c := range k.variant {
				if i > 0 {
					b.WriteString(",")
				}
				fmt.Fprintf(b, " %s", f.g.memberNames[id][c.Name])
			}
			fmt.Fprintf(b, ".\ntype %s interface{ is%s()%s }\n\n", name, name, embed)
			var cases []string
			for _, c := range k.variant {
				cn := f.g.memberNames[id][c.Name]
				if c.Type != nil {
					fmt.Fprintf(b, "type %s struct{ Value %s }\n", cn, f.goType(*c.Type))
				} else {
					fmt.Fprintf(b, "type %s struct{}\n", cn)
				}
				fmt.Fprintf(b, "func (%s) is%s() {}\n", cn, name)
				if f.g.errTypes[id] {
					if c.Type != nil {
						fmt.Fprintf(b, "func (e %s) Error() string { return fmt.Sprintf(\"%s.%s(%%v)\", e.Value) }\n", cn, *td.Name, c.Name)
					} else {
						fmt.Fprintf(b, "func (e %s) Error() string { return \"%s.%s\" }\n", cn, *td.Name, c.Name)
					}
				}
				b.WriteString("\n")
				cases = append(cases, cn+"{}")
			}
			registers = append(registers, fmt.Sprintf("component.RegisterVariant[%s](%s)", name, strings.Join(cases, ", ")))
		case k.resource:
			f.resourceDecl(b, id)
			registers = append(registers, fmt.Sprintf("component.RegisterHandle(Wrap%s, %s.Handle)", name, name))
		default:
			panic(fmt.Sprintf("unsupported named type %s: %s", *td.Name, td.Kind))
		}
	}
	if len(registers) > 0 {
		b.WriteString("func init() {\n")
		for _, r := range registers {
			b.WriteString("\t" + r + "\n")
		}
		b.WriteString("}\n\n")
	}
	return nil
}

func (f *file) fieldsOf(fields []param) string {
	var parts []string
	for _, fl := range fields {
		parts = append(parts, camel(fl.Name)+" "+f.goType(fl.Type))
	}
	return strings.Join(parts, "; ")
}

func flagsUint(n int) string {
	switch {
	case n <= 8:
		return "uint8"
	case n <= 16:
		return "uint16"
	case n <= 32:
		return "uint32"
	}
	return "uint64"
}

func uintFor(max int) string {
	switch {
	case max <= 0xff:
		return "uint8"
	case max <= 0xffff:
		return "uint16"
	case max <= 0xffffffff:
		return "uint32"
	}
	return "uint64"
}

func sortedIDs(m map[string]int) []int {
	ids := make([]int, 0, len(m))
	for _, id := range m {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	return ids
}

// funcInfo is a function, classified.
type funcInfo struct {
	f       function
	set     string // the package's arrays: set+"Names", set+"Types"
	index   int    // in them
	kind    string // freestanding, method, constructor, static
	res     int    // the resource of a method, constructor or static
	goName  string // Impl's and Instance's method name
	resName string // the resource's Go name
	method  string // a method's or static's name, Go
}

func (f *file) funcs(m map[string]function, set string) ([]funcInfo, error) {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	var fs []funcInfo
	for i, n := range names {
		fn := m[n]
		fi := funcInfo{f: fn, set: set, index: i, res: -1}
		var s string
		if json.Unmarshal(fn.Kind, &s) == nil {
			if s != "freestanding" {
				return nil, fmt.Errorf("%s: unsupported function kind %s", n, s)
			}
			fi.kind = "freestanding"
			fi.goName = camel(n)
			if fi.goName == "Instance" { // the method returning the instance
				fi.goName += "_"
			}
		} else {
			var m map[string]int
			if err := json.Unmarshal(fn.Kind, &m); err != nil {
				return nil, fmt.Errorf("%s: unsupported function kind %s", n, fn.Kind)
			}
			for k, v := range m {
				fi.kind, fi.res = k, f.g.resourceOf(v)
			}
			fi.resName = camel(*f.g.res.Types[fi.res].Name)
			short := n[strings.IndexByte(n, ']')+1:]
			if dot := strings.IndexByte(short, '.'); dot >= 0 {
				fi.method = camel(short[dot+1:])
			}
			switch fi.kind {
			case "constructor":
				fi.goName = "New" + fi.resName
			case "method":
				fi.goName = fi.method
				if fi.goName == "Handle" || fi.goName == "Impl" || fi.goName == "Close" {
					fi.goName += "_"
				}
			case "static":
				fi.goName = fi.resName + fi.method
			default:
				return nil, fmt.Errorf("%s: unsupported function kind %s", n, fi.kind)
			}
		}
		fs = append(fs, fi)
	}
	return fs, nil
}

// shape describes a function's result in Go.
type shape struct {
	none    bool
	result  *[2]*tref // a top-level result<T, E>
	results []tref    // the values: T's, a tuple's elements, or the result
	tref    tref      // the whole result
}

func (f *file) shapeOf(fn function) shape {
	if fn.Result == nil {
		return shape{none: true}
	}
	sh := shape{tref: *fn.Result}
	r := f.g.resolveAlias(*fn.Result)
	if r.prim == "" {
		k := f.g.kind(r.id)
		if k.result != nil && !f.named(r.id) {
			sh.result = k.result
			if k.result[0] != nil {
				sh.results = f.split(*k.result[0])
			}
			return sh
		}
	}
	sh.results = f.split(*fn.Result)
	return sh
}

// split is a result's Go values: one per element of an unnamed tuple.
func (f *file) split(t tref) []tref {
	r := f.g.resolveAlias(t)
	if r.prim == "" && !f.named(r.id) {
		if k := f.g.kind(r.id); k.tuple != nil {
			return k.tuple
		}
	}
	return []tref{t}
}

// isInterface reports whether t's Go type is an interface: a variant's.
func (f *file) isInterface(t tref) bool {
	r := f.g.resolveAlias(t)
	return r.prim == "" && f.named(r.id) && f.g.kind(r.id).variant != nil
}

// errValue is an expression of the error a caller gets for the err case
// with payload v, of type e (nil for none).
func (f *file) errValue(e *tref, v string) string {
	eg, wrapped := f.errGo(e)
	switch {
	case e == nil:
		return eg + "{}"
	case wrapped:
		return eg + "{Value: " + v + "}"
	}
	return v
}

// errGo is the Go type an err payload e (nil for none) travels as, and
// whether it's wrapped in component.Error.
func (f *file) errGo(e *tref) (string, bool) {
	if e == nil {
		return "component.Error[struct{}]", true
	}
	r := f.g.resolveAlias(*e)
	if r.prim == "" && f.g.errTypes[r.id] {
		return f.goType(*e), false
	}
	return "component.Error[" + f.goType(*e) + "]", true
}

// funcTypes declares a function set's names and types.
func (f *file) funcTypes(b *bytes.Buffer, fs []funcInfo, set string) {
	fmt.Fprintf(b, "var %sNames = [...]string{", set)
	for _, fi := range fs {
		fmt.Fprintf(b, "%q, ", fi.f.Name)
	}
	fmt.Fprintf(b, "}\n\nvar %sTypes = [...]*types.Func{\n", set)
	for _, fi := range fs {
		var ps []string
		for _, p := range fi.f.Params {
			ps = append(ps, fmt.Sprintf("{Name: %q, Type: %s}", p.Name, f.desc(p.Type)))
		}
		rs := ""
		if fi.f.Result != nil {
			rs = ", Result: " + f.desc(*fi.f.Result)
		}
		fmt.Fprintf(b, "\t{Params: []types.Param{%s}%s},\n", strings.Join(ps, ", "), rs)
	}
	b.WriteString("}\n\n")
}

func (f *file) generate() ([]byte, error) {
	u := f.u
	defSet, callSet := "func", "func"
	if !u.iface {
		defSet, callSet = "import", "export"
	}
	defs, err := f.funcs(u.imports, defSet)
	if err != nil {
		return nil, err
	}
	calls := defs
	if !u.iface {
		if calls, err = f.funcs(u.exports, callSet); err != nil {
			return nil, err
		}
	}
	var body bytes.Buffer
	if err := f.typeDecls(&body); err != nil {
		return nil, err
	}

	var ft bytes.Buffer
	hasDefine := u.iface || len(defs) > 0 || f.hasResources()
	if hasDefine {
		f.funcTypes(&ft, defs, defSet)
	}
	if f.hasCall && !u.iface {
		f.funcTypes(&ft, calls, callSet)
	}

	f.resourceMethods(&body, defs)
	if hasDefine {
		f.implDecls(&body, defs)
		f.defineDecl(&body, defs)
	}
	if f.hasCall {
		f.callDecls(&body, calls)
	}

	for len(f.queue) > 0 {
		q := f.queue[0]
		f.queue = f.queue[1:]
		q()
	}

	var out bytes.Buffer
	fmt.Fprintf(&out, "// Code generated by witgen from %s. DO NOT EDIT.\n\n", u.desc)
	writeDocComment(&out, u.docs, "")
	fmt.Fprintf(&out, "package %s\n\n", u.pkg)
	all := body.String() + ft.String() + f.decls.String() + f.varDecl.String()
	out.WriteString("import (\n")
	for _, std := range []string{"context", "errors", "fmt"} {
		if strings.Contains(all, std+".") {
			fmt.Fprintf(&out, "\t%q\n", std)
		}
	}
	out.WriteString("\n")
	if strings.Contains(all, "watigo.") {
		fmt.Fprintf(&out, "\t%q\n", watigoPath)
	}
	fmt.Fprintf(&out, "\t%q\n", componentPath)
	if strings.Contains(all, "types.") {
		fmt.Fprintf(&out, "\t%q\n", typesPath)
	}
	paths := make([]string, 0, len(f.imports))
	for p := range f.imports {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		fmt.Fprintf(&out, "\t%s %q\n", f.imports[p], p)
	}
	out.WriteString(")\n\n")
	if u.name == "" {
		out.WriteString("// iface_ is the instance the functions are in: the component's root.\n")
	}
	fmt.Fprintf(&out, "const iface_ = %q\n\n", u.name)
	out.Write(body.Bytes())
	out.Write(ft.Bytes())
	out.Write(f.decls.Bytes())
	if f.varDecl.Len() > 0 {
		out.WriteString("var (\n")
		out.Write(f.varDecl.Bytes())
		out.WriteString(")\n")
	}
	return out.Bytes(), nil
}

// resources are the resources the unit declares.
func (f *file) resources() []int {
	var rs []int
	for _, id := range sortedIDs(f.u.types) {
		if f.g.kind(id).resource {
			rs = append(rs, id)
		}
	}
	return rs
}

func (f *file) hasResources() bool { return len(f.resources()) > 0 }

// resourceDecl declares resource id's Go type.
func (f *file) resourceDecl(b *bytes.Buffer, id int) {
	td := &f.g.res.Types[id]
	name := camel(*td.Name)
	if f.u.iface {
		fmt.Fprintf(b, `// %[1]sResource is the %[2]s resource type when Go implements it. A
// component that implements %[2]s has its own type: see Pre.%[1]sResource.
var %[1]sResource = &types.Resource{Name: %[2]q}

`, name, *td.Name)
	} else {
		fmt.Fprintf(b, "// %[1]sResource is the %[2]s resource type, implemented in Go.\nvar %[1]sResource = &types.Resource{Name: %[2]q}\n\n", name, *td.Name)
	}
	writeDocComment(b, td.Docs, "")
	if td.Docs.Contents != "" {
		b.WriteString("//\n")
	}
	impl := "Go"
	if f.u.iface {
		impl = "Go or by a component"
	}
	fmt.Fprintf(b, `// %[1]s is resource %[2]s, implemented in %[3]s. Like a
// component.Handle, it is a small value whose copies are the same resource;
// the zero %[1]s is no resource.
type %[1]s struct{ h component.Handle }

// New%[1]s makes a resource %[2]s implemented by impl.
func New%[1]s(impl %[1]sImpl) %[1]s {
	return %[1]s{h: component.NewResource(%[1]sResource, impl)}
}

// Wrap%[1]s wraps a handle to resource %[2]s.
func Wrap%[1]s(h component.Handle) %[1]s { return %[1]s{h: h} }

// Handle is the resource's handle.
func (x %[1]s) Handle() component.Handle { return x.h }

// IsZero reports whether x is the zero %[1]s: no resource.
func (x %[1]s) IsZero() bool { return x.h.IsZero() }

// Impl is the Go implementation, or nil if a component implements it.
func (x %[1]s) Impl() %[1]sImpl {
	impl, _ := x.h.Impl().(%[1]sImpl)
	return impl
}

// Close drops the resource, if it is owned: a guest's destructor runs
// under ctx.
func (x %[1]s) Close(ctx context.Context) error { return x.h.Close(ctx) }

`, name, *td.Name, impl)
	if f.u.iface {
		fmt.Fprintf(b, `// bindings is the bindings of the instance implementing x.
func (x %[1]s) bindings() (*Instance, error) {
	inst := x.h.Instance()
	if inst == nil {
		if x.h.IsZero() {
			return nil, errors.New("%[3]s: zero %[2]s")
		}
		return nil, fmt.Errorf("%[3]s: %[2]s implemented by %%T, not a %[1]sImpl", x.h.Impl())
	}
	return Bind(inst)
}

`, name, *td.Name, f.u.pkg)
	}
}

// signature returns a function's Go parameters (without self) and results,
// for the Impl (impl) or the calling side.
func (f *file) signature(fi funcInfo, impl bool) (params, results string) {
	var ps []string
	for i, p := range fi.f.Params {
		if fi.kind == "method" && i == 0 {
			continue
		}
		ps = append(ps, goParamName(p.Name)+" "+f.goType(p.Type))
	}
	sh := f.shapeOf(fi.f)
	var rs []string
	if impl && fi.kind == "constructor" && f.isOwnOf(sh, fi.res) {
		return strings.Join(ps, ", "), fi.resName + "Impl"
	}
	if impl && sh.result != nil {
		return strings.Join(ps, ", "), f.implResult(sh)
	}
	for _, r := range sh.results {
		rs = append(rs, f.goType(r))
	}
	if !impl {
		rs = append(rs, "error")
	}
	switch len(rs) {
	case 0:
		return strings.Join(ps, ", "), ""
	case 1:
		return strings.Join(ps, ", "), rs[0]
	}
	return strings.Join(ps, ", "), "(" + strings.Join(rs, ", ") + ")"
}

// implResult is the Go type an Impl returns a top-level result as: a
// component.Result, with struct{} for a missing case's value, or for a
// bare result, a bool, true for ok.
func (f *file) implResult(sh shape) string {
	ok, e := sh.result[0], sh.result[1]
	if ok == nil && e == nil {
		return "bool"
	}
	return "component.Result[" + f.goTypeOr(ok) + ", " + f.goTypeOr(e) + "]"
}

// goTypeOr is t's Go type, or struct{} for none.
func (f *file) goTypeOr(t *tref) string {
	if t == nil {
		return "struct{}"
	}
	return f.goType(*t)
}

// okValues are the expressions of a result's T's values, from ok, a T:
// its elements, if it's an unnamed tuple split into several values.
func (f *file) okValues(sh shape, ok string) []string {
	if parts := f.split(*sh.result[0]); len(parts) == 1 && parts[0] == *sh.result[0] {
		return []string{ok}
	}
	var vs []string
	for i := range sh.results {
		vs = append(vs, fmt.Sprintf("%s.F%d", ok, i))
	}
	return vs
}

// withCtx is a parameter list with the call's context first: every call
// into the guest, and every call of a Go implementation, takes one.
func withCtx(params string) string {
	if params == "" {
		return "ctx context.Context"
	}
	return "ctx context.Context, " + params
}

func (f *file) isOwnOf(sh shape, res int) bool {
	if sh.result != nil || len(sh.results) != 1 {
		return false
	}
	r := f.g.resolveAlias(sh.results[0])
	if r.prim != "" {
		return false
	}
	k := f.g.kind(r.id)
	return k.own != nil && f.g.resourceOf(*k.own) == res
}

func (f *file) implDecls(b *bytes.Buffer, fs []funcInfo) {
	b.WriteString("// Impl is what a Go implementation of the interface provides. Resources'\n// methods are on their own Impl interfaces. Panicking traps the guest.\ntype Impl interface {\n")
	for _, fi := range fs {
		if fi.kind == "method" {
			continue
		}
		writeDocComment(b, fi.f.Docs, "\t")
		p, r := f.signature(fi, true)
		fmt.Fprintf(b, "\t%s(%s) %s\n", fi.goName, withCtx(p), r)
	}
	b.WriteString("}\n\n")
	for _, id := range f.resources() {
		name := camel(*f.g.res.Types[id].Name)
		fmt.Fprintf(b, "// %sImpl is a Go implementation of %s. It may also have a Drop method,\n// which runs when the resource is dropped.\ntype %sImpl interface {\n", name, *f.g.res.Types[id].Name, name)
		for _, fi := range fs {
			if fi.kind == "method" && fi.res == id {
				writeDocComment(b, fi.f.Docs, "\t")
				p, r := f.signature(fi, true)
				fmt.Fprintf(b, "\t%s(%s) %s\n", fi.goName, withCtx(p), r)
			}
		}
		b.WriteString("}\n\n")
	}
}

// defineDecl declares Define, which defines the interface in a linker.
func (f *file) defineDecl(b *bytes.Buffer, fs []funcInfo) {
	what := "the interface"
	if !f.u.iface {
		what = "the world's imports"
	}
	fmt.Fprintf(b, "// Define defines %s in l, implemented in Go. get returns the\n// implementation for a store, such as a watigo.Local's Get.\nfunc Define[I_ Impl](l_ *component.Linker, get_ func(*watigo.Store) I_) error {\n", what)
	// Calls through Impl: a method of a type parameter that is an
	// interface type looks up its itab on every call.
	for _, fi := range fs {
		if fi.kind != "method" { // methods call their resource
			b.WriteString("getImpl_, ok_ := any(get_).(func(*watigo.Store) Impl)\nif !ok_ {\ngetImpl_ = func(s_ *watigo.Store) Impl { return get_(s_) }\n}\n")
			break
		}
	}
	for _, id := range f.resources() {
		fmt.Fprintf(b, "if err_ := l_.DefineResource(iface_, %sResource); err_ != nil {\nreturn err_\n}\n", camel(*f.g.res.Types[id].Name))
	}
	for _, fi := range fs {
		fmt.Fprintf(b, "if err_ := l_.DefineFunc(iface_, %sNames[%d], %sTypes[%d], func(ctx_ context.Context, h_ *component.HostCall) error {\n", fi.set, fi.index, fi.set, fi.index)
		f.hostBody(b, fi)
		b.WriteString("}); err_ != nil {\nreturn err_\n}\n")
	}
	b.WriteString("return nil\n}\n\n")
}

func (f *file) hostBody(b *bytes.Buffer, fi funcInfo) {
	var args []string
	if len(fi.f.Params) > 0 {
		b.WriteString("rv_ := h_.Args()\nr_ := &rv_\n")
	}
	for i, p := range fi.f.Params {
		if fi.kind == "method" && i == 0 {
			// self, a borrow: only its implementation is needed, so no
			// Handle is made for it.
			fmt.Fprintf(b, "self_, _ := r_.BorrowImpl().(%sImpl)\n", fi.resName)
			continue
		}
		v := fmt.Sprintf("p%d_", i)
		fmt.Fprintf(b, "var %s %s\n", v, f.goType(p.Type))
		f.get(b, p.Type, v, "r_")
		args = append(args, v)
	}
	if len(fi.f.Params) > 0 {
		b.WriteString("if err_ := r_.Err(); err_ != nil {\nreturn err_\n}\n")
	}
	recv := "getImpl_(h_.Store())"
	if fi.kind == "method" {
		fmt.Fprintf(b, "if self_ == nil {\nreturn errors.New(%q)\n}\n", fmt.Sprintf("%s: %s is not implemented in Go", f.u.pkg, fi.f.Name))
		recv = "self_"
	}
	call := fmt.Sprintf("%s.%s(%s)", recv, fi.goName, strings.Join(append([]string{"ctx_"}, args...), ", "))
	sh := f.shapeOf(fi.f)
	if fi.kind == "constructor" && f.isOwnOf(sh, fi.res) {
		fmt.Fprintf(b, "impl_ := %s\nwv_ := h_.Results()\nw_ := &wv_\nw_.Own(component.NewResource(%sResource, impl_))\nreturn w_.Err()\n", call, fi.resName)
		return
	}
	if sh.result != nil {
		// A component.Result, or for a bare result, a bool: true for ok.
		l := f.layout(sh.tref)
		isErr, okVal, errVal := "res_.IsErr", "res_.Ok", "res_.Err"
		if sh.result[0] == nil && sh.result[1] == nil {
			isErr = "!res_"
		}
		fmt.Fprintf(b, "res_ := %s\nwv_ := h_.Results()\nw_ := &wv_\nif %s {\nw_.Case(%s, 1)\n", call, isErr, l)
		if e := sh.result[1]; e != nil {
			f.put(b, *e, errVal, "w_")
		}
		fmt.Fprintf(b, "w_.EndCase(%s, 1)\nreturn w_.Err()\n}\nw_.Case(%s, 0)\n", l, l)
		if ok := sh.result[0]; ok != nil {
			f.put(b, *ok, okVal, "w_")
		}
		fmt.Fprintf(b, "w_.EndCase(%s, 0)\nreturn w_.Err()\n", l)
		return
	}
	var vs []string
	for i := range sh.results {
		vs = append(vs, fmt.Sprintf("v%d_", i))
	}
	if len(vs) == 0 {
		b.WriteString(call + "\nreturn nil\n")
		return
	}
	fmt.Fprintf(b, "%s := %s\nwv_ := h_.Results()\nw_ := &wv_\n", strings.Join(vs, ", "), call)
	f.putValues(b, sh, "w_")
	b.WriteString("return w_.Err()\n")
}

// putValues writes the result values v0_, v1_, ...
func (f *file) putValues(b *bytes.Buffer, sh shape, w string) {
	for i, r := range sh.results {
		f.put(b, r, fmt.Sprintf("v%d_", i), w)
	}
}

// resourceMethods declares the resources' methods, which call the Go
// implementation or, in an interface, the component's.
func (f *file) resourceMethods(b *bytes.Buffer, fs []funcInfo) {
	for _, fi := range fs {
		if fi.kind != "method" {
			continue
		}
		sh := f.shapeOf(fi.f)
		p, r := f.signature(fi, false)
		var argNames []string
		for i, pp := range fi.f.Params {
			if i > 0 {
				argNames = append(argNames, goParamName(pp.Name))
			}
		}
		writeDocComment(b, fi.f.Docs, "")
		fmt.Fprintf(b, "func (self_ %s) %s(%s) %s {\n", fi.resName, fi.goName, withCtx(p), r)
		var zs []string
		for i, rt := range sh.results {
			fmt.Fprintf(b, "var z%d_ %s\n", i, f.goType(rt))
			zs = append(zs, fmt.Sprintf("z%d_", i))
		}
		ret := func(e string) string { return strings.Join(append(append([]string{}, zs...), e), ", ") }
		b.WriteString("if impl_ := self_.Impl(); impl_ != nil {\n")
		implCall := fmt.Sprintf("impl_.%s(%s)", fi.goName, strings.Join(append([]string{"ctx"}, argNames...), ", "))
		switch {
		case sh.result != nil:
			// The Impl says which case it is; a caller gets the err case
			// as an error.
			e := sh.result[1]
			isErr := "res_.IsErr"
			if sh.result[0] == nil && e == nil {
				isErr = "!res_"
			}
			fmt.Fprintf(b, "res_ := %s\nif %s {\n", implCall, isErr)
			if e != nil && f.isInterface(*e) {
				fmt.Fprintf(b, "if res_.Err == nil {\nreturn %s\n}\n", ret(fmt.Sprintf("errors.New(%q)", f.u.pkg+": "+fi.f.Name+": the err case has no value")))
			}
			vs := []string{}
			if sh.result[0] != nil {
				vs = f.okValues(sh, "res_.Ok")
			}
			fmt.Fprintf(b, "return %s\n}\nreturn %s\n", ret(f.errValue(e, "res_.Err")), strings.Join(append(vs, "nil"), ", "))
		case len(zs) == 0:
			fmt.Fprintf(b, "%s\nreturn nil\n", implCall)
		default:
			fmt.Fprintf(b, "%s = %s\nreturn %s\n", strings.Join(zs, ", "), implCall, ret("nil"))
		}
		b.WriteString("}\n")
		if f.u.iface {
			fmt.Fprintf(b, "b_, err_ := self_.bindings()\nif err_ != nil {\nreturn %s\n}\n", ret("err_"))
			fmt.Fprintf(b, "return b_.%s(%s)\n}\n\n", lowerFirst(fi.resName)+fi.method, strings.Join(append([]string{"ctx", "self_"}, argNames...), ", "))
		} else {
			fmt.Fprintf(b, "return %s\n}\n\n", ret(fmt.Sprintf("errors.New(%q)", f.u.pkg+": "+fi.f.Name+": the resource is not implemented in Go")))
		}
	}
}

// callDecls declares Pre, Instance, Bind and the calls.
func (f *file) callDecls(b *bytes.Buffer, fs []funcInfo) {
	what := "interface's exports"
	if !f.u.iface {
		what = "world's exported functions"
	}
	set := "func"
	if !f.u.iface {
		set = "export"
	}
	fmt.Fprintf(b, `// Pre is the %[2]s, looked up and type-checked once per
// pre-instantiated component.
type Pre struct {
	pre *component.InstancePre
	f   [%[1]d]*component.FuncIndex
}

// NewPre looks up and checks the %[2]s in pre.
func NewPre(pre *component.InstancePre) (*Pre, error) {
	p_ := &Pre{pre: pre}
	for k_, name_ := range %[3]sNames {
		x_, err_ := pre.Func(iface_, name_)
		if err_ != nil {
			return nil, err_
		}
		if err_ := x_.Check(%[3]sTypes[k_]); err_ != nil {
			return nil, fmt.Errorf("%%s: %%w", name_, err_)
		}
		p_.f[k_] = x_
	}
	return p_, nil
}

// Instance is the %[2]s in one instance.
type Instance struct {
	inst *component.Instance
	f    [%[1]d]*component.Func
}

// Bind binds the exports in inst, an instance of the component p was made
// from.
func (p_ *Pre) Bind(inst *component.Instance) *Instance {
	ix_ := &Instance{inst: inst}
	for k_, x_ := range p_.f {
		ix_.f[k_] = inst.FuncAt(x_)
	}
	return ix_
}

type bindingsKey_ struct{}

// Bind binds the %[2]s in inst: NewPre, once per
// InstancePre, and Pre.Bind, once per instance.
func Bind(inst *component.Instance) (*Instance, error) {
	v_, err_ := inst.Bindings(bindingsKey_{}, func(inst *component.Instance) (any, error) {
		p_, err_ := inst.Pre().Bindings(bindingsKey_{}, func(pre *component.InstancePre) (any, error) { return NewPre(pre) })
		if err_ != nil {
			return nil, err_
		}
		return p_.(*Pre).Bind(inst), nil
	})
	if err_ != nil {
		return nil, err_
	}
	return v_.(*Instance), nil
}

// Instance is the component instance.
func (ix_ *Instance) Instance() *component.Instance { return ix_.inst }

`, len(fs), what, set)
	if f.u.iface {
		for _, id := range f.resources() {
			td := &f.g.res.Types[id]
			fmt.Fprintf(b, `// %[1]sResource is the type of resource %[2]s that the component
// implements: handles from its instances have it. It is %[1]sResource if
// the component re-exports Go's.
func (p_ *Pre) %[1]sResource() (*types.Resource, error) {
	return p_.pre.Resource(iface_, %[2]q)
}

`, camel(*td.Name), *td.Name)
		}
	}
	for _, fi := range fs {
		params, results := f.signature(fi, false)
		sh := f.shapeOf(fi.f)
		name := fi.goName
		if fi.kind == "method" {
			name = lowerFirst(fi.resName) + fi.method
			self := "self_ " + fi.resName
			if params == "" {
				params = self
			} else {
				params = self + ", " + params
			}
		} else {
			writeDocComment(b, fi.f.Docs, "")
		}
		fmt.Fprintf(b, "func (ix_ *Instance) %s(%s) %s {\n", name, withCtx(params), results)
		f.callBody(b, fi, sh)
		b.WriteString("}\n\n")
	}
}

func (f *file) callBody(b *bytes.Buffer, fi funcInfo, sh shape) {
	var zs []string
	for i, r := range sh.results {
		fmt.Fprintf(b, "var v%d_ %s\n", i, f.goType(r))
		zs = append(zs, fmt.Sprintf("v%d_", i))
	}
	ret := func(e string) string { return strings.Join(append(append([]string{}, zs...), e), ", ") }
	fmt.Fprintf(b, "fr_, err_ := ix_.f[%d].Begin()\nif err_ != nil {\nreturn %s\n}\n", fi.index, ret("err_"))
	if len(fi.f.Params) > 0 {
		b.WriteString("wv_ := fr_.Args()\nw_ := &wv_\n")
		for i, p := range fi.f.Params {
			name := goParamName(p.Name)
			if fi.kind == "method" && i == 0 {
				name = "self_"
			}
			f.put(b, p.Type, name, "w_")
		}
	}
	fmt.Fprintf(b, "if err_ := fr_.Call(ctx); err_ != nil {\nreturn %s\n}\n", ret("err_"))
	if sh.none {
		b.WriteString("return nil\n")
		return
	}
	b.WriteString("rv_ := fr_.Results()\nr_ := &rv_\n")
	if sh.result != nil {
		l := f.layout(sh.tref)
		eg, wrapped := f.errGo(sh.result[1])
		fmt.Fprintf(b, "if c_ := r_.Case(%s); c_ == 1 {\nvar e_ %s\n", l, eg)
		if sh.result[1] != nil {
			lv := "e_"
			if wrapped {
				lv = "e_.Value"
			}
			f.get(b, *sh.result[1], lv, "r_")
		}
		fmt.Fprintf(b, "r_.EndCase(%s, c_)\nif err_ := r_.Err(); err_ != nil {\nreturn %s\n}\nreturn %s\n}\n", l, ret("err_"), ret("e_"))
		for i, r := range sh.results {
			f.get(b, r, fmt.Sprintf("v%d_", i), "r_")
		}
		fmt.Fprintf(b, "r_.EndCase(%s, 0)\n", l)
	} else {
		for i, r := range sh.results {
			f.get(b, r, fmt.Sprintf("v%d_", i), "r_")
		}
	}
	fmt.Fprintf(b, "return %s\n", ret("r_.Err()"))
}
