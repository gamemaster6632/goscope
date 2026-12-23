package domain

// SessionState tracks the lifecycle of an audio-tuning session.
type SessionState int

const (
	StateIdle SessionState = iota
	StateAudited
	StateOptimized
	StateRolledBack
)

// ApplyOutcome is a three-valued outcome for OS-level tuning operations.
type ApplyOutcome int

const (
	ApplyDone ApplyOutcome = iota
	ApplyRejected
	ApplyUnknown
)

// TargetProfile selects an audio tuning goal.
type TargetProfile int

const (
	ProfileBalancedHiFi TargetProfile = iota
	ProfileLowLatency
	ProfileHeadphonePure
)

// EndpointSummary captures one Windows audio endpoint's key fidelity attributes.
type EndpointSummary struct {
	ID              string
	Name            string
	SampleRateHz    int
	BitDepth        int
	Channels        int
	IsVirtual       bool
	SysFxDisabled   bool
	ExclusiveMode   bool
}

// EndpointList is an opaque immutable list of probed endpoints passed through the logic kernel.
//goscope:immutable
type EndpointList struct {
	items []EndpointSummary
}

// NewEndpointList wraps a copied slice of endpoints as an immutable value.
func NewEndpointList(src []EndpointSummary) EndpointList {
	cp := make([]EndpointSummary, len(src))
	copy(cp, src)
	return EndpointList{items: cp}
}

// Len returns the number of endpoints.
func (l EndpointList) Len() int { return len(l.items) }

// At returns the endpoint at index i (or zero value if out of bounds).
func (l EndpointList) At(i int) EndpointSummary {
	if i < 0 || i >= len(l.items) {
		return EndpointSummary{}
	}
	return l.items[i]
}

// SystemSnapshot is the read-only picture of this PC's Windows audio state.
type SystemSnapshot struct {
	Endpoints              EndpointList
	ActiveEndpointCount    int
	MaxVirtualRateHz       int
	PhysicalRateHz         int
	PhysicalSysFxEnabled   int
	DuckingPreference      int    // 0=Mute, 1=80%, 2=50%, 3=DoNothing
	SoundScheme            string // ".Default" or ".None"
	USBSuspendAC           bool
	MinCPUACPercent        int
	PowerSchemeName        string
	IsAdmin                bool
}

// AudioPatch describes reversible user-level audio quality settings.
type AudioPatch struct {
	DuckingPreference int
	SoundScheme       string
}

// PowerPatch describes reversible power/latency settings relevant to audio jitter.
type PowerPatch struct {
	DisableUSBSuspendAC bool
	MinCPUACPercent     int
}

// TunePlan is the deterministic optimization plan derived by pure policy.
type TunePlan struct {
	ScoreBefore         int
	ScoreAfter          int
	HasSampleRateDrift  bool
	HasPhysicalSysFx    bool
	NeedsAudioPatch     bool
	NeedsPowerPatch     bool
	Audio               AudioPatch
	Power               PowerPatch
	RecommendedPreampDB float64
	RequiresAdminForAll bool
}

// Session is the value state transitioned by the logic kernel.
type Session struct {
	ID       string
	State    SessionState
	Profile  TargetProfile
	Snapshot SystemSnapshot
	Plan     TunePlan
	BackupID string
}

// NewIdleSession creates an initial Idle session ready for Audit.
func NewIdleSession(id string, profile TargetProfile) Session {
	var zeroSnap SystemSnapshot
	var zeroPlan TunePlan
	return Session{
		ID:       id,
		State:    StateIdle,
		Profile:  profile,
		Snapshot: zeroSnap,
		Plan:     zeroPlan,
		BackupID: "",
	}
}

// NewRollbackSession creates an Optimized session handle pointing at a stored backup ID.
func NewRollbackSession(id, backupID string) Session {
	var zeroSnap SystemSnapshot
	var zeroPlan TunePlan
	return Session{
		ID:       id,
		State:    StateOptimized,
		Profile:  ProfileBalancedHiFi,
		Snapshot: zeroSnap,
		Plan:     zeroPlan,
		BackupID: backupID,
	}
}

// FilterType selects an RBJ second-order biquad filter topology.
type FilterType int

const (
	FilterPeaking FilterType = iota
	FilterLowShelf
	FilterHighShelf
	FilterHighPass
)

// BiquadCoeffs holds normalized second-order IIR biquad filter coefficients.
type BiquadCoeffs struct {
	B0 float64
	B1 float64
	B2 float64
	A1 float64
	A2 float64
}

// BiquadState holds per-channel filter delay memory (Direct Form II Transposed).
type BiquadState struct {
	Z1 float64
	Z2 float64
}

// KWeightCoeffs holds the two-stage ITU-R BS.1770-4 K-weighting biquad cascade.
type KWeightCoeffs struct {
	PreFilter BiquadCoeffs
	RLBFilter BiquadCoeffs
}

// KWeightState holds per-channel filter delay memory for K-weighting.
type KWeightState struct {
	Pre BiquadState
	RLB BiquadState
}

// HPDFState holds scalar state for first-order high-pass TPDF noise-shaped dither.
type HPDFState struct {
	Seed uint64
	Prev float64
}

// FreqResponse holds analytic cascade magnitude (dB) and phase (radians) at one frequency.
type FreqResponse struct {
	FreqHz   float64
	MagDB    float64
	PhaseRad float64
}

// EQBand specifies one parametric or shelf/high-pass EQ band.
type EQBand struct {
	Type   FilterType
	FreqHz float64
	GainDB float64
	Q      float64
}

// EQPreset holds a subsonic HPF + 3-band audiophile contour + safe preamp headroom (fixed value struct, zero slices!).
type EQPreset struct {
	Name        string
	PreampDB    float64
	SubsonicHPF EQBand
	Band1       EQBand
	Band2       EQBand
	Band3       EQBand
	TargetPeak  float64 // linear ceiling, e.g. 0.975 (~ -0.22 dBFS) to avoid Windows CAudioLimiter (-0.14 dBFS)
}

// EQExportResult records a verified Equalizer APO config export from the logic kernel.
type EQExportResult struct {
	Path          string
	Profile       TargetProfile
	SampleRateHz  int
	PreampDB      float64
	CascadePeakDB float64
	ByteCount     int
}
