package decisionrecord

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
)

// The shipped-index tests cross the boundary from the Python writer
// (scripts/check-adr --write-index) through the COMMITTED docs/adr/index.json
// and record bodies into the Go strict parser, selection, assembly and
// framing (E78.13 / #4471). They read the real files, so a record re-encode, a
// writer change or an index whose compact rendering (RenderIndex, #4478) is
// past its index budget (IndexMaxBytes, #6280) fails verify here.

// shippedRepoRoot is the repository root relative to this package directory,
// where `go test` runs.
var shippedRepoRoot = filepath.Join("..", "..", "..")

// operatorScope is ADR-040's REAL applies_to path (approval condition 1).
const operatorScope = ".fishhawk/operator.yaml"

func readShipped(t *testing.T, rel string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(shippedRepoRoot, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read shipped %s: %v", rel, err)
	}
	return raw
}

func shippedIndex(t *testing.T) (*Index, []byte) {
	t.Helper()
	raw := readShipped(t, indexPath)
	idx, err := ParseIndex(raw)
	if err != nil {
		t.Fatalf("ParseIndex(shipped %s): %v", indexPath, err)
	}
	return idx, raw
}

// frontMatterLinks holds the four relation lists declared in a shipped ADR
// markdown file's restricted YAML front matter (docs/adr/README.md).
type frontMatterLinks struct {
	supersedes   []string
	supersededBy []string
	amends       []string
	amendedBy    []string
}

// parseFrontMatterLinks extracts id and the four link lists from a shipped ADR
// markdown file using the restricted front-matter grammar of docs/adr/README.md.
func parseFrontMatterLinks(raw []byte) (string, frontMatterLinks, error) {
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	if len(lines) == 0 || lines[0] != "---" {
		return "", frontMatterLinks{}, fmt.Errorf("missing opening front-matter delimiter")
	}
	closeIdx := -1
	for i := 1; i < len(lines); i++ {
		if lines[i] == "---" {
			closeIdx = i
			break
		}
	}
	if closeIdx == -1 {
		return "", frontMatterLinks{}, fmt.Errorf("missing closing front-matter delimiter")
	}
	var id string
	var links frontMatterLinks
	parseList := func(key, val string) ([]string, error) {
		var out []string
		if err := json.Unmarshal([]byte(val), &out); err != nil {
			return nil, fmt.Errorf("key %q: %w", key, err)
		}
		return out, nil
	}
	for _, line := range lines[1:closeIdx] {
		if strings.TrimSpace(line) == "" {
			continue
		}
		key, val, ok := strings.Cut(line, ": ")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		var err error
		switch key {
		case "id":
			if strings.HasPrefix(val, `"`) {
				if err := json.Unmarshal([]byte(val), &id); err != nil {
					return "", frontMatterLinks{}, fmt.Errorf("key \"id\": %w", err)
				}
			} else {
				id = val
			}
		case "supersedes":
			links.supersedes, err = parseList(key, val)
		case "superseded_by":
			links.supersededBy, err = parseList(key, val)
		case "amends":
			links.amends, err = parseList(key, val)
		case "amended_by":
			links.amendedBy, err = parseList(key, val)
		}
		if err != nil {
			return "", frontMatterLinks{}, err
		}
	}
	if id == "" {
		return "", frontMatterLinks{}, fmt.Errorf("front matter missing id")
	}
	return id, links, nil
}

// loadShippedFrontMatterLinks reads every shipped ADR markdown file under
// <root>/docs/adr (excluding README.md) and returns its front-matter links
// keyed by ADR id.
func loadShippedFrontMatterLinks(t *testing.T, repoRoot string) map[string]frontMatterLinks {
	t.Helper()
	adrDir := filepath.Join(repoRoot, "docs", "adr")
	entries, err := os.ReadDir(adrDir)
	if err != nil {
		t.Fatalf("read %s: %v", adrDir, err)
	}
	out := make(map[string]frontMatterLinks, len(entries))
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".md") || name == "README.md" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(adrDir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		id, links, err := parseFrontMatterLinks(raw)
		if err != nil {
			t.Fatalf("parse front matter of %s: %v", name, err)
		}
		out[id] = links
	}
	return out
}

// diffIndexAgainstFrontMatter compares the strict-parsed index against the
// front-matter relation map derived from docs/adr/*.md, returning every drift
// or reciprocity violation.
func diffIndexAgainstFrontMatter(idx *Index, fromMD map[string]frontMatterLinks) []string {
	norm := func(s []string) []string {
		if len(s) == 0 {
			return nil
		}
		return s
	}
	byID := make(map[string]Record, len(idx.Records))
	for _, r := range idx.Records {
		byID[r.ID] = r
	}
	var errs []string
	for id, want := range fromMD {
		r, ok := byID[id]
		if !ok {
			errs = append(errs, fmt.Sprintf("%s is present in docs/adr/*.md but absent from docs/adr/index.json", id))
			continue
		}
		for _, f := range []struct {
			field     string
			got, want []string
		}{
			{"supersedes", r.Supersedes, want.supersedes},
			{"superseded_by", r.SupersededBy, want.supersededBy},
			{"amends", r.Amends, want.amends},
			{"amended_by", r.AmendedBy, want.amendedBy},
		} {
			if !slices.Equal(norm(f.got), norm(f.want)) {
				errs = append(errs, fmt.Sprintf("%s %s = %v in index.json, want %v from front matter", id, f.field, f.got, f.want))
			}
		}
	}
	for id := range byID {
		if _, ok := fromMD[id]; !ok {
			errs = append(errs, fmt.Sprintf("%s is present in docs/adr/index.json but has no shipped markdown record", id))
		}
	}
	for _, r := range idx.Records {
		for _, target := range r.Amends {
			other, ok := byID[target]
			if !ok || !slices.Contains(other.AmendedBy, r.ID) {
				errs = append(errs, fmt.Sprintf("%s amends %s, but %s.amended_by does not list %s", r.ID, target, target, r.ID))
			}
		}
		for _, target := range r.AmendedBy {
			other, ok := byID[target]
			if !ok || !slices.Contains(other.Amends, r.ID) {
				errs = append(errs, fmt.Sprintf("%s amended_by %s, but %s.amends does not list %s", r.ID, target, target, r.ID))
			}
		}
		for _, target := range r.Supersedes {
			other, ok := byID[target]
			if !ok || !slices.Contains(other.SupersededBy, r.ID) {
				errs = append(errs, fmt.Sprintf("%s supersedes %s, but %s.superseded_by does not list %s", r.ID, target, target, r.ID))
			}
		}
		for _, target := range r.SupersededBy {
			other, ok := byID[target]
			if !ok || !slices.Contains(other.Supersedes, r.ID) {
				errs = append(errs, fmt.Sprintf("%s superseded_by %s, but %s.supersedes does not list %s", r.ID, target, target, r.ID))
			}
		}
	}
	return errs
}

// TestShippedIndex_EncodesAmendments derives the expected relation graph
// directly from every shipped docs/adr/*.md record's front matter (#5836) and
// asserts that docs/adr/index.json — as Go's strict parser reads it — matches
// every record's supersedes, superseded_by, amends and amended_by lists with
// full reciprocity.
func TestShippedIndex_EncodesAmendments(t *testing.T) {
	idx, _ := shippedIndex(t)
	fromMD := loadShippedFrontMatterLinks(t, shippedRepoRoot)
	if len(fromMD) == 0 {
		t.Fatalf("no shipped ADR markdown files found under %s/docs/adr", shippedRepoRoot)
	}
	for _, msg := range diffIndexAgainstFrontMatter(idx, fromMD) {
		t.Error(msg)
	}
	// Non-vacuity: confirm the derived graph actually exercised both relation families.
	var amendsEdges, supersedesEdges int
	for _, l := range fromMD {
		amendsEdges += len(l.amends)
		supersedesEdges += len(l.supersedes)
	}
	if amendsEdges == 0 || supersedesEdges == 0 {
		t.Fatalf("derived front-matter graph is vacuous: amends=%d, supersedes=%d", amendsEdges, supersedesEdges)
	}
}

// TestShippedIndex_FrontMatterDriftDetected is the #5836 counterfactual: a
// records edit that updates amended_by in front matter without regenerating
// index.json (or breaks reciprocity) fails diffIndexAgainstFrontMatter naming
// the ADR and field.
func TestShippedIndex_FrontMatterDriftDetected(t *testing.T) {
	idx, _ := shippedIndex(t)
	fromMD := loadShippedFrontMatterLinks(t, shippedRepoRoot)

	// Mutate ADR-090's front-matter amended_by without updating index.json.
	drifted := make(map[string]frontMatterLinks, len(fromMD))
	for k, v := range fromMD {
		drifted[k] = v
	}
	l := drifted["ADR-090"]
	l.amendedBy = append(slices.Clone(l.amendedBy), "ADR-999")
	drifted["ADR-090"] = l

	errs := diffIndexAgainstFrontMatter(idx, drifted)
	joined := strings.Join(errs, "\n")
	if !strings.Contains(joined, "ADR-090 amended_by") || !strings.Contains(joined, "ADR-999") {
		t.Fatalf("expected drift error naming ADR-090 amended_by and ADR-999, got: %v", errs)
	}
}

// injectedIndexHeadroom returns how many bytes raw is SHOWN as in a prompt —
// its RenderIndex rendering, which is what Assemble derives the index document
// from (#4478) — and the index budget at the default resolver cap
// (IndexMaxBytes(repodoc.DefaultMaxBytes), #6280) minus that.
func injectedIndexHeadroom(t *testing.T, raw []byte) (shown, headroom int) {
	t.Helper()
	idx, err := ParseIndex(raw)
	if err != nil {
		t.Fatalf("ParseIndex: %v", err)
	}
	rendered, err := RenderIndex(idx)
	if err != nil {
		t.Fatalf("RenderIndex: %v", err)
	}
	return len(rendered), IndexMaxBytes(repodoc.DefaultMaxBytes) - len(rendered)
}

// TestShippedIndex_WithinInjectionCap is #4471's approval condition 9,
// retargeted by #4478 and #6280: the committed index's COMPACT RENDERING fits the
// index's own budget, 1.5x repodoc's default resolver cap (IndexMaxBytes, 48 KiB
// = 49,152 bytes), so it is never shown truncated. Every path that
// injects docs/adr/index.json goes through decisionrecord.Assemble, which shows
// RenderIndex's rendering and never the raw file: the architect persona's
// decision_record (backend/internal/server/reviewer_persona.go) and the
// catch-rate harness's persona arm (backend/internal/agenteval/planreviewpersona.go).
// So the RENDERING, not the raw bytes, is what must fit. The synthetic arm is
// the shipped index re-encoded PRETTY: its raw bytes exceed the budget while its
// rendering does not, so a check that measured the raw file again would fail
// it. The next record that crosses the budget fails here and is an operator
// decision, never a silent truncation.
func TestShippedIndex_WithinInjectionCap(t *testing.T) {
	_, raw := shippedIndex(t)
	var generic map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatalf("decode shipped index: %v", err)
	}
	pretty, err := json.MarshalIndent(generic, "", "    ")
	if err != nil {
		t.Fatalf("re-encode shipped index: %v", err)
	}
	budget := IndexMaxBytes(repodoc.DefaultMaxBytes)
	if len(pretty) <= budget {
		t.Fatalf("premise: the pretty re-encoding is %d bytes, want > the %d-byte index budget", len(pretty), budget)
	}
	for _, tc := range []struct {
		name string
		raw  []byte
	}{{"shipped", raw}, {"shipped re-encoded pretty (raw over the budget)", pretty}} {
		shown, headroom := injectedIndexHeadroom(t, tc.raw)
		t.Logf("%s %s: %d raw bytes, rendering %d bytes, index budget %d, headroom %d bytes", tc.name, indexPath, len(tc.raw), shown, budget, headroom)
		if headroom < 0 {
			t.Fatalf("%s %s renders to %d bytes, %d over the index budget IndexMaxBytes(repodoc.DefaultMaxBytes) (%d): the index would be injected truncated; a more compact index format (or a larger cap) is an operator decision",
				tc.name, indexPath, shown, -headroom, budget)
		}
	}
}

// minTitleCapSavings is #4699 AC2: capping rendered titles must save at least
// this many bytes of the shipped index rendering. The saving only grows: the
// grandfathered titles (ADR-001 to ADR-118) are never rewritten, and a new
// title is at most MaxRenderedTitleChars (scripts/check-adr C-title-length), so
// it saves nothing and costs nothing.
const minTitleCapSavings = 2500

// jsonString is s as RenderIndex's encoder writes a JSON string
// (SetEscapeHTML(false)), without the encoder's trailing newline.
func jsonString(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		t.Fatalf("encode %q: %v", s, err)
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

// TestShippedIndex_TitleCapShrinksRendering is #4699's shipped done-means
// (AC1, AC2): every line of the committed index's RenderIndex rendering
// decodes strictly to its record with Title == RenderedTitle(stored title), at
// most MaxRenderedTitleChars code points, and no path (#5031), and the cap saves
// at least minTitleCapSavings bytes. The saving is summed per title from
// RenderIndex's OWN output (approval condition 3), never through a re-render:
// each line's title value bytes are read raw and compared with the stored title's JSON
// encoding; an under-cap title must render byte-equal to that encoding, which
// pins jsonString to RenderIndex's encoder on the real titles.
func TestShippedIndex_TitleCapShrinksRendering(t *testing.T) {
	idx, _ := shippedIndex(t)
	rendered, err := RenderIndex(idx)
	if err != nil {
		t.Fatalf("RenderIndex: %v", err)
	}
	lines := strings.SplitAfter(string(rendered), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) != len(idx.Records) {
		t.Fatalf("rendering has %d lines, want one per record (%d)", len(lines), len(idx.Records))
	}
	saved, cut := 0, 0
	for i, line := range lines {
		r := idx.Records[i]
		var back Record
		dec := json.NewDecoder(strings.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&back); err != nil {
			t.Fatalf("line %d (%s) does not decode strictly: %v\n%s", i, r.ID, err, line)
		}
		want := r
		want.Title = RenderedTitle(r.Title)
		want.Path = ""
		// An empty list is left out of its line (omitempty), so it decodes nil.
		for _, p := range []*[]string{&back.Supersedes, &back.SupersededBy, &back.Amends, &back.AmendedBy, &back.AppliesTo, &want.Supersedes, &want.SupersededBy, &want.Amends, &want.AmendedBy, &want.AppliesTo} {
			if len(*p) == 0 {
				*p = nil
			}
		}
		if !reflect.DeepEqual(back, want) {
			t.Errorf("line %d decodes to %+v, want %+v (Title == RenderedTitle(stored))", i, back, want)
		}
		if n := utf8.RuneCountInString(back.Title); n > MaxRenderedTitleChars {
			t.Errorf("%s rendered title is %d code points, over %d", r.ID, n, MaxRenderedTitleChars)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			t.Fatalf("line %d (%s): %v", i, r.ID, err)
		}
		if _, carried := raw["path"]; carried {
			t.Errorf("%s: rendered line carries a path key: %s", r.ID, line)
		}
		full := jsonString(t, r.Title)
		if utf8.RuneCountInString(r.Title) <= MaxRenderedTitleChars {
			if !bytes.Equal(raw["title"], full) {
				t.Errorf("%s: under-cap title rendered as %s, want its encoding %s", r.ID, raw["title"], full)
			}
			continue
		}
		cut++
		saved += len(full) - len(raw["title"])
	}
	t.Logf("shipped %s: %d records, %d titles over %d characters; %s rendering %d bytes, uncapped %d bytes, saved %d bytes (floor %d)",
		indexPath, len(idx.Records), cut, MaxRenderedTitleChars, IndexRendering, len(rendered), len(rendered)+saved, saved, minTitleCapSavings)
	if saved < minTitleCapSavings {
		t.Errorf("the title cap saves %d bytes of the shipped rendering, below the #4699 floor of %d", saved, minTitleCapSavings)
	}
}

// TestTitleCapMatchesCheckADR (#4699): the Go render-time cap and the
// scripts/check-adr rule for new records are one number, so a record that
// passes C-title-length is never cut in the rendering. Both constants are read
// from the script's text.
func TestTitleCapMatchesCheckADR(t *testing.T) {
	script := string(readShipped(t, "scripts/check-adr"))
	for _, want := range []string{
		fmt.Sprintf("TITLE_MAX_CHARS = %d\n", MaxRenderedTitleChars),
		"TITLE_RULE_FROM = 119\n",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("scripts/check-adr does not declare %q: the check-adr title rule and decisionrecord.MaxRenderedTitleChars must change together", strings.TrimSpace(want))
		}
	}
}

// TestShippedIndex_SelectFollowsAmendedBy: ADR-040's REAL applies_to selects
// it directly, and its amendments ADR-097 and ADR-101 are selected through
// amended_by — AmendsVia set, Via empty, MatchedPaths 0 — never as
// successors. ADR-091 has no applies_to, so an in-memory copy gives it one:
// ADR-095 is then selected as its amendment.
func TestShippedIndex_SelectFollowsAmendedBy(t *testing.T) {
	idx, _ := shippedIndex(t)
	for _, r := range idx.Records {
		if r.ID == "ADR-040" && !slices.Contains(r.AppliesTo, operatorScope) {
			t.Fatalf("ADR-040's shipped applies_to %v no longer names %s: re-anchor this test on ADR-040's real scope", r.AppliesTo, operatorScope)
		}
	}
	check := func(t *testing.T, idx *Index, scope, root string, want map[string][]string) {
		t.Helper()
		matches, err := Select(idx, []string{scope})
		if err != nil {
			t.Fatalf("Select(%s): %v", scope, err)
		}
		got := map[string]Match{}
		for _, m := range matches {
			got[m.Record.ID] = m
		}
		r, ok := got[root]
		if !ok || r.MatchedPaths == 0 {
			t.Fatalf("%s not selected directly by %s (selected %d records)", root, scope, len(matches))
		}
		for id, amendsVia := range want {
			m, ok := got[id]
			if !ok {
				t.Errorf("%s not selected by %s: %s's amended_by was not followed", id, scope, root)
				continue
			}
			if !slices.Equal(m.AmendsVia, amendsVia) || len(m.Via) != 0 || m.MatchedPaths != 0 {
				t.Errorf("%s = {AmendsVia %v Via %v MatchedPaths %d}, want {AmendsVia %v Via [] MatchedPaths 0}: an amendment, never a successor",
					id, m.AmendsVia, m.Via, m.MatchedPaths, amendsVia)
			}
			if m.Rank <= r.Rank {
				t.Errorf("%s ranks %d, ahead of %s (rank %d), the record it amends", id, m.Rank, root, r.Rank)
			}
		}
	}
	t.Run("ADR-040 real scope", func(t *testing.T) {
		check(t, idx, operatorScope, "ADR-040", map[string][]string{
			"ADR-097": {"ADR-040"},
			"ADR-101": {"ADR-040", "ADR-097"},
			"ADR-121": {"ADR-101"},
			"ADR-122": {"ADR-101"},
		})
	})
	t.Run("ADR-091 synthetic scope", func(t *testing.T) {
		const synthetic = "synthetic/adr091/**"
		cp := *idx
		cp.Records = slices.Clone(idx.Records)
		for i := range cp.Records {
			if cp.Records[i].ID == "ADR-091" {
				cp.Records[i].AppliesTo = []string{synthetic}
			}
		}
		check(t, &cp, "synthetic/adr091/x.go", "ADR-091", map[string][]string{"ADR-095": {"ADR-091"}})
	})
}

// shippedFetcher seeds a fake fetcher with the committed index and every
// record body it lists, at admissionSHA.
func shippedFetcher(t *testing.T, idx *Index, raw []byte) *fakeFetcher {
	t.Helper()
	files := map[string]string{indexPath: string(raw)}
	for _, r := range idx.Records {
		files[r.Path] = string(readShipped(t, r.Path))
	}
	ff := newFetcher()
	ff.seed(admissionSHA, files)
	return ff
}

// TestShippedIndex_AssembleKeepsAmendedBodyAndFramesAmendments is approval
// conditions 2 and 3 on the SHIPPED records: through Assemble with ADR-040's
// operator.yaml scope, ADR-040 ranks ahead of its amendments and is shown
// whenever any amendment is (at EVERY record budget swept, the SHOWN set —
// whole then excerpts — is a prefix of [ADR-040, ADR-097, ADR-101], and no
// record is shown whole after an earlier one is excerpted, #4489); and at the
// production cap the RENDERED prompt documents carry the amendment count, the
// order clause and the per-record amendment sentences. The rendered persona
// prompt itself (personaprompt.Build) is driven by agenteval's
// TestPersonaPrompt_AmendmentFramingCrossesTheBoundary on the same files.
func TestShippedIndex_AssembleKeepsAmendedBodyAndFramesAmendments(t *testing.T) {
	idx, raw := shippedIndex(t)
	ff := shippedFetcher(t, idx, raw)
	req := request(admissionSHA)
	req.ChangePaths = []string{operatorScope}

	order := []string{"ADR-040", "ADR-097", "ADR-101"}
	for _, budget := range []int{4096, 8192, 16384, 20000, repodoc.DefaultMaxBytes, 48000, 64000} {
		sel, err := Assemble(context.Background(), resolver(ff, budget), req)
		if err != nil {
			t.Fatalf("budget %d: Assemble: %v", budget, err)
		}
		var got []string
		whole := map[string]bool{}
		for _, id := range includedIDs(sel) {
			if slices.Contains(order, id) {
				got = append(got, id)
				whole[id] = true
			}
		}
		for _, id := range excerptedIDs(sel) {
			if slices.Contains(order, id) {
				got = append(got, id)
			}
		}
		if !slices.Equal(got, order[:len(got)]) {
			t.Errorf("budget %d: shown %v (included %v, excerpted %v), want a prefix of %v: an amendment shown without the record it amends", budget, got, includedIDs(sel), excerptedIDs(sel), order)
		}
		for i := 1; i < len(got); i++ {
			if whole[got[i]] && !whole[got[i-1]] {
				t.Errorf("budget %d: %s shown whole after %s was excerpted: a lower-ranked record shown more fully than a higher-ranked one", budget, got[i], got[i-1])
			}
		}
		t.Logf("budget %d: included %v, excerpted %v, dropped %d", budget, includedIDs(sel), excerptedIDs(sel), len(sel.Dropped))
	}

	sel, err := Assemble(context.Background(), resolver(ff, 0), req)
	if err != nil {
		t.Fatalf("production cap: Assemble: %v", err)
	}
	if sel.Index.Truncated {
		t.Errorf("the shipped index was injected truncated at the production cap (%d bytes cut)", sel.Index.DroppedBytes)
	}
	if sel.Amendments != 12 {
		t.Fatalf("Amendments = %d, want 12 (ADR-066, ADR-097, ADR-101, ADR-132, ADR-097's amendment ADR-155, ADR-155's amendment ADR-168, ADR-101's amendments ADR-121, ADR-122, ADR-148, ADR-149, ADR-097's and ADR-148's amendment ADR-151, and ADR-066's amendment ADR-147)", sel.Amendments)
	}
	inc := includedIDs(sel)
	if !slices.Equal(inc[:2], []string{"ADR-040", "ADR-097"}) {
		t.Fatalf("production cap: included %v, want ADR-040 then ADR-097 first", inc)
	}
	var rendered strings.Builder
	for _, d := range sel.PromptDocuments(false) {
		rendered.WriteString(d.Body)
		rendered.WriteString("\n")
	}
	wants := []string{
		fmt.Sprintf("%d of the selected records amend a selected record, and an amended record still governs, except where an amendment decides otherwise; ", sel.Amendments),
		"an amendment ranks with the records it amends, after them",
		"Amended by ADR-066, ADR-097, ADR-101, ADR-132: it still governs, except where an amendment decides otherwise.",
		"This record was selected because it amends ADR-040; the amended record still governs except where this record decides otherwise.",
	}
	// ADR-101, whole or as its excerpt, carries its amendment sentence (#4489).
	wants = append(wants, "This record was selected because it amends ADR-040, ADR-097; the amended record still governs except where this record decides otherwise.")
	for _, w := range wants {
		if !strings.Contains(rendered.String(), w) {
			t.Errorf("the rendered decision-record documents lack %q", w)
		}
	}
}

// TestShippedIndex_ADR040ScopeShowsADR101DecisionExcerpt is #4489's done-means
// on the SHIPPED records: at the production cap, a change on ADR-040's scope
// sees ADR-040 and ADR-097 whole and ADR-101 — the newest amendment, too large
// to fit whole — as its Decision section, framed as one, instead of dropping
// it. ADR-101's Decision-only Q4 answer reaches the rendered documents, and
// its Recommendation-only Q4 question does not.
func TestShippedIndex_ADR040ScopeShowsADR101DecisionExcerpt(t *testing.T) {
	idx, raw := shippedIndex(t)
	ff := shippedFetcher(t, idx, raw)
	req := request(admissionSHA)
	req.ChangePaths = []string{operatorScope}
	sel, err := Assemble(context.Background(), resolver(ff, 0), req)
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	t.Logf("record budget %d, %d used; included %v excerpted %v dropped %v", sel.CapBytes, sel.IncludedBytes, includedIDs(sel), excerptedIDs(sel), ids(sel.Dropped))
	if got := includedIDs(sel); !slices.Equal(got, []string{"ADR-040", "ADR-097"}) {
		t.Fatalf("included %v, want [ADR-040 ADR-097]", got)
	}
	if got := excerptedIDs(sel); !slices.Equal(got, []string{"ADR-132", "ADR-155", "ADR-168", "ADR-101", "ADR-122", "ADR-149", "ADR-121", "ADR-148", "ADR-151", "ADR-066", "ADR-147"}) {
		t.Fatalf("excerpted %v, want [ADR-132 ADR-155 ADR-168 ADR-101 ADR-122 ADR-149 ADR-121 ADR-148 ADR-151 ADR-066 ADR-147] (ADR-097's amendment ADR-155 and its amendment ADR-168, ADR-101, then its amendments, ADR-148's amendment ADR-151, then ADR-066 and its amendment; dropped %v)", got, ids(sel.Dropped))
	}
	if !slices.Equal(sel.Excerpted[3].AmendsVia, []string{"ADR-040", "ADR-097"}) {
		t.Errorf("ADR-101 AmendsVia = %v, want [ADR-040 ADR-097]", sel.Excerpted[3].AmendsVia)
	}
	if slices.Contains(ids(sel.Dropped), "ADR-101") {
		t.Errorf("ADR-101 is both excerpted and dropped")
	}
	if sel.IncludedBytes > sel.CapBytes {
		t.Errorf("IncludedBytes %d over the %d-byte record budget", sel.IncludedBytes, sel.CapBytes)
	}

	docs := sel.PromptDocuments(false)
	var adr101, others strings.Builder
	var rendered strings.Builder
	for _, d := range docs {
		rendered.WriteString(d.Body)
		rendered.WriteString("\n")
		if strings.HasPrefix(d.Heading, "Decision record ADR-101") {
			adr101.WriteString(d.Heading + "\n" + d.Body)
		} else {
			others.WriteString(d.Body)
		}
	}
	// Premises: the anchors occur once in ADR-101's file, in the section the
	// assertion below relies on, and nowhere in the other shown documents.
	file := string(readShipped(t, adr101Path))
	for _, anchor := range []string{decisionOnlyAnchor, recommendationOnlyProbe} {
		if n := strings.Count(file, anchor); n != 1 {
			t.Fatalf("premise: %q occurs %d times in %s, want exactly once", anchor, n, adr101Path)
		}
		if strings.Contains(others.String(), anchor) {
			t.Fatalf("premise: %q appears outside ADR-101's document (ADR-040, ADR-097 or the index)", anchor)
		}
	}
	if strings.Contains(others.String(), "holding only the lease credential") {
		t.Fatalf("premise: the Q4 phrase appears outside ADR-101's document")
	}
	shown := adr101.String()
	if shown == "" {
		t.Fatalf("no ADR-101 document rendered")
	}
	for _, want := range []string{
		"Decision record ADR-101 — status: accepted (Decision section only)",
		decisionOnlyAnchor,
		"holding only the lease credential",
		"This record was selected because it amends ADR-040, ADR-097; the amended record still governs except where this record decides otherwise.",
		"shown as its adr-decision-section-v1 rendering, not verbatim",
	} {
		if !strings.Contains(shown, want) {
			t.Errorf("ADR-101's rendered document lacks %q", want)
		}
	}
	// The excerpt's PREAMBLE (before the Source line) names ADR-101's full
	// path and says its full text was omitted for budget (#4489 amendment
	// condition), so a reviewer can find the D1–D10 text the Decision adopts.
	preamble, _, _ := strings.Cut(shown, "Source: ")
	for _, want := range []string{
		"Its full text (" + adr101Path + "), including any Recommendation or Options section the Decision adopts by reference (such as \"D1–D10 as written\"), was omitted for budget",
		", and you cannot read it in this review: ",
	} {
		if !strings.Contains(preamble, want) {
			t.Errorf("ADR-101's excerpt preamble lacks %q:\n%s", want, preamble)
		}
	}
	if strings.Contains(shown, recommendationOnlyProbe) {
		t.Errorf("ADR-101's rendered document carries the Recommendation-only %q: the excerpt leaked Recommendation text", recommendationOnlyProbe)
	}
	all := rendered.String()
	if want := "11 of them did not fit the record budget whole and are shown below as excerpts, their Decision section only, in rank order: ADR-132, ADR-155, ADR-168, ADR-101, ADR-122, ADR-149, ADR-121, ADR-148, ADR-151, ADR-066, ADR-147. "; !strings.Contains(all, want) {
		t.Errorf("the index framing lacks %q", want)
	}
	if strings.Contains(all, "- ADR-101 (docs/adr/101-charter-authorization-mode.md") {
		t.Errorf("ADR-101 is still named as NOT INCLUDED")
	}
}

func TestShippedIndex_SelectWithNoTopicsEqualsSelect(t *testing.T) {
	idx, _ := shippedIndex(t)
	paths := []string{
		"scripts/check-adr", "docs/adr/README.md", indexPath,
		"backend/internal/decisionrecord/assemble.go", operatorScope,
		"runner/cmd/fishhawk-runner/fixupresume.go",
	}
	for _, path := range paths {
		if _, err := os.Stat(filepath.Join(shippedRepoRoot, filepath.FromSlash(path))); err != nil {
			t.Fatal(err)
		}
		checkNoTopics(t, idx, []string{path})
	}
	if checkNoTopics(t, idx, paths) == 0 {
		t.Fatal("combined shipped paths selected no records")
	}
}

func TestShippedIndex_TopicSelectsUntaggedRecord(t *testing.T) {
	idx, _ := shippedIndex(t)
	tm, err := ParseTopics([]byte(`{
		"schema_version": "adr-topics-v1",
		"topics": [
			{"name":"decision-records","paths":["docs/adr/**"],"records":["ADR-110"]},
			{"name":"frontend","paths":["frontend/**"],"records":["ADR-094"]}
		],
		"standing": ["ADR-113"]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateTopics(tm, idx); err != nil {
		t.Fatal(err)
	}
	paths := []string{"docs/adr/README.md"}
	touched, err := TouchTopics(tm, paths)
	if err != nil {
		t.Fatal(err)
	}
	got, err := SelectWithTopics(idx, touched, paths)
	if err != nil {
		t.Fatal(err)
	}
	var pathIDs []string
	var topicRank int
	for _, m := range got {
		switch m.Record.ID {
		case "ADR-110":
			if m.Record.Status != StatusAccepted || len(m.Record.AppliesTo) != 0 {
				t.Fatalf("ADR-110 must be accepted with empty applies_to, got %+v", m.Record)
			}
			checkTopicMatch(t, m, "decision-records", 1)
			topicRank = m.Rank
		case "ADR-094", "ADR-113":
			t.Errorf("unexpected selection from untouched topic or standing: %+v", m)
		}
		if m.Kind == MatchKindPath {
			pathIDs = append(pathIDs, m.Record.ID)
			if topicRank != 0 {
				t.Errorf("path match %s ranks after ADR-110", m.Record.ID)
			}
		}
	}
	want, err := Select(idx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pathIDs, "ADR-120") || !slices.Equal(pathIDs, ids(want)) || topicRank != len(want)+1 {
		t.Errorf("path matches %v, ADR-110 rank %d, want %v including ADR-120 then ADR-110", pathIDs, topicRank, ids(want))
	}
}
