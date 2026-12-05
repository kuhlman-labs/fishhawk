// Package redaction scans byte payloads for known secret patterns
// and replaces them with stable, non-sensitive markers (E2.4 / #25,
// E22.X / #1106).
//
// This is the single shared definition consumed by BOTH the runner and
// the backend. Three consumers:
//
//   - Runner trace bytes: the runner runs RedactDefault over each
//     captured event payload (and the manifest's agent_failure_reason)
//     before re-packing the redacted bundle variant for upload to S3.
//     Per MVP_SPEC §4.4, prompts and tool outputs surfaced through
//     agent runs WILL contain secrets — API keys customers pass in,
//     tokens agents stumble across, occasional Authorization headers in
//     pasted HTTP traces. The audit log persists both the unredacted
//     bytes (under stricter access control) and the redacted view
//     (default-readable); this library produces the redacted view.
//   - Backend product-report egress: operator free text only crosses
//     POST /v0/runs/{run_id}/product-reports after being run through
//     RedactDefault, the same scrubbing the runner applies to trace
//     bytes (#1006, slice 3).
//   - Backend diff secrets check (E80.3 / #3760):
//     backend/internal/diffsecrets matches DefaultPatterns against the
//     ADDED lines of each implement-review round's diff and reports only
//     path, line and pattern Name, and the server passes the review
//     prompt's diff through RedactDefault so a matched value never
//     reaches a model reviewer. That check also persists Name in its
//     de-duplication key, so a rename re-raises concerns a human already
//     waived.
//
// Collapsing the two former hand-copies (backend/internal/redaction and
// runner/internal/redaction) into this one module is the durable fix
// for the silent-drift risk that two byte-for-byte siblings carried: a
// pattern added here now covers both paths at once.
//
// The pattern set is intentionally conservative: each pattern below
// targets a specific, well-known credential format with low false-
// positive risk. Callers that need stricter rules pass their own
// patterns via Redact; the default set via RedactDefault.
//
// Hits returned alongside the redacted output drive telemetry —
// "the boundary redacted N GitHub tokens this run" without ever
// surfacing the tokens themselves.
//
// Patterns redact by SHAPE. KnownValues (knownvalues.go, E72.41 /
// #3793) redacts by VALUE: a caller that bound a credential into an
// agent passes the value, and every occurrence of it — raw, JSON-,
// URL- or base64-encoded, or inside an HTTP Basic credential — is
// replaced with a marker naming the binding. RedactDefaultKnown runs
// the known values first, then DefaultPatterns.
package redaction

import (
	"regexp"
	"sort"
)

// Pattern is one redaction rule.
type Pattern struct {
	// Name identifies the pattern in Hit telemetry. Stable across
	// versions of this package; rename only with a heads-up.
	Name string
	// Regex matches the secret bytes. The whole match (group 0) is
	// what gets replaced.
	Regex *regexp.Regexp
	// Replace is the replacement string. Defaults to
	// "[REDACTED:<name>]" when empty.
	Replace string
}

// Hit summarizes how often a pattern matched in a given Redact call.
// Surfaced for telemetry and for tests; the secrets themselves are
// gone by the time Hit is observed.
type Hit struct {
	Pattern string
	Count   int
}

// DefaultPatterns is the v0 set. Each pattern aims for a low false-
// positive rate against typical agent traces; the trade is that
// some secret formats outside this list will pass through. New
// formats land here as we encounter them.
//
// References: GitHub Token Formats (PAT, fine-grained, App
// installation, OAuth gho_, user-to-server ghu_, refresh ghr_), GitLab
// personal access tokens (glpat-), OpenAI API Keys, Anthropic API Keys
// (sk-ant-…), Google/Gemini API Keys (AIza…), AWS Access Key IDs (AKIA…),
// Authorization Bearer headers, generic password/token/secret values inside
// JSON.
var DefaultPatterns = []Pattern{
	{
		Name:  "github-pat-classic",
		Regex: regexp.MustCompile(`ghp_[A-Za-z0-9]{36}`),
	},
	{
		Name:  "github-pat-fine-grained",
		Regex: regexp.MustCompile(`github_pat_[A-Za-z0-9_]{82}`),
	},
	{
		Name: "github-app-token",
		// GitHub App installation tokens are migrating from the fixed
		// 40-char `ghs_<36 chars>` form to a variable-length
		// `ghs_<APPID>_<JWT>` form (~520 chars, base64url JWT body with
		// `.` separators, plus `_`/`-`). Staged rollout Apr–late-June
		// 2026; see
		// https://github.blog/changelog/2026-04-24-notice-about-upcoming-new-format-for-github-app-installation-tokens/
		// The expanded charset (`_`, `.`, `-`) covers the new body and
		// the APPID separator; `{36,}` is length-agnostic per GitHub's
		// "treat tokens as opaque" guidance while keeping a floor to
		// avoid short false positives. The class deliberately excludes
		// `@`, `"`, and whitespace so the match stops at credential
		// boundaries (git remote URL `@`, JSON quote, whitespace)
		// without over-consuming. Do NOT tidy this back to a fixed
		// `{36}` length — that re-opens the new-format leak.
		Regex: regexp.MustCompile(`ghs_[A-Za-z0-9_.\-]{36,}`),
	},
	// The OAuth access, user-to-server and refresh token families
	// (E72.41 / #3793) share ghp_'s alnum body grammar, but take a
	// `{36,}` FLOOR rather than an exact `{36}`: GitHub asks callers to
	// treat tokens as opaque and documents refresh tokens longer than
	// 40 chars, so a fixed length would leave a longer token's tail
	// unredacted. The alnum class still stops at `@`, quotes,
	// whitespace and `.`, so a git remote URL keeps its host.
	{
		Name:  "github-oauth-token",
		Regex: regexp.MustCompile(`gho_[A-Za-z0-9]{36,}`),
	},
	{
		Name:  "github-user-to-server-token",
		Regex: regexp.MustCompile(`ghu_[A-Za-z0-9]{36,}`),
	},
	{
		Name:  "github-refresh-token",
		Regex: regexp.MustCompile(`ghr_[A-Za-z0-9]{36,}`),
	},
	{
		Name: "gitlab-pat",
		// GitLab personal access tokens. A routable PAT carries a
		// `.`-separated version+CRC suffix after the random body; the
		// class stops at that `.`, so the short non-secret suffix
		// survives while the random body is redacted.
		Regex: regexp.MustCompile(`glpat-[A-Za-z0-9_\-]{20,}`),
	},
	{
		Name:  "openai-api-key",
		Regex: regexp.MustCompile(`sk-[A-Za-z0-9]{48}`),
	},
	{
		Name:  "openai-project-key",
		Regex: regexp.MustCompile(`sk-proj-[A-Za-z0-9_\-]{40,}`),
	},
	{
		Name:  "anthropic-api-key",
		Regex: regexp.MustCompile(`sk-ant-api03-[A-Za-z0-9_\-]{40,}`),
	},
	{
		Name: "google-api-key",
		// Google / Gemini API keys (ADR-162 D3): 39-char fixed format
		// (`AIza` prefix + 35 base64url-alphabet characters).
		Regex: regexp.MustCompile(`AIza[0-9A-Za-z\-_]{35}`),
	},
	{
		Name:  "aws-access-key-id",
		Regex: regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
	},
	{
		Name: "authorization-bearer",
		// Header name is case-insensitive in HTTP but case-sensitive
		// in JSON map keys; (?i) covers both. Captures the token
		// portion as the whole match, including the "Authorization:
		// Bearer " prefix, so the entire credential line goes away.
		Regex: regexp.MustCompile(`(?i)authorization:\s*bearer\s+[A-Za-z0-9_\-\.~+/=]+`),
	},
	{
		Name:  "npm-publish-token",
		Regex: regexp.MustCompile(`npm_[A-Za-z0-9]{36}`),
	},
	{
		Name: "json-password-field",
		// Matches "password": "anything-not-quote", "secret": "...",
		// "token": "...", "api_key": "...", "apikey": "...",
		// "access_token": "...", "refresh_token": "...". Group 0 is
		// the entire match, so the field key + value disappear into
		// the replacement marker.
		Regex: regexp.MustCompile(`(?i)"(password|secret|token|api[_\-]?key|access_token|refresh_token)"\s*:\s*"[^"]+"`),
	},
}

// Redact applies patterns to input in the order given, replacing
// every match with the pattern's Replace template (or the default
// "[REDACTED:<name>]" marker). Returns the redacted bytes plus a
// hits slice describing how many times each pattern fired —
// suitable for emitting as an audit-log event without leaking the
// secrets themselves.
//
// Patterns are applied in order and may overlap; later patterns see
// the output of earlier ones. Most use cases are insensitive to
// order because the default set's regexes don't share prefixes.
func Redact(input []byte, patterns []Pattern) ([]byte, []Hit) {
	if len(input) == 0 || len(patterns) == 0 {
		return input, nil
	}

	out := input
	hitMap := make(map[string]int, len(patterns))
	for _, p := range patterns {
		repl := p.Replace
		if repl == "" {
			repl = "[REDACTED:" + p.Name + "]"
		}
		matches := p.Regex.FindAll(out, -1)
		if len(matches) == 0 {
			continue
		}
		hitMap[p.Name] += len(matches)
		out = p.Regex.ReplaceAll(out, []byte(repl))
	}

	// Sort hits by pattern name for deterministic output. Counts
	// are accumulated above; sorting here doesn't affect totals.
	hits := make([]Hit, 0, len(hitMap))
	for name, n := range hitMap {
		hits = append(hits, Hit{Pattern: name, Count: n})
	}
	sort.Slice(hits, func(i, j int) bool {
		return hits[i].Pattern < hits[j].Pattern
	})
	return out, hits
}

// RedactDefault is shorthand for Redact(input, DefaultPatterns). The
// runner uses it on the gzip-decompressed trace bytes before
// re-compressing the redacted variant for upload to S3; the backend's
// product-report endpoint uses it on operator free text before it
// crosses the consent boundary into an upstream report; and the
// backend's implement-review path uses it on the review prompt's diff
// (E80.3 / #3760) so a credential the diff secrets check found never
// reaches a model reviewer verbatim.
func RedactDefault(input []byte) ([]byte, []Hit) {
	return Redact(input, DefaultPatterns)
}
