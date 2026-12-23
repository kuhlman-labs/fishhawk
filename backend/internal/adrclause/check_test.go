package adrclause

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionrecord"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
)

func TestCoverage(t *testing.T) {
	t.Run("interrupted enumeration", func(t *testing.T) {
		// Read one complete pair, then cancel during the next source. Use
		// fresh proof on the retained prefix so cancellation of the provider
		// cannot mask accidental certification of a partial archive.
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		files := readExample(t)
		// Remove the independent reverse lead to the unenumerated ADR.
		replaceFile(t, files, "policy/log/001-store.md", `amended_by: ["ADR-003"]`, "amended_by: []")
		replaceFile(t, files, exampleIndex, `"amended_by": ["ADR-003"]`, `"amended_by": []`)
		f := &recordingFetcher{files: files, afterRead: func(n int) {
			if n == 4 {
				cancel()
			}
		}}
		req := exampleRequest()
		r := Check(ctx, repodoc.Resolver{Fetcher: f}, Query{Index: req, Repository: exampleRepository(), Snapshot: instant(60), Paths: []string{db}}, approvedExample(t))
		checkReads(t, f, req, []string{exampleIndex, "policy/log/001-store.md", storeFile, targetPath})
		if r.Complete || r.Report.Valid || !slices.Equal(r.Archive.Order, []string{"ADR-001"}) || !includes(r.Incomplete, "archive_unreadable", exampleIndex) || !includes(r.Incomplete, "unmapped", exampleIndex) {
			t.Errorf("lost interruption: %v %v", r.Archive.Order, r.Markers)
		}
		r.Authority = VerifyAuthority(t.Context(), exampleRepository(), instant(60), approvedExample(t), r.Archive)
		q := r.project(db, nil)
		if !r.Authority["ADR-001"].Manual || q.Accounts["ADR-001"] != Positive || q.Clauses[store].Citation == nil || q.Complete || !includes(q.Incomplete, "archive_unreadable", exampleIndex) || !includes(q.Incomplete, "unmapped", exampleIndex) {
			t.Fatalf("partial enumeration complete=%t accounts=%v gaps=%v", q.Complete, q.Accounts, q.Markers)
		}
	})
	t.Run("nil fetch", func(t *testing.T) {
		f := &recordingFetcher{files: readExample(t), noContent: toolsFile}
		r := runCheck(t, f, approvedExample(t), exampleCommit, db)
		if r.Complete || !includes(r.Incomplete, "declaration_absent", toolsFile) || !includes(r.Incomplete, "unmapped", "ADR-004") || r.Paths[db].Accounts["ADR-004"] != Unmapped || r.Paths[db].Clauses[store].State != Governing {
			t.Fatalf("nil result %v", r.Markers)
		}
	})
	t.Run("match error", func(t *testing.T) {
		// ParseDeclaration already checks globs. Isolate the Match error at the projection boundary.
		r := project(t, readExample(t), approvedExample(t), db)
		r.Archive.Records["ADR-004"].Declaration.Exclusions = []string{"["}
		q := r.project(db, nil)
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

// Replay a single frozen fixture on independent order axes. Build the proof
// before either permutation. The provider must deliver it exactly once.
func projectionOrders(t *testing.T, files map[string][]byte, manual bool, check func(*testing.T, Result)) {
	t.Helper()
	proof := changeProof(t, files)
	source, sidecar := bytes.Clone(files[packPath]), bytes.Clone(files[packSidecar])
	original := putStatement(Catalog{}, exampleStatements()["ADR-003"])
	exact := original
	for _, a := range proof.Acts {
		if a.Current.Issue == exampleStatements()["ADR-003"].Issue && a.Action == "replace" {
			exact = a.Replacement
		}
	}
	for _, order := range []string{"forward", "index", "events", "both"} {
		t.Run(order, func(t *testing.T) {
			input := maps.Clone(files)
			p := *proof
			if order == "index" || order == "both" {
				reverseIndex(t, input)
			}
			if order == "events" || order == "both" {
				p.Acts = slices.Clone(proof.Acts)
				slices.Reverse(p.Acts)
			}
			f := &recordingFetcher{files: input}
			r := runCheck(t, f, &p, exampleCommit, db)
			b := recordAt(t, r.Archive, "ADR-003")
			if manual {
				checkProof(t, r.Authority["ADR-003"], true, map[string]UseClass{exact: Exact})
			} else {
				checkProof(t, r.Authority["ADR-003"], false, nil, Reason{"missing_exact", "ADR-003"}, Reason{"unknown_source", original}, Reason{"unknown_source", exact})
			}
			if p.requests != 1 || len(f.reads) != 9 || !bytes.Equal(b.Source.Raw, source) || !bytes.Equal(b.Sidecar.Raw, sidecar) || b.Declaration == nil || !bytes.Equal(b.Declaration.Raw, sidecar) {
				t.Fatalf("changed input or reread evidence: %d reads %d snapshots", len(f.reads), p.requests)
			}
			check(t, r)
		})
	}
}

func replayDecision(t *testing.T, files map[string][]byte, want expectation, cite Citation, inspect func(*testing.T, *Record)) {
	t.Helper()
	projectionOrders(t, files, true, func(t *testing.T, r Result) {
		b := r.Archive.Records["ADR-003"]
		q := r.Paths[db]
		if !b.Valid || !r.Report.Valid || !r.Report.RecordValid["ADR-003"] || q.Accounts["ADR-003"] != Positive {
			t.Fatalf("Decision changed structural validity or approved scope: %v %v", r.Report.Findings, q.Accounts)
		}
		if inspect != nil {
			inspect(t, b)
		}
		c := q.Clauses
		expected := portableView()
		expected.Clauses[pack].Citation = &cite
		if !reflect.DeepEqual(b.Selectors[pack], Selection{Count: 1, Valid: true, Citation: &cite}) || len(c) != len(expected.Clauses) {
			t.Fatalf("pack selection %+v, %d citations", b.Selectors[pack], len(c))
		}
		for id, original := range expected.Clauses {
			if c[id] == nil || !reflect.DeepEqual(c[id].Citation, original.Citation) {
				t.Fatalf("lost independent %s citation: %+v", id, c[id])
			}
			if id != pack && id != legacy && id != store && !reflect.DeepEqual(c[id], original) {
				t.Errorf("dispute reached independent %s: %+v", id, c[id])
			}
		}
		switch want.status {
		case "accepted":
			if !r.Complete || !reflect.DeepEqual(q, expected) {
				t.Fatalf("accepted Decision lost effects: pack=%+v store=%+v legacy=%+v", c[pack], c[store], c[legacy])
			}
		case "rejected", "proposed":
			if !r.Complete || !q.Complete || c[pack].State != Inactive || c[legacy].State != Governing || c[store].State != Governing || len(c[legacy].Changes)+len(c[store].Changes) != 0 {
				t.Fatalf("inactive source changed force: %+v %+v %+v", c[pack], c[legacy], c[store])
			}
		default:
			for _, id := range []string{pack, legacy, store} {
				x := c[id]
				if r.Complete || q.Complete || x.State != Withheld || len(x.Changes) != 0 || !includes(x.Incomplete, "status_uncertain", "ADR-003") ||
					includes(x.Conflict, "decision_conflict", "ADR-003") != want.conflict {
					t.Errorf("lost status uncertainty, invented conflict or credited a disputed change at %s: %+v", id, x)
				}
			}
		}
		checkEvidence(t, b, want)
	})
}

func TestDecisionProjection(t *testing.T) {
	t.Run("controls", testDecisionControls)
	for _, tc := range decisionAlternativeCases() {
		t.Run("verdict/"+tc.name, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, "## Consequences", tc.text+"\n\n## Consequences")
			replayDecision(t, files, tc.want, packCitation(24), nil)
		})
	}

	decisionBoundaries(func(name, input string, want expectation, obs ...Observation) {
		t.Run(name, func(t *testing.T) {
			files, cite := boundaryFiles(t, input)
			replayDecision(t, files, want, cite, func(t *testing.T, b *Record) {
				if !reflect.DeepEqual(b.Observations, obs) {
					t.Errorf("adrclause/README.md Decision evidence and docs/spec/adr-clauses-v1.md: got %+v want %+v", b.Observations, obs)
				}
			})
		})
	})
	lines := strings.Split(strings.TrimSuffix(unsupportedLines, "\n"), "\n")
	if len(lines) != 29 || fmt.Sprintf("%x", sha256.Sum256([]byte(unsupportedLines))) != "8edd7c5756a570c91c11f557a091a4edae179c591f7bbf8856fce4705ac6c95f" {
		t.Fatal("changed #6427 unsupported lines")
	}
	for i, line := range append(lines, "Rejected.") {
		for _, prior := range []bool{false, true} {
			t.Run(fmt.Sprintf("outcome/%02d/prior=%t", i+1, prior), func(t *testing.T) {
				files, want := outcomeFiles(t, line, prior)
				replayDecision(t, files, want, packCitation(24), func(t *testing.T, b *Record) {
					last := b.Observations[len(b.Observations)-1]
					if last.Span != (Span{29, 29}) || last.Form != line || !slices.Equal(last.HeadingPath, []string{"Decision", "Outcome"}) {
						t.Fatalf("changed Outcome: %+v", last)
					}
				})
			})
		}
	}
	// A later unsupported slot cannot erase an actual contradiction.
	for i, line := range lines {
		t.Run(fmt.Sprintf("outcome/%02d/contradiction", i+1), func(t *testing.T) {
			files, _ := outcomeFiles(t, line, true)
			replaceFile(t, files, packPath, "Accepted.", "Accepted. Rejected.")
			replayDecision(t, files, expectation{"prior contradiction", "ARU", "unknown", "unknown", true}, packCitation(24), func(t *testing.T, b *Record) {
				want := []Observation{
					{Path: packPath, HeadingPath: []string{"Decision"}, Span: Span{20, 20}, Form: "Accepted.", Disposition: "accepted"},
					{Path: packPath, HeadingPath: []string{"Decision"}, Span: Span{20, 20}, Form: "Rejected.", Disposition: "rejected"},
					{Path: packPath, HeadingPath: []string{"Decision", "Outcome"}, Span: Span{29, 29}, Form: line, Disposition: "unknown"},
				}
				if !reflect.DeepEqual(b.Observations, want) {
					t.Errorf("prior contradiction or Outcome moved: %+v", b.Observations)
				}
			})
		})
	}
	for _, tc := range decisionCopies() {
		t.Run("copies/"+tc.name, func(t *testing.T) {
			files := tc.files(t)
			if tc.front != tc.index {
				// Conflicting identity copies invalidate the source before digest
				// comparison. Even a fresh statement cannot narrow the incoming leads.
				projectionOrders(t, files, false, func(t *testing.T, r Result) {
					b := r.Archive.Records["ADR-003"]
					checkEvidence(t, b, tc.want)
					q := r.Paths[db]
					cite := packCitation(24)
					if r.Complete || q.Complete || b.Valid || r.Report.RecordValid["ADR-003"] || !hasFinding(b, "status", "identity_mismatch") || q.Accounts["ADR-003"] != Unmapped || !reflect.DeepEqual(q.Clauses[pack].Citation, &cite) {
						t.Fatalf("malformed status identity credited: %+v %v", q, b.Findings)
					}
					for _, id := range []string{pack, legacy, store, keep, formatID} {
						c := q.Clauses[id]
						if c.State != Withheld || c.Citation == nil || len(c.Changes) != 0 || !includes(c.Incomplete, "missing_exact", "ADR-003") || !includes(c.Incomplete, "status_uncertain", "ADR-003") || includes(c.Conflict, "decision_conflict", "ADR-003") != tc.want.conflict {
							t.Errorf("lost unresolved source cause at %s: %+v", id, c)
						}
					}
				})
				return
			}
			replayDecision(t, files, tc.want, packCitation(24), func(t *testing.T, b *Record) {
				drift := slices.ContainsFunc(b.Findings, func(f Finding) bool {
					return f.Field == "superseded_by" && strings.HasPrefix(f.Detail, "order drift: front vs index") && !f.blocked()
				})
				if drift != (tc.wantCopy == "order drift") || hasFinding(b, "superseded_by", "copy_mismatch") != (tc.wantCopy == "copy_mismatch") {
					t.Errorf("wrong successor comparison: %v", b.Findings)
				}
			})
		})
	}
	for _, tc := range decisionHolds() {
		for _, prior := range []string{"", "Accepted."} {
			t.Run(fmt.Sprintf("hold/%s/prior=%t", tc.name, prior != ""), func(t *testing.T) {
				files, want := tc.files(t, prior)
				replayDecision(t, files, want, packCitation(24), func(t *testing.T, b *Record) {
					last := b.Observations[len(b.Observations)-1]
					if last.Span != (Span{21, 21}) || last.Form != strings.TrimPrefix(tc.form, "- ") {
						t.Errorf("changed hold: %+v", last)
					}
				})
			})
		}
	}
	for _, tc := range decisionEvidenceCases() {
		t.Run("evidence/"+tc.name, func(t *testing.T) {
			files := decisionEvidenceFiles(t, tc)
			line := 20 + strings.Count(tc.text, "\n")
			if tc.name == "unclosed fence" {
				line = 24
			}
			replayDecision(t, files, tc.want, packCitation(line), nil)
		})
	}
	replace := func(name, text, label string, want expectation) {
		t.Run(name, func(t *testing.T) {
			files := readExample(t)
			if label != "accepted" {
				setPackStatus(t, files, label)
			}
			replaceFile(t, files, packPath, "Accepted.", text)
			replayDecision(t, files, want, packCitation(24+strings.Count(text, "\n")), nil)
		})
	}
	for _, text := range conditionalAcceptances() {
		replace("conditional/"+text, text, "accepted", alert)
	}
	for _, tc := range phraseVotes() {
		replace("alone/"+tc.name, tc.text, "rejected", tc.alone)
	}
	decisionWarnings(func(name, text string, want expectation) { replace("warning/"+name, text, "accepted", want) })
	for _, tc := range sourceVotes() {
		t.Run("source/"+tc.name, func(t *testing.T) {
			files := readExample(t)
			setPackStatus(t, files, tc.label)
			replaceFile(t, files, packPath, "## Context", "**Status: proposed**\n\n## Context")
			// A new Decision restores the amendment's ancestry after nested headings.
			replaceFile(t, files, packPath, "Accepted.", tc.decision+"\n\n## Decision")
			replayDecision(t, files, tc.want, packCitation(28+strings.Count(tc.decision, "\n")), nil)
		})
	}
}

func testDecisionControls(t *testing.T) {
	for _, label := range []string{"Rejected:", "**Rejected**:", "**Rejected:**"} {
		t.Run("designated/"+label, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, "Accepted.", "Accepted.\n### Storage\n"+label+" a designated repo")
			replayDecision(t, files, localHold, packCitation(26), nil)
		})
	}
	t.Run("observation spans", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, "Accepted.", "**Approved** by\nall. Withdrawn.\n### Review\n#### Outcome: Rejected.")
		replayDecision(t, files, expectation{"locations", "AUR", "unknown", "unknown", true}, packCitation(27), func(t *testing.T, b *Record) {
			want := []Observation{
				{Path: packPath, HeadingPath: []string{"Decision"}, Span: Span{20, 21}, Form: "**Approved** by all.", Disposition: "accepted"},
				{Path: packPath, HeadingPath: []string{"Decision"}, Span: Span{21, 21}, Form: "Withdrawn.", Disposition: "unknown"},
				{Path: packPath, HeadingPath: []string{"Decision", "Review", "Outcome: Rejected."}, Span: Span{23, 23}, Form: "Outcome: Rejected.", Disposition: "rejected"},
			}
			if !reflect.DeepEqual(b.Observations, want) {
				t.Fatalf("wrong source positions: %+v", b.Observations)
			}
		})
	})
	for _, tc := range []decisionCopyCase{
		{"rejection with successor", "superseded", "superseded", `["ADR-004"]`, `["ADR-004"]`, "Rejected.", expectation{"opposition", "R", "rejected", "unknown", true}, ""},
		{"disputed successor", "superseded", "superseded", "[]", `["ADR-004"]`, "Accepted.", expectation{"disputed", "A", "accepted", "unknown", true}, "copy_mismatch"},
	} {
		t.Run("succession/"+tc.name, func(t *testing.T) {
			replayDecision(t, tc.files(t), tc.want, packCitation(24), func(t *testing.T, b *Record) {
				if hasFinding(b, "superseded_by", "copy_mismatch") != (tc.wantCopy != "") {
					t.Errorf("successor drift %v", b.Findings)
				}
			})
		})
	}
	for _, tc := range []struct{ name, from, to string }{
		{"h1", "# ADR-003: Pack", "# ADR-003: Other"},
		{"separator", "Pack\n\n## Context", "Pack\n## Context"},
		{"empty", "", " \n"},
	} {
		for _, opposed := range []bool{false, true} {
			t.Run(fmt.Sprintf("unavailable/%s/opposed=%t", tc.name, opposed), func(t *testing.T) {
				files := readExample(t)
				if opposed {
					replaceFile(t, files, packPath, "status: accepted", "status: rejected")
				}
				from := tc.from
				if from == "" {
					_, from, _ = strings.Cut(string(files[packPath]), "Pack\n\n")
				}
				replaceFile(t, files, packPath, from, tc.to)
				projectionOrders(t, files, false, func(t *testing.T, r Result) {
					b := r.Archive.Records["ADR-003"]
					checkEvidence(t, b, expectation{"body unavailable", "", "unknown", "unknown", opposed})
					q := r.Paths[db]
					if b.Valid || r.Report.Valid || r.Complete || q.Accounts["ADR-003"] != Unmapped || q.Clauses[pack].Citation != nil || !includes(q.Incomplete, "source_malformed", packPath) {
						t.Fatalf("missing source credited: %v", r.Markers)
					}
					for _, id := range []string{store, legacy} {
						c := q.Clauses[id]
						if c.State != Withheld || len(c.Changes) > 0 || !reflect.DeepEqual(c.Citation, portableView().Clauses[id].Citation) || !includes(c.Incomplete, "status_uncertain", "ADR-003") || includes(c.Conflict, "decision_conflict", "ADR-003") != opposed {
							t.Errorf("unavailable body changed effects or lost causes at %s: %+v", id, c)
						}
					}
				})
			})
		}
	}
	for _, mode := range []string{"absent", "whitespace"} {
		t.Run("disputed declaration/"+mode, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, "## Consequences", "### Outcome\nFinal vote:\nRejected.\n\n## Consequences")
			if mode == "whitespace" {
				files[packSidecar] = append(files[packSidecar], '\t')
				replayDecision(t, files, disagreement, packCitation(24), nil)
				return
			}
			p := changeProof(t, files)
			delete(files, packSidecar)
			r := project(t, files, p, db)
			q := r.Paths[db]
			checkEvidence(t, r.Archive.Records["ADR-003"], disagreement)
			if r.Authority["ADR-003"].Manual || q.Clauses[pack] != nil || q.Accounts["ADR-003"] != Unmapped || !includes(q.Incomplete, "missing_exact", "ADR-003") || !includes(q.Incomplete, "declaration_absent", packSidecar) {
				t.Fatalf("deletion masked dispute: %v", q.Markers)
			}
			assertStatusConflict(t, q.Clauses[legacy])
			assertStatusConflict(t, q.Clauses[store])
		})
	}
}

func TestNestedVerdict(t *testing.T) {
	cases := []verdictCase{
		{"numbered", "#### Outcome\n2) **Rejected** because the evidence failed.", disagreement},
		{"review", "### Review\n###### Storage\n- Rejected because it is slow.", disagreement},
		{"final", "### Storage\n1. **Final decision.** Rejected because it is slow.", disagreement},
		{"update", "### Storage\n- **Update:** Rejected because it is slow.", disagreement},
		{"final option", "### Storage\n- **Final decision.** Rejected: a designated repo", localHold},
		{"update option", "### Storage\n**Update:** Rejected: a designated repo", localHold},
		{"repo option", "### Storage\nRejected: a designated repo", localHold},
		{"record", "### Storage\n- Rejected because it conflicts with ADR-003.", localHold},
		{"ambiguous", "### Storage\nRejected: a concern (first) and a reservation (second).", localHold},
		{"other digits", "### Storage\n- Rejected because it conflicts with ADR-0030.", localHold},
		{"storage", "### Storage\n- Rejected because it is slow.", localHold},
		{"Captain", "### Storage\nRejected: a Captain-only gate (slow) and a local copy (stale).", isolated},
		{"reviewer", "### Storage\nRejected: a reviewer queue (slow) and a local copy (see ADR-002).", isolated},
		{"pair", "### Storage\nRejected: a local copy (stale) and a remote copy (slow).", isolated},
		{"reuse", "### Storage\nRejected: reusing the `v1` format.", isolated},
		{"choice", "## Decision addendum\n**Decided: the storage unit is the project.**\n**Rejected.**\n- **Per-user storage.** Duplicates data.\n- **One shared volume.** Couples projects.\n\n**Residuals.**\n- **Space.** Budget separately.", repeated},
	}
	// Keep the original inputs, including bare labelled reasons adjacent to
	// the first vote. The merged table also covers majority and reversal.
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, "## Consequences", tc.text+"\n\n## Consequences")
			replayDecision(t, files, tc.want, packCitation(24), nil)
		})
	}
	for _, tail := range []string{"", "\n- **Second reason.** Cost.\n\n**Next steps.** New proposal."} {
		t.Run(fmt.Sprintf("addendum/two=%t", tail != ""), func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, "## Consequences", "## Decision addendum\nDecided: adopt.\n**Rejected.**\n- **Reason.** Risk."+tail+"\n\n## Consequences")
			replayDecision(t, files, choiceConflict, packCitation(24), nil)
		})
	}
	for _, label := range []string{"Rejected:", "**Rejected**:", "**Rejected:**"} {
		for _, tc := range []struct{ heading, reason string }{
			{"Outcome", "a majority rejects this ADR"}, {"Outcome", "a majority rejects this ADR."}, {"Outcome", "a material risk"}, {"Outcome", "a material risk."},
			{"Outcome", "insufficient evidence."}, {"Final vote on ADR-003", "the Captain rejects this ADR in its entirety."}, {"Review", "insufficient evidence."}, {"Vote", "a majority rejects this ADR"},
		} {
			t.Run(tc.heading+"/"+label+"/"+tc.reason, func(t *testing.T) {
				files := readExample(t)
				replaceFile(t, files, packPath, "Accepted.", "Accepted.\n### "+tc.heading+"\n"+label+" "+tc.reason)
				// "on ADR-003" is outside the outcome heading grammar.
				want := disagreement
				if tc.heading == "Final vote on ADR-003" {
					want = localHold
				}
				replayDecision(t, files, want, packCitation(26), nil)
			})
		}
	}
}

func TestLegacyProjection(t *testing.T) {
	const index = "docs/adr/index.json"
	files := map[string][]byte{index: readRepoFile(t, index)}
	idx, err := decisionrecord.ParseIndex(files[index])
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{index}
	for _, item := range idx.Records {
		files[item.Path] = readRepoFile(t, item.Path)
		paths = append(paths, item.Path, "docs/adr/clauses/"+strings.TrimPrefix(item.ID, "ADR-")+".json")
	}
	req := exampleRequest()
	req.Declaration.Path = index
	f := &recordingFetcher{files: files}
	r := Check(t.Context(), repodoc.Resolver{Fetcher: f}, Query{Index: req, Repository: exampleRepository(), Snapshot: instant(60), Paths: []string{db}}, nil)
	checkReads(t, f, req, paths)
	q := r.Paths[db]
	if r.Complete || q.Complete || len(q.Clauses) != 0 || len(q.Accounts) != len(idx.Records) || len(r.Authority) != len(idx.Records) || !bytes.Equal(r.Archive.Index.Raw, files[index]) {
		t.Fatalf("legacy archive claimed coverage or lost records: %d accounts, %d clauses, complete=%t", len(q.Accounts), len(q.Clauses), q.Complete)
	}
	for i, item := range idx.Records {
		id := item.ID
		rec := recordAt(t, r.Archive, id)
		if id == "ADR-063" {
			// The rejected alternatives in both addenda are local choices.
			// Derive source lines from literal anchors so front matter can move.
			want := []Observation{
				{HeadingPath: []string{"Decision"}, Form: "**ACCEPTED — container isolation primary, clone+sandbox fallback.**"},
				{HeadingPath: []string{"Decision addendum (E51.4 / #2137): daemon-dependent gate commands"}, Form: "**Decided: option (b), with least privilege** (operator decision on the #2137 plan approval)."},
				{HeadingPath: []string{"Decision addendum (E51.18 / #3967): persistent per-runner cache volume"}, Form: "**Decided: the poisoning boundary is the RUN, realized as the runner PROCESS.**"},
			}
			for j := range want {
				line := legacyLine(t, files[item.Path], want[j].Form)
				want[j].Path, want[j].Span, want[j].Disposition = item.Path, Span{line, line}, "accepted"
			}
			if rec.Status != "accepted" || rec.Decision != "accepted" || !reflect.DeepEqual(rec.Observations, want) {
				t.Errorf("ADR-063 alternatives changed the Decision evidence: %+v", rec.Observations)
			}
		}
		checkProof(t, r.Authority[id], false, nil, Reason{"missing_provider", id}, Reason{"missing_exact", id})
		if !bytes.Equal(rec.Source.Raw, files[item.Path]) || rec.Sidecar.State != Absent || q.Accounts[id] != Unmapped ||
			!includes(q.Incomplete, "declaration_absent", paths[2*i+2]) || !includes(q.Incomplete, "unmapped", id) || !includes(q.Incomplete, "missing_exact", id) || !includes(q.Incomplete, "missing_provider", id) {
			t.Errorf("missing explicit legacy gap for %s: %s %+v", id, q.Accounts[id], r.Authority[id])
		}
	}
}

// A glob inside the annotation is opaque to emphasis pairing. The
// following statement still occupies the label's adjacent vote slot.
func TestAnnotatedOutcomeProjection(t *testing.T) {
	for _, tc := range annotatedOutcomes() {
		t.Run(tc.name, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, "## Consequences", "### "+tc.heading+"\nStill considering.\n\n## Consequences")
			replayDecision(t, files, slotHold, packCitation(24), func(t *testing.T, b *Record) {
				want := []Observation{
					{Path: packPath, HeadingPath: []string{"Decision"}, Span: Span{20, 20}, Form: "Accepted.", Disposition: "accepted"},
					{Path: packPath, HeadingPath: []string{"Decision", tc.heading}, Span: Span{29, 29}, Form: "Still considering.", Disposition: "unknown"},
				}
				if !reflect.DeepEqual(b.Observations, want) {
					t.Errorf("annotated outcome (see adrclause/README.md): got %+v want %+v", b.Observations, want)
				}
			})
		})
	}
}

// Exercise the inactive-source exception with real approvals, before and
// after losing the candidate bytes. The conflicting pair shares the current H.
func TestLostDeclarationConflict(t *testing.T) {
	for _, status := range []string{"proposed", "rejected"} {
		for _, order := range []string{"forward", "reverse", "index", "both"} {
			for _, mode := range []string{"conflict", "transfer", "singleton", "redelivery", "retired", "missing preimage", "unverified", "stale"} {
				t.Run(status+"/"+order+"/"+mode, func(t *testing.T) {
					checkLostDeclaration(t, status, order, mode)
				})
			}
		}
	}
}

func checkLostDeclaration(t *testing.T, status, order, mode string) {
	const id = "ADR-003"
	files, p := readExample(t), approvedExample(t)
	setPackStatus(t, files, status)
	replaceFile(t, files, packPath, "Accepted.", status+".")
	if order == "index" || order == "both" {
		reverseIndex(t, files)
	}
	before := loadFiles(t, files)
	s := exampleStatements()[id]
	s.RegionSHA256 = before.Records[id].RegionSHA256
	first := putStatement(p.Catalog, s)
	s.DeclarationSHA256 = fmt.Sprintf("%x", sha256.Sum256(append(slices.Clone(files[packSidecar]), ' ')))
	second := putStatement(p.Catalog, s)
	p.Acts = slices.DeleteFunc(p.Acts, func(a act) bool { return a.Current.Issue == s.Issue })
	p.Acts = append(p.Acts, exampleAct("approve", s.Issue, first, "", 1))
	live := map[string]UseClass{first: Exact}
	conflict := ReasonSet{}
	gaps := ReasonSet{{"missing_exact", id}: {}, {"unknown_declaration", first}: {}}
	var prior []Reason
	switch mode {
	case "conflict", "transfer":
		live[second] = Competitor
		conflict = ReasonSet{{"competing_approval", first}: {}, {"competing_approval", second}: {}}
		gaps[Reason{"unknown_declaration", second}] = struct{}{}
	case "redelivery":
		second = first
	case "stale":
		second = putStatement(p.Catalog, exampleStatements()[id])
		gaps[Reason{"stale_region", second}] = struct{}{}
	case "missing preimage":
		delete(p.Catalog, second)
		prior = []Reason{{"missing_preimage", second}}
	}
	other := exampleAct("approve", s.Issue, second, "", 2)
	switch mode {
	case "singleton":
		// Only the first approval survives deletion.
	case "transfer":
		old := putStatement(p.Catalog, exampleStatements()[id])
		move := exampleAct("replace", s.Issue, old, second, 3)
		twin := move
		twin.Current.ID, twin.Current.Author.Verified = "twin", false
		twin.Attested = twin.Current
		p.Acts = append(p.Acts, exampleAct("approve", s.Issue, old, "", 2), move, twin)
		prior = []Reason{{"actor_verification", twin.Current.ID}}
	case "unverified":
		other.Seat.Verified = false
		p.Acts = append(p.Acts, other)
		prior = []Reason{{"seat_interval", other.Current.ID}}
		gaps[Reason{"unknown_declaration", second}] = struct{}{}
	case "retired":
		p.Acts = append(p.Acts, other, exampleAct("withdraw", s.Issue, second, "", 3))
	default:
		p.Acts = append(p.Acts, other)
	}
	for _, gap := range prior {
		gaps[gap] = struct{}{}
	}
	if order == "reverse" || order == "both" {
		slices.Reverse(p.Acts)
	}
	checkProof(t, VerifyAuthority(t.Context(), p.Repo, p.At, p, before)[id], len(conflict)+len(prior) == 0, live, prior...)
	delete(files, packSidecar)
	r := runCheck(t, &recordingFetcher{files: files}, p, exampleCommit, db, "tools/report")
	q := r.Paths[db]
	a := r.Authority[id]
	if a.Manual || len(a.Live) != 0 || !maps.Equal(a.Conflict, conflict) || !maps.Equal(a.Incomplete, gaps) {
		t.Errorf("after deletion authority %+v, want conflict %v gaps %v", a, conflict, gaps)
	}
	if r.Complete || q.Complete || q.Accounts[id] != Unmapped || !includes(q.Incomplete, "unmapped", id) ||
		!includes(q.Incomplete, "declaration_absent", packSidecar) || !maps.Equal(q.Conflict, conflict) {
		t.Errorf("lost path causes %+v", q.Markers)
	}
	for key, kind := range map[string]string{legacy: "supersedes", store: "amends"} {
		c := q.Clauses[key]
		if c.Citation == nil || len(c.Changes) != 0 {
			t.Errorf("%s lost citation or retained changes %+v", key, c)
		}
		if mode == "singleton" || mode == "redelivery" || mode == "retired" {
			if c.State != Governing || c.blocked() {
				t.Errorf("inactive source blocked %s %+v", key, c)
			}
			continue
		}
		if c.State != Withheld || !maps.Equal(c.Conflict, conflict) || !includes(c.Incomplete, "unexplained_"+kind, id) {
			t.Errorf("%s state=%s causes=%v", key, c.State, c.Markers)
		}
		for gap := range gaps {
			if !includes(q.Incomplete, gap.Code, gap.CauseID) || !includes(c.Incomplete, gap.Code, gap.CauseID) {
				t.Errorf("%s lost %v on path or clause", key, gap)
			}
		}
	}
	checkProof(t, r.Authority["ADR-004"], true, exactTools())
	if c := r.Paths["tools/report"].Clauses["ADR-004.inspect"]; c.State != Governing || c.Citation == nil {
		t.Errorf("independent approval lost %+v", c)
	}
}

// The selectors and owner mapping come from ADR-106 A1. The sidecar,
// check names, approvals and verdicts exist only in this fixture.
func TestADR106DeviationChecks(t *testing.T) {
	const (
		index   = "docs/adr/index.json"
		sidecar = "docs/adr/clauses/106.json"
		path    = "backend/internal/audit/categories.go"
		heading = "Amendment A1: audit reads project run references the caller cannot see (ratified by the Captain 2026-12-12)"
		issue   = "https://github.com/kuhlman-labs/fishhawk/issues/4575"
		batch   = "https://github.com/kuhlman-labs/fishhawk/issues/6347"
	)
	// Retain the empty link lists that Record's omitempty would drop.
	var shipped struct {
		Version string            `json:"schema_version"`
		Records []json.RawMessage `json:"records"`
	}
	if err := json.Unmarshal(readRepoFile(t, index), &shipped); err != nil {
		t.Fatal(err)
	}
	var record decisionrecord.Record
	for _, raw := range shipped.Records {
		if err := json.Unmarshal(raw, &record); err != nil {
			t.Fatal(err)
		}
		if record.ID == "ADR-106" {
			shipped.Records = []json.RawMessage{raw}
			break
		}
	}
	if record.ID != "ADR-106" {
		t.Fatal("shipped index lacks ADR-106")
	}
	one, err := json.Marshal(shipped)
	if err != nil {
		t.Fatal(err)
	}
	source := readRepoFile(t, record.Path)
	quotes := map[string]string{
		"ADR-106.rule2": "A new audit-backed read must either apply the projection or be added to the unprojected list by amending this ADR. The watch-events and diagnostics routes must be classified under this rule.",
		"ADR-106.rule3": "A caller may read unprojected payloads only for runs whose *entire* returned set it may see: the requested run, and each descendant checked individually.",
		"ADR-106.rule4": "   - **Structured run references** are redacted unless the viewer admits the referenced run. This covers identifier keys and nested ids, and applies whether or not the run is an ancestor.\n   - **Free text.** A canonical UUID inside prose, or alone under a free-text key, is redacted unless it is the entry's own run or a run the viewer admits.",
		"ADR-106.rule8": "   - Envelope fields describe the row's own run, which row admission has already authorized.\n   - Hash fields returned beside a projected payload must not let a caller confirm a redacted value (see D3).",
	}
	d := Declaration{SchemaVersion: "adr-clauses-v1", ADRID: "ADR-106", Scope: []string{path}, Exclusions: []string{}, Relationships: []Relationship{}}
	for _, id := range slices.Sorted(maps.Keys(quotes)) {
		d.Clauses = append(d.Clauses, Clause{ID: id, Kind: "rule", Paths: []string{path}, HeadingPath: []string{heading}, Quote: quotes[id], Qualifies: []string{}})
	}
	d.Deviations = []Deviation{
		{"ADR-106.d1", []string{"ADR-106.rule4"}, 6322, "synthetic-structured"},
		{"ADR-106.d2", []string{"ADR-106.rule3"}, 6325, "synthetic-authorization"},
		{"ADR-106.d3", []string{"ADR-106.rule8"}, 6328, "synthetic-hashes"},
		{"ADR-106.d4", []string{"ADR-106.rule8"}, 6329, "synthetic-envelope"},
		{"ADR-106.d5", []string{"ADR-106.rule4"}, 6330, "synthetic-forms"},
		{"ADR-106.d6", []string{"ADR-106.rule2"}, 6329, "synthetic-routes"},
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{index: one, record.Path: source, sidecar: raw}
	repo := Repository{"github", "github.com", "1225682426"}
	catalog := Catalog{}
	member := putStatement(catalog, Statement{BindingKey{repo, "ADR-106", issue, fixtureRegionHash(source)}, fmt.Sprintf("%x", sha256.Sum256(raw))})
	approval := exampleAct("approve", issue, member, "", 1)
	approval.Current.Author.Host = repo.Host
	approval.Attested = approval.Current
	approval.Owner.Repo, approval.Owner.Workspace = repo, "fishhawk"
	approval.Seat.interval, approval.Seat.Holder = approval.Owner, approval.Current.Author
	req := repodoc.Request{Repo: forge.RepoRef{Owner: "kuhlman-labs", Name: "fishhawk", Host: repo.Host, ID: repo.RepoID},
		BaseRef: exampleCommit, Declaration: repodoc.Declaration{Path: index}}
	q := Query{Index: req, Repository: repo, Snapshot: instant(60), Paths: []string{path}, ArtifactRevision: artifact}

	for _, tc := range []struct {
		name     string
		verdicts [6]checkVerdict
	}{
		{"D4 passes", [6]checkVerdict{checkPass, checkFail, checkPass, checkPass, checkFail, checkFail}},
		{"D6 passes", [6]checkVerdict{checkFail, checkPass, checkFail, checkFail, checkPass, checkPass}},
		{"missing D4", [6]checkVerdict{checkFail, checkPass, checkFail, "", checkPass, checkPass}},
		{"missing D6", [6]checkVerdict{checkPass, checkFail, checkPass, checkPass, checkFail, ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &exampleProvider{evidenceSnapshot: evidenceSnapshot{
				Repo: repo, At: instant(60), Authenticated: true, Independent: true, Catalog: catalog, Acts: []act{approval},
				Designation: designation{repo, true, batch}, Issues: map[string]issueEvidence{issue: {repo, true}, batch: {repo, true}},
			}}
			want := map[string][]Departure{}
			for i, v := range d.Deviations {
				row := Departure{ID: v.ID, OwnerIssue: v.OwnerIssue, ClosureCheck: v.ClosureCheck, ArtifactRevision: artifact}
				if verdict := tc.verdicts[i]; verdict != "" {
					p.Checks = append(p.Checks, checkObservation{MemberDigest: member, DeviationID: v.ID, ClosureCheck: v.ClosureCheck,
						ArtifactRevision: artifact, AsOf: instant(60), Verified: true, Verdict: verdict})
					row.Status = map[checkVerdict]DeviationStatus{checkPass: Resolved, checkFail: Unresolved}[verdict]
				} else {
					row.Resolution.Incomplete = ReasonSet{{"missing_check", v.ID}: {}}
				}
				want[v.Affected[0]] = append(want[v.Affected[0]], row)
			}
			for range 2 {
				f := &recordingFetcher{files: files}
				r := Check(t.Context(), repodoc.Resolver{Fetcher: f}, q, p)
				checkReads(t, f, req, []string{index, record.Path, sidecar})
				checkProof(t, r.Authority["ADR-106"], true, map[string]UseClass{member: Exact})
				view := r.Paths[path]
				if !r.Complete || !view.Complete || len(view.Clauses) != len(quotes) || r.ArtifactRevision != artifact || r.Archive.Revision != exampleCommit {
					t.Fatalf("coverage=%v findings=%v revisions=%s/%s", view, r.Report.Findings, r.ArtifactRevision, r.Archive.Revision)
				}
				for id, quote := range quotes {
					c := view.Clauses[id]
					if c == nil || c.State != Governing || c.Citation == nil || c.Citation.ClauseID != id || c.Citation.RecordID != "ADR-106" ||
						c.Citation.Path != record.Path || c.Citation.Revision != exampleCommit || c.Citation.Quote != quote || !slices.Equal(c.Citation.HeadingPath, []string{heading}) {
						t.Fatalf("%s lost governing text or citation %+v", id, c)
					}
					if !reflect.DeepEqual(c.Deviations, want[id]) {
						t.Errorf("%s got %+v want %+v", id, c.Deviations, want[id])
					}
				}
				slices.Reverse(p.Checks)
			}
		})
	}
}

const queuePath = "src/queue.go"

// The provider fails its second lookup. Build a separate copy for each
// query and for the immutability comparison, including nested ruling facts.
func checkRulingPair(t *testing.T, q Query, provider func() *exampleProvider) Result {
	t.Helper()
	run := func(query Query) Result {
		t.Helper()
		p, before := provider(), provider()
		// approvedExample iterates a map. Preserve this delivery's order.
		before.Acts = slices.Clone(p.Acts)
		f := &recordingFetcher{files: readExample(t)}
		got := Check(t.Context(), repodoc.Resolver{Fetcher: f}, query, p)
		checkReads(t, f, query.Index, []string{exampleIndex, "policy/log/001-store.md", storeFile,
			"policy/log/002-legacy.md", "policy/log/clauses/002.json", packPath, packSidecar, toolsPath, toolsFile})
		if p.requests != 1 || p.requested != exampleRepository() || p.when != instant(60) {
			t.Fatalf("snapshot reads=%d key=%v at=%v, want one pinned lookup (see adrclause/README.md, adrclause/docs/rulings.md and docs/spec/adr-clauses-v1.md)", p.requests, p.requested, p.when)
		}
		if !reflect.DeepEqual(p.evidenceSnapshot, before.evidenceSnapshot) {
			t.Fatal("Check mutated provider evidence")
		}
		return got
	}
	got := run(q)
	q.Rulings = nil
	plain := run(q)
	rules := got
	rules.Rulings = nil
	if plain.Rulings != nil || !reflect.DeepEqual(rules, plain) {
		t.Fatalf("ruling lookup changed the rule result or nil request produced rows: markers=%v/%v rows=%+v", rules.Markers, plain.Markers, plain.Rulings)
	}
	return got
}

func TestCheckRulingSnapshotParity(t *testing.T) {
	t.Run("eligibility", func(t *testing.T) {
		// Empty selection also yields no rows after a full projection.
		// Check the decision to enter it separately from the result.
		var absent *RulingRequest
		empty := &RulingRequest{Issue: blockIssue, Decisions: []string{}}
		full := &RulingRequest{Issue: blockIssue, Decisions: []string{"D89"}}
		if absent.requested() || empty.requested() || !full.requested() {
			t.Fatalf("ruling eligibility nil=%t empty=%t selected=%t", absent.requested(), empty.requested(), full.requested())
		}
	})
	for _, name := range []string{"pass_fail", "missing_placement", "no_checks", "conflict", "blank_revision", "nil_request", "empty_decisions"} {
		t.Run(name, func(t *testing.T) {
			q := rulingQuery()
			q.Paths = []string{db, queuePath, db}
			q.Snapshot = instant(60).In(time.FixedZone("query", 3600))
			q.Rulings.Decisions = []string{"D89", "D117", "D89"}
			want := portableView()
			deps := want.Clauses[store].Deviations
			switch name {
			case "blank_revision":
				q.ArtifactRevision = ""
				for i := range deps {
					deps[i].ArtifactRevision = ""
					deps[i].Resolution.Incomplete[Reason{"missing_artifact_revision", deps[i].ID}] = struct{}{}
				}
			case "no_checks":
				// portableView already expects both missing_check causes.
			default:
				deps[0].Status, deps[0].Resolution = Resolved, Markers{}
				deps[1].Status, deps[1].Resolution = Unresolved, Markers{}
				switch name {
				case "conflict":
					deps[0].Status = ""
					deps[0].Resolution = Markers{Conflict: ReasonSet{{"check_conflict", "ADR-001.import"}: {}}}
				case "nil_request":
					q.Rulings = nil
				case "empty_decisions":
					q.Rulings.Decisions = []string{}
				}
			}
			for _, delivery := range []string{"original", "reverse", "redelivery"} {
				t.Run(delivery, func(t *testing.T) {
					got := checkRulingPair(t, q, func() *exampleProvider {
						return combinedProvider(t, name, delivery)
					})
					if !got.Complete || got.blocked() || !got.Report.Valid || got.Archive.Revision != exampleCommit ||
						got.ArtifactRevision != q.ArtifactRevision || len(got.Paths) != 2 {
						t.Fatalf("rule result changed: complete=%t markers=%v paths=%d revisions=%q/%q", got.Complete, got.Markers, len(got.Paths), got.Archive.Revision, got.ArtifactRevision)
					}
					for id, s := range exampleStatements() {
						checkProof(t, got.Authority[id], true, map[string]UseClass{putStatement(Catalog{}, s): Exact})
					}
					for _, path := range []string{db, queuePath} {
						view := got.Paths[path]
						if !reflect.DeepEqual(view, want) {
							t.Fatalf("%s projection changed: store=%+v want departures=%+v (see adrclause/README.md and docs/spec/adr-clauses-v1.md)", path, view.Clauses[store], deps)
						}
					}
					if name == "nil_request" || name == "empty_decisions" {
						if got.Rulings != nil {
							t.Fatalf("no decisions requested, got %#v", got.Rulings)
						}
						return
					}
					wantCombinedRulings(t, got.Rulings, name == "missing_placement")
				})
			}
		})
	}
	testRulingQueryPaths(t)
}

func combinedProvider(t *testing.T, name, delivery string) *exampleProvider {
	t.Helper()
	p := rulingExample(t)
	p.At = instant(60).In(time.FixedZone("provider", -3600))
	_, other := claimFixture()
	other.Path = queuePath
	p.Rulings.Questions = append(p.Rulings.Questions, other)
	if name == "missing_placement" {
		p.Rulings.Placements = nil
	}
	pass := importPass()
	pass.AsOf = pass.AsOf.In(time.FixedZone("observation", 7200))
	retry := pass
	retry.DeviationID, retry.ClosureCheck, retry.Verdict = "ADR-001.retry", "Verify retries persist queued records", checkFail
	p.Checks = []checkObservation{pass, retry}
	switch name {
	case "no_checks":
		p.Checks = nil
	case "conflict":
		fail := pass
		fail.Verdict = checkFail
		p.Checks = append(p.Checks, fail)
	}
	switch delivery {
	case "reverse":
		slices.Reverse(p.Checks)
	case "redelivery":
		p.Checks = append(p.Checks, p.Checks...)
	}
	return p
}

func wantCombinedRulings(t *testing.T, got []Ruling, missing bool) {
	t.Helper()
	cite := captainCitation()
	claim, _ := claimFixture()
	var want []Ruling
	for _, path := range []string{db, queuePath} {
		lead := Ruling{Path: path, Issue: blockIssue, Decision: "D117", VerifyPlacement: true,
			Markers: Markers{Incomplete: ReasonSet{{"missing_ruling", "D117"}: {}}}}
		row := Ruling{Path: path, Issue: blockIssue, Decision: "D89"}
		if missing {
			row.VerifyPlacement = true
			row.Incomplete = ReasonSet{{"missing_placement", "D89"}: {}}
		} else {
			row.Citation = &cite
			row.Claims = []RulingClaim{{Passage: claim.Passage, BlockScope: claim.BlockScope, Scope: claim.Scope,
				Question: "records", Answer: "retain", InScope: true, Effective: true}}
		}
		want = append(want, lead, row)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("want one D117 lead and one D89 row per path (missing placement=%t), got %+v", missing, got)
	}
}

func testRulingQueryPaths(t *testing.T) {
	provider := func() *exampleProvider { return rulingExample(t) }
	t.Run("empty_query", func(t *testing.T) {
		q := rulingQuery()
		q.Paths = nil
		r := checkRulingPair(t, q, provider)
		if r.Complete || !maps.Equal(r.Incomplete, ReasonSet{{"empty_query", ""}: {}}) || len(r.Paths) != 0 || len(r.Rulings) != 0 {
			t.Fatalf("empty path query: markers=%v rows=%+v", r.Markers, r.Rulings)
		}
	})
	t.Run("invalid_path", func(t *testing.T) {
		const path = "src/./db.go"
		q := rulingQuery()
		q.Paths = []string{path}
		r := checkRulingPair(t, q, provider)
		want := ReasonSet{{"invalid_path", path}: {}}
		if r.Complete || r.Paths[path].Complete || !maps.Equal(r.Incomplete, want) || !maps.Equal(r.Paths[path].Incomplete, want) ||
			len(r.Rulings) != 1 || r.Rulings[0].Path != path || len(r.Rulings[0].Claims) != 1 {
			t.Fatalf("invalid path lost markers or ruling: markers=%v rows=%+v", r.Markers, r.Rulings)
		}
		c := r.Rulings[0].Claims[0]
		if c.Effective || c.InScope || !maps.Equal(c.Incomplete, ReasonSet{{"invalid_path", "D89"}: {}}) {
			t.Fatalf("invalid path applied claim or lost cause: %+v", c)
		}
	})
}
