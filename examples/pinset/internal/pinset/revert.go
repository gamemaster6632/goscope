package pinset

import (
	"example.com/pinset/internal/domain"
	"example.com/pinset/internal/policy"
)

// revertBatch is entered after promotion has durably selected rollback. Even a
// refused compare-and-swap can mean a foreign writer changed a ref. Check the
// whole batch before the first undo, just as on restart. A durable commit
// always wins over the caller's snapshot.
//
//goscope:transition Reverting -> Committed, RolledBack, InDoubt, Quarantined
func revertBatch(s domain.Session, refs Refs, log Log, files Files) (domain.Session, error) {
	if s.State != domain.StateReverting {
		return s, ErrState
	}
	back := reconcileBatch(s, refs, log, files)
	return back, nil
}

// undoBatch consumes a checked snapshot under the session lock. A crash can
// leave an intent without an ack even when the undo succeeded. Only reverse
// effects still visible in the snapshot.
func undoBatch(s domain.Session, heads [domain.MaxPins]domain.Observed, seen domain.ManifestSeen, refs Refs, log Log, files Files) domain.Session {
	cur := s
	if seen.Live == s.NewDigest && seen.Staged == "" && seen.Backup == s.OldDigest {
		cur = undoRename(cur, domain.OpUnpublish, s.Paths.Staged, s.Paths.Live, log, files)
		if cur.State != domain.StateReverting {
			cur = store(cur, log)
			return cur
		}
	}
	if s.OldDigest != "" && seen.Backup == s.OldDigest {
		cur = undoRename(cur, domain.OpUnbackup, s.Paths.Live, s.Paths.Backup, log, files)
		if cur.State != domain.StateReverting {
			cur = store(cur, log)
			return cur
		}
	}
	for n := 0; n < domain.MaxPins; n++ {
		i := s.Mirrors.N - 1 - n
		if i < 0 {
			break
		}
		if heads[i].OID == s.Pins[i].New {
			cur = restoreOne(cur, i, refs, log)
			if cur.State != domain.StateReverting {
				cur = store(cur, log)
				return cur
			}
		}
	}
	// Staging was the first effect of planning. Discard is idempotent, so
	// losing the rollback marker after it succeeds is safe.
	err := files.Discard(s.Paths.Staged)
	if err != nil {
		cur = store(policy.Land(s, domain.StateQuarantined, domain.CauseUndoFailed), log)
		return cur
	}
	err = log.Append(policy.NewRecord(s, domain.OpRollback, domain.ManifestIndex, domain.MarkAck))
	if err != nil {
		cur = store(policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed), log)
		return cur
	}
	cur = store(policy.Land(s, domain.StateRolledBack, s.Cause), log)
	return cur
}

// RenameBack takes the original arguments. Unlike Rename, an error leaves
// the location of the file uncertain until a fresh observation.
func undoRename(s domain.Session, op domain.Op, from, to string, log Log, files Files) domain.Session {
	err := log.Append(policy.NewRecord(s, op, domain.ManifestIndex, domain.MarkIntent))
	if err != nil {
		return policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed)
	}
	rerr := files.RenameBack(from, to)
	if rerr != nil {
		err = log.Append(policy.NewRecord(s, op, domain.ManifestIndex, domain.MarkUncertain))
		if err != nil {
			return policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed)
		}
		return policy.Land(s, domain.StateInDoubt, domain.CauseUndoFailed)
	}
	err = log.Append(policy.NewRecord(s, op, domain.ManifestIndex, domain.MarkAck))
	if err != nil {
		return policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed)
	}
	return s
}

func restoreOne(s domain.Session, i int, refs Refs, log Log) domain.Session {
	err := log.Append(policy.NewRecord(s, domain.OpRestore, i, domain.MarkIntent))
	if err != nil {
		return policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed)
	}
	out := refs.Restore(s.Pins[i])
	switch out {
	case domain.OutcomeDone:
		err = log.Append(policy.NewRecord(s, domain.OpRestore, i, domain.MarkAck))
		if err != nil {
			return policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed)
		}
		return s
	case domain.OutcomeRejected:
		err = log.Append(policy.NewRecord(s, domain.OpRestore, i, domain.MarkRefused))
		if err != nil {
			return policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed)
		}
		return policy.Land(s, domain.StateQuarantined, domain.CauseUndoFailed)
	case domain.OutcomeUnknown:
		err = log.Append(policy.NewRecord(s, domain.OpRestore, i, domain.MarkUncertain))
		if err != nil {
			return policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed)
		}
		return policy.Land(s, domain.StateInDoubt, domain.CauseUncertain)
	}
	return policy.Land(s, domain.StateQuarantined, domain.CauseUndoFailed)
}
