package adrclause

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
)

const (
	db        = "src/db.go"
	artifact  = "9cc53f99172a34c89df6ae87b2f67566c5a13f01"
	storeFile = "policy/log/clauses/001.json"
	toolsFile = "policy/log/clauses/004.json"
	toolsPath = "policy/log/004-tools.md"
	offline   = "ADR-001.offline"
	pack      = "ADR-003.pack"
	legacy    = "ADR-002.legacy"
	keep      = "ADR-002.keep"
)

// A second read even at the same ref would see a different declaration.
type changingFiles struct{ *recordingFetcher }

func (f changingFiles) FetchFile(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, path, ref string) (*forge.FileContent, error) {
	doc, err := f.recordingFetcher.FetchFile(ctx, scope, repo, path, ref)
	if path == packSidecar {
		f.files[path] = []byte(`{"schema_version":"adr-clauses-v1","adr_id":"ADR-003","scope":["src/**"],"clauses":[],"relationships":[],"exclusions":[],"deviations":[]}`)
	}
	return doc, err
}

func runCheck(t *testing.T, f forge.FileFetcher, p EvidenceProvider, revision string, paths ...string) Result {
	t.Helper()
	req := exampleRequest()
	req.BaseRef = revision
	req.Scope = forge.FromRef("orchard:read")
	return Check(t.Context(), repodoc.Resolver{Fetcher: f}, Query{Index: req, Repository: exampleRepository(), Snapshot: instant(60), Paths: paths, ArtifactRevision: artifact}, p)
}

// Keep the sibling-edge order chosen by the fixture while independently
// reversing the index and the same set of acts. Compare complete outcomes.
func project(t *testing.T, files map[string][]byte, p *exampleProvider, paths ...string) Result {
	t.Helper()
	base := runCheck(t, &recordingFetcher{files: files}, p, exampleCommit, paths...)
	for _, order := range []string{"index", "events", "both"} {
		t.Run(order, func(t *testing.T) {
			input := maps.Clone(files)
			snapshot := *p
			snapshot.requests = 0
			if order != "events" {
				reverseIndex(t, input)
			}
			if order != "index" {
				snapshot.Acts = slices.Clone(p.Acts)
				slices.Reverse(snapshot.Acts)
			}
			r := runCheck(t, &recordingFetcher{files: input}, &snapshot, exampleCommit, paths...)
			if snapshot.requests != 1 || r.Complete != base.Complete || !reflect.DeepEqual(r.Authority, base.Authority) || !reflect.DeepEqual(r.Markers, base.Markers) || !reflect.DeepEqual(r.Paths, base.Paths) {
				t.Errorf("order changed authority, effects or blockers: calls=%d got %v want %v", snapshot.requests, r.Markers, base.Markers)
			}
		})
	}
	return base
}

// Construct a fresh test approval from explicitly supplied fixture bytes,
// independently of Load, ParseDeclaration and the production binding codec.
func replaceProof(p *exampleProvider, id string, source, sidecar []byte) string {
	s := exampleStatements()[id]
	old := putStatement(p.Catalog, s)
	if source != nil {
		s.RegionSHA256 = fixtureRegionHash(source)
	}
	if sidecar != nil {
		s.DeclarationSHA256 = fmt.Sprintf("%x", sha256.Sum256(sidecar))
	}
	next := putStatement(p.Catalog, s)
	if next != old {
		p.Acts = append(p.Acts, exampleAct("replace", s.Issue, old, next, 2))
	}
	return next
}

func fixtureRegionHash(source []byte) string {
	source = bytes.ReplaceAll(source, []byte("\r\n"), []byte("\n"))
	_, after, _ := bytes.Cut(source, []byte("\n# "))
	_, region, _ := bytes.Cut(after, []byte("\n\n"))
	return fmt.Sprintf("%x", sha256.Sum256(append(bytes.TrimRightFunc(region, unicode.IsSpace), '\n')))
}

func wantDepartures() []Departure {
	row := func(id, check string) Departure {
		return Departure{
			ID: id, OwnerIssue: 201, ClosureCheck: check, ArtifactRevision: artifact,
			Resolution: Markers{Incomplete: ReasonSet{{"missing_check", id}: {}}},
		}
	}
	return []Departure{row("ADR-001.import", "Verify all imported records persist"), row("ADR-001.retry", "Verify retries persist queued records")}
}

// The two convergence endpoints differ only in whether reaching the
// competitor would spend an unproved-time transfer twice (2888caf5).
func convergingTools(c Catalog) []toolsHistory {
	statement := exampleStatements()["ADR-004"]
	var stale [5]string
	for i := range stale {
		statement.RegionSHA256 = strings.Repeat(fmt.Sprint(i+1), 64)
		stale[i] = putStatement(c, statement)
	}
	s, a, b, join, d := stale[0], stale[1], stale[2], stale[3], stale[4]
	replace := func(from, to string, n int) act { return exampleAct("replace", toolsIssue, from, to, n) }
	events := []act{approval(toolsDigest, 1), approval(s, 2), approval(b, 3), replace(s, a, 14), replace(b, d, 15), replace(a, join, 4), replace(d, join, 5)}
	events[3].TimeProven, events[4].TimeProven = false, false
	for i, key := range []string{s, a, b, d} {
		events = append(events, exampleAct("withdraw", toolsIssue, key, "", 6+i))
	}
	events = append(events, replace(join, s, 10), replace(a, b, 11))
	x := alternate(c, "a")
	return []toolsHistory{
		{"2888caf5/D", append(slices.Clone(events), replace(d, x, 12)), true, exactTools(), nil},
		{"2888caf5/B", append(events, replace(b, x, 12)), false, exactTools(), []Reason{{"act_time", events[3].Current.ID}, {"act_time", events[4].Current.ID}}},
	}
}

// Replace only the tools history. Its exclusion and its positive rule use
// the same snapshot, but the other records leave tools/report uncovered.
func testToolsHistory(t *testing.T) {
	const tools, inspect = "tools/report", "ADR-004.inspect"
	files := readExample(t)
	f := changingFiles{&recordingFetcher{files: maps.Clone(files), head: readExample(t)}}
	delete(f.head, packSidecar)
	provider := approvedExample(t)
	provider.changeOnRepeat = true
	clean := runCheck(t, f, provider, exampleCommit, db, tools)
	if len(f.reads) != 9 || provider.requests != 1 || !bytes.Equal(clean.Archive.Index.Raw, files[exampleIndex]) {
		t.Fatalf("multi-path reads=%v snapshots=%d index=%s", f.reads, provider.requests, clean.Archive.Index.Raw)
	}
	for id, record := range clean.Archive.Records {
		if !bytes.Equal(record.Source.Raw, files[record.Source.Path]) || !bytes.Equal(record.Sidecar.Raw, files[record.Sidecar.Path]) || !bytes.Equal(record.Declaration.Raw, files[record.Sidecar.Path]) {
			t.Errorf("%s lost original source or declaration bytes", id)
		}
	}
	if view := clean.Paths[tools]; len(view.Clauses) != 1 || !maps.Equal(view.Accounts, map[string]Accounting{"ADR-001": Unmapped, "ADR-002": Unmapped, "ADR-003": Unmapped, "ADR-004": Positive}) ||
		!maps.Equal(view.Incomplete, ReasonSet{{"unmapped", "ADR-001"}: {}, {"unmapped", "ADR-002"}: {}, {"unmapped", "ADR-003"}: {}}) {
		t.Fatalf("tools scope leaked %+v", view)
	}
	base := clean.Paths[tools].Clauses[inspect]
	citation := &Citation{"ADR-004", inspect, toolsPath, exampleCommit, []string{"Decision"}, "- Open archives read-only.", Span{21, 21}}
	if !clean.Paths[db].Complete || clean.Paths[tools].Complete || clean.Paths[tools].Accounts["ADR-004"] != Positive ||
		base.State != Governing || !reflect.DeepEqual(base.Citation, citation) {
		t.Fatalf("clean tools projection %+v citation %+v, check adrclause/README.md and docs/spec/adr-clauses-v1.md", clean.Paths[tools], base.Citation)
	}

	p := approvedExample(t)
	p.Acts = slices.DeleteFunc(p.Acts, func(a act) bool { return a.Current.Issue == toolsIssue })
	for _, row := range append(toolsHistories(p.Catalog), convergingTools(p.Catalog)...) {
		for _, order := range []string{"forward", "reverse", "index", "both"} {
			t.Run(row.name+"/"+order, func(t *testing.T) {
				files := readExample(t)
				if order == "index" || order == "both" {
					reverseIndex(t, files)
				}
				snapshot := *p
				snapshot.Acts = slices.Concat(p.Acts, row.events)
				if order == "reverse" || order == "both" {
					slices.Reverse(snapshot.Acts)
				}
				r := runCheck(t, &recordingFetcher{files: files}, &snapshot, exampleCommit, db, tools)
				proof := r.Authority["ADR-004"]
				checkProof(t, proof, row.manual, row.live, row.gaps...)
				for _, id := range []string{"ADR-001", "ADR-002", "ADR-003"} {
					if !reflect.DeepEqual(r.Authority[id], clean.Authority[id]) {
						t.Errorf("%s proof changed %+v", id, r.Authority[id])
					}
				}
				src, report := r.Paths[db], r.Paths[tools]
				if snapshot.requests != 1 || !r.Report.Valid || r.Complete || report.Complete || !reflect.DeepEqual(src.Clauses, clean.Paths[db].Clauses) {
					t.Errorf("tools history changed independent rules or coverage %+v", src)
				}
				if row.manual {
					if !reflect.DeepEqual(r.Paths, clean.Paths) {
						t.Errorf("lost exclusion or governing inspect %+v %+v", src, report.Clauses[inspect])
					}
					return
				}
				want := *base
				want.State = Withheld
				if len(row.gaps) > 0 {
					want.Incomplete = ReasonSet{}
				}
				for _, gap := range row.gaps {
					want.Incomplete[gap] = struct{}{}
				}
				if len(row.live) > 1 {
					want.Conflict = ReasonSet{}
					for digest := range row.live {
						want.Conflict[Reason{"competing_approval", digest}] = struct{}{}
					}
				}
				if !reflect.DeepEqual(report.Clauses[inspect], &want) {
					t.Errorf("lost cause or citation at inspect %+v want %+v", report.Clauses[inspect], want)
				}
				for path, view := range r.Paths {
					expected := ReasonSet{{"unmapped", "ADR-004"}: {}}
					maps.Copy(expected, clean.Paths[path].Incomplete)
					maps.Copy(expected, want.Incomplete)
					accounts := maps.Clone(clean.Paths[path].Accounts)
					accounts["ADR-004"] = Unmapped
					if view.Complete || !maps.Equal(view.Accounts, accounts) || !maps.Equal(view.Incomplete, expected) || !maps.Equal(view.Conflict, want.Conflict) {
						t.Errorf("%s granted tools coverage or lost causes %+v", path, view)
					}
				}
			})
		}
	}
}

func TestPortableProjection(t *testing.T) {
	t.Run("tools history", testToolsHistory)
	files := readExample(t)
	f := changingFiles{&recordingFetcher{files: maps.Clone(files), head: readExample(t)}}
	delete(f.head, packSidecar)
	p := approvedExample(t)
	p.changeOnRepeat = true
	got := runCheck(t, f, p, exampleCommit, db, db)
	if len(got.Authority) != 4 || len(got.Report.Clauses) != 8 || p.requests != 1 || len(f.reads) != 9 {
		t.Fatalf("proofs=%d clauses=%d snapshot calls=%d reads=%v", len(got.Authority), len(got.Report.Clauses), p.requests, f.reads)
	}
	if got.Archive.Revision != exampleCommit || got.ArtifactRevision != artifact {
		t.Fatalf("archive=%s artifact=%s, want %s and %s", got.Archive.Revision, got.ArtifactRevision, exampleCommit, artifact)
	}
	if !got.Complete || !got.Report.Valid || !got.Paths[db].Complete || len(got.Report.Findings) != 0 || len(got.Paths) != 1 {
		t.Fatalf("portable coverage=%t blockers=%v findings=%v, check adrclause/README.md and docs/spec/adr-clauses-v1.md", got.Complete, got.Markers, got.Report.Findings)
	}
	req := exampleRequest()
	req.Scope = forge.FromRef("orchard:read")
	checkReads(t, f.recordingFetcher, req, []string{exampleIndex, "policy/log/001-store.md", storeFile, targetPath, targetFile, packPath, packSidecar, toolsPath, toolsFile})
	if !bytes.Equal(got.Archive.Records["ADR-003"].Declaration.Raw, files[packSidecar]) {
		t.Fatal("second read replaced approved bytes")
	}
	for id, s := range exampleStatements() {
		checkProof(t, got.Authority[id], true, map[string]UseClass{putStatement(Catalog{}, s): Exact})
	}
	extend := Relationship{"ADR-003.extend", "amends", pack, store}
	encoding := Relationship{"ADR-003.encoding", "incorporates", pack, formatID}
	replace := Relationship{"ADR-003.replace", "supersedes", pack, legacy}
	outgoing := map[string][]Relationship{pack: {extend, encoding, replace}}
	incoming := map[string][]Relationship{store: {extend}, formatID: {encoding}, legacy: {replace}}
	if !reflect.DeepEqual(got.Report.Outgoing, outgoing) || !reflect.DeepEqual(got.Report.Incoming, incoming) || len(got.Report.Unexplained) != 0 || len(got.Report.LeadsFrom["ADR-003"]) != 2 {
		t.Fatalf("links %+v", got.Report)
	}
	wantEdge(t, got.Report, encoding, Supported) // No record-level counterpart.
	for _, e := range []Relationship{extend, replace} {
		wantEdge(t, got.Report, e, Supported)
		l := wantLead(t, got.Report, e.Kind, "ADR-003", clauseOwner(e.To), Supported)
		reverse := map[string]string{"amends": "amended_by", "supersedes": "superseded_by"}[e.Kind]
		origins := []Origin{
			{l.To, "front", reverse, Span{}, []string{"ADR-003"}},
			{l.To, "index", reverse, Span{}, []string{"ADR-003"}},
			{"ADR-003", "front", e.Kind, Span{}, []string{l.To}},
			{"ADR-003", "index", e.Kind, Span{}, []string{l.To}},
			{"ADR-003", "body", e.Kind, Span{30, 30}, []string{l.To}},
		}
		if !reflect.DeepEqual(l.Origins, origins) || !slices.Equal(l.Matches, []Relationship{e}) ||
			!slices.Equal(got.Report.LeadsTo[l.To], []*Lead{l}) || !slices.Equal(got.Report.Incoming[e.To], l.Matches) {
			t.Fatalf("change provenance %+v", l)
		}
	}
	want := portableView()
	if !reflect.DeepEqual(got.Paths[db], want) {
		t.Errorf("check adrclause/README.md and docs/spec/adr-clauses-v1.md, projection %+v want %+v", got.Paths[db], want)
		for id, c := range want.Clauses {
			if !reflect.DeepEqual(got.Paths[db].Clauses[id], c) {
				t.Errorf("%s got %+v want %+v", id, got.Paths[db].Clauses[id], c)
			}
		}
	}
	for _, tc := range []struct {
		name, id, host string
		match          bool
	}{
		{"matching repository", "42", "forge.example", true},
		{"different repository ID", "43", "forge.example", false},
		{"different repository host", "42", "other.example", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := exampleRequest()
			req.Repo.ID, req.Repo.Host = tc.id, tc.host
			q := Query{Index: req, Repository: exampleRepository(), Snapshot: instant(60), Paths: []string{db}, ArtifactRevision: artifact}
			fetch := &recordingFetcher{files: files}
			r := Check(t.Context(), repodoc.Resolver{Fetcher: fetch}, q, approvedExample(t))
			if len(fetch.reads) != 9 || !slices.Contains(fetch.reads, fileRead{exampleIndex, exampleCommit, req.Repo}) {
				t.Fatalf("archive reads %v", fetch.reads)
			}
			if r.Complete != tc.match || r.Paths[db].Complete != tc.match || len(r.Authority) != 4 {
				t.Errorf("complete=%t path=%t authorities=%d", r.Complete, r.Paths[db].Complete, len(r.Authority))
			}
			for id, auth := range r.Authority {
				if auth.Manual != tc.match || !tc.match && !includes(auth.Incomplete, "wrong_repository", id) {
					t.Errorf("%s manual=%t gaps=%v", id, auth.Manual, auth.Incomplete)
				}
			}
		})
	}
	t.Run("redirected target with original proof", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packSidecar, legacy, keep)
		r := project(t, files, approvedExample(t), db)
		q := r.Paths[db]
		l := wantLead(t, r.Report, "supersedes", "ADR-003", "ADR-002", Supported)
		if !slices.Equal(l.Matches, []Relationship{{"ADR-003.replace", "supersedes", pack, keep}}) ||
			r.Authority["ADR-003"].Manual || !includes(r.Incomplete, "missing_exact", "ADR-003") || r.Complete || q.Complete {
			t.Fatalf("redirected match %+v authority %+v", l, r.Authority["ADR-003"])
		}
		for _, id := range []string{legacy, keep} {
			c := q.Clauses[id]
			if c.State != Withheld || !includes(c.Incomplete, "unexplained_supersedes", "ADR-003") || len(c.Changes) != 0 || !reflect.DeepEqual(c.Citation, want.Clauses[id].Citation) {
				t.Errorf("%s want withheld with unexplained_supersedes and original citation, got %+v", id, c)
			}
		}
		if !reflect.DeepEqual(q.Clauses[online], want.Clauses[online]) || !reflect.DeepEqual(q.Clauses[offline], want.Clauses[offline]) {
			t.Fatal("unapproved change affected independent qualifiers")
		}
		if len(q.Clauses[legacy].Dependencies) != 0 || !slices.Equal(q.Clauses[keep].Dependencies, []string{pack}) {
			t.Errorf("candidate dependency leaked, legacy=%v keep=%v", q.Clauses[legacy].Dependencies, q.Clauses[keep].Dependencies)
		}
		refreshed := project(t, files, changeProof(t, files), db)
		clauses := refreshed.Paths[db].Clauses
		if !refreshed.Complete || !refreshed.Authority["ADR-003"].Manual || clauses[legacy].State != Governing ||
			clauses[keep].State != Displaced || !slices.Equal(clauses[keep].Changes, l.Matches) || !reflect.DeepEqual(clauses[store], want.Clauses[store]) {
			t.Fatalf("fresh approval did not redirect only supersession, legacy=%+v keep=%+v", clauses[legacy], clauses[keep])
		}
	})
	replaceFile(t, files, packSidecar, `    {"id": "ADR-003.encoding", "kind": "incorporates", "from": "ADR-003.pack", "to": "ADR-001.format"},`+"\n", "")
	t.Run("explicit replacement", func(t *testing.T) {
		p := approvedExample(t)
		s := exampleStatements()["ADR-003"]
		old := putStatement(p.Catalog, s)
		s.DeclarationSHA256 = "ba31499ffc37dacf5fae3e97e52bc1ce2df4dcaff95b321d5c9f61d37e01a9f2"
		next := putStatement(p.Catalog, s)
		p.Acts = append(p.Acts, exampleAct("replace", s.Issue, old, next, 2))
		r := project(t, files, p, db)
		checkProof(t, r.Authority["ADR-003"], true, map[string]UseClass{next: Exact})
		want.Clauses[pack].Dependencies = nil
		if !r.Complete || !reflect.DeepEqual(r.Paths[db], want) || !slices.Equal(r.Report.Outgoing[pack], []Relationship{extend, replace}) || len(r.Report.Incoming[formatID]) != 0 {
			t.Fatalf("replacement lost independent effects %+v", r.Paths[db])
		}
	})
	t.Run("original proof", func(t *testing.T) {
		r := project(t, files, approvedExample(t), db)
		// Removing incorporation invalidates approval of the entire declaration,
		// including the scope of the otherwise unchanged supersession.
		if r.Complete || r.Authority["ADR-003"].Manual || r.Paths[db].Clauses[legacy].State != Withheld || r.Paths[db].Clauses[keep].State != Withheld {
			t.Fatalf("drift legacy=%s keep=%s", r.Paths[db].Clauses[legacy].State, r.Paths[db].Clauses[keep].State)
		}
	})
}

func TestDeviationIsolation(t *testing.T) {
	for _, order := range []string{"forward", "index", "events", "both"} {
		t.Run("missing artifact revision/"+order, func(t *testing.T) {
			files, proof := readExample(t), approvedExample(t)
			if order == "index" || order == "both" {
				reverseIndex(t, files)
			}
			if order == "events" || order == "both" {
				slices.Reverse(proof.Acts)
			}
			q := Query{Index: exampleRequest(), Repository: exampleRepository(), Snapshot: instant(60), Paths: []string{db}}
			r := Check(t.Context(), repodoc.Resolver{Fetcher: &recordingFetcher{files: files}}, q, proof)
			want := wantDepartures()
			for i := range want {
				want[i].ArtifactRevision = ""
				want[i].Resolution.gap("missing_artifact_revision", want[i].ID)
			}
			c := r.Paths[db].Clauses[store]
			if !r.Complete || !r.Paths[db].Complete || c.State != Governing || !reflect.DeepEqual(c.Deviations, want) {
				t.Fatalf("missing revision: coverage=%t departures=%+v", r.Complete, c.Deviations)
			}
		})
	}
	t.Run("repeated affected clause", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		replaceFile(t, files, storeFile, `"affected": ["ADR-001.store"]`, `"affected": ["ADR-001.store","ADR-001.format","ADR-001.store"]`)
		replaceProof(p, "ADR-001", nil, files[storeFile])
		r := project(t, files, p, db)
		c := r.Paths[db].Clauses
		if !r.Complete || !reflect.DeepEqual(c[store].Deviations, wantDepartures()) || !reflect.DeepEqual(c[formatID].Deviations, wantDepartures()[:1]) {
			t.Fatalf("expected one row per deviation and clause, got %v / %v", c[store].Deviations, c[formatID].Deviations)
		}
	})
	t.Run("stable order", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		replaceFile(t, files, storeFile, "ADR-001.import", "ADR-001.z")
		replaceProof(p, "ADR-001", nil, files[storeFile])
		rows := project(t, files, p, db).Paths[db].Clauses[store].Deviations
		if len(rows) != 2 || rows[0].ID != "ADR-001.retry" || rows[1].ID != "ADR-001.z" {
			t.Fatalf("deviation order %+v", rows)
		}
	})

	testDeviationVisibility(t, false)
	t.Run("closure hint", testClosureHint)
}

func testClosureHint(t *testing.T) {
	p := approvedExample(t)
	p.Issues["https://forge.example/orchard/archive/issues/201"] = issueEvidence{p.Repo, true}
	hint := exampleAct("approve", "https://forge.example/orchard/archive/issues/201", toolsDigest, "", 3)
	hint.Current.Body = "Closed #201"
	hint.Attested = hint.Current
	p.Acts = append(p.Acts, hint)
	r := project(t, readExample(t), p, db)
	c := r.Paths[db].Clauses[store]
	if c == nil || !reflect.DeepEqual(c.Deviations, wantDepartures()) || !r.Complete || c.State != Governing {
		t.Fatalf("closure hint changed rule or checks %+v", c)
	}
}

func testDeviationVisibility(t *testing.T, withPass bool) {
	for _, mode := range []string{"invalid target", "unapproved", "out of scope", "other path", "superseded", "rejected"} {
		t.Run(mode, func(t *testing.T) {
			files, p := readExample(t), approvedExample(t)
			switch mode {
			case "invalid target":
				replaceFile(t, files, storeFile, `"affected": ["ADR-001.store"]`, `"affected": ["ADR-001.store","ADR-001.none"]`)
			case "unapproved":
				p.Acts = slices.DeleteFunc(p.Acts, func(a act) bool { return a.Current.Issue == exampleStatements()["ADR-001"].Issue })
			case "out of scope":
				replaceFile(t, files, storeFile, `"scope": ["src/**"]`, `"scope": ["tools/**"]`)
				replaceFile(t, files, storeFile, `"affected": ["ADR-001.store"]`, `"affected": ["ADR-002.keep"]`)
			case "other path":
				replaceFile(t, files, storeFile, `"affected": ["ADR-001.store"]`, `"affected": ["ADR-004.inspect"]`)
			case "superseded", "rejected":
				replaceFile(t, files, "policy/log/001-store.md", "status: accepted", "status: "+mode)
				replaceFile(t, files, exampleIndex, `001-store.md", "status": "accepted"`, `001-store.md", "status": "`+mode+`"`)
				replaceFile(t, files, "policy/log/001-store.md", "Accepted for src.", mode+".")
			}
			member := replaceProof(p, "ADR-001", files["policy/log/001-store.md"], files[storeFile])
			if withPass {
				pass := importPass()
				pass.MemberDigest = member
				p.Checks = []checkObservation{pass}
			}
			r := project(t, files, p, db)
			if len(r.Paths[db].Clauses[keep].Deviations) != 0 {
				t.Fatal("out of scope deviation reached keep")
			}
			if mode == "out of scope" {
				return
			}
			c := r.Paths[db].Clauses[store]
			if mode == "invalid target" || mode == "other path" {
				if !reflect.DeepEqual(c.Deviations, wantDepartures()[1:]) || c.State != Governing ||
					mode == "other path" && (!r.Complete || r.Paths[db].Clauses["ADR-004.inspect"] != nil) {
					t.Fatalf("affected reference %+v", c)
				}
			} else if mode == "rejected" {
				if len(c.Deviations) != 0 || len(c.Dependencies) != 0 || c.State != Inactive || !r.Authority["ADR-001"].Manual {
					t.Fatalf("inactive deviation %+v", c)
				}
			} else if len(c.Deviations) != 0 || c.State != Withheld {
				t.Fatalf("unsupported deviation %+v", c)
			}
		})
	}
}

func portableView() *Projection {
	want := &Projection{Complete: true, Accounts: map[string]Accounting{"ADR-001": Positive, "ADR-002": Positive, "ADR-003": Positive, "ADR-004": Residual}, Clauses: map[string]*Conclusion{}}
	add := func(id, path, heading, quote string, span Span, deps ...string) {
		headings := []string{"Decision"}
		if heading != "" {
			headings = append(headings, heading)
		}
		want.Clauses[id] = &Conclusion{State: Governing, Dependencies: deps, Citation: &Citation{clauseOwner(id), id, path, exampleCommit, headings, quote, span}}
	}
	const first = "policy/log/001-store.md"
	const second = "policy/log/002-legacy.md"
	add(store, first, "Writes", "- Store each record.\n  - Preserve its key.", Span{24, 25}, offline, online, pack)
	add(online, first, "Writes", "  - When online, wait for confirmation.", Span{26, 26})
	add(offline, first, "Writes", "  - When offline, queue the write instead.", Span{27, 27})
	add(formatID, first, "Encoding", "- Encode records as UTF-8.", Span{31, 31})
	add(legacy, second, "", "- Write one file per record.", Span{21, 21}, pack)
	add(keep, second, "", "- Keep the original timestamp.", Span{22, 22})
	add(pack, packPath, "Amendment", "- **Storage.** Pack records together using the encoding from ADR-001.", Span{24, 24}, formatID)
	want.Clauses[store].Changes = []Relationship{{"ADR-003.extend", "amends", pack, store}}
	want.Clauses[store].Deviations = wantDepartures()
	want.Clauses[legacy].Changes = []Relationship{{"ADR-003.replace", "supersedes", pack, legacy}}
	want.Clauses[legacy].State = Displaced
	return want
}

// Use independent conflict and gap sets even when deletion empties Live.
// project crosses event order with index order for each history.
func TestForkProjection(t *testing.T) {
	const id, tools, inspect = "ADR-004", "tools/report", "ADR-004.inspect"
	p := approvedExample(t)
	others := slices.DeleteFunc(slices.Clone(p.Acts), func(a act) bool { return a.Current.Issue == toolsIssue })
	database := portableView()
	for _, group := range []struct {
		name string
		rows []forkHistory
	}{
		{"regression", forkHistories(p.Catalog)},
		{"oracle", forkOracleRows(t, p.Catalog)},
		{"terminal", terminalHistories(t, p.Catalog)},
	} {
		for _, row := range group.rows {
			t.Run(group.name+"/"+row.name, func(t *testing.T) {
				files := readExample(t)
				if row.missing {
					delete(files, toolsFile)
				}
				proof := *p
				proof.Acts = slices.Concat(others, row.events)
				before := slices.Clone(proof.Acts)
				r := project(t, files, &proof, db, tools)
				checkForkAuthority(t, r.Authority[id], row.want)
				if proof.requests != 1 || !slices.Equal(proof.Acts, before) || !r.Report.Valid || r.Complete {
					t.Fatalf("snapshot calls=%d valid=%t complete=%t or changed history", proof.requests, r.Report.Valid, r.Complete)
				}
				for other, s := range exampleStatements() {
					if other != id {
						checkProof(t, r.Authority[other], true, map[string]UseClass{putStatement(Catalog{}, s): Exact})
					}
				}
				src, report := r.Paths[db], r.Paths[tools]
				if !reflect.DeepEqual(src.Clauses, database.Clauses) {
					t.Error("tools history changed database rules or citations")
				}
				gaps := maps.Clone(row.want.Incomplete)
				if !row.want.Manual {
					gaps[Reason{"unmapped", id}] = struct{}{}
				}
				if row.missing {
					gaps[Reason{"declaration_absent", toolsFile}] = struct{}{}
				}
				checkView := func(path string, accounts map[string]Accounting, expected ReasonSet) {
					t.Helper()
					view := r.Paths[path]
					if !row.want.Manual {
						accounts[id] = Unmapped
					}
					if view.Complete != (path == db && row.want.Manual) || !maps.Equal(view.Accounts, accounts) ||
						!maps.Equal(view.Incomplete, expected) || !maps.Equal(view.Conflict, row.want.Conflict) {
						t.Errorf("%s coverage %v markers %v want %v %v %v", path, view.Accounts, view.Markers, accounts, expected, row.want.Conflict)
					}
				}
				checkView(db, maps.Clone(database.Accounts), gaps)
				all := ReasonSet{{"unmapped", "ADR-001"}: {}, {"unmapped", "ADR-002"}: {}, {"unmapped", "ADR-003"}: {}}
				maps.Copy(all, gaps)
				checkView(tools, map[string]Accounting{"ADR-001": Unmapped, "ADR-002": Unmapped, "ADR-003": Unmapped, id: Positive}, all)
				if !maps.Equal(r.Incomplete, all) || !maps.Equal(r.Conflict, row.want.Conflict) {
					t.Errorf("lost query causes %v", r.Markers)
				}
				if row.missing {
					if len(report.Clauses) != 0 || r.Archive.Records[id].Sidecar.State != Absent {
						t.Errorf("deleted declaration supplied clauses %v", report.Clauses)
					}
					return
				}
				c := report.Clauses[inspect]
				state := Withheld
				if row.want.Manual {
					state = Governing
				}
				cite := &Citation{id, inspect, toolsPath, exampleCommit, []string{"Decision"}, "- Open archives read-only.", Span{21, 21}}
				if len(report.Clauses) != 1 || c == nil || c.State != state || !reflect.DeepEqual(c.Citation, cite) ||
					!maps.Equal(c.Conflict, row.want.Conflict) || !maps.Equal(c.Incomplete, row.want.Incomplete) {
					t.Errorf("inspect %+v want %s with citation and %v", c, state, row.want.Markers)
				}
			})
		}
	}
}

func TestPortableDeviationChecks(t *testing.T) {
	testDeviationVisibility(t, true)
	t.Run("closure hint", testClosureHint)
	for _, mode := range []string{"absent sidecar", "altered declaration"} {
		t.Run(mode, func(t *testing.T) {
			files, p := readExample(t), approvedExample(t)
			p.Checks = []checkObservation{importPass()}
			if mode == "absent sidecar" {
				delete(files, storeFile)
			} else {
				replaceFile(t, files, storeFile, `"owner_issue": 201`, `"owner_issue": 202`)
			}
			r := project(t, files, p, db)
			if r.Authority["ADR-001"].Manual || !includes(r.Incomplete, "missing_exact", "ADR-001") {
				t.Fatalf("declaration gained authority %+v", r.Authority["ADR-001"])
			}
			for id, c := range r.Paths[db].Clauses {
				if len(c.Deviations) != 0 {
					t.Fatalf("%s gained departures %+v", id, c.Deviations)
				}
			}
		})
	}
	assertRows := func(t *testing.T, files map[string][]byte, p *exampleProvider, want []Departure) {
		t.Helper()
		r := project(t, files, p, db)
		c := r.Paths[db].Clauses[store]
		if !r.Complete || !r.Authority["ADR-001"].Manual || c.State != Governing || !reflect.DeepEqual(c.Deviations, want) {
			t.Fatalf("complete=%t got %+v want %+v (see adrclause/README.md and docs/spec/adr-clauses-v1.md)", r.Complete, c.Deviations, want)
		}
	}
	t.Run("new name", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		pass, want := importPass(), wantDepartures()
		const renamed = "Check imported records twice"
		replaceFile(t, files, storeFile, pass.ClosureCheck, renamed)
		pass.MemberDigest = replaceProof(p, "ADR-001", nil, files[storeFile])
		p.Checks = []checkObservation{pass}
		want[0].ClosureCheck = renamed
		assertRows(t, files, p, want)
		p.Checks[0].ClosureCheck = renamed
		want[0].Status, want[0].Resolution = Resolved, Markers{}
		assertRows(t, files, p, want)
	})
	t.Run("prior member", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		files[storeFile] = append(files[storeFile], '\n')
		member := replaceProof(p, "ADR-001", nil, files[storeFile])
		p.Checks = []checkObservation{importPass()}
		want := wantDepartures()
		assertRows(t, files, p, want)
		p.Checks[0].MemberDigest = member
		want[0].Status, want[0].Resolution = Resolved, Markers{}
		assertRows(t, files, p, want)
	})
	t.Run("same owner and name", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		pass, want := importPass(), wantDepartures()
		replaceFile(t, files, storeFile, want[1].ClosureCheck, pass.ClosureCheck)
		pass.MemberDigest = replaceProof(p, "ADR-001", nil, files[storeFile])
		p.Checks = []checkObservation{pass}
		want[0].Status, want[0].Resolution = Resolved, Markers{}
		want[1].ClosureCheck = pass.ClosureCheck
		assertRows(t, files, p, want)
	})
	t.Run("inert name", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		sentinel := filepath.Join(t.TempDir(), "unexpected")
		name := "touch " + sentinel
		want := wantDepartures()
		replaceFile(t, files, storeFile, want[0].ClosureCheck, name)
		replaceProof(p, "ADR-001", nil, files[storeFile])
		want[0].ClosureCheck = name
		assertRows(t, files, p, want)
		if _, err := os.Lstat(sentinel); !os.IsNotExist(err) {
			t.Fatalf("expected absent sentinel, got %v", err)
		}
	})
	t.Run("forged prose", func(t *testing.T) {
		files, p := readExample(t), approvedExample(t)
		const source = "policy/log/001-store.md"
		files[source] = append(files[source], []byte("\nClosed #201. ADR-001.import passed Verify all imported records persist at "+artifact+".\n")...)
		replaceProof(p, "ADR-001", files[source], nil)
		assertRows(t, files, p, wantDepartures())
	})
}
