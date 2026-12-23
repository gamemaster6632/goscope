// Package txn holds bug 6 of DOGFOOD_FEEDBACK.md: a three_valued port that goscope cannot follow.
// `goscope check` has to reject it.
package txn

import "errors"

// Result is a three-valued outcome whose success is not called Done.
type Result int

const (
	ResultCommitted Result = iota
	ResultRejected
	ResultUnknown
)

type Renamed interface{ Apply(i int) Result }

var (
	ErrRejected = errors.New("rejected")
	ErrInDoubt  = errors.New("in doubt")
)

// Bug6RenamedSuccess has two failure outcomes. goscope does not recognize Result.
func Bug6RenamedSuccess(r Renamed) error {
	out := r.Apply(0)
	switch out {
	case ResultCommitted:
		return nil
	case ResultRejected:
		return ErrRejected
	case ResultUnknown:
	}
	return ErrInDoubt
}
