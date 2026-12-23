package policy_test

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"example.com/audiotune/internal/domain"
	"example.com/audiotune/internal/dsp"
	"example.com/audiotune/internal/policy"
)

func TestFormatEqualizerAPO(t *testing.T) {
	for _, prof := range []domain.TargetProfile{
		domain.ProfileBalancedHiFi,
		domain.ProfileLowLatency,
		domain.ProfileHeadphonePure,
	} {
		preset := dsp.PresetFor(prof)
		for _, rate := range []int{44100, 48000, 96000} {
			cfg := policy.FormatEqualizerAPO(preset, rate)
			wantPreamp := fmt.Sprintf("Preamp: %.2f dB", dsp.RequiredPreampDB(preset, float64(rate)))
			if !strings.Contains(cfg, wantPreamp) {
				t.Fatalf("profile %d @ %dHz: missing %q in:\n%s", prof, rate, wantPreamp, cfg)
			}
			for _, token := range []string{
				"Filter: ON HP Fc ",
				"Filter: ON LSC Fc ",
				"Filter: ON PK Fc ",
				"Filter: ON HSC Fc ",
			} {
				if !strings.Contains(cfg, token) {
					t.Fatalf("profile %d @ %dHz: missing %q in:\n%s", prof, rate, token, cfg)
				}
			}
		}
	}
}

func TestFormatBodeTableISO10Bands(t *testing.T) {
	preset := dsp.PresetFor(domain.ProfileBalancedHiFi)
	table := policy.FormatBodeTable(preset, 48000)

	isoLabels := []string{
		"31.5", "63.0", "125.0", "250.0", "500.0",
		"1000.0", "2000.0", "4000.0", "8000.0", "16000.0",
	}
	for _, lbl := range isoLabels {
		if !strings.Contains(table, lbl) {
			t.Fatalf("Bode table missing ISO center frequency %s Hz:\n%s", lbl, table)
		}
	}
	if !strings.Contains(table, "Cascade Peak Gain:") || !strings.Contains(table, "Exact Preamp:") {
		t.Fatalf("Bode table missing summary header:\n%s", table)
	}
	lines := strings.Split(strings.TrimSpace(table), "\n")
	if len(lines) != 4+len(isoLabels) || !strings.Contains(lines[2], "Response (-6..+6 dB)") {
		t.Fatalf("missing response column or rows:\n%s", table)
	}
	for _, row := range lines[4:] {
		cols := strings.Split(row, " | ")
		if len(cols) != 5 || len(cols[4]) != 21 || strings.Count(cols[4], "*") != 1 || !strings.ContainsAny(cols[4][10:11], "|*") {
			t.Errorf("invalid Bode row %q", row)
		}
	}
}

func TestBuildPlanUsesExactFrequencyDomainPreamp(t *testing.T) {
	snap := domain.SystemSnapshot{
		Endpoints:            domain.NewEndpointList(nil),
		ActiveEndpointCount:  1,
		MaxVirtualRateHz:     0,
		PhysicalRateHz:       96000,
		PhysicalSysFxEnabled: 0,
		DuckingPreference:    3,
		SoundScheme:          ".None",
		USBSuspendAC:         false,
		MinCPUACPercent:      50,
		PowerSchemeName:      "High Performance",
		IsAdmin:              true,
	}
	plan := policy.BuildPlan(snap, domain.ProfileHeadphonePure)
	want := dsp.RequiredPreampDB(dsp.PresetFor(domain.ProfileHeadphonePure), 96000)
	if math.Abs(plan.RecommendedPreampDB-want) > 1e-9 {
		t.Fatalf("BuildPlan preamp=%.6f, want exact %.6f", plan.RecommendedPreampDB, want)
	}
}
