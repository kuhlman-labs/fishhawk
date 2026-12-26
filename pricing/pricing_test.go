package pricing

import (
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func approx(t *testing.T, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-12 {
		t.Errorf("usd = %v, want %v", got, want)
	}
}

func TestCost_KnownTiers(t *testing.T) {
	tests := []struct {
		name          string
		model         string
		input, output int
		want          float64
	}{
		{
			name:   "opus exact family id",
			model:  "claude-opus-4-8",
			input:  1_000_000,
			output: 1_000_000,
			want:   5 + 25, // $5 input + $25 output per 1M
		},
		{
			name:   "sonnet dated point release inherits family rate",
			model:  "claude-sonnet-4-6-20260201",
			input:  2_000_000,
			output: 1_000_000,
			want:   2*3 + 1*15,
		},
		{
			name:   "haiku fractional",
			model:  "claude-haiku-4-5",
			input:  500_000,
			output: 250_000,
			want:   0.5*1 + 0.25*5,
		},
		{
			name:   "gpt-5.5 exact family id",
			model:  "gpt-5.5",
			input:  1_000_000,
			output: 1_000_000,
			want:   5 + 30, // $5 input + $30 output per 1M
		},
		{
			name:   "gpt-5.5 dated point release inherits family rate",
			model:  "gpt-5.5-20260601",
			input:  2_000_000,
			output: 1_000_000,
			want:   2*5 + 1*30,
		},
		{
			name:   "fable premium tier",
			model:  "claude-fable-5",
			input:  1_000_000,
			output: 1_000_000,
			want:   10 + 50, // $10 input + $50 output per 1M
		},
		{
			name:   "gpt-5.6-sol flagship tier",
			model:  "gpt-5.6-sol",
			input:  1_000_000,
			output: 1_000_000,
			want:   5 + 30, // $5 input + $30 output per 1M
		},
		{
			name:   "gpt-5.6-terra mid tier",
			model:  "gpt-5.6-terra",
			input:  1_000_000,
			output: 1_000_000,
			want:   2 + 12, // $2 input + $12 output per 1M
		},
		{
			name:   "gpt-5.6-luna cost-optimized tier",
			model:  "gpt-5.6-luna",
			input:  1_000_000,
			output: 1_000_000,
			want:   0.2 + 1.2, // $0.20 input + $1.20 output per 1M
		},
		{
			name:   "gpt-6.1-sol near-flagship tier",
			model:  "gpt-6.1-sol",
			input:  1_000_000,
			output: 1_000_000,
			want:   2 + 10,
		},
		{
			name:   "gpt-6-sol tier",
			model:  "gpt-6-sol",
			input:  1_000_000,
			output: 1_000_000,
			want:   2 + 10,
		},
		{
			name:   "gpt-6-luna cost-optimized tier",
			model:  "gpt-6-luna",
			input:  1_000_000,
			output: 1_000_000,
			want:   0.1 + 0.5,
		},
		{
			name:   "gpt-6.3-astra exact family id",
			model:  "gpt-6.3-astra",
			input:  1_000_000,
			output: 1_000_000,
			want:   8 + 40, // $8 input + $40 output per 1M
		},
		{
			name:   "gpt-6.3-astra dated point release inherits family rate",
			model:  "gpt-6.3-astra-20261211",
			input:  2_000_000,
			output: 1_000_000,
			want:   2*8 + 1*40,
		},
		{
			name:   "gpt-6-astra exact family id",
			model:  "gpt-6-astra",
			input:  1_000_000,
			output: 1_000_000,
			want:   10 + 50, // $10 input + $50 output per 1M
		},
		{
			name:   "gpt-6-astra dated point release inherits family rate",
			model:  "gpt-6-astra-20260901",
			input:  2_000_000,
			output: 1_000_000,
			want:   2*10 + 1*50,
		},
		{
			name:   "opus 5.5 reprices below the opus stem",
			model:  "claude-opus-5-5",
			input:  1_000_000,
			output: 1_000_000,
			want:   4 + 20, // $4 input + $20 output per 1M
		},
		{
			name:   "opus 5 keeps the opus stem price",
			model:  "claude-opus-5",
			input:  1_000_000,
			output: 1_000_000,
			want:   5 + 25,
		},
		{
			name:   "fable 5.1 premium tier",
			model:  "claude-fable-5-1",
			input:  1_000_000,
			output: 1_000_000,
			want:   10 + 50,
		},
		{
			name:   "mythos 5.1 premium tier",
			model:  "claude-mythos-5-1",
			input:  1_000_000,
			output: 1_000_000,
			want:   10 + 50,
		},
		{
			name:   "fable 5.2 reprices below the fable stem",
			model:  "claude-fable-5-2",
			input:  1_000_000,
			output: 1_000_000,
			want:   8 + 40, // $8 input + $40 output per 1M
		},
		{
			name:   "mythos 5.2 reprices below the mythos 5 key",
			model:  "claude-mythos-5-2",
			input:  1_000_000,
			output: 1_000_000,
			want:   8 + 40,
		},
		{
			name:   "sonnet 5 reprices below the sonnet stem",
			model:  "claude-sonnet-5",
			input:  1_000_000,
			output: 1_000_000,
			want:   2 + 10, // $2 input + $10 output per 1M
		},
		{
			name:   "sonnet 5.5 inherits the sonnet 5 price",
			model:  "claude-sonnet-5-5",
			input:  1_000_000,
			output: 1_000_000,
			want:   2 + 10,
		},
		{
			name:   "agy opus 5.5 effort-suffixed inherits opus 5.5 price",
			model:  "claude-opus-5-5-high",
			input:  1_000_000,
			output: 1_000_000,
			want:   4 + 20,
		},
		{
			name:   "agy sonnet 5.5 effort-suffixed inherits sonnet 5 price",
			model:  "claude-sonnet-5-5-medium",
			input:  1_000_000,
			output: 1_000_000,
			want:   2 + 10,
		},
		{
			name:   "gemini 4 neon exact family id",
			model:  "gemini-4-neon",
			input:  1_000_000,
			output: 1_000_000,
			want:   3 + 15,
		},
		{
			name:   "gemini 4 neon effort-suffixed",
			model:  "gemini-4-neon-high",
			input:  2_000_000,
			output: 1_000_000,
			want:   2*3 + 1*15,
		},
		{
			name:   "gemini 4 carbon effort-suffixed",
			model:  "gemini-4-carbon-low",
			input:  1_000_000,
			output: 1_000_000,
			want:   4 + 20,
		},
		{
			name:   "gemini 4 argon exact family id",
			model:  "gemini-4-argon",
			input:  1_000_000,
			output: 1_000_000,
			want:   4 + 20,
		},
		{
			name:   "gemini 4 hydrogen effort-suffixed",
			model:  "gemini-4-hydrogen-xhigh",
			input:  1_000_000,
			output: 1_000_000,
			want:   1.5 + 7.5,
		},
		{
			name:   "gemini pro orchestrator carbon alias",
			model:  "gemini-pro-orchestrator",
			input:  1_000_000,
			output: 1_000_000,
			want:   4 + 20,
		},
		{
			name:   "gemini pro orchestrator argon alias inherits orchestrator price",
			model:  "gemini-pro-orchestrator-argon",
			input:  1_000_000,
			output: 1_000_000,
			want:   4 + 20,
		},
		{
			name:   "gemini pro orchestrator neon longest-prefix override",
			model:  "gemini-pro-orchestrator-neon",
			input:  1_000_000,
			output: 1_000_000,
			want:   3 + 15,
		},
		{
			name:   "gemini 3.1 pro preview via GEMINI_API_KEY",
			model:  "gemini-3.1-pro-preview",
			input:  1_000_000,
			output: 1_000_000,
			want:   2 + 12,
		},
		{
			name:   "gemini 3 pro via GEMINI_API_KEY",
			model:  "gemini-3-pro",
			input:  1_000_000,
			output: 1_000_000,
			want:   2 + 12,
		},
		{
			name:   "gemini 3 flash preview via GEMINI_API_KEY",
			model:  "gemini-3-flash-preview",
			input:  1_000_000,
			output: 1_000_000,
			want:   0.5 + 3,
		},
		{
			name:   "gemini 2.5 pro via GEMINI_API_KEY",
			model:  "gemini-2.5-pro",
			input:  1_000_000,
			output: 1_000_000,
			want:   1.25 + 10,
		},
		{
			name:   "gemini 2.5 flash via GEMINI_API_KEY",
			model:  "gemini-2.5-flash",
			input:  1_000_000,
			output: 1_000_000,
			want:   0.3 + 2.5,
		},
		{
			name:   "zero usage is zero cost",
			model:  "claude-opus-4-8",
			input:  0,
			output: 0,
			want:   0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Cost(tc.model, tc.input, tc.output)
			if !ok {
				t.Fatalf("ok = false for known model %q", tc.model)
			}
			approx(t, got, tc.want)
		})
	}
}

// TestCost_PricesLiveModelIDs is the drift guard: every model id the
// product actually dispatches today must price (ok==true), so a live
// model the table never covers fails CI here. This list also exercises
// previous selections. TestLiveModelIDs_CoverWorkflowPinnedModels checks
// the actual workflow pins independently.
func TestCost_PricesLiveModelIDs(t *testing.T) {
	live := []string{
		"claude-opus-4-8",
		"claude-opus-5",
		"claude-opus-5-5",
		"claude-opus-5-6",
		"claude-fable-5",
		"claude-fable-5-1",
		"claude-fable-5-2",
		"claude-mythos-5-2",
		"claude-sonnet-4-6",
		"claude-sonnet-5",
		"claude-sonnet-5-5",
		"claude-sonnet-5-6",
		"claude-haiku-4-5",
		"gpt-5.5",
		"gpt-5.6-terra",
		"gpt-6-astra",
		"gpt-6.1-sol",
		"gpt-6.3-astra",
		"gpt-6.2-astra",
		"gpt-6.2-sol",
		"gpt-6.1-terra",
		"gemini-4-neon-high",
		"gemini-4-neon-xhigh",
		"gemini-4-neon-medium",
		"gemini-4-neon-low",
		"gemini-4-carbon-high",
		"gemini-4-carbon-medium",
		"gemini-4-carbon-low",
		"gemini-4-hydrogen-high",
		"gemini-4-hydrogen-xhigh",
		"gemini-4-hydrogen-medium",
		"gemini-4-hydrogen-low",
		"gemini-pro-orchestrator-neon",
		"gemini-pro-orchestrator",
		"gemini-pro-orchestrator-argon",
		"claude-opus-5-5-low",
		"claude-opus-5-5-medium",
		"claude-opus-5-5-high",
		"claude-sonnet-5-5-low",
		"claude-sonnet-5-5-medium",
		"claude-sonnet-5-5-high",
	}
	for _, model := range live {
		if _, ok := Cost(model, 1, 1); !ok {
			t.Errorf("Cost(%q) ok = false, want true — live model id is unpriced", model)
		}
	}
}

func TestCost_UnknownModel(t *testing.T) {
	for _, model := range []string{"", "gpt-4o", "llama-3", "claude"} {
		got, ok := Cost(model, 1000, 1000)
		if ok {
			t.Errorf("Cost(%q) ok = true, want false", model)
		}
		if got != 0 {
			t.Errorf("Cost(%q) usd = %v, want 0 for unknown model", model, got)
		}
	}
}

func TestCost_NegativeTokensClamped(t *testing.T) {
	for _, model := range []string{"claude-opus-4-8", "gpt-6-astra"} {
		got, ok := Cost(model, -100, -100)
		if !ok {
			t.Fatalf("Cost(%q) ok = false for known model", model)
		}
		if got != 0 {
			t.Errorf("Cost(%q) usd = %v, want 0 (negative tokens clamped)", model, got)
		}
	}
}

// TestCacheRates_Multipliers is the values/drift guard for the cache-aware
// rates (#1343): a wrong constant fails CI here rather than silently
// mispricing cached tokens. Most Anthropic families price cache READ at 0.1x
// the family input rate and cache WRITE at 1.25x the family input rate (the
// 5-minute-TTL baseline), verified against the Anthropic prompt-caching
// pricing. gpt-5.5 prices cache READ at OpenAI's published cached-input
// discount ($0.50/1M = 0.1x its $5/1M input rate) and cache WRITE at the
// input rate (no separate write premium).
func TestCacheRates_Multipliers(t *testing.T) {
	tests := []struct {
		family             string
		wantReadMultiplier float64 // cacheReadPerToken / inputPerToken
		wantWritePerToken  float64 // absolute, $/token
		wantReadPerToken   float64 // absolute, $/token
	}{
		// Anthropic: read = 0.1x input, write = 1.25x input.
		{family: "claude-opus", wantReadMultiplier: 0.1, wantReadPerToken: 0.5 / 1_000_000, wantWritePerToken: 6.25 / 1_000_000},
		{family: "claude-fable", wantReadMultiplier: 0.1, wantReadPerToken: 1.0 / 1_000_000, wantWritePerToken: 12.5 / 1_000_000},
		{family: "claude-sonnet", wantReadMultiplier: 0.1, wantReadPerToken: 0.3 / 1_000_000, wantWritePerToken: 3.75 / 1_000_000},
		{family: "claude-haiku", wantReadMultiplier: 0.1, wantReadPerToken: 0.1 / 1_000_000, wantWritePerToken: 1.25 / 1_000_000},
		{family: "claude-sonnet-5", wantReadMultiplier: 0.1, wantReadPerToken: 0.2 / 1_000_000, wantWritePerToken: 2.5 / 1_000_000},
		{family: "claude-mythos-5", wantReadMultiplier: 0.1, wantReadPerToken: 1.0 / 1_000_000, wantWritePerToken: 12.5 / 1_000_000},
		// Discounted reads still carry the standard 1.25x write rate.
		{family: "claude-opus-5-5", wantReadMultiplier: 0.05, wantReadPerToken: 0.2 / 1_000_000, wantWritePerToken: 5.0 / 1_000_000},
		{family: "claude-opus-5-6", wantReadMultiplier: 0.05, wantReadPerToken: 0.2 / 1_000_000, wantWritePerToken: 5.0 / 1_000_000},
		{family: "claude-sonnet-5-6", wantReadMultiplier: 0.05, wantReadPerToken: 0.1 / 1_000_000, wantWritePerToken: 2.5 / 1_000_000},
		{family: "claude-fable-5-1", wantReadMultiplier: 0.025, wantReadPerToken: 0.25 / 1_000_000, wantWritePerToken: 12.5 / 1_000_000},
		{family: "claude-mythos-5-1", wantReadMultiplier: 0.025, wantReadPerToken: 0.25 / 1_000_000, wantWritePerToken: 12.5 / 1_000_000},
		{family: "claude-fable-5-2", wantReadMultiplier: 0.025, wantReadPerToken: 0.2 / 1_000_000, wantWritePerToken: 10.0 / 1_000_000},
		{family: "claude-mythos-5-2", wantReadMultiplier: 0.025, wantReadPerToken: 0.2 / 1_000_000, wantWritePerToken: 10.0 / 1_000_000},
		// gpt-5.5: read = $0.50/1M (0.1x input), write = input rate ($5/1M).
		{family: "gpt-5.5", wantReadMultiplier: 0.1, wantReadPerToken: 0.5 / 1_000_000, wantWritePerToken: 5.0 / 1_000_000},
		// gpt-5.6 tiers: read = 0.1x input, write = 1.25x input (the 5.6 premium).
		{family: "gpt-5.6-sol", wantReadMultiplier: 0.1, wantReadPerToken: 0.5 / 1_000_000, wantWritePerToken: 6.25 / 1_000_000},
		{family: "gpt-5.6-terra", wantReadMultiplier: 0.1, wantReadPerToken: 0.2 / 1_000_000, wantWritePerToken: 2.5 / 1_000_000},
		{family: "gpt-5.6-luna", wantReadMultiplier: 0.1, wantReadPerToken: 0.02 / 1_000_000, wantWritePerToken: 0.25 / 1_000_000},
		// gpt-6 tiers: read = 0.1x input except gpt-6.1-sol (0.05x); write = 1.25x.
		{family: "gpt-6-sol", wantReadMultiplier: 0.1, wantReadPerToken: 0.2 / 1_000_000, wantWritePerToken: 2.5 / 1_000_000},
		{family: "gpt-6.1-sol", wantReadMultiplier: 0.05, wantReadPerToken: 0.1 / 1_000_000, wantWritePerToken: 2.5 / 1_000_000},
		{family: "gpt-6-luna", wantReadMultiplier: 0.1, wantReadPerToken: 0.01 / 1_000_000, wantWritePerToken: 0.125 / 1_000_000},
		// gpt-6.3-astra: read = $0.40/1M (0.05x its $8/1M input), write = $10/1M (1.25x).
		{family: "gpt-6.3-astra", wantReadMultiplier: 0.05, wantReadPerToken: 0.4 / 1_000_000, wantWritePerToken: 10.0 / 1_000_000},
		// gpt-6-astra: read = $1/1M (0.1x its $10/1M input), write = $12.50/1M (1.25x).
		{family: "gpt-6-astra", wantReadMultiplier: 0.1, wantReadPerToken: 1.0 / 1_000_000, wantWritePerToken: 12.5 / 1_000_000},
		// Gemini 4 & orchestrator aliases: implicit caching at 0.05x input, no cache-write fee.
		{family: "gemini-4-carbon", wantReadMultiplier: 0.05, wantReadPerToken: 0.2 / 1_000_000, wantWritePerToken: 0},
		{family: "gemini-4-argon", wantReadMultiplier: 0.05, wantReadPerToken: 0.2 / 1_000_000, wantWritePerToken: 0},
		{family: "gemini-4-neon", wantReadMultiplier: 0.05, wantReadPerToken: 0.15 / 1_000_000, wantWritePerToken: 0},
		{family: "gemini-4-hydrogen", wantReadMultiplier: 0.05, wantReadPerToken: 0.075 / 1_000_000, wantWritePerToken: 0},
		{family: "gemini-pro-orchestrator", wantReadMultiplier: 0.05, wantReadPerToken: 0.2 / 1_000_000, wantWritePerToken: 0},
		{family: "gemini-pro-orchestrator-neon", wantReadMultiplier: 0.05, wantReadPerToken: 0.15 / 1_000_000, wantWritePerToken: 0},
		// Gemini 2.5 / 3: cached read at 0.1x input, no separate cache-write fee.
		{family: "gemini-3.1-pro", wantReadMultiplier: 0.1, wantReadPerToken: 0.2 / 1_000_000, wantWritePerToken: 0},
		{family: "gemini-3-pro", wantReadMultiplier: 0.1, wantReadPerToken: 0.2 / 1_000_000, wantWritePerToken: 0},
		{family: "gemini-3-flash", wantReadMultiplier: 0.1, wantReadPerToken: 0.05 / 1_000_000, wantWritePerToken: 0},
		{family: "gemini-2.5-pro", wantReadMultiplier: 0.1, wantReadPerToken: 0.125 / 1_000_000, wantWritePerToken: 0},
		{family: "gemini-2.5-flash", wantReadMultiplier: 0.1, wantReadPerToken: 0.03 / 1_000_000, wantWritePerToken: 0},
	}
	for _, tc := range tests {
		t.Run(tc.family, func(t *testing.T) {
			r, ok := familyRates[tc.family]
			if !ok {
				t.Fatalf("family %q absent from familyRates", tc.family)
			}
			approx(t, r.cacheReadPerToken, tc.wantReadPerToken)
			approx(t, r.cacheWritePerToken, tc.wantWritePerToken)
			// Cross-check the read multiplier against the family input rate so a
			// future input-rate change must move the cache-read rate in lockstep.
			approx(t, r.cacheReadPerToken, tc.wantReadMultiplier*r.inputPerToken)
		})
	}
	// Anthropic write is 1.25x input; pin the multiplier directly too.
	// The whole gpt-5.6 family and gpt-6-astra carry the same 1.25x write
	// premium (unlike gpt-5.5).
	for _, family := range []string{"claude-opus", "claude-opus-5-5", "claude-opus-5-6", "claude-fable", "claude-fable-5-1", "claude-fable-5-2", "claude-mythos-5", "claude-mythos-5-1", "claude-mythos-5-2", "claude-sonnet", "claude-sonnet-5", "claude-sonnet-5-6", "claude-haiku", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna", "gpt-6-astra", "gpt-6.3-astra", "gpt-6-sol", "gpt-6.1-sol", "gpt-6-luna"} {
		r := familyRates[family]
		approx(t, r.cacheWritePerToken, 1.25*r.inputPerToken)
	}
}

// TestCostWithCache_ReducesToCost pins the back-compat invariant (#1343):
// CostWithCache(model, in, 0, 0, out) must equal Cost(model, in, out) exactly
// for every live model id, so a non-cache-aware caller routed through the new
// entry point is unaffected.
func TestCostWithCache_ReducesToCost(t *testing.T) {
	for _, model := range []string{"claude-opus-4-8", "claude-opus-5-5", "claude-opus-5-6", "claude-fable-5", "claude-fable-5-1", "claude-fable-5-2", "claude-sonnet-4-6", "claude-sonnet-5-5", "claude-sonnet-5-6", "claude-haiku-4-5", "gpt-5.5", "gpt-5.6-terra", "gpt-6-astra", "gpt-6.3-astra", "gemini-4-neon-high", "gemini-4-carbon-low", "gemini-4-hydrogen-medium", "gemini-pro-orchestrator-neon", "gemini-2.5-pro"} {
		t.Run(model, func(t *testing.T) {
			wantUSD, wantOK := Cost(model, 1_234_567, 89_012)
			gotUSD, gotOK := CostWithCache(model, 1_234_567, 0, 0, 89_012)
			if gotOK != wantOK {
				t.Fatalf("CostWithCache ok = %v, want %v (must match Cost)", gotOK, wantOK)
			}
			approx(t, gotUSD, wantUSD)
		})
	}
}

// TestCostWithCache_PricesAllFour asserts the cache-aware total sums fresh
// input, cache read, cache write, and output each at their own rate.
func TestCostWithCache_PricesAllFour(t *testing.T) {
	// opus: input 5, output 25, cacheRead 0.5, cacheWrite 6.25 per 1M.
	got, ok := CostWithCache("claude-opus-4-8", 1_000_000, 1_000_000, 1_000_000, 1_000_000)
	if !ok {
		t.Fatal("ok = false for known model")
	}
	approx(t, got, 5+0.5+6.25+25)

	// astra: input 10, output 50, cacheRead 1, cacheWrite 12.5 per 1M.
	got, ok = CostWithCache("gpt-6-astra", 1_000_000, 1_000_000, 1_000_000, 1_000_000)
	if !ok {
		t.Fatal("ok = false for known model gpt-6-astra")
	}
	approx(t, got, 10+1+12.5+50) // = 73.5

	// gemini-4-neon-high: fresh input 3, cacheRead 0.15, cacheWrite 0, output 15 per 1M.
	// Matches agy stream-json cumulative usage where input_tokens is fresh and
	// cache_read_tokens is reported separately (ADR-162 D2).
	got, ok = CostWithCache("gemini-4-neon-high", 1_000_000, 2_000_000, 0, 500_000)
	if !ok {
		t.Fatal("ok = false for known model gemini-4-neon-high")
	}
	approx(t, got, 3+2*0.15+0.5*15) // = 10.8
}

// costOneDimension prices 1M tokens in exactly ONE of the four
// CostWithCache dimensions (0 fresh, 1 cache read, 2 cache write, 3 output),
// so each published rate is observable on its own.
func costOneDimension(model string, dim int) (float64, bool) {
	var args [4]int
	args[dim] = 1_000_000
	return CostWithCache(model, args[0], args[1], args[2], args[3])
}

func TestCostWithCache_Claude56Rates(t *testing.T) {
	for _, tc := range []struct {
		model string
		want  [4]float64 // fresh, cache read, 5-minute cache write, output per 1M
	}{
		{"claude-opus-5-6", [4]float64{4, 0.20, 5, 20}},
		{"claude-sonnet-5-6", [4]float64{2, 0.10, 2.50, 10}},
		{"claude-opus-5-5", [4]float64{4, 0.20, 5, 20}},
		{"claude-sonnet-5-5", [4]float64{2, 0.20, 2.50, 10}},
	} {
		for _, model := range []string{tc.model, tc.model + "-high"} {
			t.Run(model, func(t *testing.T) {
				for dim, want := range tc.want {
					got, ok := costOneDimension(model, dim)
					if !ok {
						t.Fatal("model is unpriced")
					}
					approx(t, got, want)
				}
			})
		}
	}
}

// TestCostWithCache_GPT63AstraRatesIndividually pins each of the four
// published GPT-6.3 Astra standard short-context rates in isolation, so a
// wrong single rate cannot be hidden by the sum of the others.
func TestCostWithCache_GPT63AstraRatesIndividually(t *testing.T) {
	tests := []struct {
		name string
		dim  int
		want float64
	}{
		{"fresh input", 0, 8},
		{"cache read", 1, 0.4},
		{"cache write", 2, 10},
		{"output", 3, 40},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := costOneDimension("gpt-6.3-astra", tc.dim)
			if !ok {
				t.Fatal("ok = false for gpt-6.3-astra, want priced")
			}
			approx(t, got, tc.want)
		})
	}
}

// TestCost_GPT62StillResolves is the regression guard for the GPT-6.2 tiers:
// adding the 6.3 key must not change how 6.2 ids price. GPT-6.2 Astra's price
// equals GPT-6.3 Astra's, so it is asserted by observable cost; GPT-6.2 Sol
// has its own rates and additionally resolves to its own family entry.
func TestCost_GPT62StillResolves(t *testing.T) {
	tests := []struct {
		model string
		want  [4]float64 // fresh, cache read, cache write, output per 1M
	}{
		{"gpt-6.2-astra", [4]float64{8, 0.4, 10, 40}},
		{"gpt-6.2-astra-20261205", [4]float64{8, 0.4, 10, 40}},
		{"gpt-6.2-sol", [4]float64{2, 0.1, 2.5, 10}},
	}
	for _, tc := range tests {
		for dim, want := range tc.want {
			got, ok := costOneDimension(tc.model, dim)
			if !ok {
				t.Fatalf("%s dim %d: ok = false, want priced", tc.model, dim)
			}
			if math.Abs(got-want) > 1e-12 {
				t.Errorf("%s dim %d: usd = %v, want %v", tc.model, dim, got, want)
			}
		}
	}
	r, ok := lookup("gpt-6.2-sol")
	if !ok {
		t.Fatal("gpt-6.2-sol not found")
	}
	if r != familyRates["gpt-6.2-sol"] {
		t.Errorf("gpt-6.2-sol resolved rate = %+v, want the gpt-6.2-sol family rate", r)
	}
	if r == familyRates["gpt-6.3-astra"] {
		t.Errorf("gpt-6.2-sol resolved to the gpt-6.3-astra rate %+v", r)
	}
}

// TestCost_GPT63UnpublishedSiblingsUnpriced pins the full-tier-ID key
// convention: only gpt-6.3-astra is published, so unpublished GPT-6.3
// siblings and the bare family id stay unpriced rather than inheriting the
// Astra flagship rate through a broader prefix.
func TestCost_GPT63UnpublishedSiblingsUnpriced(t *testing.T) {
	for _, model := range []string{"gpt-6.3", "gpt-6.3-sol", "gpt-6.3-terra", "gpt-6.3-luna", "gpt-6.3-mini"} {
		t.Run(model, func(t *testing.T) {
			if got, ok := Cost(model, 1_000_000, 1_000_000); ok || got != 0 {
				t.Errorf("Cost(%q) = (%v, %v), want (0, false)", model, got, ok)
			}
			if got, ok := CostWithCache(model, 1_000_000, 1_000_000, 1_000_000, 1_000_000); ok || got != 0 {
				t.Errorf("CostWithCache(%q) = (%v, %v), want (0, false)", model, got, ok)
			}
		})
	}
}

// Keep the table and README in sync with the latest priced release.
func TestAsOf_VintageCoversClaude56(t *testing.T) {
	asOf, err := time.Parse("2006-01-02", AsOf)
	if err != nil {
		t.Fatalf("AsOf %q is not a 2006-01-02 date: %v", AsOf, err)
	}
	release := time.Date(2026, time.December, 21, 0, 0, 0, 0, time.UTC)
	if asOf.Before(release) {
		t.Errorf("AsOf %s predates the Claude 5.6 release %s the table prices", AsOf, release.Format("2006-01-02"))
	}
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	want := "`pricing.AsOf` is currently **`" + AsOf + "`**"
	if !strings.Contains(string(readme), want) {
		t.Errorf("README.md does not state %q — update the vintage line when AsOf moves", want)
	}
}

// TestCostWithCache_NegativeClamped pins the per-arg defensive clamp: each of
// the four counts is clamped to 0 independently, so a malformed usage block in
// any single field can never produce a negative ledger entry.
func TestCostWithCache_NegativeClamped(t *testing.T) {
	cases := []struct {
		name                                 string
		fresh, cacheRead, cacheWrite, output int
	}{
		{"negative fresh", -1_000_000, 1_000_000, 1_000_000, 1_000_000},
		{"negative cacheRead", 1_000_000, -1_000_000, 1_000_000, 1_000_000},
		{"negative cacheWrite", 1_000_000, 1_000_000, -1_000_000, 1_000_000},
		{"negative output", 1_000_000, 1_000_000, 1_000_000, -1_000_000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := CostWithCache("claude-opus-4-8", tc.fresh, tc.cacheRead, tc.cacheWrite, tc.output)
			if !ok {
				t.Fatal("ok = false for known model")
			}
			// The one negative arg contributes 0; the other three (each 1M) price
			// at their own rate. Equivalent to CostWithCache with the negative arg
			// replaced by 0.
			want, _ := CostWithCache("claude-opus-4-8", max0(tc.fresh), max0(tc.cacheRead), max0(tc.cacheWrite), max0(tc.output))
			approx(t, got, want)
			if got < 0 {
				t.Errorf("usd = %v, want >= 0 (negative count must clamp)", got)
			}
		})
	}
	// All-negative degrades to exactly 0.
	got, ok := CostWithCache("claude-opus-4-8", -1, -1, -1, -1)
	if !ok {
		t.Fatal("ok = false for known model")
	}
	if got != 0 {
		t.Errorf("usd = %v, want 0 (all counts negative → clamped to 0)", got)
	}
}

func max0(n int) int {
	if n < 0 {
		return 0
	}
	return n
}

// TestCostWithCache_UnknownModel pins the fail-open contract: an unknown or
// empty model id returns (0, false), matching Cost.
func TestCostWithCache_UnknownModel(t *testing.T) {
	for _, model := range []string{"", "gpt-4o", "llama-3", "claude"} {
		got, ok := CostWithCache(model, 1000, 1000, 1000, 1000)
		if ok {
			t.Errorf("CostWithCache(%q) ok = true, want false", model)
		}
		if got != 0 {
			t.Errorf("CostWithCache(%q) usd = %v, want 0 for unknown model", model, got)
		}
	}
}

// workflowPinnedModels reads the workflow spec at path as TEXT and
// scrapes every `model: <id>` declaration. Deliberately not a YAML
// parse and not a spec-package import: the pricing module is standalone
// and must not gain a dependency on backend/internal/spec or a yaml
// library. The scrape can under-report on an exotic YAML form (quoted,
// folded, anchored or alias-referenced values) — it tightens a guard
// and can never wrongly fail. A comment line never matches because the
// pattern anchors `model:` at the start of the (indented) line.
func workflowPinnedModels(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var models []string
	re := regexp.MustCompile(`^\s*model:\s*(\S+)`)
	for _, line := range strings.Split(string(raw), "\n") {
		if m := re.FindStringSubmatch(line); m != nil {
			models = append(models, m[1])
		}
	}
	return models, nil
}

// TestLiveModelIDs_CoverWorkflowPinnedModels is the mechanical half of
// the live-model completeness guard: every model id pinned in the
// repo's own .fishhawk/workflows.yaml must price (ok==true), so a
// future workflow model pin the table does not cover fails in-loop
// instead of silently recording $0 (the #3235 gap: #3234 pinned
// gpt-6-astra with no matching familyRates entry). `scripts/test
// verify` runs the pricing module from inside the monorepo (it iterates
// go.work module DiskPaths with each module as the working directory),
// so the relative path resolves and this guard EXECUTES on the
// committed-tree gate rather than silently skipping there. The skip
// exists for a vendored/standalone checkout of the module, where the
// file is absent.
func TestLiveModelIDs_CoverWorkflowPinnedModels(t *testing.T) {
	const path = "../.fishhawk/workflows.yaml"
	models, err := workflowPinnedModels(path)
	if os.IsNotExist(err) {
		t.Skipf("workflow spec %s absent — pricing module tested outside the monorepo; workflow-pin coverage not checked", path)
	}
	if err != nil {
		t.Fatalf("workflowPinnedModels(%q): %v", path, err)
	}
	if len(models) == 0 {
		t.Fatalf("workflowPinnedModels(%q) scraped no model pins — the scrape regex or the spec layout changed", path)
	}
	for _, model := range models {
		if _, ok := Cost(model, 1, 1); !ok {
			t.Errorf("Cost(%q) ok = false, want true — workflow-pinned model id is unpriced", model)
		}
	}
}

// TestWorkflowPinnedModels_AbsentFile pins the branch the guard's
// t.Skip rides on, without depending on the repo layout: a nonexistent
// path must surface as an os.IsNotExist error, not a scrape of nothing.
func TestWorkflowPinnedModels_AbsentFile(t *testing.T) {
	_, err := workflowPinnedModels(filepath.Join(t.TempDir(), "nope", "workflows.yaml"))
	if !os.IsNotExist(err) {
		t.Errorf("err = %v, want os.IsNotExist", err)
	}
}

// TestWorkflowPinnedModels_ScrapesPins proves the scrape itself (not
// just the happy path over the real spec): a pinned id is extracted, so
// the guard above would fail on an unpriced pin, and a commented-out
// pin is not.
func TestWorkflowPinnedModels_ScrapesPins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workflows.yaml")
	spec := "stages:\n  - executor:\n      model: gpt-9-nonexistent\n  # model: commented-out-model\n"
	if err := os.WriteFile(path, []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}
	models, err := workflowPinnedModels(path)
	if err != nil {
		t.Fatalf("workflowPinnedModels: %v", err)
	}
	if len(models) != 1 || models[0] != "gpt-9-nonexistent" {
		t.Errorf("models = %v, want [gpt-9-nonexistent]", models)
	}
	if _, ok := Cost("gpt-9-nonexistent", 1, 1); ok {
		t.Error("fixture model unexpectedly prices — pick a different sentinel id")
	}
}

func TestLookup_LongestPrefixWins(t *testing.T) {
	// Sonnet and Opus share the "claude-" stem; ensure the family
	// prefix, not a shorter accidental match, is what's selected.
	r, ok := lookup("claude-sonnet-4-6")
	if !ok {
		t.Fatal("sonnet not found")
	}
	if r != familyRates["claude-sonnet"] {
		t.Errorf("resolved rate = %+v, want sonnet rate", r)
	}
	// gemini-pro-orchestrator-neon must win over the shorter gemini-pro-orchestrator prefix.
	r, ok = lookup("gemini-pro-orchestrator-neon")
	if !ok {
		t.Fatal("gemini-pro-orchestrator-neon not found")
	}
	if r != familyRates["gemini-pro-orchestrator-neon"] {
		t.Errorf("resolved rate = %+v, want gemini-pro-orchestrator-neon rate", r)
	}
}
