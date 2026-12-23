package kernel

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"github.com/local/goscope/internal/config"
)

// This file evaluates expressions over the state domain. Calls into module functions are analyzed
// in the context of their arguments, so a helper that writes a state constant, one that hands its
// input on, and one that picks the next state from the current one are told apart. Whatever is not
// understood yields an unknown value, never a guess.

// Flow is the path semantics of one function body: which expressions keep their value between
// writes, what a guard implies, and which states a value may carry.
//
//goscope:partial
type Flow struct {
	m     *Module
	f     *Func
	info  *types.Info
	wild  map[types.Object]bool // variables that can change without being named by an assignment
	loose bool                  // the body has control flow that is not followed
	props map[ast.Node]*Prop
	terms map[ast.Expr]stableTerm
}

// Flow returns the path semantics of f.
func (m *Module) Flow(f *Func) *Flow {
	if fl, ok := m.flows[f.Key]; ok {
		return fl
	}
	fl := &Flow{
		m: m, f: f, info: f.Pkg.TypesInfo,
		wild: make(map[types.Object]bool), props: make(map[ast.Node]*Prop), terms: make(map[ast.Expr]stableTerm),
	}
	m.flows[f.Key] = fl
	for _, v := range fl.inputs() {
		m.objectID(v)
	}
	if f.Decl.Body == nil {
		return fl
	}
	escape := func(e ast.Expr) {
		if root := rootOf(fl.info, e); root != nil {
			fl.wild[root] = true
		}
	}
	ast.Inspect(f.Decl.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			if v, ok := fl.info.Defs[x].(*types.Var); ok {
				m.objectID(v)
			}
		case *ast.CaseClause:
			if v := fl.info.Implicits[x]; v != nil {
				m.objectID(v)
			}
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				escape(x.X)
			}
		case *ast.SliceExpr:
			if _, isArray := fl.typeOf(x.X).Underlying().(*types.Array); isArray {
				escape(x.X)
			}
		case *ast.SelectorExpr:
			// Calling a pointer method on a variable takes its address.
			if sel := fl.info.Selections[x]; sel != nil && sel.Kind() == types.MethodVal {
				if sig, ok := sel.Obj().Type().(*types.Signature); ok && sig.Recv() != nil {
					if _, isPtr := types.Unalias(sig.Recv().Type()).(*types.Pointer); isPtr {
						escape(x.X)
					}
				}
			}
		case *ast.FuncLit:
			for _, o := range mutated(fl.info, x.Body) {
				fl.wild[o] = true
			}
		case *ast.DeferStmt, *ast.GoStmt, *ast.SelectStmt, *ast.SendStmt, *ast.LabeledStmt:
			fl.loose = true
		case *ast.BranchStmt:
			fl.loose = fl.loose || x.Label != nil || x.Tok == token.GOTO || x.Tok == token.FALLTHROUGH
		}
		return true
	})
	if fl.loose {
		for _, o := range mutated(fl.info, f.Decl.Body) {
			fl.wild[o] = true
		}
	}
	return fl
}

// inputs lists the receiver and the parameters.
func (fl *Flow) inputs() []*types.Var {
	var out []*types.Var
	if sig, ok := fl.f.Obj.Type().(*types.Signature); ok {
		if r := sig.Recv(); r != nil {
			out = append(out, r)
		}
		for i := range sig.Params().Len() {
			out = append(out, sig.Params().At(i))
		}
	}
	return out
}

// rootOf returns the variable an operand lives in.
func rootOf(info *types.Info, e ast.Expr) types.Object {
	for {
		switch x := unparen(e).(type) {
		case *ast.Ident:
			return info.ObjectOf(x)
		case *ast.SelectorExpr:
			if info.Selections[x] == nil {
				return info.Uses[x.Sel]
			}
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.SliceExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.TypeAssertExpr:
			e = x.X
		default:
			return nil
		}
	}
}

// mutated lists the variables that code inside n assigns, declares, or rebinds.
func mutated(info *types.Info, n ast.Node) []types.Object {
	var out []types.Object
	add := func(o types.Object) {
		if o != nil && !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	ast.Inspect(n, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for _, l := range x.Lhs {
				add(rootOf(info, l))
			}
		case *ast.IncDecStmt:
			add(rootOf(info, x.X))
		case *ast.RangeStmt:
			for _, l := range []ast.Expr{x.Key, x.Value} {
				if l != nil {
					add(rootOf(info, l))
				}
			}
		case *ast.ValueSpec:
			for _, id := range x.Names {
				add(info.Defs[id])
			}
		case *ast.CaseClause:
			add(info.Implicits[x])
		}
		return true
	})
	return out
}

// Track returns the path on which f is entered with the subject in the given state, an exact
// constant; an empty state leaves it open.
func (fl *Flow) Track(sub *Subject, state string) *Path {
	fl.m.fuel = maxFuel
	t := &tracked{sub: sub, vars: make(map[types.Object]*Abs), inputs: make(map[string]limit)}
	if sub.Root != nil {
		t.pin = fl.m.location(sub.Root, sub.Fields)
		if state != "" {
			t.inputs[t.pin] = limit{is: state}
		}
	}
	for _, v := range fl.inputs() {
		t.vars[v] = from(srcInput, fl.m.location(v, nil))
	}
	fl.zeroResults(t)
	t.stored.Unknown = fl.loose
	p := fl.NewPath()
	p.states = t
	return p
}

func (fl *Flow) zeroResults(t *tracked) {
	if sig, ok := fl.f.Obj.Type().(*types.Signature); ok {
		for i := range sig.Results().Len() {
			if r := sig.Results().At(i); r.Name() != "" {
				t.vars[r] = zeroOf(r.Type())
			}
		}
	}
}

// Examined reports whether a guard on the path compared the tracked state.
func (p *Path) Examined() bool { return p.states != nil && p.states.examined }

// Stored returns the states the path has handed to operations.
func (p *Path) Stored() States {
	if p.states == nil {
		return States{}
	}
	return p.states.stored
}

// Assign moves the path over an assignment. A call that may return in distinguishable ways yields
// one path for each of them; p itself is always among the results.
func (fl *Flow) Assign(lhs, rhs []ast.Expr, tok token.Token, p *Path) []*Path {
	plain := tok == token.ASSIGN || tok == token.DEFINE
	if plain && len(rhs) == 1 {
		if call, ok := unparen(rhs[0]).(*ast.CallExpr); ok {
			return fl.Call(lhs, call, p)
		}
	}
	vals := make([]*Abs, len(lhs))
	if p.states != nil {
		for i, r := range rhs {
			if v := fl.Eval(r, p); plain && len(lhs) == len(rhs) {
				vals[i] = v
			}
		}
	}
	fl.bind(lhs, vals, p)
	if plain {
		fl.define(lhs, rhs, p)
	}
	return []*Path{p}
}

// Call moves the path over a call that assigns its results to lhs, as Assign does.
func (fl *Flow) Call(lhs []ast.Expr, call *ast.CallExpr, p *Path) []*Path {
	exits := fl.Exits(call, p)
	out := make([]*Path, 0, len(exits))
	for i, e := range exits {
		q := p
		if i < len(exits)-1 {
			q = p.Clone()
		}
		fl.Return(lhs, call, e, q)
		out = append(out, q)
	}
	return out
}

// Return continues the path after a call has come back through one of its exits.
func (fl *Flow) Return(lhs []ast.Expr, call *ast.CallExpr, e Exit, p *Path) {
	vals := make([]*Abs, len(lhs))
	if t := p.states; t != nil {
		t.stored.Merge(e.stored)
		t.examined = t.examined || e.examined
		if e.inputs != nil {
			t.inputs = maps.Clone(e.inputs)
		}
		if len(e.Results) == len(lhs) {
			copy(vals, e.Results)
		}
		// The subject of a function that loads it is whatever the loading call returns.
		for i, l := range lhs {
			id, ok := l.(*ast.Ident)
			if ok && t.sub.Loaded && fl.info.ObjectOf(id) == types.Object(t.sub.Root) && (fl.info.Defs[id] != nil || !t.received) {
				vals[i] = from(srcInput, fl.m.location(t.sub.Root, nil))
				t.received = true
			}
		}
	}
	fl.bind(lhs, vals, p)
	fl.define(lhs, []ast.Expr{call}, p)
}

// Forget drops what is known about the variable that a statement changes in a way not modelled.
func (fl *Flow) Forget(target ast.Expr, p *Path) {
	fl.bind([]ast.Expr{target}, []*Abs{nil}, p)
}

// Havoc drops what is known about the variables that code inside n changes, and returns them.
func (fl *Flow) Havoc(n ast.Node, p *Path) []types.Object {
	moved := mutated(fl.info, n)
	for _, o := range moved {
		p.drop(o)
	}
	return moved
}

// drop makes a variable completely unknown.
func (p *Path) drop(o types.Object) {
	p.forget(o)
	if p.states != nil {
		delete(p.states.vars, o)
	}
}

// Declare binds variables declared without a value.
func (fl *Flow) Declare(names []*ast.Ident, p *Path) {
	for _, id := range names {
		if o := fl.info.Defs[id]; o != nil {
			zero := zeroOf(o.Type())
			p.drop(o)
			if p.states != nil {
				p.states.vars[o] = zero
			}
			if zero != nil && zero.alts[0].src.kind == srcConst {
				fl.set(id, zero.alts[0].src.val, p)
			}
		}
	}
}

// EnterClause binds the variable that a type-switch clause declares.
func (fl *Flow) EnterClause(subject ast.Expr, cc *ast.CaseClause, p *Path) {
	if o := fl.info.Implicits[cc]; o != nil {
		p.drop(o)
		if p.states != nil {
			p.states.vars[o] = fl.Eval(subject, p)
		}
	}
}

// bind drops every fact about the old values of the targets before storing the new ones, so no
// guard outlives the reassignment of a variable it mentions.
func (fl *Flow) bind(lhs []ast.Expr, vals []*Abs, p *Path) {
	for _, l := range lhs {
		if root := rootOf(fl.info, l); root != nil {
			p.forget(root)
		}
	}
	if p.states != nil {
		for i, l := range lhs {
			fl.store(l, vals[i], p.states)
		}
	}
}

func (fl *Flow) store(l ast.Expr, v *Abs, t *tracked) {
	for {
		if root, path, ok := fl.place(l); ok {
			t.vars[root] = t.vars[root].with(path, v)
			return
		}
		// Writing an element or through a reference leaves the container with unknown content.
		switch x := unparen(l).(type) {
		case *ast.IndexExpr:
			l, v = x.X, nil
		case *ast.SelectorExpr:
			l, v = x.X, nil
		case *ast.StarExpr:
			l, v = x.X, nil
		default:
			return
		}
	}
}

// define remembers what an assignment establishes: a target equals the constant it was set to, and a
// Boolean local is the guard it was computed from.
func (fl *Flow) define(lhs, rhs []ast.Expr, p *Path) {
	if len(lhs) != len(rhs) {
		return
	}
	for i, l := range lhs {
		root := rootOf(fl.info, l)
		shared := slices.ContainsFunc(lhs, func(o ast.Expr) bool { return o != l && rootOf(fl.info, o) == root })
		if val, ok := fl.exact(rhs[i]); ok && !shared {
			fl.set(l, val, p)
		}
		id, ok := l.(*ast.Ident)
		if !ok {
			continue
		}
		v, ok := IsLocalVar(fl.info.ObjectOf(id))
		if !ok || fl.wild[v] || !isBoolean(v.Type()) {
			continue
		}
		g := fl.Guard(rhs[i])
		overwritten := slices.ContainsFunc(lhs, func(l ast.Expr) bool { return slices.Contains(g.roots, rootOf(fl.info, l)) })
		if g.key != "" && !overwritten {
			p.defs[v] = g
		}
	}
}

// set records that a variable, or a field of one, now equals a constant.
func (fl *Flow) set(target ast.Expr, val string, p *Path) {
	root, path, ok := fl.place(target)
	if !ok {
		return
	}
	t := root.Type()
	if len(path) > 0 {
		t = path[len(path)-1].Type()
	}
	key, roots := fl.term(target)
	switch {
	case key == "" || types.IsInterface(t):
	case isBoolean(t):
		p.atoms[key] = fact{holds: val == "true", roots: roots}
	default:
		p.equals[key] = exactly{val: val, roots: roots}
	}
}

// Eval abstracts the value of an expression at the current point of a tracked path.
func (fl *Flow) Eval(e ast.Expr, p *Path) *Abs {
	e = unparen(e)
	if tv, ok := fl.info.Types[e]; ok {
		if tv.Value != nil {
			return from(srcConst, tv.Value.ExactString())
		}
		if tv.IsNil() {
			return from(srcNil, "")
		}
	}
	return interfaceNil(fl.eval(e, p), fl.typeOf(e))
}

// interfaceNil forgets a value of a type that is no interface but may be nil: put into an interface,
// such a value is not a nil interface.
func interfaceNil(v *Abs, t types.Type) *Abs {
	if v != nil && !isInterface(t) && slices.ContainsFunc(v.alts, func(a *alt) bool { return a.src.kind == srcNil }) {
		return nil
	}
	return v
}

func isTypeParam(t types.Type) bool {
	_, ok := types.Unalias(t).(*types.TypeParam)
	return ok
}

func isInterface(t types.Type) bool { return types.IsInterface(t) && !isTypeParam(t) }

func (fl *Flow) eval(e ast.Expr, p *Path) *Abs {
	switch x := e.(type) {
	case *ast.Ident, *ast.SelectorExpr:
		if v, ok := rootOf(fl.info, x).(*types.Var); ok && IsSentinelVar(v) {
			return from(srcNonNil, "")
		}
		if root, path, ok := fl.place(x); ok {
			return fl.informed(x, p.states.vars[root].read(path), p)
		}
		if sel, ok := x.(*ast.SelectorExpr); ok {
			if s := fl.info.Selections[sel]; s != nil && s.Kind() == types.FieldVal && !s.Indirect() {
				return fl.Eval(sel.X, p).read(crossed(s.Recv(), s.Index()))
			}
		}
		return nil
	case *ast.CompositeLit:
		return fl.literalValue(x, p)
	case *ast.CallExpr:
		return fl.callValue(x, p)
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			return from(srcNonNil, "")
		}
	}
	if isBoolean(fl.typeOf(e)) {
		switch fl.Decide(fl.Guard(e), p, nil) {
		case Yes:
			return from(srcConst, "true")
		case No:
			return from(srcConst, "false")
		case Undecided:
		}
	}
	return nil
}

// informed replaces a value of unknown or foreign origin by the constant that a guard on the path
// found it equal to.
func (fl *Flow) informed(e ast.Expr, v *Abs, p *Path) *Abs {
	if v != nil && slices.ContainsFunc(v.alts, func(a *alt) bool { return a.src.kind != srcForeign || len(a.over) > 0 }) {
		return v
	}
	key, _ := fl.term(e)
	if key == "" {
		return v
	}
	if known, ok := p.equals[key]; ok {
		return from(srcConst, known.val)
	}
	if f, ok := p.atoms[key]; ok {
		if f.holds {
			return from(srcConst, "true")
		}
		return from(srcConst, "false")
	}
	return v
}

func (fl *Flow) literalValue(x *ast.CompositeLit, p *Path) *Abs {
	st, ok := fl.typeOf(x).Underlying().(*types.Struct)
	if !ok {
		return nil
	}
	over := make(map[string]*Abs, len(x.Elts))
	for i, elt := range x.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok {
				over[id.Name] = fl.Eval(kv.Value, p)
			}
		} else if i < st.NumFields() {
			over[st.Field(i).Name()] = fl.Eval(elt, p)
		}
	}
	return newAbs(newAlt(source{kind: srcZero, val: ""}, over))
}

// callValue joins the first result over every way the call may return.
func (fl *Flow) callValue(call *ast.CallExpr, p *Path) *Abs {
	var out *Abs
	for i, e := range fl.Exits(call, p) {
		p.states.examined = p.states.examined || e.examined
		p.states.stored.Merge(e.stored)
		if len(e.Results) == 0 {
			return nil
		}
		if i == 0 {
			out = e.Results[0]
		} else {
			out = joinAbs(out, e.Results[0])
		}
	}
	return out
}

// Exit is one way a call may return.
//
//goscope:partial
type Exit struct {
	Results []*Abs // empty when nothing is known about them
	Failed  Truth  // whether the error result is non-nil

	stored   States // states handed to operations
	written  States // those, and the ones handed back to the caller
	examined bool
	inputs   map[string]limit // what the callee's guards established; nil when nothing
}

// Key identifies what a caller can tell about the exit, except for what the callee's guards
// established about the inputs.
func (e Exit) Key() string {
	var b strings.Builder
	for _, r := range e.Results {
		b.WriteString(r.key() + ",")
	}
	b.WriteString(string(rune('0'+int(e.Failed))) + e.stored.key() + ";" + e.written.key())
	if e.examined {
		b.WriteString("!")
	}
	return b.String()
}

// join widens the exit to cover another one of the same function.
func (e *Exit) join(o Exit) {
	results := slices.Clone(e.Results)
	for i := range results {
		results[i] = joinAbs(results[i], o.Results[i])
	}
	e.Results = results
	if e.Failed != o.Failed {
		e.Failed = Undecided
	}
	e.stored.Merge(o.stored)
	e.written.Merge(o.written)
	e.examined = e.examined || o.examined
	e.inputs = commonLimits(e.inputs, o.inputs)
}

// MayReturn reports whether the exit can carry the constant c as the three-valued outcome in the
// given result.
func (p *Path) MayReturn(e Exit, result int, o *Outcome, c *types.Const) bool {
	if p.states == nil || result >= len(e.Results) {
		return true
	}
	v := e.Results[result]
	if o.field != nil {
		v = v.field(o.field)
	}
	return v == nil || slices.ContainsFunc(v.alts, func(a *alt) bool { return !p.states.excludes(a, c.Val().ExactString()) })
}

// handoff is what a return statement passes to the caller: the abstract values, and the static
// types of the returned expressions.
//
//goscope:partial
type handoff struct {
	t    *tracked
	vals []*Abs
	typs []types.Type
}

// handoffs evaluates the results of a return statement. A returned call contributes one handoff
// for every way it may come back.
func (fl *Flow) handoffs(results []ast.Expr, p *Path) []handoff {
	if len(results) == 0 {
		return []handoff{fl.bare(p)}
	}
	if len(results) == 1 {
		if call, ok := unparen(results[0]).(*ast.CallExpr); ok {
			typs := []types.Type{fl.typeOf(call)}
			if tuple, ok := typs[0].(*types.Tuple); ok {
				typs = nil
				for i := range tuple.Len() {
					typs = append(typs, tuple.At(i).Type())
				}
			}
			var out []handoff
			for _, e := range fl.Exits(call, p) {
				q := p.Clone()
				fl.Return(nil, call, e, q)
				vals := make([]*Abs, len(typs))
				copy(vals, e.Results)
				out = append(out, handoff{t: q.states, vals: vals, typs: typs})
			}
			return out
		}
	}
	one := handoff{t: p.states}
	for _, r := range results {
		one.vals = append(one.vals, fl.Eval(r, p))
		one.typs = append(one.typs, fl.typeOf(r))
	}
	return []handoff{one}
}

// bare is what a return without operands passes on: the named results.
func (fl *Flow) bare(p *Path) handoff {
	h := handoff{t: p.states}
	if sig, ok := fl.f.Obj.Type().(*types.Signature); ok {
		for i := range sig.Results().Len() {
			v := sig.Results().At(i)
			var val *Abs
			if !fl.wild[v] {
				val = p.states.vars[v]
			}
			h.vals, h.typs = append(h.vals, val), append(h.typs, v.Type())
		}
	}
	return h
}

// Returned judges a tracked path that ends by returning the given expressions: where it leaves the
// state unless it fails, and whether it fails.
func (fl *Flow) Returned(results []ast.Expr, p *Path) (Landing, Truth) {
	var out Landing
	verdict := Undecided
	if p.states == nil {
		return out, verdict
	}
	for i, h := range fl.handoffs(results, p) {
		failed := fl.failed(h)
		if failed != Yes {
			out.Merge(fl.m.landing(h))
		}
		if i == 0 {
			verdict = failed
		} else if verdict != failed {
			verdict = Undecided
		}
	}
	return out, verdict
}

// failed reports whether the error among the returned values is non-nil.
func (fl *Flow) failed(h handoff) Truth {
	out := No
	sig, ok := fl.f.Obj.Type().(*types.Signature)
	for i := range h.vals {
		if !ok || i >= sig.Results().Len() || !IsError(sig.Results().At(i).Type()) {
			continue
		}
		if t := h.typs[i]; !types.IsInterface(t) && t != types.Typ[types.UntypedNil] {
			h.vals[i] = from(srcNonNil, "") // even a nil pointer makes a non-nil error
		}
		out = forEachPair(h.vals[i], from(srcNil, ""), h.t.equal).Not()
	}
	return out
}

// Landing is where a path leaves the tracked state: what the function hands back, or what it stored
// when it hands back no state of its own. Via lists the other states it stored on the way there.
//
//goscope:partial
type Landing struct {
	States
	Via States
}

// Merge adds the landing of another path.
func (l *Landing) Merge(o Landing) {
	l.States.Merge(o.States)
	l.Via.Merge(o.Via)
}

func (m *Module) landing(h handoff) Landing {
	back := m.leaving(h.t, h.vals, h.typs)
	if len(back.Writes) == 0 && !back.Unknown {
		return Landing{States: m.written(h)}
	}
	return Landing{States: back, Via: States{Writes: h.t.stored.Writes, Unknown: h.t.stored.Unknown}}
}

func (m *Module) written(h handoff) States {
	out := m.leaving(h.t, h.vals, h.typs)
	foreign := !out.tracks()
	out.Merge(h.t.stored)
	// Handing back what a port chose says nothing once the path has stored a state of its own.
	if foreign && out.tracks() {
		out.External = false
	}
	return out
}

// Exits lists the ways a call may return on this path. Without state tracking there is a single
// one, which says nothing.
func (fl *Flow) Exits(call *ast.CallExpr, p *Path) []Exit {
	if p.states == nil {
		return []Exit{{Failed: Undecided}}
	}
	one := func(v *Abs) []Exit { return []Exit{{Results: []*Abs{v}, Failed: No}} }
	if v, ok := fl.exact(call); ok {
		return one(from(srcConst, v))
	}
	cls := fl.m.Classify(fl.info, call)
	switch cls.Kind {
	case CallConversion:
		if len(call.Args) != 1 {
			return one(nil)
		}
		v := fl.Eval(call.Args[0], p)
		src, dst := fl.typeOf(call.Args[0]), fl.typeOf(call)
		generic := isTypeParam(src) || isTypeParam(dst)
		if types.Identical(src, dst) || isInterface(dst) || !generic && types.IdenticalIgnoreTags(src.Underlying(), dst.Underlying()) {
			return one(v)
		}
		return one(nil)
	case CallBuiltin, CallForbidden:
		for _, a := range call.Args {
			if tv := fl.info.Types[a]; !tv.IsType() {
				fl.Eval(a, p)
			}
		}
		return one(nil)
	case CallLeaf, CallFallibleLeaf, CallLogic:
		if cls.Label == "errors.New" || cls.Label == "fmt.Errorf" {
			return one(from(srcNonNil, ""))
		}
		if f := fl.m.funcs[cls.Key]; f != nil {
			return fl.m.enter(f, fl.arguments(call, cls, p), p.states)
		}
	case CallDynamic:
		if exits := fl.dispatch(call, cls, p); exits != nil {
			return exits
		}
	case CallPort, CallUnknown:
	}
	return fl.outside(call, cls, p)
}

// arguments evaluates the receiver, if any, and the arguments of a call.
func (fl *Flow) arguments(call *ast.CallExpr, cls Call, p *Path) []*Abs {
	var out []*Abs
	if sel, ok := unparen(call.Fun).(*ast.SelectorExpr); ok && cls.Recv != nil {
		if s := fl.info.Selections[sel]; s != nil && s.Kind() == types.MethodVal {
			embedded := s.Index()[:len(s.Index())-1]
			out = append(out, fl.Eval(cls.Recv, p).read(crossed(s.Recv(), embedded)))
		}
	}
	for _, a := range call.Args {
		out = append(out, fl.Eval(a, p))
	}
	return out
}

// dispatch resolves a method call on a sealed sum to the methods of its variants.
func (fl *Flow) dispatch(call *ast.CallExpr, cls Call, p *Path) []Exit {
	if cls.Recv == nil || cls.Func == nil {
		return nil
	}
	sum := fl.m.SumOf(fl.typeOf(cls.Recv))
	if sum == nil || len(sum.PointerOnly) > 0 {
		return nil
	}
	args := fl.arguments(call, cls, p)
	var out []Exit
	for _, v := range sum.Variants {
		f := fl.m.funcs[v.Pkg().Path()+".("+v.Name()+")."+cls.Func.Name()]
		if f == nil {
			return nil
		}
		out = append(out, fl.m.enter(f, args, p.states)...)
	}
	return out
}

// outside models a call that is not entered: it may succeed or fail, its results are its own, and
// unless it only reads, the states among its arguments have left the function.
func (fl *Flow) outside(call *ast.CallExpr, cls Call, p *Path) []Exit {
	args := fl.arguments(call, cls, p)
	acts := cls.Kind != CallLeaf && cls.Kind != CallFallibleLeaf
	if cls.Kind == CallUnknown && cls.Func != nil && cls.Func.Pkg() != nil && pureLeafStdlib(cls.Func) {
		acts = false
	}
	var value *Abs
	if acts {
		value = from(srcForeign, "")
	}
	done, failed := Exit{Failed: No}, Exit{Failed: Yes}
	fallible := false
	if sig := Signature(fl.info, call); sig != nil {
		for i := range sig.Results().Len() {
			if IsError(sig.Results().At(i).Type()) {
				fallible = true
				done.Results = append(done.Results, from(srcNil, ""))
				failed.Results = append(failed.Results, from(srcNonNil, ""))
				continue
			}
			done.Results = append(done.Results, value)
			failed.Results = append(failed.Results, value)
		}
	}
	if acts && !fl.m.readOnly(cls) {
		var typs []types.Type
		if len(args) > len(call.Args) {
			typs = append(typs, fl.typeOf(cls.Recv))
		}
		for _, a := range call.Args {
			typs = append(typs, fl.typeOf(a))
		}
		sent := fl.m.leaving(p.states, args, typs)
		done.stored = States{Writes: sent.Writes, Unknown: sent.Unknown}
		failed.stored = done.stored
	}
	if !fallible {
		return []Exit{done}
	}
	return []Exit{done, failed}
}

func (m *Module) readOnly(cls Call) bool {
	if cls.Kind != CallPort {
		return false
	}
	spec, ok := m.Contract(cls.Port, cls.Method)
	return ok && spec.Kind == config.KindRead
}
