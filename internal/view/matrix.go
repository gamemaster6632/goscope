package view

import (
	"go/ast"
	"go/token"
	"go/types"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/local/goscope/internal/kernel"
)

// Cell values that are not state names.
const (
	cellUnhandled = "UNHANDLED"
	cellReject    = "reject"
	cellSame      = "same"
)

const stateNamePattern = `(?i)(state|status|phase|stage)`

// dispatch describes how one function conditions on a state type and on a sealed event.
//
//goscope:partial
type dispatch struct {
	x        *funcCtx
	from     map[string]bool     // directive source states, by constant
	to       map[string][]string // directive targets per source state
	subject  string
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
		for _, s := range stateSubjects(x) {
			isState := named.MatchString(s.enum.Named.Obj().Name()) && x.m.OutcomeOf(s.enum.Named) == nil
			if !isState && uses[s.enum.Key] == nil {
				continue
			}
			d := use(s.enum, x)
			if d.subject == "" {
				d.subject = s.expr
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
			variant string
		}
		var columns []column
		for _, id := range u.ordered {
			d := u.funcs[id]
			d.event, d.variants = eventSubject(d.x)
			label := d.x.f.Rel + "." + d.x.f.Name
			if len(d.variants) == 0 {
				columns = append(columns, column{d: d, name: label, variant: ""})
				continue
			}
			for _, v := range d.variants {
				columns = append(columns, column{d: d, name: label + "(" + v.Name() + ")", variant: v.Pkg().Path() + "." + v.Name()})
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

func (a *analyzer) cell(enum *kernel.Enum, state *types.Const, d *dispatch, variant string) string {
	val := state.Val().ExactString()
	if d.subject == "" && variant == "" {
		if d.from[val] {
			return strings.Join(d.to[val], "|")
		}
		return cellUnhandled
	}
	v := a.newMachine(d.x)
	v.nofault = true
	v.assume = &assumption{subject: d.subject, value: val, enum: enum, event: d.event, variant: variant}
	v.run()

	decided, fell, byDefault, succeeds := false, false, false, false
	var written []string
	for _, p := range v.paths {
		decided = decided || p.decided
		fell = fell || p.fellThrough
		byDefault = byDefault || p.byDefault
		if p.errClass != "error" {
			succeeds = true
			written = union(written, p.written)
		}
	}

	out := ""
	switch {
	case fell:
		out = cellUnhandled
		if !succeeds {
			out += "(" + cellReject + ")"
		}
		return out
	case d.subject != "" && !decided && !d.from[val]:
		return cellUnhandled
	case !succeeds:
		out = cellReject
	case len(written) > 0:
		var names []string
		for _, c := range enum.Members {
			if slices.Contains(written, c.Val().ExactString()) {
				names = append(names, c.Name())
			}
		}
		out = strings.Join(names, "|")
	case d.from[val]:
		out = strings.Join(d.to[val], "|")
	default:
		out = cellSame
	}
	if byDefault {
		out += " (default)"
	}
	return out
}

type subjectUse struct {
	enum *kernel.Enum
	expr string
}

// stateSubjects finds the enum-typed expressions a function branches on, parameter-rooted first.
func stateSubjects(x *funcCtx) []subjectUse {
	if x.f.Decl.Body == nil {
		return nil
	}
	params := make(map[types.Object]bool)
	if sig, ok := x.f.Obj.Type().(*types.Signature); ok {
		if r := sig.Recv(); r != nil {
			params[r] = true
		}
		for i := range sig.Params().Len() {
			params[sig.Params().At(i)] = true
		}
	}
	var rooted, others []subjectUse
	consider := func(e ast.Expr) {
		e = ast.Unparen(e)
		tv, ok := x.info.Types[e]
		if !ok || tv.Type == nil || tv.Value != nil {
			return
		}
		enum := x.m.EnumOf(tv.Type)
		if enum == nil {
			return
		}
		root := e
		for {
			if sel, ok := root.(*ast.SelectorExpr); ok {
				root = ast.Unparen(sel.X)
				continue
			}
			break
		}
		id, ok := root.(*ast.Ident)
		if !ok {
			return
		}
		use := subjectUse{enum: enum, expr: x.src(e)}
		if params[x.info.Uses[id]] {
			rooted = append(rooted, use)
		} else {
			others = append(others, use)
		}
	}
	ast.Inspect(x.f.Decl.Body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.SwitchStmt:
			if s.Tag != nil {
				consider(s.Tag)
			}
		case *ast.BinaryExpr:
			if s.Op == token.EQL || s.Op == token.NEQ {
				consider(s.X)
				consider(s.Y)
			}
		}
		return true
	})
	return append(rooted, others...)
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
