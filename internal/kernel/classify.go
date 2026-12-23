package kernel

import (
	"go/ast"
	"go/types"
	"strings"

	"golang.org/x/tools/go/types/typeutil"

	"github.com/local/goscope/internal/config"
)

// CallKind is the syntax-directed classification of a call expression.
type CallKind int

const (
	// CallConversion is a type conversion, not a call.
	CallConversion CallKind = iota
	// CallBuiltin is an allow-listed pure builtin.
	CallBuiltin
	// CallLeaf is an infallible pure function (pure package or stdlib intrinsic).
	CallLeaf
	// CallFallibleLeaf is a pure function returning a failure that must be handled.
	CallFallibleLeaf
	// CallPort is an operation on a declared capability port.
	CallPort
	// CallLogic calls another kernel-governed function.
	CallLogic
	// CallForbidden is a builtin the kernel never admits.
	CallForbidden
	// CallDynamic is dispatch through a function value or undeclared interface.
	CallDynamic
	// CallUnknown is a static call into code the kernel cannot vouch for.
	CallUnknown
)

// Call is a classified call site.
//
//goscope:partial
type Call struct {
	Kind   CallKind
	Label  string
	Func   *types.Func
	Key    string // FuncKey for module functions
	Port   *Port
	Method string
	Recv   ast.Expr // receiver expression of a method or port call
	Why    string
}

// IsOp reports whether the call is effectful, fallible, or unclassified: at most one per statement.
func (c Call) IsOp() bool {
	switch c.Kind {
	case CallPort, CallLogic, CallFallibleLeaf, CallDynamic, CallUnknown:
		return true
	case CallConversion, CallBuiltin, CallLeaf, CallForbidden:
		return false
	}
	return true
}

// IsUnknown reports whether the call contributes to the unknown (top) effect.
func (c Call) IsUnknown() bool { return c.Kind == CallDynamic || c.Kind == CallUnknown }

// Signature returns the static signature of the callee, if known.
func Signature(info *types.Info, call *ast.CallExpr) *types.Signature {
	if tv, ok := info.Types[call.Fun]; ok && tv.Type != nil {
		sig, ok := tv.Type.Underlying().(*types.Signature)
		if ok {
			return sig
		}
	}
	return nil
}

// Contract returns the declared contract of a port operation, preferring a package-qualified key.
func (m *Module) Contract(port *Port, method string) (config.PortSpec, bool) {
	if spec, ok := m.Cfg.Ports[port.Rel+"."+port.Name+"."+method]; ok {
		return spec, true
	}
	spec, ok := m.Cfg.Ports[port.Name+"."+method]
	return spec, ok
}

// Classify determines the effect class of one call.
func (m *Module) Classify(info *types.Info, call *ast.CallExpr) Call {
	fun := unparen(call.Fun)
	if tv, ok := info.Types[call.Fun]; ok {
		if tv.IsType() {
			return Call{Kind: CallConversion, Label: m.TypeString(tv.Type)}
		}
		if tv.IsBuiltin() {
			name := exprName(fun)
			switch name {
			case "len", "cap", "min", "max", "real", "imag", "complex":
				return Call{Kind: CallBuiltin, Label: name}
			default:
				return Call{Kind: CallForbidden, Label: name, Why: "builtin " + name + " is outside the kernel"}
			}
		}
	}

	var recv ast.Expr
	if sel, ok := fun.(*ast.SelectorExpr); ok {
		if s := info.Selections[sel]; s != nil {
			recv = sel.X
		}
	}
	// Labels of unresolved calls come from types, never local names, so renaming cannot alter them.
	fn, ok := typeutil.Callee(info, call).(*types.Func)
	if !ok {
		label := "func-value"
		if tv, known := info.Types[call.Fun]; known && tv.Type != nil {
			label += ":" + m.TypeString(tv.Type)
		}
		return Call{Kind: CallDynamic, Label: label, Why: "call of " + types.ExprString(fun) + " through a function value"}
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok {
		return Call{Kind: CallDynamic, Label: fn.Name(), Why: "call without a static signature"}
	}

	if sig.Recv() != nil && types.IsInterface(sig.Recv().Type()) {
		return m.classifyDispatch(info, fn, recv, fun)
	}

	label := funcLabel(fn)
	if fn.Pkg() == nil {
		return Call{Kind: CallUnknown, Label: label, Why: "predeclared method outside the allow-list"}
	}
	path := fn.Pkg().Path()
	out := Call{Label: label, Func: fn, Recv: recv}
	if inModule(path, m.ModPath) {
		out.Key = FuncKey(fn)
		switch m.Role(path) {
		case RoleLogic:
			out.Kind = CallLogic
		case RolePure:
			out.Kind = leafKind(sig)
		case RoleOutside:
			out.Kind = CallUnknown
			out.Why = "function of " + m.Rel(path) + ", which is neither a logic nor a pure package"
		}
		return out
	}
	if pureStdlib(fn) {
		if path == "fmt" {
			if why := m.formatsUnchecked(info, call.Args); why != "" {
				out.Kind, out.Why = CallUnknown, why
				return out
			}
		}
		out.Kind = leafKind(sig)
		// Error constructors build a value; they do not fail.
		if (path == "errors" && (fn.Name() == "New" || fn.Name() == "Join")) || (path == "fmt" && fn.Name() == "Errorf") {
			out.Kind = CallLeaf
		}
		return out
	}
	out.Kind = CallUnknown
	out.Why = "not on the pure standard-library allow-list"
	return out
}

func (m *Module) classifyDispatch(info *types.Info, fn *types.Func, recv, fun ast.Expr) Call {
	if recv == nil {
		return Call{Kind: CallDynamic, Label: fn.Name(), Why: "interface method value " + types.ExprString(fun)}
	}
	tv, ok := info.Types[recv]
	if !ok || tv.Type == nil {
		return Call{Kind: CallDynamic, Label: fn.Name(), Why: "untyped receiver"}
	}
	if IsError(tv.Type) && fn.Name() == "Error" {
		return Call{Kind: CallLeaf, Label: "error.Error", Func: fn, Recv: recv}
	}
	if port := m.PortOf(tv.Type); port != nil {
		return Call{Kind: CallPort, Label: m.OpLabel(port, fn.Name()), Func: fn, Port: port, Method: fn.Name(), Recv: recv}
	}
	why := "dynamic dispatch on an interface that is not a declared port"
	if m.SumOf(tv.Type) != nil {
		why = "dynamic dispatch on a sealed sum (use an exhaustive type switch)"
	}
	return Call{Kind: CallDynamic, Label: m.TypeString(tv.Type) + "." + fn.Name(), Func: fn, Recv: recv, Why: why}
}

// ImplicitMethods lists the module methods fmt may invoke while formatting a value of type t,
// including through struct fields and array elements. Pointer receivers cannot occur.
func (m *Module) ImplicitMethods(t types.Type) []*types.Func {
	var out []*types.Func
	seen := make(map[types.Type]bool)
	var walk func(t types.Type)
	walk = func(t types.Type) {
		t = types.Unalias(t)
		if seen[t] {
			return
		}
		seen[t] = true
		if named, ok := t.(*types.Named); ok {
			if pkg := named.Obj().Pkg(); pkg != nil && inModule(pkg.Path(), m.ModPath) {
				set := types.NewMethodSet(named)
				for _, name := range []string{"Error", "Format", "GoString", "String"} {
					if sel := set.Lookup(pkg, name); sel != nil {
						if fn, ok := sel.Obj().(*types.Func); ok {
							out = append(out, fn)
						}
					}
				}
			}
		}
		switch u := t.Underlying().(type) {
		case *types.Struct:
			for i := range u.NumFields() {
				walk(u.Field(i).Type())
			}
		case *types.Array:
			walk(u.Elem())
		}
	}
	walk(t)
	return out
}

// formatsUnchecked reports why a fmt call would run a method the kernel never verifies.
func (m *Module) formatsUnchecked(info *types.Info, args []ast.Expr) string {
	for _, a := range args {
		tv, ok := info.Types[a]
		if !ok || tv.Type == nil {
			continue
		}
		for _, fn := range m.ImplicitMethods(tv.Type) {
			if pkg := fn.Pkg(); pkg != nil && m.Role(pkg.Path()) == RoleOutside {
				return "it may implicitly call " + funcLabel(fn) + ", declared in " + m.Rel(pkg.Path()) + ", which is neither a logic nor a pure package"
			}
		}
	}
	return ""
}

func leafKind(sig *types.Signature) CallKind {
	res := sig.Results()
	for i := range res.Len() {
		if IsError(res.At(i).Type()) {
			return CallFallibleLeaf
		}
	}
	return CallLeaf
}

func exprName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return x.Sel.Name
	}
	return types.ExprString(e)
}

func funcLabel(fn *types.Func) string {
	key := FuncKey(fn)
	if fn.Pkg() == nil {
		return strings.TrimPrefix(key, ".")
	}
	return fn.Pkg().Name() + strings.TrimPrefix(key, fn.Pkg().Path())
}

// pureStdlib is the positive list of standard-library functions treated as pure.
func pureStdlib(fn *types.Func) bool {
	sig, ok := fn.Type().(*types.Signature)
	if !ok {
		return false
	}
	recv := ""
	if sig.Recv() != nil {
		t := sig.Recv().Type()
		if ptr, ok := t.(*types.Pointer); ok {
			t = ptr.Elem()
		}
		if named, ok := types.Unalias(t).(*types.Named); ok {
			recv = named.Obj().Name()
		}
	}
	name := fn.Name()
	switch fn.Pkg().Path() {
	case "math", "math/bits", "math/cmplx", "unicode", "unicode/utf8", "strings", "cmp", "strconv":
		return true
	case "errors":
		return name == "New" || name == "Is" || name == "Join" || name == "Unwrap"
	case "fmt":
		return name == "Sprintf" || name == "Sprint" || name == "Sprintln" || name == "Errorf"
	case "time":
		switch recv {
		case "Time":
			return name != "Local"
		case "Duration", "Month", "Weekday":
			return true
		}
		return name == "ParseDuration"
	}
	return false
}
