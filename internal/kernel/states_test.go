package kernel_test

import (
	"go/ast"
	"go/types"
	"slices"
	"strings"
	"testing"

	"github.com/local/goscope/internal/guard"
	"github.com/local/goscope/internal/kernel"
)

const stateDomain = `package domain

type State int

const (
	Idle State = iota
	Audited
	Optimized
	RolledBack
)

// Stage has more members than the analysis follows iterations of a loop.
type Stage int

const (
	S0 Stage = iota
	S1
	S2
	S3
	S4
	S5
	S6
	S7
)

type Doc struct {
	State State
	N     int
}

type Move struct {
	From, To State
}

type Change struct {
	Old, New Doc
}
`

const statePolicy = `package policy

import "example.com/k/domain"

func New(n int) domain.Doc { return domain.Doc{State: domain.Idle, N: n} }

func Mark(d domain.Doc) domain.Doc {
	next := d
	next.State = domain.Audited
	next.N = 1
	return next
}

func MarkCounted(d domain.Doc) (domain.Doc, int) { return Mark(d), d.N }

func Keep(d domain.Doc) domain.Doc {
	next := d
	next.N = 2
	return next
}

func Next(s domain.State) domain.State {
	switch s {
	case domain.Idle, domain.RolledBack:
		return domain.Audited
	case domain.Audited:
		return domain.Optimized
	case domain.Optimized:
		return domain.RolledBack
	}
	return s
}

func Finish(d domain.Doc, ok bool) domain.Doc {
	next := d
	next.State = domain.RolledBack
	if ok {
		next.State = domain.Optimized
	}
	return next
}

func Bump(d domain.Doc) domain.Doc {
	next := d
	next.State = d.State + 1
	return next
}

func Last(d domain.Doc, all []domain.State) domain.Doc {
	next := d
	for _, s := range all {
		next.State = s
	}
	return next
}

func Walk(s domain.State, n int) domain.State {
	out := s
	for i := 0; i < n; i++ {
		out = Next(out)
	}
	return out
}

func After(s domain.Stage) domain.Stage {
	switch s {
	case domain.S0:
		return domain.S1
	case domain.S1:
		return domain.S2
	case domain.S2:
		return domain.S3
	case domain.S3:
		return domain.S4
	case domain.S4:
		return domain.S5
	case domain.S5:
		return domain.S6
	case domain.S6, domain.S7:
		return domain.S7
	}
	return s
}

func Countdown(d domain.Doc, n int) domain.Doc {
	if n == 0 {
		return d
	}
	return Countdown(d, n-1)
}

type Problem struct{ Text string }

func (p *Problem) Error() string { return p.Text }

func Check(d domain.Doc) *Problem { return nil }
`

// Every function says what it does to the state it receives, for all states or one by one: the states
// it writes, whether it may hand on the received one (same), one that the code does not determine
// (unknown), or one that a port chose (external). A function that never succeeds does nothing.
const stateMoves = `package flow

import (
	"errors"

	"example.com/k/domain"
	"example.com/k/policy"
)

var ErrState = errors.New("wrong state")

//goscope:port
type Store interface {
	Load(id string) (domain.Doc, error)
	Save(d domain.Doc) error
}

//want Audited
func Delegates(d domain.Doc) domain.Doc { return policy.Mark(d) }

//want Audited
func DelegatesTwice(d domain.Doc) domain.Doc {
	marked, _ := policy.MarkCounted(d)
	return policy.Keep(marked)
}

//want same
func Keeps(d domain.Doc) domain.Doc { return policy.Keep(d) }

//want Idle=Audited Audited=Optimized Optimized=RolledBack RolledBack=Audited
func PicksTheNextState(d domain.Doc) domain.Doc {
	next := d
	next.State = policy.Next(d.State)
	return next
}

//want Idle=Audited Audited=Optimized Optimized=RolledBack RolledBack=Audited
func ReturnsTheStateAlone(s domain.State) domain.State { return policy.Next(s) }

//want Optimized
func PassesAConstantFlag(d domain.Doc) domain.Doc { return policy.Finish(d, true) }

//want Optimized|RolledBack
func PassesAnOpenFlag(d domain.Doc, ok bool) domain.Doc { return policy.Finish(d, ok) }

//want unknown
func Computes(d domain.Doc) domain.Doc { return policy.Bump(d) }

//want unknown|same
func ReadsASlice(d domain.Doc, all []domain.State) domain.Doc { return policy.Last(d, all) }

//want 9
func LeavesTheEnum(d domain.Doc) domain.Doc {
	next := d
	next.State = domain.State(9)
	return next
}

//want Audited|Optimized|RolledBack|same
func LoopsToAFixpoint(d domain.Doc, n int) domain.Doc {
	next := d
	next.State = policy.Walk(d.State, n)
	return next
}

//want S0=S1|S2|S3|S4|S5|unknown|same S5=S6|S7|same S7=S7|same
func LoopsTooFar(s domain.Stage, n int) domain.Stage {
	out := s
	for i := 0; i < n; i++ {
		out = policy.After(out)
	}
	return out
}

//want Idle=Audited Audited=none Optimized=none RolledBack=none
func Rejects(d domain.Doc) (domain.Doc, error) {
	if d.State != domain.Idle {
		return d, ErrState
	}
	return policy.Mark(d), nil
}

//want Audited
func StoresAndThenRejects(d domain.Doc, store Store) (domain.Doc, error) {
	marked := policy.Mark(d)
	err := store.Save(marked)
	if err != nil {
		return d, err
	}
	return d, ErrState
}

//want Idle=Audited Audited=same Optimized=same RolledBack=same
func TestsTheSameStateAgain(d domain.Doc) domain.Doc {
	if d.State == domain.Idle {
		return policy.Mark(d)
	}
	next := d
	if d.State == domain.Idle {
		next.State = domain.RolledBack
	}
	return next
}

//want Idle=Optimized Audited=same Optimized=same RolledBack=same
func TestsAReplacedState(d domain.Doc) domain.Doc {
	next := d
	if next.State == domain.Idle {
		next.State = domain.Audited
	}
	if next.State == domain.Audited && d.State == domain.Idle {
		next.State = domain.Optimized
	}
	return next
}

//want Idle=Audited|same Audited=same Optimized=same RolledBack=same
func MergesBranches(d domain.Doc, ok bool) domain.Doc {
	next := d
	if ok {
		if d.State == domain.Idle {
			next.State = domain.Audited
		}
	}
	return next
}

//want Audited|same
func JoinsLimitsOfAnInput(d domain.Doc, n int, ok bool) domain.Doc {
	next := d
	if ok {
		if n == 1 {
			return next
		}
	}
	if n == 1 {
		next.State = domain.Audited
	}
	return next
}

//want Audited|same
func JoinsGuardsOfALocal(d domain.Doc, n int, ok bool) domain.Doc {
	next := d
	twice := n * 2
	if ok {
		if twice == 2 || twice == 4 {
			return next
		}
	}
	if twice == 2 {
		next.State = domain.Audited
	}
	return next
}

//want unknown
func FallsThrough(d domain.Doc) domain.Doc {
	next := d
	switch d.State {
	case domain.Idle:
		next.State = domain.Audited
		fallthrough
	case domain.Audited, domain.Optimized, domain.RolledBack:
		next.State = domain.Optimized
	}
	return next
}

//want none
func NilPointerIsAnError(d domain.Doc) (domain.Doc, error) { return policy.Mark(d), policy.Check(d) }

//want Optimized|same
func NilPointerInAnInterface(d domain.Doc) domain.Doc {
	var err error = policy.Check(d)
	next := d
	if err != nil {
		next.State = domain.Optimized
	}
	return next
}

//want Idle=Audited Audited=none Optimized=none RolledBack=none
func Loads(store Store, id string) (domain.Doc, error) {
	d, err := store.Load(id)
	if err != nil {
		return d, err
	}
	if d.State != domain.Idle {
		return d, ErrState
	}
	return policy.Mark(d), nil
}

//want external
func HandsOnAnotherDocument(d domain.Doc, store Store) (domain.Doc, error) {
	other, err := store.Load("other")
	if err != nil {
		return d, err
	}
	return other, nil
}

//want Idle=Audited Audited=none Optimized=none RolledBack=none
func RecordsTheMove(s domain.State) (domain.Move, error) {
	if s != domain.Idle {
		return domain.Move{From: s, To: s}, ErrState
	}
	return domain.Move{From: s, To: domain.Audited}, nil
}

//want Audited
func RecordsBothDocuments(d domain.Doc) domain.Change { return domain.Change{Old: d, New: policy.Mark(d)} }

//want unknown|same
func Recurses(d domain.Doc, n int) domain.Doc { return policy.Countdown(d, n) }

//want unknown
func Defers(d domain.Doc) domain.Doc {
	next := d
	defer func() { next.N = 3 }()
	return next
}
`

// Every function lists the findings its transition directive must cause, and no others may appear.
const stateDirectives = `package flow

import (
	"example.com/k/domain"
	"example.com/k/policy"
)

//goscope:transition Idle -> Audited
//finds RestartsUndeclared accepts undeclared source state RolledBack and moves it to Audited (add it to //goscope:transition, or reject it)
func RestartsUndeclared(d domain.Doc) (domain.Doc, error) {
	switch d.State {
	case domain.Idle, domain.RolledBack:
	case domain.Audited, domain.Optimized:
		return d, ErrState
	}
	return policy.Mark(d), nil
}

//goscope:transition Idle, RolledBack -> Audited
func RestartsDeclared(d domain.Doc) (domain.Doc, error) {
	switch d.State {
	case domain.Idle, domain.RolledBack:
	case domain.Audited, domain.Optimized:
		return d, ErrState
	}
	return policy.Mark(d), nil
}

//goscope:transition Idle -> Optimized
//finds DeclaresAnotherTarget moves Idle to Audited, outside its declared //goscope:transition targets
func DeclaresAnotherTarget(d domain.Doc) (domain.Doc, error) {
	if d.State != domain.Idle {
		return d, ErrState
	}
	return policy.Mark(d), nil
}

//goscope:transition Idle -> Audited
//goscope:transition Audited -> Optimized
//finds DeclaresHalfTheSteps accepts undeclared source state Optimized and moves it to RolledBack (add it to //goscope:transition, or reject it)
//finds DeclaresHalfTheSteps accepts undeclared source state RolledBack and moves it to Audited (add it to //goscope:transition, or reject it)
func DeclaresHalfTheSteps(d domain.Doc) domain.Doc {
	next := d
	next.State = policy.Next(d.State)
	return next
}

//goscope:transition Audited -> Optimized, RolledBack
func DeclaresEitherTarget(d domain.Doc, ok bool) (domain.Doc, error) {
	if d.State != domain.Audited {
		return d, ErrState
	}
	return policy.Finish(d, ok), nil
}

//goscope:transition Audited -> Optimized
//finds DeclaresOneOfTwoTargets moves Audited to RolledBack, outside its declared //goscope:transition targets
func DeclaresOneOfTwoTargets(d domain.Doc, ok bool) (domain.Doc, error) {
	if d.State != domain.Audited {
		return d, ErrState
	}
	return policy.Finish(d, ok), nil
}

//goscope:transition Idle -> Audited
//finds CannotBeVerified hands on a state that cannot be determined when it starts from Idle, so its //goscope:transition is unverified (set the state to a constant, directly or in a pure helper)
func CannotBeVerified(d domain.Doc) (domain.Doc, error) {
	if d.State != domain.Idle {
		return d, ErrState
	}
	return policy.Bump(d), nil
}

//goscope:transition Idle -> Audited
//finds WritesItself writes state 2 outside its declared //goscope:transition targets
func WritesItself(d domain.Doc) (domain.Doc, error) {
	if d.State != domain.Idle {
		return d, ErrState
	}
	next := d
	next.State = domain.Optimized
	return next, nil
}

//goscope:transition Idle -> Audited
func Creates(n int) domain.Doc { return policy.Mark(policy.New(n)) }

//goscope:transition Idle -> Optimized
//finds CreatesAnother moves a new value to Audited, outside its declared //goscope:transition targets
func CreatesAnother(n int) domain.Doc { return policy.Mark(policy.New(n)) }
`

// marked returns the texts that comment lines starting with the marker carry.
func marked(doc *ast.CommentGroup, marker string) []string {
	var out []string
	if doc != nil {
		for _, c := range doc.List {
			if text, ok := strings.CutPrefix(c.Text, "//"+marker+" "); ok {
				out = append(out, strings.TrimSpace(text))
			}
		}
	}
	return out
}

func spellMoves(enum *kernel.Enum, s kernel.States) string {
	var out []string
	writes := slices.Clone(s.Writes)
	for _, c := range enum.Members {
		if i := slices.Index(writes, c.Val().ExactString()); i >= 0 {
			out = append(out, c.Name())
			writes = slices.Delete(writes, i, i+1)
		}
	}
	out = append(out, writes...)
	if s.Unknown {
		out = append(out, "unknown")
	}
	if s.Unchanged {
		out = append(out, "same")
	}
	if s.External {
		out = append(out, "external")
	}
	if len(out) == 0 {
		return "none"
	}
	return strings.Join(out, "|")
}

func TestStatesFlowThroughHelpers(t *testing.T) {
	dir := writeFixture(t, map[string]string{
		"go.mod":             goMod,
		".goscope.json":      `{"logic_packages": ["flow"], "pure_packages": ["policy"]}`,
		"domain/domain.go":   stateDomain,
		"policy/policy.go":   statePolicy,
		"flow/moves.go":      stateMoves,
		"flow/directives.go": stateDirectives,
	})
	m := moduleOf(t, dir)
	enums := make(map[string]*kernel.Enum)
	for _, p := range m.Packages() {
		for _, name := range []string{"State", "Stage"} {
			if o, ok := p.Types.Scope().Lookup(name).(*types.TypeName); ok {
				enums[name] = m.EnumOf(o.Type())
			}
		}
	}

	found := make(map[string][]string) // by function
	for _, f := range kernelFindings(t, dir, "./...") {
		if f.Rule == guard.RuleLogicEffectRow {
			name, _, _ := strings.Cut(f.Message, " ")
			found[name] = append(found[name], f.Message)
		}
	}

	moves, directives := 0, 0
	for _, f := range m.Funcs(kernel.RoleLogic) {
		if want := marked(f.Decl.Doc, "want"); len(want) == 1 {
			moves++
			t.Run(f.Name, func(t *testing.T) {
				enum := enums["State"]
				if strings.HasPrefix(want[0], "S0=") {
					enum = enums["Stage"]
				}
				perState := make(map[string]string)
				for _, w := range strings.Fields(want[0]) {
					name, to, one := strings.Cut(w, "=")
					for _, c := range enum.Members {
						if !one {
							perState[c.Name()] = w
						} else if c.Name() == name {
							perState[name] = to
						}
					}
				}
				fl := m.Flow(f)
				for _, c := range enum.Members {
					want, ok := perState[c.Name()]
					if !ok {
						continue
					}
					if got := spellMoves(enum, fl.Moves(fl.Subject(enum), c.Val().ExactString())); got != want {
						t.Errorf("from %s: got %s, want %s", c.Name(), got, want)
					}
				}
			})
		}
		if len(marked(f.Decl.Doc, "goscope:transition")) > 0 {
			directives++
			t.Run(f.Name, func(t *testing.T) {
				if want := marked(f.Decl.Doc, "finds"); !slices.Equal(found[f.Name], want) {
					t.Errorf("got findings\n\t%s\nwant\n\t%s", strings.Join(found[f.Name], "\n\t"), strings.Join(want, "\n\t"))
				}
			})
		}
	}
	if moves < 20 || directives < 10 {
		t.Errorf("only %d moves and %d directives were found", moves, directives)
	}
}
