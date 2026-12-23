// Package pinset is the transactional logic of a promotion. It reaches the outside only through the
// ports in this file, whose contracts are declared in .goscope.json.
//
// Every operation returns either (next, nil), where next.State and next.Cause say where the session
// landed, or (s, err), where the caller's state still stands.
package pinset

import "example.com/pinset/internal/domain"

// Refs moves and reads the pinned refs.
type Refs interface {
	// Observe reads the first m.N refs. An unreadable ref is not an error.
	Observe(m domain.Mirrors) ([domain.MaxPins]domain.Observed, error)
	// Advance moves p.Old to p.New if the ref still holds p.Old.
	Advance(p domain.Pin) domain.Outcome
	// Restore moves p.New back to p.Old if the ref still holds p.New.
	Restore(p domain.Pin) domain.Outcome
}

// Log is durable storage. After an error the write may or may not have happened.
type Log interface {
	// Save replaces the stored session.
	Save(s domain.Session) error
	// Append adds a record and syncs it. The log assigns Seq.
	Append(r domain.Record) error
	Load(id string) (domain.Journal, error)
}

// Files handles the manifest. After an error nothing has changed, except for RenameBack.
type Files interface {
	Observe(p domain.Paths) (domain.ManifestSeen, error)
	// Stage writes body to path, replacing any file there, and returns its digest.
	Stage(path, body string) (string, error)
	// Discard removes path. A missing file is not an error.
	Discard(path string) error
	Rename(from, to string) error
	// RenameBack undoes Rename(from, to): it moves to back to from.
	RenameBack(from, to string) error
}
