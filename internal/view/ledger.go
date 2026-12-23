package view

import (
	"go/types"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/local/goscope/internal/kernel"
)

// Ledger row flags.
const (
	flagUnchecked   = "UNCHECKED"          // the failure is never inspected
	flagSwallowed   = "SWALLOWED"          // the function reports success despite it
	flagContinues   = "CONTINUES"          // further effects commit after it
	flagIgnored     = "UNKNOWN-IGNORED"    // the function goes on, or succeeds, as if an open outcome were settled
	flagUndoUnknown = "UNDO-WHILE-UNKNOWN" // prerequisites are reversed while the outcome is open
)

//goscope:partial
type rankedRow struct {
	site   int
	fate   int
	second string
	undo   string // the undo column without local names
	row    FailureRow
}

func fateRank(f string) int {
	switch f {
	case fateError:
		return 0
	case fateRejected:
		return 1
	case fateUnknown:
		return 2
	}
	return 3
}

// ledger turns the explored paths into the partial-failure table.
func (v *machine) ledger() []FailureRow {
	sig, _ := v.x.f.Obj.Type().(*types.Signature)
	fallibleFunc := sig != nil && sig.Results().Len() > 0 && kernel.IsError(sig.Results().At(sig.Results().Len()-1).Type())
	normal := v.normalStates()

	seen := make(map[string]bool)
	var ranked []rankedRow
	add := func(r rankedRow) {
		r.row.Canon = strings.Join([]string{r.row.Canon, strings.Join(r.row.Committed, ","), strings.Join(r.row.Unknown, ","), r.undo, strings.Join(r.row.Flags, ",")}, " | ")
		key := strconv.Itoa(r.site) + "|" + strconv.Itoa(r.fate) + "|" + r.second + "|" + r.row.Action + "|" + r.row.Canon
		if !seen[key] {
			seen[key] = true
			ranked = append(ranked, r)
		}
	}

	for _, g := range v.outcomes() {
		p := g.p
		if p.fault == nil {
			if r, ok := v.exitRow(p); ok {
				add(r)
			}
			continue
		}
		f := p.fault
		site := v.x.order[f.site-1]
		later := v.later(p)

		var flags []string
		if !p.observed {
			flags = append(flags, flagUnchecked)
		}
		// A function without an error result can still say through its state that it failed.
		silent := fallibleFunc && p.errClass == "nil" || !fallibleFunc && len(p.hands) > 0
		swallowed := silent && !normal.tells(p)
		if swallowed {
			flags = append(flags, flagSwallowed)
		}
		// Storing the state that tells of the failure is not going on.
		if !swallowed {
			later = slices.DeleteFunc(later, func(e *effect) bool { return e.stores != "" && slices.Contains(p.lands(), e.stores) })
		}
		if len(later) > 0 {
			flags = append(flags, flagContinues+"("+strings.Join(names(later), ",")+")")
		}
		if f.fate == fateUnknown && (swallowed || slices.ContainsFunc(later, func(e *effect) bool { return v.a.external[e.label] || v.a.reversible(e.label) })) {
			flags = append(flags, flagIgnored)
		}
		if v.undoWhileUnknown(g.performed, f.secondPort, f.unknown) {
			flags = append(flags, flagUndoUnknown)
		}

		fateCode, step, second := f.fate, f.label, ""
		if f.second != "" {
			fateCode += "+" + f.secondFate
			step += " then " + f.second
			second = f.second + "." + f.secondFate
		}
		undo, canon := undoColumn(g.performed, g.residue, f.committed)
		lands := v.landing(g.lands)
		shown := unsaid(lands, p.ret)
		add(rankedRow{
			site: f.site, fate: fateRank(f.fate), second: second, undo: canon,
			row: FailureRow{
				ID:        strconv.Itoa(f.site) + "." + fateCode,
				Step:      step,
				Action:    joinAction(p.trail, p.ret) + shown,
				Committed: nonNil(names(f.committed)),
				Unknown:   nonNil(f.unknown),
				Undo:      undo,
				Residue:   nonNil(names(g.residue)),
				Lands:     nonNil(lands),
				Flags:     nonNil(flags),
				Site:      site.canon,
				Canon:     site.canon + " | " + f.port + " " + f.fate + " | " + second + " | " + joinAction(p.trailC, p.retCanon) + shown,
			},
		})
	}

	sort.SliceStable(ranked, func(i, j int) bool {
		a, b := ranked[i], ranked[j]
		switch {
		case a.site != b.site:
			return a.site < b.site
		case a.second != b.second:
			return a.second < b.second
		case a.fate != b.fate:
			return a.fate < b.fate
		case a.row.Action != b.row.Action:
			return a.row.Action < b.row.Action
		}
		return a.row.Canon < b.row.Canon
	})

	count := make(map[string]int)
	for _, r := range ranked {
		count[r.row.ID]++
	}
	next := make(map[string]int)
	out := make([]FailureRow, 0, len(ranked))
	for _, r := range ranked {
		id := r.row.ID
		if count[id] > 1 {
			next[id]++
			r.row.ID = id + "~" + strconv.Itoa(next[id])
		}
		out = append(out, r.row)
	}
	return out
}

// outcome is a path as the ledger shows it.
//
//goscope:partial
type outcome struct {
	p         *pstate
	performed []undoing // compensations after the failure
	residue   []*effect // what was committed before it and still is
	lands     []string  // the states handed back
}

// lands lists the states that the path certainly hands back.
func (p *pstate) lands() []string {
	var out []string
	for _, h := range p.hands {
		if h.Unknown || h.Unchanged {
			continue
		}
		for _, w := range h.Writes {
			out = union(out, []string{stateKey(h.Enum, w)})
		}
	}
	return out
}

// landing names the states that a path hands back.
func (v *machine) landing(lands []string) []string {
	var out []string
	for _, p := range v.paths {
		for _, h := range p.hands {
			for _, c := range h.Enum.Members {
				if slices.Contains(lands, stateKey(h.Enum, c.Val().ExactString())) {
					out = union(out, []string{c.Name()})
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// unsaid shows the states that the return statement does not mention itself.
func unsaid(lands []string, ret string) string {
	missing := slices.DeleteFunc(slices.Clone(lands), func(name string) bool { return strings.Contains(ret, name) })
	if len(missing) == 0 {
		return ""
	}
	return " => " + strings.Join(missing, "|")
}

// later lists what was committed after the failure. Repeating an operation that nothing takes back,
// such as writing a log, adds nothing new.
func (v *machine) later(p *pstate) []*effect {
	return slices.DeleteFunc(without(p.committed, p.fault.committed), func(e *effect) bool {
		return !v.a.reversible(e.label) && slices.ContainsFunc(p.fault.committed, func(o *effect) bool { return o.label == e.label })
	})
}

// outcomes prepares the paths for the ledger. Paths that differ only inside callees, in what they
// leave behind, are reduced to the best and the worst case once there are more than two.
func (v *machine) outcomes() []outcome {
	groups := make(map[string][]outcome)
	var order []string
	for i, p := range v.paths {
		o, key := outcome{p: p}, strconv.Itoa(i)
		if f := p.fault; f != nil {
			o.performed = p.undone[f.undoneAt:]
			for _, e := range f.committed {
				if slices.Contains(p.committed, e) {
					o.residue = append(o.residue, e)
				}
			}
			if p.errClass != "error" {
				o.lands = p.lands()
			}
			key = strings.Join([]string{
				strconv.Itoa(f.site), f.label, f.fate, f.second, f.secondFate, strings.Join(f.unknown, ","), strings.Join(names(f.committed), ","),
				joinAction(p.trailC, p.retCanon), p.errClass, strconv.FormatBool(p.observed), strings.Join(names(v.later(p)), ","),
			}, "|")
		}
		if groups[key] == nil {
			order = append(order, key)
		}
		groups[key] = append(groups[key], o)
	}
	var out []outcome
	for _, key := range order {
		out = append(out, extremes(groups[key])...)
	}
	return out
}

// extremes joins the outcomes that leave the same behind, and keeps at most two of the rest: the
// one that leaves the least, and one that leaves whatever any of them does.
func extremes(group []outcome) []outcome {
	var out []outcome
	for _, o := range group {
		i := slices.IndexFunc(out, func(x outcome) bool { return slices.Equal(details(x.residue), details(o.residue)) })
		if i < 0 {
			out = append(out, o)
			continue
		}
		out[i].performed, out[i].lands = either(out[i].performed, o.performed), union(out[i].lands, o.lands)
	}
	if len(out) < 3 {
		return out
	}
	least, most := out[0], out[0]
	for _, o := range out[1:] {
		if len(o.residue) < len(least.residue) {
			least = o
		}
		most.performed, most.lands = either(most.performed, o.performed), union(most.lands, o.lands)
		for _, e := range o.residue {
			if !slices.ContainsFunc(most.residue, func(x *effect) bool { return x.detail(canonOf) == e.detail(canonOf) }) {
				most.residue = append(slices.Clip(most.residue), e)
			}
		}
	}
	if len(least.residue) == len(most.residue) {
		return []outcome{most}
	}
	return []outcome{least, most}
}

func textOf(t *term) string  { return t.text }
func canonOf(t *term) string { return t.canon }

func details(list []*effect) []string {
	out := make([]string, 0, len(list))
	for _, e := range list {
		out = append(out, e.detail(canonOf))
	}
	return union(nil, out)
}

// normality holds the states in which the function leaves its object when nothing fails.
type normality struct {
	a      *analyzer
	states map[string]bool
	open   bool // there are others that the analysis cannot name
}

func stateKey(enum *kernel.Enum, val string) string { return enum.Key + "=" + val }

func (v *machine) normalStates() normality {
	n := normality{a: v.a, states: make(map[string]bool), open: false}
	for _, p := range v.paths {
		if p.fault != nil || p.errClass == "error" {
			continue
		}
		for _, h := range p.hands {
			n.open = n.open || h.Unknown
			for _, w := range h.Writes {
				n.states[stateKey(h.Enum, w)] = true
			}
		}
	}
	return n
}

// troublePattern matches the names of states that nobody takes for a success.
const troublePattern = `(?i)(doubt|unknown|uncertain|quarantin|reverting|fail|reject|error|broken|corrupt|stuck)`

// tells reports whether the state handed back reveals the failure: the function chose it, and it is
// neither the one it received nor one that stands for success. Where success has several states and
// this is one of them, only its name or a completed compensation speaks for it.
func (n normality) tells(p *pstate) bool {
	if len(p.hands) == 0 {
		return false
	}
	good := make(map[int]bool)
	for _, h := range p.hands {
		ok := len(h.Writes) > 0 && !h.Unknown && !h.Unchanged
		for _, w := range h.Writes {
			ok = ok && !slices.Contains(h.Received, w) && (!n.normal(h.Enum, w) || n.several() && (n.trouble(h.Enum, w) || compensated(p)))
		}
		good[h.Way] = good[h.Way] || ok
	}
	for _, ok := range good {
		if !ok {
			return false
		}
	}
	return true
}

func (n normality) normal(enum *kernel.Enum, val string) bool {
	return n.open || n.states[stateKey(enum, val)]
}

func (n normality) several() bool { return n.open || len(n.states) > 1 }

func (n normality) trouble(enum *kernel.Enum, val string) bool {
	return slices.ContainsFunc(enum.Members, func(c *types.Const) bool { return c.Val().ExactString() == val && n.a.trouble.MatchString(c.Name()) })
}

// compensated reports whether the path took back something after a forward operation failed.
func compensated(p *pstate) bool {
	f := p.fault
	return f != nil && f.second == "" && !f.undo && len(p.undone) > f.undoneAt
}

// exitRow reports a business rejection that leaves effects behind without any operation failing.
func (v *machine) exitRow(p *pstate) (rankedRow, bool) {
	if (p.errClass != "error" && p.errClass != "maybe") || (len(p.committed) == 0 && len(p.undone) == 0) {
		return rankedRow{}, false
	}
	undo, canon := undoColumn(p.undone, p.committed, p.committed)
	return rankedRow{
		site: len(v.x.order) + 1, fate: p.exitAt, undo: canon,
		row: FailureRow{
			ID:        "exit",
			Step:      "exit:" + strconv.Itoa(p.exitAt),
			Action:    p.ret,
			Committed: nonNil(names(p.committed)),
			Unknown:   []string{},
			Undo:      undo,
			Residue:   nonNil(names(p.committed)),
			Lands:     []string{},
			Flags:     []string{},
			Site:      p.retCanon,
			Canon:     "exit | " + p.retCanon,
		},
	}, true
}

// sometimes lists the compensations that only some of the executions without a failure perform.
func (v *machine) sometimes() []string {
	total := 0
	count := make(map[string]int)
	for _, p := range v.paths {
		if p.fault != nil || p.errClass == "error" {
			continue
		}
		total++
		once := make(map[string]bool)
		for _, u := range p.undone {
			once[u.label] = once[u.label] || !u.maybe
		}
		for label, certain := range once {
			count[label] += 0
			if certain {
				count[label]++
			}
		}
	}
	out := []string{}
	for label, n := range count {
		if n < total {
			out = append(out, label)
		}
	}
	sort.Strings(out)
	return out
}

func (v *machine) undoWhileUnknown(performed []undoing, second string, unknown []string) bool {
	attempted := make([]string, 0, len(performed)+1)
	for _, u := range performed {
		attempted = append(attempted, u.label)
	}
	if second != "" {
		attempted = append(attempted, second)
	}
	prior := slices.DeleteFunc(slices.Clone(unknown), func(u string) bool { return second != "" && u == second })
	return len(prior) > 0 && len(attempted) > 0 && !v.compensatesAny(attempted, prior)
}

func (v *machine) compensatesAny(performed, unknown []string) bool {
	for _, u := range performed {
		for _, target := range v.a.pairing[u] {
			if slices.Contains(unknown, target) {
				return true
			}
		}
	}
	return false
}

func joinAction(trail []string, terminal string) string {
	return strings.Join(append(append([]string(nil), trail...), terminal), "; ")
}

// undoColumn says what was taken back and what was not, for the reader and without local names. The
// arguments of an operation are shown when another call of it was taken back.
func undoColumn(performed []undoing, residue, committed []*effect) (text, canon string) {
	render := func(pick func(*term) string) string {
		var parts, ran, left []string
		for _, u := range performed {
			if sure := slices.Contains(performed, undoing{label: u.label, maybe: false}); sure {
				u.maybe = false
			}
			ran = append(ran, u.String())
		}
		if len(ran) > 0 {
			parts = append(parts, strings.Join(union(nil, ran), ","))
		}
		for _, e := range residue {
			partly := slices.ContainsFunc(committed, func(o *effect) bool { return o.name() == e.name() && !slices.Contains(residue, o) })
			if partly && len(e.args) > 0 {
				left = append(left, e.detail(pick))
			} else {
				left = append(left, e.name())
			}
		}
		if len(left) > 0 {
			parts = append(parts, "NONE("+strings.Join(union(nil, left), ",")+")")
		}
		if len(parts) == 0 {
			return "-"
		}
		return strings.Join(parts, "; ")
	}
	return render(textOf), render(canonOf)
}

func nonNil(s []string) []string {
	return append([]string{}, s...)
}
