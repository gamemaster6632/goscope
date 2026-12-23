package view_test

import (
	"slices"
	"strings"
	"testing"
)

const txnConfig = `{
  "logic_packages": ["txn"],
  "ports": {
    "Store.Apply": {"kind": "external", "outcome": "three_valued"},
    "Store.Revert": {"kind": "undo", "compensates": "Store.Apply"},
    "Store.Rename": {"kind": "write", "outcome": "error"},
    "Store.RenameBack": {"kind": "undo", "compensates": "Store.Rename"},
    "Store.Commit": {"kind": "write", "outcome": "error"},
    "Store.Note": {"kind": "write", "outcome": "error"},
    "Stock.Reserve": {"kind": "write", "outcome": "error"},
    "Stock.Release": {"kind": "undo", "compensates": "Stock.Reserve"},
    "Refs.Advance": {"kind": "external", "outcome": "three_valued"},
    "Refs.Restore": {"kind": "undo", "compensates": "Refs.Advance", "outcome": "three_valued"}
  }
}`

const txnTypes = `package txn

import "errors"

type Outcome int

const (
	OutcomeDone Outcome = iota
	OutcomeRejected
	OutcomeUnknown
)

type State int

const (
	StateReady State = iota
	StateApplied
	StateInDoubt
	StateQuarantined
)

type Store interface {
	Apply(i int) Outcome
	Revert(i int) error
	Rename(from, to string) error
	RenameBack(from, to string) error
	Commit() error
	Note(text string) error
}

type Stock interface {
	Reserve(sku string) (string, error)
	Release(hold string) error
}

type Refs interface {
	Advance(i int) Outcome
	Restore(i int) Outcome
}

var (
	ErrRejected = errors.New("rejected")
	ErrInDoubt  = errors.New("in doubt")
	ErrState    = errors.New("wrong state")
)
`

// Every function lists its whole ledger: id | committed | unknown | undo | flags.
const txnFlow = `package txn

//row 1.E |  |  | - |
//row 2.E | Store.Rename |  | NONE(Store.Rename) |
//row 3.E | Store.Rename |  | Store.RenameBack; NONE(Store.Rename("live", "backup")) |
//row 3.E+E | Store.Rename | Store.RenameBack | NONE(Store.Rename) |
func UndoesOneOfTwo(st Store) error {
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

//row 1.E |  |  | - |
//row 2.E | Store.Rename |  | Store.RenameBack |
//row 2.E+E | Store.Rename | Store.RenameBack | NONE(Store.Rename) |
func UndoesTheSameValues(from, to string, st Store) error {
	err := st.Rename(from, to)
	if err != nil {
		return err
	}
	source, target := from, to
	err = st.Commit()
	if err != nil {
		uerr := st.RenameBack(source, target)
		if uerr != nil {
			return uerr
		}
		return err
	}
	return nil
}

//row 1.E |  |  | - |
//row 2.E | Store.Rename |  | Store.RenameBack; NONE(Store.Rename) |
//row 2.E+E | Store.Rename | Store.RenameBack | NONE(Store.Rename) |
func UndoesAnotherValue(a, b string, st Store) error {
	path := a
	err := st.Rename(path, "live")
	if err != nil {
		return err
	}
	path = b
	err = st.Commit()
	if err != nil {
		uerr := st.RenameBack(path, "live")
		if uerr != nil {
			return uerr
		}
		return err
	}
	return nil
}

//row 1.E |  |  | - |
//row 2.E | Stock.Reserve |  | NONE(Stock.Reserve) |
//row 3.E | Stock.Reserve |  | Stock.Release; NONE(Stock.Reserve("a")) |
//row 3.E+E | Stock.Reserve | Stock.Release | NONE(Stock.Reserve) |
func ReleasesOneOfTwo(stock Stock, st Store) error {
	_, err := stock.Reserve("a")
	if err != nil {
		return err
	}
	second, err := stock.Reserve("b")
	if err != nil {
		return err
	}
	err = st.Commit()
	if err != nil {
		uerr := stock.Release(second)
		if uerr != nil {
			return uerr
		}
		return err
	}
	return nil
}

//row 1.R | Store.Apply (prior iterations) |  | Store.Revert; NONE(Store.Apply (prior iterations)) |
//row 1.U | Store.Apply (prior iterations) | Store.Apply | Store.Revert; NONE(Store.Apply (prior iterations)) |
//row 1.R+E | Store.Apply (prior iterations) | Store.Revert | NONE(Store.Apply (prior iterations)) |
//row 1.U+E | Store.Apply (prior iterations) | Store.Apply,Store.Revert | NONE(Store.Apply (prior iterations)) |
func RevertsOnlyTheCurrentStep(st Store) error {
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

// The second row is the loop that runs zero times, which the ledger model does not relate to the
// number of earlier iterations.
//
//row 1.R~1 | Store.Apply (prior iterations) |  | Store.Revert |
//row 1.R~2 | Store.Apply (prior iterations) |  | NONE(Store.Apply (prior iterations)) |
//row 1.U | Store.Apply (prior iterations) | Store.Apply | NONE(Store.Apply (prior iterations)) |
//row 1.R+E | Store.Apply (prior iterations) | Store.Revert | NONE(Store.Apply (prior iterations)) |
func RevertsEveryEarlierStep(st Store) error {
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

//row 1.R~1 | Store.Apply (prior iterations) |  | Store.Revert; NONE(Store.Apply (prior iterations)) |
//row 1.R~2 | Store.Apply (prior iterations) |  | NONE(Store.Apply (prior iterations)) |
//row 1.U | Store.Apply (prior iterations) | Store.Apply | NONE(Store.Apply (prior iterations)) |
//row 1.R+E | Store.Apply (prior iterations) | Store.Revert | NONE(Store.Apply (prior iterations)) |
func RevertsTheFirstStepRepeatedly(st Store) error {
	for i := 0; i < 4; i++ {
		out := st.Apply(i)
		if out == OutcomeUnknown {
			return ErrInDoubt
		}
		if out == OutcomeRejected {
			for j := 0; j < i; j++ {
				err := st.Revert(0)
				if err != nil {
					return err
				}
			}
			return ErrRejected
		}
	}
	return nil
}

// Nothing runs after the note but the return, so the commit cannot fail after it.
//
//row 1.R | Store.Apply (prior iterations) |  | NONE(Store.Apply (prior iterations)) | CONTINUES(Store.Note)
//row 1.U | Store.Apply (prior iterations) | Store.Apply | NONE(Store.Apply (prior iterations)) | CONTINUES(Store.Note)
//row 3.E | Store.Apply (prior iterations) |  | NONE(Store.Apply (prior iterations)) |
func NotesOnlyBeforeReturning(st Store) error {
	for i := 0; i < 4; i++ {
		out := st.Apply(i)
		if out != OutcomeDone {
			err := st.Note("stopped")
			if err != nil {
				return err
			}
			return ErrRejected
		}
	}
	err := st.Commit()
	return err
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

//row 1.E |  |  | - |
//row 2.E~1 | Store.Rename |  | NONE(Store.Rename) |
//row 2.E~2 | Store.Rename |  | Store.RenameBack |
//row 2.E+E | Store.Rename | Store.RenameBack | NONE(Store.Rename) |
func UndoesInACalleeSometimes(dirty bool, st Store) error {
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

//row 1.E |  |  | - |
//row 2.E | Store.Rename |  | Store.RenameBack |
//row 2.E+E | Store.Rename | Store.RenameBack | NONE(Store.Rename) |
func UndoesInACalleeAlways(st Store) error {
	err := st.Rename("a", "b")
	if err != nil {
		return err
	}
	err = st.Commit()
	if err != nil {
		uerr := undoIf(true, st)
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

//row 1.R |  |  | - |
//row 1.U |  | Store.Apply | - | CONTINUES(Store.Commit)
//row 2.E | Store.Apply |  | NONE(Store.Apply) |
func GoesOnAfterParking(st Store) (State, error) {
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

//row 1.R |  |  | - |
//row 1.U |  | Refs.Advance | - |
//row 2.E | Refs.Advance |  | Refs.Restore |
//row 2.E+R | Refs.Advance |  | NONE(Refs.Advance) |
//row 2.E+U | Refs.Advance | Refs.Restore | NONE(Refs.Advance) |
func UndoHasThreeOutcomes(r Refs, st Store) error {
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

// The callee cannot refuse here, but what it calls can.
//
//row 1.R |  |  | - |
//row 1.U |  | Store.Apply | - |
func CannotBeRefused(s State, st Store) (State, error) {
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

//row 1.E |  |  | - |
func HearsOfItThroughTheState(st Store) State {
	next := commitOrPark(StateApplied, st)
	return next
}

//row 1.R |  |  | - | SWALLOWED
//row 1.U |  | Store.Apply | - | SWALLOWED,UNKNOWN-IGNORED
func ReportsSuccessAnyway(st Store) (State, error) {
	out := st.Apply(0)
	if out == OutcomeDone {
		return StateApplied, nil
	}
	return StateApplied, nil
}

//row 1.R |  |  | - |
//row 1.U |  | Store.Apply | - | SWALLOWED,CONTINUES(Store.Rename),UNKNOWN-IGNORED
//row 2.E | Store.Apply |  | NONE(Store.Apply) |
func TakesUnknownForDone(st Store) (State, error) {
	out := st.Apply(0)
	if out == OutcomeRejected {
		return StateReady, ErrRejected
	}
	err := st.Rename("a", "b")
	if err != nil {
		return StateInDoubt, err
	}
	return StateApplied, nil
}

//row 1.R |  |  | - | SWALLOWED
//row 1.U |  | Store.Apply | - |
func KeepsQuietAboutRejection(s State, st Store) (State, error) {
	if s != StateReady {
		return s, ErrState
	}
	out := st.Apply(0)
	switch out {
	case OutcomeDone:
		return StateApplied, nil
	case OutcomeRejected:
		return s, nil
	case OutcomeUnknown:
		return StateInDoubt, nil
	}
	return s, ErrState
}
`

// TestLedgerIsSound asserts whole ledgers, so that neither a missing nor an impossible row passes.
func TestLedgerIsSound(t *testing.T) {
	want := make(map[string][]string)
	var pending []string
	for _, line := range strings.Split(txnFlow, "\n") {
		if row, ok := strings.CutPrefix(line, "//row "); ok {
			pending = append(pending, row)
		} else if text, ok := strings.CutPrefix(line, "func "); ok {
			name, _, _ := strings.Cut(text, "(")
			if len(pending) > 0 {
				want["txn."+name] = pending
			}
			pending = nil
		}
	}
	s := observe(t, writeModule(t, map[string]string{
		"go.mod": "module example.com/bank\n\ngo 1.24\n", ".goscope.json": txnConfig, "txn/types.go": txnTypes, "txn/flow.go": txnFlow,
	}))
	if len(s.kernel) != 0 || len(s.prog.Errors) != 0 {
		t.Fatalf("the fixture must pass check, or its ledgers prove nothing: %v %v", s.kernel, s.prog.Errors)
	}
	if len(want) != 17 {
		t.Fatalf("the fixture lists %d ledgers", len(want))
	}
	for id, rows := range want {
		var got []string
		for _, r := range funcView(t, s.prog, id).Failures {
			got = append(got, strings.TrimSpace(strings.Join([]string{r.ID, strings.Join(r.Committed, ","), strings.Join(r.Unknown, ","), r.Undo, strings.Join(r.Flags, ",")}, " | ")))
		}
		if !slices.Equal(got, rows) {
			t.Errorf("%s:\ngot\n  %s\nwant\n  %s", id, strings.Join(got, "\n  "), strings.Join(rows, "\n  "))
		}
	}

	// A failure inside a callee is named by the call and by the operation, and shows where it leads.
	steps := map[string]string{
		"txn.CannotBeRefused":          "txn.onlyReady > Store.Apply | return next, nil => StateQuarantined",
		"txn.HearsOfItThroughTheState": "txn.commitOrPark > Store.Commit | return next => StateQuarantined",
		"txn.GoesOnAfterParking":       "txn.park > Store.Apply | return next, err",
	}
	for id, first := range steps {
		if r := funcView(t, s.prog, id).Failures[0]; r.Step+" | "+r.Action != first {
			t.Errorf("%s: the first failure reads %q, want %q", id, r.Step+" | "+r.Action, first)
		}
	}
	second := funcView(t, s.prog, "txn.UndoesInACalleeSometimes").Failures[3]
	if second.Step != "Store.Commit then txn.undoIf > Store.RenameBack" || !slices.Equal(second.Residue, []string{"Store.Rename"}) {
		t.Errorf("the undo that fails in the callee reads %q, residue %v", second.Step, second.Residue)
	}
	for id, undos := range map[string][]string{"txn.undoIf": {"Store.RenameBack"}, "txn.UndoesInACalleeSometimes": {}} {
		if got := funcView(t, s.prog, id).ConditionalUndo; !slices.Equal(got, undos) {
			t.Errorf("%s: conditional undos %v, want %v", id, got, undos)
		}
	}
}
