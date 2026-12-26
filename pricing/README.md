# pricing

Model-pricing tables and the community-dataset drift alarm.

The Codex estimates use OpenAI standard short-context prices and the
30-minute retention rate for cache writes. Fishhawk's own workflows default
to GPT-6.3 Astra for Codex executors and reviewers. Feature and hotfix plans use
`xhigh` effort. Their implementations, backlog grooming and Codex reviews
use `high`. Routine implementation and preview acceptance use `medium`.
Upkeep scans leave effort unset. GPT-6.2 Sol and GPT-6.1 Terra are also priced
for workflows that select them.

GPT-6.3 Astra is priced at $8 / $40 / $0.40 cache
read / $10 30-minute cache write per 1M tokens for workflows that select it
([model page](https://developers.openai.com/api/docs/models/gpt-6.3-astra)).
[OpenAI API pricing](https://developers.openai.com/api/docs/pricing)

Fishhawk uses Claude Fable 5.2 for standard Claude reviews, Opus 5.6
for the architect and Sonnet 5.6 for security. Prices below are in USD
per million tokens. Effort suffixes such as `-high` use the same rates.

| Claude model | Input | Output | Cache read | 5-minute cache write |
| --- | ---: | ---: | ---: | ---: |
| [Opus 5.6](https://platform.claude.com/docs/en/models/opus-5-6/overview) | $4 | $20 | $0.20 | $5 |
| [Sonnet 5.6](https://platform.claude.com/docs/en/models/sonnet-5-6/overview) | $2 | $10 | $0.10 | $2.50 |

## Pricing vintage and vendor sources

`pricing.AsOf` is currently **`2026-12-22`**, reconciled against published
standard paid-tier list prices.

- **Anthropic** (`claude-*`) uses [Claude API pricing](https://platform.claude.com/docs/en/about-claude/pricing)
  with a 5-minute prompt-cache TTL. Sonnet 5 and 5.5 retain their $0.20
  cache read rate per million tokens.
- **OpenAI** (`gpt-*`): OpenAI API pricing (standard short-context tier).
- **Google** (`gemini-*`): Google Gemini Developer API pricing (`ai.google.dev`
  standard paid tier). Gemini 4 families (`gemini-4-carbon`, `gemini-4-argon`,
  `gemini-4-neon`, `gemini-4-hydrogen`) use implicit context caching only at a
  95% cached-input discount (0.05x input, no separate cache-write fee) and
  include thinking tokens in output tokens (ADR-162 D2). Antigravity's
  `gemini-pro-orchestrator*` aliases map to their underlying Gemini 4 tiers
  (Carbon/Argon at $4/$20; Neon at $3/$15). Gemini 2.5 / 3 families price
  cached reads at 0.1x input with no separate cache-write fee.

## Long-context surcharge (documented, not implemented)

GPT-6.3 Astra is priced at its standard short-context base rate only; any
long-context tier is not modeled (same limitation as the surcharge below).

GPT-6 Astra bills any request whose input exceeds **272K tokens** at 2x
the input/cache rates and 1.5x the output rate, applied to the full
request. Gemini 2.5 Pro and Gemini 3 / 3.1 Pro likewise step up above
**200K input tokens** ($2.50/$15 per 1M for Gemini 2.5 Pro; $4/$18 per 1M
for Gemini 3 / 3.1 Pro). This registry prices **every** request at the base
rate, so a hypothetical over-threshold request would be under-priced by those
multipliers. Implementing the surcharge correctly needs a
per-provider-request usage split that the codex/claudecode/anthropic/antigravity
adapters do not yet report — an invocation-wide aggregate spanning
several turns cannot decide the per-request threshold.

## Price drift-check (#1335, ADR-044 decision 1)

`pricing/drift.go` — `CheckDrift(datasetJSON, sourceSHA, generatedAtUTC) (DriftReport, error)`
compares the `familyRates` table against the community **LiteLLM**
`model_prices_and_context_window.json` dataset and reports per-field
drift (input / output / cache-read / cache-write).

Report semantics:

- **Severity-banded**: ignore <2%, warn >2%, **high >10%** — the high
  band is the daily job's open-an-issue trigger.
- **Directionality**: `ours_lower` = under-billing risk; `ours_higher` =
  over-reporting.
- **Provenance**: the pinned LiteLLM SHA + generation stamp travel in
  the report.

`CheckDrift` is pure and deterministic — it takes dataset bytes and
never reads the clock or the network.

### The family→reference map

`familyToLiteLLM` is the **operator-maintained** family → reference-id
map (e.g. `claude-opus` → `claude-opus-5`).
`TestDriftReferenceMapMatchesFamilies` pins it to `familyRates` so a
family add/rename can't silently drop coverage. A missing reference
reports `no_reference` — a provenance gap, not a false drift. The alarm
compares **base** per-token rates only — it has no notion of a
long-context surcharge tier, so a vendor changing only those multipliers
is invisible to it.

### Alarm, not authority

Per ADR-044 the LiteLLM dataset is an **alarm, not authority**: the
drift check **WARNS, never fails a normal build**. This is distinct from
the internal completeness invariant `TestCost_PricesLiveModelIDs`
(every live model id priced), which stays a hard CI FAIL.

### Network/clock shell

`pricing/cmd/price-drift` is the impure wrapper: it fetches the dataset
at the **pinned** `litellmPinnedSHA` (an immutable commit, per the
AGENTS.md pin-tools rule — bump deliberately), renders the report
markdown to stdout, and emits `high_severity` / `has_findings` to
`GITHUB_OUTPUT` for the daily scheduled job (the `.github/workflows`
cron is human-led).

The `/v1/models` availability-poll half of #1335 is the already-shipped
`modeloracle.Cached` (#1341) — see the model-id-validity entry in
`docs/ARCHITECTURE.md` §10.
