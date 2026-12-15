package adrclause

import (
	"slices"
	"strings"
	"testing"
)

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

func TestIndexLeads(t *testing.T) {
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
		name, field string
		disputed    bool
	}{
		{"contrary kind", "superseded_by", false}, {"opposite", "amends", false},
		{"inconsistent kinds", "superseded_by", true}, {"inconsistent directions", "amends", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := indexFixture(t)
			x, y := a.Records["ADR-003"], a.Records["ADR-001"]
			*listField(&y.Index, tc.field) = []string{"ADR-003"}
			if tc.disputed {
				x.Index.Amends = []string{"ADR-001"}
			}
			p := Validate(a)
			kind, from, to := "supersedes", "ADR-003", "ADR-001"
			if tc.field == "amends" {
				kind, from, to = "amends", to, from
			}
			edges := x.Declaration.Relationships
			if tc.disputed {
				for _, l := range []*Lead{wantLead(t, p, kind, from, to, Disputed), wantLead(t, p, "amends", "ADR-003", "ADR-001", Disputed)} {
					if len(l.Conflict) == 0 || !slices.Contains(p.Unexplained, l) {
						t.Fatalf("lost disputed lead %+v", l)
					}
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
}

func TestMetadataLeads(t *testing.T) {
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
	t.Run("refuted reverse cannot dispute surviving change", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, packLine, "")
		replaceFile(t, files, exampleIndex, `"amended_by": ["ADR-003"]`, `"amended_by": ["ADR-003"], "amends": ["ADR-003"]`)
		p := Validate(loadFiles(t, files))
		wantLead(t, p, "amends", "ADR-001", "ADR-003", Refuted)
		wantLead(t, p, "amends", "ADR-003", "ADR-001", Supported)
	})
	t.Run("no mixed override on same target", func(t *testing.T) {
		a := indexFixture(t)
		d := a.Records["ADR-003"].Declaration
		d.Relationships[0].To = legacy
		amend, encoding, replace := d.Relationships[0], d.Relationships[1], d.Relationships[2]
		p := Validate(a)
		wantEdge(t, p, amend, Refuted)
		wantEdge(t, p, replace, Supported)

		extra := Relationship{"ADR-003.extra", "supersedes", pack, keep}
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
		d.Relationships[0].To = keep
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
		if len(l.Incomplete) == 0 || !reportReason(p, "ADR-003", "", "front.amends", "copy_mismatch", true) || !reportReason(p, "ADR-003", "", "index.amends", "copy_mismatch", true) {
			t.Fatalf("uncertain overlap suppressed %v", p.Findings)
		}
		wantLead(t, p, "supersedes", "ADR-003", "ADR-002", Supported)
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
