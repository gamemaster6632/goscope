package guard

import (
	"fmt"
	"go/types"
	"sort"
	"strings"

	"github.com/local/goscope/internal/budget"
	"github.com/local/goscope/internal/config"
	"github.com/local/goscope/internal/kernel"
	"github.com/local/goscope/internal/loader"
)

// RuleID names a Modded-Go consistency or anti-reward-hack rule.
type RuleID string

const (
	RuleCompileError       RuleID = "compile-error"
	RuleConfigError        RuleID = "config-error"
	RuleStructMissingField RuleID = "struct-missing-field"
	RuleErrIgnored         RuleID = "err-ignored"
	RuleTypedNilIface      RuleID = "typed-nil-iface"
	RuleSwitchExhaustive   RuleID = "switch-exhaustive"
	RuleEmptyTest          RuleID = "empty-test"
	RuleNoInitFunc         RuleID = "no-init-func"
	RuleNoMutableGlobal    RuleID = "no-mutable-global"
	RuleUncheckedGoroutine RuleID = "unchecked-goroutine"
	RuleParamMutation      RuleID = "param-mutation"
	RuleDepBoundary        RuleID = "dep-boundary"
	RuleLogicKernel        RuleID = kernel.RuleKernel
	RuleLogicFGCBV         RuleID = kernel.RuleFGCBV
	RuleLogicEffectRow     RuleID = kernel.RuleEffectRow
	RulePureLeaf           RuleID = kernel.RulePure
)

// Finding is a single deduplicated violation.
type Finding struct {
	Rule    RuleID
	File    string
	Line    int
	Message string
}

// Options configures which checks run and how output is budgeted.
//goscope:partial
type Options struct {
	MaxBytes      int
	DisabledRules map[RuleID]bool
	OnlyFiles     map[string]bool
	FilterFiles   bool
	Config        *config.Config
}

// Result summarizes a full guard pass.
type Result struct {
	Findings      []Finding
	CheckedPkgs   int
	CheckedFiles  int
	Suppressed    int
	DisabledRules []RuleID
}

type checkerCtx struct {
	add      func(Finding)
	suppress func()
}

// Run executes compiler diagnostics plus all enabled Modded-Go consistency checks.
func Run(ws *loader.Workspace, opts Options) Result {
	pkgs := ws.EffectivePackages()
	var findings []Finding
	seen := make(map[string]bool)
	fileSet := make(map[string]bool)
	suppressed := 0

	var cfg config.Config
	var cfgErr error
	if opts.Config != nil {
		cfg = *opts.Config
	} else {
		cfg, cfgErr = config.Load(ws.ModuleDir)
	}

	knownRules := make(map[RuleID]bool)
	for _, r := range allRulesOrdered() {
		knownRules[r] = true
	}

	disabled := make(map[RuleID]bool)
	var configErrors []string
	if cfgErr != nil {
		configErrors = append(configErrors, cfgErr.Error())
	}

	recordDisable := func(r RuleID, source string) {
		if !knownRules[r] {
			configErrors = append(configErrors, fmt.Sprintf("unknown rule %q in %s", r, source))
			return
		}
		if isMandatoryRule(r) {
			configErrors = append(configErrors, fmt.Sprintf("mandatory rule %q cannot be disabled (%s)", r, source))
			return
		}
		disabled[r] = true
	}

	for _, r := range cfg.Disable {
		recordDisable(RuleID(strings.TrimSpace(r)), config.FileName)
	}
	for r, v := range opts.DisabledRules {
		if v {
			recordDisable(r, "disable flag")
		}
	}

	filterFiles := opts.FilterFiles || len(opts.OnlyFiles) > 0
	add := func(f Finding) {
		if filterFiles && !isMandatoryRule(f.Rule) && !opts.OnlyFiles[f.File] {
			return
		}
		if !isMandatoryRule(f.Rule) && disabled[f.Rule] {
			return
		}
		key := fmt.Sprintf("%s|%s|%d|%s", f.Rule, f.File, f.Line, f.Message)
		if seen[key] {
			return
		}
		seen[key] = true
		findings = append(findings, f)
	}

	for _, msg := range configErrors {
		add(Finding{
			Rule:    RuleConfigError,
			File:    config.FileName,
			Line:    0,
			Message: msg,
		})
	}

	ctx := checkerCtx{
		add: add,
		suppress: func() {
			suppressed++
		},
	}

	// Precompute module enum constants and sealed interface implementors once.
	idx := buildModuleIndex(pkgs)

	for _, pkg := range pkgs {
		// 1. Compiler & type-checker errors from go/packages (mandatory).
		for _, pe := range pkg.Errors {
			file, line, msg := parsePackageError(ws, pe.Pos, pe.Msg)
			add(Finding{
				Rule:    RuleCompileError,
				File:    file,
				Line:    line,
				Message: msg,
			})
		}

		if pkg.TypesInfo == nil {
			continue
		}
		var tables map[types.Object]bool
		relPkg := "."
		if pkg.PkgPath != ws.ModPath {
			relPkg = strings.TrimPrefix(pkg.PkgPath, ws.ModPath+"/")
		}
		for _, entry := range cfg.PurePackages {
			if config.Covers(entry, relPkg) {
				tables = kernel.ReadOnlyTables(pkg)
				break
			}
		}
		for i, file := range pkg.Syntax {
			if i >= len(pkg.CompiledGoFiles) {
				continue
			}
			absFile := pkg.CompiledGoFiles[i]
			relFile := ws.RelPath(absFile)
			fileSet[relFile] = true
			if isGeneratedFile(file) {
				continue
			}

			comments := buildLineComments(ws.Fset, file)
			checkStructLiterals(ws, pkg, file, relFile, comments, idx, ctx)
			checkIgnoredErrors(ws, pkg, file, relFile, comments, ctx)
			checkTypedNilInterfaces(ws, pkg, file, relFile, comments, ctx)
			checkExhaustiveSwitches(ws, pkg, file, relFile, comments, idx, ctx)
			checkNoInitFunc(ws, file, relFile, comments, ctx)
			checkNoMutableGlobals(ws, pkg, file, relFile, comments, tables, ctx)
			checkUncheckedGoroutines(ws, pkg, file, relFile, comments, ctx)
			checkParamMutation(ws, pkg, file, relFile, comments, ctx)
			checkDepBoundaries(ws, pkg, file, relFile, comments, cfg, ctx)
			if strings.HasSuffix(relFile, "_test.go") {
				checkEmptyTests(ws, pkg, file, relFile, comments, ctx)
			}
		}
	}

	if cfgErr == nil {
		checkKernel(ws, cfg, add)
	}

	// Never allow an empty-scope selection (0 Go files checked) to produce PASS.
	if len(fileSet) == 0 && len(findings) == 0 {
		add(Finding{
			Rule:    RuleCompileError,
			File:    "<scope>",
			Line:    0,
			Message: "no Go source files were analyzed for the requested patterns",
		})
	}

	sort.Slice(findings, func(i, j int) bool {
		if findings[i].Rule != findings[j].Rule {
			return rulePriority(findings[i].Rule) < rulePriority(findings[j].Rule)
		}
		if findings[i].File != findings[j].File {
			return findings[i].File < findings[j].File
		}
		if findings[i].Line != findings[j].Line {
			return findings[i].Line < findings[j].Line
		}
		return findings[i].Message < findings[j].Message
	})

	disabledList := make([]RuleID, 0, len(disabled))
	for r := range disabled {
		disabledList = append(disabledList, r)
	}
	sort.Slice(disabledList, func(i, j int) bool { return disabledList[i] < disabledList[j] })

	return Result{
		Findings:      findings,
		CheckedPkgs:   len(pkgs),
		CheckedFiles:  len(fileSet),
		Suppressed:    suppressed,
		DisabledRules: disabledList,
	}
}

// Format renders compressed, deduplicated findings within the byte budget.
func Format(res Result, maxBytes int) string {
	bw := budget.New(maxBytes)

	meta := fmt.Sprintf("pkgs=%d files=%d suppressed=%d", res.CheckedPkgs, res.CheckedFiles, res.Suppressed)
	if len(res.DisabledRules) > 0 {
		ds := make([]string, 0, len(res.DisabledRules))
		for _, r := range res.DisabledRules {
			ds = append(ds, string(r))
		}
		meta += fmt.Sprintf(" disabled=[%s]", strings.Join(ds, ","))
	}

	if len(res.Findings) == 0 {
		bw.Linef("PASS %s issues=0", meta)
		return bw.String()
	}

	counts := make(map[RuleID]int)
	fileSet := make(map[string]bool)
	for _, f := range res.Findings {
		counts[f.Rule]++
		fileSet[f.File] = true
	}

	var summaryParts []string
	for _, r := range allRulesOrdered() {
		if c := counts[r]; c > 0 {
			summaryParts = append(summaryParts, fmt.Sprintf("%s=%d", r, c))
		}
	}
	bw.Linef("FAIL issues=%d files=%d (%s) [%s]", len(res.Findings), len(fileSet), strings.Join(summaryParts, " "), meta)

	for idx, f := range res.Findings {
		loc := f.File
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", f.File, f.Line)
		}
		if !bw.Linef("%s [%s] %s", loc, f.Rule, f.Message) {
			bw.Skip(len(res.Findings) - idx - 1)
			break
		}
	}
	return bw.String()
}

// Kernel rules are opted into per package in .goscope.json; once opted in they cannot be waived.
func isMandatoryRule(r RuleID) bool {
	switch r {
	case RuleCompileError, RuleConfigError, RuleLogicKernel, RuleLogicFGCBV, RuleLogicEffectRow, RulePureLeaf:
		return true
	case RuleStructMissingField, RuleErrIgnored, RuleTypedNilIface, RuleSwitchExhaustive, RuleEmptyTest,
		RuleNoInitFunc, RuleNoMutableGlobal, RuleUncheckedGoroutine, RuleParamMutation, RuleDepBoundary:
		return false
	}
	return false
}

func rulePriority(r RuleID) int {
	switch r {
	case RuleConfigError:
		return 1
	case RuleCompileError:
		return 2
	case RuleDepBoundary:
		return 3
	case RuleTypedNilIface:
		return 4
	case RuleSwitchExhaustive:
		return 5
	case RuleStructMissingField:
		return 6
	case RuleErrIgnored:
		return 7
	case RuleUncheckedGoroutine:
		return 8
	case RuleParamMutation:
		return 9
	case RuleNoInitFunc:
		return 10
	case RuleNoMutableGlobal:
		return 11
	case RuleEmptyTest:
		return 12
	case RuleLogicKernel:
		return 13
	case RuleLogicFGCBV:
		return 14
	case RuleLogicEffectRow:
		return 15
	case RulePureLeaf:
		return 16
	default:
		return 99
	}
}

func allRulesOrdered() []RuleID {
	return []RuleID{
		RuleConfigError,
		RuleCompileError,
		RuleDepBoundary,
		RuleLogicKernel,
		RuleLogicFGCBV,
		RuleLogicEffectRow,
		RulePureLeaf,
		RuleTypedNilIface,
		RuleSwitchExhaustive,
		RuleStructMissingField,
		RuleErrIgnored,
		RuleUncheckedGoroutine,
		RuleParamMutation,
		RuleNoInitFunc,
		RuleNoMutableGlobal,
		RuleEmptyTest,
	}
}

func parsePackageError(ws *loader.Workspace, posStr, msg string) (string, int, string) {
	if posStr == "" {
		return "<build>", 0, msg
	}
	parts := strings.Split(posStr, ":")
	file := posStr
	line := 0
	if len(parts) >= 3 {
		var l int
		if _, err := fmt.Sscanf(parts[len(parts)-2], "%d", &l); err == nil {
			line = l
			file = strings.Join(parts[:len(parts)-2], ":")
		} else if _, err := fmt.Sscanf(parts[len(parts)-1], "%d", &l); err == nil {
			line = l
			file = strings.Join(parts[:len(parts)-1], ":")
		}
	} else if len(parts) == 2 {
		var l int
		if _, err := fmt.Sscanf(parts[1], "%d", &l); err == nil {
			line = l
			file = parts[0]
		}
	}
	return ws.RelPath(file), line, msg
}
