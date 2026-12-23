// Package policy holds the pure decisions of a promotion.
package policy

import (
	"errors"
	"fmt"
	"strings"

	"example.com/pinset/internal/domain"
)

// Action is what the evidence allows recovery to do about one pin, or about the manifest.
type Action int

const (
	// ActionSkip means that there is nothing to take back.
	ActionSkip Action = iota
	// ActionAdvance means that no forward step stands: none was journaled, or it was refused. Only a
	// roll-forward would do anything; a rollback treats it like ActionSkip.
	ActionAdvance
	// ActionRestore means that a journaled step is in effect and can be taken back.
	ActionRestore
	ActionHold // evidence is missing; change nothing
	ActionQuarantine
)

// Verdict summarizes the refs of a whole batch.
type Verdict int

const (
	VerdictAllNew Verdict = iota
	VerdictAllOld
	VerdictMixed
	VerdictUnreadable
	VerdictForeign
)

var (
	ErrBadBatch   = errors.New("a batch needs between 1 and 8 mirrors, a ref and a target")
	ErrBadSession = errors.New("the session id must be a plain file name")
	ErrBadMirror  = errors.New("a mirror is empty, listed twice, or holds a control character")
	ErrBadPaths   = errors.New("the manifest paths must be set and distinct, and the backup must name the session")
	ErrAtTarget   = errors.New("a mirror already holds the target")
	ErrUnreadable = errors.New("a mirror's ref cannot be read")
)

// controls are the characters that would corrupt the manifest or a terminal.
const controls = "\n\r\t\x00\x1b"

// Land moves the session to a state and records why.
func Land(s domain.Session, state domain.PinState, cause domain.Cause) domain.Session {
	s.State = state
	s.Cause = cause
	return s
}

// NewRecord builds a journal entry. The log assigns its sequence number.
func NewRecord(s domain.Session, op domain.Op, index int, mark domain.Mark) domain.Record {
	return domain.Record{SessionID: s.ID, Seq: 0, Op: op, Index: index, Mark: mark}
}

// WithDigests records the digests of the live and of the staged manifest.
func WithDigests(s domain.Session, oldDigest, newDigest string) domain.Session {
	s.OldDigest = oldDigest
	s.NewDigest = newDigest
	return s
}

// Plan opens a session that moves every mirror from its observed head to the target. It refuses a
// mirror that is listed twice or that already holds the target, because restoring it would mean
// nothing. Two spellings of one repository are the adapter's job; Plan compares the strings.
func Plan(e domain.EvPlan, heads [domain.MaxPins]domain.Observed) (domain.Session, error) {
	s := domain.Session{
		ID: e.ID, State: domain.StatePlanned, Cause: domain.CauseNone,
		Mirrors: e.Mirrors, Pins: [domain.MaxPins]domain.Pin{}, Paths: e.Paths,
		OldDigest: "", NewDigest: "",
	}
	n := e.Mirrors.N
	if n < 1 || n > domain.MaxPins || e.Target == "" || !printable(e.Mirrors.Ref) || !printable(string(e.Target)) {
		return s, ErrBadBatch
	}
	if !printable(e.ID) || strings.ContainsAny(e.ID, `/\:`) || e.ID == "." || e.ID == ".." {
		return s, ErrBadSession
	}
	p := e.Paths
	if p.Live == "" || p.Staged == "" || p.Live == p.Staged || p.Live == p.Backup || p.Staged == p.Backup || !strings.Contains(p.Backup, e.ID) {
		return s, ErrBadPaths
	}
	for i := 0; i < n; i++ {
		repo := e.Mirrors.Repos[i]
		if !printable(repo) {
			return s, fmt.Errorf("%w: mirror %d", ErrBadMirror, i+1)
		}
		for j := 0; j < i; j++ {
			if e.Mirrors.Repos[j] == repo {
				return s, fmt.Errorf("%w: %s", ErrBadMirror, repo)
			}
		}
		if !heads[i].Readable {
			return s, fmt.Errorf("%w: %s", ErrUnreadable, repo)
		}
		if heads[i].OID == e.Target {
			return s, fmt.Errorf("%w: %s", ErrAtTarget, repo)
		}
		s.Pins[i] = domain.Pin{Repo: repo, Ref: e.Mirrors.Ref, Old: heads[i].OID, New: e.Target}
	}
	return s, nil
}

// ManifestBody renders the manifest that the session publishes.
func ManifestBody(s domain.Session) string {
	var b strings.Builder
	for i := 0; i < count(s); i++ {
		b.WriteString(string(s.Pins[i].New) + " " + s.Pins[i].Ref + " " + s.Pins[i].Repo + "\n")
	}
	return b.String()
}

// Judge compares the observed refs with the session. Unreadable wins over Foreign, and a session
// without a sensible mirror count is foreign rather than vacuously complete.
func Judge(s domain.Session, heads [domain.MaxPins]domain.Observed) Verdict {
	n := s.Mirrors.N
	if n < 1 || n > domain.MaxPins {
		return VerdictForeign
	}
	atNew, atOld, foreign := 0, 0, 0
	for i := 0; i < n; i++ {
		if !heads[i].Readable {
			return VerdictUnreadable
		}
		switch heads[i].OID {
		case s.Pins[i].New:
			atNew++
		case s.Pins[i].Old:
			atOld++
		default:
			foreign++
		}
	}
	switch {
	case foreign > 0:
		return VerdictForeign
	case atNew == n:
		return VerdictAllNew
	case atOld == n:
		return VerdictAllOld
	}
	return VerdictMixed
}

// Settle lands a session according to a verdict on its refs. A session that is already off course
// keeps its cause when the refs add nothing to it.
func Settle(s domain.Session, v Verdict) domain.Session {
	cause := s.Cause
	if cause == domain.CauseNone {
		cause = domain.CauseForeign
	}
	switch v {
	case VerdictAllNew:
		return Land(s, domain.StateVerifying, domain.CauseNone)
	case VerdictAllOld:
		return Land(s, domain.StateRolledBack, cause)
	case VerdictMixed:
		return Land(s, domain.StateReverting, cause)
	case VerdictUnreadable:
		return Land(s, domain.StateInDoubt, domain.CauseUnreadable)
	case VerdictForeign:
		return Land(s, domain.StateQuarantined, domain.CauseForeign)
	}
	return Land(s, domain.StateQuarantined, domain.CauseForeign)
}

// slots is one per pin and one for the manifest.
const slots = domain.MaxPins + 1

// history is what the journal has said so far about one pin, or about the manifest.
type history struct {
	last   domain.Op
	open   bool // an intent still waits for its outcome
	intent bool // the latest step may have taken effect
	ack    bool
	stands [domain.OpRollback + 1]bool // steps that were intended and not refused
	done   [domain.OpRollback + 1]bool // steps that were acknowledged
}

// Replay condenses the records about pin i, or about the manifest if i is domain.ManifestIndex. It
// checks the whole journal, not only that subject: a journal that contradicts itself anywhere is no
// evidence about anything, and the trace is then only Torn.
//
// Intent is false after a refusal, because a refused step had no effect. Without any record about
// the subject, Dir is domain.OpAdvance and Intent and Ack are false; for the manifest that means
// that no manifest step was journaled.
func Replay(j domain.Journal, i int) domain.Trace {
	torn := domain.Trace{Dir: domain.OpAdvance, Intent: false, Ack: false, Torn: true}
	if j.Torn() || i < domain.ManifestIndex || i >= domain.MaxPins {
		return torn
	}
	var all [slots]history
	seq := 0
	undoing, finished := false, false
	for n := 0; n < j.Len(); n++ {
		r := j.At(n)
		if finished || r.SessionID != j.At(0).SessionID || r.Mark < domain.MarkIntent || r.Mark > domain.MarkUncertain {
			return torn
		}
		if r.Seq != 0 {
			if r.Seq <= seq {
				return torn
			}
			seq = r.Seq
		}
		pinStep := r.Op == domain.OpAdvance || r.Op == domain.OpRestore
		if r.Op < domain.OpAdvance || r.Op > domain.OpRollback ||
			(pinStep && (r.Index < 0 || r.Index >= domain.MaxPins)) ||
			(!pinStep && r.Index != domain.ManifestIndex) {
			return torn
		}
		k := r.Index
		if !pinStep {
			k = domain.MaxPins
		}
		h := all[k]
		switch {
		case r.Op == domain.OpCommit || r.Op == domain.OpRollback:
			// These close a session and are written once their effect is certain.
			if r.Op == domain.OpCommit && (undoing || !h.stands[domain.OpPublish]) {
				return torn
			}
			h.last, h.intent, h.ack, h.open = r.Op, r.Mark != domain.MarkRefused, r.Mark == domain.MarkAck, false
			finished = r.Mark == domain.MarkAck
		case r.Mark == domain.MarkIntent:
			// Repeating an unanswered intent is a retry. Repeating an acknowledged step is not.
			if h.done[r.Op] ||
				(r.Op == domain.OpRestore && !h.stands[domain.OpAdvance]) ||
				(r.Op == domain.OpUnpublish && !h.stands[domain.OpPublish]) ||
				(r.Op == domain.OpUnbackup && !h.stands[domain.OpBackup]) {
				return torn
			}
			forward := r.Op == domain.OpAdvance || r.Op == domain.OpBackup || r.Op == domain.OpPublish
			if forward && undoing {
				return torn
			}
			undoing = undoing || !forward
			h.last, h.intent, h.ack, h.open = r.Op, true, false, true
			h.stands[r.Op] = true
		default:
			if !h.open || h.last != r.Op {
				return torn
			}
			switch r.Mark {
			case domain.MarkAck:
				h.ack, h.open = true, false
				h.done[r.Op] = true
			case domain.MarkRefused:
				h.intent, h.open = false, false
				h.stands[r.Op] = false
			case domain.MarkUncertain:
				// Still open: a later observation may answer it.
			case domain.MarkIntent:
				return torn
			}
		}
		all[k] = h
	}
	k := i
	if i == domain.ManifestIndex {
		k = domain.MaxPins
	}
	return domain.Trace{Dir: all[k].last, Intent: all[k].intent, Ack: all[k].ack, Torn: false}
}

// Reconcile decides what to do about one pin from its journal trace and its ref. It never offers
// to take back a move that the journal does not claim, nor to repeat an acknowledged restore.
func Reconcile(p domain.Pin, t domain.Trace, o domain.Observed) Action {
	switch {
	case t.Torn:
		return ActionQuarantine
	case !o.Readable:
		return ActionHold
	case p.Old == p.New || (t.Dir != domain.OpAdvance && t.Dir != domain.OpRestore):
		return ActionQuarantine
	}
	restoring := t.Dir == domain.OpRestore
	switch o.OID {
	case p.New:
		if (restoring && t.Ack) || (!restoring && !t.Intent) {
			return ActionQuarantine // somebody else put the target there
		}
		return ActionRestore
	case p.Old:
		switch {
		case restoring:
			return ActionSkip
		case t.Ack:
			return ActionQuarantine // the move was acknowledged and somebody took it back
		case t.Intent:
			return ActionSkip // the move never landed
		}
		return ActionAdvance
	}
	return ActionQuarantine
}

// manifestShape is how far the files show the two renames to have gone.
type manifestShape int

const (
	shapeForeign manifestShape = iota
	shapeUntouched
	shapeBackedUp  // live moved to backup, staged not yet published
	shapePublished // staged is live
)

func shapeOf(s domain.Session, m domain.ManifestSeen) manifestShape {
	switch {
	case s.NewDigest == "":
		return shapeForeign
	case m.Live == s.OldDigest && m.Backup == "" && (m.Staged == s.NewDigest || m.Staged == ""):
		return shapeUntouched
	case s.OldDigest != "" && m.Live == "" && m.Staged == s.NewDigest && m.Backup == s.OldDigest:
		return shapeBackedUp
	case m.Live == s.NewDigest && m.Staged == "" && m.Backup == s.OldDigest:
		return shapePublished
	}
	return shapeForeign
}

// explains reports whether the latest journaled manifest step can have led to the shape. Without an
// old manifest there is nothing to back up, so "backed up" is the same as untouched.
func explains(t domain.Trace, shape manifestShape, hadLive bool) bool {
	backed := shapeBackedUp
	if !hadLive {
		backed = shapeUntouched
	}
	// pick names the shapes after an acknowledged, an unanswered and a refused step.
	pick := func(before, after manifestShape) bool {
		switch {
		case t.Ack:
			return shape == after
		case t.Intent:
			return shape == before || shape == after
		}
		return shape == before
	}
	switch t.Dir {
	case domain.OpBackup:
		return pick(shapeUntouched, backed)
	case domain.OpPublish:
		return pick(backed, shapePublished)
	case domain.OpUnpublish:
		return pick(shapePublished, backed)
	case domain.OpUnbackup:
		return pick(backed, shapeUntouched)
	case domain.OpCommit:
		return shape == shapePublished
	case domain.OpRollback, domain.OpAdvance:
		return shape == shapeUntouched
	case domain.OpRestore:
		return false
	}
	return false
}

// ReconcileManifest decides what to do about the manifest files. t is Replay's trace for
// domain.ManifestIndex. ActionRestore covers both renames: the caller reads m to see whether it
// must undo the publish and the backup, or only the backup. A published manifest without a commit
// record is also ActionRestore; a caller that rolls forward checks m.Live against s.NewDigest.
func ReconcileManifest(s domain.Session, t domain.Trace, m domain.ManifestSeen) Action {
	shape := shapeOf(s, m)
	if t.Torn || shape == shapeForeign || !explains(t, shape, s.OldDigest != "") {
		return ActionQuarantine
	}
	switch shape {
	case shapeUntouched:
		if t.Dir == domain.OpAdvance {
			return ActionAdvance
		}
		return ActionSkip
	case shapeBackedUp:
		return ActionRestore
	case shapePublished:
		if t.Dir == domain.OpCommit && t.Ack {
			return ActionSkip
		}
		return ActionRestore
	case shapeForeign:
		return ActionQuarantine
	}
	return ActionQuarantine
}

func printable(text string) bool {
	return text != "" && !strings.ContainsAny(text, controls)
}

// count is the number of pins in use, kept inside the array for a damaged session.
func count(s domain.Session) int {
	switch {
	case s.Mirrors.N < 0:
		return 0
	case s.Mirrors.N > domain.MaxPins:
		return domain.MaxPins
	}
	return s.Mirrors.N
}

// StateName is the state as a person reads it.
func StateName(state domain.PinState) string {
	switch state {
	case domain.StateIdle:
		return "idle"
	case domain.StatePlanned:
		return "planned"
	case domain.StateApplying:
		return "applying"
	case domain.StateVerifying:
		return "verifying"
	case domain.StateCommitted:
		return "committed"
	case domain.StateReverting:
		return "reverting"
	case domain.StateRolledBack:
		return "rolled-back"
	case domain.StateInDoubt:
		return "in-doubt"
	case domain.StateQuarantined:
		return "quarantined"
	}
	return "invalid"
}

// CauseName is empty for a session on its normal course.
func CauseName(cause domain.Cause) string {
	switch cause {
	case domain.CauseNone:
		return ""
	case domain.CauseRefused:
		return "a move was refused"
	case domain.CauseUncertain:
		return "a move may or may not have happened"
	case domain.CauseUnreadable:
		return "a mirror could not be read"
	case domain.CauseForeign:
		return "something else changed the mirrors or files"
	case domain.CauseTorn:
		return "the journal is damaged"
	case domain.CauseLogFailed:
		return "the journal could not be written"
	case domain.CauseManifestFailed:
		return "the manifest could not be moved"
	case domain.CauseUndoFailed:
		return "an undo failed"
	case domain.CauseAborted:
		return "aborted"
	}
	return "invalid"
}

// Standing says which side of the promotion a mirror is on.
func Standing(p domain.Pin, o domain.Observed) string {
	switch {
	case !o.Readable:
		return "UNREADABLE"
	case o.OID == p.New:
		return "new"
	case o.OID == p.Old:
		return "old"
	}
	return "FOREIGN"
}

// AtTarget counts the mirrors that are known to hold the target.
func AtTarget(s domain.Session, heads [domain.MaxPins]domain.Observed) int {
	at := 0
	for i := 0; i < count(s); i++ {
		if heads[i].Readable && heads[i].OID == s.Pins[i].New {
			at++
		}
	}
	return at
}

// Mixed reports that some mirrors hold the target and others are not known to.
func Mixed(s domain.Session, heads [domain.MaxPins]domain.Observed) bool {
	at := AtTarget(s, heads)
	return at > 0 && at < count(s)
}

// Report renders a session and its mirrors for a person. A batch that serves two versions says so
// on the first line.
func Report(s domain.Session, heads [domain.MaxPins]domain.Observed) string {
	var b strings.Builder
	n := count(s)
	if Mixed(s, heads) {
		fmt.Fprintf(&b, "MIXED: only %d of %d mirrors hold the target\n", AtTarget(s, heads), n)
	}
	why := CauseName(s.Cause)
	if why != "" {
		why = " (" + why + ")"
	}
	fmt.Fprintf(&b, "session %s: %s%s\n", visible(s.ID), StateName(s.State), why)
	if n == 0 {
		return b.String()
	}
	fmt.Fprintf(&b, "ref %s\n", visible(s.Mirrors.Ref))
	fmt.Fprintf(&b, "%-10s  %-12s  %-12s  %-12s  %s\n", "AT", "OLD", "NEW", "NOW", "MIRROR")
	for i := 0; i < n; i++ {
		now := "?"
		if heads[i].Readable {
			now = short(heads[i].OID)
		}
		p := s.Pins[i]
		fmt.Fprintf(&b, "%-10s  %-12s  %-12s  %-12s  %s\n", Standing(p, heads[i]), short(p.Old), short(p.New), now, visible(p.Repo))
	}
	return b.String()
}

func visible(text string) string {
	if strings.ContainsAny(text, controls) {
		return fmt.Sprintf("%q", text)
	}
	return text
}

func short(oid domain.OID) string {
	text := string(oid)
	if text == "" {
		return "(absent)"
	}
	if len(text) > 12 {
		text = text[:12]
	}
	return visible(text)
}
