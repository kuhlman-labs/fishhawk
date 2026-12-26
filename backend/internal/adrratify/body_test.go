package adrratify

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionrecord"
)

func TestH_Vectors(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"crlf", "a\r\nb", "911169ddaaf146aff539f58c26c489af3b892dff0fe283c1c264c65ae5aa59a2"},
		{"interior-space", "a \r\n b", "12df02156625bc3e04c2cfcb5460807a07fd50199a41abf30aa1bf78abd444fe"},
		{"interior-blank", "a\r\n\nb", "770423513bd0765c18e500000baec91976bcd8267a245437b32572665c6ac370"},
		{"trim", "a\r\n \r\n", "87428fc522803d31065e7bce3cf03fe475096631e5e07bbd7a0fde60c4cf25c7"},
		{"nbsp", "a\u00a0", "87428fc522803d31065e7bce3cf03fe475096631e5e07bbd7a0fde60c4cf25c7"},
		{"cr", "a\rb", "367d1c77eadc1495a7db4200f46a8b90ea1fa926282722d308c05a65098a4112"},
		{"hard-break", "a  \nb", "9f2e813b5986f8c130d12544d87c621a1d0c12ecb5ab0120c88f448e4e36ab2d"},
		{"empty", "", "01ba4719c80b6fe911b091a7c05124b64eeece964e09c058ef8f9805daca546b"},
		{"unit-separator", "a\x1f", "e4cbe34779a395bb0bbe7775d3be8c690685755d8076969645354b1d857ff499"},
		{"leading", "\n\nx", "a40b5589696323f6e193143afa749d8ab7d3023e9a2e2eaa511b8098a6f16190"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := H([]byte(tc.body)); got != tc.want {
				t.Fatalf("H = %s, want %s", got, tc.want)
			}
		})
	}
}

const (
	bodyMetadata     = "- **Record metadata.** amends: []; supersedes: []; applies_to: []"
	bodyDecision     = "## Decision\nold\n"
	bodyConsequences = "## Consequences\n" + bodyMetadata + "\n"
)

func requireBody(t *testing.T, input, decision, metadata string) *Body {
	t.Helper()
	raw := []byte(input)
	b, err := ValidateBody(raw)
	if err != nil || b == nil {
		t.Fatalf("valid body refused: %v", err)
	}
	clear(raw) // The result must retain the bytes it validated.
	var lines strings.Builder
	for _, line := range b.lines {
		lines.WriteString(line.text + line.eol)
	}
	if lines.String() != input {
		t.Fatalf("raw lines changed: %q", lines.String())
	}
	if len(b.decisions) != 1 || len(b.consequences) != 1 || len(b.metadata) != 1 {
		t.Fatalf("wrong spans: %+v", b)
	}
	if got := b.rawSection(b.decisions[0]); got != decision {
		t.Fatalf("Decision = %q, want %q", got, decision)
	}
	if got, ok := decisionrecord.DecisionExcerpt([]byte(input)); !ok || string(got) != decision {
		t.Fatalf("DecisionExcerpt = %q, %t, want %q", got, ok, decision)
	}
	meta := b.lines[b.metadata[0]]
	if meta.fenced || meta.text+meta.eol != metadata {
		t.Fatalf("metadata = %+v, want %q", meta, metadata)
	}
	return b
}

func TestValidateBody_Accepted(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{"backtick", "```go\n## Decision (addendum)\n```` \t\n"},
		{"tilde", "~~~~info `\n## Decision\n## Consequences\n" + bodyMetadata + "\n~~~~~\n"},
		{"fenced", "```\n<div>\n<!--\n  ## Risks\n- ```\n> ~~~\n#\nRisks\n===\n```\n"},
		{"short-run", "``\n~~\n"},
		{"four-spaces", "    ## Risks\n    <div>\n"},
		{"delimiter", "---\n\n---\n===\n### Notes\n---\n"},
		{"after-fence", "~~~\nx\n~~~\n---\n"},
		{"inline", "a < b\ninline <!-- a --> text <!-- b -->\n"},
		{"intake", "<!-- fishhawk-intake:v1 {} -->\n   <!-- fishhawk-intake:v1 {} --> \t\n"},
		{"base-characters", "a\x01b\u200bc\u202ed\xff\n"},
		{"noncontainers", "1234567890. ```\n-~~~\n    > ~~~\n"},
	} {
		for _, eol := range []string{"\n", "\r\n"} {
			t.Run(fmt.Sprintf("%s/%q", tc.name, eol), func(t *testing.T) {
				decision := strings.ReplaceAll("## Decision\n"+tc.content, "\n", eol)
				input := decision + "## Consequences" + eol + bodyMetadata + eol
				b := requireBody(t, input, decision, bodyMetadata+eol)
				if !slices.Equal(b.boundaries, []string{"## Decision", "## Consequences"}) {
					t.Fatalf("boundaries = %q", b.boundaries)
				}
			})
		}
	}

	t.Run("first-line-delimiter", func(t *testing.T) {
		requireBody(t, "---\n"+bodyDecision+bodyConsequences, bodyDecision, bodyMetadata+"\n")
	})
	t.Run("mixed-and-EOF", func(t *testing.T) {
		const meta = `- **Record metadata.** amends: [ "ADR-999", "ADR-1000" ]; supersedes: ["ADR-998"]; applies_to: ["src/**/*.go","x; applies_to: y"]`
		const rec = "## Recommendation\r\nKeep.\n"
		const input = "# Title\n" + rec + "## Consequences\r\n" + meta + "\n## Decision"
		b := requireBody(t, input, "## Decision", meta+"\n")
		if len(b.recommendations) != 1 || b.rawSection(b.recommendations[0]) != rec ||
			len(b.recommendationAliases) != 0 || b.lines[5].eol != "" {
			t.Fatalf("spans at EOF: %+v", b)
		}
	})
	t.Run("recommendation-candidates", func(t *testing.T) {
		const prefix = "## Recommendation (decided now)\n### RECOMMENDATİON\n~~~\n## Recommendation\n# recommendation\n~~~\n## Recommendation\n## Recommendation\n"
		b := requireBody(t, prefix+bodyDecision+bodyConsequences, bodyDecision, bodyMetadata+"\n")
		if !slices.Equal(b.recommendations, []section{{6, 7}, {7, 8}}) ||
			!slices.Equal(b.recommendationAliases, []int{0, 1}) {
			t.Fatalf("recommendation candidates: %+v", b)
		}
		for i, line := range b.lines {
			if line.fenced != (i >= 2 && i <= 5) {
				t.Errorf("line %d fenced = %t", i+1, line.fenced)
			}
		}
	})
}

func requireBodyError(t *testing.T, input string, line int, reason string, want error) {
	t.Helper()
	b, err := ValidateBody([]byte(input))
	var got *BodyError
	if b != nil || !errors.As(err, &got) || got.Line != line || got.Reason != reason ||
		errors.Is(err, ErrBodyUnrenderable) != (want == ErrBodyUnrenderable) ||
		errors.Is(err, ErrMetadataLineInvalid) != (want == ErrMetadataLineInvalid) {
		t.Fatalf("body=%t err=%v, want nil and %s/%s line %d", b != nil, err, want, reason, line)
	}
}

func TestValidateBody_HeadingWhitespace(t *testing.T) {
	// Literal Python whitespace set less SP, TAB, LF and CR, independent
	// of the implementation. Without the check Risks becomes Decision text.
	spaces := []rune{
		0x0b, 0x0c, 0x1c, 0x1d, 0x1e, 0x1f, 0x85, 0xa0, 0x1680,
		0x2000, 0x2001, 0x2002, 0x2003, 0x2004, 0x2005, 0x2006, 0x2007,
		0x2008, 0x2009, 0x200a, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000,
	}
	for _, hashes := range []string{"#", "##"} {
		for _, eol := range []string{"\n", "\r\n"} {
			decision := "## Decision" + eol + "old" + eol
			end := "## Consequences" + eol + bodyMetadata + eol
			for _, r := range spaces {
				name := fmt.Sprintf("U+%04X/H%d/EOL%d", r, len(hashes), len(eol))
				t.Run(name, func(t *testing.T) {
					risk := hashes + string(r) + "Risks" + eol + "KEEP-RISK-" + name + eol
					requireBodyError(t, decision+risk+end, 3, "heading_whitespace", ErrBodyUnrenderable)
				})
			}
		}
	}
}

func TestValidateBody_HeadingControls(t *testing.T) {
	for _, hashes := range []string{"#", "##"} {
		for _, space := range []string{" ", "\t"} {
			heading := hashes + space + "Risks"
			b := requireBody(t, bodyDecision+heading+"\nKEEP-RISK\n"+bodyConsequences, bodyDecision, bodyMetadata+"\n")
			if !slices.Equal(b.boundaries, []string{"## Decision", heading, "## Consequences"}) {
				t.Errorf("boundaries = %q", b.boundaries)
			}
		}
		fenced := bodyDecision + "~~~\n" + hashes + "\u00a0Risks\nKEEP-RISK\n~~~\n"
		requireBody(t, fenced+bodyConsequences, fenced, bodyMetadata+"\n")
	}
}

func TestValidateBody_Refused(t *testing.T) {
	const (
		valid = bodyDecision + bodyConsequences
		start = bodyDecision + "## Consequences\n"
	)
	// Each insertion precedes an intact Consequences section. Under a
	// permissive guard the simple cases become otherwise valid records.
	for _, tc := range []struct {
		name, insert string
		line         int
	}{
		{"lone_cr/prose", "a\rb", 3},
		{"lone_cr/joined", "old\r## Consequences", 3},
		{"lone_cr/fenced", "~~~\na\rb\n~~~", 4},
		{"lone_cr/double", "x\r\r", 3},
		{"html_block/div", "<div>", 3},
		{"html_block/details", "   <details>", 3},
		{"html_block/autolink", "<https://example.invalid>", 3},
		{"html_block/end", "</div>", 3},
		{"html_block/declaration", "<!DOCTYPE html>", 3},
		{"html_block/instruction", "<?x?>", 3},
		{"html_block/comment-tail", "<!-- x --><details>", 3},
		{"html_block/comment-nbsp", "<!-- x -->\u00a0", 3},
		{"html_block/two-comments", "<!-- x --><!-- y -->", 3},
		{"html_block/overlap", "<!--> x -->", 3},
		{"html_comment_unclosed/inline", "text <!-- x", 3},
		{"html_comment_unclosed/another", "text <!-- x --> and <!--", 3},
		{"html_comment_unclosed/short", "<!-->", 3},
		{"indented_atx_heading/risks", "  ## Risks", 3},
		{"indented_atx_heading/one", " #\tRisks", 3},
		{"indented_atx_heading/three", "   ##", 3},
		{"empty_heading/one", "#", 3},
		{"empty_heading/two", "##", 3},
		{"setext_underline/dash", "Risks\n---", 4},
		{"setext_underline/equal", "Risks\n===", 4},
		{"setext_underline/padded", "Risks\n   = \t", 4},
		{"container_fence/quoted", "> ```", 3},
		{"container_fence/nested", "   > >- 12) \t~~~go", 3},
		{"container_fence/ordered", "1. ```", 3},
		{"container_fence/paren", "123456789) ~~~", 3},
		{"container_fence/bullet", "- ```", 3},
		{"container_fence/plus", "+\t~~~", 3},
		{"container_fence/star", "*  ```", 3},
		{"fence_disagreement/indent", "- list\n  ```\nsample\n  ```", 4},
		{"fence_disagreement/risks", "- list\n\n  ```\n## Risks\n  ```", 5},
		{"fence_disagreement/nbsp", "\u00a0~~~\nx\n\u00a0~~~", 3},
		{"fence_disagreement/four", "    ```\nx\n    ```", 3},
		{"fence_disagreement/tab-closer", "~~~\nx\n\t~~~", 5},
		{"fence_disagreement/control", "\x1c~~~\nx\n\x1c~~~", 3},
		{"fence_disagreement/marker", "```\n~~~\n```", 4},
		{"fence_disagreement/short", "~~~~\n~~~\n~~~~", 4},
		{"fence_disagreement/info", "~~~\n~~~info\n~~~", 4},
		{"fence_disagreement/backtick-info", "```bad`", 3},
		{"decision_alias/plural", "## Decisions", 3},
		{"decision_alias/case", "## dECIsion", 3},
		{"decision_alias/level1", "# Decision", 3},
		{"decision_alias/level3", "### Decision", 3},
		{"decision_alias/slash", "## Recommendation / Decision", 3},
		{"decision_alias/trailing", "## Decision ", 3},
		{"decision_alias/drivers", "## Decision drivers", 3},
		{"decision_alias/long-s", "## Deciſion", 3},
		{"decision_alias/dotted", "## Decİsion", 3},
		{"decision_alias/dotless", "## Decisıon", 3},
		{"decision_alias/incidental", "### D7. Route the failure to a decision", 3},
		{"decision_alias/substring", "#indecision", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, _, _ := strings.Cut(tc.name, "/")
			requireBodyError(t, bodyDecision+tc.insert+"\n"+bodyConsequences, tc.line, reason, ErrBodyUnrenderable)
		})
	}
	for _, tc := range []struct {
		name, input string
		line        int
	}{
		{"lone_cr/eof", valid + "text\r", 5},
		{"lone_cr/between", "## Decision\nold\r" + bodyConsequences, 2},
		{"html_comment_unclosed/hidden", start + "<!--\n" + bodyMetadata + "\n-->", 4},
		{"container_fence/list-example", "- ```\n  sample\n  ```\n" + bodyDecision + "```\n## Decision\n```\n" + bodyConsequences, 1},
		{"fence_unclosed/eof", valid + "~~~", 5},
		{"fence_unclosed/opener", valid + "```\nexample\n", 5},
		{"decision_alias/addendum", valid + "## Decision (addendum)", 5},
		{"empty_heading/eof", valid + "##", 5},
		{"heading_whitespace/before-alias", valid + "##\u00a0Decision", 5},
		{"decision_missing/none", bodyConsequences, 3},
		{"decision_missing/empty", "", 1},
		{"decision_missing/unterminated", "## Consequences\n" + bodyMetadata, 2},
		{"decision_multiple/two", bodyDecision + valid, 3},
		{"decision_multiple/three", valid + "## Decision\n## Decision", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, _, _ := strings.Cut(tc.name, "/")
			requireBodyError(t, tc.input, tc.line, reason, ErrBodyUnrenderable)
		})
	}
	for _, tc := range []struct {
		name, input string
		line        int
	}{
		{"consequences_missing/none", bodyDecision + bodyMetadata + "\n", 4},
		{"consequences_multiple/two", valid + "## Consequences\n", 5},
		{"metadata_absent/none", start, 4},
		{"metadata_absent/fenced", start + "```\n" + bodyMetadata + "\n```\n", 7},
		{"metadata_duplicate/two", valid + bodyMetadata + "\n", 5},
		{"metadata_outside_consequences/before", "## Context\n" + bodyMetadata + "\n" + start, 2},
		{"metadata_outside_consequences/after", start + "## Context\n" + bodyMetadata, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, _, _ := strings.Cut(tc.name, "/")
			requireBodyError(t, tc.input, tc.line, reason, ErrMetadataLineInvalid)
		})
	}
	t.Run("metadata_malformed", func(t *testing.T) {
		for _, tc := range []struct{ name, metadata string }{
			{"prefix", " " + bodyMetadata},
			{"order", "- **Record metadata.** supersedes: []; amends: []; applies_to: []"},
			{"missing", "- **Record metadata.** amends: []; applies_to: []"},
			{"missing-last", "- **Record metadata.** amends: []; supersedes: []"},
			{"spacing", strings.Replace(bodyMetadata, "amends: ", "amends:  ", 1)},
			{"non-array", strings.Replace(bodyMetadata, "[]", "{}", 1)},
			{"null-array", strings.Replace(bodyMetadata, "[]", "null", 1)},
			{"null-element", strings.Replace(bodyMetadata, "[]", "[null]", 1)},
			{"null-glob", strings.Replace(bodyMetadata, "applies_to: []", "applies_to: [null]", 1)},
			{"non-string", strings.Replace(bodyMetadata, "[]", "[123]", 1)},
			{"invalid-json", strings.Replace(bodyMetadata, "[]", `["ADR-999",]`, 1)},
			{"trailing", bodyMetadata + "."},
			{"trailing-space", bodyMetadata + " "},
			{"amends", strings.Replace(bodyMetadata, "[]", `["ADR-999","ADR-99"]`, 1)},
			{"supersedes", strings.Replace(bodyMetadata, "supersedes: []", `supersedes: ["ADR-999x"]`, 1)},
			{"glob", strings.Replace(bodyMetadata, "applies_to: []", `applies_to: ["src/**","["]`, 1)},
			{"blank", strings.Replace(bodyMetadata, "applies_to: []", `applies_to: [" \t"]`, 1)},
			{"replacement", strings.Replace(bodyMetadata, "applies_to: []", `applies_to: ["a\ufffdb"]`, 1)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				requireBodyError(t, start+tc.metadata+"\n", 4, "metadata_malformed", ErrMetadataLineInvalid)
			})
		}
	})
}

func TestValidateBody_Precedence(t *testing.T) {
	const badMeta = "**Record metadata.**\n"
	requireBodyError(t, "## Decision\n## Decision\n<div>\n#\n~~~", 3, "html_block", ErrBodyUnrenderable)
	requireBodyError(t, "~~~\nx", 1, "fence_unclosed", ErrBodyUnrenderable)
	requireBodyError(t, "## Consequences\n", 2, "decision_missing", ErrBodyUnrenderable)
	requireBodyError(t, bodyDecision+bodyDecision, 3, "decision_multiple", ErrBodyUnrenderable)
	requireBodyError(t, bodyDecision+"## Consequences\n## Consequences\n", 4, "consequences_multiple", ErrMetadataLineInvalid)
	requireBodyError(t, badMeta+bodyDecision+bodyConsequences, 5, "metadata_duplicate", ErrMetadataLineInvalid)
	requireBodyError(t, badMeta+bodyDecision+"## Consequences\n", 1, "metadata_outside_consequences", ErrMetadataLineInvalid)
}
