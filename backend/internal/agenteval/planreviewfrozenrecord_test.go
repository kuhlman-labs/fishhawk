package agenteval

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionrecord"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
)

// ---------------------------------------------------------------------------
// ADR-113 D4 (#4639): the frozen decision-record tree, its selection digest,
// the tripwire and the freeze. Every record-file edit below is a SAME-LENGTH
// in-place byte edit, so whole/excerpt fit, section and rank cannot move.
// ---------------------------------------------------------------------------

const (
	adr002Case = "adr002-inline-sql-bypasses-sqlc"
	adr040Case = "adr040-superseded-operator-role-reliance"
	adr002Rel  = "docs/adr/002-postgres-access-layer-sqlc-pgx-vs-orm.md"
	adr101Rel  = "docs/adr/101-charter-authorization-mode.md"
)

// replaceOnce rewrites path with its single occurrence of old replaced by
// repl, failing the test unless old occurs exactly once.
func replaceOnce(t *testing.T, path, old, repl string) {
	t.Helper()
	b := mustRead(t, path)
	if n := bytes.Count(b, []byte(old)); n != 1 {
		t.Fatalf("fixture premise: %q occurs %d times in %s, want exactly once", old, n, path)
	}
	if err := os.WriteFile(path, bytes.Replace(b, []byte(old), []byte(repl), 1), 0o644); err != nil {
		t.Fatal(err)
	}
}

// appendIndexRecord appends one raw record object to the index under root.
func appendIndexRecord(t *testing.T, root, record string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(personaArchitectIndexPath))
	b := mustRead(t, path)
	i := bytes.LastIndex(b, []byte("\n  ]\n}"))
	if i < 0 {
		t.Fatalf("fixture premise: %s does not end with the records array", path)
	}
	out := append(append(append([]byte{}, b[:i]...), []byte(",\n    "+record)...), b[i:]...)
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeRecordFile(t *testing.T, root, rel, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(rel)), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func architectFingerprint(t *testing.T, in CatchRateInputs) string {
	t.Helper()
	rows, err := catchRateArmTable(in)
	if err != nil {
		t.Fatalf("arm table: %v", err)
	}
	return armRow(t, rows, ArmArchitect).fingerprint
}

func committedPersonaCase(t *testing.T, name string) PersonaCatchCase {
	t.Helper()
	for _, c := range loadCommittedPersona(t) {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("fixture premise: no committed persona case %q", name)
	return PersonaCatchCase{}
}

func mustAssemble(t *testing.T, c PersonaCatchCase, root string) *decisionrecord.Selection {
	t.Helper()
	sel, err := assembleArchitectRecord(c, root)
	if err != nil {
		t.Fatalf("assemble case %q over %s: %v", c.Name, root, err)
	}
	return sel
}

func mustDigest(t *testing.T, sel *decisionrecord.Selection) string {
	t.Helper()
	d, err := DecisionRecordSelectionDigest(sel)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func selectedIDs(sel *decisionrecord.Selection) (included, excerpted, dropped []string) {
	for _, inc := range sel.Included {
		included = append(included, inc.Record.ID)
	}
	for _, ex := range sel.Excerpted {
		excerpted = append(excerpted, ex.Record.ID)
	}
	for _, d := range sel.Dropped {
		dropped = append(dropped, d.Record.ID)
	}
	return included, excerpted, dropped
}

// dirSnapshot is every file under dir (relative path -> bytes).
func dirSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// (1) Issue AC1: an applies_to: [] ADR touching no selected record leaves the
// tripwire green and the architect arm's fingerprint byte-equal.
func TestFrozenDecisionRecord_AppliesToEmptyADRLeavesTripwireGreenAndFingerprintUnchanged(t *testing.T) {
	t.Parallel()
	in := frozenPersonaRepo(t)
	before := architectFingerprint(t, in)
	appendIndexRecord(t, in.RepoRoot, `{"id": "ADR-999", "title": "Synthetic unrelated decision", "path": "docs/adr/999-synthetic-unrelated.md", "status": "accepted", "supersedes": [], "superseded_by": [], "applies_to": []}`)
	writeRecordFile(t, in.RepoRoot, "docs/adr/999-synthetic-unrelated.md", "# ADR-999: Synthetic unrelated decision\n\n## Decision\n\nNothing.\n")
	if _, err := LoadPersonaCatchCorpus(committedPersonaCorpus, in.RepoRoot, ArmArchitect); err != nil {
		t.Fatalf("premise: the corpus loads over the edited live tree: %v", err)
	}
	if err := CheckDecisionRecordTripwire(committedPersonaCorpus, in.RepoRoot, in.DecisionRecordRoot); err != nil {
		t.Fatalf("tripwire after an applies_to: [] ADR landed: %v, want green", err)
	}
	if after := architectFingerprint(t, in); after != before {
		t.Fatalf("architect fingerprint moved from %s to %s on an applies_to: [] ADR that touches no selected record", before, after)
	}
}

// (2) A byte change to an included record trips, naming the case, the ADR, the
// half and the remedy; the arm (which renders F) is unchanged.
func TestFrozenDecisionRecord_IncludedRecordBytesChangeTripsNamingTheADR(t *testing.T) {
	t.Parallel()
	in := frozenPersonaRepo(t)
	before := architectFingerprint(t, in)
	replaceOnce(t, filepath.Join(in.RepoRoot, filepath.FromSlash(adr002Rel)), "The Go backend needs a way", "The Go backend neads a way")
	err := CheckDecisionRecordTripwire(committedPersonaCorpus, in.RepoRoot, in.DecisionRecordRoot)
	if !errors.Is(err, ErrDecisionRecordTripwire) {
		t.Fatalf("err = %v, want the tripwire refusal", err)
	}
	for _, want := range []string{`case "` + adr002Case + `"`, "ADR-002", "document bytes", "--freeze-decision-record", "FISHHAWK_AGENTEVAL_PLANREVIEW_ARMS=architect"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("tripwire error lacks %q:\n%v", want, err)
		}
	}
	if after := architectFingerprint(t, in); after != before {
		t.Errorf("architect fingerprint over F moved on a live-only edit: %s -> %s", before, after)
	}
}

// (3) An index-entry change to a selected record, with every record file
// untouched, trips naming the ADR and the index-entry half.
func TestFrozenDecisionRecord_IncludedIndexEntryChangeTripsNamingTheADR(t *testing.T) {
	t.Parallel()
	in := frozenPersonaRepo(t)
	replaceOnce(t, filepath.Join(in.RepoRoot, filepath.FromSlash(personaArchitectIndexPath)),
		`"title": "Apache 2.0 / BSL boundary for enterprise modules"`, `"title": "Apache 2.0 / BSL boundary for enterprise moduleZ"`)
	err := CheckDecisionRecordTripwire(committedPersonaCorpus, in.RepoRoot, in.DecisionRecordRoot)
	if !errors.Is(err, ErrDecisionRecordTripwire) {
		t.Fatalf("err = %v, want the tripwire refusal", err)
	}
	for _, want := range []string{"ADR-013", "index entry"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("tripwire error lacks %q:\n%v", want, err)
		}
	}
	if strings.Contains(err.Error(), "document bytes") || strings.Contains(err.Error(), "content hash") {
		t.Errorf("an index-only edit reported a record-file half:\n%v", err)
	}
}

// (4) A NON-reciprocal amendment of an included record is followed by Assemble
// (the union of AmendedBy and Amends), so it is newly selected live: trips.
func TestFrozenDecisionRecord_NewlySelectedAmendmentTripsNamingTheADR(t *testing.T) {
	t.Parallel()
	in := frozenPersonaRepo(t)
	appendIndexRecord(t, in.RepoRoot, `{"id": "ADR-998", "title": "Synthetic amendment of ADR-002", "path": "docs/adr/998-synthetic-amendment.md", "status": "accepted", "supersedes": [], "superseded_by": [], "amends": ["ADR-002"], "applies_to": []}`)
	writeRecordFile(t, in.RepoRoot, "docs/adr/998-synthetic-amendment.md", "# ADR-998: Synthetic amendment of ADR-002\n\n## Decision\n\nAmend ADR-002.\n")
	cases, err := LoadPersonaCatchCorpus(committedPersonaCorpus, in.RepoRoot, ArmArchitect)
	if err != nil {
		t.Fatalf("premise: loader mode (g) passes with ADR-002's own entry untouched: %v", err)
	}
	var c PersonaCatchCase
	for _, x := range cases {
		if x.Name == adr002Case {
			c = x
		}
	}
	inc, exc, drop := selectedIDs(mustAssemble(t, c, in.RepoRoot))
	if !slices.Contains(slices.Concat(inc, exc, drop), "ADR-998") {
		t.Fatalf("premise: ADR-998 is in the live selection for %s; got included %v excerpted %v dropped %v", adr002Case, inc, exc, drop)
	}
	err = CheckDecisionRecordTripwire(committedPersonaCorpus, in.RepoRoot, in.DecisionRecordRoot)
	if !errors.Is(err, ErrDecisionRecordTripwire) {
		t.Fatalf("err = %v, want the tripwire refusal", err)
	}
	for _, want := range []string{"ADR-998", "selected live but not frozen", "--freeze-decision-record"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("tripwire error lacks %q:\n%v", want, err)
		}
	}
}

// (5) A change to an EXCERPTED record outside its Decision section leaves the
// shown excerpt byte-equal but moves its content hash: trips naming it.
func TestFrozenDecisionRecord_ExcerptedRecordChangeOutsideDecisionTrips(t *testing.T) {
	t.Parallel()
	in := frozenPersonaRepo(t)
	c := committedPersonaCase(t, adr040Case)
	_, exc, _ := selectedIDs(mustAssemble(t, c, in.RepoRoot))
	if !slices.Contains(exc, "ADR-101") {
		t.Fatalf("premise: ADR-101 is excerpted for %s (measured at 866d30d63); excerpted %v", adr040Case, exc)
	}
	path := filepath.Join(in.RepoRoot, filepath.FromSlash(adr101Rel))
	orig := mustRead(t, path)
	replaceOnce(t, path, "Should the charter subject be classified", "Should the charter subject be classifiad")
	origEx, ok1 := decisionrecord.DecisionExcerpt(orig)
	editEx, ok2 := decisionrecord.DecisionExcerpt(mustRead(t, path))
	if !ok1 || !ok2 || !bytes.Equal(origEx, editEx) {
		t.Fatal("premise: the edit lies outside ADR-101's Decision section, so its excerpt is unchanged")
	}
	excerptOf := func(root string) repodoc.Document {
		for _, ex := range mustAssemble(t, c, root).Excerpted {
			if ex.Record.ID == "ADR-101" {
				return ex.Document
			}
		}
		t.Fatalf("premise: ADR-101 is excerpted over %s", root)
		return repodoc.Document{}
	}
	live, frozen := excerptOf(in.RepoRoot), excerptOf(in.DecisionRecordRoot)
	if live.Content != frozen.Content || live.ContentHash == frozen.ContentHash {
		t.Fatalf("premise: equal excerpt Content (%v) and differing ContentHash (%v)", live.Content == frozen.Content, live.ContentHash != frozen.ContentHash)
	}
	err := CheckDecisionRecordTripwire(committedPersonaCorpus, in.RepoRoot, in.DecisionRecordRoot)
	if !errors.Is(err, ErrDecisionRecordTripwire) {
		t.Fatalf("err = %v, want the tripwire refusal", err)
	}
	for _, want := range []string{`case "` + adr040Case + `"`, "ADR-101", "content hash"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("tripwire error lacks %q:\n%v", want, err)
		}
	}
}

// (6) The frozen tree IS the arm's render source: a byte edit in F moves the
// architect fingerprint.
func TestFrozenDecisionRecord_FrozenTreeIsTheArmRenderSource(t *testing.T) {
	t.Parallel()
	in := frozenPersonaRepo(t)
	before := architectFingerprint(t, in)
	replaceOnce(t, filepath.Join(in.DecisionRecordRoot, filepath.FromSlash(adr002Rel)), "The Go backend needs a way", "The Go backend neads a way")
	if after := architectFingerprint(t, in); after == before {
		t.Fatal("a byte edit in the frozen tree left the architect fingerprint unchanged: the arm does not render the frozen tree")
	}
}

// cloneSelection deep-copies sel's sections and their list fields.
func cloneSelection(sel *decisionrecord.Selection) *decisionrecord.Selection {
	out := *sel
	cloneMatch := func(m decisionrecord.Match) decisionrecord.Match {
		m.Via, m.AmendsVia = slices.Clone(m.Via), slices.Clone(m.AmendsVia)
		r := m.Record
		r.Supersedes, r.SupersededBy, r.Amends, r.AmendedBy, r.AppliesTo = slices.Clone(r.Supersedes), slices.Clone(r.SupersededBy), slices.Clone(r.Amends), slices.Clone(r.AmendedBy), slices.Clone(r.AppliesTo)
		m.Record = r
		return m
	}
	out.Included, out.Excerpted, out.Dropped = nil, nil, nil
	for _, inc := range sel.Included {
		out.Included = append(out.Included, decisionrecord.Included{Match: cloneMatch(inc.Match), Document: inc.Document})
	}
	for _, ex := range sel.Excerpted {
		out.Excerpted = append(out.Excerpted, decisionrecord.Included{Match: cloneMatch(ex.Match), Document: ex.Document})
	}
	for _, d := range sel.Dropped {
		out.Dropped = append(out.Dropped, cloneMatch(d))
	}
	return &out
}

// (7) Each digested field, changed alone, moves the digest; the excluded
// residual does not.
func TestDecisionRecordSelectionDigest_CoversEachRenderedField(t *testing.T) {
	t.Parallel()
	base := cloneSelection(mustAssemble(t, committedPersonaCase(t, adr040Case), committedFrozenRecordRoot))
	if len(base.Included) == 0 || len(base.Excerpted) < 2 {
		t.Fatalf("premise: %s has included and at least two excerpted records; got %d and %d", adr040Case, len(base.Included), len(base.Excerpted))
	}
	last := base.Excerpted[len(base.Excerpted)-1]
	base.Excerpted = base.Excerpted[:len(base.Excerpted)-1]
	base.Dropped = append([]decisionrecord.Match{last.Match}, base.Dropped...)
	want := mustDigest(t, base)
	for _, tc := range []struct {
		name   string
		mutate func(s *decisionrecord.Selection)
	}{
		{"included-content", func(s *decisionrecord.Selection) { s.Included[0].Document.Content += "x" }},
		{"excerpted-content-hash", func(s *decisionrecord.Selection) {
			s.Excerpted[0].Document.ContentHash = "sha256:" + strings.Repeat("0", 64)
		}},
		{"rendering", func(s *decisionrecord.Selection) { s.Excerpted[0].Document.Rendering = "other-rendering" }},
		{"document-path", func(s *decisionrecord.Selection) { s.Included[0].Document.Path = "docs/adr/000-elsewhere.md" }},
		{"commit", func(s *decisionrecord.Selection) { s.Included[0].Document.Commit = strings.Repeat("a", 40) }},
		{"truncated", func(s *decisionrecord.Selection) {
			s.Included[0].Document.Truncated = !s.Included[0].Document.Truncated
		}},
		{"index-entry", func(s *decisionrecord.Selection) { s.Included[0].Record.Title = "x" + s.Included[0].Record.Title }},
		{"rank", func(s *decisionrecord.Selection) { s.Included[0].Rank += 100 }},
		{"matched-paths", func(s *decisionrecord.Selection) { s.Included[0].MatchedPaths++ }},
		{"rank-paths", func(s *decisionrecord.Selection) { s.Included[0].RankPaths++ }},
		{"via", func(s *decisionrecord.Selection) { s.Included[0].Via = append(s.Included[0].Via, "ADR-000") }},
		{"amends-via", func(s *decisionrecord.Selection) {
			s.Included[0].AmendsVia = append(s.Included[0].AmendsVia, "ADR-000")
		}},
		{"section-move", func(s *decisionrecord.Selection) {
			n := len(s.Included) - 1
			s.Excerpted = append([]decisionrecord.Included{s.Included[n]}, s.Excerpted...)
			s.Included = s.Included[:n]
		}},
		{"promoted-amendments", func(s *decisionrecord.Selection) { s.PromotedAmendments++ }},
		{"dropped-record-path", func(s *decisionrecord.Selection) { s.Dropped[0].Record.Path = "docs/adr/000-elsewhere.md" }},
		{"dropped-index-entry", func(s *decisionrecord.Selection) { s.Dropped[0].Record.Title = "x" + s.Dropped[0].Record.Title }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := cloneSelection(base)
			tc.mutate(s)
			if got := mustDigest(t, s); got == want {
				t.Fatalf("digest unchanged by a %s change", tc.name)
			}
			if mustDigest(t, base) != want {
				t.Fatal("the mutation leaked into the base selection")
			}
		})
	}
	t.Run("excluded-residual", func(t *testing.T) {
		s := cloneSelection(base)
		s.Index.Content += "x"
		s.Index.ContentHash = "sha256:" + strings.Repeat("f", 64)
		s.TotalRecords++
		s.RecordPathConvention = "elsewhere/<NNN>.md"
		s.CapBytes++
		s.IncludedBytes++
		for i := range s.Included {
			d := &s.Included[i].Document
			d.CapBytes++
			d.OriginalBytes++
			d.RenderedBytes++
			d.DeclarationSite += " (moved)"
		}
		if got := mustDigest(t, s); got != want {
			t.Fatal("the digest moved on an excluded field (the whole index, TotalRecords, RecordPathConvention or a measurement-only field)")
		}
	})
}

// (8) Each record's rendered prompt block depends only on digested fields:
// perturbing every non-digested Document field on every shown record leaves
// Selection.PromptDocuments(false)[1:] (the arm's ungrounded render) and the
// digest unchanged. Approval condition 3: no committed selection shows a
// truncated record, so CapBytes (read only on a truncated document) is safely
// excluded.
func TestDecisionRecordSelectionDigest_RecordBlocksDependOnlyOnDigestedFields(t *testing.T) {
	t.Parallel()
	for _, c := range loadCommittedPersona(t) {
		t.Run(c.Name, func(t *testing.T) {
			sel := mustAssemble(t, c, committedFrozenRecordRoot)
			for _, sec := range selectionSections(sel) {
				for _, e := range sec.entries {
					if e.doc != nil && e.doc.Truncated {
						t.Errorf("record %s (%s) is shown truncated: Assemble's no-truncation invariant, on which the digest excludes CapBytes, does not hold", e.m.Record.ID, sec.name)
					}
				}
			}
			wantBlocks := sel.PromptDocuments(false)[1:]
			wantDigest := mustDigest(t, sel)
			p := cloneSelection(sel)
			perturb := func(d *repodoc.Document) {
				d.OriginalBytes += 7
				d.RenderedBytes += 7
				d.DroppedBytes += 7
				d.RenderingBytes += 7
				d.CapBytes += 7
				d.DeclarationSite += " (perturbed)"
				d.BaseSource = repodoc.BaseSource("perturbed")
			}
			for i := range p.Included {
				perturb(&p.Included[i].Document)
			}
			for i := range p.Excerpted {
				perturb(&p.Excerpted[i].Document)
			}
			if got := p.PromptDocuments(false)[1:]; !reflect.DeepEqual(got, wantBlocks) {
				t.Error("a record's rendered prompt block moved on a non-digested Document field: the digest does not cover every rendered input")
			}
			if got := mustDigest(t, p); got != wantDigest {
				t.Error("the digest moved on a non-digested Document field")
			}
		})
	}
}

// (9) The prompt-leak self-check over the FROZEN render.
func TestFrozenDecisionRecord_CorpusNotLeakedIntoFrozenRender(t *testing.T) {
	t.Parallel()
	cases := loadCommittedPersona(t)
	neutral := neutralPersonaCase(t)
	r, err := PersonaArmPromptWithRecord(neutral, personaTestRepoRoot, committedFrozenRecordRoot)
	if err != nil {
		t.Fatalf("neutral frozen persona render: %v", err)
	}
	for _, premise := range []string{"Reviewer persona remit: " + ArmArchitect, `"id":"ADR-094"`, "8a. **Issue fidelity**"} {
		if !strings.Contains(r.Prompt, premise) {
			t.Fatalf("fixture premise: the neutral frozen render lacks %q, so the leak check would be vacuous", premise)
		}
	}
	shown, err := catchShownText(PlanReviewCatchInput{IssueTitle: neutral.Input.IssueTitle, IssueBody: neutral.Input.IssueBody, Plan: neutral.Input.Plan})
	if err != nil {
		t.Fatal(err)
	}
	shown = normalizeLeakText(shown)
	render := normalizeLeakText(r.Prompt)
	needles := 0
	for _, c := range cases {
		for _, phrase := range c.Input.DefectPhrases {
			norm := normalizeLeakText(phrase)
			if norm == "" {
				t.Fatalf("case %q: defect phrase %q normalizes to empty", c.Name, phrase)
			}
			needles++
			if strings.Contains(shown, norm) {
				t.Fatalf("fixture premise: the neutral trigger's own text carries case %q's defect phrase %q", c.Name, phrase)
			}
			if strings.Contains(render, norm) {
				t.Errorf("case %q: defect phrase %q occurs in the neutral frozen render", c.Name, phrase)
			}
		}
	}
	if needles == 0 {
		t.Fatal("no needles: the leak check is vacuous")
	}
}

// (12) The tripwire fails closed, one distinct error per mode.
func TestDecisionRecordTripwire_FailsClosed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		break_ func(t *testing.T, in CatchRateInputs) string
		want   error
		text   string
	}{
		{"frozen index absent", func(t *testing.T, in CatchRateInputs) string {
			if err := os.Remove(filepath.Join(in.DecisionRecordRoot, filepath.FromSlash(personaArchitectIndexPath))); err != nil {
				t.Fatal(err)
			}
			return committedPersonaCorpus
		}, errFrozenIndexAbsent, "has no docs/adr/index.json"},
		{"frozen record removed", func(t *testing.T, in CatchRateInputs) string {
			if err := os.Remove(filepath.Join(in.DecisionRecordRoot, filepath.FromSlash(adr002Rel))); err != nil {
				t.Fatal(err)
			}
			return committedPersonaCorpus
		}, errFrozenAssembly, "ADR-002"},
		{"live record removed", func(t *testing.T, in CatchRateInputs) string {
			if err := os.Remove(filepath.Join(in.RepoRoot, filepath.FromSlash(adr002Rel))); err != nil {
				t.Fatal(err)
			}
			return committedPersonaCorpus
		}, errLiveAssembly, "ADR-002"},
		{"live index invalid JSON", func(t *testing.T, in CatchRateInputs) string {
			writeRecordFile(t, in.RepoRoot, personaArchitectIndexPath, "{not json")
			return committedPersonaCorpus
		}, errDecisionRecordCorpus, "parse the real decision-record index"},
		{"corpus dir absent", func(t *testing.T, in CatchRateInputs) string {
			return filepath.Join(t.TempDir(), "no-corpus")
		}, errDecisionRecordCorpus, "is absent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := frozenPersonaRepo(t)
			corpus := tc.break_(t, in)
			err := CheckDecisionRecordTripwire(corpus, in.RepoRoot, in.DecisionRecordRoot)
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.text) {
				t.Fatalf("err = %v, want %v naming %q", err, tc.want, tc.text)
			}
			if errors.Is(err, ErrDecisionRecordTripwire) {
				t.Errorf("a fail-closed mode read as a selection mismatch: %v", err)
			}
		})
	}
}

// (13) The freeze refuses the live tree as its target (the live root itself
// and its parent), and the live docs/adr — README and unselected records
// included — is left byte-identical.
func TestFreezeDecisionRecord_RefusesTheLiveTreeAsTarget(t *testing.T) {
	t.Parallel()
	in := copyPersonaRepo(t)
	liveADR := filepath.Join(in.RepoRoot, "docs", "adr")
	before := dirSnapshot(t, liveADR)
	for _, f := range []string{"README.md", "094-"} {
		found := false
		for _, k := range sortedKeys(before) {
			if strings.HasPrefix(k, f) {
				found = true
			}
		}
		if !found {
			t.Fatalf("premise: the live docs/adr carries %s*", f)
		}
	}
	for name, target := range map[string]string{"the live root": in.RepoRoot, "the parent of the live root": filepath.Dir(in.RepoRoot)} {
		t.Run(name, func(t *testing.T) {
			_, err := FreezeDecisionRecord(committedPersonaCorpus, in.RepoRoot, target)
			if !errors.Is(err, errFreezeTarget) || !strings.Contains(err.Error(), "live tree") {
				t.Errorf("freeze into %s: err = %v, want the target refusal naming the live tree", target, err)
			}
			if after := dirSnapshot(t, liveADR); !reflect.DeepEqual(after, before) {
				t.Errorf("the live docs/adr changed: before %v, after %v", sortedKeys(before), sortedKeys(after))
			}
		})
	}
}

// (14) A frozen root whose docs dir is a symlink onto the live docs is refused.
func TestFreezeDecisionRecord_RefusesASymlinkedFrozenDocsDir(t *testing.T) {
	t.Parallel()
	in := copyPersonaRepo(t)
	liveADR := filepath.Join(in.RepoRoot, "docs", "adr")
	before := dirSnapshot(t, liveADR)
	frozen := t.TempDir()
	if err := os.Symlink(filepath.Join(in.RepoRoot, "docs"), filepath.Join(frozen, "docs")); err != nil {
		t.Fatal(err)
	}
	_, err := FreezeDecisionRecord(committedPersonaCorpus, in.RepoRoot, frozen)
	if !errors.Is(err, errFreezeTarget) {
		t.Errorf("err = %v, want the target refusal", err)
	}
	if after := dirSnapshot(t, liveADR); !reflect.DeepEqual(after, before) {
		t.Errorf("the live docs/adr changed through the symlink: before %d files, after %d", len(before), len(after))
	}
}

// (15) A source that resolves outside the live docs/adr is refused before
// anything is written, even when its bytes are identical to the real record
// (so nothing downstream masks the refusal).
func TestFreezeDecisionRecord_RefusesASourceOutsideTheLiveRecord(t *testing.T) {
	t.Parallel()
	in := copyPersonaRepo(t)
	src := filepath.Join(in.RepoRoot, filepath.FromSlash(adr002Rel))
	outside := filepath.Join(t.TempDir(), "002-elsewhere.md")
	if err := os.WriteFile(outside, mustRead(t, src), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, src); err != nil {
		t.Fatal(err)
	}
	frozen := t.TempDir()
	_, err := FreezeDecisionRecord(committedPersonaCorpus, in.RepoRoot, frozen)
	if !errors.Is(err, errFreezeSource) || !strings.Contains(err.Error(), adr002Rel) || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("err = %v, want the source refusal naming %s and 'outside'", err, adr002Rel)
	}
	if _, err := os.Lstat(filepath.Join(frozen, "docs", "adr")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused freeze created %s/docs/adr (lstat: %v)", frozen, err)
	}
}

// A selected record whose index path lies outside docs/adr — even one that
// resolves into it through a symlink — is refused: the frozen tree holds only
// docs/adr.
func TestFreezeDecisionRecord_RefusesASourcePathOutsideDocsADR(t *testing.T) {
	t.Parallel()
	in := copyPersonaRepo(t)
	alias := "docs/adr-alias/002-postgres-access-layer-sqlc-pgx-vs-orm.md"
	if err := os.MkdirAll(filepath.Join(in.RepoRoot, "docs", "adr-alias"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(in.RepoRoot, filepath.FromSlash(adr002Rel)), filepath.Join(in.RepoRoot, filepath.FromSlash(alias))); err != nil {
		t.Fatal(err)
	}
	replaceOnce(t, filepath.Join(in.RepoRoot, filepath.FromSlash(personaArchitectIndexPath)), `"path": "`+adr002Rel+`"`, `"path": "`+alias+`"`)
	frozen := t.TempDir()
	_, err := FreezeDecisionRecord(committedPersonaCorpus, in.RepoRoot, frozen)
	if !errors.Is(err, errFreezeSource) || !strings.Contains(err.Error(), alias) || !strings.Contains(err.Error(), "not under docs/adr/") {
		t.Fatalf("err = %v, want the source refusal naming %s", err, alias)
	}
	if _, err := os.Lstat(filepath.Join(frozen, "docs", "adr")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused freeze created %s/docs/adr (lstat: %v)", frozen, err)
	}
}

// An empty frozen root is refused (it would otherwise resolve to the working
// directory).
func TestFreezeDecisionRecord_RefusesAnEmptyRoot(t *testing.T) {
	in := copyPersonaRepo(t)
	corpus, err := filepath.Abs(committedPersonaCorpus)
	if err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	t.Chdir(cwd)
	if _, err := FreezeDecisionRecord(corpus, in.RepoRoot, ""); !errors.Is(err, errFreezeTarget) || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("err = %v, want the empty-root refusal", err)
	}
	if _, err := os.Lstat(filepath.Join(cwd, "docs")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused freeze wrote under the working directory (lstat: %v)", err)
	}
}

// chdirForTest makes dir the working directory for the rest of t and restores
// the previous one at cleanup. A test calling it must not be parallel.
func chdirForTest(t *testing.T, dir string) {
	t.Helper()
	prev, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(prev); err != nil {
			t.Errorf("restore the working directory %s: %v", prev, err)
		}
	})
}

// relativeLiveRoot is the relative live root these tests freeze from: the
// working directory is <live>/docs, as `catchrategate --repo-root ..` run from
// backend/.
const relativeLiveRoot = ".."

// A freeze from a RELATIVE live root writes exactly the file set and bytes a
// freeze from the equivalent absolute root writes: every source resolves from
// the guard's absolute live root, never the raw relative one, which no source
// could lie within the absolute live docs/adr from. Not parallel: it changes
// the working directory.
func TestFreezeDecisionRecord_RelativeLiveRootMatchesAbsolute(t *testing.T) {
	in := copyPersonaRepo(t)
	corpus, err := filepath.Abs(committedPersonaCorpus)
	if err != nil {
		t.Fatal(err)
	}
	absFrozen := t.TempDir()
	absWritten, err := FreezeDecisionRecord(corpus, in.RepoRoot, absFrozen)
	if err != nil {
		t.Fatalf("freeze from the absolute live root %s: %v", in.RepoRoot, err)
	}
	chdirForTest(t, filepath.Join(in.RepoRoot, "docs"))
	relInfo, err := os.Stat(relativeLiveRoot)
	if err != nil {
		t.Fatal(err)
	}
	absInfo, err := os.Stat(in.RepoRoot)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.IsAbs(relativeLiveRoot) || !os.SameFile(relInfo, absInfo) {
		t.Fatalf("premise: %q is a relative path naming the live root %s", relativeLiveRoot, in.RepoRoot)
	}
	relFrozen := t.TempDir()
	relWritten, err := FreezeDecisionRecord(corpus, relativeLiveRoot, relFrozen)
	if err != nil {
		t.Fatalf("freeze from the relative live root %q: %v; want the same freeze as from %s", relativeLiveRoot, err, in.RepoRoot)
	}
	if !slices.Equal(relWritten, absWritten) {
		t.Errorf("relative-root freeze wrote %v, absolute-root freeze wrote %v", relWritten, absWritten)
	}
	want := dirSnapshot(t, filepath.Join(absFrozen, "docs", "adr"))
	got := dirSnapshot(t, filepath.Join(relFrozen, "docs", "adr"))
	if !slices.Equal(sortedKeys(got), sortedKeys(want)) {
		t.Fatalf("relative-root frozen docs/adr %v != absolute-root %v", sortedKeys(got), sortedKeys(want))
	}
	for name := range want {
		if got[name] != want[name] {
			t.Errorf("relative-root freeze of %s differs from the absolute-root bytes", name)
		}
	}
	if !slices.Contains(relWritten, personaArchitectIndexPath) || !slices.Contains(relWritten, adr002Rel) {
		t.Errorf("written %v lacks the index or ADR-002", relWritten)
	}
}

// The source-confinement and target refusals still fire from a relative live
// root, each naming its own offending path, and nothing is written. Not
// parallel: it changes the working directory.
func TestFreezeDecisionRecord_RelativeLiveRootKeepsTheRefusals(t *testing.T) {
	corpus, err := filepath.Abs(committedPersonaCorpus)
	if err != nil {
		t.Fatal(err)
	}
	const alias = "docs/adr-alias/002-postgres-access-layer-sqlc-pgx-vs-orm.md"
	for _, tc := range []struct {
		name string
		// setup breaks the live copy and returns the frozen root (relative
		// to <live>/docs when relative).
		setup func(t *testing.T, live string) string
		want  error
		text  []string
	}{
		{"a source symlinked outside the live docs/adr", func(t *testing.T, live string) string {
			src := filepath.Join(live, filepath.FromSlash(adr002Rel))
			outside := filepath.Join(t.TempDir(), "002-elsewhere.md")
			if err := os.WriteFile(outside, mustRead(t, src), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(src); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, src); err != nil {
				t.Fatal(err)
			}
			return t.TempDir()
		}, errFreezeSource, []string{adr002Rel, "outside"}},
		{"a source path outside docs/adr", func(t *testing.T, live string) string {
			if err := os.MkdirAll(filepath.Join(live, "docs", "adr-alias"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(live, filepath.FromSlash(adr002Rel)), filepath.Join(live, filepath.FromSlash(alias))); err != nil {
				t.Fatal(err)
			}
			replaceOnce(t, filepath.Join(live, filepath.FromSlash(personaArchitectIndexPath)), `"path": "`+adr002Rel+`"`, `"path": "`+alias+`"`)
			return t.TempDir()
		}, errFreezeSource, []string{alias, "not under docs/adr/"}},
		{"the live root as the target", func(t *testing.T, live string) string {
			return relativeLiveRoot
		}, errFreezeTarget, []string{"live tree"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := copyPersonaRepo(t)
			frozen := tc.setup(t, in.RepoRoot)
			liveADR := filepath.Join(in.RepoRoot, "docs", "adr")
			before := dirSnapshot(t, liveADR)
			chdirForTest(t, filepath.Join(in.RepoRoot, "docs"))
			written, err := FreezeDecisionRecord(corpus, relativeLiveRoot, frozen)
			if !errors.Is(err, tc.want) || written != nil {
				t.Fatalf("freeze from %q = %v, %v; want %v and nothing written", relativeLiveRoot, written, err, tc.want)
			}
			for _, s := range tc.text {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("err = %v, want it to name %q", err, s)
				}
			}
			if filepath.IsAbs(frozen) {
				if _, err := os.Lstat(filepath.Join(frozen, "docs", "adr")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the refused freeze created %s/docs/adr (lstat: %v)", frozen, err)
				}
			}
			if after := dirSnapshot(t, liveADR); !reflect.DeepEqual(after, before) {
				t.Errorf("the live docs/adr changed: before %v, after %v", sortedKeys(before), sortedKeys(after))
			}
		})
	}
}

// (16) The freeze replaces the frozen docs/adr wholesale: a stale file is
// gone, and the tree holds exactly the written set.
func TestFreezeDecisionRecord_ReplacesStaleFiles(t *testing.T) {
	t.Parallel()
	in := copyPersonaRepo(t)
	frozen := t.TempDir()
	if err := os.MkdirAll(filepath.Join(frozen, "docs", "adr"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeRecordFile(t, frozen, "docs/adr/999-stale.md", "stale\n")
	written, err := FreezeDecisionRecord(committedPersonaCorpus, in.RepoRoot, frozen)
	if err != nil {
		t.Fatal(err)
	}
	got := sortedKeys(dirSnapshot(t, filepath.Join(frozen, "docs", "adr")))
	var want []string
	for _, p := range written {
		want = append(want, strings.TrimPrefix(p, "docs/adr/"))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("frozen docs/adr = %v, want exactly the written set %v", got, want)
	}
	if slices.Contains(got, "999-stale.md") {
		t.Fatal("the stale file survived the freeze")
	}
	if !slices.Contains(written, personaArchitectIndexPath) || !slices.Contains(written, adr002Rel) {
		t.Errorf("written %v lacks the index or ADR-002", written)
	}
}

// (17) The committed frozen tree's file set is its own freeze: freezing from a
// live root made of docs/review plus the COMMITTED frozen docs/adr reproduces
// its exact file set (byte equality is tautological because the input comes
// from the committed tree itself; drift from the live tree is caught by the
// tripwire).
func TestFreezeDecisionRecord_CommittedTreeIsItsOwnFreeze(t *testing.T) {
	t.Parallel()
	live := t.TempDir()
	for rel, src := range map[string]string{
		"docs/review": filepath.Join(personaTestRepoRoot, "docs", "review"),
		"docs/adr":    filepath.Join(committedFrozenRecordRoot, "docs", "adr"),
	} {
		for name, b := range dirSnapshot(t, src) {
			dst := filepath.Join(live, filepath.FromSlash(rel), filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dst, []byte(b), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	frozen := t.TempDir()
	if _, err := FreezeDecisionRecord(committedPersonaCorpus, live, frozen); err != nil {
		t.Fatal(err)
	}
	want := dirSnapshot(t, filepath.Join(committedFrozenRecordRoot, "docs", "adr"))
	got := dirSnapshot(t, filepath.Join(frozen, "docs", "adr"))
	if !reflect.DeepEqual(sortedKeys(got), sortedKeys(want)) {
		t.Fatalf("re-freeze file set %v != committed %v: the committed tree carries a file the freeze does not write, or lacks one", sortedKeys(got), sortedKeys(want))
	}
	for name := range want {
		if got[name] != want[name] {
			t.Errorf("re-freeze of %s differs from the committed bytes", name)
		}
	}
}

// ---------------------------------------------------------------------------
// Fail-closed and diagnosis branches. Each case pins the branch's own error
// (errors.Is, the *fs.PathError it wraps, or its own message) or diagnosis
// line, never "some error".
// ---------------------------------------------------------------------------

// A nil selection is refused, never digested as empty.
func TestDecisionRecordSelectionDigest_NilSelectionFailsClosed(t *testing.T) {
	t.Parallel()
	d, err := DecisionRecordSelectionDigest(nil)
	if err == nil || !strings.Contains(err.Error(), "decision-record selection digest: no selection") || d != "" {
		t.Fatalf("DecisionRecordSelectionDigest(nil) = %q, %v; want the no-selection refusal", d, err)
	}
}

// An invalid FROZEN index is a frozen-assembly failure carrying the remedy,
// never a live-assembly failure or a selection mismatch.
func TestDecisionRecordTripwire_InvalidFrozenIndexIsAFrozenAssemblyFailure(t *testing.T) {
	t.Parallel()
	in := frozenPersonaRepo(t)
	writeRecordFile(t, in.DecisionRecordRoot, personaArchitectIndexPath, "{not json")
	err := CheckDecisionRecordTripwire(committedPersonaCorpus, in.RepoRoot, in.DecisionRecordRoot)
	if !errors.Is(err, errFrozenAssembly) || !strings.Contains(err.Error(), "--freeze-decision-record") {
		t.Fatalf("err = %v, want errFrozenAssembly carrying the re-freeze remedy", err)
	}
	if errors.Is(err, errLiveAssembly) || errors.Is(err, ErrDecisionRecordTripwire) {
		t.Errorf("an invalid frozen index read as a live failure or a selection mismatch: %v", err)
	}
}

func syntheticMatch(id string, rank int) decisionrecord.Match {
	return decisionrecord.Match{
		Record:       decisionrecord.Record{ID: id, Title: "Record " + id, Path: "docs/adr/" + id + ".md", Status: decisionrecord.StatusAccepted},
		Rank:         rank,
		MatchedPaths: 1,
		RankPaths:    1,
	}
}

func syntheticShown(m decisionrecord.Match) decisionrecord.Included {
	return decisionrecord.Included{Match: m, Document: repodoc.Document{
		Path: m.Record.Path, Commit: "commit", ContentHash: "sha256:" + m.Record.ID, Content: "# " + m.Record.ID + "\n",
	}}
}

// syntheticSelection is one included and one dropped record.
func syntheticSelection() *decisionrecord.Selection {
	return &decisionrecord.Selection{
		Included: []decisionrecord.Included{syntheticShown(syntheticMatch("ADR-001", 1))},
		Dropped:  []decisionrecord.Match{syntheticMatch("ADR-002", 2)},
	}
}

// diagnoseSelectionDiff names a record selected only on the frozen side, a
// rank-key difference, a record-path difference and a promoted-amendment
// difference, each of which also moves the selection digest.
func TestDiagnoseSelectionDiff_NamesEachDifference(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(frozen *decisionrecord.Selection)
		want   string
	}{
		{"selected frozen but not live", func(f *decisionrecord.Selection) {
			f.Dropped = append(f.Dropped, syntheticMatch("ADR-003", 3))
		}, "ADR-003: selected frozen but not live"},
		{"rank keys", func(f *decisionrecord.Selection) { f.Included[0].MatchedPaths = 2 }, "ADR-001: entry differs: rank keys"},
		{"record path", func(f *decisionrecord.Selection) { f.Included[0].Record.Path = "docs/adr/001-moved.md" }, "ADR-001: entry differs: record path"},
		{"promoted amendments", func(f *decisionrecord.Selection) { f.PromotedAmendments = 1 }, "promoted amendments differ (live 0, frozen 1)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live, frozen := syntheticSelection(), syntheticSelection()
			tc.mutate(frozen)
			if mustDigest(t, live) == mustDigest(t, frozen) {
				t.Fatalf("premise: the %s difference leaves the selection digest unchanged", tc.name)
			}
			got, err := diagnoseSelectionDiff(live, frozen)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, []string{tc.want}) {
				t.Errorf("diagnosis = %q, want exactly [%q]", got, tc.want)
			}
		})
	}
}

// With no ADR-level difference (a shown and a dropped record, both
// identical), the diagnosis still reports the digest difference, never an
// empty list.
func TestDiagnoseSelectionDiff_UnexplainedDifferenceIsNeverDropped(t *testing.T) {
	t.Parallel()
	got, err := diagnoseSelectionDiff(syntheticSelection(), syntheticSelection())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"entry digest differs (no ADR-level half explains the selection digest difference)"}
	if !slices.Equal(got, want) {
		t.Errorf("diagnosis = %q, want %q", got, want)
	}
}

// A record shown on one side and dropped on the other is named as such, and
// two dropped entries compare on their Match alone.
func TestDifferingHalves_ShownVersusDropped(t *testing.T) {
	t.Parallel()
	shown := syntheticShown(syntheticMatch("ADR-001", 1))
	got, err := differingHalves(selectionEntry{m: shown.Match, doc: &shown.Document}, selectionEntry{m: shown.Match})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"shown vs dropped"}) {
		t.Errorf("shown vs dropped halves = %q, want [shown vs dropped]", got)
	}
	got, err = differingHalves(selectionEntry{m: shown.Match}, selectionEntry{m: shown.Match})
	if err != nil || len(got) != 0 {
		t.Errorf("two identical dropped entries: halves = %q, err = %v; want none", got, err)
	}
}

// requirePathError asserts err wraps an *fs.PathError with op and path whose
// cause is cause.
func requirePathError(t *testing.T, err error, op, path string, cause error) {
	t.Helper()
	var pe *fs.PathError
	if !errors.As(err, &pe) || pe.Op != op || pe.Path != path || !errors.Is(err, cause) {
		t.Fatalf("err = %v, want a %s %s path error caused by %v", err, op, path, cause)
	}
	if !strings.HasPrefix(err.Error(), "agenteval: freeze decision record: ") {
		t.Errorf("err = %v, want the freeze prefix", err)
	}
}

// The target guard fails closed, naming the root it could not resolve, on an
// absent live root, a live root with no docs/adr, a frozen root under a
// regular file and a frozen root whose docs is a regular file; nothing is
// written.
func TestFreezeDecisionRecord_FailsClosedOnUnresolvableRoots(t *testing.T) {
	t.Parallel()
	in := copyPersonaRepo(t)
	plainFile := filepath.Join(t.TempDir(), "plain-file")
	if err := os.WriteFile(plainFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	docsIsAFile := t.TempDir()
	writeRecordFile(t, docsIsAFile, "docs", "not a directory\n")
	for _, tc := range []struct {
		name, live, frozen, want string
		cause                    error
	}{
		{"live root absent", filepath.Join(t.TempDir(), "no-live"), t.TempDir(), "freeze decision record: live root", os.ErrNotExist},
		{"live root without docs/adr", t.TempDir(), t.TempDir(), "freeze decision record: live docs/adr under", os.ErrNotExist},
		{"frozen root under a regular file", in.RepoRoot, filepath.Join(plainFile, "frozen"), "freeze decision record: frozen root", syscall.ENOTDIR},
		{"frozen docs is a regular file", in.RepoRoot, docsIsAFile, "freeze decision record: frozen docs/adr under", syscall.ENOTDIR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			written, err := FreezeDecisionRecord(committedPersonaCorpus, tc.live, tc.frozen)
			if !errors.Is(err, tc.cause) || !strings.Contains(err.Error(), tc.want) || written != nil {
				t.Fatalf("freeze = %v, %v; want %q caused by %v and nothing written", written, err, tc.want, tc.cause)
			}
			if errors.Is(err, errFreezeTarget) || errors.Is(err, errFreezeSource) {
				t.Errorf("an unresolvable root read as a guard refusal: %v", err)
			}
		})
	}
	if b := mustRead(t, filepath.Join(docsIsAFile, "docs")); string(b) != "not a directory\n" {
		t.Errorf("the refused freeze rewrote %s/docs", docsIsAFile)
	}
}

// An absent corpus fails the freeze after the guard and before anything is
// written.
func TestFreezeDecisionRecord_AbsentCorpusFailsBeforeWriting(t *testing.T) {
	t.Parallel()
	in := copyPersonaRepo(t)
	frozen := t.TempDir()
	_, err := FreezeDecisionRecord(filepath.Join(t.TempDir(), "no-corpus"), in.RepoRoot, frozen)
	if err == nil || !strings.HasPrefix(err.Error(), "agenteval: freeze decision record: ") || !strings.Contains(err.Error(), "is absent") {
		t.Fatalf("err = %v, want the freeze's corpus-load failure naming the absent corpus", err)
	}
	if errors.Is(err, errFreezeTarget) || errors.Is(err, errFreezeSource) {
		t.Errorf("an absent corpus read as a guard refusal: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(frozen, "docs")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the failed freeze created %s/docs (lstat: %v)", frozen, err)
	}
}

// skipUnlessModeBitsEnforced skips when a write into a 0o555 directory
// succeeds (a root test process), where the permission branches cannot fire.
func skipUnlessModeBitsEnforced(t *testing.T) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0o755) }()
	if err := os.WriteFile(filepath.Join(dir, "probe"), nil, 0o644); err == nil {
		t.Skip("permission bits are not enforced for this process")
	}
}

// restoreWritable makes every directory under root writable again at cleanup,
// so t.TempDir's own cleanup can remove a tree a test left read-only.
func restoreWritable(t *testing.T, root string) {
	t.Cleanup(func() {
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = os.Chmod(p, 0o755)
			}
			return nil
		})
	})
}

// A freeze whose swap cannot create its temp dir fails, and the previous tree
// is untouched.
func TestFreezeDecisionRecord_SwapFailureFailsTheFreeze(t *testing.T) {
	t.Parallel()
	skipUnlessModeBitsEnforced(t)
	in := copyPersonaRepo(t)
	frozen := t.TempDir()
	docs := filepath.Join(frozen, "docs")
	if err := os.Mkdir(docs, 0o555); err != nil {
		t.Fatal(err)
	}
	restoreWritable(t, frozen)
	written, err := FreezeDecisionRecord(committedPersonaCorpus, in.RepoRoot, frozen)
	if written != nil {
		t.Errorf("a failed swap reported written paths %v", written)
	}
	var pe *fs.PathError
	if !errors.As(err, &pe) || pe.Op != "mkdir" || filepath.Dir(pe.Path) != docs || !strings.HasPrefix(filepath.Base(pe.Path), ".adr-freeze-") || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("err = %v, want the swap's temp-dir creation under %s refused", err, docs)
	}
	if _, err := os.Lstat(filepath.Join(docs, "adr")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the failed swap created %s/adr (lstat: %v)", docs, err)
	}
}

// swapFrozenADR fails closed on each write error and leaves the previous
// frozen docs/adr in place.
func TestSwapFrozenADR_FailsClosedOnWriteErrors(t *testing.T) {
	t.Parallel()
	t.Run("frozen root is a regular file", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "plain-file")
		if err := os.WriteFile(root, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		err := swapFrozenADR(root, map[string][]byte{personaArchitectIndexPath: []byte("{}")})
		requirePathError(t, err, "mkdir", root, syscall.ENOTDIR)
	})
	// seedPrevious is a frozen root holding a previous docs/adr/keep.md.
	seedPrevious := func(t *testing.T) (root, keep string) {
		root = t.TempDir()
		keep = filepath.Join(root, "docs", "adr", "keep.md")
		if err := os.MkdirAll(filepath.Dir(keep), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keep, []byte("previous\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return root, keep
	}
	requirePrevious := func(t *testing.T, root, keep string) {
		t.Helper()
		if b, err := os.ReadFile(keep); err != nil || string(b) != "previous\n" {
			t.Errorf("the previous tree did not survive the failed swap: %q, %v", b, err)
		}
		left, err := filepath.Glob(filepath.Join(root, "docs", ".adr-freeze-*"))
		if err != nil || len(left) != 0 {
			t.Errorf("the failed swap left %v (glob err %v)", left, err)
		}
	}
	t.Run("a record directory collides with a regular file", func(t *testing.T) {
		root, keep := seedPrevious(t)
		blocker := filepath.Join(root, "docs", "blocker")
		if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		err := swapFrozenADR(root, map[string][]byte{"docs/adr/../blocker/x.md": []byte("x")})
		requirePathError(t, err, "mkdir", blocker, syscall.ENOTDIR)
		requirePrevious(t, root, keep)
	})
	t.Run("a record path names the tree itself", func(t *testing.T) {
		root, keep := seedPrevious(t)
		err := swapFrozenADR(root, map[string][]byte{"docs/adr/": []byte("x")})
		var pe *fs.PathError
		if !errors.As(err, &pe) || pe.Op != "open" || !strings.HasPrefix(filepath.Base(pe.Path), ".adr-freeze-") || !errors.Is(err, syscall.EISDIR) {
			t.Fatalf("err = %v, want the record write onto the temp dir refused (EISDIR)", err)
		}
		requirePrevious(t, root, keep)
	})
	t.Run("the previous tree cannot be removed", func(t *testing.T) {
		skipUnlessModeBitsEnforced(t)
		root, _ := seedPrevious(t)
		sealed := filepath.Join(root, "docs", "adr", "sealed")
		if err := os.Mkdir(sealed, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sealed, "f.md"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(sealed, 0o555); err != nil {
			t.Fatal(err)
		}
		restoreWritable(t, root)
		err := swapFrozenADR(root, map[string][]byte{personaArchitectIndexPath: []byte("{}\n")})
		if err == nil || !strings.Contains(err.Error(), "freeze decision record: remove the previous tree: ") || !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("err = %v, want the previous-tree removal refused", err)
		}
		if b := mustRead(t, filepath.Join(root, filepath.FromSlash(personaArchitectIndexPath))); string(b) != "{}\n" {
			t.Errorf("the new tree was not swapped in before the removal failed: %q", b)
		}
	})
}

// TestFrozenDecisionRecord_RefusesLiveAliasAndSymlinks pins #5771: both
// CheckDecisionRecordTripwire and catchRateArmTable must fail closed when the
// frozen decision-record root aliases the live tree (repo root, symlinked root,
// symlinked docs or docs/adr) or carries a symlinked index.json or individual
// frozen record file.
func TestFrozenDecisionRecord_RefusesLiveAliasAndSymlinks(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(t *testing.T, in *CatchRateInputs)
	}{
		{
			name: "frozen root equals live repo root",
			setup: func(_ *testing.T, in *CatchRateInputs) {
				in.DecisionRecordRoot = in.RepoRoot
			},
		},
		{
			name: "frozen root symlinked to live repo root",
			setup: func(t *testing.T, in *CatchRateInputs) {
				link := filepath.Join(t.TempDir(), "live-link")
				if err := os.Symlink(in.RepoRoot, link); err != nil {
					t.Fatal(err)
				}
				in.DecisionRecordRoot = link
			},
		},
		{
			name: "frozen docs symlinked to live docs",
			setup: func(t *testing.T, in *CatchRateInputs) {
				frozen := t.TempDir()
				if err := os.Symlink(filepath.Join(in.RepoRoot, "docs"), filepath.Join(frozen, "docs")); err != nil {
					t.Fatal(err)
				}
				in.DecisionRecordRoot = frozen
			},
		},
		{
			name: "frozen docs/adr symlinked to live docs/adr",
			setup: func(t *testing.T, in *CatchRateInputs) {
				frozen := t.TempDir()
				if err := os.MkdirAll(filepath.Join(frozen, "docs"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(in.RepoRoot, "docs", "adr"), filepath.Join(frozen, "docs", "adr")); err != nil {
					t.Fatal(err)
				}
				in.DecisionRecordRoot = frozen
			},
		},
		{
			name: "frozen docs/adr symlinked to non-live directory",
			setup: func(t *testing.T, in *CatchRateInputs) {
				other := filepath.Join(t.TempDir(), "other-adr")
				if err := os.MkdirAll(other, 0o755); err != nil {
					t.Fatal(err)
				}
				frozen := t.TempDir()
				if err := os.MkdirAll(filepath.Join(frozen, "docs"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(other, filepath.Join(frozen, "docs", "adr")); err != nil {
					t.Fatal(err)
				}
				in.DecisionRecordRoot = frozen
			},
		},
		{
			name: "frozen index.json symlinked to live index.json",
			setup: func(t *testing.T, in *CatchRateInputs) {
				frozenIdx := filepath.Join(in.DecisionRecordRoot, filepath.FromSlash(personaArchitectIndexPath))
				if err := os.Remove(frozenIdx); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(in.RepoRoot, filepath.FromSlash(personaArchitectIndexPath)), frozenIdx); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "frozen individual record symlinked to live record",
			setup: func(t *testing.T, in *CatchRateInputs) {
				frozenRec := filepath.Join(in.DecisionRecordRoot, filepath.FromSlash(adr002Rel))
				if err := os.Remove(frozenRec); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(in.RepoRoot, filepath.FromSlash(adr002Rel)), frozenRec); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := frozenPersonaRepo(t)
			tc.setup(t, &in)

			tripErr := CheckDecisionRecordTripwire(committedPersonaCorpus, in.RepoRoot, in.DecisionRecordRoot)
			if !errors.Is(tripErr, errFrozenRootAlias) {
				t.Errorf("CheckDecisionRecordTripwire err = %v, want errFrozenRootAlias", tripErr)
			}
			if errors.Is(tripErr, ErrDecisionRecordTripwire) {
				t.Errorf("alias/symlink refusal must not read as a selection mismatch: %v", tripErr)
			}

			_, armErr := catchRateArmTable(in)
			if !errors.Is(armErr, errFrozenRootAlias) {
				t.Errorf("catchRateArmTable err = %v, want errFrozenRootAlias", armErr)
			}
		})
	}

	t.Run("empty frozen root on tripwire", func(t *testing.T) {
		t.Parallel()
		in := frozenPersonaRepo(t)
		err := CheckDecisionRecordTripwire(committedPersonaCorpus, in.RepoRoot, "")
		if !errors.Is(err, errFrozenRootAlias) {
			t.Fatalf("CheckDecisionRecordTripwire(empty) err = %v, want errFrozenRootAlias", err)
		}
	})

	t.Run("frozen docs is a regular file (ENOTDIR on docs/adr)", func(t *testing.T) {
		t.Parallel()
		in := frozenPersonaRepo(t)
		frozen := t.TempDir()
		if err := os.WriteFile(filepath.Join(frozen, "docs"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		err := CheckDecisionRecordTripwire(committedPersonaCorpus, in.RepoRoot, frozen)
		if !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("err = %v, want ENOTDIR", err)
		}
	})

	t.Run("unreadable live root surfaces underlying error", func(t *testing.T) {
		t.Parallel()
		missing := filepath.Join(t.TempDir(), "no-such-live-root")
		err := checkFrozenRootNotLiveAlias(missing, t.TempDir())
		if err == nil || errors.Is(err, errFrozenRootAlias) {
			t.Fatalf("err = %v, want non-alias underlying error", err)
		}
	})

	t.Run("missing docs/adr falls through to errFrozenIndexAbsent", func(t *testing.T) {
		t.Parallel()
		in := frozenPersonaRepo(t)
		err := CheckDecisionRecordTripwire(committedPersonaCorpus, in.RepoRoot, t.TempDir())
		if !errors.Is(err, errFrozenIndexAbsent) {
			t.Fatalf("err = %v, want errFrozenIndexAbsent", err)
		}
	})

	t.Run("unreadable frozen docs/adr fails closed", func(t *testing.T) {
		skipUnlessModeBitsEnforced(t)
		in := frozenPersonaRepo(t)
		frozenADR := filepath.Join(in.DecisionRecordRoot, "docs", "adr")
		if err := os.Chmod(frozenADR, 0o000); err != nil {
			t.Fatal(err)
		}
		restoreWritable(t, in.DecisionRecordRoot)
		err := CheckDecisionRecordTripwire(committedPersonaCorpus, in.RepoRoot, in.DecisionRecordRoot)
		if !errors.Is(err, errFrozenRootAlias) {
			t.Fatalf("err = %v, want errFrozenRootAlias", err)
		}
	})
}

// TestFreezeDecisionRecord_GuardDisjunctsAndHardening pins #5772:
//   - the 2nd disjunct (frozenRoot = <live>/docs/adr) and 3rd disjunct
//     (frozen docs/adr symlinked to <live>/docs) on their own;
//   - os.SameFile refusal on case-variant spellings on case-insensitive FS;
//   - refusing an existing target docs/adr holding non-freeze content
//     (README.md, arbitrary files, subdirectories, or another checkout with .git);
//   - resolving a relative frozenRoot against the physical working directory
//     under a symlinked cwd.
func TestFreezeDecisionRecord_GuardDisjunctsAndHardening(t *testing.T) {
	t.Run("2nd disjunct: frozenRoot equals live docs/adr", func(t *testing.T) {
		t.Parallel()
		in := copyPersonaRepo(t)
		liveADR := filepath.Join(in.RepoRoot, "docs", "adr")
		before := dirSnapshot(t, liveADR)
		_, err := FreezeDecisionRecord(committedPersonaCorpus, in.RepoRoot, liveADR)
		if !errors.Is(err, errFreezeTarget) {
			t.Fatalf("err = %v, want errFreezeTarget", err)
		}
		if after := dirSnapshot(t, liveADR); !reflect.DeepEqual(after, before) {
			t.Errorf("live docs/adr changed: before %v, after %v", sortedKeys(before), sortedKeys(after))
		}
	})

	t.Run("3rd disjunct: frozen docs/adr symlinked to live docs", func(t *testing.T) {
		t.Parallel()
		in := copyPersonaRepo(t)
		liveADR := filepath.Join(in.RepoRoot, "docs", "adr")
		before := dirSnapshot(t, liveADR)
		frozen := t.TempDir()
		if err := os.MkdirAll(filepath.Join(frozen, "docs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(in.RepoRoot, "docs"), filepath.Join(frozen, "docs", "adr")); err != nil {
			t.Fatal(err)
		}
		_, err := FreezeDecisionRecord(committedPersonaCorpus, in.RepoRoot, frozen)
		if !errors.Is(err, errFreezeTarget) {
			t.Fatalf("err = %v, want errFreezeTarget", err)
		}
		if after := dirSnapshot(t, liveADR); !reflect.DeepEqual(after, before) {
			t.Errorf("live docs/adr changed: before %v, after %v", sortedKeys(before), sortedKeys(after))
		}
	})

	t.Run("case-variant live root refused via os.SameFile", func(t *testing.T) {
		t.Parallel()
		in := copyPersonaRepo(t)
		base := t.TempDir()
		mixedLive := filepath.Join(base, "LiveRepo")
		if err := os.Rename(in.RepoRoot, mixedLive); err != nil {
			t.Fatal(err)
		}
		altCase := filepath.Join(base, "liverepo")
		infoLive, err := os.Stat(mixedLive)
		if err != nil {
			t.Fatal(err)
		}
		infoAlt, err := os.Stat(altCase)
		if err != nil || !os.SameFile(infoLive, infoAlt) {
			t.Skip("filesystem is case-sensitive")
		}
		liveADR := filepath.Join(mixedLive, "docs", "adr")
		before := dirSnapshot(t, liveADR)
		_, err = FreezeDecisionRecord(committedPersonaCorpus, mixedLive, altCase)
		if !errors.Is(err, errFreezeTarget) {
			t.Fatalf("case-variant freeze err = %v, want errFreezeTarget", err)
		}
		if after := dirSnapshot(t, liveADR); !reflect.DeepEqual(after, before) {
			t.Errorf("live docs/adr changed on case-variant target")
		}
	})

	t.Run("target holding non-freeze content refused", func(t *testing.T) {
		t.Parallel()
		in := copyPersonaRepo(t)
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T, targetRoot string)
			want  string
		}{
			{
				name: "README.md in target docs/adr",
				setup: func(t *testing.T, targetRoot string) {
					adrDir := filepath.Join(targetRoot, "docs", "adr")
					if err := os.MkdirAll(adrDir, 0o755); err != nil {
						t.Fatal(err)
					}
					writeRecordFile(t, targetRoot, "docs/adr/README.md", "# ADR index\n")
				},
				want: "README.md",
			},
			{
				name: "non-freeze file in target docs/adr",
				setup: func(t *testing.T, targetRoot string) {
					adrDir := filepath.Join(targetRoot, "docs", "adr")
					if err := os.MkdirAll(adrDir, 0o755); err != nil {
						t.Fatal(err)
					}
					writeRecordFile(t, targetRoot, "docs/adr/draft-notes.txt", "uncommitted notes\n")
				},
				want: "draft-notes.txt",
			},
			{
				name: "subdirectory in target docs/adr",
				setup: func(t *testing.T, targetRoot string) {
					if err := os.MkdirAll(filepath.Join(targetRoot, "docs", "adr", "archive"), 0o755); err != nil {
						t.Fatal(err)
					}
				},
				want: "archive",
			},
			{
				name: "another checkout root carrying .git",
				setup: func(t *testing.T, targetRoot string) {
					if err := os.WriteFile(filepath.Join(targetRoot, ".git"), []byte("gitdir: /tmp/other\n"), 0o644); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(filepath.Join(targetRoot, "docs", "adr"), 0o755); err != nil {
						t.Fatal(err)
					}
					writeRecordFile(t, targetRoot, "docs/adr/094-unselected.md", "# ADR-094\n")
				},
				want: ".git",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				target := t.TempDir()
				tc.setup(t, target)
				before := dirSnapshot(t, filepath.Join(target, "docs", "adr"))
				_, err := FreezeDecisionRecord(committedPersonaCorpus, in.RepoRoot, target)
				if !errors.Is(err, errFreezeTarget) || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err = %v, want errFreezeTarget naming %q", err, tc.want)
				}
				if after := dirSnapshot(t, filepath.Join(target, "docs", "adr")); !reflect.DeepEqual(after, before) {
					t.Errorf("refused target changed: before %v, after %v", sortedKeys(before), sortedKeys(after))
				}
			})
		}
	})
}

// TestFreezeDecisionRecord_SymlinkedCWDResolvesPhysically pins #5772: under a
// symlinked working directory, a relative frozenRoot using ".." must be checked
// and written against the physical working directory rather than lexical PWD.
// Not parallel: mutates process cwd.
func TestFreezeDecisionRecord_SymlinkedCWDResolvesPhysically(t *testing.T) {
	in := copyPersonaRepo(t)
	corpus, err := filepath.Abs(committedPersonaCorpus)
	if err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(in.RepoRoot, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	otherDir := t.TempDir()
	cwdLink := filepath.Join(otherDir, "linked-sub")
	if err := os.Symlink(subDir, cwdLink); err != nil {
		t.Fatal(err)
	}
	liveADR := filepath.Join(in.RepoRoot, "docs", "adr")
	before := dirSnapshot(t, liveADR)

	chdirForTest(t, cwdLink)
	// Force PWD to the symlink path so os.Getwd() returns cwdLink (mirroring a
	// shell whose working directory is a symlinked path).
	t.Setenv("PWD", cwdLink)

	_, err = FreezeDecisionRecord(corpus, in.RepoRoot, "..")
	if !errors.Is(err, errFreezeTarget) {
		t.Fatalf("FreezeDecisionRecord under symlinked cwd err = %v, want errFreezeTarget", err)
	}
	if after := dirSnapshot(t, liveADR); !reflect.DeepEqual(after, before) {
		t.Errorf("live docs/adr changed under symlinked cwd")
	}
}

// TestSameOrAncestorBySameFile pins the os.SameFile helper independently of
// filesystem case-sensitivity so both macOS and Linux exercise its true/false
// branches.
func TestSameOrAncestorBySameFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	child := filepath.Join(root, "docs", "adr")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	if !sameOrAncestorBySameFile(child, root) {
		t.Fatalf("expected %s to have ancestor %s via os.SameFile", child, root)
	}
	if !sameOrAncestorBySameFile(filepath.Join(child, "does-not-exist", "nested"), child) {
		t.Fatalf("expected non-existent descendant of %s to match via ancestor", child)
	}
	if sameOrAncestorBySameFile(t.TempDir(), root) {
		t.Fatalf("unrelated temp dirs must not match")
	}
	if sameOrAncestorBySameFile(child, filepath.Join(root, "missing")) {
		t.Fatalf("missing target b must return false")
	}
}

// TestCheckFreezeTargetContents_RefusesSymlinkedTargetAndTopicsAllowed pins
// the remaining branches of checkFreezeTargetContents: a symlinked target
// docs/adr is refused, and a directory holding index.json + topics.yaml + a
// numbered ADR is allowed.
func TestCheckFreezeTargetContents_RefusesSymlinkedTargetAndTopicsAllowed(t *testing.T) {
	t.Parallel()
	t.Run("symlinked target docs/adr refused", func(t *testing.T) {
		target := t.TempDir()
		other := t.TempDir()
		if err := os.MkdirAll(filepath.Join(target, "docs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(other, filepath.Join(target, "docs", "adr")); err != nil {
			t.Fatal(err)
		}
		if err := checkFreezeTargetContents(target); !errors.Is(err, errFreezeTarget) {
			t.Fatalf("err = %v, want errFreezeTarget", err)
		}
	})
	t.Run("topics.yaml and numbered ADRs allowed", func(t *testing.T) {
		target := t.TempDir()
		adrDir := filepath.Join(target, "docs", "adr")
		if err := os.MkdirAll(adrDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeRecordFile(t, target, "docs/adr/index.json", "{}")
		writeRecordFile(t, target, "docs/adr/topics.yaml", "topics: []\n")
		writeRecordFile(t, target, "docs/adr/002-example.md", "# ADR-002\n")
		if err := checkFreezeTargetContents(target); err != nil {
			t.Fatalf("valid freeze target refused: %v", err)
		}
	})
	t.Run("stat and read errors surface underlying cause", func(t *testing.T) {
		plainFile := filepath.Join(t.TempDir(), "plain")
		if err := os.WriteFile(plainFile, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := checkFreezeTargetContents(plainFile); !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("plainFile root err = %v, want ENOTDIR", err)
		}
		docsFile := t.TempDir()
		writeRecordFile(t, docsFile, "docs", "not-a-dir")
		if err := checkFreezeTargetContents(docsFile); !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("docs-as-file err = %v, want ENOTDIR", err)
		}
		skipUnlessModeBitsEnforced(t)
		unreadable := t.TempDir()
		adrDir := filepath.Join(unreadable, "docs", "adr")
		if err := os.MkdirAll(adrDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(adrDir, 0o000); err != nil {
			t.Fatal(err)
		}
		restoreWritable(t, unreadable)
		if err := checkFreezeTargetContents(unreadable); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("unreadable docs/adr err = %v, want ErrPermission", err)
		}
	})
}

// TestFreezeDecisionRecord_PostSwapTripwireFailureAndSwapRollback pins the two
// previously uncovered failure branches (#5772):
//  1. FreezeDecisionRecord's post-swap tripwire returning an error surfaces
//     both the written paths and the wrapped "not selection-equivalent" error.
//  2. swapFrozenADR failing on the final os.Rename(tmp, target) rolls back the
//     previous docs/adr byte-for-byte and leaves no .adr-freeze-* dirs behind.
func TestFreezeDecisionRecord_PostSwapTripwireFailureAndSwapRollback(t *testing.T) {
	t.Parallel()
	t.Run("post-swap tripwire failure returns paths and wrapped error", func(t *testing.T) {
		t.Parallel()
		in := copyPersonaRepo(t)
		frozen := t.TempDir()
		injected := fmt.Errorf("%w: injected post-swap mismatch", ErrDecisionRecordTripwire)
		paths, err := freezeDecisionRecordWith(committedPersonaCorpus, in.RepoRoot, frozen, func(_, _, _ string) error {
			return injected
		})
		if !errors.Is(err, ErrDecisionRecordTripwire) || !strings.Contains(err.Error(), "the written tree is not selection-equivalent") {
			t.Fatalf("err = %v, want wrapped ErrDecisionRecordTripwire naming not selection-equivalent", err)
		}
		if len(paths) == 0 || !slices.Contains(paths, personaArchitectIndexPath) {
			t.Fatalf("paths = %v, want non-empty written paths including %s", paths, personaArchitectIndexPath)
		}
		if _, statErr := os.Stat(filepath.Join(frozen, filepath.FromSlash(personaArchitectIndexPath))); statErr != nil {
			t.Fatalf("expected written tree on disk despite post-swap error: %v", statErr)
		}
	})

	t.Run("swapFrozenADR rolls back previous tree when final rename fails", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		adrDir := filepath.Join(root, "docs", "adr")
		if err := os.MkdirAll(adrDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeRecordFile(t, root, "docs/adr/index.json", `{"prior":true}`)
		writeRecordFile(t, root, "docs/adr/002-prior.md", "prior-content\n")
		before := dirSnapshot(t, adrDir)

		renameCalls := 0
		err := swapFrozenADRWith(root, map[string][]byte{
			personaArchitectIndexPath: []byte(`{"new":true}`),
		}, func(oldpath, newpath string) error {
			renameCalls++
			if renameCalls == 2 {
				return errors.New("injected final rename failure")
			}
			return os.Rename(oldpath, newpath)
		})
		if err == nil || !strings.Contains(err.Error(), "swap in the new tree") || !strings.Contains(err.Error(), "injected final rename failure") {
			t.Fatalf("err = %v, want swap-in error wrapping injected failure", err)
		}
		if after := dirSnapshot(t, adrDir); !reflect.DeepEqual(after, before) {
			t.Fatalf("previous docs/adr was not restored byte-for-byte: got %v, want %v", after, before)
		}
		docsEntries, err := os.ReadDir(filepath.Join(root, "docs"))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range docsEntries {
			if strings.HasPrefix(e.Name(), ".adr-freeze-") {
				t.Errorf("leftover temp dir %q after rollback", e.Name())
			}
		}
	})
}
