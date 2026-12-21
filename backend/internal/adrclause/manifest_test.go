package adrclause

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const (
	singletonBytes  = "adr-clause-manifest-v1\n" + toolsDigest + "\n"
	singletonDigest = "d71aef8f49c2687e95e9c69e1be4b30eb2b602f061eb8674a38493fe8dd1da51"
	batchBytes      = `adr-clause-manifest-v1
3e777653a29ecb97fe6d5d423fbe932d6941e85a9ee55d866159248d2e240042
a87d49a7442c205cbcc5bba4bec07154d90d9d294a67f948a35f47fc4dabbb49
ae30bafb13b76ff7dfa95c6b0d62899c8cdfd88919d5557afd320b6f20cadeb6
b43afef4b19eb8825803433d6645622502e7a5f0a78f58cb2744fdc45c6384ec
`
	batchDigest = "01feedba0dc28a04c809b69acca058d97af32033425ce784adee3c4992854231"
)

func putManifest(c Catalog, members ...string) string {
	ordered := slices.Clone(members)
	slices.Sort(ordered)
	return putPreimage(c, "adr-clause-manifest-v1\n"+strings.Join(ordered, "\n")+"\n")
}

func TestManifestBytes(t *testing.T) {
	t.Run("singleton", func(t *testing.T) {
		checkVector(t, singletonBytes, singletonDigest)
		if got, err := encodeManifest([]string{toolsDigest}); err != nil || got != singletonBytes {
			t.Errorf("singleton bytes %q, %v", got, err)
		}
		if got, err := decodeManifest(singletonBytes); err != nil || !slices.Equal(got, []string{toolsDigest}) {
			t.Errorf("singleton members %v, %v", got, err)
		}
	})
	t.Run("literal batch", func(t *testing.T) {
		checkVector(t, batchBytes, batchDigest)
		c := Catalog{}
		var members []string
		for _, s := range exampleStatements() {
			members = append(members, putStatement(c, s))
		}
		slices.Sort(members)
		if got, err := decodeManifest(batchBytes); err != nil || !slices.Equal(got, members) {
			t.Errorf("batch members %v, %v", got, err)
		}
		raw, err := encodeManifest(members)
		if err != nil || raw != batchBytes || putPreimage(c, raw) != batchDigest {
			t.Fatalf("batch bytes %q, %v", raw, err)
		}
	})
	var members []string
	for i := range 65 {
		members = append(members, fmt.Sprintf("%064x", i))
	}
	for _, n := range []int{1, 64} {
		t.Run(fmt.Sprintf("%d members", n), func(t *testing.T) {
			raw := "adr-clause-manifest-v1\n" + strings.Join(members[:n], "\n") + "\n"
			if encoded, err := encodeManifest(members[:n]); err != nil || encoded != raw {
				t.Errorf("encode %d members: %q, %v", n, encoded, err)
			}
			if decoded, err := decodeManifest(raw); err != nil || !slices.Equal(decoded, members[:n]) {
				t.Errorf("decode %d members: %v, %v", n, decoded, err)
			}
		})
	}
	for name, tc := range map[string]struct {
		members []string
		reason  string
	}{
		"zero":        {nil, "manifest member count"},
		"65 members":  {members, "manifest member count"},
		"duplicate":   {[]string{toolsDigest, toolsDigest}, "manifest order"},
		"unsorted":    {[]string{toolsDigest, members[0]}, "manifest order"},
		"empty value": {[]string{toolsDigest, ""}, "invalid member digest"},
		"uppercase":   {[]string{strings.ToUpper(toolsDigest)}, "invalid member digest"},
		"bad UTF8":    {[]string{"\xff" + toolsDigest[1:]}, "invalid member digest"},
		"long":        {[]string{toolsDigest + "0"}, "invalid member digest"},
		"short":       {[]string{toolsDigest[:63]}, "invalid member digest"},
		"nonhex":      {[]string{"g" + toolsDigest[1:]}, "invalid member digest"},
		"padding":     {[]string{toolsDigest + " "}, "invalid member digest"},
		"CRLF":        {[]string{toolsDigest + "\r"}, "invalid member digest"},
		"delimiter":   {[]string{toolsDigest + "," + members[0]}, "invalid member digest"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := encodeManifest(tc.members); err == nil || err.Error() != tc.reason {
				t.Errorf("encode error %v, want %s", err, tc.reason)
			}
			raw := "adr-clause-manifest-v1\n"
			for _, m := range tc.members {
				raw += m + "\n"
			}
			checkBadManifest(t, raw, tc.reason, "invalid_manifest")
		})
	}
	t.Run("version", func(t *testing.T) {
		checkBadManifest(t, strings.Replace(singletonBytes, "-v1", "-v2", 1), "noncanonical manifest", "invalid_statement")
	})
	t.Run("BOM", func(t *testing.T) {
		checkBadManifest(t, "\ufeff"+singletonBytes, "noncanonical manifest", "invalid_statement")
	})
	t.Run("extra LF", func(t *testing.T) {
		checkBadManifest(t, singletonBytes+"\n", "invalid member digest", "invalid_manifest")
	})
	t.Run("no final LF", func(t *testing.T) {
		checkBadManifest(t, strings.TrimSuffix(singletonBytes, "\n"), "noncanonical manifest", "invalid_manifest")
	})
}

func checkBadManifest(t *testing.T, raw, reason, code string) {
	t.Helper()
	if _, err := decodeManifest(raw); err == nil || err.Error() != reason {
		t.Errorf("decode error %v, want %s", err, reason)
	}
	c := Catalog{}
	d := putPreimage(c, raw)
	assertUses(t, c.Uses(d, exampleRepository(), nil), []DigestUse{{EnclosingDigest: d, Class: Unknown, Reasons: ReasonSet{{code, d}: {}}}})
}

func assertUses(t *testing.T, got, want []DigestUse) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d uses, want %d", len(got), len(want))
	}
	for i, u := range want {
		if !reflect.DeepEqual(got[i], u) {
			t.Errorf("member %d got %s %v, want %s %v\n got %+v\nwant %+v", i, got[i].Class, got[i].Reasons, u.Class, u.Reasons, got[i], u)
		}
	}
}

func TestDigestUses(t *testing.T) {
	a := bothOrders(t, readExample(t))
	r := recordAt(t, a, "ADR-004")
	repo := exampleRepository()
	tools := exampleStatements()["ADR-004"]
	const statement = "adr-clause-statement-v1"
	const manifest = "adr-clause-manifest-v1"
	single := func(class UseClass, reasons ReasonSet) []DigestUse {
		return []DigestUse{{toolsDigest, toolsDigest, statement, tools, class, reasons}}
	}
	t.Run("direct", func(t *testing.T) {
		c := Catalog{toolsDigest: toolsBytes}
		assertUses(t, c.Uses(toolsDigest, repo, r), single(Exact, nil))
	})
	t.Run("normalized source", func(t *testing.T) {
		files := readExample(t)
		const path = "policy/log/004-tools.md"
		files[path] = []byte(strings.ReplaceAll(string(files[path]), "\n", "\r\n") + " \t\r\n")
		normalized := recordAt(t, bothOrders(t, files), "ADR-004")
		c := Catalog{toolsDigest: toolsBytes}
		assertUses(t, c.Uses(toolsDigest, repo, normalized), single(Exact, nil))
	})
	for name, tc := range map[string]struct {
		from, to string
		class    UseClass
		reason   string
	}{
		"source issue": {"/issues/104", "/issues/204", IdentityMismatch, "issue_mismatch"},
		"source body":  {"archive inspectors", "archive readers", Stale, "stale_region"},
	} {
		t.Run(name, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, "policy/log/004-tools.md", tc.from, tc.to)
			changed := recordAt(t, bothOrders(t, files), "ADR-004")
			c := Catalog{toolsDigest: toolsBytes}
			assertUses(t, c.Uses(toolsDigest, repo, changed), single(tc.class, ReasonSet{{tc.reason, toolsDigest}: {}}))
		})
	}
	for name, tc := range map[string]struct{ raw, digest, reason string }{
		"absent":            {"", toolsDigest, "missing_preimage"},
		"substituted":       {toolsBytes, singletonDigest, "digest_mismatch"},
		"valid replacement": {strings.Replace(toolsBytes, "repo_id=42", "repo_id=43", 1), toolsDigest, "digest_mismatch"},
		"hash mismatch":     {toolsBytes + " ", toolsDigest, "digest_mismatch"},
		"present empty":     {"", "", "invalid_statement"},
		"noncanonical":      {toolsBytes + "\n", "", "invalid_statement"},
	} {
		c := Catalog{}
		d := tc.digest
		if d == "" {
			d = putPreimage(c, tc.raw)
		} else if tc.raw != "" {
			c[d] = tc.raw
		}
		reasons := ReasonSet{{tc.reason, d}: {}}
		t.Run("envelope "+name, func(t *testing.T) {
			assertUses(t, c.Uses(d, repo, r), []DigestUse{{EnclosingDigest: d, Class: Unknown, Reasons: reasons}})
		})
		t.Run("member "+name, func(t *testing.T) {
			members := maps.Clone(c)
			batch := putManifest(members, d)
			assertUses(t, members.Uses(batch, repo, r), []DigestUse{{EnclosingDigest: batch, MemberDigest: d, Version: manifest, Class: Unknown, Reasons: reasons}})
		})
		// Resolve the two named objects independently in either position.
		// A damaged envelope must leave the opposite statement intact.
		other := tools
		other.DeclarationSHA256 = batchDigest
		good := putStatement(c, other)
		for side, pair := range map[string][2]string{"old": {d, good}, "new": {good, d}} {
			t.Run(side+" envelope "+name, func(t *testing.T) {
				for _, key := range pair {
					if key == d {
						assertUses(t, c.Uses(key, repo, r), []DigestUse{{EnclosingDigest: d, Class: Unknown, Reasons: reasons}})
					} else {
						assertUses(t, c.Uses(key, repo, r), []DigestUse{{good, good, statement, other, Competitor, ReasonSet{{"different_declaration", good}: {}}}})
					}
				}
			})
		}
	}
	t.Run("malformed batch", func(t *testing.T) {
		c := Catalog{toolsDigest: toolsBytes}
		d := putPreimage(c, singletonBytes+"\n")
		bad := []DigestUse{{EnclosingDigest: d, Class: Unknown, Reasons: ReasonSet{{"invalid_manifest", d}: {}}}}
		t.Run("old", func(t *testing.T) {
			assertUses(t, c.Uses(d, repo, r), bad)
			assertUses(t, c.Uses(toolsDigest, repo, r), single(Exact, nil))
		})
		t.Run("new", func(t *testing.T) {
			assertUses(t, c.Uses(toolsDigest, repo, r), single(Exact, nil))
			assertUses(t, c.Uses(d, repo, r), bad)
		})
	})
	t.Run("nested", func(t *testing.T) {
		c := Catalog{toolsDigest: toolsBytes, singletonDigest: singletonBytes}
		batch := putManifest(c, singletonDigest)
		assertUses(t, c.Uses(batch, repo, r), []DigestUse{{EnclosingDigest: batch, MemberDigest: singletonDigest, Version: manifest, Class: Unknown, Reasons: ReasonSet{{"invalid_statement", singletonDigest}: {}}}})
	})
	for _, tc := range []struct {
		name             string
		changed, reverse bool
	}{
		{"literal batch", false, false},
		{"literal batch reversed", false, true},
		{"changed member preserves siblings", true, false},
		{"changed member reversed", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := readExample(t)
			if tc.changed {
				replaceFile(t, files, "policy/log/clauses/004.json", `"src/**"`, `"pkg/**"`)
			}
			if tc.reverse {
				reverseIndex(t, files)
			}
			archive := loadFiles(t, files)
			c := Catalog{batchDigest: batchBytes}
			byDigest := map[string]Statement{}
			for _, s := range exampleStatements() {
				byDigest[putStatement(c, s)] = s
			}
			before := maps.Clone(c)
			for _, id := range []string{"ADR-001", "ADR-002", "ADR-003", "ADR-004"} {
				t.Run(id, func(t *testing.T) {
					var want []DigestUse
					for _, d := range strings.Fields(batchBytes)[1:] {
						s := byDigest[d]
						u := DigestUse{batchDigest, d, manifest, s, Unrelated, ReasonSet{{"other_adr", d}: {}}}
						if s.ADRID == id {
							u.Class, u.Reasons = Exact, nil
							if tc.changed && id == "ADR-004" {
								u.Class, u.Reasons = Competitor, ReasonSet{{"different_declaration", d}: {}}
							}
						}
						want = append(want, u)
					}
					assertUses(t, c.Uses(batchDigest, repo, recordAt(t, archive, id)), want)
					if !maps.Equal(c, before) {
						t.Fatal("comparison changed catalog bytes")
					}
				})
			}
		})
	}
	t.Run("pinned values", func(t *testing.T) {
		c := Catalog{toolsDigest: toolsBytes}
		pinned := *r
		pinned.Valid = false // Selector and graph findings do not decide byte equality.
		pinned.Region = []byte("different region after hashing")
		pinned.Sidecar.Raw = []byte("different file after parsing")
		got := c.Uses(toolsDigest, repo, &pinned)
		c[toolsDigest] = singletonBytes
		assertUses(t, got, single(Exact, nil))
		assertUses(t, c.Uses(toolsDigest, repo, &pinned), []DigestUse{{
			EnclosingDigest: toolsDigest, Class: Unknown, Reasons: ReasonSet{{"digest_mismatch", toolsDigest}: {}},
		}})
	})
	t.Run("all ADR digits", func(t *testing.T) {
		other := tools
		other.ADRID = "ADR-0004"
		c := Catalog{}
		d := putStatement(c, other)
		assertUses(t, c.Uses(d, repo, r), []DigestUse{{d, d, statement, other, Unrelated, ReasonSet{{"other_adr", d}: {}}}})
	})
	t.Run("missing declaration", func(t *testing.T) {
		files := readExample(t)
		delete(files, "policy/log/clauses/004.json")
		missing := recordAt(t, bothOrders(t, files), "ADR-004")
		c := Catalog{toolsDigest: toolsBytes}
		assertUses(t, c.Uses(toolsDigest, repo, missing), single(Unknown, ReasonSet{{"unknown_declaration", toolsDigest}: {}}))
	})
	t.Run("absent record", func(t *testing.T) {
		c := Catalog{toolsDigest: toolsBytes}
		assertUses(t, c.Uses(toolsDigest, repo, nil), single(Unknown, ReasonSet{{"unknown_source", toolsDigest}: {}}))
	})
	t.Run("unknown source", func(t *testing.T) {
		source := *r
		source.Source.State = Malformed
		c := Catalog{toolsDigest: toolsBytes}
		assertUses(t, c.Uses(toolsDigest, repo, &source), single(Unknown, ReasonSet{{"unknown_source", toolsDigest}: {}}))
	})
	t.Run("unknown repository", func(t *testing.T) {
		c := Catalog{toolsDigest: toolsBytes}
		assertUses(t, c.Uses(toolsDigest, Repository{}, r), single(Unknown, ReasonSet{{"unknown_repository", toolsDigest}: {}}))
	})

	t.Run("replacement", func(t *testing.T) {
		left, right := tools, tools
		left.DeclarationSHA256 = toolsDigest
		right.DeclarationSHA256 = singletonDigest
		stale, issue, foreign := tools, tools, tools
		stale.RegionSHA256 = singletonDigest
		issue.Issue += "1"
		foreign.RepoID = "43"
		other := exampleStatements()["ADR-001"]
		for side, alt := range map[string]Statement{"old": left, "new": right} {
			t.Run(side, func(t *testing.T) {
				c := Catalog{}
				var members []string
				expected := map[string]DigestUse{}
				add := func(s Statement, class UseClass, code string) {
					d := putStatement(c, s)
					members = append(members, d)
					var reasons ReasonSet
					if code != "" {
						reasons = ReasonSet{{code, d}: {}}
					}
					expected[d] = DigestUse{"", d, manifest, s, class, reasons}
				}
				add(tools, Exact, "")
				add(alt, Competitor, "different_declaration")
				add(stale, Stale, "stale_region")
				add(issue, IdentityMismatch, "issue_mismatch")
				add(foreign, IdentityMismatch, "repository_mismatch")
				add(other, Unrelated, "other_adr")
				invalid := putPreimage(c, toolsBytes+"\n")
				nested := putManifest(c, putStatement(c, alt))
				c[batchDigest] = toolsBytes
				for d, code := range map[string]string{
					singletonDigest: "missing_preimage", invalid: "invalid_statement", batchDigest: "digest_mismatch",
					nested: "invalid_statement",
				} {
					members = append(members, d)
					expected[d] = DigestUse{"", d, manifest, Statement{}, Unknown, ReasonSet{{code, d}: {}}}
				}
				batch := putManifest(c, members...)
				slices.Sort(members)
				var want []DigestUse
				for _, d := range members {
					u := expected[d]
					u.EnclosingDigest = batch
					want = append(want, u)
				}
				assertUses(t, c.Uses(batch, repo, r), want)
			})
		}
	})
	for name, modify := range map[string]func(*Repository){
		"other repo ID":  func(p *Repository) { p.RepoID = "43" },
		"other provider": func(p *Repository) { p.Provider = "gitlab" },
		"other host":     func(p *Repository) { p.Host += ":443" },
	} {
		t.Run(name, func(t *testing.T) {
			p := repo
			modify(&p)
			c := Catalog{toolsDigest: toolsBytes}
			assertUses(t, c.Uses(toolsDigest, p, r), single(IdentityMismatch, ReasonSet{{"repository_mismatch", toolsDigest}: {}}))
		})
	}
	t.Run("stale region without declaration", func(t *testing.T) {
		files := readExample(t)
		delete(files, "policy/log/clauses/004.json")
		replaceFile(t, files, "policy/log/004-tools.md", "archive inspectors", "archive readers")
		changed := recordAt(t, bothOrders(t, files), "ADR-004")
		c := Catalog{toolsDigest: toolsBytes, singletonDigest: singletonBytes}
		assertUses(t, c.Uses(singletonDigest, repo, changed), []DigestUse{{
			singletonDigest, toolsDigest, manifest, tools, Stale, ReasonSet{{"stale_region", toolsDigest}: {}},
		}})
	})
}
