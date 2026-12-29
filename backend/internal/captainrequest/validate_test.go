package captainrequest

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
)

// Pure tests: no database. Each control's doc comment names the permissive
// mutation that turns the test red; README.md § Controls records the runs.

const (
	testRepo = "kuhlman-labs/fishhawk"
	testUUID = "6c72abe4-beae-4196-bcb2-27b9caddee6f"
)

func decisionInput() *RaiseInput {
	return &RaiseInput{
		Kind:       KindDecision,
		Repository: testRepo,
		Question:   "Which way?",
		Options:    []Option{{Label: "Left", Recommended: true}, {Label: "Right"}},
	}
}

func actionInput() *RaiseInput {
	return &RaiseInput{Kind: KindAction, Repository: testRepo, Step: "Restart the session"}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

// wantField asserts err is ErrInvalid carried by a *FieldError with the given
// field and rule. Asserting the rule, not only ErrInvalid, is what isolates
// each control: with one branch deleted a later branch may still refuse the
// value, but under a different rule.
func wantField(t *testing.T, err error, field, rule string) {
	t.Helper()
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid (%s: %s)", err, field, rule)
	}
	var fe *FieldError
	if !errors.As(err, &fe) {
		t.Fatalf("err = %T %v, want *FieldError", err, err)
	}
	if fe.Field != field || fe.Rule != rule {
		t.Fatalf("FieldError = {%q, %q}, want {%q, %q}", fe.Field, fe.Rule, field, rule)
	}
	if Code(err) != CodeInvalid {
		t.Fatalf("Code = %q, want %q", Code(err), CodeInvalid)
	}
}

// TestParseRaise_RefusesMalformedUTF8Bytes pins approval condition C4: the
// raw body is checked before any decode. Mutation: drop the utf8.Valid check
// in ParseRaise; encoding/json then decodes 0xff to U+FFFD, which no text
// rule refuses, so the body is accepted and this goes red.
func TestParseRaise_RefusesMalformedUTF8Bytes(t *testing.T) {
	for _, tc := range []struct{ name, field, value string }{
		{"question", "question", "Which\xffway?"},
		{"detail", "detail", "line one\n\xff line two"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Splice the raw byte in after marshal: json.Marshal would
			// itself replace it with U+FFFD.
			marker := "__RAW__"
			in := decisionInput()
			if tc.field == "question" {
				in.Question = marker
			} else {
				in.Detail = marker
			}
			body := []byte(strings.Replace(string(mustJSON(t, in)), marker, strings.ReplaceAll(tc.value, "\n", `\n`), 1))
			if utf8.Valid(body) || !strings.Contains(string(body), "\xff") {
				t.Fatal("precondition: body must carry the raw 0xff byte")
			}
			_, err := ParseRaise(body)
			wantField(t, err, "", RuleInvalidUTF8)
		})
	}
}

// TestParseRaise_RefusesBodyNamingID: a body valid except for a root "id".
// Mutation: the probe in ParseRaise returns nil; the strict decode then
// refuses "id" as an unknown field, which is ErrInvalid, not
// ErrIDNotSettable, so this goes red.
func TestParseRaise_RefusesBodyNamingID(t *testing.T) {
	for _, id := range []string{`"D1"`, `""`, `null`, `7`} {
		body := mustJSON(t, decisionInput())
		body = []byte(`{"id":` + id + `,` + string(body[1:]))
		_, err := ParseRaise(body)
		if !errors.Is(err, ErrIDNotSettable) {
			t.Fatalf("id %s: err = %v, want ErrIDNotSettable", id, err)
		}
		if Code(err) != CodeIDNotSettable {
			t.Fatalf("id %s: Code = %q", id, Code(err))
		}
	}
}

// TestParseRaise_RefusesDuplicateMembers: raw bytes repeating a member name,
// whose collapsed (last-wins) form is asserted valid first. Mutation: the
// walk ignores a repeated name; the struct decode keeps the last value and
// the body is accepted, so this goes red.
func TestParseRaise_RefusesDuplicateMembers(t *testing.T) {
	for _, tc := range []struct{ name, body, field string }{
		{"root", `{"kind":"decision","repository":"o/r","question":"first","question":"second","options":[{"label":"a","recommended":true},{"label":"b"}]}`, "question"},
		{"nested", `{"kind":"decision","repository":"o/r","question":"q","options":[{"label":"a","label":"z","recommended":true},{"label":"b"}]}`, "options[0].label"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var collapsed RaiseInput
			if err := json.Unmarshal([]byte(tc.body), &collapsed); err != nil {
				t.Fatal(err)
			}
			if err := ValidateRaise(&collapsed); err != nil {
				t.Fatalf("precondition: collapsed form must be valid: %v", err)
			}
			_, err := ParseRaise([]byte(tc.body))
			if !errors.Is(err, ErrDuplicateMember) {
				t.Fatalf("err = %v, want ErrDuplicateMember", err)
			}
			wantField(t, err, tc.field, RuleDuplicateMember)
		})
	}
}

// TestParseRaise_RefusesUnknownField: an unknown member at every level,
// "scope" among them, and a body-supplied option key. The control is the
// walk's declared-name check (memberWalk.value records an undeclared name).
// Mutation: treat every name as declared; every row then reaches
// decodeStrict, whose DisallowUnknownFields backstop refuses it with a cause
// that is not errUnknownMember, so this goes red. Dropping the backstop alone
// leaves this green, because the walk refuses first.
func TestParseRaise_RefusesUnknownField(t *testing.T) {
	base := `{"kind":"decision","repository":"o/r","question":"q","options":[{"label":"a","recommended":true},{"label":"b"}]%s}`
	rows := map[string]string{
		"root scope":       fmt.Sprintf(base, `,"scope":"write:approvals"`),
		"root raised_by":   fmt.Sprintf(base, `,"raised_by":"someone"`),
		"option scope":     `{"kind":"decision","repository":"o/r","question":"q","options":[{"label":"a","recommended":true,"scope":"x"},{"label":"b"}]}`,
		"option key":       `{"kind":"decision","repository":"o/r","question":"q","options":[{"key":"A","label":"a","recommended":true},{"label":"b"}]}`,
		"block member":     fmt.Sprintf(base, `,"blocks":[{"kind":"issue","ref":"1","note":"x"}]`),
		"predicate member": fmt.Sprintf(base, `,"retire_when":[{"predicate":"expires_at","at":"2099-01-01T00:00:00Z","grant":"x"}]`),
	}
	for name, body := range rows {
		t.Run(name, func(t *testing.T) {
			_, err := ParseRaise([]byte(body))
			wantField(t, err, "", RuleMalformed)
			if !errors.Is(err, errUnknownMember) {
				t.Fatalf("cause = %v, want errUnknownMember", err.(*FieldError).Cause)
			}
		})
	}
}

// TestParseRaise_RefusesCaseVariantMemberNames: encoding/json matches field
// names case-insensitively, so each row would decode. The walk compares
// names exactly, so each row is refused as an undeclared name, and a
// case-folded "id" reads as ErrIDNotSettable. Mutation: the walk looks names
// up case-folded (strings.ToLower before sh.member) -> the duplicate row is
// accepted last-wins, the presence row is accepted, the kind row validates as
// a decision and the all-caps row is accepted, so this goes red. Mutation:
// the id probe compares exactly -> the "ID" rows read as unknown, not
// ErrIDNotSettable -> red.
func TestParseRaise_RefusesCaseVariantMemberNames(t *testing.T) {
	opts := `"options":[{"label":"a","recommended":true},{"label":"b"}]`
	rows := map[string]string{
		"Question beside question": `{"kind":"decision","repository":"o/r","question":"first","Question":"second",` + opts + `}`,
		"Options on an action":     `{"kind":"action","repository":"o/r","step":"s","Options":[]}`,
		"Kind beside kind":         `{"kind":"action","Kind":"decision","repository":"o/r","Question":"q","Options":[{"label":"a","recommended":true},{"label":"b"}]}`,
		"all names capitalised":    `{"Kind":"action","Repository":"o/r","Step":"s"}`,
		"option Label":             `{"kind":"decision","repository":"o/r","question":"q","options":[{"Label":"a","recommended":true},{"label":"b"}]}`,
		"block Kind":               `{"kind":"action","repository":"o/r","step":"s","blocks":[{"Kind":"issue","ref":"1"}]}`,
		"predicate Ref":            `{"kind":"action","repository":"o/r","step":"s","retire_when":[{"predicate":"run_merged","Ref":"` + testUUID + `"}]}`,
	}
	for name, body := range rows {
		t.Run(name, func(t *testing.T) {
			var decoded RaiseInput
			if err := json.Unmarshal([]byte(body), &decoded); err != nil {
				t.Fatalf("precondition: encoding/json must decode the variant: %v", err)
			}
			_, err := ParseRaise([]byte(body))
			wantField(t, err, "", RuleMalformed)
			if !errors.Is(err, errUnknownMember) {
				t.Fatalf("err = %v, want errUnknownMember", err)
			}
		})
	}
	for _, id := range []string{"ID", "Id", "iD"} {
		t.Run("root "+id, func(t *testing.T) {
			body := `{"` + id + `":"D1","kind":"action","repository":"o/r","step":"s"}`
			_, err := ParseRaise([]byte(body))
			if !errors.Is(err, ErrIDNotSettable) || Code(err) != CodeIDNotSettable {
				t.Fatalf("err = %v (code %q), want ErrIDNotSettable", err, Code(err))
			}
		})
	}
}

// TestParseRaise_FieldErrorNeverEchoesMemberName: an undeclared member name
// carrying a newline, a backtick and a forged header, through the duplicate
// and the null/empty paths at the root and nested. A FieldError's Field is
// built only from declared names. Mutation: memberWalk.value treats every
// name as declared (the pre-fix walk) -> the duplicate and empty refusals
// carry the raw name in Field and Error() -> red.
func TestParseRaise_FieldErrorNeverEchoesMemberName(t *testing.T) {
	// The JSON text of the name: a \n escape, a backtick and a forged header.
	const marker = "x\\n`INJECTED: forged"
	valid := `"kind":"decision","repository":"o/r","question":"q","options":[{"label":"a","recommended":true},{"label":"b"}]`
	rows := map[string]string{
		"root duplicate":     `{"` + marker + `":1,"` + marker + `":2,` + valid + `}`,
		"root empty":         `{"` + marker + `":null,` + valid + `}`,
		"root empty string":  `{"` + marker + `":"",` + valid + `}`,
		"nested duplicate":   `{"kind":"decision","repository":"o/r","question":"q","options":[{"label":"a","recommended":true,"` + marker + `":1,"` + marker + `":2},{"label":"b"}]}`,
		"nested empty":       `{"kind":"decision","repository":"o/r","question":"q","options":[{"label":"a","recommended":true,"` + marker + `":null},{"label":"b"}]}`,
		"under a scalar":     `{"kind":"decision","repository":"o/r","question":{"` + marker + `":null},"options":[{"label":"a","recommended":true},{"label":"b"}]}`,
		"duplicate in value": `{"` + marker + `":{"` + marker + `":1,"` + marker + `":2},` + valid + `}`,
	}
	for name, body := range rows {
		t.Run(name, func(t *testing.T) {
			_, err := ParseRaise([]byte(body))
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
			var fe *FieldError
			if !errors.As(err, &fe) {
				t.Fatalf("err = %T, want *FieldError", err)
			}
			for _, s := range []string{err.Error(), fe.Field} {
				if strings.ContainsAny(s, "\n`") || strings.Contains(s, "INJECTED") {
					t.Fatalf("refusal echoes the member name: Field %q, Error %q", fe.Field, err.Error())
				}
			}
		})
	}
}

// TestParseRaise_RefusesTrailingData: a second value after the object.
// The control is ParseRaise's root json.Unmarshal, which refuses data after
// the top-level value. Mutation: decode the root with a json.Decoder (which
// stops after one value); the first object is valid and accepted -> red.
func TestParseRaise_RefusesTrailingData(t *testing.T) {
	body := string(mustJSON(t, decisionInput()))
	for _, tail := range []string{` {}`, ` "x"`} {
		_, err := ParseRaise([]byte(body + tail))
		wantField(t, err, "", RuleMalformed)
	}
}

// TestParseRaise_RefusesNonObjectAndMalformed: the body must be one JSON
// object.
func TestParseRaise_RefusesNonObjectAndMalformed(t *testing.T) {
	for _, body := range []string{``, `null`, `[]`, `"x"`, `{`, `{"kind":`} {
		_, err := ParseRaise([]byte(body))
		wantField(t, err, "", RuleMalformed)
	}
}

// TestParseRaise_RefusesTooDeepDocument: the walk's recursion bound.
// The nesting sits under a DECLARED member, because the walk skips an
// undeclared member's value unwalked. Mutation: drop the depth check in
// memberWalk.value; the walk recurses, the strict decode refuses the shape
// as malformed without errWalkTooDeep, so this goes red.
func TestParseRaise_RefusesTooDeepDocument(t *testing.T) {
	deep := strings.Repeat("[", maxWalkDepth+5) + strings.Repeat("]", maxWalkDepth+5)
	_, err := ParseRaise([]byte(`{"options":` + deep + `}`))
	if !errors.Is(err, errWalkTooDeep) || !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want errWalkTooDeep wrapped in ErrInvalid", err)
	}
}

// TestParseRaise_RefusesNullAndEmptyMembers: the typed decode reads null and
// "" as absent, and the canonical schema refuses both. Each row is otherwise
// valid with the member absent. Mutation: recordEmpty records nothing; every
// row is accepted, so this goes red.
func TestParseRaise_RefusesNullAndEmptyMembers(t *testing.T) {
	rows := []struct{ name, body, field string }{
		{"empty topic", `{"kind":"action","repository":"o/r","step":"s","topic":""}`, "topic"},
		{"null command", `{"kind":"action","repository":"o/r","step":"s","command":null}`, "command"},
		{"null blocks", `{"kind":"action","repository":"o/r","step":"s","blocks":null}`, "blocks"},
		{"empty at on a ref predicate", `{"kind":"action","repository":"o/r","step":"s","retire_when":[{"predicate":"run_merged","ref":"` + testUUID + `","at":""}]}`, "retire_when[0].at"},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseRaise([]byte(tc.body))
			wantField(t, err, tc.field, RuleEmpty)
		})
	}
}

// TestParseRaise_CrossKindFields: a decision refuses step and command; an
// action refuses question and options. Two controls, each isolated:
//
//   - ValidateRaise's value check, driven on the struct. Mutation: delete
//     the cross-kind branches in ValidateRaise -> accepted -> red.
//   - ParseRaise's presence check, driven with an EMPTY array, which the
//     value check reads as absent. Mutation: checkKindPresence returns nil
//     -> accepted -> red.
func TestParseRaise_CrossKindFields(t *testing.T) {
	t.Run("value", func(t *testing.T) {
		d := decisionInput()
		d.Step = "also a step"
		wantField(t, ValidateRaise(d), "step", RuleNotAllowed)
		d = decisionInput()
		d.Command = "ls"
		wantField(t, ValidateRaise(d), "command", RuleNotAllowed)
		a := actionInput()
		a.Options = []Option{{Label: "x", Recommended: true}, {Label: "y"}}
		wantField(t, ValidateRaise(a), "options", RuleNotAllowed)
		a = actionInput()
		a.Question = "q"
		wantField(t, ValidateRaise(a), "question", RuleNotAllowed)
	})
	t.Run("presence", func(t *testing.T) {
		_, err := ParseRaise([]byte(`{"kind":"action","repository":"o/r","step":"s","options":[]}`))
		wantField(t, err, "options", RuleNotAllowed)
	})
}

// TestParseRaise_RequiredFields: kind, repository, and question+options or
// step.
func TestParseRaise_RequiredFields(t *testing.T) {
	in := decisionInput()
	in.Kind = ""
	wantField(t, ValidateRaise(in), "kind", RuleRequired)
	in = decisionInput()
	in.Kind = "fyi"
	wantField(t, ValidateRaise(in), "kind", RuleUnknown)
	in = decisionInput()
	in.Repository = ""
	wantField(t, ValidateRaise(in), "repository", RuleRequired)
	in = decisionInput()
	in.Question = "   "
	wantField(t, ValidateRaise(in), "question", RuleRequired)
	in = decisionInput()
	in.Options = nil
	wantField(t, ValidateRaise(in), "options", RuleTooFew)
	in = decisionInput()
	in.Options[1].Label = " "
	wantField(t, ValidateRaise(in), "options[1].label", RuleRequired)
	a := actionInput()
	a.Step = ""
	wantField(t, ValidateRaise(a), "step", RuleRequired)
	wantField(t, ValidateRaise(nil), "", RuleRequired)
}

// textClasses is every D1 text-rule class with the rule it reports.
var textClasses = []struct {
	name, char, rule string
}{
	{"tab", "\t", RuleControl},
	{"NUL", "\x00", RuleControl},
	{"SOH", "\x01", RuleControl},
	{"DEL", "\x7f", RuleControl},
	{"C1 CSI", "\u009b", RuleControl},
	{"LF", "\n", RuleLineBreak},
	{"CR", "\r", RuleLineBreak},
	{"NEL U+0085", "\u0085", RuleLineBreak},
	{"LS U+2028", "\u2028", RuleLineBreak},
	{"PS U+2029", "\u2029", RuleLineBreak},
	{"backtick", "`", RuleBacktick},
	{"LRE U+202A", "\u202a", RuleFormat},
	{"RLO U+202E", "\u202e", RuleFormat},
	{"LRI U+2066", "\u2066", RuleFormat},
	{"PDI U+2069", "\u2069", RuleFormat},
	{"LRM U+200E", "\u200e", RuleFormat},
	{"RLM U+200F", "\u200f", RuleFormat},
	{"ZWSP U+200B", "\u200b", RuleFormat},
	{"ZWJ U+200D", "\u200d", RuleFormat},
	{"WJ U+2060", "\u2060", RuleFormat},
	{"BOM U+FEFF", "\ufeff", RuleFormat},
	{"flag U+2691", "\u2691", RuleReservedGlyph},
	{"play U+25B6", "\u25b6", RuleReservedGlyph},
	{"invalid UTF-8", "\xff", RuleInvalidUTF8},
}

// textFields is every raiser-supplied text field, set to v on a valid input.
var textFields = []struct {
	field string
	set   func(v string) *RaiseInput
}{
	{"question", func(v string) *RaiseInput { in := decisionInput(); in.Question = "q" + v + "q"; return in }},
	{"options[0].label", func(v string) *RaiseInput { in := decisionInput(); in.Options[0].Label = "l" + v + "l"; return in }},
	{"step", func(v string) *RaiseInput { in := actionInput(); in.Step = "s" + v + "s"; return in }},
	{"command", func(v string) *RaiseInput { in := actionInput(); in.Command = "c" + v + "c"; return in }},
	{"topic", func(v string) *RaiseInput { in := actionInput(); in.Topic = "t" + v + "t"; return in }},
	{"seat_label", func(v string) *RaiseInput { in := actionInput(); in.SeatLabel = "n" + v + "n"; return in }},
	{"detail", func(v string) *RaiseInput { in := actionInput(); in.Detail = "d" + v + "d"; return in }},
	{"blocks[0].ref", func(v string) *RaiseInput {
		in := actionInput()
		in.Blocks = []Block{{Kind: BlockIssue, Ref: "1" + v}}
		return in
	}},
	{"retire_when[0].ref", func(v string) *RaiseInput {
		in := actionInput()
		in.RetireWhen = []RetirePredicate{{Predicate: PredicateRunMerged, Ref: testUUID + v}}
		return in
	}},
}

// TestValidateText_RefusesEachClass: every text-rule class in every
// raiser-supplied field, detail included (LF excepted, see
// TestValidateText_DetailAllowsNewline), plus answer other-text, reasons and
// close notes. Each row asserts the class's own rule. Mutation: delete one
// class branch in checkText; that class's rows are accepted, or refused under
// another rule (a deleted line-break branch leaves LF to "control"), so this
// goes red. The reference rows assert the text rule rather than "grammar",
// so deleting the checkText call on a reference also goes red.
func TestValidateText_RefusesEachClass(t *testing.T) {
	for _, f := range textFields {
		for _, c := range textClasses {
			if f.field == "detail" && c.char == "\n" {
				continue
			}
			t.Run(f.field+"/"+c.name, func(t *testing.T) {
				wantField(t, ValidateRaise(f.set(c.char)), f.field, c.rule)
			})
		}
	}
	for _, c := range textClasses {
		t.Run("answer/"+c.name, func(t *testing.T) {
			_, err := ValidateAnswer(KindDecision, 2, AnswerInput{Choice: "other", Text: "x" + c.char})
			wantField(t, err, "text", c.rule)
			_, err = ValidateAnswer(KindDecision, 2, AnswerInput{Choice: "A", Reason: "x" + c.char})
			wantField(t, err, "reason", c.rule)
			_, err = ValidateAnswer(KindAction, 0, AnswerInput{Choice: "declined", Reason: "x" + c.char})
			wantField(t, err, "reason", c.rule)
			wantField(t, ValidateClose(CloseMoot, "x"+c.char), "note", c.rule)
		})
	}
	// The wire path reaches the same rules: a JSON-escaped class decodes to
	// the character and is refused. Invalid UTF-8 is C4's raw check.
	for _, c := range textClasses[:len(textClasses)-1] {
		_, err := ParseRaise(mustJSON(t, textFields[0].set(c.char)))
		wantField(t, err, "question", c.rule)
	}
}

// TestParseRaise_RefusesCommandDelimiterRun pins approval condition C1(a)
// (ADR-159 D6: the command code span carries its bytes unchanged). A command
// carrying a run of three or more '<' or '>' is refused, because the CAPTAIN
// REQUEST envelope would neutralize the run and deliver an altered command.
// The refusal names the field and rule and never echoes the value. A heredoc
// (<<), an append (>>) and a <<< run in a question are admitted. Mutation:
// hasDelimiterRun returns false; every refuse row goes red.
func TestParseRaise_RefusesCommandDelimiterRun(t *testing.T) {
	for _, cmd := range []string{"<<<", ">>>", ">>>>", "a<<<b", "grep x <<< \"$y\"", "cat >>> out"} {
		t.Run("refuse/"+cmd, func(t *testing.T) {
			in := actionInput()
			in.Command = cmd
			_, err := ParseRaise(mustJSON(t, in))
			wantField(t, err, "command", RuleDelimiterRun)
			if strings.Contains(err.Error(), cmd) {
				t.Fatalf("error %q echoes the command", err.Error())
			}
		})
	}
	for _, cmd := range []string{"cat <<EOF", "echo x >> log", "a << b >> c", "<< >>"} {
		t.Run("admit/"+cmd, func(t *testing.T) {
			in := actionInput()
			in.Command = cmd
			if _, err := ParseRaise(mustJSON(t, in)); err != nil {
				t.Fatalf("command %q refused: %v", cmd, err)
			}
		})
	}
	t.Run("admit/question", func(t *testing.T) {
		in := decisionInput()
		in.Question = "Keep the <<< and >>> runs in the parser?"
		if _, err := ParseRaise(mustJSON(t, in)); err != nil {
			t.Fatalf("question with a delimiter run refused: %v", err)
		}
	})
}

// TestValidateText_DetailAllowsNewline is the accept arm: detail admits LF
// (and only LF). Mutation: refuse LF in detail (allowNewline ignored); this
// goes red.
func TestValidateText_DetailAllowsNewline(t *testing.T) {
	in := actionInput()
	in.Detail = "first line\nsecond line\n\nfourth"
	if err := ValidateRaise(in); err != nil {
		t.Fatalf("detail with LF refused: %v", err)
	}
	in.Detail = "first\r\nsecond"
	wantField(t, ValidateRaise(in), "detail", RuleLineBreak)
}

// TestParseRaise_BoundsAtLimitAndOneOver: every bound is admitted at its
// limit and refused one over, through ParseRaise. Text uses the two-byte
// rune "é" so a byte count would refuse the at-limit row. Mutation: '>'
// becomes '>=' (the at-limit row is refused), the check is deleted (the over
// row is accepted), or a rune count becomes len() (the at-limit row is
// refused); each goes red.
func TestParseRaise_BoundsAtLimitAndOneOver(t *testing.T) {
	l := DefaultLimits()
	runes := func(n int) string { return strings.Repeat("é", n) }
	lines := func(n int) string { return strings.TrimSuffix(strings.Repeat("x\n", n), "\n") }
	options := func(n int) []Option {
		out := make([]Option, n)
		for i := range out {
			out[i] = Option{Label: fmt.Sprintf("o%d", i)}
		}
		if n > 0 {
			out[0].Recommended = true
		}
		return out
	}
	blocks := func(n int) []Block {
		out := make([]Block, n)
		for i := range out {
			out[i] = Block{Kind: BlockIssue, Ref: fmt.Sprint(i + 1)}
		}
		return out
	}
	preds := func(n int) []RetirePredicate {
		out := make([]RetirePredicate, n)
		for i := range out {
			out[i] = RetirePredicate{Predicate: PredicateExpiresAt, At: "2099-01-01T00:00:00Z"}
		}
		return out
	}
	repo := func(n int) string { return "o/" + strings.Repeat("r", n-2) }
	rows := []struct {
		name, field, rule string
		limit             int
		set               func(n int) *RaiseInput
	}{
		{"question", "question", RuleTooLong, l.LineMax, func(n int) *RaiseInput { in := decisionInput(); in.Question = runes(n); return in }},
		{"step", "step", RuleTooLong, l.LineMax, func(n int) *RaiseInput { in := actionInput(); in.Step = runes(n); return in }},
		{"command", "command", RuleTooLong, l.LineMax, func(n int) *RaiseInput { in := actionInput(); in.Command = runes(n); return in }},
		{"label", "options[1].label", RuleTooLong, l.OptionLabelMax, func(n int) *RaiseInput { in := decisionInput(); in.Options[1].Label = runes(n); return in }},
		{"options max", "options", RuleTooMany, l.OptionsMax, func(n int) *RaiseInput { in := decisionInput(); in.Options = options(n); return in }},
		{"detail runes", "detail", RuleTooLong, l.DetailMax, func(n int) *RaiseInput { in := actionInput(); in.Detail = runes(n); return in }},
		{"detail lines", "detail", RuleTooManyLines, l.DetailLinesMax, func(n int) *RaiseInput { in := actionInput(); in.Detail = lines(n); return in }},
		{"topic", "topic", RuleTooLong, l.TopicMax, func(n int) *RaiseInput { in := actionInput(); in.Topic = runes(n); return in }},
		{"seat_label", "seat_label", RuleTooLong, l.SeatLabelMax, func(n int) *RaiseInput { in := actionInput(); in.SeatLabel = runes(n); return in }},
		{"blocks", "blocks", RuleTooMany, l.BlocksMax, func(n int) *RaiseInput { in := actionInput(); in.Blocks = blocks(n); return in }},
		{"retire_when", "retire_when", RuleTooMany, l.RetireWhenMax, func(n int) *RaiseInput { in := actionInput(); in.RetireWhen = preds(n); return in }},
		{"repository", "repository", RuleGrammar, repositoryMax, func(n int) *RaiseInput { in := actionInput(); in.Repository = repo(n); return in }},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			if _, err := ParseRaise(mustJSON(t, r.set(r.limit))); err != nil {
				t.Fatalf("at limit %d: refused: %v", r.limit, err)
			}
			_, err := ParseRaise(mustJSON(t, r.set(r.limit+1)))
			wantField(t, err, r.field, r.rule)
		})
	}
	t.Run("options min", func(t *testing.T) {
		in := decisionInput()
		in.Options = options(minOptions)
		if _, err := ParseRaise(mustJSON(t, in)); err != nil {
			t.Fatalf("at minimum: %v", err)
		}
		in.Options = options(minOptions - 1)
		_, err := ParseRaise(mustJSON(t, in))
		wantField(t, err, "options", RuleTooFew)
	})
	t.Run("reason, other-text and note", func(t *testing.T) {
		for _, n := range []int{l.ReasonMax, l.ReasonMax + 1} {
			check := func(err error, field string) {
				t.Helper()
				if n == l.ReasonMax && err != nil {
					t.Fatalf("%s at limit refused: %v", field, err)
				}
				if n > l.ReasonMax {
					wantField(t, err, field, RuleTooLong)
				}
			}
			_, err := ValidateAnswer(KindDecision, 2, AnswerInput{Choice: "other", Text: runes(n)})
			check(err, "text")
			_, err = ValidateAnswer(KindDecision, 2, AnswerInput{Choice: "a", Reason: runes(n)})
			check(err, "reason")
			_, err = ValidateAnswer(KindAction, 0, AnswerInput{Choice: "declined", Reason: runes(n)})
			check(err, "reason")
			check(ValidateClose(CloseDuplicate, runes(n)), "note")
		}
	})
}

// TestParseRaise_RecommendedExactlyOne: zero and two recommended options are
// refused. Mutation: delete the count check; both are accepted -> red.
func TestParseRaise_RecommendedExactlyOne(t *testing.T) {
	in := decisionInput()
	in.Options[0].Recommended = false
	_, err := ParseRaise(mustJSON(t, in))
	wantField(t, err, "options", RuleRecommended)
	in.Options[0].Recommended, in.Options[1].Recommended = true, true
	_, err = ParseRaise(mustJSON(t, in))
	wantField(t, err, "options", RuleRecommended)
}

// TestParseRaise_ServerAssignsOptionKeys: keys are A, B, C in body order.
func TestParseRaise_ServerAssignsOptionKeys(t *testing.T) {
	in := decisionInput()
	in.Options = []Option{{Label: "first"}, {Label: "second", Recommended: true}, {Label: "third"}}
	got, err := ParseRaise(mustJSON(t, in))
	if err != nil {
		t.Fatal(err)
	}
	want := []KeyedOption{{"A", "first", false}, {"B", "second", true}, {"C", "third", false}}
	keyed := got.KeyedOptions()
	if len(keyed) != len(want) {
		t.Fatalf("keyed = %v", keyed)
	}
	for i := range want {
		if keyed[i] != want[i] {
			t.Fatalf("keyed[%d] = %+v, want %+v", i, keyed[i], want[i])
		}
	}
}

// TestValidateSeatLabel_RefusesReservedWords: every crew-role name,
// "captain" and "system", in upper, mixed and padded case and as a
// substring, is refused. Mutation: compare without folding -> "CAPTAIN" is
// accepted -> red; drop the AllRoles loop -> "Reviewer" is accepted -> red.
func TestValidateSeatLabel_RefusesReservedWords(t *testing.T) {
	words := []string{"captain", "system"}
	for _, r := range crewmessage.AllRoles {
		words = append(words, string(r))
	}
	for _, w := range words {
		for _, label := range []string{
			strings.ToUpper(w),
			strings.ToUpper(w[:1]) + w[1:],
			"  " + w + "  ",
			"my" + strings.ToUpper(w[:1]) + w[1:] + "seat",
		} {
			in := actionInput()
			in.SeatLabel = label
			wantField(t, ValidateRaise(in), "seat_label", RuleReservedWord)
		}
	}
	// The accept arm: ADR-159's own examples, and the recorded spelling
	// residual ("first officer" and "First-Officer" are not the role name
	// "first_officer").
	for _, label := range []string{"coordinator", "C10 first officer", "First-Officer", "design session 2"} {
		in := actionInput()
		in.SeatLabel = label
		if err := ValidateRaise(in); err != nil {
			t.Fatalf("seat_label %q refused: %v", label, err)
		}
	}
}

// TestParseRaise_ReferenceGrammar: every reference grammar branch. Mutation:
// replace one branch's check with ok=true (or delete the not_allowed /
// required arm); that branch's rows are accepted -> red.
func TestParseRaise_ReferenceGrammar(t *testing.T) {
	block := func(kind BlockKind, ref string) *RaiseInput {
		in := actionInput()
		in.Blocks = []Block{{Kind: kind, Ref: ref}}
		return in
	}
	pred := func(p RetirePredicate) *RaiseInput {
		in := actionInput()
		in.RetireWhen = []RetirePredicate{p}
		return in
	}
	rows := []struct {
		name, field, rule string
		in                *RaiseInput
	}{
		{"run ref not a uuid", "blocks[0].ref", RuleGrammar, block(BlockRun, "not-a-uuid")},
		{"run ref braced uuid", "blocks[0].ref", RuleGrammar, block(BlockRun, "{"+testUUID+"}")},
		{"run ref unhyphenated uuid", "blocks[0].ref", RuleGrammar, block(BlockRun, strings.ReplaceAll(testUUID, "-", ""))},
		{"campaign ref a number", "blocks[0].ref", RuleGrammar, block(BlockCampaign, "123")},
		{"request ref bad letter", "blocks[0].ref", RuleGrammar, block(BlockRequest, "X7")},
		{"request ref zero", "blocks[0].ref", RuleGrammar, block(BlockRequest, "D0")},
		{"request ref leading zero", "blocks[0].ref", RuleGrammar, block(BlockRequest, "D07")},
		{"request ref no number", "blocks[0].ref", RuleGrammar, block(BlockRequest, "D")},
		{"request ref 19 digits", "blocks[0].ref", RuleGrammar, block(BlockRequest, "D1234567890123456789")},
		{"issue zero", "blocks[0].ref", RuleGrammar, block(BlockIssue, "0")},
		{"issue negative", "blocks[0].ref", RuleGrammar, block(BlockIssue, "-1")},
		{"pull request decimal", "blocks[0].ref", RuleGrammar, block(BlockPullRequest, "1.5")},
		{"pull request with hash", "blocks[0].ref", RuleGrammar, block(BlockPullRequest, "#5")},
		{"block kind outside the set", "blocks[0].kind", RuleUnknown, block("commit", "abc")},
		{"predicate outside the set", "retire_when[0].predicate", RuleUnknown, pred(RetirePredicate{Predicate: "issue_closed", Ref: "5"})},
		{"superseded is not settable", "retire_when[0].predicate", RuleUnknown, pred(RetirePredicate{Predicate: PredicateSuperseded, Ref: "D1"})},
		{"expires_at without at", "retire_when[0].at", RuleRequired, pred(RetirePredicate{Predicate: PredicateExpiresAt})},
		{"expires_at with ref", "retire_when[0].ref", RuleNotAllowed, pred(RetirePredicate{Predicate: PredicateExpiresAt, Ref: "D1", At: "2099-01-01T00:00:00Z"})},
		{"expires_at not RFC 3339", "retire_when[0].at", RuleGrammar, pred(RetirePredicate{Predicate: PredicateExpiresAt, At: "tomorrow"})},
		{"run_merged with at", "retire_when[0].at", RuleNotAllowed, pred(RetirePredicate{Predicate: PredicateRunMerged, Ref: testUUID, At: "2099-01-01T00:00:00Z"})},
		{"run_merged without ref", "retire_when[0].ref", RuleGrammar, pred(RetirePredicate{Predicate: PredicateRunMerged})},
		{"run_terminal not a uuid", "retire_when[0].ref", RuleGrammar, pred(RetirePredicate{Predicate: PredicateRunTerminal, Ref: "1"})},
		{"campaign_terminal not a uuid", "retire_when[0].ref", RuleGrammar, pred(RetirePredicate{Predicate: PredicateCampaignTerminal, Ref: "D1"})},
		{"request_closed not an id", "retire_when[0].ref", RuleGrammar, pred(RetirePredicate{Predicate: PredicateRequestClosed, Ref: testUUID})},
		{"supersedes not an id", "supersedes", RuleGrammar, func() *RaiseInput { in := actionInput(); in.Supersedes = "Q1"; return in }()},
		{"repository one segment", "repository", RuleGrammar, func() *RaiseInput { in := actionInput(); in.Repository = "fishhawk"; return in }()},
		{"repository with a space", "repository", RuleGrammar, func() *RaiseInput { in := actionInput(); in.Repository = "o/r r"; return in }()},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			_, err := ParseRaise(mustJSON(t, r.in))
			wantField(t, err, r.field, r.rule)
		})
	}
}

// TestParseRaise_CanonicalizesRequestRefs: "d7" is returned as "D7" in
// supersedes, a request block and request_closed. Mutation: canonicalize
// is a no-op -> the lower-case spelling survives -> red.
func TestParseRaise_CanonicalizesRequestRefs(t *testing.T) {
	in := actionInput()
	in.Supersedes = "a3"
	in.Blocks = []Block{{Kind: BlockRequest, Ref: "d7"}, {Kind: BlockIssue, Ref: "12"}}
	in.RetireWhen = []RetirePredicate{{Predicate: PredicateRequestClosed, Ref: "d8"}}
	got, err := ParseRaise(mustJSON(t, in))
	if err != nil {
		t.Fatal(err)
	}
	if got.Supersedes != "A3" || got.Blocks[0].Ref != "D7" || got.Blocks[1].Ref != "12" || got.RetireWhen[0].Ref != "D8" {
		t.Fatalf("not canonical: %+v", got)
	}
}

// TestValidateAnswer_Forms: D3's reply forms. Mutation per branch: drop the
// other-text requirement, the declined-reason requirement, the option-count
// bound, or the cross-kind word refusal; that row is accepted -> red.
func TestValidateAnswer_Forms(t *testing.T) {
	ok := []struct {
		kind  Kind
		n     int
		in    AnswerInput
		want  string
		state State
	}{
		{KindDecision, 2, AnswerInput{Choice: "a"}, "A", StateAnswered},
		{KindDecision, 2, AnswerInput{Choice: "B", Reason: "cheaper"}, "B", StateAnswered},
		{KindDecision, 6, AnswerInput{Choice: "f"}, "F", StateAnswered},
		{KindDecision, 2, AnswerInput{Choice: "OTHER", Text: "neither"}, ChoiceOther, StateAnswered},
		{KindAction, 0, AnswerInput{Choice: "Done"}, ChoiceDone, StateDone},
		{KindAction, 0, AnswerInput{Choice: "done", Reason: "restarted"}, ChoiceDone, StateDone},
		{KindAction, 0, AnswerInput{Choice: "DECLINED", Reason: "not now"}, ChoiceDeclined, StateDeclined},
	}
	for _, c := range ok {
		got, err := ValidateAnswer(c.kind, c.n, c.in)
		if err != nil {
			t.Fatalf("%v %+v refused: %v", c.kind, c.in, err)
		}
		if got.Choice != c.want || got.State(c.kind) != c.state {
			t.Fatalf("%v %+v -> %q %q, want %q %q", c.kind, c.in, got.Choice, got.State(c.kind), c.want, c.state)
		}
	}
	bad := []struct {
		name        string
		kind        Kind
		n           int
		in          AnswerInput
		field, rule string
	}{
		{"empty choice", KindDecision, 2, AnswerInput{}, "choice", RuleRequired},
		{"other without text", KindDecision, 2, AnswerInput{Choice: "other"}, "text", RuleRequired},
		{"other blank text", KindDecision, 2, AnswerInput{Choice: "other", Text: "  "}, "text", RuleRequired},
		{"key past the options", KindDecision, 2, AnswerInput{Choice: "C"}, "choice", RuleUnknown},
		{"two-letter key", KindDecision, 6, AnswerInput{Choice: "AB"}, "choice", RuleUnknown},
		{"done on a decision", KindDecision, 2, AnswerInput{Choice: "done"}, "choice", RuleUnknown},
		{"key with text", KindDecision, 2, AnswerInput{Choice: "A", Text: "x"}, "text", RuleNotAllowed},
		{"declined without reason", KindAction, 0, AnswerInput{Choice: "declined"}, "reason", RuleRequired},
		{"other on an action", KindAction, 0, AnswerInput{Choice: "other", Text: "x"}, "text", RuleNotAllowed},
		{"key on an action", KindAction, 0, AnswerInput{Choice: "A"}, "choice", RuleUnknown},
		{"unknown kind", "fyi", 0, AnswerInput{Choice: "done"}, "kind", RuleUnknown},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			_, err := ValidateAnswer(c.kind, c.n, c.in)
			wantField(t, err, c.field, c.rule)
		})
	}
}

// TestValidateClose_ReasonSetAndNote: a reason from the closed set and a
// required note. Mutation: accept any reason -> "spam" accepted -> red;
// make the note optional -> "" accepted -> red.
func TestValidateClose_ReasonSetAndNote(t *testing.T) {
	for _, r := range AllCloseReasons {
		if err := ValidateClose(r, "a short note"); err != nil {
			t.Fatalf("%s refused: %v", r, err)
		}
	}
	wantField(t, ValidateClose("", "n"), "reason", RuleRequired)
	wantField(t, ValidateClose("spam", "n"), "reason", RuleUnknown)
	wantField(t, ValidateClose(CloseMoot, ""), "note", RuleRequired)
	wantField(t, ValidateClose(CloseMoot, "   "), "note", RuleRequired)
}

// TestParseID: the ID grammar and its canonical rendering.
func TestParseID(t *testing.T) {
	for in, want := range map[string]ID{
		"D7": {KindDecision, 7}, "d7": {KindDecision, 7}, "A3": {KindAction, 3}, "a12": {KindAction, 12},
		"D999999999999999999": {KindDecision, 999999999999999999},
	} {
		got, err := ParseID(in)
		if err != nil || got != want {
			t.Fatalf("ParseID(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "D", "7", "X1", "D0", "D07", "D-1", "D+1", "D1x", " D1", "D1 ", "D1234567890123456789"} {
		if _, err := ParseID(in); !errors.Is(err, ErrInvalid) {
			t.Fatalf("ParseID(%q) err = %v, want ErrInvalid", in, err)
		}
	}
	id := ID{KindDecision, 7}
	if id.String() != "D7" || QualifiedRef(testRepo, id) != "kuhlman-labs/fishhawk D7" || (ID{KindAction, 3}).String() != "A3" {
		t.Fatalf("rendering: %s / %s", id, QualifiedRef(testRepo, id))
	}
	if KindDecision.Word() != "DECISION" || KindAction.Word() != "ACTION" || Kind("x").Letter() != "" {
		t.Fatal("kind words")
	}
}

// TestCode_MapsEverySentinel: each sentinel, bare or wrapped, has its own
// stable code.
func TestCode_MapsEverySentinel(t *testing.T) {
	for err, want := range map[error]string{
		ErrInvalid:           CodeInvalid,
		ErrIDNotSettable:     CodeIDNotSettable,
		ErrNotFound:          CodeNotFound,
		ErrClosed:            CodeClosed,
		ErrCapReached:        CodeCapReached,
		ErrTopicOpen:         CodeTopicOpen,
		ErrNotRaiser:         CodeNotRaiser,
		ErrPredicateMet:      CodePredicateMet,
		ErrReferenceNotFound: CodeReferenceNotFound,
		ErrDuplicateID:       CodeDuplicateID,
		ErrListTooBroad:      CodeListTooBroad,
	} {
		if got := Code(err); got != want {
			t.Fatalf("Code(%v) = %q, want %q", err, got, want)
		}
		if got := Code(fmt.Errorf("wrapped: %w", err)); got != want {
			t.Fatalf("Code(wrapped %v) = %q, want %q", err, got, want)
		}
	}
	if Code(nil) != "" || Code(errors.New("other")) != "" {
		t.Fatal("non-sentinel errors must map to no code")
	}
	dup := &FieldError{Field: "x", Rule: RuleDuplicateMember, Cause: ErrDuplicateMember}
	if Code(dup) != CodeInvalid || !errors.Is(dup, ErrDuplicateMember) {
		t.Fatal("a duplicate member is ErrInvalid and ErrDuplicateMember")
	}
	if strings.Contains((&FieldError{Field: "question", Rule: RuleBacktick}).Error(), "`") {
		t.Fatal("a field error must not echo the value")
	}
}

// TestState_Terminal: open is not terminal, the six others are, and an
// unknown state is neither valid nor terminal.
func TestState_Terminal(t *testing.T) {
	for _, s := range AllStates {
		if s.Terminal() != (s != StateOpen) || !s.Valid() {
			t.Fatalf("%s: Terminal = %v", s, s.Terminal())
		}
	}
	if State("closed").Terminal() || State("closed").Valid() {
		t.Fatal("unknown state")
	}
}

// TestLimits_ExpiresWithinHorizon: the horizon is inclusive. Mutation:
// return true -> the over-horizon row is admitted -> red.
func TestLimits_ExpiresWithinHorizon(t *testing.T) {
	l := DefaultLimits()
	now := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	if !l.ExpiresWithinHorizon(now.Add(l.ExpiresHorizon), now) {
		t.Fatal("at the horizon must be admitted")
	}
	if l.ExpiresWithinHorizon(now.Add(l.ExpiresHorizon+time.Second), now) {
		t.Fatal("one second past the horizon must be refused")
	}
}

// TestDefaultLimits pins the README's documented defaults.
func TestDefaultLimits(t *testing.T) {
	got := DefaultLimits()
	want := Limits{
		LineMax: 500, OptionLabelMax: 200, OptionsMax: 6, DetailMax: 4000, DetailLinesMax: 60,
		TopicMax: 64, SeatLabelMax: 40, ReasonMax: 500, BlocksMax: 16, RetireWhenMax: 8, Cap: 10,
		StaleAge: 7 * 24 * time.Hour, ExpiresHorizon: 30 * 24 * time.Hour, LedgerWindow: 5,
		WaitMax: 60 * time.Second, SweepInterval: 5 * time.Minute, RecheckTimeout: 5 * time.Second,
		SweepBatch: 200, HookTimeout: 2 * time.Second, ListScanMax: 2000, EscalationListMax: 2000,
	}
	if got != want {
		t.Fatalf("DefaultLimits() = %+v\nwant %+v (update README.md § Defaults with any change)", got, want)
	}
}

// TestListPageBounds pins the list route's page bounds (ADR-159 D5
// "Pagination is bounded"; README.md § Defaults).
func TestListPageBounds(t *testing.T) {
	if ListPageDefault != 50 || ListPageMax != 200 {
		t.Fatalf("ListPageDefault, ListPageMax = %d, %d, want 50, 200 (update README.md § Defaults with any change)", ListPageDefault, ListPageMax)
	}
	if ListPageDefault > ListPageMax {
		t.Fatal("the default page exceeds the maximum")
	}
}
