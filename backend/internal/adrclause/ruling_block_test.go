package adrclause

import (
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
		{"long_close", "~~~\n~~~~\n" + blockText, []rulingPassage{{9, 80, Span{3, 5}, blockText}}},
		{"invalid_info", "```a`b\n" + blockText, []rulingPassage{{7, 78, Span{2, 4}, blockText}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := scanRulingBlocks(tc.body)
			if len(got) != len(tc.want) {
				t.Fatalf("block count %d want %d", len(got), len(tc.want))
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
			p.Passage = rulingPassage{len(tc.prefix), len(tc.prefix) + len(literal), Span{line, line + 1}, literal}
			body.LastChange = map[rulingPassage]string{p.Passage: "placed"}
			p.Decision, p.Date = tc.decision, tc.date
			if tc.name == "option_syntax" {
				p.Option = "C?"
				p.Choice.Options = []string{"B", "C?"}
			}
			if got := scanRulingBlocks(body.Body); len(got) != 0 {
				t.Fatalf("spurious block %q", got[0].Quote)
			}
			wantPlacementGap(t, body, p, "placement_location")
		})
	}
	testRulingChoices(t)
	testExactPassage(t)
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
