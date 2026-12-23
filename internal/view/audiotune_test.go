package view_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/local/goscope/internal/view"
)

// The audiotune example is the project whose findings the path conditions, the state summaries, and
// the budget priorities answer; see its DOGFOOD_FEEDBACK.md.

const (
	tunerGo  = "internal/tuner/workflow.go"
	policyGo = "internal/policy/policy.go"
	auditDir = "//goscope:transition Idle, RolledBack -> Audited"
)

func copyAudiotune(t *testing.T) string {
	return copyTree(t, filepath.Join("..", "..", "examples", "audiotune"))
}

// matrixRows spells the single matrix of the program row by row.
func matrixRows(t *testing.T, p *view.Program) []string {
	t.Helper()
	if len(p.Matrices) != 1 {
		t.Fatalf("got %d matrices, want 1", len(p.Matrices))
	}
	var out []string
	for i, state := range p.Matrices[0].States {
		out = append(out, state+" | "+strings.Join(p.Matrices[0].Cells[i], " | "))
	}
	return out
}

func TestAudiotune(t *testing.T) {
	s := observe(t, copyAudiotune(t))
	if len(s.kernel) != 0 || len(s.prog.Errors) != 0 {
		t.Fatalf("the example must be clean: %v %v", s.kernel, s.prog.Errors)
	}

	t.Run("ledger", func(t *testing.T) {
		for name, want := range map[string]int{"Audit": 1, "ExportEQProfile": 5, "Optimize": 31, "Rollback": 4} {
			if got := len(funcView(t, s.prog, "internal/tuner."+name).Failures); got != want {
				t.Errorf("%s has %d ledger rows, want %d", name, got, want)
			}
		}
		// A row may not claim that a change was made and, at the same time, that its guard failed.
		guards := map[string]string{
			"AudioSettings.Apply": "s.Plan.NeedsAudioPatch",
			"PowerSettings.Apply": "s.Plan.NeedsPowerPatch && s.Snapshot.IsAdmin",
		}
		for _, r := range funcView(t, s.prog, "internal/tuner.Optimize").Failures {
			if r.Undo == "NONE(AudioSettings.Apply)" || strings.HasSuffix(r.Undo, "; NONE(AudioSettings.Apply)") {
				t.Errorf("row %s claims that audio settings stay changed although everything else was undone: %s", r.ID, r.Action)
			}
			for op, guard := range guards {
				done := slices.Contains(r.Committed, op) || strings.HasPrefix(r.Step, op)
				if done && strings.Contains(r.Action, "[unless "+guard+"]") || !done && strings.Contains(r.Action, "[when "+guard+"]") {
					t.Errorf("row %s contradicts itself about %s: committed %v, then %s", r.ID, op, r.Committed, r.Action)
				}
			}
		}
	})

	t.Run("matrix", func(t *testing.T) {
		want := []string{
			"StateIdle | StateAudited | reject | reject",
			"StateAudited | reject | StateOptimized | reject",
			"StateOptimized | reject | reject | StateRolledBack",
			"StateRolledBack | StateAudited | reject | reject",
		}
		if got := matrixRows(t, s.prog); !slices.Equal(got, want) {
			t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})

	t.Run("budget", func(t *testing.T) {
		full := view.Render(s.prog, nil, 1<<20)
		if strings.Contains(full, "omitted") || !strings.HasPrefix(full, "SEMANTIC_VIEW ") {
			t.Fatalf("the full view is cut:\n%s", full)
		}
		matrix := full[strings.Index(full, "== STATE_MATRIX"):strings.Index(full, "== ASSUMPTIONS")]
		assumptions := full[strings.Index(full, "== ASSUMPTIONS"):strings.Index(full, "== internal/tuner.Audit")]
		for _, n := range []string{"unknown_effects=0", "port Verifier.Check", "port EQConfigStore.Verify", "implicit_aborts=0", "internal/policy.Score #", "assumed immutable: "} {
			if !strings.Contains(assumptions, n) {
				t.Fatalf("the assumptions do not mention %q:\n%s", n, assumptions)
			}
		}
		for _, maxBytes := range []int{300, 600, 1000, 2000, 4000, 8000, 12000, 20000} {
			out := view.Render(s.prog, nil, maxBytes)
			if len(out) > maxBytes {
				t.Errorf("budget %d: %d bytes", maxBytes, len(out))
			}
			if len(full) <= maxBytes {
				if out != full {
					t.Errorf("budget %d: the view fits but is cut", maxBytes)
				}
				continue
			}
			want := []string{"SEMANTIC_VIEW ", "failure_rows=41", "lines omitted; raise -budget]"}
			if maxBytes >= 600 {
				want = append(want, "== STATE_MATRIX", "== ASSUMPTIONS", "unknown_effects=0")
			}
			if maxBytes >= 1000 {
				want = append(want, matrix, "assumed immutable: ", "implicit_aborts=0")
			}
			if maxBytes >= 4000 {
				want = append(want, "port EQConfigStore.Verify", "port Verifier.Check", "== internal/tuner.Optimize @", "ledger rows omitted")
			}
			if maxBytes >= 8000 {
				want = append(want, assumptions)
			}
			for _, w := range want {
				if !strings.Contains(out, w) {
					t.Errorf("budget %d drops %q:\n%s", maxBytes, w, out)
				}
			}
			// Every section that is shown in part says so where the rest is missing.
			for _, section := range strings.Split(out, "\n== ")[1:] {
				name, _, _ := strings.Cut(section, "\n")
				if !strings.Contains(full, "== "+strings.TrimSuffix(section, "\n")) && !strings.Contains(section, " omitted") {
					t.Errorf("budget %d cuts %s silently:\n%s", maxBytes, name, section)
				}
			}
		}
	})
}

// TestAudiotuneUndeclaredTransition is the reported case: the directive forgets one source state while
// a pure helper writes the next state.
func TestAudiotuneUndeclaredTransition(t *testing.T) {
	const row = "StateRolledBack | StateAudited | reject | reject"
	for _, tc := range []struct {
		name  string
		edits []edit
		rows  []string
		finds []string
	}{
		{
			name:  "source",
			edits: []edit{{tunerGo, auditDir, "//goscope:transition Idle -> Audited"}},
			rows:  []string{"StateIdle | StateAudited | reject | reject", row},
			finds: []string{"logic-effect-row Audit accepts undeclared source state StateRolledBack and moves it to StateAudited (add it to //goscope:transition, or reject it)"},
		},
		{
			name:  "target",
			edits: []edit{{policyGo, "next.State = domain.StateAudited", "next.State = domain.StateOptimized"}},
			rows:  []string{"StateIdle | StateOptimized | reject | reject", "StateRolledBack | StateOptimized | reject | reject"},
			finds: []string{
				"logic-effect-row Audit moves StateIdle to StateOptimized, outside its declared //goscope:transition targets",
				"logic-effect-row Audit moves StateRolledBack to StateOptimized, outside its declared //goscope:transition targets",
			},
		},
		{
			name:  "undetermined",
			edits: []edit{{policyGo, "next.State = domain.StateAudited", "next.State = s.State + 1"}},
			rows:  []string{"StateIdle | unknown (declared StateAudited) | reject | reject"},
			finds: []string{"logic-effect-row Audit hands on a state that cannot be determined when it starts from StateIdle, StateRolledBack, so its //goscope:transition is unverified (set the state to a constant, directly or in a pure helper)"},
		},
		{
			name:  "no directive",
			edits: []edit{{tunerGo, auditDir + "\n", ""}},
			rows:  []string{"StateIdle | StateAudited | reject | reject", row},
			finds: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := copyAudiotune(t)
			apply(t, dir, tc.edits)
			s := observe(t, dir)
			got := matrixRows(t, s.prog)
			for _, want := range tc.rows {
				if !slices.Contains(got, want) {
					t.Errorf("the matrix misses %q:\n%s", want, strings.Join(got, "\n"))
				}
			}
			for _, want := range tc.finds {
				if !s.kernel[want] {
					t.Errorf("no finding %q in %v", want, s.kernel)
				}
			}
			if len(s.kernel) != len(tc.finds) {
				t.Errorf("got %d findings, want %d: %v", len(s.kernel), len(tc.finds), s.kernel)
			}
		})
	}
}
