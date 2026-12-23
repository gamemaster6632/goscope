// Package adapter provides real local filesystem, exclusive lockfile, WAL journal, and Git
// plumbing implementations of the pinset ports.
package adapter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"example.com/pinset/internal/domain"
)

const defaultGitTimeout = 10 * time.Second

var (
	// ErrInvalidMirrors reports a Mirrors batch whose count N is out of range.
	ErrInvalidMirrors = errors.New("mirror count out of range")
	// ErrDuplicateMirror reports two mirror paths that resolve to the same repository on disk.
	ErrDuplicateMirror = errors.New("duplicate or aliased mirror repository")
)

// GitRefs moves and observes refs/pinset/* in local bare or non-bare Git repositories using
// compare-and-swap `git update-ref` plumbing.
type GitRefs struct {
	Timeout time.Duration
	GitBin  string
}

// NewGitRefs creates a GitRefs adapter with the given per-command timeout.
// A non-positive timeout defaults to 10 seconds.
func NewGitRefs(timeout time.Duration) *GitRefs {
	if timeout <= 0 {
		timeout = defaultGitTimeout
	}
	return &GitRefs{
		Timeout: timeout,
		GitBin:  "git",
	}
}

func (g *GitRefs) timeout() time.Duration {
	if g.Timeout <= 0 {
		return defaultGitTimeout
	}
	return g.Timeout
}

func (g *GitRefs) bin() string {
	if g.GitBin == "" {
		return "git"
	}
	return g.GitBin
}

func gitEnv() []string {
	return append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
	)
}

func (g *GitRefs) runGit(ctx context.Context, dir string, args ...string) (stdout, stderr string, err error) {
	cmd := exec.CommandContext(ctx, g.bin(), args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	return strings.TrimSpace(outBuf.String()), strings.TrimSpace(errBuf.String()), err
}

// Observe reads the first m.N mirror refs. An unreadable or missing repository is reported as
// Observed{Readable: false} rather than returning an error.
func (g *GitRefs) Observe(m domain.Mirrors) ([domain.MaxPins]domain.Observed, error) {
	var heads [domain.MaxPins]domain.Observed
	if m.N < 0 || m.N > domain.MaxPins {
		return heads, fmt.Errorf("%w: %d", ErrInvalidMirrors, m.N)
	}
	for i := 0; i < m.N; i++ {
		heads[i] = g.observeOne(m.Repos[i], m.Ref)
	}
	return heads, nil
}

func (g *GitRefs) observeOne(repo, ref string) domain.Observed {
	if repo == "" || ref == "" {
		return domain.Observed{OID: "", Readable: false}
	}
	info, err := os.Stat(repo)
	if err != nil || !info.IsDir() {
		return domain.Observed{OID: "", Readable: false}
	}
	ctx, cancel := context.WithTimeout(context.Background(), g.timeout())
	defer cancel()

	if _, _, err := g.runGit(ctx, repo, "rev-parse", "--git-dir"); err != nil {
		return domain.Observed{OID: "", Readable: false}
	}

	out, _, err := g.runGit(ctx, repo, "rev-parse", "--verify", "--quiet", ref)
	if err == nil {
		return domain.Observed{OID: domain.OID(out), Readable: true}
	}
	if ctx.Err() != nil {
		return domain.Observed{OID: "", Readable: false}
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && out == "" {
		// Valid readable repository where the ref does not exist yet.
		return domain.Observed{OID: "", Readable: true}
	}
	return domain.Observed{OID: "", Readable: false}
}

// Advance atomically moves p.Ref from p.Old to p.New using CAS `git update-ref`.
func (g *GitRefs) Advance(p domain.Pin) domain.Outcome {
	return g.updateRef(p.Repo, p.Ref, p.New, p.Old)
}

// Restore atomically moves p.Ref from p.New back to p.Old using CAS `git update-ref`.
func (g *GitRefs) Restore(p domain.Pin) domain.Outcome {
	return g.updateRef(p.Repo, p.Ref, p.Old, p.New)
}

func (g *GitRefs) updateRef(repo, ref string, newOID, oldOID domain.OID) domain.Outcome {
	if repo == "" || ref == "" || (newOID == "" && oldOID == "") {
		return domain.OutcomeRejected
	}
	if info, err := os.Stat(repo); err != nil || !info.IsDir() {
		return domain.OutcomeRejected
	}

	args := make([]string, 0, 5)
	if newOID == "" {
		// Restoring a ref that did not exist before the promotion deletes it via CAS.
		args = append(args, "update-ref", "-d", ref, string(oldOID))
	} else {
		// Empty oldOID tells Git the ref must not yet exist.
		args = append(args, "update-ref", ref, string(newOID), string(oldOID))
	}

	ctx, cancel := context.WithTimeout(context.Background(), g.timeout())
	defer cancel()

	_, stderr, err := g.runGit(ctx, repo, args...)
	if ctx.Err() != nil {
		return domain.OutcomeUnknown
	}
	if err == nil {
		return domain.OutcomeDone
	}
	if errors.Is(err, exec.ErrNotFound) {
		return domain.OutcomeRejected
	}
	if isRefusalStderr(stderr) {
		return domain.OutcomeRejected
	}
	return domain.OutcomeUnknown
}

func isRefusalStderr(stderr string) bool {
	s := strings.ToLower(stderr)
	for _, needle := range []string{
		"cannot lock ref",
		"but expected",
		"already exists",
		"not a valid",
		"not a git repository",
		"cannot resolve",
		"refusing",
		"does not exist",
		"no such ref",
	} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

// CheckDistinctMirrors opens metadata for each mirror repository and compares them with os.SameFile
// so duplicate paths, relative aliases, symlinks, and Windows case-folded aliases are rejected
// before any mutation begins.
func CheckDistinctMirrors(m domain.Mirrors) error {
	if m.N < 0 || m.N > domain.MaxPins {
		return fmt.Errorf("%w: %d", ErrInvalidMirrors, m.N)
	}
	infos := make([]os.FileInfo, 0, m.N)
	for i := 0; i < m.N; i++ {
		repo := m.Repos[i]
		info, err := statRepoIdentity(repo)
		if err != nil {
			return fmt.Errorf("mirror %d (%q): %w", i, repo, err)
		}
		for j, prev := range infos {
			if os.SameFile(prev, info) {
				return fmt.Errorf("%w: mirror %d (%q) and mirror %d (%q)", ErrDuplicateMirror, j, m.Repos[j], i, repo)
			}
		}
		infos = append(infos, info)
	}
	return nil
}

func statRepoIdentity(repo string) (os.FileInfo, error) {
	candidates := []string{
		filepath.Join(repo, "HEAD"),
		filepath.Join(repo, ".git", "HEAD"),
		repo,
	}
	var lastErr error
	for _, p := range candidates {
		f, err := os.Open(p)
		if err != nil {
			lastErr = err
			continue
		}
		info, statErr := f.Stat()
		closeErr := f.Close()
		if statErr != nil {
			return nil, errors.Join(statErr, closeErr)
		}
		if closeErr != nil {
			return nil, closeErr
		}
		return info, nil
	}
	return nil, lastErr
}
