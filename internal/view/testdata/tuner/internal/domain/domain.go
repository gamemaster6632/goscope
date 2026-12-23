package domain

type State int

const (
	StateIdle State = iota
	StateAudited
	StateOptimized
	StateRolledBack
)

type ApplyOutcome int

const (
	ApplyDone ApplyOutcome = iota
	ApplyRejected
	ApplyUnknown
)

// ItemList is an opaque immutable wrapper passed through the logic kernel.
//
//goscope:immutable
type ItemList struct {
	items []int
}

type Snapshot struct {
	Items          ItemList
	Score          int
	NeedsPrimary   bool
	NeedsSecondary bool
	Elevated       bool
}

type PrimaryPatch struct{ Level int }
type SecondaryPatch struct{ Level int }

type Plan struct {
	ScoreBefore    int
	NeedsPrimary   bool
	NeedsSecondary bool
	Primary        PrimaryPatch
	Secondary      SecondaryPatch
}

type Session struct {
	ID       string
	State    State
	Snapshot Snapshot
	Plan     Plan
	BackupID string
}

type ExportResult struct {
	Path      string
	ByteCount int
}
