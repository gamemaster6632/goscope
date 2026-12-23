package kernel

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/types"
	"sort"
	"strconv"
	"strings"
)

// Canonizer serializes typed syntax into a form invariant under formatting, comments,
// redundant parentheses, constant spelling, import aliases, and renaming of locals.
//
//goscope:partial
type Canonizer struct {
	m    *Module
	info *types.Info
	// Local names a local variable; nil numbers locals by first appearance.
	Local func(*types.Var) string
	seen  map[*types.Var]string
}

// NewCanonizer returns a serializer over one package's type information.
func (m *Module) NewCanonizer(info *types.Info) *Canonizer {
	return &Canonizer{m: m, info: info, seen: make(map[*types.Var]string)}
}

// IsLocalVar reports whether obj is a parameter, result, or function-local variable.
func IsLocalVar(obj types.Object) (*types.Var, bool) {
	v, ok := obj.(*types.Var)
	if !ok || v.IsField() || (v.Pkg() != nil && v.Parent() == v.Pkg().Scope()) {
		return nil, false
	}
	return v, true
}

// String serializes n. Every node contributes its kind, operator, and child structure.
func (c *Canonizer) String(n ast.Node) string {
	var b strings.Builder
	c.write(&b, n)
	return b.String()
}

func (c *Canonizer) write(b *strings.Builder, root ast.Node) {
	if root == nil {
		return
	}
	ast.Inspect(root, func(n ast.Node) bool {
		if n == nil {
			b.WriteByte(')')
			return true
		}
		switch x := n.(type) {
		case *ast.CommentGroup, *ast.Comment:
			return false
		case *ast.ParenExpr:
			c.write(b, x.X)
			return false
		case ast.Expr:
			if tv, ok := c.info.Types[x]; ok && tv.Value != nil && tv.Type != nil {
				fmt.Fprintf(b, " const(%s:%s)", tv.Value.ExactString(), c.m.TypeString(tv.Type))
				return false
			}
			if id, ok := x.(*ast.Ident); ok {
				b.WriteByte(' ')
				b.WriteString(c.ident(id))
				return false
			}
		}
		b.WriteByte('(')
		b.WriteString(strings.TrimPrefix(fmt.Sprintf("%T", n), "*ast."))
		c.attributes(b, n)
		return true
	})
}

// attributes records the token fields and child-slot occupancy that the child list alone loses.
func (c *Canonizer) attributes(b *strings.Builder, n ast.Node) {
	switch x := n.(type) {
	case *ast.BasicLit:
		fmt.Fprintf(b, " %s %s", x.Kind, x.Value)
	case *ast.BinaryExpr:
		fmt.Fprintf(b, " %s", x.Op)
	case *ast.UnaryExpr:
		fmt.Fprintf(b, " %s", x.Op)
	case *ast.AssignStmt:
		fmt.Fprintf(b, " %s %d", x.Tok, len(x.Lhs))
	case *ast.IncDecStmt:
		fmt.Fprintf(b, " %s", x.Tok)
	case *ast.BranchStmt:
		fmt.Fprintf(b, " %s %t", x.Tok, x.Label != nil)
	case *ast.GenDecl:
		fmt.Fprintf(b, " %s", x.Tok)
	case *ast.RangeStmt:
		fmt.Fprintf(b, " %s %t %t", x.Tok, x.Key != nil, x.Value != nil)
	case *ast.ForStmt:
		fmt.Fprintf(b, " %t %t %t", x.Init != nil, x.Cond != nil, x.Post != nil)
	case *ast.IfStmt:
		fmt.Fprintf(b, " %t %t", x.Init != nil, x.Else != nil)
	case *ast.SwitchStmt:
		fmt.Fprintf(b, " %t %t", x.Init != nil, x.Tag != nil)
	case *ast.TypeSwitchStmt:
		fmt.Fprintf(b, " %t", x.Init != nil)
	case *ast.CaseClause:
		fmt.Fprintf(b, " %d %t", len(x.List), x.List == nil)
	case *ast.CommClause:
		fmt.Fprintf(b, " %t", x.Comm != nil)
	case *ast.SliceExpr:
		fmt.Fprintf(b, " %t %t %t", x.Low != nil, x.High != nil, x.Max != nil)
	case *ast.ChanType:
		fmt.Fprintf(b, " %d", x.Dir)
	case *ast.CallExpr:
		fmt.Fprintf(b, " %t", x.Ellipsis.IsValid())
	case *ast.CompositeLit:
		fmt.Fprintf(b, " %t", x.Type != nil)
	case *ast.Field:
		fmt.Fprintf(b, " %d %t", len(x.Names), x.Tag != nil)
	case *ast.ValueSpec:
		fmt.Fprintf(b, " %d %t", len(x.Names), x.Type != nil)
	case *ast.TypeSpec:
		fmt.Fprintf(b, " %t %t", x.TypeParams != nil, x.Assign.IsValid())
	case *ast.FuncType:
		fmt.Fprintf(b, " %t %t", x.TypeParams != nil, x.Results != nil)
	case *ast.FuncDecl:
		fmt.Fprintf(b, " %t", x.Recv != nil)
	}
}

func (c *Canonizer) ident(id *ast.Ident) string {
	if id.Name == "_" {
		return "_"
	}
	obj := c.info.ObjectOf(id)
	if obj == nil {
		return "sym:" + id.Name
	}
	if v, ok := IsLocalVar(obj); ok {
		if c.Local != nil {
			return c.Local(v)
		}
		name, ok := c.seen[v]
		if !ok {
			name = "%" + strconv.Itoa(len(c.seen))
			c.seen[v] = name
		}
		return name
	}
	switch o := obj.(type) {
	case *types.Var:
		if o.IsField() {
			return "." + o.Name()
		}
	case *types.PkgName:
		return "pkg:" + o.Imported().Path()
	case *types.Func:
		return "func:" + c.short(FuncKey(o))
	case *types.TypeName:
		return "type:" + c.m.TypeString(o.Type())
	case *types.Nil:
		return "nil"
	case *types.Label:
		return "label:" + o.Name()
	case *types.Builtin, *types.Const:
	}
	if obj.Pkg() == nil {
		return "u:" + obj.Name()
	}
	return "g:" + c.short(obj.Pkg().Path()+"."+obj.Name())
}

func (c *Canonizer) short(key string) string {
	return strings.TrimPrefix(key, c.m.ModPath+"/")
}

// Digest is the hex SHA-256 of a canonical string.
func Digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// Leaf describes an elided function by content.
//
//goscope:partial
type Leaf struct {
	ID       string
	Key      string
	Role     Role
	Hash     string // full digest of the body and every module function it reaches
	Lines    int
	Branches int
}

// LeafInfo hashes the function together with its transitive module dependencies.
func (m *Module) LeafInfo(key string) (Leaf, bool) {
	f := m.funcs[key]
	if f == nil {
		return Leaf{}, false
	}
	var b strings.Builder
	b.WriteString(m.funcCanon(f))
	for _, dep := range m.Reachable(key) {
		if d := m.funcs[dep]; d != nil && dep != key {
			b.WriteString("\n" + d.ID() + "=" + m.funcCanon(d))
		}
	}
	leaf := Leaf{ID: f.ID(), Key: key, Role: m.Role(f.Pkg.PkgPath), Hash: Digest(b.String())}
	leaf.Lines = m.Fset.Position(f.Decl.End()).Line - m.Fset.Position(f.Decl.Pos()).Line + 1
	ast.Inspect(f.Decl, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt:
			leaf.Branches++
		case *ast.CaseClause:
			if x.List != nil {
				leaf.Branches++
			}
		}
		return true
	})
	return leaf, true
}

func (m *Module) funcCanon(f *Func) string {
	c := m.NewCanonizer(f.Pkg.TypesInfo)
	var b strings.Builder
	b.WriteString(c.String(f.Decl))
	if f.Decl.Doc != nil {
		for _, line := range f.Decl.Doc.List {
			if strings.Contains(line.Text, "goscope:") {
				b.WriteString(" " + strings.Join(strings.Fields(line.Text), " "))
			}
		}
	}
	return b.String()
}

// Reachable returns the keys of module functions referenced transitively by key, sorted.
func (m *Module) Reachable(key string) []string {
	seen := map[string]bool{key: true}
	queue := []string{key}
	add := func(k string) {
		if m.funcs[k] != nil && !seen[k] {
			seen[k] = true
			queue = append(queue, k)
		}
	}
	for i := 0; i < len(queue); i++ {
		f := m.funcs[queue[i]]
		if f == nil || f.Decl.Body == nil {
			continue
		}
		info := f.Pkg.TypesInfo
		ast.Inspect(f.Decl.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				fn, ok := info.Uses[x].(*types.Func)
				if !ok {
					return true
				}
				add(FuncKey(fn))
				if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
					if sum := m.SumOf(sig.Recv().Type()); sum != nil {
						for _, v := range sum.Variants {
							add(v.Pkg().Path() + ".(" + v.Name() + ")." + fn.Name())
						}
					}
				}
			case ast.Expr:
				// Formatting verbs invoke these methods implicitly.
				if tv, ok := info.Types[x]; ok && tv.Type != nil {
					for _, fn := range m.ImplicitMethods(tv.Type) {
						add(FuncKey(fn))
					}
				}
			}
			return true
		})
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		if k != key {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}
