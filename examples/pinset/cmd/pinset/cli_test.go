package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"example.com/pinset/internal/domain"
)

const (
	oldOID = "1111111111111111111111111111111111111111"
	newOID = "2222222222222222222222222222222222222222"
)

// world is an in-memory outside world. advance, when set, decides how a move ends.
type world struct {
	refs    map[string]domain.OID
	files   map[string]string
	session *domain.Session
	journal []domain.Record
	writes  int
	advance func(domain.Pin) domain.Outcome
	aliases error
}

func newWorld(t *testing.T, mirrors ...string) *world {
	t.Helper()
	w := &world{refs: map[string]domain.OID{}, files: map[string]string{}, session: nil, journal: nil, writes: 0, advance: nil, aliases: nil}
	for _, m := range mirrors {
		w.refs[abs(t, m)] = domain.OID(oldOID)
	}
	return w
}

func abs(t *testing.T, path string) string {
	t.Helper()
	full, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	return full
}

type refsPort struct{ *world }

func (w refsPort) Observe(m domain.Mirrors) ([domain.MaxPins]domain.Observed, error) {
	var heads [domain.MaxPins]domain.Observed
	for i := range m.N {
		oid, ok := w.refs[m.Repos[i]]
		heads[i] = domain.Observed{OID: oid, Readable: ok}
	}
	return heads, nil
}

func (w refsPort) move(p domain.Pin, from, to domain.OID) domain.Outcome {
	if w.refs[p.Repo] != from {
		return domain.OutcomeRejected
	}
	w.writes++
	w.refs[p.Repo] = to
	return domain.OutcomeDone
}

func (w refsPort) Advance(p domain.Pin) domain.Outcome {
	if w.advance != nil {
		return w.advance(p)
	}
	return w.move(p, p.Old, p.New)
}

func (w refsPort) Restore(p domain.Pin) domain.Outcome { return w.move(p, p.New, p.Old) }

type logPort struct{ *world }

func (w logPort) Save(s domain.Session) error {
	w.writes++
	w.session = &s
	return nil
}

func (w logPort) Append(r domain.Record) error {
	w.journal = append(w.journal, r)
	return nil
}

func (w logPort) Load(string) (domain.Journal, error) {
	return domain.NewJournal(w.journal, false), nil
}

type filesPort struct{ *world }

func (w filesPort) Observe(p domain.Paths) (domain.ManifestSeen, error) {
	return domain.ManifestSeen{Live: w.files[p.Live], Staged: w.files[p.Staged], Backup: w.files[p.Backup]}, nil
}

func (w filesPort) Stage(path, body string) (string, error) {
	w.writes++
	w.files[path] = body
	return body, nil
}

func (w filesPort) Discard(path string) error {
	delete(w.files, path)
	return nil
}

func (w filesPort) Rename(from, to string) error {
	w.files[to] = w.files[from]
	delete(w.files, from)
	return nil
}

func (w filesPort) RenameBack(from, to string) error { return w.Rename(to, from) }

func (w *world) deps() Deps {
	return Deps{
		Refs: refsPort{w}, Log: logPort{w}, Files: filesPort{w},
		LoadSession: func() (domain.Session, bool, error) {
			if w.session == nil {
				return domain.Session{}, false, nil
			}
			return *w.session, true, nil
		},
		CheckMirrors: func(domain.Mirrors) error { return w.aliases },
	}
}

func (w *world) run(args ...string) (code int, stdout, stderr string) {
	var out, errs bytes.Buffer
	code = Run(args, &out, &errs, w.deps())
	return code, out.String(), errs.String()
}

func planArgs(mirrors ...string) []string {
	return append([]string{"plan", "--target", newOID, "--manifest", "release.txt", "--id", "r1"}, mirrors...)
}

func planned(t *testing.T) *world {
	t.Helper()
	w := newWorld(t, "a", "b")
	if code, out, errs := w.run(planArgs("a", "b")...); code != exitOK {
		t.Fatalf("plan: %d\n%s%s", code, out, errs)
	}
	return w
}

func TestPlanPromoteStatus(t *testing.T) {
	w := planned(t)
	if got := w.session.Paths; got.Live != abs(t, "release.txt") || got.Backup != got.Live+".r1.bak" || got.Staged != got.Live+".staged" {
		t.Errorf("paths: %+v", got)
	}
	if got := w.session.Mirrors.Repos[0]; got != abs(t, "a") {
		t.Errorf("mirror stored as %q", got)
	}

	code, out, errs := w.run("status")
	if code != exitOK || errs != "" || !strings.Contains(out, "session r1: planned") || !strings.Contains(out, "next: pinset promote") {
		t.Errorf("status of a plan: %d\n%s%s", code, out, errs)
	}
	code, out, errs = w.run("promote")
	if code != exitOK || errs != "" || !strings.Contains(out, "session r1: committed") || strings.Contains(out, "MIXED") || strings.Contains(out, "next:") {
		t.Errorf("promote: %d\n%s%s", code, out, errs)
	}

	w.refs[abs(t, "b")] = domain.OID(oldOID)
	code, out, errs = w.run("status")
	if code != exitError || !strings.HasPrefix(out, "MIXED: only 1 of 2 mirrors") || !strings.Contains(errs, "no longer match") {
		t.Errorf("status after drift: %d\n%s%s", code, out, errs)
	}
}

func TestUnansweredMoveIsInDoubt(t *testing.T) {
	w := planned(t)
	w.advance = func(domain.Pin) domain.Outcome { return domain.OutcomeUnknown }
	code, out, errs := w.run("promote")
	if code != exitInDoubt || !strings.Contains(out, "session r1: in-doubt (a move may or may not have happened)") || !strings.Contains(out, "next: pinset recover") {
		t.Errorf("promote: %d\n%s%s", code, out, errs)
	}
}

func TestStateExitCodes(t *testing.T) {
	for state, want := range map[domain.PinState]int{
		domain.StateIdle: exitOK, domain.StatePlanned: exitOK, domain.StateCommitted: exitOK,
		domain.StateRolledBack: exitRolledBack, domain.StateApplying: exitInDoubt, domain.StateVerifying: exitInDoubt,
		domain.StateReverting: exitInDoubt, domain.StateInDoubt: exitInDoubt, domain.StateQuarantined: exitQuarantined,
	} {
		w := planned(t)
		w.session.State = state
		if state == domain.StateCommitted {
			for repo := range w.refs {
				w.refs[repo] = domain.OID(newOID)
			}
		}
		if code, out, errs := w.run("status"); code != want {
			t.Errorf("state %v: exit %d, want %d\n%s%s", state, code, want, out, errs)
		}
	}
}

func TestAbort(t *testing.T) {
	w := planned(t)
	if code, out, _ := w.run("abort"); code != exitOK || !strings.Contains(out, "session r1: idle (aborted)") {
		t.Errorf("planned: %d\n%s", code, out)
	}
	w = planned(t)
	w.session.State = domain.StateQuarantined
	code, out, errs := w.run("abort")
	if code != exitError || out != "" || !strings.Contains(errs, "(--ack)") || !strings.Contains(errs, "next: check the mirrors") {
		t.Errorf("quarantined: %d\n%s%s", code, out, errs)
	}
	if code, _, _ := w.run("abort", "--ack"); code != exitOK || w.session.State != domain.StateIdle {
		t.Errorf("acknowledged: %d, state %v", code, w.session.State)
	}
}

func TestRefusedCommands(t *testing.T) {
	w := planned(t)
	writes := w.writes
	code, _, errs := w.run(planArgs("a")...)
	if code != exitError || !strings.Contains(errs, "while the session is planned") || w.writes != writes {
		t.Errorf("plan over a plan: %d, %s", code, errs)
	}
	code, _, errs = w.run("recover")
	if code != exitError || !strings.Contains(errs, "while the session is planned") {
		t.Errorf("recover a plan: %d, %s", code, errs)
	}

	w.aliases = errors.New("a and A are one repository")
	code, _, errs = w.run("promote")
	if code != exitError || !strings.Contains(errs, "one repository") || w.writes != writes {
		t.Errorf("promote with aliases: %d, %s", code, errs)
	}
	fresh := newWorld(t, "a")
	fresh.aliases = w.aliases
	if code, _, _ := fresh.run(planArgs("a")...); code != exitError || fresh.writes != 0 {
		t.Errorf("plan with aliases: %d after %d writes", code, fresh.writes)
	}
}

func TestNoSession(t *testing.T) {
	w := newWorld(t)
	if code, out, errs := w.run("status"); code != exitOK || out != "no session\n" || errs != "" {
		t.Errorf("status: %d %q %q", code, out, errs)
	}
	for _, name := range []string{"promote", "recover", "abort"} {
		if code, _, errs := w.run(name); code != exitError || !strings.Contains(errs, "run pinset plan first") {
			t.Errorf("%s: %d %q", name, code, errs)
		}
	}
}

func TestPlanThatFailsShowsNoTable(t *testing.T) {
	w := newWorld(t, "a")
	code, out, errs := w.run(planArgs("a", "a")...)
	if code != exitError || out != "" || !strings.Contains(errs, "listed twice") || w.writes != 0 {
		t.Errorf("duplicate mirror: %d %q %q", code, out, errs)
	}
}

func TestUsage(t *testing.T) {
	w := newWorld(t, "a")
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"nothing":            {nil, "no command"},
		"unknown":            {[]string{"push"}, "unknown command"},
		"unknown flag":       {[]string{"promote", "--force"}, "flag provided but not defined"},
		"stray argument":     {[]string{"promote", "a"}, "takes no arguments"},
		"short target":       {[]string{"plan", "--target", "abc", "--manifest", "m", "a"}, "full object id"},
		"no manifest":        {[]string{"plan", "--target", newOID, "a"}, "--manifest is required"},
		"bad ref":            {[]string{"plan", "--target", newOID, "--manifest", "m", "--ref", "main", "a"}, "refs/"},
		"no mirrors":         {planArgs(), "1 to 8 mirrors"},
		"nine mirrors":       {planArgs("1", "2", "3", "4", "5", "6", "7", "8", "9"), "1 to 8 mirrors"},
		"flag after mirrors": {planArgs("a", "--json"), "flags go before mirrors"},
	} {
		code, out, errs := w.run(tc.args...)
		if code != exitError || out != "" || !strings.Contains(errs, tc.want) || !strings.Contains(errs, "usage: pinset") {
			t.Errorf("%s: %d %q %q", name, code, out, errs)
		}
	}
	for _, args := range [][]string{{"help"}, {"--help"}, {"plan", "-h"}} {
		if code, out, errs := w.run(args...); code != exitOK || !strings.HasPrefix(out, "usage: pinset") || errs != "" {
			t.Errorf("%v: %d %q %q", args, code, out, errs)
		}
	}
	// Git prints lower case, so an upper-case target must not look like a different object.
	e, err := planEvent(strings.Repeat("A", 40), "m", "refs/x", "i", []string{"a"})
	if err != nil || string(e.Target) != strings.Repeat("a", 40) {
		t.Errorf("target %q, error %v", e.Target, err)
	}
	if generated, err := planEvent(newOID, "m", "refs/x", "", []string{"a"}); err != nil || generated.ID == "" || strings.ContainsAny(generated.ID, `/\:`) {
		t.Errorf("generated id %q, error %v", generated.ID, err)
	}
}

func TestJSON(t *testing.T) {
	w := planned(t)
	decode := func(args ...string) (int, outputJSON) {
		code, out, errs := w.run(args...)
		var doc outputJSON
		if err := json.Unmarshal([]byte(out), &doc); err != nil || errs != "" {
			t.Fatalf("%v: %v\n%s%s", args, err, out, errs)
		}
		return code, doc
	}
	code, doc := decode("promote", "--json")
	if code != exitOK || doc.Exit != code || doc.State != "committed" || doc.Cause != "" || doc.Error != "" || len(doc.Mirrors) != 2 {
		t.Errorf("promote: %d %+v", code, doc)
	}
	if m := doc.Mirrors[0]; m.At != "new" || m.Old != oldOID || m.New != newOID || m.Now != newOID || m.Repo != abs(t, "a") {
		t.Errorf("mirror: %+v", m)
	}
	code, doc = decode("recover", "--json")
	if code != exitError || doc.Exit != code || doc.Error == "" || doc.State != "committed" {
		t.Errorf("refused: %d %+v", code, doc)
	}
	code, doc = decode("plan", "--json", "--target", "nope")
	if code != exitError || !strings.Contains(doc.Error, "full object id") || doc.Mirrors == nil {
		t.Errorf("bad input: %d %+v", code, doc)
	}
}

func TestUnwiredAndLostOutput(t *testing.T) {
	var out, errs bytes.Buffer
	if code := Run([]string{"status"}, &out, &errs, Deps{}); code != exitError || !strings.Contains(errs.String(), "not wired") {
		t.Errorf("unwired: %d %q", code, errs.String())
	}
	w := planned(t)
	if code := Run([]string{"status"}, brokenWriter{}, &errs, w.deps()); code != exitError {
		t.Errorf("lost output of a healthy session: %d", code)
	}
	w.session.State = domain.StateQuarantined
	if code := Run([]string{"status"}, brokenWriter{}, &errs, w.deps()); code != exitQuarantined {
		t.Errorf("lost output of a quarantined session: %d", code)
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }
