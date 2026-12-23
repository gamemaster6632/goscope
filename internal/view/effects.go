package view

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"

	"github.com/local/goscope/internal/kernel"
)

// This file tells the effects of a function apart and decides which of them an undo takes back. An
// effect is a port operation together with its arguments, so two renames are two obligations. An
// undo cancels an effect only when their arguments show that it is the same one; whatever stays
// open counts as not undone.

// term identifies a value. Terms with equal keys on one path stand for equal values; nothing
// follows from different keys.
//
//goscope:partial
type term struct {
	key   string
	text  string   // for the reader, as seen from the function on view
	canon string   // the same without local names
	op    string   // how a compound value is made from its parts
	parts []*term  //
	loops []string // the loops whose iterations change it
}

func (t *term) varies(loop string) bool { return slices.Contains(t.loops, loop) }

// holds reports whether the value was made from the one with the given key.
func (t *term) holds(key string) bool {
	return t.key == key || slices.ContainsFunc(t.parts, func(p *term) bool { return p.holds(key) })
}

// compound makes the term of a value computed from others; show renders it from their texts.
func compound(op string, show func([]string) string, parts ...*term) *term {
	t := &term{op: op, parts: parts}
	keys, texts, canon := make([]string, 0, len(parts)), make([]string, 0, len(parts)), make([]string, 0, len(parts))
	for _, p := range parts {
		keys, texts, canon = append(keys, p.key), append(texts, p.text), append(canon, p.canon)
		t.loops = union(t.loops, p.loops)
	}
	t.key = op + "(" + strings.Join(keys, ",") + ")"
	t.text, t.canon = show(texts), show(canon)
	return t
}

const opElement = "[]"

func element(of, at *term) *term {
	return compound(opElement, func(p []string) string { return p[0] + "[" + p[1] + "]" }, of, at)
}

// visit numbers the values an expression produces on one path.
func (v *machine) visit(pos token.Pos, s *pstate) string {
	s.visits[pos]++
	return strconv.Itoa(int(pos)) + "#" + strconv.Itoa(s.visits[pos])
}

// opaque is a value that equals no other one.
func (v *machine) opaque(e ast.Expr, s *pstate) *term {
	return &term{key: "?" + v.visit(e.Pos(), s), text: v.x.src(e), canon: v.x.canon.String(e), loops: s.within()}
}

func (v *machine) terms(list []ast.Expr, s *pstate) []*term {
	out := make([]*term, 0, len(list))
	for _, e := range list {
		out = append(out, v.term(e, s))
	}
	return out
}

func (v *machine) term(e ast.Expr, s *pstate) *term {
	e = ast.Unparen(e)
	if o, ok := v.x.flow.Origin(e, s.path); ok {
		if o.Input != nil {
			return &term{key: o.Key, text: o.Input.Name() + o.Fields, canon: v.root.nameOf(o.Input) + o.Fields}
		}
		return &term{key: o.Key, text: v.x.src(e), canon: v.x.canon.String(e)}
	}
	switch x := e.(type) {
	case *ast.Ident:
		obj := v.x.info.ObjectOf(x)
		if obj == nil || v.x.flow.Volatile(obj) {
			break
		}
		t := s.terms[obj]
		if t == nil {
			t = v.opaque(x, s)
			s.terms[obj] = t
		}
		return t
	case *ast.SelectorExpr:
		if sel := v.x.info.Selections[x]; sel != nil && sel.Kind() == types.FieldVal && !sel.Indirect() {
			name := "." + x.Sel.Name
			return compound(name, func(p []string) string { return p[0] + name }, v.term(x.X, s))
		}
	case *ast.IndexExpr:
		return element(v.term(x.X, s), v.term(x.Index, s))
	case *ast.UnaryExpr:
		if x.Op != token.AND && x.Op != token.ARROW {
			return compound(x.Op.String(), func(p []string) string { return x.Op.String() + p[0] }, v.term(x.X, s))
		}
	case *ast.BinaryExpr:
		return compound(x.Op.String(), func(p []string) string { return p[0] + " " + x.Op.String() + " " + p[1] }, v.term(x.X, s), v.term(x.Y, s))
	case *ast.CallExpr:
		if v.x.flow.Steady(x) {
			cls := v.x.m.Classify(v.x.info, x)
			args := x.Args
			if cls.Recv != nil {
				args = append([]ast.Expr{cls.Recv}, args...)
			}
			name := v.x.src(x.Fun)
			return compound(v.x.canon.String(x.Fun), func(p []string) string { return name + "(" + strings.Join(p, ", ") + ")" }, v.terms(args, s)...)
		}
	}
	return v.opaque(e, s)
}

// effect is one committed operation. It is never changed in place.
//
//goscope:partial
type effect struct {
	label  string
	site   *opSite
	sig    *types.Signature
	args   []*term // nil when no undo could tell it from another one
	result string  // prefix of the keys of the values it returned
	prior  string  // the loop whose earlier iterations committed it
	stores string  // the state it was given to store, when that is certain
}

const priorSuffix = " (prior iterations)"

func (e *effect) name() string {
	if e.prior != "" {
		return e.label + priorSuffix
	}
	return e.label
}

func (e *effect) key() string {
	keys := make([]string, 0, len(e.args))
	for _, a := range e.args {
		keys = append(keys, a.key)
	}
	return e.label + "(" + strings.Join(keys, ",") + ")" + e.result + "@" + e.prior + "=" + e.stores
}

// detail names the effect together with its arguments; pick selects a rendering of a term.
func (e *effect) detail(pick func(*term) string) string {
	args := make([]string, 0, len(e.args))
	for _, a := range e.args {
		args = append(args, pick(a))
	}
	out := e.label + "(" + strings.Join(args, ", ") + ")"
	if e.prior != "" {
		out += priorSuffix
	}
	return out
}

func names(list []*effect) []string {
	var out []string
	for _, e := range list {
		out = append(out, e.name())
	}
	return union(nil, out)
}

func without(list, gone []*effect) []*effect {
	var out []*effect
	for _, e := range list {
		if !slices.Contains(gone, e) {
			out = append(out, e)
		}
	}
	return out
}

// undoing is a compensation that has run. One that only some executions of a callee perform is
// marked, because the caller cannot see when.
type undoing struct {
	label string
	maybe bool
}

func (u undoing) String() string {
	if u.maybe {
		return u.label + "?"
	}
	return u.label
}

// sweep is a loop being executed. One arbitrary iteration stands for all of them.
//
//goscope:partial
type sweep struct {
	id      string
	held    []*effect // committed before the loop began
	commits []*effect // left behind by its earlier iterations
}

// settle leaves the loop. What the last iteration did is no longer different from what the earlier
// ones did, except after a failure, whose place in the loop matters.
func (sw *sweep) settle(s *pstate) {
	if s.fault != nil {
		return
	}
	s.committed = slices.DeleteFunc(slices.Clone(s.committed), func(e *effect) bool {
		return !slices.Contains(sw.held, e) && !slices.Contains(sw.commits, e) && slices.ContainsFunc(sw.commits, func(c *effect) bool {
			return c.label == e.label && (c.site == e.site || c.args == nil) && slices.Contains(s.committed, c)
		})
	})
}

// within lists the loops being executed.
func (s *pstate) within() []string {
	out := make([]string, 0, len(s.loops))
	for _, sw := range s.loops {
		out = append(out, sw.id)
	}
	return out
}

// over returns the loop being executed that can take back the effect once per iteration: it began
// after the effect, and it does not commit the same operation itself. A loop that commits a step
// and reverts it again never reaches the steps of its earlier iterations.
func (s *pstate) over(e *effect) *sweep {
	for _, sw := range slices.Backward(s.loops) {
		if slices.Contains(sw.held, e) && !slices.ContainsFunc(sw.commits, func(c *effect) bool { return c.label == e.label }) {
			return sw
		}
	}
	return nil
}

// compensate cancels the committed effects that an undo call takes back.
func (v *machine) compensate(site *opSite, sig *types.Signature, s *pstate) {
	targets := v.a.pairing[site.label]
	var candidates []*effect
	for _, e := range s.committed {
		// Only a loop can reverse the effects of earlier iterations.
		if (slices.Contains(targets, e.label) || len(targets) == 0 && sameInterface(site.label, e.label)) && (e.prior == "" || s.over(e) != nil) {
			candidates = append(candidates, e)
		}
	}
	if len(candidates) == 0 {
		return
	}
	args := v.terms(site.call.Args, s)
	linked := slices.ContainsFunc(candidates, func(e *effect) bool { return e.prior == "" && e.returned(args) })
	var hit, open []*effect
	for _, e := range candidates {
		if linked {
			if e.prior == "" && e.returned(args) {
				hit = append(hit, e)
			}
			continue
		}
		switch reverses(sig, args, e, s.over(e)) {
		case kernel.Yes:
			hit = append(hit, e)
		case kernel.Undecided:
			open = append(open, e)
		case kernel.No:
		}
	}
	// When the arguments of the two operations have nothing in common, only a single candidate is
	// beyond doubt. A loop may take back all that one operation did.
	one := slices.IndexFunc(open, func(e *effect) bool { return e.site != open[0].site || s.over(e) == nil }) < 0
	if len(hit) == 0 && (len(open) == 1 || one) {
		hit = open
	}
	s.committed = without(s.committed, hit)
}

func sameInterface(a, b string) bool {
	i, j := strings.LastIndexByte(a, '.'), strings.LastIndexByte(b, '.')
	return i >= 0 && j >= 0 && a[:i] == b[:j]
}

// returned reports whether one of the values came out of the operation.
func (e *effect) returned(args []*term) bool {
	return e.result != "" && slices.ContainsFunc(args, func(a *term) bool { return a.from(e.result + ".") })
}

func (t *term) from(prefix string) bool {
	return strings.HasPrefix(t.key, prefix) || slices.ContainsFunc(t.parts, func(p *term) bool { return p.from(prefix) })
}

// reverses judges whether an undo with the given arguments takes back the effect. sw is the loop
// that runs over the effect, if any. The answer is open when no argument can be compared.
func reverses(sig *types.Signature, args []*term, e *effect, sw *sweep) kernel.Truth {
	pairs := comparable(sig, e.sig)
	compared := false
	for _, p := range pairs {
		if p[0] >= len(args) || p[1] >= len(e.args) {
			continue
		}
		compared = true
		u, f := args[p[0]], e.args[p[1]]
		switch {
		case sw != nil && u.varies(sw.id):
			if !u.covers(f, sw.id) {
				return kernel.No
			}
		case e.prior != "" && len(f.loops) > 0, u.key != f.key:
			return kernel.No
		}
	}
	if !compared {
		return kernel.Undecided
	}
	return kernel.Yes
}

// covers reports whether a value that changes with each iteration of the given loop can take on the
// other one: both pick from the same place, or from a collection made of such values.
func (t *term) covers(o *term, loop string) bool {
	switch {
	case t.key == o.key:
		return true
	case !t.varies(loop):
		return false
	case t.op == opElement && t.parts[0].holds(o.key):
		return true
	case t.op != "" && t.op == o.op && len(t.parts) == len(o.parts):
		for i, p := range t.parts {
			if !p.covers(o.parts[i], loop) {
				return false
			}
		}
	}
	return true
}

// comparable pairs the parameters of an undo with those of the operation it reverses: the ones of
// the same name and type or, failing that, by position when the undo takes the first parameters of
// the operation.
func comparable(undo, forward *types.Signature) [][2]int {
	if undo == nil || forward == nil {
		return nil
	}
	a, b := undo.Params(), forward.Params()
	var named, placed [][2]int
	for i := range a.Len() {
		for j := range b.Len() {
			if name := a.At(i).Name(); name != "" && name != "_" && name == b.At(j).Name() && types.Identical(a.At(i).Type(), b.At(j).Type()) {
				named = append(named, [2]int{i, j})
			}
		}
	}
	for i := range min(a.Len(), b.Len()) {
		if types.Identical(a.At(i).Type(), b.At(i).Type()) {
			placed = append(placed, [2]int{i, i})
		}
	}
	switch {
	case len(named) == a.Len():
		return named
	case len(placed) == a.Len():
		return placed
	}
	return named
}
