package adrratify

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionrecord"
)

const (
	proposed       = "**Status: proposed.**\n"
	accepted       = "**Status: accepted (ratified 2026-12-13).**"
	acceptPrefix   = "**Accepted 2026-12-13** by forge-verified approval (2 of 2; approvers in the ratification comment). "
	acceptLine     = acceptPrefix + "Adopt the directory layout."
	renderBase     = proposed + bodyDecision + bodyConsequences
	recommendation = "## Recommendation\nuse directories\n"
)

func acceptInput() RenderInput {
	return RenderInput{Verdict: "accept", DecisionText: "Adopt the directory layout.", Date: "2026-12-13", Count: 2}
}

func renderOK(t *testing.T, base string, in RenderInput) string {
	t.Helper()
	raw := []byte(base)
	final, err := Render(raw, in)
	if err != nil || string(raw) != base {
		t.Fatalf("Render: %v, input changed=%t", err, string(raw) != base)
	}
	return string(final)
}

func wantRender(t *testing.T, base string, in RenderInput, want string) {
	t.Helper()
	if got := renderOK(t, base, in); got != want {
		t.Fatalf("render mismatch: got %q, want %q", got, want)
	}
}

func TestRender_Golden(t *testing.T) {
	wantRender(t, statementFile(t, "testdata/render-base.md"), acceptInput(), statementFile(t, "testdata/render-final-accept.md"))
}

func TestRender_RejectedVariant(t *testing.T) {
	in := acceptInput()
	in.Verdict = "reject"
	in.DecisionText = "Keep a single directory."
	wantRender(t, renderBase, in, "**Status: rejected (2026-12-13).**\n## Decision\n\n"+
		"**Rejected 2026-12-13** by forge-verified approval (2 of 2; approvers in the ratification comment). Keep a single directory.\n\n"+bodyConsequences)
}

func wantExcerpt(t *testing.T, raw, want string) {
	t.Helper()
	got, ok := decisionrecord.DecisionExcerpt([]byte(raw))
	if !ok || string(got) != want {
		t.Errorf("DecisionExcerpt = %q, %t, want %q", got, ok, want)
	}
}

func TestRender_ReadersSeeOneDecision(t *testing.T) {
	base := statementFile(t, "testdata/render-base.md")
	wantExcerpt(t, base, "## Decision\n\n_To be recorded._\n\n")
	wantExcerpt(t, renderOK(t, base, acceptInput()), "## Decision\n\n"+acceptLine+"\n\n")
	for _, old := range []string{"## Decision", "## Decision\nold", "## Decision\nold\n"} {
		before := proposed + bodyConsequences + old
		after := "## Decision\n\n" + acceptLine + "\n"
		wantExcerpt(t, before, old)
		got := renderOK(t, before, acceptInput())
		wantExcerpt(t, got, after)
		if got != accepted+"\n"+bodyConsequences+after {
			t.Errorf("EOF render = %q", got)
		}
	}
}

func TestRender_CRLFKeepsTerminators(t *testing.T) {
	const prefix = "## Context\r\nkeep  \n~~~md\r\n## Decision\r\n~~~\n"
	const old = "## Decision\r\nold\n"
	const suffix = "#\tRisks\r\nraw \t\r\n## Consequences\r\n" + bodyMetadata
	const before = prefix + "**Status:proposed\r\n" + old + suffix
	const decision = "## Decision\r\n\r\n" + acceptLine + "\r\n\r\n"
	wantExcerpt(t, before, old)
	got := renderOK(t, before, acceptInput())
	wantExcerpt(t, got, decision)
	if got != prefix+accepted+"\r\n"+decision+suffix {
		t.Errorf("mixed terminators changed: %q", got)
	}
	const last = "## Decision\r\nold"
	const atEOF = "## Decision\r\n\r\n" + acceptLine + "\r\n"
	wantExcerpt(t, proposed+bodyConsequences+last, last)
	got = renderOK(t, proposed+bodyConsequences+last, acceptInput())
	wantExcerpt(t, got, atEOF)
	if got != accepted+"\n"+bodyConsequences+atEOF {
		t.Errorf("CRLF at EOF: %q", got)
	}
}

func TestRender_FixedDate(t *testing.T) {
	in := acceptInput()
	in.Date, in.Count = "2028-02-29", 1
	wantRender(t, renderBase, in, "**Status: accepted (ratified 2028-02-29).**\n## Decision\n\n"+
		"**Accepted 2028-02-29** by forge-verified approval (1 of 1; approvers in the ratification comment). Adopt the directory layout.\n\n"+bodyConsequences)
}

func TestRender_CountRerenderOnlyCountChanges(t *testing.T) {
	base := statementFile(t, "testdata/render-base.md")
	in := acceptInput()
	first := renderOK(t, base, in)
	in.Count = 13
	wantRender(t, base, in, strings.Replace(first, "2 of 2", "13 of 13", 1))
}

func TestREADMEQuotesItem6(t *testing.T) {
	const digest = "2e70af64fdbe643958d7385b05529bc3dfc5a2fd17b3131325f83fba535eb710"
	_, block, _ := strings.Cut(statementFile(t, "README.md"), "```text\n")
	quote, _, _ := strings.Cut(block, "\n```")
	got := fmt.Sprintf("%x", sha256.Sum256([]byte(quote)))
	if len(quote) != 664 || got != digest {
		t.Errorf("check ADR-169 item 6 on #6353 in adrratify/README.md and %s: got %d bytes, SHA-256 %s", statementSpec, len(quote), got)
	}
}

func onlySentinel(t *testing.T, err, want error) {
	t.Helper()
	for _, sentinel := range []error{ErrRenderInputInvalid, ErrDecisionTextUnsafe, ErrBodyUnrenderable, ErrMetadataLineInvalid, ErrEditorialStructure, ErrEditorialChanged} {
		if errors.Is(err, sentinel) != (sentinel == want) {
			t.Fatalf("got %v, want only %v", err, want)
		}
	}
}

func TestRender_InputRefused(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		in          RenderInput
	}{
		{"empty-verdict", "verdict", RenderInput{"", "ok", "2026-12-13", 2}},
		{"capital", "verdict", RenderInput{"Accept", "ok", "2026-12-13", 2}},
		{"past", "verdict", RenderInput{"accepted", "ok", "2026-12-13", 2}},
		{"zero", "count", RenderInput{"accept", "ok", "2026-12-13", 0}},
		{"negative", "count", RenderInput{"accept", "ok", "2026-12-13", -1}},
		{"empty-date", "date", RenderInput{"accept", "ok", "", 2}},
		{"impossible", "date", RenderInput{"accept", "ok", "2026-02-30", 2}},
		{"year-zero", "date", RenderInput{"accept", "ok", "0000-01-01", 2}},
		{"unpadded", "date", RenderInput{"accept", "ok", "2026-1-05", 2}},
		{"verdict-first", "verdict", RenderInput{}},
		{"count-before-date", "count", RenderInput{Verdict: "accept"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, base := range []string{renderBase, ""} {
				final, err := Render([]byte(base), tc.in)
				var got *RenderInputError
				if final != nil || !errors.As(err, &got) || got.Field != tc.field {
					t.Fatalf("want invalid %s and nil final, got %v, bytes=%d", tc.field, err, len(final))
				}
				onlySentinel(t, err, ErrRenderInputInvalid)
			}
		})
	}
}

func wantTextError(t *testing.T, base string, in RenderInput, reason string, line int) {
	t.Helper()
	final, err := Render([]byte(base), in)
	var got *DecisionTextError
	if final != nil || !errors.Is(err, ErrDecisionTextUnsafe) || !errors.As(err, &got) || *got != (DecisionTextError{reason, line}) {
		t.Fatalf("want nil final and ErrDecisionTextUnsafe %s line %d, got bytes=%d, unsafe=%t, err=%v", reason, line, len(final), errors.Is(err, ErrDecisionTextUnsafe), err)
	}
	onlySentinel(t, err, ErrDecisionTextUnsafe)
}

func TestRender_DecisionTextUnsafe(t *testing.T) {
	for _, tc := range []struct {
		name, text, reason string
		line               int
	}{
		{"empty", "", "blank", 1},
		{"whitespace", " \t\n\u00a0", "blank", 1},
		{"invalid", "ok\nx\xff", "invalid_utf8", 2},
		{"control", "ok\nx\x01", "unsafe_rune", 2},
		{"bidi", "a\u202eb", "unsafe_rune", 1},
		{"comment", "ok\nx <!-- x -->", "comment", 2},
		{"status", "ok\n**Status:other", "status", 2},
		{"rejected", "ok\nx **Rejected", "disposition", 2},
		{"accepted", "x **Accepted", "disposition", 1},
		{"first-line-wins", "ok\nx <!-- x -->\n\xff", "comment", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := acceptInput()
			in.DecisionText = tc.text
			if tc.name == "accepted" {
				in.Verdict = "reject"
			}
			wantTextError(t, renderBase, in, tc.reason, tc.line)
		})
	}
}

func TestSafety_ConsistentAcrossStatementAndDecisionText(t *testing.T) {
	for _, tc := range []struct {
		name, value, statement, decision string
	}{
		{"control", "\x01", "unsafe_rune", "unsafe_rune"},
		{"tab", "\t", "whitespace", ""},
		{"lf", "\n", "whitespace", ""},
		{"cr", "\r", "whitespace", "unsafe_rune"},
		{"del", "\x7f", "unsafe_rune", "unsafe_rune"},
		{"nel", "\u0085", "whitespace", "unsafe_rune"},
		{"nbsp", "\u00a0", "whitespace", ""},
		{"format", "\u200b", "unsafe_rune", "unsafe_rune"},
		{"bidi", "\u202e", "unsafe_rune", "unsafe_rune"},
		{"line", "\u2028", "whitespace", "unsafe_rune"},
		{"paragraph", "\u2029", "whitespace", "unsafe_rune"},
		{"bom", "\ufeff", "unsafe_rune", "unsafe_rune"},
		{"tag", "\U000e0041", "unsafe_rune", "unsafe_rune"},
		{"invalid", "\xff", "invalid_utf8", "invalid_utf8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := acceptInput()
			in.DecisionText = "a" + tc.value + "b"
			refuseValue(t, "subject", "github:"+in.DecisionText, tc.statement)
			if tc.decision != "" {
				wantTextError(t, renderBase, in, tc.decision, 1)
				return
			}
			wantRender(t, renderBase, in, accepted+"\n## Decision\n\n"+acceptPrefix+in.DecisionText+"\n\n"+bodyConsequences)
		})
	}
}

func wantBodyRefusal(t *testing.T, base string, in RenderInput, line int, reason string, sentinel error) {
	t.Helper()
	final, err := Render([]byte(base), in)
	var got *BodyError
	if final != nil || !errors.As(err, &got) || *got != (BodyError{line, reason}) {
		t.Fatalf("want nil final and %s line %d, got bytes=%d, err=%v, KEEP-RISK lost=%t", reason, line, len(final), err,
			final != nil && strings.Contains(base, "KEEP-RISK") && !bytes.Contains(final, []byte("KEEP-RISK")))
	}
	onlySentinel(t, err, sentinel)
}

// Exercise both orders of the actual Decision and a fenced example,
// including markers on which the two readers disagree.
const (
	listFence     = "- ```\n  sample\n  ```\n" + bodyDecision + "```\n## Decision\n```\n" + bodyConsequences
	indentedFence = "  ```\n## Decision\n  ```\n" + bodyDecision + bodyConsequences
	toggleFence   = "```\n~~~\n## Decision\n```\n" + bodyDecision + bodyConsequences
	incidental    = "### D7. Route the failure to a decision\n"
	nbspRisks     = "**Status: proposed.**\n## Decision\nold\n##\u00a0Risks\nKEEP-RISK\n## Consequences\n" + bodyMetadata + "\n"
)

func TestRender_BaseRefused(t *testing.T) {
	for _, tc := range []struct {
		name, base, reason string
		line               int
	}{
		{"alias", renderBase + "## Decision (addendum)\n", "decision_alias", 6},
		{"plural", "## Decisions\n" + renderBase, "decision_alias", 1},
		{"missing", proposed + bodyConsequences, "decision_missing", 4},
		{"duplicate", renderBase + bodyDecision, "decision_multiple", 6},
		{"indented-after", bodyDecision + "- item\n\n  ~~~\n## Risks\n  ~~~\n" + bodyConsequences, "fence_disagreement", 5},
		{"toggle-after", bodyDecision + "~~~\n~~~info\n## Risks\n~~~\n" + bodyConsequences, "fence_disagreement", 4},
		{"container", listFence, "container_fence", 1},
		{"indented-fence", indentedFence, "fence_disagreement", 1},
		{"toggle", toggleFence, "fence_disagreement", 2},
		{"incidental", bodyDecision + incidental + bodyConsequences, "decision_alias", 3},
		{"indented-risks", bodyDecision + "  ## Risks\nKEEP-RISK\n" + bodyConsequences, "indented_atx_heading", 3},
		{"html", bodyDecision + "<div>\n" + bodyConsequences, "html_block", 3},
		{"comment", "<!--\n" + bodyDecision + "-->\n" + bodyConsequences, "html_comment_unclosed", 1},
		{"comment-tail", bodyDecision + "<!-- x --><details>\n" + bodyConsequences, "html_block", 3},
		{"nbsp-risks", nbspRisks, "heading_whitespace", 4},
		{"nbsp-risks-crlf", strings.ReplaceAll(nbspRisks, "\n", "\r\n"), "heading_whitespace", 4},
		{"nbsp-risks-h1", strings.Replace(nbspRisks, "##\u00a0", "#\u00a0", 1), "heading_whitespace", 4},
		{"nbsp-risks-h1-crlf", strings.ReplaceAll(strings.Replace(nbspRisks, "##\u00a0", "#\u00a0", 1), "\n", "\r\n"), "heading_whitespace", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantBodyRefusal(t, tc.base, acceptInput(), tc.line, tc.reason, ErrBodyUnrenderable)
		})
	}
	t.Run("absent", func(t *testing.T) {
		wantBodyRefusal(t, bodyDecision+"## Consequences\n", acceptInput(), 4, "metadata_absent", ErrMetadataLineInvalid)
	})
	t.Run("malformed", func(t *testing.T) {
		wantBodyRefusal(t, strings.Replace(renderBase, "[]", "null", 1), acceptInput(), 5, "metadata_malformed", ErrMetadataLineInvalid)
	})
}

func TestRender_RefusalOrder(t *testing.T) {
	in := acceptInput()
	in.DecisionText = ""
	wantBodyRefusal(t, nbspRisks, in, 4, "heading_whitespace", ErrBodyUnrenderable)
	wantTextError(t, bodyDecision+proposed+bodyConsequences, in, "blank", 1)
	in.DecisionText = "ok\n## Notes\n<div>"
	wantTextError(t, renderBase, in, "html_block", 6)
}

func TestRender_DecisionTextStructure(t *testing.T) {
	// In renderBase the new prose begins on line 4. No invalid example
	// creates a recognized boundary. Notes passes validation but adds one.
	for _, tc := range []struct{ name, second, reason string }{
		{"setext", "---", "setext_underline"},
		{"alias", "### Decision notes", "decision_alias"},
		{"html", "<div>", "html_block"},
		{"indented", "  ## x", "indented_atx_heading"},
		{"container", "- ```", "container_fence"},
		{"nbsp-risks", "##\u00a0Risks\nKEEP-RISK", "heading_whitespace"},
		{"notes", "## Notes", "boundary_changed"},
		{"space", "# Risks\nKEEP-RISK", "boundary_changed"},
		{"tab", "##\tRisks\nKEEP-RISK", "boundary_changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := acceptInput()
			in.DecisionText = "ok\n" + tc.second
			wantTextError(t, renderBase, in, tc.reason, 5)
		})
	}
	t.Run("unclosed", func(t *testing.T) {
		in := acceptInput()
		in.DecisionText = "ok\n~~~"
		wantTextError(t, proposed+bodyConsequences+bodyDecision, in, "fence_unclosed", 7)
	})
	t.Run("metadata", func(t *testing.T) {
		in := acceptInput()
		in.DecisionText = "ok\n" + bodyMetadata
		wantTextError(t, proposed+bodyConsequences+bodyDecision, in, "metadata_duplicate", 7)
	})
}

func TestRender_StatusLine(t *testing.T) {
	const rest = "## Decision\n\n" + acceptLine + "\n\n" + bodyConsequences
	const example = "~~~\n**Status: example\n~~~\n"
	for _, tc := range []struct{ name, base, want string }{
		{"ordinary", renderBase, accepted + "\n" + rest},
		{"malformed", "**Status:proposed\n" + bodyDecision + bodyConsequences, accepted + "\n" + rest},
		{"absent", bodyDecision + bodyConsequences, accepted + "\n\n" + rest},
		{"fenced", example + renderBase, example + accepted + "\n" + rest},
		{"first", renderBase + "**Status: later", accepted + "\n" + rest + "**Status: later"},
		{"after", bodyDecision + bodyConsequences + "**Status: last", rest + accepted},
		{"midline", "quote **Status: proposed\n" + bodyDecision + bodyConsequences, accepted + "\n\nquote **Status: proposed\n" + rest},
	} {
		t.Run(tc.name, func(t *testing.T) { wantRender(t, tc.base, acceptInput(), tc.want) })
	}
	t.Run("status_in_decision", func(t *testing.T) {
		wantBodyRefusal(t, bodyDecision+proposed+bodyConsequences, acceptInput(), 3, "status_in_decision", ErrBodyUnrenderable)
	})
}

func TestRender_DecisionTextVerbatim(t *testing.T) {
	in := acceptInput()
	in.DecisionText = "\n\tDetails\n- first\n### Rationale\n```md\n## x\n<div>\n##\u00a0Risks\nKEEP-RISK\n```\n"
	wantRender(t, renderBase, in, accepted+"\n## Decision\n\n"+acceptPrefix+in.DecisionText+"\n"+bodyConsequences)
	in.DecisionText = "  keep \t\n\n"
	wantRender(t, proposed+bodyConsequences+"## Decision\r\n", in, accepted+"\n"+bodyConsequences+"## Decision\r\n\r\n"+acceptPrefix+in.DecisionText)
}

func TestRender_RisksPreserved(t *testing.T) {
	for _, heading := range []string{"# Risks", "## Risks", "#\tRisks", "##\tRisks"} {
		for _, eol := range []string{"\n", "\r\n"} {
			risks := heading + eol + "KEEP-RISK" + eol
			base := proposed + recommendation + bodyDecision + risks + bodyConsequences
			wantRender(t, base, acceptInput(), accepted+"\n"+recommendation+"## Decision\n\n"+acceptLine+"\n\n"+risks+bodyConsequences)
			if err := CheckEditorial([]byte(base), []byte(strings.Replace(base, "KEEP-RISK", "edit", 1))); err != nil {
				t.Errorf("Risks edit for %q: %v", heading, err)
			}
		}
	}
}

func wantEditorialError(t *testing.T, prior, base string, want EditorialError, sentinel error) {
	t.Helper()
	err := CheckEditorial([]byte(prior), []byte(base))
	var got *EditorialError
	var body *BodyError
	if !errors.As(err, &got) || *got != want || errors.As(err, &body) {
		t.Fatalf("want %v, got %v", &want, err)
	}
	onlySentinel(t, err, sentinel)
}

func TestCheckEditorial(t *testing.T) {
	const context = "## Context\nbefore\n"
	const decision = "## Decision\n\n" + acceptLine + "\n\n"
	const valid = accepted + "\n" + context + recommendation + decision + bodyConsequences
	for _, base := range []string{valid, strings.Replace(valid, "before", "after", 1), valid + "~~~\n## Recommendation (draft)\n##\u00a0Risks\n~~~\n"} {
		if err := CheckEditorial([]byte(valid), []byte(base)); err != nil {
			t.Errorf("unchanged protected bytes: %v", err)
		}
		wantExcerpt(t, valid, decision)
		wantExcerpt(t, base, decision)
	}

	// Substantive edits isolate each span. A terminator change alone
	// preserves H but must still fail the byte comparison.
	const metadata = bodyMetadata + "\n"
	const changedMetadata = "- **Record metadata.** amends: [\"ADR-999\"]; supersedes: []; applies_to: []\n"
	for _, tc := range []struct{ part, span, edit string }{
		{"recommendation", recommendation, "## Recommendation\nuse files\n"},
		{"decision", decision, "## Decision\nnew\n"},
		{"metadata", metadata, changedMetadata},
	} {
		t.Run(tc.part, func(t *testing.T) {
			want := EditorialError{"base", tc.part, "bytes_changed"}
			wantEditorialError(t, valid, strings.Replace(valid, tc.span, tc.edit, 1), want, ErrEditorialChanged)
			for _, change := range []string{strings.Replace(tc.span, "\n", "\r\n", 1), strings.TrimSuffix(tc.span, "\n") + "\r\n"} {
				base := strings.Replace(valid, tc.span, change, 1)
				if H([]byte(base)) != H([]byte(valid)) {
					t.Fatal("terminator-only edit changed H")
				}
				wantEditorialError(t, valid, base, want, ErrEditorialChanged)
			}
		})
	}
	t.Run("order", func(t *testing.T) {
		both := strings.Replace(strings.Replace(valid, metadata, changedMetadata, 1), decision, bodyDecision, 1)
		wantEditorialError(t, valid, both, EditorialError{"base", "decision", "bytes_changed"}, ErrEditorialChanged)
		all := strings.Replace(both, "use directories", "use files", 1)
		wantEditorialError(t, valid, all, EditorialError{"base", "recommendation", "bytes_changed"}, ErrEditorialChanged)
	})

	const decorated = "## Recommendation (decided now)\n" + renderBase
	t.Run("decorated-ordinary", func(t *testing.T) {
		wantRender(t, decorated, acceptInput(), "## Recommendation (decided now)\n"+accepted+"\n## Decision\n\n"+acceptLine+"\n\n"+bodyConsequences)
	})
	for _, tc := range []struct{ name, bad, part, reason string }{
		{"addendum", valid + "## Decision (addendum)\n", "body", "decision_alias"},
		{"list-fence", recommendation + listFence, "body", "container_fence"},
		{"indented-fence", recommendation + indentedFence, "body", "fence_disagreement"},
		{"toggle-fence", recommendation + toggleFence, "body", "fence_disagreement"},
		{"comment", recommendation + "<!--\n" + decision + "-->\n" + bodyConsequences, "body", "html_comment_unclosed"},
		{"indented-after", recommendation + bodyDecision + "- item\n\n  ~~~\n## Risks\n  ~~~\n" + bodyConsequences, "body", "fence_disagreement"},
		{"toggle-after", recommendation + bodyDecision + "~~~\n~~~info\n## Risks\n~~~\n" + bodyConsequences, "body", "fence_disagreement"},
		{"incidental", valid + incidental, "body", "decision_alias"},
		{"metadata-absent", strings.TrimSuffix(valid, metadata), "body", "metadata_absent"},
		{"alias", valid + "## Recommendation (addendum)\n", "recommendation", "recommendation_alias"},
		{"folded", valid + "### RECOMMENDATİON\n", "recommendation", "recommendation_alias"},
		{"decorated", decorated, "recommendation", "recommendation_alias"},
		{"missing", renderBase, "recommendation", "recommendation_missing"},
		{"duplicate", recommendation + valid, "recommendation", "recommendation_multiple"},
		{"alias-before-count", recommendation + valid + "# recommendation\n", "recommendation", "recommendation_alias"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := EditorialError{"prior", tc.part, tc.reason}
			wantEditorialError(t, tc.bad, tc.bad, want, ErrEditorialStructure)
			wantEditorialError(t, tc.bad, valid, want, ErrEditorialStructure)
			want.Body = "base"
			wantEditorialError(t, valid, tc.bad, want, ErrEditorialStructure)
		})
	}
	const bad = recommendation + nbspRisks
	good := strings.Replace(bad, "\u00a0", " ", 1)
	for _, tc := range []struct{ name, prior, base, side string }{
		{"risks-prior", bad, good, "prior"},
		{"risks-base", good, bad, "base"},
		{"risks-both", bad, bad, "prior"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantEditorialError(t, tc.prior, tc.base, EditorialError{tc.side, "body", "heading_whitespace"}, ErrEditorialStructure)
		})
	}
	t.Run("prior-first", func(t *testing.T) {
		wantEditorialError(t, decorated, bad, EditorialError{"prior", "recommendation", "recommendation_alias"}, ErrEditorialStructure)
	})
}
