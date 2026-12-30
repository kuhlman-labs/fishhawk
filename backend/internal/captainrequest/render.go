package captainrequest

// The ADR-159 D6 renderer: the one server-side producer of every textual form
// of a captain request. It is pure (no I/O, no clock), and docs/render.md is
// its contract: the line order, the escaping rules, the golden files and the
// residuals.
//
// Every value that does not come from this file (raiser text, answer text,
// subjects, labels, references, enum values read off a record) passes
// through neutralizeInline in both forms, and through escapeMarkdown in the
// markdown form. The one exception is the command, which keeps its bytes
// inside a code span: raise refuses the backtick and the delimiter run, so
// only neutralizeInline can alter it, and only for characters raise refuses.
// Labels, glyphs and separators are the constants below; no value is ever
// concatenated into a label position.

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Rendered carries both textual forms of one block, expanded view or ledger
// (ADR-159 D6: REST and MCP results carry rendered.markdown and
// rendered.text). Agent-facing responses deliver them only inside the
// CAPTAIN REQUEST envelope; this type is the renderer's output, not a wire
// contract on its own.
// CROSS-MODULE WIRE CONTRACT: httpclient.CaptainRequestRendered (#5939).
type Rendered struct {
	Markdown string `json:"markdown"`
	Text     string `json:"text"`
}

// RenderOptions are the display inputs the record does not carry. Stale is
// computed by the caller (an open request older than Limits.StaleAge, D4).
type RenderOptions struct {
	Stale bool
}

// Writer-owned glyphs, labels and separators. No value is ever written into
// one of these positions.
const (
	glyphDecision = "⚑"
	glyphAction   = "▶"
	glyphLedger   = "⚑"

	sep = " · "

	labelBlocks     = "blocks "
	labelFrom       = "from "
	labelSelfDecl   = " (self-declared \""
	labelSelfDeclZ  = "\")"
	labelCommand    = "raiser-supplied, not checked by Fishhawk: "
	labelReply      = "Reply:"
	labelOutcome    = "Outcome:"
	labelChannels   = " — record with `fishhawk inbox answer` or Needs You"
	labelStale      = "stale"
	labelNoOptions  = "no options"
	labelUnknownSub = "unknown subject"
	labelRecommend  = " (recommended)"
	labelOptionSep  = " — "

	labelRetiresWhen = "retires when: "
	labelTopic       = "topic: "
	labelSupersedes  = "supersedes: "
	labelRaised      = "raised: "
	labelDetail      = "detail:"

	labelLedgerOpen   = "Open"
	labelLedgerNone   = "none"
	labelLedgerClosed = "   (closed: "

	markDone     = "✓"
	markDeclined = "✗"
	markClosed   = "–"
	markUnknown  = "?"

	// The D3 flags. The ledger carries the two D3 names for it (an answer or
	// dismissal by the raising subject, and a non-session credential); the
	// outcome line carries all three.
	flagByRaiser   = "by raiser"
	flagNonSession = "non-session"
	flagNotSitting = "not sitting captain"
)

// RenderBlock renders the D6 block of one request: header (kind word, ID,
// repository, blocks, attribution), the question or step, the options or the
// command, and the reply line (open) or the outcome line (closed). The
// markdown form uses the interim convention's quote markers and emphasis; the
// text form is the same lines without them.
func RenderBlock(r *Request, o RenderOptions) Rendered {
	return joinForms(blockLines(r, o))
}

// RenderExpanded renders the block followed by the expanded lines: retires
// when, topic, supersedes and raised (each when present), then every detail
// line under the fixed "detail:" prefix. detail is never inside the block.
func RenderExpanded(r *Request, o RenderOptions) Rendered {
	lines := blockLines(r, o)
	if r != nil {
		lines = append(lines, expandedLines(r)...)
	}
	return joinForms(lines)
}

// RenderLedger renders the Open ledger line of one repository. open is
// rendered in the caller's order (ADR-159 D5's total order); closed is the
// caller's recently closed window, each with its outcome mark and the two
// ledger flags. A request whose repository differs is skipped.
func RenderLedger(repository string, open, closed []*Request) Rendered {
	var md, tx strings.Builder
	repoMD, repoTX := repositoryForms(repository)

	md.WriteString("> " + glyphLedger + " **" + labelLedgerOpen + "**" + sep + repoMD + ": ")
	tx.WriteString(glyphLedger + " " + labelLedgerOpen + sep + repoTX + ": ")

	var ids []string
	for _, r := range open {
		if r == nil || r.Repository() != repository {
			continue
		}
		ids = append(ids, r.ID().String())
	}
	if len(ids) == 0 {
		md.WriteString(labelLedgerNone)
		tx.WriteString(labelLedgerNone)
	} else {
		md.WriteString(strings.Join(ids, sep))
		tx.WriteString(strings.Join(ids, sep))
	}

	var done []string
	for _, r := range closed {
		if r == nil || r.Repository() != repository {
			continue
		}
		entry := r.ID().String() + " " + ledgerMark(r.State)
		if flags := ledgerFlags(r); len(flags) > 0 {
			entry += " (" + strings.Join(flags, ", ") + ")"
		}
		done = append(done, entry)
	}
	if len(done) > 0 {
		md.WriteString(labelLedgerClosed + strings.Join(done, sep) + ")")
		tx.WriteString(labelLedgerClosed + strings.Join(done, sep) + ")")
	}
	return Rendered{Markdown: md.String(), Text: tx.String()}
}

// line is one rendered line in both forms. Markdown lines get their quote
// marker in joinForms.
type line struct{ md, tx string }

func joinForms(lines []line) Rendered {
	md := make([]string, len(lines))
	tx := make([]string, len(lines))
	for i, l := range lines {
		md[i] = "> " + l.md
		tx[i] = l.tx
	}
	return Rendered{Markdown: strings.Join(md, "\n"), Text: strings.Join(tx, "\n")}
}

// blockLines builds the D6 "What binds" lines, in order.
func blockLines(r *Request, o RenderOptions) []line {
	if r == nil {
		return nil
	}
	p := r.Raised
	id := r.ID().String()

	glyph, word := glyphDecision, "REQUEST"
	switch p.Kind {
	case KindDecision:
		word = KindDecision.Word()
	case KindAction:
		glyph, word = glyphAction, KindAction.Word()
	}

	// 1. Kind word and ID, repository, blocks, attribution (and the stale mark).
	repoMD, repoTX := repositoryForms(headerValue(p.Repository))
	hMD := glyph + " **" + word + " " + id + "**" + sep + repoMD
	hTX := glyph + " " + word + " " + id + sep + repoTX
	if bMD, bTX := blockForms(p.Blocks); bTX != "" {
		hMD += sep + labelBlocks + bMD
		hTX += sep + labelBlocks + bTX
	}
	subject := headerValue(r.RaisedBySubject)
	if subject == "" {
		hMD += sep + labelFrom + labelUnknownSub
		hTX += sep + labelFrom + labelUnknownSub
	} else {
		hMD += sep + labelFrom + md(subject)
		hTX += sep + labelFrom + tx(subject)
	}
	if p.SeatLabel != "" {
		seat := headerValue(p.SeatLabel)
		hMD += labelSelfDecl + md(seat) + labelSelfDeclZ
		hTX += labelSelfDecl + tx(seat) + labelSelfDeclZ
	}
	if o.Stale {
		hMD += sep + labelStale
		hTX += sep + labelStale
	}
	lines := []line{{hMD, hTX}}

	// 2. The question or step; 3. the options or the command.
	if p.Kind == KindAction {
		lines = append(lines, line{md(p.Step), tx(p.Step)})
		if p.Command != "" {
			span := codeSpan(neutralizeInline(p.Command))
			lines = append(lines, line{labelCommand + span, labelCommand + span})
		}
	} else {
		lines = append(lines, line{md(p.Question), tx(p.Question)})
		lines = append(lines, optionsLine(p.Options))
	}

	// 4. The reply line (open) or the outcome line (closed).
	if r.Open() {
		lines = append(lines, replyLine(p.Kind, id, len(p.Options)))
	} else {
		lines = append(lines, outcomeLine(r))
	}
	return lines
}

func optionsLine(opts []PayloadOption) line {
	if len(opts) == 0 {
		return line{labelNoOptions, labelNoOptions}
	}
	mdParts := make([]string, len(opts))
	txParts := make([]string, len(opts))
	for i, op := range opts {
		key := OptionKey(i) // writer-derived: the stored key is never rendered
		if op.Recommended {
			key += labelRecommend
		}
		label := segmentValue(op.Label)
		mdParts[i] = "**" + key + "**" + labelOptionSep + md(label)
		txParts[i] = key + labelOptionSep + tx(label)
	}
	return line{strings.Join(mdParts, sep), strings.Join(txParts, sep)}
}

// replyLine is the D3 reply tokens and the recording channels. Every byte is
// writer-derived: the ID from the typed reference, the keys from OptionKey.
func replyLine(kind Kind, id string, options int) line {
	var tokens []string
	if kind == KindAction {
		tokens = []string{"`" + id + " " + ChoiceDone + "`", "`" + id + " " + ChoiceDeclined + ": <reason>`"}
	} else {
		for i := 0; i < options; i++ {
			tokens = append(tokens, "`"+id+" "+OptionKey(i)+"`")
		}
		tokens = append(tokens, "`"+id+" "+ChoiceOther+": <text>`")
	}
	body := " " + strings.Join(tokens, " | ") + labelChannels
	return line{"**" + labelReply + "**" + body, labelReply + body}
}

// outcomeLine is a closed request's fixed-label outcome: the state, the
// choice or other-text, the reason or close reason and note, the closing
// subject and the D3 flags. It carries no reply token.
func outcomeLine(r *Request) line {
	var m, t strings.Builder
	m.WriteString("**" + labelOutcome + "** ")
	t.WriteString(labelOutcome + " ")
	if r.State.Valid() {
		m.WriteString(string(r.State)) // a writer-known word
		t.WriteString(string(r.State))
	} else {
		m.WriteString(md(string(r.State)))
		t.WriteString(tx(string(r.State)))
	}
	add := func(label, value string) {
		m.WriteString(sep + label + md(value))
		t.WriteString(sep + label + tx(value))
	}

	var flags Flags
	switch {
	case r.Answered != nil:
		a := r.Answered
		if a.Choice == ChoiceOther {
			add("other: ", a.Text)
		} else if r.Raised.Kind == KindDecision {
			add("choice ", a.Choice)
		}
		if a.Reason != "" {
			add("reason: ", a.Reason)
		}
		flags = a.Flags
	case r.Withdrawn != nil:
		add("reason ", string(r.Withdrawn.Reason))
		add("note: ", r.Withdrawn.Note)
	case r.Dismissed != nil:
		add("reason ", string(r.Dismissed.Reason))
		add("note: ", r.Dismissed.Note)
		flags = r.Dismissed.Flags
	case r.Retired != nil:
		if r.Retired.Predicate == PredicateSuperseded {
			add("superseded by ", r.Retired.SupersededBy)
		} else {
			add("predicate ", string(r.Retired.Predicate))
		}
	}
	if r.Terminal != nil && r.Terminal.ActorSubject != "" {
		add("closed by ", r.Terminal.ActorSubject)
	}
	if fl := outcomeFlags(flags); fl != "" {
		m.WriteString(sep + "flagged: " + fl)
		t.WriteString(sep + "flagged: " + fl)
	}
	return line{m.String(), t.String()}
}

func outcomeFlags(f Flags) string {
	var out []string
	if f.AnsweredByRaiser {
		out = append(out, flagByRaiser)
	}
	if f.NonSessionCredential {
		out = append(out, flagNonSession)
	}
	if f.NotSittingCaptain {
		out = append(out, flagNotSitting)
	}
	return strings.Join(out, ", ")
}

func ledgerMark(s State) string {
	switch s {
	case StateAnswered, StateDone:
		return markDone
	case StateDeclined:
		return markDeclined
	case StateWithdrawn, StateDismissed, StateRetired:
		return markClosed
	}
	return markUnknown
}

// ledgerFlags are D3's two ledger flags on an answer or a dismissal.
func ledgerFlags(r *Request) []string {
	var f Flags
	switch {
	case r.Answered != nil:
		f = r.Answered.Flags
	case r.Dismissed != nil:
		f = r.Dismissed.Flags
	default:
		return nil
	}
	var out []string
	if f.AnsweredByRaiser {
		out = append(out, flagByRaiser)
	}
	if f.NonSessionCredential {
		out = append(out, flagNonSession)
	}
	return out
}

// expandedLines are the fixed-label lines after the block, then detail.
func expandedLines(r *Request) []line {
	p := r.Raised
	var lines []line
	if len(p.RetireWhen) > 0 {
		mdParts := make([]string, len(p.RetireWhen))
		txParts := make([]string, len(p.RetireWhen))
		for i, w := range p.RetireWhen {
			v := string(w.Predicate) + " "
			if w.At != "" {
				v += w.At
			} else {
				v += w.Ref
			}
			mdParts[i], txParts[i] = md(v), tx(v)
		}
		lines = append(lines, line{labelRetiresWhen + strings.Join(mdParts, ", "), labelRetiresWhen + strings.Join(txParts, ", ")})
	}
	if p.Topic != "" {
		lines = append(lines, line{labelTopic + md(p.Topic), labelTopic + tx(p.Topic)})
	}
	if p.Supersedes != "" {
		lines = append(lines, line{labelSupersedes + md(p.Supersedes), labelSupersedes + tx(p.Supersedes)})
	}
	if !r.RaisedAt.IsZero() {
		at := r.RaisedAt.UTC().Format(time.RFC3339)
		lines = append(lines, line{labelRaised + at, labelRaised + at}) // writer-formatted
	}
	if p.Detail != "" {
		// Split on \n FIRST, then neutralize each line, so a detail line can
		// never open a line of its own outside the prefix.
		for _, d := range strings.Split(p.Detail, "\n") {
			if d == "" {
				lines = append(lines, line{labelDetail, labelDetail})
				continue
			}
			lines = append(lines, line{labelDetail + " " + md(d), labelDetail + " " + tx(d)})
		}
	}
	return lines
}

// blockForms renders the typed blocks: "#n" an issue, "PR #n" a pull
// request, "run <8>" and "campaign <8>" the first 8 runes of the UUID, and
// "request <ID>". Each ref is a value.
func blockForms(blocks []Block) (string, string) {
	if len(blocks) == 0 {
		return "", ""
	}
	mdParts := make([]string, 0, len(blocks))
	txParts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		var prefix, ref string
		switch b.Kind {
		case BlockIssue:
			prefix, ref = "#", b.Ref
		case BlockPullRequest:
			prefix, ref = "PR #", b.Ref
		case BlockRun:
			prefix, ref = "run ", firstRunes(b.Ref, 8)
		case BlockCampaign:
			prefix, ref = "campaign ", firstRunes(b.Ref, 8)
		case BlockRequest:
			prefix, ref = "request ", b.Ref
		default:
			prefix, ref = "", string(b.Kind)+" "+b.Ref
		}
		ref = headerValue(ref)
		mdParts = append(mdParts, prefix+md(ref))
		txParts = append(txParts, prefix+tx(ref))
	}
	return strings.Join(mdParts, ", "), strings.Join(txParts, ", ")
}

func firstRunes(s string, n int) string {
	i := 0
	for j := range s {
		if i == n {
			return s[:j]
		}
		i++
	}
	return s
}

// repositoryForms renders a repository. A grammar-valid repository
// (`[A-Za-z0-9._-]` segments joined by `/`) is written verbatim in the text
// form and, in markdown, with only `.` and `_` escaped: they are the two
// grammar characters that can open a construct (a `www.` autolink, `_`
// emphasis). Anything else is an ordinary value.
func repositoryForms(repo string) (string, string) {
	if len(repo) < 3 || len(repo) > repositoryMax || !renderRepositoryPattern.MatchString(repo) {
		return md(repo), tx(repo)
	}
	var b strings.Builder
	for _, r := range repo {
		if r == '.' || r == '_' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String(), repo
}

var renderRepositoryPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)+$`)

// codeSpan wraps s in a CommonMark code span whose bytes render unchanged:
// the fence is one backtick longer than the longest backtick run in s, and s
// is space-padded when it begins or ends with a backtick, or begins AND ends
// with a space (CommonMark strips exactly one space from each side then).
func codeSpan(s string) string {
	longest, run := 0, 0
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			run++
			if run > longest {
				longest = run
			}
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", longest+1)
	pad := ""
	if s != "" && (s[0] == '`' || s[len(s)-1] == '`' ||
		(s[0] == ' ' && s[len(s)-1] == ' ' && strings.Trim(s, " ") != "")) {
		pad = " "
	}
	return fence + pad + s + pad + fence
}

// Only the writer may separate header segments or decision options, or
// close the quoted seat label. Substitute before md so the visible escapes
// survive Markdown punctuation unescaping.
func segmentValue(s string) string {
	return strings.ReplaceAll(s, "·", `\u00B7`)
}

func headerValue(s string) string {
	return strings.ReplaceAll(segmentValue(s), `"`, `\u0022`)
}

// md is the markdown value path: neutralize, then backslash-escape every
// ASCII punctuation character (CommonMark 0.31.2 §2.4).
func md(s string) string { return escapeMarkdown(neutralizeInline(s)) }

// tx is the text value path: neutralize only.
func tx(s string) string { return neutralizeInline(s) }

// neutralizeInline replaces every Unicode Cc rune (\t, \r and \n included),
// every Cf rune (bidirectional controls, zero-width characters), U+2028,
// U+2029 and the reserved glyphs U+2691 and U+25B6 with a visible \uXXXX
// escape, so no value can open a line, reorder text or forge a header glyph.
// An invalid UTF-8 byte becomes U+FFFD.
func neutralizeInline(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if mustNeutralize(r) {
			fmt.Fprintf(&b, `\u%04X`, r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func mustNeutralize(r rune) bool {
	return unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) ||
		r == ' ' || r == ' ' || r == '⚑' || r == '▶'
}

// escapeMarkdown backslash-escapes every ASCII punctuation character. It
// defeats emphasis, links, autolinks, raw HTML, entities, table pipes,
// headings and list markers; no link is ever emitted from a value.
func escapeMarkdown(s string) string {
	var b strings.Builder
	b.Grow(len(s) + len(s)/4)
	for _, r := range s {
		if r < utf8.RuneSelf && isASCIIPunct(byte(r)) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isASCIIPunct(c byte) bool {
	return (c >= '!' && c <= '/') || (c >= ':' && c <= '@') || (c >= '[' && c <= '`') || (c >= '{' && c <= '~')
}
