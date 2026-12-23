package kernel

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
)

// Rule identifiers emitted by the kernel.
const (
	RuleKernel    = "logic-kernel"
	RuleFGCBV     = "logic-fgcbv"
	RuleEffectRow = "logic-effect-row"
	RulePure      = "pure-leaf"
)

// Diag is one violation of the closed judgement.
//
//goscope:partial
type Diag struct {
	Rule   string
	File   string
	Line   int
	FuncID string // enclosing function, "" for package-level findings
	Msg    string
}

// Check runs the judgement over every logic and pure package.
func (m *Module) Check() []Diag {
	var out []Diag
	for _, p := range m.Packages() {
		switch m.Role(p.PkgPath) {
		case RoleLogic:
			out = append(out, m.checkPackage(p, RoleLogic)...)
		case RolePure:
			out = append(out, m.checkPackage(p, RolePure)...)
		case RoleOutside:
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].Msg < out[j].Msg
	})
	return out
}

func (m *Module) checkPackage(p *packages.Package, role Role) []Diag {
	var out []Diag
	rule := RuleKernel
	if role == RolePure {
		rule = RulePure
	}
	pkgDiag := func(file string, format string, args ...any) {
		out = append(out, Diag{Rule: rule, File: file, Line: 0, Msg: fmt.Sprintf(format, args...)})
	}

	// Anything compiled into the package that this walk cannot see is a bypass.
	for _, ignored := range p.IgnoredFiles {
		if strings.HasSuffix(ignored, ".go") && !strings.HasSuffix(ignored, "_test.go") {
			pkgDiag(m.ws.RelPath(ignored), "build-constrained file is not verified (move it out of the governed package)")
		}
	}
	for _, other := range p.OtherFiles {
		pkgDiag(m.ws.RelPath(other), "non-Go source %s cannot be verified (move it behind a port)", filepath.Base(other))
	}
	if len(p.Errors) > 0 {
		dir := m.Rel(p.PkgPath)
		pkgDiag(dir, "package has type errors; the kernel cannot verify it")
		return out
	}

	var tables map[types.Object]bool
	if role == RolePure {
		tables = ReadOnlyTables(p)
	}
	for _, file := range m.Files(p) {
		c := &checker{m: m, pkg: p, info: p.TypesInfo, rule: rule, role: role, tables: tables}
		c.file(file)
		out = append(out, c.diags...)
	}
	return out
}

//goscope:partial
type checker struct {
	m      *Module
	pkg    *packages.Package
	info   *types.Info
	tables map[types.Object]bool
	rule   string
	role   Role
	diags  []Diag
	funcID string
	params map[types.Object]bool
	locals map[types.Object]bool
	sig    *types.Signature
}

func (c *checker) report(rule string, pos token.Pos, format string, args ...any) {
	file, line := c.m.Position(pos)
	c.diags = append(c.diags, Diag{Rule: rule, File: file, Line: line, FuncID: c.funcID, Msg: fmt.Sprintf(format, args...)})
}

func (c *checker) fail(pos token.Pos, format string, args ...any) {
	c.report(c.rule, pos, format, args...)
}

func (c *checker) file(file *ast.File) {
	for _, imp := range file.Imports {
		c.importSpec(imp)
	}
	for _, decl := range file.Decls {
		c.funcID = ""
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if c.role == RolePure {
				c.pureFunc(d)
				continue
			}
			c.logicFunc(d, file)
		case *ast.GenDecl:
			c.genDecl(d)
		default:
			c.fail(decl.Pos(), "unrecognized declaration")
		}
	}
}

// importAllowed is the positive list of standard-library imports per role.
func importAllowed(role Role, path string) bool {
	switch path {
	case "errors", "fmt", "strings", "strconv", "math", "math/bits", "math/cmplx", "unicode", "unicode/utf8", "cmp", "time":
		return true
	case "context":
		return role == RoleLogic
	case "slices", "maps", "sort", "bytes", "encoding/hex", "encoding/base64", "crypto/sha256":
		return role == RolePure
	}
	return false
}

func (c *checker) importSpec(imp *ast.ImportSpec) {
	path, err := strconv.Unquote(imp.Path.Value)
	if err != nil {
		c.fail(imp.Pos(), "unreadable import path")
		return
	}
	if imp.Name != nil && (imp.Name.Name == "_" || imp.Name.Name == ".") {
		c.fail(imp.Pos(), "blank or dot import of %s hides initialization or origin (import it by name)", path)
		return
	}
	if inModule(path, c.m.ModPath) || importAllowed(c.role, path) {
		return
	}
	c.fail(imp.Pos(), "import %s is not on the allow-list (reach it through a declared port or a pure package)", path)
}

func (c *checker) genDecl(d *ast.GenDecl) {
	switch d.Tok {
	case token.IMPORT, token.CONST:
	case token.VAR:
		for _, spec := range d.Specs {
			if vs, ok := spec.(*ast.ValueSpec); ok {
				c.globalVar(vs)
			}
		}
	case token.TYPE:
		for _, spec := range d.Specs {
			if ts, ok := spec.(*ast.TypeSpec); ok {
				c.typeDecl(ts)
			}
		}
	default:
		c.fail(d.Pos(), "unrecognized declaration")
	}
}

// globalVar admits sentinel errors, blank assertions and proven pure-leaf tables.
func (c *checker) globalVar(vs *ast.ValueSpec) {
	blank := true
	for _, n := range vs.Names {
		blank = blank && n.Name == "_"
	}
	if blank {
		for _, v := range vs.Values {
			switch unparen(v).(type) {
			case *ast.CompositeLit, *ast.Ident, *ast.SelectorExpr:
			default:
				c.fail(v.Pos(), "blank package assertion must not evaluate code")
			}
		}
		return
	}
	sentinel := len(vs.Values) == len(vs.Names)
	for i, n := range vs.Names {
		v, ok := c.info.Defs[n].(*types.Var)
		if c.tables[v] {
			continue
		}
		if !ok || !sentinel || !IsError(v.Type()) || !c.isConstantError(vs.Values[i]) {
			c.fail(n.Pos(), "package-level var %s is shared mutable state (pass it explicitly or use a constant)", n.Name)
		}
	}
}

func (c *checker) isConstantError(e ast.Expr) bool {
	call, ok := unparen(e).(*ast.CallExpr)
	if !ok {
		return false
	}
	cls := c.m.Classify(c.info, call)
	if cls.Label != "errors.New" && cls.Label != "fmt.Errorf" {
		return false
	}
	for _, a := range call.Args {
		if tv, ok := c.info.Types[a]; !ok || tv.Value == nil {
			return false
		}
	}
	return true
}

func (c *checker) typeDecl(ts *ast.TypeSpec) {
	tn, ok := c.info.Defs[ts.Name].(*types.TypeName)
	if !ok {
		c.fail(ts.Pos(), "unresolved type %s", ts.Name.Name)
		return
	}
	if ts.TypeParams != nil {
		c.fail(ts.Pos(), "generic type %s is outside the kernel (declare the concrete type)", ts.Name.Name)
		return
	}
	if c.role == RolePure {
		c.pureType(ts)
		return
	}
	t := tn.Type()
	if named, ok := types.Unalias(t).(*types.Named); ok {
		if c.m.PortOf(named) != nil {
			return
		}
		if _, isIface := named.Underlying().(*types.Interface); isIface && c.m.SumOf(named) == nil {
			c.fail(ts.Pos(), "interface %s is open: seal it with an unexported method, or declare it a port (//goscope:port or a ports entry)", ts.Name.Name)
			return
		}
	}
	if why := c.m.NotValue(t); why != "" {
		c.fail(ts.Pos(), "type %s %s", ts.Name.Name, why)
	}
}

func (c *checker) logicFunc(d *ast.FuncDecl, file *ast.File) {
	obj, ok := c.info.Defs[d.Name].(*types.Func)
	if !ok {
		c.fail(d.Pos(), "unresolved function %s", d.Name.Name)
		return
	}
	rel := c.m.Rel(c.pkg.PkgPath)
	c.funcID = rel + "." + strings.TrimPrefix(FuncKey(obj), c.pkg.PkgPath+".")
	sig, ok := obj.Type().(*types.Signature)
	if !ok {
		c.fail(d.Pos(), "function without a signature")
		return
	}
	if d.Name.Name == "init" && d.Recv == nil {
		c.fail(d.Pos(), "init() runs implicit effects at load (construct values explicitly)")
	}
	if d.Body == nil {
		c.fail(d.Pos(), "function %s has no Go body and cannot be verified", d.Name.Name)
		return
	}
	if d.Type.TypeParams != nil || sig.RecvTypeParams().Len() > 0 {
		c.fail(d.Pos(), "generic function %s is outside the kernel (write the concrete instance)", d.Name.Name)
	}
	c.sig = sig
	c.params = make(map[types.Object]bool)
	c.locals = make(map[types.Object]bool)

	if recv := sig.Recv(); recv != nil {
		c.params[recv] = true
		if why := c.m.NotValue(recv.Type()); why != "" {
			c.fail(d.Pos(), "receiver %s (use a value receiver)", why)
		}
	}
	for i := range sig.Params().Len() {
		p := sig.Params().At(i)
		c.params[p] = true
		if c.m.IsCapability(p.Type()) {
			continue
		}
		if why := c.m.NotValue(p.Type()); why != "" {
			c.fail(d.Pos(), "parameter %s %s", p.Name(), why)
		}
	}
	if sig.Variadic() {
		c.fail(d.Pos(), "variadic parameters are raw slices")
	}
	for i := range sig.Results().Len() {
		r := sig.Results().At(i)
		if r.Name() != "" {
			c.fail(d.Pos(), "named result %s is an implicitly zeroed variable (return values explicitly)", r.Name())
		}
		if why := c.m.NotValue(r.Type()); why != "" {
			c.fail(d.Pos(), "result type %s %s", c.m.TypeString(r.Type()), why)
		}
	}
	c.stmts(d.Body.List)
	c.declaredRows(d, file, obj)
}

func (c *checker) stmts(list []ast.Stmt) {
	for _, s := range list {
		c.stmt(s)
	}
}

func (c *checker) stmt(s ast.Stmt) {
	switch st := s.(type) {
	case nil:
	case *ast.AssignStmt:
		c.assign(st)
	case *ast.IncDecStmt:
		c.target(st.X)
	case *ast.ExprStmt:
		c.exprStmt(st)
	case *ast.ReturnStmt:
		c.returnStmt(st)
	case *ast.IfStmt:
		c.simpleInit(st.Init)
		c.value(st.Cond)
		c.stmts(st.Body.List)
		c.stmt(st.Else)
	case *ast.SwitchStmt:
		c.switchStmt(st)
	case *ast.TypeSwitchStmt:
		c.typeSwitch(st)
	case *ast.ForStmt:
		c.forStmt(st)
	case *ast.RangeStmt:
		c.rangeStmt(st)
	case *ast.BlockStmt:
		c.stmts(st.List)
	case *ast.BranchStmt:
		if st.Label != nil || (st.Tok != token.BREAK && st.Tok != token.CONTINUE) {
			c.fail(st.Pos(), "%s transfers control non-structurally (use break, continue, or return)", st.Tok)
		}
	case *ast.DeclStmt:
		c.declStmt(st)
	case *ast.EmptyStmt:
	case *ast.GoStmt:
		c.fail(st.Pos(), "go introduces unordered effects (sequence them, or put concurrency behind a port)")
	case *ast.DeferStmt:
		c.fail(st.Pos(), "defer reorders effects (call the compensation explicitly on each exit path)")
	case *ast.SelectStmt:
		c.fail(st.Pos(), "select is nondeterministic (put it behind a port)")
	case *ast.SendStmt:
		c.fail(st.Pos(), "channel send is outside the kernel (use a port operation)")
	case *ast.LabeledStmt:
		c.fail(st.Pos(), "labels permit goto-like flow (extract a function)")
	default:
		c.fail(st.Pos(), "statement %T is not on the allow-list", st)
	}
}

// simpleInit admits an `x, err := op()` header before an if or switch condition.
func (c *checker) simpleInit(s ast.Stmt) {
	switch st := s.(type) {
	case nil:
	case *ast.AssignStmt, *ast.ExprStmt:
		c.stmt(st)
	default:
		c.fail(st.Pos(), "only a binding or call may precede the condition")
	}
}

func (c *checker) assign(st *ast.AssignStmt) {
	for _, lhs := range st.Lhs {
		c.binding(lhs, st.Tok)
	}
	if len(st.Rhs) == 1 {
		if call, ok := unparen(st.Rhs[0]).(*ast.CallExpr); ok {
			if cls := c.m.Classify(c.info, call); cls.IsOp() {
				if st.Tok != token.DEFINE && st.Tok != token.ASSIGN {
					c.report(RuleFGCBV, st.Pos(), "compound assignment hides the order of %s (bind its result first)", cls.Label)
				}
				c.op(call, cls)
				c.noDiscard(st, call, cls)
				return
			}
		}
	}
	for _, rhs := range st.Rhs {
		c.value(rhs)
	}
}

// noDiscard rejects `_` in the failure positions of an operation result.
func (c *checker) noDiscard(st *ast.AssignStmt, call *ast.CallExpr, cls Call) {
	sig := Signature(c.info, call)
	if sig == nil || sig.Results().Len() != len(st.Lhs) {
		return
	}
	for i, lhs := range st.Lhs {
		id, ok := lhs.(*ast.Ident)
		if !ok || id.Name != "_" {
			continue
		}
		t := sig.Results().At(i).Type()
		if IsError(t) || c.m.OutcomeOf(t) != nil {
			c.report(RuleKernel, st.Pos(), "%s failure result is discarded with _ (bind it and branch on it)", cls.Label)
		}
	}
}

func (c *checker) binding(lhs ast.Expr, tok token.Token) {
	id, ok := lhs.(*ast.Ident)
	if !ok {
		c.target(lhs)
		return
	}
	if id.Name == "_" {
		return
	}
	if tok == token.DEFINE {
		if obj := c.info.Defs[id]; obj != nil {
			c.local(obj, id.Pos())
			return
		}
	}
	c.target(id)
}

func (c *checker) local(obj types.Object, pos token.Pos) {
	c.locals[obj] = true
	if why := c.m.NotValue(obj.Type()); why != "" {
		c.fail(pos, "local %s %s", obj.Name(), why)
	}
}

// target admits writes only to locals and to fields of local value copies.
func (c *checker) target(e ast.Expr) {
	switch x := unparen(e).(type) {
	case *ast.Ident:
		obj := c.info.Uses[x]
		switch {
		case c.locals[obj]:
		case c.params[obj]:
			c.fail(x.Pos(), "parameter %s is reassigned (bind a new local)", x.Name)
		default:
			c.fail(x.Pos(), "write to non-local %s (return the new value instead)", x.Name)
		}
	case *ast.SelectorExpr:
		if s := c.info.Selections[x]; s == nil || s.Kind() != types.FieldVal || s.Indirect() {
			c.fail(x.Pos(), "write target %s is not a field of a local value", types.ExprString(x))
			return
		}
		c.target(x.X)
	case *ast.IndexExpr:
		c.fail(x.Pos(), "element assignment %s mutates in place (construct a new value)", types.ExprString(x))
	case *ast.StarExpr:
		c.fail(x.Pos(), "write through a pointer (return the new value instead)")
	default:
		c.fail(e.Pos(), "write target %s is not on the allow-list", types.ExprString(e))
	}
}

func (c *checker) exprStmt(st *ast.ExprStmt) {
	call, ok := unparen(st.X).(*ast.CallExpr)
	if !ok {
		c.fail(st.Pos(), "expression statement has no allow-listed effect")
		return
	}
	cls := c.m.Classify(c.info, call)
	if cls.Kind == CallForbidden {
		c.value(call)
		return
	}
	if !cls.IsOp() {
		c.fail(st.Pos(), "result of pure %s is unused", cls.Label)
		return
	}
	c.op(call, cls)
	if sig := Signature(c.info, call); sig != nil {
		for i := range sig.Results().Len() {
			t := sig.Results().At(i).Type()
			if IsError(t) || c.m.OutcomeOf(t) != nil {
				c.report(RuleKernel, st.Pos(), "%s can fail but its result is discarded (bind it and branch on it)", cls.Label)
				return
			}
		}
	}
}

// op checks the single effectful call a statement is allowed to perform.
func (c *checker) op(call *ast.CallExpr, cls Call) {
	if cls.IsUnknown() {
		c.report(RuleEffectRow, call.Pos(), "unclassified call %s has unknown effects: %s (declare a port, or move it to a logic or pure package)", cls.Label, cls.Why)
	}
	switch cls.Kind {
	case CallPort:
		if !c.isParam(cls.Recv) {
			c.fail(call.Pos(), "port %s must be called on a port parameter (capabilities are never stored)", cls.Label)
		}
	case CallLogic, CallFallibleLeaf:
		if cls.Recv != nil {
			c.value(cls.Recv)
		}
	case CallDynamic, CallUnknown, CallConversion, CallBuiltin, CallLeaf, CallForbidden:
	}
	sig := Signature(c.info, call)
	for i, arg := range call.Args {
		if id, ok := unparen(arg).(*ast.Ident); ok && c.isParam(id) {
			obj := c.info.Uses[id]
			if c.m.IsCapability(obj.Type()) {
				if cls.Kind == CallLogic && sig != nil && i < sig.Params().Len() && c.m.IsCapability(sig.Params().At(i).Type()) {
					continue
				}
				if cls.Kind == CallPort && isStdNamed(obj.Type(), "context", "Context") {
					continue
				}
			}
		}
		c.value(arg)
	}
}

func (c *checker) isParam(e ast.Expr) bool {
	id, ok := unparen(e).(*ast.Ident)
	return ok && c.params[c.info.Uses[id]]
}

func (c *checker) returnStmt(st *ast.ReturnStmt) {
	// A zero struct is admitted only as a dead value next to a non-nil error.
	failing := false
	if n := len(st.Results); n > 1 {
		last := st.Results[n-1]
		if tv, ok := c.info.Types[last]; ok && !tv.IsNil() && c.sig.Results().Len() == n && IsError(c.sig.Results().At(n-1).Type()) {
			failing = true
		}
	}
	for i, r := range st.Results {
		if lit, ok := unparen(r).(*ast.CompositeLit); ok && failing && i < len(st.Results)-1 && len(lit.Elts) == 0 {
			c.valueType(lit)
			continue
		}
		c.value(r)
	}
}

func (c *checker) declStmt(st *ast.DeclStmt) {
	gd, ok := st.Decl.(*ast.GenDecl)
	if !ok {
		c.fail(st.Pos(), "unrecognized declaration")
		return
	}
	switch gd.Tok {
	case token.CONST:
		return
	case token.VAR:
	default:
		c.fail(st.Pos(), "local %s declarations are outside the kernel (declare at package level)", gd.Tok)
		return
	}
	for _, spec := range gd.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		if len(vs.Values) == 0 {
			c.fail(vs.Pos(), "uninitialized var %s is an implicit zero value (initialize it)", vs.Names[0].Name)
		}
		for _, n := range vs.Names {
			if obj := c.info.Defs[n]; obj != nil {
				c.local(obj, n.Pos())
			}
		}
		if len(vs.Values) == 1 {
			if call, ok := unparen(vs.Values[0]).(*ast.CallExpr); ok {
				if cls := c.m.Classify(c.info, call); cls.IsOp() {
					c.op(call, cls)
					continue
				}
			}
		}
		for _, v := range vs.Values {
			c.value(v)
		}
	}
}

func (c *checker) switchStmt(st *ast.SwitchStmt) {
	c.simpleInit(st.Init)
	var enum *Enum
	var tagType types.Type
	if st.Tag != nil {
		c.value(st.Tag)
		if tv, ok := c.info.Types[st.Tag]; ok {
			tagType = tv.Type
			enum = c.m.EnumOf(tv.Type)
		}
	}
	covered := make(map[string]bool)
	hasDefault := false
	for _, raw := range st.Body.List {
		cc, ok := raw.(*ast.CaseClause)
		if !ok {
			c.fail(raw.Pos(), "unrecognized switch clause")
			continue
		}
		if cc.List == nil {
			hasDefault = true
		}
		for _, e := range cc.List {
			if st.Tag != nil {
				if tv, ok := c.info.Types[e]; ok && tv.Value != nil {
					covered[tv.Value.ExactString()] = true
				} else {
					c.fail(e.Pos(), "case %s must be a constant (use a tagless switch for predicates)", types.ExprString(e))
				}
			}
			c.value(e)
		}
		c.stmts(cc.Body)
	}
	if st.Tag == nil {
		return
	}
	if enum != nil {
		var missing []string
		for _, member := range enum.Members {
			if !covered[member.Val().ExactString()] && (member.Exported() || member.Pkg().Path() == c.pkg.PkgPath) {
				missing = append(missing, member.Name())
			}
		}
		if len(missing) > 0 {
			c.fail(st.Pos(), "switch on %s is not exhaustive: missing %s", c.m.TypeString(tagType), strings.Join(missing, ", "))
		}
		return
	}
	isBool := false
	if tagType != nil {
		if b, ok := tagType.Underlying().(*types.Basic); ok {
			isBool = b.Info()&types.IsBoolean != 0
		}
	}
	if !hasDefault && !(isBool && covered["true"] && covered["false"]) {
		c.fail(st.Pos(), "switch on an open domain needs a default case")
	}
}

// TypeSwitchSubject returns the switched expression and, per clause, the declared variable.
func TypeSwitchSubject(st *ast.TypeSwitchStmt) (ast.Expr, *ast.Ident) {
	switch a := st.Assign.(type) {
	case *ast.ExprStmt:
		if ta, ok := unparen(a.X).(*ast.TypeAssertExpr); ok {
			return ta.X, nil
		}
	case *ast.AssignStmt:
		if len(a.Lhs) == 1 && len(a.Rhs) == 1 {
			if ta, ok := unparen(a.Rhs[0]).(*ast.TypeAssertExpr); ok {
				id, ok := a.Lhs[0].(*ast.Ident)
				if ok {
					return ta.X, id
				}
				return ta.X, nil
			}
		}
	}
	return nil, nil
}

func (c *checker) typeSwitch(st *ast.TypeSwitchStmt) {
	c.simpleInit(st.Init)
	subject, _ := TypeSwitchSubject(st)
	if subject == nil {
		c.fail(st.Pos(), "unrecognized type switch")
		return
	}
	c.value(subject)
	tv, ok := c.info.Types[subject]
	if !ok {
		return
	}
	sum := c.m.SumOf(tv.Type)
	if sum == nil {
		c.fail(st.Pos(), "type switch is only allowed on a sealed sum")
	}
	covered := make(map[string]bool)
	for _, raw := range st.Body.List {
		cc, ok := raw.(*ast.CaseClause)
		if !ok {
			c.fail(raw.Pos(), "unrecognized switch clause")
			continue
		}
		for _, e := range cc.List {
			if ct, ok := c.info.Types[e]; ok && ct.Type != nil {
				if named, ok := types.Unalias(ct.Type).(*types.Named); ok {
					covered[TypeKey(named)] = true
				}
			}
		}
		if obj := c.info.Implicits[cc]; obj != nil {
			c.locals[obj] = true
			// A default or multi-type clause rebinds the subject at the sum type itself.
			if why := c.m.NotValue(obj.Type()); why != "" {
				c.fail(cc.Pos(), "switch variable %s", why)
			}
		}
		c.stmts(cc.Body)
	}
	if sum == nil {
		return
	}
	var missing []string
	for _, v := range sum.Variants {
		if named, ok := types.Unalias(v.Type()).(*types.Named); ok && !covered[TypeKey(named)] {
			missing = append(missing, v.Name())
		}
	}
	if len(missing) > 0 {
		c.fail(st.Pos(), "type switch on sealed %s is not exhaustive: missing %s", sum.Named.Obj().Name(), strings.Join(missing, ", "))
	}
}

// forStmt admits only counted loops whose counter and bound the body cannot change.
func (c *checker) forStmt(st *ast.ForStmt) {
	const hint = "use `for i := 0; i < n; i++` or `for range n`"
	init, ok := st.Init.(*ast.AssignStmt)
	if !ok || init.Tok != token.DEFINE || len(init.Lhs) != 1 || len(init.Rhs) != 1 {
		c.fail(st.Pos(), "unbounded loop (%s)", hint)
		c.stmts(st.Body.List)
		return
	}
	id, ok := init.Lhs[0].(*ast.Ident)
	counter := types.Object(nil)
	if ok {
		counter = c.info.Defs[id]
	}
	c.stmt(init)

	usesCounter := func(e ast.Expr) bool {
		x, ok := unparen(e).(*ast.Ident)
		return ok && counter != nil && c.info.Uses[x] == counter
	}
	up, down := false, false
	switch post := st.Post.(type) {
	case *ast.IncDecStmt:
		if usesCounter(post.X) {
			up, down = post.Tok == token.INC, post.Tok == token.DEC
		}
	case *ast.AssignStmt:
		if len(post.Lhs) == 1 && len(post.Rhs) == 1 && usesCounter(post.Lhs[0]) {
			if tv, ok := c.info.Types[post.Rhs[0]]; ok && tv.Value != nil && !strings.HasPrefix(tv.Value.ExactString(), "-") && tv.Value.ExactString() != "0" {
				up, down = post.Tok == token.ADD_ASSIGN, post.Tok == token.SUB_ASSIGN
			}
		}
	}

	var bound ast.Expr
	if cond, ok := st.Cond.(*ast.BinaryExpr); ok {
		c.value(cond)
		less := cond.Op == token.LSS || cond.Op == token.LEQ
		greater := cond.Op == token.GTR || cond.Op == token.GEQ
		switch {
		case usesCounter(cond.X) && ((up && less) || (down && greater)):
			bound = cond.Y
		case usesCounter(cond.Y) && ((up && greater) || (down && less)):
			bound = cond.X
		}
	}
	if bound == nil {
		c.fail(st.Pos(), "loop bound is not evident (%s)", hint)
	} else {
		frozen := usedObjects(c.info, bound)
		frozen[counter] = true
		for _, obj := range assignedObjects(c.info, st.Body) {
			if frozen[obj] {
				c.fail(st.Pos(), "loop body assigns %s, which the termination bound depends on", obj.Name())
			}
		}
	}
	c.stmts(st.Body.List)
}

func (c *checker) rangeStmt(st *ast.RangeStmt) {
	c.value(st.X)
	if tv, ok := c.info.Types[st.X]; ok && tv.Type != nil {
		switch u := tv.Type.Underlying().(type) {
		case *types.Basic:
			if u.Info()&(types.IsInteger|types.IsString) == 0 {
				c.fail(st.Pos(), "range over %s is not bounded", c.m.TypeString(tv.Type))
			}
		case *types.Array:
		case *types.Map:
			c.fail(st.Pos(), "range over a map has nondeterministic order")
		default:
			c.fail(st.Pos(), "range over %s is outside the kernel (use `for i := range seq.Len()`)", c.m.TypeString(tv.Type))
		}
	}
	for _, e := range []ast.Expr{st.Key, st.Value} {
		if e == nil {
			continue
		}
		if st.Tok != token.DEFINE {
			c.fail(e.Pos(), "range must declare its variables with :=")
			continue
		}
		c.binding(e, st.Tok)
	}
	c.stmts(st.Body.List)
}

func usedObjects(info *types.Info, n ast.Node) map[types.Object]bool {
	out := make(map[types.Object]bool)
	ast.Inspect(n, func(x ast.Node) bool {
		if id, ok := x.(*ast.Ident); ok {
			if v, ok := info.Uses[id].(*types.Var); ok {
				out[v] = true
			}
		}
		return true
	})
	return out
}

func assignedObjects(info *types.Info, body ast.Node) []types.Object {
	var out []types.Object
	add := func(e ast.Expr) {
		for {
			switch x := unparen(e).(type) {
			case *ast.SelectorExpr:
				e = x.X
				continue
			case *ast.IndexExpr:
				e = x.X
				continue
			case *ast.Ident:
				if obj := info.Uses[x]; obj != nil {
					out = append(out, obj)
				}
			}
			return
		}
	}
	ast.Inspect(body, func(x ast.Node) bool {
		switch s := x.(type) {
		case *ast.AssignStmt:
			for _, l := range s.Lhs {
				add(l)
			}
		case *ast.IncDecStmt:
			add(s.X)
		}
		return true
	})
	return out
}

// valueType checks that an expression's static type is an immutable value.
func (c *checker) valueType(e ast.Expr) {
	tv, ok := c.info.Types[e]
	if !ok || tv.Type == nil || tv.IsNil() {
		return
	}
	if why := c.m.NotValue(tv.Type); why != "" {
		c.fail(e.Pos(), "%s %s", types.ExprString(e), why)
	}
}

// value is the pure-expression judgement: no effects, no failures, no references.
func (c *checker) value(e ast.Expr) {
	switch x := e.(type) {
	case nil:
	case *ast.ParenExpr:
		c.value(x.X)
	case *ast.BasicLit:
	case *ast.Ident:
		c.ident(x)
	case *ast.SelectorExpr:
		c.selector(x)
	case *ast.BinaryExpr:
		c.value(x.X)
		c.value(x.Y)
	case *ast.UnaryExpr:
		switch x.Op {
		case token.NOT, token.SUB, token.ADD, token.XOR:
			c.value(x.X)
		case token.AND:
			c.fail(x.Pos(), "&%s creates an alias (pass the value)", types.ExprString(x.X))
		default:
			c.fail(x.Pos(), "operator %s is outside the kernel", x.Op)
		}
	case *ast.StarExpr:
		c.fail(x.Pos(), "pointer dereference %s (use values)", types.ExprString(x))
	case *ast.IndexExpr:
		tv, ok := c.info.Types[x.X]
		if !ok || tv.Type == nil || !isArrayOrString(tv.Type) {
			c.fail(x.Pos(), "index into %s is outside the kernel", types.ExprString(x.X))
			return
		}
		c.value(x.X)
		c.value(x.Index)
		c.valueType(x)
	case *ast.SliceExpr:
		tv, ok := c.info.Types[x.X]
		if !ok || tv.Type == nil || !isString(tv.Type) {
			c.fail(x.Pos(), "slicing %s creates an alias (only strings may be sliced)", types.ExprString(x.X))
			return
		}
		c.value(x.X)
		c.value(x.Low)
		c.value(x.High)
	case *ast.CompositeLit:
		c.composite(x)
	case *ast.CallExpr:
		c.pureCall(x)
	case *ast.FuncLit:
		c.fail(x.Pos(), "closure captures state (declare a named function)")
	case *ast.TypeAssertExpr:
		c.fail(x.Pos(), "type assertion may abort (use an exhaustive type switch)")
	default:
		c.fail(e.Pos(), "expression %T is not on the allow-list", e)
	}
}

func isString(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsString != 0
}

func isArrayOrString(t types.Type) bool {
	_, ok := t.Underlying().(*types.Array)
	return ok || isString(t)
}

func (c *checker) ident(x *ast.Ident) {
	if x.Name == "_" {
		return
	}
	obj := c.info.Uses[x]
	switch o := obj.(type) {
	case *types.Const, *types.Nil:
	case *types.Var:
		switch {
		case c.params[o] && c.m.IsCapability(o.Type()):
			c.fail(x.Pos(), "capability %s is used as a value (call it, or pass it to a logic function)", x.Name)
		case c.params[o] || c.locals[o]:
			c.valueType(x)
		case IsSentinelVar(o):
		default:
			c.fail(x.Pos(), "read of mutable or unrecognized variable %s", x.Name)
		}
	case *types.Func:
		c.fail(x.Pos(), "function %s used as a value", x.Name)
	default:
		c.fail(x.Pos(), "identifier %s is not an allow-listed value", x.Name)
	}
}

func (c *checker) selector(x *ast.SelectorExpr) {
	if s := c.info.Selections[x]; s != nil {
		if s.Kind() != types.FieldVal {
			c.fail(x.Pos(), "method value %s is a closure (call it directly)", types.ExprString(x))
			return
		}
		if s.Indirect() {
			c.fail(x.Pos(), "%s dereferences an embedded pointer", types.ExprString(x))
		}
		c.value(x.X)
		c.valueType(x)
		return
	}
	switch o := c.info.Uses[x.Sel].(type) {
	case *types.Const:
	case *types.Var:
		if !IsSentinelVar(o) {
			c.fail(x.Pos(), "read of package variable %s", types.ExprString(x))
		}
	default:
		c.fail(x.Pos(), "%s is not an allow-listed value", types.ExprString(x))
	}
}

func (c *checker) composite(x *ast.CompositeLit) {
	tv, ok := c.info.Types[x]
	if !ok || tv.Type == nil {
		c.fail(x.Pos(), "untyped composite literal")
		return
	}
	switch u := tv.Type.Underlying().(type) {
	case *types.Struct:
		provided := make(map[string]bool)
		keyed := false
		for _, elt := range x.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				keyed = true
				if id, ok := kv.Key.(*ast.Ident); ok {
					provided[id.Name] = true
				}
				c.value(kv.Value)
				continue
			}
			c.value(elt)
		}
		named, _ := types.Unalias(tv.Type).(*types.Named)
		foreign := named != nil && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() != c.pkg.PkgPath
		var missing []string
		required := 0
		for i := range u.NumFields() {
			f := u.Field(i)
			if f.Name() == "_" || (foreign && !f.Exported()) {
				continue
			}
			required++
			if (keyed && !provided[f.Name()]) || (!keyed && i >= len(x.Elts)) {
				missing = append(missing, f.Name())
			}
		}
		switch {
		case len(missing) > 0:
			c.fail(x.Pos(), "partial %s literal zero-fills %s (name every field)", c.m.TypeString(tv.Type), strings.Join(missing, ", "))
		case required == 0 && u.NumFields() > 0:
			c.fail(x.Pos(), "zero %s literal of an opaque type (use its constructor)", c.m.TypeString(tv.Type))
		}
	case *types.Array:
		if int64(len(x.Elts)) != u.Len() {
			c.fail(x.Pos(), "partial array literal zero-fills elements")
		}
		for _, elt := range x.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				c.value(kv.Value)
				continue
			}
			c.value(elt)
		}
	default:
		c.fail(x.Pos(), "%s literal is mutable (use a value struct or array)", c.m.TypeString(tv.Type))
		return
	}
	c.valueType(x)
}

// pureCall admits calls in expression position only when they neither act nor fail.
func (c *checker) pureCall(x *ast.CallExpr) {
	cls := c.m.Classify(c.info, x)
	switch cls.Kind {
	case CallConversion, CallBuiltin:
		for _, a := range x.Args {
			c.value(a)
		}
		c.valueType(x)
	case CallLeaf:
		if cls.Recv != nil {
			c.value(cls.Recv)
		}
		for _, a := range x.Args {
			c.value(a)
		}
		c.valueType(x)
	case CallForbidden:
		c.fail(x.Pos(), "%s", cls.Why+forbiddenHint(cls.Label))
	case CallFallibleLeaf, CallPort, CallLogic, CallDynamic, CallUnknown:
		c.report(RuleFGCBV, x.Pos(), "%s is nested inside an expression (bind it on its own line first: `v := %s(...)`)", cls.Label, types.ExprString(x.Fun))
		if cls.IsUnknown() {
			c.report(RuleEffectRow, x.Pos(), "unclassified call %s has unknown effects: %s", cls.Label, cls.Why)
		}
	}
}

func forbiddenHint(name string) string {
	switch name {
	case "panic", "recover":
		return " (return an error)"
	case "new", "make", "append", "copy", "delete", "clear", "close":
		return " (it creates or mutates shared state; use values or a port)"
	}
	return ""
}
