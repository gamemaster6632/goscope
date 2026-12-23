package view

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/local/goscope/internal/config"
	"github.com/local/goscope/internal/loader"
)

// Comparison is the result of diffing the workspace against a baseline.
//
//goscope:partial
type Comparison struct {
	Report Report
	Base   *Program
	Head   *Program
}

// CompareRef diffs the workspace IR against the IR of the same module at a git ref. Both sides are
// built over the union of their configured scopes, so removing a package from the kernel cannot
// hide changes to it.
func CompareRef(ws *loader.Workspace, ref string, targets []string) (Comparison, error) {
	cfg, err := config.Load(ws.ModuleDir)
	if err != nil {
		return Comparison{}, err
	}
	baseDir, cleanup, err := checkoutRef(ws.ModuleDir, ref)
	if err != nil {
		return Comparison{}, err
	}
	defer cleanup()
	baseCfg, err := config.Load(baseDir)
	if err != nil {
		return Comparison{}, fmt.Errorf("base %s: %w", ref, err)
	}
	extra := targetPackages(ws.ModuleDir, targets)
	logic := append(append(append([]string(nil), cfg.LogicPackages...), baseCfg.LogicPackages...), extra...)
	pure := append(append([]string(nil), cfg.PurePackages...), baseCfg.PurePackages...)
	if len(logic)+len(pure) == 0 {
		return Comparison{}, errNothingToView
	}
	opts := Options{ExtraLogic: logic, ExtraPure: pure}

	head, err := Build(ws, cfg, opts)
	if err != nil {
		return Comparison{}, err
	}
	baseWs, err := loader.Load(loader.Options{Dir: baseDir, Patterns: []string{"./..."}, IncludeTests: false, Env: isolatedWork()})
	if err != nil {
		return Comparison{}, fmt.Errorf("load base %s: %w", ref, err)
	}
	base, err := Build(baseWs, baseCfg, opts)
	if err != nil {
		return Comparison{}, fmt.Errorf("base %s: %w", ref, err)
	}
	rep, err := Diff(base, head)
	if err != nil {
		return Comparison{}, err
	}
	return Comparison{Report: rep, Base: base, Head: head}, nil
}

var errNothingToView = errors.New("no logic_packages or pure_packages in .goscope.json; configure them or pass package targets")

// View builds the IR of the workspace for rendering, viewing targeted packages even when ungoverned.
func View(ws *loader.Workspace, targets []string) (*Program, error) {
	cfg, err := config.Load(ws.ModuleDir)
	if err != nil {
		return nil, err
	}
	extra := targetPackages(ws.ModuleDir, targets)
	if len(cfg.LogicPackages)+len(cfg.PurePackages)+len(extra) == 0 {
		return nil, errNothingToView
	}
	p, err := Build(ws, cfg, Options{ExtraLogic: extra, ExtraPure: nil})
	if err != nil {
		return nil, err
	}
	if missing := UnmatchedTargets(p, targets); len(missing) > 0 {
		return nil, fmt.Errorf("no logic function matches target(s): %s", strings.Join(missing, ", "))
	}
	return p, nil
}

// targetPackages returns the targets that name a package directory of the module.
func targetPackages(moduleDir string, targets []string) []string {
	var out []string
	for _, t := range targets {
		if info, err := os.Stat(filepath.Join(moduleDir, filepath.FromSlash(t))); err == nil && info.IsDir() {
			out = append(out, t)
		}
	}
	return out
}

// isolatedWork stops an absolute GOWORK from redirecting the baseline load to current sources.
func isolatedWork() []string {
	if w := os.Getenv("GOWORK"); w != "" && w != "off" {
		return []string{"GOWORK=off"}
	}
	return nil
}

// checkoutRef materializes the repository tree at ref in a temporary directory without touching
// the work tree or index, and returns the directory corresponding to moduleDir.
func checkoutRef(moduleDir, ref string) (string, func(), error) {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.HasPrefix(ref, "-") {
		return "", nil, fmt.Errorf("invalid base ref %q", ref)
	}
	git := func(env []string, args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = moduleDir
		cmd.Env = append(os.Environ(), env...)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("git %s: %w (%s)", args[0], err, strings.TrimSpace(stderr.String()))
		}
		return strings.TrimSpace(string(out)), nil
	}
	sha, err := git(nil, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return "", nil, fmt.Errorf("invalid git ref %q: %w", ref, err)
	}
	prefix, err := git(nil, "rev-parse", "--show-prefix")
	if err != nil {
		return "", nil, err
	}
	tmp, err := os.MkdirTemp("", "goscope-base-*")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() {
		_ = os.RemoveAll(tmp) //goscope:ignore-err: best-effort removal of a temporary checkout
	}
	// Resolve short (8.3) or symlinked temp paths so module-relative positions stay relative.
	if real, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = real
	}
	tree := filepath.Join(tmp, "tree")
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if _, err := git(env, "read-tree", sha); err != nil {
		cleanup()
		return "", nil, err
	}
	// checkout-index ignores export-ignore attributes, unlike git archive.
	if _, err := git(env, "checkout-index", "--all", "--force", "--prefix="+filepath.ToSlash(tree)+"/"); err != nil {
		cleanup()
		return "", nil, err
	}
	dir := filepath.Join(tree, filepath.FromSlash(prefix))
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("base %s has no go.mod at %q", ref, prefix)
	}
	return dir, cleanup, nil
}
