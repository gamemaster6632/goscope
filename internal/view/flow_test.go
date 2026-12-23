package view_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/local/goscope/internal/view"
)

func writeModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	return dir
}

func funcView(t *testing.T, p *view.Program, id string) view.FuncView {
	t.Helper()
	i := slices.IndexFunc(p.Funcs, func(f view.FuncView) bool { return f.ID == id })
	if i < 0 {
		t.Fatalf("no function %s in the view", id)
	}
	return p.Funcs[i]
}

const jobPorts = `package job

import "errors"

type Mode int

const (
	Slow Mode = iota
	Fast
	Turbo
)

type Plan struct {
	Audio, Power bool
	Mode         Mode
	Level        int
}

var ErrNothing = errors.New("nothing to do")

//goscope:port
type Audio interface {
	Apply(level int) error
	Restore(level int) error
}

//goscope:port
type Check interface {
	Run() error
}
`

// Every function reaches Check.Run only because a loop changes what the guard before it established.
const jobLoops = `package job

func AfterAnEarlierIteration(p, q Plan, check Check) error {
	plan := p
	if !plan.Audio {
		return ErrNothing
	}
	for i := 0; i < 3; i++ {
		if !plan.Audio {
			err := check.Run()
			if err != nil {
				return err
			}
		}
		plan = q
	}
	return nil
}

func AfterThePostStatement(p, q Plan, check Check) error {
	level := p.Level
	if level != 3 {
		return ErrNothing
	}
	for i := 0; i < 3; i, level = i+1, q.Level {
		if level != 3 {
			return ErrNothing
		}
	}
	if level != 3 {
		err := check.Run()
		if err != nil {
			return err
		}
	}
	return nil
}

func AfterTheRangeMovedOn(p Plan, levels [3]int, check Check) error {
	level := p.Level
	if level != 3 {
		return ErrNothing
	}
	for _, level = range levels {
		if level != 3 {
			err := check.Run()
			if err != nil {
				return err
			}
		}
	}
	return nil
}
`

// guarded is a function that applies a change under one condition and, once a later step has failed,
// takes it back under another.
type guarded struct {
	name    string
	setup   string // runs first
	apply   string // condition of the change
	between string // runs after the change
	restore string // condition of the compensation
	leaks   bool   // whether the change can stay in place without its compensation
}

func (g guarded) source() string {
	return fmt.Sprintf(`
func %s(p, q Plan, audio Audio, check Check) error {
	%s
	if %s {
		applyErr := audio.Apply(1)
		if applyErr != nil {
			return applyErr
		}
	}
	%s
	err := check.Run()
	if err != nil {
		if %s {
			undoErr := audio.Restore(1)
			if undoErr != nil {
				return undoErr
			}
		}
		return err
	}
	return nil
}
`, g.name, g.setup, g.apply, g.between, g.restore)
}

func TestLedgerFollowsGuards(t *testing.T) {
	const plan = "plan := p"
	cases := []guarded{
		{name: "SameGuard", apply: "p.Audio", restore: "p.Audio", leaks: false},
		{name: "OtherGuard", apply: "p.Audio", restore: "p.Power", leaks: true},
		{name: "OtherInput", apply: "p.Audio", restore: "q.Audio", leaks: true},
		{name: "DoubleNegation", apply: "!(!p.Audio)", restore: "p.Audio != false", leaks: false},
		{name: "SameConjunction", apply: "p.Audio && p.Power", restore: "p.Power && p.Audio", leaks: false},
		{name: "PartOfConjunction", apply: "p.Audio && p.Power", restore: "p.Audio", leaks: false},
		{name: "MoreThanTheGuard", apply: "p.Audio", restore: "p.Audio && p.Power", leaks: true},
		{name: "WeakerDisjunction", apply: "p.Audio", restore: "p.Power || p.Audio", leaks: false},
		{name: "OnlyOneLeft", setup: "if !p.Audio && !p.Power { return ErrNothing }", apply: "!p.Power", restore: "p.Audio", leaks: false},
		{name: "SameValue", apply: "p.Mode == Fast", restore: "Fast == p.Mode", leaks: false},
		{name: "NotAnotherValue", apply: "p.Mode == Fast", restore: "p.Mode != Slow", leaks: false},
		{name: "AnotherValue", apply: "p.Mode != Slow", restore: "p.Mode == Fast", leaks: true},
		{name: "SameOrder", apply: "p.Level > 3", restore: "!(p.Level <= 3)", leaks: false},
		{name: "NamedCondition", setup: "needed := p.Audio && p.Mode != Slow", apply: "needed", restore: "p.Audio", leaks: false},
		{name: "CopiedPlan", setup: plan, apply: "plan.Audio", restore: "plan.Audio", leaks: false},
		{name: "AssignedPlan", setup: plan, apply: "plan.Audio", between: "plan = q", restore: "plan.Audio", leaks: true},
		{name: "AssignedField", setup: plan, apply: "plan.Audio", between: "plan.Audio = q.Audio", restore: "plan.Audio", leaks: true},
		{name: "AssignedValue", setup: plan, apply: "plan.Mode == Fast", between: "plan.Mode = q.Mode", restore: "plan.Mode == Fast", leaks: true},
		{name: "AssignedInOneBranch", setup: plan, apply: "plan.Audio", between: "if q.Power { plan = q }", restore: "plan.Audio", leaks: true},
		{name: "AssignedOtherVariable", setup: plan + "\n\tother := q", apply: "plan.Audio", between: "other = p\n\tif other.Power { other = q }", restore: "plan.Audio", leaks: false},
		{name: "AssignedConstantTrue", setup: plan, apply: "plan.Audio", between: "plan.Audio = true", restore: "plan.Audio", leaks: false},
		{name: "AssignedConstantFalse", setup: plan, apply: "plan.Audio", between: "plan.Audio = false", restore: "plan.Audio", leaks: true},
		{name: "ComputedAgain", setup: "level := p.Level", apply: "level > 3", between: "level -= 2", restore: "level > 3", leaks: true},
		{name: "Counted", setup: "level := p.Level", apply: "level > 3", between: "level--", restore: "level > 3", leaks: true},
		{name: "AssignedInALoop", setup: plan, apply: "plan.Audio", between: "for i := 0; i < 3; i++ { plan.Audio = q.Audio }", restore: "plan.Audio", leaks: true},
		{name: "NamedBeforeAssignment", setup: "level := p.Level\n\thigh := level > 3", apply: "high", between: "level = q.Level", restore: "level > 3", leaks: true},
		{name: "Swapped", setup: "a, b := p.Audio, p.Power", apply: "a", between: "a, b = b, a", restore: "a || !b", leaks: true},
		{name: "ChangeIsRemembered", setup: "done := false", apply: "p.Audio", between: "if p.Audio { done = true }", restore: "done", leaks: false},
	}
	source := "package job\n"
	for _, c := range cases {
		source += c.source()
	}
	prog := observe(t, writeModule(t, map[string]string{
		"go.mod": "module example.com/job\n\ngo 1.24\n",
		".goscope.json": `{
			"logic_packages": ["job"],
			"ports": {
				"Audio.Apply": {"kind": "write", "outcome": "error"},
				"Audio.Restore": {"kind": "undo", "compensates": "Audio.Apply"},
				"Check.Run": {"kind": "read", "outcome": "error"}
			}
		}`,
		"job/ports.go": jobPorts,
		"job/job.go":   source,
		"job/loops.go": jobLoops,
	})).prog
	for _, name := range []string{"AfterAnEarlierIteration", "AfterThePostStatement", "AfterTheRangeMovedOn"} {
		if rows := funcView(t, prog, "job."+name).Failures; !slices.ContainsFunc(rows, func(r view.FailureRow) bool { return r.Step == "Check.Run" }) {
			t.Errorf("%s: a branch that a later iteration takes is pruned: %+v", name, rows)
		}
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			leaks, undone := 0, 0
			var rows []string
			for _, r := range funcView(t, prog, "job."+c.name).Failures {
				rows = append(rows, strings.Join([]string{r.ID, r.Step, r.Action, strings.Join(r.Committed, ","), r.Undo}, " | "))
				if r.Step != "Check.Run" || !slices.Contains(r.Committed, "Audio.Apply") {
					continue
				}
				if r.Undo == "NONE(Audio.Apply)" {
					leaks++
				} else {
					undone++
				}
			}
			if (leaks > 0) != c.leaks {
				t.Errorf("the change stays in place on %d rows, want any=%t:\n%s", leaks, c.leaks, strings.Join(rows, "\n"))
			}
			if undone == 0 && c.name != "AssignedConstantFalse" {
				t.Errorf("no row takes the change back:\n%s", strings.Join(rows, "\n"))
			}
		})
	}

	// The whole ledger of the plain case: what the guard rules out is gone, the rest is complete.
	var got []string
	for _, r := range funcView(t, prog, "job.SameGuard").Failures {
		got = append(got, strings.Join([]string{r.ID, r.Step, r.Action, strings.Join(r.Committed, ","), r.Undo}, " | "))
	}
	want := []string{
		"1.E | Audio.Apply | return applyErr |  | -",
		"2.E~1 | Check.Run | [unless p.Audio]; return err |  | -",
		"2.E~2 | Check.Run | [when p.Audio]; Audio.Restore(1); return err | Audio.Apply | Audio.Restore",
		"2.E+E | Check.Run then Audio.Restore | [when p.Audio]; Audio.Restore(1) FAILS; return undoErr | Audio.Apply | NONE(Audio.Apply)",
	}
	if !slices.Equal(got, want) {
		t.Errorf("SameGuard: got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

const sessionDomain = `package domain

type State int

const (
	StateIdle State = iota
	StateAudited
	StateOptimized
	StateRolledBack
)

type Session struct {
	State State
	Count int
}
`

const sessionPolicy = `package policy

import "example.com/session/domain"

func MarkAudited(s domain.Session) domain.Session {
	next := s
	next.State = domain.StateAudited
	return next
}

func Finish(s domain.Session, ok bool) domain.Session {
	next := s
	next.State = domain.StateRolledBack
	if ok {
		next.State = domain.StateOptimized
	}
	return next
}

func Touch(s domain.Session) domain.Session {
	next := s
	next.Count++
	return next
}

func Shift(s domain.Session, by int) domain.Session {
	next := s
	next.State = s.State + domain.State(by)
	return next
}
`

// Every function lists its matrix cells, from StateIdle to StateRolledBack.
const sessionFlow = `package flow

import (
	"errors"

	"example.com/session/domain"
	"example.com/session/policy"
)

var ErrState = errors.New("wrong state")

//goscope:port
type Store interface {
	Load(id string) (domain.Session, error)
	Save(s domain.Session) error
}

//goscope:port
type Bus interface {
	Send(text string) error
}

type Event interface{ isEvent() }

type Start struct{}
type Stop struct{ OK bool }

func (Start) isEvent() {}
func (Stop) isEvent()  {}

//goscope:transition Idle -> Audited
//cells StateAudited, reject, reject, StateAudited
func UndeclaredSource(s domain.Session) (domain.Session, error) {
	switch s.State {
	case domain.StateIdle, domain.StateRolledBack:
	case domain.StateAudited, domain.StateOptimized:
		return s, ErrState
	}
	return policy.MarkAudited(s), nil
}

//goscope:transition Idle -> Optimized
//cells StateAudited, reject, reject, reject
func ContradictedDirective(s domain.Session) (domain.Session, error) {
	if s.State != domain.StateIdle {
		return s, ErrState
	}
	return policy.MarkAudited(s), nil
}

//cells reject, unknown, unknown, unknown
func Undetermined(s domain.Session, by int) (domain.Session, error) {
	if s.State == domain.StateIdle {
		return s, ErrState
	}
	return policy.Shift(s, by), nil
}

//goscope:transition Idle -> Audited
//cells unknown (declared StateAudited), reject, reject, reject
func UndeterminedButDeclared(s domain.Session, by int) (domain.Session, error) {
	if s.State != domain.StateIdle {
		return s, ErrState
	}
	return policy.Shift(s, by), nil
}

//goscope:transition Idle -> Audited
//cells same (declared StateAudited), reject, reject, reject
func DeclaredButNeverDone(s domain.Session) (domain.Session, error) {
	if s.State != domain.StateIdle {
		return s, ErrState
	}
	return policy.Touch(s), nil
}

//goscope:transition Idle -> Audited
//cells StateAudited (declared), reject, reject, reject
func NothingToObserve(s domain.State, bus Bus) error {
	if s != domain.StateIdle {
		return ErrState
	}
	err := bus.Send("audited")
	return err
}

//cells same, StateOptimized|StateRolledBack, same, same
func OnlyFromAudited(s domain.Session, ok bool) domain.Session {
	if s.State == domain.StateAudited {
		return policy.Finish(s, ok)
	}
	return policy.Touch(s)
}

//cells reject(StateAudited), reject, reject, reject
func StoredBeforeRejecting(s domain.Session, store Store) (domain.Session, error) {
	if s.State != domain.StateIdle {
		return s, ErrState
	}
	marked := policy.MarkAudited(s)
	err := store.Save(marked)
	if err != nil {
		return s, err
	}
	return s, ErrState
}

//cells StateAudited, reject (default), reject (default), reject (default)
func Defaulted(s domain.Session) (domain.Session, error) {
	switch s.State {
	case domain.StateIdle:
		return policy.MarkAudited(s), nil
	default:
		return s, ErrState
	}
}

//cells StateAudited, UNHANDLED, UNHANDLED, UNHANDLED
func Unhandled(s domain.Session) domain.Session {
	next := s
	switch s.State {
	case domain.StateIdle:
		next = policy.MarkAudited(s)
	}
	return next
}

//cells reject, UNHANDLED(StateAudited), UNHANDLED(StateAudited), UNHANDLED(StateAudited)
func UnhandledButMoved(s domain.Session) (domain.Session, error) {
	switch s.State {
	case domain.StateIdle:
		return s, ErrState
	}
	return policy.MarkAudited(s), nil
}

//cells StateAudited, reject, reject, reject
func Loaded(store Store, id string) error {
	s, err := store.Load(id)
	if err != nil {
		return err
	}
	if s.State != domain.StateIdle {
		return ErrState
	}
	marked := policy.MarkAudited(s)
	saveErr := store.Save(marked)
	return saveErr
}

//cells(Start) StateAudited, reject, reject, reject
//cells(Stop) reject, StateOptimized|StateRolledBack, reject, reject
func Handle(s domain.Session, e Event) (domain.Session, error) {
	switch ev := e.(type) {
	case Start:
		if s.State != domain.StateIdle {
			return s, ErrState
		}
		return policy.MarkAudited(s), nil
	case Stop:
		if s.State != domain.StateAudited {
			return s, ErrState
		}
		return policy.Finish(s, ev.OK), nil
	}
	return s, ErrState
}

//cells StateOptimized|StateRolledBack (via StateAudited), reject, reject, reject
func StoredOnTheWay(s domain.Session, ok bool, store Store) (domain.Session, error) {
	if s.State != domain.StateIdle {
		return s, ErrState
	}
	marked := policy.MarkAudited(s)
	err := store.Save(marked)
	if err != nil {
		return policy.Finish(marked, false), nil
	}
	return policy.Finish(marked, ok), nil
}

// Route never looks at the state itself.
//
//cells(Start) StateOptimized|StateRolledBack (via StateAudited), reject, reject, reject
//cells(Stop) same, StateOptimized|StateRolledBack, same, same
func Route(s domain.Session, e Event, store Store) (domain.Session, error) {
	switch ev := e.(type) {
	case Start:
		next, err := StoredOnTheWay(s, true, store)
		return next, err
	case Stop:
		return OnlyFromAudited(s, ev.OK), nil
	}
	return s, ErrState
}

// RouteAgain hands the event on. Calls are not told which one it is, so its cells hold for both.
//
//cells(Start) StateOptimized|StateRolledBack|same (via StateAudited), StateOptimized|StateRolledBack, same, same
//cells(Stop) StateOptimized|StateRolledBack|same (via StateAudited), StateOptimized|StateRolledBack, same, same
func RouteAgain(s domain.Session, e Event, store Store) (domain.Session, error) {
	switch e.(type) {
	case Start, Stop:
	}
	next, err := Route(s, e, store)
	return next, err
}

// Count neither looks at the state nor calls anything that does.
func Count(s domain.Session, e Event) domain.Session {
	switch e.(type) {
	case Start:
		return policy.Touch(s)
	case Stop:
	}
	return s
}
`

func TestStateMatrixShowsWhatTheCodeDoes(t *testing.T) {
	want := make(map[string][]string) // by column
	var pending [][2]string
	for _, line := range strings.Split(sessionFlow, "\n") {
		if text, ok := strings.CutPrefix(line, "//cells"); ok {
			variant, cells, _ := strings.Cut(text, " ")
			pending = append(pending, [2]string{variant, cells})
		} else if text, ok := strings.CutPrefix(line, "func "); ok {
			name, _, _ := strings.Cut(text, "(")
			for _, p := range pending {
				want["flow."+name+p[0]] = strings.Split(p[1], ", ")
			}
			pending = nil
		}
	}
	if len(want) != 19 {
		t.Fatalf("the fixture lists %d columns", len(want))
	}

	prog := observe(t, writeModule(t, map[string]string{
		"go.mod":           "module example.com/session\n\ngo 1.24\n",
		".goscope.json":    `{"logic_packages": ["flow"], "pure_packages": ["policy"]}`,
		"domain/domain.go": sessionDomain,
		"policy/policy.go": sessionPolicy,
		"flow/flow.go":     sessionFlow,
	})).prog
	if len(prog.Matrices) != 1 {
		t.Fatalf("got %d matrices, want 1", len(prog.Matrices))
	}
	m := prog.Matrices[0]
	for name, cells := range want {
		at := slices.Index(m.Events, name)
		if at < 0 {
			t.Errorf("no column %s in %v", name, m.Events)
			continue
		}
		var got []string
		for i := range m.States {
			got = append(got, m.Cells[i][at])
		}
		if !slices.Equal(got, cells) {
			t.Errorf("%s: got  %s\n\twant %s", name, strings.Join(got, ", "), strings.Join(cells, ", "))
		}
	}
	if len(m.Events) != len(want) {
		t.Errorf("unexpected columns in %v", m.Events)
	}
}
