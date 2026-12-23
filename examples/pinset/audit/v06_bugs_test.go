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

const (
	fixture     = "testdata/v06bugs"
	bug6Fixture = "testdata/v06bug6"
)

func buildGoscope(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "goscope.exe")
	build := exec.Command("go", "build", "-o", bin, "./cmd/goscope")
	build.Dir = filepath.Join("..", "..", "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build goscope: %v\n%s", err, out)
	}
	return bin
}

// goscope builds the tool from this repository and returns a function that runs it and expects it to
// succeed.
func goscope(t *testing.T) func(args ...string) string {
	t.Helper()
	bin := buildGoscope(t)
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
	Step      string   `json:"step"`
	Committed []string `json:"committed"`
	Unknown   []string `json:"unknown"`
	Undo      string   `json:"undo"`
	Flags     []string `json:"flags"`
}

func (r ledgerRow) String() string {
	return strings.Join([]string{r.ID, r.Step, strings.Join(r.Committed, ","), strings.Join(r.Unknown, ","), r.Undo, strings.Join(r.Flags, ",")}, " | ")
}

// TestV06BugsAreFixed asserts the complete ledgers of the functions in testdata/v06bugs. Goscope v0.6
// got each of them wrong, or left out rows, in the way that was describes; an empty was marks a
// control or a limit that the README documents. DOGFOOD_FEEDBACK.md has the history.
func TestV06BugsAreFixed(t *testing.T) {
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

	// Rows read: id | step | committed | unknown | undo | flags.
	for _, tc := range []struct {
		fn, was string
		rows    []string
	}{
		{"Bug1TwoRenames", "3.E hid that the first rename stays in place", []string{
			"1.E | Store.Rename |  |  | - | ",
			"2.E | Store.Rename | Store.Rename |  | NONE(Store.Rename) | ",
			"3.E | Store.Commit | Store.Rename |  | Store.RenameBack; NONE(Store.Rename(\"live\", \"backup\")) | ",
			"3.E+E | Store.Commit then Store.RenameBack | Store.Rename | Store.RenameBack | NONE(Store.Rename) | ",
		}},
		{"Bug2RevertsOnlyCurrent", "1.R and 1.U hid that earlier iterations stay applied", []string{
			"1.R | Store.Apply | Store.Apply (prior iterations) |  | Store.Revert; NONE(Store.Apply (prior iterations)) | ",
			"1.U | Store.Apply | Store.Apply (prior iterations) | Store.Apply | Store.Revert; NONE(Store.Apply (prior iterations)) | ",
			"1.R+E | Store.Apply then Store.Revert | Store.Apply (prior iterations) | Store.Revert | NONE(Store.Apply (prior iterations)) | ",
			"1.U+E | Store.Apply then Store.Revert | Store.Apply (prior iterations) | Store.Apply,Store.Revert | NONE(Store.Apply (prior iterations)) | ",
		}},
		// Limit 2b: 1.R~2 cannot happen, because the reverse loop runs once per earlier iteration.
		{"Bug2FullReverse", "", []string{
			"1.R~1 | Store.Apply | Store.Apply (prior iterations) |  | Store.Revert | ",
			"1.R~2 | Store.Apply | Store.Apply (prior iterations) |  | NONE(Store.Apply (prior iterations)) | ",
			"1.U | Store.Apply | Store.Apply (prior iterations) | Store.Apply | NONE(Store.Apply (prior iterations)) | ",
			"1.R+E | Store.Apply then Store.Revert | Store.Apply (prior iterations) | Store.Revert | NONE(Store.Apply (prior iterations)) | ",
		}},
		{"Bug3ConditionalUndo", "2.E hid that the rename may stay, and that the undo in the callee may fail", []string{
			"1.E | Store.Rename |  |  | - | ",
			"2.E~1 | Store.Commit | Store.Rename |  | NONE(Store.Rename) | ",
			"2.E~2 | Store.Commit | Store.Rename |  | Store.RenameBack | ",
			"2.E+E | Store.Commit then txn.undoIf > Store.RenameBack | Store.Rename | Store.RenameBack | NONE(Store.Rename) | ",
		}},
		{"Bug4HiddenUnknown", "no row said that Store.Apply may be unknown when Store.Commit runs", []string{
			"1.R | txn.park > Store.Apply |  |  | - | ",
			"1.U | txn.park > Store.Apply |  | Store.Apply | - | CONTINUES(Store.Commit)",
			"2.E | Store.Commit | Store.Apply |  | NONE(Store.Apply) | ",
		}},
		// Limit 5: after 1.U the probe may also answer Rejected or Unknown, or fail.
		{"Bug5Reprobe", "", []string{
			"1.R | Store.Apply |  |  | - | ",
			"1.U | Store.Apply |  | Store.Apply | - | SWALLOWED,UNKNOWN-IGNORED",
		}},
		// Limit 5: both undos may fail.
		{"Bug5TwoUndos", "", []string{
			"1.E | Store.Rename |  |  | - | ",
			"2.R | Store.Apply | Store.Rename |  | NONE(Store.Rename) | ",
			"2.U | Store.Apply | Store.Rename | Store.Apply | NONE(Store.Rename) | ",
			"3.E | Store.Commit | Store.Rename,Store.Apply |  | Store.Revert,Store.RenameBack | ",
			"3.E+E~1 | Store.Commit then Store.RenameBack | Store.Rename,Store.Apply | Store.RenameBack | Store.Revert; NONE(Store.Rename) | ",
			"3.E+E~2 | Store.Commit then Store.Revert | Store.Rename,Store.Apply | Store.Revert | Store.RenameBack; NONE(Store.Apply) | ",
		}},
		{"Bug7UndoOutcome", "no row showed Refs.Restore being rejected or ending unknown", []string{
			"1.R | Refs.Advance |  |  | - | ",
			"1.U | Refs.Advance |  | Refs.Advance | - | ",
			"2.E | Store.Commit | Refs.Advance |  | Refs.Restore | ",
			"2.E+R | Store.Commit then Refs.Restore | Refs.Advance |  | NONE(Refs.Advance) | ",
			"2.E+U | Store.Commit then Refs.Restore | Refs.Advance | Refs.Restore | NONE(Refs.Advance) | ",
		}},
		{"Bug8ImpossibleError", "the only row was for an error that cannot happen here", []string{
			"1.R | txn.onlyReady > Store.Apply |  |  | - | ",
			"1.U | txn.onlyReady > Store.Apply |  | Store.Apply | - | ",
		}},
		{"Bug9SilentCallee", "the ledger was empty", []string{
			"1.E | txn.commitOrPark > Store.Commit |  |  | - | ",
		}},
	} {
		t.Run(tc.fn, func(t *testing.T) {
			rows, found := ledgers[tc.fn]
			if !found {
				t.Fatalf("%s is not in the view", tc.fn)
			}
			if !slices.Equal(rows, tc.rows) {
				t.Errorf("got:\n  %s\nwant:\n  %s\nin v0.6: %s", strings.Join(rows, "\n  "), strings.Join(tc.rows, "\n  "), tc.was)
			}
		})
	}
}

// TestBug6IsRejected covers a port that is declared three_valued but whose success is not called
// Done. In v0.6 check passed, and the ledger had neither failure of the port.
func TestBug6IsRejected(t *testing.T) {
	const reason = `ports key "Renamed.Apply" is three_valued, but Apply returns no enum of this module with the constants *Done, *Rejected, and *Unknown`
	bin := buildGoscope(t)
	for command, want := range map[string]string{
		"check": "FAIL issues=1 files=1 (config-error=1)",
		"view":  "ERROR (view is unreliable): .goscope.json: " + reason,
	} {
		out, err := exec.Command(bin, command, "-dir", bug6Fixture, "./...").Output()
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Errorf("goscope %s must fail, got err=%v", command, err)
		}
		if !strings.Contains(string(out), want) || !strings.Contains(string(out), reason) {
			t.Errorf("goscope %s lacks %q:\n%s", command, want, out)
		}
	}
}
