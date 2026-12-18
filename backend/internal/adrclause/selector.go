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
	choiceRE     = regexp.MustCompile(`(?i)^\*\*decided: [^*]+ is [^*]+\.\*\*(?: |$)`)
	detailRE     = regexp.MustCompile(`^(?:$|\*\*[^*]+\.\*\* |[0-9]+\. )`)
	withdrawalRE = regexp.MustCompile(`(?i)\b(?:reverse|withdraw|rescind|revoke|reject) (?:that|this|the|our) (?:decision|choice|adr|record)\b`)
	optionListRE = regexp.MustCompile(`(?i)^- \*\*per-[\w-]+ [^*\r\n]+\.\*\* [^\r\n]+\r?\n- \*\*one shared [^*\r\n]+\.\*\* [^\r\n]+\r?\n\r?\n\*\*[^*\r\n]+\.\*\*\r?\n- \*\*`)
	headingRE    = regexp.MustCompile(`^(#{1,6})(?:[ \t]+(.*)|$)`)
	fenceRE      = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
)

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
	start, line := 0, first
	for raw := range bytes.SplitAfterSeq(r.Region, []byte("\n")) {
		rawText := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
		// Infer only from the prefix covered by the hash. Keep the original
		// lines for metadata evidence, literal selectors and coordinates.
		text := rawText[:min(len(rawText), max(0, end-start))]
		if m := fenceRE.FindStringSubmatch(text); m != nil {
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
				for n := 1; n <= level; n++ {
					if !present[n] {
						continue
					}
					if decisionHeading.MatchString(headings[n]) {
						decision = n
					}
					outcome = outcome || voteHeading.MatchString(headings[n])
					if n > 1 {
						path = append(path, headings[n])
					}
				}
				sections = append(sections, section{path: path, line: line + 1})
				start += len(raw)
				line++
				continue
			}
			r.scanMetadata(h2, text, rawText, line)
			if decision != 0 {
				// A review or outcome anywhere on the path takes priority
				// even over an otherwise intact local choice.
				if !outcome && text == "**Rejected.**" && choice && strings.HasPrefix(strings.ToLower(headings[level]), "decision addendum") &&
					optionListRE.Match(r.Region[start+len(raw):]) {
					choice = false
				} else {
					withdrawn := withdrawalRE.MatchString(text)
					choice = (choiceRE.MatchString(text) || choice && detailRE.MatchString(text)) && !withdrawn
					preference = (preference || preferenceRE.MatchString(text)) && !withdrawn
					optionHeading := ""
					if accepted[decision] && decision < level {
						optionHeading = headings[level]
					}
					for _, v := range [...]decisionrecord.Status{leadingStatus(text), verdict(text, r.Index.ID, optionHeading, outcome, preference)} {
						if v != "" {
							accepted[decision] = v == decisionrecord.StatusAccepted
							votes = append(votes, v)
						}
					}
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
	r.confirmStatus(votes)
	r.compareMetadata()
	return sections
}

func (r *Record) selectClauses(revision string, sections []section) {
	r.Selectors = make(map[string]Selection)
	for _, c := range r.Declaration.Clauses {
		sel := Selection{}
		for _, s := range sections {
			if !slices.Equal(c.HeadingPath, s.path) {
				continue
			}
			for offset := 0; offset < len(s.text); {
				i := bytes.Index(s.text[offset:], []byte(c.Quote))
				if i < 0 {
					break
				}
				pos := offset + i
				sel.Count++
				if sel.Count == 1 {
					first := s.line + bytes.Count(s.text[:pos], []byte("\n"))
					sel.Citation = &Citation{RecordID: r.Index.ID, ClauseID: c.ID, Path: r.Source.Path, Revision: revision,
						HeadingPath: s.path, Quote: c.Quote, Span: Span{first, first + strings.Count(c.Quote, "\n")}}
				}
				offset = pos + 1 // Count overlapping literals too.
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
