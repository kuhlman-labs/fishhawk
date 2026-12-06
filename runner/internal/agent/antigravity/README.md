# runner/internal/agent/antigravity

`agent.Invoker` for Google's Antigravity CLI (`agy`) (ADR-162 D1–D3, E120.3 / #6093), sibling of `runner/internal/agent/claudecode` and `runner/internal/agent/codex`.

## Invocation

Pinned against **`agy 1.5.25`**. `Invoke` spawns:

```sh
agy --print "" \
  --input-format stream-json \
  --output-format stream-json \
  --dangerously-skip-permissions \
  --disable-slash-commands \
  [--model <Model>] \
  [--effort <ReasoningEffort>] \
  [--json-schema <JSONSchema>] \
  [--resume <ResumeSessionID>] \
  [--settings '{"modelProvider":"gemini"}']
```

- **Stdin NDJSON prompt delivery (ADR-162 D2):** the prompt is marshalled as one NDJSON line `{"event":"user","message":{"content":<prompt>}}\n` and written to child `stdin`, then `stdin` is closed immediately. This avoids OS `E2BIG` argument-size limits on large prompts; `agent.IsArgListTooLong` is still classified into `agent.ErrPromptTooLarge` at `cmd.Start` for oversized `--json-schema` or wrapper arguments.
- **Auth posture (ADR-162 D3):** when `Invoker.APIKey` (`GEMINI_API_KEY`) is non-empty, `Invoke` injects `GEMINI_API_KEY` via `agent.AppendEnvOverride` and appends `--settings '{"modelProvider":"gemini"}'`. When empty, both are omitted so `agy` uses host Google Account login.
- **Environment & markers (ADR-162 D1, #3945):** child env seeds from `Invocation.BaseEnv` (or `os.Environ()` when nil), forces `AGY_CLI_DISABLE_AUTO_UPDATE=true`, overlays `GEMINI_API_KEY` (when set), layers `Invocation.Env`, and stamps `FISHHAWK_RUN_AGENT` **last**.
- **Exec wrapper:** all spawns pass through `agent.WrapArgv(inv.ExecWrapper, binary, args)` so confinement wrappers enclose the entire process tree.

## Stream-JSON contract & usage accounting (ADR-162 D2)

Reads stdout through `agent.NewTraceLineReader` (16 MiB cap). Truncated lines emit `trace_line_truncated` and are never parsed or credited; genuine non-EOF read errors map to the peer sentinel `agent.ErrTraceStreamRead` (category `"A"`).

Verified `agy 1.5.25` event shapes:

- `init` — records `conversation_id` (`Result.SessionID`) and `init.model` (`Result.Model`, falling back to `Invocation.Model` when `init.model` is omitted on a started session).
- `step_update` — captures per-step progress (`tool`, `agent_response`, `user_input`, `finish`) for heartbeats and mid-run budget enforcement.
- `result` — captures `status` (`SUCCESS` / `ERROR`), `error`, `num_turns`, `structured_output` (`Result.StructuredOutput`), and authoritative cumulative `usage` (last-wins, overwriting any running per-step counts so step updates and `result.usage` are never double-counted):
  - `input_tokens` → `Result.InputTokens` (fresh, cache-exclusive)
  - `cache_read_tokens` → `Result.CacheReadInputTokens` (separate cached input)
  - `output_tokens` → `Result.OutputTokens` (`thinking_tokens` is already a subset of `output_tokens` and is not re-added)
  - `CacheWriteInputTokens` remains `0` (Gemini 4 implicit caching has no cache-write line item).

## Session resume failure & process-group kill

- **Missing conversation (`--resume`):** when `Invocation.ResumeSessionID != ""` and `agy` emits a terminal `result` with `status: "ERROR"`, `num_turns: 0`, zero usage, and an error matching `conversation "<id>" not found`, `Invoke` returns category `"A"` with the peer sentinel `agent.ErrSessionResumeFailed` (distinct from `agent.ErrAgentFailed`, not retried in-driver).
- **Kill robustness:** `SysProcAttr{Setpgid: true}` and a custom `cmd.Cancel` send `SIGKILL` to the full process group (`-pid`) on timeout or token-budget trip so `agy`'s internal `language_server` and shell grandchildren cannot hold stdout open.

## Deferred out of MVP

Loop detection (`LoopDetector`) and out-of-tree write surfacing are deferred out of MVP, matching `runner/internal/agent/codex` (#840).
