package kernel

import (
	"go/ast"
	"go/types"
	"slices"
	"strconv"
	"strings"
)

// This file lets a client that explores paths itself follow a call into the callee and back, and
// tell which expressions denote the same value.

// Open returns the path on which f is entered when no particular state is asked about.
func (fl *Flow) Open() *Path { return fl.Track(&Subject{}, "") }

// Refuel starts a new question: the statements interpreted so far no longer count.
func (m *Module) Refuel() { m.fuel = maxFuel }

// Enter follows a call on a tracked path into the module function it names. The callee knows what
// the caller knows about the arguments. It returns nil when the call does not lead to one body.
func (fl *Flow) Enter(call *ast.CallExpr, p *Path) (*Func, *Path) {
	cls := fl.m.Classify(fl.info, call)
	f := fl.m.funcs[cls.Key]
	if f == nil || f.Decl.Body == nil || p.states == nil {
		return nil, nil
	}
	return f, fl.m.Flow(f).entry(fl.arguments(call, cls, p), p.states)
}

// Leave lists the ways in which a path that ends by returning the given expressions gets back to
// the caller. Continue with Return on the caller's path.
func (fl *Flow) Leave(results []ast.Expr, p *Path) []Exit {
	if p.states == nil {
		return []Exit{{Failed: Undecided}}
	}
	var out []Exit
	for _, h := range fl.handoffs(results, p) {
		out = append(out, fl.exit(h))
	}
	return out
}

// Meet keeps what the guards on the way to both exits established about the inputs.
func (e *Exit) Meet(o Exit) { e.inputs = commonLimits(e.inputs, o.inputs) }

// Origin says where a value comes from: it is an exact constant, or an input that nothing has
// changed since. On one path, expressions with equal keys are equal.
//
//goscope:partial
type Origin struct {
	Key    string
	Input  *types.Var // the input the value was read from, if any
	Fields string     // the fields crossed on the way
}

// Origin returns the origin of an expression on a tracked path, if it has a single one.
func (fl *Flow) Origin(e ast.Expr, p *Path) (Origin, bool) {
	if p.states == nil {
		return Origin{}, false
	}
	v := fl.Eval(e, p)
	if !v.single() {
		return Origin{}, false
	}
	out := Origin{Key: v.id}
	if a := v.alts[0]; a.src.kind == srcInput && len(a.over) == 0 {
		number, fields, nested := strings.Cut(a.src.val, ".")
		if n, err := strconv.Atoi(number); err == nil && n <= len(fl.m.locals) {
			out.Input, _ = fl.m.locals[n-1].(*types.Var)
		}
		if nested {
			out.Fields = "." + fields
		}
	}
	return out, true
}

// single reports whether the abstract value stands for one value.
func (a *Abs) single() bool {
	if a == nil || len(a.alts) != 1 {
		return false
	}
	switch a.alts[0].src.kind {
	case srcUnknown, srcForeign, srcNonNil:
		return false
	case srcConst, srcInput, srcZero, srcNil:
	}
	for _, w := range a.alts[0].over {
		if !w.single() {
			return false
		}
	}
	return true
}

// Evident judges a proposition by the values computed on the path alone, leaving out what the path
// has assumed about the inputs.
func (fl *Flow) Evident(g *Prop, p *Path, known Known) Truth {
	if p.states == nil {
		return Undecided
	}
	q := fl.NewPath()
	q.states = p.states.clone()
	q.states.inputs = make(map[string]limit)
	return fl.Decide(g, q, known)
}

// Volatile reports whether the variable may change without being named by an assignment.
func (fl *Flow) Volatile(o types.Object) bool { return fl.wild[o] }

// Steady reports whether evaluating a call to a pure function again, with equal arguments, gives an
// equal result.
func (fl *Flow) Steady(call *ast.CallExpr) bool {
	switch cls := fl.m.Classify(fl.info, call); cls.Kind {
	case CallConversion, CallBuiltin:
		return true
	case CallLeaf:
		return cls.Key == "" || fl.m.deterministic(cls.Key)
	case CallFallibleLeaf, CallPort, CallLogic, CallForbidden, CallDynamic, CallUnknown:
	}
	return false
}

// Handed is a state among the results of a function: the constants it may be, Unchanged when it is
// an input of the function whose value is not known, and Unknown. Received lists the states of the
// same type that the function is known to have been given. Results that come back together share
// the same Way.
//
//goscope:partial
type Handed struct {
	States
	Enum     *Enum
	Received []string
	Way      int
}

// Hands lists the states of the wanted types among the operands of a return or a call, for every way
// in which they may come out. Received is only known on the path of a function entered with Open.
func (fl *Flow) Hands(results []ast.Expr, p *Path, wanted func(*Enum) bool) []Handed {
	if p.states == nil {
		return nil
	}
	received := make(map[*Enum][]string)
	for _, v := range fl.inputs() {
		fl.m.enumSpots(v.Type(), nil, wanted, func(path []*types.Var, enum *Enum) {
			if l := p.states.inputs[fl.m.location(v, path)]; l.is != "" {
				received[enum] = append(received[enum], l.is)
			}
		})
	}
	var out []Handed
	for way, h := range fl.handoffs(results, p) {
		for i, typ := range h.typs {
			fl.m.enumSpots(typ, nil, wanted, func(path []*types.Var, enum *Enum) {
				one := Handed{Enum: enum, Received: received[enum], Way: way}
				v := h.vals[i].read(path)
				if v == nil {
					one.Unknown = true
					out = append(out, one)
					return
				}
				for _, a := range v.alts {
					if val, ok := h.t.exact(a); ok {
						one.write(val)
						continue
					}
					one.Unchanged = one.Unchanged || a.src.kind == srcInput
					one.Unknown = one.Unknown || a.src.kind != srcInput
				}
				out = append(out, one)
			})
		}
	}
	return out
}

// enumSpots visits where a value of type t holds an enum by value.
func (m *Module) enumSpots(t types.Type, path []*types.Var, wanted func(*Enum) bool, visit func([]*types.Var, *Enum)) {
	if enum := m.EnumOf(t); enum != nil {
		if wanted(enum) {
			visit(path, enum)
		}
		return
	}
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return
	}
	for i := range st.NumFields() {
		m.enumSpots(st.Field(i).Type(), append(slices.Clone(path), st.Field(i)), wanted, visit)
	}
}
