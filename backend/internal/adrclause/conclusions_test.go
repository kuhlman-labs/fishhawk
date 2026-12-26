package adrclause

import (
	"bytes"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestIncomingEffects(t *testing.T) {
	t.Run("dea3763a", testLostDeclaration)
	t.Run("46035a52", testQualifierUse)
	t.Run("absent with conflicting evidence", func(t *testing.T) {
		// Isolate the conflict channel from the verifier's other gaps.
		files := changeFiles(t, "amends", false, false)
		setPackStatus(t, files, "rejected")
		replaceFile(t, files, packPath, "Accepted.", "Rejected.")
		p := changeProof(t, files)
		delete(files, packSidecar)
		r := project(t, files, p, db)
		a := r.Authority["ADR-003"]
		a.Conflict = ReasonSet{{"competing_approval", "other"}: {}}
		r.Authority["ADR-003"] = a
		c := r.project(db, nil).Clauses[legacy]
		if c.State != Withheld || !includes(c.Conflict, "competing_approval", "other") || !includes(c.Incomplete, "unexplained_amends", "ADR-003") {
			t.Fatalf("absent declaration hid conflict: %+v", c)
		}
	})
	t.Run("disputed outside scope", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packSidecar, `"scope": ["src/**"]`, `"scope": ["elsewhere/**"]`)
		replaceFile(t, files, packPath, packLine, packLine+"\n"+strings.Replace(packLine, `["ADR-002"]`, "[]", 1))
		r := project(t, files, changeProof(t, files), db)
		c := r.Paths[db].Clauses[legacy]
		if c.State != Withheld || !includes(c.Conflict, "relationship_conflict", "ADR-003.replace") ||
			!includes(c.Incomplete, "unexplained_supersedes", "ADR-003") || r.Paths[db].Clauses[keep].State != Governing {
			t.Fatalf("lost disputed relationship outside scope: %+v", c)
		}
	})
	for _, order := range []string{"forward", "reverse"} {
		t.Run("qualifiers only/"+order, func(t *testing.T) {
			files := changeFiles(t, "supersedes", false, false)
			replaceFile(t, files, packPath, changeLine("supersedes"), strings.Replace(changeLine("supersedes"), "ADR-002", "ADR-001", 1))
			files[storeFile] = bytes.ReplaceAll(files[storeFile], []byte(`"kind": "rule", "paths": ["src/**"]`), []byte(`"kind": "rule", "paths": ["elsewhere/**"]`))
			replaceFile(t, files, targetFile, `"relationships": []`, `"relationships": [{"id":"ADR-002.use","kind":"incorporates","from":"ADR-002.legacy","to":"ADR-001.online"}]`)
			p := changeProof(t, files)
			replaceProof(p, "ADR-001", nil, files[storeFile])
			if order == "reverse" {
				reverseIndex(t, files)
				slices.Reverse(p.Acts)
			}
			r := project(t, files, p, db)
			q := r.Paths[db]
			l := wantLead(t, r.Report, "supersedes", "ADR-003", "ADR-001", Supported)
			if !slices.Contains(r.Report.Unexplained, l) || q.Accounts[l.From] != Positive || q.Accounts[l.To] != Positive ||
				q.Clauses[store] != nil || q.Clauses[formatID] != nil || !slices.Contains(q.Clauses[legacy].Dependencies, online) {
				t.Fatal("expected an unexplained lead and an incorporated condition without an on-path rule")
			}
			for _, id := range []string{online, offline, legacy} {
				c := q.Clauses[id]
				if r.Complete || q.Complete || c.State != Withheld || !includes(c.Incomplete, "unexplained_supersedes", l.From) {
					t.Errorf("coverage=%t %s: %+v", q.Complete, id, c)
				}
			}
		})
		for _, status := range []string{"rejected", "proposed"} {
			t.Run("stale status/"+status+"/"+order, func(t *testing.T) {
				files, proof := readExample(t), approvedExample(t)
				setPackStatus(t, files, status)
				replaceFile(t, files, packPath, "Accepted.", status+".")
				if order == "reverse" {
					reverseIndex(t, files)
					slices.Reverse(proof.Acts)
				}
				r := project(t, files, proof, db)
				c := r.Paths[db].Clauses
				rec := r.Archive.Records["ADR-003"]
				if string(rec.Status) != status || rec.RegionSHA256 == exampleStatements()["ADR-003"].RegionSHA256 || r.Authority["ADR-003"].Manual {
					t.Fatal("expected corroborated candidate status and stale approval")
				}
				for _, id := range []string{pack, legacy, store} {
					if c[id].State != Withheld || !includes(c[id].Incomplete, "missing_exact", "ADR-003") || len(c[id].Changes) != 0 {
						t.Errorf("stale %s left %s %+v", status, id, c[id])
					}
				}
				if !includes(c[legacy].Incomplete, "unexplained_supersedes", "ADR-003") || !includes(c[store].Incomplete, "unexplained_amends", "ADR-003") {
					t.Error("stale decision erased incoming changes")
				}
			})
		}
	}
	t.Run("disputed off-path source", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packSidecar, `"paths": ["src/**"]`, `"paths": ["src/other"]`)
		replaceFile(t, files, packPath, packLine, packLine+"\n"+strings.Replace(packLine, `["ADR-002"]`, "[]", 1))
		r := project(t, files, changeProof(t, files), db)
		c := r.Paths[db].Clauses
		if c[pack] != nil || !includes(c[legacy].Incomplete, "unexplained_supersedes", "ADR-003") ||
			c[keep].State != Governing || c[store].State != Governing || len(c[store].Changes) != 0 {
			t.Fatalf("disputed source impact legacy=%+v store=%+v", c[legacy], c[store])
		}
	})
	t.Run("off-path target", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		replaceFile(t, files, targetFile, `"paths": ["src/**"]`, `"paths": ["src/other"]`)
		replaceFile(t, files, packPath, packLine, packLine+"\n"+strings.Replace(packLine, `["ADR-002"]`, "[]", 1))
		replaceProof(p, "ADR-002", nil, files[targetFile])
		replaceProof(p, "ADR-003", files[packPath], nil)
		r := project(t, files, p, db)
		wantLead(t, r.Report, "supersedes", "ADR-003", "ADR-002", Disputed)
		q := r.Paths[db]
		if q.Clauses[legacy] != nil || q.Clauses[keep].State != Governing || !r.Authority["ADR-003"].Manual ||
			!includes(q.Incomplete, "invalid_record", "ADR-003") || includes(q.Incomplete, "unexplained_supersedes", "ADR-003") {
			t.Fatalf("disputed lead crossed path boundary %+v", q)
		}
	})
	t.Run("multiple amendments ordered", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		replaceFile(t, files, packSidecar, `"relationships": [`, `"relationships": [{"id":"ADR-003.zz","kind":"amends","from":"ADR-003.extra","to":"ADR-001.store"},`)
		replaceFile(t, files, packSidecar, `"clauses": [`, `"clauses": [{"id":"ADR-003.extra","kind":"rule","paths":["src/**"],"heading_path":["Decision"],"quote":"Accepted.","qualifies":[]},`)
		replaceProof(p, "ADR-003", nil, files[packSidecar])
		r := project(t, files, p, db)
		c := r.Paths[db].Clauses[store]
		if !r.Complete || len(c.Changes) != 2 || c.Changes[0].ID != "ADR-003.extend" || c.Changes[1].ID != "ADR-003.zz" {
			t.Fatalf("ordered effects %+v", c)
		}
	})
	t.Run("unindexed reverse source", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, targetPath, `["ADR-003"]`, `["ADR-003","ADR-999"]`)
		r := project(t, files, approvedExample(t), db)
		if r.Complete || !includes(r.Paths[db].Clauses[keep].Incomplete, "unexplained_supersedes", "ADR-999") {
			t.Fatalf("lost reverse-only source %v", r.Markers)
		}
	})

	t.Run("uncovered scope cannot explain lead", func(t *testing.T) {
		files := changeFiles(t, "amends", true, true)
		addChange(files, "amends")
		replaceFile(t, files, packSidecar, "src/**", "elsewhere/**")
		assertGap(t, project(t, files, changeProof(t, files), db), "amends")
	})
	// Exercise incoming independently of dependencies: both must retain
	// a lead from a record whose approved inventory does not cover db.
	t.Run("unmapped incoming alone", func(t *testing.T) {
		a := loadExample(t)
		r := Result{Archive: a, Report: Validate(a), Authority: map[string]Authority{"ADR-003": {Manual: true}}}
		view := &Projection{Accounts: map[string]Accounting{"ADR-003": Unmapped}, Clauses: map[string]*Conclusion{legacy: {}, keep: {}}}
		s := scope{Result: &r, view: view}
		s.incoming(nil)
		if !maps.Equal(view.Clauses[legacy].Incomplete, ReasonSet{{"unexplained_supersedes", "ADR-003"}: {}}) || view.Clauses[keep].blocked() {
			t.Fatalf("lost or widened off-path lead: legacy=%v keep=%v", view.Clauses[legacy].Markers, view.Clauses[keep].Markers)
		}
	})
	t.Run("uncertain source outside clause paths", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packSidecar, `"paths": ["src/**"]`, `"paths": ["src/other"]`)
		replaceFile(t, files, packPath, "Accepted.", "Still considering.")
		r := project(t, files, changeProof(t, files), db)
		q := r.Paths[db]
		if !r.Authority["ADR-003"].Manual || r.Archive.Records["ADR-003"].Status != "unknown" ||
			!r.Complete || q.Accounts["ADR-003"] != Positive || q.Clauses[pack] != nil {
			t.Fatalf("off-path clause affected coverage: %v %v", q.Accounts, q.Markers)
		}
		for _, id := range []string{legacy, store} {
			if c := q.Clauses[id]; c.State != Governing || c.Citation == nil || len(c.Changes) != 0 {
				t.Errorf("off-path change affected %s: %+v", id, c)
			}
		}
	})
	t.Run("inactive target", func(t *testing.T) {
		files := changeFiles(t, "amends", true, true)
		addChange(files, "amends")
		replaceFile(t, files, targetPath, "status: accepted", "status: rejected")
		replaceFile(t, files, targetPath, "Accepted.", "Rejected.")
		replaceFile(t, files, exampleIndex, `002-legacy.md", "status": "accepted"`, `002-legacy.md", "status": "rejected"`)
		p := changeProof(t, files)
		r := project(t, files, p, db)
		c := r.Paths[db].Clauses[legacy]
		if !r.Complete || c.State != Inactive || len(c.Dependencies)+len(c.Changes) != 0 {
			t.Fatalf("inactive target %+v", c)
		}
		files[packSidecar] = []byte(strings.Replace(emptyInventory, "001", "003", 1))
		r = project(t, files, changeProof(t, files), db)
		if !r.Complete || r.Paths[db].Clauses[legacy].State != Inactive || r.Paths[db].Clauses[legacy].blocked() {
			t.Fatalf("inactive target received unexplained lead %+v", r.Paths[db].Clauses[legacy])
		}
	})
	extra := strings.Replace(packLine, `["ADR-002"]`, `[] ["ADR-002"]`, 1)
	for order, body := range map[string]string{"strict first": packLine + "\n" + extra, "strict last": extra + "\n" + packLine} {
		t.Run("equal targets/"+order, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, packLine, body)
			r := project(t, files, changeProof(t, files), db)
			clauses := r.Paths[db].Clauses
			c := clauses[legacy]
			if r.Report.EdgeState["ADR-003.replace"] != Disputed || c.State != Withheld || len(c.Changes) != 0 || !includes(c.Incomplete, "metadata_uncertain", "ADR-003") {
				t.Fatalf("replacement %s, legacy %s, gaps %v", r.Report.EdgeState["ADR-003.replace"], c.State, c.Incomplete)
			}
			wantLead(t, r.Report, "supersedes", "ADR-003", "ADR-002", Disputed)
			if !r.Authority["ADR-003"].Manual || clauses[keep].State != Governing || r.Report.EdgeState["ADR-003.extend"] != Supported || len(clauses[store].Changes) != 1 {
				t.Fatalf("lost independent effects %v %+v", r.Report.EdgeState, clauses[store])
			}
		})
	}
	t.Run("named target with disputed evidence", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, packLine, packLine+"\n"+strings.Replace(packLine, `["ADR-002"]`, "[]", 1))
		p := approvedExample(t)
		replaceProof(p, "ADR-003", files[packPath], nil)
		r := project(t, files, p, db)
		edge := Relationship{"ADR-003.replace", "supersedes", pack, legacy}
		wantEdge(t, r.Report, edge, Disputed)
		lead := wantLead(t, r.Report, edge.Kind, "ADR-003", "ADR-002", Disputed)
		if !slices.Equal(lead.Matches, []Relationship{edge}) || !slices.Contains(r.Report.Unexplained, lead) {
			t.Fatalf("disputed match lost its record lead: %+v", lead)
		}
		c := r.Paths[db].Clauses[legacy]
		want := Markers{
			Conflict:   ReasonSet{{"metadata_conflict", "ADR-003"}: {}, {"relationship_conflict", edge.ID}: {}},
			Incomplete: ReasonSet{{"metadata_uncertain", "ADR-003"}: {}, {"relationship_uncertain", edge.ID}: {}, {"unexplained_supersedes", "ADR-003"}: {}},
		}
		if !reflect.DeepEqual(c.Markers, want) || c.Citation == nil || len(c.Changes) != 0 {
			t.Errorf("disputed change lost independent causes: %+v want %v", c, want)
		}
		if c.State != Withheld || !includes(c.Incomplete, "unexplained_supersedes", "ADR-003") || !includes(c.Conflict, "relationship_conflict", "ADR-003.replace") || len(c.Dependencies) != 0 || r.Paths[db].Clauses[keep].State != Governing || len(r.Paths[db].Clauses[store].Changes) != 1 {
			t.Fatalf("disputed change %+v", c)
		}
	})

	for _, kind := range []string{"amends", "supersedes"} {
		for _, direction := range []string{"forward", "reverse", "both", "neither"} {
			for _, explained := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/explained=%t", kind, direction, explained), func(t *testing.T) {
					files := changeFiles(t, kind, direction == "forward" || direction == "both", direction == "reverse" || direction == "both")
					replaceFile(t, files, packPath, changeLine(kind), "")
					if explained {
						addChange(files, kind)
					}
					r := project(t, files, changeProof(t, files), db)
					if !explained && direction != "neither" {
						assertGap(t, r, kind)
						return
					}
					c := r.Paths[db].Clauses[legacy]
					if !r.Complete || c == nil || (len(c.Changes) == 1) != explained || (c.State == Displaced) != (explained && kind == "supersedes") {
						t.Fatalf("effects %+v blockers=%v", c, r.Markers)
					}
				})
			}
		}
	}
	for _, status := range []string{"accepted", "proposed", "rejected", "superseded", "unknown", "unreadable", "absent"} {
		for _, declared := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/declared=%t", status, declared), func(t *testing.T) {
				files := changeFiles(t, "supersedes", true, true)
				addChange(files, "supersedes")
				label := status
				if status == "unreadable" || status == "absent" {
					label = "rejected"
				}
				setPackStatus(t, files, label)
				replaceFile(t, files, packPath, "Accepted.", label+".")
				p := changeProof(t, files)
				f := &recordingFetcher{files: files}
				if status == "unreadable" {
					f.fail = packPath
				}
				if status == "absent" {
					delete(files, packPath)
				}
				if !declared {
					delete(files, packSidecar)
				}
				r := runCheck(t, f, p, exampleCommit, db)
				c := r.Paths[db].Clauses[legacy]
				if !declared && (r.Paths[db].Accounts["ADR-003"] != Unmapped || !includes(r.Incomplete, "declaration_absent", packSidecar)) {
					t.Fatal("missing declaration got credit")
				}
				if c == nil || c.Citation == nil || r.Paths[db].Clauses[store].State != Governing {
					t.Fatalf("missing facts %v", r.Markers)
				}
				switch {
				case status == "proposed" || status == "rejected":
					if c.State != Governing || len(c.Changes)+len(c.Dependencies) != 0 || r.Complete != declared || (declared && r.Paths[db].Clauses[pack].State != Inactive) {
						t.Fatalf("inactive effect %+v coverage=%t", c, r.Complete)
					}
				case status == "accepted" && declared:
					if c.State != Displaced || !r.Complete {
						t.Fatalf("lost supersession %+v", c)
					}
				default:
					assertGap(t, r, "supersedes")
					if !declared && !includes(c.Incomplete, "missing_exact", "ADR-003") {
						t.Fatalf("missing cause from unapproved change %+v", c)
					}
					if declared && (!slices.Contains(c.Dependencies, pack) || !includes(c.Incomplete, "status_uncertain", "ADR-003")) {
						t.Fatalf("missing uncertain dependency %+v", c)
					}
				}
			})
		}
	}
	t.Run("approved source path narrower", func(t *testing.T) {
		files := changeFiles(t, "amends", true, true)
		addChange(files, "amends")
		replaceFile(t, files, packSidecar, `"paths":["src/**"]`, `"paths":["src/sub/**"]`)
		r := project(t, files, changeProof(t, files), db)
		if !r.Complete || len(r.Paths[db].Clauses[legacy].Changes) != 0 {
			t.Fatalf("narrow scope %+v", r.Paths[db])
		}
		p := approvedExample(t)
		replaceProof(p, "ADR-002", files[targetPath], files[targetFile])
		r = project(t, files, p, db)
		if !r.Authority["ADR-002"].Manual || r.Authority["ADR-003"].Manual {
			t.Fatalf("wrong scope authority %v", r.Authority)
		}
		assertGap(t, r, "amends")
	})
}

// Use the same mixed declaration as the lead tests, renewing the proof
// over the exact bytes for each scope. Only the supersession has a lead to ADR-002.
func testMixedScope(t *testing.T, mixed []byte, reverseRecords bool, replace, amend Relationship) {
	const source = "ADR-003"
	clean := runCheck(t, &recordingFetcher{files: readExample(t)}, approvedExample(t), exampleCommit, db).Paths[db].Clauses
	for _, mode := range []string{"covered", "uncovered", "excluded", "inactive"} {
		t.Run(mode, func(t *testing.T) {
			files := readExample(t)
			files[packSidecar] = mixed
			account := Positive
			if mode != "covered" {
				replaceFile(t, files, packSidecar, `"scope":["src/**"]`, `"scope":["elsewhere/**"]`)
				account = Unmapped
			}
			switch mode {
			case "excluded":
				replaceFile(t, files, packSidecar, `"exclusions":[]`, `"exclusions":["src/**"]`)
				account = Residual
			case "inactive":
				setPackStatus(t, files, "rejected")
				replaceFile(t, files, packPath, "Accepted.", "Rejected.")
			}
			if reverseRecords {
				reverseIndex(t, files)
			}
			proof := approvedExample(t)
			replaceProof(proof, source, files[packPath], files[packSidecar])
			r := runCheck(t, &recordingFetcher{files: files}, proof, exampleCommit, db)
			q := r.Paths[db]
			complete := account != Unmapped
			if !r.Authority[source].Manual || q.Accounts[source] != account || (q.Clauses[pack] != nil) != (account == Positive) ||
				r.Complete != complete || q.Complete != complete || includes(q.Incomplete, "unmapped", source) == complete {
				t.Fatalf("unexpected approval or scope: %v %v %v", r.Authority[source], q.Accounts, q.Markers)
			}
			l := wantLead(t, r.Report, replace.Kind, source, "ADR-002", Supported)
			if len(r.Report.LeadsTo[l.To]) != 1 || !slices.Equal(l.Matches, []Relationship{replace}) {
				t.Fatalf("expected only the supersession in the record lead: %+v", l)
			}
			for _, e := range []Relationship{replace, amend, {"ADR-003.extend", "amends", pack, store}} {
				wantEdge(t, r.Report, e, Supported)
				c := q.Clauses[e.To]
				state, gaps := Governing, ReasonSet{}
				var changes []Relationship
				switch mode {
				case "covered":
					changes = []Relationship{e}
					if e.Kind == "supersedes" {
						state = Displaced
					}
				case "uncovered":
					state = Withheld
					gaps[Reason{"unexplained_" + e.Kind, source}] = struct{}{}
				}
				if c.State != state || !maps.Equal(c.Incomplete, gaps) || len(c.Conflict) != 0 || !slices.Equal(c.Changes, changes) ||
					slices.Contains(c.Dependencies, pack) != (mode == "covered") || c.Citation == nil || !reflect.DeepEqual(c.Citation, clean[e.To].Citation) {
					t.Errorf("%s want %s gaps=%v changes=%v and original citation, got %+v", e.To, state, gaps, changes, c)
				}
			}
			for _, id := range []string{formatID, online, offline} {
				if !reflect.DeepEqual(q.Clauses[id], clean[id]) {
					t.Errorf("independent clause %s changed: %+v", id, q.Clauses[id])
				}
			}
		})
	}
}

func TestInactiveSelector(t *testing.T) {
	for _, status := range []string{"proposed", "rejected"} {
		for _, order := range []string{"forward", "reverse"} {
			for _, code := range []string{"valid", "selector_missing", "selector_ambiguous"} {
				t.Run(status+"/"+order+"/"+code, func(t *testing.T) {
					files := changeFiles(t, "supersedes", true, true)
					addChange(files, "supersedes")
					setPackStatus(t, files, status)
					replaceFile(t, files, packPath, "Accepted.", status+".")
					switch code {
					case "selector_missing":
						replaceFile(t, files, packSidecar, "Pack records", "Combine records")
					case "selector_ambiguous":
						replaceFile(t, files, packPath, "- Pack records.", "- Pack records.\n- Pack records.")
					}
					p := changeProof(t, files)
					if order == "reverse" {
						reverseIndex(t, files)
						slices.Reverse(p.Acts)
					}
					r := project(t, files, p, db)
					q := r.Paths[db]
					valid := code == "valid"
					want := ReasonSet{}
					account := Positive
					if !valid {
						want[Reason{code, pack}] = struct{}{}
						account = Unmapped
					}
					if !r.Authority["ADR-003"].Manual || r.Report.RecordValid["ADR-003"] != valid ||
						(!valid && !reportReason(r.Report, "ADR-003", pack, "quote", code, false)) ||
						r.Complete != valid || q.Complete != valid || q.Accounts["ADR-003"] != account {
						t.Fatalf("selector proof or coverage lost: %v", r.Markers)
					}
					c := q.Clauses[pack]
					if c.State != Inactive || (c.Citation != nil) != valid || !maps.Equal(c.Incomplete, want) ||
						len(c.Conflict)+len(c.Dependencies)+len(c.Changes) != 0 {
						t.Errorf("inactive selector want %v, got %+v", want, c)
					}
					for _, id := range []string{legacy, store} {
						x := q.Clauses[id]
						if x.State != Governing || x.Citation == nil || x.blocked() || len(x.Changes) != 0 || slices.Contains(x.Dependencies, pack) {
							t.Errorf("inactive selector affected %s: %+v", id, x)
						}
					}
				})
			}
		}
	}
}

func TestClaimConflict(t *testing.T) {
	for _, explained := range []bool{true, false} {
		for _, mode := range []string{"kind", "direction"} {
			t.Run(fmt.Sprintf("%s/explained=%t", mode, explained), func(t *testing.T) {
				files := changeFiles(t, "amends", true, true)
				addChange(files, "amends")
				wrong := `{"id":"ADR-003.wrong","kind":"supersedes","from":"ADR-003.pack","to":"ADR-002.legacy"}`
				if mode == "direction" {
					wrong = `{"id":"ADR-002.wrong","kind":"amends","from":"ADR-002.legacy","to":"ADR-003.pack"}`
					replaceFile(t, files, targetFile, `"relationships": []`, `"relationships": [`+wrong+`]`)
				} else {
					replaceFile(t, files, packSidecar, `"relationships":[`, `"relationships":[`+wrong+",")
				}
				if !explained {
					replaceFile(t, files, packSidecar, `{"id":"ADR-003.link","kind":"amends","from":"ADR-003.pack","to":"ADR-002.legacy"}`, "")
					files[packSidecar] = bytes.ReplaceAll(files[packSidecar], []byte(",]"), []byte("]"))
				}
				r := project(t, files, changeProof(t, files), db)
				owner := "ADR-003"
				if mode == "direction" {
					owner = "ADR-002"
				}
				if r.Report.EdgeState[owner+".wrong"] != Refuted || !reportReason(r.Report, owner, owner+".wrong", "relationships", "relationship_conflict", true) || r.Paths[db].Clauses[pack].State != Governing || len(r.Paths[db].Clauses[pack].Dependencies) != 0 {
					t.Fatalf("wrong edge not isolated %v", r.Report.Findings)
				}
				if !explained {
					assertGap(t, r, "amends")
					return
				}
				c := r.Paths[db].Clauses[legacy]
				if !r.Complete || c.State != Governing || len(c.Changes) != 1 || c.Changes[0].ID != "ADR-003.link" {
					t.Fatalf("refuted claim changed rule %+v", c)
				}
			})
		}
	}
	for _, order := range []string{"forward", "reverse"} {
		t.Run("refuted reverse copy/"+order, func(t *testing.T) {
			files, proof := readExample(t), approvedExample(t)
			replaceFile(t, files, targetPath, `["ADR-003"]`, `["ADR-003","ADR-001"]`)
			replaceFile(t, files, exampleIndex, `"superseded_by": ["ADR-003"]`, `"superseded_by": ["ADR-003","ADR-001"]`)
			if order == "reverse" {
				reverseIndex(t, files)
				slices.Reverse(proof.Acts)
			}
			base := project(t, files, proof, db)
			wantLead(t, base.Report, "supersedes", "ADR-001", "ADR-002", Refuted)
			if !base.Complete || base.Paths[db].Clauses[keep].State != Governing {
				t.Fatalf("refuted lead has force %+v", base.Paths[db])
			}
			const source = "policy/log/001-store.md"
			original := bytes.TrimRight(files[source], "\n")
			for name, suffix := range map[string]string{"final space": " \n", "unicode": "\t\u2003\r\n \n"} {
				t.Run(name, func(t *testing.T) {
					files[source] = append(bytes.Clone(original), suffix...)
					r := project(t, files, proof, db)
					rec := recordAt(t, r.Archive, "ADR-001")
					if !r.Authority["ADR-001"].Manual || rec.RegionSHA256 != base.Archive.Records["ADR-001"].RegionSHA256 {
						t.Fatal("document-end whitespace invalidated the original approval")
					}
					wantLead(t, r.Report, "supersedes", "ADR-001", "ADR-002", Refuted)
					entry := rec.Entries[0]
					padding, _, _ := strings.Cut(suffix, "\n")
					wantRaw := base.Archive.Records["ADR-001"].Entries[0].Raw + strings.TrimSuffix(padding, "\r")
					if rec.Metadata != Strict || entry.Span != (Span{35, 35}) || entry.Raw != wantRaw ||
						!r.Complete || !reflect.DeepEqual(r.Paths[db], base.Paths[db]) {
						t.Fatalf("changed evidence or projection: %s %+v %+v", rec.Metadata, entry, r.Paths[db])
					}
				})
			}
		})
	}
}

func TestDependencyClosure(t *testing.T) {
	t.Run("finished vertex", func(t *testing.T) {
		p := Projection{Clauses: map[string]*Conclusion{
			"a": {State: Governing},
			"b": {State: Governing, Dependencies: []string{"a"}},
		}}
		p.resolve()
		if p.blocked() || p.Clauses["b"].State != Governing {
			t.Fatalf("finished dependency mistaken for a cycle: %v", p.Markers)
		}
	})
	t.Run("overlapping cycles", func(t *testing.T) {
		// Enter c before b via a. Only the active suffix belongs to
		// the cycle, and revisiting a finished branch must not reseed it.
		for _, deps := range [][]string{{"b", "d"}, {"d", "b"}} {
			p := Projection{Clauses: map[string]*Conclusion{
				"a": {State: Governing, Dependencies: []string{"c"}},
				"b": {State: Governing, Dependencies: []string{"d"}},
				"c": {State: Governing, Dependencies: deps},
				"d": {State: Governing, Dependencies: []string{"c"}},
			}}
			p.resolve()
			for id, c := range p.Clauses {
				if c.State != Withheld || !maps.Equal(c.Incomplete, ReasonSet{{"dependency_cycle", "b"}: {}}) {
					t.Errorf("unstable cycle cause at %s: %v", id, c.Markers)
				}
			}
		}
	})
	t.Run("off-path inputs", func(t *testing.T) {
		// Inspect the dependency list before traversal. An absent node
		// must never be queued, even for an otherwise approved claim.
		a := loadExample(t)
		r := Result{Archive: a, Report: Validate(a), Authority: map[string]Authority{"ADR-001": {Manual: true}}}
		view := &Projection{Clauses: map[string]*Conclusion{store: {}, legacy: {}}}
		s := scope{Result: &r, view: view, positive: map[string]*Declaration{"ADR-001": a.Records["ADR-001"].Declaration}}
		s.dependencies()
		s.incoming(nil)
		for _, id := range []string{store, legacy} {
			if deps := view.Clauses[id].Dependencies; len(deps) > 0 {
				t.Errorf("%s requires absent inputs %v", id, deps)
			}
		}
		// Now approve the changer but leave its incorporated clause
		// off path. The missing input must be a reason, never a node.
		r.Authority["ADR-003"] = Authority{Manual: true}
		s.positive["ADR-003"] = a.Records["ADR-003"].Declaration
		view.Clauses[pack] = &Conclusion{State: Governing}
		s.dependencies()
		if c := view.Clauses[pack]; len(c.Dependencies) != 0 || !includes(c.Incomplete, "unavailable_dependency", formatID) {
			t.Errorf("off-path incorporation queued or lost: %+v", c)
		}
	})
	t.Run("repeated selector", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		const source = "policy/log/001-store.md"
		const quote = "- Store each record.\n  - Preserve its key."
		replaceFile(t, files, source, quote, quote+"\n"+quote)
		replaceProof(p, "ADR-001", files[source], nil)
		r := project(t, files, p, db)
		record := recordAt(t, r.Archive, "ADR-001")
		q := r.Paths[db]
		c := q.Clauses[store]
		if !r.Authority["ADR-001"].Manual || record.Valid || record.Selectors[store] != (Selection{Count: 2}) ||
			r.Report.Valid || r.Report.RecordValid["ADR-001"] || !reportReason(r.Report, "ADR-001", store, "quote", "selector_ambiguous", false) ||
			r.Complete || q.Complete || q.Accounts["ADR-001"] != Unmapped || c.Citation != nil || c.State != Withheld ||
			!maps.Equal(c.Incomplete, ReasonSet{{"selector_ambiguous", store}: {}}) || len(c.Changes) != 0 {
			t.Fatalf("ambiguous selector %+v conclusion %+v findings %v", record.Selectors[store], c, r.Report.Findings)
		}
		for _, id := range []string{formatID, online, offline, pack, keep} {
			if sibling := q.Clauses[id]; sibling.State != Governing || sibling.Citation == nil {
				t.Errorf("ambiguity leaked to %s %+v", id, sibling)
			}
		}
	})
	t.Run("competing approvals alone", func(t *testing.T) {
		p := approvedExample(t)
		x := alternate(p.Catalog, "b")
		p.Acts = append(p.Acts, approval(x, 2))
		r := project(t, readExample(t), p, "tools/report")
		c := r.Paths["tools/report"].Clauses["ADR-004.inspect"]
		if c.State != Withheld || len(c.Incomplete) != 0 || !maps.Equal(r.Conflict, c.Conflict) || !maps.Equal(c.Conflict, ReasonSet{{"competing_approval", toolsDigest}: {}, {"competing_approval", x}: {}}) {
			t.Fatalf("competition alone %+v", c)
		}
	})
	t.Run("inactive incorporation", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		replaceFile(t, files, "policy/log/001-store.md", "status: accepted", "status: proposed")
		replaceFile(t, files, "policy/log/001-store.md", "Accepted for src.", "Proposed.")
		replaceFile(t, files, exampleIndex, `001-store.md", "status": "accepted"`, `001-store.md", "status": "proposed"`)
		replaceProof(p, "ADR-001", files["policy/log/001-store.md"], nil)
		r := project(t, files, p, db)
		c := r.Paths[db].Clauses[pack]
		if c.State != Withheld || !includes(c.Incomplete, "unavailable_dependency", formatID) || len(c.Dependencies) != 0 || r.Paths[db].Clauses[formatID].State != Inactive {
			t.Fatalf("inactive incorporation %+v", c)
		}
	})

	t.Run("invalid qualifier target", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		replaceFile(t, files, storeFile, `"qualifies": ["ADR-001.store"]`, `"qualifies": ["ADR-001.offline"]`)
		replaceProof(p, "ADR-001", nil, files[storeFile])
		r := project(t, files, p, db)
		c := r.Paths[db].Clauses[offline]
		if r.Report.Valid || len(c.Dependencies) != 0 || c.State != Governing || !includes(r.Paths[db].Clauses[online].Incomplete, "unresolved_qualifier", online) {
			t.Fatalf("invalid qualifier dependency %+v", c)
		}
	})
	t.Run("bounded diamond", func(t *testing.T) {
		p := Projection{Clauses: map[string]*Conclusion{
			"a": {Markers: Markers{Conflict: ReasonSet{{"first", "a"}: {}}}},
			"b": {Markers: Markers{Incomplete: ReasonSet{{"late", "b"}: {}}}},
			"c": {}, "d": {},
		}}
		graph := map[string][]string{"a": {"b", "c"}, "b": {"d"}, "c": {"d"}}
		if got := p.propagate([]string{"a", "b", "c", "d"}, graph); got != 6 || !includes(p.Clauses["d"].Conflict, "first", "a") || !includes(p.Clauses["d"].Incomplete, "late", "b") {
			t.Fatalf("processed %d states, want six distinct pairs, join=%v", got, p.Clauses["d"].Markers)
		}
	})
	t.Run("late causes", func(t *testing.T) {
		p := Projection{Clauses: map[string]*Conclusion{
			"a": {Markers: Markers{Conflict: ReasonSet{{"dispute", "a"}: {}}, Incomplete: ReasonSet{{"gap", "a"}: {}}}},
			"b": {Markers: Markers{Conflict: ReasonSet{{"dispute", "b"}: {}}, Incomplete: ReasonSet{{"gap", "b"}: {}}}},
			"c": {}, "d": {}, "e": {},
		}}
		graph := map[string][]string{"a": {"c", "d"}, "b": {"d"}, "c": {"d"}, "d": {"e"}}
		want := Markers{Conflict: ReasonSet{{"dispute", "a"}: {}, {"dispute", "b"}: {}}, Incomplete: ReasonSet{{"gap", "a"}: {}, {"gap", "b"}: {}}}
		if n := p.propagate([]string{"a", "b", "c", "d", "e"}, graph); n != 14 || !reflect.DeepEqual(p.Clauses["e"].Markers, want) {
			t.Fatalf("late causes processed %d events, want 14 and %v at e, got %v", n, want, p.Clauses["e"].Markers)
		}
	})
	t.Run("only applicable qualifiers", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		replaceFile(t, files, storeFile, `"kind": "condition", "paths": ["src/**"]`, `"kind": "condition", "paths": ["src/other"]`)
		replaceProof(p, "ADR-001", nil, files[storeFile])
		r := project(t, files, p, db)
		if !r.Complete || !slices.Equal(r.Paths[db].Clauses[store].Dependencies, []string{offline, pack}) {
			t.Fatalf("qualifiers %+v", r.Paths[db].Clauses[store])
		}
	})
	t.Run("off-path rule", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		replaceFile(t, files, storeFile, `"kind": "rule", "paths": ["src/**"]`, `"kind": "rule", "paths": ["src/other"]`)
		replaceProof(p, "ADR-001", nil, files[storeFile])
		r := project(t, files, p, db)
		c := r.Paths[db].Clauses
		if !r.Complete || c[store] != nil || c[online].State != Governing || c[offline].State != Governing {
			t.Fatalf("qualifiers introduced an off-path rule %+v", c[store])
		}
	})
	t.Run("repeated qualification", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		replaceFile(t, files, storeFile, `"qualifies": ["ADR-001.store"]`, `"qualifies": ["ADR-001.store","ADR-001.store"]`)
		replaceProof(p, "ADR-001", nil, files[storeFile])
		r := project(t, files, p, db)
		if deps := r.Paths[db].Clauses[store].Dependencies; !r.Complete || !slices.Equal(deps, []string{offline, online, pack}) {
			t.Fatalf("expected one dependency per qualifier, got %v", deps)
		}
	})
	t.Run("incorporated clause outside path", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		replaceFile(t, files, storeFile, `"paths": ["src/**"], "heading_path": ["Decision", "Encoding"]`, `"paths": ["src/other"], "heading_path": ["Decision", "Encoding"]`)
		replaceProof(p, "ADR-001", nil, files[storeFile])
		r := project(t, files, p, db)
		if r.Complete || !includes(r.Paths[db].Clauses[store].Incomplete, "unavailable_dependency", formatID) || r.Paths[db].Clauses[legacy].State != Withheld || r.Paths[db].Clauses[keep].State != Governing {
			t.Fatalf("missing incorporation %+v", r.Paths[db])
		}
	})

	for _, tc := range []struct{ name, file, from, to, code, cause, affected, independent string }{
		{"failed selector", storeFile, "- Store each record.", "Missing.", "selector_missing", store, store, formatID},
		{"qualifier failure", storeFile, "When online", "While online", "selector_missing", online, store, formatID},
		{"failed change", packSidecar, "Pack records", "Combine records", "selector_missing", pack, legacy, keep},
		{"missing target", packSidecar, formatID, "ADR-001.unknown", "unresolved_to", "ADR-003.encoding", store, keep},
		{"missing from", packSidecar, `"from": "ADR-003.pack"`, `"from": "ADR-003.unknown"`, "unresolved_from", "ADR-003.extend", store, keep},
		{"failed qualifier reference", storeFile, `"qualifies": ["ADR-001.store"]`, `"qualifies": ["ADR-001.store","ADR-001.none"]`, "unresolved_qualifier", online, store, keep},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files, p := readExample(t), approvedExample(t)
			replaceFile(t, files, tc.file, tc.from, tc.to)
			replaceProof(p, clauseOwner(tc.cause), nil, files[tc.file])
			r := project(t, files, p, db)
			if got := r.Paths[db].Accounts[clauseOwner(tc.cause)]; got != Unmapped {
				t.Fatalf("%s invalid declaration granted %s coverage", tc.cause, got)
			}
			c := r.Paths[db].Clauses[tc.affected]
			if r.Report.Valid || r.Complete || !r.Authority[clauseOwner(tc.cause)].Manual || c == nil || c.State != Withheld || !includes(c.Incomplete, tc.code, tc.cause) || r.Paths[db].Clauses[tc.independent].State != Governing {
				t.Fatalf("%s blocker %s at %+v, gaps=%v", tc.code, tc.cause, c, r.Markers)
			}
			if tc.cause == pack && (!includes(c.Incomplete, "unexplained_supersedes", "ADR-003") || !includes(r.Paths[db].Clauses[store].Incomplete, "unexplained_amends", "ADR-003")) {
				t.Fatalf("missing C4 on failed change %+v", c)
			}
			if tc.code == "selector_missing" {
				owner := clauseOwner(tc.cause)
				if r.Report.RecordValid[owner] || !reportReason(r.Report, owner, tc.cause, "quote", tc.code, false) ||
					r.Archive.Records[owner].Selectors[tc.cause] != (Selection{}) || r.Paths[db].Clauses[tc.cause].Citation != nil {
					t.Fatalf("missing selector %s had credit or lost its diagnostic", tc.cause)
				}
			}
		})
	}
	t.Run("mutual incorporation", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		replaceFile(t, files, storeFile, `"relationships": []`, `"relationships": [{"id":"ADR-001.return","kind":"incorporates","from":"ADR-001.format","to":"ADR-003.pack"}]`)
		replaceProof(p, "ADR-001", nil, files[storeFile])
		r := project(t, files, p, db)
		for _, id := range []string{pack, formatID, store, legacy} {
			c := r.Paths[db].Clauses[id]
			if !r.Report.Valid || r.Complete || c.State != Withheld || !maps.Equal(c.Incomplete, ReasonSet{{"dependency_cycle", formatID}: {}}) || len(c.Changes) > 0 {
				t.Fatalf("cycle %s %+v", id, c)
			}
		}
		if r.Paths[db].Clauses[keep].State != Governing {
			t.Fatal("cycle leaked")
		}
	})
	for _, cycle := range []bool{false, true} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("diamond/cycle=%t/reverse=%t", cycle, reverse), func(t *testing.T) {
				files, p := readExample(t), approvedExample(t)
				edges := []string{
					`{"id":"ADR-001.first","kind":"incorporates","from":"ADR-001.online","to":"ADR-002.legacy"}`,
					`{"id":"ADR-001.second","kind":"incorporates","from":"ADR-001.offline","to":"ADR-002.legacy"}`,
				}
				tail := []string{`{"id":"ADR-002.tail","kind":"incorporates","from":"ADR-002.legacy","to":"ADR-004.inspect"}`}
				if cycle {
					tail = append(tail, `{"id":"ADR-002.back","kind":"incorporates","from":"ADR-002.legacy","to":"ADR-001.online"}`)
				}
				if reverse {
					slices.Reverse(edges)
					slices.Reverse(tail)
				}
				replaceFile(t, files, storeFile, `"relationships": []`, `"relationships": [`+strings.Join(edges, ",")+`]`)
				replaceFile(t, files, targetFile, `"relationships": []`, `"relationships": [`+strings.Join(tail, ",")+`]`)
				files[toolsFile] = bytes.ReplaceAll(files[toolsFile], []byte("tools/**"), []byte("src/**"))
				replaceProof(p, "ADR-001", nil, files[storeFile])
				replaceProof(p, "ADR-002", nil, files[targetFile])
				replaceProof(p, "ADR-004", nil, files[toolsFile])
				exact := p.Acts[len(p.Acts)-1].Replacement
				competitor := alternate(p.Catalog, "a")
				p.Acts = append(p.Acts, approval(competitor, 3))
				p.Issues[toolsIssue] = issueEvidence{p.Repo, false}
				if reverse {
					slices.Reverse(p.Acts)
				}
				r := project(t, files, p, db)
				want := Markers{Conflict: ReasonSet{{"competing_approval", exact}: {}, {"competing_approval", competitor}: {}}, Incomplete: ReasonSet{{"incomplete_location", toolsIssue}: {}}}
				if cycle {
					want.Incomplete[Reason{"dependency_cycle", online}] = struct{}{}
				}
				for _, id := range []string{store, online, offline, legacy} {
					c := r.Paths[db].Clauses[id]
					if c == nil || !reflect.DeepEqual(c.Markers, want) || c.State != Withheld || !r.Report.Valid || r.Complete {
						t.Fatalf("%s got %+v want %v", id, c, want)
					}
				}
				if r.Paths[db].Clauses[keep].State != Governing || r.Paths[db].Clauses[pack].State != Governing {
					t.Fatal("unrelated siblings withheld")
				}
			})
		}
	}
}

func TestUnapprovedChange(t *testing.T) {
	for _, kind := range []string{"amends", "supersedes", "incorporates"} {
		t.Run(kind, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, targetFile, `"relationships": []`, `"relationships": [{"id":"ADR-002.new","kind":"`+kind+`","from":"ADR-002.keep","to":"ADR-001.format"}]`)
			r := project(t, files, approvedExample(t), db)
			q := r.Paths[db]
			if r.Complete || q.Complete || q.Accounts["ADR-002"] != Unmapped || !includes(q.Incomplete, "missing_exact", "ADR-002") || q.Clauses[keep].State != Withheld {
				t.Fatalf("lost unapproved gap: %v", q.Markers)
			}
			if kind == "incorporates" && slices.Contains(q.Clauses[keep].Dependencies, formatID) {
				t.Errorf("unapproved incorporation made %s depend on %s", keep, formatID)
			}
			for _, id := range []string{formatID, pack, store} {
				c := q.Clauses[id]
				if c.State != Governing || slices.Contains(c.Dependencies, keep) {
					t.Errorf("candidate %s reached %s: %s %v", kind, id, c.State, c.Markers)
				}
			}
		})
	}
}

func TestDanglingChange(t *testing.T) {
	t.Run("invalid claims", testInvalidEffects)
	for _, outside := range []bool{false, true} {
		t.Run(fmt.Sprintf("refuted alone/outside=%t", outside), func(t *testing.T) {
			// Remove even the independent amendment to store so no
			// other lead can withhold it outside positive scope.
			files := changeFiles(t, "supersedes", true, true)
			addChange(files, "supersedes")
			replaceFile(t, files, packSidecar, `"relationships":[`, `"relationships":[{"id":"ADR-003.bad","kind":"supersedes","from":"ADR-003.missing","to":"ADR-001.store"},`)
			if outside {
				replaceFile(t, files, packSidecar, "src/**", "elsewhere/**")
			}
			r := project(t, files, changeProof(t, files), db)
			wantInvalidChange(t, r.Report, Relationship{"ADR-003.bad", "supersedes", "ADR-003.missing", store}, "from", "unresolved_from", true)
			q := r.Paths[db]
			for _, id := range []string{store, formatID} {
				c := q.Clauses[id]
				if !r.Authority["ADR-003"].Manual || q.Accounts["ADR-003"] != Unmapped || c.State != Governing || c.Citation == nil || len(c.Changes) != 0 {
					t.Errorf("refuted source affected %s: %+v", id, c)
				}
			}
		})
	}
	t.Run("missing both", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packSidecar, `"relationships": [`, `"relationships": [{"id":"ADR-003.bad","kind":"supersedes","from":"ADR-003.missing","to":"ADR-002.missing"},`)
		r := project(t, files, changeProof(t, files), db)
		q := r.Paths[db]
		for _, id := range []string{legacy, keep} {
			c := q.Clauses[id]
			if !r.Authority["ADR-003"].Manual || q.Accounts["ADR-003"] != Unmapped || c.State != Withheld || c.Citation == nil || len(c.Changes) > 0 ||
				!maps.Equal(c.Incomplete, ReasonSet{{"unresolved_from", "ADR-003.bad"}: {}, {"unresolved_to", "ADR-003.bad"}: {}, {"unexplained_supersedes", "ADR-003"}: {}}) ||
				q.Clauses[formatID].State != Governing || q.Clauses[store].State != Governing {
				t.Errorf("lost endpoint or leaked uncertainty at %s: %+v", id, c)
			}
		}
	})
	t.Run("residual boundary", func(t *testing.T) {
		// Check the collector independently. Normal accounting also
		// denies residual credit for a structurally invalid declaration.
		const claim = "ADR-003.typo"
		a := loadExample(t)
		a.Records["ADR-003"].Declaration.Relationships = []Relationship{{claim, "amends", pack, "ADR-002.typo"}}
		s := scope{
			Result: &Result{Archive: a, Report: Report{Invalid: map[string]bool{claim: true}}, Authority: map[string]Authority{"ADR-003": {Manual: true}}},
			view:   &Projection{Accounts: map[string]Accounting{"ADR-003": Residual}},
			claims: map[string]Markers{claim: {Incomplete: ReasonSet{{"unresolved_to", claim}: {}}}},
		}
		if got := s.dependencies(); len(got) != 0 {
			t.Fatalf("residual source contributed a possible change %v", got)
		}
	})
	const dangling = `{"id":"ADR-003.typo","kind":"supersedes","from":"ADR-003.pack","to":"ADR-002.kept"}`
	const valid = `{"id": "ADR-003.replace", "kind": "supersedes", "from": "ADR-003.pack", "to": "ADR-002.legacy"}`
	for _, order := range []string{"forward", "reverse"} {
		t.Run("disputed outside scope/"+order, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packSidecar, `"scope": ["src/**"]`, `"scope": ["elsewhere/**"]`)
			replaceFile(t, files, packPath, packLine, packLine+"\n"+strings.Replace(packLine, `["ADR-002"]`, "[]", 1))
			edges := []string{valid, dangling}
			if order == "reverse" {
				slices.Reverse(edges)
				reverseIndex(t, files)
			}
			replaceFile(t, files, packSidecar, valid, strings.Join(edges, ","))
			const inspect = "ADR-004.inspect"
			files[toolsFile] = bytes.ReplaceAll(files[toolsFile], []byte("tools/**"), []byte("src/**"))
			replaceFile(t, files, toolsFile, `"relationships": []`, `"relationships": [{"id":"ADR-004.use","kind":"incorporates","from":"ADR-004.inspect","to":"ADR-002.legacy"}]`)
			p := changeProof(t, files)
			replaceProof(p, "ADR-004", nil, files[toolsFile])
			if order == "reverse" {
				slices.Reverse(p.Acts)
			}
			r := project(t, files, p, db)
			q := r.Paths[db]
			edge := Relationship{"ADR-003.replace", "supersedes", pack, legacy}
			wantEdge(t, r.Report, edge, Disputed)
			wantInvalidChange(t, r.Report, Relationship{"ADR-003.typo", edge.Kind, pack, "ADR-002.kept"}, "to", "unresolved_to", false)
			wantEdge(t, r.Report, Relationship{"ADR-004.use", "incorporates", inspect, legacy}, Supported)
			lead := wantLead(t, r.Report, edge.Kind, "ADR-003", "ADR-002", Disputed)
			if !slices.Equal(lead.Matches, []Relationship{edge}) || !slices.Contains(r.Report.Unexplained, lead) ||
				!r.Authority[lead.From].Manual || !r.Authority["ADR-004"].Manual || q.Accounts[lead.From] != Unmapped ||
				r.Complete || q.Complete || q.Clauses[pack] != nil {
				t.Fatalf("unexpected proof, scope or lead: %+v", lead)
			}
			if !slices.Equal(q.Clauses[inspect].Dependencies, []string{legacy}) || len(q.Clauses[legacy].Dependencies) != 0 ||
				q.Clauses[formatID].State != Governing || q.Clauses[formatID].Citation == nil {
				t.Fatal("lost incorporation or changed independent format rule")
			}
			for _, id := range []string{legacy, inspect, keep} {
				conflicts := ReasonSet{{"metadata_conflict", lead.From}: {}}
				gaps := ReasonSet{{"metadata_uncertain", lead.From}: {}, {"unexplained_supersedes", lead.From}: {}, {"unresolved_to", "ADR-003.typo"}: {}}
				if id != keep {
					conflicts[Reason{"relationship_conflict", edge.ID}] = struct{}{}
					gaps[Reason{"relationship_uncertain", edge.ID}] = struct{}{}
				}
				c := q.Clauses[id]
				if c.State != Withheld || c.Citation == nil || len(c.Changes) != 0 || !maps.Equal(c.Conflict, conflicts) || !maps.Equal(c.Incomplete, gaps) {
					t.Errorf("%s want conflicts %v gaps %v, got %+v", id, conflicts, gaps, c)
				}
			}
		})
		for _, tc := range []struct{ name, edge, target, code string }{
			{"copy only", strings.Replace(dangling, "ADR-002.kept", "ADR-001.typo", 1), store, "unresolved_to"},
			{"unmapped missing source", `{"id":"ADR-003.typo","kind":"supersedes","from":"ADR-003.unknown","to":"ADR-002.keep"}`, keep, "unresolved_from"},
		} {
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				files := readExample(t)
				edges := []string{tc.edge, valid}
				if order == "reverse" {
					slices.Reverse(edges)
					reverseIndex(t, files)
				}
				replaceFile(t, files, packSidecar, valid, strings.Join(edges, ","))
				if tc.code == "unresolved_to" {
					replaceFile(t, files, packPath, packLine, "")
				} else {
					files[packSidecar] = bytes.ReplaceAll(files[packSidecar], []byte("src/**"), []byte("elsewhere/**"))
				}
				p := changeProof(t, files)
				if order == "reverse" {
					slices.Reverse(p.Acts)
				}
				r := project(t, files, p, db)
				q := r.Paths[db]
				const claim = "ADR-003.typo"
				c := q.Clauses[tc.target]
				if !r.Authority["ADR-003"].Manual || q.Accounts["ADR-003"] != Unmapped || !r.Report.Invalid[claim] ||
					r.Report.EdgeState[claim] != "" || c.State != Withheld || !includes(c.Incomplete, tc.code, claim) ||
					!includes(c.Incomplete, "unexplained_supersedes", "ADR-003") || len(c.Changes) != 0 {
					t.Fatalf("claim %s, %s %+v", r.Report.EdgeState[claim], tc.target, c)
				}
				if tc.code == "unresolved_from" && (q.Clauses[pack] != nil || includes(q.Clauses[legacy].Incomplete, tc.code, claim) ||
					!includes(q.Clauses[legacy].Incomplete, "unexplained_supersedes", "ADR-003") || q.Clauses[formatID].State != Governing) {
					t.Fatal("missing source leaked to unrelated clauses")
				}
			})
		}
	}
	t.Run("0124e0d0", func(t *testing.T) {
		clean := project(t, readExample(t), approvedExample(t), db)
		for _, target := range []string{"ADR-001.typo", store} {
			for _, order := range []string{"forward", "reverse"} {
				t.Run(target+"/"+order, func(t *testing.T) {
					files := readExample(t)
					edge := strings.Replace(dangling, "ADR-002.kept", target, 1)
					edges := []string{edge, valid}
					if order == "reverse" {
						slices.Reverse(edges)
						reverseIndex(t, files)
					}
					replaceFile(t, files, packSidecar, valid, strings.Join(edges, ","))
					p := changeProof(t, files)
					if order == "reverse" {
						slices.Reverse(p.Acts)
					}
					r := project(t, files, p, db)
					q := r.Paths[db]
					if !r.Authority["ADR-003"].Manual {
						t.Fatal("changed sidecar lacks fresh approval")
					}
					for id, want := range clean.Paths[db].Clauses {
						if got := q.Clauses[id]; !reflect.DeepEqual(got, want) {
							t.Errorf("refuted change reached %s: %s changes=%v causes=%v, want %s", id, got.State, got.Changes, got.Markers, want.State)
						}
					}
					const claim = "ADR-003.typo"
					missing := target != store
					if r.Report.Valid == missing || r.Report.RecordValid["ADR-003"] == missing || r.Report.Invalid[claim] != missing ||
						reportReason(r.Report, "ADR-003", claim, "to", "unresolved_to", false) != missing ||
						r.Complete == missing || q.Complete == missing || (q.Accounts["ADR-003"] == Unmapped) != missing ||
						includes(q.Incomplete, "invalid_record", "ADR-003") != missing || includes(q.Incomplete, "unmapped", "ADR-003") != missing {
						t.Errorf("structural and coverage accounting invalid=%v complete=%t account=%s gaps=%v", r.Report.Invalid, r.Complete, q.Accounts["ADR-003"], q.Incomplete)
					}
					if len(r.Report.LeadsFrom["ADR-003"]) != 2 || !reflect.DeepEqual(r.Report.Outgoing, clean.Report.Outgoing) ||
						!reflect.DeepEqual(r.Report.Incoming, clean.Report.Incoming) {
						t.Errorf("refuted claim altered supported edges %v", r.Report.Outgoing)
					}
					wantEdge(t, r.Report, Relationship{claim, "supersedes", pack, target}, Refuted)
				})
			}
		}
	})
	t.Run("incorporation", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packSidecar, valid, strings.Replace(dangling, "supersedes", "incorporates", 1)+","+valid)
		c := project(t, files, changeProof(t, files), db).Paths[db].Clauses
		if c[keep].State != Governing || !includes(c[pack].Incomplete, "unresolved_to", "ADR-003.typo") {
			t.Fatalf("incorporation doubt crossed to its target: %+v", c[keep])
		}
	})
	amend := strings.Replace(dangling, "supersedes", "amends", 1)
	t.Run("inactive dangling source", func(t *testing.T) {
		files := readExample(t)
		setPackStatus(t, files, "rejected")
		replaceFile(t, files, packPath, "Accepted.", "Rejected.")
		replaceFile(t, files, packSidecar, valid, amend+","+valid)
		r := project(t, files, changeProof(t, files), db)
		c := r.Paths[db].Clauses
		if !r.Authority["ADR-003"].Manual || c[pack].State != Inactive || c[keep].State != Governing || c[legacy].State != Governing {
			t.Fatalf("inactive source affected legacy rules %+v %+v", c[legacy], c[keep])
		}
	})
	for _, kind := range []string{"amends", "supersedes"} {
		t.Run("silent/"+kind, func(t *testing.T) {
			files := changeFiles(t, kind, false, false)
			replaceFile(t, files, packPath, changeLine(kind), "")
			addChange(files, kind)
			replaceFile(t, files, packSidecar, legacy, "ADR-002.absent")
			r := project(t, files, changeProof(t, files), db)
			if len(r.Report.LeadsFrom["ADR-003"]) != 0 || !includes(r.Paths[db].Clauses[legacy].Incomplete, "unresolved_to", "ADR-003.link") {
				t.Fatalf("silent source lost dangling %s: %v", kind, r.Markers)
			}
			assertGap(t, r, kind)
		})
	}
	for _, tc := range []struct {
		name, edges, kind string
		offPath           bool
	}{
		{"unmapped first", dangling + "," + valid, "supersedes", true},
		{"unmapped last", valid + "," + dangling, "supersedes", true},
		{"mixed amendment", amend + "," + valid, "amends", false},
		{"mixed amendment last", valid + "," + amend, "amends", false},
		{"unmapped amendment", valid + "," + amend, "amends", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packSidecar, valid, tc.edges)
			if tc.offPath {
				files[packSidecar] = bytes.ReplaceAll(files[packSidecar], []byte("src/**"), []byte("elsewhere/**"))
			}
			r := project(t, files, changeProof(t, files), db)
			q := r.Paths[db]
			c := q.Clauses[keep]
			if !r.Authority["ADR-003"].Manual || q.Accounts["ADR-003"] != Unmapped || q.Complete ||
				q.Clauses[formatID].State != Governing || (q.Clauses[pack] == nil) != tc.offPath {
				t.Fatalf("wrong scope: %+v", q)
			}
			if c.State != Withheld || c.Citation == nil || !includes(c.Incomplete, "unresolved_to", "ADR-003.typo") ||
				!includes(c.Incomplete, "unexplained_"+tc.kind, "ADR-003") {
				t.Errorf("possible target %s is %s: %v", keep, c.State, c.Markers)
			}
			if !tc.offPath {
				if q.Clauses[store].State != Governing || q.Clauses[pack].State != Governing {
					t.Fatal("dangling amendment crossed record boundary")
				}
				unapproved := project(t, files, approvedExample(t), db).Paths[db].Clauses[keep]
				if includes(unapproved.Incomplete, "unresolved_to", "ADR-003.typo") || !includes(unapproved.Incomplete, "unexplained_supersedes", "ADR-003") {
					t.Errorf("candidate changed independent record evidence: %v", unapproved.Markers)
				}
			}
		})
	}
	for name, edges := range map[string]string{"alone": dangling, "first": dangling + "," + valid, "last": valid + "," + dangling} {
		t.Run(name, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packSidecar, valid, edges)
			r := project(t, files, changeProof(t, files), db)
			c := r.Paths[db].Clauses
			if !r.Authority["ADR-003"].Manual || r.Complete || !r.Report.Invalid["ADR-003.typo"] || c[pack].State != Governing ||
				c[formatID].State != Governing || c[store].State != Governing || len(c[store].Changes) != 1 {
				t.Fatalf("wrong scope: %v", r.Markers)
			}
			for _, id := range []string{keep, legacy} {
				x := c[id]
				if x.Citation == nil || x.State != Withheld || len(x.Changes) != 0 || !includes(x.Incomplete, "unexplained_supersedes", "ADR-003") || !includes(x.Incomplete, "unresolved_to", "ADR-003.typo") {
					t.Errorf("dangling target left %s %s: %v", id, x.State, x.Markers)
				}
			}
		})
	}
}

func TestDisplacedDependency(t *testing.T) {
	// A blocked supersession cannot itself seed displaced_dependency.
	// Isolate direct and inherited blockers before the final reason propagation.
	for _, cause := range []string{"a", "b", "c"} {
		t.Run("withheld/"+cause, func(t *testing.T) {
			p := Projection{Clauses: map[string]*Conclusion{
				"a": {State: Governing},
				"b": {State: Governing, Dependencies: []string{"a"}},
				"c": {State: Governing, Dependencies: []string{"b"}, Changes: []Relationship{{"link", "supersedes", "b", "c"}}},
				"d": {State: Governing, Dependencies: []string{"c"}},
			}}
			want := ReasonSet{{"selector_missing", cause}: {}}
			p.Clauses[cause].Incomplete = maps.Clone(want)
			p.resolve()
			if c := p.Clauses["d"]; c.State != Withheld || !maps.Equal(c.Incomplete, want) {
				t.Fatalf("unproved supersession displaced dependency: %+v", c)
			}
		})
	}
	t.Run("chain", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, targetFile, `"relationships": []`, `"relationships": [
			{"id":"ADR-002.one","kind":"supersedes","from":"ADR-002.legacy","to":"ADR-002.keep"},
			{"id":"ADR-002.two","kind":"supersedes","from":"ADR-002.keep","to":"ADR-001.online"}]`)
		r := project(t, files, changeProof(t, files), db)
		for _, id := range []string{keep, online, store} {
			c := r.Paths[db].Clauses[id]
			if c.State != Withheld || len(c.Changes) != 0 || !maps.Equal(c.Incomplete, ReasonSet{{"displaced_dependency", legacy}: {}}) {
				t.Errorf("unproven successor at %s: %s %v", id, c.State, c.Incomplete)
			}
		}
	})
	for _, tc := range []struct{ role, file, kind, from, to, displaced, dependent string }{
		{"amender", targetFile, "amends", legacy, store, legacy, store},
		{"superseder", targetFile, "supersedes", legacy, keep, legacy, keep},
		{"incorporation", targetFile, "incorporates", keep, legacy, legacy, keep},
		{"qualifier", storeFile, "supersedes", formatID, online, online, store},
	} {
		t.Run(tc.role, func(t *testing.T) {
			files, p := readExample(t), approvedExample(t)
			owner := clauseOwner(tc.from)
			edge := fmt.Sprintf(`{"id":"%s.new","kind":"%s","from":"%s","to":"%s"}`, owner, tc.kind, tc.from, tc.to)
			replaceFile(t, files, tc.file, `"relationships": []`, `"relationships": [`+edge+`]`)
			replaceProof(p, owner, nil, files[tc.file])
			r := project(t, files, p, db)
			c := r.Paths[db].Clauses
			x := c[tc.dependent]
			if !r.Report.Valid || c[tc.displaced].State != Displaced || c[pack].State != Governing || c[formatID].State != Governing || c[offline].State != Governing {
				t.Fatalf("lost independent facts: %v", r.Report.Findings)
			}
			if r.Complete || x.State != Withheld || x.Citation == nil || len(x.Changes) != 0 || !includes(x.Incomplete, "displaced_dependency", tc.displaced) {
				t.Fatalf("%s depends on displaced %s: complete=%t state=%s changes=%v gaps=%v", tc.dependent, tc.displaced, r.Complete, x.State, x.Changes, x.Incomplete)
			}
		})
	}
}

// A missing result says nothing about why the declaration could not be
// fetched. Keep source evidence fixed while varying only the read outcome.
func testLostDeclaration(t *testing.T) {
	const id = "ADR-003"
	for _, status := range []string{"proposed", "rejected"} {
		for _, mode := range []string{"404", "nil", "empty", "unreadable"} {
			for _, evidence := range []string{"stale", "batch", "uncertain retirement", "unresolved", "current", "legacy", "withdrawn"} {
				t.Run(strings.Join([]string{status, mode, evidence}, "/"), func(t *testing.T) {
					files, p := readExample(t), approvedExample(t)
					setPackStatus(t, files, status)
					replaceFile(t, files, packPath, "Accepted.", status+".")
					s := exampleStatements()[id]
					old := putStatement(p.Catalog, s)
					var causes []Reason
					switch evidence {
					case "stale", "batch", "uncertain retirement":
						causes = append(causes, Reason{"stale_region", old})
						if evidence == "batch" {
							p.Acts = slices.DeleteFunc(p.Acts, func(a act) bool { return a.Current.Issue == s.Issue })
							p.Acts = append(p.Acts, batchApproval(putManifest(p.Catalog, old, toolsDigest), 1))
						}
						if evidence == "uncertain retirement" {
							a := exampleAct("withdraw", s.Issue, old, "", 2)
							a.Seat.Unmarked = false
							p.Acts = append(p.Acts, a)
							causes = append(causes, Reason{"seat_mark", a.Current.ID})
						}
					case "current":
						replaceProof(p, id, files[packPath], nil)
						causes = append(causes, Reason{"unknown_declaration", p.Acts[len(p.Acts)-1].Replacement})
					case "withdrawn":
						p.Acts = append(p.Acts, exampleAct("withdraw", s.Issue, old, "", 2))
					case "legacy", "unresolved":
						p.Acts = slices.DeleteFunc(p.Acts, func(a act) bool { return a.Current.Issue == s.Issue })
						if evidence == "unresolved" {
							a := exampleAct("withdraw", s.Issue, old, "", 2)
							a.Seat.Unmarked = false
							p.Acts = append(p.Acts, a)
							causes = append(causes, Reason{"seat_mark", a.Current.ID})
						}
					}
					f := &recordingFetcher{files: files}
					state := Absent
					switch mode {
					case "404":
						delete(files, packSidecar)
					case "nil":
						f.noContent = packSidecar
					case "empty":
						files[packSidecar], state = []byte{}, Empty
					case "unreadable":
						f.fail, state = packSidecar, Unreadable
					}
					r := runCheck(t, f, p, exampleCommit, db, "tools/report")
					q := r.Paths[db]
					b := r.Archive.Records[id]
					if len(f.reads) != 9 || p.requests != 1 || b.Sidecar.State != state || string(b.Status) != status || r.Authority[id].Manual || q.Accounts[id] != Unmapped || q.Complete || r.Complete ||
						!includes(q.Incomplete, "unmapped", id) || !includes(q.Incomplete, "declaration_"+string(state), packSidecar) || !includes(q.Incomplete, "missing_exact", id) {
						t.Fatalf("lost file observation or coverage gap: %s %v reads=%v", b.Sidecar.State, q.Markers, f.reads)
					}
					if !slices.Contains(f.reads, fileRead{packSidecar, exampleCommit, exampleRequest().Repo}) || r.Paths["tools/report"].Clauses["ADR-004.inspect"].State != Governing || q.Accounts["ADR-004"] != Residual {
						t.Fatal("lost pinned read or independent approval")
					}
					checkProof(t, r.Authority[id], false, nil, append(causes, Reason{"missing_exact", id})...)
					checkProof(t, r.Authority["ADR-004"], true, exactTools())
					inactive := state == Absent && (evidence == "current" || evidence == "legacy" || evidence == "withdrawn")
					for key, kind := range map[string]string{store: "amends", legacy: "supersedes"} {
						c := q.Clauses[key]
						if c.Citation == nil || len(c.Changes) != 0 {
							t.Errorf("lost citation or retained change at %s: %+v", key, c)
						}
						if inactive {
							if c.State != Governing || c.blocked() {
								t.Errorf("confirmed inactive source blocked %s: %+v", key, c)
							}
						} else if c.State != Withheld || !includes(c.Incomplete, "unexplained_"+kind, id) || !includes(c.Incomplete, "missing_exact", id) {
							t.Errorf("read ambiguity released %s or lost %s: state=%s reasons=%v", key, kind, c.State, c.Markers)
						}
						for _, cause := range causes {
							if !includes(q.Incomplete, cause.Code, cause.CauseID) || !inactive && !includes(c.Incomplete, cause.Code, cause.CauseID) {
								t.Errorf("lost %v on path %v or clause %s: %v", cause, q.Markers, key, c.Markers)
							}
						}
					}
				})
			}
		}
	}
}

func testQualifierUse(t *testing.T) {
	testQualifierRelationship(t, "incorporates", legacy)
	for _, kind := range []string{"amends", "supersedes"} {
		for _, target := range []string{keep, "ADR-004.inspect"} {
			t.Run(kind+"/"+target, func(t *testing.T) {
				testQualifierRelationship(t, kind, target)
			})
		}
	}
}

func testQualifierRelationship(t *testing.T, kind, target string) {
	const source = "policy/log/001-store.md"
	for _, qualifier := range []string{online, offline} {
		for _, visible := range []bool{false, true} {
			for _, order := range []string{"forward", "index", "events", "both"} {
				t.Run(fmt.Sprintf("%s/store=%t/%s", qualifier, visible, order), func(t *testing.T) {
					files := changeFiles(t, "supersedes", false, false)
					replaceFile(t, files, packPath, changeLine("supersedes"), strings.Replace(changeLine("supersedes"), "ADR-002", "ADR-001", 1))
					files[storeFile] = bytes.ReplaceAll(files[storeFile], []byte(`"kind": "rule", "paths": ["src/**"]`), []byte(`"kind": "rule", "paths": ["elsewhere/**"]`))
					if visible {
						replaceFile(t, files, storeFile, "elsewhere/**", "src/**")
					}
					files[targetFile] = readExample(t)[targetFile]
					if kind == "incorporates" {
						replaceFile(t, files, targetFile, `"relationships": []`, `"relationships": [
							{"id":"ADR-002.use","kind":"incorporates","from":"ADR-002.legacy","to":"`+qualifier+`"},
							{"id":"ADR-002.further","kind":"incorporates","from":"ADR-002.keep","to":"ADR-002.legacy"}]`)
					} else {
						replaceFile(t, files, source, kind+": [];", kind+`: ["`+clauseOwner(target)+`"];`)
						edge := fmt.Sprintf(`{"id":"ADR-001.use","kind":"%s","from":"%s","to":"%s"}`, kind, qualifier, target)
						replaceFile(t, files, storeFile, `"relationships": []`, `"relationships": [`+edge+`]`)
					}
					files[toolsFile] = bytes.ReplaceAll(files[toolsFile], []byte("tools/**"), []byte("src/**"))
					p := changeProof(t, files)
					replaceProof(p, "ADR-001", files[source], files[storeFile])
					replaceProof(p, "ADR-004", nil, files[toolsFile])
					if order == "index" || order == "both" {
						reverseIndex(t, files)
					}
					if order == "events" || order == "both" {
						slices.Reverse(p.Acts)
					}
					r := project(t, files, p, db)
					q := r.Paths[db]
					c := q.Clauses
					l := wantLead(t, r.Report, "supersedes", "ADR-003", "ADR-001", Supported)
					if !slices.Contains(r.Report.Unexplained, l) || (c[store] != nil) != visible || c[formatID] != nil || !slices.Equal(c[target].Dependencies, []string{qualifier}) {
						t.Fatalf("wrong qualifier use: %+v", q)
					}
					for id, a := range r.Authority {
						if !a.Manual || q.Accounts[id] != Positive {
							t.Fatalf("lost refreshed proof or scope at %s", id)
						}
					}
					affected := []string{target}
					if kind == "incorporates" {
						if !slices.Equal(c[keep].Dependencies, []string{legacy}) {
							t.Fatalf("lost transitive use: %+v", c[keep])
						}
						affected = append(affected, keep)
					} else {
						wantLead(t, r.Report, kind, "ADR-001", clauseOwner(target), Supported)
					}
					for _, id := range []string{legacy, keep, "ADR-004.inspect"} {
						if !slices.Contains(affected, id) && (c[id].State != Governing || c[id].blocked() || c[id].Citation == nil || len(c[id].Changes) > 0) {
							t.Errorf("qualifier uncertainty leaked to %s: %+v", id, c[id])
						}
					}
					if visible {
						affected = append(affected, store)
						for _, id := range []string{online, offline} {
							if c[id].State != Governing || c[id].blocked() || len(c[id].Dependencies) > 0 || c[id].Citation == nil {
								t.Errorf("display acquired rule dependency: %+v", c[id])
							}
						}
					} else {
						affected = append(affected, online, offline)
					}
					for _, id := range affected {
						x := c[id]
						if q.Complete || r.Complete || x.State != Withheld || x.Citation == nil {
							t.Errorf("%s: want withheld with citation, got %s (see adrclause/README.md and check.go scope.uses)", id, x.State)
						}
						if !maps.Equal(x.Incomplete, ReasonSet{{"unexplained_supersedes", l.From}: {}}) || len(x.Conflict) > 0 {
							t.Errorf("%s: want only unexplained_supersedes from %s, got %v", id, l.From, x.Markers)
						}
						if len(x.Changes) > 0 {
							t.Errorf("%s: unproven changes %v", id, x.Changes)
						}
					}
				})
			}
		}
	}
}

func testInvalidEffects(t *testing.T) {
	for _, tc := range invalidChanges {
		for _, outside := range []bool{false, true} {
			for _, edges := range []bool{false, true} {
				for _, index := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/outside=%t/edges=%t/index=%t", tc.name, outside, edges, index), func(t *testing.T) {
						files, bad := tc.files(t, outside, edges, index)
						r := project(t, files, changeProof(t, files), db)
						q := r.Paths[db]
						c := q.Clauses
						tc.check(t, r.Report, bad)
						if !r.Authority["ADR-003"].Manual || q.Accounts["ADR-003"] != Unmapped || r.Complete || !includes(q.Incomplete, "invalid_record", "ADR-003") || !includes(q.Incomplete, "unmapped", "ADR-003") || (c[pack] == nil) != outside {
							t.Fatalf("invalid change credited or wrong scope: %+v", q)
						}
						code := "unresolved_from"
						if tc.duplicate {
							code = "duplicate_edge"
						}
						for _, id := range []string{store, keep, legacy, formatID} {
							x := c[id]
							want := Governing
							gaps := ReasonSet{}
							if outside && id == store {
								gaps[Reason{"unexplained_amends", "ADR-003"}] = struct{}{}
							}
							if id == legacy {
								want = Displaced
								if outside {
									gaps[Reason{"unexplained_supersedes", "ADR-003"}] = struct{}{}
								}
							}
							if id == tc.to && !tc.refuted {
								gaps[Reason{"unexplained_supersedes", "ADR-003"}] = struct{}{}
								for _, e := range bad {
									gaps[Reason{code, e.ID}] = struct{}{}
								}
							}
							if len(gaps) > 0 {
								want = Withheld
							}
							if x.State != want || !maps.Equal(x.Incomplete, gaps) || len(x.Conflict) != 0 || x.Citation == nil || (want == Withheld && len(x.Changes) != 0) {
								t.Errorf("%s state=%s gaps=%v want %s %v", id, x.State, x.Markers, want, gaps)
							}
						}
					})
				}
			}
		}
	}
}

func TestSelectorProjection(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		count      int
	}{{"moved", "selector_missing", 0}, {"duplicate", "selector_ambiguous", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			files := readExample(t)
			if tc.count == 0 {
				replaceFile(t, files, packPath, "### Amendment", "### Other")
			} else {
				quote := packCitation(24).Quote
				replaceFile(t, files, packPath, quote, quote+"\n"+quote)
			}
			projectionOrders(t, files, true, func(t *testing.T, r Result) {
				b := r.Archive.Records["ADR-003"]
				q := r.Paths[db]
				if b.RegionSHA256 == packHash || b.Valid || r.Report.Valid || r.Report.RecordValid["ADR-003"] || !reportReason(r.Report, "ADR-003", pack, "quote", tc.code, false) ||
					b.Selectors[pack] != (Selection{Count: tc.count}) || r.Complete || q.Complete || q.Accounts["ADR-003"] != Unmapped || !includes(q.Incomplete, "invalid_record", "ADR-003") {
					t.Fatalf("selector incorrectly credited: %+v %v", b.Selectors[pack], q.Markers)
				}
				for _, id := range []string{pack, legacy, store} {
					c := q.Clauses[id]
					if c.State != Withheld || (c.Citation == nil) != (id == pack) || len(c.Changes) != 0 || !includes(c.Incomplete, tc.code, pack) {
						t.Errorf("lost selector cause or citation at %s: %+v", id, c)
					}
				}
				for _, id := range []string{keep, formatID, online, offline} {
					if c := q.Clauses[id]; c.State != Governing || c.Citation == nil || c.blocked() {
						t.Errorf("selector failure leaked to %s: %+v", id, c)
					}
				}
			})
		})
	}
}

func TestUnapprovedDanglingChange(t *testing.T) {
	// A legacy source has no positive record lead to ADR-001. Only an
	// approved dangling target can put that record's rules in doubt.
	files := readExample(t)
	replaceFile(t, files, targetFile, `"relationships": []`, `"relationships": [{"id":"ADR-002.bad","kind":"amends","from":"ADR-002.keep","to":"ADR-001.typo"}]`)
	for _, approved := range []bool{false, true} {
		t.Run(fmt.Sprintf("approved=%t", approved), func(t *testing.T) {
			p := approvedExample(t)
			if approved {
				replaceProof(p, "ADR-002", nil, files[targetFile])
			}
			r := project(t, files, p, db)
			if r.Authority["ADR-002"].Manual != approved || !r.Report.Invalid["ADR-002.bad"] || r.Complete {
				t.Fatalf("unexpected proof or validity: %v", r.Markers)
			}
			for _, id := range []string{store, formatID} {
				c := r.Paths[db].Clauses[id]
				if (c.State == Withheld) != approved || includes(c.Incomplete, "unresolved_to", "ADR-002.bad") != approved || includes(c.Incomplete, "unexplained_amends", "ADR-002") != approved || c.Citation == nil || !approved && c.State != Governing {
					t.Errorf("dangling change at %s: %+v", id, c)
				}
			}
		})
	}
}

func TestIncomingRefutation(t *testing.T) {
	// Supply a pending target directly so the earlier per-claim filter
	// cannot hide a failure to consume it at the record boundary.
	key := triple{"supersedes", "ADR-003", "ADR-002"}
	for _, state := range []LeadState{Refuted, Supported} {
		t.Run(string(state), func(t *testing.T) {
			a := loadExample(t)
			l := &Lead{Kind: key.kind, From: key.from, To: key.to, State: state}
			q := &Projection{Clauses: map[string]*Conclusion{legacy: {State: Governing}}}
			s := scope{Result: &Result{Archive: a, Report: Report{LeadsFrom: map[string][]*Lead{key.from: {l}}}}, view: q}
			pending := map[triple]Markers{key: {Incomplete: ReasonSet{{"unresolved_to", "ADR-003.bad"}: {}}}}
			s.incoming(pending)
			c := q.Clauses[legacy]
			if len(pending) != 0 || includes(c.Incomplete, "unresolved_to", "ADR-003.bad") != (state == Supported) || includes(c.Incomplete, "unexplained_supersedes", key.from) != (state == Supported) {
				t.Fatalf("record state %s left %d pending, blockers %v", state, len(pending), c.Markers)
			}
		})
	}
}

func TestDeviationRuleIsolation(t *testing.T) {
	for _, mode := range []string{"complete", "qualifier gap"} {
		t.Run(mode, func(t *testing.T) {
			files, p := readExample(t), approvedExample(t)
			replaceFile(t, files, storeFile, `"deviations": [`, `"deviations": [
				{"id":"ADR-001.unknown","affected": ["ADR-001.store"],"owner_issue":201,"closure_check":"missing"},
				{"id":"ADR-001.disputed","affected": ["ADR-001.store"],"owner_issue":201,"closure_check":"disputed"},`)
			files[storeFile] = bytes.ReplaceAll(files[storeFile], []byte(`"affected": ["ADR-001.store"]`), []byte(`"affected":["ADR-001.store","ADR-001.format","ADR-001.store"]`))
			if mode == "qualifier gap" {
				replaceFile(t, files, storeFile, "When online", "While online")
			}
			member := replaceProof(p, "ADR-001", nil, files[storeFile])
			base := project(t, files, p, db)
			observed := func(id, name string, verdict checkVerdict) checkObservation {
				return checkObservation{MemberDigest: member, DeviationID: id, ClosureCheck: name, ArtifactRevision: artifact, AsOf: instant(60), Verified: true, Verdict: verdict}
			}
			p.Checks = []checkObservation{
				observed("ADR-001.import", "Verify all imported records persist", checkPass),
				observed("ADR-001.retry", "Verify retries persist queued records", checkFail),
				observed("ADR-001.disputed", "disputed", checkPass),
				observed("ADR-001.disputed", "disputed", checkFail),
			}
			got := project(t, files, p, db)
			view := got.Paths[db]
			rule := view.Clauses[store]
			if mode == "complete" {
				if !got.Complete || !view.Complete || rule.State != Governing || len(rule.Changes) != 1 {
					t.Fatalf("complete=%t/%t store=%s blockers=%v", got.Complete, view.Complete, rule.State, rule.Markers)
				}
			} else if got.Complete || view.Complete || rule.State != Withheld || !includes(rule.Incomplete, "selector_missing", online) {
				t.Fatalf("lost qualifier gap %+v", rule)
			}
			want := []Departure{
				{ID: "ADR-001.disputed", OwnerIssue: 201, ClosureCheck: "disputed", ArtifactRevision: artifact, Resolution: Markers{Conflict: ReasonSet{{"check_conflict", "ADR-001.disputed"}: {}}}},
				{ID: "ADR-001.import", OwnerIssue: 201, ClosureCheck: "Verify all imported records persist", ArtifactRevision: artifact, Status: Resolved},
				{ID: "ADR-001.retry", OwnerIssue: 201, ClosureCheck: "Verify retries persist queued records", ArtifactRevision: artifact, Status: Unresolved},
				{ID: "ADR-001.unknown", OwnerIssue: 201, ClosureCheck: "missing", ArtifactRevision: artifact, Resolution: Markers{Incomplete: ReasonSet{{"missing_check", "ADR-001.unknown"}: {}}}},
			}
			for _, id := range []string{store, formatID} {
				c := view.Clauses[id]
				if c.Citation == nil || c.Citation.Revision != exampleCommit || !reflect.DeepEqual(c.Deviations, want) {
					t.Fatalf("%s citation=%v rows=%+v", id, c.Citation, c.Deviations)
				}
				// Compare every rule field and cause after accounting for the only allowed change.
				c.Deviations = base.Paths[db].Clauses[id].Deviations
			}
			if view.Clauses[formatID].State != Governing || !reflect.DeepEqual(got.Paths, base.Paths) || !reflect.DeepEqual(got.Markers, base.Markers) || got.Complete != base.Complete {
				t.Fatalf("check outcomes changed rule projection %+v vs %+v", view, base.Paths[db])
			}
		})
	}
}
