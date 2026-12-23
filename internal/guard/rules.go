package guard

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"sort"
	"strings"

	"github.com/local/goscope/internal/loader"
	"golang.org/x/tools/go/packages"
)

type enumMember struct {
	name     string
	value    string // canonical constant.Value.ExactString()
	pkgPath  string
	exported bool
}

type sealedVariant struct {
	typeName    *types.TypeName
	valueImpl   bool // T implements interface
	pointerImpl bool // *T implements interface
}

type moduleIndex struct {
	enumConsts   map[string][]enumMember    // canonical typeKey -> enum constants (deduplicated by value)
	sealedImpls  map[string][]sealedVariant // canonical typeKey -> concrete types in same package
	partialTypes map[string]bool            // canonical typeKey -> annotated with //goscope:partial
}

func typeKey(named *types.Named) string {
	if named == nil || named.Obj() == nil {
		return ""
	}
	if named.Obj().Pkg() == nil {
		return named.Obj().Name()
	}
	return named.Obj().Pkg().Path() + "." + named.Obj().Name()
}

func buildModuleIndex(pkgs []*packages.Package) *moduleIndex {
	idx := &moduleIndex{
		enumConsts:   make(map[string][]enumMember),
		sealedImpls:  make(map[string][]sealedVariant),
		partialTypes: make(map[string]bool),
	}

	seenEnumVal := make(map[string]map[string]bool)
	seenSealed := make(map[string]map[string]bool)

	for _, pkg := range pkgs {
		if pkg.Types == nil {
			continue
		}

		// Record //goscope:partial annotations on struct declarations.
		for _, file := range pkg.Syntax {
			for _, decl := range file.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.TYPE {
					continue
				}
				declHasPartial := commentGroupHasDirective(gd.Doc, "partial", false)
				for _, spec := range gd.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					if declHasPartial || commentGroupHasDirective(ts.Doc, "partial", false) || commentGroupHasDirective(ts.Comment, "partial", false) {
						if obj := pkg.TypesInfo.Defs[ts.Name]; obj != nil {
							if named, ok := types.Unalias(obj.Type()).(*types.Named); ok {
								idx.partialTypes[typeKey(named)] = true
							}
						}
					}
				}
			}
		}

		scope := pkg.Types.Scope()
		var namedTypes []*types.TypeName
		for _, name := range scope.Names() {
			obj := scope.Lookup(name)
			switch o := obj.(type) {
			case *types.Const:
				if o.Name() == "_" || o.Val() == nil {
					continue
				}
				// Only the package that declares the type decides that it is an enum, and only in the
				// code it ships: a test fixture may give any string or integer type a constant.
				if strings.HasSuffix(pkg.Fset.Position(o.Pos()).Filename, "_test.go") {
					continue
				}
				if named, ok := types.Unalias(o.Type()).(*types.Named); ok && named.Obj().Pkg() == o.Pkg() {
					if _, isBasic := named.Underlying().(*types.Basic); isBasic {
						k := typeKey(named)
						valKey := o.Val().ExactString()
						if seenEnumVal[k] == nil {
							seenEnumVal[k] = make(map[string]bool)
						}
						if !seenEnumVal[k][valKey] {
							seenEnumVal[k][valKey] = true
							idx.enumConsts[k] = append(idx.enumConsts[k], enumMember{
								name:     o.Name(),
								value:    valKey,
								pkgPath:  pkg.PkgPath,
								exported: o.Exported(),
							})
						}
					}
				}
			case *types.TypeName:
				namedTypes = append(namedTypes, o)
			}
		}

		// Discover sealed interfaces (interfaces with at least one unexported method).
		for _, tn := range namedTypes {
			named, ok := types.Unalias(tn.Type()).(*types.Named)
			if !ok {
				continue
			}
			iface, ok := named.Underlying().(*types.Interface)
			if !ok || !isSealedInterface(iface) {
				continue
			}
			k := typeKey(named)
			if seenSealed[k] == nil {
				seenSealed[k] = make(map[string]bool)
			}
			for _, cand := range namedTypes {
				if cand == tn {
					continue
				}
				if _, isI := cand.Type().Underlying().(*types.Interface); isI {
					continue
				}
				valImpl := types.Implements(cand.Type(), iface)
				ptrImpl := types.Implements(types.NewPointer(cand.Type()), iface)
				if !valImpl && !ptrImpl {
					continue
				}
				candKey := cand.Pkg().Path() + "." + cand.Name()
				if seenSealed[k][candKey] {
					continue
				}
				seenSealed[k][candKey] = true
				idx.sealedImpls[k] = append(idx.sealedImpls[k], sealedVariant{
					typeName:    cand,
					valueImpl:   valImpl,
					pointerImpl: ptrImpl,
				})
			}
		}
	}

	for k := range idx.enumConsts {
		sort.Slice(idx.enumConsts[k], func(i, j int) bool {
			return idx.enumConsts[k][i].name < idx.enumConsts[k][j].name
		})
	}
	return idx
}

func isSealedInterface(iface *types.Interface) bool {
	for i := range iface.NumMethods() {
		if !iface.Method(i).Exported() {
			return true
		}
	}
	return false
}

// Rule 1: struct-missing-field
// Catches keyed struct literals in production code that silently drop fields.
// Skips *_test.go fixtures by default to avoid ceremonial boilerplate on partial test data.
func checkStructLiterals(
	ws *loader.Workspace,
	pkg *packages.Package,
	file *ast.File,
	relFile string,
	comments map[int][]string,
	idx *moduleIndex,
	ctx checkerCtx,
) {
	if strings.HasSuffix(relFile, "_test.go") {
		return
	}
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok || len(lit.Elts) == 0 {
			return true
		}
		if _, isKV := lit.Elts[0].(*ast.KeyValueExpr); !isKV {
			return true
		}
		tv, ok := pkg.TypesInfo.Types[lit]
		if !ok || tv.Type == nil {
			return true
		}
		named, ok := types.Unalias(tv.Type).(*types.Named)
		if !ok || named.Obj() == nil || named.Obj().Pkg() == nil {
			return true
		}
		if !ws.IsInModule(named.Obj().Pkg().Path()) {
			return true
		}
		st, ok := named.Underlying().(*types.Struct)
		if !ok {
			return true
		}

		line := ws.Fset.Position(lit.Pos()).Line
		if idx.partialTypes[typeKey(named)] {
			return true
		}
		if hasDirective(comments, line, "partial", false) {
			ctx.suppress()
			return true
		}

		provided := make(map[string]bool, len(lit.Elts))
		for _, elt := range lit.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if id, ok := kv.Key.(*ast.Ident); ok {
					provided[id.Name] = true
				}
			}
		}

		samePkg := named.Obj().Pkg().Path() == pkg.PkgPath
		var missing []string
		for i := range st.NumFields() {
			f := st.Field(i)
			if f.Name() == "_" {
				continue
			}
			if !samePkg && !f.Exported() {
				continue
			}
			if !provided[f.Name()] {
				missing = append(missing, f.Name())
			}
		}
		if len(missing) > 0 {
			ctx.add(Finding{
				Rule:    RuleStructMissingField,
				File:    relFile,
				Line:    line,
				Message: fmt.Sprintf("%s literal omits field(s): %s (add fields or //goscope:partial)", named.Obj().Name(), strings.Join(missing, ", ")),
			})
		}
		return true
	})
}

// Rule 2: err-ignored
// Blocks silently discarding error returns in calls, defer, go, value specs, `_ = fn()`,
// and `err := fn(); _ = err`.
func checkIgnoredErrors(
	ws *loader.Workspace,
	pkg *packages.Package,
	file *ast.File,
	relFile string,
	comments map[int][]string,
	ctx checkerCtx,
) {
	checkCallIgnored := func(call *ast.CallExpr, pos token.Pos, contextLabel string) {
		if isHarmlessBufferWrite(pkg, call) {
			return
		}
		tv, ok := pkg.TypesInfo.Types[call]
		if !ok || tv.Type == nil {
			return
		}
		if returnsError(tv.Type) {
			line := ws.Fset.Position(pos).Line
			if hasDirective(comments, line, "ignore-err", true) {
				ctx.suppress()
				return
			}
			ctx.add(Finding{
				Rule:    RuleErrIgnored,
				File:    relFile,
				Line:    line,
				Message: fmt.Sprintf("error return of %s%s is ignored (handle it or add //goscope:ignore-err: <reason>)", contextLabel, callLabel(call)),
			})
		}
	}

	// Track local error variables assigned straight to `_ = err` with no real inspection.
	errVarUses := make(map[types.Object]int)
	errVarBlanked := make(map[types.Object]int) // obj -> line of `_ = err`
	ast.Inspect(file, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.AssignStmt:
			for i, rhs := range s.Rhs {
				id, ok := rhs.(*ast.Ident)
				if !ok {
					continue
				}
				obj := pkg.TypesInfo.Uses[id]
				if obj == nil || !isErrorType(obj.Type()) {
					continue
				}
				if i < len(s.Lhs) {
					if lhsID, ok := s.Lhs[i].(*ast.Ident); ok && lhsID.Name == "_" {
						line := ws.Fset.Position(s.Pos()).Line
						if hasDirective(comments, line, "ignore-err", true) {
							ctx.suppress()
						} else {
							errVarBlanked[obj] = line
						}
						continue
					}
				}
				errVarUses[obj]++
			}
		case *ast.Ident:
			if obj := pkg.TypesInfo.Uses[s]; obj != nil && isErrorType(obj.Type()) {
				errVarUses[obj]++
			}
		}
		return true
	})
	for obj, line := range errVarBlanked {
		// Each `_ = err` also visited the Ident once in ast.Inspect; if total uses <= 1, err was never checked.
		if errVarUses[obj] <= 1 {
			ctx.add(Finding{
				Rule:    RuleErrIgnored,
				File:    relFile,
				Line:    line,
				Message: fmt.Sprintf("error variable %s is discarded via '_ = %s' without checking (handle it or add //goscope:ignore-err: <reason>)", obj.Name(), obj.Name()),
			})
		}
	}

	ast.Inspect(file, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.ExprStmt:
			if call, ok := stmt.X.(*ast.CallExpr); ok {
				checkCallIgnored(call, call.Pos(), "")
			}
		case *ast.DeferStmt:
			if stmt.Call != nil && !isIdiomaticDeferClose(stmt.Call) {
				checkCallIgnored(stmt.Call, stmt.Pos(), "defer ")
			}
		case *ast.GoStmt:
			if stmt.Call != nil {
				checkCallIgnored(stmt.Call, stmt.Pos(), "go ")
			}
		case *ast.ValueSpec:
			if len(stmt.Values) == 1 {
				if call, ok := stmt.Values[0].(*ast.CallExpr); ok && !isHarmlessBufferWrite(pkg, call) {
					if tv, ok := pkg.TypesInfo.Types[call]; ok && tv.Type != nil {
						for _, idx := range errorReturnIndices(tv.Type) {
							if idx < len(stmt.Names) && stmt.Names[idx].Name == "_" {
								line := ws.Fset.Position(stmt.Pos()).Line
								if hasDirective(comments, line, "ignore-err", true) {
									ctx.suppress()
									continue
								}
								ctx.add(Finding{
									Rule:    RuleErrIgnored,
									File:    relFile,
									Line:    line,
									Message: fmt.Sprintf("error return of %s is discarded via 'var _' (handle it or add //goscope:ignore-err: <reason>)", callLabel(call)),
								})
							}
						}
					}
				}
			} else {
				for i, val := range stmt.Values {
					call, ok := val.(*ast.CallExpr)
					if !ok || isHarmlessBufferWrite(pkg, call) {
						continue
					}
					if i < len(stmt.Names) && stmt.Names[i].Name == "_" {
						if tv, ok := pkg.TypesInfo.Types[call]; ok && tv.Type != nil && returnsError(tv.Type) {
							line := ws.Fset.Position(stmt.Pos()).Line
							if hasDirective(comments, line, "ignore-err", true) {
								ctx.suppress()
								continue
							}
							ctx.add(Finding{
								Rule:    RuleErrIgnored,
								File:    relFile,
								Line:    line,
								Message: fmt.Sprintf("error return of %s is discarded via 'var _' (handle it or add //goscope:ignore-err: <reason>)", callLabel(call)),
							})
						}
					}
				}
			}
		case *ast.AssignStmt:
			if len(stmt.Rhs) == 1 {
				call, ok := stmt.Rhs[0].(*ast.CallExpr)
				if !ok || isHarmlessBufferWrite(pkg, call) {
					return true
				}
				tv, ok := pkg.TypesInfo.Types[call]
				if !ok || tv.Type == nil {
					return true
				}
				for _, idx := range errorReturnIndices(tv.Type) {
					if idx < len(stmt.Lhs) {
						if id, ok := stmt.Lhs[idx].(*ast.Ident); ok && id.Name == "_" {
							line := ws.Fset.Position(stmt.Pos()).Line
							if hasDirective(comments, line, "ignore-err", true) {
								ctx.suppress()
								continue
							}
							ctx.add(Finding{
								Rule:    RuleErrIgnored,
								File:    relFile,
								Line:    line,
								Message: fmt.Sprintf("error return of %s is explicitly discarded via '_' (handle it or add //goscope:ignore-err: <reason>)", callLabel(call)),
							})
						}
					}
				}
			} else {
				for i, rhs := range stmt.Rhs {
					call, ok := rhs.(*ast.CallExpr)
					if !ok || isHarmlessBufferWrite(pkg, call) || i >= len(stmt.Lhs) {
						continue
					}
					if id, ok := stmt.Lhs[i].(*ast.Ident); ok && id.Name == "_" {
						if tv, ok := pkg.TypesInfo.Types[call]; ok && tv.Type != nil && returnsError(tv.Type) {
							line := ws.Fset.Position(stmt.Pos()).Line
							if hasDirective(comments, line, "ignore-err", true) {
								ctx.suppress()
								continue
							}
							ctx.add(Finding{
								Rule:    RuleErrIgnored,
								File:    relFile,
								Line:    line,
								Message: fmt.Sprintf("error return of %s is explicitly discarded via '_' (handle it or add //goscope:ignore-err: <reason>)", callLabel(call)),
							})
						}
					}
				}
			}
		}
		return true
	})
}

// Rule 3: typed-nil-iface
// Flags returning concrete typed nil pointers into interface return slots (including inside closures).
func checkTypedNilInterfaces(
	ws *loader.Workspace,
	pkg *packages.Package,
	file *ast.File,
	relFile string,
	comments map[int][]string,
	ctx checkerCtx,
) {
	inspectFuncBody := func(sig *types.Signature, body *ast.BlockStmt) {
		if sig == nil || sig.Results() == nil || sig.Results().Len() == 0 || body == nil {
			return
		}
		hasIfaceResult := false
		for i := range sig.Results().Len() {
			if _, isIface := sig.Results().At(i).Type().Underlying().(*types.Interface); isIface {
				hasIfaceResult = true
				break
			}
		}
		if !hasIfaceResult {
			return
		}

		// Track local concrete pointer vars: state is "nil" (definitely nil), "maybe" (conditionally assigned), "non-nil" (unconditionally assigned non-nil).
		const (
			ptrNil    = 1
			ptrMaybe  = 2
			ptrNonNil = 3
		)
		ptrState := make(map[types.Object]int)

		var walk func(node ast.Node, inConditional bool)
		walk = func(node ast.Node, inConditional bool) {
			if node == nil {
				return
			}
			switch s := node.(type) {
			case *ast.FuncLit:
				// Nested func literals are analyzed separately with their own return signature.
				return
			case *ast.BlockStmt:
				for _, st := range s.List {
					walk(st, inConditional)
				}
			case *ast.IfStmt:
				walk(s.Init, inConditional)
				// Check for address-of in condition (e.g. `if errors.As(err, &me)`) or explicit `if v == nil { return ... }`.
				clearAddressTaken(pkg, s.Cond, ptrState, ptrNonNil)
				if guarded := nilGuardedVar(pkg, s.Cond, s.Body); guarded != nil {
					ptrState[guarded] = ptrNonNil
				}
				walk(s.Body, true)
				walk(s.Else, true)
			case *ast.ForStmt:
				walk(s.Init, inConditional)
				walk(s.Body, true)
			case *ast.RangeStmt:
				walk(s.Body, true)
			case *ast.SwitchStmt:
				walk(s.Init, inConditional)
				walk(s.Body, true)
			case *ast.TypeSwitchStmt:
				walk(s.Init, inConditional)
				walk(s.Body, true)
			case *ast.SelectStmt:
				walk(s.Body, true)
			case *ast.CaseClause:
				for _, st := range s.Body {
					walk(st, true)
				}
			case *ast.CommClause:
				for _, st := range s.Body {
					walk(st, true)
				}
			case *ast.DeclStmt:
				if gd, ok := s.Decl.(*ast.GenDecl); ok {
					for _, sp := range gd.Specs {
						vs, ok := sp.(*ast.ValueSpec)
						if !ok {
							continue
						}
						for i, name := range vs.Names {
							o := pkg.TypesInfo.Defs[name]
							if o == nil {
								continue
							}
							if _, isPtr := o.Type().Underlying().(*types.Pointer); !isPtr {
								continue
							}
							if len(vs.Values) == 0 {
								ptrState[o] = ptrNil
							} else if i < len(vs.Values) {
								if isNilOrTypedNil(pkg, vs.Values[i]) {
									ptrState[o] = ptrNil
								} else if !inConditional {
									ptrState[o] = ptrNonNil
								}
							}
						}
					}
				}
			case *ast.ExprStmt:
				clearAddressTaken(pkg, s.X, ptrState, ptrNonNil)
			case *ast.AssignStmt:
				for _, rhs := range s.Rhs {
					clearAddressTaken(pkg, rhs, ptrState, ptrNonNil)
				}
				// Multi-return assignment (e.g. `s, err = load()`): treat assigned concrete ptr as unknown/non-nil.
				if len(s.Lhs) > 1 && len(s.Rhs) == 1 {
					for _, lhs := range s.Lhs {
						if id, ok := lhs.(*ast.Ident); ok {
							if o := pkg.TypesInfo.ObjectOf(id); o != nil {
								ptrState[o] = ptrNonNil
							}
						}
					}
					return
				}
				for i, lhs := range s.Lhs {
					id, ok := lhs.(*ast.Ident)
					if !ok || i >= len(s.Rhs) {
						continue
					}
					o := pkg.TypesInfo.ObjectOf(id)
					if o == nil {
						continue
					}
					if _, isPtr := o.Type().Underlying().(*types.Pointer); !isPtr {
						continue
					}
					if isNilOrTypedNil(pkg, s.Rhs[i]) {
						ptrState[o] = ptrNil
					} else if isGuaranteedNonNilExpr(s.Rhs[i]) {
						if inConditional {
							if ptrState[o] == ptrNil {
								ptrState[o] = ptrMaybe
							}
						} else {
							ptrState[o] = ptrNonNil
						}
					} else {
						// Unconditional call assignment (e.g. `p = load()`) is unknown, not statically nil.
						if !inConditional {
							ptrState[o] = ptrNonNil
						} else if ptrState[o] == ptrNil {
							ptrState[o] = ptrMaybe
						}
					}
				}
			case *ast.ReturnStmt:
				for i, expr := range s.Results {
					if i >= sig.Results().Len() {
						break
					}
					retType := sig.Results().At(i).Type()
					if _, isIface := retType.Underlying().(*types.Interface); !isIface {
						continue
					}
					line := ws.Fset.Position(expr.Pos()).Line

					// Case A: explicit typed nil conversion like `(*MyErr)(nil)`.
					if isExplicitTypedNil(pkg, expr) {
						if hasDirective(comments, line, "allow-typed-nil", true) {
							ctx.suppress()
							continue
						}
						ctx.add(Finding{
							Rule:    RuleTypedNilIface,
							File:    relFile,
							Line:    line,
							Message: fmt.Sprintf("returning explicit typed nil into interface %s (will evaluate != nil; return bare nil)", retType.String()),
						})
						continue
					}

					// Case B: concrete pointer variable that is nil or maybe-nil returned into interface.
					if id, ok := expr.(*ast.Ident); ok && id.Name != "nil" {
						if o := pkg.TypesInfo.Uses[id]; o != nil {
							st := ptrState[o]
							if st == ptrNil || st == ptrMaybe {
								if hasDirective(comments, line, "allow-typed-nil", true) {
									ctx.suppress()
									continue
								}
								detail := "may hold typed nil"
								if st == ptrNil {
									detail = "is always typed nil"
								}
								ctx.add(Finding{
									Rule:    RuleTypedNilIface,
									File:    relFile,
									Line:    line,
									Message: fmt.Sprintf("concrete pointer %s (%s) returned into interface %s (return bare nil when empty)", id.Name, detail, retType.String()),
								})
							}
						}
					}
				}
			}
		}

		walk(body, false)
	}

	ast.Inspect(file, func(n ast.Node) bool {
		switch fn := n.(type) {
		case *ast.FuncDecl:
			if fn.Body != nil {
				if obj := pkg.TypesInfo.Defs[fn.Name]; obj != nil {
					if sig, ok := obj.Type().(*types.Signature); ok {
						inspectFuncBody(sig, fn.Body)
					}
				}
			}
		case *ast.FuncLit:
			if fn.Body != nil {
				if tv, ok := pkg.TypesInfo.Types[fn.Type]; ok && tv.Type != nil {
					if sig, ok := tv.Type.(*types.Signature); ok {
						inspectFuncBody(sig, fn.Body)
					}
				}
			}
		}
		return true
	})
}

// Rule 4: switch-exhaustive
// Enforces exhaustiveness on module-defined enum switches (by constant value) and sealed-interface type switches.
func checkExhaustiveSwitches(
	ws *loader.Workspace,
	pkg *packages.Package,
	file *ast.File,
	relFile string,
	comments map[int][]string,
	idx *moduleIndex,
	ctx checkerCtx,
) {
	ast.Inspect(file, func(n ast.Node) bool {
		switch sw := n.(type) {
		case *ast.SwitchStmt:
			if sw.Tag == nil {
				return true
			}
			tv, ok := pkg.TypesInfo.Types[sw.Tag]
			if !ok || tv.Type == nil {
				return true
			}
			named, ok := types.Unalias(tv.Type).(*types.Named)
			if !ok {
				return true
			}
			members := idx.enumConsts[typeKey(named)]
			if len(members) < 2 {
				return true
			}
			line := ws.Fset.Position(sw.Pos()).Line
			if hasDirective(comments, line, "non-exhaustive", true) {
				ctx.suppress()
				return true
			}

			coveredVals := make(map[string]bool)
			defaultAllowsPartial := false
			for _, stmt := range sw.Body.List {
				cc, ok := stmt.(*ast.CaseClause)
				if !ok {
					continue
				}
				if cc.List == nil {
					if hasDirective(comments, ws.Fset.Position(cc.Pos()).Line, "non-exhaustive", true) {
						defaultAllowsPartial = true
						ctx.suppress()
					}
					continue
				}
				for _, expr := range cc.List {
					if ctv, ok := pkg.TypesInfo.Types[expr]; ok && ctv.Value != nil {
						coveredVals[ctv.Value.ExactString()] = true
					}
				}
			}
			if defaultAllowsPartial {
				return true
			}
			var missing []string
			for _, m := range members {
				// Never demand unexported enum constants defined in another package.
				if !m.exported && m.pkgPath != pkg.PkgPath {
					continue
				}
				if !coveredVals[m.value] {
					missing = append(missing, m.name)
				}
			}
			if len(missing) > 0 {
				ctx.add(Finding{
					Rule:    RuleSwitchExhaustive,
					File:    relFile,
					Line:    line,
					Message: fmt.Sprintf("switch on enum %s misses case(s): %s (handle all or mark //goscope:non-exhaustive: <reason>)", named.Obj().Name(), strings.Join(missing, ", ")),
				})
			}

		case *ast.TypeSwitchStmt:
			ifaceNamed := typeSwitchTarget(pkg, sw)
			if ifaceNamed == nil {
				return true
			}
			variants := idx.sealedImpls[typeKey(ifaceNamed)]
			if len(variants) < 2 {
				return true
			}
			line := ws.Fset.Position(sw.Pos()).Line
			if hasDirective(comments, line, "non-exhaustive", true) {
				ctx.suppress()
				return true
			}

			coveredVal := make(map[string]bool)
			coveredPtr := make(map[string]bool)
			defaultAllowsPartial := false
			for _, stmt := range sw.Body.List {
				cc, ok := stmt.(*ast.CaseClause)
				if !ok {
					continue
				}
				if cc.List == nil {
					if hasDirective(comments, ws.Fset.Position(cc.Pos()).Line, "non-exhaustive", true) {
						defaultAllowsPartial = true
						ctx.suppress()
					}
					continue
				}
				for _, expr := range cc.List {
					if tv, ok := pkg.TypesInfo.Types[expr]; ok && tv.Type != nil {
						t := types.Unalias(tv.Type)
						if ptr, ok := t.(*types.Pointer); ok {
							if n, ok := types.Unalias(ptr.Elem()).(*types.Named); ok {
								coveredPtr[typeKey(n)] = true
							}
						} else if n, ok := t.(*types.Named); ok {
							coveredVal[typeKey(n)] = true
						}
					}
				}
			}
			if defaultAllowsPartial {
				return true
			}
			var missing []string
			for _, v := range variants {
				vk := v.typeName.Pkg().Path() + "." + v.typeName.Name()
				if v.valueImpl {
					if !coveredVal[vk] && !coveredPtr[vk] {
						missing = append(missing, v.typeName.Name())
					}
				} else if v.pointerImpl {
					// Only *T satisfies the interface; matching value T alone is unreachable/wrong.
					if !coveredPtr[vk] {
						missing = append(missing, "*"+v.typeName.Name())
					}
				}
			}
			sort.Strings(missing)
			if len(missing) > 0 {
				ctx.add(Finding{
					Rule:    RuleSwitchExhaustive,
					File:    relFile,
					Line:    line,
					Message: fmt.Sprintf("type switch on sealed %s misses variant(s): %s", ifaceNamed.Obj().Name(), strings.Join(missing, ", ")),
				})
			}
		}
		return true
	})
}

// Rule 5: empty-test
// Detects AI reward-hacking tests: tests with zero reachable assertions, unnamed *testing.T,
// unconditional skips, no-op local helpers, or tautological constant comparisons.
func checkEmptyTests(
	ws *loader.Workspace,
	pkg *packages.Package,
	file *ast.File,
	relFile string,
	comments map[int][]string,
	ctx checkerCtx,
) {
	// Index same-package helper functions taking *testing.T so `noop(t)` cannot fool the checker.
	localFuncDecls := make(map[types.Object]*ast.FuncDecl)
	for _, f := range pkg.Syntax {
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				if obj := pkg.TypesInfo.Defs[fd.Name]; obj != nil {
					localFuncDecls[obj] = fd
				}
			}
		}
	}

	var helperCanFail func(obj types.Object, visiting map[types.Object]bool) bool
	helperCanFail = func(obj types.Object, visiting map[types.Object]bool) bool {
		if visiting[obj] {
			return false
		}
		fd, ok := localFuncDecls[obj]
		if !ok {
			// External assertion library (e.g. assert.Equal(t, ...), require.NoError(t, ...)).
			return true
		}
		// Helper constructor returning a test harness (e.g. `h := newHelper(t)`) delegates assertions to methods on h.
		if fd.Type.Results != nil && len(fd.Type.Results.List) > 0 {
			return true
		}
		visiting[obj] = true
		tName := testingTParamName(pkg, fd)
		if tName == "" {
			return false
		}
		return bodyHasReachableAssertion(pkg, fd.Body, tName, func(callee types.Object) bool {
			return helperCanFail(callee, visiting)
		})
	}

	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Body == nil || fd.Recv != nil {
			continue
		}
		if !strings.HasPrefix(fd.Name.Name, "Test") || fd.Name.Name == "TestMain" {
			continue
		}
		if !isTestFuncSignature(pkg, fd) {
			continue
		}

		line := ws.Fset.Position(fd.Pos()).Line
		if hasDirective(comments, line, "allow-empty-test", true) {
			ctx.suppress()
			continue
		}

		tParam := testingTParamName(pkg, fd)
		if tParam == "" || tParam == "_" {
			ctx.add(Finding{
				Rule:    RuleEmptyTest,
				File:    relFile,
				Line:    line,
				Message: fmt.Sprintf("%s ignores *testing.T parameter (cannot assert anything)", fd.Name.Name),
			})
			continue
		}

		// Detect top-level unconditional t.Skip / t.Skipf / t.SkipNow.
		for _, stmt := range fd.Body.List {
			if es, ok := stmt.(*ast.ExprStmt); ok {
				if call, ok := es.X.(*ast.CallExpr); ok && isTestingMethod(call, tParam, "Skip", "Skipf", "SkipNow") {
					ctx.add(Finding{
						Rule:    RuleEmptyTest,
						File:    relFile,
						Line:    ws.Fset.Position(call.Pos()).Line,
						Message: fmt.Sprintf("%s unconditionally calls %s.Skip (possible reward-hacked test)", fd.Name.Name, tParam),
					})
				}
			}
		}

		// Detect tautological constant comparisons in reachable code.
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if bin, ok := n.(*ast.BinaryExpr); ok && isTautologicalComparison(pkg, bin) {
				ctx.add(Finding{
					Rule:    RuleEmptyTest,
					File:    relFile,
					Line:    ws.Fset.Position(bin.Pos()).Line,
					Message: fmt.Sprintf("%s contains tautological constant comparison (always constant)", fd.Name.Name),
				})
			}
			return true
		})

		hasAssertion := bodyHasReachableAssertion(pkg, fd.Body, tParam, func(callee types.Object) bool {
			return helperCanFail(callee, make(map[types.Object]bool))
		})
		if !hasAssertion {
			ctx.add(Finding{
				Rule:    RuleEmptyTest,
				File:    relFile,
				Line:    line,
				Message: fmt.Sprintf("%s has no reachable assertions or failure checks (smoke-only test)", fd.Name.Name),
			})
		}
	}
}

func bodyHasReachableAssertion(pkg *packages.Package, body *ast.BlockStmt, tParam string, checkHelper func(types.Object) bool) bool {
	found := false
	activeT := map[string]bool{tParam: true}

	var walk func(node ast.Node)
	walk = func(node ast.Node) {
		if node == nil || found {
			return
		}
		switch x := node.(type) {
		case *ast.FuncLit:
			// Support subtest callbacks like `t.Run("x", func(st *testing.T) { st.Fatal() })`
			// and deferred recover checks like `defer func() { if recover() == nil { t.Fatal() } }()`.
			var added string
			if x.Type != nil && x.Type.Params != nil {
				for _, p := range x.Type.Params.List {
					if tv, ok := pkg.TypesInfo.Types[p.Type]; ok && tv.Type != nil && tv.Type.String() == "*testing.T" {
						if len(p.Names) == 1 && !activeT[p.Names[0].Name] {
							added = p.Names[0].Name
							activeT[added] = true
						}
					}
				}
			}
			walk(x.Body)
			if added != "" {
				delete(activeT, added)
			}
		case *ast.IfStmt:
			// Skip dead `if false { t.Fatal(...) }` branches.
			if isConstBool(pkg, x.Cond, false) {
				walk(x.Init)
				walk(x.Else)
				return
			}
			if isConstBool(pkg, x.Cond, true) {
				walk(x.Init)
				walk(x.Body)
				return
			}
			walk(x.Init)
			walk(x.Cond)
			walk(x.Body)
			walk(x.Else)
		case *ast.CallExpr:
			for tp := range activeT {
				if isTestingMethod(x, tp, "Error", "Errorf", "Fatal", "Fatalf", "Fail", "FailNow") {
					found = true
					return
				}
				if passesTestingT(pkg, x, tp) && !isTestingLogOrMeta(x, tp) {
					if callee := callTargetObj(pkg, x); callee != nil {
						if checkHelper(callee) {
							found = true
							return
						}
					} else {
						found = true
						return
					}
				}
			}
			if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "panic" {
				found = true
				return
			}
			for _, arg := range x.Args {
				walk(arg)
			}
			// Walk function literal called immediately (e.g. `defer func() { ... }()`).
			if fl, ok := x.Fun.(*ast.FuncLit); ok {
				walk(fl)
			}
		case *ast.BlockStmt:
			for _, st := range x.List {
				walk(st)
				if _, isRet := st.(*ast.ReturnStmt); isRet {
					break // Dead code after unconditional return.
				}
			}
		default:
			ast.Inspect(node, func(child ast.Node) bool {
				if child == node || found {
					return !found
				}
				switch child.(type) {
				case *ast.FuncLit, *ast.IfStmt, *ast.CallExpr, *ast.BlockStmt:
					walk(child)
					return false
				}
				return true
			})
		}
	}
	walk(body)
	return found
}

// buildLineComments stores individual raw comment texts per line (never concatenated loosely).
func buildLineComments(fset *token.FileSet, file *ast.File) map[int][]string {
	m := make(map[int][]string)
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			l := fset.Position(c.Pos()).Line
			m[l] = append(m[l], c.Text)
		}
	}
	return m
}

// parseDirectiveText matches ONLY explicit `//goscope:<name>` or `// goscope:<name>` directives.
// When requireReason is true, requires `: <reason>` with at least 3 non-space characters.
func parseDirectiveText(rawComment, name string, requireReason bool) bool {
	s := strings.TrimSpace(rawComment)
	if !strings.HasPrefix(s, "//") {
		return false
	}
	s = strings.TrimSpace(strings.TrimPrefix(s, "//"))
	prefix := "goscope:" + name
	if !strings.HasPrefix(s, prefix) {
		return false
	}
	rest := s[len(prefix):]
	if rest == "" {
		return !requireReason
	}
	// Must end at boundary (whitespace or ':'), not match a longer directive name.
	if rest[0] != ':' && rest[0] != ' ' && rest[0] != '\t' {
		return false
	}
	if !requireReason {
		return true
	}
	if rest[0] != ':' {
		return false
	}
	reason := strings.TrimSpace(rest[1:])
	return len(reason) >= 3
}

func hasDirective(comments map[int][]string, line int, name string, requireReason bool) bool {
	for _, c := range comments[line] {
		if parseDirectiveText(c, name, requireReason) {
			return true
		}
	}
	if line > 1 {
		for _, c := range comments[line-1] {
			if parseDirectiveText(c, name, requireReason) {
				return true
			}
		}
	}
	return false
}

func commentGroupHasDirective(cg *ast.CommentGroup, name string, requireReason bool) bool {
	if cg == nil {
		return false
	}
	for _, c := range cg.List {
		if parseDirectiveText(c.Text, name, requireReason) {
			return true
		}
	}
	return false
}

var errorType = types.Universe.Lookup("error").Type()

func isErrorType(t types.Type) bool {
	if t == nil {
		return false
	}
	return types.Identical(t, errorType) || types.Implements(t, errorType.Underlying().(*types.Interface))
}

func returnsError(t types.Type) bool {
	return len(errorReturnIndices(t)) > 0
}

func errorReturnIndices(t types.Type) []int {
	if t == nil {
		return nil
	}
	if tup, ok := t.(*types.Tuple); ok {
		var out []int
		for i := range tup.Len() {
			if isErrorType(tup.At(i).Type()) {
				out = append(out, i)
			}
		}
		return out
	}
	if isErrorType(t) {
		return []int{0}
	}
	return nil
}

func isHarmlessBufferWrite(pkg *packages.Package, call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	// Only the documented never-failing Write* methods on strings.Builder and bytes.Buffer.
	if tv, ok := pkg.TypesInfo.Types[sel.X]; ok && tv.Type != nil {
		ts := tv.Type.String()
		if ts == "strings.Builder" || ts == "*strings.Builder" || ts == "bytes.Buffer" || ts == "*bytes.Buffer" {
			switch sel.Sel.Name {
			case "Write", "WriteByte", "WriteRune", "WriteString":
				return true
			}
		}
	}
	// Standard fmt output to stdout, stderr, or in-memory buffers.
	if obj := pkg.TypesInfo.Uses[sel.Sel]; obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == "fmt" {
		switch sel.Sel.Name {
		case "Print", "Printf", "Println":
			return true
		case "Fprint", "Fprintf", "Fprintln":
			if len(call.Args) == 0 {
				return false
			}
			if tv, ok := pkg.TypesInfo.Types[call.Args[0]]; ok && tv.Type != nil {
				ts := tv.Type.String()
				if ts == "*strings.Builder" || ts == "*bytes.Buffer" {
					return true
				}
			}
			if argSel, ok := call.Args[0].(*ast.SelectorExpr); ok {
				if argObj := pkg.TypesInfo.Uses[argSel.Sel]; argObj != nil && argObj.Pkg() != nil && argObj.Pkg().Path() == "os" {
					if argSel.Sel.Name == "Stdout" || argSel.Sel.Name == "Stderr" {
						return true
					}
				}
			}
		}
	}
	return false
}

func callLabel(call *ast.CallExpr) string {
	switch f := call.Fun.(type) {
	case *ast.Ident:
		return f.Name + "()"
	case *ast.SelectorExpr:
		return f.Sel.Name + "()"
	default:
		return "call()"
	}
}

func isExplicitTypedNil(pkg *packages.Package, expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return false
	}
	// Must actually be a type conversion (e.g. `(*MyErr)(nil)`), NOT a function call `New(nil)`.
	funTV, ok := pkg.TypesInfo.Types[call.Fun]
	if !ok || !funTV.IsType() {
		return false
	}
	arg, ok := call.Args[0].(*ast.Ident)
	if !ok || arg.Name != "nil" {
		return false
	}
	if _, isIface := funTV.Type.Underlying().(*types.Interface); isIface {
		return false
	}
	return true
}

func isNilOrTypedNil(pkg *packages.Package, expr ast.Expr) bool {
	if id, ok := expr.(*ast.Ident); ok && id.Name == "nil" {
		return true
	}
	return isExplicitTypedNil(pkg, expr)
}

func isGuaranteedNonNilExpr(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.UnaryExpr:
		return e.Op == token.AND
	case *ast.CallExpr:
		if id, ok := e.Fun.(*ast.Ident); ok && id.Name == "new" {
			return true
		}
	}
	return false
}

func typeSwitchTarget(pkg *packages.Package, sw *ast.TypeSwitchStmt) *types.Named {
	var assertExpr *ast.TypeAssertExpr
	switch a := sw.Assign.(type) {
	case *ast.ExprStmt:
		assertExpr, _ = a.X.(*ast.TypeAssertExpr)
	case *ast.AssignStmt:
		if len(a.Rhs) == 1 {
			assertExpr, _ = a.Rhs[0].(*ast.TypeAssertExpr)
		}
	}
	if assertExpr == nil {
		return nil
	}
	tv, ok := pkg.TypesInfo.Types[assertExpr.X]
	if !ok || tv.Type == nil {
		return nil
	}
	named, _ := types.Unalias(tv.Type).(*types.Named)
	return named
}

func isTestFuncSignature(pkg *packages.Package, fd *ast.FuncDecl) bool {
	if fd.Type.Params == nil || len(fd.Type.Params.List) != 1 {
		return false
	}
	p := fd.Type.Params.List[0]
	if tv, ok := pkg.TypesInfo.Types[p.Type]; ok && tv.Type != nil {
		return tv.Type.String() == "*testing.T"
	}
	return false
}

func testingTParamName(pkg *packages.Package, fd *ast.FuncDecl) string {
	if fd.Type.Params == nil {
		return ""
	}
	for _, p := range fd.Type.Params.List {
		if tv, ok := pkg.TypesInfo.Types[p.Type]; ok && tv.Type != nil && tv.Type.String() == "*testing.T" {
			if len(p.Names) == 1 {
				return p.Names[0].Name
			}
			return ""
		}
	}
	return ""
}

func isTestingMethod(call *ast.CallExpr, tParam string, names ...string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok || id.Name != tParam {
		return false
	}
	for _, n := range names {
		if sel.Sel.Name == n {
			return true
		}
	}
	return false
}

func isTestingLogOrMeta(call *ast.CallExpr, tParam string) bool {
	return isTestingMethod(call, tParam, "Log", "Logf", "Helper", "Parallel", "TempDir", "Cleanup", "Name", "Setenv", "Context", "Skip", "Skipf", "SkipNow")
}

func passesTestingT(pkg *packages.Package, call *ast.CallExpr, tParam string) bool {
	if isTestingMethod(call, tParam, "Run") {
		return false
	}
	for _, arg := range call.Args {
		id, ok := arg.(*ast.Ident)
		if !ok || id.Name != tParam {
			continue
		}
		if tv, ok := pkg.TypesInfo.Types[arg]; ok && tv.Type != nil && tv.Type.String() == "*testing.T" {
			return true
		}
	}
	return false
}

func callTargetObj(pkg *packages.Package, call *ast.CallExpr) types.Object {
	switch f := call.Fun.(type) {
	case *ast.Ident:
		return pkg.TypesInfo.Uses[f]
	case *ast.SelectorExpr:
		return pkg.TypesInfo.Uses[f.Sel]
	default:
		return nil
	}
}

func isConstBool(pkg *packages.Package, expr ast.Expr, want bool) bool {
	if expr == nil {
		return false
	}
	tv, ok := pkg.TypesInfo.Types[expr]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.Bool {
		return false
	}
	return constant.BoolVal(tv.Value) == want
}

func isTautologicalComparison(pkg *packages.Package, bin *ast.BinaryExpr) bool {
	switch bin.Op {
	case token.EQL, token.NEQ, token.LSS, token.GTR, token.LEQ, token.GEQ:
	default:
		return false
	}
	// Never flag platform-conditional checks like `runtime.GOOS == "windows"` or `runtime.GOARCH == "arm64"`.
	if isRuntimePlatformConst(pkg, bin.X) || isRuntimePlatformConst(pkg, bin.Y) {
		return false
	}
	ltv, lok := pkg.TypesInfo.Types[bin.X]
	rtv, rok := pkg.TypesInfo.Types[bin.Y]
	if !lok || !rok || ltv.Value == nil || rtv.Value == nil {
		return false
	}
	return ltv.Value.Kind() != constant.Unknown && rtv.Value.Kind() != constant.Unknown
}

func isRuntimePlatformConst(pkg *packages.Package, expr ast.Expr) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	obj := pkg.TypesInfo.Uses[sel.Sel]
	if obj == nil || obj.Pkg() == nil || obj.Pkg().Path() != "runtime" {
		return false
	}
	return obj.Name() == "GOOS" || obj.Name() == "GOARCH"
}

func isGeneratedFile(file *ast.File) bool {
	if file == nil {
		return false
	}
	for _, cg := range file.Comments {
		if cg.Pos() > file.Package {
			break
		}
		for _, c := range cg.List {
			if strings.Contains(c.Text, "Code generated ") && strings.Contains(c.Text, "DO NOT EDIT.") {
				return true
			}
		}
	}
	return false
}

func isIdiomaticDeferClose(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "Close" && len(call.Args) == 0
}

func clearAddressTaken(pkg *packages.Package, node ast.Node, ptrState map[types.Object]int, nonNilState int) {
	if node == nil {
		return
	}
	ast.Inspect(node, func(n ast.Node) bool {
		u, ok := n.(*ast.UnaryExpr)
		if !ok || u.Op != token.AND {
			return true
		}
		if id, ok := u.X.(*ast.Ident); ok {
			if o := pkg.TypesInfo.Uses[id]; o != nil {
				ptrState[o] = nonNilState
			}
		}
		return true
	})
}

// nilGuardedVar recognizes `if v == nil { return ... }` so subsequent uses of v are known non-nil.
func nilGuardedVar(pkg *packages.Package, cond ast.Expr, body *ast.BlockStmt) types.Object {
	bin, ok := cond.(*ast.BinaryExpr)
	if !ok || bin.Op != token.EQL || body == nil || len(body.List) == 0 {
		return nil
	}
	if _, endsWithRet := body.List[len(body.List)-1].(*ast.ReturnStmt); !endsWithRet {
		return nil
	}
	if xid, ok := bin.X.(*ast.Ident); ok {
		if yid, ok := bin.Y.(*ast.Ident); ok && yid.Name == "nil" {
			return pkg.TypesInfo.Uses[xid]
		}
	}
	if yid, ok := bin.Y.(*ast.Ident); ok {
		if xid, ok := bin.X.(*ast.Ident); ok && xid.Name == "nil" {
			return pkg.TypesInfo.Uses[yid]
		}
	}
	return nil
}
