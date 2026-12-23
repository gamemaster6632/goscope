package view

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/local/goscope/internal/budget"
	"github.com/local/goscope/internal/config"
)

// Kinds of risk.
const (
	riskLost        = "compensation lost"
	riskConditional = "compensation made conditional"
	riskIgnored     = "unknown outcome ignored"
	riskUntracked   = "unknown outcome no longer tracked"
	riskLands       = "unknown outcome lands elsewhere"
	riskResidue     = "new uncompensated residue"
)

// severity orders the kinds, the most urgent first.
func severity(kind string) int {
	return slices.Index([]string{riskLost, riskConditional, riskIgnored, riskUntracked, riskLands, riskResidue}, kind)
}

// maxRisks bounds the summary, so that it and the index stay on the first screen.
const maxRisks = 12

// Risk is one way in which head handles failures worse than base. Risks only point at changes that
// the report lists in full; they never decide whether two programs are equivalent.
//
//goscope:partial
type Risk struct {
	Kind  string
	What  string // the operation, effect, or change it is about
	Sites []RiskSite
}

// RiskSite is a function in which the risk shows. A risk without sites concerns the whole program.
//
//goscope:partial
type RiskSite struct {
	Func string
	When string // the first failure after which it shows
	More int    // how many other failures do
}

type assessment struct {
	risks map[string]*Risk
	order []string
}

func (s *assessment) add(kind, what, id, when string) {
	key := kind + "\x00" + what
	r := s.risks[key]
	if r == nil {
		r = &Risk{Kind: kind, What: what}
		s.risks[key] = r
		s.order = append(s.order, key)
	}
	if id == "" {
		return
	}
	if i := slices.IndexFunc(r.Sites, func(x RiskSite) bool { return x.Func == id }); i >= 0 {
		r.Sites[i].More++
		return
	}
	r.Sites = append(r.Sites, RiskSite{Func: id, When: when, More: 0})
}

// risks compares how both programs handle failures.
func risks(base, head *Program) []Risk {
	old := make(map[string]FuncView, len(base.Funcs))
	for _, f := range base.Funcs {
		old[f.ID] = f
	}
	reversible := make(map[string]bool)
	undos := make(map[string]bool)
	contracts := make(map[string]PortAssumption)
	for _, p := range base.Ledger.Ports {
		contracts[p.Label] = p
	}
	for _, p := range slices.Concat(base.Ledger.Ports, head.Ledger.Ports) {
		if p.Kind == config.KindUndo {
			undos[p.Label] = true
			reversible[shortLabel(p.Compensates)] = true
		}
	}

	out := &assessment{risks: make(map[string]*Risk), order: nil}
	for _, p := range head.Ledger.Ports {
		if was := contracts[p.Label]; was.Outcome == config.OutcomeThreeValued && p.Outcome != was.Outcome {
			out.add(riskUntracked, p.Label+": outcome="+was.Outcome+" -> outcome="+p.Outcome, "", "")
		}
	}
	for _, f := range byCause(old, head.Funcs) {
		assess(out, old[f.ID], f, undos)
	}

	list := make([]Risk, 0, len(out.order))
	for _, key := range out.order {
		list = append(list, *out.risks[key])
	}
	urgency := func(r Risk) int {
		n := 2 * severity(r.Kind)
		if !reversible[effectLabel(r.What)] {
			n++
		}
		return n
	}
	sort.SliceStable(list, func(i, j int) bool { return urgency(list[i]) < urgency(list[j]) })
	return list
}

// byCause puts the functions whose own code changed first. The others follow by the length of their
// ledgers, which puts callees before callers: the ledger of a caller repeats what fails below it.
func byCause(old map[string]FuncView, funcs []FuncView) []FuncView {
	out := slices.Clone(funcs)
	rank := func(f FuncView) int {
		if len(diffSteps(old[f.ID].Steps, f.Steps)) > 0 {
			return 0
		}
		return 1
	}
	sort.SliceStable(out, func(i, j int) bool {
		if a, b := rank(out[i]), rank(out[j]); a != b {
			return a < b
		}
		return len(out[i].Failures) < len(out[j].Failures)
	})
	return out
}

// assess compares one function with its former self, which is empty for a new function.
func assess(out *assessment, was, now FuncView, undos map[string]bool) {
	for _, f := range []FuncView{was, now} {
		for _, d := range f.Directives {
			if labels, ok := strings.CutPrefix(d, "undo "); ok {
				for _, l := range strings.Split(labels, ",") {
					undos[l] = true
				}
			}
		}
	}
	for _, label := range was.InferredEffects {
		switch {
		case !undos[label]:
		case !slices.Contains(now.InferredEffects, label):
			out.add(riskLost, label+" is no longer called", now.ID, "")
		case slices.Contains(now.ConditionalUndo, label) && !slices.Contains(was.ConditionalUndo, label):
			out.add(riskConditional, label+" runs on some paths only", now.ID, "")
		}
	}

	before := indexRows(was.Failures)
	for _, group := range groupRows(now.Failures) {
		rows, when := group.rows, describe(group.rows[0])
		past, exact := before.find(rows[0])
		for _, effect := range committedBy(rows) {
			undone, left := fateOf(effect, rows)
			undoneBefore, leftBefore := fateOf(effect, past)
			switch {
			case !left:
			case undoneBefore && !undone:
				out.add(riskLost, effect, now.ID, when)
			case undoneBefore && !leftBefore:
				out.add(riskConditional, effect, now.ID, when)
			case leftBefore:
			case exact || !leaves(effect, was.Failures):
				out.add(riskResidue, effect, now.ID, when)
			}
		}
		if !strings.HasSuffix(fateCode(rows[0]), fateUnknown) {
			continue
		}
		switch lands, landed := landsOf(rows), landsOf(past); {
		case ignores(rows) && !ignores(past):
			out.add(riskIgnored, lastPort(rows[0].Step), now.ID, when)
		case len(lands) > 0 && len(landed) > 0 && !slices.Equal(lands, landed):
			out.add(riskLands, lastPort(rows[0].Step)+": "+strings.Join(landed, "|")+" -> "+strings.Join(lands, "|"), now.ID, when)
		}
	}
}

// rowIndex finds the rows of a failure in another version of the function: at the same call, else at
// one of the same operation on the same way down, else wherever that operation fails.
type rowIndex [3]map[string][]FailureRow

func rowKeys(r FailureRow) [3]string {
	fate := fateCode(r)
	step := r.Step
	if fate == "exit" {
		step = ""
	}
	return [3]string{r.Site + "|" + step + "|" + fate, step + "|" + fate, lastPort(step) + "|" + fate}
}

func indexRows(rows []FailureRow) rowIndex {
	var out rowIndex
	for i := range out {
		out[i] = make(map[string][]FailureRow)
	}
	for _, r := range rows {
		for i, key := range rowKeys(r) {
			out[i][key] = append(out[i][key], r)
		}
	}
	return out
}

// find also says whether there are any.
func (x rowIndex) find(r FailureRow) ([]FailureRow, bool) {
	for i, key := range rowKeys(r) {
		if rows := x[i][key]; len(rows) > 0 {
			return rows, true
		}
	}
	return nil, false
}

type rowGroup struct{ rows []FailureRow }

// groupRows gathers what may follow one failure.
func groupRows(rows []FailureRow) []rowGroup {
	index := make(map[string]int)
	var out []rowGroup
	for _, r := range rows {
		key := rowKeys(r)[0]
		i, ok := index[key]
		if !ok {
			i = len(out)
			index[key] = i
			out = append(out, rowGroup{rows: nil})
		}
		out[i].rows = append(out[i].rows, r)
	}
	return out
}

// fateCode is the part of a row's ID that says how the operation failed, or "exit".
func fateCode(r FailureRow) string {
	id, _, _ := strings.Cut(r.ID, "~")
	if _, code, ok := strings.Cut(id, "."); ok {
		return code
	}
	return id
}

// lastPort drops the calls that lead to the failing operations of a step.
func lastPort(step string) string {
	parts := strings.Split(step, " then ")
	for i, p := range parts {
		if at := strings.LastIndex(p, " > "); at >= 0 {
			parts[i] = p[at+len(" > "):]
		}
	}
	return strings.Join(parts, " then ")
}

func effectLabel(effect string) string { return strings.TrimSuffix(effect, priorSuffix) }

func committedBy(rows []FailureRow) []string {
	var out []string
	for _, r := range rows {
		out = union(out, r.Committed)
	}
	return out
}

// fateOf says whether the effect is taken back in some of the rows, and whether it stays in some.
func fateOf(effect string, rows []FailureRow) (undone, left bool) {
	for _, r := range rows {
		switch {
		case slices.Contains(r.Residue, effect):
			left = true
		case slices.Contains(r.Committed, effect):
			undone = true
		}
	}
	return undone, left
}

func leaves(effect string, rows []FailureRow) bool {
	_, left := fateOf(effect, rows)
	return left
}

func ignores(rows []FailureRow) bool {
	return slices.ContainsFunc(rows, func(r FailureRow) bool {
		return slices.Contains(r.Flags, flagIgnored) || slices.Contains(r.Flags, flagUnchecked)
	})
}

func landsOf(rows []FailureRow) []string {
	var out []string
	for _, r := range rows {
		out = union(out, r.Lands)
	}
	sort.Strings(out)
	return out
}

func describe(r FailureRow) string {
	id, _, _ := strings.Cut(r.ID, "~")
	first, second, _ := strings.Cut(fateCode(r), "+")
	fates := map[string]string{fateError: " fails", fateRejected: " is REJECTED", fateUnknown: " is UNKNOWN"}
	step, then, twice := strings.Cut(r.Step, " then ")
	if first == "exit" {
		return "at a rejection"
	}
	out := "[" + id + "] when " + step + fates[first]
	if twice {
		out += " and " + then + fates[second]
	}
	return out
}

// formatRisks prints the risks in the requested functions, before anything else can be cut.
func formatRisks(bw *budget.Writer, risks []Risk, targets []string) {
	var lines []string
	for _, r := range risks {
		line := "! " + r.Kind + ": " + r.What
		shown := 0
		for _, s := range r.Sites {
			pkg, _, _ := strings.Cut(s.Func, ".")
			if !matches(targets, s.Func, pkg) {
				continue
			}
			shown++
			if shown > 1 {
				continue
			}
			line += " in " + s.Func
			if s.When != "" {
				line += " " + s.When
			}
			if s.More > 0 {
				line += fmt.Sprintf(" (+%d more)", s.More)
			}
		}
		if len(r.Sites) > 0 && shown == 0 {
			continue
		}
		if shown > 1 {
			line += fmt.Sprintf("; also in %d other func(s)", shown-1)
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		bw.Line("RISK none found: no compensation lost or made conditional, no new residue, no unknown outcome newly ignored")
		return
	}
	bw.Linef("RISK %d:", len(lines))
	for _, l := range lines[:min(maxRisks, len(lines))] {
		bw.Line(l)
	}
	if more := len(lines) - maxRisks; more > 0 {
		bw.Linef("(%d more risk(s) not shown)", more)
	}
}
