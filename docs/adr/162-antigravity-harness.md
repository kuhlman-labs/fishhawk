---
id: ADR-162
title: "Antigravity (agy) harness: identity, credentials, confinement and instruction paths"
status: accepted
date: 2026-12-05
issue: https://github.com/kuhlman-labs/fishhawk/issues/6089
supersedes: []
superseded_by: []
amends: ["ADR-050"]
applies_to: []
---

# ADR-162: Antigravity (agy) harness: identity, credentials, confinement and instruction paths

## Context

Fishhawk currently supports two coding-agent harnesses as stage executors (`claude-code` and `codex`) and three backend review providers (`anthropic`, `claudecode`, `codex`). Adding Google Antigravity (`agy`) as a third coding harness crosses several boundaries that cannot be settled ad-hoc inside individual PRs:

1. **Provider identity.** Today Claude Code uses two identifiers (`claude-code` on the runner/manifest/executor and `claudecode` on reviewers/allow-lists), while Codex uses `codex` uniformly.
2. **Prompt transport & `stream-json` contract.** A live spike against `agy 1.5.25` confirmed:
   - `agy --version` emits bare `1.5.25` (semver-compatible with `spec.CheckAgentVersion`).
   - `agy --print "" --input-format stream-json --output-format stream-json --disable-slash-commands` accepts `{"event":"user","message":{"content":"<prompt>"}}` on `stdin`, avoiding OS `E2BIG` limits on large prompts.
   - `stream-json` emits `init` (`conversation_id`, `init.model` when `--model` is passed, `permission_mode`), `step_update` (`tool`, `agent_response`, `finish`), and terminal `result` (`status`, `response`, `error`, `structured_output`, `num_turns`, cumulative `usage`).
   - `result.usage` is cumulative across turns (`input_tokens` = fresh non-cached input, `cache_read_tokens` = separate cached input, `thinking_tokens` = subset of `output_tokens`).
   - `--json-schema` populates `result.structured_output` directly.
   - `--resume <missing-id>` exits `1` with `status: "ERROR"`, `error: "conversation \"<id>\" not found"`, `num_turns: 0`, and zero usage.
   - `AGY_CLI_DISABLE_AUTO_UPDATE=true` prevents mid-run auto-update drift.
3. **Credentials & environment allow-list.** `runner/internal/agentenv/agentenv.go` currently allows `ANTHROPIC_`, `OPENAI_`, `CLAUDE_` and unconditionally denies `GOOGLE_*` (even via `FISHHAWK_AGENT_ENV_*` passthrough). Meanwhile `redaction/redaction.go` has no Google/Gemini API key (`AIza...`) pattern.
4. **Sandbox & egress boundaries.** Running `agy 1.5.25` under a restricted sandbox showed that `agy` spawns an internal `language_server` subprocess and reads/writes `$HOME/.gemini/antigravity-cli/installation_id` (plus logs/state), failing at startup if blocked. `runner/internal/egressproxy/proxy.go` currently allows only `api.anthropic.com` and `api.openai.com` in `DefaultModelHosts`.
5. **Agent-instruction-path protection.** Antigravity auto-discovers `GEMINI.md` and `.agent/`, `_agents/`, `_agent/` in addition to `AGENTS.md` and `.agents/`. Leaving these outside `backend/internal/agentpaths` and `runner/internal/constraint/agentpaths.go` would allow implement diffs or grounded review trees to inject instructions into Antigravity.
6. **Grounded reviewer confinement.** `codex` provides OS-enforced read-only confinement (`confined`) while `claudecode` provides a tool-layer blocklist (`blocklist`). Antigravity's `--sandbox` / `--mode plan` posture must be empirically classified before enabling backend reviewer grounding.

## Options

- **Option A — Executor-only shim using argv prompts and host Google login only.** Minimal code, but hits `E2BIG` on large prompts, cannot run in headless CI or `acceptenv.IsolateCredentials` synthetic homes, leaves `GEMINI.md`/`.agent` unprotected, and leaves Google API keys unredacted.
- **Option B — Full Vertex/ADC + Google login + `GEMINI_API_KEY` on Day 1 by removing `GOOGLE_` from `agentenv.denyPrefix`.** Broadest auth matrix immediately, but widens `agentenv` to admit ambient cloud credentials (`GOOGLE_APPLICATION_CREDENTIALS`, GCP project tokens) into untrusted implement stages, reversing the `#2504`/`#2894` default-deny posture without a dedicated cloud-credential boundary.
- **Option C — Unified `"antigravity"` contract: stdin `stream-json` transport, `GEMINI_API_KEY` + local host login, kept `GOOGLE_*` deny, synchronized instruction-path/redaction protection, and measured reviewer grounding (recommended).** Preserves all existing Fishhawk security invariants while delivering first-class CI and local support for both executor and reviewer surfaces.

## Recommendation

Adopt **Option C** in two phases inside Epic E120: stage executor first (with full security, redaction, pricing, cross-module dispatch mirrors, and Web UI transcript rendering), followed by the backend reviewer provider once `agy --sandbox` confinement is empirically measured.

## Decision

**Accepted 2026-12-05** by the Captain (1 of 1; manual ratification path, the ADR-113 D2 verb is not yet built; approver and hashes in the ratification comment). **Option C**, i.e. D1 to D6 below. The Directions are not decided.

- **D1. Canonical provider identity & binary supply.** Use `"antigravity"` uniformly across `executor.agent`, signed bundle manifests, model allow-lists, and `reviewers.agents[].provider` (no two-name split). Default binary is `"agy"`. Runner-supply binary override is `FISHHAWK_ANTIGRAVITY_BIN` (ADR-161 D1 owner: runner supply, documented in `docs/configuration-ownership.md`). Every spawn forces `AGY_CLI_DISABLE_AUTO_UPDATE=true`.
- **D2. Prompt transport & `stream-json` contract.** Pin `agy >= 1.5.25`. Both the runner executor and backend reviewer invoke `agy` with `--print "" --input-format stream-json --output-format stream-json --disable-slash-commands` and deliver the prompt as one NDJSON line `{"event":"user","message":{"content":<prompt>}}` on `stdin` (then close `stdin`). Executor stages pass `--dangerously-skip-permissions`, optional `--model`, `--effort`, `--json-schema`, and `--resume`. Usage reads cumulative `result.usage` (last-wins): `input_tokens` = fresh non-cached input, `cache_read_tokens` = cached input, `output_tokens` = output (with `thinking_tokens` already included in `output_tokens`). Missing-conversation resume failure (`status == "ERROR"`, `num_turns == 0`, zero usage, error matching `conversation "<id>" not found`) maps to `agent.ErrSessionResumeFailed`.
- **D3. Credentials, env allow-list & secret redaction.** First-class headless/CI credential is `GEMINI_API_KEY`: denied from `agentenv` base (`denyExact`), resolved by `apiKeyForAgent("antigravity")`, and injected by the adapter via `agent.AppendEnvOverride` together with ephemeral `--settings '{"modelProvider":"gemini"}'`. When `GEMINI_API_KEY` is empty, the adapter omits `--settings` and relies on host Google Account login (local-runner posture). `agentenv.allowPrefix` admits `AGY_` and `GEMINI_` non-secret config vars; `GOOGLE_` remains unconditionally denied in `agentenv.denyPrefix`. `redaction.DefaultPatterns` adds `google-api-key` (`AIza[0-9A-Za-z\-_]{35}`).
- **D4. Acceptance isolation, egress proxy & Seatbelt confinement.** `acceptenv.HasModelCredential(base, "antigravity")` returns true when `GEMINI_API_KEY` is non-empty, enabling synthetic-home isolation; host-login-only runs degrade identically to Claude/Codex subscription logins. `egressproxy.DefaultModelHosts` admits `generativelanguage.googleapis.com` for `GEMINI_API_KEY` runs. `netsandbox` profiles permit `agy`'s internal `language_server` loopback IPC and writes under `$HOME/.gemini/antigravity-cli/`, verified by a live darwin smoke test documented in `runner/internal/netsandbox/README.md`.
- **D5. Agent instruction-path protection.** Add `GEMINI.md` to `instructionFiles` and `.agent`, `_agents`, `_agent` to `configDirs` across `backend/internal/agentpaths/agentpaths.go`, `runner/internal/constraint/agentpaths.go`, and `testdata/policy/agent-instruction-{classes,paths}.json` (alongside existing `AGENTS.md` and `.agents`).
- **D6. Backend reviewer provider & measured confinement.** Add `"antigravity"` to `reviewers.agents[].provider` in `workflow-v2.schema.json` and `backend/internal/antigravity/` (enabled via `FISHHAWKD_ENABLE_ANTIGRAVITY_REVIEWER`, binary flag `--antigravity-reviewer-binary`, ADR-161 owner: server configuration). `reviewsandbox.AntigravityAllow` admits only explicit non-wildcard variable names (`BaseAllow` + `GEMINI_API_KEY`, `AGY_CLI_DISABLE_AUTO_UPDATE`, `AGY_PROJECT`). Before enabling grounded Antigravity reviews, empirical confinement tests must classify `agy --sandbox` as `confined` (OS-enforced deny-by-default) or `blocklist` (defence-in-depth) and surface that exact classification in `fishhawk doctor`.

### Directions (out of scope here; require an amendment)
- **(a) Vertex AI / GCP ADC authentication (`GOOGLE_APPLICATION_CREDENTIALS`, `AGY_ADC_AUTH`, `GOOGLE_CLOUD_PROJECT`):** requires narrowing `agentenv.denyPrefix` for `GOOGLE_` with explicit credential-scoping controls.
- **(b) Hosted Google Account egress endpoints (`cloudcode-pa.googleapis.com`, `antigravity.google.com`, etc.) in `egressproxy.DefaultModelHosts`:** requires deciding whether acceptance stages should admit non-API-key Google Account endpoints by default or via an opt-in profile.
- **(c) Live Google/Antigravity model-list oracle fetcher in `backend/internal/modeloracle`:** model validation fails open until a dedicated fetcher is added.

## Consequences

- **Positive:** Teams using Google Antigravity (`agy`) can run governed Fishhawk plan, implement, acceptance, and review stages with structured output (`--json-schema`), stdin prompt transport (no `E2BIG`), accurate token/cache pricing, secret redaction, and Web UI transcript rendering.
- **Negative / trade-offs:** Adding `GEMINI.md` and `.agent`/`_agents`/`_agent` to the built-in `agent_instruction_paths` constraint blocks implement stages on any repo from editing those paths unless explicitly exempted via `agent_instruction_paths.writable` — consistent with `.claude`/`.codex`/`CLAUDE.md`. Vertex/ADC auth in CI awaits Direction (a).
- **Operational:** `runner/action.yml` must pin an immutable `AGY_VERSION` (never floating latest) and `docs/configuration-ownership.md` must record `FISHHAWK_ANTIGRAVITY_BIN` and `FISHHAWKD_ENABLE_ANTIGRAVITY_REVIEWER` / `--antigravity-reviewer-*`.
- **Relationships:** This record amends ADR-050: acceptance-stage credential isolation (`acceptenv.HasModelCredential`) recognizes `GEMINI_API_KEY` for `antigravity`, and `egressproxy.DefaultModelHosts` admits `generativelanguage.googleapis.com` alongside `api.anthropic.com` and `api.openai.com`.
- **Record metadata.** amends: ["ADR-050"]; supersedes: []; applies_to: []
