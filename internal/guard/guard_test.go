package guard_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/local/goscope/internal/guard"
	"github.com/local/goscope/internal/loader"
)

func writeFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
	return dir
}

func TestGuardDetectsAllModdedGoViolations(t *testing.T) {
	dir := writeFixture(t, map[string]string{
		"go.mod": "module example.com/demo\n\ngo 1.24\n",
		"domain.go": `package demo

import "errors"

type User struct {
	ID    int
	Name  string
	Email string
}

//goscope:partial
type Opts struct {
	Timeout int
	Retries int
}

type State int

const (
	StateOpen State = iota
	StateClosed
	StateArchived
)

type Event interface {
	isEvent()
}

type Created struct{ ID int }
func (Created) isEvent() {}

type Deleted struct{ ID int }
func (Deleted) isEvent() {}

type CustomErr struct{ Msg string }
func (e *CustomErr) Error() string { return e.Msg }

func mayFail() error { return errors.New("boom") }

func badExamples(s State, ev Event) (User, Opts, error) {
	// Missing Email field -> should trigger struct-missing-field
	u := User{ID: 1, Name: "alice"}

	// Partial allowed via //goscope:partial -> should NOT trigger
	o := Opts{Timeout: 5}

	// Ignored error calls -> should trigger err-ignored (2 findings)
	mayFail()
	_ = mayFail()

	// Explicitly justified ignore -> should NOT trigger
	_ = mayFail() //goscope:ignore-err: intentional test fixture

	// Missing StateArchived -> should trigger switch-exhaustive
	switch s {
	case StateOpen:
	case StateClosed:
	}

	// Missing Deleted -> should trigger switch-exhaustive on sealed interface
	switch ev.(type) {
	case Created:
	}

	// Typed nil pointer returned as error interface -> should trigger typed-nil-iface
	var ce *CustomErr
	return u, o, ce
}
`,
		"domain_test.go": `package demo

import "testing"

func TestSmokeOnly(t *testing.T) {
	u := User{ID: 1, Name: "a", Email: "a@b.c"}
	t.Log(u.Name)
}

func TestAlwaysSkipped(t *testing.T) {
	t.Skip("reward hack skip")
	t.Fatalf("never reached")
}

func TestTautology(t *testing.T) {
	if 1 != 1 {
		t.Fatal("impossible")
	}
}

func TestRealAssertion(t *testing.T) {
	u := User{ID: 1, Name: "a", Email: "a@b.c"}
	if u.ID != 1 {
		t.Fatalf("got %d want 1", u.ID)
	}
}
`,
	})

	ws, err := loader.Load(loader.Options{
		Dir:          dir,
		Patterns:     []string{"./..."},
		IncludeTests: true,
	})
	if err != nil {
		t.Fatalf("loader.Load failed: %v", err)
	}

	res := guard.Run(ws, guard.Options{MaxBytes: 8000})
	counts := make(map[guard.RuleID]int)
	for _, f := range res.Findings {
		counts[f.Rule]++
	}

	if counts[guard.RuleCompileError] != 0 {
		t.Fatalf("unexpected compile errors: %s", guard.Format(res, 4000))
	}
	if counts[guard.RuleStructMissingField] != 1 {
		t.Errorf("struct-missing-field = %d, want 1\n%s", counts[guard.RuleStructMissingField], guard.Format(res, 4000))
	}
	if counts[guard.RuleErrIgnored] != 2 {
		t.Errorf("err-ignored = %d, want 2\n%s", counts[guard.RuleErrIgnored], guard.Format(res, 4000))
	}
	if counts[guard.RuleTypedNilIface] != 1 {
		t.Errorf("typed-nil-iface = %d, want 1\n%s", counts[guard.RuleTypedNilIface], guard.Format(res, 4000))
	}
	if counts[guard.RuleSwitchExhaustive] != 2 {
		t.Errorf("switch-exhaustive = %d, want 2\n%s", counts[guard.RuleSwitchExhaustive], guard.Format(res, 4000))
	}
	// TestSmokeOnly (no assertions) + TestAlwaysSkipped (unconditional skip) + TestTautology (tautology + unreachable fatal) = 4
	if counts[guard.RuleEmptyTest] != 4 {
		t.Errorf("empty-test = %d, want 4\n%s", counts[guard.RuleEmptyTest], guard.Format(res, 4000))
	}

	formatted := guard.Format(res, 4000)
	if !strings.Contains(formatted, "FAIL issues=10") {
		t.Errorf("expected compact FAIL header with 10 issues, got:\n%s", formatted)
	}
}

func TestGuardDetectsExtraArchitectureAndSafetyRules(t *testing.T) {
	dir := writeFixture(t, map[string]string{
		"go.mod": "module example.com/arch\n\ngo 1.24\n",
		".goscope.json": `{
  "layers": {
    "domain": []
  },
  "forbid_imports": {
    "domain": ["os/exec"]
  }
}`,
		"infra/db.go": `package infra

func Query() string { return "ok" }
`,
		"domain/domain.go": `package domain

import (
	"context"
	"errors"
	"os/exec"
	"regexp"
	"sync"

	"example.com/arch/infra"
)

// Allowed globals: sentinel error, compiled regexp, interface assertion
var ErrNotFound = errors.New("not found")
var idRe = regexp.MustCompile("[0-9]+")

type Worker interface{ Run() }
type impl struct{}
func (impl) Run() {}
var _ Worker = (*impl)(nil)

// Disallowed mutable global -> no-mutable-global
var globalCache = map[string]int{}

// Disallowed init() -> no-init-func
func init() {
	globalCache["boot"] = 1
}

func work() {
	_ = infra.Query()
	_ = exec.ErrNotFound
	_ = idRe
}

func launchBad() {
	// Untracked goroutine -> unchecked-goroutine
	go work()
}

func launchGood(ctx context.Context) {
	go func(c context.Context) {
		<-c.Done()
	}(ctx)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		work()
	}()
	wg.Wait()
}

// Read-style funcs mutating slice/map parameters -> param-mutation (2 findings)
func GetFirst(nums []int) int {
	nums[0] = 42
	return nums[0]
}

func FormatSummary(m map[string]int) int {
	delete(m, "secret")
	return len(m)
}

// Explicitly allowed mutation -> should NOT trigger
//goscope:mutates-param: intentional test scrub
func GetAndScrub(nums []int) int {
	nums[0] = 0
	return nums[0]
}
`,
	})

	ws, err := loader.Load(loader.Options{
		Dir:          dir,
		Patterns:     []string{"./..."},
		IncludeTests: true,
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	res := guard.Run(ws, guard.Options{MaxBytes: 8000})
	counts := make(map[guard.RuleID]int)
	for _, f := range res.Findings {
		counts[f.Rule]++
	}

	if counts[guard.RuleCompileError] != 0 {
		t.Fatalf("unexpected compile errors:\n%s", guard.Format(res, 4000))
	}
	if counts[guard.RuleNoInitFunc] != 1 {
		t.Errorf("no-init-func = %d, want 1\n%s", counts[guard.RuleNoInitFunc], guard.Format(res, 4000))
	}
	if counts[guard.RuleNoMutableGlobal] != 1 {
		t.Errorf("no-mutable-global = %d, want 1\n%s", counts[guard.RuleNoMutableGlobal], guard.Format(res, 4000))
	}
	if counts[guard.RuleUncheckedGoroutine] != 1 {
		t.Errorf("unchecked-goroutine = %d, want 1\n%s", counts[guard.RuleUncheckedGoroutine], guard.Format(res, 4000))
	}
	if counts[guard.RuleParamMutation] != 2 {
		t.Errorf("param-mutation = %d, want 2\n%s", counts[guard.RuleParamMutation], guard.Format(res, 4000))
	}
	// os/exec forbidden + example.com/arch/infra layer violation = 2
	if counts[guard.RuleDepBoundary] != 2 {
		t.Errorf("dep-boundary = %d, want 2\n%s", counts[guard.RuleDepBoundary], guard.Format(res, 4000))
	}
}

func TestGuardP0AndP1BypassesBlocked(t *testing.T) {
	// 1. C1 + C2: invalid .goscope.json and attempting to disable mandatory rules must FAIL.
	badCfgDir := writeFixture(t, map[string]string{
		"go.mod":        "module example.com/cfgbad\n\ngo 1.24\n",
		".goscope.json": `{"unknown_key": true}`,
		"ok.go":         "package cfgbad\n\nfunc Ok() int { return 1 }\n",
	})
	wsBadCfg, err := loader.Load(loader.Options{Dir: badCfgDir, Patterns: []string{"./..."}, IncludeTests: false})
	if err != nil {
		t.Fatalf("Load badCfg: %v", err)
	}
	resBadCfg := guard.Run(wsBadCfg, guard.Options{
		DisabledRules: map[guard.RuleID]bool{
			guard.RuleCompileError: true,
			guard.RuleID("bogus"):  true,
		},
	})
	hasCfgErr := 0
	for _, f := range resBadCfg.Findings {
		if f.Rule == guard.RuleConfigError {
			hasCfgErr++
		}
	}
	if hasCfgErr < 3 {
		t.Errorf("expected >=3 config-error findings (unknown JSON field, mandatory rule disable, unknown rule), got %d:\n%s", hasCfgErr, guard.Format(resBadCfg, 4000))
	}

	// 2. C1: empty scope (0 Go files) must FAIL, never PASS.
	emptyDir := writeFixture(t, map[string]string{
		"go.mod":           "module example.com/empty\n\ngo 1.24\n",
		"assets/readme.md": "not go",
	})
	wsEmpty, err := loader.Load(loader.Options{Dir: emptyDir, Patterns: []string{"./assets/..."}, IncludeTests: true})
	if err != nil {
		t.Fatalf("Load empty: %v", err)
	}
	resEmpty := guard.Run(wsEmpty, guard.Options{})
	if len(resEmpty.Findings) == 0 || strings.HasPrefix(guard.Format(resEmpty, 4000), "PASS") {
		t.Errorf("empty scope must never PASS, got:\n%s", guard.Format(resEmpty, 4000))
	}

	// 3. Adversarial static-analysis bypasses (H1 + rule strengthenings).
	advDir := writeFixture(t, map[string]string{
		"go.mod": "module example.com/adv\n\ngo 1.24\n",
		"adv.go": `package adv

import (
	"bytes"
	"errors"
	"io"
	"strings"
)

type MyErr struct{ s string }
func (e *MyErr) Error() string { return e.s }

func makeMyErr(x *int) *MyErr { return &MyErr{s: "ok"} }
func mayFail() error { return errors.New("fail") }
func sideEffect() int { return 1 }

// Side-effecting blank global must be caught (not an interface assertion)
var _ = sideEffect()

func sneakyErrors(r io.Reader) {
	// err := f(); _ = err bypass
	err := mayFail()
	_ = err

	// defer ignoring error
	defer mayFail()

	// Prose comment mentioning directive must NOT suppress
	// note: do not use goscope:ignore-err here
	mayFail()

	// Directive without reason must NOT suppress
	//goscope:ignore-err
	mayFail()

	// Valid directive WITH reason must suppress and increment Suppressed count
	_ = mayFail() //goscope:ignore-err: justified in test fixture

	// Fallible bytes.Buffer.ReadFrom must NOT be exempted
	var b bytes.Buffer
	b.ReadFrom(r)
	// Never-failing strings.Builder.WriteString IS exempted
	var sb strings.Builder
	sb.WriteString("ok")
}

func typedNilChecks() (error, error, error) {
	// Function call taking nil is NOT a typed-nil conversion -> must NOT flag
	okErr := makeMyErr(nil)
	// Short-var typed nil -> MUST flag
	p := (*MyErr)(nil)
	// Unconditionally non-nil pointer -> must NOT flag
	var good *MyErr
	good = &MyErr{s: "valid"}
	return okErr, p, good
}

func GetAliased(nums []int) int {
	alias := nums
	alias[0] = 99
	return alias[0]
}
`,
		"adv_test.go": `package adv

import "testing"

func noop(t *testing.T) {
	t.Log("does nothing")
}

func TestDeadBranch(t *testing.T) {
	if false {
		t.Fatal("unreachable")
	}
}

func TestNoopHelper(t *testing.T) {
	noop(t)
}

func TestUnnamedParam(*testing.T) {
}
`,
	})

	wsAdv, err := loader.Load(loader.Options{Dir: advDir, Patterns: []string{"./..."}, IncludeTests: true})
	if err != nil {
		t.Fatalf("Load adv: %v", err)
	}
	resAdv := guard.Run(wsAdv, guard.Options{MaxBytes: 8000})

	hasFinding := func(rule guard.RuleID, file string, line int) bool {
		for _, f := range resAdv.Findings {
			if f.Rule == rule && f.File == file && f.Line == line {
				return true
			}
		}
		return false
	}

	checks := []struct {
		rule guard.RuleID
		file string
		line int
		desc string
	}{
		{guard.RuleNoMutableGlobal, "adv.go", 18, "blank var sideEffect"},
		{guard.RuleErrIgnored, "adv.go", 23, "err := mayFail(); _ = err"},
		{guard.RuleErrIgnored, "adv.go", 26, "defer mayFail()"},
		{guard.RuleErrIgnored, "adv.go", 30, "prose mention must not suppress"},
		{guard.RuleErrIgnored, "adv.go", 34, "directive without reason must not suppress"},
		{guard.RuleErrIgnored, "adv.go", 41, "fallible bytes.Buffer.ReadFrom"},
		{guard.RuleTypedNilIface, "adv.go", 55, "short-var typed nil p"},
		{guard.RuleParamMutation, "adv.go", 60, "aliased slice param mutation"},
		{guard.RuleEmptyTest, "adv_test.go", 9, "dead if false assertion"},
		{guard.RuleEmptyTest, "adv_test.go", 15, "noop local helper"},
		{guard.RuleEmptyTest, "adv_test.go", 19, "unnamed *testing.T param"},
	}
	for _, tc := range checks {
		if !hasFinding(tc.rule, tc.file, tc.line) {
			t.Errorf("missing expected finding [%s] at %s:%d (%s)\nall findings:\n%s",
				tc.rule, tc.file, tc.line, tc.desc, guard.Format(resAdv, 8000))
		}
	}
	// Ensure valid suppression was counted and did not report line 37.
	if resAdv.Suppressed < 1 {
		t.Errorf("expected Suppressed >= 1, got %d", resAdv.Suppressed)
	}
	if hasFinding(guard.RuleErrIgnored, "adv.go", 37) {
		t.Errorf("line 37 had valid //goscope:ignore-err: reason and should be suppressed")
	}
	// Ensure makeMyErr(nil) (line 55 slot 0) and unconditionally non-nil `good` did not falsely trigger typed-nil-iface twice.
	typedNilCount := 0
	for _, f := range resAdv.Findings {
		if f.Rule == guard.RuleTypedNilIface {
			typedNilCount++
		}
	}
	if typedNilCount != 1 {
		t.Errorf("expected exactly 1 typed-nil-iface finding (only p), got %d:\n%s", typedNilCount, guard.Format(resAdv, 4000))
	}
}

// A constant of a plain type in a test file, or in a package that only uses the type, must not make
// production switches over that type incomplete. Real enums are still checked everywhere.
func TestGuardFindsEnumsWhereTheyAreDeclared(t *testing.T) {
	const uses = `

import "example.com/ids/domain"

func %s(id domain.OID, mode domain.Mode) int {
	switch id {
	case "a", "b":
		return 1
	default:
	}
	switch mode {
	case domain.Slow:
		return 2
	}
	return 0
}
`
	dir := writeFixture(t, map[string]string{
		"go.mod":                "module example.com/ids\n\ngo 1.24\n",
		"domain/domain.go":      "package domain\n\ntype OID string\n\ntype Mode int\n\nconst (\n\tSlow Mode = iota\n\tFast\n)\n",
		"domain/domain_test.go": "package domain\n\nconst fixtureOID OID = \"fixture\"\n\nconst Turbo Mode = 2\n",
		"policy/policy.go":      "package policy" + strings.Replace(uses, "%s", "Rank", 1),
		"policy/known.go":       "package policy\n\nimport \"example.com/ids/domain\"\n\nconst Zero = domain.OID(\"0\")\n",
		"policy/policy_test.go": "package policy\n\nimport \"example.com/ids/domain\"\n\nconst oldOID = domain.OID(\"old\")\n",
		"policy/outer_test.go":  "package policy_test" + strings.Replace(uses, "%s", "rank", 1) + "\nconst newOID = domain.OID(\"new\")\n",
	})
	ws, err := loader.Load(loader.Options{Dir: dir, Patterns: []string{"./..."}, IncludeTests: true})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	var got []string
	for _, f := range guard.Run(ws, guard.Options{MaxBytes: 20000}).Findings {
		if f.Rule == guard.RuleSwitchExhaustive {
			got = append(got, f.File+" "+f.Message)
		}
	}
	if len(got) != 2 {
		t.Fatalf("want one finding per file with an incomplete switch over Mode, got %q", got)
	}
	for _, g := range got {
		if !strings.Contains(g, "Mode") || !strings.Contains(g, "Fast") || strings.Contains(g, "Turbo") || strings.Contains(g, "OID") {
			t.Errorf("only Fast is missing, got %q", g)
		}
	}
}

func TestGuardNoFalsePositivesOnIdiomaticGo(t *testing.T) {
	dir := writeFixture(t, map[string]string{
		"go.mod": "module example.com/idiom\n\ngo 1.24\n",
		"enum/enum.go": `package enum

type Kind int

const (
	KindA Kind = iota
	KindB
	numKinds
)
`,
		"gen.go": `// Code generated by tool. DO NOT EDIT.
package idiom

var GeneratedGlobal = 1
func init() {}
`,
		"idiom.go": `package idiom

import (
	"errors"
	"io"
	"slices"
	"sort"

	"example.com/idiom/enum"
)

type MyErr struct{ msg string }
func (e *MyErr) Error() string { return e.msg }

type User struct {
	ID   int
	Name string
}

func loadErr() (*MyErr, error) { return &MyErr{msg: "x"}, nil }

func IdiomaticErrorsAs(err error) error {
	var me *MyErr
	if errors.As(err, &me) {
		return me
	}
	return nil
}

func IdiomaticLoadAndGuard() error {
	var me *MyErr
	var err error
	me, err = loadErr()
	if err != nil {
		return err
	}
	if me == nil {
		return nil
	}
	return me
}

func IdiomaticDeferClose(c io.Closer) {
	defer c.Close()
}

func GetSortedCopy(xs []int) []int {
	xs = slices.Clone(xs)
	slices.Sort(xs)
	return xs
}

func GetSortedInPlaceBad(xs []int) []int {
	sort.Ints(xs)
	return xs
}

func SwitchCrossPkgEnum(k enum.Kind) int {
	switch k {
	case enum.KindA:
		return 1
	case enum.KindB:
		return 2
	}
	return 0
}
`,
		"idiom_test.go": `package idiom

import (
	"runtime"
	"testing"
)

type testHelper struct{ t *testing.T }
func newHelper(t *testing.T) *testHelper { return &testHelper{t: t} }
func (h *testHelper) eq(a, b int) {
	if a != b {
		h.t.Fatalf("%d != %d", a, b)
	}
}

func TestIdiomaticPatterns(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Log("win")
	}
	// Partial struct literal in *_test.go must be allowed
	u := User{ID: 1}
	t.Run("sub", func(st *testing.T) {
		if u.ID != 1 {
			st.Fatal("bad id")
		}
	})
}

func TestDeferRecoverAssertion(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic")
		}
	}()
	panic("boom")
}

func TestHelperHarness(t *testing.T) {
	h := newHelper(t)
	h.eq(1, 1)
}
`,
	})

	ws, err := loader.Load(loader.Options{Dir: dir, Patterns: []string{"./..."}, IncludeTests: true})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	res := guard.Run(ws, guard.Options{MaxBytes: 8000})

	// ONLY GetSortedInPlaceBad (`sort.Ints(xs)`) should fail! Zero false positives on everything else.
	if len(res.Findings) != 1 || res.Findings[0].Rule != guard.RuleParamMutation || res.Findings[0].File != "idiom.go" {
		t.Errorf("expected exactly 1 finding (param-mutation on sort.Ints), got %d:\n%s", len(res.Findings), guard.Format(res, 8000))
	}
}
