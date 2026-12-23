package dsp

import (
	"math"

	"example.com/audiotune/internal/domain"
)

// PresetFor returns a gentle, non-fatiguing 3-band EQ contour with anti-CAudioLimiter headroom.
func PresetFor(profile domain.TargetProfile) domain.EQPreset {
	switch profile {
	case domain.ProfileBalancedHiFi:
		return domain.EQPreset{
			Name:       "Balanced HiFi (Anti-Limiter)",
			PreampDB:   -2.0,
			Band1:      domain.EQBand{FreqHz: 60, GainDB: 1.2, Q: 0.8},
			Band2:      domain.EQBand{FreqHz: 280, GainDB: -0.8, Q: 1.1},
			Band3:      domain.EQBand{FreqHz: 10000, GainDB: 0.9, Q: 0.7},
			TargetPeak: 0.975, // ~ -0.22 dBFS, safely below Windows CAudioLimiter (-0.14 dBFS)
		}
	case domain.ProfileLowLatency:
		return domain.EQPreset{
			Name:       "Transparent Headroom Only",
			PreampDB:   -1.0,
			Band1:      domain.EQBand{FreqHz: 80, GainDB: 0.0, Q: 0.707},
			Band2:      domain.EQBand{FreqHz: 1000, GainDB: 0.0, Q: 0.707},
			Band3:      domain.EQBand{FreqHz: 8000, GainDB: 0.0, Q: 0.707},
			TargetPeak: 0.975,
		}
	case domain.ProfileHeadphonePure:
		return domain.EQPreset{
			Name:       "Headphone Clarity Contour",
			PreampDB:   -2.5,
			Band1:      domain.EQBand{FreqHz: 55, GainDB: 1.8, Q: 0.75},
			Band2:      domain.EQBand{FreqHz: 320, GainDB: -1.2, Q: 1.2},
			Band3:      domain.EQBand{FreqHz: 12000, GainDB: 1.1, Q: 0.7},
			TargetPeak: 0.975,
		}
	}
	return domain.EQPreset{
		Name:       "Default Safe",
		PreampDB:   -1.5,
		Band1:      domain.EQBand{FreqHz: 60, GainDB: 0, Q: 0.707},
		Band2:      domain.EQBand{FreqHz: 1000, GainDB: 0, Q: 0.707},
		Band3:      domain.EQBand{FreqHz: 10000, GainDB: 0, Q: 0.707},
		TargetPeak: 0.975,
	}
}

// PeakingEQ computes RBJ Audio EQ Cookbook peaking filter coefficients.
func PeakingEQ(sampleRate float64, band domain.EQBand) domain.BiquadCoeffs {
	if sampleRate <= 0 || band.FreqHz <= 0 || band.FreqHz >= sampleRate*0.49 || band.Q <= 0 {
		return domain.BiquadCoeffs{B0: 1, B1: 0, B2: 0, A1: 0, A2: 0}
	}
	a := math.Pow(10.0, band.GainDB/40.0)
	w0 := 2.0 * math.Pi * band.FreqHz / sampleRate
	cosW0 := math.Cos(w0)
	sinW0 := math.Sin(w0)
	alpha := sinW0 / (2.0 * band.Q)

	b0 := 1.0 + alpha*a
	b1 := -2.0 * cosW0
	b2 := 1.0 - alpha*a
	a0 := 1.0 + alpha/a
	a1 := -2.0 * cosW0
	a2 := 1.0 - alpha/a

	return domain.BiquadCoeffs{
		B0: b0 / a0,
		B1: b1 / a0,
		B2: b2 / a0,
		A1: a1 / a0,
		A2: a2 / a0,
	}
}

// StepBiquad applies one sample through a Direct Form II Transposed biquad filter.
func StepBiquad(x float64, c domain.BiquadCoeffs, st domain.BiquadState) (float64, domain.BiquadState) {
	y := c.B0*x + st.Z1
	nextZ1 := c.B1*x - c.A1*y + st.Z2
	nextZ2 := c.B2*x - c.A2*y
	return y, domain.BiquadState{Z1: nextZ1, Z2: nextZ2}
}

// DBToLinear converts decibels to a linear amplitude factor.
func DBToLinear(db float64) float64 {
	return math.Pow(10.0, db/20.0)
}

// LinearToDBFS converts a peak linear amplitude to dBFS (clamped at -144 dBFS).
func LinearToDBFS(amp float64) float64 {
	if amp <= 1e-8 {
		return -144.0
	}
	return 20.0 * math.Log10(amp)
}

// SoftCeiling smoothly limits samples above ceiling (e.g. 0.975) so Windows CAudioLimiter never engages.
func SoftCeiling(x, ceiling float64) float64 {
	if ceiling <= 0 {
		return x
	}
	knee := ceiling * 0.92
	absX := math.Abs(x)
	if absX <= knee {
		return x
	}
	excess := absX - knee
	headroom := ceiling - knee
	compressed := knee + headroom*math.Tanh(excess/headroom)
	if x < 0 {
		return -compressed
	}
	return compressed
}

// TPDFStep advances a deterministic 64-bit LCG and returns triangular-PDF dither in [-lsb, +lsb].
func TPDFStep(seed uint64, lsb float64) (float64, uint64) {
	const mult = 6364136223846793005
	const inc = 1442695040888963407
	s1 := seed*mult + inc
	s2 := s1*mult + inc
	u1 := float64(s1>>11) * (1.0 / float64(uint64(1)<<53))
	u2 := float64(s2>>11) * (1.0 / float64(uint64(1)<<53))
	return (u1 - u2) * lsb, s2
}

// RequiredPreampDB computes the negative preamp (in dB) needed so the 3-band EQ never clips.
func RequiredPreampDB(p domain.EQPreset) float64 {
	maxBoost := 0.0
	if p.Band1.GainDB > 0 {
		maxBoost += p.Band1.GainDB
	}
	if p.Band2.GainDB > 0 {
		maxBoost += p.Band2.GainDB
	}
	if p.Band3.GainDB > 0 {
		maxBoost += p.Band3.GainDB
	}
	ceilingMargin := -LinearToDBFS(p.TargetPeak)
	needed := -(maxBoost + ceilingMargin)
	if needed < p.PreampDB {
		return needed
	}
	return p.PreampDB
}
