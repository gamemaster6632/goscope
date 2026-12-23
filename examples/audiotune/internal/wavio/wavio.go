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
	SampleRate        int
	BitDepth          int
	Frames            int
	RawPeakDBFS       float64
	TunedPeakDBFS     float64
	RawTruePeakDBTP   float64
	TunedTruePeakDBTP float64
	RawRMSDBFS        float64
	TunedRMSDBFS      float64
	RawLoudnessLUFS   float64
	TunedLoudnessLUFS float64
	AppliedPreampDB   float64
	CascadePeakGainDB float64
	LimiterRiskRaw    bool
	LimiterRiskTuned  bool
}

// GenerateAuditionPair writes a hot-mastered stereo test WAV (triggering Windows CAudioLimiter)
// and its pure-DSP-tuned counterpart (Subsonic HPF + 3-band EQ + exact preamp + HP-TPDF dither).
func GenerateAuditionPair(rawPath, tunedPath string, sampleRate, bitDepth int, seconds float64, profile domain.TargetProfile) (Stats, error) {
	if bitDepth != 16 && bitDepth != 24 {
		return Stats{}, fmt.Errorf("unsupported bit depth %d (supported: 16, 24)", bitDepth)
	}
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
	if err := WriteStereoWAV(rawPath, sampleRate, bitDepth, rawL, rawR, false); err != nil {
		return Stats{}, err
	}
	tunedL, tunedR, preamp, cascadePeak := applyChain(rawL, rawR, sampleRate, profile)
	if err := WriteStereoWAV(tunedPath, sampleRate, bitDepth, tunedL, tunedR, true); err != nil {
		return Stats{}, err
	}
	return measure(sampleRate, bitDepth, rawL, rawR, tunedL, tunedR, preamp, cascadePeak), nil
}

// ProcessWAV reads a 16-bit or 24-bit PCM stereo WAV, runs it through the pure DSP chain,
// and writes the tuned WAV at outBits (0 preserves the input bit depth).
func ProcessWAV(inPath, outPath string, outBits int, profile domain.TargetProfile) (Stats, error) {
	sr, inBits, rawL, rawR, err := ReadStereoWAV(inPath)
	if err != nil {
		return Stats{}, err
	}
	targetBits := outBits
	if targetBits == 0 {
		targetBits = inBits
	}
	if targetBits != 16 && targetBits != 24 {
		return Stats{}, fmt.Errorf("unsupported output bit depth %d (supported: 16, 24)", targetBits)
	}
	tunedL, tunedR, preamp, cascadePeak := applyChain(rawL, rawR, sr, profile)
	if err := WriteStereoWAV(outPath, sr, targetBits, tunedL, tunedR, true); err != nil {
		return Stats{}, err
	}
	return measure(sr, targetBits, rawL, rawR, tunedL, tunedR, preamp, cascadePeak), nil
}

func applyChain(inL, inR []float64, sampleRate int, profile domain.TargetProfile) ([]float64, []float64, float64, float64) {
	preset := dsp.PresetFor(profile)
	fs := float64(sampleRate)
	cascadePeak := dsp.CascadePeakGainDB(preset, fs)
	preampDB := dsp.RequiredPreampDB(preset, fs)
	gain := dsp.DBToLinear(preampDB)

	cHP := dsp.DesignBand(fs, preset.SubsonicHPF)
	c1 := dsp.DesignBand(fs, preset.Band1)
	c2 := dsp.DesignBand(fs, preset.Band2)
	c3 := dsp.DesignBand(fs, preset.Band3)

	outL := make([]float64, len(inL))
	outR := make([]float64, len(inR))
	var lHP, l1, l2, l3, rHP, r1, r2, r3 domain.BiquadState
	for i := range inL {
		xL := inL[i] * gain
		xL, lHP = dsp.StepBiquad(xL, cHP, lHP)
		xL, l1 = dsp.StepBiquad(xL, c1, l1)
		xL, l2 = dsp.StepBiquad(xL, c2, l2)
		xL, l3 = dsp.StepBiquad(xL, c3, l3)
		outL[i] = dsp.SoftCeiling(xL, preset.TargetPeak)

		xR := inR[i] * gain
		xR, rHP = dsp.StepBiquad(xR, cHP, rHP)
		xR, r1 = dsp.StepBiquad(xR, c1, r1)
		xR, r2 = dsp.StepBiquad(xR, c2, r2)
		xR, r3 = dsp.StepBiquad(xR, c3, r3)
		outR[i] = dsp.SoftCeiling(xR, preset.TargetPeak)
	}
	return outL, outR, preampDB, cascadePeak
}

func measure(sr, bits int, rawL, rawR, tunedL, tunedR []float64, preampDB, cascadePeakDB float64) Stats {
	rPeak, rRMS := peakAndRMS(rawL, rawR)
	tPeak, tRMS := peakAndRMS(tunedL, tunedR)
	rawDB := dsp.LinearToDBFS(rPeak)
	tunedDB := dsp.LinearToDBFS(tPeak)
	rawTP := MeasureTruePeakDBTP(rawL, rawR)
	tunedTP := MeasureTruePeakDBTP(tunedL, tunedR)
	rawLUFS := MeasureLoudnessLUFS(sr, rawL, rawR)
	tunedLUFS := MeasureLoudnessLUFS(sr, tunedL, tunedR)
	return Stats{
		SampleRate:        sr,
		BitDepth:          bits,
		Frames:            len(rawL),
		RawPeakDBFS:       rawDB,
		TunedPeakDBFS:     tunedDB,
		RawTruePeakDBTP:   rawTP,
		TunedTruePeakDBTP: tunedTP,
		RawRMSDBFS:        dsp.LinearToDBFS(rRMS),
		TunedRMSDBFS:      dsp.LinearToDBFS(tRMS),
		RawLoudnessLUFS:   rawLUFS,
		TunedLoudnessLUFS: tunedLUFS,
		AppliedPreampDB:   preampDB,
		CascadePeakGainDB: cascadePeakDB,
		LimiterRiskRaw:    rawDB > dsp.WindowsLimiterThresholdDBFS || rawTP > dsp.WindowsLimiterThresholdDBFS,
		LimiterRiskTuned:  tunedDB > dsp.WindowsLimiterThresholdDBFS || tunedTP > dsp.WindowsLimiterThresholdDBFS,
	}
}

// MeasureTruePeakDBTP computes 4x oversampled inter-sample true peak in dBTP across stereo channels.
func MeasureTruePeakDBTP(l, r []float64) float64 {
	kernel := dsp.TruePeakKernel4x()
	var winL, winR [dsp.TruePeakTaps]float64
	peak := 0.0
	for i := range l {
		winL = dsp.ShiftTruePeakWindow(winL, l[i])
		if p := dsp.TruePeakStep4x(winL, kernel); p > peak {
			peak = p
		}
		winR = dsp.ShiftTruePeakWindow(winR, r[i])
		if p := dsp.TruePeakStep4x(winR, kernel); p > peak {
			peak = p
		}
	}
	// Flush half-window of trailing zeros so peaks near the end of the buffer reach the center tap.
	for range dsp.TruePeakTaps / 2 {
		winL = dsp.ShiftTruePeakWindow(winL, 0)
		if p := dsp.TruePeakStep4x(winL, kernel); p > peak {
			peak = p
		}
		winR = dsp.ShiftTruePeakWindow(winR, 0)
		if p := dsp.TruePeakStep4x(winR, kernel); p > peak {
			peak = p
		}
	}
	return dsp.LinearToDBFS(peak)
}

// MeasureLoudnessLUFS computes ITU-R BS.1770-4 K-weighted integrated loudness in LUFS
// using 400 ms blocks (75% overlap / 100 ms hop) with -70 LKFS absolute and -10 LU relative gating.
func MeasureLoudnessLUFS(sampleRate int, l, r []float64) float64 {
	n := len(l)
	if n == 0 || sampleRate <= 0 {
		return -144.0
	}
	coeffs := dsp.KWeightingCoeffs(float64(sampleRate))
	kwL := make([]float64, n)
	kwR := make([]float64, n)
	var stL, stR domain.KWeightState
	for i := range n {
		kwL[i], stL = dsp.StepKWeight(l[i], coeffs, stL)
		kwR[i], stR = dsp.StepKWeight(r[i], coeffs, stR)
	}

	blockLen := int(math.Round(0.400 * float64(sampleRate)))
	hopLen := int(math.Round(0.100 * float64(sampleRate)))
	if blockLen <= 0 || hopLen <= 0 || n < blockLen {
		sumL, sumR := 0.0, 0.0
		for i := range n {
			sumL += kwL[i] * kwL[i]
			sumR += kwR[i] * kwR[i]
		}
		return dsp.MeanSquareToLUFS((sumL + sumR) / float64(n))
	}

	var energies []float64
	var loudnesses []float64
	invBlock := 1.0 / float64(blockLen)
	for start := 0; start+blockLen <= n; start += hopLen {
		sum := 0.0
		for i := start; i < start+blockLen; i++ {
			sum += kwL[i]*kwL[i] + kwR[i]*kwR[i]
		}
		z := sum * invBlock
		energies = append(energies, z)
		loudnesses = append(loudnesses, dsp.MeanSquareToLUFS(z))
	}

	// Stage 1: absolute gate (-70 LKFS).
	absSum := 0.0
	absCount := 0
	for i, lk := range loudnesses {
		if lk > -70.0 {
			absSum += energies[i]
			absCount++
		}
	}
	if absCount == 0 {
		return -144.0
	}
	relThreshold := dsp.MeanSquareToLUFS(absSum/float64(absCount)) - 10.0

	// Stage 2: relative gate (-10 LU below ungated loudness).
	relSum := 0.0
	relCount := 0
	for i, lk := range loudnesses {
		if lk > -70.0 && lk > relThreshold {
			relSum += energies[i]
			relCount++
		}
	}
	if relCount == 0 {
		return -144.0
	}
	return dsp.MeanSquareToLUFS(relSum / float64(relCount))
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

// WriteStereoWAV writes a 16-bit or 24-bit PCM stereo WAV file, optionally applying
// first-order high-pass TPDF noise-shaped dither scaled to the target bit depth.
func WriteStereoWAV(path string, sampleRate, bitDepth int, l, r []float64, dither bool) error {
	if bitDepth != 16 && bitDepth != 24 {
		return fmt.Errorf("unsupported bit depth %d (supported: 16, 24)", bitDepth)
	}
	if len(l) != len(r) {
		return errors.New("left and right channel lengths differ")
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	bytesPerSample := bitDepth / 8
	blockAlign := 2 * bytesPerSample
	dataSize := uint32(len(l) * blockAlign)
	hdr := make([]byte, 44)
	copy(hdr[0:4], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:8], 36+dataSize)
	copy(hdr[8:12], "WAVE")
	copy(hdr[12:16], "fmt ")
	binary.LittleEndian.PutUint32(hdr[16:20], 16)
	binary.LittleEndian.PutUint16(hdr[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(hdr[22:24], 2) // Stereo
	binary.LittleEndian.PutUint32(hdr[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(hdr[28:32], uint32(sampleRate*blockAlign))
	binary.LittleEndian.PutUint16(hdr[32:34], uint16(blockAlign))
	binary.LittleEndian.PutUint16(hdr[34:36], uint16(bitDepth))
	copy(hdr[36:40], "data")
	binary.LittleEndian.PutUint32(hdr[40:44], dataSize)
	if _, err := f.Write(hdr); err != nil {
		return errors.Join(err, f.Close())
	}

	buf := make([]byte, len(l)*blockAlign)
	lsb := 1.0 / 32768.0
	if bitDepth == 24 {
		lsb = 1.0 / 8388608.0
	}
	stL := dsp.NewHPDFState(0x9e3779b97f4a7c15)
	stR := dsp.NewHPDFState(0xbf58476d1ce4e5b9)

	for i := range l {
		sl, sr := l[i], r[i]
		if dither {
			var dl, dr float64
			dl, stL = dsp.HighPassTPDFStep(stL, lsb)
			dr, stR = dsp.HighPassTPDFStep(stR, lsb)
			sl += dl
			sr += dr
		}
		off := i * blockAlign
		if bitDepth == 16 {
			binary.LittleEndian.PutUint16(buf[off:], uint16(quantize16(sl)))
			binary.LittleEndian.PutUint16(buf[off+2:], uint16(quantize16(sr)))
		} else {
			vl := quantize24(sl)
			vr := quantize24(sr)
			buf[off] = byte(vl)
			buf[off+1] = byte(vl >> 8)
			buf[off+2] = byte(vl >> 16)
			buf[off+3] = byte(vr)
			buf[off+4] = byte(vr >> 8)
			buf[off+5] = byte(vr >> 16)
		}
	}
	if _, err := f.Write(buf); err != nil {
		return errors.Join(err, f.Close())
	}
	return f.Close()
}

func quantize16(x float64) int16 {
	scaled := math.Round(x * 32768.0)
	if scaled > 32767 {
		return 32767
	}
	if scaled < -32768 {
		return -32768
	}
	return int16(scaled)
}

func quantize24(x float64) int32 {
	scaled := math.Round(x * 8388608.0)
	if scaled > 8388607 {
		return 8388607
	}
	if scaled < -8388608 {
		return -8388608
	}
	return int32(scaled)
}

func decode24(src []byte) float64 {
	v := int32(src[0]) | (int32(src[1]) << 8) | (int32(src[2]) << 16)
	if v&0x800000 != 0 {
		v |= ^0xffffff
	}
	return float64(v) / 8388608.0
}

// ReadStereoWAV parses a 16-bit or 24-bit PCM stereo RIFF/WAVE file into normalized [-1, +1) float64 slices.
func ReadStereoWAV(path string) (int, int, []float64, []float64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	if len(raw) < 44 || string(raw[0:4]) != "RIFF" || string(raw[8:12]) != "WAVE" {
		return 0, 0, nil, nil, errors.New("not a RIFF/WAVE file")
	}

	var (
		hasFmt   bool
		audioFmt uint16
		ch       uint16
		sr       int
		bits     int
		dataOff  int
		dataLen  int
		hasData  bool
	)
	pos := 12
	for pos+8 <= len(raw) {
		id := string(raw[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(raw[pos+4 : pos+8]))
		pos += 8
		if size < 0 || pos+size > len(raw) {
			size = len(raw) - pos
		}
		switch id {
		case "fmt ":
			if size < 16 {
				return 0, 0, nil, nil, errors.New("truncated WAV fmt chunk")
			}
			audioFmt = binary.LittleEndian.Uint16(raw[pos : pos+2])
			ch = binary.LittleEndian.Uint16(raw[pos+2 : pos+4])
			sr = int(binary.LittleEndian.Uint32(raw[pos+4 : pos+8]))
			bits = int(binary.LittleEndian.Uint16(raw[pos+14 : pos+16]))
			if audioFmt == 0xFFFE {
				// WAVE_FORMAT_EXTENSIBLE, KSDATAFORMAT_SUBTYPE_PCM in RIFF byte order.
				const pcm = "\x01\x00\x00\x00\x00\x00\x10\x00\x80\x00\x00\xaa\x00\x38\x9b\x71"
				if size < 40 {
					return 0, 0, nil, nil, errors.New("truncated WAVE_FORMAT_EXTENSIBLE chunk")
				}
				extra := int(binary.LittleEndian.Uint16(raw[pos+16:]))
				valid := int(binary.LittleEndian.Uint16(raw[pos+18:]))
				if extra < 22 || extra > size-18 || valid > bits || string(raw[pos+24:pos+40]) != pcm {
					return 0, 0, nil, nil, errors.New("invalid or non-PCM WAVE_FORMAT_EXTENSIBLE chunk")
				}
				audioFmt = 1
			}
			hasFmt = true
		case "data":
			dataOff = pos
			dataLen = size
			hasData = true
		}
		pos += size
		if size%2 == 1 && pos < len(raw) {
			pos++
		}
	}
	if !hasFmt {
		return 0, 0, nil, nil, errors.New("WAV fmt chunk not found")
	}
	if !hasData {
		return 0, 0, nil, nil, errors.New("WAV data chunk not found")
	}
	if audioFmt != 1 || ch != 2 || (bits != 16 && bits != 24) {
		return 0, 0, nil, nil, fmt.Errorf("expected 16-bit or 24-bit PCM stereo WAV, got fmt=%d ch=%d bits=%d", audioFmt, ch, bits)
	}

	bytesPerSample := bits / 8
	blockAlign := 2 * bytesPerSample
	frames := dataLen / blockAlign
	l := make([]float64, frames)
	r := make([]float64, frames)
	for i := range frames {
		off := dataOff + i*blockAlign
		if bits == 16 {
			l[i] = float64(int16(binary.LittleEndian.Uint16(raw[off:]))) / 32768.0
			r[i] = float64(int16(binary.LittleEndian.Uint16(raw[off+2:]))) / 32768.0
		} else {
			l[i] = decode24(raw[off : off+3])
			r[i] = decode24(raw[off+3 : off+6])
		}
	}
	return sr, bits, l, r, nil
}
