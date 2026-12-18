package adrclause

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionrecord"
)

func TestCoverage(t *testing.T) {
	t.Run("match error", func(t *testing.T) {
		// ParseDeclaration already checks globs. Isolate the Match error at the projection boundary.
		r := project(t, readExample(t), approvedExample(t), db)
		r.Archive.Records["ADR-004"].Declaration.Exclusions = []string{"["}
		q := r.project(db)
		if q.Complete || !includes(q.Incomplete, "invalid_glob", "ADR-004") || q.Accounts["ADR-004"] != Unmapped {
			t.Fatalf("match failure %+v", q)
		}
	})

	t.Run("complete", func(t *testing.T) {
		r := project(t, readExample(t), approvedExample(t), db)
		if !r.Complete || r.Paths[db].Accounts["ADR-004"] != Residual {
			t.Fatal("missing approved legacy exclusion")
		}
	})
	for _, name := range []string{exampleIndex, toolsPath, toolsFile} {
		for _, state := range []FileState{Absent, Empty, Malformed, Unreadable} {
			t.Run(name+"/"+string(state), func(t *testing.T) {
				f := &recordingFetcher{files: readExample(t)}
				switch state {
				case Absent:
					delete(f.files, name)
				case Empty:
					f.files[name] = nil
				case Malformed:
					f.files[name] = []byte("!")
				case Unreadable:
					f.fail = name
				}
				r := runCheck(t, f, approvedExample(t), exampleCommit, db)
				field := map[string]string{exampleIndex: "index", toolsPath: "source", toolsFile: "declaration"}[name]
				cause := "ADR-004"
				if name == exampleIndex {
					cause = exampleIndex
				}
				if r.Complete || !includes(r.Incomplete, field+"_"+string(state), name) || !includes(r.Paths[db].Incomplete, "unmapped", cause) {
					t.Errorf("%s %s gaps=%v", name, state, r.Markers)
				}
				if name != exampleIndex && (state != Absent || name != toolsFile) && !includes(r.Incomplete, "invalid_record", "ADR-004") {
					t.Fatal("lost structural gap")
				}
				if name != exampleIndex && (r.Paths[db].Accounts["ADR-004"] != Unmapped || r.Paths[db].Clauses[keep].State != Governing) {
					t.Fatal("lost independent rule or granted coverage")
				}
			})
		}
	}
	t.Run("empty records", func(t *testing.T) {
		files := readExample(t)
		files[exampleIndex] = []byte(`{"schema_version":"adr-index-v1","records":[]}`)
		r := project(t, files, approvedExample(t), db)
		if r.Complete || !includes(r.Incomplete, "index_malformed", exampleIndex) {
			t.Fatalf("empty archive %v", r.Markers)
		}
	})
	t.Run("empty query", func(t *testing.T) {
		r := project(t, readExample(t), approvedExample(t))
		if r.Complete || !includes(r.Incomplete, "empty_query", "") {
			t.Fatalf("empty query %v", r.Markers)
		}
	})
	t.Run("invalid path", func(t *testing.T) {
		r := project(t, readExample(t), approvedExample(t), "src/../db.go")
		q := r.Paths["src/../db.go"]
		if r.Complete || !includes(r.Incomplete, "invalid_path", "src/../db.go") || q.Complete || len(q.Accounts)+len(q.Clauses) != 0 {
			t.Fatalf("bad path %v", r.Markers)
		}
	})
	t.Run("unapproved legacy", func(t *testing.T) {
		p := approvedExample(t)
		p.Acts = slices.DeleteFunc(p.Acts, func(a act) bool { return a.Current.Issue == toolsIssue })
		r := project(t, readExample(t), p, db)
		if r.Complete || r.Authority["ADR-004"].Manual || !includes(r.Incomplete, "missing_exact", "ADR-004") || !includes(r.Incomplete, "unmapped", "ADR-004") {
			t.Fatalf("missing legacy proof %v", r.Markers)
		}
	})
	t.Run("edited exclusion", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, toolsFile, "src/**", "**")
		r := project(t, files, approvedExample(t), db)
		if r.Complete || r.Paths[db].Accounts["ADR-004"] != Unmapped || !includes(r.Incomplete, "missing_exact", "ADR-004") {
			t.Fatalf("edited exclusion %v", r.Markers)
		}
	})
	t.Run("positive wins", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		replaceFile(t, files, storeFile, `"exclusions": []`, `"exclusions": ["src/**"]`)
		replaceProof(p, "ADR-001", nil, files[storeFile])
		r := project(t, files, p, db)
		if !r.Complete || r.Paths[db].Accounts["ADR-001"] != Positive || r.Paths[db].Clauses[store].State != Governing {
			t.Fatalf("overlap %+v", r.Paths[db])
		}
	})
	t.Run("explicit empty", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		files[toolsFile] = []byte(strings.Replace(emptyInventory, "001", "004", 1))
		replaceProof(p, "ADR-004", nil, files[toolsFile])
		r := project(t, files, p, db)
		if !r.Complete || r.Paths[db].Accounts["ADR-004"] != Positive || len(r.Paths[db].Clauses) != 7 {
			t.Fatalf("empty inventory %+v", r.Paths[db])
		}
	})
	t.Run("discovery and second path", func(t *testing.T) {
		const other = "misc/run"
		topics := decisionrecord.TopicsPath(exampleIndex)
		for _, mode := range []string{"none", "topic", "path"} {
			t.Run(mode, func(t *testing.T) {
				files := readExample(t)
				files[topics] = []byte(`{"schema_version":"adr-topics-v1","topics":[{"name":"tools","paths":["tools/**"],"records":["ADR-004"]}],"standing":[]}`)
				switch mode {
				case "topic":
					replaceFile(t, files, topics, "tools/**", "misc/**")
				case "path":
					for _, name := range []string{toolsPath, exampleIndex} {
						replaceFile(t, files, name, `["tools/**"]`, `["tools/**","misc/**"]`)
					}
				}
				idx, err := decisionrecord.ParseIndex(files[exampleIndex])
				if err != nil {
					t.Fatal(err)
				}
				tm, err := decisionrecord.ParseTopics(files[topics])
				if err != nil {
					t.Fatal(err)
				}
				if err := decisionrecord.ValidateTopics(tm, idx); err != nil {
					t.Fatal(err)
				}
				touched, err := decisionrecord.TouchTopics(tm, []string{other})
				if err != nil {
					t.Fatal(err)
				}
				matches, err := decisionrecord.SelectWithTopics(idx, touched, []string{other})
				if err != nil || (mode == "none" && len(matches) != 0) || (mode != "none" && (len(matches) != 1 || matches[0].Record.ID != "ADR-004" || matches[0].Kind.String() != mode)) {
					t.Fatalf("discovery %+v %v", matches, err)
				}
				r := project(t, files, approvedExample(t), db, other)
				q := r.Paths[other]
				if !r.Paths[db].Complete || r.Complete || q.Complete || q.Accounts["ADR-004"] != Unmapped || len(q.Clauses) != 0 || !includes(q.Incomplete, "unmapped", "ADR-004") || !r.Authority["ADR-004"].Manual || r.Archive.Records["ADR-004"].RegionSHA256 != exampleStatements()["ADR-004"].RegionSHA256 {
					t.Fatalf("discovery widened scope %+v", q)
				}
			})
		}
	})
}

const (
	targetFile    = "policy/log/clauses/002.json"
	targetPath    = "policy/log/002-legacy.md"
	newCommit     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	amendmentH    = "46c5e6379957659e09d479a2460251cad614018ff958f60366501d4de94ad275"
	supersessionH = "30b815ff7ddc7b3f56ce024120e60fa197f6ccb18c9e6b77d911dc70253cfc04"
	emptyPackH    = "39575ae70f8adbb38332e24a53fa5da8fef4cfd80633653f411b89f491771b0e"
)

func changeLine(kind string) string {
	return strings.Replace(`- **Record metadata.** amends: []; supersedes: []; applies_to: []`, kind+": []", kind+`: ["ADR-002"]`, 1)
}

// B (003) has no discovery hit. A (002) has one rule. C (001) is independent.
func changeFiles(t *testing.T, kind string, forward, reverse bool) map[string][]byte {
	t.Helper()
	files := readExample(t)
	replaceFile(t, files, "policy/log/001-store.md", `amended_by: ["ADR-003"]`, "amended_by: []")
	replaceFile(t, files, exampleIndex, `"amended_by": ["ADR-003"]`, `"amended_by": []`)
	replaceFile(t, files, targetFile, ",\n"+`    {"id": "ADR-002.keep", "kind": "rule", "paths": ["src/**"], "heading_path": ["Decision"]`+",\n"+`     "quote": "- Keep the original timestamp.", "qualifies": []}`, "")
	rev, forw := "[]", "[]"
	if reverse {
		rev = `["ADR-003"]`
	}
	if forward {
		forw = `["ADR-002"]`
	}
	revKey := "amended_by"
	if kind == "supersedes" {
		revKey = "superseded_by"
	}
	for _, name := range []string{targetPath, exampleIndex} {
		format := "%s: %s"
		if name == exampleIndex {
			format = `"%s": %s`
		}
		old := fmt.Sprintf(format, "superseded_by", `["ADR-003"]`)
		next := fmt.Sprintf(format, revKey, rev)
		if kind == "amends" {
			sep := "\n"
			if name == exampleIndex {
				sep = ", "
			}
			next = fmt.Sprintf(format, "superseded_by", "[]") + sep + next
		}
		replaceFile(t, files, name, old, next)
	}
	for _, name := range []string{packPath, exampleIndex} {
		for _, field := range []string{"amends", "supersedes"} {
			format := "%s: %s"
			if name == exampleIndex {
				format = `"%s": %s`
			}
			old, next := `["ADR-001"]`, "[]"
			if field == "supersedes" {
				old = `["ADR-002"]`
			}
			if kind == field {
				next = forw
			}
			replaceFile(t, files, name, fmt.Sprintf(format, field, old), fmt.Sprintf(format, field, next))
		}
	}
	before, _, _ := bytes.Cut(files[packPath], []byte("## Context"))
	files[packPath] = append(before, []byte("## Context\n\nStorage.\n\n## Decision\n\nAccepted.\n\n- Pack records.\n\n## Consequences\n\n"+changeLine(kind)+"\n")...)
	files[packSidecar] = []byte(strings.Replace(emptyInventory, "001", "003", 1))
	return files
}

func changeProof(t *testing.T, files map[string][]byte) *exampleProvider {
	t.Helper()
	p := approvedExample(t)
	replaceProof(p, "ADR-002", files[targetPath], files[targetFile])
	replaceProof(p, "ADR-003", files[packPath], files[packSidecar])
	return p
}

func addChange(files map[string][]byte, kind string) {
	files[packSidecar] = []byte(`{"schema_version":"adr-clauses-v1","adr_id":"ADR-003","scope":["src/**"],"clauses":[{"id":"ADR-003.pack","kind":"rule","paths":["src/**"],"heading_path":["Decision"],"quote":"- Pack records.","qualifies":[]}],"relationships":[{"id":"ADR-003.link","kind":"` + kind + `","from":"ADR-003.pack","to":"ADR-002.legacy"}],"exclusions":[],"deviations":[]}`)
}

func assertGap(t *testing.T, r Result, kind string) {
	t.Helper()
	c := r.Paths[db].Clauses[legacy]
	if c == nil || c.Citation == nil || c.Citation.Revision != r.Archive.Revision || c.Citation.Quote != "- Write one file per record." ||
		c.State != Withheld || len(c.Changes) != 0 || !includes(c.Incomplete, "unexplained_"+kind, "ADR-003") || r.Complete || r.Paths[db].Complete {
		t.Fatalf("expected C4 %s gap at %s, got %+v coverage=%t", kind, legacy, c, r.Complete)
	}
	if r.Paths[db].Clauses[store].State != Governing || r.Paths[db].Clauses[store].Citation == nil {
		t.Fatalf("unrelated rule lost %+v", r.Paths[db].Clauses[store])
	}
}

func assertStatusConflict(t *testing.T, c *Conclusion) {
	t.Helper()
	if c.Citation == nil || c.State != Withheld || len(c.Changes) != 0 || !includes(c.Conflict, "decision_conflict", "ADR-003") || !includes(c.Incomplete, "status_uncertain", "ADR-003") {
		t.Errorf("lost ADR-003 status causes or credited a disputed change: %+v", c)
	}
}

func TestNestedVerdict(t *testing.T) {
	original := project(t, readExample(t), approvedExample(t), db).Paths[db]
	assertVerdict := func(t *testing.T, r Result) {
		t.Helper()
		if !r.Authority["ADR-003"].Manual {
			t.Fatal("missing fresh proof for amended Decision")
		}
		b := recordAt(t, r.Archive, "ADR-003")
		if b.Decision != "unknown" || b.Status != "unknown" || !hasFinding(b, "status", "decision_conflict") || !hasFinding(b, "status", "status_uncertain") {
			t.Errorf("nested verdict left status %s: %v", b.Status, b.Findings)
		}
		for _, id := range []string{pack, legacy, store} {
			assertStatusConflict(t, r.Paths[db].Clauses[id])
		}
		for _, id := range []string{keep, formatID} {
			c := r.Paths[db].Clauses[id]
			if c.State != Governing || c.Citation == nil || c.Citation.ClauseID != id || c.Citation.Revision != exampleCommit || !reflect.DeepEqual(c.Citation, original.Clauses[id].Citation) {
				t.Errorf("lost independent governing citation for %s: %+v", id, c)
			}
		}
		if r.Complete || r.Paths[db].Complete {
			t.Fatal("wrong status impact")
		}
	}
	cases := []verdictCase{
		{"numbered", "#### Outcome\n2) **Rejected** because the evidence failed.", false},
		{"review", "### Review\n###### Storage\n- Rejected because it is slow.", false},
		{"final", "### Storage\n1. **Final decision.** Rejected because it is slow.", false},
		{"update", "### Storage\n- **Update:** Rejected because it is slow.", false},
		{"final option", "### Storage\n- **Final decision.** Rejected: a designated repo", false},
		{"update option", "### Storage\n**Update:** Rejected: a designated repo", false},
		{"repo option", "### Storage\nRejected: a designated repo", true},
		{"record", "### Storage\n- Rejected because it conflicts with ADR-003.", false},
		{"ambiguous", "### Storage\nRejected: a concern (first) and a reservation (second).", false},
		{"other digits", "### Storage\n- Rejected because it conflicts with ADR-0030.", true},
		{"storage", "### Storage\n- Rejected because it is slow.", true},
		{"Captain", "### Storage\nRejected: a Captain-only gate (slow) and a local copy (stale).", true},
		{"reviewer", "### Storage\nRejected: a reviewer queue (slow) and a local copy (see ADR-002).", true},
		{"pair", "### Storage\nRejected: a local copy (stale) and a remote copy (slow).", true},
		{"reuse", "### Storage\nRejected: reusing the `v1` format.", true},
		{"choice", "## Decision addendum\n**Decided: the storage unit is the project.**\n**Rejected.**\n- **Per-user storage.** Duplicates data.\n- **One shared volume.** Couples projects.\n\n**Residuals.**\n- **Space.** Budget separately.", true},
	}
	for _, tc := range append(cases, outcomeCases()...) {
		for _, order := range []string{"forward", "index", "events", "both"} {
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				files := readExample(t)
				replaceFile(t, files, packPath, "## Consequences", tc.text+"\n\n## Consequences")
				proof := changeProof(t, files)
				replacement := proof.Acts[len(proof.Acts)-1].Replacement
				if order == "index" || order == "both" {
					reverseIndex(t, files)
				}
				if order == "events" || order == "both" {
					slices.Reverse(proof.Acts)
				}
				r := project(t, files, proof, db)
				checkProof(t, r.Authority["ADR-003"], true, map[string]UseClass{replacement: Exact})
				b := r.Archive.Records["ADR-003"]
				c := r.Paths[db].Clauses
				if b.RegionSHA256 == packHash || !r.Authority["ADR-003"].Manual || c[pack].Citation == nil || c[pack].Citation.Span != (Span{24, 24}) {
					t.Fatalf("changed Decision lacks refreshed proof or citation: %+v", c[pack])
				}
				if !tc.alternative {
					assertVerdict(t, r)
					return
				}
				if !r.Complete || b.Status != "accepted" || b.Decision != "accepted" || slices.ContainsFunc(b.Findings, func(f Finding) bool { return f.Field == "status" }) ||
					c[pack].State != Governing || c[legacy].State != Displaced || c[store].State != Governing || !reflect.DeepEqual(r.Paths[db], original) {
					t.Fatalf("alternative changed force: status=%s decision=%s blockers=%v", b.Status, b.Decision, r.Markers)
				}
			})
		}
	}
	for name, text := range map[string]string{
		"majority": "### Outcome\nRejected: a majority (three of four) and the Captain reject this ADR",
		"reversal": "## Decision addendum\nDecided: adopt.\nWe reverse that decision and reject this ADR.\n**Rejected.**\n- **Reason.** Risk.\n- **Second reason.** Cost.\n\n**Next steps.**\n- **Draft.** Start again.",
	} {
		for _, order := range []string{"forward", "reverse"} {
			t.Run("bbd554c8/"+name+"/"+order, func(t *testing.T) {
				files := readExample(t)
				replaceFile(t, files, packPath, "## Consequences", text+"\n\n## Consequences")
				p := changeProof(t, files)
				if order == "reverse" {
					reverseIndex(t, files)
					slices.Reverse(p.Acts)
				}
				assertVerdict(t, project(t, files, p, db))
			})
		}
	}
	check := func(t *testing.T, verdict string) {
		t.Helper()
		files := readExample(t)
		if strings.HasPrefix(verdict, "## ") {
			replaceFile(t, files, packPath, "## Consequences", verdict+"\n\n## Consequences")
		} else {
			replaceFile(t, files, packPath, "Accepted.", "Accepted.\n"+verdict)
		}
		assertVerdict(t, project(t, files, changeProof(t, files), db))
	}
	t.Run("addendum with reason", func(t *testing.T) {
		check(t, "## Decision addendum\nDecided: adopt.\n**Rejected.**\n- **Reason.** Risk.")
	})
	t.Run("addendum with two reasons", func(t *testing.T) {
		check(t, "## Decision addendum\nDecided: adopt.\n**Rejected.**\n- **Reason.** Risk.\n- **Second reason.** Cost.\n\n**Next steps.** New proposal.")
	})
	for _, label := range []string{"Rejected:", "**Rejected**:", "**Rejected:**"} {
		for _, reason := range []string{"a majority rejects this ADR", "a material risk"} {
			for _, end := range []string{"", "."} {
				t.Run("Outcome/"+label+"/"+reason+end, func(t *testing.T) {
					check(t, "### Outcome\n"+label+" "+reason+end)
				})
			}
		}
		for heading, reason := range map[string]string{
			"Outcome":               "insufficient evidence.",
			"Final vote on ADR-003": "the Captain rejects this ADR in its entirety.",
			"Review":                "insufficient evidence.",
			"Vote":                  "a majority rejects this ADR",
		} {
			t.Run(heading+"/"+label, func(t *testing.T) {
				check(t, "### "+heading+"\n"+label+" "+reason)
			})
		}
	}
}

func TestCoordinatedRemoval(t *testing.T) {
	for _, kind := range []string{"amends", "supersedes"} {
		base := changeFiles(t, kind, true, true)
		baseProof := changeProof(t, base)
		withLink := changeFiles(t, kind, true, true)
		addChange(withLink, kind)
		matchedProof := changeProof(t, withLink)
		for _, removed := range []bool{false, true} {
			for _, label := range []string{"accepted", "proposed", "rejected"} {
				for _, order := range []string{"forward", "reverse", "index", "events"} {
					t.Run(fmt.Sprintf("%s/removed=%t/%s/%s", kind, removed, label, order), func(t *testing.T) {
						files := changeFiles(t, kind, !removed, !removed)
						setPackStatus(t, files, label)
						proof, linkProof := *baseProof, *matchedProof
						if order == "reverse" || order == "index" {
							reverseIndex(t, files)
						}
						if order == "reverse" || order == "events" {
							proof.Acts = slices.Clone(baseProof.Acts)
							linkProof.Acts = slices.Clone(matchedProof.Acts)
							slices.Reverse(proof.Acts)
							slices.Reverse(linkProof.Acts)
						}
						revision := exampleCommit
						origins := 5
						if removed {
							revision = newCommit
							origins = 1
						}
						r := runCheck(t, &recordingFetcher{files: files}, &proof, revision, db)
						b := recordAt(t, r.Archive, "ADR-003")
						h := map[string]string{"amends": amendmentH, "supersedes": supersessionH}[kind]
						if b.RegionSHA256 != h || fmt.Sprintf("%x", sha256.Sum256(b.Sidecar.Raw)) != emptyPackH ||
							b.Decision != "accepted" || len(b.Index.AppliesTo) != 0 || r.Archive.Revision != revision ||
							r.Archive.Records["ADR-002"].RegionSHA256 != exampleStatements()["ADR-002"].RegionSHA256 {
							t.Fatalf("wrong fixture H=%s decision=%s", b.RegionSHA256, b.Decision)
						}
						for id, a := range r.Authority {
							sidecar := r.Archive.Records[id].Sidecar
							if !a.Manual || !bytes.Equal(sidecar.Raw, base[sidecar.Path]) {
								t.Fatalf("%s changed declaration or proof %+v", id, a)
							}
						}
						l := wantLead(t, r.Report, kind, "ADR-003", "ADR-002", Supported)
						if len(r.Report.Unexplained) != 1 || len(l.Origins) != origins || !slices.ContainsFunc(l.Origins, func(o Origin) bool { return o.Copy == "body" }) || len(l.Matches) != 0 {
							t.Fatalf("lost body lead %+v", l)
						}
						for _, field := range []string{"front." + kind, "index." + kind} {
							if reportReason(r.Report, "ADR-003", "", field, "copy_mismatch", true) != removed {
								t.Fatalf("%s copy conflict %+v", field, r.Report.Findings)
							}
						}
						if b.Index.Status != b.Front.Status || string(b.Index.Status) != label || len(r.Authority) != 4 {
							t.Fatalf("copies %s/%s, proofs %v", b.Index.Status, b.Front.Status, r.Authority)
						}
						if label != "accepted" && (b.Status != "unknown" ||
							!reportReason(r.Report, "ADR-003", "", "status", "decision_conflict", true) ||
							!reportReason(r.Report, "ADR-003", "", "status", "status_uncertain", false)) {
							t.Errorf("contradictory %s status=%s findings=%v", label, b.Status, r.Report.Findings)
						}
						t.Run("empty", func(t *testing.T) { assertGap(t, r, kind) })
						if label != "accepted" {
							assertStatusConflict(t, r.Paths[db].Clauses[legacy])
							addChange(files, kind)
							matched := runCheck(t, &recordingFetcher{files: files}, &linkProof, revision, db)
							if !matched.Authority["ADR-003"].Manual || matched.Archive.Records["ADR-003"].RegionSHA256 != h ||
								len(wantLead(t, matched.Report, kind, "ADR-003", "ADR-002", Supported).Origins) != origins {
								t.Fatal("matching case lost fixed proof or lead")
							}
							t.Run("matched", func(t *testing.T) { assertGap(t, matched, kind) })
							assertStatusConflict(t, matched.Paths[db].Clauses[legacy])
							assertStatusConflict(t, matched.Paths[db].Clauses[pack])
						}
						for _, id := range []string{store, online, offline, formatID} {
							c := r.Paths[db].Clauses[id]
							if c.State != Governing || c.Citation == nil || c.Citation.Revision != revision {
								t.Errorf("label drift reached %s: %+v", id, c)
							}
						}
					})
				}
			}
		}
		t.Run(kind+"/matching despite drift", func(t *testing.T) {
			files := changeFiles(t, kind, false, false)
			addChange(files, kind)
			r := project(t, files, changeProof(t, files), db)
			c := r.Paths[db].Clauses[legacy]
			want := Governing
			if kind == "supersedes" {
				want = Displaced
			}
			if !r.Complete || c.State != want || !slices.Equal(c.Changes, []Relationship{{"ADR-003.link", kind, pack, legacy}}) || !reportReason(r.Report, "ADR-003", "", "front."+kind, "copy_mismatch", true) {
				t.Fatalf("source precedence %+v %v", c, r.Report.Findings)
			}
		})
	}
	t.Run("residual exclusion", func(t *testing.T) {
		files := changeFiles(t, "amends", false, false)
		files[packSidecar] = []byte(strings.NewReplacer("001", "003", "tools", "src").Replace(exclusionOnly))
		r := project(t, files, changeProof(t, files), db)
		if !r.Complete || r.Paths[db].Accounts["ADR-003"] != Residual || r.Paths[db].Clauses[legacy].State != Governing {
			t.Fatalf("residual %+v", r.Paths[db])
		}
	})
	for _, status := range []string{"proposed", "rejected", "superseded", "unknown"} {
		t.Run("decision/"+status, func(t *testing.T) {
			files := changeFiles(t, "amends", false, false)
			setPackStatus(t, files, status)
			replaceFile(t, files, packPath, "Accepted.", status+".")
			r := project(t, files, changeProof(t, files), db)
			if status == "proposed" || status == "rejected" {
				if !r.Complete || r.Paths[db].Clauses[legacy].State != Governing {
					t.Fatalf("inactive body %+v", r.Paths[db])
				}
			} else {
				assertGap(t, r, "amends")
			}
		})
	}
	t.Run("missing with reverse", func(t *testing.T) {
		files := changeFiles(t, "amends", false, true)
		p := changeProof(t, files)
		delete(files, packPath)
		assertGap(t, project(t, files, p, db), "amends")
	})
	line := changeLine("amends")
	for _, tc := range []struct{ name, context, verdict string }{
		{"later verdict", "## Decision summary\nRejected.\n\n## Context", "Accepted."},
		{"repeated Context", "## Context", "Accepted.\n\n## Context\nMore background."},
		{"absent Context", "## Background", "Accepted."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := changeFiles(t, "amends", false, false)
			setPackStatus(t, files, "rejected")
			replaceFile(t, files, packPath, "## Context", tc.context)
			replaceFile(t, files, packPath, "Accepted.", tc.verdict)
			r := project(t, files, changeProof(t, files), db)
			b := recordAt(t, r.Archive, "ADR-003")
			if b.Decision != "accepted" || b.Status != "unknown" || !r.Authority["ADR-003"].Manual ||
				!reportReason(r.Report, "ADR-003", "", "status", "decision_conflict", true) {
				t.Fatalf("lost later Decision %s status=%s %v", b.Decision, b.Status, r.Report.Findings)
			}
			assertGap(t, r, "amends")
		})
	}
	for _, tc := range []struct{ name, from, to string }{
		{"pre Context summary", "## Context", "## Decision summary\nRejected.\n\n## Context"},
		{"styled rejection prose", "Pending.", "**Rejected** alternatives include the old policy."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := changeFiles(t, "amends", false, false)
			setPackStatus(t, files, "rejected")
			replaceFile(t, files, packPath, "Accepted.", "Pending.")
			replaceFile(t, files, packPath, tc.from, tc.to)
			r := project(t, files, changeProof(t, files), db)
			if !r.Authority["ADR-003"].Manual || !reportReason(r.Report, "ADR-003", "", "status", "status_uncertain", false) {
				t.Fatalf("expected uncertain Decision under fresh proof %v", r.Report.Findings)
			}
			assertGap(t, r, "amends")
		})
	}
	for name, text := range map[string]string{
		"prose":  "For example, " + line,
		"quoted": "> " + line,
		"fenced": "~~~\n" + line + "\n~~~",
	} {
		t.Run(name, func(t *testing.T) {
			files := changeFiles(t, "amends", false, false)
			replaceFile(t, files, packPath, line, text)
			r := project(t, files, changeProof(t, files), db)
			if !r.Complete || !r.Authority["ADR-003"].Manual || len(r.Report.LeadsFrom["ADR-003"]) != 0 || r.Paths[db].Clauses[legacy].State != Governing {
				t.Fatalf("lookalike became a lead %+v", r.Paths[db])
			}
		})
	}
	tab := strings.Replace(line, "** amends", "**\tamends", 1)
	for _, tc := range []struct {
		name, body, target string
		state              LeadState
		broad, conflict    bool
	}{
		{"single array", line, "ADR-002", Supported, false, false},
		{"second array", strings.Replace(line, "amends: ", "amends: [] ", 1), "ADR-002", Disputed, false, false},
		{"adjacent arrays", strings.Replace(line, "amends: ", "amends: []", 1), "ADR-002", Disputed, false, false},
		{"tab marker", tab, "ADR-002", Supported, false, false},
		{"tab twin", strings.Replace(line, `["ADR-002"]`, "[]", 1) + "\n" + tab, "ADR-002", Disputed, false, true},
		{"missing field", strings.Replace(line, `amends: ["ADR-002"]; `, "", 1), "", Disputed, true, false},
		{"reordered fields", `- **Record metadata.** supersedes: []; amends: ["ADR-002"]; applies_to: []`, "ADR-002", Supported, false, false},
		{"conflicting duplicate", strings.Replace(line, "supersedes:", "amends: []; supersedes:", 1), "ADR-002", Disputed, false, true},
		{"malformed", strings.Replace(line, `["ADR-002"]`, `["ADR-002",3]`, 1), "ADR-002", Disputed, true, false},
		{"duplicate", line + "\n" + line, "ADR-002", Supported, false, false},
		{"divergent", line + "\n" + strings.Replace(line, `["ADR-002"]`, "[]", 1), "ADR-002", Disputed, false, true},
		{"unreadable list", strings.Replace(line, `["ADR-002"]`, "null", 1), "", Disputed, true, false},
		{"bad discovery only", strings.Replace(line, "applies_to: []", "applies_to: null", 1), "ADR-002", Supported, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := changeFiles(t, "amends", false, false)
			replaceFile(t, files, packPath, line, tc.body)
			r := project(t, files, changeProof(t, files), db)
			a, c := r.Paths[db].Clauses[legacy], r.Paths[db].Clauses[store]
			if r.Complete || !r.Authority["ADR-003"].Manual || a == nil || a.State != Withheld || !includes(a.Incomplete, "unexplained_amends", "ADR-003") || (c.State == Withheld) != tc.broad {
				t.Fatalf("metadata scope A=%+v C=%+v", a, c)
			}
			if q := r.Paths[db].Clauses[online]; q.State != Governing || q.Citation == nil || len(q.Dependencies) != 0 || q.blocked() {
				t.Fatalf("unexplained rule gap leaked to independent qualifier %+v", q)
			}
			if includes(a.Conflict, "metadata_conflict", "ADR-003") != tc.conflict || includes(a.Incomplete, "metadata_uncertain", "ADR-003") != (tc.state == Disputed) {
				t.Fatalf("wrong metadata markers %+v", a)
			}
			wantLead(t, r.Report, "amends", "ADR-003", tc.target, tc.state)
			if tc.broad && tc.target != "" {
				wantLead(t, r.Report, "amends", "ADR-003", "", Disputed)
			}
		})
	}
	for _, mode := range []string{"plain", "ambiguous", "proposed", "rejected"} {
		t.Run("legacy/"+mode, func(t *testing.T) {
			files := changeFiles(t, "amends", mode != "plain", false)
			replaceFile(t, files, packPath, line, "")
			switch mode {
			case "ambiguous":
				setPackStatus(t, files, "rejected")
				replaceFile(t, files, packPath, "Accepted.", "> Rejected.\n\n~~~\nRejected.\n~~~")
			case "proposed", "rejected":
				setPackStatus(t, files, mode)
				replaceFile(t, files, packPath, "Accepted.", mode+".")
			}
			r := project(t, files, changeProof(t, files), db)
			b := recordAt(t, r.Archive, "ADR-003")
			if b.Metadata != Legacy || !r.Authority["ADR-003"].Manual {
				t.Fatalf("legacy evidence %s %+v", b.Metadata, r.Authority["ADR-003"])
			}
			if mode == "ambiguous" {
				if b.Status != "unknown" {
					t.Fatalf("ambiguous status %s", b.Status)
				}
				assertGap(t, r, "amends")
				return
			}
			if !r.Complete || r.Paths[db].Clauses[legacy].State != Governing {
				t.Fatalf("legacy %s %+v", mode, r.Paths[db])
			}
		})
	}
	t.Run("discovery copies", func(t *testing.T) {
		files := readExample(t)
		p := approvedExample(t)
		before := project(t, files, p, db)
		replaceFile(t, files, packPath, "applies_to: []", `applies_to: ["src/**"]`)
		replaceFile(t, files, exampleIndex, `"applies_to": []`, `"applies_to": ["src/**"]`)
		r := project(t, files, p, db)
		if len(r.Report.Findings) != 2 || !reportReason(r.Report, "ADR-003", "", "front.applies_to", "copy_mismatch", true) || !reportReason(r.Report, "ADR-003", "", "index.applies_to", "copy_mismatch", true) || !reflect.DeepEqual(r.Paths, before.Paths) || !reflect.DeepEqual(r.Authority, before.Authority) || !r.Complete {
			t.Fatalf("discovery changed force %v", r.Report.Findings)
		}
	})
}
