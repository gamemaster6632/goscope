package refactor

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/local/goscope/internal/budget"
	"github.com/local/goscope/internal/impact"
	"github.com/local/goscope/internal/loader"
)

// RenameOptions configures semantic symbol renaming via gopls.
//goscope:partial
type RenameOptions struct {
	DryRun   bool
	MaxBytes int
}

// Rename resolves target ("file.go:line", "Symbol", "Type.Method") to an exact
// compiler position and delegates deterministic multi-file renaming to gopls.
func Rename(ws *loader.Workspace, target, newName string, opts RenameOptions) (string, error) {
	if strings.TrimSpace(newName) == "" {
		return "", fmt.Errorf("new name must not be empty")
	}

	rep, err := impact.Analyze(ws, target, impact.Options{MaxDepth: 1})
	if err != nil {
		return "", err
	}

	pos := ws.Fset.Position(rep.TargetObj.Pos())
	if !pos.IsValid() {
		return "", fmt.Errorf("resolved symbol %s has no valid source position", rep.TargetName)
	}

	goplsBin, err := findGopls()
	if err != nil {
		return "", err
	}

	locArg := fmt.Sprintf("%s:%d:%d", pos.Filename, pos.Line, pos.Column)
	args := []string{"rename"}
	if opts.DryRun {
		args = append(args, "-d")
	} else {
		args = append(args, "-w", "-d")
	}
	args = append(args, locArg, newName)

	cmd := exec.Command(goplsBin, args...)
	cmd.Dir = ws.ModuleDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("gopls rename failed: %w\n%s", err, strings.TrimSpace(string(out)))
	}

	return summarizeRenameDiff(ws, rep.TargetName, ws.PosString(rep.TargetObj.Pos()), newName, opts.DryRun, string(out), opts.MaxBytes), nil
}

func summarizeRenameDiff(ws *loader.Workspace, oldSym, oldPos, newName string, dryRun bool, diffText string, maxBytes int) string {
	bw := budget.New(maxBytes)
	mode := "APPLIED"
	if dryRun {
		mode = "DRY_RUN"
	}

	var files []string
	added := 0
	removed := 0
	for _, line := range strings.Split(diffText, "\n") {
		switch {
		case strings.HasPrefix(line, "+++ "):
			p := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
			if idx := strings.IndexByte(p, '\t'); idx >= 0 {
				p = p[:idx]
			}
			files = append(files, ws.RelPath(p))
		case strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++"):
			added++
		case strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---"):
			removed++
		}
	}

	bw.Linef("RENAME[%s] %s (%s) -> %s (files=%d +%d/-%d lines)", mode, oldSym, oldPos, newName, len(files), added, removed)
	for _, f := range files {
		if !bw.Line("  M " + f) {
			break
		}
	}
	return bw.String()
}

func findGopls() (string, error) {
	if p, err := exec.LookPath("gopls"); err == nil {
		return p, nil
	}
	exe := "gopls"
	if runtime.GOOS == "windows" {
		exe = "gopls.exe"
	}
	home, err := os.UserHomeDir()
	if err == nil {
		cand := filepath.Join(home, "go", "bin", exe)
		if _, statErr := os.Stat(cand); statErr == nil {
			return cand, nil
		}
	}
	if gopath := os.Getenv("GOPATH"); gopath != "" {
		cand := filepath.Join(gopath, "bin", exe)
		if _, statErr := os.Stat(cand); statErr == nil {
			return cand, nil
		}
	}
	return "", fmt.Errorf("gopls not found in PATH or GOPATH/bin (install via: go install golang.org/x/tools/gopls@latest)")
}
