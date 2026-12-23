# goscope

<p align="left">
  <img src="assets/icon.svg" alt="goscope" width="48" height="48">
</p>

Context-compressed Go impact slicer, Modded-Go consistency gatekeeper, fail-closed logic kernel with pure-leaf verification, deterministic semantic projection viewer (`view` / `view-diff`), `gopls` refactor bridge, and stdio MCP server.

Designed so AI agents never drown in raw `grep` / LSP dumps and cannot silently bypass invariants via struct drift, ignored errors, hidden mutable globals, layer violations, or smoke-only tests.

## Architecture

| Component | Package(s) | Responsibility |
| :--- | :--- | :--- |
| **Workspace Loader & Budgeter** | `internal/loader`, `internal/budget`, `internal/config` | Type-checked module loading, strict `.goscope.json` parsing (unknown fields rejected), deterministic byte-budget layout |
| **API / Slice / Impact Slicer** | `internal/outline`, `internal/slice`, `internal/impact` | Token-compressed package outlines, single-symbol slicing with callees, type-resolved blast radius & `diff-impact` |
| **Modded-Go Gatekeeper** | `internal/guard`, `internal/toolexec` | Mandatory compile/config checks, architectural layer rules, static invariants, `go build -toolexec` gate |
| **Logic Kernel & Pure Leaves** | `internal/kernel` | Positive allow-list over typed AST for `logic_packages` and `pure_packages`, FGCBV check, effect/error/transition verification |
| **Semantic Viewer & Diff** | `internal/view` | Folds typed AST into canonical IR (`IRVersion = 2`), state×event matrices, path-sensitive partial-failure ledgers, structural `view-diff` |
| **Rename Bridge** | `internal/refactor` | Deterministic multi-file semantic rename via `gopls` |
| **Stdio MCP Server** | `internal/mcp` | Workspace-cached MCP tools for AI coding agents |

## Install

```sh
go install ./cmd/goscope
```

Requires Go (`go.mod` specifies `go 1.27.5`) and `gopls` on `PATH` for `goscope rename`.

## Quick Start

### CLI

```sh
# Check the current module (compiler, config, Modded-Go rules, logic kernel)
goscope check ./...

# Scope checks to git-touched files in an existing repository
goscope check -changed ./...

# Inspect the flagship governed example
goscope check -dir examples/pinset ./...
goscope view -dir examples/pinset -budget 4000 ./...
go test -C examples/pinset ./...

# Compare semantic IR against HEAD (exits 1 if changed)
goscope view-diff -base HEAD -exit-code ./...
```

### MCP Server Setup

Run `goscope mcp [-dir .]` over stdio. Example MCP client configuration:

```json
{
  "mcpServers": {
    "goscope": {
      "command": "goscope",
      "args": ["mcp", "-dir", "."]
    }
  }
}
```

Exposed tools: `goscope_api`, `goscope_slice`, `goscope_impact`, `goscope_diff_impact`, `goscope_check`, `goscope_view`, `goscope_view_diff`, and `goscope_rename` (defaults to `dry_run=true`).

## CLI Commands

| Command | Purpose |
| :--- | :--- |
| `goscope api [-dir .] [-all] [-budget 4000] [pkgs...]` | Token-compressed package API outline (types, fields, interfaces, signatures — no bodies) |
| `goscope slice [-dir .] [-deps=true] [-budget 4000] <target>` | Extract one symbol's declaration (doc + signature + body + internal callees) |
| `goscope impact [-dir .] [-depth 2] [-slices 2] [-radius 1] [-budget 4000] <target>` | Type-resolved blast radius: affected pkgs/tests, interface relations, clustered refs, representative slices |
| `goscope diff-impact [-dir .] [-base ref] [-budget 4000]` | Maps staged, unstaged, untracked, and deleted Go files to modified declarations and verification targets |
| `goscope check [-dir .] [-changed] [-base ref] [-disable rules] [-budget 4000] [pkgs...]` | Mandatory compiler & config checks + Modded-Go consistency gates + Logic Kernel checks |
| `goscope view [-dir .] [-budget 4000] [-json] [target/pkgs...]` | Semantic projection: state×event matrix, assumptions, ordered effects, partial-failure ledger (`-json` writes an IR snapshot) |
| `goscope view-diff [-dir .] [-base HEAD] [-baseline ir.json] [-exit-code] [-budget 4000] [pkgs...]` | Structural semantic diff against a git ref or `-json` snapshot; renames, formatting, and comments produce `EMPTY` |
| `goscope rename [-dir .] [-dry] [-budget 4000] <target> <newName>` | Deterministic multi-file semantic rename via `gopls` |
| `goscope build [go build args...]` | Runs `goscope check` across the module and blocks `go build` on any violation |
| `goscope toolexec <tool> [args...]` | Compiler hook for `go build -toolexec="goscope toolexec" ./...` |
| `goscope mcp [-dir .]` | Stdio MCP server with workspace snapshot caching |

## Modded-Go Consistency Rules (`goscope check`)

Generated files (`// Code generated ... DO NOT EDIT.`) are skipped by Modded-Go rules. Suppressions require explicit directives and are counted in `suppressed=N`.

| Rule ID | What it catches | Explicit opt-out |
| :--- | :--- | :--- |
| `config-error` | Malformed `.goscope.json`, unknown fields, trailing data, unknown/mandatory rule disables | *(mandatory)* |
| `compile-error` | Go build/type-check errors or empty 0-file scopes | *(mandatory)* |
| `dep-boundary` | Architecture layer violations & forbidden imports defined in `.goscope.json` | `//goscope:allow-import: <reason>` |
| `typed-nil-iface` | Returning concrete `nil` pointers into interface return types | `//goscope:allow-typed-nil: <reason>` |
| `switch-exhaustive` | Non-exhaustive `switch` on module enum constants or sealed interfaces | `//goscope:non-exhaustive: <reason>` |
| `struct-missing-field` | Keyed struct literals in production code that omit fields (skipped in `*_test.go`) | `//goscope:partial` on type or literal |
| `err-ignored` | Ignored `error` return values, `_ = fn()`, `err := fn(); _ = err`, non-`Close` defers | `//goscope:ignore-err: <reason>` |
| `unchecked-goroutine` | Fire-and-forget `go ...` calls lacking `context.Context` or `WaitGroup` coordination | `//goscope:allow-goroutine: <reason>` |
| `param-mutation` | Hidden in-place mutation of slice/map parameters in `//goscope:readonly` or read/query/format functions | `//goscope:mutates-param: <reason>` |
| `no-init-func` | Package `init()` functions causing implicit load-order coupling | `//goscope:allow-init: <reason>` |
| `no-mutable-global` | Mutable package-level `var` state or side-effecting `var _ = call()` (permits sentinel errors, compiled regexes, interface assertions, and proven read-only constant arrays) | `//goscope:allow-global: <reason>` |
| `empty-test` | Smoke-only `Test*` functions with zero reachable assertions, unconditional `t.Skip`, or constant tautologies | `//goscope:allow-empty-test: <reason>` |

## Project Config (`.goscope.json`)

```json
{
  "disable": [],
  "layers": {
    "internal/domain": [],
    "internal/policy": ["internal/domain"],
    "internal/order": ["internal/domain", "internal/policy"]
  },
  "forbid_imports": {
    "internal/domain": ["database/sql", "os/exec"]
  },
  "logic_packages": ["internal/order"],
  "pure_packages": ["internal/domain", "internal/policy"],
  "ports": {
    "Stock.Reserve": {"kind": "write", "outcome": "error"},
    "Stock.Release": {"kind": "undo", "compensates": "Stock.Reserve", "idempotent": true},
    "Pay.Charge": {"kind": "external", "outcome": "three_valued"}
  }
}
```

Entries are module-relative package directories (subpackages included). A port key is `Interface.Method`, or `pkg/dir.Interface.Method` when ambiguous. `kind` is `read`, `write`, `external`, or `undo` (which requires `compensates`); `outcome` is `three_valued` or `error`. An interface is a port if a `ports` key names it or it carries `//goscope:port`. An unannotated port method is reported as an assumed `external` effect.

## Logic Kernel & Pure Leaves

`goscope check` enforces a **fail-closed positive allow-list** over the typed AST for `logic_packages` and `pure_packages`. Unrecognized constructs, types, imports, or calls fail with a rewrite hint. These rules cannot be disabled or suppressed, and generated files are not skipped.

| Rule ID | Requirement |
| :--- | :--- |
| `logic-kernel` | Value-only code: no pointers, slices, maps, channels, closures, `defer`/`go`/`select`/`goto`/`panic`, `any`, uninitialized `var`, partial struct literals, mutable globals, recursion, or unbounded loops; exhaustive `switch` on enums and sealed interfaces |
| `logic-fgcbv` | At most one effectful or fallible call per statement — never nested in an expression, condition, return, literal, or argument |
| `logic-effect-row` | No unclassified calls or dynamic dispatch outside declared ports; inferred effects, errors, undos, and state transitions (including through pure helpers) stay within declared directives |
| `pure-leaf` | Packages in `pure_packages` perform no port calls or external I/O, access no mutable globals, and never mutate caller-visible state |

Ports and `context.Context` may only appear as parameters or method receivers, never stored in data. A slice may be wrapped in an opaque type marked `//goscope:immutable`, which `goscope view` records in the assumptions ledger.

### Supported Pure-Leaf Constructs

- **Complex math (`math/cmplx`)**: both `logic_packages` and `pure_packages` accept `math/cmplx` (e.g., `cmplx.Abs`, `cmplx.Phase`, `cmplx.Exp`).
- **In-memory formatting**: pure leaves may pass `&b` to `fmt.Fprintf`, `fmt.Fprint`, or `fmt.Fprintln` when `b` is a fresh, unaliased local `strings.Builder` or `bytes.Buffer` initialized as zero value or empty literal, with no reassignment, escaping address, or arbitrary writer. Formatted values must be concrete scalars, arrays, or structs with verifiable formatting methods.
- **Read-only constant array lookup tables**: both `pure-leaf` and `no-mutable-global` accept unexported plain arrays (including nested arrays) of built-in scalars initialized solely with literal/constant data (e.g., `var table = [3]float64{1, 2, 3}`). Any write, range-target write, increment, address-of, or slice operation in the package disqualifies the table.

### Directives & Multi-Source Transitions

```go
//goscope:effects Stock.Reserve, Pay.Charge
//goscope:errors ErrDeclined, Stock.Reserve, new
//goscope:transition Idle, RolledBack -> Audited
//goscope:undo Stock.Release
```

`//goscope:transition` accepts comma-separated source and target lists, and a function may carry multiple directives. Unique suffixes of state constants are resolved automatically. The kernel enters the function in each state and follows values through returns, port calls, and pure helpers, rejecting:

- a move to a target state not permitted for its source,
- an accepted source state moved by the function without being listed in a directive, and
- an undetermined next state (e.g., arithmetic or dynamic indexing), which leaves the directive unverified.

## Semantic View & `view-diff`

`goscope view` folds the typed AST (not SSA) into a canonical, versioned IR (`IRVersion = 2`) and renders:

1. **Header**: counts of functions, ledger rows, `ledger_warnings=N`, `unknown_effects=N`, and `kernel_violations=N`.
2. **State×Event Matrices**: what the code does when entered in each state, summarizing pure helpers by written states, passthrough (`same`), or `unknown`.
3. **Assumption Ledger**: unclassified calls, port contracts, possible aborts, elided pure leaves with content hashes, and `//goscope:immutable` types.
4. **Per-Function Choreography & Partial-Failure Ledger**: ordered effects with verbatim guards and committed/unknown/undo state on failure.

Inline hazard flags:

- `!UNCHECKED` — failure result is never inspected
- `!SWALLOWED` — function reports success despite the failure
- `!CONTINUES(...)` — further effects commit after the failure
- `!UNDO-WHILE-UNKNOWN` — prerequisites are reversed while the outcome is open

**Path sensitivity.** Guards keep their truth value until a referenced variable is reassigned. Negation, `==`/`!=`, `&&`/`||`, and Boolean locals are tracked so rollback rows never contradict the guards that executed earlier.

**State matrix cells.**

| Cell | Meaning |
| :--- | :--- |
| `StateA` | the function sets this state |
| `same` | it hands on the state it received |
| `unknown` | the next state cannot be determined, or a port chooses it |
| `reject`, `reject(StateA)` | every path returns an error; in the second form, `StateA` was passed to a port first |
| `UNHANDLED`, `UNHANDLED(StateA)` | no guard inspects the state, or no `case` takes it |
| `StateA (declared)` | code does not show a next state; directive names `StateA` |
| `same (declared StateA)`, `unknown (declared StateA)` | code does not bear out its directive |

Alternatives are joined by `|`, and `(default)` marks states handled by a `default` clause.

**Ranked budget allocation.** Output is strictly capped by `-budget`. Space is allocated in priority order: (1) header, matrices, and one-line findings, (2) unknown effects and port contracts, (3) remaining assumptions, and (4) per-function headings, flagged ledger rows, and remaining rows. Every cut section appends an explicit omission count (e.g., `... +24 ledger rows omitted`).

**Structural diff (`goscope view-diff`).** Compares two IRs (matching `IRVersion`) over the union of both sides' scopes. `EMPTY` indicates equal canonical IRs (note: this is not a full proof of behavioral equivalence; refactors that alter IR structure are still reported).

**Model limits.** The ledger assumes one failing operation per path (an undo may also fail), runs loops zero or one time, and assumes port parameters are non-nil. Values outside declared enum constants, concurrency, and crashes between steps are out of scope. State kept in a slice, map, or behind a pointer is `unknown`.

## Reference Example: `examples/pinset`

[`examples/pinset`](examples/pinset/README.md) is the flagship governed application: a 9-state Git mirror promotion tool with a transactional journal, three-valued ref outcomes, reverse-order rollback, fault-injection oracle, and seeded `view-diff` audit.

```sh
goscope check -dir examples/pinset ./...
goscope view -dir examples/pinset -budget 4000 ./...
go test -C examples/pinset ./...
```
