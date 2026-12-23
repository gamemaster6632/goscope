package dsp

import (
	"math"
	"math/cmplx"

	"example.com/audiotune/internal/domain"
)

const (
	// ButterworthQ is 1/sqrt(2), the maximally flat 2nd-order Butterworth Q factor.
	ButterworthQ = math.Sqrt2 / 2.0

	// TruePeakTaps is the per-phase tap count of the 4x polyphase windowed-sinc ISP detector (48 taps total).
	TruePeakTaps = 12

	// WindowsLimiterThresholdDBFS is the onset threshold of Windows shared-mode CAudioLimiter.
	WindowsLimiterThresholdDBFS = -0.14

	// DefaultTargetPeak is ~ -0.22 dBFS, leaving safe margin below Windows CAudioLimiter.
	DefaultTargetPeak = 0.975
)

// PresetFor returns a gentle, non-fatiguing subsonic-HPF + 3-band EQ contour with exact anti-CAudioLimiter headroom.
func PresetFor(profile domain.TargetProfile) domain.EQPreset {
	hpf := domain.EQBand{Type: domain.FilterHighPass, FreqHz: 20, GainDB: 0, Q: ButterworthQ}
	var p domain.EQPreset
	switch profile {
	case domain.ProfileBalancedHiFi:
		p = domain.EQPreset{
			Name:        "Balanced HiFi (Anti-Limiter)",
			PreampDB:    0,
			SubsonicHPF: hpf,
			Band1:       domain.EQBand{Type: domain.FilterLowShelf, FreqHz: 80, GainDB: 1.4, Q: ButterworthQ},
			Band2:       domain.EQBand{Type: domain.FilterPeaking, FreqHz: 280, GainDB: -0.9, Q: 1.1},
			Band3:       domain.EQBand{Type: domain.FilterHighShelf, FreqHz: 10000, GainDB: 1.0, Q: ButterworthQ},
			TargetPeak:  DefaultTargetPeak,
		}
	case domain.ProfileLowLatency:
		p = domain.EQPreset{
			Name:        "Transparent Headroom + Subsonic HPF",
			PreampDB:    0,
			SubsonicHPF: hpf,
			Band1:       domain.EQBand{Type: domain.FilterLowShelf, FreqHz: 80, GainDB: 0.0, Q: ButterworthQ},
			Band2:       domain.EQBand{Type: domain.FilterPeaking, FreqHz: 1000, GainDB: 0.0, Q: ButterworthQ},
			Band3:       domain.EQBand{Type: domain.FilterHighShelf, FreqHz: 8000, GainDB: 0.0, Q: ButterworthQ},
			TargetPeak:  DefaultTargetPeak,
		}
	case domain.ProfileHeadphonePure:
		p = domain.EQPreset{
			Name:        "Headphone Clarity Contour",
			PreampDB:    0,
			SubsonicHPF: hpf,
			Band1:       domain.EQBand{Type: domain.FilterLowShelf, FreqHz: 75, GainDB: 1.8, Q: ButterworthQ},
			Band2:       domain.EQBand{Type: domain.FilterPeaking, FreqHz: 320, GainDB: -1.2, Q: 1.2},
			Band3:       domain.EQBand{Type: domain.FilterHighShelf, FreqHz: 11000, GainDB: 1.1, Q: ButterworthQ},
			TargetPeak:  DefaultTargetPeak,
		}
	default:
		p = domain.EQPreset{
			Name:        "Default Safe",
			PreampDB:    0,
			SubsonicHPF: hpf,
			Band1:       domain.EQBand{Type: domain.FilterLowShelf, FreqHz: 80, GainDB: 0, Q: ButterworthQ},
			Band2:       domain.EQBand{Type: domain.FilterPeaking, FreqHz: 1000, GainDB: 0, Q: ButterworthQ},
			Band3:       domain.EQBand{Type: domain.FilterHighShelf, FreqHz: 10000, GainDB: 0, Q: ButterworthQ},
			TargetPeak:  DefaultTargetPeak,
		}
	}
	p.PreampDB = RequiredPreampDB(p, 48000)
	return p
}

func identityBiquad() domain.BiquadCoeffs {
	return domain.BiquadCoeffs{B0: 1, B1: 0, B2: 0, A1: 0, A2: 0}
}

func validBand(sampleRate float64, band domain.EQBand) bool {
	return sampleRate > 0 && band.FreqHz > 0 && band.FreqHz < sampleRate*0.495 && band.Q > 0
}

// DesignBand computes RBJ Audio EQ Cookbook coefficients for any supported FilterType.
func DesignBand(sampleRate float64, band domain.EQBand) domain.BiquadCoeffs {
	switch band.Type {
	case domain.FilterPeaking:
		return PeakingEQ(sampleRate, band)
	case domain.FilterLowShelf:
		return LowShelfEQ(sampleRate, band)
	case domain.FilterHighShelf:
		return HighShelfEQ(sampleRate, band)
	case domain.FilterHighPass:
		return HighPassEQ(sampleRate, band)
	}
	return identityBiquad()
}

// PeakingEQ computes RBJ Audio EQ Cookbook peaking filter coefficients via Bilinear Transform.
func PeakingEQ(sampleRate float64, band domain.EQBand) domain.BiquadCoeffs {
	if !validBand(sampleRate, band) {
		return identityBiquad()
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

// LowShelfEQ computes RBJ Audio EQ Cookbook low-shelf (LSC) biquad coefficients via Bilinear Transform.
func LowShelfEQ(sampleRate float64, band domain.EQBand) domain.BiquadCoeffs {
	if !validBand(sampleRate, band) {
		return identityBiquad()
	}
	a := math.Pow(10.0, band.GainDB/40.0)
	w0 := 2.0 * math.Pi * band.FreqHz / sampleRate
	cosW0 := math.Cos(w0)
	sinW0 := math.Sin(w0)
	alpha := sinW0 / (2.0 * band.Q)
	twoSqrtAAlpha := 2.0 * math.Sqrt(a) * alpha

	b0 := a * ((a + 1.0) - (a-1.0)*cosW0 + twoSqrtAAlpha)
	b1 := 2.0 * a * ((a - 1.0) - (a+1.0)*cosW0)
	b2 := a * ((a + 1.0) - (a-1.0)*cosW0 - twoSqrtAAlpha)
	a0 := (a + 1.0) + (a-1.0)*cosW0 + twoSqrtAAlpha
	a1 := -2.0 * ((a - 1.0) + (a+1.0)*cosW0)
	a2 := (a + 1.0) + (a-1.0)*cosW0 - twoSqrtAAlpha

	return domain.BiquadCoeffs{
		B0: b0 / a0,
		B1: b1 / a0,
		B2: b2 / a0,
		A1: a1 / a0,
		A2: a2 / a0,
	}
}

// HighShelfEQ computes RBJ Audio EQ Cookbook high-shelf (HSC) biquad coefficients via Bilinear Transform.
func HighShelfEQ(sampleRate float64, band domain.EQBand) domain.BiquadCoeffs {
	if !validBand(sampleRate, band) {
		return identityBiquad()
	}
	a := math.Pow(10.0, band.GainDB/40.0)
	w0 := 2.0 * math.Pi * band.FreqHz / sampleRate
	cosW0 := math.Cos(w0)
	sinW0 := math.Sin(w0)
	alpha := sinW0 / (2.0 * band.Q)
	twoSqrtAAlpha := 2.0 * math.Sqrt(a) * alpha

	b0 := a * ((a + 1.0) + (a-1.0)*cosW0 + twoSqrtAAlpha)
	b1 := -2.0 * a * ((a - 1.0) + (a+1.0)*cosW0)
	b2 := a * ((a + 1.0) + (a-1.0)*cosW0 - twoSqrtAAlpha)
	a0 := (a + 1.0) - (a-1.0)*cosW0 + twoSqrtAAlpha
	a1 := 2.0 * ((a - 1.0) - (a+1.0)*cosW0)
	a2 := (a + 1.0) - (a-1.0)*cosW0 - twoSqrtAAlpha

	return domain.BiquadCoeffs{
		B0: b0 / a0,
		B1: b1 / a0,
		B2: b2 / a0,
		A1: a1 / a0,
		A2: a2 / a0,
	}
}

// HighPassEQ computes RBJ Audio EQ Cookbook 2nd-order high-pass coefficients via Bilinear Transform.
func HighPassEQ(sampleRate float64, band domain.EQBand) domain.BiquadCoeffs {
	if !validBand(sampleRate, band) {
		return identityBiquad()
	}
	w0 := 2.0 * math.Pi * band.FreqHz / sampleRate
	cosW0 := math.Cos(w0)
	sinW0 := math.Sin(w0)
	alpha := sinW0 / (2.0 * band.Q)

	b0 := (1.0 + cosW0) * 0.5
	b1 := -(1.0 + cosW0)
	b2 := (1.0 + cosW0) * 0.5
	a0 := 1.0 + alpha
	a1 := -2.0 * cosW0
	a2 := 1.0 - alpha

	return domain.BiquadCoeffs{
		B0: b0 / a0,
		B1: b1 / a0,
		B2: b2 / a0,
		A1: a1 / a0,
		A2: a2 / a0,
	}
}

// ButterworthHighPass computes a 2nd-order maximally flat Butterworth high-pass filter (e.g. 20 Hz subsonic removal).
func ButterworthHighPass(sampleRate, cutoffHz float64) domain.BiquadCoeffs {
	return HighPassEQ(sampleRate, domain.EQBand{
		Type:   domain.FilterHighPass,
		FreqHz: cutoffHz,
		GainDB: 0,
		Q:      ButterworthQ,
	})
}

// IsBiquadStable verifies all poles of 1 + A1*z^-1 + A2*z^-2 lie strictly inside the unit circle (Jury criterion).
func IsBiquadStable(c domain.BiquadCoeffs) bool {
	if math.IsNaN(c.B0) || math.IsNaN(c.B1) || math.IsNaN(c.B2) || math.IsNaN(c.A1) || math.IsNaN(c.A2) {
		return false
	}
	if math.IsInf(c.B0, 0) || math.IsInf(c.B1, 0) || math.IsInf(c.B2, 0) || math.IsInf(c.A1, 0) || math.IsInf(c.A2, 0) {
		return false
	}
	return math.Abs(c.A2) < 1.0 && (1.0+c.A1+c.A2) > 0.0 && (1.0-c.A1+c.A2) > 0.0
}

// StepBiquad applies one sample through a Direct Form II Transposed biquad filter.
func StepBiquad(x float64, c domain.BiquadCoeffs, st domain.BiquadState) (float64, domain.BiquadState) {
	y := c.B0*x + st.Z1
	nextZ1 := c.B1*x - c.A1*y + st.Z2
	nextZ2 := c.B2*x - c.A2*y
	return y, domain.BiquadState{Z1: nextZ1, Z2: nextZ2}
}

// EvalBiquadComplex evaluates the analytic complex transfer function H(e^{jw}) = (re, im) at freqHz.
func EvalBiquadComplex(c domain.BiquadCoeffs, sampleRate, freqHz float64) (float64, float64) {
	if sampleRate <= 0 {
		return 1.0, 0.0
	}
	w := 2.0 * math.Pi * freqHz / sampleRate
	cos1 := math.Cos(w)
	sin1 := math.Sin(w)
	cos2 := math.Cos(2.0 * w)
	sin2 := math.Sin(2.0 * w)

	numRe := c.B0 + c.B1*cos1 + c.B2*cos2
	numIm := -c.B1*sin1 - c.B2*sin2
	denRe := 1.0 + c.A1*cos1 + c.A2*cos2
	denIm := -c.A1*sin1 - c.A2*sin2

	denMagSq := denRe*denRe + denIm*denIm
	if denMagSq <= 1e-30 {
		return 0.0, 0.0
	}
	re := (numRe*denRe + numIm*denIm) / denMagSq
	im := (numIm*denRe - numRe*denIm) / denMagSq
	return re, im
}

// EvalBiquad evaluates a single biquad's linear magnitude |H(e^{jw})| and phase (radians) at freqHz.
func EvalBiquad(c domain.BiquadCoeffs, sampleRate, freqHz float64) (float64, float64) {
	re, im := EvalBiquadComplex(c, sampleRate, freqHz)
	h := complex(re, im)
	return cmplx.Abs(h), cmplx.Phase(h)
}

func mulComplex(aRe, aIm, bRe, bIm float64) (float64, float64) {
	return aRe*bRe - aIm*bIm, aRe*bIm + aIm*bRe
}

// EvalPresetCascade evaluates the exact cascaded transfer function (SubsonicHPF + Band1..3, excluding preamp) at freqHz.
func EvalPresetCascade(p domain.EQPreset, sampleRate, freqHz float64) domain.FreqResponse {
	cHP := DesignBand(sampleRate, p.SubsonicHPF)
	c1 := DesignBand(sampleRate, p.Band1)
	c2 := DesignBand(sampleRate, p.Band2)
	c3 := DesignBand(sampleRate, p.Band3)

	re, im := EvalBiquadComplex(cHP, sampleRate, freqHz)
	r1, i1 := EvalBiquadComplex(c1, sampleRate, freqHz)
	re, im = mulComplex(re, im, r1, i1)
	r2, i2 := EvalBiquadComplex(c2, sampleRate, freqHz)
	re, im = mulComplex(re, im, r2, i2)
	r3, i3 := EvalBiquadComplex(c3, sampleRate, freqHz)
	re, im = mulComplex(re, im, r3, i3)

	return domain.FreqResponse{
		FreqHz:   freqHz,
		MagDB:    LinearToDBFS(math.Hypot(re, im)),
		PhaseRad: math.Atan2(im, re),
	}
}

// CascadePeakGainDB sweeps [20 Hz, min(20 kHz, 0.49*fs)] over 512 log-spaced frequencies plus band centers
// to compute the exact maximum cascade gain max_f |H(e^{jw})|_dB.
func CascadePeakGainDB(p domain.EQPreset, sampleRate float64) float64 {
	if sampleRate <= 0 {
		return 0
	}
	cHP := DesignBand(sampleRate, p.SubsonicHPF)
	c1 := DesignBand(sampleRate, p.Band1)
	c2 := DesignBand(sampleRate, p.Band2)
	c3 := DesignBand(sampleRate, p.Band3)

	fMin := 20.0
	fMax := 20000.0
	nyqLimit := sampleRate * 0.49
	if fMax > nyqLimit {
		fMax = nyqLimit
	}
	if fMin >= fMax {
		fMin = fMax * 0.1
	}

	evalMagDB := func(f float64) float64 {
		re, im := EvalBiquadComplex(cHP, sampleRate, f)
		r1, i1 := EvalBiquadComplex(c1, sampleRate, f)
		re, im = mulComplex(re, im, r1, i1)
		r2, i2 := EvalBiquadComplex(c2, sampleRate, f)
		re, im = mulComplex(re, im, r2, i2)
		r3, i3 := EvalBiquadComplex(c3, sampleRate, f)
		re, im = mulComplex(re, im, r3, i3)
		return LinearToDBFS(math.Hypot(re, im))
	}

	const steps = 512
	logRatio := math.Log(fMax / fMin)
	maxDB := -144.0
	for i := range steps {
		frac := float64(i) / float64(steps-1)
		f := fMin * math.Exp(frac*logRatio)
		g := evalMagDB(f)
		if g > maxDB {
			maxDB = g
		}
	}

	// Also probe exact band center frequencies so narrow high-Q peaks are never missed.
	centers := [4]float64{p.SubsonicHPF.FreqHz, p.Band1.FreqHz, p.Band2.FreqHz, p.Band3.FreqHz}
	for _, f := range centers {
		if f >= fMin && f <= fMax {
			g := evalMagDB(f)
			if g > maxDB {
				maxDB = g
			}
		}
	}
	return maxDB
}

// RequiredPreampDB computes the exact negative preamp (in dB) from the cascaded frequency-domain peak gain
// so steady-state response never exceeds TargetPeak (~ -0.22 dBFS, below Windows CAudioLimiter's -0.14 dBFS).
func RequiredPreampDB(p domain.EQPreset, sampleRate float64) float64 {
	peakGain := CascadePeakGainDB(p, sampleRate)
	if peakGain < 0 {
		peakGain = 0
	}
	target := p.TargetPeak
	if target <= 0 || target > 1.0 {
		target = DefaultTargetPeak
	}
	ceilingMargin := -LinearToDBFS(target)
	return -(peakGain + ceilingMargin)
}

// KWeightingCoeffs computes the two-stage ITU-R BS.1770-4 K-weighting biquad pair at an arbitrary sample rate.
func KWeightingCoeffs(sampleRate float64) domain.KWeightCoeffs {
	if sampleRate <= 4000 {
		return domain.KWeightCoeffs{
			PreFilter: identityBiquad(),
			RLBFilter: identityBiquad(),
		}
	}
	// Stage 1: Acoustic head pre-filter high-shelf (ITU-R BS.1770-4 analog prototype).
	const (
		f0Pre = 1681.974450955533
		gPre  = 3.999843853973347
		qPre  = 0.7071752369554196
	)
	k1 := math.Tan(math.Pi * f0Pre / sampleRate)
	vh := math.Pow(10.0, gPre/20.0)
	vb := math.Pow(vh, 0.4996667741545416)
	a0Pre := 1.0 + k1/qPre + k1*k1
	pre := domain.BiquadCoeffs{
		B0: (vh + vb*k1/qPre + k1*k1) / a0Pre,
		B1: 2.0 * (k1*k1 - vh) / a0Pre,
		B2: (vh - vb*k1/qPre + k1*k1) / a0Pre,
		A1: 2.0 * (k1*k1 - 1.0) / a0Pre,
		A2: (1.0 - k1/qPre + k1*k1) / a0Pre,
	}

	// Stage 2: Revised Low-frequency B-weighting (RLB) 2nd-order high-pass filter.
	const (
		f0RLB = 38.13547087602444
		qRLB  = 0.5003270373238773
	)
	k2 := math.Tan(math.Pi * f0RLB / sampleRate)
	a0RLB := 1.0 + k2/qRLB + k2*k2
	// BS.1770 Table 2 fixes the numerator at (1, -2, 1).
	rlb := domain.BiquadCoeffs{
		B0: 1,
		B1: -2,
		B2: 1,
		A1: 2.0 * (k2*k2 - 1.0) / a0RLB,
		A2: (1.0 - k2/qRLB + k2*k2) / a0RLB,
	}

	return domain.KWeightCoeffs{
		PreFilter: pre,
		RLBFilter: rlb,
	}
}

// StepKWeight advances one sample through the two-stage ITU-R BS.1770-4 K-weighting cascade.
func StepKWeight(x float64, c domain.KWeightCoeffs, st domain.KWeightState) (float64, domain.KWeightState) {
	y1, nextPre := StepBiquad(x, c.PreFilter, st.Pre)
	y2, nextRLB := StepBiquad(y1, c.RLBFilter, st.RLB)
	return y2, domain.KWeightState{Pre: nextPre, RLB: nextRLB}
}

// MeanSquareToLUFS converts summed channel K-weighted mean-square energy to ITU-R BS.1770-4 LUFS.
func MeanSquareToLUFS(sumMeanSquare float64) float64 {
	if sumMeanSquare <= 1e-16 {
		return -144.0
	}
	return -0.691 + 10.0*math.Log10(sumMeanSquare)
}

// besselI0 computes the zero-order modified Bessel function of the first kind I0(x) via power series.
func besselI0(x float64) float64 {
	half := x * 0.5
	halfSq := half * half
	sum := 1.0
	term := 1.0
	for k := 1; k <= 20; k++ {
		kf := float64(k)
		term *= halfSq / (kf * kf)
		sum += term
		if term < 1e-15*sum {
			break
		}
	}
	return sum
}

// TruePeakKernel4x builds a pure, slice-free 4-phase, 12-tap Kaiser-windowed sinc polyphase kernel (48 taps total)
// for ITU-R BS.1770-style 4x oversampled inter-sample true-peak detection.
func TruePeakKernel4x() [4][TruePeakTaps]float64 {
	const (
		beta  = 5.0
		halfW = float64(TruePeakTaps) / 2.0
	)
	invI0Beta := 1.0 / besselI0(beta)
	var kTable [4][TruePeakTaps]float64
	// Phase 0 samples the exact discrete center sample at index 5.
	kTable[0][5] = 1.0

	for p := 1; p < 4; p++ {
		mu := float64(p) * 0.25
		sum := 0.0
		for tap := range TruePeakTaps {
			m := float64(tap - 5)
			t := mu - m
			var sinc float64
			if math.Abs(t) < 1e-12 {
				sinc = 1.0
			} else {
				pt := math.Pi * t
				sinc = math.Sin(pt) / pt
			}
			r := t / halfW
			w := 0.0
			if r*r < 1.0 {
				w = besselI0(beta*math.Sqrt(1.0-r*r)) * invI0Beta
			}
			coeff := sinc * w
			kTable[p][tap] = coeff
			sum += coeff
		}
		if sum != 0 {
			for tap := range TruePeakTaps {
				kTable[p][tap] /= sum
			}
		}
	}
	return kTable
}

// ShiftTruePeakWindow shifts a fixed-size 12-sample sliding window left by one sample and inserts sample at the tail.
func ShiftTruePeakWindow(win [TruePeakTaps]float64, sample float64) [TruePeakTaps]float64 {
	var next [TruePeakTaps]float64
	for i := range TruePeakTaps - 1 {
		next[i] = win[i+1]
	}
	next[TruePeakTaps-1] = sample
	return next
}

// TruePeakStep4x evaluates all 4 polyphase sub-samples for a 12-tap window and returns the peak linear amplitude.
func TruePeakStep4x(win [TruePeakTaps]float64, kernel [4][TruePeakTaps]float64) float64 {
	peak := math.Abs(win[5])
	for p := 1; p < 4; p++ {
		acc := 0.0
		for tap := range TruePeakTaps {
			acc += win[tap] * kernel[p][tap]
		}
		a := math.Abs(acc)
		if a > peak {
			peak = a
		}
	}
	return peak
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

// TPDFStep advances a deterministic 64-bit LCG and returns white triangular-PDF dither in [-lsb, +lsb].
func TPDFStep(seed uint64, lsb float64) (float64, uint64) {
	const mult = 6364136223846793005
	const inc = 1442695040888963407
	s1 := seed*mult + inc
	s2 := s1*mult + inc
	u1 := float64(s1>>11) * (1.0 / float64(uint64(1)<<53))
	u2 := float64(s2>>11) * (1.0 / float64(uint64(1)<<53))
	return (u1 - u2) * lsb, s2
}

// NewHPDFState initializes a deterministic high-pass TPDF dither generator with one pre-warmed uniform draw.
func NewHPDFState(seed uint64) domain.HPDFState {
	const mult = 6364136223846793005
	const inc = 1442695040888963407
	s1 := seed*mult + inc
	u0 := float64(s1>>11) * (1.0 / float64(uint64(1)<<53))
	return domain.HPDFState{Seed: s1, Prev: u0}
}

// HighPassTPDFStep computes first-order high-pass triangular-PDF noise-shaped dither d[n] = (u[n] - u[n-1]) * lsb.
// Its PSD is 4*sin^2(w/2), shifting quantization dither energy away from 1-5 kHz ear sensitivity toward Nyquist.
func HighPassTPDFStep(st domain.HPDFState, lsb float64) (float64, domain.HPDFState) {
	const mult = 6364136223846793005
	const inc = 1442695040888963407
	nextSeed := st.Seed*mult + inc
	u := float64(nextSeed>>11) * (1.0 / float64(uint64(1)<<53))
	return (u - st.Prev) * lsb, domain.HPDFState{Seed: nextSeed, Prev: u}
}
