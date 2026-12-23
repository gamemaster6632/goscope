package winadapter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"example.com/audiotune/internal/domain"
	"example.com/audiotune/internal/tuner"
)

var (
	_ tuner.Probe         = (*WindowsProbe)(nil)
	_ tuner.Verifier      = (*WindowsProbe)(nil)
	_ tuner.Backup        = (*FileBackup)(nil)
	_ tuner.AudioSettings = (*WindowsAudioSettings)(nil)
	_ tuner.PowerSettings = (*WindowsPowerSettings)(nil)
	_ tuner.EQConfigStore = (*FileEQConfigStore)(nil)
)

const inspectScript = `
[Console]::OutputEncoding = [System.Text.Encoding]::UTF8
$OutputEncoding = [System.Text.Encoding]::UTF8
$ErrorActionPreference = 'SilentlyContinue'
$endpoints = @()
$renderPath = 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\MMDevices\Audio\Render'
if (Test-Path $renderPath) {
  Get-ChildItem $renderPath | ForEach-Object {
    $p = Get-ItemProperty $_.PSPath
    if ($p.DeviceState -eq 1) {
      $props = Get-ItemProperty (Join-Path $_.PSPath 'Properties')
      $fx = Get-ItemProperty (Join-Path $_.PSPath 'FxProperties')
      $name = [string]$props.'{a45c254e-df1c-4efd-8020-67d146a850e0},2'
      $desc = [string]$props.'{b3f8fa53-0004-438e-9003-51a46e139bfc},6'
      $fmt = $props.'{f19f064d-082c-4e27-bc73-6882a1bb8e4c},0'
      $sr = 0; $bits = 0; $ch = 0
      if ($fmt -and $fmt.Length -ge 30) {
        $ch = [int][BitConverter]::ToUInt16($fmt, 10)
        $sr = [int][BitConverter]::ToUInt32($fmt, 12)
        $bits = [int][BitConverter]::ToUInt16($fmt, 22)
      }
      $disFx = $false
      if ($fx -and $fx.'{1da5d803-d492-4edd-8c23-e0c0ffee7f0e},5' -eq 1) { $disFx = $true }
      $excl = $true
      if ($props.'{b3f8fa53-0004-438e-9003-51a46e139bfc},3' -eq 0) { $excl = $false }
      $fullName = "$desc ($name)"
      $isVirt = ($fullName -match 'Virtual|Sonar|VB-Audio|Voicemeeter')
      $endpoints += [PSCustomObject]@{
        id = [string]$_.PSChildName
        name = $fullName
        sample_rate_hz = $sr
        bit_depth = $bits
        channels = $ch
        is_virtual = $isVirt
        sys_fx_disabled = $disFx
        exclusive_mode = $excl
      }
    }
  }
}
$duck = (Get-ItemProperty 'HKCU:\Software\Microsoft\Multimedia\Audio').UserDuckingPreference
if ($null -eq $duck) { $duck = 2 }
$scheme = (Get-ItemProperty 'HKCU:\AppEvents\Schemes').'(default)'
if ([string]::IsNullOrEmpty($scheme)) { $scheme = '.Default' }
$activeLine = (powercfg /getactivescheme | Out-String).Trim()
$usbLines = powercfg /q SCHEME_CURRENT 2a737441-1930-4402-8d77-b2bebba308a3 48e6b7a6-50f5-4782-a5d4-53bb8f07e226 | Out-String
$usbAC = $false
if ($usbLines -match 'AC[^:]*:\s*0x([0-9a-fA-F]+)') { $usbAC = ([Convert]::ToInt32($Matches[1], 16) -ne 0) }
$cpuLines = powercfg /q SCHEME_CURRENT SUB_PROCESSOR PROCTHROTTLEMIN | Out-String
$minCPU = 5
if ($cpuLines -match 'AC[^:]*:\s*0x([0-9a-fA-F]+)') { $minCPU = [Convert]::ToInt32($Matches[1], 16) }
$isAdmin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
$out = [PSCustomObject]@{
  endpoints = $endpoints
  ducking = [int]$duck
  sound_scheme = [string]$scheme
  usb_suspend_ac = [bool]$usbAC
  min_cpu_ac = [int]$minCPU
  power_scheme = $activeLine
  is_admin = [bool]$isAdmin
}
$out | ConvertTo-Json -Depth 4 -Compress
`

// WindowsProbe reads live Windows MMDevice, HKCU audio, and powercfg settings.
type WindowsProbe struct{}

type rawEndpoint struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	SampleRateHz  int    `json:"sample_rate_hz"`
	BitDepth      int    `json:"bit_depth"`
	Channels      int    `json:"channels"`
	IsVirtual     bool   `json:"is_virtual"`
	SysFxDisabled bool   `json:"sys_fx_disabled"`
	ExclusiveMode bool   `json:"exclusive_mode"`
}

type rawProbe struct {
	Endpoints   []rawEndpoint `json:"endpoints"`
	Ducking     int           `json:"ducking"`
	SoundScheme string        `json:"sound_scheme"`
	USBSuspend  bool          `json:"usb_suspend_ac"`
	MinCPUAC    int           `json:"min_cpu_ac"`
	PowerScheme string        `json:"power_scheme"`
	IsAdmin     bool          `json:"is_admin"`
}

// Inspect probes the current Windows audio configuration.
func (p *WindowsProbe) Inspect() (domain.SystemSnapshot, error) {
	out, err := runPS(inspectScript)
	if err != nil {
		return domain.SystemSnapshot{}, fmt.Errorf("probe windows audio: %w", err)
	}
	var raw rawProbe
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &raw); err != nil {
		return domain.SystemSnapshot{}, fmt.Errorf("parse probe json: %w", err)
	}
	eps := make([]domain.EndpointSummary, 0, len(raw.Endpoints))
	maxVirtRate := 0
	physRate := 0
	physSysFx := 0
	for _, e := range raw.Endpoints {
		eps = append(eps, domain.EndpointSummary{
			ID:            e.ID,
			Name:          e.Name,
			SampleRateHz:  e.SampleRateHz,
			BitDepth:      e.BitDepth,
			Channels:      e.Channels,
			IsVirtual:     e.IsVirtual,
			SysFxDisabled: e.SysFxDisabled,
			ExclusiveMode: e.ExclusiveMode,
		})
		if e.IsVirtual {
			if e.SampleRateHz > maxVirtRate {
				maxVirtRate = e.SampleRateHz
			}
		} else {
			if physRate == 0 || e.SampleRateHz > physRate {
				physRate = e.SampleRateHz
			}
			if !e.SysFxDisabled && !strings.Contains(e.Name, "Display Audio") {
				physSysFx++
			}
		}
	}
	return domain.SystemSnapshot{
		Endpoints:            domain.NewEndpointList(eps),
		ActiveEndpointCount:  len(eps),
		MaxVirtualRateHz:     maxVirtRate,
		PhysicalRateHz:       physRate,
		PhysicalSysFxEnabled: physSysFx,
		DuckingPreference:    raw.Ducking,
		SoundScheme:          raw.SoundScheme,
		USBSuspendAC:         raw.USBSuspend,
		MinCPUACPercent:      raw.MinCPUAC,
		PowerSchemeName:      raw.PowerScheme,
		IsAdmin:              raw.IsAdmin,
	}, nil
}

// Check satisfies tuner.Verifier by re-probing live Windows state.
func (p *WindowsProbe) Check() (domain.SystemSnapshot, error) {
	return p.Inspect()
}

// FileBackup stores reversible JSON snapshots on disk.
type FileBackup struct {
	Dir    string
	DryRun bool
}

type backupRecord struct {
	DuckingPreference int    `json:"ducking_preference"`
	SoundScheme       string `json:"sound_scheme"`
	USBSuspendAC      bool   `json:"usb_suspend_ac"`
	MinCPUACPercent   int    `json:"min_cpu_ac_percent"`
	IsAdmin           bool   `json:"is_admin"`
}

// Save writes a snapshot to Dir and returns its backup ID.
func (b *FileBackup) Save(snap domain.SystemSnapshot) (string, error) {
	id := time.Now().UTC().Format("20060102-150405")
	if b.DryRun {
		return "dry-" + id, nil
	}
	if err := os.MkdirAll(b.Dir, 0o755); err != nil {
		return "", err
	}
	rec := backupRecord{
		DuckingPreference: snap.DuckingPreference,
		SoundScheme:       snap.SoundScheme,
		USBSuspendAC:      snap.USBSuspendAC,
		MinCPUACPercent:   snap.MinCPUACPercent,
		IsAdmin:           snap.IsAdmin,
	}
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(b.Dir, id+".json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		return "", err
	}
	return id, nil
}

// Load reads a previously saved snapshot by backup ID.
func (b *FileBackup) Load(id string) (domain.SystemSnapshot, error) {
	if strings.ContainsAny(id, `/\..`) {
		return domain.SystemSnapshot{}, errors.New("invalid backup id")
	}
	raw, err := os.ReadFile(filepath.Join(b.Dir, id+".json"))
	if err != nil {
		return domain.SystemSnapshot{}, err
	}
	var rec backupRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return domain.SystemSnapshot{}, err
	}
	return domain.SystemSnapshot{
		Endpoints:            domain.NewEndpointList(nil),
		ActiveEndpointCount:  0,
		MaxVirtualRateHz:     0,
		PhysicalRateHz:       0,
		PhysicalSysFxEnabled: 0,
		DuckingPreference:    rec.DuckingPreference,
		SoundScheme:          rec.SoundScheme,
		USBSuspendAC:         rec.USBSuspendAC,
		MinCPUACPercent:      rec.MinCPUACPercent,
		PowerSchemeName:      "",
		IsAdmin:              rec.IsAdmin,
	}, nil
}

// Delete removes a backup file (idempotent if already absent).
func (b *FileBackup) Delete(id string) error {
	if b.DryRun {
		return nil
	}
	err := os.Remove(filepath.Join(b.Dir, id+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// FileEQConfigStore persists, verifies, and removes Equalizer APO config files on disk.
type FileEQConfigStore struct{}

// Save writes content to path, creating parent directories if necessary.
func (s *FileEQConfigStore) Save(path string, content string) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

// Verify reads path back from disk and checks exact byte-for-byte equality with expected.
func (s *FileEQConfigStore) Verify(path string, expected string) (bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	return string(raw) == expected, nil
}

// Delete removes the exported config file (idempotent if already absent).
func (s *FileEQConfigStore) Delete(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// WindowsAudioSettings applies and restores reversible HKCU audio settings.
type WindowsAudioSettings struct {
	DryRun bool
}

// Apply updates HKCU communications ducking and system sound scheme.
func (a *WindowsAudioSettings) Apply(patch domain.AudioPatch) domain.ApplyOutcome {
	if a.DryRun {
		return domain.ApplyDone
	}
	if err := writeHKCUAudio(patch.DuckingPreference, patch.SoundScheme); err != nil {
		return domain.ApplyRejected
	}
	return domain.ApplyDone
}

// Restore restores HKCU communications ducking and system sound scheme from snap.
func (a *WindowsAudioSettings) Restore(snap domain.SystemSnapshot) error {
	if a.DryRun {
		return nil
	}
	return writeHKCUAudio(snap.DuckingPreference, snap.SoundScheme)
}

func writeHKCUAudio(ducking int, scheme string) error {
	if scheme != ".None" && scheme != ".Default" {
		return fmt.Errorf("unsupported sound scheme %q", scheme)
	}
	script := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
if (-not (Test-Path 'HKCU:\Software\Microsoft\Multimedia\Audio')) {
  New-Item -Path 'HKCU:\Software\Microsoft\Multimedia\Audio' -Force | Out-Null
}
Set-ItemProperty -Path 'HKCU:\Software\Microsoft\Multimedia\Audio' -Name 'UserDuckingPreference' -Value %d -Type DWord
Set-ItemProperty -Path 'HKCU:\AppEvents\Schemes' -Name '(default)' -Value '%s'
`, ducking, scheme)
	_, err := runPS(script)
	return err
}

// WindowsPowerSettings applies and restores AC USB suspend & min CPU settings.
type WindowsPowerSettings struct {
	DryRun bool
}

// Apply sets AC USB selective suspend and processor minimum state via powercfg.
func (p *WindowsPowerSettings) Apply(patch domain.PowerPatch) domain.ApplyOutcome {
	if p.DryRun {
		return domain.ApplyDone
	}
	usbVal := 1
	if patch.DisableUSBSuspendAC {
		usbVal = 0
	}
	if err := applyPower(usbVal, patch.MinCPUACPercent); err != nil {
		return domain.ApplyRejected
	}
	return domain.ApplyDone
}

// Restore restores AC USB selective suspend and processor minimum state.
func (p *WindowsPowerSettings) Restore(snap domain.SystemSnapshot) error {
	if p.DryRun {
		return nil
	}
	usbVal := 0
	if snap.USBSuspendAC {
		usbVal = 1
	}
	return applyPower(usbVal, snap.MinCPUACPercent)
}

func applyPower(usbVal, minCPU int) error {
	cmds := [][]string{
		{"powercfg", "/setacvalueindex", "SCHEME_CURRENT", "2a737441-1930-4402-8d77-b2bebba308a3", "48e6b7a6-50f5-4782-a5d4-53bb8f07e226", strconv.Itoa(usbVal)},
		{"powercfg", "/setacvalueindex", "SCHEME_CURRENT", "SUB_PROCESSOR", "PROCTHROTTLEMIN", strconv.Itoa(minCPU)},
		{"powercfg", "/setactive", "SCHEME_CURRENT"},
	}
	for _, c := range cmds {
		cmd := exec.Command(c[0], c[1:]...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%v: %w (%s)", c, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// AdminScript returns a reversible PowerShell script for tweaks requiring elevation on this PC.
func AdminScript(snap domain.SystemSnapshot, plan domain.TunePlan) string {
	var b strings.Builder
	b.WriteString("# Reversible Windows Audio Quality Tuning Script (Run as Administrator)\n")
	if plan.NeedsPowerPatch {
		b.WriteString("# 1. Disable USB Selective Suspend on AC (reduces USB DAC/audio dropouts)\n")
		b.WriteString("powercfg /setacvalueindex SCHEME_CURRENT 2a737441-1930-4402-8d77-b2bebba308a3 48e6b7a6-50f5-4782-a5d4-53bb8f07e226 0\n")
		fmt.Fprintf(&b, "# 2. Raise AC Processor Minimum State from %d%% to %d%% (reduces P-state audio DPC jitter)\n", snap.MinCPUACPercent, plan.Power.MinCPUACPercent)
		fmt.Fprintf(&b, "powercfg /setacvalueindex SCHEME_CURRENT SUB_PROCESSOR PROCTHROTTLEMIN %d\n", plan.Power.MinCPUACPercent)
		b.WriteString("powercfg /setactive SCHEME_CURRENT\n")
	}
	if plan.HasSampleRateDrift {
		fmt.Fprintf(&b, "# 3. Sample-rate alignment (Manual in Sound Control Panel / SteelSeries GG):\n")
		fmt.Fprintf(&b, "#    Virtual endpoints run at %d Hz while physical output runs at %d Hz.\n", snap.MaxVirtualRateHz, snap.PhysicalRateHz)
		fmt.Fprintf(&b, "#    Match both to %d Hz / 24-bit (or 32-bit) to eliminate double resampling.\n", snap.PhysicalRateHz)
	}
	if plan.HasPhysicalSysFx {
		b.WriteString("# 4. Disable Windows Audio Enhancements on physical Senary Audio endpoints (Sound -> Properties -> Audio Enhancements = Off)\n")
	}
	b.WriteString("# --- Rollback commands ---\n")
	if plan.NeedsPowerPatch {
		usbOrig := 0
		if snap.USBSuspendAC {
			usbOrig = 1
		}
		fmt.Fprintf(&b, "# powercfg /setacvalueindex SCHEME_CURRENT 2a737441-1930-4402-8d77-b2bebba308a3 48e6b7a6-50f5-4782-a5d4-53bb8f07e226 %d\n", usbOrig)
		fmt.Fprintf(&b, "# powercfg /setacvalueindex SCHEME_CURRENT SUB_PROCESSOR PROCTHROTTLEMIN %d\n", snap.MinCPUACPercent)
		b.WriteString("# powercfg /setactive SCHEME_CURRENT\n")
	}
	return b.String()
}

func runPS(script string) (string, error) {
	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
