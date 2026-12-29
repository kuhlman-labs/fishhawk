package adrclause

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
)

const (
	toolsIssue = "https://forge.example/orchard/archive/issues/104"
	batchIssue = "https://forge.example/orchard/archive/issues/500"
)

func instant(n int) time.Time { return time.Date(2026, 12, 14, 0, n, 0, 0, time.UTC) }

type exampleProvider struct {
	evidenceSnapshot
	err            error
	changeOnRepeat bool
	requests       int
	requested      Repository
	when           time.Time
}

func (p *exampleProvider) snapshot(_ context.Context, r Repository, at time.Time) (evidenceSnapshot, seatAdapter, error) {
	p.requests++
	p.requested, p.when = r, at
	if p.changeOnRepeat && p.requests > 1 {
		return evidenceSnapshot{}, nil, errors.New("different snapshot on second lookup")
	}
	pairs := make([]seatResolution, len(p.Acts))
	for i, a := range p.Acts {
		a = a.observation()
		pairs[i] = seatResolution{owner: a.Owner, seat: a.Seat}
	}
	return p.evidenceSnapshot, func(slot actHandle, _ Repository, _ time.Time) seatResolution {
		return pairs[slot]
	}, p.err
}

// Fixed independently of the candidate files. Each test may change its own
// copy, including the issue inventory and the history for any individual act.
func approvedExample(t *testing.T) *exampleProvider {
	t.Helper()
	repo := exampleRepository()
	p := &exampleProvider{evidenceSnapshot: evidenceSnapshot{
		Repo: repo, At: instant(60), Authenticated: true, Independent: true,
		Designation: designation{repo, true, batchIssue},
		Issues:      map[string]issueEvidence{batchIssue: {repo, true}},
		Catalog:     Catalog{batchDigest: batchBytes, singletonDigest: singletonBytes},
	}}
	for _, s := range exampleStatements() {
		p.Issues[s.Issue] = issueEvidence{repo, true}
		d := putStatement(p.Catalog, s)
		p.Acts = append(p.Acts, exampleAct("approve", s.Issue, d, "", 1))
	}
	return p
}

func exampleAct(action, issue, digest, next string, minute int) act {
	user := forgeUser{"github", "forge.example", 71, true}
	c := comment{Issue: issue, ID: fmt.Sprintf("%d-%s-%s-%s", minute, action, digest, next), Body: "Captain decision " + action + " " + digest + " " + next, Author: user, At: instant(minute)}
	owner := interval{exampleRepository(), "orchard", instant(0), instant(61), true}
	return act{Current: c, Attested: c, Action: action, Digest: digest, Replacement: next, Explicit: true, TimeProven: true, Applicable: true,
		Owner: owner, Seat: captainSeat{owner, "github:captain", user, true}}
}

func checkProof(t *testing.T, got Authority, manual bool, live map[string]UseClass, gaps ...Reason) {
	t.Helper()
	incomplete := ReasonSet{}
	for _, g := range gaps {
		incomplete[g] = struct{}{}
	}
	conflicts := ReasonSet{}
	if len(live) > 1 {
		for d := range live {
			conflicts[Reason{"competing_approval", d}] = struct{}{}
		}
	}
	if got.Manual != manual || !maps.Equal(got.Live, live) || !maps.Equal(got.Conflict, conflicts) || !maps.Equal(got.Incomplete, incomplete) {
		t.Errorf("manual=%t live=%v conflict=%v incomplete=%v, want %t %v %v %v", got.Manual, got.Live, got.Conflict, got.Incomplete, manual, live, conflicts, incomplete)
	}
}

func toolsProof(t *testing.T, a Archive, p EvidenceProvider) Authority {
	t.Helper()
	return VerifyAuthority(t.Context(), exampleRepository(), instant(60), p, a)["ADR-004"]
}

func missingExact() Reason            { return Reason{"missing_exact", "ADR-004"} }
func exactTools() map[string]UseClass { return map[string]UseClass{toolsDigest: Exact} }

func TestExampleProviderActHandles(t *testing.T) {
	archive := loadExample(t)
	for _, name := range []string{"simultaneous", "repeated-id", "changed-time", "conflicting-version", "duplicate", "negative"} {
		for _, order := range []string{"forward", "reverse"} {
			t.Run(name+"/"+order, func(t *testing.T) {
				p := approvedExample(t)
				first := approval(toolsDigest, 1)
				second := first
				second.Owner.Workspace, second.Seat.Workspace = "other", "other"
				second.Seat.Subject = "github:other"
				second.Seat.Holder.ID++
				switch name {
				case "simultaneous":
					second.Current.ID += "-other"
				case "changed-time":
					second.Current.At = instant(2)
				case "conflicting-version":
					second.Current.Body += " edited"
				case "duplicate":
					second = first
				case "negative":
					second.Seat.Verified = false
					second.Owner.Until = time.Time{}
				}
				second.Attested = second.Current
				normalized := []act{first, second}
				zone := time.FixedZone("delivery", 3600)
				second.Current.At = second.Current.At.In(zone)
				second.Attested = second.Current
				second.Owner.From, second.Seat.Until = second.Owner.From.In(zone), second.Seat.Until.In(zone)
				p.Acts = []act{first, second}
				if order == "reverse" {
					slices.Reverse(p.Acts)
					slices.Reverse(normalized)
				}
				before := slices.Clone(p.Acts)
				got, s, gaps := verifySnapshot(t.Context(), p.Repo, p.At, p, archive, productionLimits())
				want := p.evidenceSnapshot
				want.Acts = normalized
				want.conflicting = map[string]bool{}
				if name == "conflicting-version" || name == "changed-time" {
					want.conflicting[first.Current.ID] = true
				}
				if p.requests != 1 || !slices.Equal(p.Acts, before) || len(gaps) != 0 || !reflect.DeepEqual(s, want) {
					t.Fatalf("occurrences crossed or delivery changed: calls=%d gaps=%v acts=%+v conflicts=%v", p.requests, gaps, s.Acts, s.conflicting)
				}
				switch name {
				case "conflicting-version", "changed-time":
					checkProof(t, got["ADR-004"], false, nil, Reason{"comment_mismatch", first.Current.ID}, missingExact())
				case "negative":
					if s.Acts[0].Seat.Verified == s.Acts[1].Seat.Verified {
						t.Error("missing negative observation")
					}
				default:
					checkProof(t, got["ADR-004"], true, exactTools())
				}
			})
		}
	}
}

func TestEvidenceSet(t *testing.T) {
	a := loadExample(t)
	t.Run("instant key", func(t *testing.T) {
		p := approvedExample(t)
		loc := time.FixedZone("provider", -5*3600)
		p.At = p.At.In(loc)
		event := approval(toolsDigest, 60)
		event.Current.At = event.Current.At.In(loc)
		event.Owner.From, event.Seat.From = event.Current.At, event.Current.At
		event.Owner.Until, event.Seat.Until = time.Time{}.In(loc), time.Time{}.In(loc)
		p.Acts = []act{event}
		got := VerifyAuthority(t.Context(), p.Repo, p.At, p, a)
		checkProof(t, got["ADR-004"], true, exactTools())
		if p.when != instant(60) || p.Acts[0] != event || p.At.Location() != loc {
			t.Errorf("snapshot key %v or original observation changed: %+v", p.when, p.Acts[0])
		}
	})
	t.Run("snapshot nanosecond", func(t *testing.T) {
		p := approvedExample(t)
		p.At = p.At.Add(time.Nanosecond)
		checkProof(t, toolsProof(t, a, p), false, nil, Reason{"wrong_snapshot", "ADR-004"}, missingExact())
	})
	t.Run("unbound missing preimage", func(t *testing.T) {
		p := approvedExample(t)
		delete(p.Catalog, toolsDigest)
		delete(p.Issues, toolsIssue)
		for range 2 {
			all := VerifyAuthority(t.Context(), p.Repo, p.At, p, a)
			for id, s := range exampleStatements() {
				gaps := []Reason{{"issue_binding", toolsIssue}, {"missing_preimage", toolsDigest}}
				if id == "ADR-004" {
					checkProof(t, all[id], false, nil, append(gaps, missingExact())...)
				} else {
					checkProof(t, all[id], false, map[string]UseClass{putStatement(Catalog{}, s): Exact}, gaps...)
				}
			}
			slices.Reverse(p.Acts)
		}
	})
	t.Run("pin comparison", func(t *testing.T) {
		resolved := resolvedUses{}
		record := a.Records["ADR-004"]
		for _, missing := range []bool{false, true} {
			p := approvedExample(t)
			digest, expected := toolsDigest, Exact
			if missing {
				digest, expected = singletonDigest, Unknown
				delete(p.Catalog, digest)
			}
			original := resolved.lookup(p.evidenceSnapshot, record, digest)
			if missing {
				p.Catalog[digest] = singletonBytes
			} else {
				delete(p.Catalog, digest)
			}
			again := resolved.lookup(p.evidenceSnapshot, record, digest)
			if len(original) != 1 || original[0].Class != expected || len(again) != 1 || again[0].Class != expected {
				t.Errorf("comparison changed for %s, first %v second %v want %s", digest, original, again, expected)
			}
		}
	})
	t.Run("one independent snapshot", func(t *testing.T) {
		p := approvedExample(t)
		p.changeOnRepeat = true
		all := VerifyAuthority(t.Context(), exampleRepository(), instant(60), p, a)
		if p.requests != 1 || p.requested != exampleRepository() || !p.when.Equal(instant(60)) || len(all) != 4 {
			t.Fatalf("snapshot request %d for %v at %v, records %d", p.requests, p.requested, p.when, len(all))
		}
		for id, s := range exampleStatements() {
			checkProof(t, all[id], true, map[string]UseClass{putStatement(Catalog{}, s): Exact})
		}
	})
	for _, field := range []string{"id", "host"} {
		t.Run("fetch "+field, func(t *testing.T) {
			other := a
			if field == "id" {
				other.repo.ID = "43"
			} else {
				other.repo.Host = "mirror.example"
			}
			checkProof(t, toolsProof(t, other, approvedExample(t)), false, nil, Reason{"wrong_repository", "ADR-004"}, missingExact())
		})
	}
	t.Run("dea3763a", testAbsentEvidence)
	t.Run("absent declaration", func(t *testing.T) {
		files := readExample(t)
		delete(files, "policy/log/clauses/004.json")
		checkProof(t, toolsProof(t, loadFiles(t, files), approvedExample(t)), false, nil, Reason{"unknown_declaration", toolsDigest}, missingExact())
	})
	t.Run("missing provider", func(t *testing.T) {
		checkProof(t, toolsProof(t, a, nil), false, nil, Reason{"missing_provider", "ADR-004"}, missingExact())
	})
	for _, bad := range []struct {
		name string
		repo Repository
		at   time.Time
		code string
	}{
		{"bad repo", Repository{}, instant(60), "invalid_repository"},
		{"bad instant", exampleRepository(), time.Time{}, "missing_snapshot"},
	} {
		t.Run(bad.name, func(t *testing.T) {
			p := approvedExample(t)
			got := VerifyAuthority(t.Context(), bad.repo, bad.at, p, a)["ADR-004"]
			checkProof(t, got, false, nil, Reason{bad.code, "ADR-004"}, missingExact())
			if p.requests != 0 {
				t.Errorf("invalid snapshot key fetched %d times", p.requests)
			}
		})
	}
	t.Run("empty key", func(t *testing.T) {
		p := approvedExample(t)
		got := VerifyAuthority(t.Context(), Repository{}, time.Time{}, p, a)["ADR-004"]
		checkProof(t, got, false, nil, Reason{"invalid_repository", "ADR-004"}, Reason{"missing_snapshot", "ADR-004"}, missingExact())
		if p.requests != 0 {
			t.Fatal("requested invalid key")
		}
	})
	for _, tc := range []struct {
		name, code string
		change     func(*exampleProvider)
	}{
		{"read failure", "snapshot_unavailable", func(p *exampleProvider) { p.err = errors.New("offline") }},
		{"authentication", "unauthenticated_snapshot", func(p *exampleProvider) { p.Authenticated = false }},
		{"forged local pair", "dependent_snapshot", func(p *exampleProvider) { p.Independent = false }},
		{"repository", "wrong_repository", func(p *exampleProvider) { p.Repo.RepoID = "43" }},
		{"provider", "wrong_repository", func(p *exampleProvider) { p.Repo.Provider = "gitlab" }},
		{"host", "wrong_repository", func(p *exampleProvider) { p.Repo.Host = "other.example" }},
		{"snapshot", "wrong_snapshot", func(p *exampleProvider) { p.At = instant(59) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := approvedExample(t)
			tc.change(p)
			checkProof(t, toolsProof(t, a, p), false, nil, Reason{tc.code, "ADR-004"}, missingExact())
		})
	}
	for _, batch := range []bool{false, true} {
		name, issue, d := "statement", toolsIssue, toolsDigest
		other := batchIssue
		if batch {
			name, issue, d, other = "manifest", batchIssue, singletonDigest, toolsIssue
		}
		for _, tc := range []struct {
			name   string
			change func(*exampleProvider)
			gap    Reason
			keep   bool
		}{
			{"verified", func(*exampleProvider) {}, Reason{}, true},
			{"other location withheld", func(p *exampleProvider) { delete(p.Issues, other) }, Reason{"issue_binding", other}, true},
			{"other location incomplete", func(p *exampleProvider) { p.Issues[other] = issueEvidence{p.Repo, false} }, Reason{"incomplete_location", other}, true},
			{"incomplete pages", func(p *exampleProvider) { p.Issues[issue] = issueEvidence{p.Repo, false} }, Reason{"incomplete_location", issue}, true},
			{"issue mapped to another repo", func(p *exampleProvider) {
				p.Issues[issue] = issueEvidence{Repository{"github", "forge.example", "43"}, true}
			}, Reason{"issue_binding", issue}, false},
			{"swapped", func(p *exampleProvider) { p.Acts[0] = exampleAct("approve", other, d, "", 1) }, Reason{}, false},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				p := approvedExample(t)
				p.Acts = []act{exampleAct("approve", issue, d, "", 1)}
				tc.change(p)
				var gaps []Reason
				var live map[string]UseClass
				if tc.gap.Code != "" {
					gaps = append(gaps, tc.gap)
				}
				if tc.keep {
					live = exactTools()
				} else {
					gaps = append(gaps, missingExact())
				}
				checkProof(t, toolsProof(t, a, p), len(gaps) == 0, live, gaps...)
			})
		}
	}
	for _, tc := range []struct {
		name        string
		designation designation
		ok          bool
	}{
		{"proven absence", designation{exampleRepository(), true, ""}, true},
		{"unknown", designation{}, false},
		{"candidate designation", designation{exampleRepository(), false, batchIssue}, false},
		{"another repository", designation{Repository{"github", "forge.example", "43"}, true, batchIssue}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := approvedExample(t)
			p.Designation = tc.designation
			delete(p.Issues, batchIssue)
			var gaps []Reason
			if !tc.ok {
				gaps = []Reason{{"unknown_designation", "ADR-004"}}
			}
			checkProof(t, toolsProof(t, a, p), tc.ok, exactTools(), gaps...)
		})
	}
	t.Run("ratified tuple", func(t *testing.T) {
		designated := Repository{"github", "github.com", "1225682426"}
		const location = "https://github.com/kuhlman-labs/fishhawk/issues/6347"
		for _, repo := range []Repository{designated, {"github", "github.com", "43"}, {"gitlab", "github.com", "1225682426"}, {"github", "mirror.example", "1225682426"}} {
			p := approvedExample(t)
			p.Repo = repo
			p.Designation = designation{designated, true, location}
			p.Issues[location] = issueEvidence{repo, true}
			r := *a.Records["ADR-004"]
			r.Issue = "https://" + repo.Host + "/kuhlman-labs/fishhawk/issues/104"
			p.Issues[r.Issue] = issueEvidence{repo, true}
			s := exampleStatements()["ADR-004"]
			s.Repository, s.Issue = repo, r.Issue
			member := putStatement(p.Catalog, s)
			event := exampleAct("approve", location, putManifest(p.Catalog, member), "", 1)
			event.Owner.Repo, event.Seat.Repo = repo, repo
			event.Seat.Holder = forgeUser{repo.Provider, repo.Host, 71, true}
			event.Seat.Subject = repo.Provider + ":captain"
			event.Current.Author = event.Seat.Holder
			event.Attested = event.Current
			p.Acts = []act{event}
			got := VerifyAuthority(t.Context(), repo, p.At, p, Archive{Records: map[string]*Record{"ADR-004": &r}})["ADR-004"]
			if repo == designated {
				for _, wrong := range []string{"", location + "0"} {
					p.Designation.Issue = wrong
					p.Issues[wrong] = issueEvidence{repo, true}
					p.Acts[0].Current.Issue, p.Acts[0].Attested.Issue = wrong, wrong
					if wrong == "" {
						p.Acts = nil
					}
					other := VerifyAuthority(t.Context(), repo, p.At, p, Archive{Records: map[string]*Record{"ADR-004": &r}})["ADR-004"]
					checkProof(t, other, false, nil, Reason{"unknown_designation", "ADR-004"}, missingExact())
					p.Acts = []act{event}
				}
				checkProof(t, got, true, map[string]UseClass{member: Exact})
			} else {
				checkProof(t, got, false, nil, Reason{"unknown_designation", "ADR-004"}, missingExact())
			}
		}
	})
	for _, issue := range []string{
		"https://other.example/orchard/archive/issues/500",
		"/orchard/archive/issues/500",
		"https://forge.example/orchard/archive/issues/0",
		"https://forge.example/orchard/archive?/issues/104",
		"https://forge.example/orchard/archive#/issues/104",
		"https://forge.example/orchard/%zz/issues/500",
		"https://forge.example/orchard/arch\u00a0ive/issues/500",
		"https://forge.example/orchard/arch\xffive/issues/500",
	} {
		t.Run("invalid designated URL "+issue, func(t *testing.T) {
			p := approvedExample(t)
			p.Designation.Issue = issue
			p.Issues[issue] = issueEvidence{p.Repo, true}
			checkProof(t, toolsProof(t, a, p), false, exactTools(), Reason{"issue_binding", issue})
		})
	}
	for _, mode := range []string{"product only", "source only", "copied receipt"} {
		t.Run(mode, func(t *testing.T) {
			p := approvedExample(t)
			a1 := approval(toolsDigest, 1)
			code := "invalid_action"
			switch mode {
			case "product only":
				a1.Action = "product"
			case "source only":
				a1.Action = "source"
			case "copied receipt":
				a1.Current.ID = "copy"
				code = "comment_mismatch"
			}
			p.Acts = []act{a1}
			checkProof(t, toolsProof(t, a, p), false, nil, Reason{code, a1.Current.ID}, missingExact())
		})
	}
	t.Run("no approval", func(t *testing.T) {
		p := approvedExample(t)
		p.Acts = nil
		checkProof(t, toolsProof(t, a, p), false, nil, missingExact())
	})
	t.Run("no designation excludes batch", func(t *testing.T) {
		p := approvedExample(t)
		p.Designation.Issue = ""
		p.Acts = []act{batchApproval(singletonDigest, 1)}
		checkProof(t, toolsProof(t, a, p), false, nil, missingExact())
	})
	for _, digest := range []string{toolsDigest, singletonDigest} {
		t.Run("substituted catalog/"+digest, func(t *testing.T) {
			p := approvedExample(t)
			p.Acts = []act{batchApproval(singletonDigest, 1)}
			p.Catalog[digest] = batchBytes
			checkProof(t, toolsProof(t, a, p), false, nil, Reason{"digest_mismatch", digest}, missingExact())
		})
	}
	t.Run("catalog missing", func(t *testing.T) {
		p := approvedExample(t)
		p.Acts = []act{approval(toolsDigest, 1)}
		p.Catalog = nil
		checkProof(t, toolsProof(t, a, p), false, nil, Reason{"missing_preimage", toolsDigest}, missingExact())
	})
	t.Run("missing source preimage", func(t *testing.T) {
		p := approvedExample(t)
		delete(p.Catalog, toolsDigest)
		for range 2 {
			all := VerifyAuthority(t.Context(), p.Repo, p.At, p, a)
			checkProof(t, all["ADR-004"], false, nil, Reason{"missing_preimage", toolsDigest}, missingExact())
			for id, s := range exampleStatements() {
				if id != "ADR-004" {
					checkProof(t, all[id], true, map[string]UseClass{putStatement(Catalog{}, s): Exact})
				}
			}
			slices.Reverse(p.Acts)
		}
	})
	for name, issue := range map[string]string{"unknown batch": batchIssue, "unbound location": "https://forge.example/orchard/archive/issues/999"} {
		t.Run(name, func(t *testing.T) {
			p := approvedExample(t)
			unknown := alternate(Catalog{}, "e")
			p.Acts = append(p.Acts, exampleAct("approve", issue, unknown, "", 2))
			gaps := []Reason{{"missing_preimage", unknown}}
			if issue != batchIssue {
				gaps = append(gaps, Reason{"issue_binding", issue})
			}
			bothActOrders(t, a, p, p.Acts, false, exactTools(), gaps...)
		})
	}
	for _, name := range []string{"unbound source", "unknown designation"} {
		t.Run("uncertain location/"+name, func(t *testing.T) {
			p := approvedExample(t)
			gap := Reason{"issue_binding", toolsIssue}
			if name == "unbound source" {
				delete(p.Issues, toolsIssue)
			} else {
				p.Designation = designation{}
				gap = Reason{"unknown_designation", "ADR-004"}
			}
			unknown := alternate(Catalog{}, "e")
			other := exampleStatements()["ADR-001"].Issue
			bothActOrders(t, a, p, []act{exampleAct("approve", other, unknown, "", 2)}, false, nil,
				gap, Reason{"missing_preimage", unknown}, missingExact())
		})
	}
	t.Run("unbound manifest location", func(t *testing.T) {
		p := approvedExample(t)
		other := "https://forge.example/orchard/archive/issues/501"
		p.Acts = append(p.Acts, exampleAct("approve", other, putManifest(p.Catalog, alternate(p.Catalog, "e")), "", 3))
		bothActOrders(t, a, p, p.Acts, false, exactTools(), Reason{"issue_binding", other})
	})
	t.Run("other source issue same repository", func(t *testing.T) {
		p := approvedExample(t)
		s := exampleStatements()["ADR-004"]
		s.Issue = exampleStatements()["ADR-001"].Issue
		p.Acts = []act{exampleAct("approve", s.Issue, putStatement(p.Catalog, s), "", 1)}
		checkProof(t, toolsProof(t, a, p), false, nil, missingExact())
	})
	t.Run("matching local receipt for changed declaration", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, "policy/log/clauses/004.json", "src/**", "lib/**")
		p := approvedExample(t)
		p.Independent = false
		s := exampleStatements()["ADR-004"]
		s.DeclarationSHA256 = putPreimage(Catalog{}, string(files["policy/log/clauses/004.json"]))
		p.Acts = []act{approval(putStatement(p.Catalog, s), 1)}
		checkProof(t, toolsProof(t, loadFiles(t, files), p), false, nil, Reason{"dependent_snapshot", "ADR-004"}, missingExact())
	})
	t.Run("changed candidate", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, "policy/log/clauses/004.json", "src/**", "lib/**")
		checkProof(t, toolsProof(t, loadFiles(t, files), approvedExample(t)), false, map[string]UseClass{toolsDigest: Competitor}, missingExact())
	})
}

func alternate(c Catalog, digit string) string {
	s := exampleStatements()["ADR-004"]
	s.DeclarationSHA256 = strings.Repeat(digit, 64)
	return putStatement(c, s)
}

func TestActProof(t *testing.T) {
	archive := loadExample(t)
	type fault struct {
		name, code string
		change     func(*act)
	}
	// Change both copies unless the exact in-place comparison is under test.
	revise := func(f func(*comment)) func(*act) {
		return func(a *act) { f(&a.Current); a.Attested = a.Current }
	}
	faults := []fault{
		{"copied receipt", "comment_mismatch", func(a *act) { a.Current.ID += "copy" }},
		{"moved current comment", "comment_mismatch", func(a *act) { a.Current.Issue = batchIssue }},
		{"different current author", "comment_mismatch", func(a *act) { a.Current.Author.ID++ }},
		{"changed issue", "comment_mismatch", func(a *act) { a.Attested.Issue = batchIssue }},
		{"changed edit version", "comment_mismatch", func(a *act) { a.Attested.Edited = true }},
		{"changed timestamp", "comment_mismatch", func(a *act) { a.Attested.At = instant(4) }},
		{"unconfirmed future", "comment_mismatch", func(a *act) {
			a.Current.At = instant(61)
			a.Owner.Until, a.Seat.Until = time.Time{}, time.Time{}
		}},
		{"changed content", "comment_mismatch", func(a *act) { a.Current.Body += "!" }},
		{"missing content", "missing_comment", revise(func(c *comment) { c.Body = "" })},
		{"missing issue", "missing_comment", revise(func(c *comment) { c.Issue = "" })},
		{"missing identity", "missing_comment", revise(func(c *comment) { c.ID = "" })},
		{"unverifiable edit", "edit_authorship", revise(func(c *comment) { c.Edited = true })},
		{"product only", "not_explicit", func(a *act) { a.Explicit = false }},
		{"source only", "invalid_action", func(a *act) { a.Action = "source" }},
		{"action missing", "invalid_action", func(a *act) { a.Action = "" }},
		{"malformed digest", "invalid_digest", func(a *act) { a.Digest = "partial" }},
		{"missing digest", "invalid_digest", func(a *act) { a.Digest = "" }},
		{"time missing", "act_time", revise(func(c *comment) { c.At = time.Time{} })},
		{"uncertain time", "act_time", func(a *act) { a.TimeProven = false }},
		{"applicability", "applicability", func(a *act) { a.Applicable = false }},
		{"owning workspace unproven", "ownership", func(a *act) { a.Owner.Verified = false }},
		{"owning workspace absent", "ownership", func(a *act) { a.Owner.Workspace, a.Seat.Workspace = "", "" }},
		{"owning repository", "ownership", func(a *act) { a.Owner.Repo.RepoID = "43" }},
		{"no transfer time", "ownership", func(a *act) { a.Owner.From = time.Time{} }},
		{"before transfer", "ownership", func(a *act) { a.Owner.From = instant(4) }},
		{"after transfer", "ownership", func(a *act) { a.Owner.Until = instant(3) }},
		{"unverified history", "seat_interval", func(a *act) { a.Seat.Verified = false }},
		{"another repository", "seat_interval", func(a *act) { a.Seat.Repo.RepoID = "43" }},
		{"wrong partition same ID", "wrong_workspace", func(a *act) { a.Seat.Workspace = "different" }},
		{"no assignment time", "seat_interval", func(a *act) { a.Seat.From = time.Time{} }},
		{"before assignment", "seat_interval", func(a *act) { a.Seat.From = instant(4) }},
		{"already succeeded", "seat_interval", func(a *act) { a.Seat.Until = instant(3) }},
		{"no unmarked proof", "seat_mark", func(a *act) { a.Seat.Unmarked = false }},
		{"static subject", "seat_subject", func(a *act) { a.Seat.Subject = "captain" }},
		{"empty subject", "seat_subject", func(a *act) { a.Seat.Subject = "github:" }},
		{"wrong qualification", "seat_subject", func(a *act) { a.Seat.Subject = "gitlab:captain" }},
	}
	for _, role := range []string{"actor", "holder", "both"} {
		for _, bad := range []struct {
			name, field string
			change      func(*forgeUser)
		}{
			{"no provider", "provider", func(u *forgeUser) { u.Provider = "" }},
			{"other provider", "provider", func(u *forgeUser) { u.Provider = "gitlab" }},
			{"no host", "host", func(u *forgeUser) { u.Host = "" }},
			{"another host same ID", "host", func(u *forgeUser) { u.Host = "mirror.example" }},
			{"zero or missing ID", "id", func(u *forgeUser) { u.ID = 0 }},
			{"negative ID", "id", func(u *forgeUser) { u.ID = -1 }},
			{"unverified", "verification", func(u *forgeUser) { u.Verified = false }},
		} {
			faults = append(faults, fault{role + " " + bad.name, role + "_" + bad.field, func(a *act) {
				if role != "holder" {
					bad.change(&a.Current.Author)
					a.Attested = a.Current
				}
				if role != "actor" {
					bad.change(&a.Seat.Holder)
				}
			}})
		}
	}
	for _, action := range []string{"approve", "withdraw", "replace"} {
		t.Run(action, func(t *testing.T) {
			cases := append([]fault{}, faults...)
			if action == "replace" {
				cases = append(cases,
					fault{"missing new digest", "invalid_replacement", func(a *act) { a.Replacement = "" }},
					fault{"malformed new digest", "invalid_replacement", func(a *act) { a.Replacement = "partial" }},
				)
			} else {
				cases = append(cases, fault{"extraneous digest", "invalid_replacement", func(a *act) { a.Replacement = singletonDigest }})
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					p := approvedExample(t)
					alt := alternate(p.Catalog, "a")
					d, next := toolsDigest, ""
					if action == "approve" {
						d = alt
					}
					if action == "replace" {
						next = alt
					}
					event := exampleAct(action, toolsIssue, d, next, 3)
					tc.change(&event)
					id := event.Current.ID
					gaps := []Reason{{tc.code, id}}

					if action == "replace" && tc.code == "invalid_action" {
						gaps = append(gaps, Reason{"invalid_replacement", id})
					}
					if strings.HasPrefix(tc.code, "both_") {
						suffix := strings.TrimPrefix(tc.code, "both")
						gaps = []Reason{{"actor" + suffix, id}, {"holder" + suffix, id}}
					}
					proof := p.verifyAct(event)
					wantAction := event.Action
					switch tc.code {
					case "comment_mismatch", "missing_comment", "edit_authorship", "not_explicit":
						wantAction = ""
					}
					if proof.action != wantAction || proof.additive != (wantAction == "approve" && tc.code != "invalid_replacement") {
						t.Errorf("action=%q additive=%t for %s %s", proof.action, proof.additive, action, tc.code)
					}
					_, seatFault := seatFaults()[tc.code]
					if proof.seatOnly != (seatFault && action == "replace") {
						t.Errorf("seat-only=%t for %s %s", proof.seatOnly, action, tc.code)
					}
					want := ReasonSet{}
					for _, g := range gaps {
						want[g] = struct{}{}
					}
					if proof.ignore || proof.ordered != (tc.code != "act_time") || !maps.Equal(proof.gaps, want) {
						t.Errorf("ignored=%v ordered=%v proof=%v want %v", proof.ignore, proof.ordered, proof.gaps, want)
					}
					p.Acts = append(p.Acts, event)
					if tc.name == "missing issue" {
						gaps = append(gaps, Reason{"issue_binding", ""})
					}
					checkProof(t, toolsProof(t, archive, p), false, exactTools(), gaps...)
				})
			}
			for _, tc := range []fault{
				{"different holder ID", "", func(a *act) { a.Seat.Holder.ID++ }},
				{"same login different ID", "", revise(func(c *comment) { c.Author.ID++ })},
				{"future", "", revise(func(c *comment) { c.At = instant(61) })},
				{"misplaced", "", revise(func(c *comment) { c.Issue = batchIssue })},
			} {
				t.Run(tc.name, func(t *testing.T) {
					p := approvedExample(t)
					alt := alternate(p.Catalog, "a")
					d, next := toolsDigest, ""
					if action == "approve" {
						d = alt
					}
					if action == "replace" {
						next = alt
					}
					event := exampleAct(action, toolsIssue, d, next, 3)
					tc.change(&event)
					if proof := p.verifyAct(event); proof.ignore != (tc.name != "misplaced") {
						t.Errorf("ignored=%t for %s", proof.ignore, tc.name)
					}
					p.Acts = append(p.Acts, event)
					checkProof(t, toolsProof(t, archive, p), true, exactTools())
				})
			}
			t.Run("verified edit and succession", func(t *testing.T) {
				p := approvedExample(t)
				for i := range p.Acts {
					p.Acts[i].Seat.Until = instant(3)
				}
				alt := alternate(p.Catalog, "b")
				d, next := toolsDigest, ""
				if action == "approve" {
					d = alt
				}
				if action == "replace" {
					next = alt
				}
				event := exampleAct(action, toolsIssue, d, next, 3)
				event.Current.Edited, event.EditsVerified = true, true
				event.Current.Author.ID = 84
				event.Attested = event.Current
				event.Seat.Holder = event.Current.Author
				event.Owner.From, event.Owner.Until = instant(3), time.Time{}
				event.Seat.From, event.Seat.Until = instant(3), time.Time{}
				if p.verifyAct(event).seatOnly {
					t.Error("verified act marked optional")
				}
				p.Acts = append(p.Acts, event)
				got := toolsProof(t, archive, p)
				switch action {
				case "approve":
					checkProof(t, got, false, map[string]UseClass{alt: Competitor, toolsDigest: Exact})
				case "withdraw":
					checkProof(t, got, false, nil, missingExact())
				case "replace":
					checkProof(t, got, false, map[string]UseClass{alt: Competitor}, missingExact())
				}
			})
		})
	}
	t.Run("stale old with current competitor", func(t *testing.T) {
		p := approvedExample(t)
		stale := exampleStatements()["ADR-004"]
		stale.RegionSHA256 = toolsDigest
		old, next := putStatement(p.Catalog, stale), alternate(p.Catalog, "a")
		change := exampleAct("replace", toolsIssue, old, next, 3)
		events := []act{approval(toolsDigest, 1), approval(old, 2), change}
		bothActOrders(t, archive, p, events, false, map[string]UseClass{toolsDigest: Exact, next: Competitor})
		change.Action = ""
		reasons := []Reason{{"invalid_action", change.Current.ID}, {"invalid_replacement", change.Current.ID}}
		bothActOrders(t, archive, p, []act{events[0], events[1], change}, false, exactTools(), reasons...)
		bothActOrders(t, archive, p, []act{events[0], change}, false, exactTools(), reasons...)
		misplaced := exampleAct("", toolsIssue, putManifest(p.Catalog, old), next, 3)
		bothActOrders(t, archive, p, []act{events[0], misplaced}, false, exactTools(), Reason{"invalid_action", misplaced.Current.ID}, Reason{"invalid_replacement", misplaced.Current.ID})
		misplaced = exampleAct("", toolsIssue, old, singletonDigest, 3)
		bothActOrders(t, archive, p, []act{events[0], misplaced}, true, exactTools())
		malformed := exampleAct("", toolsIssue, old, "partial", 3)
		bothActOrders(t, archive, p, []act{events[0], malformed}, false, exactTools(), Reason{"invalid_action", malformed.Current.ID}, Reason{"invalid_replacement", malformed.Current.ID})
		other := putManifest(p.Catalog, putStatement(p.Catalog, exampleStatements()["ADR-002"]))
		unrelated := exampleAct("", batchIssue, other, putManifest(p.Catalog, old), 3)
		bothActOrders(t, archive, p, []act{approval(toolsDigest, 1), unrelated}, true, exactTools())
	})
	t.Run("ambiguous misplaced old", func(t *testing.T) {
		p := approvedExample(t)
		stale := exampleStatements()["ADR-004"]
		stale.RegionSHA256 = toolsDigest
		event := exampleAct("", toolsIssue, singletonDigest, putStatement(p.Catalog, stale), 3)
		bothActOrders(t, archive, p, []act{approval(toolsDigest, 1), event}, true, exactTools())
	})
	t.Run("unproven future", func(t *testing.T) {
		p := approvedExample(t)
		event := approval(alternate(p.Catalog, "d"), 61)
		event.TimeProven = false
		event.Owner.Until, event.Seat.Until = time.Time{}, time.Time{}
		p.Acts = append(p.Acts, event)
		checkProof(t, toolsProof(t, archive, p), false, exactTools(), Reason{"act_time", event.Current.ID})
	})
	t.Run("non Captain with unknown digest", func(t *testing.T) {
		p := approvedExample(t)
		event := approval("", 3)
		event.Current.Author.ID = 123
		event.Attested = event.Current
		p.Acts = append(p.Acts, event)
		checkProof(t, toolsProof(t, archive, p), true, exactTools())
	})
	t.Run("non Captain with missing preimage", func(t *testing.T) {
		p := approvedExample(t)
		event := approval(alternate(Catalog{}, "e"), 3)
		event.Current.Author.ID++
		event.Attested = event.Current
		bothActOrders(t, archive, p, []act{approval(toolsDigest, 1), event}, true, exactTools())
	})
	t.Run("instant boundaries", func(t *testing.T) {
		loc := time.FixedZone("evidence", -5*3600)
		at := instant(60).In(loc)
		for _, tc := range []fault{
			{"same attestation", "", func(a *act) { a.Attested.At = at }},
			{"changed attestation", "comment_mismatch", func(a *act) { a.Attested.At = at.Add(time.Nanosecond) }},
			{"owner start", "", func(a *act) { a.Owner.From = at }},
			{"owner not yet", "ownership", func(a *act) { a.Owner.From = at.Add(time.Nanosecond) }},
			{"owner end", "ownership", func(a *act) { a.Owner.Until = at }},
			{"owner still active", "", func(a *act) { a.Owner.Until = at.Add(time.Nanosecond) }},
			{"seat start", "", func(a *act) { a.Seat.From = at }},
			{"seat not yet", "seat_interval", func(a *act) { a.Seat.From = at.Add(time.Nanosecond) }},
			{"seat end", "seat_interval", func(a *act) { a.Seat.Until = at }},
			{"seat still active", "", func(a *act) { a.Seat.Until = at.Add(time.Nanosecond) }},
			{"zero", "act_time", revise(func(c *comment) { c.At = time.Time{}.In(loc) })},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := approvedExample(t)
				event := approval(toolsDigest, 60)
				tc.change(&event)
				p.Acts = []act{event}
				got := toolsProof(t, archive, p)
				if tc.code == "" {
					checkProof(t, got, true, exactTools())
				} else {
					checkProof(t, got, false, nil, Reason{tc.code, event.Current.ID}, missingExact())
				}
			})
		}
	})
	t.Run("snapshot boundary", func(t *testing.T) {
		p := approvedExample(t)
		p.Acts = []act{approval(toolsDigest, 60)}
		checkProof(t, toolsProof(t, archive, p), true, exactTools())
	})
	t.Run("different ID without verified history", func(t *testing.T) {
		p := approvedExample(t)
		event := approval(toolsDigest, 1)
		event.Seat.Holder.ID++
		event.Seat.Verified = false
		p.Acts = []act{event}
		checkProof(t, toolsProof(t, archive, p), false, nil, Reason{"seat_interval", event.Current.ID}, missingExact())
	})
	t.Run("damaged seat twin", func(t *testing.T) {
		p := approvedExample(t)
		for _, a := range []act{
			exampleAct("replace", toolsIssue, toolsDigest, "", 1),
			exampleAct("replace", toolsIssue, "", toolsDigest, 1),
			exampleAct("replace", toolsIssue, toolsDigest, singletonDigest, 1),
		} {
			a.Seat.Verified = false
			if a.Replacement == singletonDigest {
				a.Applicable = false
			}
			if proof := p.verifyAct(a); proof.seatOnly || len(proof.gaps) != 2 {
				t.Errorf("wrongly redundant %+v", proof)
			}
		}
	})
	t.Run("vacant", func(t *testing.T) {
		p := approvedExample(t)
		a := exampleAct("approve", toolsIssue, toolsDigest, "", 3)
		a.Seat = captainSeat{}
		p.Acts = []act{a}
		gaps := []Reason{missingExact()}
		for _, code := range []string{"seat_interval", "wrong_workspace", "seat_mark", "seat_subject", "holder_provider", "holder_host", "holder_id", "holder_verification"} {
			gaps = append(gaps, Reason{code, a.Current.ID})
		}
		checkProof(t, toolsProof(t, archive, p), false, nil, gaps...)
	})
}

func testAbsentEvidence(t *testing.T) {
	const id = "ADR-003"
	for _, mode := range []string{"404", "nil", "empty"} {
		for _, status := range []string{"proposed", "rejected"} {
			t.Run(mode+"/"+status, func(t *testing.T) {
				f := &recordingFetcher{files: readExample(t)}
				setPackStatus(t, f.files, status)
				decision := "Rejected."
				if status == "proposed" {
					decision = "Proposed."
				}
				replaceFile(t, f.files, packPath, "Accepted.", decision)
				state := Absent
				switch mode {
				case "404":
					delete(f.files, packSidecar)
				case "nil":
					f.noContent = packSidecar
				case "empty":
					f.files[packSidecar] = []byte{}
					state = Empty
				}
				a := Load(t.Context(), repodoc.Resolver{Fetcher: f}, exampleRequest())
				r := recordAt(t, a, id)
				p := approvedExample(t)
				old := putStatement(p.Catalog, exampleStatements()[id])
				s := exampleStatements()[id]
				s.RegionSHA256 = r.RegionSHA256
				d := putStatement(p.Catalog, s)
				approve := exampleAct("approve", r.Issue, old, "", 1)
				withdraw := exampleAct("withdraw", r.Issue, old, "", 2)
				change := exampleAct("replace", r.Issue, old, d, 2)
				uncertain := withdraw
				uncertain.Seat.Unmarked = false
				independent := approval(toolsDigest, 1)
				stale := Reason{"stale_region", old}
				current := Reason{"unknown_declaration", d}
				for _, tc := range []struct {
					name   string
					events []act
					gaps   []Reason
				}{
					{"live", []act{approve}, []Reason{stale}},
					{"catalog", nil, nil},
					{"withdrawn", []act{approve, withdraw}, nil},
					{"retired current", []act{approve, change, exampleAct("withdraw", r.Issue, d, "", 3)}, nil},
					{"pending", []act{uncertain}, []Reason{{"seat_mark", uncertain.Current.ID}}},
					{"current then stale", []act{exampleAct("approve", r.Issue, d, "", 1), exampleAct("replace", r.Issue, d, old, 2)}, []Reason{stale}},
					{"current", []act{exampleAct("approve", r.Issue, d, "", 1)}, []Reason{current}},
					{"replaced", []act{approve, change}, []Reason{current}},
					{"unresolved", []act{approve, uncertain}, []Reason{stale, {"seat_mark", uncertain.Current.ID}}},
					{"batch", []act{batchApproval(putManifest(p.Catalog, old, toolsDigest), 1)}, []Reason{stale}},
				} {
					t.Run(tc.name, func(t *testing.T) {
						q := *p
						q.Acts = append(slices.Clone(tc.events), independent)
						for range 2 {
							got := VerifyAuthority(t.Context(), q.Repo, q.At, &q, a)
							checkProof(t, got[id], false, nil, append(slices.Clone(tc.gaps), Reason{"missing_exact", id})...)
							checkProof(t, got["ADR-004"], true, exactTools())
							slices.Reverse(q.Acts)
						}
						if q.requests != 2 {
							t.Errorf("snapshot calls %d", q.requests)
						}
					})
				}
				t.Run("94740505", func(t *testing.T) {
					// Neither an inactive record nor losing its sidecar
					// makes two distinct current approvals agree.
					s.DeclarationSHA256 = strings.Repeat("b", 64)
					other := putStatement(p.Catalog, s)
					q := *p
					q.Acts = []act{exampleAct("approve", r.Issue, d, "", 1), exampleAct("approve", r.Issue, other, "", 2), independent}
					want := Authority{Markers: Markers{
						Conflict:   ReasonSet{{"competing_approval", d}: {}, {"competing_approval", other}: {}},
						Incomplete: ReasonSet{current: {}, {"unknown_declaration", other}: {}, {"missing_exact", id}: {}},
					}}
					for range 2 {
						got := VerifyAuthority(t.Context(), q.Repo, q.At, &q, a)
						checkForkAuthority(t, got[id], want)
						checkProof(t, got["ADR-004"], true, exactTools())
						slices.Reverse(q.Acts)
					}
				})
				if len(f.reads) != 9 || r.Sidecar.State != state || r.Declaration != nil || string(r.Status) != status {
					t.Errorf("reads=%v sidecar=%s status=%s", f.reads, r.Sidecar.State, r.Status)
				}
				for _, read := range f.reads {
					if read.ref != exampleCommit {
						t.Errorf("unpinned %v", read)
					}
				}
			})
		}
	}
}

func TestCheckSnapshot(t *testing.T) {
	p := approvedExample(t)
	p.changeOnRepeat = true
	pass := importPass()
	pass.AsOf = pass.AsOf.In(time.FixedZone("provider", 3600))
	fail := pass
	fail.DeviationID, fail.ClosureCheck, fail.Verdict = "ADR-001.retry", "Verify retries persist queued records", checkFail
	p.Checks = []checkObservation{fail, pass}
	checks, acts := slices.Clone(p.Checks), slices.Clone(p.Acts)
	const other = "src/queue.go"
	r := runCheck(t, &recordingFetcher{files: readExample(t)}, p, exampleCommit, db, other, db)
	if p.requests != 1 || p.requested != exampleRepository() || p.when != instant(60) ||
		!slices.Equal(p.Checks, checks) || !slices.Equal(p.Acts, acts) {
		t.Fatalf("snapshot reads=%d key=%v at=%v checks=%v or provider changed", p.requests, p.requested, p.when, p.Checks)
	}
	want := wantDepartures()
	want[0].Status, want[1].Status = Resolved, Unresolved
	want[0].Resolution, want[1].Resolution = Markers{}, Markers{}
	if !r.Complete || len(r.Paths) != 2 || !reflect.DeepEqual(r.Paths[db], r.Paths[other]) ||
		!reflect.DeepEqual(r.Paths[db].Clauses[store].Deviations, want) {
		t.Fatalf("paths=%v, want two identical views with %+v", r.Paths, want)
	}
}

func rulingExample(t *testing.T) *exampleProvider {
	t.Helper()
	p := approvedExample(t)
	p.changeOnRepeat = true
	p.Issues[blockIssue] = issueEvidence{exampleRepository(), true}
	p.Checks = []checkObservation{importPass()}
	p.Rulings = rulingFixture().Inventory
	return p
}

func rulingQuery() Query {
	return Query{Index: exampleRequest(), Repository: exampleRepository(), Snapshot: instant(60),
		Paths: []string{db}, ArtifactRevision: artifact, Rulings: &RulingRequest{Issue: blockIssue, Decisions: []string{"D89"}}}
}

// Keep a qualifying check and a complete Captain placement behind every
// bad envelope, including a provider that returns both data and an error.
type rejectedSnapshot struct {
	name, code string
	calls      int
	change     func(*Query, *exampleProvider)
}

func rejectedSnapshots() []rejectedSnapshot {
	return []rejectedSnapshot{
		{"invalid_repository", "invalid_repository", 0, func(q *Query, _ *exampleProvider) { q.Repository.RepoID = "" }},
		{"missing_snapshot", "missing_snapshot", 0, func(q *Query, _ *exampleProvider) { q.Snapshot = time.Time{} }},
		{"missing_provider", "missing_provider", 0, nil},
		{"snapshot_unavailable", "snapshot_unavailable", 1, func(_ *Query, p *exampleProvider) { p.err = errors.New("offline") }},
		{"unauthenticated_snapshot", "unauthenticated_snapshot", 1, func(_ *Query, p *exampleProvider) { p.Authenticated = false }},
		{"dependent_snapshot", "dependent_snapshot", 1, func(_ *Query, p *exampleProvider) { p.Independent = false }},
		{"provider_repository", "wrong_repository", 1, func(_ *Query, p *exampleProvider) { p.Repo.RepoID = "43" }},
		{"archive_host", "wrong_repository", 1, func(q *Query, _ *exampleProvider) { q.Index.Repo.Host = "other.example" }},
		{"archive_id", "wrong_repository", 1, func(q *Query, _ *exampleProvider) { q.Index.Repo.ID = "43" }},
		{"wrong_snapshot", "wrong_snapshot", 1, func(_ *Query, p *exampleProvider) { p.At = instant(59) }},
	}
}

func (tc rejectedSnapshot) apply(q *Query, p *exampleProvider) EvidenceProvider {
	if tc.change == nil {
		return nil
	}
	tc.change(q, p)
	return p
}

func TestRulingEvidenceBoundary(t *testing.T) {
	for _, tc := range rejectedSnapshots() {
		t.Run(tc.name, func(t *testing.T) {
			q, p := rulingQuery(), rulingExample(t)
			q.Rulings.Decisions = []string{"D89", "D117"}
			provider := tc.apply(&q, p)
			r := Check(t.Context(), repodoc.Resolver{Fetcher: &recordingFetcher{files: readExample(t)}}, q, provider)
			if p.requests != tc.calls || len(r.Authority) != 4 || r.Complete || len(r.Paths[db].Clauses[store].Deviations) != 0 {
				t.Fatalf("reads=%d records=%d complete=%t store=%+v", p.requests, len(r.Authority), r.Complete, r.Paths[db].Clauses[store])
			}
			for id := range exampleStatements() {
				checkProof(t, r.Authority[id], false, nil, Reason{tc.code, id}, Reason{"missing_exact", id})
			}
			want := Markers{Incomplete: ReasonSet{{tc.code, blockIssue}: {}}}
			leads := []Ruling{
				{Path: db, Issue: blockIssue, Decision: "D117", VerifyPlacement: true, Markers: want},
				{Path: db, Issue: blockIssue, Decision: "D89", VerifyPlacement: true, Markers: want},
			}
			if !reflect.DeepEqual(r.Rulings, leads) {
				t.Fatalf("want only %s and verification for each decision, got %+v", tc.code, r.Rulings)
			}
		})
	}
	t.Run("empty_archive_multiple_gaps", func(t *testing.T) {
		q, p := rulingQuery(), rulingExample(t)
		p.Authenticated, p.Independent = false, false
		r := Check(t.Context(), repodoc.Resolver{Fetcher: &recordingFetcher{}}, q, p)
		if p.requests != 1 || len(r.Authority) != 0 {
			t.Fatalf("reads=%d records=%d", p.requests, len(r.Authority))
		}
		wantRulingLead(t, r.Rulings, Reason{"unauthenticated_snapshot", blockIssue}, Reason{"dependent_snapshot", blockIssue})
	})
	t.Run("empty_archive_valid_snapshot", func(t *testing.T) {
		q, p := rulingQuery(), rulingExample(t)
		r := Check(t.Context(), repodoc.Resolver{Fetcher: &recordingFetcher{}}, q, p)
		cite := captainCitation()
		if p.requests != 1 || len(r.Authority) != 0 || r.Complete || len(r.Rulings) != 1 || !reflect.DeepEqual(r.Rulings[0].Citation, &cite) {
			t.Fatalf("empty archive changed provenance: reads=%d complete=%t rows=%+v", p.requests, r.Complete, r.Rulings)
		}
		view, row := r.Paths[db], r.Rulings[0]
		if view.Complete || !includes(view.Incomplete, "unmapped", exampleIndex) || row.blocked() ||
			len(row.Claims) != 1 || !row.Claims[0].Effective || row.Claims[0].blocked() {
			t.Fatalf("explicit empty comparison and rule coverage (README.md, docs/rulings.md): path=%+v row=%+v", view, row)
		}

		// Change only the sealed comparison inventory. An unreadable
		// archive cannot stand in for an explicit empty set.
		p = rulingExample(t)
		p.Rulings.Questions[0].Required = nil
		unknown := Check(t.Context(), repodoc.Resolver{Fetcher: &recordingFetcher{}}, q, p)
		gap := ReasonSet{{"missing_comparison", "placed"}: {}}
		if p.requests != 1 || len(unknown.Rulings) != 1 || unknown.Complete || unknown.Paths[db].Complete ||
			!includes(unknown.Paths[db].Incomplete, "unmapped", exampleIndex) {
			t.Fatalf("missing inventory changed rule coverage: %+v", unknown.Paths[db])
		}
		lead := unknown.Rulings[0]
		if !reflect.DeepEqual(lead.Citation, &cite) || lead.VerifyPlacement || len(lead.Claims) != 1 ||
			!lead.Claims[0].InScope || lead.Claims[0].Effective || !maps.Equal(lead.Claims[0].Incomplete, gap) ||
			!maps.Equal(lead.Incomplete, gap) || len(lead.Conflict) != 0 {
			t.Fatalf("implicit comparison must withhold only the claim: %+v (see %s)", lead, rulingGuides)
		}
	})
	testRulingIssueBinding(t)
	testRulingPagination(t)
}

// Move every independent occurrence reference together. No disagreement
// between the body, proof and claim can mask a missing issue binding.
func captainOnIssue(issue string) rulingInventory {
	v := rulingFixture().Inventory
	v.Bodies[0].Issue = issue
	v.Placements[0].Issue = issue
	v.Captains[0].Placement.Issue = issue
	v.Claims[0].Placement.Issue = issue
	v.Questions[0].Placement.Issue = issue
	return v
}

func testRulingIssueBinding(t *testing.T) {
	for _, tc := range []struct {
		name, issue string
	}{
		{"missing_binding", blockIssue},
		{"malformed_issue", blockIssue + "?copy=1"},
		{"foreign_binding", blockIssue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, p := rulingQuery(), rulingExample(t)
			q.Rulings.Issue = tc.issue
			p.Rulings = captainOnIssue(tc.issue)
			switch tc.name {
			case "missing_binding":
				delete(p.Issues, tc.issue)
			case "malformed_issue":
				p.Issues[tc.issue] = issueEvidence{p.Repo, true}
			case "foreign_binding":
				other := exampleRepository()
				other.RepoID = "43"
				p.Issues[tc.issue] = issueEvidence{other, true}
			}
			r := Check(t.Context(), repodoc.Resolver{Fetcher: &recordingFetcher{files: readExample(t)}}, q, p)
			want := Ruling{Path: db, Issue: tc.issue, Decision: "D89", VerifyPlacement: true,
				Markers: Markers{Incomplete: ReasonSet{{"issue_binding", tc.issue}: {}}}}
			if !reflect.DeepEqual(r.Rulings, []Ruling{want}) {
				t.Fatalf("unbound issue needs verification only, got %+v", r.Rulings)
			}
			checkIndependentImport(t, p, r)
		})
	}
	t.Run("bound_other_body", func(t *testing.T) {
		q, p := rulingQuery(), rulingExample(t)
		q.Rulings.Issue = toolsIssue
		// D89 has full proof on 301. Issue 104 has its own current body.
		p.Rulings.Bodies = append(p.Rulings.Bodies, bodyObservation{Repo: p.Repo, Issue: toolsIssue,
			Revision: "tools-v1", Body: "No decision here.", Verified: true, Complete: true})
		r := Check(t.Context(), repodoc.Resolver{Fetcher: &recordingFetcher{files: readExample(t)}}, q, p)
		want := Ruling{Path: db, Issue: toolsIssue, Decision: "D89", VerifyPlacement: true,
			Markers: Markers{Incomplete: ReasonSet{{"missing_ruling", "D89"}: {}}}}
		if !reflect.DeepEqual(r.Rulings, []Ruling{want}) {
			t.Fatalf("D89 crossed issues: %+v", r.Rulings)
		}
		checkIndependentImport(t, p, r)
	})
}

func checkIndependentImport(t *testing.T, p *exampleProvider, r Result) {
	t.Helper()
	checkProof(t, r.Authority["ADR-001"], true, map[string]UseClass{importPass().MemberDigest: Exact})
	want := wantDepartures()
	want[0].Status, want[0].Resolution = Resolved, Markers{}
	if p.requests != 1 || !r.Complete || !reflect.DeepEqual(r.Paths[db].Clauses[store].Deviations, want) {
		t.Fatalf("issue lookup affected independent checks: reads=%d complete=%t store=%+v", p.requests, r.Complete, r.Paths[db].Clauses[store])
	}
}

func testRulingPagination(t *testing.T) {
	for _, code := range []string{"missing_body", "incomplete_body"} {
		t.Run(code, func(t *testing.T) {
			q, p := rulingQuery(), rulingExample(t)
			// Use the very issue with an exact declaration approval.
			q.Rulings.Issue = toolsIssue
			p.Rulings = captainOnIssue(toolsIssue)
			if code == "missing_body" {
				p.Rulings.Bodies = nil
			} else {
				p.Rulings.Bodies[0].Complete = false
			}
			r := Check(t.Context(), repodoc.Resolver{Fetcher: &recordingFetcher{files: readExample(t)}}, q, p)
			checkProof(t, r.Authority["ADR-004"], true, exactTools())
			want := Ruling{Path: db, Issue: toolsIssue, Decision: "D89", VerifyPlacement: true,
				Markers: Markers{Incomplete: ReasonSet{{code, toolsIssue}: {}}}}
			if !reflect.DeepEqual(r.Rulings, []Ruling{want}) {
				t.Fatalf("complete comments masked %s: %+v", code, r.Rulings)
			}
			checkIndependentImport(t, p, r)
		})
	}
	for _, complete := range []bool{true, false} {
		t.Run(fmt.Sprintf("comments_complete=%t", complete), func(t *testing.T) {
			q, p := rulingQuery(), rulingExample(t)
			q.Rulings.Issue = toolsIssue
			p.Issues[toolsIssue] = issueEvidence{p.Repo, complete}
			p.Rulings = captainOnIssue(toolsIssue)
			p.Rulings.Bodies = append(rulingFixture().Inventory.Bodies, p.Rulings.Bodies...)
			r := Check(t.Context(), repodoc.Resolver{Fetcher: &recordingFetcher{files: readExample(t)}}, q, p)
			var gaps []Reason
			if !complete {
				gaps = []Reason{{"incomplete_location", toolsIssue}}
			}
			checkProof(t, r.Authority["ADR-004"], complete, exactTools(), gaps...)
			cite := captainCitation()
			cite.Issue = toolsIssue
			if p.requests != 1 || r.Complete != complete || len(r.Rulings) != 1 {
				t.Fatalf("reads=%d complete=%t rulings=%+v", p.requests, r.Complete, r.Rulings)
			}
			row := r.Rulings[0]
			if row.Issue != toolsIssue || !reflect.DeepEqual(row.Citation, &cite) || row.VerifyPlacement || row.blocked() ||
				len(row.Claims) != 1 || !row.Claims[0].Effective {
				t.Fatalf("approval pagination changed Captain proof: %+v", row)
			}
		})
	}
}
