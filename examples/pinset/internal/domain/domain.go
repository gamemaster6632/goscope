// Package domain holds the values shared by every pinset package. A pinset session promotes one
// tested release across up to MaxPins local Git mirrors and then publishes a manifest naming it.
package domain

// MaxPins bounds a batch, so the logic kernel can walk it with a constant-bounded loop.
const MaxPins = 8

// OID is a full hexadecimal Git object id. Empty means that the ref does not exist.
type OID string

// PinState is the lifecycle of one session.
type PinState int

const (
	StateIdle PinState = iota
	StatePlanned
	StateApplying
	StateVerifying
	StateCommitted
	StateReverting
	StateRolledBack
	// StateInDoubt means that evidence is missing; Recover may still settle it.
	StateInDoubt
	// StateQuarantined means that evidence contradicts the session; only a person may clear it.
	StateQuarantined
)

// Outcome is the result of moving a ref. The constants must keep the suffixes Done, Rejected and
// Unknown: goscope v0.6 recognizes a three-valued result by them and says nothing when it does not
// (bug 6 in DOGFOOD_FEEDBACK.md).
type Outcome int

const (
	OutcomeDone Outcome = iota
	OutcomeRejected
	// OutcomeUnknown means that the ref may or may not have moved, e.g. after a timeout.
	OutcomeUnknown
)

// Cause says why a session left the normal course.
type Cause int

const (
	CauseNone Cause = iota
	CauseRefused
	CauseUncertain
	CauseUnreadable
	CauseForeign
	CauseTorn
	CauseLogFailed
	CauseManifestFailed
	CauseUndoFailed
	CauseAborted
)

// Mirrors names the repositories of a batch. Only the first N entries of Repos are used.
type Mirrors struct {
	Repos [MaxPins]string
	Ref   string
	N     int
}

// Pin is one ref to move from Old to New.
type Pin struct {
	Repo string
	Ref  string
	Old  OID
	New  OID
}

// Observed is what a mirror's ref holds. OID is meaningless unless Readable.
type Observed struct {
	OID      OID
	Readable bool
}

// Paths locates the manifest. Backup must be unique to the session: promotion refuses to start
// when the file already exists, because an old backup would look like foreign evidence.
type Paths struct {
	Live   string
	Staged string
	Backup string
}

// ManifestSeen holds the digest of each manifest file. Empty means that the file is absent.
type ManifestSeen struct {
	Live   string
	Staged string
	Backup string
}

// Session is everything a promotion needs to resume after a crash, apart from the journal. An empty
// OldDigest means that no manifest was live before.
type Session struct {
	ID        string
	State     PinState
	Cause     Cause
	Mirrors   Mirrors
	Pins      [MaxPins]Pin
	Paths     Paths
	OldDigest string
	NewDigest string
}

// Event is the sealed sum of the commands that a session accepts.
type Event interface{ isEvent() }

// EvPlan records the current refs, stages the new manifest, and opens a session.
type EvPlan struct {
	ID      string
	Mirrors Mirrors
	Target  OID
	Paths   Paths
}

// EvPromote moves every pin and publishes the manifest.
type EvPromote struct{}

// EvRecover settles a session that a crash or a missing answer interrupted.
type EvRecover struct{}

// EvAbort drops a planned session, or a quarantined one if Acknowledge is set. It never moves refs.
type EvAbort struct{ Acknowledge bool }

// EvInspect re-reads the refs of a session without changing anything.
type EvInspect struct{}

func (EvPlan) isEvent()    {}
func (EvPromote) isEvent() {}
func (EvRecover) isEvent() {}
func (EvAbort) isEvent()   {}
func (EvInspect) isEvent() {}
