// Package audit checks what goscope says about code against what the code does.
package audit

import (
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const fixture = "testdata/v06bugs"

// goscope builds the tool from this repository and returns a function that runs it on the fixture.
func goscope(t *testing.T) func(args ...string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "goscope.exe")
	build := exec.Command("go", "build", "-o", bin, "./cmd/goscope")
	build.Dir = filepath.Join("..", "..", "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build goscope: %v\n%s", err, out)
	}
	return func(args ...string) string {
		t.Helper()
		out, err := exec.Command(bin, args...).Output()
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				t.Fatalf("goscope %v: %v\n%s%s", args, err, out, exit.Stderr)
			}
			t.Fatalf("goscope %v: %v", args, err)
		}
		return string(out)
	}
}

type ledgerRow struct {
	ID        string   `json:"id"`
	Committed []string `json:"committed"`
	Unknown   []string `json:"unknown"`
	Undo      string   `json:"undo"`
	Flags     []string `json:"flags"`
}

func (r ledgerRow) String() string {
	return strings.Join([]string{r.ID, strings.Join(r.Committed, ","), strings.Join(r.Unknown, ","), r.Undo, strings.Join(r.Flags, ",")}, " | ")
}

// TestV06Bugs pins the ledgers that goscope v0.6 prints for the functions in testdata/v06bugs. They
// are wrong, or silent, in the way that truth describes. A failure here means that goscope changed:
// if a bug is fixed, assert the correct rows instead and update DOGFOOD_FEEDBACK.md.
func TestV06Bugs(t *testing.T) {
	run := goscope(t)
	if out := run("check", "-dir", fixture, "./..."); !strings.Contains(out, "issues=0") {
		t.Fatalf("the fixture must pass check, or its ledgers prove nothing:\n%s", out)
	}
	var program struct {
		Funcs []struct {
			Name     string      `json:"name"`
			Failures []ledgerRow `json:"failures"`
		} `json:"funcs"`
	}
	if err := json.Unmarshal([]byte(run("view", "-dir", fixture, "-json", "./...")), &program); err != nil {
		t.Fatal(err)
	}
	ledgers := make(map[string][]string)
	for _, f := range program.Funcs {
		rows := []string{}
		for _, r := range f.Failures {
			rows = append(rows, r.String())
		}
		ledgers[f.Name] = rows
	}

	// Rows read: id | committed | unknown | undo | flags.
	for _, tc := range []struct {
		fn, truth string
		today     []string
	}{
		{"Bug1TwoRenames", "3.E leaves the first rename in place: NONE(Store.Rename) is missing", []string{
			"1.E |  |  | - | ",
			"2.E | Store.Rename |  | NONE(Store.Rename) | ",
			"3.E | Store.Rename |  | Store.RenameBack | ",
			"3.E+E | Store.Rename | Store.RenameBack | NONE(Store.Rename) | ",
		}},
		{"Bug2RevertsOnlyCurrent", "1.R and 1.U leave earlier iterations applied: NONE(... (prior iterations)) is missing", []string{
			"1.R | Store.Apply (prior iterations) |  | Store.Revert | ",
			"1.U | Store.Apply (prior iterations) | Store.Apply | Store.Revert | ",
			"1.R+E | Store.Apply (prior iterations) | Store.Revert | NONE(Store.Apply (prior iterations)) | ",
			"1.U+E | Store.Apply (prior iterations) | Store.Apply,Store.Revert | NONE(Store.Apply (prior iterations)) | ",
		}},
		{"Bug2FullReverse", "1.R~2 is impossible: the reverse loop runs once per prior iteration", []string{
			"1.R~1 | Store.Apply (prior iterations) |  | Store.Revert | ",
			"1.R~2 | Store.Apply (prior iterations) |  | NONE(Store.Apply (prior iterations)) | ",
			"1.U | Store.Apply (prior iterations) | Store.Apply | NONE(Store.Apply (prior iterations)) | ",
			"1.R+E | Store.Apply (prior iterations) | Store.Revert | NONE(Store.Apply (prior iterations)) | ",
		}},
		{"Bug3ConditionalUndo", "2.E keeps the rename when dirty is false, and no 2.E+E row shows the callee's undo failing", []string{
			"1.E |  |  | - | ",
			"2.E | Store.Rename |  | Store.RenameBack | ",
		}},
		{"Bug4HiddenUnknown", "2.E may follow an unknown Store.Apply, which it lists as committed", []string{
			"1.E |  |  | - | ",
			"2.E | Store.Apply |  | NONE(Store.Apply) | ",
		}},
		{"Bug5Reprobe", "after 1.U the probe may also answer Rejected or Unknown, or fail", []string{
			"1.R |  |  | - | ",
			"1.U |  | Store.Apply | - | SWALLOWED",
		}},
		{"Bug5TwoUndos", "no row shows both undos failing", []string{
			"1.E |  |  | - | ",
			"2.R | Store.Rename |  | NONE(Store.Rename) | ",
			"2.U | Store.Rename | Store.Apply | NONE(Store.Rename) | ",
			"3.E | Store.Rename,Store.Apply |  | Store.Revert,Store.RenameBack | ",
			"3.E+E~1 | Store.Rename,Store.Apply | Store.RenameBack | Store.Revert; NONE(Store.Rename) | ",
			"3.E+E~2 | Store.Rename,Store.Apply | Store.Revert | Store.RenameBack; NONE(Store.Apply) | ",
		}},
		{"Bug6RenamedSuccess", "1.R and 1.U are missing, and a rejected Apply is listed as committed", []string{
			"exit~1 | Renamed.Apply |  | NONE(Renamed.Apply) | ",
			"exit~2 | Renamed.Apply |  | NONE(Renamed.Apply) | ",
		}},
		{"Bug7UndoOutcome", "no row shows Refs.Restore being rejected or ending unknown", []string{
			"1.R |  |  | - | ",
			"1.U |  | Refs.Advance | - | ",
			"2.E | Refs.Advance |  | Refs.Restore | ",
		}},
		{"Bug8ImpossibleError", "1.E is impossible, and an unknown Store.Apply has no row", []string{
			"1.E |  |  | - | ",
		}},
		{"Bug9SilentCallee", "the failed Store.Commit has no row", []string{}},
	} {
		t.Run(tc.fn, func(t *testing.T) {
			rows, found := ledgers[tc.fn]
			if !found {
				t.Fatalf("%s is not in the view", tc.fn)
			}
			if !slices.Equal(rows, tc.today) {
				t.Errorf("the ledger changed.\ngot:\n  %s\nv0.6:\n  %s\ntruth: %s",
					strings.Join(rows, "\n  "), strings.Join(tc.today, "\n  "), tc.truth)
			}
		})
	}
}
