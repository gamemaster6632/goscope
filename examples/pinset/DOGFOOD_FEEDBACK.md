# goscope v0.6 Dogfooding Feedback Log (`examples/pinset`)

`pinset` promotes one tested release across up to eight local Git mirrors and then publishes a manifest that names it. A crash, a timeout or a failed undo can interrupt it at any point, so it has states for doubt and quarantine, a journal, and undo steps that can themselves fail.

This log records what goscope v0.6 (`43ccb6d`) says about that code. **goscope is unchanged in Stage 3A**, and `pinset` is not reshaped to make its ledger look right. When you find something new, log it here before working around it.

`audit/testdata/v06bugs` holds one minimal function per bug. All of them pass `goscope check`. `audit/v06_bugs_test.go` asserts the complete ledger that v0.6 prints for each, so every fix in v0.7 turns a test red.

## Summary

| # | Finding | Effect on the reader | Kind |
| :-- | :-- | :-- | :-- |
| 1 | Effects have no argument identity | hides a leftover effect | soundness |
| 2a | An undo in a forward loop also clears earlier iterations | hides leftover effects | soundness |
| 2b | A correct reverse loop gets a `NONE` row | false alarm | documented 0/1 loop limit |
| 3 | A conditional undo in a callee counts as certain | hides a leftover effect and a failing undo | soundness |
| 4 | A callee that turns Unknown into a state hides it | lists an unknown effect as committed | soundness |
| 5 | After a fault, later calls only succeed | recovery is barely explored | documented single-fault limit |
| 6 | `three_valued` is ignored unless success is called `Done` | hides both failure rows and lists a rejected effect as committed | soundness, fails open |
| 7 | A three-valued undo never fails as compensation | hides a leftover effect | soundness |
| 8 | Callee errors that cannot happen get rows | noise | precision |
| 9 | A callee without an error result has no failures | hides a failed write | soundness |

Fix 1, 2a, 3, 4, 6, 7 and 9 first: there the view says or implies that all is well when it is not.

## Bugs

Rows read `id | committed | unknown | undo`.

### 1. Effects have no argument identity

`Rename(live, backup)`, `Rename(staged, live)`, then `Commit` fails and one `RenameBack(staged, live)` runs. The live file is still in `backup`.

- **v0.6:** `3.E | Store.Rename | - | Store.RenameBack`
- **Expected:** `NONE(Store.Rename)` for the first rename.
- **Where:** `internal/view/exec.go`. `committed` is a set of labels: `union` merges the two renames and `compensate` removes both.

### 2. Loops

**2a.** A forward loop applies step `i`. When that fails it reverts step `i` only and returns, so steps `0..i-1` stay applied.

- **v0.6:** `1.R | Store.Apply (prior iterations) | - | Store.Revert`
- **Expected:** `NONE(Store.Apply (prior iterations))`
- **Where:** `compensate` lets any undo inside any loop (`inLoop > 0`) reverse earlier iterations.

**2b.** A forward loop followed by a complete reverse loop is correct, but the path that runs the reverse loop zero times gives `1.R~2 | Store.Apply (prior iterations) | - | NONE(...)`. This follows from the documented rule that loops run zero or one time. A fix for 2a should not make it worse.

### 3. A conditional undo in a callee counts as certain

The caller renames, `Commit` fails, and the caller calls `undoIf(dirty, st)`, which reverts only if `dirty`.

- **v0.6:** `2.E | Store.Rename | - | Store.RenameBack`, and no other row for that fault.
- **Expected:** one row with the undo and one with `NONE(Store.Rename)`, plus `2.E+E` for the undo failing inside the callee.
- **Where:** `summaryOf` joins `undone` over all paths, so "may undo" becomes "does undo". `operate` tries a second failure only for direct undo ports.

### 4. A callee that turns Unknown into a state hides it

`park` calls a three-valued port and returns `(StateQuarantined, nil)` when the outcome is unknown. Its caller goes on and its next step fails.

- **v0.6:** `2.E | Store.Apply | - | NONE(Store.Apply)`
- **Expected:** a row in which `Store.Apply` is unknown.
- **Where:** `summaryOf` skips paths that had a fault but return no error.

### 5. After a fault, later calls only succeed

After an unknown outcome, a three-valued probe is followed only for `Done`, never for `Rejected`, `Unknown` or an error. If two undos run, there are rows for either one failing but none for both. The README states the single-fault model, so this is a limit rather than a bug. It matters here because recovery code runs only after a fault.

- **Where:** `operate`, below `s.fault != nil`.

### 6. `three_valued` is ignored unless success is called `Done`

A port is declared `three_valued` and returns `ResultCommitted`, `ResultRejected` or `ResultUnknown`. `check` passes and the view still prints `outcome=three_valued`.

- **v0.6:** no `1.R` or `1.U`. Two `exit` rows list `Renamed.Apply` as committed, for the rejected and for the unknown outcome.
- **Expected:** `check` rejects a `three_valued` port whose result type it does not recognize.
- **Where:** `outcomeEnum` in `internal/kernel/rows.go` goes by the suffixes `Done`, `Rejected` and `Unknown`. Nothing compares its answer with the declared contract.

### 7. A three-valued undo never fails as compensation

`Refs.Restore` is an undo that returns an `Outcome`, because a Git timeout during an undo is just as uncertain as during the update.

- **v0.6:** `2.E | Refs.Advance | - | Refs.Restore` is the only row for the failing step.
- **Expected:** two more rows, for the undo being rejected and for it ending unknown.
- **Where:** `operate` tries a failing undo only if it has an error result (`sh.errAt >= 0`).

### 8. Callee errors that cannot happen get rows

`onlyReady` returns an error only in a state that its caller has already ruled out. The ledger still has a row for that error, because it does not follow state values; only the matrix does. The real failure, an unknown `Store.Apply` inside the callee, has no row (bug 4).

### 9. A callee without an error result has no failures

`commitOrPark` handles a failed `Commit` by returning `StateQuarantined`. Its caller's ledger is empty.

- **Where:** `fates` offers a failure only if the call has an error or a three-valued result. `summaryOf` drops the path for the same reason as in bug 4.

## What `pinset` itself shows

Measured with Wave 1, where `revertBatch` and `recoverBatch` are stubs. Measure again after Wave 2.

| Command | Result |
| :-- | :-- |
| `goscope check` | `issues=0`, nothing suppressed |
| `goscope view -budget 40000` | everything fits in 22,779 bytes |
| header | `functions=12/12 failure_rows=41 ledger_warnings=9 unknown_effects=0 kernel_violations=0` |
| `goscope view -budget 4000` | the matrix is complete; 10 pure leaves and most ledger rows are cut, each cut counted |

- **The most important ledger misses the point (4, 8).** `promoteBatch` has 15 rows. 13 are for errors that its callees cannot return there. None is for `Refs.Advance` being rejected or unknown, which is what the function is about.
- **`publishManifest` has the same problem.** Three of its four rows are impossible, and no row shows `Files.Rename` failing.
- **`store` disappears (9).** It saves a session and lands `InDoubt` if that fails. Neither `verifyBatch` nor `promoteBatch` has a row for it.
- **All 9 warnings are false.** `!SWALLOWED` marks every path that lands in `InDoubt` or `Reverting` with a nil error. In this design the state carries the failure. A column with the resulting state would separate these from failures that are really ignored.
- **Journal writes drown the undo column.** An append-only journal is never undone, so 19 of 41 rows have a `Log` entry under `NONE(...)`. A contract kind for writes that need no undo would help.
- **`Dispatch` has no matrix column.** It carries no transition directive on purpose. It switches on the event and never looks at the state, so v0.6 leaves out the one function that shows state by event.
- **The matrix mixes states on the way with states at the end.** For `StatePlanned`, `promoteBatch` shows seven states. It saves `Applying` and `Verifying` before going on, and can never return either. A cell joins what was handed to a port with what is returned (`written` in `internal/kernel/flow.go`), so a reader cannot tell where a session lands. Showing them apart, e.g. `StateCommitted (via StateApplying)`, would help.
- **States returned with an error are lost.** The matrix treats an error as "state unchanged". `pinset` therefore returns `(next, nil)` with a `Cause` for every landing state, and an error only when the caller's state still stands.

## What worked

- The matrix follows states through four levels of calls and pure helpers. No state is missing from the operations implemented so far.
- `check` rejected `Journal` methods called from logic while `internal/domain` was not a pure package. Adding it to `pure_packages` made the domain types subject to the same rules, without any change to them.
- `err-ignored` found a discarded error in the test fakes.

---

## Wave 2 Consolidated Findings (Full Integrated `examples/pinset`)

Measured after merging all four engineers' slices (`internal/domain`, `internal/policy`, `internal/pinset`, `internal/adapter`, `internal/oracle`, `cmd/pinset`, `audit`):

| Command | Result |
| :-- | :-- |
| `goscope check -dir examples/pinset ./...` | `PASS pkgs=9 files=23 suppressed=0 issues=0` |
| `goscope view -dir examples/pinset -budget 60000 ./...` | `functions=17/17 failure_rows=61 ledger_warnings=22 unknown_effects=0 kernel_violations=0` |

### 10. Test-file constants turn a plain string type into an enum and fail production switches (`#28`, `sonnet5.6`)

`domain.OID` is `type OID string` with no constants in `internal/domain`. Defining `const oldOID = domain.OID("...")` inside `internal/policy/policy_test.go` caused two production `switch` statements in `internal/policy/policy.go` (even with `default:`) to fail `[switch-exhaustive] switch on enum OID misses case(s): newOID, oldOID`.

- **Expected:** enum member discovery must inspect only non-test files in the type's declaring package.

### 11. Returning loop branch leaks its effect into loop continuation (`#25` / `#31`, `astra6.3`)

In `undoBatch`, the only `Log.Save` inside the reverse loop is `store(cur, log)` immediately followed by `return cur` on a failed restore — no execution can ever reach the post-loop `Files.Discard` or `OpRollback` append after that save. Yet `goscope view` reports `Log.Save (prior iterations)` as committed on `7.E~{2,3,5}` and `9.E~{2,3,5}`.

- **Root cause:** an effect executed only on a terminating (`return`) branch inside a loop leaks into the loop's continuation summary (`prior iterations`).

### 12. Fault-Injection Oracle vs Ledger Discrepancy Summary (`#30`, `neon-high`)

Running exhaustive single-fault injection across `EvPromote` in `internal/oracle` against `goscope view -json` reported **18 live discrepancies** while `goscope check` passed with `issues=0`:
- `1 × MissingDispatchMatrix`: `Dispatch` handles all 5 sealed events across 9 states yet has zero columns in `STATE_MATRIX`.
- `8 × MissingFailureRow`: neither `promoteBatch` nor `Dispatch` has any row mentioning `Refs.Advance`, `Log.Append`, `Refs.Observe`, or `Files.Rename`, even when real injected faults leave surviving `(op, args)` residue or `OutcomeUnknown`.
- `9 × FalseSwallowed`: explicit non-error landing states (`StateInDoubt`, `StateReverting`) with non-zero `Cause` are all flagged `!SWALLOWED`.

### 13. Seeded `view-diff` Audit (`#34`, `sonnet5.6`)

Planting 5 behavioural defects + 1 cosmetic edit into copies of `examples/pinset` (`audit/seeded_test.go`) showed **`goscope check` catches 0 of 5**, and **`view-diff` raises no risk warning on 3 of 5**:
- **Revert only step `i`** (2 mirrors remain new while reporting rolled back): **silent** (drops `Refs.Advance (prior iterations)` from rows).
- **Restore made conditional (`if i > 0`)** (1 mirror left new): **silent** (ledger, matrix, and effects unchanged).
- **Unknown treated as Done** (keeps advancing mirrors after timeout): **silent** (same `unknown`, same `!SWALLOWED`, no matrix change).
- **Restore dropped** and **Unknown mapped to `(Quarantined, nil)`**: caught.
- **Rename + comment only**: correctly `EMPTY`.

### Top Priorities for `goscope` v0.7

1. **Argument/instance identity + loop-continuation soundness** (Bugs 1, 2a, 11) so partial undos never cancel unrelated effects and terminating loop branches never leak into `(prior iterations)`.
2. **Interprocedural failure, conditional-undo, and `Unknown` propagation** (Bugs 3, 4, 7, 9) so callee failures, conditional compensations, and three-valued undo failures surface in callers.
3. **Fail-closed `three_valued` contract validation & test-constant isolation** (Bugs 6, 10) in `goscope check`.
4. **Landing-state column & risk-delta `view-diff` header** (eliminating false `!SWALLOWED` alarms, separating intermediate saved states from landing states, and flagging "unknown outcome continues" / "undo became conditional").

