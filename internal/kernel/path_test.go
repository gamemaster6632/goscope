package kernel_test

import (
	"go/ast"
	"go/token"
	"testing"

	"github.com/local/goscope/internal/config"
	"github.com/local/goscope/internal/kernel"
)

// moduleOf indexes a fixture for tests that ask the kernel directly.
func moduleOf(t *testing.T, dir string) *kernel.Module {
	t.Helper()
	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	ws := load(t, dir, "./...")
	for _, p := range ws.Packages {
		for _, e := range p.Errors {
			t.Fatalf("fixture must type-check: %v", e)
		}
	}
	return kernel.NewModule(ws, cfg)
}

// guardCases states by marker calls what a path knows. assume and refute take the branch on which a
// condition holds or fails. After them yes, no, and open say that a condition must be known to hold,
// known to fail, or be undecided, and never that no execution can go on to satisfy it.
const guardCases = `package cases

import "example.com/k/leaf"

type Inner struct {
	On bool
	N  int
}

type Doc struct {
	Need, Admin bool
	N           int
	F           float64
	Name        string
	In          Inner
	Arr         [3]int
}

func assume(bool) {}
func refute(bool) {}
func yes(bool)    {}
func no(bool)     {}
func open(bool)   {}
func never(bool)  {}

func RepeatedGuard(d Doc) {
	open(d.Need)
	assume(d.Need)
	yes(d.Need)
	yes((d.Need))
	yes(d.Need == true)
	yes(d.Need != false)
	never(!d.Need)
	open(d.Admin)
}

func Negation(d Doc) {
	assume(!d.Need)
	no(d.Need)
	yes(!d.Need)
	no(!!d.Need)
	refute(!d.Admin)
	yes(d.Admin)
}

func EqualityAndInequality(d, e Doc) {
	assume(d.N == e.N)
	yes(e.N == d.N)
	no(d.N != e.N)
	refute(d.Name != "x")
	yes(d.Name == "x")
	assume(d.In.N != 7)
	no(d.In.N == 7)
	no(7 == d.In.N)
	open(d.In.N == 8)
}

func OneValueExcludesTheOthers(d Doc) {
	assume(d.N == 3)
	yes(d.N == 2+1)
	no(d.N == 4)
	yes(d.N != 4)
	never(d.N == 4)
	open(d.In.N == 3)
}

func TrueConjunction(d Doc) {
	assume(d.Need && d.Admin && d.N == 1)
	yes(d.Need)
	yes(d.Admin)
	no(d.N == 2)
	yes(d.Admin && d.Need)
	no(!d.Need || !d.Admin)
}

func FalseDisjunction(d Doc) {
	refute(d.Need || d.Admin)
	no(d.Need)
	no(d.Admin)
	yes(!d.Need && !d.Admin)
}

func NegatedCompound(d Doc) {
	assume(!(d.Need || d.Admin))
	no(d.Need)
	no(d.Admin)
	refute(!(d.In.On && d.N == 1))
	yes(d.In.On)
	yes(d.N == 1)
}

func FalseConjunctionStaysOpen(d Doc) {
	refute(!d.Need && !d.Admin)
	open(d.Need)
	open(d.Admin)
	yes(d.Admin || d.Need)
	refute(d.Need)
	yes(d.Admin)
}

func TrueDisjunctionStaysOpen(d Doc) {
	assume(d.Need || d.Admin || d.In.On)
	open(d.Need)
	no(!d.Need && !d.In.On && !d.Admin)
	open(d.Need || d.Admin)
	refute(d.Need)
	open(d.Admin)
	never(!d.Admin && !d.In.On)
	refute(d.In.On)
	yes(d.Admin)
}

func IntegerOrder(d Doc) {
	assume(d.N < 5)
	no(d.N >= 5)
	yes(5 > d.N)
	no(5 <= d.N)
	open(d.N < 4)
}

func NaNIsNeitherBelowNorAbove(d Doc) {
	refute(d.F < 1)
	no(d.F < 1)
	open(d.F >= 1)
	open(d.F == d.F)
}

func BooleanLocal(d Doc) {
	both := d.Need && d.Admin
	open(both)
	assume(both)
	yes(d.Need)
	no(!d.Admin)
}

func BooleanLocalFromItsParts(d Doc) {
	either := d.Need || d.Admin
	refute(d.Need)
	open(either)
	refute(d.Admin)
	no(either)
}

func BooleanLocalOutlivesItsSource(d Doc) {
	n := d.N
	small := n < 3
	n = d.In.N
	assume(small)
	open(n < 3)
	yes(small)
}

func AssignedVariable(d Doc) {
	n := d.N
	assume(n == 1 && d.Need)
	n = d.In.N
	open(n == 1)
	open(n == 2)
	yes(d.Need)
}

func AssignedField(d Doc) {
	out := d
	assume(out.Need && out.In.On && d.Admin)
	out.Need = d.In.On
	open(out.Need)
	yes(d.Admin)
	open(d.Need)
}

func AssignedNestedField(d Doc) {
	out := d
	assume(out.In.On)
	out.In.On = d.Need
	open(out.In.On)
}

func AssignedContainer(d, e Doc) {
	out := d
	assume(out.In.On)
	refute(out.N == 4)
	out = e
	open(out.In.On)
	open(out.N == 4)
}

func AssignedPartOfADisjunction(d Doc) {
	need := d.Need
	assume(need || d.Admin)
	need = d.In.On
	refute(need)
	open(d.Admin)
}

func AssignedPartOfACondition(d Doc) {
	n := d.N
	assume(n < d.In.N)
	n = 0
	open(n < d.In.N)
}

func Arithmetic(d Doc) {
	n, m := d.N, d.N
	assume(n == 1 && m == 1)
	n += 2
	m++
	open(n == 1)
	open(m == 1)
}

func Swap(d Doc) {
	a, b := d.Need, d.Admin
	assume(a && !b)
	a, b = b, a
	open(a)
	open(b)
	yes(d.Need)
	no(d.Admin)
}

func SwappedDefinitions(d Doc) {
	n, m := d.N, d.In.N
	below := n < m
	n, m = m, n
	assume(below)
	open(n < m)
	open(m < n)
}

func AssignedConstant(d Doc) {
	n, ok, name := 1, false, "a"
	yes(n == 1)
	never(n == 2)
	no(ok)
	yes(name == "a")
	out := d
	out.In.N = 4
	yes(out.In.N == 4)
	open(d.In.N == 4)
	out = d
	open(out.In.N == 4)
	ok = d.Need
	open(ok)
}

func LastTargetWins(d Doc) {
	out := d
	out.N, out = 1, d
	open(out.N == 1)
}

func IndexMovesWithTheElement(d Doc) {
	a, i := d.Arr, d.N
	a[a[0]] = 5
	open(a[a[0]] == 5)
	i, a[i] = 1, 6
	yes(i == 1)
	open(a[i] == 6)
}

func ZeroValue(d Doc) {
	var failed bool
	var n int
	no(failed)
	yes(n == 0)
	failed = d.Need
	open(failed)
}

func ShadowedVariable(d Doc) {
	n := d.N
	assume(n == 1)
	{
		n := d.In.N
		open(n == 1)
		assume(n == 2)
	}
	yes(n == 1)
}

func LoopBody(d Doc) {
	n, seen := d.N, false
	assume(d.Need && n == 1)
	for i := 0; i < 3; i++ {
		yes(d.Need)
		open(n == 1)
		open(seen)
		open(i == 0)
		n = d.In.N
		seen = true
		yes(seen)
	}
}

func LoopKeepsWhatItDoesNotChange(d Doc) {
	n, m := d.N, d.N
	assume(n == 1 && m == 1)
	for range d.Arr {
		if d.Need {
			m = 2
		}
	}
	yes(n == 1)
	open(m == 1)
}

func RangeVariable(d Doc) {
	v := d.N
	assume(v == 1)
	for _, v = range d.Arr {
		open(v == 1)
	}
	open(v == 1)
}

func AddressTaken(d Doc) {
	n := d.N
	p := &n
	assume(n == 1)
	*p = 2
	open(n == 1)
}

func ClosureWrites(d Doc) {
	ok := d.Need
	flip := func() { ok = !ok }
	assume(ok)
	flip()
	open(ok)
}

func PureCall(d Doc) {
	assume(leaf.Score(d.N) < 10)
	yes(leaf.Score(d.N) < 10)
	open(leaf.Score(d.In.N) < 10)
}

func CallThatRangesOverAMap(d Doc) {
	assume(leaf.Any(d.N) == 1)
	open(leaf.Any(d.N) == 1)
}

func SliceContent(d Doc, xs []bool) {
	assume(xs[0] && d.Need)
	open(xs[0])
	yes(d.Need)
}
`

const guardLeaf = `package leaf

func Score(n int) int { return n * 2 }

func Any(n int) int {
	for k := range map[int]bool{1: true, 2: true, n: true} {
		return k
	}
	return 0
}
`

// walker takes a path through a fixture body, statement by statement.
type walker struct {
	t     *testing.T
	m     *kernel.Module
	fl    *kernel.Flow
	p     *kernel.Path
	marks int
}

func (w *walker) stmts(list []ast.Stmt) {
	for _, st := range list {
		w.stmt(st)
	}
}

func (w *walker) stmt(st ast.Stmt) {
	switch x := st.(type) {
	case *ast.AssignStmt:
		w.p = w.fl.Assign(x.Lhs, x.Rhs, x.Tok, w.p)[0]
	case *ast.IncDecStmt:
		w.fl.Forget(x.X, w.p)
	case *ast.DeclStmt:
		gd, ok := x.Decl.(*ast.GenDecl)
		if !ok {
			w.t.Fatalf("unexpected declaration %T", x.Decl)
		}
		for _, spec := range gd.Specs {
			if vs, ok := spec.(*ast.ValueSpec); ok {
				w.fl.Declare(vs.Names, w.p)
			}
		}
	case *ast.BlockStmt:
		w.stmts(x.List)
	case *ast.IfStmt: // only below a loop, for its effect on the loop's variables
	case *ast.ForStmt:
		w.stmt(x.Init)
		w.fl.EnterLoop(x, w.p)
		w.stmts(x.Body.List)
	case *ast.RangeStmt:
		w.fl.EnterLoop(x, w.p)
		w.stmts(x.Body.List)
	case *ast.ExprStmt:
		if call, ok := x.X.(*ast.CallExpr); ok && len(call.Args) == 1 {
			w.mark(call)
		}
	default:
		w.t.Fatalf("unexpected statement %T", st)
	}
}

func (w *walker) mark(call *ast.CallExpr) {
	id, ok := call.Fun.(*ast.Ident)
	if !ok {
		return
	}
	w.marks++
	g := w.fl.Guard(call.Args[0])
	_, line := w.m.Position(call.Pos())
	name := []string{"undecided", "true", "false"}
	want := kernel.Undecided
	switch id.Name {
	case "assume", "refute":
		if !w.fl.Assume(g, id.Name == "assume", w.p, nil) {
			w.t.Fatalf("line %d: a branch that executions take is pruned", line)
		}
		return
	case "never":
		if w.fl.Assume(g, true, w.p.Clone(), nil) {
			w.t.Errorf("line %d: a branch that contradicts the path is not pruned", line)
		}
		return
	case "yes":
		want = kernel.Yes
	case "no":
		want = kernel.No
	}
	if got := w.fl.Decide(g, w.p, nil); got != want {
		w.t.Errorf("line %d: the condition is %s, want %s", line, name[got], name[want])
	}
}

func TestPathRemembersGuardsUntilReassignment(t *testing.T) {
	m := moduleOf(t, writeFixture(t, map[string]string{
		"go.mod":         goMod,
		".goscope.json":  `{"logic_packages": ["cases"], "pure_packages": ["leaf"]}`,
		"cases/cases.go": guardCases,
		"leaf/leaf.go":   guardLeaf,
	}))
	cases := 0
	for _, f := range m.Funcs(kernel.RoleLogic) {
		if !token.IsExported(f.Name) {
			continue
		}
		cases++
		t.Run(f.Name, func(t *testing.T) {
			fl := m.Flow(f)
			w := &walker{t: t, m: m, fl: fl, p: fl.NewPath(), marks: 0}
			w.stmts(f.Decl.Body.List)
			if w.marks == 0 {
				t.Fatal("the case states nothing")
			}
		})
	}
	if cases < 35 {
		t.Errorf("only %d cases were found", cases)
	}
}
