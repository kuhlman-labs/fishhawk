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
// past its injection cap fails verify here.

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

// shippedLinks is the E78.13 / #4471 encoding docs/adr/README.md § "Amendment
// relation" records. A record not listed here is not pinned.
var shippedLinks = map[string]struct{ supersedes, supersededBy, amends, amendedBy []string }{
	"ADR-040": {nil, nil, nil, []string{"ADR-066", "ADR-097", "ADR-101", "ADR-132"}},
	"ADR-082": {nil, nil, nil, []string{"ADR-125"}},
	"ADR-087": {nil, []string{"ADR-094"}, nil, []string{"ADR-100"}},
	"ADR-089": {nil, nil, nil, []string{"ADR-097", "ADR-101", "ADR-148", "ADR-155"}},
	"ADR-091": {nil, nil, nil, []string{"ADR-095", "ADR-140"}},
	"ADR-094": {[]string{"ADR-087"}, nil, nil, []string{"ADR-100", "ADR-115", "ADR-151", "ADR-154"}},
	"ADR-095": {nil, nil, []string{"ADR-091"}, nil},
	"ADR-097": {nil, nil, []string{"ADR-040", "ADR-089"}, []string{"ADR-101", "ADR-148", "ADR-151", "ADR-155"}},
	"ADR-098": {[]string{"ADR-096"}, nil, nil, []string{"ADR-124"}},
	"ADR-100": {nil, nil, []string{"ADR-087", "ADR-094"}, nil},
	"ADR-101": {nil, nil, []string{"ADR-040", "ADR-085", "ADR-089", "ADR-097"}, []string{"ADR-121", "ADR-122", "ADR-148", "ADR-149"}},
	// Amendments recorded under the upkeep rule since #4471.
	"ADR-022": {nil, nil, nil, []string{"ADR-045", "ADR-104"}},
	"ADR-024": {nil, nil, nil, []string{"ADR-104"}},
	"ADR-025": {nil, nil, nil, []string{"ADR-107"}},
	"ADR-050": {nil, nil, nil, []string{"ADR-103", "ADR-162"}},
	"ADR-057": {[]string{"ADR-061"}, nil, nil, []string{"ADR-105", "ADR-147"}},
	"ADR-061": {[]string{"ADR-058"}, []string{"ADR-057"}, nil, []string{"ADR-105"}},
	"ADR-085": {nil, nil, nil, []string{"ADR-101", "ADR-122"}},
	"ADR-093": {[]string{"ADR-090", "ADR-092"}, nil, nil, []string{"ADR-109", "ADR-112", "ADR-115", "ADR-150", "ADR-151", "ADR-152", "ADR-157"}},
	"ADR-103": {nil, nil, []string{"ADR-050"}, []string{"ADR-126"}},
	"ADR-104": {nil, nil, []string{"ADR-022", "ADR-024"}, []string{"ADR-151"}},
	"ADR-105": {nil, nil, []string{"ADR-057", "ADR-061"}, nil},
	"ADR-107": {nil, nil, []string{"ADR-025"}, nil},
	"ADR-109": {nil, nil, []string{"ADR-093"}, []string{"ADR-150", "ADR-152"}},
	"ADR-041": {nil, nil, []string{"ADR-032"}, []string{"ADR-116"}},
	"ADR-055": {nil, nil, nil, []string{"ADR-113", "ADR-132"}},
	"ADR-063": {nil, nil, nil, []string{"ADR-115", "ADR-149", "ADR-161"}},
	"ADR-068": {nil, nil, nil, []string{"ADR-118"}},
	"ADR-084": {nil, nil, nil, []string{"ADR-118", "ADR-120", "ADR-139", "ADR-143", "ADR-147"}},
	"ADR-092": {[]string{"ADR-090"}, []string{"ADR-093"}, nil, []string{"ADR-115", "ADR-150", "ADR-157"}},
	"ADR-112": {nil, nil, []string{"ADR-093"}, []string{"ADR-115", "ADR-121", "ADR-150", "ADR-157"}},
	"ADR-113": {nil, nil, []string{"ADR-055"}, []string{"ADR-120", "ADR-123", "ADR-139", "ADR-148"}},
	"ADR-115": {nil, nil, []string{"ADR-063", "ADR-092", "ADR-093", "ADR-094", "ADR-112"}, []string{"ADR-116", "ADR-149", "ADR-150"}},
	"ADR-116": {nil, nil, []string{"ADR-041", "ADR-115"}, nil},
	"ADR-117": {nil, nil, nil, []string{"ADR-118", "ADR-126"}},
	"ADR-118": {nil, nil, []string{"ADR-068", "ADR-084", "ADR-117"}, []string{"ADR-121", "ADR-122", "ADR-129"}},
	"ADR-121": {nil, nil, []string{"ADR-101", "ADR-112", "ADR-118"}, []string{"ADR-148"}},
	"ADR-122": {nil, nil, []string{"ADR-085", "ADR-101", "ADR-118"}, []string{"ADR-149"}},
	"ADR-123": {nil, nil, []string{"ADR-020", "ADR-113"}, []string{"ADR-132", "ADR-148"}},
	"ADR-124": {nil, nil, []string{"ADR-098"}, nil},
	"ADR-125": {nil, nil, []string{"ADR-082"}, []string{"ADR-128"}},
	"ADR-126": {nil, nil, []string{"ADR-103", "ADR-117"}, []string{"ADR-148"}},
	"ADR-042": {nil, nil, nil, []string{"ADR-119"}},
	"ADR-119": {nil, nil, []string{"ADR-042"}, []string{"ADR-149"}},
	"ADR-120": {nil, nil, []string{"ADR-084", "ADR-113"}, nil},
	// ADR-127 to ADR-139, ratified 2026-11-03/04 (relations from their record-metadata lines, ADR-113 D3).
	"ADR-128": {nil, nil, []string{"ADR-125"}, nil},
	"ADR-129": {nil, nil, []string{"ADR-118"}, nil},
	"ADR-130": {nil, nil, []string{"ADR-080"}, nil},
	"ADR-131": {nil, nil, []string{"ADR-073"}, nil},
	"ADR-132": {nil, nil, []string{"ADR-038", "ADR-040", "ADR-049", "ADR-051", "ADR-053", "ADR-055", "ADR-079", "ADR-123"}, []string{"ADR-148"}},
	"ADR-133": {nil, nil, []string{"ADR-053"}, nil},
	"ADR-135": {nil, nil, []string{"ADR-065"}, nil},
	"ADR-136": {nil, nil, []string{"ADR-079"}, nil},
	"ADR-137": {nil, nil, []string{"ADR-073"}, nil},
	"ADR-138": {[]string{"ADR-001"}, nil, []string{"ADR-003", "ADR-009", "ADR-016", "ADR-073"}, nil},
	"ADR-139": {nil, nil, []string{"ADR-084", "ADR-113"}, nil},
	"ADR-001": {nil, []string{"ADR-138"}, nil, nil},
	// ADR-140, ratified 2026-11-05 (relations from its record-metadata line, ADR-113 D3).
	"ADR-140": {nil, nil, []string{"ADR-091"}, nil},
	// ADR-141, ratified 2026-11-04 (relations from its record-metadata line, ADR-113 D3).
	"ADR-141": {nil, nil, []string{"ADR-035"}, nil},
	"ADR-035": {nil, nil, nil, []string{"ADR-141"}},
	// ADR-142, ratified 2026-11-06 (relations from its record-metadata line, ADR-113 D3).
	"ADR-142": {nil, nil, []string{"ADR-090"}, []string{"ADR-150"}},
	// ADR-143, ratified 2026-11-12 (relations from its record-metadata line, ADR-113 D3).
	"ADR-143": {nil, nil, []string{"ADR-084"}, []string{"ADR-148", "ADR-151"}},
	// ADR-145, ratified 2026-11-13 (relations from its record-metadata line, ADR-113 D3).
	"ADR-145": {nil, nil, []string{"ADR-144"}, nil},
	"ADR-144": {nil, nil, nil, []string{"ADR-145"}},
	"ADR-090": {[]string{"ADR-043"}, []string{"ADR-092", "ADR-093", "ADR-096"}, nil, []string{"ADR-142", "ADR-150", "ADR-152", "ADR-157"}},
	// The Captain's 2026-11-14 #5271 rulings: the D13 clarification lines and ADR-123 A1 (docs/adr/README.md
	// "Amendment relation").
	"ADR-009": {nil, nil, nil, []string{"ADR-073", "ADR-138"}},
	"ADR-020": {nil, nil, nil, []string{"ADR-123"}},
	"ADR-034": {nil, nil, nil, []string{"ADR-073"}},
	"ADR-045": {nil, nil, []string{"ADR-022"}, nil},
	"ADR-066": {nil, nil, []string{"ADR-040"}, []string{"ADR-147"}},
	"ADR-072": {nil, nil, nil, []string{"ADR-074", "ADR-147"}},
	"ADR-073": {nil, nil, []string{"ADR-009", "ADR-034"}, []string{"ADR-131", "ADR-137", "ADR-138"}},
	"ADR-074": {nil, nil, []string{"ADR-072"}, []string{"ADR-147"}},
	// ADR-147, ratified 2026-11-14 (relations from its record-metadata line, ADR-113 D3).
	"ADR-147": {nil, nil, []string{"ADR-027", "ADR-057", "ADR-062", "ADR-066", "ADR-072", "ADR-074", "ADR-078", "ADR-084"}, nil},
	// ADR-148 and ADR-149, ratified 2026-11-14 (relations from their record-metadata lines, ADR-113 D3).
	"ADR-148": {nil, nil, []string{"ADR-019", "ADR-083", "ADR-089", "ADR-097", "ADR-101", "ADR-113", "ADR-121", "ADR-123", "ADR-126", "ADR-132", "ADR-143"}, []string{"ADR-151"}},
	"ADR-149": {nil, nil, []string{"ADR-028", "ADR-029", "ADR-063", "ADR-101", "ADR-115", "ADR-119", "ADR-122"}, nil},
	// ADR-150, ratified 2026-11-28 (relations from its record-metadata line, ADR-113 D3).
	"ADR-150": {nil, nil, []string{"ADR-090", "ADR-092", "ADR-093", "ADR-109", "ADR-112", "ADR-115", "ADR-142"}, []string{"ADR-156"}},
	// ADR-151, ADR-152 and ADR-153, ratified 2026-11-29 (relations from their record-metadata lines, ADR-113 D3).
	"ADR-151": {nil, nil, []string{"ADR-080", "ADR-081", "ADR-093", "ADR-094", "ADR-097", "ADR-104", "ADR-143", "ADR-148"}, nil},
	"ADR-152": {nil, nil, []string{"ADR-017", "ADR-090", "ADR-093", "ADR-109"}, []string{"ADR-156"}},
	"ADR-153": {nil, nil, []string{"ADR-080", "ADR-099"}, []string{"ADR-155"}},
	// ADR-154, ratified 2026-11-29 (relations from its record-metadata line, ADR-113 D3).
	"ADR-154": {nil, nil, []string{"ADR-094"}, []string{"ADR-161"}},
	// ADR-155, ratified 2026-11-29 (relations from its record-metadata line, ADR-113 D3).
	"ADR-155": {nil, nil, []string{"ADR-080", "ADR-081", "ADR-089", "ADR-097", "ADR-099", "ADR-153"}, nil},
	// ADR-156, ratified 2026-11-29 (relations from its record-metadata line, ADR-113 D3).
	"ADR-156": {nil, nil, []string{"ADR-150", "ADR-152"}, nil},
	// ADR-157, ratified 2026-11-30 (relations from its record-metadata line, ADR-113 D3).
	"ADR-157": {nil, nil, []string{"ADR-090", "ADR-092", "ADR-093", "ADR-112"}, nil},
	// ADR-161, ratified 2026-12-03 (relations from its record-metadata line, ADR-113 D3).
	"ADR-161": {nil, nil, []string{"ADR-063", "ADR-154"}, nil},
	// ADR-162, ratified 2026-12-05 (relations from its record-metadata line, ADR-113 D3).
	"ADR-162": {nil, nil, []string{"ADR-050"}, nil},
	// The Captain's 2026-10-23 status rulings (ADR-041 amends ADR-032).
	"ADR-032": {nil, nil, nil, []string{"ADR-041"}},
}

// TestShippedIndex_EncodesAmendments pins the exact four link lists of every
// re-encoded record, as the strict parser reads them from the committed index.
func TestShippedIndex_EncodesAmendments(t *testing.T) {
	idx, _ := shippedIndex(t)
	byID := map[string]Record{}
	for _, r := range idx.Records {
		byID[r.ID] = r
	}
	norm := func(s []string) []string {
		if len(s) == 0 {
			return nil
		}
		return s
	}
	for id, want := range shippedLinks {
		r, ok := byID[id]
		if !ok {
			t.Errorf("%s is absent from the shipped index", id)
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
				t.Errorf("%s %s = %v, want %v (docs/adr/README.md § \"Amendment relation\")", id, f.field, f.got, f.want)
			}
		}
	}
}

// injectedIndexHeadroom returns how many bytes raw is SHOWN as in a prompt —
// its RenderIndex rendering, which is what Assemble derives the index document
// from (#4478) — and the default injection cap minus that.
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
	return len(rendered), repodoc.DefaultMaxBytes - len(rendered)
}

// TestShippedIndex_WithinInjectionCap is #4471's approval condition 9,
// retargeted by #4478: the committed index's COMPACT RENDERING fits repodoc's
// default injection cap, so it is never shown truncated. Every path that
// injects docs/adr/index.json goes through decisionrecord.Assemble, which shows
// RenderIndex's rendering and never the raw file: the architect persona's
// decision_record (backend/internal/server/reviewer_persona.go) and the
// catch-rate harness's persona arm (backend/internal/agenteval/planreviewpersona.go).
// So the RENDERING, not the raw bytes, is what must fit. The synthetic arm is
// the shipped index re-encoded PRETTY: its raw bytes exceed the cap while its
// rendering does not, so a check that measured the raw file again would fail
// it. The next record that crosses the cap fails here and is an operator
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
	if len(pretty) <= repodoc.DefaultMaxBytes {
		t.Fatalf("premise: the pretty re-encoding is %d bytes, want > the %d-byte cap", len(pretty), repodoc.DefaultMaxBytes)
	}
	for _, tc := range []struct {
		name string
		raw  []byte
	}{{"shipped", raw}, {"shipped re-encoded pretty (raw over the cap)", pretty}} {
		shown, headroom := injectedIndexHeadroom(t, tc.raw)
		t.Logf("%s %s: %d raw bytes, rendering %d bytes, cap %d, headroom %d bytes", tc.name, indexPath, len(tc.raw), shown, repodoc.DefaultMaxBytes, headroom)
		if headroom < 0 {
			t.Fatalf("%s %s renders to %d bytes, %d over repodoc.DefaultMaxBytes (%d): the index would be injected truncated; a more compact index format (or a larger cap) is an operator decision",
				tc.name, indexPath, shown, -headroom, repodoc.DefaultMaxBytes)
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
	if sel.Amendments != 11 {
		t.Fatalf("Amendments = %d, want 11 (ADR-066, ADR-097, ADR-101, ADR-132, ADR-097's amendment ADR-155, ADR-101's amendments ADR-121, ADR-122, ADR-148, ADR-149, ADR-097's and ADR-148's amendment ADR-151, and ADR-066's amendment ADR-147)", sel.Amendments)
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
	if got := excerptedIDs(sel); !slices.Equal(got, []string{"ADR-132", "ADR-155", "ADR-101", "ADR-122", "ADR-149", "ADR-121", "ADR-148", "ADR-151", "ADR-066", "ADR-147"}) {
		t.Fatalf("excerpted %v, want [ADR-132 ADR-155 ADR-101 ADR-122 ADR-149 ADR-121 ADR-148 ADR-151 ADR-066 ADR-147] (ADR-097's amendment ADR-155, ADR-101, then its amendments, ADR-148's amendment ADR-151, then ADR-066 and its amendment; dropped %v)", got, ids(sel.Dropped))
	}
	if !slices.Equal(sel.Excerpted[2].AmendsVia, []string{"ADR-040", "ADR-097"}) {
		t.Errorf("ADR-101 AmendsVia = %v, want [ADR-040 ADR-097]", sel.Excerpted[2].AmendsVia)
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
	if want := "10 of them did not fit the record budget whole and are shown below as excerpts, their Decision section only, in rank order: ADR-132, ADR-155, ADR-101, ADR-122, ADR-149, ADR-121, ADR-148, ADR-151, ADR-066, ADR-147. "; !strings.Contains(all, want) {
		t.Errorf("the index framing lacks %q", want)
	}
	if strings.Contains(all, "- ADR-101 (docs/adr/101-charter-authorization-mode.md") {
		t.Errorf("ADR-101 is still named as NOT INCLUDED")
	}
}
