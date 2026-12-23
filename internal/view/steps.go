package view

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/printer"
	"go/token"
	"go/types"
	"strconv"
	"strings"

	"github.com/local/goscope/internal/kernel"
)

// opSite is one operation call, numbered in source order within its function.
type opSite struct {
	n     int
	call  *ast.CallExpr
	cls   kernel.Call
	label string
	args  string // display
	canon string // canonical call
}

// funcCtx holds the per-function facts shared by the choreography and the ledger.
//
//goscope:partial
type funcCtx struct {
	m     *kernel.Module
	f     *kernel.Func
	info  *types.Info
	flow  *kernel.Flow
	canon *kernel.Canonizer
	names map[*types.Var]string
	sites map[*ast.CallExpr]*opSite
	order []*opSite
}

func newFuncCtx(m *kernel.Module, f *kernel.Func) *funcCtx {
	x := &funcCtx{
		m:     m,
		f:     f,
		info:  f.Pkg.TypesInfo,
		flow:  m.Flow(f),
		canon: m.NewCanonizer(f.Pkg.TypesInfo),
		names: make(map[*types.Var]string),
		sites: make(map[*ast.CallExpr]*opSite),
	}
	x.canon.Local = func(v *types.Var) string { return x.nameOf(v) }
	x.nameLocals()
	if f.Decl.Body != nil {
		ast.Inspect(f.Decl.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if cls := m.Classify(x.info, call); cls.IsOp() {
				args := make([]string, 0, len(call.Args))
				for _, a := range call.Args {
					args = append(args, x.src(a))
				}
				site := &opSite{n: len(x.order) + 1, call: call, cls: cls, label: opLabel(cls), args: strings.Join(args, ", "), canon: x.canon.String(call)}
				// The label distinguishes operations that share receiver-free syntax.
				site.canon = site.label + " " + site.canon
				x.sites[call] = site
				x.order = append(x.order, site)
			}
			return true
		})
	}
	return x
}

func opLabel(cls kernel.Call) string {
	if cls.IsUnknown() {
		return kernel.UnknownPrefix + cls.Label
	}
	return cls.Label
}

// nameLocals assigns every local a name derived from how it is introduced, so canonical forms are
// invariant under renaming yet stable when unrelated bindings are inserted.
func (x *funcCtx) nameLocals() {
	used := make(map[string]int)
	name := func(obj types.Object, base string) {
		v, ok := kernel.IsLocalVar(obj)
		if !ok {
			return
		}
		if _, done := x.names[v]; done {
			return
		}
		used[base]++
		if used[base] > 1 {
			base += "#" + strconv.Itoa(used[base])
		}
		x.names[v] = base
	}
	if sig, ok := x.f.Obj.Type().(*types.Signature); ok {
		if r := sig.Recv(); r != nil {
			name(r, "$recv")
		}
		for i := range sig.Params().Len() {
			name(sig.Params().At(i), "$p"+strconv.Itoa(i))
		}
	}
	if x.f.Decl.Body == nil {
		return
	}
	def := func(e ast.Expr, base string) {
		if id, ok := e.(*ast.Ident); ok {
			if obj := x.info.Defs[id]; obj != nil {
				name(obj, base)
			}
		}
	}
	describe := func(rhs ast.Expr) string {
		out := ""
		ast.Inspect(rhs, func(n ast.Node) bool {
			if out != "" {
				return false
			}
			switch e := n.(type) {
			case *ast.CallExpr:
				out = x.m.Classify(x.info, e).Label
			case *ast.SelectorExpr:
				out = "." + e.Sel.Name
			}
			return out == ""
		})
		if out == "" {
			out = "let"
		}
		return "$" + out
	}
	ast.Inspect(x.f.Decl.Body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.AssignStmt:
			for i, l := range s.Lhs {
				switch {
				case len(s.Rhs) == len(s.Lhs):
					def(l, describe(s.Rhs[i]))
				case len(s.Rhs) == 1:
					def(l, describe(s.Rhs[0])+"."+strconv.Itoa(i))
				}
			}
		case *ast.ValueSpec:
			for i, id := range s.Names {
				if i < len(s.Values) {
					def(id, describe(s.Values[i]))
				} else {
					def(id, "$var")
				}
			}
		case *ast.RangeStmt:
			def(s.Key, "$rk")
			def(s.Value, "$rv")
		case *ast.ForStmt:
			if init, ok := s.Init.(*ast.AssignStmt); ok {
				for _, l := range init.Lhs {
					def(l, "$loop")
				}
			}
		case *ast.CaseClause:
			if obj := x.info.Implicits[s]; obj != nil {
				name(obj, "$sw")
			}
		}
		return true
	})
	// Every other binder (closure parameters and the like) still needs a distinct name, or two
	// different bodies could canonicalize identically.
	ast.Inspect(x.f.Decl, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			def(id, "$v")
		}
		return true
	})
}

// nameOf returns the canonical name of a local variable.
func (x *funcCtx) nameOf(o types.Object) string {
	if v, ok := o.(*types.Var); ok {
		if n, ok := x.names[v]; ok {
			return n
		}
	}
	return "$?"
}

// src renders source on one line; comments and layout are dropped.
func (x *funcCtx) src(n ast.Node) string {
	if n == nil {
		return ""
	}
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, x.m.Fset, n); err != nil {
		return fmt.Sprintf("<unprintable %T>", n)
	}
	lines := strings.Split(buf.String(), "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return strings.Join(lines, " ")
}

func (x *funcCtx) exprs(list []ast.Expr) (string, string) {
	disp := make([]string, 0, len(list))
	canon := make([]string, 0, len(list))
	for _, e := range list {
		disp = append(disp, x.src(e))
		canon = append(canon, x.canon.String(e))
	}
	return strings.Join(disp, ", "), strings.Join(canon, " , ")
}

//goscope:partial
type stepper struct {
	x      *funcCtx
	leaves map[string]Leaf
	used   map[string]bool // leaf keys referenced by this function
	steps  []Step
}

func (s *stepper) emit(depth int, n ast.Node, text, canon string, noteRoots ...ast.Node) *Step {
	line := 0
	if n != nil {
		_, line = s.x.m.Position(n.Pos())
	}
	s.steps = append(s.steps, Step{Depth: depth, Text: text, Canon: canon, Line: line, Note: s.note(noteRoots...)})
	return &s.steps[len(s.steps)-1]
}

// note names the pure leaves elided inside the given syntax, with their content hashes.
func (s *stepper) note(roots ...ast.Node) string {
	var out []string
	seen := make(map[string]bool)
	for _, root := range roots {
		if root == nil {
			continue
		}
		ast.Inspect(root, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			cls := s.x.m.Classify(s.x.info, call)
			leaf, known := s.leaves[cls.Key]
			if known && !seen[cls.Key] {
				seen[cls.Key] = true
				s.used[cls.Key] = true
				out = append(out, cls.Label+"#"+leaf.Short())
			}
			return true
		})
	}
	return strings.Join(out, " ")
}

// binding emits a simple statement: an operation, a pure binding, or an update.
func (s *stepper) binding(depth int, st ast.Stmt) []EffectExpr {
	var call *ast.CallExpr
	kind := "set"
	switch n := st.(type) {
	case *ast.AssignStmt:
		if n.Tok == token.DEFINE {
			kind = "let"
		}
		if len(n.Rhs) == 1 {
			call, _ = ast.Unparen(n.Rhs[0]).(*ast.CallExpr)
		}
	case *ast.ExprStmt:
		call, _ = ast.Unparen(n.X).(*ast.CallExpr)
	case *ast.DeclStmt:
		kind = "let"
		if gd, ok := n.Decl.(*ast.GenDecl); ok && len(gd.Specs) == 1 {
			if vs, ok := gd.Specs[0].(*ast.ValueSpec); ok && len(vs.Values) == 1 {
				call, _ = ast.Unparen(vs.Values[0]).(*ast.CallExpr)
			}
		}
	}
	site := s.x.sites[call]
	if site == nil {
		s.emit(depth, st, kind+" "+s.x.src(st), kind+" "+s.x.canon.String(st), st)
		// Operations nested in expressions violate the kernel but must still be shown.
		return s.hidden(depth, st)
	}
	step := s.emit(depth, st, fmt.Sprintf("[%d] do %s", site.n, s.x.src(st)), "do "+site.label+" "+s.x.canon.String(st), st)
	step.Op, step.Label = site.n, site.label
	out := s.hidden(depth, st, site.call)
	return append(out, EffectExpr{Kind: EffectEvent, Label: site.label})
}

// hidden surfaces operations that are not the statement's single permitted one.
func (s *stepper) hidden(depth int, root ast.Node, except ...*ast.CallExpr) []EffectExpr {
	var out []EffectExpr
	if root == nil {
		return nil
	}
	ast.Inspect(root, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		site := s.x.sites[call]
		if site == nil || (len(except) > 0 && except[0] == call) {
			return true
		}
		step := s.emit(depth, call, fmt.Sprintf("[%d] do (nested) %s", site.n, s.x.src(call)), "do-nested "+site.canon)
		step.Op, step.Label = site.n, site.label
		out = append(out, EffectExpr{Kind: EffectEvent, Label: site.label})
		return true
	})
	return out
}

func seqExpr(items []EffectExpr) EffectExpr {
	flat := make([]EffectExpr, 0, len(items))
	for _, it := range items {
		switch it.Kind {
		case EffectNone:
		case EffectSeq:
			flat = append(flat, it.Items...)
		default:
			flat = append(flat, it)
		}
	}
	switch len(flat) {
	case 0:
		return EffectExpr{Kind: EffectNone}
	case 1:
		return flat[0]
	}
	return EffectExpr{Kind: EffectSeq, Items: flat}
}

func (s *stepper) block(depth int, list []ast.Stmt) []EffectExpr {
	var out []EffectExpr
	for i, st := range list {
		before := len(out)
		out = append(out, s.stmt(depth, st)...)
		branching := false
		for _, e := range out[before:] {
			branching = branching || e.Kind == EffectChoice
		}
		if branching && i < len(list)-1 {
			s.emit(depth, nil, "join", "join")
		}
	}
	return out
}

func (s *stepper) stmt(depth int, st ast.Stmt) []EffectExpr {
	x := s.x
	switch n := st.(type) {
	case *ast.AssignStmt, *ast.ExprStmt, *ast.DeclStmt, *ast.IncDecStmt:
		return s.binding(depth, st)
	case *ast.ReturnStmt:
		disp, canon := x.exprs(n.Results)
		s.emit(depth, n, strings.TrimSpace("exit return "+disp), "return "+canon, n)
		return append(s.hidden(depth, n), EffectExpr{Kind: EffectExit})
	case *ast.IfStmt:
		var out []EffectExpr
		if n.Init != nil {
			out = append(out, s.binding(depth, n.Init)...)
		}
		out = append(out, s.hidden(depth, n.Cond)...)
		pred := x.src(n.Cond)
		step := s.emit(depth, n, "when "+pred+":", "when "+x.canon.String(n.Cond), n.Cond)
		step.Guard = x.canon.String(n.Cond)
		then := seqExpr(s.block(depth+1, n.Body.List))
		els := EffectExpr{Kind: EffectNone}
		if n.Else != nil {
			s.emit(depth, n.Else, "else:", "else")
			if body, ok := n.Else.(*ast.BlockStmt); ok {
				els = seqExpr(s.block(depth+1, body.List))
			} else {
				els = seqExpr(s.stmt(depth+1, n.Else))
			}
		}
		return append(out, EffectExpr{Kind: EffectChoice, Pred: pred, Items: []EffectExpr{then, els}})
	case *ast.SwitchStmt:
		var out []EffectExpr
		if n.Init != nil {
			out = append(out, s.binding(depth, n.Init)...)
		}
		tag, tagCanon := "", ""
		if n.Tag != nil {
			out = append(out, s.hidden(depth, n.Tag)...)
			tag, tagCanon = x.src(n.Tag), x.canon.String(n.Tag)
		}
		step := s.emit(depth, n, strings.TrimSpace("match "+tag)+":", "match "+tagCanon, n.Tag)
		step.Guard = tagCanon
		return append(out, s.clauses(depth, tag, n.Body))
	case *ast.TypeSwitchStmt:
		var out []EffectExpr
		if n.Init != nil {
			out = append(out, s.binding(depth, n.Init)...)
		}
		subject, _ := kernel.TypeSwitchSubject(n)
		header := x.src(n.Assign)
		canon := ""
		if subject != nil {
			canon = x.canon.String(subject)
		}
		step := s.emit(depth, n, "match "+header+":", "match-type "+canon)
		step.Guard = canon
		return append(out, s.clauses(depth, header, n.Body))
	case *ast.ForStmt:
		header, canon := "", ""
		for _, part := range []ast.Node{n.Init, n.Cond, n.Post} {
			if part == nil {
				canon += " ;"
				header += "; "
				continue
			}
			header += x.src(part) + "; "
			canon += " ;" + x.canon.String(part)
		}
		header = strings.TrimSuffix(header, "; ")
		step := s.emit(depth, n, "loop "+header+":", "loop"+canon, n.Cond)
		step.Guard = canon
		body := seqExpr(s.block(depth+1, n.Body.List))
		return []EffectExpr{{Kind: EffectLoop, Pred: header, Items: []EffectExpr{body}}}
	case *ast.RangeStmt:
		vars := ""
		canon := ""
		if n.Key != nil {
			vars = x.src(n.Key)
			canon = x.canon.String(n.Key)
		}
		if n.Value != nil {
			vars += ", " + x.src(n.Value)
			canon += " , " + x.canon.String(n.Value)
		}
		if vars != "" {
			vars += " := "
		}
		header := vars + "range " + x.src(n.X)
		step := s.emit(depth, n, "loop "+header+":", "loop-range "+canon+" in "+x.canon.String(n.X), n.X)
		step.Guard = x.canon.String(n.X)
		out := s.hidden(depth, n.X)
		body := seqExpr(s.block(depth+1, n.Body.List))
		return append(out, EffectExpr{Kind: EffectLoop, Pred: header, Items: []EffectExpr{body}})
	case *ast.BlockStmt:
		s.emit(depth, n, "block:", "block")
		return s.block(depth+1, n.List)
	case *ast.BranchStmt:
		s.emit(depth, n, x.src(n), x.canon.String(n))
		return nil
	case *ast.EmptyStmt:
		return nil
	default:
		s.emit(depth, n, "UNSUPPORTED "+x.src(n), "unsupported "+x.canon.String(n), n)
		return s.hidden(depth, n)
	}
}

func (s *stepper) clauses(depth int, pred string, body *ast.BlockStmt) EffectExpr {
	choice := EffectExpr{Kind: EffectChoice, Pred: pred}
	for _, raw := range body.List {
		cc, ok := raw.(*ast.CaseClause)
		if !ok {
			continue
		}
		disp, canon := s.x.exprs(cc.List)
		head := "case " + disp + ":"
		if cc.List == nil {
			head, canon = "default:", "default"
		}
		step := s.emit(depth+1, cc, head, "case "+canon)
		step.Guard = canon
		choice.Items = append(choice.Items, seqExpr(s.block(depth+2, cc.Body)))
	}
	return choice
}
