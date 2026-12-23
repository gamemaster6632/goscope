package pinset

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"example.com/pinset/internal/domain"
	"example.com/pinset/internal/policy"
)

// restartLog assigns sequences as the disk log does. The world and its
// journal survive restarts; no progress cursor survives in the driver.
type restartLog struct {
	fakeLog
	torn bool
}

// Wave 1's placeholder treats even a clean, empty log as damaged. Exercise
// the fail-closed response there and the complete restart with real Replay.
func replayAvailable() bool {
	return !policy.Replay(domain.NewJournal(nil, false), domain.ManifestIndex).Torn
}

type restartFiles struct{ fakeFiles }

func (f restartFiles) RenameBack(from, to string) error {
	if err := f.call("Undo(%s,%s)", from, to); err != nil {
		return err
	}
	f.files[from] = f.files[to]
	delete(f.files, to)
	return nil
}

func (l restartLog) Append(r domain.Record) error {
	r.Seq = len(l.journal) + 1
	return l.fakeLog.Append(r)
}

func (l restartLog) Load(string) (domain.Journal, error) {
	err := l.call("Log.Load")
	return domain.NewJournal(l.journal, l.torn), err
}

func interrupted(t *testing.T, n int) (*world, domain.Session, restartLog) {
	t.Helper()
	w, s := planned(t)
	log := restartLog{fakeLog: fakeLog{w}}
	s.State = domain.StateApplying
	for i := range n {
		next, err := advanceOne(s, i, fakeRefs{w}, log)
		if err != nil || next.State != domain.StateApplying {
			t.Fatalf("advance %d: %v %v", i, next, err)
		}
	}
	s.State, s.Cause = domain.StateReverting, domain.CauseRefused
	w.trace = nil
	return w, s, log
}

func mutations(w *world) []string {
	var calls []string
	for _, c := range w.trace {
		if strings.HasPrefix(c, "Refs.Restore") || strings.HasPrefix(c, "Refs.Advance") || strings.HasPrefix(c, "Files.Rename") || strings.HasPrefix(c, "Undo(") {
			calls = append(calls, c)
		}
	}
	return calls
}

// Exercise the executor with a fresh, known-valid snapshot independently
// of Replay. This also isolates the undo trace from policy changes.
func executeUndo(t *testing.T, w *world, s domain.Session, log restartLog) domain.Session {
	t.Helper()
	heads, err := (fakeRefs{w}).Observe(s.Mirrors)
	if err != nil {
		t.Fatal(err)
	}
	seen, err := (fakeFiles{w}).Observe(s.Paths)
	if err != nil {
		t.Fatal(err)
	}
	return undoBatch(s, heads, seen, fakeRefs{w}, log, restartFiles{fakeFiles{w}})
}

func TestRestoreCrashBeforeAck(t *testing.T) {
	w, s, log := interrupted(t, 2)
	// B moved, but the process stopped before logging its acknowledgement.
	if err := log.Append(policy.NewRecord(s, domain.OpRestore, 1, domain.MarkIntent)); err != nil {
		t.Fatal(err)
	}
	if out := (fakeRefs{w}).Restore(s.Pins[1]); out != domain.OutcomeDone {
		t.Fatal(out)
	}
	w.trace = nil
	got, err := recoverBatch(s, fakeRefs{w}, log, fakeFiles{w})
	if err != nil {
		t.Fatal(err)
	}
	if !replayAvailable() {
		if got.State != domain.StateQuarantined || got.Cause != domain.CauseTorn || len(mutations(w)) != 0 {
			t.Fatalf("unverified journal: %v, %v", got, w.trace)
		}
		got = executeUndo(t, w, s, log)
	}
	if got.State != domain.StateRolledBack || w.refs["a"] != "old" || w.refs["b"] != "old" {
		t.Fatalf("restart: state %v, refs %v", got.State, w.refs)
	}
	// A second restart can see the same old session if the final save was lost.
	again, err := recoverBatch(s, fakeRefs{w}, log, fakeFiles{w})
	if err != nil || (replayAvailable() && again != got) || (!replayAvailable() && again.State != domain.StateQuarantined) {
		t.Fatalf("second restart: %v, %v", again, err)
	}
	if calls := mutations(w); !slices.Equal(calls, []string{"Refs.Restore(a)"}) {
		t.Fatalf("replayed consumed undo: %v", w.trace)
	}
	if len(w.journal) != 8 || w.journal[5].Index != 0 || w.journal[5].Mark != domain.MarkIntent ||
		w.journal[6].Mark != domain.MarkAck || w.journal[7].Op != domain.OpRollback {
		t.Fatalf("unexpected undo journal: %v", w.journal)
	}
	if _, err := recoverBatch(again, fakeRefs{w}, log, fakeFiles{w}); !errors.Is(err, ErrState) {
		t.Fatalf("finished session accepted another recover: %v", err)
	}
}

func TestUndoStopsAtFirstFault(t *testing.T) {
	for _, tc := range []struct {
		name  string
		call  int
		out   domain.Outcome
		state domain.PinState
		cause domain.Cause
		mark  domain.Mark
	}{
		{"intent", 3, domain.OutcomeRejected, domain.StateInDoubt, domain.CauseLogFailed, domain.MarkAck},
		{"refusal", 4, domain.OutcomeRejected, domain.StateQuarantined, domain.CauseUndoFailed, domain.MarkRefused},
		{"timeout", 4, domain.OutcomeUnknown, domain.StateInDoubt, domain.CauseUncertain, domain.MarkUncertain},
		{"lost ack", 5, domain.OutcomeRejected, domain.StateInDoubt, domain.CauseLogFailed, domain.MarkIntent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, s, log := interrupted(t, 2)
			// Observe refs, observe files, append intent, restore B, append result.
			w.fail = map[int]domain.Outcome{tc.call: tc.out}
			got := executeUndo(t, w, s, log)
			if got.State != tc.state || got.Cause != tc.cause || !slices.Equal(w.saved, []domain.PinState{tc.state}) {
				t.Fatalf("landed %v/%v, saved %v", got.State, got.Cause, w.saved)
			}
			want := []string{"Refs.Restore(b)"}
			if tc.call == 3 {
				want = nil
			}
			last := w.journal[len(w.journal)-1]
			if !slices.Equal(mutations(w), want) || last.Index != 1 || last.Mark != tc.mark || w.refs["a"] != "new" {
				t.Fatalf("trace %v, journal %v, refs %v", w.trace, w.journal, w.refs)
			}
		})
	}
}

func TestUndoManifestBeforeRefs(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		first, published, fail bool
		moves                  []string
	}{
		{"between renames", false, false, false, []string{"Undo(live,backup-s1)"}},
		{"after publication", false, true, false, []string{"Undo(staged,live)", "Undo(live,backup-s1)"}},
		{"first release", true, true, false, []string{"Undo(staged,live)"}},
		{"failed unbackup", false, false, true, []string{"Undo(live,backup-s1)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, s, log := interrupted(t, 3)
			if tc.first {
				s.OldDigest = ""
			} else {
				w.files[s.Paths.Backup] = s.OldDigest
			}
			delete(w.files, s.Paths.Live)
			if tc.published {
				w.files[s.Paths.Live] = s.NewDigest
				delete(w.files, s.Paths.Staged)
			}
			if tc.fail {
				w.fail = map[int]domain.Outcome{4: domain.OutcomeRejected}
			}
			got := executeUndo(t, w, s, log)
			if tc.fail {
				if got.State != domain.StateInDoubt || got.Cause != domain.CauseUndoFailed || w.journal[len(w.journal)-1].Mark != domain.MarkUncertain {
					t.Fatalf("uncertain rename: state %v, journal %v", got.State, w.journal)
				}
			} else {
				tc.moves = append(tc.moves, "Refs.Restore(c)", "Refs.Restore(b)", "Refs.Restore(a)")
				if got.State != domain.StateRolledBack || w.files[s.Paths.Live] != s.OldDigest || w.files[s.Paths.Staged] != "" || w.files[s.Paths.Backup] != "" {
					t.Fatalf("landed %v with %v", got.State, w.files)
				}
			}
			if !slices.Equal(mutations(w), tc.moves) {
				t.Fatalf("moves %v, want %v", mutations(w), tc.moves)
			}
		})
	}
}

func TestRecoverCommitBeforeSessionSave(t *testing.T) {
	for _, scenario := range []string{"committed", "drift", "torn prefix"} {
		w, s, log := interrupted(t, 3)
		s.State, s.Cause = domain.StateVerifying, domain.CauseNone
		published, err := publishManifest(s, log, fakeFiles{w})
		if err != nil || published.State != domain.StateCommitted {
			t.Fatalf("publish: %v, %v", published, err)
		}
		want := domain.StateCommitted
		if scenario == "drift" {
			w.files[s.Paths.Live] = "foreign"
			want = domain.StateQuarantined
		}
		if scenario == "torn prefix" {
			w.journal[1].SessionID = "other"
			want = domain.StateQuarantined
		}
		if !replayAvailable() {
			want = domain.StateQuarantined
		}
		w.trace = nil
		got, err := recoverBatch(s, fakeRefs{w}, log, fakeFiles{w})
		if err != nil || got.State != want || len(mutations(w)) != 0 || len(w.journal) != 11 || !slices.Equal(w.saved, []domain.PinState{want}) {
			t.Fatalf("%s: state %v, err %v, trace %v, saved %v", scenario, got.State, err, w.trace, w.saved)
		}
	}
}

func TestRecoverBetweenRenames(t *testing.T) {
	w, s, log := interrupted(t, 3)
	s.State, s.Cause = domain.StateVerifying, domain.CauseNone
	files := restartFiles{fakeFiles{w}}
	if err := log.Append(policy.NewRecord(s, domain.OpBackup, domain.ManifestIndex, domain.MarkIntent)); err != nil {
		t.Fatal(err)
	}
	if err := files.Rename(s.Paths.Live, s.Paths.Backup); err != nil {
		t.Fatal(err)
	}
	// The backup exists but even its ack is missing. Do not undo Publish.
	w.trace = nil
	got, err := recoverBatch(s, fakeRefs{w}, log, files)
	if err != nil {
		t.Fatal(err)
	}
	if !replayAvailable() {
		if got.State != domain.StateQuarantined || got.Cause != domain.CauseTorn || len(mutations(w)) != 0 {
			t.Fatalf("unverified journal: %v, %v", got, w.trace)
		}
		return
	}
	want := []string{"Undo(live,backup-s1)", "Refs.Restore(c)", "Refs.Restore(b)", "Refs.Restore(a)"}
	if got.State != domain.StateRolledBack || !slices.Equal(mutations(w), want) || w.files["live"] != s.OldDigest {
		t.Fatalf("state %v, trace %v, files %v", got.State, w.trace, w.files)
	}
	if !slices.Equal(w.saved, []domain.PinState{domain.StateReverting, domain.StateRolledBack}) {
		t.Fatalf("missing rollback checkpoint: %v", w.saved)
	}
}

func TestRecoveryPreflight(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state domain.PinState
		cause domain.Cause
	}{
		{"torn", domain.StateQuarantined, domain.CauseTorn},
		{"unreadable", domain.StateInDoubt, domain.CauseUnreadable},
		{"foreign", domain.StateQuarantined, domain.CauseForeign},
		{"load failure", domain.StateInDoubt, domain.CauseLogFailed},
		{"read failure", domain.StateInDoubt, domain.CauseUnreadable},
		{"manifest failure", domain.StateInDoubt, domain.CauseUnreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, s, log := interrupted(t, 2)
			switch tc.name {
			case "torn":
				log.torn = true
			case "unreadable":
				delete(w.refs, "a")
			case "foreign":
				w.refs["c"] = "third"
			case "load failure":
				w.fail = map[int]domain.Outcome{1: domain.OutcomeRejected}
			case "read failure":
				w.fail = map[int]domain.Outcome{2: domain.OutcomeRejected}
			case "manifest failure":
				w.fail = map[int]domain.Outcome{3: domain.OutcomeRejected}
			}
			got, err := revertBatch(s, fakeRefs{w}, log, fakeFiles{w})
			if err != nil || got.State != tc.state || got.Cause != tc.cause || !slices.Equal(w.saved, []domain.PinState{tc.state}) {
				t.Fatalf("revert: %v/%v, err %v, saved %v", got.State, got.Cause, err, w.saved)
			}
			w.trace = nil
			s.State = domain.StateInDoubt
			got, err = recoverBatch(s, fakeRefs{w}, log, fakeFiles{w})
			if err != nil || got.State != tc.state || got.Cause != tc.cause || len(mutations(w)) != 0 || len(w.journal) != 4 {
				t.Fatalf("recover: %v/%v, err %v, trace %v", got.State, got.Cause, err, w.trace)
			}
		})
	}
}
