package view

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/local/goscope/internal/config"
	"github.com/local/goscope/internal/kernel"
)

// The executor is a single-fault abstract machine over the structured syntax. Every operation
// forks into success and each of its failure fates; after the first fault later operations
// succeed, except undo operations, which may fail once more. Predicates it cannot decide are
// kept verbatim and explored both ways, and each path remembers the pure ones it assumed until a
// variable they mention is reassigned. Loops are unrolled zero or one time.
//
// For a state matrix the machine starts from one state instead and follows the state values, so
// every operation may fail, any number of times.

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
	env       map[types.Object]value // results of operations
	path      *kernel.Path           // pure guards assumed so far and, for a matrix, state values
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

	// State-matrix facts.
	written     kernel.States // what the path did to the state, unless it returned an error
	pinned      bool          // the assumed event variant has been bound
	byDefault   bool          // a default clause took the state or event
	fellThrough bool          // no clause took it
}

func (s *pstate) clone() *pstate {
	c := *s
	c.env = make(map[types.Object]value, len(s.env))
	for k, v := range s.env {
		c.env[k] = v
	}
	c.path = s.path.Clone()
	c.committed = append([]string(nil), s.committed...)
	c.trail = append([]string(nil), s.trail...)
	c.trailC = append([]string(nil), s.trailC...)
	c.undone = append([]string(nil), s.undone...)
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

// assumption fixes what one matrix cell is about: the path the function is entered on, with its
// state set, and the variant of the sealed event it receives, if any.
//
//goscope:partial
type assumption struct {
	entry   *kernel.Path
	event   string // source of the type-switch subject
	variant *types.TypeName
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
	assume    *assumption // nil when building the ledger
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
	start := &pstate{env: make(map[types.Object]value), path: v.x.flow.NewPath()}
	if v.assume != nil {
		start.path = v.assume.entry
	}
	v.stmts(v.x.f.Decl.Body.List, start, func(s *pstate, c control) {
		if c != ctlReturn {
			s.ret, s.retCanon, s.errClass = "falls off the end", "end", "ok"
			s.written, _ = v.x.flow.Returned(nil, s.path)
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
		if gd, ok := n.Decl.(*ast.GenDecl); ok && gd.Tok == token.VAR {
			v.declare(gd.Specs, s, k)
			return
		}
		k(s, ctlNext)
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
		v.x.flow.Forget(n.X, s.path)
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
		v.withInit(n.Init, s, func(s *pstate) { v.loop(n, n.Body, n.Post, s, k) }, k)
	case *ast.RangeStmt:
		v.loop(n, n.Body, nil, s, k)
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

func (v *machine) declare(specs []ast.Spec, s *pstate, k cont) {
	if len(specs) == 0 {
		k(s, ctlNext)
		return
	}
	rest := func(s *pstate, _ control) { v.declare(specs[1:], s, k) }
	vs, ok := specs[0].(*ast.ValueSpec)
	if !ok || len(vs.Values) == 0 {
		if ok {
			v.x.flow.Declare(vs.Names, s.path)
		}
		rest(s, ctlNext)
		return
	}
	lhs := make([]ast.Expr, len(vs.Names))
	for i, id := range vs.Names {
		lhs[i] = id
	}
	v.assign(lhs, vs.Values, token.DEFINE, s, rest)
}

// known answers for the predicates that the results of operations settle.
func (v *machine) known(s *pstate) kernel.Known {
	return func(x, y ast.Expr) kernel.Truth {
		if y != nil {
			return equal(v.valueOf(x, s), v.valueOf(y, s))
		}
		switch e := ast.Unparen(x).(type) {
		case *ast.CallExpr:
			if v.x.m.Classify(v.x.info, e).Label == "errors.Is" && len(e.Args) == 2 {
				if a := v.valueOf(e.Args[0], s); a.kind == valError && !a.failed {
					return kernel.No
				}
			}
		case *ast.Ident:
			if val := v.valueOf(e, s); val.kind == valConst {
				return kernel.TruthOf(val.val == "true")
			}
		}
		return kernel.Undecided
	}
}

// settled judges a proposition by the results of operations alone.
func (v *machine) settled(g *kernel.Prop, s *pstate) kernel.Truth {
	return v.x.flow.Decide(g, nil, v.known(s))
}

// split assumes a proposition and its negation. The side that contradicts what the path has
// already established is nil: no execution takes it.
func (v *machine) split(g *kernel.Prop, s *pstate) (yes, no *pstate) {
	known := v.known(s)
	switch v.x.flow.Decide(g, s.path, known) {
	case kernel.Yes:
		return s, nil
	case kernel.No:
		return nil, s
	case kernel.Undecided:
	}
	other := s.clone()
	if v.x.flow.Assume(g, true, s.path, known) {
		yes = s
	}
	if v.x.flow.Assume(g, false, other.path, known) {
		no = other
	}
	return yes, no
}

// branch explores the arms a condition allows, recording after a fault the predicates that the
// results of operations do not settle.
func (v *machine) branch(cond ast.Expr, s *pstate, then, els func(*pstate)) {
	v.inspect(cond, s)
	g := v.x.flow.Guard(cond)
	open := v.settled(g, s) == kernel.Undecided
	yes, no := v.split(g, s)
	implied := yes == nil || no == nil
	if !implied && !v.fork() {
		no = nil
	}
	if open {
		disp, canon := v.x.src(cond), v.x.canon.String(cond)
		yes.predicate("when "+disp, "when "+canon, implied)
		no.predicate("unless "+disp, "unless "+canon, implied)
	}
	if yes != nil {
		then(yes)
	}
	if no != nil {
		els(no)
	}
}

// predicate adds a condition to the trail of a faulted path. One that is implied by the path and
// already shown is not repeated.
func (s *pstate) predicate(disp, canon string, implied bool) {
	if s == nil || s.fault == nil {
		return
	}
	disp, canon = "["+disp+"]", "["+canon+"]"
	if implied && slices.Contains(s.trail, disp) {
		return
	}
	s.trail = append(s.trail, disp)
	s.trailC = append(s.trailC, canon)
}

// inspect notes which failures a condition looks at.
func (v *machine) inspect(cond ast.Expr, s *pstate) {
	switch x := ast.Unparen(cond).(type) {
	case *ast.UnaryExpr:
		if x.Op == token.NOT {
			v.inspect(x.X, s)
		}
	case *ast.BinaryExpr:
		if x.Op == token.LAND || x.Op == token.LOR {
			v.inspect(x.X, s)
			v.inspect(x.Y, s)
			return
		}
		v.observe(v.valueOf(x.X, s), s)
		v.observe(v.valueOf(x.Y, s), s)
	case *ast.CallExpr:
		for _, a := range x.Args {
			v.observe(v.valueOf(a, s), s)
		}
	}
}

// selection describes how a value or type switch picks its clause.
//
//goscope:partial
type selection struct {
	body   *ast.BlockStmt
	closed bool // the clauses cover every value the operand can have
	match  func(*ast.CaseClause) *kernel.Prop
	// judge decides a clause by the results of operations alone and describes what stays open.
	judge func(*ast.CaseClause, *pstate) (verdict kernel.Truth, disp, canon string)
	enter func(*ast.CaseClause, *pstate) // runs before the body of a clause
	pins  func(*pstate) bool             // the operand is the assumed state or event
}

func (v *machine) switchStmt(n *ast.SwitchStmt, s *pstate, k cont) {
	var tag value
	if n.Tag != nil {
		tag = v.valueOf(n.Tag, s)
		v.observe(tag, s)
	}
	v.choose(&selection{
		body: n.Body,
		// A tag already known to lie outside the enum does pass the switch.
		closed: v.x.flow.CoversEnum(n) && equal(tag, tag) != kernel.Yes,
		match:  func(cc *ast.CaseClause) *kernel.Prop { return v.x.flow.Clause(n.Tag, cc) },
		judge: func(cc *ast.CaseClause, s *pstate) (kernel.Truth, string, string) {
			verdict := kernel.No
			var preds, canon []string
			for _, e := range cc.List {
				t := kernel.Undecided
				if n.Tag == nil {
					v.inspect(e, s)
					t = v.settled(v.x.flow.Guard(e), s)
				} else {
					t = equal(tag, v.valueOf(e, s))
				}
				if t == kernel.Yes {
					return t, "", ""
				}
				if t == kernel.Undecided {
					verdict = t
					preds = append(preds, v.x.src(e))
					canon = append(canon, v.x.canon.String(e))
				}
			}
			if n.Tag == nil {
				return verdict, "when " + strings.Join(preds, " || "), "when " + strings.Join(canon, " || ")
			}
			return verdict, "when " + v.x.src(n.Tag) + " == " + strings.Join(preds, ", "),
				"when " + v.x.canon.String(n.Tag) + " == " + strings.Join(canon, " || ")
		},
		enter: func(*ast.CaseClause, *pstate) {},
		pins:  func(s *pstate) bool { return n.Tag != nil && v.x.flow.Inspects(n.Tag, s.path) },
	}, s, k)
}

func (v *machine) typeSwitch(n *ast.TypeSwitchStmt, s *pstate, k cont) {
	subject, _ := kernel.TypeSwitchSubject(n)
	if subject == nil {
		k(s, ctlNext)
		return
	}
	disp := v.x.src(subject)
	event := v.assume != nil && v.assume.variant != nil && v.assume.event == disp
	if event && !s.pinned {
		s.pinned = true
		v.x.flow.AssumeType(subject, v.assume.variant.Type(), s.path)
	}
	v.choose(&selection{
		body:   n.Body,
		closed: v.x.flow.CoversSum(subject, n.Body),
		match:  func(cc *ast.CaseClause) *kernel.Prop { return v.x.flow.TypeClause(subject, cc) },
		judge: func(cc *ast.CaseClause, _ *pstate) (kernel.Truth, string, string) {
			types, canon := v.x.exprs(cc.List)
			return kernel.Undecided, "when " + disp + " is " + types, "when-type " + canon
		},
		enter: func(cc *ast.CaseClause, s *pstate) {
			if cc.List == nil {
				s.predicate("when "+disp+" is default", "when-type default", false)
			}
			v.x.flow.EnterClause(subject, cc, s.path)
		},
		pins: func(*pstate) bool { return event },
	}, s, k)
}

func (v *machine) choose(sel *selection, s *pstate, k cont) {
	clauses, dflt := kernel.Clauses(sel.body)
	run := func(cc *ast.CaseClause, s *pstate) {
		sel.enter(cc, s)
		v.stmts(cc.Body, s, func(next *pstate, c control) {
			if c == ctlBreak {
				c = ctlNext
			}
			k(next, c)
		})
	}
	// remains reports whether a value that matched none of the first i clauses can exist.
	remains := func(i int, s *pstate) bool {
		return dflt != nil || !sel.closed || slices.ContainsFunc(clauses[i:], func(cc *ast.CaseClause) bool {
			return v.x.flow.Decide(sel.match(cc), s.path, v.known(s)) != kernel.No
		})
	}
	var try func(i int, s *pstate)
	try = func(i int, s *pstate) {
		if i == len(clauses) {
			if dflt != nil {
				s.byDefault = s.byDefault || sel.pins(s)
				run(dflt, s)
				return
			}
			s.fellThrough = s.fellThrough || sel.pins(s)
			k(s, ctlNext)
			return
		}
		verdict, disp, canon := sel.judge(clauses[i], s)
		yes, no := s, s
		switch verdict {
		case kernel.Yes:
			no = nil
		case kernel.No:
			yes = nil
		case kernel.Undecided:
			yes, no = v.split(sel.match(clauses[i]), s)
			yes.predicate(disp, canon, no == nil)
		}
		if no != nil && !remains(i+1, no) || yes != nil && no != nil && !v.fork() {
			no = nil
		}
		if yes != nil {
			run(clauses[i], yes)
		}
		if no != nil {
			try(i+1, no)
		}
	}
	try(0, s)
}

// loop explores zero iterations and one representative iteration.
func (v *machine) loop(st ast.Stmt, body *ast.BlockStmt, post ast.Stmt, s *pstate, k cont) {
	var skip *pstate
	if v.fork() {
		skip = s.clone()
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
	// What the loop changes is not known at the start of an arbitrary iteration.
	drop := func(moved []types.Object, s *pstate) {
		for _, o := range moved {
			delete(s.env, o)
		}
	}
	drop(v.x.flow.EnterLoop(st, s.path), s)
	v.stmts(body.List, s, func(next *pstate, c control) {
		if c == ctlReturn {
			k(next, c)
			return
		}
		next.inLoop--
		if post != nil {
			drop(v.x.flow.Havoc(post, next.path), next)
		}
		k(next, ctlNext)
	})
	if skip != nil {
		k(skip, ctlNext)
	}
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
	v.follow(v.x.flow.Assign(lhs, rhs, tok, s.path), s, func(s *pstate) {
		for i, l := range lhs {
			v.bind(l, values[i], s)
		}
		k(s, ctlNext)
	})
}

// follow continues on every path a statement leads to. The last one belongs to s itself.
func (v *machine) follow(paths []*kernel.Path, s *pstate, next func(*pstate)) {
	for i, p := range paths {
		t := s
		if i < len(paths)-1 {
			if !v.fork() {
				continue
			}
			t = s.clone()
		}
		t.path = p
		next(t)
	}
}

func (v *machine) bind(l ast.Expr, val value, s *pstate) {
	if id, ok := l.(*ast.Ident); ok {
		if obj := v.x.info.ObjectOf(id); obj != nil {
			s.env[obj] = val
		}
		return
	}
	v.forget(l, s)
}

func (v *machine) ret(n *ast.ReturnStmt, s *pstate, k cont) {
	_, s.exitAt = v.x.m.Position(n.Pos())
	disp, canon := v.x.exprs(n.Results)
	s.ret, s.retCanon = strings.TrimSpace("return "+disp), "return "+canon
	s.errClass = "ok"
	for _, r := range n.Results {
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
	var failed kernel.Truth
	switch s.written, failed = v.x.flow.Returned(n.Results, s.path); failed {
	case kernel.Yes:
		s.errClass = "error"
	case kernel.No:
		s.errClass = "nil"
	case kernel.Undecided:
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

func (v *machine) valueOf(e ast.Expr, s *pstate) value {
	e = ast.Unparen(e)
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

func equal(a, b value) kernel.Truth {
	if a.kind == valNil {
		a, b = b, a
	}
	switch {
	case b.kind == valNil && a.kind == valNil:
		return kernel.Yes
	case b.kind == valNil && a.kind == valError:
		return kernel.TruthOf(!a.failed)
	case (a.kind == valConst || a.kind == valOutcome) && (b.kind == valConst || b.kind == valOutcome):
		if a.val == "" || b.val == "" || a.field != "" || b.field != "" {
			return kernel.Undecided
		}
		return kernel.TruthOf(a.val == b.val)
	}
	return kernel.Undecided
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
	}
	exits := v.x.flow.Exits(site.call, s.path)
	text := site.label + "(" + site.args + ")"
	finish := func(s *pstate, fate string) {
		var after []*kernel.Path
		for _, e := range exits {
			if sh.allows(e, fate, s.path) {
				p := s.path.Clone()
				v.x.flow.Return(lhs, site.call, e, p)
				after = append(after, p)
			}
		}
		v.follow(after, s, func(s *pstate) {
			v.results(site, sh, lhs, fate, s)
			k(s, ctlNext)
		})
	}

	if v.assume != nil {
		for _, fate := range sh.fates() {
			if !v.fork() {
				break
			}
			finish(s.clone(), fate)
		}
		finish(s, "")
		return
	}

	if s.fault == nil {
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
		finish(f, fateError)
	}
	s.trail = append(s.trail, text)
	s.trailC = append(s.trailC, site.canon)
	v.succeed(site, s)
	finish(s, "")
}

// allows reports whether an exit of the operation can carry the given fate.
func (sh shape) allows(e kernel.Exit, fate string, p *kernel.Path) bool {
	if fate == fateError {
		return e.Failed != kernel.No
	}
	if e.Failed == kernel.Yes || sh.outcome == nil {
		return e.Failed != kernel.Yes
	}
	c := sh.outcome.Done
	switch fate {
	case fateRejected:
		c = sh.outcome.Rejected
	case fateUnknown:
		c = sh.outcome.Unknown
	}
	return p.MayReturn(e, sh.outAt, sh.outcome, c)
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
