package agenteval

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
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

// (16) The freeze replaces the frozen docs/adr wholesale: a stale file is
// gone, and the tree holds exactly the written set.
func TestFreezeDecisionRecord_ReplacesStaleFiles(t *testing.T) {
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

// (17) The committed frozen tree is its own freeze: freezing from a live root
// made of docs/review plus the COMMITTED frozen docs/adr reproduces it exactly.
func TestFreezeDecisionRecord_CommittedTreeIsItsOwnFreeze(t *testing.T) {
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
