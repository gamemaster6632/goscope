package pinset

import (
	"example.com/pinset/internal/domain"
	"example.com/pinset/internal/policy"
)

// promoteBatch moves every pin, verifies all of them, and publishes the manifest. A refusal along
// the way reverts what was done; a missing answer stops everything until Recover settles it.
//
//goscope:transition Planned -> Applying, Verifying, Committed, Reverting, RolledBack, InDoubt, Quarantined
func promoteBatch(s domain.Session, refs Refs, log Log, files Files) (domain.Session, error) {
	if s.State != domain.StatePlanned {
		return s, ErrState
	}
	seen, err := files.Observe(s.Paths)
	if err != nil {
		return s, err
	}
	if seen.Live != s.OldDigest || seen.Staged != s.NewDigest || seen.Backup != "" {
		return s, ErrStale
	}
	cur := policy.Land(s, domain.StateApplying, domain.CauseNone)
	err = log.Save(cur)
	if err != nil {
		// Nothing has moved, whether or not the new state was stored.
		return s, err
	}
	for i := 0; i < domain.MaxPins; i++ {
		if i >= s.Mirrors.N || cur.State != domain.StateApplying {
			break
		}
		moved, aerr := advanceOne(cur, i, refs, log)
		if aerr != nil {
			return cur, aerr
		}
		cur = moved
	}
	if cur.State == domain.StateApplying {
		checked, verr := verifyBatch(cur, refs, log)
		if verr != nil {
			return cur, verr
		}
		cur = checked
	}
	if cur.State == domain.StateVerifying {
		published, perr := publishManifest(cur, log, files)
		if perr != nil {
			return cur, perr
		}
		cur = published
	}
	kept := store(cur, log)
	if kept.State != domain.StateReverting {
		return kept, nil
	}
	back, err := revertBatch(kept, refs, log, files)
	return back, err
}

// advanceOne moves pin i and journals the step before and after. The state stays Applying only if
// the move is certain and recorded.
//
//goscope:transition Applying -> Applying, Reverting, InDoubt
func advanceOne(s domain.Session, i int, refs Refs, log Log) (domain.Session, error) {
	if s.State != domain.StateApplying {
		return s, ErrState
	}
	err := log.Append(policy.NewRecord(s, domain.OpAdvance, i, domain.MarkIntent))
	if err != nil {
		return policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed), nil
	}
	out := refs.Advance(s.Pins[i])
	switch out {
	case domain.OutcomeDone:
		err = log.Append(policy.NewRecord(s, domain.OpAdvance, i, domain.MarkAck))
		if err != nil {
			return policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed), nil
		}
		return s, nil
	case domain.OutcomeRejected:
		err = log.Append(policy.NewRecord(s, domain.OpAdvance, i, domain.MarkRefused))
		if err != nil {
			return policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed), nil
		}
		return policy.Land(s, domain.StateReverting, domain.CauseRefused), nil
	case domain.OutcomeUnknown:
		err = log.Append(policy.NewRecord(s, domain.OpAdvance, i, domain.MarkUncertain))
		if err != nil {
			return policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed), nil
		}
		return policy.Land(s, domain.StateInDoubt, domain.CauseUncertain), nil
	}
	return s, ErrState
}

// verifyBatch reads every pin back. The state becomes Verifying only if all of them hold New.
//
//goscope:transition Applying -> Verifying, Reverting, RolledBack, InDoubt, Quarantined
func verifyBatch(s domain.Session, refs Refs, log Log) (domain.Session, error) {
	if s.State != domain.StateApplying {
		return s, ErrState
	}
	cur := store(policy.Land(s, domain.StateVerifying, domain.CauseNone), log)
	if cur.State != domain.StateVerifying {
		return cur, nil
	}
	heads, err := refs.Observe(cur.Mirrors)
	if err != nil {
		return policy.Land(cur, domain.StateInDoubt, domain.CauseUnreadable), nil
	}
	verdict := policy.Judge(cur, heads)
	if verdict != policy.VerdictAllNew {
		return policy.Settle(cur, verdict), nil
	}
	return cur, nil
}

// publishManifest swaps the manifest with two renames: live to backup, then staged to live. When the
// second one fails, the first stands until revertBatch takes it back.
//
//goscope:transition Verifying -> Committed, Reverting, InDoubt
func publishManifest(s domain.Session, log Log, files Files) (domain.Session, error) {
	if s.State != domain.StateVerifying {
		return s, ErrState
	}
	if s.OldDigest != "" {
		kept, err := renameStep(s, domain.OpBackup, s.Paths.Live, s.Paths.Backup, log, files)
		if err != nil {
			return s, err
		}
		if kept.State != domain.StateVerifying {
			return kept, nil
		}
	}
	live, err := renameStep(s, domain.OpPublish, s.Paths.Staged, s.Paths.Live, log, files)
	if err != nil {
		return s, err
	}
	if live.State != domain.StateVerifying {
		return live, nil
	}
	err = log.Append(policy.NewRecord(s, domain.OpCommit, domain.ManifestIndex, domain.MarkAck))
	if err != nil {
		return policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed), nil
	}
	return policy.Land(s, domain.StateCommitted, domain.CauseNone), nil
}

// renameStep is advanceOne for a manifest file.
//
//goscope:transition Verifying -> Verifying, Reverting, InDoubt
func renameStep(s domain.Session, op domain.Op, from, to string, log Log, files Files) (domain.Session, error) {
	if s.State != domain.StateVerifying {
		return s, ErrState
	}
	err := log.Append(policy.NewRecord(s, op, domain.ManifestIndex, domain.MarkIntent))
	if err != nil {
		return policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed), nil
	}
	rerr := files.Rename(from, to)
	if rerr != nil {
		err = log.Append(policy.NewRecord(s, op, domain.ManifestIndex, domain.MarkRefused))
		if err != nil {
			return policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed), nil
		}
		return policy.Land(s, domain.StateReverting, domain.CauseManifestFailed), nil
	}
	err = log.Append(policy.NewRecord(s, op, domain.ManifestIndex, domain.MarkAck))
	if err != nil {
		return policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed), nil
	}
	return s, nil
}

// store saves a session on entering a new state. If that fails the stored state may lag behind, so
// the session is in doubt and nothing further may be changed.
func store(s domain.Session, log Log) domain.Session {
	err := log.Save(s)
	if err != nil {
		return policy.Land(s, domain.StateInDoubt, domain.CauseLogFailed)
	}
	return s
}
