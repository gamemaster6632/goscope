package kernel_test

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/local/goscope/internal/config"
	"github.com/local/goscope/internal/guard"
	"github.com/local/goscope/internal/loader"
	"github.com/local/goscope/internal/view"
)

func writeFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	return dir
}

func load(t *testing.T, dir string, patterns ...string) *loader.Workspace {
	t.Helper()
	ws, err := loader.Load(loader.Options{Dir: dir, Patterns: patterns, IncludeTests: true})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return ws
}

// kernelFindings runs the gate and returns only kernel and config findings.
func kernelFindings(t *testing.T, dir string, patterns ...string) []guard.Finding {
	t.Helper()
	res := guard.Run(load(t, dir, patterns...), guard.Options{MaxBytes: 100000})
	var out []guard.Finding
	for _, f := range res.Findings {
		//goscope:non-exhaustive: only kernel and config rules are collected
		switch f.Rule {
		case guard.RuleCompileError:
			t.Fatalf("fixture must type-check: %s:%d %s", f.File, f.Line, f.Message)
		case guard.RuleConfigError, guard.RuleLogicKernel, guard.RuleLogicFGCBV, guard.RuleLogicEffectRow, guard.RulePureLeaf:
			out = append(out, f)
		}
	}
	return out
}

const goMod = "module example.com/k\n\ngo 1.24\n"

const goodLogic = `package good

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"example.com/k/leaf"
	"example.com/k/seq"
)

const limit = 3

var ErrEmpty = errors.New("empty")

type Color int

const (
	Red Color = iota
	Green
)

type Event interface{ isEvent() }

type Added struct{ N int }
type Removed struct{ N int }

func (Added) isEvent()   {}
func (Removed) isEvent() {}

var _ Event = Added{}

type Account struct {
	ID      string
	Balance int
	Active  bool
	Tags    [2]string
}

//goscope:port
type Store interface {
	Get(ctx context.Context, id string) (Account, error)
	Put(ctx context.Context, a Account) error
}

func (a Account) CanPay(amount int) bool { return a.Active && a.Balance >= amount }

func describe(c Color) string {
	switch c {
	case Red:
		return "red"
	case Green:
		return "green"
	}
	return "?"
}

func apply(balance int, e Event) int {
	switch ev := e.(type) {
	case Added:
		return balance + ev.N
	case Removed:
		return balance - ev.N
	}
	return balance
}

//goscope:effects Store.Get, Store.Put
//goscope:errors ErrEmpty, Store.Get, Store.Put, new
func Debit(ctx context.Context, store Store, id string, amount int, lines seq.Lines) (Account, error) {
	if strings.TrimSpace(id) == "" || amount <= 0 {
		return Account{}, ErrEmpty
	}
	acct, err := store.Get(ctx, id)
	if err != nil {
		return Account{}, fmt.Errorf("get %s: %w", id, err)
	}
	ok := acct.CanPay(amount)
	if !ok {
		return acct, errors.New("insufficient")
	}
	total := 0
	for i := 0; i < lines.Len(); i++ {
		total += lines.At(i)
	}
	for range limit {
		total++
	}
	for i, tag := range acct.Tags {
		if i > 0 && tag != "" {
			total = leaf.Add(total, len(tag))
		}
	}
	name := describe(Green)
	after := apply(acct.Balance, Added{N: total})
	next := Account{ID: acct.ID, Balance: after - amount, Active: name != "", Tags: acct.Tags}
	if err := store.Put(ctx, next); err != nil {
		return acct, err
	}
	return next, nil
}
`

const seqPkg = `// Package seq offers an opaque immutable sequence.
package seq

// Lines is an immutable list.
//goscope:immutable
type Lines struct{ items []int }

func (l Lines) Len() int     { return len(l.items) }
func (l Lines) At(i int) int { return l.items[i] }
`

const goodLeaf = `package leaf

import (
	"slices"
	"strings"
)

func Add(a, b int) int { return a + b }

func Sorted(in []string) string {
	cp := slices.Clone(in)
	slices.SortFunc(cp, func(a, b string) int { return strings.Compare(a, b) })
	var b strings.Builder
	seen := map[string]bool{}
	for _, s := range cp {
		if !seen[s] {
			seen[s] = true
			b.WriteString(s)
		}
	}
	return b.String()
}
`

const badPorts = `package bad

//goscope:port
type Store interface {
	Get(id string) (Item, error)
	Count() int
	Put(i Item) error
	Delete(id string) error
}

type Item struct {
	ID string
	N  int
}

func (i Item) Label() string { return i.ID }
`

type negative struct {
	code string
	rule guard.RuleID
	want string
}

func negatives() map[string]negative {
	k, f, e := guard.RuleLogicKernel, guard.RuleLogicFGCBV, guard.RuleLogicEffectRow
	return map[string]negative{
		"nestedreturn": {`func N1(s Store) int { return s.Count() + 1 }`, f, "nested inside an expression"},
		"nestedcond":   {`func N2(s Store) int { if s.Count() > 0 { return 1 }; return 0 }`, f, "bind it on its own line"},
		"nestedarg":    {`func N3(s Store) error { err := s.Put(Item{ID: "a", N: s.Count()}); return err }`, f, "Store.Count"},
		"tworhs":       {`func N4(s Store) int { a, b := s.Count(), s.Count(); return a + b }`, f, "Store.Count"},
		"convnest":     {`func N5(s Store) int64 { v := int64(s.Count()); return v }`, f, "Store.Count"},
		"returncall":   {`func N6(s Store, i Item) error { return s.Put(i) }`, f, "Store.Put"},
		"pointer":      {`func N7(i *Item) int { return i.N }`, k, "is a pointer"},
		"address":      {`func N8(i Item) int { p := &i; return p.N }`, k, "creates an alias"},
		"rawslice":     {`func N9(xs []int) int { return len(xs) }`, k, "mutable slice"},
		"maps":         {`func N10() int { m := map[string]int{"a": 1}; return len(m) }`, k, "mutable"},
		"closure":      {`func N11() int { g := func() int { return 1 }; _ = g; return 0 }`, k, "closure captures state"},
		"deferred":     {`func n12() {}` + "\n" + `func N12() { defer n12() }`, k, "defer reorders effects"},
		"gostmt":       {`func n13() {}` + "\n" + `func N13() { go n13() }`, k, "go introduces unordered effects"},
		"panics":       {`func N14() { panic("x") }`, k, "return an error"},
		"uninit":       {`func N15() int { var x int; x = 2; return x }`, k, "uninitialized var"},
		"effects":      {"//goscope:effects Store.Count\n" + `func N16(s Store, i Item) error { err := s.Put(i); return err }`, e, "undeclared effect bad/effects.Store.Put"},
		"errrow":       {"//goscope:errors none\n" + `func N17(s Store, i Item) error { err := s.Put(i); return err }`, e, "undeclared error bad/errrow.Store.Put"},
		"switches":     {"type Color int\nconst (\n\tRed Color = iota\n\tGreen\n)\n" + `func N18(c Color) int { switch c { case Red: return 1 }; return 0 }`, k, "not exhaustive: missing Green"},
		"opendomain":   {`func N19(n int) int { switch n { case 1: return 1 }; return 0 }`, k, "needs a default"},
		"anytype":      {`func N20(v any) int { return 0 }`, k, "open interface"},
		"dispatch":     {"type Greeter interface{ Greet() string }\n" + `func N21(g Greeter) string { s := g.Greet(); return s }`, e, "not a declared port"},
		"funcvalue":    {`func N22(g func() int) int { v := g(); return v }`, e, "function value"},
		"recursion":    {`func N23(n int) int { if n == 0 { return 0 }; v := N23(n - 1); return v }`, k, "recursive call cycle"},
		"forever":      {`func N24() int { for { return 1 } }`, k, "unbounded loop"},
		"whileloop":    {`func N25(n int) int { x := n; for x > 0 { x-- }; return x }`, k, "unbounded loop"},
		"movingbound":  {`func N26(n int) int { m := n; for i := 0; i < m; i++ { m++ }; return m }`, k, "termination bound"},
		"global":       {"var counter = 0\n" + `func N27() int { return counter }`, k, "shared mutable state"},
		"partial":      {`func N28() Item { return Item{ID: "a"} }`, k, "partial"},
		"zerolit":      {`func N29() Item { x := Item{}; return x }`, k, "partial"},
		"discardblank": {`func N30(s Store) { _ = s.Delete("a") }`, k, "discarded with _"},
		"discardcall":  {`func N31(s Store) { s.Delete("a") }`, k, "result is discarded"},
		"clock":        {"import \"time\"\n" + `func N32() int64 { t := time.Now(); return t.Unix() }`, e, "unclassified call time.Now"},
		"osimport":     {"import \"os\"\n" + `func N33() string { v := os.Getenv("A"); return v }`, k, "import os is not on the allow-list"},
		"selects":      {`func N34() { select {} }`, k, "select is nondeterministic"},
		"gotos":        {`func N35() int { goto done; done: return 1 }`, k, "labels permit goto-like flow"},
		"channel":      {`func N36(c chan int) int { return 0 }`, k, "channel"},
		"reassign":     {`func N37(n int) int { n = n + 1; return n }`, k, "parameter n is reassigned"},
		"named":        {`func N38() (out int) { return 1 }`, k, "named result"},
		"portfield":    {"type Deps struct{ S Store }", k, "capability"},
		"portalias":    {`func N39(s Store) int { x := s; v := x.Count(); return v }`, k, "capability"},
		"methodvalue":  {`func N40(i Item) int { g := i.Label; _ = g; return 0 }`, k, "method value"},
		"appendit":     {`func N41(a [1]int) int { xs := append(a[:], 2); return len(xs) }`, k, "builtin append"},
		"outside":      {"import \"example.com/k/other\"\n" + `func N42() { other.Do() }`, e, "neither a logic nor a pure package"},
		"assertion":    {"type Ev interface{ ev() }\ntype A struct{ N int }\nfunc (A) ev() {}\n" + `func N43(e Ev) int { a := e.(A); return a.N }`, k, "type assertion may abort"},
		"variadic":     {`func N44(xs ...int) int { return 0 }`, k, "variadic"},
		"transition":   {"type State int\nconst (\n\tOpen State = iota\n\tClosed\n\tGone\n)\ntype Doc struct{ S State }\n//goscope:transition Open -> Closed\n" + `func N45(d Doc) Doc { out := d; out.S = Gone; return out }`, e, "outside its declared"},
		"undo":         {"//goscope:undo Store.Delete\n" + `func N46(s Store, i Item) error { err := s.Put(i); return err }`, e, "declared undo bad/undo.Store.Delete is never invoked"},
		"initfunc":     {`func init() {}`, k, "init()"},
		"stringer":     {"import (\"example.com/k/other\"; \"fmt\")\n" + `type Box struct{ V other.Noisy }` + "\n" + `func N49(b Box) string { s := fmt.Sprintf("%v", b); return s }`, e, "may implicitly call"},
		"generic":      {`func N47[T int](v T) T { return v }`, k, "generic function"},
		"elemwrite":    {`func N48() int { a := [2]int{1, 2}; a[0] = 3; return a[0] }`, k, "mutates in place"},
	}
}

func TestKernelAcceptsFineGrainedValueCode(t *testing.T) {
	dir := writeFixture(t, map[string]string{
		"go.mod":        goMod,
		".goscope.json": `{"logic_packages": ["good"], "pure_packages": ["leaf", "seq"]}`,
		"good/good.go":  goodLogic,
		"leaf/leaf.go":  goodLeaf,
		"seq/seq.go":    seqPkg,
	})
	if got := kernelFindings(t, dir, "./..."); len(got) != 0 {
		t.Fatalf("expected no kernel findings, got:\n%+v", got)
	}
	prog, err := view.View(load(t, dir, "./..."), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(prog.Errors) != 0 || len(prog.Ledger.Unknown) != 0 {
		t.Fatalf("expected unknown_effects=0 and no errors, got unknown=%+v errors=%v", prog.Ledger.Unknown, prog.Errors)
	}
	out := view.Render(prog, nil, 20000)
	for _, want := range []string{
		"unknown_effects=0", "kernel_violations=0", "assumed immutable: seq.Lines",
		"port Store.Get kind=external outcome=unknown-on-error idempotent=false [ASSUMED: no contract]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("view missing %q:\n%s", want, out)
		}
	}
}

func TestKernelFailsClosed(t *testing.T) {
	cases := negatives()
	files := map[string]string{
		"go.mod":         goMod,
		".goscope.json":  `{"logic_packages": ["bad"]}`,
		"bad/ports.go":   badPorts,
		"other/other.go": "package other\n\nfunc Do() {}\n\ntype Noisy struct{ N int }\n\nfunc (n Noisy) String() string { return \"loud\" }\n",
	}
	// Declarations that share names across cases live in their own sub-package.
	var dirs []string
	for name, tc := range cases {
		code := tc.code
		header := "package " + name + "\n\n"
		if strings.HasPrefix(code, "import ") {
			line, rest, _ := strings.Cut(code, "\n")
			header += line + "\n\n"
			code = rest
		}
		files["bad/"+name+"/case.go"] = header + code + "\n"
		files["bad/"+name+"/ports.go"] = strings.Replace(badPorts, "package bad", "package "+name, 1)
		dirs = append(dirs, name)
	}
	sort.Strings(dirs)
	dir := writeFixture(t, files)
	findings := kernelFindings(t, dir, "./...")

	for _, name := range dirs {
		tc := cases[name]
		found := false
		var seen []string
		for _, f := range findings {
			if f.File != "bad/"+name+"/case.go" {
				continue
			}
			seen = append(seen, string(f.Rule)+": "+f.Message)
			if f.Rule == tc.rule && strings.Contains(f.Message, tc.want) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: want [%s] containing %q, got %q", name, tc.rule, tc.want, seen)
		}
	}
}

func TestPurePackagesFailClosed(t *testing.T) {
	cases := map[string][2]string{
		"global":  {"var total = 0\nfunc F() int { total++; return total }", "shared mutable state"},
		"spawn":   {"func g() {}\nfunc F() { go g() }", "go in pure package"},
		"channel": {"func F(c chan int) int { return <-c }", "channel"},
		"index":   {"func F(xs []int) { xs[0] = 1 }", "caller-visible state"},
		"alias":   {"func F(xs []int) { ys := xs[:1]; ys[0] = 1 }", "caller-visible state"},
		"appends": {"func F(xs []int) []int { return append(xs, 1) }", "backing store"},
		"sorts":   {"import \"sort\"\nfunc F(xs []int) { sort.Ints(xs) }", "mutates a parameter"},
		"pointer": {"type T struct{ N int }\nfunc F(t *T) { t.N = 1 }", "caller-visible state"},
		"clock":   {"import \"time\"\nfunc F() int64 { return time.Now().Unix() }", "impure or unclassified call time.Now"},
		"fileio":  {"import \"os\"\nfunc F() string { return os.Getenv(\"A\") }", "not on the allow-list"},
		"printer": {"func F() { println(\"x\") }", "builtin println"},
		"panics":  {"func F() { panic(1) }", "builtin panic"},
		"iface":   {"type W interface{ Write() }\nfunc F(w W) { w.Write() }", "cannot be proven pure"},
		"funcarg": {"func F(g func() int) int { return g() }", "cannot be proven pure"},
		"outside": {"import \"example.com/k/other\"\nfunc F() { other.Do() }", "impure or unclassified call"},
	}
	files := map[string]string{
		"go.mod":         goMod,
		".goscope.json":  `{"pure_packages": ["pure"]}`,
		"other/other.go": "package other\n\nfunc Do() {}\n",
	}
	for name, tc := range cases {
		code, header := tc[0], "package "+name+"\n\n"
		if strings.HasPrefix(code, "import ") {
			line, rest, _ := strings.Cut(code, "\n")
			header += line + "\n\n"
			code = rest
		}
		files["pure/"+name+"/case.go"] = header + code + "\n"
	}
	findings := kernelFindings(t, writeFixture(t, files), "./...")
	for name, tc := range cases {
		found := false
		var seen []string
		for _, f := range findings {
			if f.File == "pure/"+name+"/case.go" {
				seen = append(seen, f.Message)
				found = found || (f.Rule == guard.RulePureLeaf && strings.Contains(f.Message, tc[1]))
			}
		}
		if !found {
			t.Errorf("%s: want pure-leaf containing %q, got %q", name, tc[1], seen)
		}
	}
}

func TestKernelCannotBeWaived(t *testing.T) {
	dir := writeFixture(t, map[string]string{
		"go.mod":        goMod,
		".goscope.json": `{"disable": ["logic-kernel"], "logic_packages": ["logic"]}`,
		"logic/a.go":    "// Code generated by hand. DO NOT EDIT.\npackage logic\n\nfunc F(p *int) {} //goscope:ignore-err: nope\n",
		"logic/b.go":    "//go:build never\n\npackage logic\n",
	})
	got := kernelFindings(t, dir, "./logic")
	var all []string
	for _, f := range got {
		all = append(all, string(f.Rule)+" "+f.File+" "+f.Message)
	}
	joined := strings.Join(all, "\n")
	for _, want := range []string{
		`config-error .goscope.json mandatory rule "logic-kernel" cannot be disabled`,
		"logic-kernel logic/a.go parameter p is a pointer",
		"logic-kernel logic/b.go build-constrained file is not verified",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
}

func TestPartialPatternStillResolvesCrossPackageFacts(t *testing.T) {
	dir := writeFixture(t, map[string]string{
		"go.mod":        goMod,
		".goscope.json": `{"logic_packages": ["logic", "helper"]}`,
		"ports/p.go":    "package ports\n\n//goscope:port\ntype Sink interface{ Send() error }\n",
		"helper/h.go":   "package helper\n\nimport \"example.com/k/ports\"\n\nfunc Flush(s ports.Sink) error { err := s.Send(); return err }\n",
		"logic/a.go":    "package logic\n\nimport (\n\t\"example.com/k/helper\"\n\t\"example.com/k/ports\"\n)\n\n//goscope:effects Sink.Send\nfunc F(s ports.Sink) error { err := helper.Flush(s); return err }\n",
	})
	if got := kernelFindings(t, dir, "./logic"); len(got) != 0 {
		t.Fatalf("single-package check must see other packages' directives and rows: %+v", got)
	}
}

func TestMalformedConfigEntries(t *testing.T) {
	for name, tc := range map[string][2]string{
		"missingpkg":  {`{"logic_packages": ["nope"]}`, "matches no Go package"},
		"dotslash":    {`{"logic_packages": ["./logic"]}`, "without a leading ./"},
		"wildcard":    {`{"pure_packages": ["logic/..."]}`, "wildcards"},
		"overlap":     {`{"logic_packages": ["logic"], "pure_packages": ["logic"]}`, "overlap"},
		"badkind":     {`{"ports": {"S.Send": {"kind": "maybe"}}}`, "must be read, write, external, or undo"},
		"undotarget":  {`{"ports": {"S.Send": {"kind": "undo"}}}`, "must name the operation it compensates"},
		"badkey":      {`{"ports": {"Send": {"kind": "write"}}}`, "ports key"},
		"typoiface":   {`{"logic_packages": ["logic"], "ports": {"Sink.Send": {"kind": "write"}}}`, "matches no interface"},
		"typomethod":  {`{"logic_packages": ["logic"], "ports": {"S.Snd": {"kind": "write"}}}`, "has no method Snd"},
		"ghostundo":   {`{"logic_packages": ["logic"], "ports": {"S.Send": {"kind": "undo", "compensates": "S.Ghost"}}}`, "names no declared port operation"},
		"unknownkey":  {`{"ports": {"S.Send": {"kind": "write", "idempotant": true}}}`, "unknown field"},
		"trailingdoc": {`{"disable": []} {"logic_packages": ["logic"]}`, "unexpected data"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := writeFixture(t, map[string]string{
				"go.mod":        goMod,
				".goscope.json": tc[0],
				"logic/a.go":    "package logic\n\ntype S interface{ Send() error }\n\nfunc F(s S) error { err := s.Send(); return err }\n",
			})
			res := guard.Run(load(t, dir, "./..."), guard.Options{MaxBytes: 20000})
			for _, f := range res.Findings {
				if f.Rule == guard.RuleConfigError && strings.Contains(f.Message, tc[1]) {
					return
				}
			}
			t.Errorf("want config-error containing %q, got %+v", tc[1], res.Findings)
		})
	}
}

func TestThreeValuedPortsMustReportThreeOutcomes(t *testing.T) {
	const names = "OutcomeDone, OutcomeRejected, OutcomeUnknown"
	module := func(outcome, result, constants string) string {
		return writeFixture(t, map[string]string{
			"go.mod":        goMod,
			".goscope.json": `{"logic_packages": ["logic"], "ports": {"S.Send": {"kind": "external"` + outcome + `}}}`,
			"logic/a.go": "package logic\n\ntype Outcome int\n\nconst (\n\t" + strings.Replace(constants, ", ", " Outcome = iota\n\t", 1) + "\n)\n\n" +
				"type Reply struct {\n\tText string\n\tHow  Outcome\n}\n\ntype S interface{ Send(n int) " + result + " }\n",
		})
	}
	const declared = `, "outcome": "three_valued"`
	for _, tc := range []struct{ name, outcome, result, constants, want string }{
		{"the enum", declared, "Outcome", names, ""},
		{"the enum and an error", declared, "(Outcome, error)", names, ""},
		{"a struct with the enum", declared, "Reply", names, ""},
		{"success has another name", declared, "Outcome", "OutcomeCommitted, OutcomeRejected, OutcomeUnknown", "Send returns no enum of this module with the constants *Done, *Rejected, and *Unknown"},
		{"one outcome is missing", declared, "Outcome", "OutcomeDone, OutcomeRejected", "Send returns no enum"},
		{"there is a fourth", declared, "Outcome", names + ", OutcomeDeferred", "logic.Outcome has constants besides *Done, *Rejected, and *Unknown"},
		{"only an error", declared, "error", names, "Send returns no enum"},
		{"not declared so", "", "Outcome", "OutcomeCommitted, OutcomeRejected, OutcomeUnknown", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := module(tc.outcome, tc.result, strings.ReplaceAll(tc.constants, ", OutcomeUnknown", "\n\tOutcomeUnknown"))
			got := ""
			for _, f := range guard.Run(load(t, dir, "./..."), guard.Options{MaxBytes: 20000}).Findings {
				got += string(f.Rule) + " " + f.Message + "\n"
			}
			if tc.want == "" && got != "" || !strings.Contains(got, tc.want) || tc.want != "" && !strings.HasPrefix(got, `config-error ports key "S.Send" is three_valued, but `) {
				t.Errorf("want a config-error containing %q, got:\n%s", tc.want, got)
			}
		})
	}
}

// Constants in test files, or in packages that only use a type, do not make it an enum.
func TestOnlyTheDeclaringPackageMakesAnEnum(t *testing.T) {
	dir := writeFixture(t, map[string]string{
		"go.mod":             goMod,
		".goscope.json":      `{"logic_packages": ["logic"], "pure_packages": ["domain"]}`,
		"domain/d.go":        "package domain\n\ntype OID string\n\ntype Mode int\n\nconst (\n\tSlow Mode = iota\n\tFast\n)\n",
		"domain/d_test.go":   "package domain\n\nconst ownOID = OID(\"own\")\n\nconst Turbo Mode = 2\n",
		"logic/a.go":         "package logic\n\nimport \"example.com/k/domain\"\n\nconst zero = domain.OID(\"0\")\n\nfunc Same(a domain.OID, m domain.Mode) bool {\n\tswitch a {\n\tcase zero:\n\t\treturn false\n\tdefault:\n\t}\n\tswitch m {\n\tcase domain.Slow, domain.Fast:\n\t}\n\treturn true\n}\n",
		"logic/a_test.go":    "package logic\n\nimport \"example.com/k/domain\"\n\nconst oldOID = domain.OID(\"old\")\n",
		"logic/more_test.go": "package logic_test\n\nimport \"example.com/k/domain\"\n\nconst newOID = domain.OID(\"new\")\n",
	})
	if got := guard.Run(load(t, dir, "./..."), guard.Options{MaxBytes: 20000}).Findings; len(got) != 0 {
		t.Errorf("a type is taken for an enum: %+v", got)
	}
}

func TestSplitPortKey(t *testing.T) {
	pkg, iface, method, ok := config.SplitPortKey("internal/orders.Stock.Reserve")
	if !ok || pkg != "internal/orders" || iface != "Stock" || method != "Reserve" {
		t.Fatalf("got %q %q %q %t", pkg, iface, method, ok)
	}
	for _, bad := range []string{"", "Stock", "Stock.", ".Reserve", "a b.C"} {
		if _, _, _, ok := config.SplitPortKey(bad); ok {
			t.Errorf("%q must be rejected", bad)
		}
	}
}
