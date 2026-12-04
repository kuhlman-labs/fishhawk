package captainrequest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
)

// ParseRaise parses and validates a raise body under DefaultLimits. See
// Limits.ParseRaise.
func ParseRaise(data []byte) (*RaiseInput, error) { return DefaultLimits().ParseRaise(data) }

// ValidateRaise applies the D1 field rules under DefaultLimits. See
// Limits.ValidateRaise.
func ValidateRaise(in *RaiseInput) error { return DefaultLimits().ValidateRaise(in) }

// ValidateAnswer validates an answer under DefaultLimits. See
// Limits.ValidateAnswer.
func ValidateAnswer(kind Kind, optionCount int, in AnswerInput) (AnswerInput, error) {
	return DefaultLimits().ValidateAnswer(kind, optionCount, in)
}

// ValidateClose validates a withdrawal or dismissal under DefaultLimits. See
// Limits.ValidateClose.
func ValidateClose(reason CloseReason, note string) error {
	return DefaultLimits().ValidateClose(reason, note)
}

// ParseRaise parses a raw raise body and returns the validated input. The
// steps run in this order, and each refusal is final:
//
//  1. the raw bytes must be valid UTF-8 (ErrInvalid). encoding/json would
//     otherwise replace an invalid byte with U+FFFD and the text rules would
//     never see it (approval condition C4);
//  2. a token walk refuses a repeated member name at any depth
//     (ErrDuplicateMember, wrapped in ErrInvalid): a struct decode keeps the
//     last value while other readers keep the first, so the validated
//     document must have one interpretation. The walk compares names
//     EXACTLY against the names declared at that level (raiseShape) and
//     records any other name as unknown: encoding/json matches field names
//     case-insensitively, so "Question" beside "question" would otherwise
//     pass this step, the presence check and the id probe, and decode
//     last-wins;
//  3. a root member whose name case-folds to "id" is ErrIDNotSettable: the
//     server assigns IDs (D1);
//  4. a null or empty-string member anywhere is ErrInvalid: the typed decode
//     reads both as absent, and the canonical schema refuses both;
//  5. a member name the walk recorded as undeclared is ErrInvalid
//     (RuleMalformed), as the canonical schema's additionalProperties:false
//     refuses it;
//  6. a member the request's kind forbids is ErrInvalid by PRESENCE, so an
//     empty array is refused too (a decision names no step or command; an
//     action names no question or options). Step 5 has refused every
//     non-exact name, so the presence check's exact lookup sees them all;
//  7. a strict decode refuses unknown members as a backstop (the root decode
//     after step 2 has already refused data after the object);
//  8. ValidateRaise applies the field rules.
//
// A FieldError's Field is built only from declared member names and array
// indices, never from a raw member name: a name is untrusted text.
//
// Request references and supersedes are returned in canonical form ("d7"
// becomes "D7"), so a later comparison sees one spelling.
func (l Limits) ParseRaise(data []byte) (*RaiseInput, error) {
	if !utf8.Valid(data) {
		return nil, &FieldError{Rule: RuleInvalidUTF8}
	}
	w := &memberWalk{}
	if err := w.run(data); err != nil {
		return nil, err
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil || root == nil {
		return nil, &FieldError{Rule: RuleMalformed, Cause: err}
	}
	for name := range root {
		if strings.EqualFold(name, "id") {
			return nil, fmt.Errorf("%w: the server assigns a request's id", ErrIDNotSettable)
		}
	}
	if w.empty != nil {
		return nil, w.empty
	}
	if w.unknown != nil {
		return nil, w.unknown
	}
	if err := checkKindPresence(root); err != nil {
		return nil, err
	}
	in, err := decodeStrict(data)
	if err != nil {
		return nil, err
	}
	if err := l.ValidateRaise(in); err != nil {
		return nil, err
	}
	canonicalize(in)
	return in, nil
}

// decodeStrict decodes one RaiseInput, refusing unknown members at every
// level. It is a backstop: the walk has already refused every undeclared
// name, including a case variant DisallowUnknownFields would admit. Data
// after the object never reaches it: the root decode in ParseRaise
// (json.Unmarshal) refuses it first.
func decodeStrict(data []byte) (*RaiseInput, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var in RaiseInput
	if err := dec.Decode(&in); err != nil {
		return nil, &FieldError{Rule: RuleMalformed, Cause: err}
	}
	return &in, nil
}

// kindForbidden lists, per kind, the root members whose presence the kind
// refuses.
var kindForbidden = map[Kind][]string{
	KindDecision: {"step", "command"},
	KindAction:   {"question", "options"},
}

// checkKindPresence refuses a cross-kind member by presence. An unknown or
// missing kind is left to ValidateRaise.
func checkKindPresence(root map[string]json.RawMessage) error {
	var kind Kind
	if raw, ok := root["kind"]; ok {
		if err := json.Unmarshal(raw, &kind); err != nil {
			return &FieldError{Field: "kind", Rule: RuleMalformed, Cause: err}
		}
	}
	for _, name := range kindForbidden[kind] {
		if _, ok := root[name]; ok {
			return &FieldError{Field: name, Rule: RuleNotAllowed}
		}
	}
	return nil
}

// canonicalize rewrites ID-valued fields to their canonical spelling. It runs
// only on a validated input, so every ParseID below succeeds.
func canonicalize(in *RaiseInput) {
	if in.Supersedes != "" {
		if id, err := ParseID(in.Supersedes); err == nil {
			in.Supersedes = id.String()
		}
	}
	for i := range in.Blocks {
		if in.Blocks[i].Kind == BlockRequest {
			if id, err := ParseID(in.Blocks[i].Ref); err == nil {
				in.Blocks[i].Ref = id.String()
			}
		}
	}
	for i := range in.RetireWhen {
		if in.RetireWhen[i].Predicate == PredicateRequestClosed {
			if id, err := ParseID(in.RetireWhen[i].Ref); err == nil {
				in.RetireWhen[i].Ref = id.String()
			}
		}
	}
}

// memberWalk is a token walk over the raw body. It returns a repeated member
// name at once and records the first null or empty-string member and the
// first undeclared member name, which ParseRaise reports after the id
// refusal so a body naming an id always reads as ErrIDNotSettable.
//
// A member name is declared only when it EXACTLY equals a name raiseShape
// declares at that level. An undeclared name never reaches a FieldError's
// Field: its value is skipped unwalked, so neither the duplicate nor the
// empty refusal can echo it.
//
// A malformed document is not the walk's verdict: it stops without one and
// the root decode on the next step reports it.
type memberWalk struct {
	empty   error
	unknown error
}

// shape is the member set the walk checks names against: an object's
// declared members, each with its value's shape, or an array's element
// shape. A nil shape declares nothing, so every member name under it is
// undeclared.
type shape struct {
	members map[string]*shape
	elem    *shape
}

func (s *shape) member(name string) (*shape, bool) {
	if s == nil {
		return nil, false
	}
	child, ok := s.members[name]
	return child, ok
}

func (s *shape) element() *shape {
	if s == nil {
		return nil
	}
	return s.elem
}

// raiseShape is RaiseInput's declared member set, derived from the same json
// tags decodeStrict decodes through, so the walk and the decode cannot drift.
var raiseShape = shapeOf(reflect.TypeOf(RaiseInput{}))

func shapeOf(t reflect.Type) *shape {
	switch t.Kind() {
	case reflect.Struct:
		s := &shape{members: make(map[string]*shape, t.NumField())}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if !f.IsExported() || name == "-" {
				continue
			}
			if name == "" {
				name = f.Name
			}
			s.members[name] = shapeOf(f.Type)
		}
		return s
	case reflect.Slice:
		return &shape{elem: shapeOf(t.Elem())}
	}
	return nil
}

// maxWalkDepth bounds the walk's recursion on untrusted input. The schema's
// deepest legal body nests three levels (root, array, element).
const maxWalkDepth = 64

var errWalkTooDeep = errors.New("captainrequest: document nested too deeply")

// errUnknownMember is the cause of an undeclared member name. It names no
// member: the name is untrusted text.
var errUnknownMember = errors.New("captainrequest: unknown field (member names must exactly match a declared name)")

func (w *memberWalk) run(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := w.value(dec, "", raiseShape, 0); err != nil {
		if errors.Is(err, ErrDuplicateMember) {
			return err
		}
		if errors.Is(err, errWalkTooDeep) {
			return &FieldError{Rule: RuleMalformed, Cause: err}
		}
	}
	return nil
}

func (w *memberWalk) value(dec *json.Decoder, path string, sh *shape, depth int) error {
	if depth > maxWalkDepth {
		return errWalkTooDeep
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			seen := make(map[string]bool)
			for dec.More() {
				nameTok, err := dec.Token()
				if err != nil {
					return err
				}
				name, ok := nameTok.(string)
				if !ok {
					return errors.New("captainrequest: non-string member name")
				}
				child, declared := sh.member(name)
				if !declared {
					w.recordUnknown()
					var skipped json.RawMessage
					if err := dec.Decode(&skipped); err != nil {
						return err
					}
					continue
				}
				field := joinPath(path, name)
				if seen[name] {
					return &FieldError{Field: field, Rule: RuleDuplicateMember, Cause: ErrDuplicateMember}
				}
				seen[name] = true
				if err := w.value(dec, field, child, depth+1); err != nil {
					return err
				}
			}
		case '[':
			elem := sh.element()
			for i := 0; dec.More(); i++ {
				if err := w.value(dec, fmt.Sprintf("%s[%d]", path, i), elem, depth+1); err != nil {
					return err
				}
			}
		}
		_, err := dec.Token() // the closing delimiter
		return err
	case nil:
		w.recordEmpty(path)
	case string:
		if t == "" {
			w.recordEmpty(path)
		}
	}
	return nil
}

func (w *memberWalk) recordEmpty(path string) {
	if w.empty == nil {
		w.empty = &FieldError{Field: path, Rule: RuleEmpty}
	}
}

func (w *memberWalk) recordUnknown() {
	if w.unknown == nil {
		w.unknown = &FieldError{Rule: RuleMalformed, Cause: errUnknownMember}
	}
}

func joinPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "." + name
}

// repositoryPattern is crew-message-v1's anchor.repository grammar: two or
// more "/"-separated segments of [A-Za-z0-9._-], 3 to 255 bytes.
var repositoryPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)+$`)

// uuidPattern is the canonical hyphenated UUID, the JSON Schema "uuid"
// format. uuid.Parse also admits braces, a urn prefix and no hyphens, so the
// grammar is pinned here instead.
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ValidateRaise applies the D1 field rules to a decoded body: kind and
// cross-kind fields, required fields, the text rules, the bounds (in runes),
// the option rules, the seat_label reserved words and the reference grammar.
// It is pure: references are resolved, and the expires_at horizon and the
// store-owned predicates are checked, by the raise in its transaction.
func (l Limits) ValidateRaise(in *RaiseInput) error {
	if in == nil {
		return &FieldError{Rule: RuleRequired}
	}
	if !in.Kind.Valid() {
		if in.Kind == "" {
			return &FieldError{Field: "kind", Rule: RuleRequired}
		}
		return &FieldError{Field: "kind", Rule: RuleUnknown}
	}
	if in.Repository == "" {
		return &FieldError{Field: "repository", Rule: RuleRequired}
	}
	if len(in.Repository) < 3 || len(in.Repository) > repositoryMax || !repositoryPattern.MatchString(in.Repository) {
		return &FieldError{Field: "repository", Rule: RuleGrammar}
	}

	switch in.Kind {
	case KindDecision:
		if in.Step != "" {
			return &FieldError{Field: "step", Rule: RuleNotAllowed}
		}
		if in.Command != "" {
			return &FieldError{Field: "command", Rule: RuleNotAllowed}
		}
		if err := requiredLine("question", in.Question, l.LineMax); err != nil {
			return err
		}
		if err := l.validateOptions(in.Options); err != nil {
			return err
		}
	case KindAction:
		if in.Question != "" {
			return &FieldError{Field: "question", Rule: RuleNotAllowed}
		}
		if len(in.Options) > 0 {
			return &FieldError{Field: "options", Rule: RuleNotAllowed}
		}
		if err := requiredLine("step", in.Step, l.LineMax); err != nil {
			return err
		}
		if err := optionalLine("command", in.Command, l.LineMax); err != nil {
			return err
		}
		if hasDelimiterRun(in.Command) {
			return &FieldError{Field: "command", Rule: RuleDelimiterRun}
		}
	}

	if in.Detail != "" {
		if err := checkText("detail", in.Detail, true); err != nil {
			return err
		}
		if utf8.RuneCountInString(in.Detail) > l.DetailMax {
			return &FieldError{Field: "detail", Rule: RuleTooLong}
		}
		if strings.Count(in.Detail, "\n")+1 > l.DetailLinesMax {
			return &FieldError{Field: "detail", Rule: RuleTooManyLines}
		}
	}
	if err := l.validateBlocks(in.Blocks); err != nil {
		return err
	}
	if err := l.validateRetireWhen(in.RetireWhen); err != nil {
		return err
	}
	if err := optionalLine("topic", in.Topic, l.TopicMax); err != nil {
		return err
	}
	if in.Supersedes != "" {
		if _, err := ParseID(in.Supersedes); err != nil {
			return &FieldError{Field: "supersedes", Rule: RuleGrammar}
		}
	}
	return l.validateSeatLabel(in.SeatLabel)
}

func (l Limits) validateOptions(opts []Option) error {
	if len(opts) < minOptions {
		return &FieldError{Field: "options", Rule: RuleTooFew}
	}
	if len(opts) > l.OptionsMax {
		return &FieldError{Field: "options", Rule: RuleTooMany}
	}
	recommended := 0
	for i, o := range opts {
		if err := requiredLine(fmt.Sprintf("options[%d].label", i), o.Label, l.OptionLabelMax); err != nil {
			return err
		}
		if o.Recommended {
			recommended++
		}
	}
	if recommended != 1 {
		return &FieldError{Field: "options", Rule: RuleRecommended}
	}
	return nil
}

func (l Limits) validateBlocks(blocks []Block) error {
	if len(blocks) > l.BlocksMax {
		return &FieldError{Field: "blocks", Rule: RuleTooMany}
	}
	for i, b := range blocks {
		field := fmt.Sprintf("blocks[%d]", i)
		if err := checkText(field+".ref", b.Ref, false); err != nil {
			return err
		}
		var ok bool
		switch b.Kind {
		case BlockRun, BlockCampaign:
			ok = uuidPattern.MatchString(b.Ref)
		case BlockRequest:
			_, err := ParseID(b.Ref)
			ok = err == nil
		case BlockIssue, BlockPullRequest:
			_, ok = parsePositiveDecimal(b.Ref)
		default:
			return &FieldError{Field: field + ".kind", Rule: RuleUnknown}
		}
		if !ok {
			return &FieldError{Field: field + ".ref", Rule: RuleGrammar}
		}
	}
	return nil
}

func (l Limits) validateRetireWhen(preds []RetirePredicate) error {
	if len(preds) > l.RetireWhenMax {
		return &FieldError{Field: "retire_when", Rule: RuleTooMany}
	}
	for i, p := range preds {
		field := fmt.Sprintf("retire_when[%d]", i)
		if p.Predicate == PredicateExpiresAt {
			if p.Ref != "" {
				return &FieldError{Field: field + ".ref", Rule: RuleNotAllowed}
			}
			if p.At == "" {
				return &FieldError{Field: field + ".at", Rule: RuleRequired}
			}
			if _, err := p.AtTime(); err != nil {
				return &FieldError{Field: field + ".at", Rule: RuleGrammar}
			}
			continue
		}
		if p.At != "" {
			return &FieldError{Field: field + ".at", Rule: RuleNotAllowed}
		}
		if err := checkText(field+".ref", p.Ref, false); err != nil {
			return err
		}
		var ok bool
		switch p.Predicate {
		case PredicateRunMerged, PredicateRunTerminal, PredicateCampaignTerminal:
			ok = uuidPattern.MatchString(p.Ref)
		case PredicateRequestClosed:
			_, err := ParseID(p.Ref)
			ok = err == nil
		default:
			// PredicateSuperseded is server-recorded, never raiser-settable.
			return &FieldError{Field: field + ".predicate", Rule: RuleUnknown}
		}
		if !ok {
			return &FieldError{Field: field + ".ref", Rule: RuleGrammar}
		}
	}
	return nil
}

// seatLabelReserved is the reserved-word list beyond the crew roles.
var seatLabelReserved = []string{"captain", "system"}

// validateSeatLabel bounds and text-checks the label, then refuses one that
// CONTAINS a crew-role name, "captain" or "system", compared case-folded on
// the trimmed label (ADR-159 D1). Containment is literal: "first officer"
// and "First-Officer" pass, because the role name is "first_officer", and
// ADR-159 D6's golden example admits "C10 first officer". Homoglyphs (a
// Cyrillic "а") also pass. Both residuals are accepted: the label is
// displayed as self-declared and confers nothing.
func (l Limits) validateSeatLabel(label string) error {
	if err := optionalLine("seat_label", label, l.SeatLabelMax); err != nil {
		return err
	}
	trimmed := []rune(strings.TrimSpace(label))
	words := make([]string, 0, len(crewmessage.AllRoles)+len(seatLabelReserved))
	for _, r := range crewmessage.AllRoles {
		words = append(words, string(r))
	}
	words = append(words, seatLabelReserved...)
	for _, word := range words {
		if containsFold(trimmed, word) {
			return &FieldError{Field: "seat_label", Rule: RuleReservedWord}
		}
	}
	return nil
}

// containsFold reports whether word occurs in s under Unicode simple case
// folding, by a sliding window of word's rune length.
func containsFold(s []rune, word string) bool {
	n := utf8.RuneCountInString(word)
	for i := 0; i+n <= len(s); i++ {
		if strings.EqualFold(string(s[i:i+n]), word) {
			return true
		}
	}
	return false
}

// ValidateAnswer validates an answer against the request's kind and option
// count (ADR-159 D3) and returns it normalized: an option key upper-cased,
// a word choice lower-cased. Keys are case-insensitive.
func (l Limits) ValidateAnswer(kind Kind, optionCount int, in AnswerInput) (AnswerInput, error) {
	choice := strings.TrimSpace(in.Choice)
	if choice == "" {
		return AnswerInput{}, &FieldError{Field: "choice", Rule: RuleRequired}
	}
	out := AnswerInput{Text: in.Text, Reason: in.Reason}
	switch kind {
	case KindDecision:
		switch {
		case strings.EqualFold(choice, ChoiceOther):
			out.Choice = ChoiceOther
			if err := requiredLine("text", in.Text, l.ReasonMax); err != nil {
				return AnswerInput{}, err
			}
		case isOptionKey(choice, optionCount):
			out.Choice = strings.ToUpper(choice)
			if in.Text != "" {
				return AnswerInput{}, &FieldError{Field: "text", Rule: RuleNotAllowed}
			}
		default:
			return AnswerInput{}, &FieldError{Field: "choice", Rule: RuleUnknown}
		}
		if err := optionalLine("reason", in.Reason, l.ReasonMax); err != nil {
			return AnswerInput{}, err
		}
	case KindAction:
		if in.Text != "" {
			return AnswerInput{}, &FieldError{Field: "text", Rule: RuleNotAllowed}
		}
		switch {
		case strings.EqualFold(choice, ChoiceDone):
			out.Choice = ChoiceDone
			if err := optionalLine("reason", in.Reason, l.ReasonMax); err != nil {
				return AnswerInput{}, err
			}
		case strings.EqualFold(choice, ChoiceDeclined):
			out.Choice = ChoiceDeclined
			if err := requiredLine("reason", in.Reason, l.ReasonMax); err != nil {
				return AnswerInput{}, err
			}
		default:
			return AnswerInput{}, &FieldError{Field: "choice", Rule: RuleUnknown}
		}
	default:
		return AnswerInput{}, &FieldError{Field: "kind", Rule: RuleUnknown}
	}
	return out, nil
}

// isOptionKey reports whether choice is one letter naming one of the first
// optionCount options, in either case.
func isOptionKey(choice string, optionCount int) bool {
	if len(choice) != 1 {
		return false
	}
	c := unicode.ToUpper(rune(choice[0]))
	return c >= 'A' && int(c-'A') < optionCount
}

// ValidateClose validates a withdrawal or dismissal (ADR-159 D4): a reason
// from the closed set and a required short note under the text rules.
func (l Limits) ValidateClose(reason CloseReason, note string) error {
	known := false
	for _, r := range AllCloseReasons {
		if reason == r {
			known = true
			break
		}
	}
	if !known {
		if reason == "" {
			return &FieldError{Field: "reason", Rule: RuleRequired}
		}
		return &FieldError{Field: "reason", Rule: RuleUnknown}
	}
	return requiredLine("note", note, l.ReasonMax)
}

// requiredLine checks a required single-line field: non-blank after
// trimming, the text rules, and the rune bound.
func requiredLine(field, s string, max int) error {
	if strings.TrimSpace(s) == "" {
		return &FieldError{Field: field, Rule: RuleRequired}
	}
	return optionalLine(field, s, max)
}

// optionalLine checks an optional single-line field: "" passes; anything
// else meets the text rules and the rune bound.
func optionalLine(field, s string, max int) error {
	if s == "" {
		return nil
	}
	if err := checkText(field, s, false); err != nil {
		return err
	}
	if utf8.RuneCountInString(s) > max {
		return &FieldError{Field: field, Rule: RuleTooLong}
	}
	return nil
}

// checkText applies the ADR-159 D1 text rules. It refuses invalid UTF-8,
// line breaks (\n, \r, U+0085, U+2028, U+2029; allowNewline admits \n only,
// for detail), every other Unicode Cc control character (tab included), the
// backtick, every Unicode Cf format character (the bidirectional controls and
// the zero-width characters among them) and the reserved glyphs U+2691 (the flag)
// and U+25B6 (the play sign). Line breaks are tested before Cc so a newline reports its
// own rule rather than "control".
func checkText(field, s string, allowNewline bool) error {
	if !utf8.ValidString(s) {
		return &FieldError{Field: field, Rule: RuleInvalidUTF8}
	}
	for _, r := range s {
		switch {
		case r == '\n' && allowNewline:
			continue
		case isLineBreak(r):
			return &FieldError{Field: field, Rule: RuleLineBreak}
		case unicode.Is(unicode.Cc, r):
			return &FieldError{Field: field, Rule: RuleControl}
		case r == '`':
			return &FieldError{Field: field, Rule: RuleBacktick}
		case unicode.Is(unicode.Cf, r):
			return &FieldError{Field: field, Rule: RuleFormat}
		case r == '\u2691' || r == '\u25b6':
			return &FieldError{Field: field, Rule: RuleReservedGlyph}
		}
	}
	return nil
}

// RuleDelimiterRun is a command carrying a run of three or more '<' or three
// or more '>'. It is derived from ADR-159 D6 ("the command code span carries
// its bytes unchanged"), as the backtick rule is: the CAPTAIN REQUEST envelope
// neutralizes every such run, so a command carrying one would reach the
// captain altered. It applies to command only; every other text field keeps
// D1's rules and is delimiter-neutralized inside the envelope instead.
const RuleDelimiterRun = "delimiter_run"

// hasDelimiterRun reports whether s carries three or more consecutive '<' or
// three or more consecutive '>'. A heredoc (<<) and an append (>>) pass.
func hasDelimiterRun(s string) bool {
	return strings.Contains(s, "<<<") || strings.Contains(s, ">>>")
}

func isLineBreak(r rune) bool {
	return r == '\n' || r == '\r' || r == '\u0085' || r == '\u2028' || r == '\u2029'
}

// ExpiresWithinHorizon reports whether at lies no further than the
// ExpiresHorizon past now. The raise checks it in its transaction, with the
// Desk's clock; a time past the horizon is ErrInvalid there.
func (l Limits) ExpiresWithinHorizon(at, now time.Time) bool {
	return !at.After(now.Add(l.ExpiresHorizon))
}
