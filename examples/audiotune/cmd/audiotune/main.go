package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"example.com/audiotune/internal/domain"
	"example.com/audiotune/internal/dsp"
	"example.com/audiotune/internal/policy"
	"example.com/audiotune/internal/tuner"
	"example.com/audiotune/internal/wavio"
	"example.com/audiotune/internal/winadapter"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}
	sub := os.Args[1]
	args := os.Args[2:]
	var err error
	switch sub {
	case "audit":
		err = cmdAudit(args)
	case "apply":
		err = cmdApply(args)
	case "rollback":
		err = cmdRollback(args)
	case "bode":
		err = cmdBode(args)
	case "export-eq":
		err = cmdExportEQ(args)
	case "dsp-demo":
		err = cmdDSPDemo(args)
	case "dsp-wav":
		err = cmdDSPWAV(args)
	default:
		usage()
		os.Exit(1)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "audiotune %s error: %v\n", sub, err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "Usage: audiotune <audit|apply|rollback|bode|export-eq|dsp-demo|dsp-wav> [flags]")
}

func parseProfile(name string) domain.TargetProfile {
	switch name {
	case "lowlatency":
		return domain.ProfileLowLatency
	case "headphone":
		return domain.ProfileHeadphonePure
	default:
		return domain.ProfileBalancedHiFi
	}
}

func cmdAudit(args []string) error {
	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	prof := fs.String("profile", "hifi", "target profile: hifi|lowlatency|headphone")
	if err := fs.Parse(args); err != nil {
		return err
	}
	probe := &winadapter.WindowsProbe{}
	sess := domain.NewIdleSession("local", parseProfile(*prof))
	audited, err := tuner.Audit(sess, probe)
	if err != nil {
		return err
	}
	printAudit(audited)
	return nil
}

func cmdApply(args []string) error {
	fs := flag.NewFlagSet("apply", flag.ContinueOnError)
	prof := fs.String("profile", "hifi", "target profile: hifi|lowlatency|headphone")
	dry := fs.Bool("dry", true, "dry-run without modifying Windows settings")
	backupDir := fs.String("backup-dir", ".audiotune-backups", "directory for reversible JSON backups")
	if err := fs.Parse(args); err != nil {
		return err
	}
	probe := &winadapter.WindowsProbe{}
	sess := domain.NewIdleSession("local", parseProfile(*prof))
	audited, err := tuner.Audit(sess, probe)
	if err != nil {
		return err
	}
	printAudit(audited)

	backup := &winadapter.FileBackup{Dir: *backupDir, DryRun: *dry}
	audio := &winadapter.WindowsAudioSettings{DryRun: *dry}
	power := &winadapter.WindowsPowerSettings{DryRun: *dry}
	opt, err := tuner.Optimize(audited, backup, audio, power, probe)
	if err != nil {
		return err
	}
	mode := "APPLIED"
	if *dry {
		mode = "DRY-RUN"
	}
	fmt.Printf("\n[%s] state=Optimized backup_id=%s score_before=%d score_now=%d\n", mode, opt.BackupID, audited.Plan.ScoreBefore, audited.Plan.ScoreAfter)
	if audited.Plan.RequiresAdminForAll {
		fmt.Println("\n--- Optional Admin-Only Tuning Script (save & review before running elevated) ---")
		fmt.Println(winadapter.AdminScript(audited.Snapshot, audited.Plan))
	}
	return nil
}

func cmdRollback(args []string) error {
	fs := flag.NewFlagSet("rollback", flag.ContinueOnError)
	backupID := fs.String("id", "", "backup ID to restore")
	backupDir := fs.String("backup-dir", ".audiotune-backups", "directory for reversible JSON backups")
	if err := fs.Parse(args); err != nil {
		return err
	}
	probe := &winadapter.WindowsProbe{}
	backup := &winadapter.FileBackup{Dir: *backupDir, DryRun: false}
	audio := &winadapter.WindowsAudioSettings{DryRun: false}
	power := &winadapter.WindowsPowerSettings{DryRun: false}
	sess := domain.NewRollbackSession("local", *backupID)
	rolled, err := tuner.Rollback(sess, backup, audio, power, probe)
	if err != nil {
		return err
	}
	fmt.Printf("ROLLBACK COMPLETE backup_id=%s sound_scheme=%s ducking=%d\n", *backupID, rolled.Snapshot.SoundScheme, rolled.Snapshot.DuckingPreference)
	return nil
}

func cmdBode(args []string) error {
	fs := flag.NewFlagSet("bode", flag.ContinueOnError)
	prof := fs.String("profile", "hifi", "target profile: hifi|lowlatency|headphone")
	rate := fs.Int("rate", 48000, "sample rate in Hz (e.g. 44100, 48000, 96000)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	preset := dsp.PresetFor(parseProfile(*prof))
	fmt.Print(policy.FormatBodeTable(preset, *rate))
	return nil
}

func cmdExportEQ(args []string) error {
	fs := flag.NewFlagSet("export-eq", flag.ContinueOnError)
	prof := fs.String("profile", "hifi", "target profile: hifi|lowlatency|headphone")
	rate := fs.Int("rate", 48000, "sample rate in Hz (e.g. 44100, 48000, 96000)")
	outPath := fs.String("out", "eq_config.txt", "output Equalizer APO config.txt path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	store := &winadapter.FileEQConfigStore{}
	res, err := tuner.ExportEQProfile(parseProfile(*prof), *rate, *outPath, store)
	if err != nil {
		return err
	}
	fmt.Printf("EXPORTED Equalizer APO config -> %s (%d bytes)\n", res.Path, res.ByteCount)
	fmt.Printf("  SampleRate=%d Hz | CascadePeak=%+.2f dB | ExactPreamp=%.2f dB (verified)\n", res.SampleRateHz, res.CascadePeakDB, res.PreampDB)
	return nil
}

func cmdDSPDemo(args []string) error {
	fs := flag.NewFlagSet("dsp-demo", flag.ContinueOnError)
	prof := fs.String("profile", "hifi", "target profile: hifi|lowlatency|headphone")
	rate := fs.Int("rate", 48000, "sample rate in Hz")
	bits := fs.Int("bits", 24, "PCM bit depth: 16|24")
	outDir := fs.String("out-dir", ".audiotune-out", "output directory for audition WAVs")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return err
	}
	p := parseProfile(*prof)
	rawPath := filepath.Join(*outDir, "audition_raw.wav")
	tunedPath := filepath.Join(*outDir, "audition_tuned.wav")
	st, err := wavio.GenerateAuditionPair(rawPath, tunedPath, *rate, *bits, 3.0, p)
	if err != nil {
		return err
	}
	preset := dsp.PresetFor(p)
	fmt.Printf("DSP PRESET: %s (%d Hz / %d-bit PCM, cascade_peak=%+.2f dB, exact_preamp=%.2f dB, ceiling=%.2f dBFS)\n",
		preset.Name, st.SampleRate, st.BitDepth, st.CascadePeakGainDB, st.AppliedPreampDB, dsp.LinearToDBFS(preset.TargetPeak))
	fmt.Printf("  Raw   WAV: %s\n    SamplePeak=%.2f dBFS | TruePeak=%.2f dBTP | RMS=%.2f dBFS | Loudness=%.2f LUFS | Win-CAudioLimiter-risk=%t\n",
		rawPath, st.RawPeakDBFS, st.RawTruePeakDBTP, st.RawRMSDBFS, st.RawLoudnessLUFS, st.LimiterRiskRaw)
	fmt.Printf("  Tuned WAV: %s\n    SamplePeak=%.2f dBFS | TruePeak=%.2f dBTP | RMS=%.2f dBFS | Loudness=%.2f LUFS | Win-CAudioLimiter-risk=%t\n",
		tunedPath, st.TunedPeakDBFS, st.TunedTruePeakDBTP, st.TunedRMSDBFS, st.TunedLoudnessLUFS, st.LimiterRiskTuned)
	return nil
}

func cmdDSPWAV(args []string) error {
	fs := flag.NewFlagSet("dsp-wav", flag.ContinueOnError)
	inPath := fs.String("in", "", "input 16-bit or 24-bit stereo PCM WAV")
	outPath := fs.String("out", "", "output 16-bit or 24-bit stereo PCM WAV")
	bits := fs.Int("bits", 0, "output bit depth: 0 (match input), 16, or 24")
	prof := fs.String("profile", "hifi", "target profile: hifi|lowlatency|headphone")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := wavio.ProcessWAV(*inPath, *outPath, *bits, parseProfile(*prof))
	if err != nil {
		return err
	}
	fmt.Printf("PROCESSED %s -> %s (%d Hz / %d-bit, %d frames, cascade_peak=%+.2f dB, preamp=%.2f dB)\n",
		*inPath, *outPath, st.SampleRate, st.BitDepth, st.Frames, st.CascadePeakGainDB, st.AppliedPreampDB)
	fmt.Printf("  SamplePeak: %.2f dBFS -> %.2f dBFS | TruePeak: %.2f dBTP -> %.2f dBTP\n",
		st.RawPeakDBFS, st.TunedPeakDBFS, st.RawTruePeakDBTP, st.TunedTruePeakDBTP)
	fmt.Printf("  Loudness:   %.2f LUFS -> %.2f LUFS | Win-CAudioLimiter risk: %t -> %t\n",
		st.RawLoudnessLUFS, st.TunedLoudnessLUFS, st.LimiterRiskRaw, st.LimiterRiskTuned)
	return nil
}

func printAudit(s domain.Session) {
	snap := s.Snapshot
	plan := s.Plan
	fmt.Printf("=== AUDIOTUNE AUDIT (score: %d/100 -> projected %d/100) ===\n", plan.ScoreBefore, plan.ScoreAfter)
	fmt.Printf("Admin=%t | ActiveEndpoints=%d | Ducking=%d | SoundScheme=%s | USBSuspendAC=%t | MinCPUAC=%d%%\n",
		snap.IsAdmin, snap.ActiveEndpointCount, snap.DuckingPreference, snap.SoundScheme, snap.USBSuspendAC, snap.MinCPUACPercent)
	fmt.Println("Endpoints:")
	for i := range snap.Endpoints.Len() {
		ep := snap.Endpoints.At(i)
		kind := "physical"
		if ep.IsVirtual {
			kind = "virtual "
		}
		fmt.Printf("  [%s] %s | %dHz/%dbit/%dch | SysFxDisabled=%t\n", kind, ep.Name, ep.SampleRateHz, ep.BitDepth, ep.Channels, ep.SysFxDisabled)
	}
	fmt.Println("Findings:")
	if plan.HasSampleRateDrift {
		fmt.Printf("  - [HIGH] Sample-rate chain mismatch: virtual=%dHz vs physical=%dHz (causes double resampling)\n", snap.MaxVirtualRateHz, snap.PhysicalRateHz)
	}
	if plan.HasPhysicalSysFx {
		fmt.Printf("  - [MED ] Physical endpoint audio enhancements enabled (%d endpoint(s))\n", snap.PhysicalSysFxEnabled)
	}
	if plan.NeedsAudioPatch {
		fmt.Printf("  - [AUTO] Safe HKCU audio cleanup available: SoundScheme=%s->.None, Ducking=%d->3\n", snap.SoundScheme, snap.DuckingPreference)
	}
	if plan.NeedsPowerPatch {
		fmt.Printf("  - [PWR ] Audio DPC stability: USBSuspendAC=%t->false, MinCPUAC=%d%%->%d%% (requires Admin)\n", snap.USBSuspendAC, snap.MinCPUACPercent, plan.Power.MinCPUACPercent)
	}
	preset := dsp.PresetFor(s.Profile)
	refRate := 48000.0
	if snap.PhysicalRateHz > 0 {
		refRate = float64(snap.PhysicalRateHz)
	}
	fmt.Printf("  - [DSP ] Recommended anti-CAudioLimiter preamp: %.2f dB (%s)\n", dsp.RequiredPreampDB(preset, refRate), preset.Name)
}
