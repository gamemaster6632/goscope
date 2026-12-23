package view

import (
	"go/ast"
	"go/types"
	"regexp"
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
	named := regexp.MustCompile(stateNamePattern)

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
			isState := named.MatchString(enum.Named.Obj().Name()) && x.m.OutcomeOf(enum.Named) == nil
			if isState || uses[enum.Key] != nil {
				use(enum, x)
			}
		}
	}

	keys := make([]string, 0, len(uses))
	for k := range uses {
		keys = append(keys, k)
	}
	sort.Strings(keys)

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

// cell says what the function does when it is entered in one state, as derived from the states its
// paths hand on, whoever computes them. A transition directive only adds what the code leaves open;
// it never replaces what the code does.
func (a *analyzer) cell(enum *kernel.Enum, state *types.Const, d *dispatch, variant *types.TypeName) string {
	val := state.Val().ExactString()
	v := a.newMachine(d.x)
	v.assume = &assumption{entry: d.x.flow.Track(d.x.flow.Subject(enum), val), event: d.event, variant: variant}
	v.run()

	handled, fell, byDefault, accepted := d.from[val], false, false, false
	var moves kernel.States
	for _, p := range v.paths {
		handled = handled || p.path.Examined()
		fell = fell || p.fellThrough
		byDefault = byDefault || p.byDefault
		if p.errClass == "error" {
			moves.Merge(p.path.Stored()) // a rejection does not undo what was stored before it
			continue
		}
		accepted = true
		moves.Merge(p.written)
	}

	var next []string
	for _, c := range enum.Members {
		if slices.Contains(moves.Writes, c.Val().ExactString()) {
			next = append(next, c.Name())
		}
	}
	if len(next) < len(moves.Writes) || moves.Unknown || moves.External || v.truncated {
		next = append(next, cellUnknown)
	}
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
