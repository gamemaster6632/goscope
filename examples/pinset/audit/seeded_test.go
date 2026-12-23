package audit

import (
	"encoding/json"
	"fmt"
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
	Residue   []string `json:"residue"`
	Lands     []string `json:"lands"`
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

const (
	earlierAdvances = "Refs.Advance (prior iterations)"
	refusedAdvance  = "pinset.advanceOne > Refs.Advance"
)

// forgetsAdvances reports a row for a failure behind the forward loop that still remembers the
// journal writes of earlier iterations but no longer the refs that those iterations moved.
func forgetsAdvances(r stepRow) bool {
	return (strings.HasPrefix(r.Step, "pinset.verifyBatch > ") || strings.HasPrefix(r.Step, "pinset.publishManifest > ")) &&
		slices.Contains(r.Committed, "Log.Append (prior iterations)") && !slices.Contains(r.Committed, earlierAdvances)
}

// TestCorrectRollback is the control for the seeds. The reference restores every moved pin, and the
// ledger has to say so, and how each undo can fail.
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

	has := func(fn, step string, ok func(stepRow) bool) {
		t.Helper()
		if !slices.ContainsFunc(rows[fn], func(r stepRow) bool { return r.Step == step && ok(r) }) {
			t.Errorf("%s has no such row for %s: %+v", fn, step, rows[fn])
		}
	}
	// A refused advance ends in RolledBack with every earlier one restored.
	has("promoteBatch", refusedAdvance, func(r stepRow) bool {
		return slices.Contains(r.Committed, earlierAdvances) && !slices.Contains(r.Residue, earlierAdvances) &&
			strings.HasPrefix(r.Undo, "Refs.Restore;") && slices.Equal(r.Lands, []string{"StateRolledBack"})
	})
	// The restore can be refused or time out, and then the refs stay moved.
	for state, unknown := range map[string][]string{"StateQuarantined": {}, "StateInDoubt": {"Refs.Restore"}} {
		has("promoteBatch", refusedAdvance+" then pinset.revertBatch > Refs.Restore", func(r stepRow) bool {
			return slices.Contains(r.Residue, earlierAdvances) && slices.Equal(r.Unknown, unknown) && slices.Equal(r.Lands, []string{state})
		})
		has("revertBatch", "pinset.restoreOne > Refs.Restore", func(r stepRow) bool {
			return slices.Equal(r.Unknown, unknown) && slices.Equal(r.Lands, []string{state})
		})
	}
	for fn := range rows {
		if slices.ContainsFunc(rows[fn], forgetsAdvances) {
			t.Errorf("%s forgets the refs that earlier iterations moved", fn)
		}
	}
}

// TestSeededDefects plants one defect at a time and asserts what goscope says about it. None is
// caught by check. risks is the whole risk summary, which follows the first line of view-diff; diff
// lists what else the report has to show. Goscope v0.6 had no summary, and said nothing to warn the
// reader of seeds 2, 4 and 5.
//
//	seed                              the first risk
//	2 revert only the failed step     compensation lost
//	3 restore dropped                 compensation lost
//	4 conditional restore in callee   compensation made conditional
//	5 unknown treated as done         unknown outcome ignored
//	6 unknown quarantined, nil error  unknown outcome lands elsewhere
//	7 rename and comment only         none: the diff is EMPTY
func TestSeededDefects(t *testing.T) {
	run := goscope(t)
	const (
		restoreCall = "out := refs.Restore(s.Pins[i])"
		inDoubt     = "return policy.Land(s, domain.StateInDoubt, domain.CauseUncertain), nil"
	)
	for _, tc := range []struct {
		name        string
		patches     []patch
		behaviour   []string
		risks, diff []string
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
			risks: []string{
				"! compensation lost: Refs.Advance (prior iterations) in internal/pinset.promoteBatch [3.R] when pinset.advanceOne > Refs.Advance is REJECTED; also in 1 other func(s)",
				"! unknown outcome lands elsewhere: Refs.Advance then Refs.Restore: StateInDoubt -> StateRolledBack in internal/pinset.promoteBatch [3.R+U] when pinset.advanceOne > Refs.Advance is REJECTED and pinset.restoreOne > Refs.Restore is UNKNOWN; also in 1 other func(s)",
			},
			// Bug 2a on real code: the refs that are left behind are named next to the undo that ran.
			diff: []string{"| Refs.Restore; NONE(Log.Save,Log.Append (prior iterations),Refs.Advance (prior iterations),Log.Append)"},
		},
		{
			name:      "3 restore dropped",
			patches:   []patch{{revertGo, restoreCall, "out := domain.OutcomeDone"}},
			behaviour: []string{"PROBE refused: rolled-back moved=[ab] later=0", unansweredOK},
			risks: []string{
				"! compensation lost: Refs.Advance (prior iterations) in internal/pinset.promoteBatch [3.R] when pinset.advanceOne > Refs.Advance is REJECTED (+1 more); also in 1 other func(s)",
				"! compensation lost: Refs.Restore is no longer called in internal/pinset.restoreOne; also in 3 other func(s)",
			},
			diff: []string{"- inferred effect Refs.Restore"},
		},
		{
			name: "4 conditional restore in callee",
			patches: []patch{{revertGo, restoreCall,
				"out := domain.OutcomeDone\n\tif i > 0 {\n\t\tout = refs.Restore(s.Pins[i])\n\t}"}},
			behaviour: []string{"PROBE refused: rolled-back moved=[a] later=0", unansweredOK},
			risks:     []string{"! compensation made conditional: Refs.Restore runs on some paths only in internal/pinset.restoreOne"},
			diff:      []string{"+ conditional undo Refs.Restore", "+ guard when i > 0:"},
		},
		{
			name:      "5 unknown treated as done",
			patches:   []patch{{promoteGo, inDoubt, "return s, nil"}},
			behaviour: []string{refusedOK, "PROBE unanswered: rolled-back moved=[] later=1"},
			risks:     []string{"! unknown outcome ignored: Refs.Advance in internal/pinset.advanceOne [2.U] when Refs.Advance is UNKNOWN; also in 2 other func(s)"},
			diff:      []string{"exit return s, nil", "return s, nil => StateApplying | Log.Append | Refs.Advance | NONE(Log.Append) !SWALLOWED !UNKNOWN-IGNORED"},
		},
		{
			name: "6 unknown quarantined with nil error",
			patches: []patch{
				{promoteGo, inDoubt, strings.Replace(inDoubt, "StateInDoubt", "StateQuarantined", 1)},
				{promoteGo, "Applying -> Applying, Reverting, InDoubt\n", "Applying -> Applying, Reverting, InDoubt, Quarantined\n"},
			},
			behaviour: []string{refusedOK, "PROBE unanswered: quarantined moved=[a] later=0"},
			risks:     []string{"! unknown outcome lands elsewhere: Refs.Advance: StateInDoubt -> StateQuarantined in internal/pinset.advanceOne [2.U] when Refs.Advance is UNKNOWN; also in 2 other func(s)"},
			diff:      []string{"== state matrix", "StateInDoubt|StateQuarantined|same"},
		},
		{
			name: "7 rename and comment only",
			patches: []patch{
				{promoteGo, "moved, aerr := advanceOne(cur, i, refs, log)", "// Advance one pin.\n\t\tstepped, aerr := advanceOne(cur, i, refs, log)"},
				{promoteGo, "cur = moved", "cur = stepped"},
			},
			behaviour: []string{refusedOK, unansweredOK},
			risks:     nil,
			diff:      []string{": EMPTY"},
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
			first := lines[:min(20, len(lines))]
			var risks []string
			for _, line := range first {
				if strings.HasPrefix(line, "! ") {
					risks = append(risks, line)
				}
			}
			if !slices.Equal(risks, tc.risks) || len(tc.risks) > 0 && first[1] != fmt.Sprintf("RISK %d:", len(tc.risks)) || len(tc.risks) == 0 && !strings.Contains(first[0], ": EMPTY") {
				t.Errorf("the first 20 lines do not say what is at risk:\n%s", strings.Join(first, "\n"))
			}
			for _, want := range tc.diff {
				if !strings.Contains(diff, want) {
					t.Errorf("view-diff lacks %q:\n%s", want, diff)
				}
			}
			if got := behaviour(t, dir); !slices.Equal(got, tc.behaviour) {
				t.Errorf("the seed behaves differently than described:\n got %q\nwant %q", got, tc.behaviour)
			}
		})
	}
}
