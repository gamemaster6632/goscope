package kernel

import (
	"go/ast"
	"go/token"
	"go/types"
	"math/big"
	"slices"
	"sort"
	"strings"
)

// This file is the abstract domain of the state analysis. A value is a finite set of alternatives;
// each says where the value came from and which fields were overwritten since. That is enough to
// tell a state that was written (ExactSet) from one handed on untouched (Unchanged) and from one
// that cannot be determined (Unknown).

type sourceKind int

const (
	srcUnknown sourceKind = iota // nothing is known
	srcConst                     // an exact constant
	srcInput                     // the value a location had when the function received it
	srcForeign                   // the result of an operation
	srcZero                      // the zero value of a composite type
	srcNil
	srcNonNil
)

const nilValue = "nil" // no exact constant is spelled like this

type source struct {
	kind sourceKind
	val  string // the constant, or the location of the input
}

//goscope:partial
type alt struct {
	src  source
	over map[string]*Abs // fields written since; a nil entry can be anything
	id   string
}

// Abs abstracts the values an expression may take. A nil *Abs stands for any value.
//
//goscope:partial
type Abs struct {
	alts []*alt // sorted by id, never empty
	id   string
}

// maxAlternatives bounds one abstract value; beyond it the value could be anything.
const maxAlternatives = 32

func (a *Abs) key() string {
	if a == nil {
		return "?"
	}
	return a.id
}

func newAlt(src source, over map[string]*Abs) *alt {
	id := string(rune('a'+int(src.kind))) + src.val
	if len(over) > 0 {
		names := make([]string, 0, len(over))
		for name := range over {
			names = append(names, name)
		}
		sort.Strings(names)
		var b strings.Builder
		b.WriteString(id + "{")
		for _, name := range names {
			b.WriteString(name + "=" + over[name].key() + ";")
		}
		b.WriteString("}")
		id = b.String()
	}
	return &alt{src: src, over: over, id: id}
}

func newAbs(alts ...*alt) *Abs {
	seen := make(map[string]bool, len(alts))
	kept := make([]*alt, 0, len(alts))
	for _, a := range alts {
		if a.src.kind == srcUnknown && len(a.over) == 0 {
			return nil
		}
		if !seen[a.id] {
			seen[a.id] = true
			kept = append(kept, a)
		}
	}
	if len(kept) == 0 || len(kept) > maxAlternatives {
		return nil
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].id < kept[j].id })
	ids := make([]string, 0, len(kept))
	for _, a := range kept {
		ids = append(ids, a.id)
	}
	return &Abs{alts: kept, id: strings.Join(ids, "|")}
}

func from(kind sourceKind, val string) *Abs {
	return newAbs(newAlt(source{kind: kind, val: val}, nil))
}

// joinAbs is the least upper bound.
func joinAbs(a, b *Abs) *Abs {
	if a == nil || b == nil {
		return nil
	}
	return newAbs(append(slices.Clone(a.alts), b.alts...)...)
}

func zeroOf(t types.Type) *Abs {
	if _, generic := types.Unalias(t).(*types.TypeParam); generic {
		return nil
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		switch {
		case u.Info()&types.IsBoolean != 0:
			return from(srcConst, "false")
		case u.Info()&types.IsString != 0:
			return from(srcConst, `""`)
		case u.Info()&(types.IsInteger|types.IsFloat) != 0:
			return from(srcConst, "0")
		}
		return nil
	case *types.Struct:
		return from(srcZero, "")
	case *types.Pointer, *types.Slice, *types.Map, *types.Chan, *types.Signature, *types.Interface:
		return from(srcNil, "")
	}
	return nil
}

// field is the content of one field that nothing has overwritten.
func (s source) field(f *types.Var) *Abs {
	switch s.kind {
	case srcInput:
		return from(srcInput, s.val+"."+f.Name())
	case srcForeign:
		return from(srcForeign, "")
	case srcZero:
		return zeroOf(f.Type())
	case srcUnknown, srcConst, srcNil, srcNonNil:
	}
	return nil
}

func (a *Abs) field(f *types.Var) *Abs {
	if a == nil {
		return nil
	}
	var alts []*alt
	for _, x := range a.alts {
		v, ok := x.over[f.Name()]
		if !ok {
			v = x.src.field(f)
		}
		if v == nil {
			return nil
		}
		alts = append(alts, v.alts...)
	}
	return newAbs(alts...)
}

func (a *Abs) read(path []*types.Var) *Abs {
	for _, f := range path {
		a = a.field(f)
	}
	return a
}

// with returns the value after a write to one of its fields.
func (a *Abs) with(path []*types.Var, v *Abs) *Abs {
	if len(path) == 0 {
		return v
	}
	alts := []*alt{newAlt(source{kind: srcUnknown, val: ""}, nil)}
	if a != nil {
		alts = a.alts
	}
	out := make([]*alt, 0, len(alts))
	for _, x := range alts {
		over := make(map[string]*Abs, len(x.over)+1)
		for k, w := range x.over {
			over[k] = w
		}
		over[path[0].Name()] = newAbs(x).field(path[0]).with(path[1:], v)
		out = append(out, newAlt(x.src, over))
	}
	return newAbs(out...)
}

// States is what a path does to the tracked state, over ExactSet x Unchanged x Unknown.
//
//goscope:partial
type States struct {
	Writes    []string // exact constants the state is set to
	Unchanged bool     // the state is handed on as it was received
	Unknown   bool     // the code computes a state that cannot be determined statically
	External  bool     // the only state handed on was chosen by a port or by another input
}

func (s *States) write(val string) {
	if !slices.Contains(s.Writes, val) {
		s.Writes = append(s.Writes[:len(s.Writes):len(s.Writes)], val)
	}
}

// tracks reports whether s says anything about the tracked state itself.
func (s States) tracks() bool { return len(s.Writes) > 0 || s.Unchanged || s.Unknown }

// Merge adds the effects of another path.
func (s *States) Merge(o States) {
	for _, w := range o.Writes {
		s.write(w)
	}
	s.Unchanged = s.Unchanged || o.Unchanged
	s.Unknown = s.Unknown || o.Unknown
	s.External = s.External || o.External
}

func (s States) key() string {
	flag := func(b bool, name string) string {
		if b {
			return name
		}
		return ""
	}
	writes := slices.Clone(s.Writes)
	sort.Strings(writes)
	return strings.Join(writes, ",") + flag(s.Unchanged, "=") + flag(s.Unknown, "?") + flag(s.External, "x")
}

// Subject is the state a function inspects and moves: an enum held by an input.
//
//goscope:partial
type Subject struct {
	Enum   *Enum
	Root   *types.Var // nil when the function receives no such state
	Fields []*types.Var
	Loaded bool // Root is a local bound to the result of a call, not a parameter
}

func (m *Module) location(root types.Object, fields []*types.Var) string {
	id := m.objectID(root)
	for _, f := range fields {
		id += "." + f.Name()
	}
	return id
}

// limit is what comparisons established about an input. Inputs are values, so it never expires.
//
//goscope:partial
type limit struct {
	is  string // the exact value, or ""
	not []string
}

func (l limit) excludes(val string) bool {
	return (l.is != "" && l.is != val) || slices.Contains(l.not, val)
}

// commonLimits keeps what both sides established.
func commonLimits(a, b map[string]limit) map[string]limit {
	out := make(map[string]limit, len(a))
	for k, l := range a {
		r := b[k]
		var both limit
		if l.is == r.is {
			both.is = l.is
		}
		for _, val := range slices.Concat(l.not, r.not) {
			if l.excludes(val) && r.excludes(val) && !slices.Contains(both.not, val) {
				both.not = append(both.not, val)
			}
		}
		out[k] = both
	}
	return out
}

// tracked is the state-flow half of a path.
//
//goscope:partial
type tracked struct {
	sub      *Subject
	pin      string // location of the subject
	received bool   // a loaded subject has been bound
	vars     map[types.Object]*Abs
	inputs   map[string]limit
	stored   States // states handed to operations so far
	examined bool   // a guard compared the subject
}

func (t *tracked) clone() *tracked {
	c := *t
	c.vars = make(map[types.Object]*Abs, len(t.vars))
	for k, v := range t.vars {
		c.vars[k] = v
	}
	c.inputs = make(map[string]limit, len(t.inputs))
	for k, v := range t.inputs {
		c.inputs[k] = v
	}
	return &c
}

// context identifies everything besides the arguments that a callee's behaviour depends on.
func (t *tracked) context() string {
	keys := make([]string, 0, len(t.inputs))
	for k, l := range t.inputs {
		not := slices.Clone(l.not)
		sort.Strings(not)
		keys = append(keys, k+"="+l.is+"!"+strings.Join(not, ","))
	}
	sort.Strings(keys)
	enum := ""
	if t.sub.Enum != nil {
		enum = t.sub.Enum.Key
	}
	return enum + "@" + t.pin + "[" + strings.Join(keys, ";") + "]"
}

func (t *tracked) exact(a *alt) (string, bool) {
	if len(a.over) > 0 {
		return "", false
	}
	switch a.src.kind {
	case srcConst:
		return a.src.val, true
	case srcNil:
		return nilValue, true
	case srcInput:
		l := t.inputs[a.src.val]
		return l.is, l.is != ""
	case srcUnknown, srcForeign, srcZero, srcNonNil:
	}
	return "", false
}

// excludes reports that the alternative cannot equal the exact value.
func (t *tracked) excludes(a *alt, val string) bool {
	if v, ok := t.exact(a); ok {
		return v != val
	}
	switch a.src.kind {
	case srcInput:
		return len(a.over) == 0 && t.inputs[a.src.val].excludes(val)
	case srcZero, srcNonNil:
		return val == nilValue
	case srcUnknown, srcConst, srcForeign, srcNil:
	}
	return false
}

// settled returns the single exact value of v, if it has one.
func (t *tracked) settled(v *Abs) (string, bool) {
	if v == nil {
		return "", false
	}
	out := ""
	for i, a := range v.alts {
		val, ok := t.exact(a)
		if !ok || (i > 0 && val != out) {
			return "", false
		}
		out = val
	}
	return out, true
}

func (t *tracked) equal(a, b *alt) Truth {
	if v, ok := t.exact(a); ok {
		if w, ok := t.exact(b); ok {
			return TruthOf(v == w)
		}
		if t.excludes(b, v) {
			return No
		}
	} else if w, ok := t.exact(b); ok && t.excludes(a, w) {
		return No
	}
	return Undecided
}

// forEachPair folds a judgement over every combination of alternatives.
func forEachPair(x, y *Abs, judge func(a, b *alt) Truth) Truth {
	if x == nil || y == nil {
		return Undecided
	}
	out := Undecided
	for i, a := range x.alts {
		for j, b := range y.alts {
			switch t := judge(a, b); {
			case t == Undecided:
				return Undecided
			case i+j > 0 && t != out:
				return Undecided
			default:
				out = t
			}
		}
	}
	return out
}

// subject reports whether v may be the tracked state exactly as it was received.
func (t *tracked) subject(v *Abs) bool {
	return v != nil && slices.ContainsFunc(v.alts, func(a *alt) bool {
		return a.src.kind == srcInput && a.src.val == t.pin && len(a.over) == 0
	})
}

// Inspects reports whether the expression may be the tracked state exactly as it was received.
func (fl *Flow) Inspects(e ast.Expr, p *Path) bool {
	return p.states != nil && p.states.subject(fl.Eval(e, p))
}

func (fl *Flow) decideTracked(a *atom, p *Path) Truth {
	t := p.states
	switch a.kind {
	case atomEqual, atomOrder:
		x, y := fl.Eval(a.x, p), fl.Eval(a.y, p)
		if t.subject(x) || t.subject(y) {
			t.examined = true
		}
		if a.kind == atomOrder {
			return forEachPair(x, y, func(l, r *alt) Truth { return t.less(l, r, a.orEqual) })
		}
		// Interface values also compare their dynamic types, so only nil is comparable here.
		if types.IsInterface(fl.typeOf(a.x)) || types.IsInterface(fl.typeOf(a.y)) {
			vx, _ := t.settled(x)
			vy, _ := t.settled(y)
			if vx != nilValue && vy != nilValue {
				return Undecided
			}
		}
		return forEachPair(x, y, t.equal)
	case atomBool:
		switch x := unparen(a.x).(type) {
		case *ast.Ident, *ast.SelectorExpr, *ast.CallExpr:
			return forEachPair(fl.Eval(x, p), from(srcConst, "true"), t.equal)
		}
	case atomType:
	}
	return Undecided
}

// less compares exact integers, which covers ordered state enums.
func (t *tracked) less(a, b *alt, orEqual bool) Truth {
	v, okV := t.exact(a)
	w, okW := t.exact(b)
	if !okV || !okW {
		return Undecided
	}
	x, okX := new(big.Int).SetString(v, 10)
	y, okY := new(big.Int).SetString(w, 10)
	if !okX || !okY {
		return Undecided
	}
	c := x.Cmp(y)
	return TruthOf(c < 0 || (orEqual && c == 0))
}

// refine narrows the operands of a guard that was just assumed.
func (fl *Flow) refine(a *atom, holds bool, p *Path) {
	switch a.kind {
	case atomEqual:
		if types.IsInterface(fl.typeOf(a.x)) || types.IsInterface(fl.typeOf(a.y)) {
			return
		}
		if v, ok := p.states.settled(fl.Eval(a.y, p)); ok {
			fl.narrow(a.x, v, holds, p)
		} else if v, ok := p.states.settled(fl.Eval(a.x, p)); ok {
			fl.narrow(a.y, v, holds, p)
		}
	case atomBool:
		fl.narrow(a.x, "true", holds, p)
	case atomOrder, atomType:
	}
}

// narrow keeps the alternatives of a variable under which e does, or does not, equal val.
func (fl *Flow) narrow(e ast.Expr, val string, holds bool, p *Path) {
	t := p.states
	root, path, ok := fl.place(e)
	if !ok || t.vars[root] == nil {
		return
	}
	possible := func(v *Abs) bool {
		return v == nil || slices.ContainsFunc(v.alts, func(a *alt) bool {
			if holds {
				return !t.excludes(a, val)
			}
			w, exact := t.exact(a)
			return !exact || w != val
		})
	}
	var kept []*alt
	for _, a := range t.vars[root].alts {
		if possible(newAbs(a).read(path)) {
			kept = append(kept, a)
		}
	}
	if len(kept) == 0 {
		return
	}
	t.vars[root] = newAbs(kept...)
	v := t.vars[root].read(path)
	if v == nil || len(v.alts) != 1 || v.alts[0].src.kind != srcInput || len(v.alts[0].over) > 0 {
		return
	}
	at := v.alts[0].src.val
	l := t.inputs[at]
	if holds {
		l.is = val
	} else if !slices.Contains(l.not, val) {
		l.not = append(l.not[:len(l.not):len(l.not)], val)
	}
	t.inputs[at] = l
}

// place resolves a variable or a field path of one.
func (fl *Flow) place(e ast.Expr) (types.Object, []*types.Var, bool) {
	switch x := unparen(e).(type) {
	case *ast.Ident:
		if v, ok := IsLocalVar(fl.info.ObjectOf(x)); ok && !fl.wild[v] {
			return v, nil, true
		}
	case *ast.SelectorExpr:
		sel := fl.info.Selections[x]
		if sel == nil || sel.Kind() != types.FieldVal || sel.Indirect() {
			return nil, nil, false
		}
		if root, path, ok := fl.place(x.X); ok {
			return root, append(path[:len(path):len(path)], crossed(sel.Recv(), sel.Index())...), true
		}
	}
	return nil, nil, false
}

// crossed lists the fields an index path visits.
func crossed(t types.Type, index []int) []*types.Var {
	var out []*types.Var
	for _, i := range index {
		if ptr, ok := t.Underlying().(*types.Pointer); ok {
			t = ptr.Elem()
		}
		st, ok := t.Underlying().(*types.Struct)
		if !ok || i >= st.NumFields() {
			return out
		}
		out = append(out, st.Field(i))
		t = st.Field(i).Type()
	}
	return out
}

// leaving classifies the states carried by values that leave the function together: the results of
// a return, or the arguments of an operation. When one of them holds the tracked carrier, only
// that carrier's state counts; otherwise every state of the enum does.
func (m *Module) leaving(t *tracked, vals []*Abs, typs []types.Type) States {
	var out States
	if t.sub.Enum == nil {
		return out // no particular state is asked about
	}
	carried, mixed := false, false
	at := func(v *Abs, path []*types.Var, explicit bool) States {
		var one States
		t.classify(v, path, explicit, &one)
		return one
	}
	// add takes the states found at several places of one value.
	add := func(found []States) {
		var moved, kept States
		for _, one := range found {
			mixed = mixed || (one.External && one.tracks())
			if len(one.Writes) > 0 || one.Unknown {
				moved.Merge(one)
			} else {
				kept.Merge(one)
			}
		}
		out.Merge(moved)
		// The record of a change also names the state it left, which is not where it went.
		if len(moved.Writes) == 0 {
			out.Merge(kept)
		}
	}
	if t.sub.Root != nil {
		for i, typ := range typs {
			var found []States
			for _, spot := range spotsOf(typ, t.sub.Root.Type()) {
				found = append(found, at(vals[i].read(spot), t.sub.Fields, len(t.sub.Fields) == 0))
			}
			carried = carried || len(found) > 0
			add(found)
		}
	}
	for i, typ := range typs {
		if carried {
			break
		}
		var found []States
		for _, spot := range spotsOf(typ, t.sub.Enum.Named) {
			found = append(found, at(vals[i], spot, len(spot) == 0))
		}
		for _, spot := range m.hidden(typ, t.sub.Enum) {
			var one States
			t.opaque(vals[i].read(spot), &one)
			found = append(found, one)
		}
		add(found)
	}
	// A state that a port chose says nothing next to the tracked one, unless either may be in the
	// same place.
	out.External = out.External && (mixed || !out.tracks())
	return out
}

// spotsOf lists where a value of type want occurs by value inside a value of type t.
func spotsOf(t, want types.Type) [][]*types.Var {
	if types.Identical(t, want) {
		return [][]*types.Var{nil}
	}
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return nil
	}
	var out [][]*types.Var
	for i := range st.NumFields() {
		for _, rest := range spotsOf(st.Field(i).Type(), want) {
			out = append(out, append([]*types.Var{st.Field(i)}, rest...))
		}
	}
	return out
}

// hidden lists the by-value fields of t behind which a state of the enum may sit out of reach of
// the analysis: in a slice, map, array, pointer, or sealed sum.
func (m *Module) hidden(t types.Type, enum *Enum) [][]*types.Var {
	if st, ok := t.Underlying().(*types.Struct); ok {
		var out [][]*types.Var
		for i := range st.NumFields() {
			for _, rest := range m.hidden(st.Field(i).Type(), enum) {
				out = append(out, append([]*types.Var{st.Field(i)}, rest...))
			}
		}
		return out
	}
	if _, basic := t.Underlying().(*types.Basic); !basic && m.reaches(t, enum, make(map[types.Type]bool)) {
		return [][]*types.Var{nil}
	}
	return nil
}

func (m *Module) reaches(t types.Type, enum *Enum, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if seen[t] {
		return false
	}
	seen[t] = true
	if m.EnumOf(t) == enum {
		return true
	}
	if sum := m.SumOf(t); sum != nil {
		return slices.ContainsFunc(sum.Variants, func(v *types.TypeName) bool { return m.reaches(v.Type(), enum, seen) })
	}
	switch u := t.Underlying().(type) {
	case *types.Struct:
		for i := range u.NumFields() {
			if m.reaches(u.Field(i).Type(), enum, seen) {
				return true
			}
		}
	case *types.Pointer:
		return m.reaches(u.Elem(), enum, seen)
	case *types.Slice:
		return m.reaches(u.Elem(), enum, seen)
	case *types.Array:
		return m.reaches(u.Elem(), enum, seen)
	case *types.Map:
		return m.reaches(u.Key(), enum, seen) || m.reaches(u.Elem(), enum, seen)
	}
	return false
}

// classify adds the state found at path inside v. A state is explicit once some write put it
// there; a carrier passed through whole keeps whatever state it came with.
func (t *tracked) classify(v *Abs, path []*types.Var, explicit bool, out *States) {
	if v == nil {
		out.Unknown = true
		return
	}
	for _, a := range v.alts {
		if len(path) > 0 {
			if w, ok := a.over[path[0].Name()]; ok {
				t.classify(w, path[1:], true, out)
			} else {
				t.classify(a.src.field(path[0]), path[1:], explicit, out)
			}
			continue
		}
		switch a.src.kind {
		case srcConst:
			out.write(a.src.val)
		case srcInput:
			val, known := t.exact(a)
			switch {
			case a.src.val == t.pin:
				out.Unchanged = true
			case !explicit:
				out.External = true
			case known:
				out.write(val)
			default:
				out.Unknown = true
			}
		case srcForeign:
			// Data that a port chose is outside the function; assigning it is not.
			out.External = out.External || !explicit
			out.Unknown = out.Unknown || explicit
		case srcUnknown, srcZero, srcNil, srcNonNil:
			out.Unknown = true
		}
	}
}

func (t *tracked) opaque(v *Abs, out *States) {
	if v == nil {
		out.Unknown = true
		return
	}
	for _, a := range v.alts {
		switch a.src.kind {
		case srcInput, srcForeign:
			out.External = out.External || len(a.over) == 0
			out.Unknown = out.Unknown || len(a.over) > 0
		case srcNil:
		case srcUnknown, srcConst, srcZero, srcNonNil:
			out.Unknown = true
		}
	}
}

// comparedStates lists, in source order, the places whose enum value the body branches on.
func (fl *Flow) comparedStates() []Subject {
	var out []Subject
	if fl.f.Decl.Body == nil {
		return nil
	}
	consider := func(e ast.Expr) {
		tv, ok := fl.info.Types[unparen(e)]
		if !ok || tv.Type == nil || tv.Value != nil {
			return
		}
		enum := fl.m.EnumOf(tv.Type)
		if enum == nil {
			return
		}
		s := Subject{Enum: enum}
		if root, path, ok := fl.place(e); ok {
			if v, isVar := root.(*types.Var); isVar {
				s.Root, s.Fields = v, path
			}
		}
		out = append(out, s)
	}
	ast.Inspect(fl.f.Decl.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SwitchStmt:
			if x.Tag != nil {
				consider(x.Tag)
			}
		case *ast.BinaryExpr:
			switch x.Op {
			case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
				consider(x.X)
				consider(x.Y)
			}
		}
		return true
	})
	return out
}

// ComparedEnums returns the enums the function branches on, in source order.
func (fl *Flow) ComparedEnums() []*Enum {
	var out []*Enum
	for _, s := range fl.comparedStates() {
		if !slices.Contains(out, s.Enum) {
			out = append(out, s.Enum)
		}
	}
	return out
}

// Subject picks the state of the given enum that the function moves. In order of preference: an
// input it branches on, a value it loads through a port and branches on, any other input holding
// such a state, and a value that another module function computed. Among equals, a carrier that
// the function also returns wins.
func (fl *Flow) Subject(enum *Enum) *Subject {
	none := &Subject{Enum: enum}
	sig, ok := fl.f.Obj.Type().(*types.Signature)
	if !ok {
		return none
	}
	inputs := fl.inputs()
	returned := func(v *types.Var) bool {
		for i := range sig.Results().Len() {
			if len(spotsOf(sig.Results().At(i).Type(), v.Type())) > 0 {
				return true
			}
		}
		return false
	}
	pick := func(from []Subject) *Subject {
		for i := range from {
			if returned(from[i].Root) {
				return &from[i]
			}
		}
		if len(from) > 0 {
			return &from[0]
		}
		return nil
	}

	loads := fl.loadedVars()
	var direct, loaded, derived, held []Subject
	for _, s := range fl.comparedStates() {
		if s.Enum != enum || s.Root == nil {
			continue
		}
		switch kind, isLoaded := loads[s.Root]; {
		case slices.Contains(inputs, s.Root):
			direct = append(direct, s)
		case isLoaded:
			s.Loaded = true
			if kind == CallPort || kind == CallDynamic || kind == CallUnknown {
				loaded = append(loaded, s)
			} else {
				derived = append(derived, s)
			}
		}
	}
	for _, v := range inputs {
		if fl.wild[v] {
			continue
		}
		for _, spot := range spotsOf(v.Type(), enum.Named) {
			held = append(held, Subject{Enum: enum, Root: v, Fields: spot})
		}
	}
	for _, from := range [][]Subject{direct, loaded, held, derived} {
		if s := pick(from); s != nil {
			return s
		}
	}
	return none
}

// loadedVars maps the locals first bound to the result of a call to the kind of that call.
func (fl *Flow) loadedVars() map[*types.Var]CallKind {
	out := make(map[*types.Var]CallKind)
	bind := func(lhs []ast.Expr, rhs ast.Expr) {
		call, ok := unparen(rhs).(*ast.CallExpr)
		if !ok {
			return
		}
		kind := fl.m.Classify(fl.info, call).Kind
		for _, l := range lhs {
			if id, ok := l.(*ast.Ident); ok {
				if v, ok := fl.info.ObjectOf(id).(*types.Var); ok {
					if _, seen := out[v]; !seen {
						out[v] = kind
					}
				}
			}
		}
	}
	ast.Inspect(fl.f.Decl.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if len(x.Rhs) == 1 {
				bind(x.Lhs, x.Rhs[0])
			}
		case *ast.ValueSpec:
			if len(x.Values) == 1 {
				lhs := make([]ast.Expr, 0, len(x.Names))
				for _, id := range x.Names {
					lhs = append(lhs, id)
				}
				bind(lhs, x.Values[0])
			}
		}
		return true
	})
	return out
}
