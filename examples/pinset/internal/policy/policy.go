// Package policy holds the pure decisions of a promotion.
package policy

// Wave 2 owner: sonnet5.6
//
// The signatures are fixed. Land, NewRecord and WithDigests are complete. Plan, ManifestBody, Judge
// and Settle do just enough for the happy path. Replay, Reconcile, ReconcileManifest and Report are
// stubs that answer with the most cautious value.

import (
	"errors"
	"strings"

	"example.com/pinset/internal/domain"
)

// Action is what recovery should do about one pin, or about the manifest.
type Action int

const (
	ActionSkip Action = iota
	ActionAdvance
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
	ErrBadBatch   = errors.New("a batch needs between 1 and 8 mirrors and a target")
	ErrUnreadable = errors.New("a mirror's ref cannot be read")
)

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

// Plan opens a session that moves every mirror from its observed head to the target.
func Plan(e domain.EvPlan, heads [domain.MaxPins]domain.Observed) (domain.Session, error) {
	s := domain.Session{
		ID: e.ID, State: domain.StatePlanned, Cause: domain.CauseNone,
		Mirrors: e.Mirrors, Pins: [domain.MaxPins]domain.Pin{}, Paths: e.Paths,
		OldDigest: "", NewDigest: "",
	}
	if e.Mirrors.N < 1 || e.Mirrors.N > domain.MaxPins || e.Target == "" {
		return s, ErrBadBatch
	}
	for i := 0; i < e.Mirrors.N; i++ {
		if !heads[i].Readable {
			return s, ErrUnreadable
		}
		s.Pins[i] = domain.Pin{Repo: e.Mirrors.Repos[i], Ref: e.Mirrors.Ref, Old: heads[i].OID, New: e.Target}
	}
	return s, nil
}

// ManifestBody renders the manifest that the session publishes.
func ManifestBody(s domain.Session) string {
	var b strings.Builder
	for i := 0; i < s.Mirrors.N; i++ {
		b.WriteString(string(s.Pins[i].New) + " " + s.Pins[i].Ref + " " + s.Pins[i].Repo + "\n")
	}
	return b.String()
}

// Judge compares the observed refs with the session. Unreadable wins over Foreign.
func Judge(s domain.Session, heads [domain.MaxPins]domain.Observed) Verdict {
	atNew, atOld := 0, 0
	for i := 0; i < s.Mirrors.N; i++ {
		if !heads[i].Readable {
			return VerdictUnreadable
		}
		if heads[i].OID == s.Pins[i].New {
			atNew++
		}
		if heads[i].OID == s.Pins[i].Old {
			atOld++
		}
	}
	switch {
	case atNew == s.Mirrors.N:
		return VerdictAllNew
	case atOld == s.Mirrors.N:
		return VerdictAllOld
	case atNew+atOld >= s.Mirrors.N:
		return VerdictMixed
	}
	return VerdictForeign
}

// Settle lands a session whose refs are not all new.
func Settle(s domain.Session, v Verdict) domain.Session {
	switch v {
	case VerdictAllNew:
		return Land(s, domain.StateVerifying, domain.CauseNone)
	case VerdictAllOld:
		return Land(s, domain.StateRolledBack, domain.CauseForeign)
	case VerdictMixed:
		return Land(s, domain.StateReverting, domain.CauseForeign)
	case VerdictUnreadable:
		return Land(s, domain.StateInDoubt, domain.CauseUnreadable)
	case VerdictForeign:
		return Land(s, domain.StateQuarantined, domain.CauseForeign)
	}
	return Land(s, domain.StateQuarantined, domain.CauseForeign)
}

// Replay condenses the records about pin i, or about the manifest if i is domain.ManifestIndex.
//
// STUB: it reports every journal as torn.
func Replay(j domain.Journal, i int) domain.Trace {
	return domain.Trace{Dir: domain.OpAdvance, Intent: false, Ack: false, Torn: true}
}

// Reconcile decides what to do about one pin.
//
// STUB
func Reconcile(p domain.Pin, t domain.Trace, o domain.Observed) Action {
	return ActionHold
}

// ReconcileManifest decides what to do about the manifest files.
//
// STUB
func ReconcileManifest(s domain.Session, t domain.Trace, m domain.ManifestSeen) Action {
	return ActionHold
}

// Report renders a session and its mirrors for a person.
//
// STUB
func Report(s domain.Session, heads [domain.MaxPins]domain.Observed) string {
	return s.ID + "\n"
}
