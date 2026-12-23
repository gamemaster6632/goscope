package kernel

import (
	"go/ast"
	"strings"
)

// Directive returns the argument text of the first `//goscope:<name>` line in docs.
func Directive(docs []*ast.CommentGroup, name string) (string, bool) {
	all := Directives(docs, name)
	if len(all) == 0 {
		return "", false
	}
	return all[0], true
}

// Directives returns the argument text of every `//goscope:<name>` line in docs.
func Directives(docs []*ast.CommentGroup, name string) []string {
	var out []string
	for _, cg := range docs {
		if cg == nil {
			continue
		}
		for _, c := range cg.List {
			s, ok := strings.CutPrefix(c.Text, "//")
			if !ok {
				continue
			}
			rest, ok := strings.CutPrefix(strings.TrimSpace(s), "goscope:"+name)
			if !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t' && rest[0] != ':') {
				continue
			}
			out = append(out, strings.TrimSpace(strings.TrimPrefix(rest, ":")))
		}
	}
	return out
}

// List splits a comma- or space-separated directive argument.
func List(arg string) []string {
	return strings.FieldsFunc(arg, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
}

// Transition is one `//goscope:transition A|B -> C|D` declaration.
//
//goscope:partial
type Transition struct {
	From []string
	To   []string
}

// ParseTransition parses one directive argument.
func ParseTransition(arg string) (Transition, bool) {
	from, to, ok := strings.Cut(arg, "->")
	if !ok {
		return Transition{}, false
	}
	split := func(s string) []string {
		return strings.FieldsFunc(s, func(r rune) bool { return r == '|' || r == ',' || r == ' ' || r == '\t' })
	}
	t := Transition{From: split(from), To: split(to)}
	return t, len(t.From) > 0 && len(t.To) > 0
}
