package view

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/printer"
	"go/token"
	"go/types"
	"slices"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/local/goscope/internal/config"
	"github.com/local/goscope/internal/kernel"
	"github.com/local/goscope/internal/loader"
)

// Options widens the viewed scope beyond what the configuration governs.
//
//goscope:partial
type Options struct {
	ExtraLogic []string // module-relative packages viewed as logic without being governed
	ExtraPure  []string
}

// pathLimit ends the note about a function with too many paths to explore.
const pathLimit = "path limit reached; the failure ledger is incomplete (unknown)"

// Build folds a loaded workspace into the Semantic IR.
func Build(ws *loader.Workspace, cfg config.Config, opts Options) (*Program, error) {
	full, err := kernel.Complete(ws)
	if err != nil {
		return nil, err
	}
	if len(full.Packages) == 0 {
		return nil, errors.New("no Go packages loaded")
	}
	m := kernel.NewModule(full, cfg)
	m.Widen(opts.ExtraLogic, opts.ExtraPure)

	prog := &Program{
		Version: IRVersion,
		Module:  full.ModPath,
		Logic:   sorted(cfg.LogicPackages),
		Pure:    sorted(cfg.PurePackages),
		Errors:  []string{},
	}
	for _, msg := range cfg.Validate() {
		prog.Errors = append(prog.Errors, config.FileName+": "+msg)
	}
	for _, msg := range m.ScopeErrors() {
		prog.Errors = append(prog.Errors, config.FileName+": "+msg)
	}
	for _, p := range m.Packages() {
		for _, e := range p.Errors {
			prog.Errors = append(prog.Errors, m.Rel(p.PkgPath)+": "+e.Msg)
		}
	}

	diags := m.Check()
	byFunc := make(map[string][]kernel.Diag)
	for _, d := range diags {
		byFunc[d.FuncID] = append(byFunc[d.FuncID], d)
	}

	a := newAnalyzer(m)
	funcs := m.Funcs(kernel.RoleLogic)
	leaves := collectLeaves(m, funcs)
	viewed := make(map[string]bool)
	var ctxs []*funcCtx
	for _, f := range funcs {
		x := newFuncCtx(m, f)
		ctxs = append(ctxs, x)
		fv, truncated := buildFunc(a, x, leaves)
		fv.Governed = governed(cfg.LogicPackages, f.Rel)
		if truncated {
			prog.Ledger.Notes = append(prog.Ledger.Notes, f.ID()+": "+pathLimit)
		}
		for _, d := range byFunc[f.ID()] {
			fv.Violations = append(fv.Violations, violation(fv.Steps, d))
		}
		viewed[f.ID()] = true
		prog.Funcs = append(prog.Funcs, fv)
	}
	// Findings outside viewed functions (package level, pure leaves) must not disappear.
	for _, d := range diags {
		if viewed[d.FuncID] {
			continue
		}
		canon := d.Rule + " " + d.File + " " + d.FuncID
		msg := d.File + ":" + strconv.Itoa(d.Line) + " " + d.Msg
		prog.Ledger.Notes = append(prog.Ledger.Notes, "violation ["+d.Rule+"] "+msg)
		prog.Ledger.Aborts = append(prog.Ledger.Aborts, Site{Func: d.FuncID, Line: d.Line, Text: "kernel violation: " + d.Msg, Canon: canon})
	}

	prog.Matrices = buildMatrices(a, ctxs)
	prog.Leaves = leafList(m, leaves, funcs)
	prog.Decls = collectDecls(m)
	fillLedger(m, ctxs, prog)
	sort.Strings(prog.Errors)
	return prog, nil
}

func governed(entries []string, rel string) bool {
	for _, e := range entries {
		if config.Covers(e, rel) {
			return true
		}
	}
	return false
}

func sorted(s []string) []string {
	out := append([]string{}, s...)
	sort.Strings(out)
	return out
}

func violation(steps []Step, d kernel.Diag) Violation {
	// Messages may quote local names, so identity is the rule at a canonical step.
	at := "signature"
	for _, s := range steps {
		if s.Line == d.Line {
			at = s.Canon
			break
		}
	}
	return Violation{Rule: d.Rule, Line: d.Line, Msg: d.Msg, Canon: d.Rule + " @ " + at}
}

// collectLeaves hashes every function the view elides: pure functions and any module function
// reachable from logic that is not itself viewed.
func collectLeaves(m *kernel.Module, funcs []*kernel.Func) map[string]Leaf {
	keys := make(map[string]bool)
	for _, f := range m.Funcs(kernel.RolePure) {
		keys[f.Key] = true
	}
	for _, f := range funcs {
		for _, k := range m.Reachable(f.Key) {
			keys[k] = true
		}
	}
	out := make(map[string]Leaf)
	for k := range keys {
		info, ok := m.LeafInfo(k)
		if !ok || info.Role == kernel.RoleLogic {
			continue
		}
		role := "pure"
		if info.Role == kernel.RoleOutside {
			role = "outside"
		}
		out[k] = Leaf{ID: info.ID, Hash: info.Hash, Role: role, Lines: info.Lines, Branches: info.Branches, UsedBy: []string{}}
	}
	return out
}

func leafList(m *kernel.Module, leaves map[string]Leaf, funcs []*kernel.Func) []Leaf {
	for _, f := range funcs {
		for _, k := range m.Reachable(f.Key) {
			if l, ok := leaves[k]; ok {
				l.UsedBy = append(l.UsedBy, f.ID())
				leaves[k] = l
			}
		}
	}
	out := make([]Leaf, 0, len(leaves))
	for _, l := range leaves {
		sort.Strings(l.UsedBy)
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return out[i].Hash < out[j].Hash
	})
	return out
}

func buildFunc(a *analyzer, x *funcCtx, leaves map[string]Leaf) (FuncView, bool) {
	m, f := x.m, x.f
	_, line := m.Position(f.Decl.Pos())
	file, _ := m.Position(f.Decl.Pos())
	fv := FuncView{
		ID:         f.ID(),
		Package:    f.Rel,
		Name:       f.Name,
		Position:   file + ":" + strconv.Itoa(line),
		Signature:  signatureText(x),
		SigCanon:   signatureCanon(m, f),
		Directives: []string{},
		Violations: []Violation{},
	}

	docs := []*ast.CommentGroup{f.Decl.Doc}
	declared := func(name string) ([]string, bool) {
		args := kernel.Directives(docs, name)
		var out []string
		for _, arg := range args {
			for _, l := range kernel.List(arg) {
				if l != "none" {
					out = union(out, []string{m.ResolveLabel(f, l)})
				}
			}
		}
		sort.Strings(out)
		return nonNil(out), len(args) > 0
	}
	fv.DeclaredEffects, fv.HasEffects = declared("effects")
	fv.DeclaredErrors, fv.HasErrors = declared("errors")
	if fv.HasEffects {
		fv.Directives = append(fv.Directives, "effects "+strings.Join(fv.DeclaredEffects, ","))
	}
	if fv.HasErrors {
		fv.Directives = append(fv.Directives, "errors "+strings.Join(fv.DeclaredErrors, ","))
	}
	for _, arg := range kernel.Directives(docs, "transition") {
		if t, ok := kernel.ParseTransition(arg); ok {
			arg = strings.Join(t.From, "|") + " -> " + strings.Join(t.To, "|")
		}
		fv.Directives = append(fv.Directives, "transition "+arg)
	}
	for _, arg := range kernel.Directives(docs, "undo") {
		var labels []string
		for _, l := range kernel.List(arg) {
			labels = append(labels, m.ResolveLabel(f, l))
		}
		fv.Directives = append(fv.Directives, "undo "+strings.Join(labels, ","))
	}
	sort.Strings(fv.Directives)

	row := m.Infer(f.Key)
	fv.InferredEffects, fv.InferredErrors = nonNil(row.Effects), nonNil(row.Errors)

	s := &stepper{x: x, leaves: leaves, used: make(map[string]bool)}
	if f.Decl.Body != nil {
		fv.Effect = seqExpr(s.block(0, f.Decl.Body.List))
	}
	fv.Steps = s.steps

	v := a.newMachine(x)
	v.run()
	fv.Failures, fv.ConditionalUndo = v.ledger(), v.sometimes()
	return fv, v.truncated
}

func signatureText(x *funcCtx) string {
	d := *x.f.Decl
	d.Body, d.Doc = nil, nil
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, x.m.Fset, &d); err != nil {
		return "func " + x.f.Name
	}
	return strings.Join(strings.Fields(buf.String()), " ")
}

func signatureCanon(m *kernel.Module, f *kernel.Func) string {
	sig, ok := f.Obj.Type().(*types.Signature)
	if !ok {
		return ""
	}
	tuple := func(t *types.Tuple) string {
		var out []string
		for i := range t.Len() {
			out = append(out, m.TypeString(t.At(i).Type()))
		}
		return "(" + strings.Join(out, ",") + ")"
	}
	recv := ""
	if r := sig.Recv(); r != nil {
		recv = "(" + m.TypeString(r.Type()) + ")"
	}
	variadic := ""
	if sig.Variadic() {
		variadic = "..."
	}
	return recv + tuple(sig.Params()) + variadic + tuple(sig.Results())
}

// collectDecls records the definition of every named type and sentinel that governed code or an
// elided leaf depends on, so a change to a definition is never invisible.
func collectDecls(m *kernel.Module) []Decl {
	decls := make(map[string]string)
	seenType := make(map[string]bool)

	var visit func(t types.Type)
	visit = func(t types.Type) {
		switch u := types.Unalias(t).(type) {
		case *types.Named:
			obj := u.Obj()
			if obj.Pkg() == nil || !strings.HasPrefix(obj.Pkg().Path()+"/", m.ModPath+"/") {
				for i := range u.TypeArgs().Len() {
					visit(u.TypeArgs().At(i))
				}
				return
			}
			key := kernel.TypeKey(u)
			if seenType[key] {
				return
			}
			seenType[key] = true
			canon := canonType(m, u.Underlying())
			if enum := m.EnumOf(u); enum != nil {
				for _, c := range enum.Members {
					canon += " " + c.Name() + "=" + c.Val().ExactString()
				}
			}
			if sum := m.SumOf(u); sum != nil {
				for _, v := range sum.Variants {
					canon += " |" + v.Name()
					visit(v.Type())
				}
				for _, v := range sum.PointerOnly {
					canon += " |*" + v.Name()
				}
			}
			decls[strings.TrimPrefix(key, m.ModPath+"/")] = canon
			visit(u.Underlying())
		case *types.Struct:
			for i := range u.NumFields() {
				visit(u.Field(i).Type())
			}
		case *types.Array:
			visit(u.Elem())
		case *types.Slice:
			visit(u.Elem())
		case *types.Pointer:
			visit(u.Elem())
		case *types.Map:
			visit(u.Key())
			visit(u.Elem())
		case *types.Signature:
			for i := range u.Params().Len() {
				visit(u.Params().At(i).Type())
			}
			for i := range u.Results().Len() {
				visit(u.Results().At(i).Type())
			}
		case *types.Interface:
			for i := range u.NumMethods() {
				visit(u.Method(i).Type())
			}
		}
	}

	var sentinels []*types.Var
	scan := func(p *packages.Package, root ast.Node) {
		ast.Inspect(root, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				if obj := p.TypesInfo.ObjectOf(x); obj != nil {
					if v, ok := obj.(*types.Var); ok && kernel.IsSentinelVar(v) {
						sentinels = append(sentinels, v)
					}
					if c, ok := obj.(*types.Const); ok && c.Pkg() != nil && c.Parent() == c.Pkg().Scope() && strings.HasPrefix(c.Pkg().Path()+"/", m.ModPath+"/") {
						decls["const "+m.Rel(c.Pkg().Path())+"."+c.Name()] = canonType(m, c.Type()) + " = " + c.Val().ExactString()
					}
					if tn, ok := obj.(*types.TypeName); ok {
						visit(tn.Type())
					}
				}
			case ast.Expr:
				if tv, ok := p.TypesInfo.Types[x]; ok && tv.Type != nil {
					visit(tv.Type)
				}
			}
			return true
		})
	}
	done := make(map[string]bool)
	for _, role := range []kernel.Role{kernel.RoleLogic, kernel.RolePure} {
		for _, p := range m.Packages() {
			if m.Role(p.PkgPath) == role {
				for _, file := range m.Files(p) {
					scan(p, file)
				}
			}
		}
		for _, f := range m.Funcs(role) {
			for _, k := range m.Reachable(f.Key) {
				if dep := m.Func(k); dep != nil && !done[k] {
					done[k] = true
					scan(dep.Pkg, dep.Decl)
				}
			}
		}
	}

	inits := sentinelInits(m)
	for _, v := range sentinels {
		id := m.Rel(v.Pkg().Path()) + "." + v.Name()
		if strings.HasPrefix(v.Pkg().Path()+"/", m.ModPath+"/") {
			decls["var "+id] = inits[v.Pkg().Path()+"."+v.Name()]
		}
	}

	out := make([]Decl, 0, len(decls))
	for id, canon := range decls {
		out = append(out, Decl{ID: id, Canon: canon})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// canonType renders a type without parameter names, which carry no meaning.
func canonType(m *kernel.Module, t types.Type) string {
	tuple := func(tu *types.Tuple) string {
		out := make([]string, 0, tu.Len())
		for i := range tu.Len() {
			out = append(out, canonType(m, tu.At(i).Type()))
		}
		return "(" + strings.Join(out, ",") + ")"
	}
	switch u := types.Unalias(t).(type) {
	case *types.Signature:
		variadic := ""
		if u.Variadic() {
			variadic = "..."
		}
		return "func" + tuple(u.Params()) + variadic + tuple(u.Results())
	case *types.Interface:
		var out []string
		for i := range u.NumMethods() {
			out = append(out, u.Method(i).Name()+" "+canonType(m, u.Method(i).Type()))
		}
		sort.Strings(out)
		return "interface{" + strings.Join(out, "; ") + "}"
	case *types.Struct:
		out := make([]string, 0, u.NumFields())
		for i := range u.NumFields() {
			f := u.Field(i)
			out = append(out, fmt.Sprintf("%s %s %t %q", f.Name(), canonType(m, f.Type()), f.Embedded(), u.Tag(i)))
		}
		return "struct{" + strings.Join(out, "; ") + "}"
	case *types.Pointer:
		return "*" + canonType(m, u.Elem())
	case *types.Slice:
		return "[]" + canonType(m, u.Elem())
	case *types.Array:
		return "[" + strconv.FormatInt(u.Len(), 10) + "]" + canonType(m, u.Elem())
	case *types.Map:
		return "map[" + canonType(m, u.Key()) + "]" + canonType(m, u.Elem())
	default:
		return m.TypeString(t)
	}
}

func sentinelInits(m *kernel.Module) map[string]string {
	out := make(map[string]string)
	for _, p := range m.Packages() {
		c := m.NewCanonizer(p.TypesInfo)
		for _, file := range m.Files(p) {
			for _, d := range file.Decls {
				gd, ok := d.(*ast.GenDecl)
				if !ok || gd.Tok != token.VAR {
					continue
				}
				for _, spec := range gd.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, name := range vs.Names {
						if i < len(vs.Values) {
							out[p.PkgPath+"."+name.Name] = c.String(vs.Values[i])
						}
					}
				}
			}
		}
	}
	return out
}

func fillLedger(m *kernel.Module, ctxs []*funcCtx, prog *Program) {
	ledger := &prog.Ledger
	used := make(map[string]bool)
	intrinsics := make(map[string]bool)
	for _, x := range ctxs {
		id := x.f.ID()
		for _, e := range m.Infer(x.f.Key).Effects {
			used[e] = true
		}
		for _, site := range x.order {
			if site.cls.IsUnknown() {
				_, line := m.Position(site.call.Pos())
				ledger.Unknown = append(ledger.Unknown, Site{Func: id, Line: line, Text: site.label + ": " + site.cls.Why, Canon: id + " " + site.canon})
			}
		}
		if x.f.Decl.Body == nil {
			continue
		}
		abort := func(n ast.Expr, why string) {
			_, line := m.Position(n.Pos())
			ledger.Aborts = append(ledger.Aborts, Site{Func: id, Line: line, Text: why + " " + x.src(n), Canon: id + " " + why + " " + x.canon.String(n)})
		}
		nonConstant := func(e ast.Expr) bool {
			tv, ok := x.info.Types[e]
			return !ok || tv.Value == nil
		}
		ast.Inspect(x.f.Decl.Body, func(n ast.Node) bool {
			switch e := n.(type) {
			case *ast.BinaryExpr:
				isInt := false
				if tv, ok := x.info.Types[e]; ok && tv.Type != nil {
					if b, ok := tv.Type.Underlying().(*types.Basic); ok {
						isInt = b.Info()&types.IsInteger != 0
					}
				}
				if isInt && (e.Op == token.QUO || e.Op == token.REM) && nonConstant(e.Y) {
					abort(e, "division may abort:")
				}
				if (e.Op == token.SHL || e.Op == token.SHR) && nonConstant(e.Y) {
					abort(e, "shift may abort:")
				}
			case *ast.AssignStmt:
				if (e.Tok == token.QUO_ASSIGN || e.Tok == token.REM_ASSIGN) && len(e.Rhs) == 1 && nonConstant(e.Rhs[0]) {
					abort(e.Rhs[0], "division may abort, by")
				}
			case *ast.IndexExpr:
				if nonConstant(e.Index) {
					abort(e, "index may abort:")
				}
			case *ast.SliceExpr:
				abort(e, "slice may abort:")
			case *ast.CallExpr:
				switch cls := m.Classify(x.info, e); cls.Kind {
				case kernel.CallLeaf, kernel.CallFallibleLeaf:
					if cls.Key == "" && cls.Func != nil {
						intrinsics[cls.Label] = true
					}
					if cls.Label == "error.Error" {
						abort(e, "nil error may abort:")
					}
				case kernel.CallForbidden:
					if cls.Label == "panic" {
						abort(e, "explicit abort:")
					}
				case kernel.CallConversion, kernel.CallBuiltin, kernel.CallPort, kernel.CallLogic, kernel.CallDynamic, kernel.CallUnknown:
				}
			}
			return true
		})
	}

	ops := m.PortOps()
	labels := make([]string, 0, len(used))
	for l := range used {
		labels = append(labels, l)
	}
	sort.Strings(labels)
	for _, l := range labels {
		op, ok := ops[l]
		if !ok {
			continue
		}
		spec, declared := m.Contract(op.Port, op.Method)
		pa := PortAssumption{Label: l, Kind: spec.Kind, Outcome: spec.Outcome, Idempotent: spec.Idempotent, Compensates: spec.Compensates, Declared: declared}
		if !declared {
			pa.Kind, pa.Outcome = config.KindExternal, "unknown-on-error"
		} else if pa.Outcome == "" {
			pa.Outcome = "unknown-on-error"
			if pa.Kind == config.KindRead {
				pa.Outcome = "no-effect"
			}
		}
		ledger.Ports = append(ledger.Ports, pa)
	}

	for name := range intrinsics {
		ledger.Intrinsics = append(ledger.Intrinsics, name)
	}
	sort.Strings(ledger.Intrinsics)
	ledger.Immutable = m.ImmutableAssumptions()
	if len(ctxs) > 0 {
		ledger.Notes = append(ledger.Notes,
			"port parameters are assumed non-nil",
			"ledger model: one operation fails per path (an undo may fail again); a loop is one iteration after any number of earlier ones, or none",
			"compensations are matched to effects by result, then by parameter; what cannot be matched stays NONE")
	}
	slices.Sort(ledger.Notes)
}
