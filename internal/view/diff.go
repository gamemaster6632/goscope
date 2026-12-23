package view

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/local/goscope/internal/budget"
)

// Encode serializes the IR as a baseline snapshot.
func (p *Program) Encode() ([]byte, error) {
	return json.MarshalIndent(p, "", " ")
}

// Decode reads a snapshot written by Encode.
func Decode(raw []byte) (*Program, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var p Program
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("invalid IR snapshot: %w", err)
	}
	if p.Version != IRVersion {
		return nil, fmt.Errorf("IR snapshot version %d is not comparable with version %d", p.Version, IRVersion)
	}
	return &p, nil
}

// canonical is the definition of equivalence: the IR with every display-only field erased.
// Anything not explicitly erased here participates, so new IR facts are compared by default.
func (p *Program) canonical() (string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	var c Program
	if err := json.Unmarshal(raw, &c); err != nil {
		return "", err
	}
	var eraseEffect func(e *EffectExpr)
	eraseEffect = func(e *EffectExpr) {
		e.Pred = ""
		for i := range e.Items {
			eraseEffect(&e.Items[i])
		}
	}
	for i := range c.Funcs {
		f := &c.Funcs[i]
		f.Position, f.Signature, f.Governed = "", "", false
		for j := range f.Steps {
			s := &f.Steps[j]
			s.Text, s.Line, s.Note = "", 0, ""
		}
		eraseEffect(&f.Effect)
		for j := range f.Failures {
			r := &f.Failures[j]
			r.ID, r.Step, r.Action, r.Undo = "", "", "", "" // Canon has the undo column without local names
		}
		sort.Slice(f.Failures, func(a, b int) bool { return f.Failures[a].Canon < f.Failures[b].Canon })
		for j := range f.Violations {
			f.Violations[j].Line, f.Violations[j].Msg = 0, ""
		}
		sort.Slice(f.Violations, func(a, b int) bool { return f.Violations[a].Canon < f.Violations[b].Canon })
	}
	for i := range c.Leaves {
		c.Leaves[i].Lines, c.Leaves[i].UsedBy = 0, nil
	}
	eraseSites := func(sites []Site) {
		for i := range sites {
			sites[i].Line, sites[i].Text = 0, ""
		}
		sort.Slice(sites, func(a, b int) bool { return sites[a].Canon < sites[b].Canon })
	}
	eraseSites(c.Ledger.Unknown)
	eraseSites(c.Ledger.Aborts)
	// Violation notes quote positions; their canonical identity is carried by Aborts.
	c.Ledger.Notes = slices.DeleteFunc(c.Ledger.Notes, func(n string) bool { return strings.HasPrefix(n, "violation ") })
	out, err := json.Marshal(c)
	return string(out), err
}

// Change groups the differences found in one unit.
//
//goscope:partial
type Change struct {
	Unit  string
	ID    string // function or leaf ID, for target filtering
	Lines []string
}

// Report is a structural semantic diff. It is empty exactly when both canonical IRs are equal.
//
//goscope:partial
type Report struct {
	Changes []Change
	Risks   []Risk
	Funcs   int
	Leaves  int
}

// Empty reports equivalence.
func (r Report) Empty() bool { return len(r.Changes) == 0 }

// Diff compares two IRs. It refuses inputs with load or type errors, which cannot be certified.
func Diff(base, head *Program) (Report, error) {
	if len(base.Errors) > 0 {
		return Report{}, errors.New("base cannot be certified: " + strings.Join(base.Errors, "; "))
	}
	if len(head.Errors) > 0 {
		return Report{}, errors.New("workspace cannot be certified: " + strings.Join(head.Errors, "; "))
	}
	cb, err := base.canonical()
	if err != nil {
		return Report{}, err
	}
	ch, err := head.canonical()
	if err != nil {
		return Report{}, err
	}
	rep := Report{Funcs: len(head.Funcs), Leaves: len(head.Leaves)}
	if cb == ch {
		return rep, nil
	}
	rep.Risks = risks(base, head)
	add := func(unit, id string, lines []string) {
		if len(lines) > 0 {
			rep.Changes = append(rep.Changes, Change{Unit: unit, ID: id, Lines: lines})
		}
	}

	add("scope", "", append(setDiff("logic_packages ", base.Logic, head.Logic), setDiff("pure_packages ", base.Pure, head.Pure)...))
	diffFuncs(base, head, add)
	diffLeaves(base, head, add)
	add("declarations", "", keyed(base.Decls, head.Decls, func(d Decl) (string, string) { return d.ID, d.Canon }, func(d Decl) string { return d.ID + " = " + d.Canon }))
	port := func(p PortAssumption) string {
		return fmt.Sprintf("%s kind=%s outcome=%s idempotent=%t compensates=%q declared=%t", p.Label, p.Kind, p.Outcome, p.Idempotent, p.Compensates, p.Declared)
	}
	add("port contracts", "", keyed(base.Ledger.Ports, head.Ledger.Ports, func(p PortAssumption) (string, string) { return p.Label, port(p) }, port))
	diffMatrices(base, head, add)

	site := func(s Site) (string, string) { return s.Canon, "" }
	show := func(s Site) string { return s.Func + " " + s.Text }
	add("assumptions: unknown effects", "", keyed(base.Ledger.Unknown, head.Ledger.Unknown, site, show))
	add("assumptions: aborts and violations", "", keyed(base.Ledger.Aborts, head.Ledger.Aborts, site, show))
	add("assumptions: trusted", "", append(setDiff("stdlib ", base.Ledger.Intrinsics, head.Ledger.Intrinsics), setDiff("immutable ", base.Ledger.Immutable, head.Ledger.Immutable)...))

	if len(rep.Changes) == 0 {
		// Safety net: a canonical difference must never read as equivalence.
		add("canonical IR", "", []string{"differs in an uncategorized field; compare `goscope view -json` snapshots"})
	}
	return rep, nil
}

type adder func(unit, id string, lines []string)

// setDiff lists members removed from and added to a multiset.
func setDiff(prefix string, a, b []string) []string {
	count := make(map[string]int)
	for _, x := range a {
		count[x]--
	}
	for _, x := range b {
		count[x]++
	}
	keys := make([]string, 0, len(count))
	for k := range count {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		for range -count[k] {
			out = append(out, "- "+prefix+k)
		}
		for range count[k] {
			out = append(out, "+ "+prefix+k)
		}
	}
	return out
}

// keyed diffs two collections by (key, value) multiplicity, showing display forms.
func keyed[T any](a, b []T, id func(T) (string, string), show func(T) string) []string {
	full := func(x T) string {
		k, v := id(x)
		return k + "\x00" + v
	}
	count := make(map[string]int)
	for _, x := range a {
		count[full(x)]++
	}
	for _, x := range b {
		count[full(x)]--
	}
	var out []string
	removed := make(map[string]int)
	for _, x := range a {
		k := full(x)
		if removed[k] < count[k] {
			removed[k]++
			out = append(out, "- "+show(x))
		}
	}
	added := make(map[string]int)
	for _, x := range b {
		k := full(x)
		if added[k] < -count[k] {
			added[k]++
			out = append(out, "+ "+show(x))
		}
	}
	return out
}

func diffFuncs(base, head *Program, add adder) {
	old := make(map[string]FuncView, len(base.Funcs))
	for _, f := range base.Funcs {
		old[f.ID] = f
	}
	seen := make(map[string]bool)
	for _, f := range byCause(old, head.Funcs) {
		seen[f.ID] = true
		o, ok := old[f.ID]
		if !ok {
			lines := []string{"+ " + f.Signature}
			for _, s := range f.Steps {
				lines = append(lines, "+"+stepLine(s))
			}
			for _, r := range f.Failures {
				lines = append(lines, "+ ledger"+rowLine(r))
			}
			add("func added "+f.ID, f.ID, lines)
			continue
		}
		add("func "+f.ID, f.ID, diffFunc(o, f))
	}
	for _, f := range base.Funcs {
		if !seen[f.ID] {
			add("func removed "+f.ID, f.ID, []string{"- " + f.Signature, "- effects " + braces(f.InferredEffects)})
		}
	}
}

func opSequence(f FuncView) []string {
	var out []string
	for _, s := range f.Steps {
		if s.Label != "" {
			out = append(out, s.Label)
		}
	}
	return out
}

func diffFunc(a, b FuncView) []string {
	var out []string
	if a.SigCanon != b.SigCanon {
		out = append(out, "- signature "+a.Signature, "+ signature "+b.Signature)
	}
	out = append(out, setDiff("directive ", a.Directives, b.Directives)...)
	out = append(out, setDiff("inferred effect ", a.InferredEffects, b.InferredEffects)...)
	out = append(out, setDiff("inferred error ", a.InferredErrors, b.InferredErrors)...)
	out = append(out, setDiff("conditional undo ", a.ConditionalUndo, b.ConditionalUndo)...)

	was, now := opSequence(a), opSequence(b)
	if !slices.Equal(was, now) {
		kind := "changed"
		if len(setDiff("", was, now)) == 0 {
			kind = "REORDERED"
		}
		out = append(out, "effect order "+kind+": "+strings.Join(was, " > ")+"  ->  "+strings.Join(now, " > "))
	}

	guard := func(s Step) (string, string) { return s.Guard, "" }
	guards := func(f FuncView) []Step {
		var g []Step
		for _, s := range f.Steps {
			if s.Guard != "" {
				g = append(g, s)
			}
		}
		return g
	}
	for _, l := range keyed(guards(a), guards(b), guard, func(s Step) string { return s.Text }) {
		out = append(out, l[:2]+"guard "+l[2:])
	}
	out = append(out, diffSteps(a.Steps, b.Steps)...)

	row := func(r FailureRow) (string, string) { return r.Canon, strings.Join(r.Lands, "|") }
	for _, l := range keyed(a.Failures, b.Failures, row, rowLine) {
		out = append(out, l[:2]+"ledger"+l[2:])
	}
	violation := func(v Violation) (string, string) { return v.Canon, "" }
	out = append(out, keyed(a.Violations, b.Violations, violation, func(v Violation) string { return "violation [" + v.Rule + "] " + v.Msg })...)
	return out
}

// diffSteps is a longest-common-subsequence diff over canonical choreography lines.
func diffSteps(a, b []Step) []string {
	same := func(x, y Step) bool { return x.Depth == y.Depth && x.Canon == y.Canon }
	lcs := make([][]int, len(a)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if same(a[i], b[j]) {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	var out []string
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case i < len(a) && j < len(b) && same(a[i], b[j]):
			i, j = i+1, j+1
		case i < len(a) && (j == len(b) || lcs[i+1][j] >= lcs[i][j+1]):
			out = append(out, "-"+stepLine(a[i]))
			i++
		default:
			out = append(out, "+"+stepLine(b[j]))
			j++
		}
	}
	return out
}

func diffLeaves(base, head *Program, add adder) {
	old := make(map[string]Leaf, len(base.Leaves))
	for _, l := range base.Leaves {
		old[l.ID] = l
	}
	seen := make(map[string]bool)
	usedBy := func(l Leaf) string { return "(used by " + list(l.UsedBy) + ")" }
	for _, l := range head.Leaves {
		seen[l.ID] = true
		o, ok := old[l.ID]
		switch {
		case !ok:
			add("pure leaf", l.ID, []string{"+ " + l.ID + " #" + l.Short() + " [" + l.Role + "] " + usedBy(l)})
		case o.Hash != l.Hash:
			add("pure leaf", l.ID, []string{"~ " + l.ID + " #" + o.Short() + " -> #" + l.Short() + " " + usedBy(l)})
		case o.Role != l.Role || o.Branches != l.Branches:
			add("pure leaf", l.ID, []string{"~ " + l.ID + " role " + o.Role + " -> " + l.Role})
		}
	}
	for _, l := range base.Leaves {
		if !seen[l.ID] {
			add("pure leaf", l.ID, []string{"- " + l.ID + " #" + l.Short() + " " + usedBy(l)})
		}
	}
}

func matrixCells(p *Program) map[string]string {
	out := make(map[string]string)
	for _, m := range p.Matrices {
		for i, s := range m.States {
			for j, e := range m.Events {
				out[m.State+" "+s+" x "+e] = m.Cells[i][j]
			}
		}
	}
	return out
}

func diffMatrices(base, head *Program, add adder) {
	a, b := matrixCells(base), matrixCells(head)
	keys := make(map[string]bool)
	for k := range a {
		keys[k] = true
	}
	for k := range b {
		keys[k] = true
	}
	sortedKeys := make([]string, 0, len(keys))
	for k := range keys {
		sortedKeys = append(sortedKeys, k)
	}
	sort.Strings(sortedKeys)
	var out []string
	for _, k := range sortedKeys {
		x, inA := a[k]
		y, inB := b[k]
		switch {
		case !inA:
			out = append(out, "+ "+k+": "+y)
		case !inB:
			out = append(out, "- "+k+": "+x)
		case x != y:
			out = append(out, "~ "+k+": "+x+" -> "+y)
		}
	}
	add("state matrix", "", out)
}

// FormatDiff renders the report within the byte budget.
func FormatDiff(r Report, baseName string, targets []string, maxBytes int) string {
	bw := budget.New(maxBytes)
	if r.Empty() {
		bw.Linef("SEMANTIC_DIFF base=%s: EMPTY (edits are within ~=: local names, comments, layout) funcs=%d leaves=%d", baseName, r.Funcs, r.Leaves)
		return bw.String()
	}
	var shown []Change
	for _, c := range r.Changes {
		pkg, _, _ := strings.Cut(c.ID, ".")
		if c.ID == "" || matches(targets, c.ID, pkg) {
			shown = append(shown, c)
		}
	}
	bw.Linef("SEMANTIC_DIFF base=%s: CHANGED units=%d", baseName, len(r.Changes))
	if hidden := len(r.Changes) - len(shown); hidden > 0 {
		bw.Linef("(%d changed unit(s) outside the requested targets are not shown)", hidden)
	}
	formatRisks(bw, r.Risks, targets)
	// A one-line index first, so truncation can never hide that a unit changed.
	for _, c := range shown {
		bw.Linef("* %s (%d)", c.Unit, len(c.Lines))
	}
	for _, c := range shown {
		bw.Line("== " + c.Unit)
		for _, l := range c.Lines {
			bw.Line("  " + l)
		}
	}
	return bw.String()
}
