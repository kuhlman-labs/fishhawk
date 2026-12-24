package adrclause

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionrecord"
)

// Independent as-of evidence for blockFixture, before the handover to 71.
// The approval acts in approvedExample take place days later.
func authorFixture() (pinnedPlacement, captainHistory) {
	pin := claimPin(blockText, "Scope: src/**\nKeep records.\n", 4)
	start := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	change := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	return pin, captainHistory{
		Placement:  rulingLocation{exampleRepository(), blockIssue, "r3", "placed", rulingPassage{6, 77, Span{2, 4}, blockText}},
		Owner:      interval{exampleRepository(), "orchard", start, time.Time{}, true},
		Assignment: interval{exampleRepository(), "orchard", start, change, true},
		Role:       "captain", Holder: forgeUser{"github", "forge.example", 17, true}, Unmarked: true, Complete: true,
	}
}

func wantAuthor(t *testing.T, got, want authorProof) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("docs/rulings.md: basis=%q gaps=%v conflict=%v grant=%+v limits=%v, want %+v", got.Basis, got.Incomplete, got.Conflict, got.Grant, got.Restrictions, want)
	}
}

func TestRulingAuthor(t *testing.T) {
	t.Run("unverified_operator", func(t *testing.T) {
		pin, grant, r := grantView(t, db)
		pin.Event.Actor.Verified = false
		wantAuthor(t, verifyRulingAuthor(pin, db, r, nil, []grantHistory{grant}),
			authorProof{Markers: Markers{Incomplete: ReasonSet{{"actor_verification", "placed"}: {}}}})
	})
	for _, tc := range []struct {
		name, gap string
		edit      func(*pinnedPlacement, *captainHistory)
	}{
		{"predecessor", "", func(*pinnedPlacement, *captainHistory) {}},
		{"actor_unverified", "actor_verification", func(p *pinnedPlacement, _ *captainHistory) { p.Event.Actor.Verified = false }},
		{"actor_provider", "actor_provider", func(p *pinnedPlacement, _ *captainHistory) { p.Event.Actor.Provider = "other" }},
		{"actor_host", "actor_host", func(p *pinnedPlacement, _ *captainHistory) { p.Event.Actor.Host = "other.example" }},
		{"actor_id", "actor_id", func(p *pinnedPlacement, _ *captainHistory) { p.Event.Actor.ID = -1 }},
		{"paired_zero", "actor_id", func(p *pinnedPlacement, h *captainHistory) { p.Event.Actor.ID, h.Holder.ID = 0, 0 }},
		{"paired_provider", "actor_provider", func(p *pinnedPlacement, h *captainHistory) { p.Event.Actor.Provider, h.Holder.Provider = "", "" }},
		{"paired_host", "actor_host", func(p *pinnedPlacement, h *captainHistory) { p.Event.Actor.Host, h.Holder.Host = "", "" }},
		{"paired_unverified", "actor_verification", func(p *pinnedPlacement, h *captainHistory) { p.Event.Actor.Verified, h.Holder.Verified = false, false }},
		{"holder_unverified", "holder_verification", func(_ *pinnedPlacement, h *captainHistory) { h.Holder.Verified = false }},
		{"holder_provider", "holder_provider", func(_ *pinnedPlacement, h *captainHistory) { h.Holder.Provider = "other" }},
		{"holder_host", "holder_host", func(_ *pinnedPlacement, h *captainHistory) { h.Holder.Host = "other.example" }},
		{"holder_id", "holder_id", func(_ *pinnedPlacement, h *captainHistory) { h.Holder.ID = 0 }},
		// A reused login has no representation in forgeUser. Only the immutable ID changes.
		{"same_login", "not_incumbent", func(_ *pinnedPlacement, h *captainHistory) { h.Holder.ID = 18 }},
		{"missing_holder", "holder_verification", func(_ *pinnedPlacement, h *captainHistory) { h.Holder = forgeUser{} }},
		{"marked", "captain_mark", func(_ *pinnedPlacement, h *captainHistory) { h.Unmarked = false }},
		{"approval_role", "captain_role", func(_ *pinnedPlacement, h *captainHistory) { h.Role = "github:captain" }},
		{"workspace", "captain_workspace", func(_ *pinnedPlacement, h *captainHistory) { h.Assignment.Workspace = "other" }},
		{"empty_workspace", "ownership", func(_ *pinnedPlacement, h *captainHistory) { h.Owner.Workspace, h.Assignment.Workspace = "", "" }},
		{"owner_unverified", "ownership", func(_ *pinnedPlacement, h *captainHistory) { h.Owner.Verified = false }},
		{"owner_repository", "ownership", func(_ *pinnedPlacement, h *captainHistory) { h.Owner.Repo.RepoID = "41" }},
		{"owner_unknown", "ownership", func(_ *pinnedPlacement, h *captainHistory) { h.Owner.From = time.Time{} }},
		{"owner_start", "", func(p *pinnedPlacement, h *captainHistory) { h.Owner.From = p.Event.At }},
		{"owner_end", "ownership", func(p *pinnedPlacement, h *captainHistory) { h.Owner.Until = p.Event.At }},
		{"assignment_unverified", "captain_interval", func(_ *pinnedPlacement, h *captainHistory) { h.Assignment.Verified = false }},
		{"assignment_repository", "captain_interval", func(_ *pinnedPlacement, h *captainHistory) { h.Assignment.Repo.RepoID = "43" }},
		{"assignment_unknown", "captain_interval", func(_ *pinnedPlacement, h *captainHistory) { h.Assignment.From = time.Time{} }},
		{"assignment_start", "", func(p *pinnedPlacement, h *captainHistory) { h.Assignment.From = p.Event.At }},
		{"assignment_end", "captain_interval", func(p *pinnedPlacement, h *captainHistory) { h.Assignment.Until = p.Event.At }},
		{"assignment_late", "captain_interval", func(p *pinnedPlacement, h *captainHistory) { h.Assignment.From = p.Event.At.Add(time.Nanosecond) }},
		{"other_placement", "missing_captain", func(_ *pinnedPlacement, h *captainHistory) { h.Placement.Event = "old" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pin, h := authorFixture()
			tc.edit(&pin, &h)
			want := authorProof{Basis: "captain"}
			if tc.gap != "" {
				want = authorProof{}
				want.gap(tc.gap, "placed")
				if !strings.HasPrefix(tc.gap, "actor_") {
					want.gap("missing_grant", "placed")
				}
			}
			wantAuthor(t, verifyRulingAuthor(pin, db, Result{}, []captainHistory{h}, nil), want)
		})
	}
	for _, name := range []string{"handover", "former_editor", "duplicate", "competing", "competing_owner", "incomplete", "missing_roster",
		"unverified", "unverified_rival", "noncovering", "noncovering_rival"} {
		t.Run(name, func(t *testing.T) {
			pin, h := authorFixture()
			other := h
			want := authorProof{Basis: "captain"}
			rows := []captainHistory{h}
			switch name {
			case "handover", "former_editor":
				pin.Event.At = h.Assignment.Until
				pin.Event.ID, other.Placement.Event = "edit", "edit"
				other.Assignment.From, other.Assignment.Until = pin.Event.At, time.Time{}
				other.Holder.ID = 71
				pin.Event.Actor.ID = 71
				if name == "former_editor" {
					pin.Event.Actor.ID = 17
					pin.Event.At = pin.Event.At.Add(time.Second)
					want = authorProof{Markers: Markers{Incomplete: ReasonSet{{"not_incumbent", "edit"}: {}, {"missing_grant", "edit"}: {}}}}
				}
			case "competing", "competing_owner":
				want = authorProof{Markers: Markers{Conflict: ReasonSet{{"competing_captain", "placed"}: {}}}}
				want.gap("missing_grant", "placed")
				if name == "competing" {
					other.Holder.ID = 71
					want.gap("not_incumbent", "placed")
				} else {
					other.Owner.Workspace, other.Assignment.Workspace = "elsewhere", "elsewhere"
				}
			case "unverified", "unverified_rival", "noncovering", "noncovering_rival":
				if strings.HasPrefix(name, "unverified") {
					other.Owner.Verified = false
				} else {
					other.Owner.Until = pin.Event.At
				}
				if strings.HasSuffix(name, "_rival") {
					other.Holder.ID = 71
				}
			case "incomplete":
				other.Complete = false
				want = authorProof{Markers: Markers{Incomplete: ReasonSet{{"incomplete_roster", "placed"}: {}, {"missing_grant", "placed"}: {}}}}
			case "missing_roster":
				want = authorProof{Markers: Markers{Incomplete: ReasonSet{{"missing_captain", "placed"}: {}, {"missing_grant", "placed"}: {}}}}
				rows = nil
			}
			if rows != nil {
				rows = append(rows, other)
			}
			for range 2 {
				wantAuthor(t, verifyRulingAuthor(pin, db, Result{}, rows, nil), want)
				slices.Reverse(rows)
			}
		})
	}
}

// The portable archive retains its inspect rule and residual exclusion.
// Only this private copy contains the three additional clauses.
func grantFixture(t *testing.T) (map[string][]byte, *exampleProvider, grantHistory) {
	t.Helper()
	files, p := readExample(t), approvedExample(t)
	files[toolsPath] = append(files[toolsPath], []byte(`- Operator 17 in orchard may record Captain rulings for repository 42 on issue 301 under src/*.go.
  - Only src/d*
  - Except src/draft.go
`)...)
	replaceFile(t, files, toolsFile, `"scope": ["tools/**"]`, `"scope": ["tools/**", "src/**"]`)
	replaceFile(t, files, toolsFile, `"clauses": [`, `"clauses": [
    {"id":"ADR-004.record","kind":"rule","paths":["src/**"],"heading_path":["Decision"],
     "quote":"- Operator 17 in orchard may record Captain rulings for repository 42 on issue 301 under src/*.go.","qualifies":[]},
    {"id":"ADR-004.only","kind":"condition","paths":["src/**"],"heading_path":["Decision"],
     "quote":"  - Only src/d*","qualifies":["ADR-004.record"]},
    {"id":"ADR-004.except","kind":"exception","paths":["src/**"],"heading_path":["Decision"],
     "quote":"  - Except src/draft.go","qualifies":["ADR-004.record"]},`)
	replaceProof(p, "ADR-004", files[toolsPath], files[toolsFile])
	p.Issues[blockIssue] = issueEvidence{exampleRepository(), true}
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	return files, p, grantHistory{
		Placement:  rulingLocation{exampleRepository(), blockIssue, "r3", "placed", rulingPassage{6, 77, Span{2, 4}, blockText}},
		Owner:      interval{exampleRepository(), "orchard", day, time.Time{}, true},
		BindingKey: BindingKey{exampleRepository(), "ADR-004", toolsIssue, fixtureRegionHash(files[toolsPath])},
		RatifiedAt: day.Add(time.Hour), From: day.Add(2 * time.Hour), Complete: true,
		Recipient: forgeUser{"github", "forge.example", 17, true}, Purpose: "record_captain_rulings", Workspace: "orchard", TargetIssue: blockIssue,
		Citation: Citation{"ADR-004", recordGrant, toolsPath, exampleCommit, []string{"Decision"},
			"- Operator 17 in orchard may record Captain rulings for repository 42 on issue 301 under src/*.go.", Span{22, 22}},
		Scope: scopeFact{rulingPassage{89, 97, Span{22, 22}, "src/*.go"}, "paths", []string{"src/*.go"}},
		Restrictions: []restrictionFact{
			{Citation{"ADR-004", recordCondition, toolsPath, exampleCommit, []string{"Decision"}, "  - Only src/d*", Span{23, 23}},
				scopeFact{rulingPassage{9, 15, Span{23, 23}, "src/d*"}, "paths", []string{"src/d*"}}},
			{Citation{"ADR-004", recordException, toolsPath, exampleCommit, []string{"Decision"}, "  - Except src/draft.go", Span{24, 24}},
				scopeFact{rulingPassage{11, 23, Span{24, 24}, "src/draft.go"}, "paths", []string{"src/draft.go"}}},
		},
	}
}

func grantView(t *testing.T, path string) (pinnedPlacement, grantHistory, Result) {
	t.Helper()
	pin, _ := authorFixture()
	files, p, g := grantFixture(t)
	return pin, g, runCheck(t, &recordingFetcher{files: files}, p, exampleCommit, path)
}

func grantWant() authorProof {
	return authorProof{Basis: "operator", Grant: &Citation{"ADR-004", recordGrant, toolsPath, exampleCommit, []string{"Decision"},
		"- Operator 17 in orchard may record Captain rulings for repository 42 on issue 301 under src/*.go.", Span{22, 22}},
		Restrictions: []Citation{
			{"ADR-004", recordException, toolsPath, exampleCommit, []string{"Decision"}, "  - Except src/draft.go", Span{24, 24}},
			{"ADR-004", recordCondition, toolsPath, exampleCommit, []string{"Decision"}, "  - Only src/d*", Span{23, 23}},
		},
	}
}

func TestRulingGrant(t *testing.T) {
	for _, tc := range []struct {
		name, path, gap string
	}{
		{"satisfied_condition", db, ""},
		{"inapplicable_exception", "src/data.go", ""},
		{"unsatisfied_condition", "src/queue.go", "grant_restricted"},
		{"applicable_exception", "src/draft.go", "grant_restricted"},
		{"missing_condition", db, "grant_restricted"},
		{"missing_exception", db, "grant_restricted"},
		{"literal_miss", "src/data.txt", "grant_scope"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pin, g, r := grantView(t, tc.path)
			want := grantWant()
			if tc.gap != "" {
				want.Basis, want.Grant = "", nil
				want.gap(tc.gap, recordGrant)
				want.gap("missing_captain", "placed")
			}
			switch tc.name {
			case "literal_miss":
				want.Restrictions = nil
			case "missing_condition":
				g.Restrictions = g.Restrictions[1:]
				want.gap("missing_restriction", recordCondition)
			case "missing_exception":
				g.Restrictions = g.Restrictions[:1]
				want.gap("missing_restriction", recordException)
			}
			wantAuthor(t, verifyRulingAuthor(pin, tc.path, r, nil, []grantHistory{g}), want)
		})
	}
	testGrantHistory(t)
	testCurrentGrant(t)
}

func testGrantHistory(t *testing.T) {
	for _, tc := range []struct {
		name, gap string
		edit      func(*grantHistory, time.Time)
	}{
		{"no_ratification", "grant_ratification", func(g *grantHistory, _ time.Time) { g.RatifiedAt = time.Time{} }},
		{"later_ratification", "grant_ratification", func(g *grantHistory, at time.Time) { g.RatifiedAt = at.Add(time.Nanosecond) }},
		{"ratified_at_act", "", func(g *grantHistory, at time.Time) { g.RatifiedAt = at }},
		{"no_start", "grant_start", func(g *grantHistory, _ time.Time) { g.From = time.Time{} }},
		{"late_start", "grant_start", func(g *grantHistory, at time.Time) { g.From = at.Add(time.Nanosecond) }},
		{"effective_start", "", func(g *grantHistory, at time.Time) { g.From = at }},
		{"expiry", "grant_expired", func(g *grantHistory, at time.Time) { g.Until = at }},
		{"later_expiry", "", func(g *grantHistory, at time.Time) { g.Until = at.Add(time.Nanosecond) }},
		{"revocation", "grant_withdrawn", func(g *grantHistory, at time.Time) { g.Withdrawn = at }},
		{"later_revocation", "", func(g *grantHistory, at time.Time) { g.Withdrawn = at.Add(time.Second) }},
		{"partial", "incomplete_grant_history", func(g *grantHistory, _ time.Time) { g.Complete = false }},
		{"recipient_unverified", "recipient_verification", func(g *grantHistory, _ time.Time) { g.Recipient.Verified = false }},
		{"recipient_provider", "recipient_provider", func(g *grantHistory, _ time.Time) { g.Recipient.Provider = "other" }},
		{"recipient_host", "recipient_host", func(g *grantHistory, _ time.Time) { g.Recipient.Host = "other.example" }},
		{"recipient_id", "recipient_id", func(g *grantHistory, _ time.Time) { g.Recipient.ID = 0 }},
		{"other_recipient", "grant_recipient", func(g *grantHistory, _ time.Time) { g.Recipient.ID = 71 }},
		{"generic_delegation", "grant_purpose", func(g *grantHistory, _ time.Time) { g.Purpose = "operate" }},
		{"owner", "ownership", func(g *grantHistory, at time.Time) { g.Owner.Until = at }},
		{"workspace", "grant_workspace", func(g *grantHistory, _ time.Time) { g.Workspace = "other" }},
		{"repository", "grant_repository", func(g *grantHistory, _ time.Time) { g.RepoID = "43" }},
		{"target", "grant_target", func(g *grantHistory, _ time.Time) { g.TargetIssue = batchIssue }},
		{"source", "grant_source", func(g *grantHistory, _ time.Time) { g.Issue = batchIssue }},
		{"region", "grant_region", func(g *grantHistory, _ time.Time) { g.RegionSHA256 = strings.Repeat("f", 64) }},
		{"quote", "grant_citation", func(g *grantHistory, _ time.Time) { g.Citation.Quote += " " }},
		{"revision", "grant_citation", func(g *grantHistory, _ time.Time) { g.Citation.Revision = artifact }},
		{"scope_passage", "scope_passage", func(g *grantHistory, _ time.Time) { g.Scope.Passage.Start++ }},
		{"scope_unknown", "missing_scope", func(g *grantHistory, _ time.Time) { g.Scope = scopeFact{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pin, g, r := grantView(t, db)
			tc.edit(&g, pin.Event.At)
			want := grantWant()
			if tc.gap != "" {
				want = authorProof{}
				want.gap(tc.gap, recordGrant)
			}
			wantAuthor(t, verifyRulingGrant(pin, db, r, []grantHistory{g}), want)
		})
	}

	for _, name := range []string{"duplicate", "reordered_scope", "reordered_restriction", "reordered_limits", "unrelated_limit", "partial_limits", "unrelated", "different_event", "incomplete_twin", "competing_start", "competing_expiry", "competing_withdrawal", "competing_ratification", "competing_workspace", "competing_scope", "competing_limit", "competing_passage", "competing_kind", "unrelated_copy"} {
		t.Run(name, func(t *testing.T) {
			pin, g, r := grantView(t, db)
			_, _, other := grantFixture(t)
			want := grantWant()
			if strings.HasPrefix(name, "competing_") {
				want = authorProof{Restrictions: want.Restrictions, Markers: Markers{Conflict: ReasonSet{{"competing_grant", recordGrant}: {}}}}
			}
			switch name {
			case "duplicate":
				other.From = other.From.In(time.FixedZone("east", 3600))
			case "reordered_scope":
				g.Scope.Globs = []string{"src/*.go", "cmd/**"}
				other.Scope.Globs = []string{"cmd/**", "src/*.go"}
			case "reordered_restriction":
				g.Restrictions[0].Scope.Globs = []string{"src/d*", "cmd/**"}
				other.Restrictions[0].Scope.Globs = []string{"cmd/**", "src/d*"}
			case "reordered_limits":
				slices.Reverse(other.Restrictions)
				other.Restrictions = append(other.Restrictions, other.Restrictions[0])
			case "unrelated_limit":
				other.Restrictions = append(other.Restrictions, restrictionFact{Citation: Citation{ClauseID: offline}})
			case "partial_limits", "unrelated_copy":
				if name == "unrelated_copy" {
					other.Restrictions[0].Citation.ClauseID = offline
				} else {
					other.Restrictions = other.Restrictions[1:]
				}
				want.Grant, want.Basis = nil, ""
				want.Conflict = ReasonSet{{"competing_grant", recordGrant}: {}}
				want.gap("grant_restricted", recordGrant)
				want.gap("missing_restriction", recordCondition)
			case "unrelated":
				other.Citation.ClauseID = "ADR-001.unrelated"
			case "different_event":
				other.Placement.Event = "earlier"
				other.Complete = false
			case "incomplete_twin":
				other.Complete = false
				want.Grant, want.Basis = nil, ""
				want.gap("incomplete_grant_history", recordGrant)
			case "competing_start":
				other.From = pin.Event.At
			case "competing_expiry":
				other.Until = pin.Event.At.Add(time.Hour)
			case "competing_withdrawal":
				other.Withdrawn = pin.Event.At.Add(time.Hour)
			case "competing_ratification":
				other.RatifiedAt = other.From
			case "competing_workspace":
				other.Owner.Workspace, other.Workspace = "elsewhere", "elsewhere"
			case "competing_passage":
				other.Scope.Passage = rulingPassage{89, 93, Span{22, 22}, "src/"}
			case "competing_kind":
				other.Scope.Kind = "issue"
				want.gap("ambiguous_scope", recordGrant)
			case "competing_scope":
				other.Scope.Globs = []string{"src/**"}
			case "competing_limit":
				other.Restrictions[0].Scope.Globs = []string{"src/db.go"}
			}
			rows := []grantHistory{g, other}
			for range 2 {
				wantAuthor(t, verifyRulingGrant(pin, db, r, rows), want)
				slices.Reverse(rows)
			}
		})
	}
}

// Change one field of the settled rule view at the verifier boundary. For
// example a lost approval must fail even with a still-Governing conclusion.
func testCurrentGrant(t *testing.T) {
	for _, tc := range []struct{ name, gap string }{
		{"absent_record", "grant_record"},
		{"not_accepted", "grant_record"},
		{"not_manual", "grant_approval"},
		{"no_declaration", "grant_declaration"},
		{"wrong_exact_member", "grant_member"},
		{"member_class", "grant_member"},
		{"changed_bytes", "grant_member"},
		{"invalid_statement", "grant_member"},
		{"competing_approvals", ""},
		{"unrelated_approved_clause", "grant_clause"},
		{"wrong_kind", "grant_clause"},
		{"missing_view", "grant_path"},
		{"off_path", "grant_path"},
		{"absent_clause", "missing_grant_clause"},
		{"withheld", "grant_not_governing"},
		{"inactive", "grant_not_governing"},
		{"displaced", "grant_not_governing"},
		{"no_citation", "grant_citation"},
		{"clause", "grant_citation"},
		{"wrong_event", "missing_grant"},
		{"absent_history", "missing_grant"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pin, g, r := grantView(t, db)
			rec, a := r.Archive.Records["ADR-004"], r.Authority["ADR-004"]
			view := r.Paths[db]
			c := view.Clauses[recordGrant]
			want := authorProof{}
			cause := recordGrant
			switch tc.name {
			case "absent_record":
				delete(r.Archive.Records, "ADR-004")
			case "not_accepted":
				rec.Status = decisionrecord.StatusProposed
			case "not_manual":
				a.Manual = false
			case "no_declaration":
				rec.Declaration = nil
			case "wrong_exact_member":
				a.Live = exactTools()
			case "member_class":
				for digest := range a.Live {
					a.Live[digest] = Competitor
				}
			case "changed_bytes":
				rec.Declaration.Raw = append(rec.Declaration.Raw, ' ')
			case "invalid_statement":
				// Even an Exact entry at the digest of the failed encoding cannot help.
				g.RegionSHA256, rec.RegionSHA256 = "", ""
				a.Live = map[string]UseClass{"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855": Exact}
			case "competing_approvals":
				a.Live[toolsDigest] = Competitor
				a.Conflict = ReasonSet{{"competing_approval", toolsDigest}: {}}
				want.Conflict = ReasonSet{{"competing_approval", toolsDigest}: {}}
				want.Restrictions = grantWant().Restrictions
			case "unrelated_approved_clause":
				g.Citation = Citation{"ADR-002", keep, "policy/log/002-legacy.md", exampleCommit, []string{"Decision"}, "- Keep the original timestamp.", Span{22, 22}}
				g.Scope = scopeFact{Kind: "issue", Passage: rulingPassage{0, 30, Span{22, 22}, "- Keep the original timestamp."}}
				cause = keep
			case "wrong_kind":
				d := r.Report.Clauses[recordGrant]
				d.Kind = "condition"
				r.Report.Clauses[recordGrant] = d
			case "missing_view":
				delete(r.Paths, db)
			case "off_path":
				view.Accounts["ADR-004"] = Residual
			case "absent_clause":
				delete(view.Clauses, recordGrant)
			case "withheld":
				c.State = Withheld
				c.gap("unresolved_to", pack)
				want.gap("unresolved_to", pack)
			case "inactive":
				c.State = Inactive
			case "displaced":
				c.State = Displaced
			case "no_citation":
				c.Citation = nil
			case "clause":
				// Use another on-path ID so the downstream lookup still works
				// under a quote-only comparison.
				c.Citation.ClauseID = recordCondition
			case "wrong_event", "absent_history":
				g.Placement.Event = "old"
				cause = "placed"
			}
			r.Authority["ADR-004"] = a
			if tc.gap != "" {
				want.gap(tc.gap, cause)
			}
			rows := []grantHistory{g}
			if tc.name == "absent_history" {
				rows = nil
			}
			wantAuthor(t, verifyRulingGrant(pin, db, r, rows), want)
		})
	}

	t.Run("live_competition", func(t *testing.T) {
		files, p, g := grantFixture(t)
		pin, _ := authorFixture()
		exact := p.Acts[len(p.Acts)-1].Replacement
		competitor := putStatement(p.Catalog, Statement{g.BindingKey, strings.Repeat("c", 64)})
		p.Acts = append(p.Acts, exampleAct("approve", toolsIssue, competitor, "", 3))
		want := authorProof{Markers: Markers{Conflict: ReasonSet{{"competing_approval", exact}: {}, {"competing_approval", competitor}: {}}, Incomplete: ReasonSet{{"grant_approval", recordGrant}: {}}}}
		for range 2 {
			r := runCheck(t, &recordingFetcher{files: files}, p, exampleCommit, db)
			wantAuthor(t, verifyRulingGrant(pin, db, r, []grantHistory{g}), want)
			slices.Reverse(p.Acts)
		}
	})
	t.Run("captain_without_grant", func(t *testing.T) {
		pin, h := authorFixture()
		_, g, r := grantView(t, db)
		g.Complete = false
		wantAuthor(t, verifyRulingAuthor(pin, db, r, []captainHistory{h}, []grantHistory{g}), authorProof{Basis: "captain"})
	})
	t.Run("operator_without_roster", func(t *testing.T) {
		pin, g, r := grantView(t, db)
		_, h := authorFixture()
		h.Complete = false
		wantAuthor(t, verifyRulingAuthor(pin, db, r, []captainHistory{h}, []grantHistory{g}), grantWant())
	})
	t.Run("self_authorization", func(t *testing.T) {
		pin, _, r := grantView(t, db)
		pin.Block.Quote = blockTitle + "\nI grant myself recording authority.\n"
		pin.Block.End = pin.Block.Start + len(pin.Block.Quote)
		pin.Block.Span.End = 3
		wantAuthor(t, verifyRulingAuthor(pin, db, r, nil, nil), authorProof{Markers: Markers{Incomplete: ReasonSet{{"missing_captain", "placed"}: {}, {"missing_grant", "placed"}: {}}}})
	})
}

func TestRulingSharedOwner(t *testing.T) {
	pin, grant, r := grantView(t, db)
	for _, name := range []string{"operator", "captain", "same_owner", "unverified", "noncovering", "unrelated", "unverified_grant", "unrelated_grant"} {
		t.Run(name, func(t *testing.T) {
			_, h := authorFixture()
			h.Owner.Workspace, h.Assignment.Workspace = "elsewhere", "elsewhere"
			h.Holder.ID = 71
			g := grant
			want := grantWant()
			switch name {
			case "operator", "captain":
				want = authorProof{}
				want.gap("ownership", "placed")
				if name == "captain" {
					h.Holder.ID = 17
				} else {
					want.gap("not_incumbent", "placed")
				}
			case "same_owner":
				h.Owner.Workspace, h.Assignment.Workspace = "orchard", "orchard"
			case "unverified":
				h.Owner.Verified = false
			case "noncovering":
				h.Owner.Until = pin.Event.At
			case "unrelated":
				h.Placement.Event = "old"
			case "unverified_grant", "unrelated_grant":
				h.Holder.ID = 17
				want = authorProof{Basis: "captain"}
				if name == "unverified_grant" {
					g.Owner.Verified = false
				} else {
					g.Placement.Event = "old"
				}
			}
			wantAuthor(t, verifyRulingAuthor(pin, db, r, []captainHistory{h}, []grantHistory{g}), want)
		})
	}
	for _, name := range []string{"same_clause_unverified", "same_clause_expired"} {
		t.Run(name, func(t *testing.T) {
			twin := grant
			if name == "same_clause_unverified" {
				twin.Owner.Verified = false
			} else {
				twin.Owner.Until = pin.Event.At
			}
			var rejected authorProof
			rejected.gap("ownership", recordGrant)
			rejected.gap("missing_captain", "placed")
			wantAuthor(t, verifyRulingAuthor(pin, db, r, nil, []grantHistory{twin}), rejected)
			rows := []grantHistory{grant, twin}
			for range 2 {
				wantAuthor(t, verifyRulingAuthor(pin, db, r, nil, rows), grantWant())
				slices.Reverse(rows)
			}
		})
	}
	// Separate clauses can establish authority independently, but their
	// verified covering owners must agree even without a Captain roster.
	for _, name := range []string{"grant_owners", "grant_unverified", "grant_expired", "grant_elsewhere"} {
		t.Run(name, func(t *testing.T) {
			rival := grant
			rival.Citation.ClauseID = "ADR-001.unrelated"
			rival.Owner.Workspace, rival.Workspace = "elsewhere", "elsewhere"
			want := grantWant()
			switch name {
			case "grant_owners":
				want = authorProof{Markers: Markers{Incomplete: ReasonSet{{"missing_captain", "placed"}: {}, {"ownership", "placed"}: {}}}}
			case "grant_unverified":
				rival.Owner.Verified = false
			case "grant_expired":
				rival.Owner.Until = pin.Event.At
			case "grant_elsewhere":
				rival.Placement.Event = "old"
			}
			rows := []grantHistory{grant, rival}
			for range 2 {
				wantAuthor(t, verifyRulingAuthor(pin, db, r, nil, rows), want)
				slices.Reverse(rows)
			}
		})
	}
}
