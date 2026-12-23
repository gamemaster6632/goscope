package wavio_test

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"testing"

	"example.com/audiotune/internal/domain"
	"example.com/audiotune/internal/dsp"
	"example.com/audiotune/internal/wavio"
)

func TestReadExtensiblePCM(t *testing.T) {
	path := filepath.Join(t.TempDir(), "extensible.wav")
	for _, bits := range []int{16, 24} {
		if err := wavio.WriteStereoWAV(path, 48000, bits, []float64{-0.5}, []float64{0.25}, false); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		// Expand the ordinary 16-byte fmt chunk with cbSize, valid bits,
		// left/right channel mask, and the PCM GUID.
		wav := make([]byte, len(raw)+24)
		copy(wav, raw[:36])
		copy(wav[60:], raw[36:])
		binary.LittleEndian.PutUint32(wav[4:], uint32(len(wav)-8))
		binary.LittleEndian.PutUint32(wav[16:], 40)
		binary.LittleEndian.PutUint16(wav[20:], 0xfffe)
		binary.LittleEndian.PutUint16(wav[36:], 22)
		binary.LittleEndian.PutUint16(wav[38:], uint16(bits))
		binary.LittleEndian.PutUint32(wav[40:], 3)
		copy(wav[44:], []byte{1, 0, 0, 0, 0, 0, 16, 0, 128, 0, 0, 170, 0, 56, 155, 113})
		if err := os.WriteFile(path, wav, 0o600); err != nil {
			t.Fatal(err)
		}
		sr, depth, l, r, err := wavio.ReadStereoWAV(path)
		if err != nil || sr != 48000 || depth != bits || len(l) != 1 || len(r) != 1 || l[0] != -0.5 || r[0] != 0.25 {
			t.Fatalf("%d-bit extensible PCM: got %d Hz, %d bits, L=%v R=%v, err=%v", bits, sr, depth, l, r, err)
		}
		for _, offset := range []int{36, 44, 59} {
			bad := append([]byte(nil), wav...)
			bad[offset] ^= 2 // wrong cbSize, IEEE float, or GUID with a matching PCM prefix
			if err := os.WriteFile(path, bad, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, _, _, err := wavio.ReadStereoWAV(path); err == nil {
				t.Errorf("accepted invalid extension at byte %d", offset)
			}
		}
	}
}

func TestWAVRoundTrip16And24Bit(t *testing.T) {
	dir := t.TempDir()
	const sr = 48000
	const frames = 2048
	origL := make([]float64, frames)
	origR := make([]float64, frames)
	for i := range frames {
		tSec := float64(i) / float64(sr)
		origL[i] = 0.75 * math.Sin(2*math.Pi*440.0*tSec)
		origR[i] = 0.50*math.Cos(2*math.Pi*880.0*tSec) - 0.25*math.Sin(2*math.Pi*120.0*tSec)
	}

	cases := []struct {
		bits   int
		maxErr float64
	}{
		{bits: 16, maxErr: 0.5/32768.0 + 1e-12},
		{bits: 24, maxErr: 0.5/8388608.0 + 1e-12},
	}

	for _, tc := range cases {
		path := filepath.Join(dir, "roundtrip.wav")
		if err := wavio.WriteStereoWAV(path, sr, tc.bits, origL, origR, false); err != nil {
			t.Fatalf("%d-bit write failed: %v", tc.bits, err)
		}
		gotSR, gotBits, gotL, gotR, err := wavio.ReadStereoWAV(path)
		if err != nil {
			t.Fatalf("%d-bit read failed: %v", tc.bits, err)
		}
		if gotSR != sr || gotBits != tc.bits || len(gotL) != frames || len(gotR) != frames {
			t.Fatalf("%d-bit header mismatch: sr=%d bits=%d len=%d/%d", tc.bits, gotSR, gotBits, len(gotL), len(gotR))
		}
		worstErr := 0.0
		for i := range frames {
			eL := math.Abs(gotL[i] - origL[i])
			eR := math.Abs(gotR[i] - origR[i])
			if eL > worstErr {
				worstErr = eL
			}
			if eR > worstErr {
				worstErr = eR
			}
		}
		if worstErr > tc.maxErr {
			t.Fatalf("%d-bit round-trip error %g exceeded 0.5 LSB bound %g", tc.bits, worstErr, tc.maxErr)
		}
	}
}

func TestLUFSMinus18dBFS1kHzSineAcrossRates(t *testing.T) {
	// A stereo 1 kHz sine wave with -18 dBFS peak in both L and R has:
	// meanSq_L + meanSq_R = A^2/2 + A^2/2 = A^2 -> 10*log10(A^2) = -18.0 dB.
	// ITU-R BS.1770-4 K-weighting at 1 kHz (+0.691 dB) cancels the -0.691 constant -> -18.0 LUFS!
	amp := dsp.DBToLinear(-18.0)
	for _, sr := range []int{44100, 48000, 96000} {
		frames := sr * 2 // 2 seconds -> multiple 400 ms gated blocks
		l := make([]float64, frames)
		r := make([]float64, frames)
		for i := range frames {
			s := amp * math.Sin(2*math.Pi*1000.0*float64(i)/float64(sr))
			l[i] = s
			r[i] = s
		}
		lufs := wavio.MeasureLoudnessLUFS(sr, l, r)
		if math.Abs(lufs-(-18.0)) > 0.15 {
			t.Fatalf("sr=%dHz: -18 dBFS peak 1 kHz stereo sine measured %.3f LUFS (expected -18.0 +/- 0.15 LUFS)", sr, lufs)
		}
	}
}

func TestMeasureTruePeakDBTPInterSamplePeak(t *testing.T) {
	const frames = 256
	const fade = 16
	l := make([]float64, frames)
	r := make([]float64, frames)
	for n := range frames {
		env := 1.0
		if n < fade {
			env = 0.5 * (1.0 - math.Cos(math.Pi*float64(n)/float64(fade)))
		} else if n >= frames-fade {
			env = 0.5 * (1.0 - math.Cos(math.Pi*float64(frames-1-n)/float64(fade)))
		}
		s := env * math.Sqrt2 * math.Sin(0.5*math.Pi*float64(n)+0.25*math.Pi)
		l[n] = s
		r[n] = s
	}
	tp := wavio.MeasureTruePeakDBTP(l, r)
	if tp <= 2.95 || tp >= 3.08 {
		t.Fatalf("expected ~+3.01 dBTP ISP on Fs/4 45-deg sine, got %+.4f dBTP", tp)
	}
}

func TestGenerateAuditionPairAndProcessWAV24Bit(t *testing.T) {
	dir := t.TempDir()
	rawPath := filepath.Join(dir, "raw24.wav")
	tunedPath := filepath.Join(dir, "tuned24.wav")
	st, err := wavio.GenerateAuditionPair(rawPath, tunedPath, 48000, 24, 1.0, domain.ProfileBalancedHiFi)
	if err != nil {
		t.Fatalf("GenerateAuditionPair 24-bit failed: %v", err)
	}
	if st.BitDepth != 24 {
		t.Fatalf("expected 24-bit stats, got %d", st.BitDepth)
	}
	if !st.LimiterRiskRaw {
		t.Fatalf("expected raw audition WAV to trigger CAudioLimiter risk (peak=%.2f dBFS, tp=%.2f dBTP)", st.RawPeakDBFS, st.RawTruePeakDBTP)
	}
	if st.LimiterRiskTuned {
		t.Fatalf("expected tuned WAV to avoid CAudioLimiter risk (peak=%.2f dBFS, tp=%.2f dBTP)", st.TunedPeakDBFS, st.TunedTruePeakDBTP)
	}
	if st.TunedTruePeakDBTP > dsp.WindowsLimiterThresholdDBFS {
		t.Fatalf("tuned true peak %.2f dBTP exceeded CAudioLimiter threshold", st.TunedTruePeakDBTP)
	}

	// Process 24-bit raw -> 16-bit tuned with HP-TPDF dither.
	re16Path := filepath.Join(dir, "re16.wav")
	st16, err := wavio.ProcessWAV(rawPath, re16Path, 16, domain.ProfileHeadphonePure)
	if err != nil {
		t.Fatalf("ProcessWAV 24->16 failed: %v", err)
	}
	if st16.BitDepth != 16 || st16.LimiterRiskTuned {
		t.Fatalf("unexpected 16-bit ProcessWAV stats: %+v", st16)
	}
}
