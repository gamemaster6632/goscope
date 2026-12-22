package toolexec_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/local/goscope/internal/toolexec"
)

func TestToolexecNotBypassedByBuildCacheAndSubdirBuild(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/gate\n\ngo 1.24\n",
		"bad/bad.go": `package bad

import "errors"

func fail() error { return errors.New("boom") }

func Violate() {
	fail()
}
`,
		"sub/sub.go": `package sub

func Ok() int { return 1 }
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

	// Build a temporary goscope binary so -toolexec runs the exact current code.
	exeName := "goscope-test"
	if runtime.GOOS == "windows" {
		exeName += ".exe"
	}
	binPath := filepath.Join(t.TempDir(), exeName)
	goBin := findGoForTest()

	buildBin := exec.Command(goBin, "build", "-o", binPath, "../../cmd/goscope")
	if out, err := buildBin.CombinedOutput(); err != nil {
		t.Fatalf("build goscope binary: %v\n%s", err, string(out))
	}

	// 1. Warm Go's build cache with a plain `go build ./...` first.
	plain := exec.Command(goBin, "build", "./...")
	plain.Dir = dir
	if out, err := plain.CombinedOutput(); err != nil {
		t.Fatalf("plain go build failed: %v\n%s", err, string(out))
	}

	// 2. Now run `go build -toolexec="<bin> toolexec" ./...`: MUST NOT reuse plain cache & MUST FAIL!
	gated := exec.Command(goBin, "build", "-toolexec="+binPath+" toolexec", "./...")
	gated.Dir = dir
	out, err := gated.CombinedOutput()
	if err == nil {
		t.Fatalf("expected toolexec build to FAIL on bad/bad.go even after plain go build cached it; output:\n%s", string(out))
	}

	// 3. Running RunGuardedBuild from clean subdirectory `sub/` must still inspect the whole module and block!
	code := toolexec.RunGuardedBuild(filepath.Join(dir, "sub"), []string{"."}, 4000)
	if code == 0 {
		t.Fatalf("expected RunGuardedBuild from subdirectory to catch violation in sibling package bad/bad.go")
	}
}

func findGoForTest() string {
	if p, err := exec.LookPath("go"); err == nil {
		return p
	}
	if runtime.GOOS == "windows" {
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			cand := filepath.Join(local, "Programs", "go", "bin", "go.exe")
			if _, err := os.Stat(cand); err == nil {
				return cand
			}
		}
	}
	return "go"
}
