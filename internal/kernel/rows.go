package kernel

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Row is the inferred effect row and error set of a function.
//
//goscope:partial
type Row struct {
	Effects   []string
	Errors    []string
	Recursive bool
}

// UnknownPrefix marks an unclassified callee inside an effect row (the top effect).
const UnknownPrefix = "?"

// Outcome describes a three-valued result: an enum (or one-field view of a struct) with
// constants suffixed Done, Rejected, and Unknown.
//
//goscope:partial
type Outcome struct {
	Field    string // struct field holding the enum; "" when the result is the enum
	Done     *types.Const
	Rejected *types.Const
	Unknown  *types.Const

	field *types.Var
}

// OutcomeOf returns the three-valued shape of t, or nil.
func (m *Module) OutcomeOf(t types.Type) *Outcome {
	if t == nil {
		return nil
	}
	if o := m.outcomeEnum(t); o != nil {
		return o
	}
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return nil
	}
	var found *Outcome
	for i := range st.NumFields() {
		if o := m.outcomeEnum(st.Field(i).Type()); o != nil {
			if found != nil {
				return nil
			}
			o.Field, o.field = st.Field(i).Name(), st.Field(i)
			found = o
		}
	}
	return found
}

func (m *Module) outcomeEnum(t types.Type) *Outcome {
	enum := m.EnumOf(t)
	if enum == nil || len(enum.Members) < 3 {
		return nil
	}
	out := &Outcome{}
	for _, c := range enum.Members {
		switch {
		case strings.HasSuffix(c.Name(), "Done"):
			out.Done = c
		case strings.HasSuffix(c.Name(), "Rejected"):
			out.Rejected = c
		case strings.HasSuffix(c.Name(), "Unknown"):
			out.Unknown = c
		}
	}
	if out.Done == nil || out.Rejected == nil || out.Unknown == nil {
		return nil
	}
	return out
}

// Infer computes the effect row and error set of the function with the given key.
func (m *Module) Infer(key string) Row {
	if r, ok := m.rows[key]; ok {
		if r == nil {
			// A cycle: its effects cannot be folded, so say so rather than under-report.
			return Row{Effects: []string{UnknownPrefix + "recursion"}, Recursive: true}
		}
		return *r
	}
	f := m.funcs[key]
	if f == nil || f.Decl.Body == nil {
		return Row{Effects: []string{UnknownPrefix + key}}
	}
	m.rows[key] = nil // in progress
	row := Row{}
	effects := make(map[string]bool)
	info := f.Pkg.TypesInfo
	ast.Inspect(f.Decl.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		cls := m.Classify(info, call)
		switch cls.Kind {
		case CallPort:
			effects[cls.Label] = true
		case CallLogic:
			sub := m.Infer(cls.Key)
			row.Recursive = row.Recursive || sub.Recursive
			for _, e := range sub.Effects {
				effects[e] = true
			}
		case CallDynamic, CallUnknown:
			effects[UnknownPrefix+cls.Label] = true
		case CallConversion, CallBuiltin, CallLeaf, CallFallibleLeaf, CallForbidden:
		}
		return true
	})
	row.Effects = sortedKeys(effects)
	if sig, ok := f.Obj.Type().(*types.Signature); ok {
		flow := &errFlow{m: m, f: f, info: info, sig: sig, out: make(map[string]bool)}
		flow.stmts(f.Decl.Body.List, make(errEnv))
		row.Errors = sortedKeys(flow.out)
	}
	m.rows[key] = &row
	return row
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

type errEnv map[types.Object]map[string]bool

func (e errEnv) clone() errEnv {
	out := make(errEnv, len(e))
	for k, v := range e {
		out[k] = v
	}
	return out
}

func (e errEnv) join(o errEnv) {
	for k, v := range o {
		merged := make(map[string]bool, len(v)+len(e[k]))
		for s := range e[k] {
			merged[s] = true
		}
		for s := range v {
			merged[s] = true
		}
		e[k] = merged
	}
}

// errFlow is a reaching-definitions analysis of error values over the structured syntax.
type errFlow struct {
	m    *Module
	f    *Func
	info *types.Info
	sig  *types.Signature
	out  map[string]bool
}

func (x *errFlow) stmts(list []ast.Stmt, env errEnv) {
	for _, s := range list {
		x.stmt(s, env)
	}
}

// branches evaluates alternative bodies from env and joins the ones that fall through.
func (x *errFlow) branches(env errEnv, exhaustive bool, bodies ...[]ast.Stmt) {
	merged := make(errEnv)
	if !exhaustive {
		merged.join(env)
	}
	for _, body := range bodies {
		branch := env.clone()
		x.stmts(body, branch)
		if !terminates(body) {
			merged.join(branch)
		}
	}
	clear(env)
	for k, v := range merged {
		env[k] = v
	}
}

func terminates(body []ast.Stmt) bool {
	if len(body) == 0 {
		return false
	}
	switch s := body[len(body)-1].(type) {
	case *ast.ReturnStmt:
		return true
	case *ast.BlockStmt:
		return terminates(s.List)
	}
	return false
}

func (x *errFlow) stmt(s ast.Stmt, env errEnv) {
	switch st := s.(type) {
	case *ast.AssignStmt:
		x.assign(st.Lhs, st.Rhs, env)
	case *ast.DeclStmt:
		if gd, ok := st.Decl.(*ast.GenDecl); ok {
			for _, spec := range gd.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					lhs := make([]ast.Expr, len(vs.Names))
					for i, n := range vs.Names {
						lhs[i] = n
					}
					x.assign(lhs, vs.Values, env)
				}
			}
		}
	case *ast.ReturnStmt:
		res := x.sig.Results()
		if n := res.Len(); n > 0 && len(st.Results) == n && IsError(res.At(n-1).Type()) {
			for s := range x.expr(st.Results[n-1], env) {
				x.out[s] = true
			}
		}
	case *ast.IfStmt:
		x.stmt(st.Init, env)
		var elseBody []ast.Stmt
		if st.Else != nil {
			elseBody = []ast.Stmt{st.Else}
		}
		x.branches(env, true, st.Body.List, elseBody)
	case *ast.BlockStmt:
		x.stmts(st.List, env)
	case *ast.SwitchStmt:
		x.stmt(st.Init, env)
		x.clauses(st.Body, env)
	case *ast.TypeSwitchStmt:
		x.stmt(st.Init, env)
		x.clauses(st.Body, env)
	case *ast.ForStmt:
		x.stmt(st.Init, env)
		x.branches(env, false, st.Body.List)
		x.branches(env, false, st.Body.List)
	case *ast.RangeStmt:
		x.branches(env, false, st.Body.List)
		x.branches(env, false, st.Body.List)
	case *ast.LabeledStmt:
		x.stmt(st.Stmt, env)
	}
}

func (x *errFlow) clauses(body *ast.BlockStmt, env errEnv) {
	var bodies [][]ast.Stmt
	for _, raw := range body.List {
		if cc, ok := raw.(*ast.CaseClause); ok {
			bodies = append(bodies, cc.Body)
		}
	}
	x.branches(env, false, bodies...)
}

func (x *errFlow) assign(lhs, rhs []ast.Expr, env errEnv) {
	for i, l := range lhs {
		id, ok := l.(*ast.Ident)
		if !ok {
			continue
		}
		obj := x.info.ObjectOf(id)
		if obj == nil || !IsError(obj.Type()) {
			continue
		}
		switch {
		case len(lhs) == len(rhs):
			env[obj] = x.expr(rhs[i], env)
		case len(rhs) == 1:
			env[obj] = x.expr(rhs[0], env)
		}
	}
}

func set(items ...string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, i := range items {
		out[i] = true
	}
	return out
}

// ErrorName labels a sentinel relative to the package that returns it.
func (m *Module) ErrorName(v *types.Var, from string) string {
	if v.Pkg() == nil || v.Pkg().Path() == from {
		return v.Name()
	}
	return v.Pkg().Name() + "." + v.Name()
}

func (x *errFlow) expr(e ast.Expr, env errEnv) map[string]bool {
	e = unparen(e)
	if tv, ok := x.info.Types[e]; ok && tv.IsNil() {
		return set()
	}
	switch v := e.(type) {
	case *ast.Ident:
		if o, ok := x.info.Uses[v].(*types.Var); ok {
			if IsSentinelVar(o) {
				return set(x.m.ErrorName(o, x.f.Pkg.PkgPath))
			}
			if s, ok := env[o]; ok {
				return s
			}
			return set("param")
		}
	case *ast.SelectorExpr:
		if o, ok := x.info.Uses[v.Sel].(*types.Var); ok && IsSentinelVar(o) {
			return set(x.m.ErrorName(o, x.f.Pkg.PkgPath))
		}
	case *ast.CompositeLit:
		if tv, ok := x.info.Types[v]; ok && tv.Type != nil {
			return set(x.m.TypeString(tv.Type))
		}
	case *ast.CallExpr:
		return x.call(v, env)
	}
	return set("?")
}

func (x *errFlow) call(v *ast.CallExpr, env errEnv) map[string]bool {
	cls := x.m.Classify(x.info, v)
	switch cls.Label {
	case "errors.New", "fmt.Errorf", "errors.Join":
		out := set()
		for _, a := range v.Args {
			if tv, ok := x.info.Types[a]; ok && tv.Type != nil && IsError(tv.Type) {
				for s := range x.expr(a, env) {
					out[s] = true
				}
			}
		}
		if len(out) == 0 && len(v.Args) > 0 {
			msg := "?"
			if tv, ok := x.info.Types[v.Args[0]]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
				msg = constant.StringVal(tv.Value)
			}
			out["new("+strconv.Quote(msg)+")"] = true
		}
		return out
	}
	switch cls.Kind {
	case CallPort, CallFallibleLeaf:
		return set(cls.Label)
	case CallLogic:
		return set(x.m.Infer(cls.Key).Errors...)
	case CallConversion:
		return set(cls.Label)
	case CallBuiltin, CallLeaf, CallForbidden, CallDynamic, CallUnknown:
	}
	return set("?")
}

// ResolvedTransition is a transition directive bound to a concrete state enum.
//
//goscope:partial
type ResolvedTransition struct {
	Enum *Enum
	From []*types.Const
	To   []*types.Const
}

// Transitions resolves every transition directive of f; problems are returned as messages.
func (m *Module) Transitions(f *Func) ([]ResolvedTransition, []string) {
	var out []ResolvedTransition
	var problems []string
	for _, arg := range Directives([]*ast.CommentGroup{f.Decl.Doc}, "transition") {
		t, ok := ParseTransition(arg)
		if !ok {
			problems = append(problems, "malformed transition \""+arg+"\" (want `From -> To`)")
			continue
		}
		var matches []ResolvedTransition
		keys := make([]string, 0, len(m.enums))
		for k := range m.enums {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			enum := m.enums[k]
			from, okFrom := resolveStates(enum, t.From)
			to, okTo := resolveStates(enum, t.To)
			if okFrom && okTo {
				matches = append(matches, ResolvedTransition{Enum: enum, From: from, To: to})
			}
		}
		if len(matches) > 1 {
			used := signatureTypes(f.Obj)
			var narrowed []ResolvedTransition
			for _, c := range matches {
				if used[c.Enum.Key] {
					narrowed = append(narrowed, c)
				}
			}
			matches = narrowed
		}
		if len(matches) != 1 {
			problems = append(problems, "transition \""+arg+"\" does not name the constants of exactly one state type")
			continue
		}
		out = append(out, matches[0])
	}
	return out, problems
}

func resolveStates(enum *Enum, names []string) ([]*types.Const, bool) {
	var out []*types.Const
	for _, name := range names {
		var exact, suffix []*types.Const
		for _, c := range enum.Members {
			if c.Name() == name {
				exact = append(exact, c)
			} else if strings.HasSuffix(c.Name(), name) {
				suffix = append(suffix, c)
			}
		}
		switch {
		case len(exact) == 1:
			out = append(out, exact[0])
		case len(suffix) == 1:
			out = append(out, suffix[0])
		default:
			return nil, false
		}
	}
	return out, true
}

// signatureTypes lists the named types reachable from parameters, receiver, and their fields.
func signatureTypes(fn *types.Func) map[string]bool {
	out := make(map[string]bool)
	var visit func(t types.Type)
	visit = func(t types.Type) {
		if named, ok := types.Unalias(t).(*types.Named); ok {
			key := TypeKey(named)
			if out[key] {
				return
			}
			out[key] = true
		}
		if st, ok := t.Underlying().(*types.Struct); ok {
			for i := range st.NumFields() {
				visit(st.Field(i).Type())
			}
		}
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok {
		return out
	}
	if r := sig.Recv(); r != nil {
		visit(r.Type())
	}
	for i := range sig.Params().Len() {
		visit(sig.Params().At(i).Type())
	}
	for i := range sig.Results().Len() {
		visit(sig.Results().At(i).Type())
	}
	return out
}

// declaredRows enforces that inferred behaviour stays within the function's directives.
func (c *checker) declaredRows(d *ast.FuncDecl, file *ast.File, obj *types.Func) {
	key := FuncKey(obj)
	f := c.m.funcs[key]
	if f == nil || f.Decl != d {
		return
	}
	docs := []*ast.CommentGroup{d.Doc}
	row := c.m.Infer(key)
	if row.Recursive {
		c.fail(d.Pos(), "%s is in or reaches a recursive call cycle: termination and effects are unbounded (use a bounded for loop)", d.Name.Name)
	}
	labels := c.m.PortOps()
	rowFail := func(format string, args ...any) {
		c.report(RuleEffectRow, d.Pos(), format, args...)
	}

	if args := Directives(docs, "effects"); len(args) > 0 {
		declared := make(map[string]bool)
		for _, a := range args {
			for _, l := range List(a) {
				if l == "none" {
					continue
				}
				l = c.m.ResolveLabel(f, l)
				if _, known := labels[l]; !known {
					rowFail("declared effect %s is not an operation of any declared port", l)
				}
				declared[l] = true
			}
		}
		for _, e := range row.Effects {
			if !declared[e] {
				rowFail("undeclared effect %s in %s (add it to //goscope:effects, or remove the call)", e, d.Name.Name)
			}
		}
	}
	if args := Directives(docs, "errors"); len(args) > 0 {
		declared := make(map[string]bool)
		for _, a := range args {
			for _, l := range List(a) {
				declared[c.m.ResolveLabel(f, l)] = true
			}
		}
		for _, e := range row.Errors {
			if !declared[e] && !(declared["new"] && strings.HasPrefix(e, "new(")) {
				rowFail("undeclared error %s from %s (add it to //goscope:errors)", e, d.Name.Name)
			}
		}
	}
	for _, a := range Directives(docs, "undo") {
		for _, l := range List(a) {
			l = c.m.ResolveLabel(f, l)
			found := false
			for _, e := range row.Effects {
				found = found || e == l
			}
			if !found {
				rowFail("declared undo %s is never invoked by %s", l, d.Name.Name)
			}
		}
	}

	resolved, problems := c.m.Transitions(f)
	for _, p := range problems {
		rowFail("%s", p)
	}
	if len(resolved) == 0 {
		return
	}
	for _, enum := range transitionEnums(resolved) {
		targets := make(map[string]bool)
		for _, t := range resolved {
			if t.Enum == enum {
				for _, to := range t.To {
					targets[to.Val().ExactString()] = true
				}
			}
		}
		written := make(map[string]bool)
		c.writtenStates(d.Body, func(pos token.Pos, e *Enum, v constant.Value) {
			if e == enum && !targets[v.ExactString()] {
				written[v.ExactString()] = true
				rowFail("%s writes state %s outside its declared //goscope:transition targets", d.Name.Name, v.ExactString())
			}
		})
		c.movedStates(f, enum, resolved, written, rowFail)
	}
}

// transitionEnums lists the state types the directives of one function speak about.
func transitionEnums(resolved []ResolvedTransition) []*Enum {
	var out []*Enum
	for _, t := range resolved {
		if !slices.Contains(out, t.Enum) {
			out = append(out, t.Enum)
		}
	}
	return out
}

// movedStates enters the function in every state of the enum and compares the states it hands on,
// whoever computes them, with the declared transitions. A move the analysis cannot follow leaves
// the declaration unverified, which is a finding too. reported holds the undeclared targets already
// found in the function's own body.
func (c *checker) movedStates(f *Func, enum *Enum, resolved []ResolvedTransition, reported map[string]bool, fail func(string, ...any)) {
	fl := c.m.Flow(f)
	sub := fl.Subject(enum)
	name := f.Decl.Name.Name
	sources := enum.Members
	if sub.Root == nil {
		sources = []*types.Const{nil} // it creates states without receiving one
	}
	var unclear []string
	for _, from := range sources {
		allowed := make(map[string]bool)
		known := from == nil
		source, state := "a new value", ""
		if from != nil {
			source, state = from.Name(), from.Val().ExactString()
		}
		for _, t := range resolved {
			if t.Enum != enum || (from != nil && !slices.Contains(t.From, from)) {
				continue
			}
			known = true
			for _, to := range t.To {
				allowed[to.Val().ExactString()] = true
			}
		}
		moves := fl.Moves(sub, state)
		if moves.Unknown {
			unclear = append(unclear, source)
		}
		var undeclared []string
		for _, to := range enum.Members {
			val := to.Val().ExactString()
			if slices.Contains(moves.Writes, val) && val != state && !allowed[val] && !(known && reported[val]) {
				undeclared = append(undeclared, to.Name())
			}
		}
		switch {
		case len(undeclared) == 0:
		case known:
			fail("%s moves %s to %s, outside its declared //goscope:transition targets", name, source, strings.Join(undeclared, ", "))
		default:
			fail("%s accepts undeclared source state %s and moves it to %s (add it to //goscope:transition, or reject it)", name, source, strings.Join(undeclared, ", "))
		}
	}
	if len(unclear) > 0 {
		fail("%s hands on a state that cannot be determined when it starts from %s, so its //goscope:transition is unverified (set the state to a constant, directly or in a pure helper)", name, strings.Join(unclear, ", "))
	}
}

// writtenStates visits enum constants that flow into data, skipping comparisons and case labels.
func (c *checker) writtenStates(body ast.Node, fn func(token.Pos, *Enum, constant.Value)) {
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.BinaryExpr:
			if x.Op == token.EQL || x.Op == token.NEQ {
				return false
			}
		case *ast.CaseClause:
			for _, s := range x.Body {
				c.writtenStates(s, fn)
			}
			return false
		case ast.Expr:
			if tv, ok := c.info.Types[x]; ok && tv.Value != nil && tv.Type != nil {
				if enum := c.m.EnumOf(tv.Type); enum != nil {
					fn(x.Pos(), enum, tv.Value)
					return false
				}
			}
		}
		return true
	})
}
