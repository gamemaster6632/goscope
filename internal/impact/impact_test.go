package impact_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/local/goscope/internal/guard"
	"github.com/local/goscope/internal/impact"
	"github.com/local/goscope/internal/loader"
)

func TestImpactFindsInterfacesClustersAndTwoHopCallers(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.24\n",
		"store/store.go": `package store

type Account struct {
	ID      string
	Balance int
}

type Repo interface {
	Save(a Account) error
}

type MemRepo struct{}

func (MemRepo) Save(a Account) error { return nil }
`,
		"service/service.go": `package service

import "example.com/app/store"

func Deposit(r store.Repo, id string, amount int) error {
	acc := store.Account{ID: id, Balance: amount}
	return r.Save(acc)
}

func HandleCheckout(r store.Repo) error {
	return Deposit(r, "u1", 100)
}
`,
		"service/service_test.go": `package service

import (
	"testing"
	"example.com/app/store"
)

func TestHandleCheckout(t *testing.T) {
	if err := HandleCheckout(store.MemRepo{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
`,
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	ws, err := loader.Load(loader.Options{
		Dir:          dir,
		Patterns:     []string{"./..."},
		IncludeTests: true,
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// 1. Check interface relation detection on Repo.
	repoRep, err := impact.Analyze(ws, "store.Repo", impact.Options{MaxDepth: 2})
	if err != nil {
		t.Fatalf("Analyze store.Repo: %v", err)
	}
	if len(repoRep.RelatedIfaces) == 0 || !strings.Contains(repoRep.RelatedIfaces[0], "MemRepo") {
		t.Errorf("expected MemRepo in RelatedIfaces, got %v", repoRep.RelatedIfaces)
	}

	// 2. Check struct-lit + 2-hop caller ripple on Account.
	accRep, err := impact.Analyze(ws, "store.Account", impact.Options{MaxDepth: 2})
	if err != nil {
		t.Fatalf("Analyze store.Account: %v", err)
	}
	out := impact.Format(ws, accRep, impact.Options{MaxBytes: 2000, MaxSlicesPerKind: 1, SnippetRadius: 1})
	if !strings.Contains(out, "USAGE[struct-lit]") {
		t.Errorf("expected struct-lit cluster in output:\n%s", out)
	}
	if !strings.Contains(out, "HandleCheckout") {
		t.Errorf("expected 2-hop caller HandleCheckout in output:\n%s", out)
	}
	if len(out) > 2050 {
		t.Errorf("output exceeded budget: %d bytes", len(out))
	}
}

func TestImpactAmbiguityAndThreeHopTests(t *testing.T) {
	ws, err := loader.Load(loader.Options{
		Dir:          "../..",
		Patterns:     []string{"./..."},
		IncludeTests: true,
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// C3: Ambiguous symbol "Load" (exists in config.Load and loader.Load) MUST return an error.
	if _, err := impact.ResolveTarget(ws, "Load"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("expected ambiguity error for 'Load', got: %v", err)
	}

	// H4: depth=3 on guard.checkEmptyTests must report transitive tests in AffectedTests (consistent with caller ripple).
	rep, err := impact.Analyze(ws, "guard.checkEmptyTests", impact.Options{MaxDepth: 3})
	if err != nil {
		t.Fatalf("Analyze guard.checkEmptyTests: %v", err)
	}
	if len(rep.AffectedTests) == 0 {
		t.Errorf("expected transitive AffectedTests for guard.checkEmptyTests with depth=3, got 0\nchains: %v", rep.CallerChains)
	}
}

func TestImpactCrossPackageCallerWithWhiteBoxTest(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/wb\n\ngo 1.24\n",
		"core/core.go": `package core

func Calc(x int) int { return x * 2 }
`,
		// Same-package white-box test causes go/packages to create distinct types.Object pointers
		// for core [core.test] vs base core imported by svc.
		"core/core_test.go": `package core

import "testing"

func TestCalc(t *testing.T) {
	if Calc(2) != 4 {
		t.Fatal("bad calc")
	}
}
`,
		"svc/svc.go": `package svc

import "example.com/wb/core"

func Run(v int) int {
	return core.Calc(v)
}
`,
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	ws, err := loader.Load(loader.Options{Dir: dir, Patterns: []string{"./..."}, IncludeTests: true})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	rep, err := impact.Analyze(ws, "core.Calc", impact.Options{MaxDepth: 2})
	if err != nil {
		t.Fatalf("Analyze core.Calc: %v", err)
	}
	foundSvc := false
	for _, r := range rep.Refs {
		if r.File == "svc/svc.go" && r.EnclosingFunc == "Run" {
			foundSvc = true
		}
	}
	if !foundSvc {
		t.Errorf("missed cross-package caller svc/svc.go:Run when target pkg has white-box _test.go!\nrefs=%+v", rep.Refs)
	}
}

func TestDiffImpactAndChangedFilesGitEdgeCases(t *testing.T) {
	gitRoot := t.TempDir()
	modDir := filepath.Join(gitRoot, "services", "api")

	writeFile := func(base, rel, content string) {
		full := filepath.Join(base, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = gitRoot
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	runGit("init")
	runGit("config", "user.name", "tester")
	runGit("config", "user.email", "tester@example.com")
	// Enable diff.noprefix=true to verify immunity.
	runGit("config", "diff.noprefix", "true")

	writeFile(modDir, "go.mod", "module example.com/subapi\n\ngo 1.24\n")
	writeFile(modDir, "helper.go", "package subapi\n\nfunc Helper() int { return 1 }\n")
	writeFile(modDir, "app.go", "package subapi\n\nfunc App() int { return Helper() }\n")
	runGit("add", "-A")
	runGit("commit", "-m", "initial")

	// 1. Modify tracked file + add untracked file under nested go.mod with -base HEAD and diff.noprefix=true.
	writeFile(modDir, "helper.go", "package subapi\n\nfunc Helper() int { return 2 }\n")
	writeFile(modDir, "newfile.go", "package subapi\n\nfunc NewUntracked() int { return 3 }\n")

	cs, err := impact.ChangedGoFiles(modDir, "HEAD")
	if err != nil {
		t.Fatalf("ChangedGoFiles: %v", err)
	}
	if !cs.Files["helper.go"] {
		t.Errorf("expected helper.go in changed files (nested go.mod + diff.noprefix=true), got %+v", cs.Files)
	}
	if !cs.Files["newfile.go"] {
		t.Errorf("expected untracked newfile.go when -base HEAD is set, got %+v", cs.Files)
	}

	ws, err := loader.Load(loader.Options{Dir: modDir, Patterns: []string{"./..."}, IncludeTests: true})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	diffOut, err := impact.DiffImpact(ws, "HEAD", impact.Options{MaxBytes: 4000, MaxDepth: 2})
	if err != nil {
		t.Fatalf("DiffImpact: %v", err)
	}
	if !strings.Contains(diffOut, "Helper") || !strings.Contains(diffOut, "app.go:3") {
		t.Errorf("expected Helper and app.go impact in nested go.mod diff-impact, got:\n%s", diffOut)
	}

	// 2. Delete helper.go (breaking compilation in app.go) while leaving no modified files.
	if err := os.Remove(filepath.Join(modDir, "newfile.go")); err != nil {
		t.Fatalf("remove newfile: %v", err)
	}
	if err := os.Remove(filepath.Join(modDir, "helper.go")); err != nil {
		t.Fatalf("remove helper: %v", err)
	}
	csDel, err := impact.ChangedGoFiles(modDir, "")
	if err != nil {
		t.Fatalf("ChangedGoFiles after delete: %v", err)
	}
	if len(csDel.Deleted) != 1 || csDel.Deleted[0] != "helper.go" {
		t.Fatalf("expected deleted=[helper.go], got %+v", csDel)
	}

	wsBroken, err := loader.Load(loader.Options{Dir: modDir, Patterns: []string{"./..."}, IncludeTests: true})
	if err != nil {
		t.Fatalf("Load broken: %v", err)
	}
	res := guard.Run(wsBroken, guard.Options{OnlyFiles: csDel.Files, FilterFiles: true})
	if len(res.Findings) == 0 || res.Findings[0].Rule != guard.RuleCompileError {
		t.Errorf("deleting helper.go broke compilation and must FAIL with compile-error, got:\n%s", guard.Format(res, 4000))
	}
}
