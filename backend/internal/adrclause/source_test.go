package adrclause

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionrecord"
)

const (
	packHash = "29823ef7f96c375cbf3b2f334633fe82c02ccd65c5216e381ee10b8e481eb955"
	packLine = `- **Record metadata.** amends: ["ADR-001"]; supersedes: ["ADR-002"]; applies_to: []`
)

func hasFinding(r *Record, field, code string) bool {
	for _, f := range r.Findings {
		if f.RecordID != r.Index.ID || f.Field != field || f.Detail == "" {
			continue
		}
		for reason := range f.Incomplete {
			if reason.Code == code {
				return true
			}
		}
		for reason := range f.Conflict {
			if reason.Code == code {
				return true
			}
		}
	}
	return false
}

func setPackStatus(t *testing.T, files map[string][]byte, status string) {
	t.Helper()
	replaceFile(t, files, packPath, "status: accepted", "status: "+status)
	replaceFile(t, files, exampleIndex, `003-pack.md", "status": "accepted"`, `003-pack.md", "status": "`+status+`"`)
}

func reverseIndex(t *testing.T, files map[string][]byte) {
	t.Helper()
	var index struct {
		Version string            `json:"schema_version"`
		Records []json.RawMessage `json:"records"`
	}
	if err := json.Unmarshal(files[exampleIndex], &index); err != nil {
		t.Fatal(err)
	}
	slices.Reverse(index.Records)
	raw, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	files[exampleIndex] = raw
}

type verdictCase struct {
	name, text  string
	alternative bool
}

// Shared with the projection tests. Insert each section immediately before
// Consequences so the existing amendment and its citation stay intact.
func outcomeCases() []verdictCase {
	cases := []verdictCase{
		{"outcome reason", "### Outcome\n- Rejected because the evidence failed.", false},
		{"outcome veto", "### Outcome\n- Rejected because the Captain vetoed ADR-003.", false},
		{"outcome pair", "### Outcome\nRejected: a clear majority (three of four) and a formal veto (the Captain).", false},
		{"outcome record", "### Outcome\nRejected: a majority vote (three of four reject ADR-003) and a Captain veto (final).", false},
		{"bare dash", "### Outcome\nRejected — the evidence failed.", false},
		{"numbered veto", "### Outcome\n1. Rejected (Captain veto).", false},
		{"final date", "### Outcome\n- **Final decision.** Rejected on 2026-12-17.", false},
		{"update dash", "### Outcome\n**Update:** Rejected — evidence failed.", false},
		{"bold evidence", "### Outcome\n- **Rejected** — evidence failed.", false},
		{"withdraw", "### Outcome\nWe withdraw this decision.", false},
		{"rescind", "### Outcome\nWe rescind this ADR.", false},
		{"revoke", "### Outcome\nWe revoke this record.", false},
		{"active", "### Outcome\nThe Captain rejected this ADR.", false},
		{"passive", "### Outcome\nADR-003 is rejected.", false},
		{"majority rejects", "### Outcome\nA majority rejects this ADR.", false},
		{"named vote", "### Outcome\n**Outcome.** The Captain rejected ADR-003.", false},
		{"direct ID", "### Outcome\nWe reject ADR-003.", false},
		{"vote veto", "### Vote\nThe Captain vetoed this decision.", false},
		{"review veto", "### Review\nThis record was vetoed.", false},
		{"current ID", "### Storage\n- **Update:** We reject adr-003.", false},
		{"other ID", "### Outcome\nWe reject ADR-004.", true},
		{"longer ID", "### Outcome\nADR-0030 is rejected.", true},
		{"other subject", "### Outcome\nThe Captain rejected ADR-004 in favor of ADR-003.", true},
		{"alternative subject", "### Outcome\nWe reject the alternative in ADR-003.", true},
		{"possessive", "### Outcome\nWe reject this ADR's alternative.", true},
		{"other record label", "### Outcome\n- **ADR-004.** Rejected as unsafe.", true},
		{"lettered option", "### Storage\n- **Rejected (a):** it duplicates data.", true},
		{"styled sentence", "### Outcome\n- **We reject this ADR.** Evidence failed.", false},
		{"styled reason", "### Review\n- **Rejected as unsafe.** Evidence failed.", false},
		{"conditional suffix", "### Outcome\nWe reject ADR-003 if the vote fails.", true},
		{"local choice", "### Storage\n- **Rejected** because it duplicates data.", true},
		{"negative", "### Outcome\nThe Captain did not reject this ADR.", true},
		{"negative passive", "### Outcome\nADR-003 is not rejected.", true},
		{"conditional", "### Outcome\nIf we withdraw this decision, we must revisit storage.", true},
		{"hypothetical", "### Outcome\nWe would reject ADR-003.", true},
		{"quoted vote", "### Outcome\n> We reject ADR-003.\n“ADR-003 is rejected.”", true},
	}
	for _, prefix := range []string{"- Rejected", "1. Rejected", "**Update:** Rejected", "- **Rejected**"} {
		for _, suffix := range []string{"— the evidence failed.", "(the Captain vetoed ADR-003).", "2026-12-17.", "on 2026-12-17.", "as unsafe.", "for lack of support."} {
			line := prefix + " " + suffix
			cases = append(cases, verdictCase{line, "### Outcome\n" + line, false})
		}
	}
	return cases
}

func TestDecisionAlternatives(t *testing.T) {
	for _, label := range []string{"Rejected:", "**Rejected**:", "**Rejected:**"} {
		t.Run(label, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, "Accepted.", "Accepted.\n### Storage\n"+label+" a designated repo")
			r := recordAt(t, loadFiles(t, files), "ADR-003")
			if r.Status != "accepted" || r.Decision != "accepted" {
				t.Fatalf("alternative voted on record: %v", r.Findings)
			}
		})
	}

	const (
		pair    = "Rejected: a local copy (stale) and a remote copy (slow)."
		choice  = "## Decision addendum\n**Decided: the storage unit is the project.**\n"
		options = "**Rejected.**\n- **Per-user storage.** Duplicates data.\n- **One shared volume.** Couples projects.\n\n**Residuals.**\n- **Space.** Budget separately."
		reasons = "**Rejected.**\n- **Reason.** Risk.\n- **Second reason.** Cost.\n\n**Next steps.**\n- **Draft.** Start again."
	)
	cases := []verdictCase{
		{"decision label", "### Storage\n**Decision.** Rejected: a designated repo", false},
		{"plain bold", "### Storage\n- **Final decision** Rejected because it is slow.", false},
		{"bold pair", "### Discussion\nRejected: a **clear majority** (three) and a **formal veto** (final).", false},
		{"choice in another section", "### Approach\nWe prefer replication over the alternatives.\n### Discussion\nRejected: a **first reason** (risk) and a **second reason** (cost).", false},
		{"withdrawn preference", "### Approach\nWe prefer replication over the alternatives.\n1. We withdraw this choice.\nRejected: a **first reason** (risk) and a **second reason** (cost).", false},
		{"explicit preference", "### Approach\nWe prefer replication over the alternatives.\nRejected: a **shared volume** (risk) and a **local disk** (cost).", true},
		{"quoted choice", "### Approach\n> We prefer replication over the alternatives.\nRejected: a **first reason** (risk) and a **second reason** (cost).", false},
		{"styled vote", "### Storage\n- **Final decision.** Rejected: a designated repo", false},
		{"styled update", "### Storage\n**Update:** Rejected: a designated repo", false},
		{"numbered choice", "- **Rejected: option 1** (manual) costs too much.", true},
		{"outcome numbered choice", "### Outcome\n- **Rejected: option 1** (manual) costs too much.", false},
		{"generic bullet label", "### Storage\n- **Note.** Rejected because it is slow.", false},
		{"unlisted reason", "### Storage\nRejected because it is slow.", false},
		{"stale heading", "### Decision addendum\n## Appendix\n#### Detail\nRejected.", true},
		{"current record paired", "### Storage\nRejected: a local copy (this ADR) and a remote copy (slow).", false},
		{"reversal alone", "1. We reverse that decision and reject this ADR.", false},
		{"unlisted option", "### Storage\n**Rejected: option 1** (manual) costs too much.", false},
		{"sibling reset", "### Decision addendum\nAccepted.\n### Decision addendum\n#### Storage\n" + pair, false},
		{"record digits", "### Storage\nRejected: a reviewer queue (slow) and a local copy (reject ADR-003).", false},
		{"numbered outcome", "#### Outcome\n  2) **Rejected** because the evidence failed.", false},
		{"labelled final", "### Storage\n1. **Final decision.** Rejected because it is slow.", false},
		{"labelled update", "### Storage\n- **Update:** Rejected because it is slow.", false},
		{"outside punctuation", "### Storage\n**Final decision**: Rejected: a designated repo", false},
		{"generic label", "### Storage\n**Note.** Rejected because the evidence failed.", false},
		{"generic section", "### Discussion\n- Rejected because it is slow.", false},
		{"bare reason", "### Storage\n- Rejected because the evidence failed.", false},
		{"ambiguous pair", "### Storage\nRejected: a concern (first) and a reservation (second).", false},
		{"unscoped pair", "### Discussion\n" + pair, false},
		{"review ancestor", "### Review\n#### Details\n###### Storage\n" + pair, false},
		{"outcome ancestor", "### Outcome\n##### Storage\n- Rejected because it is slow.", false},
		{"outcome reuse", "### Outcome\nRejected: reusing the `v1` format.", false},
		{"outcome addendum", "### Outcome\n" + strings.Replace(choice, "## ", "#### ", 1) + options, false},
		{"record subject", "### Storage\n- Rejected because it conflicts with ADR-003.", false},
		{"lowercase subject", "### Storage\n- Rejected because it contradicts adr-003.", false},
		{"direct reuse", "## Decision\nAccepted.\nRejected: reusing the `v1` format.", false},
		{"record styled", "### Storage\n**Per-user storage.** Rejected because the Captain vetoed adr-003.", false},
		{"record in pair", "### Storage\nRejected: a local copy (reject ADR-003) and a remote copy (slow).", false},
		{"record in label", "### Storage\n- **ADR-003.** Rejected: a designated repo", false},
		{"record pronoun", "### Storage\n- Rejected because it invalidates this ADR.", false},
		{"other digits", "### Storage\n- Rejected because it conflicts with ADR-0030.", true},
		{"vote boundary", "### Review\n#### Notes\n### Storage\n" + pair, true},
		{"nested decision boundary", "### Decision addendum\n#### Storage\n" + pair, false},
		{"numbered option", "### Storage\n2. Rejected because it duplicates data.", true},
		{"same line withdrawal", strings.TrimSuffix(choice, "\n") + " We withdraw that choice.\n" + options, false},
		{"unrelated detail", choice + "This starts another discussion.\n" + options, false},
		{"one marked subject", "### Approach\nWe prefer replication over the alternatives.\nRejected: a **first reason** (risk) and a second reason (cost).", false},
		{"second marked subject", "### Approach\nWe prefer replication over the alternatives.\nRejected: a first reason (risk) and a **second reason** (cost).", false},
		{"reuse without omission", "### Approach reuses a plan\nRejected: a first reason (risk) and a second reason (cost).", false},
		{"omission without reuse", "### Approach\nRejected: a first reason (risk) and no second reason (cost).", false},
		{"withdrawn detail", choice + "**Update.** We withdraw that choice.\n" + options, false},
		{"quoted and fenced", "### Storage\n> Rejected.\n~~~\n### Review\nRejected.\n~~~\n" + pair, true},
		{"majority", "### Outcome\nRejected: a majority (three of four) and the Captain reject this ADR", false},
		{"voting pair", "### Outcome\nRejected: a majority (three of four) and a veto (the Captain).", false},
		{"record pair", "### Storage\nRejected: a proposal (this ADR) and a revision (too late).", false},
		{"reuse vote", "### Outcome\nRejected: reusing the `v1` format, and the Captain rejects this ADR.", false},
		{"reuse reversal", "### Storage\nRejected: reusing the `v1` format would corrupt data, so we reject this ADR.", false},
		{"reuse suffix", "### Storage\nRejected: reusing the `v1` format would corrupt data.", false},
		{"because", "Rejected because the evidence failed.", false},
		{"semicolon", "Rejected; see the review.", false},
		{"bullet", "- Rejected.", false},
		{"numbered withdrawal", choice + "1. We reverse that decision.\n" + options, false},
		{"labelled withdrawal", choice + "**Update.** We withdraw our decision.\n" + options, false},
		{"numbered because", choice + "1. We reject this ADR because the evidence failed.\n" + options, false},
		{"direct because", "We reject this ADR because the evidence failed.", false},
		{"rejection with reason", choice + "**Outcome.** We reject this record because it is unsafe.\n" + options, false},
		{"bullet and label", "- **Outcome.** We reject this ADR.", false},
		{"bullet record reason", "- Rejected because this ADR is unsafe.", false},
		{"bullet and label reason", "- **Outcome.** Rejected because the evidence failed.", false},
		{"numbered reversal", choice + "1. We reverse that decision and reject this ADR.\n" + options, false},
		{"labelled reversal", choice + "**Outcome.** We reject this ADR.\n" + options, false},
		{"reversal", "## Decision addendum\nDecided: adopt.\nWe reverse that decision and reject this ADR.\n" + reasons, false},
		{"missing description", "### Storage\nRejected: a local copy (stale) and a remote copy", false},
		{"vote", "### Final vote\n" + pair, false},
		{"direct", "## Decision\nAccepted.\n" + pair, false},
		{"reasons after choice", choice + reasons, false},
		{"first reason", choice + strings.Replace(options, "Per-user storage", "Reason", 1), false},
		{"second reason", choice + strings.Replace(options, "One shared volume", "Second reason", 1), false},
		{"no following list", choice + strings.Split(options, "\n\n")[0], false},
		{"no choice", "## Decision addendum\nDecided: adopt.\n" + options, false},
		{"new section", choice + "## Decision addendum\n" + options, false},
		{"withdrawn choice", choice + "We reverse that decision.\n" + options, false},
		{"outside addendum", strings.Replace(choice, " addendum", "", 1) + options, false},
		{"pair", "### Storage\n" + pair, true},
		{"labelled option", "### Storage\n**Per-user storage.** Rejected because it duplicates data.", true},
		{"bullet option", "### Storage\n- Rejected because it is slow.", true},
		{"Captain option", "### Storage\nRejected: a Captain-only gate (slow) and a local copy (stale).", true},
		{"reviewer option", "### Storage\nRejected: a reviewer queue (slow) and a local copy (see ADR-002).", true},
		{"negative option", "### Storage\nRejected: a local copy (stale), and no copy (slow).", true},
		{"reuse", "### Storage\nRejected: reusing the `v1` format.", true},
		{"choice details", choice + "**Mechanism.** Use one directory.\n1. Create it.\n" + options, true},
		{"choices", choice + options, true},
	}
	for _, tc := range append(cases, outcomeCases()...) {
		for _, order := range []string{"forward", "reverse"} {
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				files := readExample(t)
				if order == "reverse" {
					reverseIndex(t, files)
				}
				replaceFile(t, files, packPath, "## Consequences", tc.text+"\n\n## Consequences")
				r := recordAt(t, loadFiles(t, files), "ADR-003")
				if c := r.Selectors["ADR-003.pack"].Citation; c == nil || c.Span != (Span{24, 24}) || c.Revision != exampleCommit || !r.Valid {
					t.Fatalf("verdict changed independent citation %+v findings=%v", c, r.Findings)
				}
				if tc.alternative {
					if r.Status != "accepted" || r.Decision != "accepted" || len(r.Findings) != 0 {
						t.Fatalf("alternative voted on record: %v", r.Findings)
					}
					return
				}
				if r.Status != "unknown" || r.Decision != "unknown" || !slices.ContainsFunc(r.Findings, func(f Finding) bool {
					return f.Field == "status" && f.RecordID == "ADR-003" &&
						maps.Equal(f.Conflict, ReasonSet{{"decision_conflict", "ADR-003"}: {}}) &&
						maps.Equal(f.Incomplete, ReasonSet{{"status_uncertain", "ADR-003"}: {}})
				}) {
					t.Fatalf("rejection hidden: status=%s decision=%s findings=%v", r.Status, r.Decision, r.Findings)
				}
			})
		}
	}
}

func TestSourceIdentity(t *testing.T) {
	for _, tc := range []struct{ name, from, to, field string }{
		{"id", "id: ADR-003", "id: ADR-033", "id"},
		{"title", `title: "Pack"`, "title: Other", "title"},
		{"status", "status: accepted", "status: rejected", "status"},
		{"invalid status", "status: accepted", "status: stale", "status"},
		{"issue missing", "issue: https://forge.example/orchard/archive/issues/103\n", "", "issue"},
		{"issue zero", "issues/103", "issues/0", "issue"},
		{"issue path", "issues/103", "pull/103", "issue"},
		{"issue prefix", "https:", "HTTPS:", "issue"},
		{"issue scheme", "https:", "http:", "issue"},
		{"issue credentials", "https://forge.example/orchard/archive/issues/103", `"https://bob@forge.example/orchard/archive/issues/103"`, "issue"},
		{"issue host", "https://forge.example", "https://", "issue"},
		{"issue parse", "forge.example", "forge.example:bad", "issue"},
		{"issue fragment", "issues/103", "issues/103#note", "issue"},
		{"issue type", "issue: https://forge.example/orchard/archive/issues/103", "issue: []", "issue"},
		{"missing colon", "---\n", "---\nbad\n", "bad"},
		{"bad date", "---\n", "---\ndate: 2025-02-29\n", "date"},
		{"unknown field", "---\n", "---\ntrust: true\n", "trust"},
		{"duplicate", "---\n", "---\nid: ADR-003\n", "id"},
		{"syntax", "id: ADR", "id:  ADR", "id"},
		{"scalar", `title: "Pack"`, "title: Pack!", "title"},
		{"json", `title: "Pack"`, `title: "Pack" "`, "title"},
		{"list type", `amends: ["ADR-001"]`, "amends: ADR-001", "amends"},
		{"list ID", `amends: ["ADR-001"]`, `amends: ["ADR-01"]`, "amends"},
		{"list glob", "applies_to: []", `applies_to: ["["]`, "applies_to"},
		{"list missing", "superseded_by: []\n", "", "superseded_by"},
		{"null list", "superseded_by: []", "superseded_by: null", "superseded_by"},
		{"before H1", "---\n\n#", "---\n \n#", "h1"},
		{"H1", "# ADR-003: Pack", "# ADR-003: Pack!", "h1"},
		{"separator", "Pack\n\n##", "Pack\n##", "separator"},
		{"opening", "---\n", "--\n", "front"},
		{"closing", "\n---\n\n#", "\n--\n\n#", "front"},
		{"encoding", "Small", "\xffSmall", "source"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, tc.from, tc.to)
			if tc.name == "scalar" {
				replaceFile(t, files, packPath, "# ADR-003: Pack", "# ADR-003: Pack!")
				replaceFile(t, files, exampleIndex, `"Pack"`, `"Pack!"`)
			}
			r := recordAt(t, loadFiles(t, files), "ADR-003")
			switch tc.name {
			case "opening", "closing", "encoding", "before H1", "H1", "separator":
				if r.RegionSHA256 != "" || len(r.Region) != 0 || r.Selectors["ADR-003.pack"].Citation != nil {
					t.Fatalf("invalid boundary yielded H=%s or a citation", r.RegionSHA256)
				}
			}
			if tc.name == "issue type" && r.Source.Detail != "invalid scalar []" {
				t.Fatalf("lost scalar refusal %q", r.Source.Detail)
			}
			if tc.name == "json" && !slices.ContainsFunc(r.Findings, func(f Finding) bool {
				return f.Field == "title" && strings.Contains(f.Detail, "json")
			}) {
				t.Fatalf("lost JSON scalar error %v", r.Findings)
			}
			if (tc.name == "missing colon" || tc.name == "syntax") && !slices.ContainsFunc(r.Findings, func(f Finding) bool {
				return f.Field == tc.field && strings.Contains(f.Detail, "malformed front matter")
			}) {
				t.Fatalf("lost grammar diagnosis %v", r.Findings)
			}
			if (tc.name == "id" || tc.name == "title" || tc.name == "status") && !hasFinding(r, tc.field, "identity_mismatch") {
				t.Fatalf("lost identity conflict %v", r.Findings)
			}
			if r.Valid || r.Status != "unknown" || r.Source.State != Malformed || !hasFinding(r, tc.field, "invalid_source") || r.Declaration == nil {
				t.Fatalf("expected invalid %s got %s %s %v", tc.field, r.Source.State, r.Status, r.Findings)
			}
		})
	}
	t.Run("truncated heading", func(t *testing.T) {
		files := readExample(t)
		files[packPath], _, _ = bytes.Cut(files[packPath], []byte("# ADR-003"))
		r := recordAt(t, loadFiles(t, files), "ADR-003")
		if r.Source.State != Malformed || r.RegionSHA256 != "" || !hasFinding(r, "h1", "invalid_source") {
			t.Fatalf("truncated H1 yielded H=%s findings=%v", r.RegionSHA256, r.Findings)
		}
	})
	t.Run("no region", func(t *testing.T) {
		files := readExample(t)
		files[packPath], _, _ = bytes.Cut(files[packPath], []byte("\n## Context"))
		r := recordAt(t, loadFiles(t, files), "ADR-003")
		if r.Valid || r.RegionSHA256 != "" || !hasFinding(r, "separator", "invalid_source") {
			t.Fatalf("missing region H=%s %v", r.RegionSHA256, r.Findings)
		}
	})
	t.Run("empty region", func(t *testing.T) {
		files := readExample(t)
		files[packPath], _, _ = bytes.Cut(files[packPath], []byte("## Context"))
		r := recordAt(t, loadFiles(t, files), "ADR-003")
		if r.Source.State != Malformed || r.RegionSHA256 != "" || !hasFinding(r, "separator", "invalid_source") {
			t.Fatalf("hashed empty region %s state=%s", r.RegionSHA256, r.Source.State)
		}
	})
	t.Run("blank front", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, "---\n", "---\n\n")
		r := recordAt(t, loadFiles(t, files), "ADR-003")
		if !r.Valid || r.RegionSHA256 != packHash {
			t.Fatalf("blank front matter line changed source %v", r.Findings)
		}
	})
	t.Run("bad slug", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, exampleIndex, "003-pack.md", "003-Pack.md")
		files["policy/log/003-Pack.md"] = files[packPath]
		r := recordAt(t, loadFiles(t, files), "ADR-003")
		if r.Valid || !hasFinding(r, "path", "invalid_source") {
			t.Fatalf("wrong slug accepted %v", r.Findings)
		}
	})
	t.Run("filename", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, exampleIndex, "003-pack.md", "0030-pack.md")
		files["policy/log/0030-pack.md"] = files[packPath]
		r := recordAt(t, loadFiles(t, files), "ADR-003")
		if r.Valid || r.Status != "unknown" || !hasFinding(r, "path", "invalid_source") {
			t.Fatalf("wrong filename accepted %v", r.Findings)
		}
	})
	t.Run("document", func(t *testing.T) {
		files := readExample(t)
		files[packSidecar] = files["policy/log/clauses/001.json"]
		r := recordAt(t, loadFiles(t, files), "ADR-003")
		if r.Valid || r.Status != "accepted" || r.Declaration != nil || !strings.Contains(r.Sidecar.Detail, "adr_id mismatch") {
			t.Fatalf("wrong declaration handling %s %v", r.Status, r.Findings)
		}
	})
	for _, field := range []string{"supersedes", "superseded_by", "amends", "amended_by", "applies_to"} {
		t.Run("copy "+field, func(t *testing.T) {
			files := readExample(t)
			switch field {
			case "supersedes", "amends":
				replaceFile(t, files, packPath, field+`: ["ADR-00`, field+`: ["ADR-01`)
			case "amended_by":
				replaceFile(t, files, packPath, "---\n", "---\namended_by: [\"ADR-004\"]\n")
			case "superseded_by":
				replaceFile(t, files, packPath, "superseded_by: []", `superseded_by: ["ADR-004"]`)
			case "applies_to":
				replaceFile(t, files, packPath, "applies_to: []", `applies_to: ["more/**"]`)
			}
			r := recordAt(t, loadFiles(t, files), "ADR-003")
			if !hasFinding(r, field, "copy_mismatch") || r.Status != "accepted" || r.RegionSHA256 != packHash {
				t.Fatalf("lost copy mismatch or identity %s %v", r.Status, r.Findings)
			}
		})
	}
	for _, label := range []string{"proposed", "rejected"} {
		for _, remove := range []bool{false, true} {
			name := label
			if remove {
				name += " removed"
			}
			for _, links := range []string{"matching", "empty"} {
				for _, order := range []string{"forward", "reverse"} {
					t.Run(name+"/"+links+"/"+order, func(t *testing.T) {
						checkPackCopies(t, label, remove, links, order)
					})
				}
			}
		}
	}
	for _, tc := range []struct{ name, label, decision, want string }{
		{"listed acceptance", "accepted", "- Accepted.", "unknown"},
		{"styled recorded", "accepted", "**Recorded 2026-04-30.** Use storage.", "accepted"},
		{"active", "accepted", "**Accepted 2026-12-11** by the Captain.", "accepted"},
		{"ratified", "accepted", "Ratified by the Captain.", "accepted"},
		{"approved", "accepted", "Approved as drafted.", "accepted"},
		{"recorded", "accepted", "Recorded 2026-04-30.", "accepted"},
		{"decided", "accepted", "Decided 2026-12-13.", "accepted"},
		{"adopt", "accepted", "Adopt option X.", "accepted"},
		{"actual proposal", "proposed", "Proposed.", "proposed"},
		{"withdrawal alone", "rejected", "We withdraw this decision.", "unknown"},
		{"actual rejection", "rejected", "**Rejected**.", "rejected"},
		{"record rejection", "rejected", "Rejected: the proposal lacks evidence.", "rejected"},
		{"nested Decision rejection", "rejected", "Pending.\n### Decision addendum\nRejected: insufficient evidence.", "rejected"},
		{"nested conflict", "accepted", "Accepted.\n### Review\nRejected.", "unknown"},
		{"standalone rejection", "rejected", "## Decision addendum\n**Rejected.**", "rejected"},
		{"addendum conflict", "accepted", "## Decision addendum\nDecided: adopt.\n**Rejected.**", "unknown"},
		{"unaccepted option", "rejected", "Pending.\n### Storage\nRejected: a designated repo", "rejected"},
		{"unrelated acceptance", "accepted", "Accepted.\n## Decision addendum\n### Storage\nRejected: a designated repo", "unknown"},
		{"nested reason", "accepted", "Pending.\n### Outcome\nRejected: a material risk", "unknown"},
		{"undecided addendum", "accepted", "Accepted.\n## Decision addendum\n**Rejected.**\n- **Reason.** Risk.", "unknown"},
		{"reasons after vote", "accepted", "Accepted.\n**Rejected.**\n- **Reason.** Risk.", "unknown"},
		{"rejection with reasons", "rejected", "**Rejected.**\n- **Reason.** Insufficient evidence.", "rejected"},
		{"supersession", "superseded", "Superseded by ADR-004.", "superseded"},
		{"ambiguous", "rejected", "_To be recorded._", "unknown"},
		{"design", "accepted", "Use local storage.", "unknown"},
		{"proposed design", "proposed", "Proposed storage layout changes follow.", "unknown"},
		{"rejection prose", "rejected", "Rejected alternatives include the old policy.", "unknown"},
		{"ambiguous accepted", "accepted", "Accepted inputs must be valid.", "unknown"},
		{"styled rejection prose", "rejected", "**Rejected** alternatives include the old policy.", "unknown"},
		{"styled proposal prose", "proposed", "**Proposed** storage layout changes follow.", "unknown"},
		{"styled acceptance prose", "accepted", "**Accepted** inputs must be valid.", "unknown"},
		{"bare decision", "accepted", "**Accepted.**", "accepted"},
		{"styled option", "accepted", "Adopt option **B**.", "accepted"},
		{"inline code", "accepted", "`Accepted.`", "unknown"},
		{"later mixed", "superseded", "Accepted.\nSuperseded by ADR-004.", "superseded"},
		{"mixed conflicting", "rejected", "Rejected.\nAccepted.", "unknown"},
		{"negated", "accepted", "Not accepted.", "unknown"},
		{"quoted", "proposed", "> Proposed.", "unknown"},
		{"fenced", "rejected", "~~~\nRejected.\n~~~", "unknown"},
		{"both", "rejected", "Accepted.\nRejected.", "unknown"},
		{"placeholder", "accepted", "_Accepted._", "unknown"},
		{"unconfirmed superseded", "superseded", "Accepted.", "unknown"},
		{"pre Context", "proposed", "Pending.", "unknown"},
		{"nested", "accepted", "_To be recorded._\n## Addendum\n### Recommendation / Decision (2026-01-01)\nAccepted.", "accepted"},
		{"repeated Context", "accepted", "Accepted.\n## Context\nMore background.", "accepted"},
		{"boundary", "accepted", "Pending.\n## Other\nAccepted.", "unknown"},
		{"misleading heading", "accepted", "Pending.\n## Decisions already made\nAccepted.", "unknown"},
		{"unknown label", "unknown", "Accepted.", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := readExample(t)
			setPackStatus(t, files, tc.label)
			delete(files, packSidecar)
			replaceFile(t, files, packPath, "Accepted.", tc.decision)
			replaceFile(t, files, packPath, "## Context", "**Status: proposed**\n\n## Context")
			r := recordAt(t, loadFiles(t, files), "ADR-003")
			if string(r.Status) != tc.want || hasFinding(r, "status", "status_uncertain") != (tc.want == "unknown") {
				t.Fatalf("status %s want %s %v", r.Status, tc.want, r.Findings)
			}
			conflict := false
			switch tc.name {
			case "both", "unrelated acceptance", "mixed conflicting", "nested conflict", "addendum conflict", "nested reason",
				"undecided addendum", "reasons after vote", "unconfirmed superseded", "unknown label":
				conflict = true
			}
			if hasFinding(r, "status", "decision_conflict") != conflict {
				t.Fatalf("wrong Decision conflict %v", r.Findings)
			}
		})
	}
	for _, tc := range []struct{ name, context, decision, label, want string }{
		{"pre Context summary", "## Decision summary\nRejected.\n\n## Context", "Pending.", "rejected", "unknown"},
		{"later disposition", "## Decision summary\nRejected.\n\n## Context", "Accepted.", "accepted", "accepted"},
		{"no Context", "## Background", "Accepted.", "accepted", "accepted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := readExample(t)
			setPackStatus(t, files, tc.label)
			replaceFile(t, files, packPath, "## Context", tc.context)
			replaceFile(t, files, packPath, "Accepted.", tc.decision)
			r := recordAt(t, loadFiles(t, files), "ADR-003")
			if string(r.Status) != tc.want || hasFinding(r, "status", "status_uncertain") != (tc.want == "unknown") {
				t.Fatalf("status %s want %s %v", r.Status, tc.want, r.Findings)
			}
			if !r.Selectors["ADR-003.pack"].Valid {
				t.Fatalf("lost Decision selector %+v", r.Selectors)
			}
		})
	}
	t.Run("long title", func(t *testing.T) {
		files := make(map[string][]byte)
		for name, b := range readExample(t) {
			files[strings.ReplaceAll(name, "003", "119")] = bytes.ReplaceAll(bytes.ReplaceAll(b, []byte("003"), []byte("119")), []byte("Pack"), []byte(strings.Repeat("X", 101)))
		}
		r := recordAt(t, loadFiles(t, files), "ADR-119")
		if r.Status != "unknown" || !hasFinding(r, "title", "invalid_source") {
			t.Fatalf("long title accepted %s", r.Status)
		}
	})
	t.Run("later supersession", func(t *testing.T) {
		files := readExample(t)
		setPackStatus(t, files, "superseded")
		replaceFile(t, files, packPath, "superseded_by: []", `superseded_by: ["ADR-004"]`)
		replaceFile(t, files, exampleIndex, `"supersedes": ["ADR-002"], "superseded_by": []`, `"supersedes": ["ADR-002"], "superseded_by": ["ADR-004"]`)
		r := recordAt(t, loadFiles(t, files), "ADR-003")
		if r.Status != decisionrecord.StatusSuperseded || len(r.Findings) != 0 {
			t.Fatalf("later supersession lost %s %v", r.Status, r.Findings)
		}
	})
	t.Run("rejected with successor", func(t *testing.T) {
		files := readExample(t)
		setPackStatus(t, files, "superseded")
		replaceFile(t, files, packPath, "Accepted.", "Rejected.")
		replaceFile(t, files, packPath, "superseded_by: []", `superseded_by: ["ADR-004"]`)
		replaceFile(t, files, exampleIndex, `"supersedes": ["ADR-002"], "superseded_by": []`, `"supersedes": ["ADR-002"], "superseded_by": ["ADR-004"]`)
		r := recordAt(t, loadFiles(t, files), "ADR-003")
		if r.Status != "unknown" || !hasFinding(r, "status", "decision_conflict") || !hasFinding(r, "status", "status_uncertain") {
			t.Fatalf("successor hid rejection %s %v", r.Status, r.Findings)
		}
	})
	t.Run("disputed successor", func(t *testing.T) {
		files := readExample(t)
		setPackStatus(t, files, "superseded")
		replaceFile(t, files, exampleIndex, `"supersedes": ["ADR-002"], "superseded_by": []`, `"supersedes": ["ADR-002"], "superseded_by": ["ADR-004"]`)
		r := recordAt(t, loadFiles(t, files), "ADR-003")
		if r.Status != "unknown" || !hasFinding(r, "superseded_by", "copy_mismatch") || !hasFinding(r, "status", "decision_conflict") {
			t.Fatalf("uncorroborated successor %s %v", r.Status, r.Findings)
		}
	})
}

// Compare otherwise identical sources with both external labels changed.
// Removing the links also removes the reciprocal copies from their targets.
func checkPackCopies(t *testing.T, label string, remove bool, links, order string) {
	t.Helper()
	files := readExample(t)
	if links == "empty" {
		start, _, ok := bytes.Cut(files[packSidecar], []byte(`"relationships":`))
		if !ok {
			t.Fatal("missing relationships")
		}
		files[packSidecar] = append(start, `"relationships": [], "exclusions": [], "deviations": []}`...)
	}
	original := bytes.Clone(files[packSidecar])
	setPackStatus(t, files, label)
	if remove {
		replaceFile(t, files, packPath, "amends: [\"ADR-001\"]\n", "")
		replaceFile(t, files, "policy/log/001-store.md", "amended_by: [\"ADR-003\"]\n", "")
		replaceFile(t, files, exampleIndex, `"amends": ["ADR-001"], `, "")
		replaceFile(t, files, exampleIndex, `"amended_by": ["ADR-003"], `, "")
		replaceFile(t, files, packPath, `supersedes: ["ADR-002"]`, "supersedes: []")
		replaceFile(t, files, "policy/log/002-legacy.md", `superseded_by: ["ADR-003"]`, "superseded_by: []")
		replaceFile(t, files, exampleIndex, `"supersedes": ["ADR-002"]`, `"supersedes": []`)
		replaceFile(t, files, exampleIndex, `"superseded_by": ["ADR-003"]`, `"superseded_by": []`)
	}
	if order == "reverse" {
		reverseIndex(t, files)
	}
	a := loadFiles(t, files)
	r := recordAt(t, a, "ADR-003")
	if r.Index.Status != r.Front.Status || string(r.Index.Status) != label || r.Status != "unknown" || r.Decision != "accepted" || !slices.ContainsFunc(r.Findings, func(f Finding) bool {
		return f.RecordID == "ADR-003" && f.Field == "status" &&
			maps.Equal(f.Conflict, ReasonSet{{"decision_conflict", "ADR-003"}: {}}) &&
			maps.Equal(f.Incomplete, ReasonSet{{"status_uncertain", "ADR-003"}: {}})
	}) {
		t.Fatalf("labels hid accepted Decision: status=%s findings=%v", r.Status, r.Findings)
	}
	if r.RegionSHA256 != packHash || r.Declaration == nil || !bytes.Equal(r.Declaration.Raw, original) || (len(r.Declaration.Relationships) == 0) != (links == "empty") || r.Metadata != Strict || len(r.Entries) != 1 || r.Entries[0].Raw != packLine ||
		!slices.Equal(r.Entries[0].Fields["amends"].Values, []string{"ADR-001"}) || !slices.Equal(r.Entries[0].Fields["supersedes"].Values, []string{"ADR-002"}) {
		t.Fatal("lost fixed binding or incoming change")
	}
	for _, field := range []string{"front.amends", "index.amends", "front.supersedes", "index.supersedes"} {
		if hasFinding(r, field, "copy_mismatch") != remove {
			t.Fatalf("wrong body comparison %s %v", field, r.Findings)
		}
	}
	for id, clause := range map[string]string{"ADR-001": "format", "ADR-002": "keep", "ADR-003": "pack", "ADR-004": "inspect"} {
		record := recordAt(t, a, id)
		sel := record.Selectors[id+"."+clause]
		if !record.Valid || !sel.Valid || sel.Citation == nil || sel.Citation.Revision != exampleCommit {
			t.Fatalf("lost %s citation %+v or structural validity %v", id, sel, record.Findings)
		}
	}
}

func TestSourceRegion(t *testing.T) {
	for _, name := range []string{"exact", "crlf", "line whitespace", "end whitespace", "interior", "front only", "h1 only", "boundary"} {
		t.Run(name, func(t *testing.T) {
			files := readExample(t)
			want := packHash
			switch name {
			case "h1 only":
				replaceFile(t, files, packPath, `title: "Pack"`, "title: Packed")
				replaceFile(t, files, packPath, "# ADR-003: Pack", "# ADR-003: Packed")
				replaceFile(t, files, exampleIndex, `"Pack"`, `"Packed"`)
			case "boundary":
				replaceFile(t, files, packPath, "## Context", "\n## Context")
				want = "defd57feb03e903be50cc5ef4f544e97a423090c51959d2bf98bb6d6f4f2fd99"
			case "crlf":
				files[packPath] = bytes.ReplaceAll(files[packPath], []byte("\n"), []byte("\r\n"))
			case "line whitespace":
				files[packPath] = append(bytes.TrimRight(files[packPath], "\n"), " \t\n"...)
			case "end whitespace":
				files[packPath] = append(files[packPath], " \t\n\n"...)
			case "interior":
				replaceFile(t, files, packPath, "## Context", "## Context  ")
				want = "46bb9a6a8e2d7131f028c9a46df6b84dd920e898cafbbdd248e3918155211c11"
			case "front only":
				replaceFile(t, files, packPath, "---\n", "---\ndate: 2024-02-29\n")
			}
			r := recordAt(t, loadFiles(t, files), "ADR-003")
			start := bytes.Index(files[packPath], []byte("## Context"))
			if name == "boundary" {
				start--
			}
			rawLine := packLine
			if name == "line whitespace" {
				rawLine += " \t"
			}
			if r.Metadata != Strict || len(r.Entries) != 1 || r.Entries[0].Raw != rawLine || r.Status != "accepted" {
				t.Fatalf("D3 boundary changed source evidence %s %s %v", r.Metadata, r.Status, r.Entries)
			}
			if r.RegionSHA256 != want || !bytes.Equal(r.Region, files[packPath][start:]) || r.Issue != "https://forge.example/orchard/archive/issues/103" || r.Source.State != Available {
				t.Fatalf("H=%s source %s issue %q", r.RegionSHA256, r.Source.State, r.Issue)
			}
		})
	}
}

func TestRecordMetadata(t *testing.T) {
	for _, tc := range []struct{ field, old, new string }{
		{"amends", `["ADR-001"]`, "[]"}, {"supersedes", `["ADR-002"]`, "[]"}, {"applies_to", "[]", `["tools/**"]`},
	} {
		for _, origin := range []string{"front", "index", "both"} {
			t.Run(tc.field+"/"+origin, func(t *testing.T) {
				files := readExample(t)
				if origin != "index" {
					replaceFile(t, files, packPath, tc.field+": "+tc.old, tc.field+": "+tc.new)
				}
				if origin != "front" {
					replaceFile(t, files, exampleIndex, `"`+tc.field+`": `+tc.old, `"`+tc.field+`": `+tc.new)
				}
				delete(files, packSidecar)
				r := recordAt(t, loadFiles(t, files), "ADR-003")
				if r.Metadata != Strict || r.RegionSHA256 != packHash || r.Status != "accepted" || !r.Valid || len(r.Entries) != 1 || r.Entries[0].Span != (Span{30, 30}) || r.Entries[0].Raw != packLine {
					t.Fatalf("body evidence %s %+v", r.Metadata, r.Entries)
				}
				for _, copyName := range []string{"front", "index"} {
					field := copyName + "." + tc.field
					if hasFinding(r, field, "copy_mismatch") != (origin == "both" || origin == copyName) {
						t.Errorf("wrong comparison %s %v", field, r.Findings)
					}
				}
			})
		}
	}
	for _, tc := range []struct {
		name, third string
		want        []string
		conflict    bool
	}{
		{"identical", `["ADR-001"]`, []string{"ADR-001", "ADR-001", "ADR-001"}, false},
		{"divergent", `["ADR-004"]`, []string{"ADR-001", "ADR-001", "ADR-004"}, true},
		{"aggregate", `["ADR-001","ADR-001"]`, []string{"ADR-001", "ADR-001", "ADR-001", "ADR-001"}, true},
	} {
		for _, order := range []string{"forward", "reverse"} {
			t.Run("triple/"+tc.name+"/"+order, func(t *testing.T) {
				files := readExample(t)
				if order == "reverse" {
					reverseIndex(t, files)
				}
				line := strings.Replace(packLine, "supersedes:", `amends: ["ADR-001"]; amends: `+tc.third+"; supersedes:", 1)
				replaceFile(t, files, packPath, packLine, line)
				r := recordAt(t, loadFiles(t, files), "ADR-003")
				f := r.Entries[0].Fields["amends"]
				if r.Metadata != InvalidMetadata || !hasFinding(r, "body", "metadata_malformed") ||
					!f.Uncertain || f.Unknown || !hasFinding(r, "body.amends", "metadata_uncertain") ||
					!slices.Equal(f.Values, tc.want) || f.Conflict != tc.conflict || hasFinding(r, "body.amends", "metadata_conflict") != tc.conflict {
					t.Fatalf("triple amends %+v, want conflict=%t, findings=%v", f, tc.conflict, r.Findings)
				}
			})
		}
	}
	bulletTab := strings.Replace(strings.Replace(packLine, "- **", "-\t**", 1), "ADR-001", "ADR-004", 1)
	for _, tc := range []struct {
		name, line string
		state      MetadataState
		index      int
	}{
		{"alone", bulletTab, InvalidMetadata, 0},
		{"strict first", packLine + "\n" + bulletTab, Multiple, 1},
		{"strict last", bulletTab + "\n" + packLine, Multiple, 0},
	} {
		t.Run("bullet tab/"+tc.name, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, packLine, tc.line)
			a := loadFiles(t, files)
			r := recordAt(t, a, "ADR-003")
			if r.Metadata != tc.state || r.Valid || len(r.Entries) != strings.Count(tc.line, "\n")+1 || !hasFinding(r, "body", "metadata_"+string(tc.state)) {
				t.Fatalf("got %s with %d entries, want %s", r.Metadata, len(r.Entries), tc.state)
			}
			e := r.Entries[tc.index]
			if e.Class != InvalidMetadata || e.Raw != bulletTab || !slices.Equal(e.Fields["amends"].Values, []string{"ADR-004"}) {
				t.Fatalf("lost malformed candidate %+v", e)
			}
		})
	}
	const alt = `- **Record metadata.** amends: ["ADR-004"]; supersedes: []; applies_to: []`
	const bad = `- **Record metadata.** amends: ?; supersedes: []; applies_to: []`
	tab := strings.Replace(packLine, "** amends", "**\tamends", 1)
	for _, tc := range []struct {
		name, line string
		state      MetadataState
		unknown    string
	}{
		{"strict", packLine, Strict, ""},
		{"bare fields", strings.TrimPrefix(packLine, "- **Record metadata.** "), Legacy, ""},
		{"invalid with suffix", tab + ". Note.", InvalidMetadata, ""},
		{"triple disagreement", strings.Replace(packLine, "supersedes:", `amends: ["ADR-004"]; amends: ["ADR-001"]; supersedes:`, 1), InvalidMetadata, ""},
		{"negative strict", strings.Replace(packLine, `["ADR-002"]`, "[]", 1), Strict, ""},
		{"interior space", packLine + " \nMore text.", Noncanonical, ""},
		{"tab marker", tab, InvalidMetadata, ""},
		{"tab twin", tab + "\n" + packLine, Multiple, ""},
		{"tab quoted and fenced", "> " + tab + "\n~~~\n" + tab + "\n~~~", Legacy, ""},
		{"tab narrative", "- **Record metadata.**\tThe record carries `amends: []`.", Legacy, ""},
		{"subsection", "### Detail\n" + packLine, Strict, ""},
		{"bounds", packLine + "\n~~~\n" + alt + "\n~~~\n> " + alt + "\n## Example\n" + alt, Strict, ""},
		{"h1", packLine + "\n# Appendix\n" + alt, Strict, ""},
		{"empty marker", "- **Record metadata.**", InvalidMetadata, "amends"},
		{"wrong first key", strings.Replace(packLine, "amends:", "changes:", 1), InvalidMetadata, "amends"},
		{"extra space", strings.Replace(packLine, "amends: ", "amends:  ", 1), InvalidMetadata, ""},
		{"wrong colon", strings.Replace(packLine, "amends: ", "amends= ", 1), InvalidMetadata, ""},
		{"missing colon", strings.Replace(packLine, "amends: ", "amends ", 1), InvalidMetadata, ""},
		{"extra field", packLine + "; foo: []", InvalidMetadata, ""},
		{"order", `- **Record metadata.** supersedes: ["ADR-002"]; amends: ["ADR-001"]; applies_to: []`, InvalidMetadata, ""},
		{"missing final key", strings.TrimSuffix(packLine, "; applies_to: []"), InvalidMetadata, "applies_to"},
		{"missing", strings.Replace(packLine, `supersedes: ["ADR-002"]; `, "", 1), InvalidMetadata, "supersedes"},
		{"repeated", strings.Replace(packLine, "supersedes:", `amends: ["ADR-004"]; supersedes:`, 1), InvalidMetadata, ""},
		{"same key twice", strings.Replace(packLine, "supersedes:", `amends: ["ADR-001"]; supersedes:`, 1), InvalidMetadata, ""},
		{"delimiter", strings.Replace(packLine, ";", ",", 1), InvalidMetadata, ""},
		{"second array", strings.Replace(packLine, "amends: ", "amends: [] ", 1), InvalidMetadata, ""},
		{"second target", `- **Record metadata.** amends: [] ["ADR-002"]; supersedes: []; applies_to: []`, InvalidMetadata, ""},
		{"adjacent arrays", strings.Replace(packLine, "supersedes: ", "supersedes: []", 1), InvalidMetadata, ""},
		{"broken second array", strings.Replace(packLine, `["ADR-001"]`, `[], ["ADR-001"`, 1), InvalidMetadata, "amends"},
		{"final arrays", packLine + ` ["src/**"]`, InvalidMetadata, ""},
		{"null", strings.Replace(packLine, `["ADR-002"]`, "null", 1), InvalidMetadata, "supersedes"},
		{"type", strings.Replace(packLine, `["ADR-002"]`, "42", 1), InvalidMetadata, "supersedes"},
		{"invalid ID", strings.Replace(packLine, `["ADR-002"]`, `["ADR-02"]`, 1), InvalidMetadata, "supersedes"},
		{"invalid glob", strings.Replace(packLine, "[]", `["["]`, 1), InvalidMetadata, "applies_to"},
		{"broken", strings.Replace(packLine, `["ADR-002"]`, `["ADR-002"`, 1), InvalidMetadata, "supersedes"},
		{"broken first", strings.Replace(packLine, `["ADR-001"]`, `["ADR-001"`, 1), InvalidMetadata, "amends"},
		{"mixed", strings.Replace(packLine, `["ADR-001"]`, `["ADR-001",3]`, 1), InvalidMetadata, "amends"},
		{"trailing narrative", packLine + ". This amends ADR-001.", Noncanonical, ""},
		{"suffix", packLine + ". See also ADR-004.", Noncanonical, ""},
		{"no bullet", strings.Replace(strings.TrimPrefix(packLine, "- "), `["ADR-002"]`, "[]", 1), Noncanonical, ""},
		{"separate", "## Record metadata\n" + packLine, Noncanonical, ""},
		{"historical change", strings.TrimPrefix(strings.Replace(packLine, `["ADR-001"]`, `["ADR-001", "ADR-004"]`, 1), "- "), Noncanonical, ""},
		{"identical", packLine + "\n" + packLine, Multiple, ""},
		{"divergent", packLine + "\n" + alt, Multiple, ""},
		{"malformed twin", packLine + "\n" + bad, Multiple, "amends"},
		{"divergent bounds", strings.Replace(packLine, `["ADR-001"]`, `["ADR-001",3]`, 1) + "\n" + strings.Replace(packLine, "amends: ", "amends: [] ", 1), Multiple, ""},
		{"bounded twin", packLine + "\n" + strings.Replace(packLine, "amends: ", "amends: [] ", 1), Multiple, ""},
		{"malformed negative", strings.Replace(tab, `["ADR-002"]`, "[]", 1), InvalidMetadata, ""},
		{"uncertain twin", packLine + "\n" + strings.Replace(packLine, `["ADR-001"]`, `["ADR-001",3]`, 1), Multiple, "amends"},
		{"malformed marker", strings.Replace(packLine, "metadata.**", "metadata:**", 1), InvalidMetadata, ""},
		{"plain", "- **Record metadata.** The record carries `amends: []`.", Legacy, ""},
		{"empty", `- **Record metadata.** amends: []; supersedes: []; applies_to: []`, Strict, ""},
		{"escaped brackets", strings.Replace(packLine, "[]", `["src/\\[];data"]`, 1), Strict, ""},
		{"inside string", strings.Replace(packLine, "[]", `["src/a;b]/c", "src/; amends: x"]`, 1), Strict, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, packLine, tc.line)
			r := recordAt(t, loadFiles(t, files), "ADR-003")
			if r.Metadata != tc.state || r.Status != "accepted" || r.Source.State != Available || r.Valid != (tc.state != InvalidMetadata && tc.state != Multiple) {
				t.Fatalf("metadata %s want %s, status %s valid %v %v", r.Metadata, tc.state, r.Status, r.Valid, r.Findings)
			}
			if tc.state == Legacy {
				return
			}
			if len(r.Entries) == 0 || (len(r.Entries) == 2) != (tc.state == Multiple) {
				t.Fatalf("lost candidates %v", r.Entries)
			}
			e := r.Entries[0]
			if tc.name != "empty marker" && tc.name != "wrong first key" && tc.name != "empty" && tc.name != "second target" && !slices.Contains(e.Fields["amends"].Values, "ADR-001") {
				t.Fatalf("lost amendment %+v", e)
			}
			if tc.unknown != "" {
				last := r.Entries[len(r.Entries)-1]
				if !last.Fields[tc.unknown].Unknown || !hasFinding(r, "body."+tc.unknown, "metadata_uncertain") {
					t.Fatalf("lost uncertainty %s %+v %v", tc.unknown, last, r.Findings)
				}
			}
			if (tc.state == InvalidMetadata || tc.state == Multiple) && !hasFinding(r, "body", "metadata_"+string(tc.state)) {
				t.Fatalf("missing diagnostic %v", r.Findings)
			}
			switch tc.name {
			case "strict":
				if len(r.Findings) != 0 || e.Span != (Span{30, 30}) || e.Raw != packLine {
					t.Fatalf("unexpected strict metadata %v %v", e, r.Findings)
				}
			case "negative strict":
				if !hasFinding(r, "front.supersedes", "copy_mismatch") || !hasFinding(r, "index.supersedes", "copy_mismatch") {
					t.Fatalf("lost strict omission %v", r.Findings)
				}
			case "triple disagreement":
				if !e.Fields["amends"].Conflict || !hasFinding(r, "body.amends", "metadata_conflict") {
					t.Fatalf("last repeat hid conflict %v", r.Findings)
				}
			case "historical change":
				if !slices.Equal(e.Fields["amends"].Values, []string{"ADR-001", "ADR-004"}) || !hasFinding(r, "front.amends", "copy_mismatch") || !hasFinding(r, "index.amends", "copy_mismatch") {
					t.Fatalf("lost historical positive %+v %v", e, r.Findings)
				}
			case "same key twice":
				if !e.Fields["amends"].Uncertain || e.Fields["amends"].Conflict || !hasFinding(r, "body.amends", "metadata_uncertain") {
					t.Fatalf("repeated identical field %+v", e.Fields)
				}
			case "uncertain twin", "bounded twin":
				if r.Entries[1].Fields["amends"].Unknown != (tc.name == "uncertain twin") {
					t.Fatalf("wrong bounds %+v", r.Entries)
				}
				if !e.Fields["amends"].Conflict || !hasFinding(r, "body.amends", "metadata_conflict") || e.Fields["supersedes"].Uncertain {
					t.Fatalf("unknown members hidden by equal known targets %+v", r.Entries)
				}
			case "divergent bounds":
				if !e.Fields["amends"].Conflict || !e.Fields["amends"].Unknown || r.Entries[1].Fields["amends"].Unknown || !hasFinding(r, "body.amends", "metadata_conflict") {
					t.Fatalf("lost unbounded dispute %+v", r.Entries)
				}
			case "second target":
				f := e.Fields["amends"]
				if !f.Uncertain || f.Unknown || !slices.Equal(f.Values, []string{"ADR-002"}) || !hasFinding(r, "body.amends", "metadata_uncertain") || e.Fields["supersedes"].Uncertain || len(e.Fields["supersedes"].Values) != 0 {
					t.Fatalf("lost bounded amendment %+v %v", e, r.Findings)
				}
			case "second array", "adjacent arrays", "final arrays":
				key := map[string]string{"second array": "amends", "adjacent arrays": "supersedes", "final arrays": "applies_to"}[tc.name]
				for k, f := range e.Fields {
					if f.Unknown || f.Uncertain != (k == key) {
						t.Fatalf("wrong boundary for %s: %+v", key, e.Fields)
					}
				}
				if !slices.Contains(e.Fields["supersedes"].Values, "ADR-002") || (key == "applies_to" && !slices.Contains(e.Fields[key].Values, "src/**")) {
					t.Fatalf("lost targets %+v", e.Fields)
				}
			case "repeated":
				if !hasFinding(r, "body.amends", "metadata_conflict") {
					t.Errorf("lost repeated conflict %v", r.Findings)
				}
				if !e.Fields["amends"].Uncertain || !slices.Equal(e.Fields["amends"].Values, []string{"ADR-001", "ADR-004"}) {
					t.Fatalf("lost alternatives %+v", e)
				}
			case "divergent":
				if !slices.ContainsFunc(r.Findings, func(f Finding) bool {
					return f.Field == "body.amends" && strings.Contains(f.Detail, packPath+":30 "+packLine) && strings.Contains(f.Detail, packPath+":31 "+alt)
				}) {
					t.Fatalf("lost dispute locations %v", r.Findings)
				}
				if !e.Fields["amends"].Uncertain || !r.Entries[1].Fields["amends"].Uncertain || !slices.Contains(r.Entries[1].Fields["amends"].Values, "ADR-004") || !hasFinding(r, "body.amends", "metadata_conflict") {
					t.Fatalf("lost dispute %v", r.Findings)
				}
			case "null", "no bullet", "separate", "malformed negative":
				if hasFinding(r, "front.supersedes", "copy_mismatch") || hasFinding(r, "index.supersedes", "copy_mismatch") {
					t.Fatalf("inferred negative %v", r.Findings)
				}
			case "inside string":
				if !slices.Equal(e.Fields["applies_to"].Values, []string{"src/a;b]/c", "src/; amends: x"}) {
					t.Fatalf("split JSON %+v", e)
				}
			case "broken first", "broken second array", "mixed", "invalid glob":
				if e.Fields["supersedes"].Uncertain || !slices.Equal(e.Fields["supersedes"].Values, []string{"ADR-002"}) {
					t.Fatalf("lost independent field %+v", e)
				}
			}
		})
	}
}
