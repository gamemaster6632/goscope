package policy

import (
	"fmt"
	"math"
	"strings"

	"example.com/audiotune/internal/domain"
	"example.com/audiotune/internal/dsp"
)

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
	switch profile {
	case domain.ProfileBalancedHiFi:
		targetMinCPU = minCPUHiFi
	case domain.ProfileLowLatency:
		targetMinCPU = minCPULowLatency
	case domain.ProfileHeadphonePure:
		targetMinCPU = minCPUHiFi
	}
	refRate := 48000.0
	if s.PhysicalRateHz > 0 {
		refRate = float64(s.PhysicalRateHz)
	}
	preamp := dsp.RequiredPreampDB(dsp.PresetFor(profile), refRate)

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
		ScoreBefore:        before,
		ScoreAfter:         after,
		HasSampleRateDrift: drift,
		HasPhysicalSysFx:   hasSysFx,
		NeedsAudioPatch:    needsAudio,
		NeedsPowerPatch:    needsPower,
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

// NewEQExportResult builds a verified EQExportResult value.
func NewEQExportResult(path string, profile domain.TargetProfile, sampleRateHz int, preampDB, peakDB float64, byteCount int) domain.EQExportResult {
	return domain.EQExportResult{
		Path:          path,
		Profile:       profile,
		SampleRateHz:  sampleRateHz,
		PreampDB:      preampDB,
		CascadePeakDB: peakDB,
		ByteCount:     byteCount,
	}
}

func formatAPOBand(band domain.EQBand) string {
	if band.FreqHz <= 0 || band.Q <= 0 {
		return ""
	}
	switch band.Type {
	case domain.FilterHighPass:
		return fmt.Sprintf("Filter: ON HP Fc %.1f Hz Q %.3f\n", band.FreqHz, band.Q)
	case domain.FilterLowShelf:
		return fmt.Sprintf("Filter: ON LSC Fc %.1f Hz Gain %.2f dB Q %.3f\n", band.FreqHz, band.GainDB, band.Q)
	case domain.FilterPeaking:
		return fmt.Sprintf("Filter: ON PK Fc %.1f Hz Gain %.2f dB Q %.3f\n", band.FreqHz, band.GainDB, band.Q)
	case domain.FilterHighShelf:
		return fmt.Sprintf("Filter: ON HSC Fc %.1f Hz Gain %.2f dB Q %.3f\n", band.FreqHz, band.GainDB, band.Q)
	}
	return ""
}

// FormatEqualizerAPO formats an Equalizer APO / Peace compatible config.txt from a verified EQPreset
// using the exact frequency-domain peak-gain preamp at sampleRateHz.
func FormatEqualizerAPO(preset domain.EQPreset, sampleRateHz int) string {
	fs := float64(sampleRateHz)
	if fs <= 0 {
		fs = 48000.0
		sampleRateHz = 48000
	}
	peakDB := dsp.CascadePeakGainDB(preset, fs)
	preampDB := dsp.RequiredPreampDB(preset, fs)
	ceilingDB := dsp.LinearToDBFS(preset.TargetPeak)

	var b strings.Builder
	b.WriteString("# Equalizer APO / Peace configuration generated by audiotune\n")
	fmt.Fprintf(&b, "# Preset: %s\n", preset.Name)
	fmt.Fprintf(&b, "# SampleRate: %d Hz | CascadePeak: %+.2f dB | TargetCeiling: %.2f dBFS\n", sampleRateHz, peakDB, ceilingDB)
	fmt.Fprintf(&b, "Preamp: %.2f dB\n", preampDB)

	bands := [4]domain.EQBand{preset.SubsonicHPF, preset.Band1, preset.Band2, preset.Band3}
	for _, band := range bands {
		line := formatAPOBand(band)
		if line != "" {
			b.WriteString(line)
		}
	}
	return b.String()
}

var isoFreqs = [10]float64{31.5, 63, 125, 250, 500, 1000, 2000, 4000, 8000, 16000}

// bodeBar marks the net gain with '*' and 0 dB with '|'.
func bodeBar(db float64) string {
	const width = 20
	const span = 6.0
	pos := min(width, max(0, int(math.Round((db+span)*width/(2*span)))))
	var b strings.Builder
	for i := range width + 1 {
		switch i {
		case pos:
			b.WriteByte('*')
		case width / 2:
			b.WriteByte('|')
		default:
			b.WriteByte('-')
		}
	}
	return b.String()
}

// FormatBodeTable formats an analytic Bode frequency-response table over the standard 10-band ISO center frequencies.
func FormatBodeTable(preset domain.EQPreset, sampleRateHz int) string {
	fs := float64(sampleRateHz)
	if fs <= 0 {
		fs = 48000.0
		sampleRateHz = 48000
	}
	peakDB := dsp.CascadePeakGainDB(preset, fs)
	preampDB := dsp.RequiredPreampDB(preset, fs)
	ceilingDB := dsp.LinearToDBFS(preset.TargetPeak)

	var b strings.Builder
	fmt.Fprintf(&b, "BODE RESPONSE: %s @ %d Hz\n", preset.Name, sampleRateHz)
	fmt.Fprintf(&b, "Cascade Peak Gain: %+.2f dB | Exact Preamp: %.2f dB | Target Ceiling: %.2f dBFS (CAudioLimiter: %.2f dBFS)\n",
		peakDB, preampDB, ceilingDB, dsp.WindowsLimiterThresholdDBFS)
	b.WriteString("  Freq (Hz) | Cascade (dB) |   Net (dB) | Phase (deg) | Response (-6..+6 dB)\n")
	b.WriteString("------------+--------------+------------+-------------+----------------------\n")
	for _, f := range isoFreqs {
		resp := dsp.EvalPresetCascade(preset, fs, f)
		netDB := resp.MagDB + preampDB
		phaseDeg := resp.PhaseRad * 180.0 / math.Pi
		fmt.Fprintf(&b, " %9.1f  |    %+8.2f  |  %+8.2f  |   %+8.1f  | %s\n", f, resp.MagDB, netDB, phaseDeg, bodeBar(netDB))
	}
	return b.String()
}
