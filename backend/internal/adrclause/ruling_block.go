package adrclause

import (
	"bytes"
	"regexp"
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

const rulingItems = `(?:(?:[-*+]|[0-9]+[.)]|[A-Za-z]\)|\[[ xX]\])[ \t]+)+`

var (
	rulingTitle        = regexp.MustCompile(`^Constraints \(Captain (D[1-9][0-9]*)(?: ([A-Za-z0-9]+))?, ([0-9]{4}-[0-9]{2}-[0-9]{2})\)$`)
	rulingDelimiter    = regexp.MustCompile(ticksRE.String() + "|<!--")
	rulingToken        = regexp.MustCompile(`\b[A-Za-z0-9]+\b`)
	rulingMarkers      = regexp.MustCompile(`^` + rulingItems)
	rulingBreak        = regexp.MustCompile(`^(?:` + rulingItems + `)?(?:(?:\*[ \t]*){3,}|(?:-[ \t]*){3,}|(?:_[ \t]*){3,})$`)
	rulingStop         = regexp.MustCompile(`[.!?;](?:\*\*)?$`)
	rulingAbbreviation = regexp.MustCompile(`(?i)\b(?:nos?|fig|e\.g|i\.e|vs)\.(?:\*\*)?$`)
	rulingDecision     = regexp.MustCompile(`(?i)^(?:\*\*)?(?:choose|select|decision|decided|scope)(?:\*\*)?:`)
)

type rulingExampleState struct{ active, bare bool }

// Pair inline delimiters only within one paragraph or item. Measure code
// indentation from the item's content column, even for a wrapped label.
// The mask can hide newlines, so advance by the original line lengths.
func maskRulingParagraph(dst []byte, text string, itemIndent int, pending rulingExampleState) rulingExampleState {
	example, bare := pending.active, pending.bare
	prose := masked(text)
	for line := range strings.SplitAfterSeq(text, "\n") {
		left := strings.TrimLeft(line, " \t")
		if rulingColumns(line[:len(line)-len(left)]) <= itemIndent+3 {
			start := len(line) - len(left) + len(rulingMarkers.FindString(left))
			clean := prose[start:len(line)]
			// Advance even over hidden occurrences of repeated statements.
			for _, s := range statements(clean, clean, 1) {
				start += strings.Index(prose[start:len(line)], s.raw)
				// Only a fresh, unindented label can interrupt a wrapped
				// example. A bare example label still owns its payload.
				example = s.example() || example && (bare || start != 0 || !rulingDecision.MatchString(s.raw))
				label, _ := stripLabels(strings.ReplaceAll(s.raw, "**", ""))
				bare = exampleRE.FindString(label) == label
				if !example {
					copy(dst[start:], s.raw)
				} else if !bare && rulingStop.MatchString(s.raw) && !rulingAbbreviation.MatchString(s.raw) {
					example = false
				}
				start += len(s.raw)
			}
		}
		dst, prose = dst[len(line):], prose[len(line):]
	}
	return rulingExampleState{example, example && bare}
}

// Resolve the first opener in each inline run. Backticks in a real comment
// cannot start code, and a matched code span can contain a literal <!--.
// Report whether a comment extends past the tentative block boundary.
func maskRulingComments(source []byte, end int) bool {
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
		// Keep line and byte positions, including a sentinel on each
		// covered line so a comment never adds leading indentation.
		for line := range bytes.SplitSeq(source[start:skip], []byte("\n")) {
			if len(line) > 0 {
				hide(line, 1)
			}
		}
	}
	return skip > end
}

// Count the indentation and item prefixes in columns, keeping the actual
// passage offsets in bytes. A tab can be a list continuation or leading code.
func rulingColumns(prefix string) int {
	columns := 0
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
	var example int
	var quoted bool
	inline := 0
	var label rulingExampleState
	source := []byte(body)
	prose := []byte(strings.Repeat(" ", len(body)))
	paragraph := -1
	itemIndent := 0
	flush := func(end int) rulingExampleState {
		if paragraph >= 0 {
			label = maskRulingParagraph(prose[paragraph:end], string(source[paragraph:end]), itemIndent, label)
		}
		prev := label
		paragraph, itemIndent, quoted, label = -1, 0, false, rulingExampleState{}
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

	offset, line := 0, 1
	for offset < len(body) {
		raw, _, _ := strings.Cut(body[offset:], "\n")
		row := source[offset : offset+len(raw)]
		text := strings.TrimSuffix(string(row), "\r")
		left := strings.TrimLeft(text, " \t")
		// Recognize block boundaries before pairing quotations or code.
		// A break takes precedence over apparent bullets such as "* * *".
		indent := len(text) - len(left)
		columns := rulingColumns(text[:indent])
		marker := rulingMarkers.FindString(left)
		within := columns <= itemIndent+3
		item := marker != "" && within
		content := left[len(marker):]
		next := min(len(body), offset+len(raw)+1)
		h := headingRE.FindStringSubmatch(text)
		var m []string
		if within {
			candidate := left
			if fence == "" && item {
				candidate = content
			}
			m = fenceRE.FindStringSubmatch(candidate)
		}
		thematic := within && rulingBreak.MatchString(left)
		quote := strings.HasPrefix(content, ">")
		if fence == "" && (m != nil || h != nil || thematic || quote || item || left == "") {
			// Resolve the preceding inline run before acting on a possible
			// boundary. A spanning comment can hide this very row.
			spans := maskRulingComments(source[inline:], offset-inline)
			inline = offset
			if spans {
				continue
			}
		}
		switch {
		case fence != "":
			inline = next
			if m != nil && strings.HasPrefix(m[1], fence) && strings.Trim(m[2], " \t") == "" {
				fence = ""
			}
		case m != nil:
			inline = next
			parent := itemIndent
			flush(offset)
			if m[1][0] != '`' || !strings.Contains(m[2], "`") {
				fence = m[1]
				if item {
					parent = rulingColumns(text[:indent+len(marker)])
				}
				itemIndent = parent
			}
		case h != nil:
			maskRulingComments(source[offset:], next-offset)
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
		case example != 0 || thematic:
			flush(offset)
		case left == "":
			parent := itemIndent
			if prev := flush(offset); prev.bare {
				label, itemIndent = prev, parent
			}
		case quote:
			flush(offset)
			quoted = true
		case item:
			// A paragraph's bare label owns the first list item. Within
			// a list only children inherit an unfinished example.
			parent := itemIndent
			prev := flush(offset)
			if (parent > 0 && columns >= parent) || (parent == 0 && prev.bare) {
				label = prev
			}
			paragraph, itemIndent = offset, rulingColumns(text[:indent+len(marker)])
		// Leading indented code cannot open a comment or supply a
		// backtick to a later paragraph.
		case !quoted && paragraph < 0 && !within:
			inline = next
		// Unmarked soft wraps continue a block quote until a block boundary.
		case !quoted && paragraph < 0:
			paragraph = offset
		}
		offset = next
		line++
	}
	maskRulingComments(source[inline:], len(source)-inline)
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

// Each attested adjacent edit concerns this placement, including its location.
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
