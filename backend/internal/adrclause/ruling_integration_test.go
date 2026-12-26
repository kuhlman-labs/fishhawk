package adrclause

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
)

const (
	partitionIssue = "https://forge.example/orchard/archive/issues/302"
	partitionBody  = "## Constraints (Captain D89 C, 2026-12-11)\nScope: src/**\nPartition by repository.\n"
	sessionBody    = "## Constraints (Captain D117 B, 2026-12-12)\nScope: src/**\nUse the sitting Captain session.\n"
	noChoiceBody   = "## Constraints (Captain D88, 2026-12-11)\nScope: src/**\nKeep records.\n"
	unrelatedBody  = "## Constraints (Captain D106 B, 2026-12-11)\nScope: src/**\nKeep records.\n"
	rulingGuides   = "adrclause/README.md, adrclause/docs/rulings.md and docs/spec/adr-clauses-v1.md"
)

func checkIssue(t *testing.T, files map[string][]byte, p *exampleProvider, q Query) Result {
	t.Helper()
	p.changeOnRepeat = true
	f := &recordingFetcher{files: files}
	r := Check(t.Context(), repodoc.Resolver{Fetcher: f}, q, p)
	if p.requests != 1 || p.requested != exampleRepository() || !p.when.Equal(instant(60)) {
		t.Fatalf("snapshot calls=%d repository=%v instant=%v (see %s)", p.requests, p.requested, p.when, rulingGuides)
	}
	return r
}

// Supply a complete three-line body and a separate, contemporaneous edit.
// The Captain interval from authorFixture ends before the session edit.
func issueBlock(body, issue, revision, event, decision, option string, meaning rulingAnswer) rulingInventory {
	v := rulingFixture().Inventory
	b, p := &v.Bodies[0], &v.Placements[0]
	b.Issue, b.Revision, b.Body = issue, revision, body
	block := rulingPassage{0, len(body), Span{1, 3}, body}
	b.LastChange = map[rulingPassage]string{block: event}
	p.Issue, p.Revision, p.Passage, p.Decision, p.Option = issue, revision, block, decision, option
	p.Event.ID, p.Event.Revision, p.Edits = event, revision, nil
	if option == "" {
		p.Choice.Options = nil
	}
	loc := rulingLocation{exampleRepository(), issue, revision, event, block}
	v.Captains[0].Placement = loc
	lines := strings.Split(body, "\n")
	start := len(lines[0]) + 1
	scope := scopeFact{rulingPassage{start, start + 13, Span{2, 2}, "Scope: src/**"}, "paths", []string{"src/**"}}
	claim := rulingPassage{start + 14, len(body) - 1, Span{3, 3}, lines[2]}
	v.Claims[0] = claimFact{loc, claim, scope, scope, meaning}
	q := &v.Questions[0]
	q.Placement, q.Claim, q.Question, q.Alternatives = loc, claim, meaning.Question, slices.Clone(meaning.Alternatives)
	return v
}

func issueExamples(t *testing.T, basis Accounting) (map[string][]byte, *exampleProvider, string) {
	t.Helper()
	files, p, g := grantFixture(t)
	if basis == Residual {
		replaceFile(t, files, toolsFile, `"scope": ["tools/**", "src/**"]`, `"scope": ["tools/**"]`)
		// Approve just the narrowed declaration, without a competing replacement.
		p = approvedExample(t)
		replaceProof(p, "ADR-004", files[toolsPath], files[toolsFile])
	}
	digest := p.Acts[len(p.Acts)-1].Replacement
	if basis == Unmapped {
		delete(files, toolsFile)
	}
	p.Issues[blockIssue] = issueEvidence{exampleRepository(), true}
	p.Issues[partitionIssue] = issueEvidence{exampleRepository(), true}
	v := issueBlock(partitionBody, partitionIssue, "partition-v3", "partition", "D89", "C",
		rulingAnswer{"partition", []string{"repository", "workspace"}, "repository"})
	s := issueBlock(sessionBody, blockIssue, "session-v1", "session", "D117", "B",
		rulingAnswer{"session", []string{"sitting", "previous"}, "sitting"})
	s.Placements[0].Date = "2026-12-12"
	s.Placements[0].Event.At = time.Date(2026, 12, 12, 11, 0, 0, 0, time.UTC)
	g.Placement = s.Claims[0].Placement
	v.Grants = []grantHistory{g}
	v.Bodies = append(v.Bodies, s.Bodies...)
	v.Placements = append(v.Placements, s.Placements...)
	v.Claims = append(v.Claims, s.Claims...)
	v.Questions = append(v.Questions, s.Questions...)
	p.Rulings = v
	return files, p, digest
}

func wantIssueRow(t *testing.T, r Result, cite RulingCitation, scope, claim rulingPassage, question, answer string) {
	t.Helper()
	limit := scopeFact{scope, "paths", []string{"src/**"}}
	want := Ruling{Issue: cite.Issue, Decision: cite.Decision, Path: db, Citation: &cite, Claims: []RulingClaim{{
		Passage: claim, BlockScope: limit, Scope: limit, Question: question, Answer: answer, InScope: true, Effective: true,
	}}}
	if !reflect.DeepEqual(r.Rulings, []Ruling{want}) {
		t.Fatalf("want exact %s citation %+v and claim %+v, got %+v (see %s)", cite.Basis, cite, want.Claims, r.Rulings, rulingGuides)
	}
}

func wantSessionRow(t *testing.T, r Result) {
	t.Helper()
	proof := grantWant()
	cite := RulingCitation{rulingPassage: rulingPassage{0, 91, Span{1, 3}, sessionBody},
		Issue: blockIssue, Revision: "session-v1", Event: "session", Decision: "D117", Date: "2026-12-12", Option: "B",
		Actor: forgeUser{"github", "forge.example", 17, true}, At: time.Date(2026, 12, 12, 11, 0, 0, 0, time.UTC),
		Basis: "operator", Grant: proof.Grant, Restrictions: proof.Restrictions}
	wantIssueRow(t, r, cite, rulingPassage{44, 57, Span{2, 2}, "Scope: src/**"},
		rulingPassage{58, 90, Span{3, 3}, "Use the sitting Captain session."}, "session", "sitting")
}

func TestCheckRulings(t *testing.T) {
	for _, tc := range []struct {
		name  string
		basis Accounting
	}{{"express_grant", Positive}, {"narrow_declaration", Residual}, {"absent_sidecar", Unmapped}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("historical_captain", func(t *testing.T) {
				files, p, _ := issueExamples(t, tc.basis)
				q := rulingQuery()
				q.Rulings.Issue = partitionIssue
				r := checkIssue(t, files, p, q)
				cite := captainCitation()
				cite.Issue, cite.Revision, cite.Event = partitionIssue, "partition-v3", "partition"
				cite.rulingPassage = rulingPassage{0, 82, Span{1, 3}, partitionBody}
				wantIssueRow(t, r, cite, rulingPassage{43, 56, Span{2, 2}, "Scope: src/**"},
					rulingPassage{57, 81, Span{3, 3}, "Partition by repository."}, "partition", "repository")
			})
			if tc.basis != Unmapped {
				t.Run("tools_rule", func(t *testing.T) {
					files, p, _ := issueExamples(t, tc.basis)
					q := rulingQuery()
					q.Paths, q.Rulings.Decisions = []string{"tools/report"}, []string{"D117"}
					r := checkIssue(t, files, p, q)
					lead := Ruling{Path: "tools/report", Issue: blockIssue, Decision: "D117", VerifyPlacement: true,
						Markers: Markers{Incomplete: ReasonSet{{"missing_captain", "session"}: {}, {"missing_grant_clause", recordGrant}: {}}}}
					if !reflect.DeepEqual(r.Rulings, []Ruling{lead}) {
						t.Fatalf("off-path grant must leave only verification: %+v", r.Rulings)
					}
					if c := r.Paths["tools/report"].Clauses["ADR-004.inspect"]; c == nil || c.State != Governing || c.Citation == nil || c.Citation.Quote != "- Open archives read-only." {
						t.Fatalf("lost tools rule: %+v", c)
					}
				})
			}
			t.Run("operator", func(t *testing.T) {
				files, p, digest := issueExamples(t, tc.basis)
				q := rulingQuery()
				q.Rulings.Decisions = []string{"D117"}
				r := checkIssue(t, files, p, q)
				view := r.Paths[db]
				if view.Accounts["ADR-004"] != tc.basis || view.Complete != (tc.basis != Unmapped) {
					t.Fatalf("ADR-004 coverage=%v gaps=%v", view.Accounts, view.Markers)
				}
				live := map[string]UseClass{digest: Exact}
				var missing []Reason
				if tc.basis == Unmapped {
					live = nil
					missing = []Reason{missingExact(), {"unknown_declaration", digest}}
				}
				checkProof(t, r.Authority["ADR-004"], tc.basis != Unmapped, live, missing...)
				// D117 is authorized on src/db.go only with the broad declaration.
				gaps := ReasonSet{{"missing_captain", "session"}: {}}
				switch tc.basis {
				case Positive:
					wantSessionRow(t, r)
					return
				case Residual:
					gaps[Reason{"grant_path", recordGrant}] = struct{}{}
				case Unmapped:
					gaps[Reason{"grant_approval", recordGrant}] = struct{}{}
					for _, reason := range missing {
						gaps[reason] = struct{}{}
					}
				}
				lead := Ruling{Path: db, Issue: blockIssue, Decision: "D117", VerifyPlacement: true, Markers: Markers{Incomplete: gaps}}
				if len(r.Rulings) != 1 || !reflect.DeepEqual(r.Rulings[0], lead) {
					t.Fatalf("expected only verification for %v, got %+v", gaps, r.Rulings)
				}
			})
		})
	}
	t.Run("unverified_actor", func(t *testing.T) {
		files, p, _ := issueExamples(t, Positive)
		q := rulingQuery()
		q.Rulings.Decisions = []string{"D117"}
		p.Rulings.Placements[1].Event.Actor.Verified = false
		r := checkIssue(t, files, p, q)
		lead := Ruling{Path: db, Issue: blockIssue, Decision: "D117", VerifyPlacement: true,
			Markers: Markers{Incomplete: ReasonSet{{"actor_verification", "session"}: {}}}}
		if !reflect.DeepEqual(r.Rulings, []Ruling{lead}) {
			t.Fatalf("unverified actor used the express grant: %+v", r.Rulings)
		}
	})
	t.Run("no_choice", func(t *testing.T) {
		q, p := rulingQuery(), rulingExample(t)
		q.Rulings.Decisions = []string{"D88"}
		p.Rulings = issueBlock(noChoiceBody, blockIssue, "r3", "placed", "D88", "", rulingAnswer{"records", []string{"retain", "delete"}, "retain"})
		r := checkIssue(t, readExample(t), p, q)
		cite := captainCitation()
		cite.Decision, cite.Option = "D88", ""
		cite.rulingPassage = rulingPassage{0, 69, Span{1, 3}, noChoiceBody}
		wantIssueRow(t, r, cite, rulingPassage{41, 54, Span{2, 2}, "Scope: src/**"},
			rulingPassage{55, 68, Span{3, 3}, "Keep records."}, "records", "retain")
	})
}

func TestCheckRulingLeads(t *testing.T) {
	// Plans and memory have no input channel. Withhold only the current
	// body, leaving complete comments and even the historical proof intact.
	for _, name := range []string{"discussion_6207", "forged_comment", "declaration_comment", "plan", "memory"} {
		t.Run(name, func(t *testing.T) {
			p, q := rulingExample(t), rulingQuery()
			switch name {
			case "discussion_6207", "forged_comment":
				body := "Discussion of D89 C, D117 B and D106 B. See the phase plan."
				if name == "forged_comment" {
					body = blockText
				}
				c := comment{Issue: blockIssue, ID: "discussion", Body: body, Author: forgeUser{"github", "forge.example", 91, true}, At: instant(5)}
				p.Acts = append(p.Acts, act{Current: c, Attested: c})
			case "declaration_comment":
				// The exact ADR-004 approval is on this issue.
				q.Rulings.Issue = toolsIssue
				p.Rulings = captainOnIssue(toolsIssue)
			}
			p.Rulings.Bodies = nil
			r := checkIssue(t, readExample(t), p, q)
			checkProof(t, r.Authority["ADR-004"], true, exactTools())
			want := Ruling{Path: db, Issue: q.Rulings.Issue, Decision: "D89", VerifyPlacement: true,
				Markers: Markers{Incomplete: ReasonSet{{"missing_body", q.Rulings.Issue}: {}}}}
			if !r.Complete || !reflect.DeepEqual(r.Rulings, []Ruling{want}) {
				t.Fatalf("lead supplied authority or disturbed coverage: %+v %v", r.Rulings, r.Markers)
			}
		})
	}
	t.Run("unrelated_D106", func(t *testing.T) {
		p, q := rulingExample(t), rulingQuery()
		p.Rulings = issueBlock(unrelatedBody, blockIssue, "r3", "placed", "D106", "B", rulingAnswer{"records", []string{"retain", "delete"}, "retain"})
		q.Rulings.Decisions = []string{"D89", "D106"}
		r := checkIssue(t, readExample(t), p, q)
		lead := Ruling{Issue: blockIssue, Path: db, Decision: "D89", VerifyPlacement: true,
			Markers: Markers{Incomplete: ReasonSet{{"missing_ruling", "D89"}: {}}}}
		if len(r.Rulings) != 2 || !reflect.DeepEqual(r.Rulings[1], lead) || r.Rulings[0].Decision != "D106" || r.Rulings[0].Citation == nil ||
			r.Rulings[0].Citation.Option != "B" || r.Rulings[0].VerifyPlacement || r.Rulings[0].blocked() ||
			len(r.Rulings[0].Claims) != 1 || !r.Rulings[0].Claims[0].Effective {
			t.Fatalf("want verified D106 B and only a lead for D89: %+v", r.Rulings)
		}
	})
	for _, tc := range []struct {
		name string
		edit func(*rulingInventory)
		gaps []Reason
	}{
		{"stale_quotation", func(v *rulingInventory) {
			v.Placements[0].Passage.Quote = strings.Replace(blockText, "Keep", "Drop", 1)
		}, []Reason{{"placement_quote", "D89"}}},
		{"quoted_heading", func(v *rulingInventory) {
			v.Bodies[0].Body = "Intro\n> " + blockText
		}, []Reason{{"missing_ruling", "D89"}}},
		{"fenced_heading", func(v *rulingInventory) {
			v.Bodies[0].Body = "```md\n" + blockText + "```\n"
		}, []Reason{{"missing_ruling", "D89"}}},
		{"cross_issue_replay", func(v *rulingInventory) {
			v.Placements[0].Issue = partitionIssue
		}, []Reason{{"placement_issue", "D89"}}},
		{"unauthorized_edit", func(v *rulingInventory) {
			v.Placements[0].Event.Actor.ID = 71
		}, []Reason{{"not_incumbent", "placed"}, {"missing_grant", "placed"}}},
		{"same_offset_restore", func(v *rulingInventory) {
			v.Bodies[0].LastChange[v.Placements[0].Passage] = "restored"
		}, []Reason{{"placement_event", "D89"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := rulingExample(t)
			p.Issues[partitionIssue] = issueEvidence{exampleRepository(), true}
			tc.edit(&p.Rulings)
			r := checkIssue(t, readExample(t), p, rulingQuery())
			wantRulingLead(t, r.Rulings, tc.gaps...)
		})
	}
	for _, tc := range []struct {
		name, path string
		applies    bool
	}{
		{"fresh_placement", db, true}, {"scope_miss", "tools/report", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, q := rulingExample(t), rulingQuery()
			q.Paths = []string{tc.path}
			v := &p.Rulings
			v.Bodies[0].LastChange[v.Placements[0].Passage] = "restored"
			v.Placements[0].Event.ID = "restored"
			v.Captains[0].Placement.Event = "restored"
			v.Claims[0].Placement.Event, v.Questions[0].Placement.Event = "restored", "restored"
			r := checkIssue(t, readExample(t), p, q)
			cite := captainCitation()
			cite.Event = "restored"
			if len(r.Rulings) != 1 || !reflect.DeepEqual(r.Rulings[0].Citation, &cite) || r.Rulings[0].VerifyPlacement ||
				r.Rulings[0].blocked() || len(r.Rulings[0].Claims) != 1 || r.Rulings[0].Claims[0].InScope != tc.applies ||
				r.Rulings[0].Claims[0].Effective != tc.applies {
				t.Fatalf("fresh event, want applicable=%t without a gap: %+v", tc.applies, r.Rulings)
			}
		})
	}
}

// Add the second answer under Decision, before the nested Amendment.
// No projection or citation from Check goes into the comparison evidence.
func competingTimestamp(t *testing.T, files map[string][]byte, p *exampleProvider) {
	t.Helper()
	replaceFile(t, files, packPath, "### Amendment", "- Erase the original timestamp.\n\n### Amendment")
	replaceFile(t, files, packSidecar, `"clauses": [`, `"clauses": [
    {"id":"ADR-003.erase","kind":"rule","paths":["src/**"],"heading_path":["Decision"],
     "quote":"- Erase the original timestamp.","qualifies":[]},`)
	replaceProof(p, "ADR-003", files[packPath], files[packSidecar])
	for i := range p.Rulings.Questions {
		q := &p.Rulings.Questions[i]
		if q.Question == "timestamp" {
			q.Required = append(q.Required, eraseID)
			q.Clauses = append(q.Clauses, clauseFact{
				Citation{"ADR-003", eraseID, packPath, exampleCommit, []string{"Decision"}, "- Erase the original timestamp.", Span{22, 22}},
				rulingAnswer{"timestamp", []string{"erase", "keep"}, "erase"},
			})
		}
	}
}

func TestCheckRulingPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name              string
		disputed, reverse bool
	}{
		{"one_adr", false, false}, {"one_adr_reversed", false, true},
		{"equal_adrs", true, false}, {"equal_adrs_reversed", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, selection := range []string{"both", "D89", "D90"} {
				t.Run(selection, func(t *testing.T) {
					files, p, q := readExample(t), rulingExample(t), rulingQuery()
					in, _ := mixedRulingFixture()
					p.Rulings = in.Inventory
					if tc.disputed {
						competingTimestamp(t, files, p)
					}
					v := &p.Rulings
					q.Paths = []string{db, queuePath}
					q.Rulings.Decisions = []string{selection}
					if selection == "both" {
						q.Rulings.Decisions = []string{"D89", "D90"}
					}
					if tc.reverse {
						for _, ev := range v.Questions {
							slices.Reverse(ev.Required)
							slices.Reverse(ev.Clauses)
						}
						reverseRulings(v)
						reverseIndex(t, files)
						slices.Reverse(p.Acts)
						slices.Reverse(q.Paths)
						slices.Reverse(q.Rulings.Decisions)
					}
					for _, ev := range v.Questions {
						ev.Path = queuePath
						v.Questions = append(v.Questions, ev)
					}
					r := checkIssue(t, files, p, q)
					decisions := slices.Sorted(slices.Values(q.Rulings.Decisions))
					if !r.Complete || len(r.Rulings) != 2*len(decisions) {
						t.Fatalf("coverage=%v findings=%v rows=%+v", r.Markers, r.Report.Findings, r.Rulings)
					}
					for i, row := range r.Rulings {
						path := []string{db, queuePath}[i/len(decisions)]
						wantMixedRow(t, row, path, decisions[i%len(decisions)], tc.disputed)
						for _, cite := range row.Claims[0].ADRs {
							if c := r.Paths[path].Clauses[cite.ClauseID]; c == nil || c.State != Governing || !reflect.DeepEqual(c.Citation, &cite) {
								t.Fatalf("expected governing source %+v, got %+v", cite, c)
							}
						}
					}
				})
			}
		})
	}
}

func wantMixedRow(t *testing.T, row Ruling, path, decision string, disputed bool) {
	t.Helper()
	a, b := peerCitations()
	source, peer, count, color := a, b, 4, 2
	answer, rival := "erase", keep
	if decision == "D90" {
		source, peer, count, color = b, a, 2, 1
		answer, rival = "keep", eraseID
	}
	if row.Path != path || row.Issue != blockIssue || row.Decision != decision || row.VerifyPlacement ||
		!reflect.DeepEqual(row.Citation, &source) || len(row.Claims) != count {
		t.Fatalf("expected %s on %s with %d claims and citation %+v, got %+v", decision, path, count, source, row)
	}
	adrs := []Citation{{"ADR-002", keep, "policy/log/002-legacy.md", exampleCommit, []string{"Decision"}, "- Keep the original timestamp.", Span{22, 22}}}
	conflicts := ReasonSet{}
	if disputed {
		adrs = append(adrs, Citation{"ADR-003", eraseID, packPath, exampleCommit, []string{"Decision"}, "- Erase the original timestamp.", Span{22, 22}})
		conflicts[Reason{"adr_disagreement", "timestamp"}] = struct{}{}
	}
	if disputed || decision == "D89" {
		conflicts[Reason{"ruling_opposition", rival}] = struct{}{}
	}
	stamp := row.Claims[0]
	if stamp.Question != "timestamp" || stamp.Answer != answer || !stamp.InScope || stamp.Effective != (decision == "D90" && !disputed) ||
		!maps.Equal(stamp.Conflict, conflicts) || len(stamp.Incomplete)+len(stamp.Peers) != 0 || !reflect.DeepEqual(stamp.ADRs, adrs) {
		t.Fatalf("%s timestamp: want conflicts=%v ADRs=%v, got %+v (see %s)", decision, conflicts, adrs, stamp, rulingGuides)
	}
	c := row.Claims[color]
	opposition := Reason{"peer_opposition", peer.Event}
	if c.Question != "color" || c.Effective || !c.InScope || !maps.Equal(c.Conflict, ReasonSet{opposition: {}}) ||
		len(c.Incomplete)+len(c.ADRs) != 0 || !reflect.DeepEqual(c.Peers, []RulingCitation{peer}) {
		t.Fatalf("lost opposition from %s on %s: %+v", peer.Event, decision, c)
	}
	conflicts[opposition] = struct{}{}
	var gaps ReasonSet
	if decision == "D89" {
		gaps = ReasonSet{{"missing_comparison", "first"}: {}}
		records, logs := row.Claims[1], row.Claims[3]
		if records.Answer != "retain" || !records.Effective || records.blocked() || len(records.Peers) != 0 ||
			logs.Question != "logs" || logs.Effective || !maps.Equal(logs.Incomplete, gaps) || len(logs.Conflict) != 0 {
			t.Fatalf("lead or missing comparison crossed claims: records=%+v logs=%+v", records, logs)
		}
	}
	if !maps.Equal(row.Conflict, conflicts) || !maps.Equal(row.Incomplete, gaps) {
		t.Fatalf("expected simultaneous local causes %v %v, got %v", conflicts, gaps, row.Markers)
	}
}

func TestCheckRulingIsolation(t *testing.T) {
	for _, name := range []string{"complete", "missing_declaration"} {
		t.Run(name, func(t *testing.T) {
			run := func(request *RulingRequest) Result {
				files, p, q := readExample(t), combinedProvider(t, "pass_fail", "original"), rulingQuery()
				if name == "missing_declaration" {
					delete(files, toolsFile)
				}
				in, _ := mixedRulingFixture()
				duplicate := in.Inventory.Placements[0]
				duplicate.Verified, duplicate.Event.Actor.ID = false, 91
				in.Inventory.Placements = append(in.Inventory.Placements, duplicate)
				p.Rulings, q.Rulings = in.Inventory, request
				return checkIssue(t, files, p, q)
			}
			got := run(&RulingRequest{Issue: blockIssue, Decisions: []string{"D89", "D91"}})
			plain := run(nil)
			rows := got.Rulings
			got.Rulings = nil
			lead := Ruling{Issue: blockIssue, Path: db, Decision: "D91", VerifyPlacement: true,
				Markers: Markers{Incomplete: ReasonSet{{"missing_captain", "lead"}: {}, {"missing_grant", "lead"}: {}}}}
			if !reflect.DeepEqual(got, plain) || len(rows) != 2 || !reflect.DeepEqual(rows[1], lead) {
				t.Fatalf("expected unchanged rules and D91 verification: rules=%v plain=%v rows=%+v (see %s)", got.Markers, plain.Markers, rows, rulingGuides)
			}
			wantMixedRow(t, rows[0], db, "D89", false)
			want := portableView()
			deps := want.Clauses[store].Deviations
			deps[0].Status, deps[0].Resolution = Resolved, Markers{}
			deps[1].Status, deps[1].Resolution = Unresolved, Markers{}
			if name == "missing_declaration" {
				want.Complete = false
				want.Accounts["ADR-004"] = Unmapped
				want.Incomplete = ReasonSet{missingExact(): {}, {"unknown_declaration", toolsDigest}: {},
					{"declaration_absent", toolsFile}: {}, {"unmapped", "ADR-004"}: {}}
			}
			if got.Complete != want.Complete || !reflect.DeepEqual(got.Markers, want.Markers) || !reflect.DeepEqual(got.Paths[db], want) {
				t.Fatalf("rule coverage, qualifiers or departures changed: %+v store=%+v (see %s)", got.Paths[db], got.Paths[db].Clauses[store], rulingGuides)
			}
		})
	}
}

// A visible, independently supported claim would take effect if the
// scanner accepted the attested option inside an example or code.
func numericIssue(text string, offset, line, witness int) rulingInventory {
	body := "## Constraints (Captain D89, 2026-12-11)\n" + text
	v := rulingFixture().Inventory
	b, p := &v.Bodies[0], &v.Placements[0]
	block := rulingPassage{0, len(body), Span{1, 1 + strings.Count(body, "\n")}, body}
	b.Body, b.LastChange = body, map[rulingPassage]string{block: "placed"}
	p.Passage, p.Option = block, ""
	p.Choice = rulingChoice{true, []string{"1", "2"}, []rulingPassage{{offset, offset + 1, Span{line, line}, "2"}}}
	claim := rulingPassage{witness, witness + 5, Span{2, 2}, "Keep."}
	f, q := &v.Claims[0], &v.Questions[0]
	v.Captains[0].Placement.Block, f.Placement.Block, q.Placement.Block = block, block, block
	f.Passage, q.Claim = claim, claim
	f.BlockScope = scopeFact{Passage: claim, Kind: "issue"}
	f.Scope = f.BlockScope
	return v
}

func testCheckHistories(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit placementEdit
		gap  string
	}{
		{"history_suffix", placementEdit{"r2", "r3", false}, "placement_changed"},
		{"history_middle", placementEdit{"r2", "r2b", false}, "placement_changed"},
		{"history_spanning", placementEdit{"r2", "r3", false}, "placement_changed"},
		{"history_predecessor", placementEdit{"outside", "r3", true}, "history_mismatch"},
		{"history_disjoint", placementEdit{"x", "y", false}, ""},
		{"history_affirmative", placementEdit{"r2b", "r3", true}, ""},
		{"history_origin", placementEdit{"outside", "r1", false}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := rulingQuery()
			favorable := func() *exampleProvider {
				p := rulingExample(t)
				if tc.name != "history_suffix" {
					p.Rulings.Placements[0].Edits = longerHistory()
				}
				return p
			}
			base := checkRulingPair(t, q, favorable)
			wantCaptainResult(t, base.Rulings)
			for _, complete := range []bool{false, true} {
				for _, reverse := range []bool{false, true} {
					r := checkRulingPair(t, q, func() *exampleProvider {
						p := favorable()
						v := &p.Rulings
						v.Placements = append(v.Placements, historyTwin(v.Placements[0], complete, tc.edit))
						if reverse {
							slices.Reverse(v.Placements)
						}
						return p
					})
					if tc.gap == "" {
						wantCaptainResult(t, r.Rulings)
					} else {
						wantRulingLead(t, r.Rulings, Reason{tc.gap, "D89"})
					}
				}
			}
		})
	}
	t.Run("history_independent", func(t *testing.T) {
		for _, tc := range independentDisputes {
			for _, complete := range []bool{false, true} {
				for _, reverse := range []bool{false, true} {
					for _, selectBoth := range []bool{false, true} {
						q := rulingQuery()
						q.Rulings.Decisions = []string{"D90"}
						if selectBoth {
							q.Rulings.Decisions = append(q.Rulings.Decisions, "D89")
						}
						r := checkRulingPair(t, q, func() *exampleProvider {
							p := rulingExample(t)
							in, _ := mixedRulingFixture()
							p.Rulings = in.Inventory
							v := &p.Rulings
							v.Placements[0].Edits = longerHistory()
							v.Placements = append(v.Placements, historyTwin(v.Placements[0], complete, tc.edit))
							if reverse {
								reverseRulings(v)
							}
							return p
						})
						rows := r.Rulings
						if len(rows) != len(q.Rulings.Decisions) {
							t.Fatalf("missing decisions: %+v", rows)
						}
						if selectBoth {
							wantRulingLead(t, rows[:1], Reason{tc.gap, "D89"})
							rows = rows[1:]
						}
						wantIndependentHistory(t, rows)
					}
				}
			}
		}
	})
	t.Run("history_operator", testOperatorHistory)
}

func testOperatorHistory(t *testing.T) {
	q := rulingQuery()
	q.Rulings.Decisions = []string{"D117"}
	run := func(query Query, edit *placementEdit, complete, reverse bool) Result {
		files, p, _ := issueExamples(t, Positive)
		v := &p.Rulings
		v.Captains = nil
		s := &v.Placements[1]
		s.Event.Revision = "r1"
		s.Edits = []placementEdit{{"r1", "r2", true}, {"r2", "r2b", true}, {"r2b", "session-v1", true}}
		if edit != nil {
			v.Placements = append(v.Placements, historyTwin(*s, complete, *edit))
		}
		if reverse {
			slices.Reverse(v.Placements)
		}
		return checkIssue(t, files, p, query)
	}
	wantSessionRow(t, run(q, nil, true, false))
	for _, tc := range independentDisputes {
		edit := tc.edit
		edit.To = "session-v1"
		for _, complete := range []bool{false, true} {
			for _, reverse := range []bool{false, true} {
				r := run(q, &edit, complete, reverse)
				want := Ruling{Path: db, Issue: blockIssue, Decision: "D117", VerifyPlacement: true, Markers: Markers{Incomplete: ReasonSet{{tc.gap, "D117"}: {}}}}
				if !reflect.DeepEqual(r.Rulings, []Ruling{want}) {
					t.Fatalf("want only %s for D117, got %+v", tc.gap, r.Rulings)
				}
				r.Rulings = nil
				plain := q
				plain.Rulings = nil
				if !reflect.DeepEqual(r, run(plain, &edit, complete, reverse)) {
					t.Fatal("operator dispute affected ordinary results")
				}
			}
		}
	}
}

// Keep witness offsets independent of the selection and its line. The
// final fence or comment delimiter can be on a later line.
var checkVisibility = []struct {
	name, hidden, live                        string
	token, line, liveToken, liveLine, witness int
}{
	{"dedent_indent", "- Keep.\n~~~\nx\n~~~\n    Choose: 2.", "- Keep.\n~~~\nx\n~~~\n   Choose: 2.", 71, 6, 70, 6, 43},
	{"dedent_close", "- Keep.\n~~~\n    ~~~\nChoose: 2.\n~~~", "- Keep.\n~~~\n    ~~~\nChoose: 2.\n~~~\nChoose: 2.", 69, 5, 84, 7, 43},
	{"item_blank", "- Keep.\n\n    <!--\n  Choose: 2. -->", "- Keep.\n\n    <!--\n  Choose: 2. --> Choose: 2.", 69, 5, 84, 5, 43},
	{"item_break", "- Keep.\n  ***\n    <!--\n  Choose: 2. -->", "- Keep.\n  ***\n    <!--\n  Choose: 2. --> Choose: 2.", 74, 5, 89, 5, 43},
	{"rejected_ticks", "Keep.\n```x` <!--\nChoose: 2. -->", "Keep.\n```x` <!--\nChoose: 2. --> Choose: 2.", 66, 4, 81, 4, 41},
	{"paired_ticks", "Keep.\n```x``` <!--\nChoose: 2.\n-->", "Keep.\n```x``` <!--\nChoose: 2.\n-->\nChoose: 2.", 68, 4, 83, 6, 41},
	{"comment_hidden_blank_next", "Keep. ` <!-- x\n\n-->\n`2`", "Keep. ` <!-- x\n\n-->\n`2`\nChoose: 2.", 62, 5, 73, 6, 41},
	{"comment_hidden_blank_same", "Keep. ` <!-- x\n\n--> ` Choose: 2. `", "Keep. ` <!-- x\n\n--> ` Choose: 2. `\nChoose: 2.", 71, 4, 84, 5, 41},
	{"example_comment_inside", "Keep.\nExam<!-- x -->ple: Choose: 2.", "Keep.\nExam<!-- x -->ple: Choose: 2.\nChoose: 2.", 74, 3, 85, 4, 41},
	{"example_comment_colon", "Keep.\nExample<!-- x -->: Choose: 2.", "Keep.\nExample<!-- x -->: Choose: 2.\nChoose: 2.", 74, 3, 85, 4, 41},
}

func TestCheckRulingDisputes(t *testing.T) {
	testCheckHistories(t)
	for _, tc := range checkVisibility {
		t.Run(tc.name, func(t *testing.T) {
			r := checkRulingPair(t, rulingQuery(), func() *exampleProvider {
				p := rulingExample(t)
				p.Rulings = numericIssue(tc.hidden, tc.token, tc.line, tc.witness)
				return p
			})
			wantRulingLead(t, r.Rulings, Reason{"selection_not_literal", "D89"})
		})
	}
	for _, tc := range []struct {
		name, text   string
		offset, line int
	}{
		{"abbreviation", "Keep.\nExample: Choose option No. 2.", 74, 3},
		{"wrap", "Keep.\nExample: pick\noption 2.", 68, 4},
		{"break", "Keep. `\n***\n`2`", 54, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := rulingQuery()
			r := checkRulingPair(t, q, func() *exampleProvider {
				p := rulingExample(t)
				p.Rulings = numericIssue(tc.text, tc.offset, tc.line, 41)
				return p
			})
			wantRulingLead(t, r.Rulings, Reason{"selection_not_literal", "D89"})
		})
	}
	t.Run("choice", func(t *testing.T) {
		r := checkRulingPair(t, rulingQuery(), func() *exampleProvider {
			p := rulingExample(t)
			_, twin := blockFixture()
			twin.Choice.Options = nil
			p.Rulings.Placements = append(p.Rulings.Placements, twin)
			return p
		})
		wantRulingLead(t, r.Rulings, Reason{"choice_mismatch", "D89"}, Reason{"unexpected_selection", "D89"})
	})
	t.Run("scope", func(t *testing.T) {
		q := rulingQuery()
		q.Paths = []string{db, "tools/report"}
		r := checkRulingPair(t, q, func() *exampleProvider {
			p := rulingExample(t)
			in, _ := mixedRulingFixture()
			v := &in.Inventory
			f := &v.Claims[1]
			f.BlockScope = scopeFact{Passage: f.Passage, Kind: "issue"}
			f.Scope.Globs = []string{"tools/**"}
			ev := v.Questions[1]
			ev.Path = "tools/report"
			v.Questions = append(v.Questions, ev)
			p.Rulings = *v
			return p
		})
		if len(r.Rulings) != 2 {
			t.Fatalf("lost paths: %+v", r.Rulings)
		}
		for _, row := range r.Rulings {
			if row.Citation == nil || len(row.Claims) != 4 {
				t.Fatalf("lost provenance: %+v", row)
			}
			for _, c := range row.Claims {
				if c.InScope || c.Effective || len(c.Conflict) != 0 || !maps.Equal(c.Incomplete, ReasonSet{{"ambiguous_scope", "D89"}: {}}) {
					t.Fatalf("%s disputed scope applied: %+v", row.Path, c)
				}
			}
		}
	})
	t.Run("question", func(t *testing.T) {
		run := func(request *RulingRequest, reverse bool) Result {
			files, p, q := readExample(t), combinedProvider(t, "pass_fail", "original"), rulingQuery()
			in, _ := mixedRulingFixture()
			p.Rulings = in.Inventory
			competingTimestamp(t, files, p)
			erase := timestampCitations()[1]
			erase.Span = Span{22, 22}
			p.Rulings.Questions[3].Required = []string{keep}
			p.Rulings.Questions[3].Clauses = p.Rulings.Questions[3].Clauses[:1]
			splitTimestamp(&p.Rulings, erase)
			if reverse {
				reverseRulings(&p.Rulings)
			}
			q.Rulings = request
			return checkIssue(t, files, p, q)
		}
		for _, reverse := range []bool{false, true} {
			plain := run(nil, reverse)
			for _, ids := range [][]string{{"D89"}, {"D90"}, {"D89", "D90"}, {"D90", "D89"}} {
				r := run(&RulingRequest{Issue: blockIssue, Decisions: ids}, reverse)
				rows := r.Rulings
				r.Rulings = nil
				if !reflect.DeepEqual(r, plain) || len(rows) != len(ids) {
					t.Fatalf("changed rule or deviation view for %v", ids)
				}
				for _, row := range rows {
					id := map[string]string{"D89": eraseID, "D90": keep}[row.Decision]
					if !slices.Contains(ids, row.Decision) || len(row.Claims) == 0 {
						t.Fatalf("missing selected claim for %v: %+v", ids, row)
					}
					c := row.Claims[0]
					if row.Citation == nil || c.Effective || !c.InScope || len(c.Conflict)+len(c.Peers) != 0 || !maps.Equal(c.Incomplete, ReasonSet{{"ambiguous_question", "timestamp"}: {}}) || len(c.ADRs) != 1 || c.ADRs[0].ClauseID != id || len(row.Conflict) != 1 {
						t.Fatalf("%s incomparable timestamps: %+v", row.Decision, c)
					}
				}
			}
		}
	})
}

// Keep the same event and visible claim used for hidden selections.
// Only the independently attested selection moves into real prose.
func TestCheckRulingVisibleChoice(t *testing.T) {
	for _, tc := range checkVisibility {
		t.Run(tc.name, func(t *testing.T) {
			r := checkRulingPair(t, rulingQuery(), func() *exampleProvider {
				p := rulingExample(t)
				p.Rulings = numericIssue(tc.live, tc.liveToken, tc.liveLine, tc.witness)
				return p
			})
			cite := captainCitation()
			cite.Option = "2"
			body := numericHeading + tc.live
			cite.rulingPassage = rulingPassage{0, len(body), Span{1, tc.liveLine}, body}
			claim := rulingPassage{tc.witness, tc.witness + 5, Span{2, 2}, "Keep."}
			scope := scopeFact{Passage: claim, Kind: "issue"}
			want := Ruling{Path: db, Issue: blockIssue, Decision: "D89", Citation: &cite, Claims: []RulingClaim{{Passage: claim, BlockScope: scope, Scope: scope, Question: "records", Answer: "retain", InScope: true, Effective: true}}}
			if !reflect.DeepEqual(r.Rulings, []Ruling{want}) {
				t.Fatalf("lost visible choice or Keep. witness: %+v (see %s)", r.Rulings, rulingGuides)
			}
		})
	}
	const text = "Keep.\nExample: pick\noption 2. Choose: 2."
	r := checkRulingPair(t, rulingQuery(), func() *exampleProvider {
		p := rulingExample(t)
		p.Rulings = numericIssue(text, 79, 4, 41)
		return p
	})
	cite := captainCitation()
	cite.Option = "2"
	cite.rulingPassage = rulingPassage{0, 81, Span{1, 4}, "## Constraints (Captain D89, 2026-12-11)\n" + text}
	if len(r.Rulings) != 1 || !reflect.DeepEqual(r.Rulings[0].Citation, &cite) || r.Rulings[0].blocked() ||
		len(r.Rulings[0].Claims) != 1 || !r.Rulings[0].Claims[0].Effective {
		t.Fatalf("visible option after wrapped example lost: %+v (see %s)", r.Rulings, rulingGuides)
	}
}
