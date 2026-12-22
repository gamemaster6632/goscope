package outline

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/printer"
	"go/token"
	"sort"
	"strings"

	"github.com/local/goscope/internal/budget"
	"github.com/local/goscope/internal/loader"
	"golang.org/x/tools/go/packages"
)

// Options configures API outline rendering.
//goscope:partial
type Options struct {
	IncludeUnexported bool
	MaxBytes          int
}

// Render builds a token-efficient outline of every loaded package (types, fields,
// interfaces, and function signatures — never function bodies).
func Render(ws *loader.Workspace, opts Options) string {
	bw := budget.New(opts.MaxBytes)
	pkgs := ws.EffectivePackages()

	if len(pkgs) == 0 {
		bw.Line("NO_PACKAGES")
		return bw.String()
	}

	for _, pkg := range pkgs {
		if len(pkg.Syntax) == 0 {
			continue
		}
		header := fmt.Sprintf("PKG %s (%s) [%d files]", pkg.PkgPath, pkg.Name, len(pkg.Syntax))
		if !bw.Line(header) {
			break
		}

		// Report load/type errors concisely if present.
		for _, e := range pkg.Errors {
			if !bw.Linef("  !ERR %s", e.Error()) {
				return bw.String()
			}
		}

		var lines []string
		for _, file := range pkg.Syntax {
			for _, decl := range file.Decls {
				switch d := decl.(type) {
				case *ast.GenDecl:
					lines = append(lines, formatGenDecl(ws, d, opts.IncludeUnexported)...)
				case *ast.FuncDecl:
					if line := formatFuncDecl(ws, d, opts.IncludeUnexported); line != "" {
						lines = append(lines, line)
					}
				}
			}
		}
		sort.Strings(lines)
		for idx, l := range lines {
			if !bw.Line("  " + l) {
				bw.Skip(len(lines) - idx - 1)
				// Also count remaining packages' declarations approximately.
				for _, rem := range pkgs {
					if rem.PkgPath > pkg.PkgPath {
						bw.Skip(len(rem.Syntax))
					}
				}
				return bw.String()
			}
		}
	}

	return bw.String()
}

func formatGenDecl(ws *loader.Workspace, d *ast.GenDecl, includeUnexported bool) []string {
	var out []string
	for _, spec := range d.Specs {
		switch s := spec.(type) {
		case *ast.TypeSpec:
			if !includeUnexported && !s.Name.IsExported() {
				continue
			}
			pos := ws.PosString(s.Pos())
			out = append(out, fmt.Sprintf("type %s %s  // %s", formatTypeName(ws.Fset, s), formatTypeExpr(ws.Fset, s.Type, includeUnexported), pos))
		case *ast.ValueSpec:
			kind := "var"
			if d.Tok == token.CONST {
				kind = "const"
			}
			var names []string
			for _, n := range s.Names {
				if n.Name == "_" {
					continue
				}
				if !includeUnexported && !n.IsExported() {
					continue
				}
				names = append(names, n.Name)
			}
			if len(names) == 0 {
				continue
			}
			typ := ""
			if s.Type != nil {
				typ = " " + exprString(ws.Fset, s.Type)
			}
			out = append(out, fmt.Sprintf("%s %s%s  // %s", kind, strings.Join(names, ", "), typ, ws.PosString(s.Pos())))
		}
	}
	return out
}

func formatFuncDecl(ws *loader.Workspace, d *ast.FuncDecl, includeUnexported bool) string {
	if !includeUnexported && !d.Name.IsExported() {
		return ""
	}
	// Clone signature without body.
	sig := &ast.FuncDecl{
		Doc:  nil,
		Recv: d.Recv,
		Name: d.Name,
		Type: d.Type,
		Body: nil,
	}
	return fmt.Sprintf("%s  // %s", exprString(ws.Fset, sig), ws.PosString(d.Pos()))
}

func formatTypeName(fset *token.FileSet, ts *ast.TypeSpec) string {
	if ts.TypeParams == nil || len(ts.TypeParams.List) == 0 {
		return ts.Name.Name
	}
	var params []string
	for _, f := range ts.TypeParams.List {
		var ns []string
		for _, n := range f.Names {
			ns = append(ns, n.Name)
		}
		params = append(params, strings.Join(ns, ", ")+" "+exprString(fset, f.Type))
	}
	return fmt.Sprintf("%s[%s]", ts.Name.Name, strings.Join(params, ", "))
}

func formatTypeExpr(fset *token.FileSet, expr ast.Expr, includeUnexported bool) string {
	switch t := expr.(type) {
	case *ast.StructType:
		var fields []string
		if t.Fields != nil {
			for _, f := range t.Fields.List {
				ft := exprString(fset, f.Type)
				if len(f.Names) == 0 {
					fields = append(fields, ft)
					continue
				}
				for _, n := range f.Names {
					if !includeUnexported && !n.IsExported() {
						continue
					}
					fields = append(fields, n.Name+" "+ft)
				}
			}
		}
		return "struct{" + strings.Join(fields, "; ") + "}"
	case *ast.InterfaceType:
		var methods []string
		if t.Methods != nil {
			for _, m := range t.Methods.List {
				mt := exprString(fset, m.Type)
				if len(m.Names) == 0 {
					methods = append(methods, mt)
					continue
				}
				for _, n := range m.Names {
					if !includeUnexported && !n.IsExported() {
						continue
					}
					mt = strings.TrimPrefix(mt, "func")
					methods = append(methods, n.Name+mt)
				}
			}
		}
		return "interface{" + strings.Join(methods, "; ") + "}"
	default:
		return exprString(fset, expr)
	}
}

func exprString(fset *token.FileSet, node any) string {
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, fset, node); err != nil {
		return "<expr>"
	}
	s := buf.String()
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.Join(strings.Fields(s), " ")
	return s
}

// PackageNames returns sorted package import paths for summary headers.
func PackageNames(pkgs []*packages.Package) []string {
	out := make([]string, 0, len(pkgs))
	for _, p := range pkgs {
		out = append(out, p.PkgPath)
	}
	sort.Strings(out)
	return out
}
