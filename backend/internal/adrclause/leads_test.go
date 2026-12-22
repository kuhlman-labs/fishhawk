package adrclause

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

const (
	store    = "ADR-001.store"
	online   = "ADR-001.online"
	formatID = "ADR-001.format"
)

func includes(set ReasonSet, code, cause string) bool { _, ok := set[Reason{code, cause}]; return ok }

func wantLead(t *testing.T, p Report, kind, from, to string, state LeadState) *Lead {
	t.Helper()
	var found *Lead
	for _, l := range p.LeadsFrom[from] {
		if l.Kind == kind && l.To == to && l.From == from {
			if found != nil {
				t.Fatalf("duplicate %s %s -> %s", kind, from, to)
			}
			found = l
		}
	}
	if found == nil || found.State != state || !slices.Contains(p.LeadsTo[to], found) {
		t.Fatalf("want %s %s %s -> %q in both views, got %+v", state, kind, from, to, found)
	}
	return found
}

func wantEdge(t *testing.T, p Report, e Relationship, state LeadState) {
	t.Helper()
	if p.EdgeState[e.ID] != state || slices.Contains(p.Outgoing[e.From], e) != (state == Supported) || slices.Contains(p.Incoming[e.To], e) != (state == Supported) {
		t.Fatalf("%s want %s, got %q in %v / %v", e.ID, state, p.EdgeState[e.ID], p.Outgoing[e.From], p.Incoming[e.To])
	}
	if reportReason(p, clauseOwner(e.ID), e.ID, "relationships", "relationship_conflict", true) != (state != Supported) {
		t.Fatalf("wrong conflict on %s: %v", e.ID, p.Findings)
	}
}

// Plain legacy records isolate each index assertion from D3 and its copies.
func indexFixture(t *testing.T) Archive {
	t.Helper()
	files := readExample(t)
	replaceFile(t, files, packPath, packLine, "")
	replaceFile(t, files, "policy/log/001-store.md", `- **Record metadata.** amends: []; supersedes: []; applies_to: ["src/**"]`, "")
	a := loadFiles(t, files)
	x, y := a.Records["ADR-003"], a.Records["ADR-001"]
	x.Front.Amends, x.Index.Amends = nil, nil
	y.Front.AmendedBy, y.Index.AmendedBy = nil, nil
	return a
}

// Isolate each collector. No other copy or reciprocal link names ADR-004.
func testSingleOrigin(t *testing.T, copyName string) {
	t.Helper()
	for _, tc := range []struct{ kind, field, owner, value string }{
		{"amends", "amends", "ADR-003", "ADR-004"},
		{"amends", "amended_by", "ADR-004", "ADR-003"},
		{"supersedes", "supersedes", "ADR-003", "ADR-004"},
		{"supersedes", "superseded_by", "ADR-004", "ADR-003"},
	} {
		if copyName == "body" && tc.field != tc.kind {
			continue // Bodies have only outgoing fields.
		}
		for _, order := range []string{"forward", "reverse"} {
			t.Run(copyName+"/"+tc.field+"/"+order, func(t *testing.T) {
				files := readExample(t)
				if order == "reverse" {
					reverseIndex(t, files)
				}
				var span Span
				body := ""
				if copyName == "body" {
					span = Span{30, 30}
					body = strings.Replace(`- **Record metadata.** amends: []; supersedes: []; applies_to: []`, tc.field+": []", tc.field+`: ["ADR-004"]`, 1)
				}
				replaceFile(t, files, packPath, packLine, body)
				a := loadFiles(t, files)
				r := a.Records[tc.owner]
				switch copyName {
				case "index":
					*listField(&r.Index, tc.field) = []string{tc.value}
				case "front":
					*listField(&r.Front, tc.field) = []string{tc.value}
				}
				e := Relationship{"ADR-003.extra", tc.kind, "ADR-003.pack", "ADR-004.inspect"}
				d := a.Records["ADR-003"].Declaration
				d.Relationships = append(d.Relationships, e)
				p := Validate(a)
				l := wantLead(t, p, tc.kind, "ADR-003", "ADR-004", Supported)
				wantEdge(t, p, e, Supported)
				if len(l.Origins) != 1 || l.Origins[0].Copy != copyName || l.Origins[0].RecordID != tc.owner ||
					l.Origins[0].Field != tc.field || l.Origins[0].Span != span || !slices.Equal(l.Origins[0].Values, []string{tc.value}) ||
					!slices.Equal(l.Matches, []Relationship{e}) || len(l.Conflict)+len(l.Incomplete) != 0 || slices.Contains(p.Unexplained, l) {
					t.Fatalf("wrong isolated evidence: %+v", l)
				}
			})
		}
	}
}

func TestIndexLeads(t *testing.T) {
	testSingleOrigin(t, "index")
	for _, kind := range []string{"amends", "supersedes"} {
		for _, mode := range []string{"forward", "reverse", "reciprocal", "silent"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				a := indexFixture(t)
				x, y := a.Records["ADR-003"], a.Records["ADR-001"]
				edges := x.Declaration.Relationships
				edges[0].Kind = kind
				reverse := "amended_by"
				if kind == "supersedes" {
					reverse = "superseded_by"
				}
				var origins []string
				if mode == "forward" || mode == "reciprocal" {
					*listField(&x.Index, kind) = append(*listField(&x.Index, kind), "ADR-001")
					origins = append(origins, "ADR-003.index."+kind)
				}
				if mode == "reverse" || mode == "reciprocal" {
					*listField(&y.Index, reverse) = []string{"ADR-003"}
					origins = append(origins, "ADR-001.index."+reverse)
				}
				p := Validate(a)
				if mode == "silent" {
					if len(p.LeadsTo["ADR-001"]) != 0 {
						t.Fatal("declaration invented record lead")
					}
				} else {
					l := wantLead(t, p, kind, "ADR-003", "ADR-001", Supported)
					var got []string
					for _, o := range l.Origins {
						got = append(got, o.RecordID+"."+o.Copy+"."+o.Field)
					}
					slices.Sort(origins)
					slices.Sort(got)
					if !slices.Equal(got, origins) || !slices.Equal(l.Matches, edges[:1]) {
						t.Fatalf("wrong origins or matches %+v", l)
					}
				}
				for _, e := range edges {
					wantEdge(t, p, e, Supported)
				}
				if !p.Valid || len(p.Unexplained) != 0 {
					t.Fatalf("unjustified gap %+v", p)
				}
			})
		}
	}
	for _, tc := range []struct {
		name, kind, field string
		disputed          bool
	}{
		{"contrary kind", "amends", "superseded_by", false}, {"opposite", "amends", "amends", false},
		{"inconsistent kinds", "amends", "superseded_by", true}, {"inconsistent directions", "amends", "amends", true},
		{"supersedes/contrary kind", "supersedes", "amended_by", false}, {"supersedes/opposite", "supersedes", "supersedes", false},
		{"supersedes/inconsistent kinds", "supersedes", "amended_by", true}, {"supersedes/inconsistent directions", "supersedes", "supersedes", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := indexFixture(t)
			x, y := a.Records["ADR-003"], a.Records["ADR-001"]
			edges := x.Declaration.Relationships
			edges[0].Kind = tc.kind
			*listField(&y.Index, tc.field) = []string{"ADR-003"}
			if tc.disputed {
				*listField(&x.Index, tc.kind) = append(*listField(&x.Index, tc.kind), "ADR-001")
			}
			p := Validate(a)
			kind, from, to := "supersedes", "ADR-003", "ADR-001"
			switch tc.field {
			case "amended_by":
				kind = "amends"
			case tc.kind:
				kind, from, to = tc.kind, to, from
			}
			if tc.disputed {
				for _, l := range []*Lead{wantLead(t, p, kind, from, to, Disputed), wantLead(t, p, tc.kind, "ADR-003", "ADR-001", Disputed)} {
					if _, ok := l.Conflict[Reason{"lead_conflict", l.From}]; !ok || len(l.Incomplete) != 0 || !slices.Contains(p.Unexplained, l) {
						t.Fatalf("lost disputed lead %+v", l)
					}
				}
				if !reportReason(p, "ADR-001", "", "index."+tc.field, "lead_conflict", true) ||
					!reportReason(p, "ADR-003", "", "index."+tc.kind, "lead_conflict", true) {
					t.Fatalf("missing disputed copy: %v", p.Findings)
				}
				wantEdge(t, p, edges[0], Disputed)
			} else {
				l := wantLead(t, p, kind, from, to, Supported)
				if !slices.Equal(p.Unexplained, []*Lead{l}) {
					t.Fatalf("lost unique unexplained change %+v", l)
				}
				wantEdge(t, p, edges[0], Refuted)
			}
			wantEdge(t, p, edges[1], Supported)
			wantEdge(t, p, edges[2], Supported)
			if !p.Valid || p.Invalid[edges[0].ID] {
				t.Fatal("confused disagreement and structural failure")
			}
		})
	}
	t.Run("partial supersession and amendment", func(t *testing.T) {
		a := indexFixture(t)
		d := a.Records["ADR-003"].Declaration
		d.Relationships[0].To = "ADR-002.keep"
		p := Validate(a)
		wantEdge(t, p, d.Relationships[0], Supported)
		wantEdge(t, p, d.Relationships[2], Supported)
		if len(p.Unexplained) != 0 {
			t.Fatal("supersedes-only encoding lost mixed changes")
		}
	})
	t.Run("same origin is not contrary evidence", func(t *testing.T) {
		a := indexFixture(t)
		a.Records["ADR-003"].Front.Amends = []string{"ADR-003"}
		p := Validate(a)
		l := wantLead(t, p, "amends", "ADR-003", "ADR-003", Supported)
		if len(l.Conflict) != 0 || len(l.Matches) != 0 || !slices.Equal(p.Unexplained, []*Lead{l}) {
			t.Fatalf("self-reference corroborated or disputed itself: %+v", l)
		}
	})
}

// An unresolved clause still identifies the record pair (0124e0d0).
// Exercise the same comparison on wire declarations and parsed archives.
func testRefutedChange(t *testing.T, build func(*testing.T, map[string][]byte, Relationship, bool) Archive) {
	t.Helper()
	for _, target := range []string{"ADR-001.typo", "ADR-001.store"} {
		for _, order := range []string{"first", "last"} {
			for _, index := range []string{"index", "reversed index"} {
				t.Run(target+"/"+order+"/"+index, func(t *testing.T) {
					files := readExample(t)
					if index == "reversed index" {
						reverseIndex(t, files)
					}
					e := Relationship{"ADR-003.typo", "supersedes", "ADR-003.pack", target}
					p := Validate(build(t, files, e, order == "first"))
					missing := target == "ADR-001.typo"
					if p.Valid == missing || p.RecordValid["ADR-003"] == missing || p.Invalid[e.ID] != missing ||
						reportReason(p, "ADR-003", e.ID, "to", "unresolved_to", false) != missing {
						t.Fatalf("wrong structural result for %s: %v %v", target, p.Invalid, p.Findings)
					}
					wantEdge(t, p, e, Refuted)
					amend := wantLead(t, p, "amends", "ADR-003", "ADR-001", Supported)
					replace := wantLead(t, p, "supersedes", "ADR-003", "ADR-002", Supported)
					if len(p.LeadsFrom["ADR-003"]) != 2 || len(p.Unexplained) != 0 ||
						len(amend.Matches) != 1 || amend.Matches[0].ID != "ADR-003.extend" ||
						len(replace.Matches) != 1 || replace.Matches[0].ID != "ADR-003.replace" ||
						len(p.Outgoing[e.From]) != 3 || len(p.Incoming["ADR-001.format"]) != 1 {
						t.Fatalf("refuted change affected siblings: %+v", p)
					}
				})
			}
		}
	}
}

// Shared with Check so tests can refresh approval over each changed sidecar.
type invalidChangeCase struct {
	name, from, to, body string
	duplicate, refuted   bool
}

var invalidChanges = []invalidChangeCase{
	{"missing to store", "ADR-003.missing", store, packLine, false, true},
	{"missing to keep", "ADR-003.missing", "ADR-002.keep", packLine, false, false},
	{"missing copies only", "ADR-003.missing", store, "", false, false},
	{"missing historical omission", "ADR-003.missing", store, strings.Replace(packLine, `["ADR-001"]`, "[]", 1) + ". Historical.", false, false},
	{"duplicates to keep", "ADR-003.pack", "ADR-002.keep", packLine, true, false},
	{"duplicates to store", "ADR-003.pack", store, packLine, true, true},
	{"duplicates strict negative alone", "ADR-003.pack", "ADR-004.inspect", packLine, true, true},
	{"duplicates copies only", "ADR-003.pack", store, "", true, false},
}

func (tc invalidChangeCase) files(t *testing.T, outside, reverseEdges, reverseRecords bool) (map[string][]byte, []Relationship) {
	t.Helper()
	files := readExample(t)
	replaceFile(t, files, packPath, packLine, tc.body)
	if outside {
		replaceFile(t, files, packSidecar, `"scope": ["src/**"]`, `"scope": ["elsewhere/**"]`)
	}
	var d Declaration
	if err := json.Unmarshal(files[packSidecar], &d); err != nil {
		t.Fatal(err)
	}
	bad := []Relationship{{"ADR-003.bad", "supersedes", tc.from, tc.to}}
	if tc.duplicate {
		bad = append(bad, Relationship{"ADR-003.second", "supersedes", tc.from, tc.to})
	}
	d.Relationships = append(d.Relationships, bad...)
	if reverseEdges {
		slices.Reverse(d.Relationships)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	files[packSidecar] = raw
	if reverseRecords {
		reverseIndex(t, files)
	}
	return files, bad
}

func testInvalidChanges(t *testing.T) {
	t.Helper()
	for _, tc := range invalidChanges {
		for _, scope := range []string{"inside", "outside"} {
			for _, edges := range []string{"edges", "reversed edges"} {
				for _, index := range []string{"index", "reversed index"} {
					t.Run(strings.Join([]string{tc.name, scope, edges, index}, "/"), func(t *testing.T) {
						files, bad := tc.files(t, scope == "outside", edges == "reversed edges", index == "reversed index")
						tc.check(t, Validate(loadFiles(t, files)), bad)
					})
				}
			}
		}
	}
}

func (tc invalidChangeCase) check(t *testing.T, p Report, bad []Relationship) {
	t.Helper()
	field, code := "from", "unresolved_from"
	if tc.duplicate {
		field, code = "relationships", "duplicate_edge"
	}
	for _, e := range bad {
		wantInvalidChange(t, p, e, field, code, tc.refuted)
	}
	for _, pair := range []struct{ kind, target, match, clause string }{
		{"amends", "ADR-001", "ADR-003.extend", store},
		{"supersedes", "ADR-002", "ADR-003.replace", "ADR-002.legacy"},
	} {
		l := wantLead(t, p, pair.kind, "ADR-003", pair.target, Supported)
		wantEdge(t, p, Relationship{pair.match, pair.kind, "ADR-003.pack", pair.clause}, Supported)
		if len(l.Matches) != 1 || l.Matches[0].ID != pair.match || !slices.Equal(p.Incoming[pair.clause], l.Matches) {
			t.Fatalf("wrong explanation for %s: %v / %v", pair.target, l.Matches, p.Incoming[pair.clause])
		}
		// Each target occurs in just one field of the single-line fixture.
		body := slices.ContainsFunc(l.Origins, func(o Origin) bool {
			return o.Copy == "body" && o.RecordID == "ADR-003" && o.Field == pair.kind &&
				o.Span == (Span{30, 30}) && slices.Equal(o.Values, []string{pair.target})
		})
		if body != strings.Contains(tc.body, pair.target) {
			t.Fatalf("wrong body origin for %s: %+v", pair.target, l.Origins)
		}
	}
	wantEdge(t, p, Relationship{"ADR-003.encoding", "incorporates", "ADR-003.pack", formatID}, Supported)
	if len(p.Unexplained) != 0 || len(p.Incoming[formatID]) != 1 || len(p.Outgoing["ADR-003.pack"]) != 3 {
		t.Fatalf("lost independent links: %v / %v", p.Unexplained, p.Outgoing)
	}
}

// Cross index order and sibling order independently. The record pair is
// encoded as supersedes only (#4471), even when a second clause is amended.
func testPairedChanges(t *testing.T) {
	const (
		packClause   = "ADR-003.pack"
		legacyClause = "ADR-002.legacy"
		keepClause   = "ADR-002.keep"
	)
	for _, mode := range []string{"mixed", "contrary front", "disputed with dangling"} {
		for _, index := range []string{"index", "reversed index"} {
			for _, order := range []string{"edges", "reversed edges"} {
				t.Run(strings.Join([]string{mode, index, order}, "/"), func(t *testing.T) {
					files := readExample(t)
					if index == "reversed index" {
						reverseIndex(t, files)
					}
					replace := Relationship{"ADR-003.replace", "supersedes", packClause, legacyClause}
					extra := Relationship{"ADR-003.more", "amends", packClause, keepClause}
					switch mode {
					case "contrary front":
						replaceFile(t, files, packPath, `amends: ["ADR-001"]`, `amends: ["ADR-001","ADR-002"]`)
					case "disputed with dangling":
						replaceFile(t, files, packPath, packLine, packLine+"\n"+strings.Replace(packLine, `["ADR-002"]`, "[]", 1))
						replaceFile(t, files, packSidecar, `"scope": ["src/**"]`, `"scope": ["elsewhere/**"]`)
						extra = Relationship{"ADR-003.typo", "supersedes", packClause, "ADR-002.kept"}
					}
					var d Declaration
					if err := json.Unmarshal(files[packSidecar], &d); err != nil {
						t.Fatal(err)
					}
					d.Relationships = append(d.Relationships, extra)
					if order == "reversed edges" {
						slices.Reverse(d.Relationships)
					}
					raw, err := json.Marshal(d)
					if err != nil {
						t.Fatal(err)
					}
					files[packSidecar] = raw
					a := loadFiles(t, files)
					p := Validate(a)
					r := recordAt(t, a, "ADR-003")
					wantEdge(t, p, Relationship{"ADR-003.encoding", "incorporates", packClause, formatID}, Supported)
					wantEdge(t, p, Relationship{"ADR-003.extend", "amends", packClause, store}, Supported)
					if mode == "disputed with dangling" {
						wantInvalidChange(t, p, extra, "to", "unresolved_to", false)
						wantEdge(t, p, replace, Disputed)
						l := wantLead(t, p, "supersedes", "ADR-003", "ADR-002", Disputed)
						if !slices.Equal(l.Matches, []Relationship{replace}) || !slices.Equal(p.Unexplained, []*Lead{l}) ||
							!includes(l.Conflict, "metadata_conflict", l.From) || !includes(l.Incomplete, "metadata_uncertain", l.From) ||
							!reportReason(p, l.From, replace.ID, "relationships", "relationship_uncertain", false) ||
							reportReason(p, l.From, extra.ID, "relationships", "relationship_uncertain", false) {
							t.Fatalf("dispute escaped its claim or lost a cause: %+v %v", l, p.Findings)
						}
						return
					}
					wantEdge(t, p, replace, Supported)
					l := wantLead(t, p, "supersedes", "ADR-003", "ADR-002", Supported)
					if r.Metadata != Strict || r.RegionSHA256 != packHash || !p.Valid || len(p.Unexplained) != 0 ||
						!slices.Equal(l.Matches, []Relationship{replace}) || len(l.Origins) != 5 {
						t.Fatalf("strict supersession changed: %+v %v", l, p.Findings)
					}
					if mode == "mixed" {
						wantEdge(t, p, extra, Supported)
						if len(p.Findings) != 0 || len(p.LeadsTo["ADR-002"]) != 1 {
							t.Fatalf("mixed encoding invented a record change: %+v", p.Findings)
						}
						testMixedScope(t, raw, index == "reversed index", replace, extra)
						return
					}
					wantEdge(t, p, extra, Refuted)
					contrary := wantLead(t, p, "amends", "ADR-003", "ADR-002", Refuted)
					if len(contrary.Origins) != 1 || contrary.Origins[0].Copy != "front" ||
						!slices.Equal(contrary.Origins[0].Values, []string{"ADR-001", "ADR-002"}) ||
						!reportReason(p, l.From, "", "front.amends", "copy_mismatch", true) ||
						!reportReason(p, l.From, "", "front.amends", "lead_conflict", true) ||
						reportReason(p, l.From, "", "index.amends", "copy_mismatch", true) {
						t.Fatalf("copy conflict lost or moved: %+v %v", contrary, p.Findings)
					}
				})
			}
		}
	}
}

func TestMetadataDetailBounds(t *testing.T) {
	// Keep one declared relationship and add ordinary, unindexed targets.
	targets := []string{"ADR-001"}
	for i := 100; len(targets) < 64; i++ {
		targets = append(targets, fmt.Sprintf("ADR-%d", i))
	}
	line := strings.Replace(packLine, "ADR-001", strings.Join(targets, `","`), 1)
	for _, state := range []LeadState{Supported, Disputed} {
		t.Run(string(state), func(t *testing.T) {
			files := readExample(t)
			body := line
			disputed := state == Disputed
			if disputed {
				body += "\n" + strings.Replace(packLine, `["ADR-001"]`, "[]", 1)
			}
			replaceFile(t, files, packPath, packLine, body)
			a := loadFiles(t, files)
			r := a.Records["ADR-003"]
			p := Validate(a)
			edge := r.Declaration.Relationships[0]
			wantEdge(t, p, edge, state)
			var leadBytes, findingBytes, relationshipBytes, bodyFindings int
			for _, target := range targets {
				l := wantLead(t, p, "amends", "ADR-003", target, state)
				leadBytes += len(l.Detail)
				if !strings.Contains(l.Detail, packPath+":30") || !strings.Contains(l.Detail, target) ||
					!slices.ContainsFunc(l.Origins, func(o Origin) bool {
						return o.RecordID == l.From && o.Copy == "body" && o.Field == l.Kind && o.Span == (Span{30, 30}) &&
							slices.Equal(o.Values, targets) && &o.Values[0] == &r.Entries[0].Fields[l.Kind].Values[0]
					}) {
					t.Fatalf("%s lost its source location or shared values", target)
				}
				if includes(l.Conflict, "metadata_conflict", l.From) != disputed ||
					includes(l.Incomplete, "metadata_uncertain", l.From) != disputed ||
					slices.Contains(l.Matches, edge) != (target == "ADR-001") {
					t.Fatalf("%s lost causes or relationship evidence", target)
				}
			}
			for _, f := range p.Findings {
				findingBytes += len(f.Detail)
				if f.Field == "body.amends" && includes(f.Conflict, "metadata_conflict", "ADR-003") &&
					includes(f.Incomplete, "metadata_uncertain", "ADR-003") {
					if !strings.Contains(f.Detail, packPath+":30") {
						t.Fatal("lost disputed body location")
					}
					bodyFindings++
				}
				if f.ClaimID == edge.ID && f.Field == "relationships" {
					relationshipBytes += len(f.Detail)
					if !strings.Contains(f.Detail, packPath+":30") || !includes(f.Incomplete, "relationship_uncertain", edge.ID) {
						t.Fatal("lost disputed relationship source or cause")
					}
				}
			}
			if disputed && (bodyFindings != len(targets) || relationshipBytes == 0) {
				t.Fatalf("missing disputed findings: %d body, %d relationship bytes", bodyFindings, relationshipBytes)
			}
			// Include the reader's per-copy comparisons in the report budget.
			t.Logf("%d targets: %d lead bytes, %d finding bytes (%d relationship)", len(targets), leadBytes, findingBytes, relationshipBytes)
			if leadBytes > 128*len(targets) || findingBytes > 256*len(targets) || relationshipBytes > 160 {
				t.Error("diagnostics repeated the metadata list")
			}
		})
	}
}

func TestMetadataLeads(t *testing.T) {
	t.Run("paired changes", testPairedChanges)
	testSingleOrigin(t, "front")
	testSingleOrigin(t, "body")
	t.Run("marker union", func(t *testing.T) {
		var m Markers
		m.merge(Markers{Incomplete: ReasonSet{{"missing", store}: {}}})
		if m.Conflict != nil || !includes(m.Incomplete, "missing", store) {
			t.Fatalf("gap became conflict or lost its cause: %v", m)
		}
		m.merge(Markers{Conflict: ReasonSet{{"copy", online}: {}}})
		m.merge(Markers{
			Incomplete: ReasonSet{{"missing", online}: {}},
			Conflict:   ReasonSet{{"copy", store}: {}},
		})
		if len(m.Incomplete) != 2 || !includes(m.Incomplete, "missing", online) || !includes(m.Incomplete, "missing", store) ||
			len(m.Conflict) != 2 || !includes(m.Conflict, "copy", online) || !includes(m.Conflict, "copy", store) {
			t.Fatalf("lost distinct causes: %v", m)
		}
	})
	t.Run("invalid changes", testInvalidChanges)
	t.Run("independent copy and body conflicts", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, packLine, packLine+"\n"+strings.Replace(packLine, "ADR-001", "ADR-004", 1))
		a := loadFiles(t, files)
		a.Records["ADR-003"].Front.Supersedes = append(a.Records["ADR-003"].Front.Supersedes, "ADR-001")
		p := Validate(a)
		l := wantLead(t, p, "amends", "ADR-003", "ADR-001", Disputed)
		if !includes(l.Conflict, "lead_conflict", l.From) || !includes(l.Conflict, "metadata_conflict", l.From) ||
			!includes(l.Incomplete, "metadata_uncertain", l.From) {
			t.Fatalf("lost compound lead reasons: %v", l.Markers)
		}
	})
	t.Run("reciprocal copies", func(t *testing.T) {
		p := Validate(loadExample(t))
		for _, tc := range []struct{ kind, reverse, target string }{
			{"amends", "amended_by", "ADR-001"},
			{"supersedes", "superseded_by", "ADR-002"},
		} {
			l := wantLead(t, p, tc.kind, "ADR-003", tc.target, Supported)
			if len(l.Origins) != 5 {
				t.Fatalf("missing origin for %s: %+v", tc.kind, l.Origins)
			}
			for _, copyName := range []string{"front", "index"} {
				for _, want := range []Origin{
					{RecordID: "ADR-003", Field: tc.kind, Values: []string{tc.target}},
					{RecordID: tc.target, Field: tc.reverse, Values: []string{"ADR-003"}},
				} {
					if !slices.ContainsFunc(l.Origins, func(o Origin) bool {
						return o.Copy == copyName && o.RecordID == want.RecordID && o.Field == want.Field && slices.Equal(o.Values, want.Values)
					}) {
						t.Fatalf("lost %s origin %+v: %+v", copyName, want, l.Origins)
					}
				}
			}
		}
	})
	t.Run("source refutation", func(t *testing.T) {
		testRefutedChange(t, func(t *testing.T, files map[string][]byte, e Relationship, first bool) Archive {
			a := loadFiles(t, files)
			d := a.Records["ADR-003"].Declaration
			d.Relationships = append(d.Relationships, e)
			if first {
				slices.Reverse(d.Relationships)
			}
			return a
		})
	})
	for _, order := range []string{"first", "last"} {
		for _, tc := range []struct {
			name, body, kind, target string
		}{
			{"mixed", packLine, "amends", "ADR-002.typo"},
			{"sibling", packLine, "supersedes", "ADR-002.typo"},
			{"copies only", "", "supersedes", "ADR-001.typo"},
			{"silent", "", "amends", "ADR-004.typo"},
			{"unknown", strings.Replace(packLine, `["ADR-001"]`, "null", 1), "amends", "ADR-004.typo"},
			{"disputed", strings.Replace(packLine, `["ADR-001"]`, `[] ["ADR-004"]`, 1), "amends", "ADR-004.typo"},
			{"uncertain alternative", strings.Replace(packLine, `["ADR-001"]`, `[] ["ADR-004"]`, 1), "supersedes", "ADR-004.typo"},
			{"incorporation", packLine, "incorporates", "ADR-001.typo"},
		} {
			t.Run("possible change/"+tc.name+"/"+order, func(t *testing.T) {
				files := readExample(t)
				replaceFile(t, files, packPath, packLine, tc.body)
				a := loadFiles(t, files)
				d := a.Records["ADR-003"].Declaration
				e := Relationship{"ADR-003.typo", tc.kind, "ADR-003.pack", tc.target}
				d.Relationships = append(d.Relationships, e)
				if order == "first" {
					slices.Reverse(d.Relationships)
				}
				p := Validate(a)
				if p.Valid || p.RecordValid["ADR-003"] || !p.Invalid[e.ID] ||
					!reportReason(p, "ADR-003", e.ID, "to", "unresolved_to", false) ||
					reportReason(p, "ADR-003", e.ID, "relationships", "relationship_conflict", true) ||
					p.EdgeState[e.ID] != "" || slices.Contains(p.Outgoing[e.From], e) || len(p.Incoming[e.To]) != 0 {
					t.Fatalf("dangling %s published or refuted: %v %v", e.ID, p.EdgeState, p.Findings)
				}
				for _, l := range p.LeadsFrom["ADR-003"] {
					if slices.Contains(l.Matches, e) {
						t.Fatalf("dangling change counted as a match: %+v", l)
					}
				}
				l := wantLead(t, p, "supersedes", "ADR-003", "ADR-002", Supported)
				if len(l.Matches) != 1 || l.Matches[0].ID != "ADR-003.replace" {
					t.Fatalf("lost resolved sibling: %+v", l)
				}
			})
		}
	}
	t.Run("positive against copy", func(t *testing.T) {
		a := loadExample(t)
		a.Records["ADR-002"].Index.Amends = []string{"ADR-003"}
		p := Validate(a)
		wantLead(t, p, "supersedes", "ADR-003", "ADR-002", Supported)
		wantLead(t, p, "amends", "ADR-002", "ADR-003", Refuted)
		wantEdge(t, p, a.Records["ADR-003"].Declaration.Relationships[2], Supported)
	})
	t.Run("uncertain alternative", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, packLine, strings.Replace(packLine, `["ADR-001"]`, `[] ["ADR-004"]`, 1))
		a := loadFiles(t, files)
		d := a.Records["ADR-003"].Declaration
		e := Relationship{"ADR-003.extra", "supersedes", "ADR-003.pack", "ADR-004.inspect"}
		d.Relationships = append(d.Relationships, e)
		p := Validate(a)
		wantLead(t, p, "amends", "ADR-003", "ADR-004", Disputed)
		wantEdge(t, p, e, Disputed)
	})
	t.Run("unknown amendment with contrary copy", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, packLine, strings.Replace(packLine, `["ADR-001"]`, "null", 1))
		a := loadFiles(t, files)
		r := a.Records["ADR-003"]
		r.Front.Supersedes = append(r.Front.Supersedes, "ADR-004")
		e := Relationship{"ADR-003.extra", "amends", "ADR-003.pack", "ADR-004.inspect"}
		r.Declaration.Relationships = append(r.Declaration.Relationships, e)
		p := Validate(a)
		wantEdge(t, p, e, Disputed)
		if !reportReason(p, "ADR-003", e.ID, "relationships", "relationship_uncertain", false) {
			t.Fatalf("lost amendment uncertainty: %v", p.Findings)
		}
	})
	bulletTab := strings.Replace(strings.Replace(packLine, "- **", "-\t**", 1), "ADR-001", "ADR-004", 1)
	for _, tc := range []struct{ name, line string }{
		{"alone", bulletTab},
		{"strict first", packLine + "\n" + bulletTab},
		{"strict last", bulletTab + "\n" + packLine},
	} {
		t.Run("bullet tab/"+tc.name, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, packLine, tc.line)
			p := Validate(loadFiles(t, files))
			wantLead(t, p, "supersedes", "ADR-003", "ADR-002", Supported)
			if tc.name == "alone" {
				wantLead(t, p, "amends", "ADR-003", "ADR-004", Supported)
				return
			}
			for _, id := range []string{"ADR-001", "ADR-004"} {
				l := wantLead(t, p, "amends", "ADR-003", id, Disputed)
				_, gap := l.Incomplete[Reason{"metadata_uncertain", "ADR-003"}]
				_, conflict := l.Conflict[Reason{"metadata_conflict", "ADR-003"}]
				if !gap || !conflict || !slices.Contains(p.Unexplained, l) {
					t.Fatalf("lost amendment dispute %+v", l)
				}
			}
		})
	}
	for _, tc := range []struct{ key, old, less, more, target string }{
		{"amends", `["ADR-001"]`, "[]", `["ADR-001","ADR-004"]`, "ADR-001"},
		{"supersedes", `["ADR-002"]`, "[]", `["ADR-002","ADR-004"]`, "ADR-002"},
		{"applies_to", "[]", "[]", `["extra/**"]`, ""},
	} {
		for _, copyName := range []string{"front", "index", "both"} {
			for _, op := range []string{"add", "remove"} {
				t.Run(tc.key+"/"+copyName+"/"+op, func(t *testing.T) {
					files := readExample(t)
					old, next := tc.old, tc.more
					if op == "remove" {
						next = tc.less
						if tc.key == "applies_to" {
							old = tc.more
							replaceFile(t, files, packPath, packLine, strings.Replace(packLine, "applies_to: []", "applies_to: "+old, 1))
							replaceFile(t, files, packPath, "applies_to: []", "applies_to: "+old)
							replaceFile(t, files, exampleIndex, `"applies_to": []`, `"applies_to": `+old)
						}
					}
					if copyName != "index" {
						replaceFile(t, files, packPath, tc.key+": "+old, tc.key+": "+next)
					}
					if copyName != "front" {
						replaceFile(t, files, exampleIndex, `"`+tc.key+`": `+old, `"`+tc.key+`": `+next)
					}
					a := loadFiles(t, files)
					p := Validate(a)
					for _, copyField := range []string{"front", "index"} {
						want := copyName == copyField || copyName == "both"
						if reportReason(p, "ADR-003", "", copyField+"."+tc.key, "copy_mismatch", true) != want {
							t.Fatalf("wrong %s.%s finding: %v", copyField, tc.key, p.Findings)
						}
					}
					if !p.Valid || len(p.Unexplained) != 0 || len(p.Outgoing["ADR-003.pack"]) != 3 || a.Records["ADR-003"].Status != "accepted" {
						t.Fatalf("copy drift changed structure or effects %+v", p)
					}
					if tc.target != "" {
						l := wantLead(t, p, tc.key, "ADR-003", tc.target, Supported)
						if !slices.ContainsFunc(l.Origins, func(o Origin) bool {
							return o.Copy == "body" && o.Field == tc.key && o.Span == (Span{30, 30}) && slices.Equal(o.Values, []string{tc.target})
						}) {
							t.Fatalf("lost body span/values %+v", l)
						}
						if op == "add" {
							extra := wantLead(t, p, tc.key, "ADR-003", "ADR-004", Refuted)
							if _, ok := extra.Conflict[Reason{"lead_conflict", "ADR-003"}]; !ok {
								t.Fatalf("missing conflict on refuted %s to ADR-004", tc.key)
							}
						}
					}
				})
			}
		}
	}
	for _, status := range []string{"accepted", "proposed", "rejected"} {
		t.Run("body alone "+status, func(t *testing.T) {
			files := readExample(t)
			setPackStatus(t, files, status)
			replaceFile(t, files, packPath, `amends: ["ADR-001"]`, "amends: []")
			replaceFile(t, files, exampleIndex, `"amends": ["ADR-001"]`, `"amends": []`)
			replaceFile(t, files, "policy/log/001-store.md", `amended_by: ["ADR-003"]`, "amended_by: []")
			replaceFile(t, files, exampleIndex, `"amended_by": ["ADR-003"]`, `"amended_by": []`)
			replaceFile(t, files, packSidecar, `{"id": "ADR-003.extend", "kind": "amends", "from": "ADR-003.pack", "to": "ADR-001.store"},`, "")
			a := loadFiles(t, files)
			p := Validate(a)
			l := wantLead(t, p, "amends", "ADR-003", "ADR-001", Supported)
			if len(l.Origins) != 1 || l.Origins[0].Copy != "body" || !slices.Equal(p.Unexplained, []*Lead{l}) || len(p.Incoming["ADR-001.store"]) != 0 || len(p.Incoming["ADR-001.format"]) != 1 {
				t.Fatalf("lost body-only gap or invented displacement %+v", l)
			}
			r := a.Records["ADR-003"]
			if r.RegionSHA256 != packHash || r.Decision != "accepted" || (status != "accepted" && (r.Status != "unknown" || !reportReason(p, "ADR-003", "", "status", "decision_conflict", true) || !reportReason(p, "ADR-003", "", "status", "status_uncertain", false))) {
				t.Fatalf("contradiction lost: %s %v", r.Status, p.Findings)
			}
		})
	}
	for _, form := range []string{"strict", "historical"} {
		for _, mode := range []string{"kind", "direction"} {
			t.Run(form+"/"+mode, func(t *testing.T) {
				files := readExample(t)
				if form == "historical" {
					replaceFile(t, files, packPath, packLine, packLine+". Prior change.")
				}
				replaceFile(t, files, packPath, `amends: ["ADR-001"]`, "amends: []")
				replaceFile(t, files, exampleIndex, `"amends": ["ADR-001"]`, `"amends": []`)
				replaceFile(t, files, exampleIndex, `"amended_by": ["ADR-003"]`, `"amended_by": []`)
				replaceFile(t, files, "policy/log/001-store.md", `amended_by: ["ADR-003"]`, "amended_by: []")
				from, to, kind := "ADR-003.pack", "ADR-001.store", "supersedes"
				if mode == "direction" {
					from, to, kind = to, from, "amends"
					replaceFile(t, files, exampleIndex, `"amended_by": []`, `"amends": ["ADR-003"]`)
					replaceFile(t, files, "policy/log/001-store.md", "amended_by: []", `amends: ["ADR-003"]`)
				} else {
					replaceFile(t, files, exampleIndex, `"superseded_by": []`, `"superseded_by": ["ADR-003"]`)
					replaceFile(t, files, "policy/log/001-store.md", "superseded_by: []", `superseded_by: ["ADR-003"]`)
				}
				a := loadFiles(t, files)
				x, y := clauseOwner(from), clauseOwner(to)
				bad := Relationship{ID: x + ".wrong", Kind: kind, From: from, To: to}
				d := a.Records[x].Declaration
				d.Relationships = append(d.Relationships, bad)
				p := Validate(a)
				wantLead(t, p, "amends", "ADR-003", "ADR-001", Supported)
				l := wantLead(t, p, kind, x, y, Refuted)
				if len(l.Conflict) == 0 || len(p.Unexplained) != 0 {
					t.Fatalf("refuted lead caused gap: %+v", l)
				}
				wantEdge(t, p, bad, Refuted)
				for _, e := range a.Records["ADR-003"].Declaration.Relationships[:3] {
					wantEdge(t, p, e, Supported)
				}
				for _, field := range []string{"front." + l.Origins[0].Field, "index." + l.Origins[0].Field, "relationships"} {
					if !slices.ContainsFunc(p.Findings, func(f Finding) bool {
						return f.Field == field && len(f.Conflict) > 0 && strings.Contains(f.Detail, "003-pack.md:30") && strings.Contains(f.Detail, "ADR-001") && strings.Contains(f.Detail, "ADR-003")
					}) {
						t.Fatalf("missing field and source location for %s: %+v", field, p.Findings)
					}
				}
			})
		}
	}
	t.Run("both stated encoded as supersedes", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, packLine, strings.Replace(packLine, `["ADR-001"]`, `["ADR-001","ADR-002"]`, 1))
		a := loadFiles(t, files)
		d := a.Records["ADR-003"].Declaration
		d.Relationships = append(d.Relationships, Relationship{ID: "ADR-003.more", Kind: "amends", From: "ADR-003.pack", To: "ADR-002.keep"})
		p := Validate(a)
		if len(p.Findings) != 0 || len(p.Unexplained) != 0 {
			t.Fatalf("spurious dual encoding dispute %v", p.Findings)
		}
		wantLead(t, p, "amends", "ADR-003", "ADR-002", Supported)
		wantLead(t, p, "supersedes", "ADR-003", "ADR-002", Supported)
		for _, e := range d.Relationships {
			wantEdge(t, p, e, Supported)
		}
	})
	for _, order := range []string{"first", "last"} {
		t.Run("duplicates/"+order, func(t *testing.T) {
			files := readExample(t)
			lines := []string{packLine, strings.Replace(packLine, "ADR-001", "ADR-004", 1)}
			if order == "last" {
				slices.Reverse(lines)
			}
			replaceFile(t, files, packPath, packLine, strings.Join(lines, "\n"))
			a := loadFiles(t, files)
			p := Validate(a)
			for _, id := range []string{"ADR-001", "ADR-004"} {
				l := wantLead(t, p, "amends", "ADR-003", id, Disputed)
				if len(l.Conflict) == 0 || len(l.Incomplete) == 0 || !slices.Contains(p.Unexplained, l) {
					t.Fatalf("lost alternatives/markers %+v", l)
				}
			}
			if p.Valid || p.RecordValid["ADR-003"] || !reportReason(p, "ADR-003", "", "body.amends", "metadata_conflict", true) || !reportReason(p, "ADR-003", "", "body.amends", "metadata_uncertain", false) {
				t.Fatalf("duplicate accepted %v", p.Findings)
			}
			wantEdge(t, p, a.Records["ADR-003"].Declaration.Relationships[0], Disputed)
			wantEdge(t, p, a.Records["ADR-003"].Declaration.Relationships[2], Supported)
		})
	}
	// Keep the declaration fixed. Recover change targets from the body even
	// when neither copy contains the additional assertion.
	tab := strings.Replace(packLine, "** amends", "**\tamends", 1)
	other := strings.Replace(packLine, "ADR-001", "ADR-004", 1)
	for _, tc := range []struct {
		name, line, target  string
		state               LeadState
		unbounded, conflict bool
	}{
		{"tab", tab, "ADR-001", Supported, false, false},
		{"tab twin", packLine + "\n" + strings.Replace(tab, "ADR-001", "ADR-004", 1), "ADR-004", Disputed, false, true},
		{"second array", strings.Replace(packLine, `["ADR-001"]`, `[] ["ADR-002"]`, 1), "ADR-002", Disputed, false, false},
		{"adjacent arrays", strings.Replace(packLine, `["ADR-001"]`, `[]["ADR-004"]`, 1), "ADR-004", Disputed, false, false},
		{"broken member", strings.Replace(packLine, `["ADR-001"]`, `["ADR-004",3]`, 1), "ADR-004", Disputed, true, false},
		{"missing field", strings.Replace(packLine, `amends: ["ADR-001"]; `, "", 1), "", Disputed, true, false},
		{"reordered fields", `- **Record metadata.** supersedes: ["ADR-002"]; amends: ["ADR-004"]; applies_to: []`, "ADR-004", Supported, false, false},
		{"conflicting duplicate", strings.Replace(packLine, "supersedes:", `amends: ["ADR-004"]; supersedes:`, 1), "ADR-004", Disputed, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, packLine, tc.line)
			a := loadFiles(t, files)
			p := Validate(a)
			l := wantLead(t, p, "amends", "ADR-003", tc.target, tc.state)
			line, code := 30, "metadata_malformed"
			if tc.name == "tab twin" {
				line, code = 31, "metadata_multiple"
			}
			if !slices.ContainsFunc(l.Origins, func(o Origin) bool {
				return o.RecordID == "ADR-003" && o.Copy == "body" && o.Field == "amends" && o.Span == (Span{line, line}) &&
					(tc.target == "" || slices.Contains(o.Values, tc.target))
			}) {
				t.Fatalf("missing amendment evidence: %+v", l)
			}
			if p.Valid || p.RecordValid["ADR-003"] || !reportReason(p, "ADR-003", "", "body", code, false) ||
				reportReason(p, "ADR-003", "", "body.amends", "metadata_uncertain", false) != (tc.state == Disputed) ||
				reportReason(p, "ADR-003", "", "body.amends", "metadata_conflict", true) != tc.conflict {
				t.Fatalf("wrong metadata diagnostics: %v", p.Findings)
			}
			_, gap := l.Incomplete[Reason{"metadata_uncertain", "ADR-003"}]
			_, conflict := l.Conflict[Reason{"metadata_conflict", "ADR-003"}]
			if gap != (tc.state == Disputed) || conflict != tc.conflict || (len(p.LeadsTo[""]) != 0) != tc.unbounded ||
				slices.Contains(p.Unexplained, l) != (tc.target != "ADR-001") {
				t.Fatalf("wrong lead bounds or reasons: %+v, unexplained %v", l, p.Unexplained)
			}
			// Bounded uncertainty about another target cannot invalidate store.
			affected := tc.unbounded || tc.conflict
			want := Supported
			if affected {
				want = Disputed
			}
			extend := a.Records["ADR-003"].Declaration.Relationships[0]
			if p.EdgeState[extend.ID] != want || slices.Contains(p.Incoming[extend.To], extend) != !affected ||
				slices.Contains(p.Outgoing[extend.From], extend) != !affected ||
				reportReason(p, "ADR-003", "ADR-003.extend", "relationships", "relationship_uncertain", false) != affected ||
				reportReason(p, "ADR-003", "ADR-003.extend", "relationships", "relationship_conflict", true) != tc.conflict {
				t.Fatalf("wrong effect on store: %v %v", p.EdgeState, p.Findings)
			}
			for _, e := range a.Records["ADR-003"].Declaration.Relationships[1:] {
				wantEdge(t, p, e, Supported)
			}
		})
	}
	for name, text := range map[string]string{
		"prose":  "For example, " + other,
		"quoted": "> " + other,
		"fenced": "```\n" + other + "\n```",
	} {
		t.Run(name, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, packLine, packLine+"\n"+text)
			p := Validate(loadFiles(t, files))
			if !p.Valid || len(p.Findings) != 0 || len(p.LeadsTo["ADR-004"]) != 0 || len(p.Unexplained) != 0 || len(p.Outgoing["ADR-003.pack"]) != 3 {
				t.Fatalf("non-evidence changed the graph: %+v", p)
			}
		})
	}
	t.Run("unbounded mixed amendment", func(t *testing.T) {
		const pack, keep = "ADR-003.pack", "ADR-002.keep"
		files := readExample(t)
		replaceFile(t, files, packPath, packLine, strings.Replace(packLine, `["ADR-001"]`, `["ADR-001",9]`, 1))
		a := loadFiles(t, files)
		edges := a.Records["ADR-003"].Declaration.Relationships
		edges[0].To = keep
		p := Validate(a)
		wantLead(t, p, "amends", "ADR-003", "", Disputed)
		wantEdge(t, p, edges[2], Supported)
		e := edges[0]
		if p.EdgeState[e.ID] != Disputed || slices.Contains(p.Outgoing[pack], e) || slices.Contains(p.Incoming[keep], e) ||
			!reportReason(p, "ADR-003", e.ID, "relationships", "relationship_uncertain", false) {
			t.Fatalf("mixed amendment %s, outgoing %v incoming %v", p.EdgeState[e.ID], p.Outgoing[pack], p.Incoming[keep])
		}
	})
	t.Run("unbounded plus recovered", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, packLine, strings.Replace(packLine, `["ADR-001"]`, `["ADR-001",9]`, 1))
		p := Validate(loadFiles(t, files))
		for _, id := range []string{"ADR-001", ""} {
			l := wantLead(t, p, "amends", "ADR-003", id, Disputed)
			if len(l.Incomplete) == 0 || len(l.Conflict) != 0 || !slices.Contains(p.Unexplained, l) {
				t.Fatalf("uncertainty lost or inflated %+v", l)
			}
		}
		if len(p.Unexplained) != 2 || len(p.Incoming["ADR-002.legacy"]) != 1 || len(p.Incoming["ADR-001.store"]) != 0 {
			t.Fatalf("uncertainty leaked %v", p)
		}
	})
	t.Run("unknown fields are independent", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, packLine, "- **Record metadata.** amends: null; supersedes: null; applies_to: []")
		p := Validate(loadFiles(t, files))
		for _, kind := range []string{"amends", "supersedes"} {
			l := wantLead(t, p, kind, "ADR-003", "", Disputed)
			if len(l.Incomplete) == 0 || len(l.Conflict) != 0 {
				t.Fatalf("unknown targets treated as identical %+v", l)
			}
		}
		if !reportReason(p, "ADR-003", "ADR-003.extend", "relationships", "relationship_uncertain", false) || reportReason(p, "ADR-003", "ADR-003.extend", "relationships", "relationship_conflict", true) {
			t.Fatalf("uncertain change treated as refuted %v", p.Findings)
		}
	})
	for _, order := range []string{"forward", "reverse"} {
		t.Run("ambiguous opposed body/"+order, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, packLine, strings.Replace(packLine, `["ADR-001"]`, `["ADR-001",9]`, 1))
			replaceFile(t, files, "policy/log/001-store.md", "metadata.** amends: []", `metadata.** amends: ["ADR-003"]`)
			if order == "reverse" {
				reverseIndex(t, files)
			}
			a := loadFiles(t, files)
			p := Validate(a)
			l := wantLead(t, p, "amends", "ADR-003", "ADR-001", Disputed)
			if !slices.Contains(p.Unexplained, l) || !includes(l.Incomplete, "metadata_uncertain", l.From) ||
				!includes(l.Conflict, "lead_conflict", l.From) || !reportReason(p, l.From, "ADR-003.extend", "relationships", "relationship_uncertain", false) {
				t.Fatalf("lost opposing evidence %+v, findings %v", l, p.Findings)
			}
			wantEdge(t, p, a.Records[l.From].Declaration.Relationships[0], Disputed)
			wantLead(t, p, "supersedes", "ADR-003", "ADR-002", Supported)
		})
		t.Run("local link and self lead/"+order, func(t *testing.T) {
			a := indexFixture(t)
			r := a.Records["ADR-001"]
			r.Front.Amends = []string{"ADR-001"}
			e := Relationship{"ADR-001.local", "amends", formatID, store}
			r.Declaration.Relationships = []Relationship{e, {"ADR-001.use", "incorporates", store, online}}
			if order == "reverse" {
				slices.Reverse(r.Declaration.Relationships)
			}
			p := Validate(a)
			wantEdge(t, p, e, Supported)
			l := wantLead(t, p, "amends", "ADR-001", "ADR-001", Supported)
			if len(l.Matches) != 0 || !slices.Contains(p.Unexplained, l) {
				t.Fatalf("local link explained record change %+v", l)
			}
		})
	}
	t.Run("opposed body facts", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, "policy/log/001-store.md", "metadata.** amends: []", `metadata.** amends: ["ADR-003"]`)
		a := loadFiles(t, files)
		p := Validate(a)
		for _, pair := range [][2]string{{"ADR-003", "ADR-001"}, {"ADR-001", "ADR-003"}} {
			l := wantLead(t, p, "amends", pair[0], pair[1], Disputed)
			if len(l.Conflict) == 0 || !slices.Contains(p.Unexplained, l) {
				t.Fatalf("body chosen by order %+v", l)
			}
		}
		wantEdge(t, p, a.Records["ADR-003"].Declaration.Relationships[0], Disputed)
	})
	t.Run("historical silence", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, packLine, strings.Replace(packLine, `["ADR-001"]`, "[]", 1)+". Historical.")
		a := loadFiles(t, files)
		p := Validate(a)
		l := wantLead(t, p, "amends", "ADR-003", "ADR-001", Supported)
		if len(l.Origins) != 4 || len(p.Unexplained) != 0 {
			t.Fatalf("lost forward or reverse copy %+v", l)
		}
		wantEdge(t, p, a.Records["ADR-003"].Declaration.Relationships[0], Supported)
	})
	t.Run("explicit negative without a copy", func(t *testing.T) {
		a := loadExample(t)
		e := Relationship{"ADR-003.extra", "amends", "ADR-003.pack", "ADR-004.inspect"}
		d := a.Records["ADR-003"].Declaration
		d.Relationships = append(d.Relationships, e)
		p := Validate(a)
		wantEdge(t, p, e, Refuted)
		if len(p.LeadsTo["ADR-004"]) != 0 || len(p.Unexplained) != 0 || len(p.Findings) != 1 ||
			!strings.Contains(p.Findings[0].Detail, "003-pack.md:30") || !p.Valid {
			t.Fatalf("explicit negative lost or widened: %+v", p)
		}
	})
	t.Run("refuted reverse cannot dispute surviving change", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, packLine, "")
		replaceFile(t, files, exampleIndex, `"amended_by": ["ADR-003"]`, `"amended_by": ["ADR-003"], "amends": ["ADR-003"]`)
		p := Validate(loadFiles(t, files))
		wantLead(t, p, "amends", "ADR-001", "ADR-003", Refuted)
		wantLead(t, p, "amends", "ADR-003", "ADR-001", Supported)
	})
	t.Run("mixed encoding only admits amendments", func(t *testing.T) {
		// Bypass the decoder to isolate the kind check from its wire enum.
		a := loadExample(t)
		d := a.Records["ADR-003"].Declaration
		e := Relationship{"ADR-003.other", "other", "ADR-003.pack", "ADR-002.keep"}
		d.Relationships = append(d.Relationships, e)
		p := Validate(a)
		if p.EdgeState[e.ID] == Supported || slices.Contains(p.Outgoing[e.From], e) || slices.Contains(p.Incoming[e.To], e) {
			t.Fatalf("non-amendment borrowed supersession support: %v", p.EdgeState)
		}
		wantEdge(t, p, d.Relationships[2], Supported)
	})
	t.Run("no mixed override on same target", func(t *testing.T) {
		a := indexFixture(t)
		d := a.Records["ADR-003"].Declaration
		d.Relationships[0].To = "ADR-002.legacy"
		amend, encoding, replace := d.Relationships[0], d.Relationships[1], d.Relationships[2]
		t.Run("single", func(t *testing.T) {
			p := Validate(a)
			wantEdge(t, p, amend, Refuted)
			wantEdge(t, p, replace, Supported)
		})

		extra := Relationship{"ADR-003.extra", "supersedes", "ADR-003.pack", "ADR-002.keep"}
		for _, order := range []string{"forward", "reverse"} {
			t.Run(order, func(t *testing.T) {
				d.Relationships = []Relationship{amend, encoding, replace, extra}
				if order == "reverse" {
					slices.Reverse(d.Relationships)
				}
				p := Validate(a)
				wantEdge(t, p, replace, Supported)
				wantEdge(t, p, extra, Supported)
				wantEdge(t, p, encoding, Supported)
				wantEdge(t, p, amend, Refuted)
			})
		}
	})
	t.Run("no mixed override without a declared supersession", func(t *testing.T) {
		a := indexFixture(t)
		d := a.Records["ADR-003"].Declaration
		d.Relationships = d.Relationships[:2]
		d.Relationships[0].To = "ADR-002.keep"
		wantEdge(t, Validate(a), d.Relationships[0], Refuted)
	})
	t.Run("malformed discovery only", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, packLine, strings.Replace(packLine, "applies_to: []", "applies_to: null", 1))
		p := Validate(loadFiles(t, files))
		if p.Valid || len(p.LeadsFrom["ADR-003"]) != 2 || len(p.Unexplained) != 0 || len(p.Outgoing["ADR-003.pack"]) != 3 || !reportReason(p, "ADR-003", "", "body.applies_to", "metadata_uncertain", false) {
			t.Fatalf("discovery drift changed links %+v", p)
		}
	})
	t.Run("unindexed reverse source", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, "policy/log/001-store.md", `amended_by: ["ADR-003"]`, `amended_by: ["ADR-003","ADR-999"]`)
		p := Validate(loadFiles(t, files))
		l := wantLead(t, p, "amends", "ADR-999", "ADR-001", Supported)
		if !slices.Equal(p.Unexplained, []*Lead{l}) || len(l.Origins) != 1 || l.Origins[0].Copy != "front" {
			t.Fatalf("lost front-only incoming gap %+v", l)
		}
	})
	t.Run("uncertain overlap is not dual encoding", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, packLine, strings.Replace(packLine, `["ADR-001"]`, `["ADR-001","ADR-002",3]`, 1))
		p := Validate(loadFiles(t, files))
		l := wantLead(t, p, "amends", "ADR-003", "ADR-002", Disputed)
		if !includes(l.Incomplete, "metadata_uncertain", l.From) || len(l.Conflict) != 0 ||
			!reportReason(p, "ADR-003", "", "front.amends", "copy_mismatch", true) ||
			!reportReason(p, "ADR-003", "", "index.amends", "copy_mismatch", true) {
			t.Fatalf("wrong overlap markers or copy drift: %v %v", l.Markers, p.Findings)
		}
		wantLead(t, p, "supersedes", "ADR-003", "ADR-002", Supported)
	})
	t.Run("uncertain supersession cannot excuse copy drift", func(t *testing.T) {
		files := readExample(t)
		dual := strings.Replace(packLine, `["ADR-001"]`, `["ADR-001","ADR-002"]`, 1)
		replaceFile(t, files, packPath, packLine, strings.Replace(dual, `supersedes: `, `supersedes: [] `, 1))
		p := Validate(loadFiles(t, files))
		wantLead(t, p, "supersedes", "ADR-003", "ADR-002", Disputed)
		wantLead(t, p, "amends", "ADR-003", "ADR-002", Supported)
		for _, field := range []string{"front.amends", "index.amends"} {
			if !reportReason(p, "ADR-003", "", field, "copy_mismatch", true) {
				t.Fatalf("lost %s conflict: %v", field, p.Findings)
			}
		}
	})
	t.Run("dual encoding requires the actual copy", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, packLine, strings.Replace(packLine, `["ADR-001"]`, `["ADR-001","ADR-002"]`, 1))
		replaceFile(t, files, packPath, `supersedes: ["ADR-002"]`, "supersedes: []")
		p := Validate(loadFiles(t, files))
		if !reportReason(p, "ADR-003", "", "front.amends", "copy_mismatch", true) || reportReason(p, "ADR-003", "", "index.amends", "copy_mismatch", true) {
			t.Fatalf("wrong dual projection %v", p.Findings)
		}
	})
	t.Run("distinct clauses within a record", func(t *testing.T) {
		a := loadExample(t)
		e := Relationship{ID: "ADR-001.local", Kind: "amends", From: "ADR-001.format", To: "ADR-001.store"}
		a.Records["ADR-001"].Declaration.Relationships = []Relationship{e}
		p := Validate(a)
		wantEdge(t, p, e, Supported)
		if len(p.LeadsFrom["ADR-001"]) != 0 {
			t.Fatal("local relationship invented record change")
		}
	})
	t.Run("copy cannot assert dual encoding", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, `amends: ["ADR-001"]`, "amends: []")
		replaceFile(t, files, packPath, `supersedes: ["ADR-002"]`, `supersedes: ["ADR-001","ADR-002"]`)
		p := Validate(loadFiles(t, files))
		if !reportReason(p, "ADR-003", "", "front.amends", "copy_mismatch", true) || !reportReason(p, "ADR-003", "", "front.supersedes", "copy_mismatch", true) {
			t.Fatalf("copy invented dual encoding %v", p.Findings)
		}
		wantLead(t, p, "amends", "ADR-003", "ADR-001", Supported)
		wantLead(t, p, "supersedes", "ADR-003", "ADR-001", Refuted)
	})
	t.Run("disputed supersession cannot establish mixed change", func(t *testing.T) {
		a := indexFixture(t)
		a.Records["ADR-002"].Index.Amends = []string{"ADR-003"}
		d := a.Records["ADR-003"].Declaration
		d.Relationships[0].To = "ADR-002.keep"
		p := Validate(a)
		wantLead(t, p, "supersedes", "ADR-003", "ADR-002", Disputed)
		wantEdge(t, p, d.Relationships[0], Refuted)
		wantEdge(t, p, d.Relationships[2], Disputed)
	})
	t.Run("direct dispute without body veto", func(t *testing.T) {
		// Isolate the resolved lead lookup from bodyEvidence. With no
		// direct key the same amendment borrows the supersession encoding.
		a := indexFixture(t)
		edges := a.Records["ADR-003"].Declaration.Relationships
		amend := edges[0]
		amend.To = keep
		key := triple{"amends", "ADR-003", "ADR-002"}
		claim := changeClaim{amend, key}
		idx := leadIndex{byKey: map[triple]*Lead{
			{"supersedes", key.from, key.to}: {State: Supported, Matches: []Relationship{edges[2]}},
		}}
		if state, _, m := idx.checkEdge(a, claim, false); state != Supported || m.blocked() {
			t.Fatalf("silent amendment lost mixed encoding: %s %v", state, m)
		}
		idx.byKey[key] = &Lead{State: Disputed, Detail: "contrary copy", Markers: Markers{Conflict: ReasonSet{{"lead_conflict", key.from}: {}}}}
		state, detail, m := idx.checkEdge(a, claim, false)
		if state != Disputed || detail != "contrary copy" || !includes(m.Conflict, "lead_conflict", key.from) {
			t.Fatalf("mixed encoding overrode direct dispute: %s %s %v", state, detail, m)
		}
	})
	t.Run("explicit amendment uncertainty overrides mixed encoding", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, packLine, strings.Replace(packLine, `["ADR-001"]`, `[] ["ADR-002"]`, 1))
		a := loadFiles(t, files)
		edges := a.Records["ADR-003"].Declaration.Relationships
		edges[0].To = "ADR-002.keep"
		p := Validate(a)
		l := wantLead(t, p, "amends", "ADR-003", "ADR-002", Disputed)
		if len(l.Conflict) != 0 || !slices.Equal(l.Matches, edges[:1]) || p.EdgeState[edges[0].ID] != Disputed ||
			!reportReason(p, "ADR-003", edges[0].ID, "relationships", "relationship_uncertain", false) ||
			len(p.Incoming["ADR-002.keep"]) != 0 || slices.Contains(p.Outgoing[edges[0].From], edges[0]) {
			t.Fatalf("direct evidence lost to mixed encoding: %v %v", p.EdgeState, p.Findings)
		}
		wantEdge(t, p, edges[2], Supported)
	})
	t.Run("refuted amendment copy overrides mixed encoding", func(t *testing.T) {
		a := loadExample(t)
		r := a.Records["ADR-003"]
		r.Front.Amends = append(r.Front.Amends, "ADR-002")
		edges := r.Declaration.Relationships
		edges[0].To = "ADR-002.keep"
		p := Validate(a)
		wantLead(t, p, "amends", "ADR-003", "ADR-002", Refuted)
		wantEdge(t, p, edges[0], Refuted)
		wantEdge(t, p, edges[2], Supported)
	})
	t.Run("duplicate sources cannot excuse copy drift", func(t *testing.T) {
		files := readExample(t)
		dual := strings.Replace(packLine, `["ADR-001"]`, `["ADR-001","ADR-002"]`, 1)
		replaceFile(t, files, packPath, packLine, dual+"\n"+dual)
		p := Validate(loadFiles(t, files))
		if p.Valid || !reportReason(p, "ADR-003", "", "front.amends", "copy_mismatch", true) || !reportReason(p, "ADR-003", "", "body", "metadata_multiple", false) {
			t.Fatalf("duplicate masked drift %v", p.Findings)
		}
	})
}
