package oracle_test

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"example.com/pinset/internal/domain"
	"example.com/pinset/internal/oracle"
)

func buildGoscopeViewJSON(t *testing.T) []byte {
	t.Helper()
	binName := "goscope"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	bin := filepath.Join(t.TempDir(), binName)
	repoRoot := filepath.Join("..", "..", "..", "..")
	build := exec.Command("go", "build", "-o", bin, "./cmd/goscope")
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build goscope: %v\n%s", err, out)
	}
	pinsetDir := filepath.Join("..", "..")
	cmd := exec.Command(bin, "view", "-dir", pinsetDir, "-json", "./...")
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("goscope view -json: %v\n%s", err, exitErr.Stderr)
		}
		t.Fatalf("goscope view -json: %v", err)
	}
	return out
}

func freshWorld() (*oracle.World, domain.EvPlan) {
	w := oracle.NewWorld(
		map[string]domain.OID{"a": "oid-old", "b": "oid-old", "c": "oid-old"},
		map[string]string{"live": "old-manifest\n"},
	)
	return w, domain.EvPlan{
		ID:     "sess-oracle",
		Target: "oid-new",
		Mirrors: domain.Mirrors{
			Repos: [domain.MaxPins]string{"a", "b", "c"},
			Ref:   "refs/pinset/current",
			N:     3,
		},
		Paths: domain.Paths{
			Live:   "live",
			Staged: "staged",
			Backup: "backup-sess-oracle",
		},
	}
}

func plannedWorld(t *testing.T) (*oracle.World, domain.Session) {
	t.Helper()
	w, ev := freshWorld()
	s, err := w.Dispatch(domain.Session{}, ev)
	if err != nil || s.State != domain.StatePlanned {
		t.Fatalf("plan failed: state=%v err=%v", s.State, err)
	}
	w.SnapshotBaseline()
	return w, s
}

func TestOraclePromoteFaultMatrixAndLedgerComparison(t *testing.T) {
	viewBytes := buildGoscopeViewJSON(t)
	ir, err := oracle.ParseViewJSON(viewBytes)
	if err != nil {
		t.Fatalf("ParseViewJSON: %v", err)
	}

	// Discover the clean trace of EvPromote.
	cleanW, cleanS := plannedWorld(t)
	finalS, err := cleanW.Dispatch(cleanS, domain.EvPromote{})
	if err != nil || finalS.State != domain.StateCommitted {
		t.Fatalf("clean promote failed: state=%v err=%v", finalS.State, err)
	}
	cleanTrace := cleanW.Trace()
	if len(cleanTrace) < 10 {
		t.Fatalf("expected rich multi-step trace, got %d calls", len(cleanTrace))
	}

	var runs []oracle.RunResult

	// Inject faults on every single port call of EvPromote.
	for _, call := range cleanTrace {
		modes := []struct {
			label string
			fault oracle.Fault
		}{
			{label: "rejected", fault: oracle.Fault{Outcome: domain.OutcomeRejected, ApplyEffect: false, Err: oracle.ErrInjected}},
		}
		if call.Port == "Refs.Advance" || call.Port == "Refs.Restore" {
			modes = append(modes,
				struct {
					label string
					fault oracle.Fault
				}{label: "unknown-landed", fault: oracle.Fault{Outcome: domain.OutcomeUnknown, ApplyEffect: true, Err: nil}},
				struct {
					label string
					fault oracle.Fault
				}{label: "unknown-unlanded", fault: oracle.Fault{Outcome: domain.OutcomeUnknown, ApplyEffect: false, Err: nil}},
			)
		}

		for _, m := range modes {
			name := fmt.Sprintf("step%d-%s-%s", call.Seq, call.Port, m.label)
			w, s := plannedWorld(t)
			w.SetFault(call.Seq, m.fault)
			got, derr := w.Dispatch(s, domain.EvPromote{})
			tr := w.Trace()
			res := w.Residue()

			// Strict runtime invariants on every injected fault:
			// 1. No forward mutations after the fault point.
			for _, after := range tr[call.Seq:] {
				if after.Port == "Refs.Advance" || after.Port == "Files.Rename" {
					t.Errorf("%s: forward mutation %s ran after fault at %s", name, after, call)
				}
			}
			// 2. Must never commit after a fault.
			if derr == nil && got.State == domain.StateCommitted {
				t.Errorf("%s: unexpectedly landed in StateCommitted", name)
			}
			// 3. Any non-error landing state must carry a non-zero Cause.
			if derr == nil && got.Cause == domain.CauseNone {
				t.Errorf("%s: landed in state %d with CauseNone", name, got.State)
			}
			// 4. On Unknown, zero blind compensation calls may execute.
			if m.fault.Outcome == domain.OutcomeUnknown && len(res.Undos) > 0 {
				t.Errorf("%s: blind undo executed after Unknown: %v", name, res.Undos)
			}

			// Verify exact (op, args) residue on key high-value scenarios.
			if call.Port == "Refs.Advance" && strings.HasPrefix(call.Args, "b@") && m.label == "unknown-landed" {
				if got.State != domain.StateInDoubt {
					t.Errorf("%s: got state %d, want StateInDoubt", name, got.State)
				}
				if len(res.Refs) != 2 || res.Refs[0].Repo != "a" || res.Refs[1].Repo != "b" {
					t.Errorf("%s: expected surviving refs [a, b], got %+v", name, res.Refs)
				}
				if curC, _ := w.RefValue("c"); curC != "oid-old" {
					t.Errorf("%s: mirror c should remain oid-old, got %s", name, curC)
				}
			}
			if call.Port == "Files.Rename" && call.Args == "staged->live" {
				// With full revertBatch integrated, failing the second rename rolls back both the
				// backup manifest rename and all promoted mirror refs, and discards the staged file.
				if got.State != domain.StateRolledBack {
					t.Errorf("%s: got state %d, want StateRolledBack", name, got.State)
				}
				if len(res.Refs) != 0 {
					t.Errorf("%s: expected all mirror refs restored, got refs=%+v", name, res.Refs)
				}
				for _, fd := range res.Files {
					if fd.Path != "staged" {
						t.Errorf("%s: unexpected surviving file residue %+v (only staged discard expected)", name, fd)
					}
				}
			}

			for _, entry := range []string{"promoteBatch", "Dispatch"} {
				runs = append(runs, oracle.RunResult{
					Name: name, EntryFunc: entry, Event: "EvPromote", Start: s.State,
					FaultCall: call, Fault: m.fault, Landing: got, Err: derr, Trace: tr, Residue: res,
				})
			}
		}
	}

	t.Logf("%d runs compared", len(runs))

	// goscope v0.6 had 18 discrepancies here: no matrix column for Dispatch, no row for the ports
	// that fail inside promoteBatch, and SWALLOWED on every landing in a state of trouble.
	if ds := oracle.CompareWithLedger(runs, ir); len(ds) > 0 {
		t.Errorf("the ledger does not tell what %d real runs did:\n%s", len(runs), oracle.FormatReport(ds))
	}
}

// TestLedgerCoversEveryEvent injects a fault into every port call of every other event, too. Some
// row of the ledger has to tell the truth about each run.
func TestLedgerCoversEveryEvent(t *testing.T) {
	ir, err := oracle.ParseViewJSON(buildGoscopeViewJSON(t))
	if err != nil {
		t.Fatalf("ParseViewJSON: %v", err)
	}
	// interrupted promotes with a fault at the nth call of a port.
	interrupted := func(port string, nth int, f oracle.Fault) func() (*oracle.World, domain.Session, domain.Event) {
		return func() (*oracle.World, domain.Session, domain.Event) {
			probe, s := plannedWorld(t)
			if _, err := probe.Dispatch(s, domain.EvPromote{}); err != nil {
				t.Fatal(err)
			}
			w, s := plannedWorld(t)
			left := nth
			for _, c := range probe.Trace() {
				if c.Port == port {
					left--
				}
				if left == 0 {
					w.SetFault(c.Seq, f)
					break
				}
			}
			got, err := w.Dispatch(s, domain.EvPromote{})
			if err != nil {
				t.Fatal(err)
			}
			w.ClearFaults()
			w.SnapshotBaseline()
			return w, got, domain.EvRecover{}
		}
	}
	unknown := oracle.Fault{Outcome: domain.OutcomeUnknown, ApplyEffect: true, Err: nil}
	refused := oracle.Fault{Outcome: domain.OutcomeRejected, ApplyEffect: false, Err: oracle.ErrInjected}
	planned := func(ev domain.Event) func() (*oracle.World, domain.Session, domain.Event) {
		return func() (*oracle.World, domain.Session, domain.Event) {
			w, s := plannedWorld(t)
			return w, s, ev
		}
	}

	var runs []oracle.RunResult
	for _, sc := range []struct {
		name, event, entry string
		landing            domain.PinState // without a fault
		start              func() (*oracle.World, domain.Session, domain.Event)
	}{
		{"plan", "EvPlan", "planBatch", domain.StatePlanned, func() (*oracle.World, domain.Session, domain.Event) {
			w, ev := freshWorld()
			return w, domain.Session{}, ev
		}},
		{"abort", "EvAbort", "abortBatch", domain.StateIdle, planned(domain.EvAbort{Acknowledge: false})},
		{"inspect", "EvInspect", "inspectBatch", domain.StatePlanned, planned(domain.EvInspect{})},
		{"recover-after-timeout", "EvRecover", "recoverBatch", domain.StateRolledBack, interrupted("Refs.Advance", 2, unknown)},
		{"recover-after-publish", "EvRecover", "recoverBatch", domain.StateRolledBack, interrupted("Log.Append", 10, refused)},
		{"recover-after-commit", "EvRecover", "recoverBatch", domain.StateCommitted, interrupted("Log.Save", 3, refused)},
	} {
		clean, s, ev := sc.start()
		if got, err := clean.Dispatch(s, ev); err != nil || got.State != sc.landing {
			t.Errorf("%s: the clean run landed in %s, err=%v; want %s", sc.name, oracle.StateConst(got.State), err, oracle.StateConst(sc.landing))
		}
		for _, call := range clean.Trace() {
			faults := []oracle.Fault{refused}
			if call.Port == "Refs.Restore" {
				faults = append(faults, unknown, oracle.Fault{Outcome: domain.OutcomeUnknown, ApplyEffect: false, Err: nil})
			}
			for _, f := range faults {
				w, s, ev := sc.start()
				w.SetFault(call.Seq, f)
				got, err := w.Dispatch(s, ev)
				for _, entry := range []string{sc.entry, "Dispatch"} {
					runs = append(runs, oracle.RunResult{
						Name: fmt.Sprintf("%s-step%d-%s-outcome%d", sc.name, call.Seq, call.Port, f.Outcome), EntryFunc: entry, Event: sc.event, Start: s.State,
						FaultCall: call, Fault: f, Landing: got, Err: err, Trace: w.Trace(), Residue: w.Residue(),
					})
				}
			}
		}
	}
	t.Logf("%d runs compared", len(runs))
	if len(runs) < 60 {
		t.Errorf("only %d runs; the scenarios no longer reach the code", len(runs))
	}
	if ds := oracle.CompareWithLedger(runs, ir); len(ds) > 0 {
		t.Errorf("the ledger does not tell what %d real runs did:\n%s", len(runs), oracle.FormatReport(ds))
	}
}

// TestComparisonNoticesWhatALedgerHides guards the comparison itself with the kinds of rows that
// goscope v0.6 printed.
func TestComparisonNoticesWhatALedgerHides(t *testing.T) {
	w, s := plannedWorld(t)
	fault := oracle.Fault{Outcome: domain.OutcomeUnknown, ApplyEffect: false, Err: nil}
	clean, cs := plannedWorld(t)
	if _, err := clean.Dispatch(cs, domain.EvPromote{}); err != nil {
		t.Fatal(err)
	}
	advances := slices.DeleteFunc(clean.Trace(), func(c oracle.Call) bool { return c.Port != "Refs.Advance" })
	w.SetFault(advances[1].Seq, fault)
	got, err := w.Dispatch(s, domain.EvPromote{})
	if err != nil {
		t.Fatal(err)
	}
	run := oracle.RunResult{
		Name: "second advance", EntryFunc: "promoteBatch", Event: "EvPromote", Start: s.State,
		FaultCall: advances[1], Fault: fault, Landing: got, Err: nil, Trace: w.Trace(), Residue: w.Residue(),
	}
	if left := run.Left(); !slices.Equal(left, []string{"Log.Save", "Log.Append", "Refs.Advance"}) {
		t.Fatalf("the run left %v", left)
	}
	truth := oracle.FailureRow{
		ID: "3.U", Step: "pinset.advanceOne > Refs.Advance", Action: "", Committed: nil, Unknown: []string{"Refs.Advance"}, Undo: "NONE(...)",
		Residue: []string{"Log.Save", "Log.Append (prior iterations)", "Refs.Advance (prior iterations)", "Log.Append"},
		Lands:   []string{"StateInDoubt"}, Flags: nil,
	}
	for _, tc := range []struct {
		want   string
		change func(*oracle.FailureRow, *oracle.StateMatrix)
	}{
		{"", func(*oracle.FailureRow, *oracle.StateMatrix) {}},
		{oracle.KindMissingDispatchMatrix, func(_ *oracle.FailureRow, m *oracle.StateMatrix) { m.Events[0] = "internal/pinset.promoteBatch" }},
		{oracle.KindMissingMove, func(_ *oracle.FailureRow, m *oracle.StateMatrix) { m.Cells[0][0] = "StateCommitted" }},
		{oracle.KindMissingFailureRow, func(r *oracle.FailureRow, _ *oracle.StateMatrix) { r.ID = "3.E" }},
		{oracle.KindMissingLanding, func(r *oracle.FailureRow, _ *oracle.StateMatrix) { r.Lands = []string{"StateRolledBack"} }},
		{oracle.KindHiddenResidue, func(r *oracle.FailureRow, _ *oracle.StateMatrix) { r.Residue = []string{"Log.Save", "Log.Append"} }},
		{oracle.KindHiddenResidue, func(r *oracle.FailureRow, _ *oracle.StateMatrix) { r.Unknown = nil }},
		{oracle.KindInventedResidue, func(r *oracle.FailureRow, _ *oracle.StateMatrix) { r.Residue = append(r.Residue, "Files.Rename") }},
		{oracle.KindFalseSwallowed, func(r *oracle.FailureRow, _ *oracle.StateMatrix) { r.Flags = []string{"SWALLOWED"} }},
	} {
		row := truth
		m := oracle.StateMatrix{State: "PinState", States: []string{"StatePlanned"}, Events: []string{"internal/pinset.Dispatch(EvPromote)"}, Cells: [][]string{{"StateCommitted|StateInDoubt (via StateApplying)"}}}
		tc.change(&row, &m)
		ds := oracle.CompareWithLedger([]oracle.RunResult{run}, oracle.ViewIR{
			Version: 3, Module: "", Matrices: []oracle.StateMatrix{m},
			Funcs: []oracle.FuncView{{ID: "internal/pinset.promoteBatch", Name: "promoteBatch", Failures: []oracle.FailureRow{row}}},
		})
		if tc.want == "" && len(ds) != 0 || tc.want != "" && (len(ds) != 1 || ds[0].Kind != tc.want) {
			t.Errorf("want %q, got:\n%s", tc.want, oracle.FormatReport(ds))
		}
	}
}

func TestOraclePerArgumentIdentityResidue(t *testing.T) {
	// Scenario 1 (Bug #1 analogue): two renames, only the second is undone -> first rename residue MUST remain visible.
	w1 := oracle.NewWorld(
		map[string]domain.OID{"a": "old"},
		map[string]string{"live": "v1", "staged": "v2"},
	)
	if err := w1.Files().Rename("live", "backup-s1"); err != nil {
		t.Fatalf("rename 1: %v", err)
	}
	if err := w1.Files().Rename("staged", "live"); err != nil {
		t.Fatalf("rename 2: %v", err)
	}
	if err := w1.Files().RenameBack("staged", "live"); err != nil {
		t.Fatalf("rename-back 2: %v", err)
	}
	res1 := w1.Residue()
	if !res1.HasReversibleResidue() || len(res1.Files) != 2 {
		t.Fatalf("expected live missing + backup-s1 surviving residue, got %+v", res1.Files)
	}

	// Scenario 2 (Bug #2a analogue): three refs advanced, only mirror b restored -> a and c MUST remain visible.
	w2 := oracle.NewWorld(
		map[string]domain.OID{"a": "old", "b": "old", "c": "old"},
		nil,
	)
	for _, repo := range []string{"a", "b", "c"} {
		if out := w2.Refs().Advance(domain.Pin{Repo: repo, Ref: "refs/pinset/current", Old: "old", New: "new"}); out != domain.OutcomeDone {
			t.Fatalf("advance %s: %v", repo, out)
		}
	}
	if out := w2.Refs().Restore(domain.Pin{Repo: "b", Ref: "refs/pinset/current", Old: "old", New: "new"}); out != domain.OutcomeDone {
		t.Fatalf("restore b: %v", out)
	}
	res2 := w2.Residue()
	gotRepos := make([]string, 0, len(res2.Refs))
	for _, d := range res2.Refs {
		gotRepos = append(gotRepos, d.Repo)
	}
	if !slices.Equal(gotRepos, []string{"a", "c"}) {
		t.Fatalf("surviving ref residue = %v, want [a c]", gotRepos)
	}

	// Scenario 3 (failing undo): second rename fails AND undo of first rename fails -> recorded in FailedUndos + surviving residue.
	w3 := oracle.NewWorld(
		nil,
		map[string]string{"live": "v1", "staged": "v2"},
	)
	w3.SetFault(2, oracle.Fault{Outcome: domain.OutcomeRejected, Err: oracle.ErrInjected})
	w3.SetFault(3, oracle.Fault{Outcome: domain.OutcomeRejected, Err: oracle.ErrInjected})
	if err := w3.Files().Rename("live", "backup-s1"); err != nil {
		t.Fatalf("rename 1: %v", err)
	}
	if err := w3.Files().Rename("staged", "live"); !errors.Is(err, oracle.ErrInjected) {
		t.Fatalf("rename 2 err = %v, want ErrInjected", err)
	}
	if err := w3.Files().RenameBack("live", "backup-s1"); !errors.Is(err, oracle.ErrInjected) {
		t.Fatalf("rename-back 1 err = %v, want ErrInjected", err)
	}
	res3 := w3.Residue()
	if len(res3.FailedUndos) != 1 || res3.FailedUndos[0].Port != "Files.RenameBack" || res3.FailedUndos[0].Args != "live<-backup-s1" {
		t.Fatalf("unexpected FailedUndos: %+v", res3.FailedUndos)
	}
	if !res3.HasReversibleResidue() {
		t.Fatalf("expected surviving file residue after failed undo")
	}
}
