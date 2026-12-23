package pinset

import (
	"example.com/pinset/internal/domain"
	"example.com/pinset/internal/policy"
)

// recoverBatch may run after any durable write, including a commit whose
// final session save failed. Finished sessions have no more work to replay.
//
//goscope:transition Applying, Verifying, Reverting, InDoubt -> Reverting, Committed, RolledBack, InDoubt, Quarantined
func recoverBatch(s domain.Session, refs Refs, log Log, files Files) (domain.Session, error) {
	switch s.State {
	case domain.StateApplying, domain.StateVerifying, domain.StateReverting, domain.StateInDoubt:
		next := reconcileBatch(s, refs, log, files)
		return next, nil
	case domain.StateIdle, domain.StatePlanned, domain.StateCommitted, domain.StateRolledBack, domain.StateQuarantined:
	}
	return s, ErrState
}

// reconcileBatch runs with exclusive ownership. Resolve every pin and both
// renames before moving anything. Re-read even when the saved cause suggests
// which step failed: that save itself may have been interrupted.
func reconcileBatch(s domain.Session, refs Refs, log Log, files Files) domain.Session {
	j, err := log.Load(s.ID)
	if err != nil {
		next := store(policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed), log)
		return next
	}
	if j.Torn() || s.Mirrors.N < 1 || s.Mirrors.N > domain.MaxPins || (j.Len() > 0 && j.At(0).SessionID != s.ID) {
		next := store(policy.Land(s, domain.StateQuarantined, domain.CauseTorn), log)
		return next
	}
	heads, err := refs.Observe(s.Mirrors)
	if err != nil {
		next := store(policy.Land(s, domain.StateInDoubt, domain.CauseUnreadable), log)
		return next
	}
	seen, err := files.Observe(s.Paths)
	if err != nil {
		next := store(policy.Land(s, domain.StateInDoubt, domain.CauseUnreadable), log)
		return next
	}
	decision := settle(s, j, heads, seen)
	if decision.State != domain.StateReverting || s.State != domain.StateReverting {
		decision = store(decision, log)
	}
	if decision.State != domain.StateReverting {
		return decision
	}
	back := undoBatch(decision, heads, seen, refs, log, files)
	return back
}

// A terminal record is a decision, not an invitation to repeat the writes.
// The committed files and pins must still match that decision. Without a
// decision we roll back, even if publication just beat the crash.
func settle(s domain.Session, j domain.Journal, heads [domain.MaxPins]domain.Observed, seen domain.ManifestSeen) domain.Session {
	verdict := policy.Judge(s, heads)
	if verdict == policy.VerdictUnreadable {
		return policy.Land(s, domain.StateInDoubt, domain.CauseUnreadable)
	}
	if verdict == policy.VerdictForeign {
		return policy.Land(s, domain.StateQuarantined, domain.CauseForeign)
	}
	// Replay checks the entire prefix, even when the tail is a commit.
	manifest := policy.Replay(j, domain.ManifestIndex)
	if manifest.Torn {
		return policy.Land(s, domain.StateQuarantined, domain.CauseTorn)
	}
	action := policy.ReconcileManifest(s, manifest, seen)
	if action == policy.ActionQuarantine {
		return policy.Land(s, domain.StateQuarantined, domain.CauseForeign)
	}
	if action == policy.ActionHold {
		return policy.Land(s, domain.StateInDoubt, domain.CauseUnreadable)
	}
	if manifest.Dir == domain.OpCommit || manifest.Dir == domain.OpRollback {
		if !manifest.Ack {
			return policy.Land(s, domain.StateQuarantined, domain.CauseTorn)
		}
		if manifest.Dir == domain.OpCommit && verdict == policy.VerdictAllNew {
			return policy.Land(s, domain.StateCommitted, domain.CauseNone)
		}
		if manifest.Dir == domain.OpRollback && verdict == policy.VerdictAllOld {
			return policy.Land(s, domain.StateRolledBack, s.Cause)
		}
		return policy.Land(s, domain.StateQuarantined, domain.CauseForeign)
	}
	if j.Len() > 0 {
		last := j.At(j.Len() - 1)
		if last.Op == domain.OpRestore && last.Mark == domain.MarkRefused {
			return policy.Land(s, domain.StateQuarantined, domain.CauseUndoFailed)
		}
	}
	for i := 0; i < domain.MaxPins; i++ {
		if i >= s.Mirrors.N {
			break
		}
		trace := policy.Replay(j, i)
		if trace.Torn {
			return policy.Land(s, domain.StateQuarantined, domain.CauseTorn)
		}
		action := policy.Reconcile(s.Pins[i], trace, heads[i])
		if action == policy.ActionQuarantine {
			return policy.Land(s, domain.StateQuarantined, domain.CauseForeign)
		}
		if action == policy.ActionHold {
			return policy.Land(s, domain.StateInDoubt, domain.CauseUnreadable)
		}
	}
	if s.Cause == domain.CauseNone {
		return policy.Land(s, domain.StateReverting, domain.CauseAborted)
	}
	return policy.Land(s, domain.StateReverting, s.Cause)
}
