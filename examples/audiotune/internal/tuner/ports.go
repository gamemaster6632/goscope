package tuner

import "example.com/audiotune/internal/domain"

// Probe reads the live Windows audio environment.
//goscope:port
type Probe interface {
	Inspect() (domain.SystemSnapshot, error)
}

// Backup persists and removes reversible audio-state snapshots.
//goscope:port
type Backup interface {
	Save(snap domain.SystemSnapshot) (string, error)
	Load(id string) (domain.SystemSnapshot, error)
	Delete(id string) error
}

// AudioSettings applies and restores reversible user-level audio quality settings.
//goscope:port
type AudioSettings interface {
	Apply(patch domain.AudioPatch) domain.ApplyOutcome
	Restore(snap domain.SystemSnapshot) error
}

// PowerSettings applies and restores audio-stability power settings.
//goscope:port
type PowerSettings interface {
	Apply(patch domain.PowerPatch) domain.ApplyOutcome
	Restore(snap domain.SystemSnapshot) error
}

// Verifier checks the live audio environment after tuning.
//goscope:port
type Verifier interface {
	Check() (domain.SystemSnapshot, error)
}

// EQConfigStore persists, verifies, and removes generated Equalizer APO configuration files.
//goscope:port
type EQConfigStore interface {
	Save(path string, content string) error
	Verify(path string, expected string) (bool, error)
	Delete(path string) error
}
