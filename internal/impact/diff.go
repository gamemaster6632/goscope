package impact

import (
	"fmt"
	"go/ast"
	"go/types"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/local/goscope/internal/budget"
	"github.com/local/goscope/internal/loader"
)

var hunkRe = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

type lineSpan struct {
	start int
	end   int
}

type gitChangeSet struct {
	changedLines   map[string][]lineSpan
	untrackedFiles []string
	deletedFiles   []string
}

// ChangedSet reports Go files touched in git relative to the Go module directory.
type ChangedSet struct {
	Files   map[string]bool
	Deleted []string
}

// ChangedGoFiles returns module-relative paths of modified, staged, untracked, and deleted Go files
// so `goscope check -changed` can gate touched files while still catching build breakage from deletions.
func ChangedGoFiles(modDir, baseRef string) (ChangedSet, error) {
	if strings.HasPrefix(strings.TrimSpace(baseRef), "-") {
		return ChangedSet{Files: nil, Deleted: nil}, fmt.Errorf("invalid base ref %q: must not start with '-'", baseRef)
	}
	changes, err := collectGitChanges(modDir, strings.TrimSpace(baseRef))
	if err != nil {
		return ChangedSet{Files: nil, Deleted: nil}, err
	}
	out := make(map[string]bool, len(changes.changedLines)+len(changes.untrackedFiles))
	for f := range changes.changedLines {
		out[f] = true
	}
	for _, f := range changes.untrackedFiles {
		out[f] = true
	}
	return ChangedSet{
		Files:   out,
		Deleted: changes.deletedFiles,
	}, nil
}

// DiffImpact maps git changes (staged, unstaged, untracked, and deleted Go files)
// to modified Go declarations and produces a compressed cross-codebase impact brief.
func DiffImpact(ws *loader.Workspace, baseRef string, opts Options) (string, error) {
	if strings.HasPrefix(strings.TrimSpace(baseRef), "-") {
		return "", fmt.Errorf("invalid base ref %q: must not start with '-'", baseRef)
	}

	changes, err := collectGitChanges(ws.ModuleDir, strings.TrimSpace(baseRef))
	if err != nil {
		return "", err
	}

	bw := budget.New(opts.MaxBytes)
	totalFiles := len(changes.changedLines) + len(changes.untrackedFiles) + len(changes.deletedFiles)
	if totalFiles == 0 {
		bw.Line("DIFF_IMPACT: no Go changes detected")
		return bw.String(), nil
	}

	// Treat untracked files as wholly changed so their declarations are included in impact analysis.
	mergedLines := make(map[string][]lineSpan, len(changes.changedLines)+len(changes.untrackedFiles))
	for f, sp := range changes.changedLines {
		mergedLines[f] = sp
	}
	for _, f := range changes.untrackedFiles {
		mergedLines[f] = append(mergedLines[f], lineSpan{start: 1, end: 1 << 30})
	}

	changedObjs := mapChangedDeclarations(ws, mergedLines)
	sort.Slice(changedObjs, func(i, j int) bool {
		return qualifyObj(ws, changedObjs[i]) < qualifyObj(ws, changedObjs[j])
	})

	allAffectedPkgs := make(map[string]bool)
	allAffectedTests := make(map[string]bool)

	type symSummary struct {
		rep      *Report
		external []string
	}
	// Build workspace reference & reverse-call index ONCE for all changed symbols.
	idx := buildWorkspaceIndex(ws)
	summaries := make([]symSummary, 0, len(changedObjs))
	for _, obj := range changedObjs {
		rep := analyzeObjectWithIndex(ws, obj, opts, idx)
		for _, p := range rep.AffectedPkgs {
			allAffectedPkgs[normalizeTestPkg(p)] = true
		}
		for _, t := range rep.AffectedTests {
			allAffectedTests[t] = true
		}
		var external []string
		for _, r := range rep.Refs {
			if isChangedLine(mergedLines, r.File, r.Line) {
				continue
			}
			external = append(external, fmt.Sprintf("%s:%d[%s]", r.File, r.Line, r.Kind))
		}
		summaries = append(summaries, symSummary{rep: rep, external: external})
	}

	bw.Linef("DIFF_IMPACT base=%s modified=%d untracked=%d deleted=%d symbols=%d",
		displayBase(baseRef), len(changes.changedLines), len(changes.untrackedFiles), len(changes.deletedFiles), len(changedObjs))

	// Emit verification packages & tests in compact wrapped lines so a single long line never trips budget truncation.
	if len(allAffectedPkgs) > 0 {
		pkgs := make([]string, 0, len(allAffectedPkgs))
		for p := range allAffectedPkgs {
			pkgs = append(pkgs, p)
		}
		sort.Strings(pkgs)
		emitWrappedList(bw, "VERIFY_PKGS", pkgs, 4)
	}
	if len(allAffectedTests) > 0 {
		tests := make([]string, 0, len(allAffectedTests))
		for t := range allAffectedTests {
			tests = append(tests, t)
		}
		sort.Strings(tests)
		emitWrappedList(bw, "VERIFY_TESTS", tests, 4)
	}
	if len(changes.deletedFiles) > 0 {
		emitWrappedList(bw, "DELETED_FILES", changes.deletedFiles, 4)
	}
	if len(changes.untrackedFiles) > 0 {
		emitWrappedList(bw, "UNTRACKED_FILES", changes.untrackedFiles, 6)
	}

	for idx, s := range summaries {
		if !bw.Linef("  SYM %s [%s] @ %s -> ext_refs=%d ifaces=%d",
			s.rep.TargetName, s.rep.TargetKind, s.rep.TargetPos, len(s.external), len(s.rep.RelatedIfaces)) {
			bw.Skip(len(summaries) - idx - 1)
			return bw.String(), nil
		}
		for _, rel := range s.rep.RelatedIfaces {
			if !bw.Line("    " + rel) {
				return bw.String(), nil
			}
		}
		if len(s.external) > 0 {
			const maxShow = 12
			shown := s.external
			extra := 0
			if len(shown) > maxShow {
				extra = len(shown) - maxShow
				shown = shown[:maxShow]
			}
			line := "    impact: " + strings.Join(shown, ", ")
			if extra > 0 {
				line += fmt.Sprintf(" (+%d more)", extra)
			}
			if !bw.Line(line) {
				return bw.String(), nil
			}
		}
	}

	return bw.String(), nil
}

func collectGitChanges(modDir, baseRef string) (gitChangeSet, error) {
	cs := gitChangeSet{
		changedLines:   make(map[string][]lineSpan),
		untrackedFiles: nil,
		deletedFiles:   nil,
	}

	absModDir, err := filepath.Abs(modDir)
	if err != nil {
		return cs, fmt.Errorf("abs modDir: %w", err)
	}
	gitRoot, err := resolveGitRoot(absModDir)
	if err != nil {
		return cs, err
	}

	runDiff := func(extraArgs ...string) error {
		// Force standard a/ and b/ prefixes regardless of user's `diff.noprefix` git config.
		args := []string{"-c", "diff.noprefix=false", "diff", "--src-prefix=a/", "--dst-prefix=b/", "--unified=0", "--no-color"}
		args = append(args, extraArgs...)
		args = append(args, "--", ".")
		cmd := exec.Command("git", args...)
		cmd.Dir = absModDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("git diff %v: %w (%s)", extraArgs, err, strings.TrimSpace(string(out)))
		}
		parseUnifiedDiff(string(out), gitRoot, absModDir, &cs)
		return nil
	}

	if baseRef != "" {
		verify := exec.Command("git", "rev-parse", "--verify", "--quiet", baseRef+"^{commit}")
		verify.Dir = absModDir
		if out, err := verify.CombinedOutput(); err != nil {
			return cs, fmt.Errorf("invalid git ref %q: %s", baseRef, strings.TrimSpace(string(out)))
		}
		if err := runDiff(baseRef); err != nil {
			return cs, err
		}
	} else {
		hasHead := exec.Command("git", "rev-parse", "--verify", "--quiet", "HEAD")
		hasHead.Dir = absModDir
		if err := hasHead.Run(); err == nil {
			if err := runDiff("HEAD"); err != nil {
				return cs, err
			}
		} else {
			if err := runDiff("--cached"); err != nil {
				return cs, err
			}
			if err := runDiff(); err != nil {
				return cs, err
			}
		}
	}

	// Always include untracked `.go` files inside this module (both with and without `-base`).
	lsCmd := exec.Command("git", "ls-files", "--full-name", "--others", "--exclude-standard", "--", "*.go")
	lsCmd.Dir = absModDir
	if out, err := lsCmd.Output(); err == nil {
		seenUntracked := make(map[string]bool)
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if rel, ok := rebaseToModule(gitRoot, absModDir, line); ok && strings.HasSuffix(rel, ".go") && !seenUntracked[rel] {
				seenUntracked[rel] = true
				cs.untrackedFiles = append(cs.untrackedFiles, rel)
			}
		}
	}

	sort.Strings(cs.untrackedFiles)
	sort.Strings(cs.deletedFiles)
	return cs, nil
}

func resolveGitRoot(dir string) (string, error) {
	cmd := exec.Command("git", "rev-parse", "--show-toplevel")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git rev-parse --show-toplevel: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	root := strings.TrimSpace(string(out))
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return root, nil
	}
	return absRoot, nil
}

// rebaseToModule converts a git-root-relative path into a Go-module-relative forward-slash path.
// Returns false if the path lies outside absModDir (e.g. sibling module in a monorepo).
func rebaseToModule(gitRoot, absModDir, gitRelPath string) (string, bool) {
	full := filepath.Join(gitRoot, filepath.FromSlash(gitRelPath))
	rel, err := filepath.Rel(absModDir, full)
	if err != nil {
		return "", false
	}
	slash := filepath.ToSlash(rel)
	if slash == ".." || strings.HasPrefix(slash, "../") {
		return "", false
	}
	return slash, true
}

func parseUnifiedDiff(diffText, gitRoot, absModDir string, cs *gitChangeSet) {
	var curOldFile string
	var curNewFile string
	deletedSet := make(map[string]bool)
	for _, f := range cs.deletedFiles {
		deletedSet[f] = true
	}

	for _, line := range strings.Split(diffText, "\n") {
		if strings.HasPrefix(line, "--- a/") {
			rawOld := strings.TrimSpace(strings.TrimPrefix(line, "--- a/"))
			if rel, ok := rebaseToModule(gitRoot, absModDir, rawOld); ok {
				curOldFile = rel
			} else {
				curOldFile = ""
			}
			curNewFile = ""
			continue
		}
		if strings.HasPrefix(line, "+++ /dev/null") {
			if curOldFile != "" && strings.HasSuffix(curOldFile, ".go") && !deletedSet[curOldFile] {
				deletedSet[curOldFile] = true
				cs.deletedFiles = append(cs.deletedFiles, curOldFile)
			}
			curNewFile = ""
			continue
		}
		if strings.HasPrefix(line, "+++ b/") {
			rawNew := strings.TrimSpace(strings.TrimPrefix(line, "+++ b/"))
			if rel, ok := rebaseToModule(gitRoot, absModDir, rawNew); ok {
				curNewFile = rel
			} else {
				curNewFile = ""
			}
			continue
		}
		if curNewFile == "" || !strings.HasSuffix(curNewFile, ".go") {
			continue
		}
		m := hunkRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		start, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		count := 1
		if m[2] != "" {
			if c, err := strconv.Atoi(m[2]); err == nil {
				count = c
			}
		}
		if count == 0 {
			if start > 0 {
				cs.changedLines[curNewFile] = append(cs.changedLines[curNewFile], lineSpan{start: start, end: start})
			}
			continue
		}
		end := start + count - 1
		cs.changedLines[curNewFile] = append(cs.changedLines[curNewFile], lineSpan{start: start, end: end})
	}
}

func mapChangedDeclarations(ws *loader.Workspace, changed map[string][]lineSpan) []types.Object {
	seen := make(map[types.Object]bool)
	var objs []types.Object

	for _, pkg := range ws.EffectivePackages() {
		if pkg.TypesInfo == nil {
			continue
		}
		for i, file := range pkg.Syntax {
			if i >= len(pkg.CompiledGoFiles) {
				continue
			}
			rel := ws.RelPath(pkg.CompiledGoFiles[i])
			spans := changed[rel]
			if len(spans) == 0 {
				continue
			}

			for _, decl := range file.Decls {
				dStart := ws.Fset.Position(decl.Pos()).Line
				dEnd := ws.Fset.Position(decl.End()).Line
				if !overlapsAny(spans, dStart, dEnd) {
					continue
				}
				switch d := decl.(type) {
				case *ast.FuncDecl:
					if obj := pkg.TypesInfo.Defs[d.Name]; obj != nil && !seen[obj] {
						seen[obj] = true
						objs = append(objs, obj)
					}
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						sStart := ws.Fset.Position(spec.Pos()).Line
						sEnd := ws.Fset.Position(spec.End()).Line
						if !overlapsAny(spans, sStart, sEnd) {
							continue
						}
						switch s := spec.(type) {
						case *ast.TypeSpec:
							if obj := pkg.TypesInfo.Defs[s.Name]; obj != nil && !seen[obj] {
								seen[obj] = true
								objs = append(objs, obj)
							}
						case *ast.ValueSpec:
							for _, n := range s.Names {
								if obj := pkg.TypesInfo.Defs[n]; obj != nil && !seen[obj] {
									seen[obj] = true
									objs = append(objs, obj)
								}
							}
						}
					}
				}
			}
		}
	}
	return objs
}

func overlapsAny(spans []lineSpan, start, end int) bool {
	for _, s := range spans {
		if s.start <= end && start <= s.end {
			return true
		}
	}
	return false
}

func isChangedLine(changed map[string][]lineSpan, file string, line int) bool {
	return overlapsAny(changed[file], line, line)
}

func displayBase(baseRef string) string {
	if baseRef == "" {
		return "working-tree+staged+untracked"
	}
	return baseRef
}

func emitWrappedList(bw *budget.Writer, label string, items []string, perLine int) {
	if len(items) == 0 {
		return
	}
	if !bw.Linef("%s (%d):", label, len(items)) {
		return
	}
	for i := 0; i < len(items); i += perLine {
		end := i + perLine
		if end > len(items) {
			end = len(items)
		}
		if !bw.Line("  " + strings.Join(items[i:end], ", ")) {
			bw.Skip((len(items) - end + perLine - 1) / perLine)
			return
		}
	}
}
