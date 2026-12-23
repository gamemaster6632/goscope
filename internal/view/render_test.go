package view_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/local/goscope/internal/view"
)

// largeProgram has two functions with ledgers far beyond any budget below, and assumptions a reader
// must not miss.
func largeProgram() *view.Program {
	fn := func(name string, rows int) view.FuncView {
		f := view.FuncView{
			ID: "job." + name, Package: "job", Name: name, Position: "job/job.go:1", Signature: "func " + name + "() error",
			Governed: true, InferredEffects: []string{"Store.Put"}, Steps: []view.Step{{Text: "1: Store.Put()", Op: 1}},
		}
		for i := range rows {
			r := view.FailureRow{ID: fmt.Sprintf("%d.E", i+1), Step: "Store.Put", Action: "return err", Undo: "NONE(Store.Put)"}
			if i == rows-1 {
				r.Flags = []string{"SWALLOWED"}
			}
			f.Failures = append(f.Failures, r)
		}
		return f
	}
	return &view.Program{
		Version: view.IRVersion, Module: "example.com/job", Logic: []string{"job"}, Pure: []string{"leaf"},
		Funcs: []view.FuncView{fn("Import", 400), fn("Export", 300)},
		Matrices: []view.StateMatrix{{
			State: "job.State", States: []string{"StateNew", "StateDone"}, Events: []string{"job.Import", "job.Export"},
			Cells: [][]string{{"StateDone", "reject"}, {"reject", "unknown"}},
		}},
		Leaves: []view.Leaf{
			{ID: "leaf.Checked", Hash: "aaaa1111", Role: "pure", UsedBy: []string{"job.Import"}},
			{ID: "misc.Unchecked", Hash: "bbbb2222", Role: "outside", UsedBy: []string{"job.Export"}},
		},
		Ledger: view.AssumptionLedger{
			Unknown: []view.Site{{Func: "job.Import", Line: 7, Text: "calls time.Now"}, {Func: "job.Export", Line: 9, Text: "calls rand.Int"}},
			Ports: []view.PortAssumption{
				{Label: "Store.Put", Kind: "external", Outcome: "unknown-on-error"},
				{Label: "Store.Unused", Kind: "read", Outcome: "error", Declared: true},
			},
			Aborts:    []view.Site{{Func: "job.Export", Line: 11, Text: "index may be out of range"}},
			Immutable: []string{"job.Lines"},
			Notes:     []string{"job.Import: path limit reached; the failure ledger is incomplete (unknown)"},
		},
	}
}

func TestRenderKeepsWarningsUnderBudget(t *testing.T) {
	p := largeProgram()
	summary := []string{
		"SEMANTIC_VIEW module=example.com/job", "failure_rows=700 ledger_warnings=2 unknown_effects=2",
		"  state | Import | Export\n  StateNew | StateDone | reject\n  StateDone | reject | unknown\n",
		"== ASSUMPTIONS\nunknown_effects=2\n",
		"assumed immutable: job.Lines", "note: job.Import: path limit reached",
	}
	trusted := []string{
		"  ? job.Import L7 calls time.Now", "  ? job.Export L9 calls rand.Int",
		"port Store.Put kind=external outcome=unknown-on-error idempotent=false [ASSUMED: no contract]",
		"abort/violation job.Export L11 index may be out of range",
		"misc.Unchecked #bbbb lines=0 branches=0 [NOT in a pure package: unverified]",
	}
	details := []string{
		"port Store.Unused", "leaf.Checked #aaaa", "== job.Import @ job/job.go:1", "== job.Export @ job/job.go:1",
		"  400.E | Store.Put | return err | - | - | NONE(Store.Put) !SWALLOWED", "  300.E | ",
		" ledger rows omitted",
	}
	for _, tc := range []struct {
		maxBytes int
		want     []string
	}{
		{1000, summary},
		{1600, append(append([]string{}, summary...), trusted...)},
		{3000, append(append(append([]string{}, summary...), trusted...), details...)},
		{12000, append(append(append([]string{}, summary...), trusted...), details...)},
	} {
		out := view.Render(p, nil, tc.maxBytes)
		if len(out) > tc.maxBytes || !strings.Contains(out, "lines omitted; raise -budget]") {
			t.Errorf("budget %d: got %d bytes without a word about it:\n%s", tc.maxBytes, len(out), out)
		}
		for _, want := range tc.want {
			if !strings.Contains(out, want) {
				t.Errorf("budget %d drops %q:\n%s", tc.maxBytes, want, out)
			}
		}
	}

	// The same holds for a single function, whose section names only what concerns it.
	out := view.Render(p, []string{"Import"}, 1600)
	for _, want := range []string{"functions=1/2 failure_rows=400", "== STATE_MATRIX job.State", "  ? job.Import L7 calls time.Now", "400.E", "ledger rows omitted"} {
		if !strings.Contains(out, want) {
			t.Errorf("the view of one function drops %q:\n%s", want, out)
		}
	}
	for _, foreign := range []string{"job.Export L9", "misc.Unchecked", "== job.Export"} {
		if strings.Contains(out, foreign) {
			t.Errorf("the view of one function mentions %q:\n%s", foreign, out)
		}
	}
}
