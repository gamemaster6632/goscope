package view

import (
	"go/ast"
	"go/types"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/local/goscope/internal/config"
	"github.com/local/goscope/internal/kernel"
)

// This file follows calls between logic functions and holds what all explorations share.

type analyzer struct {
	m        *kernel.Module
	pairing  map[string][]string // undo label -> forward labels
	undoable map[string]bool     // forward labels that some undo names, and interfaces with an undo that names none
	external map[string]bool     // labels of operations that change the outside world
	contexts map[string]*funcCtx
	states   map[string]bool // enums that a transition directive speaks about
	named    *regexp.Regexp  // names of state types
	trouble  *regexp.Regexp  // names of states that report trouble
}

func newAnalyzer(m *kernel.Module) *analyzer {
	a := &analyzer{
		m: m, pairing: make(map[string][]string), undoable: make(map[string]bool), external: make(map[string]bool),
		contexts: make(map[string]*funcCtx), states: make(map[string]bool), named: regexp.MustCompile(stateNamePattern),
		trouble: regexp.MustCompile(troublePattern),
	}
	keys := make([]string, 0, len(m.Cfg.Ports))
	for k := range m.Cfg.Ports {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		spec, label := m.Cfg.Ports[k], shortLabel(k)
		switch {
		case spec.Kind == config.KindExternal:
			a.external[label] = true
		case spec.Kind != config.KindUndo:
		case spec.Compensates != "":
			a.pairing[label] = append(a.pairing[label], shortLabel(spec.Compensates))
			a.undoable[shortLabel(spec.Compensates)] = true
		default:
			a.undoable[interfaceOf(label)] = true
		}
	}
	for _, f := range m.Funcs(kernel.RoleLogic) {
		for _, label := range a.declaredUndos(f) {
			a.undoable[interfaceOf(label)] = true
		}
		resolved, _ := m.Transitions(f)
		for _, t := range resolved {
			a.states[t.Enum.Key] = true
		}
	}
	return a
}

func shortLabel(key string) string {
	_, iface, method, ok := config.SplitPortKey(key)
	if !ok {
		return key
	}
	return iface + "." + method
}

func interfaceOf(label string) string {
	if dot := strings.LastIndexByte(label, '.'); dot >= 0 {
		return label[:dot]
	}
	return label
}

// declaredUndos lists the operations that the function's directives call undos.
func (a *analyzer) declaredUndos(f *kernel.Func) []string {
	var out []string
	for _, arg := range kernel.Directives([]*ast.CommentGroup{f.Decl.Doc}, "undo") {
		for _, l := range kernel.List(arg) {
			out = append(out, a.m.ResolveLabel(f, l))
		}
	}
	return out
}

// reversible reports whether some undo may take back the operation.
func (a *analyzer) reversible(label string) bool {
	return a.undoable[label] || a.undoable[interfaceOf(label)]
}

// isState reports whether the enum holds the state of something, by its name or by a directive.
func (a *analyzer) isState(enum *kernel.Enum) bool {
	return a.states[enum.Key] || a.named.MatchString(enum.Named.Obj().Name()) && a.m.OutcomeOf(enum.Named) == nil
}

func (a *analyzer) context(f *kernel.Func) *funcCtx {
	x := a.contexts[f.Key]
	if x == nil {
		x = newFuncCtx(a.m, f)
		a.contexts[f.Key] = x
	}
	return x
}

// comeback is one way a callee returns: a path through it and what that path hands back.
type comeback struct {
	p      *pstate
	exit   kernel.Exit
	failed kernel.Truth
}

// invoke continues a path through a logic callee.
func (v *machine) invoke(site *opSite, sh shape, f *kernel.Func, entry *kernel.Path, lhs []ast.Expr, s *pstate, k cont) {
	w := v.a.newMachine(v.a.context(f))
	w.root, w.quiet, w.stack = v.root, v.quiet, append(slices.Clone(v.stack), f.Key)
	start := s.clone()
	start.path = entry
	start.env, start.terms = v.arguments(site, f, s)
	start.trail, start.trailC = nil, nil
	w.explore(start)
	v.truncated = v.truncated || w.truncated

	var after []func()
	for _, c := range merged(w.paths) {
		for _, fate := range sh.returns(c, s.path) {
			fresh := fate != "" && c.p.fault == nil // the callee itself refuses
			if fresh && v.quiet {
				continue
			}
			t := s.clone()
			t.committed, t.undone, t.visits = c.p.committed, c.p.undone, c.p.visits
			v.x.flow.Return(lhs, site.call, c.exit, t.path)
			switch {
			case fresh:
				var unknown []string
				if v.leavesUnknown(site, sh, fate) {
					unknown = []string{site.label}
				}
				t.fault = &fault{site: site.n, id: v.id(site), port: site.label, label: site.label, fate: fate, committed: t.committed, unknown: unknown, undoneAt: len(t.undone)}
				t.observed = false
			case c.p.fault != nil:
				t.fault = v.surface(site, s, c.p.fault)
				// A failure that the callee reports must be looked at again.
				t.observed = c.p.observed && (s.fault != nil || fate == "")
			}
			if s.fault != nil {
				text, canon := site.label+"("+site.args+")", site.canon
				if s.fault.second == "" && t.fault.second != "" {
					text += ": " + t.fault.secondPort + failing(t.fault.secondFate)
					canon += ": " + t.fault.secondPort + failing(t.fault.secondFate)
				}
				t.trail, t.trailC = append(t.trail, text), append(t.trailC, canon)
			}
			for i, l := range lhs {
				val, out := value{}, v.opaque(l, t)
				if i < len(c.p.outs) && len(c.p.outs) == len(lhs) {
					out = c.p.outs[i]
					if c.p.vals[i].kind == valConst {
						val = c.p.vals[i]
					}
				}
				if got := sh.result(v.id(site), i, fate); got.kind != valOpaque && sh.sig.Results().Len() == len(lhs) {
					val = got
				}
				v.bind(l, val, out, t)
			}
			after = append(after, func() { k(t, ctlNext) })
		}
	}
	for i, next := range after {
		if i < len(after)-1 && !v.fork() {
			continue
		}
		next()
	}
}

// arguments gives the parameters of the callee what the caller knows about the arguments.
func (v *machine) arguments(site *opSite, f *kernel.Func, s *pstate) (map[types.Object]value, map[types.Object]*term) {
	env, terms := make(map[types.Object]value), make(map[types.Object]*term)
	sig, ok := f.Obj.Type().(*types.Signature)
	if !ok {
		return env, terms
	}
	for i := range sig.Params().Len() {
		if i >= len(site.call.Args) || sig.Variadic() && i == sig.Params().Len()-1 {
			break
		}
		p := sig.Params().At(i)
		env[p], terms[p] = v.valueOf(site.call.Args[i], s), v.term(site.call.Args[i], s)
	}
	if r := sig.Recv(); r != nil && site.cls.Recv != nil {
		terms[r] = v.term(site.cls.Recv, s)
	}
	return env, terms
}

// surface names a failure inside a callee as the caller sees it: by its own call, and by the
// operation that failed.
func (v *machine) surface(site *opSite, s *pstate, inner *fault) *fault {
	f := *inner
	if s.fault == nil {
		f.site, f.id = site.n, v.id(site)
		f.label = site.label + " > " + f.port
	} else {
		f.site, f.id, f.label = s.fault.site, s.fault.id, s.fault.label
	}
	if f.second != "" && (s.fault == nil || s.fault.second == "") {
		f.second = site.label + " > " + f.secondPort
	}
	return &f
}

// returns lists the fates that the caller has to tell apart when the callee comes back like this.
func (sh shape) returns(c comeback, p *kernel.Path) []string {
	var out []string
	if c.failed != kernel.Yes {
		if sh.outcome == nil {
			out = append(out, "")
		} else {
			known := ""
			if sh.outAt < len(c.p.vals) {
				known = c.p.vals[sh.outAt].val
			}
			for _, fate := range []string{"", fateRejected, fateUnknown} {
				if o := sh.constant(fate); p.MayReturn(c.exit, sh.outAt, sh.outcome, o) && (known == "" || known == o.Val().ExactString()) {
					out = append(out, fate)
				}
			}
		}
	}
	if c.failed != kernel.No && sh.errAt >= 0 {
		out = append(out, fateError)
	}
	return out
}

// merged lists the ways the explored paths come back that a caller can tell apart. Paths that
// differ only in which compensations they ran, not in what they left behind, become one.
func merged(paths []*pstate) []comeback {
	index := make(map[string]int)
	var out []comeback
	for _, p := range paths {
		for _, e := range p.exits {
			c := comeback{p: p, exit: e, failed: e.Failed}
			if c.failed == kernel.Undecided {
				switch p.errClass {
				case "error":
					c.failed = kernel.Yes
				case "nil":
					c.failed = kernel.No
				}
			}
			key := c.key()
			i, ok := index[key]
			if !ok {
				index[key] = len(out)
				out = append(out, c)
				continue
			}
			same := &out[i]
			same.exit.Meet(e)
			same.p = same.p.join(p)
		}
	}
	return out
}

func (c comeback) key() string {
	var b strings.Builder
	list := func(effects []*effect) {
		for _, e := range effects {
			b.WriteString(e.key() + ";")
		}
		b.WriteByte('\n')
	}
	b.WriteString(c.exit.Key() + strconv.Itoa(int(c.failed)) + strconv.FormatBool(c.p.observed) + "\n")
	for i, t := range c.p.outs {
		b.WriteString(t.key + "=" + c.p.vals[i].val + ";")
	}
	list(c.p.committed)
	if f := c.p.fault; f != nil {
		b.WriteString(strings.Join([]string{f.id, f.port, f.fate, strings.Join(f.unknown, ","), f.second, f.secondFate}, "|"))
		list(f.committed)
	}
	return b.String()
}

// join makes one path of two that differ only in their compensations.
func (s *pstate) join(o *pstate) *pstate {
	c := *s
	c.visits = maps.Clone(s.visits)
	for pos, n := range o.visits {
		c.visits[pos] = max(c.visits[pos], n)
	}
	if s.fault == nil {
		c.undone = either(s.undone, o.undone)
		return &c
	}
	f := *s.fault
	before := either(s.undone[:s.fault.undoneAt], o.undone[:o.fault.undoneAt])
	f.undoneAt = len(before)
	c.fault = &f
	c.undone = append(before, either(s.undone[s.fault.undoneAt:], o.undone[o.fault.undoneAt:])...)
	return &c
}

// either joins the compensations of two paths: those that only one of them ran are uncertain.
func either(a, b []undoing) []undoing {
	certain := func(list []undoing, label string) bool {
		return slices.Contains(list, undoing{label: label, maybe: false})
	}
	var out []undoing
	for _, u := range slices.Concat(a, b) {
		if !slices.ContainsFunc(out, func(o undoing) bool { return o.label == u.label }) {
			out = append(out, undoing{label: u.label, maybe: !certain(a, u.label) || !certain(b, u.label)})
		}
	}
	return out
}
