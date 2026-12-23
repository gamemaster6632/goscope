package dsp_test

import (
	"math"
	"testing"

	"example.com/audiotune/internal/domain"
	"example.com/audiotune/internal/dsp"
)

func TestBiquadAndHeadroomBounds(t *testing.T) {
	for _, prof := range []domain.TargetProfile{
		domain.ProfileBalancedHiFi,
		domain.ProfileLowLatency,
		domain.ProfileHeadphonePure,
	} {
		p := dsp.PresetFor(prof)
		preamp := dsp.RequiredPreampDB(p)
		if preamp >= 0 {
			t.Fatalf("profile %d: expected negative preamp for headroom, got %f", prof, preamp)
		}
		gain := dsp.DBToLinear(preamp)
		c1 := dsp.PeakingEQ(48000, p.Band1)
		c2 := dsp.PeakingEQ(48000, p.Band2)
		c3 := dsp.PeakingEQ(48000, p.Band3)
		var s1, s2, s3 domain.BiquadState
		for i := range 2000 {
			x := math.Sin(2*math.Pi*60.0*float64(i)/48000.0) * gain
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

func TestTPDFDitherBoundsAndDeterminism(t *testing.T) {
	const lsb = 1.0 / 32768.0
	var s1, s2 uint64 = 123456789, 123456789
	for i := range 1000 {
		d1, next1 := dsp.TPDFStep(s1, lsb)
		d2, next2 := dsp.TPDFStep(s2, lsb)
		if d1 != d2 || next1 != next2 {
			t.Fatalf("non-deterministic dither at step %d", i)
		}
		if d1 < -lsb || d1 > lsb {
			t.Fatalf("dither %g out of [-lsb, +lsb]", d1)
		}
		s1, s2 = next1, next2
	}
}
