package adrclause

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	blockIssue = "https://forge.example/orchard/archive/issues/301"
	blockTitle = "## Constraints (Captain D89 C, 2026-12-11)"
	blockText  = blockTitle + "\nScope: src/**\nKeep records.\n"
)

// Two independent inputs. No scanner, lookup or placement check supplies
// the attested bytes, coordinates, event, actor or time.
func blockFixture() (bodyObservation, placementProof) {
	body := bodyObservation{
		Repo: exampleRepository(), Issue: blockIssue, Revision: "r3",
		Body:     "Intro\n" + blockText + "## Next\nLater edit.\n",
		Verified: true, Complete: true,
		LastChange: map[rulingPassage]string{{6, 77, Span{2, 4}, blockText}: "placed"},
	}
	p := placementProof{
		Repo: exampleRepository(), Issue: blockIssue, Revision: "r3",
		Passage:  rulingPassage{6, 77, Span{2, 4}, "## Constraints (Captain D89 C, 2026-12-11)\nScope: src/**\nKeep records.\n"},
		Decision: "D89", Date: "2026-12-11", Option: "C",
		Event: placementEvent{ID: "placed", Revision: "r1", Actor: forgeUser{"github", "forge.example", 17, true},
			At: time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC), TimeProven: true},
		Verified: true, HistoryComplete: true,
		Edits:  []placementEdit{{"r1", "r2", true}, {"r2", "r3", true}},
		Choice: rulingChoice{Complete: true, Options: []string{"B", "C"}},
	}
	return body, p
}

func TestRulingBlock(t *testing.T) {
	const first = "## Constraints (Captain D89 C, 2026-12-11)\r\nScope: src/**  \r\n#### Details\r\n```md\r\n## Peer\r\n```\r\nKeep.\r\n\r\n"
	const second = "## Constraints (Captain D117 B, 2026-12-12)\r\nKeep sessions."
	for _, tc := range []struct {
		name, body string
		want       []rulingPassage
	}{
		{"peer", "π\r\n" + first + second, []rulingPassage{{4, 109, Span{2, 9}, first}, {109, 168, Span{10, 11}, second}}},
		{"higher", first + "# Stop\nOutside.", []rulingPassage{{0, 105, Span{1, 8}, first}}},
		{"eof", second, []rulingPassage{{0, 59, Span{1, 2}, second}}},
		{"example_reset", "# Sample\n# Live\n" + blockText, []rulingPassage{{16, 87, Span{3, 5}, blockText}}},
		{"example_code", "# Examples\n\n    <!--\n# Live\n" + blockText, []rulingPassage{{28, 99, Span{5, 7}, blockText}}},
		{"example_quote", "# Examples\n> <!--\n# Live\n" + blockText, []rulingPassage{{25, 96, Span{4, 6}, blockText}}},
		{"example_fence", "# Examples\n~~~\n<!--\n~~~\n# Live\n" + blockText, []rulingPassage{{31, 102, Span{6, 8}, blockText}}},
		{"dedent_heading", "- Item\n  ~~~\n  <!--\n" + blockText, []rulingPassage{{20, 91, Span{4, 6}, blockText}}},
		{"long_close", "~~~\n~~~~\n" + blockText, []rulingPassage{{9, 80, Span{3, 5}, blockText}}},
		{"invalid_info", "```a`b\n" + blockText, []rulingPassage{{7, 78, Span{2, 4}, blockText}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := scanRulingBlocks(tc.body)
			if len(got) != len(tc.want) {
				t.Fatalf("block count %d want %d (see docs/rulings.md)", len(got), len(tc.want))
			}
			for i, want := range tc.want {
				b := got[i]
				if b.rulingPassage != want {
					t.Fatalf("literal %+v want %+v", b.rulingPassage, want)
				}
				decision, date, option := "D89", "2026-12-11", "C"
				if want.Quote == second {
					decision, date, option = "D117", "2026-12-12", "B"
				}
				if b.Decision != decision || b.Date != date || b.Option != option {
					t.Fatalf("heading %s %s %s", b.Decision, b.Date, b.Option)
				}
			}
		})
	}

	// Each false title has an otherwise matching record. Check recognition
	// directly so no subsequent proof failure can conceal a false positive.
	for _, tc := range []struct {
		name, prefix, title, content, suffix, decision, date string
	}{
		{"decision", "", "## Constraints (Captain Dx C, 2026-12-11)", "Rule.", "", "Dx", "2026-12-11"},
		{"zero_decision", "", "## Constraints (Captain D0 C, 2026-12-11)", "Rule.", "", "D0", "2026-12-11"},
		{"missing_date", "", "## Constraints (Captain D89 C)", "Rule.", "", "D89", ""},
		{"impossible_date", "", "## Constraints (Captain D89 C, 2026-02-29)", "Rule.", "", "D89", "2026-02-29"},
		{"zero_year", "", "## Constraints (Captain D89 C, 0000-12-11)", "Rule.", "", "D89", "0000-12-11"},
		{"empty", "", blockTitle, "  \t", "", "D89", "2026-12-11"},
		{"unicode_space", "", blockTitle, "\u00a0", "", "D89", "2026-12-11"},
		{"only_quote", "", blockTitle, "> Rule.", "", "D89", "2026-12-11"},
		{"only_lazy_quote", "", blockTitle, "> Example:\nChoose option 2.", "", "D89", "2026-12-11"},
		{"comment_heading", "<!--\n", blockTitle, "Rule.\n-->", "", "D89", "2026-12-11"},
		{"only_list_quote", "", blockTitle, "- “Rule.”!", "", "D89", "2026-12-11"},
		{"only_list_code", "", blockTitle, "1. `Rule.`", "", "D89", "2026-12-11"},
		{"only_inline", "", blockTitle, "“Rule.”", "", "D89", "2026-12-11"},
		{"title_prefix", "", "## See Constraints (Captain D89 C, 2026-12-11)", "Rule.", "", "D89", "2026-12-11"},
		{"role", "", "## Constraints (Operator D89 C, 2026-12-11)", "Rule.", "", "D89", "2026-12-11"},
		{"option_syntax", "", "## Constraints (Captain D89 C?, 2026-12-11)", "Rule.", "", "D89", "2026-12-11"},
		{"fragment", "", blockTitle + " fragment", "Rule.", "", "D89", "2026-12-11"},
		{"mention", "", "See " + blockTitle, "Rule.", "", "D89", "2026-12-11"},
		{"example", "# Examples\n", blockTitle, "Rule.", "", "D89", "2026-12-11"},
		{"nested_example", "# Examples\n## Sample\n", blockTitle, "Rule.", "", "D89", "2026-12-11"},
		{"block_quote", "", "> " + blockTitle, "Rule.", "", "D89", "2026-12-11"},
		{"quoted_title", "", "## “Constraints (Captain D89 C, 2026-12-11)”", "Rule.", "", "D89", "2026-12-11"},
		{"indent", "", "    " + blockTitle, "Rule.", "", "D89", "2026-12-11"},
		{"backtick", "```md\n", blockTitle, "Rule.\n", "```", "D89", "2026-12-11"},
		{"tilde", "   ~~~md\n", blockTitle, "Rule.\n", "~~~", "D89", "2026-12-11"},
		{"unclosed", "```\n", blockTitle, "Rule.", "", "D89", "2026-12-11"},
		{"short_close", "~~~~\n~~~\n", blockTitle, "Rule.", "", "D89", "2026-12-11"},
		{"wrong_close", "~~~\n```\n", blockTitle, "Rule.", "", "D89", "2026-12-11"},
		{"close_info", "```\n```txt\n", blockTitle, "Rule.", "", "D89", "2026-12-11"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, p := blockFixture()
			literal := tc.title + "\n" + tc.content
			line := 1 + strings.Count(tc.prefix, "\n")
			body.Body = tc.prefix + literal + tc.suffix
			last := line + strings.Count(strings.TrimSuffix(literal, "\n"), "\n")
			p.Passage = rulingPassage{len(tc.prefix), len(tc.prefix) + len(literal), Span{line, last}, literal}
			body.LastChange = map[rulingPassage]string{p.Passage: "placed"}
			p.Decision, p.Date = tc.decision, tc.date
			if tc.name == "option_syntax" {
				p.Option = "C?"
				p.Choice.Options = []string{"B", "C?"}
			}
			if tc.name == "missing_date" && rulingTitle.MatchString("Constraints (Captain D89 C)") {
				t.Fatal("undated title accepted by heading grammar")
			}
			if got := scanRulingBlocks(body.Body); len(got) != 0 {
				t.Fatalf("spurious block %q (see docs/rulings.md)", got[0].Quote)
			}
			wantPlacementGap(t, body, p, "placement_location")
		})
	}
	t.Run("nested_order", func(t *testing.T) {
		const child = "### Constraints (Captain D117 B, 2026-12-12)\nChild."
		got := scanRulingBlocks(blockText + child)
		if len(got) != 2 || got[0].Quote != blockText+child || got[1].Quote != child {
			t.Fatalf("wrong nesting or order: %+v", got)
		}
	})
	testRulingChoices(t)
	testNumericSelections(t)
	testExactPassage(t)
}

const numericHeading = "## Constraints (Captain D89, 2026-12-11)\n"

// Cite the same single byte independently as an option, claim and each
// scope. Coordinates include the heading. Other prose keeps the block live.
type rulingProseCase struct {
	name, text  string
	start, line int
	visible     bool
}

// Each hidden occurrence must stay hidden even beside a second, live
// occurrence of the same literal. Derive only the appended coordinates.
func rulingCommentCases() []rulingProseCase {
	var cases []rulingProseCase
	pair := func(name, text string, start, line int) {
		const tail = "\nChoose: 2."
		live := text + tail
		cases = append(cases,
			rulingProseCase{name, text, start, line, false},
			rulingProseCase{name + "_earlier", live, start, line, false},
			rulingProseCase{name + "_live", live, len(numericHeading) + len(live) - 2, 2 + strings.Count(live, "\n"), true},
		)
	}
	pair("comment_hidden_blank_next", "Keep. ` <!-- x\n\n-->\n`2`", 62, 5)
	pair("comment_hidden_blank_same", "Keep. ` <!-- x\n\n--> ` Choose: 2. `", 71, 4)
	pair("example_comment_inside", "Keep.\nExam<!-- x -->ple: Choose: 2.", 74, 3)
	pair("example_comment_colon", "Keep.\nExample<!-- x -->: Choose: 2.", 74, 3)
	pair("prefix_detail_code", "Keep.\n**Notes `x`:** Example: Choose: 2.", 79, 3)
	pair("prefix_detail_quote", "Keep.\n**Notes “x”:** Example: Choose: 2.", 83, 3)
	pair("prefix_detail_wrap", "Keep.\n**Notes\ncontinued:** Example: Choose: 2.", 85, 4)

	for _, row := range []struct{ name, prefix, boundary string }{
		{"item", "Keep.", "- y\n"},
		{"heading", "Keep.", "## H\n"},
		{"break", "Keep.", "***\n"},
		{"underline", "Keep.", "===\n"},
		{"fence", "Keep.", "~~~\n"},
		{"quote", "Keep.", "> y\n"},
		{"comment", "Keep.", "<!-- y\n"},
		{"nested", "- 1. Keep.", "\t   > y\n"},
		{"multiple", "Keep.", "soft\n- item\n## H\n~~~\n"},
		{"closing_row", "Keep.", "- "},
	} {
		for _, mark := range []struct{ name, delimiter, space string }{
			{"tick", "`", " "},
			{"quote", "\"", ""},
		} {
			span := mark.delimiter + mark.space + "Choose: 2." + mark.space + mark.delimiter
			text := row.prefix + " " + mark.delimiter + " <!-- x\n" + row.boundary + "--> " + span
			pair("hidden_"+row.name+"_"+mark.name, text, len(numericHeading)+strings.IndexByte(text, '2'), 2+strings.Count(text, "\n"))
		}
	}
	for _, tc := range []struct{ name, text string }{
		{"hidden_blank_quote", "Keep. \" <!-- x\n \t\n--> \"Choose: 2.\""},
		{"hidden_blank_repeat", "Keep. `` <!-- x\r\n\r\n--><!-- y -->\r\n``2``"},
		{"hidden_blank_skipped", "Keep. \" <!-- x\n## Hidden\n\n--> \"2\""},
		{"hidden_blank_item", "- Keep. ` <!-- x\n\n--> `2`"},
		{"soft_comment_wrap", "Keep. \" <!-- x\n--> Choose: 2.\""},
		{"soft_comment_ticks", "Keep. `` <!-- x\n--> Choose: 2.``"},
		{"label_split_prefixed", "Keep. Decision: Ex<!-- y -->ample: Choose: 2."},
		{"label_split_bold_bare", "Keep.\n**Exam<!-- x\n\n-->ple:**\nChoose: 2."},
		{"label_split_opaque", "Keep.\nExam<!-- x\n\n-->ple: `code` “quote”\nChoose: 2."},
		{"label_split_bare", "Keep.\nExam<!-- x -->ple:\nChoose: 2."},
		{"label_split_bold", "Keep. **Exa<!-- x -->mple**: Choose: 2."},
		{"label_split_plural", "Keep. Examples<!-- x -->. Choose: 2."},
		{"label_split_sample", "Keep. Sam<!-- x -->ple: Choose: 2."},
		{"label_split_for", "Keep. For ex<!-- x -->ample, Choose: 2."},
		{"for_spaces_split", "Keep.\nFor   ex<!-- x -->ample, Choose: 2."},
		{"for_spaces_bare", "Keep.\nFor   example,\nChoose: 2."},
		{"for_tabs_split", "Keep.\nFor\t \t<!-- x -->  ex<!-- y -->ample,\nChoose: 2."},
		{"prefix_styled_prose", "Keep.\n**Notes:** Example: Choose: 2."},
		{"prefix_styled_subject", "Keep.\n**Decision notes:** Example: Choose: 2."},
		{"prefix_styled_stop", "Keep.\n**Background.** For example, Choose: 2."},
		{"prefix_styled_final", "Keep.\nFinal **Deci<!-- x -->sion:** Example: Choose: 2."},
		{"prefix_styled_pending", "Keep.\nFinal\t **Deci<!-- x\n- y\n-->sion:** For   **example,**\nChoose: 2."},
		{"prefix_styled_detail", "Keep.\nUpdate: **No<!-- x -->tes:** **Example:**\nChoose: 2."},
		{"prefix_styled_inner", "Keep.\nDe**ci**sion: Example: Choose: 2."},
		{"prefix_styled_bare", "Keep.\n**Final** **Decision** Example:\nChoose: 2."},
		{"hidden_paragraph", "Keep. ` <!-- x\n- y\n--> `ignored`\n\n`Some long text Choose: 2.`"},
		{"hidden_runs", "Keep. ` <!-- x\n- a\n--> `first` ` <!-- y\n***\n--> `Choose: 2.`"},
		{"hidden_opener_item", "Keep.\n- ` <!-- x\n  ~~~\n--> `Choose: 2.`"},
		{"hidden_example_pair", "Keep. Example: pick ` <!-- x\n***\n--> `ignored` option 2."},
		{"prefix_inside", "Keep.\nDeci<!-- x -->sion: Example: Choose: 2."},
		{"prefix_colon", "Keep.\nDecision<!-- x -->: Example: Choose: 2."},
		{"prefix_stacked", "Keep.\n**Final\t  Re<!-- x -->sult:**  Update: Sam<!-- x -->ple. Choose: 2."},
		{"prefix_multiline", "Keep.\nDeci<!-- x\n\n-->sion: Example:\nChoose: 2."},
		{"prefix_bold", "Keep.\n**Deci<!-- x -->sion** Example: Choose: 2."},
		{"bold_after_comment", "Keep.\n**Example:<!-- x\n\n-->**\nChoose: 2."},
		{"bold_separate", "Keep.\nExample:\n**\nChoose: 2."},
		{"code_stop", "Keep.\nExample: `Choose: 1`.\nChoose: 2."},
		{"quote_stop", "Keep.\nExample: “Choose: 1”.\nChoose: 2."},
		{"code_stop_next", "Keep.\nExample:\n`Choose: 1`.\nChoose: 2."},
		{"quote_stop_next", "Keep.\nExample:\n“Choose: 1”.\nChoose: 2."},
		{"fence_pending", "Keep.\nExample:\n~~~\nx\n~~~\nChoose: 2."},
		{"quote_pending", "Keep.\nExample:\n> quoted\n\nChoose: 2."},
		{"indent_pending", "Keep.\nExample:\n\n    code\n\nChoose: 2."},
		{"nested_pending", "Keep.\n- Parent\n  - Example:\n    ~~~\n    x\n    ~~~\n    > quoted\n\n        code\n    <!-- x -->\n    - Choose: 2."},
		{"break_pending", "Keep.\n- Example:\n* * *\nChoose: 2."},
		{"child_fence_pending", "Keep.\n- Example:\n  - ~~~\n    x\n    ~~~\n  - Choose: 2."},
		{"child_pending", "Keep.\n- Example:\n  - `code`.\n  - Choose: 2."},
		{"label_split_wrapped", "Keep. Exam<!-- x -->ple: pick No.\n2."},
		{"label_split_child", "Keep.\n- Exam<!-- x\n\n-->ple:\n  - Choose: 2."},
		{"opaque_code_only", "Keep.\nExample: `code`\nChoose: 2."},
		{"opaque_quote_only", "Keep.\nExample: “quote”\nChoose: 2."},
		{"opaque_bold_only", "Keep.\n**Example:** `code` “quote”\nChoose: 2."},
		{"hidden_stop", "Keep. Example: pick<!-- . --> Choose: 2."},
	} {
		pair(tc.name, tc.text, len(numericHeading)+strings.IndexByte(tc.text, '2'), 2+strings.Count(tc.text, "\n"))
	}
	for i := 1; i <= len("Example"); i++ {
		text := "Keep.\n" + "Example"[:i] + "<!-- x --><!-- y -->" + "Example"[i:] + ": Choose: 2."
		pair("label_split_"+strconv.Itoa(i), text, len(numericHeading)+len(text)-2, 3)
	}
	for _, cut := range []struct{ name, left, right string }{
		{"inside", "Exam", "ple:"},
		{"colon", "Example", ":"},
	} {
		for _, row := range []struct{ name, comment, separator string }{
			{"lf", "<!-- x\n\n-->", " "},
			{"spaces", "<!-- x\n \t\n-->", " "},
			{"crlf", "<!-- x\r\n\r\n-->", " "},
			{"repeat", "<!-- x\n\n--><!-- y\n\n-->", " "},
			{"bare", "<!-- x\n\n-->", "\n"},
		} {
			text := "Keep.\n" + cut.left + row.comment + cut.right + row.separator + "Choose: 2."
			pair("interaction_"+cut.name+"_"+row.name, text, len(numericHeading)+len(text)-2, 2+strings.Count(text, "\n"))
		}
	}
	return cases
}

var rulingProseCases = append(rulingCommentCases(), []rulingProseCase{
	{"earlier_numeric", "Keep. Choose: 2. Exam<!-- x\n\n-->ple: Choose: 2.", 55, 2, true},
	{"later_example", "Keep. Choose: 2. Exam<!-- x\n\n-->ple: Choose: 2.", 86, 4, false},
	{"earlier_quote", "Keep. \"Choose: 2.\" Exam<!-- x\n\n-->ple: Choose: 1.", 56, 2, false},
	{"split_ordinary", "Keep. Exam<!-- x\n\n-->iner: Choose: 2.", 76, 4, true},
	{"label_malformed", "Keep. Exam<!-- x -->ple! Choose: 2.", 74, 2, true},
	{"for_code_gap", "Keep.\nFor `x` example, Choose: 2.", 72, 3, true},
	{"for_quote_gap", "Keep.\nFor “x” example, Choose: 2.", 76, 3, true},
	{"prefix_gap", "Keep.\nDeci sion: Example: Choose: 2.", 75, 3, true},
	{"prefix_prose", "Keep.\nNote: Example: Choose: 2.", 70, 3, true},
	{"prefix_intervening", "Keep.\nDecision: extra Example: Choose: 2.", 80, 3, true},
	{"prefix_code", "Keep.\nDecision: `x` Example: Choose: 2.", 78, 3, true},
	{"peer_fence_release", "Keep.\n- Example:\n- ~~~\n  x\n  ~~~\nChoose: 2.", 82, 7, true},
	{"payload_letter", "Keep.\nExample: é\nChoose: 2.", 67, 4, true},
	{"payload_number", "Keep.\nExample: 1\nChoose: 2.", 66, 4, true},
	{"child_payload_peer", "Keep.\n- Example:\n  - pick\n  - Choose: 2.", 79, 5, true},
	{"prefix_styled_choice", "Keep.\nFinal **Deci<!-- x -->sion:** Choose: 2.", 85, 3, true},
	{"prefix_styled_after", "Keep.\n**Notes:** Example: Choose: 1. Choose: 2.", 86, 3, true},
	{"prefix_styled_gap", "Keep.\n**Notes:** `x` Example: Choose: 2.", 79, 3, true},
	{"prefix_plain_gap", "Keep.\nDecision Example: Choose: 2.", 73, 3, true},
	{"prefix_detail_code_choice", "Keep.\n**Notes `x`:** Choose: 2.", 70, 3, true},
	{"prefix_outcome_code", "Keep.\nDecision (`x`): Example: Choose: 2.", 80, 3, true},
	{"prefix_detail_quote_choice", "Keep.\n**Notes “x”:** Choose: 2.", 74, 3, true},
	{"prefix_outcome_quote", "Keep.\nDecision (“x”): Example: Choose: 2.", 84, 3, true},
	{"prefix_detail_wrap_choice", "Keep.\n**Notes\ncontinued:** Choose: 2.", 76, 4, true},
	{"prefix_outcome_wrap", "Keep.\nDecision (one\ntwo): Example: Choose: 2.", 84, 4, true},
	{"prefix_styled_fresh", "Keep.\n**Notes:** Example: pick\nChoose: 2.", 80, 4, true},
	{"hidden_reset", "Keep. ` <!-- x\n## H\n--> `ignored`\n\nChoose: 2.", 84, 6, true},
	{"hidden_new_run", "Keep. ` <!-- x\n- a\n--> `first` ` <!-- y\n***\n--> `second` Choose: 2.", 106, 6, true},
	{"word_tail", "Keep. Choose: 2<!-- x -->", 55, 2, true},
	{"prefix_styled_words", "Keep.\nFinal **word:** Example: Choose: 2.", 80, 3, true},
	{"hidden_before_boundary", "Keep. ` Choose: 2. <!-- x\n- y\n--> `ignored`", 57, 2, true},
	{"hidden_deep_wrap", "Keep. ` <!-- x\n    > y\n--> ` Choose: 2. `", 78, 4, true},
	{"word_space_left", "Keep. Choose: B <!-- x -->2.", 67, 2, true},
	{"word_space_right", "Keep. Choose: 2<!-- x --> C.", 55, 2, true},
	{"word_punctuation", "Keep. Choose:<!-- x -->2<!-- y -->.", 64, 2, true},
	{"word_comment", "Keep. Choose: <!-- x -->2.", 65, 2, true},
	{"word_code", "Keep. Choose: `B<!-- x -->`2.", 68, 2, true},
	{"word_quote", "Keep. Choose: 2<!-- x -->“C”.", 55, 2, true},
	{"word_live", "Keep. Choose: B<!-- x -->1. Choose: 2.", 77, 2, true},
	{"prefix_quote", "Keep.\nDecision: “x” Example: Choose: 2.", 82, 3, true},
	{"fence_heading", "Keep.\nExample:\n~~~\nx\n~~~\n### Details\nChoose: 2.", 86, 8, true},
	{"quote_peer_item", "Keep.\n- Example:\n  > quote\n\n- Choose: 2.", 79, 6, true},
	{"nested_peer_fence", "Keep.\n- Parent\n  - Example:\n    ~~~\n    x\n    ~~~\n  - Choose: 2.", 103, 8, true},
	{"label_beyond", "Keep. For exampleX, Choose: 2.", 69, 2, true},
	{"payload_releases", "Keep.\nExample: `code` done\nChoose: 2.", 76, 4, true},
	{"ordinary_neighbor", "Keep. Choose: 2.<!-- x --> Next.", 55, 2, true},
	{"ordinary_neighbor_after", "Keep. Yes.<!-- x --> Choose: 2.", 70, 2, true},
	{"label_space", "Keep. Exam ple: Choose: 2.", 65, 2, true},
	{"label_code", "Keep. Exam`x`ple: Choose: 2.", 67, 2, true},
	{"label_quote", "Keep. Exam\"q\"ple: Choose: 2.", 67, 2, true},
	{"label_midword", "Keep. NonExam<!-- x -->ple: Choose: 2.", 77, 2, true},
	{"label_peer", "Keep.\n- Exam<!-- x\n\n-->ple:\n- Choose: 2.", 79, 6, true},
	{"label_independent", "Keep.\nExam<!-- x\n\n-->ple: pick\nChoose: 2.", 80, 6, true},
	{"repeated_literal", "Keep. Exam<!-- x -->ple: Choose: 2. Choose: 2.", 74, 2, false},
	{"repeated_literal_live", "Keep. Exam<!-- x -->ple: Choose: 2. Choose: 2.", 85, 2, true},

	{"stacked_content", "- 1. Keep.\n       Choose: 2.", 67, 3, true},
	{"stacked_code", "- 1. Keep.\n         Choose: 2.", 69, 3, false},
	{"comment_suffix_heading", "Keep. <!-- x\n\n-->## Details Choose: 2.", 77, 4, true},
	{"comment_suffix_fence", "Keep. <!-- x\n\n-->~~~ Choose: 2.", 70, 4, true},
	{"comment_wrap_stop", "Keep. Example: pick <!-- x\n\n-->\noption 2.", 80, 5, false},
	{"comment_label_spaces", "Keep. For   example, Choose: 2.", 70, 2, false},
	{"comment_suffix_peer", "Keep.\n- Example: pick\n  <!-- x\n\n-->- Choose: 2.", 86, 6, false},
	{"heading_unmatched_then_comment", "Keep.\n### Notes `\nMore. <!-- Choose: 2. ` -->", 78, 4, false},
	{"heading_unmatched_then_comment_live", "Keep.\n### Notes `\nMore. <!-- Choose: 2. ` --> Choose: 2.", 95, 4, true},
	{"dedent_indent", "- Keep.\n~~~\nx\n~~~\n    Choose: 2.", 71, 6, false},
	{"dedent_close", "- Keep.\n~~~\n    ~~~\nChoose: 2.\n~~~", 69, 5, false},
	{"item_blank", "- Keep.\n\n    <!--\n  Choose: 2. -->", 69, 5, false},
	{"item_break", "- Keep.\n  ***\n    <!--\n  Choose: 2. -->", 74, 5, false},
	{"rejected_ticks", "Keep.\n```x` <!--\nChoose: 2. -->", 66, 4, false},
	{"paired_ticks", "Keep.\n```x``` <!--\nChoose: 2.\n-->", 68, 4, false},
	{"parent_dedent", "- Keep.\n  - Child\n  ~~~\n      ~~~\n  Choose: 2.\n  ~~~", 85, 6, false},
	{"nested_blank", "- Keep.\n  - Child\n\n       <!--\n    Choose: 2. -->", 84, 6, false},
	{"nested_break_comment", "- Keep.\n  - Child\n\t***\n\t   <!--\n    Choose: 2. -->", 85, 6, false},
	{"code_before_comment", "Keep.\n```x``` <!-- Choose: 2. -->", 68, 3, false},
	{"unmatched_then_comment", "Keep. `` <!-- Choose: 2. --> `x`", 63, 2, false},
	{"parent_after_blank", "- Keep.\n    - Child\n\n    <!--\n  Choose: 2. -->", 81, 6, false},
	{"parent_after_break", "- Keep.\n    - Child\n  ***\n     <!--\n  Choose: 2. -->", 87, 6, false},
	{"root_break", "- Keep.\n***\n    Choose: 2.", 65, 4, false},
	{"parent_code", "- Keep.\n  - Child\n  ~~~\n  ~~~\n      Choose: 2.", 85, 6, false},
	{"tab_close", "- Keep.\n~~~\n\t~~~\nChoose: 2.\n~~~", 66, 5, false},
	{"valid_ticks", "Keep.\n```x <!--\nChoose: 2.\n```", 65, 4, false},
	{"blank_inline", "- Keep. `\n\n    `2`", 57, 4, false},
	{"item_unmatched", "- Keep.\n  ```x` <!--\n  Choose: 2. -->", 72, 4, false},
	{"dedent_indent_live", "- Keep.\n~~~\nx\n~~~\n   Choose: 2.", 70, 6, true},
	{"genuine_after_fence", "- Keep.\n~~~\n    ~~~\nChoose: 2.\n~~~\nChoose: 2.", 84, 7, true},
	{"item_blank_live", "- Keep.\n\n    <!--\n  Choose: 2. --> Choose: 2.", 84, 5, true},
	{"item_break_live", "- Keep.\n  ***\n    <!--\n  Choose: 2. --> Choose: 2.", 89, 5, true},
	{"rejected_ticks_live", "Keep.\n```x` <!--\nChoose: 2. --> Choose: 2.", 81, 4, true},
	{"genuine_after_comment", "Keep.\n```x``` <!--\nChoose: 2.\n-->\nChoose: 2.", 83, 6, true},
	{"parent_dedent_live", "- Keep.\n  - Child\n  ~~~\n     ~~~\n     Choose: 2.", 87, 6, true},
	{"nested_blank_live", "- Keep.\n  - Child\n\n       <!--\n    Choose: 2. --> Choose: 2.", 99, 6, true},
	{"nested_break_live", "- Keep.\n  - Child\n\t***\n\t   <!--\n    Choose: 2. --> Choose: 2.", 100, 6, true},
	{"opener_inside_code", "Keep.\n```<!--``` Choose: 2.", 66, 3, true},
	{"paired_info_reset", "Keep.\n```x <!--\n```\nChoose: 2.", 69, 5, true},
	{"fence_interior", "Keep.\n~~~\n<!--\n## Peer\n***\n```\n~~~\nChoose: 2.", 84, 9, true},
	{"code_after_comment", "Keep. <!-- ` --> ``<!--`` Choose: 2.", 75, 2, true},
	{"parent_indent_live", "- Keep.\n  - Child\n  ~~~\n  ~~~\n     Choose: 2.", 84, 6, true},
	{"nested_code_live", "- Keep.\n  - Child\n\n\t\t<!--\n    Choose: 2.", 79, 6, true},
	{"blank_dedent_live", "- Keep.\n\n### X\n    <!--\nChoose: 2.", 73, 6, true},
	{"root_code_live", "- Keep.\n***\n    <!--\nChoose: 2.", 70, 5, true},
	{"stacked_dedent", "- 1. Keep.\n  ~~~\n     ~~~\n     Choose: 2.", 80, 5, true},
	{"break_marker", "- Keep.\n  * * *\n      Choose: 2.", 71, 4, false},
	{"soft_indent", "- Keep.\nwrap\n    Choose: 2.", 66, 4, true},
	{"flush_indent", "- Keep.\n    Choose: 2.\n~~~\nx\n~~~", 61, 3, true},
	{"after_dedented_paragraph", "- Keep.\n\nRoot.\n\n    Choose: 2.", 69, 6, false},
	{"parent_after_soft", "- Keep.\nwrap\n    ~~~\nChoose: 2.\n    ~~~", 70, 5, false},
	{"continued_quote", "- Keep.\n  > sample\n\n    Choose: 2.", 73, 5, true},
	{"empty_break", "- Keep.\n  ---\n      Choose: 2.", 69, 4, false},
	{"live_after_tilde_info", "Keep.\n~~~` <!--\n~~~\nChoose: 2.", 69, 5, true},
	{"rejected_pair_wrap", "Keep. ```\n```x` <!--\nChoose: 2.", 70, 4, false},
	{"close_dedent", "- Keep.\n  ~~~\n~~~\nChoose: 2.", 67, 5, false},
	{"close_dedent_live", "- Keep.\n  ~~~\n~~~\nChoose: 1.\n~~~\nChoose: 2.", 82, 7, true},
	{"close_parent", "- Keep.\n  - Child\n    ~~~\n  ~~~\n  Choose: 2.", 83, 6, false},
	{"close_parent_live", "- Keep.\n  - Child\n    ~~~\n  ~~~\n  Choose: 1.\n     ~~~\n     Choose: 2.", 108, 8, true},
	{"close_within", "- Keep.\n  ~~~\n\n  ~~~\n  Choose: 2.", 72, 6, true},
	{"comment_before_close", "Keep. `Choose: 2.\n<!-- x --> `word`", 56, 2, true},
	{"comment_boundary", "Keep. `\n<!--\n` Choose: 2.", 64, 4, false},
	{"comment_boundary_inline", "Keep. `\n<!-- x --> `2`", 61, 3, false},
	{"comment_boundary_item", "- Keep. `\n     <!--\n  ` Choose: 2.", 73, 4, false},
	{"comment_boundary_live", "Keep. `\n<!--\n` Choose: 1. --> Choose: 2.", 79, 4, true},
	{"comment_deep_wrap", "Keep. `\n    <!--\n` Choose: 2.", 68, 4, true},
	{"comment_first_line", "Keep. `\n<!--` Choose: 2. -->", 63, 3, false},
	{"comment_inline_literal", "Keep. `<!--` Choose: 2.", 62, 2, true},
	{"dedent_blank", "- Keep.\n  ~~~\n\n  Choose: 2.\n  ~~~", 66, 5, false},
	{"dedent_item", "- Keep.\n  ~~~\n  <!--\n- Choose: 2.", 72, 5, true},
	{"example_code_hidden", "Keep.\n### Examples\n\n    <!--\nChoose: 2.", 78, 6, false},
	{"example_comment", "Keep.\n### Examples\n<!--\n### Live\nChoose: 2.", 82, 6, false},
	{"example_comment_wrap", "Keep.\n### Examples\n<!--\n    text\n### Live\nChoose: 2.", 91, 7, false},
	{"example_indent_live", "Keep.\n### Examples\n\n    <!--\n### Live\nChoose: 2.", 87, 7, true},
	{"example_lazy_quote", "Keep.\n### Examples\n> quoted\nmore <!--\n### Live\nChoose: 2.", 96, 7, true},
	{"example_quote_live", "Keep.\n### Examples\n> <!--\n### Live\nChoose: 2.", 84, 6, true},
	{"setext_boundary", "Keep. `\n===\nx <!--` Choose: 2. -->", 69, 4, false},
	{"setext_inline", "Keep. `\n=\n`2`", 52, 4, false},
	{"setext_live", "Keep. `\n===\nx <!--` Choose: 1. --> Choose: 2.", 84, 4, true},
	{"parent_marker", "- Keep.\n  - Child\n  - Next\n\n        Choose: 2.", 85, 6, false},
	{"fence_info_reset", "Keep.\n~~~ <!--\n~~~\nChoose: 2.", 68, 5, true},
	{"unpaired_valid_ticks", "Keep.\n```x\nChoose: 2.\n````", 60, 4, false},
	{"blank_unpaired", "- Keep.\n  - Child\n\n       <!--\n  Choose: 2. -->", 82, 6, false},
	{"escaped_after_comment", "Keep. `` <!-- x --> `<!--` Choose: 2.", 76, 2, true},
	{"after_real_fence", "Keep.\n```x\nChoose: 1.\n````\nChoose: 2.", 76, 6, true},
	{"indented_quote", "Keep.\n\n    > quoted\nChoose: 2.", 69, 5, true},
	{"item_indented_quote", "- Keep.\n\n      > <!--\n  Choose: 2.", 73, 5, true},
	{"item_quote_limit", "- Keep.\n\n     > quoted\n  Choose: 2.", 74, 5, false},
	{"plain_quote_break", "Keep. \"\n___\n\"2\"", 54, 4, false},
	{"repeat_hidden", "Keep.\nExample: pick\nUse 2. Use 2.", 65, 4, false},
	{"repeat_visible", "Keep.\nExample: pick\nUse 2. Use 2.", 72, 4, true},
	{"inner_short_run", "Keep. ``x ` <!-- choose 1. `` Choose: 2.", 79, 2, true},
	{"number_example", "Keep.\nExample: Choose option No. 2.", 74, 3, false},
	{"wrapped_example", "Keep.\nExample: pick\noption 2.", 68, 4, false},
	{"break_code", "Keep. `\n***\n`2`", 54, 4, false},
	{"break_quote", "Keep. \"\n   * \t* * \n\"2\"", 61, 4, false},
	{"dashes", "Keep. `\n---\n`2`", 54, 4, false},
	{"underscores", "Keep. `\n_ _ _\n`2`", 56, 4, false},
	{"list_break", "- Keep. `\n  ***\n  `2`", 60, 4, false},
	{"item_code", "Keep. `\n- 1. [x] `2`", 59, 3, false},
	{"item_quote", "Keep. \"\n- \"2\"", 52, 3, false},
	{"item_blockquote", "Keep.\n- > 2", 51, 3, false},
	{"item_fence", "Keep.\n- ~~~\n2\n  ~~~", 53, 4, false},
	{"short_run", "Keep. `\n**\n2`", 52, 4, false},
	{"mixed_run", "Keep. `\n*-*\n2`", 53, 4, false},
	{"deep_run", "Keep. `\n    ***\n2`", 57, 4, false},
	{"not_standalone", "Keep. `\n*** text\n2`", 58, 4, false},
	{"wrapped_number", "Keep.\nExample: Choose option No.\n2.", 74, 4, false},
	{"crlf_example", "Keep.\r\n- Example: pick\r\n  option 2.", 74, 4, false},
	{"continued_example", "Keep.\nExample: pick\n    one\noption 2.", 76, 5, false},
	{"stacked_example", "Keep.\n- 1. [x] Example: pick\noption 2.", 77, 4, false},
	{"bare_comment_suffix", "Keep.\nExample:\n<!-- x --> Choose: 2.", 75, 4, false},
	{"inline_comment_label", "Keep. <!-- x --> Example: Choose: 2.", 75, 2, false},
	{"comment_label", "Keep.\n<!-- x --> Example: Choose: 2.", 75, 3, false},
	{"bare_comment_line", "Keep.\nExample:\n<!-- x -->\nChoose: 2.", 75, 5, false},
	{"bare_comment_multiline", "Keep.\nExample:\n<!-- x\n-->\nChoose: 2.", 75, 6, false},
	{"bare_comment_pair", "Keep.\nExample:\n<!-- x --> <!-- y --> Choose: 2.", 86, 4, false},
	{"bare_comment_rows", "Keep.\nExample:\n<!-- x -->\n<!-- y -->\nChoose: 2.", 86, 6, false},
	{"bare_comment_child", "Keep.\n- Example:\n  <!-- x -->\n  - Choose: 2.", 83, 5, false},
	{"partial_comment", "Keep.\nExample: pick\n<!-- x --> option 2.", 79, 4, false},
	{"partial_multiline", "Keep.\nExample: pick\n<!-- x\n--> option 2.", 79, 5, false},
	{"bare_inline_tail", "Keep.\nExample: <!-- x -->\nChoose: 2.", 75, 4, false},
	{"bare_comment_blank", "Keep.\nExample:\n<!-- x\n\n--> Choose: 2.", 76, 6, false},
	{"comment_bold_label", "Keep. <!-- é --> <!-- y --> **Example:**\r\nChoose: 2.", 92, 3, false},
	{"comment_nested", "Keep.\n- Example:\n  - <!-- x --> Example:\n    <!-- y -->\n    - Choose: 2.", 111, 6, false},
	{"comment_opaque", "Keep.\nExample:\n<!-- x --> `code` “quote”\nChoose: 2.", 94, 5, false},
	{"comment_live_same", "Keep.\nExample:\n<!-- x --> Choose: 1. Choose: 2.", 86, 4, true},
	{"comment_label_live", "Keep. <!-- x --> Example: Choose: 1. Choose: 2.", 86, 2, true},
	{"comment_child_live", "Keep.\n- Example:\n  <!-- x -->\n  - Choose: 1.\n- Choose: 2.", 96, 6, true},
	{"comment_peer_live", "Keep.\n- Example:\n  <!-- x -->\n- Choose: 2.", 81, 5, true},
	{"comment_blank_live", "Keep.\nExample: pick\n<!-- x -->\n\noption 2.", 80, 6, true},
	{"comment_heading_live", "Keep.\nExample:\n<!-- x -->\n### Decision\nChoose: 2.", 88, 6, true},
	{"comment_plain_live", "Keep.\n<!-- x --> <!-- y\n--> Choose: 2.", 77, 4, true},
	{"comment_partial_stop", "Keep.\nExample: pick\n<!-- x. --> option 2.", 80, 4, false},
	{"comment_partial_blank", "Keep.\nExample: pick\n<!-- x\n\n--> option 2.", 80, 6, false},
	{"comment_dedent_live", "Keep.\n- Example:\n<!-- x -->\n- Choose: 2.", 79, 5, true},
	{"comment_fresh_live", "Keep.\nExample: pick\n<!-- x -->\nChoose: 2.", 80, 5, true},
	{"comment_label_bare", "Keep.\n<!-- x\n--> Example:\nChoose: 2.", 75, 5, false},
	{"comment_partial_independent", "Keep.\nExample: pick\n<!-- x --> option 1. Choose: 2.", 90, 4, true},
	{"comment_dedent_code", "- Keep.\n<!-- x -->\n    Choose: 2.", 72, 4, false},
	{"comment_after_child_code", "Keep.\n- Example:\n<!-- x --> Choose: 1.\n    Choose: 2.", 92, 5, false},
	{"bare_label", "Keep.\nExample:\nChoose: 2.", 64, 4, false},
	{"bare_scope", "Keep.\nExample:\nScope: 2.", 63, 4, false},
	{"decision_after", "Example: Choose: 1\nChoose: 2.", 68, 3, true},
	{"hard_stop", "Example: pick 1. Use 2.", 62, 2, true},
	{"container_break", "- Keep. `\n    ***\n  `2`", 62, 4, false},
	{"stacked_break", "- Keep. `\n    - 1. ___\n  `2`", 67, 4, false},
	{"tab_run", "Keep. `\n\t***\n2`", 54, 4, false},
	{"quote_wrap", "Keep. \"Pick\n    one of\n2\"", 64, 4, false},
	{"code_wrap", "Keep. `Pick\n    one of\n2`", 64, 4, false},
	{"leading_tab", "\t`\nKeep. `2`", 51, 3, false},
	{"after_list", "- Example: Choose: 1\nChoose: 2.", 70, 3, true},
	{"spaced_quote", "Keep. \"\n   ** \t* \n\"2\"", 60, 4, false},
	{"spaced_dashes", "Keep. `\n-- -\n`2`", 55, 4, false},
	{"only_bare_period", "Keep.\nExample.\nChoose: 2.", 64, 4, false},
	{"real_after_wrap", "Keep.\nExample: pick\noption 2. Use 2.", 75, 4, true},
	{"label_again", "Keep.\nExample: Choose: 1\nChoose: 2.", 74, 4, true},
	{"after_repeated", "Keep.\nExample: pick\noption 2. Use 2.", 68, 4, false},
	{"period", "Keep.\nExample: pick 1. Use 2.", 68, 3, true},
	{"repeated_break", "Keep. `\n****\n`2`", 55, 4, false},
	{"unordered", "Keep.\n- Example: pick\n- Use 2.", 69, 4, true},
	{"indented_choice", "Keep.\nExample: pick\n  Choose: 2.", 71, 4, false},
	{"indented_scope", "Keep.\nExample: pick\n  Scope: 2.", 70, 4, false},
	{"list_tab_break", "- Keep. `\n\t***\n  `2`", 59, 4, false},
	{"tab_marker_break", "-\tKeep. `\n      ***\n  `2`", 64, 4, false},
	{"tab_overindent", "- Keep. `\n\t  ***\n2`", 58, 4, false},
	{"nested_peer", "Keep.\n- Example: pick\n  - Use 2.", 71, 4, false},
	{"example_crlf", "Keep.\nExample: choose No.\r\n2.", 68, 4, false},
	{"number_decision", "Keep.\nChoose option No. 2.", 65, 3, true},
	{"after_wrapped", "Keep.\nExample: pick\noption 2. Choose: 2.", 79, 4, true},
	{"peer_item", "Example: pick\n- Choose: 2.", 65, 3, true},
	{"nested_item", "Keep.\n- Example: pick\n  - Choose: 2.", 75, 4, false},
	{"item_wrapped_label", "- Keep.\n    Example: pick\n  option 2.", 76, 4, false},
	{"item_after_label", "- Keep.\n    Example: pick\n  option 1. Choose: 2.", 87, 4, true},
	{"item_code_indent", "- Keep.\n      Choose: 2.", 63, 3, false},
	{"nested_break", "- Keep. `\n    - Child\n      ***\n`2`", 74, 5, false},
	{"child_break", "- Keep.\n    - Child `\n      ***\n`2`", 74, 5, false},
	{"deep_marker_code", "- Keep. `\n      - Child\n2`", 65, 4, false},
	{"nested_fence", "- Keep.\n    - ~~~\nChoose: 2.\n~~~", 67, 4, false},
	{"continued_fence", "- Keep.\n    ~~~\n    Choose: 2.\n    ~~~", 69, 4, false},
	{"after_continued_fence", "- Keep.\n    ~~~\n    <!--\n    ~~~\n    Choose: 2.", 86, 6, true},
	{"after_marker_fence", "10. ~~~\n    Choose: 1.\n    ~~~\nChoose: 2.", 80, 5, true},
	{"nested_continued_fence", "- Keep.\n    - Child\n\t\t~~~\n        Choose: 2.\n\t\t~~~", 83, 5, false},
	{"overindented_close", "- Keep.\n    ~~~\n      ~~~\n  Choose: 2.\n    ~~~", 77, 5, false},
	{"after_fence_info", "Keep.\n~~~ <!--\n~~~\nChoose: 2.", 68, 5, true},
	{"bare_list", "Keep.\nExample:\n- Choose: 2.", 66, 4, false},
	{"bare_blank_list", "Keep.\nExample:\n\n- Choose: 2.", 67, 5, false},
	{"after_bare_list", "Keep.\nExample:\n- Choose: 1.\n- Choose: 2.", 79, 5, true},
	{"after_bare_blank_list", "Keep.\nExample:\n\n1. Choose: 1.\n2. Choose: 2.", 82, 6, true},
	{"bare_child", "Keep.\n- Example:\n  - Choose: 2.", 70, 4, false},
	{"indent_child", "Keep.\n- Example:\n    - Choose: 2.", 72, 4, false},
	{"bare_blank", "Keep.\nExample:\n\nChoose: 2.", 65, 5, false},
	{"after_partial_blank", "Keep.\nExample: pick\n\nChoose option 2.", 76, 5, true},
	{"empty_item", "Keep.\n- \n\n    Choose: 2.", 63, 5, false},
	{"bare_blank_child", "Keep.\n- Example:\n\n  - Choose: 2.", 71, 5, false},
	{"after_bare_blank", "Keep.\nExample:\n\nChoose: 1. Choose: 2.", 76, 5, true},
	{"wide_parent", "Keep.\n10. Example:\n    - Choose: 2.", 74, 4, false},
	{"fresh_peer", "Keep.\n10. Example:\n  - Choose: 2.", 72, 4, true},
	{"bare_peer", "Keep.\n- Example:\n- Choose: 2.", 68, 4, true},
	{"deep_peer", "- Keep.\n    - Example:\n    - Choose: 2.", 78, 4, true},
	{"after_child", "Keep.\n- Example:\n  - Choose: 1.\n- Choose: 2.", 83, 5, true},
	{"completed_parent", "Keep.\n- Example: pick 1.\n  - Choose: 2.", 78, 4, true},
	{"lazy_quote", "Keep.\n> Example:\nChoose option 2.", 72, 4, false},
	{"after_blockquote", "> Example:\nChoose option 1.\n\nChoose option 2.", 84, 5, true},
	{"quote_peer", "> Example:\n- Choose: 2.", 62, 3, true},
	{"quote_break", "> Example:\n***\nChoose: 2.", 64, 4, true},
	{"code_comment_payload", "Keep. `Choose: 2 <!--` -->", 56, 2, false},
	{"code_comment_pair", "Keep. `<!--` --> `2`", 59, 2, false},
	{"after_code_comment", "Keep. `<!--`\nChoose: 2.", 62, 3, true},
	{"code_comment_wrap", "Keep. `Choose: 2\n<!--` -->", 56, 2, false},
	{"code_comment_wrap_close", "- Keep. ``<!--\n    `Choose: 1.``\n  Choose: 2.", 84, 4, true},
	{"code_comment_child", "Keep. `<!--`\n### Constraints (Captain D117, 2026-12-11)\n--> Choose: 2.", 109, 4, false},
	{"leading_tick_comment", "    `\nKeep. <!-- ` Choose: 2. -->", 68, 3, false},
	{"leading_code_comment", "    <!--\nKeep. Choose: 2.", 64, 3, true},
	{"comment_ticks", "Keep. <!-- ` --> Choose: 2. `x`", 66, 2, true},
	{"comment_tick_wrap", "Keep. <!-- `\n--> `2`", 59, 3, false},
	{"comment_then_code", "Keep. <!-- ` --> `<!--` Choose: 2.", 73, 2, true},
	{"code_then_comment", "Keep. `<!--` <!-- Choose: 2. -->", 67, 2, false},
	{"comment_after_break", "Keep. `<!--\n***\n` Choose: 2.", 67, 4, false},
	{"comment_after_blank", "Keep. `<!--\n\n` Choose: 2.", 64, 4, false},
	{"comment_after_item", "Keep. `<!--\n- ` Choose: 2.", 65, 3, false},
	{"comment_after_heading", "Keep. `<!--\n### Details\n` Choose: 2.", 75, 4, false},
	{"comment_after_fence", "- Keep. `<!--\n    ~~~\n    `\n    ~~~\nChoose: 2.", 85, 6, false},
	{"comment_after_quote", "Keep. `<!--\n> x`\n\n Choose: 2.", 68, 5, false},
	{"comment_in_heading", "Keep.\n### Notes <!--\nChoose: 2.", 70, 4, false},
	{"comment_unmatched_width", "Keep. ``<!-- ` Choose: 2.", 64, 2, false},
	{"fence_marker_payload", "- Keep.\n    ~~~\n    - ~~~\n  Choose: 2.\n    ~~~", 77, 5, false},
	{"fence_short_close", "- Keep.\n    ~~~~\n    ~~~\n  Choose: 2.\n    ~~~~", 76, 5, false},
	{"fence_info_close", "- Keep.\n    ~~~\n    ~~~ info\n  Choose: 2.\n    ~~~", 80, 5, false},
	{"fence_nested_comment", "- Keep.\n    <!--\n    ~~~\n    --> Choose: 2.", 82, 5, true},
	{"comment", "Keep.\n<!-- Choose option 2. -->", 66, 3, false},
	{"multiline_comment", "Keep.\n<!--\nChoose option 2.\n-->", 66, 4, false},
	{"comment_split", "Keep.\n<!--\n## Constraints (Captain D117 B, 2026-12-12)\n-->\nChoose: 2.", 108, 6, true},
	{"open_comment", "Keep.\n<!--\nChoose: 2.", 60, 4, false},
	{"short_comment", "Keep.\n<!--> Choose: 2.", 61, 3, false},
	{"blank_in_comment", "Keep.\n<!--\n\nChoose: 2.", 61, 5, false},
	{"inline_comment", "Keep. <!-- Choose: 2. -->", 60, 2, false},
	{"second_comment", "Keep. <!-- one --> <!-- Choose: 2. -->", 73, 2, false},
	{"comment_suffix", "Keep. <!-- Choose: 1. --> Choose: 2.", 75, 2, true},
	{"after_inline_comment", "Keep.\n<!-- Choose: 1. --> Choose: 2.", 75, 3, true},
	{"after_comment", "Keep.\n<!--\nChoose: 1.\n-->\nChoose: 2.", 75, 6, true},
	{"comment_fence", "Keep.\n<!--\n~~~\n-->\nChoose: 2.", 68, 6, true},
	{"fenced_comment", "Keep.\n~~~\n<!--\n~~~\nChoose: 2.", 68, 6, true},
	{"after_blank", "Example: pick\n\nChoose: 2.", 64, 4, true},
	{"after_break", "Example: pick\n***\nChoose: 2.", 67, 4, true},
	{"before_inline", "Keep.\nChoose: 2 `x`", 55, 3, true},
	{"after_inline", "Keep.\n`x` Choose: 2", 59, 3, true},
}...)

func testNumericSelections(t *testing.T) {
	// A visible word fragment is not an independently selectable option.
	cases := []rulingProseCase{
		{"word_prefix", "Keep. Choose: 2<!-- x -->C.", 55, 2, false},
		{"word_suffix", "Keep. Choose: B<!-- x -->2.", 66, 2, false},
		{"word_repeat", "Keep. Choose: 2<!-- x --><!-- y -->_.", 55, 2, false},
		{"word_multiline", "Keep. Choose: 1<!-- x\n- y\n--><!-- z -->2.", 80, 4, false},
	}
	for _, tc := range append(cases, rulingProseCases...) {
		t.Run(tc.name, func(t *testing.T) {
			body, p := blockFixture()
			body.Body = numericHeading + tc.text
			p.Passage = rulingPassage{0, len(body.Body), Span{1, 2 + strings.Count(tc.text, "\n")}, body.Body}
			body.LastChange = map[rulingPassage]string{p.Passage: "placed"}
			p.Option = ""
			p.Choice = rulingChoice{true, []string{"1", "2"}, []rulingPassage{{tc.start, tc.start + 1, Span{tc.line, tc.line}, "2"}}}
			blocks := scanRulingBlocks(body.Body)
			if tc.name == "code_comment_child" {
				if len(blocks) != 2 || blocks[1].Decision != "D117" {
					t.Fatalf("missing nested ruling (see docs/rulings.md): %+v", blocks)
				}
				if option, reason := rulingSelection(blocks[1], p.Choice); option != "2" || reason != "" {
					t.Fatalf("nested selection %q (%s) (see docs/rulings.md)", option, reason)
				}
			} else if len(blocks) != 1 {
				t.Fatalf("expected one live block, got %d (see docs/rulings.md)", len(blocks))
			}
			if blocks[0].rulingPassage != p.Passage {
				t.Fatalf("block passage %+v want %+v", blocks[0].rulingPassage, p.Passage)
			}
			option, reason := rulingSelection(blocks[0], p.Choice)
			pin, gap := pinPlacement(body, p, instant(0))
			if tc.visible {
				if option != "2" || reason != "" || gap != "" || pin.Option != "2" || pin.Block.rulingPassage != p.Passage {
					t.Fatalf("visible selection %q (%s), pin %q (%s) (see docs/rulings.md)", option, reason, pin.Option, gap)
				}
			} else if option != "" || reason != "selection_not_literal" || pin != (pinnedPlacement{}) || gap != "selection_not_literal" {
				t.Fatalf("opaque selection %q (%s), pin %q (%s) (see docs/rulings.md)", option, reason, pin.Option, gap)
			}
		})
	}
}

func testRulingChoices(t *testing.T) {
	const plain = "## Constraints (Captain D89, 2026-12-11)"
	const nested = "### Constraints (Captain D117, 2026-12-11)\nChoose: C"
	c := rulingPassage{49, 50, Span{2, 2}, "C"}
	for _, tc := range []struct {
		name, title, heading, text string
		selections                 []rulingPassage
		want, gap                  string
	}{
		{"split_token", plain, "", "Keep. Choose: B<!-- x -->C", []rulingPassage{{55, 57, Span{2, 2}, "BC"}}, "", "selection_passage"},
		{"split_literal", plain, "", "Keep. Choose: B<!-- x -->C", []rulingPassage{{55, 67, Span{2, 2}, "B<!-- x -->C"}}, "", "selection_not_literal"},
		{"no_choice", plain, "", "Keep.", nil, "", ""},
		{"unique", plain, "", "Choose: C", []rulingPassage{c}, "C", ""},
		{"blank_boundary", plain, "", "Keep. “\n\nChoose: C”", []rulingPassage{{60, 61, Span{4, 4}, "C"}}, "C", ""},
		{"agree", blockTitle, "C", "Choose: C", []rulingPassage{{51, 52, Span{2, 2}, "C"}}, "C", ""},
		{"unknown", blockTitle, "C", "Keep.", nil, "", "unknown_choice"},
		{"missing", plain, "", "Keep.", nil, "", "missing_selection"},
		{"spurious", blockTitle, "C", "Keep.", nil, "", "unexpected_selection"},
		{"invented", blockTitle, "C", "Keep.", nil, "", "unknown_option"},
		{"multiple", plain, "", "Choose: C or B", []rulingPassage{c, {54, 55, Span{2, 2}, "B"}}, "", "multiple_selections"},
		{"misplaced", plain, "", "Choose: C", []rulingPassage{{59, 60, Span{4, 4}, "C"}}, "", "selection_passage"},
		{"wrong_line", plain, "", "Choose: C", []rulingPassage{{49, 50, Span{1, 1}, "C"}}, "", "selection_passage"},
		{"stale", plain, "", "Choose: B", []rulingPassage{c}, "", "selection_passage"},
		{"quoted", plain, "", "Select “C”", []rulingPassage{{51, 52, Span{2, 2}, "C"}}, "", "selection_not_literal"},
		{"inline", plain, "", "Select `C`", []rulingPassage{c}, "", "selection_not_literal"},
		{"after_underscore", plain, "", "Choose: _C", []rulingPassage{{50, 51, Span{2, 2}, "C"}}, "", "selection_not_literal"},
		{"before_underscore", plain, "", "Choose: C_", []rulingPassage{c}, "", "selection_not_literal"},
		{"word_fragment", plain, "", "Choose: Copy", []rulingPassage{c}, "", "selection_not_literal"},
		{"suffix_fragment", plain, "", "Choose: BC", []rulingPassage{{50, 51, Span{2, 2}, "C"}}, "", "selection_not_literal"},
		{"heading", blockTitle, "C", "Keep.", []rulingPassage{{28, 29, Span{1, 1}, "C"}}, "", "selection_not_literal"},
		{"example_option", plain, "", "Keep.\n### Sample\nC", []rulingPassage{{58, 59, Span{4, 4}, "C"}}, "", "selection_not_literal"},
		{"only_example", plain, "", "Example: Choose: C", []rulingPassage{{58, 59, Span{2, 2}, "C"}}, "", "placement_location"},
		{"inline_example", plain, "", "Keep.\nExample: Choose: C", []rulingPassage{{64, 65, Span{3, 3}, "C"}}, "", "selection_not_literal"},
		{"paragraph_example", plain, "", "Keep.\n\nExample: Choose: C", []rulingPassage{{65, 66, Span{4, 4}, "C"}}, "", "selection_not_literal"},
		{"listed_example", plain, "", "Keep.\n- **Example:** Choose: C", []rulingPassage{{70, 71, Span{3, 3}, "C"}}, "", "selection_not_literal"},
		{"after_example", plain, "", "Example: Choose: C\nChoose: C", []rulingPassage{{68, 69, Span{3, 3}, "C"}}, "C", ""},
		{"leading_code", plain, "", "    `\nKeep. `C`", []rulingPassage{{54, 55, Span{3, 3}, "C"}}, "", "selection_not_literal"},
		{"leading_quote", plain, "", "\t\"\nSelect \"C\" now", []rulingPassage{{52, 53, Span{3, 3}, "C"}}, "", "selection_not_literal"},
		{"blank_code", plain, "", "Keep.\n\n\t`\nUse `C` now", []rulingPassage{{56, 57, Span{5, 5}, "C"}}, "", "selection_not_literal"},
		{"blank_quote", plain, "", "Keep.\n\n    \"\nSelect \"C\" now", []rulingPassage{{62, 63, Span{5, 5}, "C"}}, "", "selection_not_literal"},
		{"after_indent", plain, "", "    `\nUse `C` now. Choose: C", []rulingPassage{{68, 69, Span{3, 3}, "C"}}, "C", ""},
		{"sentence_example", plain, "", "Keep. Example: Choose: C", []rulingPassage{{64, 65, Span{2, 2}, "C"}}, "", "selection_not_literal"},
		{"bold_example", plain, "", "Keep.\n**Example**: Choose: C", []rulingPassage{{68, 69, Span{3, 3}, "C"}}, "", "selection_not_literal"},
		{"task_example", plain, "", "Keep.\n- [x] **Example**: Choose: C", []rulingPassage{{74, 75, Span{3, 3}, "C"}}, "", "selection_not_literal"},
		{"before_example", plain, "", "Choose: C. Example: Choose: C", []rulingPassage{{49, 50, Span{2, 2}, "C"}}, "C", ""},
		{"after_sentence_example", plain, "", "Example: Choose: C. Choose: C", []rulingPassage{{69, 70, Span{2, 2}, "C"}}, "C", ""},
		{"after_list_example", plain, "", "- Example: Choose: C\n- Choose: C", []rulingPassage{{72, 73, Span{3, 3}, "C"}}, "C", ""},
		{"nested_ruling", plain, "", "Keep.\n" + nested, []rulingPassage{{98, 99, Span{4, 4}, "C"}}, "", "selection_not_literal"},
		{"nested_owner", plain, "", "Keep.\n" + nested, []rulingPassage{{98, 99, Span{4, 4}, "C"}}, "C", ""},
		{"nested_section", plain, "", "Keep.\n### Details\nChoose: C", []rulingPassage{{67, 68, Span{4, 4}, "C"}}, "C", ""},
		{"spaces_quote", plain, "", "Keep. “Pick\n    one of\nC”", []rulingPassage{{66, 67, Span{4, 4}, "C"}}, "", "selection_not_literal"},
		{"tab_quote", plain, "", "Keep. “Pick\n\tone of\nC”", []rulingPassage{{63, 64, Span{4, 4}, "C"}}, "", "selection_not_literal"},
		{"spaces_code", plain, "", "Keep. `Pick\n    one of\nC`", []rulingPassage{{64, 65, Span{4, 4}, "C"}}, "", "selection_not_literal"},
		{"tab_code", plain, "", "Keep. `Pick\n\tone of\nC`", []rulingPassage{{61, 62, Span{4, 4}, "C"}}, "", "selection_not_literal"},
		{"after_quote", plain, "", "Keep. “Pick\n    one of\nC” Choose: C", []rulingPassage{{79, 80, Span{4, 4}, "C"}}, "C", ""},
		{"after_code", plain, "", "Keep. `Pick\n    one of\nC` Choose: C", []rulingPassage{{75, 76, Span{4, 4}, "C"}}, "C", ""},
		{"wrapped_quote", plain, "", "Keep. “Pick\nC”", []rulingPassage{{55, 56, Span{3, 3}, "C"}}, "", "selection_not_literal"},
		{"quoted_line", plain, "", "Keep.\n> C", []rulingPassage{{49, 50, Span{3, 3}, "C"}}, "", "selection_not_literal"},
		{"spaces", plain, "", "Keep.\n    C", []rulingPassage{{51, 52, Span{3, 3}, "C"}}, "", "selection_not_literal"},
		{"tab", plain, "", "Keep.\n\tC", []rulingPassage{{48, 49, Span{3, 3}, "C"}}, "", "selection_not_literal"},
		{"fenced", plain, "", "Keep.\n~~~\nC", []rulingPassage{{51, 52, Span{4, 4}, "C"}}, "", "selection_not_literal"},
		{"disagree", blockTitle, "C", "Choose: B", []rulingPassage{{51, 52, Span{2, 2}, "B"}}, "", "selection_disagreement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, p := blockFixture()
			body.Body = tc.title + "\n" + tc.text
			p.Passage = rulingPassage{0, len(body.Body), Span{1, 2 + strings.Count(tc.text, "\n")}, body.Body}
			body.LastChange = map[rulingPassage]string{p.Passage: "placed"}
			p.Option = tc.heading
			p.Choice.Selections = tc.selections
			switch tc.name {
			case "nested_owner":
				p.Decision = "D117"
				p.Passage = rulingPassage{47, 99, Span{3, 4}, nested}
				body.LastChange = map[rulingPassage]string{p.Passage: "placed"}
			case "misplaced":
				body.Body += "\n## Peer\nC"
				p.Passage.End++
				p.Passage.Quote += "\n"
				body.LastChange = map[rulingPassage]string{p.Passage: "placed"}
			case "unknown":
				p.Choice.Complete = false
			case "no_choice", "spurious":
				p.Choice.Options = nil
			case "split_token", "split_literal":
				p.Choice.Options = []string{"BC", "B<!-- x -->C"}
			case "invented":
				p.Choice.Options = []string{"A", "B"}
			}
			if tc.gap != "" {
				wantPlacementGap(t, body, p, tc.gap)
				if tc.gap == "placement_location" {
					return // No substantive block to select from.
				}
				// A zero pin alone would hide a selection returned alongside a gap.
				block := scanRulingBlocks(body.Body)[0]
				if option, reason := rulingSelection(block, p.Choice); option != "" || reason != tc.gap {
					t.Fatalf("rejected choice %q reason %q want empty choice and %q", option, reason, tc.gap)
				}
				return
			}
			got, gap := pinPlacement(body, p, instant(0))
			if gap != "" || got.Option != tc.want || got.Block.rulingPassage != p.Passage {
				t.Fatalf("selection %q gap %q want %q", got.Option, gap, tc.want)
			}
		})
	}
}

func testExactPassage(t *testing.T) {
	outer := rulingPassage{10, 18, Span{5, 6}, "One\nTwo\n"}
	for _, tc := range []struct {
		name string
		p    rulingPassage
		want bool
	}{
		{"both_lines", rulingPassage{10, 18, Span{5, 6}, "One\nTwo\n"}, true},
		{"second_line", rulingPassage{14, 17, Span{6, 6}, "Two"}, true},
		{"before", rulingPassage{9, 13, Span{5, 5}, "xOne"}, false},
		{"after", rulingPassage{14, 19, Span{6, 7}, "Two\nx"}, false},
		{"empty_span", rulingPassage{14, 14, Span{6, 6}, ""}, false},
		{"bad_span", rulingPassage{10, 17, Span{5, 5}, "One\nTwo"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := exactPassage(outer, tc.p); got != tc.want {
				t.Fatalf("exact passage %v want %v", got, tc.want)
			}
		})
	}
}

func wantPlacementGap(t *testing.T, body bodyObservation, p placementProof, want string) {
	t.Helper()
	got, gap := pinPlacement(body, p, instant(0))
	if got != (pinnedPlacement{}) || gap != want {
		t.Fatalf("pin %q gap %q want no pin and %q", got.Event.ID, gap, want)
	}
}

func TestRulingPlacement(t *testing.T) {
	for _, tc := range []struct {
		name, gap string
		change    func(*bodyObservation, *placementProof)
	}{
		{"unverified_body", "unverified_body", func(b *bodyObservation, _ *placementProof) { b.Verified = false }},
		{"partial", "incomplete_body", func(b *bodyObservation, _ *placementProof) { b.Complete = false }},
		{"unverified_proof", "unverified_placement", func(_ *bodyObservation, p *placementProof) { p.Verified = false }},
		{"repository", "placement_repository", func(_ *bodyObservation, p *placementProof) { p.Repo.RepoID = "43" }},
		{"issue", "placement_issue", func(_ *bodyObservation, p *placementProof) { p.Issue = blockIssue + "1" }},
		{"revision", "placement_revision", func(b *bodyObservation, _ *placementProof) { b.Revision = "r4" }},
		{"missing_revision", "placement_revision", func(b *bodyObservation, p *placementProof) {
			b.Revision, p.Revision = "", ""
		}},
		{"event", "placement_event", func(_ *bodyObservation, p *placementProof) { p.Event.ID = "other" }},
		{"missing_event", "missing_event", func(b *bodyObservation, p *placementProof) { b.LastChange[p.Passage], p.Event.ID = "", "" }},
		{"absent_change", "missing_event", func(b *bodyObservation, _ *placementProof) { b.LastChange = nil }},
		{"start", "placement_location", func(_ *bodyObservation, p *placementProof) { p.Passage.Start++ }},
		{"end", "placement_location", func(_ *bodyObservation, p *placementProof) { p.Passage.End++ }},
		{"lines", "placement_location", func(_ *bodyObservation, p *placementProof) { p.Passage.Span.End++ }},
		{"whitespace", "placement_quote", func(_ *bodyObservation, p *placementProof) {
			p.Passage.Quote = blockTitle + "\nScope:\tsrc/**\nKeep records.\n"
		}},
		{"scope", "placement_quote", func(_ *bodyObservation, p *placementProof) {
			p.Passage.Quote = blockTitle + "\nScope: lib/**\nKeep records.\n"
		}},
		{"subclause", "placement_quote", func(b *bodyObservation, p *placementProof) {
			b.Body = "Intro\n" + blockText + "- Never drop.\n"
			b.LastChange = map[rulingPassage]string{{6, 91, Span{2, 5}, blockText + "- Never drop.\n"}: "placed"}
			p.Passage = rulingPassage{6, 91, Span{2, 5}, blockText + "             \n"}
		}},
		{"decision", "placement_decision", func(_ *bodyObservation, p *placementProof) { p.Decision = "D88" }},
		{"date", "placement_date", func(_ *bodyObservation, p *placementProof) { p.Date = "2026-12-12" }},
		{"option", "placement_option", func(_ *bodyObservation, p *placementProof) { p.Option = "B" }},
		{"unproven_time", "placement_time", func(_ *bodyObservation, p *placementProof) { p.Event.TimeProven = false }},
		{"zero_time", "placement_time", func(_ *bodyObservation, p *placementProof) { p.Event.At = time.Time{} }},
		{"future", "placement_time", func(_ *bodyObservation, p *placementProof) { p.Event.At = instant(0).Add(time.Nanosecond) }},
		{"changed_prefix", "placement_changed", func(_ *bodyObservation, p *placementProof) {
			p.HistoryComplete = false
			p.Edits = []placementEdit{{"r1", "r2", false}}
		}},
		{"cycle", "broken_history", func(_ *bodyObservation, p *placementProof) {
			p.Edits = []placementEdit{{"r1", "r2", true}, {"r2", "r4", true}, {"r4", "r2", true}, {"r2", "r3", true}}
		}},
		{"partial_history", "missing_history", func(_ *bodyObservation, p *placementProof) { p.HistoryComplete = false }},
		{"missing_origin", "missing_history", func(_ *bodyObservation, p *placementProof) { p.Event.Revision, p.Edits[0].From = "", "" }},
		{"broken_link", "broken_history", func(_ *bodyObservation, p *placementProof) { p.Edits[1].From = "rX" }},
		{"blank_link", "broken_history", func(_ *bodyObservation, p *placementProof) { p.Edits[0].To, p.Edits[1].From = "", "" }},
		{"replay", "broken_history", func(_ *bodyObservation, p *placementProof) { p.Edits[0].To, p.Edits[1].From = "r1", "r1" }},
		{"changed", "placement_changed", func(_ *bodyObservation, p *placementProof) { p.Edits[0].Unchanged = false }},
		{"uncovered", "uncovered_revision", func(_ *bodyObservation, p *placementProof) { p.Edits = p.Edits[:1] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, p := blockFixture()
			tc.change(&body, &p)
			wantPlacementGap(t, body, p, tc.gap)
		})
	}

	t.Run("unrelated_edit", func(t *testing.T) {
		body, p := blockFixture()
		wantPlacement(t, body, p)
	})
	t.Run("snapshot_endpoint", func(t *testing.T) {
		body, p := blockFixture()
		p.Event.At = instant(0).In(time.FixedZone("east", 3600))
		wantPlacement(t, body, p)
	})
	t.Run("duplicate_occurrences", func(t *testing.T) {
		body, p := blockFixture()
		body.Body = "Intro\n" + blockText + blockText
		second := rulingPassage{77, 148, Span{5, 7}, blockText}
		body.LastChange[second] = "second"
		wantPlacement(t, body, p)
		p.Passage = second
		wantPlacementGap(t, body, p, "placement_event")
		p.Event.ID = "second"
		wantPlacement(t, body, p)
	})
	for _, name := range []string{"move", "copy", "scope_edit", "option_edit", "restore"} {
		t.Run(name, func(t *testing.T) {
			body, old := blockFixture()
			_, fresh := blockFixture()
			wantPlacement(t, body, old)
			stale := "placement_event"
			switch name {
			case "move":
				stale = "placement_location"
				body.Body = "Preface\n" + blockText
				fresh.Passage = rulingPassage{8, 79, Span{2, 4}, blockText}
			case "copy":
				stale = "placement_issue"
				body.Issue = "https://forge.example/orchard/archive/issues/302"
				fresh.Issue = "https://forge.example/orchard/archive/issues/302"
			case "scope_edit":
				stale = "placement_quote"
				body.Body = "Intro\n" + blockTitle + "\nScope: lib/**\nKeep records.\n"
				fresh.Passage.Quote = blockTitle + "\nScope: lib/**\nKeep records.\n"
			case "option_edit":
				stale = "placement_quote"
				body.Body = "Intro\n## Constraints (Captain D89 B, 2026-12-11)\nScope: src/**\nKeep records.\n"
				fresh.Passage.Quote = "## Constraints (Captain D89 B, 2026-12-11)\nScope: src/**\nKeep records.\n"
				fresh.Option = "B"
			}
			// Even after attaching the old act to the new coordinates and
			// text, only the newly observed event can pin this occurrence.
			body.LastChange = map[rulingPassage]string{fresh.Passage: "new"}
			wantPlacementGap(t, body, old, stale)
			fresh.Event = placementEvent{ID: "new", Revision: "r3", Actor: old.Event.Actor, At: instant(-1), TimeProven: true}
			fresh.Edits = nil
			wantPlacement(t, body, fresh)
			old.Issue, old.Passage, old.Option = fresh.Issue, fresh.Passage, fresh.Option
			wantPlacementGap(t, body, old, "placement_event")
		})
	}
}

func wantPlacement(t *testing.T, body bodyObservation, p placementProof) {
	t.Helper()
	got, gap := pinPlacement(body, p, instant(0))
	if gap != "" || got.Repo != exampleRepository() || got.Issue != body.Issue || got.Revision != "r3" ||
		got.Block.rulingPassage != p.Passage || got.Block.Decision != "D89" || got.Block.Date != "2026-12-11" ||
		got.Block.Option != p.Option || got.Option != p.Option || got.Event != p.Event {
		t.Fatalf("pin %+v gap %q want %+v", got, gap, p)
	}
}
