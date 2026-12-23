package kernel

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/types/typeutil"
)

// pureType rejects channel-bearing type declarations in pure packages.
func (c *checker) pureType(ts *ast.TypeSpec) {
	ast.Inspect(ts.Type, func(n ast.Node) bool {
		if ct, ok := n.(*ast.ChanType); ok {
			c.fail(ct.Pos(), "channel type in pure package")
		}
		return true
	})
}

// pureFunc verifies a leaf: no ports, I/O, globals, concurrency, aborts, or caller-visible mutation.
func (c *checker) pureFunc(d *ast.FuncDecl) {
	obj, ok := c.info.Defs[d.Name].(*types.Func)
	if !ok {
		c.fail(d.Pos(), "unresolved function %s", d.Name.Name)
		return
	}
	c.funcID = c.m.Rel(c.pkg.PkgPath) + "." + strings.TrimPrefix(FuncKey(obj), c.pkg.PkgPath+".")
	if d.Name.Name == "init" && d.Recv == nil {
		c.fail(d.Pos(), "init() is an implicit effect")
	}
	if d.Body == nil {
		c.fail(d.Pos(), "function %s has no Go body and cannot be verified", d.Name.Name)
		return
	}
	sig, ok := obj.Type().(*types.Signature)
	if !ok {
		return
	}
	inputs := make(map[types.Object]bool)
	if r := sig.Recv(); r != nil {
		inputs[r] = true
	}
	for i := range sig.Params().Len() {
		p := sig.Params().At(i)
		inputs[p] = true
		if c.m.IsCapability(p.Type()) {
			c.fail(d.Pos(), "pure function takes capability %s (ports belong in logic packages)", p.Name())
		}
		if _, isChan := p.Type().Underlying().(*types.Chan); isChan {
			c.fail(d.Pos(), "pure function takes a channel")
		}
	}
	tainted := c.aliasClosure(d.Body, inputs)
	closures := closureVars(c.info, d.Body)
	buffers := localPrintBuffers(c.info, d.Body)

	ast.Inspect(d.Body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.GoStmt:
			c.fail(s.Pos(), "go in pure package")
		case *ast.SelectStmt:
			c.fail(s.Pos(), "select in pure package")
		case *ast.SendStmt:
			c.fail(s.Pos(), "channel send in pure package")
		case *ast.ChanType:
			c.fail(s.Pos(), "channel type in pure package")
		case *ast.UnaryExpr:
			if s.Op == token.ARROW {
				c.fail(s.Pos(), "channel receive in pure package")
			}
		case *ast.AssignStmt:
			for _, l := range s.Lhs {
				c.pureWrite(l, tainted)
			}
		case *ast.IncDecStmt:
			c.pureWrite(s.X, tainted)
		case *ast.RangeStmt:
			if tv, ok := c.info.Types[s.X]; ok && tv.Type != nil {
				if _, isFunc := tv.Type.Underlying().(*types.Signature); isFunc {
					c.fail(s.Pos(), "range over a function iterator is dynamic dispatch")
				}
			}
		case *ast.Ident:
			if v, ok := c.info.Uses[s].(*types.Var); ok && v.Pkg() != nil && v.Parent() == v.Pkg().Scope() && !IsSentinelVar(v) && !c.tables[v] {
				c.fail(s.Pos(), "pure function reads or writes global %s", v.Name())
			}
		case *ast.CallExpr:
			c.pureCallSite(s, tainted, closures, buffers)
		}
		return true
	})
}

func (c *checker) pureWrite(lhs ast.Expr, tainted map[types.Object]bool) {
	root, shared := c.writeRoot(lhs)
	if root != nil && shared && tainted[root] {
		c.fail(lhs.Pos(), "%s mutates caller-visible state reached from a parameter (copy first)", types.ExprString(lhs))
	}
}

// writeRoot returns the base variable of an l-value and whether the path crosses a reference.
func (c *checker) writeRoot(e ast.Expr) (types.Object, bool) {
	shared := false
	for {
		switch x := unparen(e).(type) {
		case *ast.Ident:
			return c.info.ObjectOf(x), shared
		case *ast.StarExpr:
			shared, e = true, x.X
		case *ast.IndexExpr:
			if tv, ok := c.info.Types[x.X]; ok && tv.Type != nil {
				if _, isArr := tv.Type.Underlying().(*types.Array); !isArr {
					shared = true
				}
			}
			e = x.X
		case *ast.SliceExpr:
			shared, e = true, x.X
		case *ast.SelectorExpr:
			if s := c.info.Selections[x]; s == nil {
				return c.info.Uses[x.Sel], shared
			} else if s.Indirect() {
				shared = true
			}
			e = x.X
		case *ast.UnaryExpr:
			e = x.X
		default:
			return nil, shared
		}
	}
}

// aliasClosure finds every local that may share memory with a parameter or receiver.
func (c *checker) aliasClosure(body *ast.BlockStmt, inputs map[types.Object]bool) map[types.Object]bool {
	tainted := make(map[types.Object]bool, len(inputs))
	for o := range inputs {
		tainted[o] = true
	}
	for changed := true; changed; {
		changed = false
		taint := func(lhs ast.Expr, rhs ast.Expr) {
			id, ok := lhs.(*ast.Ident)
			if !ok {
				return
			}
			obj := c.info.ObjectOf(id)
			if obj == nil || tainted[obj] || !hasReference(obj.Type(), make(map[types.Type]bool)) {
				return
			}
			if root, _ := c.writeRoot(rhs); root != nil && tainted[root] {
				tainted[obj] = true
				changed = true
			}
		}
		ast.Inspect(body, func(n ast.Node) bool {
			switch s := n.(type) {
			case *ast.AssignStmt:
				if len(s.Lhs) == len(s.Rhs) {
					for i := range s.Lhs {
						taint(s.Lhs[i], s.Rhs[i])
					}
				}
			case *ast.ValueSpec:
				if len(s.Names) == len(s.Values) {
					for i := range s.Names {
						taint(s.Names[i], s.Values[i])
					}
				}
			case *ast.RangeStmt:
				if s.Value != nil {
					taint(s.Value, s.X)
				}
			}
			return true
		})
	}
	return tainted
}

func hasReference(t types.Type, seen map[types.Type]bool) bool {
	if seen[t] {
		return false
	}
	seen[t] = true
	switch u := t.Underlying().(type) {
	case *types.Pointer, *types.Slice, *types.Map, *types.Interface, *types.Signature, *types.Chan:
		return !IsError(t)
	case *types.Struct:
		for i := range u.NumFields() {
			if hasReference(u.Field(i).Type(), seen) {
				return true
			}
		}
	case *types.Array:
		return hasReference(u.Elem(), seen)
	}
	return false
}

// closureVars returns locals only ever bound to function literals, whose bodies are walked in place.
func closureVars(info *types.Info, body *ast.BlockStmt) map[types.Object]bool {
	lit := make(map[types.Object]bool)
	other := make(map[types.Object]bool)
	ast.Inspect(body, func(n ast.Node) bool {
		s, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for i, l := range s.Lhs {
			id, ok := l.(*ast.Ident)
			if !ok {
				continue
			}
			obj := info.ObjectOf(id)
			if obj == nil {
				continue
			}
			if len(s.Lhs) == len(s.Rhs) {
				if _, isLit := unparen(s.Rhs[i]).(*ast.FuncLit); isLit {
					lit[obj] = true
					continue
				}
			}
			other[obj] = true
		}
		return true
	})
	for o := range other {
		delete(lit, o)
	}
	return lit
}

func isFprint(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != "fmt" {
		return false
	}
	switch fn.Name() {
	case "Fprint", "Fprintf", "Fprintln":
		return true
	}
	return false
}

func bufferAddress(call *ast.CallExpr) (*ast.UnaryExpr, *ast.Ident) {
	if len(call.Args) > 0 {
		if addr, ok := unparen(call.Args[0]).(*ast.UnaryExpr); ok && addr.Op == token.AND {
			id, _ := unparen(addr.X).(*ast.Ident)
			return addr, id
		}
	}
	return nil, nil
}

// A local Buffer can still share a caller's backing store (e.g. b := *arg).
// Prove that it starts empty, is never replaced, and its address is only
// taken as the direct writer argument of fmt.Fprint*.
func localPrintBuffers(info *types.Info, body *ast.BlockStmt) map[types.Object]bool {
	buffers := make(map[types.Object]bool)
	writers := make(map[*ast.UnaryExpr]bool)
	bind := func(lhs ast.Expr, i, count int, rhs []ast.Expr) {
		id, ok := unparen(lhs).(*ast.Ident)
		if !ok {
			return
		}
		v, ok := info.Defs[id].(*types.Var)
		if !ok {
			delete(buffers, info.Uses[id])
			return
		}
		if v.Kind() != types.LocalVar || !(isStdNamed(v.Type(), "strings", "Builder") || isStdNamed(v.Type(), "bytes", "Buffer")) {
			return
		}
		if len(rhs) == 0 {
			buffers[v] = true
		} else if len(rhs) == count {
			lit, ok := unparen(rhs[i]).(*ast.CompositeLit)
			buffers[v] = ok && len(lit.Elts) == 0
		}
	}
	for n := range ast.Preorder(body) {
		switch x := n.(type) {
		case *ast.ValueSpec:
			for i, id := range x.Names {
				bind(id, i, len(x.Names), x.Values)
			}
		case *ast.AssignStmt:
			for i, lhs := range x.Lhs {
				bind(lhs, i, len(x.Lhs), x.Rhs)
			}
		case *ast.RangeStmt:
			for _, lhs := range []ast.Expr{x.Key, x.Value} {
				if id, ok := unparen(lhs).(*ast.Ident); ok {
					delete(buffers, info.Uses[id])
				}
			}
		case *ast.CallExpr:
			if addr, id := bufferAddress(x); id != nil {
				if fn, _ := typeutil.Callee(info, x).(*types.Func); isFprint(fn) {
					writers[addr] = true
				}
			}
		case *ast.UnaryExpr:
			if x.Op == token.AND && !writers[x] {
				if id, ok := unparen(x.X).(*ast.Ident); ok {
					delete(buffers, info.Uses[id])
				}
			}
		}
	}
	return buffers
}

// fmt can invoke methods hidden behind interfaces, including inside an
// aggregate. Require concrete data before checking the statically known methods.
func concreteFormatValue(t types.Type) bool {
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return true
	case *types.Array:
		return concreteFormatValue(u.Elem())
	case *types.Struct:
		for i := range u.NumFields() {
			if !concreteFormatValue(u.Field(i).Type()) {
				return false
			}
		}
		return true
	}
	return false
}

func (c *checker) checkPrint(call *ast.CallExpr, label string, buffers map[types.Object]bool) {
	_, id := bufferAddress(call)
	if id == nil || !buffers[c.info.Uses[id]] {
		c.fail(call.Pos(), "%s writer must be &local for a fresh strings.Builder or bytes.Buffer", label)
		return
	}
	for _, arg := range call.Args[1:] {
		if t := c.info.TypeOf(arg); t == nil || !concreteFormatValue(t) {
			c.fail(arg.Pos(), "%s needs concrete value arguments to verify formatting methods", label)
			return
		}
	}
	if why := c.m.formatsUnchecked(c.info, call.Args[1:]); why != "" {
		c.fail(call.Pos(), "impure formatting in %s: %s", label, why)
	}
}

func (c *checker) pureCallSite(call *ast.CallExpr, tainted, closures, buffers map[types.Object]bool) {
	cls := c.m.Classify(c.info, call)
	switch cls.Kind {
	case CallConversion, CallLeaf, CallFallibleLeaf, CallBuiltin:
		c.pureMutatingCall(call, cls, tainted)
	case CallPort:
		c.fail(call.Pos(), "port call %s in pure package", cls.Label)
	case CallLogic:
		c.fail(call.Pos(), "pure package calls logic function %s", cls.Label)
	case CallForbidden:
		switch cls.Label {
		case "new", "make":
		case "append", "copy", "delete", "clear":
			if len(call.Args) > 0 {
				if root, _ := c.writeRoot(call.Args[0]); root != nil && tainted[root] {
					c.fail(call.Pos(), "%s may mutate a parameter's backing store (clone first)", cls.Label)
				}
			}
		default:
			c.fail(call.Pos(), "builtin %s is an effect in a pure package", cls.Label)
		}
	case CallDynamic:
		if id, ok := unparen(call.Fun).(*ast.Ident); ok && closures[c.info.Uses[id]] {
			return
		}
		if c.pureSumDispatch(cls) {
			return
		}
		c.fail(call.Pos(), "dynamic call %s cannot be proven pure: %s", cls.Label, cls.Why)
	case CallUnknown:
		// Keep this exception out of Classify: logic calls retain the ordinary
		// effect and fallibility rules, even when a writer looks harmless.
		if isFprint(cls.Func) {
			c.checkPrint(call, cls.Label, buffers)
			return
		}
		if cls.Func != nil && cls.Func.Pkg() != nil && pureLeafStdlib(cls.Func) {
			c.pureMutatingCall(call, cls, tainted)
			return
		}
		c.fail(call.Pos(), "impure or unclassified call %s: %s", cls.Label, cls.Why)
	}
}

// pureLeafStdlib extends the logic allow-list with in-memory packages usable inside leaves.
func pureLeafStdlib(fn *types.Func) bool {
	switch fn.Pkg().Path() {
	case "slices", "maps", "sort", "bytes", "encoding/hex", "encoding/base64", "crypto/sha256":
		return true
	case "errors":
		return fn.Name() == "As"
	case "fmt":
		return strings.HasPrefix(fn.Name(), "Append")
	}
	return false
}

func (c *checker) pureSumDispatch(cls Call) bool {
	if cls.Recv == nil {
		return false
	}
	tv, ok := c.info.Types[cls.Recv]
	if !ok {
		return false
	}
	sum := c.m.SumOf(tv.Type)
	if sum == nil {
		return false
	}
	for _, v := range sum.Variants {
		if v.Pkg() == nil || c.m.Role(v.Pkg().Path()) != RolePure {
			return false
		}
	}
	return true
}

func (c *checker) pureMutatingCall(call *ast.CallExpr, cls Call, tainted map[types.Object]bool) {
	fn := cls.Func
	if fn == nil || fn.Pkg() == nil || inModule(fn.Pkg().Path(), c.m.ModPath) {
		return
	}
	mutates := false
	switch fn.Pkg().Path() {
	case "slices":
		switch fn.Name() {
		case "Sort", "SortFunc", "SortStableFunc", "Reverse", "Replace", "Delete", "DeleteFunc", "Compact", "CompactFunc", "Insert":
			mutates = true
		}
	case "sort":
		switch fn.Name() {
		case "Ints", "Strings", "Float64s", "Slice", "SliceStable", "Sort", "Stable":
			mutates = true
		}
	case "maps":
		switch fn.Name() {
		case "Copy", "DeleteFunc", "Insert":
			mutates = true
		}
	}
	if mutates && len(call.Args) > 0 {
		if root, _ := c.writeRoot(call.Args[0]); root != nil && tainted[root] {
			c.fail(call.Pos(), "%s mutates a parameter (clone first)", cls.Label)
		}
	}
	if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil && cls.Recv != nil {
		if _, isPtr := sig.Recv().Type().(*types.Pointer); isPtr {
			if root, _ := c.writeRoot(cls.Recv); root != nil && tainted[root] {
				if tv, ok := c.info.Types[cls.Recv]; ok && tv.Type != nil {
					if _, ptrRecv := tv.Type.Underlying().(*types.Pointer); ptrRecv {
						c.fail(call.Pos(), "%s mutates through a parameter", cls.Label)
					}
				}
			}
		}
	}
}
