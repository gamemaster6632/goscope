# goscope v0.5 Dogfooding Feedback Log (`examples/audiotune`)

Built a real Windows audio-quality auditing, reversible tuning, and pure-Go DSP tool (`audiotune`) under `goscope` v0.5 (`logic_packages: ["internal/tuner"]`, `pure_packages: ["internal/policy", "internal/dsp"]`).

Below are every genuine bug, friction point, and win encountered during actual development — **not synthetic benchmarks**.

---

## P0: Real Bugs Discovered in `goscope` v0.5

### 1. [Soundness Bug] `STATE_MATRIX` silently lies `same` when a pure leaf mutates state
- **Where**: `internal/view/matrix.go` (`cell()`), `internal/view/exec.go`
- **What happened**:
  `tuner.Audit` delegates state transition to pure leaf `policy.MarkAudited(s, snap, plan)` (which sets `next.State = domain.StateAudited`).
  When we changed `Audit` to accept `case domain.StateIdle, domain.StateRolledBack:` while its directive still said `//goscope:transition Idle -> Audited`:
  - `exec.go` did not trace `next.State = domain.StateAudited` inside `policy.MarkAudited`, so `p.written` was empty.
  - `matrix.go` fell back to the directive for `StateIdle` (`StateAudited`), and for `StateRolledBack` fell into `default: out = cellSame`, rendering:
    ```text
    StateRolledBack | same | reject | reject
    ```
  - **Neither `goscope check` nor `goscope view` flagged the mismatch**, so the viewer actively misled the reader into thinking `Audit(RolledBack)` leaves state unchanged when it actually transitions to `StateAudited`.
- **Suggested fix (v0.6)**:
  1. Summarize returned state-enum writes of `pure_packages` helpers (e.g. `MarkAudited` returns `StateAudited`) and propagate them into `p.written` during `exec.go` / `kernel` transition checking.
  2. Never silently print `same` when a logic function returns the result of an un-summarized pure leaf modifying the state carrier — emit `unknown(pure)` or verify against `//goscope:transition`.

### 2. [Usability / Precision Bug] Path-insensitive repeated-guard explosion in Partial-Failure Ledger
- **Where**: `internal/view/exec.go`
- **What happened**:
  In `tuner.Optimize`, the immutable guard `if s.Plan.NeedsAudioPatch` appears twice: once before `audio.Apply(...)` and once inside rollback before `audio.Restore(...)`.
  Because `exec.go` forks every `if` independently without remembering already-assumed pure boolean guards on the current path, it explored **infeasible paths** where `s.Plan.NeedsAudioPatch == true` at step 2 AND `s.Plan.NeedsAudioPatch == false` at step 5:
  ```text
  4.R~2 | PowerSettings.Apply | [unless s.Plan.NeedsAudioPatch]; Backup.Delete(backupID); return s, ErrPowerRejected | Backup.Save,AudioSettings.Apply | - | Backup.Delete; NONE(AudioSettings.Apply)
  4.R~3 | PowerSettings.Apply | [when s.Plan.NeedsAudioPatch]; AudioSettings.Restore(s.Snapshot); Backup.Delete(backupID); return s, ErrPowerRejected | Backup.Save | - | AudioSettings.Restore,Backup.Delete
  ```
  Consequences:
  - `Optimize`'s ledger exploded from ~12 real rows to **66 rows** (`7.E~1..16`, `7.E+E~1..12`, `exit~1..9`).
  - Emitted **false-positive `NONE(AudioSettings.Apply)`** on impossible paths, undermining the "3-second visual bug check" promise.
- **Suggested fix (v0.6)**:
  Because `logic_packages` already enforces value-only / zero-aliasing semantics, `pstate` can maintain a lightweight `assumed map[string]bool` keyed by canonical pure guard expression (invalidated only if any identifier referenced by that guard is reassigned). No SMT solver required — pure syntactic path-condition memoization eliminates 100% of these infeasible Cartesian rows.

---

## P1: High-Value UX Improvements

### 3. [Budget Priority] Large ledgers silently truncate `ASSUMPTIONS` and `STATE_MATRIX`
- **Where**: `internal/view/render.go`
- **What happened**:
  At `-budget 20000`, the 66-row ledger of `Optimize` consumed the budget and truncated the bottom of `== ASSUMPTIONS` (hiding `assumed immutable: internal/domain.EndpointList` and part of `elided pure leaves`).
- **Suggested fix (v0.6)**:
  Reserve budget (or emit first) for the high-trust summary blocks: header -> `STATE_MATRIX` -> `ASSUMPTIONS` (unknown effects, assumed immutable, unverified leaves) -> per-function choreography & ledgers. Safety assumptions should never be the first thing dropped when truncated.

### 4. [Config / Directive] `//goscope:transition` multi-source syntax works (`Idle, RolledBack -> Audited`) but isn't documented
- **Where**: `README.md`
- **What happened**:
  `//goscope:transition Idle, RolledBack -> Audited` worked cleanly, which was great, though `README.md` only shows single-source `Draft -> Placed`. Worth documenting explicitly.

---

## P2: Ergonomics & Real-World Wins

### 5. [Real Win] "Correctness by Inspection" ACTUALLY caught 2 real bugs in 3 seconds with zero mocks
1. Looking at `goscope view`'s ledger for `Optimize`, we immediately spotted `NONE(Backup.Save)` on `7.E` (`verifier.Check()` failure) and `exit:123` (`ErrVerifyRegressed`) — we had restored Audio and Power settings, **but forgotten `backup.Delete(backupID)`**!
2. Looking at `STATE_MATRIX`, we immediately saw `StateRolledBack | reject | reject | reject` — a dead-end state where a user could never re-audit after rollback.
3. `goscope check` also caught 2 real `[err-ignored]` `_ = f.Close()` bugs in imperative `internal/wavio/wavio.go`, pushing us to use `errors.Join(err, f.Close())`.

### 6. [Positive Surprise] Pure-leaf DSP math + `//goscope:immutable` worked out of the box
- Real floating-point DSP (`math.Pow`, `math.Cos`, `math.Sin`, `math.Log10`, `math.Abs`, `math.Tanh`, 64-bit LCG TPDF dither) in `pure_packages` passed `goscope check` on the very first run with zero false positives.
- Wrapping `[]EndpointSummary` in an opaque `//goscope:immutable` `domain.EndpointList` kept the logic kernel completely slice-free and showed up cleanly in `ASSUMPTIONS`.
- **Minor ergonomic note**: `struct-missing-field` in production `cmd/` code makes constructing initial zero-state nested structs (`domain.Session`) verbose unless you provide `domain.NewIdleSession(...)` constructors — actually a healthy Go pattern, worth noting as a best practice in docs.

---

## Status in v0.6

Measured with both versions on this example as committed (v0.5 prints 81 rows for `Optimize` here, not the 66 noted above).

| Finding | v0.5 | v0.6 |
| :-- | :-- | :-- |
| 1. State written by a pure leaf, directive narrowed to `Idle -> Audited` | `StateRolledBack \| same`, no finding | `StateRolledBack \| StateAudited`; `goscope check` reports `Audit accepts undeclared source state StateRolledBack and moves it to StateAudited` |
| 2. Repeated guards in `Optimize` | 81 ledger rows, 6 of them a false `NONE(AudioSettings.Apply)` | 31 rows, none false |
| 3. `-budget 20000` | matrix and assumptions missing, 97 lines omitted | the whole view fits (14,167 bytes instead of 26,800) |
| 3. `-budget 4000` | matrix and assumptions missing | matrix and assumptions complete, cuts in the ledgers counted in place |
| 4. Multi-source transitions | undocumented | described in the README |
