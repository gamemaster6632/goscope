package view

import (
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

// Render produces the budget-capped text projection of the selected functions.
func Render(p *Program, targets []string, maxBytes int) string {
	bw := budget.New(maxBytes)
	var funcs []FuncView
	ids := make(map[string]bool)
	violations, rows, warnings := 0, 0, 0
	for _, f := range p.Funcs {
		if matches(targets, f.ID, f.Package) {
			funcs = append(funcs, f)
			ids[f.ID] = true
			violations += len(f.Violations)
			rows += len(f.Failures)
			for _, r := range f.Failures {
				if len(r.Flags) > 0 {
					warnings++
				}
			}
		}
	}
	other := 0
	for _, a := range p.Ledger.Aborts {
		if strings.HasPrefix(a.Text, "kernel violation: ") {
			other++
		}
	}
	unknown := 0
	for _, u := range p.Ledger.Unknown {
		if ids[u.Func] {
			unknown++
		}
	}

	bw.Linef("SEMANTIC_VIEW module=%s logic=%s pure=%s", p.Module, braces(p.Logic), braces(p.Pure))
	bw.Linef("functions=%d/%d failure_rows=%d ledger_warnings=%d unknown_effects=%d kernel_violations=%d", len(funcs), len(p.Funcs), rows, warnings, unknown, violations+other)
	for _, e := range p.Errors {
		bw.Linef("ERROR (view is unreliable): %s", e)
	}

	for _, f := range funcs {
		head := "== " + f.ID + " @ " + f.Position
		if !f.Governed {
			head += " [ungoverned: not in logic_packages]"
		}
		if len(f.Violations) > 0 {
			head += " [KERNEL FAIL " + strconv.Itoa(len(f.Violations)) + "]"
		}
		bw.Line(head)
		bw.Line(f.Signature)
		for _, d := range f.Directives {
			if strings.HasPrefix(d, "transition ") || strings.HasPrefix(d, "undo ") {
				bw.Line("directive: " + d)
			}
		}
		bw.Line("effects: " + rowPair(f.InferredEffects, f.DeclaredEffects, f.HasEffects))
		bw.Line("errors: " + rowPair(f.InferredErrors, f.DeclaredErrors, f.HasErrors))
		bw.Line("choreography:")
		for _, s := range f.Steps {
			bw.Line(stepLine(s))
		}
		if len(f.Failures) == 0 {
			bw.Line("partial-failure ledger: no fallible operations")
		} else {
			bw.Line("partial-failure ledger:")
			bw.Line("  # | step | on failure | committed | unknown | undo")
			for _, r := range f.Failures {
				bw.Line(rowLine(r))
			}
		}
		for _, v := range f.Violations {
			bw.Linef("  violation L%d [%s] %s", v.Line, v.Rule, v.Msg)
		}
	}

	for _, m := range p.Matrices {
		if len(targets) > 0 && !slices.ContainsFunc(m.Events, func(e string) bool {
			name, _, _ := strings.Cut(e, "(")
			return ids[name]
		}) {
			continue
		}
		bw.Linef("== STATE_MATRIX %s (state x event -> next)", m.State)
		events := make([]string, len(m.Events))
		for i, e := range m.Events {
			events[i] = e[strings.LastIndexByte(e[:len(e)-len(suffixOf(e))], '.')+1:]
		}
		bw.Line("  state | " + strings.Join(events, " | "))
		for i, state := range m.States {
			bw.Line("  " + state + " | " + strings.Join(m.Cells[i], " | "))
		}
	}

	renderAssumptions(bw, p, targets, ids, unknown)
	return bw.String()
}

// suffixOf returns the "(Variant)" tail of an event name.
func suffixOf(event string) string {
	if i := strings.LastIndexByte(event, '('); i > 0 && strings.HasSuffix(event, ")") && event[i-1] != '.' {
		return event[i:]
	}
	return ""
}

func renderAssumptions(bw *budget.Writer, p *Program, targets []string, ids map[string]bool, unknown int) {
	bw.Line("== ASSUMPTIONS")
	bw.Linef("unknown_effects=%d", unknown)
	for _, u := range p.Ledger.Unknown {
		if ids[u.Func] {
			bw.Linef("  ? %s L%d %s", u.Func, u.Line, u.Text)
		}
	}
	for _, pa := range p.Ledger.Ports {
		source := "declared"
		if !pa.Declared {
			source = "ASSUMED: no contract"
		}
		line := "port " + pa.Label + " kind=" + pa.Kind + " outcome=" + pa.Outcome + " idempotent=" + strconv.FormatBool(pa.Idempotent)
		if pa.Compensates != "" {
			line += " compensates=" + pa.Compensates
		}
		bw.Line(line + " [" + source + "]")
	}
	aborts := 0
	for _, a := range p.Ledger.Aborts {
		if ids[a.Func] || strings.HasPrefix(a.Text, "kernel violation: ") {
			bw.Linef("abort/violation %s L%d %s", a.Func, a.Line, a.Text)
			aborts++
		}
	}
	if aborts == 0 {
		bw.Line("implicit_aborts=0")
	}
	bw.Line("elided pure leaves:")
	for _, l := range p.Leaves {
		used := slices.ContainsFunc(l.UsedBy, func(id string) bool { return ids[id] })
		if !used && len(targets) > 0 {
			continue
		}
		tag := ""
		if l.Role != "pure" {
			tag = " [NOT in a pure package: unverified]"
		}
		bw.Linef("  %s #%s lines=%d branches=%d%s", l.ID, l.Short(), l.Lines, l.Branches, tag)
	}
	if len(p.Ledger.Intrinsics) > 0 {
		bw.Line("stdlib assumed pure: " + strings.Join(p.Ledger.Intrinsics, ", "))
	}
	if len(p.Ledger.Immutable) > 0 {
		bw.Line("assumed immutable: " + strings.Join(p.Ledger.Immutable, ", "))
	}
	for _, n := range p.Ledger.Notes {
		bw.Line("note: " + n)
	}
}
