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

func plannedWorld(t *testing.T) (*oracle.World, domain.Session) {
	t.Helper()
	w := oracle.NewWorld(
		map[string]domain.OID{"a": "oid-old", "b": "oid-old", "c": "oid-old"},
		map[string]string{"live": "old-manifest\n"},
	)
	ev := domain.EvPlan{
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

			runs = append(runs,
				oracle.RunResult{
					Name:      name,
					EntryFunc: "promoteBatch",
					FaultSeq:  call.Seq,
					FaultCall: call,
					Fault:     m.fault,
					Landing:   got,
					Err:       derr,
					Trace:     tr,
					Residue:   res,
				},
				oracle.RunResult{
					Name:      name,
					EntryFunc: "Dispatch",
					FaultSeq:  call.Seq,
					FaultCall: call,
					Fault:     m.fault,
					Landing:   got,
					Err:       derr,
					Trace:     tr,
					Residue:   res,
				},
			)
		}
	}

	// Compare all real faulted runs against the static v0.6 ledger.
	discrepancies := oracle.CompareWithLedger(runs, ir)
	t.Log("\n" + oracle.FormatReport(discrepancies))

	// Pin the known v0.6 gaps that this oracle exposes so Stage 3A passes transparently
	// and Stage 3B / v0.7 fixes are clearly tracked.
	kinds := make(map[string]bool)
	for _, d := range discrepancies {
		kinds[d.Kind] = true
	}
	for _, wantKind := range []string{"MissingDispatchMatrix", "MissingFailureRow", "FalseSwallowed"} {
		if !kinds[wantKind] {
			t.Errorf("expected oracle to report %s on goscope v0.6, got kinds=%v", wantKind, kinds)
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
