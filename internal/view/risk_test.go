package view_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/local/goscope/internal/view"
)

const riskHead = "SEMANTIC_DIFF base=fixture: CHANGED units="

// TestDiffStartsWithRisks edits the shop and asserts the whole risk summary, which has to stand
// between the headline and everything else.
func TestDiffStartsWithRisks(t *testing.T) {
	const (
		release     = "\t\treleaseErr := stock.Release(hold)\n\t\tif releaseErr != nil {\n\t\t\treturn o, releaseErr\n\t\t}\n"
		unknownCase = "\tcase domain.ChargeUnknown:\n\t\treturn o, ErrChargeUnknown\n"
		save        = "\tsaveErr := orders.Save(placed)\n"
		none        = "RISK none found: no compensation lost or made conditional, no new residue, no unknown outcome newly ignored"
	)
	base := observe(t, copyShop(t))
	for _, tc := range []struct {
		name  string
		edits []edit
		want  []string
	}{
		{"compensation dropped", []edit{{submitGo, release, "\t\t_ = hold\n"}}, []string{
			"RISK 2:",
			"! compensation lost: Stock.Reserve in internal/order.Submit [2.R] when Pay.Charge is REJECTED",
			"! compensation lost: Stock.Release is no longer called in internal/order.Submit",
		}},
		{"compensation made conditional", []edit{{submitGo, release, "\t\tif total > 9 {\n\t" + strings.ReplaceAll(strings.TrimSuffix(release, "\n"), "\n", "\n\t") + "\n\t\t}\n"}}, []string{
			"RISK 1:",
			"! compensation made conditional: Stock.Reserve in internal/order.Submit [2.R] when Pay.Charge is REJECTED",
		}},
		{"unknown taken for done", []edit{{submitGo, unknownCase, "\tcase domain.ChargeUnknown:\n"}}, []string{
			"RISK 1:",
			"! unknown outcome ignored: Pay.Charge in internal/order.Submit [2.U] when Pay.Charge is UNKNOWN",
		}},
		{"operation added without compensation", []edit{{submitGo, save, "\tagain, againErr := stock.Reserve(o.SKU, 1)\n\tif againErr != nil {\n\t\treturn o, againErr\n\t}\n\t_ = again\n" + save}}, []string{
			"RISK 2:",
			"! new uncompensated residue: Stock.Reserve in internal/order.Submit [4.E] when Stock.Reserve fails",
			"! new uncompensated residue: Pay.Charge in internal/order.Submit [4.E] when Stock.Reserve fails",
		}},
		{"contract weakened", []edit{{configGo, `"Pay.Charge": {"kind": "external", "outcome": "three_valued"}`, `"Pay.Charge": {"kind": "external"}`}}, []string{
			"RISK 1:",
			"! unknown outcome no longer tracked: Pay.Charge: outcome=three_valued -> outcome=unknown-on-error",
		}},
		{"only a guard moved", []edit{{submitGo, "total <= 0", "total < 0"}}, []string{none}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := copyShop(t)
			apply(t, dir, tc.edits)
			rep, rendered, _ := judge(t, base, observe(t, dir))
			lines := strings.Split(rendered, "\n")
			if rep.Empty() || !strings.HasPrefix(lines[0], riskHead) {
				t.Fatalf("the diff starts with %q", lines[0])
			}
			got := strings.Join(lines[1:min(len(lines), len(tc.want)+1)], "\n")
			if want := strings.Join(tc.want, "\n"); got != want || !strings.HasPrefix(lines[len(tc.want)+1], "* ") {
				t.Errorf("got\n%s\nwant\n%s\n\nin\n%s", got, want, rendered)
			}
		})
	}
}

// TestRisksAreBounded checks that a long summary cannot push out the index of what changed, and that
// a target only hears of its own functions.
func TestRisksAreBounded(t *testing.T) {
	const ports = "package job\n\n//goscope:port\ntype Step interface {\n\tDo(n int) error\n\tUndo(n int) error\n}\n"
	source := func(compensated bool) string {
		out := ports
		for i := range 15 {
			undo := ""
			if compensated {
				undo = "\t\tundoErr := first.Undo(1)\n\t\tif undoErr != nil {\n\t\t\treturn undoErr\n\t\t}\n"
			}
			out += fmt.Sprintf("\n//goscope:port\ntype Step%02d interface {\n\tDo(n int) error\n\tUndo(n int) error\n}\n\nfunc Run%02d(first Step%02d, second Step) error {\n\terr := first.Do(1)\n\tif err != nil {\n\t\treturn err\n\t}\n\terr = second.Do(2)\n\tif err != nil {\n%s\t\treturn err\n\t}\n\treturn nil\n}\n", i, i, i, undo)
		}
		return out
	}
	config := `{"logic_packages": ["job"], "ports": {`
	for i := range 15 {
		config += fmt.Sprintf(`"Step%02d.Do": {"kind": "write", "outcome": "error"}, "Step%02d.Undo": {"kind": "undo", "compensates": "Step%02d.Do"}, `, i, i, i)
	}
	config += `"Step.Do": {"kind": "write", "outcome": "error"}}}`
	module := func(compensated bool) *view.Program {
		return observe(t, writeModule(t, map[string]string{"go.mod": "module example.com/job\n\ngo 1.24\n", ".goscope.json": config, "job/job.go": source(compensated)})).prog
	}
	rep, err := view.Diff(module(true), module(false))
	if err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(view.FormatDiff(rep, "fixture", nil, 100000), "\n")
	if lines[1] != "RISK 30:" || lines[14] != "(18 more risk(s) not shown)" || !strings.HasPrefix(lines[15], "* func job.Run") {
		t.Errorf("the summary is not bounded:\n%s", strings.Join(lines[:20], "\n"))
	}
	one := view.FormatDiff(rep, "fixture", []string{"Run07"}, 100000)
	if !strings.Contains(one, "RISK 2:") || !strings.Contains(one, "Step07.Do in job.Run07 [2.E] when Step.Do fails") || strings.Contains(one, "Run08") {
		t.Errorf("the diff of one function reads:\n%s", one)
	}
}
