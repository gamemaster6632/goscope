package guard

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"strconv"
	"strings"

	"github.com/local/goscope/internal/config"
	"github.com/local/goscope/internal/loader"
	"golang.org/x/tools/go/packages"
)

// Rule 6: no-init-func
// Flags package init() functions that introduce hidden side effects and load-order coupling.
func checkNoInitFunc(
	ws *loader.Workspace,
	file *ast.File,
	relFile string,
	comments map[int][]string,
	ctx checkerCtx,
) {
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Recv != nil || fd.Name.Name != "init" {
			continue
		}
		line := ws.Fset.Position(fd.Pos()).Line
		if hasDirective(comments, line, "allow-init", true) || commentGroupHasDirective(fd.Doc, "allow-init", true) {
			ctx.suppress()
			continue
		}
		ctx.add(Finding{
			Rule:    RuleNoInitFunc,
			File:    relFile,
			Line:    line,
			Message: "func init() creates hidden initialization coupling (call explicit setup or add //goscope:allow-init: <reason>)",
		})
	}
}

// Rule 7: no-mutable-global
// Flags mutable package-level variables and side-effecting `var _ = initCall()` initializers.
// Also permits proven read-only lookup tables in pure packages.
func checkNoMutableGlobals(
	ws *loader.Workspace,
	pkg *packages.Package,
	file *ast.File,
	relFile string,
	comments map[int][]string,
	tables map[types.Object]bool,
	ctx checkerCtx,
) {
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		if commentGroupHasDirective(gd.Doc, "allow-global", true) {
			ctx.suppress()
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			line := ws.Fset.Position(vs.Pos()).Line
			endLine := ws.Fset.Position(vs.End()).Line
			if hasDirective(comments, line, "allow-global", true) ||
				hasDirective(comments, endLine, "allow-global", true) ||
				commentGroupHasDirective(vs.Doc, "allow-global", true) ||
				commentGroupHasDirective(vs.Comment, "allow-global", true) {
				ctx.suppress()
				continue
			}
			for i, name := range vs.Names {
				var initExpr ast.Expr
				if i < len(vs.Values) {
					initExpr = vs.Values[i]
				}
				if name.Name == "_" {
					// Allow pure compile-time interface assertions (`var _ Iface = (*Impl)(nil)` or `Impl{}`),
					// but block side-effecting `var _ = doInit()`.
					if isCompileTimeInterfaceAssertion(pkg, vs.Type, initExpr) {
						continue
					}
					ctx.add(Finding{
						Rule:    RuleNoMutableGlobal,
						File:    relFile,
						Line:    ws.Fset.Position(name.Pos()).Line,
						Message: "blank package-level var initializer may execute hidden side effects (use explicit setup or //goscope:allow-global: <reason>)",
					})
					continue
				}
				if tables[pkg.TypesInfo.Defs[name]] || isAllowedImmutableGlobal(pkg, initExpr) {
					continue
				}
				ctx.add(Finding{
					Rule:    RuleNoMutableGlobal,
					File:    relFile,
					Line:    ws.Fset.Position(name.Pos()).Line,
					Message: fmt.Sprintf("mutable package-level var %s creates hidden shared state (pass explicitly or add //goscope:allow-global: <reason>)", name.Name),
				})
			}
		}
	}
}

func isCompileTimeInterfaceAssertion(pkg *packages.Package, typeExpr, initExpr ast.Expr) bool {
	if typeExpr == nil || initExpr == nil {
		return false
	}
	tv, ok := pkg.TypesInfo.Types[typeExpr]
	if !ok || tv.Type == nil {
		return false
	}
	if _, isIface := tv.Type.Underlying().(*types.Interface); !isIface {
		return false
	}
	// Init expression must be a type conversion (`(*Impl)(nil)`), composite lit (`Impl{}`), address of lit (`&Impl{}`), or `nil` — never a function call.
	switch e := initExpr.(type) {
	case *ast.CompositeLit:
		return true
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			_, ok := e.X.(*ast.CompositeLit)
			return ok
		}
	case *ast.CallExpr:
		ftv, ok := pkg.TypesInfo.Types[e.Fun]
		return ok && ftv.IsType()
	}
	return false
}

func isAllowedImmutableGlobal(pkg *packages.Package, expr ast.Expr) bool {
	if expr == nil {
		return false
	}
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	// Resolve semantic package path for sentinel errors & compiled regexes.
	if obj := pkg.TypesInfo.Uses[sel.Sel]; obj != nil && obj.Pkg() != nil {
		switch obj.Pkg().Path() + "." + obj.Name() {
		case "errors.New", "fmt.Errorf", "regexp.MustCompile", "regexp.MustCompilePOSIX":
			return true
		}
	}
	if tv, ok := pkg.TypesInfo.Types[call]; ok && tv.Type != nil {
		ts := tv.Type.String()
		if ts == "go/types.Type" || ts == "reflect.Type" || ts == "*regexp.Regexp" {
			return true
		}
	}
	return false
}

// Rule 8: unchecked-goroutine
// Flags fire-and-forget `go ...` calls lacking context.Context propagation or actual WaitGroup/errgroup coordination.
func checkUncheckedGoroutines(
	ws *loader.Workspace,
	pkg *packages.Package,
	file *ast.File,
	relFile string,
	comments map[int][]string,
	ctx checkerCtx,
) {
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}

		ast.Inspect(fd.Body, func(n ast.Node) bool {
			gs, ok := n.(*ast.GoStmt)
			if !ok {
				return true
			}
			line := ws.Fset.Position(gs.Pos()).Line
			if hasDirective(comments, line, "allow-goroutine", true) {
				ctx.suppress()
				return true
			}
			if goroutineIsTracked(pkg, gs.Call) {
				return true
			}
			ctx.add(Finding{
				Rule:    RuleUncheckedGoroutine,
				File:    relFile,
				Line:    line,
				Message: "untracked goroutine has no context.Context or WaitGroup/errgroup coordination inside go call (pass ctx/wg.Done or add //goscope:allow-goroutine: <reason>)",
			})
			return true
		})
	}
}

func goroutineIsTracked(pkg *packages.Package, call *ast.CallExpr) bool {
	found := false
	ast.Inspect(call, func(n ast.Node) bool {
		if found {
			return false
		}
		switch x := n.(type) {
		case *ast.Ident:
			if obj := pkg.TypesInfo.ObjectOf(x); obj != nil && obj.Type() != nil {
				ts := obj.Type().String()
				if ts == "context.Context" || ts == "*sync.WaitGroup" || ts == "sync.WaitGroup" {
					found = true
					return false
				}
			}
		case *ast.SelectorExpr:
			// Only accept `.Done()` on actual context.Context or sync.WaitGroup receivers.
			if x.Sel.Name == "Done" {
				if tv, ok := pkg.TypesInfo.Types[x.X]; ok && tv.Type != nil {
					ts := tv.Type.String()
					if ts == "context.Context" || ts == "*sync.WaitGroup" || ts == "sync.WaitGroup" {
						found = true
						return false
					}
				}
			}
		}
		return true
	})
	return found
}

//goscope:allow-global: constant read-style function prefix lookup table
var readStylePrefixes = []string{
	"Get", "Find", "Check", "Is", "Has", "Format", "Render", "Analyze", "Validate", "Count", "List",
}

// Rule 9: param-mutation
// Catches hidden in-place mutation of slice/map parameters (including local aliases, copy(), and slices.Sort/Reverse)
// inside readonly or query/format functions.
func checkParamMutation(
	ws *loader.Workspace,
	pkg *packages.Package,
	file *ast.File,
	relFile string,
	comments map[int][]string,
	ctx checkerCtx,
) {
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Body == nil || fd.Type.Params == nil {
			continue
		}
		line := ws.Fset.Position(fd.Pos()).Line
		if hasDirective(comments, line, "mutates-param", true) || commentGroupHasDirective(fd.Doc, "mutates-param", true) {
			ctx.suppress()
			continue
		}
		isReadonly := hasDirective(comments, line, "readonly", false) ||
			commentGroupHasDirective(fd.Doc, "readonly", false) ||
			hasReadStyleName(fd.Name.Name)
		if !isReadonly {
			continue
		}

		// Map object -> original parameter name (includes direct aliases like `xs := param` or `sub := param[:n]`).
		mutableObjs := make(map[types.Object]string)
		for _, field := range fd.Type.Params.List {
			for _, name := range field.Names {
				obj := pkg.TypesInfo.Defs[name]
				if obj == nil || obj.Type() == nil {
					continue
				}
				switch obj.Type().Underlying().(type) {
				case *types.Slice, *types.Map:
					mutableObjs[obj] = name.Name
				}
			}
		}
		if len(mutableObjs) == 0 {
			continue
		}

		// Track local aliases AND stop tracking if a parameter is reassigned to a fresh copy
		// (e.g. `xs = slices.Clone(xs)` or `xs = make([]int, len(xs))`).
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for i, rhs := range as.Rhs {
				if i >= len(as.Lhs) {
					break
				}
				lhsID, ok := as.Lhs[i].(*ast.Ident)
				if !ok {
					continue
				}
				obj := pkg.TypesInfo.ObjectOf(lhsID)
				if obj == nil {
					continue
				}
				if orig := aliasedParam(pkg, rhs, mutableObjs); orig != "" {
					mutableObjs[obj] = orig
				} else if as.Tok == token.ASSIGN {
					// Reassigned to a non-alias expression (e.g. slices.Clone / make / copy): no longer aliases caller's backing store.
					delete(mutableObjs, obj)
				}
			}
			return true
		})

		reportMutation := func(pos token.Pos, paramName, how string) {
			l := ws.Fset.Position(pos).Line
			if hasDirective(comments, l, "mutates-param", true) {
				ctx.suppress()
				return
			}
			ctx.add(Finding{
				Rule:    RuleParamMutation,
				File:    relFile,
				Line:    l,
				Message: fmt.Sprintf("read-style func %s mutates parameter %s %s (copy first or mark //goscope:mutates-param: <reason>)", fd.Name.Name, paramName, how),
			})
		}

		ast.Inspect(fd.Body, func(n ast.Node) bool {
			switch stmt := n.(type) {
			case *ast.AssignStmt:
				for _, lhs := range stmt.Lhs {
					if pName := indexedParamRoot(pkg, lhs, mutableObjs); pName != "" {
						reportMutation(stmt.Pos(), pName, "in-place")
					}
				}
			case *ast.IncDecStmt:
				if pName := indexedParamRoot(pkg, stmt.X, mutableObjs); pName != "" {
					reportMutation(stmt.Pos(), pName, "in-place")
				}
			case *ast.CallExpr:
				if len(stmt.Args) == 0 {
					return true
				}
				if id, ok := stmt.Fun.(*ast.Ident); ok && (id.Name == "delete" || id.Name == "clear" || id.Name == "copy") {
					if pName := aliasedParam(pkg, stmt.Args[0], mutableObjs); pName != "" {
						reportMutation(stmt.Pos(), pName, "via "+id.Name+"()")
					}
				}
				if sel, ok := stmt.Fun.(*ast.SelectorExpr); ok {
					if obj := pkg.TypesInfo.Uses[sel.Sel]; obj != nil && obj.Pkg() != nil {
						switch obj.Pkg().Path() {
						case "slices":
							switch obj.Name() {
							case "Sort", "SortFunc", "SortStableFunc", "Reverse", "Replace", "Delete", "DeleteFunc", "Compact", "CompactFunc":
								if pName := aliasedParam(pkg, stmt.Args[0], mutableObjs); pName != "" {
									reportMutation(stmt.Pos(), pName, "via slices."+obj.Name()+"()")
								}
							}
						case "sort":
							switch obj.Name() {
							case "Ints", "Strings", "Float64s", "Slice", "SliceStable":
								if pName := aliasedParam(pkg, stmt.Args[0], mutableObjs); pName != "" {
									reportMutation(stmt.Pos(), pName, "via sort."+obj.Name()+"()")
								}
							}
						}
					}
				}
			}
			return true
		})
	}
}

func hasReadStyleName(name string) bool {
	for _, p := range readStylePrefixes {
		if strings.HasPrefix(name, p) && len(name) > len(p) {
			next := name[len(p)]
			if next >= 'A' && next <= 'Z' {
				return true
			}
		}
	}
	return false
}

func aliasedParam(pkg *packages.Package, expr ast.Expr, params map[types.Object]string) string {
	switch e := expr.(type) {
	case *ast.Ident:
		if obj := pkg.TypesInfo.Uses[e]; obj != nil {
			return params[obj]
		}
	case *ast.SliceExpr:
		return aliasedParam(pkg, e.X, params)
	}
	return ""
}

func indexedParamRoot(pkg *packages.Package, expr ast.Expr, params map[types.Object]string) string {
	switch e := expr.(type) {
	case *ast.IndexExpr:
		if p := aliasedParam(pkg, e.X, params); p != "" {
			return p
		}
		return indexedParamRoot(pkg, e.X, params)
	case *ast.SelectorExpr:
		// Catches nested field writes like `users[0].Name = "x"`.
		return indexedParamRoot(pkg, e.X, params)
	}
	return ""
}

// Rule 10: dep-boundary
// Enforces module layer dependency rules and cumulative forbidden imports declared in .goscope.json.
func checkDepBoundaries(
	ws *loader.Workspace,
	pkg *packages.Package,
	file *ast.File,
	relFile string,
	comments map[int][]string,
	cfg config.Config,
	ctx checkerCtx,
) {
	if len(cfg.Layers) == 0 && len(cfg.ForbidImports) == 0 {
		return
	}

	// Normalize external `_test` packages back to their base package path so rules cannot be bypassed.
	normPkgPath := strings.TrimSuffix(pkg.PkgPath, "_test")
	relPkg := "."
	if normPkgPath != ws.ModPath {
		relPkg = strings.TrimPrefix(normPkgPath, ws.ModPath+"/")
	}
	isTest := strings.HasSuffix(relFile, "_test.go")

	allowedLayers, hasLayerRule := matchLongestRule(cfg.Layers, relPkg)
	forbiddenImports := collectAllMatchingRules(cfg.ForbidImports, relPkg)

	for _, imp := range file.Imports {
		impPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		line := ws.Fset.Position(imp.Pos()).Line
		if hasDirective(comments, line, "allow-import", true) {
			ctx.suppress()
			continue
		}

		// 1. Cumulative forbidden imports (broader + narrower rules both apply).
		for _, forbid := range forbiddenImports {
			if pkgMatchesPrefix(impPath, forbid) || (ws.IsInModule(impPath) && pkgMatchesPrefix(strings.TrimPrefix(impPath, ws.ModPath+"/"), forbid)) {
				ctx.add(Finding{
					Rule:    RuleDepBoundary,
					File:    relFile,
					Line:    line,
					Message: fmt.Sprintf("package %s is forbidden from importing %s (rule in .goscope.json)", relPkg, impPath),
				})
				break
			}
		}

		// 2. Internal layer allowlist check (production files enforce production architecture).
		if hasLayerRule && !isTest && ws.IsInModule(impPath) {
			impRel := "."
			if impPath != ws.ModPath {
				impRel = strings.TrimPrefix(impPath, ws.ModPath+"/")
			}
			if impRel == relPkg {
				continue
			}
			allowed := false
			for _, a := range allowedLayers {
				if pkgMatchesPrefix(impRel, a) {
					allowed = true
					break
				}
			}
			if !allowed {
				ctx.add(Finding{
					Rule:    RuleDepBoundary,
					File:    relFile,
					Line:    line,
					Message: fmt.Sprintf("layer violation: %s cannot import %s (allowed: [%s])", relPkg, impRel, strings.Join(allowedLayers, ", ")),
				})
			}
		}
	}
}

func matchLongestRule(rules map[string][]string, relPkg string) ([]string, bool) {
	bestKey := ""
	var bestVal []string
	matched := false
	for k, v := range rules {
		if pkgMatchesPrefix(relPkg, k) && len(k) >= len(bestKey) {
			bestKey = k
			bestVal = v
			matched = true
		}
	}
	return bestVal, matched
}

func collectAllMatchingRules(rules map[string][]string, relPkg string) []string {
	var out []string
	for k, v := range rules {
		if pkgMatchesPrefix(relPkg, k) {
			out = append(out, v...)
		}
	}
	return out
}

func pkgMatchesPrefix(pkgPath, prefix string) bool {
	if prefix == "." || prefix == "*" {
		return true
	}
	return pkgPath == prefix || strings.HasPrefix(pkgPath, prefix+"/")
}
