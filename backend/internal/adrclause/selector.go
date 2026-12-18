package adrclause

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionrecord"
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

var (
	// The preference and the two marked alternatives must share a section.
	preferenceRE = regexp.MustCompile(`(?i)^(?:\*\*)?[a-z].*\bprefer .+ over\b`)

	// A legacy addendum names a choice, describes its mechanism, then
	// contrasts per-unit and shared alternatives. Keep this exception
	// local. A list of reasons followed by another list is insufficient.
	choiceRE         = regexp.MustCompile(`(?i)^\*\*decided: [^*]+ is [^*]+\.\*\*(?: |$)`)
	detailRE         = regexp.MustCompile(`^(?:$|\*\*[^*]+\.\*\* |[0-9]+\. )`)
	withdrawalRE     = regexp.MustCompile(`^(?:reverse|withdraw|rescind|revoke|reject) (?:that|this|the|our) (?:decision|choice|adr|record)$`)
	optionListRE     = regexp.MustCompile(`(?i)^- \*\*per-[\w-]+ [^*\r\n]+\.\*\* [^\r\n]+\r?\n- \*\*one shared [^*\r\n]+\.\*\* [^\r\n]+\r?\n\r?\n\*\*[^*\r\n]+\.\*\*\r?\n- \*\*`)
	voteLabel        = `(?i)^(?:final )?(?:outcome|vote|review|verdict|result|decision|update)`
	inlineVoteRE     = regexp.MustCompile(voteLabel + `:[ \t]+(.+)$`)
	standaloneVoteRE = regexp.MustCompile(voteLabel + `[.:]?$`)
	headingRE        = regexp.MustCompile(`^(#{1,6})(?:[ \t]+(.*)|$)`)
	fenceRE          = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
)

// voteStream joins soft wraps only for inference. A label supplies context to
// one adjacent unit. Its words never become part of the subject or predicate.
type voteStream struct {
	pending  strings.Builder
	labelled bool
	emit     func(text string, labelled, options bool)
}

func (s *voteStream) flush() {
	if s.pending.Len() != 0 {
		s.emit(s.pending.String(), s.labelled, false)
		s.pending.Reset()
	}
	s.labelled = false
}

func (s *voteStream) line(text string, rest []byte) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || strings.HasPrefix(trimmed, ">") {
		s.flush()
		return
	}
	item := strings.TrimPrefix(text, listRE.FindString(text))
	label := strings.TrimSpace(strings.ReplaceAll(item, "**", ""))
	if standaloneVoteRE.MatchString(label) {
		s.flush()
		s.labelled = true
		return
	}
	// A transition must drain the old unit even if the new marker will
	// be consumed as a local alternative instead of a vote.
	marker := text == "**Rejected.**"
	styled := labelRE.FindStringSubmatch(text)
	if marker || item != text || choiceRE.MatchString(text) || inlineVoteRE.MatchString(item) ||
		styled != nil && (voteHeading.MatchString(styled[1]) || detailRE.MatchString(text)) {
		if s.pending.Len() != 0 {
			s.flush()
		}
	}
	if marker {
		s.emit(text, s.labelled, optionListRE.Match(rest))
		s.labelled = false
		return
	}
	if s.pending.Len() != 0 {
		s.pending.WriteByte(' ')
	}
	s.pending.WriteString(text)
	stop := strings.TrimSuffix(trimmed, "**")
	if stop != "" && strings.IndexByte(".!?;", stop[len(stop)-1]) >= 0 {
		s.flush()
	}
}

// scanRegion follows decisionrecord's column-zero ATX and fence rules through
// H6. Keep actual levels so a skipped level does not synthesize a heading.
func (r *Record) scanRegion(first, end int) []section {
	var headings [7]string
	var present, accepted [7]bool
	var fence, h2 string
	var sections []section
	var votes []decisionrecord.Status
	var seenContext, choice, outcome, preference bool
	var level, decision int
	stream := voteStream{emit: func(prose string, labelled, options bool) {
		review := outcome || labelled
		if options && choice && !review && strings.HasPrefix(strings.ToLower(headings[level]), "decision addendum") {
			choice = false
			return
		}
		choice = choiceRE.MatchString(prose) || choice && detailRE.MatchString(prose)
		preference = preference || preferenceRE.MatchString(prose)
		optionHeading := ""
		if accepted[decision] && decision < level {
			optionHeading = headings[level]
		}
		if v := leadingStatus(prose); v != "" {
			accepted[decision] = v == decisionrecord.StatusAccepted
			votes = append(votes, v)
		}
		contrary, withdrawn := verdict(prose, r.Index.ID, optionHeading, review, preference)
		if withdrawn {
			choice, preference = false, false
		}
		if len(contrary) != 0 {
			accepted[decision], choice, preference = false, false, false
			votes = append(votes, contrary...)
		}
	}}
	start, line := 0, first
	for raw := range bytes.SplitAfterSeq(r.Region, []byte("\n")) {
		rawText := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
		// Infer only from the prefix covered by the hash. Keep the original
		// lines for metadata evidence, literal selectors and coordinates.
		text := rawText[:min(len(rawText), max(0, end-start))]
		if m := fenceRE.FindStringSubmatch(text); m != nil {
			stream.flush()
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
				choice, preference = false, false
				level = len(m[1])
				title := strings.TrimRight(m[2], " \t")
				clear(accepted[level:])
				headings[level] = title
				present[level] = true
				clear(present[level+1:])
				if level <= 2 {
					h2 = ""
					if level == 2 {
						h2 = title
						// Discard only preamble votes. Legacy records may omit Context.
						if !seenContext && strings.EqualFold(h2, "Context") {
							votes = nil
							seenContext = true
						}
					}
				}
				// Use the closest Decision, but retain the full review
				// context even when an intervening heading skips a level.
				decision, outcome = 0, false
				var path []string
				var parentDecision bool
				for n := 1; n <= level; n++ {
					if !present[n] {
						continue
					}
					if decisionHeading.MatchString(headings[n]) {
						parentDecision = parentDecision || n < level
						decision = n
					}
					outcome = outcome || voteHeading.MatchString(headings[n])
					if n > 1 {
						path = append(path, headings[n])
					}
				}
				if m := inlineVoteRE.FindStringSubmatch(title); parentDecision && m != nil {
					contrary, _ := verdict(m[1], r.Index.ID, "", true, false)
					votes = append(votes, contrary...)
				}
				sections = append(sections, section{path: path, line: line + 1})
				start += len(raw)
				line++
				continue
			}
			r.scanMetadata(h2, text, rawText, line)
			if decision != 0 {
				stream.line(text, r.Region[min(start+len(raw), end):end])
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
	r.confirmStatus(votes)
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
