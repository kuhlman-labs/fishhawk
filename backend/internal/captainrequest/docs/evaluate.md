# Captain-request evaluator: hooks, cascade and sweep

`evaluate.go` retires captain requests whose declared predicate became true ([ADR-159](../../../../docs/adr/159-captain-requests.md) D4 Evaluation, #5935). The package contract is [`../README.md`](../README.md); `Retire` and its `Recheck` contract are in [`terminal.md`](terminal.md), the raise in [`raise.md`](raise.md).

## The rule

The evaluator never decides a retirement. It selects **candidates** and calls `Desk.Retire` with a `Recheck` that wraps the predicate's source (`predicates.go`). Retire's chain check and that `Recheck`, both under the request lock, remain the only admission controls. Unknown or unreadable evidence never retires, a revived run never reopens a retired request (no path appends anything for a closed request), and **blocks are never read**: only `retire_when` retires.

## API

`NewEvaluator(desk, EvaluatorOptions{Logger, Now})` builds the evaluator and installs its post-commit request-terminal observer on `desk`. A nil `Now` uses the Desk's clock. Build **one** Desk per process and one Evaluator on it: a second Desk without an Evaluator fires no cascade (the sweep still retires its dependents within one interval).

| Entry point | Called by | Predicates |
|---|---|---|
| `OnRunTerminal(ctx, runID)` | the run-terminal observer (slice 2: `run.AddRunTerminalObserver` through `InstallRetirementHooks`) | `run_terminal`, `run_merged` |
| `OnMergeEvidence(ctx, runID)` | the server, after each successful `pr_merged`, `post_merge_observed` or `merge_observation_recorded` append (slice 2) | `run_merged` |
| `OnCampaignTerminal(ctx, campaignID)` | the campaign-terminal observer (slice 2) | `campaign_terminal` |
| `onRequestTerminal` (unexported) | the Desk, after a terminal transaction committed | `request_closed` |
| `Sweep(ctx)` / `RunSweeper(ctx)` | fishhawkd, every `Limits.SweepInterval` (slice 2) | all five |

## Bounded hooks (approval condition C4)

Every hook entry point:

- detaches from the caller's cancellation (`context.WithoutCancel`) and runs under ONE total deadline, `Limits.HookTimeout` (2 s). A cascade link reuses its parent's context, so a chain of cascades shares that deadline instead of stacking new ones;
- recovers a panic and logs it at WARN;
- returns nothing: an error never reaches the transition caller. `ErrClosed` and a predicate that does not hold are benign no-ops; every other error, a failed candidate read included, is logged at WARN and swallowed, and the sweep repairs.

**Partial `Limits`.** `NewDesk` replaces `Limits` with `DefaultLimits()` only when the whole struct is zero. `NewEvaluator` therefore resolves `HookTimeout`, `SweepBatch` and `SweepInterval` on their own: each non-positive value falls back to its `DefaultLimits()` value. Without that, a zero would give every hook an already-expired context, make `Sweep` read `LIMIT 0` and index an empty batch, and make `RunSweeper`'s `time.NewTicker` panic outside any `recover`.

**Hook cost.** Candidate selection reads `captain_request_raised` entries on the global chain (`run_id IS NULL`, the category index) with the sweep's **no-terminal-entry anti-join**, and matches the predicate AND the ref in SQL by JSONB containment (`payload->'retire_when' @> [{"predicate": …, "ref": …}]`). The `uuid.Parse` / `ParseID` comparison is the final Go filter. So the **candidates**, and the `Retire` calls a hook makes, are bounded by the open requests naming that ref; a closed request is never a candidate. The **rows scanned** are not: no index covers `payload->'retire_when'` or the anti-join's `(kind, number)` terminal lookup, so each selector reads every global-chain `captain_request_raised` entry in every account, open or closed, through the category index (`audit_entries_category_idx`) and applies the containment and the anti-join as filters. Rows read per hook therefore grow with total raised history, and `OnRunTerminal` runs two such scans (`run_terminal`, `run_merged`) synchronously on every terminal `TransitionRun`. At human-scale volumes this is accepted; the `HookTimeout` deadline bounds the latency either way, and an index on the raised entries is the first officer's call (approval condition C11). `Raise` stores run and campaign refs in canonical lower-case form (`canonicalizeUUIDRefs`), so the containment on `uuid.UUID.String()` matches every raise whatever case the raiser used. An entry written by any other path with a non-canonical ref is still retired by the sweep.

Hooks run synchronously, post-commit, on the caller's goroutine (the `run.TerminalRunObserver` contract): at most `HookTimeout` of added latency per transition.

## Evidence (approval condition C8)

| Predicate | Evidence |
|---|---|
| `run_merged` | the sequence of the run's first own-chain entry in `audit.MergeEvidenceCategories()` |
| `request_closed` | the sequence of the other request's first terminal entry |
| `run_terminal`, `campaign_terminal` | the observed state and the observation time (the evaluator clock, read under the request lock) |
| `expires_at` | observed state `expired` and the observation time |

D4 names two evidence forms: "the audit sequence of the triggering entry, or for the sweep the observed state and when it was observed". On the `run_terminal` and `campaign_terminal` **hook** paths this package applies D4's sweep form, because `TransitionRun` and `TransitionCampaign` append no audit entry to cite. This is an **interpretation of D4**, recorded here; `run_merged` and `request_closed` always cite audit sequences.

**Accepted residual (approval condition C7 c).** Two readers decide `run_merged`: this package's `sourceRunMerged` and `server.runPRObservablyMerged`. They share one category list, `audit.MergeEvidenceCategories()`. `mergeoutcome/ticker.go` keeps its own copy, left as is; the first officer files the follow-up.

## Cascade order (D4 Cascade)

1. A terminal operation (`Answer`, `Withdraw`, `Dismiss`, `Retire`) or a superseding `Raise` commits its own transaction.
2. Only then does the Desk fire its observer (`notifyTerminal`), on the caller's goroutine. The closing transaction's locks are already released.
3. `onRequestTerminal` selects open requests in the closed request's **account AND repository** (in SQL) whose `request_closed` ref, after `ParseID`, names the closed ID (approval condition C5). A request in another account with the same `D<n>` is never a candidate.
4. Each candidate is retired in its OWN `Desk.Retire` transaction, taking only that request's lock. Its own commit fires the observer again, so chains cascade. The context carries the depth; at `maxCascadeDepth` (16) the cascade stops with a WARN. Requests form a DAG (a `request_closed` ref must already exist at raise), so the cap is defence in depth.

Because the cascade runs after commit, it never holds the closing request's lock, the alloc lock or the partition lock while it waits for a dependent's lock: the lock order in [`terminal.md`](terminal.md) is never inverted. `TestEvaluator_NoDeadlock_SupersedeRaceWithCascade` decides this.

## Sweep

`Sweep(ctx)` returns `SweepResult{Examined, Retired, Errors}` and an error only when the candidate read fails. It reads, as cross-account system work (no tenant GUC, `postgres/tenant.go`), raised entries with a non-empty `retire_when` and no terminal entry, ordered by sequence after an in-memory cursor, `LIMIT Limits.SweepBatch` (200). For each candidate it calls `Retire` once per declared predicate, in declaration order, until one retires. `Errors` counts failed `Retire` calls (a closed request and a predicate that does not hold are not failures). Each retirement runs in Retire's own tenant transaction.

The cursor advances to the last examined sequence; a short batch wraps it to 0. Sweeps are serialized by a mutex. `RunSweeper(ctx)` ticks every `Limits.SweepInterval` (5 min) until `ctx` is done, and logs a failed or panicking sweep at WARN.

**Bounded `Retire` calls.** The sweep runs on the process context, but each of its `Retire` calls runs under its own `Limits.HookTimeout` deadline. `Retire` waits on the request's advisory lock with no lock or statement timeout of its own, so without this a request lock held by a stuck transaction would stall the sweeper (the repair path for every missed hook, and the only path for `expires_at`) until shutdown. With it, a held lock costs one sweep at most `HookTimeout` per declared predicate of that request; the call counts in `Errors`, and a later sweep retires the request once the lock is free. Hooks pass no per-call deadline: their one total deadline already bounds every call. The candidate read takes no advisory lock and is unbounded.

**Sweep latency bound.** A predicate that became true with no hook firing (a missed transition, an `expires_at`, a raise that committed after the transition) is retired within **ceil(open-with-predicates / SweepBatch) × SweepInterval**, plus one interval for the cycle in flight.

The read relies on the runtime role bypassing RLS (`postgres/tenant.go`); under a non-bypass role it sees only untenanted rows, the existing #1830 follow-up.

## Revival

A retired request stays retired. A run revived to `running` and failed again fires the hook, but the request is no longer a candidate (the anti-join) and `Retire`'s chain check would refuse it anyway: one retired entry, nothing else appended.

## Stale (display only)

`Request.Stale(now, staleAge)` and `Row.Stale(now, staleAge)` report an open request raised **more than** `staleAge` before `now`. No state, column or chain entry carries it, and nothing retires a request for being stale. Listings (#5934, #5936) compute it with `Limits.StaleAge`.

## Controls

Each mutation below was applied to the control's body or call site, the named test was run and observed RED, and the file was restored byte-identical (checked with `cmp`). Race tests ran with `-race`.

| Control | Test | Mutation → observed |
|---|---|---|
| post-commit fire in `closeLocked` | `TestEvaluator_CascadeOnAnswer`, `TestEvaluator_CascadeChains` | delete the `notifyTerminal` call → R2 stays open → RED |
| post-commit fire in `Raise` | `TestEvaluator_CascadeOnSupersession` | delete the call → R2 stays open → RED |
| observer fires after commit only | `TestDesk_TerminalObserverFiresAfterCommit` | fire inside the transaction → the observer's pool read sees the request open → RED |
| cascade outside the closing transaction | `TestEvaluator_NoDeadlock_SupersedeRaceWithCascade` | fire the cascade inside the transaction of A-prime → hang (deadline): A' did not return within 5 s (HookTimeout 10 s) → RED |
| exactly one terminal entry under load | `TestEvaluator_ConcurrentSupersedeAnswerCascade` (load variant; HookTimeout 10 s, 5 s completion deadline per iteration) | fire the cascade inside `closeLocked`'s transaction → "iteration 1: the operations did not return within 5s (HookTimeout 10s)" → RED; fire it inside `Raise`'s transaction → GREEN: the operations' overlap is not forced, so this test does not decide deadlock freedom; the deterministic test above does |
| cascade account and repository scope (C5) | `TestEvaluator_CascadeIgnoresOtherAccountSameID` | drop the account/repository predicate → Retire called for B's request (count 1) → RED |
| cascade repository arm alone (C5) | `TestEvaluator_CascadeIgnoresOtherRepositorySameAccount` | replace only `r.payload->>'repository' = $3` with `$3::text IS NOT NULL` → "closing o/r's D1 passed o/other's D2 to Retire 1 times, want 0" → RED |
| cascade parsed-ref filter (final Go filter) | `TestEvaluator_Cascade*` | admit any `request_closed` ref → GREEN: unverifiable, because the SQL containment on the canonical ID text already selects only that ref; kept as defence in depth |
| cascade depth cap | `TestEvaluator_CascadeDepthCap` | raise the cap → Retire called past it → RED |
| no-terminal anti-join (C4) | `TestEvaluator_HookSkipsClosedRequests` | drop `NOT EXISTS` → Retire called for an answered request → RED |
| ref matched in SQL (C4) | `TestEvaluator_HookSelectsByRefInSQL` | containment key without the ref → 2 candidates → RED |
| hook detached from caller cancellation (C4) | `TestEvaluator_HookDetachedBoundedAndRecovers` | drop `WithoutCancel` → a cancelled caller retires nothing → RED |
| hook total deadline (C4) | `TestEvaluator_HookDetachedBoundedAndRecovers` | drop the timeout → Retire's context has no deadline → RED |
| hook panic recovery (C4) | `TestEvaluator_HookDetachedBoundedAndRecovers` | drop the `recover` → the test panics → RED |
| hook bounded while blocked (C4) | `TestEvaluator_HeldRequestLockIsBounded` (hook arm) | `WithCancel` for the hook's `WithTimeout` in `guard` → "OnRunTerminal did not return within 3.3s while the request lock was held (HookTimeout 300ms)" → RED (and `TestEvaluator_HookDetachedBoundedAndRecovers`: no deadline → RED) |
| sweep `Retire` per-call deadline | `TestEvaluator_HeldRequestLockIsBounded` (sweep arm) | pass `0` for the sweep's call timeout → "Sweep did not return within 3.3s while the request lock was held" → RED |
| hook candidate-read failure WARN | `TestEvaluator_HookCandidateReadFailureWarns` | delete the WARN in `evaluateUUID`'s read-failure arm → `campaign_terminal: log = ""` → RED; the same in `onRequestTerminal` → `request_closed: log = ""` → RED |
| partial `Limits` fallbacks | `TestEvaluator_PartialLimitsFallBackToDefaults` | drop the `HookTimeout` fallback → hook sub-test "D1 state = open, want retired" → RED; drop the `SweepBatch` fallback → "Sweep panicked: runtime error: index out of range [-1]" → RED; drop the `SweepInterval` fallback → "RunSweeper panicked: non-positive interval for NewTicker" → RED |
| later predicates in declaration order | `TestEvaluator_SweepTriesEachPredicateInOrder`, `TestEvaluator_HookMatchesALaterPredicate` | `return` after a failing `Retire` → `first_fails` "Retired:0 Errors:1" → RED; `return` after a non-holding one → `first_does_not_hold` "Retired:0" → RED; `return` at the first predicate `match` rejects → the hook leaves D1 open → RED |
| untenanted partition (nil account) | `TestEvaluator_UntenantedHookAndCascade` | `= $2` in `runStateSQL` → the untenanted raise is refused "reference not found: run" → RED; `= $2` in `cascadeCandidatesSQL` → "untenanted D3 retired entries [], want one with request_closed" → RED; `=` in the anti-join's account match → "Retire called 2 times for the untenanted request, want 1" → RED |
| hook selects each predicate | `TestEvaluator_OnRunTerminal_RetiresRunTerminal` | `OnRunTerminal` skips `run_terminal` → open → RED |
| canonical UUID refs at raise | `TestEvaluator_OnRunTerminal_RetiresRunTerminal` | skip `canonicalizeUUIDRefs` → the upper-case ref is stored → RED |
| sweep evaluates run predicates | `TestEvaluator_SweepCatchesTransitionWhenHookDisabled` | sweep only `expires_at`/`request_closed` → open → RED |
| sweep `LIMIT` | `TestEvaluator_SweepIsBoundedAndCycles` (bounded) | lift the limit → 5 retired in one sweep → RED |
| sweep cursor | `TestEvaluator_SweepIsBoundedAndCycles` (cycles) | never advance → the 3 later requests stay open → RED |
| unknown evidence retires nothing | `TestEvaluator_UnreadableEvidenceRetiresNothing` | slice 0's source control (`predicates.go`) |
| `run_merged` needs merge evidence | `TestEvaluator_RunMergedIgnoresSucceededWithoutEvidence` | slice 0's source control (`predicates.go`) |
| revival never reopens | `TestEvaluator_RevivedRunLeavesRequestRetired` | delete the `!r.Open()` refusal in `closeLocked` → 2 retired entries → RED (no control in this change can reopen) |
| stale strictly after `StaleAge` | `TestEvaluator_BlocksOnlyStaysOpenAndBecomesStale` | `>` to `>=` → the boundary is stale → RED |
| `HookTimeout`, `SweepBatch` defaults | `TestDefaultLimits` | drift a default → RED |
| `InstallRetirementHooks` arms | `TestInstallRetirementHooks_EndToEnd` | observed: the run arm's `OnRunTerminal` call replaced with `_ = r` → "D1 state = open, want retired" → RED; the campaign arm's `OnCampaignTerminal` call replaced with `_ = c` → "D2 state = open, want retired" → RED |
| server merge-evidence notify sites | `TestMergeEvidenceAppend_NotifiesCaptainRequestRetirer` | observed, at each of `writePRMergedAudit`, `writePostMergeObservedAudit` and `appendMergeObservation`: delete the notify → that site's `success` sub-test "OnMergeEvidence calls = [], want exactly [<run>]" → RED; notify also on the append-failure path (before the error check) → that site's `append_fails` sub-test "OnMergeEvidence calls after a failed append = [<run>], want none" → RED |
| fishhawkd wiring | `TestServeGo_WiresCaptainRequestRetirement` | observed: delete `InstallRetirementHooks` → "runServe does not call captainrequest.InstallRetirementHooks" → RED; delete the `CaptainRequestRetirer` assignment → "runServe does not assign cfg.CaptainRequestRetirer" → RED; delete `go RunSweeper` → "runServe has no `go captainRequestEvaluator.RunSweeper(ctx)`" → RED; add a second `NewDesk` → "runServe has 2 captainrequest.NewDesk calls, want exactly 1" → RED |
