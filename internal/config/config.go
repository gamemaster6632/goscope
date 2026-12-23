package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// FileName is the optional project-level configuration file placed in the module root.
const FileName = ".goscope.json"

// Port effect kinds accepted in PortSpec.Kind.
const (
	KindRead     = "read"
	KindWrite    = "write"
	KindExternal = "external"
	KindUndo     = "undo"
)

// Port failure-outcome contracts accepted in PortSpec.Outcome.
const (
	// OutcomeThreeValued means a call ends Done, Rejected, or Unknown.
	OutcomeThreeValued = "three_valued"
	// OutcomeError asserts that a returned error means the operation was NOT applied.
	OutcomeError = "error"
)

// PortSpec declares the effect contract of one capability port operation.
//
//goscope:partial
type PortSpec struct {
	Kind        string `json:"kind"`
	Outcome     string `json:"outcome"`
	Idempotent  bool   `json:"idempotent"`
	Compensates string `json:"compensates"`
}

// Config defines project-specific rules and architectural dependency boundaries.
//
//goscope:partial
type Config struct {
	Disable       []string            `json:"disable"`
	Layers        map[string][]string `json:"layers"`
	ForbidImports map[string][]string `json:"forbid_imports"`
	// LogicPackages are module-relative packages governed by the closed allow-list kernel.
	LogicPackages []string `json:"logic_packages"`
	// PurePackages are module-relative packages restricted to side-effect-free leaves.
	PurePackages []string `json:"pure_packages"`
	// Ports maps "Iface.Method" (or "rel/pkg.Iface.Method") to its effect contract.
	Ports map[string]PortSpec `json:"ports"`
}

// Load reads .goscope.json from dir if present. Missing files return an empty Config without error.
// Unknown fields or syntax errors are rejected strictly so typos never silently disable enforcement.
func Load(dir string) (Config, error) {
	path := filepath.Join(dir, FileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Config{}, nil
		}
		return Config{}, fmt.Errorf("read %s: %w", FileName, err)
	}
	return Parse(raw)
}

// Parse decodes one strict configuration document.
func Parse(raw []byte) (Config, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("invalid %s: %w", FileName, err)
	}
	// A second JSON value would otherwise be ignored together with whatever it was meant to enforce.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("invalid %s: unexpected data after the top-level object", FileName)
	}
	return cfg, nil
}

// SplitPortKey splits "Iface.Method" or "rel/pkg.Iface.Method" into its parts.
func SplitPortKey(key string) (pkg, iface, method string, ok bool) {
	last := strings.LastIndexByte(key, '.')
	if last <= 0 || last == len(key)-1 {
		return "", "", "", false
	}
	method = key[last+1:]
	rest := key[:last]
	if dot := strings.LastIndexByte(rest, '.'); dot >= 0 {
		pkg, iface = rest[:dot], rest[dot+1:]
		if pkg == "" {
			return "", "", "", false
		}
	} else {
		iface = rest
	}
	if !token.IsIdentifier(iface) || !token.IsIdentifier(method) || strings.Contains(pkg, `\`) {
		return "", "", "", false
	}
	return pkg, iface, method, true
}

// Validate reports malformed kernel entries. Each message is surfaced under the mandatory config-error rule.
func (c Config) Validate() []string {
	var out []string
	checkList := func(field string, entries []string) {
		seen := make(map[string]bool, len(entries))
		for _, e := range entries {
			if why := badPackagePath(e); why != "" {
				out = append(out, fmt.Sprintf("%s entry %q %s", field, e, why))
				continue
			}
			if seen[e] {
				out = append(out, fmt.Sprintf("%s lists %q twice", field, e))
			}
			seen[e] = true
		}
	}
	checkList("logic_packages", c.LogicPackages)
	checkList("pure_packages", c.PurePackages)

	for _, l := range c.LogicPackages {
		for _, p := range c.PurePackages {
			if Covers(l, p) || Covers(p, l) {
				out = append(out, fmt.Sprintf("logic_packages %q and pure_packages %q overlap; a package is one or the other", l, p))
			}
		}
	}

	keys := make([]string, 0, len(c.Ports))
	for k := range c.Ports {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		spec := c.Ports[k]
		if _, _, _, ok := SplitPortKey(k); !ok {
			out = append(out, fmt.Sprintf("ports key %q must be \"Iface.Method\" or \"rel/pkg.Iface.Method\"", k))
			continue
		}
		switch spec.Kind {
		case KindRead, KindWrite, KindExternal, KindUndo:
		default:
			out = append(out, fmt.Sprintf("ports[%q].kind %q must be read, write, external, or undo", k, spec.Kind))
		}
		switch spec.Outcome {
		case "", OutcomeThreeValued, OutcomeError:
		default:
			out = append(out, fmt.Sprintf("ports[%q].outcome %q must be three_valued or error", k, spec.Outcome))
		}
		if spec.Kind == KindUndo && spec.Compensates == "" {
			out = append(out, fmt.Sprintf("ports[%q] is kind undo and must name the operation it compensates", k))
		}
		if spec.Kind != KindUndo && spec.Compensates != "" {
			out = append(out, fmt.Sprintf("ports[%q].compensates is only valid with kind undo", k))
		}
		if spec.Compensates != "" {
			if _, _, _, ok := SplitPortKey(spec.Compensates); !ok {
				out = append(out, fmt.Sprintf("ports[%q].compensates %q is not a port operation name", k, spec.Compensates))
			} else if target, found := c.Ports[spec.Compensates]; spec.Compensates == k || (found && target.Kind == KindUndo) {
				out = append(out, fmt.Sprintf("ports[%q].compensates %q must name a forward operation", k, spec.Compensates))
			}
		}
	}
	return out
}

// Covers reports whether a configured entry governs the module-relative package path.
// An entry covers itself and its subpackages; "." covers the whole module.
func Covers(entry, relPkg string) bool {
	return entry == "." || relPkg == entry || strings.HasPrefix(relPkg, entry+"/")
}

func badPackagePath(e string) string {
	switch {
	case e == "":
		return "is empty"
	case e == ".":
		return ""
	case strings.Contains(e, `\`):
		return "must use forward slashes"
	case strings.HasPrefix(e, "/") || filepath.IsAbs(e):
		return "must be module-relative, not absolute"
	case strings.HasPrefix(e, "./"):
		return "must be module-relative without a leading ./"
	case strings.HasSuffix(e, "/"):
		return "must not end with /"
	case strings.Contains(e, "..."):
		return "must not use ... wildcards (entries already cover subpackages)"
	}
	for _, seg := range strings.Split(e, "/") {
		if seg == ".." || seg == "." || seg == "" {
			return "is not a clean package path"
		}
	}
	return ""
}
