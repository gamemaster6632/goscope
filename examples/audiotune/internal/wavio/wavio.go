package wavio

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"

	"example.com/audiotune/internal/domain"
	"example.com/audiotune/internal/dsp"
)

// Stats reports measured audio-quality metrics before and after pure DSP processing.
type Stats struct {
	SampleRate       int
	Frames           int
	RawPeakDBFS      float64
	TunedPeakDBFS    float64
	RawRMSDBFS       float64
	TunedRMSDBFS     float64
	AppliedPreampDB  float64
	LimiterRiskRaw   bool
	LimiterRiskTuned bool
}

// GenerateAuditionPair writes a hot-mastered stereo test WAV (triggering Windows CAudioLimiter)
// and its pure-DSP-tuned counterpart (EQ + anti-limiter headroom + TPDF dither).
func GenerateAuditionPair(rawPath, tunedPath string, sampleRate int, seconds float64, profile domain.TargetProfile) (Stats, error) {
	frames := int(float64(sampleRate) * seconds)
	rawL := make([]float64, frames)
	rawR := make([]float64, frames)
	for i := range frames {
		t := float64(i) / float64(sampleRate)
		env := 1.0
		if t < 0.05 {
			env = t / 0.05
		} else if rem := seconds - t; rem < 0.1 {
			env = rem / 0.1
		}
		// Rich musical triad + sub-bass + air overtone, mastered hot at ~ -0.04 dBFS.
		sub := 0.40 * math.Sin(2*math.Pi*65.41*t)
		root := 0.32 * math.Sin(2*math.Pi*261.63*t)
		third := 0.25 * math.Sin(2*math.Pi*329.63*t)
		fifth := 0.21 * math.Sin(2*math.Pi*392.00*t)
		air := 0.10 * math.Sin(2*math.Pi*1046.50*t)
		pulse := 0.82 + 0.18*math.Sin(2*math.Pi*2.0*t)
		rawL[i] = clamp1((sub + root + third + 0.9*fifth + air) * pulse * env)
		rawR[i] = clamp1((sub + root + 0.9*third + fifth + 1.1*air) * pulse * env)
	}
	if err := writeStereoPCM16(rawPath, sampleRate, rawL, rawR, false); err != nil {
		return Stats{}, err
	}
	tunedL, tunedR, preamp := applyChain(rawL, rawR, sampleRate, profile)
	if err := writeStereoPCM16(tunedPath, sampleRate, tunedL, tunedR, true); err != nil {
		return Stats{}, err
	}
	return measure(sampleRate, rawL, rawR, tunedL, tunedR, preamp), nil
}

// ProcessWAV reads a 16-bit PCM stereo WAV, runs it through the pure DSP chain, and writes the tuned WAV.
func ProcessWAV(inPath, outPath string, profile domain.TargetProfile) (Stats, error) {
	sr, rawL, rawR, err := readStereoPCM16(inPath)
	if err != nil {
		return Stats{}, err
	}
	tunedL, tunedR, preamp := applyChain(rawL, rawR, sr, profile)
	if err := writeStereoPCM16(outPath, sr, tunedL, tunedR, true); err != nil {
		return Stats{}, err
	}
	return measure(sr, rawL, rawR, tunedL, tunedR, preamp), nil
}

func applyChain(inL, inR []float64, sampleRate int, profile domain.TargetProfile) ([]float64, []float64, float64) {
	preset := dsp.PresetFor(profile)
	preampDB := dsp.RequiredPreampDB(preset)
	gain := dsp.DBToLinear(preampDB)
	c1 := dsp.PeakingEQ(float64(sampleRate), preset.Band1)
	c2 := dsp.PeakingEQ(float64(sampleRate), preset.Band2)
	c3 := dsp.PeakingEQ(float64(sampleRate), preset.Band3)

	outL := make([]float64, len(inL))
	outR := make([]float64, len(inR))
	var l1, l2, l3, r1, r2, r3 domain.BiquadState
	for i := range inL {
		xL := inL[i] * gain
		xL, l1 = dsp.StepBiquad(xL, c1, l1)
		xL, l2 = dsp.StepBiquad(xL, c2, l2)
		xL, l3 = dsp.StepBiquad(xL, c3, l3)
		outL[i] = dsp.SoftCeiling(xL, preset.TargetPeak)

		xR := inR[i] * gain
		xR, r1 = dsp.StepBiquad(xR, c1, r1)
		xR, r2 = dsp.StepBiquad(xR, c2, r2)
		xR, r3 = dsp.StepBiquad(xR, c3, r3)
		outR[i] = dsp.SoftCeiling(xR, preset.TargetPeak)
	}
	return outL, outR, preampDB
}

func measure(sr int, rawL, rawR, tunedL, tunedR []float64, preampDB float64) Stats {
	rPeak, rRMS := peakAndRMS(rawL, rawR)
	tPeak, tRMS := peakAndRMS(tunedL, tunedR)
	rawDB := dsp.LinearToDBFS(rPeak)
	tunedDB := dsp.LinearToDBFS(tPeak)
	return Stats{
		SampleRate:       sr,
		Frames:           len(rawL),
		RawPeakDBFS:      rawDB,
		TunedPeakDBFS:    tunedDB,
		RawRMSDBFS:       dsp.LinearToDBFS(rRMS),
		TunedRMSDBFS:     dsp.LinearToDBFS(tRMS),
		AppliedPreampDB:  preampDB,
		LimiterRiskRaw:   rawDB > -0.14,
		LimiterRiskTuned: tunedDB > -0.14,
	}
}

func peakAndRMS(l, r []float64) (float64, float64) {
	peak := 0.0
	sumSq := 0.0
	for i := range l {
		al, ar := math.Abs(l[i]), math.Abs(r[i])
		if al > peak {
			peak = al
		}
		if ar > peak {
			peak = ar
		}
		sumSq += l[i]*l[i] + r[i]*r[i]
	}
	rms := 0.0
	if len(l) > 0 {
		rms = math.Sqrt(sumSq / float64(2*len(l)))
	}
	return peak, rms
}

func clamp1(x float64) float64 {
	if x > 0.995 {
		return 0.995
	}
	if x < -0.995 {
		return -0.995
	}
	return x
}

func writeStereoPCM16(path string, sampleRate int, l, r []float64, dither bool) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	dataSize := uint32(len(l) * 4)
	hdr := make([]byte, 44)
	copy(hdr[0:4], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:8], 36+dataSize)
	copy(hdr[8:12], "WAVE")
	copy(hdr[12:16], "fmt ")
	binary.LittleEndian.PutUint32(hdr[16:20], 16)
	binary.LittleEndian.PutUint16(hdr[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(hdr[22:24], 2) // Stereo
	binary.LittleEndian.PutUint32(hdr[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(hdr[28:32], uint32(sampleRate*4))
	binary.LittleEndian.PutUint16(hdr[32:34], 4)
	binary.LittleEndian.PutUint16(hdr[34:36], 16)
	copy(hdr[36:40], "data")
	binary.LittleEndian.PutUint32(hdr[40:44], dataSize)
	if _, err := f.Write(hdr); err != nil {
		return errors.Join(err, f.Close())
	}
	buf := make([]byte, len(l)*4)
	const lsb = 1.0 / 32768.0
	var seed uint64 = 0x9e3779b97f4a7c15
	for i := range l {
		sl, sr := l[i], r[i]
		if dither {
			var dl, dr float64
			dl, seed = dsp.TPDFStep(seed, lsb)
			dr, seed = dsp.TPDFStep(seed, lsb)
			sl += dl
			sr += dr
		}
		binary.LittleEndian.PutUint16(buf[i*4:], uint16(quantize16(sl)))
		binary.LittleEndian.PutUint16(buf[i*4+2:], uint16(quantize16(sr)))
	}
	if _, err := f.Write(buf); err != nil {
		return errors.Join(err, f.Close())
	}
	return f.Close()
}

func quantize16(x float64) int16 {
	scaled := math.Round(x * 32767.0)
	if scaled > 32767 {
		return 32767
	}
	if scaled < -32768 {
		return -32768
	}
	return int16(scaled)
}

func readStereoPCM16(path string) (int, []float64, []float64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, nil, nil, err
	}
	if len(raw) < 44 || string(raw[0:4]) != "RIFF" || string(raw[8:12]) != "WAVE" {
		return 0, nil, nil, errors.New("not a RIFF/WAVE file")
	}
	audioFmt := binary.LittleEndian.Uint16(raw[20:22])
	ch := binary.LittleEndian.Uint16(raw[22:24])
	sr := int(binary.LittleEndian.Uint32(raw[24:28]))
	bits := binary.LittleEndian.Uint16(raw[34:36])
	if audioFmt != 1 || ch != 2 || bits != 16 {
		return 0, nil, nil, fmt.Errorf("expected 16-bit PCM stereo WAV, got fmt=%d ch=%d bits=%d", audioFmt, ch, bits)
	}
	pos := 12
	for pos+8 <= len(raw) {
		id := string(raw[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(raw[pos+4 : pos+8]))
		pos += 8
		if id == "data" {
			if pos+size > len(raw) {
				size = len(raw) - pos
			}
			frames := size / 4
			l := make([]float64, frames)
			r := make([]float64, frames)
			for i := range frames {
				l[i] = float64(int16(binary.LittleEndian.Uint16(raw[pos+i*4:]))) / 32768.0
				r[i] = float64(int16(binary.LittleEndian.Uint16(raw[pos+i*4+2:]))) / 32768.0
			}
			return sr, l, r, nil
		}
		pos += size
	}
	return 0, nil, nil, errors.New("WAV data chunk not found")
}
