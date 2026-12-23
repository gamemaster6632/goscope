// Package txn holds one minimal function per goscope v0.6 bug listed in DOGFOOD_FEEDBACK.md. All of
// it passes `goscope check`. audit/v06_bugs_test.go asserts what the ledger says about it today.
package txn

import "errors"

type Outcome int

const (
	OutcomeDone Outcome = iota
	OutcomeRejected
	OutcomeUnknown
)

// Result is a three-valued outcome whose success is not called Done.
type Result int

const (
	ResultCommitted Result = iota
	ResultRejected
	ResultUnknown
)

type State int

const (
	StateReady State = iota
	StateApplied
	StateQuarantined
)

type Store interface {
	Apply(i int) Outcome
	Revert(i int) error
	Probe(i int) (Outcome, error)
	Rename(from, to string) error
	RenameBack(from, to string) error
	Commit() error
}

type Refs interface {
	Advance(i int) Outcome
	Restore(i int) Outcome
}

type Renamed interface{ Apply(i int) Result }

var (
	ErrRejected = errors.New("rejected")
	ErrInDoubt  = errors.New("in doubt")
	ErrState    = errors.New("wrong state")
)

// Bug1TwoRenames undoes one of two renames. The live file stays in backup.
func Bug1TwoRenames(st Store) error {
	err := st.Rename("live", "backup")
	if err != nil {
		return err
	}
	err = st.Rename("staged", "live")
	if err != nil {
		return err
	}
	err = st.Commit()
	if err != nil {
		uerr := st.RenameBack("staged", "live")
		if uerr != nil {
			return uerr
		}
		return err
	}
	return nil
}

// Bug2RevertsOnlyCurrent leaves steps 0..i-1 applied.
func Bug2RevertsOnlyCurrent(st Store) error {
	for i := 0; i < 4; i++ {
		out := st.Apply(i)
		if out != OutcomeDone {
			err := st.Revert(i)
			if err != nil {
				return err
			}
			return ErrRejected
		}
	}
	return nil
}

// Bug2FullReverse is correct: it reverts every earlier step.
func Bug2FullReverse(st Store) error {
	for i := 0; i < 4; i++ {
		out := st.Apply(i)
		if out == OutcomeUnknown {
			return ErrInDoubt
		}
		if out == OutcomeRejected {
			for j := 0; j < i; j++ {
				err := st.Revert(j)
				if err != nil {
					return err
				}
			}
			return ErrRejected
		}
	}
	return nil
}

func undoIf(dirty bool, st Store) error {
	if dirty {
		err := st.RenameBack("a", "b")
		if err != nil {
			return err
		}
	}
	return nil
}

// Bug3ConditionalUndo leaves the rename in place when dirty is false or when the undo fails.
func Bug3ConditionalUndo(dirty bool, st Store) error {
	err := st.Rename("a", "b")
	if err != nil {
		return err
	}
	err = st.Commit()
	if err != nil {
		uerr := undoIf(dirty, st)
		if uerr != nil {
			return uerr
		}
		return err
	}
	return nil
}

func park(st Store) (State, error) {
	out := st.Apply(0)
	switch out {
	case OutcomeDone:
		return StateApplied, nil
	case OutcomeRejected:
		return StateReady, ErrRejected
	case OutcomeUnknown:
		return StateQuarantined, nil
	}
	return StateReady, ErrState
}

// Bug4HiddenUnknown goes on after park, which may have left Apply unknown.
func Bug4HiddenUnknown(st Store) (State, error) {
	next, err := park(st)
	if err != nil {
		return next, err
	}
	cerr := st.Commit()
	if cerr != nil {
		return next, cerr
	}
	return next, nil
}

// Bug5Reprobe asks again after Unknown. The probe may answer Rejected, Unknown, or fail.
func Bug5Reprobe(st Store) (State, error) {
	out := st.Apply(0)
	switch out {
	case OutcomeDone:
		return StateApplied, nil
	case OutcomeRejected:
		return StateReady, ErrRejected
	case OutcomeUnknown:
	}
	seen, err := st.Probe(0)
	if err != nil {
		return StateQuarantined, err
	}
	switch seen {
	case OutcomeDone:
		return StateApplied, nil
	case OutcomeRejected:
		return StateReady, ErrRejected
	case OutcomeUnknown:
	}
	return StateQuarantined, ErrInDoubt
}

// Bug5TwoUndos attempts both undos whatever the first one says. Both may fail.
func Bug5TwoUndos(st Store) error {
	err := st.Rename("a", "b")
	if err != nil {
		return err
	}
	out := st.Apply(0)
	if out != OutcomeDone {
		return ErrRejected
	}
	err = st.Commit()
	if err != nil {
		first := st.Revert(0)
		second := st.RenameBack("a", "b")
		return errors.Join(err, first, second)
	}
	return nil
}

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

// Bug7UndoOutcome compensates with an operation that can be rejected or end unknown.
func Bug7UndoOutcome(r Refs, st Store) error {
	out := r.Advance(0)
	if out != OutcomeDone {
		return ErrRejected
	}
	err := st.Commit()
	if err != nil {
		back := r.Restore(0)
		if back != OutcomeDone {
			return ErrInDoubt
		}
		return err
	}
	return nil
}

func onlyReady(s State, st Store) (State, error) {
	if s != StateReady {
		return s, ErrState
	}
	out := st.Apply(0)
	if out != OutcomeDone {
		return StateQuarantined, nil
	}
	return StateApplied, nil
}

// Bug8ImpossibleError calls onlyReady in the one state in which it cannot fail.
func Bug8ImpossibleError(s State, st Store) (State, error) {
	if s != StateReady {
		return s, ErrState
	}
	next, err := onlyReady(s, st)
	if err != nil {
		return s, err
	}
	return next, nil
}

func commitOrPark(s State, st Store) State {
	err := st.Commit()
	if err != nil {
		return StateQuarantined
	}
	return s
}

// Bug9SilentCallee calls a function that reports a failed write only through the state.
func Bug9SilentCallee(st Store) State {
	next := commitOrPark(StateApplied, st)
	return next
}
