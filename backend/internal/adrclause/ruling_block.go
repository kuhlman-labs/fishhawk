package adrclause

import (
	"bytes"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"time"
)

// Offsets are absolute, half-open byte ranges in the original issue body.
// A trailing newline belongs to the line it terminates.
type rulingPassage struct {
	Start, End int
	Span       Span
	Quote      string
}

type rulingBlock struct {
	rulingPassage
	Decision, Date, Option string
	// Same offsets as Quote, with headings and opaque material masked.
	prose string
}

// exactPassage checks a literal against a previously pinned outer passage.
func exactPassage(outer, p rulingPassage) bool {
	if p.Start < outer.Start || p.End > outer.End || p.Start >= p.End {
		return false
	}
	start := p.Start - outer.Start
	line := outer.Span.Start + strings.Count(outer.Quote[:start], "\n")
	return outer.Quote[start:p.End-outer.Start] == p.Quote &&
		p.Span == (Span{line, line + strings.Count(strings.TrimSuffix(p.Quote, "\n"), "\n")})
}

const rulingItem = `(?:[-*+]|[0-9]+[.)]|[A-Za-z]\)|\[[ xX]\])[ \t]+`
const rulingItems = `(?:` + rulingItem + `)+`

var (
	rulingTitle        = regexp.MustCompile(`^Constraints \(Captain (D[1-9][0-9]*)(?: ([A-Za-z0-9]+))?, ([0-9]{4}-[0-9]{2}-[0-9]{2})\)$`)
	rulingDelimiter    = regexp.MustCompile(ticksRE.String() + "|<!--")
	rulingToken        = regexp.MustCompile(`\b[A-Za-z0-9]+\b`)
	rulingMarker       = regexp.MustCompile(rulingItem)
	rulingMarkers      = regexp.MustCompile(`^` + rulingItems)
	rulingBreak        = regexp.MustCompile(`^(?:` + rulingItems + `)?(?:(?:\*[ \t]*){3,}|(?:-[ \t]*){3,}|(?:_[ \t]*){3,}|=+[ \t]*)$`)
	rulingPayload      = regexp.MustCompile(`[\pL\pN]`)
	rulingStop         = regexp.MustCompile(`[.!?;](?:\*\*)?$`)
	rulingAbbreviation = regexp.MustCompile(`(?i)\b(?:nos?|fig|e\.g|i\.e|vs)\.(?:\*\*)?$`)
	rulingOutcome      = regexp.MustCompile(`(?i)^` + outcomeLabel + `(?:[.:]| )`)
	rulingDecision     = regexp.MustCompile(`(?i)^(?:\*\*)?(?:choose|select|decision|decided|scope)(?:\*\*)?:`)
	rulingPadding      = strings.NewReplacer("\x01", " ", "\x02", " ")
)

type rulingExampleState struct {
	active, bare bool
	owner        int // Content column of the last statement, across masked lines.
}

// Keep actual comment spans in original body coordinates.
type rulingComments map[int]int

// Use the same physical boundaries as comment recognition. A comment
// can hide several boundaries, but no delimiter inside it can pair.
func rulingInlineMask(text string, breaks []int) string {
	var out strings.Builder
	start := 0
	for _, end := range breaks {
		out.WriteString(masked(text[start:end]))
		start = end
	}
	out.WriteString(masked(text[start:]))
	return out.String()
}

// Preserve word boundaries without joining evidence. At a comment
// between two visible word characters, mark both edges with a word
// character that cannot itself be an option or supply substantive text.
func (comments rulingComments) markFragments(prose []byte, base int) {
	for i := 1; i < len(prose); i++ {
		end := comments[base+i]
		if end == 0 {
			continue
		}
		for comments[end] != 0 {
			end = comments[end]
		}
		j := end - base
		if j < len(prose) && syntax.IsWordChar(rune(prose[i-1])) && syntax.IsWordChar(rune(prose[j])) {
			prose[i], prose[j-1] = '_', '_'
		}
		i = j - 1
	}
}

// Build an exclusion-only view. Keep inline mask sentinels distinct from
// whitespace and map every remaining byte back to its original position.
func (comments rulingComments) exampleReader(mask string, base int) func(int) int {
	var label strings.Builder
	var offsets []int
	space := false
	for i := 0; i < len(mask); i++ {
		if end := comments[base+i]; end > 0 {
			i = end - base - 1
			continue
		}
		c := mask[i]
		if c == ' ' || c == '\t' {
			if space {
				continue
			}
			c = ' '
		}
		space = c == ' '
		label.WriteByte(c)
		offsets = append(offsets, base+i)
	}
	// Keep the styled spelling for detail subjects and for outcome
	// labels whose closing emphasis is their only separator.
	styled := label.String()
	var plain strings.Builder
	bold := make(map[int]string)
	for i := 0; i < len(styled); i++ {
		if strings.HasPrefix(styled[i:], "**") {
			bold[plain.Len()] = styled[i:]
			i++
			continue
		}
		offsets[plain.Len()] = offsets[i]
		plain.WriteByte(styled[i])
	}
	text := plain.String()
	offsets = offsets[:len(text)]
	return func(pos int) int {
		start, _ := slices.BinarySearch(offsets, pos)
		for {
			if example := exampleRE.FindString(text[start:]); example != "" {
				return offsets[start+len(example)-1] + 1
			}
			// Never cross code, a quotation or an unrelated line to
			// complete a subject or a parenthesized outcome label.
			var prefix string
			if detail := detailRE.FindStringSubmatch(bold[start]); detail != nil {
				prefix = detail[1]
				start += len(prefix) + 1 // subject and its period or colon
			} else {
				prefix = rulingOutcome.FindString(text[start:])
				start += len(prefix)
				if prefix == "" || strings.HasSuffix(prefix, " ") && bold[start-1] == "" {
					return 0
				}
			}
			if strings.ContainsAny(prefix, "\x01\x02\n") {
				return 0
			}
			if strings.HasPrefix(text[start:], " ") {
				start++
			}
		}
	}
}

// Pair inline delimiters only within one paragraph or item. Measure code
// indentation from the item's content column, even for a wrapped label.
// The mask can hide newlines, so advance by the original line lengths.
func (comments rulingComments) maskRulingParagraph(dst []byte, text string, breaks []int, base, itemIndent int, pending rulingExampleState) rulingExampleState {
	example, bare, owner := pending.active, pending.bare, pending.owner
	// Only dst belongs to this paragraph. Pairing can use lookahead,
	// but labels and statements cannot consume it.
	mask := rulingInlineMask(text, breaks)
	exampleEnd := comments.exampleReader(mask[:len(dst)], base)
	prose := rulingPadding.Replace(mask)
	labelEnd := 0
	for line := range strings.SplitAfterSeq(text[:len(dst)], "\n") {
		left := strings.TrimLeft(line, " \t")
		if rulingColumns(0, line[:len(line)-len(left)]) <= itemIndent+3 {
			start := len(line) - len(left) + len(rulingMarkers.FindString(left))
			clean := strings.TrimSpace(prose[start:len(line)])
			// Advance even over hidden occurrences of repeated statements.
			for _, s := range statements(clean, clean, 1) {
				start += strings.Index(prose[start:len(line)], s.raw)
				pos := base + start
				if pos >= labelEnd {
					labelEnd = exampleEnd(pos)
				}
				// Preserve a bare label and its item through opaque material,
				// closing emphasis and stops without a letter or number.
				payload := s.raw
				if pos < labelEnd {
					example, bare, owner = true, true, itemIndent
					payload = s.raw[min(len(s.raw), labelEnd-pos):]
				} else if !bare && start == 0 && rulingDecision.MatchString(s.raw) {
					example = false
				}
				if example && rulingPayload.MatchString(payload) {
					bare, owner = false, itemIndent
				}
				if !example {
					copy(dst[start:], s.raw)
				} else if !bare && rulingStop.MatchString(s.raw) && !rulingAbbreviation.MatchString(s.raw) {
					example = false
				}
				start += len(s.raw)
			}
		}
		base += len(line)
		dst, prose = dst[len(line):], prose[len(line):]
	}
	return rulingExampleState{example, example && bare, owner}
}

// Resolve the first opener in each inline run. Backticks in a real comment
// cannot start code, and a matched code span can contain a literal <!--.
// Report how far a comment extends past the tentative block boundary.
func (comments rulingComments) maskRulingComments(source []byte, base, end int) int {
	source, end = source[base:], end-base
	runs := rulingDelimiter.FindAllIndex(source[:end], -1)
	// Replace each tick run's end with its equal-width closer's end
	// (zero if unmatched). Keep the original ends of comment openers.
	next := make(map[int]int)
	for i := len(runs) - 1; i >= 0; i-- {
		run := runs[i]
		if source[run[0]] == '`' {
			width := run[1] - run[0]
			run[1], next[width] = next[width], run[1]
		}
	}
	skip := 0
	for _, run := range runs {
		start := run[0]
		if start < skip {
			continue
		}
		if source[start] == '`' {
			skip = run[1]
			continue
		}
		close := bytes.Index(source[run[1]:], []byte("-->"))
		skip = len(source)
		if close >= 0 {
			skip = run[1] + close + 3
		}
		comments[base+start] = base + skip
		// Keep line and byte positions, including a sentinel on each
		// covered line so a comment never adds leading indentation.
		for line := range bytes.SplitSeq(source[start:skip], []byte("\n")) {
			if len(line) > 0 {
				hide(line, 1)
			}
		}
	}
	return max(0, skip-end)
}

// Count the indentation and item prefixes in columns, keeping the actual
// passage offsets in bytes. A tab can be a list continuation or leading code.
func rulingColumns(columns int, prefix string) int {
	for _, c := range prefix {
		if c == '\t' {
			columns += 4 - columns%4
		} else {
			columns++
		}
	}
	return columns
}

// scanRulingBlocks retains nested sections and all original bytes. Only
// visible prose can supply content or anchor an attested selection.
func scanRulingBlocks(body string) []rulingBlock {
	var blocks []rulingBlock
	var open [7]*rulingBlock
	var fence string
	var fenceIndent int
	// The root is always available. Item content columns outlive their
	// paragraphs, including across blank lines and thematic breaks.
	items := []int{0}
	var example int
	var quoted bool
	inline := 0
	var label rulingExampleState
	source := []byte(body)
	comments := rulingComments{}
	prose := []byte(strings.Repeat(" ", len(body)))
	paragraph := -1
	paragraphIndent := 0
	var breaks []int
	offset, line := 0, 1
	flush := func(end int) rulingExampleState {
		// Track block structure inside examples, but never emit their prose.
		if paragraph >= 0 && example == 0 {
			label = comments.maskRulingParagraph(prose[paragraph:offset], string(source[paragraph:end]), breaks, paragraph, paragraphIndent, label)
			comments.markFragments(prose[paragraph:offset], paragraph)
		}
		breaks = breaks[:0]
		prev := label
		paragraph, quoted, label = -1, false, rulingExampleState{}
		return prev
	}
	// Track real levels, including skipped levels and nested rulings.
	closeSections := func(level, offset, line int) {
		// Capture children first, then hide their prose from enclosing
		// rulings without shortening any literal passage.
		first := len(blocks)
		for i := len(open) - 1; i >= level; i-- {
			if b := open[i]; b != nil {
				b.End, b.Span.End = offset, line-1
				b.Quote = body[b.Start:offset]
				b.prose = string(prose[b.Start:offset])
				clear(prose[b.Start:offset])
				if b.visible(b.rulingPassage) {
					blocks = append(blocks, *b)
				}
				open[i] = nil
			}
		}
		slices.Reverse(blocks[first:]) // Preserve heading order for simultaneous closes.
	}

	for offset < len(body) {
		raw, _, _ := strings.Cut(body[offset:], "\n")
		row := source[offset : offset+len(raw)]
		text := strings.TrimSuffix(string(row), "\r")
		left := strings.TrimLeft(text, " \t")
		// Recognize block boundaries before pairing quotations or code.
		// A break takes precedence over apparent bullets such as "* * *".
		indent := len(text) - len(left)
		columns := rulingColumns(0, text[:indent])
		next := min(len(body), offset+len(raw)+1)

		// Find the deepest continuing container without committing a
		// dedent until any comment covering this boundary is resolved.
		depth := len(items)
		for items[depth-1] > columns {
			depth--
		}
		parent := items[depth-1]
		within := columns <= parent+3
		marker := rulingMarkers.FindString(left)
		item := within && marker != ""
		content := left[len(marker):]
		h := headingRE.FindStringSubmatch(text)
		var m []string
		if within {
			m = fenceRE.FindStringSubmatch(content)
			// A rejected opener is ordinary inline input. In particular
			// it may contain either a code span or a real comment.
			if m != nil && m[1][0] == '`' && strings.Contains(m[2], "`") {
				m = nil
			}
		}
		thematic := within && rulingBreak.MatchString(left)
		quote := within && strings.HasPrefix(content, ">")
		comment := within && strings.HasPrefix(left, "<!--")
		boundary := comment || m != nil || h != nil || thematic || quote || item || left == ""
		if fence != "" {
			// Only a new block outside the item ends its fence early.
			// Blanks and unmarked continuations remain opaque.
			if columns >= fenceIndent || left == "" || !boundary {
				if !item && m != nil && strings.HasPrefix(m[1], fence) && strings.Trim(m[2], " \t") == "" {
					fence = ""
					inline = next
				}
				offset = next
				line++
				continue
			}
			// Reprocess the dedent at its parent without scanning code.
			fence, inline = "", offset
		}
		if boundary {
			// Resolve the preceding inline run before acting on a possible
			// boundary. A spanning comment can hide this very row.
			covered := comments.maskRulingComments(source, inline, offset)
			inline = offset
			if covered > 0 {
				// Reset pairing without flushing the owning example.
				breaks = append(breaks, offset-paragraph)
				// Revisit the final line for any visible suffix.
				hidden := body[offset : offset+covered]
				line += strings.Count(hidden, "\n")
				offset += strings.LastIndexByte(hidden, '\n') + 1
				continue
			}
		}
		// Soft wraps keep the paragraph's original indentation. A blank
		// ends pairing but cannot determine the depth of the next block.
		if left != "" && (boundary || paragraph < 0) {
			items = items[:depth]
			if item && content != "" && !thematic {
				// After stacked markers a continuation can belong
				// to any enclosing item.
				column := columns
				for _, prefix := range rulingMarker.FindAllString(marker, -1) {
					column = rulingColumns(column, prefix)
					items = append(items, column)
				}
			}
		}
		// An opaque block ends inline pairing, but only a peer item
		// can release a bare label here.
		flushOpaque := func() {
			if prev := flush(offset); prev.bare && (!item || thematic || columns >= prev.owner) {
				label = prev
			}
		}
		switch {
		case m != nil:
			flushOpaque()
			fence, fenceIndent = m[1], items[len(items)-1]
		case h != nil:
			comments.maskRulingComments(source, offset, next)
			inline = next
			flush(offset)
			level, title := len(h[1]), strings.TrimRight(h[2], " \t")
			closeSections(level, offset, line)
			if level <= example {
				example = 0
			}
			if example == 0 {
				if exampleHeading.MatchString(title) {
					example = level
				} else if m := rulingTitle.FindStringSubmatch(title); m != nil {
					if date, err := time.Parse(time.DateOnly, m[3]); err == nil && date.Year() > 0 {
						open[level] = &rulingBlock{
							rulingPassage: rulingPassage{Start: offset, Span: Span{Start: line}},
							Decision:      m[1], Date: m[3], Option: m[2],
						}
					}
				}
			}
		case quote || quoted && !boundary:
			flushOpaque()
			quoted = true
			inline = next
		case thematic || left == "":
			flushOpaque()
		case comment:
			// Keep a possible code payload before the opener opaque,
			// even if its apparent closer is inside this comment line.
			// The head is lookahead for pairing only. Carry the example
			// and its owning item into the fresh run after the close.
			head, _, _ := strings.Cut(text, "-->")
			label = flush(offset + len(head))
			paragraph, paragraphIndent = offset, parent
		case item:
			// A paragraph's bare label owns the first list item. Within
			// a list only children inherit an unfinished example.
			prev := flush(offset)
			parent := prev.owner
			if (parent > 0 && columns >= parent) || (parent == 0 && prev.bare) {
				label = prev
			}
			paragraph, paragraphIndent = offset, items[len(items)-1]
		// Leading indented code cannot open a comment or supply a
		// backtick to a later paragraph.
		case paragraph < 0 && !within:
			inline = next
		case paragraph < 0:
			paragraph, paragraphIndent = offset, parent
		}
		offset = next
		line++
	}
	comments.maskRulingComments(source, inline, len(source))
	flush(offset)
	closeSections(1, offset, line)
	return blocks
}

// These are independent offline observations. The last change identifies a
// particular current occurrence, even if another has byte-identical text.
type bodyObservation struct {
	Repo                  Repository
	Issue, Revision, Body string
	Verified, Complete    bool
	LastChange            map[rulingPassage]string
}

type placementEvent struct {
	ID, Revision string
	Actor        forgeUser
	At           time.Time
	TimeProven   bool
}

// A placementEdit attests one adjacent revision transition, never a coarse
// interval. Unchanged covers this exact placement, including its location.
// An edit into the placing revision precedes the proven interval.
type placementEdit struct {
	From, To  string
	Unchanged bool
}

// Complete attests both the decision's full option set (possibly empty)
// and every explicit in-body selection, anchored on the literal option.
type rulingChoice struct {
	Complete   bool
	Options    []string
	Selections []rulingPassage
}

type placementProof struct {
	Repo                      Repository
	Issue, Revision           string
	Passage                   rulingPassage
	Decision, Date, Option    string // as written in the heading
	Event                     placementEvent
	Verified, HistoryComplete bool
	Edits                     []placementEdit
	Choice                    rulingChoice
}

type pinnedPlacement struct {
	Repo            Repository
	Issue, Revision string
	Block           rulingBlock
	Option          string // resolved from heading and selection evidence
	Event           placementEvent
}

func rulingSelection(b rulingBlock, choice rulingChoice) (string, string) {
	switch {
	case !choice.Complete:
		return "", "unknown_choice"
	case len(choice.Selections) > 1:
		return "", "multiple_selections"
	}
	option := b.Option
	if len(choice.Selections) > 0 {
		p := choice.Selections[0]
		if !exactPassage(b.rulingPassage, p) {
			return "", "selection_passage"
		}
		visible := false
		for _, token := range rulingToken.FindAllStringIndex(b.prose, -1) {
			if token[0]+b.Start == p.Start && token[1]+b.Start == p.End {
				visible = true
				break
			}
		}
		if !visible {
			return "", "selection_not_literal"
		}
		if option != "" && option != p.Quote {
			return "", "selection_disagreement"
		}
		option = p.Quote
	}
	switch {
	case len(choice.Options) == 0 && option != "":
		return "", "unexpected_selection"
	case len(choice.Options) > 0 && option == "":
		return "", "missing_selection"
	case option != "" && !slices.Contains(choice.Options, option):
		return "", "unknown_option"
	}
	return option, ""
}

func (p placementProof) continuity() string {
	if strings.TrimSpace(p.Event.Revision) == "" {
		return "missing_history"
	}
	revision := p.Event.Revision
	seen := map[string]bool{revision: true}
	for _, edit := range p.Edits {
		if edit.From != revision || strings.TrimSpace(edit.To) == "" || seen[edit.To] {
			return "broken_history"
		}
		if !edit.Unchanged {
			return "placement_changed"
		}
		revision = edit.To
		seen[revision] = true
	}
	// A verified prefix can disprove continuity, but cannot prove it.
	if !p.HistoryComplete {
		return "missing_history"
	}
	if revision != p.Revision {
		return "uncovered_revision"
	}
	return ""
}

// pinPlacement checks one record against the full current observation.
// The caller binds the issue and reconciles competing observations. The
// historical identity and authority of the actor are separate questions.
func pinPlacement(body bodyObservation, p placementProof, at time.Time) (pinnedPlacement, string) {
	switch {
	case !body.Verified:
		return pinnedPlacement{}, "unverified_body"
	case !body.Complete:
		return pinnedPlacement{}, "incomplete_body"
	case !p.Verified:
		return pinnedPlacement{}, "unverified_placement"
	case body.Repo != p.Repo:
		return pinnedPlacement{}, "placement_repository"
	case body.Issue != p.Issue:
		return pinnedPlacement{}, "placement_issue"
	case strings.TrimSpace(body.Revision) == "" || body.Revision != p.Revision:
		return pinnedPlacement{}, "placement_revision"
	}
	for _, b := range scanRulingBlocks(body.Body) {
		if b.Start != p.Passage.Start || b.End != p.Passage.End || b.Span != p.Passage.Span {
			continue
		}
		event := body.LastChange[b.rulingPassage]
		switch {
		case b.Quote != p.Passage.Quote:
			return pinnedPlacement{}, "placement_quote"
		case b.Decision != p.Decision:
			return pinnedPlacement{}, "placement_decision"
		case b.Date != p.Date:
			return pinnedPlacement{}, "placement_date"
		case b.Option != p.Option:
			return pinnedPlacement{}, "placement_option"
		case strings.TrimSpace(event) == "":
			return pinnedPlacement{}, "missing_event"
		case event != p.Event.ID:
			return pinnedPlacement{}, "placement_event"
		case !p.Event.TimeProven || p.Event.At.IsZero() || p.Event.At.After(at):
			return pinnedPlacement{}, "placement_time"
		}
		if gap := p.continuity(); gap != "" {
			return pinnedPlacement{}, gap
		}
		option, gap := rulingSelection(b, p.Choice)
		if gap != "" {
			return pinnedPlacement{}, gap
		}
		return pinnedPlacement{body.Repo, body.Issue, body.Revision, b, option, p.Event}, ""
	}
	return pinnedPlacement{}, "placement_location"
}
