package audit

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// referenceRevert is a correct rollback: every pin that holds the target, last one first, stopping
// at the first undo that does not succeed. The seeds are planted in it and in promote.go.
// revert.go and recover.go are replaced in the copy, so the audit does not depend on how far the
// real ones have come.
const referenceRevert = `package pinset

import (
	"example.com/pinset/internal/domain"
	"example.com/pinset/internal/policy"
)

//goscope:transition Reverting -> RolledBack, InDoubt, Quarantined
func revertBatch(s domain.Session, refs Refs, log Log, files Files) (domain.Session, error) {
	if s.State != domain.StateReverting {
		return s, ErrState
	}
	heads, err := refs.Observe(s.Mirrors)
	if err != nil {
		return policy.Land(s, domain.StateInDoubt, domain.CauseUnreadable), nil
	}
	verdict := policy.Judge(s, heads)
	if verdict == policy.VerdictUnreadable {
		return policy.Land(s, domain.StateInDoubt, domain.CauseUnreadable), nil
	}
	cur := s
	for i := 0; i < domain.MaxPins; i++ {
		if cur.State != domain.StateReverting {
			break
		}
		last := domain.MaxPins - 1 - i
		if last >= s.Mirrors.N || heads[last].OID != s.Pins[last].New {
			continue
		}
		undone, uerr := restoreOne(cur, last, refs, log)
		if uerr != nil {
			return cur, uerr
		}
		cur = undone
	}
	if cur.State == domain.StateReverting {
		cur = policy.Land(cur, domain.StateRolledBack, cur.Cause)
	}
	kept := store(cur, log)
	return kept, nil
}

//goscope:transition Reverting -> Reverting, InDoubt, Quarantined
func restoreOne(s domain.Session, i int, refs Refs, log Log) (domain.Session, error) {
	if s.State != domain.StateReverting {
		return s, ErrState
	}
	err := log.Append(policy.NewRecord(s, domain.OpRestore, i, domain.MarkIntent))
	if err != nil {
		return policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed), nil
	}
	out := refs.Restore(s.Pins[i])
	switch out {
	case domain.OutcomeDone:
		err = log.Append(policy.NewRecord(s, domain.OpRestore, i, domain.MarkAck))
		if err != nil {
			return policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed), nil
		}
		return s, nil
	case domain.OutcomeRejected:
		return policy.Land(s, domain.StateQuarantined, domain.CauseUndoFailed), nil
	case domain.OutcomeUnknown:
		return policy.Land(s, domain.StateInDoubt, domain.CauseUncertain), nil
	}
	return s, ErrState
}
`

const stubRecover = `package pinset

import "example.com/pinset/internal/domain"

func recoverBatch(s domain.Session, refs Refs, log Log, files Files) (domain.Session, error) {
	return s, ErrState
}
`

// probeSource runs the copy against in-memory ports, so that each seed is shown to change what the
// code does. "refused" refuses the third mirror; "unanswered" times out on the second without
// moving it. later counts the moves attempted after the fault.
const probeSource = `package pinset

import (
	"fmt"
	"testing"

	"example.com/pinset/internal/domain"
	"example.com/pinset/internal/policy"
)

type probe struct {
	refs    map[string]domain.OID
	files   map[string]string
	journal []domain.Record
	mirror  string
	fault   domain.Outcome
	faulted bool
	later   int
}

type probeRefs struct{ *probe }

func (p probeRefs) Observe(m domain.Mirrors) ([domain.MaxPins]domain.Observed, error) {
	var heads [domain.MaxPins]domain.Observed
	for i := range m.N {
		heads[i] = domain.Observed{OID: p.refs[m.Repos[i]], Readable: true}
	}
	return heads, nil
}

func (p probeRefs) move(repo string, from, to domain.OID) domain.Outcome {
	if p.refs[repo] != from {
		return domain.OutcomeRejected
	}
	p.refs[repo] = to
	return domain.OutcomeDone
}

func (p probeRefs) Advance(pin domain.Pin) domain.Outcome {
	if p.faulted {
		p.later++
	}
	if pin.Repo == p.mirror {
		p.faulted = true
		return p.fault
	}
	return p.move(pin.Repo, pin.Old, pin.New)
}

func (p probeRefs) Restore(pin domain.Pin) domain.Outcome { return p.move(pin.Repo, pin.New, pin.Old) }

type probeLog struct{ *probe }

func (p probeLog) Save(domain.Session) error { return nil }
func (p probeLog) Append(r domain.Record) error {
	p.journal = append(p.journal, r)
	return nil
}
func (p probeLog) Load(string) (domain.Journal, error) { return domain.NewJournal(p.journal, false), nil }

type probeFiles struct{ *probe }

func (p probeFiles) Observe(x domain.Paths) (domain.ManifestSeen, error) {
	return domain.ManifestSeen{Live: p.files[x.Live], Staged: p.files[x.Staged], Backup: p.files[x.Backup]}, nil
}
func (p probeFiles) Stage(path, body string) (string, error) {
	p.files[path] = body
	return body, nil
}
func (p probeFiles) Discard(path string) error { delete(p.files, path); return nil }
func (p probeFiles) Rename(from, to string) error {
	p.files[to] = p.files[from]
	delete(p.files, from)
	return nil
}
func (p probeFiles) RenameBack(from, to string) error { return p.Rename(to, from) }

func TestProbe(t *testing.T) {
	for _, sc := range []struct {
		name, mirror string
		fault        domain.Outcome
	}{{"refused", "c", domain.OutcomeRejected}, {"unanswered", "b", domain.OutcomeUnknown}} {
		p := &probe{refs: map[string]domain.OID{"a": "old", "b": "old", "c": "old"}, files: map[string]string{}, mirror: sc.mirror, fault: sc.fault}
		s, err := Dispatch(domain.Session{}, domain.EvPlan{
			ID: "s1", Target: "new",
			Mirrors: domain.Mirrors{Repos: [domain.MaxPins]string{"a", "b", "c"}, Ref: "refs/x", N: 3},
			Paths:   domain.Paths{Live: "live", Staged: "staged", Backup: "backup-s1"},
		}, probeRefs{p}, probeLog{p}, probeFiles{p})
		if err != nil {
			t.Fatal(err)
		}
		got, err := Dispatch(s, domain.EvPromote{}, probeRefs{p}, probeLog{p}, probeFiles{p})
		if err != nil {
			t.Fatal(err)
		}
		moved := ""
		for _, repo := range []string{"a", "b", "c"} {
			if p.refs[repo] == "new" {
				moved += repo
			}
		}
		fmt.Printf("PROBE %s: %s moved=[%s] later=%d\n", sc.name, policy.StateName(got.State), moved, p.later)
	}
}
`

// What the reference does under the probe's two faults.
const (
	refusedOK    = "PROBE refused: rolled-back moved=[] later=0"
	unansweredOK = "PROBE unanswered: in-doubt moved=[a] later=0"
)

// patch replaces one exact piece of a file in the copy.
type patch struct{ file, old, new string }

const (
	promoteGo = "internal/pinset/promote.go"
	revertGo  = "internal/pinset/revert.go"
)

func writeFile(t *testing.T, dir, name, text string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// readFile reads with LF endings, because a checkout may use CRLF and the seeds do not.
func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(raw), "\r\n", "\n")
}

// copyPinset writes the parts of the example that the logic needs into a new module.
func copyPinset(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{
		"go.mod", ".goscope.json",
		"internal/domain/domain.go", "internal/domain/journal.go", "internal/policy/policy.go",
		"internal/pinset/ports.go", "internal/pinset/dispatch.go", promoteGo,
	} {
		writeFile(t, dir, name, readFile(t, filepath.Join("..", filepath.FromSlash(name))))
	}
	writeFile(t, dir, revertGo, referenceRevert)
	writeFile(t, dir, "internal/pinset/recover.go", stubRecover)
	return dir
}

func apply(t *testing.T, dir string, patches []patch) {
	t.Helper()
	for _, p := range patches {
		text := readFile(t, filepath.Join(dir, filepath.FromSlash(p.file)))
		if n := strings.Count(text, p.old); n != 1 {
			t.Fatalf("%s: the seed's anchor occurs %d times, want once:\n%s", p.file, n, p.old)
		}
		writeFile(t, dir, p.file, strings.Replace(text, p.old, p.new, 1))
	}
}

// behaviour runs the probe in the copy and returns its two lines.
func behaviour(t *testing.T, dir string) []string {
	t.Helper()
	writeFile(t, dir, "internal/pinset/probe_test.go", probeSource)
	cmd := exec.Command("go", "test", "-count=1", "-run", "^TestProbe$", "-v", "./internal/pinset")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("probe: %v\n%s", err, out)
	}
	var lines []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "PROBE ") {
			lines = append(lines, line)
		}
	}
	return lines
}

type stepRow struct {
	Step      string   `json:"step"`
	Committed []string `json:"committed"`
	Unknown   []string `json:"unknown"`
	Undo      string   `json:"undo"`
}

func (r stepRow) mentions(label string) bool {
	return strings.Contains(strings.Join(r.Committed, ",")+" "+strings.Join(r.Unknown, ",")+" "+r.Undo, label)
}

func ledgers(t *testing.T, view string) map[string][]stepRow {
	t.Helper()
	var program struct {
		Funcs []struct {
			Name     string    `json:"name"`
			Failures []stepRow `json:"failures"`
		} `json:"funcs"`
	}
	if err := json.Unmarshal([]byte(view), &program); err != nil {
		t.Fatal(err)
	}
	out := make(map[string][]stepRow)
	for _, f := range program.Funcs {
		out[f.Name] = f.Failures
	}
	return out
}

// forgetsAdvances reports a row after the forward loop, before any rollback, that still remembers
// the journal writes of earlier iterations but no longer the refs that those iterations moved.
func forgetsAdvances(r stepRow) bool {
	return (r.Step == "pinset.verifyBatch" || r.Step == "pinset.publishManifest") &&
		slices.Contains(r.Committed, "Log.Append (prior iterations)") &&
		!slices.Contains(r.Committed, "Refs.Advance (prior iterations)")
}

// TestCorrectRollback is the control for the seeds. The reference restores every moved pin, and
// v0.6 says neither that nor how an undo can fail where the loop is.
func TestCorrectRollback(t *testing.T) {
	run := goscope(t)
	dir := copyPinset(t)
	if out := run("check", "-dir", dir, "./..."); !strings.Contains(out, "issues=0") {
		t.Fatalf("the reference must pass check:\n%s", out)
	}
	rows := ledgers(t, run("view", "-dir", dir, "-json", "./..."))
	if got, want := behaviour(t, dir), []string{refusedOK, unansweredOK}; !slices.Equal(got, want) {
		t.Fatalf("the reference is wrong:\n%s", strings.Join(got, "\n"))
	}

	// Truth: after revertBatch nothing that advanceOne moved is left. v0.6 has rows for errors that
	// revertBatch cannot return there, and they list every advance as uncompensated.
	if !slices.ContainsFunc(rows["promoteBatch"], func(r stepRow) bool {
		return r.Step == "pinset.revertBatch" && strings.Contains(r.Undo, "NONE(") && r.mentions("Refs.Advance (prior iterations)")
	}) {
		t.Error("changed: no false NONE(Refs.Advance) row after the rollback")
	}
	// Truth: Refs.Restore runs, and can be refused or time out. Neither looping function says so.
	for _, fn := range []string{"promoteBatch", "revertBatch"} {
		for _, r := range rows[fn] {
			if r.mentions("Refs.Restore") {
				t.Errorf("changed: %s now reports Refs.Restore: %+v", fn, r)
			}
		}
	}
	// Only the leaf that calls the port does.
	if !slices.ContainsFunc(rows["restoreOne"], func(r stepRow) bool { return slices.Contains(r.Unknown, "Refs.Restore") }) {
		t.Error("changed: restoreOne no longer reports an unknown Refs.Restore")
	}
	if slices.ContainsFunc(rows["promoteBatch"], forgetsAdvances) {
		t.Error("the reference must not look over-cancelled")
	}
}

// TestSeededDefects plants one defect at a time and asserts what goscope v0.6 says about it. None
// is caught by check. shows lists what a reader finds in the first 20 lines of view-diff; absent
// lists what would have warned them and is nowhere in it. A failure means that goscope or the
// example changed: if a gap closed, assert the better output.
//
//	seed                              view-diff warns a reader?
//	2 revert only the failed step     no: the code change shows, and new rows hide the leftovers
//	3 restore dropped                 yes: a lost effect
//	4 conditional restore in callee   no: one new guard, same ledger, matrix and effects
//	5 unknown treated as done         no: same flags, same matrix
//	6 unknown quarantined, nil error  yes: the matrix gains a state
//	7 rename and comment only         nothing to warn about: EMPTY
func TestSeededDefects(t *testing.T) {
	run := goscope(t)
	const (
		restoreCall = "out := refs.Restore(s.Pins[i])"
		inDoubt     = "return policy.Land(s, domain.StateInDoubt, domain.CauseUncertain), nil"
	)
	for _, tc := range []struct {
		name          string
		patches       []patch
		behaviour     []string
		shows, absent []string
		rows          func(*testing.T, map[string][]stepRow)
	}{
		{
			name: "2 revert only the failed step",
			patches: []patch{{promoteGo, "\t\tcur = moved\n\t}\n", "\t\tcur = moved\n" +
				"\t\tif cur.State == domain.StateReverting {\n" +
				"\t\t\tundone, uerr := restoreOne(cur, i, refs, log)\n" +
				"\t\t\tif uerr != nil {\n\t\t\t\treturn cur, uerr\n\t\t\t}\n" +
				"\t\t\tcur = policy.Land(undone, domain.StateRolledBack, undone.Cause)\n" +
				"\t\t}\n\t}\n"}},
			// Claims to be rolled back with two mirrors still on the new release.
			behaviour: []string{"PROBE refused: rolled-back moved=[ab] later=0", unansweredOK},
			shows:     []string{"CHANGED units=1", "pinset.restoreOne"},
			absent:    []string{"inferred effect", "== state matrix"},
			rows: func(t *testing.T, rows map[string][]stepRow) {
				// Bug 2a on real code: the undo in the forward loop clears the earlier advances.
				if !slices.ContainsFunc(rows["promoteBatch"], forgetsAdvances) {
					t.Error("changed: no row forgets the earlier advances")
				}
			},
		},
		{
			name:      "3 restore dropped",
			patches:   []patch{{revertGo, restoreCall, "out := domain.OutcomeDone"}},
			behaviour: []string{"PROBE refused: rolled-back moved=[ab] later=0", unansweredOK},
			shows:     []string{"- inferred effect Refs.Restore"},
			absent:    nil,
			rows:      nil,
		},
		{
			name: "4 conditional restore in callee",
			patches: []patch{{revertGo, restoreCall,
				"out := domain.OutcomeDone\n\tif i > 0 {\n\t\tout = refs.Restore(s.Pins[i])\n\t}"}},
			behaviour: []string{"PROBE refused: rolled-back moved=[a] later=0", unansweredOK},
			shows:     []string{"+ guard when i > 0:"},
			absent:    []string{"inferred effect", "== state matrix", "ledger "},
			rows:      nil,
		},
		{
			name:      "5 unknown treated as done",
			patches:   []patch{{promoteGo, inDoubt, "return s, nil"}},
			behaviour: []string{refusedOK, "PROBE unanswered: rolled-back moved=[] later=1"},
			shows:     []string{"exit return s, nil"},
			// The one changed row keeps its committed, unknown, undo and flags.
			absent: []string{"inferred effect", "== state matrix", "UNDO-WHILE-UNKNOWN"},
			rows:   nil,
		},
		{
			name: "6 unknown quarantined with nil error",
			patches: []patch{
				{promoteGo, inDoubt, strings.Replace(inDoubt, "StateInDoubt", "StateQuarantined", 1)},
				{promoteGo, "Applying -> Applying, Reverting, InDoubt\n", "Applying -> Applying, Reverting, InDoubt, Quarantined\n"},
			},
			behaviour: []string{refusedOK, "PROBE unanswered: quarantined moved=[a] later=0"},
			shows:     []string{"== state matrix", "StateInDoubt|StateQuarantined|same"},
			absent:    nil,
			rows:      nil,
		},
		{
			name: "7 rename and comment only",
			patches: []patch{
				{promoteGo, "moved, aerr := advanceOne(cur, i, refs, log)", "// Advance one pin.\n\t\tstepped, aerr := advanceOne(cur, i, refs, log)"},
				{promoteGo, "cur = moved", "cur = stepped"},
			},
			behaviour: []string{refusedOK, unansweredOK},
			shows:     []string{": EMPTY"},
			absent:    []string{"CHANGED"},
			rows:      nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := copyPinset(t)
			baseline := filepath.Join(t.TempDir(), "baseline.json")
			writeFile(t, filepath.Dir(baseline), filepath.Base(baseline), run("view", "-dir", dir, "-json", "./..."))
			apply(t, dir, tc.patches)
			if out := run("check", "-dir", dir, "./..."); !strings.Contains(out, "issues=0") {
				t.Errorf("changed: check now catches the seed:\n%s", out)
			}
			diff := run("view-diff", "-dir", dir, "-baseline", baseline, "-budget", "40000", "./...")
			lines := strings.Split(diff, "\n")
			first := strings.Join(lines[:min(20, len(lines))], "\n")
			for _, want := range tc.shows {
				if !strings.Contains(first, want) {
					t.Errorf("the first 20 lines lack %q:\n%s", want, first)
				}
			}
			for _, gap := range tc.absent {
				if strings.Contains(diff, gap) {
					t.Errorf("changed: view-diff now has %q:\n%s", gap, diff)
				}
			}
			if tc.rows != nil {
				tc.rows(t, ledgers(t, run("view", "-dir", dir, "-json", "./...")))
			}
			if got := behaviour(t, dir); !slices.Equal(got, tc.behaviour) {
				t.Errorf("the seed behaves differently than described:\n got %q\nwant %q", got, tc.behaviour)
			}
		})
	}
}
