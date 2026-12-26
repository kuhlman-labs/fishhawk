package adrclause

import (
	"bytes"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestSelectorCount(t *testing.T) {
	const path = "policy/log/001-store.md"
	const side = "policy/log/clauses/001.json"
	const quote = "- Store each record.\n  - Preserve its key."
	const heading = "### Writes"
	for _, tc := range []struct {
		name, section, headingPath, query string
		count, start, end                 int
	}{
		{"nested", heading + "\n\n" + quote, "", "", 1, 24, 25},
		{"case", "### writes\n" + quote, "", "", 0, 0, 0},
		{"h1 reset", "### Old\n# New\n### Writes\n" + quote + "\n## Decision", "", "", 0, 0, 0},
		{"longer close", heading + "\n~~~test\n### Outside\n" + quote + "\n~~~~", "", "", 1, 25, 26},
		{"long fallback", heading + "\n" + strings.Repeat("a", 5001) + "b", "", strings.Repeat("a", 500) + "b", 1, 23, 23},
		{"wrong parent", "## Outside\n### Writes\n" + quote + "\n## Decision", "", "", 0, 0, 0},
		{"stale ancestry", "### Old\n#### Child\n" + heading + "\n" + quote, "", "", 1, 25, 26},
		{"skipped after reset", "### Old\n#### Child\n### New\n##### Writes\n" + quote, `"Decision", "New", "Writes"`, "", 1, 26, 27},
		{"closed fence", heading + "\n~~~\n~~~\n### Other\n" + quote, "", "", 0, 0, 0},
		{"seven", heading + "\n####### Other\n" + quote, "", "", 1, 24, 25},
		{"trim heading", "### Writes  \t\n" + quote, "", "", 1, 23, 24},
		{"moved", "### Other\n#### Writes\n" + quote, "", "", 0, 0, 0},
		{"renamed", "### Renamed\n" + quote, "", "", 0, 0, 0},
		{"retarget", "### Other\n#### Writes\n" + quote, `"Decision", "Other", "Writes"`, "", 1, 24, 25},
		{"six", "###### Writes\n" + quote, "", "", 1, 23, 24},
		{"repeated", heading + "\n" + quote + "\n" + heading + "\n" + quote, "", "", 2, 0, 0},
		{"other subtree", "### Elsewhere\n#### Writes\n" + quote + "\n" + heading + "\n" + quote, "", "", 1, 27, 28},
		{"fallback", heading + "\naaaabaaab", "", "aaab", 2, 0, 0},
		{"partial overlap", heading + "\nabababacababababa", "", "ababa", 5, 0, 0},
		{"overlap", heading + "\naaaa", "", "aaa", 2, 0, 0},
		{"indent", heading + "\n- Store each record.\n - Preserve its key.", "", "", 0, 0, 0},
		{"fence", heading + "\n   ~~~~\n## Other\n~~~\n## More\n~~~~\n" + quote, "", "", 1, 28, 29},
		{"ticks", heading + "\n```go\n## Other\n```\n" + quote, "", "", 1, 26, 27},
		{"wrong marker", heading + "\n```\n~~~\n## Other\n```\n" + quote, "", "", 1, 27, 28},
		{"inside fence", heading + "\n~~~\n" + quote + "\n~~~", "", "", 1, 24, 25},
		{"wrong fence", heading + "\n```\n~~~\n```text\n## Other\n```\n" + quote, "", "", 1, 28, 29},
		{"invalid info", heading + "\n```a`b\n### Other\n" + quote, "", "", 0, 0, 0},
		{"literal crlf", heading + "\n- Store each record.\r\n  - Preserve its key.", "", "", 0, 0, 0},
		{"column", heading + "\n ### Other\n" + quote, "", "", 1, 24, 25},
		{"cross heading", heading + "\n- Store each record.\n" + heading + "\n  - Preserve its key.", "", `- Store each record.\n### Writes\n  - Preserve its key.`, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, path, heading+"\n\n"+quote, tc.section)
			if tc.headingPath != "" {
				files[side] = bytes.ReplaceAll(files[side], []byte(`"Decision", "Writes"`), []byte(tc.headingPath))
			}
			if tc.query != "" {
				replaceFile(t, files, side, `- Store each record.\n  - Preserve its key.`, tc.query)
			}
			r := recordAt(t, bothOrders(t, files), "ADR-001")
			sel := r.Selectors["ADR-001.store"]
			if sel.Count != tc.count || sel.Valid != (tc.count == 1) || r.Valid != (tc.count == 1) {
				t.Fatalf("store count %d valid %v record %v sibling %v", sel.Count, sel.Valid, r.Valid, r.Selectors["ADR-001.format"].Valid)
			}
			line := 31 + strings.Count(tc.section, "\n") - strings.Count(heading+"\n\n"+quote, "\n")
			format := Citation{RecordID: "ADR-001", ClauseID: "ADR-001.format", Path: path, Revision: exampleCommit,
				HeadingPath: []string{"Decision", "Encoding"}, Span: Span{line, line}, Quote: "- Encode records as UTF-8."}
			if !reflect.DeepEqual(r.Selectors[format.ClauseID], Selection{Count: 1, Valid: true, Citation: &format}) {
				t.Fatalf("independent format citation %+v want %+v", r.Selectors[format.ClauseID].Citation, format)
			}
			if tc.count == 1 {
				c := sel.Citation
				if c == nil || c.Path != path || c.ClauseID != "ADR-001.store" || c.RecordID != "ADR-001" || c.Revision != exampleCommit || !slices.Equal(c.HeadingPath, r.Declaration.Clauses[0].HeadingPath) || c.Quote != r.Declaration.Clauses[0].Quote || tc.query == "" && c.Quote != quote || c.Span != (Span{tc.start, tc.end}) {
					t.Fatalf("citation %+v", c)
				}
			} else {
				code := "selector_missing"
				if tc.count > 1 {
					code = "selector_ambiguous"
				}
				if sel.Citation != nil || !slices.ContainsFunc(r.Findings, func(f Finding) bool {
					_, ok := f.Incomplete[Reason{code, "ADR-001.store"}]
					return f.ClaimID == "ADR-001.store" && f.RecordID == "ADR-001" && f.Field == "quote" && strings.HasPrefix(f.Detail, fmt.Sprintf("%d literal matches ", tc.count)) && ok
				}) {
					t.Fatalf("missing localized %s %v", code, r.Findings)
				}
			}
		})
	}
	t.Run("amendment", func(t *testing.T) {
		sel := recordAt(t, bothOrders(t, readExample(t)), "ADR-003").Selectors["ADR-003.pack"]
		want := packCitation(24)
		if !reflect.DeepEqual(sel, Selection{Count: 1, Valid: true, Citation: &want}) {
			t.Fatalf("bold citation %+v", sel.Citation)
		}
	})
}

// These boundaries matter even when two different streams yield the same
// final status (in particular, a swallowed detail before an option list).
func TestVoteBoundaries(t *testing.T) {
	const options = "- **Per-unit volume.** Extra space.\n- **One shared volume.** Coupling.\n\n**Details.**\n- **Cost.** High."
	for _, tc := range []struct {
		name, input string
		want        []string
	}{
		{"mechanism", "**Mechanism.** Use one directory\n**Rejected.**", []string{"**Mechanism.** Use one directory", "options **Rejected.**"}},
		{"step", "1. Create it\n**Rejected.**", []string{"1. Create it", "options **Rejected.**"}},
		{"choice", "First\n**Decided: the unit is local.**", []string{"First", "**Decided: the unit is local.**"}},
		{"unpaired label", "- **Decision:\n  Accepted.", []string{"- ", "Accepted."}},
		{"paired label", "- **Decision:**\n  Accepted.", []string{"- ", "vote Accepted."}},
		{"period outside", "- **Decision**.\n  Accepted.", []string{"- ", "vote Accepted."}},
		{"standalone", "**Verdict**\nRejected", []string{"vote Rejected"}},
		{"label option", "Final vote:\n**Rejected.**", []string{"options vote **Rejected.**"}},
		{"label", "We did not\nFinal vote:\nRejected", []string{"We did not", "vote Rejected"}},
		{"styled", "Before\n**Update:** We veto this ADR.", []string{"Before", "**Update:** We veto this ADR."}},
		{"inline", "Before\nFinal vote: Rejected.", []string{"Before", "Final vote: Rejected."}},
		{"no leak", "Final vote:\nPending.\nAfter", []string{"vote Pending.", "After"}},
		{"blank", "Before\n\nAfter", []string{"Before", "After"}},
		{"list", "Before\n- After", []string{"Before", "- After"}},
		{"quote", "Before\n> Example\nAfter", []string{"Before", "After"}},
		{"stop", "Before;\nAfter", []string{"Before;", "After"}},
		{"indented", "First\n  2) End", []string{"First", "2) End"}},
		{"plus", "Before\n+ After", []string{"Before", "+ After"}},
		{"asterisk", "Before\n* After", []string{"Before", "* After"}},
		{"placeholder", "Before\n_Wait._\nAfter", []string{"Before", "After"}},
		{"detail", "Before\n**Notes.** Unfinished", []string{"Before", "**Notes.** Unfinished"}},
		{"nested labels", "Before\nFinal vote: Result: Rejected.", []string{"Before", "Final vote: Result: Rejected."}},
		{"wrapped quote", "Before “Fine.\nEnd”", []string{"Before “Fine. End”"}},
		{"paren", "Before (note.\nwrapping) After", []string{"Before (note. wrapping) After"}},
		{"balanced stop", "Text (detail).\nAfter", []string{"Text (detail).", "After"}},
		{"consumed marker label", "Final vote:\n**Rejected.**\nOrdinary.", []string{"options vote **Rejected.**", "Ordinary."}},
		{"soft", "We did not\nreject this ADR", []string{"We did not reject this ADR"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			stream := voteStream{emit: func(u voteUnit) {
				text, labelled, list := strings.ReplaceAll(u.text, "\n", " "), u.labelled, u.complete
				if labelled {
					text = "vote " + text
				}
				if list {
					text = "options " + text
				}
				got = append(got, text)
			}}
			for line := range strings.SplitSeq(tc.input, "\n") {
				stream.line(line, 1, []byte(options))
			}
			stream.flush()
			if !slices.Equal(got, tc.want) {
				t.Fatalf("inference units %q, want %q", got, tc.want)
			}
		})
	}
}

func TestVoteStreamRows(t *testing.T) {
	type unit struct {
		line int
		text string
	}
	for _, tc := range []struct {
		name, input string
		want        []unit
	}{
		{"label boundary", "- **Decision:\n  Accepted.\n- Rejected.", []unit{{17, "- "}, {18, "Accepted."}, {19, "- Rejected."}}},
		{"wrapped explanation", "- **Blue bus.** Rejected — delays.\n  We prefer\n  rail over roads.\n- Rejected: a brass plate.", []unit{{17, "- **Blue bus.** Rejected — delays."}, {18, "We prefer\nrail over roads."}, {20, "- Rejected: a brass plate."}}},
		{"prose apostrophe", "Ship in the '90s style.\n1) Rejected.\n2) Don't wait.", []unit{{17, "Ship in the '90s style."}, {18, "1) Rejected."}, {19, "2) Don't wait."}}},
		{"prose code", "Run ``a `\n+ Rejected.\n* b``.", []unit{{17, "Run ``a `"}, {18, "+ Rejected."}, {19, "* b``."}}},
		{"unequal ticks", "- Example: ``a\n  - Rejected.\n  b`", []unit{{17, "- Example: ``a"}, {18, "- Rejected."}, {19, "b`"}}},
		{"tab peer", "\t- “a\n    - Rejected.\n     b”", []unit{{17, "- “a"}, {18, "- Rejected."}, {19, "b”"}}},
		{"tab child", "\t- “a\n     - Rejected.\n     b”", []unit{{17, "- “a\n- Rejected.\nb”"}}},
		{"mixed close", " \t- “a\n     - Rejected.\n    b”", []unit{{17, "- “a"}, {18, "- Rejected."}, {19, "b”"}}},
		{"mixed child", " \t- “a\n     - Rejected.\n\t b”", []unit{{17, "- “a\n- Rejected.\nb”"}}},
		{"empty item", "Before\n  12)\t\n  Rejected.", []unit{{17, "Before"}, {18, "12)"}, {19, "Rejected."}}},
		{"plain continuation", "- “a\n**Rejected.**\nb”", []unit{{17, "- “a\n**Rejected.**\nb”"}}},
		{"residue", "- “α\n  - Rejected.\n  β” Done.\n- Rejected.", []unit{{17, "- “α\n- Rejected.\nβ” Done."}, {20, "- Rejected."}}},
		{"step", "1. Assemble.\n   Verify.\n  - **Lenses — mounting.** Fit.", []unit{{17, "1. Assemble."}, {18, "Verify."}, {19, "- **Lenses — mounting.** Fit."}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []unit
			stream := voteStream{emit: func(u voteUnit) { got = append(got, unit{u.line, u.text}) }}
			for i, line := range strings.Split(tc.input, "\n") {
				stream.line(line, 17+i, nil)
			}
			stream.flush()
			if !slices.Equal(got, tc.want) {
				t.Fatalf("inference rows %+v want %+v", got, tc.want)
			}
		})
	}
}

func TestVoteStreamLong(t *testing.T) {
	const n = 2048
	const unmatched = "“‘"
	const body = "- Example: ``a `\n- Rejected.\nb``."
	count := 0
	stream := voteStream{emit: func(u voteUnit) {
		line, want := 18+3*(count-1), body
		if count == 0 {
			line, want = 17, strings.Repeat(unmatched, n)
		}
		if u.line != line || u.text != want {
			t.Fatalf("unit %d line %d length %d, want line %d length %d", count, u.line, len(u.text), line, len(want))
		}
		count++
	}}
	stream.line(strings.Repeat(unmatched, n), 17, nil)
	for i := range n {
		stream.line("- Example: ``a `", 18+3*i, nil)
		stream.line("  - Rejected.", 19+3*i, nil)
		stream.line("  b``.", 20+3*i, nil)
	}
	stream.flush()
	if count != n+1 {
		t.Fatalf("got %d units want %d", count, n+1)
	}
}
