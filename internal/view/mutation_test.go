package view_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/local/goscope/internal/guard"
	"github.com/local/goscope/internal/loader"
	"github.com/local/goscope/internal/view"
)

// The harness mutates the shop fixture and checks that the reader of a view diff can never
// be told "no change" about a behavioural edit.

const (
	submitGo  = "internal/order/submit.go"
	pricingGo = "internal/pricing/pricing.go"
	portsGo   = "internal/order/ports.go"
	domainGo  = "internal/domain/domain.go"
	configGo  = ".goscope.json"
)

type edit struct{ file, old, new string }

type mutant struct {
	name  string
	edits []edit
	// want are substrings the rendered diff or the new kernel findings must mention.
	want []string
}

func copyShop(t *testing.T) string { return copyTree(t, filepath.Join("testdata", "shop")) }

// copyTree copies a module, normalizing line endings so edits match on every checkout.
func copyTree(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), []byte(strings.ReplaceAll(string(raw), "\r\n", "\n")), 0o644)
	})
	if err != nil {
		t.Fatalf("copy fixture: %v", err)
	}
	return dst
}

func apply(t *testing.T, dir string, edits []edit) {
	t.Helper()
	for _, e := range edits {
		path := filepath.Join(dir, filepath.FromSlash(e.file))
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", e.file, err)
		}
		if n := strings.Count(string(raw), e.old); n != 1 {
			t.Fatalf("edit of %s must match exactly once, matched %d: %q", e.file, n, e.old)
		}
		if err := os.WriteFile(path, []byte(strings.Replace(string(raw), e.old, e.new, 1)), 0o644); err != nil {
			t.Fatalf("write %s: %v", e.file, err)
		}
	}
}

type snapshot struct {
	prog   *view.Program
	kernel map[string]bool // rule + message, without positions
}

func observe(t *testing.T, dir string) snapshot {
	t.Helper()
	ws, err := loader.Load(loader.Options{Dir: dir, Patterns: []string{"./..."}, IncludeTests: true})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	s := snapshot{kernel: map[string]bool{}}
	for _, f := range guard.Run(ws, guard.Options{MaxBytes: 100000}).Findings {
		//goscope:non-exhaustive: only kernel and config rules are collected
		switch f.Rule {
		case guard.RuleCompileError:
			t.Fatalf("mutant must type-check: %s:%d %s", f.File, f.Line, f.Message)
		case guard.RuleConfigError, guard.RuleLogicKernel, guard.RuleLogicFGCBV, guard.RuleLogicEffectRow, guard.RulePureLeaf:
			s.kernel[string(f.Rule)+" "+f.Message] = true
		}
	}
	s.prog, err = view.View(ws, nil)
	if err != nil {
		t.Fatalf("view: %v", err)
	}
	return s
}

// judge returns the semantic diff, its rendering, and the kernel findings new in head.
func judge(t *testing.T, base, head snapshot) (view.Report, string, []string) {
	t.Helper()
	rep, err := view.Diff(base.prog, head.prog)
	if err != nil {
		t.Fatalf("diff: %v", err)
	}
	var fresh []string
	for k := range head.kernel {
		if !base.kernel[k] {
			fresh = append(fresh, k)
		}
	}
	return rep, view.FormatDiff(rep, "fixture", nil, 100000), fresh
}

func semanticMutants() []mutant {
	const reserve = "\thold, err := stock.Reserve(o.SKU, o.Qty)\n\tif err != nil {\n\t\treturn o, err\n\t}\n"
	const release = "\t\treleaseErr := stock.Release(hold)\n\t\tif releaseErr != nil {\n\t\t\treturn o, releaseErr\n\t\t}\n"
	const save = "\tsaveErr := orders.Save(placed)\n\tif saveErr != nil {\n\t\treturn o, saveErr\n\t}\n"
	const unknownCase = "\tcase domain.ChargeUnknown:\n\t\treturn o, ErrChargeUnknown\n"
	return []mutant{
		{name: "reorder charge before reserve", want: []string{"effect order"}, edits: []edit{
			{submitGo, reserve + "\tstatus := pay.Charge(o.ID, total)\n", "\tstatus := pay.Charge(o.ID, total)\n" + reserve},
		}},
		{name: "reorder save before charge outcome", want: []string{"effect order"}, edits: []edit{
			{submitGo, "\tstatus := pay.Charge(o.ID, total)\n", "\tfirstErr := orders.Save(o)\n\tif firstErr != nil {\n\t\treturn o, firstErr\n\t}\n\tstatus := pay.Charge(o.ID, total)\n"},
		}},
		{name: "guard boundary", want: []string{"total"}, edits: []edit{{submitGo, "total <= 0", "total < 0"}}},
		{name: "guard polarity", edits: []edit{{submitGo, "o.State != domain.StateDraft", "o.State == domain.StatePlaced"}}},
		{name: "drop compensation", want: []string{"Stock.Release"}, edits: []edit{
			{submitGo, release, "\t\t_ = hold\n"},
		}},
		{name: "compensate on unknown outcome", want: []string{"Stock.Release", "!UNDO-WHILE-UNKNOWN"}, edits: []edit{
			{submitGo, unknownCase, "\tcase domain.ChargeUnknown:\n\t\tundoErr := stock.Release(hold)\n\t\tif undoErr != nil {\n\t\t\treturn o, undoErr\n\t\t}\n\t\treturn o, ErrChargeUnknown\n"},
		}},
		{name: "swallow compensation failure", edits: []edit{
			{submitGo, "\t\t\treturn o, releaseErr\n", "\t\t\treturn o, ErrDeclined\n"},
		}},
		{name: "unknown outcome falls through to save", want: []string{"!CONTINUES(Orders.Save)"}, edits: []edit{
			{submitGo, unknownCase, "\tcase domain.ChargeUnknown:\n"},
		}},
		{name: "rejected reported as success", want: []string{"ErrDeclined", "!SWALLOWED"}, edits: []edit{
			{submitGo, "\t\treturn o, ErrDeclined\n", "\t\treturn o, nil\n"},
		}},
		{name: "wrong sentinel", edits: []edit{
			{submitGo, "return o, ErrEmpty", "return o, ErrDeclined"},
		}},
		{name: "swallow save error", want: []string{"Orders.Save", "!SWALLOWED"}, edits: []edit{
			{submitGo, save, "\tsaveErr := orders.Save(placed)\n\tif saveErr != nil {\n\t\treturn o, nil\n\t}\n"},
		}},
		{name: "drop save error check", want: []string{"Orders.Save", "!UNCHECKED"}, edits: []edit{
			{submitGo, save, "\t_ = orders.Save(placed)\n"},
		}},
		{name: "save the old snapshot", edits: []edit{
			{submitGo, "orders.Save(placed)", "orders.Save(o)"},
		}},
		{name: "return the old snapshot", edits: []edit{
			{submitGo, "return placed, nil", "return o, nil"},
		}},
		{name: "charge argument", edits: []edit{{submitGo, "pay.Charge(o.ID, total)", "pay.Charge(o.SKU, total)"}}},
		{name: "charge amount bypasses price", edits: []edit{{submitGo, "pay.Charge(o.ID, total)", "pay.Charge(o.ID, o.Unit)"}}},
		{name: "duplicate charge", want: []string{"Pay.Charge"}, edits: []edit{
			{submitGo, "\tplaced := pricing.Place(o, total)\n", "\tagain := pay.Charge(o.ID, total)\n\tif again != domain.ChargeDone {\n\t\treturn o, ErrDeclined\n\t}\n\tplaced := pricing.Place(o, total)\n"},
		}},
		{name: "hidden effect through unclassified call", want: []string{"os.Remove"}, edits: []edit{
			{submitGo, "import (\n\t\"errors\"\n", "import (\n\t\"errors\"\n\t\"os\"\n"},
			{submitGo, "\tplaced := pricing.Place(o, total)\n", "\trmErr := os.Remove(o.ID)\n\tif rmErr != nil {\n\t\treturn o, rmErr\n\t}\n\tplaced := pricing.Place(o, total)\n"},
		}},
		{name: "goroutine", want: []string{"go introduces"}, edits: []edit{
			{submitGo, "\tsaveErr := orders.Save(placed)\n", "\tgo orders.Save(o)\n\tsaveErr := orders.Save(placed)\n"},
		}},
		{name: "defer", want: []string{"defer"}, edits: []edit{
			{submitGo, "\tstatus := pay.Charge(o.ID, total)\n", "\tdefer stock.Release(hold)\n\tstatus := pay.Charge(o.ID, total)\n"},
		}},
		{name: "global state", want: []string{"seen"}, edits: []edit{
			{submitGo, "// Submit places", "var seen int\n\n// Submit places"},
			{submitGo, "\tplaced := pricing.Place(o, total)\n", "\tseen++\n\tplaced := pricing.Place(o, total)\n"},
		}},
		{name: "pure constant", want: []string{"bulkQty"}, edits: []edit{{pricingGo, "const bulkQty = 10", "const bulkQty = 11"}}},
		{name: "pure comparison", want: []string{"Price"}, edits: []edit{{pricingGo, "o.Qty >= bulkQty", "o.Qty > bulkQty"}}},
		{name: "pure arithmetic", want: []string{"Price"}, edits: []edit{{pricingGo, "total / 10", "total / 9"}}},
		{name: "pure state assignment", want: []string{"Place"}, edits: []edit{{pricingGo, "placed.State = domain.StatePlaced", "placed.State = domain.StateDraft"}}},
		{name: "pure dropped write", want: []string{"Place"}, edits: []edit{{pricingGo, "\tplaced.Total = total\n", "\t_ = total\n"}}},
		{name: "pure leaf gains panic", want: []string{"panic"}, edits: []edit{{pricingGo, "\treturn total\n}", "\tif total < 0 {\n\t\tpanic(\"negative\")\n\t}\n\treturn total\n}"}}},
		{name: "drop state case", want: []string{"UNHANDLED"}, edits: []edit{
			{submitGo, "\tcase domain.StateCancelled:\n\t\treturn o, nil\n", ""},
		}},
		{name: "cancel from placed", want: []string{"StatePlaced"}, edits: []edit{
			{submitGo, "\tcase domain.StateDraft:\n", "\tcase domain.StateDraft, domain.StatePlaced:\n"},
			{submitGo, "\tcase domain.StatePlaced:\n\t\treturn o, ErrNotDraft\n", ""},
		}},
		{name: "transition target", edits: []edit{{submitGo, "next.State = domain.StateCancelled", "next.State = domain.StatePlaced"}}},
		{name: "new state", want: []string{"StateShipped"}, edits: []edit{
			{domainGo, "\tStateCancelled\n)", "\tStateCancelled\n\tStateShipped\n)"},
		}},
		{name: "state order", edits: []edit{
			{domainGo, "\tStateDraft State = iota\n\tStatePlaced\n", "\tStatePlaced State = iota\n\tStateDraft\n"},
		}},
		{name: "outcome values", edits: []edit{
			{domainGo, "\tChargeRejected\n\tChargeUnknown\n", "\tChargeUnknown\n\tChargeRejected\n"},
		}},
		{name: "narrower money type", want: []string{"Money"}, edits: []edit{{domainGo, "type Money int64", "type Money int32"}}},
		{name: "struct field added", want: []string{"Order"}, edits: []edit{{domainGo, "\tState State\n}", "\tState State\n\tNote  string\n}"}}},
		{name: "sentinel message", edits: []edit{{submitGo, "payment declined", "card declined"}}},
		{name: "sentinel aliasing", edits: []edit{{submitGo, "ErrDeclined      = errors.New(\"payment declined\")", "ErrDeclined      = ErrNotDraft"}}},
		{name: "port result type", edits: []edit{
			{portsGo, "Save(o domain.Order) error", "Save(o domain.Order) (bool, error)"},
			{submitGo, "saveErr := orders.Save(placed)", "_, saveErr := orders.Save(placed)"},
			{submitGo, "err := orders.Save(next)", "_, err := orders.Save(next)"},
		}},
		{name: "port contract kind", want: []string{"Orders.Save"}, edits: []edit{{configGo, `"Orders.Save": {"kind": "write"}`, `"Orders.Save": {"kind": "read"}`}}},
		{name: "port idempotency", want: []string{"Stock.Release"}, edits: []edit{{configGo, `"idempotent": true`, `"idempotent": false`}}},
		{name: "undo pairing removed", want: []string{"Stock.Release"}, edits: []edit{
			{configGo, `{"kind": "undo", "compensates": "Stock.Reserve", "idempotent": true}`, `{"kind": "write", "idempotent": true}`},
		}},
		{name: "leaf leaves pure scope", edits: []edit{{configGo, `"pure_packages": ["internal/pricing"],`, ""}}},
		{name: "effects directive narrowed", want: []string{"undeclared effect"}, edits: []edit{
			{submitGo, "//goscope:effects Stock.Reserve, Pay.Charge, Stock.Release, Orders.Save", "//goscope:effects Stock.Reserve, Pay.Charge, Orders.Save"},
		}},
	}
}

func cosmeticMutants() []mutant {
	return []mutant{
		{name: "rename locals", edits: []edit{
			{submitGo, "\thold, err := stock.Reserve(o.SKU, o.Qty)\n\tif err != nil {\n\t\treturn o, err\n", "\treservation, failed := stock.Reserve(o.SKU, o.Qty)\n\tif failed != nil {\n\t\treturn o, failed\n"},
			{submitGo, "stock.Release(hold)", "stock.Release(reservation)"},
		}},
		{name: "rename parameters and ports", edits: []edit{
			{submitGo, "func Submit(o domain.Order, stock Stock, pay Pay, orders Orders)", "func Submit(in domain.Order, warehouse Stock, gateway Pay, repo Orders)"},
			{submitGo, "if o.State != domain.StateDraft {\n\t\treturn o, ErrNotDraft", "if in.State != domain.StateDraft {\n\t\treturn in, ErrNotDraft"},
			{submitGo, "pricing.Price(o)", "pricing.Price(in)"},
			{submitGo, "return o, ErrEmpty", "return in, ErrEmpty"},
			{submitGo, "stock.Reserve(o.SKU, o.Qty)\n\tif err != nil {\n\t\treturn o, err", "warehouse.Reserve(in.SKU, in.Qty)\n\tif err != nil {\n\t\treturn in, err"},
			{submitGo, "pay.Charge(o.ID, total)", "gateway.Charge(in.ID, total)"},
			{submitGo, "stock.Release(hold)", "warehouse.Release(hold)"},
			{submitGo, "return o, releaseErr", "return in, releaseErr"},
			{submitGo, "return o, ErrDeclined", "return in, ErrDeclined"},
			{submitGo, "return o, ErrChargeUnknown", "return in, ErrChargeUnknown"},
			{submitGo, "pricing.Place(o, total)\n\tsaveErr := orders.Save(placed)\n\tif saveErr != nil {\n\t\treturn o, saveErr", "pricing.Place(in, total)\n\tsaveErr := repo.Save(placed)\n\tif saveErr != nil {\n\t\treturn in, saveErr"},
		}},
		{name: "comments and blank lines", edits: []edit{
			{submitGo, "\ttotal := pricing.Price(o)\n", "\n\t// Price first.\n\n\ttotal := pricing.Price(o) // trailing\n"},
			{pricingGo, "// Price computes", "// Price (documented differently) computes"},
		}},
		{name: "redundant parentheses", edits: []edit{
			{submitGo, "if total <= 0 {", "if (total) <= (0) {"},
			{pricingGo, "o.Qty >= bulkQty", "(o.Qty) >= (bulkQty)"},
		}},
		{name: "rename pure locals", edits: []edit{
			{pricingGo, "total := o.Unit * domain.Money(o.Qty)\n\tif o.Qty >= bulkQty {\n\t\ttotal -= total / 10\n\t}\n\treturn total", "sum := o.Unit * domain.Money(o.Qty)\n\tif o.Qty >= bulkQty {\n\t\tsum -= sum / 10\n\t}\n\treturn sum"},
			{pricingGo, "placed := o\n\tplaced.Total = total\n\tplaced.State = domain.StatePlaced\n\treturn placed", "out := o\n\tout.Total = total\n\tout.State = domain.StatePlaced\n\treturn out"},
		}},
		{name: "rename constant value spelling", edits: []edit{{pricingGo, "const bulkQty = 10", "const bulkQty = 5 + 5"}}},
		{name: "reorder directive list", edits: []edit{
			{submitGo, "//goscope:effects Stock.Reserve, Pay.Charge, Stock.Release, Orders.Save", "//goscope:effects Orders.Save,Stock.Release,  Pay.Charge, Stock.Reserve"},
			{submitGo, "Draft -> Placed", "Draft  ->  Placed"},
		}},
		{name: "rename interface parameter names", edits: []edit{{portsGo, "Reserve(sku string, qty int)", "Reserve(item string, count int)"}}},
		{name: "move declarations between files", edits: []edit{
			{portsGo, "// Orders persists order snapshots.\ntype Orders interface {\n\tSave(o domain.Order) error\n}\n", ""},
			{submitGo, "// Submit places", "// Orders persists order snapshots.\ntype Orders interface {\n\tSave(o domain.Order) error\n}\n\n// Submit places"},
		}},
	}
}

func TestMutationHarness(t *testing.T) {
	base := observe(t, copyShop(t))
	if len(base.kernel) != 0 || len(base.prog.Errors) != 0 {
		t.Fatalf("fixture must be clean: %v %v", base.kernel, base.prog.Errors)
	}

	t.Run("semantic", func(t *testing.T) {
		mutants := semanticMutants()
		killed, byView, byKernel := 0, 0, 0
		for _, m := range mutants {
			t.Run(m.name, func(t *testing.T) {
				dir := copyShop(t)
				apply(t, dir, m.edits)
				rep, rendered, fresh := judge(t, base, observe(t, dir))
				if rep.Empty() && len(fresh) == 0 {
					t.Fatalf("SILENT SURVIVOR: empty diff and no new kernel finding")
				}
				killed++
				if !rep.Empty() {
					byView++
				}
				if len(fresh) > 0 {
					byKernel++
				}
				evidence := rendered + "\n" + strings.Join(fresh, "\n")
				for _, want := range m.want {
					if !strings.Contains(evidence, want) {
						t.Errorf("evidence does not mention %q:\n%s", want, evidence)
					}
				}
			})
		}
		t.Logf("semantic mutants killed %d/%d (view diff %d, kernel gate %d)", killed, len(mutants), byView, byKernel)
	})

	t.Run("cosmetic", func(t *testing.T) {
		mutants := cosmeticMutants()
		silent := 0
		for _, m := range mutants {
			t.Run(m.name, func(t *testing.T) {
				dir := copyShop(t)
				apply(t, dir, m.edits)
				rep, rendered, fresh := judge(t, base, observe(t, dir))
				if !rep.Empty() || len(fresh) != 0 {
					t.Fatalf("cosmetic edit is not invisible:\n%s\n%s", rendered, strings.Join(fresh, "\n"))
				}
				silent++
			})
		}
		t.Logf("cosmetic mutants with empty diff %d/%d", silent, len(mutants))
	})
}

func TestShopView(t *testing.T) {
	s := observe(t, copyShop(t))
	out := view.Render(s.prog, nil, 20000)
	for _, want := range []string{
		"functions=2/2", "ledger_warnings=0", "unknown_effects=0", "kernel_violations=0",
		"2.U | Pay.Charge", "NONE(Stock.Reserve)", "Stock.Release(hold); return o, ErrDeclined",
		"StateDraft | StateCancelled | StatePlaced",
		"internal/pricing.Price #", "lines=7 branches=1",
		"port Pay.Charge kind=external outcome=three_valued idempotent=false [declared]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("view missing %q:\n%s", want, out)
		}
	}
	again := view.Render(observe(t, copyShop(t)).prog, nil, 20000)
	if out != again {
		t.Errorf("view is not deterministic:\n%s\n---\n%s", out, again)
	}
	small := view.Render(s.prog, nil, 600)
	if len(small) > 600 || !strings.Contains(small, "omitted") && !strings.Contains(small, "truncat") {
		t.Errorf("budget must cap output and say so (%d bytes):\n%s", len(small), small)
	}

	raw, err := s.prog.Encode()
	if err != nil {
		t.Fatal(err)
	}
	back, err := view.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := view.Diff(back, s.prog)
	if err != nil || !rep.Empty() {
		t.Errorf("snapshot round trip: err=%v changes=%+v", err, rep.Changes)
	}
}

func TestLedgerUndoWhileUnknown(t *testing.T) {
	dir := copyShop(t)
	apply(t, dir, []edit{{
		submitGo,
		"\tcase domain.ChargeUnknown:\n\t\treturn o, ErrChargeUnknown\n",
		"\tcase domain.ChargeUnknown:\n\t\tundoErr := stock.Release(hold)\n\t\tif undoErr != nil {\n\t\t\treturn o, undoErr\n\t\t}\n\t\treturn o, ErrChargeUnknown\n",
	}})
	out := view.Render(observe(t, dir).prog, nil, 20000)
	for _, want := range []string{
		"ledger_warnings=2",
		"2.U | Pay.Charge | Stock.Release(hold); return o, ErrChargeUnknown | Stock.Reserve | Pay.Charge | Stock.Release !UNDO-WHILE-UNKNOWN",
		"2.U+E | Pay.Charge then Stock.Release | Stock.Release(hold) FAILS; return o, undoErr | Stock.Reserve | Pay.Charge,Stock.Release | NONE(Stock.Reserve) !UNDO-WHILE-UNKNOWN",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("view missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "2.R+E | Pay.Charge then Stock.Release | Stock.Release(hold) FAILS; return o, releaseErr | Stock.Reserve | Stock.Release | NONE(Stock.Reserve) !UNDO-WHILE-UNKNOWN") {
		t.Errorf("2.R+E must not be flagged UNDO-WHILE-UNKNOWN:\n%s", out)
	}
}
