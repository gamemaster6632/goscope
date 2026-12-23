package domain

// Wave 2 owner: astra6.3

// ManifestIndex is the Record.Index of a step that concerns no pin.
const ManifestIndex = -1

// Op is one journaled step.
type Op int

const (
	OpAdvance   Op = iota // pin Old -> New
	OpRestore             // pin New -> Old
	OpBackup              // live -> backup
	OpPublish             // staged -> live
	OpUnpublish           // live -> staged
	OpUnbackup            // backup -> live
	OpCommit
	OpRollback
)

// Mark is what is known about a step. An Intent is durable before the step may take effect.
type Mark int

const (
	MarkIntent Mark = iota
	MarkAck
	MarkRefused
	MarkUncertain
)

// Record is one journal entry. The log assigns Seq; writers leave it 0.
type Record struct {
	SessionID string
	Seq       int
	Op        Op
	Index     int
	Mark      Mark
}

// Trace condenses the records about one pin, or about the manifest.
type Trace struct {
	Dir    Op // the latest step
	Intent bool
	Ack    bool
	Torn   bool // the journal is damaged or contradicts itself
}

// Journal is the ordered record of one session.
//
//goscope:immutable
type Journal struct {
	records []Record
	torn    bool
}

// NewJournal copies the records. torn says that the stored journal was damaged.
func NewJournal(records []Record, torn bool) Journal {
	return Journal{records: append([]Record(nil), records...), torn: torn}
}

// Len returns the number of records.
func (j Journal) Len() int { return len(j.records) }

// At returns record i, which must be in [0, Len).
func (j Journal) At(i int) Record { return j.records[i] }

// Torn reports whether the stored journal was damaged.
func (j Journal) Torn() bool { return j.torn }
