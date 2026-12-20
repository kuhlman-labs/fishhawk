package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// This file holds two related things.
//
// 1. The repository's ONE definition of an active GitHub closing reference
//    (#2570, #4085): NeutralizeClosingReferences, HasClosingReference,
//    StripCodeContexts and CodeSpanElision, plus their fence and inline-code
//    helpers. They moved here from backend/internal/server (#5192) so the
//    consolidated PR body applies exactly the rewrite a single-run PR gets; the
//    server keeps one-line delegates (partial_delivery_pr.go, heldcommitpr.go)
//    and its tests pin this code through them.
//
// 2. The decomposed parent's consolidated-PR slice sections (#5192): the
//    pr_body a child's child_pushed audit row carries, and the pipeline that
//    splices each slice's `## Test plan` / `## Notes` into the consolidated
//    body (consolidatedSliceTexts, renderSliceSections).

// NeutralizeClosingReferences rewrites every ACTIVE GitHub closing reference to
// issue n in body — a closing keyword (close/closes/closed, fix/fixes/fixed,
// resolve/resolves/resolved), an optional `:`, whitespace, then `#n` with a real
// word boundary — so it reads `Refs #n`, and returns the rewritten body plus the
// number of references rewritten.
//
// "Active" is EXACTLY HasClosingReference's definition (#2570): the scan runs
// over a code-masked view built with the same fence rules as StripCodeContexts
// (fenceDelimiter; liberal open, strict close) and the same backtick-run rule as
// stripInlineCode, so text inside an inline code span or a fenced block is
// byte-preserved and `#n1` / `#nfoo` are untouched. The view keeps every byte
// offset of body (a masked byte becomes a space in a fence, NUL in a code span —
// the same regex behaviour as StripCodeContexts' empty line and single NUL), so
// a match position in the view IS the position in body.
//
// Only the keyword (and its optional `:`) is replaced, so nothing outside the
// directive moves: "Closes #7" → "Refs #7", "Fixes: #7" → "Refs #7". When the
// span between the keyword and the colon crosses masked text, only the keyword
// itself is replaced. Invariant: HasClosingReference(result, n) is false for
// every input.
func NeutralizeClosingReferences(body string, n int) (string, int) {
	if n <= 0 || body == "" {
		return body, 0
	}
	re := regexp.MustCompile(`(?i)\b((close[sd]?|fix(?:e[sd])?|resolve[sd]?)(?:\s*:)?)\s+#` + fmt.Sprint(n) + `\b`)
	return rewriteClosingKeywords(body, re)
}

// rewriteClosingKeywords replaces group 1 (keyword plus optional colon) — or,
// when that span crosses masked text, group 2 (the bare keyword) — of every
// match of re over the code-masked view of body with "Refs". It is
// NeutralizeClosingReferences' rewrite loop, shared with the consolidated
// path's repository-qualified pre-pass so both read code contexts identically.
func rewriteClosingKeywords(body string, re *regexp.Regexp) (string, int) {
	view := maskCodeContexts(body)
	// `(?:\s*:)?\s+` matches exactly what HasClosingReference's `\s*:?\s+` does;
	// it is spelled this way so group 1 swallows whitespace only up to a colon,
	// and the rewrite never joins the lines a bare keyword was split across.
	matches := re.FindAllStringSubmatchIndex(view, -1)
	if len(matches) == 0 {
		return body, 0
	}
	var out strings.Builder
	last := 0
	for _, m := range matches {
		// m[2:4] is the keyword plus optional colon; m[4:6] the bare keyword.
		start, end := m[2], m[3]
		if view[start:end] != body[start:end] {
			start, end = m[4], m[5]
		}
		out.WriteString(body[last:start])
		out.WriteString("Refs")
		last = end
	}
	out.WriteString(body[last:])
	return out.String(), len(matches)
}

// maskCodeContexts is the offset-preserving sibling of StripCodeContexts: it
// returns a string the same length as body in which every byte of a fence line
// and of a fenced block's content becomes a space, and every byte of an inline
// code span (backticks included) becomes CodeSpanElision. Newlines are kept.
// The fence and span recognition rules are StripCodeContexts' and
// stripInlineCode's verbatim; only the elision preserves length so a regex match
// over the view maps straight back onto body.
func maskCodeContexts(body string) string {
	var out strings.Builder
	out.Grow(len(body))
	inFence := false
	var fenceChar byte
	fenceLen := 0
	for i, line := range strings.Split(body, "\n") {
		if i > 0 {
			out.WriteByte('\n')
		}
		trimmed := strings.TrimLeft(line, " \t")
		if c, n, rest, ok := fenceDelimiter(trimmed); ok {
			if !inFence {
				inFence, fenceChar, fenceLen = true, c, n
				out.WriteString(strings.Repeat(" ", len(line)))
				continue
			}
			if c == fenceChar && n >= fenceLen && strings.TrimSpace(rest) == "" {
				inFence, fenceChar, fenceLen = false, 0, 0
				out.WriteString(strings.Repeat(" ", len(line)))
				continue
			}
		}
		if inFence {
			out.WriteString(strings.Repeat(" ", len(line)))
			continue
		}
		out.WriteString(maskInlineCode(line))
	}
	return out.String()
}

// maskInlineCode is stripInlineCode with a length-preserving elision: a run of
// N backticks opens a span that the next run of EXACTLY N backticks closes, and
// every byte of the span becomes CodeSpanElision. An unmatched run is literal.
func maskInlineCode(line string) string {
	var out strings.Builder
	i := 0
	for i < len(line) {
		if line[i] != '`' {
			out.WriteByte(line[i])
			i++
			continue
		}
		j := i
		for j < len(line) && line[j] == '`' {
			j++
		}
		n := j - i
		closed := false
		for k := j; k < len(line); {
			if line[k] != '`' {
				k++
				continue
			}
			m := k
			for m < len(line) && line[m] == '`' {
				m++
			}
			if m-k == n {
				out.WriteString(strings.Repeat(CodeSpanElision, m-i))
				i, closed = m, true
				break
			}
			k = m
		}
		if !closed {
			out.WriteString(line[i:j])
			i = j
		}
	}
	return out.String()
}

// HasClosingReference reports whether body already carries an ACTIVE GitHub
// closing reference to issue n — a closing keyword immediately preceding `#n`,
// outside any code span or fenced code block.
//
// PRECISION IN BOTH DIRECTIONS IS THE POINT (#2570). A false NEGATIVE only costs
// a duplicated `Closes #N` line. A false POSITIVE suppresses the ONLY auto-close
// directive and the issue silently stays open on merge — the exact outcome
// #2570 exists to prevent. So three things are deliberately NOT treated as a
// closing reference:
//
//   - A non-closing MENTION: "Related to #2570", "See #2570", or a bare "#2570"
//     do not auto-close anything, so the directive is still appended.
//   - A number that merely STARTS with n: `#2570foo` and `#25701` are different
//     references (or none at all) and will not close #2570, so `\b` after the
//     digits is required — a "any non-digit terminates it" boundary would let
//     `Closes #2570foo` suppress the real append.
//   - Closing-looking text inside INLINE CODE or a FENCED CODE BLOCK: a body that
//     merely documents the syntax (“Closes #2570“) is not a directive. GitHub
//     does not act on it, so neither do we. The elision that implements this must
//     itself be false-positive-free in two ways the first cut was not: an elided
//     inline span leaves a BOUNDARY behind rather than joining its neighbours
//     ("Closes `note` #2570" is not a directive and must not collapse into one),
//     and only a VALID closing fence closes a block, so an inner `~~~`, a shorter
//     backtick run, or an info-string line cannot expose the rest of the block.
func HasClosingReference(body string, n int) bool {
	if n <= 0 {
		return false
	}
	// close/closes/closed, fix/fixes/fixed, resolve/resolves/resolved — GitHub's
	// closing keywords — then optional `:`, whitespace, and `#n` terminated by a
	// real word boundary.
	re := regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s*:?\s+#` + fmt.Sprint(n) + `\b`)
	return re.MatchString(StripCodeContexts(body))
}

// StripCodeContexts blanks out fenced code blocks and inline code spans so a
// scan for directives reads only the body's ACTIVE markdown (#2570). Lines are
// preserved (as empty lines) rather than removed, and an elided inline span
// leaves a BOUNDARY behind (see CodeSpanElision), so nothing on either side of
// an elision is accidentally joined into a match that the source text does not
// contain.
//
// An unterminated fence swallows the rest of the body, matching CommonMark and
// erring toward "no closing reference found" — the safe direction, since the
// cost is a duplicate line rather than a silently un-closed issue. Fence
// RECOGNITION is asymmetric for the same reason: opening is liberal (an
// over-eager open only elides more text) while CLOSING is strict, because a line
// wrongly read as a closer exposes the rest of the block and can turn documented
// syntax into an apparently active directive.
func StripCodeContexts(body string) string {
	var out strings.Builder
	inFence := false
	var fenceChar byte
	fenceLen := 0
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if c, n, rest, ok := fenceDelimiter(trimmed); ok {
			if !inFence {
				inFence, fenceChar, fenceLen = true, c, n
				out.WriteByte('\n')
				continue
			}
			// CommonMark §4.5: a CLOSING fence uses the same character, is AT
			// LEAST as long as the opener, and carries no info string. A run that
			// fails any of those is fence CONTENT — a `~~~` inside a ``` block, a
			// three-backtick line inside a four-backtick block, or an info-string
			// line like "```go". Accepting one as a closer would expose every
			// following line of the block to the directive scan.
			if c == fenceChar && n >= fenceLen && strings.TrimSpace(rest) == "" {
				inFence, fenceChar, fenceLen = false, 0, 0
				out.WriteByte('\n')
				continue
			}
		}
		if inFence {
			out.WriteByte('\n')
			continue
		}
		out.WriteString(stripInlineCode(line))
		out.WriteByte('\n')
	}
	return out.String()
}

// fenceDelimiter reports the code-fence run a line opens or closes with — a run
// of three or more backticks or tildes at the start of the (leading-space
// trimmed) line — returning the fence character, the run's LENGTH and the text
// that follows it. Callers need all three: the length and the trailing text are
// what distinguish a valid closing fence from ordinary fence content.
func fenceDelimiter(trimmed string) (marker byte, length int, rest string, ok bool) {
	for _, c := range []byte{'`', '~'} {
		n := 0
		for n < len(trimmed) && trimmed[n] == c {
			n++
		}
		if n >= 3 {
			return c, n, trimmed[n:], true
		}
	}
	return 0, 0, "", false
}

// CodeSpanElision is what an elided inline code span leaves behind. Eliding to
// NOTHING is a false-positive generator: "Closes `note` #2570" would collapse to
// "Closes  #2570" and read as an active closing directive, suppressing the
// required append even though GitHub closes nothing for that text. The
// replacement must therefore be a single character that is neither whitespace
// (so it breaks the `keyword <space> #n` shape) nor a word character (so a
// keyword abutting a span still terminates for `\b`). NUL satisfies both and
// cannot occur in a real markdown body.
const CodeSpanElision = "\x00"

// stripInlineCode replaces inline code spans in one line with CodeSpanElision: a
// run of N backticks opens a span that the next run of EXACTLY N backticks
// closes (CommonMark's rule, which is what lets a span contain a literal
// backtick). A run with no matching closer is not a span — its backticks are
// emitted literally and the scan continues past them.
func stripInlineCode(line string) string {
	var out strings.Builder
	i := 0
	for i < len(line) {
		if line[i] != '`' {
			out.WriteByte(line[i])
			i++
			continue
		}
		j := i
		for j < len(line) && line[j] == '`' {
			j++
		}
		n := j - i
		closed := false
		for k := j; k < len(line); {
			if line[k] != '`' {
				k++
				continue
			}
			m := k
			for m < len(line) && line[m] == '`' {
				m++
			}
			if m-k == n {
				out.WriteString(CodeSpanElision)
				i, closed = m, true
				break
			}
			k = m
		}
		if !closed {
			out.WriteString(line[i:j])
			i = j
		}
	}
	return out.String()
}

// --- Consolidated-PR slice sections (#5192) ---

// ChildPushedPRBodyKey is the child_pushed audit payload key carrying the slice
// agent's footer-free PR description. The server writes it (succeedChildPushStage)
// and readSliceText decodes the same field alongside the loss metadata.
const ChildPushedPRBodyKey = "pr_body"

// MaxChildPushedPRBodyBytes bounds the pr_body persisted on a child_pushed row
// (the runner applies the same 8 KiB bound before it sends the text).
const MaxChildPushedPRBodyBytes = 8 * 1024

// childPushedPRBodyTruncationMarker ends a pr_body ClampChildPushedPRBody cut.
const childPushedPRBodyTruncationMarker = "\n\n_[truncated by Fishhawk to fit the child_pushed audit bound]_"

// Independent UTF-8 byte ceilings for rendered narrative and the actual
// forge request body including the attribution footer.
const (
	consolidatedSliceTextBudget = 40 * 1024
	consolidatedBodyBudget      = 65536
)

// safeCutTail is how far back a size cut looks for a newline to end on.
const safeCutTail = 512

// trailingIssueRefRe matches a trailing `#` plus digit run.
var trailingIssueRefRe = regexp.MustCompile(`#[0-9]+$`)

// safeCut bounds s to at most max BYTES for a size cut this change adds
// (ClampChildPushedPRBody, the consolidated budget cut). It cuts on a rune
// boundary, then backs the cut off to the last newline when one lies within the
// final safeCutTail bytes; otherwise it backs off past any trailing `#` plus
// digit run. Either way a cut can never turn `Fixes #5121` into `Fixes #51`, a
// closing reference to a DIFFERENT issue.
func safeCut(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 0 {
		return ""
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	t := s[:cut]
	if i := strings.LastIndexByte(t, '\n'); i >= 0 && len(t)-i <= safeCutTail {
		return t[:i]
	}
	return trailingIssueRefRe.ReplaceAllString(t, "")
}

// ClampChildPushedPRBody bounds a slice agent's PR body to
// MaxChildPushedPRBodyBytes for the child_pushed row. Text already within the
// bound is returned unchanged; longer text is cut (safeCut: rune boundary, no
// minted issue reference) and ends with a truncation marker, the total staying
// at or under the bound.
func ClampChildPushedPRBody(s string) string {
	if len(s) <= MaxChildPushedPRBodyBytes {
		return s
	}
	return safeCut(s, MaxChildPushedPRBodyBytes-len(childPushedPRBodyTruncationMarker)) + childPushedPRBodyTruncationMarker
}

// ChildPushedPRBody decodes the pr_body a child_pushed payload carries. It
// returns "" when the key is absent or the payload is undecodable.
func ChildPushedPRBody(payload []byte) string {
	var p map[string]json.RawMessage
	if err := json.Unmarshal(payload, &p); err != nil {
		return ""
	}
	raw, ok := p[ChildPushedPRBodyKey]
	if !ok {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

// sliceText exists even when the child has no readable push report.
// Only the bounded report contributes prose. Recovery never supplies text.
type sliceText struct {
	Index           int
	Title           string
	ChildRunID      uuid.UUID
	TestPlan, Notes string

	Status, Prior string
	Cut           bool
	Unreadable    bool
	Missing       bool
	Uncertain     bool
	Recovery      ChildPRRecovery
}

// Allocate from the authoritative child listing before doing any optional
// reads. A failure can change a disposition, never the set of headings.
func (o *Orchestrator) consolidatedSliceTexts(ctx context.Context, r *run.Run, p *plan.Plan, children []*run.Run) []sliceText {
	var out []sliceText
	for _, c := range children {
		if c.State != run.StateSucceeded || c.SliceIndex == nil {
			continue
		}
		idx := *c.SliceIndex
		st := sliceText{Index: idx, ChildRunID: c.ID}
		if p != nil && p.Decomposition != nil && idx >= 0 && idx < len(p.Decomposition.SubPlans) {
			st.Title = p.Decomposition.SubPlans[idx].Title
		}
		out = append(out, st)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Index < out[j].Index })
	for i := range out {
		st := &out[i]
		if reason := o.readSliceText(ctx, st); reason != "" {
			o.logger().LogAttrs(ctx, slog.LevelWarn, "orchestrator: consolidated PR slice text unavailable",
				slog.String("run_id", r.ID.String()), slog.String("child_run_id", st.ChildRunID.String()),
				slog.Int("slice_index", st.Index), slog.String("reason", reason))
		}
	}
	return out
}

func (o *Orchestrator) readSliceText(ctx context.Context, st *sliceText) string {
	st.Unreadable = true
	if o.Audit == nil {
		return "audit not configured"
	}
	rows, err := o.Audit.ListForRunByCategory(ctx, st.ChildRunID, "child_pushed")
	if err != nil {
		return "list child_pushed failed"
	}
	var push *audit.Entry
	for _, e := range rows {
		if push == nil || e.Sequence >= push.Sequence {
			push = e
		}
	}
	if push == nil {
		st.Missing, st.Unreadable = true, false
		return "no child_pushed row"
	}
	var report *struct {
		Body   string `json:"pr_body"`
		Status string `json:"pr_body_status"`
		Prior  string `json:"pr_body_prior_status"`
		Head   string `json:"head_sha"`
	}
	if json.Unmarshal(push.Payload, &report) != nil || report == nil {
		return "unreadable child_pushed payload"
	}
	// The stage edge may succeed even if its audit append failed. Reject
	// demonstrably old data. Dates alone can never establish a match.
	current := false
	if o.Runs != nil {
		stages, err := o.Runs.ListStagesForRun(ctx, st.ChildRunID)
		if err == nil {
			for _, stage := range stages {
				if stage.Type != run.StageTypeImplement {
					continue
				}
				matches := push.StageID != nil && *push.StageID == stage.ID && stage.ID != uuid.Nil
				if stage.DispatchedAt != nil && push.Timestamp.Before(*stage.DispatchedAt) {
					if !matches || !o.childNarrativePass(ctx, stage, push) {
						return "push predates dispatch"
					}
					break
				}
				if push.StageID != nil && *push.StageID != uuid.Nil && !matches {
					return "stale child_pushed row"
				}
				current = matches && stage.DispatchedAt != nil
				break
			}
		}
	}
	body, marked := StripChildPRCut(report.Body)
	st.Unreadable = false
	st.Status, st.Prior = report.Status, report.Prior
	st.Cut = marked || report.Status == ChildPRTruncated || report.Prior == ChildPRTruncated
	st.Missing = strings.TrimSpace(report.Body) == ""
	st.Uncertain = !ValidChildPRStatus(report.Status) || (report.Prior != "" && !ValidChildPRStatus(report.Prior))
	st.TestPlan, st.Notes = extractPRSections(body)
	if (st.Cut || st.dropped()) && current && strings.TrimSpace(report.Head) != "" && o.ChildPRRecovery != nil {
		st.Recovery = o.ChildPRRecovery(ctx, push)
	}
	if st.Missing {
		return "empty child_pushed pr_body"
	}
	return ""
}

// These passes publish no new child_pushed narrative. Keep the original
// sections only with evidence of this dispatch, never its old copy verdict.
func (o *Orchestrator) childNarrativePass(ctx context.Context, stage *run.Stage, push *audit.Entry) bool {
	for _, category := range []string{"fixup_pushed", "fixup_no_changes", "conflict_resolution_pushed"} {
		rows, err := o.Audit.ListForRunByCategory(ctx, stage.RunID, category)
		if err != nil {
			continue
		}
		for _, e := range rows {
			if e.StageID != nil && *e.StageID == stage.ID && e.Sequence > push.Sequence && !e.Timestamp.Before(*stage.DispatchedAt) {
				return true
			}
		}
	}
	return false
}

func (s sliceText) dropped() bool {
	return s.Status == ChildPRDropped || s.Prior == ChildPRDropped
}

// extractPRSections returns the `## Test plan` and `## Notes` sections of a PR
// body. A section runs from its `## ` heading line to the next `## ` heading;
// heading names match case-insensitively after trimming, ignoring a trailing
// colon. A `## ` line inside a ``` or ~~~ fence (CommonMark close rule: same
// character, at least as long, no info string) is fence content, never a
// heading. `## Summary` and every other section are discarded.
func extractPRSections(body string) (testPlan, notes string) {
	var tp, nt []string
	var cur *[]string
	inFence := false
	var fenceChar byte
	fenceLen := 0
	for _, line := range strings.Split(body, "\n") {
		if c, n, rest, ok := fenceDelimiter(strings.TrimLeft(line, " \t")); ok {
			switch {
			case !inFence:
				inFence, fenceChar, fenceLen = true, c, n
			case c == fenceChar && n >= fenceLen && strings.TrimSpace(rest) == "":
				inFence, fenceChar, fenceLen = false, 0, 0
			}
		} else if !inFence && strings.HasPrefix(line, "## ") {
			name := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line[3:]), ":")))
			switch name {
			case "test plan":
				cur = &tp
			case "notes":
				cur = &nt
			default:
				cur = nil
			}
			continue
		}
		if cur != nil {
			*cur = append(*cur, line)
		}
	}
	return strings.Join(tp, "\n"), strings.Join(nt, "\n")
}

// closeOpenFence appends a closing fence line when s ends inside an open ```
// or ~~~ fence, so a slice's unterminated (or cut) fence cannot swallow the
// later slices, the parent's closing line and the footer. The closer is the
// SHORTEST one that closes the fence for its content: one longer than the
// longest bare fence-character line inside it, and at least three. The
// opener's run is shortened to match, so no content line closes it early and
// an over-long opener (8,100 backticks) is never mirrored: the closer is at
// most one byte longer than a line already in the fence, plus its newline.
func closeOpenFence(s string) string {
	lines := strings.Split(s, "\n")
	inFence := false
	var fenceChar byte
	fenceLen, opener, inner := 0, 0, 0
	for i, line := range lines {
		c, n, rest, ok := fenceDelimiter(strings.TrimLeft(line, " \t"))
		if !ok {
			continue
		}
		bare := strings.TrimSpace(rest) == ""
		switch {
		case !inFence:
			inFence, fenceChar, fenceLen, opener, inner = true, c, n, i, 0
		case c == fenceChar && n >= fenceLen && bare:
			inFence, fenceChar, fenceLen = false, 0, 0
		case c == fenceChar && bare && n > inner:
			inner = n
		}
	}
	if !inFence {
		return s
	}
	if run := max(3, inner+1); run < fenceLen {
		line := lines[opener]
		at := len(line) - len(strings.TrimLeft(line, " \t"))
		lines[opener] = line[:at] + line[at+fenceLen-run:]
		s, fenceLen = strings.Join(lines, "\n"), run
	}
	if !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return s + strings.Repeat(string(fenceChar), fenceLen)
}

// closingKeywords is GitHub's closing keyword set as a bare regexp
// alternation; closingKeywordAlt is the same set as one non-capturing group.
const (
	closingKeywords   = `close[sd]?|fix(?:e[sd])?|resolve[sd]?`
	closingKeywordAlt = `(?:` + closingKeywords + `)`
)

// stripOwnIssueClosingLines drops, on a FULL-delivery consolidated body, a
// slice line that is EXACTLY a bare closing directive for the run's own issue n
// — the parent writes the one `Closes #n` itself. After trimming whitespace,
// list markers (`-`, `*`, `+`, `1.`, `1)`), blockquote `>` markers and
// emphasis delimiters around the keyword or the whole directive, the line must
// be one keyword, an optional colon, whitespace and `#n` or `<repo>#n` (repo
// compared case-insensitively) with nothing after it. Every other line survives
// byte-for-byte: another issue's line, `#n0`, trailing punctuation or prose, a
// reference list, `Refs #n` and inline prose. Fenced lines are kept. With
// n <= 0 nothing is stripped.
func stripOwnIssueClosingLines(s string, n int, repo string) string {
	if n <= 0 {
		return s
	}
	ref := `#` + fmt.Sprint(n)
	if repo != "" {
		ref = `(?:` + regexp.QuoteMeta(repo) + `)?` + ref
	}
	kw := `(?:\*\*` + closingKeywordAlt + `(?:\s*:)?\*\*|__` + closingKeywordAlt + `(?:\s*:)?__|\*` + closingKeywordAlt + `(?:\s*:)?\*|_` + closingKeywordAlt + `(?:\s*:)?_|` + closingKeywordAlt + `)`
	re := regexp.MustCompile(`(?i)^` + kw + `\s*:?\s+` + ref + `$`)
	lines := strings.Split(s, "\n")
	kept := lines[:0:0]
	inFence := false
	var fenceChar byte
	fenceLen := 0
	for _, line := range lines {
		if c, fn, rest, ok := fenceDelimiter(strings.TrimLeft(line, " \t")); ok {
			switch {
			case !inFence:
				inFence, fenceChar, fenceLen = true, c, fn
			case c == fenceChar && fn >= fenceLen && strings.TrimSpace(rest) == "":
				inFence, fenceChar, fenceLen = false, 0, 0
			}
			kept = append(kept, line)
			continue
		}
		if !inFence && re.MatchString(normalizeDirectiveLine(line)) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

var (
	listMarkerRe = regexp.MustCompile(`^(?:[-*+]|[0-9]+[.)])\s+`)
	quoteRe      = regexp.MustCompile(`^>\s*`)
)

// normalizeDirectiveLine trims whitespace, then repeatedly removes a leading
// list marker or blockquote `>` marker, then one pair of emphasis delimiters
// wrapping the whole remaining text.
func normalizeDirectiveLine(line string) string {
	t := strings.TrimSpace(line)
	for {
		u := strings.TrimSpace(quoteRe.ReplaceAllString(listMarkerRe.ReplaceAllString(t, ""), ""))
		if u == t {
			break
		}
		t = u
	}
	for _, d := range []string{"**", "__", "*", "_"} {
		if len(t) > 2*len(d) && strings.HasPrefix(t, d) && strings.HasSuffix(t, d) {
			return strings.TrimSpace(t[len(d) : len(t)-len(d)])
		}
	}
	return t
}

// neutralizeQualifiedOwnIssueRefs rewrites every ACTIVE closing reference to
// this repository's qualified own-issue form (`<repo>#n`, repo matched
// case-insensitively) as `Refs <repo>#n`, reading code contexts exactly as
// NeutralizeClosingReferences does. It is a consolidated-path-only pre-pass:
// the shared helper matches only the bare `#n` form.
func neutralizeQualifiedOwnIssueRefs(body string, n int, repo string) string {
	if n <= 0 || repo == "" || body == "" {
		return body
	}
	re := regexp.MustCompile(`(?i)\b((` + closingKeywords + `)(?:\s*:)?)\s+` + regexp.QuoteMeta(repo) + `#` + fmt.Sprint(n) + `\b`)
	out, _ := rewriteClosingKeywords(body, re)
	return out
}

// trimBlankLines drops leading whitespace-only lines and trailing whitespace,
// keeping the first content line's indentation.
func trimBlankLines(s string) string {
	s = strings.TrimRight(s, " \t\r\n")
	for {
		i := strings.IndexByte(s, '\n')
		if i < 0 || strings.TrimSpace(s[:i]) != "" {
			break
		}
		s = s[i+1:]
	}
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return s
}

// Short codes are used only when spelling out the notices would cost a
// heading. The same vocabulary supplies both forms. Never interpolate an
// audit value into a trusted notice.
const (
	childListUnavailable = "\n\n## Notes\n\nThe child listing is unavailable. Check the parent’s fishhawk_get_run_status children_status.children."
	childListing         = "See fishhawk_get_run_status children_status.children on the parent."
)

var sliceNotices = map[byte]string{
	'M': "No PR text was recorded for this slice.",
	'R': "The child push report could not be read.",
	'W': "The handoff was rejected or withheld.",
	'D': "The report dropped the PR text for size.",
	'C': "The PR text was cut before consolidation.",
	'L': "Earlier shortening is unknown.",
	'N': "No extractable Notes were recorded.",
	'P': "The consolidated PR also omits recorded text.",
	'B': "Slice text truncated to fit the consolidated PR. Read the recorded child_pushed.pr_body.",
	'U': "Recovery is unverified. A draft is not proof.",
	'X': "Omitted text is unavailable.",
	'A': "See this child’s child_pushed audit entry for context.",
	'V': "Authorized readers can use the listed child run to find its implement-stage redacted trace. Before use, compare the returned compressed bundle SHA-256 and the SHA-256 of the exact decoded UTF-8 bytes of the single child_pr_body.data.body with the corresponding X-Fishhawk-Expected-Child-PR-Bundle-SHA256 and X-Fishhawk-Expected-Child-PR-Body-SHA256 headers. Require both matches and verified copy status. The copy can become unavailable.",
}

func (s sliceText) notices(budgetLoss bool) string {
	var codes string
	switch {
	case s.Unreadable:
		return "RA"
	case s.Status == ChildPRWithheld || s.Prior == ChildPRWithheld:
		codes = "W"
	case s.dropped():
		codes = "D"
	case s.Missing || s.Status == ChildPRAbsent:
		codes = "M"
	case s.Notes == "" && !s.Cut:
		codes = "N"
	}
	if s.Cut {
		codes += "C"
	}
	if s.Uncertain {
		codes += "L"
	}
	if s.Cut || s.dropped() {
		if budgetLoss {
			codes += "P"
		}
		switch s.Recovery {
		case ChildPRVerified:
			return codes + "V"
		case ChildPRUnavailable:
			return codes + "XA"
		default:
			return codes + "UA"
		}
	}
	if budgetLoss {
		codes += "B"
	}
	if codes != "" {
		codes += "A"
	}
	return codes
}

type sliceMarkdown struct {
	issue   int
	partial bool
	repo    string
}

func (m sliceMarkdown) clean(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	if s != "" && !m.partial && m.issue > 0 {
		s = stripOwnIssueClosingLines(s, m.issue, m.repo)
	}
	return trimBlankLines(s)
}

// Rewrite after the last possible cut. A cut can remove an inline-code
// closer and expose a previously inactive reference.
func (m sliceMarkdown) rewrite(s string) string {
	if m.partial && m.issue > 0 {
		s = neutralizeQualifiedOwnIssueRefs(s, m.issue, m.repo)
		s, _ = NeutralizeClosingReferences(s, m.issue)
	}
	return s
}

// A heading marker followed by a space can create a heading inside a
// Summary bullet. Preserve numbered references for the final rewrite.
var titleEscapes = strings.NewReplacer("# ", "&#35; ", "&", "&amp;", "<", "&lt;", ">", "&gt;", "`", "&#96;", "[", "&#91;", "]", "&#93;", "*", "&#42;", "_", "&#95;", "\\", "&#92;", "~", "&#126;")

func (m sliceMarkdown) label(s string) string {
	return m.rewrite(titleEscapes.Replace(strings.Join(strings.Fields(s), " ")))
}

// Escape tag openers even in pseudo-fences or mispaired code spans.
// A tag name can end at whitespace, a slash, '>' or a line break
// without the rest of the tag appearing on the same line.
// The capture group matches potential operators and entities that Markdown
// would display literally inside code.
var sliceHTML = regexp.MustCompile(`(?m)</?[a-zA-Z][a-zA-Z0-9-]*(?:[ \t\r\f/][^<>\n]*>?|>|$)|<[!/?]|` +
	`(<[a-zA-Z]|&(?:[a-zA-Z][a-zA-Z0-9]*|#[0-9]+|#[xX][a-fA-F0-9]+);)`)
var sliceEscapes = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func (m sliceMarkdown) quote(s string) string {
	if s == "" {
		return ""
	}
	s = m.rewrite(closeOpenFence(s))
	mask := maskCodeContexts(s)
	var out strings.Builder
	last := 0
	for _, span := range sliceHTML.FindAllStringSubmatchIndex(s, -1) {
		start, end := span[0], span[1]
		if span[2] >= 0 && mask[start] != s[start] {
			continue
		}
		out.WriteString(s[last:start])
		out.WriteString(sliceEscapes.Replace(s[start:end]))
		last = end
	}
	out.WriteString(s[last:])
	return "> " + strings.ReplaceAll(out.String(), "\n", "\n> ")
}

// Recompute the entire fragment after backing off. Neither a partial
// escape nor an incomplete reference can survive a byte-budget cut.
func (m sliceMarkdown) fragment(raw string, room int) (string, bool) {
	original := raw
	for room > 0 && raw != "" {
		text := m.quote(raw)
		if len(text) <= room {
			return text, raw != original
		}
		raw = trimBlankLines(safeCut(raw, min(len(raw)-1, room-2, len(raw)*room/len(text))))
	}
	return "", original != ""
}

func (s sliceText) heading() string {
	title := ""
	if s.Title != "" {
		title = ": " + s.Title
	}
	return fmt.Sprintf("\n### Slice %d%s (run %s)\n\n", s.Index, title, shortRunID(s.ChildRunID))
}

// Tests are selective. Notes account for every entry and every narrative
// loss, including removal of a test-only contribution.
func (m sliceMarkdown) renderSliceSections(slices []sliceText, room int) string {
	if len(slices) == 0 {
		return ""
	}
	var tests, notes strings.Builder
	notes.WriteString("\n\n## Notes\n")
	for _, s := range slices {
		heading := s.heading()
		test, testCut := m.fragment(s.TestPlan, room)
		if test != "" {
			if tests.Len() == 0 {
				tests.WriteString("\n\n## Test plan\n")
			}
			tests.WriteString(heading + test + "\n")
		}
		room -= len(test)
		note, noteCut := m.fragment(s.Notes, room)
		room -= len(note)
		notes.WriteString(heading)
		notes.WriteString(note)
		codes := s.notices(testCut || noteCut)
		if codes != "" {
			if note != "" {
				notes.WriteString("\n\n")
			}
			for i := range len(codes) {
				if i > 0 {
					notes.WriteByte(' ')
				}
				notes.WriteString(sliceNotices[codes[i]])
			}
		}
		notes.WriteByte('\n')
	}
	return tests.String() + notes.String()
}

// Try the exact rich layout first. Reserve the complete zero-narrative
// layout (including newly necessary loss notices) before spending any
// smaller allowance. Test headings and separators also cost bytes, so
// measure the final strings again. Never slice assembled Markdown.
func (m sliceMarkdown) fit(input []sliceText, full, summary, footer, relative string, limit int) string {
	slices := append([]sliceText(nil), input...)
	for i := range slices {
		s := &slices[i]
		s.Title = m.label(s.Title)
		s.TestPlan, s.Notes = m.clean(s.TestPlan), m.clean(s.Notes)
	}
	const minimal = "## Summary"
	sections := m.renderSliceSections(slices, consolidatedSliceTextBudget)
	for _, prefix := range []string{full, summary, minimal} {
		if len(prefix)+len(sections)+len(footer) <= limit {
			return prefix + sections + footer
		}
	}
	for i := range slices {
		slices[i].Title = ""
	}
	room := limit - len(minimal) - len(footer)
	empty := m.renderSliceSections(slices, 0)
	if len(empty) <= room {
		allowance := min(consolidatedSliceTextBudget, room-len(empty))
		for allowance > 0 {
			sections = m.renderSliceSections(slices, allowance)
			if len(sections) <= room {
				return minimal + sections + footer
			}
			allowance -= len(sections) - room
		}
		return minimal + empty + footer
	}
	if len(minimal)+len(empty)+len(relative) <= limit {
		return minimal + empty + relative
	}
	return compactSlices(slices, footer, relative, limit)
}

// Each prefix pays only for the legend it uses. Reserve the actual count
// (including digit rollovers) and prefer a relative footer to losing a row.
func compactSlices(slices []sliceText, footer, relative string, limit int) string {
	const start = "## Summary\n\n## Notes\n"
	var rows, legend strings.Builder
	seen := map[byte]bool{}
	var best, suffix string
	for i := 0; i <= len(slices); i++ {
		overflow := ""
		if i < len(slices) {
			overflow = fmt.Sprintf("\n%d more slices omitted. %s", len(slices)-i, childListing)
		}
		size := len(start) + rows.Len() + legend.Len() + len(overflow)
		if size+len(relative) <= limit {
			end := footer
			if size+len(end) > limit {
				end = relative
			}
			best = rows.String()
			suffix = legend.String() + overflow + end
		}
		if i == len(slices) {
			break
		}
		s := slices[i]
		codes := s.notices(s.TestPlan != "" || s.Notes != "")
		fmt.Fprintf(&rows, "### Slice %d %s %s\n", s.Index, shortRunID(s.ChildRunID), codes)
		for j := range len(codes) {
			c := codes[j]
			if !seen[c] {
				seen[c] = true
				fmt.Fprintf(&legend, "\n- %c — %s\n", c, sliceNotices[c])
			}
		}
	}
	return start + best + suffix
}
