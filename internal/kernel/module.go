// Package kernel implements the closed, fail-closed allow-list judgement for logic and pure
// packages, together with the call classification and effect inference the viewer shares with it.
package kernel

import (
	"cmp"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/local/goscope/internal/config"
	"github.com/local/goscope/internal/loader"
)

// Role states which discipline governs a package.
type Role int

const (
	// RoleOutside packages are neither governed nor trusted: calling into them is unknown.
	RoleOutside Role = iota
	// RoleLogic packages obey the closed allow-list kernel.
	RoleLogic
	// RolePure packages hold side-effect-free leaves.
	RolePure
)

// Func is one indexed function or method declaration of the module.
//
//goscope:partial
type Func struct {
	Key  string
	Rel  string // module-relative package path
	Name string // "Name" or "(Recv).Name"
	Obj  *types.Func
	Decl *ast.FuncDecl
	File *ast.File
	Pkg  *packages.Package
}

// ID is the stable, position-independent identity of the function.
func (f *Func) ID() string { return f.Rel + "." + f.Name }

// Port is a declared capability interface.
//
//goscope:partial
type Port struct {
	Key   string // pkgpath.Name
	Rel   string
	Name  string
	Named *types.Named
}

// Enum is a named basic type with declared constants.
//
//goscope:partial
type Enum struct {
	Key     string
	Named   *types.Named
	Members []*types.Const // sorted by value, one per distinct value
}

// Sum is a sealed interface together with its module implementors.
//
//goscope:partial
type Sum struct {
	Key         string
	Named       *types.Named
	Variants    []*types.TypeName // value implementors, sorted by name
	PointerOnly []*types.TypeName // implementors that need *T
}

// Module indexes the type-checked, non-test syntax of one Go module.
//
//goscope:partial
type Module struct {
	Fset    *token.FileSet
	Dir     string
	ModPath string
	Cfg     config.Config

	Logic []string
	Pure  []string

	pkgs      map[string]*packages.Package
	funcs     map[string]*Func
	ports     map[string]*Port
	enums     map[string]*Enum
	sums      map[string]*Sum
	immutable map[string]bool
	typeSpecs map[string]*ast.TypeSpec
	portShort map[string]int
	ws        *loader.Workspace
	rows      map[string]*Row

	flows  map[string]*Flow
	exits  map[string][]Exit    // function, arguments, and context -> the ways it returns
	active map[string]bool      // functions being interpreted
	fuel   int                  // statements the current question may still interpret
	ids    map[types.Object]int // numbers of the local variables, module-wide
	locals []types.Object       // the variables by number, starting with 1
	steady map[string]bool      // whether a pure function is deterministic
}

// Configured reports whether the config opts any package into the kernel.
func Configured(cfg config.Config) bool {
	return len(cfg.LogicPackages)+len(cfg.PurePackages) > 0
}

// Complete returns a workspace holding syntax for every module package the kernel may need.
// Partial loads (for example `check ./one/pkg`) are widened to the whole module.
func Complete(ws *loader.Workspace) (*loader.Workspace, error) {
	loaded := make(map[string]bool)
	for _, p := range ws.EffectivePackages() {
		if len(p.Syntax) > 0 {
			loaded[p.PkgPath] = true
		}
	}
	missing := false
	for _, p := range ws.EffectivePackages() {
		for path := range p.Imports {
			if ws.ModPath != "" && inModule(path, ws.ModPath) && !loaded[path] {
				missing = true
			}
		}
	}
	if !missing {
		return ws, nil
	}
	return loader.Load(loader.Options{Dir: ws.ModuleDir, Patterns: []string{"./..."}, IncludeTests: false})
}

// NewModule builds the index. ws should come from Complete.
func NewModule(ws *loader.Workspace, cfg config.Config) *Module {
	m := &Module{
		Fset:      ws.Fset,
		Dir:       ws.ModuleDir,
		ModPath:   ws.ModPath,
		Cfg:       cfg,
		Logic:     append([]string(nil), cfg.LogicPackages...),
		Pure:      append([]string(nil), cfg.PurePackages...),
		pkgs:      make(map[string]*packages.Package),
		funcs:     make(map[string]*Func),
		ports:     make(map[string]*Port),
		enums:     make(map[string]*Enum),
		sums:      make(map[string]*Sum),
		immutable: make(map[string]bool),
		typeSpecs: make(map[string]*ast.TypeSpec),
		portShort: make(map[string]int),
		ws:        ws,
		ids:       make(map[types.Object]int),
		steady:    make(map[string]bool),
	}
	m.forgetRoles()
	for _, p := range ws.EffectivePackages() {
		if p.TypesInfo == nil || p.Types == nil || strings.HasSuffix(p.PkgPath, "_test") || !inModule(p.PkgPath, ws.ModPath) {
			continue
		}
		m.pkgs[p.PkgPath] = p
	}
	for _, p := range m.Packages() {
		m.indexSyntax(p)
	}
	for _, p := range m.Packages() {
		m.indexTypes(p)
	}
	for _, port := range m.ports {
		m.portShort[port.Name]++
	}
	return m
}

// Widen views additional packages under the logic or pure discipline without configuring them.
// An entry the configuration already assigns to the other discipline keeps its configured role.
func (m *Module) Widen(logic, pure []string) {
	covered := func(entries []string, rel string) bool {
		return slices.ContainsFunc(entries, func(e string) bool { return config.Covers(e, rel) })
	}
	for _, e := range logic {
		if !covered(m.Cfg.PurePackages, e) && !slices.Contains(m.Logic, e) {
			m.Logic = append(m.Logic, e)
		}
	}
	for _, e := range pure {
		if !covered(m.Cfg.LogicPackages, e) && !slices.Contains(m.Pure, e) {
			m.Pure = append(m.Pure, e)
		}
	}
	m.forgetRoles()
}

// forgetRoles drops every memo that depends on which discipline governs which package.
func (m *Module) forgetRoles() {
	m.rows = make(map[string]*Row)
	m.flows = make(map[string]*Flow)
	m.exits = make(map[string][]Exit)
	m.active = make(map[string]bool)
}

// PortOp names one operation of a declared port.
//
//goscope:partial
type PortOp struct {
	Port   *Port
	Method string
}

// PortOps returns every operation of every declared port by display label.
func (m *Module) PortOps() map[string]PortOp {
	out := make(map[string]PortOp)
	for _, port := range m.ports {
		it, ok := port.Named.Underlying().(*types.Interface)
		if !ok {
			continue
		}
		for i := range it.NumMethods() {
			method := it.Method(i).Name()
			out[m.OpLabel(port, method)] = PortOp{Port: port, Method: method}
		}
	}
	return out
}

func inModule(pkgPath, modPath string) bool {
	return modPath == "" || pkgPath == modPath || strings.HasPrefix(pkgPath, modPath+"/")
}

// Packages returns the indexed module packages in path order.
func (m *Module) Packages() []*packages.Package {
	paths := make([]string, 0, len(m.pkgs))
	for p := range m.pkgs {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	out := make([]*packages.Package, 0, len(paths))
	for _, p := range paths {
		out = append(out, m.pkgs[p])
	}
	return out
}

// Files returns the non-test syntax files of an indexed package.
func (m *Module) Files(p *packages.Package) []*ast.File {
	var out []*ast.File
	for i, f := range p.Syntax {
		if i < len(p.CompiledGoFiles) && !strings.HasSuffix(p.CompiledGoFiles[i], "_test.go") {
			out = append(out, f)
		}
	}
	return out
}

// Rel converts a package path to its module-relative form ("." for the root).
func (m *Module) Rel(pkgPath string) string {
	if pkgPath == m.ModPath {
		return "."
	}
	if m.ModPath != "" {
		return strings.TrimPrefix(pkgPath, m.ModPath+"/")
	}
	return pkgPath
}

// Role reports the discipline governing a package path.
func (m *Module) Role(pkgPath string) Role {
	if !inModule(pkgPath, m.ModPath) {
		return RoleOutside
	}
	rel := m.Rel(pkgPath)
	for _, e := range m.Logic {
		if config.Covers(e, rel) {
			return RoleLogic
		}
	}
	for _, e := range m.Pure {
		if config.Covers(e, rel) {
			return RolePure
		}
	}
	return RoleOutside
}

// Position returns the module-relative file and line of pos.
func (m *Module) Position(pos token.Pos) (string, int) {
	p := m.Fset.Position(pos)
	if !p.IsValid() {
		return "<unknown>", 0
	}
	return m.ws.RelPath(p.Filename), p.Line
}

// Func looks up an indexed declaration by its key.
func (m *Module) Func(key string) *Func { return m.funcs[key] }

// Funcs returns every indexed declaration of packages with the given role, ordered by ID.
func (m *Module) Funcs(role Role) []*Func {
	var out []*Func
	for _, f := range m.funcs {
		if m.Role(f.Pkg.PkgPath) == role {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID() != out[j].ID() {
			return out[i].ID() < out[j].ID()
		}
		return out[i].Decl.Pos() < out[j].Decl.Pos()
	})
	return out
}

// FuncKey is the variant-independent identity of a function or method.
func FuncKey(fn *types.Func) string {
	fn = fn.Origin()
	prefix := ""
	if fn.Pkg() != nil {
		prefix = fn.Pkg().Path()
	}
	if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
		t := sig.Recv().Type()
		if ptr, ok := types.Unalias(t).(*types.Pointer); ok {
			t = ptr.Elem()
		}
		if named, ok := types.Unalias(t).(*types.Named); ok {
			return prefix + ".(" + named.Obj().Name() + ")." + fn.Name()
		}
	}
	return prefix + "." + fn.Name()
}

// TypeKey is the variant-independent identity of a named type.
func TypeKey(named *types.Named) string {
	obj := named.Origin().Obj()
	if obj.Pkg() == nil {
		return obj.Name()
	}
	return obj.Pkg().Path() + "." + obj.Name()
}

// TypeString renders a type with module-relative package qualifiers.
func (m *Module) TypeString(t types.Type) string {
	return types.TypeString(t, func(p *types.Package) string {
		if inModule(p.Path(), m.ModPath) {
			return m.Rel(p.Path())
		}
		return p.Path()
	})
}

func (m *Module) indexSyntax(p *packages.Package) {
	rel := m.Rel(p.PkgPath)
	for _, file := range m.Files(p) {
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				obj, ok := p.TypesInfo.Defs[d.Name].(*types.Func)
				if !ok {
					continue
				}
				key := FuncKey(obj)
				name := strings.TrimPrefix(key, p.PkgPath+".")
				// init and blank functions may repeat; number them so none is silently dropped.
				for base, n := key, 2; m.funcs[key] != nil; n++ {
					key = base + "#" + strconv.Itoa(n)
				}
				if key != FuncKey(obj) {
					name = strings.TrimPrefix(key, p.PkgPath+".")
				}
				m.funcs[key] = &Func{Key: key, Rel: rel, Name: name, Obj: obj, Decl: d, File: file, Pkg: p}
			case *ast.GenDecl:
				if d.Tok != token.TYPE {
					continue
				}
				for _, spec := range d.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					tn, ok := p.TypesInfo.Defs[ts.Name].(*types.TypeName)
					if !ok {
						continue
					}
					key := p.PkgPath + "." + tn.Name()
					m.typeSpecs[key] = ts
					docs := []*ast.CommentGroup{ts.Doc, ts.Comment}
					if len(d.Specs) == 1 {
						docs = append(docs, d.Doc)
					}
					if _, ok := Directive(docs, "immutable"); ok {
						m.immutable[key] = true
					}
					if _, ok := Directive(docs, "port"); ok {
						if named, ok := types.Unalias(tn.Type()).(*types.Named); ok {
							if _, isIface := named.Underlying().(*types.Interface); isIface {
								m.ports[key] = &Port{Key: key, Rel: rel, Name: tn.Name(), Named: named}
							}
						}
					}
				}
			}
		}
	}
}

func (m *Module) indexTypes(p *packages.Package) {
	scope := p.Types.Scope()
	var named []*types.TypeName
	consts := make(map[string][]*types.Const)
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		if m.fromTestFile(obj.Pos()) {
			continue
		}
		switch o := obj.(type) {
		case *types.TypeName:
			if !o.IsAlias() {
				named = append(named, o)
			}
		case *types.Const:
			if n, ok := types.Unalias(o.Type()).(*types.Named); ok {
				if _, basic := n.Underlying().(*types.Basic); basic {
					consts[TypeKey(n)] = append(consts[TypeKey(n)], o)
				}
			}
		}
	}

	for _, tn := range named {
		n, ok := types.Unalias(tn.Type()).(*types.Named)
		if !ok {
			continue
		}
		key := TypeKey(n)
		if cs := consts[key]; len(cs) > 0 {
			sort.Slice(cs, func(i, j int) bool { return cs[i].Pos() < cs[j].Pos() })
			seen := make(map[string]bool)
			enum := &Enum{Key: key, Named: n}
			for _, c := range cs {
				if v := c.Val().ExactString(); !seen[v] {
					seen[v] = true
					enum.Members = append(enum.Members, c)
				}
			}
			m.enums[key] = enum
		}
		iface, ok := n.Underlying().(*types.Interface)
		if !ok {
			continue
		}
		if m.configDeclaresPort(m.Rel(p.PkgPath), tn.Name()) {
			m.ports[key] = &Port{Key: key, Rel: m.Rel(p.PkgPath), Name: tn.Name(), Named: n}
		}
		if !isSealed(iface) {
			continue
		}
		sum := &Sum{Key: key, Named: n}
		for _, cand := range named {
			if cand == tn || types.IsInterface(cand.Type()) {
				continue
			}
			switch {
			case types.Implements(cand.Type(), iface):
				sum.Variants = append(sum.Variants, cand)
			case types.Implements(types.NewPointer(cand.Type()), iface):
				sum.PointerOnly = append(sum.PointerOnly, cand)
			}
		}
		m.sums[key] = sum
	}
}

func (m *Module) fromTestFile(pos token.Pos) bool {
	p := m.Fset.Position(pos)
	return p.IsValid() && strings.HasSuffix(p.Filename, "_test.go")
}

func isSealed(iface *types.Interface) bool {
	for i := range iface.NumMethods() {
		if !iface.Method(i).Exported() {
			return true
		}
	}
	return false
}

func (m *Module) configDeclaresPort(rel, iface string) bool {
	for key := range m.Cfg.Ports {
		pkg, name, _, ok := config.SplitPortKey(key)
		if ok && name == iface && (pkg == "" || pkg == rel) {
			return true
		}
	}
	return false
}

// PortOf returns the declared port behind t, if t is one.
func (m *Module) PortOf(t types.Type) *Port {
	named, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return nil
	}
	return m.ports[TypeKey(named)]
}

// EnumOf returns the enum behind t, if t is a named basic type with constants.
func (m *Module) EnumOf(t types.Type) *Enum {
	named, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return nil
	}
	return m.enums[TypeKey(named)]
}

// SumOf returns the sealed sum behind t, if t is one.
func (m *Module) SumOf(t types.Type) *Sum {
	named, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return nil
	}
	return m.sums[TypeKey(named)]
}

// ResolveLabel maps a label written in a directive of f to its display label. A short
// "Port.Op" names the port among f's receiver and parameters, else the one declared in f's
// own package; anything else is returned unchanged.
func (m *Module) ResolveLabel(f *Func, label string) string {
	iface, method, ok := strings.Cut(label, ".")
	if _, exact := m.PortOps()[label]; exact || !ok {
		return label
	}
	has := func(port *Port) bool {
		it, ok := port.Named.Underlying().(*types.Interface)
		if !ok || port.Name != iface {
			return false
		}
		for i := range it.NumMethods() {
			if it.Method(i).Name() == method {
				return true
			}
		}
		return false
	}

	sig, ok := f.Obj.Type().(*types.Signature)
	if !ok {
		return label
	}
	var found []string
	note := func(v *types.Var) {
		if v == nil {
			return
		}
		if port := m.PortOf(v.Type()); port != nil && has(port) {
			if l := m.OpLabel(port, method); !slices.Contains(found, l) {
				found = append(found, l)
			}
		}
	}
	note(sig.Recv())
	for i := range sig.Params().Len() {
		note(sig.Params().At(i))
	}
	if len(found) == 1 {
		return found[0]
	}
	if len(found) == 0 && f.Obj.Pkg() != nil {
		if port := m.ports[f.Obj.Pkg().Path()+"."+iface]; port != nil && has(port) {
			return m.OpLabel(port, method)
		}
	}
	return label
}

// OpLabel is the display name of a port operation, package-qualified only when ambiguous.
func (m *Module) OpLabel(port *Port, method string) string {
	if m.portShort[port.Name] > 1 {
		return port.Rel + "." + port.Name + "." + method
	}
	return port.Name + "." + method
}

// ScopeErrors reports configured packages and port keys that match nothing, which would
// otherwise silently disable enforcement.
func (m *Module) ScopeErrors() []string {
	var out []string
	for _, field := range []struct {
		name    string
		entries []string
	}{{name: "logic_packages", entries: m.Cfg.LogicPackages}, {name: "pure_packages", entries: m.Cfg.PurePackages}} {
		for _, e := range field.entries {
			if !hasGoFiles(filepath.Join(m.Dir, filepath.FromSlash(e))) {
				out = append(out, field.name+" entry \""+e+"\" matches no Go package in this module")
			}
		}
	}

	reach := m.reachableTypePackages()
	keys := make([]string, 0, len(m.Cfg.Ports))
	for k := range m.Cfg.Ports {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		pkg, iface, method, ok := config.SplitPortKey(key)
		if !ok {
			continue
		}
		matches, withMethod, misfit := 0, 0, ""
		for _, tp := range reach {
			if pkg != "" && m.Rel(tp.Path()) != pkg {
				continue
			}
			tn, ok := tp.Scope().Lookup(iface).(*types.TypeName)
			if !ok {
				continue
			}
			it, ok := tn.Type().Underlying().(*types.Interface)
			if !ok {
				continue
			}
			matches++
			for i := range it.NumMethods() {
				if it.Method(i).Name() == method {
					withMethod++
					misfit = cmp.Or(misfit, m.outcomeMisfit(it.Method(i)))
				}
			}
		}
		switch {
		case matches == 0:
			out = append(out, "ports key \""+key+"\" matches no interface used by this module")
		case withMethod == 0:
			out = append(out, "ports key \""+key+"\": interface "+iface+" has no method "+method)
		case matches > 1 && pkg == "":
			out = append(out, "ports key \""+key+"\" is ambiguous; qualify it as \"rel/pkg."+key+"\"")
		case misfit != "" && m.Cfg.Ports[key].Outcome == config.OutcomeThreeValued:
			out = append(out, "ports key \""+key+"\" is three_valued, but "+misfit+"; its rejected and unknown outcomes could not be followed")
		}
	}
	for _, key := range keys {
		target := m.Cfg.Ports[key].Compensates
		if target == "" {
			continue
		}
		if _, ok := m.Cfg.Ports[target]; !ok && !m.hasPortMethod(target) {
			out = append(out, "ports[\""+key+"\"].compensates \""+target+"\" names no declared port operation")
		}
	}
	return out
}

// outcomeMisfit says why a method does not report its outcome as one of exactly three constants.
func (m *Module) outcomeMisfit(method *types.Func) string {
	sig, ok := method.Type().(*types.Signature)
	if !ok {
		return ""
	}
	for i := range sig.Results().Len() {
		o := m.OutcomeOf(sig.Results().At(i).Type())
		if o == nil {
			continue
		}
		if enum := m.EnumOf(o.Done.Type()); enum != nil && len(enum.Members) > 3 {
			return m.TypeString(enum.Named) + " has constants besides *Done, *Rejected, and *Unknown"
		}
		return ""
	}
	return method.Name() + " returns no enum of this module with the constants *Done, *Rejected, and *Unknown"
}

func (m *Module) hasPortMethod(key string) bool {
	pkg, iface, method, ok := config.SplitPortKey(key)
	if !ok {
		return false
	}
	for _, port := range m.ports {
		if port.Name != iface || (pkg != "" && port.Rel != pkg) {
			continue
		}
		it, ok := port.Named.Underlying().(*types.Interface)
		if !ok {
			continue
		}
		for i := range it.NumMethods() {
			if it.Method(i).Name() == method {
				return true
			}
		}
	}
	return false
}

func (m *Module) reachableTypePackages() []*types.Package {
	seen := make(map[string]*types.Package)
	var visit func(p *types.Package)
	visit = func(p *types.Package) {
		if _, ok := seen[p.Path()]; ok || !inModule(p.Path(), m.ModPath) {
			return
		}
		seen[p.Path()] = p
		for _, imp := range p.Imports() {
			visit(imp)
		}
	}
	for _, p := range m.Packages() {
		visit(p.Types)
	}
	paths := make([]string, 0, len(seen))
	for p := range seen {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	out := make([]*types.Package, 0, len(paths))
	for _, p := range paths {
		out = append(out, seen[p])
	}
	return out
}

func hasGoFiles(dir string) bool {
	found := false
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		switch {
		case e.IsDir():
			if name := e.Name(); name != "testdata" && !strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "_") {
				found = found || hasGoFiles(filepath.Join(dir, name))
			}
		case strings.HasSuffix(e.Name(), ".go") && !strings.HasSuffix(e.Name(), "_test.go"):
			found = true
		}
	}
	return found
}
