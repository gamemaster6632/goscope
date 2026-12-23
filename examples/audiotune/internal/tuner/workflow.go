package tuner

import (
	"errors"

	"example.com/audiotune/internal/domain"
	"example.com/audiotune/internal/dsp"
	"example.com/audiotune/internal/policy"
)

var (
	ErrWrongState        = errors.New("session is not in the expected state")
	ErrAlreadyOptimal    = errors.New("audio pipeline already satisfies safe user-space targets")
	ErrAudioRejected     = errors.New("audio settings update rejected by OS")
	ErrAudioUnknown      = errors.New("audio settings update outcome unknown; manual check required")
	ErrPowerRejected     = errors.New("power settings update rejected (elevation required)")
	ErrPowerUnknown      = errors.New("power settings update outcome unknown; manual check required")
	ErrNoBackup          = errors.New("no backup id recorded for rollback")
	ErrVerifyRegressed   = errors.New("post-apply verification detected score regression")
	ErrInvalidExportPath = errors.New("export destination path must not be empty")
	ErrInvalidSampleRate = errors.New("sample rate must be within [8000, 384000] Hz")
	ErrEQVerifyFailed    = errors.New("exported Equalizer APO config failed read-back integrity verification")
)

// Audit inspects this PC's Windows audio setup and produces a deterministic tuning plan.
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
	plan := policy.BuildPlan(snap, s.Profile)
	audited := policy.MarkAudited(s, snap, plan)
	return audited, nil
}

// Optimize backs up current settings, applies safe audio & power improvements, and rolls back on rejection or verification failure.
//goscope:effects Backup.Save, Backup.Delete, AudioSettings.Apply, AudioSettings.Restore, PowerSettings.Apply, PowerSettings.Restore, Verifier.Check
//goscope:errors ErrWrongState, ErrAlreadyOptimal, ErrAudioRejected, ErrAudioUnknown, ErrPowerRejected, ErrPowerUnknown, ErrVerifyRegressed, Backup.Save, Backup.Delete, AudioSettings.Restore, PowerSettings.Restore, Verifier.Check
//goscope:transition Audited -> Optimized
func Optimize(s domain.Session, backup Backup, audio AudioSettings, power PowerSettings, verifier Verifier) (domain.Session, error) {
	if s.State != domain.StateAudited {
		return s, ErrWrongState
	}
	if !s.Plan.NeedsAudioPatch && !s.Plan.NeedsPowerPatch {
		return s, ErrAlreadyOptimal
	}
	backupID, err := backup.Save(s.Snapshot)
	if err != nil {
		return s, err
	}

	if s.Plan.NeedsAudioPatch {
		audioOut := audio.Apply(s.Plan.Audio)
		switch audioOut {
		case domain.ApplyDone:
		case domain.ApplyRejected:
			delErr := backup.Delete(backupID)
			if delErr != nil {
				return s, delErr
			}
			return s, ErrAudioRejected
		case domain.ApplyUnknown:
			// Do NOT delete backup when AudioSettings.Apply outcome is unknown!
			return s, ErrAudioUnknown
		}
	}

	if s.Plan.NeedsPowerPatch && s.Snapshot.IsAdmin {
		powerOut := power.Apply(s.Plan.Power)
		switch powerOut {
		case domain.ApplyDone:
		case domain.ApplyRejected:
			if s.Plan.NeedsAudioPatch {
				restErr := audio.Restore(s.Snapshot)
				if restErr != nil {
					return s, restErr
				}
			}
			delErr := backup.Delete(backupID)
			if delErr != nil {
				return s, delErr
			}
			return s, ErrPowerRejected
		case domain.ApplyUnknown:
			// Keep audio & backup intact when PowerSettings.Apply outcome is unknown!
			return s, ErrPowerUnknown
		}
	}

	verified, verErr := verifier.Check()
	if verErr != nil {
		if s.Plan.NeedsPowerPatch && s.Snapshot.IsAdmin {
			pRestErr := power.Restore(s.Snapshot)
			if pRestErr != nil {
				return s, pRestErr
			}
		}
		if s.Plan.NeedsAudioPatch {
			aRestErr := audio.Restore(s.Snapshot)
			if aRestErr != nil {
				return s, aRestErr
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
		if s.Plan.NeedsPowerPatch && s.Snapshot.IsAdmin {
			pRestErr := power.Restore(s.Snapshot)
			if pRestErr != nil {
				return s, pRestErr
			}
		}
		if s.Plan.NeedsAudioPatch {
			aRestErr := audio.Restore(s.Snapshot)
			if aRestErr != nil {
				return s, aRestErr
			}
		}
		delErr := backup.Delete(backupID)
		if delErr != nil {
			return s, delErr
		}
		return s, ErrVerifyRegressed
	}

	done := policy.MarkOptimized(s, backupID, verified)
	return done, nil
}

// Rollback restores previously backed-up audio and power settings from a saved snapshot.
//goscope:effects Backup.Load, AudioSettings.Restore, PowerSettings.Restore, Verifier.Check
//goscope:errors ErrWrongState, ErrNoBackup, Backup.Load, AudioSettings.Restore, PowerSettings.Restore, Verifier.Check
//goscope:transition Optimized -> RolledBack
func Rollback(s domain.Session, backup Backup, audio AudioSettings, power PowerSettings, verifier Verifier) (domain.Session, error) {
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
	if snap.IsAdmin {
		pErr := power.Restore(snap)
		if pErr != nil {
			return s, pErr
		}
	}
	aErr := audio.Restore(snap)
	if aErr != nil {
		return s, aErr
	}
	restored, vErr := verifier.Check()
	if vErr != nil {
		return s, vErr
	}
	rolled := policy.MarkRolledBack(s, restored)
	return rolled, nil
}

// ExportEQProfile formats an Equalizer APO config for profile/sampleRateHz, writes it, verifies read-back integrity,
// and compensates with EQConfigStore.Delete if verification fails.
//goscope:effects EQConfigStore.Save, EQConfigStore.Verify, EQConfigStore.Delete
//goscope:errors ErrInvalidExportPath, ErrInvalidSampleRate, ErrEQVerifyFailed, EQConfigStore.Save, EQConfigStore.Verify, EQConfigStore.Delete
func ExportEQProfile(profile domain.TargetProfile, sampleRateHz int, path string, store EQConfigStore) (domain.EQExportResult, error) {
	empty := policy.NewEQExportResult("", profile, 0, 0, 0, 0)
	if path == "" {
		return empty, ErrInvalidExportPath
	}
	if sampleRateHz < 8000 || sampleRateHz > 384000 {
		return empty, ErrInvalidSampleRate
	}
	preset := dsp.PresetFor(profile)
	fs := float64(sampleRateHz)
	peakDB := dsp.CascadePeakGainDB(preset, fs)
	preampDB := dsp.RequiredPreampDB(preset, fs)
	content := policy.FormatEqualizerAPO(preset, sampleRateHz)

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
		return empty, ErrEQVerifyFailed
	}

	res := policy.NewEQExportResult(path, profile, sampleRateHz, preampDB, peakDB, len(content))
	return res, nil
}
