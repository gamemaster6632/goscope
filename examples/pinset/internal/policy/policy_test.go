package policy

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"example.com/pinset/internal/domain"
)

const (
	oldOID = "1111111111111111111111111111111111111111"
	newOID = "2222222222222222222222222222222222222222"
)

func event(n int) domain.EvPlan {
	repos := [domain.MaxPins]string{"a", "b", "c", "d", "e", "f", "g", "h"}
	return domain.EvPlan{
		ID:      "s1",
		Mirrors: domain.Mirrors{Repos: repos, Ref: "refs/pinset/current", N: n},
		Target:  newOID,
		Paths:   domain.Paths{Live: "m", Staged: "m.staged", Backup: "m.s1.bak"},
	}
}

func headsOf(oids ...domain.OID) [domain.MaxPins]domain.Observed {
	var heads [domain.MaxPins]domain.Observed
	for i, oid := range oids {
		heads[i] = domain.Observed{OID: oid, Readable: true}
	}
	return heads
}

func uniform(oid domain.OID) [domain.MaxPins]domain.Observed {
	return headsOf(oid, oid, oid, oid, oid, oid, oid, oid)
}

func session(t *testing.T, n int) domain.Session {
	t.Helper()
	s, err := Plan(event(n), uniform(oldOID))
	if err != nil {
		t.Fatal(err)
	}
	return WithDigests(s, "was", "next")
}

func TestPlan(t *testing.T) {
	for _, n := range []int{1, domain.MaxPins} {
		s, err := Plan(event(n), uniform(oldOID))
		if err != nil || s.State != domain.StatePlanned || s.Cause != domain.CauseNone {
			t.Fatalf("n=%d: state %v, error %v", n, s.State, err)
		}
		for i, pin := range s.Pins {
			want := domain.Pin{}
			if i < n {
				want = domain.Pin{Repo: event(n).Mirrors.Repos[i], Ref: "refs/pinset/current", Old: oldOID, New: newOID}
			}
			if pin != want {
				t.Errorf("n=%d pin %d = %+v", n, i, pin)
			}
		}
	}
	// A ref that does not exist yet is a legitimate old value.
	if _, err := Plan(event(1), headsOf("")); err != nil {
		t.Errorf("absent ref: %v", err)
	}
}

func TestPlanRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*domain.EvPlan, *[domain.MaxPins]domain.Observed)
		want error
	}{
		{"no mirrors", func(e *domain.EvPlan, _ *[domain.MaxPins]domain.Observed) { e.Mirrors.N = 0 }, ErrBadBatch},
		{"negative count", func(e *domain.EvPlan, _ *[domain.MaxPins]domain.Observed) { e.Mirrors.N = -1 }, ErrBadBatch},
		{"too many", func(e *domain.EvPlan, _ *[domain.MaxPins]domain.Observed) { e.Mirrors.N = domain.MaxPins + 1 }, ErrBadBatch},
		{"no target", func(e *domain.EvPlan, _ *[domain.MaxPins]domain.Observed) { e.Target = "" }, ErrBadBatch},
		{"no ref", func(e *domain.EvPlan, _ *[domain.MaxPins]domain.Observed) { e.Mirrors.Ref = "" }, ErrBadBatch},
		{"no id", func(e *domain.EvPlan, _ *[domain.MaxPins]domain.Observed) { e.ID = "" }, ErrBadSession},
		{"id is a path", func(e *domain.EvPlan, _ *[domain.MaxPins]domain.Observed) { e.ID = `a\b` }, ErrBadSession},
		{"id is dot dot", func(e *domain.EvPlan, _ *[domain.MaxPins]domain.Observed) { e.ID = ".." }, ErrBadSession},
		{"backup without id", func(e *domain.EvPlan, _ *[domain.MaxPins]domain.Observed) { e.Paths.Backup = "m.bak" }, ErrBadPaths},
		{"staged is live", func(e *domain.EvPlan, _ *[domain.MaxPins]domain.Observed) { e.Paths.Staged = "m" }, ErrBadPaths},
		{"no live", func(e *domain.EvPlan, _ *[domain.MaxPins]domain.Observed) { e.Paths.Live = "" }, ErrBadPaths},
		{"empty mirror", func(e *domain.EvPlan, _ *[domain.MaxPins]domain.Observed) { e.Mirrors.Repos[1] = "" }, ErrBadMirror},
		{"newline in mirror", func(e *domain.EvPlan, _ *[domain.MaxPins]domain.Observed) { e.Mirrors.Repos[1] = "x\ny" }, ErrBadMirror},
		{"duplicate", func(e *domain.EvPlan, _ *[domain.MaxPins]domain.Observed) { e.Mirrors.Repos[2] = "a" }, ErrBadMirror},
		{"unreadable", func(_ *domain.EvPlan, h *[domain.MaxPins]domain.Observed) { h[2].Readable = false }, ErrUnreadable},
		{"already at target", func(_ *domain.EvPlan, h *[domain.MaxPins]domain.Observed) { h[2].OID = newOID }, ErrAtTarget},
	} {
		e, heads := event(3), uniform(oldOID)
		tc.edit(&e, &heads)
		if _, err := Plan(e, heads); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
	// Entries past N are not part of the batch.
	e, heads := event(2), uniform(oldOID)
	e.Mirrors.Repos[5], heads[5].Readable = "a", false
	if _, err := Plan(e, heads); err != nil {
		t.Errorf("unused entries: %v", err)
	}
}

func TestManifestBody(t *testing.T) {
	want := string(newOID) + " refs/pinset/current a\n" + string(newOID) + " refs/pinset/current b\n"
	if got := ManifestBody(session(t, 2)); got != want {
		t.Errorf("body = %q", got)
	}
	s := session(t, 2)
	s.Mirrors.N = 99
	if got := strings.Count(ManifestBody(s), "\n"); got != domain.MaxPins {
		t.Errorf("damaged count renders %d lines", got)
	}
}

// TestJudgeAllAssignments checks Judge against a restatement of its definition for every way three
// mirrors can be old, new, foreign or unreadable.
func TestJudgeAllAssignments(t *testing.T) {
	s := session(t, 3)
	for code := range 64 {
		var heads [domain.MaxPins]domain.Observed
		var seen [4]int
		for i, c := 0, code; i < 3; i, c = i+1, c/4 {
			kind := c % 4
			seen[kind]++
			heads[i] = domain.Observed{OID: []domain.OID{oldOID, newOID, "other", oldOID}[kind], Readable: kind != 3}
		}
		want := VerdictMixed
		switch {
		case seen[3] > 0:
			want = VerdictUnreadable
		case seen[2] > 0:
			want = VerdictForeign
		case seen[1] == 3:
			want = VerdictAllNew
		case seen[0] == 3:
			want = VerdictAllOld
		}
		if got := Judge(s, heads); got != want {
			t.Errorf("assignment %d: %v, want %v", code, got, want)
		}
	}
}

func TestJudgeDamagedSession(t *testing.T) {
	s := session(t, 2)
	for _, n := range []int{-1, 0, domain.MaxPins + 1} {
		s.Mirrors.N = n
		if got := Judge(s, uniform(newOID)); got != VerdictForeign {
			t.Errorf("N=%d: %v", n, got)
		}
	}
	// A pin whose two values coincide must not let a foreign neighbour pass as mixed.
	s = session(t, 2)
	s.Pins[0].Old = newOID
	if got := Judge(s, headsOf(newOID, "other")); got != VerdictForeign {
		t.Errorf("degenerate pin: %v", got)
	}
}

func TestSettle(t *testing.T) {
	for _, tc := range []struct {
		verdict Verdict
		was     domain.Cause
		state   domain.PinState
		cause   domain.Cause
	}{
		{VerdictAllNew, domain.CauseUncertain, domain.StateVerifying, domain.CauseNone},
		{VerdictAllOld, domain.CauseNone, domain.StateRolledBack, domain.CauseForeign},
		{VerdictAllOld, domain.CauseRefused, domain.StateRolledBack, domain.CauseRefused},
		{VerdictMixed, domain.CauseNone, domain.StateReverting, domain.CauseForeign},
		{VerdictMixed, domain.CauseAborted, domain.StateReverting, domain.CauseAborted},
		{VerdictUnreadable, domain.CauseRefused, domain.StateInDoubt, domain.CauseUnreadable},
		{VerdictForeign, domain.CauseRefused, domain.StateQuarantined, domain.CauseForeign},
		{Verdict(99), domain.CauseNone, domain.StateQuarantined, domain.CauseForeign},
	} {
		s := session(t, 1)
		s.Cause = tc.was
		got := Settle(s, tc.verdict)
		if got.State != tc.state || got.Cause != tc.cause {
			t.Errorf("Settle(%v, cause %v) = %v/%v", tc.verdict, tc.was, got.State, got.Cause)
		}
	}
}

type step struct {
	op    domain.Op
	index int
	mark  domain.Mark
}

func journal(steps ...step) domain.Journal {
	s := domain.Session{ID: "s1"}
	var records []domain.Record
	for i, x := range steps {
		r := NewRecord(s, x.op, x.index, x.mark)
		r.Seq = i + 1
		records = append(records, r)
	}
	return domain.NewJournal(records, false)
}

const man = domain.ManifestIndex

func intent(op domain.Op, i int) step    { return step{op, i, domain.MarkIntent} }
func ack(op domain.Op, i int) step       { return step{op, i, domain.MarkAck} }
func refused(op domain.Op, i int) step   { return step{op, i, domain.MarkRefused} }
func uncertain(op domain.Op, i int) step { return step{op, i, domain.MarkUncertain} }

func published() []step {
	return []step{
		intent(domain.OpBackup, man), ack(domain.OpBackup, man),
		intent(domain.OpPublish, man), ack(domain.OpPublish, man),
	}
}

func TestReplay(t *testing.T) {
	trace := func(op domain.Op, intended, acked bool) domain.Trace {
		return domain.Trace{Dir: op, Intent: intended, Ack: acked, Torn: false}
	}
	for _, tc := range []struct {
		name  string
		steps []step
		index int
		want  domain.Trace
	}{
		{"empty", nil, 0, trace(domain.OpAdvance, false, false)},
		{"other pin only", []step{intent(domain.OpAdvance, 1)}, 0, trace(domain.OpAdvance, false, false)},
		{"intent", []step{intent(domain.OpAdvance, 0)}, 0, trace(domain.OpAdvance, true, false)},
		{"ack", []step{intent(domain.OpAdvance, 0), ack(domain.OpAdvance, 0)}, 0, trace(domain.OpAdvance, true, true)},
		{"refused", []step{intent(domain.OpAdvance, 0), refused(domain.OpAdvance, 0)}, 0, trace(domain.OpAdvance, false, false)},
		{"uncertain", []step{intent(domain.OpAdvance, 0), uncertain(domain.OpAdvance, 0)}, 0, trace(domain.OpAdvance, true, false)},
		{"uncertain then answered", []step{intent(domain.OpAdvance, 0), uncertain(domain.OpAdvance, 0), ack(domain.OpAdvance, 0)}, 0, trace(domain.OpAdvance, true, true)},
		{"restore after uncertain", []step{intent(domain.OpAdvance, 0), uncertain(domain.OpAdvance, 0), intent(domain.OpRestore, 0)}, 0, trace(domain.OpRestore, true, false)},
		{"retried restore", []step{intent(domain.OpAdvance, 0), intent(domain.OpRestore, 0), intent(domain.OpRestore, 0), ack(domain.OpRestore, 0)}, 0, trace(domain.OpRestore, true, true)},
		{"restore of another pin", []step{intent(domain.OpAdvance, 0), intent(domain.OpAdvance, 1), intent(domain.OpRestore, 1)}, 0, trace(domain.OpAdvance, true, false)},
		{"published", published(), man, trace(domain.OpPublish, true, true)},
		{"committed", append(published(), ack(domain.OpCommit, man)), man, trace(domain.OpCommit, true, true)},
		{"rolled back", []step{intent(domain.OpAdvance, 0), intent(domain.OpRestore, 0), ack(domain.OpRollback, man)}, man, trace(domain.OpRollback, true, true)},
	} {
		if got := Replay(journal(tc.steps...), tc.index); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestReplayTorn(t *testing.T) {
	record := func(id string, seq int, op domain.Op, index int, mark domain.Mark) domain.Record {
		return domain.Record{SessionID: id, Seq: seq, Op: op, Index: index, Mark: mark}
	}
	advance := record("s1", 1, domain.OpAdvance, 0, domain.MarkIntent)
	journals := map[string]domain.Journal{
		"flagged by storage": domain.NewJournal(nil, true),
		"mixed sessions":     domain.NewJournal([]domain.Record{advance, record("s2", 2, domain.OpAdvance, 1, domain.MarkIntent)}, false),
		"repeated sequence":  domain.NewJournal([]domain.Record{advance, record("s1", 1, domain.OpAdvance, 0, domain.MarkAck)}, false),
		"unknown op":         journal(step{domain.Op(99), 0, domain.MarkIntent}),
		"negative op":        journal(step{domain.Op(-1), 0, domain.MarkIntent}),
		"unknown mark":       journal(step{domain.OpAdvance, 0, domain.Mark(99)}),
		"pin index too high": journal(intent(domain.OpAdvance, domain.MaxPins)),
		"pin step on file":   journal(intent(domain.OpAdvance, man)),
		"file step on pin":   journal(intent(domain.OpBackup, 0)),
		"ack without intent": journal(ack(domain.OpAdvance, 0)),
		"refusal unasked":    journal(refused(domain.OpAdvance, 0)),
		"ack of other step":  journal(intent(domain.OpAdvance, 0), ack(domain.OpRestore, 0)),
		"double ack":         journal(intent(domain.OpAdvance, 0), ack(domain.OpAdvance, 0), ack(domain.OpAdvance, 0)),
		"ack after refusal":  journal(intent(domain.OpAdvance, 0), refused(domain.OpAdvance, 0), ack(domain.OpAdvance, 0)),
		"advance again":      journal(intent(domain.OpAdvance, 0), ack(domain.OpAdvance, 0), intent(domain.OpAdvance, 0)),
		"restore replayed":   journal(intent(domain.OpAdvance, 0), intent(domain.OpRestore, 0), ack(domain.OpRestore, 0), intent(domain.OpRestore, 0)),
		"restore unmoved":    journal(intent(domain.OpRestore, 0)),
		"restore refused":    journal(intent(domain.OpAdvance, 0), refused(domain.OpAdvance, 0), intent(domain.OpRestore, 0)),
		"unpublish first":    journal(intent(domain.OpUnpublish, man)),
		"unbackup first":     journal(intent(domain.OpUnbackup, man)),
		"advance after undo": journal(intent(domain.OpAdvance, 0), intent(domain.OpRestore, 0), intent(domain.OpAdvance, 1)),
		"commit unpublished": journal(ack(domain.OpCommit, man)),
		"commit after undo":  journal(append(published(), intent(domain.OpUnpublish, man), ack(domain.OpCommit, man))...),
		"record after close": journal(append(published(), ack(domain.OpCommit, man), intent(domain.OpUnpublish, man))...),
		"rolled back twice":  journal(ack(domain.OpRollback, man), ack(domain.OpRollback, man)),
	}
	want := domain.Trace{Dir: domain.OpAdvance, Intent: false, Ack: false, Torn: true}
	for name, j := range journals {
		// Damage anywhere taints every subject, including ones it never mentions.
		for _, i := range []int{man, 0, 7} {
			if got := Replay(j, i); got != want {
				t.Errorf("%s, subject %d: %+v", name, i, got)
			}
		}
	}
	for _, i := range []int{-2, domain.MaxPins} {
		if got := Replay(journal(), i); got != want {
			t.Errorf("subject %d: %+v", i, got)
		}
	}
}

func TestReconcile(t *testing.T) {
	pin := domain.Pin{Repo: "a", Ref: "r", Old: oldOID, New: newOID}
	for _, tc := range []struct {
		dir          domain.Op
		intent, ack  bool
		atNew, atOld Action
	}{
		{domain.OpAdvance, false, false, ActionQuarantine, ActionAdvance},
		{domain.OpAdvance, true, false, ActionRestore, ActionSkip},
		{domain.OpAdvance, true, true, ActionRestore, ActionQuarantine},
		{domain.OpRestore, false, false, ActionRestore, ActionSkip},
		{domain.OpRestore, true, false, ActionRestore, ActionSkip},
		{domain.OpRestore, true, true, ActionQuarantine, ActionSkip},
		{domain.OpPublish, true, true, ActionQuarantine, ActionQuarantine},
	} {
		tr := domain.Trace{Dir: tc.dir, Intent: tc.intent, Ack: tc.ack, Torn: false}
		at := func(oid domain.OID, readable bool) Action {
			return Reconcile(pin, tr, domain.Observed{OID: oid, Readable: readable})
		}
		if got := at(newOID, true); got != tc.atNew {
			t.Errorf("%+v at new: %v, want %v", tr, got, tc.atNew)
		}
		if got := at(oldOID, true); got != tc.atOld {
			t.Errorf("%+v at old: %v, want %v", tr, got, tc.atOld)
		}
		if got := at("other", true); got != ActionQuarantine {
			t.Errorf("%+v third value: %v", tr, got)
		}
		if got := at(newOID, false); got != ActionHold {
			t.Errorf("%+v unreadable: %v", tr, got)
		}
		tr.Torn = true
		if got := at(oldOID, false); got != ActionQuarantine {
			t.Errorf("%+v torn: %v", tr, got)
		}
	}
	pin.Old = newOID
	if got := Reconcile(pin, domain.Trace{Dir: domain.OpAdvance, Intent: true, Ack: false, Torn: false}, domain.Observed{OID: newOID, Readable: true}); got != ActionQuarantine {
		t.Errorf("degenerate pin: %v", got)
	}
}

// TestReconcileManifestMatrix states, for every journal position, which file shapes it explains.
// Every other combination must quarantine.
func TestReconcileManifestMatrix(t *testing.T) {
	type shapes map[string]domain.ManifestSeen
	for _, old := range []string{"was", "", "next"} { // "next": the old manifest had the same bytes
		s := session(t, 1)
		s.OldDigest = old
		all := shapes{
			"untouched": {Live: old, Staged: "next", Backup: ""},
			"published": {Live: "next", Staged: "", Backup: old},
		}
		backed := "untouched"
		if old != "" {
			all["backed"] = domain.ManifestSeen{Live: "", Staged: "next", Backup: old}
			backed = "backed"
		}
		action := func(shape string) Action {
			switch shape {
			case "untouched":
				return ActionSkip
			}
			return ActionRestore
		}
		for _, tc := range []struct {
			name    string
			trace   domain.Trace
			allowed []string
		}{
			{"none", domain.Trace{Dir: domain.OpAdvance}, []string{"untouched"}},
			{"backup intent", domain.Trace{Dir: domain.OpBackup, Intent: true}, []string{"untouched", backed}},
			{"backup ack", domain.Trace{Dir: domain.OpBackup, Intent: true, Ack: true}, []string{backed}},
			{"backup refused", domain.Trace{Dir: domain.OpBackup}, []string{"untouched"}},
			{"publish intent", domain.Trace{Dir: domain.OpPublish, Intent: true}, []string{backed, "published"}},
			{"publish ack", domain.Trace{Dir: domain.OpPublish, Intent: true, Ack: true}, []string{"published"}},
			{"publish refused", domain.Trace{Dir: domain.OpPublish}, []string{backed}},
			{"unpublish intent", domain.Trace{Dir: domain.OpUnpublish, Intent: true}, []string{"published", backed}},
			{"unpublish ack", domain.Trace{Dir: domain.OpUnpublish, Intent: true, Ack: true}, []string{backed}},
			{"unpublish refused", domain.Trace{Dir: domain.OpUnpublish}, []string{"published"}},
			{"unbackup intent", domain.Trace{Dir: domain.OpUnbackup, Intent: true}, []string{backed, "untouched"}},
			{"unbackup ack", domain.Trace{Dir: domain.OpUnbackup, Intent: true, Ack: true}, []string{"untouched"}},
			{"unbackup refused", domain.Trace{Dir: domain.OpUnbackup}, []string{backed}},
			{"commit", domain.Trace{Dir: domain.OpCommit, Intent: true, Ack: true}, []string{"published"}},
			{"rollback", domain.Trace{Dir: domain.OpRollback, Intent: true, Ack: true}, []string{"untouched"}},
			{"restore", domain.Trace{Dir: domain.OpRestore, Intent: true}, nil},
		} {
			for shape, seen := range all {
				want := ActionQuarantine
				if slices.Contains(tc.allowed, shape) {
					want = action(shape)
					switch {
					case tc.trace.Dir == domain.OpAdvance:
						want = ActionAdvance
					case tc.trace.Dir == domain.OpCommit:
						want = ActionSkip
					}
				}
				if got := ReconcileManifest(s, tc.trace, seen); got != want {
					t.Errorf("old %q, %s, %s: %v, want %v", old, tc.name, shape, got, want)
				}
			}
		}
	}
}

func TestReconcileManifestEvidence(t *testing.T) {
	s := session(t, 1)
	none := domain.Trace{Dir: domain.OpAdvance}
	// A discarded staged file is fine while nothing has moved.
	if got := ReconcileManifest(s, none, domain.ManifestSeen{Live: "was"}); got != ActionAdvance {
		t.Errorf("discarded staged: %v", got)
	}
	for name, seen := range map[string]domain.ManifestSeen{
		"third live":            {Live: "other", Staged: "next"},
		"third staged":          {Live: "was", Staged: "other"},
		"third backup":          {Live: "was", Staged: "next", Backup: "other"},
		"live gone":             {Staged: "next"},
		"backup without staged": {Backup: "was"},
		"published, no backup":  {Live: "next"},
	} {
		if got := ReconcileManifest(s, none, seen); got != ActionQuarantine {
			t.Errorf("%s: %v", name, got)
		}
	}
	if got := ReconcileManifest(s, domain.Trace{Torn: true}, domain.ManifestSeen{Live: "was", Staged: "next"}); got != ActionQuarantine {
		t.Errorf("torn: %v", got)
	}
	s.NewDigest = ""
	if got := ReconcileManifest(s, none, domain.ManifestSeen{Live: "was"}); got != ActionQuarantine {
		t.Errorf("no staged digest: %v", got)
	}
}

// TestRecoveryFromEveryCrashPoint walks the forward protocol one record at a time, with the effect
// of the latest intent both applied and not, and requires that no honest prefix is quarantined and
// that Restore is offered exactly when something is in effect.
func TestRecoveryFromEveryCrashPoint(t *testing.T) {
	s := session(t, 2)
	forward := []step{
		intent(domain.OpAdvance, 0), ack(domain.OpAdvance, 0),
		intent(domain.OpAdvance, 1), ack(domain.OpAdvance, 1),
		intent(domain.OpBackup, man), ack(domain.OpBackup, man),
		intent(domain.OpPublish, man), ack(domain.OpPublish, man),
	}
	files := []domain.ManifestSeen{
		{Live: "was", Staged: "next"},
		{Staged: "next", Backup: "was"},
		{Live: "next", Backup: "was"},
	}
	for n := 0; n <= len(forward); n++ {
		variants := []bool{false}
		if n > 0 && forward[n-1].mark == domain.MarkIntent {
			variants = append(variants, true)
		}
		for _, landed := range variants {
			applied := n / 2 // steps in effect, all acknowledged ones
			if landed {
				applied++
			}
			j := journal(forward[:n]...)
			for i := range 2 {
				at := domain.OID(oldOID)
				if i < applied {
					at = newOID
				}
				got := Reconcile(s.Pins[i], Replay(j, i), domain.Observed{OID: at, Readable: true})
				if got == ActionQuarantine || (got == ActionRestore) != (i < applied) {
					t.Errorf("after %d records (landed %v), pin %d: %v", n, landed, i, got)
				}
			}
			shape := max(applied-2, 0)
			got := ReconcileManifest(s, Replay(j, man), files[shape])
			if got == ActionQuarantine || (got == ActionRestore) != (shape > 0) {
				t.Errorf("after %d records (landed %v), manifest: %v", n, landed, got)
			}
		}
	}
}

func TestReport(t *testing.T) {
	s := Land(session(t, 3), domain.StateInDoubt, domain.CauseUncertain)
	heads := headsOf(newOID, oldOID, "")
	heads[2].Readable = false
	got := Report(s, heads)
	lines := strings.Split(got, "\n")
	if lines[0] != "MIXED: only 1 of 3 mirrors hold the target" || lines[1] != "session s1: in-doubt (a move may or may not have happened)" {
		t.Errorf("heading:\n%s", got)
	}
	for i, want := range []string{"new ", "old ", "UNREADABLE"} {
		if line := lines[4+i]; !strings.HasPrefix(line, want) || !strings.HasSuffix(line, s.Pins[i].Repo) {
			t.Errorf("mirror %d: %q", i, line)
		}
	}
	for _, heads := range [][domain.MaxPins]domain.Observed{uniform(oldOID), uniform(newOID)} {
		if got := Report(session(t, 3), heads); strings.Contains(got, "MIXED") {
			t.Errorf("uniform batch called mixed:\n%s", got)
		}
	}
	s.Mirrors.N = 0
	if got := Report(s, heads); strings.Contains(got, "MIRROR") {
		t.Errorf("table without mirrors:\n%s", got)
	}
	s = session(t, 1)
	s.ID = "x\x1b[2J"
	if got := Report(s, heads); strings.Contains(got, "\x1b") {
		t.Errorf("control characters reach the terminal: %q", got)
	}
}

func TestNames(t *testing.T) {
	states := map[string]bool{}
	for state := domain.StateIdle; state <= domain.StateQuarantined; state++ {
		states[StateName(state)] = true
	}
	causes := map[string]bool{}
	for cause := domain.CauseNone; cause <= domain.CauseAborted; cause++ {
		causes[CauseName(cause)] = true
	}
	if len(states) != 9 || states["invalid"] || len(causes) != 10 || causes["invalid"] {
		t.Errorf("states %v, causes %v", states, causes)
	}
	if StateName(domain.PinState(99)) != "invalid" || CauseName(domain.Cause(99)) != "invalid" {
		t.Error("values outside the enums must say so")
	}
}
