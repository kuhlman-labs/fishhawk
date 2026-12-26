package adrratify

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// H returns the lowercase ADR-113 body digest. Only CRLF, document-end
// Unicode whitespace and the final LF are normalized. U+001F survives.
// RegionSHA256 in backend/internal/adrclause/source.go is a second
// implementation of H. #4637 owns a shared conformance test over these vectors.
func H(body []byte) string {
	lf := bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n"))
	return fmt.Sprintf("%x", sha256.Sum256(append(bytes.TrimRightFunc(lf, unicode.IsSpace), '\n')))
}

var (
	// ErrBodyUnrenderable identifies a structural or Decision refusal.
	ErrBodyUnrenderable = errors.New("adr_body_unrenderable")
	// ErrMetadataLineInvalid identifies a Consequences or record-metadata refusal.
	ErrMetadataLineInvalid = errors.New("adr_metadata_line_invalid")
)

// BodyError identifies the first refusal. Line is one-based. EOF is the
// position after the last byte (the next line after a terminating LF).
type BodyError struct {
	Line   int
	Reason string
}

func (e *BodyError) Error() string {
	return fmt.Sprintf("%s at line %d: %s", e.Unwrap(), e.Line, e.Reason)
}

func (e *BodyError) Unwrap() error {
	if strings.HasPrefix(e.Reason, "consequences_") || strings.HasPrefix(e.Reason, "metadata_") {
		return ErrMetadataLineInvalid
	}
	return ErrBodyUnrenderable
}

// Body is a snapshot of the validated bytes. Line indexes are zero-based.
// The complete raw line is text + eol, even at an unterminated EOF.
type Body struct {
	lines                 []bodyLine
	boundaries            []string
	decisions             []section
	consequences          []section
	recommendations       []section
	recommendationAliases []int
	metadata              []int
	unclosed              int // one-based opener, zero outside a fence
}

type bodyLine struct {
	text, eol    string
	fenced       bool // includes both delimiters
	disagreement bool
}

type section struct {
	start, end int // heading through the line before end
}

func (b *Body) rawSection(s section) string {
	var out strings.Builder
	for _, line := range b.lines[s.start:s.end] {
		out.WriteString(line.text)
		out.WriteString(line.eol)
	}
	return out.String()
}

const metadataMarker = "**Record metadata.**"

var (
	boundary = regexp.MustCompile(`^#{1,2}[ \t]`)
	// Go's case-insensitive regexps use Unicode simple folding. Python also
	// matches dotted and dotless I against i.
	decisionWord       = regexp.MustCompile(`(?i)dec[iİı]s[iİı]on`)
	recommendationWord = regexp.MustCompile(`(?i)recommendat[iİı]on`)
	fenceRun           = regexp.MustCompile("^(```+|~~~+)")
	containerFence     = regexp.MustCompile("^ {0,3}(?:>[ \t]*|(?:[-+*]|[0-9]{1,9}[.)])[ \t]+)+(?:```|~~~)")
	indentedHeading    = regexp.MustCompile(`^ {1,3}#{1,2}([ \t]|$)`)
	atxHeading         = regexp.MustCompile(`^ {0,3}#{1,6}([ \t]|$)`)
	setext             = regexp.MustCompile(`^ {0,3}(=+|-+)[ \t]*$`)
	htmlStart          = regexp.MustCompile(`^ {0,3}<[!?/A-Za-z]`)
)

func pythonSpace(r rune) bool {
	return unicode.IsSpace(r) || ('\x1c' <= r && r <= '\x1f')
}

// scripts/check-adr toggles on every whitespace-prefixed marker. Compare
// that with decisionrecord.nextFence even inside an example. Any indentation
// is outside the supported subset, even when both readers would toggle.
func nextBodyFence(open, text string) (next string, disagreement bool) {
	left := strings.TrimLeftFunc(text, pythonSpace)
	run := fenceRun.FindString(left)
	if run == "" {
		return open, false
	}
	tail := left[len(run):]
	next = open
	if open == "" {
		if run[0] != '`' || !strings.Contains(tail, "`") {
			next = run
		}
	} else if strings.HasPrefix(run, open) && strings.Trim(tail, " \t") == "" {
		next = ""
	}
	return next, len(left) != len(text) || next == open
}

// scanBoundaries never refuses or normalizes a heading. Validation and
// comparison use the same ordered boundary text and fence state.
func scanBoundaries(raw []byte) *Body {
	b := new(Body)
	var open string
	var starts []int
	for rawLine := range strings.SplitAfterSeq(string(raw), "\n") {
		text := strings.TrimSuffix(rawLine, "\n")
		if len(text) < len(rawLine) {
			text = strings.TrimSuffix(text, "\r")
		}
		i := len(b.lines)
		next, disagree := nextBodyFence(open, text)
		fenced := open != "" || next != ""
		if open != next {
			if next == "" {
				b.unclosed = 0
			} else {
				b.unclosed = i + 1
			}
		}
		open = next
		b.lines = append(b.lines, bodyLine{text, rawLine[len(text):], fenced, disagree})
		if fenced {
			continue
		}
		if boundary.MatchString(text) {
			starts = append(starts, i)
			b.boundaries = append(b.boundaries, text)
		}
		if strings.HasPrefix(text, "#") && text != "## Recommendation" && recommendationWord.MatchString(text) {
			b.recommendationAliases = append(b.recommendationAliases, i)
		}
		if strings.Contains(text, metadataMarker) {
			b.metadata = append(b.metadata, i)
		}
	}

	starts = append(starts, len(b.lines))
	for i, heading := range b.boundaries {
		s := section{starts[i], starts[i+1]}
		switch heading {
		case "## Decision":
			b.decisions = append(b.decisions, s)
		case "## Consequences":
			b.consequences = append(b.consequences, s)
		case "## Recommendation":
			b.recommendations = append(b.recommendations, s)
		}
	}
	return b
}

// ValidateBody checks an inert subset STRICTER than ADR-113.
// It refuses ADR-113's own body (indented fences). Incidental
// headings containing "decision" trigger decision_alias. Container fences,
// setext headings and line-start HTML are also restricted. A decorated
// Recommendation heading is recorded here and refused for editorial use.
//
// The campaign coordinator allowed this subset for inert code only on
// 2026-12-25. Activation is blocked until the Captain rules on the stricter
// checks (#6358). Control, format and bidi characters in the base body are
// hashed but not refused as a class. #6358 must settle this before activation.
func ValidateBody(raw []byte) (*Body, error) {
	b := scanBoundaries(raw)
	for i, line := range b.lines {
		if reason := b.lineProblem(i, line); reason != "" {
			return nil, &BodyError{i + 1, reason}
		}
	}
	eof := bytes.Count(raw, []byte("\n")) + 1
	switch {
	case b.unclosed != 0:
		return nil, &BodyError{b.unclosed, "fence_unclosed"}
	case len(b.decisions) == 0:
		return nil, &BodyError{eof, "decision_missing"}
	case len(b.decisions) > 1:
		return nil, &BodyError{b.decisions[1].start + 1, "decision_multiple"}
	case len(b.consequences) == 0:
		return nil, &BodyError{eof, "consequences_missing"}
	case len(b.consequences) > 1:
		return nil, &BodyError{b.consequences[1].start + 1, "consequences_multiple"}
	case len(b.metadata) == 0:
		return nil, &BodyError{eof, "metadata_absent"}
	case len(b.metadata) > 1:
		return nil, &BodyError{b.metadata[1] + 1, "metadata_duplicate"}
	}
	i, s := b.metadata[0], b.consequences[0]
	if i <= s.start || i >= s.end {
		return nil, &BodyError{i + 1, "metadata_outside_consequences"}
	}
	if !validMetadata(b.lines[i].text) {
		return nil, &BodyError{i + 1, "metadata_malformed"}
	}
	return b, nil
}

func (b *Body) lineProblem(i int, line bodyLine) string {
	text := line.text
	switch {
	case strings.Contains(text, "\r"):
		return "lone_cr"
	case line.disagreement:
		return "fence_disagreement"
	case line.fenced:
		return ""
	case containerFence.MatchString(text):
		return "container_fence"
	case indentedHeading.MatchString(text):
		return "indented_atx_heading"
	case setext.MatchString(text) && i > 0 && b.lines[i-1].canBeSetextTitle():
		return "setext_underline"
	case strings.HasPrefix(text, "#"):
		tail := strings.TrimPrefix(strings.TrimPrefix(text, "#"), "#")
		if tail == "" {
			return "empty_heading"
		}
		r, _ := utf8.DecodeRuneInString(tail)
		if pythonSpace(r) && r != ' ' && r != '\t' {
			return "heading_whitespace"
		}
		if text != "## Decision" && decisionWord.MatchString(text) {
			return "decision_alias"
		}
	}
	return htmlProblem(text)
}

func (line bodyLine) canBeSetextTitle() bool {
	return !line.fenced && strings.TrimSpace(line.text) != "" &&
		!atxHeading.MatchString(line.text) && !setext.MatchString(line.text)
}

func htmlProblem(text string) string {
	for rest := text; ; {
		_, comment, found := strings.Cut(rest, "<!--")
		if !found {
			break
		}
		var ended bool
		_, rest, ended = strings.Cut(comment, "-->")
		if !ended {
			return "html_comment_unclosed"
		}
	}
	if htmlStart.MatchString(text) {
		left := strings.TrimLeft(text, " ")
		before, tail, _ := strings.Cut(left, "-->")
		if !strings.HasPrefix(before, "<!--") || strings.Trim(tail, " \t") != "" {
			return "html_block"
		}
	}
	return ""
}

func validMetadata(text string) bool {
	rest := text
	for _, field := range []struct {
		prefix string
		valid  func([]string) bool
	}{
		{"- " + metadataMarker + " amends: ", validRecordIDs},
		{"; supersedes: ", validRecordIDs},
		{"; applies_to: ", validGlobs},
	} {
		value, ok := strings.CutPrefix(rest, field.prefix)
		if !ok || !strings.HasPrefix(value, "[") {
			return false
		}
		// Consume exactly one array. Separators inside a glob are data.
		dec := jsontext.NewDecoder(strings.NewReader(value))
		var items []string
		// A null element decodes to the empty string, invalid for both
		// an ADR ID and a glob.
		if err := json.UnmarshalDecode(dec, &items); err != nil || !field.valid(items) {
			return false
		}
		rest = value[dec.InputOffset():]
	}
	return rest == ""
}

func validRecordIDs(ids []string) bool {
	for _, id := range ids {
		if !adrID.MatchString(id) {
			return false
		}
	}
	return true
}

// Match adrclause.validateGlobs, including its validText check.
func validGlobs(globs []string) bool {
	for _, glob := range globs {
		if strings.TrimSpace(glob) == "" || strings.ContainsRune(glob, utf8.RuneError) {
			return false
		}
	}
	return len(globs) == 0 || (spec.Predicate{Paths: globs}).Validate("applies_to") == nil
}
