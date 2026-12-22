package toolexec

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/local/goscope/internal/guard"
	"github.com/local/goscope/internal/loader"
)

const internalEnv = "GOSCOPE_INTERNAL"

// RunGate intercepts `go build -toolexec="goscope toolexec" ./...` calls.
// For `compile` invocations belonging to the current module, it runs goscope's
// strict consistency checks before allowing the Go compiler to emit object code.
func RunGate(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "goscope toolexec: missing tool path")
		return 2
	}
	toolPath := args[0]
	toolArgs := args[1:]

	// Guard against recursive invocation when packages.Load invokes `go list`.
	if os.Getenv(internalEnv) != "1" && isCompileTool(toolPath) {
		// Prefer TOOLEXEC_IMPORTPATH over `-p` because Go passes `-p main` for executable packages!
		pkgPath := strings.TrimSpace(os.Getenv("TOOLEXEC_IMPORTPATH"))
		if pkgPath == "" {
			pkgPath = extractFlagValue(toolArgs, "-p")
		}
		if pkgPath != "" {
			modDir, modPath := findModuleRoot(".")
			if modPath != "" && isModulePkg(pkgPath, modPath) {
				if code := checkSinglePackage(modDir, pkgPath); code != 0 {
					return code
				}
			}
		}
	}

	cmd := exec.Command(toolPath, toolArgs...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "goscope toolexec: exec %s: %v\n", toolPath, err)
		return 1
	}
	return 0
}

// RunGuardedBuild runs goscope's full-module consistency gate once, then executes `go build`.
func RunGuardedBuild(dir string, goBuildArgs []string, maxBytes int) int {
	ws, err := loader.Load(loader.Options{
		Dir:          dir,
		Patterns:     []string{"./..."},
		IncludeTests: true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "goscope build: load failed: %v\n", err)
		return 1
	}

	res := guard.Run(ws, guard.Options{MaxBytes: maxBytes})
	if len(res.Findings) > 0 {
		fmt.Fprint(os.Stderr, guard.Format(res, maxBytes))
		fmt.Fprintln(os.Stderr, "BUILD BLOCKED by goscope consistency gate")
		return 1
	}

	goBin := findGoBin()
	cmdArgs := append([]string{"build"}, goBuildArgs...)
	cmd := exec.Command(goBin, cmdArgs...)
	cmd.Dir = ws.ModuleDir
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "goscope build: %v\n", err)
		return 1
	}
	fmt.Printf("BUILD OK (%s)\n", strings.TrimSpace(guard.Format(res, maxBytes)))
	return 0
}

func checkSinglePackage(modDir, pkgPath string) int {
	if err := os.Setenv(internalEnv, "1"); err != nil {
		fmt.Fprintf(os.Stderr, "[goscope toolexec] setenv failed: %v\n", err)
		return 1
	}
	defer func() {
		_ = os.Unsetenv(internalEnv) //goscope:ignore-err: best-effort env cleanup
	}()

	ws, err := loader.Load(loader.Options{
		Dir:          modDir,
		Patterns:     []string{pkgPath},
		IncludeTests: false,
	})
	if err != nil {
		// Fail closed for module packages so loader breakage cannot bypass enforcement.
		fmt.Fprintf(os.Stderr, "[goscope toolexec] failed to load %s: %v\n", pkgPath, err)
		return 1
	}

	res := guard.Run(ws, guard.Options{MaxBytes: 4000})
	if len(res.Findings) > 0 {
		fmt.Fprintf(os.Stderr, "[goscope toolexec] blocked %s:\n%s", pkgPath, guard.Format(res, 4000))
		return 1
	}
	return 0
}

func isCompileTool(toolPath string) bool {
	base := strings.ToLower(filepath.Base(toolPath))
	return base == "compile" || base == "compile.exe"
}

func extractFlagValue(args []string, flag string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == flag && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(args[i], flag+"=") {
			return strings.TrimPrefix(args[i], flag+"=")
		}
	}
	return ""
}

func isModulePkg(pkgPath, modPath string) bool {
	return pkgPath == modPath || strings.HasPrefix(pkgPath, modPath+"/")
}

// findModuleRoot walks upward from startDir to locate the nearest go.mod and module path.
func findModuleRoot(startDir string) (string, string) {
	dir, err := filepath.Abs(startDir)
	if err != nil {
		return "", ""
	}
	for {
		raw, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "module ") {
					return dir, strings.TrimSpace(strings.TrimPrefix(line, "module "))
				}
			}
			return dir, ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", ""
		}
		dir = parent
	}
}

func findGoBin() string {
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
