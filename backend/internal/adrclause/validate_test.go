package adrclause

import (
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

func TestReferences(t *testing.T) {
	const (
		storeFile  = "policy/log/clauses/001.json"
		legacyFile = "policy/log/clauses/002.json"
		extend     = "ADR-003.extend"
		online     = "ADR-001.online"
	)
	t.Run("complete", func(t *testing.T) {
		p := Validate(loadExample(t))
		if !p.Valid || len(p.RecordValid) != 4 || len(p.Clauses) != 8 || len(p.Findings) != 0 || len(p.Outgoing["ADR-003.pack"]) != 3 || len(p.Incoming["ADR-002.legacy"]) != 1 {
			t.Fatalf("incomplete graph %+v", p)
		}
	})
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
			files := readExample(t)
			replaceFile(t, files, tc.file, tc.old, tc.replacement)
			a := loadFiles(t, files)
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
			if tc.code == "duplicate_edge" && !p.Invalid["ADR-003.again"] {
				t.Fatal("duplicate won by order")
			}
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
		})
	}
	t.Run("absent sidecar alone", func(t *testing.T) {
		files := readExample(t)
		delete(files, "policy/log/clauses/004.json")
		p := Validate(loadFiles(t, files))
		if !p.Valid || !p.RecordValid["ADR-004"] || !reportReason(p, "ADR-004", "", "declaration", "declaration_absent", false) {
			t.Fatalf("legacy gap: %+v", p)
		}
	})
	t.Run("missing index", func(t *testing.T) {
		p := Validate(loadFiles(t, nil))
		if p.Valid || !reportReason(p, "", "", "index", "index_absent", false) {
			t.Fatalf("index gap: %+v", p)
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
