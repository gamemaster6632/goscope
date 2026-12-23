package mcp

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/local/goscope/internal/budget"
	"github.com/local/goscope/internal/guard"
	"github.com/local/goscope/internal/impact"
	"github.com/local/goscope/internal/loader"
	"github.com/local/goscope/internal/outline"
	"github.com/local/goscope/internal/refactor"
	"github.com/local/goscope/internal/slice"
	"github.com/local/goscope/internal/view"
)

const (
	maxMessageBytes  = 4 * 1024 * 1024
	supportedProto   = "2024-11-05"
	maxCacheEntries  = 8
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type callParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type cachedWorkspace struct {
	fingerprint string
	ws          *loader.Workspace
}

type workspaceCache struct {
	mu      sync.Mutex
	entries map[string]cachedWorkspace
}

func newWorkspaceCache() *workspaceCache {
	return &workspaceCache{
		mu:      sync.Mutex{},
		entries: make(map[string]cachedWorkspace),
	}
}

func (c *workspaceCache) load(opts loader.Options) (*loader.Workspace, error) {
	dir := opts.Dir
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("getwd: %w", err)
		}
		dir = wd
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("abs dir: %w", err)
	}
	pats := opts.Patterns
	if len(pats) == 0 {
		pats = []string{"./..."}
	}
	key := fmt.Sprintf("%s|%t|%s", absDir, opts.IncludeTests, strings.Join(pats, ","))
	fp := fingerprintGoWorkspace(absDir)

	c.mu.Lock()
	if hit, ok := c.entries[key]; ok && fp != "" && hit.fingerprint == fp {
		c.mu.Unlock()
		return hit.ws, nil
	}
	c.mu.Unlock()

	ws, err := loader.Load(opts)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	if len(c.entries) >= maxCacheEntries {
		clear(c.entries)
	}
	c.entries[key] = cachedWorkspace{
		fingerprint: fp,
		ws:          ws,
	}
	c.mu.Unlock()
	return ws, nil
}

func (c *workspaceCache) invalidate() {
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

// fingerprintGoWorkspace hashes path + size + mtime of Go source and config files so
// consecutive MCP calls on an unchanged workspace avoid repeating expensive packages.Load calls.
func fingerprintGoWorkspace(root string) string {
	var records []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if name == ".git" || name == "vendor" || name == "node_modules" || name == ".cache" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") && name != "go.mod" && name != "go.sum" && name != ".goscope.json" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			rel = path
		}
		records = append(records, fmt.Sprintf("%s|%d|%d", filepath.ToSlash(rel), info.Size(), info.ModTime().UnixNano()))
		return nil
	})
	if err != nil {
		return ""
	}
	sort.Strings(records)
	h := sha256.New()
	for _, r := range records {
		_, _ = io.WriteString(h, r+"\n") //goscope:ignore-err: sha256.Hash.Write never fails
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ServeStdio runs the goscope MCP JSON-RPC 2.0 server over stdin/stdout.
func ServeStdio(defaultDir string) error {
	return Serve(os.Stdin, os.Stdout, defaultDir)
}

// Serve runs the MCP protocol loop on arbitrary streams (testable without stdio).
func Serve(in io.Reader, out io.Writer, defaultDir string) error {
	reader := bufio.NewReader(in)
	cache := newWorkspaceCache()

	for {
		payload, framed, err := readMessage(reader)
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if len(payload) == 0 {
			continue
		}

		var req rpcRequest
		if err := json.Unmarshal(payload, &req); err != nil {
			if writeErr := writeMessage(out, framed, rpcResponse{
				JSONRPC: "2.0",
				ID:      nil,
				Result:  nil,
				Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
			}); writeErr != nil {
				return writeErr
			}
			continue
		}

		// Notifications have no ID and expect no response.
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}

		resp := handleRequest(req, defaultDir, cache)
		if err := writeMessage(out, framed, resp); err != nil {
			return err
		}
	}
}

func handleRequest(req rpcRequest, defaultDir string, cache *workspaceCache) rpcResponse {
	switch req.Method {
	case "initialize":
		proto := supportedProto
		var initParams struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if err := json.Unmarshal(req.Params, &initParams); err == nil {
			switch initParams.ProtocolVersion {
			case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
				proto = initParams.ProtocolVersion
			}
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": proto,
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "goscope",
					"version": "0.7.0",
				},
				"instructions": "Use goscope_* tools instead of reading whole Go files or raw grep dumps. Every tool returns type-checked, budget-capped, compressed summaries. goscope_rename defaults to dry_run=true; pass dry_run=false only after confirming the resolved symbol.",
			},
			Error: nil,
		}

	case "ping":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
			Error:   nil,
		}

	case "tools/list":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": toolDefinitions()},
			Error:   nil,
		}

	case "tools/call":
		var p callParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  nil,
				Error:   &rpcError{Code: -32602, Message: "invalid params: " + err.Error()},
			}
		}
		text, isErr := dispatchTool(p.Name, p.Arguments, defaultDir, cache)
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": text},
				},
				"isError": isErr,
			},
			Error: nil,
		}

	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  nil,
			Error:   &rpcError{Code: -32601, Message: "method not found: " + req.Method},
		}
	}
}

func toolDefinitions() []toolDef {
	return []toolDef{
		{
			Name:        "goscope_api",
			Description: "Return a token-compressed Go package API outline (types, struct fields, interfaces, function signatures — no function bodies).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"dir":        map[string]any{"type": "string", "description": "Workspace directory (optional)"},
					"patterns":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Go package patterns (default ['./...'])"},
					"unexported": map[string]any{"type": "boolean", "description": "Include unexported symbols"},
					"max_bytes":  map[string]any{"type": "integer", "description": "Output byte budget (default 4000)"},
				},
			},
		},
		{
			Name:        "goscope_slice",
			Description: "Extract ONLY the exact AST declaration (doc + signature + body + internal callees) of a single Go function, method, or type without reading the whole file.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"target"},
				"properties": map[string]any{
					"target":       map[string]any{"type": "string", "description": "Target symbol ('pkg.Symbol', 'Type.Method') or 'file.go:line[:col]'"},
					"dir":          map[string]any{"type": "string", "description": "Workspace directory (optional)"},
					"include_deps": map[string]any{"type": "boolean", "description": "Include internal symbol dependencies (default true)"},
					"max_bytes":    map[string]any{"type": "integer", "description": "Output byte budget (default 4000)"},
				},
			},
		},
		{
			Name:        "goscope_impact",
			Description: "Type-checked change impact slicer for a Go symbol or file:line[:col]. Returns affected packages/tests first, interface relations, usage-clustered references, representative slices, and multi-hop callers within a strict byte budget.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"target"},
				"properties": map[string]any{
					"target":    map[string]any{"type": "string", "description": "Target symbol ('pkg.Symbol', 'Type.Method') or 'file.go:line[:col]'"},
					"dir":       map[string]any{"type": "string", "description": "Workspace directory (optional)"},
					"depth":     map[string]any{"type": "integer", "description": "Caller ripple depth (default 2)"},
					"slices":    map[string]any{"type": "integer", "description": "Max representative code slices per usage kind (default 2)"},
					"max_bytes": map[string]any{"type": "integer", "description": "Output byte budget (default 4000)"},
				},
			},
		},
		{
			Name:        "goscope_diff_impact",
			Description: "Map git changes (staged, unstaged, untracked, and deleted Go files) to modified declarations and return verification targets plus external impact.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"dir":       map[string]any{"type": "string", "description": "Workspace directory (optional)"},
					"base":      map[string]any{"type": "string", "description": "Git base ref (optional; default checks staged + unstaged + untracked)"},
					"max_bytes": map[string]any{"type": "integer", "description": "Output byte budget (default 4000)"},
				},
			},
		},
		{
			Name:        "goscope_check",
			Description: "Run mandatory Go type-checking & config validation plus Modded-Go strict consistency & anti-reward-hack gates. Rejects empty scopes and reports suppression/disable counts explicitly.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"dir":       map[string]any{"type": "string", "description": "Workspace directory (optional)"},
					"patterns":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Go package patterns (default ['./...'])"},
					"changed":   map[string]any{"type": "boolean", "description": "Only report findings on git-changed/untracked Go files (for gradual adoption on large repos)"},
					"base":      map[string]any{"type": "string", "description": "Git base ref for changed-only mode (implies changed=true)"},
					"disable":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional non-mandatory rule IDs to disable"},
					"max_bytes": map[string]any{"type": "integer", "description": "Output byte budget (default 4000)"},
				},
			},
		},
		{
			Name:        "goscope_view",
			Description: "Semantic projection of logic_packages: ordered effect choreography, partial-failure ledger (committed / unknown / undo per failing step), State x Event matrix, and assumption ledger.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"dir":       map[string]any{"type": "string", "description": "Workspace directory (optional)"},
					"targets":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Packages or functions to show (default: all logic packages)"},
					"max_bytes": map[string]any{"type": "integer", "description": "Output byte budget (default 4000)"},
				},
			},
		},
		{
			Name:        "goscope_view_diff",
			Description: "Structural semantic diff of logic/pure packages against a git ref. EMPTY means only local names, comments, or layout changed.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"dir":       map[string]any{"type": "string", "description": "Workspace directory (optional)"},
					"base":      map[string]any{"type": "string", "description": "Git base ref (default HEAD)"},
					"packages":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Packages or functions to show (default: all)"},
					"max_bytes": map[string]any{"type": "integer", "description": "Output byte budget (default 4000)"},
				},
			},
		},
		{
			Name:        "goscope_rename",
			Description: "Deterministic multi-file semantic rename via gopls. Defaults to dry_run=true for safety; pass dry_run=false to apply after inspecting the resolved symbol.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"target", "new_name"},
				"properties": map[string]any{
					"target":    map[string]any{"type": "string", "description": "Unambiguous target symbol ('pkg.Symbol') or 'file.go:line:col'"},
					"new_name":  map[string]any{"type": "string", "description": "New identifier name"},
					"dir":       map[string]any{"type": "string", "description": "Workspace directory (optional)"},
					"dry_run":   map[string]any{"type": "boolean", "description": "Preview without writing files (default true)"},
					"max_bytes": map[string]any{"type": "integer", "description": "Output byte budget (default 4000)"},
				},
			},
		},
	}
}

func dispatchTool(name string, rawArgs json.RawMessage, defaultDir string, cache *workspaceCache) (string, bool) {
	resolveDir := func(d string) string {
		if d != "" {
			return d
		}
		return defaultDir
	}

	switch name {
	case "goscope_api":
		var a struct {
			Dir        string   `json:"dir"`
			Patterns   []string `json:"patterns"`
			Unexported bool     `json:"unexported"`
			MaxBytes   int      `json:"max_bytes"`
		}
		if len(rawArgs) > 0 {
			if err := json.Unmarshal(rawArgs, &a); err != nil {
				return "invalid args: " + err.Error(), true
			}
		}
		ws, err := cache.load(loader.Options{
			Dir:          resolveDir(a.Dir),
			Patterns:     a.Patterns,
			IncludeTests: false,
		})
		if err != nil {
			return err.Error(), true
		}
		return outline.Render(ws, outline.Options{
			IncludeUnexported: a.Unexported,
			MaxBytes:          a.MaxBytes,
		}), false

	case "goscope_slice":
		var a struct {
			Target      string `json:"target"`
			Dir         string `json:"dir"`
			IncludeDeps *bool  `json:"include_deps"`
			MaxBytes    int    `json:"max_bytes"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "invalid args: " + err.Error(), true
		}
		ws, err := cache.load(loader.Options{
			Dir:          resolveDir(a.Dir),
			Patterns:     []string{"./..."},
			IncludeTests: true,
		})
		if err != nil {
			return err.Error(), true
		}
		incDeps := true
		if a.IncludeDeps != nil {
			incDeps = *a.IncludeDeps
		}
		out, err := slice.Render(ws, a.Target, slice.Options{
			MaxBytes:    a.MaxBytes,
			IncludeDeps: incDeps,
		})
		if err != nil {
			return err.Error(), true
		}
		return out, false

	case "goscope_impact":
		var a struct {
			Target   string `json:"target"`
			Dir      string `json:"dir"`
			Depth    int    `json:"depth"`
			Slices   int    `json:"slices"`
			MaxBytes int    `json:"max_bytes"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "invalid args: " + err.Error(), true
		}
		ws, err := cache.load(loader.Options{
			Dir:          resolveDir(a.Dir),
			Patterns:     []string{"./..."},
			IncludeTests: true,
		})
		if err != nil {
			return err.Error(), true
		}
		opts := impact.Options{
			MaxBytes:         a.MaxBytes,
			MaxDepth:         a.Depth,
			MaxSlicesPerKind: a.Slices,
			SnippetRadius:    1,
		}
		rep, err := impact.Analyze(ws, a.Target, opts)
		if err != nil {
			return err.Error(), true
		}
		return impact.Format(ws, rep, opts), false

	case "goscope_diff_impact":
		var a struct {
			Dir      string `json:"dir"`
			Base     string `json:"base"`
			MaxBytes int    `json:"max_bytes"`
		}
		if len(rawArgs) > 0 {
			if err := json.Unmarshal(rawArgs, &a); err != nil {
				return "invalid args: " + err.Error(), true
			}
		}
		ws, err := cache.load(loader.Options{
			Dir:          resolveDir(a.Dir),
			Patterns:     []string{"./..."},
			IncludeTests: true,
		})
		if err != nil {
			return err.Error(), true
		}
		out, err := impact.DiffImpact(ws, a.Base, impact.Options{
			MaxBytes: a.MaxBytes,
			MaxDepth: 2,
		})
		if err != nil {
			return err.Error(), true
		}
		return out, false

	case "goscope_check":
		var a struct {
			Dir      string   `json:"dir"`
			Patterns []string `json:"patterns"`
			Changed  bool     `json:"changed"`
			Base     string   `json:"base"`
			Disable  []string `json:"disable"`
			MaxBytes int      `json:"max_bytes"`
		}
		if len(rawArgs) > 0 {
			if err := json.Unmarshal(rawArgs, &a); err != nil {
				return "invalid args: " + err.Error(), true
			}
		}
		ws, err := cache.load(loader.Options{
			Dir:          resolveDir(a.Dir),
			Patterns:     a.Patterns,
			IncludeTests: true,
		})
		if err != nil {
			return err.Error(), true
		}
		var onlyFiles map[string]bool
		filterFiles := false
		if a.Changed || a.Base != "" {
			cs, err := impact.ChangedGoFiles(ws.ModuleDir, a.Base)
			if err != nil {
				return err.Error(), true
			}
			if len(cs.Files) == 0 && len(cs.Deleted) == 0 {
				return "PASS changed_files=0 issues=0\n", false
			}
			onlyFiles = cs.Files
			filterFiles = true
		}
		disabled := make(map[guard.RuleID]bool)
		for _, r := range a.Disable {
			disabled[guard.RuleID(r)] = true
		}
		res := guard.Run(ws, guard.Options{
			MaxBytes:      a.MaxBytes,
			DisabledRules: disabled,
			OnlyFiles:     onlyFiles,
			FilterFiles:   filterFiles,
		})
		maxB := a.MaxBytes
		if maxB <= 0 {
			maxB = budget.DefaultMaxBytes
		}
		return guard.Format(res, maxB), false

	case "goscope_view":
		var a struct {
			Dir      string   `json:"dir"`
			Targets  []string `json:"targets"`
			MaxBytes int      `json:"max_bytes"`
		}
		if len(rawArgs) > 0 {
			if err := json.Unmarshal(rawArgs, &a); err != nil {
				return "invalid args: " + err.Error(), true
			}
		}
		ws, err := cache.load(loader.Options{
			Dir:          resolveDir(a.Dir),
			Patterns:     []string{"./..."},
			IncludeTests: false,
		})
		if err != nil {
			return err.Error(), true
		}
		targets := view.NormalizeTargets(a.Targets)
		prog, err := view.View(ws, targets)
		if err != nil {
			return err.Error(), true
		}
		return view.Render(prog, targets, a.MaxBytes), false

	case "goscope_view_diff":
		var a struct {
			Dir      string   `json:"dir"`
			Base     string   `json:"base"`
			Packages []string `json:"packages"`
			MaxBytes int      `json:"max_bytes"`
		}
		if len(rawArgs) > 0 {
			if err := json.Unmarshal(rawArgs, &a); err != nil {
				return "invalid args: " + err.Error(), true
			}
		}
		ws, err := cache.load(loader.Options{
			Dir:          resolveDir(a.Dir),
			Patterns:     []string{"./..."},
			IncludeTests: false,
		})
		if err != nil {
			return err.Error(), true
		}
		base := a.Base
		if base == "" {
			base = "HEAD"
		}
		targets := view.NormalizeTargets(a.Packages)
		cmp, err := view.CompareRef(ws, base, targets)
		if err != nil {
			return err.Error(), true
		}
		return view.FormatDiff(cmp.Report, base, targets, a.MaxBytes), false

	case "goscope_rename":
		var a struct {
			Target   string `json:"target"`
			NewName  string `json:"new_name"`
			Dir      string `json:"dir"`
			DryRun   *bool  `json:"dry_run"`
			MaxBytes int    `json:"max_bytes"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "invalid args: " + err.Error(), true
		}
		ws, err := cache.load(loader.Options{
			Dir:          resolveDir(a.Dir),
			Patterns:     []string{"./..."},
			IncludeTests: true,
		})
		if err != nil {
			return err.Error(), true
		}
		// Default dry_run=true on MCP write operations so an agent cannot accidentally mutate on ambiguous calls.
		dryRun := true
		if a.DryRun != nil {
			dryRun = *a.DryRun
		}
		out, err := refactor.Rename(ws, a.Target, a.NewName, refactor.RenameOptions{
			DryRun:   dryRun,
			MaxBytes: a.MaxBytes,
		})
		if err != nil {
			return err.Error(), true
		}
		if !dryRun {
			cache.invalidate()
		}
		return out, false

	default:
		return "unknown tool: " + name, true
	}
}

func readMessage(r *bufio.Reader) ([]byte, bool, error) {
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			if err == io.EOF && strings.TrimSpace(line) != "" {
				if len(line) > maxMessageBytes {
					return nil, false, fmt.Errorf("message exceeds %d bytes", maxMessageBytes)
				}
				return []byte(strings.TrimSpace(line)), false, nil
			}
			return nil, false, err
		}
		if len(line) > maxMessageBytes {
			return nil, false, fmt.Errorf("message exceeds %d bytes", maxMessageBytes)
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(strings.ToLower(trimmed), "content-length:") {
			lengthStr := strings.TrimSpace(trimmed[len("content-length:"):])
			n, err := strconv.Atoi(lengthStr)
			if err != nil || n < 0 || n > maxMessageBytes {
				return nil, true, fmt.Errorf("invalid Content-Length: %q", lengthStr)
			}
			for {
				h, err := r.ReadString('\n')
				if err != nil {
					return nil, true, err
				}
				if strings.TrimSpace(h) == "" {
					break
				}
			}
			buf := make([]byte, n)
			if _, err := io.ReadFull(r, buf); err != nil {
				return nil, true, err
			}
			return buf, true, nil
		}
		return []byte(trimmed), false, nil
	}
}

func writeMessage(w io.Writer, framed bool, resp rpcResponse) error {
	raw, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	if framed {
		_, err = fmt.Fprintf(w, "Content-Length: %d\r\n\r\n%s", len(raw), raw)
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", raw)
	return err
}
