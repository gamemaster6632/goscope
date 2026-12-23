# pinset

Reference governed Go application for `goscope`. `pinset` promotes a tested release across up to 8 local Git mirrors (`domain.MaxPins = 8`) and publishes a manifest naming it, using a durable journal and reverse-order rollback to handle crashes, timeouts, and partial failures.

## Lifecycle (9 States)

Defined in [`internal/domain/domain.go`](internal/domain/domain.go) as `PinState`:

- `StateIdle` — no active session
- `StatePlanned` — refs observed, new manifest staged, session saved
- `StateApplying` — advancing mirror refs toward target OID
- `StateVerifying` — confirming mirror state and publishing manifest
- `StateCommitted` — all mirrors and manifest match the promoted release
- `StateReverting` — rolling back mirror refs and manifest in reverse order
- `StateRolledBack` — promotion cleanly reversed
- `StateInDoubt` — evidence is missing; `recover` may still settle the session
- `StateQuarantined` — evidence contradicts the session; requires `abort --ack`

## Governed Layout (`.goscope.json`)

| Package | Role | Allowed Dependencies |
| :--- | :--- | :--- |
| `internal/domain` | `pure_packages` | *(none)* |
| `internal/policy` | `pure_packages` | `internal/domain` |
| `internal/pinset` | `logic_packages` | `internal/domain`, `internal/policy` |
| `internal/adapter` | real Git/FS/lock adapters | `internal/domain` |
| `internal/oracle` | fault-injection ledger oracle | `internal/domain`, `internal/policy`, `internal/pinset` |
| `cmd/pinset` | CLI entrypoint | `internal/domain`, `internal/policy`, `internal/pinset`, `internal/adapter` |

Ports declared in [`.goscope.json`](.goscope.json): `Refs.{Observe,Advance,Restore}`, `Log.{Save,Append,Load}`, and `Files.{Observe,Stage,Discard,Rename,RenameBack}`.

## Inspect with `goscope`

From the repository root:

```sh
goscope check -dir examples/pinset ./...
goscope view -dir examples/pinset -budget 4000 ./...
goscope view -dir examples/pinset -json ./... > pinset-ir.json
```

Run the test suite (including `audit/` regression tests and the fault-injection oracle):

```sh
go test -C examples/pinset ./...
```

## Run the `pinset` CLI

```sh
go run -C examples/pinset ./cmd/pinset help
```

Subcommands:

```text
pinset plan --target <oid> --manifest <file> [--ref refs/pinset/current] [--id <id>] <mirror>...
pinset promote            # move every mirror, then publish the manifest
pinset recover            # settle an interrupted promotion
pinset abort [--ack]      # drop a planned session; --ack clears a quarantined one
pinset status             # show the session and what each mirror holds now
```

Every command accepts `--json`. State is stored under `PINSET_DIR` (defaults to `.pinset`).

Exit codes: `0` ok, `1` error, `2` rolled back, `3` in doubt, `4` quarantined.

See [`DOGFOOD_FEEDBACK.md`](DOGFOOD_FEEDBACK.md) for the consolidated v0.6 dogfooding findings and regression cases in [`audit/`](audit/).
