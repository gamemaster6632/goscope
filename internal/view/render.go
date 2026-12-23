package view

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/local/goscope/internal/budget"
)

// NormalizeTargets canonicalizes CLI/MCP targets ("./a/b/...", "order.Submit", "Submit").
func NormalizeTargets(targets []string) []string {
	var out []string
	for _, t := range targets {
		t = strings.TrimSpace(strings.ReplaceAll(t, `\`, "/"))
		t = strings.TrimPrefix(strings.TrimSuffix(t, "/..."), "./")
		if t == "" || t == "." || t == "..." {
			return nil // the whole module
		}
		out = append(out, strings.TrimSuffix(t, "/"))
	}
	return out
}

// matches reports whether a function or leaf ID is selected by the targets.
func matches(targets []string, id, pkg string) bool {
	if len(targets) == 0 {
		return true
	}
	for _, t := range targets {
		if pkg == t || strings.HasPrefix(pkg, t+"/") || id == t || strings.HasSuffix(id, "."+t) || strings.HasSuffix(id, "/"+t) {
			return true
		}
	}
	return false
}

// UnmatchedTargets lists targets that select no viewed function.
func UnmatchedTargets(p *Program, targets []string) []string {
	var out []string
	for _, t := range targets {
		found := false
		for _, f := range p.Funcs {
			found = found || matches([]string{t}, f.ID, f.Package)
		}
		if !found {
			out = append(out, t)
		}
	}
	return out
}

func braces(items []string) string { return "{" + strings.Join(items, ", ") + "}" }

func rowPair(inferred, declared []string, has bool) string {
	s := braces(inferred)
	switch {
	case !has:
		return s + " declared=none-stated"
	case slices.Equal(inferred, declared):
		return s + " declared=same"
	}
	return s + " declared=" + braces(declared)
}

func list(items []string) string {
	if len(items) == 0 {
		return "-"
	}
	return strings.Join(items, ",")
}

// stepLine formats one choreography line at its nesting depth.
func stepLine(s Step) string {
	line := strings.Repeat("  ", s.Depth+1) + s.Text
	if s.Note != "" {
		line += "  ; pure " + s.Note
	}
	return line
}

func rowLine(r FailureRow) string {
	undo := r.Undo
	if len(r.Flags) > 0 {
		undo += " !" + strings.Join(r.Flags, " !")
	}
	return "  " + r.ID + " | " + r.Step + " | " + r.Action + " | " + list(r.Committed) + " | " + list(r.Unknown) + " | " + undo
}

// When the budget is tight, lines get space in this order (see budget.Layout): a long ledger may not
// push out what the reader has to know about the whole program.
const (
	rankHeader   = iota
	rankSummary  // state matrices, and what takes one line to say about the whole selection
	rankTrusted  // unknown effects, port contracts, aborts, and unverified leaves, one by one
	rankVerified // pure leaves the kernel has checked, and remarks
	rankFunc     // headings of functions and ledgers, kernel violations
	rankFlagged  // flagged ledger rows
	rankDetail
)

// chosen is the part of the program that the targets select.
type chosen struct {
	whole   bool // there are no targets
	funcs   []FuncView
	ids     map[string]bool // of funcs
	unknown []Site
}

// Render produces the budget-capped text projection of the selected functions: the header, the state
// matrices, and the assumptions, then the functions one by one.
func Render(p *Program, targets []string, maxBytes int) string {
	// However long the first sections are, they leave some space to the functions.
	out := budget.NewLayout(maxBytes, 100, 90, 75, 50)
	sel := chosen{whole: len(targets) == 0, funcs: nil, ids: make(map[string]bool), unknown: nil}
	violations, rows, warnings := 0, 0, 0
	for _, f := range p.Funcs {
		if matches(targets, f.ID, f.Package) {
			sel.funcs = append(sel.funcs, f)
			sel.ids[f.ID] = true
			violations += len(f.Violations)
			rows += len(f.Failures)
			for _, r := range f.Failures {
				if len(r.Flags) > 0 {
					warnings++
				}
			}
		}
	}
	for _, a := range p.Ledger.Aborts {
		if strings.HasPrefix(a.Text, "kernel violation: ") {
			violations++
		}
	}
	for _, u := range p.Ledger.Unknown {
		if sel.ids[u.Func] {
			sel.unknown = append(sel.unknown, u)
		}
	}

	out.Block("").Head(rankHeader, fmt.Sprintf("SEMANTIC_VIEW module=%s logic=%s pure=%s", p.Module, braces(p.Logic), braces(p.Pure)))
	out.Block("").Head(rankHeader, fmt.Sprintf("functions=%d/%d failure_rows=%d ledger_warnings=%d unknown_effects=%d kernel_violations=%d", len(sel.funcs), len(p.Funcs), rows, warnings, len(sel.unknown), violations))
	errs := out.Block("errors")
	for _, e := range p.Errors {
		errs.Item(rankSummary, "ERROR (view is unreliable): "+e)
	}
	for _, m := range p.Matrices {
		if sel.whole || slices.ContainsFunc(m.Events, func(e string) bool {
			name, _, _ := strings.Cut(e, "(")
			return sel.ids[name]
		}) {
			renderMatrix(out, m)
		}
	}
	renderAssumptions(out, p, sel)
	for _, f := range sel.funcs {
		renderFunc(out, f)
	}
	return out.String()
}

func renderMatrix(out *budget.Layout, m StateMatrix) {
	b := out.Block("states")
	b.Head(rankSummary, "== STATE_MATRIX "+m.State+" (state x event -> next)")
	events := make([]string, len(m.Events))
	for i, e := range m.Events {
		events[i] = e[strings.LastIndexByte(e[:len(e)-len(suffixOf(e))], '.')+1:]
	}
	b.Head(rankSummary, "  state | "+strings.Join(events, " | "))
	for i, state := range m.States {
		b.Item(rankSummary, "  "+state+" | "+strings.Join(m.Cells[i], " | "))
	}
}

func renderFunc(out *budget.Layout, f FuncView) {
	head := "== " + f.ID + " @ " + f.Position
	if !f.Governed {
		head += " [ungoverned: not in logic_packages]"
	}
	if len(f.Violations) > 0 {
		head += " [KERNEL FAIL " + strconv.Itoa(len(f.Violations)) + "]"
	}
	fn := out.Block("contract lines")
	fn.Head(rankFunc, head)
	fn.Item(rankDetail, f.Signature)
	for _, d := range f.Directives {
		if strings.HasPrefix(d, "transition ") || strings.HasPrefix(d, "undo ") {
			fn.Item(rankDetail, "directive: "+d)
		}
	}
	fn.Item(rankDetail, "effects: "+rowPair(f.InferredEffects, f.DeclaredEffects, f.HasEffects))
	fn.Item(rankDetail, "errors: "+rowPair(f.InferredErrors, f.DeclaredErrors, f.HasErrors))
	if len(f.ConditionalUndo) > 0 {
		fn.Item(rankDetail, "undo on some paths only: "+braces(f.ConditionalUndo))
	}

	b := fn.Block("steps")
	b.Head(rankDetail, "choreography:")
	for _, s := range f.Steps {
		b.Item(rankDetail, stepLine(s))
	}

	b = fn.Block("ledger rows")
	rank := func(r FailureRow) int {
		if len(r.Flags) > 0 {
			return rankFlagged
		}
		return rankDetail
	}
	if len(f.Failures) == 0 {
		b.Head(rankFunc, "partial-failure ledger: no fallible operations")
	} else {
		first := rankDetail
		for _, r := range f.Failures {
			first = min(first, rank(r))
		}
		b.Head(rankFunc, "partial-failure ledger:")
		b.Head(first, "  # | step | on failure | committed | unknown | undo")
	}
	for _, r := range f.Failures {
		b.Item(rank(r), rowLine(r))
	}

	b = fn.Block("violations")
	for _, v := range f.Violations {
		b.Item(rankFunc, fmt.Sprintf("  violation L%d [%s] %s", v.Line, v.Rule, v.Msg))
	}
}

// suffixOf returns the "(Variant)" tail of an event name.
func suffixOf(event string) string {
	if i := strings.LastIndexByte(event, '('); i > 0 && strings.HasSuffix(event, ")") && event[i-1] != '.' {
		return event[i:]
	}
	return ""
}

func renderAssumptions(out *budget.Layout, p *Program, sel chosen) {
	all := out.Block("unknown effects")
	all.Head(rankSummary, "== ASSUMPTIONS")
	all.Head(rankSummary, "unknown_effects="+strconv.Itoa(len(sel.unknown)))
	for _, u := range sel.unknown {
		all.Item(rankTrusted, fmt.Sprintf("  ? %s L%d %s", u.Func, u.Line, u.Text))
	}

	b := all.Block("port contracts")
	for _, pa := range p.Ledger.Ports {
		source := "declared"
		if !pa.Declared {
			source = "ASSUMED: no contract"
		}
		line := "port " + pa.Label + " kind=" + pa.Kind + " outcome=" + pa.Outcome + " idempotent=" + strconv.FormatBool(pa.Idempotent)
		if pa.Compensates != "" {
			line += " compensates=" + pa.Compensates
		}
		rank := rankVerified // of no concern to the selected functions
		if slices.ContainsFunc(sel.funcs, func(f FuncView) bool { return slices.Contains(f.InferredEffects, pa.Label) }) {
			rank = rankTrusted
		}
		b.Item(rank, line+" ["+source+"]")
	}

	b = all.Block("aborts")
	aborts := 0
	for _, a := range p.Ledger.Aborts {
		if sel.ids[a.Func] || strings.HasPrefix(a.Text, "kernel violation: ") {
			b.Item(rankTrusted, fmt.Sprintf("abort/violation %s L%d %s", a.Func, a.Line, a.Text))
			aborts++
		}
	}
	if aborts == 0 {
		b.Head(rankSummary, "implicit_aborts=0")
	}

	b = all.Block("pure leaves")
	b.Head(rankSummary, "elided pure leaves:")
	for _, l := range p.Leaves {
		used := slices.ContainsFunc(l.UsedBy, func(id string) bool { return sel.ids[id] })
		if !used && !sel.whole {
			continue
		}
		rank, tag := rankVerified, ""
		if l.Role != "pure" {
			rank, tag = rankTrusted, " [NOT in a pure package: unverified]"
		}
		b.Item(rank, fmt.Sprintf("  %s #%s lines=%d branches=%d%s", l.ID, l.Short(), l.Lines, l.Branches, tag))
	}

	b = all.Block("remarks")
	if len(p.Ledger.Intrinsics) > 0 {
		b.Item(rankVerified, "stdlib assumed pure: "+strings.Join(p.Ledger.Intrinsics, ", "))
	}
	if len(p.Ledger.Immutable) > 0 {
		b.Item(rankSummary, "assumed immutable: "+strings.Join(p.Ledger.Immutable, ", "))
	}
	for _, n := range p.Ledger.Notes {
		rank := rankVerified
		if strings.HasSuffix(n, pathLimit) {
			rank = rankSummary
		}
		b.Item(rank, "note: "+n)
	}
}
