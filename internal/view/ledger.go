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
	flagUndoUnknown = "UNDO-WHILE-UNKNOWN" // prerequisites are reversed while the outcome is open
)

//goscope:partial
type rankedRow struct {
	site   int
	fate   int
	second string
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

	seen := make(map[string]bool)
	var ranked []rankedRow
	add := func(r rankedRow) {
		r.row.Canon = strings.Join([]string{r.row.Canon, strings.Join(r.row.Committed, ","), strings.Join(r.row.Unknown, ","), r.row.Undo, strings.Join(r.row.Flags, ",")}, " | ")
		key := strconv.Itoa(r.site) + "|" + strconv.Itoa(r.fate) + "|" + r.second + "|" + r.row.Action + "|" + r.row.Canon
		if !seen[key] {
			seen[key] = true
			ranked = append(ranked, r)
		}
	}

	for _, p := range v.paths {
		if p.fault == nil {
			if r, ok := v.exitRow(p); ok {
				add(r)
			}
			continue
		}
		f := p.fault
		site := v.x.order[f.site-1]
		performed := p.undone[min(f.undoneAt, len(p.undone)):]
		var residue, later []string
		for _, c := range p.committed {
			if slices.Contains(f.committed, c) {
				residue = append(residue, c)
			} else {
				later = append(later, c)
			}
		}

		var flags []string
		if !p.observed {
			flags = append(flags, flagUnchecked)
		}
		if fallibleFunc && p.errClass == "nil" {
			flags = append(flags, flagSwallowed)
		}
		if len(later) > 0 {
			flags = append(flags, flagContinues+"("+strings.Join(later, ",")+")")
		}
		if v.undoWhileUnknown(performed, f.second, f.unknown) {
			flags = append(flags, flagUndoUnknown)
		}

		fateCode := f.fate
		step := f.label
		if f.second != "" {
			fateCode += "+E"
			step += " then " + f.second
		}
		add(rankedRow{
			site: f.site, fate: fateRank(f.fate), second: f.second,
			row: FailureRow{
				ID:        strconv.Itoa(f.site) + "." + fateCode,
				Step:      step,
				Action:    joinAction(p.trail, p.ret),
				Committed: nonNil(f.committed),
				Unknown:   nonNil(f.unknown),
				Undo:      undoColumn(performed, residue, f.committed),
				Flags:     nonNil(flags),
				Canon:     site.canon + " | " + f.fate + " | " + f.second + " | " + joinAction(p.trailC, p.retCanon),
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

// exitRow reports a business rejection that leaves effects behind without any operation failing.
func (v *machine) exitRow(p *pstate) (rankedRow, bool) {
	if (p.errClass != "error" && p.errClass != "maybe") || (len(p.committed) == 0 && len(p.undone) == 0) {
		return rankedRow{}, false
	}
	return rankedRow{
		site: len(v.x.order) + 1, fate: p.exitAt,
		row: FailureRow{
			ID:        "exit",
			Step:      "exit:" + strconv.Itoa(p.exitAt),
			Action:    p.ret,
			Committed: nonNil(p.committed),
			Unknown:   []string{},
			Undo:      undoColumn(p.undone, p.committed, p.committed),
			Flags:     []string{},
			Canon:     "exit | " + p.retCanon,
		},
	}, true
}

func (v *machine) undoWhileUnknown(performed []string, second string, unknown []string) bool {
	if len(unknown) == 0 {
		return false
	}
	var priorUnknown []string
	for _, u := range unknown {
		if second == "" || u != second {
			priorUnknown = append(priorUnknown, u)
		}
	}
	if len(priorUnknown) == 0 {
		return false
	}
	attempted := performed
	if second != "" {
		attempted = append(slices.Clone(performed), second)
	}
	return len(attempted) > 0 && !v.compensatesAny(attempted, priorUnknown)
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

func undoColumn(performed, residue, committed []string) string {
	var parts []string
	if len(performed) > 0 {
		parts = append(parts, strings.Join(performed, ","))
	}
	switch {
	case len(residue) > 0:
		parts = append(parts, "NONE("+strings.Join(residue, ",")+")")
	case len(performed) == 0 && len(committed) > 0:
		parts = append(parts, "NONE("+strings.Join(committed, ",")+")")
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, "; ")
}

func nonNil(s []string) []string {
	return append([]string{}, s...)
}
