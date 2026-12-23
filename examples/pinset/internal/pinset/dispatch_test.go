package pinset

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"example.com/pinset/internal/domain"
)

var errInjected = errors.New("injected")

// world is a set of in-memory ports. Each call is traced with its arguments; the call whose number
// is in fail misbehaves.
type world struct {
	refs    map[string]domain.OID
	files   map[string]string
	journal []domain.Record
	saved   []domain.PinState
	trace   []string
	fail    map[int]domain.Outcome // OutcomeUnknown also applies the effect
}

// fate traces a call and says how it ends.
func (w *world) fate(format string, args ...any) domain.Outcome {
	w.trace = append(w.trace, fmt.Sprintf(format, args...))
	return w.fail[len(w.trace)] // OutcomeDone unless injected
}

func (w *world) call(format string, args ...any) error {
	if w.fate(format, args...) != domain.OutcomeDone {
		return errInjected
	}
	return nil
}

type fakeRefs struct{ *world }

func (w fakeRefs) Observe(m domain.Mirrors) ([domain.MaxPins]domain.Observed, error) {
	var heads [domain.MaxPins]domain.Observed
	if err := w.call("Refs.Observe"); err != nil {
		return heads, err
	}
	for i := range m.N {
		oid, ok := w.refs[m.Repos[i]]
		heads[i] = domain.Observed{OID: oid, Readable: ok}
	}
	return heads, nil
}

func (w fakeRefs) move(name, repo string, from, to domain.OID) domain.Outcome {
	out := w.fate("%s(%s)", name, repo)
	if out == domain.OutcomeRejected || w.refs[repo] != from {
		return domain.OutcomeRejected
	}
	w.refs[repo] = to
	return out
}

func (w fakeRefs) Advance(p domain.Pin) domain.Outcome {
	return w.move("Refs.Advance", p.Repo, p.Old, p.New)
}
func (w fakeRefs) Restore(p domain.Pin) domain.Outcome {
	return w.move("Refs.Restore", p.Repo, p.New, p.Old)
}

type fakeLog struct{ *world }

func (w fakeLog) Save(s domain.Session) error {
	if err := w.call("Log.Save"); err != nil {
		return err
	}
	w.saved = append(w.saved, s.State)
	return nil
}

func (w fakeLog) Append(r domain.Record) error {
	if err := w.call("Log.Append"); err != nil {
		return err
	}
	w.journal = append(w.journal, r)
	return nil
}

func (w fakeLog) Load(string) (domain.Journal, error) {
	err := w.call("Log.Load")
	return domain.NewJournal(w.journal, false), err
}

type fakeFiles struct{ *world }

func (w fakeFiles) Observe(p domain.Paths) (domain.ManifestSeen, error) {
	err := w.call("Files.Observe")
	return domain.ManifestSeen{Live: w.files[p.Live], Staged: w.files[p.Staged], Backup: w.files[p.Backup]}, err
}

func (w fakeFiles) Stage(path, body string) (string, error) {
	if err := w.call("Files.Stage(%s)", path); err != nil {
		return "", err
	}
	w.files[path] = body
	return body, nil // a body is its own digest
}

func (w fakeFiles) Discard(path string) error {
	if err := w.call("Files.Discard(%s)", path); err != nil {
		return err
	}
	delete(w.files, path)
	return nil
}

func (w fakeFiles) Rename(from, to string) error {
	if err := w.call("Files.Rename(%s,%s)", from, to); err != nil {
		return err
	}
	w.files[to] = w.files[from]
	delete(w.files, from)
	return nil
}

func (w fakeFiles) RenameBack(from, to string) error {
	if err := w.call("Files.RenameBack(%s,%s)", from, to); err != nil {
		return err
	}
	w.files[from] = w.files[to]
	delete(w.files, to)
	return nil
}

func (w *world) dispatch(s domain.Session, ev domain.Event) (domain.Session, error) {
	return Dispatch(s, ev, fakeRefs{w}, fakeLog{w}, fakeFiles{w})
}

// planned returns a world with three mirrors at "old", a live manifest, and a planned session.
func planned(t *testing.T) (*world, domain.Session) {
	t.Helper()
	w := &world{
		refs:  map[string]domain.OID{"a": "old", "b": "old", "c": "old"},
		files: map[string]string{"live": "previous"},
	}
	s, err := w.dispatch(domain.Session{}, domain.EvPlan{
		ID: "s1", Target: "new",
		Mirrors: domain.Mirrors{Repos: [domain.MaxPins]string{"a", "b", "c"}, Ref: "refs/pinset/current", N: 3},
		Paths:   domain.Paths{Live: "live", Staged: "staged", Backup: "backup-s1"},
	})
	if err != nil || s.State != domain.StatePlanned {
		t.Fatalf("plan: state %v, error %v", s.State, err)
	}
	w.trace, w.saved = nil, nil
	return w, s
}

func TestPromoteCommits(t *testing.T) {
	w, s := planned(t)
	got, err := w.dispatch(s, domain.EvPromote{})
	if err != nil || got.State != domain.StateCommitted || got.Cause != domain.CauseNone {
		t.Fatalf("landed in %v (cause %v), error %v", got.State, got.Cause, err)
	}
	for repo, oid := range w.refs {
		if oid != "new" {
			t.Errorf("mirror %s holds %s", repo, oid)
		}
	}
	if w.files["live"] != s.NewDigest || w.files["backup-s1"] != "previous" || len(w.files) != 2 {
		t.Errorf("manifest files: %v", w.files)
	}
	if want := []domain.PinState{domain.StateApplying, domain.StateVerifying, domain.StateCommitted}; !slices.Equal(w.saved, want) {
		t.Errorf("saved states %v, want %v", w.saved, want)
	}
	if n := len(w.journal); n != 11 || w.journal[n-1].Op != domain.OpCommit {
		t.Errorf("journal: %v", w.journal)
	}
	if _, err := w.dispatch(got, domain.EvInspect{}); err != nil {
		t.Errorf("inspect after commit: %v", err)
	}
	w.refs["b"] = "other"
	if _, err := w.dispatch(got, domain.EvInspect{}); !errors.Is(err, ErrDrift) {
		t.Errorf("inspect after drift: %v", err)
	}
}

func TestFirstReleaseSkipsBackup(t *testing.T) {
	w, s := planned(t)
	delete(w.files, "live")
	s.OldDigest = ""
	got, err := w.dispatch(s, domain.EvPromote{})
	if err != nil || got.State != domain.StateCommitted || w.files["live"] != s.NewDigest || len(w.files) != 1 {
		t.Fatalf("landed in %v, error %v, files %v", got.State, err, w.files)
	}
}

// TestPromoteSingleFault makes every port call of a promotion fail in turn. Whatever fails, nothing
// may move afterwards unless the session is reverting, and a landing state must explain itself.
func TestPromoteSingleFault(t *testing.T) {
	clean, s := planned(t)
	if _, err := clean.dispatch(s, domain.EvPromote{}); err != nil {
		t.Fatal(err)
	}
	for n, label := range clean.trace {
		for _, fate := range []domain.Outcome{domain.OutcomeRejected, domain.OutcomeUnknown} {
			t.Run(fmt.Sprintf("%d %s fate %d", n+1, label, fate), func(t *testing.T) {
				w, s := planned(t)
				w.fail = map[int]domain.Outcome{n + 1: fate}
				got, err := w.dispatch(s, domain.EvPromote{})

				effects := func(calls []string) (out []string) {
					for _, c := range calls {
						if strings.HasPrefix(c, "Refs.Advance(") || strings.HasPrefix(c, "Files.Rename(") {
							out = append(out, c)
						}
					}
					return out
				}
				if later := effects(w.trace[n+1:]); len(later) > 0 {
					t.Errorf("effects after the fault: %v", later)
				}
				if err != nil {
					if got != s || len(effects(w.trace)) > 0 {
						t.Errorf("error %v, but the session or the world changed: %v", err, w.trace)
					}
					return
				}
				if got.State == domain.StateCommitted {
					t.Errorf("committed despite the fault")
				}
				if got.Cause == domain.CauseNone {
					t.Errorf("landed in %v without a cause", got.State)
				}
				moved := slices.ContainsFunc(w.saved, func(p domain.PinState) bool { return p == domain.StateReverting })
				refused := (strings.HasPrefix(label, "Refs.Advance(") && fate == domain.OutcomeRejected) || strings.HasPrefix(label, "Files.Rename(")
				if moved != refused {
					t.Errorf("reverting = %v, want %v", moved, refused)
				}
			})
		}
	}
}

func TestPromoteRefusesStaleFiles(t *testing.T) {
	for name, tamper := range map[string]func(map[string]string){
		"live changed":  func(f map[string]string) { f["live"] = "other" },
		"staged gone":   func(f map[string]string) { delete(f, "staged") },
		"backup exists": func(f map[string]string) { f["backup-s1"] = "older" },
	} {
		t.Run(name, func(t *testing.T) {
			w, s := planned(t)
			tamper(w.files)
			got, err := w.dispatch(s, domain.EvPromote{})
			if !errors.Is(err, ErrStale) || got != s || len(w.saved) > 0 {
				t.Errorf("state %v, error %v, saved %v", got.State, err, w.saved)
			}
		})
	}
}

func TestAbort(t *testing.T) {
	w, s := planned(t)
	got, err := w.dispatch(s, domain.EvAbort{})
	if _, staged := w.files["staged"]; err != nil || got.State != domain.StateIdle || staged {
		t.Errorf("planned: state %v, error %v, files %v", got.State, err, w.files)
	}
	s.State = domain.StateQuarantined
	if _, err := w.dispatch(s, domain.EvAbort{}); !errors.Is(err, ErrNeedsAck) {
		t.Errorf("quarantined without acknowledgement: %v", err)
	}
	if got, err := w.dispatch(s, domain.EvAbort{Acknowledge: true}); err != nil || got.State != domain.StateIdle {
		t.Errorf("quarantined with acknowledgement: state %v, error %v", got.State, err)
	}
	s.State = domain.StateInDoubt
	if _, err := w.dispatch(s, domain.EvAbort{Acknowledge: true}); !errors.Is(err, ErrState) {
		t.Errorf("in doubt: %v", err)
	}
}
