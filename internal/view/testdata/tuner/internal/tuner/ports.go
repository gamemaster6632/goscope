package tuner

import "example.com/tuner/internal/domain"

//goscope:port
type Probe interface {
	Inspect() (domain.Snapshot, error)
}

//goscope:port
type Backup interface {
	Save(snap domain.Snapshot) (string, error)
	Load(id string) (domain.Snapshot, error)
	Delete(id string) error
}

//goscope:port
type Primary interface {
	Apply(patch domain.PrimaryPatch) domain.ApplyOutcome
	Restore(snap domain.Snapshot) error
}

//goscope:port
type Secondary interface {
	Apply(patch domain.SecondaryPatch) domain.ApplyOutcome
	Restore(snap domain.Snapshot) error
}

//goscope:port
type Verifier interface {
	Check() (domain.Snapshot, error)
}

//goscope:port
type Store interface {
	Save(path, content string) error
	Verify(path, expected string) (bool, error)
	Delete(path string) error
}
