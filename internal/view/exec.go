package view

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/local/goscope/internal/config"
	"github.com/local/goscope/internal/kernel"
)

// The executor is a single-fault abstract machine over the structured syntax. Every operation
// forks into success and each of its failure fates; after the first fault later operations
// succeed, except undo operations, which may fail once more. Predicates it cannot decide are
// kept verbatim and explored both ways, and each path remembers the pure ones it assumed until a
// variable they mention is reassigned. A loop stands for one arbitrary iteration, preceded by what
// its earlier iterations have committed, or for none at all.
//
// A logic function is explored again at each of its call sites, with the arguments and the state it
// gets there. Its caller continues from every distinct way it comes back, so a failure inside it, a
// compensation it performs only sometimes, and an error it cannot return in this place are all seen
// where they matter.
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

// fault is the one failure of a path, together with that of an undo it led to. It is never changed
// in place.
//
//goscope:partial
type fault struct {
	site      int
	id        string
	port      string // the operation that failed
	label     string // the same as seen from the function: call > port
	fate      string
	committed []*effect
	unknown   []string
	undoneAt  int  // compensations already performed before the fault
	undo      bool // the operation is itself a compensation

	second     string // label of an undo that also failed, as seen from the function
	secondPort string
	secondFate string
}

// pstate is one execution path. The slices are shared between paths and never changed in place.
//
//goscope:partial
type pstate struct {
	env       map[types.Object]value // results of operations
	terms     map[types.Object]*term // identities of the values that variables hold
	visits    map[token.Pos]int      // how often an expression has produced a new value
	path      *kernel.Path           // pure guards assumed so far, and the values they are about
	committed []*effect
	fault     *fault
	trail     []string
	trailC    []string
	undone    []undoing
	observed  bool
	loops     []*sweep // the loops being executed, outermost first

	ret      string
	retCanon string
	errClass string // "ok", "nil", "error", "maybe"
	exitAt   int    // source line of the terminating return

	hands []kernel.Handed // states handed back, when the function is the one on view
	exits []kernel.Exit   // ways back to the caller, when the function was called
	vals  []value         // the returned values
	outs  []*term         // and their identities

	// State-matrix facts.
	landing     kernel.Landing // where the path leaves the state, unless it returned an error
	pinned      bool           // the assumed event variant has been bound
	byDefault   bool           // a default clause took the state or event
	fellThrough bool           // no clause took it
}

func (s *pstate) clone() *pstate {
	c := *s
	c.env = maps.Clone(s.env)
	c.terms = maps.Clone(s.terms)
	c.visits = maps.Clone(s.visits)
	c.path = s.path.Clone()
	c.committed = slices.Clip(s.committed)
	c.trail = slices.Clip(s.trail)
	c.trailC = slices.Clip(s.trailC)
	c.undone = slices.Clip(s.undone)
	c.loops = slices.Clip(s.loops)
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

//goscope:partial
type machine struct {
	a         *analyzer
	x         *funcCtx
	assume    *assumption // nil when building the ledger
	budget    int
	truncated bool
	paths     []*pstate
	undoDecl  []string

	root  *funcCtx // the function on view, whose inputs the values are traced to
	stack []string // the functions being executed, this one last
	quiet bool     // follow only executions in which nothing fails
}

func (a *analyzer) newMachine(x *funcCtx) *machine {
	return &machine{a: a, x: x, budget: maxPaths, undoDecl: a.declaredUndos(x.f), root: x, stack: []string{x.f.Key}}
}

// run explores the function on its own.
func (v *machine) run() {
	start := &pstate{env: make(map[types.Object]value), terms: make(map[types.Object]*term), visits: make(map[token.Pos]int)}
	if v.assume != nil {
		start.path = v.assume.entry
	} else {
		start.path = v.x.flow.Open()
	}
	v.explore(start)
}

// explore follows every path of the body from its entry.
func (v *machine) explore(start *pstate) {
	if v.x.f.Decl.Body == nil {
		return
	}
	v.stmts(v.x.f.Decl.Body.List, start, func(s *pstate, c control) {
		if c != ctlReturn {
			s.ret, s.retCanon, s.errClass = "falls off the end", "end", "ok"
			v.hand(nil, s)
		}
		v.paths = append(v.paths, s)
	})
}

// called reports whether a caller continues from the paths of this machine.
func (v *machine) called() bool { return len(v.stack) > 1 }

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
	open := v.settled(g, s) == kernel.Undecided && v.x.flow.Evident(g, s.path, v.known(s)) == kernel.Undecided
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
			g := sel.match(clauses[i])
			open := v.x.flow.Evident(g, s.path, v.known(s)) == kernel.Undecided
			yes, no = v.split(g, s)
			if open {
				yes.predicate(disp, canon, no == nil)
			}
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

// loop explores zero iterations, unless the first one is certain, and one arbitrary iteration.
func (v *machine) loop(st ast.Stmt, body *ast.BlockStmt, post ast.Stmt, s *pstate, k cont) {
	var skip *pstate
	if !v.enters(st, s) && v.fork() {
		skip = s.clone()
	}
	sw := &sweep{id: v.visit(st.Pos(), s), held: s.committed}
	// What the loop changes is not known at the start of an arbitrary iteration.
	drop := func(moved []types.Object, s *pstate) {
		for _, o := range moved {
			delete(s.env, o)
			name := v.x.nameOf(o)
			s.terms[o] = &term{key: sw.id + ":" + name, text: o.Name(), canon: name, loops: []string{sw.id}}
		}
	}
	var over *term
	if r, ok := st.(*ast.RangeStmt); ok {
		over = v.term(r.X, s)
	}
	drop(v.x.flow.EnterLoop(st, s.path), s)
	if r, ok := st.(*ast.RangeStmt); ok && r.Value != nil {
		if id, ok := r.Value.(*ast.Ident); ok && v.x.info.ObjectOf(id) != nil {
			at := &term{key: sw.id + ":at", text: "i", canon: "i", loops: []string{sw.id}}
			s.terms[v.x.info.ObjectOf(id)] = element(over, at)
		}
	}
	s.loops = append(s.loops, sw)
	depth := len(s.loops)
	if prior := v.carried(body, s, sw); len(prior) > 0 {
		s.committed = append(slices.Clip(s.committed), prior...)
		sw.commits = prior
	}
	v.stmts(body.List, s, func(next *pstate, c control) {
		if c == ctlReturn {
			k(next, c)
			return
		}
		next.loops = next.loops[:depth-1]
		sw.settle(next)
		if post != nil {
			drop(v.x.flow.Havoc(post, next.path), next)
		}
		k(next, ctlNext)
	})
	if skip != nil {
		k(skip, ctlNext)
	}
}

// enters reports whether the loop certainly runs its body at least once.
func (v *machine) enters(st ast.Stmt, s *pstate) bool {
	switch x := st.(type) {
	case *ast.ForStmt:
		return x.Cond == nil || v.x.flow.Decide(v.x.flow.Guard(x.Cond), s.path, v.known(s)) == kernel.Yes
	case *ast.RangeStmt:
		tv := v.x.info.Types[x.X]
		if tv.Value != nil {
			return tv.Value.Kind() == constant.Int && constant.Sign(tv.Value) > 0
		}
		if tv.Type != nil {
			if arr, ok := tv.Type.Underlying().(*types.Array); ok {
				return arr.Len() > 0
			}
		}
	}
	return false
}

// carried lists what an iteration that reaches the next one leaves behind. A branch that returns
// or breaks out of the loop has no next iteration.
func (v *machine) carried(body *ast.BlockStmt, s *pstate, sw *sweep) []*effect {
	var out []*effect
	quiet, budget := v.quiet, v.budget
	v.quiet = true
	v.stmts(body.List, s.clone(), func(next *pstate, c control) {
		if c != ctlNext && c != ctlContinue {
			return
		}
		for _, e := range next.committed {
			if slices.Contains(sw.held, e) {
				continue
			}
			before := *e
			before.prior = sw.id
			if !slices.ContainsFunc(out, func(o *effect) bool { return o.key() == before.key() }) {
				out = append(out, &before)
			}
		}
	})
	v.quiet, v.budget = quiet, budget
	return out
}

func (v *machine) forget(target ast.Expr, s *pstate) {
	for {
		switch x := ast.Unparen(target).(type) {
		case *ast.SelectorExpr:
			target = x.X
			continue
		case *ast.IndexExpr:
			target = x.X
			continue
		case *ast.StarExpr:
			target = x.X
			continue
		case *ast.Ident:
			if obj := v.x.info.ObjectOf(x); obj != nil {
				delete(s.env, obj)
				s.terms[obj] = v.opaque(x, s)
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
	values, terms := make([]value, len(lhs)), make([]*term, len(lhs))
	for i, l := range lhs {
		if len(lhs) == len(rhs) && (tok == token.ASSIGN || tok == token.DEFINE) {
			values[i], terms[i] = v.valueOf(rhs[i], s), v.term(rhs[i], s)
		} else {
			terms[i] = v.opaque(l, s)
		}
	}
	v.follow(v.x.flow.Assign(lhs, rhs, tok, s.path), s, func(s *pstate) {
		for i, l := range lhs {
			v.bind(l, values[i], terms[i], s)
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

func (v *machine) bind(l ast.Expr, val value, t *term, s *pstate) {
	if id, ok := l.(*ast.Ident); ok {
		if obj := v.x.info.ObjectOf(id); obj != nil {
			s.env[obj], s.terms[obj] = val, t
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
	v.hand(n.Results, s)
	k(s, ctlReturn)
}

// hand records what the path passes on to whoever called the function.
func (v *machine) hand(results []ast.Expr, s *pstate) {
	if v.called() {
		s.exits = v.x.flow.Leave(results, s.path)
		s.vals, s.outs = nil, nil
		for _, r := range results {
			out := &term{key: "error", text: v.x.src(r), canon: v.x.canon.String(r)}
			if tv := v.x.info.Types[r]; tv.Type == nil || !kernel.IsError(tv.Type) && !tv.IsNil() {
				out = v.term(r, s)
			}
			s.vals, s.outs = append(s.vals, v.valueOf(r, s)), append(s.outs, out)
		}
		return
	}
	var failed kernel.Truth
	s.landing, failed = v.x.flow.Returned(results, s.path)
	if v.assume == nil {
		s.hands = v.x.flow.Hands(results, s.path, v.a.isState)
	}
	if s.errClass == "ok" {
		return
	}
	switch failed {
	case kernel.Yes:
		s.errClass = "error"
	case kernel.No:
		s.errClass = "nil"
	case kernel.Undecided:
	}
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

// writes reports whether a successful execution of the operation commits an effect.
func (v *machine) writes(site *opSite, sh shape) bool {
	switch site.cls.Kind {
	case kernel.CallPort:
		return !sh.declared || sh.contract.Kind != config.KindRead && sh.contract.Kind != config.KindUndo
	case kernel.CallDynamic, kernel.CallUnknown:
		return true
	case kernel.CallLogic, kernel.CallFallibleLeaf, kernel.CallConversion, kernel.CallBuiltin, kernel.CallLeaf, kernel.CallForbidden:
	}
	return false
}

func (v *machine) isUndo(site *opSite) bool {
	if site.cls.Kind != kernel.CallPort {
		return false
	}
	spec, ok := v.a.m.Contract(site.cls.Port, site.cls.Method)
	if ok {
		return spec.Kind == config.KindUndo
	}
	return slices.Contains(v.undoDecl, site.label)
}

// id names an operation site across functions.
func (v *machine) id(site *opSite) string { return v.x.f.Key + "#" + strconv.Itoa(site.n) }

// succeed books an operation that has done its work. result names the values it returned.
func (v *machine) succeed(site *opSite, sh shape, result string, s *pstate) {
	switch {
	case v.isUndo(site):
		v.compensate(site, sh.sig, s)
		s.undone = append(s.undone, undoing{label: site.label, maybe: false})
	case v.writes(site, sh):
		e := &effect{label: site.label, site: site, sig: sh.sig, result: result}
		if v.a.reversible(site.label) {
			e.args = v.terms(site.call.Args, s)
		} else {
			e.result, e.stores = "", v.storedState(site, s)
			// Nothing else ever tells two of them apart.
			if slices.ContainsFunc(s.committed, func(o *effect) bool { return o.key() == e.key() }) {
				return
			}
		}
		s.committed = append(s.committed, e)
	}
}

// storedState names the state that an operation is given to store, if it is certain.
func (v *machine) storedState(site *opSite, s *pstate) string {
	out := ""
	for _, h := range v.x.flow.Hands(site.call.Args, s.path, v.a.isState) {
		if len(h.Writes) != 1 || h.Unknown || h.Unchanged {
			return ""
		}
		out = stateKey(h.Enum, h.Writes[0])
	}
	return out
}

// results binds what an operation returns under the given fate.
func (v *machine) results(site *opSite, sh shape, lhs []ast.Expr, fate, result string, s *pstate) {
	loops := s.within()
	for i, l := range lhs {
		val := value{}
		if sh.sig != nil && sh.sig.Results().Len() == len(lhs) {
			val = sh.result(v.id(site), i, fate)
		}
		canon := v.x.canon.String(l)
		v.bind(l, val, &term{key: result + "." + strconv.Itoa(i), text: v.x.src(l), canon: canon, loops: loops}, s)
	}
}

// result is the value at one result position under the given fate.
func (sh shape) result(id string, i int, fate string) value {
	switch i {
	case sh.errAt:
		return value{kind: valError, op: id, failed: fate == fateError}
	case sh.outAt:
		val := value{kind: valOutcome, op: id, field: sh.outcome.Field}
		if c := sh.constant(fate); c != nil {
			val.val = c.Val().ExactString()
		}
		return val
	}
	return value{}
}

// constant is the outcome that stands for a fate.
func (sh shape) constant(fate string) *types.Const {
	switch fate {
	case "":
		return sh.outcome.Done
	case fateRejected:
		return sh.outcome.Rejected
	case fateUnknown:
		return sh.outcome.Unknown
	}
	return nil
}

// failing describes the fate of a compensation in the action column.
func failing(fate string) string {
	switch fate {
	case fateRejected:
		return " REJECTED"
	case fateUnknown:
		return " UNKNOWN"
	}
	return " FAILS"
}

func (v *machine) operate(site *opSite, lhs []ast.Expr, s *pstate, k cont) {
	sh := v.shapeOf(site)
	for _, a := range site.call.Args {
		v.observe(v.valueOf(a, s), s)
	}
	if v.assume == nil {
		v.a.m.Refuel()
		if site.cls.Kind == kernel.CallLogic {
			if f, entry := v.x.flow.Enter(site.call, s.path); f != nil && !slices.Contains(v.stack, f.Key) {
				v.invoke(site, sh, f, entry, lhs, s, k)
				return
			}
		}
	}
	exits := v.x.flow.Exits(site.call, s.path)
	text := site.label + "(" + site.args + ")"
	result := v.visit(site.call.Pos(), s)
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
			v.results(site, sh, lhs, fate, result, s)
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

	fates := sh.fates()
	// After a fault only a compensation may fail, and only one of them.
	if v.quiet || s.fault != nil && (!v.isUndo(site) || s.fault.second != "") {
		fates = nil
	}
	for _, fate := range fates {
		if !v.fork() {
			break
		}
		f := s.clone()
		var unknown []string
		if v.leavesUnknown(site, sh, fate) {
			unknown = []string{site.label}
		}
		if s.fault == nil {
			f.fault = &fault{site: site.n, id: v.id(site), port: site.label, label: site.label, fate: fate, committed: f.committed, unknown: unknown, undoneAt: len(f.undone), undo: v.isUndo(site)}
		} else {
			// A compensation that itself fails leaves its target committed.
			both := *s.fault
			both.second, both.secondPort, both.secondFate = site.label, site.label, fate
			both.unknown = union(both.unknown, unknown)
			f.fault = &both
			f.trail = append(f.trail, text+failing(fate))
			f.trailC = append(f.trailC, site.canon+failing(fate))
		}
		finish(f, fate)
	}
	if s.fault != nil {
		s.trail = append(s.trail, text)
		s.trailC = append(s.trailC, site.canon)
	}
	v.succeed(site, sh, result, s)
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
	return p.MayReturn(e, sh.outAt, sh.outcome, sh.constant(fate))
}

// union appends the members of b missing from a, preserving first-occurrence order.
func union(a, b []string) []string {
	out := append([]string(nil), a...)
	for _, x := range b {
		if !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}
