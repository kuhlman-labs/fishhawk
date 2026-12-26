package adrratify

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

var (
	// ErrRenderInputInvalid identifies an invalid verdict, count or date.
	ErrRenderInputInvalid = errors.New("invalid render input")
	// ErrDecisionTextUnsafe identifies unsafe prose or a structural change it would cause.
	ErrDecisionTextUnsafe = errors.New("unsafe decision text")
	// ErrEditorialStructure identifies an unusable prior or candidate body.
	ErrEditorialStructure = errors.New("invalid editorial structure")
	// ErrEditorialChanged identifies an edit to bytes protected by ADR-113 D6.
	ErrEditorialChanged = errors.New("protected editorial bytes changed")
)

// RenderInput holds the ordinary ratification inputs. Date is the fixed
// render date. A changed Count requires rendering again from the same base.
type RenderInput struct {
	Verdict      string
	DecisionText string
	Date         string
	Count        int
}

// RenderInputError names the invalid input field.
type RenderInputError struct{ Field string }

func (e *RenderInputError) Error() string { return fmt.Sprintf("%s: %s", e.Unwrap(), e.Field) }
func (*RenderInputError) Unwrap() error   { return ErrRenderInputInvalid }

// DecisionTextError locates a refusal in the supplied text (lexical checks)
// or in the rendered body (structural checks). Lines are one-based.
type DecisionTextError struct {
	Reason string
	Line   int
}

func (e *DecisionTextError) Error() string {
	return fmt.Sprintf("%s at line %d: %s", e.Unwrap(), e.Line, e.Reason)
}

func (*DecisionTextError) Unwrap() error { return ErrDecisionTextUnsafe }

// Render replaces the first unfenced status and the exact Decision content.
// It returns no bytes on refusal. Neither input nor tracker state is modified.
func Render(base []byte, in RenderInput) ([]byte, error) {
	switch {
	case in.Verdict != "accept" && in.Verdict != "reject":
		return nil, &RenderInputError{"verdict"}
	case in.Count < 1:
		return nil, &RenderInputError{"count"}
	case !validDate(in.Date):
		return nil, &RenderInputError{"date"}
	}
	b, err := ValidateBody(base)
	if err != nil {
		return nil, err
	}
	if err := checkDecisionText(in.DecisionText); err != nil {
		return nil, err
	}

	status := slices.IndexFunc(b.lines, func(line bodyLine) bool {
		return !line.fenced && strings.HasPrefix(line.text, "**Status:")
	})
	d := b.decisions[0]
	if status > d.start && status < d.end {
		return nil, &BodyError{status + 1, "status_in_decision"}
	}
	final := b.render(in, status, d)
	// ValidateBody uses scanBoundaries. Compare those exact scans without
	// reclassifying any lines or normalizing the preserved bytes.
	rendered, err := ValidateBody(final)
	if err != nil {
		problem, _ := errors.AsType[*BodyError](err)
		return nil, &DecisionTextError{problem.Reason, problem.Line}
	}
	if !slices.Equal(b.boundaries, rendered.boundaries) {
		// Only the replacement prose can introduce an earlier section end.
		return nil, &DecisionTextError{"boundary_changed", rendered.decisions[0].end + 1}
	}
	return final, nil
}

func checkDecisionText(text string) error {
	if strings.TrimSpace(text) == "" {
		return &DecisionTextError{"blank", 1}
	}
	n := 0
	for line := range strings.SplitSeq(text, "\n") {
		n++
		switch {
		case !utf8.ValidString(line):
			return &DecisionTextError{"invalid_utf8", n}
		case strings.IndexFunc(line, func(r rune) bool { return unsafeRune(r, true) }) >= 0:
			return &DecisionTextError{"unsafe_rune", n}
		case strings.Contains(line, "<!--"):
			return &DecisionTextError{"comment", n}
		case strings.HasPrefix(line, "**Status:"):
			return &DecisionTextError{"status", n}
		case strings.Contains(line, "**Accepted") || strings.Contains(line, "**Rejected"):
			return &DecisionTextError{"disposition", n}
		}
	}
	return nil
}

func (b *Body) render(in RenderInput, status int, d section) []byte {
	statusText, disposition := "**Status: accepted (ratified "+in.Date+").**", "Accepted"
	if in.Verdict == "reject" {
		statusText, disposition = "**Status: rejected ("+in.Date+").**", "Rejected"
	}
	var out bytes.Buffer
	if status < 0 {
		out.WriteString(statusText + "\n\n")
	}
	for i := 0; i < len(b.lines); i++ {
		line := b.lines[i]
		switch i {
		case status:
			out.WriteString(statusText + line.eol)
		case d.start:
			eol := line.eol
			if eol == "" {
				eol = "\n"
			}
			out.WriteString(line.text + eol + eol)
			fmt.Fprintf(&out, "**%s %s** by forge-verified approval (%d of %d; approvers in the ratification comment). %s",
				disposition, in.Date, in.Count, in.Count, in.DecisionText)
			if !strings.HasSuffix(in.DecisionText, "\n") {
				out.WriteString(eol)
			}
			if d.end < len(b.lines) {
				out.WriteString(eol)
			}
			i = d.end - 1
		default:
			out.WriteString(line.text + line.eol)
		}
	}
	return out.Bytes()
}

// EditorialError names the offending body ("prior" or "base") and part.
// Structural failures never expose the ordinary rendering sentinels.
type EditorialError struct {
	Body, Part, Reason string
}

func (e *EditorialError) Error() string {
	return fmt.Sprintf("%s: %s %s: %s", e.Unwrap(), e.Body, e.Part, e.Reason)
}

func (e *EditorialError) Unwrap() error {
	if e.Reason == "bytes_changed" {
		return ErrEditorialChanged
	}
	return ErrEditorialStructure
}

// CheckEditorial compares the raw D6 spans, including headings and line
// terminators. It cannot establish that priorFinal was previously applied.
func CheckEditorial(priorFinal, base []byte) error {
	prior, err := editorialBody("prior", priorFinal)
	if err != nil {
		return err
	}
	next, err := editorialBody("base", base)
	if err != nil {
		return err
	}
	switch {
	case prior.rawSection(prior.recommendations[0]) != next.rawSection(next.recommendations[0]):
		return &EditorialError{"base", "recommendation", "bytes_changed"}
	case prior.rawSection(prior.decisions[0]) != next.rawSection(next.decisions[0]):
		return &EditorialError{"base", "decision", "bytes_changed"}
	case prior.lines[prior.metadata[0]] != next.lines[next.metadata[0]]:
		return &EditorialError{"base", "metadata", "bytes_changed"}
	}
	return nil
}

func editorialBody(name string, raw []byte) (*Body, error) {
	b, err := ValidateBody(raw)
	if err != nil {
		problem, _ := errors.AsType[*BodyError](err)
		return nil, &EditorialError{name, "body", problem.Reason}
	}
	switch {
	case len(b.recommendationAliases) > 0:
		return nil, &EditorialError{name, "recommendation", "recommendation_alias"}
	case len(b.recommendations) == 0:
		return nil, &EditorialError{name, "recommendation", "recommendation_missing"}
	case len(b.recommendations) > 1:
		return nil, &EditorialError{name, "recommendation", "recommendation_multiple"}
	}
	return b, nil
}
