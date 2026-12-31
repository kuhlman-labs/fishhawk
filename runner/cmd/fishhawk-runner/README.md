# runner/cmd/fishhawk-runner

The runner binary entrypoint: flag parsing in `flags.go`, stage dispatch in `main.go`. Operator-facing inputs and the action contract are in `runner/README.md`; this file covers `main.go`-level mechanics.

## `--no-pr` contract (E22.8 / #406, scoped by [#2691](https://github.com/kuhlman-labs/fishhawk/issues/2691))

`--no-pr` is **per-case**, not global:

- **Standalone implement stage — supported, unchanged.** The runner skips the commit/push/PR-open sequence
  (`implement_pr_skipped`, `reason:"no_pr_flag"`) and **leaves the agent's work in the working tree** for the operator
  to commit. The bundle manifest stamps none of `push_and_open_pr` / `push_to_shared_branch` / `push_fixup`, so the
  trace upload settles the stage. Both the success path (the tree is left dirty) and the agent-failure path (no
  `working_tree_restored`, #953) are pinned by test.
- **Decomposition child or fix-up pass — REFUSED before the agent runs.** `run()` emits
  `{"event":"runner_failed","reason":"no_pr_unsupported_push_path","detail":…}` and returns `exitFailure` from inside
  the `--fetch-prompt` block, immediately after the prompt response resolves `noPR` / `fixup` /
  `decomposedFromRunID` / `stageType` and strictly BEFORE the lineage-worktree block — so no admin lock, no
  sweep/provision, no lineage lock, no base checkout and **no agent invocation** has happened. The `detail` names the
  remedy: `fishhawk_run_children` for a decomposition child (it spawns the identical child without `--no-pr`), or
  re-dispatch without `push_and_open_pr=false` for a fix-up.

**Mechanism.** `willPushChild` ([#771](https://github.com/kuhlman-labs/fishhawk/issues/771)) and `willPushFixup`
([#794](https://github.com/kuhlman-labs/fishhawk/issues/794)) deliberately do NOT test `cfg.noPR` — those forward gates
exist to stop a succeeded-but-unlanded implement stage — so under `--no-pr` a child still stamps
`push_to_shared_branch` and a fix-up still stamps `push_fixup`. The backend then defers the stage's terminal transition
onto a `/pull-request` report `--no-pr` never sends, and the stage sits in `running` until the reaper sweeps it. The
refusal converts that silent strand into a NAMED category-C failure through the existing
[#1747](https://github.com/kuhlman-labs/fishhawk/issues/1747) detached-reaper report path, the same path every other
pre-agent refusal (`fixup_base_mismatch`, `worktree_admin_lock`) uses.

This is also the layer that owns the **fix-up** arm: `cfg.fixup` is served only on the prompt response, so the
prompt fetch is the first point at which it is authoritative — and it is still strictly before the agent invoke. The
MCP-side `guardNoPRImplement` covers the decomposed-child case pre-spawn.

## Per-run working-tree isolation (E22.X / #1137)

`worktree.go` provisions a per-lineage git worktree so concurrent runs on one local host never share a working tree:

- `lineageRoot` — the parent id for a decomposed child, else the run's own id.
- `worktreesDir` — resolves `<git-common-dir>/fishhawk-worktrees` via `git rev-parse --git-common-dir`.
- `provisionLineageWorktree` — `git worktree add --detach … <seed-sha>`, reused across siblings of one lineage. A fresh worktree's seed is the fetched tip of the declared base, and the operator HEAD only on a logged `lineage_seed_fallback` (`resolveLineageSeed`, #3973; see "Lineage seeding from the declared base and the stage-lifetime base pin" below).
- `acquireLineageLock` — O_EXCL lockfile beside the worktree; a live-pid conflict is a category-A fail-loud, a stale pid is reclaimed.

Wired in `main.go::run` right after the prompt fetch resolves `decomposed_from_run_id`: it relocates `cfg.workingDir` into the worktree so every downstream `repoDir := cfg.workingDir` git op is isolated.

Local loop only — GitHub Actions is per-job-isolated by `actions/checkout`.

The relocation-broken `diff_summary` seam is closed on the `git_diff` wire event (`insertions`/`deletions`, mirrored in `backend/internal/bundle/bundle.go::gitDiffPayload`) and read in `backend/cmd/fishhawk-mcp/run_stage.go` — the MCP server stays worktree-unaware. See the `docs/ARCHITECTURE.md` §4 lifecycle bullet. This extends ADR-035's branch-ownership invariant to tree-ownership.

### Lineage-lock holder contract ([#2545](https://github.com/kuhlman-labs/fishhawk/issues/2545))

`lockholder.go` owns the rule for a CONTENDED lineage lock whose recorded pid is still alive. Before #2545, a live pid was automatically legitimate: cancelling a run left the detached `fishhawk-runner` it spawned alive, still holding the lockfile, so every later same-lineage dispatch failed category-A/C until an operator killed the process by hand.

`evictTerminalLockHolder` will not signal ANYTHING until all five of these are PROVEN, in order. Each refusal is independently observable and separately tested, and every one of them leaves the holder alive and the lockfile intact:

1. a backend client was threaded in (`acquireLineageLock`'s `client` param; nil → refuse);
2. the lockfile records a holder run id on line 2 (`readLockRunID`);
3. the backend returns a state for that run — a read error, a 404 and an empty state all refuse;
4. that state is EXACTLY `cancelled` (`runStateCancelled`). `running`, `failed` AND `succeeded` all refuse: a run flips terminal in the backend BEFORE its runner has necessarily finished post-stage work (PR push, trace upload), so only an explicit operator cancel is evictable;
5. the pid's REAL argv, read via `ps -o args=`, identifies it as a `fishhawk-runner` carrying `--run-id <that run id>` (`runnerIdentityMatches`).

(5) is the AUTHORIZING control — nothing else decides whether a signal may be delivered. It matches on TOKEN BOUNDARIES, never substring containment: argv is split on whitespace, **`argv[0]` alone** must match `fishhawk-runner` on a path/basename boundary, and the `--run-id` token must be exactly equal with the id as the IMMEDIATELY FOLLOWING token. Proving the binary from `argv[0]` — the executable the kernel started, which `ps -o args=` renders first — rather than from any token is load-bearing: an any-token rule would authorize an unrelated process that merely mentions the runner name as an ARGUMENT (`/bin/sleep fishhawk-runner --run-id <holder id>`), inverting the requirement that an unprovable or recycled holder pid stay untouched. The fused `--run-id=<id>` form and any longer token merely embedding the name or the id are refused. `runIDArgFlag` is the single source of truth the matcher derives from; the cross-module pin on the MCP side's `composeRunnerArgv` is `TestComposeRunnerArgv_RunIDFlagAndValueAreAdjacentTokens` (the runner-side test cannot see a reshape there — no dependency edge either way).

The group test inside `signalLockHolder` is only a SIGNAL SELECTOR: a group-leading pid (every runner, spawned `Setpgid`) is signalled as a group so the agent subprocesses go too; a non-leader gets a single-pid signal — never `-pgid`, which on a non-leader is a group the holder merely belongs to, up to and including our own (`TestSignalLockHolder_NonGroupLeaderSignalsOnlyThatPid` arranges a leader + a joined member so that regression kills the leader, not the test runner). A non-positive pid is refused ESRCH before it can reach `kill(2)`, where `0` means this process's whole group and `-1` every process we may signal. On Windows the whole path degrades to refuse.

Once authorized (`terminateLockHolder`): TERM → `lockHolderTermGrace` → KILL → `lockHolderKillGrace`. A holder that survives BOTH leaves the lockfile INTACT and fails loud — never break a lock a live holder still owns. A holder that exits NATURALLY in the window between the identity check and either signal fails the delivery with **ESRCH**; that counts as SUCCESS, not as a failure (`holderAlreadyExited`), because preserving the lockfile over an already-dead pid would re-create the #2545 wedge inside its own fix. Both halves of that test are load-bearing and pinned by `TestAcquireLineageLock_HolderExitsBeforeSignalLands`: the errno must be exactly ESRCH (an EPERM or the Windows `errSignalUnsupported` stub keeps the refusal), and liveness is RE-PROBED so an ESRCH reported for a pid that is still alive still refuses. On confirmed death the runner emits `{"event":"lineage_lock_evicted","root":…,"holder_pid":…,"holder_run_id":…,"holder_state":"cancelled"}`, reclaims the lockfile and retries the acquire.

Every refusal error names the holder pid, its run id and its state, so an operator driving over HTTP MCP can diagnose the wedge without `ps`.

The state vocabulary is read from ONE definition (`runStateCancelled` in `lockholder.go`). The runner and backend are separate Go modules with no dependency edge, so the backend half of that pin is `TestGetRun_CancelledState_WireLiteral` in `backend/internal/server/runs_get_test.go`, which serialises a cancelled run and asserts the wire carries this exact literal. A vocabulary drift turns that test RED instead of silently making this reclaim a permanent no-op.

In practice a TERMed runner exits gracefully and its deferred release removes the lockfile, so this path is normally never reached — it is the net for the SIGKILL / host-crash / cancel-from-a-different-MCP-process cases the MCP-side reap (`backend/internal/mcpserver/detached_registry.go`) cannot cover.

### `lineage-lock-status`: the read-only lock probe ([#5485](https://github.com/kuhlman-labs/fishhawk/issues/5485))

`fishhawk-runner lineage-lock-status --working-dir <checkout> --run-id <id> [--decomposed-from <parent id>] [--parallel-isolate]` (`lineagelock_status.go`) reports whether the lineage lock a stage spawn would take is held by a live process. `run()` routes it before `parseFlags`, which requires the stage flags. Its consumer is the host dispatcher (`backend/internal/mcpserver/host_dispatch_lineage_lock.go`), which runs it before every spawn so a stage is deferred, not spawned into category C `lineage_lock_contention`, while the previous stage's runner (typically an acceptance runner tearing down its preview) still holds the lock.

It uses the acquirer's own rules: the root is `lineageRoot(run id, decomposed-from, parallel-isolate)`, and the path comes from `lineageLockPath`, the single lock-path definition `acquireLineageLock` also uses. The holder is live under exactly the predicate `acquireLineageLock` applies, `present && pid > 0 && processAlive(pid)`, so an empty or unparseable pid, or a dead one, reads not held, as acquire would reclaim it.

Output is one JSON line on stdout: `{"root","lock_path","present","held","holder_pid","holder_run_id"}`. Exit codes: 0 with the verdict; 1 with nothing on stdout and a `lineage_lock_status_failed` line on stderr when the lock path cannot be resolved (`--working-dir` is not a git checkout) or the lockfile cannot be stat'ed; 2 with nothing on stdout for a missing `--working-dir` or `--run-id`, a stray positional or an unknown flag. An older runner without the subcommand also exits 2, from `parseFlags`.

It is strictly read-only: it never creates the `fishhawk-worktrees` dir or the lock, never removes or reclaims a stale lock, never contacts the backend and never signals a process (`processAlive`'s signal 0 only checks existence). The subcommand name, flag names and JSON field names are duplicated in the backend module, which has no dependency edge to this one; `TestProbeHostDispatchLineageLock_RealRunner` builds this binary and pins them, and `TestRun_RoutesLineageLockStatus` pins the route in `run()`.

## Fix-up session resume (E83.56 / [#4089](https://github.com/kuhlman-labs/fishhawk/issues/4089))

An operator fix-up pass MAY RESUME the implement agent's Claude Code session instead of re-orienting a fresh agent, but only when the host opts in with `FISHHAWK_FIXUP_RESUME=on` on the `local` channel (ADR-119 D2), and the availability gate described below holds even that off today. Otherwise it spawns fresh and traces why. A resumed turn is the backend's fetched fix-up prompt, byte for byte: the concerns, the current prior diff, and the fix-up-only sidecar and scope instructions the implement session never saw. The runner never re-sends the implement prompt or the session history. The adapter half (`Invocation.ResumeSessionID` → `--resume <id>`, `Result.SessionID`, `agent.ErrSessionResumeFailed`) is in `runner/internal/agent/claudecode/README.md` § "Session resume (#4089)". `fixupresume.go` owns the rest.

**Ledger.** `<git-common-dir>/fishhawk-worktrees/run-<root>.agent-sessions.json` (`agentSessionLedgerPath`), beside the lineage worktree and never inside it, like the `.runid` sidecar and the `.lock`. Shape: `{"schema":"agent-sessions-v1","runs":{<full run id>:{session_id, agent, agent_binary, requested_model, reported_model, working_dir, stage_id, recorded_at}}}`, keyed by the full run id because decomposed siblings share one lineage file. `run()` sets the path only after the lineage worktree is provisioned and its lock acquired, so every read and write happens under the lineage lock. The write is atomic (temp file + rename). A missing file is an empty ledger. Unparseable JSON or a foreign `schema` is a read error. `pruneStaleWorktree` and `sweepTerminalWorktrees` remove the ledger with the `.runid` and `.lock`, so a swept lineage leaves no session pointer behind.

**Recording (`recordAgentSession`).** After the agent loop, an implement stage whose primary result is `OK` with a non-empty `SessionID` upserts its record and appends one `agent_session_recorded` bundle event (payload `session_id`) plus a log line. A failed `Result` is never recorded, because a refused resume echoes the dead requested id. The verify-fix and base-rebase re-invokes fold tokens and events into `res` but never its `SessionID`, so their narrower sessions are never recorded. Any IO error logs `agent_session_ledger_degraded` and never fails the stage. A fix-up pass records too, so a second fix-up resumes the latest session.

**Decision (`decideFixupResume`, pure).** It runs once per fix-up dispatch (`stageType == implement && cfg.fixup`, not on the #1165 deterministic-apply path). Non-fix-up stages pay no ledger read and emit no event. The first guard that applies names the fallback reason:

| Reason | When |
|---|---|
| `disabled` | The opt-in is not exactly `on` (surrounding whitespace ignored; unset, empty, `off` and every other value fall back), read through the `fixupResumeGetenv` seam. Or the availability gate `fixupResumeReleased` is false (shipped false until ADR-119 D3 #5351 and D5 #5353 land), with `detail` `resume unavailable until ADR-119 D3 and D5`. Read through the `fixupResumeAvailable` seam. |
| `unsupported_channel` | The runner kind (`detectRunnerKind`, read through the `fixupResumeRunnerKind` seam, the same source that stamps the signed manifest) is not `local`; `detail` is `runner kind <kind>`. An empty kind fails closed. |
| `unsupported_agent` | `--agent` is not `claude-code` (codex ignores `ResumeSessionID`). |
| `ledger_unreadable` | The ledger cannot be read or parsed, or no lineage worktree gave it a path. |
| `no_session_recorded` | No record for this run id, or an empty `session_id`. |
| `agent_mismatch` | The recorded agent id or resolved binary (`FISHHAWK_AGENT_BIN` / default) differs. |
| `model_mismatch` | The recorded requested model differs from this spawn's `inv.Model`. |
| `working_dir_mismatch` | The recorded working directory differs. claude files sessions per cwd, so a moved checkout cannot resume. |
| `resumed` | None of the above: resume `session_id`. |

**Invocation (`invokePrimaryAgent`).** The decision applies to the agent loop's FIRST attempt only (`primaryResumeDecision`). An ADR-023 self-retry follows a failed attempt, spawns fresh, and is traced as fallback `self_retry`. The shared `inv` is never mutated: the resumed spawn is a by-value copy carrying `ResumeSessionID`, so the verify-fix (`fixInv := baseInv`) and base-rebase (`reinvokeInv := baseInv`) re-invokes stay fresh. If the CLI refuses the resume (`agent.ErrSessionResumeFailed`), the runner traces fallback `resume_failed` (with the dead id and the error detail) and re-invokes the ORIGINAL `inv` fresh. The merged `Result` carries both attempts' events and summed token buckets, but only the fresh attempt's `SessionID`, `Model` and `StructuredOutput`. A resumed spawn that fails for any other reason is not re-spawned.

**Events.**

| Event | Where | Payload |
|---|---|---|
| `fixup_session_resume` | bundle + log | `outcome` (`resumed` / `fallback`), `reason` (table above, plus `resume_failed`, `self_retry`), `session_id` when one was resumed or refused, `detail` on `resume_failed`, `unsupported_channel` and the availability gate's `disabled` fallback |
| `agent_session_recorded` | bundle + log | `session_id` (log adds `path`) |
| `agent_session_ledger_degraded` | log only | `path`, `detail` |

**Cost caveat.** The runner's `TokensUsed` is fresh input + output and excludes the prompt-cache buckets. A resumed session re-sends the prior transcript to the API, and once the prompt cache has expired the first resumed turn pays a cache WRITE of that transcript. A resumed fix-up can therefore be ≥3x cheaper in `TokensUsed` and not in dollars. The bundle manifest prices cache read and write (ADR-044), and the harness asserts `cache_read_input_tokens` is recorded on the resumed arm so the carried context stays visible. The USD comparison is the live operator walk. Whether `--resume` in stream-json print mode replays prior events is also unproven offline; that walk inspects the fix-up trace for implement-era events.

**Channel scope.** The `github_actions` channel always falls back: `unsupported_channel`, or `disabled` when the opt-in is not `on` (each dispatch is a fresh VM with no ledger and no session store, and the opt-in is checked first).

**Tests (`fixupresume_test.go`).** `TestDecideFixupResume` has one row per reason, each differing from the `resumed` baseline in exactly one input (the opt-in values, the channel kinds and the availability gate included). The exceptions are two order-pin rows ([#5390](https://github.com/kuhlman-labs/fishhawk/issues/5390)) that differ in two inputs on purpose: `order pin: channel before availability gate` (opt-in on, `github_actions`, gate closed) expects `unsupported_channel`, and `order pin: opt-in before channel` (opt-in unset, `github_actions`) expects `disabled` with no detail. Each satisfies two of the first three guards, so reordering the opt-in, channel and availability guards flips one of them. `TestFixupResumeRunnerKind_DefaultReadsEnv` leaves the channel seam at its production default and drives the process env. `TestAgentSessionLedger_RoundTripAndAtomicWrite` and `TestRecordAgentSession_SkipsFailedOrSessionless` read state back from disk. `TestInvokePrimaryAgent_*` cover the resume-failed fallback and the other branches. The run()-level tests (`TestRun_FixupResume_*`) cover ledger → spawn, no ledger, self-retry and verify-fix re-invoke, plus three fallbacks over a seeded matching ledger: `TestRun_FixupResume_DefaultOffFallsBackDisabled` (unset opt-in), `TestRun_FixupResume_NonLocalChannelFallsBack` (`github_actions` and `gitlab_ci`) and `TestRun_FixupResume_OptInHeldBehindAvailabilityGate` (opt-in on, gate at its shipped value). The resume tests take the opt-in, the channel and the gate through seams (`enableFixupResume`), never the process env, so they hold under GitHub Actions. `TestSweepTerminalWorktrees_RemovesAgentSessionLedger` covers both sweep sites. `TestFixupResume_TokenCostHarness_ThreeXCheaper` drives the REAL claudecode adapter against a fake `claude` sh script through `run()` twice. Arm R resumes, arm F drops the opt-in, and arm X expires the stored session between passes. Its 3x is a property of the fake's named token model (fresh input = ⌈turn/4⌉ + 40000 re-orientation; resumed input = ⌈turn/4⌉ with cache reads of ⌈transcript/4⌉). It proves the mechanism and the bookkeeping, not real-world dollars. `TestFixupResume_BackendConcernTextReachesResumedTurn` runs the same two-pass harness with the fix-up pass serving the shared golden `testdata/wire/fixup_resume_concerns_prompt.json`: the FULL implement fix-up prompt the backend serves after a real `concern_ids` route. It asserts that the resumed `-p` turn is that prompt byte for byte, that it carries the golden's `### Fix-up concerns` section with every routed concern id and note, that `--resume` names the pass-1 session, and that the bundle carries one `fixup_session_resume` `outcome=resumed` event. The backend producer is `TestFixupResumeWire_ServedPromptMatchesGolden` in `backend/internal/server/prompt_fixup_resume_wire_test.go`, which routes two fixed-id concerns through the real fix-up handler and serves the signed prompt. An intentional implement-prompt change fails it until the golden is regenerated with `scripts/test single -run TestFixupResumeWire_ServedPromptMatchesGolden ./backend/internal/server/ -update`.

## Acceptance executor (E31.7 / #1535, ADR-049 #3/#5)

`acceptance.go` — verdict capture/validation/redaction + evidence event for the `stageType=="acceptance"` branch in `main.go::run`.

**Prompt wire:** the acceptance-stage prompt response carries `egress_target_hosts` (the full spec list — proxy allow-list input) + `acceptance_criteria_ids` (the plan-criterion join keys), decoded onto `upload.FetchedPrompt` by tag.

**Pre-agent containment (main.go):**

- No MCP token (`acceptance_no_mcp_token` event — ADR-050 #2).
- `inv.WorkingDir` → a fresh empty `os.MkdirTemp` dir. This is diff-withholding per ADR-049 #4 plus accidental-write hygiene ONLY, not an authority boundary — the boundary is credential-free env + no AGENT commit/push/PR path (the runner's own post-verdict scenario-corpus commit, E72.4 / #3328, runs after the agent has exited, with host credentials the agent never holds).
- `acceptanceDestinations` supplies one list to the proxy and OS sandbox. A proxy start error fails before agent spawn. The [Codex host-login grant](../../internal/egressproxy/README.md#codex-host-login) also requires a sandbox wrapper, including in automatic mode.
- `acceptenv.Env` → `Invocation.BaseEnv` (the `runner/internal/agent` seam): a non-nil BaseEnv REPLACES the `os.Environ()` seed in both the claudecode and codex adapters, with the API-key + `Env` overlays still applied on top; nil preserves the inherit-parent-env behavior byte-for-byte. Since #2894 the non-acceptance spawn is ALSO given a non-nil BaseEnv (`agentenv.Env`, below), so the nil case is no longer a path the runner takes; this acceptance branch's assignment runs later and overwrites it, leaving the acceptance posture byte-for-byte unchanged. Refused passthroughs → `acceptance_env_refused`.
- `inv.JSONSchema = acceptanceVerdictJSONSchema` (claudecode structured output; other backends use the file fallback).

**Verdict file path (#1780):** the buildAcceptance output contract NAMES the run/stage-keyed `/tmp/fishhawk-acceptance-<run>-<stage>.json` path (`prompt.AcceptanceVerdictPath(runID, stageID)`, threaded via `Trigger.AcceptanceRunID`/`AcceptanceStageID`). The runner's `acceptanceVerdictPath` reads that FIRST, falling back to the legacy fixed `/tmp/fishhawk-acceptance.json` (`legacyAcceptanceVerdictPath` ↔ `prompt.LegacyAcceptanceVerdictPath`) when a trigger threads no ids. The keyed and legacy format strings are byte-identical across the two modules.

**Post-agent processing (#4857)**

After the final attempt, `run` stops the [target watch](../../README.md#watching-an-admitted-target-4857) before synchronous preview teardown. A successful invocation then follows this order.

- `captureAcceptanceVerdict` — StructuredOutput > file.
- `validateAcceptanceVerdict` — backend-`acceptanceBody`-mirrored rules + served-criteria-id membership, fail-closed on unknown ids. Missing verdict → category-B `acceptance_verdict_missing`; invalid → category-B `acceptance_verdict_invalid`. A VALID `failed` verdict is NOT a runner failure — routing is E31.8.
- On confirmed loss, `demoteOnTargetLoss` canonicalizes the normalized report even with zero passes. It replaces every effective `passed` criterion or replay row with `undecidable` and a reason of at most 128 UTF-8 bytes derived only from phase and outcome. It preserves row order, evidence, other results, `failure_mode` and the reported top-level verdict, then revalidates against the same union of criterion and served scenario IDs.
- Only the checked report proceeds to `InjectReplay` when there is a corpus. Without loss the normalized bytes enter this path unchanged.
- `redactAcceptanceVerdict` applies `redaction.RedactDefaultKnown` to the values bound into the acceptance agent (`acceptanceKnownValueSource`, E72.41 / #3793) and then the `DefaultPatterns` shapes. Replay coverage uses the redacted report.
- `composeAcceptanceEvidence` creates the `acceptance_evidence` event from the full redacted report before transcript capture and both packs. The agent's original result remains history. A transcript can still describe a pass whose row changed. The backend suppresses a disagreeing summary with `criterion_outcome_disagrees` and derives the effective outcome from the verdict under its existing rules.

**Failure after validation.** Decode, rewrite or revalidation errors discard both the body and any provisional count. `runner_completed` reports failed category B with `acceptance_verdict_demotion_failed` and `run` returns 1. Neither manifest sets `agent_failed` or an agent failure override. No `acceptance_evidence`, transcript capture, transcript or verdict POST, outcome record or corpus write follows. An armed retirement reporter can still send `acceptance_scenario_retirement_dropped` with that reason. See `TestRun_AcceptanceStage_DemotionFailure` and `TestE2E_LocalRunner_AcceptanceDemotionFailure`.

**Independent loss record.** Before either pack, a confirmed loss appends one non-violation `policy_event` with `check=acceptance_target_lost`, mirrored once in the log. Its only other fields are bounded run and stage IDs, UTC confirmation time, phase, confirming outcome and `demoted_count` (zero without a successful rewrite). Both traces retain this record even if the packer replaces an oversized `acceptance_evidence` line with `event_elided`.

**Ship:** after the trace upload, `upload.Client.ShipAcceptance` POSTs the redacted verdict to `/v0/runs/{run_id}/acceptance?stage_id=…` signed with the re-issued run key (ShipPlan-modeled retries; `ErrAcceptanceInvalid` → category-B, other failures → category-C, including a persistent 413 after the bound below).

**Ship bound (E72.11 / #3447).** The backend caps the verdict body at `maxAcceptanceBundleBytes` (256 KiB, `backend/internal/server/acceptance.go`); run 8b911565 shipped a 20-criteria + 11-scenario verdict past the OLD 32 KiB cap, drew a 413 and stranded a PASSED verdict as settled-outcome-unknown. The runner now bounds the body BEFORE shipping with `upload.BoundAcceptanceVerdict(body, upload.MaxAcceptanceVerdictBytes)`. `upload.MaxAcceptanceVerdictBytes` (256 KiB) is the runner's MIRROR of the backend const — a plain const in both modules (#3106 rule) that cannot be imported across the module boundary, so the two are kept in LOCKSTEP by hand: `TestMaxAcceptanceVerdictBytesValue` pins this side's number and names the backend const to change with it, and the backend README states the same relationship from its side. A skew in either direction is absorbed at runtime, not by discovery: the backend declares the limit it enforces as `details.limit_bytes` on its 413.

**The elision ladder.** A body that already fits is returned BYTE-IDENTICAL (no re-marshal, no log line); otherwise each criteria row's prose fields (`observed`, `expected`, `steps_taken`, `expectation_basis`, `repro_handle`, `undecidable_reason` — only when the value is a JSON string) and the top-level `notes` are elided to a rune-safe head+tail excerpt with an explicit `… [truncated N bytes] …` marker (the #1791/#3408 `TruncateReason` shape, cut on `utf8.RuneStart` boundaries because a split rune marshals as a three-byte U+FFFD and GROWS the body), the body is re-marshalled and MEASURED (`encoding/json` escapes `<`/`>`/`&` to six bytes, so raw lengths under-count), and the per-field cap halves from `AcceptanceEvidenceFieldBytes` (2 KiB) toward `MinAcceptanceEvidenceFieldBytes` (128 B); at the floor `notes` is dropped outright; a body STILL over reports `Fits=false` (nil error) and ships anyway so the backend's 413 names the strand. Never touched: `verdict`, `failure_mode`, `criteria[].id`, `criteria[].result`, `target_url`, `evidence_hashes`, `replay`, `transcript`. `undecidable_reason` stays non-whitespace by construction (trimmed before cutting). The full redacted report supplies both the pre-reference `acceptance_evidence` event and `persistAndReportAcceptanceScenarios`. A withdrawn pass cannot create or amend a scenario. Approved retirements alone can still advance the ledger. Only the wire body shrinks — the backend's `content_hash` is over the shipped bytes, and no backend consumer cross-checks the trace event against them.

**413 re-bound + named strand.** `ShipAcceptance` maps a 413 to `*upload.AcceptanceBodyTooLargeError` (matches `upload.ErrAcceptanceBodyTooLarge`; carries `details.limit_bytes`, 0 when the backend declared none — never retried). When the declared limit is positive AND smaller than what was shipped, the runner re-bounds the full redacted body with any transcript reference ONCE to that limit (`acceptance_verdict_bounded` with `attempt:2`) and re-ships; a 413 with no limit, or one whose limit the body already met, is not re-bounded (a second identical request cannot change the answer). Any remaining error keeps today's B/C classification and the `runner_failed reason:acceptance_upload` line, but a persistent 413 FIRST logs the NAMED `acceptance_verdict_unshipped {body_bytes, limit_bytes, detail}` event — the backend's reap-failure handler records the matching `acceptance_verdict_unshipped` audit marker (the operator's recovery is `fishhawk_retry_stage`, never the merge ritual).

**Log events + residual.** `acceptance_verdict_bounded {attempt, original_bytes, shipped_bytes, field_cap_bytes, fields_elided, notes_dropped, fits}` (only when elision ran), `acceptance_verdict_unshipped`, and category-B `runner_failed reason:acceptance_verdict_bound_failed` when the validated verdict is somehow not a single JSON object (defensively unreachable after `validateAcceptanceVerdict`; pinned at the unit level by `TestBoundAcceptanceVerdict_NonObjectErrors`). Residual, stated: a verdict over the cap loses mid-field prose on the wire (the head + tail survive, the marker names the byte count, and the trace retains the full text unless the packer elides the event); a verdict that cannot fit even at the floor still strands the stage category-C — but as a NAMED state, not settled-outcome-unknown. Tests: `TestBoundAcceptanceVerdict_{FitsIsByteIdentical,OversizedIsBoundedUnderCap,RuneSafe,UnfittableReportsFitsFalse,NonObjectErrors}`, `TestShipAcceptance_BodyTooLarge_413_Typed` (upload); `TestRun_AcceptanceStage_{OversizedVerdict_ShipsBounded,UnderCapVerdict_ShipsByteIdentical,413ThenRebound_Succeeds,UnfittableLimit_CategoryC_Unshipped,413WithoutLimit_NoRebound,413LimitAlreadyMet_NoRebound}` (run()-level, `fakeUploader.acceptanceLimitBytes` seam).

**The `undecidable` per-criterion result (#2512, E48.78 layer 4).** A criterion the agent attempted and genuinely could not DECIDE is reported `result="undecidable"` with a REQUIRED, non-whitespace `undecidable_reason` naming what could not be determined and why — never as `failed` (which flattens honest uncertainty into a defect signal and sends a correct change into acceptance triage) and never as `passed` (a green light over an unevaluated criterion). It is distinct from `skipped`, which means the criterion was never in play for this run.

- The **TOP-LEVEL** `verdict` enum stays `["passed", "failed"]` in BOTH `acceptanceVerdictJSONSchema` and `validateAcceptanceVerdict`. `undecidable` is SERVER-DERIVED: the backend reads the rows and records the run's disposition itself, so a producer cannot ship it and the runner rejects it if one tries. The acceptance prompt states the mapping the agent must follow — ship `passed` when NO row failed, even when every row is `undecidable`.
- `undecidable_reason` is decided on field **PRESENCE** from the RAW BYTES, never on emptiness or on a nil pointer (#2787, the #2699 pattern): it is decoded as a `json.RawMessage` and read through `decodeUndecidableReason`, byte-identical to the backend twin's. Absent (nil raw) is the ONLY admitted shape on a passed/failed/skipped row; ANY present value — a string, the empty string, an explicit JSON `null`, a number, an object — is rejected there. On an undecidable row the bytes must decode to a non-whitespace JSON STRING: absent, `null`, `""`, whitespace-only and every non-string all reject (`null`/non-string draw a distinct `must be a JSON string` message). Absent, `null` and empty are THREE states: the previous `*string` decode collapsed `null` onto nil and admitted `{"result":"passed","undecidable_reason":null}` as if absent, and a plain `string` would admit `""`. The corpus rows `undecidable-reason-on-{passed,failed,skipped}-row-null`, `undecidable-row-reason-null`, `undecidable-row-reason-non-string` and `undecidable-reason-on-passed-row-non-string` pin twin agreement on these shapes beside the whitespace-only row. The coerced-criteria re-marshal relies on `omitempty` dropping a nil raw, so a reason-less row never re-emits `"undecidable_reason":null` into the strict backend (`TestValidateAcceptanceVerdict_CoercedRemarshalOmitsAbsentReason`).
- **Corpus agreement with the backend twin.** `validateAcceptanceVerdict` is unexported in package `main` and this module does not require the backend module, so the unit tests exercise each validator separately. The local-runner suite separately exercises the signed HTTP path, including the transformations after validation. For unit coverage, `docs/spec/acceptance-verdict-fixtures.json` is mirrored into `testdata/` here and into `backend/internal/server/testdata/` by `scripts/sync-schemas`, and `TestValidateAcceptanceVerdict_Corpus` (here) and `TestAcceptanceVerdictCorpus_BackendPartitionMatchesRunner` (there) assert the SAME admit/reject partition over the SAME rows. The sharpest row is a WHITESPACE-ONLY `undecidable_reason` — the divergence that would strand a completed acceptance stage while both suites stayed green.
- The schema stays dialect-free (`TestAcceptanceVerdictSchema_NoDialectOrVendorKeys`); `TestAcceptanceVerdictSchema_LockstepWithValidator` additionally asserts the criteria `result` enum carries `undecidable` and that a schema-admitted undecidable row passes the validator, since the enum is a config-shaped string constant no compiler checks.

Shape lockstep (schema ↔ runner validator ↔ backend validator) is guarded by `TestAcceptanceVerdictSchema_LockstepWithValidator`.

### Acceptance transcript sidecar (E72.5 / [#3329](https://github.com/kuhlman-labs/fishhawk/issues/3329))

`acceptancetranscript.go` — capture/bound/validate/redact of the per-criterion TRANSCRIPT the acceptance agent writes BESIDE its verdict, and the ship-before-verdict wiring in `main.go::run`. The verdict stays the contract; the transcript is descriptive evidence. **The VERDICT is authoritative and the transcript is descriptive**: nothing in this path can change the verdict outcome, the failure category or the exit code — every transcript problem is a named, non-fatal runner-log event and the verdict ships exactly as it would have without the transcript.

**Sidecar contract.** The prompt's `### Transcript` section (`prompt.writeAcceptanceTranscriptContract`) tells the agent to write ONE JSON object to the run/stage-KEYED path `acceptanceTranscriptPath(run, stage)` = `/tmp/fishhawk-acceptance-transcript-<run>-<stage>.json` — keyed only, NO legacy fixed path (the transcript is new, so no older prompt ever named one). The format string is pinned byte-identically from both sides (`TestAcceptanceTranscriptPath_PinnedFormat` here and in `backend/internal/prompt`), and it matches the `fishhawk-acceptance-*-*.json` glob `scripts/dev sweep` already prunes. The closed shape is `{criteria:[{id, seed?, requests:[{method, path, request_body?, status, response_body?, elapsed_ms}], assertion, outcome, wall_ms}], target_url?}`; the wire structs live in `upload.AcceptanceTranscript*` and are pinned ModeExact against the backend twins by `backend/internal/wirecontract`. `sweepStaleAcceptanceVerdict` clears the keyed transcript path pre-invoke alongside the verdict paths, so a prior invocation's transcript can never be shipped beside a fresh verdict.

**Pipeline (`captureAcceptanceTranscript`), run only after validation and any required demotion succeed:**

1. `readSidecarBounded` (E64.12 / #3106, the 1 MiB ceiling). Not-exist / empty / unreadable → `acceptance_transcript_missing`. Over the ceiling → `acceptance_transcript_oversize` and the file is REMOVED with the #3142 CHECKED shape — a failed `os.Remove` emits `acceptance_transcript_unremovable` BESIDE the oversize event, never instead of it.
2. Strict decode (`DisallowUnknownFields`, single object) → `acceptance_transcript_invalid` naming the field on failure.
3. Body truncation BEFORE validation: each `request_body` / `response_body` over 4096 bytes is clipped (on a rune boundary) with a trailing `...[truncated N bytes]` marker, reported once as `acceptance_transcript_bodies_truncated`. Bodies are stored-only on the backend (never rendered into any prompt or comment), so bounding them is safe. Ids, seeds and paths are NEVER truncated — they are rejected, exactly as the backend does.
4. `validateAcceptanceTranscript` — the twin of the backend ingest validator, every bound mirrored (id `^(scenario:issue-[0-9]+/)?[a-z0-9][a-z0-9-]*$` ≤128 bytes, seed charset ≤200, method enum, path RFC 3986 pchar+`/`+`?` ≤512, status 100..599, bodies ≤4096, ≤200 requests, ≤100 criteria, assertion ≤2000, outcome enum) PLUS the runner's SECOND-LAYER served-criterion-id membership (`acceptanceServedVerdictIDs`, the same set the verdict is checked against). The backend grammar is what establishes the render-safety property for the independently callable endpoint; the membership check is this side's own defense against pinning evidence to a criterion the plan never declared. Failure → `acceptance_transcript_invalid`.
5. `redaction.RedactDefaultKnown` over the canonical bytes (the verdict's posture: acceptance-bound known values first, then patterns, E72.41 / #3793) → `acceptance_transcript_redacted` with the hit list. The REDACTED bytes are re-validated, for two reasons: a placeholder can be longer than the secret it replaced and push a body past the backend's cap, and a known-value marker in a request `path` puts `[`/`]` into a path the path grammar refuses — either would otherwise ship to a 400, so the transcript is dropped (`acceptance_transcript_invalid` with a `post-redaction:` detail).
6. Ship bound: post-redaction bytes over `acceptanceTranscriptShipMaxBytes` (256 KiB, the backend's request cap; a plain const pinned by `TestAcceptanceTranscriptShipMaxBytesValue`) → `acceptance_transcript_oversize` (this branch does NOT remove the file — only the read-ceiling branch does).
7. Success → `acceptance_transcript_captured` (bytes, criteria count).

**Ship order (`main.go`, the post-trace acceptance block).** When a transcript was captured, `client.ShipAcceptanceTranscript` (signed POST to `/v0/runs/{run}/acceptance/transcript?stage_id=`, the `ShipAcceptance` retry/classification contract, 400 `acceptance_transcript_invalid` → `upload.ErrAcceptanceTranscriptInvalid`) runs FIRST; on success the backend-minted `{artifact_id, content_hash}` is injected into the already-redacted verdict by `upload.InjectTranscript` (the `InjectReplay` pattern — refuses a body already carrying `transcript`, a non-object or null; safe post-redaction because the ref carries only backend-minted values) and `acceptance_transcript_shipped` is logged; then the unchanged `ShipAcceptance` ships the verdict, whose backend handler cross-checks the ref against the stored artifact fail-closed. A transcript ship (or injection) failure logs `acceptance_transcript_upload_failed` and the verdict ships WITHOUT a ref — the failure category never changes. The trace bundle's `acceptance_evidence` event is composed pre-trace and therefore lacks the ref by design; no backend consumer reads that event for it.

**Where the response is.** Only method/path/status ever render on a review prompt or issue comment; request and response bodies (redacted) live in the stored artifact and are one fetch away via `GET /v0/artifacts/{id}` (the id is in the `acceptance_transcript_shipped` log line, the `transcript.artifact_id` block on `acceptance_outcome_recorded`, and `GET /v0/stages/{stage_id}/artifacts` by kind `acceptance_transcript`).

Pinned by `acceptancetranscript_test.go`: the path format, every branch above (one case per named rule including the served-id violation, the checked removal and the unremovable sibling, the truncation marker, the redaction placeholder in the SHIPPED bytes, the post-redaction re-validation and the 256 KiB bound), the shared golden `testdata/wire/acceptance_transcript.json` round trip (the same bytes the backend ingests through its real router in `backend/internal/server/trace_test.go`), and the `run()` end-to-end trio — `TestRun_Acceptance_TranscriptShippedBeforeVerdict` (call order + the ref in the shipped verdict), `TestRun_Acceptance_TranscriptShipFailureStillDeliversVerdict` (ref-less verdict, stage still succeeds) and `TestRun_Acceptance_NoTranscriptSidecar` (no transcript ship, verdict bytes unchanged).

## Plan-stage sibling artifacts ([#2833](https://github.com/kuhlman-labs/fishhawk/issues/2833))

A `plan`-typed stage may emit an additive **standard_v1 sibling** at the
`--plan-out` path instead of a plan. The runner recognizes four kinds, held in
`planSiblingKinds` (`main.go`):

| `kind` | Emitted by | Backend outcome |
|---|---|---|
| `clarification_request` | the planner's step-zero plannability check ([#1057](https://github.com/kuhlman-labs/fishhawk/issues/1057)) | stage parks at `awaiting_input` |
| `grooming_report` | a backlog-grooming **propose** stage ([#2235](https://github.com/kuhlman-labs/fishhawk/issues/2235)) | artifact row persisted, decided at the plan gate |
| `upkeep_report` | an upkeep-scan **propose** stage ([#3726](https://github.com/kuhlman-labs/fishhawk/issues/3726), runner recognition [#3920](https://github.com/kuhlman-labs/fishhawk/issues/3920)) | artifact row persisted and an `upkeep_report_recorded` row appended, decided at the plan gate ([#3921](https://github.com/kuhlman-labs/fishhawk/issues/3921)); refused `upkeep_report_stage_invalid` unless the stage declares `produces: upkeep_report`, or `upkeep_report_invalid` on a schema, semantic or cited-run failure (category-B) |
| `comms_report` | a user-report-scan **propose** stage ([#3775](https://github.com/kuhlman-labs/fishhawk/issues/3775), runner recognition [#4011](https://github.com/kuhlman-labs/fishhawk/issues/4011)) | no backend ingest yet — until [#4015](https://github.com/kuhlman-labs/fishhawk/issues/4015) lands the backend refuses it `plan_invalid` (category-B); #4015 must refuse a bad one `comms_report_invalid` / `comms_report_stage_invalid` |

That set is a deliberate duplicate of the backend's
`plan.ArtifactKindClarificationRequest` / `plan.ArtifactKindGroomingReport`
(plus `upkeep_report`, whose backend `plan.ArtifactKind` lands in #3921, and
`comms_report`, whose backend kind lands in #4015): the
runner module declares **no** dependency on the backend module, so the backend's
discriminator is unreachable here. A further sibling is one entry in this set plus
the backend's own routing — a documented residual, not a solved problem.
`TestDetectPlanSibling` asserts the shipped per-kind behavior so the list cannot
silently drift into a no-op.

**Adoption precedence** is `recognized-sibling(file) > structured_output >
agent-written file`. `detectPlanSibling` peeks only the top-level `kind`
discriminator; every not-a-sibling path (a plan, which carries `plan_version`
and no `kind`; an UNRECOGNIZED kind; malformed JSON; an empty or missing file)
falls through to the normal coerce+validate gate, where a genuinely-bad plan is
demoted to category-B as before.

On a hit the runner does three things and no more:

1. **The sibling wins over structured-output adoption.** This is the control
   that closes the destroy-before-upload window: adopting the invocation's
   `structured_output` plan would overwrite the sibling on disk *before*
   `uploadPlan` re-reads the file, so the artifact would be lost rather than
   merely mis-reported.
2. **`plan.TryCoerce` and `plan.Validate` are skipped**, in the precedence block
   and again inside `validatePlan` as defense in depth for any other caller (a
   local replay driven only by `--plan-out`). Both are standard_v1-shaped:
   `TryCoerce` REWRITES the file in place when it fires, so an ungated run can
   corrupt an otherwise-valid report, and `Validate` would demote it to
   category-B for failing a schema it was never meant to satisfy.
3. **Clarification-only post-processing stays kind-gated.**
   `StripUnknownClarificationProps` carries hand-derived, clarification-shaped
   allowlists (`questions[]` / `ticket_reference` / `generated_by`) with no
   grooming, upkeep or comms equivalent; running it on a `grooming_report`,
   `upkeep_report` or `comms_report` would strip every legitimate property of
   that artifact.

**Sibling validation is the BACKEND's job.** No sibling schema is embedded
in the runner — `scripts/sync-schemas` routes them to
`backend/internal/plan/schemas/` only, by an explicit comment — so the runner
writes the artifact and the backend validates it on ingest. See
[`docs/spec/grooming-report-v1.md`](../../../docs/spec/grooming-report-v1.md)
and
[`docs/spec/clarification-request-v1.md`](../../../docs/spec/clarification-request-v1.md).

### 400 error code → failure category

All five artifact kinds — a plan and the four siblings — ship to the same
endpoint (`POST /v0/runs/{run_id}/plan`, routed by `kind`), so `upload.ShipPlan` classifies the
400 by the backend's error **code**, held in `agentOutputInvalidCodes`
(`runner/internal/upload/upload.go`):

| Code | Category | Backend source |
|---|---|---|
| `plan_invalid` | **B** — `upload.ErrPlanInvalid` | `backend/internal/server/plan.go` |
| `clarification_request_invalid` | **B** | `backend/internal/server/plan.go` |
| `grooming_report_invalid` | **B** | `backend/internal/server/grooming_report.go` |
| `grooming_report_stage_invalid` | **B** | `backend/internal/server/grooming_report.go` |
| `upkeep_report_invalid` | **B** | the upkeep_report ingest handler ([#3921](https://github.com/kuhlman-labs/fishhawk/issues/3921)) — a forward declaration the handler must emit verbatim |
| `upkeep_report_stage_invalid` | **B** | the same handler ([#3921](https://github.com/kuhlman-labs/fishhawk/issues/3921)) — a forward declaration |
| `comms_report_invalid` | **B** | the comms_report ingest handler ([#4015](https://github.com/kuhlman-labs/fishhawk/issues/4015)) — a forward declaration the handler must emit verbatim |
| `comms_report_stage_invalid` | **B** | the same handler ([#4015](https://github.com/kuhlman-labs/fishhawk/issues/4015)) — a forward declaration |
| `plan_ticket_mismatch` | **B** | `backend/internal/server/plan_ticket_guard.go` ([#4067](https://github.com/kuhlman-labs/fishhawk/issues/4067)) — the cross-kind ticket guard, checked before kind routing |
| anything else (e.g. `validation_failed`) | **C** — generic error | — |

Each B code is one the backend handler has ALREADY transitioned the stage to
`failed`-B on before writing the 400, so the runner must agree or the two halves
of one event disagree on the category. The list is NAMED, not a blanket: a
request-shape 400 stays category-C and is not the agent's fault.

The code is **exact-matched** out of the backend's error envelope
(`{"error":{"code":…,"message":…}}`) rather than substring-scanned, because
`message` is free text — a `validation_failed` response whose human-readable
message merely mentions `plan_invalid` would otherwise be classified
permanent-B and never retried.

**The match is made by a STREAMING token walk (`upload.errorEnvelopeCode`), not
by `json.Unmarshal`, and that distinction is the control.** `Unmarshal` needs a
complete, well-formed document, so it fails on any body the classification read
truncated — and `readClassifiableBody` caps that read at `classifyBodyLimit`
(8 KiB). A *valid* envelope whose `message` or `details` runs past the cap would
therefore decode to nothing and drop onto the substring fallback, re-opening the
exact collision the exact match exists to close: a `validation_failed` envelope
mentioning `plan_invalid` in its first 8 KiB classified permanent-B and never
retried. The token walk instead stops the instant it has read `error.code`, so a
valid envelope is classified from its exact code **regardless of the total
response length**. Only the code member has to land inside the window, and it
always does — the backend declares `Code` as `errorBody`'s first field
(`backend/internal/server/errors.go`) and `encoding/json` emits struct fields in
declaration order. `TestShipPlan_AgentOutputInvalid_EnvelopeExceedingClassifyLimit`
drives a 32 KiB envelope through both directions (colliding message → C, listed
code → B) and reddens if the walk is replaced by `Unmarshal`; `TestErrorEnvelopeCode`
pins the walk's own truncation contract.

When the body yields no envelope code at all (a proxy error page, an older flat
`{"code":…}` shape, a body truncated *before* `code` arrived), classification
**falls back** to the historical substring check. That fallback exists so
classification never gets *weaker* than it was before exact-match landed: losing
category-B on a genuinely-invalid artifact would turn a permanent failure into a
retry loop against a backend that has already failed the stage. It is the
strictly-less-precise path and runs only when the precise one has nothing to
read.

**Known residual (accepted, not a defect).** On that fallback path any
undecodable 400 whose free text merely *contains* a listed code is classified
permanent-B — `TestShipPlan_AgentOutputInvalid_UndecodableBodyFallsBackToSubstring`
pins `502 Bad Gateway: plan_invalid` as `wantB=true`. A proxy-injected 400 whose
prose coincidentally names a code is therefore never retried. This is the
deliberate trade above, chosen because the alternative failure (retrying forever
against a stage the backend already failed) is worse. Retiring it is an operator
decision, available once no flat-`{"code":…}` producers remain; it is not a
change to make from the runner side alone.

## Commit signer availability (#6695)

When an uploading implement stage will push after a committed-tree gate,
the runner checks the configured Git signer after its first throwaway commit.
This covers the single-shot and verify-fix paths, decomposition children,
agent fix-ups and deterministic apply (including fallback) on either forge.
A failed check warns once and verification continues. After a green gate
with a verified tree and the trace checks, the runner checks again immediately
before minting the push token, even if the pre-gate check hung or the last
progress acknowledgement expired. A stage without a committed gate, including
`--no-pr`, skips both checks.

Each check reads `commit.gpgsign` in the prepared worktree. False or unset
skips signing. Unreadable configuration counts as unavailable without
requesting a signature. When enabled, Git uses its configured format and key
and the operator's program (never one named in the repository's config) to
sign a parentless empty-tree commit with the stage identity. The object is
unreachable. The check runs no commit hooks and changes no refs, index,
files or configuration. The probe uses the [shared Git
environment](../../README.md#runner-git-environment-6704), including
operator system, global and counted configuration, signing services and the
runner's non-interactive and identity settings. Inherited
`GIT_CONFIG_PARAMETERS` is never passed on. It could override counted
settings. Only the final commit and ordinary push receive hook toolchains.

**Unlocking the signer is enough.** The runner retries automatically.
Each check has 15 seconds including Git configuration and cleanup. A check
can open a dialog. The runner terminates only its own probe process group.
A shared signing agent can leave a dialog on screen after the probe ends,
and another request may open a new one. During the post-gate wait, retries
start one minute after a refusal for the first ten minutes, then five
minutes later. If a probe times out during that wait, the runner waits
five minutes before retrying.

The waiting stage keeps its build slot for up to **two hours**, including
the first post-gate check and time reserved for the cutoff read, progress
report and key renewal. A base-rebase retry shares this limit. The wait is
outside the verify lock, the agent invocation timeout and the 17 × verify
execution budget. A hosted job with its own time limit can end sooner.
The runner reserves five minutes before a parent deadline. Without a
current progress acknowledgement it skips retries. During a reporting
outage, retries stop within 40 minutes of the last acknowledged report,
ahead of the 45-minute holder expiry. The progress bearer refreshes
separately from the terminal upload key. The runner renews that key at
six minutes left. If renewal fails, it retries one minute later, when
the five-minute handoff reserve begins. A second failure ends the wait.
The runner renews the key again before handing off to the commit path,
even on early recovery. If that renewal fails with five minutes or less
left on the upload key (including exactly five minutes), the stage ends
without attempting a commit. With more than five minutes left, the existing
key remains usable.

During a wait the runner checks run state immediately, every 30 seconds,
on recovery or cutoff, and again after mint and preparation immediately
before handing off to Git. Each read has five seconds. A failed final read
discards the token. The runner waits for known state under the same limit,
renews credentials and mints again. A cancelled run exits **130** with no
commit, push or success report and keeps the inspection pin. All-stop
allows a running stage to drain. A review rejection can still require a PR.

Unknown state at the limit or a last probe that timed out fails category C
without attempting a commit and retains the verify pin. If Git promptly
refused the last signature, state is known and the key has enough time left,
the runner tries the ordinary
commit once at cutoff. Signing, hooks, sign-off, scope enforcement, tree
comparison and strict re-verification remain in effect. The probe timeout
does not apply to this commit. A signer can lock again after a successful
probe, and cancellation after the last read can race the commit.

## Committed-tree verify-fix loop (#651)

`main.go::runVerifyFixLoop` — the bounded evaluator-optimizer fix loop on the implement push path, enabled by `executor.verify.max_iterations > 0` (default 0 = the single-shot #441 working-tree gate behavior).

Helpers:

- `runVerifyCommittedTree` — an isolated, INDEPENDENT `--no-hardlinks` clone at the throwaway-commit SHA (`materializeGateCheckout` → `gateiso.MaterializeClone`, ADR-063 / #2134 — it replaced the #728/#800 `git worktree add --detach`, which shared the primary's refs, objects and hooks) + `runVerifyGate`'s process-group SIGKILL, with `FISHHAWK_VERIFY_LOCK_PATH` injected on the host paths so the clone's verify still contends on the PRIMARY's lock (#3315). A refused isolation selection (see "Gate isolation" below) returns `failed` with the `gate isolation refused:` signature, never `skipped` (which no site treats as a pass since #3983).
- `commitVerifyWIP` — throwaway scope-only commit.
- `gitResetSoftHEAD1` — undo, preserving working-tree edits + index.
- `refoldScopeAmendmentsMidLoop` (`scopeamendrefold.go`, #3434) — after every SUCCESSFUL fix re-invocation and before the next iteration's `StageScoped`, settle-wait + re-fold approved amendments into `cfg.scopeFiles` and re-resolve the scope path / scoped-verify package sets, so iteration N+1 re-commits a path the operator approved DURING iteration N's fix invocation. `runVerifyFixLoop` takes `*config` (plus the upload client + run-bound token) for exactly this reason — see the #3434 section below.
- `verifyFixPrompt` — fix-iteration prompt embedding the captured output, BOUNDED through `boundVerifyFixOutput` (#3408, see below); it returns the prompt plus the elided byte count so no caller can build an unbounded fix prompt. Since #3390 it also renders the EFFECTIVE scope (`cfg.scopeFiles`, every path + operation — the fix agent is a FRESH invocation that never saw the original prompt's scope list) and, when `cfg.approvedAmendments` is non-empty, a `GRANTED MID-STAGE` block naming each approved amendment's id, paths and operator `decision_reason` (see the #3390 section below). An empty scope (the `git add -A` fallback) omits the scope section and keeps the older "approved scope" wording. Since #3410 it takes a fifth argument, the OUT-OF-SCOPE PATHS list from `verifyfixscope.go::outOfScopePathsInVerifyOutput` (verify-output paths that exist on disk but are outside the effective scope), rendered as an `OUT-OF-SCOPE PATHS named by the verify output (NOT editable in this fix):` block, and in the effective-scope form ALWAYS appends a compact mid-stage scope-amendment recipe (see the #3410 section below).

Trace events: `verify_autoformatted` when the auto-format absorb applies a reformat (#3316, see below) + `verify_run` per attempt (with committed `head_sha`) + one `verify_summary` (`{outcome: passed|failed|skipped, iterations, max_iterations[, detail]}`, emitted exactly once — `failed` covers both the budget-exhausted red tree and the re-invoke-exhausted path, the latter with a `detail` naming the re-invoke error (#3408); `skipped` is a no-verdict path only: a pre-verify git plumbing failure, which since #5172 fails the stage category C, or a gate that never ran the command, #3983) + `verify_fix_reinvoke_error` per failed fix-Invoke attempt (#804) + `verify_infra_flake_retry` when an infrastructure failure is absorbed (once per stage) + `verify_gate_timed_out` when the runner's own `executor.verify.timeout` killed the LAST verify before a verdict (#3383, see "Timed-out gate" below; the matching `verify_run` carries `timed_out:true`, `timeout_seconds`, `elapsed_seconds`) + `verify_fix_noop` per detected no-op fix iteration and `verify_flake_rerun` when the once-per-stage flake re-run settles (#4036, see "No-op fix iterations and the flake re-run" below; a passed flake re-run adds `detail` + `flaky_tests` to `verify_summary`). The absorb matcher is `isVerifyInfraFailure` (#972, widened by #2645/#2718/#3901), which claims five DIFF-INDEPENDENT signature classes: a testcontainers container-start timeout (`isTestcontainersStartFlake` — `context deadline exceeded` + a container-start marker); golangci-lint global-lock contention (`parallel golangci-lint is running`, the signature two concurrent local implement stages produce); testcontainers-go's port-not-found rendering (`isTestcontainersPortFlake` — `port "9000/tcp" not found`, requiring `port` as a whole WORD (a leading `\b`, so `airport "9000/tcp" not found` does NOT match) plus digits + `/` + a lowercase protocol inside the quotes, the #2718 occurrence on run 2187fa4c where a MinIO container failed in a package the change never touched); an unreachable Docker daemon (`isDockerDaemonUnavailable` — `cannot connect to the docker daemon` / `is the docker daemon running` / `dial unix /var/run/docker.sock`, the marker set this repo's own `isDockerUnavailable` test helpers already treat as environment); and a Go build-cache entry that vanished under the build (`isGoBuildCacheEntryVanished` in `gocachevanish.go` — `[0-9a-f]{2}/[0-9a-f]{64}-[ad]: no such file or directory`, cmd/go's `DiskCache.fileName` shape bounded on both sides so a 63- or 65-hex name never matches, with no `go-build` prefix so the container gate's `/gatecache/gocache` matches too; #3901, where a host `go clean -cache` broke run 26ede2f1's verify with `could not load export data: … no such file or directory` and the runner recorded it category A). A SIXTH class — a `signal: <name>` death (`isReverifyInfraFailure`) — is admitted at the pre-push strict re-verify ONLY, see below.
The flake absorption covers both gates: the fix loop repeats the iteration in place without invoking the fix agent or advancing `iter`; the single-shot gate re-runs `runVerifyCommittedTree` once against the same throwaway headSHA before the reset, and classifies a still-matching second failure as `gitops.ErrVerifyInfraFailure` (**category-C**) rather than `ErrCommittedTestsFailed`.

Log lines: `verify_fix_reinvoke` (carrying `prompt_bytes`, `output_bytes`, `output_elided_bytes`, #3408), `verify_fix_noop` / `verify_flake_rerun` (mirroring the trace events) and `verify_flake_rerun_refunded` (a flake re-run failed inside the change and was refunded, #4036), `verify_fix_scope_refolded` (`{event, run_id, stage_id, iteration, added}` — a mid-loop re-fold grew the scope, #3434), `verify_fix_reinvoke_error`, `verify_fix_reinvoke_exhausted` (every fix re-invoke attempt failed after a red verify — non-blocking, `verify_summary` outcome `failed`), `verify_fix_skipped` (pre-verify git plumbing failure only — `verify_summary` outcome `skipped`, and the stage fails category C with the `verify_gate_skipped:` lead, #5172), `verify_infra_flake_retry`, `verify_autoformatted`, `verify_gate_timed_out` (`{event, run_id, stage_id, iteration, form, timeout_seconds, command}`, #3383), the LOG-ONLY `verify_scoped_prepass_skipped` (`{event, run_id, stage_id, iteration, mode}` — an iteration with a non-empty package set ran the full form directly, skipping the #3315 scoped pre-pass under the resolved `executor.verify.scoped_prepass` mode (spec, else the deprecated `FISHHAWK_GATE_SCOPED_PREPASS` host fallback, else `auto`; #5693, #6000); see [runner/README.md](../../README.md) § "Scoped verify"), and the LOG-ONLY `verify_autoformat_skipped` (one line per non-firing auto-format branch, carrying a `reason` — `already_absorbed` / `no_eligible_files` / `formatter_failed` / `no_change`).

**Auto-format absorb (#3316).** A failed verify whose golangci-lint findings are EXCLUSIVELY gofmt/goimports formatting findings is a failure the fix agent cannot fix better than a formatter can — run 453b5e3b (#2817) burned BOTH verify iterations and failed category-A on a single `File is not properly formatted (gofmt)`. The absorb sits immediately after the infra absorb and BEFORE the exhaustion check, so a format-only failure on the LAST iteration is absorbed rather than demoting the stage: it runs `golangci-lint fmt` over the stage's eligible in-scope Go files and, when the formatter ACTUALLY CHANGED something, repeats the iteration (re-stage, re-commit, re-verify) without invoking the fix agent and without advancing `iter`. The reformatted bytes are ordinary working-tree edits, so they fold into the loop's single converged scope-only commit — authorship and the one-commit-per-stage invariant are unchanged by construction.

- **Classifier** (`isFormatOnlyLintFailure`): parses golangci-lint v2's deterministic per-run summary block — a `N issues:` header followed by `* <linter>: <count>` bullets — collecting EVERY block in the output, because `scripts/test lint` iterates the workspace's modules and each failing module prints its own. It returns true only when at least one block was found, every bullet names `gofmt` or `goimports`, and each block's bullet counts SUM to its declared total; a truncated or interleaved block (where a non-format bullet could have been cut off) fails closed to false. Verified against golangci-lint v2.13.2 with this repo's `.golangci.yml`: a gofmt-only failure renders `1 issues:` / `* gofmt: 1`, a mixed formatter failure renders `2 issues:` / `* gofmt: 1` / `* goimports: 1`, and adding a revive finding adds `* revive: 1`. Because `scripts/test verify` runs its lint leg FIRST and aborts before the test loop, a lint-leg failure's output never carries test output, so a true classification implies formatting is the only thing wrong.
- **At most ONE formatter invocation per stage, full stop.** The once-flag is consumed on any invocation ATTEMPT — set before the formatter runs — so the errored and changed-nothing branches spend it too. It is NOT consumed when no eligible file exists, because no invocation happened.
- **File eligibility** (`eligibleAutoformatFiles`): the formatter is applied ONLY to REGULAR, NON-SYMLINKED, in-scope, on-disk `.go` files under the repo root. A lexical escape check is followed by an `os.Lstat` walk of every ancestor directory and of the leaf — `os.Lstat`, NEVER `os.Stat`, which FOLLOWS links and would let a scope path that IS a symlink resolve to a regular file and be handed to the formatter, which then rewrites the link TARGET. A symlinked leaf OR any symlinked parent directory is rejected, so the scope-only write guarantee holds through the filesystem and not only lexically. The existence filter is separately load-bearing: `golangci-lint fmt` exits 3 (`failed to process files: lstat <p>: no such file or directory`) as soon as it reaches a missing path argument, so one deleted scope file would turn every absorb into an errored no-op. **What the symlink rejection buys, and what it does not:** it rejects a scope entry that IS a symlink, or that sits under a symlinked parent, AT THE MOMENT OF THE CHECK — it closes the STATIC symlink escape, and that is the whole of its guarantee. It does NOT defend against an adversarial CONCURRENT swap: eligibility finishes before `runAutoformat` hashes the files and before the formatter subprocess reopens them, so a leaf or a parent directory replaced with a symlink inside that window can still redirect a write. That residual is ACCEPTED rather than closed, because the only actor able to perform such a swap is code from the diff under test, and that code already has direct write access to the worktree and to paths outside it — the formatter path grants no capability the untrusted diff does not already have, so this is not a privilege boundary the absorb is responsible for holding. Making it TOCTOU-proof would need open file descriptors and `/dev/fd` paths handed to a formatter that does not accept them, a large and fragile change out of proportion to the risk.
- **All eligible files, not the files the lint output names.** Deliberate and operator-ratified: parsing per-finding paths out of untrusted lint output would add a SECOND untrusted-input parser for no benefit, and the formatter is a no-op on an already-formatted file.
- **No shell.** The formatter is executed through `runBoundedGateArgv` — the argv sibling of `runBoundedGateCommand`, carrying the identical containment contract (bounded child context, Setpgid + process-group SIGKILL, default-deny `sanitizedGateEnv`, isolated lint cache). Paths are argv elements, so a scope path containing shell metacharacters cannot inject a command. `runBoundedGateCommand` became a one-line delegate passing `[]string{"sh", "-c", command}` rather than a second exec path, which its own doc comment forbids.
- **Accepted residual.** Verify output is UNTRUSTED — influenced by the diff under test — so a test that prints a fabricated format-only summary block can trigger ONE no-op formatter run for the whole stage. The bound is strictly tighter than the existing `isVerifyInfraFailure` residual: because the absorb requires the formatter to have ACTUALLY changed a file before repeating the iteration, a spurious classification on an already-formatted tree adds ZERO extra verify runs and falls straight through to the agent. It can never turn a red tree green — the branch never sets `passed`, and the push still proceeds only on an explicit `passed` verify outcome.

The fix re-invocation is bounded against transient agent-API failures by `maxFixInvokeInfraRetries` (=2) in-place retries per outer iteration that do NOT advance the iteration counter. Exhaustion is NON-BLOCKING (the stage proceeds to push, never category-A) but is recorded honestly (#3408): the committed-tree verify verdict WAS reached and was red, so `verify_summary` carries `outcome=failed` with a `detail` naming the re-invoke error and the loop logs `verify_fix_reinvoke_exhausted` — the implement review's binding rules read `failed` as authoritative, where the earlier `skipped` label read as indeterminate. `outcome=skipped` + `verify_fix_skipped` remain the pre-verify git plumbing path, where no verdict exists, and that path fails category C (#5172). A deterministic `agent.ErrPromptTooLarge` (below) is NOT retried in place: the loop breaks after the first attempt, since the same prompt fails identically.

**Bounded fix prompt (#3408).** Both adapters pass the whole prompt to the agent as ONE argv string (`claude … -p <prompt>` / `codex exec … <prompt>`), so an unbounded `CombinedOutput` embedded in the fix prompt can push the spawn past the OS execve limits — Linux caps a single argument at `MAX_ARG_STRLEN` (32 pages, 128 KiB on 4 KiB pages) and macOS caps total argv+envp at `kern.argmax` (1 MiB) — and `fork/exec` dies with `E2BIG` before the agent sees a byte. `boundVerifyFixOutput` keeps a fixed head+tail window — `verifyFixOutputHeadBytes` (16 KiB, the lint-first abort) + `verifyFixOutputTailBytes` (48 KiB, the `--- FAIL` / `FAIL pkg` lines) — joined by an explicit marker line naming the exact elided byte count; output at or under 64 KiB is embedded unchanged. The head is snapped to a line boundary inside its window when one exists. The tail is snapped to a line boundary inside its window when one exists AND the snap keeps at least `verifyFixOutputTailFloorBytes` (4 KiB); otherwise it falls back to the raw tail byte window (#3431) — a degenerate window whose only newline is its final byte (one very long once-terminated line) would otherwise snap to 0 kept bytes and elide the failure lines the tail exists to preserve. The fallback ENLARGES the retained tail relative to the line-snapped excerpt (from under the floor up to the full 48 KiB raw window), never shrinks it — the invariant that holds in every branch is that the retained tail never exceeds the original 48 KiB window, so the bound below still holds. The full output stays on the `verify_run` trace event.

**Retained failure-signal lines (#4036).** A long multi-module verify output used to bury the failing test name in the elided middle, so the fix agent was re-invoked without it. When the elided region carries failure-signal lines (`--- FAIL: `, `FAIL<TAB><pkg>` / `[build failed]`, `panic: `, `WARNING: DATA RACE` — `isFailureSignalLine`), `retainFailureSignalLines` (`verifyfailures.go`) keeps them inside a SEPARATE `verifyFixOutputSignalBytes` (16 KiB) budget: pass 1 reserves every signal line in order (each capped at 1 KiB with an explicit truncation suffix, each reservation also paying for a worst-case `...` separator) until the budget is spent, counting the rest as omitted; pass 2 spends what remains on context (2 lines before, 4 after each kept signal line), merging overlapping windows and separating disjoint ones with a `...` line. The block is framed between `[retained failure-signal lines from the elided region:]` and `[end of retained failure-signal lines]` after the marker, which then states how many signal lines are retained (and how many were omitted over budget); the elided count excludes the retained source bytes, so head + elided + retained + tail still equals the output length. A middle with NO signal line returns exactly the pre-#4036 excerpt, byte for byte. **The verify-output component is therefore bounded at head (16) + signal (16) + tail (48) = 80 KiB plus fixed framing, which with the ~5 KiB scope/recipe blocks stays under the 128 KiB Linux limit (`TestRunVerifyFixLoop_FixPromptBounded`, `TestRunVerifyFixLoop_FixPromptKeepsBuriedFailure`); the instructions/env remain unbounded, and a residual overflow surfaces loudly as `agent.ErrPromptTooLarge` (`err_class=prompt_too_large`) rather than a raw `fork/exec` string.**

**No-op fix iterations and the flake re-run (#4036).** A fix agent handed a failure in a package the change never touched has nothing to fix; before #4036 it returned with no edit, the loop re-verified the identical tree, and a flaky test that passed second time read as a successful fix (or a reproduced one burned the budget into category A). The loop now detects a **no-op fix iteration**: a SUCCESSFUL fix re-invoke ran since the last verify AND this iteration's scope-only tree (`gitRevParseTreeOf` on the throwaway commit) is byte-identical to the tree the previous verify FAILED on (`isNoopFixIteration`). The `fixedSinceVerify` conjunct is what keeps an infra / auto-format absorb or lock-contention re-run — which repeats the verify on an identical tree WITHOUT invoking the agent — from reading as a no-op. An unresolvable tree leaves detection off (the pre-#4036 loop). Edits only to out-of-scope files are correctly a no-op: they are dropped from the committed tree anyway. Every detected no-op emits `verify_fix_noop` `{iteration, tree_sha, relation, failing_tests, failing_packages, admitted}`, where `relation` (`verifyFailureScopeRelation`, over the output the fix agent was GIVEN, parsed by `parseVerifyFailures`) is:
- `inside` when ANY package reported `[build failed]` / `[setup failed]` (a compile break this change caused in a dependent package is a deterministic artifact defect, never a flake — #4036 approval condition 1), or when ANY failing import path equals a scoped package dir or ends with `/<dir>` — a suffix collision errs toward inside, today's behavior and the fail-safe direction;
- `unknown` when no failing package was parsed, the scoped package set is empty, or it contains the module root `.`; and when no parsed package is inside but the parsed list is LOSSY (`pkgsLossy`): `parseVerifyFailures` caps the list at 10 packages and each import path at 200 bytes, so a package dropped past the cap — reachable now that a multi-module verify aggregates every module's `FAIL` lines — or a path cut before its scope-matching suffix may be the in-scope one, and "every package is outside" cannot be decided;
- `outside` otherwise: EVERY failing package is outside the change's scoped packages, read from a complete, untruncated list.

Only an `outside` no-op is **admitted** as the FLAKE RE-RUN, and only ONCE per stage (`flakeRerunSpent`); the verify then settles it, with the infra and auto-format absorbs keeping priority (an absorb's in-place repeat keeps the flake-re-run marker):
- **passed** — the identical tree passed the full form: `verify_flake_rerun{outcome:passed}`, and `verify_summary` stays `outcome=passed` but carries `detail` `verify_flake_rerun: the fix agent made no change and the identical tree passed on re-run; the earlier failure did not reproduce. Flaky test(s) outside this change's packages: …` plus a `flaky_tests` array. The detail rides the existing `verifySummaryEvidence.Detail` into the implement review — no gate_evidence wire change;
- **failed outside** — the failure reproduced entirely outside the change on an identical tree: `verify_flake_rerun{outcome:failed}`, no fix re-invoke, and the stage fails **category C** (retryable in place) with a `verify_failure_outside_change:` lead naming the test(s) and telling the operator to retry, fix the test on the base branch, or route a fix-up if the change did cause it. Evaluated after refused / unavailable / timed-out / lock-contended / host-overloaded (each names a more specific cause), before the category-A arm;
- **failed inside / unknown** — this no-op iteration is REFUNDED (`iter--`, `verify_flake_rerun_refunded` log line): it consumes no fix iteration, and the loop falls through to the ordinary fix re-invoke.

Accepted residuals: verify output is UNTRUSTED (the diff influences it), so a fabricated `FAIL` line can only relabel a red outcome from A to C or annotate a pass — never turn a red tree green, because a pass still requires the real full-form verify to exit 0 on that tree and the #960 verified-tree invariant is untouched. (#4229's outside-only absorption, below, is the one path where a red full verify becomes a pass; it still needs `scripts/test`'s nonce-gated attest and a real scoped re-run of EVERY parsed failing package to exit 0, so a fabricated `FAIL` line can only add packages to that re-run.) Category C can mislabel a genuine cross-package runtime break the fix agent wrongly judged unrelated (the change edits `pkg/a`, a test in a non-scoped dependent package fails at runtime, and the agent leaves it); it requires an identical tree after a fix re-invoke, at least one parsed failing package and EVERY failing package outside the scope, and the reason says to route a fix-up if the change caused it. Pinned by `verifyfailures_test.go` (pure tables + one real-loop test per mode).

**Terminal, non-compounding (DECISION c2):** the loop lives OUTSIDE the ADR-023 self-retry `for{}` loop so exhaustion can never call `RetryStage`; total agent invocations are capped at `max_iterations + 1`, plus at most ONE refunded no-op fix re-invoke per stage (#4036 — a flake re-run that fails inside the change does not consume a fix iteration); fix-iteration `Result.Events` + tokens fold into `res` and `EmitStage` fires after the loop (honest ADR-030 cost). Wall-clock bound: `(max_iterations+1) × (executor.timeout + verify.timeout)` PLUS at most one extra `verify.timeout` per in-place absorb — the loop's two absorbs (`verify_infra_flake_retry`, `verify_autoformatted`) each repeat an iteration WITHOUT advancing `iter`, and each is bounded to once per stage. The AGENT-invocation cap is unaffected by the absorbs: neither re-invokes the agent. The #4036 flake-re-run refund is the one exception, bounded to once per stage: it adds at most one fix re-invoke plus one verify. Since #4023 each gate phase's verify-execution time is also capped by the gate budget (§ "Gate budget").

**Single-shot committed-tree gate (#802):** `runVerifyGateCommitted` is the `max_iterations == 0` sibling on the implement push path — it runs the verify command ONCE against the committed scope-only worktree (reusing `StageScoped`/`commitVerifyWIP`/`runVerifyCommittedTree`/`gitResetSoftHEAD1`) and demotes to **category-B** via `gitops.ErrCommittedTestsFailed`; category-C via `gitops.ErrVerifyInfraFailure` (a post-absorb persistent infra signature, #2645, or a gate-isolation refusal, ADR-063) — mapped at the call site by `committedGateFailureCategory` (#3449) — the language-agnostic twin of the #728/#800 Go gate.
A pre-verify git plumbing failure (stage / throwaway commit / rev-parse) means the gate never ran, so it fails category C (`ErrVerifyInfraFailure` + `errVerifyGateSkipped`, reason led by `verify_gate_skipped:`) with no in-place re-run (#5172); the nothing-staged no-op still passes, and a post-commit `gitResetSoftHEAD1` failure is fatal. Only `--no-pr` and non-implement stages keep the working-tree #441 `runVerifyGate` (category-A).

**Verified-SHA invariant (#960):** both gates return the verified throwaway commit's tree hash (`gitRevParseTreeOf`, fail-closed when a pass's tree can't be resolved). `runVerifyCommittedTree` returns an explicit `passed|failed|skipped` outcome string (replacing the lossy ok bool) and stamps `verify_run` with `tree_sha`.
The pre-push `VerifyCommit` closure in `openPRAndShipArtifact` enforces tree-hash equivalence — `verified_tree_match` / `verified_tree_mismatch` / `pushed_tree_reverified` log events, with a strict re-verify on mismatch; a genuine red re-verify is `gitops.ErrPushedTreeNotVerified` → category-B before the push (a verify-lock refusal, an exit-75 temporary failure and a gate-infrastructure `skipped` re-verify are category C — see "Verify-lock contention is category C" and "Verify exit-code contract" below). Since #3383 this site reads `runVerifyCommittedTree`'s disposition for the timed-out case (see "Timed-out gate" below): a re-verify the runner's own timeout killed wraps `gitops.ErrVerifyInfraFailure` → category C, skips the absorb re-run, and never `ErrPushedTreeNotVerified`. It also reads the exit-code dispositions (73 / 75) and, since #5408, `gateLaunchFailed` (a container launch failure wraps `gitops.ErrVerifyInfraFailure` + `errGateContainerUnavailable`, category C). Every other failure keeps the `isReverifyInfraFailure` split unchanged.

**Timed-out gate → category C, no absorb, no fix agent (#3383).** Every gate exec (`execBoundedHostArgv`) SIGKILLs the command's process group when `executor.verify.timeout` expires; before #3383 the gate sites treated the resulting `-1` exactly like a red tree — the fix loop handed a no-verdict fragment to the fix agent and demoted category-A, the single-shot gate wrapped `ErrCommittedTestsFailed`, the #960 re-verify wrapped `ErrPushedTreeNotVerified` — and the recorded reason ended mid-line at `>> > ./runner` with zero `FAIL` lines (run 6db228d0, four wasted fix iterations). Now: (1) the host-exec seam returns a THIRD value, `timedOut` (the runner's OWN child-context deadline expired while the parent context was live and the command did not return success — a parent cancellation, i.e. a runner shutdown, stays `-1/false`), and `runBoundedGateArgvDisposed` / `runGateInContainer` (which still issues the `rm -f` KillArgv) / `runVerifyCommittedTree` surface it as the fifth `gateDisposition`, `gateTimedOut` (`timed_out`; `neverExecutedInfra()` stays FALSE — the gate ran, it reached no verdict) — classification reads the disposition, NEVER the output text (#3448 discipline; `TestRunVerifyGateCommitted_SignalDeathStaysCategoryB` and `TestRunVerifyFixLoop_PrintedRefusalLiteralIsNotRefused` remain the negative controls). (2) `runVerifyCommittedTree` appends the runner-authored trailer `--- fishhawk-runner: verify TERMINATED, no verdict ---` (`verifyTimeoutTrailer`, naming the command, form, configured timeout, wall-clock elapsed and the last captured line, and stating what is KNOWN: the output above is INCOMPLETE, any FAIL/panic lines above are real, the ABSENCE of FAIL lines proves nothing — it does NOT claim no test failed) and stamps `timed_out:true` + `timeout_seconds` + `elapsed_seconds` on the `verify_run` event, so the failure_reason, the trace and the gate-evidence `output_tail` all END with the marker. (3) All four sites classify category C with a reason beginning `verify gate timed out:` (`verifyGateTimedOutLead`, mirrored by the backend's `failuresig.AnchorVerifyGateTimedOut` + the `verify_gate_timed_out` catalog entry, which additionally requires category C): the fix loop breaks BEFORE the infra absorb, the auto-format absorb and the fix re-invoke (a timed-out fragment carrying an infra or gofmt literal never buys a second full-timeout run — `TestRunVerifyFixLoop_TimedOutOutputWithInfraLiteralDoesNotAbsorb`); the single-shot gate wraps `ErrVerifyInfraFailure` + `errVerifyGateTimedOut` and skips its absorb; the #960 re-verify wraps `ErrVerifyInfraFailure` and skips its absorb; the working-tree gate (`runVerifyGate`, plan / `--no-pr`) now runs through the same `execBoundedHostArgvFn` seam and its `run()` call site maps `errVerifyGateTimedOut` → C via `workingTreeGateFailureCategory` (`TestRunVerifyGate_TimedOutIsCategoryC` drives `run()`). **The LAST execution's disposition governs** at every multi-execution site: an infra-flake or auto-format absorb re-run that itself times out classifies C with the timed-out lead and never reaches the fix agent (`TestRunVerifyFixLoop_InfraAbsorbRerunTimedOutIsCategoryC`, `TestRunVerifyFixLoop_AutoformatAbsorbRerunTimedOutIsCategoryC`, `TestRunVerifyGateCommitted_InfraAbsorbRerunTimedOutIsCategoryC`, `TestOpenPRAndShipArtifact_VerifiedTreeMismatch_InfraAbsorbRerunTimedOutIsCategoryC`). **Deliberately NO automatic in-place re-run** on a timeout: a flake absorb repeats a verify that fails in seconds, whereas a timed-out verify already spent the whole `executor.verify.timeout` (55m on this repo, #3384) inside a stage whose wall clock the operator sized; a re-run doubles that, buys nothing against a deterministic hang, and risks the backend's implement kill cap terminating the stage with a less diagnosable reason. The operator retries in place (`fishhawk_retry_stage`; ADR-023 `agent_self_retry` may auto-retry C within its budget) or raises `executor.verify.timeout` from a reason that now names the cause. **Residual, stated:** a genuine hang introduced by the diff is now retryable C rather than A — bounded by one verify timeout per retry, by the push decision (origin is touched only on an explicit `passed` outcome, never on the classification), and by the reason naming the module where the output stopped, so a recurring hang is visible as such. A command that exits 0 in the same instant the deadline fires can still be reported as timed out (pre-existing os/exec race, not widened).
The mismatch re-verify emits its own `verify_run` log event, pass or fail, and on pass rebinds the stamped `verified_tree_sha` to the re-verified pushed tree so `verified_tree_sha == tree_sha` holds unconditionally while `pushed_tree_reverified` carries both trees (#969).

**A timed-out-gate FIXTURE has TWO deadline roles, and one deadline for both is the #3587 flake.** `verifytimeout_test.go` runs a REAL hanging process per case, so every case sets `cfg.verifyTimeout` — but the cases differ in what the deadline must allow. An invocation whose expected verdict IS the timeout cannot be changed by a slow spawn, so it keeps the cheap `hangVerifyTimeout()` (`scaledD(500ms)`). An invocation that must COMPLETE inside the deadline for the assertion to mean anything — the absorbed first `exit 3` of `failThenHangVerifyCmd`, the passing scoped pre-pass of `TestRunVerifyFixLoop_TimedOutFullFormNamesTheForm`, the `echo red; exit 3` control rows — is racing `sh` fork/exec, and at 500ms it has no margin over spawn latency on a host running the 4-module `go test -race` loop plus the gate harnesses.
When it loses, the `gateTimedOut` break above fires BEFORE both absorbs, so the fixture's absorb never runs and the test reports a misleading DOWNSTREAM symptom (`formatter invocations = 0, want 1`) instead of the deadline; `scaledD` does not rescue it, because the CI-only 5x factor is 1 on the loaded developer host where it fires. So those fixtures take `fastExitSafeVerifyTimeout()` = `10 * hangVerifyTimeout()` (5s local, 25s under CI's 5x — still ~60x under the 300s sleeper, so the hang stays unmistakable), `TestRunVerifyGate_TimedOutIsCategoryC` carries a PER-ROW timeout instead of one shared 1s (guarded so the integer-second truncation is non-zero, since `VerifyTimeoutSeconds == 0` silently takes the production 10-minute default), and `assertFirstVerifyCompleted` / `assertFirstVerifyCompletedInLogs` assert the first invocation was not deadline-killed BEFORE the absorb/count assertions, so any residual violation names host load and the fixture contract rather than the downstream count.
The margin is pinned by `TestRunVerifyFixLoop_AbsorbFixtureToleratesSlowFirstInvocation`, whose first invocation deliberately sleeps `scaledD(1s)` — above the old budget, below the new one — so reducing the multiplier goes RED deterministically rather than intermittently under load. Read the pin honestly: it proves the COMPLETION MARGIN only. Deadline INDEPENDENCE across invocations is not what it tests; that rests on `execBoundedHostArgv` building a fresh `context.WithTimeout(ctx, timeout)` per invocation. Residual: a large enough load spike still exceeds any fixed deadline — the change raises the margin an order of magnitude and makes a violation self-diagnosing, it does not make the fixtures load-proof.

**Pre-push strict-re-verify infra absorb (#2645).** Both recorded occurrences of a discarded implement pass died here: the committed-tree gate passed, an unrelated merge advanced the base so the real commit's tree differs, and the ONE strict re-verify then failed for an infrastructure reason (a sibling process holding golangci-lint's global lock; a segfaulting `git rev-parse` in an untouched test) — returning `ErrPushedTreeNotVerified`, the one non-retryable category. The re-verify now gets the gates' once-per-stage absorb: a failure matching `isReverifyInfraFailure` is re-run ONCE against the same real headSHA (`verify_infra_flake_retry` log line, each re-verify emitting its own `verify_run`), and only if the retry also fails for an infra reason does the hook return `gitops.ErrVerifyInfraFailure` → **category-C**, retryable in place via `fishhawk_retry_stage`. A failure matching no infra signature still returns `ErrPushedTreeNotVerified` → category-B, and the push decision is unchanged in every case: origin is touched only on an explicit `passed` outcome.

`isReverifyInfraFailure(output, signalRuleAdmissible)` is `isVerifyInfraFailure` PLUS a `signal: <name>` death, and the signal rule is confined to this one site AND gated on `reverifySignalRuleAdmissible`. The "same tree already verified" precondition the #2645 approval condition asked for is UNSATISFIABLE here by construction — the strict re-verify runs only when the gate-verified tree and the committed tree DIFFER — so the admissibility check substitutes the strongest evidence the site does carry: the verified-tree → committed-tree delta must be RESOLVED, non-empty, and touch NO declared scope file (rename records contribute both paths), i.e. every differing path came from the advanced base and the change's own content is byte-identical to what already ran this verify command to completion. When the delta touches a scope file, is unresolved (`tree_delta_unresolved`), or is empty, the signal rule is refused and the failure keeps today's category-B classification. At a committed-tree gate, with no prior pass at all, a signal death never buys the infrastructure claim — a diff can hang until a supervisor kills it, OOM, or crash a subprocess. (The ADR-102 A2 OOM arm, [#5807](https://github.com/kuhlman-labs/fishhawk/issues/5807), is not this text rule: on a memory-bounded runner it reads the container runtime's own `State.OOMKilled` attestation out of band (`gateOOMKilled`), never `signal: killed` text, which stays classified as before.)

Three residuals, all accepted and both bounded to retry churn (never a verified-tree bypass — the push reads the verify OUTCOME, not the classifier, and a retry re-runs the same command): (1) the admissibility check bounds the CHANGE as the cause, not the freshly merged BASE or its interaction with the change, so `signal: killed` / `signal: terminated` can still be rendered when a supervisor kills a verify the base+change combination made genuinely slow or hung; (2) the classifier's input is UNTRUSTED — verify output is influenced by the diff, so a test the agent authored can print the lint-lock line or a `signal: <name>` rendering and steer its own genuine category-B failure to category-C; (3) the #2718 daemon-unreachable class has ONE concrete instance of residual (2) named rather than left abstract — `backend/internal/pgtest/pgtest_test.go`'s own table fixtures carry the daemon-unavailable marker strings AS DATA, so a genuine failure in that package prints a marker in its `--- FAIL:` output and self-classifies as infrastructure, a real loss of parking precision for that one package. It is pinned expecting-true in the corpus (`TestIsDockerDaemonUnavailable`'s pgtest-fixture row, the matching `TestIsVerifyInfraFailure` row, and the delegation mirror's `TestInfraFlake` row), so a later narrowing reddens those rows and prompts an update to THIS paragraph in the same change rather than letting doc and behavior drift. A stage going category-C REPEATEDLY on any of these signatures warrants inspecting the change and the merged base for a hang, and inspecting the failing output for a self-produced signature, rather than blaming the host.

**Third occurrence — run 87962b5b, 2026-08-30 (#3048), and why the absorb correctly did NOT fire.** The pass died at the same site with a `verified_tree_mismatch` line, and both halves of that are worth naming precisely because they read as two defects and are one, plus a design limit.

The `verified_tree_mismatch` was the #960 guard operating NORMALLY, not a second failure. The committed-tree gate verifies a THROWAWAY scope-only commit that is then reset away, so the real staged commit legitimately carries a different tree; the guard NOTICES that and demands the strict re-verify — exactly its purpose. The mismatch was a CONSEQUENCE of the ordinary flow, not a cause. The failure was the re-verify's own non-zero exit.

The #2645 absorb did not fire because `scripts/test verify` ran to COMPLETION and exited non-zero on an ordinary test assertion — a flaky clock-domain comparison in `backend/internal/run/dispatchliveness_test.go` (a Go-side `time.Now()` heartbeat seed compared against a Postgres-container-stamped `dispatched_at`; see the AGENTS.md cross-clock trap bullet). `isReverifyInfraFailure` matches a signature ALLOW-LIST of diff-INDEPENDENT infra signatures, and a completed run with a failed assertion matches none of them. The design's dividing line is **"did the command complete"**, not "is the failure attributable to the diff" — a completed non-zero verify is category-B by construction, so an unrelated flaky test is structurally non-retryable and destroys the implement pass.

That is a design limitation the operator has ruled INTENTIONAL (#3048), not an implementation defect: widening the allow-list to cover assertion failures would let a genuinely-broken change retry itself. The remedy taken in #3048 is therefore to remove the flake AT ITS SOURCE — DB-anchor the comparative seeds so the test carries no cross-clock dependency — rather than to reclassify the gate.

**#3122 — the testcontainers deadline signature IS an allow-list entry; the limitation is the one-shot absorb.** #3122 reported the `backend/internal/postgres` pgtest-exemption leak and asserted the testcontainers Docker-socket deadline signature "is not an entry, so the absorb cannot fire." That is FALSE: `wait until ready: mapped port: ... %2Fvar%2Frun%2Fdocker.sock ... context deadline exceeded` matches `isTestcontainersStartFlake` (checked FIRST inside `isVerifyInfraFailure`), and the issue's own Observed section records `verify_infra_flake_retry` firing on iteration 1 — the absorb DID fire, exactly once. The claim is pinned by the verbatim-#3122 corpus row in `TestIsTestcontainersStartFlake` (`flakeOutput3122`, want=true), so a later narrowing of the matcher reddens a test instead of silently reopening the concern. The real limitation is that the committed-tree absorb is ONE-SHOT per stage: a saturated daemon that keeps timing out past the single re-run still lands category-A — UNLESS the saturation also shows up as a 1-minute load average above `4.0 x` the core count, in which case the #3663 host-load arm below reclassifies it C. Daemon saturation and CPU starvation are not the same condition, so neither arm subsumes the other. The durable fix for #3122 is upstream of this classifier — the Go-side `t.Cleanup` leak repair plus `scripts/test`'s generation-keyed orphan sweep (see `scripts/README.md`), which stop the daemon from accumulating the containers that cause the timeout in the first place; no matcher change was made.

Both pre-push failure messages LEAD with the failing command and a bounded excerpt of its output (`verifyFailureExcerpt`), ahead of the tree-mismatch and `N file(s) excluded as scope drift` accounting that read as a scope problem they were not; the full output is still appended unabridged. `pushFailureCategory` (the extracted push-failure classifier) checks `ErrVerifyInfraFailure` FIRST so the category-C verdict survives an error that also wraps a category-B sentinel.

**Where the test coverage stops (stated plainly rather than implied).** Every #2645 test ends at `pushFailureCategory(err) == "C"` inside the runner — that a category-C stage is then ADMITTED by `fishhawk_retry_stage` is a property of `backend/internal/server/retry.go` (`C → 200`, re-open on the same A/C path), asserted here from code reading with NO cross-layer test in this change. The runner-side claim is: the failure record this path produces carries category `C`. The recovery half is the backend's existing, separately-tested contract, and a cross-layer pin (runner failure record → retry admission) is a follow-up, not something this change verifies.
The single-shot committed-gate call site (`committedGateFailureCategory`, #3449) is now pinned at the same `run()` level: `TestRun_VerifyGateCommitted_HostedRefusal_CategoryC` and `TestRun_VerifyGateCommitted_PersistentInfraFailure_CategoryC` in `main_test.go` assert the SHIPPED `runner_completed` category on the DEFAULT `max_iterations == 0` path, alongside `TestRun_VerifyGateCommitted_DriftExcludedFailureBlocks`'s existing category-B control for a genuine red tree. This is the runner-side claim only; retry admission remains the backend's separately-tested contract above.
See `docs/ARCHITECTURE.md` §4's Verified-SHA invariant bullet.

Full behavior in `docs/ARCHITECTURE.md` §4 step 5; the prompt-wire seam (`verify_command` / `verify_timeout_seconds` / `verify_max_iterations`, #504/#651) is in `backend/internal/prompt/README.md` ("Verify wire").

### Slice gate on a decomposition child ([#5498](https://github.com/kuhlman-labs/fishhawk/issues/5498))

A decomposition child's **non-fix-up implement** stage (`sliceGateApplies`)
replaces the scoped pre-pass plus the (c2) full re-verify with ONE hooked
verify over the slice's reverse-import reach. The parent's fan-in
merge-candidate pass stays the single full verify and the merge precondition.
Contract and reason vocabulary: [runner/README.md](../../README.md) § slice
gate. The wiring lives in `slicegatehook.go`.

- **Arm.** On each non-absorb iteration (after any mid-loop re-fold),
  `planSliceGate` runs over the current scope. If eligible, the loop runs one
  `runVerifyCommittedTreeEnv` with a call-local hook ctx and a nil package set.
  The hook resolves the reach on the materialized clone, after the #4023
  `runTimeout` and before `startVerify`. The (c2) re-verify is skipped, so this
  verify is the deciding one and its tree is the #960 verified tree. form is
  `scoped` when the hook returned packages, else `full`. If phase 1 is not
  eligible, the iteration takes the ordinary #3315/#5693 path: under the
  `auto` default the first iteration runs the full form once, and a
  verify-fix iteration runs the scoped pre-pass plus (c2).
- **Nonce.** Every hooked verify carries a fresh #4229 absorb nonce. It becomes
  `decidingNonce` only when the hook widened to full, so a widened child keeps
  today's outside-only absorb. A scoped deciding verify never absorbs:
  `decideFlakeAbsorb` refuses any non-full form.
- **Outside relation.** Failure classification keeps the declared `scopePkgs`.
  A reverse-dependency failure on a scoped verify is therefore `outside`, as on
  today's (c2) full form. If the fix agent changes the tree, an exhausted
  budget ends category A. If it changes nothing, the #4036 flake re-run
  reproduces the failure and the stage ends category C with the
  `verify_failure_outside_change` lead.
- **Per-tree reach cache.** One reach state lives per loop (and per
  single-shot call), keyed on (tree SHA, scope digest). In-place re-runs on an
  identical committed tree reuse the result with no reload: skipped-gate,
  temp-fail, lock-contention, infra-flake and the #4036 flake re-run. After the
  #3316 auto-format absorb commits its reformat, `carry()` reuses the result
  once for the reformatted tree. An empty tree SHA never caches.
- **Load bound.** The host load runs under `sliceReachLoadTimeout` (2
  minutes), started before any metadata read. The container reach exec runs
  under `sliceReachContainerTimeout` (4 minutes), which bounds that exec only:
  the credential probe, image resolution, the passwd read, the cache-volume
  prepare and the seed keep their own bounds. Neither is charged to nor clipped
  by the #4023 gate budget, so the worst case adds one load per distinct
  verified tree.
- **Isolation (ADR-063; ADR-090 A3.7, amended on #5524).** The hook first
  reads the memoized gate-isolation selection (`sliceGateSelectionFn`), which
  records no gate evidence, and `sliceGateLoaderFor` picks the loader. A hosted
  profile refuses first, whatever the path. Under a non-hosted profile, a host
  path, `clone` (including the unconfigured host exec) or `clone-sandbox`, gets
  the host load (`sliceGateLoadFn`), and the `container` path gets the
  in-image load (`sliceGateContainerLoadFn`, `slicereachcontainer.go`). A
  hosted profile, a refused selection or any other path widens to
  `full`/`gate_isolation_not_host:<selection>`, and neither load runs.
- **Container reach load.** `sliceReachLoadContainer` re-checks the selection,
  then runs one `runGateInContainer` exec of a fixed `sh -c` script over the
  mounted clone, marked `withLaunchMarker`, `withoutGateServices` and
  `withSeedHandoff`. It is not a gate verdict, so it calls no
  `markSeamReached`. The exec's completed seed is handed to the deciding
  verify on the same clone, so a tree pays one seed. The host parses only the
  one result line carrying the exec's nonce. A non-executed disposition, a
  non-zero exit, a timeout and an unparseable result each widen with a named
  `reach_container_*` or `reach_load_failed:load_timeout` reason.
- **`slicereachhelper/`.** The stdlib-only `package main` the container route
  embeds (`//go:embed slicereachhelper/main.go`) and the image's `go` runs. It
  ports `slicereach.go`, re-implementing the Lstat predicate and reading
  `go.work` and `go.mod` through `go work edit -json` and `go mod edit -json`.
  `main_test.go` drives `run()` in-process, `TestHelper_StdlibOnly` refuses
  any non-stdlib import, and `slicereachparity_test.go` builds the lone file
  outside any module and compares its result with `sliceReachLoad`'s on
  shared fixtures.
- **Single-shot gate.** `runVerifyGateCommitted` (`max_iterations` 0) applies
  the same phase-1 plan. All four of its verify calls share one hook ctx: the
  initial run, the lock/temp-fail re-run, the infra-absorb re-run and the
  skipped-gate re-run. Re-runs therefore hit the reach cache, and every form
  label and timeout reason comes from the hook's decision. It still emits no
  `verify_summary`, so the `verify_slice_gate` event is its only gate-shape
  record.
- **Unchanged paths.** These callers have no hook, keep their scope
  byte-for-byte and emit no `verify_slice_gate` event: the #960 pre-push strict
  re-verify in `openPRAndShipArtifact` and its in-place re-runs (a child still
  gets a full pre-push re-verify), the #4229 absorb re-run (its
  `absorbing.dirs` scope), every child fix-up, the merge-candidate pass, diff
  coverage and counterfactuals.
- **Evidence.** Each gate decision appends a `verify_slice_gate` event and logs
  `verify_slice_gate_resolved`, but only when `sliceGateApplies` holds.
  `verify_summary` gains `gate_shape`, `gate_shape_reason` and
  `gate_packages_count`, which are **trace-only**. gate_evidence's
  verify_summary digest (`verifySummaryEvidence`: outcome, iterations,
  max_iterations, detail) does not carry them. On a slice-scoped pass, the
  scoped-shape sentence (patch coverage and the full test loop run in the
  parent's fan-in pass) becomes `detail`, or is appended to an existing passed
  detail. That sentence is the implement review's only view of the shape on
  the loop path. On the single-shot path, gate_shape reaches no gate_evidence
  digest at all.
- **Where the saving holds.** On a host path the saving depends on a warm
  host module cache. On the container path each distinct tree pays one extra
  container exec, and a tree that cannot yield a reach pays image resolution
  and a container start before it widens. A high share of `package_error`,
  `gate_isolation_not_host` or `reach_container_*` reasons in the post-merge
  slice_scoped/full split means the gate is mostly running full.
- The `gateBudgetVerifyForms` comment in `stagephase.go` is not updated here;
  that is a named follow-up.

## Outside-only flake absorption at exhaustion ([#4229](https://github.com/kuhlman-labs/fishhawk/issues/4229))

Maintainer ruling (b) on #4229 relaxes the #960 / #3315 "the verified tree passed the full test loop" guarantee in ONE place: step 7 of `runVerifyFixLoop`, helpers in `verifyabsorb.go`. At the fix budget's TERMINAL failure (`iter == max_iterations`, after the infra, auto-format, lock-contention and #4036 flake-re-run branches had priority), a FULL-form verify failure confined to packages the change did not touch is re-run ONCE, scoped to exactly those packages, and the stage proceeds on that tree if the re-run passes.

**Eligibility (`decideFlakeAbsorb`).** Not a candidate — no event, today's path untouched — unless `verifyFailureScopeRelation` says `outside` (which already excludes a `[build failed]` / `[setup failed]` package, an empty or `.` scope set and a lossy package list). A candidate is refused, with the named reason, when:

| Reason | Refused when |
|---|---|
| `already_spent` | the once-per-pass absorb was already admitted |
| `not_full_form` | the deciding verify was not a full form — the (c2) re-verify or the #5693 direct first-iteration full verify — or its disposition was not `gateExecuted` |
| `parse_lossy` | `parseVerifyFailures` lost any entry (so the absorbed test list is complete) |
| `attest_missing` | no attest line carrying THIS verify's nonce, a duplicate, or a malformed one |
| `patch_coverage_fail` / `patch_coverage_unavailable` | the attest's verdict is not `pass` |
| `module_not_test_failure` | any attested failed module's class is not `tests`, or the list is `undecodable` |
| `package_unmapped` | a failing import path maps to no workspace module (`workspaceModuleMap`, read from the failed verify's COMMIT via `git show`), the map is unreadable, or a dir carries `,` / tab / newline |
| `changed_dirs_undecodable` | the attest's `changed_dirs` is `undecodable` |
| `changed_package_failed` | a failing package's mapped dir is in the attest's `changed_dirs` (the DIFF's non-test packages) or in the plan scope's package set — "outside" is decided from the diff, not the plan scope alone |
| `module_set_mismatch` | the attested failed modules differ from the modules owning the parsed failing packages (catches a failed module with no parsed package) |
| `recurred` | an absorbed test or package ALSO failed in an earlier verify of this runner pass |

**Nonce contract.** Each deciding full form — the (c2) full re-verify, or the #5693 direct first-iteration full verify that runs when the scoped pre-pass is skipped — carries a FRESH 128-bit `crypto/rand` nonce in `FISHHAWK_VERIFY_ABSORB_NONCE` (`runVerifyCommittedTreeEnv`, injected after sanitization) and is the `decidingNonce` the absorb checks; every other verify (the scoped pre-pass, the empty-package-set full form, the absorb re-run) carries no absorb nonce (the slice gate's hooked verify is covered in § "Slice gate"). Since #5825 the empty-package-set full form carries a fresh nonce for the patch-coverage attest only, and `decidingNonce` stays `""` there, so it still never absorbs (§ "Patch-coverage outcome attest"). `scripts/test` captures and unsets it before any child runs and, on a FAILED patch-coverage loop only, prints one `fishhawk-verify-absorb-attest <nonce> patch_coverage=… failed_modules=… changed_dirs=…` line (contract: `scripts/README.md` § "Flake-absorption attest"; shared golden `testdata/wire/verify_absorb_attest.txt`, parsed by `TestParseAbsorbAttest_SharedGolden`; the name and printf are pinned against the real script by `TestVerifyAbsorbNonceEnvNameMatchesScriptsTest`). `parseAbsorbAttest` ignores every line carrying another nonce. The variable is on `gateEnvDeny` (and the CLI's `verifyEnvDeny`), so an ambient value never reaches a scoped verify or the re-run (`TestRunVerifyFixLoop_AmbientAbsorbNonceNeverReachesAVerify`). The full-form output is uncapped on both exec paths (`execBoundedHostArgv`'s `CombinedOutput`, which the container path also reaches).

**The absorb iteration.** An admitted plan sets `flakeAbsorbSpent` and repeats the iteration (`iter--; continue`): re-stage, re-commit, refuse `tree_changed` unless the new tree equals the failed full verify's tree, then ONE `runVerifyCommittedTree(headSHA, dirs)` — the SCOPED form, with no host-load sample, no (c2) and no no-op detection, and NOT counted in `attempts`. Its tree is captured before the reset; a reset failure stays FATAL (#816) and a passed-but-unresolvable tree stays FATAL (#960). Its result is settled by the absorb branch alone, immediately after those checks and BEFORE the disposition / lock-contention / infra-absorb / auto-format branches, so it spends neither `flakeRetried` nor a lock re-run. ABSORBED only on `outcome == "passed"` from a `gateExecuted` gate: that tree becomes the verified tree and `verify_flake_absorbed` is emitted. Anything else is refused `rerun_failed` (executed, red) or `rerun_not_executed` (skipped clone, refusal, unavailable, timeout, a verify-lock refusal, or a staging/commit failure), with `lastOutput` and the form restored to the failed full verify, so the stage ends category A (or host-overloaded C) with today's `FailureReason` byte-for-byte.

**Trace and log.** `verify_flake_absorbed` (`{iteration, tree_sha, packages, package_dirs, tests, failed_modules, patch_coverage}`, folded into `gate_evidence.flake_absorbed` and recorded by fishhawkd as the stage-scoped `verify_flake_absorbed` audit row) and `verify_flake_absorb_refused` (`{iteration, reason, failing_tests, failing_packages}`), each also a log line. An absorbed `verify_summary` stays `outcome=passed` with a `verify_flake_absorbed:` detail stating the tree did NOT pass the full test loop, plus `absorbed_tests`, `absorbed_packages` and `patch_coverage`; a refusal adds `absorb_refused: <reason>` to the failed summary. The seam `flakeAbsorbBeforeRerunFn` (nil in production) runs at the top of the absorb iteration, before the re-stage.

**Residuals, stated.**
- **Once per runner pass.** `flakeAbsorbSpent` and the `recurred` history live in one `runVerifyFixLoop` call; a stage retried in place starts a fresh pass and can absorb once more.
- **A nondeterministic regression can be absorbed once.** A change that makes an untouched package fail INTERMITTENTLY can pass the one scoped re-run. A deterministic break reproduces there and is refused. The backstop is the full ADR-090 merge-candidate verify (§ "Merge-candidate verify pass"), which runs the whole loop again before merge.
- **Only Go files mark a package as touched.** Both the plan scope and the diff identify touched packages from Go files. When a change edits non-test Go in one package and only a fixture in `testdata/` or an embedded template of another, that other package still counts as outside the change. An intermittent failure there can be absorbed once; a deterministic one reproduces in the re-run and is refused.
- **Patch coverage over-counts, never under-counts.** On go1.25.6 `go test -coverprofile` MERGES a failed test binary's profile into the module's profile, so the failing package's own blocks count. The verdict can therefore read higher than a passing run's would; a missing profile renders `unavailable` and refuses.
- **A test-only change never absorbs.** `scripts/test` prints the attest only on the patch-coverage path, which a change with no non-test Go package never takes, so every such candidate refuses `attest_missing`.
- **Untrusted output.** The attest is trusted only through the nonce, which a deliberate same-uid process could read from the verify's environment — no weaker than today, where the same tree's `scripts/test` exit code is already trusted, and absorption still needs a real scoped re-run to exit 0.

Tests: `verifyabsorb_test.go` (pure `TestParseAbsorbAttest`, `TestWorkspaceModuleMap`, `TestDecideFlakeAbsorb` with one row per reason, and the loop-level `TestRunVerifyFixLoop_*Absorb*` cases through the real `runVerifyFixLoop`).

## Patch-coverage outcome attest ([#5825](https://github.com/kuhlman-labs/fishhawk/issues/5825), ADR-157 D2(b))

ADR-157 D2(b) asks, for a head a runner verified, whether the patch-coverage gate ran and passed or found no applicable lines. `scripts/test verify` answers on ONE nonce-bound stderr line, `fishhawk-verify-patchcov-attest <nonce> outcome=<passed|not_applicable|skipped|failed> reason=<token>`, whenever the runner supplied a valid `FISHHAWK_VERIFY_ABSORB_NONCE`. It is the SAME variable, capture-and-unset and shape check as the #4229 absorb attest, so there is no new gate-env entry. The emitting contract (outcome / reason table, emission points, single-line guarantee) is `scripts/README.md` § "Patch-coverage attest (#5825)". The shared golden `testdata/wire/verify_patchcov_attest.txt` is reproduced by `scripts/test-patch-coverage` (p1) and parsed by `TestParsePatchCovAttest_SharedGolden`. Code: `verifypatchcov.go`.

- **No nonce before untrusted code.** `scripts/test` unsets the variable before any child runs and prints no nonce-bearing line until every `go test` child of the run has exited (approval condition 1 on #5825). A test that reads the output stream back cannot learn the nonce from it and forge either attest line. The EXIT trap's narrow-lane stop is best effort, so an abort that had to stop a live lane prints NO patchcov line. That abort exits non-zero, so a merge-candidate pass records `skipped` / `attest_unparseable`; the implement gates record nothing, because a failing gate opens no PR.
- **Injection sites.** Each verify execution gets its OWN fresh `newVerifyAbsorbNonce()` value through `extraEnv`, after the default-deny sanitization (`gateEnvDeny` drops an ambient value). The sites are: the fix loop's (c2) full re-verify, the #5693 direct full form, every slice-gate hooked verify, and the empty-package-set full form (patch-coverage only: `decidingNonce` stays `""`, so absorb eligibility is unchanged); EACH execution of the single-shot committed gate (`runVerifyGateCommittedAttested`: the initial run and the lock / temp-fail, infra-flake and skipped-gate re-runs); and every EXECUTED merge-candidate pass, depth-1 and train. The scoped pre-pass, the absorb re-run, the #960 strict re-verify and the plain `runVerifyGateCommitted` wrapper carry none.
- **Selection (`parsePatchCovAttest`, `patchCoverageFromVerify`).** Verify output is untrusted, so the runner trusts ONLY a line carrying the nonce it injected into the DECIDING execution. Lines carrying any other nonce are ignored. Exactly one right-nonce line of the exact shape `outcome=<closed set> reason=<[a-z0-9_]{1,64}>` is required; a trailing CR is tolerated. Everything else records `skipped` with a runner reason: `scoped_form` (the deciding verify was not the full form, such as a scoped slice-gate verify), `absorbed` (an absorbed #4229 pass: the full loop did not pass), `no_nonce` (crypto/rand failed), `attest_unparseable` (missing, duplicate, malformed or foreign-nonce), `no_verify_run` (nothing staged) and `reverified_tree` (below). The single-shot gate parses only the deciding execution's output against that execution's nonce, so an earlier run's line is foreign.
- **Recording.** The fix loop's passing settle and the single-shot gate's pass set `cfg.verifiedPatchCoverage` and log `verify_patch_coverage_recorded {run_id, stage_id, outcome, reason}`. A failing gate records nothing, and nothing ships, because no PR opens. The reason stays in the runner log and is never shipped.
- **Capability handshake.** `/pull-request` decodes with `DisallowUnknownFields`, so the runner sends `patch_coverage_outcome` ONLY when the prompt response advertised `supports_patch_coverage_outcome` (`cfg.backendSupportsPatchCoverage`, `mergeCandidateVerifyRequest.ReportPatchCoverage`), following the #3621 / #5412 handshake. Without it every body is byte-identical to today, so an older backend never 400s a report and never strands the stage in `running`.
- **Where it ships.** The success PR artifact (`pull_request_opened`, `openPRAndShipArtifact`; a zero value ships `skipped`), the `fixup_pushed` report and the merge-candidate report (§ "Merge-candidate verify pass"). The backend records it on those audit rows; see `backend/internal/server/docs/merge.md`.
- **Conservative `skipped` paths, by design.** These heads ship `skipped`, which never satisfies D2(b), so they fall back to a local merge-candidate pass. That is the fail-closed direction. (1) The #969 strict re-verify rebind pushes a tree the attest did not cover, so `openPRAndShipArtifact` resets the outcome to `skipped` / `reverified_tree`. (2) Every held-commit PR open (`openHeldCommitPR`: the scope park, the push / pr_open resume and the #4190 reverify resume via `runReverifyResume`) builds its own artifact and writes `patch_coverage_outcome: skipped` when the capability is set. Without the capability it stays byte-identical to `testdata/wire/held_commit_pr_artifact.json`. The reverify resume does run a full verify, but that verify is not attested. (3) The applied deterministic fix-up path records no attestation. (4) An absorbed pass records `skipped` / `absorbed`.
- **Tests.** `verifypatchcov_test.go`: the parser table and shared golden, `TestPatchCoverageFromVerify`, the loop-level `TestRunVerifyFixLoop_PatchCov_*` cases, `TestRunVerifyGateCommittedAttested_*` (including re-run-then-pass from the deciding run), the ship / held-commit / rebind cases and the `run()` wiring `TestRun_PatchCoverage_E2E`. `mergecandidateverify_test.go`: the `*PatchCov*` cases and `TestRun_MergeCandidateVerifyShipsPatchCoverage`.

## Gate budget: the two-budget stage clock ([#4023](https://github.com/kuhlman-labs/fishhawk/issues/4023))

`stagephase.go`, wired in `main.go`. An implement stage alternates between an AGENT phase (an agent invocation is running) and a GATE phase (the agent has exited and the verify gate owns the stage). Each phase has its own budget, and agent time never reaches the gate's. This amends ADR-025's single stage-timeout model.

- **Two clocks.** `executor.timeout` (`cfg.timeout`) bounds each agent invocation only: `agent.Budget.Timeout` is handed afresh to the primary invoke, every verify-fix re-invoke and the base-rebase re-invoke. The gate phase is bounded by its own budget: `gateBudgetVerifyForms` x the EFFECTIVE `executor.verify.timeout` (10m when unset). `run()` builds one `stagePhaseClock` per stage and carries it on the stage context (`withStagePhases` / `stagePhasesFrom`, the `withDecidingGate` idiom), so no gate-function signature changed. Every method is nil-receiver safe: a context with no clock leaves every timeout unclipped, never exhausts and reports nothing.
- **Transitions.** `beginAgent` runs immediately before every agent invocation: the self-retry loop's `invokePrimaryAgent`, each `runVerifyFixLoop` fix re-invoke attempt, and each `reinvokeOnBaseRebaseConflict` attempt. `beginGate` runs when the agent exits: after `invokePrimaryAgent` returns (one phase covering the working-tree gate, the fix loop's first verify, the single-shot committed gate and the #960 strict re-verify), after each fix re-invoke, after the base-rebase re-invoke, and at the start of `attemptDeterministicFixup`'s gate (no agent runs on that path). `beginGate` zeroes the charge, so a fix agent that used 59 of its 60 minutes leaves the next gate phase its full budget. A resumed fix-up whose resume fails falls back to a fresh invoke inside `invokePrimaryAgent`; that fallback stays in the same agent phase.
- **What is charged.** Only verify-EXECUTION wall time: `startVerify` / `endVerify` bracket the exec at the two chokepoints, `runVerifyCommittedTreeEnv` (the fix loop, the single-shot gate, the strict re-verify and the deterministic fix-up apply all reach it) and the working-tree `runVerifyGate`. Clone materialization, staging, commits, diff coverage, counterfactuals and push work are not charged, so slow plumbing cannot starve a later strict re-verify. The verify-lock wait inside `scripts/test` runs inside the verify command, so it IS charged.
- **Clip and exhaustion.** At each chokepoint `gateVerifyTimeout(timeout)` returns `min(timeout, remaining)`. A spent budget returns the `gateTimedOut` disposition WITHOUT materializing the clone or spawning the command. A clipped verify that times out appends `gateBudgetTimeoutTrailer` instead of `verifyTimeoutTrailer`, and its `verify_run` carries the additive keys `gate_budget_seconds` and `gate_budget_exhausted: true`. The five timed-out reason sites (working-tree gate, the fix loop's `verify_summary` detail and `FailureReason`, the single-shot gate, the strict re-verify) render `gateTimedOutReason`, which BEGINS with `verifyGateTimedOutLead` so `failuresig.AnchorVerifyGateTimedOut` keeps matching, and names the gate budget and its derivation when the clock reports it exhausted. Classification still reads only the out-of-band `gateTimedOut` / `errVerifyGateTimedOut`, never text (#3448): an exhausted gate budget is category C, retryable in place.
- **N = `gateBudgetVerifyForms` = 17.** The maximum number of verify executions one gate phase runs without verify-lock contention, walked from `main.go` and enumerated in `stagephase.go` with each call site: the fix loop's iteration (scoped + full), its #3983 skipped re-run, its two #4022 temp-fail re-runs, its #972 infra absorb and its #3316 auto-format absorb (each scoped + full), the #4229 outside-only flake absorb (scoped), then the #960 strict re-verify, its two temp-fail re-runs and its #2645 / #3948 absorb re-run. The single-shot committed gate's own branches (initial, two temp-fail re-runs, infra absorb, skipped re-run) plus the strict re-verify total 9, under 17. Deliberately over-counted: an undercount newly fails a passing tree. `TestStagePhaseClock_GateBudgetVerifyFormsEnumeration` re-derives the sum from `gateBudgetVerifyFormTable`.
- **Verify-lock re-runs.** Excluded from N. Their admission (`verifyLockRerunFits`) reads the gate budget, so a contended re-run the budget cannot cover is refused category C `verify_lock_contended` (`budget_short`) instead of being started and killed mid-wait. Because a re-run needs `600s + executor.verify.timeout` left, a project whose `executor.verify.timeout` is under ~38s (`16 x timeout < 600s`) is never admitted a contended re-run.
- **Phase reports.** `clock.report` is wired to `progressTee.reportPhase`: every transition posts one synchronous, ordered progress report (normally `last_event` `agent_start`, `gate` or `gate:verify`), and every heartbeat carries the clock's snapshot, on the existing stage-progress ingest as the optional `phase`, `phase_elapsed_seconds`, `gate_budget_seconds`, `gate_remaining_seconds` and `gate_verifying` fields. A pass-through tee (no MCP token, e.g. the acceptance stage) posts nothing. A phase report is NOT bounded by `progressReportTimeout` (5s) alone: it first waits for the single-in-flight slot, which can cover an in-flight heartbeat's bearer refresh (`mcpTokenRefreshTimeout`, 15s) and POST (5s), then pays its own refresh and POST, so one transition can block the gate path ~40s against a wedged backend. That latency is never charged to the gate budget: `startVerify` re-stamps its in-flight mark after the `gate:verify` report returns, and `endVerify` charges before its report (`TestStagePhaseClock_ReportLatencyIsNotCharged`, `TestProgressTee_SlowPhaseReportsAreNotChargedToGateBudget`). The MCP stage-wait status derives the current phase's remaining budget from them (`backend/internal/mcpserver/README.md`).
- **Signer progress (#6695).** A pre-gate warning sets `last_event` to “Signer unavailable before verification. Unlock or restart the signer.” Gate transitions preserve it through verification, then the runner clears it. While waiting, the runner sends “Waiting for the commit signer. Unlock or restart the signer.” immediately and every minute between checks. A run-state outage gets a separate message. Recovery or a cutoff replaces the waiting text. These ordered reports preserve the phase and counters. The local `commit_signer` log also records the reason when a report cannot be delivered within the remaining time.
- **Tests.** `verifytimeout_test.go` `TestGateBudget_*`: the agent-near-timeout and fix-reinvoke-near-timeout done-means (a long verify still passes), exhaustion at each of the fix loop, single-shot gate, strict re-verify and working-tree gate (category C, gate-budget reason and trailer, killed at the budget), a spent budget that spawns nothing, and the fix loop's gate → agent → gate reports. `stagephase_run_test.go` `TestRun_ReportsAgentThenGatePhase` drives `run()` and asserts the agent → gate → verifying → gate report order.

## Verify-lock contention is category C ([#3948](https://github.com/kuhlman-labs/fishhawk/issues/3948))

`verifylockcontention.go`. A RUNNER-kind `scripts/test verify` that meets another live RUNNER holder of the per-repository verify lock waits 600s and then refuses. Before #3948 every committed-tree gate read that refusal as a red verify: the #960 strict re-verify returned `ErrPushedTreeNotVerified` (category B, refused by both `retry_stage` and `revive_run`, which strands a decomposition child), and the verify-fix loop spent a fix-agent re-invoke on a tree nobody had judged.

- **Recognition** (by exit code since [#4022](https://github.com/kuhlman-labs/fishhawk/issues/4022)). The verify command exits 73 (`EX_CANTCREAT`) on every verify-lock refusal, and `runVerifyCommittedTree` maps it to `gateLockRefused` (`verifyExitDisposition`, `verifyexit.go`). The #3948 text classifier (`isVerifyLockContended`, three position-anchored `scripts/test` literals) is DELETED: refusal TEXT on any other exit is an ordinary red tree. golangci-lint's own lock line stays with the #2645 infra absorb.
- **Bound** (`verifyLockContentionMaxReruns` = 2). Each gate site re-runs a contended verify in place at most twice, so the verify executes at most 3 times. The single-shot gate and the strict re-verify re-run against the same head SHA. The fix loop repeats the iteration with the absorb's `iter--; continue` shape. The runner adds no sleep of its own: `scripts/test`'s 600s / 2s-poll wait inside each re-run IS the wait, and an idle runner sleep would only miss the release gap between a holder's back-to-back scoped, full and strict verifies. That wait runs inside the verify command, so `executor.verify.timeout` bounds the wait and the verify together. The worst case a site adds is 2 x `executor.verify.timeout`, and a stage can pay it at both the fix loop (or single-shot gate) and the strict re-verify. A re-run that the verify timeout kills while still waiting is classified by the #3383 timed-out path (category C, `verify gate timed out`).
- **Stage budget** (`verifyLockRerunFits`). A re-run is admitted only when the remaining budget covers a full lock wait (`verifyLockWaitBudget`, 600s, pinned to `VERIFY_LOCK_WAIT_SECONDS`) plus one `executor.verify.timeout`. The remaining budget is the smaller of the stage clock's gate budget left in the current gate phase (§ "Gate budget", #4023) and the context deadline, and the `verify_lock_contended` note names which one bound it. `cfg.timeout` bounds each agent invocation and never enters it. In production the gate budget is the live bound: the runner's context carries no deadline. A context with neither a clock nor a deadline always fits. When the budget is short, no re-run starts and the stage ends category C `verify_lock_contended` with a note naming the budget. It does NOT end in a context cancellation mid-verify, which would be classified as a red tree or a timeout.
- **Never the fix agent, never the infra absorb.** In the fix loop the contention block sits after the refused / unavailable / timed-out break and before the infra absorb. It never touches `flakeRetried` and never reaches the re-invoke. In the single-shot gate and the strict re-verify the re-run loop runs before the absorb, and a terminal contention skips it.
- **Classification.** A still-contended gate wraps `gitops.ErrVerifyInfraFailure` + `errVerifyLockContended`, which makes it category C through `committedGateFailureCategory` / `pushFailureCategory`. In the fix loop it is `res.FailureCategory = "C"`. The reason leads with `verify_lock_contended:`, and `verify_summary` carries outcome `failed` with that lead as its detail. The push decision is unchanged: origin is touched only on an explicit `passed`.
- **Events.** `verify_lock_contended_retry` (`iteration`, `rerun`, `max_reruns`) before each re-run. `verify_lock_contended` (`iteration`, `attempts`, `cause`: `reruns_exhausted` | `budget_short`, `command`) when the site gives up. Both are a log line, plus a trace event at the two pre-upload gates.
- **Skipped strict re-verify is category C too.** A strict re-verify whose gate infrastructure never ran the command (outcome `skipped` from a failed temp dir or clone, the `worktree_tmp:` / `clone:` reason) still blocks the push. It now re-runs once through the #2645 absorb and then wraps `ErrVerifyInfraFailure` with a `strict re-verify of … did not run (outcome skipped): <reason>` lead, instead of `ErrPushedTreeNotVerified`. `reverifySkipGateInfraDetail` gates it on a live context and `gateExecuted`. Dispositions that never surface as `skipped` (refused, unavailable, checkout-refused, timed out all report `failed`) are unaffected. A CANCELLED context does surface as `skipped`, because a cancelled clone fails, but it keeps its pre-#3948 category B and does not spend the absorb. `materializeGateCheckoutFn` is the test seam.
- **Residual: the exit code is UNTRUSTED.** The diff can edit the verify command, so a red verify that exits 73 steers itself to category C. At the fix loop the real cost is that the red tree never reaches the fix agent: the loop spends two re-runs and ends category C `verify_lock_contended` instead of re-invoking the agent and, on exhaustion, category A. At the other two sites it trades a category-B park for a retryable C. It is never a verified-tree bypass, because a push still requires an explicit `passed`.

## Verify exit-code contract ([#4022](https://github.com/kuhlman-labs/fishhawk/issues/4022))

`verifyexit.go`. Contract: `docs/spec/workflow-v2.md` § "Verify exit-code contract". `runVerifyCommittedTreeEnv` routes an EXECUTED gate's exit code through `verifyExitDisposition`: 75 (`EX_TEMPFAIL`) → `gateTempFail`, 73 (`EX_CANTCREAT`) → `gateLockRefused`, anything else unchanged. A refused / unavailable / launch-failed / checkout-refused / timed-out gate keeps its own disposition. The outcome stays `failed`, and the `verify_run` payload is unchanged except for the #5812 `no_verdict` declaration below: a 73 carries `lock_contended`, a 75 carries nothing. `TestVerifyExitCodesMatchScriptsTest` pins 73 / 75 / the 600s lock wait against `scripts/test`.

- **Exit 75 (`gateTempFail`).** All three committed-tree sites (the verify-fix loop, the single-shot gate, the #960 strict re-verify) re-run in place up to `verifyTempFailMaxReruns` (2) times. A re-run never spends the #2645 text absorb, never reaches the fix agent and never reaches the exhaustion demotion. A verify still exiting 75 ends category C with the `verify_infra_tempfail:` lead: `res.FailureCategory = "C"` in the loop, `ErrVerifyInfraFailure` + `errVerifyTempFail` at the other two. Events: `verify_infra_tempfail_retry` (`iteration`, `rerun`, `max_reruns`) per re-run and `verify_infra_tempfail` (`iteration`, `attempts`, `command`) on giving up. The text signatures (`isVerifyInfraFailure`) remain the fallback for tools that cannot set an exit code.
- **Container launch failure ([#5408](https://github.com/kuhlman-labs/fishhawk/issues/5408), ADR-102 A1).** `runVerifyCommittedTreeEnv` marks its seam context `withLaunchMarker`, so on the container path the verify argv runs behind `gateiso.WrapLaunchMarker` and `runGateInContainer` maps a runtime 125/126/127 with no launch-marker line to `gateLaunchFailed` (logged `gate_container_launch_failed`) before `verifyExitDisposition` ever sees it; the same codes after the marker stay the command's own status. `gateDisposition.hostUnavailable()` (`gateUnavailable` or `gateLaunchFailed`) drives the single-shot gate's `unavailable` assignments, the fix loop shares its `case gateUnavailable, gateLaunchFailed:` arm, the #960 strict re-verify has its own `gateLaunchFailed` arm, and `neverExecutedInfra()` covers reverify-resume: category C everywhere, never the fix agent. Tests: `TestRunGateInContainer_LaunchMarker`, `TestRunVerifyFixLoop_ContainerLaunchFailedIsCategoryC`, `TestRunVerifyGateCommitted_ContainerLaunchFailedIsCategoryC`, `TestOpenPRAndShipArtifact_VerifiedTreeMismatch_ContainerLaunchFailedIsCategoryC` and the `TestGateDisposition_*` rows.
- **Only `passed` passes ([#3983](https://github.com/kuhlman-labs/fishhawk/issues/3983)).** The fix loop's pass test is `outcome == "passed"`. It used to be `outcome != "failed"`, which read a `skipped` gate (the throwaway clone or temp dir could not be made) as a pass and pushed an unverified tree. A `skipped` gate is now re-run in place once per stage when `reverifySkipGateInfraDetail` qualifies it (`verify_gate_skipped_retry`). It then ends category C with the `verify_gate_skipped:` lead, `verify_summary` outcome `skipped` and no verified tree. The fix agent is never invoked. The single-shot gate does the same, ending in `ErrVerifyInfraFailure` + `errVerifyGateSkipped` instead of its former tolerant nil return. Since [#5172](https://github.com/kuhlman-labs/fishhawk/issues/5172) a pre-verify git plumbing failure (stage / commit / rev-parse) in either gate also ends category C with the `verify_gate_skipped:` lead, without the re-run: `fishhawk_retry_stage` re-runs it. A plumbing failure after a red iteration rules out reverify. An unchanged tree skips the pin (`plumbing_failure_after_red_verify`). A changed tree keeps the last committed attempt for inspection only (#5596). Either way the retry re-runs the agent. The nothing-staged no-op is unchanged.
- **No-verdict declaration ([#5812](https://github.com/kuhlman-labs/fishhawk/issues/5812)).** `verifynoverdict.go`. Every `verify_run` that `runVerifyCommittedTreeEnv` returns with a no-verdict disposition carries `no_verdict`, one value of a CLOSED vocabulary: `refused` (`gateRefused`), `unavailable` (`gateUnavailable`), `launch_failed` (`gateLaunchFailed`), `timed_out` (`gateTimedOut`: the pre-spawn gate-budget exhaustion, the clipped and the per-exec timeout returns) and `lock_contended` (`gateLockRefused`, exit 73) and `oom_killed` (`gateOOMKilled`: the ADR-102 A2 runtime-attested OOM kill of a memory-bounded gate or service container, [#5807](https://github.com/kuhlman-labs/fishhawk/issues/5807); an OOM-attested exit 75 or 73 stays `oom_killed`, A2.2). `stampVerifyRunNoVerdict` sets the key only on an outcome-`failed` payload. An executed verdict (`gateExecuted`, including the tolerant tmp-dir / clone `skipped` returns), `gateCheckoutRefused` and `gateTempFail` (exit 75, routed by its exit code) never carry it, and no `verifyRunEvent` call outside `runVerifyCommittedTreeEnv` is stamped. The value is runner-authored inside the signed bundle and never derived from the verify output. The composer copies it into `gate_evidence.verify_runs[].no_verdict`, mirrored by `backend/internal/bundle.VerifyRunEvidence.NoVerdict` (ModeExact `verify_run_evidence` row; goldens `testdata/wire/gate_verify_run_no_verdict.json` and `testdata/wire/verify_no_verdict_values.json`). Every committed-tree caller inherits the declaration, but only the events the verify-fix loop (including the slice gate's deciding verify) and the single-shot committed gate append reach the trace bundle. The #960 strict re-verify logs its run after the bundle is sealed, and the merge-candidate verify reports through its own report, so neither reaches `gate_evidence`. The backend's trace-time policy re-evaluation (`backend/internal/server/trace.go`; conditions in `backend/internal/server/docs/review.md`) reads the declaration so that a gate which reached no verdict records category C `verify_gate_no_verdict:` instead of B. The runner still sends its `/pull-request` failure report; the trace-time C is kept because `failPullRequestStageWith` sees the stage already failed, and no #4190 reverify checkpoint arms. The never-executed `skipped` gates (tmp-dir / clone, and the stage / commit / rev-parse plumbing skips) carry no declaration and stay category B there (#5833). Residual, as for exit 73: a red verify can exit 73 or hang until the deadline and so declare `lock_contended` / `timed_out`; category C only makes the stage retryable, never a pass. Tests: `TestNoVerdictWire_EveryDisposition`, `TestStampVerifyRunNoVerdict`, `TestRunVerifyCommittedTree_NoVerdictDeclared`, one test per timed-out return (`TestRunVerifyCommittedTree_NoVerdict_PreSpawnBudgetExhausted`, `_ClippedBudgetTimeout`, `_PerExecTimeout`), `TestRunVerifyCommittedTree_ExecutedNeverDeclares`, `TestNoVerdictValues_MatchSharedWireGolden` and `TestVerifyRunEvidence_NoVerdict_MatchesSharedWireGolden`.
- **OOM-killed gate readers outside the verify gates (ADR-102 A2, [#5807](https://github.com/kuhlman-labs/fishhawk/issues/5807)).** A2.4: an attestation read never creates a pass. Each reader checks `gateOOMKilled` BEFORE it reads the output, because under an OOM a test-level FAIL or a compile `build-fail` can be the OOM's own symptom. `classifyGoTestJSON` and `controlBuilt` (`counterfactual.go`) record `error` / `test_command_failed`, never `red`, `green`, `build_failed` or `control_not_built`. They reuse an admitted reason because the backend allow-lists the counterfactual reasons (`testdata/wire/counterfactual_outcomes.json`). `faninTestPackage` (`specialistjob_scan.go`) records package `error` / `gate_oom_killed`, so the fan-in verdict is `inconclusive` / `execution_error`. `probeGoTest` (`specialistjob_kinds.go`) records probe `error` / `gate_oom_killed`, unmatched, so the crosscheck is `inconclusive` / `probe_error`. The fan-in and probe `reason` members are schema-pattern tokens with no backend allow-list, so `gate_oom_killed` needs no schema change. Consequence, accepted: an OOM that coincides with real FAIL lines DOWNGRADES a fan-in or crosscheck `fail` to `inconclusive`, so that job cannot back a blocking first-officer finding until it is re-run after resizing. A tree can induce this by OOMing itself; it is never a `pass`. Tests: `TestClassifyGoTestJSON_OOMKilled`, `TestCounterfactual_OOMKilledNeverRed`, `TestControlBuilt_OOMKilled`, `TestFanin_OOMKilledInconclusive`, `TestCrosscheck_GoTestProbeOOMKilled`. Two exit-code readers are not covered by a dedicated arm. `slicereachcontainer.go` falls into its `disp != gateExecuted` arm (`reach_container_unavailable:oom_killed`). The inventory `go list` path (`specialistjob_kinds.go`) reads the OOM as a non-zero exit, so the job is inconclusive. Neither path reports a pass.
- **Tests** (`verifylockcontention_test.go`). The matcher table includes the position-anchor rows. `TestVerifyLockRefusalSignaturesMatchScriptsTest` is the name pin: signatures, prefix and the 600s budget against the real script. `TestRealScriptsTestRunnerRefusalIsVerifyLockContended` is the executable pin: the real fixture `scripts/test` meets a planted `<test pid>:runner` lock with `FISHHAWK_VERIFY_LOCK_WAIT_SECONDS=0`. The test pid is a foreign live holder because the script's identity is its own `$$`. The pin also asserts that the shell-kind refusal is NOT matched. Behavioural tests: fix loop contended-once-then-pass and always-contended (exactly 3 invocations, hard-coded), plus the short/ample stage-budget rows; the single-shot gate both ways; the strict re-verify both ways (the issue's acceptance case, origin untouched); the skipped strict re-verify, both C and absorbed-then-pushed; and the per-disposition not-reclassified case (cancelled context, refused, unavailable). Failure messages redact every signature, so a failing test in this package cannot itself print a refusal the outer gate would read as contention. Backend half: `backend/internal/run` `TestRetryStage_VerifyLockContendedIsRetryableInPlace` admits the exact rendered reason (pinned by `TestVerifyLockContendedReasonRendering`) for a decomposition child and leaves its parent's `awaiting_children` park untouched.

## Merge-candidate verify pass (ADR-090 D3 / [#4018](https://github.com/kuhlman-labs/fishhawk/issues/4018))

A verify-only pass for a head no runner gated on the committed tree (a base merge by `fishhawk_rebase_run_branch`, a conflict-resolution push, a decomposed parent's fan-in). Served on an `implement` prompt response as `merge_candidate_verify` + `_branch` / `_expected_head_sha` / `_cause`; `mergeCandidateVerifyFromPrompt` returns nil for a half-populated instruction, so every other dispatch is unchanged. Code: `mergecandidateverify.go`.

- **Capability-gated (#4183).** The pass is served ONLY to a runner that advertises `merge-candidate-verify` in `X-Fishhawk-Runner-Capabilities` (`upload.CapabilityMergeCandidateVerify`). An older runner, which would ignore these fields and run a plain implement agent pass on the re-opened stage, is refused `409 runner_capability_missing` before any prompt is built; the backend settles the pass `not_executed` (record-first) and restores the pre-pass gate. `FetchPrompt` does not retry a 409 and `run()` exits `exitFailure` before any agent spawn (`TestFetchPrompt_ConflictIsTerminal`, `TestRun_FetchPrompt_FetchFailure`). Deploy note: rebuild `bin/fishhawk-runner` together with fishhawkd, or every pass is refused until it is rebuilt.
- **Routing.** `run()` takes the pass immediately after the conflict-resolution branch: after `gateIsolation.declare` and the verify-cfg fallback (it needs both), BEFORE the lineage-worktree block and `pinBase`. #3973's declared-base seeding and `cfg.pinnedBaseSHA` are never reached, no agent is spawned, and `CommitAndPush` / `PushCommittedBranch` are never called.
- **The pass.** Fetch the run-branch tip through a transient private ref and publish it to `refs/remotes/origin/<branch>` (`fetchMergeCandidateTip` = `gitops.FetchBaseTip`; no checkout or worktree moves; a concurrent fetch of that shared ref cannot fail the pass, #4835). A tip other than the expected head reports `not_executed` (`head_moved`) WITHOUT running verify — a verdict binds to exactly one SHA. Otherwise `runVerifyCommittedTree` runs the declared command in its FULL form (nil scope set, so `FISHHAWK_VERIFY_PACKAGES` is absent) in the ADR-063 isolated gate, with the usual verify-lock owner env plus a fresh `FISHHAWK_VERIFY_ABSORB_NONCE` (#5825, see "Patch-coverage outcome" below).
- **Classification.** exit 0 → `passed`; a red tree → `failed`. Every outcome that never judged the tree is `not_executed`, never `failed` (a `failed` row is head-bound and routes a fix-up): no verify command, a non-work-tree dispatch dir, a fetch error, gate `refused` / `unavailable` / `timed_out`, a `skipped` gate, an exit-75 temporary failure (`gateTempFail` → `verify_infra_tempfail`; this includes `scripts/test lint`'s `host_toolchain_mismatch` / `gate_image_stale` refusal, [#5453](https://github.com/kuhlman-labs/fishhawk/issues/5453): a stale gate image or host Go after a toolchain-pin bump exits 75 and the tail names the image from `FISHHAWK_GATE_IMAGE_REF`, the `GO_VERSION` pin and the rebuild command, so no fix-up is routed; `TestMergeCandidateVerify_StaleGateImageRealScript` drives the real script), verify-lock contention (exit 73, `gateLockRefused`), a container launch failure (`gateLaunchFailed` → `verify_gate_launch_failed`, [#5408](https://github.com/kuhlman-labs/fishhawk/issues/5408): the runtime exited 125/126/127 before the launch marker, so the command never started), and a runtime-attested OOM kill on a memory-bounded runner (`gateOOMKilled` → `verify_gate_oom_killed: <detail naming FISHHAWK_GATE_MEMORY=<value>>`, ADR-102 A2, [#5807](https://github.com/kuhlman-labs/fishhawk/issues/5807); the first arm of `classifyMergeCandidateVerify`, so an OOM-attested exit 75 or 73 reports it too, and no D6 fix-up is routed). `unavailable` includes a failed container work-tree preflight ([#4392](https://github.com/kuhlman-labs/fishhawk/issues/4392)): git in the gate image could not see the runner-made clone at `/work` (the run df957692 `detected dubious ownership` shape), so the pass reports `not_executed` / `verify_gate_unavailable`, re-triggerable, instead of `failed` / `verify_failed` with an auto-routed fix-up.
- **Report.** The runner sends one `ShipPullRequest(Outcome: merge_candidate_verified)` per pass on a detached two-minute context. It redacts the whole output before taking the last 4 KiB and redacts fetch errors before using them as reasons. JSON escaping can expand a byte to six bytes, so `shrinkMergeCandidateBodyFields` measures the encoded body against 32 KiB. Ordinarily it shortens the failure excerpt from the end, then the output tail from the front. Next it drops summary lists in order (`tests`, `build_failed`, `packages`), marking the summary lossy, then shortens the reason from the end. With a saved path it applies that order to the text below the path and the other fields, reserving the path and a truncation note (see Delivery). The verdict, train anchors and patch-coverage outcome stay intact. A delivered report returns `exitOK` even for a red tree. Delivery failure returns `exitFailure`.
- **Patch-coverage outcome ([#5825](https://github.com/kuhlman-labs/fishhawk/issues/5825)).** Every EXECUTED pass, depth-1 and train, appends its own fresh nonce from `newVerifyAbsorbNonce()` to the gate's `extraEnv` after sanitization (`patchCovNonceEnv`; an empty nonce injects nothing). A `passed` or `failed` result records `patchCoverageFromVerify(verifyFormFull, nonce, out, false)`. That is the attested outcome only for exactly one well-formed line carrying THIS pass's nonce, and `skipped` otherwise (§ "Patch-coverage outcome attest"). A `not_executed` result records nothing, even when the gate ran, because it never judged the tree. The report carries `patch_coverage_outcome` only when the prompt advertised `supports_patch_coverage_outcome` (`mergeCandidateVerifyRequest.ReportPatchCoverage`) AND the result recorded one. Without that capability the attestation adds no field. The launch goldens cover the case without local storage. `merge_candidate_verify_reported` logs `patch_coverage_outcome` and `patch_coverage_reason` when recorded; the reason is never shipped. Side effect: with the nonce set, a FAILED pass's `scripts/test` loop also runs in nonce mode and prints the #4229 absorb attest; the pass ignores it. Tests: `TestMergeCandidateVerifyFromPrompt_ReportPatchCoverage`, `TestMergeCandidateVerify_PatchCovNonceInjected`, `_PatchCovShipsAttest`, `_PatchCovNotExecutedShipsNothing`, `_PatchCovWithoutCapabilityShipsNothing` and the real-gate `TestRun_MergeCandidateVerifyShipsPatchCoverage`.
- **Failure evidence (#4250, #5529, #6613).** An early failure can scroll out of the 4 KiB tail. For a non-passed result the runner selects `merge_candidate_failures` from the whole redacted output and parses `merge_candidate_failure_summary` independently from the same bytes. Each list of failing tests, packages or failed builds holds at most 10 names of up to 200 bytes each. The summary marks loss with `lossy`. A passed report omits both fields. Deploy fishhawkd before a runner that introduces these fields because older servers reject unknown fields.
- **Excerpt selection.** `failureSignalExcerpt` renders in source order within 8192 bytes for a merge candidate or 4096 bytes for implement gate evidence. It reserves a footer for omitted signals and gives priority to test and package failures, panics, data races and column-zero `file.go:line:column:` compiler or vet diagnostics. Each line retains up to 1024 source bytes plus a truncation suffix. The selector then visits each retained failed test and subtest once per round, newest message first, for up to five rounds. An indented `file.go:line:` starts a message, including following continuation lines. Without locations each line stands alone. Blank lines belong to the body. A new test header, verbose test transition or nonblank column-zero line ends it. An oversized preferred message keeps its first line and as many following lines as fit. Each gap within a body counts omitted physical lines separately from the signal footer.
- **Remaining space.** Other primary signals, including panic and race reports, get up to two lines before and four after. Next come column-zero harness `FAIL: <case>` rows and their windows, then older test messages in rounds. Output without substantive failed-test bodies keeps the original windows. Locations group lines regardless of how often they occur. A check followed by more than five later messages can disappear, and even the preferred five depend on available space. Consult the capped runner file when the excerpt falls short. The separate #4036 verify-fix prompt keeps its own signal set and byte accounting.
- **Local copy.** After the gate returns, ordinary, fan-in and train passes save only a `failed` result with `gateExecuted` and a decoded nonnegative `verify_run.exit_code`. A silent failure saves an empty file. Missing, malformed or negative status skips both saving and cleanup. In particular, a host start error still reports `failed/verify_failed` with no save. Redaction runs once before any cut and covers recognized credentials only. Output up to 8 MiB (8388608 bytes) fits intact. Longer output keeps the head and tail around the single marker `\n... [verify output truncated] ...\n` within that limit, giving the tail any odd byte.
- **Location and lifetime.** The dedicated directory is `/var/tmp/fishhawk-verify-output-<effective uid>` on Linux and `/private/var/tmp/fishhawk-verify-output-<effective uid>` on macOS. Nothing else may be put in this directory. The runner refuses directory symlinks, any `.git` entry on the path and a leaf without runner ownership and mode 0700. It exclusively creates `verify-v1-<32 random lowercase hex digits>.log` with mode 0600 outside gate and agent mounts. These modes do not isolate processes sharing a uid. After each eligible attempt that opened the directory safely, cleanup removes files strictly older than seven 24-hour days by modification time. Only same-owner regular files with that exact lowercase name pattern qualify. Cleanup never follows links or descends and skips the attempted name even on collision. After a successful save, it counts the logical bytes of the survivors, including the protected current file. Above 256 MiB it removes peers last modified at least one hour ago, oldest first, breaking ties by ascending filename. A second check's unfinished log already has its final name, so cleanup counts its bytes but protects it for one hour after its last modification. Neither rule removes a file with a future modification time until the clock passes it and the applicable age threshold is met. Recent files or failed removals can leave the directory above 256 MiB. Files may persist on idle hosts, and an older path may already have expired under either rule or host cleanup.
- **Delivery.** After a successful close, `merge_candidate_verify_output_saved` logs `head_sha` and `path`. The path and LF lead the 8192-byte failures text, even without a signal. The file stays on the runner host. Only its path and bounded evidence can reach the audit, ADR-090 D6 fix-up prompt and MCP responses. The runner logs nonempty failures in `merge_candidate_verify_failure_signal` before upload. If transport budgeting shortens a nonempty excerpt below a saved path, line two reads `[failures truncated]`. The note and separators count against both limits. If the other cuts still leave too little room, the note goes first, then the LF, then the end of the path. The uploader recognizes an absolute Unix path of at most 512 bytes on line one ending in a filename of `verify-v1-`, 32 ASCII hex digits and `.log`. A matching line in untrusted output gets the same protection. This formatting rule never authorizes file access.
  A write failure or unavailable storage emits `merge_candidate_verify_output_write_failed` and leaves the excerpt without a saved path. Sweep or partial removal errors emit `merge_candidate_verify_output_cleanup_failed`. Neither warning changes the verdict or enters the report. If any size removals succeed, even during partial cleanup, `merge_candidate_verify_output_size_pruned` logs `head_sha`, `files_deleted` and `bytes_freed` once. Age removals and files already removed by another check do not count.
- **Implement-stage gate evidence (#5529).** `composeGateEvidence` selects the same messages without a path for each non-passed `verify_run`, including superseded attempts. It redacts before selecting both `gate_evidence.verify_runs[].failures` and the last 30 lines / 4 KiB of `output_tail`. A passed run omits `failures`. The backend renders the excerpt as untrusted verify output. `TestVerifyRunEvidence_MatchesSharedWireGolden` pins the shared `verify_run_evidence` contract. Ordinary committed-tree loop and single-shot attempts already record `verify_run.output` subject to bundle packing limits. They do not write local copies. The separate post-bundle strict reverify is outside those events.
- **Tests** (`mergecandidateverify_test.go`): the done-means fixture (branches `a` and `b` each add a `0096_*.sql` migration and verify `passed` alone; their merge verifies `failed`), the moved-head zero-invocation pin, the full-form env, the write-nothing check (HEAD, refs, worktree list and status byte-identical; no pusher call), redaction + bound, the #4250 failure evidence (an early FAIL scrolled out of the tail still named by `MergeCandidateFailures` and the summary, a `[build failed]` compiler error far above its FAIL line retained, passed or unconfirmed signal-free arms ship none, a token on the assertion line redacted, a token in a `t.Run` subtest name redacted from the summary's `tests`, the summary naming a package past the excerpt budget), every `not_executed` arm, a `run()`-level routing test that proves the agent is never invoked and lineage provisioning is never reached, and `TestMergeCandidateVerify_ContainerWorkTreePreflightIsNotExecuted` (the real pass → `runVerifyCommittedTree` → `runGateInContainer` chain on the container path with both runtime seams scripted: a preflight exiting 128 reports `not_executed` / `verify_gate_unavailable` with no gate run, while the control arm's healthy preflight and red gate report `failed` / `verify_failed`). The backend half, that a `not_executed` report routes no fix-up even under a delegating workflow, is `TestShipPullRequest_MergeCandidateVerified_GateUnavailableRoutesNothing` (`backend/internal/server/pullrequest_test.go`). The #5408 launch-marker pair: `TestMergeCandidateVerify_ContainerLaunchMarker` drives the same chain with no-marker and post-marker 125/126/127 and asserts the two 125 arms equal the shared goldens `testdata/wire/merge_candidate_launch_failed_report.json` and `merge_candidate_post_launch_exit125_report.json`; `TestShipPullRequest_MergeCandidateLaunchGoldensMatchWire` (`runner/internal/upload`) pins their wire bytes; and `TestShipPullRequest_MergeCandidateVerified_ContainerLaunchGoldens` posts them through the real handler (the launch failure routes nothing and leaves the head unverified, the post-marker 125 routes one fix-up). The #5807 OOM pair: `TestClassifyMergeCandidateVerify` pins the `gateOOMKilled` arm against an executed control; `TestMergeCandidateVerify_OOMKilled_ReportGolden` drives the same chain on a `FISHHAWK_GATE_MEMORY=512m` runtime whose scripted `container inspect` attests the kill (exit 1, 75 and 73 → `not_executed` / `verify_gate_oom_killed`; inspect `false` → `failed` / `verify_failed`) and asserts the exit-1 arm equals `testdata/wire/merge_candidate_oom_killed_report.json` (the trailer's per-exec gate-container name normalized to `fishhawk-gate-000000000000`), whose wire bytes `TestShipPullRequest_MergeCandidateLaunchGoldensMatchWire` pins too.

### Train candidate pass (ADR-150 D3, [#5647](https://github.com/kuhlman-labs/fishhawk/issues/5647))

A merge-train candidate pass (cause `train_candidate`) verifies the candidate commit C(k) against the diff base C(k-1). The prompt carries `merge_candidate_verify_candidate_id` and `merge_candidate_verify_diff_base_sha` beside the four depth-1 fields, and only a runner advertising `merge-candidate-train-verify` (`upload.CapabilityMergeCandidateTrainVerify`) is served it; any other runner is refused `409 capability_absent` and the candidate is never re-triggered.

- **Fully populated only.** `mergeCandidateVerifyFromPrompt` copies both anchors whenever the cause is `train_candidate` or either anchor is served, and marks the request `TrainIncomplete` unless BOTH are non-empty. An incomplete request reports `not_executed` / `train_request_incomplete` after the expected-head check and never ensures the diff base or runs verify.
- **Diff base.** After the expected-head check the pass calls `ensureMergeCandidateDiffBase` (= `gitops.EnsureCommit`, with the minted token), which refuses anything but a full lowercase object id before running git and fetches a missing commit BY SHA over protocol v2. A failure is `not_executed` / `diff_base_fetch_failed: ...` (redacted). The diff base must then be a PROPER ancestor of the tip (`mergeCandidateIsAncestor` = `gitIsAncestor`): a non-ancestor, the tip itself or a probe error is `not_executed` / `diff_base_not_ancestor: ...`. An ancestor is reachable from the published candidate tracking ref, so it resolves in the materialized gate clone, including from a shallow `actions/checkout`-shaped dispatch clone.
- **Gate env.** The seam is `mergeCandidateVerifyFn = runVerifyCommittedTreeEnv`. A train pass passes the single extra entry `FISHHAWK_DIFF_BASE=<diff_base_sha>`, appended AFTER the default-deny sanitization (the key is on no allow-list, so an ambient value is dropped) and passed into the container path with `-e`. A depth-1 pass passes no diff base. Both kinds also pass the #5825 patch-coverage nonce (see "Patch-coverage outcome" above).
- **Report.** Every report of a train pass (passed, failed, not_executed) ships `MergeCandidateCandidateID` / `MergeCandidateDiffBaseSHA`; both are logged on the started and reported events. A depth-1 body is byte-identical. The backend records a train verdict but does not act on it (#5648).
- **Tests** (`mergecandidateverify_test.go`): `TestMergeCandidateVerifyFromPrompt_TrainFullyPopulatedOnly`, `TestMergeCandidateVerifyFromPrompt_DecodesTrainGolden` (the shared `testdata/wire/merge_candidate_train_prompt.json`), `TestMergeCandidateVerify_TrainRequestIncomplete`, `TestMergeCandidateVerify_TrainGateSeesDiffBase` (the REAL gate, `local` and a shallow `file://` `--depth 1` `github_actions` subtest), `TestMergeCandidateVerify_DepthOneGateEnvUnchanged`, `TestMergeCandidateVerify_TrainDiffBaseUnavailable`, `TestMergeCandidateVerify_TrainDiffBaseNotAncestor` and `TestMergeCandidateVerify_TrainReportCarriesBothAnchors`.

## Policy/review diff base anchoring (#1294 / #1801 / #1975)

The `git_diff` event is the SINGLE source for BOTH the backend policy gate (`policy_evaluated`, e.g. `max_files_changed`) AND the implement-review prompt patch. Both emitters — `computeAndEmitDiff` (the original) and `reemitScopedGitDiff` (the last-write-wins re-emit read by the reviewer, #1801) — resolve the commit-ish the staged index is measured against through the shared `resolveStageDiffBase`, so the two paths cannot drift apart. On a stage carrying a base pin (#3973) it is `merge-base(<pin>, HEAD)` with no fetch (`diff_base_pinned`); on a decomposed parent's fix-up it is the consolidated tip the pass checked out (see "Decomposed-parent fix-up policy increment" below, #4391); on every other unpinned stage (ordinary and decomposed-child fix-ups, every skip/degrade path) it delegates to `resolveDiffBaseRef` and the ladder below, byte-identically. See "Lineage seeding from the declared base and the stage-lifetime base pin" below.

The diff is a 3-dot comparison against the run's fork point (`git diff --cached <merge-base>`), NOT the base-branch tip: a file the base branch added orthogonally after the run branched is absent from the merge-base tree, so it never shows as a phantom deletion inflating the file count (#1294 / ADR-043 rev 2).

**Re-anchoring to the CURRENT base tip (#1975).** When a long-lived run's base branch (`main`) advances remotely and a fix-up folds that advance into the run branch, the LOCAL base ref still points near the original fork point, so `merge-base(<local base>, HEAD)` resolves to that stale fork point and the staged diff folds in the base's unrelated content (the run-98020210 79-vs-45 category-B failure that disarmed re-review, #1932; the run-fc219396 phantom root-README review "scope drift"). To match what GitHub renders on the PR, `resolveDiffBaseRef` — when a remote is configured — first fetches the base branch's CURRENT tip from the remote (`gitops.FetchBaseTip`, the checkout-less sibling of the fix-up/child base fetch, wired through the `fetchDiffBaseTip` test seam) and merge-bases against THAT tip. The base branch name is derived from the base ref via `TrimPrefix(baseRef, "origin/")` (handling both the `main` and decomposition-child `origin/<shared-branch>` shapes).

Fail-open ladder (each rung is byte-identical to the prior behavior it degrades to):

1. **current-tip merge-base** — remote configured, fetch succeeds, and `merge-base(<fetched tip>, HEAD)` resolves → the re-anchored base. Emits `diff_base_reanchored` `{stage_id, base_ref, current_base_tip, merge_base}`.
2. **local-ref merge-base** — reached when the remote is UNCONFIGURED (a bare local repo / offline-by-design host: a configured mode, NOT a degradation — no fetch is attempted and NO `diff_base_refresh_degraded` is emitted), OR when a re-anchor was ATTEMPTED and failed (fetch error, or a fetched tip with no shared local history). Only the attempted-and-failed case emits `diff_base_refresh_degraded` `{stage_id, base_ref, detail}` (a distinct event from `merge_base_unresolved`). Falls through to `merge-base(<local base>, HEAD)`.
3. **tip baseRef** — `merge-base(<local base>, HEAD)` itself unresolvable (unrelated histories, shallow clone, ref not fetched) → logs `merge_base_unresolved` and returns the original tip baseRef (today's 2-dot behavior), never blocking the diff.

The `git_diff` event's `base_ref` label stays the human-meaningful fork-point label (`main`; `origin/<slice-branch>` for a #765 child increment; the bare consolidated tip SHA on the #4391 parent fix-up increment path below), and the recorded `base_sha` (the lineage/audit fork point — ADR-035) is UNTOUCHED: only the commit-ish the diff is measured against re-anchors. The event payload shape is unchanged, so backend decoders stay untouched.

### Decomposed-parent fix-up policy increment ([#4391](https://github.com/kuhlman-labs/fishhawk/issues/4391))

A decomposed PARENT's fix-up commits onto the consolidated head, which already carries every child's fan-in commit. Measured against `main`, its `git_diff` counted the WHOLE fan-out, so the in-band `enforceConstraints` and the backend's `reEvaluatePolicy` (which reads the bundle's last `git_diff`) failed `max_files_changed` category B on ANY fix-up of an over-cap decomposed change (run df957692: 48 files vs a cap of 45). This is the parent analogue of #765's per-child increment base.

- **Signal.** The backend serves `fixup_policy_increment: true` (`upload.FetchedPrompt.FixupPolicyIncrement`, a `CROSS-MODULE WIRE CONTRACT` pinned by `TestCrossModuleWireParity`) ONLY on a decomposed parent's fix-up, derived from the same predicate as its consolidated `fixup_branch`. `fetchPromptToFile` threads it into the runtime-only `cfg.fixupPolicyIncrement`. Absent (an ordinary or child fix-up, a non-fix-up dispatch, a verify-only merge-candidate pass, an older backend) keeps today's cumulative diff.
- **Base.** In `run()`'s fix-up block, right after `fixup_base_established` and BEFORE the near-deterministic apply attempt and the agent, the flagged pass records the tip `checkoutFixupBase` fetched (verified against `fixup_expected_head_sha` when advertised) as `cfg.fixupIncrementBaseSHA` and logs `fixup_policy_increment_base {run_id, stage_id, branch, base_sha}`.
- **Both emitters.** `resolvePolicyBaseRef`'s FIRST arm returns that SHA and logs `policy_base_decomposed_parent_fixup {stage_id, base_ref, cumulative_base_ref}`, so the `git_diff` `base_ref` label is a **bare SHA** on this path, not a branch name. `resolveStageDiffBase`'s FIRST arm measures against `merge-base(<tip>, HEAD)` with NO fetch (HEAD descends from the tip, so this is the tip) and logs `diff_base_fixup_increment {stage_id, base_ref, base_sha, merge_base}`. `computeAndEmitDiff` and `reemitScopedGitDiff` both route through the two helpers, so the in-band check, the verify-fix re-emit and the backend re-evaluation all see only the fix-up's own increment, with no backend policy change.
- **Fail to cumulative, never to smaller.** A tip that cannot be merge-based logs `diff_base_fixup_increment_unresolved {stage_id, base_ref, base_sha, cumulative_base_ref, measured_against, detail}`, naming both the SHA label and the cumulative base actually measured, and falls back to `resolveDiffBaseRef` against `cfg.checkBaseRef` (not the SHA, which it would try to fetch as a branch): today's cumulative chain, which fails toward enforcement. The `git_diff` label stays the SHA there; the log line is what names the base measured.
- **Accepted residual.** A fix-up pass that itself merged the base would count the base's changes in its increment (this path skips the #1975 re-anchor). Fix-ups do not merge the base; that is the separate conflict-resolution pass.
- **Review input is unchanged.** Fix-up re-reviews diff `ComparePatch(base, pushedHead)` from the `fixup_pushed` report, not the bundle `git_diff`. The one reader that changes is the backend's `resolveFixupPriorDiff`: a later parent fix-up sees the earlier fix-up's increment, not the full fan-in diff.
- **Tests** (`fixup_policy_increment_test.go`, real git): `TestResolvePolicyBaseRef_DecomposedParentFixup`, `TestComputeAndEmitDiff_DecomposedParentFixup_MeasuresIncrement` (1 file vs 4 under a cap of 2), `TestResolveStageDiffBase_FixupIncrementUnresolved_FallsBackCumulative`, and the `run()`-level `TestRun_Fixup_DecomposedParent_PolicyBoundedToIncrement` (flag served → exit OK, last `git_diff` is the one file labelled with the tip SHA; flag absent → category B). The backend half is `backend/internal/server`'s `TestShipTrace_DecomposedParentFixup_PolicyBoundedToIncrement`.

## Forge selection: GitHub PR vs GitLab MR (ADR-058 / E45.5, #1859)

The implement-stage push + open path targets a **change-request forge** selected by `--forge` (default `github`):

- `--forge github` (default) — opens a GitHub **pull request** via the `prOpener` seam (`gitops.OpenPRClient`, `Authorization: Bearer`). Historical behavior; unchanged when the flag is omitted.
- `--forge gitlab` — opens a GitLab **merge request** via the `mrOpener` seam (`gitops.OpenMRClient`, `PRIVATE-TOKEN`). Requires `--gitlab-base-url` (e.g. `https://gitlab.com` or a self-managed `https://gitlab.example.com`) — there is **no gitlab.com default**, so a self-managed instance is a first-class target and `parseFlags` rejects `--forge=gitlab` without it. An unknown `--forge` value is rejected at parse time.

`openImplementChangeRequest` (main.go) is the single MR-vs-PR dispatch point: it maps the shared `gitops.OpenPRArgs` onto `gitops.OpenMRArgs` for GitLab — the `--github-repo`/`GITHUB_REPOSITORY` `owner/name` slug becomes the namespaced project path (`url.PathEscape`d into one `%2F`-encoded segment by `OpenMR`), `Head`→`source_branch`, `Base` (`resolveImplementBaseRef`)→`target_branch`, `Title`/`Body`→`title`/`description`. Both openers return the unified `gitops.OpenPRResult` (PR number / MR iid + web URL), so every downstream artifact-upload path stays forge-agnostic.

**Credential (`FISHHAWK_GITLAB_TOKEN`).** On the gitlab forge, `mintImplementToken` skips the GitHub App broker entirely and reads `FISHHAWK_GITLAB_TOKEN` — a GitLab access token with `api` scope (a group/project access token in v0). It authenticates both the run-branch push (via `PushToken` → `http.<host>.extraheader`) and the MR-create REST call. When unset — or set to a whitespace-only value, a deliberate tightening in E45.82 / #3617 over the earlier `tok == ""` test — the stage fails with an actionable error naming the env var and scope. The secret is on the gate (`gateenv.go`) and acceptance (`acceptenv` package) **denylists**, so agent-authored gate code and the acceptance agent never see it.

**Startup preflight (E45.82 / [#3617](https://github.com/kuhlman-labs/fishhawk/issues/3617)).** Before #3617 that credential was resolved only at `mintImplementToken`, i.e. AFTER a complete paid agent pass: a gitlab run whose runner environment lacked the token planned and implemented correctly and then failed at the push as category C. `run()` now refuses at startup instead.

- **The predicate** is `gitLabPushCredentialRequired(stageType, cfg)` — `stageType == "implement" && !cfg.noPR && cfg.forge == forgeGitLab`. That is exactly the set of stages that reach `mintImplementToken`: the three push shapes (`willOpenPR`, `willPushChild`, `willPushFixup`) are each gated on `implement`, and `openPRAndShipArtifact` short-circuits on `cfg.noPR` BEFORE the mint. So a plan stage, an acceptance stage and a standalone `--no-pr` implement are NOT refused for a credential they never use, while a fix-up pass and a decomposition child (both implement, both without `--no-pr` on every supported dispatch path) ARE.
- **Placement** is immediately after the `--no-pr` unsupported-push-path refusal (L1, #2691) and for the same reason: it is the first point at which `stageType`, `cfg.noPR`, `cfg.fixup` and `cfg.decomposedFromRunID` are authoritative (they are derived server-side and served only on the prompt response), and it is strictly BEFORE the lineage-worktree admin lock, the sweep/provision, the lineage lock, the base checkout and the agent invocation. A refusal therefore **burns zero agent tokens and mutates nothing**. The cost is one backend round-trip before the refusal — the same trade the #2691 refusal already makes.
- **The named outcome** is `{"event":"runner_failed","reason":"gitlab_push_credential_missing","detail":…}` followed by `exitFailure`, mirroring the #2691 block so the same #1747 detached-reaper path reports the stage terminal.
- **BOTH runner channels, local and `gitlab_ci`.** The predicate never consults `detectRunnerKind`: a CI job whose `FISHHAWK_GITLAB_TOKEN` CI/CD variable is missing would fail at the push exactly as a local runner does, and the runner reads that variable through the same `os.Getenv` in either channel, so covering both is intended. (Only the MCP server's `runner_credentials` doctor rung is blind to the `gitlab_ci` channel — its process cannot see a CI/CD variable on the GitLab instance. See `backend/internal/mcpserver/README.md`.)
- **One message, two call sites.** Both the preflight and `mintImplementToken` call `resolveGitLabPushToken(getenv)` and return the SAME `errGitLabPushCredentialMissing` value, so the two surfaces cannot drift. `getenv` is injected so the table test drives every branch without `t.Setenv` racing the shared process environment; both production call sites pass `os.Getenv`. Presence is decided **silently** — the token, its length and any prefix are never logged on the success path.
- Pinned by `TestRun_GitLabPushCredentialPreflight` (the real `run()`, one case per predicate branch in BOTH directions, plus a `gitlab_ci`-channel pair and the whitespace case; the refused cases assert zero agent invocations, which is the whole point), `TestResolveGitLabPushToken`, `TestGitLabPushCredentialRequired`, `TestMintImplementToken_GitLab_SharesPreflightError` (the structural proof that the two messages are one value) and `TestMintImplementToken_GitLab_RejectsWhitespaceToken`.

**Runner-kind self-report.** `detectRunnerKind` reports `gitlab_ci` when `GITLAB_CI=true` or `CI_PIPELINE_ID` is non-empty (GitHub signals win when both are present; a bare `CI=true` still resolves `local`). The backend ignores the unrecognized value until #1861 adds the enum member, so shipping the detection first is additive-safe.

ADR-035 lineage/tree-ownership is git-level and remote-shape independent — the push machinery never parses the forge host — pinned by `gitops.TestCommitAndPush_ShapedRemote_LineageIsRemoteShapeIndependent`. The live GitLab walk with real credentials is tracked in #2032 (E45.18).

**Git transport (E45.80 / #3613).** The forge abstraction reaches the GIT layer, not only the REST layer. Every remote URL the runner constructs is derived by ONE seam, `remoteURLFor(cfg, owner, repoName)` (`remoteurl.go`), consumed at four sites: the implement/fix-up branch push (`openPRAndShipArtifact`), the fix-up push-landed `ls-remote` probe (`verifyFixupPushLanded` / `fixupRemoteBranchTip`, which reuses the SAME computed value rather than recomputing it), the conflict-resolution push (`pushConflictResolutionCommit`) and the acceptance scenario-corpus push (`acceptancePersistRemoteURL`). Before #3613 each carried its own `github.com` literal, so a `--forge=gitlab` run pushed at github.com and could not land its branch.

- `--forge github` (or a hand-built config's empty zero value) → `https://github.com/<owner>/<repo>`, byte-identical to the literal it replaced.
- `--forge gitlab` → `<gitlab-base-url>/<owner>/<repo>`, with a trailing slash trimmed so a self-managed root carrying a path prefix composes correctly. The `owner`/`repo` rejoin is lossless for a nested group because every caller splits the slug at the FIRST separator.
- `--forge gitlab` with an empty `--gitlab-base-url`, or an unknown forge, **fails closed** — never a silent gitlab.com fallback. The implement and conflict-resolution sites report a terminal failure; the acceptance scenario push degrades to `persist_skipped` (see below), since that push is best-effort.

The PAT rides the same `http.<host>.extraheader` basic-auth mechanism, keyed to the RESOLVED host: `gitops.authConfigEnv` derives the config key from the URL's own host via `pushHost` and special-cases no host. Pinned by `TestRemoteURLFor_PerForge` (per-mode, including both fail-closed modes), `TestRun_ImplementStage_GitLabForge_RemoteURL` (cross-boundary, the real `run()` entry point), `TestConflictResolutionStage_RemoteURLPerForge`, `TestAcceptancePersistRemoteURL_PerForge`, and the `TestNoHardcodedForgeHostInRemoteURLConstruction` tripwire.

**Non-interactive git (`gitops.NonInteractiveEnv`).** Every `gitops.NewCommand` child carries `GIT_TERMINAL_PROMPT=0` (load-bearing) and `GIT_ASKPASS=/bin/false` (defence in depth), so a git op with no usable credential fails in seconds with a reportable error instead of blocking on a tty prompt. See `runner/README.md` for the full contract and the run f199dcf1 incident it closes.

## Diff-coverage measurement (workflow-v1.6 `diff_coverage`, #1888 / ADR-059)

When the stage's prompt response carries a `diff_coverage` config, `run()`
calls `runDiffCoverageGate` on the implement path, **after** the
committed-tree verify gates (the tree is final and the agent has stopped
writing) and **before** `composeGateEvidence` folds the result into
`gate_evidence`. Implement is the only stage type that measures, which is
why the spec validator rejects `diff_coverage` on every other stage type
(#1888): an absent signal on a declared constraint is a violation, so
allowing the declaration elsewhere would be a guaranteed false RED.

**Measurement only.** It never touches `res.OK` / `res.FailureCategory`. A
coverage shortfall fails the stage through the backend's category-B
re-evaluation of the uploaded bundle, never as an opaque runner abort.

**It always emits evidence when the constraint is configured** — there is
deliberately no "only if there was a diff" guard. Only a **genuinely-empty
diff** (no lines added against the merge base) emits an explicit
measured-with-zero result, because the backend treats an ABSENT signal as a
violation and a legitimately vacuous stage must not be able to reach that
state. (The customer command is not run in that case: there is nothing for
it to measure.) A stage that DID add lines but whose report measured none of
them **fails closed**, naming the unmeasured changed files (E46.7) — see
"Zero WITH added lines is a fail-closed failure" in
`runner/internal/diffcov/README.md`. A clean work tree is **not** proof of
no added lines: HEAD may already be ahead of the pinned merge base (work
committed on the run branch), so when nothing new is staged the runner
measures the committed diff against the merge base instead of
short-circuiting — only a genuinely-empty change set stays the vacuous pass.

**Containment (condition 6).** The customer command is untrusted input and
runs through `runBoundedGateCommand` — the SAME bounded-exec path the
committed-tree verify gate uses: a bounded child context, `Setpgid` plus a
`Cancel` that kills the whole **process group** (SIGKILL to the direct child
alone leaves grandchildren holding the inherited stdout pipe open and
`CombinedOutput` never sees EOF), the default-deny gate-env allow-list from
`gateenv.go` (no runner credential is visible to it), and a per-invocation
isolated lint cache. Do NOT add a second exec path for a new spec-supplied
command, and do NOT widen the env allow-list to make a particular coverage
tool work — that is a separate, explicit decision. `runBoundedGateCommand` is
itself a one-line delegate of `runBoundedGateArgv` (#3316), the argv sibling a
caller uses when it has a list of arguments rather than a command string;
routing through the argv form is how a new caller stays on the ONE
containment implementation instead of adding a second exec path.

**Gate isolation layer (ADR-063 / [#2134](https://github.com/kuhlman-labs/fishhawk/issues/2134)).**
Since #2134 `runBoundedGateArgv` is ALSO the one place the execution PATH is
chosen, so the verify gates, `diff_coverage` and the auto-format absorb inherit
it together and there is still no second exec path. The env is built exactly
as before (sanitized → isolated lint cache → `extraEnv` drop-then-append),
except that `extraEnv` is first copied and the runner's own
`FISHHAWK_TEST_OVERLAP=<0|1>` pin (#5819) appended AFTER the caller's entries
and BEFORE the env and the selection are built. Every path (container, clone,
clone-sandbox) therefore carries exactly one runner-chosen value, the
operator's, read at startup by `configureGateIsolation` through its injected
`getenv` (`gateiso.ParseTestOverlap`: `0` or `1`, empty = `0`, so verify
gates run the sequential loop unless the operator opts in with `1`, while
standalone `scripts/test` overlaps by default; any other
value is a startup config error, exit 2 and `runner_failed reason=config`
naming the variable). No allow-list is widened, so an ambient
`FISHHAWK_TEST_*` key is still dropped. The working-tree gate
(`runVerifyGate`) never passes this seam and pins the same value with
`gateiso.WithTestOverlapEnv`. The host dispatcher carries the variable from
`.env` (`scripts/dev` `_HD_ENV_PASSTHROUGH`), so a change takes effect at the
next stack reload (`scripts/README.md` § "Module lanes (#5819)";
`TestGateEnv_TestOverlapContainment`, `TestRunGateInContainer_TestOverlapPin`,
`TestRunVerifyGate_TestOverlapPin`,
`TestTestOverlap_OperatorEnvReachesScriptsTest`). The env
is what the gate sees on EVERY path; then the process-wide selection
(`gateisolation.go::gateIsolationState.selection`, decided ONCE per process on
the first gate exec from `FISHHAWK_GATE_ISOLATION` × `FISHHAWK_DEPLOYMENT_PROFILE`
× the image request (the declared `gate_container` the fetched prompt carried
— `gateIsolationState.declare`, called by `run()` right after
`fetchPromptToFile` — else `FISHHAWK_GATE_IMAGE`) × its `EvaluateImagePolicy`
verdict under `FISHHAWK_GATE_IMAGE_ALLOWLIST` / `FISHHAWK_GATE_BUILD` × the
detected runtime × the sandbox probe; the
container path additionally reads `FISHHAWK_GATE_SERVICES` /
`FISHHAWK_GATE_POSTGRES_IMAGE` / `FISHHAWK_GATE_CACHE` /
`FISHHAWK_GATE_MEMORY` / `FISHHAWK_GATE_CPUS` (#5663: the per-container bound
`runGateInContainer` sets on the gate spec and the Postgres service, plus the
gate's lowered `GOMAXPROCS` / `FISHHAWK_TEST_P`; `FISHHAWK_GATE_CPUS` is checked
against `gateHostCPUs`, the runner host's count), parsed by
`configureGateIsolation` with the others, so an unknown service, allowlist
entry, cache mode or bound fails startup like a bad mode —
`TestRun_GateIsolationConfigErrorsExitUsage`'s rows) routes:

- **refused** → the refusal text (`gate isolation refused: …`) and `-1`
  WITHOUT executing; the gates classify it **category C** — never an infra
  flake, never a fix-agent re-invoke (`verify_gate_refused`);
- **container** → `runGateInContainer`: fresh EMPTY per-exec caches; the
  runtime CLI's env bound to the validated endpoint BEFORE any runtime call;
  when `FISHHAWK_GATE_SERVICES=postgres`, a fresh `gateiso.PostgresService`
  whose whole lifecycle argv is rendered (and validated) up front; the
  per-exec caller passwd file (`gatePasswdFile` — the image's `/etc/passwd`
  read once per image through the hardened `gateiso.PasswdReadArgv`, only
  its well-formed entries kept (`gateiso.WellFormedPasswd` — the seam returns
  the CLI's combined stdout and stderr, so a cold pull's progress lines would
  otherwise land in the file), only a SUCCESSFUL read cached, written fresh
  per exec; any read or write failure
  DEGRADES to no mount with `gate_passwd_unavailable`, never a refusal);
  under `FISHHAWK_GATE_CACHE=process` (the default; E51.18 / #3967) the
  per-runner-process cache volume for the RESOLVED image
  (`gateCacheVolume`: minted once per process with the run/stage ids
  `run()` bound via `bindOwner` embedded in its name — an exec for a
  different run/stage mints its own, `gate_cache_volume_not_reused` — then
  on EVERY exec `volume create`, the contained prepare helper and a write
  check under the gate's own user pin, each through `execGateAuxArgvFn`
  under its own bound OUTSIDE the gate timeout; any failure DEGRADES that
  exec to the per-exec `GOCACHE` / lint-cache binds with
  `gate_cache_volume_unavailable` naming the step, never a refusal or a
  verdict), mounted at `/gatecache` with `GOCACHE` / `GOLANGCI_LINT_CACHE`
  re-pinned into it before the service env; the
  runtime argv built under the resolved-path socket-mount guard FIRST
  (`gateiso.ForbidSocketMounts` — a refused source returns `-1` with no exec
  AND no seed, so `go mod download` never runs against a checkout the
  container would not have been given;
  `TestRunGateInContainer_MountGuardPrecedesSeed`); THEN, for a verify gate
  only, the work-tree preflight (see "Verify-gate work-tree preflight" below);
  THEN a host-side
  module-cache seed (the host `GOMODCACHE` is a `file://` proxy source, never
  a mount) run under the SANITIZED gate env — never `os.Environ()`, so no
  runner credential reaches the `go mod download` — with `GOTOOLCHAIN=local`,
  and REFUSED before any go process runs when the checkout's module metadata
  (a symlinked `go.mod`/`go.sum`/`go.work`/`go.work.sum` at the root, in a
  `use` directory or in a directory `replace` target; a `go.work` `use` or a
  directory `replace` resolving outside the checkout) would let the seed read
  or write an unrelated host file (`gateiso.ErrSeedCheckout`); a transient
  module-proxy transport failure is re-run at most twice
  (`seedModCacheWithRetry`, `gateseedretry.go`, #5810) after
  `gateiso.VisibleCaches.ResetGoModCache` empties the partial cache, every
  attempt sharing the one `gateSeedTimeout` budget (no re-run starts with
  under 1s left), and `seed_ms` covers every attempt; THEN, with a
  service configured, `provisionGateService` (volume create → `run -d` →
  readiness reading the logs FIRST for the init-complete line, then
  `pg_isready` → the least-privilege role bootstrap), each step under its own
  bound OUTSIDE the gate timeout and ANY failure `gateUnavailable` with the
  gate argv never executed, its `teardownGateService` (`rm -f -v`, `volume
  rm -f`) deferred from before `volume create` so it runs on every exit and
  never changes the verdict — all runtime calls around the gate go through
  the `execGateAuxArgvFn` seam, so `execBoundedHostArgvFn` still carries
  exactly the gate's `run` and its kill, and the test-only
  `gateServiceObserver` (nil in production) sees the ready service before the
  gate exec; the container
  runs `--network=none --cap-drop=ALL
  --security-opt=no-new-privileges --entrypoint ''` with the sanitized env
  crossing via `-e` (`FISHHAWK_GATE_CONTAINER=1` pinned on every exec, the
  service's `FISHHAWK_TEST_PG_URL` applied LAST, its socket volume at
  `/pgsock:ro`, the passwd file at `/etc/passwd:ro`) and the RUNNER's own env going to the runtime CLI BOUND
  to the endpoint the selection validated AND to a runner-chosen docker config
  (`gateiso.Runtime.BindEndpointEnv`:
  `DOCKER_HOST`/`DOCKER_CONTEXT`/`CONTAINER_HOST`/`CONTAINER_CONNECTION`/`DOCKER_CONFIG`/`REGISTRY_AUTH_FILE`
  dropped, the validated socket and the config re-pinned, and the argv opens with
  `--host`/`--url unix://<socket>` — so a docker-context switch between two
  gates cannot redirect a bind-mount request to a daemon the selection never
  validated, and no runtime call reaches the operator's interactive credential
  store; see "Runtime CLI credentials" below), and `rm -f` under the same binding on a detached bounded
  context whenever the exec returned `-1` (killing the CLI does not stop the
  container). Every container exec that reaches the seam logs one
  `gate_container_timing` line (`cache` = `process` | `degraded` | `off`,
  `cache_volume`, `cache_ms`, `seed_ms`, `service_ms`, `exec_ms`,
  `exit_code`) — the per-phase split the opt-in three-way harness
  `TestGateMeasure_ThreeWayFullVerify` (`gatemeasure_test.go`) reads — and
  `gateIsolationState.cleanup()`, deferred by `run()`, removes every cache
  volume the process minted (`gate_cache_volume_removed` /
  `gate_cache_volume_cleanup_failed`, never a panic). For a DECLARED `gate_container` (E51.3 / #2136; the
  `FISHHAWK_GATE_IMAGE` exec path is unchanged, its evidence gains
  `image_source: "env"`) `runGateInContainer` first
  resolves the image (`resolveDeclaredImage`): an inspect / pull of a declared
  `image:` run by `name@<registry digest>`, or an in-repo build of the
  COMMITTED context at the checkout's HEAD after the static Dockerfile guard,
  every runtime call through `execGateAuxArgvFn` under its own bound outside
  the gate timeout. A refused source, Dockerfile or base is `gateRefused`
  before any build call; any pull, inspect, digest or build failure is
  `gateUnavailable`; the gate argv never runs on either. The resolved image is
  recorded under a mutex (`recordResolved`); `runVerifyCommittedTree` marks its
  gate `withDecidingGate`, so the `gate_isolation` evidence carries the FINAL
  DECIDING verify gate's image plus `distinct_images_count` when the stage ran
  more than one (`TestRunVerifyCommittedTree_IsTheDecidingGate`,
  `TestGateIsolationEvidence_FinalDecidingGateImage`), and
  `TestRun_DeclaredGateContainerReachesGateEvidence` pins the prompt golden →
  `declare` → selection → shipped evidence path end to end;
- **clone-sandbox** → `gateiso.WrapSandbox(argv)` (Linux `unshare -rn`) on the host;
- **clone** → the argv on the host — the pre-#2134 behaviour, and what the
  nil (unconfigured) state selects, so every direct `runBoundedGateCommand`
  test is byte-unchanged.

The process-level contract (bounded child context, group SIGKILL,
`CombinedOutput`, the `0 / child-code / -1` mapping) lives in
`execBoundedHostArgv`, reached by every path through the `execBoundedHostArgvFn`
seam. Every gate site — including the `diff_coverage` measurement below —
inherits the selected path, so `--network=none` applies to a customer coverage
command exactly as it does to the verify gate. Long-form contract, env vars,
selection table, mount guard, cache invariant, the gate services (#2137, with
its operator walk and the leaked-service cleanup in `runner/README.md`) and the
e2e fixture table:
[`runner/internal/gateiso/README.md`](../../internal/gateiso/README.md).

**Runtime CLI credentials (E51.26 / [#4046](https://github.com/kuhlman-labs/fishhawk/issues/4046)).**
`gateisolation.go` owns the runner side of `gateiso`'s § "Runtime CLI
credentials" (the contract and the residuals live there):

- **Startup.** `FISHHAWK_GATE_DOCKER_CONFIG` (`gateDockerConfigEnvVar`) is
  parsed by `configureGateIsolation`; a defect (relative path, not a dir, no
  `config.json`, a non-object top level, a bad helper name) is a config error
  naming the variable → `runner_failed reason=config`, exit 2, before any
  backend contact. `gate_isolation_configured` gains `credentials`
  (`anonymous` | `operator_config`), and `selection()` stamps it on a
  container-path `Selection.Credentials` only.
- **The pinned config.** `gateDockerConfig` returns the operator config, or
  mints the runner-owned anonymous one ONCE per state on the first container
  exec (`gate_docker_config_minted`; a mint failure is `gateUnavailable`
  `gate container: docker config: …`; a nil state is refused rather than leak
  a dir). `runGateInContainer` binds every runtime call's env to it.
- **Probes (operator config only).** `probeGateCredentials` runs at site (a),
  in `runGateInContainer` before resolution / passwd / cache / service, over
  the gate image by reference plus the Postgres service image; and at site
  (b), in `resolveBuiltImage` after the content-addressed inspect miss and
  before the build, over the Dockerfile bases. A helper still running at
  `gateCredentialProbeTimeout` (20s) returns `gate container:
  container_credentials_blocked: …` as `gateUnavailable` (category C at both
  gates); a probe the stage's own context cancelled returns `gate container:
  credential helper … probe for … cancelled: …`, never the blocked text. Site
  (b) re-parses the Dockerfile through `parseGateDockerfileFn`, and a parse
  error there is `gateUnavailable`, never a skip into the build. Each probe
  logs `gate_credentials_probe` (site, helper, server, outcome, elapsed —
  never output); probes run on every exec.
- **Pull-failure hint.** Under `anonymous`, a declared-image pull failure
  appends the `FISHHAWK_GATE_DOCKER_CONFIG` remedy to
  `gateiso.PullFailedReason`'s text (`anonymousPullHint`, at the call site).
- **Cleanup.** `cleanup()` removes the cache volumes FIRST (their `volume rm`
  runs under the bound env, which still names the owned dir), THEN the owned
  dir (`gate_docker_config_removed` / `gate_docker_config_cleanup_failed`);
  an operator config is never removed.
- **Tests.** `TestRunGateInContainer_EveryRuntimeCallPinsRunnerDockerConfig`,
  `TestDeclaredImage_PullUsesRunnerDockerConfigNotInherited`,
  `TestRunGateInContainer_BlockedCredentialHelperFailsFast`,
  `TestRunGateInContainer_CancelledProbeIsNotBlocked`,
  `TestResolveBuiltImage_BlockedBaseHelperFailsBeforeBuild`,
  `TestResolveBuiltImage_ProbeSiteParseErrorFailsClosed`,
  `TestRunVerifyFixLoop_BlockedCredentialHelperIsCategoryC`, the
  `TestRunGateInContainer_PreExecFailures` rows,
  `TestRunGateInContainer_UnmatchedHelperNotProbed`,
  `TestGateIsolationState_CleanupRemovesOwnedDockerConfigAfterCacheVolumes`,
  `TestGateIsolationState_SelectionStampsCredentials`,
  `TestDeclaredImage_PullFailureHintOnlyWhenAnonymous`, and the docker-gated
  live fixture (p) `TestGateContainer_PublicPullIgnoresBlockingCredsStore`
  (pins `DOCKER_HOST` to the validated socket so detection under its
  context-less blocking config works on a context-based Docker Desktop
  install, and asserts a logging fake of the platform default helper is
  never called).

**Verify-gate work-tree preflight ([#4392](https://github.com/kuhlman-labs/fishhawk/issues/4392)).**
`runVerifyCommittedTreeEnv` marks its gate `withGitWorkTreeRequired` (beside
`withDecidingGate`), because its checkout is always a runner-materialized
independent clone and so a full git work tree. On the container path a marked
gate runs `gitWorkTreePreflight` right after the mount guard accepts the argv
and BEFORE the module-cache seed, the gate service and the gate run:

- **What runs.** `git rev-parse --is-inside-work-tree` in a container built
  from the gate's OWN `ContainerSpec` (same `--user`, `/work` mount, caches,
  passwd file and env, including the #4390 `safe.directory` pin), with only a
  fresh `--name`, the preflight argv and NO service mounts (the service volume
  does not exist yet, and `-v name:…` on a missing named volume would make the
  daemon auto-create it). It goes through `execGateAuxArgvFn` under the bound
  CLI env and its own `gateWorkTreePreflightTimeout` (5 minutes, outside the
  gate timeout, covering a cold pull), so `execBoundedHostArgvFn` still
  carries exactly the gate's `run` and its kill. A `-1` result removes the
  PREFLIGHT container with `rm -f` through the same aux seam.
- **Verdict.** Only exit 0 with a final non-empty output line of `true`
  proceeds (`lastNonEmptyLine` tolerates cold-pull chatter). Exit 126/127 (the
  gate image cannot invoke or find git) SKIPS the preflight, so a git-less
  image keeps its pre-#4392 behaviour and the gate's own verdict stands.
  Everything else — 128 (`not a git repository`, `detected dubious
  ownership`), 125 (a runtime error), exit 0 printing `false`, `-1` (timeout
  or cancellation) — returns `gate container: work tree preflight: git cannot
  see a usable work tree at /work (exit N): <tail>` as `gateUnavailable`:
  category C at the implement gates (`verify_gate_unavailable`, never the fix
  agent) and `not_executed` / `verify_gate_unavailable` for a merge-candidate
  pass. Never `gateTimedOut` (the gate never ran) and never
  `gateCheckoutRefused` (the clone is runner-made; no tree content creates or
  hides its `.git`). Each preflight logs one runner log line
  `{"event":"gate_worktree_preflight","result":"ok|skipped_no_git|unavailable","exit_code":N,"preflight_ms":N}`
  (a stderr line, not an audit category).
- **Why only verify gates.** The auto-format absorb runs the container gate
  against the LINEAGE worktree, whose `.git` is a gitdir FILE pointing outside
  the `/work` bind mount, so an unconditional preflight would make every
  container-path absorb `gateUnavailable`. Unmarked execs (the absorb,
  diff coverage, counterfactuals, every direct `runBoundedGateCommand`
  caller) run no preflight and are byte-unchanged.
- **Trust posture (#3448).** A tree-declared `gate_container` image controls
  its own git, so a hostile image can fail the preflight on purpose. That only
  steers the exec to `gateUnavailable` (category C / `not_executed`): it never
  produces a pass and never routes a fix-up.
- **Tests.** `TestRunGateInContainer_WorkTreePreflightFailureIsUnavailable`,
  `TestRunGateInContainer_WorkTreePreflightArms` (one row per result,
  including the timed-out preflight's `rm -f`),
  `TestRunGateInContainer_WorkTreePreflightMirrorsGateSpec` (a sentinel extra
  proves the preflight inherits the gate's env, since `BuildArgv` re-adds the
  `safe.directory` pin even to a nil env),
  `TestRunGateInContainer_UnmarkedGateRunsNoPreflight`,
  `TestRunVerifyCommittedTree_ContainerWorkTreePreflight`, and the
  docker-gated live fixture (r) `TestGateContainer_WorkTreePreflight` (real git
  in the pinned image sees the verify clone, and an empty checkout fails with
  git's own `not a git repository` before a marker-writing gate command runs,
  while the unmarked control writes the marker).

### Gate-env allow-list

`gateenv.go::sanitizedGateEnv` builds the child env for every gate exec site
(`runBoundedGateCommand`, the compile/vet/test gates, and the preview probe)
under a **default-deny allow-list**: an entry survives only if it is a system
essential (`gateEnvAllowExact`: PATH/HOME/locale/temp/CC/CXX), a Go
toolchain/runtime name (`gateEnvAllowGo`), or a `CGO_*`/`LC_*` prefix
(`gateEnvAllowPrefix`). A secret added to the runner later is dropped
automatically because it is not on the list.

The Go rung is an explicit NAME set, **not** a bare `GO` prefix. The old prefix
also admitted `GOOGLE_API_KEY` / `GOOGLE_APPLICATION_CREDENTIALS` and every
other `GOOGLE_*` value, and the URL-userinfo redaction (`redactGoEnvUserinfo`)
does not cover a bare API key — it only rewrites URL-shaped values — so those
credentials passed into gate children verbatim (#2504). `gateEnvAllowGo` is the
union of `go env` and the GO-prefixed names in `go help environment`, plus the
runtime knobs (`GOMAXPROCS`/`GOGC`/`GOTRACEBACK`/`GOMEMLIMIT`) the bare prefix
used to admit. `GOLANGCI_LINT_CACHE` is on the list, but `withIsolatedLintCache`
strips any inherited value and appends its own per-invocation cache dir after
sanitization (#1796), so admitting it is behaviour-neutral on the runner.

Layered on top is a known-secret denylist (`gateEnvDeny`) plus a `GOOGLE_` deny
**prefix** (`gateEnvDenyPrefix`) — belt-and-suspenders that keeps the Google
credentials out even if a future allow-rule re-widens. There is no Go toolchain
variable named `GOOGLE_*`, so the prefix is unambiguous. `gateEnvDeny` also
lists the run-agent marker `FISHHAWK_RUN_AGENT` (`agent.RunAgentEnvVar`,
#3945; redundant with default-deny, pinned by `TestGateEnvStripsRunAgentMarker`)
so an ambient marker never reaches the verify gate, where
`scripts/test-is-run-agent` would read it once the script consults it (#3947).

**Global/system git config is neutralized (`gateEnvGitConfigPins`, #912 / #3102).**
After the allow-list loop, `sanitizeEnv` appends `GIT_CONFIG_GLOBAL=/dev/null`
and `GIT_CONFIG_SYSTEM=/dev/null` so a gate child's temp-repo `git commit` reads
an empty git configuration and cannot inherit the operator's global
`commit.gpgsign` + `gpg.ssh.program` — whose signing agent may be down, which
would fail every such commit and misclassify the stage category B (#3102).
Default-deny alone does NOT achieve this: the loop drops any inherited
`GIT_CONFIG_*` (neither key is on the gate allow-list), but `HOME` IS allow-listed, so
git falls back to `$HOME/.gitconfig`; the pin closes that fallback. It is a no-op
where the config files do not exist (e.g. CI) and matches what `scripts/test` —
the command the verify gate runs — has exported since #912. Runner-owned Git uses `gitops.NewCommand`.
Clone and build-source commands pin both files separately. The final commit
and ordinary push reuse the sanitized gate entries accepted by `gateEnvAllowed`
without the two appended pins, preserving operator signing and transport
settings. Adding a gate allow-list entry therefore widens both hook
environments.

The CLI's `verifyEnv*` copy in `cli/cmd/fishhawk/doctor_verify.go` guards the
`doctor` verify-command rung on the OPERATOR's own machine and is kept in
lockstep with this file — the same allow-exact, allow-Go, allow-prefix,
deny-exact and deny-prefix sets, plus the `gateEnvGitConfigPins` slice — by
`TestGateEnvListsMatchCLICopy`, which reads the CLI source through the workspace
root and fails on any divergence. **Adding a Go variable or a pin means adding it
to BOTH copies**, or that test fails.

**Filesystem isolation: a throwaway checkout.** `runBoundedGateCommand`
contains the process and the environment; only a separate checkout contains
the **filesystem**. So the command runs in a disposable, INDEPENDENT
`--no-hardlinks` clone of the stage's committed scope-only tree
(`materializeGateCheckout` → `gateiso.MaterializeClone`, ADR-063 / #2134) —
the same isolation `runVerifyCommittedTree` gives the verify gate, and what
the schema and API documentation promise. Build artifacts, deleted or
modified sources, and the report itself land in the throwaway checkout and
are swept with it; the operator's real repository is untouched, and the
command cannot mutate the tree AFTER it was verified. WHY a clone and not the
`git worktree add --detach` this used before #2134: a linked worktree shares
the primary's refs, objects and hooks, so a coverage command that ran
`git update-ref` or wrote a hook planted it in the operator's repository;
the clone shares nothing, so the plant stays in the throwaway tree
(`TestGateClone_PlantedRefNeverReachesPrimary` proves both halves, and
`TestRunDiffCoverageGate_RunsInAThrowawayCheckout` asserts the independent
`.git` and that no worktree is registered against the primary). On the
container path the clone is what is bind-mounted at `/work`.

Materializing that tree reuses the #651 scaffolding — `StageScoped` +
`commitVerifyWIP` + `git reset --soft HEAD~1`. As in
`runVerifyGateCommitted`, a failed undo is **fatal**, not a measurement
failure: HEAD left on the throwaway commit would make the real commit stack
on top and push a WIP commit into the PR. `runDiffCoverageGate` returns it
as an error and the call site demotes the stage category-B
(`TestRunDiffCoverageGate_PostCommitResetFailureFatal` provokes the branch
by having the coverage command plant the branch's ref lock — through the
PRIMARY's absolute `.git` path, since the clone shares nothing with it — and
asserts HEAD is left on the throwaway commit — which is precisely why the
error must reach the call site). Both cleanup commands (the clone's
`os.RemoveAll` — there is no worktree to unregister — and `reset --soft`) run
on a **bounded context detached from `ctx`'s cancellation** — a wedged
coverage command is killed by cancelling `ctx`, and the undo must still
happen.

**One snapshot, pinned merge base.** The checkout is clean and detached at
the committed head, so `ChangedLines`' merge-base → work-tree diff taken
INSIDE it is exactly merge-base → committed tree. The merge base is resolved
to a SHA (`diffcov.MergeBase`) **before** the throwaway commit: that commit
advances whatever branch HEAD is on, so a `base_ref` naming that same branch
would otherwise merge-base to the throwaway commit itself and the
measurement would see zero added lines — a silent false vacuous pass. The
diff is computed before the command runs, so the report is not mistaken for
an untracked added file. The **same** pinned merge base backs the
clean-tree (`!committed`) path: when nothing new is staged the runner runs
`ChangedLines` against it in `repoDir` and, on a non-empty committed diff,
measures it rather than emitting a false measured-zero — no throwaway commit
is made on that path, so there is nothing to `reset --soft`.

**Base ref resolution (condition 5).** `resolveDiffCoverageBaseRef` is the
named resolver: the spec's `base_ref` wins when declared; an OMITTED
`base_ref` falls back to `resolveImplementBaseRef`, the same
`--base-branch` > `GITHUB_REF_NAME` > `main` ladder the implement push
uses, so the measurement's base and the PR's base can never disagree. It
never returns empty, and `diffcov.ChangedLines` still fails closed on an
empty ref rather than trusting that. The package test harness
(`runTestMain`) unsets `GITHUB_REF_NAME`/`GITHUB_REPOSITORY` before
`m.Run()`, because an Actions PR build's `N/merge` ref exists in no
fixture repo and would silently move the ladder's default off `main`
(#3402); a test that wants the env rung sets it explicitly with
`t.Setenv`.

**Report hygiene.** The report is written inside the throwaway checkout and
swept with it, so it never lands in the real working tree as untracked
litter or as an out-of-scope creation.

**Evidence.** One `diff_coverage` event carrying either the measurement or
a named failure reason. Every failure mode names what ran, its exit code,
and what was measured. `composeGateEvidence` pre-redacts the reason and
caps `uncovered_files` at `diffCoverageMaxUncovered`, like every sibling
field. The measurement itself lives in
[`runner/internal/diffcov`](../../internal/diffcov/README.md).

**`run()`-level wiring is pinned end to end.** A mis-threaded position in
`fetchPromptToFile`'s return tuple or a wrong stage-type string compiles
fine and silently emits NOTHING — the absent-signal false RED the rest of
the design works to avoid. `TestRun_DiffCoverage_EmitsEventFromFetchedPrompt`
drives a fetched prompt carrying the config through `run()` to a
`diff_coverage` event in the uploaded bundle, and
`TestRun_NoDiffCoverage_EmitsNoEvent` pins the other half: a stage with no
declared constraint runs no command and emits no event.

### Agent-env allow-list

`runner/internal/agentenv::Env` builds the child env for the NON-acceptance
agent spawn (plan / implement / review), assigned to `Invocation.BaseEnv` at
main.go's single `agent.Invocation` construction site. It is the third and last
member of the family: `gateenv.go` covers gate subprocesses, `acceptenv` covers
the acceptance agent, `agentenv` covers everything else. Before #2894 the
implement agent was the ONE subprocess class with no allow-list — a nil
`BaseEnv` is inherit-parent-env in both adapters, so the agent saw the runner's
whole `os.Environ()`, including the ambient operator bearer
`FISHHAWK_API_TOKEN`.

The posture is the same **default-deny allow-list**, with the rungs keyed to
what the implement agent actually drives (the repo's Go toolchain, git,
Docker-backed testcontainers, a Node-based agent CLI):

- `allowExact` — PATH/HOME/locale/temp/CC/CXX, `CI` (scripts/test's timescale
  auto-5x keys off it), the proxy vars in both cases, and the Docker **client**
  vars by exact name (`DOCKER_HOST`, `DOCKER_CONTEXT`, `DOCKER_CONFIG`,
  `DOCKER_CERT_PATH`, `DOCKER_TLS_VERIFY`, `DOCKER_API_VERSION` — exact rather
  than a `DOCKER_` prefix, which would also admit `DOCKER_AUTH_CONFIG` and
  `DOCKER_PASSWORD`).
- `allowGo` — the explicit Go toolchain/runtime NAME set, not a bare `GO`
  prefix (#2504). It is DUPLICATED from `gateEnvAllowGo` because this package
  cannot import package main and hoisting the set would break the
  source-reading `TestGateEnvListsMatchCLICopy` lockstep with the CLI copy;
  `TestAgentEnvNotNarrowerThanGateEnv` pins the duplication in Go, so drift
  fails a test rather than silently narrowing the agent's toolchain env.
- `allowPrefix` — `LC_`, `CGO_`, `XDG_`, `NODE_`, `NPM_CONFIG_`/`npm_config_`,
  `TESTCONTAINERS_`, `SSL_CERT_`, and the model/agent-CLI configuration family
  `ANTHROPIC_`/`OPENAI_`/`CLAUDE_` (gateway base URLs, alternate auth tokens,
  CLI knobs) — the one class deliberately re-admitted, exactly as `acceptenv`
  re-admits the model keys.

Layered on top, applied BEFORE the allow-list: `denyExact`
(`FISHHAWK_API_TOKEN`, `FISHHAWK_GITHUB_TOKEN`, `FISHHAWK_GITLAB_TOKEN`,
`GITHUB_TOKEN`, `GH_TOKEN`, `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `NPM_TOKEN`,
`DOCKER_AUTH_CONFIG`, `SSH_AUTH_SOCK`) and `denyPrefix` (`FISHHAWK_`, `GOOGLE_`,
`AWS_`, `AZURE_`).

**The two credentials that still reach the child are OVERLAYS, not
inheritance.** The run-bound MCP token arrives via `Invocation.Env`
(`FISHHAWK_API_TOKEN` = the freshly minted `fhm_` bearer, plus
`FISHHAWK_BACKEND_URL`) — the SAME variable name the denylist strips from the
base, so the name is present in the child carrying the run-bound value, never
the ambient operator bearer. The model API key arrives via the adapter's
API-key append: `apiKeyForAgent` reads the runner's OWN ambient process env
(`os.Getenv`), which this filter never mutates — it filters a snapshot — so
denying `ANTHROPIC_API_KEY`/`OPENAI_API_KEY` from the base makes the adapter
the SINGLE injection point for the model credential rather than withholding it.
Both routes go through `agent.AppendEnvOverride`, which strips any same-named
entry before appending, so each appears exactly once.

**Operator passthrough.** `FISHHAWK_AGENT_ENV_<NAME>=<value>` on the runner env
becomes `<NAME>=<value>` on the agent env — a per-variable escape hatch needing
no code change. It is checked BEFORE the `FISHHAWK_` deny prefix, so the
channel works while every other `FISHHAWK_*` var (including the
`FISHHAWK_TEST_*` / `FISHHAWK_SKIP_PATCH_COVERAGE` gate knobs) stays out. A
stripped name that collides with the denylist is **refused, never honored**,
and reported on a single-line `agent_env_refused` log event — the passthrough
branch is the one place the denylist is load-bearing rather than
belt-and-suspenders, since default-deny already drops those names from the base.

**Honest residuals.** The passthrough is NOT a universal escape hatch, and the
two residuals below are exactly where it stops. `Denied` consults BOTH
`denyExact` and `denyPrefix`, and the passthrough branch applies it to the
STRIPPED name, so `FISHHAWK_AGENT_ENV_SSH_AUTH_SOCK` and
`FISHHAWK_AGENT_ENV_AWS_BEARER_TOKEN_BEDROCK` are refused and logged, not
honored (`TestEnv_PassthroughDeniedCollisionRefused` names both). Re-admitting
a denied variable takes a code change to the deny rules — deliberately, since
the refusal is the one place the denylist is load-bearing.

- `SSH_AUTH_SOCK` is dropped (and denied): it is an authority handle to the
  operator's SSH agent, and the runner — not the agent — performs the
  run-branch push. An agent-driven `go mod download` of a private module over
  an ssh-rewritten URL would fail; this repo has no private module
  dependencies, and the passthrough will NOT restore it.
- `AWS_*` / `GOOGLE_*` / `AZURE_*` are denied by prefix, so a deployment
  routing the agent through Bedrock or Vertex loses its cloud model credential
  and cannot re-admit it through the passthrough either. Bedrock/Vertex
  routing is therefore unsupported under this policy until those deny rules
  are narrowed in code. The first-party route is unaffected: `apiKeyForAgent`
  reads the runner's ambient `ANTHROPIC_API_KEY`/`OPENAI_API_KEY` and the
  adapter appends it as an overlay, which is why denying the raw keys from the
  base withholds nothing.

**A second model-vendor credential DOES reach the agent.** The
`ANTHROPIC_`/`OPENAI_`/`CLAUDE_` allow rungs re-admit those whole
configuration families, while `denyExact` names only the two raw keys
`ANTHROPIC_API_KEY` and `OPENAI_API_KEY` — so any OTHER credential-bearing
name in those families exported ambiently on the runner (`ANTHROPIC_AUTH_TOKEN`,
`OPENAI_ADMIN_KEY`, `CLAUDE_CODE_OAUTH_TOKEN`) WILL be inherited by the
implement agent. That is a deliberate, documented residual, not an oversight:
the families carry the gateway base URLs and alternate auth tokens the agent
needs, exactly as `acceptenv` re-admits the model keys. An operator who does
not want a particular one reaching the agent must not export it into the
runner's environment.

**`GOFLAGS` `-trimpath` overlay (#4180).** `Env` REWRITES exactly one entry:
the last step merges `-trimpath` into `GOFLAGS` (`withTrimpath`), and every other
surviving entry stays byte-identical. *Why:* without the flag cmd/go hashes the
build directory into every workspace-package compile action ID (go1.25.6
`src/cmd/go/internal/work/exec.go` `buildActionID`), so each per-run lineage
worktree path recompiles and re-caches packages another worktree at the same
base already built — the #3901 host-cache growth. The issue's measurement: a
`-race` test at a second path cost 41 compiles / +60 MB without the flag and 0
compiles / +0.3 MB with it. Coverage profiles use import paths and are
unchanged.

- *Merge rules.* The merge never clobbers: an inherited value (the runner's own
  `GOFLAGS`, or a `FISHHAWK_AGENT_ENV_GOFLAGS` passthrough) is kept as a
  verbatim prefix and ` -trimpath` is appended only when no field already names
  the flag (`-trimpath`, `--trimpath`, either with `=value`). A blank value
  becomes exactly `-trimpath`; no `GOFLAGS` entry yields `GOFLAGS=-trimpath`.
  Fields are split the way cmd/go splits `GOFLAGS` (`splitGOFLAGS` mirrors
  go1.25.6 `src/cmd/internal/quoted/quoted.go`), so the text `-trimpath` inside a
  quoted `-ldflags` value is not mistaken for the flag, and a value with an
  unterminated leading quote is left untouched so the go command reports the
  operator's own parse error. Every `GOFLAGS` entry is merged, not just the
  first, because os/exec uses the LAST value of a duplicated key.
- *Opt-out.* `-trimpath=false` in the runner's `GOFLAGS` (or
  `FISHHAWK_AGENT_ENV_GOFLAGS=-trimpath=false`) is honored as-is.
- *Residual: the go env file.* An env-var `GOFLAGS` shadows a
  `go env -w GOFLAGS=` value entirely, so a runner env with no `GOFLAGS` hides
  the file's. Set `GOFLAGS` in the runner env or through the passthrough.
- *Which spawns it covers.* Every spawn composed through `agentenv.Env`: the
  plan, implement and review spawns (`main.go`), the verify-fix and base-rebase
  re-invokes (they copy the `Invocation` by value), and the conflict-resolution
  pass (`conflictresolve.go`). The acceptance agent composes through `acceptenv`
  and is NOT covered. An agent-driven `scripts/test single` (or any `go` command
  the agent runs) DOES inherit `-trimpath`: it runs under the agent's env, and
  the gate-env projection into a container (`gateiso.containerGoflags`) keeps a
  bare `-trimpath` flag, dropping only absolute-path-valued ones. The
  runner-driven committed-tree verify gate does NOT: it composes its env from the
  runner's own gate env (`gateenv.go`), not `agentenv`, so it builds without the
  flag unless an operator exports `GOFLAGS` on the runner itself. "`scripts/test`
  unchanged" therefore describes the gate, not an agent's own `scripts/test` runs.

Pinned by `runner/internal/agentenv/agentenv_test.go` (one behavioral case per
named branch, including `TestEnv_GOFLAGSTrimpathOverlay`, one subtest per merge
mode), `runner/internal/agentenv/cachereuse_test.go` (the real go toolchain over
two directory paths and one isolated `GOCACHE`: `TestEnv_TrimpathSharesCompileEntriesAcrossWorktreePaths`
and the safety pin `TestEnv_TrimpathDoesNotShareTestResultsAcrossPaths`),
`TestAgentEnvNotNarrowerThanGateEnv` (the gate-env lockstep),
`TestRun_ImplementStage_ChildEnvExcludesAmbientCredentials` (the
cross-boundary end-to-end: main.go wiring → `BaseEnv` → the claudecode adapter's
seed → a REAL child process that echoes its own environment, including the
merged `GOFLAGS`) and `TestConflictResolutionSpawnMergesTrimpathIntoGOFLAGS`
(the same through the conflict-resolution call site).

## PR-open checkpoint resume (E48.46 / #2169)

An implement stage that gets all the way through the agent, the committed-tree gates, and `CommitAndPush` — and then fails opening the PR (or shipping the artifact) against a forge that is down — used to cost a full agent re-run on `retry_stage`. The commit was already on the run branch; only the last two API calls were missing. This closes that with a durable, past-agent CHECKPOINT that reuses the #1231 zero-re-run machinery end to end rather than adding a second recovery flow.

**Arm after push.** `openPRAndShipArtifact` writes the pushed coordinates (`branch`, `head_sha`, `base_sha`, `verified_tree_sha`) into a caller-supplied `pushCheckpoint` out-parameter at exactly one point: after `CommitAndPush` succeeds and the standalone open-PR path is selected — past the `--no-pr`, `NoChanges`, fix-up, decomposed-child, and scope-completeness-park early returns, all of which own their own recovery. It emits `pr_open_checkpoint_armed` so a later trace shows why a retry resumed. `run()` then passes the armed checkpoint into `reportPullRequestFailure`, so the `{outcome:"failed"}` report carries it. **A failure BEFORE the push (mint, commit, or the push itself) leaves it unarmed** — that is the control that stops an un-pushed stage claiming a resumable branch, and it keeps every pre-push failure body byte-identical to the pre-#2169 shape (all four wire fields are `omitempty`).

**Resume at the pre-agent short-circuit.** The backend's `resolvePushCheckpointResume` serves the ordinary held-commit fields plus `held_commit_resume_kind:"pr_open"`, and the runner takes the SAME `if exemptOpenPR` branch #1231 uses — before the prompt file is read and the agent invocation is wired, which is what structurally guarantees the agent is never spawned on this path. Since ADR-140 (#5047) D9 a backend must first prove the resume owes no unrecorded review; without that proof this same dispatch runs the ordinary agent pass (see "Required supplemental review across held-commit recovery"). `openHeldCommitPR` then branches on the kind: an empty kind is the legacy exempt path, byte-identical to before (`scope_completeness_pr_opened`, `scope_exempt_open_pr`, no tip probe, no checkpoint on its failure report); `pr_open` gets the two extra behaviors below. Only the idempotent adopt-then-create `OpenPR` (#2167) is re-attempted, which also recovers the ship-failed case — the adopt-by-head arm returns the PR the previous attempt opened, so no duplicate is created.

**Remote-tip guard (`pr_open` only).** Unlike an exempt park, a checkpointed commit passed no operator gate, so before touching the forge the resume re-proves the run branch still points at the checkpointed head via `gitops.RemoteBranchTip`. A tip that is MOVED (e.g. by `fishhawk_reset_run_branch`), ABSENT, or UNREADABLE fails the stage category C having opened NO PR — including on an `ls-remote` error, because a transient probe fault is not evidence the tip is intact and the retry costs nothing when no agent runs. Without it the stage could ship a `pull_request` artifact whose `head_sha` claims a tree the branch no longer carries.

**Repeatable resume.** A resume that itself fails RE-reports the checkpoint on its failure report. This is what makes a ~30-minute outage spanning several `retry_stage` attempts safe: without it, the first failed resume would write a checkpoint-less `pull_request_failed` that becomes newest, and the next retry would silently degrade back to a full agent re-run.

**Skew is safe in both directions.** Every wire field is optional/`omitempty`. An old runner against a new backend ignores the unknown kind and takes the #1231 exempt path — same branch, same PR, just without the tip guard — unless the carrier records a required review, which the backend declines entirely. A new runner against an old backend does not resume at all: an unadvertised capability proves nothing about a required review, so it runs the ordinary agent pass (see "Required supplemental review across held-commit recovery").

**Fix-up wins over the held-commit fields (defence in depth, #2630).** The `if exemptOpenPR` short-circuit runs BEFORE the fix-up path, so if a fetched prompt ever carries BOTH `cfg.fixup` and `open_pr_from_held_commit` the runner would open the PR from the stale held commit and DISCARD the fix-up prompt it just fetched — the #2630 defect that stranded an implement stage in `running`. The backend gate (`resolveHeldCommitExemption`'s fix-up refusal) is the control and a current backend never sends both; but a NEW runner against an OLD backend that predates that gate could. So when both are set the runner clears `exemptOpenPR`, emits a `held_commit_fields_ignored_on_fixup` diagnostic (`run_id`/`stage_id`/`held_sha`), and falls through to the ordinary agent fix-up path — the prompt is the authoritative statement of what the dispatch was FOR. This is a backstop, NOT the control; the backend gate is the control.

**Ship-failure classification: every held-commit ship failure is category C (#2566).** `heldCommitShipCategory` classifies EVERY failure on this path — including a backend rejection of the artifact body (`upload.ErrPullRequestInvalid`, the #2563 `base_sha`-omission shape) — as category **C**, i.e. RETRYABLE. The body this path ships is RUNNER-assembled from backend-advertised held-commit coordinates plus the PR title/body: no committed-tree gate verdict, no operator constraint, is involved, so a `400 pull_request_invalid` here is a runner/backend WIRE defect, never an operator constraint violation. A retry is cheap and safe by construction — the short-circuit precedes the prompt read and the agent wiring (the agent is structurally unreachable), the tip guard re-proves the remote head, and `OpenPR` is idempotent adopt-then-create — so leaving it category B (as it was before #2566) made the run permanently unretryable even after the wire defect was fixed, forcing the ~$20 `resume_run` re-run this resume exists to avoid. This DIVERGES from `pushFailureCategory`, which deliberately keeps `ErrPullRequestInvalid` at category **B** on the ordinary push path — that body carries AGENT-authored PR text and its retry costs a full agent pass. `heldCommitShipCategory` and `TestOpenHeldCommitPR_ShipRejectedAsInvalid_ReportsCategoryC` (plus its legacy-exempt sibling) pin the C half; `TestPushFailureCategory_PullRequestInvalidStaysB` pins the B half so a later change cannot widen C onto the ordinary path.

**Cross-layer coverage stops at the module boundary (stated plainly, #2566).** The classification claim above is a RUNNER-side property: the failure record this path produces carries category `C`. That a category-C stage is then ADMITTED by `fishhawk_retry_stage` — 200, category cleared — is a `backend/internal/server/retry.go` property, pinned SEPARATELY by `TestRetryStage_CategoryCPROpenResumeAdmitted` and its category-B counterfactual `TestRetryStage_CategoryBPROpenResumeRefused`. The two layers are covered PER-SIDE, not by a single end-to-end test through both production stacks, because the runner and backend are separate Go modules and the server handlers live under `backend/internal/`, which Go forbids importing across the module boundary — hoisting `server` out of `internal/` for test convenience would trade a real encapsulation boundary for it. The seam between them is exercised over the WIRE by `TestImplementPROpenResume_ShipRejected_RetriesWithoutAgentReinvocation`, whose `checkpointBackend` is a FAKE that MODELS three backend rules — checkpoint recording, resume emission, and retry admissibility (its category-B arm REFUSES the retry dispatch, exactly as production does) — each of which is itself pinned by the `backend/internal/server` tests named above. This is a deliberate consequence of the two-module architecture, not an oversight.


## Push-failure resume (E45.86 / [#3621](https://github.com/kuhlman-labs/fishhawk/issues/3621))

The #2169 checkpoint above arms only once `CommitAndPush` SUCCEEDS, so a transport-failed push left no checkpoint and the retry discarded a complete, gate-verified tree — re-running the paid agent pass from scratch (run f199dcf1, twice, ~$3 and ~8 minutes each). This section covers the sibling recovery for that case: the commit exists LOCALLY and only the push failed.

**Bidirectional capability handshake.** Both directions are gated, because either skew direction misfires otherwise.

- *Runner → backend.* `upload.FetchPrompt` sends `X-Fishhawk-Runner-Capabilities: push-resume,merge-candidate-verify,child-push-resume,reverify-resume,review-obligation-resume,merge-candidate-train-verify,stage-environment` on EVERY prompt fetch, and `upload.ShipPullRequest` on every ship request (#5647) (modelled on the `X-Fishhawk-Plan-Reachability` precedent; `merge-candidate-train-verify`, ADR-150 D3 / #5647, gates the train candidate pass, see "Train candidate pass"; `merge-candidate-verify` gates the ADR-090 pass, see "Merge-candidate verify pass"; `child-push-resume`, E55.16 / #3916, certifies the child consume arm below, and the backend serves a decomposition child a push resume only when it is present too — otherwise the child's retry is a full agent re-run with a `verified_tree_discarded` row, reason `runner_child_capability_absent`, because a runner with only `push-resume` may predate that arm and open a standalone PR from the slice branch; `reverify-resume`, #4190, certifies the reverify consume arm, see "Verify-head pin and reverify resume"; `review-obligation-resume`, ADR-140 (#5047) D9, certifies retention of a required review, see "Required supplemental review across held-commit recovery"). The token list is append-only. The token set is a build-time property, not a per-call option, so an old runner simply does not send it, EXCEPT `spec-provisioner` (ADR-160 D3, #5990), which is appended at launch only when `FISHHAWK_RUNNER_SPEC_PROVISIONERS=1` (via `upload.Client.SpecProvisioners`). The backend serves `held_commit_resume_kind:"push"` ONLY to a request carrying the token; an unadvertising runner is served **no held-commit fields at all** — deliberately NOT a degraded `pr_open`, which is exactly the wrong-commit bug — so its retry is a full agent re-run as today, and the decline appends a `verified_tree_discarded` audit row.
- *Backend → runner.* The prompt response carries `supports_push_resume: true`. The runner arms a pre-push checkpoint and emits `resume_kind` ONLY when that was advertised, and NEVER emits `resume_kind` for the legacy `pr_open` kind (absent means `pr_open`), so the failure-report body against an old backend is BYTE-IDENTICAL and no unknown field can 400 the report and strand the stage in `running`.

**Rollback property (the reason a push checkpoint gets its OWN audit category).** A push-kind checkpoint is recorded under `push_resume_checkpoint`, and its sibling `pull_request_failed` entry carries NO `push_checkpoint` at all. A PRE-CHANGE backend's resolver walks `pull_request_failed` and reads `push_checkpoint` off it; it does not know the new category exists and never queries it. So reverting this change leaves the old resolver finding NOTHING and falling back to a full agent re-run — it can never read a never-pushed commit as a `pr_open` checkpoint and open a PR on a branch that was never pushed. A `resume_kind` FIELD on the existing row could not give that guarantee: a reverted backend would ignore the field and serve the row as `pr_open`. `TestLegacyPROpenResolver_BlindToPushCheckpoint` (backend) re-implements the old query verbatim and asserts it finds nothing, with the new resolver as its positive control.

**Five arming preconditions, all fail-closed.** On a `CommitAndPush` error satisfying `errors.Is(err, gitops.ErrPushFailed)`, `maybeArmPushFailureCheckpoint` arms only when: (a) the backend advertised `supports_push_resume`; (b) `verifiedTreeSHA` is non-empty; (c) `git rev-parse HEAD` resolves; (d) `HEAD^{tree}` equals `verifiedTreeSHA` BYTE-EXACTLY (the #969 equality claim re-proved at the arming point, which is what makes the checkpoint's promise true rather than assumed); (e) `HEAD^` resolves as the base SHA the artifact ship requires (#2563). Each refusal emits `push_checkpoint_not_armed {reason}` with a bounded reason (`backend_capability_absent`, `no_verified_tree`, `head_unresolvable`, `tree_mismatch`, `base_unresolvable`); a non-transport failure is silent, because announcing a non-arm on every ordinary pre-push failure would be noise. APPLICABILITY: `--no-pr` returns before `CommitAndPush` and never reaches this site, but a decomposition child and a fix-up DO — `CommitAndPush` runs for both (#4079 corrected the earlier claim that only the standalone arm could). A child's push-kind checkpoint is consumed by the child arm below, which publishes the slice branch and never opens a PR. A fix-up's is not resumed: the backend's fix-up recovery returns a failed fix-up to its review gate, and the next fix-up dispatch declines that checkpoint at the prompt gate, recording `verified_tree_discarded` with reason `fixup_dispatch` (#3641). A wrong arm ships a PR from an unintended tree; a wrong omission costs exactly what happens today.

**Four consume guards, in order, before the forge is touched.** `openHeldCommitPR`'s push arm: (a) `verified_tree_missing` if the served tree is empty; (b) `held_commit_absent` if `git cat-file -e <sha>^{commit}` fails — on a fresh/ephemeral host the object is simply gone, and the honest outcome is a NAMED category-C refusal the operator reads, never a silent wrong push; (c) `tree_mismatch` if `<sha>^{tree}` differs from the served tree; (d) the NON-CLOBBER guard, which replaces the `pr_open` tip-EQUALITY check — wrong here by construction, since the point of this resume is that the tip is NOT the held commit. The remote tip must be ABSENT or an ANCESTOR of the held commit (`git merge-base --is-ancestor`: exit 0 is the only permission to push; exit 1 is `remote_tip_not_ancestor`, any other outcome is `remote_tip_unreadable`). Publication then goes through `gitops.PushCommittedBranch`, whose pinned `<sha>:refs/heads/<branch>` refspec and post-push remote-tip confirmation matter here for the same reason as #3202: `git push` exiting 0 is not proof the ref moved. The unchanged recovered-PR-text, `openChangeRequestWithReauth` and `ShipPullRequest` tail follows.

**Permanent vs transient re-arm.** Each refusal carries a bounded TOKEN, logged on `push_resume_refused` and prefixed into the reported reason so tests and operators assert reason IDENTITY rather than prose.

| Token | Class | Effect |
|---|---|---|
| `verified_tree_missing`, `held_commit_absent`, `tree_mismatch`, `remote_tip_not_ancestor`, `unknown_resume_kind`, `child_resume_kind_unsupported` (#4079) | PERMANENT | reports `resume_kind:"push_discarded"` — no checkpoint is re-armed, the backend audits the thrown-away tree as `verified_tree_discarded`, and the next retry is an ordinary agent re-run |
| `remote_tip_unreadable`, `token_mint_failed`, `push_failed` | TRANSIENT | re-arms the push checkpoint, so a fault that clears leaves the NEXT retry resumable |

A token ABSENT from the permanent table is transient, so the fail-safe direction is the default: an unclassified refusal costs at worst one more cheap resume attempt, where a wrong PERMANENT entry would silently discard a verified tree. **Once the push LANDS** the branch is published, so any later failure re-arms as the ordinary `pr_open` kind — the checkpoint always describes the state the run is actually in. A decomposition child is the exception (#4079): it has no PR to open, so it re-arms as `push` (see below).

**Unknown kinds now REFUSE.** A non-empty unrecognized `held_commit_resume_kind` previously degraded to the legacy #1231 exempt path, which would open a PR on a branch that may never have been pushed. It now refuses category C `unknown_resume_kind` having touched nothing. The EMPTY kind remains the legacy exempt path, byte-identical.

**Honest residual: a fresh/ephemeral host cannot resume.** The held commit lives only in the lineage worktree, so a resume dispatched to a different host finds nothing. That is the `held_commit_absent` refusal — named, audited, and degrading to today's agent re-run rather than to a wrong push. A second residual is on the retry side: `retry.go` cannot know which runner will claim the next dispatch, so it treats a push-kind checkpoint as resumable and SKIPS the #3593 concern supersede. If an OLD runner then claims the dispatch, the backend declines at the prompt gate and the retry proceeds with the prior round's concerns still raised. The cost is a stale concern the operator waives — never a wrong PR, because the decline is total.

**The preview surface applies the same gate.** `/v0/stages/{id}/prompt-render` runs the identical resolver with the identical capability check, so an operator previewing WITHOUT the `X-Fishhawk-Runner-Capabilities` header sees the DECLINED shape. Unlike the dispatch surface it writes no `verified_tree_discarded` row — a preview must never mutate the audit chain.

**Behaviour change, stated as one.** The byte-identical guarantee above covers the SERVE/CONSUME WIRE PATH only. Two existing behaviours change deliberately: the retry-side supersede is skipped for a resumable checkpoint of EITHER kind, and an unrecognized non-empty resume kind now refuses instead of degrading. Both revert with the change.

## Decomposition-child push resume and durable checkpoint refs ([#4079](https://github.com/kuhlman-labs/fishhawk/issues/4079))

The incident: a decomposition child passed its agent pass, then `CommitAndPush`'s `FreshFetchBase` arm stashed the agent's edits and the `git fetch` of the consolidated base failed (the base ref did not resolve). No commit existed, so the #3621 `ErrPushFailed` arm could not fire, and the slice's work survived only as an anonymous entry on the repository's SHARED stash stack. Three runner changes close the runner half (the backend gate that let that child read `succeeded` is the sibling backend change).

**`gitops.ErrBaseFetchFailed` / `*gitops.BaseFetchError`.** In every snapshot-then-fetch arm of `CommitAndPush` (`RebaseFromRemote`, pinned and unpinned `FreshFetchBase`) the agent's edits are saved by `SnapshotWorkTree` as a stash-SHAPED snapshot commit at `refs/fishhawk/stash/<stage>` (`CommitAndPushArgs.SnapshotKey` = the stage id; ADR-115 D2 / [#4648](https://github.com/kuhlman-labs/fishhawk/issues/4648)), never on the SHARED `refs/stash` stack every worktree reads — so a concurrent sibling's `stash push` can no longer make the runner name or pop the wrong entry. A failing `fetch` or `checkout -B <branch> FETCH_HEAD` returns `*BaseFetchError{Ref, StashSHA, Err}`, where `StashSHA` is the snapshot commit (field name kept: it is stash-shaped, so `git stash apply <sha>` restores it); `Error()` keeps the original `gitops: fetch <ref>: …` / `gitops: checkout <branch>: …` text and appends the snapshot SHA with its `git stash apply` recovery. `Unwrap` yields both the original error and the sentinel. HEAD and the index are untouched (a failed fetch moves nothing; git-checkout refuses before switching) and the snapshot is deliberately NOT restored — `openPRAndShipArtifact`'s deferred restore runs on a clean tree, and a dirty one would change its behavior. Category stays C (`pushFailureCategory`'s default arm; no B sentinel matches). Pinned by `TestCommitAndPush_{FreshFetchBase,RebaseFromRemote}_FetchFailure_WrapsBaseFetchError` and `TestCommitAndPush_FreshFetchBase_CheckoutFailure_WrapsBaseFetchError`.

**Checkpoint refs.** `refs/fishhawk/checkpoints/<run_id>/<stage_id>` pins the held, gate-verified commit of an ARMED push-kind checkpoint (both the #3621 `ErrPushFailed` arm and the base-fetch arm); the same path with a `-stash` suffix pins the stash commit of a `BaseFetchError`, and a `-fixup-<sha12>` suffix pins a fix-up's local commit that never reached the PR branch (#4337, "Stranded fix-up commit pin" below). These are written only at the `commit+push` failure site. The verify, amendment-park and agent-kill pins have separate writers. All are LOCAL-ONLY (never pushed, invisible to branch tooling), and are shared by every worktree of the repository. They keep gc, the stage-end snapshot sweep (below), or a worktree teardown from orphaning the work. The `commit+push:` reason names each ref actually pinned (`checkpointFailureSuffix`), so the `pull_request_failed` audit row says where the work is; with nothing pinned the reason is byte-identical. Lifecycle: the held-commit, `-stash` and `-verify` refs are released (`checkpoint_refs_released`) after a successful push or pr_open resume, a `-fixup-` ref never is; the held-commit and `-stash` refs of a stage that later succeeds through a full agent re-run linger (one or two per failed stage), while a `-verify` pin (#4190) is released by any successful ordinary push too. **Agent-kill pins (#5147):** a `-timeout-<n>` or `-killed-<n>` leaf suffix (`agentkillcheckpoint.go`) pins an implement agent's uncommitted working tree when the primary invocation failed by `agent.ErrTimeout` (`-timeout-`) or by a loop / budget kill or runner cancellation (`-killed-`); it is skipped for `--no-pr`. It is written inline right after the primary agent returns, so it precedes every `working_tree_restored` force-checkout (each restore is a run()-return defer). Its tree is the full working tree, including untracked non-ignored files, built in a private index seeded from HEAD by `read-tree`, never a copy of the real index, whose stat cache would let a same-tick same-size edit pass as clean ([#5234](https://github.com/kuhlman-labs/fishhawk/issues/5234)). So every path is hashed, and the worktree and real index are untouched. A `read-tree` seed carries no skip-worktree bits, so in a sparse working dir the pin can record deletions for excluded paths and the `clean_tree` skip may not fire; the harm is bounded because the ref is local-only and create-only. The pin is parented on HEAD and created create-only (`update-ref <ref> <sha> ""`), so a second kill takes `n+1` and never clobbers. The leaf suffix (not `<stage>/timeout-<n>`) avoids a directory/file conflict with the held-commit ref. `releaseCheckpointRefs` never releases it. Events: `agent_kill_checkpoint_pinned` (ref, commit/tree/parent SHAs), `agent_kill_checkpoint_skipped` (`head_unresolvable` / `clean_tree`), `agent_kill_checkpoint_failed`; the last two are fail-open. A pin appends `; uncommitted agent work pinned at <ref> (commit <sha>)` as the LAST clause of the failure reason, so the leading `agent timeout after …` token is unchanged. Recover with `git checkout <ref> -- .` or inspect with `git diff <ref>^ <ref>`. Operator recovery when no resume is possible:

```sh
git push <remote> refs/fishhawk/checkpoints/<run_id>/<stage_id>:refs/heads/<slice-branch>   # an armed checkpoint
git stash apply refs/fishhawk/checkpoints/<run_id>/<stage_id>-stash                         # stranded edits only
```

**Stranded fix-up commit pin (`pinStrandedFixupCommit`, [#4337](https://github.com/kuhlman-labs/fishhawk/issues/4337)).** A fix-up pass whose `CommitAndPush` created its local commit and THEN failed (the incident: the pushed-tree re-verify, category B) used to leave that commit unreachable, so the pass recovered as "delivered nothing" while its in-scope work survived only as a prunable object. On the same `commit+push` error arm, for a fix-up whose failure armed no #3621 checkpoint (that arm already pinned the commit), the runner pins HEAD at `refs/fishhawk/checkpoints/<run_id>/<stage_id>-fixup-<sha12>` and appends, as the LAST clause of the reason, `; fix-up commit <sha> never reached the PR branch; its work is pinned at <ref> (inspect with `git show <sha>`, recover with `git cherry-pick <sha>`)`. Last placement is load-bearing: `upload.TruncateReason` keeps head+tail, so the clause survives an over-long verify-output reason into `pull_request_failed`, the stage failure reason and `stage_fixup_recovered.source_failure_reason`. Each refusal logs `fixup_stranded_commit_not_pinned {reason}` and pins nothing: `base_unresolved` (no base tip), `head_unresolvable` (HEAD unreadable or empty — checked BEFORE the ancestry probe), `not_descendant` (the base is not an ancestor of HEAD, or the probe failed: a foreign history is never pinned); HEAD equal to the base tip is the common no-commit shape and is silent; a pin failure logs `checkpoint_ref_pin_failed`. Success logs `fixup_stranded_commit_pinned {ref, sha, base_sha}`. With nothing pinned the reason is byte-identical. Lifecycle: the `-fixup-` ref is deliberately NOT released by `releaseCheckpointRefs` — a later pass that succeeds does not make this pass's commit worthless — so the operator decides what to recover (at most one per failed fix-up pass, keyed by the SHA prefix so passes never overwrite each other). The HEAD, ancestry, pin and base-tip reads are package seams (`fixupLocalHead`, `fixupIsAncestor`, `fixupPinRef`, `fixupBaseTipHead`). Pinned by `fixupstrandedpin_test.go` (real temp repositories for the helper; `TestRun_Fixup_CommitFailure_PinsStrandedCommit`, `_NoAdvance_ReasonUnchanged` and `_LongReasonKeepsClause` at the `run()` seam).

**Stage-end snapshot sweep and the process git-config install (ADR-115 D2, #4648).** `CommitAndPush` drops its snapshot ref on success and RETAINS it when the restore conflicts (`BaseRebaseConflictError.SnapshotSHA`, named in `Error()` with `git stash apply <sha>`). `openPRAndShipArtifact` defers `dropStageSnapshot`, which deletes `refs/fishhawk/stash/<stage>` when the attempt returns. That runs AFTER this failure site has pinned a base-fetch snapshot at the `-stash` checkpoint ref, so those edits stay durable. A conflict-retained snapshot stays recoverable only by the SHA in the error and the `base_rebase_conflict_reinvoke` note, until git prunes it. The sweep is log-only: `stage_snapshot_dropped`, `stage_snapshot_drop_failed`, and nothing when the ref is absent. Separately, `run()` calls `gitops.InstallProcessGitConfig` through the `installProcessGitConfig` seam, right after the `version` check and before the `specialist-job` dispatch. It appends `maintenance.auto=false`/`gc.auto=0` to the process env's command-scope `GIT_CONFIG_*` set, and `gitops.NewCommand` preserves the active entries and avoids duplicating the pins. A malformed inherited `GIT_CONFIG_COUNT` exits `exitUsage` with `runner_failed` reason `config`. Checkpoint-ref writes and deletes go through `checkpointGit` (`gitops.RetryLockContention` under `LC_ALL=C`), and so does every worktree-admin op. Contract: `runner/README.md` § "Concurrency-safe git".

**Base-fetch arm (`maybeArmBaseFetchFailureCheckpoint`), child-only.** Silent unless `errors.Is(err, gitops.ErrBaseFetchFailed)`. It pins the stash SHA whenever the error carries one, even with no verified tree. It ARMS a push-kind checkpoint only when every precondition holds, each refusal named on `push_checkpoint_not_armed {reason, source:"base_fetch_failure"}`: a decomposition child that is not a fix-up (`not_decomposed_child`); the backend advertised push-resume (`backend_capability_absent`); a non-empty verified tree (`no_verified_tree`); and `synthesizeVerifiedCommit` succeeds (`synthesis_failed`). The synthesized commit is `git commit-tree <verified tree> -p HEAD` with the stage's commit message plus an explicit `Signed-off-by: <author> <email>` trailer (DCO; `commit-tree` has no `--signoff`) under the App bot identity, re-proved for tree and parent before use. The checkpoint records branch = the slice branch, head = the synthesized commit, base = HEAD. CHILD-ONLY because a standalone run deliberately cuts from a freshly fetched base (ADR-035 / #861 / #797) — on an unpinned stage the commit-time `FreshFetchBase` fetch, and since #3973 on a pinned stage the dispatch-time pin, itself a tip freshly fetched by the #3454 advance — so a commit parented on its ambient HEAD could launder a foreign commit into the branch base — while a child's HEAD is the runner-controlled `child_base_checkout` base the verify ran on. A pinned standalone stage's HEAD at this failure site is the pin, but the arm stays child-only: #3973 did not edit this code (see "#4079 interaction" in the #3973 section).

**Child consume arm (`openHeldCommitPR`).** For `cfg.decomposedFromRunID != ""` every kind except `push` is refused before any token mint or forge touch (`child_resume_kind_unsupported`, PERMANENT, category C): a child never arms `pr_open` and never parks exempt-eligible, so either kind would open a PR from a slice branch. A child push resume runs the same four consume guards and `PushCommittedBranch`, then reports `pushed` with branch, head, base, file count and the served child handoff described below. The runner computes `files_changed_count` by diffing the held commit against its base directly, since the resume never checks the held commit out. It logs `push_resume_child_pushed`, releases the checkpoint refs and returns. It NEVER opens a PR. A report failure after the publish re-arms as `push`, not `pr_open`: the non-clobber guard accepts `tip == held SHA` and `PushCommittedBranch` is idempotent there, so the next retry re-reports. Pinned by `TestChildPushResume_PublishesAndReportsPushed`, `TestChildHeldCommit_RefusesNonPushKinds`, `TestChildPushResume_ReportFailureRearmsAsPush`, `TestBaseFetchFailure_ChildArmsSynthesizedCheckpoint`, `TestOpenPRAndShipArtifact_ChildBaseFetchFailure_ArmsAndNamesRefs` and `TestPushFailureCheckpoint_PinsCheckpointRef`. The done-means lifecycle (E55.16 / #3916) is `TestChildRetryLifecycle_PushFailureRetryRedispatch_NeverOpensPR`: a child push-transport failure arms and reports a push checkpoint, then `run()` with the `run_children` argv, fed the prompt served for those REPORTED coordinates, publishes the slice branch and reports `pushed` with no agent re-run and no PR-opener call in either pass.

**Honest residuals.**

- A SKIPPED verify (not a passed one) earns no verified tree, so it earns no agent-free resume: the #4079 incident's own verify was skipped (gateiso clone failure), so its retry is a full agent re-run. Only the `-stash` ref keeps that work durable.
- The held-commit and `-stash` refs are written only at the `commit+push` failure site. A failed committed gate can pin the verify gate's `fishhawk verify wip` commit (`-verify`, #4190; see "Verify-head pin and reverify resume"), and since #5535 a PASSING committed verify on a push-gated stage pins it too, immediately before the trace bundle is built (see "Pre-trace verify pin and the trace stage state"). A child torn down or reaped in the short window between a passing verify and that pin (the diff-coverage measurement), or whose pin failed open, still leaves the commit UNREFERENCED (recoverable only by an object scan within gc's grace period).
- ~~A concurrent stash push by another session between the stash and the SHA read pins the wrong stash commit.~~ Closed by ADR-115 D2 (#4648): the snapshot SHA is returned by the call that built it and lives on a stage-keyed ref, so no shared stack is read.
- The tree/parent re-proof inside `synthesizeVerifiedCommit` is belt-and-braces: `commit-tree` builds exactly the tree and parent it is given, so no fixture can make it fire.

## Child PR handoff ([ADR-174](../../../docs/adr/174-child-pr-handoff.md), #6199)

A successful child implement pass with trace upload takes one snapshot after
verify repairs and before packing. This requires a dispatch attempt and
`supports_child_pr_body_status` from that fetch. Fix-ups, parked and failed
passes and local-only bundles skip it. The 1 MiB reader tries the keyed PR
description first and tries the legacy path only on absence. The memo freezes
the source, reason, title and footer-free body, including a miss. Replacing
a file during upload cannot change the commit or report for that pass.

- Missing, empty, whitespace-only and title-only input yield `absent`.
  A malformed title, incomplete or oversized read, invalid UTF-8 or uncertain,
  invalid or blank redaction of nonblank text yields `withheld`. Neither
  borrows text from another sidecar, a placeholder or the issue.
- Apply the known-value and default redactors before JSON encoding. Keep
  internal line endings and spaces. SHA-256 covers these complete UTF-8
  bytes before fitting. The [bundle packer](../../internal/bundle/README.md)
  can append one reserved `child_pr_body` event only to the redacted upload.
  Agent-supplied copies are discarded. Raw, gate evidence and `--bundle-out`
  exclude the extra event. Size pressure leaves the baseline intact and logs
  only a bounded omission reason. Other pack failures retain the usual refusal.
- A signed fetch opts into exact held text with `X-Fishhawk-Child-PR-Body: v1`.
  The [upload protocol](../../../docs/api/v0.md) probes the current run and
  attempt with an uncached HEAD before **each** enriched delivery, including
  retries. Unknown support uses the legacy envelope. A redacted 202 must echo
  the run, stage, variant, running state and SHA-256 of the selected gzip.
  The attempt comes from the probed dispatch. A baseline success records
  omission. A mismatching acknowledgment cannot establish a match.
- The signed report separates `recorded`, `truncated` and `dropped_over_cap`
  from copy availability. The 8 KiB marked body and 32 KiB serialized request
  limits still apply. A rebase conflict starts a fresh child PR generation.
  Sweep both paths before each re-invocation. A missing or rejected rewrite
  loses the old description. Only identical complete redacted bytes can
  reuse the receipt. A changed tail means unavailable even if the prefix
  fits identically. The runner never uploads a replacement trace.
- Both the failed-push and synthesized base-fetch checkpoints carry the
  same selected text. A raw cut can lack a marker. An aggressive 4xx retry
  can discard all held text. Signed resume uses exactly the served fragment
  or absence and carries prior status and size separately, even on re-arm.
  It reads no sidecar and invokes no agent or trace upload. The new attempt
  requests association with the served checkpoint. Only the controller can
  verify continuity to the original upload. Legacy peers, mixed deployments
  and lost metadata can leave recovery unknown.

**Visibility limit.** Without a commit-message sidecar the existing Git
fallback includes the original PR body and footer, even for a synthesized
checkpoint commit. Git readers can already see an unredacted tail omitted
from a report. Commit text never proves recovery. Authorized trace readers
can see superseded or unpublished drafts and redaction can miss secrets.
Only the current protected comparison can confirm a retained copy. Ordinary
replacement and expiry still apply.

**ADR-167.** Reviewers receive agent claims from
`gate_evidence.data.fixup_counterfactuals` separately from runner measurements.
Child narrative stays outside that channel. A future prompt manifest records
the source and available/rendered bytes per consulted self-report, with
`included` for full delivery, `truncated` for compaction or partial loss and
`dropped` for omission, including reasons for loss. A locator alone delivers
no claim. This command writes no prompt manifest.

## Verify-head pin and reverify resume ([#4190](https://github.com/kuhlman-labs/fishhawk/issues/4190))

The incident shape (run e011d2a1): a successful implement agent pass, then a committed-tree verify gate that failed — often a flake or a failure entirely outside the change. The gate's throwaway `fishhawk verify wip` commit was reset away and referenced by nothing, a category B/C failure on a push-gated stage shipped its trace but no `/pull-request` failure report (so the backend left the stage `running` until the reaper failed it as "runner exited 1 before reporting a terminal state"), and the retry re-ran the whole agent. Flaky tests are NOT absorbed (the Captain's 2026-10-10 ruling; the absorb is #4229).

**Failure pin (#4190, #5596).** When a committed gate turns a successful implement pass into a failure, `pinFailedVerifyHead` considers the last `verify_run` with a nonempty head. After resolving its parent it can save that WIP commit at `refs/fishhawk/checkpoints/<run>/<stage>-verify`. The final clause follows all reason annotations and any diff-coverage replacement, before packing. Category A carries it in the manifest's `agent_failure_reason`, B/C in the failure report.

- If Git resolves different trees for the first and last heads, the reason ends with `; inspection-only verify head <sha> pinned at <ref>`. A scope fold, later plumbing failure (#5172) or expired fix amendment wait (#5412) still permits this local pin. A later uncommitted edit is absent. The failed head may contain unreviewed fix or auto-format edits outside backend policy evaluation. The failed trace can still carry only the original `git_diff`, and reverify ships no replacement trace. These edits require a fresh agent pass and must be reviewed and verified before reuse.
- A single head or an identical tree, including a no-op recommit (#4036), keeps `; verified head <sha> pinned at <ref>` and can qualify for reverify. A scope fold, plumbing failure after red or expired fix wait vetoes both the pin and reverify for this case.
- An unresolved tree comparison or missing head skips the pin (`verify_head_pin_skipped`). Parent resolution or ref write failure logs `verify_head_pin_failed`. Neither path adds a clause or checkpoint or changes the category or exit. An agent failure before the gates never reaches this logic.

**Inspect before retry.** In the runner host's repository, run `git show <ref>` using the complete `inspect_checkpoint_ref` action's `params.ref`. Check the commit against the full SHA in the reason. Each successful pin for a run and stage replaces the same local ref, so a failed head can displace a previously verified one. Use `git show <earlier-sha>` to inspect the displaced commit while Git retains it. A successful push releases the ref. Only a recorded checkpoint can trigger resume.

**B/C report.** After both trace variants upload, a committed-gate failure of category B or C on a `willOpenPR` / `willPushChild` / `willPushFixup` stage sends the `/pull-request` failure report with the gate's real category and reason (`runner_failed {reason:"committed_gate_failed"}`). Category A is unchanged — the manifest's `agent_failed` fails the stage. For a fix-up this triggers the existing #788 recovery, exactly as a fix-up push failure does. The report carries a `reverify` checkpoint ONLY when the stage is a standalone open-PR stage, the category is C, branch routing succeeds with a nonempty branch, the pin is an eligible agent-pass commit, and the backend advertised `supports_push_resume` (so it decodes `resume_kind` at all): branch = the stage's run branch, head = the pinned WIP commit, base = its parent, no verified tree, plus the agent-authored PR text (footer-free) when there is one. A child or a fix-up reports with no checkpoint. A successful ordinary push releases a leftover `-verify` pin (`releaseVerifyHeadRef`).

**Consume (`run()` held-commit early return → `runReverifyResume`, `reverifyconsume.go`).** The backend serves `held_commit_resume_kind:"reverify"` only to a runner advertising `reverify-resume`, never to a child or a fix-up. After the fix-up backstop, a non-child stage served it runs `reverifyPrecheck` (verify command, scope, held commit present, `held^ ==` served base, and `held^` equal to or an ancestor of a FRESHLY fetched `origin/<declared base>` — ADR-035, the standalone-refusal precedent of `notArmedNotDecomposedChild`). A miss logs `held_commit_resume_path {path:"fallback_agent_rerun", reason:<token>}` and the ordinary agent pass runs in the same dispatch; a pass logs `path:"reverify"` and no agent runs. A child served reverify is not intercepted: `openHeldCommitPR` refuses the unknown kind permanently before any forge touch. `runReverifyResume` then, in order:

1. `reverifyPrePushGates` — the reproducible pre-push gates `openPRAndShipArtifact`'s `verifyCommit` closure and `CommitAndPush` run, over the held commit with the same helpers: the post-commit scope assertion (#980, `gitops.OutOfScopePaths`), the scope-completeness shortfall gate (#1151, `gitops.MissingScopeFiles` over the served effective scope minus the served operator exemptions) and the binding-assertion gate (#1171, the served `binding_assertions`). A failure is PERMANENT category B: no verify runs, nothing is published, no agent fallback, no checkpoint.
2. `reverifyHeldCommit` — ONE full-form committed-tree verify (`FISHHAWK_VERIFY_PACKAGES` absent, so `scripts/test verify` runs its full loop plus the patch-coverage gate), plus one re-run only on an executed infra signature or exit 75. Category C: never judged (including a runtime-attested OOM kill, `gateOOMKilled`, ADR-102 A2 / [#5807](https://github.com/kuhlman-labs/fishhawk/issues/5807): `reverify_gate_not_executed` naming `FISHHAWK_GATE_MEMORY=<value>`, never re-run in place, pinned by `TestReverifyHeldCommit_OOMKilled`) or failing outside the change re-arms the reverify checkpoint (transient); failing inside the change, or undecidably, records none (permanent). The reason leads with the token and carries a redacted, bounded output tail.
3. `reissueSigningKeyForTerminalUpload` (#1182), then `synthesizeCommitOnParent`: a DCO-signed commit of the held tree on the held parent (same `git patch-id --stable`, so the #3665 change identity still matches), pinned at `checkpointRef`.
4. `openHeldCommitPR` with the PUSH kind and the held tree as the verified tree — the #3621 publish + PR-open tail. A later failure re-arms the cheaper push kind; success releases every checkpoint ref, `-verify` included. Its artifact carries `patch_coverage_outcome: skipped` BY DESIGN when the backend advertised the capability (#5825): the step-2 verify is not attested (§ "Patch-coverage outcome attest").

**Bar, honestly.** The resumed head clears the same full verify + patch-coverage bar and the same three reproducible pre-push gates as an ordinary push. The one ordinary-path gate it cannot reproduce is created-out-of-scope (#818): it reads `git ls-files --others` in the agent's WORKING tree, and a held commit has none. That is acceptable because the held commit is a committed snapshot whose COMPLETE changed-path set the scope assertion checks: an agent-created out-of-scope file is either in the commit (refused) or not in it (not published).

**Assumptions and residuals.**

- The held commit is reachable ONLY through `refs/fishhawk/*`. The gate clone is gateiso's local-transport `git clone --no-hardlinks <repoDir>` (`internal/gateiso/clone.go`), which copies the whole object store, so the clone carries it (pinned by `TestRun_ReverifyResume_SkipsAgentAndPublishes`, whose fixture reaches the held commit through the `-verify` ref alone). An ephemeral host loses the local ref and falls back via `held_commit_absent`.
- Approved mid-stage scope amendments are folded by the runner after the agent runs, so a stage that folded one cannot arm reverify. Only a proven tree change permits a failed-gate inspection pin. The next retry is an agent pass. The consume's scope assertion against the served `scope_files` (which omit folded paths) stays a second backstop.
- Pinned by `verifyheadreport_test.go` (pin, B/C report, A no-report, child/fix-up no-kind, old-backend no-kind, pin fail-open, release on success, agent-failure isolation, inspection after a committed fix, no pin for a fold alone, the no-fix-iteration C positive control), `verifyheadpin_test.go` (`TestVerifyHeadNotAgentPass`, `TestPinFailedVerifyHead`) and `reverifyconsume_test.go` (publish, three fallbacks incl. `held_commit_base_not_on_base`, three permanent gate refusals, outside/inside-change verify failure, push-failure re-arm, child refusal).

## Pre-trace verify pin and the trace stage state ([#5535](https://github.com/kuhlman-labs/fishhawk/issues/5535))

The incident shape (run f26c7b73): the manifest's `agent_failure_reason` carried the whole verify output, the 4.9 MB manifest line was unreadable to the backend's then 4 MiB reader, and the stage advanced as a no-changes pass. A verified tree the backend then fails at trace time was also named by nothing.

**Bounded manifest reason (`manifestFailureReasons`, `verifyheadpin.go`).** The category-A reason is scrubbed of acceptance-bound values and redacted over the FULL text, and only then is each variant cut with `upload.TruncateReason` to `MaxFailureReportReasonBytes` (head + tail, so the leading classification token and a trailing #4190 pin clause survive; redacting first means a secret straddling a cut leaves no fragment). When the full reason is over the bound and carries an infra-flake signature that `backend/internal/delegation.hasInfraFlakeSignature` recognizes (`backendInfraFlakeSignature`, KEEP IN SYNC), the literal `; verify_infra_flake_retry: …` marker is inserted before either the verified or inspection-only pin clause, so the classification survives a cut that drops the signature itself.

**Pin (`run()`, before the trace).** `committedVerifyPassed` is captured right after the committed gates, before the diff-coverage measurement can demote `res.OK`. When it holds on a push-gated stage (`willOpenPR`, `willPushChild` or `willPushFixup`), `pinPassingVerifyHead` pins the LAST `verify_run` head at the same `refs/fishhawk/checkpoints/<run>/<stage>-verify` ref the #4190 failure pin uses and both manifest variants declare it as `verify_pin_head_sha`. So the post-gate diff-coverage demotion (category B after a passing verify) is pinned too. It is inspection-only: it arms no reverify checkpoint, a stage with no committed `verify_run` head pins nothing and logs nothing, and it is FAIL-OPEN (`verify_head_pin_failed`, no manifest claim, the push proceeds). The #4190 pin runs only when the gate failed, so the two never both run. A successful push releases the ref (`releaseVerifyHeadRef`). A failed gate never declares `verify_pin_head_sha`. Its #5596 inspection pin can replace this passing pin on a later attempt.

**Trace stage state.** `uploadTrace` returns the backend's `upload.ShipResult`; `stage_state` and `stage_failure_kind` come from a variant that reports `trace_rejected`, else the first that reports `failed`, otherwise the last variant that reports a state; an absent `stage_state` never clears an earlier one. Both are positive lists:

- `failed` + `trace_rejected` on an OK pass that is not a fix-up: the backend refused the stage at trace time. The runner logs `trace_time_stage_failed {stage_failure_kind, verify_pin_ref}` and a `runner_failed`, does not push, open a PR or send `/pull-request`, keeps the pin, and exits non-zero.
- `failed` + `implement_review_rejected` (the #877 gating reject), an absent kind, or any other state: today's behaviour. The runner pushes, opens the PR and ships `/pull-request`, so #877's close still runs, and the success path releases the pin.
- A fix-up is pushed only when BOTH uploads were answered `running`; the backend holds every fix-up for its report. Otherwise `CommitAndPush` makes the commit and stops before the push with `gitops.ErrPushNotCleared` (category C); `pinStrandedFixupCommit` keeps the commit, also one the agent made itself, and the reason names its ref. The pass is reported failed unless the trace was refused, which the backend has recorded already. A pass that changed nothing still reports `fixup_no_changes`. An upload that fails altogether ends the run before the commit, as for every stage. A backend that sends no `stage_state` gets no fix-up pushes. Update the backend and the runner together, the backend first: the rule holds only with both.
- A failed committed gate (`res.OK` false) is never short-circuited: the #4190 B/C report and pin eligibility rules above apply regardless of the stage state.
- `running`: the stage is held for this process's `/pull-request` report, so every exit that does not push sends one, at most once (`pushReportSent`). A standalone no-changes push returns `errImplementNoChangesHeld` (the held flag rides in on the `pushCheckpoint` out-parameter, like `backendSupportsPushResume`), and `run()`'s push-failure arm reports it failed C and exits non-zero. A pass that fails without a report (an agent B/C failure, the diff-coverage demotion) is reported at the final exit with B kept and everything else C. If the raw upload answered `running` and the redacted upload then fails, the held report is sent before the reap-failure self-report; a pass that had already failed keeps its own reason ahead of the upload error, and B stays B. An unheld stage (an older backend) keeps the old behaviour: a no-changes push returns nil and an agent failure sends no report.

Every NEW report reason (the backstop, the redacted-upload-failure report, the pack-refusal detail) is scrubbed, redacted and bounded before the pin clause is appended. A post-trace report that arms no checkpoint and whose reason names no checkpoint ref gets `; verified head <sha> pinned at <ref>` from the pre-trace pin: an open-PR pre-push failure, the held no-changes report, the backstop and the `trace_upload` self-report detail. The kept ref exists only where a verify head was pinned; a held stage with no committed verify is reported without one.

**Pack refusal.** When `bundle.PackBytes` refuses (a load-bearing line over `bundle.MaxLineBytes`, or a total over `MaxDecompressedBytes`), the `bundle_pack` / `bundle_pack_redacted` arms self-report through `reportTerminalRunnerFailure` (constructing the upload client first when the trace was to be uploaded), ship no trace, and exit non-zero.

**Ephemeral runners and fix-ups.** On `runner_kind` `github_actions` the checkout, and with it the local `-verify` ref, is discarded with the job's VM, so a trace-time failure reason or an `inspect_checkpoint_ref` next action can name a ref that no longer exists; the local runner keeps it in the bound working directory. Pushing the pin to the remote is not part of this change. The backend omits the pin clause for a `push_fixup` manifest, and a fix-up whose trace-time failure the backend recovers in-request reports neither `failed` nor `running`, so the runner pushes as before.

Pinned by `verifyheadreport_test.go`: `TestRun_TraceRejected_KeepsPinNoPush`, `TestRun_TraceReviewReject_StillPushes`, `TestRun_CommittedGateFailC_TraceFailed_StillReports`, `TestRun_HeldPush_ReleasesPreTracePin`, `TestRun_HeldNoChanges_ReportsFailedC_KeepsPin`, `TestRun_HeldAgentFailureC_Reports` (redaction), `TestRun_HeldAgentFailureB_Reports`, `TestRun_HeldDiffCoverageDemotion_PinsAndReportsB`, `TestRun_HeldPrePushFailure_ReportNamesPin`, `TestRun_HeldCommittedGateFailC_SingleReport`, `TestRun_PreTracePinFailure_FailOpen`, `TestRun_HeldRedactedUploadFailure_SendsHeldReport`, `TestRun_PackRefusal_SelfReports`, `TestRun_ManifestReasonBounded`, `TestRun_ManifestReasonRedactedBeforeTruncate`, `TestManifestFailureReasons_KeepsInfraFlakeSignature`, `TestPreTracePinClause` and `TestPinPassingVerifyHead_NoVerifyRunIsSilent`.

## Required supplemental review across held-commit recovery (ADR-140 / [#5047](https://github.com/kuhlman-labs/fishhawk/issues/5047) D9)

A base-rebase re-invoke can owe a required supplemental review for the paths its second agent pass exempted. A held-commit resume must not lose that review: the push or PR open fails, the stage retries, and the resumed upload would otherwise ship the same head with nothing naming the paths. So the obligation travels with the checkpoint as `review_obligation` {`head_sha`, `stage_attempt`, `supplemental_scope_exemptions`}. **An absent or null list is unknown, an empty list is known none, and a non-empty list is known required.** That is why the wire list has no `omitempty`.

**The handshake's new half.** The runner advertises the fifth capability token, `review-obligation-resume`. The backend advertises `supports_review_obligation_resume` and serves `held_commit_review_obligation`. `run()` holds both on `cfg` (`heldReviewObligation`, `backendSupportsReviewObligation`, plus `stageAttempt`), and the runner sets the report key only when the backend advertised it, so every report against an older backend keeps its bytes.

**One arming control.** `bindReviewObligation` runs at every site that can own metadata: right after the post-push `pr_open` arm's whole-struct assignment, after `maybeArmPushFailureCheckpoint` and before its pin, after the child base-fetch arm (its set is always empty), and on the reverify arm in `run()` with a nil set, because that carrier is armed before any delta exists. On an armed checkpoint with an advertising backend it records the head, this dispatch's attempt and the set, `[]` when empty. `reportPullRequestFailure` copies it.

**Disarm against an old backend.** With an empty set nothing changes. With a non-empty set the checkpoint is disarmed and logged as `push_checkpoint_not_armed` reason `review_obligation_backend_capability_absent`: the old backend would serve the coordinates back with the obligation gone. A disarm pins nothing, the report carries no coordinates, and the retry is one ordinary agent pass. A park with a non-empty set against an old backend returns an error instead of parking, for the same reason, and that error reports category C. A park against an advertising backend carries the obligation through `reviewObligationForReport`; the backend decides what to withhold from its row.

**Repeated failed resumes.** `openHeldCommitPR`'s `fail` closure and `runReverifyResume`'s report re-carry `heldReviewObligationFor`: the served set, anchored to the head this resume holds, on this dispatch's attempt. A push resume that published and then failed re-arms the `pr_open` kind with the same set. A permanent refusal reports `push_discarded` and arms nothing. A reverify resume hands its synthesized head to `openHeldCommitPR`, which re-anchors; its set is empty by construction and the backend refuses a non-empty one.

**The resumed upload.** The success artifact adds `supplemental_scope_exemptions`, marshalled through `scopeExemptionEvidence` as the ordinary ship does, only for a non-empty served set. That is what re-enters the backend's required gating path. An empty set stays byte-identical to `testdata/wire/held_commit_pr_artifact.json`. The shared bytes are the sections of `testdata/wire/review_obligation_wire.json`.

**Consume guard (runner skew).** After the fix-up backstop and before the reverify intercept, `run()` clears `exemptOpenPR` unless `heldResumeObligationProven` holds, logging `held_commit_resume_path` with `path:"fallback_agent_rerun"` and reason `review_obligation_unknown_backend`. Reverify and child kinds prove none by construction. Otherwise only an advertising backend's recorded list proves anything: a backend that does not advertise, or sends no list or a null one, proves nothing, even with a stray obligation on the response. The ordinary agent pass runs in the same dispatch.

**Cost and limits, stated plainly.** During skew each such standalone resume costs one agent pass, non-gating configurations included, because the runner cannot read review configuration. Known none is runner-attested and capability advertisement is advisory; neither is a defence against a compromised runner (#5078). What decides whether the review actually completed is the backend's derived proof, never this retention.

**Pinned by** `main_test.go`: `TestBindReviewObligation_Modes`, the post-push, pre-push, base-fetch and reverify report tests, the park tests, `TestOpenHeldCommitPR_CarriesServedObligation`, `TestOpenHeldCommitPR_FailedResume_RearmsObligation`, `TestRunReverifyResume_Rearm_KnownNoneAnchoredToHead`, `TestRunner_RepeatedResumeFailures_RetainObligation` and `TestRun_HeldResume_OldBackendAbsenceIsUnknown`. Their fake backend stands in for the real one; the seam is the shared fixture, and `backend/internal/server` pins the other side.

### A live supplemental pass continues the upload (ADR-140 D8)

A retried pull-request upload can reach a backend whose required gating pass is still running, which can outlast the ordinary retry window. `upload.Client.ShipPullRequest` treats only the exact `503 review_round_in_flight` carrying `X-Fishhawk-Review-Pass-Remaining-Seconds` as proof of a live pass and re-posts the same signed bytes after `Retry-After`, within a bound fixed at the first such response: remaining plus a 30-second settle allowance. A later response cannot extend it, and it governs the whole remaining call. Any other answer decides.

Both callers pass the run's context, which has no deadline. Exhaustion returns `upload.ErrLivePassBudgetExhausted` with nothing moved, and a lost pass answers `409`; `pushFailureCategory` and `heldCommitShipCategory` map each to category C, and the `failed` outcome never waits, so the report lands and a resume re-arms its obligation. This is not an unlimited wait guarantee: a pass still running at its lifetime end is cut by the owner's deadline and decides nothing. Pinned whole-run by `TestOpenPRAndShipArtifact_LongSupplementalPass` and `TestOpenHeldCommitPR_LongSupplementalPass`. The client's own rules live with `runner/internal/upload`.

## Standalone held-commit resume opens a REAL pull request (E67.5 / [#2570](https://github.com/kuhlman-labs/fishhawk/issues/2570))

Both zero-re-run resumes above — the #1231 scope-completeness `exempt` resolution and the #2169 PR-open checkpoint — take the pre-agent short-circuit, so no agent runs and no PR-description handoff is written. `prTitleAndBody` therefore fell straight through to its generic fallback and the resumed PR opened as `chore: fishhawk implement stage <id>` with a two-line body: no summary, no test plan, and no `Closes #N` — so merging never auto-closed the trigger issue and `main`'s history recorded a meaningless commit subject.

**The /tmp handoff cannot serve the resume, so the text round-trips through the backend.** The issue's first proposal was to re-read the keyed `/tmp/fishhawk-pr-<run>-<stage>.md` handoff on resume. That cannot work: `openPRAndShipArtifact` resolves the PR text BEFORE `CommitAndPush` runs the gates that park, and `loadAgentAuthoredPR` DELETES the file it read on every read path (delete-after-read, so a stale handoff can never bleed into a later run). By the time the stage parks or checkpoints the file is already consumed — and on an ephemeral GitHub-Actions runner `/tmp` is gone outright before the retry dispatches. The backend is the only storage a same-host AND a fresh-host resume can both reach. `TestOpenHeldCommitPR_FallbackStillOpensPR` pins this: it asserts the PLACEHOLDER, so a surviving-handoff world would fail it.

**Capture at park / checkpoint time.** `prTitleAndBodyParts` splits `prTitleAndBody` into its pre-footer half, returning the agent's title + body and whether the agent actually authored them. `openPRAndShipArtifact` captures those values (only when agent-authored — the placeholder is deliberately never persisted, or the backend's fallback could not tell recovered text from a placeholder) and rides them on both reports: the `scope_park` ship, and the `pushCheckpoint` that `reportPullRequestFailure` copies onto the `{outcome:"failed"}` report. Both wire fields are `omitempty`, so every standalone report shipped without PR text — and every signature and content hash over it — is BYTE-IDENTICAL to the pre-#2570 bytes.

**Footer ownership is single and explicit.** The persisted body EXCLUDES the Fishhawk attribution footer. The runner that OPENS the pull request appends it exactly once — `prTitleAndBody` on the ordinary path, `openHeldCommitPR` on the resume path. Persisting a footered body would double the footer on resume, stamp it with the branch and audit URL of the wrong pass, and expose it to the size clamp below.

**Size budget: the MARSHALLED bytes, not the raw lengths.** The backend caps the request body at 32 KiB and rejects an oversized one 413, which would strand the stage in `running` — strictly worse than the placeholder. Budgeting raw string lengths is not enough: `encoding/json` HTML-escapes by default, so each `<`, `>` and `&` becomes a six-byte escape, a backslash doubles, and a control character expands to `\uXXXX` — a ~180 KiB raw title/body/reason set marshals to ~1.25 MB. So `upload.shrinkFailureBodyFields` / `shrinkParkBodyFields` MEASURE the serialized body and shrink until it fits, yielding in priority order: the nominal clamps (reason 30 KiB, title 300 B, body 8 KiB, all cut on a RUNE boundary so truncation cannot emit invalid UTF-8 — which `json.Marshal` would replace with a three-byte U+FFFD and GROW the payload), then the reason down to a 4 KiB floor, then TRUNCATING the PR body to the largest fitting prefix (`shrinkHeldCommitPRBody` binary-searches the retained length, MEASURING each candidate, and marks the result — an escape-heavy `## Summary` that overshoots the budget is shortened, not deleted, because dropping it degrades the resume to the synthesized fallback; below a 512 B retained-text floor the fragment is not worth its bytes), then dropping the PR body and title, then the reason below its floor, and finally a `false` shrink-exhausted return. The checkpoint COORDINATES are never dropped: losing them costs a full agent re-run, losing the PR text costs a placeholder the backend's fallback covers.

**Consume per-field.** `openHeldCommitPR` takes the served title and body INDEPENDENTLY, so a recovered title is never discarded because the body was empty; whichever field is empty falls back to the placeholder half. A resume that itself fails re-carries the served text on its own checkpoint, so a multi-retry outage does not silently degrade the NEXT retry back to the placeholder — the repeatable-resume property #2169 established for the coordinates.

**Never a new failure mode.** With no served text and nothing to synthesize from, the resume opens with today's placeholder and ships its artifact exactly as before. Unrecoverable PR text is a quality gap, never a reason to withhold a resume.

## A non-composed PR body is loud (E52.30 / [#3012](https://github.com/kuhlman-labs/fishhawk/issues/3012))

An implement pass shipped the generic placeholder PR body on its FIRST attempt — no Summary, no Test plan, no `Closes #N`, so merging never auto-closed the trigger issue — and nothing in the trace, the log or the audit chain said the agent's text had been skipped. `loadAgentAuthoredPR`'s commonest fallback branch (neither the run/stage-keyed `/tmp/fishhawk-pr-<run>-<stage>.md` handoff nor the legacy fixed path present) returned `prSourceFallback` with an explicit "don't log" and no reason, so a SKIPPED composition was byte-indistinguishable from a deliberately terse body and from the four other fallback branches.

This is the ORDINARY path, not the [#2570](https://github.com/kuhlman-labs/fishhawk/issues/2570) held-commit resume. `prTitleAndBodyParts` is the ONE composition site, shared by `openPRAndShipArtifact` and `openHeldCommitPR`; #2570 changed only how the RESUME recovers text, so this is neither a #2570 regression nor a second composition path.

**Six classifications, one bounded enum.** `prBodyReason` names why the shipped body is not the agent's:

| Reason | Branch |
|---|---|
| `""` (`prBodyReasonNone`) | composition SUCCEEDED — a non-empty agent title AND body |
| `handoff_absent` | neither the keyed nor the legacy path exists — BOTH reads failed `IsNotExist` (the silent branch that shipped #3011) |
| `handoff_unreadable` | a handoff path exists but the bounded read (`readSidecarBounded`, E64.12) failed for a non-`IsNotExist` reason — a permission error, a directory, OR an over-ceiling `errSidecarTooLarge` — on the keyed path, or the legacy path when the keyed one is absent (the oversize case also emits `pr_description_oversize`; see the bounded-reads subsection below) |
| `empty_file` | the handoff is empty after trimming |
| `empty_title` | the handoff's first line is blank |
| `body_absent` | a TITLE-ONLY handoff — the agent's title is honoured, the PR opens footer-only (or, when the commit-message sidecar exists, with the body rebuilt from it — see below) |

`body_absent` is classified on the body being EMPTY, not on which parse branch produced it, so `title\n\n` (a separator with nothing after it) is caught alongside a bare title line.

**A legacy read FAILURE is not a legacy absence.** The legacy fallback is consulted only when the keyed path is absent, and until the #3012 re-review it classified every `os.ReadFile` error there as `handoff_absent` — so an unreadable legacy handoff (a directory yielding `EISDIR`, a file the runner cannot read) shipped a marker and an audit record falsely claiming neither path existed: this issue's own defect, one branch over. Only `IsNotExist` is now an absence; anything else is `handoff_unreadable`, the same reason the keyed path carries for the identical failure. It gets no sixth wire value, but because the marker names the canonical run/stage-keyed path, the branch emits `pr_description_legacy_unreadable` (path + `detail`) so the path that actually failed appears in the trace — a path diagnostic alongside the pre-existing `pr_description_legacy_path`, not a third member of the composition-signal pair below.

**The composition function is PURE; the CALL SITES emit.** `prTitleAndBodyParts` classifies and RETURNS the reason, logging nothing. The emit lives at the two PR-opening call sites because only they know whether a fallback was subsequently RECOVERED — the held-commit resume replaces the placeholder from backend-served text AFTER composition returns, so emitting inside the composition function would log a composition failure on a resume that recovered successfully. That is the record-asserts-what-did-not-happen defect this issue is about, so reintroducing it here would be self-defeating.

**Three events.** `pr_body_not_composed` and `pr_body_recovered` are mutually exclusive; `pr_body_rebuilt` accompanies `pr_body_not_composed` and never replaces it.

- `pr_body_not_composed` — `{run_id, stage_id, reason, handoff_path}`. Emitted when the reason is non-none AND nothing recovered the body — including a body the runner rebuilt from the commit message (below), because composition still failed and the trigger issue may still need a manual close.
- `pr_body_rebuilt` — `{run_id, stage_id, reason, source: "commit_message", title_rebuilt}`. Emitted beside `pr_body_not_composed` when the ordinary path rebuilt the body from the run-branch commit message ([#5410](https://github.com/kuhlman-labs/fishhawk/issues/5410)). It means the rebuilt text was COMPOSED, not that a PR shipped with it: a decomposed child, a park or a resume can log it without opening a PR, exactly as `pr_body_not_composed` can. It does NOT clear the artifact's `pr_body_fallback_reason`.
- `pr_body_recovered` — `{run_id, stage_id, reason, title_recovered, body_recovered}`. Emitted ONLY when BOTH hold: composition fell back, AND the served body replaced the placeholder. A resume whose composition SUCCEEDED and which also carries served text emits NEITHER — there was no recovery to announce. The pre-existing `held_commit_pr_text_recovered` is unchanged; `pr_body_recovered` is its greppable counterpart, so `grep pr_body_not_composed` never matches a run that recovered. `pr_body_recovered` remains the ONLY event whose path clears the artifact reason.

**The marker is on the BODY, keyed to the REASON.** Whenever the reason is non-none — including `body_absent`, which is agent-authored — the call site prepends a block naming the run, the stage, the reason value and the handoff path checked, and stating that the body carries no agent-written `Closes #N` and what may still repair that: its cost line now reads "What this costs: the body below carries no summary, no test plan and no agent-written `Closes #N` reference. On GitHub, Fishhawk may append the trigger issue's reference when the PR ships (`Closes #N`, or `Refs #N` for a partial delivery); check for the line, and close the issue by hand if neither line is present." (a body rebuilt from the commit message carries the variant below, since the copied commit text may itself close the issue). The line is CONDITIONAL because the backend ship-time append ([#5381](https://github.com/kuhlman-labs/fishhawk/issues/5381)) does not always run; the marker never claims the merge will or will not auto-close. The rule is *reason != none implies the body names the failure*, NOT *the handoff was absent implies it*: a title-only handoff shipping an unmarked footer-only body would be the original bug reproduced by its own fix.

**The runner reports a missing auto-close; the backend ship-time guard may repair it ([#5381](https://github.com/kuhlman-labs/fishhawk/issues/5381)).** No `issueNumber` field exists anywhere in this package, so the runner structurally cannot synthesize the missing `Closes #N`, and a fix-up pass cannot rewrite the PR body ([#2782](https://github.com/kuhlman-labs/fishhawk/issues/2782)). The repair lives in the backend: when the implement PR ships, `reconcileShipIssueReference` (`backend/internal/server/partial_delivery_pr.go`) may append the trigger issue's `Closes #N` to the live PR body (`Refs #N` for a partial delivery). It may also NOT: on GitLab, for a scheduled or `on_demand` run, when the run's plan is unreadable, when the PR's head is not the run branch, or when the body ends inside an unclosed fence, nothing is appended. That is why both markers word the cost conditionally and tell the reader to check for the line and close the issue by hand if neither line is present. The runner logic is unchanged; only the marker text moved. The commit-message rebuild below restores the SUMMARY, and the runner itself still cannot add a `Closes #N` the commit message does not already carry.

**Rebuilt from the commit message when the sidecar exists ([#5410](https://github.com/kuhlman-labs/fishhawk/issues/5410)).** On the ORDINARY path, when the reason is non-none AND the initial-implement commit-message sidecar (`/tmp/fishhawk-implement-commitmsg-<run>-<stage>.txt`, fresh or #2840-replayed) supplied the commit message, the body is rebuilt from that message — the summary the run branch actually carries — instead of the placeholder. `implementCommitMessageParts` reports the message's source (`commitMessageSource.fromSidecar`); `rebuildPRTextFromCommitMessage` declines on the title + body fallback, so with no sidecar the body is byte-identical to before (placeholder + marker; the ordinary wire golden is unchanged). The rebuilt body is a marker variant (`prBodyRebuiltMarker`: the SAME first line and run/stage/reason/handoff lines, a line naming the sidecar it was rebuilt from, and a CONDITIONAL cost line — "What this costs: the runner added no test plan and no `Closes #N` reference, and the summary below may or may not carry one. On GitHub, Fishhawk may append the trigger issue's reference when the PR ships (`Closes #N`, or `Refs #N` for a partial delivery); check for the line, and close the issue by hand if neither line is present."; it asserts nothing about the copied text itself), then `## Summary` with the commit subject and body, then one attribution footer. TITLE RULE: a placeholder title becomes the commit subject; a `body_absent` (title-only) handoff keeps the agent's title. `agentPRTitle`/`agentPRBody` are never fed the rebuilt text, so the park/checkpoint/child-push carry only agent-authored text and a rebuilt body is never served back as `pr_body_recovered`. The artifact's `pr_body_fallback_reason` is unchanged. `openHeldCommitPR` is untouched (a resume has no sidecar). A fix-up pass has no implement sidecar, so it never rebuilds. `TestOpenPRAndShipArtifact_RebuildsBodyFromCommitMessage` drives every `prBodyHandoffCases` branch through the real call site.

**ORDERING: the marker and the rebuild are applied AFTER `implementCommitMessageParts`.** On the ordinary path `body` feeds BOTH the PR/artifact and the no-sidecar commit-message fallback. Marking (or rebuilding) first would stamp the marker into `main`'s squash commit message, where it cannot be un-shipped. `TestOpenPRAndShipArtifact_FallbackCommitMessageUnchanged` pins the no-sidecar ordering; the rebuild test asserts the pushed commit message is the sidecar with no marker or `## Summary`.

**The reason rides the artifact.** `pr_body_fallback_reason` is added to the `pull_request` artifact map ONLY when non-none, so every composed ship's bytes, content hash and signature are byte-identical (the #1218/#2570 omitempty discipline). The backend declares it on `pullRequestBody` (it must, or `DisallowUnknownFields` would 400 the ship AFTER the PR exists — the #2562/#2563 stranding shape), normalizes an unrecognized value to `unknown` rather than rejecting, and folds it into the `pull_request_opened` audit payload. Two shared wire goldens bind the modules: `testdata/wire/ordinary_pr_artifact.json` (produced by the real `openPRAndShipArtifact` with no handoff, POSTed by the backend suite through the real handler) and `testdata/wire/held_commit_pr_artifact.json`. Both golden tests run against an ISOLATED temp handoff dir and delete nothing under `/tmp`: pinning the production dir and `os.Remove`-ing the keyed plus the SHARED legacy handoff (as they did until the #3012 re-review) could destroy an active run's PR description mid-flight, costing that run exactly the Summary/Test plan/`Closes #N` this issue exists to protect. The fixtures still carry the production path literal — `substituteWireHandoffPath` rewrites the temp path back before the byte comparison, and FAILS if the marker does not name it, so the substitution can never become a silent no-op that greens a vacuous comparison. A THIRD shared `testdata/wire` golden binds a different cross-module contract: `testdata/wire/exempt_prompt_fields.json` is the ONE source of truth for the scope-completeness exempt prompt-response fields (#2501/#2558) — the backend projection test asserts its marshalled `promptResponse` equals it and `TestGoldenExemptPrompt_DecodesIntoFetchedPrompt` decodes the SAME file into `upload.FetchedPrompt`, so a one-sided backend tag change reddens the runner decode. Both modules read it via a `goldenExemptPromptJSON(t)` helper that walks to the repo tree and trims a trailing newline; the struct-level tag parity behind it is also pinned by `backend/internal/wirecontract`.

**Obligation for a future call site.** The emit is at the call sites BY DESIGN, which means a third production caller of `prTitleAndBodyParts` added without its own emit would regain today's silence. Stated here so it is discoverable rather than folklore.

## Standalone PR and commit-message replay after a base rebase (E67.93 / [#2840](https://github.com/kuhlman-labs/fishhawk/issues/2840))

Four PRs ([#2741](https://github.com/kuhlman-labs/fishhawk/pull/2741), [#2755](https://github.com/kuhlman-labs/fishhawk/pull/2755), [#2776](https://github.com/kuhlman-labs/fishhawk/pull/2776), [#2779](https://github.com/kuhlman-labs/fishhawk/pull/2779)) opened with the `chore: fishhawk implement stage <id>` placeholder title, a placeholder body and a placeholder commit message even though their agents had written a perfectly good PR description — so the trigger issue never auto-closed. The agent did nothing wrong; the stage hit a base-rebase conflict.

**The mechanism is delete-after-read meeting a second pass.** Both agent handoffs are one-shot files under `/tmp`:

| Handoff | Path | Loader |
|---|---|---|
| PR description | `/tmp/fishhawk-pr-<run>-<stage>.md` (plus the legacy fixed path) | `loadAgentAuthoredPR` |
| Initial commit message | `/tmp/fishhawk-implement-commitmsg-<run>-<stage>.txt` | `loadImplementCommitMessage` |

Each loader `os.Remove`s whichever path it read, on every return path, so a stale handoff can never bleed into a later run/stage. That is right ACROSS stages and wrong WITHIN one, because `openPRAndShipArtifact` resolves both handoffs BEFORE `CommitAndPush` can fail with `gitops.ErrBaseRebaseConflict` — and on that error `run()` re-invokes the agent (`reinvokeOnBaseRebaseConflict`, [#989](https://github.com/kuhlman-labs/fishhawk/issues/989)) and calls `openPRAndShipArtifact` a SECOND time. By then both files are gone, so the second pass falls through to the placeholder for the title, the body AND the commit message. The runner log was the only place this was observable at all, and it said nothing about it.

**These replay rules cover standalone PR descriptions and initial commit messages.** Child PR descriptions follow ADR-174 above, including the pre-pack snapshot and fresh generation on conflict.

**Standalone `agentHandoff` is a per-stage memo, armed lazily.** `cfg.handoff` is a runtime-set POINTER field on `config` (the `agentBinary`/`agentVersion` idiom), armed in `run()` immediately before the FIRST `openPRAndShipArtifact` call of a standalone implement stage. `config` is passed by value, but copying a struct copies the pointer, not the pointee — so both calls share ONE memo without adding a 16th parameter to a function with 38 test call sites and two shared wire goldens that construct its args directly.

Arming LAZILY rather than hoisting the capture above the retry is deliberate. A hoist would move the loaders' emits (`pr_template_warning`, `pr_description_legacy_path`, `implement_commitmsg_empty`) earlier in the runner log and break first-pass byte-identity. With a memo the FIRST read still happens inside `openPRAndShipArtifact`, at the same point, with the same emits in the same order; only a SECOND pass consults the memo. `TestAgentHandoff_ArmedNoConflictUnchanged` asserts an armed memo is indistinguishable from a nil one across every handoff shape, and the unedited `testdata/wire/ordinary_pr_artifact.json` golden is the independent byte-level detector.

**Three rules, each its own control.**

| Rule | Behaviour | Why | Pinned by |
|---|---|---|---|
| (a) fresh-first | ALWAYS attempt the fresh read; never short-circuit on a stored value | `baseRebaseConflictPrompt` re-requests both handoffs by absolute keyed path, so a compliant re-invoked agent re-writes them — and its text describes the RE-LANDED slice, so it must win | `TestRun_ImplementStage_BaseRebaseConflict_ReinvokeFreshHandoffWins` |
| (b) store-on-success | Store only `prSourceAgent` / `ok` captures | a first-pass MISS must not poison a later pass that DOES find text, and a cached fallback would announce a replay that never happened | `TestAgentHandoff_LoadOrReplay`, `TestRun_ImplementStage_BaseRebaseConflict_ReinvokeNoHandoffStillFallsBack` |
| (c) replay-on-miss | Replay the stored capture only when the fresh read yielded no agent text, and emit an event | the runner log is the only surface where this failure is visible | `TestRun_ImplementStage_BaseRebaseConflict_ReinvokeKeepsAgentPRText`, `TestAgentHandoff_ReplayEmitsEvent` |

Prefer-fresh, not replay-first, is the correct precedence: replay-first would silently discard the option-3 re-request this change also lands, and would ship a description of the slice the agent could NOT land. The cost is accepted and stated — a re-invoked agent that writes a WORSE description overwrites a good first-pass one.

**Fresh-but-MALFORMED loses to stored.** "Fresh wins" under (a) is scoped to fresh AGENT TEXT — a `prSourceAgent` read — so a re-invoked agent that DID re-write the handoff but botched it (an empty title, an unreadable file: `empty_title`, `empty_file`, `handoff_unreadable`) is a miss under (c), and the stored first-pass capture replays, discarding the fresh read's classification. This is deliberate, not an oversight: the memo exists precisely because the second pass cannot re-derive the agent's text, and a `prBodyReasonEmptyTitle` fallback is strictly worse for the PR than the first pass's real description. The malformed write does not vanish from the trace — the loader's own `pr_template_invalid` / `pr_description_legacy_unreadable` warning is emitted by the fresh read that precedes the replay, so the log carries the warning AND `pr_description_replayed` in that order. Pinned by `TestAgentHandoff_LoadOrReplay`'s `fresh malformed loses to stored` case.

A NIL receiver is a pure load that stores nothing, which is what keeps every un-armed path — the plan and acceptance stages, the held-commit resume, every fix-up pass — byte-identical.

**Two events, and how they relate to [#3012](https://github.com/kuhlman-labs/fishhawk/issues/3012)'s vocabulary.**

- `pr_description_replayed` — `{run_id, stage_id}`.
- `implement_commitmsg_replayed` — `{run_id, stage_id}`.

`pr_description_replayed` is the memo's sibling of `pr_body_recovered`: the same RESOLVED-STATE shape (composition fell back, then text was recovered, so record the recovery rather than a composition failure), reached by a different mechanism — an in-process memo across two `openPRAndShipArtifact` calls, versus backend-served text across a park/resume. They are distinct events because the mechanisms differ, but they must not disagree about what the audit records, so the memo REUSES #3012's vocabulary rather than growing a parallel one: a replay returns the stored `(title, body, kind, prBodyReason)` tuple VERBATIM, so the artifact's `pr_body_fallback_reason` resolves exactly as it did on the capturing pass. A full agent handoff replays reason `none`, which — because `emitPRBodyNotComposed` is keyed off the RETURNED reason — suppresses a spurious `pr_body_not_composed` by construction rather than by suppression machinery; `TestAgentHandoff_ReplayEmitsEvent` asserts that property rather than assuming it. A TITLE-ONLY handoff replays `body_absent` and is marked exactly as the capturing pass marked it — which means the call site emits `pr_body_not_composed reason=body_absent` a second time for the same stage, alongside `pr_description_replayed`. That double-emit is the accepted consequence of marking a replay identically to its capture rather than inventing a replay-only classification; it is pinned by `TestAgentHandoff_LoadOrReplay`'s `pr title-only replays body_absent` case so it stays a decision rather than an accident. When neither fresh nor stored text exists the FRESH fallback is returned verbatim, reason included, so a genuine absence still ships the marked placeholder and still emits `pr_body_not_composed reason=handoff_absent`.

A replayed pass emits FEWER file-level events than a real read would — no `pr_template_warning`, no `pr_description_legacy_path` on the second pass. That is deliberate single-emission (the discipline #3012 applied to `pr_body_not_composed`), and the two replay events are what make it greppable.

**`baseRebaseConflictPrompt` also re-requests both handoffs** (the issue's option 3), naming the exact absolute keyed paths via the runner's own `pullRequestDescriptionPath` / `implementCommitMessagePath` helpers so the prompt can never name a path the runner does not read, and stating that the previous attempt's handoffs were consumed. It takes `cfg` for that; the single call site in `reinvokeOnBaseRebaseConflict` is updated for the new signature. This is belt-and-braces only — the memo already closes the hole when the agent does not comply, which is the [#2658](https://github.com/kuhlman-labs/fishhawk/issues/2658) shape.

**`runVerifyFixLoop` consumes NEITHER handoff** (the `verify_fix_reinvoke` question the issue asks to check rather than assume). Verified by a caller sweep: the only production consumers of `prTitleAndBody` / `prTitleAndBodyParts` / `implementCommitMessage` are `openPRAndShipArtifact` and `openHeldCommitPR`, and the verify-fix loop calls none of them. The memo makes the question moot for any future re-invoke path added on this stage.

**Residual, deliberate.** A stage that opens a PR through any future THIRD pass inherits the memo automatically, because the memo lives on `config` rather than inside the retry block. A stage whose agent never writes a handoff at all still ships the #3012-marked placeholder, by design — the memo recovers text that existed, it does not invent text that did not.

## Success artifact carries the gate-certified tree (#3655)

`openPRAndShipArtifact` adds `verified_tree_sha` to the SUCCESS `pull_request` artifact — the tree the committed-tree verify gate certified for THIS ship (re-assigned by `runVerifyFixLoop` on a base-rebase re-invoke, and rebound to the re-verified pushed tree by the #969 pre-push hook on a tree mismatch), so it is always the tree the push carries. The backend RETAINS it as a human coordinate on a `review_head_mismatch` row; since #3665 the row's fire condition is the CHANGE-identity comparison below, not this tree (`backend/internal/server/README.md`). It is shipped rather than re-derived from `git rev-parse <head>^{tree}` because it is the SAME producer as the review side; `TestOpenPRAndShipArtifact_ShipsVerifiedTreeEqualToPushedTree` proves it equals the pushed commit's tree read back from a real bare origin. Omitted ENTIRELY when empty (no verify configured), so that artifact stays byte-identical (`TestOpenPRAndShipArtifact_EmptyVerifiedTree_OmitsKey`). `openHeldCommitPR` ships none — the held-commit resume has no runner-side tree, which the backend treats as its fail-closed skip. Adding the key changes the artifact's content hash (its idempotency key): a retried ship from the same build is still idempotent; one retried across a mid-stage runner upgrade would create a second artifact row — accepted, since the runner is respawned per stage.

### Change identity: `verified_change_id` and the verify_run `change_id` (#3665)

Comparing whole TREES (above) false-positived on every routine commit-time base advance: the same change re-staged onto a different base yields a different tree while nothing the reviewer judged was superseded. `gitPatchIDForCommit(ctx, repoDir, commit)` is the replacement identity — it resolves the commit's PARENT, captures `git diff-tree -p --no-color --find-renames --full-index <parent> <commit>` with `Output()`, feeds those bytes to `git patch-id --stable` as a `bytes.Reader` on stdin, and returns the first field.

- **The commit's own PARENT, not the recorded `base_sha`.** It is the only symmetric choice across a fresh implement pass (parent == recorded base), a `FreshFetchBase` restage (the branch is reset to `FETCH_HEAD` — or, on a pinned stage, to the `PinnedBaseSHA` pin, #3973 — and `base_sha` re-captured from it, so parent == base) and a fix-up (`RebaseFromRemote` resets to the remote tip, which under the ADR-035 sole-writer invariant is the run's own previous push). `base_sha` means something different on the `RebaseFromRemote` path and would report a different change on every fix-up ship.
- **The diff is BUFFERED, never streamed child-to-child.** An earlier form coupled the two with an `io.Pipe`, and that DEADLOCKS: neither an `*io.PipeReader` on `Stdin` nor an `*io.PipeWriter` on `Stdout` is an `*os.File`, so `os/exec` copies each through a goroutine whose completion `Wait` blocks on. A `patch-id` that exits before draining its stdin (killed, or erroring early) leaves diff-tree's stdout-copy goroutine blocked forever in `pw.Write`, so `diffTree.Run()` never returns — not even on ctx cancellation, because `WaitDelay` is unset — hanging the runner at PR-ship time. Buffering is affordable because an implement diff is bounded by the stage's `max_files_changed` cap, and it makes the early-exit case terminate: a `bytes.Reader` on stdin is copied through an `os.Pipe` whose write returns `EPIPE` once the child is gone, which `os/exec` treats as a clean stdin-copy end. `TestGitPatchIDForCommit_PatchIDExitsWithoutReadingStdin_NoHang` pins it against a seam shim whose diff-tree emits 2 MiB and whose patch-id exits at once without reading (the pre-fix form blocks past the bounded deadline).
- **`--stable` is required.** patch-id's default algorithm is sensitive to the order git emits per-file diffs, so two producer sites enumerating the same change could otherwise disagree.
- **BEST-EFFORT, NEVER-ERRORING.** A root/parentless commit, an unknown rev, a non-zero git exit, an empty diff or an unparseable line all return `""`. The backend reads `""` as UNDECIDABLE and records nothing, so a degrade costs the detector for that ship and never manufactures a verdict or fails the push. `gitPatchIDBinary` is a package var solely so a test can substitute a failing git and drive that degrade through the real call path.

Two producer sites, both stamping ONE id per gated commit via `stampVerifyRunChangeID` (a post-hoc payload stamper, not a new `verifyRunEvent` parameter, so that helper's many call sites stay untouched; an empty id leaves the payload byte-identical):

- **the reviewed side** — `runVerifyFixLoop` computes the id once per iteration right after step (b) resolves the throwaway commit's `headSHA` and stamps EVERY `verify_run` that iteration appends, because the (c) scoped pre-pass and the (c2) full re-verify gate the SAME commit (a #5693 direct full verify is the iteration's only one); `runVerifyGateCommitted` does the same for its run plus any infra-flake absorb re-run. The bundle carries it to `implement_review_started`. The pre-push strict re-verify's `emitReverifyRun` event is deliberately NOT stamped: it is written to `logSink` after the bundle is sealed (#742 forward gating), so nothing would read it.
- **the pushed side** — `openPRAndShipArtifact` adds `verified_change_id` to the SUCCESS artifact when non-empty. It is always the REAL pushed commit's id, including on the #969 reverify-pass path, so this side needs none of `verified_tree_sha`'s rebind bookkeeping. Omitted entirely when empty, keeping that artifact byte-identical (`TestOpenPRAndShipArtifact_NoChangeID_OmitsKey`), with the same content-hash/idempotency consequence recorded above.

`TestGitPatchIDForCommit_SameChangeOnAdvancedBase_EqualIDs` is the falsifiable form of the property the whole fix rests on: against real git, the same change on two different bases yields equal ids while the trees and commits differ. `_DifferentChange_DifferentIDs` preserves the run a1321dbb counter-example (five byte-identical files plus a sixth added by a mid-stage amendment must still differ). `_EmptyDiffReturnsEmpty` drives a real `git commit --allow-empty` through the helper: `patch-id` prints nothing, so the zero-field guard returns `""` rather than indexing an empty slice. `TestRunVerifyFixLoop_StampsOneChangeIDOnBothVerifyForms` proves the (c)/(c2) pair share one id.

## PR-open credential re-authentication (E67.62 / [#2730](https://github.com/kuhlman-labs/fishhawk/issues/2730))

An implement stage that runs the full hour could reach PR-open holding a dead GitHub App installation token and fail the WHOLE stage `401 Bad credentials` — after the gate-verified commit was already pushed. The credential is minted in `openPRAndShipArtifact` after any signer wait, but the forge write happens after `CommitAndPush`, whose committed-tree verify (plus the verify-fix loop) can run for minutes; App installation tokens live ~1 hour and the backend's `githubapp.CachedProvider` only guarantees `RefreshLeadTime` (5m) of remaining life at mint. So the push succeeds on that token and the PR-open 401s.

**The trigger is empirical, not a heuristic refresh.** `gitops` classifies a 401 on the PR create POST, the list-by-head GET, and the GitLab MR create by wrapping `gitops.ErrUnauthorized` into each error (the existing status + body text is retained verbatim; the sentinel rides as a trailing wrap). `openChangeRequestWithReauth` wraps BOTH PR-open call sites — the ordinary open-PR push and the held-commit / `pr_open` resume — and keys off `errors.Is(err, gitops.ErrUnauthorized)`: it re-mints the installation token and re-attempts **exactly once**. Three parts of that are load-bearing:

- **401-ONLY.** A 403 (valid credential, insufficient permission), a 422, a 5xx, or a transport error passes through with its error value UNCHANGED — no re-mint, no second attempt, same downstream category. GitHub returns 401 for an expired/invalid credential and 403 for a permitted-but-not-allowed one, so keying on 401 does not swallow permission faults.
- **EXACTLY ONCE.** The re-attempt is straight-line code, not a loop, so a genuinely-invalid credential costs one extra HTTP call and can never become an unbounded retry.
- **NO DUPLICATE PR.** `gitops.OpenPR` is idempotent adopt-then-create (#2167): it lists by head first and adopts, so the re-attempt cannot open a second pull request.

**401 stays OUT of `retryableStatus`.** Replaying a dead credential against the same endpoint in place cannot succeed; re-authentication belongs to the caller, which is the only layer that can mint. `TestOpenPR_UnauthorizedSingleRoundTrip` pins that as one round trip per call.

**Three distinct recorded outcomes, each self-diagnosing.** An expiry a fresh credential FIXES is not a failure at all — the stage proceeds and emits `pr_open_reauth_attempted` then `pr_open_reauth_succeeded`. A re-mint that itself failed reports the 401 AND the mint error. A fresh credential rejected too is reported explicitly as a genuinely-invalid credential (`a freshly minted credential was rejected too … NOT a mid-stage token expiry`) naming the remedy per forge — the GitHub App installation, or `FISHHAWK_GITLAB_TOKEN`'s `api` scope. A second attempt that fails for a DIFFERENT reason is annotated `after credential refresh` so it is not misread as an auth fault.

**`token_held_seconds` is HELD age, a LOWER BOUND on token age.** Both events carry `token_held_seconds`: the wall time between this runner obtaining the credential (`runnerNow()` right after `mintImplementToken`) and the 401. It is deliberately NOT called token age — `CachedProvider` can serve an already-aged cached token, so true age is this number or more. Real issuance metadata would have to come off the wire (`upload.FetchInstallationTokenResult` carries only `token`), and neither the `gh` CLI fallback nor the operator-supplied GitLab token has an issuance time at all, so the field is named for exactly what it measures.

**A revoked-but-unexpired token correctly stays a failure.** The backend cache keys on remaining lifetime, not on validity, so a re-mint inside the refresh-lead window returns the SAME revoked token, the second attempt 401s, and the stage fails as a genuinely-invalid credential — which is the truthful report. The same is true on GitLab, where a re-mint returns the same static `FISHHAWK_GITLAB_TOKEN`: one extra bounded HTTP call, then a bad-credential report. Neither is special-cased.

**Since #3443 this is the backstop, not the primary defence.** The section below refreshes the token AFTER the committed-tree verify and rebinds the credential this re-auth receives, so the PR-open normally holds a seconds-old token; `token_held_seconds` on the `pr_open_reauth_*` events therefore measures from that refresh (or from the top-of-function mint when the refresh failed) and keeps its lower-bound meaning.

## Post-verify push-token refresh (E68.67 / [#3443](https://github.com/kuhlman-labs/fishhawk/issues/3443))

The #2730 re-auth only covered the FORGE write. The GIT ops had the same fault one step earlier: the token is minted in `openPRAndShipArtifact` after any signer wait, then held across `gitops.CommitAndPush`'s `VerifyCommit` hook — the #802 committed-tree gate and, on `verified_tree_mismatch`, the FULL pushed-tree re-verify, which runs 25-30 minutes — and the very first authenticated post-verify git op, the `--force-with-lease` `ls-remote` in `observeRemoteHead`, failed `exit status 128 (remote: Invalid username or token)` category-C on a token the backend's `githubapp.CachedProvider` had served with as little as `RefreshLeadTime` (5m) of life. The verified commit was stranded locally.

**The fix is at the gitops seam.** `gitops.CommitAndPushArgs.RefreshPushToken func(ctx) (string, error)` is optional; when set, `CommitAndPush` calls it EXACTLY ONCE, AFTER the `VerifyCommit` hook returns and BEFORE the first post-verify authenticated op, and rebuilds the process-scoped `authConfigEnv` from the fresh token. The ordering is mint → verify hook (possibly 30 min) → refresh → lease `ls-remote` → push → PR-open. The pre-verify `FreshFetchBase` / `RebaseFromRemote` fetches deliberately keep the initial token — they run seconds after the mint. A nil hook keeps the single-token behavior byte-identical. The runner wires the hook to `mintImplementToken` and rebinds the held `token` + `tokenHeldSince`, so the later PR-open also uses the freshest credential.

**A refresh failure DEGRADES, never aborts.** A mint error OR an empty token (which is a refresh failure, not a credential) keeps the held `authEnv` and is recorded — the verified commit must not die on a backend blip. The failure is annotated onto any subsequent auth rejection (`the post-verify push-token refresh had already failed: …`) so the record shows both faults.

**Defence in depth: an auth-rejected op refreshes and retries EXACTLY ONCE.** Both the lease `ls-remote` and the `git push` route through `authedRemoteOp`. When the op fails with a remote credential rejection — `isRemoteAuthRejected` matches the git stderr `runOutEnv` folds into the error: GitHub's `Invalid username or token` (verbatim from the #3443 logs), git's `Authentication failed for` (HTTP 401 wording), `could not read Username` (a 401 on an extraheader-authenticated request under `GIT_TERMINAL_PROMPT=0`, the shape the fixture produces), or a literal `returned error: 401` — it refreshes and re-runs the op once. Straight-line code, never a loop: a second rejection returns `after push-token refresh: …` with exactly two attempts; a failed retry refresh returns the rejection annotated `push-token refresh after auth rejection also failed: …`. Every other failure (network, non-fast-forward, a `stale info` lease rejection, a 403) is returned as the SAME error value with no refresh and no second attempt. A nil hook never retries. `TestIsRemoteAuthRejected` classifies REAL git stderr captured from the 401 fixture, so a git wording change fails there rather than silently disarming the retry.

**Env pins on the retried ops.** Every git invocation `authedRemoteOp` runs carries `GIT_TERMINAL_PROMPT=0`, `LC_ALL=C` and `LANG=C` appended after the auth entries (later entries win in exec's environment): the prompt pin makes a rejected credential fail fast instead of blocking on a tty, and the locale pins keep git's client-side wording the English text the classifier matches regardless of the host locale. Nothing is persisted to any config file on either token (#1933).

**Two new log events.** `push_token_refreshed` (`token_held_seconds`, `changed`) on success and `push_token_refresh_failed` (`token_held_seconds`, `detail`) on a mint error or empty token. `token_held_seconds` keeps its #2730 lower-bound meaning: wall time since THIS runner obtained the credential, which `CachedProvider` may already have aged. Each refresh adds one `POST /v0/runs/{id}/installation-token` (2-8 ms on a cache hit) and one `installation_token_issued` audit row per implement push — the OIDC pre-step, initial push mint and post-verify refresh account for three. A failed final run-state read can require another push mint.

**What stays out.** Backend changes — `expires_at` on the installation-token response, a minimum-remaining-lifetime guarantee — are deliberately deferred: with the runner re-minting immediately before the push, `CachedProvider`'s existing ≥5-minute-at-mint guarantee covers the seconds the `ls-remote` + push + PR-open take. The operator files the follow-up.

**Residuals, stated.** A token revoked rather than expired still fails truthfully as in #2730 (the cache serves the same revoked token on refresh; the retry rejects again). The `gh` CLI and GitLab (`FISHHAWK_GITLAB_TOKEN`) credentials are static, so the refresh returns the same token (`changed:false`) and is a no-op for them. The classifier is a stderr text match — a forge that rejects a credential with wording outside the four markers passes through as a non-auth failure with the pre-#3443 single attempt.

## Migration-number collision → scope-amendment DECISION (E67.73 / [#2748](https://github.com/kuhlman-labs/fishhawk/issues/2748))

Two concurrent items that both add a database migration are planned against the same next free number. Whichever lands second must renumber its files — the correct engineering move — but `scope.files` pins the filename the stale plan chose, so the renamed pair is a net-new out-of-scope CREATE and the #818/#825 created-out-of-scope gate fails the stage category-B before the push. The operator then hand-drives `fishhawk_resume_run` with `add_scope_files`.

`runner/cmd/fishhawk-runner/migrationrenumber.go` does **not** relax that gate and does **not** auto-substitute anything. It RECOGNIZES the shape and turns it into an operator-gated scope amendment, reusing the mid-stage amendment machinery that already exists: `POST /v0/runs/{id}/scope-amendments`, the amendment park `fishhawk_await_stage` surfaces as `amendment_pending`, and `fishhawk_decide_scope_amendment`.

**Where the park sits, and why not in the gate.** The gate closure itself CANNOT park. `verifyCommit` runs inside `gitops.CommitAndPush`, AFTER `StageScoped` has already built the scope-only commit against the NARROW declared set and BEFORE the push — the created migration files are not in that commit, so honouring an approval there would mean redoing the whole `FreshFetchBase`/snapshot/re-stage/re-commit/re-verify cycle. The park is therefore placed at the point that DECIDES whether the gate will fire: in `run()`, immediately before the first `openPRAndShipArtifact` call, gated on `willOpenPR` (implement && !noPR && not a decomposed child && not a fix-up) — precisely the applicability set of the gate's open-PR arm. That is the same pre-commit position `refreshScopeAmendments` already folds approved amendment paths at, so the fold mechanism is reused verbatim and recognition is indifferent to whether the agent staged the files.

**The recognition predicate** (`recognizeMigrationRenumbers`) is purely declared-driven and filesystem-only — no git, no index, no base tree. For each DECLARED `scope.files` migration pair it requires ALL of:

- the parent directory's **basename is exactly `migrations`** — a migration-shaped file under `testdata/`, `fixtures/`, or a `migrations-old/` sibling is a fixture, not a migration;
- the basename matches `NNNN_<slug>.{up,down}.sql` with a non-empty slug;
- the declared pair is **complete** ({up,down}) under one (dir, slug, number) key — a declared half-pair is never a candidate;
- **both declared paths are ABSENT** from the work tree (`os.Lstat` → `fs.ErrNotExist`). `os.Lstat`, not `os.Stat`, is deliberate: a dangling symlink at a declared path returns the link's own info rather than `ErrNotExist`, so it counts as PRESENT and disqualifies the candidate — the fail-closed direction;
- the SAME directory holds **exactly one** complete same-slug {up,down} pair of regular files carrying a **different** number — zero or two-or-more disqualifies;
- neither created path is itself already declared (an already-folded path needs no amendment);
- a final **strict global 1:1 sweep**: if any declared or created path appears in more than one substitution the WHOLE result is rejected, not just the offending entry.

`os.Lstat` / `os.ReadDir` errors return `(nil, err)` — fail-closed at the predicate, which the caller turns into fail-open (`migration_renumber_scan_skipped`, proceed unchanged). A ReadDir on a NONEXISTENT directory is not an error: there can be no created pair there, so that candidate is simply disqualified and the common no-collision run stays silent. A fresh result slice is allocated on every invocation with no package state and no cached listing, so the base-rebase re-invoke arm re-derives everything from the work tree as it stands then.

**The one thing recognition cannot re-derive: an already-folded created path's provenance.** Attempt 1's approval folds the created pair (say `0071`) into `cfg.scopeFiles`. If the base-rebase re-invoke renumbers AGAIN (`0071` → `0072`), the declared set holds TWO absent same-slug pairs — the plan's `0070` and the folded `0071` — both resolving to the one on-disk `0072` pair, which the strict 1:1 sweep rejects wholesale: no amendment offered, second ship category-B. That state is structurally IDENTICAL to the genuinely ambiguous shape the sweep exists to reject (a plan declaring two same-slug migrations and delivering one), so no predicate over (declared, on-disk) alone can separate them. `run()` therefore passes attempt 1's APPROVED substitutions back into the re-invoke's `maybeParkForMigrationRenumber`, and `dropAbsentFoldedCreations` removes exactly those created paths from the declared set fed to recognition — leaving the sweep untouched for every other shape. The drop is CONDITIONAL on both created paths being ABSENT: a folded pair the re-invoked agent left in place stays declared, so the "created pair already declared" branch still disqualifies it and no spurious second request is filed; a half-present pair likewise stays declared. Each dropped path gets its own exemption, since it remains in `cfg.scopeFiles` from the first fold but is no longer in the work tree.

**What the recognition does NOT establish.** It carries **NO allocation proof** — a same-slug `9999` candidate, or a number colliding with a third concurrent run, is recognized and offered exactly like a correct `0071`. It carries **NO base-freshness invariant** — it is a pattern match on declared-vs-on-disk paths, never a claim about what the base tree contains. Whether the renumber is *right* is the operator's decision (or a delegated auto-decide policy's). The cost of a wrong recognition is one declined amendment.

**Strict substitution semantics.** On `approved` the driver re-runs `refreshScopeAmendments` (reuse, not a parallel fold) so the created paths enter `cfg.scopeFiles`, and returns one `scopeExemption` per SUBSTITUTED DECLARED path. The exemption is what stops the #1151 scope-completeness gate demanding the stale declared path — the amendment SUBSTITUTES rather than merely ADDS. Those exemptions are merged into the enforcement set AND passed as `supplementalExemptions`, so the backend re-emits them as a supplemental `scope_files_exempted` audit row (#1218) — the visibility surface, since the trace bundle already shipped under #742 forward gating.

**The gate is NOT widened.** The amendment names ONLY the recognized created paths. Any other created file — a plain `created.txt`, or a migration whose slug matches no declared entry — is not in the request, so an approval cannot fold it and the created-out-of-scope gate still fails the stage on it. A MIXED created set therefore costs one approved-but-insufficient amendment before the unchanged category-B; that is an accepted residual, not a bug.

**Trace events**, emitted on the JSONL log sink: `migration_renumber_recognized` (the substitutions) and `migration_renumber_amendment_decided` (`amendment_id` + `decision` ∈ `approved|denied|undecided|unavailable` + `detail`). The decision event fires on EVERY exit path, including every error path, so a recognition is never silent.

**Fail-open ladder — every branch returns `(false, nil)` and leaves the stage on today's category-B path:** a nil client, an empty MCP token, a POST failure (`422 amendment_budget_exhausted`, `409 stage_not_implement`, `403`, or any other status), a POST that returns no amendment, a list-poll fetch failure, context cancellation, an explicit `denied`, and an amendment still `pending` when the decision budget expires. The blocking wait is bounded by `migrationRenumberDecisionBudget` (900s, matching the backend's `AmendmentPollWindowSeconds`) using the existing `?wait=N` long-poll, and honours ctx cancellation. The one branch whose terminal class is NOT category-B is context cancellation — see "Deadline during the park" below for why, and for the classification it does produce.

**The fold is BACKEND-AUTHORITATIVE, which is why a lost denial cannot reach origin from the runner alone.** The driver never widens `cfg.scopeFiles` itself: on `approved` it re-runs `refreshScopeAmendments`, which folds only rows the BACKEND reports as `approved`. So deleting the driver's own `decision != "approved"` early return does NOT put a denied path on the remote — the stage claims approval in its trace event, folds nothing, and still fails category-B. Both layers must lose the denial before anything is pushed. `TestRun_MigrationRenumber_AmendmentDenied_CategoryBUnchanged` is split to match: its `decision` assertions catch the single-point driver regression, its no-`scope_amendments_folded` and untouched-origin assertions catch the full-chain one. That split is recorded in the test's own doc comment with the observed failure text for each mutation, because a single-point driver mutation leaving the pushed state untouched is exactly the shape that makes a pushed-state counterfactual read as satisfied when it never ran.

**The budget bounds the BLOCKED request, not just the gaps between requests.** Checking the deadline only after a long-poll returns lets a request issued just under it hold the stage for another full `migrationRenumberWaitSeconds` — and indefinitely if the server does not honour `?wait` at all. So each iteration bounds its fetch both ways: `boundedRenumberWaitSeconds` floors the per-request `?wait=N` to the whole seconds remaining (a sub-second remainder yields `0`, which omits the parameter and returns immediately), and the request carries a `context.WithDeadline` at the budget so a server ignoring `?wait` cannot outlast it either. A fetch that fails because THAT derived deadline fired classifies as `undecided` — the budget is what ended it, and reporting a healthy backend as `unavailable` would misname the failure. The split is decided by the CAUSE (`errors.Is(err, context.DeadlineExceeded)` with the parent context still healthy), never by reading the clock after the error, so a genuine backend failure landing near the deadline stays `unavailable`; a PARENT cancellation, and a parent DEADLINE (the stage-level timeout), both stay `unavailable` too. `TestAwaitMigrationRenumberDecision_BlockedFetchHonoursBudget` drives a genuinely blocking fetch (`hold` = 50x the budget) and asserts on elapsed wall clock, since a driver that checks only between requests returns the same `undecided` string, just far later.

**Amendment-budget interaction.** The per-stage cap is `maxScopeAmendmentsPerStage = 2` and is counted ON ROWS, so denied requests consume it. A stage whose agent already filed two mid-stage amendments gets `422 amendment_budget_exhausted` for the substitution request and falls open to today's category-B. Real, accepted limitation.

**Scope-cap residual.** Approving GROWS the effective `scope.files` count by the number of created paths — the stale declared entries remain in `scope.files` and are only EXEMPTED from the completeness gate — so a run already near `max_files_changed` could be pushed over by the approval. The backend already surfaces `effective_scope_files_after_approval` and `max_files_changed` on the pending amendment, so the operator sees the number before deciding. Documented, not mitigated in code.

**Deadline during the park.** The blocking wait runs after the agent has finished, so it consumes stage wall clock without producing work. The runner's stage deadline (`cfg.timeout`) bounds the AGENT INVOCATION only; the post-agent path has no deadline of its own. Two distinct expiries can end a park, and they resolve to DIFFERENT terminal classifications — both verified behaviourally, end to end through `run()`, not reasoned about:

- **The DECISION BUDGET expires with the parent context healthy.** The driver returns `(false, nil)` with `decision:"undecided"`, the stage falls through to the unchanged created-out-of-scope gate, and the terminal classification is **category-B** — byte-identical to the same fixture whose park never blocked at all. `TestRun_MigrationRenumber_ParkExpiry_ClassificationMatchesUnparked` asserts that equivalence directly.
- **The PROCESS/STAGE context is cancelled while the long-poll is held.** The driver returns `(false, nil)` with `decision:"unavailable"` and `detail:"context canceled"` — the fail-open branch, not a decision — but that same cancelled context then flows into the whole `openPRAndShipArtifact` chain, which fails at its first git call. The terminal classification is therefore **category-C** (`rev-parse HEAD: context canceled`) with `runner_cancelled` and `exitCancelled`, i.e. the standard #435 cancellation contract. Category-C is the CORRECT class here and category-B would be wrong: the commit chain never ran, so no gate reached a verdict on this tree, and an interrupted stage is retryable infra rather than a park-for-re-scope. `TestRun_MigrationRenumber_ParentCancelledDuringPark_ClassificationUnchanged` pins it against a control that delivers the SAME cancellation at the post-park egress boundary with no park ever blocking: the two classifications match, so the park contributes no failure class of its own. Nothing reaches origin on either.

**No HTTP-surface change.** The `?wait` query parameter already exists and is already documented; `upload.FetchScopeAmendmentsArgs.WaitSeconds` is additive and omits the parameter entirely when zero or negative, so the #961 pre-commit refresh and the #2601 undecided-detection requests stay byte-identical. No new endpoint, no new audit kind, no new Notifier method: the reused `scope_amendment_requested` / `scope_amendment_decided` rows and the existing `must_page_human` `scope_amendment` ping fire unchanged.

## Scope-amendment SETTLE WAIT before the verify gates (E68.42 / [#3320](https://github.com/kuhlman-labs/fishhawk/issues/3320))

**The incident (run 6d3ba9fe).** At agent exit `run()` did exactly ONE amendment fetch (`refreshScopeAmendments`, #961) and then immediately ran either the committed-tree verify-fix loop (#651) or the single-shot committed gate (#802). The agent had filed a mid-stage amendment; the operator approved it **within one minute** — but seconds AFTER that single fetch. The approval was therefore invisible to the fold, the gates ran against a scope-only tree that excluded the approved file, and the stage failed on exactly the two tests that file would have fixed. Worse, the same still-`pending` row then tripped the #2601 undecided detection, which WITHHOLDS the verify-fix reinvoke — so the stage could not even self-correct.

**The fix is a bounded PAUSE, not a new gate.** `awaitPendingScopeAmendmentSettle` (`scopeamendwait.go`) runs immediately before the fold. When this stage has an amendment still `pending` at agent exit, it long-polls `GET /v0/runs/{id}/scope-amendments` (the `?wait=N` primitive #2748 added to `upload.FetchScopeAmendmentsArgs`) until every pending row for THIS stage is decided, the settle budget elapses, the fetch fails, or the context is cancelled — and only then lets the fold read the list. It changes **when** the existing fold observes the amendment list and nothing else.

**Ordering, three steps, load-bearing:** settle-wait (let an in-flight decision land) → fold (approved paths enter `cfg.scopeFiles`, emitting `scope_amendments_folded`) → `detectUndecidedScopeAmendments` (#2601). #2601's monotonic-status argument is **strengthened**, not weakened: a row still `pending` after the settle wait is genuinely undecided rather than merely un-awaited.

**It cannot change WHAT is committed.** The function takes `cfg` **by value**, deliberately unlike `refreshScopeAmendments(*config)`. The fold that runs immediately after remains the SINGLE writer of `cfg.scopeFiles`, so the #960 verified-tree invariant is untouched. A reviewer reading the two adjacent call sites will notice the asymmetry; it is the point.

**THE BUDGET BOUNDS THE WHOLE FUNCTION, THE INITIAL PROBE INCLUDED.** The deadline is computed **once at function entry**, after the no-op guards and **before any network call**, and the initial no-wait probe derives its context from that same deadline exactly as each loop iteration does (only the context changes; `WaitSeconds` stays 0). So probe time is **DEBITED from the budget rather than added to it**, and a stalled or hung probe against an unresponsive backend can never make the function exceed the bound it advertises. `waited_ms` is measured from that same origin and therefore includes the probe. `TestAwaitPendingScopeAmendmentSettle_ProbeBlocksPastBudget_BoundedAndFailsOpen` pins it with a fake whose first fetch honours its context and returns only when that context expires; moving the deadline computation to after the probe makes it go RED on elapsed wall clock.

**Tuning vars** (package-level `var`s so tests can shrink them; the number stays a one-line change):

| var | default | what it bounds |
|---|---|---|
| `scopeAmendmentSettleBudget` | `120s` | the TOTAL blocking bound on the whole function, probe included |
| `scopeAmendmentSettleWaitSeconds` | `30` | the per-request `?wait=N` hold the backend applies |
| `scopeAmendmentSettlePollInterval` | `2s` | the gap between long-polls; matters only when the server returns immediately |

**The 120s default is DELIBERATE and RATIFIED — do not change it to 900s.** The issue's proposal reads "waits up to the amendment poll window" (900s, the backend's `AmendmentPollWindowSeconds`, mirrored by `migrationRenumberDecisionBudget`). 120s ships instead because the agent has ALREADY burned its own ~900s wait-poll on this amendment INSIDE the invocation — this is a SETTLE window for a decision already in flight, not a fresh wait for one; because the immediately preceding campaign run (#3335) had its implement stage KILLED by an agent timeout at exactly 3600s, so up to 900s of dead wall-clock before every verify loop on a stage that already has a pending amendment would materially raise that risk against a 60-minute budget; and because the incident being fixed was an approval landing inside ONE minute.

**The 120–900s gap is a KNOWN, ACCEPTED RESIDUAL for decomposition children and fix-up passes only.** A standalone implement stage whose backend advertises `supports_amendment_park` no longer takes this path: with an amendment still pending at agent exit it PARKS (see "Amendment-pending park (#5412)" below), so a late approval resumes the stage instead of failing it. For a child, a fix-up pass, or a backend without the capability, an approval landing in that window still takes the #2601 undecided path, which handles it correctly and safely (distinct `scope_amendment_undecided` signal, withheld reinvoke, a demote reason naming the amendment id and the recovery, keyed on the failure category and qualified by the [#4127](https://github.com/kuhlman-labs/fishhawk/issues/4127) lapse rule — while the request is pending (a failed stage or failed run stays recoverable), category B (a red committed tree, the common case) is `fishhawk_decide_scope_amendment` then `fishhawk_resume_run` (an APPROVED amendment is folded automatically on resume, so `add_scope_files` names only paths the operator did not approve; `fishhawk_retry_stage` refuses every category-B stage, 422 `retry_not_applicable`, [#5403](https://github.com/kuhlman-labs/fishhawk/issues/5403)), and category C is `fishhawk_decide_scope_amendment` then `fishhawk_retry_stage`; once a stage that succeeds, is cancelled or superseded, or a run that succeeds or is cancelled, has lapsed the request and a late decide is refused 409 `amendment_lapsed`, the recovery is `fishhawk_resume_run` `add_scope_files` (category B) or `fishhawk_retry_stage` (category C)). The alternative — a 900s settle — buys that window at the cost above.

**Bounded both ways, like the #2748 park.** Each loop iteration recomputes `remaining`, returns on a non-positive remainder, derives a per-request `context.WithDeadline` at the SAME entry-computed deadline, and passes `WaitSeconds: boundedWaitSeconds(remaining, scopeAmendmentSettleWaitSeconds)` — the shared helper `boundedRenumberWaitSeconds` now delegates to, so the bound-both-ways logic has ONE definition. A backend that ignores `?wait` entirely therefore degrades to a polling loop that still terminates on time.

**Outcome classification is by CAUSE, never by reading the clock after the error:**

| outcome | when |
|---|---|
| `decided` | no `pending` row for this stage remains. An APPROVED **and** a DENIED row both end the wait — a denial IS a decision, and burning the rest of the budget on it is pure cost. |
| `timeout` | the budget expired with a row still pending, OR a fetch failed with `context.DeadlineExceeded` while the PARENT context is still healthy (our derived deadline ended it, not a broken backend). |
| `unavailable` | any other fetch error, or parent-context cancellation. |

`timeout`'s two sub-cases are pinned SEPARATELY, because a test reaching one does not exercise the other: the clock check by `TestAwaitPendingScopeAmendmentSettle_BudgetExpires_OutcomeTimeout` (the fake returns immediately, so the loop always finds `remaining <= 0` between requests), the deadline-ended-an-IN-FLIGHT-fetch classification by `TestAwaitPendingScopeAmendmentSettle_ProbeBlocksPastBudget_BoundedAndFailsOpen` on the probe side and `TestAwaitPendingScopeAmendmentSettle_LoopFetchHeldPastBudget_OutcomeTimeout` on the loop side (E68.42 review follow-up). The loop-side test asserts the hold was genuinely ended by the derived deadline before asserting the outcome, so it cannot silently degrade into a duplicate of the clock-check case.

**Every degrade is fail-open.** The stage proceeds exactly as it does today; the wait never sets `res.OK=false` and never carries a failure category. No-op (no fetch, no clock read at all) on: a nil client, an empty MCP token, a non-`implement` stage, an empty `cfg.stageID` (mirroring `undecidedScopeAmendmentsForStage`'s guard — a row whose `StageID` is also empty would otherwise match by accident), or a non-positive budget (the tuning off-switch). A probe that succeeds with no pending row for this stage returns immediately with **no log line and no policy_event**, mirroring `refreshScopeAmendments`'s nil-on-no-op posture so the ordinary stage log is untouched. Stage ownership is decided by the EXISTING `undecidedScopeAmendmentsForStage` filter, so a pending row belonging to an EARLIER stage of the same run can never make this stage wait.

**JSONL log lines** (exact field sets, pinned by `TestEmitScopeAmendmentSettle_SeamContract`):

- `scope_amendment_settle_wait_started` — `{event, run_id, stage_id, amendments, budget_seconds}`
- `scope_amendment_settle_wait_ended` — `{event, run_id, stage_id, outcome, waited_ms, amendments}`
- `scope_amendment_settle_check_failed` — `{event, run_id, stage_id, outcome, detail}` (the probe-failure path; carries the outcome so the probe classification is observable rather than reasoned about)

**Trace policy_event** — `{"check":"scope_amendment_settle_wait", "outcome", "amendments", "waited_ms"}`, mirroring the `scope_drift` / `scope_amendments_folded` shape so the record rides into BOTH bundle variants (`PackBytes` / `redactEvents`). Pinned by `TestAwaitPendingScopeAmendmentSettle_PolicyEventShape`.

**Other stated residuals.** The wait adds up to the budget to the implement stage's wall clock and therefore counts against the stage kill cap. And the settle events are recorded in the runner log and the trace bundle but are **NOT** relayed in-band by `fishhawk-mcp`'s `run_stage` message mapper, so a driving operator sees them only in the log or the trace.

## Amendment-pending park ([#5412](https://github.com/kuhlman-labs/fishhawk/issues/5412))

A standalone implement pass that ends with a mid-stage scope amendment still `pending` is PARKED at `awaiting_scope_decision` rather than gated, pushed or failed (`amendmentpark.go`).

**Eligibility** (`amendmentParkEligible`) mirrors `willOpenPR` — an implement stage that is not `--no-pr`, not a decomposition child and not a fix-up pass — and also excludes the deterministic fix-up apply path and requires the prompt response to advertise `supports_amendment_park`. `--upload-trace` must be set. The pass is park-bound when it is eligible, `detectUndecidedScopeAmendments` found a pending row, and either the agent finished (`res.OK`) or the claudecode adapter stopped it at the sanctioned wait-poll bound (`agent.ErrAmendmentWaitExpired`). On a wait-expired pass `res.OK` is false, so the res.OK-gated settle wait and fold do not run and detect makes ONE fetch: the agent's own polls already spanned the window. A wait-expired park-bound pass still runs the path-constraint evaluation the agent loop skipped (it is res.OK-gated); a violation, or a diff that could not be computed, makes it NOT park-bound.

**Order.** The committed verify-fix loop, the single-shot committed gate, the git_diff re-emit, the diff-coverage measurement, the plan counterfactuals and the push are all skipped (the diff-coverage gate's throwaway commit would otherwise sit under the park pin, and a fatal reset failure from it would be discarded by the park; the resumed attempt measures its own tree). The working tree is pinned (fail-open) at `refs/fishhawk/checkpoints/<run>/<stage>-amendment-park-<n>` through the agent-kill pin seam (`checkpointAmendmentParkKind`), before packing, so its `amendment_park_checkpoint_pinned` event rides the bundle. Both bundle variants carry the signed `amendment_park_pending: true` manifest flag and no `agent_failed`; the backend holds the stage `running`. Then the signed `/pull-request` `amendment_park` report is sent with the key the #1182 reissue refreshed at the top of the terminal-upload block. `run()` RETURNS on every report outcome, so the plan, acceptance and PR post-processing and the held-stage backstop never run on this path.

| Report outcome | Runner action | Exit |
|---|---|---|
| 200 (parked, already parked, or resumed at once) | log `stage_parked_amendment_pending` | OK, also for a wait-expired pass: the stage is parked, not failed |
| 409 `amendment_park_not_pending` (decided in the seconds between detect and the report) | category-C `failed` report naming `fishhawk_retry_stage` | failure |
| any other POSITIVE refusal (another 4xx, e.g. `amendment_park_ineligible`) | category-C `failed` report naming the park error and the undecided ids | failure |
| 409 `amendment_park_lost` (the stage already left `running`) | no report | failure |
| indeterminate (transport error, exhausted 5xx) | no report: the park may have landed behind a lost response | failure |

The category-C fallback is sent only on a positive refusal AND only when the trace 202 reported the stage `running`, so it never targets a stage that has left `running`. When no report is sent and the stage is in fact still `running`, the existing held-stage SLA watchdog and the detached reaper backstop apply.

**A wait-expired pass that does not park** (fix-up, child, `--no-pr`, nothing pending, capability absent, or a constraint violation) fails category C: `res.FailureCategory = "C"` and the bound reason (annotated with the undecided ids when rows are pending) are stamped AFTER the ADR-023 self-retry loop, so it never self-retries and is never category A. The manifest carries `agent_failed: true` and `agent_failure_category: "C"`, so the trace handler fails it C for an empty or a non-empty diff, and no park report is sent. `classifyErr` labels it `amendment_wait_expired`, and the agent-kill checkpoint pins the bounded agent's tree as kind `killed` (a parked wait-expired pass carries both pins; harmless).

**Re-invokes never park.** A verify-fix re-invoke or a base-rebase re-invoke stopped at the bound is attempted once and not retried by the infra-retry loop; the stage fails category C with nothing pushed (`verify_fix_amendment_wait_expired`, or `base_rebase_reinvoke_aborted` mapped through `pushFailureCategory`). `runVerifyFixLoop` returns the wrapped `agent.ErrAmendmentWaitExpired`, which `run()` does NOT demote to category B; the retry re-runs the agent with the amendment decision folded. No `reverify` checkpoint is armed. An unchanged tree skips the pin (`amendment_wait_expired_after_red_verify`). If a prior fix changed the committed tree, its last committed attempt remains available for inspection (#5596).

**Resume** (backend side, operator decision). Deciding every pending amendment (approve or deny) with `fishhawk_decide_scope_amendment` resumes the stage in place: it moves to `pending` and re-enters ordinary admission, so it re-queues for a local-implement slot. The agent RE-RUNS from base with the approved paths folded, then the committed gate and verify-fix run as usual. The parked tree stays on its checkpoint ref and is NOT restored.

**Residuals.** Decomposition children and fix-up passes keep today's #2601 path. The backend's fix-up eligibility check reuses `resolveFixupConcerns` unchanged: the newest stage-bound fix-up trigger with concerns, with no consumption filter, so the runner-side `!cfg.fixup` stays the primary guard. The deadline notice, the digest's parking categories and every operator surface are follow-up [#5785](https://github.com/kuhlman-labs/fishhawk/issues/5785).

Tests: `amendmentpark_test.go` (`TestRun_PendingAmendmentAtAgentExit_ParksAfterFlaggedTrace`, `_CapabilityAbsent_NoFlagNoPark`, `_ParkNotPending_ReportsFailedC`, `_ParkRefusalModes`, `TestRun_AmendmentWaitExpired_EligiblePending_Parks`, `_NotParkBound_FailsCategoryC`, `_ConstraintFailure_NotParkBound_FailsC`, `TestRun_ParkBound_DiffCoverageDeclared_SkipsGate`, `TestRun_AmendmentPark_ExpiredStartKey_ReissuesAndParks`, `TestRun_VerifyFixReinvoke_AmendmentWaitExpired_FailsC`, `TestRun_BaseRebaseReinvoke_AmendmentWaitExpired_FailsC`, the eligibility and outcome tables) and `agentkillcheckpoint_test.go` (`TestPinAgentKillCheckpoint_AmendmentParkKindUsesItsOwnLeaf`, the kind table).

## Approved-grant delivery into the verify-fix loop + unused-grant fail-loud (E64 / [#3390](https://github.com/kuhlman-labs/fishhawk/issues/3390))

**The incident (run faf4cf76).** The agent filed a mid-stage scope amendment for a file the fix genuinely needed; the operator approved it **25 seconds after filing**; `refreshScopeAmendments` (#961) folded the path into `cfg.scopeFiles` BEFORE the verify-fix loop (#651) ran — and the stage still died in that loop, category-A, with both fix iterations spent and the granted file never edited. Nothing in the log said why: no undecided signal (the row was `approved`), no denied signal, no scope-completeness shortfall (the #1151 gate runs only on the PUSH path, which a verify failure never reaches). The cause was the fix prompt itself: `verifyFixPrompt` embedded only the failing command and its output and told the agent the fix must live in "the files you are already allowed to change (the approved scope)" WITHOUT listing that scope. The fix agent is a FRESH invocation — it never saw the original prompt's scope list, let alone a grant that landed after that prompt was written — so a path the operator granted mid-stage was editable yet invisible, and the agent could not act on the grant.

**Two runner-side mechanisms, no backend/API change.**

1. **The fix prompt names the effective scope and the grants.** `verifyFixPrompt(verifyCmd, output, scope, granted, outOfScope)` (`main.go`; the fifth argument is the #3410 OUT-OF-SCOPE PATHS list) renders, after the Output block, an `Effective scope — the ONLY files you may edit:` list of `- <path> (<operation>)` in `cfg.scopeFiles` order (omitted when the scope is empty, i.e. the `git add -A` fallback), then — when `cfg.approvedAmendments` is non-empty — a `GRANTED MID-STAGE — approved scope amendment(s) now IN FORCE:` block with one `- amendment <id> granted <path> (<op>)[, …]` line per approved row, `  Operator decision reason: <decision_reason>` only when the operator left one, and a fixed instruction that the paths were added by an operator decision AFTER the original prompt, are in force for this fix, must be edited rather than worked around, and must not be treated as pending or denied. The closing paragraph now points at the list above. The #3408 bound and the elided-byte return are unchanged. **The agent-authored amendment `reason` is deliberately NOT rendered** — the operator's `decision_reason` is trusted operator text (the same standing as an approval condition), whereas re-injecting agent prose into a later invocation would be an untrusted-intake channel; `TestVerifyFixPrompt_RendersGrantedMidStage` pins that it never appears.
   - `cfg.approvedAmendments []upload.ScopeAmendment` (`flags.go`, runtime-set) is the record that makes this possible: `refreshScopeAmendments` now stores EVERY approved row it read — including rows whose paths were already in scope (a `retry_stage` after a late approval), so the grant still renders as in force — BEFORE its `len(added)==0` early return. The fold semantics, the `added` set, the `scope_amendments_folded` event and the nil-on-no-op return are untouched; the no-op guards (nil client / empty token / empty scope) and the fetch-error path leave the field nil. Since #3434 `runVerifyFixLoop` receives `*config`, so the mid-loop re-fold RE-POPULATES this field and the fix prompt of iteration N+1 names a grant that landed during iteration N.
2. **An unused grant is LOUD.** Immediately after the two committed-tree verify gates (#651 loop, #802 single-shot) and before the diff-coverage block, an implement stage with `len(cfg.approvedAmendments) > 0` calls `detectUnusedScopeAmendmentGrants` (`scopeamendgrant.go`): it reads `gitops.DirtyPaths` (`git status --porcelain -uall`) of the working tree and, for every path of an approved row belonging to THIS stage (`StageID == cfg.stageID`) that the verified commit did not carry — absent from the dirty set (disposition `not_modified`), or, when `stagedKnown`, dirty but absent from the index-column staged set `gitops.StagedPaths` (disposition `not_staged`, #3434 — see that section) — writes one `scope_amendment_grant_unused` JSONL line and returns one `policy_event`. Then, ONLY when the stage is already failing (`!res.OK`), `annotateUnusedAmendmentFailure` appends to `res.FailureReason` a blank line, one line per grant EXACTLY

   ```
   amendment <id> granted <path> (<op>); file not modified
   ```

   for a `not_modified` grant, or

   ```
   amendment <id> granted <path> (<op>); file modified but not staged into the verified commit
   ```

   for a `not_staged` one (the parenthetical omitted when the operation is empty), and a disposition-specific closing sentence: for `not_modified`, that the grant was approved and in force but the granted file was never edited, so the verify failure is very likely the one the amendment was requested to fix; for `not_staged`, that the file WAS edited but the edit was not in the scope-only tree the gate committed. Both name `fishhawk_retry_stage` as the recovery (the amendment persists on the stage and folds into the retried scope BEFORE the first commit, whose fix prompt names it as granted). Reason-preserving: the captured verify output stays the prefix.

**Placement is load-bearing.** At that point the working tree still carries the agent's edits — the fix loop's `git reset --soft HEAD~1` keeps the working tree and index — while the #943 drift cleanup / `working_tree_restored` that would erase the evidence runs later. On the SUCCESS path the pre-push scope-completeness gate (#1151, `MissingScopeFiles` over the folded `gateScopeFiles`) is what fails an unused grant category-B; this block adds the amendment-id attribution that gate cannot name, and covers the FAILURE path the #1151 gate structurally never reaches (run faf4cf76 died in verify before it). If a future reorder moved the restore earlier, `TestRun_ApprovedScopeAmendment_GrantUsed_NoUnusedSignal` goes red (its granted file would read as untouched).

**Path skip rules** mirror `gitops.MissingScopeFiles`: an empty path, a trailing-slash directory prefix (#824), and a non-repo-relative path (`/` prefix or `..`, #1155) are skipped because none can be required to match a per-file dirty entry without a guaranteed false-trip. An empty `cfg.stageID` returns nothing (mirroring `undecidedScopeAmendmentsForStage`).

**JSONL log lines** (exact field sets, pinned by `TestEmitScopeAmendmentGrantUnused_SeamContract`):

- `scope_amendment_grant_unused` — `{event, run_id, stage_id, grants:[{amendment_id, path, operation, disposition}]}` (`disposition` ∈ `not_modified` | `not_staged`, #3434)
- `scope_amendment_grant_check_failed` — `{event, run_id, stage_id, detail}` (the `git status` failure path; also the `StagedPaths` failure, whose `detail` starts `staged set unavailable; reporting not_modified grants only:` and degrades to `stagedKnown=false` rather than returning nothing)

**Trace policy_event** — `{"check":"scope_amendment_grant_unused", "grants":[{amendment_id, path, operation, disposition}]}`, mirroring the `scope_drift` / `scope_amendments_folded` / `scope_amendment_settle_wait` shape so it rides into BOTH bundle variants (`PackBytes` / `redactEvents`). The backend relay renders an unknown policy_event by name; **the grant rows are an OPAQUE PASS-THROUGH — no backend or frontend consumer parses them** (verified by grep at #3434: the only readers are this package's tests), so adding `disposition` is not a wire-contract change.

**Every degrade is fail-open, and the check never flips the verdict.** It NEVER sets `res.OK`, `res.FailureCategory` or `invokeErr`; a `git status` failure logs `scope_amendment_grant_check_failed` and returns nothing; no approved row for this stage (rows for another stage of the same run, an empty stage id) is a silent no-op with no git call. The event is emitted on BOTH the passing and failing paths (it is evidence); only the reason annotation is failure-only (three run()-level pins: `FixPromptCarriesGrant_UnusedGrantFailsLoud` — failing + unused; `GrantUsed_NoUnusedSignal` — passing + used; `OnePathUsedOneUnused_EventOnPassingPath` — passing + unused, #3433).

**What it does NOT do (stated residuals).**

- `cfg.approvedAmendments` is populated only by the res.OK-gated fold, so a stage whose AGENT failed (res.OK=false before the fold) gets no check — that failure has its own cause; the issue's case (agent OK, verify-fix exhausted) is covered.
- A granted path a PRE-EXISTING operator edit had already dirtied counts as USED — a false negative only, never a false failure; the isolated run worktree (#1137) makes it vanishingly rare.
- Both fix mechanisms address the FRESH fix agent. Whether the MAIN invocation, having itself observed the approval inside its wait-poll, actually edits the granted file is agent behaviour pinned only by prompt text (`backend/internal/prompt`); the unused-grant line makes that half diagnosable in one line but does not change it.
- The `scope_amendment_grant_unused` line is recorded in the runner log and the trace bundle but is NOT relayed in-band by `fishhawk-mcp`'s `run_stage` message mapper (the same residual as the #3320 settle events).

Tests: `scopeamendgrant_test.go` — `TestVerifyFixPrompt_RendersEffectiveScope`, `TestVerifyFixPrompt_RendersGrantedMidStage`, the `TestUnusedScopeAmendmentGrants` table (including the #3434 disposition rows), `TestAnnotateUnusedAmendmentFailure_ExactLine`, `TestAnnotateUnusedAmendmentFailure_NotStagedLine`, `TestUnusedGrantStagedKnown`, `TestDetectUnusedScopeAmendmentGrants_GitErrorFailsOpen`, `TestDetectUnusedScopeAmendmentGrants_StagedPathsErrorFailsOpen`, `TestDetectUnusedScopeAmendmentGrants_ModifiedButUnstaged_NotStagedDisposition`, `TestDetectUnusedScopeAmendmentGrants_OtherStageOnly_NoOp`, `TestEmitScopeAmendmentGrantUnused_SeamContract`, and the end-to-end pair over the #2601 harness: `TestRun_ApprovedScopeAmendment_FixPromptCarriesGrant_UnusedGrantFailsLoud` (the done-means test) and its discriminating twin `TestRun_ApprovedScopeAmendment_GrantUsed_NoUnusedSignal`, plus the no-grant control `TestRun_NoAmendment_FixPromptScopeOnly`.

## OUT-OF-SCOPE PATHS + the always-on amendment recipe in the verify-fix prompt ([#3410](https://github.com/kuhlman-labs/fishhawk/issues/3410))

**The incident (run 49f642b8).** The verify gate failed with `emitted audit categories not registered in KnownCategories (add them to backend/internal/audit/categories.go)` — a file outside the effective scope. The fix agent is a FRESH invocation that never saw the implement prompt's `### Mid-stage scope amendments` block (the same #3390 class as the invisible grant), so nothing told it the escape hatch existed and it spent its iterations on in-scope workarounds. The plan-gate half (the backend's prose-triggered audit-category rule, `backend/internal/server/audit_category_sweep.go`) catches the omission BEFORE implement; this is the fix-loop half for the residual — a category the plan never named.

**Two additions to the fix prompt** (`verifyfixscope.go`, wired in `runVerifyFixLoop` at the fix-prompt construction site):

1. **OUT-OF-SCOPE PATHS detector.** `outOfScopePathsInVerifyOutput(output, cfg.scopeFiles, fileExistsUnder(repoDir))` is pure with the exists predicate injected: every path token in the verify output (`verifyFixPathTokenRE` — must contain a `/` and end in an extension; trailing `:` `,` `)` trimmed) that is relative, carries no `..` segment, is NOT in the slash-normalized scope set and names a REGULAR file under `repoDir` — deduped, sorted, capped at `verifyFixMaxOutOfScopePaths = 10`. An EMPTY scope (the `git add -A` fallback, whole tree editable) returns nil outright — nothing can be out of scope there, so neither the block nor the log line below is produced (and `verifyFixPrompt` independently gates the block on a non-empty scope, so a non-empty list handed to it with an empty scope is ignored rather than rendered as a restriction on an editable tree). The regex anchors each token at a non-word, non-`/`, non-`.` left boundary, so `/abs/path.go` and `../foo/bar.go` are rejected as WHOLE tokens (never a laundered relative suffix), and `a/../b/c.go` is dropped on the raw token before `path.Clean`. **Precision over recall, deliberately:** `go test` / `golangci-lint` print MODULE-relative paths (`scripts/test` cds into each module), which do not resolve from the repo root and are therefore NOT reported — the hint fires on explicitly repo-relative paths such as the completeness test's message; a widened matcher would spam every fix prompt. When non-empty, `verifyFixPrompt` renders the `OUT-OF-SCOPE PATHS named by the verify output (NOT editable in this fix):` block (one `- <path>` per line + the instruction: if the failure can only be fixed there, do NOT retry an in-scope workaround and do NOT edit it — file an amendment and edit only after approval), and the runner log carries one `{"event":"verify_fix_out_of_scope_named","run_id","stage_id","iteration","paths":"a,b"}` line (log only: no bundle event, no in-band relay — the same residual as the #3320/#3390/#3434 lines).
2. **Always-on amendment recipe.** In the effective-scope form (`len(scope) > 0`) `verifyFixPrompt` ALWAYS appends `renderFixScopeAmendmentRecipe()` — the `Mid-stage scope amendment` block: `POST $FISHHAWK_BACKEND_URL/v0/runs/<run_id>/scope-amendments` with `Authorization: Bearer $FISHHAWK_API_TOKEN`, the `GET …/scope-amendments?wait=30` poll (~15 min), the approved / denied / expiry branches, and the 2-per-stage budget SHARED with any request the implement pass filed. `fixInv` inherits `baseInv.Env`, so both env vars are present. It is a HAND-MAINTAINED compact copy of `backend/internal/prompt/prompt.go::writeScopeAmendments` (the runner cannot import the backend); the endpoint path, the `?wait=30` poll and the env names are asserted as literals on both sides' tests to bound drift. The closing paragraph gains "… or, when the fix genuinely needs a file outside that list, file a scope amendment as described above rather than retrying". The empty-scope `git add -A` fallback renders neither block. Both blocks are fixed-size (~1.5 KiB), so the #3408 bound is untouched.

**Delivery of an approval** to the next iteration is the #3434 mid-loop re-fold (below): the fix agent files, the operator approves during the invocation, `refoldScopeAmendmentsMidLoop` folds the path before the next `StageScoped`, and iteration N+1's prompt lists it under GRANTED MID-STAGE.

Tests: `scopeamendgrant_test.go` — `TestOutOfScopePathsInVerifyOutput` (the detector table: the verbatim #3400 excerpt, in-scope / non-existent / module-relative / basename / absolute / parent-relative / mid-token `..` drops, dedup, trim, the cap), `TestFileExistsUnder`, `TestVerifyFixPrompt_RendersOutOfScopeAndRecipe` (marker + paths + recipe; recipe without paths; neither on an empty scope; section order), `TestRun_VerifyFixLoop_OutOfScopePathNamed_FixPromptCarriesIt` (the cross-boundary e2e through `run()`: an out-of-scope `mod/registry.go` named by the verify command lands in the iteration-1 fix prompt and the log line; the in-scope-only control renders no marker and no log line but STILL the recipe), and `TestRun_NoAmendment_FixPromptScopeOnly` now also asserts the recipe's POST endpoint (the always-on half).

## Mid-loop scope-amendment RE-FOLD in the verify-fix loop (E64 / [#3434](https://github.com/kuhlman-labs/fishhawk/issues/3434))

**The incident (run 49f642b8, stage 04e9f7c1, amendment 8ab9767e for `backend/internal/audit/categories.go`).** The #3390 prompt block worked: the operator approved the amendment WHILE the verify-fix loop's fix agent was running, the fix agent read the grant, edited the granted file AND `git add`ed it. The next iteration's re-commit excluded it anyway and the identical verify failure repeated until the budget ran out — category-A, with the granted file left ` M` (modified, unstaged) in the post-mortem. Two coupled causes, both in `runVerifyFixLoop`: it took `cfg` BY VALUE and snapshotted `scopePaths(cfg.scopeFiles)` + `verifyScopePackages` ONCE before the loop, so the pre-loop fold (#961) was the LAST fold the loop could ever see; and `StageScoped` begins with `git reset -q` (mixed), which unstaged the agent's own `git add` before staging the stale scope set. The grant was delivered to the agent (#3390) but never to the COMMIT.

**Three coupled changes.**

1. **Mid-loop RE-FOLD** (`scopeamendrefold.go::refoldScopeAmendmentsMidLoop`). After every SUCCESSFUL fix re-invocation (`fixErr == nil`, after the token/event fold) and BEFORE the next iteration's `StageScoped`, the loop reuses the existing settle-wait (#3320, `awaitPendingScopeAmendmentSettle` — an in-flight decision the fix agent's own wait-poll may not have outlived) → fold (#961, `refreshScopeAmendments` — the SINGLE writer of `cfg.scopeFiles`; there is no parallel fold) pair, then, if the fold GREW the scope, re-resolves the scope path set and the scoped-verify package set (#3315, re-logging `verify_scope_resolved` when the package set changed) and logs ONE `verify_fix_scope_refolded` line `{event, run_id, stage_id, iteration, added}`. The fold's events — the `scope_amendments_folded` policy_event among them, one PER FOLD — ride on `res.Events`; settle-wait evidence is kept even when nothing new folded. It does NOT run on the infra-absorb / auto-format `iter--; continue` paths (no agent ran, nothing new can have been filed) nor on the exhaustion break. Guards (nil client / empty token / empty scope) are refreshScopeAmendments's own, so the refold is a no-op with no fetch and no log line there; every degrade is fail-open and it never touches `res.OK`.
   - **`runVerifyFixLoop(ctx, cfg *config, client, mcpToken, …)`** — the pointer write-back is what keeps the #960 invariant (verified tree == pushed tree): every post-loop consumer in `run()` (`CommitAndPush.ScopeFiles`, `gateScopeFiles`/`MissingScopeFiles`, `reemitScopedGitDiff`, the unused-grant check) reads the SAME folded `cfg.scopeFiles`. Had the loop folded internally while the outer `cfg` kept the pre-loop scope, `CommitAndPush` would commit a NARROWER tree than the one verified and `gitops.VerifyCommit` would fail closed (`ErrPushedTreeNotVerified`, category-B). Every deref inside the loop reads through the pointer (`commitVerifyWIP(ctx, *cfg, …)`, `verifyFixPrompt(cfg.verifyCmd, out, cfg.scopeFiles, cfg.approvedAmendments, outOfScope)`, `eligibleAutoformatFiles(repoDir, cfg.scopeFiles)`), so iteration N+1's fix prompt also names a grant that landed during iteration N.
2. **Disposition refinement on the unused-grant check** (`scopeamendgrant.go`, `gitops.StagedPaths` in `runner/internal/gitops/commit.go`). `StagedPaths` is the index-column twin of `DirtyPaths`: the `porcelainPath` of every `git status --porcelain -uall` line whose column X ∉ {` `, `?`, `!`} (M/A/D/R/C/T — content staged in the index; a partially-staged `MM` counts as staged, a rename yields the destination). `unusedScopeAmendmentGrants(approved, stageID, dirty, staged, stagedKnown)` reports a granted path absent from the dirty set as `not_modified` (today's meaning, byte-identical line) and, ONLY when `stagedKnown`, a path present in the dirty set but absent from the staged set as `not_staged` — the incident's ` M` shape: modified in the working tree yet excluded from the verified commit's index. With `stagedKnown=false` a dirty grant counts as used, exactly as before. The JSONL row, the policy_event row and the failure-reason line carry the disposition (exact lines in the #3390 section above). **The `stagedKnown` rule** (`unusedGrantStagedKnown(appliedFixup, verifyCmd)` = `!appliedFixup && verifyCmd != ""`): true exactly when a committed-tree gate — the fix loop or the #802 single-shot — ran `StageScoped` last, because both cut a scope-only throwaway commit and undo it with `git reset --soft`, which leaves the index intact (git-reset(1): --soft "does not touch the index file or the working tree at all"), so the index IS the verified commit's staged set. On the `verifyCmd==""` path no gate ran (agent-left index) and on the `appliedFixup` path the deterministic apply's gate ran BEFORE the amendment fold, so its staged set was cut from the pre-fold scope; both withhold the refinement. A `StagedPaths` error logs `scope_amendment_grant_check_failed` and degrades to `stagedKnown=false` (the `not_modified` rows are still reported; a `not_staged` row is never invented from an unreadable index).
3. **Backend union** (`backend/internal/bundle/bundle.go::ExtractScopeAmendmentsFolded`). It returned the FIRST `scope_amendments_folded` event's `added`; it now returns the UNION of EVERY such event in bundle order, deduped by path (first occurrence wins), so a mid-loop fold's path is subtracted from the review-surface `scope_drift` exactly like a pre-loop fold's (#1317). The producer→consumer proof is `TestExtractScopeAmendmentsFolded_UnionsRealRunnerBundle`, which decodes the REAL bundle the runner e2e `TestRun_ScopeAmendmentsApprovedAcrossTwoFixIterations_BothFolded` emitted (two fold events across two iterations, captured via `FISHHAWK_REFOLD_FIXTURE_OUT`) and asserts both folded paths leave the drift.

**Stated residuals.**

- An amendment the fix agent files that the operator never decides within the 120 s settle budget (`scopeAmendmentSettleBudget`) is NOT re-detected as #2601-undecided at the iteration boundary — the next iteration verifies without the path and the loop exhausts normally (the #2601 detection runs once, pre-loop). Worst-case verify-fix wall clock grows by up to 120 s × `max_iterations` ONLY when a fix agent leaves a row pending; the ordinary no-pending path pays one list GET per iteration.
- The #1035 in-band `scope_amendment_pending` watcher is stopped before the loop, so the runner log can miss a fix agent's request. Watch for `amendment_pending` on `fishhawk_await_stage`, `fishhawk_await_children`, `fishhawk_await_audit` or `fishhawk_await_review`. Audit and review also check visible workspace runs after the awaited run and campaign. Coverage is bounded by access, page size and read time. Decide promptly on the filing run with `fishhawk_decide_scope_amendment` and re-arm at the same cursor or stage.
- The `not_staged` disposition is withheld on the `verifyCmd==""` and `appliedFixup` paths (above), and — once the refold lands — is NOT reachable end to end through the fix loop itself (every approved row's path is folded before the re-commit); it remains the diagnostic for a future regression of the fold and is proven at the unit level on a real repo.
- `verify_fix_scope_refolded` is recorded in the runner log only (the fold record itself rides the bundle as `scope_amendments_folded`); like the #3320/#3390 lines it is not relayed in-band by `fishhawk-mcp`'s `run_stage` mapper.

Tests: `scopeamendrefold_test.go` — `TestRun_ScopeAmendmentApprovedMidFixLoop_FoldedIntoRecommit` (the done-means e2e: approval lands during the fix invocation → `verify_fix_reinvoke` → `verify_fix_scope_refolded` (iteration 1, `added [mod/other.go]`) → iteration-2 verify → `exitOK`, the pushed `ScopeFiles` carry the folded path, the bundle carries the fold policy_event, no unused-grant signal), `TestRun_ScopeAmendmentsApprovedAcrossTwoFixIterations_BothFolded` (two folds across two iterations; the backend fixture producer), `TestRefoldScopeAmendmentsMidLoop_NoOpGuards` (nil client / empty token / empty scope → `(false, nil)`, empty log, zero fetches; fetch error → `scope_amendment_refresh_failed`, scope unchanged; no-growth fold → no refold line; growth → one line + the fold event). `gitops`: `TestStagedPaths_IndexColumnOnly`. `bundle`: `TestExtractScopeAmendmentsFolded_UnionsEveryFoldEvent`, `TestExtractScopeAmendmentsFolded_UnionsRealRunnerBundle`. The 24 pre-existing by-value `runVerifyFixLoop` tests pass `&cfg, nil, ""` and are unchanged in assertion.

## Fix-up reporting-obligation reports (#2737)

On a fix-up pass the self-report sidecar (`#1210`) may carry an `obligations`
array: one entry per routed REPORTING obligation the fix-up prompt named by id.
`loadFixupSelfReport` now returns a validated `fixupSelfReportResult` (claimed
verify status + surviving obligation reports) instead of a bare string.

The whole-sidecar rules are unchanged and dominate: malformed JSON or a
`run_id`/`stage_id` mismatch discards the ENTIRE sidecar including its
obligation reports, so a foreign run's `met` can never satisfy this stage's
obligations. An unrecognized `verify_status` is the one non-fatal case — it
zeroes the claim exactly as before (`fixup_selfreport_status_ignored`) while the
obligation reports are still parsed, because the two signals are independent.

Within a valid sidecar, `validateFixupObligationReports` drops an entry — with a
`fixup_obligation_report_dropped` log naming the id and the reason — when its id
is not exactly the `ob-N` shape `validFixupObligationID` accepts
(`invalid_id`), its status is not exactly `met` or `declined`
(`unknown_status`), it is `met` with an empty/whitespace `record`
(`met_without_record`), or it is `declined` with an empty/whitespace `reason`
(`declined_without_reason`). Dropping is the SAFE direction: a dropped `met`
leaves the obligation undelivered and the backend's advisory signal fires.

**The agent's free text never leaves the runner.** The fix-up agent executes
arbitrary repository commands, so it controls every byte of a `record`/`reason`.
An earlier shape of this change flattened that text's structure and shipped it
over the trace bundle into the reviewer's prompt, quarantined. That was the
wrong control: flattening and quarantining bound what the text can *impersonate*,
not what it can *carry*, so the field remained an arbitrary channel for
repository content — a secret, a private file — from the agent to the reviewer
*without ever appearing in the committed diff*. So the text is required (a `met`
must carry a record, a `declined` must carry a reason — that is what makes the
self-report an honest one) and then **discarded**: what a surviving entry carries
is `{id, status}` and nothing else.

The id is the one agent-authored value that must still cross, because the
backend's join has nothing else to key on. It is therefore constrained to a
closed, non-content-bearing shape — `validFixupObligationID`: `ob-` followed by a
positive decimal integer with no leading zero and at most four digits — rather
than merely checked non-empty, since an unconstrained id string would reinstate
exactly the channel the text fields were removed to close. An out-of-shape id can
match no declared obligation anyway, so dropping it costs nothing.

The drop log does not echo agent-authored strings either: an out-of-shape id or
status logs `<invalid>`. Pinned by
`TestLoadFixupSelfReport_ObligationTextNeverLeavesTheRunner` (adversarial, driven
end to end through `composeGateEvidence`),
`TestLoadFixupSelfReport_InvalidObligationIDDropped`, and
`TestValidFixupObligationID` (per-case table).

Survivors ride a `fixup_reporting_obligations` event that `composeGateEvidence`
folds into `gate_evidence.fixup_reporting_obligations`. The json tags MUST stay
identical to `backend/internal/bundle`'s `FixupReportingObligationEvidence` — a
one-sided edit silently DISABLES the signal, so both sides are pinned against
one shared literal JSON fixture. EVIDENCE ONLY: this block never touches
`res.OK`, `res.FailureCategory`, or the budget. Long-form contract:
`backend/internal/fixupobligation/README.md`.

## Fix-up commit-message claims cross-check ([#4337](https://github.com/kuhlman-labs/fishhawk/issues/4337))

The #4337 fix-up commit message said routed items were done and counterfactual-checked while the commit carried none of their work. `emitFixupCommitClaims`, called from the fix-up evidence block beside the self-report siblings, PEEKS the fix-up commit-message sidecar — never deletes it; the commit-time loader still consumes it — through the same `readSidecarBounded` + `parseCommitMessageSidecar` pair the #3400 approval-responses peek uses, so the checked text is exactly what the commit would carry. `checkFixupCommitClaims` splits the body into blank-line paragraphs, STOPS at the `Approval conditions:` heading (the #3400 channel), and treats a paragraph whose first line leads with `Item N` / `Finding X` / `Concern X` (optionally bulleted) as a claim with that normalized marker. Its evidence tokens are file references (a fixed extension list; a leading `./`, a trailing `:<line>` and punctuation fall away) and, only when the LAST `git_diff` event's patch is non-empty and untruncated, `Test`/`Fuzz`/`Benchmark`/`Example` names. A file ref is backed when a changed path (a rename's old path included) equals it or ends in `/<ref>`; a test name when the patch contains it. A paragraph with at least one decidable token and none backed is UNBACKED.

Unbacked claims ride a `fixup_commit_claims_unbacked` event `{claims:[{marker, file_refs, test_names}], truncated}` that `composeGateEvidence` folds (last-write-wins) into `gate_evidence.fixup_commit_claims_unbacked`; the backend renders it to the implement reviewer. Bounds: at most 16 claims (then `truncated`), 8 tokens per kind per claim; every token is re-matched in full against `[A-Za-z0-9_./-]` (at most 256 bytes) and dropped if the default redaction patterns match it, so no free agent text crosses. A precondition miss logs `fixup_commit_claims_unchecked {reason}` (`sidecar_absent`, `sidecar_unreadable`, `sidecar_empty`, `no_git_diff`, `git_diff_undecodable`) and emits nothing. EVIDENCE ONLY: never touches `res.OK`, `res.FailureCategory`, or the budget.

Residuals, stated plainly: the check is a heuristic. A paragraph naming only identifiers is undecidable and silent — the incident's own `Item 4` (the issue's routed item 5) is one; a claim paragraph that names only untouched CONTEXT files is a false positive, which is why the render tells the reviewer to verify first; and a paragraph holding several items is judged as a unit under its first marker. On the incident's real message (`testdata/fixupclaims/incident-4337-commitmsg.txt`, whose header states the item mapping) it flags exactly `Item 3` (`injection_test.go`). Pinned by `fixupclaims_test.go` (`TestFixupCommitClaims_Incident4337`, `TestRun_Fixup_CommitClaimsReachGateEvidence`) and, against the shared golden `testdata/wire/fixup_commit_claims.json`, `TestFixupCommitClaims_MarshalsSharedGolden`.

## Bounded reads of agent-authored sidecars (E64.12 / [#3106](https://github.com/kuhlman-labs/fishhawk/issues/3106))

Every sidecar in the family is written by an untrusted coding agent, so its size
is agent-controlled input. `readSidecarBounded` (`sidecarread.go`) is the one
shared reader they now all go through: an `io.LimitReader` over an `os.Open`,
capped at `maxSidecarBytes` (**1 MiB**), returning a distinct `errSidecarTooLarge`
sentinel when the file exceeds the ceiling. It returns the `os.Open`/read error
UNWRAPPED so every caller's `os.ErrNotExist` / `os.IsNotExist` ladder,
`loadCounterfactualReport`'s dangling-symlink `os.Lstat` re-check, and the
keyed-first-legacy-fallback ordering all keep working; over the ceiling it
returns NIL bytes, never the truncated prefix, so no caller can partially decode.

**The security property lives ENTIRELY in the ceiling, not in the per-loader
branches.** Every one of these loaders ALREADY fails closed on a non-`ErrNotExist`
read error today — silently returning its zero value or taking a
present-but-unreadable branch — and `errSidecarTooLarge` is such an error, so all
seven sites would fail closed even with no oversize branch written at all. What
each per-loader branch adds is (1) DIAGNOSIS — a named `*_oversize` event so an
operator can tell an oversize sidecar from a malformed one — and (2) at the
loaders that return on the read-error path BEFORE their deferred delete-after-read
is installed (`loadFixupSelfReport`, `loadScopeExemptions`,
`loadFixupCommitMessage`, `loadImplementCommitMessage`, `loadAgentAuthoredPR`),
the removal the early return would otherwise skip — plus
`captureAcceptanceVerdict`, which has no delete-after-read at all, so its
oversize removal is the ONLY removal it performs. Deleting a branch therefore
costs the named event everywhere, and additionally the on-disk cleanup at those
six; it never re-opens the fail-closed hole.

The seven governed loaders and their events: `loadCounterfactualReport`
(`counterfactual_report_oversize`), `loadFixupSelfReport`
(`fixup_selfreport_oversize`), `loadScopeExemptions`
(`scope_justification_oversize`), `loadFixupCommitMessage`
(`fixup_commitmsg_oversize`), `loadImplementCommitMessage`
(`implement_commitmsg_oversize`), `loadAgentAuthoredPR` (keyed AND legacy paths,
`pr_description_oversize`), and `captureAcceptanceVerdict` (keyed AND legacy
paths, `acceptance_verdict_oversize`). All SEVEN REMOVE the oversize file
(`loadAgentAuthoredPR` reuses `prBodyReasonHandoffUnreadable` — an oversize
handoff is a present-but-unusable one, so no sixth wire reason is added; the
distinct log event carries the discrimination). An EIGHTH reader,
`captureAcceptanceTranscript` (`acceptance_transcript_oversize` /
`acceptance_transcript_unremovable`, E72.5 / #3329), adopts the same bounded
read and checked-removal shape but is deliberately NOT in the governed set
above: it is best-effort evidence, so its oversize branch drops the transcript
with a named event and never fails the stage — see "Acceptance transcript
sidecar" under the acceptance executor section.

Every removal is CHECKED (the #3106 fix-up): the `os.Remove` result is captured
and a failed removal gets its own named event BESIDE the `*_oversize` one, never
instead of it — `counterfactual_report_unremovable`,
`fixup_selfreport_unremovable`, `scope_justification_unremovable`,
`fixup_commitmsg_unremovable`, `implement_commitmsg_unremovable`,
`pr_description_unremovable`, and `acceptance_verdict_unremovable` (E64.36 /
[#3142](https://github.com/kuhlman-labs/fishhawk/issues/3142), naming the keyed
or legacy path that failed). A readable-but-unremovable file would otherwise
survive silently and be re-read by a later pass; an over-ceiling path and an
unremovable path are two distinct facts an operator needs both of.

`captureAcceptanceVerdict`'s removal does NOT displace
`sweepStaleAcceptanceVerdict`'s ownership: that sweep runs PRE-invoke and its
unlink-failure verdict already failed the stage category-C before the agent
spawned, so a post-invoke removal here cannot mask a sweep failure — and clearing
the oversize LEGACY verdict is the same fixed-path clearing the sweep already
performs, so it introduces no new concurrent-run hazard. The oversize verdict
still returns a wrapped non-`nil` error that is NOT
`errAcceptanceVerdictMissing` (the verdict is present-but-oversize, not missing),
so the stage fails closed exactly as for any other verdict read error.

**Severity, honestly:** this is defense-in-depth on an already-documented
fail-closed boundary, NOT a live vulnerability. The writer is the coding agent
already executing in the same sandbox, and every path is run/stage-keyed. The
ceiling bounds what an agent can materialize into runner memory before any cap or
validation applies; the diagnostic events make a dropped honest sidecar (the
too-low-ceiling failure mode) visible rather than silent. `maxSidecarBytes` is a
plain `const`, never a test-injectable var, so the tests exercise the SHIPPED
value; `TestSidecarCeilingValue` pins the number.

## Replayable scenario corpus — persist, guard, drop reporter (E72.4 / [#3328](https://github.com/kuhlman-labs/fishhawk/issues/3328))

`acceptancepersist.go` is slice C of the corpus: the wiring that turns a passing acceptance pass into committed scenarios and makes an approved retirement impossible to lose silently. `acceptancecorpus.go` (loader/sampler/renderer) and `runner/internal/scenario` (YAML shape, wire types) are its inputs.

| Piece | Contract | Pinned by |
|---|---|---|
| `retirementDropReporter` | Armed in `run()` from the PARSED wire response — `fetchPromptToFile` captures `stageType` + the replay inputs the instant `FetchPrompt` succeeds and returns them alongside every prompt-file I/O error (temp create/chmod/write/close), and `run()` arms BEFORE its `fetchErr` check (#3396) — so the guarantee starts when the WIRE delivered the retirements, not when the prompt file exists: a prompt-file I/O failure ships reason `fetch_prompt_failed`; a network failure returns everything zero and arms nothing (nothing delivered, nothing to report). Thereafter every return — the version-skew/agent-version checks, the lineage block, the target gate, `provisionAcceptanceTree` and onward — is covered by the one `defer`. `note(reason)` records the exit path (last note wins; the guard, the verdict branches and the persist outcomes never follow one another on one exit). Disarmed ONLY by a successful `acceptance_scenarios_pushed` report (`pushed_and_reported`) or an already-ledgered served set (`already_ledgered`). `report` ships `acceptance_scenario_retirement_dropped` on a fresh 30s context detached from the run context; a nil client/key logs `_drop_unreported`. | `TestRetirementDropReporter`, `TestReportRetirementDrop_{PromptFileIOFails (real TMPDIR fault, REAL `upload.Client` → httptest backend, serialized `reason` asserted),NetworkFailureReportsNothing,TargetGateFailsPreSpawn,ProvisionFails,GuardCategoryB,VerdictInvalid,NoRunBranch,PersistRefused,PushFailure,PushReportFails,NotShippedAfterPush}` |
| `scenarioRemovalGuard` | Pre-spawn, in the provisioned tree. `git diff --name-status --no-renames -z <merge-base>..HEAD -- acceptance/scenarios/`; merge base tried against `refs/remotes/origin/<base>`, `refs/heads/<base>`, `<base>` (`resolveImplementBaseRef`). Any status other than `A` (D, M, and T — a scenario replaced by a symlink; an unknown status fails closed the same way) of a scenario whose path-derived id (inverse of `scenario.PathFor`) is in neither `retired.yaml@HEAD` nor the served set → category-B `acceptance_scenario_removed_without_retirement`; a ledger entry new at HEAD not in the served set → category-B `acceptance_scenario_retirement_unledgered`; unresolvable merge base / no tree → `acceptance_scenario_guard_unresolved`, proceed. `--no-renames` is load-bearing: rename detection turned a delete + similar add into `R070` and hid the deletion. | `TestScenarioRemovalGuard` (one case per branch, including the `T` symlink replacement with and without a served retirement), `TestReportRetirementDrop_GuardCategoryB` |
| `persistAcceptanceScenarios` | Never errors; returns `{outcome, reason, headSHA, baseSHA, scenarioIDs, retirementsLedgered, pushAttempted}` (`pushAttempted` set ONLY on the `PushCommittedBranch` error branch, #5307). Order: no tree → `persist_skipped no_acceptance_tree`; no run branch → `no_run_branch`; ANY dirty path in the tree BEFORE the first write — inside `acceptance/scenarios/**` or outside it — → `persist_refused dirty_before_write` (the acceptance agent's WorkingDir is hygiene, not a filesystem boundary — ADR-050 — so a planted scenario file or a hand-edited `retired.yaml` is refused before `LoadRetired` can read it, and every refusal leaves `retirementsLedgered` false so the drop reporter stays armed); a COMMITTED symlink at `acceptance/` or `acceptance/scenarios/` (clean tree, so the dirty check cannot see it) → `persist_refused symlinked_corpus_path: … "<component>"` via `scenario.RefuseSymlinks(treeDir, CorpusDir)` BEFORE the first write (#3396; `treeDir` itself is deliberately unchecked — a symlinked temp root is legitimate), while a symlink BELOW the corpus dir (`issue-<N>/`, a leaf, `retired.yaml`) is refused inside `scenario.Write` / `WriteRetired` and surfaces as `persist_failed scenario_write:` / `retired_ledger_write:` carrying the component name; passed verdict + issue number → `scenario.Compose` then, per scenario, `scenario.Existing(corpusDir, id)` + `scenario.Amend(prev, next)` before `Write` from the VALIDATED, REDACTED verdict bytes (a re-record AMENDS the prior file rather than replacing it, keeping the richer prior `steps` and disclosing it via `steps_carried_from` — #3412; `acceptance_scenario_amended {scenario_id, prior_run_id, prior_head_sha, steps_kept}` per amend, `acceptance_scenario_amend_skipped {scenario_id, detail}` when the prior file is undecodable and is replaced as before; issue 0 → `acceptance_scenario_record_skipped`, never the PR number); served retirements → `MergeRetired` into `retired.yaml` (written only when the ledger grew; otherwise `retirementsLedgered`); a dirty path this pass did NOT write (`Write` return paths + the ledger are the whole allow-list) → `persist_refused dirty_unwritten`; nothing dirty → `unchanged`; `git add -- <exactly those paths>` (never `add -A` over the directory) + the same allow-list re-check on the staged set (`staged_unwritten`); commit with `-c user.name/email` (the run's author, `gitops.DefaultAuthor*` fallback) under `gitops.HardeningArgs()` with `--signoff`; no remote → `no_remote`; `PushCommittedBranch` pinned to the new SHA (plain push: a moved tip is non-fast-forward → `persist_failed push:`). | `TestPersistAcceptanceScenarios_PushesScenarioOnlyCommit`, `TestPersist_{RefusesDirtyOutsideCorpus,RefusesPlantedInsideCorpus,RefusesSymlinkedCorpusRoot,RefusesSymlinkedIssueDir,WritesFullRetirementOnFailedVerdict,UnknownPRRecordsZeroNotIssue,BestEffort,AlreadyLedgeredDisarms,ReRecordAmendsPriorRecording,ReRecordTakesRicherNewSteps,ReRecordOverUndecodablePriorReplaces}` |
| `persistAndReportAcceptanceScenarios` | `run()` glue after `acceptance_shipped`: resolves the push remote (`acceptancePersistRemoteURL`, the same forge-derived `remoteURLFor` seam every runner push uses — github.com on the github forge, `<gitlab-base-url>/<slug>` on gitlab; test seam. An empty URL degrades to `persist_skipped` with the reason `no_remote: <why>`, naming either `no owner/name configured` or the forge misconfiguration, so the one silently-degrading site is diagnosable) and a best-effort token (`mintBaseAuthToken`), runs persist, redacts the persist reason with the stage's `acceptanceKnown` set and the default patterns (`redaction.RedactDefaultKnown`, #5307 — before the log line, the drop-reporter note and the report, so none carries the raw text), emits `acceptance_scenarios_persisted {…, scenario_ids, amended_ids, retired_ids, push_attempted}` (`amended_ids` log-only, never on the wire report), ships `acceptance_scenarios_pushed {branch, head_sha, base_sha, scenario_ids, retired}` on a push and settles the drop reporter. On EVERY non-push exit it also ships `acceptance_scenarios_not_pushed {persist_outcome, push_attempted, reason, branch}` (`reportAcceptanceScenariosNotPushed`, #5307) when a client and key exist: `push_attempted` is true only when `PushCommittedBranch` was invoked and errored (it can land the push and still fail its remote-tip confirm, and its error does not say which step failed, so its pre-push guards also count as attempted); the reason falls back to the outcome name when empty and is bounded to 1 KiB on a rune boundary (`boundPersistReason`). A failed ship logs `acceptance_scenarios_not_pushed_report_failed` and changes neither the stage outcome nor the drop reporter. The backend's `fishhawk_await_stage` acceptance verdict hold waits for this report or the pushed one, for at most 180s: an older runner that never sends it, or a run-bound caller that cannot read it, waits the full window on every non-push outcome (including a routine `persist_skipped`), an accepted latency cost. | `TestReportRetirementDrop_NotShippedAfterPush`, `TestReportRetirementDrop_PushReportFails`, `TestPersistAndReport_NotPushedReportShipped`, `TestPersistAndReport_HostileReasonRedacted`, `TestPersistAndReport_NotPushedReportFailureNonFatal`, `TestPersistAndReport_PushedShipsNoNotPushedReport`, `TestBoundPersistReason` |
| `emitAcceptanceReplayCoverage` | `run()` glue right after verdict redaction, ONLY when a `replay` object was injected (#5115). Reads the REDACTED verdict — the bytes the backend reconciles — with a LENIENT decode of `criteria[].id` and `replay` (`acceptanceVerdictRowIDs`, never the strict `acceptanceVerdict` decode, which refuses the injected `replay` key), runs `scenario.ReconcileRows`, and logs one `acceptance_replay_coverage {run_id, stage_id, served, complete, unreported, duplicated, unexpected, unreported_count, duplicated_count, unexpected_count, unattributed_served_count}`. Lists are comma-joined, at most 100 ids of at most 256 bytes each (`boundReplayCoverageIDs`); `logEvent` drops empty values, so a list key is ABSENT when its list is empty, while the decimal counts (pre-bound totals) always render. An undecodable body or one without `replay` logs `acceptance_replay_coverage_unreadable {detail}`. NON-FATAL: never touches `res`, the shipped body or the outcome; `coverage_mismatch` is read by no consumer yet. | `TestRun_AcceptanceStage_ReplayCoverageEvent` (+ `_NoCorpus`, `_RedactsSecretID`), `TestEmitAcceptanceReplayCoverage_DuplicatedAndUnexpected` / `_BoundedList` / `_Unreadable`, `TestAcceptanceVerdictRowIDs_ToleratesInjectedReplay` |
| `acceptanceServedVerdictIDs` / `replaySetHasCorpus` | The verdict's join-key set is criteria ids ∪ served scenario ids; `replay` is injected (after validation, before redaction) only when the corpus held any scenario — an empty corpus ships the body unchanged (backend `replay: null`). | `TestAcceptanceStage_ServedIDsUnionAdmitsScenarioRows`, `TestRun_AcceptanceStage_ReplayCapBoundsServed`, `TestAcceptanceServedVerdictIDs_Union` |

## Terminal-failure self-report (E45.73 / [#3598](https://github.com/kuhlman-labs/fishhawk/issues/3598))

When a terminal signed-egress upload fails — `issue_key` (the pre-terminal key refresh), `trace_upload` (either
variant), `plan_upload`, `acceptance_upload` — the trace upload that would settle the stage is the thing that failed,
so the stage would sit `running` behind a dead process. `reportTerminalRunnerFailure` (called immediately before
`logCompletion` at those four sites) POSTs the failure to `/v0/runs/{run_id}/stages/{stage_id}/reap-failure` via
`upload.ReportRunnerFailure`, bearing the run-bound `fhm_` token and pinned to `expected_state: "running"` AND
`expected_attempt`: the `stage_attempt` token from THIS dispatch's prompt envelope. The backend compares the attempt
inside the write's row-locked predicate, so a superseded attempt can never reap a live re-dispatch (409
`stage_attempt_superseded`). `pull_request_upload` is untouched — it already reports via `reportPullRequestFailure`.

- **Best-effort.** The exit code, the trace bundle's `FailureCategory`/`FailureReason` and the `runner_failed` line are
  decided before the report runs and never change with its outcome; it logs ONE `runner_failure_reported` or
  `runner_failure_report_failed` line.
- **Named skips** (`runner_failure_report_skipped`, `reason`): `no_client`, `no_mcp_token` (the acceptance stage's
  ADR-050 zero-credential posture, or a failed token fetch), `no_stage_id`, `no_attempt_anchor` (no `stage_attempt` in
  the envelope — an old backend, or no `--fetch-prompt`). An unanchored report is never sent: that case degrades to
  exactly the pre-#3598 behaviour.
- **Client.** Every input is validated locally (an empty attempt never dials); reason/detail are truncated under the
  32 KiB body cap; transport errors and 5xx retry up to 3 attempts with doubling backoff; a 4xx returns after ONE
  attempt (retrying a 409 `stage_attempt_superseded` would retry exactly what the anchor refuses).
- **No report for a superseded plan.** A plan upload refused with `stage_attempt_superseded` belongs to an earlier
  attempt, so its loss is no failure of the current one (`runner/README.md` § "Local invocation").
- **Plan artifact retained.** At the `trace_upload` / `plan_upload` sites, an existing `--plan-out` file is named in
  one `plan_artifact_retained` line (`path`, `bytes`) and folded into the report's `detail`, so the agent's plan is
  recoverable from disk. A log event only — no backend surface.
- **Backstops stay.** The detached reaper (`fishhawk_dispatch_stage`) and the dispatch watchdog remain the recovery
  for every case the self-report skips or cannot reach.

## Test harness: bare-origin fixtures and git auto-maintenance (E72.14 / #3503)

Every `git push` this package's tests make into a local bare origin fixture (`persistRepo`, `acceptanceReplayStageSetup`, `initRepoWithOrigin`, and every other `t.TempDir()` bare origin) makes the receiving `git-receive-pack` run `git maintenance run --auto --quiet --detach` (`receive.autogc` / `maintenance.auto` default `true`). Since git 2.46 that child DAEMONIZES: it forks, runs its foreground tasks, then calls `daemonize()` — the parent (and `git push`, and the test) returns while the forked child keeps running. In git 2.52+ the default `--auto` strategy runs background tasks (geometric-repack, commit-graph, worktree-prune, rerere-gc) AFTER the fork, so a repack recreating `objects/pack/` under a bare origin can race a `t.TempDir()` `RemoveAll` mid-walk — the `unlinkat …/origin.git: directory not empty` cleanup failure CI hit on `TestAcceptanceStage_ServedIDsUnionAdmitsScenarioRows` (#3503).

The fix pins `maintenance.auto=false` for every git child of this package's test process, not each fixture individually: `runTestMain` (`main_test.go`) writes a one-key `[maintenance]\n\tauto = false\n` gitconfig into its own temp dir (never the seeded CWD repo, where an untracked file would show up in fixture `git status` output) and exports `GIT_CONFIG_GLOBAL` at it before `m.Run()`, replacing the ambient `GIT_CONFIG_GLOBAL=/dev/null` `scripts/test` exports (#912). `GIT_CONFIG_GLOBAL` is the ONLY channel that reaches receive-pack over a file-path push — repo-local config env (`GIT_CONFIG_COUNT` / `GIT_CONFIG_PARAMETERS`, i.e. `-c`) is in git's `local_repo_env` and connect.c unsets it for the local/file transport, so only a global config file is honored by the spawned receive-pack. The file carries exactly this one key so the #912 `commit.gpgsign` posture is preserved rather than widened.

`TestHarnessDisablesAutoMaintenanceOnLocalPush` pins the control behaviorally: it pushes a real commit into a real `t.TempDir()` bare origin with `GIT_TRACE2_EVENT` set, parses the JSONL trace, and fails if any `child_start` record names a `maintenance` child. It first requires the trace to carry BOTH a `push` start record and a `receive-pack` child_start record before trusting the negative assertion, so an empty or unexercised trace cannot pass. Deleting the `runTestMain` `os.Setenv("GIT_CONFIG_GLOBAL", …)` line turns it RED under `GIT_CONFIG_GLOBAL=/dev/null go test` (the `scripts/test` posture) — verified in planning and again in this PR's `## Notes`. The one residual false-green: an operator `~/.gitconfig` that itself sets `maintenance.auto=false`, encountered running this test outside `scripts/test` and outside the `runTestMain` pin.

**Residual, stated not fixed:** the pin is inherited only by children whose env derives from `os.Environ()` (every git-spawning site in this package's tests and the production code under test does so today). A NEW test package that pushes into a `t.TempDir()` bare origin needs the same pin. As of #3507, `runner/internal/gitops` and `cli/cmd/fishhawk` carry it too (own `TestMain` + `TestHarnessDisablesAutoMaintenanceOnLocalPush` each, in `gitmaint_test.go`; see `runner/README.md` and `cli/README.md`) — all three git-pushing test packages in the repo are now pinned; see the `AGENTS.md` trap for the sharper per-test-override coupling #3507 found in `gitops`'s `gitNoPromptEnv`.

`fetchPromptToFile` threads the five prompt fields as ONE tuple element, `acceptanceReplayInputs` (`acceptanceReplayInputsFromPrompt`). The prompt section is appended to the fetched prompt FILE and the file is re-read into `inv.Prompt` (the invocation was built before the acceptance block). Cross-run behavior — a retirement's reason surviving run 1 → `retired.yaml` → run 2, and the record-then-replay round trip whose shipped body is JSON-equivalent to the shared golden `testdata/wire/acceptance_replay_verdict.json` through a REAL `upload.Client` — is pinned by `TestAcceptanceReplay_RetirementCrossesRuns` and `TestAcceptanceReplay_RecordThenReplayEndToEnd` in `acceptance_test.go`. Operator view: `docs/acceptance-preview.md` § "Replayable scenario corpus".

## Standalone implement advances the lineage worktree to the declared base (E68.67 / [#3454](https://github.com/kuhlman-labs/fishhawk/issues/3454))

**The defect.** A STANDALONE implement stage ran its agent AND its committed-tree verify gates against the lineage worktree's **plan-time** base. `provisionLineageWorktree` seeded the worktree once, at the PLAN stage (from the operator checkout's HEAD when #3454 landed; since #3973 from the declared base's fetched tip, with the operator HEAD only on a logged `lineage_seed_fallback`), and then takes the `lineage_worktree_reused` path for implement **without moving HEAD** — so a base that moved between plan and implement stays invisible under either seed, and the only pre-agent base checkout in `run()` was gated on `cfg.decomposedFromRunID != ""` (the #1302/#1363 wave-base block). Only the COMMIT-time `gitops` `FreshFetchBase` re-staged the finished commit onto the moved base — far too late: the agent reasoned against the stale tree, and `runVerifyGateCommitted`'s throwaway scope-only commit was cut on top of that stale HEAD, so the gate ran the **plan-time** `scripts/test`. Observed twice: run 1bc985d1 / #3390, and run a90d98ee / #3451, where the verify-lock self-deadlock #3451 had already fixed was re-discovered by a gate running pre-fix infra — ~55 minutes and a fix-up pass burned on an already-fixed defect.

**The fix** (`lineagebase.go`, wired in `main.go::run` immediately BEFORE the wave-base block): a pre-agent, standalone-only fast-forward of the worktree's detached HEAD to the freshly-fetched tip of the declared base — `resolveImplementBaseRef(cfg)`, the SAME ref `resolveImplementBranchRouting` hands `CommitAndPush` as `freshFetchBase`. So the agent's view, the gate's tree and the commit base become **one** base. Since #3973 the fetched tip it returns is also the stage-lifetime **base pin** (`cfg.pinnedBaseSHA`, `base_pinned` source `standalone_advance`): the policy-diff merge-base and the commit-time branch cut use that tip instead of a base re-fetched at commit time, which is what makes "one base" hold for the stage's whole lifetime rather than only until the commit (see the #3973 section below).

Placement is load-bearing: it sits AFTER the pre-agent HEAD/dirty capture and the #953 run()-level restore net, and strictly BEFORE the agent invoke and every verify gate. No new restore defer exists or is needed — the #953 net already restores a moved HEAD to `preAgentRef` on every exit path via its double-fire-safe moved-HEAD re-read, and is deliberately skipped under `--no-pr` where the dirty tree IS the deliverable.

### The ordered algorithm

`advanceLineageWorktreeToBase(ctx, repoDir, baseRef, authToken, logSink) (tipSHA string, moved bool, err error)`. It returns `(tip, true, nil)` when (h) moved HEAD, `(tip, false, nil)` on the (e) already-current path, `("", false, nil)` on every graceful skip ((a), and (b)'s `remote_unconfigured` / `base_ref_absent`), and a non-nil error when it fails loud; `run()` pins a non-empty `tipSHA` (#3973). Every guard runs before anything mutates:

| Step | Seam | Outcome |
|---|---|---|
| (a) | — | empty `baseRef` → silent no-op |
| (b) | `remoteHasBranch` | absent → `lineage_worktree_advance_skipped` reason `base_ref_absent`; query error + `remoteConfigured` → **fail loud**; query error + NOT configured → `lineage_worktree_advance_skipped` reason `remote_unconfigured` |
| (c) | `resolveHead` | the `from` SHA, pinned once; an error fails loud |
| (d) | `fetchDiffBaseTip` (`gitops.FetchBaseTip`) | the `to` SHA, fetched WITHOUT touching the tree; an error fails loud |
| (e) | — | `from == to` → `lineage_worktree_base_current`, no advance |
| (f) | `dirtyPaths` | dirty set non-empty → refusal `dirty_worktree`; probe error → refusal `dirty_probe_failed` |
| (g) | `ancestryProbe` | `*exec.ExitError` code 1 → refusal `head_not_ancestor`; any other probe error → refusal `ancestry_probe_failed` |
| (h) | `checkoutChildBase` (`gitops.CheckoutRemoteBranchDetached`) | non-force `checkout --detach <tip>`; on success `lineage_worktree_advanced {base_ref,from,to}` |

Every seam is an EXISTING package-level var — no parallel seam was minted. `withFakeGitOps` therefore already stubs all of them, and because its `remoteHasBranch` default is `(false, nil)` every pre-existing `run()` test takes the (b) `base_ref_absent` skip unchanged (pinned by `TestRun_StandaloneImplement_BaseAdvanceInertOnFakeGitOpsDefaults`).

**One inertness exception, measured not assumed.** The token is minted by `mintBaseAuthToken` BEFORE step (b), so an eligible standalone implement dispatch now performs **one extra installation-token mint** even when the advance goes on to skip or no-op. That is inherent — learning the base tip requires a remote query, and the #1951 contract is to authenticate it with a freshly-minted token. It shifted the exact mint SEQUENCE three `#3443` post-verify-refresh tests pin (`TestImplementPush_RefreshPushTokenWiredToMint` / `_FailureLogsAndDegrades` / `_EmptyIsFailure`), whose `instTokenSeq` fixtures now carry a leading `ghs_advance` entry and whose call count is 3, not 2. Nothing else in the runner package changed behaviour — the whole package is green.

**Ordering of (e) before (f)/(g) is deliberate:** the dirty and ancestry guards are reached ONLY when the base actually moved, so an already-current dispatch is byte-identical to the pre-#3454 behaviour regardless of tree state — a worktree an operator legitimately left dirty draws no refusal on a base that did not move.

**Failure classification.** `lineageBaseAdvanceFailureReason` maps a `*lineageBaseAdvanceRefusal` to the `runner_failed` reason `lineage_worktree_advance_refused` and anything else to `lineage_base_advance` — the same two-way reason-mapping shape `worktreeProvisionFailureReason` uses. `fixupCheckoutFailReason` now maps three ways (#5212): a worktree conflict to `fixup_base_worktree_conflict`, a remote credential rejection (`gitops.IsRemoteAuthRejected`) to `fixup_base_git_auth`, and anything else to `fixup_base_checkout`. All three are strictly PRE-AGENT: the stage fails having spent zero agent tokens and mutated nothing, and the refusal message names both resolved SHAs and the `git worktree remove` remedy.

### Why fix-up and decomposed children are exempt

`standaloneBaseAdvanceEligible(stageType, cfg)` = `stageType == "implement" && !cfg.fixup && cfg.decomposedFromRunID == ""`. Both exclusions are STRUCTURAL:

- A **fix-up pass** must stay on the PR branch `checkoutFixupBase` established. Advancing it would discard the recorded head the ADR-035 lineage comparison asserts against. A fix-up pass is never advanced.
- A **decomposed child** already establishes its own wave base in the #1302/#1363 block immediately below (since #3973, its own pre-existing slice branch first, when a resumed or retried child has one). The two predicates are mutually exclusive BY CONSTRUCTION, so the two base checkouts can never both fire on one dispatch.

### What is deliberately NOT claimed

- **The non-force checkout at (h) is a narrow backstop, not a general second layer under (f).** `git checkout --detach` aborts only where it would OVERWRITE a local modification — i.e. where the dirty path DIFFERS between `from` and `to`. A dirty path unchanged across the range is carried forward silently, and an untracked non-conflicting file never blocks a checkout at all. Both were observed empirically: with guard (f) deleted, the advance succeeded and HEAD moved in **both** dirty shapes. Guard (f) is the only thing standing between a dirty worktree and a silent advance in the common case.
- **The #1866 seed-ancestry semantics are preserved, not bypassed.** Guard (g) makes the advance a fast-forward-ONLY operation, so HEAD only ever moves FORWARD along the declared base; a worktree legitimately seeded from an ancestor of the base stays legitimately seeded from one. The advance leaves `verifySeedAncestry` untouched (since #3973 that guard runs only on the operator-HEAD seed fallback; a declared-base seed IS the base tip and needs no ancestry proof). Note the ONE deliberate divergence: `verifySeedAncestry` degrades to a logged skip on a probe error (there a skip falls through to today's behaviour), whereas (g) REFUSES (here a skip would fall through to mutating the tree).
- **The operator's manual `git worktree remove` remedy for a stale lineage worktree is retired** for the moved-base case — the advance handles it. It remains the remedy the refusal message names for a worktree that is dirty or carries its own commits, which the advance will not touch.

### Behaviour change, accepted

A transient `ls-remote`/fetch failure against a CONFIGURED remote now FAILS the stage where it previously ran on the stale base. Intentional, mirroring the #1363 precedent — silently running on a base of unknown staleness IS the defect — and bounded because the refusal is strictly pre-agent and re-dispatch is the recovery. A remote that is NOT configured (bare local test repos, GitHub-not-wired) still degrades to today's behaviour.

### The tests that pin each mode

- **Done-means / cross-boundary** (`worktree_integration_test.go`): `TestRun_StandaloneImplement_AdvancesLineageWorktreeToMovedBase_CrossBoundary` — REAL bare origin, REAL operator clone, REAL `provisionLineageWorktree` at the plan-time SHA, a REAL commit merged into `origin/main` between provisioning and dispatch, production `remoteHasBranch`/`fetchDiffBaseTip`/`checkoutChildBase`/`captureHead`/`restoreHead`; only the push/PR egress faked. It asserts the advanced file is in the agent's worktree at invoke, the worktree HEAD equals the advanced tip, `lineage_worktree_advanced` names both SHAs, and — the GATE half — that a verify command which is a real probe for the advanced file PASSES, which on the stale base it cannot.
- **Per failure mode** (`lineagebase_test.go`, real throwaway git repos): `_EmptyBaseRef_NoOp`, `_BaseRefAbsent_Skips`, `_RemoteQueryError_RemoteConfigured_FailsLoud`, `_RemoteQueryError_RemoteUnconfigured_Skips`, `_AlreadyAtBaseTip_NoOp`, `_DirtyWorktree_Refuses` (untracked + modified-tracked arms), `_DirtyProbeError_Refuses`, `_HeadNotAncestorOfBase_Refuses`, `_AncestryProbeError_Refuses`, `_FetchTipError_FailsLoud`, `_CheckoutError_FailsLoud`, `_MovedBase_Advances`, plus `TestStandaloneBaseAdvanceEligible_Table` and `TestLineageBaseAdvanceFailureReason_Table`. Every refusal case ALSO reads the worktree HEAD after the call and asserts it is still the stale SHA — the control's effect is COMMITTED STATE, so error identity alone would not prove HEAD did not move. Since #3973 every case also asserts the returned `tipSHA`: the fetched tip on `_MovedBase_Advances` and `_AlreadyAtBaseTip_NoOp`, `""` on every skip, refusal and loud failure, so no skip or refusal path can pin a stage.
- **run()-level wiring** (`main_test.go`): `TestRun_StandaloneImplement_AdvancesLineageBase` (positive control: the event fires, `checkoutChildBase` runs exactly once, and it has already run by the time the agent is invoked), `TestRun_FixupPass_DoesNotAdvanceLineageBase`, `TestRun_DecomposedChild_DoesNotTakeStandaloneBaseAdvance`, `TestRun_StandaloneImplement_AdvanceRefusal_FailsLoudPreAgent` / `_AdvanceError_FailsLoudPreAgent` (exact reason + ZERO agent invocations), and `TestRun_StandaloneImplement_BaseAdvanceInertOnFakeGitOpsDefaults`.

### Plan-revision base advance (#4867)

**The defect.** A plan-gate revise (`fishhawk_revise_plan`) re-dispatches the PLAN stage onto the lineage worktree its first pass provisioned. The reuse path (`lineage_worktree_reused`) never moves HEAD and `standaloneBaseAdvanceEligible` admits only implement, so the revised planner, `plan_generated.seed_sha` and the plan review's exported tree all sat on the admission commit after the declared base moved.

**The fix.** The backend serves `plan_revision: true` on a plan dispatch of a run that holds a durable `plan_revised` constraint (`backend/internal/server/docs/dispatch.md` § "Plan-revision dispatch signal (#4867)"); `fetchPromptToFile` returns it and `run()` sets `cfg.planRevision`. Immediately after the standalone implement block and BEFORE `capturePlanSeed`, `run()` calls the SAME `advanceLineageWorktreeToBase` with `resolveImplementBaseRef(cfg)` and a `mintBaseAuthToken` token (same custody: the token reaches only the fetch auth environment, never the agent env or a log line). A failure logs `runner_failed` with `lineageBaseAdvanceFailureReason` and returns `exitFailure` pre-agent.

- **Eligibility.** `planRevisionBaseAdvanceEligible(stageType, cfg)` = `stageType == "plan" && cfg.planRevision && cfg.decomposedFromRunID == ""`. The runner has only the backend signal to tell a revised dispatch from any other. A first pass keeps today's HEAD; so does a clarification resume, an ordinary retry or a `plan_scope_retry` re-dispatch ONLY while no `plan_revised` constraint exists. Once a revise recorded one, the signal is durable and every subsequent plan dispatch of the run advances, each capturing its seed after the advance. A decomposed child's shared lineage worktree is based on its wave base and is never advanced here. `standaloneBaseAdvanceEligible` is unchanged.
- **Refusals.** Every guard of the ordered algorithm above applies unchanged: a dirty worktree (untracked files count, so a scratch file the first plan agent left draws `dirty_worktree` once the base moved), a HEAD that is not an ancestor of the tip (`head_not_ancestor`, including a `FISHHAWK_LINEAGE_SEED_FROM_HEAD=1` seed from unpushed commits), and a remote query error against a configured remote (`lineage_base_advance`). An absent base or unconfigured remote skips; an already-current base takes `lineage_worktree_base_current` regardless of tree state. The remedy is in the refusal text.
- **No pin, no restore.** A plan stage cuts no commit, so there is no `pinBase`; the implement stage takes its own pin from its own advance. There is no restore defer (the #953 net is implement-only): the worktree stays on the advanced tip for the agent and the later implement stage. `cfg.planRevision` is only true on `--fetch-prompt`, where `cfg.workingDir` already points into the lineage worktree, so the operator checkout never moves.
- **Tests** (`planrevisionadvance_test.go`): `TestRun_PlanRevision_AdvancesLineageWorktreeToMovedBase_CrossBoundary` (REAL bare origin, operator clone and first-pass provision; the prompt decoded from `testdata/wire/plan_revision_prompt.json`; agent HEAD, `advanced.txt`, `SeedSHA`, reused-then-advanced lines, no `base_pinned`, operator HEAD unchanged, synthetic-token custody); `TestRun_PlanFirstPass_ReusedWorktree_DoesNotAdvance`; per mode `_DirtyWorktree_RefusesPreAgent`, `_HeadNotAncestor_RefusesPreAgent`, `_RemoteQueryError_FailsLoudPreAgent`, `_BaseAbsent_Skips`, `_BaseAlreadyCurrent_NoMove`, `_FreshProvision_SeedsAtTip`, `_DecomposedChild_DoesNotAdvance`. Predicate: `TestPlanRevisionBaseAdvanceEligible_Table` (`lineagebase_test.go`).

## Lineage seeding from the declared base and the stage-lifetime base pin (E83.29 / [#3973](https://github.com/kuhlman-labs/fishhawk/issues/3973))

**The defect.** A run took its base from the shared, mutable operator checkout, in two places. (1) **Seed:** `provisionLineageWorktree` seeded every FRESH lineage worktree from `git rev-parse HEAD` of the operator checkout. A plan stage on an operator HEAD behind `main` planned against a stale tree, and a decomposition child provisioned after the operator pulled a newer `main` (not an ancestor of the consolidated branch) was refused by the #1866 guard with `working_dir_diverged_from_base` — hence the operator rule "do not pull main mid-decomposition". (2) **Commit-time re-fetch:** `CommitAndPush`'s `FreshFetchBase` arm re-fetched the base at commit time, so a PR merged into the base mid-stage could stash-pop-conflict the commit (category B) and the policy diff re-anchored onto the moved tip; and a resumed child re-cut its slice branch from the wave base, so its non-force push was rejected non-fast-forward (#3991).

### Seed: `resolveLineageSeed` (`worktree.go`)

`provisionLineageWorktree`'s signature is unchanged; on a FRESH provision it calls `resolveLineageSeed(ctx, repoDir, baseRef, getenv, logSink) (seedSHA, source, err)`. Plan and implement stages share the call site, so both get the new seed. The reuse path (`lineage_worktree_reused`) returns before it and is unchanged. The first matching row selects the operator-HEAD **fallback** with the named reason:

| Order | Condition | `lineage_seed_fallback` reason |
|---|---|---|
| 1 | `FISHHAWK_LINEAGE_SEED_FROM_HEAD` (trimmed) is exactly `1` | `operator_opt_in` |
| 2 | empty `baseRef` (nothing declared) | `base_ref_absent` |
| 3 | `!remoteConfigured` (GitHub not wired, a bare local repo) | `remote_unconfigured` |
| 4 | `remoteHasBranch` errors (offline host) | `base_query_failed` |
| 5 | `remoteHasBranch` false (never-pushed base) | `base_ref_absent` |
| 6 | `fetchDiffBaseTip` errors, or the fetched tip is not a local commit (`verifySeedCommit`) | `fetch_failed` |

Otherwise the seed is the fetched tip (`source: declared_base`). The query and fetch use AMBIENT auth (token `""`, the #1951 degrade contract): no token is minted at provision time, so an auth failure lands on rows 4 or 6, i.e. the pre-#3973 HEAD seed, never a hard failure. The fetch writes `refs/remotes/origin/<base>` in the SHARED repository but never moves the operator's HEAD or working tree (`TestWorktreeIsolation_ChildSeedsFromConsolidatedBaseDespiteNewerOperatorHead` asserts operator HEAD and `git status` are unchanged).

The **fallback** is the pre-#3973 path exactly: one `lineage_seed_fallback {reason, base_ref, detail}` line, then `resolveHead` ONCE (the pinned SHA closes the #1866 check-then-add TOCTOU), then `verifySeedAncestry`, whose `*baseDivergenceError` is returned unwrapped so the `runner_failed` reason `working_dir_diverged_from_base` and its detail stay byte-identical. The ancestry guard runs on the fallback ONLY: a seed that IS the base tip needs no ancestry proof. Both paths then run `git worktree add --detach <target> <seedSHA>` and log `lineage_worktree_seeded {root, base_ref, seed_sha, source: declared_base|operator_head}` beside `lineage_worktree_created`.

**#1866 closed whenever the declared base is fetchable; the `lineage_seed_fallback` line names the hosts where it is not.** It is NOT closed by construction: on every fallback reason the operator HEAD still seeds the worktree, guarded only by `verifySeedAncestry`, which itself degrades to a logged skip when its evidence is unavailable.

**Opt-in.** `FISHHAWK_LINEAGE_SEED_FROM_HEAD=1` in the env that SPAWNS the runner, read by the runner process through the `lineageSeedGetenv` seam (the injected-getenv shape `FISHHAWK_ORPHAN_SWEEP` uses, so tests need no `t.Setenv`). It is the only way to seed a run from unpushed local commits while the declared base is fetchable; the fallback keeps `verifySeedAncestry`, so a HEAD that diverged from the base is still refused. Any other value (`true`, `0`, empty) is ignored. Seeding from unpushed local commits is deliberately NOT a default workflow: push the change, or set the opt-in.

### Plan seed capture (`planseed.go::capturePlanSeed`, #4436)

On a plan-producing stage (the post-invoke plan-upload predicate: `--plan-out` set, stage neither `implement` nor `review`), `run()` sets the runtime field `cfg.planSeedSHA = capturePlanSeed(ctx, cfg.workingDir, logSink)` after the lineage-worktree relocation of `cfg.workingDir` and every pre-agent HEAD move, and BEFORE the scope-amendment watcher goroutine starts (that closure reads `cfg`, so a later write races it under `-race`). It is `resolveHead` on the agent's working tree (`""` → `.`), logging `plan_seed_resolved {seed_sha}`, or on error `plan_seed_unresolved {detail}` and returning `""` — it never fails the stage. On a first-pass FRESH lineage provision it equals `lineage_worktree_seeded.seed_sha`, because the worktree is `git worktree add --detach <path> <seedSHA>` (`TestCapturePlanSeed_FreshLineageWorktreeIsSeedNotOperatorHead`). The only pre-agent HEAD move that applies to a plan stage is the #4867 plan-revision advance, which runs BEFORE the capture, so a revised run's plan seed is the advanced tip (§ "Plan-revision base advance (#4867)"). On a reused worktree or the `--prompt-file` path it is still the tree the planner reads. `uploadPlan` ships it as `ShipPlanArgs.SeedSHA` in `upload.PlanSeedHeader` (`X-Fishhawk-Plan-Seed-SHA`, empty → no header), and the backend exports the plan review's tree there (`backend/internal/server/README.md` § "Plan-review seed (#4436)"). Grooming, clarification, upkeep and comms artifacts carry the header too; the backend ignores it on those paths.

### Pin capture (`main.go::run`, `lineagebase.go::pinBase`)

`cfg.pinnedBaseSHA` is a runtime-derived config field (not a flag), set before the agent is invoked by `pinBase`, which logs one `base_pinned {run_id, stage_id, base_ref, base_sha, source}` line and is a silent no-op on an empty SHA (`TestPinBase_EmptySHA_LeavesStageUnpinned`):

- **Standalone implement:** the #3454 advance's returned `tipSHA` (advanced-to or already-current), `source: standalone_advance`.
- **Decomposition child:** the child-base block first queries the child's OWN slice branch (`childSliceBranch`). Present → `checkoutChildBase` that branch, `source: own_slice_branch`; absent → today's wave-base checkout, `source: wave_base`. `child_base_established` gains the same `source` field; its other fields are unchanged.

### Pin consumers

- **The commit (`gitops.CommitAndPushArgs.PinnedBaseSHA`).** `openPRAndShipArtifact` passes `PinnedBaseSHA: cfg.pinnedBaseSHA`; routing is unchanged (`FreshFetchBase = baseRef` for standalone and child). On the `FreshFetchBase` arm with a non-empty pin, `CommitAndPush` runs: (i) `rev-parse --verify --quiet <pin>^{commit}` BEFORE the stash — an absent object returns a plain error naming the SHA, with nothing stashed and the edits still in the working tree; it is deliberately NOT a `BaseFetchError` (there is no stash to name) and never silently re-fetches a moved tip; (ii) `SnapshotWorkTree` (the stage-keyed snapshot, ADR-115 D2 / #4648; before it, `stash --include-untracked` and #4079's `captureStashSHA`); (iii) NO fetch, `checkout -B <branch> <pin>`; (iv) `RestoreSnapshot`, whose `ErrBaseRebaseConflict` machinery is the old pop's (the restore lands on the commit the edits were made on); (v) `BaseSHA` = the pin, re-captured with `rev-parse HEAD`. So the recorded artifact `base_sha` equals the pin. An empty pin keeps the fetch path byte-identical, and the `RebaseFromRemote` arm ignores the field.
- **The policy / review diff (`resolveStageDiffBase`).** Both `git_diff` emitters (`computeAndEmitDiff`, `reemitScopedGitDiff`) call it, so the #1801 two-emitter drift cannot recur for the pin. With a pin it returns `merge-base(<pin>, HEAD)` with NO fetch and logs `diff_base_pinned {stage_id, base_ref, base_sha, merge_base}`; `baseRef` stays the `git_diff` label. A pin that cannot be merge-based logs `diff_base_pin_unresolved` and FAILS OPEN to `resolveDiffBaseRef` (`TestResolveStageDiffBase_PinUnresolvable_FailsOpen`). Unpinned, it delegates to `resolveDiffBaseRef` unchanged, so ordinary and decomposed-child fix-ups keep the #1975 re-anchor (a decomposed parent's fix-up instead measures from its consolidated tip, #4391). When the base fast-forwards from pin `P` to `T` mid-stage, `merge-base(T, HEAD)` is `P` anyway (every commit reachable from both is reachable from `P`), so the pinned diff measures what an unpinned one would, without the fetch.
- **Verified-SHA invariant (#960/#1821).** On a pinned stage the commit is cut from the same base the committed-tree gates verified, so a `verified_tree_mismatch` can no longer come from mid-stage base movement; the strict re-verify backstop is untouched and still fires for any other perturbation.

### What stays unpinned, and why

- **Fix-up passes.** Their base is the PR branch `checkoutFixupBase` verified against `fixupExpectedHeadSHA`; neither base block runs for them.
- **Every skip / degrade path:** an advance skip (empty base, `remote_unconfigured`, `base_ref_absent`), and a child whose wave base is absent at dispatch (or unqueryable on an unconfigured remote). The commit-time `FreshFetchBase` fetch and #4079's `BaseFetchError` net run there exactly as before.
- **The #4079 held-commit resume.** `openHeldCommitPR` short-circuits `run()` BEFORE both base blocks, so a child push resume never runs the own-slice-branch query or sets a pin; its non-clobber guard is unchanged.

### Departure from ADR-043 rev 2

ADR-043 rev 2 (#1294) positioned the `FreshFetchBase` fetch as LATE in `CommitAndPush` as the reapply-before-commit invariant allows, so the commit was cut from the freshest base at push time. A pinned stage instead cuts from its DISPATCH-time base (itself a freshly fetched tip), and the late fetch now runs only for unpinned callers. Base movement after dispatch is reconciled at merge time by the existing rebase and conflict-resolution pass, not at commit time. The #3973 plan declared this as a new architectural decision; no ADR record has landed for it. If the freshest-base-at-push posture must stand, the pin wiring (`PinnedBaseSHA` threading and `resolveStageDiffBase`'s pinned arm) is the part to drop: the seed change does not depend on it, and the gitops field is inert when unset.

### Own-slice-branch interaction (#3991)

A FRESH child's slice branch is absent on the remote. A resumed, amended or retried child's slice branch may already exist (its earlier attempt pushed it). Then the child bases on that branch's tip and pins it. `checkoutChildBase` (`gitops.CheckoutRemoteBranchDetached`) fetches `+refs/heads/<slice>` through a private ref and publishes the tip to `refs/remotes/origin/<slice>` (#4835), so `resolvePolicyBaseRef`'s `remoteBranchExists` is now true: it logs `policy_base_decomposition_child` and bounds the policy diff against `origin/<slice-branch>` (the #765 increment base, re-enabled; also the `git_diff` label). `CommitAndPush` cuts the slice branch from the pinned slice tip, so the re-run's non-force push is a fast-forward instead of the #3991 rejection. A slice-branch query ERROR takes the wave-base query's split: against a configured remote it fails loud pre-agent (`runner_failed` reason `child_base_checkout`, zero agent tokens); against an unconfigured one it is treated as absent.

Residuals, accepted under the issue's rule: the resume records `base_sha` = the prior slice tip, so the re-run's `child_pushed` delta covers only the new commit (the meaning fix-up pushes already use); a held commit that already contains every scope edit can leave the agent nothing to change and hit the child no-changes path; and consolidated-base movement after the slice branch was cut is not seen by the re-run until fan-in reconciles it.

### #4079 interaction

The pinned arm keeps every #4079 guarantee, and #4079's failure-site code (`maybeArmPushFailureCheckpoint`, `pinPushFailureCheckpoint`, `maybeArmBaseFetchFailureCheckpoint`, `checkpointFailureSuffix`) is not edited:

- It takes its snapshot at the position the fetch arm does. A failed `checkout -B <branch> <pin>` returns the same `*BaseFetchError{Ref: FreshFetchBase, StashSHA, Err}` with the same `gitops: checkout <branch>: …` text and the snapshot un-restored, so `ErrBaseFetchFailed` matches, the `-stash` checkpoint ref is pinned and named in the reason, and a child with a verified tree arms a synthesized checkpoint parented on HEAD, which on the pinned path IS the pin (a failed checkout moves nothing).
- The push tail is untouched: a transport failure is still `ErrPushFailed`, category C (`pushFailureCategory`'s default arm), and precondition (e)'s `HEAD^` resolves to the pin, so the push checkpoint arms and its ref is pinned and named at the failure site.
- A pinned child no longer fetches the consolidated base at commit time, which removes the #4079 incident's trigger (that fetch failing after the stash) for pinned stages. An absent-base child stays unpinned and keeps the #4079 net byte-identically (`TestOpenPRAndShipArtifact_ChildBaseFetchFailure_ArmsAndNamesRefs` is that guard).

### Tests that pin each mode

- **Seed** (`worktree_test.go`, `worktree_integration_test.go`): `TestWorktreeIsolation_ChildSeedsFromConsolidatedBaseDespiteNewerOperatorHead` (done-means: real bare origin, consolidated branch cut from an older `main`, operator pulled to a newer non-ancestor `main`; the fresh child provision succeeds at the consolidated tip, and the reuse half is kept), `TestWorktreeIsolation_PlanStageBehindMainSeedsFromOriginTip`, and `TestProvisionLineageWorktree_` `DivergedHeadSeedsFromDeclaredBase`, `EqualAndBehindSeedPass`, `FallbackStillRefusesDivergedHead`, `FallbackUnresolvableHeadFails`, `PinsSeedAgainstConcurrentHeadAdvance`, plus one `SeedFallback_*` test per reason (`OperatorOptIn`, `OptInRequiresExactlyOne`, `RemoteUnconfigured`, `BaseQueryFailed`, `BaseRefAbsent`, `FetchFailed`).
- **Two done-means behaviours are pinned by named tests only, with no acceptance criteria:** "a plan stage seeded behind main sees main's tip" → `TestWorktreeIsolation_PlanStageBehindMainSeedsFromOriginTip`; "the fallback seeds from HEAD and logs `lineage_seed_fallback` with its reason" → the `TestProvisionLineageWorktree_SeedFallback_*` per-reason tests.
- **gitops pinned arm** (`runner/internal/gitops/commit_test.go`, real git, real bare origin): `TestCommitAndPush_PinnedBase_MidStageBaseAdvance_NoConflict` with its control `TestCommitAndPush_UnpinnedControl_MidStageBaseAdvance_Conflicts` (the no-category-B proof), and `TestCommitAndPush_PinnedBase_` `ExistingSliceBranch_FastForwards` (#3991), `AbsentObject_FailsClosedBeforeStash`, `PushTransportFailure_NamesErrPushFailed`, `CheckoutFailure_WrapsBaseFetchError`, `StashFailure_FailsBeforeCheckout`, `PopConflict_SurfacesErrBaseRebaseConflict`, `RevParseFailure_FailsClosed`. Every pre-existing #4079 `BaseFetchError` test runs unchanged as the unpinned guard.
- **Runner wiring** (`basepin_test.go`): `TestRun_StandalonePin_ThreadsDispatchTipThroughDiffAndPush` (proves THREADING with a fake pusher, not the absence of conflict), `TestRun_ChildOwnSliceBranch_PinsSliceTip`, `TestRun_ChildWithoutSliceBranch_PinsWaveBaseTip`, `TestRun_ChildOwnSliceBranchQueryError` (configured and unconfigured arms), `TestOpenPRAndShipArtifact_PinnedChild_UnresolvableBase_StillPushes` (the #4079 incident shape with the pin, real pusher), `TestOpenPRAndShipArtifact_PinnedChild_CheckoutFailure_ArmsAndNamesRefs`, `TestOpenPRAndShipArtifact_PinnedChild_PushFailure_StaysCategoryC`, `TestResolveStageDiffBase_PinUnresolvable_FailsOpen` and `TestPinBase_EmptySHA_LeavesStageUnpinned`. The #4079 tests in `childpushresume_test.go` run unchanged as the unpinned guard.

## Stage orphan reaper + host-load verify preflight (E51.11 / [#3663](https://github.com/kuhlman-labs/fishhawk/issues/3663))

Two runner-only halves answering one incident: an agent backgrounded processes
that shed its process group, they outlived the stage, and the CPU they burned
red-lined every LATER committed-tree verify on the host — on tests unrelated to
those verifies' own diffs.

### Stage orphan reaper (`orphansweep.go`)

`newStageOrphanSweeper` holds a `procsweep.Recorder` anchored at `os.Getpid()`
with `startedAt = time.Now()`. `run()` starts the sampler (2s interval) where the
mid-stage scope-amendment watcher starts, stops it alongside `stopWatch()`, and
then calls `sweep()` — so the `stage_orphans_reaped` event lands on `res.Events`
**before** `composeGateEvidence` folds the bundle. The SAME once-latching
`sweep()` is also called from a `defer` in `run()`, which backstops the cancel /
timeout / early-return paths.

**The latch closes only on a pass that read the table.** The post-invoke site is
handed `run()`'s own ctx, so on a cancelled or timed-out stage its `ps` read
fails, it reaps nothing, and it degrades `proc_table_read_cancelled` WITHOUT
latching — otherwise the `defer`'s `context.WithoutCancel(ctx)` backstop would
find the single pass already spent and every recorded survivor would outlive the
stage, which is #3663 itself. Every other degrade (kill switch, operator off
switch, `ErrUnsupported`, a `ps` failure under a LIVE ctx) is terminal, so a
healthy stage still performs exactly one kill pass.

**The backstop is LOG-ONLY.** On those paths `run()` is already returning: there
is no `res.Events` to append to and no bundle to fold into, so the reap shows up
as a `stage_orphans_reaped` log line with no bundle event. Accepted — the reap
is the point, and the log line is enough to diagnose from.

Events:

| Event | When |
|---|---|
| `stage_orphans_reaped` (log + bundle) | the sweep reaped a process, found one already gone, or collected a kill error |
| `stage_orphan_sweep_degraded` (log ONLY) | any named fail-open degrade — **no bundle event**, deliberately: a stage that reaped nothing leaves a trace byte-identical to before #3663, so no existing bundle grows an event and `FISHHAWK_ORPHAN_SWEEP=off` costs nothing in the bundle |

The zero-orphan common case emits **neither**. The six named degrades, the six
controls on a kill, and the four residuals are in
`runner/internal/procsweep/README.md`.

### Host-load verify preflight (`verifyhostload.go`)

`hostLoadProbe.sample` is called immediately before EACH committed-tree verify —
`runVerifyFixLoop`'s scoped run and its (c2) full re-verify (or the #5693
direct full verify when the pre-pass is skipped), and
`runVerifyGateCommitted`'s run and its infra-flake absorb re-run — and only the
LAST sample is retained, so the classification judges the **deciding** verify's
host conditions.

Classification, in both gates, evaluated **after** refused / unavailable /
timed-out (each names a more specific cause) and **before** the category-A arm:

- `runVerifyFixLoop`: `!passed && hostProbe.overloaded()` → `FailureCategory="C"`
  and `FailureReason = hostload.Reason(sample) + "\n" + lastOutput`. The
  `!passed` conjunct IS the `outcome=="failed"` precondition — every non-failure
  exit path has already returned by that point.
- `runVerifyGateCommitted`: the failing-gate arm wraps `gitops.ErrVerifyInfraFailure`
  with the same lead, which `committedGateFailureCategory` resolves to C.

A `verify_host_overloaded` log line + trace event is emitted at the sample point
whenever the host is overloaded — **including when the verify then PASSES**, so
an overloaded host is visible regardless of the verdict. A load-read error fails
OPEN: one `verify_host_load_unavailable` line, no classification change,
category A exactly as before.

### Test-insulation contract (`main_test.go`) — do not re-enable package-wide

`runTestMain` does two things this package's tests depend on. **A future test
author must not undo either.**

1. `readHostLoad` is stubbed to a fixed NON-overloaded sample (`Load1 0.5` on
   `runtime.NumCPU()` cores). Without it, every `runVerifyFixLoop` call site in
   this ~31k-line test package would shell out to `sysctl`/`ps` per verify AND —
   on a loaded developer machine, exactly the #3663 condition — reclassify a
   deliberately-failing fixture verify from A to C, turning the package red as a
   function of host load. A test exercising the preflight overrides the var
   itself with a `t.Cleanup`-restored assignment (`withHostLoad`).
2. `orphanSweepDefaultOn` is set **false**. This package's tests run inside the
   `go test` harness's own process tree; a sweeper that actually SIGKILLed its
   recorded closure could reach the harness's children. A test that needs the
   real sweeper opts in per-test via `enableOrphanSweepForTest`.

`TestMainStubsHostLoadForPackage` and `TestOrphanSweeperDisabledByDefaultUnderTestBinary`
pin both.
