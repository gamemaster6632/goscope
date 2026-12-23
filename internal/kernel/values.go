package kernel

import (
	"go/ast"
	"go/types"
	"sort"
	"strings"
)

// IsError reports whether t is the predeclared error interface.
func IsError(t types.Type) bool {
	return t != nil && types.Identical(t, types.Universe.Lookup("error").Type())
}

func isStdNamed(t types.Type, pkg, name string) bool {
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == pkg && named.Obj().Name() == name
}

// IsCapability reports whether t may only appear as a parameter passed to effectful calls.
func (m *Module) IsCapability(t types.Type) bool {
	return m.PortOf(t) != nil || isStdNamed(t, "context", "Context")
}

// NotValue implements the judgement "t is an immutable value type": it returns "" when t
// transitively contains no reference that could alias mutable state, else the reason.
func (m *Module) NotValue(t types.Type) string {
	return m.notValue(t, make(map[string]bool))
}

func (m *Module) notValue(t types.Type, seen map[string]bool) string {
	if t == nil {
		return "has no type"
	}
	t = types.Unalias(t)
	if IsError(t) || isStdNamed(t, "time", "Time") {
		return ""
	}
	switch u := t.(type) {
	case *types.Basic:
		switch u.Kind() {
		case types.UnsafePointer, types.Uintptr:
			return "is a raw address"
		case types.Invalid:
			return "has an invalid type"
		}
		return ""
	case *types.Tuple:
		for i := range u.Len() {
			if why := m.notValue(u.At(i).Type(), seen); why != "" {
				return why
			}
		}
		return ""
	case *types.Named:
		return m.notValueNamed(u, seen)
	case *types.Struct:
		for i := range u.NumFields() {
			if why := m.notValue(u.Field(i).Type(), seen); why != "" {
				return "field " + u.Field(i).Name() + " " + why
			}
		}
		return ""
	case *types.Array:
		return m.notValue(u.Elem(), seen)
	case *types.Pointer:
		return "is a pointer (pass the value)"
	case *types.Slice:
		return "is a mutable slice (wrap it in a //goscope:immutable sequence type)"
	case *types.Map:
		return "is a mutable map (use a value struct or a read port)"
	case *types.Chan:
		return "is a channel"
	case *types.Signature:
		return "is a function value (use a declared port or a static call)"
	case *types.Interface:
		return "is an open interface (use a sealed sum or a concrete value)"
	case *types.TypeParam:
		return "is a type parameter"
	default:
		return "is not an allow-listed type"
	}
}

func (m *Module) notValueNamed(n *types.Named, seen map[string]bool) string {
	key := types.TypeString(n, nil)
	if seen[key] {
		return ""
	}
	seen[key] = true
	if m.immutable[TypeKey(n)] {
		if why := opaqueViolation(n); why != "" {
			return why
		}
		return ""
	}
	switch u := n.Underlying().(type) {
	case *types.Interface:
		if m.ports[TypeKey(n)] != nil || isStdNamed(n, "context", "Context") {
			return "is a capability, allowed only as a function parameter"
		}
		sum := m.sums[TypeKey(n)]
		if sum == nil {
			return "is an open interface (seal it with an unexported method, or declare it a port)"
		}
		if len(sum.PointerOnly) > 0 {
			return "is a sum with pointer-receiver variant " + sum.PointerOnly[0].Name()
		}
		for _, v := range sum.Variants {
			if why := m.notValue(v.Type(), seen); why != "" {
				return "variant " + v.Name() + " " + why
			}
		}
		return ""
	default:
		return m.notValue(u, seen)
	}
}

// opaqueViolation rejects an //goscope:immutable type that lets callers reach its references.
func opaqueViolation(n *types.Named) string {
	st, ok := n.Underlying().(*types.Struct)
	if !ok {
		return "is marked //goscope:immutable but is not a struct"
	}
	for i := range st.NumFields() {
		f := st.Field(i)
		if !f.Exported() {
			continue
		}
		switch f.Type().Underlying().(type) {
		case *types.Pointer, *types.Slice, *types.Map, *types.Chan, *types.Signature, *types.Interface:
			return "is marked //goscope:immutable but exports reference field " + f.Name()
		}
	}
	return ""
}

// ImmutableAssumptions returns the opaque types trusted by directive, by display name.
func (m *Module) ImmutableAssumptions() []string {
	out := make([]string, 0, len(m.immutable))
	for key := range m.immutable {
		out = append(out, strings.TrimPrefix(key, m.ModPath+"/"))
	}
	sort.Strings(out)
	return out
}

// IsSentinelVar reports whether v is a package-level error variable.
func IsSentinelVar(v *types.Var) bool {
	return v.Pkg() != nil && v.Parent() == v.Pkg().Scope() && IsError(v.Type())
}

// unparen removes redundant parentheses.
func unparen(e ast.Expr) ast.Expr { return ast.Unparen(e) }
