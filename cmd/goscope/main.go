package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/local/goscope/internal/budget"
	"github.com/local/goscope/internal/guard"
	"github.com/local/goscope/internal/impact"
	"github.com/local/goscope/internal/loader"
	"github.com/local/goscope/internal/mcp"
	"github.com/local/goscope/internal/outline"
	"github.com/local/goscope/internal/refactor"
	"github.com/local/goscope/internal/slice"
	"github.com/local/goscope/internal/toolexec"
	"github.com/local/goscope/internal/view"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}

	sub := os.Args[1]
	args := os.Args[2:]

	var code int
	switch sub {
	case "api":
		code = runAPI(args)
	case "slice":
		code = runSlice(args)
	case "impact":
		code = runImpact(args)
	case "diff-impact":
		code = runDiffImpact(args)
	case "check":
		code = runCheck(args)
	case "view":
		code = runView(args)
	case "view-diff":
		code = runViewDiff(args)
	case "rename":
		code = runRename(args)
	case "build":
		code = runBuild(args)
	case "toolexec":
		code = toolexec.RunGate(args)
	case "mcp":
		code = runMCP(args)
	case "-h", "--help", "help":
		printUsage()
		code = 0
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", sub)
		printUsage()
		code = 2
	}
	os.Exit(code)
}

func runAPI(args []string) int {
	fs := flag.NewFlagSet("api", flag.ExitOnError)
	dir := fs.String("dir", "", "workspace directory")
	all := fs.Bool("all", false, "include unexported declarations")
	maxBytes := fs.Int("budget", budget.DefaultMaxBytes, "max output bytes")
	_ = fs.Parse(args) //goscope:ignore-err: ExitOnError handles parse errors

	ws, err := loader.Load(loader.Options{
		Dir:          *dir,
		Patterns:     fs.Args(),
		IncludeTests: false,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "api error: %v\n", err)
		return 1
	}
	fmt.Print(outline.Render(ws, outline.Options{
		IncludeUnexported: *all,
		MaxBytes:          *maxBytes,
	}))
	return 0
}

func runSlice(args []string) int {
	fs := flag.NewFlagSet("slice", flag.ExitOnError)
	dir := fs.String("dir", "", "workspace directory")
	deps := fs.Bool("deps", true, "list internal symbols referenced in body")
	maxBytes := fs.Int("budget", budget.DefaultMaxBytes, "max output bytes")
	_ = fs.Parse(args) //goscope:ignore-err: ExitOnError handles parse errors

	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "usage: goscope slice [flags] <file.go:line | Symbol | Type.Method>")
		return 2
	}

	ws, err := loader.Load(loader.Options{
		Dir:          *dir,
		Patterns:     []string{"./..."},
		IncludeTests: true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "slice error: %v\n", err)
		return 1
	}

	out, err := slice.Render(ws, fs.Arg(0), slice.Options{
		MaxBytes:    *maxBytes,
		IncludeDeps: *deps,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "slice error: %v\n", err)
		return 1
	}
	fmt.Print(out)
	return 0
}

func runImpact(args []string) int {
	fs := flag.NewFlagSet("impact", flag.ExitOnError)
	dir := fs.String("dir", "", "workspace directory")
	depth := fs.Int("depth", 2, "caller ripple depth")
	slices := fs.Int("slices", 2, "max representative slices per usage kind")
	radius := fs.Int("radius", 1, "context lines around representative slice")
	maxBytes := fs.Int("budget", budget.DefaultMaxBytes, "max output bytes")
	_ = fs.Parse(args) //goscope:ignore-err: ExitOnError handles parse errors

	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "usage: goscope impact [flags] <file.go:line | Symbol | Type.Method>")
		return 2
	}

	ws, err := loader.Load(loader.Options{
		Dir:          *dir,
		Patterns:     []string{"./..."},
		IncludeTests: true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "impact error: %v\n", err)
		return 1
	}

	opts := impact.Options{
		MaxBytes:         *maxBytes,
		MaxDepth:         *depth,
		MaxSlicesPerKind: *slices,
		SnippetRadius:    *radius,
	}
	rep, err := impact.Analyze(ws, fs.Arg(0), opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "impact error: %v\n", err)
		return 1
	}
	fmt.Print(impact.Format(ws, rep, opts))
	return 0
}

func runDiffImpact(args []string) int {
	fs := flag.NewFlagSet("diff-impact", flag.ExitOnError)
	dir := fs.String("dir", "", "workspace directory")
	base := fs.String("base", "", "git base ref (default: working tree diff)")
	maxBytes := fs.Int("budget", budget.DefaultMaxBytes, "max output bytes")
	_ = fs.Parse(args) //goscope:ignore-err: ExitOnError handles parse errors

	ws, err := loader.Load(loader.Options{
		Dir:          *dir,
		Patterns:     []string{"./..."},
		IncludeTests: true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "diff-impact error: %v\n", err)
		return 1
	}

	out, err := impact.DiffImpact(ws, *base, impact.Options{
		MaxBytes: *maxBytes,
		MaxDepth: 2,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "diff-impact error: %v\n", err)
		return 1
	}
	fmt.Print(out)
	return 0
}

func runCheck(args []string) int {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	dir := fs.String("dir", "", "workspace directory")
	disable := fs.String("disable", "", "comma-separated rule IDs to disable")
	changed := fs.Bool("changed", false, "only report findings on git-changed/untracked Go files")
	base := fs.String("base", "", "git base ref for -changed mode (implies -changed)")
	maxBytes := fs.Int("budget", budget.DefaultMaxBytes, "max output bytes")
	_ = fs.Parse(args) //goscope:ignore-err: ExitOnError handles parse errors

	ws, err := loader.Load(loader.Options{
		Dir:          *dir,
		Patterns:     fs.Args(),
		IncludeTests: true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "check error: %v\n", err)
		return 1
	}

	var onlyFiles map[string]bool
	filterFiles := false
	if *changed || *base != "" {
		cs, err := impact.ChangedGoFiles(ws.ModuleDir, *base)
		if err != nil {
			fmt.Fprintf(os.Stderr, "check error: %v\n", err)
			return 1
		}
		if len(cs.Files) == 0 && len(cs.Deleted) == 0 {
			fmt.Println("PASS changed_files=0 issues=0")
			return 0
		}
		onlyFiles = cs.Files
		filterFiles = true
	}

	disabled := make(map[guard.RuleID]bool)
	if *disable != "" {
		for _, r := range strings.Split(*disable, ",") {
			if trimmed := strings.TrimSpace(r); trimmed != "" {
				disabled[guard.RuleID(trimmed)] = true
			}
		}
	}

	res := guard.Run(ws, guard.Options{
		MaxBytes:      *maxBytes,
		DisabledRules: disabled,
		OnlyFiles:     onlyFiles,
		FilterFiles:   filterFiles,
	})
	fmt.Print(guard.Format(res, *maxBytes))
	if len(res.Findings) > 0 {
		return 1
	}
	return 0
}

// loadForView loads production packages of the whole module; targets only select what is shown.
func loadForView(dir string) (*loader.Workspace, error) {
	return loader.Load(loader.Options{
		Dir:          dir,
		Patterns:     []string{"./..."},
		IncludeTests: false,
	})
}

func runView(args []string) int {
	fs := flag.NewFlagSet("view", flag.ExitOnError)
	dir := fs.String("dir", "", "workspace directory")
	maxBytes := fs.Int("budget", budget.DefaultMaxBytes, "max output bytes")
	asJSON := fs.Bool("json", false, "emit the full Semantic IR snapshot (usable with view-diff -baseline)")
	_ = fs.Parse(args) //goscope:ignore-err: ExitOnError handles parse errors

	ws, err := loadForView(*dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "view error: %v\n", err)
		return 1
	}
	targets := view.NormalizeTargets(fs.Args())
	prog, err := view.View(ws, targets)
	if err != nil {
		fmt.Fprintf(os.Stderr, "view error: %v\n", err)
		return 1
	}
	if *asJSON {
		raw, err := prog.Encode()
		if err != nil {
			fmt.Fprintf(os.Stderr, "view error: %v\n", err)
			return 1
		}
		fmt.Println(string(raw))
	} else {
		fmt.Print(view.Render(prog, targets, *maxBytes))
	}
	if len(prog.Errors) > 0 {
		return 1
	}
	return 0
}

func runViewDiff(args []string) int {
	fs := flag.NewFlagSet("view-diff", flag.ExitOnError)
	dir := fs.String("dir", "", "workspace directory")
	base := fs.String("base", "HEAD", "git base ref")
	baseline := fs.String("baseline", "", "IR snapshot from `view -json` to compare against instead of a git ref")
	maxBytes := fs.Int("budget", budget.DefaultMaxBytes, "max output bytes")
	exitCode := fs.Bool("exit-code", false, "exit 1 when the semantic diff is not empty")
	_ = fs.Parse(args) //goscope:ignore-err: ExitOnError handles parse errors

	ws, err := loadForView(*dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "view-diff error: %v\n", err)
		return 1
	}
	targets := view.NormalizeTargets(fs.Args())
	name := *base
	var rep view.Report
	if *baseline != "" {
		name = *baseline
		rep, err = compareSnapshot(ws, *baseline, targets)
	} else {
		var cmp view.Comparison
		cmp, err = view.CompareRef(ws, *base, targets)
		rep = cmp.Report
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "view-diff error: %v\n", err)
		return 1
	}
	fmt.Print(view.FormatDiff(rep, name, targets, *maxBytes))
	if *exitCode && !rep.Empty() {
		return 1
	}
	return 0
}

func compareSnapshot(ws *loader.Workspace, path string, targets []string) (view.Report, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return view.Report{}, err
	}
	old, err := view.Decode(raw)
	if err != nil {
		return view.Report{}, err
	}
	now, err := view.View(ws, targets)
	if err != nil {
		return view.Report{}, err
	}
	return view.Diff(old, now)
}

func runRename(args []string) int {
	fs := flag.NewFlagSet("rename", flag.ExitOnError)
	dir := fs.String("dir", "", "workspace directory")
	dry := fs.Bool("dry", false, "preview changes without writing files")
	maxBytes := fs.Int("budget", budget.DefaultMaxBytes, "max output bytes")
	_ = fs.Parse(args) //goscope:ignore-err: ExitOnError handles parse errors

	if fs.NArg() < 2 {
		fmt.Fprintln(os.Stderr, "usage: goscope rename [flags] <target> <newName>")
		return 2
	}

	ws, err := loader.Load(loader.Options{
		Dir:          *dir,
		Patterns:     []string{"./..."},
		IncludeTests: true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "rename error: %v\n", err)
		return 1
	}

	out, err := refactor.Rename(ws, fs.Arg(0), fs.Arg(1), refactor.RenameOptions{
		DryRun:   *dry,
		MaxBytes: *maxBytes,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "rename error: %v\n", err)
		return 1
	}
	fmt.Print(out)
	return 0
}

func runBuild(args []string) int {
	return toolexec.RunGuardedBuild("", args, budget.DefaultMaxBytes)
}

func runMCP(args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	dir := fs.String("dir", "", "default workspace directory")
	_ = fs.Parse(args) //goscope:ignore-err: ExitOnError handles parse errors

	if err := mcp.ServeStdio(*dir); err != nil {
		fmt.Fprintf(os.Stderr, "mcp error: %v\n", err)
		return 1
	}
	return 0
}

func printUsage() {
	fmt.Print(`goscope - Context-compressed Go impact slicer, Modded-Go gatekeeper, and MCP server

Usage:
  goscope api         [-dir .] [-all] [-budget 4000] [pkgs...]
  goscope slice       [-dir .] [-deps=true] [-budget 4000] <target>
  goscope impact      [-dir .] [-depth 2] [-slices 2] [-budget 4000] <target>
  goscope diff-impact [-dir .] [-base ref] [-budget 4000]
  goscope check       [-dir .] [-changed] [-base ref] [-disable rules] [-budget 4000] [pkgs...]
  goscope view        [-dir .] [-budget 4000] [-json] [target/pkgs...]
  goscope view-diff   [-dir .] [-base HEAD] [-baseline ir.json] [-exit-code] [-budget 4000] [pkgs...]
  goscope rename      [-dir .] [-dry] <target> <newName>
  goscope build       [go build args...]
  goscope toolexec    <tool> [args...]   (for: go build -toolexec="goscope toolexec" ./...)
  goscope mcp         [-dir .]           (stdio MCP server for AI agents)
`)
}
