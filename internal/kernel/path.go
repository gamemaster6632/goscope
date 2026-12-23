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

// This file is the path condition shared by the viewer and the transition check. Governed code is
// value-only, so a pure guard keeps its truth value until a variable it mentions is reassigned.
// Guards are normalized to negation normal form over canonical atoms; a path remembers which atoms
// hold, and an assignment forgets every atom whose variables it touches.

// Truth is the three-valued judgement of a proposition.
type Truth int

const (
	// Undecided means nothing known on the path settles the proposition.
	Undecided Truth = iota
	// Yes means the proposition holds on every execution of the path.
	Yes
	// No means the proposition fails on every execution of the path.
	No
)

// TruthOf is the judgement of a decided proposition.
func TruthOf(b bool) Truth {
	if b {
		return Yes
	}
	return No
}

// Not negates a judgement.
func (t Truth) Not() Truth {
	switch t {
	case Yes:
		return No
	case No:
		return Yes
	case Undecided:
	}
	return Undecided
}

type propKind int

const (
	propAtom propKind = iota
	propAll
	propAny
)

type atomKind int

const (
	atomBool  atomKind = iota // a Boolean expression
	atomEqual                 // x == y
	atomOrder                 // x < y, or x <= y on floats
	atomType                  // the dynamic type of x
)

// atom is an indivisible proposition. Its key is empty when the truth value is not stable, that
// is, when evaluating the expression again could give a different answer.
//
//goscope:partial
type atom struct {
	kind    atomKind
	key     string
	x, y    ast.Expr
	konst   Truth  // the value of a constant condition
	orEqual bool   // an order atom that also holds on equality
	left    string // stable operands of an equality
	right   string
	term    string // the operand that is compared with a constant or a concrete type
	val     string // that constant or type
	obj     types.Object
	roots   []types.Object
}

// Prop is a pure Boolean proposition in negation normal form.
//
//goscope:partial
type Prop struct {
	kind    propKind
	key     string // canonical identity; empty when any part is unstable
	atom    *atom
	neg     bool // the atom is negated
	parts   []*Prop
	roots   []types.Object
	inverse *Prop
}

func literal(a *atom, neg bool) *Prop {
	key := a.key
	if key != "" && neg {
		key = "!" + key
	}
	return &Prop{kind: propAtom, key: key, atom: a, neg: neg, roots: a.roots}
}

// compound flattens, deduplicates, and orders the parts, so equal propositions get equal keys.
func compound(kind propKind, parts ...*Prop) *Prop {
	seen := make(map[string]bool)
	var flat []*Prop
	for _, q := range parts {
		sub := []*Prop{q}
		if q.kind == kind {
			sub = q.parts
		}
		for _, r := range sub {
			if r.key != "" && seen[r.key] {
				continue
			}
			seen[r.key] = true
			flat = append(flat, r)
		}
	}
	if len(flat) == 1 {
		return flat[0]
	}
	sort.SliceStable(flat, func(i, j int) bool { return flat[i].key < flat[j].key })
	out := &Prop{kind: kind, parts: flat}
	keys := make([]string, 0, len(flat))
	for _, r := range flat {
		if r.key != "" {
			keys = append(keys, r.key)
		}
		out.roots = unionObjects(out.roots, r.roots)
	}
	if len(keys) == len(flat) {
		name := "all"
		if kind == propAny {
			name = "any"
		}
		out.key = name + "(" + strings.Join(keys, " ") + ")"
	}
	return out
}

// Not returns the negation, again in negation normal form.
func (g *Prop) Not() *Prop {
	if g.inverse != nil {
		return g.inverse
	}
	var out *Prop
	switch g.kind {
	case propAtom:
		out = literal(g.atom, !g.neg)
	case propAll, propAny:
		parts := make([]*Prop, 0, len(g.parts))
		for _, q := range g.parts {
			parts = append(parts, q.Not())
		}
		kind := propAll
		if g.kind == propAll {
			kind = propAny
		}
		out = compound(kind, parts...)
	}
	g.inverse, out.inverse = out, g
	return out
}

func unionObjects(a, b []types.Object) []types.Object {
	out := a
	for _, o := range b {
		if !slices.Contains(out, o) {
			out = append(out[:len(out):len(out)], o)
		}
	}
	return out
}

// Guard normalizes a condition.
func (fl *Flow) Guard(cond ast.Expr) *Prop {
	g, ok := fl.props[cond]
	if !ok {
		g = fl.prop(cond, false)
		fl.props[cond] = g
	}
	return g
}

// Clause is the proposition that a case clause matches: one of its values equals the tag, or, in a
// tagless switch, one of its conditions holds. It must not be asked about a default clause.
func (fl *Flow) Clause(tag ast.Expr, cc *ast.CaseClause) *Prop {
	g, ok := fl.props[cc]
	if !ok {
		parts := make([]*Prop, 0, len(cc.List))
		for _, e := range cc.List {
			if tag == nil {
				parts = append(parts, fl.prop(e, false))
			} else {
				parts = append(parts, fl.equality(tag, e, false))
			}
		}
		g = compound(propAny, parts...)
		fl.props[cc] = g
	}
	return g
}

// TypeClause is the proposition that a type-switch clause matches the subject.
func (fl *Flow) TypeClause(subject ast.Expr, cc *ast.CaseClause) *Prop {
	g, ok := fl.props[cc]
	if !ok {
		parts := make([]*Prop, 0, len(cc.List))
		for _, e := range cc.List {
			var t types.Type
			if tv, ok := fl.info.Types[e]; ok && !tv.IsNil() {
				t = tv.Type
			}
			parts = append(parts, fl.hasType(subject, t))
		}
		g = compound(propAny, parts...)
		fl.props[cc] = g
	}
	return g
}

// AssumeType adds that the interface value e holds a t. It has no effect when evaluating e again
// could give another value.
func (fl *Flow) AssumeType(e ast.Expr, t types.Type, p *Path) bool {
	return fl.Assume(fl.hasType(e, t), true, p, nil)
}

// hasType states that the interface value e holds a t; nil stands for the nil interface.
func (fl *Flow) hasType(e ast.Expr, t types.Type) *Prop {
	a := &atom{kind: atomType, x: e}
	key, roots := fl.term(e)
	if key == "" {
		return literal(a, false)
	}
	name := "nil"
	if t != nil {
		name = types.TypeString(t, nil)
	}
	a.key, a.roots = "is("+key+" "+name+")", roots
	// A value has exactly one dynamic type, but may implement any number of interfaces.
	if t == nil || !types.IsInterface(t) {
		a.term, a.val = "type("+key+")", name
	}
	return literal(a, false)
}

func (fl *Flow) prop(e ast.Expr, neg bool) *Prop {
	e = unparen(e)
	if b, ok := fl.boolConst(e); ok {
		return literal(&atom{kind: atomBool, key: "const(true)", x: e, konst: Yes}, neg == b)
	}
	switch x := e.(type) {
	case *ast.UnaryExpr:
		if x.Op == token.NOT {
			return fl.prop(x.X, !neg)
		}
	case *ast.BinaryExpr:
		switch x.Op {
		case token.LAND, token.LOR:
			kind := propAny
			if (x.Op == token.LAND) != neg {
				kind = propAll
			}
			return compound(kind, fl.prop(x.X, neg), fl.prop(x.Y, neg))
		case token.EQL, token.NEQ:
			return fl.equality(x.X, x.Y, (x.Op == token.NEQ) != neg)
		case token.LSS, token.LEQ, token.GTR, token.GEQ:
			return fl.order(x.Op, x.X, x.Y, neg)
		}
	}
	a := &atom{kind: atomBool, x: e}
	a.key, a.roots = fl.term(e)
	if id, ok := e.(*ast.Ident); ok && a.key != "" {
		a.obj = fl.info.ObjectOf(id)
	}
	return literal(a, neg)
}

func (fl *Flow) boolConst(e ast.Expr) (bool, bool) {
	tv, ok := fl.info.Types[unparen(e)]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.Bool {
		return false, false
	}
	return constant.BoolVal(tv.Value), true
}

func (fl *Flow) typeOf(e ast.Expr) types.Type {
	if tv, ok := fl.info.Types[unparen(e)]; ok && tv.Type != nil {
		return tv.Type
	}
	return types.Typ[types.Invalid]
}

func isBoolean(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsBoolean != 0
}

// equality normalizes x == y; != is its negation, and comparing with a Boolean constant is the
// other operand itself.
func (fl *Flow) equality(x, y ast.Expr, neg bool) *Prop {
	if b, ok := fl.boolConst(y); ok && isBoolean(fl.typeOf(x)) {
		return fl.prop(x, neg == b)
	}
	if b, ok := fl.boolConst(x); ok && isBoolean(fl.typeOf(y)) {
		return fl.prop(y, neg == b)
	}
	a := &atom{kind: atomEqual, x: x, y: y}
	left, rx := fl.term(x)
	right, ry := fl.term(y)
	if left == "" || right == "" {
		return literal(a, neg)
	}
	a.left, a.right = left, right
	a.key = "eq(" + min(left, right) + " " + max(left, right) + ")"
	a.roots = unionObjects(rx, ry)
	if v, ok := fl.exact(y); ok && !types.IsInterface(fl.typeOf(x)) {
		a.term, a.val = left, v
	} else if v, ok := fl.exact(x); ok && !types.IsInterface(fl.typeOf(y)) {
		a.term, a.val = right, v
	}
	return literal(a, neg)
}

func (fl *Flow) exact(e ast.Expr) (string, bool) {
	tv, ok := fl.info.Types[unparen(e)]
	if !ok || tv.Value == nil {
		return "", false
	}
	return tv.Value.ExactString(), true
}

// order normalizes the comparisons to x < y. Only a total order makes x <= y the negation of
// y < x: on floats both are false for NaN.
func (fl *Flow) order(op token.Token, x, y ast.Expr, neg bool) *Prop {
	if op == token.GTR || op == token.GEQ {
		x, y = y, x
	}
	orEqual := op == token.LEQ || op == token.GEQ
	if b, ok := fl.typeOf(x).Underlying().(*types.Basic); ok && orEqual && b.Info()&(types.IsInteger|types.IsString) != 0 {
		x, y, neg, orEqual = y, x, !neg, false
	}
	a := &atom{kind: atomOrder, x: x, y: y, orEqual: orEqual}
	left, rx := fl.term(x)
	right, ry := fl.term(y)
	if left != "" && right != "" {
		name := "lt("
		if orEqual {
			name = "le("
		}
		a.key = name + left + " " + right + ")"
		a.roots = unionObjects(rx, ry)
	}
	return literal(a, neg)
}

// termWriter serializes stable expressions: those whose value depends only on the current values
// of the collected variables. The serialization is an allow-list; everything else is unstable.
//
//goscope:partial
type termWriter struct {
	fl    *Flow
	b     strings.Builder
	roots []types.Object
}

//goscope:partial
type stableTerm struct {
	key   string
	roots []types.Object
}

// term returns the canonical form of a stable expression and the variables it reads, or "".
func (fl *Flow) term(e ast.Expr) (string, []types.Object) {
	t, ok := fl.terms[e]
	if !ok {
		if w := (&termWriter{fl: fl}); w.expr(e) {
			t = stableTerm{key: w.b.String(), roots: w.roots}
		}
		fl.terms[e] = t
	}
	return t.key, t.roots
}

func (w *termWriter) variable(obj types.Object) bool {
	v, ok := obj.(*types.Var)
	if !ok {
		return false
	}
	if IsSentinelVar(v) {
		w.b.WriteString("g:" + v.Pkg().Path() + "." + v.Name())
		return true
	}
	if _, local := IsLocalVar(v); !local || w.fl.wild[v] || w.fl.m.NotValue(v.Type()) != "" {
		return false
	}
	w.b.WriteString("$" + w.fl.m.objectID(v))
	w.roots = unionObjects(w.roots, []types.Object{v})
	return true
}

func (w *termWriter) list(open string, args []ast.Expr) bool {
	w.b.WriteString("(" + open)
	for _, a := range args {
		w.b.WriteByte(' ')
		if a == nil {
			w.b.WriteByte('_')
		} else if !w.expr(a) {
			return false
		}
	}
	w.b.WriteByte(')')
	return true
}

func (w *termWriter) expr(e ast.Expr) bool {
	info := w.fl.info
	e = unparen(e)
	tv, typed := info.Types[e]
	if typed && tv.Value != nil && tv.Type != nil {
		w.b.WriteString("const(" + tv.Value.ExactString() + ":" + types.TypeString(tv.Type, nil) + ")")
		return true
	}
	if typed && tv.IsNil() {
		w.b.WriteString("nil")
		return true
	}
	switch x := e.(type) {
	case *ast.Ident:
		return w.variable(info.ObjectOf(x))
	case *ast.SelectorExpr:
		sel := info.Selections[x]
		if sel == nil {
			return w.variable(info.Uses[x.Sel])
		}
		if sel.Kind() != types.FieldVal || sel.Indirect() || !w.expr(x.X) {
			return false
		}
		for _, f := range crossed(sel.Recv(), sel.Index()) {
			w.b.WriteString("." + f.Name())
		}
		return true
	case *ast.UnaryExpr:
		switch x.Op {
		case token.NOT, token.SUB, token.ADD, token.XOR:
			return w.list(x.Op.String(), []ast.Expr{x.X})
		}
	case *ast.BinaryExpr:
		return w.list(x.Op.String(), []ast.Expr{x.X, x.Y})
	case *ast.IndexExpr:
		return isArrayOrString(w.fl.typeOf(x.X)) && w.list("index", []ast.Expr{x.X, x.Index})
	case *ast.SliceExpr:
		return isString(w.fl.typeOf(x.X)) && w.list("slice", []ast.Expr{x.X, x.Low, x.High})
	case *ast.CompositeLit:
		return w.composite(x)
	case *ast.CallExpr:
		return w.call(x)
	}
	return false
}

func (w *termWriter) composite(x *ast.CompositeLit) bool {
	t := w.fl.typeOf(x)
	if w.fl.m.NotValue(t) != "" {
		return false
	}
	w.b.WriteString("(lit " + types.TypeString(t, nil))
	_, isStruct := t.Underlying().(*types.Struct)
	for _, elt := range x.Elts {
		w.b.WriteByte(' ')
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok && isStruct {
				w.b.WriteString(id.Name)
			} else if !w.expr(kv.Key) {
				return false
			}
			w.b.WriteByte('=')
			elt = kv.Value
		}
		if !w.expr(elt) {
			return false
		}
	}
	w.b.WriteByte(')')
	return true
}

func (w *termWriter) call(x *ast.CallExpr) bool {
	cls := w.fl.m.Classify(w.fl.info, x)
	args := x.Args
	switch cls.Kind {
	case CallConversion:
		return w.list("conv "+types.TypeString(w.fl.typeOf(x), nil), args)
	case CallBuiltin:
		return w.list(cls.Label, args)
	case CallLeaf:
		if cls.Key != "" && !w.fl.m.deterministic(cls.Key) {
			return false
		}
		name := cls.Label
		if cls.Func != nil {
			name = FuncKey(cls.Func)
		}
		// Instances of a generic function are different functions.
		var id *ast.Ident
		switch fun := unparen(x.Fun).(type) {
		case *ast.Ident:
			id = fun
		case *ast.SelectorExpr:
			id = fun.Sel
		}
		if cls.Func != nil && id == nil {
			return false
		}
		if inst, ok := w.fl.info.Instances[id]; ok {
			for i := range inst.TypeArgs.Len() {
				name += "," + types.TypeString(inst.TypeArgs.At(i), nil)
			}
		}
		if x.Ellipsis.IsValid() {
			name += "..."
		}
		if cls.Recv != nil {
			args = append([]ast.Expr{cls.Recv}, args...)
		}
		return w.list("call "+name, args)
	case CallFallibleLeaf, CallPort, CallLogic, CallForbidden, CallDynamic, CallUnknown:
	}
	return false
}

// objectID numbers variables module-wide, so shadowed names never collide.
func (m *Module) objectID(obj types.Object) string {
	id, ok := m.ids[obj]
	if !ok {
		id = len(m.ids) + 1
		m.ids[obj] = id
		m.locals = append(m.locals, obj)
	}
	return strconv.Itoa(id)
}

// deterministic reports whether calling a pure function twice with equal arguments must give equal
// results. Pure packages may range over maps, whose order varies between calls.
func (m *Module) deterministic(key string) bool {
	if d, ok := m.steady[key]; ok {
		return d
	}
	out := true
	for _, k := range append([]string{key}, m.Reachable(key)...) {
		f := m.funcs[k]
		if f == nil || f.Decl.Body == nil {
			out = false
			continue
		}
		info := f.Pkg.TypesInfo
		ast.Inspect(f.Decl.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.RangeStmt:
				if tv, ok := info.Types[x.X]; ok && tv.Type != nil {
					switch tv.Type.Underlying().(type) {
					case *types.Map, *types.Chan, *types.Signature:
						out = false
					}
				}
			case *ast.GoStmt, *ast.SelectStmt:
				out = false
			case *ast.Ident:
				switch o := info.Uses[x].(type) {
				case *types.Var:
					if o.Pkg() != nil && o.Parent() == o.Pkg().Scope() && !IsSentinelVar(o) {
						out = false
					}
				case *types.Func:
					if pkg := o.Pkg(); pkg != nil && !inModule(pkg.Path(), m.ModPath) && (pkg.Path() == "maps" || !pureStdlib(o) && !pureLeafStdlib(o)) {
						out = false
					}
				}
			}
			return true
		})
	}
	m.steady[key] = out
	return out
}

//goscope:partial
type fact struct {
	holds bool
	roots []types.Object
}

//goscope:partial
type exactly struct {
	val   string
	roots []types.Object
}

// Path is what one execution path has established: pure propositions that hold until a variable
// they mention is reassigned and, when a state is tracked, the values its variables may carry.
//
//goscope:partial
type Path struct {
	atoms   map[string]fact    // atom -> truth
	equals  map[string]exactly // term -> its exact value or dynamic type
	clauses []*Prop            // disjunctions known to hold with no part settled yet
	defs    map[types.Object]*Prop

	states *tracked // nil when the path only remembers guards
}

// NewPath returns a path that remembers guards only.
func (fl *Flow) NewPath() *Path {
	return &Path{atoms: make(map[string]fact), equals: make(map[string]exactly), defs: make(map[types.Object]*Prop)}
}

// Clone returns an independent copy.
func (p *Path) Clone() *Path {
	c := &Path{
		atoms:   make(map[string]fact, len(p.atoms)),
		equals:  make(map[string]exactly, len(p.equals)),
		clauses: append([]*Prop(nil), p.clauses...),
		defs:    make(map[types.Object]*Prop, len(p.defs)),
	}
	for k, v := range p.atoms {
		c.atoms[k] = v
	}
	for k, v := range p.equals {
		c.equals[k] = v
	}
	for k, v := range p.defs {
		c.defs[k] = v
	}
	if p.states != nil {
		c.states = p.states.clone()
	}
	return c
}

// forget drops every fact that mentions the variable.
func (p *Path) forget(obj types.Object) {
	for k, v := range p.atoms {
		if slices.Contains(v.roots, obj) {
			delete(p.atoms, k)
		}
	}
	for k, v := range p.equals {
		if slices.Contains(v.roots, obj) {
			delete(p.equals, k)
		}
	}
	var kept []*Prop
	for _, g := range p.clauses {
		if !slices.Contains(g.roots, obj) {
			kept = append(kept, g)
		}
	}
	p.clauses = kept
	for k, g := range p.defs {
		if k == obj || slices.Contains(g.roots, obj) {
			delete(p.defs, k)
		}
	}
}

// Known answers for an atom from knowledge kept outside the path: the equality x == y, or the
// Boolean expression x when y is nil.
type Known func(x, y ast.Expr) Truth

// Decide judges a proposition from outside knowledge and from what the path has established. A nil
// path leaves only the outside knowledge.
func (fl *Flow) Decide(g *Prop, p *Path, known Known) Truth {
	if g.kind == propAtom {
		t := fl.decideAtom(g.atom, p, known)
		if g.neg {
			return t.Not()
		}
		return t
	}
	dominant := No
	if g.kind == propAny {
		dominant = Yes
	}
	out := dominant.Not()
	for _, q := range g.parts {
		switch t := fl.Decide(q, p, known); {
		case t == dominant:
			out = dominant
		case t == Undecided && out != dominant:
			out = Undecided
		}
	}
	if out == Undecided && p != nil {
		disjunction := g
		if g.kind == propAll {
			disjunction = g.Not()
		}
		if p.implies(disjunction) {
			return dominant
		}
	}
	return out
}

// implies reports whether a known disjunction is a sub-disjunction of g.
func (p *Path) implies(g *Prop) bool {
	has := make(map[string]bool, len(g.parts))
	for _, q := range g.parts {
		has[q.key] = true
	}
	for _, c := range p.clauses {
		if !slices.ContainsFunc(c.parts, func(q *Prop) bool { return !has[q.key] }) {
			return true
		}
	}
	return false
}

func (fl *Flow) decideAtom(a *atom, p *Path, known Known) Truth {
	if a.konst != Undecided {
		return a.konst
	}
	if known != nil && (a.kind == atomEqual || a.kind == atomBool) {
		if t := known(a.x, a.y); t != Undecided {
			return t
		}
	}
	if p == nil {
		return Undecided
	}
	if p.states != nil {
		if t := fl.decideTracked(a, p); t != Undecided {
			return t
		}
	}
	if a.key == "" {
		return Undecided
	}
	if f, ok := p.atoms[a.key]; ok {
		return TruthOf(f.holds)
	}
	if a.term != "" {
		if e, ok := p.equals[a.term]; ok {
			return TruthOf(e.val == a.val)
		}
		return Undecided
	}
	if a.kind == atomEqual {
		l, okL := p.equals[a.left]
		r, okR := p.equals[a.right]
		if okL && okR {
			return TruthOf(l.val == r.val)
		}
	}
	if a.obj != nil {
		if def := p.defs[a.obj]; def != nil {
			return fl.Decide(def, p, known)
		}
	}
	return Undecided
}

// Assume adds a proposition, or its negation, to the path. It reports false when that contradicts
// what the path has established, in which case no execution takes this path.
func (fl *Flow) Assume(g *Prop, holds bool, p *Path, known Known) bool {
	if !holds {
		g = g.Not()
	}
	return fl.learn(g, p, known) && fl.propagate(p, known)
}

func (fl *Flow) learn(g *Prop, p *Path, known Known) bool {
	switch fl.Decide(g, p, known) {
	case Yes:
		return true
	case No:
		return false
	case Undecided:
	}
	switch g.kind {
	case propAtom:
		a, holds := g.atom, !g.neg
		switch {
		case a.key == "":
		case a.term != "" && holds:
			p.equals[a.term] = exactly{val: a.val, roots: a.roots}
		default:
			p.atoms[a.key] = fact{holds: holds, roots: a.roots}
		}
		if p.states != nil {
			fl.refine(a, holds, p)
		}
		if def := p.defs[a.obj]; a.obj != nil && def != nil {
			if !holds {
				def = def.Not()
			}
			return fl.learn(def, p, known)
		}
	case propAll:
		for _, q := range g.parts {
			if !fl.learn(q, p, known) {
				return false
			}
		}
	case propAny:
		rest := fl.open(g, p, known)
		if len(rest) == 1 {
			return fl.learn(rest[0], p, known)
		}
		if c := compound(propAny, rest...); c.key != "" {
			p.clauses = append(p.clauses, c)
		}
	}
	return true
}

// open lists the parts of a disjunction that are not settled.
func (fl *Flow) open(g *Prop, p *Path, known Known) []*Prop {
	var rest []*Prop
	for _, q := range g.parts {
		if fl.Decide(q, p, known) == Undecided {
			rest = append(rest, q)
		}
	}
	return rest
}

// propagate resolves the known disjunctions against the settled atoms until nothing new follows.
func (fl *Flow) propagate(p *Path, known Known) bool {
	for changed := true; changed; {
		changed = false
		pending := p.clauses
		p.clauses = nil
		for _, c := range pending {
			satisfied := false
			for _, q := range c.parts {
				satisfied = satisfied || fl.Decide(q, p, known) == Yes
			}
			if satisfied {
				continue
			}
			rest := fl.open(c, p, known)
			switch len(rest) {
			case 0:
				return false
			case 1:
				if !fl.learn(rest[0], p, known) {
					return false
				}
				changed = true
			case len(c.parts):
				p.clauses = append(p.clauses, c)
			default:
				p.clauses = append(p.clauses, compound(propAny, rest...))
			}
		}
	}
	return true
}

// meet keeps only the guards both paths agree on.
func (p *Path) meet(o *Path) {
	for k, v := range p.atoms {
		if w, ok := o.atoms[k]; !ok || w.holds != v.holds {
			delete(p.atoms, k)
		}
	}
	for k, v := range p.equals {
		if w, ok := o.equals[k]; !ok || w.val != v.val {
			delete(p.equals, k)
		}
	}
	p.clauses = slices.DeleteFunc(p.clauses, func(g *Prop) bool {
		return !slices.ContainsFunc(o.clauses, func(h *Prop) bool { return h.key == g.key })
	})
	for k, g := range p.defs {
		if h := o.defs[k]; h == nil || h.key != g.key {
			delete(p.defs, k)
		}
	}
}
