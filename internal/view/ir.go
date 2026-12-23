// Package view folds the typed AST of governed packages into a canonical, read-only Semantic IR,
// renders it, and diffs two such IRs structurally.
package view

// IRVersion changes whenever canonical forms change; snapshots of other versions are not comparable.
const IRVersion = 3

// Program is the Semantic IR of every logic and pure package of one module snapshot.
//
// Fields tagged "canon" carry the equivalence relation: two programs are equivalent exactly when
// their canonical lines (see Program.canonical) are equal. Display text and positions never do.
//
//goscope:partial
type Program struct {
	Version  int              `json:"version"`
	Module   string           `json:"module"`
	Logic    []string         `json:"logic_packages"`
	Pure     []string         `json:"pure_packages"`
	Funcs    []FuncView       `json:"funcs"`
	Matrices []StateMatrix    `json:"state_matrices"`
	Leaves   []Leaf           `json:"leaves"`
	Decls    []Decl           `json:"decls"`
	Ledger   AssumptionLedger `json:"assumptions"`
	// Errors are load, type, and configuration failures that make the view untrustworthy.
	Errors []string `json:"errors"`
}

// FuncView is the projection of one logic function.
//
//goscope:partial
type FuncView struct {
	ID         string   `json:"id"`
	Package    string   `json:"package"`
	Name       string   `json:"name"`
	Position   string   `json:"position"`
	Signature  string   `json:"signature"`
	SigCanon   string   `json:"signature_canon"`
	Governed   bool     `json:"governed"`
	Steps      []Step   `json:"steps"`
	Directives []string `json:"directives"`

	Effect          EffectExpr `json:"effect"`
	DeclaredEffects []string   `json:"declared_effects"`
	HasEffects      bool       `json:"has_declared_effects"`
	InferredEffects []string   `json:"inferred_effects"`
	DeclaredErrors  []string   `json:"declared_errors"`
	HasErrors       bool       `json:"has_declared_errors"`
	InferredErrors  []string   `json:"inferred_errors"`
	// ConditionalUndo lists the compensations that only some of the executions without a failure run.
	ConditionalUndo []string `json:"conditional_undo"`

	Failures   []FailureRow `json:"failures"`
	Violations []Violation  `json:"violations"`
}

// Step is one line of the ordered effect choreography.
//
//goscope:partial
type Step struct {
	Depth int    `json:"depth"`
	Op    int    `json:"op,omitempty"`    // 1-based operation number; 0 for pure steps
	Label string `json:"label,omitempty"` // operation label
	Text  string `json:"text"`
	Canon string `json:"canon"`
	Line  int    `json:"line"`
	Guard string `json:"guard,omitempty"` // canonical predicate of a branching step
	Note  string `json:"note,omitempty"`  // elided pure leaves
}

// Effect expression constructors: E ::= eps | event(a) | E1;E2 | choice(p,E1,E2) | loop(xs,E) | exit.
const (
	EffectNone   = "eps"
	EffectEvent  = "event"
	EffectSeq    = "seq"
	EffectChoice = "choice"
	EffectLoop   = "loop"
	EffectExit   = "exit"
)

// EffectExpr is the effect algebra term of a function body.
//
//goscope:partial
type EffectExpr struct {
	Kind  string       `json:"kind"`
	Label string       `json:"label,omitempty"`
	Pred  string       `json:"pred,omitempty"`
	Items []EffectExpr `json:"items,omitempty"`
}

// FailureRow is one line of the partial-failure ledger.
//
//goscope:partial
type FailureRow struct {
	ID        string   `json:"id"`
	Step      string   `json:"step"`
	Action    string   `json:"on_failure"`
	Committed []string `json:"committed"`
	Unknown   []string `json:"unknown"`
	Undo      string   `json:"undo"`
	Residue   []string `json:"residue"` // the part of Committed that was not taken back
	Lands     []string `json:"lands"`   // states handed back, where the function reports no error
	Flags     []string `json:"flags"`
	Site      string   `json:"site"` // canonical form of the failing call or return
	Canon     string   `json:"canon"`
}

// Violation is a kernel finding attached to the function it concerns.
//
//goscope:partial
type Violation struct {
	Rule  string `json:"rule"`
	Line  int    `json:"line"`
	Msg   string `json:"msg"`
	Canon string `json:"canon"`
}

// StateMatrix is the State x Event -> Next table of one state type.
//
//goscope:partial
type StateMatrix struct {
	State  string     `json:"state_type"`
	States []string   `json:"states"`
	Events []string   `json:"events"`
	Cells  [][]string `json:"cells"` // Cells[state][event]
}

// Leaf is an elided function identified by content.
//
//goscope:partial
type Leaf struct {
	ID       string   `json:"id"`
	Hash     string   `json:"hash"`
	Role     string   `json:"role"`
	Lines    int      `json:"lines"`
	Branches int      `json:"branches"`
	UsedBy   []string `json:"used_by"`
}

// Short is the displayed 4-hex content hash.
func (l Leaf) Short() string {
	if len(l.Hash) < 4 {
		return l.Hash
	}
	return l.Hash[:4]
}

// Decl is the canonical definition of a type or sentinel the governed code depends on.
//
//goscope:partial
type Decl struct {
	ID    string `json:"id"`
	Canon string `json:"canon"`
}

// Site locates an assumption inside a function.
//
//goscope:partial
type Site struct {
	Func  string `json:"func"`
	Line  int    `json:"line"`
	Text  string `json:"text"`
	Canon string `json:"canon"`
}

// PortAssumption is the contract trusted for one used port operation.
//
//goscope:partial
type PortAssumption struct {
	Label       string `json:"label"`
	Kind        string `json:"kind"`
	Outcome     string `json:"outcome"`
	Idempotent  bool   `json:"idempotent"`
	Compensates string `json:"compensates"`
	Declared    bool   `json:"declared"`
}

// AssumptionLedger lists everything the view takes on trust or elides.
//
//goscope:partial
type AssumptionLedger struct {
	Unknown    []Site           `json:"unknown_effects"`
	Ports      []PortAssumption `json:"ports"`
	Aborts     []Site           `json:"implicit_aborts"`
	Intrinsics []string         `json:"stdlib_intrinsics"`
	Immutable  []string         `json:"assumed_immutable"`
	Notes      []string         `json:"notes"`
}
