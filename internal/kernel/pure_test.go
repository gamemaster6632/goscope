package kernel_test

import (
	"strings"
	"testing"

	"github.com/local/goscope/internal/guard"
)

func TestPureMathFormattingAndTables(t *testing.T) {
	const mathCode = `
import "math/cmplx"
func Response(z complex128) (float64, float64) {
	h := cmplx.Exp(z)
	return cmplx.Abs(h), cmplx.Phase(h)
}
`
	dir := writeFixture(t, map[string]string{
		"go.mod":        goMod,
		".goscope.json": `{"pure_packages":["pure"],"logic_packages":["logic"]}`,
		"logic/math.go": "package logic\n" + mathCode,
		"pure/math.go":  "package pure\n" + mathCode,
		"pure/tables.go": `package pure
const base = 125
var freqs = [3]float64{base / 2.0, base, 2: 2*base}
var coefficients = [...][2]int{{1, 2}, {3, 4}}
`,
		"pure/format.go": `package pure
import ("strings"; "fmt"; "bytes")
func Table() string {
	var b strings.Builder
	for i, f := range freqs {
		_, _ = fmt.Fprintf(&b, "%d:%.1f", i, f)
	}
	dst := bytes.Buffer{}
	fmt.Fprint(&dst, b.String())
	fmt.Fprintln(&dst, coefficients[0][1])
	return dst.String()
}
func Copy() [2][2]int {
	a := coefficients
	a[0][0]++
	return a
}
func Shadow() int {
	freqs := [1]int{}
	freqs[0]++
	return freqs[0]
}
`,
	})
	res := guard.Run(load(t, dir, "./..."), guard.Options{})
	if len(res.Findings) != 0 {
		t.Fatalf("expected kernel and guard to accept pure examples: %+v", res.Findings)
	}
}

func TestPrintRequiresLocalBuffer(t *testing.T) {
	cases := map[string]string{
		"stdout": `import "os"
func F() { fmt.Fprintf(os.Stdout, "x") }`,
		"param": `import "strings"
func F(b *strings.Builder) { fmt.Fprintf(b, "x") }`,
		"value": `import "bytes"
func F(b bytes.Buffer) { fmt.Fprintln(&b, "x") }`,
		"field": `import "strings"
func F(x *struct{ B strings.Builder }) { fmt.Fprint(&x.B, "x") }`,
		"global": `import "strings"
var b strings.Builder
func F() { fmt.Fprintf(&b, "x") }`,
		"writer": `import "io"
func F(w io.Writer) { fmt.Fprintf(w, "x") }`,
		"custom": `type W struct{}
func (*W) Write(p []byte) (int, error) { return len(p), nil }
func F() { var w W; fmt.Fprintf(&w, "x") }`,
		"alias": `import "bytes"
func F(p *bytes.Buffer) { b := *p; fmt.Fprintf(&b, "x") }`,
		"backing": `import "bytes"
func F(data []byte) { b := *bytes.NewBuffer(data); fmt.Fprint(&b, "x") }`,
		"replace": `import "bytes"
func F(p *bytes.Buffer) { var b bytes.Buffer; b = *p; fmt.Fprint(&b, "x") }`,
		"indirect": `import "bytes"
func F(p *bytes.Buffer) { var b bytes.Buffer; dst := &b; *dst = *p; fmt.Fprintf(&b, "x") }`,
		"nested": `import "bytes"
func F() { f := func(b bytes.Buffer) { fmt.Fprintf(&b, "x") }; f(bytes.Buffer{}) }`,
		"implicit": `import ("strings"; "example.com/k/other")
func F(s other.S) { var b strings.Builder; fmt.Fprintf(&b, "%s", s) }`,
		"dynamic": `import "strings"
func F(s any) { var b strings.Builder; fmt.Fprintln(&b, s) }`,
	}
	files := map[string]string{
		"go.mod":        goMod,
		".goscope.json": `{"pure_packages":["pure"],"logic_packages":["logic"]}`,
		"other/s.go": `package other
type S int
func (S) String() string { println("effect"); return "s" }`,
		"logic/f.go": `package logic
import ("strings"; "fmt")
func F() (int, error) { b := strings.Builder{}; return fmt.Fprintf(&b, "x") }`,
	}
	for name, code := range cases {
		files["pure/"+name+"/f.go"] = "package example\nimport \"fmt\"\n" + code
	}
	findings := kernelFindings(t, writeFixture(t, files), "./...")
	for name := range cases {
		found := false
		for _, f := range findings {
			if f.File == "pure/"+name+"/f.go" && f.Rule == guard.RulePureLeaf && strings.Contains(f.Message, "fmt.Fprint") {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: missing pure-leaf rejection of fmt call", name)
		}
	}
	for _, f := range findings {
		if f.File == "logic/f.go" && f.Rule == guard.RuleLogicFGCBV && strings.Contains(f.Message, "fmt.Fprintf") {
			return
		}
	}
	t.Error("nested fmt.Fprintf in logic must still violate FGCBV")
}

func TestTableProofFailsClosed(t *testing.T) {
	files := map[string]string{
		"go.mod":        goMod,
		".goscope.json": `{"pure_packages":["pure"]}`,
	}
	// The declaration and the disqualifying use are in different files.
	cases := map[string]string{
		"assign":    "a = [2]int{}",
		"index":     "(a)[0] = 1",
		"increment": "a[0]++",
		"range":     "for a[0] = range [1]int{} {}",
		"address":   "_ = &a",
		"element":   "_ = &(a[0])",
		"slice":     "_ = a[:]",
		"fullslice": "_ = (a)[0:1:2]",
		"closure":   "_ = func() { a[1] += 1 }",
	}
	for name, code := range cases {
		files["pure/"+name+"/table.go"] = "package example\nvar a = [2]int{1,2}\nfunc Read() int { return a[0] }"
		files["pure/"+name+"/use.go"] = "package example\nfunc F() { " + code + " }"
	}
	for name, code := range map[string]string{
		"exported":  "var A = [2]int{1,2}",
		"dynamic":   "var a = [1]int{f()}\nfunc f() int { return 1 }",
		"empty":     "var a [2]int",
		"pointer":   "var a = [2]*int{}",
		"nestedref": "var a = [2][2][]int{}",
		"subslice":  "var a = [2][2]int{}\nfunc F() { _ = a[0][:] }",
		"subwrite":  "var a = [2][2]int{}\nfunc F() { (a[0])[1]++ }",
		"method":    "type N int\nfunc (n *N) Inc() { *n++ }\nvar a = [1]N{1}\nfunc F() { a[0].Inc() }",
	} {
		files["pure/"+name+"/table.go"] = "package example\n" + code
	}
	res := guard.Run(load(t, writeFixture(t, files), "./..."), guard.Options{})
	for _, f := range res.Findings {
		if f.Rule == guard.RuleCompileError {
			t.Fatal(f)
		}
	}
	for path := range files {
		if !strings.HasSuffix(path, "/table.go") {
			continue
		}
		var global, leaf bool
		for _, f := range res.Findings {
			if f.File == path {
				global = global || f.Rule == guard.RuleNoMutableGlobal
				leaf = leaf || f.Rule == guard.RulePureLeaf && strings.Contains(f.Message, "shared mutable state")
			}
		}
		if !global || !leaf {
			t.Errorf("%s: want both rejections, got no-mutable-global=%v pure-leaf=%v", path, global, leaf)
		}
	}
}
