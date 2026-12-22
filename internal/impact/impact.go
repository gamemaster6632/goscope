package impact

import (
	"fmt"
	"go/ast"
	"go/types"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/local/goscope/internal/budget"
	"github.com/local/goscope/internal/loader"
	"golang.org/x/tools/go/ast/astutil"
	"golang.org/x/tools/go/packages"
)

// Options tunes impact analysis depth and output compression.
//goscope:partial
type Options struct {
	MaxBytes         int
	MaxDepth         int
	MaxSlicesPerKind int
	SnippetRadius    int
}

// UsageKind classifies how a reference uses the target symbol.
type UsageKind string

const (
	UsageCall       UsageKind = "call"
	UsageStructLit  UsageKind = "struct-lit"
	UsageFieldWrite UsageKind = "field-write"
	UsageFieldRead  UsageKind = "field-read"
	UsageTypeSwitch UsageKind = "type-switch"
	UsageSignature  UsageKind = "api-sig"
	UsageRef        UsageKind = "ref"
)

// RefSite is one semantically classified reference to a target symbol.
type RefSite struct {
	File          string
	AbsFile       string
	Line          int
	PkgPath       string
	EnclosingFunc string
	EnclosingObj  types.Object
	IsTest        bool
	Kind          UsageKind
	LineText      string
}

// Report holds the structured impact analysis of one target symbol.
type Report struct {
	TargetName    string
	TargetKind    string
	TargetPos     string
	TargetSig     string
	TargetObj     types.Object
	RelatedIfaces []string
	Refs          []RefSite
	CallerChains  []string
	AffectedPkgs  []string
	AffectedTests []string
}

// Analyze resolves target ("file.go:line", "Symbol", "Type.Method", or "pkg.Symbol")
// and returns a semantically classified impact report.
func Analyze(ws *loader.Workspace, target string, opts Options) (*Report, error) {
	if opts.MaxDepth <= 0 {
		opts.MaxDepth = 2
	}
	if opts.MaxSlicesPerKind <= 0 {
		opts.MaxSlicesPerKind = 2
	}
	if opts.SnippetRadius <= 0 {
		opts.SnippetRadius = 1
	}

	obj, err := ResolveTarget(ws, target)
	if err != nil {
		return nil, err
	}
	return AnalyzeObject(ws, obj, opts), nil
}

// ResolveTarget resolves "file.go:line", "Symbol", "Type.Method", or "pkg.Symbol"
// to its type-checked types.Object.
func ResolveTarget(ws *loader.Workspace, target string) (types.Object, error) {
	return resolveTarget(ws, target)
}

// AnalyzeObject computes the impact report for a resolved types.Object.
func AnalyzeObject(ws *loader.Workspace, obj types.Object, opts Options) *Report {
	return analyzeObjectWithIndex(ws, obj, opts, nil)
}

// workspaceIndex caches reference and reverse-call maps keyed by canonical symbol ID
// so cross-package callers still match when the target package has white-box `_test.go` files
// (where go/packages constructs distinct types.Object pointers for base vs `[pkg.test]` variants).
type workspaceIndex struct {
	pkgs     []*packages.Package
	usesByOp map[string][]refHit
	revCalls map[string][]callerEdge
}

type refHit struct {
	pkg   *packages.Package
	ident *ast.Ident
}

func canonicalObjKey(ws *loader.Workspace, obj types.Object) string {
	if obj == nil {
		return ""
	}
	if obj.Pkg() != nil {
		normPkg := normalizeTestPkg(obj.Pkg().Path())
		switch o := obj.(type) {
		case *types.Func:
			if sig, ok := o.Type().(*types.Signature); ok && sig.Recv() != nil {
				return fmt.Sprintf("%s.(%s).%s", normPkg, recvTypeName(sig.Recv().Type()), o.Name())
			}
			if o.Parent() == o.Pkg().Scope() {
				return fmt.Sprintf("%s.func:%s", normPkg, o.Name())
			}
		case *types.TypeName:
			if o.Parent() == o.Pkg().Scope() {
				return fmt.Sprintf("%s.type:%s", normPkg, o.Name())
			}
		case *types.Const:
			if o.Parent() == o.Pkg().Scope() {
				return fmt.Sprintf("%s.const:%s", normPkg, o.Name())
			}
		case *types.Var:
			if o.IsField() {
				if owner := findFieldOwnerInPkg(o.Pkg(), o); owner != "" {
					return fmt.Sprintf("%s.field:%s.%s", normPkg, owner, o.Name())
				}
			} else if o.Parent() == o.Pkg().Scope() {
				return fmt.Sprintf("%s.var:%s", normPkg, o.Name())
			}
		}
	}
	p := ws.Fset.Position(obj.Pos())
	if p.IsValid() {
		return fmt.Sprintf("pos:%s:%d:%d:%s", filepath.ToSlash(filepath.Clean(p.Filename)), p.Line, p.Column, obj.Name())
	}
	return fmt.Sprintf("ptr:%p", obj)
}

func findFieldOwnerInPkg(pkg *types.Package, field *types.Var) string {
	if pkg == nil {
		return ""
	}
	scope := pkg.Scope()
	for _, name := range scope.Names() {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok {
			continue
		}
		st, ok := tn.Type().Underlying().(*types.Struct)
		if !ok {
			continue
		}
		for i := range st.NumFields() {
			if st.Field(i) == field {
				return tn.Name()
			}
		}
	}
	return ""
}

func buildWorkspaceIndex(ws *loader.Workspace) *workspaceIndex {
	pkgs := ws.EffectivePackages()
	uses := make(map[string][]refHit)
	rev := make(map[string][]callerEdge)
	seenEdge := make(map[string]bool)

	for _, pkg := range pkgs {
		if pkg.TypesInfo == nil {
			continue
		}
		for ident, used := range pkg.TypesInfo.Uses {
			if used == nil {
				continue
			}
			usedKey := canonicalObjKey(ws, used)
			uses[usedKey] = append(uses[usedKey], refHit{pkg: pkg, ident: ident})

			if _, isFunc := used.(*types.Func); !isFunc {
				continue
			}
			pos := ws.Fset.Position(ident.Pos())
			if !pos.IsValid() {
				continue
			}
			file := findASTFile(ws, pkg, pos.Filename)
			_, callerName, callerObj := classifyReference(pkg, file, ident)
			if callerObj == nil || callerName == "" {
				continue
			}
			callerKey := canonicalObjKey(ws, callerObj)
			if callerKey == usedKey {
				continue
			}
			rel := ws.RelPath(pos.Filename)
			ek := fmt.Sprintf("%s|%s|%s:%d", callerKey, usedKey, rel, pos.Line)
			if seenEdge[ek] {
				continue
			}
			seenEdge[ek] = true
			rev[usedKey] = append(rev[usedKey], callerEdge{
				callerKey:  callerKey,
				callerObj:  callerObj,
				callerName: callerName,
				calleeObj:  used,
				pkgPath:    normalizeTestPkg(pkg.PkgPath),
				relFile:    rel,
				line:       pos.Line,
				isTest:     strings.HasSuffix(pos.Filename, "_test.go"),
			})
		}
	}

	return &workspaceIndex{
		pkgs:     pkgs,
		usesByOp: uses,
		revCalls: rev,
	}
}

func normalizeTestPkg(pkgPath string) string {
	return strings.TrimSuffix(pkgPath, "_test")
}

func analyzeObjectWithIndex(ws *loader.Workspace, obj types.Object, opts Options, idx *workspaceIndex) *Report {
	if opts.MaxDepth <= 0 {
		opts.MaxDepth = 2
	}
	if idx == nil {
		idx = buildWorkspaceIndex(ws)
	}
	pkgs := idx.pkgs

	rep := &Report{
		TargetName:    qualifyObj(ws, obj),
		TargetKind:    objectKind(obj),
		TargetPos:     ws.PosString(obj.Pos()),
		TargetSig:     compactType(obj),
		TargetObj:     obj,
		RelatedIfaces: findInterfaceRelations(ws, pkgs, obj),
		Refs:          nil,
		CallerChains:  nil,
		AffectedPkgs:  nil,
		AffectedTests: nil,
	}

	// Build a set of equivalent canonical keys (e.g., concrete method + matching interface methods).
	targetObjSet := collectEquivalentObjects(pkgs, obj)
	targetKeys := make(map[string]bool, len(targetObjSet))
	for to := range targetObjSet {
		targetKeys[canonicalObjKey(ws, to)] = true
	}
	rootKey := canonicalObjKey(ws, obj)

	seenLoc := make(map[string]bool)
	pkgSet := make(map[string]bool)
	testSet := make(map[string]bool)
	directCallerKeys := make(map[string]bool)

	for tk := range targetKeys {
		for _, hit := range idx.usesByOp[tk] {
			pkg := hit.pkg
			ident := hit.ident
			pos := ws.Fset.Position(ident.Pos())
			if !pos.IsValid() {
				continue
			}
			locKey := fmt.Sprintf("%s:%d:%d", filepath.Clean(pos.Filename), pos.Line, pos.Column)
			if seenLoc[locKey] {
				continue
			}
			seenLoc[locKey] = true

			file := findASTFile(ws, pkg, pos.Filename)
			kind, encName, encObj := classifyReference(pkg, file, ident)
			isTest := strings.HasSuffix(pos.Filename, "_test.go")

			rel := ws.RelPath(pos.Filename)
			normPkg := normalizeTestPkg(pkg.PkgPath)
			rep.Refs = append(rep.Refs, RefSite{
				File:          rel,
				AbsFile:       pos.Filename,
				Line:          pos.Line,
				PkgPath:       normPkg,
				EnclosingFunc: encName,
				EnclosingObj:  encObj,
				IsTest:        isTest,
				Kind:          kind,
				LineText:      ws.LineText(pos.Filename, pos.Line),
			})
			pkgSet[normPkg] = true
			if isTest && encName != "" {
				testSet[fmt.Sprintf("%s (%s)", encName, rel)] = true
			}
			if encObj != nil {
				ek := canonicalObjKey(ws, encObj)
				if ek != rootKey {
					directCallerKeys[ek] = true
				}
			}
		}
	}

	sort.Slice(rep.Refs, func(i, j int) bool {
		if rep.Refs[i].File != rep.Refs[j].File {
			return rep.Refs[i].File < rep.Refs[j].File
		}
		return rep.Refs[i].Line < rep.Refs[j].Line
	})

	if opts.MaxDepth > 1 && len(directCallerKeys) > 0 {
		chains, transPkgs, transTests := computeTransitiveCallers(ws, idx.revCalls, directCallerKeys, opts.MaxDepth)
		rep.CallerChains = chains
		for _, p := range transPkgs {
			pkgSet[p] = true
		}
		for _, t := range transTests {
			testSet[t] = true
		}
	}

	for p := range pkgSet {
		rep.AffectedPkgs = append(rep.AffectedPkgs, p)
	}
	sort.Strings(rep.AffectedPkgs)

	for t := range testSet {
		rep.AffectedTests = append(rep.AffectedTests, t)
	}
	sort.Strings(rep.AffectedTests)

	return rep
}

// Format renders a compact, budgeted, clustered impact summary for AI consumption.
func Format(ws *loader.Workspace, rep *Report, opts Options) string {
	if opts.MaxDepth <= 0 {
		opts.MaxDepth = 2
	}
	if opts.MaxSlicesPerKind <= 0 {
		opts.MaxSlicesPerKind = 2
	}
	if opts.SnippetRadius <= 0 {
		opts.SnippetRadius = 1
	}
	bw := budget.New(opts.MaxBytes)

	fileSet := make(map[string]bool)
	for _, r := range rep.Refs {
		fileSet[r.File] = true
	}

	bw.Linef("TARGET %s [%s] @ %s", rep.TargetName, rep.TargetKind, rep.TargetPos)
	if rep.TargetSig != "" {
		bw.Linef("SIG    %s", rep.TargetSig)
	}
	bw.Linef("STATS  refs=%d files=%d pkgs=%d tests=%d", len(rep.Refs), len(fileSet), len(rep.AffectedPkgs), len(rep.AffectedTests))

	// Emit high-value actionable verification targets BEFORE slices so budget truncation never drops them.
	if len(rep.AffectedPkgs) > 0 {
		if !bw.Line("AFFECTED_PKGS: " + strings.Join(rep.AffectedPkgs, ", ")) {
			return bw.String()
		}
	}
	if len(rep.AffectedTests) > 0 {
		if !bw.Line("AFFECTED_TESTS: " + strings.Join(rep.AffectedTests, ", ")) {
			return bw.String()
		}
	}

	if len(rep.RelatedIfaces) > 0 {
		bw.Line("IFACES:")
		for _, rel := range rep.RelatedIfaces {
			if !bw.Line("  " + rel) {
				return bw.String()
			}
		}
	}

	// Group references by semantic usage kind in risk-priority order.
	order := []UsageKind{
		UsageSignature,
		UsageStructLit,
		UsageTypeSwitch,
		UsageFieldWrite,
		UsageCall,
		UsageFieldRead,
		UsageRef,
	}
	byKind := make(map[UsageKind][]RefSite)
	for _, r := range rep.Refs {
		byKind[r.Kind] = append(byKind[r.Kind], r)
	}

	for _, kind := range order {
		sites := byKind[kind]
		if len(sites) == 0 {
			continue
		}
		if !bw.Linef("USAGE[%s] (%d):", kind, len(sites)) {
			return bw.String()
		}
		// Compact location list first so AI always sees complete blast radius.
		locs := make([]string, 0, len(sites))
		for _, s := range sites {
			if s.EnclosingFunc != "" {
				locs = append(locs, fmt.Sprintf("%s:%d(%s)", s.File, s.Line, s.EnclosingFunc))
			} else {
				locs = append(locs, fmt.Sprintf("%s:%d", s.File, s.Line))
			}
		}
		// Pack multiple locations per line to minimize token overhead.
		const perLine = 4
		for i := 0; i < len(locs); i += perLine {
			end := i + perLine
			if end > len(locs) {
				end = len(locs)
			}
			if !bw.Line("  @ " + strings.Join(locs[i:end], ", ")) {
				return bw.String()
			}
		}

		// Show only representative minimal code slices (avoid repeating boilerplate).
		shown := 0
		seenPattern := make(map[string]bool)
		for _, s := range sites {
			if shown >= opts.MaxSlicesPerKind {
				break
			}
			norm := normalizePattern(s.LineText)
			if seenPattern[norm] && len(sites) > opts.MaxSlicesPerKind {
				continue
			}
			seenPattern[norm] = true
			shown++
			if !bw.Linef("  -- slice %s:%d (%s) --", s.File, s.Line, s.EnclosingFunc) {
				return bw.String()
			}
			for _, ln := range ws.Snippet(s.AbsFile, s.Line, opts.SnippetRadius) {
				if !bw.Line("  " + ln) {
					return bw.String()
				}
			}
		}
	}

	if len(rep.CallerChains) > 0 {
		if bw.Linef("CALLER_RIPPLE (depth=%d):", opts.MaxDepth) {
			for idx, c := range rep.CallerChains {
				if !bw.Line("  " + c) {
					bw.Skip(len(rep.CallerChains) - idx - 1)
					return bw.String()
				}
			}
		}
	}

	return bw.String()
}

func resolveTarget(ws *loader.Workspace, target string) (types.Object, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return nil, fmt.Errorf("empty target")
	}

	// Form 1: file.go:line:col or file.go:line
	if filePart, line, col, ok := parseFileLineCol(target); ok {
		return resolveByFileLineCol(ws, filePart, line, col)
	}

	// Form 2: symbol name ("Func", "Type.Method", "Type.Field", "pkg.Symbol", "pkg.Type.Method")
	return resolveByName(ws, target)
}

func parseFileLineCol(target string) (string, int, int, bool) {
	lastColon := strings.LastIndex(target, ":")
	if lastColon <= 0 {
		return "", 0, 0, false
	}
	lastNum, err := strconv.Atoi(target[lastColon+1:])
	if err != nil || lastNum <= 0 {
		return "", 0, 0, false
	}
	prefix := target[:lastColon]
	// Check for file:line:col
	if prevColon := strings.LastIndex(prefix, ":"); prevColon > 0 {
		if lineNum, err := strconv.Atoi(prefix[prevColon+1:]); err == nil && lineNum > 0 {
			filePart := prefix[:prevColon]
			if strings.HasSuffix(filePart, ".go") {
				return filePart, lineNum, lastNum, true
			}
		}
	}
	if strings.HasSuffix(prefix, ".go") {
		return prefix, lastNum, 0, true
	}
	return "", 0, 0, false
}

func resolveByFileLineCol(ws *loader.Workspace, filePart string, line, col int) (types.Object, error) {
	want := filepath.ToSlash(filepath.Clean(filePart))

	// Exact column match checks both Defs and Uses spanning `col`.
	if col > 0 {
		for _, pkg := range ws.EffectivePackages() {
			if pkg.TypesInfo == nil {
				continue
			}
			for ident, obj := range pkg.TypesInfo.Defs {
				if obj == nil {
					continue
				}
				p := ws.Fset.Position(ident.Pos())
				if p.IsValid() && p.Line == line && fileMatches(ws, p.Filename, want) && col >= p.Column && col <= p.Column+len(ident.Name) {
					return obj, nil
				}
			}
			for ident, obj := range pkg.TypesInfo.Uses {
				if obj == nil {
					continue
				}
				p := ws.Fset.Position(ident.Pos())
				if p.IsValid() && p.Line == line && fileMatches(ws, p.Filename, want) && col >= p.Column && col <= p.Column+len(ident.Name) {
					return obj, nil
				}
			}
		}
		return nil, fmt.Errorf("no Go symbol found at %s:%d:%d", filePart, line, col)
	}

	var topDefs []types.Object
	var localDefs []types.Object
	var uses []types.Object
	seen := make(map[types.Object]bool)

	for _, pkg := range ws.EffectivePackages() {
		if pkg.TypesInfo == nil {
			continue
		}
		for ident, obj := range pkg.TypesInfo.Defs {
			if obj == nil || seen[obj] {
				continue
			}
			pos := ws.Fset.Position(ident.Pos())
			if !pos.IsValid() || pos.Line != line || !fileMatches(ws, pos.Filename, want) {
				continue
			}
			seen[obj] = true
			if isTopLevelOrMember(obj) {
				topDefs = append(topDefs, obj)
			} else {
				localDefs = append(localDefs, obj)
			}
		}
		for ident, obj := range pkg.TypesInfo.Uses {
			if obj == nil || seen[obj] {
				continue
			}
			pos := ws.Fset.Position(ident.Pos())
			if !pos.IsValid() || pos.Line != line || !fileMatches(ws, pos.Filename, want) {
				continue
			}
			seen[obj] = true
			if isTopLevelOrMember(obj) {
				uses = append(uses, obj)
			}
		}
	}

	// Prefer a unique top-level/member definition on that line.
	if len(topDefs) == 1 {
		return topDefs[0], nil
	}
	if len(topDefs) > 1 {
		return nil, ambiguousErr(ws, fmt.Sprintf("%s:%d", filePart, line), topDefs)
	}
	// If no top-level def, check if there is a unique top-level symbol used on that line (e.g. `res := guard.Run(...)`).
	if len(uses) == 1 && len(localDefs) == 0 {
		return uses[0], nil
	}
	if len(localDefs) == 1 && len(uses) == 0 {
		return localDefs[0], nil
	}
	all := append(localDefs, uses...)
	if len(all) == 1 {
		return all[0], nil
	}
	if len(all) > 1 {
		return nil, ambiguousErr(ws, fmt.Sprintf("%s:%d (specify :column or pkg.Symbol)", filePart, line), all)
	}
	return nil, fmt.Errorf("no Go symbol found at %s:%d", filePart, line)
}

func ambiguousErr(ws *loader.Workspace, query string, objs []types.Object) error {
	var choices []string
	for _, o := range objs {
		p := ws.Fset.Position(o.Pos())
		choices = append(choices, fmt.Sprintf("%s (%s:%d:%d)", qualifyObj(ws, o), ws.RelPath(p.Filename), p.Line, p.Column))
	}
	sort.Strings(choices)
	return fmt.Errorf("ambiguous target %q; specify one of: %s", query, strings.Join(choices, ", "))
}

func resolveByName(ws *loader.Workspace, query string) (types.Object, error) {
	var exact []types.Object
	var suffix []types.Object

	seen := make(map[types.Object]bool)
	for _, pkg := range ws.EffectivePackages() {
		if pkg.TypesInfo == nil {
			continue
		}
		for _, obj := range pkg.TypesInfo.Defs {
			if obj == nil || seen[obj] {
				continue
			}
			if !isTopLevelOrMember(obj) {
				continue
			}
			seen[obj] = true

			names := candidateNames(ws, pkg, obj)
			for _, n := range names {
				if n == query {
					exact = append(exact, obj)
					break
				}
				if strings.HasSuffix(n, "."+query) || strings.HasSuffix(n, "/"+query) {
					suffix = append(suffix, obj)
					break
				}
			}
		}
	}

	if len(exact) == 1 {
		return exact[0], nil
	}
	if len(exact) > 1 {
		return nil, ambiguousErr(ws, query, exact)
	}
	if len(suffix) == 1 {
		return suffix[0], nil
	}
	if len(suffix) > 1 {
		return nil, ambiguousErr(ws, query, suffix)
	}
	return nil, fmt.Errorf("symbol %q not found in loaded packages", query)
}

func isTopLevelOrMember(obj types.Object) bool {
	if obj.Pkg() == nil {
		return false
	}
	switch o := obj.(type) {
	case *types.Func:
		return o.Parent() == o.Pkg().Scope() || o.Type().(*types.Signature).Recv() != nil
	case *types.TypeName:
		return o.Parent() == o.Pkg().Scope()
	case *types.Const:
		return o.Parent() == o.Pkg().Scope()
	case *types.Var:
		return o.IsField() || o.Parent() == o.Pkg().Scope()
	default:
		return false
	}
}

func candidateNames(ws *loader.Workspace, pkg *packages.Package, obj types.Object) []string {
	pkgShort := pkg.Name
	pkgRel := strings.TrimPrefix(pkg.PkgPath, ws.ModPath+"/")
	var base string

	switch o := obj.(type) {
	case *types.Func:
		sig := o.Type().(*types.Signature)
		if recv := sig.Recv(); recv != nil {
			base = recvTypeName(recv.Type()) + "." + o.Name()
		} else {
			base = o.Name()
		}
	case *types.Var:
		if o.IsField() {
			if owner := findFieldOwner(pkg, o); owner != "" {
				base = owner + "." + o.Name()
			} else {
				base = o.Name()
			}
		} else {
			base = o.Name()
		}
	default:
		base = obj.Name()
	}

	return []string{
		base,
		pkgShort + "." + base,
		pkgRel + "." + base,
		pkg.PkgPath + "." + base,
	}
}

func findFieldOwner(pkg *packages.Package, field *types.Var) string {
	if pkg.Types == nil {
		return ""
	}
	scope := pkg.Types.Scope()
	for _, name := range scope.Names() {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok {
			continue
		}
		st, ok := tn.Type().Underlying().(*types.Struct)
		if !ok {
			continue
		}
		for i := range st.NumFields() {
			if st.Field(i) == field {
				return tn.Name()
			}
		}
	}
	return ""
}

func collectEquivalentObjects(pkgs []*packages.Package, obj types.Object) map[types.Object]bool {
	set := map[types.Object]bool{obj: true}
	fn, ok := obj.(*types.Func)
	if !ok {
		return set
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return set
	}

	// If targeting an interface method, also include concrete implementations in the workspace
	// (and vice versa) so callers via interface dispatch are never missed.
	recvType := sig.Recv().Type()
	if iface, isIface := recvType.Underlying().(*types.Interface); isIface {
		for _, pkg := range pkgs {
			if pkg.Types == nil {
				continue
			}
			for _, name := range pkg.Types.Scope().Names() {
				tn, ok := pkg.Types.Scope().Lookup(name).(*types.TypeName)
				if !ok {
					continue
				}
				if _, isI := tn.Type().Underlying().(*types.Interface); isI {
					continue
				}
				for _, cand := range []types.Type{tn.Type(), types.NewPointer(tn.Type())} {
					if types.Implements(cand, iface) {
						if sel, _, _ := types.LookupFieldOrMethod(cand, true, fn.Pkg(), fn.Name()); sel != nil {
							set[sel] = true
						}
					}
				}
			}
		}
	} else {
		for _, pkg := range pkgs {
			if pkg.Types == nil {
				continue
			}
			for _, name := range pkg.Types.Scope().Names() {
				tn, ok := pkg.Types.Scope().Lookup(name).(*types.TypeName)
				if !ok {
					continue
				}
				iface, isI := tn.Type().Underlying().(*types.Interface)
				if !isI || iface.NumMethods() == 0 {
					continue
				}
				if types.Implements(recvType, iface) || types.Implements(types.NewPointer(recvType), iface) {
					if sel, _, _ := types.LookupFieldOrMethod(iface, false, fn.Pkg(), fn.Name()); sel != nil {
						set[sel] = true
					}
				}
			}
		}
	}
	return set
}

func findInterfaceRelations(ws *loader.Workspace, pkgs []*packages.Package, obj types.Object) []string {
	tn, ok := obj.(*types.TypeName)
	if !ok {
		return nil
	}
	var out []string
	seen := make(map[string]bool)

	if iface, isIface := tn.Type().Underlying().(*types.Interface); isIface {
		if iface.NumMethods() == 0 {
			return nil
		}
		for _, pkg := range pkgs {
			if pkg.Types == nil {
				continue
			}
			for _, name := range pkg.Types.Scope().Names() {
				candObj, ok := pkg.Types.Scope().Lookup(name).(*types.TypeName)
				if !ok || candObj == tn {
					continue
				}
				if _, isI := candObj.Type().Underlying().(*types.Interface); isI {
					continue
				}
				if types.Implements(candObj.Type(), iface) || types.Implements(types.NewPointer(candObj.Type()), iface) {
					entry := fmt.Sprintf("implemented-by %s (%s)", qualifyObj(ws, candObj), ws.PosString(candObj.Pos()))
					if !seen[entry] {
						seen[entry] = true
						out = append(out, entry)
					}
				}
			}
		}
	} else {
		for _, pkg := range pkgs {
			if pkg.Types == nil {
				continue
			}
			for _, name := range pkg.Types.Scope().Names() {
				candObj, ok := pkg.Types.Scope().Lookup(name).(*types.TypeName)
				if !ok || candObj == tn {
					continue
				}
				iface, isI := candObj.Type().Underlying().(*types.Interface)
				if !isI || iface.NumMethods() == 0 {
					continue
				}
				if types.Implements(tn.Type(), iface) || types.Implements(types.NewPointer(tn.Type()), iface) {
					entry := fmt.Sprintf("implements %s (%s)", qualifyObj(ws, candObj), ws.PosString(candObj.Pos()))
					if !seen[entry] {
						seen[entry] = true
						out = append(out, entry)
					}
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

func classifyReference(pkg *packages.Package, file *ast.File, ident *ast.Ident) (UsageKind, string, types.Object) {
	if file == nil {
		return UsageRef, "", nil
	}
	path, _ := astutil.PathEnclosingInterval(file, ident.Pos(), ident.End())
	encName := ""
	var encObj types.Object

	for _, n := range path {
		if fd, ok := n.(*ast.FuncDecl); ok {
			encName = funcDeclName(fd)
			if pkg.TypesInfo != nil {
				encObj = pkg.TypesInfo.Defs[fd.Name]
			}
			break
		}
	}

	kind := UsageRef
	for i, n := range path {
		switch node := n.(type) {
		case *ast.CompositeLit:
			if i > 0 && path[i-1] == node.Type {
				return UsageStructLit, encName, encObj
			}
		case *ast.CallExpr:
			if i > 0 && (path[i-1] == node.Fun || isSelectorOf(path[i-1], ident)) {
				if i <= 2 {
					return UsageCall, encName, encObj
				}
			}
		case *ast.TypeSwitchStmt, *ast.TypeAssertExpr:
			return UsageTypeSwitch, encName, encObj
		case *ast.AssignStmt:
			if isOnLHS(node, ident) {
				kind = UsageFieldWrite
			}
		case *ast.SelectorExpr:
			if node.Sel == ident && kind == UsageRef {
				kind = UsageFieldRead
			}
		case *ast.FieldList:
			// Used in a function signature or struct/interface definition.
			if encName == "" || isInsideFuncType(path, i) {
				return UsageSignature, encName, encObj
			}
		}
	}
	return kind, encName, encObj
}

type callerEdge struct {
	callerKey  string
	callerObj  types.Object
	callerName string
	calleeObj  types.Object
	pkgPath    string
	relFile    string
	line       int
	isTest     bool
}

func computeTransitiveCallers(ws *loader.Workspace, rev map[string][]callerEdge, direct map[string]bool, maxDepth int) ([]string, []string, []string) {
	if maxDepth < 2 {
		return nil, nil, nil
	}

	visited := make(map[string]bool)
	frontier := make([]string, 0, len(direct))
	for k := range direct {
		visited[k] = true
		frontier = append(frontier, k)
	}

	var chains []string
	seenChain := make(map[string]bool)
	pkgSet := make(map[string]bool)
	testSet := make(map[string]bool)

	for hop := 2; hop <= maxDepth && len(frontier) > 0; hop++ {
		var next []string
		for _, calleeKey := range frontier {
			for _, edge := range rev[calleeKey] {
				pkgSet[edge.pkgPath] = true
				if edge.isTest {
					testSet[fmt.Sprintf("%s (%s)", edge.callerName, edge.relFile)] = true
				}
				entry := fmt.Sprintf("[%d-hop] %s -> %s (%s:%d)", hop, qualifyObj(ws, edge.callerObj), qualifyObj(ws, edge.calleeObj), edge.relFile, edge.line)
				if !seenChain[entry] {
					seenChain[entry] = true
					chains = append(chains, entry)
				}
				if !visited[edge.callerKey] {
					visited[edge.callerKey] = true
					next = append(next, edge.callerKey)
				}
			}
		}
		frontier = next
	}

	sort.Strings(chains)
	outPkgs := make([]string, 0, len(pkgSet))
	for p := range pkgSet {
		outPkgs = append(outPkgs, p)
	}
	sort.Strings(outPkgs)

	outTests := make([]string, 0, len(testSet))
	for t := range testSet {
		outTests = append(outTests, t)
	}
	sort.Strings(outTests)

	return chains, outPkgs, outTests
}

func isSelectorOf(n ast.Node, ident *ast.Ident) bool {
	sel, ok := n.(*ast.SelectorExpr)
	return ok && sel.Sel == ident
}

func isOnLHS(assign *ast.AssignStmt, ident *ast.Ident) bool {
	for _, lhs := range assign.Lhs {
		if lhs.Pos() <= ident.Pos() && ident.End() <= lhs.End() {
			return true
		}
	}
	return false
}

func isInsideFuncType(path []ast.Node, fieldListIdx int) bool {
	for j := fieldListIdx + 1; j < len(path); j++ {
		switch path[j].(type) {
		case *ast.FuncType, *ast.StructType, *ast.InterfaceType:
			return true
		case *ast.BlockStmt:
			return false
		}
	}
	return false
}

func funcDeclName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	recv := fd.Recv.List[0].Type
	if star, ok := recv.(*ast.StarExpr); ok {
		recv = star.X
	}
	if idx, ok := recv.(*ast.IndexExpr); ok {
		recv = idx.X
	}
	if id, ok := recv.(*ast.Ident); ok {
		return id.Name + "." + fd.Name.Name
	}
	return fd.Name.Name
}

func findASTFile(ws *loader.Workspace, pkg *packages.Package, filename string) *ast.File {
	clean := filepath.Clean(filename)
	for i, cf := range pkg.CompiledGoFiles {
		if filepath.Clean(cf) == clean && i < len(pkg.Syntax) {
			return pkg.Syntax[i]
		}
	}
	for _, f := range pkg.Syntax {
		p := ws.Fset.Position(f.Pos())
		if filepath.Clean(p.Filename) == clean {
			return f
		}
	}
	return nil
}

func fileMatches(ws *loader.Workspace, absFile, wantSlash string) bool {
	rel := ws.RelPath(absFile)
	absSlash := filepath.ToSlash(filepath.Clean(absFile))
	return rel == wantSlash || absSlash == wantSlash || strings.HasSuffix(rel, "/"+wantSlash)
}

func recvTypeName(t types.Type) string {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	if n, ok := t.(*types.Named); ok {
		return n.Obj().Name()
	}
	return t.String()
}

func qualifyObj(ws *loader.Workspace, obj types.Object) string {
	pkgPrefix := ""
	if obj.Pkg() != nil {
		pkgPrefix = strings.TrimPrefix(obj.Pkg().Path(), ws.ModPath+"/") + "."
	}
	if fn, ok := obj.(*types.Func); ok {
		if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
			return pkgPrefix + recvTypeName(sig.Recv().Type()) + "." + fn.Name()
		}
	}
	return pkgPrefix + obj.Name()
}

func objectKind(obj types.Object) string {
	switch o := obj.(type) {
	case *types.Func:
		if sig, ok := o.Type().(*types.Signature); ok && sig.Recv() != nil {
			return "method"
		}
		return "func"
	case *types.TypeName:
		switch o.Type().Underlying().(type) {
		case *types.Struct:
			return "struct"
		case *types.Interface:
			return "interface"
		default:
			return "type"
		}
	case *types.Var:
		if o.IsField() {
			return "field"
		}
		return "var"
	case *types.Const:
		return "const"
	default:
		return "symbol"
	}
}

func compactType(obj types.Object) string {
	if obj.Type() == nil {
		return ""
	}
	return types.TypeString(obj.Type(), func(p *types.Package) string {
		if p == nil {
			return ""
		}
		return p.Name()
	})
}

func normalizePattern(line string) string {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return ""
	}
	if len(fields) > 4 {
		fields = fields[:4]
	}
	return strings.Join(fields, " ")
}
