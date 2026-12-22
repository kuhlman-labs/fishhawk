package adrclause

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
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

// Frozen expectations use A/R/P/S for explicit dispositions and U for
// unsupported evidence. An empty sequence means no observation. The two
// cause sets are checked independently, including when both are empty.
type expectation struct {
	rule, evidence, decision, status string
	conflict                         bool
}

var (
	affirmative    = expectation{"explicit", "A", "accepted", "accepted", false}
	isolated       = expectation{"isolated option", "A", "accepted", "accepted", false}
	opaque         = expectation{"opaque or outside", "A", "accepted", "accepted", false}
	noEvidence     = expectation{"no vote", "", "unknown", "unknown", false}
	alert          = expectation{"ordinary alert", "U", "unknown", "unknown", false}
	unsupported    = expectation{"unsupported slot", "U", "unknown", "unknown", false}
	slotHold       = expectation{"unsupported slot", "AU", "unknown", "unknown", false}
	localHold      = expectation{"unproven alternative or reversal", "AU", "unknown", "unknown", false}
	twiceHeld      = expectation{"two unsupported statements", "AUU", "unknown", "unknown", false}
	rejection      = expectation{"explicit", "R", "rejected", "rejected", false}
	disagreement   = expectation{"contrary verdict", "AR", "unknown", "unknown", true}
	repeated       = expectation{"second affirmative", "AA", "accepted", "accepted", false}
	staleChoice    = expectation{"unproven choice", "AAU", "unknown", "unknown", false}
	interrupted    = expectation{"alert then ambiguous alternatives", "AAUU", "unknown", "unknown", false}
	choiceConflict = expectation{"independent contrary verdict", "AAR", "unknown", "unknown", true}
)

type verdictCase struct {
	name, text string
	want       expectation
}

type coordinatedVote struct {
	name, text string
	alone      expectation
}

func checkEvidence(t *testing.T, r *Record, want expectation) {
	t.Helper()
	var got string
	for _, v := range r.Observations {
		got += map[decisionrecord.Status]string{"accepted": "A", "proposed": "P", "rejected": "R", "superseded": "S", "unknown": "U"}[v.Disposition]
		if v.Path != packPath || len(v.HeadingPath) == 0 || v.Form == "" || v.Span.Start < 1 || v.Span.End < v.Span.Start {
			t.Fatalf("unlocated observation %+v", v)
		}
	}
	if got != want.evidence || len(r.Observations) != len(want.evidence) {
		t.Fatalf("%s: observations %q want %q (check adrclause/README.md Decision evidence): %+v", want.rule, got, want.evidence, r.Observations)
	}
	checkStatus(t, r, want)
}

func checkStatus(t *testing.T, r *Record, want expectation) {
	t.Helper()
	var c, i ReasonSet
	if want.conflict {
		c = ReasonSet{{"decision_conflict", "ADR-003"}: {}}
	}
	if want.status == "unknown" {
		i = ReasonSet{{"status_uncertain", "ADR-003"}: {}}
	}
	var findings []Finding
	for _, f := range r.Findings {
		if _, identity := f.Incomplete[Reason{"invalid_source", "ADR-003"}]; !identity && f.Field == "status" {
			findings = append(findings, f)
		}
	}
	if string(r.Status) != want.status || string(r.Decision) != want.decision || len(findings) != len(i) ||
		len(findings) == 1 && (findings[0].RecordID != "ADR-003" || !maps.Equal(findings[0].Conflict, c) || !maps.Equal(findings[0].Incomplete, i)) {
		t.Fatalf("%s: Decision=%s Status=%s findings=%v want %+v", want.rule, r.Decision, r.Status, r.Findings, want)
	}
}

var coordinatedVotes = []coordinatedVote{
	{"shared perfect", "The board has not rejected option B or vetoed this ADR.", alert},
	{"shared never", "The board never rejected option B or vetoed this ADR.", alert},
	{"shared modal perfect", "The board would have rejected option B and vetoed this ADR.", alert},
	{"negative modal perfect", "The board would not have rejected option B or vetoed this ADR.", alert},
	{"shared perfect adverb", "The board has not rejected option B or formally vetoed this ADR.", alert},
	{"shared infinitive", "The board did not accept option B or formally veto this ADR.", alert},
	{"independent veto", "The board did not reject option B and instead vetoed this ADR.", alert},
	{"after accept", "The board did not accept option B and instead vetoed this ADR.", alert},
	{"after adopt", "The board did not adopt option B and instead rejected this ADR.", alert},
	{"new subject", "The panel did not agree and reviewers rejected ADR-003.", alert},
	{"new subject after option", "The board did not reject option B and reviewers rejected this ADR.", alert},
	{"new subject after perfect", "The board has not rejected option B and reviewers rejected this ADR.", alert},
	{"modified subject vote", "The board never rejected option B and reviewers formally vetoed this ADR.", alert},
	{"conditional subject", "If the panel did not agree and reviewers rejected ADR-003, we will reconsider.", alert},
	{"after agreement", "The board did not agree and instead rejected this ADR.", alert},
	{"after contraction", "The board didn't agree and instead rejected this ADR.", alert},
	{"after modal reason", "The board could not agree and instead rejected this ADR.", alert},
	{"after direct object", "The author did not revise this ADR and instead vetoed this ADR.", alert},
	{"after object", "The author did not revise this ADR, and after review, the board rejected this ADR.", alert},
	{"after modal", "We could not, so after review, the board rejected this ADR.", alert},
	{"after concession", "Ready or not, after review, the board rejected this ADR.", alert},
	{"unfinished aside", "The board did not, after review,", noEvidence},
	{"fresh prefix", "The authors support this ADR, and after extensive internal review, the board rejected this ADR.", alert},
	{"implied subject", "The authors chose this ADR, and after extensive internal review, formally rejected this ADR.", alert},
	{"hedged vote", "The board did not agree and instead reportedly rejected this ADR.", alert},
}

func phraseVotes() []coordinatedVote {
	const long = "after a long and careful review by all members of the technical steering committee"
	cases := []coordinatedVote{
		{"active span twelve", "The board rejected, after a long and careful review by all committee members, this ADR.", alert},
		{"active span thirteen", "The board rejected, after a long and careful review by all the committee members, this ADR.", alert},
		{"active twelve words", "The board rejected, after a long and careful review by all the technical committee members, this ADR.", alert},
		{"active thirteen words", "The board rejected, after a long and careful review by all the technical steering committee members, this ADR.", alert},
		{"pending active", "The board rejected, " + long + ", this ADR.", alert},
		{"pending negative", "The board did not reject, " + long + ", this ADR.", alert},
		{"pending unrelated", "The board rejected, " + long + ", the proposal in this ADR.", alert},
		{"pending fresh subject", "The board rejected, after review, this ADR was approved.", alert},
		{"pending after reference", "The board rejected, after reviewing ADR-004, this ADR.", alert},
		{"pending boundary", "The board rejected, " + long + ". Later, this ADR was accepted.", noEvidence},
		{"passive twelve", "This ADR, after a careful review by all members, was rejected.", alert},
		{"passive thirteen", "This ADR, after a careful review by all committee members, was rejected.", alert},
		{"pending passive", "This ADR, " + long + ", was rejected.", alert},
		{"pending negative passive", "This ADR was not, " + long + ", rejected.", alert},
		{"question eight", "Did the board reject this ADR because of the high projected maintenance cost?", alert},
		{"question nine", "Did the board reject this ADR because of the unusually high projected maintenance cost?", alert},
		{"question beyond reason", "Did the board reject this ADR because of the unusually high projected long-term maintenance cost?", alert},
		{"reason eight", "The board rejected this ADR because of the high projected maintenance cost.", alert},
		{"reason nine", "The board rejected this ADR because of the unusually high projected maintenance cost.", alert},
		{"prepositional object", "The board voted for ADR-004 and ADR-003 was rejected.", alert},
		{"named modifier", "The proposal referencing the record ADR-004 and our decision was rejected.", alert},
		{"modifier list", "The proposal referencing ADR-001, ADR-002 and ADR-003 was rejected.", alert},
		{"modifier serial comma", "The proposal referencing ADR-001, ADR-002, and ADR-003 was rejected.", alert},
		{"modified current head", "This ADR referencing ADR-001, ADR-002 and ADR-004 was rejected.", alert},
		{"remains", "This ADR, after review, remains rejected.", alert},
		{"stands", "This ADR, after review, stands rejected.", alert},
		{"just", "This ADR was, after review, just rejected.", alert},
		{"later", "This ADR was discussed and later rejected.", alert},
		{"new perfect", "The panel did not agree and reviewers have rejected ADR-003.", alert},
		{"aside perfect", "Ready or not, after review, reviewers have rejected ADR-003.", alert},
		{"quantified subject", "The panel did not agree and three of four reviewers rejected ADR-003.", alert},
		{"aside ever", "The board did not, after review, ever reject this ADR.", alert},
		{"passive so far", "This ADR was so far rejected.", alert},
		{"so far", "The board has not so far rejected this ADR.", alert},
		{"ever perfect", "The board has not rejected option B or ever vetoed this ADR.", alert},
		{"short contracted modal", "The board can't agree and instead rejected this ADR.", alert},
		{"short future modal", "The board won’t agree and instead vetoed this ADR.", alert},
		{"shared modal have", "The board would not agree or have vetoed this ADR.", alert},
		{"pending condition", "If necessary the board rejects, after review, this ADR.", alert},
		{"passive before comma", "This ADR was rejected, after review, by the board.", alert},
		{"shared modifier", "The board did not reject option B or outright veto this ADR.", alert},
		{"pending hedge", "The board rejected, reportedly, this ADR.", alert},
		{"finite has vetoed", "The board did not reject option B and has vetoed this ADR.", alert},
		{"finite has rejected", "The board did not agree and has rejected this ADR.", alert},
		{"finite has instead", "The board did not accept option B and has instead vetoed this ADR.", alert},
		{"finite rejects", "The board did not agree and instead rejects this ADR.", alert},
		{"finite now", "The board did not accept option B and now rejected this ADR.", alert},
	}
	for _, det := range []string{"this", "the", "our"} {
		for _, noun := range []string{"ADR", "record", "decision"} {
			for _, suffix := range []string{"", " ADR-003"} {
				target := det + " " + noun + suffix
				cases = append(cases,
					coordinatedVote{"modifier last " + target, "The proposal referencing ADR-004 and " + target + " was rejected.", alert},
					coordinatedVote{"modifier first " + target, "The proposal referencing " + target + " and ADR-004 was rejected.", alert},
					coordinatedVote{"separate " + target, "The board voted for ADR-004 and " + target + " was rejected.", alert})
			}
		}
	}
	for _, action := range []string{"reject", "accept"} {
		for _, adverb := range []string{"even", "ever"} {
			text := "The board did not " + action + " option B or " + adverb + " veto this ADR."
			cases = append(cases, coordinatedVote{action + " " + adverb, text, alert})
		}
	}
	for _, modal := range []string{"could not", "couldn't", "couldn’t", "wouldn't", "wouldn’t"} {
		for _, action := range []string{"agree", "reject option B"} {
			prefix := "The board " + modal + " " + action
			for _, verb := range []string{"rejected", "vetoed"} {
				text := prefix + " and instead " + verb + " this ADR."
				cases = append(cases, coordinatedVote{text, text, alert})
			}
			cases = append(cases, coordinatedVote{prefix, prefix + " or veto this ADR.", alert})
		}
		text := "The board " + modal + " have rejected option B or vetoed this ADR."
		cases = append(cases, coordinatedVote{text, text, alert})
	}
	return append(cases, coordinatedVotes...)
}

func TestCoordinatedVoteAlone(t *testing.T) {
	for _, tc := range phraseVotes() {
		for _, order := range []string{"forward", "reverse"} {
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				files := readExample(t)
				setPackStatus(t, files, "rejected")
				replaceFile(t, files, packPath, "Accepted.", tc.text)
				if order == "reverse" {
					reverseIndex(t, files)
				}
				r := recordAt(t, loadFiles(t, files), "ADR-003")
				if !r.Valid || r.Selectors["ADR-003.pack"].Citation == nil {
					t.Fatal("lost independent citation")
				}
				checkEvidence(t, r, tc.alone)
				if len(r.Findings) != 1 {
					t.Fatalf("extra causes %v", r.Findings)
				}
			})
		}
	}
}

// Insert before Consequences to keep the amendment and its citation intact.
func outcomeCases() []verdictCase {
	cases := []verdictCase{
		{"compound aside", "### Outcome\nThis ADR, after review and discussion, was rejected.", slotHold},
		{"negative compound aside", "### Outcome\nThe board did not, after review and discussion, reject this ADR.", slotHold},
		{"extended aside", "### Outcome\nThis ADR, after an unusually long careful independent external technical review by the entire project team, was rejected.", slotHold},
		{"long aside", "### Outcome\nThis ADR, after an unusually long careful independent external technical review, was rejected.", slotHold},
		{"independent past", "### Outcome\nThe board did not reject option B and instead vetoed this ADR.", slotHold},
		{"shared negative verb", "### Outcome\nThe board did not reject option B and veto this ADR.", slotHold},
		{"reason question", "### Outcome\nDid the board reject this ADR because of cost?", slotHold},
		{"reason statement", "### Outcome\nThe board rejected this ADR because of cost.", slotHold},
		{"references current last", "### Outcome\nThe proposal referencing ADR-004 and ADR-003 was rejected.", slotHold},
		{"references current first", "### Outcome\nThe proposal referencing ADR-003 and ADR-004 was rejected.", slotHold},
		{"coordinated direct object", "### Outcome\nThe board approved ADR-003 and rejected two alternatives.", slotHold},
		{"separate past passive", "### Outcome\nThe board approved ADR-004 and ADR-003 was rejected.", slotHold},
		{"separate passive", "### Outcome\nThe board supports ADR-004 and ADR-003 was rejected.", slotHold},
		{"nested inline decision", "### Decision: Rejected.", disagreement},
		{"review aside", "### Outcome\nThe board did not, after review, reject this ADR.", slotHold},
		{"fact aside", "### Outcome\nThe board did not, in fact, reject this ADR.", slotHold},
		{"proposal reference", "### Outcome\nThe proposal referencing ADR-003 was rejected.", slotHold},
		{"coordinated option", "### Outcome\nThe Captain accepted this ADR and rejected option B.", slotHold},
		{"final vote", "### Outcome\nFinal vote:\nRejected.", disagreement},
		{"final bare", "### Outcome\nFinal vote:\nRejected", disagreement},
		{"subject aside", "### Outcome\nThis ADR, after review, was rejected.", slotHold},
		{"concession", "### Outcome\nWe reject this ADR even if ADR-004 is adopted.", slotHold},
		{"exhaustive", "### Outcome\nWe reject this ADR whether or not ADR-004 is adopted.", slotHold},
		{"aside veto", "### Outcome\nThe committee did not, despite the delay, veto this record.", slotHold},
		{"aside modal", "### Outcome\nThe panel might, after discussion, reject ADR-003.", slotHold},
		{"aside passive negative", "### Outcome\nThis ADR was not, in fact, rejected.", slotHold},
		{"aside hedge", "### Outcome\nThis decision apparently was, after discussion, rejected.", slotHold},
		{"aside after actor", "### Outcome\nThe committee, following deliberation, vetoed this decision.", slotHold},
		{"intro passive", "### Outcome\nAfter discussion, ADR-003 was vetoed.", slotHold},
		{"paired negative reason", "### Outcome\nBecause agreement was not possible, after review, the board rejected this ADR.", slotHold},
		{"conditional aside", "### Outcome\nIf agreement was not possible, after review, the board rejected this ADR.", slotHold},
		{"proposal citing", "### Outcome\nA proposal citing this ADR has been vetoed.", slotHold},
		{"proposal involving", "### Outcome\nThe draft involving our decision was rejected.", slotHold},
		{"proposal mentioning", "### Outcome\nThe alternative mentioning ADR-003 was formally rejected.", slotHold},
		{"proposal subject", "### Outcome\nThe proposal referencing ADR-003 was rejected and the committee vetoed this record.", slotHold},
		{"record subject after modifier", "### Outcome\nThis ADR referencing ADR-004 was rejected.", slotHold},
		{"current after option", "### Outcome\nThe panel accepted option B and rejected this ADR.", slotHold},
		{"current before option", "### Outcome\nThe panel rejected this ADR and accepted option B.", slotHold},
		{"option before current", "### Outcome\nThe panel rejected option B and accepted this ADR.", slotHold},
		{"option after reference", "### Outcome\nThe group considered ADR-003 and vetoed the alternative.", slotHold},
		{"completed object", "### Outcome\nThe group approved this decision and rejected a template.", slotHold},
		{"second predicate", "### Outcome\nThe panel rejected the template and then vetoed ADR-003.", slotHold},
		{"second actor", "### Outcome\nThe group did not agree and the panel rejected this ADR.", slotHold},
		{"shared negation", "### Outcome\nThe panel did not veto option B or reject ADR-003.", slotHold},
		{"concessive prefix", "### Outcome\nEven if the vote fails, the panel rejects ADR-003.", slotHold},
		{"dependent prefix", "### Outcome\nOnly if the vote fails, the panel rejects ADR-003.", slotHold},
		{"exhaustive prefix", "### Outcome\nWhether or not the vote fails, this ADR is rejected.", slotHold},
		{"condition unless", "### Outcome\nThe board rejects ADR-003 unless the tests pass.", slotHold},
		{"vote label", "### Storage\nFinal vote:\nRejected pending appeal.", slotHold},
		{"styled adjacent", "### Storage\n**Verdict:**\nRejected: a designated repo", slotHold},
		{"label blank", "### Storage\n**Verdict:**\n\nRejected: a designated repo", localHold},
		{"label quote", "### Storage\nFinal vote:\n> Rejected.", opaque},
		{"label inline", "### Outcome\nFinal vote: Rejected.", disagreement},
		{"inline heading final", "### Final vote: Rejected.", disagreement},
		{"example label", "### Outcome\nExample: Rejected.", opaque},
		{"wrapped predicate", "### Outcome\nThe panel has\nvetoed this record.", slotHold},
		{"wrapped passive", "### Outcome\nThis ADR was\nformally rejected.", slotHold},
		{"quoted condition", "### Outcome\nWe reject this ADR.\n> only if agreed.", slotHold},
		{"fenced polarity", "### Outcome\nWe did not\n~~~\n~~~\nWe veto ADR-003.", twiceHeld},
		{"split code", "### Outcome\n`We reject\nthis ADR.`", opaque},
		{"list condition", "### Outcome\nThe panel rejected ADR-003\n- if a new vote passes.", twiceHeld},
		{"heading polarity", "### Outcome\nWe did not\n#### Review\nWe veto this ADR.", twiceHeld},
		{"sentence condition", "### Outcome\nWe reject this ADR. If needed, revisit.", twiceHeld},
		{"unicode id", "### Outcome\nThe board vetoed ADR-003β.", slotHold},
		{"inline reversal bare", "### Outcome\nAccepted. Rejected.", choiceConflict},
		{"example styled", "### Outcome\n**Example.** Rejected.", opaque},
		{"example plain", "### Outcome\nExample: We reject this ADR.", opaque},
		{"example listed", "### Outcome\n- **Example:** We veto ADR-003.", opaque},
		{"verdict only", "### Storage\n**Verdict**\nRejected: a designated repo", slotHold},
		{"label fence", "### Storage\nFinal vote:\n~~~\n~~~\nRejected: a designated repo", localHold},
		{"label after aside", "### Outcome\nWe did not\n**Final vote:**\nRejected.", expectation{"explicit", "AUR", "unknown", "unknown", true}},
		{"modifier second", "### Outcome\nThe proposal that references this ADR was rejected.", slotHold},
		{"current relative", "### Outcome\nWe agree that this ADR was rejected.", slotHold},
		{"current in phrase", "### Outcome\nThe proposal cited in this ADR was rejected.", slotHold},
		{"current modified", "### Outcome\nThis ADR about the storage proposal was rejected.", slotHold},
		{"negative vote only", "### Outcome\nWe did not reject this ADR and vetoed option A.", slotHold},
		{"coordinated contrast", "### Outcome\nWe did not reject option B but vetoed this ADR.", slotHold},
		{"coordinated passive", "### Outcome\nThis decision was discussed and rejected.", slotHold},
		{"aside negative reason", "### Outcome\nWe did not agree, so we rejected ADR-003.", slotHold},
		{"after negative", "### Outcome\nThe review did not pass, and we reject this ADR.", slotHold},
		{"wrapped question", "### Outcome\nThe panel rejected\nthis ADR?", slotHold},
		{"aside active object", "### Outcome\nThe board rejects, after review, this ADR.", slotHold},
		{"pending predicate", "### Outcome\nThe group did not, at any point, veto ADR-003.", slotHold},
		{"negated previous predicate", "### Outcome\nThe group did not accept this ADR and the panel vetoed it.", slotHold},
		{"separate claim", "### Outcome\nThe board rejected ADR-004. We reject this ADR.", twiceHeld},
		{"labelled options", "### Storage\nFinal vote:\nRejected: a designated repo", slotHold},
		{"other styled label", "### Outcome\n**ADR-004.** Rejected.", slotHold},
		{"unrelated bare", "### Outcome\nSample: Rejected.", opaque},
		{"bare option noun", "### Outcome\nThis decision rejected option B.", slotHold},
		{"agreement afterwards", "### Outcome\nWe could not agree and we reject this ADR.", slotHold},
		{"conditional lead", "### Outcome\nIf the vote fails, we reject option A but veto this record.", slotHold},
		{"concession after wrap", "### Outcome\nWe veto this ADR even\nif the test passes.", slotHold},
		{"split id", "### Outcome\nThe panel rejected ADR-\n003.", slotHold},
		{"scope list break", "### Outcome\nThe panel did not\n1. We veto this ADR.", twiceHeld},
		{"header end", "### Outcome\nThe panel vetoes this ADR\n#### Explanation\nOnly if the vote changes.", twiceHeld},
		{"fence end", "### Outcome\nWe reject ADR-003\n~~~\nExample\n~~~\nonly if the vote changes.", twiceHeld},
		{"quote end", "### Outcome\nWe reject this ADR\n> example\nonly if the vote changes.", twiceHeld},
		{"preference plain first", "### Approach\nWe prefer isolation over the alternatives.\nRejected: a first reason (risk) and a **second reason** (cost).", localHold},
		{"preference plain second", "### Approach\nWe prefer isolation over the alternatives.\nRejected: a **first reason** (risk) and a second reason (cost).", localHold},
		{"negative detail", "### Outcome\nThis ADR was, after review, not rejected.", slotHold},
		{"negative reason end", "### Outcome\nBecause the review did not succeed, we veto this ADR.", slotHold},
		{"positive passive detail", "### Outcome\nThis ADR was, after review, rejected.", slotHold},
		{"passive header", "### Outcome\nThis ADR is approved for use.\n#### Result\nThis record was rejected.", twiceHeld},
		{"failed agreement", "### Outcome\nWe could not agree, so we reject this ADR.", slotHold},
		{"time prefix", "### Outcome\nToday this ADR was unanimously rejected.", slotHold},
		{"event prefix", "### Outcome\nAfter the vote this decision was withdrawn.", slotHold},
		{"subordinate passive", "### Outcome\nWe confirm that ADR-003 has been rejected.", slotHold},
		{"negative cause", "### Outcome\nBecause the test did not pass, the Captain vetoed ADR-003.", slotHold},
		{"past prefix", "### Outcome\nYesterday ADR-003 was rejected.", slotHold},
		{"negative count", "### Outcome\nWith no votes in favor, the board rejected this ADR.", slotHold},
		{"unqualified withdrawal", "### Outcome\nWithdrawn pending review.", slotHold},
		{"soft break", "### Outcome\nThe Captain has rejected\nthis ADR.", slotHold},
		{"intervening negative", "### Outcome\nThis ADR has never been rejected.", slotHold},
		{"intervening adverb", "### Outcome\nThis ADR has just been rejected.", slotHold},
		{"independent vote", "### Outcome\nWe reject this ADR regardless of whether ADR-004 is adopted.", slotHold},
		{"template object", "### Outcome\nThe board rejected this ADR template.", slotHold},
		{"record object", "### Outcome\nThe board rejected this ADR.", slotHold},
		{"compound subject", "### Outcome\nThis ADR template was rejected.", slotHold},
		{"prefixed other", "### Outcome\nYesterday ADR-0030 was rejected.", slotHold},
		{"prefixed clause", "### Outcome\nYesterday ADR-003.pack was rejected.", slotHold},
		{"prefixed other object", "### Outcome\nYesterday the template for this ADR was rejected.", slotHold},
		{"nested other subject", "### Outcome\nWe confirm that the option in ADR-003 has been rejected.", slotHold},
		{"prefixed negative", "### Outcome\nToday this ADR has not been withdrawn.", slotHold},
		{"negative vote after reason", "### Outcome\nWith no opposition, the board did not reject this ADR.", slotHold},
		{"negative conditional", "### Outcome\nIf the test did not pass, the Captain vetoed ADR-003.", slotHold},
		{"unresolved whether", "### Outcome\nWe reject this ADR, depending on whether the vote passes.", slotHold},
		{"dependent vote", "### Outcome\nWe reject this ADR only if ADR-004 is adopted.", slotHold},
		{"conditional withdrawal", "### Outcome\nWithdrawn pending review if the vote fails.", slotHold},
		{"withdrawn object", "### Outcome\nWithdrawn the proposal in ADR-003.", slotHold},
		{"combined passive", "### Outcome\nFollowing deliberation our record has since been vetoed.", slotHold},
		{"combined bare", "### Outcome\nRescinded following a second ballot.", slotHold},
		{"split exact", "### Outcome\nThe committee vetoed\nADR-003.", slotHold},
		{"split condition", "### Outcome\nWe reject this ADR\nonly if the tests fail.", slotHold},
		{"split negation", "### Outcome\nThe panel did not\nreject this ADR.", slotHold},
		{"sentence boundary", "### Outcome\nThe discussion ended.\nWithdrawn pending review.", twiceHeld},
		{"after quote", "### Outcome\n> An example\nWe reject this ADR.", slotHold},
		{"split quote", "### Outcome\n“We reject\nthis ADR.”", opaque},
		{"paragraph boundary", "### Outcome\nWe reject\n\nthis ADR.", twiceHeld},
		{"list boundary", "### Outcome\nWe did not\n- We reject this ADR.", twiceHeld},
		{"quote boundary", "### Outcome\nAn example\n> We reject this ADR.", slotHold},
		{"fence boundary", "### Outcome\nWe reject\n~~~\n~~~\nthis ADR.", twiceHeld},
		{"heading boundary", "### Outcome\nWe reject\n#### Review\nthis ADR.", twiceHeld},
		{"inline outcome", "### Outcome: Rejected\nThe evidence was insufficient.", disagreement},
		{"nested inline withdrawal", "### Review\n#### Outcome: Withdrawn pending review.", slotHold},
		{"inline code example", "### Outcome: `Rejected.`", opaque},
		{"inline example", "### Example: Rejected", opaque},
		{"inline quoted", "### Outcome: “Rejected.”", opaque},
		{"inline conditional", "### Outcome: Rejected if the test fails.", slotHold},
		{"outside decision", "## Appendix\n### Outcome: Rejected", opaque},
		{"single quoted tail", "### Outcome\n'We reject this ADR after review.'", opaque},
		{"curly single tail", "### Outcome\n‘We reject this record after review.’", opaque},
		{"active predicate", "### Outcome\nThis ADR vetoes unreviewed changes.", slotHold},
		{"hypothetical active", "### Outcome\nThe board might reject this record.", slotHold},
		{"bare label passive", "### Storage\n- **Update** This ADR was formally rejected.", slotHold},
		{"bare label withdrawal", "### Outcome\n**Outcome** This decision was withdrawn.", slotHold},
		{"named passive subject", "### Outcome\nThe record ADR-003 was vetoed.", slotHold},
		{"passive coordination", "### Outcome\nThis ADR was unanimously and formally rejected.", slotHold},
		{"clarified other subject", "### Outcome\nThe record ADR-004 was rejected in favor of ADR-003.", slotHold},
		{"contextual veto", "### Review\nThis ADR vetoes the storage idea.", slotHold},
		{"reason condition", "### Outcome\nWe reject this ADR because it fails if access changes.", slotHold},
		{"next step condition", "### Outcome\nWe reject this ADR and will revisit if needed.", slotHold},
		{"passive nearby ID", "### Outcome\nThis ADR describes ADR-004 rejected by the board.", slotHold},
		{"quoted block", "### Outcome\n> We reject this ADR.", opaque},
		{"single quoted", "### Outcome\n'We reject this record.'", opaque},
		{"curly single", "### Outcome\n‘We reject this record.’", opaque},
		{"curly double", "### Outcome\n“The panel rejected this record.”", opaque},
		{"active option subject", "### Outcome\nThis ADR rejected the storage option.", slotHold},
		{"active other", "### Outcome\nThis ADR rejected ADR-004.", slotHold},
		{"incidental subject", "### Outcome\nThis record explains why ADR-004 was rejected.", slotHold},
		{"other explicit", "### Outcome\nWe reject the record ADR-004 in favor of ADR-003.", slotHold},
		{"other object", "### Outcome\nThis record's author rejected ADR-004.", slotHold},
		{"auxiliary negative", "### Outcome\nThe panel hasn't rejected this ADR.", slotHold},
		{"question", "### Outcome\nDid they reject this ADR?", slotHold},
		{"hypothetical suffix", "### Outcome\nWe reject this ADR, hypothetically.", slotHold},
		{"long condition", "### Outcome\nWe reject ADR-003 after a further round of review only if necessary.", slotHold},
		{"conditional dash", "### Outcome\nWe reject this ADR — if the tests fail.", slotHold},
		{"negative coordination", "### Outcome\nWe did not reject ADR-004 but rejected this ADR.", slotHold},
		{"negative option reason", "### Storage\n- **Per-user storage.** Rejected — it will not scale.", localHold},
		{"styled passive", "### Outcome\n- **This ADR** was vetoed after discussion.", slotHold},
		{"styled subject", "### Outcome\n**The design panel** has rejected this record.", slotHold},
		{"bare veto", "### Outcome\n**Vetoed.**", slotHold},
		{"bare withdrawal", "### Outcome\nWithdrawn.", slotHold},
		{"unresolved passive", "### Outcome\nThis ADR stands rejected.", slotHold},
		{"conditional contrast", "### Outcome\nWe reject this ADR, but only if the vote fails.", slotHold},
		{"other option fragment", "### Outcome\nRejected the alternative mentioned in ADR-003.", slotHold},
		{"other ID fragment", "### Outcome\nRejected ADR-004 in favor of ADR-003.", slotHold},
		{"passive different", "### Outcome\nThis ADR notes ADR-004 was formally rejected.", slotHold},
		{"label uncertainty", "### Storage\n**Outcome:** Rejected following discussion.", slotHold},
		{"unresolved bare", "### Outcome\nRejected following discussion.", slotHold},
		{"generic storage", "### Storage\n- **Storage.** Rejected — it duplicates data.", localHold},
		{"dotted option", "### Storage\n- **Per-user storage.** Rejected — it duplicates ADR-003.pack.", localHold},
		{"other label", "### Outcome\n**ADR-0030.** Rejected in favor of ADR-003.", slotHold},
		{"favor", "### Outcome\nWe reject this ADR in favor of ADR-004.", slotHold},
		{"reverse favor", "### Outcome\nWe reverse that decision and reject this ADR in favor of ADR-004.", slotHold},
		{"restart", "### Outcome\nWe reject this ADR and will start over.", slotHold},
		{"after review", "### Outcome\nWe reject this record after review.", slotHold},
		{"until complete", "### Outcome\n**Outcome.** We reject this ADR until the evidence is complete.", slotHold},
		{"pending review", "### Outcome\nWe withdraw this decision pending review.", slotHold},
		{"perfect", "### Outcome\nThe Captain has rejected this ADR.", slotHold},
		{"review board", "### Outcome\nThe review board rejected this ADR.", slotHold},
		{"three of four", "### Outcome\nThree of four reviewers rejected ADR-003.", slotHold},
		{"unanimous", "### Outcome\nThis ADR was unanimously rejected.", slotHold},
		{"past withdrawal", "### Outcome\nThe Captain withdrew this decision.", slotHold},
		{"passive withdrawal", "### Outcome\nThis decision is withdrawn.", slotHold},
		{"named storage", "### Storage\n- **Per-user storage.** Rejected — it duplicates data.", localHold},
		{"plain hyphen", "### Storage\n- Rejected - it duplicates data.", localHold},
		{"plain en dash", "### Storage\n- Rejected – it duplicates data.", localHold},
		{"listed hyphen", "### Storage\n- **Per-device storage.** Rejected - it duplicates data.", localHold},
		{"listed en dash", "### Storage\n- **Per-device storage.** Rejected – it duplicates data.", localHold},
		{"plain storage rejection", "### Storage\n- Rejected — it duplicates data.", localHold},
		{"outcome storage", "### Outcome\n- **Per-user storage.** Rejected — it duplicates data.", slotHold},
		{"nested storage review", "### Review\n#### Storage\n- **Per-user storage.** Rejected — it duplicates data.", slotHold},
		{"storage verdict label", "### Storage\n- **Final decision.** Rejected — it duplicates data.", disagreement},
		{"storage current", "### Storage\n- **Per-user storage.** Rejected — this ADR is unsafe.", localHold},
		{"unlisted storage", "### Storage\n**Per-user storage.** Rejected — it duplicates data.", localHold},
		{"design panel", "### Outcome\nThe design panel has now rejected this record following consultation.", slotHold},
		{"formal withdrawal", "### Outcome\nADR-003 was formally withdrawn pending a new vote.", slotHold},
		{"passive perfect", "### Review\n- **Update:** This record has now been vetoed despite revisions.", slotHold},
		{"passive revocation", "### Outcome\nOur decision has been revoked.", slotHold},
		{"rescission", "### Outcome\nThe committee rescinded the decision yesterday.", slotHold},
		{"styled target", "### Outcome\nWe **reject** this **ADR** after deliberation.", slotHold},
		{"another predicate", "### Outcome\nWe reject ADR-004 but also reject this decision.", slotHold},
		{"negative reason", "### Outcome\nWe reject this ADR because it does not fit.", slotHold},
		{"negative next step", "### Outcome\nWe reject this ADR and will not revisit it.", slotHold},
		{"tentative verdict", "### Outcome\nThis ADR appears to have been rejected.", slotHold},
		{"uncertain limit", "### Outcome\nThe five elected members of the newly constituted review board have now unanimously rejected ADR-003.", slotHold},
		{"conditional tense", "### Outcome\nIf the vote failed, the panel would have rejected the decision.", slotHold},
		{"negative perfect", "### Outcome\nThe review board has not formally rejected ADR-003.", slotHold},
		{"never", "### Outcome\nThe reviewers never withdrew this decision.", slotHold},
		{"negative contraction", "### Outcome\nThe board hasn’t rejected this ADR.", slotHold},
		{"negative suffix", "### Outcome\nWe reject not this ADR but ADR-004.", slotHold},
		{"conditional before", "### Outcome\nUnless the vote changes, the board rejects this ADR.", slotHold},
		{"conditional after", "### Outcome\nThis ADR is rejected only if the check fails.", slotHold},
		{"conditional past", "### Outcome\nWe would have rejected this record after review.", slotHold},
		{"conditional label", "### Outcome\n**Rejected** if the evidence fails.", slotHold},
		{"conditional label suffix", "### Outcome\nRejected, unless the vote changes.", slotHold},
		{"hypothetical passive", "### Outcome\nADR-003 might be formally rejected.", slotHold},
		{"example", "### Outcome\nFor example, “The review board rejected this ADR.”", opaque},
		{"quoted predicate", "### Outcome\nWe wrote \"we reject ADR-003\" in the example.", slotHold},
		{"code vote", "### Outcome\n- **Example.** `We reject this ADR.`", opaque},
		{"possessive ID", "### Outcome\nWe reject ADR-003’s proposal.", slotHold},
		{"possessive passive", "### Outcome\nThis decision's storage option was rejected.", slotHold},
		{"record modifier", "### Outcome\nWe reject this ADR option.", slotHold},
		{"unrelated passive", "### Outcome\nThe option in ADR-003 was rejected.", slotHold},
		{"long active ID", "### Outcome\nWe reject ADR-0030 in favor of ADR-003.", slotHold},
		{"extended ID", "### Outcome\nWe reject ADR-003-old.", slotHold},
		{"clause ID", "### Outcome\nWe reject ADR-003.pack.", slotHold},
		{"ID suffix", "### Outcome\nWe reject ADR-003b.", slotHold},
		{"prefixed ID", "### Outcome\nXADR-003 was rejected.", slotHold},
		{"other passive", "### Outcome\nADR-004 was unanimously rejected in favor of ADR-003.", slotHold},
		{"other option", "### Outcome\nThe panel withdrew the storage option in ADR-003.", slotHold},
		{"outcome reason", "### Outcome\n- Rejected because the evidence failed.", disagreement},
		{"outcome veto", "### Outcome\n- Rejected because the Captain vetoed ADR-003.", disagreement},
		{"outcome pair", "### Outcome\nRejected: a clear majority (three of four) and a formal veto (the Captain).", slotHold},
		{"outcome record", "### Outcome\nRejected: a majority vote (three of four reject ADR-003) and a Captain veto (final).", slotHold},
		{"bare dash", "### Outcome\nRejected — the evidence failed.", disagreement},
		{"numbered veto", "### Outcome\n1. Rejected (Captain veto).", slotHold},
		{"final date", "### Outcome\n- **Final decision.** Rejected on 2026-12-17.", disagreement},
		{"update dash", "### Outcome\n**Update:** Rejected — evidence failed.", disagreement},
		{"bold evidence", "### Outcome\n- **Rejected** — evidence failed.", disagreement},
		{"withdraw", "### Outcome\nWe withdraw this decision.", slotHold},
		{"rescind", "### Outcome\nWe rescind this ADR.", slotHold},
		{"revoke", "### Outcome\nWe revoke this record.", slotHold},
		{"active", "### Outcome\nThe Captain rejected this ADR.", slotHold},
		{"passive", "### Outcome\nADR-003 is rejected.", slotHold},
		{"majority rejects", "### Outcome\nA majority rejects this ADR.", slotHold},
		{"named vote", "### Outcome\n**Outcome.** The Captain rejected ADR-003.", slotHold},
		{"direct ID", "### Outcome\nWe reject ADR-003.", slotHold},
		{"vote veto", "### Vote\nThe Captain vetoed this decision.", slotHold},
		{"review veto", "### Review\nThis record was vetoed.", slotHold},
		{"current ID", "### Storage\n- **Update:** We reject adr-003.", slotHold},
		{"other ID", "### Outcome\nWe reject ADR-004.", slotHold},
		{"longer ID", "### Outcome\nADR-0030 is rejected.", slotHold},
		{"other subject", "### Outcome\nThe Captain rejected ADR-004 in favor of ADR-003.", slotHold},
		{"alternative subject", "### Outcome\nWe reject the alternative in ADR-003.", slotHold},
		{"possessive", "### Outcome\nWe reject this ADR's alternative.", slotHold},
		{"other record label", "### Outcome\n- **ADR-004.** Rejected as unsafe.", slotHold},
		{"lettered option", "### Storage\n- **Rejected (a):** it duplicates data.", isolated},
		{"styled sentence", "### Outcome\n- **We reject this ADR.** Evidence failed.", twiceHeld},
		{"styled reason", "### Review\n- **Rejected as unsafe.** Evidence failed.", twiceHeld},
		{"conditional suffix", "### Outcome\nWe reject ADR-003 if the vote fails.", slotHold},
		{"local choice", "### Storage\n- **Rejected** because it duplicates data.", localHold},
		{"negative", "### Outcome\nThe Captain did not reject this ADR.", slotHold},
		{"negative passive", "### Outcome\nADR-003 is not rejected.", slotHold},
		{"conditional", "### Outcome\nIf we withdraw this decision, we must revisit storage.", slotHold},
		{"hypothetical", "### Outcome\nWe would reject ADR-003.", slotHold},
		{"quoted vote", "### Outcome\n> We reject ADR-003.\n“ADR-003 is rejected.”", opaque},
	}
	for _, tc := range phraseVotes() {
		want := slotHold
		if tc.name == "pending boundary" {
			want = twiceHeld
		}
		cases = append(cases, verdictCase{"coord " + tc.name, "### Outcome\n" + tc.text, want})
	}
	for _, prefix := range []string{"- Rejected", "1. Rejected", "**Update:** Rejected", "- **Rejected**"} {
		for _, suffix := range []string{"— the evidence failed.", "(the Captain vetoed ADR-003).", "2026-12-17.", "on 2026-12-17.", "as unsafe.", "for lack of support."} {
			want := slotHold
			switch suffix {
			case "— the evidence failed.", "2026-12-17.", "on 2026-12-17.":
				want = disagreement
			}
			line := prefix + " " + suffix
			cases = append(cases, verdictCase{line, "### Outcome\n" + line, want})
		}
	}
	for _, subject := range []string{"The design group", "A majority of the panel"} {
		for _, voice := range []string{subject + " has %srejected this record", "This record was %srejected by " + strings.ToLower(subject)} {
			for _, modifier := range []string{"", "formally "} {
				for _, prefix := range []string{"", "- **Result:** "} {
					for _, tail := range []string{" pending appeal.", " following a second ballot."} {
						line := prefix + strings.Replace(voice, "%s", modifier, 1) + tail
						cases = append(cases, verdictCase{line, "### Outcome\n" + line, slotHold})
					}
				}
			}
		}
	}
	for _, prefix := range []string{"", "- ", "**Verdict:** ", "1. **Result.** "} {
		for _, sep := range []string{" ", "\n"} {
			for _, pair := range []struct {
				predicate, target string
				want              expectation
			}{
				{"The panel did not, in fact,", "**veto** ADR-003.", slotHold},
				{"The panel did, in fact,", "**veto** ADR-003.", slotHold},
				{"This decision, after review,", "was **rejected**.", slotHold},
				{"The panel **rejected**", "this record only if the vote failed.", slotHold},
				{"The panel **rejected**", "this record even if the vote failed.", slotHold},
			} {
				line := prefix + pair.predicate + sep + pair.target
				name := "inline " + line
				if sep == "\n" {
					name = "wrapped " + line
				}
				cases = append(cases, verdictCase{name, "### Review\n##### Detail\n" + line, pair.want})
			}
		}
	}
	return cases
}

// Keep the verdict on line 21 and the independent pack citation on line 24.
// Neither a neutral subsection nor a two-word name establishes a choice.
type holdCase struct{ name, section, form string }

func decisionHolds() []holdCase {
	cases := []holdCase{
		{"review", "### Reviews", "- **Security review.** Rejected — unacceptable risk."},
		{"risk", "### Addendum", "Rejected: an unacceptable risk."},
		{"pending", "### Optics", "Rejected: reusing the `S2` pending review."},
		{"conditional", "### Optics", "Rejected: reusing the `S2` if needed."},
	}
	for _, start := range []string{
		"Adopt option B (site-first)",
		"Approved (2026-11-03, Captain)",
		"Approved (2026-01-01, panel)",
		"Accepted 2026-11-03 (manual)",
		"Accepted 2026-01-01 (confirmed)",
		"Accepted (date not stated)",
		"Accepted (2026-01-01) (manual)",
		"Ratified (2026-01-01)",
		"Decided 2026-01-01",
	} {
		for _, tail := range []string{", Phase 1 only.", ", Phase 1 only (D1-D5)."} {
			cases = append(cases, holdCase{start + tail, "", start + tail})
		}
	}
	return cases
}

func (tc holdCase) files(t *testing.T, prior string) (map[string][]byte, expectation) {
	t.Helper()
	files := readExample(t)
	replaceFile(t, files, packPath, "## Decision\n\nAccepted.\n\n",
		"## Decision\n"+prior+"\n"+tc.section+"\n"+tc.form+"\n")
	want := alert
	if prior != "" {
		want = localHold
	}
	return files, want
}

func TestDecisionHolds(t *testing.T) {
	for _, tc := range decisionHolds() {
		for _, prior := range []string{"Accepted.", ""} {
			for _, order := range []string{"forward", "reverse"} {
				t.Run(fmt.Sprintf("%s/prior=%t/%s", tc.name, prior != "", order), func(t *testing.T) {
					files, want := tc.files(t, prior)
					if order == "reverse" {
						reverseIndex(t, files)
					}
					r := recordAt(t, loadFiles(t, files), "ADR-003")
					checkEvidence(t, r, want)
					last := r.Observations[len(r.Observations)-1]
					if last.Span != (Span{21, 21}) || last.Form != strings.TrimPrefix(tc.form, "- ") {
						t.Fatalf("unsupported statement %+v", last)
					}
					if c := r.Selectors["ADR-003.pack"].Citation; !r.Valid || len(r.Findings) != 1 || c == nil || c.Span != (Span{24, 24}) || c.Revision != exampleCommit {
						t.Fatalf("pack citation %+v, findings %v", c, r.Findings)
					}
				})
			}
		}
	}
}

func decisionAlternativeCases() []verdictCase {
	const (
		pair    = "Rejected: a local copy (stale) and a remote copy (slow)."
		choice  = "## Decision addendum\n**Decided: the storage unit is the project.**\n"
		options = "**Rejected.**\n- **Per-user storage.** Duplicates data.\n- **One shared volume.** Couples projects.\n\n**Residuals.**\n- **Space.** Budget separately."
		reasons = "**Rejected.**\n- **Reason.** Risk.\n- **Second reason.** Cost.\n\n**Next steps.**\n- **Draft.** Start again."
	)
	cases := []verdictCase{
		{"blank ends slot", "### Storage\n**Verdict:**\n\n" + pair, isolated},
		{"fence ends slot", "### Storage\nFinal vote:\n~~~\n~~~\n" + pair, isolated},
		{"preferred single", "### Materials\nWe prefer steel over brass.\nRejected: a brass plate.", isolated},
		{"preferred dash", "### Transit\nWe prefer rail over roads.\n- **Blue bus.** Rejected — delays.", isolated},
		{"preferred hyphen", "### Transit\nWe prefer rail over roads.\n- **Blue bus.** Rejected - delays.", isolated},
		{"preferred en dash", "### Transit\nWe prefer rail over roads.\n- **Blue bus.** Rejected – delays.", isolated},
		{"preferred unlisted", "### Transit\nWe prefer rail over roads.\n**Blue bus.** Rejected — delays.", localHold},
		{"preferred short name", "### Transit\nWe prefer rail over roads.\n- **Bus.** Rejected — delays.", localHold},
		{"other subsection", "### Transit\nWe prefer rail over roads.\n### Timetable\nRejected: a blue bus.", localHold},
		{"interrupted dash", "### Transit\nWe prefer rail over roads.\nAnother topic.\n- **Blue bus.** Rejected — delays.", localHold},
		{"preferred reason", "### Transit\nWe prefer rail over roads.\nRejected: a second reason.", localHold},
		{"preferred dash reason", "### Transit\nWe prefer rail over roads.\n- **Second reason.** Rejected — delays.", localHold},
		{"preferred verdict", "### Transit\nWe prefer rail over roads.\nRejected.", disagreement},
		{"qualified single", "### Transit\nWe prefer rail over roads.\nRejected: a pending change.", localHold},
		{"qualified dash", "### Transit\nWe prefer rail over roads.\n- **Blue bus.** Rejected — if delayed.", localHold},
		{"qualified name", "### Transit\nWe prefer rail over roads.\n- **Pending change.** Rejected — delays.", localHold},
		{"qualified pair", "### Transit\nRejected: a blue bus (pending review) and a red tram (slow).", localHold},
		{"qualified option", "- **Rejected (x):** if delayed.", localHold},
		{"option question", "- **Rejected (x):** slow?", localHold},
		{"quoted condition", "- **Rejected (x):** marked “pending review”.", isolated},
		{"code condition", "### Optics\nRejected: reusing the `pending` lens mount.", isolated},
		{"independent verdict", "### Optics\nRejected: reusing the `S2` if needed. Rejected.", expectation{"held and opposed", "AUR", "unknown", "unknown", true}},
		{"pending mechanism", choice + "**Mechanism.** Use one directory\n" + options, repeated},
		{"pending step", choice + "1. Create it\n" + options, repeated},
		{"pending veto", choice + "**Mechanism.** We veto this ADR\n" + options, interrupted},
		{"explicit marker", choice + "Final vote:\n" + options, choiceConflict},
		{"pending uncertain", choice + "**Mechanism.** This ADR appears to be rejected\n" + options, interrupted},
		{"negative withdrawal", choice + "**Mechanism.** We did not withdraw that choice\n" + options, interrupted},
		{"reason withdrawal", choice + "**Mechanism.** There is no consensus so we withdraw that choice\n" + options, interrupted},
		{"reason negated withdrawal", choice + "**Mechanism.** There is no consensus so we do not withdraw that choice\n" + options, interrupted},
		{"reason conditional withdrawal", choice + "**Mechanism.** Hypothetically there is no consensus so we withdraw that choice\n" + options, interrupted},
		{"hypothetical choice", choice + "**Mechanism.** If necessary, we withdraw that choice\n" + options, interrupted},
		{"conditional choice", choice + "**Mechanism.** We withdraw that choice only if necessary\n" + options, interrupted},
		{"actual withdrawal", choice + "**Mechanism.** We withdraw that choice\n" + options, interrupted},
		{"pending withdrawal", choice + "1. We withdraw that choice\n" + options, interrupted},
		{"pending reasons", choice + "1. Create it\n" + reasons, choiceConflict},
		{"pending section", choice + "1. Create it\n### Changes\n" + options, staleChoice},
		{"pending outcome", "### Outcome\n" + strings.Replace(choice, "## ", "#### ", 1) + "1. Create it\n" + options, expectation{"explicit", "AAUUUUUU", "unknown", "unknown", false}},
		{"pending missing", "## Decision addendum\n1. Create it\n" + options, localHold},
		{"decision label", "### Storage\n**Decision.** Rejected: a designated repo", localHold},
		{"plain bold", "### Storage\n- **Final decision** Rejected because it is slow.", disagreement},
		{"bold pair", "### Discussion\nRejected: a **clear majority** (three) and a **formal veto** (final).", localHold},
		{"choice in another section", "### Approach\nWe prefer replication over the alternatives.\n### Discussion\nRejected: a **first reason** (risk) and a **second reason** (cost).", localHold},
		{"withdrawn preference", "### Approach\nWe prefer replication over the alternatives.\n1. We withdraw this choice.\nRejected: a **first reason** (risk) and a **second reason** (cost).", twiceHeld},
		{"explicit preference", "### Approach\nWe prefer replication over the alternatives.\nRejected: a **shared volume** (risk) and a **local disk** (cost).", isolated},
		{"quoted choice", "### Approach\n> We prefer replication over the alternatives.\nRejected: a **first reason** (risk) and a **second reason** (cost).", localHold},
		{"styled vote", "### Storage\n- **Final decision.** Rejected: a designated repo", localHold},
		{"styled update", "### Storage\n**Update:** Rejected: a designated repo", localHold},
		{"numbered choice", "- **Rejected: option 1** (manual) costs too much.", isolated},
		{"outcome numbered choice", "### Outcome\n- **Rejected: option 1** (manual) costs too much.", localHold},
		{"generic bullet label", "### Storage\n- **Note.** Rejected because it is slow.", localHold},
		{"unlisted reason", "### Storage\nRejected because it is slow.", localHold},
		{"stale heading", "### Decision addendum\n## Appendix\n#### Detail\nRejected.", opaque},
		{"current record paired", "### Storage\nRejected: a local copy (this ADR) and a remote copy (slow).", localHold},
		{"reversal alone", "1. We reverse that decision and reject this ADR.", localHold},
		{"unlisted option", "### Storage\n**Rejected: option 1** (manual) costs too much.", localHold},
		{"sibling reset", "### Decision addendum\nAccepted.\n### Decision addendum\n#### Storage\n" + pair, staleChoice},
		{"record digits", "### Storage\nRejected: a reviewer queue (slow) and a local copy (reject ADR-003).", localHold},
		{"numbered outcome", "#### Outcome\n  2) **Rejected** because the evidence failed.", disagreement},
		{"labelled final", "### Storage\n1. **Final decision.** Rejected because it is slow.", disagreement},
		{"labelled update", "### Storage\n- **Update:** Rejected because it is slow.", disagreement},
		{"outside punctuation", "### Storage\n**Final decision**: Rejected: a designated repo", localHold},
		{"generic label", "### Storage\n**Note.** Rejected because the evidence failed.", localHold},
		{"generic section", "### Discussion\n- Rejected because it is slow.", localHold},
		{"bare reason", "### Storage\n- Rejected because the evidence failed.", localHold},
		{"ambiguous pair", "### Storage\nRejected: a concern (first) and a reservation (second).", localHold},
		{"unscoped pair", "### Discussion\n" + pair, localHold},
		{"review ancestor", "### Review\n#### Details\n###### Storage\n" + pair, localHold},
		{"outcome ancestor", "### Outcome\n##### Storage\n- Rejected because it is slow.", disagreement},
		{"outcome reuse", "### Outcome\nRejected: reusing the `v1` format.", localHold},
		{"outcome addendum", "### Outcome\n" + strings.Replace(choice, "## ", "#### ", 1) + options, expectation{"explicit", "AAUUUUU", "unknown", "unknown", false}},
		{"record subject", "### Storage\n- Rejected because it conflicts with ADR-003.", localHold},
		{"lowercase subject", "### Storage\n- Rejected because it contradicts adr-003.", localHold},
		{"direct reuse", "## Decision\nAccepted.\nRejected: reusing the `v1` format.", staleChoice},
		{"record styled", "### Storage\n**Per-user storage.** Rejected because the Captain vetoed adr-003.", localHold},
		{"record in pair", "### Storage\nRejected: a local copy (reject ADR-003) and a remote copy (slow).", localHold},
		{"record in label", "### Storage\n- **ADR-003.** Rejected: a designated repo", localHold},
		{"record pronoun", "### Storage\n- Rejected because it invalidates this ADR.", localHold},
		{"other digits", "### Storage\n- Rejected because it conflicts with ADR-0030.", localHold},
		{"vote boundary", "### Review\n#### Notes\n### Storage\n" + pair, isolated},
		{"nested decision boundary", "### Decision addendum\n#### Storage\n" + pair, localHold},
		{"numbered option", "### Storage\n2. Rejected because it duplicates data.", localHold},
		{"same line withdrawal", strings.TrimSuffix(choice, "\n") + " We withdraw that choice.\n" + options, interrupted},
		{"unrelated detail", choice + "This starts another discussion.\n" + options, staleChoice},
		{"one marked subject", "### Approach\nWe prefer replication over the alternatives.\nRejected: a **first reason** (risk) and a second reason (cost).", localHold},
		{"second marked subject", "### Approach\nWe prefer replication over the alternatives.\nRejected: a first reason (risk) and a **second reason** (cost).", localHold},
		{"reuse without omission", "### Approach reuses a plan\nRejected: a first reason (risk) and a second reason (cost).", localHold},
		{"omission without reuse", "### Approach\nRejected: a first reason (risk) and no second reason (cost).", localHold},
		{"withdrawn detail", choice + "**Update.** We withdraw that choice.\n" + options, interrupted},
		{"quoted and fenced", "### Storage\n> Rejected.\n~~~\n### Review\nRejected.\n~~~\n" + pair, isolated},
		{"majority", "### Outcome\nRejected: a majority (three of four) and the Captain reject this ADR", localHold},
		{"voting pair", "### Outcome\nRejected: a majority (three of four) and a veto (the Captain).", localHold},
		{"record pair", "### Storage\nRejected: a proposal (this ADR) and a revision (too late).", localHold},
		{"reuse vote", "### Outcome\nRejected: reusing the `v1` format, and the Captain rejects this ADR.", localHold},
		{"reuse reversal", "### Storage\nRejected: reusing the `v1` format would corrupt data, so we reject this ADR.", localHold},
		{"reuse suffix", "### Storage\nRejected: reusing the `v1` format would corrupt data.", localHold},
		{"because", "Rejected because the evidence failed.", localHold},
		{"semicolon", "Rejected; see the review.", disagreement},
		{"bullet", "- Rejected.", disagreement},
		{"numbered withdrawal", choice + "1. We reverse that decision.\n" + options, interrupted},
		{"labelled withdrawal", choice + "**Update.** We withdraw our decision.\n" + options, interrupted},
		{"numbered because", choice + "1. We reject this ADR because the evidence failed.\n" + options, interrupted},
		{"direct because", "We reject this ADR because the evidence failed.", localHold},
		{"rejection with reason", choice + "**Outcome.** We reject this record because it is unsafe.\n" + options, interrupted},
		{"bullet and label", "- **Outcome.** We reject this ADR.", localHold},
		{"bullet record reason", "- Rejected because this ADR is unsafe.", localHold},
		{"bullet and label reason", "- **Outcome.** Rejected because the evidence failed.", disagreement},
		{"numbered reversal", choice + "1. We reverse that decision and reject this ADR.\n" + options, interrupted},
		{"labelled reversal", choice + "**Outcome.** We reject this ADR.\n" + options, interrupted},
		{"reversal", "## Decision addendum\nDecided: adopt.\nWe reverse that decision and reject this ADR.\n" + reasons, expectation{"explicit", "AAUR", "unknown", "unknown", true}},
		{"missing description", "### Storage\nRejected: a local copy (stale) and a remote copy", localHold},
		{"vote", "### Final vote\n" + pair, localHold},
		{"direct", "## Decision\nAccepted.\n" + pair, staleChoice},
		{"reasons after choice", choice + reasons, choiceConflict},
		{"first reason", choice + strings.Replace(options, "Per-user storage", "Reason", 1), choiceConflict},
		{"second reason", choice + strings.Replace(options, "One shared volume", "Second reason", 1), choiceConflict},
		{"no following list", choice + strings.Split(options, "\n\n")[0], staleChoice},
		{"no choice", "## Decision addendum\nDecided: adopt.\n" + options, staleChoice},
		{"new section", choice + "## Decision addendum\n" + options, staleChoice},
		{"withdrawn choice", choice + "We reverse that decision.\n" + options, interrupted},
		{"outside addendum", strings.Replace(choice, " addendum", "", 1) + options, staleChoice},
		{"pair", "### Storage\n" + pair, isolated},
		{"labelled option", "### Storage\n**Per-user storage.** Rejected because it duplicates data.", localHold},
		{"bullet option", "### Storage\n- Rejected because it is slow.", localHold},
		{"Captain option", "### Storage\nRejected: a Captain-only gate (slow) and a local copy (stale).", isolated},
		{"reviewer option", "### Storage\nRejected: a reviewer queue (slow) and a local copy (see ADR-002).", isolated},
		{"negative option", "### Storage\nRejected: a local copy (stale), and no copy (slow).", isolated},
		{"reuse", "### Storage\nRejected: reusing the `v1` format.", isolated},
		{"choice details", choice + "**Mechanism.** Use one directory.\n1. Create it.\n" + options, repeated},
		{"choices", choice + options, repeated},
	}
	return append(cases, outcomeCases()...)
}

func TestDecisionAlternatives(t *testing.T) {
	for _, label := range []string{"Rejected:", "**Rejected**:", "**Rejected:**"} {
		t.Run(label, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, "Accepted.", "Accepted.\n### Storage\n"+label+" a designated repo")
			r := recordAt(t, bothOrders(t, files), "ADR-003")
			checkEvidence(t, r, localHold)
		})
	}

	for _, tc := range decisionAlternativeCases() {
		for _, order := range []string{"forward", "reverse"} {
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				files := readExample(t)
				if order == "reverse" {
					reverseIndex(t, files)
				}
				replaceFile(t, files, packPath, "## Consequences", tc.text+"\n\n## Consequences")
				r := recordAt(t, loadFiles(t, files), "ADR-003")
				line := 32 + strings.Count(tc.text, "\n")
				if r.Metadata != Strict || len(r.Entries) != 1 || r.Entries[0].Raw != packLine || r.Entries[0].Span != (Span{line, line}) ||
					r.Declaration == nil || !bytes.Equal(r.Sidecar.Raw, files[packSidecar]) || !bytes.Equal(r.Declaration.Raw, files[packSidecar]) {
					t.Fatalf("lost sidecar or shifted metadata at %d: %+v", line, r.Entries)
				}
				sel := r.Selectors["ADR-003.pack"]
				if c := sel.Citation; c == nil || c.Span != (Span{24, 24}) || c.Revision != exampleCommit || !r.Valid ||
					sel.Count != 1 || !sel.Valid || c.Path != packPath || c.RecordID != "ADR-003" || c.ClauseID != "ADR-003.pack" ||
					!slices.Equal(c.HeadingPath, []string{"Decision", "Amendment"}) || c.Quote != "- **Storage.** Pack records together using the encoding from ADR-001." {
					t.Fatalf("verdict changed independent citation %+v findings=%v", c, r.Findings)
				}
				checkEvidence(t, r, tc.want)
				if len(r.Findings) > 1 {
					t.Fatalf("extra causes: %v", r.Findings)
				}
			})
		}
	}
	for _, mode := range []string{"whitespace", "absent"} {
		for _, order := range []string{"forward", "reverse"} {
			t.Run("disputed declaration/"+mode+"/"+order, func(t *testing.T) {
				files := readExample(t)
				replaceFile(t, files, packPath, "## Consequences", "### Outcome\nFinal vote:\nRejected.\n\n## Consequences")
				if order == "reverse" {
					reverseIndex(t, files)
				}
				if mode == "absent" {
					delete(files, packSidecar)
				} else {
					files[packSidecar] = append(files[packSidecar], '\t')
				}
				r := recordAt(t, loadFiles(t, files), "ADR-003")
				if !r.Valid || r.Status != "unknown" || r.Decision != "unknown" || !slices.ContainsFunc(r.Findings, disputedPack) {
					t.Fatalf("sidecar settled disputed vote: %s %s %v", r.Decision, r.Status, r.Findings)
				}
				if mode == "absent" {
					if r.Sidecar.State != Absent || r.Declaration != nil || len(r.Selectors) != 0 || !hasFinding(r, "declaration", "declaration_absent") {
						t.Fatalf("missing sidecar gained evidence: %v", r.Findings)
					}
				} else if r.Declaration == nil || !bytes.Equal(r.Declaration.Raw, files[packSidecar]) || r.Selectors["ADR-003.pack"].Citation == nil {
					t.Fatal("whitespace lost literal evidence")
				}
			})
		}
	}
}

func disputedPack(f Finding) bool {
	return f.Field == "status" && f.RecordID == "ADR-003" &&
		maps.Equal(f.Conflict, ReasonSet{{"decision_conflict", "ADR-003"}: {}}) &&
		maps.Equal(f.Incomplete, ReasonSet{{"status_uncertain", "ADR-003"}: {}})
}

func conditionalAcceptances() []string {
	return []string{
		"Accepted, but only if the vote passes.",
		"Approved,\nunless the vote fails.",
		"Adopt option X, provided the vote passes.",
		"Accepted, really?",
	}
}

func TestConditionalAcceptance(t *testing.T) {
	for _, text := range conditionalAcceptances() {
		for _, order := range []string{"forward", "reverse"} {
			t.Run(text+"/"+order, func(t *testing.T) {
				files := readExample(t)
				replaceFile(t, files, packPath, "Accepted.", text)
				if order == "reverse" {
					reverseIndex(t, files)
				}
				b := recordAt(t, loadFiles(t, files), "ADR-003")
				checkEvidence(t, b, alert)
				if b.Status != "unknown" || b.Decision != "unknown" ||
					!hasFinding(b, "status", "status_uncertain") || hasFinding(b, "status", "decision_conflict") ||
					len(b.Findings) != 1 || len(b.Findings[0].Conflict) != 0 || !maps.Equal(b.Findings[0].Incomplete, ReasonSet{{"status_uncertain", "ADR-003"}: {}}) {
					t.Errorf("conditional Decision status=%s decision=%s findings=%v", b.Status, b.Decision, b.Findings)
				}
				line := 24 + strings.Count(text, "\n")
				if c := b.Selectors["ADR-003.pack"].Citation; c == nil || c.Span != (Span{line, line}) || c.Revision != exampleCommit {
					t.Fatalf("conditional vote changed citation %+v", c)
				}
			})
		}
	}
}

// Also check each malformed record in reversed enumeration. Compare the
// complete record, including field-level diagnostics and original bytes.
func bothOrders(t *testing.T, files map[string][]byte) Archive {
	t.Helper()
	a := loadFiles(t, files)
	other := maps.Clone(files)
	reverseIndex(t, other)
	b := loadFiles(t, other)
	slices.Reverse(b.Order)
	if !reflect.DeepEqual(a.Records, b.Records) || !slices.Equal(a.Order, b.Order) {
		t.Fatalf("index order changed evidence: %v vs %v", a.Order, b.Order)
	}
	return a
}

func TestSourceIdentity(t *testing.T) {
	for _, field := range []string{"id", "title", "status", "issue", "supersedes", "superseded_by", "applies_to"} {
		t.Run("required/"+field, func(t *testing.T) {
			files := readExample(t)
			lines := strings.Split(string(files[packPath]), "\n")
			lines = slices.DeleteFunc(lines, func(line string) bool { return strings.HasPrefix(line, field+": ") })
			files[packPath] = []byte(strings.Join(lines, "\n"))
			r := recordAt(t, bothOrders(t, files), "ADR-003")
			if r.Valid || r.Source.State != Malformed || !slices.ContainsFunc(r.Findings, func(f Finding) bool {
				return f.Field == field && f.Detail == "missing required field "+field
			}) {
				t.Fatalf("lost required field %s: %v", field, r.Findings)
			}
		})
	}
	for _, tc := range []struct{ name, from, to, field string }{
		{"id", "id: ADR-003", "id: ADR-033", "id"},
		{"title", `title: "Pack"`, "title: Other", "title"},
		{"status", "status: accepted", "status: rejected", "status"},
		{"invalid status", "status: accepted", "status: stale", "status"},
		{"issue missing", "issue: https://forge.example/orchard/archive/issues/103\n", "", "issue"},
		{"issue trailing", "issues/103", "issues/103/", "issue"},
		{"issue query", "https://forge.example/orchard/archive/issues/103", `"https://forge.example/orchard/archive/issues/103?x"`, "issue"},
		{"issue embedded query", "https://forge.example/orchard/archive/issues/103", `"https://forge.example/orchard/archive?/issues/103"`, "issue"},
		{"issue embedded fragment", "https://forge.example/orchard/archive/issues/103", `"https://forge.example/orchard/archive#/issues/103"`, "issue"},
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
			r := recordAt(t, bothOrders(t, files), "ADR-003")
			switch tc.name {
			case "opening", "closing", "encoding", "before H1", "H1", "separator":
				if r.RegionSHA256 != "" || len(r.Region) != 0 || r.Selectors["ADR-003.pack"].Citation != nil {
					t.Fatalf("invalid boundary yielded H=%s or a citation", r.RegionSHA256)
				}
			}
			if part := map[string]string{"issue parse": "URL", "issue scheme": "scheme", "issue credentials": "user info", "issue host": "host", "issue path": "path", "issue prefix": "path", "issue zero": "path", "issue fragment": "path", "issue query": "path", "issue embedded query": "path", "issue embedded fragment": "path", "issue trailing": "path"}[tc.name]; part != "" && !strings.HasPrefix(r.Source.Detail, "invalid source issue "+part+" ") {
				t.Fatalf("wrong URL diagnosis %q", r.Source.Detail)
			}
			if strings.HasPrefix(tc.name, "issue ") && r.Issue != "" {
				t.Fatalf("invalid issue retained %q", r.Issue)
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
		r := recordAt(t, bothOrders(t, files), "ADR-003")
		if r.Source.State != Malformed || r.RegionSHA256 != "" || r.Source.Detail != "expected record H1 after front matter" || !hasFinding(r, "h1", "invalid_source") {
			t.Fatalf("truncated H1 yielded H=%s findings=%v", r.RegionSHA256, r.Findings)
		}
	})
	t.Run("no region", func(t *testing.T) {
		files := readExample(t)
		files[packPath], _, _ = bytes.Cut(files[packPath], []byte("\n## Context"))
		r := recordAt(t, bothOrders(t, files), "ADR-003")
		if r.Valid || r.RegionSHA256 != "" || r.Source.Detail != "expected blank line after H1" || !hasFinding(r, "separator", "invalid_source") {
			t.Fatalf("missing region H=%s %v", r.RegionSHA256, r.Findings)
		}
	})
	t.Run("empty region", func(t *testing.T) {
		files := readExample(t)
		files[packPath], _, _ = bytes.Cut(files[packPath], []byte("## Context"))
		r := recordAt(t, bothOrders(t, files), "ADR-003")
		if r.Source.State != Malformed || r.RegionSHA256 != "" || r.Source.Detail != "expected blank line after H1" || !hasFinding(r, "separator", "invalid_source") {
			t.Fatalf("hashed empty region %s state=%s", r.RegionSHA256, r.Source.State)
		}
	})
	t.Run("blank body", func(t *testing.T) {
		files := readExample(t)
		header, _, _ := bytes.Cut(files[packPath], []byte("## Context"))
		files[packPath] = append(header, "  \t\r\n"...)
		r := recordAt(t, bothOrders(t, files), "ADR-003")
		if r.Source.State != Malformed || r.Status != "unknown" || r.RegionSHA256 != "" || !hasFinding(r, "separator", "invalid_source") {
			t.Fatalf("whitespace body yielded H=%s state=%s findings=%v", r.RegionSHA256, r.Source.State, r.Findings)
		}
	})
	t.Run("blank front", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, packPath, "---\n", "---\n\n")
		r := recordAt(t, bothOrders(t, files), "ADR-003")
		if !r.Valid || r.RegionSHA256 != packHash {
			t.Fatalf("blank front matter line changed source %v", r.Findings)
		}
	})
	t.Run("bad slug", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, exampleIndex, "003-pack.md", "003-Pack.md")
		files["policy/log/003-Pack.md"] = files[packPath]
		r := recordAt(t, bothOrders(t, files), "ADR-003")
		if r.Valid || !hasFinding(r, "path", "invalid_source") {
			t.Fatalf("wrong slug accepted %v", r.Findings)
		}
	})
	t.Run("filename", func(t *testing.T) {
		files := readExample(t)
		replaceFile(t, files, exampleIndex, "003-pack.md", "0030-pack.md")
		files["policy/log/0030-pack.md"] = files[packPath]
		r := recordAt(t, bothOrders(t, files), "ADR-003")
		if r.Valid || r.Status != "unknown" || !hasFinding(r, "path", "invalid_source") {
			t.Fatalf("wrong filename accepted %v", r.Findings)
		}
	})
	t.Run("document", func(t *testing.T) {
		files := readExample(t)
		files[packSidecar] = files["policy/log/clauses/001.json"]
		r := recordAt(t, bothOrders(t, files), "ADR-003")
		if r.Valid || r.Status != "accepted" || r.Declaration != nil || r.Sidecar.State != Malformed || len(r.Selectors) != 0 || !hasFinding(r, "declaration", "declaration_malformed") || !strings.Contains(r.Sidecar.Detail, "adr_id mismatch") {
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
			r := recordAt(t, bothOrders(t, files), "ADR-003")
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
	checkSourceDecisions(t)
}

type sourceVoteCase struct {
	name, label, decision string
	want                  expectation
}

func sourceVotes() []sourceVoteCase {
	return []sourceVoteCase{
		{"negative unresolved", "rejected", "This ADR was, after review, not rejected.", alert},
		{"sole adverb", "rejected", "The board reportedly rejected this ADR.", alert},
		{"active aside alone", "rejected", "The panel vetoed, after review, the decision.", alert},
		{"multiple contrary", "rejected", "We reject this ADR and withdraw our decision.", alert},
		{"shared passive", "rejected", "This decision was discussed and rejected.", alert},
		{"negative auxiliary", "rejected", "The review board never rejected this ADR.", alert},
		{"paired hedge", "rejected", "This ADR was, reportedly, rejected.", alert},
		{"paired active hedge", "rejected", "The board rejected, reportedly, this ADR.", alert},
		{"paired definite", "rejected", "This ADR was, after review and discussion, rejected.", alert},
		{"long active aside", "rejected", "The board rejected, after a very long careful independent external technical review and discussion, this ADR.", alert},
		{"overlong aside", "rejected", "This ADR, after an unusually long careful independent external technical review, was rejected.", alert},
		{"aside alone", "rejected", "This ADR, after review, was rejected.", alert},
		{"aside hedge alone", "rejected", "This ADR apparently was, after review, rejected.", alert},
		{"aside negated alone", "rejected", "This ADR was not, in fact, rejected.", alert},
		{"aside conditional alone", "rejected", "This ADR, if the vote fails, is rejected.", alert},
		{"exact target", "rejected", "We reject the record ADR-003.", alert},
		{"modified target", "rejected", "We reject this ADR template.", alert},
		{"other target", "rejected", "We reject the record ADR-004.", alert},
		{"eight tail tokens", "rejected", "We reject this ADR following extensive consultation with the elected review panel", alert},
		{"nine tail tokens", "rejected", "We reject this ADR following extensive consultation with the newly elected review panel", alert},
		{"long attribution", "accepted", "Accepted 2026-12-15 by the members of the standing design panel following a lengthy review of the available evidence.", affirmative},
		{"sole labelled", "rejected", "Final vote:\nRejected", rejection},
		{"coordinated current", "rejected", "The group accepted option B and vetoed this ADR.", alert},
		{"qualified active", "rejected", "The committee may reject ADR-003.", alert},
		{"coordinated hedge", "rejected", "The committee might reject this ADR and the panel rejected option B.", alert},
		{"listed acceptance", "accepted", "- Accepted.", noEvidence},
		{"styled recorded", "accepted", "**Recorded 2026-04-30.** Use storage.", affirmative},
		{"affirmed", "accepted", "Accepted, regardless of whether the test passes.", alert},
		{"separate condition", "accepted", "Accepted. Revisit if necessary.", affirmative},
		{"passive with modifier", "rejected", "After review this ADR has just been rejected.", alert},
		{"active", "accepted", "**Accepted 2026-12-11** by the Captain.", affirmative},
		{"ratified", "accepted", "Ratified by the Captain.", affirmative},
		{"approved", "accepted", "Approved as drafted.", affirmative},
		{"recorded", "accepted", "Recorded 2026-04-30.", affirmative},
		{"decided", "accepted", "Decided 2026-12-13.", affirmative},
		{"adopt", "accepted", "Adopt option X.", affirmative},
		{"actual proposal", "proposed", "Proposed.", expectation{"explicit", "P", "proposed", "proposed", false}},
		{"same line reversal", "accepted", "Accepted. We now reject this record.", localHold},
		{"same line withdrawal", "accepted", "Accepted. We withdraw this decision.", localHold},
		{"unresolved tail", "rejected", "We reject this ADR following extensive consultation with the design panel on Monday.", alert},
		{"withdrawn alone", "rejected", "This decision is withdrawn.", alert},
		{"hedge alone", "rejected", "This ADR appears to have been rejected.", alert},
		{"passive alone", "rejected", "This ADR was unanimously rejected.", alert},
		{"veto alone", "rejected", "**Update:** The review panel has vetoed this record.", alert},
		{"perfect alone", "rejected", "The design panel has now rejected this record following consultation.", alert},
		{"passive perfect alone", "rejected", "This decision has now been formally rejected.", alert},
		{"unclear link", "rejected", "This ADR was deemed rejected.", alert},
		{"missing auxiliary", "rejected", "This ADR formally rejected.", alert},
		{"no auxiliary", "rejected", "This ADR stands rejected.", alert},
		{"no subject", "rejected", "Reject this ADR.", alert},
		{"twelve prefix tokens", "rejected", "The five elected members of the newly constituted review board have unanimously rejected ADR-003.", alert},
		{"thirteen prefix tokens", "rejected", "The five elected members of the newly constituted review board have now unanimously rejected ADR-003.", alert},
		{"eighth token condition", "rejected", "We reject ADR-003 after a further round of review only if necessary.", alert},
		{"ninth token condition", "rejected", "We reject ADR-003 after a further round of public review only if necessary.", alert},
		{"withdrawal alone", "rejected", "We withdraw this decision.", alert},
		{"actual rejection", "rejected", "**Rejected**.", rejection},
		{"record rejection", "rejected", "Rejected: the proposal lacks evidence.", rejection},
		{"nested Decision rejection", "rejected", "Pending.\n### Decision addendum\nRejected: insufficient evidence.", rejection},
		{"nested conflict", "accepted", "Accepted.\n### Review\nRejected.", disagreement},
		{"standalone rejection", "rejected", "## Decision addendum\n**Rejected.**", rejection},
		{"addendum conflict", "accepted", "## Decision addendum\nDecided: adopt.\n**Rejected.**", disagreement},
		{"unaccepted option", "rejected", "Pending.\n### Storage\nRejected: a designated repo", alert},
		{"unrelated acceptance", "accepted", "Accepted.\n## Decision addendum\n### Storage\nRejected: a designated repo", localHold},
		{"nested reason", "accepted", "Pending.\n### Outcome\nRejected: a material risk", expectation{"explicit", "R", "rejected", "unknown", true}},
		{"undecided addendum", "accepted", "Accepted.\n## Decision addendum\n**Rejected.**\n- **Reason.** Risk.", disagreement},
		{"reasons after vote", "accepted", "Accepted.\n**Rejected.**\n- **Reason.** Risk.", disagreement},
		{"rejection with reasons", "rejected", "**Rejected.**\n- **Reason.** Insufficient evidence.", rejection},
		{"supersession", "superseded", "Superseded by ADR-004.", expectation{"explicit", "S", "superseded", "superseded", false}},
		{"ambiguous", "rejected", "_To be recorded._", noEvidence},
		{"design", "accepted", "Use local storage.", noEvidence},
		{"proposed design", "proposed", "Proposed storage layout changes follow.", noEvidence},
		{"rejection prose", "rejected", "Rejected alternatives include the old policy.", alert},
		{"ambiguous accepted", "accepted", "Accepted inputs must be valid.", noEvidence},
		{"styled rejection prose", "rejected", "**Rejected** alternatives include the old policy.", alert},
		{"styled proposal prose", "proposed", "**Proposed** storage layout changes follow.", noEvidence},
		{"styled acceptance prose", "accepted", "**Accepted** inputs must be valid.", noEvidence},
		{"bare decision", "accepted", "**Accepted.**", affirmative},
		{"styled option", "accepted", "Adopt option **B**.", affirmative},
		{"inline code", "accepted", "`Accepted.`", noEvidence},
		{"later mixed", "superseded", "Accepted.\nSuperseded by ADR-004.", expectation{"explicit", "AS", "superseded", "superseded", false}},
		{"mixed conflicting", "rejected", "Rejected.\nAccepted.", expectation{"explicit", "RA", "unknown", "unknown", true}},
		{"negated", "accepted", "Not accepted.", noEvidence},
		{"quoted", "proposed", "> Proposed.", noEvidence},
		{"fenced", "rejected", "~~~\nRejected.\n~~~", noEvidence},
		{"both", "rejected", "Accepted.\nRejected.", disagreement},
		{"placeholder", "accepted", "_Accepted._", noEvidence},
		{"unconfirmed superseded", "superseded", "Accepted.", expectation{"explicit", "A", "accepted", "unknown", true}},
		{"pre Context", "proposed", "Pending.", noEvidence},
		{"nested", "accepted", "_To be recorded._\n## Addendum\n### Recommendation / Decision (2026-01-01)\nAccepted.", affirmative},
		{"repeated Context", "accepted", "Accepted.\n## Context\nMore background.", affirmative},
		{"boundary", "accepted", "Pending.\n## Other\nAccepted.", noEvidence},
		{"misleading heading", "accepted", "Pending.\n## Decisions already made\nAccepted.", noEvidence},
		{"unknown label", "unknown", "Accepted.", expectation{"explicit", "A", "accepted", "unknown", false}},
	}
}

func checkSourceDecisions(t *testing.T) {
	t.Helper()
	for _, tc := range sourceVotes() {
		for _, order := range []string{"forward", "reverse"} {
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				files := readExample(t)
				setPackStatus(t, files, tc.label)
				delete(files, packSidecar)
				replaceFile(t, files, packPath, "Accepted.", tc.decision)
				replaceFile(t, files, packPath, "## Context", "**Status: proposed**\n\n## Context")
				if order == "reverse" {
					reverseIndex(t, files)
				}
				r := recordAt(t, loadFiles(t, files), "ADR-003")
				checkEvidence(t, r, tc.want)
				if !hasFinding(r, "declaration", "declaration_absent") {
					t.Fatalf("missing gap %v", r.Findings)
				}
			})
		}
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
			r := recordAt(t, bothOrders(t, files), "ADR-003")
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
		r := recordAt(t, bothOrders(t, files), "ADR-119")
		if r.Status != "unknown" || !hasFinding(r, "title", "invalid_source") {
			t.Fatalf("long title accepted %s", r.Status)
		}
	})
	t.Run("later supersession", func(t *testing.T) {
		files := readExample(t)
		setPackStatus(t, files, "superseded")
		replaceFile(t, files, packPath, "superseded_by: []", `superseded_by: ["ADR-004"]`)
		replaceFile(t, files, exampleIndex, `"supersedes": ["ADR-002"], "superseded_by": []`, `"supersedes": ["ADR-002"], "superseded_by": ["ADR-004"]`)
		r := recordAt(t, bothOrders(t, files), "ADR-003")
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
		r := recordAt(t, bothOrders(t, files), "ADR-003")
		if r.Status != "unknown" || !hasFinding(r, "status", "decision_conflict") || !hasFinding(r, "status", "status_uncertain") {
			t.Fatalf("successor hid rejection %s %v", r.Status, r.Findings)
		}
	})
	t.Run("disputed successor", func(t *testing.T) {
		files := readExample(t)
		setPackStatus(t, files, "superseded")
		replaceFile(t, files, exampleIndex, `"supersedes": ["ADR-002"], "superseded_by": []`, `"supersedes": ["ADR-002"], "superseded_by": ["ADR-004"]`)
		r := recordAt(t, bothOrders(t, files), "ADR-003")
		if r.Status != "unknown" || !hasFinding(r, "superseded_by", "copy_mismatch") || !hasFinding(r, "status", "decision_conflict") {
			t.Fatalf("uncorroborated successor %s %v", r.Status, r.Findings)
		}
	})
}

// Compare otherwise identical sources with both external labels changed.
// Removing the links also removes the reciprocal copies from their targets.
func packCopyFiles(t *testing.T, label string, remove bool, links, order string) map[string][]byte {
	t.Helper()
	files := readExample(t)
	if links == "empty" {
		start, _, ok := bytes.Cut(files[packSidecar], []byte(`"relationships":`))
		if !ok {
			t.Fatal("missing relationships")
		}
		files[packSidecar] = append(start, `"relationships": [], "exclusions": [], "deviations": []}`...)
	}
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
	return files
}

func checkPackCopies(t *testing.T, label string, remove bool, links, order string) {
	t.Helper()
	files := packCopyFiles(t, label, remove, links, order)
	original := bytes.Clone(files[packSidecar])
	a := loadFiles(t, files)
	r := recordAt(t, a, "ADR-003")
	checkEvidence(t, r, expectation{"opposed labels", "A", "accepted", "unknown", true})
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
			r := recordAt(t, bothOrders(t, files), "ADR-003")
			start := bytes.Index(files[packPath], []byte("## Context"))
			if name == "boundary" {
				start--
			}
			rawLine := packLine
			if name == "line whitespace" {
				rawLine += " \t"
			}
			line := 30
			if name == "front only" || name == "boundary" {
				line++
			}
			if r.Metadata != Strict || len(r.Entries) != 1 || r.Entries[0].Span != (Span{line, line}) || r.Entries[0].Raw != rawLine || r.Status != "accepted" {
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
				r := recordAt(t, bothOrders(t, files), "ADR-003")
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
				r := recordAt(t, bothOrders(t, files), "ADR-003")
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
			a := bothOrders(t, files)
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
			r := recordAt(t, bothOrders(t, files), "ADR-003")
			if !r.Selectors["ADR-003.pack"].Valid || r.Selectors["ADR-003.pack"].Citation.Span != (Span{24, 24}) {
				t.Fatal("metadata altered citation")
			}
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
			if e.Span.Start < 30 || e.Span.Start != e.Span.End || e.Raw != strings.Split(tc.line, "\n")[e.Span.Start-30] {
				t.Fatalf("wrong raw span %+v", e)
			}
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
				if !e.Fields["amends"].Conflict || !r.Entries[1].Fields["amends"].Conflict ||
					!e.Fields["amends"].Uncertain || !r.Entries[1].Fields["amends"].Uncertain || !slices.Contains(r.Entries[1].Fields["amends"].Values, "ADR-004") || !hasFinding(r, "body.amends", "metadata_conflict") {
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

// Each line is an independent #6427 regression. Keep the final LF.
const unsupportedLines = `Following ADR-004, this ADR was rejected.
Under ADR-004, this ADR is rejected.
After reviewing ADR-004, ADR-003 was rejected.
The board votes for ADR-004 and this ADR is rejected.
We agree with ADR-004 and this ADR is rejected.
The board ruled in favor of ADR-004 and this ADR was rejected.
The proposal cited in ADR-004 and ADR-003 was rejected.
The board voted for ADR-004 and ADR-003 was rejected.
The board has not rejected option B and has vetoed this ADR.
The board was not convinced and rejected this ADR.
The board was not persuaded and has rejected this ADR.
This ADR, after a long, careful review, was rejected.
The board rejected, after a long, careful review, this ADR.
In contrast with ADR-004, this ADR was rejected.
The proposal described in ADR-004 and ADR-003 was rejected.
The panel did not agree and management rejected this ADR.
The board did not reject, after review, this ADR or veto this record.
The board has not rejected, after review, this ADR or vetoed this record.
The board might reject, after review, this ADR or veto this record.
This ADR was not discussed and reviewers rejected this ADR.
This ADR was not adopted and three of four reviewers rejected ADR-003.
This ADR was discussed and reviewers rejected this ADR.
The board did not vote for ADR-004, and ADR-003 was rejected.
The board did not vote for ADR-004 and this ADR was rejected.
The board voted unanimously for ADR-004 and this ADR was rejected.
The proposal cited in this ADR was rejected.
The reviewers did not agree and have since rejected this ADR.
The board ruled in favor of ADR-004 and ADR-003 was rejected.
The board votes for ADR-004 and ADR-003 is rejected.
`

func outcomeFiles(t *testing.T, line string, prior bool) (map[string][]byte, expectation) {
	t.Helper()
	files := readExample(t)
	want := slotHold
	if !prior {
		setPackStatus(t, files, "rejected")
		replaceFile(t, files, packPath, "Accepted.", "")
		want = unsupported
	}
	if line == "Rejected." {
		want = rejection
		if prior {
			want = disagreement
		}
	}
	replaceFile(t, files, packPath, "## Consequences", "### Outcome\n"+line+"\n\n## Consequences")
	return files, want
}

func TestUnsupportedOutcomes(t *testing.T) {
	if fmt.Sprintf("%x", sha256.Sum256([]byte(unsupportedLines))) != "8edd7c5756a570c91c11f557a091a4edae179c591f7bbf8856fce4705ac6c95f" {
		t.Fatal("changed #6427 inputs")
	}
	for i, line := range append(strings.Split(strings.TrimSuffix(unsupportedLines, "\n"), "\n"), "Rejected.") {
		for _, prior := range []bool{true, false} {
			for _, order := range []string{"forward", "reverse"} {
				t.Run(fmt.Sprintf("%02d/prior=%t/%s", i+1, prior, order), func(t *testing.T) {
					files, want := outcomeFiles(t, line, prior)
					if order == "reverse" {
						reverseIndex(t, files)
					}
					r := recordAt(t, loadFiles(t, files), "ADR-003")
					checkEvidence(t, r, want)
					if len(r.Findings) > 1 || !r.Valid || r.Metadata != Strict || len(r.Entries) != 1 || r.Entries[0].Raw != packLine || r.Entries[0].Span != (Span{33, 33}) ||
						r.Declaration == nil || !bytes.Equal(r.Sidecar.Raw, files[packSidecar]) || !bytes.Equal(r.Declaration.Raw, files[packSidecar]) {
						t.Fatalf("lost independent evidence %v %+v", r.Findings, r.Entries)
					}
					if c := r.Selectors["ADR-003.pack"].Citation; c == nil || c.Span != (Span{24, 24}) || c.Revision != exampleCommit || c.ClauseID != "ADR-003.pack" {
						t.Fatalf("citation %+v", c)
					}
					last := r.Observations[len(r.Observations)-1]
					if last.Span != (Span{29, 29}) || !slices.Equal(last.HeadingPath, []string{"Decision", "Outcome"}) || last.Form != line {
						t.Fatalf("slot %+v", last)
					}
				})
			}
		}
	}
}

const fleetChoice = "## Decision addendum\n**Decided: the unit is the fleet.**\n"
const addendumOptions = "**Rejected.**\n- **Amber lens.** Dim.\n- **Violet filter.** Costly.\n\n**Notes.**\n- **Testing.** Required."

func decisionEvidenceCases() []verdictCase {
	const choice = fleetChoice
	const options = addendumOptions
	const pair = "Rejected: a blue lens (dim) and a green lens (bright)."
	const context = "## Context\n"
	const date = "## Decision (2026-05-19)\nApproved as drafted.\n"
	const summary = "##  dEcIsIoN SuMmArY  \t\nApproved as drafted.\n"
	const prefix = "## Decision\n"
	const hold = "### Outcome\nMotion carried over."
	const long = " by a panel "
	cases := []verdictCase{
		{"nested summary", "### Decision summary\nRejected.\n### Context\n" + date, affirmative},
		{"summary between contexts", context + summary + context, affirmative},
		{"dated before", date + context, affirmative}, {"summary before", summary + context, noEvidence},
		{"dated after", context + date, affirmative}, {"summary after", context + summary, affirmative},
		{"dated no context", date, affirmative}, {"summary no context", summary, affirmative},
		{"repeated context", date + context + context, affirmative}, {"ordinary before", prefix + "Accepted.\n" + context, affirmative},
		{"dated summary", "## Decision summary (2026-05-19)\nAccepted.\n" + context, affirmative},
		{"first level", "# Decision\nAccepted.", affirmative}, {"last level", "###### Other / Decision\nAccepted.", affirmative},
		{"plural", "## Decisions\nAccepted.", noEvidence}, {"incidental", "## The decision\nAccepted.", noEvidence},
		{"status", "**Status: Accepted.**\n" + context, noEvidence},
	}
	for _, tc := range []verdictCase{

		{"outside heading slot", "### **Outcome**:\n\nStill considering.", unsupported},
		{"inside heading slot", "### **Outcome:**\n\nStill considering.", unsupported},
		{"outside heading punctuation", "### **Outcome**:\nStill considering.", unsupported},
		{"dated prose", "## Decision (2026-05-19)\nOrdinary language.", noEvidence},
		{"punctuated decision", "## Decision:\nOrdinary language.", unsupported},
		{"italic title", "### *Outcome*\nStill considering.", noEvidence},
		{"broken title", "### **Outcome\nStill considering.", noEvidence},
		{"label break annotated", "### Final outcome (panel):\n\nStill considering.", noEvidence},
		{"annotated adjacent only", "### Final vote (panel)\nApproved.\nMotion carried over.", affirmative},
		{"inside heading punctuation", "### **Outcome:**\nStill considering.", unsupported},
		{"slash payload", "Accepted.\n### Recommendation / Decision: Rejected.", disagreement},
		{"slot warning", "### Outcome\nAccepted by the panel and withdrawn.", slotHold},
		{"slot example label", "Outcome: Example: Rejected.", noEvidence},
		{"nested date", "### Decision summary\nRejected.\n#### Decision (2026-05-19)\nApproved as drafted.\n## Context", affirmative},
		{"emphatic label", "Accepted.\n**Final vote:** Rejected.", disagreement},
		{"label and example", "### Outcome\nExample: Rejected.", noEvidence},
		{"annotated heading", "### Final outcome (panel):\nStill considering.", unsupported},
		{"listed shorthand", "Outcome.\n- Rejected.", expectation{"opposed", "R", "rejected", "unknown", true}},
		{"comma after attribution", "Accepted by a panel, unless appealed.", alert},
		{"opaque labelled", "### Vote\nOutcome: `Rejected.`", noEvidence},
		{"new label dot", "Accepted by the panel, Verdict. Rejected.", expectation{"attached and explicit", "UR", "unknown", "unknown", true}},
		{"soft new label", "Accepted by the panel, **Vote:** still pending.", alert},
		{"bold attribution label", "Accepted by the panel, **Vote** Motion carried over.", alert},
		{"annotated attribution label", "Approved by all, **Final result (panel)** Later.", alert},
		{"opaque attribution label", "Approved by all, `example **Vote** Later`.", affirmative},
		{"opaque slash", "### Recommendation / Decision: `Rejected.`", noEvidence},
		{"later keyword", "Accepted.\n### Outcome\n**Other.** Rejected.", slotHold},
		{"quote wrap", "### Outcome\n`A.\nRejected.`", noEvidence},
		{"wrapped code marker", "Accepted.\n### Outcome\n`A.\n**Rejected.**\nB.`", opaque},
		{"wrapped quote label", "Accepted.\n### Outcome\n“A.\nFinal vote:\n- Rejected.\nB.”", opaque},
		{"different tick lengths", "Accepted.\n### Outcome\n``example `. Rejected. end``", opaque},
		{"between spans", "Accepted.\n``example ` end``. Rejected. `opaque`", disagreement},
		{"after code", "Accepted.\n``example `. Rejected. end``. Rejected.", disagreement},
		{"unmatched code", "Accepted.\n``example `. Rejected.", disagreement},
		{"item continuation", "- First step.\n  Accepted.", noEvidence},
		{"numbered continuation", "2) First step!\n   **Approved.**", noEvidence},
		{"labelled continuation", "- First step.\n  Vote: Accepted.", affirmative},
		{"contrary continuation", "Accepted.\n- First step.\n  Rejected.", disagreement},
		{"after list", "- First step.\n\nAccepted.", affirmative},
		{"adjacent item", "Final vote:\n- Approved.", affirmative},
		{"bare", "Accepted.", affirmative}, {"approved", "Approved!", affirmative}, {"draft", "Approved as drafted.", affirmative},
		{"ratified", "Ratified.", affirmative}, {"decided", "Decided.", affirmative}, {"adopted", "Adopted.", affirmative},
		{"recorded", "Recorded 2024-02-29 after discussion.", affirmative}, {"bad date", "Recorded 2025-02-29.", noEvidence},
		{"design", "Accepted: a design.", affirmative}, {"unknown date", "Accepted (date not stated).", affirmative},
		{"dated attribution", "Approved (2024-02-29, panel).", affirmative}, {"dated note", "Accepted 2024-02-29 (confirmed).", affirmative},
		{"dated ratification", "Accepted (2024-02-29), ratified by the panel.", affirmative},
		{"path", "Accepted for src.", affirmative}, {"deep path", "Accepted for lib/a_b-2.go.", affirmative},
		{"empty component", "Accepted for x//y.", noEvidence}, {"absolute", "Accepted for /x.", noEvidence},
		{"bare adoption", "Adopt option Z9.", affirmative}, {"bold phrase", "Adopt **option Z9**.", affirmative},
		{"comma with", "Adopt option Z9, with tests.", affirmative}, {"option note", "Adopt option Z9 (red) with tests.", affirmative},
		{"comma continuation", "Adopt option Z9, locally.", alert}, {"comma after A", "Accepted. Adopt **option Z9**, locally.", localHold},
		{"nested option tail", "Accepted. Adopt option Z9 (red (fast)), locally.", localHold},
		{"nested option with", "Adopt option Z9 (red (fast)), with tests.", affirmative},
		{"option comma note", "Accepted. Adopt option Z9 (red), locally (fast).", localHold},
		{"option comma wrap", "Adopt option Z9 (red),\nlocally (fast): proceed.", alert},
		{"option comma with note", "Adopt option Z9 (red), with tests (fast).", affirmative},
		{"dated note comma", "Accepted. Approved 2024-02-29 (red), locally (fast).", localHold},
		{"dated attribution comma", "Approved (2024-02-29, panel), locally (fast).", alert},
		{"comma qualified", "Adopt option Z9, with tests if funded.", alert}, {"question", "Accepted?", alert},
		{"qualified design", "Accepted: ship subject to review.", alert}, {"defer", "Accepted. Deferred.", localHold},
		{"separate design", "Accepted. Revisit if necessary.", affirmative},
		{"no marker", "Accepted inputs. Accepted cost. Recorded notes. Option B adopted. Adopt D. Not accepted.", noEvidence},
		{"opaque", "\"Rejected.\"\n\n'Accepted.'\n\n`Accepted.`\n\n*Accepted.*", noEvidence},
		{"residue", "### Outcome\n`Rejected` remains.", unsupported}, {"no join", "Acc`x`epted.", noEvidence},
		{"residue vote", "“Example.” Accepted.", noEvidence}, {"later after example", "Example: Rejected. Accepted.", affirmative},
		{"example section", "### Examples\n#### Outcome\nRejected.", noEvidence},
		{"unclosed fence", "~~~go\nAccepted.\n~~\nRejected.", noEvidence},
		{"foreign label", "### Review\n**ADR-004.** Rejected.", unsupported},
		{"familiar noun", "### Reviewer authority\nMotion carried over.", noEvidence},
		{"compound heading", "### Verdict + audit shape\nMotion carried over.", noEvidence},
		{"empty slot", "### Result\n**Verdict:**\n\n> Rejected.", noEvidence},
		{"slot", hold, unsupported}, {"other slot", "### Final result\n###### Notes\nQuorum tomorrow.", unsupported},
		{"annotation", "**Final decision (panel): Local plan.**", unsupported},
		{"nested colons", "**Final vote:** Outcome: Result: Accepted.", affirmative},
		{"opaque slot", "### Vote\n“Rejected.”", noEvidence},
		{"parenthesized design", "Approved (2026-01-01, local. external).", affirmative},
		{"nested labels", "**Final vote:** Outcome: **Result.** Accepted.", affirmative},
		{"item", "Decision\n  7) Approved.", affirmative}, {"label cancelled", "Decision\n\n- Approved.", noEvidence},
		{"tail label", "Accepted. Decision: an alternate path.", slotHold},
		{"attached label", "Accepted by council, Outcome: Rejected.", alert},
		{"conditional wrap", "Approved by all\nsubject to agreement.", alert},
		{"short attribution", "Approved" + long + "of three.", affirmative},
		{"long attribution", "Approved" + long + strings.Repeat("member ", 5000) + "today.", affirmative},
		{"far condition", "Approved" + long + strings.Repeat("member ", 5000) + "\nif ready.", alert},
		{"marker across wrap", "Our proposal was\nreplaced.", alert},
		{"vote paragraph", "Accepted.\nWe veto the draft.", localHold},
		{"distant paragraph", "Accepted.\n\nWe veto the draft.", affirmative},
		{"whole words", "ADR-003β rejected. ADR-003.pack rejected. ADR-003’s rejection. Our ADR gate-rejected.", noEvidence},
		{"outgoing", "This ADR supersedes ADR-004.", noEvidence},
		{"rejected pending", "Rejected pending appeal.", alert}, {"withdrawal", "Withdrawal.", alert},
		{"direct because", "Accepted. Rejected because the evidence failed.", disagreement},
		{"direct bullet", "Accepted.\n- Rejected because this ADR is unsafe.", disagreement},
		{"contrary", "Accepted. Rejected.", disagreement}, {"contrary listed", "Accepted.\n- Rejected.", disagreement},
		{"contrary deep", "Accepted.\n###### Detail\nRejected.", disagreement},
		{"contrary labelled", "Accepted.\nFinal vote\nRejected", disagreement},
		{"repeat", "Accepted. Approved.", repeated},
		{"U first", "Vetoed. Accepted. Rejected.", expectation{"incompatible", "UAR", "unknown", "unknown", true}},
		{"U middle", "Accepted. Withdrawn. Rejected.", expectation{"incompatible", "AUR", "unknown", "unknown", true}},
		{"U last", "Accepted. Rejected. Vetoed.", expectation{"incompatible", "ARU", "unknown", "unknown", true}},
		{"R and U", "Rejected. Withdrawn.", expectation{"opposed", "RU", "unknown", "unknown", true}},
		{"proposal", "Accepted. Proposed.", expectation{"incompatible", "AP", "unknown", "unknown", true}},
		{"renamed pair", "Accepted.\n### Storage\n" + pair, isolated},
		{"pair stale", "Accepted.\n### Decision\n#### Storage\n" + pair, localHold},
		{"broken pair", "Accepted.\n### Storage\nRejected: a blue lens (dim) and a green lens.", localHold},
		{"renamed single", "Accepted.\n### Storage\nRejected: an amber lens.", localHold},
		{"renamed dash", "Accepted.\n### Storage\n- **Blue lens.** Rejected — glare.", localHold},
		{"renamed artifact", "Accepted.\n### Packaging\nRejected: reusing the `v8` format.", isolated},
		{"literal sentinel", "Accepted.\n### Optics\nRejected: reusing the \x01 format.", localHold},
		{"neutral artifact", "Accepted.\n### Optics\nRejected: reusing the `S2` lens mount.", isolated},
		{"neutral artifact single", "Accepted.\n### Optics\nRejected: reusing the `S2` filter.", isolated},
		{"neutral pair", "Accepted.\n### Optics\n" + pair, isolated},
		{"neutral omission", "Accepted.\n### Optics\nRejected: a mirror (dim) and no log (missing).", isolated},
		{"neutral single", "Accepted.\n### Optics\nRejected: an amber lens.", localHold},
		{"neutral dash", "Accepted.\n### Optics\n- **Blue lens.** Rejected — glare.", localHold},
		{"first reason only", "Accepted.\n### Optics\nRejected: a first reason (glare) and a blue lens (cost).", localHold},
		{"second reason only", "Accepted.\n### Optics\nRejected: a blue lens (glare) and a second reason (cost).", localHold},
		{"neutral artifact reversal", "Accepted.\n### Optics\nRejected: reusing the `S2` was rejected.", localHold},
		{"neutral single reason", "Accepted.\n### Optics\nRejected: a second reason.", localHold},
		{"neutral dash reason", "Accepted.\n### Optics\n- **First reason.** Rejected — glare.", localHold},
		{"neutral rationale", "Accepted.\n### Rationale\n" + pair, localHold},
		{"neutral stale", "### Optics\n" + pair, alert},
		{"artifact in slot", "Accepted.\n### Outcome\nRejected: reusing the `v8` format.", slotHold},
		{"same names", choice + strings.Replace(options, "Violet filter", "Amber lens", 1), localHold},
		{"ordinary reasons", choice + strings.NewReplacer("Amber lens", "Cost", "Violet filter", "Risk").Replace(options), disagreement},
		{"missing first", choice + strings.Replace(options, "- **Amber lens.** Dim.\n", "", 1), localHold},
		{"missing second", choice + strings.Replace(options, "- **Violet filter.** Costly.\n", "", 1), localHold},
		{"missing section", choice + strings.Replace(options, "**Notes.**", "Notes.", 1), localHold},
		{"missing blank", choice + strings.Replace(options, "\n\n", "\n", 1), localHold},
		{"missing tail", choice + strings.Replace(options, "- **Testing.** Required.", "", 1), localHold},
		{"bullet vote", choice + strings.Replace(options, "Dim.", "Outcome: Deferred.", 1), localHold},
		{"bullet reversal", choice + strings.Replace(options, "Dim.", "Rejected.", 1), twiceHeld},
		{"bullet disguised", choice + strings.Replace(options, "Dim.", "We veto the proposal.", 1), twiceHeld},
		{"renamed", choice + options, isolated}, {"reasons", choice + strings.NewReplacer("Amber lens", "Reason", "Violet filter", "Second reason").Replace(options), disagreement},
		{"stale", choice + "Another topic.\n" + options, localHold},
		{"wrapped step", choice + "1. Use `A.\n**Rejected.**\nB.`.\n" + options, isolated},
		{"numbered detail", choice + "1. Assemble.\n**Lenses — mounting.** Fit the rings.\n" + options, isolated},
		{"after steps", choice + "1. Assemble.\n**Discussion.** Another topic.\n" + options, localHold},
		{"styled interruption", choice + "**Discussion.** Another topic.\n" + options, localHold},
		{"intervening", choice + "**Details.** We revoke that choice.\n" + options, twiceHeld},
		{"contrary choice", choice + "Rejected.\n" + options, expectation{"contrary and stale", "ARU", "unknown", "unknown", true}},
		{"bullet alert", choice + strings.Replace(options, "Dim.", "We revoke this choice.", 1), twiceHeld},
		{"explicit verdict", choice + "Final vote\n" + options, disagreement},
		{"explicit numbered with reversal", "Accepted.\n- **Rejected (x):** we veto this record.", localHold},
		{"paired preference", "Accepted.\n### Other\nWe prefer speed over cost.\nRejected: a **gold lens** (dim) and a **blue filter** (bright).", isolated},
		{"reuse pair", "Accepted.\n### Router reuses a disk\nRejected: a mirror (dim) and no log (missing).", isolated},
		{"label break", "Accepted.\n### Notes\n**Vote:**\n#### More\n- Accepted.", affirmative},
		{"no adjacency", "Accepted.\n### Notes\nFinal vote:\n~~~\n~~~\nUnclear.", affirmative},
		{"pending fence", "Accepted\n~~~\nRejected.\n~~~", affirmative},
		{"fence flush", "Accepted\n~~~\nRejected.\n~~~\nInputs are validated.", affirmative},
		{"overwritten level", "### Decision\nAccepted.\n### Decision\n#### Storage\n" + pair, localHold},
		{"gap occupied", choice + strings.Replace(options, "\n\n", "\nUnrelated.\n", 1), localHold},
		{"bad first bullet", choice + strings.Replace(options, "- **Amber lens.** Dim.", "- Not described.", 1), localHold},
		{"bad second bullet", choice + strings.Replace(options, "- **Violet filter.** Costly.", "- Not described.", 1), localHold},
		{"first label blank", choice + strings.Replace(options, "**Notes.**", "", 1), localHold},
		{"fence adjacency", "Final vote:\n~~~\n~~~\nMotion carried over.", noEvidence},
		{"label after heading", "Final vote\n### Notes\nMotion carried over.", noEvidence},
		{"pending heading", "Accepted\n### More\nChanges", affirmative},
		{"pending quote", "Accepted\n> Quoted.", affirmative},
		{"pending item", "Accepted\n- Added.", affirmative},
		{"pending blank", "Accepted\n\nRevisit.", affirmative},
		{"pending label", "Accepted\nFinal vote: Rejected.", disagreement},
		{"pending marker", "Accepted\n**Rejected.**", disagreement},
		{"pending choice", "Accepted\n**Decided: the region is local.**", repeated},
	} {
		cases = append(cases, verdictCase{tc.name, prefix + tc.text, tc.want})
	}
	return cases
}

func decisionEvidenceFiles(t *testing.T, tc verdictCase) map[string][]byte {
	t.Helper()
	files := readExample(t)
	if tc.name == "unclosed fence" {
		replaceFile(t, files, packPath, "Accepted.", "")
		files[packPath] = append(files[packPath], tc.text...)
	} else {
		replaceFile(t, files, packPath, "## Context\n\nSmall files waste storage.\n\n## Decision\n\nAccepted.", tc.text+"\n\n## Decision")
	}
	return files
}

func TestDecisionEvidence(t *testing.T) {
	for _, tc := range decisionEvidenceCases() {
		for _, order := range []string{"forward", "reverse"} {
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				files := decisionEvidenceFiles(t, tc)
				if order == "reverse" {
					reverseIndex(t, files)
				}
				r := recordAt(t, loadFiles(t, files), "ADR-003")
				checkEvidence(t, r, tc.want)
				if !r.Valid || r.Selectors["ADR-003.pack"].Citation == nil || len(r.Findings) > 1 {
					t.Fatalf("collateral damage %v", r.Findings)
				}
			})
		}
	}
}

func packCitation(line int) Citation {
	return Citation{RecordID: "ADR-003", ClauseID: "ADR-003.pack", Path: packPath, Revision: exampleCommit,
		HeadingPath: []string{"Decision", "Amendment"}, Span: Span{line, line},
		Quote: "- **Storage.** Pack records together using the encoding from ADR-001."}
}

func boundaryFiles(t *testing.T, input string) (map[string][]byte, Citation) {
	t.Helper()
	files := readExample(t)
	replaceFile(t, files, packPath, "## Decision\n\nAccepted.", input+"\n## Decision")
	return files, packCitation(23 + strings.Count(input, "\n"))
}

// Literal globs in an annotation cannot open or close label emphasis.
func annotatedOutcomes() []struct{ name, heading string } {
	return []struct{ name, heading string }{
		{"plain", "Final outcome (panel):"},
		{"paired", "**Final outcome (panel):**"},
		{"code", "Final outcome (`src/**`):"},
		{"quoted", `Final outcome ("src/**"):`},
		{"paired code", "**Final outcome (`src/**`):**"},
	}
}

func TestAnnotatedOutcomeLoad(t *testing.T) {
	for _, tc := range annotatedOutcomes() {
		t.Run(tc.name, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, "## Consequences", "### "+tc.heading+"\nStill considering.\n\n## Consequences")
			r := recordAt(t, bothOrders(t, files), "ADR-003")
			want := []Observation{
				{Path: packPath, HeadingPath: []string{"Decision"}, Span: Span{20, 20}, Form: "Accepted.", Disposition: "accepted"},
				{Path: packPath, HeadingPath: []string{"Decision", tc.heading}, Span: Span{29, 29}, Form: "Still considering.", Disposition: "unknown"},
			}
			if !reflect.DeepEqual(r.Observations, want) {
				t.Errorf("annotated outcome (see adrclause/README.md Decision evidence): got %+v want %+v", r.Observations, want)
			}
			checkEvidence(t, r, slotHold)
			citation := packCitation(24)
			if !reflect.DeepEqual(r.Selectors[citation.ClauseID], Selection{Count: 1, Valid: true, Citation: &citation}) {
				t.Fatalf("changed pack citation %+v", r.Selectors)
			}
		})
	}
}

func TestDecisionBoundaries(t *testing.T) {
	decisionBoundaries(func(name, input string, want expectation, observations ...Observation) {
		var forward Archive
		for _, order := range []string{"forward", "reverse"} {
			t.Run(name+"/"+order, func(t *testing.T) {
				files, citation := boundaryFiles(t, input)
				if order == "reverse" {
					reverseIndex(t, files)
				}
				archive := loadFiles(t, files)
				record := recordAt(t, archive, "ADR-003")
				if order == "forward" {
					forward = archive
				} else if forward.Records != nil {
					slices.Reverse(archive.Order)
					if !reflect.DeepEqual(forward.Records, archive.Records) || !slices.Equal(forward.Order, archive.Order) {
						t.Fatal("index order changed evidence")
					}
				}
				if !reflect.DeepEqual(record.Observations, observations) {
					t.Errorf("adrclause/README.md Decision evidence: got %+v want %+v, Decision=%s Status=%s causes=%v", record.Observations, observations, record.Decision, record.Status, record.Findings)
				}
				checkEvidence(t, record, want)
				line := citation.Span.Start
				if len(archive.Findings) != 0 || len(record.Findings) > 1 || len(record.Findings) == 1 && record.Findings[0].Field != "status" ||
					record.Metadata != Strict || len(record.Entries) != 1 || record.Entries[0].Raw != packLine || record.Entries[0].Span != (Span{line + 6, line + 6}) ||
					!bytes.Equal(record.Source.Raw, files[packPath]) || !bytes.Equal(record.Sidecar.Raw, files[packSidecar]) || record.Declaration == nil || !bytes.Equal(record.Declaration.Raw, files[packSidecar]) {
					t.Fatalf("changed source, declaration or metadata at %d: %+v %v %v", line+6, record.Entries, archive.Findings, record.Findings)
				}
				if !record.Valid || len(record.Selectors) != 1 || !reflect.DeepEqual(record.Selectors[citation.ClauseID], Selection{Count: 1, Valid: true, Citation: &citation}) {
					t.Fatalf("independent citation %+v, findings %v", record.Selectors, record.Findings)
				}
			})
		}
	})
}

// Replay the same inputs and literal observations through Load and Check.
// Replace the first Decision through Accepted. with input and a new Decision
// heading to keep the amendment independently selectable.
func decisionBoundaries(check func(name, input string, want expectation, observations ...Observation)) {
	const (
		accepted = "## Decision\n\nAccepted.\n"
		transit  = accepted + "### Transit\n"
		prefer   = "We prefer rail over roads.\n"
		single   = "Rejected: a brass plate."
		dash     = "**Blue bus.** Rejected — delays."
		pair     = "Rejected: a **blue bus** (slow) and a **red tram** (costly)."
		step     = "## Decision addendum\n\n**Decided: the unit is the fleet.**\n1. Assemble.\n"
		detail   = "**Lenses — mounting.** Fit the rings.\n" + addendumOptions
	)
	vote := func(line int, form string, status decisionrecord.Status, headings ...string) Observation {
		return Observation{Path: packPath, HeadingPath: headings, Span: Span{line, line}, Form: form, Disposition: status}
	}
	a := vote(20, "Accepted.", "accepted", "Decision")
	r := vote(22, "Rejected.", "rejected", "Decision")
	choice := vote(20, "**Decided: the unit is the fleet.**", "accepted", "Decision addendum")
	stale := vote(24, "**Rejected.**", "unknown", "Decision addendum")
	const decision = "## Decision\n\n"
	payload := vote(22, "Accepted.", "accepted", "Decision")
	check("label/bullet", decision+"- We veto the draft.\n- Decision:\n  Accepted.", affirmative, payload)
	check("label/numbered", decision+"1. We veto the draft.\n2. Decision:\n   Accepted.", affirmative, payload)
	check("label/bold", decision+"- We veto the draft.\n- **Decision:**\n  Accepted.", affirmative, payload)
	check("label/prose", decision+"We veto the draft.\n- Decision:\n  Accepted.", affirmative, payload)
	check("label/same item", decision+"- We veto the draft.\n  Decision:\n  Accepted.", expectation{"same item", "UA", "unknown", "unknown", false}, vote(20, "We veto the draft.", "unknown", "Decision"), payload)
	check("label/prior rejection", decision+"- Rejected.\n- Decision:\n  Accepted.", expectation{"prior rejection", "RA", "unknown", "unknown", true}, vote(20, "Rejected.", "rejected", "Decision"), payload)
	first := vote(21, "Accepted.", "accepted", "Decision")
	check("label/unpaired", decision+"- **Decision:\n  Accepted.", noEvidence)
	check("label/paired", decision+"- **Decision:**\n  Accepted.", affirmative, first)
	check("label/outside", decision+"- **Decision**:\n  Accepted.", affirmative, first)
	check("label/unpaired period", decision+"- **Decision.\n  Accepted.", noEvidence)
	check("label/unpaired heading", decision+"### **Outcome:\n- Accepted.", noEvidence)
	check("label/paired heading", decision+"### **Outcome:**\n- Accepted.", affirmative, vote(21, "Accepted.", "accepted", "Decision", "**Outcome:**"))
	check("label/unpaired inline", decision+"- **Decision: Accepted.", noEvidence)
	check("label/paired inline", decision+"- **Decision:** Accepted.", affirmative, vote(20, "**Decision:** Accepted.", "accepted", "Decision"))
	check("label/later rejection", decision+"- Decision:\n  Accepted.\n- Rejected.", disagreement, first, r)
	check("label/consumed", decision+"- Decision:\n  Accepted.\n  Approved.", affirmative, first)

	// A delimiter in prose cannot borrow a closer from a later item.
	for _, tc := range []struct {
		name, text string
		line       int
	}{
		{"apostrophe", accepted + "Ship in the '90s style.\n- Rejected.\n- Don't wait.", 22},
		{"inline", "## Decision\n\nAccepted. Ship in the '90s style:\n- Rejected.\n- Don't wait.", 21},
		{"tick", accepted + "Run `make\n- Rejected.\n- Close` it.", 22},
		{"plus", accepted + "Ship in the '90s style.\n+ Rejected.\n+ Don't wait.", 22},
		{"star", accepted + "Text \"open\n* Rejected.\n* Close\" here.", 22},
		{"number", accepted + "Ship in the '90s style.\n1. Rejected.\n2. Don't wait.", 22},
		{"indented", accepted + "Ship in the '90s style.\n   - Rejected.\n   - Don't wait.", 22},
		{"mixed", accepted + "Text “open\n1) Rejected.\n\t+ Close” here.", 22},
		{"curly single", accepted + "Text ‘open\n\t* Rejected.\n  23) Close’ here.", 22},
		{"wide", accepted + "Run ``make `\n  12. Rejected.\n+ Close`` it.", 22},
	} {
		for _, tail := range []string{"", "\n- Next."} {
			check(fmt.Sprintf("B1/%s/next=%t", tc.name, tail != ""), tc.text+tail, disagreement, a, vote(tc.line, "Rejected.", "rejected", "Decision"))
		}
	}

	// These apparent markers continue an item. Either a real sibling or
	// a non-item close at the owner's depth independently breaks the pair.
	for _, tc := range []struct{ name, body string }{
		{"curly", "- Example: “A.\n  Final vote:\n  - Rejected.\n  B.”"},
		{"straight", "- Example: \"A.\n  Final vote:\n  - Rejected.\n  B.\""},
		{"tick", "- Example: `A.\n  - Rejected.\n  B.`"},
		{"wide", "- Example: ``A.\n  - Rejected.\n  B.``"},
		{"single", " + Example: 'A.\n  Vote: Outcome:\n  * Rejected.\n  B.'"},
		{"tab child", "\t1) Example: “A.\n     2. Rejected.\n     B.”"},
		{"space child", "    1) Example: “A.\n     2. Rejected.\n     B.”"},
		{"mixed child", " \t1) Example: “A.\n\t 2. Rejected.\n     B.”"},
		{"stray tick", "* Example: ``A. `\n\t+ Rejected.\n\tB.``"},
		{"code before quote", "- Example: “A. `”`\n  - Rejected.\n  B.”"},
		{"residue", "- Example: “A.\n  - Rejected.\n  B.” Done."},
		{"curly single pair", "- Example: ‘A.\n  - Rejected.\n  B.’"},
		{"two spans", "- Example: “A.\n  - Rejected.\n  B.” “C.\n  - Rejected.\n  D.”"},
		{"quote then tick", "- Example: “A.\n  - Rejected.\n  B.” `C.\n  - Rejected.\n  D.`"},
		{"quote then wide", "- Example: “A.\n  - Rejected.\n  B.” ``C.\n  - Rejected.\n  D.``"},
		{"tick then quote", "- Example: `A.\n  - Rejected.\n  B.` “C.\n  - Rejected.\n  D.”"},
		{"tick then single", "- Example: `A. '\n  - Rejected.\n  B.`'C.\n  - Rejected.\n  D.'"},
		{"two code spans", "- Example: `A.\n  - Rejected.\n  B.` `C.\n  - Rejected.\n  D.`"},
		{"mixed chain", "- Example: “A.\n  - Rejected.\n  B.” `C.\n  - Rejected.\n  D.` `E.\n  - Rejected.\n  F.` “G. `”`\n  - Rejected.\n  H.”"},
		{"two markers", "- Example: “A.\n  - Rejected.\n    + Rejected.\n  B.”"},
		{"deeper close", "  - Example: “A.\n    - Rejected.\n   B.”"},
	} {
		check("B2/"+tc.name, accepted+tc.body, opaque, a)
		line := 22 + strings.Count(tc.body, "\n")
		check("B2/"+tc.name+" then vote", accepted+tc.body+"\n- Rejected.", disagreement, a, vote(line, "Rejected.", "rejected", "Decision"))
	}
	for _, tc := range []struct{ name, body string }{
		{"apostrophe inside word", "- Example: Don't.\n  - Rejected.\n  B.'"},
		{"closing quotes", "- Example: ”A.\n  - Rejected.\n  B.”"},
		{"refused closer", "- Example: “A. `x`\n  - Rejected. ”\n  B.”"},
		{"used closer", "- Example: `x` \"A.\"\n  - Rejected.\n  B.\""},
		{"overlap", "Example: “A 'B.”\n- Rejected.\nC.'"},
		{"owner close", "  - Example: “A.\n    - Rejected.\n  B.”"},
		{"outdent close", "  - Example: “A.\n    - Rejected.\n B.”"},
		{"code close", "- Example: `A.\n  - Rejected.\nB.`"},
		{"peer", "- Example: “A.\n- Rejected.\n  B.”"},
		{"shallower", "  - Example: “A.\n - Rejected.\n   B.”"},
		{"tab peer", "\t1) Example: “A.\n    2. Rejected.\n     B.”"},
		{"mixed peer", " \t1) Example: “A.\n    2. Rejected.\n     B.”"},
		{"space peer", "    1) Example: “A.\n\t2. Rejected.\n     B.”"},
		{"closing item", "- Example: “A.\n  - Rejected.\n  + B.”"},
		{"unequal", "- Example: ``A.\n  - Rejected.\n  B.`"},
		{"unmatched", "- Example: “A.\n  - Rejected.\n  B."},
		{"later pair", "- Example: “A.\n- Rejected.\n- Example: “B.\n  - Rejected.\n  C.”"},
	} {
		check("B2/"+tc.name, accepted+tc.body, disagreement, a, r)
	}
	check("B2/empty peer", accepted+"- Example: “A.\n-  \n  - Rejected.\n  B.”", disagreement, a, vote(23, "Rejected.", "rejected", "Decision"))
	const afterQuote = accepted + "- Example: “A.\n  - Rejected.\n  B.” "
	for _, tc := range []struct{ name, body string }{
		{"unequal", "``C.\n  - Rejected.\n  D.`"},
		{"peer", "`C.\n- Rejected.\n  D.`"},
		{"owner close", "`C.\n  - Rejected.\nD.`"},
	} {
		check("B2/after quote "+tc.name, afterQuote+tc.body, disagreement, a, vote(24, "Rejected.", "rejected", "Decision"))
	}
	check("B2/empty item", accepted+"  12)\t\nAccepted.", affirmative, a)
	check("B2/empty item vote", accepted+"+ \t\nRejected.", disagreement, a, r)
	check("B2/continuation owner", accepted+"- Example:\n  “A.\n  - Rejected.\nB.”", disagreement, a, vote(23, "Rejected.", "rejected", "Decision"))
	check("B1/first item closer", accepted+"Text “open\n- Rejected. Close” here.", disagreement, a, r)
	// The backtick on the apparent item cannot close the prose code span.
	// Re-pairing within the emitted unit would swallow the opening quote.
	check("B2/preserve mask", accepted+"Text `open “A.\n- close`. Rejected.\nB.”", opaque, a)
	check("B2/code across prose", accepted+"Text `open “A.\nclose`. Rejected.\nB.”", disagreement, a, r)
	check("B2/wrapped prose", accepted+"Example: “A.\n- Rejected.\nB.”", opaque, a)
	check("B2/CRLF", accepted+"- Example: “É.\r\n  - Rejected.\r\n  終.”\r\n- Rejected.", disagreement, a, vote(24, "Rejected.", "rejected", "Decision"))

	// The dash detail may close a numbered step only without a new bullet.
	check("B3/non-dash", step+"**Notes.** Another topic.\n"+addendumOptions, localHold, choice, vote(23, "**Rejected.**", "unknown", "Decision addendum"))
	check("numbered detail", step+detail, isolated, choice)
	for _, more := range []string{"", "   Verify.\n"} {
		for _, bullet := range []string{"- ", "* ", "+ ", "   - ", "  * ", "\t+ "} {
			line := 23 + strings.Count(more, "\n")
			check(fmt.Sprintf("B3/%q/verify=%t", bullet, more != ""), step+more+bullet+detail, localHold, choice, vote(line, "**Rejected.**", "unknown", "Decision addendum"))
		}
	}
	parenStep := strings.Replace(step, "1.", "1)", 1)
	check("B3/paren step", parenStep+"   Verify.\n  - "+detail, localHold, choice, stale)
	check("B3/paren detail", parenStep+"   Verify.\n"+detail, isolated, choice)

	const block = fleetChoice + addendumOptions
	fleet := vote(19, "**Decided: the unit is the fleet.**", "accepted", "Decision addendum")
	held := vote(20, "**Rejected.**", "unknown", "Decision addendum")
	for _, tc := range []struct{ from, to string }{
		{"Dim.", "Dim if approved."},
		{"Costly.", "Costly pending review."},
		{"Dim.", "Dim?"},
		{"Costly.", "Costly?"},
		{"Amber lens", "Amber lens if approved"},
		{"Violet filter", "Violet filter pending review"},
		{"Amber lens", "Amber lens? Maybe"},
		{"Violet filter", "Violet filter? Maybe"},
	} {
		check("addendum/"+tc.to, strings.Replace(block, tc.from, tc.to, 1), localHold, fleet, held)
	}
	check("addendum/unordered label", fleetChoice+"- Decision:\n\n"+addendumOptions, localHold, fleet, vote(22, "**Rejected.**", "unknown", "Decision addendum"))
	check("addendum/numbered label", fleetChoice+"1. Decision:\n\n"+addendumOptions, isolated, fleet)
	check("addendum/apostrophes", strings.Replace(block, "Dim.", "Fits the '90s rig if approved; don't.", 1), isolated, fleet)
	check("addendum/visible qualification", strings.Replace(block, "Dim.", "Fits the 90s rig if approved; don't.", 1), localHold, fleet, held)
	check("addendum/quote after code", strings.Replace(block, "Dim.", "Fits `rig`'if approved'.", 1), isolated, fleet)
	check("addendum/query", strings.Replace(block, "Dim.", "See (https://example.org/?lens=1).", 1), localHold, fleet, held)
	check("addendum/quoted query", strings.Replace(block, "Dim.", "See (`https://example.org/?lens=1`).", 1), isolated, fleet)
	check("addendum/plain", block, isolated, fleet)
	check("addendum/quoted", strings.Replace(block, "Dim.", "Dim “if approved”.", 1), isolated, fleet)
	check("addendum/code", strings.Replace(block, "Costly.", "Costly `if approved`.", 1), isolated, fleet)
	check("addendum/quoted name", strings.Replace(block, "Amber lens", "Amber lens “if approved?”", 1), isolated, fleet)
	check("addendum/code name", strings.Replace(block, "Violet filter", "Violet filter `if approved?`", 1), isolated, fleet)

	const decade = decision + "Accepted. Ship in the '90s style.\n- Rejected.\n"
	check("apostrophe prose closer", decade+"We don't wait.", opaque, a)
	check("apostrophe item closer", decade+"- We don't wait.", disagreement, a, vote(21, "Rejected.", "rejected", "Decision"))
	check("apostrophes", accepted+"- Ship in the '90s style.\n- Rejected.\n- Don't wait.", disagreement, a, r)
	check("ticks", accepted+"- Text `open\n- Rejected.\n- Close` here.", disagreement, a, r)
	check("quoted siblings", accepted+"1. Text “open\n2. Rejected.\n3. Close” here.", disagreement, a, r)
	check("quoted prose", accepted+"Text “open\n- Rejected.\nClose” here.", opaque, a)
	check("prose before list", accepted+"Text “open\n- Rejected.\nClose” here.\n- First item.", opaque, a)
	check("within siblings", accepted+"- Text “open\n  **Rejected.**\n  Close” here.\n- Rejected.", disagreement, a, vote(24, "Rejected.", "rejected", "Decision"))
	check("item quote", accepted+"- Text “open\n  Final vote:\n  **Rejected.**\n  Close” here.", opaque, a)
	check("item code", accepted+"- Text ``open `\n  **Rejected.**\n  Vote: Rejected.\n  Close`` here.", opaque, a)
	check("empty pending", accepted+"### Final vote (panel):\n\nUnclear.", affirmative, a)
	check("bare emphasis", accepted+"**\n- Rejected.", disagreement, a, r)
	check("depth reset", accepted+"Aside (\nFinal vote:\nRejected.\nOrdinary.", disagreement, a, vote(23, "Rejected.", "rejected", "Decision"))
	for _, form := range []string{single, "- " + dash, pair} {
		u := vote(23, strings.TrimPrefix(form, "- "), "unknown", "Decision", "Transit")
		check("question/"+form, transit+"Do we prefer rail over roads?\n"+form, localHold, a, u)
		check("qualified/"+form, transit+"We prefer rail over roads if funded.\n"+form, localHold, a, u)
		check("affirmative/"+form, transit+prefer+form, isolated, a)
	}
	check("styled qualification", transit+"**Pending review.** "+prefer+single, localHold, a, vote(23, single, "unknown", "Decision", "Transit"))
	check("consumed", transit+prefer+"- "+dash+"\n- "+single, localHold, a, vote(24, single, "unknown", "Decision", "Transit"))
	check("no renewal", transit+prefer+"- **Blue bus.** Rejected — we prefer speed over cost.\n- "+single, localHold, a, vote(24, single, "unknown", "Decision", "Transit"))
	const explanation = "The reason is that we prefer rail over roads."
	const bus = transit + prefer + "- " + dash
	check("preference/explanation", bus+" "+explanation+"\n- "+single, localHold, a, vote(24, single, "unknown", "Decision", "Transit"))
	check("preference/continuation", bus+"\n  "+explanation+"\n- "+single, localHold, a, vote(25, single, "unknown", "Decision", "Transit"))
	check("preference/wrapped", bus+"\n  The reason is that we prefer\n  rail over roads.\n- "+single, localHold, a, vote(26, single, "unknown", "Decision", "Transit"))
	check("preference/fresh paragraph", bus+" "+explanation+"\n\n"+prefer+"- "+single, isolated, a)
	check("preference/fresh item", bus+" "+explanation+"\n- "+prefer+"- "+single, isolated, a)
	check("preference/new prose", transit+prefer+single+"\n"+prefer+single, isolated, a)
	check("continued step", step+"   Verify.\n"+detail, isolated, choice)
	check("listed affirmation", step+"   Accepted.\n"+detail, isolated, choice)
	check("unnumbered", strings.Replace(step, "1. Assemble.", "- **Mechanism.** Assemble.", 1)+"   Verify.\n"+detail, localHold, choice, stale)
	check("styled interruption", step+"   **Discussion.** Another topic.\n"+detail, localHold, choice, stale)
	check("after blank", step+"\n   Verify.\n"+detail, localHold, choice, vote(25, "**Rejected.**", "unknown", "Decision addendum"))
	check("interrupted step", step+"Another topic.\n"+detail, localHold, choice, stale)
	check("new item", step+"   - Another topic.\n"+detail, localHold, choice, stale)
}

func TestOpposedLabelsWithoutBody(t *testing.T) {
	for _, tc := range []struct{ name, field, detail, from, to string }{
		{"h1", "h1", "expected record H1 after front matter", "# ADR-003: Pack", "# ADR-003: Other"},
		{"separator", "separator", "expected blank line after H1", "Pack\n\n## Context", "Pack\n## Context"},
		{"empty", "separator", "empty record body", "", " \n"},
	} {
		for _, opposed := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/opposed=%t", tc.name, opposed), func(t *testing.T) {
				files := readExample(t)
				if opposed {
					replaceFile(t, files, packPath, "status: accepted", "status: rejected")
				}
				from := tc.from
				if from == "" {
					_, from, _ = strings.Cut(string(files[packPath]), "Pack\n\n")
				}
				replaceFile(t, files, packPath, from, tc.to)
				archive := bothOrders(t, files)
				r := recordAt(t, archive, "ADR-003")
				checkEvidence(t, r, expectation{"body unavailable", "", "unknown", "unknown", opposed})
				invalid := ReasonSet{{"invalid_source", "ADR-003"}: {}}
				boundary := Finding{RecordID: "ADR-003", Field: tc.field, Detail: tc.detail, Markers: Markers{Incomplete: invalid}}
				if r.Valid || r.Source.State != Malformed || r.Source.Detail != tc.detail || !slices.ContainsFunc(r.Findings, func(f Finding) bool { return reflect.DeepEqual(f, boundary) }) {
					t.Fatalf("adrclause/README.md Results and limits: lost boundary %+v in %v", boundary, r.Findings)
				}
				if hasFinding(r, "status", "identity_mismatch") != opposed || hasFinding(r, "status", "invalid_source") != opposed {
					t.Fatalf("wrong label findings %v", r.Findings)
				}
				c := recordAt(t, archive, "ADR-001").Selectors["ADR-001.store"].Citation
				if c == nil || c.Revision != exampleCommit || c.Span != (Span{24, 25}) || c.Path != "policy/log/001-store.md" {
					t.Fatalf("independent store citation %+v", c)
				}
			})
		}
	}
}

type decisionCopyCase struct {
	name, front, index, successors, other, text string
	want                                        expectation
	wantCopy                                    string
}

func decisionCopies() []decisionCopyCase {
	const one = `["ADR-004"]`
	const both = `["ADR-001","ADR-004"]`
	const s = "Superseded by ADR-004."
	superseded := expectation{"explicit S", "S", "superseded", "superseded", false}
	return []decisionCopyCase{
		{"current", "accepted", "accepted", one, one, "Accepted.", affirmative, ""},
		{"partial", "accepted", "accepted", one, "[]", "Accepted.", affirmative, "copy_mismatch"},
		{"later", "superseded", "superseded", one, one, "Accepted.", expectation{"later", "A", "accepted", "superseded", false}, ""},
		{"ordered successors", "superseded", "superseded", both, both, "Accepted.", expectation{"later", "A", "accepted", "superseded", false}, ""},
		{"reversed successors", "superseded", "superseded", both, `["ADR-004","ADR-001"]`, "Accepted.", expectation{"order matters", "A", "accepted", "unknown", true}, "order drift"},
		{"empty successors", "superseded", "superseded", "[]", "[]", "Accepted.", expectation{"missing successor", "A", "accepted", "unknown", true}, ""},
		{"unknown index", "accepted", "unknown", "[]", "[]", "Accepted.", expectation{"unknown index", "A", "accepted", "unknown", false}, ""},
		{"both unknown", "unknown", "unknown", "[]", "[]", "Accepted.", expectation{"unknown labels", "A", "accepted", "unknown", false}, ""},
		{"front alone opposes", "superseded", "unknown", one, one, "Accepted.", expectation{"front opposition", "A", "accepted", "unknown", true}, ""},
		{"index alone opposes", "unknown", "superseded", one, one, "Accepted.", expectation{"index opposition", "A", "accepted", "unknown", true}, ""},
		{"later explicit", "superseded", "superseded", one, one, "Accepted. " + s, expectation{"later", "AS", "superseded", "superseded", false}, ""},
		{"target", "superseded", "superseded", one, one, "This ADR was superseded by ADR-004 (later): revised.", superseded, ""},
		{"unnamed", "superseded", "superseded", "[]", "[]", "ADR-003 is superseded.", superseded, ""},
		{"self", "superseded", "superseded", "[]", "[]", "Superseded by ADR-003.", alert, ""},
		{"wrong target", "superseded", "superseded", one, one, "Superseded by ADR-001.", expectation{"target", "S", "superseded", "unknown", true}, ""},
		{"wrong index", "superseded", "superseded", both, one, "Superseded by ADR-001.", expectation{"target", "S", "superseded", "unknown", true}, "copy_mismatch"},
		{"wrong front", "superseded", "superseded", one, both, "Superseded by ADR-001.", expectation{"target", "S", "superseded", "unknown", true}, "copy_mismatch"},
		{"two targets", "superseded", "superseded", both, both, s + " Superseded by ADR-001.", expectation{"two targets", "SS", "superseded", "superseded", false}, ""},
		{"return", "superseded", "superseded", one, one, s + " Accepted.", expectation{"return", "SA", "unknown", "unknown", true}, ""},
		{"opposed", "rejected", "accepted", "[]", "[]", "Accepted.", expectation{"opposition", "A", "accepted", "unknown", true}, ""},
		{"opposed no vote", "accepted", "proposed", "[]", "[]", "No result.", expectation{"opposition", "", "unknown", "unknown", true}, ""},
		{"indeterminate", "unknown", "accepted", "[]", "[]", "Accepted.", expectation{"unknown label", "A", "accepted", "unknown", false}, ""},
		{"unsupported", "rejected", "rejected", "[]", "[]", "Accepted. Vetoed.", expectation{"opposition", "AU", "unknown", "unknown", true}, ""},
	}
}

func (tc decisionCopyCase) files(t *testing.T) map[string][]byte {
	t.Helper()
	files := readExample(t)
	setPackStatus(t, files, tc.index)
	replaceFile(t, files, packPath, "status: "+tc.index, "status: "+tc.front)
	replaceFile(t, files, packPath, "Accepted.", tc.text)
	replaceFile(t, files, packPath, "superseded_by: []", "superseded_by: "+tc.successors)
	replaceFile(t, files, exampleIndex, `"supersedes": ["ADR-002"], "superseded_by": []`, `"supersedes": ["ADR-002"], "superseded_by": `+tc.other)
	return files
}

func TestDecisionCopies(t *testing.T) {
	for _, tc := range decisionCopies() {
		for _, order := range []string{"forward", "reverse"} {
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				files := tc.files(t)
				if order == "reverse" {
					reverseIndex(t, files)
				}
				r := recordAt(t, loadFiles(t, files), "ADR-003")
				checkEvidence(t, r, tc.want)
				drift := slices.ContainsFunc(r.Findings, func(f Finding) bool {
					return f.RecordID == "ADR-003" && f.Field == "superseded_by" && strings.HasPrefix(f.Detail, "order drift: front vs index") && len(f.Conflict) == 0 && len(f.Incomplete) == 0
				})
				if drift != (tc.wantCopy == "order drift") || hasFinding(r, "superseded_by", "copy_mismatch") != (tc.wantCopy == "copy_mismatch") ||
					hasFinding(r, "status", "identity_mismatch") != (tc.front != tc.index) {
					t.Fatalf("independent causes %v", r.Findings)
				}
				citation := packCitation(24)
				if !reflect.DeepEqual(r.Selectors[citation.ClauseID], Selection{Count: 1, Valid: true, Citation: &citation}) ||
					!bytes.Equal(r.Source.Raw, files[packPath]) || !bytes.Equal(r.Sidecar.Raw, files[packSidecar]) {
					t.Fatalf("changed bytes or pack citation %+v", r.Selectors)
				}
			})
		}
	}
}

func TestReverseLeads(t *testing.T) {
	for _, field := range []string{"amended_by", "superseded_by"} {
		for _, origin := range []string{"index", "front", "both"} {
			t.Run(field+"/"+origin, func(t *testing.T) {
				files := readExample(t)
				if origin != "index" {
					if field == "amended_by" {
						replaceFile(t, files, packPath, "---\n", "---\namended_by: [\"ADR-004\"]\n")
					} else {
						replaceFile(t, files, packPath, "superseded_by: []", `superseded_by: ["ADR-004"]`)
					}
				}
				if origin != "front" {
					key := `"supersedes": ["ADR-002"], "superseded_by": `
					after := key + `["ADR-004"]`
					if field == "amended_by" {
						after = key + `[], "amended_by": ["ADR-004"]`
					}
					replaceFile(t, files, exampleIndex, key+"[]", after)
				}
				r := recordAt(t, bothOrders(t, files), "ADR-003")
				for _, copyName := range []string{"front", "index"} {
					v := r.Front
					if copyName == "index" {
						v = r.Index
					}
					leads := v.AmendedBy
					if field == "superseded_by" {
						leads = v.SupersededBy
					}
					if slices.Equal(leads, []string{"ADR-004"}) != (origin == "both" || origin == copyName) || hasFinding(r, copyName+"."+field, "copy_mismatch") {
						t.Fatalf("reverse-only %s lead %v %v", copyName, leads, r.Findings)
					}
				}
				if hasFinding(r, field, "copy_mismatch") != (origin != "both") || r.RegionSHA256 != packHash || r.Status != "accepted" || !r.Selectors["ADR-003.pack"].Valid {
					t.Fatalf("reverse leads changed evidence %s %v", r.Status, r.Findings)
				}
			})
		}
	}
}

func TestMetadataDamage(t *testing.T) {
	t.Run("extra array leads", func(t *testing.T) {
		files := readExample(t)
		line := strings.Replace(packLine, `["ADR-001"]`, `["ADR-001"] ["ADR-004"]`, 1)
		replaceFile(t, files, packPath, packLine, line)
		r := recordAt(t, bothOrders(t, files), "ADR-003")
		if r.Valid || r.Metadata != InvalidMetadata || len(r.Entries) != 1 || r.Entries[0].Raw != line || !hasFinding(r, "body", "metadata_malformed") {
			t.Fatalf("expected one malformed entry %v %v", r.Entries, r.Findings)
		}
		field := r.Entries[0].Fields["amends"]
		if !slices.Equal(field.Values, []string{"ADR-001", "ADR-004"}) || field.Unknown || !field.Uncertain || !hasFinding(r, "body.amends", "metadata_uncertain") || !hasFinding(r, "front.amends", "copy_mismatch") || !hasFinding(r, "index.amends", "copy_mismatch") {
			t.Fatalf("lost leads across two arrays %+v %v", field, r.Findings)
		}
	})
	const broken = `- **Record metadata.** amends: ["ADR-004",3]; supersedes: ["ADR-002"]; applies_to: []`
	for _, position := range []int{0, 1, 2} {
		t.Run(fmt.Sprint(position), func(t *testing.T) {
			files := readExample(t)
			lines := []string{packLine, packLine, packLine}
			lines[position] = broken
			replaceFile(t, files, packPath, packLine, strings.Join(lines, "\n"))
			r := recordAt(t, bothOrders(t, files), "ADR-003")
			if r.Metadata != Multiple || len(r.Entries) != 3 || !hasFinding(r, "body.amends", "metadata_conflict") || r.Status != "accepted" || !r.Selectors["ADR-003.pack"].Valid {
				t.Fatalf("lost dispute %+v %v", r.Entries, r.Findings)
			}
			for i, e := range r.Entries {
				field := e.Fields["amends"]
				want := "ADR-001"
				if i == position {
					want = "ADR-004"
				}
				if e.Span != (Span{30 + i, 30 + i}) || e.Raw != lines[i] || (e.Class == InvalidMetadata) != (i == position) || !slices.Equal(field.Values, []string{want}) || !field.Conflict || !field.Uncertain || field.Unknown != (i == position) || e.Fields["supersedes"].Uncertain {
					t.Fatalf("entry %d: %+v", i, e)
				}
			}
			for _, key := range []string{"front.amends", "index.amends"} {
				if !hasFinding(r, key, "copy_mismatch") {
					t.Errorf("missing %s: %v", key, r.Findings)
				}
			}
		})
	}
}

// These vocabularies are the closed warning table. Each member has its
// own observable through Load and can never supply a contrary disposition.
func TestDecisionWarnings(t *testing.T) {
	decisionWarnings(func(name, text string, want expectation) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, "Accepted.", text)
			r := recordAt(t, bothOrders(t, files), "ADR-003")
			checkEvidence(t, r, want)
			if !r.Valid || r.Selectors["ADR-003.pack"].Citation == nil || len(r.Findings) > 1 {
				t.Fatalf("lost independent citation %v", r.Findings)
			}
		})
	})
}

func decisionWarnings(check func(name, text string, want expectation)) {
	for _, word := range strings.Split("reject,rejects,rejected,rejecting,rejection,veto,vetoes,vetoed,vetoing,withdraw,withdraws,withdrew,withdrawn,withdrawing,withdrawal,rescind,rescinds,rescinded,revoke,revokes,revoked,revocation,reverse,reverses,reversed,reversal,retract,retracts,retracted,overturn,overturns,overturned,overruled,voided,annulled,abandoned,defeated,declined,superseded,replaced,voted down,voted against,no longer valid,no longer accepted,no longer approved,no longer in force,no longer ratified,not accepted,not adopted,not approved,not ratified,never accepted,never adopted,never approved,never ratified", ",") {
		check("reversal/"+word, "We report this proposal "+word+".", alert)
	}
	for _, word := range strings.Split("vote,voting,voted,verdict,ballot,outcome,ratification,acceptance,approval,ADR-003", ",") {
		check("marker/"+word, "A "+word+" was abandoned.", alert)
	}
	for _, det := range []string{"this", "the", "our", "that"} {
		for _, noun := range []string{"ADR", "record", "decision", "choice", "proposal"} {
			check("reference/"+det+" "+noun, "On review, "+det+" "+noun+" was declined.", alert)
		}
	}
	for _, q := range strings.Split("if,unless,whether,provided,assuming,subject to,contingent on,pending,conditionally,hypothetically,provisionally,reportedly,possibly,only when,but,except,not yet accepted,not yet approved", ",") {
		check("qualifier/"+q, "Accepted by the council\n"+q+" revised.", alert)
	}
	for _, key := range []string{"Rejected", "Vetoed", "Withdrawn", "Rescinded", "Revoked", "Reversed", "Superseded", "Overturned", "Retracted"} {
		check("leading/"+key, key+" following discussion.", alert)
	}
	for _, key := range []string{"Outcome", "Vote", "Review", "Verdict", "Result", "Update"} {
		for _, prefix := range []string{"", "Final "} {
			check("slot/"+prefix+key, "### "+prefix+key+"\n###### Details\nNo quorum.", unsupported)
		}
	}
	for _, tc := range []verdictCase{
		{"reversal in design", "Accepted: we now reject this record.", localHold},
		{"reversal in attribution", "Approved by the team that withdrew the draft.", localHold},
		{"adoption without grant", "- Adopt option C.", noEvidence},
		{"interrupted preference", "Accepted.\n### Access\nWe prefer red over blue.\nAnother topic.\nRejected: a **red lens** (warm) and a **blue lens** (dim).", localHold},
		{"reversal in option", "Accepted.\n### Storage\nRejected: a black lens (reject this ADR) and a red lens (dim).", localHold},
		{"new result", "Accepted by the team Result: Withdrawn.", alert},
		{"reversal in wrap", "Accepted by the group\nthat withdrew support.", localHold},
		{"dated label", "Accepted (2026-12-17), next year.", alert},
		{"unsupported context", "Decision: instead of a vote.", unsupported},
		{"nonword", "Rejected-file and replaced.text", noEvidence},
		{"unresolved before", "The panel declined. Accepted.", expectation{"paragraph", "UA", "unknown", "unknown", false}},
		{"before quote", "The panel declined.\n> Quoted.\nAccepted.", affirmative},
		{"before placeholder", "The panel declined.\n_Wait._\nAccepted.", affirmative},
		{"before fence", "The panel declined.\n~~~\nExample.\n~~~\nAccepted.", affirmative},
		{"before blank", "The panel declined.\n\nAccepted.", affirmative},
		{"masked before", "Example: We reject this ADR. Accepted.", affirmative},
		{"qualified recorded", "Recorded 2026-01-01 if ready.", alert},
		{"attributed comma", "Approved 2026-01-01, next month.", alert},
		{"wrap code", "### Vote\n`An example.\nRejected.`", noEvidence},
		{"wrap quote", "### Vote\n“Example.\nRejected.”", noEvidence},
		{"decimal", "Accepted by the panel (v1.2; reviewed.\nUpdated).", affirmative},
		{"unbalanced", "**Accepted.", noEvidence},
		{"wrapped greeting", "### Outcome\n**Update:** A new\nballot.", unsupported},
		{"superseded uncued", "Superseded, locally.", alert}, {"passive nonverb", "This ADR remains superseded.", alert},
		{"superseded punctuation", "Superseded, pending archival.", alert},
		{"attached issue", "Rejected on 2026-02-29.", alert},
		{"contrary date", "Rejected 2026-02-28.", expectation{"explicit", "R", "rejected", "unknown", true}},
		{"negative reference", "ADR-004 is superseded.", noEvidence},
		{"without verb", "This ADR superseded ADR-004.", alert},
		{"oversized id", "Superseded by ADR-004.long.", alert},
		{"bare marker prefix", "Proposed scope changes.", noEvidence},
		{"neutral word", "This ADR supersededness is unclear.", noEvidence},
		{"adjacent apostrophe", "This ADR's rejection is historic.", noEvidence},
		{"marks", "ADR-003\u0301 was rejected.", noEvidence},
		{"slashes", "ADR-003/file was rejected.", noEvidence},
		{"underscore", "ADR-003_note was rejected.", noEvidence},
		{"dot", "ADR-003.tag was rejected.", noEvidence},
		{"bare label", "### Outcome\nFinal decision", noEvidence},
		{"statement after example", "Sample. Rejected. Accepted.", affirmative},
		{"same line label", "Accepted. Outcome: Rejected.", disagreement},
		{"code and residue", "### Vote\nMotion `Rejected.`.", unsupported},
		{"listed labelled", "- **Decision:** Accepted.", affirmative},
		{"colon rejection", "Rejected: too expensive.", expectation{"opposed", "R", "rejected", "unknown", true}},
		{"qualified R", "Rejected because it fails if unsupported.", alert},
		{"qualifier across parentheses", "Accepted by a panel (only when adopted).", alert},
		{"same paragraph before", "We veto the draft.\nAccepted.", expectation{"paragraph", "UA", "unknown", "unknown", false}},
		{"new item", "Accepted.\n- We veto the draft.", affirmative},
		{"separate items", "- We veto the draft.\n- Decision: Accepted.", affirmative},
		{"record by prefix", "This ADR supersedes ADR-004. Accepted.", affirmative},
	} {
		check(tc.name, tc.text, tc.want)
	}
}

func TestStatementBounds(t *testing.T) {
	// Each iteration consumes a disjoint part of the input. Even a long
	// label chain produces a single statement with the original source span.
	const n = 4096
	input := strings.Repeat("Outcome: ", n) + "Accepted.\n" + strings.Repeat("ApprovedX. ", n) + "Rejected."
	got := statements(input, masked(input), 17)
	if len(got) != n+2 || !got[0].labelled || got[0].text != "accepted" || got[0].span != (Span{17, 17}) || got[n+1].text != "rejected" || got[n+1].span != (Span{18, 18}) {
		t.Fatalf("lost partition of %d bytes into %d statements", len(input), len(got))
	}
	total := 0
	for _, s := range got {
		total += len(s.raw)
	}
	if total+len(got)-1 != len(input) {
		t.Fatalf("partition consumed %d of %d", total+len(got)-1, len(input))
	}
}

func TestIndependentFindings(t *testing.T) {
	for _, mode := range []string{"absent", "broken quote"} {
		t.Run(mode, func(t *testing.T) {
			files := readExample(t)
			replaceFile(t, files, packPath, "Accepted.", "Accepted. Vetoed. Rejected.")
			code, id := "declaration_absent", packSidecar
			if mode == "absent" {
				delete(files, packSidecar)
			} else {
				code, id = "selector_missing", "ADR-003.pack"
				replaceFile(t, files, packSidecar, "Pack records", "Sort records")
			}
			r := recordAt(t, bothOrders(t, files), "ADR-003")
			checkEvidence(t, r, expectation{"independent", "AUR", "unknown", "unknown", true})
			if r.Valid != (mode == "absent") || len(r.Findings) != 2 || !slices.ContainsFunc(r.Findings, func(f Finding) bool {
				return maps.Equal(f.Incomplete, ReasonSet{{code, id}: {}}) && len(f.Conflict) == 0
			}) {
				t.Fatalf("lost independent %s: %v", code, r.Findings)
			}
		})
	}
}

func TestObservationSpans(t *testing.T) {
	files := readExample(t)
	replaceFile(t, files, packPath, "Accepted.", "**Approved** by\nall. Withdrawn.\n### Review\n#### Outcome: Rejected.")
	r := recordAt(t, bothOrders(t, files), "ADR-003")
	checkEvidence(t, r, expectation{"locations", "AUR", "unknown", "unknown", true})
	want := []Observation{
		{Path: packPath, HeadingPath: []string{"Decision"}, Span: Span{20, 21}, Form: "**Approved** by all.", Disposition: "accepted"},
		{Path: packPath, HeadingPath: []string{"Decision"}, Span: Span{21, 21}, Form: "Withdrawn.", Disposition: "unknown"},
		{Path: packPath, HeadingPath: []string{"Decision", "Review", "Outcome: Rejected."}, Span: Span{23, 23}, Form: "Outcome: Rejected.", Disposition: "rejected"},
	}
	if !reflect.DeepEqual(r.Observations, want) {
		t.Fatalf("source positions %+v want %+v", r.Observations, want)
	}
}
