// Package oracle provides an in-memory fault-injecting harness that records exact (op, args)
// call traces and surviving world residue, then compares them against `goscope view -json` ledgers.
package oracle

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"example.com/pinset/internal/domain"
	"example.com/pinset/internal/pinset"
)

var (
	// ErrInjected is the default error returned by an injected fault on an error-returning port.
	ErrInjected = errors.New("oracle injected fault")

	_ pinset.Refs  = (*RefsPort)(nil)
	_ pinset.Log   = (*LogPort)(nil)
	_ pinset.Files = (*FilesPort)(nil)
)

// Call records one port invocation with canonical argument identity.
type Call struct {
	Seq     int
	Port    string
	Args    string
	Outcome domain.Outcome
	Err     error
}

// String renders a Call in compact `(op, args)` notation.
func (c Call) String() string {
	return fmt.Sprintf("#%d %s(%s)", c.Seq, c.Port, c.Args)
}

// Fault configures how a single intercepted port call should misbehave.
type Fault struct {
	// Outcome applies to three-valued ports (Refs.Advance, Refs.Restore).
	Outcome domain.Outcome
	// ApplyEffect controls whether an OutcomeUnknown call secretly mutated state before timing out.
	ApplyEffect bool
	// Err applies to error-returning ports. If nil when Outcome != OutcomeDone, ErrInjected is used.
	Err error
}

// RefDelta captures a mirror ref whose final OID differs from the baseline snapshot.
type RefDelta struct {
	Repo   string
	Before domain.OID
	After  domain.OID
}

// FileDelta captures a manifest path whose final content/existence differs from the baseline snapshot.
type FileDelta struct {
	Path      string
	Before    string
	After     string
	HadBefore bool
	HasAfter  bool
}

// Residue summarizes exact surviving mutations after a faulted run, keyed by real argument identity
// rather than port method labels.
type Residue struct {
	Refs           []RefDelta
	Files          []FileDelta
	Unknowns       []Call
	Undos          []Call
	FailedUndos    []Call
	JournalAppends int
	SessionSaves   int
}

// HasReversibleResidue reports whether any ref or manifest file differs from the pre-run baseline.
func (r Residue) HasReversibleResidue() bool {
	return len(r.Refs) > 0 || len(r.Files) > 0
}

// Summary formats exact surviving (op, args) residue for diagnostic reports.
func (r Residue) Summary() string {
	parts := make([]string, 0, len(r.Refs)+len(r.Files)+len(r.Unknowns))
	for _, d := range r.Refs {
		parts = append(parts, fmt.Sprintf("ref[%s:%s->%s]", d.Repo, d.Before, d.After))
	}
	for _, f := range r.Files {
		parts = append(parts, fmt.Sprintf("file[%s:%t->%t]", f.Path, f.HadBefore, f.HasAfter))
	}
	for _, u := range r.Unknowns {
		parts = append(parts, fmt.Sprintf("unknown[%s(%s)]", u.Port, u.Args))
	}
	if len(parts) == 0 {
		return "clean"
	}
	return strings.Join(parts, ", ")
}

// World is an in-memory simulation of Git mirrors, manifest files, and the WAL journal with
// deterministic fault injection and exact (op, args) tracing.
type World struct {
	initRefs  map[string]domain.OID
	refs      map[string]domain.OID
	unavail   map[string]bool
	initFiles map[string]string
	files     map[string]string
	journal   []domain.Record
	torn      bool
	saved     []domain.Session
	trace     []Call
	faults    map[int]Fault
	nextSeq   int
}

// NewWorld initializes an in-memory World with copies of refs and files.
func NewWorld(refs map[string]domain.OID, files map[string]string) *World {
	w := &World{
		initRefs:  make(map[string]domain.OID, len(refs)),
		refs:      make(map[string]domain.OID, len(refs)),
		unavail:   make(map[string]bool),
		initFiles: make(map[string]string, len(files)),
		files:     make(map[string]string, len(files)),
		journal:   nil,
		torn:      false,
		saved:     nil,
		trace:     nil,
		faults:    make(map[int]Fault),
		nextSeq:   0,
	}
	maps.Copy(w.initRefs, refs)
	maps.Copy(w.refs, refs)
	maps.Copy(w.initFiles, files)
	maps.Copy(w.files, files)
	return w
}

// SnapshotBaseline resets the baseline for Residue calculation and clears prior trace and saved states.
func (w *World) SnapshotBaseline() {
	w.initRefs = make(map[string]domain.OID, len(w.refs))
	maps.Copy(w.initRefs, w.refs)
	w.initFiles = make(map[string]string, len(w.files))
	maps.Copy(w.initFiles, w.files)
	w.trace = nil
	w.saved = nil
}

// SetFault schedules a fault on the 1-based port call sequence number callSeq.
func (w *World) SetFault(callSeq int, f Fault) {
	w.faults[callSeq] = f
}

// ClearFaults removes all scheduled faults.
func (w *World) ClearFaults() {
	w.faults = make(map[int]Fault)
}

// SetUnreadable marks repo as unreadable during Refs.Observe.
func (w *World) SetUnreadable(repo string, unreadable bool) {
	if unreadable {
		w.unavail[repo] = true
		return
	}
	delete(w.unavail, repo)
}

// SetTorn controls whether Log.Load reports a torn journal.
func (w *World) SetTorn(torn bool) {
	w.torn = torn
}

// Refs returns the RefsPort backed by w.
func (w *World) Refs() *RefsPort { return &RefsPort{w: w} }

// Log returns the LogPort backed by w.
func (w *World) Log() *LogPort { return &LogPort{w: w} }

// Files returns the FilesPort backed by w.
func (w *World) Files() *FilesPort { return &FilesPort{w: w} }

// Dispatch executes pinset.Dispatch against w's fault-injecting ports.
func (w *World) Dispatch(s domain.Session, ev domain.Event) (domain.Session, error) {
	return pinset.Dispatch(s, ev, w.Refs(), w.Log(), w.Files())
}

// Trace returns a copy of all recorded port calls since the last SnapshotBaseline.
func (w *World) Trace() []Call {
	return slices.Clone(w.trace)
}

// SavedSessions returns a copy of all sessions passed to Log.Save since the last SnapshotBaseline.
func (w *World) SavedSessions() []domain.Session {
	return slices.Clone(w.saved)
}

// Journal returns the immutable domain.Journal of all appended records.
func (w *World) Journal() domain.Journal {
	return domain.NewJournal(w.journal, w.torn)
}

// RefValue returns the current OID stored for repo.
func (w *World) RefValue(repo string) (domain.OID, bool) {
	oid, ok := w.refs[repo]
	return oid, ok
}

// FileValue returns the current body stored at path.
func (w *World) FileValue(path string) (string, bool) {
	body, ok := w.files[path]
	return body, ok
}

// Residue computes the exact difference between the baseline and current world state, plus all
// recorded Unknown outcomes and undo calls.
func (w *World) Residue() Residue {
	var res Residue

	repoNames := make([]string, 0, len(w.initRefs)+len(w.refs))
	seenRepo := make(map[string]bool)
	for r := range w.initRefs {
		seenRepo[r] = true
		repoNames = append(repoNames, r)
	}
	for r := range w.refs {
		if !seenRepo[r] {
			seenRepo[r] = true
			repoNames = append(repoNames, r)
		}
	}
	slices.Sort(repoNames)
	for _, r := range repoNames {
		before := w.initRefs[r]
		after := w.refs[r]
		if before != after {
			res.Refs = append(res.Refs, RefDelta{Repo: r, Before: before, After: after})
		}
	}

	filePaths := make([]string, 0, len(w.initFiles)+len(w.files))
	seenFile := make(map[string]bool)
	for p := range w.initFiles {
		seenFile[p] = true
		filePaths = append(filePaths, p)
	}
	for p := range w.files {
		if !seenFile[p] {
			seenFile[p] = true
			filePaths = append(filePaths, p)
		}
	}
	slices.Sort(filePaths)
	for _, p := range filePaths {
		before, hadBefore := w.initFiles[p]
		after, hasAfter := w.files[p]
		if hadBefore != hasAfter || before != after {
			res.Files = append(res.Files, FileDelta{
				Path:      p,
				Before:    before,
				After:     after,
				HadBefore: hadBefore,
				HasAfter:  hasAfter,
			})
		}
	}

	for _, c := range w.trace {
		switch c.Port {
		case "Log.Append":
			res.JournalAppends++
		case "Log.Save":
			res.SessionSaves++
		case "Refs.Restore", "Files.RenameBack", "Files.Discard":
			res.Undos = append(res.Undos, c)
			if c.Err != nil || c.Outcome != domain.OutcomeDone {
				res.FailedUndos = append(res.FailedUndos, c)
			}
		}
		if c.Outcome == domain.OutcomeUnknown {
			res.Unknowns = append(res.Unknowns, c)
		}
	}
	return res
}

func (w *World) recordErrCall(port, args string) (Call, error) {
	seq := len(w.trace) + 1
	var err error
	out := domain.OutcomeDone
	if f, ok := w.faults[seq]; ok {
		if f.Err != nil {
			err = f.Err
			out = domain.OutcomeRejected
		} else if f.Outcome != domain.OutcomeDone {
			err = ErrInjected
			out = f.Outcome
		}
	}
	c := Call{Seq: seq, Port: port, Args: args, Outcome: out, Err: err}
	w.trace = append(w.trace, c)
	return c, err
}

func (w *World) recordOutcomeCall(port, args string) (Call, Fault, bool) {
	seq := len(w.trace) + 1
	f, injected := w.faults[seq]
	out := domain.OutcomeDone
	if injected {
		out = f.Outcome
	}
	c := Call{Seq: seq, Port: port, Args: args, Outcome: out, Err: nil}
	w.trace = append(w.trace, c)
	return c, f, injected
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// RefsPort implements pinset.Refs backed by World.
type RefsPort struct{ w *World }

// Observe reads mirror refs from World.
func (p *RefsPort) Observe(m domain.Mirrors) ([domain.MaxPins]domain.Observed, error) {
	var heads [domain.MaxPins]domain.Observed
	args := fmt.Sprintf("n=%d,ref=%s", m.N, m.Ref)
	if _, err := p.w.recordErrCall("Refs.Observe", args); err != nil {
		return heads, err
	}
	for i := 0; i < m.N && i < domain.MaxPins; i++ {
		repo := m.Repos[i]
		if p.w.unavail[repo] {
			heads[i] = domain.Observed{OID: "", Readable: false}
			continue
		}
		oid, ok := p.w.refs[repo]
		heads[i] = domain.Observed{OID: oid, Readable: ok}
	}
	return heads, nil
}

// Advance performs CAS Old -> New on World with optional fault injection.
func (p *RefsPort) Advance(pin domain.Pin) domain.Outcome {
	return p.move("Refs.Advance", pin.Repo, pin.Ref, pin.Old, pin.New)
}

// Restore performs CAS New -> Old on World with optional fault injection.
func (p *RefsPort) Restore(pin domain.Pin) domain.Outcome {
	return p.move("Refs.Restore", pin.Repo, pin.Ref, pin.New, pin.Old)
}

func (p *RefsPort) move(port, repo, ref string, from, to domain.OID) domain.Outcome {
	args := fmt.Sprintf("%s@%s:%s->%s", repo, ref, from, to)
	c, f, injected := p.w.recordOutcomeCall(port, args)
	if injected {
		switch f.Outcome {
		case domain.OutcomeDone:
		case domain.OutcomeRejected:
			return domain.OutcomeRejected
		case domain.OutcomeUnknown:
			if f.ApplyEffect && p.w.refs[repo] == from {
				p.w.refs[repo] = to
			}
			return domain.OutcomeUnknown
		}
	}
	if p.w.refs[repo] != from {
		p.w.trace[c.Seq-1].Outcome = domain.OutcomeRejected
		return domain.OutcomeRejected
	}
	p.w.refs[repo] = to
	return domain.OutcomeDone
}

// LogPort implements pinset.Log backed by World.
type LogPort struct{ w *World }

// Save stores a session snapshot in World.
func (p *LogPort) Save(s domain.Session) error {
	args := fmt.Sprintf("id=%s,state=%d", s.ID, s.State)
	if _, err := p.w.recordErrCall("Log.Save", args); err != nil {
		return err
	}
	p.w.saved = append(p.w.saved, s)
	return nil
}

// Append appends a monotonic journal record in World.
func (p *LogPort) Append(r domain.Record) error {
	args := fmt.Sprintf("id=%s,op=%d,idx=%d,mark=%d", r.SessionID, r.Op, r.Index, r.Mark)
	if _, err := p.w.recordErrCall("Log.Append", args); err != nil {
		return err
	}
	p.w.nextSeq++
	r.Seq = p.w.nextSeq
	p.w.journal = append(p.w.journal, r)
	return nil
}

// Load returns the immutable journal from World.
func (p *LogPort) Load(id string) (domain.Journal, error) {
	if _, err := p.w.recordErrCall("Log.Load", id); err != nil {
		return domain.NewJournal(nil, false), err
	}
	return domain.NewJournal(p.w.journal, p.w.torn), nil
}

// FilesPort implements pinset.Files backed by World.
type FilesPort struct{ w *World }

// Observe computes SHA-256 digests of Live, Staged, and Backup in World.
func (p *FilesPort) Observe(paths domain.Paths) (domain.ManifestSeen, error) {
	args := fmt.Sprintf("live=%s,staged=%s,backup=%s", paths.Live, paths.Staged, paths.Backup)
	if _, err := p.w.recordErrCall("Files.Observe", args); err != nil {
		return domain.ManifestSeen{Live: "", Staged: "", Backup: ""}, err
	}
	digestOf := func(path string) string {
		body, ok := p.w.files[path]
		if !ok {
			return ""
		}
		return sha256Hex(body)
	}
	return domain.ManifestSeen{
		Live:   digestOf(paths.Live),
		Staged: digestOf(paths.Staged),
		Backup: digestOf(paths.Backup),
	}, nil
}

// Stage stores body at path and returns its SHA-256 hex digest.
func (p *FilesPort) Stage(path, body string) (string, error) {
	if _, err := p.w.recordErrCall("Files.Stage", path); err != nil {
		return "", err
	}
	p.w.files[path] = body
	return sha256Hex(body), nil
}

// Discard removes path idempotently.
func (p *FilesPort) Discard(path string) error {
	if _, err := p.w.recordErrCall("Files.Discard", path); err != nil {
		return err
	}
	delete(p.w.files, path)
	return nil
}

// Rename moves from to to in World.
func (p *FilesPort) Rename(from, to string) error {
	args := fmt.Sprintf("%s->%s", from, to)
	if _, err := p.w.recordErrCall("Files.Rename", args); err != nil {
		return err
	}
	body, ok := p.w.files[from]
	if !ok {
		return fmt.Errorf("missing source %q", from)
	}
	p.w.files[to] = body
	delete(p.w.files, from)
	return nil
}

// RenameBack undoes Rename(from, to) by moving to back to from.
func (p *FilesPort) RenameBack(from, to string) error {
	args := fmt.Sprintf("%s<-%s", from, to)
	if _, err := p.w.recordErrCall("Files.RenameBack", args); err != nil {
		return err
	}
	body, ok := p.w.files[to]
	if !ok {
		return fmt.Errorf("missing backup/dest %q", to)
	}
	p.w.files[from] = body
	delete(p.w.files, to)
	return nil
}

// ViewIR mirrors the JSON schema emitted by `goscope view -json`.
type ViewIR struct {
	Version  int           `json:"version"`
	Module   string        `json:"module"`
	Funcs    []FuncView    `json:"funcs"`
	Matrices []StateMatrix `json:"state_matrices"`
}

// FuncView holds one function's partial-failure ledger from `goscope view -json`.
type FuncView struct {
	ID       string       `json:"id"`
	Name     string       `json:"name"`
	Failures []FailureRow `json:"failures"`
}

// FailureRow is one ledger row from `goscope view -json`.
type FailureRow struct {
	ID        string   `json:"id"`
	Step      string   `json:"step"`
	Action    string   `json:"on_failure"`
	Committed []string `json:"committed"`
	Unknown   []string `json:"unknown"`
	Undo      string   `json:"undo"`
	Flags     []string `json:"flags"`
}

// StateMatrix is one State x Event matrix from `goscope view -json`.
type StateMatrix struct {
	State  string     `json:"state_type"`
	States []string   `json:"states"`
	Events []string   `json:"events"`
	Cells  [][]string `json:"cells"`
}

// ParseViewJSON decodes the JSON output of `goscope view -json`.
func ParseViewJSON(data []byte) (ViewIR, error) {
	var ir ViewIR
	if err := json.Unmarshal(data, &ir); err != nil {
		return ViewIR{Version: 0, Module: "", Funcs: nil, Matrices: nil}, fmt.Errorf("parse view json: %w", err)
	}
	return ir, nil
}

// RunResult captures one fault-injected execution for ledger comparison.
type RunResult struct {
	Name      string
	EntryFunc string
	FaultSeq  int
	FaultCall Call
	Fault     Fault
	Landing   domain.Session
	Err       error
	Trace     []Call
	Residue   Residue
}

// Discrepancy records a mismatch between real fault-injected execution residue and `goscope view`.
type Discrepancy struct {
	Kind        string
	Func        string
	Scenario    string
	RealResidue string
	LedgerClaim string
	Detail      string
}

// CompareWithLedger diffs real fault-injected executions against the static `goscope view` IR.
func CompareWithLedger(runs []RunResult, ir ViewIR) []Discrepancy {
	funcs := make(map[string]FuncView, len(ir.Funcs))
	for _, f := range ir.Funcs {
		funcs[f.Name] = f
	}

	var out []Discrepancy

	// 1. Verify whether Dispatch appears in any StateMatrix.
	dispatchInMatrix := false
	for _, m := range ir.Matrices {
		for _, ev := range m.Events {
			if strings.Contains(ev, "Dispatch") {
				dispatchInMatrix = true
				break
			}
		}
	}
	if !dispatchInMatrix {
		out = append(out, Discrepancy{
			Kind:        "MissingDispatchMatrix",
			Func:        "Dispatch",
			Scenario:    "state-matrix",
			RealResidue: "handles 5 sealed events across 9 states",
			LedgerClaim: "omitted from state_matrices",
			Detail:      "Dispatch switches on sealed Event without a transition directive and disappears from STATE_MATRIX",
		})
	}

	// 2. Check each faulted run against its entry function's ledger rows.
	seenKey := make(map[string]bool)
	addOnce := func(key string, d Discrepancy) {
		if seenKey[key] {
			return
		}
		seenKey[key] = true
		out = append(out, d)
	}

	for _, r := range runs {
		fv, ok := funcs[r.EntryFunc]
		if !ok {
			addOnce("missing-fn:"+r.EntryFunc, Discrepancy{
				Kind:        "MissingFunc",
				Func:        r.EntryFunc,
				Scenario:    r.Name,
				RealResidue: r.Residue.Summary(),
				LedgerClaim: "function not found in view IR",
				Detail:      "entry function missing from goscope view JSON",
			})
			continue
		}

		port := r.FaultCall.Port
		hasStepRow := false
		for _, row := range fv.Failures {
			if strings.Contains(row.Step, port) || slices.Contains(row.Unknown, port) {
				hasStepRow = true
				break
			}
		}
		if !hasStepRow && (r.Residue.HasReversibleResidue() || len(r.Residue.Unknowns) > 0 || port == "Log.Save" || port == "Files.Rename" || port == "Refs.Advance") {
			addOnce("missing-row:"+r.EntryFunc+":"+port, Discrepancy{
				Kind:        "MissingFailureRow",
				Func:        r.EntryFunc,
				Scenario:    r.Name,
				RealResidue: r.Residue.Summary(),
				LedgerClaim: fmt.Sprintf("0 rows mention %s (total rows=%d)", port, len(fv.Failures)),
				Detail:      fmt.Sprintf("real fault at %s produced landing=%d cause=%d with residue [%s], but %s ledger has no row for %s", r.FaultCall, r.Landing.State, r.Landing.Cause, r.Residue.Summary(), r.EntryFunc, port),
			})
		}

		// Check if any row in the function claims reversible residue is fully undone when real residue survives.
		if len(r.Residue.Refs) > 0 {
			for _, row := range fv.Failures {
				if strings.Contains(row.Step, port) && containsLabel(row.Committed, "Refs.Advance") && !strings.Contains(row.Undo, "NONE(Refs.Advance") && strings.Contains(row.Undo, "Refs.Restore") {
					addOnce("hidden-ref:"+r.EntryFunc+":"+row.ID, Discrepancy{
						Kind:        "HiddenResidue",
						Func:        r.EntryFunc,
						Scenario:    r.Name,
						RealResidue: r.Residue.Summary(),
						LedgerClaim: fmt.Sprintf("row %s undo=%q", row.ID, row.Undo),
						Detail:      "ledger claims Refs.Advance is compensated while real mirrors retain surviving ref deltas",
					})
				}
			}
		}
		if len(r.Residue.Files) > 0 {
			for _, row := range fv.Failures {
				if strings.Contains(row.Step, port) && containsLabel(row.Committed, "Files.Rename") && !strings.Contains(row.Undo, "NONE(Files.Rename") && strings.Contains(row.Undo, "Files.RenameBack") {
					addOnce("hidden-file:"+r.EntryFunc+":"+row.ID, Discrepancy{
						Kind:        "HiddenResidue",
						Func:        r.EntryFunc,
						Scenario:    r.Name,
						RealResidue: r.Residue.Summary(),
						LedgerClaim: fmt.Sprintf("row %s undo=%q", row.ID, row.Undo),
						Detail:      "ledger claims Files.Rename is compensated while real manifest files retain surviving deltas",
					})
				}
			}
		}
	}

	// 3. Check for false SWALLOWED warnings on intentional non-error state transitions (InDoubt / Reverting).
	for _, f := range ir.Funcs {
		for _, row := range f.Failures {
			if slices.Contains(row.Flags, "SWALLOWED") && (strings.Contains(row.Action, "StateInDoubt") || strings.Contains(row.Action, "StateReverting")) {
				addOnce("swallowed:"+f.Name+":"+row.ID, Discrepancy{
					Kind:        "FalseSwallowed",
					Func:        f.Name,
					Scenario:    row.ID + " " + row.Step,
					RealResidue: "explicit non-error landing state with non-zero Cause",
					LedgerClaim: fmt.Sprintf("row %s flagged SWALLOWED (on_failure=%q)", row.ID, row.Action),
					Detail:      "state machine explicitly encodes failure in returned PinState+Cause, not a swallowed error",
				})
			}
		}
	}

	return out
}

func containsLabel(items []string, prefix string) bool {
	for _, it := range items {
		if strings.HasPrefix(it, prefix) {
			return true
		}
	}
	return false
}

// FormatReport renders discrepancies as a concise table for test logs and dogfooding reports.
func FormatReport(ds []Discrepancy) string {
	if len(ds) == 0 {
		return "Oracle vs Ledger Discrepancy Report: 0 discrepancies\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Oracle vs Ledger Discrepancy Report (%d discrepancies):\n", len(ds))
	for i, d := range ds {
		fmt.Fprintf(&b, "  %2d. [%s] %s (%s)\n      real:   %s\n      ledger: %s\n      detail: %s\n",
			i+1, d.Kind, d.Func, d.Scenario, d.RealResidue, d.LedgerClaim, d.Detail)
	}
	return b.String()
}
