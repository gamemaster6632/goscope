package tuner

import (
	"errors"

	"example.com/tuner/internal/domain"
	"example.com/tuner/internal/policy"
)

var (
	ErrWrongState        = errors.New("wrong state")
	ErrAlreadyOptimal    = errors.New("already optimal")
	ErrPrimaryRejected   = errors.New("primary rejected")
	ErrPrimaryUnknown    = errors.New("primary unknown")
	ErrSecondaryRejected = errors.New("secondary rejected")
	ErrSecondaryUnknown  = errors.New("secondary unknown")
	ErrNoBackup          = errors.New("missing backup")
	ErrVerifyRegressed   = errors.New("verification regressed")
	ErrInvalidPath       = errors.New("empty path")
	ErrVerifyFailed      = errors.New("verify failed")
)

//goscope:effects Probe.Inspect
//goscope:errors ErrWrongState, Probe.Inspect
//goscope:transition Idle, RolledBack -> Audited
func Audit(s domain.Session, probe Probe) (domain.Session, error) {
	switch s.State {
	case domain.StateIdle, domain.StateRolledBack:
	case domain.StateAudited, domain.StateOptimized:
		return s, ErrWrongState
	}
	snap, err := probe.Inspect()
	if err != nil {
		return s, err
	}
	plan := policy.BuildPlan(snap)
	return policy.MarkAudited(s, snap, plan), nil
}

//goscope:effects Backup.Save, Backup.Delete, Primary.Apply, Primary.Restore, Secondary.Apply, Secondary.Restore, Verifier.Check
//goscope:errors ErrWrongState, ErrAlreadyOptimal, ErrPrimaryRejected, ErrPrimaryUnknown, ErrSecondaryRejected, ErrSecondaryUnknown, ErrVerifyRegressed, Backup.Save, Backup.Delete, Primary.Restore, Secondary.Restore, Verifier.Check
//goscope:transition Audited -> Optimized
func Optimize(s domain.Session, backup Backup, primary Primary, secondary Secondary, verifier Verifier) (domain.Session, error) {
	if s.State != domain.StateAudited {
		return s, ErrWrongState
	}
	if !s.Plan.NeedsPrimary && !s.Plan.NeedsSecondary {
		return s, ErrAlreadyOptimal
	}
	backupID, err := backup.Save(s.Snapshot)
	if err != nil {
		return s, err
	}

	if s.Plan.NeedsPrimary {
		out := primary.Apply(s.Plan.Primary)
		switch out {
		case domain.ApplyDone:
		case domain.ApplyRejected:
			delErr := backup.Delete(backupID)
			if delErr != nil {
				return s, delErr
			}
			return s, ErrPrimaryRejected
		case domain.ApplyUnknown:
			return s, ErrPrimaryUnknown
		}
	}

	if s.Plan.NeedsSecondary && s.Snapshot.Elevated {
		out := secondary.Apply(s.Plan.Secondary)
		switch out {
		case domain.ApplyDone:
		case domain.ApplyRejected:
			if s.Plan.NeedsPrimary {
				restErr := primary.Restore(s.Snapshot)
				if restErr != nil {
					return s, restErr
				}
			}
			delErr := backup.Delete(backupID)
			if delErr != nil {
				return s, delErr
			}
			return s, ErrSecondaryRejected
		case domain.ApplyUnknown:
			return s, ErrSecondaryUnknown
		}
	}

	verified, verErr := verifier.Check()
	if verErr != nil {
		if s.Plan.NeedsSecondary && s.Snapshot.Elevated {
			sRestErr := secondary.Restore(s.Snapshot)
			if sRestErr != nil {
				return s, sRestErr
			}
		}
		if s.Plan.NeedsPrimary {
			pRestErr := primary.Restore(s.Snapshot)
			if pRestErr != nil {
				return s, pRestErr
			}
		}
		delErr := backup.Delete(backupID)
		if delErr != nil {
			return s, delErr
		}
		return s, verErr
	}

	afterScore := policy.Score(verified)
	if afterScore < s.Plan.ScoreBefore {
		if s.Plan.NeedsSecondary && s.Snapshot.Elevated {
			sRestErr := secondary.Restore(s.Snapshot)
			if sRestErr != nil {
				return s, sRestErr
			}
		}
		if s.Plan.NeedsPrimary {
			pRestErr := primary.Restore(s.Snapshot)
			if pRestErr != nil {
				return s, pRestErr
			}
		}
		delErr := backup.Delete(backupID)
		if delErr != nil {
			return s, delErr
		}
		return s, ErrVerifyRegressed
	}

	return policy.MarkOptimized(s, backupID, verified), nil
}

//goscope:effects Backup.Load, Primary.Restore, Secondary.Restore, Verifier.Check
//goscope:errors ErrWrongState, ErrNoBackup, Backup.Load, Primary.Restore, Secondary.Restore, Verifier.Check
//goscope:transition Optimized -> RolledBack
func Rollback(s domain.Session, backup Backup, primary Primary, secondary Secondary, verifier Verifier) (domain.Session, error) {
	switch s.State {
	case domain.StateOptimized:
	case domain.StateIdle, domain.StateAudited, domain.StateRolledBack:
		return s, ErrWrongState
	}
	if s.BackupID == "" {
		return s, ErrNoBackup
	}
	snap, err := backup.Load(s.BackupID)
	if err != nil {
		return s, err
	}
	if snap.Elevated {
		sErr := secondary.Restore(snap)
		if sErr != nil {
			return s, sErr
		}
	}
	pErr := primary.Restore(snap)
	if pErr != nil {
		return s, pErr
	}
	restored, vErr := verifier.Check()
	if vErr != nil {
		return s, vErr
	}
	return policy.MarkRolledBack(s, restored), nil
}

//goscope:effects Store.Save, Store.Verify, Store.Delete
//goscope:errors ErrInvalidPath, ErrVerifyFailed, Store.Save, Store.Verify, Store.Delete
func ExportProfile(level int, path string, store Store) (domain.ExportResult, error) {
	empty := policy.NewExportResult("", 0)
	if path == "" {
		return empty, ErrInvalidPath
	}
	content := policy.FormatConfig(level)
	saveErr := store.Save(path, content)
	if saveErr != nil {
		return empty, saveErr
	}
	ok, verErr := store.Verify(path, content)
	if verErr != nil {
		delErr := store.Delete(path)
		if delErr != nil {
			return empty, delErr
		}
		return empty, verErr
	}
	if !ok {
		delErr := store.Delete(path)
		if delErr != nil {
			return empty, delErr
		}
		return empty, ErrVerifyFailed
	}
	return policy.NewExportResult(path, len(content)), nil
}
