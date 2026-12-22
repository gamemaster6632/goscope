package slice

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"sort"
	"strings"

	"github.com/local/goscope/internal/budget"
	"github.com/local/goscope/internal/impact"
	"github.com/local/goscope/internal/loader"
	"golang.org/x/tools/go/packages"
)

// Options configures surgical declaration extraction.
//goscope:partial
type Options struct {
	MaxBytes    int
	IncludeDeps bool
}

// Render extracts ONLY the exact AST declaration (doc + signature + body) for target,
// avoiding full-file reads while preserving exact line numbers and internal callees.
func Render(ws *loader.Workspace, target string, opts Options) (string, error) {
	obj, err := impact.ResolveTarget(ws, target)
	if err != nil {
		return "", err
	}

	pkg, file := ws.FileForPos(obj.Pos())
	if pkg == nil || file == nil {
		return "", fmt.Errorf("source file not found for %s", obj.Name())
	}

	pos := ws.Fset.Position(obj.Pos())
	decl, startLine, endLine := findEnclosingDecl(ws.Fset, file, obj.Pos())
	if decl == nil {
		return "", fmt.Errorf("declaration AST node not found at %s:%d", ws.RelPath(pos.Filename), pos.Line)
	}

	bw := budget.New(opts.MaxBytes)
	rel := ws.RelPath(pos.Filename)
	bw.Linef("SLICE %s @ %s:%d-%d (%d lines)", obj.Name(), rel, startLine, endLine, endLine-startLine+1)

	for ln := startLine; ln <= endLine; ln++ {
		if !bw.Linef("%4d: %s", ln, rawLine(ws, pos.Filename, ln)) {
			return bw.String(), nil
		}
	}

	if opts.IncludeDeps && pkg.TypesInfo != nil {
		deps := collectInternalDeps(ws, pkg, decl, obj)
		if len(deps) > 0 {
			bw.Line("USES_INTERNAL: " + strings.Join(deps, ", "))
		}
	}

	return bw.String(), nil
}

func findEnclosingDecl(fset *token.FileSet, file *ast.File, pos token.Pos) (ast.Node, int, int) {
	for _, decl := range file.Decls {
		if pos < decl.Pos() || pos > decl.End() {
			continue
		}
		switch d := decl.(type) {
		case *ast.FuncDecl:
			startPos := d.Pos()
			if d.Doc != nil {
				startPos = d.Doc.Pos()
			}
			return d, fset.Position(startPos).Line, fset.Position(d.End()).Line
		case *ast.GenDecl:
			// Prefer the specific spec if part of a grouped block.
			if len(d.Specs) > 1 {
				for _, spec := range d.Specs {
					if pos >= spec.Pos() && pos <= spec.End() {
						startPos := spec.Pos()
						if ts, ok := spec.(*ast.TypeSpec); ok && ts.Doc != nil {
							startPos = ts.Doc.Pos()
						}
						if vs, ok := spec.(*ast.ValueSpec); ok && vs.Doc != nil {
							startPos = vs.Doc.Pos()
						}
						return spec, fset.Position(startPos).Line, fset.Position(spec.End()).Line
					}
				}
			}
			startPos := d.Pos()
			if d.Doc != nil {
				startPos = d.Doc.Pos()
			}
			return d, fset.Position(startPos).Line, fset.Position(d.End()).Line
		}
	}
	return nil, 0, 0
}

func collectInternalDeps(ws *loader.Workspace, pkg *packages.Package, node ast.Node, self types.Object) []string {
	seen := make(map[string]bool)
	var out []string

	ast.Inspect(node, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		used := pkg.TypesInfo.Uses[id]
		if used == nil || used == self || used.Pkg() == nil {
			return true
		}
		if !ws.IsInModule(used.Pkg().Path()) {
			return true
		}
		switch o := used.(type) {
		case *types.Func, *types.TypeName:
			relPkg := strings.TrimPrefix(o.Pkg().Path(), ws.ModPath+"/")
			label := fmt.Sprintf("%s.%s", relPkg, o.Name())
			if !seen[label] {
				seen[label] = true
				out = append(out, label)
			}
		}
		return true
	})

	sort.Strings(out)
	return out
}

func rawLine(ws *loader.Workspace, absFile string, line int) string {
	snips := ws.Snippet(filepath.Clean(absFile), line, 0)
	if len(snips) == 0 {
		return ""
	}
	// Snippet formats ">  42: code"; strip the 7-char prefix.
	s := snips[0]
	if idx := strings.Index(s, ": "); idx >= 0 {
		return s[idx+2:]
	}
	return s
}
