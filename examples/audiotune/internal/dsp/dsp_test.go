package dsp_test

import (
	"math"
	"testing"

	"example.com/audiotune/internal/domain"
	"example.com/audiotune/internal/dsp"
)

func TestBiquadStabilityAcrossSampleRates(t *testing.T) {
	rates := []float64{44100, 48000, 96000}
	bands := []domain.EQBand{
		{Type: domain.FilterHighPass, FreqHz: 20, GainDB: 0, Q: dsp.ButterworthQ},
		{Type: domain.FilterHighPass, FreqHz: 80, GainDB: 0, Q: 1.2},
		{Type: domain.FilterLowShelf, FreqHz: 80, GainDB: 6.0, Q: dsp.ButterworthQ},
		{Type: domain.FilterLowShelf, FreqHz: 120, GainDB: -6.0, Q: 0.9},
		{Type: domain.FilterPeaking, FreqHz: 280, GainDB: -4.5, Q: 2.5},
		{Type: domain.FilterPeaking, FreqHz: 3500, GainDB: 5.0, Q: 4.0},
		{Type: domain.FilterHighShelf, FreqHz: 10000, GainDB: 4.0, Q: dsp.ButterworthQ},
		{Type: domain.FilterHighShelf, FreqHz: 8000, GainDB: -5.0, Q: 0.8},
	}
	for _, fs := range rates {
		for _, b := range bands {
			c := dsp.DesignBand(fs, b)
			if !dsp.IsBiquadStable(c) {
				t.Fatalf("fs=%.0f band=%+v produced unstable biquad %+v", fs, b, c)
			}
			// Impulse response energy must decay cleanly.
			var st domain.BiquadState
			var lastAbs float64
			for i := range 8192 {
				x := 0.0
				if i == 0 {
					x = 1.0
				}
				var y float64
				y, st = dsp.StepBiquad(x, c, st)
				if math.IsNaN(y) || math.IsInf(y, 0) {
					t.Fatalf("fs=%.0f band=%+v diverged at sample %d", fs, b, i)
				}
				lastAbs = math.Abs(y)
			}
			if lastAbs > 1e-3 {
				t.Fatalf("fs=%.0f band=%+v impulse did not decay: tail=%g", fs, b, lastAbs)
			}
		}

		// K-weighting filters must also be strictly stable across all sample rates.
		kw := dsp.KWeightingCoeffs(fs)
		if !dsp.IsBiquadStable(kw.PreFilter) {
			t.Fatalf("fs=%.0f K-weighting PreFilter unstable: %+v", fs, kw.PreFilter)
		}
		if !dsp.IsBiquadStable(kw.RLBFilter) {
			t.Fatalf("fs=%.0f K-weighting RLBFilter unstable: %+v", fs, kw.RLBFilter)
		}
	}
}

func TestAnalyticTransferFunctionTopologies(t *testing.T) {
	rates := []float64{44100, 48000, 96000}
	for _, fs := range rates {
		// 1. Peaking EQ: |H(Fc)| == GainDB within 0.05 dB; DC and near-Nyquist == 0 dB.
		for _, gain := range []float64{-4.5, 0.0, 3.2, 6.0} {
			band := domain.EQBand{Type: domain.FilterPeaking, FreqHz: 1000, GainDB: gain, Q: 1.4}
			c := dsp.PeakingEQ(fs, band)
			magFc, _ := dsp.EvalBiquad(c, fs, 1000)
			if diff := math.Abs(dsp.LinearToDBFS(magFc) - gain); diff > 0.05 {
				t.Fatalf("fs=%.0f Peaking(%.1f dB) at Fc: got %.4f dB (diff %.4f)", fs, gain, dsp.LinearToDBFS(magFc), diff)
			}
			magDC, _ := dsp.EvalBiquad(c, fs, 0.1)
			if diff := math.Abs(dsp.LinearToDBFS(magDC)); diff > 0.05 {
				t.Fatalf("fs=%.0f Peaking(%.1f dB) at DC: expected 0 dB, got %.4f dB", fs, gain, dsp.LinearToDBFS(magDC))
			}
			magNyq, _ := dsp.EvalBiquad(c, fs, fs*0.499)
			if diff := math.Abs(dsp.LinearToDBFS(magNyq)); diff > 0.05 {
				t.Fatalf("fs=%.0f Peaking(%.1f dB) at Nyquist: expected 0 dB, got %.4f dB", fs, gain, dsp.LinearToDBFS(magNyq))
			}
		}

		// 2. Low-Shelf: DC -> GainDB, Nyquist -> 0 dB, Fc -> GainDB/2.
		for _, gain := range []float64{-3.5, 4.0} {
			band := domain.EQBand{Type: domain.FilterLowShelf, FreqHz: 120, GainDB: gain, Q: dsp.ButterworthQ}
			c := dsp.LowShelfEQ(fs, band)
			magDC, _ := dsp.EvalBiquad(c, fs, 0.5)
			if diff := math.Abs(dsp.LinearToDBFS(magDC) - gain); diff > 0.05 {
				t.Fatalf("fs=%.0f LowShelf(%.1f dB) DC: got %.4f dB", fs, gain, dsp.LinearToDBFS(magDC))
			}
			magNyq, _ := dsp.EvalBiquad(c, fs, fs*0.499)
			if diff := math.Abs(dsp.LinearToDBFS(magNyq)); diff > 0.05 {
				t.Fatalf("fs=%.0f LowShelf(%.1f dB) Nyquist: got %.4f dB", fs, gain, dsp.LinearToDBFS(magNyq))
			}
			magFc, _ := dsp.EvalBiquad(c, fs, 120)
			if diff := math.Abs(dsp.LinearToDBFS(magFc) - gain*0.5); diff > 0.05 {
				t.Fatalf("fs=%.0f LowShelf(%.1f dB) Fc midpoint: got %.4f dB", fs, gain, dsp.LinearToDBFS(magFc))
			}
		}

		// 3. High-Shelf: DC -> 0 dB, Nyquist -> GainDB, Fc -> GainDB/2.
		for _, gain := range []float64{-3.0, 3.5} {
			band := domain.EQBand{Type: domain.FilterHighShelf, FreqHz: 4000, GainDB: gain, Q: dsp.ButterworthQ}
			c := dsp.HighShelfEQ(fs, band)
			magDC, _ := dsp.EvalBiquad(c, fs, 1.0)
			if diff := math.Abs(dsp.LinearToDBFS(magDC)); diff > 0.05 {
				t.Fatalf("fs=%.0f HighShelf(%.1f dB) DC: got %.4f dB", fs, gain, dsp.LinearToDBFS(magDC))
			}
			magNyq, _ := dsp.EvalBiquad(c, fs, fs*0.4999)
			if diff := math.Abs(dsp.LinearToDBFS(magNyq) - gain); diff > 0.05 {
				t.Fatalf("fs=%.0f HighShelf(%.1f dB) Nyquist: got %.4f dB", fs, gain, dsp.LinearToDBFS(magNyq))
			}
			magFc, _ := dsp.EvalBiquad(c, fs, 4000)
			if diff := math.Abs(dsp.LinearToDBFS(magFc) - gain*0.5); diff > 0.05 {
				t.Fatalf("fs=%.0f HighShelf(%.1f dB) Fc midpoint: got %.4f dB", fs, gain, dsp.LinearToDBFS(magFc))
			}
		}

		// 4. 2nd-Order Butterworth High-Pass: DC -> deep attenuation, Fc -> -3.01 dB, Nyquist -> 0 dB.
		hpf := dsp.ButterworthHighPass(fs, 20.0)
		magDC, _ := dsp.EvalBiquad(hpf, fs, 0.0)
		if magDC > 1e-12 {
			t.Fatalf("fs=%.0f HPF DC magnitude expected ~0, got %g", fs, magDC)
		}
		magFc, _ := dsp.EvalBiquad(hpf, fs, 20.0)
		if diff := math.Abs(dsp.LinearToDBFS(magFc) - (-3.0103)); diff > 0.05 {
			t.Fatalf("fs=%.0f Butterworth HPF at Fc=20Hz: expected -3.01 dB, got %.4f dB", fs, dsp.LinearToDBFS(magFc))
		}
		magPass, _ := dsp.EvalBiquad(hpf, fs, 1000.0)
		if diff := math.Abs(dsp.LinearToDBFS(magPass)); diff > 0.05 {
			t.Fatalf("fs=%.0f Butterworth HPF passband (1 kHz): expected 0 dB, got %.4f dB", fs, dsp.LinearToDBFS(magPass))
		}
	}
}

func TestExactPreampAndHeadroomBounds(t *testing.T) {
	for _, prof := range []domain.TargetProfile{
		domain.ProfileBalancedHiFi,
		domain.ProfileLowLatency,
		domain.ProfileHeadphonePure,
	} {
		p := dsp.PresetFor(prof)
		for _, fs := range []float64{44100, 48000, 96000} {
			preamp := dsp.RequiredPreampDB(p, fs)
			if preamp >= -0.20 {
				t.Fatalf("profile %d @ %.0fHz: expected preamp <= -0.20 dB for anti-CAudioLimiter margin, got %.4f", prof, fs, preamp)
			}
			// Verify net frequency response never exceeds TargetPeak (~ -0.22 dBFS) across [20 Hz, 20 kHz].
			targetDB := dsp.LinearToDBFS(p.TargetPeak)
			for i := range 200 {
				f := 20.0 * math.Exp(float64(i)/199.0*math.Log(20000.0/20.0))
				resp := dsp.EvalPresetCascade(p, fs, f)
				net := resp.MagDB + preamp
				if net > targetDB+0.02 {
					t.Fatalf("profile %d @ %.0fHz: net gain %.3f dB at %.1f Hz exceeded ceiling %.3f dB", prof, fs, net, f, targetDB)
				}
			}

			// Verify exact preamp is tighter than naive sum-of-positive-gains when both low & high bands boost.
			naiveBoost := 0.0
			for _, b := range []domain.EQBand{p.Band1, p.Band2, p.Band3} {
				if b.GainDB > 0 {
					naiveBoost += b.GainDB
				}
			}
			if naiveBoost > 1.5 {
				naivePreamp := -(naiveBoost + (-targetDB))
				if preamp <= naivePreamp {
					t.Fatalf("profile %d @ %.0fHz: exact preamp %.3f should be tighter (less negative) than naive %.3f", prof, fs, preamp, naivePreamp)
				}
			}

			// Time-domain streaming stability & ceiling check.
			gain := dsp.DBToLinear(preamp)
			cHP := dsp.DesignBand(fs, p.SubsonicHPF)
			c1 := dsp.DesignBand(fs, p.Band1)
			c2 := dsp.DesignBand(fs, p.Band2)
			c3 := dsp.DesignBand(fs, p.Band3)
			var sHP, s1, s2, s3 domain.BiquadState
			for i := range 2000 {
				x := math.Sin(2*math.Pi*60.0*float64(i)/fs) * gain
				x, sHP = dsp.StepBiquad(x, cHP, sHP)
				x, s1 = dsp.StepBiquad(x, c1, s1)
				x, s2 = dsp.StepBiquad(x, c2, s2)
				x, s3 = dsp.StepBiquad(x, c3, s3)
				y := dsp.SoftCeiling(x, p.TargetPeak)
				if math.IsNaN(y) || math.IsInf(y, 0) {
					t.Fatalf("profile %d: filter became unstable at sample %d", prof, i)
				}
				if math.Abs(y) > p.TargetPeak+1e-9 {
					t.Fatalf("profile %d: sample %f exceeded ceiling %f", prof, y, p.TargetPeak)
				}
			}
		}
	}
}

func TestTruePeak4xDetectsQuarterFs45DegISP(t *testing.T) {
	// Classic +3.0103 dBTP Inter-Sample Peak benchmark:
	// Fs/4 sine shifted by 45 degrees scaled so discrete samples hit exactly +/-1.0 (0.00 dBFS),
	// while the true continuous-time waveform peaks at sqrt(2) = +3.0103 dBTP halfway between samples!
	kernel := dsp.TruePeakKernel4x()
	var win [dsp.TruePeakTaps]float64
	maxSample := 0.0
	maxTruePeak := 0.0
	for n := range 128 {
		x := math.Sqrt2 * math.Sin(0.5*math.Pi*float64(n)+0.25*math.Pi)
		if math.Abs(x) > maxSample {
			maxSample = math.Abs(x)
		}
		win = dsp.ShiftTruePeakWindow(win, x)
		if n >= dsp.TruePeakTaps {
			tp := dsp.TruePeakStep4x(win, kernel)
			if tp > maxTruePeak {
				maxTruePeak = tp
			}
		}
	}
	sampleDBFS := dsp.LinearToDBFS(maxSample)
	truePeakDBTP := dsp.LinearToDBFS(maxTruePeak)
	if math.Abs(sampleDBFS) > 1e-6 {
		t.Fatalf("expected discrete sample peak 0.00 dBFS, got %.4f dBFS", sampleDBFS)
	}
	if truePeakDBTP <= 2.95 || truePeakDBTP >= 3.08 {
		t.Fatalf("expected ~+3.01 dBTP inter-sample peak, got %+.4f dBTP", truePeakDBTP)
	}
}

func TestKWeightingBS1770ReferenceAndArbitraryRates(t *testing.T) {
	// ITU-R BS.1770-4 Tables 1 and 2, in B0, B1, B2, A1, A2 order.
	kw48 := dsp.KWeightingCoeffs(48000)
	want := [2][5]float64{
		{1.53512485958697, -2.69169618940638, 1.19839281085285, -1.69065929318241, 0.73248077421585},
		{1, -2, 1, -1.99004745483398, 0.99007225036621},
	}
	for i, stage := range []domain.BiquadCoeffs{kw48.PreFilter, kw48.RLBFilter} {
		for j, got := range [...]float64{stage.B0, stage.B1, stage.B2, stage.A1, stage.A2} {
			if !(math.Abs(got-want[i][j]) < 1e-6) {
				t.Errorf("48 kHz Table %d coefficient %d = %.12g, want %.12g", i+1, j, got, want[i][j])
			}
		}
	}

	// Across 44.1k, 48k, 96k Hz, verify 1 kHz gain is ~+0.69 dB and 10 kHz gain is ~+4.0 dB.
	for _, fs := range []float64{44100, 48000, 96000} {
		kw := dsp.KWeightingCoeffs(fs)
		m1Pre, _ := dsp.EvalBiquad(kw.PreFilter, fs, 1000)
		m1RLB, _ := dsp.EvalBiquad(kw.RLBFilter, fs, 1000)
		g1k := dsp.LinearToDBFS(m1Pre * m1RLB)
		if math.Abs(g1k-0.691) > 0.08 {
			t.Fatalf("fs=%.0f K-weighting @ 1 kHz: expected ~+0.69 dB, got %+.3f dB", fs, g1k)
		}

		m10Pre, _ := dsp.EvalBiquad(kw.PreFilter, fs, 10000)
		m10RLB, _ := dsp.EvalBiquad(kw.RLBFilter, fs, 10000)
		g10k := dsp.LinearToDBFS(m10Pre * m10RLB)
		if math.Abs(g10k-4.0) > 0.2 {
			t.Fatalf("fs=%.0f K-weighting @ 10 kHz: expected ~+4.0 dB, got %+.3f dB", fs, g10k)
		}
	}
}

func TestTPDFAndHighPassTPDFDither(t *testing.T) {
	const lsb = 1.0 / 32768.0
	var s1, s2 uint64 = 123456789, 123456789
	for i := range 1000 {
		d1, next1 := dsp.TPDFStep(s1, lsb)
		d2, next2 := dsp.TPDFStep(s2, lsb)
		if d1 != d2 || next1 != next2 {
			t.Fatalf("non-deterministic white TPDF dither at step %d", i)
		}
		if d1 < -lsb || d1 > lsb {
			t.Fatalf("white TPDF dither %g out of [-lsb, +lsb]", d1)
		}
		s1, s2 = next1, next2
	}

	// First-order high-pass TPDF dither: determinism, [-lsb, +lsb] bounds, and high-pass spectral tilt.
	stA := dsp.NewHPDFState(0x9e3779b97f4a7c15)
	stB := dsp.NewHPDFState(0x9e3779b97f4a7c15)
	const n = 4096
	samples := make([]float64, n)
	mean := 0.0
	for i := range n {
		var dA, dB float64
		dA, stA = dsp.HighPassTPDFStep(stA, lsb)
		dB, stB = dsp.HighPassTPDFStep(stB, lsb)
		if dA != dB || stA != stB {
			t.Fatalf("non-deterministic HP-TPDF dither at step %d", i)
		}
		if dA < -lsb || dA > lsb {
			t.Fatalf("HP-TPDF dither %g out of [-lsb, +lsb]", dA)
		}
		samples[i] = dA
		mean += dA
	}
	mean /= float64(n)
	if math.Abs(mean) > 0.05*lsb {
		t.Fatalf("HP-TPDF mean too far from zero: %g", mean)
	}

	// Differencing independent uniforms gives R[1]/R[0] = -1/2.
	var r0, r1 float64
	for i, x := range samples {
		r0 += (x - mean) * (x - mean)
		if i > 0 {
			r1 += (x - mean) * (samples[i-1] - mean)
		}
	}
	if corr := r1 / r0; !(math.Abs(corr+0.5) < 0.05) {
		t.Fatalf("HP-TPDF lag-1 autocorrelation = %.4f, want about -0.5", corr)
	}

	// Compare DFT power at 2 kHz (ear peak sensitivity) vs 22 kHz (near Nyquist at 48 kHz).
	dftPower := func(freqHz float64) float64 {
		re, im := 0.0, 0.0
		w := 2.0 * math.Pi * freqHz / 48000.0
		for i, x := range samples {
			re += x * math.Cos(w*float64(i))
			im -= x * math.Sin(w*float64(i))
		}
		return re*re + im*im
	}
	lowBandPower := (dftPower(1500) + dftPower(2500) + dftPower(3500)) / 3.0
	highBandPower := (dftPower(19000) + dftPower(21000) + dftPower(23000)) / 3.0
	if highBandPower <= lowBandPower*10.0 {
		t.Fatalf("expected HP-TPDF to push >10x more power near Nyquist than 1.5-3.5 kHz: low=%g high=%g", lowBandPower, highBandPower)
	}
}
