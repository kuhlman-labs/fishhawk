# antigravity

Local-mode `server.PlanReviewer` adapter that shells out to the Google
Antigravity (`agy`) CLI (ADR-162 D6, #6098).

## Invocation contract (pinned against `agy 1.5.25`)

- **Flags:** `agy --print "" --input-format stream-json --output-format
  stream-json --disable-slash-commands --sandbox --json-schema <file>
  --settings <json>` plus optional `--model <model>` and `--effort <effort>`.
  `--print ""` is required (bare `--print` consumes the next flag as its
  prompt). `--mode plan` is intentionally omitted because `agy` warns that it
  has no effect when `--disable-slash-commands` is active.
- **Prompt transport:** stdin NDJSON
  (`{"event":"user","message":{"content":"<prompt>"}}\n`), avoiding `E2BIG` on
  large consolidated review prompts.
- **Structured output & usage:** prefers `result.structured_output` (falling
  back to `result.response`), reads `init.model` (falling back to
  `Config.Model`), and maps cumulative `result.usage` to `planreview.Usage`
  (`input_tokens` is cache-exclusive fresh input; `cache_read_tokens` maps to
  `CacheReadInputTokens`; `output_tokens` already includes `thinking_tokens`
  and is not double-counted).
- **Version probing:** `ProbeVersion` runs `agy --version` from an empty temp
  dir with a 10s `procgroup.Harden` timeout so `reviewers.agents[].agent_version`
  enforces semver ranges pre-dispatch (returning `"unknown"` on any probe fault).
- **Auth & environment:** child env is scrubbed via `reviewsandbox.Env` with
  `reviewsandbox.AntigravityAllow` plus operator `EnvPassthrough`, with
  `AGY_CLI_DISABLE_AUTO_UPDATE=true` forced. When `Config.APIKey` is non-empty,
  `GEMINI_API_KEY` is injected and `"modelProvider":"gemini"` is merged into
  the `--settings` JSON object.

## Grounding bound (honest `blocklist` classification)

- **Ungrounded (`treeDir == ""`):** fresh empty scratch dir, `--sandbox`, and
  `--settings` denying `command(*)` and `write_file(*)`.
- **Grounded (`treeDir != ""`):** canonicalized read-only exported tree
  (`reviewsandbox.ExportTree`), `--sandbox`, and `--settings permissions.deny`
  from `reviewsandbox.AntigravityDenyRules` (static credential-root `read_file`
  rules plus `command(*)` and `write_file(*)`). Fail closed if rule generation
  or canonicalization fails.
- **Residual:** classified as `blocklist` (defence-in-depth at the tool layer,
  **not** OS-enforced confinement). Empirically pinned on `agy 1.5.25`,
  `--sandbox` sandboxes shell commands whereas built-in `read_file` runs
  in-process, leaving paths outside the static credential-root blocklist
  readable.
