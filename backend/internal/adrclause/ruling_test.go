package adrclause

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// Independently stated current bytes, edit, historical role and meaning.
// Later snapshot tests can move just Inventory behind the sealed boundary.
func rulingFixture() rulingInput {
	body, p := blockFixture()
	_, h := authorFixture()
	f, q := claimFixture()
	return rulingInput{
		Issue: blockIssue, Repo: exampleRepository(), At: instant(60),
		Inventory: rulingInventory{
			Bodies: []bodyObservation{body}, Placements: []placementProof{p}, Captains: []captainHistory{h},
			Claims: []claimFact{f}, Questions: []questionEvidence{q},
		},
	}
}

func rulingView(paths ...string) Result {
	r := Result{Archive: Archive{Revision: exampleCommit}, Paths: map[string]*Projection{}, Complete: true}
	for _, path := range paths {
		r.Paths[path] = portableView()
	}
	return r
}

func captainCitation() RulingCitation {
	return RulingCitation{
		rulingPassage: rulingPassage{6, 77, Span{2, 4}, blockText},
		Issue:         blockIssue, Revision: "r3", Event: "placed", Decision: "D89", Date: "2026-12-11", Option: "C",
		Actor: forgeUser{"github", "forge.example", 17, true}, At: time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC), Basis: "captain",
	}
}

func wantCaptainRow(t *testing.T, in rulingInput) {
	t.Helper()
	wantCaptainResult(t, projectRulings(in, []string{"D89"}, rulingView(db)))
}

func wantCaptainResult(t *testing.T, rows []Ruling) {
	t.Helper()
	scope := scopeFact{rulingPassage{49, 62, Span{3, 3}, "Scope: src/**"}, "paths", []string{"src/**"}}
	cite := captainCitation()
	want := Ruling{Path: db, Issue: blockIssue, Decision: "D89", Citation: &cite,
		Claims: []RulingClaim{{Passage: rulingPassage{63, 76, Span{4, 4}, "Keep records."}, BlockScope: scope, Scope: scope,
			Question: "records", Answer: "retain", InScope: true, Effective: true}}}
	if !reflect.DeepEqual(rows, []Ruling{want}) {
		t.Fatalf("expected one exact effective Captain ruling, got %+v", rows)
	}
}

func wantRulingLead(t *testing.T, rows []Ruling, gaps ...Reason) {
	t.Helper()
	want := ReasonSet{}
	for _, gap := range gaps {
		want[gap] = struct{}{}
	}
	if len(rows) != 1 || rows[0].Issue != blockIssue || rows[0].Decision != "D89" || rows[0].Path != db ||
		rows[0].Citation != nil || len(rows[0].Claims) != 0 || !rows[0].VerifyPlacement ||
		!maps.Equal(rows[0].Incomplete, want) || len(rows[0].Conflict) != 0 {
		t.Fatalf("want verification only for %v, got %+v", want, rows)
	}
}

func TestRulingInventory(t *testing.T) {
	t.Run("missing_body", func(t *testing.T) {
		// Even complete approval comments cannot supply a body. Retain
		// every other fact needed to credit the Captain on this issue.
		p := approvedExample(t)
		p.Issues[blockIssue] = issueEvidence{exampleRepository(), true}
		p.Acts = append(p.Acts, exampleAct("approve", blockIssue, toolsDigest, "", 3))
		r := runCheck(t, &recordingFetcher{files: readExample(t)}, p, exampleCommit, db)
		in := rulingFixture()
		in.Inventory.Bodies = nil
		wantRulingLead(t, projectRulings(in, []string{"D89"}, r), Reason{"missing_body", blockIssue})
	})
	for _, tc := range []struct {
		name string
		edit func(*rulingInput)
		gap  Reason
	}{
		{"partial", func(in *rulingInput) { in.Inventory.Bodies[0].Complete = false }, Reason{"incomplete_body", blockIssue}},
		{"unverified_body", func(in *rulingInput) { in.Inventory.Bodies[0].Verified = false }, Reason{"unverified_body", blockIssue}},
		{"other_issue", func(in *rulingInput) { in.Issue = toolsIssue }, Reason{"missing_body", toolsIssue}},
		{"other_repo", func(in *rulingInput) { in.Repo.RepoID = "99" }, Reason{"missing_body", blockIssue}},
		{"no_block", func(in *rulingInput) { in.Inventory.Bodies[0].Body = "Captain D89." }, Reason{"missing_ruling", "D89"}},
		{"unrelated_proof", func(in *rulingInput) { in.Inventory.Placements[0].Passage.Start++ }, Reason{"missing_placement", "D89"}},
		{"missing_proof", func(in *rulingInput) { in.Inventory.Placements = nil }, Reason{"missing_placement", "D89"}},
		{"stale", func(in *rulingInput) { in.Inventory.Placements[0].Event.ID = "old" }, Reason{"placement_event", "D89"}},
		{"unverified_proof", func(in *rulingInput) { in.Inventory.Placements[0].Verified = false }, Reason{"unverified_placement", "D89"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := rulingFixture()
			tc.edit(&in)
			rows := projectRulings(in, []string{"D89"}, rulingView(db))
			if len(rows) != 1 || rows[0].Issue != in.Issue || rows[0].Citation != nil || !rows[0].VerifyPlacement || len(rows[0].Claims) != 0 ||
				!maps.Equal(rows[0].Incomplete, ReasonSet{tc.gap: {}}) {
				t.Fatalf("want only %v and verification, got %+v", tc.gap, rows)
			}
		})
	}
	t.Run("failed_envelope", func(t *testing.T) {
		in := rulingFixture()
		in.Gaps = []string{"wrong_snapshot", "dependent_snapshot"}
		wantRulingLead(t, projectRulings(in, []string{"D89"}, rulingView(db)), Reason{"wrong_snapshot", blockIssue}, Reason{"dependent_snapshot", blockIssue})
	})
	t.Run("author", func(t *testing.T) {
		in := rulingFixture()
		in.Inventory.Captains = nil
		wantRulingLead(t, projectRulings(in, []string{"D89"}, rulingView(db)), Reason{"missing_captain", "placed"}, Reason{"missing_grant", "placed"})
	})
	t.Run("operator", func(t *testing.T) {
		_, grant, r := grantView(t, db)
		in := rulingFixture()
		in.Inventory.Captains = nil
		in.Inventory.Grants = []grantHistory{grant}
		got := projectRulings(in, []string{"D89"}, r)
		want, proof := captainCitation(), grantWant()
		want.Basis, want.Grant, want.Restrictions = proof.Basis, proof.Grant, proof.Restrictions
		if len(got) != 1 || !reflect.DeepEqual(got[0].Citation, &want) || len(got[0].Claims) != 1 || !got[0].Claims[0].Effective {
			t.Fatalf("lost operator proof or restrictions: %+v", got)
		}
	})
	testRulingRivals(t)
	testLocalClaims(t)
	t.Run("failed_envelope_rival", func(t *testing.T) {
		in := rulingFixture()
		in.Gaps = []string{"wrong_snapshot"}
		rival, _ := blockFixture()
		rival.Revision = "other"
		in.Inventory.Bodies = append(in.Inventory.Bodies, rival)
		wantRulingLead(t, projectRulings(in, []string{"D89"}, rulingView(db)), Reason{"wrong_snapshot", blockIssue})
	})
}

func testRulingRivals(t *testing.T) {
	for _, tc := range []struct {
		name, code, cause string
		edit              func(*bodyObservation, *placementProof)
	}{
		{"partial_rival", "incomplete_body", blockIssue, func(b *bodyObservation, _ *placementProof) { b.Complete = false }},
		{"revision", "body_mismatch", blockIssue, func(b *bodyObservation, _ *placementProof) { b.Revision = "r4" }},
		{"bytes", "body_mismatch", blockIssue, func(b *bodyObservation, _ *placementProof) { b.Body += "extra" }},
		{"event", "event_mismatch", "D89", func(b *bodyObservation, p *placementProof) { b.LastChange[p.Passage] = "restored" }},
		{"actor", "attribution_mismatch", "D89", func(_ *bodyObservation, p *placementProof) { p.Event.Actor.ID = 71 }},
		{"time", "attribution_mismatch", "D89", func(_ *bodyObservation, p *placementProof) { p.Event.At = p.Event.At.Add(time.Minute) }},
		{"duplicate", "", "", func(_ *bodyObservation, p *placementProof) {
			p.Event.At = p.Event.At.In(time.FixedZone("west", -18000))
		}},
		{"lead_body", "", "", func(b *bodyObservation, _ *placementProof) { b.Verified = false; b.Revision = "lead" }},
		{"lead_proof", "", "", func(_ *bodyObservation, p *placementProof) { p.Verified = false; p.Event.Actor.ID = 71 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := rulingFixture()
			b, p := blockFixture()
			tc.edit(&b, &p)
			v := &in.Inventory
			v.Bodies = append(v.Bodies, b)
			v.Placements = append(v.Placements, p)
			slices.Reverse(v.Bodies)
			for range 2 {
				if tc.code == "" {
					wantCaptainRow(t, in)
				} else {
					wantRulingLead(t, projectRulings(in, []string{"D89"}, rulingView(db)), Reason{tc.code, tc.cause})
				}
				slices.Reverse(v.Bodies)
				slices.Reverse(v.Placements)
			}
		})
	}
}

func testLocalClaims(t *testing.T) {
	for _, tc := range []struct {
		name, gap string
		edit      func(*rulingInventory)
	}{
		{"absent", "missing_claim", func(v *rulingInventory) { v.Claims = nil }},
		{"foreign_claim", "missing_claim", func(v *rulingInventory) { v.Claims[0].Placement.Issue = toolsIssue }},
		{"meaning", "ambiguous_claim", func(v *rulingInventory) {
			f, _ := claimFixture()
			f.Meaning.Answer = "delete"
			v.Claims = append(v.Claims, f)
		}},
		{"unsupported", "unsupported_scope", func(v *rulingInventory) {
			v.Claims[0].Scope = scopeFact{Passage: v.Claims[0].Passage, Kind: "conditional"}
		}},
		{"other_location", "missing_comparison", func(v *rulingInventory) { v.Questions[0].Placement.Event = "old" }},
		{"other_literal", "missing_comparison", func(v *rulingInventory) { v.Questions[0].Claim.Start++ }},
		{"other_path", "missing_comparison", func(v *rulingInventory) { v.Questions[0].Path = "src/q.go" }},
		{"wrong_revision", "comparison_revision", func(v *rulingInventory) { v.Questions[0].ArchiveRevision = artifact }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := rulingFixture()
			tc.edit(&in.Inventory)
			rows := projectRulings(in, []string{"D89"}, rulingView(db))
			cite := captainCitation()
			id := "placed"
			if tc.gap == "unsupported_scope" {
				id = "D89"
			}
			want := ReasonSet{{tc.gap, id}: {}}
			if len(rows) != 1 || !reflect.DeepEqual(rows[0].Citation, &cite) || rows[0].VerifyPlacement || !maps.Equal(rows[0].Incomplete, want) {
				t.Fatalf("want proven origin with %v, got %+v", want, rows)
			}
			cs := rows[0].Claims
			if tc.gap == "missing_claim" {
				if len(cs) != 0 {
					t.Fatalf("unexpected claims: %+v", cs)
				}
			} else if len(cs) != 1 || cs[0].Effective || !maps.Equal(cs[0].Incomplete, want) {
				t.Fatalf("claim did not retain %v: %+v", want, cs)
			}
		})
	}
	t.Run("unsupported_shared", func(t *testing.T) {
		in := rulingFixture()
		in.Inventory.Claims[0].Scope.Kind = "conditional"
		row := projectRulings(in, []string{"D89"}, rulingView(db))[0]
		want := ReasonSet{{"unsupported_scope", "D89"}: {}, {"ambiguous_scope", "D89"}: {}}
		if row.Citation == nil || !maps.Equal(row.Incomplete, want) || !maps.Equal(row.Claims[0].Incomplete, want) || row.Claims[0].InScope || row.Claims[0].Effective {
			t.Fatalf("lost simultaneous scope causes: %+v", row)
		}
	})
	t.Run("scope_miss", func(t *testing.T) {
		got := projectRulings(rulingFixture(), []string{"D89"}, rulingView("tools/report"))
		if len(got) != 1 || got[0].Citation == nil || got[0].blocked() || len(got[0].Claims) != 1 || got[0].Claims[0].InScope || got[0].Claims[0].Effective {
			t.Fatalf("expected a proven miss without gaps: %+v", got)
		}
	})
}

const (
	eraseID     = "ADR-003.erase"
	firstBlock  = blockTitle + "\nScope: src/**\nErase timestamps.\nKeep records.\nUse red.\nCheck logs.\n"
	secondBlock = "## Constraints (Captain D90 C, 2026-12-11)\nScope: src/**\nKeep timestamps.\nUse blue.\n"
	leadBlock   = "## Constraints (Captain D91 C, 2026-12-11)\nScope: src/**\nDelete records.\n"
)

func timestampCitations() []Citation {
	return []Citation{
		{"ADR-002", keep, "policy/log/002-legacy.md", exampleCommit, []string{"Decision"}, "- Keep the original timestamp.", Span{22, 22}},
		{"ADR-003", eraseID, packPath, exampleCommit, []string{"Decision"}, "- Erase the original timestamp.", Span{26, 26}},
	}
}

// All three blocks have exact placement evidence. Only the first two
// have a historical Captain. No scanner or comparison builds the inputs.
func mixedRulingFixture() (rulingInput, Result) {
	return mixedRulings(false)
}

func mixedRulings(extraTimestamp bool) (rulingInput, Result) {
	in := rulingFixture()
	v := &in.Inventory
	b := &v.Bodies[0]
	b.Body = firstBlock + secondBlock + leadBlock
	b.LastChange = map[rulingPassage]string{}
	v.Captains, v.Placements, v.Claims, v.Questions = nil, nil, nil, nil
	add := func(decision, event string, block rulingPassage) {
		b.LastChange[block] = event
		_, p := blockFixture()
		p.Decision, p.Passage, p.Event.ID = decision, block, event
		v.Placements = append(v.Placements, p)
		_, h := authorFixture()
		h.Placement.Block, h.Placement.Event = block, event
		if decision != "D91" {
			v.Captains = append(v.Captains, h)
		}
	}
	add("D89", "first", rulingPassage{0, len(firstBlock), Span{1, 6}, firstBlock})
	add("D90", "second", rulingPassage{len(firstBlock), len(firstBlock + secondBlock), Span{7, 10}, secondBlock})
	add("D91", "lead", rulingPassage{len(firstBlock + secondBlock), len(b.Body), Span{11, 13}, leadBlock})
	claim := func(index, line int, text, question, answer, other string) {
		p := v.Placements[index]
		loc := rulingLocation{exampleRepository(), blockIssue, "r3", p.Event.ID, p.Passage}
		start := p.Passage.Start + strings.Index(p.Passage.Quote, text)
		passage := rulingPassage{start, start + len(text), Span{line, line}, text}
		offset := p.Passage.Start + 43
		scope := scopeFact{rulingPassage{offset, offset + 13, Span{p.Passage.Span.Start + 1, p.Passage.Span.Start + 1}, "Scope: src/**"}, "paths", []string{"src/**"}}
		f := claimFact{loc, passage, scope, scope, rulingAnswer{question, []string{answer, other}, answer}}
		v.Claims = append(v.Claims, f)
		if question == "logs" {
			return
		}
		q := questionEvidence{Placement: loc, Claim: passage, Path: db, ArchiveRevision: exampleCommit, Question: question,
			Alternatives: []string{answer, other}, Complete: true, Required: []string{}}
		if question == "timestamp" {
			q.Required = []string{keep}
			q.Clauses = []clauseFact{{timestampCitations()[0], rulingAnswer{"timestamp", []string{"keep", "erase"}, "keep"}}}
		}
		v.Questions = append(v.Questions, q)
	}
	claim(0, 3, "Erase timestamps.", "timestamp", "erase", "keep")
	claim(0, 4, "Keep records.", "records", "retain", "delete")
	claim(0, 5, "Use red.", "color", "red", "blue")
	claim(0, 6, "Check logs.", "logs", "check", "skip")
	claim(1, 9, "Keep timestamps.", "timestamp", "keep", "erase")
	claim(1, 10, "Use blue.", "color", "blue", "red")
	claim(2, 13, "Delete records.", "records", "delete", "retain")
	if extraTimestamp {
		const extra = "## Constraints (Captain D92 C, 2026-12-11)\nScope: src/**\nKeep timestamps.\n"
		start := len(b.Body)
		b.Body += extra
		add("D92", "third", rulingPassage{start, len(b.Body), Span{14, 16}, extra})
		claim(3, 16, "Keep timestamps.", "timestamp", "keep", "archive")
		q := &v.Questions[len(v.Questions)-1]
		q.Required, q.Clauses = []string{}, nil
	}
	return in, rulingView(db)
}

func peerCitations() (RulingCitation, RulingCitation) {
	a, b := captainCitation(), captainCitation()
	a.Event, a.rulingPassage = "first", rulingPassage{0, len(firstBlock), Span{1, 6}, firstBlock}
	b.Event, b.Decision, b.rulingPassage = "second", "D90", rulingPassage{len(firstBlock), len(firstBlock + secondBlock), Span{7, 10}, secondBlock}
	return a, b
}

func TestRulingPrecedence(t *testing.T) {
	t.Run("priority", func(t *testing.T) {
		in, r := mixedRulingFixture()
		got := projectRulings(in, []string{"D89", "D90"}, r)
		left, right := got[0].Claims[0], got[1].Claims[0]
		adr := timestampCitations()[:1]
		if left.Effective || !maps.Equal(left.Conflict, ReasonSet{{"ruling_opposition", keep}: {}}) || !reflect.DeepEqual(left.ADRs, adr) ||
			!right.Effective || right.blocked() || !reflect.DeepEqual(right.ADRs, adr) || len(left.Peers)+len(right.Peers) != 0 {
			t.Fatalf("expected only keep to survive, erase=%+v keep=%+v", left, right)
		}
	})
	t.Run("peers", func(t *testing.T) {
		in, r := mixedRulingFixture()
		got := projectRulings(in, []string{"D89", "D90"}, r)
		a, b := peerCitations()
		left, right := got[0].Claims[2], got[1].Claims[1]
		if left.Effective || right.Effective || !maps.Equal(left.Conflict, ReasonSet{{"peer_opposition", "second"}: {}}) ||
			!maps.Equal(right.Conflict, ReasonSet{{"peer_opposition", "first"}: {}}) ||
			!reflect.DeepEqual(left.Peers, []RulingCitation{b}) || !reflect.DeepEqual(right.Peers, []RulingCitation{a}) {
			t.Fatalf("expected both colors withheld with opposing citations: %+v %+v", left, right)
		}
	})
	t.Run("lead", func(t *testing.T) {
		in, r := mixedRulingFixture()
		got := projectRulings(in, []string{"D89", "D91"}, r)
		c := got[0].Claims[1]
		if !c.Effective || c.blocked() || len(c.Peers) != 0 || got[1].Citation != nil || !got[1].VerifyPlacement ||
			!maps.Equal(got[1].Incomplete, ReasonSet{{"missing_captain", "lead"}: {}, {"missing_grant", "lead"}: {}}) {
			t.Fatalf("unauthorized deletion must not suppress retention: %+v", got)
		}
	})
	t.Run("local_gap", func(t *testing.T) {
		in, r := mixedRulingFixture()
		row := projectRulings(in, []string{"D89"}, r)[0]
		gaps := ReasonSet{{"missing_comparison", "first"}: {}}
		if row.Citation == nil || row.VerifyPlacement || !maps.Equal(row.Incomplete, gaps) ||
			!maps.Equal(row.Conflict, ReasonSet{{"ruling_opposition", keep}: {}, {"peer_opposition", "second"}: {}}) ||
			row.Claims[0].Effective || !row.Claims[1].Effective || row.Claims[2].Effective || row.Claims[3].Effective || !maps.Equal(row.Claims[3].Incomplete, gaps) || len(row.Claims[3].Conflict) != 0 {
			t.Fatalf("local comparison gap or conflict escaped its claim: %+v", row)
		}
	})
	testGoverningDispute(t)
	testRulingMeanings(t)
}

func testGoverningDispute(t *testing.T) {
	for _, tc := range []struct {
		name                string
		reverse, gap, split bool
	}{
		{"equal_adrs", false, false, false}, {"reversed_adrs", true, false, false},
		{"simultaneous_gap", false, true, false}, {"reversed_gap", true, true, false},
		{"across_occurrences", false, false, true}, {"reversed_occurrences", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, r := mixedRulingFixture()
			view := r.Paths[db]
			other := timestampCitations()[1]
			view.Clauses[eraseID] = &Conclusion{State: Governing, Citation: &other}
			var gaps ReasonSet
			for i := range in.Inventory.Questions {
				q := &in.Inventory.Questions[i]
				if q.Question != "timestamp" {
					continue
				}
				if tc.split {
					if q.Placement.Event == "second" {
						continue
					}
					q.Required, q.Clauses = nil, nil
				}
				q.Required = append(q.Required, eraseID)
				q.Clauses = append(q.Clauses, clauseFact{other, rulingAnswer{"timestamp", []string{"erase", "keep"}, "erase"}})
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
			}
			if tc.reverse {
				reverseRulings(&in.Inventory)
			}
			for _, decision := range []string{"D90", "D89"} {
				row := projectRulings(in, []string{decision}, r)[0]
				c := row.Claims[0]
				opponent := eraseID
				if decision == "D89" {
					opponent = keep
				}
				conflicts := ReasonSet{{"adr_disagreement", "timestamp"}: {}, {"ruling_opposition", opponent}: {}}
				if c.Effective || !c.InScope || !maps.Equal(c.Conflict, conflicts) || !maps.Equal(c.Incomplete, gaps) ||
					!reflect.DeepEqual(c.ADRs, timestampCitations()) || row.VerifyPlacement {
					t.Fatalf("%s must withhold timestamp with both ADRs and exact causes, got %+v", decision, c)
				}
				if decision == "D89" && (!row.Claims[1].Effective || row.Claims[1].blocked() || len(row.Incomplete) != len(gaps)+1) {
					t.Fatalf("independent retention or simultaneous gap lost: %+v", row)
				}
			}
		})
	}
}

func testRulingMeanings(t *testing.T) {
	t.Run("incompatible_questions", func(t *testing.T) {
		in, r := mixedRulingFixture()
		in.Inventory.Claims[5].Meaning.Alternatives = []string{"blue", "green"}
		in.Inventory.Questions[4].Alternatives = []string{"blue", "green"}
		c := projectRulings(in, []string{"D89"}, r)[0].Claims[2]
		if c.Effective || !maps.Equal(c.Incomplete, ReasonSet{{"ambiguous_question", "color"}: {}}) || len(c.Conflict) != 0 {
			t.Fatalf("incompatible alternatives do not establish opposition: %+v", c)
		}
	})
	t.Run("incompatible_readings", func(t *testing.T) {
		in, r := mixedRulingFixture()
		in.Inventory.Questions[0].Clauses[0].Meaning.Answer = "erase"
		c := projectRulings(in, []string{"D90"}, r)[0].Claims[0]
		if c.Effective || !maps.Equal(c.Incomplete, ReasonSet{{"ambiguous_answer", keep}: {}}) || len(c.Conflict) != 0 {
			t.Fatalf("same clause cannot supply two readings: %+v", c)
		}
	})
	for _, mode := range []string{"invalid_peer", "missing_peer_comparison", "malformed_peer", "duplicate_option", "peer_priority"} {
		t.Run(mode, func(t *testing.T) {
			in, r := mixedRulingFixture()
			v := &in.Inventory
			q := &v.Questions[4]
			q.ArchiveRevision = artifact
			// A stale answer favoring blue must never decide the dispute.
			q.Required = []string{keep}
			q.Clauses = []clauseFact{{timestampCitations()[0], v.Claims[5].Meaning}}
			gap := "comparison_revision"
			switch mode {
			case "missing_peer_comparison":
				v.Questions = slices.Delete(v.Questions, 4, 5)
				gap = "missing_comparison"
			case "malformed_peer":
				v.Claims[5].Meaning.Answer = "green"
			case "duplicate_option":
				v.Claims[5].Meaning.Alternatives = []string{"blue", "blue"}
			case "peer_priority":
				v.Questions[2].Required = []string{keep}
				v.Questions[2].Clauses = []clauseFact{{timestampCitations()[0], v.Claims[2].Meaning}}
			}
			for range 2 {
				for _, ids := range [][]string{{"D89"}, {"D90"}, {"D89", "D90"}, {"D90", "D89"}} {
					for _, row := range projectRulings(in, ids, r) {
						checkColorPeer(t, row, mode, gap)
					}
				}
				reverseRulings(v)
			}
		})
	}
}

func checkColorPeer(t *testing.T, row Ruling, mode, gap string) {
	t.Helper()
	own, other := peerCitations()
	var c RulingClaim
	var gaps, conflicts ReasonSet
	var peers []RulingCitation
	var cites []Citation
	if row.Decision == "D90" {
		own, other = other, own
		c = row.Claims[1]
		gaps = ReasonSet{{gap, "second"}: {}}
	} else {
		c = row.Claims[2]
	}
	switch mode {
	case "malformed_peer", "duplicate_option":
	case "peer_priority":
		cites = timestampCitations()[:1]
		if row.Decision == "D90" {
			conflicts = ReasonSet{{"ruling_opposition", keep}: {}}
		}
	default:
		conflicts = ReasonSet{{"peer_opposition", other.Event}: {}}
		peers = []RulingCitation{other}
	}
	if c.Effective != (len(gaps)+len(conflicts) == 0) || !maps.Equal(c.Incomplete, gaps) || !maps.Equal(c.Conflict, conflicts) ||
		!reflect.DeepEqual(row.Citation, &own) || !reflect.DeepEqual(c.Peers, peers) || !reflect.DeepEqual(c.ADRs, cites) {
		t.Fatalf("docs/rulings.md, docs/spec/adr-clauses-v1.md: %s color effective=%t gaps=%v conflicts=%v peers=%v ADRs=%v", row.Decision, c.Effective, c.Incomplete, c.Conflict, c.Peers, c.ADRs)
	}
}

func reverseRulings(v *rulingInventory) {
	slices.Reverse(v.Bodies)
	slices.Reverse(v.Placements)
	slices.Reverse(v.Captains)
	slices.Reverse(v.Claims)
	slices.Reverse(v.Questions)
}

func TestRulingRedelivery(t *testing.T) {
	for _, mode := range []string{"alternatives", "globs", "cross_field"} {
		t.Run(mode, func(t *testing.T) {
			in, r := mixedRulingFixture()
			v := &in.Inventory
			if mode != "alternatives" {
				for i := range v.Claims[:4] {
					v.Claims[i].BlockScope.Globs = []string{"src/**", "cmd/**"}
					v.Claims[i].Scope.Globs = []string{"src/**", "cmd/**"}
				}
			}
			red := v.Claims[2]
			twin := red
			switch mode {
			case "alternatives":
				twin.Meaning.Alternatives = []string{"blue", "red"}
			case "globs":
				twin.BlockScope.Globs = []string{"cmd/**", "src/**"}
				twin.Scope.Globs = []string{"cmd/**", "src/**"}
			case "cross_field":
				twin.Scope.Globs = []string{"cmd/**", "src/**"}
			}
			v.Claims = append(v.Claims, twin)
			for range 2 {
				for _, selected := range [][]string{{"D90"}, {"D89", "D90"}} {
					rows := projectRulings(in, selected, r)
					if len(rows) != len(selected) {
						t.Fatalf("expected %v after redelivery, got %+v", selected, rows)
					}
					for i, row := range rows {
						index, event := 1, "first"
						if row.Decision == "D89" {
							index, event = 2, "second"
						}
						if row.Decision != selected[i] || len(row.Claims) <= index {
							t.Fatalf("missing %s color claim: %+v", selected[i], row)
						}
						c := row.Claims[index]
						if !c.InScope || c.Effective || len(c.Incomplete) != 0 || !maps.Equal(c.Conflict, ReasonSet{{"peer_opposition", event}: {}}) ||
							len(c.Peers) != 1 || c.Peers[0].Event != event {
							t.Errorf("%s color after redelivery (docs/rulings.md): %+v", row.Decision, c)
						}
					}
				}
				if red.Meaning.Alternatives[0] != "red" || red.BlockScope.Globs[0] != "src/**" || red.Scope.Globs[0] != "src/**" {
					t.Fatal("redelivery reordered provider evidence")
				}
				reverseRulings(v)
			}
		})
	}
}

func TestRulingSelection(t *testing.T) {
	t.Run("single_side", func(t *testing.T) {
		in, r := mixedRulingFixture()
		both := projectRulings(in, []string{"D90", "D89"}, r)
		a, b := peerCitations()
		for i, side := range []struct {
			decision string
			color    int
			peer     RulingCitation
		}{{"D89", 2, b}, {"D90", 1, a}} {
			got := projectRulings(in, []string{side.decision}, r)
			if len(got) != 1 || !reflect.DeepEqual(got[0], both[i]) ||
				!reflect.DeepEqual(got[0].Claims[side.color].Peers, []RulingCitation{side.peer}) {
				t.Fatalf("selection changed %s or lost peer: %+v", side.decision, got)
			}
		}
	})
	t.Run("order", func(t *testing.T) {
		in, _ := mixedRulingFixture()
		const next = "src/queue.go"
		for _, q := range in.Inventory.Questions {
			q.Path = next
			in.Inventory.Questions = append(in.Inventory.Questions, q)
		}
		want := projectRulings(in, []string{"D89", "D90"}, rulingView(db, next))
		v := &in.Inventory
		v.Claims = append(v.Claims, v.Claims...)
		v.Questions = append(v.Questions, v.Questions...)
		reverseRulings(v)
		selectors := []string{"D90", "D89", "D90"}
		got := projectRulings(in, selectors, rulingView(next, db, db))
		if len(got) != 4 || got[0].Path != db || got[1].Path != db || got[2].Path != next || got[3].Path != next ||
			got[0].Decision != "D89" || got[1].Decision != "D90" || got[0].Claims[0].Passage.Span.Start != 3 ||
			got[0].Claims[3].Passage.Span.Start != 6 || !reflect.DeepEqual(got, want) || !slices.Equal(selectors, []string{"D90", "D89", "D90"}) {
			t.Fatalf("unstable path, selector or evidence order: %+v", got)
		}
	})
	t.Run("event_locality", func(t *testing.T) {
		in, r := mixedRulingFixture()
		rival := in.Inventory.Bodies[0]
		rival.LastChange = maps.Clone(rival.LastChange)
		rival.LastChange[in.Inventory.Placements[0].Passage] = "other"
		in.Inventory.Bodies = append([]bodyObservation{rival}, in.Inventory.Bodies...)
		for range 2 {
			got := projectRulings(in, []string{"D89", "D90"}, r)
			wantRulingLead(t, got[:1], Reason{"event_mismatch", "D89"})
			if got[1].Citation == nil || got[1].VerifyPlacement || got[1].blocked() || !got[1].Claims[1].Effective {
				t.Fatalf("disputed change affected a separate occurrence: %+v", got)
			}
			reverseRulings(&in.Inventory)
		}
	})

	t.Run("unverified_copy", func(t *testing.T) {
		in := rulingFixture()
		in.Inventory.Bodies[0].Body = "Intro\n" + blockText + blockText
		rows := projectRulings(in, []string{"D89"}, rulingView(db))
		cite := captainCitation()
		if len(rows) != 2 || !reflect.DeepEqual(rows[0].Citation, &cite) || rows[0].VerifyPlacement || rows[0].blocked() ||
			len(rows[0].Claims) != 1 || !rows[0].Claims[0].Effective {
			t.Fatalf("expected effective original and separate lead (docs/rulings.md): %+v", rows)
		}
		wantRulingLead(t, rows[1:], Reason{"missing_placement", "D89"})
	})
	t.Run("nested_copy", func(t *testing.T) {
		// The child closes first, but the verified outer heading comes first.
		const text = blockText + "#" + blockTitle + "\nChild.\n### More\nMore.\n"
		in := rulingFixture()
		v := &in.Inventory
		outer := rulingPassage{6, 6 + len(text), Span{2, 8}, text}
		v.Bodies[0].Body = "Intro\n" + text + "## Next\n"
		v.Bodies[0].LastChange = map[rulingPassage]string{outer: "placed"}
		v.Placements[0].Passage = outer
		v.Captains[0].Placement.Block = outer
		v.Claims[0].Placement.Block = outer
		v.Questions[0].Placement.Block = outer
		rows := projectRulings(in, []string{"D89"}, rulingView(db))
		cite := captainCitation()
		cite.rulingPassage = outer
		if len(rows) != 2 || !reflect.DeepEqual(rows[0].Citation, &cite) || len(rows[0].Claims) != 1 || !rows[0].Claims[0].Effective {
			t.Fatalf("lost outer placement or source order: %+v", rows)
		}
		wantRulingLead(t, rows[1:], Reason{"missing_placement", "D89"})
	})
	t.Run("occurrences", func(t *testing.T) {
		in := rulingFixture()
		v := &in.Inventory
		copyBlock := rulingPassage{77, 148, Span{5, 7}, blockText}
		v.Bodies[0].Body = "Intro\n" + blockText + blockText
		v.Bodies[0].LastChange[copyBlock] = "copy"
		_, p := blockFixture()
		p.Passage, p.Event.ID = copyBlock, "copy"
		_, h := authorFixture()
		h.Placement.Block, h.Placement.Event = copyBlock, "copy"
		f, q := claimFixture()
		f.Placement, q.Placement = h.Placement, h.Placement
		f.Passage = rulingPassage{134, 147, Span{7, 7}, "Keep records."}
		q.Claim = f.Passage
		f.Scope.Passage = rulingPassage{120, 133, Span{6, 6}, "Scope: src/**"}
		f.BlockScope = f.Scope
		v.Placements = append(v.Placements, p)
		v.Captains = append(v.Captains, h)
		v.Claims = append(v.Claims, f)
		v.Questions = append(v.Questions, q)
		reverseRulings(v)
		rows := projectRulings(in, []string{"D89"}, rulingView(db))
		if len(rows) != 2 || rows[0].Citation == nil || rows[1].Citation == nil || rows[0].Citation.Event != "placed" ||
			rows[1].Citation.Event != "copy" || rows[1].Citation.rulingPassage != copyBlock ||
			!rows[0].Claims[0].Effective || !rows[1].Claims[0].Effective {
			t.Fatalf("expected two independently proven occurrences in source order: %+v", rows)
		}
	})
	t.Run("path_locality", func(t *testing.T) {
		in, r := mixedRulingFixture()
		const next = "src/queue.go"
		r.Paths[next] = portableView()
		for _, q := range in.Inventory.Questions {
			if q.Question == "timestamp" && q.Placement.Event == "first" {
				q.Path, q.Required, q.Clauses = next, []string{}, nil
				in.Inventory.Questions = append(in.Inventory.Questions, q)
			}
		}
		rows := projectRulings(in, []string{"D89"}, r)
		first, second := rows[0].Claims[0], rows[1].Claims[0]
		_, peer := peerCitations()
		if first.Effective || second.Effective || len(first.ADRs) != 1 || len(second.ADRs) != 0 ||
			!maps.Equal(first.Conflict, ReasonSet{{"ruling_opposition", keep}: {}}) || len(first.Peers) != 0 ||
			!maps.Equal(second.Conflict, ReasonSet{{"peer_opposition", "second"}: {}}) || !reflect.DeepEqual(second.Peers, []RulingCitation{peer}) {
			t.Fatalf("docs/rulings.md, docs/spec/adr-clauses-v1.md: timestamp precedence crossed paths: %+v %+v", first, second)
		}
	})
}

var independentDisputes = []struct {
	edit placementEdit
	gap  string
}{
	{placementEdit{"r2", "r3", false}, "placement_changed"},
	{placementEdit{"outside", "r3", true}, "history_mismatch"},
}

func longerHistory() []placementEdit {
	return []placementEdit{{"r1", "r2", true}, {"r2", "r2b", true}, {"r2b", "r3", true}}
}

func historyTwin(p placementProof, complete bool, edits ...placementEdit) placementProof {
	p.Edits = slices.Clone(edits)
	p.HistoryComplete = complete
	return p
}

func wantIndependentHistory(t *testing.T, rows []Ruling) {
	t.Helper()
	_, second := peerCitations()
	if len(rows) != 1 || !reflect.DeepEqual(rows[0].Citation, &second) || rows[0].blocked() ||
		len(rows[0].Claims) != 2 || !rows[0].Claims[1].Effective || rows[0].Claims[1].Answer != "blue" {
		t.Fatalf("lost independent D90: %+v", rows)
	}
}

func testHistoryFragments(t *testing.T) {
	const changed, mismatch, broken = "placement_changed", "history_mismatch", "broken_history"
	// The favorable proof is always intact. Each fragment varies only
	// evidence about this act, never the Captain, scope or clause facts.
	for _, tc := range []struct {
		name, from, to, gap string
		bothStates          bool
	}{
		{"suffix_changed", "r2", "r3", changed, false},
		{"middle_changed", "r2", "r2b", changed, false},
		{"spanning_changed", "r2", "r3", changed, false},
		{"prefix_span", "r1", "r2b", changed, false},
		{"whole_span", "r1", "r3", changed, false},
		{"middle_span", "r2", "r2b", changed, false},
		{"nonlexical", "z", "a", changed, false},
		{"later_link", "r2", "r3", changed, false},
		{"rejected_twin", "r2", "r3", changed, false},
		{"malformed_then_changed", "r2", "r3", changed, false},
		{"competing_predecessor", "outside", "r3", mismatch, true},
		{"middle_predecessor", "outside", "r2b", mismatch, true},
		{"competing_successor", "r2", "outside", mismatch, true},
		{"branch_prefix", "r1", "outside", mismatch, true},
		{"into_origin", "outside", "r1", "", true},
		{"after_current", "r3", "outside", mismatch, true},
		{"reversed", "r2b", "r2", mismatch, true},
		{"reverse_origin", "r2", "r1", mismatch, true},
		{"reverse_span", "r3", "r2", mismatch, true},
		{"affirmative_shortcut", "r2", "r3", mismatch, false},
		{"zero_edit", "outside", "r3", "", true},
		{"current_successor", "r3", "outside", mismatch, true},
		{"simultaneous", "r2", "r3", changed, false},
		{"blank_from", "  ", "r3", broken, true},
		{"blank_to", "r2", "", broken, true},
		{"self_link", "r2", "r2", broken, true},
		{"affirmative_suffix", "r2b", "r3", "", false},
		{"affirmative_middle", "r2", "r2b", "", false},
		{"other_edge", "outsideA", "outsideB", "", true},
		{"origin_and_change", "r2", "r3", changed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := rulingFixture()
			p := &in.Inventory.Placements[0]
			switch tc.name {
			case "suffix_changed":
				// Keep the original two-edge chain.
			case "zero_edit", "current_successor":
				p.Event.Revision, p.Edits = "r3", nil
			case "nonlexical":
				p.Edits = []placementEdit{{"r1", "z", true}, {"z", "a", true}, {"a", "r3", true}}
			case "middle_span":
				p.Edits = []placementEdit{{"r1", "r2", true}, {"r2", "r2a", true}, {"r2a", "r2b", true}, {"r2b", "r3", true}}
			default:
				p.Edits = longerHistory()
			}
			wantCaptainRow(t, in)
			states := []bool{strings.HasPrefix(tc.name, "affirmative")}
			if tc.bothStates {
				states = []bool{false, true}
			}
			for _, unchanged := range states {
				for _, complete := range []bool{false, true} {
					twin := historyTwin(*p, complete, placementEdit{tc.from, tc.to, unchanged})
					gaps := []Reason{{tc.gap, "D89"}}
					proofs := []placementProof{*p}
					switch tc.name {
					case "later_link":
						twin.Edits = append([]placementEdit{{"x", "y", true}}, twin.Edits...)
					case "malformed_then_changed":
						twin.Edits = append([]placementEdit{{"", "x", false}}, twin.Edits...)
					case "rejected_twin":
						twin.Choice.Complete = false
					case "origin_and_change":
						twin.Event.Revision = "r0"
						gaps = append(gaps, Reason{"attribution_mismatch", "D89"})
					case "simultaneous":
						proofs = append(proofs, historyTwin(*p, complete, placementEdit{"outside", "r3", true}))
						gaps = append(gaps, Reason{mismatch, "D89"})
					}
					proofs = append(proofs, twin)
					for range 2 {
						for range 2 {
							pair := in
							pair.Inventory.Placements = proofs
							if tc.gap == "" {
								wantCaptainRow(t, pair)
							} else {
								wantRulingLead(t, projectRulings(pair, []string{"D89"}, rulingView(db)), gaps...)
							}
							slices.Reverse(proofs)
						}
						proofs = append(proofs, proofs...)
					}
				}
			}
		})
	}
}

func testHistoryIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*placementProof)
	}{
		{"other_occurrence", func(p *placementProof) { p.Passage.End-- }},
		{"other_start_line", func(p *placementProof) { p.Passage.Span.Start++ }},
		{"other_end_line", func(p *placementProof) { p.Passage.Span.End++ }},
		{"other_quote", func(p *placementProof) { p.Passage.Quote = strings.Replace(p.Passage.Quote, "Keep", "Drop", 1) }},
		{"foreign_repository", func(p *placementProof) { p.Repo.RepoID = "99" }},
		{"foreign_issue", func(p *placementProof) { p.Issue = partitionIssue }},
		{"foreign_revision", func(p *placementProof) { p.Revision = "old" }},
		{"foreign_event", func(p *placementProof) { p.Event.ID = "old" }},
		{"unverified_suffix", func(p *placementProof) { p.Verified = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := rulingFixture()
			wantCaptainRow(t, in)
			p := in.Inventory.Placements[0]
			for _, complete := range []bool{false, true} {
				twin := historyTwin(p, complete, placementEdit{"r2", "r3", false})
				tc.edit(&twin)
				in.Inventory.Placements = []placementProof{p, twin}
				for range 2 {
					wantCaptainRow(t, in)
					slices.Reverse(in.Inventory.Placements)
				}
			}
		})
	}
	t.Run("blank_event", func(t *testing.T) {
		in := rulingFixture()
		p := &in.Inventory.Placements[0]
		p.Event.ID = " "
		in.Inventory.Bodies[0].LastChange[p.Passage] = " "
		in.Inventory.Placements = append(in.Inventory.Placements, historyTwin(*p, false, placementEdit{"r1", "r2", false}))
		wantRulingLead(t, projectRulings(in, []string{"D89"}, rulingView(db)), Reason{"missing_event", "D89"})
	})
}

func testInsufficientHistories(t *testing.T) {
	_, p := blockFixture()
	first := historyTwin(p, false, p.Edits[0])
	last := historyTwin(p, false, p.Edits[1])
	for _, tc := range []struct {
		name   string
		proofs []placementProof
		gaps   []Reason
	}{
		{"partial_only", []placementProof{first}, []Reason{{"missing_history", "D89"}}},
		{"suffix_only", []placementProof{last}, []Reason{{"broken_history", "D89"}}},
		{"short_complete", []placementProof{historyTwin(p, true, p.Edits[0])}, []Reason{{"uncovered_revision", "D89"}}},
		{"changed_only", []placementProof{historyTwin(p, false, placementEdit{"r1", "r2", false})}, []Reason{{"placement_changed", "D89"}}},
		{"no_stitch", []placementProof{first, last}, []Reason{{"missing_history", "D89"}, {"broken_history", "D89"}}},
		{"prior_only", []placementProof{historyTwin(p, true, placementEdit{"outside", "r1", true})}, []Reason{{"broken_history", "D89"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := rulingFixture()
			in.Inventory.Placements = tc.proofs
			for range 2 {
				wantRulingLead(t, projectRulings(in, []string{"D89"}, rulingView(db)), tc.gaps...)
				slices.Reverse(in.Inventory.Placements)
			}
		})
	}
}

func TestRulingHistoryReconciliation(t *testing.T) {
	t.Run("each_chain", func(t *testing.T) {
		in := rulingFixture()
		p := in.Inventory.Placements[0]
		second := historyTwin(p, true, placementEdit{"r1", "x", true}, placementEdit{"x", "r3", true})
		in.Inventory.Placements = append(in.Inventory.Placements, second, historyTwin(p, false, placementEdit{"r2", "r3", false}))
		for range 2 {
			wantRulingLead(t, projectRulings(in, []string{"D89"}, rulingView(db)), Reason{"history_mismatch", "D89"}, Reason{"placement_changed", "D89"})
			reverseRulings(&in.Inventory)
		}
	})
	t.Run("unproven_prefix", func(t *testing.T) {
		in := rulingFixture()
		p := &in.Inventory.Placements[0]
		p.Event.TimeProven = false
		p.Edits[0].Unchanged = false
		wantRulingLead(t, projectRulings(in, []string{"D89"}, rulingView(db)), Reason{"placement_time", "D89"}, Reason{"placement_changed", "D89"})
	})
	t.Run("independent_continuity", func(t *testing.T) {
		in := rulingFixture()
		p := &in.Inventory.Placements[0]
		p.Choice.Complete = false
		in.Inventory.Placements = append(in.Inventory.Placements, historyTwin(*p, false, placementEdit{"r2", "r3", false}))
		for range 2 {
			wantRulingLead(t, projectRulings(in, []string{"D89"}, rulingView(db)), Reason{"unknown_choice", "D89"}, Reason{"broken_history", "D89"}, Reason{"placement_changed", "D89"})
			reverseRulings(&in.Inventory)
		}
	})
	testHistoryFragments(t)
	testHistoryIdentity(t)
	testInsufficientHistories(t)
	for _, name := range []string{"changed", "unverified", "duplicate", "other_event", "partial_changed", "partial_unverified", "partial_other_event", "partial_unchanged"} {
		t.Run(name, func(t *testing.T) {
			in := rulingFixture()
			v := &in.Inventory
			p := v.Placements[0]
			p.Edits = slices.Clone(p.Edits)
			if strings.HasPrefix(name, "partial_") {
				p.HistoryComplete = false
				p.Edits = p.Edits[:1]
			}
			p.Edits[0].Unchanged = name == "duplicate" || name == "partial_unchanged"
			p.Verified = !strings.HasSuffix(name, "unverified")
			if strings.HasSuffix(name, "other_event") {
				p.Event.ID = "old"
			}
			v.Placements = append(v.Placements, p)
			for range 2 {
				if name == "changed" || name == "partial_changed" {
					wantRulingLead(t, projectRulings(in, []string{"D89"}, rulingView(db)), Reason{"placement_changed", "D89"})
				} else {
					wantCaptainRow(t, in)
				}
				reverseRulings(v)
			}
		})
	}
	t.Run("independent_fragments", func(t *testing.T) {
		for _, tc := range independentDisputes {
			for _, complete := range []bool{false, true} {
				in, r := mixedRulingFixture()
				v := &in.Inventory
				v.Placements[0].Edits = longerHistory()
				v.Placements = append(v.Placements, historyTwin(v.Placements[0], complete, tc.edit))
				for range 2 {
					rows := projectRulings(in, []string{"D89", "D90"}, r)
					if len(rows) != 2 {
						t.Fatalf("missing occurrences: %+v", rows)
					}
					wantRulingLead(t, rows[:1], Reason{tc.gap, "D89"})
					wantIndependentHistory(t, rows[1:])
					reverseRulings(v)
				}
			}
		}
	})
	t.Run("independent", func(t *testing.T) {
		in, r := mixedRulingFixture()
		v := &in.Inventory
		p := v.Placements[0]
		p.Edits = slices.Clone(p.Edits)
		p.Edits[0].Unchanged = false
		v.Placements = append(v.Placements, p)
		for range 2 {
			rows := projectRulings(in, []string{"D89", "D90"}, r)
			wantRulingLead(t, rows[:1], Reason{"placement_changed", "D89"})
			if rows[1].blocked() || rows[1].Citation == nil || !rows[1].Claims[1].Effective {
				t.Fatalf("lost independent occurrence: %+v", rows[1])
			}
			reverseRulings(v)
		}
	})
}

func TestRulingSharedScope(t *testing.T) {
	const tools = "tools/report"
	for _, mode := range []string{"both", "cross", "swapped", "claim_only", "block_only"} {
		t.Run(mode, func(t *testing.T) {
			in, _ := mixedRulingFixture()
			v := &in.Inventory
			f := &v.Claims[1]
			f.Scope.Globs = []string{"tools/**"}
			for i := range v.Claims[:4] {
				c := &v.Claims[i]
				whole := scopeFact{Passage: c.Passage, Kind: "issue"}
				switch {
				case mode == "both":
					c.BlockScope = c.Scope
				case mode == "claim_only" || mode == "block_only" || i == 1:
					c.BlockScope = whole
				default:
					c.Scope = whole
				}
				if mode == "swapped" || mode == "block_only" {
					c.BlockScope, c.Scope = c.Scope, c.BlockScope
				}
			}
			q := v.Questions[1]
			q.Path = tools
			v.Questions = append(v.Questions, q)
			for range 2 {
				for _, path := range []string{db, tools} {
					for _, selected := range [][]string{{"D89"}, {"D89", "D90"}} {
						rows := projectRulings(in, selected, rulingView(path))
						if len(rows) != len(selected) || len(rows[0].Claims) != 4 || rows[0].Citation == nil {
							t.Fatalf("lost requested rows or D89 provenance: %+v", rows)
						}
						for _, c := range rows[0].Claims {
							if c.InScope || c.Effective || len(c.Conflict) != 0 || !maps.Equal(c.Incomplete, ReasonSet{{"ambiguous_scope", "D89"}: {}}) {
								t.Errorf("%s disputed block scope: %+v", path, c)
							}
						}
						if len(selected) == 2 && (rows[1].Decision != "D90" || rows[1].Citation == nil || len(rows[1].Claims) != 2 ||
							rows[1].blocked() || rows[1].Claims[1].InScope != (path == db) || rows[1].Claims[1].Effective != (path == db)) {
							t.Errorf("independent scope changed: %+v", rows[1])
						}
					}
				}
				reverseRulings(v)
			}
		})
	}
	t.Run("independent_claim", func(t *testing.T) {
		in, r := mixedRulingFixture()
		f := in.Inventory.Claims
		f[0].BlockScope = scopeFact{Passage: f[0].Passage, Kind: "issue"}
		f[0].Scope.Globs = []string{"tools/**"}
		f[1].BlockScope = scopeFact{Passage: f[1].Passage, Kind: "issue"}
		f[1].Scope = f[1].BlockScope
		row := projectRulings(in, []string{"D89"}, r)[0]
		if !row.Claims[1].Effective || row.Claims[1].blocked() || !maps.Equal(row.Claims[0].Incomplete, ReasonSet{{"ambiguous_scope", "D89"}: {}}) {
			t.Fatalf("scope dispute crossed independent passages: %+v", row)
		}
	})
	t.Run("separate_limit", func(t *testing.T) {
		in, r := mixedRulingFixture()
		f := &in.Inventory.Claims[1]
		f.Scope = scopeFact{f.Passage, "paths", []string{"tools/**"}}
		row := projectRulings(in, []string{"D89"}, r)[0]
		if row.Claims[1].blocked() || row.Claims[1].InScope || !row.Claims[0].InScope {
			t.Fatalf("independent claim restriction affected siblings: %+v", row)
		}
	})
}

func TestRulingScopeIsolation(t *testing.T) {
	for _, field := range []string{"BlockScope", "Scope"} {
		t.Run(field, func(t *testing.T) {
			in := rulingFixture()
			q := in.Inventory.Questions[0]
			q.Path = "src/other.go"
			in.Inventory.Questions = append(in.Inventory.Questions, q)
			rows := projectRulings(in, []string{"D89"}, rulingView(db, q.Path))
			a, b := &rows[0].Claims[0], rows[1].Claims[0]
			changed, sibling := a.Scope, a.BlockScope
			if field == "BlockScope" {
				changed, sibling = sibling, changed
			}
			changed.Globs[0] = "tools/**"
			f := in.Inventory.Claims[0]
			if f.Scope.Globs[0] != "src/**" || f.BlockScope.Globs[0] != "src/**" || sibling.Globs[0] != "src/**" ||
				b.Scope.Globs[0] != "src/**" || b.BlockScope.Globs[0] != "src/**" {
				t.Fatalf("%s mutation leaked: input=%v sibling=%v other path=%v", field, f.Scope.Globs, sibling.Globs, b.Scope.Globs)
			}
		})
	}
}

// Compare the exact same evidence with either peer omitted from the output.
func checkTimestampReadings(t *testing.T, in rulingInput, r Result, cites []Citation, gap Reason, independent, peerOnly bool, local map[string]Reason) {
	t.Helper()
	for range 2 {
		for _, selected := range [][]string{{"D89"}, {"D90"}, {"D90", "D89"}, {"D89", "D90"}} {
			rows := projectRulings(in, selected, r)
			if len(rows) != len(selected) {
				t.Fatalf("expected decisions %v, got %+v", selected, rows)
			}
			for _, row := range rows {
				c := row.Claims[0]
				var conflicts ReasonSet
				var peers []RulingCitation
				gaps := ReasonSet{}
				if gap.Code != "" {
					gaps[gap] = struct{}{}
				} else if peerOnly {
					first, other := peerCitations()
					if row.Decision == "D90" {
						other = first
					}
					peers = []RulingCitation{other}
					conflicts = ReasonSet{{"peer_opposition", other.Event}: {}}
				} else if row.Decision == "D89" {
					conflicts = ReasonSet{{"ruling_opposition", keep}: {}}
				}
				if reason, ok := local[row.Decision]; ok {
					gaps[reason] = struct{}{}
				}
				if independent && row.Decision == "D90" {
					conflicts = ReasonSet{{"ruling_opposition", eraseID}: {}}
				}
				if !c.InScope || c.Effective != (!peerOnly && gap.Code == "" && row.Decision == "D90") || !maps.Equal(c.Incomplete, gaps) ||
					!maps.Equal(c.Conflict, conflicts) || !reflect.DeepEqual(c.Peers, peers) || !reflect.DeepEqual(c.ADRs, cites) {
					t.Errorf("docs/rulings.md: %v %s timestamp effective=%t gaps=%v conflict=%v citations=%v", selected, row.Decision, c.Effective, c.Incomplete, c.Conflict, c.ADRs)
				}
				if row.Decision == "D89" && (!row.Claims[1].Effective || !maps.Equal(row.Claims[2].Conflict, ReasonSet{{"peer_opposition", "second"}: {}}) ||
					!maps.Equal(row.Claims[3].Incomplete, ReasonSet{{"missing_comparison", "first"}: {}})) {
					t.Fatalf("independent causes changed: %+v", row)
				}
			}
		}
		for _, q := range in.Inventory.Questions {
			slices.Reverse(q.Clauses)
		}
		reverseRulings(&in.Inventory)
	}
}

func TestRulingAnswerReconciliation(t *testing.T) {
	for _, name := range []string{"both_oppose", "neither_opposes", "stale_twin", "malformed_twin", "independent_opposition", "local_ambiguity"} {
		t.Run(name, func(t *testing.T) {
			in, r := mixedRulingFixture()
			qs := in.Inventory.Questions
			cites := timestampCitations()[:1]
			var local map[string]Reason
			switch name {
			case "stale_twin", "malformed_twin":
				qs[0].Clauses[0].Meaning.Answer = "erase"
				twin := qs[0].Clauses[0]
				if name == "stale_twin" {
					twin.Citation.Revision = artifact
					local = map[string]Reason{"D89": {"comparison_citation", keep}}
				} else {
					twin.Meaning.Answer = "invalid"
					local = map[string]Reason{"D89": {"clause_meaning", keep}}
				}
				qs[0].Clauses = append(qs[0].Clauses, twin)
			case "neither_opposes":
				qs[0].Clauses[0].Meaning.Answer = "erase"
			case "local_ambiguity":
				other := qs[0].Clauses[0]
				other.Meaning.Answer = "erase"
				qs[0].Clauses = append(qs[0].Clauses, other)
			default:
				qs[3].Clauses[0].Meaning.Answer = "erase"
			}
			if name == "independent_opposition" {
				cites = timestampCitations()
				other := cites[1]
				r.Paths[db].Clauses[eraseID] = &Conclusion{State: Governing, Citation: &other}
				qs[0].Required = append(qs[0].Required, eraseID)
				qs[0].Clauses = append(qs[0].Clauses, clauseFact{other, rulingAnswer{"timestamp", []string{"erase", "keep"}, "erase"}})
			}
			checkTimestampReadings(t, in, r, cites, Reason{"ambiguous_answer", keep}, name == "independent_opposition", false, local)
		})
	}
}

func TestRulingRestrictionReconciliation(t *testing.T) {
	for _, kind := range []string{"condition", "exception"} {
		for _, mode := range []string{
			"disputed", "cross_question", "cross_alternatives", "consistent", "reordered",
			"independent_opposition", "missing_answer", "missing_with_opposition",
			"missing_limit", "missing_limit_stale", "missing_limit_opposition",
			"same_answer", "malformed", "unrelated", "split", "scope_miss",
		} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				in, r := mixedRulingFixture()
				const id = "ADR-002.limit"
				literal, allowed, excluded := "Only src/**", "src/**", "tools/**"
				if kind == "exception" {
					literal, allowed, excluded = "Except src/**", "tools/**", "src/**"
				}
				cite := Citation{"ADR-002", id, "policy/log/002-legacy.md", exampleCommit, []string{"Decision"}, literal, Span{23, 23}}
				r.Report.Clauses = map[string]Clause{id: {ID: id, Kind: kind, Qualifies: []string{keep}}}
				v := r.Paths[db]
				v.Clauses[keep].Dependencies = []string{id}
				v.Clauses[id] = &Conclusion{Citation: &cite, State: Governing}
				for _, i := range []int{0, 3} {
					scope := scopeFact{rulingPassage{0, len(literal), Span{23, 23}, literal}, "paths", []string{allowed}}
					in.Inventory.Questions[i].Restrictions = []restrictionFact{{cite, scope}}
				}
				var gap Reason
				switch mode {
				case "reordered":
					in.Inventory.Questions[0].Restrictions[0].Scope.Globs = []string{allowed, "cmd/**"}
					in.Inventory.Questions[3].Restrictions[0].Scope.Globs = []string{"cmd/**", allowed}
				case "disputed", "cross_question", "cross_alternatives", "independent_opposition", "missing_answer", "missing_with_opposition":
					in.Inventory.Questions[3].Restrictions[0].Scope.Globs[0] = excluded
					gap = Reason{"ambiguous_restriction", id}
				}
				cites := []Citation{timestampCitations()[0], cite}
				var local map[string]Reason
				first, q := &in.Inventory.Questions[0], &in.Inventory.Questions[3]
				switch mode {
				case "missing_limit", "missing_limit_stale", "missing_limit_opposition":
					first.Clauses[0].Meaning.Answer = "erase"
					first.Restrictions = nil
					gap = Reason{"ambiguous_answer", keep}
					local = map[string]Reason{"D89": {"missing_restriction", id}}
					if mode == "missing_limit_stale" {
						stale := first.Clauses[0]
						stale.Citation.Revision = artifact
						q.Clauses = append(q.Clauses, stale)
						local["D90"] = Reason{"comparison_citation", keep}
					}
				case "same_answer":
					first.Restrictions = nil
					local = map[string]Reason{"D89": {"missing_restriction", id}}
				case "malformed":
					first.Clauses[0].Meaning.Answer = "invalid"
					first.Restrictions = nil
					local = map[string]Reason{"D89": {"clause_meaning", keep}}
				case "unrelated":
					other := *first
					other.Path = "src/other.go"
					other.Clauses = slices.Clone(first.Clauses)
					other.Clauses[0].Meaning.Answer = "erase"
					other.Restrictions = nil
					in.Inventory.Questions = append(in.Inventory.Questions, other)
				case "split":
					// The answer and its qualifier must come from one delivery.
					first.Restrictions, q.Clauses = nil, nil
					local = map[string]Reason{"D89": {"missing_restriction", id}, "D90": {"missing_answer", keep}}
				case "scope_miss":
					first.Restrictions[0].Scope.Globs[0] = excluded
					q.Restrictions[0].Scope.Globs[0] = excluded
				case "cross_question":
					q.Question, q.Clauses[0].Meaning.Question, in.Inventory.Claims[4].Meaning.Question = "other", "other", "other"
					// The same qualifier has a consistent reading on another path.
					const next = "src/queue.go"
					r.Paths[next] = v
					other := in.Inventory.Questions[0]
					other.Path = next
					in.Inventory.Questions = append(in.Inventory.Questions, other)
					for range 2 {
						rows := projectRulings(in, []string{"D89"}, r)
						c := rows[1].Claims[0]
						if len(c.Incomplete) != 0 || !maps.Equal(c.Conflict, ReasonSet{{"ruling_opposition", keep}: {}}) || !reflect.DeepEqual(c.ADRs, cites) {
							t.Fatalf("docs/rulings.md: qualifier dispute crossed paths: %+v", c)
						}
						reverseRulings(&in.Inventory)
					}
					delete(r.Paths, next)
				case "cross_alternatives":
					alts := []string{"keep", "archive"}
					q.Alternatives, q.Clauses[0].Meaning.Alternatives, in.Inventory.Claims[4].Meaning.Alternatives = alts, alts, alts
					local = map[string]Reason{"D89": {"ambiguous_question", "timestamp"}, "D90": {"ambiguous_question", "timestamp"}}
				}
				missing := mode == "missing_answer" || mode == "missing_with_opposition"
				if missing {
					q.Clauses = nil
					local = map[string]Reason{"D90": {"missing_answer", keep}}
				}
				independent := mode == "independent_opposition" || mode == "missing_with_opposition" || mode == "missing_limit_opposition"
				if independent {
					other := timestampCitations()[1]
					v.Clauses[eraseID] = &Conclusion{State: Governing, Citation: &other}
					q := &in.Inventory.Questions[0]
					q.Required = append(q.Required, eraseID)
					q.Clauses = append(q.Clauses, clauseFact{other, rulingAnswer{"timestamp", []string{"erase", "keep"}, "erase"}})
					cites = append(cites, other)
				}
				peerOnly := mode == "split" || mode == "scope_miss"
				checkTimestampReadings(t, in, r, cites, gap, independent, peerOnly, local)
			})
		}
	}
}

func TestRulingChoiceReconciliation(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		edit         func(*placementProof)
	}{
		{"no_choice", "unexpected_selection", func(p *placementProof) { p.Choice.Options = nil }},
		{"excludes_C", "unknown_option", func(p *placementProof) { p.Choice.Options = []string{"A", "B"} }},
		{"includes_C", "", func(p *placementProof) { p.Choice.Options = []string{"A", "C"} }},
		{"literal", "selection_disagreement", func(p *placementProof) {
			p.Choice.Selections = []rulingPassage{{63, 67, Span{4, 4}, "Keep"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := rulingFixture()
			_, rival := blockFixture()
			tc.edit(&rival)
			v := &in.Inventory
			v.Placements = append(v.Placements, rival)
			gaps := []Reason{{"choice_mismatch", "D89"}}
			if tc.reason != "" {
				gaps = append(gaps, Reason{tc.reason, "D89"})
			}
			for range 2 {
				wantRulingLead(t, projectRulings(in, []string{"D89"}, rulingView(db)), gaps...)
				reverseRulings(v)
			}
		})
	}
	t.Run("selection_span", func(t *testing.T) {
		const body = "## Constraints (Captain D89 C, 2026-12-11)\nScope: src/**\nC or C.\n"
		in := rulingFixture()
		in.Inventory = issueBlock(body, blockIssue, "r3", "placed", "D89", "C", rulingAnswer{"records", []string{"retain", "delete"}, "retain"})
		v := &in.Inventory
		a, b := v.Placements[0], v.Placements[0]
		a.Choice.Selections = []rulingPassage{{57, 58, Span{3, 3}, "C"}}
		b.Choice.Selections = []rulingPassage{{62, 63, Span{3, 3}, "C"}}
		v.Placements = []placementProof{a, b}
		for range 2 {
			wantRulingLead(t, projectRulings(in, []string{"D89"}, rulingView(db)), Reason{"choice_mismatch", "D89"})
			reverseRulings(v)
		}
	})
	for _, tc := range []struct {
		name string
		edit func(*placementProof)
	}{
		{"repository", func(p *placementProof) { p.Repo.RepoID = "43" }},
		{"issue", func(p *placementProof) { p.Issue = toolsIssue }},
		{"revision", func(p *placementProof) { p.Revision = "r4" }},
		{"occurrence", func(p *placementProof) { p.Passage.End++ }},
		{"event", func(p *placementProof) { p.Event.ID = "old" }},
		{"unverified", func(p *placementProof) { p.Verified = false }},
		{"partial", func(p *placementProof) { p.Choice.Complete = false }},
		{"repeated_option", func(p *placementProof) { p.Choice.Options = []string{"C", "B", "C"} }},
		{"redelivery", func(p *placementProof) {
			p.Choice.Options = []string{"C", "B"}
			p.Event.At = p.Event.At.In(time.FixedZone("east", 3600))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := rulingFixture()
			_, rival := blockFixture()
			rival.Choice.Options = nil
			tc.edit(&rival)
			if tc.name == "occurrence" {
				// Even the same edit can be attested for distinct ranges.
				in.Inventory.Bodies[0].LastChange[rival.Passage] = "placed"
			}
			in.Inventory.Placements = append(in.Inventory.Placements, rival)
			for range 2 {
				wantCaptainRow(t, in)
				reverseRulings(&in.Inventory)
			}
			if tc.name == "redelivery" && !slices.Equal(rival.Choice.Options, []string{"C", "B"}) {
				t.Fatal("reordered provider options")
			}
		})
	}
}

func splitTimestamp(v *rulingInventory, erase Citation) {
	for _, i := range []int{0, 4} {
		f := &v.Claims[i]
		q := &v.Questions[0]
		alts := []string{"erase", "redact"}
		if i == 4 {
			q = &v.Questions[3]
			alts = []string{"keep", "archive"}
		} else {
			q.Required = []string{eraseID}
			q.Clauses = []clauseFact{{Citation: erase}}
		}
		f.Meaning.Alternatives = slices.Clone(alts)
		q.Alternatives = slices.Clone(alts)
		q.Clauses[0].Meaning = rulingAnswer{"timestamp", alts, f.Meaning.Answer}
	}
}

func TestRulingQuestionCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name         string
		third, peers bool
	}{
		{"separate", false, false}, {"peers", false, true},
		{"compatible_opposition", true, false}, {"compatible_peers", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, r := mixedRulings(tc.third)
			v, view := &in.Inventory, r.Paths[db]
			erase := timestampCitations()[1]
			view.Clauses[eraseID] = &Conclusion{State: Governing, Citation: &erase}
			selected := [][]string{{"D89"}, {"D90"}, {"D90", "D89"}}
			if tc.third {
				// D89 and D90 still oppose each other on erase/keep.
				// D92 uses keep/archive and cannot settle that dispute.
				q := &v.Questions[0]
				q.Required = []string{eraseID}
				q.Clauses = []clauseFact{{erase, rulingAnswer{"timestamp", []string{"erase", "keep"}, "erase"}}}
				selected = append(selected, []string{"D92"}, []string{"D92", "D90", "D89"})
			} else {
				splitTimestamp(v, erase)
			}
			if tc.peers {
				for _, i := range []int{0, 3} {
					v.Questions[i].Required, v.Questions[i].Clauses = []string{}, nil
				}
			}
			if tc.third {
				view.Clauses[pack].State = Withheld
				view.Clauses[pack].gap("unavailable_dependency", formatID)
				q := &v.Questions[3]
				q.Required = append(q.Required, pack)
			}
			for range 2 {
				for _, ids := range selected {
					rows := projectRulings(in, ids, r)
					if len(rows) != len(ids) {
						t.Fatalf("lost decisions %v: %+v", ids, rows)
					}
					for _, row := range rows {
						checkQuestionGroup(t, row, tc.third, tc.peers)
					}
				}
				for _, q := range v.Questions {
					slices.Reverse(q.Required)
					slices.Reverse(q.Clauses)
				}
				reverseRulings(v)
			}
		})
	}
}

func checkQuestionGroup(t *testing.T, row Ruling, third, peers bool) {
	t.Helper()
	gaps := ReasonSet{{"ambiguous_question", "timestamp"}: {}}
	var conflicts ReasonSet
	var cites []Citation
	var rivals []RulingCitation
	if third && row.Decision != "D92" {
		first, second := peerCitations()
		opponent, other := keep, second
		if row.Decision == "D90" {
			opponent, other = eraseID, first
			gaps[Reason{"withheld_clause", pack}] = struct{}{}
			gaps[Reason{"unavailable_dependency", formatID}] = struct{}{}
		}
		if peers {
			conflicts = ReasonSet{{"peer_opposition", other.Event}: {}}
			rivals = []RulingCitation{other}
		} else {
			cites = timestampCitations()
			conflicts = ReasonSet{{"adr_disagreement", "timestamp"}: {}, {"ruling_opposition", opponent}: {}}
		}
	} else if !peers && !third {
		cites = timestampCitations()[:1]
		if row.Decision == "D89" {
			cites = timestampCitations()[1:]
		}
	}
	c := row.Claims[0]
	if row.Citation == nil || c.Effective || !c.InScope || !maps.Equal(c.Incomplete, gaps) || !maps.Equal(c.Conflict, conflicts) ||
		!reflect.DeepEqual(c.ADRs, cites) || !reflect.DeepEqual(c.Peers, rivals) {
		t.Fatalf("%s timestamp effective=%t gaps=%v conflicts=%v citations=%v peers=%v", row.Decision, c.Effective, c.Incomplete, c.Conflict, c.ADRs, c.Peers)
	}
	if row.Decision == "D89" && (!row.Claims[1].Effective || !maps.Equal(row.Claims[2].Conflict, ReasonSet{{"peer_opposition", "second"}: {}}) ||
		!maps.Equal(row.Claims[3].Incomplete, ReasonSet{{"missing_comparison", "first"}: {}})) {
		t.Fatalf("independent retention, color or logs changed: %+v", row)
	}
}

func TestRulingAttestations(t *testing.T) {
	t.Run("unproven_actor", func(t *testing.T) {
		in := rulingFixture()
		_, rival := blockFixture()
		rival.Event.Actor.ID++
		rival.Event.TimeProven = false
		in.Inventory.Placements = append(in.Inventory.Placements, rival)
		for range 2 {
			wantRulingLead(t, projectRulings(in, []string{"D89"}, rulingView(db)), Reason{"attribution_mismatch", "D89"})
			reverseRulings(&in.Inventory)
		}
	})
	t.Run("unproven_instant", func(t *testing.T) {
		in := rulingFixture()
		_, other := blockFixture()
		other.Event.TimeProven = false
		other.Event.At = other.Event.At.Add(time.Minute)
		in.Inventory.Placements = append(in.Inventory.Placements, other)
		for range 2 {
			wantCaptainRow(t, in)
			reverseRulings(&in.Inventory)
		}
	})
	t.Run("initial_lead", func(t *testing.T) {
		in := rulingFixture()
		_, first := blockFixture()
		first.Event.TimeProven = false
		_, last := blockFixture()
		last.Event.At = last.Event.At.Add(time.Minute)
		in.Inventory.Placements = []placementProof{first, in.Inventory.Placements[0], last}
		wantRulingLead(t, projectRulings(in, []string{"D89"}, rulingView(db)), Reason{"attribution_mismatch", "D89"})
	})
	t.Run("intervening_lead", func(t *testing.T) {
		in := rulingFixture()
		_, other := blockFixture()
		other.Event.TimeProven = false
		_, later := blockFixture()
		later.Event.At = later.Event.At.Add(time.Minute)
		in.Inventory.Placements = append(in.Inventory.Placements, other, later)
		for range 2 {
			wantRulingLead(t, projectRulings(in, []string{"D89"}, rulingView(db)), Reason{"attribution_mismatch", "D89"})
			reverseRulings(&in.Inventory)
		}
	})
	for _, tc := range []struct {
		name, gap string
		edit      func(*placementProof)
	}{
		{"origin", "attribution_mismatch", func(p *placementProof) { p.Event.Revision = "r0"; p.Edits[0].From = "r0" }},
		{"continuity", "history_mismatch", func(p *placementProof) { p.Edits = []placementEdit{{"r1", "r3", true}} }},
		{"rejected_actor", "attribution_mismatch", func(p *placementProof) { p.Event.Actor.ID++; p.Choice.Complete = false }},
		{"rejected_time", "attribution_mismatch", func(p *placementProof) { p.Event.At = p.Event.At.Add(time.Minute); p.Choice.Complete = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := rulingFixture()
			_, rival := blockFixture()
			tc.edit(&rival)
			in.Inventory.Placements = append(in.Inventory.Placements, rival)
			for range 2 {
				wantRulingLead(t, projectRulings(in, []string{"D89"}, rulingView(db)), Reason{tc.gap, "D89"})
				reverseRulings(&in.Inventory)
			}
		})
	}
}

func TestRulingComparisonLocality(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*questionEvidence)
	}{
		{"placement", func(q *questionEvidence) { q.Placement.Event = "other" }},
		{"claim", func(q *questionEvidence) { q.Claim.Start++ }},
		{"path", func(q *questionEvidence) { q.Path = queuePath }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := rulingFixture()
			_, other := claimFixture()
			tc.edit(&other)
			in.Inventory.Questions = append(in.Inventory.Questions, other)
			for range 2 {
				wantCaptainRow(t, in)
				reverseRulings(&in.Inventory)
			}
		})
	}
}
