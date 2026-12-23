package policy

import "example.com/audiotune/internal/domain"

const (
	duckingDoNothing = 3
	soundSchemeNone  = ".None"
	minCPULowLatency = 50
	minCPUHiFi       = 25
)

// Score computes an audio-chain fidelity score in [0, 100] from a Windows snapshot.
func Score(s domain.SystemSnapshot) int {
	score := 100
	if s.MaxVirtualRateHz > 0 && s.PhysicalRateHz > 0 && s.MaxVirtualRateHz != s.PhysicalRateHz {
		score -= 22 // Double/asynchronous sample-rate resampling (e.g. 96kHz virtual -> 48kHz physical)
	}
	if s.PhysicalSysFxEnabled > 0 {
		score -= 15 // Active vendor/Windows APO enhancements on physical endpoint
	}
	if s.DuckingPreference != duckingDoNothing {
		score -= 10 // Communications ducking attenuates music during voice/mic triggers
	}
	if s.SoundScheme != soundSchemeNone {
		score -= 8 // System notification chimes mix into shared WASAPI stream & trigger limiter
	}
	if s.USBSuspendAC {
		score -= 15 // USB selective suspend risks DAC/audio pops and wake latency
	}
	if s.MinCPUACPercent < 20 {
		score -= 10 // Aggressive AC CPU downclocking increases DPC/ISR audio jitter
	}
	if score < 0 {
		return 0
	}
	return score
}

// BuildPlan derives a deterministic, safe, reversible tuning plan for the requested profile.
func BuildPlan(s domain.SystemSnapshot, profile domain.TargetProfile) domain.TunePlan {
	before := Score(s)
	drift := s.MaxVirtualRateHz > 0 && s.PhysicalRateHz > 0 && s.MaxVirtualRateHz != s.PhysicalRateHz
	hasSysFx := s.PhysicalSysFxEnabled > 0

	targetMinCPU := minCPUHiFi
	preamp := -1.5
	switch profile {
	case domain.ProfileBalancedHiFi:
		targetMinCPU = minCPUHiFi
		preamp = -1.5
	case domain.ProfileLowLatency:
		targetMinCPU = minCPULowLatency
		preamp = -1.0
	case domain.ProfileHeadphonePure:
		targetMinCPU = minCPUHiFi
		preamp = -2.0
	}

	needsAudio := s.DuckingPreference != duckingDoNothing || s.SoundScheme != soundSchemeNone
	needsPower := s.USBSuspendAC || s.MinCPUACPercent < targetMinCPU

	afterSnap := s
	if needsAudio {
		afterSnap.DuckingPreference = duckingDoNothing
		afterSnap.SoundScheme = soundSchemeNone
	}
	if needsPower && s.IsAdmin {
		afterSnap.USBSuspendAC = false
		afterSnap.MinCPUACPercent = targetMinCPU
	}
	after := Score(afterSnap)

	return domain.TunePlan{
		ScoreBefore:         before,
		ScoreAfter:          after,
		HasSampleRateDrift:  drift,
		HasPhysicalSysFx:    hasSysFx,
		NeedsAudioPatch:     needsAudio,
		NeedsPowerPatch:     needsPower,
		Audio: domain.AudioPatch{
			DuckingPreference: duckingDoNothing,
			SoundScheme:       soundSchemeNone,
		},
		Power: domain.PowerPatch{
			DisableUSBSuspendAC: true,
			MinCPUACPercent:     targetMinCPU,
		},
		RecommendedPreampDB: preamp,
		RequiresAdminForAll: !s.IsAdmin && (drift || hasSysFx || needsPower),
	}
}

// MarkAudited transitions a session from Idle to Audited with its snapshot and plan.
func MarkAudited(s domain.Session, snap domain.SystemSnapshot, plan domain.TunePlan) domain.Session {
	next := s
	next.State = domain.StateAudited
	next.Snapshot = snap
	next.Plan = plan
	return next
}

// MarkOptimized transitions a session to Optimized with the recorded backup identifier.
func MarkOptimized(s domain.Session, backupID string, verified domain.SystemSnapshot) domain.Session {
	next := s
	next.State = domain.StateOptimized
	next.BackupID = backupID
	next.Snapshot = verified
	return next
}

// MarkRolledBack transitions a session to RolledBack after restoring prior settings.
func MarkRolledBack(s domain.Session, restored domain.SystemSnapshot) domain.Session {
	next := s
	next.State = domain.StateRolledBack
	next.Snapshot = restored
	return next
}
