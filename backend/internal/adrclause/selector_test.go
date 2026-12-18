package adrclause

import (
	"bytes"
	"fmt"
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
			r := recordAt(t, loadFiles(t, files), "ADR-001")
			sel := r.Selectors["ADR-001.store"]
			if sel.Count != tc.count || sel.Valid != (tc.count == 1) || r.Valid != (tc.count == 1) || !r.Selectors["ADR-001.format"].Valid {
				t.Fatalf("store count %d valid %v record %v sibling %v", sel.Count, sel.Valid, r.Valid, r.Selectors["ADR-001.format"].Valid)
			}
			if tc.count == 1 {
				c := sel.Citation
				if c == nil || c.Path != path || c.ClauseID != "ADR-001.store" || c.RecordID != "ADR-001" || c.Revision != exampleCommit || !slices.Equal(c.HeadingPath, r.Declaration.Clauses[0].HeadingPath) || c.Quote != quote || c.Span != (Span{tc.start, tc.end}) {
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
		c := recordAt(t, loadExample(t), "ADR-003").Selectors["ADR-003.pack"].Citation
		if c == nil || c.Path != packPath || c.Revision != exampleCommit || c.Span != (Span{24, 24}) || c.Quote != "- **Storage.** Pack records together using the encoding from ADR-001." {
			t.Fatalf("bold citation %+v", c)
		}
	})
}
