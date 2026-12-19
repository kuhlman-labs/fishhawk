package adrclause

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Span gives inclusive one-based lines in the original source file.
type Span struct{ Start, End int }

// Citation identifies one occurrence at a pinned commit.
type Citation struct {
	RecordID, ClauseID, Path, Revision string
	HeadingPath                        []string
	Quote                              string
	Span                               Span
}

// Selection carries a citation only for an unambiguous literal match.
type Selection struct {
	Count    int
	Valid    bool
	Citation *Citation
}

// section is a contiguous range between headings. Text includes fenced code
// verbatim for quotes. Only unfenced lines participate in source inference.
type section struct {
	path []string
	line int
	text []byte
}

const outcomeLabel = `(?:final )?(?:outcome|vote|review|verdict|result|decision|update)(?:[ \t]+\([^()]+\))?`

var (
	headingRE       = regexp.MustCompile(`^(#{1,6})(?:[ \t]+(.*)|$)`)
	fenceRE         = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
	decisionHeading = regexp.MustCompile(`(?i)(^|/)\s*decision\b`)
	exampleHeading  = regexp.MustCompile(`(?i)^(?:examples?|sample)(?:$|[.: ])`)
	slotHeading     = regexp.MustCompile(`(?i)^(?:(?:final )?(?:outcome|vote|review|verdict|result|update)|final decision)$`)
	listRE          = regexp.MustCompile(`^(?:[-*+]|[0-9]+[.)])[ \t]+`)
	listLineRE      = regexp.MustCompile("(?m)" + listRE.String())
	placeholderRE   = regexp.MustCompile(`^(?:_[^_]+_|\*[^*]+\*)$`)
	// Consume one complete label at a time. Plain Decision without a
	// separator is a label only when it occupies a whole unit.
	labelRE      = regexp.MustCompile(`(?i)^(?:\*\*)?` + outcomeLabel + `(?:(?:\*\*)?[.:](?:\*\*)?[ \t]*|\*\*(?:[ \t]+|$)|$)`)
	detailRE     = regexp.MustCompile(`^\*\*([^*]+?)[.:]\*\*(?:[ \t]+|$)`)
	choiceRE     = regexp.MustCompile(`(?i)^\*\*decided: [^*]+ is [^*]+\.\*\*(?: |$)`)
	namedItemRE  = regexp.MustCompile(`^[-+*] \*\*([^*]+)\.\*\* (\S.*)$`)
	reasonNameRE = regexp.MustCompile(`(?i)\b(?:reasons?|rationale|because)\b`)
)

// A complete contrast has two adjacent, separately described choices,
// then a blank, a section label and another described item. Look at just
// those five lines. The regular scanner still visits every bullet.
func optionBlock(rest []byte) (paired, complete bool) {
	var lines [5]string
	for i := range lines {
		var raw []byte
		raw, rest, _ = bytes.Cut(rest, []byte("\n"))
		lines[i] = strings.TrimSpace(string(raw))
	}
	first, second := namedItemRE.FindStringSubmatch(lines[0]), namedItemRE.FindStringSubmatch(lines[1])
	if first == nil && second == nil {
		return false, false
	}
	for _, m := range [][]string{first, second} {
		if m != nil && reasonNameRE.MatchString(m[1]) {
			return false, false
		}
	}
	// A pair of simple reason headings (for instance Cost and Risk)
	// is not evidence of competing named designs.
	if first != nil && second != nil && !strings.Contains(first[1], " ") && !strings.Contains(second[1], " ") {
		return false, false
	}
	if first == nil || second == nil || strings.EqualFold(first[1], second[1]) || lines[2] != "" ||
		lines[3] == "" || detailRE.FindString(lines[3]) != lines[3] || !namedItemRE.MatchString(lines[4]) {
		return true, false
	}
	for _, m := range [][]string{first, second} {
		if reversal(words(masked(m[0]))) || labelRE.MatchString(m[2]) || explicitStart.MatchString(m[2]) {
			return true, false
		}
	}
	return true, true
}

type voteUnit struct {
	text                               string
	line                               int
	labelled, listed, paired, complete bool
	continuation                       bool
}

// A prose quotation can itself contain list-like lines. Locate the first
// visible item, then mask each raw sibling independently so unmatched
// delimiters cannot pair across items. All offsets remain byte offsets.
func maskVoteItems(text string) string {
	clean := masked(text)
	first := listLineRE.FindStringIndex(clean)
	if first == nil {
		return clean
	}
	start := first[0]
	var out strings.Builder
	out.Grow(len(text))
	out.WriteString(clean[:start])
	for _, next := range listLineRE.FindAllStringIndex(text, -1) {
		if next[0] > start {
			out.WriteString(masked(text[start:next[0]]))
			start = next[0]
		}
	}
	out.WriteString(masked(text[start:]))
	return out.String()
}

type voteLine struct {
	rest     []byte
	indented bool
}

// Preserve a paragraph until paired code and quotes have been masked. A
// structural line inside a wrapped span cannot start a new evidence unit.
type voteStream struct {
	pending  strings.Builder
	lines    []voteLine
	labelled bool
	first    int
	emit     func(voteUnit)
}

func (s *voteStream) line(text string, line int, rest []byte) {
	indented := len(text) != len(strings.TrimLeft(text, " \t"))
	text = strings.Trim(text, " \t")
	if text == "" || strings.HasPrefix(text, ">") || placeholderRE.MatchString(text) {
		s.flush()
		return
	}
	if s.pending.Len() == 0 {
		s.first = line
	} else {
		s.pending.WriteByte('\n')
	}
	s.pending.WriteString(text)
	s.lines = append(s.lines, voteLine{rest: rest, indented: indented})
}

func (s *voteStream) flush() {
	text := s.pending.String()
	var unit voteUnit
	emit := func() {
		if unit.text != "" {
			s.emit(unit)
			unit = voteUnit{}
		}
	}
	start, offset, row, depth := 0, 0, 0, 0
	listed := false
	for clean := range strings.SplitSeq(maskVoteItems(text), "\n") {
		if clean == "" {
			break
		}
		raw := text[offset : offset+len(clean)]
		item := strings.TrimPrefix(clean, listRE.FindString(clean))
		label := labelRE.FindString(item)
		marker := strings.EqualFold(item, "**Rejected.**")
		structural := item != clean || label != "" || marker || choiceRE.MatchString(item) || detailRE.MatchString(item)
		if structural {
			emit()
			depth = 0
		}
		listed = listed || item != clean
		switch {
		case label == item:
			s.labelled = true
		case marker:
			paired, complete := optionBlock(s.lines[row].rest)
			s.emit(voteUnit{text: raw, line: s.first + row, labelled: s.labelled, listed: listed, paired: paired, complete: complete})
			s.labelled = false
		default:
			if unit.text == "" {
				start = offset
				unit = voteUnit{line: s.first + row, labelled: s.labelled, listed: listed,
					continuation: listed && !structural && s.lines[row].indented}
				s.labelled = false
			}
			unit.text = text[start : offset+len(raw)]
			for _, c := range clean {
				if c == '(' {
					depth++
				} else if c == ')' && depth > 0 {
					depth--
				}
			}
			stop := strings.TrimSuffix(clean, "**")
			if depth == 0 && stop != "" && strings.IndexByte(".!?;", stop[len(stop)-1]) >= 0 {
				emit()
			}
		}
		row += 1 + strings.Count(raw, "\n")
		offset += len(raw) + 1
	}
	emit()
	s.pending.Reset()
	s.lines = nil
	s.labelled = false
}

// Cache heading classification at each real level. A long ancestor
// heading need not be matched again for every descendant.
type heading struct {
	title                            string
	decision, example, summary, slot bool
}

func classifyHeading(title string) heading {
	label := strings.TrimSuffix(strings.TrimSuffix(title, ":"), ".")
	if inner, ok := strings.CutPrefix(label, "**"); ok && strings.HasSuffix(inner, "**") {
		label = strings.TrimSuffix(inner, "**")
		label = strings.TrimSuffix(strings.TrimSuffix(label, ":"), ".")
	}
	return heading{title: title, decision: decisionHeading.MatchString(title),
		example: exampleHeading.MatchString(title), summary: strings.EqualFold(title, "Decision summary"),
		slot: slotHeading.MatchString(label)}
}

// scanRegion follows decisionrecord's column-zero ATX and fence rules through
// H6. Keep actual levels so a skipped level does not synthesize a heading.
func (r *Record) scanRegion(first, end int) []section {
	var headings [7]heading
	var present, positive [7]bool
	var fence, h2 string
	var sections []section
	var seenContext, summary, example bool
	var summaries []int
	var level, decision int
	region := decisionRegion{record: r}
	stream := voteStream{emit: func(u voteUnit) {
		before := len(r.Observations)
		region.observe(u)
		if summary {
			for i := before; i < len(r.Observations); i++ {
				summaries = append(summaries, i)
			}
		}
	}}
	start, line := 0, first
	for raw := range bytes.SplitAfterSeq(r.Region, []byte("\n")) {
		rawText := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
		// Only inference is bounded by H. Keep raw bytes for selectors.
		text := rawText[:min(len(rawText), max(0, end-start))]
		if m := fenceRE.FindStringSubmatch(text); m != nil {
			stream.flush()
			region.endParagraph()
			marker, rest := m[1], m[2]
			if fence != "" {
				if strings.HasPrefix(marker, fence) && strings.Trim(rest, " \t") == "" {
					fence = ""
				}
			} else if marker[0] != '`' || !strings.Contains(rest, "`") {
				fence = marker
			}
		} else if fence == "" {
			if m := headingRE.FindStringSubmatch(text); m != nil {
				stream.flush()
				level = len(m[1])
				title := strings.TrimRight(m[2], " \t")
				clear(positive[level:])
				headings[level] = classifyHeading(title)
				present[level] = true
				clear(present[level+1:])
				if level <= 2 {
					h2 = ""
					if level == 2 {
						h2 = title
					}
				}
				if strings.EqualFold(title, "Context") {
					// Only the exact pre-Context summary is preamble. A file
					// without Context retains all Decision sections.
					for _, i := range summaries {
						r.Observations[i].Disposition = ""
					}
					summaries = nil
					seenContext = true
				}
				region = decisionRegion{
					record:   r,
					unscoped: strings.EqualFold(title, "Discussion") || reasonNameRE.MatchString(title),
					addendum: strings.HasPrefix(strings.ToLower(title), "decision addendum"),
				}
				decision, summary, example = 0, false, false
				for n := 1; n <= level; n++ {
					if !present[n] {
						continue
					}
					h := headings[n]
					if h.decision {
						decision = n
						summary = !seenContext && h.summary
					}
					example = example || h.example
					region.slot = region.slot || h.slot
					region.headings = append(region.headings, h.title)
				}
				path := region.headings
				if present[1] {
					path = path[1:]
				}
				sections = append(sections, section{path: path, line: line + 1})
				if decision != 0 && !example {
					region.direct = level == decision
					region.positive = &positive[decision]
					// A slash can introduce a Decision label with its own payload.
					payload := title
					if at := decisionHeading.FindStringIndex(title); at != nil && at[0] > 0 {
						payload = strings.TrimLeft(title[at[0]:], "/ \t")
					}
					if label := labelRE.FindString(payload); label != "" {
						if label != payload {
							stream.emit(voteUnit{text: payload, line: line})
						} else if !region.direct && strings.Contains(label, "(") || strings.ContainsAny(label, ".:") {
							stream.labelled = true
						}
					}
				}
				start += len(raw)
				line++
				continue
			}
			r.scanMetadata(h2, text, rawText, line)
			if decision != 0 && !example {
				stream.line(text, line, r.Region[min(start+len(raw), end):end])
				if t := strings.TrimSpace(text); t == "" || strings.HasPrefix(t, ">") || placeholderRE.MatchString(t) {
					region.endParagraph()
				}
			}
		}
		if len(sections) > 0 {
			s := &sections[len(sections)-1]
			s.text = r.Region[start-len(s.text) : start+len(raw)]
		}
		start += len(raw)
		line++
	}
	stream.flush()
	r.Observations = slices.DeleteFunc(r.Observations, func(v Observation) bool { return v.Disposition == "" })
	r.compareMetadata()
	return sections
}

// literalPrefixes builds the KMP fallback table for a nonempty quote.
// Reuse the longest matching prefix after a hit to count overlaps without
// rescanning the same bytes in repetitive input.
func literalPrefixes(quote string) []int {
	prefix := make([]int, len(quote))
	for i := 1; i < len(quote); i++ {
		prefix[i] = advanceLiteral(quote, prefix, prefix[i-1], quote[i])
	}
	return prefix
}

func advanceLiteral(quote string, prefix []int, matched int, b byte) int {
	for matched > 0 && quote[matched] != b {
		matched = prefix[matched-1]
	}
	if quote[matched] == b {
		matched++
	}
	return matched
}

func (r *Record) selectClauses(revision string, sections []section) {
	r.Selectors = make(map[string]Selection)
	for _, c := range r.Declaration.Clauses {
		sel := Selection{}
		prefix := literalPrefixes(c.Quote)
		for _, s := range sections {
			if !slices.Equal(c.HeadingPath, s.path) {
				continue
			}
			matched := 0
			for i, b := range s.text {
				matched = advanceLiteral(c.Quote, prefix, matched, b)
				if matched != len(c.Quote) {
					continue
				}
				pos := i + 1 - matched
				sel.Count++
				if sel.Count == 1 {
					first := s.line + bytes.Count(s.text[:pos], []byte("\n"))
					sel.Citation = &Citation{RecordID: r.Index.ID, ClauseID: c.ID, Path: r.Source.Path, Revision: revision,
						HeadingPath: s.path, Quote: c.Quote, Span: Span{first, first + strings.Count(c.Quote, "\n")}}
				}
				matched = prefix[matched-1]
			}
		}
		sel.Valid = sel.Count == 1
		if !sel.Valid {
			sel.Citation = nil
			r.Valid = false
			code := "selector_missing"
			if sel.Count > 1 {
				code = "selector_ambiguous"
			}
			r.Findings = append(r.Findings, Finding{RecordID: r.Index.ID, ClaimID: c.ID, Field: "quote",
				Detail:  fmt.Sprintf("%d literal matches under %q", sel.Count, c.HeadingPath),
				Markers: Markers{Incomplete: ReasonSet{{code, c.ID}: {}}}})
		}
		r.Selectors[c.ID] = sel
	}
}
