# goscope

Context-compressed Go impact slicer, Modded-Go consistency gatekeeper, fail-closed logic kernel with a semantic projection viewer, `gopls` refactor bridge, and stdio MCP server.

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
| `goscope view [-budget 4000] [-json] [target/pkgs...]` | Semantic projection of logic code: effect choreography, partial-failure ledger, state×event matrix, assumption ledger (`-json` writes a baseline snapshot) |
| `goscope view-diff [-base HEAD] [-baseline ir.json] [-exit-code] [target/pkgs...]` | Structural semantic diff against a git ref or snapshot; renames, formatting, and comments produce `EMPTY` |
| `goscope rename [-dry] <target> <newName>` | Deterministic multi-file semantic rename via `gopls` with compact summary output (MCP defaults to `dry_run=true`) |
| `goscope build [go build args...]` | Runs `goscope check` across the module and physically blocks `go build` on any violation |
| `goscope toolexec <tool> [args...]` | Compiler hook for `go build -toolexec="goscope toolexec" ./...` |
| `goscope mcp [-dir .]` | Stdio MCP server with workspace snapshot caching (`goscope_api`, `goscope_slice`, `goscope_impact`, `goscope_diff_impact`, `goscope_check`, `goscope_rename`, `goscope_view`, `goscope_view_diff`) |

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
| `no-mutable-global` | Mutable package-level `var` state or side-effecting `var _ = call()` (allows sentinel errors, compiled regexes, `var _ Iface = (*T)(nil)` and proven read-only tables in pure packages) | `//goscope:allow-global: <reason>` |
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

## Logic Kernel

`goscope check` additionally judges the packages listed in `logic_packages` and `pure_packages`. The judgement is a positive allow-list over the typed AST and fails closed: a construct, type, import, or call it does not recognize is a finding with a rewrite hint. These rules cannot be disabled or suppressed, and generated files are not skipped.

```json
{
  "logic_packages": ["internal/order"],
  "pure_packages": ["internal/pricing"],
  "ports": {
    "Stock.Reserve": {"kind": "write", "outcome": "error"},
    "Stock.Release": {"kind": "undo", "compensates": "Stock.Reserve", "idempotent": true},
    "Pay.Charge": {"kind": "external", "outcome": "three_valued"},
    "Orders.Save": {"kind": "write"}
  }
}
```

Entries are module-relative package directories (subpackages included). A port key is `Interface.Method`, or `pkg/dir.Interface.Method` when the name is ambiguous. `kind` is `read`, `write`, `external`, or `undo` (which requires `compensates`); `outcome` is `three_valued` or `error`. A `three_valued` method must return an enum of this module with exactly three constants, whose names end in `Done`, `Rejected`, and `Unknown`, or a struct with one such field; otherwise `check` fails. An interface is a port if a `ports` key names it or it carries `//goscope:port`. A port operation without a contract is listed as `ASSUMED kind=external`.

| Rule ID | Requirement |
| :--- | :--- |
| `logic-kernel` | Value-only code: no pointers, slices, maps, channels, closures, `defer`/`go`/`select`/`goto`/`panic`, `any`, uninitialized `var`, partial struct literals, mutable globals, recursion, or unbounded loops; `switch` on enums and sealed interfaces is exhaustive |
| `logic-fgcbv` | At most one effectful or fallible call per statement, never nested in an expression, condition, return, literal, or argument |
| `logic-effect-row` | No unclassified calls or dynamic dispatch outside declared ports; inferred effects, errors, undos, and state transitions, including those that pure helpers make, stay within the directives |
| `pure-leaf` | Packages in `pure_packages` perform no port calls or external I/O, access no mutable globals and never mutate caller-visible state |

Ports and `context.Context` may only be parameters or method receivers, never stored in data. A slice may be wrapped in an opaque type marked `//goscope:immutable`, which the view reports as an assumption. Optional directives on a logic function:

```go
//goscope:effects Stock.Reserve, Pay.Charge
//goscope:errors ErrDeclined, Stock.Reserve, new
//goscope:transition Draft -> Placed
//goscope:undo Stock.Release
```

`//goscope:transition` takes lists on both sides, and a function may carry several of them. `//goscope:transition Idle, RolledBack -> Audited` allows the move to `StateAudited` from either state; a name may be any suffix that only one constant of the state type has. The gate enters the function once in every state and follows the value to its returns and port calls, also through pure helpers. It reports

- a move to a state that no directive allows for its source,
- a source state that the function accepts and moves although no directive lists it, and
- a next state that it cannot determine, for example one computed by arithmetic or read from a slice, because the directive is then unverified.

Returning an error rejects a state, and handing it on unchanged is not a move.

### Pure math, formatting and lookup tables

The [audiotune Round 2 log](examples/audiotune/DOGFOOD_FEEDBACK.md) records three changes in v0.6.

- **Complex math.** Both package roles accept `math/cmplx`, including `cmplx.Abs`, `cmplx.Phase` and `cmplx.Exp`.
- **Formatting.** A pure leaf may call `fmt.Fprintf`, `fmt.Fprint` or `fmt.Fprintln` with `&b` when `b` is a fresh local `strings.Builder` or `bytes.Buffer`. Start with a zero declaration or an empty literal. Reassignment, other uses of the address, parameters, fields, globals and arbitrary writers fail the proof. The formatted values must be concrete scalars, arrays or structs with verifiable formatting methods. The `err-ignored` rule already permits the discarded write error on these in-memory buffers. That exemption alone never proves purity. Logic packages retain their ordinary effect and FGCBV checks.
- **Lookup tables.** Both `pure-leaf` and `no-mutable-global` accept unexported arrays initialized with literal, constant data, e.g. `var isoFreqs = [3]float64{125, 250, 500}`. Nested arrays work. The proof requires plain arrays of built-in scalar values and rejects raw addresses and defined types that could have pointer methods. A write anywhere in the package, including a range target or increment, taking the address of the array or an element, or slicing at any depth disqualifies the table. Pass the array by value to work on a copy. Use a local constructor for computed tables.

## Semantic View

`goscope view` folds the typed AST (not SSA) into a deterministic IR and prints state×event matrices, then the assumptions relied on (unclassified calls, port contracts, possible aborts, elided pure leaves with content hashes), then, per function, the ordered effects with verbatim guards and a ledger of what is committed, unknown, and compensable if each step fails. Hazards are flagged inline and summarized as `ledger_warnings=N`.

| Flag | Meaning |
| :--- | :--- |
| `!UNCHECKED` | nothing looks at the failure |
| `!SWALLOWED` | the function reports success. Handing back a state that no successful path returns, such as `StateInDoubt`, reports the failure |
| `!CONTINUES(...)` | these effects commit after the failure |
| `!UNKNOWN-IGNORED` | the outcome is unknown, and the function changes more or reports success |
| `!UNDO-WHILE-UNKNOWN` | something is taken back that the unknown operation may rely on |

**Paths.** The ledger lists only paths whose guards agree. A pure condition keeps its truth value until a variable it mentions is reassigned, so no row takes `if p.Audio` before a failure and skips the same test during the rollback. Negation, `==` and `!=`, `&&` and `||`, and Boolean locals such as `needed := p.Audio && p.Admin` are followed. Apart from that, conditions are compared as written and not solved: `n > 5` does not rule out `n < 3`.

**Undos.** An undo cancels only the call it was made for. The two are matched by the forward call's result if the undo receives it, otherwise by parameters of the same name and type, or by position. `RenameBack("staged", "live")` leaves an earlier `Rename("live", "backup")` in place, and the row says `NONE(Rename("live", "backup"))`. What cannot be matched stays `NONE`.

**Loops.** `X (prior iterations)` stands for the `X` calls of all earlier iterations. Only a loop whose undo depends on the loop variable takes them back; undoing the current step does not. An effect on a branch that returns does not count for later iterations.

**Calls.** A logic function is explored again at every call, with the caller's arguments and state. Its failures appear in the caller as `callee > Port`, also when it returns no error, and errors that it cannot return there do not appear. `Undo?` is a compensation that only some paths through the callee run. If paths differ only in what such a callee leaves behind, the ledger keeps the one that leaves least and one that leaves everything any of them does. `=> StateX` names the state handed back when the return statement does not.

**States.** A matrix cell says what the code does when the function is entered in that state, no matter which function writes the next one. A call to a pure helper is summarized by the states it can write, by whether it hands on the one it was given, and by whether that can be determined at all.

| Cell | Meaning |
| :--- | :--- |
| `StateA` | the function sets this state |
| `same` | it hands on the state it received |
| `unknown` | the next state cannot be determined, or a port chooses it |
| `reject`, `reject(StateA)` | every path returns an error; in the second form, `StateA` was passed to a port before that |
| `UNHANDLED`, `UNHANDLED(StateA)` | no guard looks at the state, or no `case` takes it |
| `StateA (via StateB)` | it returns `StateA`; `StateB` was only passed to a port on the way |
| `StateA (declared)` | the code does not show a next state; the directive names `StateA` |
| `same (declared StateA)`, `unknown (declared StateA)` | the code does not bear out its directive |

Alternatives are joined by `|`, and `(default)` marks a state that a `default` clause takes. A directive never replaces what the code does. A function that switches on a sealed event gets one column per variant. It needs no directive and no look at the state if it calls a function that has a column.

**Budget.** Output is capped by `-budget`. If it does not fit, space goes first to the header, the matrices, and the findings that take one line, then to unknown effects and port contracts, then to the other assumptions, and only then to the functions: their headings, flagged ledger rows, and last everything else. A section that is cut ends with a count such as `... +24 ledger rows omitted`.

`goscope view-diff` compares two IRs built over the union of both sides' scopes. `EMPTY` means the IRs are equal. That is not a proof of behavioural equivalence, and a structural refactoring is reported even when it preserves behaviour. If anything changed, the report starts with at most 12 risks: compensation lost or made conditional, unknown outcomes ignored, no longer tracked, or landing in another state, and effects that are newly left behind. They point into the full diff and are not a verdict; `RISK none found` covers only these kinds.

Limits of the model: the ledger assumes one failing operation per path (an undo may also fail) and non-nil port parameters. After a failure, everything but undos succeeds, so a second probe that also times out has no row. A loop is explored as one iteration after any number of earlier ones, or as none, so a complete rollback loop also gets a row in which it does not run. Neither it nor the matrices cover values outside the declared constants of an enum, concurrency, or crashes between steps. A state kept in a slice, a map, or behind a pointer is `unknown`.
