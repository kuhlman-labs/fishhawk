# runner/internal/agent/claudecode

`agent.Invoker` adapter for Anthropic's Claude Code CLI. Operator-facing behavior (provider selection, binary pinning, out-of-tree-write semantics) is in `runner/README.md`; this file covers adapter internals.

## Reasoning effort: `--effort` (#3896)

A non-empty `agent.Invocation.ReasoningEffort` (the stage's spec-declared `executor.reasoning_effort`, threaded from the prompt response by the runner) appends `--effort <e>` immediately after the `--model` pair; the value passes through verbatim and the CLI rejects a level the model does not support (e.g. Haiku 4.5 takes no effort). Empty appends NO flag, so the spawn is byte-identical to the pre-#3896 argv — `TestInvoke_ReasoningEffortFlag` pins both the contiguous `--model <m> --effort <e>` pair and the byte-identical absent case. Risk: `--effort` was verified on claude 2.1.286; an older CLI without the flag fails at startup with a usage error. No version probe is added — pin `executor.agent_version` (the existing loud pre-spawn guard) on any stage that declares an effort.

## Bounded in-driver agent retry (#579)

`claudecode.go` wraps a bounded retry around a single-attempt `invokeOnce` for the transient interleaved-thinking API 400 (`thinking/redacted_thinking blocks in the latest assistant message cannot be modified`) that kills long agent runs at high turn counts.

`isThinkingBlock400` (pure, unit-tested) detects the fault by the durable fragments `thinking` + `cannot be modified` in the terminal `result` event or stderr, corroborated by `api_error_status==400` when present.

On detection with retries remaining, the driver emits an `agent_retry` trace event and re-spawns `claude` fresh from the same prompt, and the working tree is deliberately **not** reset (unsafe in local `--no-pr` mode).

**Invariant: a retry never carries the faulted conversation.** The re-spawn passes no `--continue`, and a resumed invocation (`Invocation.ResumeSessionID` set, #4089) has its resume id CLEARED for the retry, so the corrupted history whose thinking blocks the API rejected is never re-loaded. That `agent_retry` payload then carries `resume_dropped: true`; a non-resumed retry's payload is unchanged (`attempt`, `reason`, `tokens_so_far`). `TestInvoke_ThinkingBlockRetry_DropsResume` pins both, plus the identical `-p` prompt across the two attempts.

Retry budget is `Invoker.MaxThinkingBlockRetries` (counts retries, not attempts; defaulted to 1 in `New()` so an explicit 0 disables it).

The peer sentinel `agent.ErrAgentThinkingBlock` does NOT wrap `ErrAgentFailed`; `classifyErr` in `runner/cmd/fishhawk-runner/main.go` maps it to the `agent_api_thinking_block` err_class, but `Result.FailureCategory` stays `"A"` on the retry-exhausted path so stage-level retry and the category-A bundle signal are unaffected.

Aggregate `Result.TokensUsed` is cumulative across attempts (honest about doubled cost).

## Session resume (#4089)

The adapter carries the three pieces the runner's fix-up session resume needs (the decision, ledger and fallback live in `runner/cmd/fishhawk-runner`; see its README):

- **Capture.** `parseLine` reads the top-level `session_id` that `system.init`, `assistant` and `result` stream-json events carry; `invokeOnce` keeps the latest non-empty value on `Result.SessionID`, and `Invoke` aggregates it across thinking-block retries like `Model` (latest non-empty wins, so it names the attempt that finished). Pins: `TestParseLine_SessionID`, `TestInvoke_CapturesSessionID`.
- **Resume.** A non-empty `Invocation.ResumeSessionID` appends `--resume <id>` after the `--model`/`--effort`/`--json-schema` block and immediately before `-p <prompt>`, so the prompt is sent as the next turn of that session. Empty appends nothing, byte-identical to the pre-#4089 argv (`TestInvoke_ResumeSessionID_AppendsResumeFlag`). Print-mode sessions are saved to disk by default (the adapter passes no `--no-session-persistence`) and filed per working directory, so a resume must spawn in the session's original cwd.
- **Resume miss → `agent.ErrSessionResumeFailed`.** Probed on claude 2.1.305, `--resume <missing id>` exits 1 with no model call, prints ONE `result` event (subtype `error_during_execution`, `num_turns` 0, all-zero usage, `session_id` ECHOING the requested id, `errors: ["No conversation found with session ID: <id>"]`) and the same text on stderr. That is also the zero-token, no-model, fast-exit shape the quota arm matches, so the terminal switch checks a dedicated arm first: after the thinking-block and external-API arms, BEFORE `isQuotaUnavailable`, gated on `ResumeSessionID != "" && waitErr != nil && tokensUsed == 0 && model == ""` AND the not-found marker. `resumeNotFoundMarker` (pure) reads the marker case-insensitively (`no conversation found`) from the result's `errors[]` strings only, so an agent's prose in `result` cannot fabricate one, or from a stderr line. The arm returns outcome `session_resume_failed`, category `"A"`, and the peer sentinel (does NOT wrap `ErrAgentFailed`), with the CLI's message quoted in the reason. It is not retried in-driver; the caller re-invokes fresh.
- **The marker is a required conjunct.** A resumed spawn that dies with zero tokens WITHOUT the marker (a real quota cap) falls through to the quota and `agent_error` arms, so it keeps `ErrAgentQuotaUnavailable` and never triggers a doomed fresh re-spawn (`TestInvoke_ResumedZeroTokenExitWithoutMarker_StaysQuota`). The same probed bytes on a FRESH spawn stay quota (`TestInvoke_ResumeNotFoundShape_WithoutResume_StaysQuota`), and each remaining conjunct is isolated by `TestInvoke_ResumeNotFoundArm_RequiresNoModelCallAndFailedExit`. `TestInvoke_ResumeNotFound_ReturnsSessionResumeFailed` replays the probed bytes verbatim.
- **The echoed id is dead.** On a resume miss `Result.SessionID` is the REQUESTED id the CLI echoed, so a caller must never record a session from a `Result` whose `OK` is false.
- **Not proven offline:** whether `--resume` in stream-json print mode streams only the new turn or replays prior events. A replay would duplicate implement-era events in the fix-up trace and feed stale tool-call signatures to the per-invocation loop detector; that is checked in the live operator walk, not here.

## Over-long trace line: truncate, never interpret (#3020)

The scan loop reads the child's stream-json via the shared `agent.TraceLineReader` (see `runner/internal/agent/README.md`) instead of a `bufio.Scanner`, so a single over-long line (a large quoted diff) no longer aborts the whole pass with `bufio.Scanner: token too long`.

**INVARIANT: a truncated line is NEVER interpreted.** When `reader.Truncated()` is true the loop emits ONLY a `trace_line_truncated` event (`{original_bytes, retained_bytes, run_id, stage}`) and `continue`s — the retained bytes are handed to NOTHING: no `parseLine`, no `res.Events` append, no terminal-result/`structured_output` capture, no `out_of_tree_write` detector, no loop-detector feed, no token/turn accounting. The reason is that the retained prefix can ITSELF be valid JSON when the cap lands after a complete object with more content following on the same physical line; parsing it would fabricate a terminal result (or a plan `structured_output`, a loop signature, an out-of-tree detection), which is strictly worse than the one lost log line. There is **no prefix-salvage logic** — the whole point of the skip is that a truncated line cannot be trusted.

**Accepted consequence, deliberately not worked around:** if the agent's OWN terminal `result` line is over-cap it is dropped, so `Result.StructuredOutput` stays nil and no `result` event is derived. For the plan stage that lands in the existing missing-result handling — `runner/cmd/fishhawk-runner/main.go`'s `validatePlan(cfg.planOut)` demotes to `res.OK=false`, `FailureCategory="B"` when neither a `structured_output` nor a valid plan file is present — a visible, correctly-attributed **category-B** outcome rather than a fabricated pass. An operator reading the trace recognises the shape by a `trace_line_truncated` event immediately before the failure. The adapter itself does not synthesize a failure on a dropped result: `invokeOnce` returns `res.OK=true` on a clean child exit, and the missing-result determination is the runner's, downstream.

A genuine non-EOF read error on the stdout pipe (which truncation cannot absorb) is the reader's `Err()`; the terminal switch maps it to the peer sentinel `agent.ErrTraceStreamRead` (`err_class=trace_stream_read`, category `"A"` retained), NOT `ErrAgentFailed`.

## Prompt too large: E2BIG at `Start` (#3408)

The prompt travels as the single `-p <prompt>` argv string, so a prompt past the OS argument-size limit is refused by `cmd.Start` with `E2BIG`. `invokeOnce` classifies it — after the binary-missing arm — via `agent.IsArgListTooLong` into `agent.ErrPromptTooLarge` (`err_class=prompt_too_large`), wrapping the prompt byte count and `agent.ArgvBytes(binary + args)` so the diagnostic names how far past the limit the spawn was. No `Result` fields are set (no failure category — the agent never ran) and no event beyond `invocation_start` is emitted. The thinking-block retry loop never re-spends it: the retry keys only on the thinking-block signal. `TestInvoke_PromptTooLarge_NamedSentinel` performs a REAL spawn through `forwardingHelperCommand` (which forwards the adapter's argv, unlike the other helpers) with a 4 MiB prompt and asserts the named sentinel on the live `fork/exec` error.

Two exported TEST seams, peers of `Cmd`/`Now`: `TraceLineMaxBytes int` (0 → `agent.MaxTraceLineBytes`) substitutes the cap (16 MiB) so a test injects a small limit instead of emitting genuine >16 MiB lines; `TraceStream func(io.Reader) io.Reader` (nil → identity) substitutes the SOURCE so a test drives a genuine read error through the real adapter into the real classifier. Both are nil/zero in production, so the spawn is byte-identical.

## Model-quota-exhaustion classification (#2085)

`invokeOnce`'s terminal switch classifies a model-quota exhaustion (a usage / rate cap) as a distinct failure so the operator can tell it apart from a transient agent crash. Both otherwise collapse into a generic category-A `agent_error` / `agent exited with error: exit status 1`, so a capped account thrashes doomed auto-retries (run a75b0765: the same dispatch failed once as a ~11min/~52000-token real crash and once as a ~2s/0-token post-init exit — the cap fingerprint).

`isQuotaUnavailable(waitErr, tokensUsed, model, elapsed)` (pure, unit-tested) returns true iff the agent exited non-zero (`waitErr != nil`) having reached **no model call** — zero reported tokens (`tokensUsed == 0`) AND no model id seen (`model == ""`) — within `quotaUnavailableMaxWall` (30s) of spawn. `model == ""` is load-bearing: only `assistant`/`result` stream-json events carry a model id (`system.init` does not), so an empty model means no model turn ever started; `tokensUsed == 0` discriminates a cap-exhausted session from a genuine crash (which reports non-zero usage). The wall-clock bound is a conservative guard so a slow zero-token hang is not mislabeled a cap; `elapsed` is derived from the same fake-clock (`now`/`start`) seam the heartbeat uses, so the bound is deterministic in tests.

The arm sits **after** the thinking-block, external-API 5xx and session-resume-miss (#4089) arms and **before** the generic `agent_error` arm, so a fast zero-token exit that also carried a thinking-block marker, a `>= 500` `api_error_status`, or (on a resumed spawn) the CLI's `No conversation found` marker still classifies as those, while a failure with `tokensUsed > 0`, a model id, or `elapsed` over the bound falls through unchanged.

The peer sentinel `agent.ErrAgentQuotaUnavailable` does **not** wrap `ErrAgentFailed`; `classifyErr` in `runner/cmd/fishhawk-runner/main.go` maps it to the `agent_quota_unavailable` err_class, but `Result.FailureCategory` stays `"A"`. It is **not retried in-driver** (a retry against an unreset cap fails identically), and the stable failure-reason phrase `could not obtain model quota` is what the backend's `implementFailedNextActions` (`backend/cmd/fishhawk-mcp/next_actions.go`) reads to steer the operator to wait for the cap to reset rather than burn retry budget — a best-effort string contract across the two go.work modules (same #1548 limitation as external-API).

## Result wins over a lingering CLI (#5147)

A CLI that emits its terminal `result.success` but never exits (a lingering background task keeps it alive) used to run to the stage deadline and classify `agent timeout`, losing finished work. The first non-error terminal success (`isTerminalSuccess`: kind `result.success` without `is_error: true`) arms a grace window (`defaultResultExitGrace`, 30s; `Invoker.ResultExitGrace` is the test seam). When it expires, the runner kills the CLI's process group. The terminal switch then settles on the captured result (`case settleOnResult:`, after the budget and loop arms, before the deadline arm) only when OUR kill ended the process: the grace kill fired or the deadline did, AND `Wait` reports an exit by signal or a clean exit. A CLI that exits non-zero on its own after a success result keeps the `waitErr` arms, and a deadline with no captured success, or with an `is_error: true` result, stays `ErrTimeout`. A settle appends an `agent_result_exit_grace_kill` event (`cause` `grace_expired` or `deadline`, `grace_seconds`). The timer is stopped as soon as the scan loop ends, before the drains and `Wait`, so it never signals a reaped pid. Settling changes classification only: the committed-tree verify and policy gates still run.

The CLI runs in its own process group (`Setpgid`), and `cmd.Cancel` (the deadline) plus the grace, loop and budget kills all go through `killProcessTree` (a group `SIGKILL`, falling back to the direct child), so a grandchild holding stdout cannot keep the scan loop or `Wait` blocked. A background task that detaches into its own session is not reached; the #3663 orphan sweep (`runner/internal/procsweep`) is the backstop.

Tests: `TestInvoke_ResultSuccessThenHang_GraceKillSettlesOnResult`, `TestInvoke_ResultSuccessThenHang_DeadlineSettlesOnResult`, `TestInvoke_ResultSuccessIsErrorThenHang_StaysTimeout`, `TestInvoke_ResultSuccessThenHang_KillsProcessGroup`, `TestInvoke_ResultSuccessThenSelfExit1_TakesWaitErrArm`, `TestInvoke_BudgetKill_KillsProcessGroup`, `TestIsTerminalSuccess`.

## Sanctioned scope-amendment wait-poll bound ([#5412](https://github.com/kuhlman-labs/fishhawk/issues/5412))

The loop detector skips the prompt-mandated `Bash curl .../scope-amendments?wait=30` long-poll (`isSanctionedWaitPoll`, #1273), so that poll is never a category-A `loop_detected`. That skip is now BOUNDED: the scan loop counts CONSECUTIVE sanctioned polls, and when the count exceeds `Invoker.AmendmentWaitPollLimit` (zero or negative means `agent.DefaultAmendmentWaitPollLimit`, 30) it appends one `amendment_wait_expired` event `{count, limit, run_id, stage}`, kills the process tree and breaks the scan exactly like the loop and budget kills. The limit is derived from the backend's 900 s amendment poll window divided by the 30 s `?wait` hold, and the bound trips on poll 31, so 30 polls (the agent's whole window) still pass.

- **Reset rule.** Any other non-empty tool-call signature resets the count to zero: an agent doing real work between polls is progressing. A sanctioned poll still never feeds the loop detector, so the #1273 property is unchanged (`TestInvoke_NoLoopOnSanctionedWaitPoll` sits on exactly 30 polls and stays green at the `>` boundary).
- **It counts polls, not time.** A shorter `?wait`, or a poll the server answers at once, reaches 31 sooner. The implement-stage budget (ADR-025) stays the time backstop.
- **Terminal outcome.** `agent.ErrAmendmentWaitExpired`, a peer sentinel that does not wrap `agent.ErrAgentFailed`, with `Result.FailureCategory` left EMPTY and outcome `amendment_wait_expired`. It is not retried. The empty category keeps the runner's ADR-023 self-retry (category A or C) from firing; the runner then parks the stage for the pending amendment or stamps category C itself (see `runner/cmd/fishhawk-runner/README.md`, "Amendment-pending park").
- Only this adapter is bounded; the codex adapter's bound is follow-up [#5785](https://github.com/kuhlman-labs/fishhawk/issues/5785).

Tests: `TestInvoke_SanctionedAmendmentWaitPoll_BoundEndsWait` (31 polls, then 50 lines and a success result the bound must never reach), `_CompliantAgentNotStopped` (exactly 30), `_InterleavedWorkResets` (20 + Read + 20) and `TestInvoke_AmendmentWaitPollLimit_Seam`.

## Out-of-tree write detection (#611)

`claudecode.go` surfaces (does not block) agent writes outside the working tree.

`outOfTreeWrites(line, allowedRoots)` inspects each `assistant` stream-json line for file-writing tool calls (`fileWritingTools`: `Write`/`Edit`/`MultiEdit`/`NotebookEdit`) and returns any target not contained in `allowedRoots` = `inv.WorkingDir` + `allowedExtraDirs` (the latter is the single source of truth shared with the `--add-dir` flag so they can't drift).

Containment (`containedInAny`) resolves relative paths against the working dir, canonicalises symlinks via `resolveSymlinks` (which walks up to the deepest **existing** ancestor before `EvalSymlinks`, so a not-yet-created target and macOS's `/tmp`→`/private/tmp` symlink both resolve correctly), then judges inside-ness with `filepath.Rel`.

The scan loop appends an `out_of_tree_write` event per hit; it is **additive and fail-open** — never flips `Result.OK`, never fails the stage, never panics on an unparseable/unknown-shape line.

**Why the invocation flags are unchanged:** empirically (claude 2.1.156) no `--permission-mode` confines writes while keeping the non-interactive Bash (`go test`, `golangci-lint`, `scripts/test`) the implement stage needs — `acceptEdits`/`dontAsk` deny that Bash; `auto`/`allowedTools Bash` reopen out-of-tree writes via shell `>` redirect.

So the detector covers the Write/Edit-**tool** class (#601) only; **Bash-mediated writes are NOT caught**, and full confinement (an OS-level sandbox) is deferred to a dedicated ADR.
