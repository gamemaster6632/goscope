# goscope

Context-compressed Go impact slicer, Modded-Go consistency gatekeeper, `gopls` refactor bridge, and stdio MCP server.

Designed so AI agents never drown in raw `grep` / LSP dumps and cannot bypass real invariants via silent struct drift, ignored errors, hidden global state, layer violations, or empty smoke tests.

## Install

```sh
go install ./cmd/goscope
```

## CLI Commands

| Command | Purpose |
| :--- | :--- |
| `goscope api [-all] [-budget 4000] [pkgs...]` | Token-compressed package API outline (types, fields, interfaces, func signatures — no bodies) |
| `goscope slice [-deps=true] [-budget 4000] <target>` | Extract ONLY one symbol's declaration (doc + signature + body + internal callees) without reading the whole file |
| `goscope impact [-depth 2] [-slices 2] <target>` | Type-resolved blast radius: affected pkgs/tests first, interface relations, usage-clustered refs, representative slices, multi-hop callers |
| `goscope diff-impact [-base HEAD]` | Maps staged, unstaged, untracked, and deleted Go files to modified declarations + `VERIFY_PKGS` / `VERIFY_TESTS` |
| `goscope check [-changed] [-base ref] [pkgs...]` | Mandatory compiler & config checks + Modded-Go consistency gates (`-changed` scopes to git-touched files for existing repos) |
| `goscope rename [-dry] <target> <newName>` | Deterministic multi-file semantic rename via `gopls` with compact summary output (MCP defaults to `dry_run=true`) |
| `goscope build [go build args...]` | Runs `goscope check` across the module and physically blocks `go build` on any violation |
| `goscope toolexec <tool> [args...]` | Compiler hook for `go build -toolexec="goscope toolexec" ./...` |
| `goscope mcp [-dir .]` | Stdio MCP server with workspace snapshot caching (`goscope_api`, `goscope_slice`, `goscope_impact`, `goscope_diff_impact`, `goscope_check`, `goscope_rename`) |

## Modded-Go Consistency Rules (`goscope check`)

Generated files (`// Code generated ... DO NOT EDIT.`) are automatically skipped. Suppressions require explicit directives and are counted in `suppressed=N`.

| Rule ID | What it catches | Explicit opt-out |
| :--- | :--- | :--- |
| `config-error` | Malformed `.goscope.json`, unknown fields, unknown/mandatory rule disables | *(mandatory)* |
| `compile-error` | Go build/type-check errors or empty 0-file scopes | *(mandatory)* |
| `dep-boundary` | Architecture layer violations & forbidden imports defined in `.goscope.json` | `//goscope:allow-import: <reason>` |
| `typed-nil-iface` | Returning concrete `nil` pointers (e.g. `(*MyErr)(nil)` or uninitialized `var err *MyErr`) into interface return types | `//goscope:allow-typed-nil: <reason>` |
| `switch-exhaustive` | Non-exhaustive `switch` on module enum constants or sealed interfaces (interfaces with an unexported method) | `//goscope:non-exhaustive: <reason>` |
| `struct-missing-field` | Keyed struct literals in production code that omit fields (skipped in `*_test.go`) | `//goscope:partial` on type or literal |
| `err-ignored` | Ignored `error` return values, `_ = fn()`, `err := fn(); _ = err`, non-`Close` defers | `//goscope:ignore-err: <reason>` |
| `unchecked-goroutine` | Fire-and-forget `go ...` calls lacking `context.Context` or `WaitGroup` coordination | `//goscope:allow-goroutine: <reason>` |
| `param-mutation` | Hidden in-place mutation of slice/map parameters in `//goscope:readonly` or read/query/format functions | `//goscope:mutates-param: <reason>` |
| `no-init-func` | Package `init()` functions causing implicit load-order coupling | `//goscope:allow-init: <reason>` |
| `no-mutable-global` | Mutable package-level `var` state or side-effecting `var _ = call()` (allows sentinel errors, compiled regexes, `var _ Iface = (*T)(nil)`) | `//goscope:allow-global: <reason>` |
| `empty-test` | Smoke-only `Test*` functions with zero reachable assertions, unconditional `t.Skip`, or constant tautologies | `//goscope:allow-empty-test: <reason>` |

## Project Config (`.goscope.json`)

```json
{
  "disable": [],
  "layers": {
    "internal/domain": [],
    "internal/service": ["internal/domain"]
  },
  "forbid_imports": {
    "internal/domain": ["database/sql", "os/exec"]
  }
}
```
