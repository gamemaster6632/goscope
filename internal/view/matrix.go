package view

import (
	"go/ast"
	"go/types"
	"slices"
	"sort"
	"strings"

	"github.com/local/goscope/internal/kernel"
)

// Cell values that are not state names.
const (
	cellUnhandled = "UNHANDLED" // no guard looks at the state, or no clause takes it
	cellReject    = "reject"
	cellSame      = "same"
	cellUnknown   = "unknown" // the next state is not determined by the code
)

const stateNamePattern = `(?i)(state|status|phase|stage)`

// dispatch describes how one function conditions on a state type and on a sealed event.
//
//goscope:partial
type dispatch struct {
	x        *funcCtx
	from     map[string]bool     // directive source states, by constant
	to       map[string][]string // directive targets per source state
	event    string
	variants []*types.TypeName
}

//goscope:partial
type stateUse struct {
	enum    *kernel.Enum
	funcs   map[string]*dispatch
	ordered []string
}

func buildMatrices(a *analyzer, ctxs []*funcCtx) []StateMatrix {
	uses := make(map[string]*stateUse)
	use := func(enum *kernel.Enum, x *funcCtx) *dispatch {
		u := uses[enum.Key]
		if u == nil {
			u = &stateUse{enum: enum, funcs: make(map[string]*dispatch)}
			uses[enum.Key] = u
		}
		id := x.f.ID()
		d := u.funcs[id]
		if d == nil {
			d = &dispatch{x: x, from: make(map[string]bool), to: make(map[string][]string)}
			u.funcs[id] = d
			u.ordered = append(u.ordered, id)
		}
		return d
	}

	for _, x := range ctxs {
		resolved, _ := a.m.Transitions(x.f)
		for _, t := range resolved {
			d := use(t.Enum, x)
			var to []string
			for _, c := range t.To {
				to = append(to, c.Name())
			}
			for _, c := range t.From {
				key := c.Val().ExactString()
				d.from[key] = true
				d.to[key] = union(d.to[key], to)
			}
		}
	}
	for _, x := range ctxs {
		for _, enum := range x.flow.ComparedEnums() {
			if a.isState(enum) {
				use(enum, x)
			}
		}
	}

	keys := make([]string, 0, len(uses))
	for k := range uses {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		addRouters(uses[k], ctxs, use)
	}

	var out []StateMatrix
	for _, key := range keys {
		u := uses[key]
		m := StateMatrix{State: a.m.TypeString(u.enum.Named)}
		for _, c := range u.enum.Members {
			m.States = append(m.States, c.Name())
		}
		sort.Strings(u.ordered)
		type column struct {
			d       *dispatch
			name    string
			variant *types.TypeName
		}
		var columns []column
		for _, id := range u.ordered {
			d := u.funcs[id]
			d.event, d.variants = eventSubject(d.x)
			label := d.x.f.Rel + "." + d.x.f.Name
			if len(d.variants) == 0 {
				columns = append(columns, column{d: d, name: label, variant: nil})
				continue
			}
			for _, v := range d.variants {
				columns = append(columns, column{d: d, name: label + "(" + v.Name() + ")", variant: v})
			}
		}
		for _, c := range columns {
			m.Events = append(m.Events, c.name)
		}
		for _, state := range u.enum.Members {
			row := make([]string, 0, len(columns))
			for _, c := range columns {
				row = append(row, a.cell(u.enum, state, c.d, c.variant))
			}
			m.Cells = append(m.Cells, row)
		}
		out = append(out, m)
	}
	return out
}

// addRouters adds the functions that branch on a sealed event and leave the state to functions that
// have a column already: they show which event may arrive in which state. Routers can be nested.
func addRouters(u *stateUse, ctxs []*funcCtx, use func(*kernel.Enum, *funcCtx) *dispatch) {
	for grown := true; grown; {
		grown = false
		for _, x := range ctxs {
			if u.funcs[x.f.ID()] != nil || x.flow.Subject(u.enum).Root == nil {
				continue
			}
			if _, variants := eventSubject(x); len(variants) == 0 {
				continue
			}
			for _, site := range x.order {
				callee := x.m.Func(site.cls.Key)
				if site.cls.Kind == kernel.CallLogic && callee != nil && u.funcs[callee.ID()] != nil {
					use(u.enum, x)
					grown = true
					break
				}
			}
		}
	}
}

// cell says what the function does when it is entered in one state, as derived from the states its
// paths hand on, whoever computes them. A transition directive only adds what the code leaves open;
// it never replaces what the code does. The states that are only stored on the way to the one the
// function hands back follow as "via".
func (a *analyzer) cell(enum *kernel.Enum, state *types.Const, d *dispatch, variant *types.TypeName) string {
	val := state.Val().ExactString()
	v := a.newMachine(d.x)
	v.assume = &assumption{entry: d.x.flow.Track(d.x.flow.Subject(enum), val), event: d.event, variant: variant}
	v.run()

	handled, fell, byDefault, accepted := d.from[val], false, false, false
	var moves, via kernel.States
	for _, p := range v.paths {
		handled = handled || p.path.Examined()
		fell = fell || p.fellThrough
		byDefault = byDefault || p.byDefault
		if p.errClass == "error" {
			via.Merge(p.path.Stored()) // a rejection does not undo what was stored before it
			continue
		}
		accepted = true
		moves.Merge(p.landing.States)
		via.Merge(p.landing.Via)
	}
	if !accepted {
		moves, via = via, kernel.States{}
	}

	named := func(s kernel.States) []string {
		var out []string
		for _, c := range enum.Members {
			if slices.Contains(s.Writes, c.Val().ExactString()) {
				out = append(out, c.Name())
			}
		}
		if len(out) < len(s.Writes) || s.Unknown || s.External {
			out = append(out, cellUnknown)
		}
		return out
	}
	next := named(moves)
	if v.truncated && !slices.Contains(next, cellUnknown) {
		next = append(next, cellUnknown)
	}
	passed := slices.DeleteFunc(named(via), func(name string) bool { return slices.Contains(next, name) })
	if moves.Unchanged {
		next = append(next, cellSame)
	}
	out, declared := strings.Join(next, "|"), strings.Join(d.to[val], "|")
	switch {
	case !accepted && out == "":
		out = cellReject
	case !accepted:
		out = cellReject + "(" + out + ")"
	case out == "" && declared != "":
		out = declared + " (declared)"
	case out == "":
		out = cellSame
	case declared != "" && len(moves.Writes) == 0:
		out += " (declared " + declared + ")"
	}
	if len(passed) > 0 {
		out += " (via " + strings.Join(passed, "|") + ")"
	}
	switch {
	case (fell || !handled) && out == cellSame:
		return cellUnhandled
	case fell || !handled:
		return cellUnhandled + "(" + out + ")"
	case byDefault:
		out += " (default)"
	}
	return out
}

// eventSubject returns the first type switch over a sealed sum and that sum's variants.
func eventSubject(x *funcCtx) (string, []*types.TypeName) {
	expr := ""
	var variants []*types.TypeName
	if x.f.Decl.Body == nil {
		return expr, variants
	}
	ast.Inspect(x.f.Decl.Body, func(n ast.Node) bool {
		sw, ok := n.(*ast.TypeSwitchStmt)
		if !ok || expr != "" {
			return true
		}
		subject, _ := kernel.TypeSwitchSubject(sw)
		if subject == nil {
			return true
		}
		if tv, ok := x.info.Types[subject]; ok {
			if sum := x.m.SumOf(tv.Type); sum != nil {
				expr, variants = x.src(subject), sum.Variants
			}
		}
		return true
	})
	return expr, variants
}
