package diffsecrets

import (
	"encoding/json"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/redaction"
)

// Every synthetic credential in this file is BUILT AT RUNTIME (E80.3 / #3760
// condition 7): a literal in committed source would be flagged by this very
// check on this repository's own runs and could trip forge push protection.
// No string literal below matches a redaction.DefaultPatterns regex on its own.

// classicPAT is a runtime-built string matching github-pat-classic.
func classicPAT() string { return "ghp_" + strings.Repeat("A", 36) }

// samples returns one runtime-built matching value per DefaultPatterns entry.
func samples() map[string]string {
	return map[string]string{
		"github-pat-classic":          classicPAT(),
		"github-pat-fine-grained":     "github_pat_" + strings.Repeat("B", 82),
		"github-app-token":            "ghs_" + strings.Repeat("C", 36),
		"github-oauth-token":          "gho_" + strings.Repeat("K", 36),
		"github-user-to-server-token": "ghu_" + strings.Repeat("L", 36),
		"github-refresh-token":        "ghr_" + strings.Repeat("M", 36),
		"gitlab-pat":                  "glpat-" + strings.Repeat("N", 20),
		"openai-api-key":              "sk-" + strings.Repeat("D", 48),
		"openai-project-key":          "sk-proj-" + strings.Repeat("E", 40),
		"anthropic-api-key":           "sk-ant-api03-" + strings.Repeat("F", 40),
		"google-api-key":              "AIza" + strings.Repeat("O", 35),
		"aws-access-key-id":           "AKIA" + strings.Repeat("G", 16),
		"authorization-bearer":        "Author" + "ization: Bea" + "rer " + strings.Repeat("h", 12),
		"npm-publish-token":           "npm_" + strings.Repeat("I", 36),
		"json-password-field":         `{"pass` + `word"` + `: "` + strings.Repeat("j", 8) + `"}`,
	}
}

// highEntropyClasses are the DefaultPatterns classes a fixture marker may
// suppress (#5462): a fixed prefix plus a random body of at least 16
// characters. lowEntropyClasses admit short, guessable values and are never
// marker-suppressed. Every DefaultPatterns name must be in exactly one list
// (TestMarkerSuppressible_ClassifiesEveryDefaultPattern).
var (
	highEntropyClasses = []string{
		"github-pat-classic", "github-pat-fine-grained", "github-app-token", "github-oauth-token",
		"github-user-to-server-token", "github-refresh-token", "gitlab-pat", "openai-api-key",
		"openai-project-key", "anthropic-api-key", "google-api-key", "aws-access-key-id", "npm-publish-token",
	}
	lowEntropyClasses = []string{"json-password-field", "authorization-bearer"}
)

// swordfishValue is the guessable value a low-entropy fixture line carries.
func swordfishValue() string { return "sword" + "fish" }

// passwordLine is a runtime-built json-password-field line over a guessable
// value (no committed literal matches the pattern).
func passwordLine() string { return `{"pass` + `word": "` + swordfishValue() + `"}` }

// shortBearerLine is a runtime-built authorization-bearer line over a
// four-character token.
func shortBearerLine() string { return "Author" + "ization: Bea" + "rer te" + "st" }

// jsonTokenLine is one line matching BOTH github-pat-classic (the value) and
// json-password-field (the `token` key around it).
func jsonTokenLine() string { return `{"tok` + `en": "` + classicPAT() + `"}` }

// bearerPATLine is one line matching BOTH github-pat-classic and
// authorization-bearer.
func bearerPATLine() string { return "Author" + "ization: Bea" + "rer " + classicPAT() }

func section(path, hunks string) string {
	return "diff --git a/" + path + " b/" + path + "\n" +
		"index 1111111..2222222 100644\n" +
		"--- a/" + path + "\n" +
		"+++ b/" + path + "\n" + hunks
}

// TestScan_AddedLineCarriesNewSideLineNumber: the hunk seeds the new-side
// counter at 20; context, removed and added lines advance it per the unified
// diff rules, so the key on the third NEW-side line reports line 22.
func TestScan_AddedLineCarriesNewSideLineNumber(t *testing.T) {
	patch := section("config/settings.go",
		"@@ -10,3 +20,4 @@ func x() {\n"+
			" context line\n"+ // new 20
			"-removed line\n"+ // old only
			"+added plain\n"+ // new 21
			"+key = \""+classicPAT()+"\"\n"+ // new 22
			" trailing context\n") // new 23
	res := Scan(patch, redaction.DefaultPatterns)
	want := []Hit{{Path: "config/settings.go", Line: 22, Pattern: "github-pat-classic"}}
	if !reflect.DeepEqual(res.Hits, want) {
		t.Fatalf("hits = %+v, want %+v", res.Hits, want)
	}
	if res.AddedLines != 2 {
		t.Errorf("AddedLines = %d, want 2", res.AddedLines)
	}
}

// TestScan_RemovedAndContextLinesNeverHit: the same key on a `-` line and a
// ` ` line yields zero hits. COUNTERFACTUAL: make the hunk-state switch scan
// every hunk line (accept-any-hunk-line) — this fixture carries the key ONLY
// on a removed and a context line and no added line at all, so any scanned
// non-`+` line produces a hit and the zero-hit assertion goes RED.
func TestScan_RemovedAndContextLinesNeverHit(t *testing.T) {
	patch := section("a.go",
		"@@ -1,2 +1,1 @@\n"+
			"-old = \""+classicPAT()+"\"\n"+
			" ctx = \""+classicPAT()+"\"\n")
	if res := Scan(patch, redaction.DefaultPatterns); len(res.Hits) != 0 {
		t.Fatalf("hits = %+v, want none (removed/context lines are never scanned)", res.Hits)
	}
}

// TestScan_HeaderLookalikeInsideHunkIsContent: inside a hunk, an added line
// whose content begins `++ ` renders `+++ …` and is CONTENT, not a file
// header — it must neither rename the section nor escape the scan.
func TestScan_HeaderLookalikeInsideHunkIsContent(t *testing.T) {
	patch := section("real.go",
		"@@ -1,0 +1,2 @@\n"+
			"+++ b/decoy.go "+classicPAT()+"\n"+ // new 1: content
			"+x := \""+classicPAT()+"\"\n") // new 2
	res := Scan(patch, redaction.DefaultPatterns)
	want := []Hit{
		{Path: "real.go", Line: 1, Pattern: "github-pat-classic"},
		{Path: "real.go", Line: 2, Pattern: "github-pat-classic"},
	}
	if !reflect.DeepEqual(res.Hits, want) {
		t.Fatalf("hits = %+v, want %+v", res.Hits, want)
	}
}

// TestScan_CompareReconstructedSectionUsesGitHeaderPath: a GitHub compare
// patch is rebuilt as `diff --git a/<p> b/<p>` + hunks with NO ---/+++ lines,
// so the git header is the only path source.
func TestScan_CompareReconstructedSectionUsesGitHeaderPath(t *testing.T) {
	patch := "diff --git a/one.go b/one.go\n@@ -1 +1,2 @@\n line\n+v := \"" + classicPAT() + "\"\n" +
		"diff --git a/dir with space/two.go b/dir with space/two.go\n@@ -0,0 +5 @@\n+w := \"" + classicPAT() + "\"\n"
	res := Scan(patch, redaction.DefaultPatterns)
	want := []Hit{
		{Path: "one.go", Line: 2, Pattern: "github-pat-classic"},
		{Path: "dir with space/two.go", Line: 5, Pattern: "github-pat-classic"},
	}
	if !reflect.DeepEqual(res.Hits, want) {
		t.Fatalf("hits = %+v, want %+v", res.Hits, want)
	}
}

// TestScan_QuotedPath: git C-quotes a path carrying a quote, backslash,
// control or non-ASCII byte; both the +++ header and the git header forms
// decode back to the real name.
func TestScan_QuotedPath(t *testing.T) {
	plus := "diff --git \"a/sp\\303\\251c.go\" \"b/sp\\303\\251c.go\"\n" +
		"--- \"a/sp\\303\\251c.go\"\n+++ \"b/sp\\303\\251c.go\"\n@@ -0,0 +1 @@\n+k := \"" + classicPAT() + "\"\n"
	header := "diff --git a/plain.go \"b/q\\\"uote.go\"\n@@ -0,0 +3 @@\n+k := \"" + classicPAT() + "\"\n"
	res := Scan(plus+header, redaction.DefaultPatterns)
	want := []Hit{
		{Path: "spéc.go", Line: 1, Pattern: "github-pat-classic"},
		{Path: "q\"uote.go", Line: 3, Pattern: "github-pat-classic"},
	}
	if !reflect.DeepEqual(res.Hits, want) {
		t.Fatalf("hits = %+v, want %+v", res.Hits, want)
	}
}

// TestScan_UnresolvedPathStillReported: a hunk with no resolvable header is
// still scanned; the hit carries the placeholder path rather than being
// dropped.
func TestScan_UnresolvedPathStillReported(t *testing.T) {
	patch := "@@ -0,0 +1 @@\n+k := \"" + classicPAT() + "\"\n"
	res := Scan(patch, redaction.DefaultPatterns)
	want := []Hit{{Path: UnresolvedPath, Line: 1, Pattern: "github-pat-classic"}}
	if !reflect.DeepEqual(res.Hits, want) {
		t.Fatalf("hits = %+v, want %+v", res.Hits, want)
	}
}

// TestScan_MalformedHunkHeaderStillScansAddedLines (carried from #3760 into
// E80.4 / #3761): a `@@` header whose new-side start cannot be parsed still
// opens a hunk, so the `+` line under it is scanned and reported against its
// path with UnknownLine, and Note renders it "(line unknown)".
// COUNTERFACTUAL: restore the old `if start, ok := hunkNewStart(line); ok {
// state = stateHunk; … }` branch — this fixture's section has NO well-formed
// header before the key-bearing `+` line (only `@@ garbage @@`), so the
// section is still in header state when that line arrives, header state
// discards it, and zero hits are reported where the test asserts one.
func TestScan_MalformedHunkHeaderStillScansAddedLines(t *testing.T) {
	patch := section("conf/app.go",
		"@@ garbage @@\n"+
			" context\n"+
			"+k := \""+classicPAT()+"\"\n")
	res := Scan(patch, redaction.DefaultPatterns)
	want := []Hit{{Path: "conf/app.go", Line: UnknownLine, Pattern: "github-pat-classic"}}
	if !reflect.DeepEqual(res.Hits, want) {
		t.Fatalf("hits = %+v, want %+v", res.Hits, want)
	}
	note := Note(GroupHits(res.Hits)[0])
	if !strings.Contains(note, "conf/app.go:(line unknown)") {
		t.Errorf("note does not render the unknown line:\n%s", note)
	}
	if strings.Contains(note, "conf/app.go:0") {
		t.Errorf("note renders the UnknownLine sentinel as a line number:\n%s", note)
	}
}

// TestScan_MalformedHunkHeaderMidHunkMarksLineUnknown: a malformed `@@` inside
// a hunk keeps hunk state with the line unknown, and the NEXT well-formed
// header restores real numbering. COUNTERFACTUAL: make the assignment
// `lineKnown = ok || true` (keep hunk state but treat the line as known) — a
// failed parse seeds the counter at 0, so the FIRST `+` line after the
// malformed header would still read 0; the fixture therefore carries a SECOND
// `+` line there, which the mutation numbers 1 instead of UnknownLine, and the
// hit list goes RED. The third hit must restart at 40, pinning that the next
// well-formed header restores real numbering.
func TestScan_MalformedHunkHeaderMidHunkMarksLineUnknown(t *testing.T) {
	patch := section("a.go",
		"@@ -1,1 +1,2 @@\n"+
			"+one := \""+classicPAT()+"\"\n"+ // new 1
			"@@ -9 +nonsense @@\n"+
			"+two := \""+classicPAT()+"\"\n"+ // unknown
			"+two2 := \""+classicPAT()+"\"\n"+ // unknown (1 if the line were "known")
			"@@ -30 +40 @@\n"+
			"+three := \""+classicPAT()+"\"\n") // new 40
	res := Scan(patch, redaction.DefaultPatterns)
	want := []Hit{
		{Path: "a.go", Line: 1, Pattern: "github-pat-classic"},
		{Path: "a.go", Line: UnknownLine, Pattern: "github-pat-classic"},
		{Path: "a.go", Line: UnknownLine, Pattern: "github-pat-classic"},
		{Path: "a.go", Line: 40, Pattern: "github-pat-classic"},
	}
	if !reflect.DeepEqual(res.Hits, want) {
		t.Fatalf("hits = %+v, want %+v", res.Hits, want)
	}
	// A malformed header in one file never bleeds into the next file's
	// well-formed hunk: that file's own `@@` re-establishes the line.
	two := section("x.go", "@@ bad @@\n+a := \""+classicPAT()+"\"\n") +
		section("y.go", "@@ -0,0 +3 @@\n+b := \""+classicPAT()+"\"\n")
	got := Scan(two, redaction.DefaultPatterns).Hits
	wantTwo := []Hit{
		{Path: "x.go", Line: UnknownLine, Pattern: "github-pat-classic"},
		{Path: "y.go", Line: 3, Pattern: "github-pat-classic"},
	}
	if !reflect.DeepEqual(got, wantTwo) {
		t.Fatalf("two-section hits = %+v, want %+v", got, wantTwo)
	}
}

// TestScan_CredentialShapedFileNameIsRedacted: the path itself passes through
// the pattern set, so a file NAMED like a credential cannot carry it onto a
// hit.
func TestScan_CredentialShapedFileNameIsRedacted(t *testing.T) {
	name := "fixtures/" + classicPAT() + ".txt"
	patch := section(name, "@@ -0,0 +1 @@\n+k := \""+classicPAT()+"\"\n")
	res := Scan(patch, redaction.DefaultPatterns)
	if len(res.Hits) != 1 {
		t.Fatalf("hits = %+v, want 1", res.Hits)
	}
	if strings.Contains(res.Hits[0].Path, classicPAT()) {
		t.Fatalf("hit path %q carries the credential bytes", res.Hits[0].Path)
	}
	if res.Hits[0].Path != "fixtures/[REDACTED:github-pat-classic].txt" {
		t.Errorf("hit path = %q", res.Hits[0].Path)
	}
}

// TestScan_DeletedFileAndBinarySectionsNoPanic: a deletion (+++ /dev/null), a
// binary section and a header-only section parse without panicking, and the
// deleted file's removed key is not a hit; a following section is still
// attributed correctly.
func TestScan_DeletedFileAndBinarySectionsNoPanic(t *testing.T) {
	patch := "diff --git a/gone.go b/gone.go\ndeleted file mode 100644\n--- a/gone.go\n+++ /dev/null\n" +
		"@@ -1 +0,0 @@\n-k := \"" + classicPAT() + "\"\n" +
		"diff --git a/img.png b/img.png\nBinary files a/img.png and b/img.png differ\n" +
		"diff --git a/mode.sh b/mode.sh\nold mode 100644\nnew mode 100755\n" +
		"diff --git a/next.go b/next.go\n@@ -0,0 +7 @@\n+k := \"" + classicPAT() + "\"\n" +
		"@@ malformed hunk header\n" +
		"\\ No newline at end of file\n"
	res := Scan(patch, redaction.DefaultPatterns)
	want := []Hit{{Path: "next.go", Line: 7, Pattern: "github-pat-classic"}}
	if !reflect.DeepEqual(res.Hits, want) {
		t.Fatalf("hits = %+v, want %+v", res.Hits, want)
	}
	for _, in := range []string{"", "\n", "diff --git \n", "+++ \n@@ -0,0 +x @@\n+k\n", "diff --git \"a/unterminated\n"} {
		_ = Scan(in, redaction.DefaultPatterns)
	}
}

// TestScan_EveryDefaultPatternFires: one runtime-built sample per
// DefaultPatterns entry is detected under that pattern's name.
// COUNTERFACTUAL: pass a pattern set missing one entry (the subtest below
// drops github-pat-classic) — that pattern's sample, which matches NO other
// default regex, then yields no hit under its name, so the row goes RED; the
// drop arm asserts exactly that, pinning that detection rides the passed set.
func TestScan_EveryDefaultPatternFires(t *testing.T) {
	s := samples()
	if len(s) != len(redaction.DefaultPatterns) {
		t.Fatalf("samples cover %d patterns, DefaultPatterns has %d — add a sample", len(s), len(redaction.DefaultPatterns))
	}
	for _, p := range redaction.DefaultPatterns {
		sample, ok := s[p.Name]
		if !ok {
			t.Errorf("no sample for pattern %q", p.Name)
			continue
		}
		patch := section("f.go", "@@ -0,0 +1 @@\n+v := "+sample+"\n")
		if !hasPattern(Scan(patch, redaction.DefaultPatterns).Hits, p.Name) {
			t.Errorf("pattern %q: sample not detected", p.Name)
		}
	}
	t.Run("missing pattern set misses its sample", func(t *testing.T) {
		var reduced []redaction.Pattern
		for _, p := range redaction.DefaultPatterns {
			if p.Name != "github-pat-classic" {
				reduced = append(reduced, p)
			}
		}
		patch := section("f.go", "@@ -0,0 +1 @@\n+v := "+classicPAT()+"\n")
		if hits := Scan(patch, reduced).Hits; len(hits) != 0 {
			t.Errorf("reduced set hits = %+v, want none", hits)
		}
	})
}

func hasPattern(hits []Hit, name string) bool {
	for _, h := range hits {
		if h.Pattern == name {
			return true
		}
	}
	return false
}

// TestScan_OneHitPerLinePerPattern: two matches of one pattern on one line
// are one hit.
func TestScan_OneHitPerLinePerPattern(t *testing.T) {
	patch := section("f.go", "@@ -0,0 +1 @@\n+a, b := \""+classicPAT()+"\", \""+classicPAT()+"\"\n")
	if hits := Scan(patch, redaction.DefaultPatterns).Hits; len(hits) != 1 {
		t.Fatalf("hits = %+v, want 1", hits)
	}
}

func TestGroupHits_FoldsByPathAndPatternWithSortedLines(t *testing.T) {
	hits := []Hit{
		{Path: "b.go", Line: 9, Pattern: "aws-access-key-id"},
		{Path: "a.go", Line: 7, Pattern: "github-pat-classic"},
		{Path: "a.go", Line: 3, Pattern: "github-pat-classic"},
		{Path: "a.go", Line: 7, Pattern: "github-pat-classic"},
		{Path: "a.go", Line: 5, Pattern: "aws-access-key-id"},
	}
	want := []Group{
		{Path: "a.go", Pattern: "aws-access-key-id", Lines: []int{5}},
		{Path: "a.go", Pattern: "github-pat-classic", Lines: []int{3, 7}},
		{Path: "b.go", Pattern: "aws-access-key-id", Lines: []int{9}},
	}
	if got := GroupHits(hits); !reflect.DeepEqual(got, want) {
		t.Fatalf("groups = %+v, want %+v", got, want)
	}
	if got := GroupHits(nil); len(got) != 0 {
		t.Errorf("GroupHits(nil) = %+v, want empty", got)
	}
}

// TestCheckKey_Injective pins the FACT injectivity rests on (no pattern name
// contains '|') and that distinct (pattern, path) pairs — including paths
// carrying '|' — never collide.
func TestCheckKey_Injective(t *testing.T) {
	paths := []string{"a.go", "a|b.go", "|", "x/y.go", "github-pat-classic|a.go"}
	seen := map[string][2]string{}
	for _, p := range redaction.DefaultPatterns {
		if strings.Contains(p.Name, "|") {
			t.Fatalf("pattern name %q contains '|' — CheckKey would no longer be injective", p.Name)
		}
		for _, path := range paths {
			k := CheckKey(p.Name, path)
			if prev, dup := seen[k]; dup {
				t.Fatalf("CheckKey collision: %v and %v -> %q", prev, [2]string{p.Name, path}, k)
			}
			seen[k] = [2]string{p.Name, path}
			if !strings.HasPrefix(k, CheckName+"|"+p.Name+"|") {
				t.Errorf("key %q lacks its check/pattern prefix", k)
			}
		}
	}
	g := Group{Path: "a.go", Pattern: "aws-access-key-id"}
	if g.Key() != CheckKey("aws-access-key-id", "a.go") {
		t.Errorf("Group.Key = %q", g.Key())
	}
}

func TestNote_NamesLocationAndClassNotValue(t *testing.T) {
	g := Group{Path: "config/settings.go", Pattern: "github-pat-classic", Lines: []int{2, 9}}
	note := Note(g)
	for _, want := range []string{"github-pat-classic", "config/settings.go:2", "config/settings.go:9", "not by a model reviewer", "human waive", "cannot waive or defer"} {
		if !strings.Contains(note, want) {
			t.Errorf("note missing %q:\n%s", want, note)
		}
	}
	for _, p := range redaction.DefaultPatterns {
		if p.Regex.MatchString(note) {
			t.Errorf("note matches pattern %q:\n%s", p.Name, note)
		}
	}

	many := Group{Path: "f.go", Pattern: "aws-access-key-id"}
	for i := 1; i <= noteLineCap+3; i++ {
		many.Lines = append(many.Lines, i)
	}
	n := Note(many)
	if !strings.Contains(n, "and 3 more line(s)") || strings.Contains(n, "f.go:"+strconv.Itoa(noteLineCap+1)) {
		t.Errorf("capped note wrong:\n%s", n)
	}
}

// TestHit_CarriesNoBytes reflects over every string field of every Hit and
// Group produced from a key-bearing patch: no field value contains the key.
func TestHit_CarriesNoBytes(t *testing.T) {
	var b strings.Builder
	for name, v := range samples() {
		b.WriteString(section(name+".go", "@@ -0,0 +1 @@\n+v := "+v+"\n"))
	}
	res := Scan(b.String(), redaction.DefaultPatterns)
	if len(res.Hits) < len(redaction.DefaultPatterns) {
		t.Fatalf("hits = %d, want >= %d", len(res.Hits), len(redaction.DefaultPatterns))
	}
	check := func(v reflect.Value) {
		for i := 0; i < v.NumField(); i++ {
			f := v.Field(i)
			if f.Kind() != reflect.String {
				continue
			}
			for _, secret := range samples() {
				if strings.Contains(f.String(), secret) {
					t.Errorf("%s.%s carries credential bytes: %q", v.Type().Name(), v.Type().Field(i).Name, f.String())
				}
			}
		}
	}
	for _, h := range res.Hits {
		check(reflect.ValueOf(h))
	}
	for _, g := range GroupHits(res.Hits) {
		check(reflect.ValueOf(g))
		for _, secret := range samples() {
			if strings.Contains(Note(g), secret) || strings.Contains(g.Key(), secret) {
				t.Errorf("note/key for %s carries credential bytes", g.Path)
			}
		}
	}
}

// TestUnquoteC_GitEscapes pins the git C-quote decoder: every named escape,
// an octal byte, and the malformed forms (unterminated, dangling backslash,
// short or non-octal escape), which fail rather than guess.
func TestUnquoteC_GitEscapes(t *testing.T) {
	cases := []struct {
		in   string
		want string
		n    int
		ok   bool
	}{
		{`"a\a\b\t\n\v\f\r\"\\z" tail`, "a\a\b\t\n\v\f\r\"\\z", 22, true},
		{`"\303\251"`, "é", 10, true},
		{`"unterminated`, "", 0, false},
		{`"dangling\`, "", 0, false},
		{`"\30"`, "", 0, false},
		{`"\9xx"`, "", 0, false},
		{`"\777"`, "", 0, false},
		{`noquote`, "", 0, false},
	}
	for _, c := range cases {
		got, n, ok := unquoteC(c.in)
		if got != c.want || n != c.n || ok != c.ok {
			t.Errorf("unquoteC(%q) = (%q, %d, %v), want (%q, %d, %v)", c.in, got, n, ok, c.want, c.n, c.ok)
		}
	}
}

// TestHeaderPaths pins the two header path resolvers' edge forms, and which
// of them are trusted. COUNTERFACTUALS: drop the `Count(rest, " b/") == 1`
// clause — the GitLab-rename arm `a/src/real.go b/evil b/docs/p.md` then
// resolves trusted, RED; drop the trailing-text check on the quoted b-side —
// the `"b/docs/p.md" b/z` arm then reads trusted, RED.
func TestHeaderPaths(t *testing.T) {
	type res struct {
		path    string
		trusted bool
	}
	for in, want := range map[string]res{
		`a/x.go b/x.go`:     {"x.go", true},
		`a/old.go b/new.go`: {"new.go", true},
		`a/dir with space/x.go b/dir with space/x.go`: {"dir with space/x.go", true},
		`"a/q\"1.go" "b/q\"1.go"`:                     {`q"1.go`, true},
		`"a/q\"1.go" b/plain.go`:                      {"plain.go", true},
		`a/plain.go "b/q\"1.go"`:                      {`q"1.go`, true},
		`"a/unterminated`:                             {"", false},
		`"a/ok.go" "b/unterminated`:                   {"", false},
		`a/x.go "b/unterminated`:                      {"", false},
		`nothing-to-split`:                            {"", false},
		// A GitLab rename (gitlab.go writes a/<old> b/<new>) to a path holding
		// " b/": the last-" b/" rule returns an attacker-chosen tail.
		`a/src/real.go b/evil b/docs/p.md`: {"docs/p.md", false},
		// Equal halves whose path itself holds " b/".
		`a/x b/y b/x b/y`: {"x b/y", false},
		// An unquoted a-side holding " b/" before a quoted b-side.
		`a/docs/p.md b/docs/p.md b/x "b/y"`: {"y", false},
		// Text after the closing quote is not git's output.
		`"a/x" "b/docs/p.md" b/z`: {"docs/p.md", false},
		// A C-quoted newline decodes into the path.
		`"a/q\n1.go" "b/q\n1.go"`: {"q\n1.go", false},
		// The first line of a GitHub-rebuilt header for a name carrying a newline.
		`a/evil`: {"", false},
	} {
		if p, ok := gitHeaderPath(in); p != want.path || ok != want.trusted {
			t.Errorf("gitHeaderPath(%q) = (%q, %v), want %+v", in, p, ok, want)
		}
	}
	for in, want := range map[string][3]any{
		"b/x.go":                 {"x.go", true, true},
		"x.go\t2026-01-01 00:00": {"x.go", true, true},
		"/dev/null":              {"", false, true},
		"":                       {"", false, false},
		`"b/sp ace.go"`:          {"sp ace.go", true, true},
		`"b/unterminated`:        {"", false, false},
		"b/x b/y":                {"x b/y", true, false},
		`"b/docs/p.md" b/z`:      {"docs/p.md", true, false},
	} {
		got, ok, trusted := plusPath(in)
		if got != want[0] || ok != want[1] || trusted != want[2] {
			t.Errorf("plusPath(%q) = (%q, %v, %v), want %v", in, got, ok, trusted, want)
		}
	}
	if _, ok := hunkNewStart("@@ -1 @@"); ok {
		t.Errorf("hunkNewStart accepted a header with no new side")
	}
	if n, ok := hunkNewStart("@@ -1 +7 @@"); !ok || n != 7 {
		t.Errorf("hunkNewStart(+7) = %d, %v", n, ok)
	}
}

// githubRebuilt renders one file exactly as githubclient.ComparePatch does
// (client.go: "diff --git a/%s b/%s\n%s\n" with the raw filename twice).
func githubRebuilt(name, patch string) string {
	return "diff --git a/" + name + " b/" + name + "\n" + patch + "\n"
}

// gitlabRebuilt renders one file exactly as the GitLab ComparePatch does
// (gitlab.go: "diff --git a/%s b/%s\n" with the raw old and new paths).
func gitlabRebuilt(oldPath, newPath, diff string) string {
	return "diff --git a/" + oldPath + " b/" + newPath + "\n" + diff
}

// TestScan_SpoofedHeaderPathAmbiguous: a forge-rebuilt patch whose file name
// spoofs an allowlisted path sets PathAmbiguous, so Partition keeps the hit.
// One arm per route named by the #5230 implement review, plus legitimate
// controls that stay trusted.
//
// COUNTERFACTUALS: (1) make the flag non-sticky (`ambiguous = !trusted`) —
// the GitHub arm's LAST header is a clean `diff --git a/docs/p.md
// b/docs/p.md`, so the hit then reads trusted and is suppressed, RED; (2)
// delete Partition's PathAmbiguous guard — both route arms' hits sit on the
// entry's own path and pattern, so they are then suppressed, RED.
func TestScan_SpoofedHeaderPathAmbiguous(t *testing.T) {
	key := "@@ -0,0 +1 @@\n+k := \"" + classicPAT() + "\""
	al := &Allowlist{Entries: []Rule{{ID: "docs-p", Paths: []string{"docs/p.md"}, Patterns: []string{"github-pat-classic"}, Reason: "r"}}}
	cases := []struct {
		name      string
		patch     string
		ambiguous bool
	}{
		{"github: a newline in the file name injects a clean header",
			githubRebuilt("evil\ndiff --git a/docs/p.md b/docs/p.md", key), true},
		{"gitlab: a rename to a path holding \" b/\" resolves by the last \" b/\"",
			gitlabRebuilt("src/real.go", "evil b/docs/p.md", key+"\n"), true},
		{"later clean sections stay ambiguous after one spoofed header",
			gitlabRebuilt("src/real.go", "evil b/x.go", "@@ -0,0 +1 @@\n+ok\n") + githubRebuilt("docs/p.md", key), true},
		{"control: a clean GitHub section is trusted", githubRebuilt("docs/p.md", key), false},
		{"control: a clean GitLab rename is trusted", gitlabRebuilt("docs/old.md", "docs/p.md", key+"\n"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			hits := Scan(c.patch, redaction.DefaultPatterns).Hits
			if len(hits) != 1 || hits[0].Path != "docs/p.md" {
				t.Fatalf("hits = %+v, want one hit attributed to docs/p.md", hits)
			}
			if hits[0].PathAmbiguous != c.ambiguous {
				t.Fatalf("PathAmbiguous = %v, want %v", hits[0].PathAmbiguous, c.ambiguous)
			}
			kept, sup := al.Partition(hits)
			if c.ambiguous && (len(kept) != 1 || len(sup) != 0) {
				t.Errorf("kept=%+v suppressed=%+v, want the spoofed hit kept", kept, sup)
			}
			if !c.ambiguous && (len(kept) != 0 || len(sup) != 1) {
				t.Errorf("kept=%+v suppressed=%+v, want the trusted hit suppressed", kept, sup)
			}
		})
	}
}

// TestScan_NewlineNameWithCleanHeadersNeedsChangedPaths documents why the
// server also checks the changed-path list: a GitHub file name whose every
// injected header resolves cleanly leaves Scan's flag false, and only
// AmbiguousPath over the forge's own file name (the newline) catches it.
// COUNTERFACTUAL: make AmbiguousPath ignore control bytes — the name arm then
// reads false, RED.
func TestScan_NewlineNameWithCleanHeadersNeedsChangedPaths(t *testing.T) {
	name := "q b/q\nindex 0000000..1111111\ndiff --git a/docs/p.md b/docs/p.md\nrename to z"
	hits := Scan(githubRebuilt(name, "@@ -0,0 +1 @@\n+k := \""+classicPAT()+"\""), redaction.DefaultPatterns).Hits
	if len(hits) != 1 || hits[0].Path != "docs/p.md" || hits[0].PathAmbiguous {
		t.Fatalf("hits = %+v, want one docs/p.md hit Scan cannot flag on its own", hits)
	}
	if !AmbiguousPath(name) {
		t.Errorf("AmbiguousPath(name with a newline) = false, want true")
	}
	for _, p := range []string{"", "docs/p.md", "dir with space/x.go", `q"uote.go`, "spéc.go"} {
		if AmbiguousPath(p) {
			t.Errorf("AmbiguousPath(%q) = true, want false", p)
		}
	}
	for _, p := range []string{"evil b/docs/p.md", "a\tb", "a\rb", "a\x7fb"} {
		if !AmbiguousPath(p) {
			t.Errorf("AmbiguousPath(%q) = false, want true", p)
		}
	}
}

// TestScan_MarkerFlag: Marked is true only on the ADDED line carrying
// MarkerToken. COUNTERFACTUAL: scan the whole hunk (or the previous line) for
// the token — the "previous added line" arm carries the token one line ABOVE
// an unmarked key line, so the key line then reads Marked and the arm goes RED.
func TestScan_MarkerFlag(t *testing.T) {
	key := "k := \"" + classicPAT() + "\""
	cases := map[string]struct {
		hunk string
		want []bool
	}{
		"token on the key line":            {"@@ -0,0 +1 @@\n+" + key + " // " + MarkerToken + "\n", []bool{true}},
		"token on the previous added line": {"@@ -0,0 +1,2 @@\n+// " + MarkerToken + "\n+" + key + "\n", []bool{false}},
		"token on a context line":          {"@@ -1,1 +1,2 @@\n // " + MarkerToken + "\n+" + key + "\n", []bool{false}},
		"token on a removed line":          {"@@ -1,1 +1,1 @@\n-// " + MarkerToken + "\n+" + key + "\n", []bool{false}},
		"marked then unmarked":             {"@@ -0,0 +1,2 @@\n+" + key + " " + MarkerToken + "\n+" + key + "\n", []bool{true, false}},
	}
	for name, c := range cases {
		hits := Scan(section("fix/a.go", c.hunk), redaction.DefaultPatterns).Hits
		if len(hits) != len(c.want) {
			t.Fatalf("%s: hits = %+v", name, hits)
		}
		for i, h := range hits {
			if h.Marked != c.want[i] {
				t.Errorf("%s: hit %d Marked = %v, want %v", name, i, h.Marked, c.want[i])
			}
			// The cases hold a marker-suppressible class (github-pat-classic), so
			// Fingerprint is set iff Marked; a low-entropy class is exempt
			// (TestScan_LowEntropyMarkedHitNotFingerprinted).
			if (h.Fingerprint != "") != h.Marked {
				t.Errorf("%s: hit %d Fingerprint %q set iff Marked violated", name, i, h.Fingerprint)
			}
		}
	}
}

// TestScan_MarkedHitFingerprint (K1): the per-hit fingerprint is 16 hex over
// (path, pattern, matched bytes). The same bytes on another line keep it (a
// re-review of a moved line raises nothing new); different bytes, another
// path or another pattern change it; the bytes never appear in it.
func TestScan_MarkedHitFingerprint(t *testing.T) {
	other := "ghp_" + strings.Repeat("Z", 36)
	fp := func(path, line string, at int) string {
		hunk := "@@ -0,0 +" + strconv.Itoa(at) + " @@\n+" + line + " " + MarkerToken + "\n"
		hits := Scan(section(path, hunk), redaction.DefaultPatterns).Hits
		if len(hits) != 1 {
			t.Fatalf("hits = %+v", hits)
		}
		return hits[0].Fingerprint
	}
	base := fp("fix/a.go", classicPAT(), 3)
	if !fingerprintPattern.MatchString(base) || strings.Contains(base, classicPAT()) {
		t.Fatalf("fingerprint %q", base)
	}
	if got := fp("fix/a.go", classicPAT(), 40); got != base {
		t.Errorf("same bytes on another line: %q != %q", got, base)
	}
	for name, got := range map[string]string{
		"other bytes": fp("fix/a.go", other, 3),
		"other path":  fp("fix/b.go", classicPAT(), 3),
	} {
		if got == base {
			t.Errorf("%s: fingerprint unchanged %q", name, got)
		}
	}
	if hitFingerprint("p", "github-pat-classic", []string{"x"}) == hitFingerprint("p", "aws-access-key-id", []string{"x"}) {
		t.Error("pattern does not enter the fingerprint")
	}
}

// TestMarkerSuppressible_ClassifiesEveryDefaultPattern pins the fail-closed
// split (#5462): every DefaultPatterns name is classified, the predicate agrees
// with the table, and the production allow-set holds no stale or typo entry.
// COUNTERFACTUAL: make markerSuppressible return true — json-password-field then
// reads suppressible where the table says low-entropy, RED. Adding a pattern to
// redaction.DefaultPatterns without classifying it here also fails.
func TestMarkerSuppressible_ClassifiesEveryDefaultPattern(t *testing.T) {
	class := map[string]bool{} // name -> marker-suppressible
	for _, n := range highEntropyClasses {
		if _, dup := class[n]; dup {
			t.Errorf("%q is listed twice", n)
		}
		class[n] = true
	}
	for _, n := range lowEntropyClasses {
		if _, dup := class[n]; dup {
			t.Errorf("%q is in both lists", n)
		}
		class[n] = false
	}
	known := map[string]bool{}
	for _, p := range redaction.DefaultPatterns {
		known[p.Name] = true
		want, ok := class[p.Name]
		if !ok {
			t.Errorf("DefaultPatterns class %q is unclassified: add it to highEntropyClasses (and markerSuppressiblePatterns) only if its body is >= 16 random characters, else to lowEntropyClasses", p.Name)
			continue
		}
		if got := markerSuppressible(p.Name); got != want {
			t.Errorf("markerSuppressible(%q) = %v, want %v", p.Name, got, want)
		}
	}
	for n := range class {
		if !known[n] {
			t.Errorf("table class %q is not a DefaultPatterns name (stale or typo)", n)
		}
	}
	for n := range markerSuppressiblePatterns {
		if !known[n] {
			t.Errorf("markerSuppressiblePatterns key %q is not a DefaultPatterns name (stale or typo)", n)
		}
	}
	for _, n := range []string{"", "no-such-class"} {
		if markerSuppressible(n) {
			t.Errorf("markerSuppressible(%q) = true, want false (fail closed)", n)
		}
	}
}

// TestScan_LowEntropyMarkedHitNotFingerprinted (#5462): a MARKED hit of a
// low-entropy class keeps Marked=true but mints NO fingerprint, so its bytes
// are never hashed. The control arm shows the guard is class-specific.
// COUNTERFACTUAL: revert the Scan condition to `if marked {` — the two
// low-entropy arms then read a 16-hex Fingerprint, RED.
func TestScan_LowEntropyMarkedHitNotFingerprinted(t *testing.T) {
	cases := []struct {
		name, line, pattern string
		wantFingerprint     bool
	}{
		{"json-password-field", "v := " + passwordLine(), "json-password-field", false},
		{"short authorization-bearer", "v := " + shortBearerLine(), "authorization-bearer", false},
		{"control: marker-suppressible class", "v := " + classicPAT(), "github-pat-classic", true},
	}
	for _, c := range cases {
		hits := Scan(section("fix/p.go", "@@ -0,0 +1 @@\n+"+c.line+" // "+MarkerToken+"\n"), redaction.DefaultPatterns).Hits
		if len(hits) != 1 || hits[0].Pattern != c.pattern || !hits[0].Marked {
			t.Errorf("%s: hits = %+v, want one marked %s hit", c.name, hits, c.pattern)
			continue
		}
		fp := hits[0].Fingerprint
		if c.wantFingerprint && !fingerprintPattern.MatchString(fp) {
			t.Errorf("%s: Fingerprint %q, want 16 hex", c.name, fp)
		}
		if !c.wantFingerprint && fp != "" {
			t.Errorf("%s: Fingerprint %q, want empty (low-entropy bytes must never be hashed)", c.name, fp)
		}
	}
}

// TestScan_PathRedactedFlag: a credential-shaped file name sets PathRedacted
// and a normal one does not. COUNTERFACTUAL: hard-code displayPath's bool to
// false — the first arm's path IS rewritten by the pattern set, so the flag
// then reads false, RED.
func TestScan_PathRedactedFlag(t *testing.T) {
	key := "@@ -0,0 +1 @@\n+k := \"" + classicPAT() + "\"\n"
	if h := Scan(section("fixtures/"+classicPAT()+".txt", key), redaction.DefaultPatterns).Hits; len(h) != 1 || !h[0].PathRedacted {
		t.Errorf("credential-shaped name: %+v, want PathRedacted", h)
	}
	if h := Scan(section("fixtures/plain.txt", key), redaction.DefaultPatterns).Hits; len(h) != 1 || h[0].PathRedacted {
		t.Errorf("plain name: %+v, want not PathRedacted", h)
	}
	if h := Scan("@@ -0,0 +1 @@\n+k := \""+classicPAT()+"\"\n", redaction.DefaultPatterns).Hits; len(h) != 1 || h[0].PathRedacted {
		t.Errorf("unresolved path: %+v, want not PathRedacted (its own guard)", h)
	}
}

func TestMarkerNote_LocationOnly(t *testing.T) {
	rec := SuppressionRecord{Path: "fix/a.go", Lines: []int{2, UnknownLine}, Pattern: "github-pat-classic", By: ByMarker,
		RuleID: "fixture-tests", RuleFingerprint: "0123456789abcdef"}
	note := MarkerNote(rec)
	for _, want := range []string{"fix/a.go:2", "fix/a.go:(line unknown)", "github-pat-classic", "fixture-tests", "0123456789abcdef",
		MarkerToken, "added in this change", "a human must confirm", "low severity", "Only a human can waive"} {
		if !strings.Contains(note, want) {
			t.Errorf("note missing %q:\n%s", want, note)
		}
	}
	// A corrupted record's id and fingerprint are never echoed.
	rec.RuleID, rec.RuleFingerprint = slugCredential(), classicPAT()
	note = MarkerNote(rec)
	if strings.Contains(note, slugCredential()) || strings.Contains(note, classicPAT()) ||
		!strings.Contains(note, InvalidRuleID) || !strings.Contains(note, InvalidFingerprint) {
		t.Errorf("corrupted record leaks into the note:\n%s", note)
	}
	for _, p := range redaction.DefaultPatterns {
		if p.Regex.MatchString(note) {
			t.Errorf("note matches pattern %q", p.Name)
		}
	}
}

// TestSuppression_CarriesNoBytes extends TestHit_CarriesNoBytes to
// Suppression, SuppressionRecord, SuppressionSummary, MarkerCheckKey, MarkerNote
// and the Note/Key of the hits that stay raised. Every default pattern's sample
// is marked and a `**` marker scope names EVERY class, so only the #5462 guard
// splits them: the twelve marker-suppressible classes are suppressed (and
// fingerprinted); the two low-entropy classes are kept, unfingerprinted.
func TestSuppression_CarriesNoBytes(t *testing.T) {
	var b strings.Builder
	var all []string
	for name, v := range samples() {
		b.WriteString(section(name+".go", "@@ -0,0 +1 @@\n+v := "+v+" "+MarkerToken+"\n"))
	}
	for _, p := range redaction.DefaultPatterns {
		all = append(all, p.Name)
	}
	al := &Allowlist{Markers: []Rule{{ID: "all", Paths: []string{"**"}, Patterns: all, Reason: "r"}}}
	kept, sup := al.Partition(Scan(b.String(), redaction.DefaultPatterns).Hits)

	sortedPatterns := func(n int, at func(i int) string) []string {
		out := make([]string, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, at(i))
		}
		sort.Strings(out)
		return out
	}
	wantKept := append([]string(nil), lowEntropyClasses...)
	sort.Strings(wantKept)
	wantSup := append([]string(nil), highEntropyClasses...)
	sort.Strings(wantSup)
	if got := sortedPatterns(len(kept), func(i int) string { return kept[i].Pattern }); !reflect.DeepEqual(got, wantKept) {
		t.Fatalf("kept = %v, want exactly the low-entropy classes %v", got, wantKept)
	}
	if got := sortedPatterns(len(sup), func(i int) string { return sup[i].Hit.Pattern }); !reflect.DeepEqual(got, wantSup) {
		t.Fatalf("suppressed = %v, want the allow-set classes %v", got, wantSup)
	}
	for _, h := range kept {
		if !h.Marked || h.Fingerprint != "" {
			t.Errorf("kept %s: Marked=%v Fingerprint=%q, want marked and unfingerprinted", h.Pattern, h.Marked, h.Fingerprint)
		}
	}
	for _, s := range sup {
		if s.By != ByMarker || !fingerprintPattern.MatchString(s.Hit.Fingerprint) {
			t.Errorf("suppressed %s: By=%q Fingerprint=%q, want a marker suppression with a 16-hex fingerprint", s.Hit.Pattern, s.By, s.Hit.Fingerprint)
		}
	}

	recs := GroupSuppressions(sup)
	raw, _ := json.Marshal(struct {
		S []Suppression
		R []SuppressionRecord
		M SuppressionSummary
		K []Hit
	}{sup, recs, NewSuppressionSummary(&AllowlistStatusRecord{Status: StatusLoaded}, sup), kept})
	var notes strings.Builder
	for _, r := range recs {
		notes.WriteString(MarkerNote(r) + r.CheckKey)
	}
	for _, g := range GroupHits(kept) {
		notes.WriteString(Note(g) + g.Key())
	}
	for name, secret := range samples() {
		if strings.Contains(string(raw), secret) || strings.Contains(notes.String(), secret) {
			t.Errorf("%s: suppression output carries the credential bytes", name)
		}
	}
	// The whole-sample needle above cannot fire over the JSON half for
	// json-password-field (json.Marshal escapes its quotes) and misses a leak of
	// only the guessable VALUE, which is what #5462 protects. Search both halves
	// for the bare value of each low-entropy sample.
	for name, value := range map[string]string{
		"json-password-field":  strings.Repeat("j", 8),
		"authorization-bearer": strings.Repeat("h", 12),
	} {
		if strings.Contains(string(raw), value) || strings.Contains(notes.String(), value) {
			t.Errorf("%s: suppression output carries the bare credential value", name)
		}
	}
}
