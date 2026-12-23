package view

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"sort"
	"strconv"
	"strings"

	"github.com/local/goscope/internal/config"
	"github.com/local/goscope/internal/kernel"
)

// The executor is a single-fault abstract machine over the structured syntax. Every operation
// forks into success and each of its failure fates; after the first fault later operations
// succeed, except undo operations, which may fail once more. Predicates it cannot decide are
// kept verbatim and explored both ways. Loops are unrolled zero or one time.

const maxPaths = 4096

// Failure fates of one operation.
const (
	fateError    = "E"
	fateRejected = "R"
	fateUnknown  = "U"
)

type valueKind int

const (
	valOpaque valueKind = iota
	valNil
	valConst
	valError   // error result of an operation
	valOutcome // three-valued result of an operation
)

//goscope:partial
type value struct {
	kind   valueKind
	op     string // fault identity of the producing operation
	failed bool
	val    string // exact constant
	field  string // struct field carrying a three-valued outcome
}

type ternary int

const (
	undecided ternary = iota
	yes
	no
)

func truth(b bool) ternary {
	if b {
		return yes
	}
	return no
}

func (t ternary) not() ternary {
	switch t {
	case yes:
		return no
	case no:
		return yes
	case undecided:
	}
	return undecided
}

//goscope:partial
type fault struct {
	site      int
	id        string
	label     string
	fate      string
	committed []string
	unknown   []string
	second    string // label of an undo that also failed
	undoneAt  int    // compensations already performed before the fault
}

//goscope:partial
type pstate struct {
	env       map[types.Object]value
	committed []string
	fault     *fault
	trail     []string
	trailC    []string
	undone    []string
	observed  bool
	inLoop    int

	ret      string
	retCanon string
	errClass string // "ok", "nil", "error", "maybe"
	exitAt   int    // source line of the terminating return

	// State-matrix assumptions.
	subject     string
	written     []string
	decided     bool
	byDefault   bool
	fellThrough bool
}

func (s *pstate) clone() *pstate {
	c := *s
	c.env = make(map[types.Object]value, len(s.env))
	for k, v := range s.env {
		c.env[k] = v
	}
	c.committed = append([]string(nil), s.committed...)
	c.trail = append([]string(nil), s.trail...)
	c.trailC = append([]string(nil), s.trailC...)
	c.undone = append([]string(nil), s.undone...)
	c.written = append([]string(nil), s.written...)
	if s.fault != nil {
		f := *s.fault
		f.unknown = append([]string(nil), s.fault.unknown...)
		c.fault = &f
	}
	return &c
}

type control int

const (
	ctlNext control = iota
	ctlReturn
	ctlBreak
	ctlContinue
)

type cont func(*pstate, control)

// assumption pins the state subject and, optionally, the sealed event variant of one matrix cell.
//
//goscope:partial
type assumption struct {
	subject string // canonical source of the state expression
	value   string // exact constant of the state
	enum    *kernel.Enum
	event   string // canonical source of the type-switch subject
	variant string // TypeKey of the assumed variant
}

// summary is the effect of calling a logic function, as seen by its caller.
//
//goscope:partial
type summary struct {
	commit  []string
	undone  []string
	residue []string
	unknown []string
}

type analyzer struct {
	m         *kernel.Module
	summaries map[string]*summary
	pairing   map[string][]string // undo label -> forward labels
}

func newAnalyzer(m *kernel.Module) *analyzer {
	a := &analyzer{m: m, summaries: make(map[string]*summary), pairing: make(map[string][]string)}
	keys := make([]string, 0, len(m.Cfg.Ports))
	for k := range m.Cfg.Ports {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		spec := m.Cfg.Ports[k]
		if spec.Kind == config.KindUndo && spec.Compensates != "" {
			a.pairing[shortLabel(k)] = append(a.pairing[shortLabel(k)], shortLabel(spec.Compensates))
		}
	}
	return a
}

func shortLabel(key string) string {
	_, iface, method, ok := config.SplitPortKey(key)
	if !ok {
		return key
	}
	return iface + "." + method
}

//goscope:partial
type machine struct {
	a         *analyzer
	x         *funcCtx
	nofault   bool
	assume    *assumption
	budget    int
	truncated bool
	paths     []*pstate
	undoDecl  []string
}

func (a *analyzer) newMachine(x *funcCtx) *machine {
	var undo []string
	for _, arg := range kernel.Directives([]*ast.CommentGroup{x.f.Decl.Doc}, "undo") {
		for _, l := range kernel.List(arg) {
			undo = append(undo, a.m.ResolveLabel(x.f, l))
		}
	}
	return &machine{a: a, x: x, budget: maxPaths, undoDecl: undo}
}

func (v *machine) run() {
	if v.x.f.Decl.Body == nil {
		return
	}
	start := &pstate{env: make(map[types.Object]value)}
	v.stmts(v.x.f.Decl.Body.List, start, func(s *pstate, c control) {
		if c != ctlReturn {
			s.ret, s.retCanon, s.errClass = "falls off the end", "end", "ok"
		}
		v.paths = append(v.paths, s)
	})
}

// fork reports whether another path may be explored.
func (v *machine) fork() bool {
	if v.budget <= 0 {
		v.truncated = true
		return false
	}
	v.budget--
	return true
}

func (v *machine) stmts(list []ast.Stmt, s *pstate, k cont) {
	if len(list) == 0 {
		k(s, ctlNext)
		return
	}
	v.stmt(list[0], s, func(next *pstate, c control) {
		if c == ctlNext {
			v.stmts(list[1:], next, k)
			return
		}
		k(next, c)
	})
}

func (v *machine) stmt(st ast.Stmt, s *pstate, k cont) {
	switch n := st.(type) {
	case *ast.AssignStmt:
		v.assign(n.Lhs, n.Rhs, n.Tok, s, k)
	case *ast.DeclStmt:
		gd, ok := n.Decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			k(s, ctlNext)
			return
		}
		var specs []ast.Stmt
		for _, spec := range gd.Specs {
			if vs, ok := spec.(*ast.ValueSpec); ok && len(vs.Values) > 0 {
				lhs := make([]ast.Expr, len(vs.Names))
				for i, id := range vs.Names {
					lhs[i] = id
				}
				specs = append(specs, &ast.AssignStmt{Lhs: lhs, Tok: token.DEFINE, Rhs: vs.Values, TokPos: vs.Pos()})
			}
		}
		v.stmts(specs, s, k)
	case *ast.ExprStmt:
		if call, ok := ast.Unparen(n.X).(*ast.CallExpr); ok {
			if site := v.x.sites[call]; site != nil {
				v.operate(site, nil, s, k)
				return
			}
		}
		k(s, ctlNext)
	case *ast.IncDecStmt:
		v.forget(n.X, s)
		k(s, ctlNext)
	case *ast.ReturnStmt:
		v.ret(n, s, k)
	case *ast.BlockStmt:
		v.stmts(n.List, s, k)
	case *ast.IfStmt:
		then := func(s *pstate) {
			v.branch(n.Cond, s, func(t *pstate) { v.stmts(n.Body.List, t, k) }, func(f *pstate) {
				if n.Else == nil {
					k(f, ctlNext)
					return
				}
				v.stmt(n.Else, f, k)
			})
		}
		v.withInit(n.Init, s, then, k)
	case *ast.SwitchStmt:
		v.withInit(n.Init, s, func(s *pstate) { v.switchStmt(n, s, k) }, k)
	case *ast.TypeSwitchStmt:
		v.withInit(n.Init, s, func(s *pstate) { v.typeSwitch(n, s, k) }, k)
	case *ast.ForStmt:
		v.withInit(n.Init, s, func(s *pstate) { v.loop(n.Body, s, k) }, k)
	case *ast.RangeStmt:
		v.loop(n.Body, s, k)
	case *ast.BranchStmt:
		switch n.Tok {
		case token.BREAK:
			k(s, ctlBreak)
		case token.CONTINUE:
			k(s, ctlContinue)
		default:
			k(s, ctlNext)
		}
	default:
		k(s, ctlNext)
	}
}

func (v *machine) withInit(init ast.Stmt, s *pstate, body func(*pstate), k cont) {
	if init == nil {
		body(s)
		return
	}
	v.stmt(init, s, func(next *pstate, c control) {
		if c != ctlNext {
			k(next, c)
			return
		}
		body(next)
	})
}

// branch explores the arms a condition allows, recording undecided predicates after a fault.
func (v *machine) branch(cond ast.Expr, s *pstate, then, els func(*pstate)) {
	switch v.eval(cond, s) {
	case yes:
		then(s)
	case no:
		els(s)
	case undecided:
		disp, canon := v.x.src(cond), v.x.canon.String(cond)
		if v.fork() {
			other := s.clone()
			other.predicate("unless "+disp, "unless "+canon)
			defer els(other)
		}
		s.predicate("when "+disp, "when "+canon)
		then(s)
	}
}

func (s *pstate) predicate(disp, canon string) {
	if s.fault != nil {
		s.trail = append(s.trail, "["+disp+"]")
		s.trailC = append(s.trailC, "["+canon+"]")
	}
}

func (v *machine) switchStmt(n *ast.SwitchStmt, s *pstate, k cont) {
	after := func(next *pstate, c control) {
		if c == ctlBreak {
			c = ctlNext
		}
		k(next, c)
	}
	var tag value
	var enum *kernel.Enum
	subject := false
	if n.Tag != nil {
		tag = v.valueOf(n.Tag, s)
		v.observe(tag, s)
		subject = v.isSubject(n.Tag)
		if tv, ok := v.x.info.Types[n.Tag]; ok {
			enum = v.x.m.EnumOf(tv.Type)
		}
	}
	var clauses []*ast.CaseClause
	var dflt *ast.CaseClause
	for _, raw := range n.Body.List {
		if cc, ok := raw.(*ast.CaseClause); ok {
			if cc.List == nil {
				dflt = cc
				continue
			}
			clauses = append(clauses, cc)
		}
	}
	covered := make(map[string]bool)
	for _, cc := range clauses {
		for _, e := range cc.List {
			if tv, ok := v.x.info.Types[e]; ok && tv.Value != nil {
				covered[tv.Value.ExactString()] = true
			}
		}
	}
	exhaustive := enum != nil && len(enum.Members) > 0
	if exhaustive {
		for _, m := range enum.Members {
			exhaustive = exhaustive && covered[m.Val().ExactString()]
		}
	}

	var try func(i int, s *pstate)
	try = func(i int, s *pstate) {
		if i == len(clauses) {
			switch {
			case dflt != nil:
				if subject {
					s.decided, s.byDefault = true, true
				}
				v.stmts(dflt.Body, s, after)
			default:
				if subject {
					s.fellThrough = true
				}
				k(s, ctlNext)
			}
			return
		}
		cc := clauses[i]
		match := no
		var preds, canon []string
		for _, e := range cc.List {
			var t ternary
			if n.Tag == nil {
				t = v.eval(e, s)
			} else {
				t = v.equal(tag, v.valueOf(e, s))
			}
			if t == yes {
				match = yes
				break
			}
			if t == undecided {
				match = undecided
				preds = append(preds, v.x.src(e))
				canon = append(canon, v.x.canon.String(e))
			}
		}
		disp, key := strings.Join(preds, " || "), strings.Join(canon, " || ")
		if n.Tag != nil {
			disp, key = v.x.src(n.Tag)+" == "+strings.Join(preds, ", "), v.x.canon.String(n.Tag)+" == "+key
		}
		switch match {
		case yes:
			if subject {
				s.decided = true
			}
			v.stmts(cc.Body, s, after)
		case no:
			try(i+1, s)
		case undecided:
			// The last clause of an exhaustive switch on an unknown value is the only remainder.
			last := exhaustive && i == len(clauses)-1 && dflt == nil
			if !last && v.fork() {
				other := s.clone()
				defer try(i+1, other)
			}
			s.predicate("when "+disp, "when "+key)
			v.stmts(cc.Body, s, after)
		}
	}
	try(0, s)
}

func (v *machine) typeSwitch(n *ast.TypeSwitchStmt, s *pstate, k cont) {
	after := func(next *pstate, c control) {
		if c == ctlBreak {
			c = ctlNext
		}
		k(next, c)
	}
	subject, _ := kernel.TypeSwitchSubject(n)
	pinned := v.assume != nil && subject != nil && v.assume.event != "" && v.x.src(subject) == v.assume.event
	var dflt *ast.CaseClause
	var clauses []*ast.CaseClause
	for _, raw := range n.Body.List {
		if cc, ok := raw.(*ast.CaseClause); ok {
			if cc.List == nil {
				dflt = cc
				continue
			}
			clauses = append(clauses, cc)
		}
	}
	names := func(cc *ast.CaseClause) []string {
		var out []string
		for _, e := range cc.List {
			if tv, ok := v.x.info.Types[e]; ok && tv.Type != nil {
				if named, ok := types.Unalias(tv.Type).(*types.Named); ok {
					out = append(out, kernel.TypeKey(named))
				}
			}
		}
		return out
	}
	if pinned {
		for _, cc := range clauses {
			for _, name := range names(cc) {
				if name == v.assume.variant {
					v.stmts(cc.Body, s, after)
					return
				}
			}
		}
		if dflt != nil {
			s.byDefault = true
			v.stmts(dflt.Body, s, after)
			return
		}
		s.fellThrough = true
		k(s, ctlNext)
		return
	}
	covered := make(map[string]bool)
	for _, cc := range clauses {
		for _, name := range names(cc) {
			covered[name] = true
		}
	}
	exhaustive := false
	if subject != nil {
		if tv, ok := v.x.info.Types[subject]; ok {
			if sum := v.x.m.SumOf(tv.Type); sum != nil {
				exhaustive = true
				for _, variant := range sum.Variants {
					if named, ok := types.Unalias(variant.Type()).(*types.Named); ok {
						exhaustive = exhaustive && covered[kernel.TypeKey(named)]
					}
				}
			}
		}
	}
	all := append([]*ast.CaseClause(nil), clauses...)
	if dflt != nil {
		all = append(all, dflt)
	}
	implicit := dflt == nil && !exhaustive
	for i, cc := range all {
		last := i == len(all)-1 && !implicit
		branch := s
		if !last {
			if !v.fork() {
				continue
			}
			branch = s.clone()
		}
		disp, canon := v.x.exprs(cc.List)
		if cc.List == nil {
			disp, canon = "default", "default"
		}
		branch.predicate("when "+v.x.src(subject)+" is "+disp, "when-type "+canon)
		v.stmts(cc.Body, branch, after)
	}
	if implicit {
		k(s, ctlNext)
	}
}

// loop explores zero iterations and one representative iteration.
func (v *machine) loop(body *ast.BlockStmt, s *pstate, k cont) {
	if v.fork() {
		skip := s.clone()
		defer k(skip, ctlNext)
	}
	var prior []string
	ast.Inspect(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if site := v.x.sites[call]; site != nil {
				for _, label := range v.writesOf(site) {
					prior = append(prior, label+" (prior iterations)")
				}
			}
		}
		return true
	})
	s.committed = union(s.committed, prior)
	s.inLoop++
	// Values assigned by the loop body are not known at the start of an arbitrary iteration.
	ast.Inspect(body, func(n ast.Node) bool {
		if a, ok := n.(*ast.AssignStmt); ok {
			for _, l := range a.Lhs {
				v.forget(l, s)
			}
		}
		return true
	})
	v.stmts(body.List, s, func(next *pstate, c control) {
		if c == ctlReturn {
			k(next, c)
			return
		}
		next.inLoop--
		k(next, ctlNext)
	})
}

func (v *machine) forget(target ast.Expr, s *pstate) {
	for {
		switch x := ast.Unparen(target).(type) {
		case *ast.SelectorExpr:
			target = x.X
			continue
		case *ast.Ident:
			if obj := v.x.info.ObjectOf(x); obj != nil {
				delete(s.env, obj)
			}
		}
		return
	}
}

func (v *machine) assign(lhs, rhs []ast.Expr, tok token.Token, s *pstate, k cont) {
	if len(rhs) == 1 {
		if call, ok := ast.Unparen(rhs[0]).(*ast.CallExpr); ok {
			if site := v.x.sites[call]; site != nil {
				v.operate(site, lhs, s, k)
				return
			}
		}
	}
	values := make([]value, len(lhs))
	for i := range lhs {
		if len(lhs) == len(rhs) && (tok == token.ASSIGN || tok == token.DEFINE) {
			values[i] = v.valueOf(rhs[i], s)
		}
	}
	for _, r := range rhs {
		v.recordWrites(r, s)
	}
	for i, l := range lhs {
		v.bind(l, values[i], s)
	}
	k(s, ctlNext)
}

func (v *machine) bind(l ast.Expr, val value, s *pstate) {
	if id, ok := l.(*ast.Ident); ok {
		if obj := v.x.info.ObjectOf(id); obj != nil {
			s.env[obj] = val
		}
		return
	}
	if v.isSubject(l) {
		// The pinned state has been overwritten; later reads are no longer the assumed one.
		s.subject = "written"
	}
	v.forget(l, s)
}

func (v *machine) recordWrites(root ast.Node, s *pstate) {
	if v.assume == nil || v.assume.enum == nil {
		return
	}
	ast.Inspect(root, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.BinaryExpr:
			if x.Op == token.EQL || x.Op == token.NEQ {
				return false
			}
		case ast.Expr:
			if tv, ok := v.x.info.Types[x]; ok && tv.Value != nil && tv.Type != nil {
				if e := v.x.m.EnumOf(tv.Type); e != nil && e.Key == v.assume.enum.Key {
					s.written = union(s.written, []string{tv.Value.ExactString()})
					return false
				}
			}
		}
		return true
	})
}

func (v *machine) ret(n *ast.ReturnStmt, s *pstate, k cont) {
	_, s.exitAt = v.x.m.Position(n.Pos())
	disp, canon := v.x.exprs(n.Results)
	s.ret, s.retCanon = strings.TrimSpace("return "+disp), "return "+canon
	s.errClass = "ok"
	for _, r := range n.Results {
		v.recordWrites(r, s)
		// Returning a failure, directly or wrapped, is handling it.
		ast.Inspect(r, func(x ast.Node) bool {
			if id, ok := x.(*ast.Ident); ok {
				if obj := v.x.info.Uses[id]; obj != nil {
					v.observe(s.env[obj], s)
				}
			}
			return true
		})
	}
	sig, ok := v.x.f.Obj.Type().(*types.Signature)
	if ok && len(n.Results) > 0 {
		last := sig.Results().Len() - 1
		if last >= 0 && len(n.Results) == last+1 && kernel.IsError(sig.Results().At(last).Type()) {
			s.errClass = v.classifyError(n.Results[last], s)
		}
	}
	k(s, ctlReturn)
}

func (v *machine) classifyError(e ast.Expr, s *pstate) string {
	val := v.valueOf(e, s)
	switch val.kind {
	case valNil:
		return "nil"
	case valError:
		if val.failed {
			return "error"
		}
		return "nil"
	case valOpaque, valConst, valOutcome:
	}
	if _, ok := ast.Unparen(e).(*ast.CompositeLit); ok {
		return "error"
	}
	return "maybe"
}

func (v *machine) observe(val value, s *pstate) {
	if s.fault != nil && val.op != "" && val.op == s.fault.id {
		s.observed = true
	}
}

func (v *machine) isSubject(e ast.Expr) bool {
	return v.assume != nil && v.assume.subject != "" && v.x.src(ast.Unparen(e)) == v.assume.subject
}

func (v *machine) valueOf(e ast.Expr, s *pstate) value {
	e = ast.Unparen(e)
	if v.isSubject(e) && s.subject != "written" {
		return value{kind: valConst, val: v.assume.value}
	}
	if tv, ok := v.x.info.Types[e]; ok {
		if tv.Value != nil {
			return value{kind: valConst, val: tv.Value.ExactString()}
		}
		if tv.IsNil() {
			return value{kind: valNil}
		}
	}
	switch x := e.(type) {
	case *ast.Ident:
		if obj, ok := v.x.info.Uses[x].(*types.Var); ok && kernel.IsSentinelVar(obj) {
			return value{kind: valError, failed: true}
		}
		if obj := v.x.info.Uses[x]; obj != nil {
			return s.env[obj]
		}
	case *ast.SelectorExpr:
		if obj, ok := v.x.info.Uses[x.Sel].(*types.Var); ok && kernel.IsSentinelVar(obj) {
			return value{kind: valError, failed: true}
		}
		if sel := v.x.info.Selections[x]; sel != nil && sel.Kind() == types.FieldVal {
			base := v.valueOf(x.X, s)
			if base.kind == valOutcome && base.field == x.Sel.Name {
				return value{kind: valOutcome, op: base.op, val: base.val}
			}
		}
	case *ast.CallExpr:
		switch v.x.m.Classify(v.x.info, x).Label {
		case "errors.New", "fmt.Errorf", "errors.Join":
			// A wrapper carries the identity of the failure it wraps.
			for _, a := range x.Args {
				if inner := v.valueOf(a, s); inner.kind == valError && inner.failed {
					return inner
				}
			}
			return value{kind: valError, failed: true}
		}
	}
	return value{}
}

func (v *machine) equal(a, b value) ternary {
	if a.kind == valNil {
		a, b = b, a
	}
	switch {
	case b.kind == valNil && a.kind == valNil:
		return yes
	case b.kind == valNil && a.kind == valError:
		return truth(!a.failed)
	case (a.kind == valConst || a.kind == valOutcome) && (b.kind == valConst || b.kind == valOutcome):
		if a.val == "" || b.val == "" || a.field != "" || b.field != "" {
			return undecided
		}
		return truth(a.val == b.val)
	}
	return undecided
}

func (v *machine) eval(e ast.Expr, s *pstate) ternary {
	e = ast.Unparen(e)
	if tv, ok := v.x.info.Types[e]; ok && tv.Value != nil && tv.Value.Kind() == constant.Bool {
		return truth(constant.BoolVal(tv.Value))
	}
	switch x := e.(type) {
	case *ast.UnaryExpr:
		if x.Op == token.NOT {
			return v.eval(x.X, s).not()
		}
	case *ast.BinaryExpr:
		switch x.Op {
		case token.LAND, token.LOR:
			l, r := v.eval(x.X, s), v.eval(x.Y, s)
			dominant := no
			if x.Op == token.LOR {
				dominant = yes
			}
			switch {
			case l == dominant || r == dominant:
				return dominant
			case l == undecided || r == undecided:
				return undecided
			}
			return dominant.not()
		case token.EQL, token.NEQ:
			a, b := v.valueOf(x.X, s), v.valueOf(x.Y, s)
			v.observe(a, s)
			v.observe(b, s)
			t := v.equal(a, b)
			if v.isSubject(x.X) || v.isSubject(x.Y) {
				s.decided = true
			}
			if x.Op == token.NEQ {
				return t.not()
			}
			return t
		}
		v.observe(v.valueOf(x.X, s), s)
		v.observe(v.valueOf(x.Y, s), s)
	case *ast.CallExpr:
		for _, a := range x.Args {
			v.observe(v.valueOf(a, s), s)
		}
		if v.x.m.Classify(v.x.info, x).Label == "errors.Is" && len(x.Args) == 2 {
			if a := v.valueOf(x.Args[0], s); a.kind == valError && !a.failed {
				return no
			}
		}
	case *ast.Ident:
		if val := v.valueOf(x, s); val.kind == valConst {
			return truth(val.val == "true")
		}
	}
	return undecided
}

// shape is the failure behaviour of one operation site.
//
//goscope:partial
type shape struct {
	sig      *types.Signature
	contract config.PortSpec
	declared bool
	outcome  *kernel.Outcome
	outAt    int // result index of the three-valued outcome, -1 if none
	errAt    int // result index of the error, -1 if none
}

func (v *machine) shapeOf(site *opSite) shape {
	sh := shape{sig: kernel.Signature(v.x.info, site.call), outAt: -1, errAt: -1}
	if site.cls.Kind == kernel.CallPort {
		sh.contract, sh.declared = v.a.m.Contract(site.cls.Port, site.cls.Method)
	}
	if sh.sig == nil {
		return sh
	}
	for i := range sh.sig.Results().Len() {
		t := sh.sig.Results().At(i).Type()
		if kernel.IsError(t) {
			sh.errAt = i
		} else if o := v.a.m.OutcomeOf(t); o != nil && sh.outAt < 0 {
			sh.outcome, sh.outAt = o, i
		}
	}
	return sh
}

func (sh shape) fates() []string {
	var out []string
	if sh.outcome != nil {
		out = append(out, fateRejected, fateUnknown)
	}
	if sh.errAt >= 0 {
		out = append(out, fateError)
	}
	return out
}

// leavesUnknown reports whether the fate leaves the operation's application undetermined.
func (v *machine) leavesUnknown(site *opSite, sh shape, fate string) bool {
	switch fate {
	case fateRejected:
		return false
	case fateUnknown:
		return true
	}
	switch site.cls.Kind {
	case kernel.CallPort:
		if sh.declared && (sh.contract.Kind == config.KindRead || sh.contract.Outcome == config.OutcomeError) {
			return false
		}
		return true
	case kernel.CallDynamic, kernel.CallUnknown:
		return true
	case kernel.CallLogic, kernel.CallFallibleLeaf, kernel.CallConversion, kernel.CallBuiltin, kernel.CallLeaf, kernel.CallForbidden:
	}
	return false
}

// writesOf lists the effects a successful execution of the site commits.
func (v *machine) writesOf(site *opSite) []string {
	switch site.cls.Kind {
	case kernel.CallPort:
		sh := v.shapeOf(site)
		if sh.declared && (sh.contract.Kind == config.KindRead || sh.contract.Kind == config.KindUndo) {
			return nil
		}
		return []string{site.label}
	case kernel.CallLogic:
		return v.a.summaryOf(site.cls.Key).commit
	case kernel.CallDynamic, kernel.CallUnknown:
		return []string{site.label}
	case kernel.CallFallibleLeaf, kernel.CallConversion, kernel.CallBuiltin, kernel.CallLeaf, kernel.CallForbidden:
	}
	return nil
}

func (v *machine) isUndo(site *opSite) bool {
	if site.cls.Kind != kernel.CallPort {
		return false
	}
	spec, ok := v.a.m.Contract(site.cls.Port, site.cls.Method)
	if ok {
		return spec.Kind == config.KindUndo
	}
	for _, u := range v.undoDecl {
		if u == site.label {
			return true
		}
	}
	return false
}

func (v *machine) compensate(undo string, s *pstate) {
	targets := v.a.pairing[undo]
	iface := ""
	if len(targets) == 0 {
		if dot := strings.LastIndexByte(undo, '.'); dot >= 0 {
			iface = undo[:dot+1]
		}
	}
	kept := s.committed[:0:0]
	for _, c := range s.committed {
		base, prior := strings.CutSuffix(c, " (prior iterations)")
		hit := iface != "" && strings.HasPrefix(base, iface)
		for _, t := range targets {
			hit = hit || base == t
		}
		// Only a compensating loop can reverse effects of earlier iterations.
		if hit && (!prior || s.inLoop > 0) {
			continue
		}
		kept = append(kept, c)
	}
	s.committed = kept
}

func (v *machine) succeed(site *opSite, s *pstate) {
	switch {
	case v.isUndo(site):
		v.compensate(site.label, s)
		s.undone = append(s.undone, site.label)
	case site.cls.Kind == kernel.CallLogic:
		sum := v.a.summaryOf(site.cls.Key)
		s.committed = union(s.committed, sum.commit)
		for _, u := range sum.undone {
			v.compensate(u, s)
			s.undone = append(s.undone, u)
		}
	default:
		s.committed = union(s.committed, v.writesOf(site))
	}
}

func (v *machine) results(site *opSite, sh shape, lhs []ast.Expr, fate string, s *pstate) {
	if sh.sig == nil || sh.sig.Results().Len() != len(lhs) {
		for _, l := range lhs {
			v.bind(l, value{}, s)
		}
		return
	}
	id := strconv.Itoa(site.n)
	for i, l := range lhs {
		val := value{}
		switch i {
		case sh.errAt:
			val = value{kind: valError, op: id, failed: fate == fateError}
		case sh.outAt:
			val = value{kind: valOutcome, op: id, field: sh.outcome.Field}
			switch fate {
			case "":
				val.val = sh.outcome.Done.Val().ExactString()
			case fateRejected:
				val.val = sh.outcome.Rejected.Val().ExactString()
			case fateUnknown:
				val.val = sh.outcome.Unknown.Val().ExactString()
			}
		}
		v.bind(l, val, s)
	}
}

func (v *machine) operate(site *opSite, lhs []ast.Expr, s *pstate, k cont) {
	sh := v.shapeOf(site)
	for _, a := range site.call.Args {
		v.observe(v.valueOf(a, s), s)
		v.recordWrites(a, s)
	}
	text := site.label + "(" + site.args + ")"
	finish := func(s *pstate, fate string) {
		v.results(site, sh, lhs, fate, s)
		k(s, ctlNext)
	}

	if s.fault == nil {
		if !v.nofault {
			for _, fate := range sh.fates() {
				if !v.fork() {
					break
				}
				f := s.clone()
				f.fault = &fault{site: site.n, id: strconv.Itoa(site.n), label: site.label, fate: fate, committed: append([]string(nil), f.committed...), undoneAt: len(f.undone)}
				if v.leavesUnknown(site, sh, fate) {
					f.fault.unknown = []string{site.label}
				}
				if site.cls.Kind == kernel.CallLogic {
					sum := v.a.summaryOf(site.cls.Key)
					f.committed = union(f.committed, sum.residue)
					f.fault.committed = union(f.fault.committed, sum.residue)
					f.fault.unknown = union(f.fault.unknown, sum.unknown)
				}
				finish(f, fate)
			}
		}
		v.succeed(site, s)
		finish(s, "")
		return
	}

	// A compensation that itself fails leaves its target committed.
	if v.isUndo(site) && s.fault.second == "" && sh.errAt >= 0 && v.fork() {
		f := s.clone()
		f.fault.second = site.label
		f.trail = append(f.trail, text+" FAILS")
		f.trailC = append(f.trailC, site.canon+" FAILS")
		if v.leavesUnknown(site, sh, fateError) {
			f.fault.unknown = union(f.fault.unknown, []string{site.label})
		}
		v.results(site, sh, lhs, fateError, f)
		k(f, ctlNext)
	}
	s.trail = append(s.trail, text)
	s.trailC = append(s.trailC, site.canon)
	v.succeed(site, s)
	finish(s, "")
}

// summaryOf computes what a logic callee leaves behind on success and on failure.
func (a *analyzer) summaryOf(key string) *summary {
	if s, ok := a.summaries[key]; ok {
		return s
	}
	out := &summary{}
	a.summaries[key] = out // recursion (already a violation) sees an empty summary
	f := a.m.Func(key)
	if f == nil || f.Decl.Body == nil {
		return out
	}
	v := a.newMachine(newFuncCtx(a.m, f))
	v.run()
	for _, p := range v.paths {
		switch {
		case p.fault == nil && p.errClass != "error":
			out.commit = union(out.commit, p.committed)
			out.undone = union(out.undone, p.undone)
		case p.errClass == "error" || p.errClass == "maybe":
			out.residue = union(out.residue, p.committed)
			if p.fault != nil {
				out.unknown = union(out.unknown, p.fault.unknown)
			}
		}
	}
	return out
}

// union appends the members of b missing from a, preserving first-occurrence order.
func union(a, b []string) []string {
	out := append([]string(nil), a...)
	seen := make(map[string]bool, len(out))
	for _, x := range out {
		seen[x] = true
	}
	for _, x := range b {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}
