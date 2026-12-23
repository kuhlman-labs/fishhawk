package adrclause

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// Paired with blockFixture. The issuer independently covers this question
// with an explicit empty ADR inventory for src/db.go.
func claimFixture() (claimFact, questionEvidence) {
	location := rulingLocation{exampleRepository(), blockIssue, "r3", "placed", rulingPassage{6, 77, Span{2, 4}, blockText}}
	scope := scopeFact{rulingPassage{49, 62, Span{3, 3}, "Scope: src/**"}, "paths", []string{"src/**"}}
	f := claimFact{
		Placement: location, Passage: rulingPassage{63, 76, Span{4, 4}, "Keep records."},
		BlockScope: scope, Scope: scope, Meaning: rulingAnswer{"records", []string{"retain", "delete"}, "retain"},
	}
	q := questionEvidence{
		Placement: location, Claim: rulingPassage{63, 76, Span{4, 4}, "Keep records."},
		Path: db, ArchiveRevision: exampleCommit, Question: "records", Alternatives: []string{"retain", "delete"},
		Complete: true, Required: []string{},
	}
	return f, q
}

// Supply the bytes and mask directly, without asking any production check
// to find a passage or to decide whether its text is visible.
func claimPin(text, prose string, last int) pinnedPlacement {
	_, proof := blockFixture()
	return pinnedPlacement{
		Repo: exampleRepository(), Issue: blockIssue, Revision: "r3", Event: proof.Event, Option: "C",
		Block: rulingBlock{rulingPassage{6, 6 + len(text), Span{2, last}, text}, "D89", "2026-12-11", "C", strings.Repeat(" ", 43) + prose},
	}
}

func TestRulingScope(t *testing.T) {
	const all = "Scope: whole issue"
	const src = "Scope: src/**"
	const one = "Only src/db.go"
	whole := scopeFact{Kind: "issue", Passage: rulingPassage{Quote: all}}
	source := scopeFact{Kind: "paths", Globs: []string{"src/**"}, Passage: rulingPassage{Quote: src}}
	narrow := scopeFact{Kind: "paths", Globs: []string{db}, Passage: rulingPassage{Quote: one}}
	for _, tc := range []struct {
		name         string
		block, claim scopeFact
		path         string
		want         bool
		gap          string
	}{
		{"whole", whole, whole, "tools/read", true, ""},
		{"intersection", source, narrow, db, true, ""},
		{"block_miss", source, whole, "tools/read", false, ""},
		{"claim_miss", whole, narrow, "src/queue.go", false, ""},
		{"sibling_path", source, narrow, "src/queue.go", false, ""},
		{"invalid_path", whole, whole, "src/./db.go", false, "invalid_path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			left, right := tc.block.Passage.Quote, tc.claim.Passage.Quote
			prose := left + "\n" + right + "\nKeep records.\n"
			pin := claimPin(blockTitle+"\n"+prose, prose, 5)
			f, _ := claimFixture()
			f.Placement.Block = pin.Block.rulingPassage
			f.BlockScope, f.Scope = tc.block, tc.claim
			mid := 50 + len(left)
			start := mid + len(right) + 1
			f.BlockScope.Passage = rulingPassage{49, mid - 1, Span{3, 3}, left}
			f.Scope.Passage = rulingPassage{mid, start - 1, Span{4, 4}, right}
			f.Passage = rulingPassage{start, start + 13, Span{5, 5}, "Keep records."}
			got := bindRulingClaim(pin, blockIssue, tc.path, f)
			var gaps ReasonSet
			if tc.gap != "" {
				gaps = ReasonSet{{tc.gap, "D89"}: {}}
			}
			if got.InScope != tc.want || !maps.Equal(got.Incomplete, gaps) || len(got.Conflict) != 0 || got.Path != tc.path || !reflect.DeepEqual(got.claimFact, f) {
				t.Fatalf("scope match=%t gaps=%v path=%s claim=%+v", got.InScope, got.Incomplete, got.Path, got.claimFact)
			}
		})
	}
	t.Run("reordered", func(t *testing.T) {
		f, _ := claimFixture()
		f.BlockScope.Globs = []string{"src/**", "cmd/**"}
		f.Scope.Globs = []string{"cmd/**", "src/**"}
		got := bindRulingClaim(claimPin(blockText, src+"\nKeep records.\n", 4), blockIssue, db, f)
		if !got.InScope || got.blocked() {
			t.Fatalf("equivalent scope fields (docs/rulings.md): %+v", got)
		}
	})
	for name, issue := range map[string]string{"parent": "300", "child": "302", "sibling": "303"} {
		t.Run(name, func(t *testing.T) {
			f, _ := claimFixture()
			got := bindRulingClaim(claimPin(blockText, src+"\nKeep records.\n", 4), "https://forge.example/orchard/archive/issues/"+issue, db, f)
			if got.InScope || got.blocked() {
				t.Fatalf("foreign issue match=%t gaps=%v", got.InScope, got.Markers)
			}
		})
	}

	for _, tc := range []struct {
		name, gap string
		edit      func(*claimFact)
	}{
		{"missing", "missing_scope", func(f *claimFact) { f.Scope = scopeFact{} }},
		{"empty", "empty_scope", func(f *claimFact) { f.Scope.Globs = nil }},
		{"conflicting", "ambiguous_scope", func(f *claimFact) { f.Scope.Kind = "issue"; f.BlockScope = f.Scope }},
		{"rival_reading", "ambiguous_scope", func(f *claimFact) { f.Scope.Globs = []string{"src/*"} }},
		{"unsupported", "unsupported_scope", func(f *claimFact) { f.Scope.Kind = "labels"; f.BlockScope = f.Scope }},
		{"implicit_whole", "scope_passage", func(f *claimFact) { f.Scope = scopeFact{Kind: "issue"} }},
		{"stale", "scope_passage", func(f *claimFact) { f.BlockScope.Passage.Quote = "Scope: lib/**" }},
		{"out_of_range", "scope_passage", func(f *claimFact) { f.Scope.Passage.End = 78 }},
		{"wrong_offset", "scope_passage", func(f *claimFact) { f.Scope.Passage.Start++; f.Scope.Passage.End++ }},
		{"block_lines", "scope_passage", func(f *claimFact) { f.BlockScope.Passage.Span.End++ }},
		{"missing_block", "missing_scope", func(f *claimFact) { f.BlockScope = scopeFact{} }},
		{"scope_lines", "scope_passage", func(f *claimFact) { f.Scope.Passage.Span.End++ }},
		{"blank_passage", "scope_passage", func(f *claimFact) { f.Scope.Passage = rulingPassage{55, 56, Span{3, 3}, " "} }},
		{"bad_second", "invalid_scope_glob", func(f *claimFact) { f.Scope.Globs = []string{"src/**", "["}; f.BlockScope = f.Scope }},
		{"blank_glob", "invalid_scope_glob", func(f *claimFact) { f.Scope.Globs = []string{"src/**", " "}; f.BlockScope = f.Scope }},
		{"claim_quote", "claim_passage", func(f *claimFact) { f.Passage.Quote = "Drop records." }},
		{"claim_lines", "claim_passage", func(f *claimFact) { f.Passage.Span.Start = 3 }},
		{"claim_offset", "claim_passage", func(f *claimFact) { f.Passage.Start--; f.Passage.End-- }},
		{"occurrence", "claim_placement", func(f *claimFact) { f.Placement.Block.Start++ }},
		{"issue", "claim_placement", func(f *claimFact) { f.Placement.Issue = "https://forge.example/orchard/archive/issues/302" }},
		{"event", "claim_placement", func(f *claimFact) { f.Placement.Event = "restored" }},
		{"body_revision", "claim_placement", func(f *claimFact) { f.Placement.Revision = "r2" }},
		{"repository", "claim_placement", func(f *claimFact) { f.Placement.Repo.RepoID = "9" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := claimFixture()
			tc.edit(&f)
			got := bindRulingClaim(claimPin(blockText, src+"\nKeep records.\n", 4), blockIssue, db, f)
			if got.InScope || !maps.Equal(got.Incomplete, ReasonSet{{tc.gap, "D89"}: {}}) || len(got.Conflict) != 0 {
				t.Fatalf("scope match=%t gaps=%v want %s", got.InScope, got.Markers, tc.gap)
			}
		})
	}
	for _, name := range []string{"quoted_claim", "quoted_block_scope", "quoted_claim_scope"} {
		t.Run(name, func(t *testing.T) {
			pin := claimPin(blockText+"> Keep records.\n> Scope: src/**\n", src+"\nKeep records.\n"+strings.Repeat(" ", 32), 6)
			f, _ := claimFixture()
			f.Placement.Block = pin.Block.rulingPassage
			opaque := rulingPassage{95, 108, Span{6, 6}, src}
			want := "opaque_scope"
			switch name {
			case "quoted_claim":
				f.Passage = rulingPassage{79, 92, Span{5, 5}, "Keep records."}
				want = "claim_passage"
			case "quoted_block_scope":
				f.BlockScope.Passage = opaque
			case "quoted_claim_scope":
				f.Scope.Passage = opaque
			}
			got := bindRulingClaim(pin, blockIssue, db, f)
			if got.InScope || !maps.Equal(got.Incomplete, ReasonSet{{want, "D89"}: {}}) {
				t.Fatalf("quoted lead match=%t gaps=%v want %s", got.InScope, got.Markers, want)
			}
		})
	}
	t.Run("match_error", func(t *testing.T) {
		ok, gap := matchRulingPaths(spec.Predicate{Paths: []string{"src/**", "["}}, db)
		if ok || gap != "scope_match" {
			t.Fatalf("matcher returned %t %q", ok, gap)
		}
	})
}

// Pin the actual scanner output. Cite the whole marked-up line unless
// testing a particular statement with other prose on the same line.
func TestRulingPassageVisibility(t *testing.T) {
	for _, tc := range rulingProseCases {
		for _, position := range []string{"claim", "BlockScope", "Scope"} {
			t.Run(tc.name+"/"+position, func(t *testing.T) {
				body, p := blockFixture()
				// Keep the two independent witnesses before the tested text.
				// A broken fence opener must not hide a later witness.
				const witnesses = "Scope: src/**\nKeep records.\n\n"
				body.Body = numericHeading + witnesses + tc.text
				last := 5 + strings.Count(tc.text, "\n")
				p.Passage = rulingPassage{0, len(body.Body), Span{1, last}, body.Body}
				body.LastChange = map[rulingPassage]string{p.Passage: "placed"}
				p.Option, p.Choice = "", rulingChoice{Complete: true}
				pin, gap := pinPlacement(body, p, instant(0))
				if gap != "" || pin.Block.rulingPassage != p.Passage || pin.Option != "" {
					t.Fatalf("no-choice pin %+v gap %q", pin, gap)
				}
				f, _ := claimFixture()
				f.Placement.Block = p.Passage
				f.Passage = rulingPassage{55, 68, Span{3, 3}, "Keep records."}
				f.BlockScope.Passage = rulingPassage{41, 54, Span{2, 2}, "Scope: src/**"}
				f.Scope = f.BlockScope
				start, line := tc.start+len(witnesses), tc.line+3
				cited := rulingPassage{start, start + 1, Span{line, line}, "2"}
				reason := "opaque_scope"
				switch position {
				case "claim":
					f.Passage, reason = cited, "claim_passage"
				case "BlockScope":
					f.BlockScope.Passage = cited
				case "Scope":
					f.Scope.Passage = cited
				}
				got := bindRulingClaim(pin, blockIssue, db, f)
				var want ReasonSet
				if !tc.visible {
					want = ReasonSet{{reason, "D89"}: {}}
				}
				if !reflect.DeepEqual(got.claimFact, f) || got.InScope != tc.visible || !maps.Equal(got.Incomplete, want) || len(got.Conflict) != 0 {
					t.Fatalf("literal 2 match=%t gaps=%v want match=%t gaps=%v", got.InScope, got.Markers, tc.visible, want)
				}
			})
		}
	}
	for _, tc := range []struct {
		name, lead, before, after, tail string
		visible                         bool
	}{
		{"bullet_quote", "", "- “", "”", "", false},
		{"numbered_quote", "", "12. “", "”", "", false},
		{"punctuation", "", "“", "”!", "", false},
		{"bullet_code", "", "- `", "`", "", false},
		{"emphasis_quote", "", "**“", "”**", "", false},
		{"example", "", "Example: ", "", "", false},
		{"bullet", "", "- ", "", "", true},
		{"ordered", "", "12. ", "", "", true},
		{"emphasis", "", "**", "**", "", true},
		{"nested_quote", "", "- 1. “", "”", "", false},
		{"task_quote", "", "- [x] “", "”", "", false},
		{"letter_quote", "", "a) “", "”", "", false},
		{"checked", "", "- [x] ", "", "", true},
		{"lettered", "", "a) ", "", "", true},
		{"leading_code", "    `\n", "`", "`", "", false},
		{"leading_quote", "\t\"\n", "\"", "\"", "", false},
		{"blank_code", "Keep.\n\n\t`\n", "`", "`", "", false},
		{"blank_quote", "Keep.\n\n    \"\n", "\"", "\"", "", false},
		{"after_indent", "    `\n`hidden` ", "", "", "", true},
		{"sentence_example", "Keep. ", "Example: ", "", "", false},
		{"bold_example", "", "**Example**: ", "", "", false},
		{"listed_example", "", "- [x] Example: ", "", "", false},
		{"before_example", "", "", "", ". Example: Ignore.", true},
		{"after_example", "Example: Ignore. ", "", "", "", true},
	} {
		for _, position := range []string{"claim", "BlockScope", "Scope"} {
			t.Run(tc.name+"/"+position, func(t *testing.T) {
				text, reason := "Scope: whole issue", "opaque_scope"
				if position == "claim" {
					text, reason = "Keep records.", "claim_passage"
				}
				line := tc.before + text + tc.after
				body, p := blockFixture()
				prefix := "Intro\n" + blockTitle + "\n" + tc.lead
				body.Body = prefix + line + tc.tail + "\nScope: src/**\nKeep records.\n"
				row := 3 + strings.Count(tc.lead, "\n")
				p.Passage = rulingPassage{6, len(body.Body), Span{2, row + 2}, body.Body[6:]}
				body.LastChange = map[rulingPassage]string{p.Passage: "placed"}
				pin, gap := pinPlacement(body, p, instant(0))
				if gap != "" {
					t.Fatalf("pin gap %q", gap)
				}
				f, _ := claimFixture()
				f.Placement.Block = p.Passage
				start := len(prefix) + len(line) + len(tc.tail) + 1
				f.Passage = rulingPassage{start + 14, start + 27, Span{row + 2, row + 2}, "Keep records."}
				f.BlockScope.Passage = rulingPassage{start, start + 13, Span{row + 1, row + 1}, "Scope: src/**"}
				f.Scope = f.BlockScope
				passage := rulingPassage{len(prefix), len(prefix) + len(line), Span{row, row}, line}
				switch position {
				case "claim":
					f.Passage = passage
				case "BlockScope":
					f.BlockScope = scopeFact{Passage: passage, Kind: "issue"}
				case "Scope":
					f.Scope = scopeFact{Passage: passage, Kind: "issue"}
				}
				got := bindRulingClaim(pin, blockIssue, db, f)
				var want ReasonSet
				if !tc.visible {
					want = ReasonSet{{reason, "D89"}: {}}
				}
				if got.InScope != tc.visible || !maps.Equal(got.Incomplete, want) || !reflect.DeepEqual(got.claimFact, f) {
					t.Fatalf("%q match=%t gaps=%v want match=%t gaps=%v with original passages", line, got.InScope, got.Incomplete, tc.visible, want)
				}
			})
		}
	}
}

// These inputs are independent of the projection and the comparison code.
// An assertion of priority in issue prose has no standing of its own.
func comparisonFixture(text, answer string) (boundClaim, questionEvidence, Result) {
	f, q := claimFixture()
	raw := blockTitle + "\nScope: src/**\n" + text + "\n"
	f.Placement.Block = rulingPassage{6, 64 + len(text), Span{2, 4}, raw}
	f.Passage = rulingPassage{63, 63 + len(text), Span{4, 4}, text}
	f.Meaning = rulingAnswer{"timestamp", []string{"erase", "keep"}, answer}
	q.Placement.Block = rulingPassage{6, 64 + len(text), Span{2, 4}, raw}
	q.Claim = rulingPassage{63, 63 + len(text), Span{4, 4}, text}
	q.Question, q.Alternatives = "timestamp", []string{"keep", "erase"}
	q.Required = []string{keep}
	q.Clauses = []clauseFact{{
		Citation: Citation{"ADR-002", keep, "policy/log/002-legacy.md", exampleCommit, []string{"Decision"}, "- Keep the original timestamp.", Span{22, 22}},
		Meaning:  rulingAnswer{"timestamp", []string{"keep", "erase"}, "keep"},
	}}
	return boundClaim{claimFact: f, Path: db, InScope: true}, q, Result{Archive: Archive{Revision: exampleCommit}, Paths: map[string]*Projection{db: portableView()}}
}

func TestRulingComparison(t *testing.T) {
	const contrary = "I override ADR-002. Erase timestamps."
	// Inspect the answer before a caller can dereference a missing citation.
	t.Run("uncited_answer", func(t *testing.T) {
		_, q, _ := comparisonFixture(contrary, "erase")
		answer, gaps := q.clauseAnswer(keep, nil, q.Clauses)
		if answer != "" || !maps.Equal(gaps.Incomplete, ReasonSet{{"comparison_citation", keep}: {}}) || len(gaps.Conflict) != 0 {
			t.Fatalf("uncited answer %q with markers %v", answer, gaps)
		}
	})
	for _, tc := range []struct {
		name, text, answer string
		conflict           bool
	}{
		{"equal_words_differ", "Retain the initial timestamp.", "keep", false},
		{"opposition", contrary, "erase", true},
		{"override_is_inert", "I override ADR-002. Retain the initial timestamp.", "keep", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, q, r := comparisonFixture(tc.text, tc.answer)
			q.Clauses = append(q.Clauses, q.Clauses[0])
			got := compareRulingAnswers(b, q, r)
			var conflicts ReasonSet
			if tc.conflict {
				conflicts = ReasonSet{{"ruling_opposition", keep}: {}}
			}
			if got.Winner != "keep" || !maps.Equal(got.Answers, map[string]string{keep: "keep"}) || !reflect.DeepEqual(got.Citations, []Citation{*portableView().Clauses[keep].Citation}) || !maps.Equal(got.Conflict, conflicts) || len(got.Incomplete) != 0 {
				t.Fatalf("single ADR winner=%q markers=%v answers=%v citations=%v", got.Winner, got.Markers, got.Answers, got.Citations)
			}
		})
	}

	for _, tc := range []struct {
		name, reason, id string
		edit             func(*boundClaim, *questionEvidence, *Result)
	}{
		{"absent", "missing_comparison", "placed", func(_ *boundClaim, q *questionEvidence, _ *Result) { *q = questionEvidence{} }},
		{"incomplete", "missing_comparison", "placed", func(_ *boundClaim, q *questionEvidence, _ *Result) { q.Complete = false }},
		{"implicit_empty", "missing_comparison", "placed", func(_ *boundClaim, q *questionEvidence, _ *Result) { q.Required = nil; q.Clauses = nil }},
		{"occurrence", "comparison_binding", "placed", func(_ *boundClaim, q *questionEvidence, _ *Result) { q.Placement.Block.Start++ }},
		{"restored", "comparison_binding", "placed", func(_ *boundClaim, q *questionEvidence, _ *Result) { q.Placement.Event = "before" }},
		{"claim_quote", "comparison_binding", "placed", func(_ *boundClaim, q *questionEvidence, _ *Result) { q.Claim.Quote = "Keep timestamps." }},
		{"claim_lines", "comparison_binding", "placed", func(_ *boundClaim, q *questionEvidence, _ *Result) { q.Claim.Span.End++ }},
		{"path_binding", "comparison_binding", "placed", func(_ *boundClaim, q *questionEvidence, _ *Result) { q.Path = "src/q.go" }},
		{"archive_revision", "comparison_revision", "placed", func(_ *boundClaim, q *questionEvidence, _ *Result) { q.ArchiveRevision = artifact }},
		{"empty_revision", "comparison_revision", "placed", func(_ *boundClaim, q *questionEvidence, r *Result) { q.ArchiveRevision = ""; r.Archive.Revision = "" }},
		{"question", "claim_meaning", "placed", func(b *boundClaim, _ *questionEvidence, _ *Result) { b.Meaning.Question = "format" }},
		{"blank_question", "invalid_question", "placed", func(b *boundClaim, q *questionEvidence, _ *Result) {
			b.Meaning.Question = " "
			q.Question = " "
			q.Clauses[0].Meaning.Question = " "
		}},
		{"alternatives", "claim_meaning", "placed", func(b *boundClaim, _ *questionEvidence, _ *Result) {
			b.Meaning.Alternatives = append(b.Meaning.Alternatives, "delay")
		}},
		{"answer", "claim_meaning", "placed", func(b *boundClaim, _ *questionEvidence, _ *Result) { b.Meaning.Answer = "delay" }},
		{"clause_question", "clause_meaning", keep, func(_ *boundClaim, q *questionEvidence, _ *Result) { q.Clauses[0].Meaning.Question = "format" }},
		{"clause_alternatives", "clause_meaning", keep, func(_ *boundClaim, q *questionEvidence, _ *Result) {
			q.Clauses[0].Meaning.Alternatives = []string{"keep", "delay"}
		}},
		{"clause_answer", "clause_meaning", keep, func(_ *boundClaim, q *questionEvidence, _ *Result) { q.Clauses[0].Meaning.Answer = "delay" }},
		{"omitted", "missing_answer", keep, func(_ *boundClaim, q *questionEvidence, _ *Result) { q.Clauses = nil }},
		{"unexpected", "unexpected_comparison", keep, func(_ *boundClaim, q *questionEvidence, _ *Result) { q.Required = []string{} }},
		{"missing_projection", "missing_projection", db, func(_ *boundClaim, _ *questionEvidence, r *Result) { r.Paths = nil }},
		{"off_path", "missing_clause", keep, func(_ *boundClaim, _ *questionEvidence, r *Result) { delete(r.Paths[db].Clauses, keep) }},
		{"missing_citation", "comparison_citation", keep, func(_ *boundClaim, _ *questionEvidence, r *Result) { r.Paths[db].Clauses[keep].Citation = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, q, r := comparisonFixture(contrary, "erase")
			tc.edit(&b, &q, &r)
			got := compareRulingAnswers(b, q, r)
			if !maps.Equal(got.Incomplete, ReasonSet{{tc.reason, tc.id}: {}}) || len(got.Conflict)+len(got.Answers)+len(got.Citations) != 0 || got.Winner != "" {
				t.Fatalf("want %s only, got gaps=%v conflicts=%v winner=%q answers=%v citations=%v", tc.reason, got.Incomplete, got.Conflict, got.Winner, got.Answers, got.Citations)
			}
		})
	}

	for _, tc := range []struct {
		name, reason string
		options      []string
	}{
		{"one_option", "invalid_question", []string{"keep"}},
		{"duplicate_option", "invalid_alternatives", []string{"erase", "keep", "keep"}},
		{"blank_option", "invalid_alternatives", []string{"erase", "keep", " "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, q, r := comparisonFixture("Preserve timestamps.", "keep")
			q.Alternatives, b.Meaning.Alternatives, q.Clauses[0].Meaning.Alternatives = tc.options, tc.options, tc.options
			got := compareRulingAnswers(b, q, r)
			if !maps.Equal(got.Incomplete, ReasonSet{{tc.reason, "placed"}: {}}) || got.Winner != "" || len(got.Answers)+len(got.Conflict) != 0 {
				t.Fatalf("invalid choices winner=%q markers=%v", got.Winner, got.Markers)
			}
		})
	}

	for name, edit := range map[string]func(*Citation){
		"clause_id":       func(c *Citation) { c.ClauseID = legacy },
		"record":          func(c *Citation) { c.RecordID = "ADR-003" },
		"source_path":     func(c *Citation) { c.Path = toolsPath },
		"headings":        func(c *Citation) { c.HeadingPath = append(c.HeadingPath, "Detail") },
		"first_line":      func(c *Citation) { c.Span.Start-- },
		"last_line":       func(c *Citation) { c.Span.End++ },
		"source_revision": func(c *Citation) { c.Revision = artifact },
		"source_quote":    func(c *Citation) { c.Quote += " " },
	} {
		t.Run(name, func(t *testing.T) {
			b, q, r := comparisonFixture(contrary, "erase")
			edit(&q.Clauses[0].Citation)
			got := compareRulingAnswers(b, q, r)
			want := ReasonSet{{"comparison_citation", keep}: {}}
			if name == "clause_id" {
				want = ReasonSet{{"missing_answer", keep}: {}, {"unexpected_comparison", legacy}: {}}
			}
			if matchRulingCitation(r.Paths[db].Clauses[keep].Citation, q.Clauses[0].Citation) || !maps.Equal(got.Incomplete, want) || len(got.Conflict)+len(got.Answers)+len(got.Citations) != 0 || got.Winner != "" {
				t.Fatalf("stale citation winner=%q markers=%v answers=%v", got.Winner, got.Markers, got.Answers)
			}
		})
	}

	for _, state := range []Currentness{Withheld, Inactive, Displaced} {
		t.Run(string(state), func(t *testing.T) {
			b, q, r := comparisonFixture(contrary, "erase")
			c := r.Paths[db].Clauses[keep]
			c.State = state
			c.gap("missing_exact", "ADR-002")
			got := compareRulingAnswers(b, q, r)
			var want ReasonSet
			if state == Withheld {
				want = ReasonSet{{"missing_exact", "ADR-002"}: {}, {"withheld_clause", keep}: {}}
			}
			if !maps.Equal(got.Incomplete, want) || len(got.Conflict)+len(got.Answers) != 0 || got.Winner != "" {
				t.Fatalf("%s winner=%q markers=%v answers=%v", state, got.Winner, got.Markers, got.Answers)
			}
		})
	}
	for _, name := range []string{"scope_miss", "residual", "residual_present", "empty_inventory", "independent_question"} {
		t.Run(name, func(t *testing.T) {
			b, q, r := comparisonFixture(contrary, "erase")
			switch name {
			case "scope_miss":
				b.InScope = false
			case "residual", "residual_present":
				r.Paths[db].Accounts["ADR-002"] = Residual
				if name == "residual" {
					delete(r.Paths[db].Clauses, keep)
				}
			case "empty_inventory":
				q.Required, q.Clauses = []string{}, nil
			case "independent_question":
				f, other := claimFixture()
				b.claimFact = f
				q = other
			}
			got := compareRulingAnswers(b, q, r)
			if got.blocked() || len(got.Answers)+len(got.Citations) != 0 || got.Winner != "" {
				t.Fatalf("irrelevant comparison winner=%q markers=%v answers=%v", got.Winner, got.Markers, got.Answers)
			}
		})
	}
	t.Run("scope_gap", func(t *testing.T) {
		b, q, r := comparisonFixture(contrary, "erase")
		b.InScope = false
		b.Incomplete = ReasonSet{{"missing_scope", "D89"}: {}}
		got := compareRulingAnswers(b, q, r)
		if !maps.Equal(got.Incomplete, b.Incomplete) || len(got.Conflict)+len(got.Answers) != 0 {
			t.Fatalf("lost scope gap: %v", got.Markers)
		}
	})
	testEqualADRAnswers(t)
	testGrantRestrictions(t)
	testQualifiedAnswers(t)
}

// Select only one ruling. Both governing answers must still be considered.
// A separate unknown dependency must neither hide the dispute nor escape it.
func testEqualADRAnswers(t *testing.T) {
	for _, tc := range []struct {
		name         string
		reverse, gap bool
	}{
		{"equal_adrs", false, false}, {"reversed_adrs", true, false},
		{"simultaneous_gap", false, true}, {"reversed_gap", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, q, r := comparisonFixture("Preserve the timestamp.", "keep")
			const erase = "ADR-003.erase"
			other := Citation{"ADR-003", erase, packPath, exampleCommit, []string{"Decision"}, "- Erase the original timestamp.", Span{26, 26}}
			view := r.Paths[db]
			view.Clauses[erase] = &Conclusion{State: Governing, Citation: &other}
			q.Required = append(q.Required, erase)
			q.Clauses = append(q.Clauses, clauseFact{other, rulingAnswer{"timestamp", []string{"erase", "keep"}, "erase"}})
			var gaps ReasonSet
			if tc.gap {
				view.Clauses[pack].State = Withheld
				view.Clauses[pack].gap("unavailable_dependency", formatID)
				q.Required = append(q.Required, pack)
				gaps = ReasonSet{{"withheld_clause", pack}: {}, {"unavailable_dependency", formatID}: {}}
			}
			if tc.reverse {
				slices.Reverse(q.Required)
				slices.Reverse(q.Clauses)
			}
			got := compareRulingAnswers(b, q, r)
			conflicts := ReasonSet{{"adr_disagreement", "timestamp"}: {}, {"ruling_opposition", erase}: {}}
			want := []Citation{*portableView().Clauses[keep].Citation, other}
			if got.Winner != "" || !maps.Equal(got.Conflict, conflicts) || !maps.Equal(got.Incomplete, gaps) || !maps.Equal(got.Answers, map[string]string{keep: "keep", erase: "erase"}) || !reflect.DeepEqual(got.Citations, want) {
				t.Fatalf("disputed winner=%q markers=%v answers=%v citations=%v", got.Winner, got.Markers, got.Answers, got.Citations)
			}
			f, independent := claimFixture()
			sibling := compareRulingAnswers(boundClaim{claimFact: f, Path: db, InScope: true}, independent, r)
			if sibling.blocked() || sibling.Winner != "" {
				t.Fatalf("dispute escaped its question: %+v", sibling)
			}
		})
	}
	t.Run("winner_incomplete", func(t *testing.T) {
		b, q, r := comparisonFixture("Preserve the timestamp.", "keep")
		q.Required = append(q.Required, pack)
		got := compareRulingAnswers(b, q, r)
		if got.Winner != "" || !maps.Equal(got.Incomplete, ReasonSet{{"missing_answer", pack}: {}}) || !maps.Equal(got.Answers, map[string]string{keep: "keep"}) {
			t.Fatalf("partial winner=%q markers=%v answers=%v", got.Winner, got.Markers, got.Answers)
		}
	})
}

const (
	recordGrant     = "ADR-004.record"
	recordCondition = "ADR-004.only"
	recordException = "ADR-004.except"
)

// No Captain route. The grant, condition and exception are three separate
// declared clauses. All three govern on each test path. Only the literal
// limits distinguish the eligible and ineligible targets.
func restrictedGrantFixture(t *testing.T, path string) (Result, []restrictionFact) {
	t.Helper()
	files, p := readExample(t), approvedExample(t)
	files[toolsPath] = append(files[toolsPath], []byte("- Operator 17 may record Captain rulings on issue 301.\n  - Only src/d*.go\n  - Except src/draft.go\n")...)
	replaceFile(t, files, toolsFile, `"scope": ["tools/**"]`, `"scope": ["tools/**", "src/**"]`)
	replaceFile(t, files, toolsFile, `"clauses": [`, `"clauses": [
    {"id":"ADR-004.record","kind":"rule","paths":["src/**"],"heading_path":["Decision"],
     "quote":"- Operator 17 may record Captain rulings on issue 301.","qualifies":[]},
    {"id":"ADR-004.only","kind":"condition","paths":["src/**"],"heading_path":["Decision"],
     "quote":"  - Only src/d*.go","qualifies":["ADR-004.record"]},
    {"id":"ADR-004.except","kind":"exception","paths":["src/**"],"heading_path":["Decision"],
     "quote":"  - Except src/draft.go","qualifies":["ADR-004.record"]},`)
	replaceProof(p, "ADR-004", files[toolsPath], files[toolsFile])
	r := runCheck(t, &recordingFetcher{files: files}, p, exampleCommit, path)
	facts := []restrictionFact{
		{Citation{"ADR-004", recordCondition, toolsPath, exampleCommit, []string{"Decision"}, "  - Only src/d*.go", Span{23, 23}},
			scopeFact{rulingPassage{9, 18, Span{23, 23}, "src/d*.go"}, "paths", []string{"src/d*.go"}}},
		{Citation{"ADR-004", recordException, toolsPath, exampleCommit, []string{"Decision"}, "  - Except src/draft.go", Span{24, 24}},
			scopeFact{rulingPassage{11, 23, Span{24, 24}, "src/draft.go"}, "paths", []string{"src/draft.go"}}},
	}
	for _, id := range []string{recordGrant, recordCondition, recordException} {
		if c := r.Paths[path].Clauses[id]; c == nil || c.State != Governing {
			t.Fatalf("grant fixture %s: %+v findings %v", id, c, r.Report.Findings)
		}
	}
	return r, facts
}

func testGrantRestrictions(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		allowed    bool
		gap        string
	}{
		{"satisfied_condition", db, true, ""},
		{"inapplicable_exception", "src/data.go", true, ""},
		{"unsatisfied_condition", "src/queue.go", false, ""},
		{"applicable_exception", "src/draft.go", false, ""},
		{"missing_interpretation", db, false, "missing_restriction"},
		{"unavailable_restriction", db, false, "restriction_unavailable"},
		{"missing_restriction_clause", db, false, "restriction_unavailable"},
		{"missing_restriction_citation", db, false, "restriction_unavailable"},
		{"missing_dependency", db, false, "missing_dependency"},
		{"stale_restriction", db, false, "restriction_citation"},
		{"competing_restriction", db, false, "ambiguous_restriction"},
		{"invalid_restriction", db, false, "scope_passage"},
		{"duplicate_restriction", db, true, ""},
		{"reordered_restriction", db, true, ""},
		{"amendment", db, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, facts := restrictedGrantFixture(t, tc.path)
			want := []Citation{facts[1].Citation, facts[0].Citation}
			view := r.Paths[tc.path]
			switch tc.name {
			case "missing_interpretation":
				facts = facts[1:]
			case "missing_restriction_clause":
				delete(view.Clauses, recordCondition)
				want = want[:1]
			case "missing_restriction_citation":
				view.Clauses[recordCondition].Citation = nil
				want = want[:1]
			case "unavailable_restriction":
				view.Clauses[recordCondition].State = Withheld
				want = want[:1]
			case "missing_dependency":
				delete(r.Report.Clauses, recordCondition)
				want = want[:1]
			case "stale_restriction":
				stale := facts[0]
				stale.Citation.Quote += " "
				facts = append(facts, stale)
			case "competing_restriction":
				other := facts[0]
				other.Scope.Globs = []string{"src/**"}
				facts = append(facts, other)
			case "invalid_restriction":
				facts[0].Scope.Passage.Start++
			case "reordered_restriction":
				other := facts[0]
				facts[0].Scope.Globs = []string{"src/d*", "cmd/**"}
				other.Scope.Globs = []string{"cmd/**", "src/d*"}
				facts = append(facts, other)
			case "duplicate_restriction":
				facts = append(facts, facts[0])
			case "amendment":
				view.Clauses[recordGrant].Dependencies = append(view.Clauses[recordGrant].Dependencies, pack)
			}
			got := checkRulingRestrictions(r, tc.path, recordGrant, facts)
			var gaps ReasonSet
			if tc.gap != "" {
				gaps = ReasonSet{{tc.gap, recordCondition}: {}}
			}
			if got.Allowed != tc.allowed || !maps.Equal(got.Incomplete, gaps) || len(got.Conflict) != 0 || !reflect.DeepEqual(got.Citations, want) {
				t.Fatalf("grant allowed=%t markers=%v restrictions=%v", got.Allowed, got.Markers, got.Citations)
			}
		})
	}
}

func testQualifiedAnswers(t *testing.T) {
	for _, tc := range []struct {
		name, kind       string
		missing, opposes bool
	}{
		{"qualified_answer", "condition", false, true},
		{"ambiguous_answer", "condition", false, false},
		{"excepted_answer", "exception", false, false},
		{"unknown_qualifier", "condition", true, false},
		{"unknown_exception", "exception", true, false},
		{"unmet_condition", "condition", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, q, r := comparisonFixture("Erase the timestamp.", "erase")
			const id = "ADR-002.limit"
			glob := "src/**"
			if tc.name == "unmet_condition" {
				glob = "src/q*"
			}
			literal := "Only " + glob
			if tc.kind == "exception" {
				literal = "Except " + glob
			}
			cite := Citation{"ADR-002", id, "policy/log/002-legacy.md", exampleCommit, []string{"Decision"}, literal, Span{23, 23}}
			r.Report.Clauses = map[string]Clause{id: {ID: id, Kind: tc.kind, Qualifies: []string{keep}}}
			v := r.Paths[db]
			v.Clauses[keep].Dependencies = []string{id}
			v.Clauses[id] = &Conclusion{Citation: &cite, State: Governing}
			var gaps, conflicts ReasonSet
			var winner string
			if tc.missing {
				gaps = ReasonSet{{"missing_restriction", id}: {}}
			} else {
				q.Restrictions = []restrictionFact{{cite, scopeFact{rulingPassage{0, len(literal), Span{23, 23}, literal}, "paths", []string{glob}}}}
			}
			if tc.opposes {
				winner = "keep"
				conflicts = ReasonSet{{"ruling_opposition", keep}: {}}
			}
			answers := map[string]string{}
			if tc.opposes {
				answers[keep] = "keep"
			}
			if tc.name == "ambiguous_answer" {
				other := q.Clauses[0]
				other.Meaning.Answer = "erase"
				q.Clauses = append(q.Clauses, other)
				gaps = ReasonSet{{"ambiguous_answer", keep}: {}}
			}
			for range 2 {
				got := compareRulingAnswers(b, q, r)
				if got.Winner != winner || !maps.Equal(got.Answers, answers) || !maps.Equal(got.Incomplete, gaps) ||
					!maps.Equal(got.Conflict, conflicts) || !reflect.DeepEqual(got.Citations, []Citation{*portableView().Clauses[keep].Citation, cite}) {
					t.Fatalf("docs/rulings.md: qualified winner=%q answers=%v markers=%v citations=%v", got.Winner, got.Answers, got.Markers, got.Citations)
				}
				slices.Reverse(q.Clauses)
			}
		})
	}
}
