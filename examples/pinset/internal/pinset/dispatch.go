package pinset

import (
	"errors"

	"example.com/pinset/internal/domain"
	"example.com/pinset/internal/policy"
)

var (
	ErrState    = errors.New("event not allowed in this state")
	ErrStale    = errors.New("manifest files changed since the session was planned")
	ErrDrift    = errors.New("committed refs no longer match the session")
	ErrNeedsAck = errors.New("quarantined session needs an explicit acknowledgement")
)

// Dispatch applies one event to a session. It carries no transition directive on purpose: goscope
// v0.7 derives one state-matrix column per sealed event variant from the handlers it calls.
func Dispatch(s domain.Session, ev domain.Event, refs Refs, log Log, files Files) (domain.Session, error) {
	switch e := ev.(type) {
	case domain.EvPlan:
		next, err := planBatch(s, e, refs, log, files)
		return next, err
	case domain.EvPromote:
		next, err := promoteBatch(s, refs, log, files)
		return next, err
	case domain.EvRecover:
		next, err := recoverBatch(s, refs, log, files)
		return next, err
	case domain.EvAbort:
		next, err := abortBatch(s, e, log, files)
		return next, err
	case domain.EvInspect:
		next, err := inspectBatch(s, refs)
		return next, err
	}
	return s, ErrState
}

// planBatch opens a new session in place of a finished one.
//
//goscope:transition Idle, RolledBack, Committed -> Planned
func planBatch(s domain.Session, e domain.EvPlan, refs Refs, log Log, files Files) (domain.Session, error) {
	switch s.State {
	case domain.StateIdle, domain.StateRolledBack, domain.StateCommitted:
	case domain.StatePlanned, domain.StateApplying, domain.StateVerifying, domain.StateReverting, domain.StateInDoubt, domain.StateQuarantined:
		return s, ErrState
	}
	heads, err := refs.Observe(e.Mirrors)
	if err != nil {
		return s, err
	}
	seen, err := files.Observe(e.Paths)
	if err != nil {
		return s, err
	}
	planned, err := policy.Plan(e, heads)
	if err != nil {
		return s, err
	}
	digest, err := files.Stage(e.Paths.Staged, policy.ManifestBody(planned))
	if err != nil {
		return s, err
	}
	next := policy.WithDigests(planned, seen.Live, digest)
	err = log.Save(next)
	if err != nil {
		// The plan may have been stored, and it needs the staged file. An orphan does no harm.
		return s, err
	}
	return next, nil
}

// abortBatch gives up a session without touching refs or the live manifest.
//
//goscope:transition Planned, Quarantined -> Idle
func abortBatch(s domain.Session, e domain.EvAbort, log Log, files Files) (domain.Session, error) {
	switch s.State {
	case domain.StatePlanned:
		// Discard is idempotent, so an abort that fails below can be repeated.
		err := files.Discard(s.Paths.Staged)
		if err != nil {
			return s, err
		}
	case domain.StateQuarantined:
		// The files are evidence and stay.
		if !e.Acknowledge {
			return s, ErrNeedsAck
		}
	case domain.StateIdle, domain.StateApplying, domain.StateVerifying, domain.StateCommitted, domain.StateReverting, domain.StateRolledBack, domain.StateInDoubt:
		return s, ErrState
	}
	next := policy.Land(s, domain.StateIdle, domain.CauseAborted)
	err := log.Save(next)
	if err != nil {
		return s, err
	}
	return next, nil
}

// inspectBatch re-reads the refs. The session stays as it is; a committed one must still hold.
func inspectBatch(s domain.Session, refs Refs) (domain.Session, error) {
	heads, err := refs.Observe(s.Mirrors)
	if err != nil {
		return s, err
	}
	if s.State == domain.StateCommitted && policy.Judge(s, heads) != policy.VerdictAllNew {
		return s, ErrDrift
	}
	return s, nil
}
