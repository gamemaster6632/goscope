package guard

import (
	"github.com/local/goscope/internal/config"
	"github.com/local/goscope/internal/kernel"
	"github.com/local/goscope/internal/loader"
)

// checkKernel runs the closed allow-list judgement over configured logic and pure packages.
// Its findings are mandatory: they cannot be disabled, suppressed per line, or filtered away by
// changed-file scoping, because a callee edit can invalidate an untouched caller.
func checkKernel(ws *loader.Workspace, cfg config.Config, add func(Finding)) {
	for _, msg := range cfg.Validate() {
		add(Finding{Rule: RuleConfigError, File: config.FileName, Line: 0, Message: msg})
	}
	if !kernel.Configured(cfg) {
		return
	}
	full, err := kernel.Complete(ws)
	if err != nil {
		add(Finding{Rule: RuleCompileError, File: "<kernel>", Line: 0, Message: "cannot load the module for kernel analysis: " + err.Error()})
		return
	}
	m := kernel.NewModule(full, cfg)
	for _, msg := range m.ScopeErrors() {
		add(Finding{Rule: RuleConfigError, File: config.FileName, Line: 0, Message: msg})
	}

	// Report only what the caller asked about, even when analysis needed the whole module.
	requested := make(map[string]bool)
	for _, pkg := range ws.EffectivePackages() {
		requested[m.Rel(pkg.PkgPath)] = true
		for _, f := range pkg.CompiledGoFiles {
			requested[ws.RelPath(f)] = true
		}
		for _, f := range append(append([]string(nil), pkg.IgnoredFiles...), pkg.OtherFiles...) {
			requested[ws.RelPath(f)] = true
		}
	}
	for _, d := range m.Check() {
		if requested[d.File] {
			add(Finding{Rule: RuleID(d.Rule), File: d.File, Line: d.Line, Message: d.Msg})
		}
	}
}
