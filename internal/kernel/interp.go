package kernel

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"sort"
	"strings"
)

// This file runs function bodies over the state domain. The interpreter follows every path of the
// structured syntax, joins paths whose variables agree, and iterates loops to a fixpoint. When it
// meets a statement it cannot follow, the function may do anything.

const (
	maxPaths  = 48     // paths kept apart at one program point before they are joined
	maxRounds = 5      // loop iterations followed before the changing variables are given up
	maxFuel   = 200000 // statements interpreted for one question
)

// Moves is what f does to the tracked state when it is entered with the subject in the given
// state: the states of every return that does not fail, and those stored on any path at all.
func (fl *Flow) Moves(sub *Subject, state string) States {
	var out States
	for _, e := range fl.run(fl.Track(sub, state)) {
		if e.Failed == Yes {
			out.Merge(e.stored)
		} else {
			out.Merge(e.written)
		}
	}
	return out
}

// enter runs a module function on abstract arguments, the receiver first.
func (m *Module) enter(f *Func, args []*Abs, caller *tracked) []Exit {
	fl := m.Flow(f)
	if m.active[f.Key] || m.fuel <= 0 {
		return fl.unknownExits()
	}
	key := f.Key + "("
	for _, a := range args {
		key += a.key() + ","
	}
	key += ")" + caller.context()
	if exits, ok := m.exits[key]; ok {
		return exits
	}
	m.active[f.Key] = true
	exits := fl.run(fl.entry(args, caller))
	delete(m.active, f.Key)
	if m.fuel > 0 {
		m.exits[key] = exits
	}
	return exits
}

// entry is the path on which the function is entered with the given arguments, the receiver first.
func (fl *Flow) entry(args []*Abs, caller *tracked) *Path {
	p := fl.NewPath()
	p.states = caller.clone()
	p.states.vars = make(map[types.Object]*Abs)
	p.states.stored, p.states.examined, p.states.received = States{}, false, true
	sig, ok := fl.f.Obj.Type().(*types.Signature)
	for i, v := range fl.inputs() {
		// The packed slice of a variadic call is not modelled.
		if ok && i < len(args) && !(sig.Variadic() && i >= len(fl.inputs())-1) {
			p.states.vars[v] = args[i]
		}
	}
	fl.zeroResults(p.states)
	return p
}

// unknownExits is the top element: any result, either outcome, and any state stored.
func (fl *Flow) unknownExits() []Exit {
	e := Exit{Failed: No, written: States{Unknown: true}}
	if sig, ok := fl.f.Obj.Type().(*types.Signature); ok {
		e.Results = make([]*Abs, sig.Results().Len())
		for i := range sig.Results().Len() {
			if IsError(sig.Results().At(i).Type()) {
				e.Failed = Undecided
			}
		}
	}
	e.stored.Unknown = fl.m.Role(fl.f.Pkg.PkgPath) != RolePure
	return []Exit{e}
}

// run interprets the body from its entry path and returns every way out.
func (fl *Flow) run(p *Path) []Exit {
	sig, ok := fl.f.Obj.Type().(*types.Signature)
	if !ok || fl.f.Decl.Body == nil || fl.loose {
		return fl.unknownExits()
	}
	it := &interp{fl: fl, sig: sig, seen: make(map[string]int)}
	for _, end := range it.stmts(fl.f.Decl.Body.List, []*Path{p}) {
		if sig.Results().Len() == 0 {
			it.exit(handoff{t: end.states})
		}
	}
	if it.lost {
		return fl.unknownExits()
	}
	if len(it.exits) <= maxPaths {
		return it.exits
	}
	var out []Exit
	for _, e := range it.exits {
		if i := slices.IndexFunc(out, func(o Exit) bool { return o.Failed == e.Failed }); i >= 0 {
			out[i].join(e)
		} else {
			out = append(out, e)
		}
	}
	return out
}

// interp enumerates the paths of a body.
//
//goscope:partial
type interp struct {
	fl     *Flow
	sig    *types.Signature
	exits  []Exit
	seen   map[string]int // exit key -> index in exits
	breaks []*Path        // paths that left the innermost loop or switch
	nexts  []*Path        // paths that reached a continue
	lost   bool           // a statement could not be followed
}

func (it *interp) stmts(list []ast.Stmt, in []*Path) []*Path {
	for _, st := range list {
		if len(in) == 0 || it.lost {
			return nil
		}
		in = it.merge(it.stmt(st, in))
	}
	return in
}

// block runs the statements of a nested scope.
func (it *interp) block(list []ast.Stmt, in []*Path) []*Path {
	return it.leave(it.stmts(list, in), list...)
}

// leave drops the variables that a finished scope declared, so that paths which differ only in
// them can be merged.
func (it *interp) leave(paths []*Path, scope ...ast.Stmt) []*Path {
	var gone []types.Object
	for _, st := range scope {
		switch x := st.(type) {
		case *ast.AssignStmt:
			for _, l := range x.Lhs {
				if id, ok := l.(*ast.Ident); ok && it.fl.info.Defs[id] != nil {
					gone = append(gone, it.fl.info.Defs[id])
				}
			}
		case *ast.DeclStmt:
			gone = append(gone, mutated(it.fl.info, x)...)
		}
	}
	for _, p := range paths {
		for _, o := range gone {
			p.drop(o)
		}
	}
	return paths
}

// merge joins the paths whose variables agree, keeping the guards they share. Once there are too
// many different ones it joins them all.
func (it *interp) merge(in []*Path) []*Path {
	if len(in) < 2 {
		return in
	}
	index := make(map[string]*Path, len(in))
	var out []*Path
	for _, p := range in {
		id := p.states.key(it.fl.m)
		if same, ok := index[id]; ok {
			same.join(p)
			continue
		}
		index[id] = p
		out = append(out, p)
	}
	if len(out) > maxPaths {
		for _, p := range out[1:] {
			out[0].join(p)
		}
		out = out[:1]
	}
	return out
}

func (t *tracked) key(m *Module) string {
	parts := make([]string, 0, len(t.vars))
	for o, v := range t.vars {
		if v != nil {
			parts = append(parts, m.objectID(o)+"="+v.id)
		}
	}
	sort.Strings(parts)
	id := strings.Join(parts, "\n") + "\n" + t.stored.key()
	if t.examined {
		id += "!"
	}
	return id
}

// join makes p describe the executions of both paths.
func (p *Path) join(o *Path) {
	p.meet(o)
	t, u := p.states, o.states
	for k, v := range t.vars {
		if w, ok := u.vars[k]; ok {
			t.vars[k] = joinAbs(v, w)
		} else {
			delete(t.vars, k)
		}
	}
	t.inputs = commonLimits(t.inputs, u.inputs)
	t.stored.Merge(u.stored)
	t.examined = t.examined || u.examined
	t.received = t.received && u.received
}

func (it *interp) split(g *Prop, in []*Path) (yes, no []*Path) {
	for _, p := range in {
		switch it.fl.Decide(g, p, nil) {
		case Yes:
			yes = append(yes, p)
		case No:
			no = append(no, p)
		case Undecided:
			q := p.Clone()
			if it.fl.Assume(g, true, p, nil) {
				yes = append(yes, p)
			}
			if it.fl.Assume(g, false, q, nil) {
				no = append(no, q)
			}
		}
	}
	return yes, no
}

func (it *interp) stmt(st ast.Stmt, in []*Path) []*Path {
	fl := it.fl
	fl.m.fuel -= len(in)
	if fl.m.fuel <= 0 {
		it.lost = true
		return nil
	}
	switch x := st.(type) {
	case nil, *ast.EmptyStmt:
		return in
	case *ast.AssignStmt:
		var out []*Path
		for _, p := range in {
			out = append(out, fl.Assign(x.Lhs, x.Rhs, x.Tok, p)...)
		}
		return out
	case *ast.DeclStmt:
		return it.declare(x, in)
	case *ast.IncDecStmt:
		for _, p := range in {
			fl.Forget(x.X, p)
		}
		return in
	case *ast.ExprStmt:
		if call, ok := unparen(x.X).(*ast.CallExpr); ok {
			return it.call(call, in)
		}
	case *ast.ReturnStmt:
		for _, p := range in {
			it.ret(x, p)
		}
		return nil
	case *ast.BlockStmt:
		return it.block(x.List, in)
	case *ast.IfStmt:
		yes, no := it.split(fl.Guard(x.Cond), it.header(x.Init, in))
		out := it.block(x.Body.List, yes)
		if x.Else != nil {
			no = it.stmts([]ast.Stmt{x.Else}, no)
		}
		return it.leave(append(out, no...), x.Init)
	case *ast.SwitchStmt:
		return it.leave(it.switches(x, it.header(x.Init, in)), x.Init)
	case *ast.TypeSwitchStmt:
		return it.leave(it.typeSwitch(x, it.header(x.Init, in)), x.Init)
	case *ast.ForStmt:
		var out []*Path
		for _, p := range it.header(x.Init, in) {
			_, left := it.loop(x, p)
			out = append(out, left...)
		}
		return it.leave(out, x.Init)
	case *ast.RangeStmt:
		var out []*Path
		for _, p := range in {
			fl.Eval(x.X, p)
			_, left := it.loop(x, p)
			out = append(out, left...)
		}
		return out
	case *ast.BranchStmt:
		if x.Tok == token.BREAK {
			it.breaks = append(it.breaks, in...)
		} else {
			it.nexts = append(it.nexts, in...)
		}
		return nil
	}
	it.lost = true
	return nil
}

// header runs the initializer of a compound statement.
func (it *interp) header(init ast.Stmt, in []*Path) []*Path {
	if init == nil {
		return in
	}
	return it.stmts([]ast.Stmt{init}, in)
}

func (it *interp) call(call *ast.CallExpr, in []*Path) []*Path {
	cls := it.fl.m.Classify(it.fl.info, call)
	if cls.Kind == CallForbidden && cls.Label == "panic" {
		return nil
	}
	var out []*Path
	for _, p := range in {
		if cls.Kind == CallForbidden {
			for _, a := range call.Args {
				it.fl.Forget(a, p) // copy, clear, and delete write through their operand
			}
		}
		out = append(out, it.fl.Call(nil, call, p)...)
	}
	return out
}

func (it *interp) declare(x *ast.DeclStmt, in []*Path) []*Path {
	gd, ok := x.Decl.(*ast.GenDecl)
	if !ok || gd.Tok != token.VAR {
		return in
	}
	for _, spec := range gd.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		var out []*Path
		for _, p := range in {
			if len(vs.Values) == 0 {
				it.fl.Declare(vs.Names, p)
				out = append(out, p)
				continue
			}
			out = append(out, it.fl.Assign(exprsOf(vs.Names), vs.Values, token.DEFINE, p)...)
		}
		in = out
	}
	return in
}

func exprsOf(names []*ast.Ident) []ast.Expr {
	out := make([]ast.Expr, 0, len(names))
	for _, id := range names {
		out = append(out, id)
	}
	return out
}

func (it *interp) ret(x *ast.ReturnStmt, p *Path) {
	for _, h := range it.fl.handoffs(x.Results, p) {
		it.exit(h)
	}
}

// exit records one way out of the function.
func (it *interp) exit(h handoff) {
	e := it.fl.exit(h)
	key := e.Key()
	if i, ok := it.seen[key]; ok {
		// Paths returning the same values agree only on what all of them established.
		it.exits[i].inputs = commonLimits(it.exits[i].inputs, e.inputs)
		return
	}
	it.seen[key] = len(it.exits)
	it.exits = append(it.exits, e)
}

// exit describes a return to a caller.
func (fl *Flow) exit(h handoff) Exit {
	failed := fl.failed(h)
	if sig, ok := fl.f.Obj.Type().(*types.Signature); ok {
		for i, v := range h.vals {
			if i < sig.Results().Len() {
				h.vals[i] = interfaceNil(v, sig.Results().At(i).Type())
			}
		}
	}
	return Exit{Results: h.vals, Failed: failed, stored: h.t.stored, written: fl.m.written(h), examined: h.t.examined, inputs: h.t.inputs}
}

// Clauses splits the body of a switch into its case clauses and its default.
func Clauses(body *ast.BlockStmt) (list []*ast.CaseClause, dflt *ast.CaseClause) {
	for _, raw := range body.List {
		if cc, ok := raw.(*ast.CaseClause); ok {
			if cc.List == nil {
				dflt = cc
			} else {
				list = append(list, cc)
			}
		}
	}
	return list, dflt
}

// CoversEnum reports whether the clauses name every constant of the tag's enum. Enum values
// outside the declared constants are not modelled.
func (fl *Flow) CoversEnum(x *ast.SwitchStmt) bool {
	if x.Tag == nil {
		return false
	}
	enum := fl.m.EnumOf(fl.typeOf(x.Tag))
	if enum == nil || len(enum.Members) == 0 {
		return false
	}
	covered := make(map[string]bool)
	list, _ := Clauses(x.Body)
	for _, cc := range list {
		for _, e := range cc.List {
			if v, ok := fl.exact(e); ok {
				covered[v] = true
			}
		}
	}
	return !slices.ContainsFunc(enum.Members, func(c *types.Const) bool { return !covered[c.Val().ExactString()] })
}

// CoversSum reports whether the clauses name every variant of the subject's sealed sum.
func (fl *Flow) CoversSum(subject ast.Expr, body *ast.BlockStmt) bool {
	sum := fl.m.SumOf(fl.typeOf(subject))
	if sum == nil {
		return false
	}
	var named []types.Type
	list, _ := Clauses(body)
	for _, cc := range list {
		for _, e := range cc.List {
			named = append(named, fl.typeOf(e))
		}
	}
	return !slices.ContainsFunc(sum.Variants, func(v *types.TypeName) bool {
		return !slices.ContainsFunc(named, func(t types.Type) bool { return types.Identical(t, v.Type()) })
	})
}

func (it *interp) switches(x *ast.SwitchStmt, in []*Path) []*Path {
	list, dflt := Clauses(x.Body)
	return it.choose(list, dflt, in, func(cc *ast.CaseClause) *Prop { return it.fl.Clause(x.Tag, cc) }, nil, func(p *Path) bool {
		if !it.fl.CoversEnum(x) {
			return true
		}
		// Only a value known to lie outside the enum passes an exhaustive switch.
		_, known := p.states.settled(it.fl.Eval(x.Tag, p))
		return known
	})
}

func (it *interp) typeSwitch(x *ast.TypeSwitchStmt, in []*Path) []*Path {
	subject, _ := TypeSwitchSubject(x)
	if subject == nil {
		it.lost = true
		return nil
	}
	list, dflt := Clauses(x.Body)
	return it.choose(list, dflt, in, func(cc *ast.CaseClause) *Prop { return it.fl.TypeClause(subject, cc) }, subject, func(*Path) bool {
		return !it.fl.CoversSum(subject, x.Body)
	})
}

// choose runs the clauses of a switch. subject is the operand of a type switch; passes tells
// whether a path that matched no clause continues after a switch without a default.
func (it *interp) choose(list []*ast.CaseClause, dflt *ast.CaseClause, in []*Path, match func(*ast.CaseClause) *Prop, subject ast.Expr, passes func(*Path) bool) []*Path {
	outer := it.breaks
	it.breaks = nil
	body := func(cc *ast.CaseClause, paths []*Path) []*Path {
		for _, p := range paths {
			if subject != nil {
				it.fl.EnterClause(subject, cc, p)
			}
		}
		return it.block(cc.Body, paths)
	}
	var out, taken []*Path
	for _, cc := range list {
		taken, in = it.split(match(cc), in)
		out = append(out, body(cc, taken)...)
	}
	if dflt != nil {
		out = append(out, body(dflt, in)...)
	} else {
		for _, p := range in {
			if passes(p) {
				out = append(out, p)
			}
		}
	}
	out = append(out, it.breaks...)
	it.breaks = outer
	return out
}

// loop iterates a for or range statement from one entry path to a fixpoint. It returns the paths
// at the loop head and the paths that leave the loop. Guards about variables that the loop changes
// are dropped on entry, so the remaining ones hold in every iteration.
func (it *interp) loop(st ast.Stmt, entry *Path) (heads, out []*Path) {
	fl := it.fl
	var cond *Prop
	var post ast.Stmt
	var body *ast.BlockStmt
	var vars []ast.Expr
	switch x := st.(type) {
	case *ast.ForStmt:
		body, post = x.Body, x.Post
		if x.Cond != nil {
			cond = fl.Guard(x.Cond)
		}
	case *ast.RangeStmt:
		body = x.Body
		for _, v := range []ast.Expr{x.Key, x.Value} {
			if v != nil {
				vars = append(vars, v)
			}
		}
	}
	_, ranged := st.(*ast.RangeStmt)
	moved := mutated(fl.info, st)
	for _, o := range moved {
		entry.forget(o)
	}
	base := entry.Clone()

	seen := make(map[string]bool)
	frontier := []*Path{entry}
	for round := 0; len(frontier) > 0 && !it.lost; round++ {
		var next []*Path
		for _, p := range frontier {
			id := p.states.key(fl.m)
			if seen[id] {
				continue
			}
			seen[id] = true
			heads = append(heads, p.Clone())
			enter := []*Path{p}
			switch {
			case ranged:
				out = append(out, p.Clone())
				fl.bind(vars, make([]*Abs, len(vars)), p)
			case cond != nil:
				var leave []*Path
				enter, leave = it.split(cond, enter)
				out = append(out, leave...)
			}
			breaks, nexts := it.breaks, it.nexts
			it.breaks, it.nexts = nil, nil
			ends := it.block(body.List, enter)
			ends = append(ends, it.leave(it.nexts, body.List...)...)
			out = append(out, it.leave(it.breaks, body.List...)...)
			it.breaks, it.nexts = breaks, nexts
			if post != nil {
				ends = it.stmts([]ast.Stmt{post}, ends)
			}
			for _, end := range ends {
				again := base.Clone()
				again.states = end.states
				again.states.inputs = maps.Clone(base.states.inputs)
				if round >= maxRounds {
					for _, o := range moved {
						delete(again.states.vars, o)
					}
				}
				next = append(next, again)
			}
		}
		frontier = it.merge(next)
	}
	return heads, out
}

// EnterLoop moves the path to the start of an arbitrary iteration of a for or range statement
// whose initializer has already run. It returns the variables that iterations change.
func (fl *Flow) EnterLoop(st ast.Stmt, p *Path) []types.Object {
	if sig, ok := fl.f.Obj.Type().(*types.Signature); ok && p.states != nil {
		it := &interp{fl: fl, sig: sig, seen: make(map[string]int)}
		heads, _ := it.loop(st, p.Clone())
		if !it.lost {
			head := heads[0]
			for _, h := range heads[1:] {
				head.join(h)
			}
			head.states.examined = p.states.examined
			*p = *head
			return mutated(fl.info, st)
		}
		p.states.stored.Unknown = true
	}
	return fl.Havoc(st, p)
}
