package adrclause

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
)

func reportReason(p Report, record, claim, field, code string, conflict bool) bool {
	return slices.ContainsFunc(p.Findings, func(f Finding) bool {
		set := f.Incomplete
		if conflict {
			set = f.Conflict
		}
		for reason := range set {
			if f.RecordID == record && f.ClaimID == claim && f.Field == field && f.Detail != "" && reason.Code == code && (claim == "" || reason.CauseID == claim) {
				return true
			}
		}
		return false
	})
}

func wantInvalidChange(t *testing.T, p Report, e Relationship, field, code string, refuted bool) {
	t.Helper()
	if p.Valid || p.RecordValid["ADR-003"] || !p.Invalid[e.ID] || !reportReason(p, "ADR-003", e.ID, field, code, false) {
		t.Errorf("%s lost %s: %v", e.ID, code, p.Findings)
	}
	var want LeadState
	if refuted {
		want = Refuted
	}
	conflict := reportReason(p, "ADR-003", e.ID, "relationships", "relationship_conflict", true)
	if p.EdgeState[e.ID] != want || conflict != refuted {
		t.Errorf("%s want state %q and conflict %t, got %q and %t", e.ID, want, refuted, p.EdgeState[e.ID], conflict)
	}
	if slices.Contains(p.Outgoing[e.From], e) || slices.Contains(p.Incoming[e.To], e) {
		t.Errorf("invalid link published: %+v", e)
	}
	for _, l := range p.LeadsFrom["ADR-003"] {
		if slices.Contains(l.Matches, e) {
			t.Errorf("invalid link explained %s: %+v", l.Kind, e)
		}
	}
}

// Supply just the decoded graph. No reader, selector or declaration parser
// can reject a test input before it reaches the reference checks.
func referenceArchive() Archive {
	return Archive{Index: File{State: Available}, Records: map[string]*Record{
		"ADR-001": {
			Valid: true, Selectors: map[string]Selection{formatID: {Valid: true}},
			Declaration: &Declaration{
				ADRID: "ADR-001",
				Clauses: []Clause{
					{ID: store, Kind: "rule"},
					{ID: online, Kind: "condition", Qualifies: []string{store}},
					{ID: "ADR-001.offline", Kind: "exception", Qualifies: []string{store}},
					{ID: formatID, Kind: "rule"},
				},
				Deviations: []Deviation{{ID: "ADR-001.import", Affected: []string{store}}},
			},
		},
		"ADR-002": {Valid: true, Declaration: &Declaration{
			ADRID: "ADR-002", Clauses: []Clause{{ID: "ADR-002.legacy", Kind: "rule"}},
		}},
		"ADR-003": {Valid: true, Declaration: &Declaration{
			ADRID: "ADR-003", Clauses: []Clause{{ID: "ADR-003.pack", Kind: "rule"}},
			Relationships: []Relationship{
				{"ADR-003.extend", "amends", "ADR-003.pack", store},
				{"ADR-003.encoding", "incorporates", "ADR-003.pack", formatID},
				{"ADR-003.replace", "supersedes", "ADR-003.pack", "ADR-002.legacy"},
			},
		}},
		"ADR-004": {Valid: true},
	}}
}

func TestReferences(t *testing.T) {
	const (
		storeFile  = "policy/log/clauses/001.json"
		legacyFile = "policy/log/clauses/002.json"
		extend     = "ADR-003.extend"
	)
	t.Run("source refutation", func(t *testing.T) {
		testRefutedChange(t, func(t *testing.T, files map[string][]byte, e Relationship, first bool) Archive {
			link := `{"id":"ADR-003.typo","kind":"supersedes","from":"ADR-003.pack","to":"` + e.To + `"}`
			if first {
				replaceFile(t, files, packSidecar, `"relationships": [`, `"relationships": [`+link+",")
			} else {
				replaceFile(t, files, packSidecar, `"to": "ADR-002.legacy"}`, `"to": "ADR-002.legacy"},`+link)
			}
			return loadFiles(t, files)
		})
	})
	t.Run("complete", func(t *testing.T) {
		p := Validate(loadExample(t))
		want := map[string]bool{"ADR-001": true, "ADR-002": true, "ADR-003": true, "ADR-004": true}
		if !p.Valid || !maps.Equal(p.RecordValid, want) || len(p.Clauses) != 8 || len(p.Findings) != 0 || len(p.Outgoing["ADR-003.pack"]) != 3 || len(p.Incoming["ADR-002.legacy"]) != 1 {
			t.Fatalf("incomplete graph %+v", p)
		}
	})
	t.Run("invalid source alone", func(t *testing.T) {
		a := loadExample(t)
		d := a.Records["ADR-003"].Declaration
		e := Relationship{"ADR-003.bad", "supersedes", "ADR-003.missing", "ADR-001.store"}
		d.Relationships = append(d.Relationships, e)
		p := Validate(a)
		wantInvalidChange(t, p, e, "from", "unresolved_from", true)
	})
	t.Run("invalid duplicate alone", func(t *testing.T) {
		a := loadExample(t)
		d := a.Records["ADR-003"].Declaration
		for _, id := range []string{"ADR-003.first", "ADR-003.second"} {
			d.Relationships = append(d.Relationships, Relationship{id, "supersedes", "ADR-003.pack", store})
		}
		p := Validate(a)
		for _, e := range d.Relationships[3:] {
			wantInvalidChange(t, p, e, "relationships", "duplicate_edge", true)
		}
	})
	for _, tc := range []struct {
		name, id, from, code, field string
		refuted                     bool
	}{
		{"missing endpoints", "ADR-003.typo", "ADR-003.missing", "unresolved_from", "from", true},
		{"foreign source", "ADR-003.typo", "ADR-001.store", "unresolved_from", "from", false},
		{"ambiguous claim", "ADR-003.extend", "ADR-003.pack", "duplicate_id", "id", false},
	} {
		t.Run("dangling/"+tc.name, func(t *testing.T) {
			a := loadExample(t)
			d := a.Records["ADR-003"].Declaration
			e := Relationship{tc.id, "supersedes", tc.from, "ADR-004.missing"}
			d.Relationships = append(d.Relationships, e)
			p := Validate(a)
			if !p.Invalid[e.ID] || !reportReason(p, "ADR-003", e.ID, tc.field, tc.code, false) ||
				!reportReason(p, "ADR-003", e.ID, "to", "unresolved_to", false) ||
				(p.EdgeState[e.ID] == Refuted) != tc.refuted ||
				reportReason(p, "ADR-003", e.ID, "relationships", "relationship_conflict", true) != tc.refuted {
				t.Fatalf("wrong dangling classification: %v %v", p.EdgeState, p.Findings)
			}
		})
	}
	for _, tc := range []struct {
		name, file, old, replacement, claim, field, code string
	}{
		{"local from", packSidecar, `"from": "ADR-003.pack"`, `"from": "ADR-003.none"`, extend, "from", "unresolved_from"},
		{"missing record", packSidecar, "ADR-001.store", "ADR-999.store", extend, "to", "unresolved_to"},
		{"unknown remote clause", packSidecar, "ADR-001.store", "ADR-001.none", extend, "to", "unresolved_to"},
		{"non-clause ID", packSidecar, "ADR-001.store", "ADR-001.import", extend, "to", "unresolved_to"},
		{"self", packSidecar, "ADR-001.store", "ADR-003.pack", extend, "to", "self_link"},
		{"duplicate triple", packSidecar, `"relationships": [`, `"relationships": [{"id":"ADR-003.again","kind":"amends","from":"ADR-003.pack","to":"ADR-001.store"},`, extend, "relationships", "duplicate_edge"},
		{"qualifier kind", storeFile, `"qualifies": ["ADR-001.store"]`, `"qualifies": ["ADR-001.offline"]`, online, "qualifies", "unresolved_qualifier"},
		{"missing rule", storeFile, `"qualifies": ["ADR-001.store"]`, `"qualifies": ["ADR-001.none"]`, online, "qualifies", "unresolved_qualifier"},
		{"deviation", storeFile, `"affected": ["ADR-001.store"]`, `"affected": ["ADR-001.none"]`, "ADR-001.import", "affected", "unresolved_deviation"},
		{"selector", storeFile, "When online", "If online", online, "quote", "selector_missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := func(t *testing.T, a Archive) {
				t.Helper()
				p := Validate(a)
				id, _, _ := strings.Cut(tc.claim, ".")
				if p.Valid || p.RecordValid[id] || !p.Invalid[tc.claim] || !reportReason(p, id, tc.claim, tc.field, tc.code, false) {
					t.Fatalf("missing %s for %s: %v", tc.code, tc.claim, p.Findings)
				}
				if !p.RecordValid["ADR-004"] || p.Invalid["ADR-001.format"] || p.Clauses["ADR-001.format"].Kind != "rule" || len(p.Incoming["ADR-001.format"]) != 1 || !a.Records["ADR-001"].Selectors["ADR-001.format"].Valid {
					t.Fatalf("lost independent format or incorporation: %+v", p)
				}
				if tc.claim == extend && (len(p.Outgoing["ADR-003.pack"]) != 2 || len(p.Incoming["ADR-001.store"]) != 0 || len(p.Outgoing["ADR-003.none"]) != 0) {
					t.Fatalf("invalid edge survived: %v", p.Outgoing)
				}
				if tc.code == "duplicate_edge" && (!p.Invalid["ADR-003.again"] || !reportReason(p, id, "ADR-003.again", tc.field, tc.code, false)) {
					t.Fatal("duplicate won by order")
				}
			}
			t.Run("wire", func(t *testing.T) {
				files := readExample(t)
				replaceFile(t, files, tc.file, tc.old, tc.replacement)
				check(t, loadFiles(t, files))
			})
			t.Run("constructed", func(t *testing.T) {
				a := referenceArchive()
				pack := a.Records["ADR-003"].Declaration
				store := a.Records["ADR-001"].Declaration
				switch tc.field {
				case "from":
					pack.Relationships[0].From = "ADR-003.none"
				case "to":
					pack.Relationships[0].To = tc.replacement
				case "relationships":
					duplicate := pack.Relationships[0]
					duplicate.ID = "ADR-003.again"
					pack.Relationships = append(pack.Relationships, duplicate)
				case "qualifies":
					target := "ADR-001.none"
					if tc.name == "qualifier kind" {
						target = "ADR-001.offline"
					}
					store.Clauses[1].Qualifies = []string{target}
				case "affected":
					store.Deviations[0].Affected = []string{"ADR-001.none"}
				case "quote":
					r := a.Records["ADR-001"]
					r.Valid = false
					r.Findings = []Finding{{RecordID: "ADR-001", ClaimID: online, Field: "quote", Detail: "0 literal matches",
						Markers: Markers{Incomplete: ReasonSet{{"selector_missing", online}: {}}}}}
				}
				check(t, a)
			})
		})
	}
	for _, state := range []FileState{Absent, Unreadable} {
		t.Run("target "+string(state), func(t *testing.T) {
			f := &recordingFetcher{files: readExample(t)}
			if state == Absent {
				delete(f.files, legacyFile)
			} else {
				f.fail = legacyFile
			}
			a := Load(t.Context(), repodoc.Resolver{Fetcher: f}, exampleRequest())
			p := Validate(a)
			if p.Valid || p.RecordValid["ADR-003"] || p.RecordValid["ADR-002"] != (state == Absent) || !reportReason(p, "ADR-003", "ADR-003.replace", "to", "unresolved_to", false) || !reportReason(p, "ADR-002", "", "declaration", "declaration_"+string(state), false) || len(p.Incoming["ADR-001.store"]) != 1 {
				t.Fatalf("%s target not localized: %v", state, p.Findings)
			}
			l := wantLead(t, p, "supersedes", "ADR-003", "ADR-002", Supported)
			if !p.Invalid["ADR-003.replace"] || len(p.Incoming["ADR-002.legacy"]) != 0 || len(p.Outgoing["ADR-003.pack"]) != 2 ||
				len(l.Matches) != 0 || !slices.Equal(p.Unexplained, []*Lead{l}) {
				t.Fatalf("%s target explained a change: %+v", state, l)
			}
		})
	}
	t.Run("absent sidecar alone", func(t *testing.T) {
		files := readExample(t)
		delete(files, "policy/log/clauses/004.json")
		p := Validate(loadFiles(t, files))
		if !p.Valid || !p.RecordValid["ADR-004"] || len(p.Invalid) != 0 || !reportReason(p, "ADR-004", "", "declaration", "declaration_absent", false) {
			t.Fatalf("legacy gap: %+v", p)
		}
	})
	t.Run("missing index", func(t *testing.T) {
		p := Validate(loadFiles(t, nil))
		if p.Valid || !reportReason(p, "", "", "index", "index_absent", false) {
			t.Fatalf("index gap: %+v", p)
		}
	})
	t.Run("interrupted archive", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f := &recordingFetcher{files: readExample(t), afterRead: func(n int) {
			if n == 4 {
				cancel() // One full source and declaration, then the next source.
			}
		}}
		a := Load(ctx, repodoc.Resolver{Fetcher: f}, exampleRequest())
		p := Validate(a)
		if p.Valid || !p.RecordValid["ADR-001"] || len(p.RecordValid) != 1 || len(f.reads) != 4 ||
			p.Clauses[store].Kind != "rule" || !reportReason(p, "", "", "archive", "archive_unreadable", false) {
			t.Fatalf("partial archive valid=%t records=%v reads=%d findings=%v", p.Valid, p.RecordValid, len(f.reads), p.Findings)
		}
	})
	t.Run("pinned declaration", func(t *testing.T) {
		files := readExample(t)
		raw := bytes.Clone(files[packSidecar])
		f := &recordingFetcher{files: files, changeAfterRead: packSidecar}
		a := Load(t.Context(), repodoc.Resolver{Fetcher: f}, exampleRequest())
		d := a.Records["ADR-003"].Declaration
		// Distinguish the parsed archive from both the cached bytes and a new fetch.
		edge := Relationship{"ADR-003.replace", "supersedes", "ADR-003.pack", "ADR-002.keep"}
		d.Relationships[2] = edge
		p := Validate(a)
		wantEdge(t, p, edge, Supported)
		if len(f.reads) != 9 || !bytes.Equal(raw, d.Raw) || !bytes.Equal(raw, a.Records["ADR-003"].Sidecar.Raw) ||
			len(p.Incoming["ADR-002.legacy"]) != 0 || !slices.Equal(p.Incoming[edge.To], []Relationship{edge}) {
			t.Fatalf("validation changed inputs or used a different edge: reads=%d incoming=%v", len(f.reads), p.Incoming)
		}
	})
	t.Run("source failure", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, "issue: https", "issue: http")
		p := Validate(loadFiles(t, files))
		if p.Valid || p.RecordValid["ADR-003"] || !reportReason(p, "ADR-003", "", "issue", "invalid_source", false) || !p.RecordValid["ADR-002"] {
			t.Fatalf("source invalidity lost: %+v", p)
		}
	})
	// Exercise the archive boundary independently of the single-file decoder.
	for _, endpoint := range []string{"from", "to"} {
		t.Run("ambiguous "+endpoint, func(t *testing.T) {
			a := loadExample(t)
			d := a.Records["ADR-003"].Declaration
			e := Relationship{"ADR-003.bad", "supersedes", "ADR-003.pack", store}
			d.Relationships = append(d.Relationships, e)
			owner, id := "ADR-003", e.From
			if endpoint == "to" {
				owner, id = "ADR-001", e.To
			}
			c := a.Records[owner].Declaration
			c.Clauses = append(c.Clauses, Clause{ID: id, Kind: "rule"})
			p := Validate(a)
			if !reportReason(p, owner, id, "id", "duplicate_id", false) || p.Clauses[id].ID != "" {
				t.Fatalf("ambiguous endpoint %s survived: %v", id, p.Findings)
			}
			wantInvalidChange(t, p, e, endpoint, "unresolved_"+endpoint, false)
		})
	}
	t.Run("unreferenced collision", func(t *testing.T) {
		a := loadExample(t)
		// No dangling reference can independently invalidate the first owner.
		a.Records["ADR-003"].Declaration.Relationships[0].ID = "ADR-001.import"
		p := Validate(a)
		if p.Valid || p.RecordValid["ADR-001"] || p.RecordValid["ADR-003"] ||
			!reportReason(p, "ADR-003", "ADR-001.import", "id", "duplicate_id", false) ||
			len(p.Incoming["ADR-001.store"]) != 0 || len(p.Outgoing["ADR-003.pack"]) != 2 {
			t.Fatalf("collision failed to invalidate both owners: %v %v", p.RecordValid, p.Findings)
		}
	})
	t.Run("collision across records", func(t *testing.T) {
		a := loadExample(t)
		a.Records["ADR-003"].Declaration.Relationships[0].ID = "ADR-001.store"
		p := Validate(a)
		if p.Valid || p.RecordValid["ADR-001"] || p.RecordValid["ADR-003"] || !p.RecordValid["ADR-002"] ||
			!reportReason(p, "ADR-003", "ADR-001.store", "id", "duplicate_id", false) ||
			!reportReason(p, "ADR-001", online, "qualifies", "unresolved_qualifier", false) ||
			!reportReason(p, "ADR-001", "ADR-001.import", "affected", "unresolved_deviation", false) ||
			len(p.Incoming["ADR-001.store"]) != 0 || len(p.Incoming["ADR-001.format"]) != 1 {
			t.Fatalf("ambiguous store survived or sibling lost: %+v", p)
		}
	})
	for _, name := range []string{"foreign rule", "foreign from", "duplicate clause", "duplicate relationship", "duplicate deviation"} {
		t.Run(name, func(t *testing.T) {
			a := loadExample(t)
			d := a.Records["ADR-001"].Declaration
			claim, field, code := online, "qualifies", "unresolved_qualifier"
			switch name {
			case "foreign rule":
				d.Clauses[1].Qualifies = []string{"ADR-002.keep"}
			case "foreign from":
				a.Records["ADR-003"].Declaration.Relationships[0].From = "ADR-002.keep"
				claim, field, code = extend, "from", "unresolved_from"
			default:
				claim, field, code = "ADR-001.store", "id", "duplicate_id"
				switch name {
				case "duplicate clause":
					d.Clauses = append(d.Clauses, d.Clauses[0])
				case "duplicate relationship":
					d.Relationships = []Relationship{{ID: claim, Kind: "incorporates", From: "ADR-001.format", To: "ADR-002.keep"}}
				case "duplicate deviation":
					d.Deviations[0].ID = claim
				}
			}
			id, _, _ := strings.Cut(claim, ".")
			p := Validate(a)
			if p.Valid || p.RecordValid[id] || !p.Invalid[claim] || !reportReason(p, id, claim, field, code, false) || len(p.Incoming["ADR-001.format"]) != 1 {
				t.Fatalf("missing %s on %s: %v", code, claim, p.Findings)
			}
			if code == "duplicate_id" && (p.Clauses[claim].ID != "" || len(p.Incoming[claim]) != 0 || len(p.Outgoing["ADR-001.format"]) != 0) {
				t.Fatalf("ambiguous ID used: %+v", p)
			}
		})
	}
}
