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

// With prior acceptance, only a suppressed vote ("") leaves it intact.
// Alone, only a definite rejection can confirm the rejected labels.
type coordinatedVote struct{ name, text, vote string }

var coordinatedVotes = []coordinatedVote{
	{"shared perfect", "The board has not rejected option B or vetoed this ADR.", ""},
	{"shared never", "The board never rejected option B or vetoed this ADR.", ""},
	{"shared modal perfect", "The board would have rejected option B and vetoed this ADR.", ""},
	{"negative modal perfect", "The board would not have rejected option B or vetoed this ADR.", ""},
	{"shared perfect adverb", "The board has not rejected option B or formally vetoed this ADR.", ""},
	{"shared infinitive", "The board did not accept option B or formally veto this ADR.", ""},
	{"independent veto", "The board did not reject option B and instead vetoed this ADR.", "rejected"},
	{"after accept", "The board did not accept option B and instead vetoed this ADR.", "rejected"},
	{"after adopt", "The board did not adopt option B and instead rejected this ADR.", "rejected"},
	{"new subject", "The panel did not agree and reviewers rejected ADR-003.", "rejected"},
	{"new subject after option", "The board did not reject option B and reviewers rejected this ADR.", "rejected"},
	{"new subject after perfect", "The board has not rejected option B and reviewers rejected this ADR.", "rejected"},
	{"modified subject vote", "The board never rejected option B and reviewers formally vetoed this ADR.", "rejected"},
	{"conditional subject", "If the panel did not agree and reviewers rejected ADR-003, we will reconsider.", ""},
	{"after agreement", "The board did not agree and instead rejected this ADR.", "rejected"},
	{"after contraction", "The board didn't agree and instead rejected this ADR.", "rejected"},
	{"after modal reason", "The board could not agree and instead rejected this ADR.", "rejected"},
	{"after direct object", "The author did not revise this ADR and instead vetoed this ADR.", "rejected"},
	{"after object", "The author did not revise this ADR, and after review, the board rejected this ADR.", "rejected"},
	{"after modal", "We could not, so after review, the board rejected this ADR.", "rejected"},
	{"after concession", "Ready or not, after review, the board rejected this ADR.", "rejected"},
	{"unfinished aside", "The board did not, after review,", ""},
	{"fresh prefix", "The authors support this ADR, and after extensive internal review, the board rejected this ADR.", "rejected"},
	{"implied subject", "The authors chose this ADR, and after extensive internal review, formally rejected this ADR.", "rejected"},
	{"hedged vote", "The board did not agree and instead reportedly rejected this ADR.", "unknown"},
}

func phraseVotes() []coordinatedVote {
	const long = "after a long and careful review by all members of the technical steering committee"
	cases := []coordinatedVote{
		{"active span twelve", "The board rejected, after a long and careful review by all committee members, this ADR.", "rejected"},
		{"active span thirteen", "The board rejected, after a long and careful review by all the committee members, this ADR.", "unknown"},
		{"active twelve words", "The board rejected, after a long and careful review by all the technical committee members, this ADR.", "unknown"},
		{"active thirteen words", "The board rejected, after a long and careful review by all the technical steering committee members, this ADR.", "unknown"},
		{"pending active", "The board rejected, " + long + ", this ADR.", "unknown"},
		{"pending negative", "The board did not reject, " + long + ", this ADR.", ""},
		{"pending unrelated", "The board rejected, " + long + ", the proposal in this ADR.", ""},
		{"pending fresh subject", "The board rejected, after review, this ADR was approved.", ""},
		{"pending after reference", "The board rejected, after reviewing ADR-004, this ADR.", "rejected"},
		{"pending boundary", "The board rejected, " + long + ". Later, this ADR was accepted.", ""},
		{"passive twelve", "This ADR, after a careful review by all members, was rejected.", "rejected"},
		{"passive thirteen", "This ADR, after a careful review by all committee members, was rejected.", "unknown"},
		{"pending passive", "This ADR, " + long + ", was rejected.", "unknown"},
		{"pending negative passive", "This ADR was not, " + long + ", rejected.", ""},
		{"question eight", "Did the board reject this ADR because of the high projected maintenance cost?", ""},
		{"question nine", "Did the board reject this ADR because of the unusually high projected maintenance cost?", "unknown"},
		{"question beyond reason", "Did the board reject this ADR because of the unusually high projected long-term maintenance cost?", "unknown"},
		{"reason eight", "The board rejected this ADR because of the high projected maintenance cost.", "rejected"},
		{"reason nine", "The board rejected this ADR because of the unusually high projected maintenance cost.", "unknown"},
		{"prepositional object", "The board voted for ADR-004 and ADR-003 was rejected.", "rejected"},
		{"named modifier", "The proposal referencing the record ADR-004 and our decision was rejected.", ""},
		{"modifier list", "The proposal referencing ADR-001, ADR-002 and ADR-003 was rejected.", ""},
		{"modifier serial comma", "The proposal referencing ADR-001, ADR-002, and ADR-003 was rejected.", ""},
		{"modified current head", "This ADR referencing ADR-001, ADR-002 and ADR-004 was rejected.", "rejected"},
		{"remains", "This ADR, after review, remains rejected.", "unknown"},
		{"stands", "This ADR, after review, stands rejected.", "unknown"},
		{"just", "This ADR was, after review, just rejected.", "rejected"},
		{"later", "This ADR was discussed and later rejected.", "rejected"},
		{"new perfect", "The panel did not agree and reviewers have rejected ADR-003.", "rejected"},
		{"aside perfect", "Ready or not, after review, reviewers have rejected ADR-003.", "rejected"},
		{"quantified subject", "The panel did not agree and three of four reviewers rejected ADR-003.", "rejected"},
		{"aside ever", "The board did not, after review, ever reject this ADR.", ""},
		{"passive so far", "This ADR was so far rejected.", "rejected"},
		{"so far", "The board has not so far rejected this ADR.", ""},
		{"ever perfect", "The board has not rejected option B or ever vetoed this ADR.", ""},
		{"short contracted modal", "The board can't agree and instead rejected this ADR.", "rejected"},
		{"short future modal", "The board won’t agree and instead vetoed this ADR.", "rejected"},
		{"shared modal have", "The board would not agree or have vetoed this ADR.", ""},
		{"pending condition", "If necessary the board rejects, after review, this ADR.", ""},
		{"passive before comma", "This ADR was rejected, after review, by the board.", "rejected"},
		{"shared modifier", "The board did not reject option B or outright veto this ADR.", ""},
		{"pending hedge", "The board rejected, reportedly, this ADR.", "unknown"},
		{"finite has vetoed", "The board did not reject option B and has vetoed this ADR.", "rejected"},
		{"finite has rejected", "The board did not agree and has rejected this ADR.", "rejected"},
		{"finite has instead", "The board did not accept option B and has instead vetoed this ADR.", "rejected"},
		{"finite rejects", "The board did not agree and instead rejects this ADR.", "rejected"},
		{"finite now", "The board did not accept option B and now rejected this ADR.", "rejected"},
	}
	for _, det := range []string{"this", "the", "our"} {
		for _, noun := range []string{"ADR", "record", "decision"} {
			for _, suffix := range []string{"", " ADR-003"} {
				target := det + " " + noun + suffix
				cases = append(cases,
					coordinatedVote{"modifier last " + target, "The proposal referencing ADR-004 and " + target + " was rejected.", ""},
					coordinatedVote{"modifier first " + target, "The proposal referencing " + target + " and ADR-004 was rejected.", ""},
					coordinatedVote{"separate " + target, "The board voted for ADR-004 and " + target + " was rejected.", "rejected"})
			}
		}
	}
	for _, action := range []string{"reject", "accept"} {
		for _, adverb := range []string{"even", "ever"} {
			text := "The board did not " + action + " option B or " + adverb + " veto this ADR."
			cases = append(cases, coordinatedVote{action + " " + adverb, text, ""})
		}
	}
	for _, modal := range []string{"could not", "couldn't", "couldn’t", "wouldn't", "wouldn’t"} {
		for _, action := range []string{"agree", "reject option B"} {
			prefix := "The board " + modal + " " + action
			for _, verb := range []string{"rejected", "vetoed"} {
				text := prefix + " and instead " + verb + " this ADR."
				cases = append(cases, coordinatedVote{text, text, "rejected"})
			}
			cases = append(cases, coordinatedVote{prefix, prefix + " or veto this ADR.", ""})
		}
		text := "The board " + modal + " have rejected option B or vetoed this ADR."
		cases = append(cases, coordinatedVote{text, text, ""})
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
				if tc.vote == "rejected" {
					if r.Decision != "rejected" || r.Status != "rejected" || len(r.Findings) != 0 {
						t.Fatalf("lost definite rejection: %s %s %v", r.Decision, r.Status, r.Findings)
					}
				} else if r.Decision != "unknown" || r.Status != "unknown" || len(r.Findings) != 1 ||
					r.Findings[0].Field != "status" || r.Findings[0].RecordID != "ADR-003" || len(r.Findings[0].Conflict) != 0 ||
					!maps.Equal(r.Findings[0].Incomplete, ReasonSet{{"status_uncertain", "ADR-003"}: {}}) {
					t.Fatalf("unexpected confirmation: %s %s %v", r.Decision, r.Status, r.Findings)
				} else if tc.vote == "" && !strings.HasSuffix(r.Findings[0].Detail, "[]") ||
					tc.vote == "unknown" && !strings.HasSuffix(r.Findings[0].Detail, `["unknown"]`) {
					t.Fatalf("wrong vote evidence for %q: %s", tc.text, r.Findings[0].Detail)
				}
			})
		}
	}
}

// Insert before Consequences to keep the amendment and its citation intact.
func outcomeCases() []verdictCase {
	cases := []verdictCase{
		{"compound aside", "### Outcome\nThis ADR, after review and discussion, was rejected.", false},
		{"negative compound aside", "### Outcome\nThe board did not, after review and discussion, reject this ADR.", true},
		{"extended aside", "### Outcome\nThis ADR, after an unusually long careful independent external technical review by the entire project team, was rejected.", false},
		{"long aside", "### Outcome\nThis ADR, after an unusually long careful independent external technical review, was rejected.", false},
		{"independent past", "### Outcome\nThe board did not reject option B and instead vetoed this ADR.", false},
		{"shared negative verb", "### Outcome\nThe board did not reject option B and veto this ADR.", true},
		{"reason question", "### Outcome\nDid the board reject this ADR because of cost?", true},
		{"reason statement", "### Outcome\nThe board rejected this ADR because of cost.", false},
		{"references current last", "### Outcome\nThe proposal referencing ADR-004 and ADR-003 was rejected.", true},
		{"references current first", "### Outcome\nThe proposal referencing ADR-003 and ADR-004 was rejected.", true},
		{"coordinated direct object", "### Outcome\nThe board approved ADR-003 and rejected two alternatives.", true},
		{"separate past passive", "### Outcome\nThe board approved ADR-004 and ADR-003 was rejected.", false},
		{"separate passive", "### Outcome\nThe board supports ADR-004 and ADR-003 was rejected.", false},
		{"nested inline decision", "### Decision: Rejected.", false},
		{"review aside", "### Outcome\nThe board did not, after review, reject this ADR.", true},
		{"fact aside", "### Outcome\nThe board did not, in fact, reject this ADR.", true},
		{"proposal reference", "### Outcome\nThe proposal referencing ADR-003 was rejected.", true},
		{"coordinated option", "### Outcome\nThe Captain accepted this ADR and rejected option B.", true},
		{"final vote", "### Outcome\nFinal vote:\nRejected.", false},
		{"final bare", "### Outcome\nFinal vote:\nRejected", false},
		{"subject aside", "### Outcome\nThis ADR, after review, was rejected.", false},
		{"concession", "### Outcome\nWe reject this ADR even if ADR-004 is adopted.", false},
		{"exhaustive", "### Outcome\nWe reject this ADR whether or not ADR-004 is adopted.", false},
		{"aside veto", "### Outcome\nThe committee did not, despite the delay, veto this record.", true},
		{"aside modal", "### Outcome\nThe panel might, after discussion, reject ADR-003.", true},
		{"aside passive negative", "### Outcome\nThis ADR was not, in fact, rejected.", true},
		{"aside hedge", "### Outcome\nThis decision apparently was, after discussion, rejected.", false},
		{"aside after actor", "### Outcome\nThe committee, following deliberation, vetoed this decision.", false},
		{"intro passive", "### Outcome\nAfter discussion, ADR-003 was vetoed.", false},
		{"paired negative reason", "### Outcome\nBecause agreement was not possible, after review, the board rejected this ADR.", false},
		{"conditional aside", "### Outcome\nIf agreement was not possible, after review, the board rejected this ADR.", true},
		{"proposal citing", "### Outcome\nA proposal citing this ADR has been vetoed.", true},
		{"proposal involving", "### Outcome\nThe draft involving our decision was rejected.", true},
		{"proposal mentioning", "### Outcome\nThe alternative mentioning ADR-003 was formally rejected.", true},
		{"proposal subject", "### Outcome\nThe proposal referencing ADR-003 was rejected and the committee vetoed this record.", false},
		{"record subject after modifier", "### Outcome\nThis ADR referencing ADR-004 was rejected.", false},
		{"current after option", "### Outcome\nThe panel accepted option B and rejected this ADR.", false},
		{"current before option", "### Outcome\nThe panel rejected this ADR and accepted option B.", false},
		{"option before current", "### Outcome\nThe panel rejected option B and accepted this ADR.", true},
		{"option after reference", "### Outcome\nThe group considered ADR-003 and vetoed the alternative.", true},
		{"completed object", "### Outcome\nThe group approved this decision and rejected a template.", true},
		{"second predicate", "### Outcome\nThe panel rejected the template and then vetoed ADR-003.", false},
		{"second actor", "### Outcome\nThe group did not agree and the panel rejected this ADR.", false},
		{"shared negation", "### Outcome\nThe panel did not veto option B or reject ADR-003.", true},
		{"concessive prefix", "### Outcome\nEven if the vote fails, the panel rejects ADR-003.", false},
		{"dependent prefix", "### Outcome\nOnly if the vote fails, the panel rejects ADR-003.", true},
		{"exhaustive prefix", "### Outcome\nWhether or not the vote fails, this ADR is rejected.", false},
		{"condition unless", "### Outcome\nThe board rejects ADR-003 unless the tests pass.", true},
		{"vote label", "### Storage\nFinal vote:\nRejected pending appeal.", false},
		{"styled adjacent", "### Storage\n**Verdict:**\nRejected: a designated repo", false},
		{"label blank", "### Storage\n**Verdict:**\n\nRejected: a designated repo", true},
		{"label quote", "### Storage\nFinal vote:\n> Rejected.", true},
		{"label inline", "### Outcome\nFinal vote: Rejected.", false},
		{"inline heading final", "### Final vote: Rejected.", false},
		{"example label", "### Outcome\nExample: Rejected.", true},
		{"wrapped predicate", "### Outcome\nThe panel has\nvetoed this record.", false},
		{"wrapped passive", "### Outcome\nThis ADR was\nformally rejected.", false},
		{"quoted condition", "### Outcome\nWe reject this ADR.\n> only if agreed.", false},
		{"fenced polarity", "### Outcome\nWe did not\n~~~\n~~~\nWe veto ADR-003.", false},
		{"split code", "### Outcome\n`We reject\nthis ADR.`", true},
		{"list condition", "### Outcome\nThe panel rejected ADR-003\n- if a new vote passes.", false},
		{"heading polarity", "### Outcome\nWe did not\n#### Review\nWe veto this ADR.", false},
		{"sentence condition", "### Outcome\nWe reject this ADR. If needed, revisit.", false},
		{"unicode id", "### Outcome\nThe board vetoed ADR-003β.", true},
		{"inline reversal bare", "### Outcome\nAccepted. Rejected.", false},
		{"example styled", "### Outcome\n**Example.** Rejected.", true},
		{"example plain", "### Outcome\nExample: We reject this ADR.", true},
		{"example listed", "### Outcome\n- **Example:** We veto ADR-003.", true},
		{"verdict only", "### Storage\n**Verdict**\nRejected: a designated repo", false},
		{"label fence", "### Storage\nFinal vote:\n~~~\n~~~\nRejected: a designated repo", true},
		{"label after aside", "### Outcome\nWe did not\n**Final vote:**\nRejected.", false},
		{"modifier second", "### Outcome\nThe proposal that references this ADR was rejected.", true},
		{"current relative", "### Outcome\nWe agree that this ADR was rejected.", false},
		{"current in phrase", "### Outcome\nThe proposal cited in this ADR was rejected.", true},
		{"current modified", "### Outcome\nThis ADR about the storage proposal was rejected.", false},
		{"negative vote only", "### Outcome\nWe did not reject this ADR and vetoed option A.", true},
		{"coordinated contrast", "### Outcome\nWe did not reject option B but vetoed this ADR.", false},
		{"coordinated passive", "### Outcome\nThis decision was discussed and rejected.", false},
		{"aside negative reason", "### Outcome\nWe did not agree, so we rejected ADR-003.", false},
		{"after negative", "### Outcome\nThe review did not pass, and we reject this ADR.", false},
		{"wrapped question", "### Outcome\nThe panel rejected\nthis ADR?", true},
		{"aside active object", "### Outcome\nThe board rejects, after review, this ADR.", false},
		{"pending predicate", "### Outcome\nThe group did not, at any point, veto ADR-003.", true},
		{"negated previous predicate", "### Outcome\nThe group did not accept this ADR and the panel vetoed it.", true},
		{"separate claim", "### Outcome\nThe board rejected ADR-004. We reject this ADR.", false},
		{"labelled options", "### Storage\nFinal vote:\nRejected: a designated repo", false},
		{"other styled label", "### Outcome\n**ADR-004.** Rejected.", true},
		{"unrelated bare", "### Outcome\nSample: Rejected.", true},
		{"bare option noun", "### Outcome\nThis decision rejected option B.", true},
		{"agreement afterwards", "### Outcome\nWe could not agree and we reject this ADR.", false},
		{"conditional lead", "### Outcome\nIf the vote fails, we reject option A but veto this record.", true},
		{"concession after wrap", "### Outcome\nWe veto this ADR even\nif the test passes.", false},
		{"split id", "### Outcome\nThe panel rejected ADR-\n003.", true},
		{"scope list break", "### Outcome\nThe panel did not\n1. We veto this ADR.", false},
		{"header end", "### Outcome\nThe panel vetoes this ADR\n#### Explanation\nOnly if the vote changes.", false},
		{"fence end", "### Outcome\nWe reject ADR-003\n~~~\nExample\n~~~\nonly if the vote changes.", false},
		{"quote end", "### Outcome\nWe reject this ADR\n> example\nonly if the vote changes.", false},
		{"preference plain first", "### Approach\nWe prefer isolation over the alternatives.\nRejected: a first reason (risk) and a **second reason** (cost).", false},
		{"preference plain second", "### Approach\nWe prefer isolation over the alternatives.\nRejected: a **first reason** (risk) and a second reason (cost).", false},
		{"negative detail", "### Outcome\nThis ADR was, after review, not rejected.", true},
		{"negative reason end", "### Outcome\nBecause the review did not succeed, we veto this ADR.", false},
		{"positive passive detail", "### Outcome\nThis ADR was, after review, rejected.", false},
		{"passive header", "### Outcome\nThis ADR is approved for use.\n#### Result\nThis record was rejected.", false},
		{"failed agreement", "### Outcome\nWe could not agree, so we reject this ADR.", false},
		{"time prefix", "### Outcome\nToday this ADR was unanimously rejected.", false},
		{"event prefix", "### Outcome\nAfter the vote this decision was withdrawn.", false},
		{"subordinate passive", "### Outcome\nWe confirm that ADR-003 has been rejected.", false},
		{"negative cause", "### Outcome\nBecause the test did not pass, the Captain vetoed ADR-003.", false},
		{"past prefix", "### Outcome\nYesterday ADR-003 was rejected.", false},
		{"negative count", "### Outcome\nWith no votes in favor, the board rejected this ADR.", false},
		{"unqualified withdrawal", "### Outcome\nWithdrawn pending review.", false},
		{"soft break", "### Outcome\nThe Captain has rejected\nthis ADR.", false},
		{"intervening negative", "### Outcome\nThis ADR has never been rejected.", true},
		{"intervening adverb", "### Outcome\nThis ADR has just been rejected.", false},
		{"independent vote", "### Outcome\nWe reject this ADR regardless of whether ADR-004 is adopted.", false},
		{"template object", "### Outcome\nThe board rejected this ADR template.", true},
		{"record object", "### Outcome\nThe board rejected this ADR.", false},
		{"compound subject", "### Outcome\nThis ADR template was rejected.", true},
		{"prefixed other", "### Outcome\nYesterday ADR-0030 was rejected.", true},
		{"prefixed clause", "### Outcome\nYesterday ADR-003.pack was rejected.", true},
		{"prefixed other object", "### Outcome\nYesterday the template for this ADR was rejected.", true},
		{"nested other subject", "### Outcome\nWe confirm that the option in ADR-003 has been rejected.", true},
		{"prefixed negative", "### Outcome\nToday this ADR has not been withdrawn.", true},
		{"negative vote after reason", "### Outcome\nWith no opposition, the board did not reject this ADR.", true},
		{"negative conditional", "### Outcome\nIf the test did not pass, the Captain vetoed ADR-003.", true},
		{"unresolved whether", "### Outcome\nWe reject this ADR, depending on whether the vote passes.", true},
		{"dependent vote", "### Outcome\nWe reject this ADR only if ADR-004 is adopted.", true},
		{"conditional withdrawal", "### Outcome\nWithdrawn pending review if the vote fails.", true},
		{"withdrawn object", "### Outcome\nWithdrawn the proposal in ADR-003.", true},
		{"combined passive", "### Outcome\nFollowing deliberation our record has since been vetoed.", false},
		{"combined bare", "### Outcome\nRescinded following a second ballot.", false},
		{"split exact", "### Outcome\nThe committee vetoed\nADR-003.", false},
		{"split condition", "### Outcome\nWe reject this ADR\nonly if the tests fail.", true},
		{"split negation", "### Outcome\nThe panel did not\nreject this ADR.", true},
		{"sentence boundary", "### Outcome\nThe discussion ended.\nWithdrawn pending review.", false},
		{"after quote", "### Outcome\n> An example\nWe reject this ADR.", false},
		{"split quote", "### Outcome\n“We reject\nthis ADR.”", true},
		{"paragraph boundary", "### Outcome\nWe reject\n\nthis ADR.", true},
		{"list boundary", "### Outcome\nWe did not\n- We reject this ADR.", false},
		{"quote boundary", "### Outcome\nAn example\n> We reject this ADR.", true},
		{"fence boundary", "### Outcome\nWe reject\n~~~\n~~~\nthis ADR.", true},
		{"heading boundary", "### Outcome\nWe reject\n#### Review\nthis ADR.", true},
		{"inline outcome", "### Outcome: Rejected\nThe evidence was insufficient.", false},
		{"nested inline withdrawal", "### Review\n#### Outcome: Withdrawn pending review.", false},
		{"inline code example", "### Outcome: `Rejected.`", true},
		{"inline example", "### Example: Rejected", true},
		{"inline quoted", "### Outcome: “Rejected.”", true},
		{"inline conditional", "### Outcome: Rejected if the test fails.", true},
		{"outside decision", "## Appendix\n### Outcome: Rejected", true},
		{"single quoted tail", "### Outcome\n'We reject this ADR after review.'", true},
		{"curly single tail", "### Outcome\n‘We reject this record after review.’", true},
		{"active predicate", "### Outcome\nThis ADR vetoes unreviewed changes.", true},
		{"hypothetical active", "### Outcome\nThe board might reject this record.", true},
		{"bare label passive", "### Storage\n- **Update** This ADR was formally rejected.", false},
		{"bare label withdrawal", "### Outcome\n**Outcome** This decision was withdrawn.", false},
		{"named passive subject", "### Outcome\nThe record ADR-003 was vetoed.", false},
		{"passive coordination", "### Outcome\nThis ADR was unanimously and formally rejected.", false},
		{"clarified other subject", "### Outcome\nThe record ADR-004 was rejected in favor of ADR-003.", true},
		{"contextual veto", "### Review\nThis ADR vetoes the storage idea.", true},
		{"reason condition", "### Outcome\nWe reject this ADR because it fails if access changes.", false},
		{"next step condition", "### Outcome\nWe reject this ADR and will revisit if needed.", false},
		{"passive nearby ID", "### Outcome\nThis ADR describes ADR-004 rejected by the board.", true},
		{"quoted block", "### Outcome\n> We reject this ADR.", true},
		{"single quoted", "### Outcome\n'We reject this record.'", true},
		{"curly single", "### Outcome\n‘We reject this record.’", true},
		{"curly double", "### Outcome\n“The panel rejected this record.”", true},
		{"active option subject", "### Outcome\nThis ADR rejected the storage option.", true},
		{"active other", "### Outcome\nThis ADR rejected ADR-004.", true},
		{"incidental subject", "### Outcome\nThis record explains why ADR-004 was rejected.", true},
		{"other explicit", "### Outcome\nWe reject the record ADR-004 in favor of ADR-003.", true},
		{"other object", "### Outcome\nThis record's author rejected ADR-004.", true},
		{"auxiliary negative", "### Outcome\nThe panel hasn't rejected this ADR.", true},
		{"question", "### Outcome\nDid they reject this ADR?", true},
		{"hypothetical suffix", "### Outcome\nWe reject this ADR, hypothetically.", true},
		{"long condition", "### Outcome\nWe reject ADR-003 after a further round of review only if necessary.", true},
		{"conditional dash", "### Outcome\nWe reject this ADR — if the tests fail.", true},
		{"negative coordination", "### Outcome\nWe did not reject ADR-004 but rejected this ADR.", false},
		{"negative option reason", "### Storage\n- **Per-user storage.** Rejected — it will not scale.", true},
		{"styled passive", "### Outcome\n- **This ADR** was vetoed after discussion.", false},
		{"styled subject", "### Outcome\n**The design panel** has rejected this record.", false},
		{"bare veto", "### Outcome\n**Vetoed.**", false},
		{"bare withdrawal", "### Outcome\nWithdrawn.", false},
		{"unresolved passive", "### Outcome\nThis ADR stands rejected.", false},
		{"conditional contrast", "### Outcome\nWe reject this ADR, but only if the vote fails.", true},
		{"other option fragment", "### Outcome\nRejected the alternative mentioned in ADR-003.", true},
		{"other ID fragment", "### Outcome\nRejected ADR-004 in favor of ADR-003.", true},
		{"passive different", "### Outcome\nThis ADR notes ADR-004 was formally rejected.", true},
		{"label uncertainty", "### Storage\n**Outcome:** Rejected following discussion.", false},
		{"unresolved bare", "### Outcome\nRejected following discussion.", false},
		{"generic storage", "### Storage\n- **Storage.** Rejected — it duplicates data.", false},
		{"dotted option", "### Storage\n- **Per-user storage.** Rejected — it duplicates ADR-003.pack.", true},
		{"other label", "### Outcome\n**ADR-0030.** Rejected in favor of ADR-003.", true},
		{"favor", "### Outcome\nWe reject this ADR in favor of ADR-004.", false},
		{"reverse favor", "### Outcome\nWe reverse that decision and reject this ADR in favor of ADR-004.", false},
		{"restart", "### Outcome\nWe reject this ADR and will start over.", false},
		{"after review", "### Outcome\nWe reject this record after review.", false},
		{"until complete", "### Outcome\n**Outcome.** We reject this ADR until the evidence is complete.", false},
		{"pending review", "### Outcome\nWe withdraw this decision pending review.", false},
		{"perfect", "### Outcome\nThe Captain has rejected this ADR.", false},
		{"review board", "### Outcome\nThe review board rejected this ADR.", false},
		{"three of four", "### Outcome\nThree of four reviewers rejected ADR-003.", false},
		{"unanimous", "### Outcome\nThis ADR was unanimously rejected.", false},
		{"past withdrawal", "### Outcome\nThe Captain withdrew this decision.", false},
		{"passive withdrawal", "### Outcome\nThis decision is withdrawn.", false},
		{"named storage", "### Storage\n- **Per-user storage.** Rejected — it duplicates data.", true},
		{"plain hyphen", "### Storage\n- Rejected - it duplicates data.", false},
		{"plain en dash", "### Storage\n- Rejected – it duplicates data.", false},
		{"listed hyphen", "### Storage\n- **Per-device storage.** Rejected - it duplicates data.", true},
		{"listed en dash", "### Storage\n- **Per-device storage.** Rejected – it duplicates data.", true},
		{"plain storage rejection", "### Storage\n- Rejected — it duplicates data.", false},
		{"outcome storage", "### Outcome\n- **Per-user storage.** Rejected — it duplicates data.", false},
		{"nested storage review", "### Review\n#### Storage\n- **Per-user storage.** Rejected — it duplicates data.", false},
		{"storage verdict label", "### Storage\n- **Final decision.** Rejected — it duplicates data.", false},
		{"storage current", "### Storage\n- **Per-user storage.** Rejected — this ADR is unsafe.", false},
		{"unlisted storage", "### Storage\n**Per-user storage.** Rejected — it duplicates data.", false},
		{"design panel", "### Outcome\nThe design panel has now rejected this record following consultation.", false},
		{"formal withdrawal", "### Outcome\nADR-003 was formally withdrawn pending a new vote.", false},
		{"passive perfect", "### Review\n- **Update:** This record has now been vetoed despite revisions.", false},
		{"passive revocation", "### Outcome\nOur decision has been revoked.", false},
		{"rescission", "### Outcome\nThe committee rescinded the decision yesterday.", false},
		{"styled target", "### Outcome\nWe **reject** this **ADR** after deliberation.", false},
		{"another predicate", "### Outcome\nWe reject ADR-004 but also reject this decision.", false},
		{"negative reason", "### Outcome\nWe reject this ADR because it does not fit.", false},
		{"negative next step", "### Outcome\nWe reject this ADR and will not revisit it.", false},
		{"tentative verdict", "### Outcome\nThis ADR appears to have been rejected.", false},
		{"uncertain limit", "### Outcome\nThe five elected members of the newly constituted review board have now unanimously rejected ADR-003.", false},
		{"conditional tense", "### Outcome\nIf the vote failed, the panel would have rejected the decision.", true},
		{"negative perfect", "### Outcome\nThe review board has not formally rejected ADR-003.", true},
		{"never", "### Outcome\nThe reviewers never withdrew this decision.", true},
		{"negative contraction", "### Outcome\nThe board hasn’t rejected this ADR.", true},
		{"negative suffix", "### Outcome\nWe reject not this ADR but ADR-004.", true},
		{"conditional before", "### Outcome\nUnless the vote changes, the board rejects this ADR.", true},
		{"conditional after", "### Outcome\nThis ADR is rejected only if the check fails.", true},
		{"conditional past", "### Outcome\nWe would have rejected this record after review.", true},
		{"conditional label", "### Outcome\n**Rejected** if the evidence fails.", true},
		{"conditional label suffix", "### Outcome\nRejected, unless the vote changes.", true},
		{"hypothetical passive", "### Outcome\nADR-003 might be formally rejected.", true},
		{"example", "### Outcome\nFor example, “The review board rejected this ADR.”", true},
		{"quoted predicate", "### Outcome\nWe wrote \"we reject ADR-003\" in the example.", true},
		{"code vote", "### Outcome\n- **Example.** `We reject this ADR.`", true},
		{"possessive ID", "### Outcome\nWe reject ADR-003’s proposal.", true},
		{"possessive passive", "### Outcome\nThis decision's storage option was rejected.", true},
		{"record modifier", "### Outcome\nWe reject this ADR option.", true},
		{"unrelated passive", "### Outcome\nThe option in ADR-003 was rejected.", true},
		{"long active ID", "### Outcome\nWe reject ADR-0030 in favor of ADR-003.", true},
		{"extended ID", "### Outcome\nWe reject ADR-003-old.", true},
		{"clause ID", "### Outcome\nWe reject ADR-003.pack.", true},
		{"ID suffix", "### Outcome\nWe reject ADR-003b.", true},
		{"prefixed ID", "### Outcome\nXADR-003 was rejected.", true},
		{"other passive", "### Outcome\nADR-004 was unanimously rejected in favor of ADR-003.", true},
		{"other option", "### Outcome\nThe panel withdrew the storage option in ADR-003.", true},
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
	for _, tc := range phraseVotes() {
		cases = append(cases, verdictCase{"coord " + tc.name, "### Outcome\n" + tc.text, tc.vote == ""})
	}
	for _, prefix := range []string{"- Rejected", "1. Rejected", "**Update:** Rejected", "- **Rejected**"} {
		for _, suffix := range []string{"— the evidence failed.", "(the Captain vetoed ADR-003).", "2026-12-17.", "on 2026-12-17.", "as unsafe.", "for lack of support."} {
			line := prefix + " " + suffix
			cases = append(cases, verdictCase{line, "### Outcome\n" + line, false})
		}
	}
	for _, subject := range []string{"The design group", "A majority of the panel"} {
		for _, voice := range []string{subject + " has %srejected this record", "This record was %srejected by " + strings.ToLower(subject)} {
			for _, modifier := range []string{"", "formally "} {
				for _, prefix := range []string{"", "- **Result:** "} {
					for _, tail := range []string{" pending appeal.", " following a second ballot."} {
						line := prefix + strings.Replace(voice, "%s", modifier, 1) + tail
						cases = append(cases, verdictCase{line, "### Outcome\n" + line, false})
					}
				}
			}
		}
	}
	for _, prefix := range []string{"", "- ", "**Verdict:** ", "1. **Result.** "} {
		for _, sep := range []string{" ", "\n"} {
			for _, pair := range []struct {
				predicate, target string
				alternative       bool
			}{
				{"The panel did not, in fact,", "**veto** ADR-003.", true},
				{"The panel did, in fact,", "**veto** ADR-003.", false},
				{"This decision, after review,", "was **rejected**.", false},
				{"The panel **rejected**", "this record only if the vote failed.", true},
				{"The panel **rejected**", "this record even if the vote failed.", false},
			} {
				line := prefix + pair.predicate + sep + pair.target
				name := "inline " + line
				if sep == "\n" {
					name = "wrapped " + line
				}
				cases = append(cases, verdictCase{name, "### Review\n##### Detail\n" + line, pair.alternative})
			}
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
		{"pending mechanism", choice + "**Mechanism.** Use one directory\n" + options, true},
		{"pending step", choice + "1. Create it\n" + options, true},
		{"pending veto", choice + "**Mechanism.** We veto this ADR\n" + options, false},
		{"explicit marker", choice + "Final vote:\n" + options, false},
		{"pending uncertain", choice + "**Mechanism.** This ADR appears to be rejected\n" + options, false},
		{"negative withdrawal", choice + "**Mechanism.** We did not withdraw that choice\n" + options, true},
		{"reason withdrawal", choice + "**Mechanism.** There is no consensus so we withdraw that choice\n" + options, false},
		{"reason negated withdrawal", choice + "**Mechanism.** There is no consensus so we do not withdraw that choice\n" + options, true},
		{"reason conditional withdrawal", choice + "**Mechanism.** Hypothetically there is no consensus so we withdraw that choice\n" + options, true},
		{"hypothetical choice", choice + "**Mechanism.** If necessary, we withdraw that choice\n" + options, true},
		{"conditional choice", choice + "**Mechanism.** We withdraw that choice only if necessary\n" + options, true},
		{"actual withdrawal", choice + "**Mechanism.** We withdraw that choice\n" + options, false},
		{"pending withdrawal", choice + "1. We withdraw that choice\n" + options, false},
		{"pending reasons", choice + "1. Create it\n" + reasons, false},
		{"pending section", choice + "1. Create it\n### Changes\n" + options, false},
		{"pending outcome", "### Outcome\n" + strings.Replace(choice, "## ", "#### ", 1) + "1. Create it\n" + options, false},
		{"pending missing", "## Decision addendum\n1. Create it\n" + options, false},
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
				if tc.alternative {
					if r.Status != "accepted" || r.Decision != "accepted" || len(r.Findings) != 0 {
						t.Fatalf("alternative voted on record: %v", r.Findings)
					}
					return
				}
				if r.Status != "unknown" || r.Decision != "unknown" || len(r.Findings) != 1 || !slices.ContainsFunc(r.Findings, disputedPack) {
					t.Fatalf("rejection hidden: status=%s decision=%s findings=%v", r.Status, r.Decision, r.Findings)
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

func TestConditionalAcceptance(t *testing.T) {
	for _, text := range []string{
		"Accepted, but only if the vote passes.",
		"Approved,\nunless the vote fails.",
		"Adopt option X, provided the vote passes.",
		"Accepted, really?",
	} {
		for _, order := range []string{"forward", "reverse"} {
			t.Run(text+"/"+order, func(t *testing.T) {
				files := readExample(t)
				replaceFile(t, files, packPath, "Accepted.", text)
				if order == "reverse" {
					reverseIndex(t, files)
				}
				b := recordAt(t, loadFiles(t, files), "ADR-003")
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

func TestSourceIdentity(t *testing.T) {
	for _, field := range []string{"id", "title", "status", "issue", "supersedes", "superseded_by", "applies_to"} {
		t.Run("required/"+field, func(t *testing.T) {
			files := readExample(t)
			lines := strings.Split(string(files[packPath]), "\n")
			lines = slices.DeleteFunc(lines, func(line string) bool { return strings.HasPrefix(line, field+": ") })
			files[packPath] = []byte(strings.Join(lines, "\n"))
			r := recordAt(t, loadFiles(t, files), "ADR-003")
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
	t.Run("blank body", func(t *testing.T) {
		files := readExample(t)
		header, _, _ := bytes.Cut(files[packPath], []byte("## Context"))
		files[packPath] = append(header, "  \t\r\n"...)
		r := recordAt(t, loadFiles(t, files), "ADR-003")
		if r.Source.State != Malformed || r.Status != "unknown" || r.RegionSHA256 != "" || !hasFinding(r, "separator", "invalid_source") {
			t.Fatalf("whitespace body yielded H=%s state=%s findings=%v", r.RegionSHA256, r.Source.State, r.Findings)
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
		{"negative unresolved", "rejected", "This ADR was, after review, not rejected.", "unknown"},
		{"sole adverb", "rejected", "The board reportedly rejected this ADR.", "unknown"},
		{"active aside alone", "rejected", "The panel vetoed, after review, the decision.", "rejected"},
		{"multiple contrary", "rejected", "We reject this ADR and withdraw our decision.", "unknown"},
		{"shared passive", "rejected", "This decision was discussed and rejected.", "rejected"},
		{"negative auxiliary", "rejected", "The review board never rejected this ADR.", "unknown"},
		{"paired hedge", "rejected", "This ADR was, reportedly, rejected.", "unknown"},
		{"paired active hedge", "rejected", "The board rejected, reportedly, this ADR.", "unknown"},
		{"paired definite", "rejected", "This ADR was, after review and discussion, rejected.", "rejected"},
		{"long active aside", "rejected", "The board rejected, after a very long careful independent external technical review and discussion, this ADR.", "unknown"},
		{"overlong aside", "rejected", "This ADR, after an unusually long careful independent external technical review, was rejected.", "unknown"},
		{"aside alone", "rejected", "This ADR, after review, was rejected.", "rejected"},
		{"aside hedge alone", "rejected", "This ADR apparently was, after review, rejected.", "unknown"},
		{"aside negated alone", "rejected", "This ADR was not, in fact, rejected.", "unknown"},
		{"aside conditional alone", "rejected", "This ADR, if the vote fails, is rejected.", "unknown"},
		{"exact target", "rejected", "We reject the record ADR-003.", "rejected"},
		{"modified target", "rejected", "We reject this ADR template.", "unknown"},
		{"other target", "rejected", "We reject the record ADR-004.", "unknown"},
		{"eight tail tokens", "rejected", "We reject this ADR following extensive consultation with the elected review panel", "rejected"},
		{"nine tail tokens", "rejected", "We reject this ADR following extensive consultation with the newly elected review panel", "unknown"},
		{"long attribution", "accepted", "Accepted 2026-12-15 by the members of the standing design panel following a lengthy review of the available evidence.", "accepted"},
		{"sole labelled", "rejected", "Final vote:\nRejected", "rejected"},
		{"coordinated current", "rejected", "The group accepted option B and vetoed this ADR.", "rejected"},
		{"qualified active", "rejected", "The committee may reject ADR-003.", "unknown"},
		{"coordinated hedge", "rejected", "The committee might reject this ADR and the panel rejected option B.", "unknown"},
		{"listed acceptance", "accepted", "- Accepted.", "unknown"},
		{"styled recorded", "accepted", "**Recorded 2026-04-30.** Use storage.", "accepted"},
		{"affirmed", "accepted", "Accepted, regardless of whether the test passes.", "accepted"},
		{"separate condition", "accepted", "Accepted. Revisit if necessary.", "accepted"},
		{"passive with modifier", "rejected", "After review this ADR has just been rejected.", "rejected"},
		{"active", "accepted", "**Accepted 2026-12-11** by the Captain.", "accepted"},
		{"ratified", "accepted", "Ratified by the Captain.", "accepted"},
		{"approved", "accepted", "Approved as drafted.", "accepted"},
		{"recorded", "accepted", "Recorded 2026-04-30.", "accepted"},
		{"decided", "accepted", "Decided 2026-12-13.", "accepted"},
		{"adopt", "accepted", "Adopt option X.", "accepted"},
		{"actual proposal", "proposed", "Proposed.", "proposed"},
		{"same line reversal", "accepted", "Accepted. We now reject this record.", "unknown"},
		{"same line withdrawal", "accepted", "Accepted. We withdraw this decision.", "unknown"},
		{"unresolved tail", "rejected", "We reject this ADR following extensive consultation with the design panel on Monday.", "unknown"},
		{"withdrawn alone", "rejected", "This decision is withdrawn.", "unknown"},
		{"hedge alone", "rejected", "This ADR appears to have been rejected.", "unknown"},
		{"passive alone", "rejected", "This ADR was unanimously rejected.", "rejected"},
		{"veto alone", "rejected", "**Update:** The review panel has vetoed this record.", "rejected"},
		{"perfect alone", "rejected", "The design panel has now rejected this record following consultation.", "rejected"},
		{"passive perfect alone", "rejected", "This decision has now been formally rejected.", "rejected"},
		{"unclear link", "rejected", "This ADR was deemed rejected.", "unknown"},
		{"missing auxiliary", "rejected", "This ADR formally rejected.", "unknown"},
		{"no auxiliary", "rejected", "This ADR stands rejected.", "unknown"},
		{"no subject", "rejected", "Reject this ADR.", "unknown"},
		{"twelve prefix tokens", "rejected", "The five elected members of the newly constituted review board have unanimously rejected ADR-003.", "rejected"},
		{"thirteen prefix tokens", "rejected", "The five elected members of the newly constituted review board have now unanimously rejected ADR-003.", "unknown"},
		{"eighth token condition", "rejected", "We reject ADR-003 after a further round of review only if necessary.", "unknown"},
		{"ninth token condition", "rejected", "We reject ADR-003 after a further round of public review only if necessary.", "unknown"},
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
			case "multiple contrary", "both", "same line reversal", "same line withdrawal", "unrelated acceptance", "mixed conflicting", "nested conflict", "addendum conflict", "nested reason",
				"undecided addendum", "reasons after vote", "unconfirmed superseded", "unknown label":
				conflict = true
			}
			switch tc.name {
			case "paired hedge", "paired active hedge", "overlong aside", "long active aside",
				"same line reversal", "same line withdrawal", "mixed conflicting", "both", "nested conflict":
				if r.Decision != "unknown" {
					t.Fatalf("disputed Decision settled as %s", r.Decision)
				}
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
