package adrratify

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var pkgSrcDir = mustGetwd()

func mustGetwd() string {
	dir, err := os.Getwd()
	if err != nil {
		panic(fmt.Sprintf("pkgSrcDir: os.Getwd: %v", err))
	}
	return dir
}

func statementFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(pkgSrcDir, path))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

const statementSpec = "../../../docs/spec/adr-ratification-statement-v2.md"

func vector(t *testing.T, name string) string {
	t.Helper()
	return statementFile(t, "testdata/statement-v2-"+name+".txt")
}

// Independent of Parse, Canonical and their field order.
func ordinaryStatement() Statement {
	return Statement{
		Account:         "3f2a6c1e-8b4d-4e7a-9c5f-1d2e3f4a5b6c",
		Forge:           "github:github.com",
		ForgeRepoID:     "123456789",
		Repo:            "octo-example/decisions",
		Issue:           "4242",
		ADR:             "ADR-999",
		Verdict:         "accept",
		Subject:         "github:octo-approver",
		SubjectID:       "583231",
		ApprovalsSHA256: "01ba4719c80b6fe911b091a7c05124b64eeece964e09c058ef8f9805daca546b",
		BaseBodySHA256:  "911169ddaaf146aff539f58c26c489af3b892dff0fe283c1c264c65ae5aa59a2",
		FinalBodySHA256: "12df02156625bc3e04c2cfcb5460807a07fd50199a41abf30aa1bf78abd444fe",
		Date:            "2026-12-13",
		Nonce:           "Zm9yZ2UtdmVyaWZpZWQtcmF0aWZpY2F0aW9u",
		Expires:         "2026-12-13T14:15:00Z",
	}
}

func editorialStatement() Statement {
	prior := "9f2e813b5986f8c130d12544d87c621a1d0c12ecb5ab0120c88f448e4e36ab2d"
	return Statement{
		Account:              "0b9c8d7e-6f5a-4b3c-8d2e-1f0a9b8c7d6e",
		Forge:                "gitlab:gitlab.example.com",
		ForgeRepoID:          "4711",
		Repo:                 "platform/governance/adrs",
		Issue:                "17",
		ADR:                  "ADR-999",
		Verdict:              "accept",
		Subject:              "gitlab:jdoe",
		SubjectID:            "4096",
		ApprovalsSHA256:      "01ba4719c80b6fe911b091a7c05124b64eeece964e09c058ef8f9805daca546b",
		BaseBodySHA256:       "770423513bd0765c18e500000baec91976bcd8267a245437b32572665c6ac370",
		FinalBodySHA256:      "770423513bd0765c18e500000baec91976bcd8267a245437b32572665c6ac370",
		PriorFinalBodySHA256: &prior,
		Date:                 "2026-12-13",
		Nonce:                "ZWRpdG9yaWFsLXBhc3M=",
		Expires:              "2026-12-13T14:15:00.5+00:00",
	}
}

func TestCanonical_Vectors(t *testing.T) {
	for name, s := range map[string]Statement{"ordinary": ordinaryStatement(), "editorial": editorialStatement()} {
		t.Run(name, func(t *testing.T) {
			want := vector(t, name)
			got, err := s.Canonical()
			if err != nil || string(got) != want {
				t.Errorf("Canonical differs from %s vector: err=%v\ngot %q\nwant %q", name, err, got, want)
			}
		})
	}
}

func TestParse_RoundTrip(t *testing.T) {
	for name, want := range map[string]Statement{"ordinary": ordinaryStatement(), "editorial": editorialStatement()} {
		t.Run(name, func(t *testing.T) {
			raw := vector(t, name)
			got, err := Parse([]byte(raw))
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("Parse = %+v, %v, want %+v", got, err, want)
			}
			encoded, err := got.Canonical()
			if err != nil || string(encoded) != raw {
				t.Errorf("round trip changed %s: %q, %v", name, encoded, err)
			}
		})
	}
}

func TestSpecExamplesMatchVectors(t *testing.T) {
	doc := statementFile(t, statementSpec)
	for _, name := range []string{"ordinary", "editorial"} {
		if strings.Count(doc, "```text\n"+vector(t, name)+"```\n") != 1 {
			t.Errorf("update %s and statement-v2-%s.txt together", statementSpec, name)
		}
	}
}

func TestSpecQuotesItem6(t *testing.T) {
	const digest = "2e70af64fdbe643958d7385b05529bc3dfc5a2fd17b3131325f83fba535eb710"
	_, block, _ := strings.Cut(statementFile(t, statementSpec), "```text\n")
	quote, _, _ := strings.Cut(block, "\n```")
	got := fmt.Sprintf("%x", sha256.Sum256([]byte(quote)))
	if len(quote) != 664 || got != digest {
		t.Errorf("%s: ADR-169 item 6 differs from #6353: %d bytes, SHA-256 %s", statementSpec, len(quote), got)
	}
}

func TestParse_RefusesLegacyV1(t *testing.T) {
	v1 := strings.Replace(vector(t, "ordinary"), " v2\n", " v1\n", 1)
	_, repo, _ := strings.Cut(v1, "\nrepo: ")
	layout := "fishhawk-adr-ratification v1\nrepo: " + strings.Replace(repo, "subject_id: 583231\n", "", 1)
	for name, raw := range map[string]string{"D2": layout, "header-only": v1} {
		t.Run(name, func(t *testing.T) {
			requireLegacy(t, raw)
		})
	}
}

func TestParse_RefusesUnknownHeader(t *testing.T) {
	requireLegacy(t, strings.Replace(vector(t, "ordinary"), " v2\n", " v3\n", 1))
	requireLegacy(t, "unknown\r\n")
	requireLegacy(t, "")
}

func requireLegacy(t *testing.T, raw string) {
	t.Helper()
	if s, err := Parse([]byte(raw)); !errors.Is(err, ErrLegacyStatement) || s != (Statement{}) {
		t.Errorf("want ErrLegacyStatement and zero statement, got %v, %+v", err, s)
	}
}

func requireParseError(t *testing.T, raw string, want FieldError) {
	t.Helper()
	s, err := Parse([]byte(raw))
	var got *FieldError
	if !errors.As(err, &got) || *got != want || s != (Statement{}) {
		t.Errorf("Parse: want %v and zero statement, got %v, %+v", &want, err, s)
	}
}

func TestParse_FieldOrderAndPresence(t *testing.T) {
	raw := vector(t, "ordinary")
	edit := func(old, replacement string) string { return strings.Replace(raw, old, replacement, 1) }
	const issue = "issue: 4242\n"
	const adr = "adr: ADR-999\n"
	editorial := vector(t, "editorial")
	prior := "prior_final_body_sha256: " + *editorialStatement().PriorFinalBodySHA256 + "\n"
	const date = "date: 2026-12-13\n"
	for _, tc := range []struct{ name, input, field, reason string }{
		{"missing", edit(issue, ""), "issue", "expected_field"},
		{"missing-last", edit("expires: 2026-12-13T14:15:00Z\n", ""), "expires", "missing_line_or_lf"},
		{"duplicate", edit(issue, issue+issue), "adr", "expected_field"},
		{"duplicate-prior", strings.Replace(editorial, prior, prior+prior, 1), "date", "expected_field"},
		{"misplaced-prior", strings.Replace(editorial, prior+date, date+prior, 1), "nonce", "expected_field"},
		{"reordered", edit(issue+adr, adr+issue), "issue", "expected_field"},
		{"renamed", edit("issue:", "number:"), "issue", "expected_field"},
		{"no-space", edit("issue: ", "issue:"), "issue", "expected_field"},
		{"double-space", edit("issue: ", "issue:  "), "issue", "expected_field"},
		{"blank", edit(issue, "\n"+issue), "issue", "expected_field"},
		{"extra", raw + issue, "statement", "extra_line"},
		{"CRLF", strings.ReplaceAll(raw, "\n", "\r\n"), "statement", "carriage_return"},
		{"no-final-lf", strings.TrimSuffix(raw, "\n"), "expires", "missing_line_or_lf"},
		{"two-final-lfs", raw + "\n", "statement", "extra_line"},
		{"layout-before-values", edit(issue, "issue: 0\n") + adr, "statement", "extra_line"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireParseError(t, tc.input, FieldError{tc.field, tc.reason})
		})
	}
}

// Change a literal struct and the corresponding wire bytes independently.
// Never ask the encoder to construct bad input for the parser.
func refuseValue(t *testing.T, field, value, reason string) {
	t.Helper()
	s, name := ordinaryStatement(), "ordinary"
	if field == "prior_final_body_sha256" || field == "gitlab_repo" {
		s, name = editorialStatement(), "editorial"
		if field == "gitlab_repo" {
			field = "repo"
		}
	}
	target := map[string]*string{
		"account": &s.Account, "forge": &s.Forge, "forge_repo_id": &s.ForgeRepoID,
		"repo": &s.Repo, "issue": &s.Issue, "adr": &s.ADR, "verdict": &s.Verdict,
		"subject": &s.Subject, "subject_id": &s.SubjectID, "approvals_sha256": &s.ApprovalsSHA256,
		"base_body_sha256": &s.BaseBodySHA256, "final_body_sha256": &s.FinalBodySHA256,
		"prior_final_body_sha256": s.PriorFinalBodySHA256, "date": &s.Date,
		"nonce": &s.Nonce, "expires": &s.Expires,
	}[field]
	raw := strings.Replace(vector(t, name), field+": "+*target+"\n", field+": "+value+"\n", 1)
	*target = value
	want := FieldError{field, reason}
	requireCanonicalError(t, s, want)
	switch {
	case strings.Contains(value, "\n"):
		want = FieldError{"subject_id", "expected_field"}
	case strings.Contains(value, "\r"):
		want = FieldError{"statement", "carriage_return"}
	}
	requireParseError(t, raw, want)
}

func requireCanonicalError(t *testing.T, s Statement, want FieldError) {
	t.Helper()
	data, err := s.Canonical()
	var got *FieldError
	if !errors.As(err, &got) || *got != want || data != nil {
		t.Errorf("Canonical: want %v, got %v and %d bytes: %q", &want, err, len(data), data)
	}
}

func TestValues(t *testing.T) {
	for _, field := range []string{"account", "forge", "forge_repo_id", "repo", "issue", "adr",
		"verdict", "subject", "subject_id", "approvals_sha256", "base_body_sha256",
		"final_body_sha256", "prior_final_body_sha256", "date", "nonce", "expires"} {
		t.Run("empty-"+field, func(t *testing.T) { refuseValue(t, field, "", "empty") })
	}
	for _, field := range []string{"forge_repo_id", "issue", "subject_id"} {
		for _, value := range []string{"0", "-1", "+1", "01", "1a", "１２"} {
			t.Run(field+"-"+value, func(t *testing.T) { refuseValue(t, field, value, "invalid_decimal") })
		}
	}
	for _, field := range []string{"approvals_sha256", "base_body_sha256", "final_body_sha256", "prior_final_body_sha256"} {
		for name, value := range map[string]string{"short": strings.Repeat("a", 63), "long": strings.Repeat("0", 65),
			"uppercase": strings.Repeat("F", 64), "nonhex": strings.Repeat("g", 64)} {
			t.Run(field+"-"+name, func(t *testing.T) { refuseValue(t, field, value, "invalid_digest") })
		}
	}
	for _, tc := range []struct{ name, field, value, reason string }{
		{"uppercase", "account", "3F2A6C1E-8B4D-4E7A-9C5F-1D2E3F4A5B6C", "invalid_uuid"},
		{"unhyphenated", "account", "3f2a6c1e8b4d4e7a9c5f1d2e3f4a5b6c", "invalid_uuid"},
		{"nil-uuid", "account", "00000000-0000-0000-0000-000000000000", "invalid_uuid"},
		{"provider", "forge", "other:github.com", "invalid_provider"},
		{"no-colon", "forge", "github", "invalid_provider"},
		{"no-owner", "repo", "project", "invalid_depth"},
		{"gitlab-depth", "gitlab_repo", "project", "invalid_depth"},
		{"github-depth", "repo", "o/g/p", "invalid_depth"},
		{"empty-segment", "gitlab_repo", "o//p", "invalid_segment"},
		{"leading-slash", "repo", "/p", "invalid_segment"},
		{"trailing-slash", "repo", "o/", "invalid_segment"},
		{"single-dot", "repo", "./p", "invalid_segment"},
		{"dot-segment", "repo", "kuhlman-labs/..", "invalid_segment"},
		{"short-adr", "adr", "ADR-12", "invalid_adr"},
		{"adr-prefix", "adr", "adr-999", "invalid_adr"},
		{"nonnumeric-adr", "adr", "ADR-99x", "invalid_adr"},
		{"unicode-adr", "adr", "ADR-１２３", "invalid_adr"},
		{"verdict", "verdict", "Accept", "invalid_verdict"},
		{"foreign", "subject", "gitlab:jdoe", "invalid_subject"},
		{"bare", "subject", "octocat", "invalid_subject"},
		{"empty-login", "subject", "github:", "invalid_subject"},
		{"calendar", "date", "2026-02-29", "invalid_date"},
		{"year-zero", "date", "0000-01-01", "invalid_date"},
		{"unpadded", "date", "2026-1-05", "invalid_date"},
		{"alphabet", "nonce", "+/8=", "invalid_nonce"},
		{"length", "nonce", "A", "invalid_nonce"},
		{"padding", "nonce", "Zg=", "invalid_nonce"},
		{"pad-bits", "nonce", "Zh==", "invalid_nonce"},
		{"time", "expires", "2026-12-13T24:15:00Z", "invalid_expiry"},
		{"bad-day", "expires", "2026-02-30T14:15:00Z", "invalid_expiry"},
		{"hour", "expires", "2026-12-13T4:15:00Z", "invalid_expiry"},
		{"comma", "expires", "2026-12-13T14:15:00,1Z", "invalid_expiry"},
		{"no-zone", "expires", "2026-12-13T14:15:00", "invalid_expiry"},
		{"offset", "expires", "2026-12-13T14:15:00+00:01", "invalid_expiry"},
		{"negative-zero", "expires", "2026-12-13T14:15:00-00:00", "invalid_expiry"},
	} {
		t.Run(tc.name, func(t *testing.T) { refuseValue(t, tc.field, tc.value, tc.reason) })
	}
}

// Even if both prefixes agree, an unsupported provider must fail on forge.
func TestValues_UnknownProvider(t *testing.T) {
	s := ordinaryStatement()
	s.Forge, s.Subject = "other:github.com", "other:octo-approver"
	want := FieldError{"forge", "invalid_provider"}
	requireCanonicalError(t, s, want)
	requireParseError(t, strings.ReplaceAll(vector(t, "ordinary"), "github:", "other:"), want)
}

func TestValues_IssuerSpellings(t *testing.T) {
	for _, nonce := range []string{"Zg", "Zg==", "-_8", "-_8="} {
		s := ordinaryStatement()
		s.SubjectID = "18446744073709551616"
		s.ADR, s.Verdict, s.Subject = "ADR-1000", "reject", "github:Zoë"
		s.Date, s.Nonce, s.Expires = "2028-02-29", nonce, "2028-02-29T09:00:00.12345678901200+00:00"
		data, err := s.Canonical()
		if err != nil {
			t.Fatal(err)
		}
		if got, err := Parse(data); err != nil || got != s {
			t.Errorf("issuer spelling changed: got %+v, %v, want %+v", got, err, s)
		}
	}
}

func TestValues_ForgeHostSubset(t *testing.T) {
	for _, host := range []string{"github.com", "gitlab.example.com", "ghe-1.corp.example", "a", "1.a1"} {
		s := ordinaryStatement()
		s.Forge = "github:" + host
		data, err := s.Canonical()
		if err != nil || !strings.Contains(string(data), "\nforge: github:"+host+"\n") {
			t.Errorf("host %q changed or refused: %q, %v", host, data, err)
		}
	}
	for _, host := range []string{"", "GitHub.com", "github.com:443", "github.example.com:8443",
		"https://github.com", "github.com/path", "octo@github.com", ".github.com", "github..com",
		"github.com.", "-github.com", "github-.com", "127.0.0.1", "[::1]", "name.123", "gît.example", "git_hub.com"} {
		t.Run("host-"+host, func(t *testing.T) { refuseValue(t, "forge", "github:"+host, "unsupported_forge_host") })
	}
}

func TestParse_UnsafeInput(t *testing.T) {
	for _, tc := range []struct{ name, value, reason string }{
		{"invalid-utf8", "\xff", "invalid_utf8"}, {"comment", "<!--", "comment"},
		{"space", " ", "whitespace"}, {"tab", "\t", "whitespace"}, {"lf", "\n", "whitespace"},
		{"cr", "\r", "whitespace"}, {"nbsp", "\u00a0", "whitespace"}, {"nel", "\u0085", "whitespace"},
		{"line", "\u2028", "whitespace"}, {"paragraph", "\u2029", "whitespace"},
		{"non-whitespace-control", "\u0001", "unsafe_rune"}, {"del", "\u007f", "unsafe_rune"},
		{"format", "\u200b", "unsafe_rune"}, {"bidi", "\u202e", "unsafe_rune"},
		{"bom", "\ufeff", "unsafe_rune"}, {"tag", "\U000e0041", "unsafe_rune"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refuseValue(t, "subject", "github:a"+tc.value+"b", tc.reason)
			if tc.name == "non-whitespace-control" {
				refuseValue(t, "repo", "a\x01b/project", tc.reason)
			}
		})
	}
}

func TestUnsafeRune(t *testing.T) {
	for _, tc := range []struct {
		r                 rune
		single, multiline bool
	}{
		{'\n', true, false}, {'\t', true, false}, {'\r', true, true},
		{'\x00', true, true}, {'\u200b', true, true}, {'\u2028', true, true},
		{'\u2029', true, true}, {'a', false, false}, {'\u00a0', false, false},
	} {
		if unsafeRune(tc.r, false) != tc.single || unsafeRune(tc.r, true) != tc.multiline {
			t.Errorf("unsafeRune(%U): want single=%t multiline=%t", tc.r, tc.single, tc.multiline)
		}
	}
}

func TestEditorial(t *testing.T) {
	s := editorialStatement()
	if !s.Editorial() {
		t.Error("valid prior must select editorial")
	}
	s.PriorFinalBodySHA256 = nil
	if s.Editorial() {
		t.Error("equal hashes without prior must be ordinary")
	}
	data, err := s.Canonical()
	if err != nil || strings.Contains(string(data), "prior_final_body_sha256") {
		t.Errorf("ordinary equal hashes: %q, %v", data, err)
	}
	s.PriorFinalBodySHA256 = new(string)
	if !s.Editorial() {
		t.Error("present-empty prior must select editorial and fail validation")
	}
	refuseValue(t, "prior_final_body_sha256", "", "empty")
	s = editorialStatement()
	raw := strings.Replace(vector(t, "editorial"), "final_body_sha256: "+s.FinalBodySHA256,
		"final_body_sha256: "+ordinaryStatement().FinalBodySHA256, 1)
	s.FinalBodySHA256 = ordinaryStatement().FinalBodySHA256
	want := FieldError{"prior_final_body_sha256", "editorial_hash_mismatch"}
	requireCanonicalError(t, s, want)
	requireParseError(t, raw, want)
}
