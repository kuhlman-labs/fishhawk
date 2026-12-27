// Package pricing is the single source of truth for translating
// agent token counts into an estimated US-dollar cost.
//
// Both the runner (which stamps an estimated cost on its GenAI
// observability spans) and the backend (which rolls a per-run cost
// total and feeds the spend-alert detector) call Cost so the two
// sides can never drift to different numbers for the same usage.
//
// The table is a point-in-time snapshot keyed by model family,
// covering the Anthropic (claude-*), OpenAI (gpt-*), and Google
// (gemini-*) families in active use. Model vendors change published
// prices over time, so any
// value derived from this table is an ESTIMATE — see AsOf for the
// snapshot date. An unknown model id returns ok=false and a zero cost
// rather than a guess, so a future model the table doesn't know about
// is recorded at 0 (estimated) instead of silently mispriced or
// panicking.
package pricing

import "strings"

// AsOf is the date the price table was last reconciled against
// published vendor pricing. Surfaced alongside any rolled cost so
// consumers can label the figure as an estimate of a known vintage.
const AsOf = "2026-12-22"

// rate is the per-token price for a single model family, in US
// dollars. Vendors publish per-million-token prices; we store the
// per-token form so Cost is a plain multiply with no scaling magic
// at the call site.
//
// cacheReadPerToken / cacheWritePerToken price the prompt-cache
// portions of the input side separately (ADR-044 / #1343): a cache
// READ is the cache-served (cheaper) input, a cache WRITE is the
// cache-creation (premium) input. They are only consulted by
// CostWithCache; the flat Cost(model,in,out) path is unchanged and
// never touches them.
type rate struct {
	inputPerToken      float64
	outputPerToken     float64
	cacheReadPerToken  float64
	cacheWritePerToken float64
}

// perMillion converts a published $/1M-tokens price into the
// per-token rate stored in the table. Keeps the literals below
// readable as the numbers vendors actually publish. The cache rates
// are left zero — call perMillionCache when a family prices cache.
func perMillion(input, output float64) rate {
	return rate{
		inputPerToken:  input / 1_000_000,
		outputPerToken: output / 1_000_000,
	}
}

// perMillionCache converts published $/1M-tokens prices for all four
// dimensions — fresh input, output, cache read, cache write — into the
// per-token rates stored in the table. Used for every family in active
// use so cache-aware pricing (CostWithCache) has the read/write rates;
// perMillion stays for any family that does not price cache separately.
func perMillionCache(input, output, cacheRead, cacheWrite float64) rate {
	return rate{
		inputPerToken:      input / 1_000_000,
		outputPerToken:     output / 1_000_000,
		cacheReadPerToken:  cacheRead / 1_000_000,
		cacheWritePerToken: cacheWrite / 1_000_000,
	}
}

// familyRates maps a model-id prefix to its rate. Model ids carry a
// family + version + date suffix (e.g. "claude-opus-4-8",
// "claude-sonnet-4-6-20260201", "gpt-5.5-2026xxxx"), so we match on
// the family prefix and let every dated point release inherit the
// family price. Longest-prefix wins (see Cost) so a more specific
// key can override a broader one if a future release reprices.
//
// Prices are published vendor list prices as of AsOf, in $/1M-tokens
// (input / output / cache-read / cache-write):
//
//	Opus          5   / 25 / 0.5  / 6.25   (Anthropic 4.x + Opus 5, non-fast tier)
//	Opus 5.5/5.6  4   / 20 / 0.2  / 5      (Anthropic, non-fast tier)
//	Fable         10  / 50 / 1.0  / 12.5   (Anthropic Fable 5, premium tier)
//	Fable 5.1     10  / 50 / 0.25 / 12.5   (Anthropic, premium tier)
//	Fable 5.2     8   / 40 / 0.2  / 10     (Anthropic, premium tier)
//	Mythos 5      10  / 50 / 1.0  / 12.5   (Anthropic, Project Glasswing)
//	Mythos 5.1    10  / 50 / 0.25 / 12.5   (Anthropic, Project Glasswing)
//	Mythos 5.2    8   / 40 / 0.2  / 10     (Anthropic, Project Glasswing)
//	Sonnet        3   / 15 / 0.3  / 3.75   (Anthropic Sonnet 4.x)
//	Sonnet 5      2   / 10 / 0.2  / 2.5    (Anthropic Sonnet 5 + 5.5)
//	Sonnet 5.6    2   / 10 / 0.1  / 2.5    (Anthropic)
//	Haiku         1   / 5  / 0.1  / 1.25   (Anthropic)
//	gpt-5.5       5   / 30 / 0.5  / 5      (OpenAI standard short-context)
//	gpt-5.6-sol   5   / 30  / 0.5  / 6.25   (OpenAI 5.6 flagship)
//	gpt-5.6-terra 2   / 12  / 0.2  / 2.5    (OpenAI 5.6 balanced)
//	gpt-5.6-luna  0.2 / 1.2 / 0.02 / 0.25   (OpenAI 5.6 cost-optimized)
//	gpt-6.3-astra 8   / 40  / 0.4  / 10     (OpenAI 6.3 flagship)
//	gpt-6.2-astra 8   / 40  / 0.4  / 10     (OpenAI 6.2 flagship)
//	gpt-6.2-sol   2   / 10  / 0.1  / 2.5    (OpenAI 6.2 balanced)
//	gpt-6.1-terra 1   / 5   / 0.05 / 1.25   (OpenAI 6.1)
//	gpt-6-astra   10  / 50  / 1.0  / 12.5   (OpenAI 6 flagship)
//	gpt-6.1-sol   2   / 10  / 0.1  / 2.5    (OpenAI 6.1 near-flagship)
//	gpt-6-sol     2   / 10  / 0.2  / 2.5    (OpenAI 6, superseded by 6.1-sol)
//	gpt-6-luna    0.1 / 0.5 / 0.01 / 0.125  (OpenAI 6 cost-optimized)
//	gemini-4-carbon              4    / 20   / 0.2   / 0  (Google Gemini 4 flagship; implicit cache 0.05x)
//	gemini-4-argon               4    / 20   / 0.2   / 0  (Google Gemini 4 flagship; implicit cache 0.05x)
//	gemini-4-neon                3    / 15   / 0.15  / 0  (Google Gemini 4 balanced; implicit cache 0.05x)
//	gemini-4-hydrogen            1.5  / 7.5  / 0.075 / 0  (Google Gemini 4 fast; implicit cache 0.05x)
//	gemini-pro-orchestrator      4    / 20   / 0.2   / 0  (Antigravity Carbon/Argon orchestrator alias)
//	gemini-pro-orchestrator-neon 3    / 15   / 0.15  / 0  (Antigravity Neon orchestrator alias)
//	gemini-3.1-pro               2    / 12   / 0.2   / 0  (Google Gemini 3.1 Pro, <=200K; cache 0.1x)
//	gemini-3-pro                 2    / 12   / 0.2   / 0  (Google Gemini 3 Pro, <=200K; cache 0.1x)
//	gemini-3-flash               0.5  / 3    / 0.05  / 0  (Google Gemini 3 Flash; cache 0.1x)
//	gemini-2.5-pro               1.25 / 10   / 0.125 / 0  (Google Gemini 2.5 Pro, <=200K; cache 0.1x)
//	gemini-2.5-flash             0.3  / 2.5  / 0.03  / 0  (Google Gemini 2.5 Flash; cache 0.1x)
//
// The Anthropic cache rates are the 5-minute-TTL baseline (#1343):
// cache READ = 0.1x the family input rate, cache WRITE = 1.25x the
// family input rate — verified against the Anthropic prompt-caching
// pricing (the 1-hour-TTL 2x write tier is intentionally out of scope
// this slice). Fable follows the same convention at the premium tier
// ($10/1M input → 1.0 read / 12.5 write). Exceptions to the 0.1x READ
// rule: Fable 5.1 / Mythos 5.1 read at 0.025x ($0.25/1M), Fable 5.2 /
// Mythos 5.2 at 0.025x ($0.20/1M), Opus 5.5 and 5.6 at 0.05x ($0.20/1M),
// and Sonnet 5.6 at 0.05x ($0.10/1M). All keep the 1.25x write rate.
// The OpenAI cache READ is the
// published 90%-cached-input discount (0.1x input). gpt-5.5's cache
// WRITE is set to the input rate because that model charges no separate
// cache-write premium; the entire gpt-5.6 family (Sol / Terra / Luna)
// DID introduce the premium (1.25x input, same multiplier as Anthropic),
// so their cacheWrite carries the real rate. gpt-6-astra keeps both
// conventions: its cache READ is the published 0.1x cached-input
// discount ($1/1M against $10/1M input) and its cache WRITE the 1.25x
// premium ($12.50/1M). Either way the codex adapter maps cache writes
// to 0, so every gpt cacheWrite rate is effectively unexercised in the
// reviewer path. GPT-6.1 Terra and Sol, both GPT-6.2 tiers and GPT-6.3
// Astra use a 0.05x cache read rate and the standard 30-minute cache
// write rate (1.25x input).
// Sources: https://developers.openai.com/api/docs/pricing and
// https://developers.openai.com/api/docs/models/gpt-6.3-astra
// The GPT-6.3 Astra rate is the standard short-context base rate only; no
// long-context tier is modeled.
//
// Family-key convention: Anthropic keys are the tier stem (claude-opus,
// claude-fable) so every dated point release inherits the tier price; a
// release that REPRICES within its tier gets a longer, version-specific
// key that wins the longest-prefix lookup. Opus 5 uses the stem price,
// while 5.5 and 5.6 each need a more specific key. Sonnet 5 and 5.5
// share claude-sonnet-5. Sonnet 5.6 has a cheaper cache read.
// OpenAI keys include the full tier ID because the tiers have different
// prices. Older IDs remain available for explicit model selections.
//
// Gemini 4 models support implicit context caching only at a 95% discount
// (cache READ = 0.05x input, no separate cache-write fee, so cacheWrite = 0).
// Gemini 2.5 / 3 models price cached reads at a 90% discount (0.1x input) with
// no per-token cache-write fee. Gemini 4 output rates already include thinking
// tokens (matching agy stream-json usage, ADR-162 D2). Antigravity's
// gemini-pro-orchestrator* aliases route to the underlying Gemini 4 tiers and
// are priced at their target tier's list rate (gemini-pro-orchestrator covers
// Carbon and Argon at 4/20; gemini-pro-orchestrator-neon overrides for Neon at
// 3/15). Effort-suffixed Claude IDs inherit the Anthropic rates above.
//
// Rates are standard short-context estimates (<=272K for GPT-6 Astra; <=200K
// for Gemini 2.5 Pro and Gemini 3 / 3.1 Pro). See README.md for the
// limitations of pricing aggregated usage.
var familyRates = map[string]rate{
	"claude-opus":                  perMillionCache(5, 25, 0.5, 6.25),
	"claude-opus-5-5":              perMillionCache(4, 20, 0.2, 5),
	"claude-opus-5-6":              perMillionCache(4, 20, 0.2, 5),
	"claude-fable":                 perMillionCache(10, 50, 1, 12.5),
	"claude-fable-5-1":             perMillionCache(10, 50, 0.25, 12.5),
	"claude-fable-5-2":             perMillionCache(8, 40, 0.2, 10),
	"claude-mythos-5":              perMillionCache(10, 50, 1, 12.5),
	"claude-mythos-5-1":            perMillionCache(10, 50, 0.25, 12.5),
	"claude-mythos-5-2":            perMillionCache(8, 40, 0.2, 10),
	"claude-sonnet":                perMillionCache(3, 15, 0.3, 3.75),
	"claude-sonnet-5":              perMillionCache(2, 10, 0.2, 2.5),
	"claude-sonnet-5-6":            perMillionCache(2, 10, 0.1, 2.5),
	"claude-haiku":                 perMillionCache(1, 5, 0.1, 1.25),
	"gpt-5.5":                      perMillionCache(5, 30, 0.5, 5),
	"gpt-5.6-sol":                  perMillionCache(5, 30, 0.5, 6.25),
	"gpt-5.6-terra":                perMillionCache(2, 12, 0.2, 2.5),
	"gpt-5.6-luna":                 perMillionCache(0.2, 1.2, 0.02, 0.25),
	"gpt-6.3-astra":                perMillionCache(8, 40, 0.4, 10),
	"gpt-6.2-astra":                perMillionCache(8, 40, 0.4, 10),
	"gpt-6.2-sol":                  perMillionCache(2, 10, 0.1, 2.5),
	"gpt-6.1-terra":                perMillionCache(1, 5, 0.05, 1.25),
	"gpt-6-astra":                  perMillionCache(10, 50, 1, 12.5),
	"gpt-6-sol":                    perMillionCache(2, 10, 0.2, 2.5),
	"gpt-6.1-sol":                  perMillionCache(2, 10, 0.1, 2.5),
	"gpt-6-luna":                   perMillionCache(0.1, 0.5, 0.01, 0.125),
	"gemini-4-carbon":              perMillionCache(4, 20, 0.2, 0),
	"gemini-4-argon":               perMillionCache(4, 20, 0.2, 0),
	"gemini-4-neon":                perMillionCache(3, 15, 0.15, 0),
	"gemini-4-hydrogen":            perMillionCache(1.5, 7.5, 0.075, 0),
	"gemini-pro-orchestrator":      perMillionCache(4, 20, 0.2, 0),
	"gemini-pro-orchestrator-neon": perMillionCache(3, 15, 0.15, 0),
	"gemini-3.1-pro":               perMillionCache(2, 12, 0.2, 0),
	"gemini-3-pro":                 perMillionCache(2, 12, 0.2, 0),
	"gemini-3-flash":               perMillionCache(0.5, 3, 0.05, 0),
	"gemini-2.5-pro":               perMillionCache(1.25, 10, 0.125, 0),
	"gemini-2.5-flash":             perMillionCache(0.3, 2.5, 0.03, 0),
}

// Cost returns the estimated US-dollar cost of an invocation that
// consumed inputTokens input and outputTokens output tokens under
// the named model, plus ok=true when the model id matched a known
// family. An unknown or empty model id returns (0, false): the
// caller records the usage at zero estimated cost rather than
// guessing. Negative token counts are clamped to zero so a malformed
// usage block can never produce a negative ledger entry.
func Cost(model string, inputTokens, outputTokens int) (usd float64, ok bool) {
	r, ok := lookup(model)
	if !ok {
		return 0, false
	}
	if inputTokens < 0 {
		inputTokens = 0
	}
	if outputTokens < 0 {
		outputTokens = 0
	}
	usd = float64(inputTokens)*r.inputPerToken + float64(outputTokens)*r.outputPerToken
	return usd, true
}

// CostWithCache returns the estimated US-dollar cost of an invocation
// that consumed freshInput fresh (cache-exclusive) input tokens,
// cacheRead cache-served input tokens, cacheWrite cache-creation input
// tokens, and output output tokens under the named model, plus ok=true
// when the model id matched a known family (ADR-044 / #1343).
//
// It prices fresh input and output exactly as Cost — so
// CostWithCache(model, in, 0, 0, out) reduces to Cost(model, in, out) —
// and adds the cache portions at the family's separate cache-read and
// cache-write rates. An unknown or empty model id returns (0, false),
// the same fail-open contract as Cost. Each count is clamped at zero so
// a malformed usage block can never produce a negative ledger entry.
func CostWithCache(model string, freshInput, cacheRead, cacheWrite, output int) (usd float64, ok bool) {
	r, ok := lookup(model)
	if !ok {
		return 0, false
	}
	if freshInput < 0 {
		freshInput = 0
	}
	if cacheRead < 0 {
		cacheRead = 0
	}
	if cacheWrite < 0 {
		cacheWrite = 0
	}
	if output < 0 {
		output = 0
	}
	usd = float64(freshInput)*r.inputPerToken +
		float64(cacheRead)*r.cacheReadPerToken +
		float64(cacheWrite)*r.cacheWritePerToken +
		float64(output)*r.outputPerToken
	return usd, true
}

// lookup resolves a model id to its rate by longest matching family
// prefix. Exact-length prefix ties can't happen (map keys are
// distinct), so the only ambiguity is nesting — handled by keeping
// the longest matching key.
func lookup(model string) (rate, bool) {
	var (
		best    rate
		bestLen = -1
	)
	for prefix, r := range familyRates {
		if strings.HasPrefix(model, prefix) && len(prefix) > bestLen {
			best, bestLen = r, len(prefix)
		}
	}
	if bestLen < 0 {
		return rate{}, false
	}
	return best, true
}
