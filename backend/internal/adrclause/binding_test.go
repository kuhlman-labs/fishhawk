package adrclause

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

const (
	toolsBytes = `adr-clause-statement-v1
provider=github
host=forge.example
repo_id=42
adr_id=ADR-004
issue=https://forge.example/orchard/archive/issues/104
region_sha256=be03ba72d77c73e4c0386cf3d103c83e1d30fbf055285090e6cdd3fc21074ec4
declaration_sha256=c4e077fc8f57b550a71c427e5ad4d7944666a826a7254790c5a92098db077422
`
	toolsDigest = "ae30bafb13b76ff7dfa95c6b0d62899c8cdfd88919d5557afd320b6f20cadeb6"
)

func exampleRepository() Repository { return Repository{"github", "forge.example", "42"} }

// Fixed independently of Load and the approval codec. Each caller owns its copy.
func exampleStatements() map[string]Statement {
	makeStatement := func(id, number, region, declaration string) Statement {
		return Statement{BindingKey{exampleRepository(), id, "https://forge.example/orchard/archive/issues/" + number, region}, declaration}
	}
	return map[string]Statement{
		"ADR-001": makeStatement("ADR-001", "101", "7a189d1b6c38667f5a732d1c70c81c05d92ec609701f983425094855ef769afa", "52ab4077fe411b6785cb12d554b220c5af4e645b89de936b4f3b53d0c79c946c"),
		"ADR-002": makeStatement("ADR-002", "102", "59b167890a3e452c8216b294e16108aad914c988499493671ed1e3b0225b9ec6", "1bac925c5a2e896dbbd19c638ac2de160065a223f113d1007db84566520ff833"),
		"ADR-003": makeStatement("ADR-003", "103", "29823ef7f96c375cbf3b2f334633fe82c02ccd65c5216e381ee10b8e481eb955", "2c1efdd6857be1e1dfa625869ca4f90b011db31d1f8442ff8054e3e16d0f5250"),
		"ADR-004": makeStatement("ADR-004", "104", "be03ba72d77c73e4c0386cf3d103c83e1d30fbf055285090e6cdd3fc21074ec4", "c4e077fc8f57b550a71c427e5ad4d7944666a826a7254790c5a92098db077422"),
	}
}

func putPreimage(c Catalog, raw string) string {
	d := fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))
	c[d] = raw
	return d
}

func putStatement(c Catalog, s Statement) string {
	return putPreimage(c, "adr-clause-statement-v1\nprovider="+s.Provider+"\nhost="+s.Host+
		"\nrepo_id="+s.RepoID+"\nadr_id="+s.ADRID+"\nissue="+s.Issue+
		"\nregion_sha256="+s.RegionSHA256+"\ndeclaration_sha256="+s.DeclarationSHA256+"\n")
}

func checkVector(t *testing.T, raw, digest string) {
	t.Helper()
	doc := string(readRepoFile(t, "docs/spec/adr-clause-approval-v1.md"))
	if putPreimage(Catalog{}, raw) != digest || !strings.Contains(doc, "\n```text\n"+raw+"```") || !strings.Contains(doc, "`"+digest+"`") {
		t.Fatalf("check vector %s in docs/spec/adr-clause-approval-v1.md and its links in docs/spec/README.md", digest)
	}
}

func TestStatementBytes(t *testing.T) {
	tools := exampleStatements()["ADR-004"]
	t.Run("literal", func(t *testing.T) {
		checkVector(t, toolsBytes, toolsDigest)
		if got, err := encodeStatement(tools); err != nil || got != toolsBytes {
			t.Errorf("encoded %q, %v", got, err)
		}
		if got, err := decodeStatement(toolsBytes); err != nil || got != tools {
			t.Errorf("decoded %+v, %v", got, err)
		}
	})
	for name, change := range map[string]func(*Statement){
		"provider syntax": func(s *Statement) { s.Provider = "forge_2-x" },
		"provider":        func(s *Statement) { s.Provider = "gitlab" },
		"host": func(s *Statement) {
			s.Host = "other.example"
			s.Issue = strings.Replace(s.Issue, tools.Host, s.Host, 1)
		},
		"IPv6":                func(s *Statement) { s.Host = "[::1]:8443"; s.Issue = "https://[::1]:8443/a/b/issues/1" },
		"host and port":       func(s *Statement) { s.Host += ":8443"; s.Issue = strings.Replace(s.Issue, tools.Host, s.Host, 1) },
		"first port":          func(s *Statement) { s.Host += ":1"; s.Issue = "https://forge.example:1/a/b/issues/1" },
		"last port":           func(s *Statement) { s.Host += ":65535"; s.Issue = "https://forge.example:65535/a/b/issues/1" },
		"repository":          func(s *Statement) { s.RepoID = "43" },
		"all ADR digits":      func(s *Statement) { s.ADRID = "ADR-0004" },
		"single path segment": func(s *Statement) { s.Issue = "https://forge.example/project/issues/1" },
		"issue":               func(s *Statement) { s.Issue += "0" },
		"region":              func(s *Statement) { s.RegionSHA256 = toolsDigest },
		"declaration":         func(s *Statement) { s.DeclarationSHA256 = toolsDigest },
	} {
		t.Run(name, func(t *testing.T) {
			s := tools
			change(&s)
			c := Catalog{}
			d := putStatement(c, s)
			got, err := encodeStatement(s)
			if err != nil || got != c[d] || d == toolsDigest {
				t.Fatalf("binding collision or wrong encoding %q, %v", got, err)
			}
			if decoded, err := decodeStatement(c[d]); err != nil || decoded != s {
				t.Fatalf("lost binding %+v, %v", decoded, err)
			}
		})
	}

	for name, tc := range map[string]struct{ from, to, reason string }{
		"BOM":           {"adr-clause", "\ufeffadr-clause", "noncanonical statement"},
		"version":       {"-v1", "-v2", "noncanonical statement"},
		"delimiter":     {"provider=", "provider:", "invalid provider"},
		"unknown key":   {"repo_id", "repo_ID", "noncanonical statement"},
		"duplicate key": {"host=", "provider=", "noncanonical statement"},
		"order": {"region_sha256=" + tools.RegionSHA256 + "\ndeclaration_sha256=" + tools.DeclarationSHA256,
			"declaration_sha256=" + tools.DeclarationSHA256 + "\nregion_sha256=" + tools.RegionSHA256, "noncanonical statement"},
		"missing field": {"provider=github\n", "", "statement line count"},
		"extra field":   {"-v1", "-v1\nprovider=github", "statement line count"},
		"missing LF":    {tools.DeclarationSHA256 + "\n", tools.DeclarationSHA256, "statement line count"},
		"extra LF":      {tools.DeclarationSHA256 + "\n", tools.DeclarationSHA256 + "\n\n", "statement line count"},
		"CRLF":          {"-v1\n", "-v1\r\n", "noncanonical statement"},
		"key padding":   {"host=", " host=", "noncanonical statement"},
		"trailing data": {tools.DeclarationSHA256 + "\n", tools.DeclarationSHA256 + "\nextra", "noncanonical statement"},
	} {
		t.Run(name, func(t *testing.T) {
			raw := strings.Replace(toolsBytes, tc.from, tc.to, 1)
			checkBadStatement(t, raw, tc.reason)
		})
	}
	// Keep even malformed authorities identical on both sides of the binding.
	host := func(value string) func(*Statement) {
		return func(s *Statement) {
			s.Host = value
			s.Issue = "https://" + value + "/a/b/issues/1"
		}
	}
	for name, tc := range map[string]struct {
		change func(*Statement)
		field  string
	}{
		"empty provider":       {func(s *Statement) { s.Provider = "" }, "provider"},
		"provider case":        {func(s *Statement) { s.Provider = "GitHub" }, "provider"},
		"provider punctuation": {func(s *Statement) { s.Provider = "git.hub" }, "provider"},
		"provider digit":       {func(s *Statement) { s.Provider = "1forge" }, "provider"},
		"padding":              {func(s *Statement) { s.Provider += " " }, "provider"},
		"multiline":            {func(s *Statement) { s.Provider += "\n" }, "provider"},
		"empty host":           {host(""), "host"},
		"port without host":    {host(":443"), "host"},
		"host whitespace":      {host(tools.Host + "\u2028"), "host"},
		"host non UTF8":        {host(tools.Host + "\xff"), "host"},
		"host path":            {host(tools.Host + "/bad"), "host"},
		"host credentials":     {host("user@" + tools.Host), "host"},
		"empty port":           {host(tools.Host + ":"), "host"},
		"bad host":             {host("bad:port:443"), "host"},
		"bad IPv6":             {host("[bad]"), "host"},
		"zero port":            {host(tools.Host + ":0"), "host"},
		"padded port":          {host(tools.Host + ":0443"), "host"},
		"invalid port":         {host(tools.Host + ":65536"), "host"},
		"zero":                 {func(s *Statement) { s.RepoID = "0" }, "repo_id"},
		"leading zero":         {func(s *Statement) { s.RepoID = "042" }, "repo_id"},
		"signed":               {func(s *Statement) { s.RepoID = "+42" }, "repo_id"},
		"nonnumeric":           {func(s *Statement) { s.RepoID = "4x" }, "repo_id"},
		"short ADR":            {func(s *Statement) { s.ADRID = "ADR-04" }, "adr_id"},
		"ADR case":             {func(s *Statement) { s.ADRID = "adr-004" }, "adr_id"},
		"issue host conflict":  {func(s *Statement) { s.Issue = "https://other.example/a/b/issues/104" }, "issue"},
		"issue host suffix":    {func(s *Statement) { s.Issue = "https://forge.example.net/a/b/issues/104" }, "issue"},
		"issue port conflict":  {func(s *Statement) { s.Host += ":443" }, "issue"},
		"issue relative":       {func(s *Statement) { s.Issue = "/a/b/issues/1" }, "issue"},
		"empty segment":        {func(s *Statement) { s.Issue = "https://forge.example/a//b/issues/1" }, "issue"},
		"issue scheme":         {func(s *Statement) { s.Issue = "http://forge.example/a/b/issues/104" }, "issue"},
		"issue user":           {func(s *Statement) { s.Issue = "https://user@forge.example/a/b/issues/104" }, "issue"},
		"issue number":         {func(s *Statement) { s.Issue = "https://forge.example/a/b/issues/0" }, "issue"},
		"padded issue":         {func(s *Statement) { s.Issue = "https://forge.example/a/b/issues/01" }, "issue"},
		"missing repository":   {func(s *Statement) { s.Issue = "https://forge.example/issues/1" }, "issue"},
		"issue escape":         {func(s *Statement) { s.Issue = "https://forge.example/a/%xx/issues/1" }, "issue"},
		"issue line separator": {func(s *Statement) { s.Issue = "https://forge.example/a/\u2028/issues/1" }, "issue"},
		"embedded query":       {func(s *Statement) { s.Issue = "https://forge.example/orchard/archive?/issues/104" }, "issue"},
		"embedded fragment":    {func(s *Statement) { s.Issue = "https://forge.example/orchard/archive#/issues/104" }, "issue"},
		"bare query":           {func(s *Statement) { s.Issue += "?" }, "issue"},
		"bare fragment":        {func(s *Statement) { s.Issue += "#" }, "issue"},
		"issue query":          {func(s *Statement) { s.Issue += "?x" }, "issue"},
		"issue fragment":       {func(s *Statement) { s.Issue += "#x" }, "issue"},
		"bad UTF8":             {func(s *Statement) { s.Issue = "https://forge.example/a/\xff/issues/1" }, "issue"},
		"issue space":          {func(s *Statement) { s.Issue = "https://forge.example/a b/issues/1" }, "issue"},
		"issue host case":      {func(s *Statement) { s.Issue = "https://Forge.example/a/b/issues/1" }, "issue"},
		"upper region":         {func(s *Statement) { s.RegionSHA256 = strings.ToUpper(s.RegionSHA256) }, "region_sha256"},
		"short region":         {func(s *Statement) { s.RegionSHA256 = s.RegionSHA256[1:] }, "region_sha256"},
		"nonhex region":        {func(s *Statement) { s.RegionSHA256 = "g" + s.RegionSHA256[1:] }, "region_sha256"},
		"short declaration":    {func(s *Statement) { s.DeclarationSHA256 = s.DeclarationSHA256[1:] }, "declaration_sha256"},
		"nonhex declaration":   {func(s *Statement) { s.DeclarationSHA256 = "g" + s.DeclarationSHA256[1:] }, "declaration_sha256"},
		"upper declaration":    {func(s *Statement) { s.DeclarationSHA256 = strings.ToUpper(s.DeclarationSHA256) }, "declaration_sha256"},
	} {
		t.Run(name, func(t *testing.T) {
			s := tools
			tc.change(&s)
			want := "invalid " + tc.field
			if _, err := encodeStatement(s); err == nil || err.Error() != want {
				t.Errorf("encode error %v, want %s", err, want)
			}
			c := Catalog{}
			d := putStatement(c, s)
			if name == "multiline" {
				want = "statement line count"
			}
			checkBadStatement(t, c[d], want)
		})
	}
	for name, tc := range map[string]struct{ from, to string }{
		"whitespace":          {"{\n", "{ \n"},
		"empty relationships": {`"relationships": []`, `"relationships": [{"id":"ADR-004.link","kind":"incorporates","from":"ADR-004.inspect","to":"ADR-001.store"}]`},
		"exclusion":           {`"src/**"`, `"pkg/**"`},
		"ordering": {`"relationships": [],
  "exclusions": ["src/**"]`, `"exclusions": ["src/**"],
  "relationships": []`},
	} {
		t.Run(name, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, "policy/log/clauses/004.json", tc.from, tc.to)
			changed := recordAt(t, bothOrders(t, files), "ADR-004")
			c := Catalog{toolsDigest: toolsBytes}
			assertUses(t, c.Uses(toolsDigest, exampleRepository(), changed), []DigestUse{{
				toolsDigest, toolsDigest, "adr-clause-statement-v1", tools, Competitor, ReasonSet{{"different_declaration", toolsDigest}: {}},
			}})
			if string(changed.Declaration.Raw) != string(files["policy/log/clauses/004.json"]) {
				t.Fatal("comparison changed declaration bytes")
			}
		})
	}
}

func checkBadStatement(t *testing.T, raw, want string) {
	t.Helper()
	if _, err := decodeStatement(raw); err == nil || err.Error() != want {
		t.Errorf("decode error %v, want %s", err, want)
	}
	c := Catalog{}
	d := putPreimage(c, raw)
	assertUses(t, c.Uses(d, exampleRepository(), nil), []DigestUse{{EnclosingDigest: d, Class: Unknown, Reasons: ReasonSet{{"invalid_statement", d}: {}}}})
}
