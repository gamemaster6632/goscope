package impact_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
