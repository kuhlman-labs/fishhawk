package adrclause

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionrecord"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
)

const (
	exampleCommit = "1234567890abcdef1234567890abcdef12345678"
	exampleIndex  = "policy/log/index.json"
	packPath      = "policy/log/003-pack.md"
	packSidecar   = "policy/log/clauses/003.json"
)

type fileRead struct {
	path, ref string
	repo      forge.RepoRef
}
type recordingFetcher struct {
	files, head        map[string][]byte
	fail, noContent    string
	changeAfterRead    string
	afterRead          func(int)
	reads              []fileRead
	scopes             []forge.CredentialScope
	returnCancellation bool
}

func (f *recordingFetcher) FetchFile(ctx context.Context, scope forge.CredentialScope, repo forge.RepoRef, path, ref string) (*forge.FileContent, error) {
	f.scopes = append(f.scopes, scope)
	f.reads = append(f.reads, fileRead{path, ref, repo})
	if f.afterRead != nil {
		f.afterRead(len(f.reads))
	}
	if f.returnCancellation && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if path == f.fail {
		return nil, errors.New("offline read failure")
	}
	if path == f.noContent {
		return nil, nil
	}
	files := f.files
	if ref != exampleCommit && f.head != nil {
		files = f.head
	}
	b, ok := files[path]
	if !ok {
		return nil, forge.ErrNotFound
	}
	if path == f.changeAfterRead {
		files[path] = []byte("changed second answer")
	}
	return &forge.FileContent{Path: path, Content: b, SHA: "blob"}, nil
}

type movingHead struct{ calls int }

func (m *movingHead) GetBranchSHA(context.Context, forge.CredentialScope, forge.RepoRef, string) (string, bool, error) {
	m.calls++
	return fmt.Sprintf("%040x", m.calls), true, nil
}

func exampleRequest() repodoc.Request {
	return repodoc.Request{Repo: forge.RepoRef{Owner: "orchard", Name: "archive", Host: "forge.example"}, BaseRef: exampleCommit, Declaration: repodoc.Declaration{Path: exampleIndex}}
}

func loadFiles(t *testing.T, files map[string][]byte) Archive {
	t.Helper()
	return Load(t.Context(), repodoc.Resolver{Fetcher: &recordingFetcher{files: files}, MaxBytes: 1}, exampleRequest())
}

func loadExample(t *testing.T) Archive { t.Helper(); return loadFiles(t, readExample(t)) }

func recordAt(t *testing.T, a Archive, id string) *Record {
	t.Helper()
	r := a.Records[id]
	if r == nil {
		t.Fatalf("missing %s at index state %s %s", id, a.Index.State, a.Index.Detail)
	}
	return r
}

func replaceFile(t *testing.T, files map[string][]byte, name, from, to string) {
	t.Helper()
	if !bytes.Contains(files[name], []byte(from)) {
		t.Fatalf("%s lacks %q", name, from)
	}
	files[name] = bytes.Replace(files[name], []byte(from), []byte(to), 1)
}

// Assert the physical fetch sequence, including misses and cancelled prefixes.
func checkReads(t *testing.T, f *recordingFetcher, req repodoc.Request, paths []string) {
	t.Helper()
	if len(f.reads) != len(paths) || len(f.scopes) != len(paths) {
		t.Fatalf("reads %v scopes %v want %v", f.reads, f.scopes, paths)
	}
	for i, name := range paths {
		if f.reads[i] != (fileRead{name, exampleCommit, req.Repo}) || f.scopes[i] != req.Scope {
			t.Fatalf("read %d got %+v scope %v want %s at %s in %+v scope %v", i, f.reads[i], f.scopes[i], name, exampleCommit, req.Repo, req.Scope)
		}
	}
}

func TestArchiveReads(t *testing.T) {
	paths := []string{exampleIndex, "policy/log/001-store.md", "policy/log/clauses/001.json", "policy/log/002-legacy.md", "policy/log/clauses/002.json", packPath, packSidecar, "policy/log/004-tools.md", "policy/log/clauses/004.json"}
	for _, tc := range []struct {
		name, from, to string
		match, cite    bool
	}{
		{"unaltered", "", "", true, true},
		{"scope", `"scope": ["src/**"]`, `"scope": ["other/**"]`, false, true},
		{"literal", "Pack records", "Sort records", true, false},
	} {
		t.Run("inventory/"+tc.name, func(t *testing.T) {
			files := readExample(t)
			if tc.from != "" {
				replaceFile(t, files, packSidecar, tc.from, tc.to)
			}
			r := recordAt(t, loadFiles(t, files), "ADR-003")
			if r.Status != "accepted" || r.RegionSHA256 != packHash || r.Declaration == nil || r.Selectors["ADR-003.pack"].Valid != tc.cite {
				t.Fatalf("sidecar changed source or lost selection: %s %v", r.Status, r.Findings)
			}
			m, err := r.Declaration.Match("src/db.go")
			if err != nil || m.InScope != tc.match || m.Excluded || slices.Equal(m.Clauses, []string{"ADR-003.pack"}) != tc.match || !tc.match && len(m.Clauses) != 0 {
				t.Fatalf("wrong inventory %+v: %v", m, err)
			}
		})
	}
	for stop, completed := range []int{0, 0, 0, 0, 1, 1} {
		for _, returnErr := range []bool{false, true} {
			t.Run(fmt.Sprintf("cancel after %d reads/error=%t", stop, returnErr), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if stop == 0 {
					cancel()
				}
				f := &recordingFetcher{files: readExample(t), returnCancellation: returnErr, afterRead: func(n int) {
					if n == stop {
						cancel()
					}
				}}
				a := Load(ctx, repodoc.Resolver{Fetcher: f}, exampleRequest())
				expected := []string{exampleIndex, "policy/log/001-store.md", "policy/log/clauses/001.json", "policy/log/002-legacy.md", "policy/log/clauses/002.json"}
				checkReads(t, f, exampleRequest(), paths[:stop])
				code := "archive_unreadable"
				if stop == 0 || stop == 1 && returnErr {
					code = "index_unreadable"
				}
				if len(f.reads) != stop || len(a.Order) != completed || len(a.Records) != completed || len(a.Findings) != 1 ||
					!maps.Equal(a.Findings[0].Incomplete, ReasonSet{{code, exampleIndex}: {}}) || !strings.Contains(a.Findings[0].Detail, context.Canceled.Error()) {
					t.Fatalf("after cancellation: reads=%d order=%v records=%d causes=%v", len(f.reads), a.Order, len(a.Records), a.Findings)
				}
				for i, read := range f.reads {
					if read.path != expected[i] {
						t.Fatalf("prefix %v", f.reads)
					}
				}
				if completed == 1 && (a.Order[0] != "ADR-001" || recordAt(t, a, "ADR-001").Selectors["ADR-001.format"].Citation == nil) {
					t.Fatalf("incomplete prior record: %v", a.Order)
				}
			})
		}
	}
	t.Run("empty inventory", func(t *testing.T) {
		files := readExample(t)
		files[packSidecar] = []byte(`{"schema_version":"adr-clauses-v1","adr_id":"ADR-003","scope":["src/**"],"clauses":[],"relationships":[],"exclusions":[],"deviations":[]}`)
		r := recordAt(t, loadFiles(t, files), "ADR-003")
		if !r.Valid || r.Sidecar.State != Available || r.Declaration == nil || len(r.Selectors) != 0 || len(r.Findings) != 0 || r.Status != "accepted" {
			t.Fatalf("lost explicit empty inventory %s %v", r.Sidecar.State, r.Findings)
		}
	})
	// Pack's source and declaration refer to a single physical file.
	// A second lookup would see different bytes or recover from the error.
	for _, tc := range []struct {
		name  string
		paths []string
	}{
		{"forward", []string{exampleIndex, paths[1], paths[2], paths[3], paths[4], packSidecar, paths[7], paths[8]}},
		{"reverse", []string{exampleIndex, paths[7], paths[8], packSidecar, paths[3], paths[4], paths[1], paths[2]}},
	} {
		for _, failure := range []bool{false, true} {
			t.Run(fmt.Sprintf("overlap/%s/failure=%t", tc.name, failure), func(t *testing.T) {
				files := readExample(t)
				replaceFile(t, files, exampleIndex, packPath, packSidecar)
				if tc.name == "reverse" {
					reverseIndex(t, files)
				}
				f := &recordingFetcher{files: maps.Clone(files), changeAfterRead: packSidecar}
				if failure {
					f.fail = packSidecar
					f.afterRead = func(n int) {
						if n > 1 && f.reads[n-2].path == packSidecar {
							f.fail = ""
						}
					}
				}
				req := exampleRequest()
				req.Scope = forge.FromRef("orchard:read")
				a := Load(t.Context(), repodoc.Resolver{Fetcher: f}, req)
				checkReads(t, f, req, tc.paths)
				r := recordAt(t, a, "ADR-003")
				if r.Source.Path != packSidecar || r.Sidecar.Path != packSidecar {
					t.Fatalf("overlap paths %q and %q", r.Source.Path, r.Sidecar.Path)
				}
				if failure {
					if r.Source.State != Unreadable || r.Sidecar.State != Unreadable || r.Declaration != nil ||
						!strings.Contains(r.Source.Detail, "offline read failure") || r.Sidecar.Detail != r.Source.Detail ||
						!hasFinding(r, "source", "source_unreadable") || !hasFinding(r, "declaration", "declaration_unreadable") {
						t.Fatalf("lost cached failure: %v", r.Findings)
					}
					return
				}
				want := files[packSidecar]
				if r.Source.State != Malformed || r.Sidecar.State != Available || r.Declaration == nil ||
					!bytes.Equal(r.Source.Raw, want) || !bytes.Equal(r.Sidecar.Raw, want) || !bytes.Equal(r.Declaration.Raw, want) {
					t.Fatalf("lost first answer: source %s declaration %s", r.Source.State, r.Sidecar.State)
				}
			})
		}
	}
	t.Run("all digits", func(t *testing.T) {
		files := make(map[string][]byte)
		for name, b := range readExample(t) {
			files[strings.ReplaceAll(name, "001", "0001")] = bytes.ReplaceAll(b, []byte("001"), []byte("0001"))
		}
		f := &recordingFetcher{files: files, head: readExample(t)}
		req := exampleRequest()
		r := recordAt(t, Load(t.Context(), repodoc.Resolver{Fetcher: f}, req), "ADR-0001")
		const path = "policy/log/clauses/0001.json"
		checkReads(t, f, req, append([]string{exampleIndex, "policy/log/0001-store.md", path}, paths[3:]...))
		if len(f.reads) != 9 || !slices.Contains(f.reads, fileRead{path, exampleCommit, req.Repo}) || !r.Valid || r.Sidecar.Path != path || r.Declaration == nil || !bytes.Equal(r.Declaration.Raw, files[path]) {
			t.Fatalf("preserve all ADR digits per docs/spec/adr-clauses-v1.md: reads %v findings %v", f.reads, r.Findings)
		}
	})
	// The resolver cannot distinguish an inaccessible file from absence.
	// Preserve the observation and the independent source evidence. Only a
	// later comparison to approval history can establish staleness.
	for _, tc := range []struct{ name, label, decision, status string }{
		{"intact", "accepted", "Accepted.", "accepted"},
		{"contradiction", "rejected", "Accepted.", "unknown"},
		{"unresolved", "proposed", "Pending.", "unknown"},
		{"changed to rejected", "rejected", "Rejected.", "rejected"},
		{"changed to proposed", "proposed", "Proposed.", "proposed"},
	} {
		for _, mode := range []string{"404", "nil", "zero bytes"} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				f := &recordingFetcher{files: readExample(t)}
				setPackStatus(t, f.files, tc.label)
				replaceFile(t, f.files, packPath, "Accepted.", tc.decision)
				state := Absent
				switch mode {
				case "404":
					delete(f.files, packSidecar)
				case "nil":
					f.noContent = packSidecar
				case "zero bytes":
					f.files[packSidecar] = []byte{}
					state = Empty
				}
				req := exampleRequest()
				a := Load(t.Context(), repodoc.Resolver{Fetcher: f}, req)
				r := recordAt(t, a, "ADR-003")
				checkReads(t, f, req, paths)
				if r.Valid != (state == Absent) || len(r.Selectors) != 0 || len(f.reads) != 9 || !slices.Contains(f.reads, fileRead{packSidecar, exampleCommit, req.Repo}) || r.Sidecar.State != state || r.Declaration != nil ||
					!slices.ContainsFunc(r.Findings, func(f Finding) bool {
						return f.Field == "declaration" && f.RecordID == "ADR-003" && maps.Equal(f.Incomplete, ReasonSet{{"declaration_" + string(state), packSidecar}: {}})
					}) || (mode == "nil") != strings.Contains(r.Sidecar.Detail, "forge returned no content") {
					t.Fatalf("lost %s observation valid=%v selectors=%v findings=%v reads=%v", mode, r.Valid, r.Selectors, r.Findings, f.reads)
				}
				if string(r.Status) != tc.status || r.RegionSHA256 == "" || (r.RegionSHA256 == packHash) != (tc.decision == "Accepted.") ||
					hasFinding(r, "status", "status_uncertain") != (tc.status == "unknown") || hasFinding(r, "status", "decision_conflict") != (tc.name == "contradiction") ||
					r.Metadata != Strict || len(r.Entries) != 1 || r.Entries[0].Raw != packLine || !a.Records["ADR-001"].Selectors["ADR-001.format"].Valid {
					t.Fatalf("source lost with %s: status %s H %s %v", mode, r.Status, r.RegionSHA256, r.Findings)
				}
			})
		}
	}
	t.Run("all files pinned", func(t *testing.T) {
		files := make(map[string][]byte)
		for name, b := range readExample(t) {
			files[strings.ReplaceAll(name, "004", "1001")] = bytes.ReplaceAll(b, []byte("004"), []byte("1001"))
		}
		f := &recordingFetcher{files: files, head: readExample(t)}
		req := exampleRequest()
		req.Repo.ID = "1234"
		req.Scope = forge.FromRef("orchard:read")
		req.BaseRef = strings.ToUpper(exampleCommit)
		m := &movingHead{}
		a := Load(t.Context(), repodoc.Resolver{Fetcher: f, Commits: m, MaxBytes: 1}, req)
		checkReads(t, f, req, append(slices.Clone(paths[:7]), "policy/log/1001-tools.md", "policy/log/clauses/1001.json"))
		if m.calls != 0 || len(f.scopes) != len(files) || slices.ContainsFunc(f.scopes, func(scope forge.CredentialScope) bool { return scope != req.Scope }) {
			t.Fatalf("branch calls=%d scopes=%v reads=%v", m.calls, f.scopes, f.reads)
		}

		for i, read := range f.reads {
			if read.repo != req.Repo || read.ref != exampleCommit {
				t.Fatalf("physical read %d path=%s ref=%s repo=%#v", i, read.path, read.ref, read.repo)
			}
		}
		if a.repo != req.Repo {
			t.Fatalf("lost fetch repository %+v, want %+v", a.repo, req.Repo)
		}
		if a.Revision != exampleCommit || a.Index.State != Available || !slices.Equal(a.Order, []string{"ADR-001", "ADR-002", "ADR-003", "ADR-1001"}) {
			t.Fatalf("wrong pinned archive %s %s %v", a.Revision, a.Index.State, a.Order)
		}
		if len(f.reads) != len(files) {
			t.Fatalf("reads %v want %d", f.reads, len(files))
		}
		if c := recordAt(t, a, "ADR-003").Selectors["ADR-003.pack"].Citation; c == nil || c.Revision != exampleCommit {
			t.Fatalf("unpinned citation %+v", c)
		}
		for path := range files {
			if !slices.Contains(f.reads, fileRead{path, exampleCommit, req.Repo}) {
				t.Errorf("missing pinned read %s in %v", path, f.reads)
			}
		}
		for _, r := range a.Records {
			if !r.Valid || r.Status != decisionrecord.StatusAccepted || r.Source.State != Available || r.Sidecar.State != Available || r.Declaration == nil || !bytes.Equal(r.Declaration.Raw, files[r.Sidecar.Path]) || !bytes.Equal(r.Source.Raw, files[r.Index.Path]) {
				t.Errorf("bad record %s %v", r.Index.ID, r.Findings)
			}
		}
	})
	for _, name := range []string{exampleIndex, packPath, packSidecar} {
		t.Run(name+"/nil", func(t *testing.T) {
			f := &recordingFetcher{files: readExample(t), noContent: name}
			a := Load(t.Context(), repodoc.Resolver{Fetcher: f}, exampleRequest())
			got, reads := a.Index, 1
			if name != exampleIndex {
				r := recordAt(t, a, "ADR-003")
				got, reads = r.Source, 9
				if name == packSidecar {
					got = r.Sidecar
				}
			}
			checkReads(t, f, exampleRequest(), paths[:reads])
			if len(f.reads) != reads || got.State != Absent || got.Path != name || got.Raw != nil || !strings.Contains(got.Detail, "forge returned no content") {
				t.Fatalf("lost nil observation %s %s %q reads=%d", got.Path, got.State, got.Detail, len(f.reads))
			}
		})
		for _, state := range []FileState{Absent, Unreadable, Empty, Malformed} {
			t.Run(name+"/"+string(state), func(t *testing.T) {
				f := &recordingFetcher{files: readExample(t)}
				switch state {
				case Absent:
					delete(f.files, name)
				case Unreadable:
					f.fail = name
				case Empty:
					f.files[name] = []byte{}
				case Malformed:
					f.files[name] = []byte("!")
				}
				a := Load(t.Context(), repodoc.Resolver{Fetcher: f}, exampleRequest())
				got := a.Index
				if name == exampleIndex {
					checkReads(t, f, exampleRequest(), paths[:1])
					if len(a.Records) != 0 || len(f.reads) != 1 || len(a.Findings) != 1 || !strings.HasPrefix(a.Findings[0].Detail, name+": ") || !maps.Equal(a.Findings[0].Incomplete, ReasonSet{{"index_" + string(state), name}: {}}) {
						t.Fatalf("index failure %v reads %v", a.Findings, f.reads)
					}
				} else {
					r := recordAt(t, a, "ADR-003")
					checkReads(t, f, exampleRequest(), paths)
					if len(f.reads) != 9 || !recordAt(t, a, "ADR-004").Valid {
						t.Fatalf("lost independent reads %v", f.reads)
					}
					if name != packPath || state != Malformed {
						field := "source"
						if name == packSidecar {
							field = "declaration"
						}
						want := Reason{field + "_" + string(state), name}
						if !slices.ContainsFunc(r.Findings, func(f Finding) bool {
							return f.RecordID == "ADR-003" && f.Field == field && maps.Equal(f.Incomplete, ReasonSet{want: {}}) && strings.HasPrefix(f.Detail, name+": ")
						}) {
							t.Fatalf("lost path-specific reason %v in %v", want, r.Findings)
						}
					}
					if name == packPath {
						got = r.Source
						if state == Malformed && !hasFinding(r, "front", "invalid_source") {
							t.Fatalf("lost source reason %v", r.Findings)
						}
						if r.Valid || r.Declaration == nil || r.Status != "unknown" || r.Metadata != Unavailable {
							t.Fatalf("source gap lost %s %s %v", r.Status, r.Metadata, r.Findings)
						}
					} else {
						got = r.Sidecar
						if r.Declaration != nil || r.Source.State != Available || r.Status != "accepted" || r.Metadata != Strict || r.Valid != (state == Absent) {
							t.Fatalf("sidecar affected source %s %s %v", r.Status, r.Metadata, r.Findings)
						}
					}
				}
				if state != Unreadable && !bytes.Equal(got.Raw, f.files[name]) {
					t.Fatalf("lost raw bytes for %s %s", name, state)
				}
				if got.Path != name || got.State != state || got.Detail == "" {
					t.Fatalf("got %s %s %q want %s", got.Path, got.State, got.Detail, state)
				}
			})
		}
	}
	for _, tc := range []struct{ name, old, new string }{
		{"missing records", "", `{"schema_version":"adr-index-v1"}`},
		{"null records", "", `{"schema_version":"adr-index-v1","records":null}`},
		{"no records", "", `{"schema_version":"adr-index-v1","records":[]}`},
		{"duplicate", `"id": "ADR-001"`, `"id": "ADR-001", "id": "ADR-001"`},
		{"escaped", `"id": "ADR-001"`, `"i\u0064": "ADR-001", "id": "ADR-001"`},
		{"unknown member", `"title": "Store"`, `"title": "Store", "active": true`},
		{"alias", `"id": "ADR-001"`, `"ID": "ADR-001", "id": "ADR-001"`},
		{"wrong version", "adr-index-v1", "adr-index-v2"},
		{"bad status", `"status": "accepted"`, `"status": "stale"`},
		{"missing id", `"id": "ADR-001", `, ""},
		{"duplicate path", "policy/log/004-tools.md", packPath},
		{"duplicate id", "ADR-004", "ADR-003"},
		{"self link", `"amends": ["ADR-001"]`, `"amends": ["ADR-003"]`},
		{"both kinds", `"amends": ["ADR-001"]`, `"amends": ["ADR-002"]`},
		{"bad path", "policy/log/001-store.md", "../bad"},
		{"dangling link", `"amends": ["ADR-001"]`, `"amends": ["ADR-999"]`},
		{"missing list", `"supersedes": [],`, ""},
		{"missing reverse", `"superseded_by": [],`, ""},
		{"missing discovery", `, "applies_to": ["src/**"]`, ""},
		{"null list", `"supersedes": []`, `"supersedes": null`},
		{"optional null", `"amended_by": ["ADR-003"]`, `"amended_by": null`},
		{"null reverse", `"superseded_by": []`, `"superseded_by": null`},
		{"null discovery", `"applies_to": ["src/**"]`, `"applies_to": null`},
		{"null amends", `"amends": ["ADR-001"]`, `"amends": null`},
		{"missing title", `"title": "Store", `, ""},
		{"recased", `"records"`, `"Records"`},
		{"alias punctuation", `"superseded_by": []`, `"supersededby": []`},
		{"malformed id", `"id": "ADR-001"`, `"id": "ADR-01"`},
		{"bad link", `"amends": ["ADR-001"]`, `"amends": ["ADR-1"]`},
		{"both reverse", `"superseded_by": [], "amended_by": ["ADR-003"]`, `"superseded_by": ["ADR-003"], "amended_by": ["ADR-003"]`},
		{"bad glob", `"applies_to": ["src/**"]`, `"applies_to": ["["]`},
		{"blank title", `"title": "Store"`, `"title": " "`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := readExample(t)
			if tc.old == "" {
				files[exampleIndex] = []byte(tc.new)
			} else {
				replaceFile(t, files, exampleIndex, tc.old, tc.new)
			}
			f := &recordingFetcher{files: files}
			a := Load(t.Context(), repodoc.Resolver{Fetcher: f}, exampleRequest())
			switch tc.name {
			case "duplicate", "escaped":
				if !strings.Contains(a.Index.Detail, `duplicate object member name "id"`) {
					t.Fatalf("wrong duplicate refusal %q", a.Index.Detail)
				}
			case "unknown member", "alias", "alias punctuation", "recased":
				if !strings.Contains(a.Index.Detail, "unknown object member name") {
					t.Fatalf("wrong key refusal %q", a.Index.Detail)
				}
			}
			if (strings.HasPrefix(tc.name, "null ") && tc.name != "null records" || tc.name == "optional null") && !strings.Contains(a.Index.Detail, "null index list") {
				t.Fatalf("missing null-list refusal %q", a.Index.Detail)
			}
			if (tc.name == "missing records" || tc.name == "null records" || tc.name == "no records") && a.Index.Detail != "index requires nonempty records" {
				t.Fatalf("lost nonempty records refusal %q", a.Index.Detail)
			}
			if !bytes.Equal(a.Index.Raw, files[exampleIndex]) || a.Index.Detail == "" || a.Index.State != Malformed || len(a.Order) != 0 || len(f.reads) != 1 || len(a.Findings) != 1 || !maps.Equal(a.Findings[0].Incomplete, ReasonSet{{"index_malformed", exampleIndex}: {}}) {
				t.Fatalf("index %s detail %q records %v reads %d", a.Index.State, a.Index.Detail, a.Order, len(f.reads))
			}
		})
	}
	t.Run("retained bytes", func(t *testing.T) {
		files := readExample(t)
		a := loadFiles(t, files)
		for _, b := range files {
			clear(b)
		}
		r := recordAt(t, a, "ADR-003")
		want := readExample(t)
		if !bytes.Equal(a.Index.Raw, want[exampleIndex]) || !bytes.Equal(r.Source.Raw, want[packPath]) || !bytes.Equal(r.Sidecar.Raw, want[packSidecar]) || !bytes.Equal(r.Sidecar.Raw, r.Declaration.Raw) {
			t.Fatal("retained mutable fetch buffer")
		}
	})
	// No selector can invalidate this record on the reader's behalf.
	t.Run("both absent", func(t *testing.T) {
		files := readExample(t)
		delete(files, packPath)
		delete(files, packSidecar)
		r := recordAt(t, loadFiles(t, files), "ADR-003")
		if r.Valid || r.Status != "unknown" || !hasFinding(r, "source", "source_absent") || !hasFinding(r, "declaration", "declaration_absent") {
			t.Fatalf("missing pair valid=%v status=%s findings=%v", r.Valid, r.Status, r.Findings)
		}
	})
	for _, bad := range []string{"../bad", "main", ""} {
		t.Run("refuse "+bad, func(t *testing.T) {
			req := exampleRequest()
			f := &recordingFetcher{files: readExample(t), head: readExample(t)}
			delete(f.head, packSidecar)
			want := repodoc.ErrUnpinnedBaseRef
			if bad == "../bad" {
				req.Declaration.Path = bad
				want = repodoc.ErrInvalidPath
			} else {
				req.BaseRef = bad
			}
			m := &movingHead{}
			a := Load(t.Context(), repodoc.Resolver{Fetcher: f, Commits: m}, req)
			detail := map[string]string{"": "base ref is empty", "main": "not a 40-hex commit SHA", "../bad": `path contains a ".." segment`}[bad]
			if !strings.Contains(a.Index.Detail, detail) || m.calls != 0 || a.Index.State != Unreadable || !strings.Contains(a.Index.Detail, want.Error()) || len(f.reads) != 0 {
				t.Fatalf("refusal %s %s branch calls=%d reads=%v", a.Index.State, a.Index.Detail, m.calls, f.reads)
			}
		})
	}
}

// Locate a control in the original bytes independently of the reader.
// Adding a reverse link to front matter can shift every body line.
func legacyLine(t *testing.T, raw []byte, anchor string) int {
	t.Helper()
	before, _, ok := bytes.Cut(raw, []byte(anchor))
	if !ok {
		t.Fatalf("missing legacy anchor %q", anchor)
	}
	return 1 + bytes.Count(before, []byte("\n"))
}

// Load must read the entire shipped archive even when a new Decision uses
// unfamiliar prose. Only named controls pin dispositions and lines.
// An absent declaration supplies no authority or coverage.
func TestLegacyArchive(t *testing.T) {
	const index = "docs/adr/index.json"
	files := map[string][]byte{index: readRepoFile(t, index)}
	idx, err := decisionrecord.ParseIndex(files[index])
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range idx.Records {
		files[item.Path] = readRepoFile(t, item.Path)
	}
	req := exampleRequest()
	req.Declaration.Path = index
	f := &recordingFetcher{files: files}
	a := Load(t.Context(), repodoc.Resolver{Fetcher: f}, req)
	if len(a.Order) != len(idx.Records) || len(f.reads) != 1+2*len(idx.Records) {
		t.Fatalf("lost legacy reads %d records %d reads %v", len(a.Order), len(f.reads), a.Findings)
	}
	if !bytes.Equal(a.Index.Raw, readRepoFile(t, index)) || f.reads[0] != (fileRead{index, exampleCommit, req.Repo}) {
		t.Fatal("changed shipped index or revision")
	}
	var accepted int
	var uncertain []string
	for i, item := range idx.Records {
		id := item.ID
		r := recordAt(t, a, id)
		side := "docs/adr/clauses/" + strings.TrimPrefix(id, "ADR-") + ".json"
		if _, err := os.Lstat(filepath.Join(pkgSrcDir, "../../..", side)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected no shipped sidecar at %s, lstat error %v", side, err)
		}
		if f.reads[2*i+1].path != item.Path || f.reads[2*i+2].path != side || a.Order[i] != id || !slices.Contains(f.reads, fileRead{item.Path, exampleCommit, req.Repo}) || !slices.Contains(f.reads, fileRead{side, exampleCommit, req.Repo}) {
			t.Errorf("missing pinned legacy read for %s", id)
		}
		if item.Status == "accepted" {
			accepted++
		}
		if item.Status == "accepted" && (r.Status == "unknown" || hasFinding(r, "status", "decision_conflict")) {
			uncertain = append(uncertain, id)
			t.Logf("accepted %s decision=%s status=%s uncertain=%t conflict=%t", id, r.Decision, r.Status, hasFinding(r, "status", "status_uncertain"), hasFinding(r, "status", "decision_conflict"))
		}
		if r.Source.Path != item.Path || r.Source.State != Available || r.RegionSHA256 == "" || !bytes.Equal(readRepoFile(t, item.Path), r.Source.Raw) {
			t.Errorf("legacy %s %s %v", id, r.Source.State, r.Findings)
		}
		if r.Sidecar.Path != side || r.Sidecar.State != Absent || r.Declaration != nil || len(r.Selectors) != 0 || !hasFinding(r, "declaration", "declaration_absent") ||
			!slices.ContainsFunc(r.Findings, func(f Finding) bool {
				return f.Field == "declaration" && f.RecordID == id && maps.Equal(f.Incomplete, ReasonSet{{"declaration_absent", side}: {}})
			}) {
			t.Errorf("legacy %s gained a declaration or lost its gap: %v", id, r.Findings)
		}
	}
	t.Logf("%d records, %d reads, %d accepted labels, uncertain among accepted %v", len(idx.Records), len(f.reads), accepted, uncertain)
	for _, id := range []string{"ADR-023", "ADR-024", "ADR-025", "ADR-028", "ADR-033", "ADR-038", "ADR-056", "ADR-063", "ADR-064", "ADR-065", "ADR-066", "ADR-088", "ADR-090", "ADR-091", "ADR-092", "ADR-093", "ADR-134", "ADR-138", "ADR-142"} {
		t.Run(id, func(t *testing.T) {
			r := recordAt(t, a, id)
			if r.Decision != "accepted" || r.Status != "accepted" || hasFinding(r, "status", "decision_conflict") || hasFinding(r, "status", "status_uncertain") {
				t.Fatalf("nested alternative changed %s status to %s: %v", id, r.Status, r.Findings)
			}
		})
	}
	for _, tc := range []struct {
		id, anchor string
	}{
		{"015", "Introduce a `Channel` interface"}, {"027", "The implement-review agent reports"},
		{"029", "Gate-subprocess credential isolation"}, {"039", "Deferred. Charter N4"},
		{"043", "Final decision (operator"}, {"070", "Gating on a forecast was rejected"},
		{"077", "DECISION: budget = "}, {"094", "Adopt Option C, resource-keyed"},
		{"103", "Adopt **Option D**, as a new ADR"}, {"125", "Adopt option C, as stated"},
		{"135", "The decision covers the declaration"}, {"157", "Accepted 2026-11-30"},
	} {
		t.Run("hold "+tc.id, func(t *testing.T) {
			r := recordAt(t, a, "ADR-"+tc.id)
			line := legacyLine(t, r.Source.Raw, tc.anchor)
			if r.Status != "unknown" || r.Decision != "unknown" || !hasFinding(r, "status", "status_uncertain") || hasFinding(r, "status", "decision_conflict") != (tc.id == "039") ||
				!slices.ContainsFunc(r.Observations, func(v Observation) bool { return v.Span.Start == line && v.Disposition == "unknown" }) ||
				!slices.ContainsFunc(r.Observations, func(v Observation) bool { return v.Disposition == "accepted" }) {
				t.Fatalf("lost independent hold or affirmative %+v %v", r.Observations, r.Findings)
			}
		})
	}
	for _, id := range []string{"001", "061"} {
		r := recordAt(t, a, "ADR-"+id)
		if r.Status != "superseded" || id == "001" && r.Decision != "accepted" || id == "061" && (r.Decision != "superseded" || len(r.Observations) != 1 || r.Observations[0].Target != "ADR-057") {
			t.Errorf("succession %s %+v %v", id, r.Observations, r.Findings)
		}
	}
	for _, tc := range []struct {
		id     string
		state  MetadataState
		amends []string
	}{
		{"ADR-002", Legacy, nil}, {"ADR-110", Legacy, nil}, {"ADR-112", Legacy, nil},
		{"ADR-113", Strict, []string{"ADR-055"}},
		{"ADR-122", Strict, []string{"ADR-101", "ADR-085", "ADR-118"}},
		{"ADR-123", Noncanonical, []string{"ADR-020", "ADR-113"}},
		{"ADR-124", Noncanonical, []string{"ADR-098"}},
		{"ADR-135", Noncanonical, []string{"ADR-065"}},
		{"ADR-142", Noncanonical, []string{"ADR-090"}},
		{"ADR-168", Strict, []string{"ADR-155"}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			r := recordAt(t, a, tc.id)
			if r.Metadata != tc.state || tc.state == Legacy && len(r.Entries) != 0 {
				t.Fatalf("metadata %s want %s", r.Metadata, tc.state)
			}
			if tc.state == Legacy {
				return
			}
			line := legacyLine(t, r.Source.Raw, `**Record metadata.** amends: ["`+tc.amends[0]+`"`)
			if len(r.Entries) != 1 || r.Entries[0].Span != (Span{line, line}) || !slices.Equal(r.Entries[0].Fields["amends"].Values, tc.amends) {
				t.Fatalf("body leads %+v", r.Entries)
			}
			if tc.id == "ADR-122" {
				for _, field := range []string{"front.amends", "index.amends"} {
					if !slices.ContainsFunc(r.Findings, func(f Finding) bool {
						return f.Field == field && strings.Contains(f.Detail, "order drift") && len(f.Conflict) == 0
					}) {
						t.Errorf("lost order drift %s %v", field, r.Findings)
					}
				}
			}
			if tc.id == "ADR-135" && !slices.Equal(r.Entries[0].Fields["applies_to"].Values, []string{"backend/internal/roadmap/**", "backend/internal/workmgmt/**", "backend/internal/server/*roadmap*", "docs/spec/*roadmap*"}) {
				t.Error("lost discovery globs")
			}
			if tc.id == "ADR-168" && (r.Status != "accepted" || r.RegionSHA256 != "81c393e28c6a6e90feb4e6e6e342107d5cf986e4c873122e5eafabecfc2faa1b") {
				t.Fatalf("status %s H %s", r.Status, r.RegionSHA256)
			}
		})
	}
}
