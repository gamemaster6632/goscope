# goscope v0.5 and v0.6 Dogfooding Feedback Log (`examples/audiotune`)

Built a real Windows audio-quality auditing, reversible tuning, and pure-Go DSP tool (`audiotune`) under `goscope` v0.5 (`logic_packages: ["internal/tuner"]`, `pure_packages: ["internal/policy", "internal/dsp"]`).

This log records the findings from two rounds of development and their status in v0.6.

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

These measurements use the original example at `419e138`, before the Round 2 expansion. On that revision v0.5 prints 81 rows for `Optimize`. The earlier development run recorded 66.

| Finding | v0.5 | v0.6 |
| :-- | :-- | :-- |
| 1. State written by a pure leaf, directive narrowed to `Idle -> Audited` | `StateRolledBack \| same`, no finding | `StateRolledBack \| StateAudited`; `goscope check` reports `Audit accepts undeclared source state StateRolledBack and moves it to StateAudited` |
| 2. Repeated guards in `Optimize` | 81 ledger rows, 6 of them a false `NONE(AudioSettings.Apply)` | 31 rows, none false |
| 3. `-budget 20000` | matrix and assumptions missing, 97 lines omitted | the whole view fits (14,167 bytes instead of 26,800) |
| 3. `-budget 4000` | matrix and assumptions missing | matrix and assumptions complete, cuts in the ledgers counted in place |
| 4. Multi-source transitions | undocumented | described in the README |

---

## Round 2 Dogfooding: Full DSP Engine, Equalizer APO Formatter & Transactional EQ Export

Expanded `examples/audiotune` with RBJ biquad topologies (`PK`/`LSC`/`HSC`/`HP`), analytic complex transfer-function evaluation `H(e^{jw})`, exact frequency-domain peak-gain preamp sweeps, ITU-R BS.1770-4 K-weighting + gated LUFS, a 4x oversampled 12-tap Kaiser-sinc True-Peak detector (`[4][12]float64`), high-pass TPDF noise-shaped dither, Equalizer APO / Bode formatters in `internal/policy`, and a transactional `tuner.ExportEQProfile` workflow with `EQConfigStore.{Save,Verify,Delete}`.

### 7. Resolved — complex math
- **Where**: `internal/kernel/classify.go` (`pureStdlib`)
- **What happened**:
  Implementing analytic transfer-function evaluation `H(e^{jw})` in `internal/dsp` (a `pure_packages` leaf), Go's `complex`, `real`, and `imag` builtins are on the pure allow-list, yet `math/cmplx` (`cmplx.Abs`, `cmplx.Phase`, `cmplx.Exp`) is **not** in `pureStdlib`. We wrote explicit `(re, im)` scalar complex multiplication/division using `math.Hypot` and `math.Atan2`.
- **Resolution** — v0.6 admits `math/cmplx` in both roles. The tests exercise `Abs`, `Phase` and `Exp`, and `dsp.EvalBiquad` now uses the first two directly.

### 8. Resolved — formatting to a local buffer
- **Where** — `internal/kernel/pure.go` and `internal/guard/rules.go`
- **What happened**:
  While `strings.Builder` and `fmt.Sprintf` are allowed in `pure_packages`, `fmt.Fprintf` is excluded (because its first parameter is `io.Writer`), even when the concrete receiver is a local `&strings.Builder`. Writing `FormatEqualizerAPO` and `FormatBodeTable` required `b.WriteString(fmt.Sprintf(...))` instead of `fmt.Fprintf(&b, ...)`.
- **Resolution** — both formatters now call `fmt.Fprintf(&b, ...)` directly. The same rule admits `Fprint` and `Fprintln` with a fresh local `strings.Builder` or `bytes.Buffer`, concrete value arguments and verified formatting methods. The guard already accepts the ignored write error for these buffers. Passing `&b` to a helper such as `writeAPOFilterLine` or writing through a builder parameter still fails `pure-leaf`. Returning a formatted string from a helper works. Logic packages retain their effect and FGCBV checks.

### 9. Resolved — fixed-size lookup tables
- **Where**: `internal/kernel/pure.go` (global `var` check)
- **What happened**:
  Go lacks `const` arrays, and `pure_packages` rightly forbids reading package-level `var`s (`pure function reads or writes global`). For fixed DSP tables like the 10-band ISO frequencies (`[10]float64`) and the 4-phase 12-tap Kaiser-sinc kernel (`[4][12]float64`), we constructed arrays locally inside pure functions (`TruePeakKernel4x()` returning `[4][12]float64` by value so callers compute once and pass the fixed array per sample).
- **Observation / Suggestion**:
  Fixed-size Go arrays `[12]float64` and `[4][12]float64` passed by value worked **with zero issues and zero slice allocations** in `pure_packages`! That is a genuine win. Optionally, an explicit `//goscope:const` (or read-only array-literal check) for package-level fixed arrays would avoid recomputing static tables inside pure leaves.
- **Resolution** — `isoFreqs` is now a package-level `[10]float64`. Both `pure-leaf` and `no-mutable-global` check the entire package for writes, address-taking and slices. Only unexported, literal-initialized arrays of built-in scalar constants qualify, including nested arrays. Defined types can have implicit pointer-receiver calls, so they fail closed. The computed `TruePeakKernel4x` remains a local value passed by copy.

### 10. [Real Win] Clean 5-row Transactional Ledger + Explicit-Zero Catch in `ExportEQProfile`
- `goscope check` immediately caught `internal/tuner/workflow.go:184 [logic-kernel] uninitialized var empty is an implicit zero value (initialize it)` when writing `ExportEQProfile`, pushing us to use an explicit pure constructor `policy.NewEQExportResult(...)`.
- In `goscope view`, `ExportEQProfile` produced a crystal-clear 5-row partial-failure ledger (`1.E`, `2.E`, `2.E+E`, `4.E`, `exit`) proving that both `EQConfigStore.Verify` I/O errors and content-mismatch exits (`ErrEQVerifyFailed`) invoke `EQConfigStore.Delete(path)` with `ledger_warnings=0`, `unknown_effects=0`, and `kernel_violations=0`.
- **Minor ledger display note**: on the `exit` row (`ErrEQVerifyFailed`), the `committed` column renders `-` while `undo` shows `EQConfigStore.Delete` (because `EQConfigStore.Delete` already ran and canceled `EQConfigStore.Save` before returning `ErrEQVerifyFailed`), whereas `2.E` shows `committed=EQConfigStore.Save | undo=EQConfigStore.Delete`. Both are sound, though visually slightly asymmetric when comparing an error-return undo (`2.E`) against a post-read boolean-guard undo (`exit`).
- **Earlier three-row version** — the sibling workflow had `1.E`, `2.E` and `2.E+E`. Its ledger showed `EQConfigStore.Delete` compensating `Save` on a verification error and `NONE(EQConfigStore.Save)` if compensation failed, with zero warnings or unknown effects. The integrated workflow retains those paths and adds the content-mismatch cases.

### 11. Other Round 2 results

- The sibling implementation passed the pure checks with Butterworth HPF, low and high shelves, scalar `Hypot`, `Atan2`, `Exp`, `Log` and `Tan`, a modified Bessel `I0` Kaiser window and a `[4][12]float64` polyphase detector. Its high-pass TPDF step threaded `seed` and the previous uniform sample through the return values. The integrated version carries both in `HPDFState`.
- `switch-exhaustive` caught two uses of `default` for `domain.FilterPeaking` in the sibling's `dsp.FilterCoeffs` and `policy.apoFilterCode`. Explicit cases protect against silent fallback when another filter topology is added.
- The integrated Bode display plots net gain alongside frequency, cascade gain, net gain and phase. Both PCM widths round-trip, and the extensible reader checks the entire PCM GUID. The 48 kHz tests cover all ten BS.1770-4 coefficients within `1e-6` and the dither test checks lag-one correlation near `-0.5`.

### Integrated measurements

Both `goscope check` runs report `issues=0`. With `-budget 20000` the example renders in 18,355 bytes with `functions=4/4`, `failure_rows=41`, `ledger_warnings=0`, `unknown_effects=0` and `kernel_violations=0`. The entire `STATE_MATRIX` and `ASSUMPTIONS` fit. At 4,000 bytes the expanded example keeps the matrix and port contracts and counts omitted pure leaves. At 8,000 bytes all assumptions fit again.
