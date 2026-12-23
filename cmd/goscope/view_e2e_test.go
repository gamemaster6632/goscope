package main_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func shopRepo(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	src := filepath.Join("..", "..", "internal", "view", "testdata", "shop")
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), []byte(strings.ReplaceAll(string(raw), "\r\n", "\n")), 0o644)
	})
	if err != nil {
		t.Fatalf("copy fixture: %v", err)
	}
	git(t, dst, "init", "-q")
	git(t, dst, "add", "-A")
	git(t, dst, "commit", "-q", "-m", "base")
	return dst
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "core.autocrlf=false", "-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func replace(t *testing.T, dir, file, old, new string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(file))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(raw), old) != 1 {
		t.Fatalf("%q must occur once in %s", old, file)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), old, new, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestViewCommands(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "goscope")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	dir := shopRepo(t)

	run := func(wantCode int, args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		cmd := exec.Command(bin, args...)
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		code := 0
		if err := cmd.Run(); err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatalf("run %v: %v", args, err)
			}
			code = exit.ExitCode()
		}
		if code != wantCode {
			t.Fatalf("%v: exit %d, want %d\n%s%s", args, code, wantCode, stdout.String(), stderr.String())
		}
		return stdout.String() + stderr.String()
	}
	expect := func(out string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
	}

	expect(run(0, "check", "-dir", dir, "./..."), "PASS", "issues=0")
	expect(run(0, "view", "-dir", dir, "-budget", "20000"), "partial-failure ledger", "== STATE_MATRIX", "== ASSUMPTIONS", "unknown_effects=0")

	only := run(0, "view", "-dir", dir, "-budget", "20000", "order.Cancel")
	expect(only, "== internal/order.Cancel")
	if strings.Contains(only, "== internal/order.Submit") {
		t.Errorf("target must select one function:\n%s", only)
	}
	expect(run(1, "view", "-dir", dir, "order.Missing"), "no logic function matches")

	snapshot := filepath.Join(t.TempDir(), "ir.json")
	raw := run(0, "view", "-dir", dir, "-json")
	if !json.Valid([]byte(raw)) {
		t.Fatalf("view -json is not JSON:\n%s", raw)
	}
	if err := os.WriteFile(snapshot, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	expect(run(0, "view-diff", "-dir", dir, "-exit-code"), "SEMANTIC_DIFF base=HEAD: EMPTY")
	expect(run(0, "view-diff", "-dir", dir, "-baseline", snapshot, "-exit-code"), "EMPTY")

	replace(t, dir, "internal/order/submit.go", "total <= 0", "total < 0")
	for _, args := range [][]string{
		{"view-diff", "-dir", dir, "-exit-code"},
		{"view-diff", "-dir", dir, "-baseline", snapshot, "-exit-code"},
	} {
		expect(run(1, args...), "CHANGED", "internal/order.Submit", "total < 0", "total <= 0")
	}

	// Removing a package from the kernel scope must not hide edits to it.
	replace(t, dir, ".goscope.json", `"pure_packages": ["internal/pricing"],`, "")
	replace(t, dir, "internal/pricing/pricing.go", "total / 10", "total / 9")
	expect(run(0, "view-diff", "-dir", dir, "-budget", "20000"), "pure_packages", "internal/pricing.Price")

	// A commit is comparable with its parent, and the work tree is left untouched.
	git(t, dir, "commit", "-q", "-am", "change")
	expect(run(0, "view-diff", "-dir", dir), "EMPTY")
	expect(run(0, "view-diff", "-dir", dir, "-base", "HEAD~1", "-budget", "20000"), "CHANGED", "total < 0")
	if status := git(t, dir, "status", "--porcelain"); status != "" {
		t.Errorf("view-diff must not touch the repository: %q", status)
	}
	expect(run(1, "view-diff", "-dir", dir, "-base", "--output=x"), "view-diff error")
	expect(run(1, "view-diff", "-dir", dir, "-base", "nosuchref"), "view-diff error")

	// A kernel violation fails check.
	replace(t, dir, "internal/order/submit.go", "\tsaveErr := orders.Save(placed)\n", "\tgo orders.Save(o)\n\tsaveErr := orders.Save(placed)\n")
	expect(run(1, "check", "-dir", dir, "./..."), "logic-kernel", "go introduces")
}
