package kernel

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/packages"
)

// ReadOnlyTables proves the same exception for pure-leaf and no-mutable-global.
// Only unexported arrays of scalars with literal, constant contents qualify.
// All other packages can obtain at most a copy of such a value.
func ReadOnlyTables(p *packages.Package) map[types.Object]bool {
	if p.TypesInfo == nil || len(p.Errors) != 0 || len(p.OtherFiles) != 0 || len(p.Syntax) != len(p.CompiledGoFiles) {
		return nil
	}
	for _, path := range p.IgnoredFiles {
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			return nil
		}
	}
	tables := make(map[types.Object]bool)
	for _, init := range p.TypesInfo.InitOrder {
		if len(init.Lhs) != 1 {
			continue
		}
		v := init.Lhs[0]
		if v.Exported() || v.Name() == "_" {
			continue
		}
		if _, ok := types.Unalias(v.Type()).(*types.Array); ok && constantTable(p.TypesInfo, init.Rhs) {
			tables[v] = true
		}
	}
	if len(tables) == 0 {
		return nil
	}

	// Trace storage, not arbitrary identifiers inside an expression. For
	// example, dst[lookup[i]] = x only writes dst. Reject even unused aliases.
	reject := func(e ast.Expr) {
		for e != nil {
			switch x := unparen(e).(type) {
			case *ast.IndexExpr:
				e = x.X
			case *ast.Ident:
				delete(tables, p.TypesInfo.Uses[x])
				return
			default:
				return
			}
		}
	}
	for _, file := range p.Syntax {
		for n := range ast.Preorder(file) {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for _, lhs := range x.Lhs {
					reject(lhs)
				}
			case *ast.RangeStmt:
				reject(x.Key)
				reject(x.Value)
			case *ast.IncDecStmt:
				reject(x.X)
			case *ast.UnaryExpr:
				if x.Op == token.AND {
					reject(x.X)
				}
			case *ast.SliceExpr:
				reject(x.X)
			}
		}
	}
	return tables
}

// Exclude defined array and element types (implicit pointer-receiver calls),
// references, and even empty literals of those types.
func constantTable(info *types.Info, e ast.Expr) bool {
	lit, ok := unparen(e).(*ast.CompositeLit)
	if !ok {
		return false
	}
	t := types.Unalias(info.TypeOf(lit))
	for {
		a, ok := t.(*types.Array)
		if !ok {
			break
		}
		t = types.Unalias(a.Elem())
	}
	b, ok := t.(*types.Basic)
	if !ok || b.Kind() == types.UnsafePointer || b.Kind() == types.Uintptr || b.Kind() == types.Invalid {
		return false
	}
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			// Array literal indices are constants by the Go type checker.
			elt = kv.Value
		}
		if info.Types[elt].Value == nil && !constantTable(info, elt) {
			return false
		}
	}
	return true
}
