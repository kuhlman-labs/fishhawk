// Package captainrequest is the chain-authoritative store for ADR-159
// captain requests: typed asks (a decision or an action) addressed to a
// repository's captain, with a server-assigned ID, a state, typed blockers,
// retirement predicates and one reply.
//
// This file holds the record types, the sentinel errors and their stable wire
// codes, and the default bounds (Limits). validate.go holds the D1 body and
// text rules. The chain layer, the derived projection, the Desk and the raise
// are sibling files; README.md is the package contract and indexes them.
//
// Nothing in this package authorizes anything. An answer is an instruction to
// the raiser within the raiser's existing authority (ADR-159 D3), and the
// request schema declares no authority vocabulary (schema_test.go pins it).
package captainrequest

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Kind is a request kind (ADR-159 D1). The set is closed.
type Kind string

// The two kinds. An FYI is not a request and has no kind.
const (
	// KindDecision asks the captain to choose among options.
	KindDecision Kind = "decision"
	// KindAction asks the captain to do something outside Fishhawk.
	KindAction Kind = "action"
)

// Valid reports whether k is one of the two kinds.
func (k Kind) Valid() bool { return k == KindDecision || k == KindAction }

// Letter is the ID prefix for the kind: "D" for a decision, "A" for an
// action, and "" for an unknown kind.
func (k Kind) Letter() string {
	switch k {
	case KindDecision:
		return "D"
	case KindAction:
		return "A"
	}
	return ""
}

// Word is the kind word every display of an ID carries (ADR-159 D1: an ID is
// always displayed with its kind word, because D<n> and A<n> also read as ADR
// decision and amendment labels).
func (k Kind) Word() string { return strings.ToUpper(string(k)) }

// ID is a server-assigned request identifier: one counter per account and
// kind, never reused (ADR-159 D1).
type ID struct {
	Kind   Kind
	Number int64
}

// String renders the canonical form, e.g. "D7" or "A3".
func (id ID) String() string { return id.Kind.Letter() + strconv.FormatInt(id.Number, 10) }

// maxIDDigits bounds the decimal part of an ID or a numeric reference. 18
// digits always fit an int64, and it is the bound the chain layer's numeric
// MAX guard uses (^[1-9][0-9]{0,17}$), so every number this package admits is
// one that guard reads.
const maxIDDigits = 18

// ParseID parses an ID. The letter is case-insensitive ("d7" is D7); the
// number is a positive decimal with no sign, no leading zero and at most 18
// digits. Anything else is ErrInvalid.
func ParseID(s string) (ID, error) {
	if len(s) < 2 {
		return ID{}, &FieldError{Field: "id", Rule: RuleGrammar}
	}
	var kind Kind
	switch s[0] {
	case 'D', 'd':
		kind = KindDecision
	case 'A', 'a':
		kind = KindAction
	default:
		return ID{}, &FieldError{Field: "id", Rule: RuleGrammar}
	}
	n, ok := parsePositiveDecimal(s[1:])
	if !ok {
		return ID{}, &FieldError{Field: "id", Rule: RuleGrammar}
	}
	return ID{Kind: kind, Number: n}, nil
}

// parsePositiveDecimal parses ^[1-9][0-9]{0,17}$ into an int64.
func parsePositiveDecimal(s string) (int64, bool) {
	if s == "" || len(s) > maxIDDigits || s[0] < '1' || s[0] > '9' {
		return 0, false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

// QualifiedRef is the repository-qualified reference an agent passes instead
// of request text (ADR-159 D6), e.g. "kuhlman-labs/fishhawk D7".
func QualifiedRef(repository string, id ID) string { return repository + " " + id.String() }

// State is a request state. open moves to exactly one terminal state, and a
// terminal request never reopens (ADR-159 D1).
type State string

// The seven states.
const (
	StateOpen      State = "open"
	StateAnswered  State = "answered"  // decision answered
	StateDone      State = "done"      // action answered done
	StateDeclined  State = "declined"  // action answered declined
	StateWithdrawn State = "withdrawn" // closed by the raiser
	StateDismissed State = "dismissed" // closed by a human (D4)
	StateRetired   State = "retired"   // a predicate fired, or superseded
)

// AllStates is the closed state set, open first.
var AllStates = []State{StateOpen, StateAnswered, StateDone, StateDeclined, StateWithdrawn, StateDismissed, StateRetired}

// Valid reports whether s is one of the seven states.
func (s State) Valid() bool {
	for _, v := range AllStates {
		if s == v {
			return true
		}
	}
	return false
}

// Terminal reports whether s is a terminal state. An unknown state is not
// terminal.
func (s State) Terminal() bool { return s != StateOpen && s.Valid() }

// Option is one decision option as the raiser supplies it. The key (A, B, …)
// is server-assigned in order, so a body-supplied key is an unknown field.
type Option struct {
	Label       string `json:"label"`
	Recommended bool   `json:"recommended,omitempty"`
}

// KeyedOption is an option with its server-assigned key.
type KeyedOption struct {
	Key         string
	Label       string
	Recommended bool
}

// OptionKey returns the key of the option at index i: "A" for 0, "B" for 1.
// The option bound keeps i well inside the alphabet.
func OptionKey(i int) string { return string(rune('A' + i)) }

// BlockKind is a typed block reference kind (ADR-159 D1). The set is closed.
type BlockKind string

// The five block kinds. run, campaign and request must resolve in the
// request's account and repository; issue and pull_request are numbers in
// that repository, kept as display references.
const (
	BlockRun         BlockKind = "run"
	BlockCampaign    BlockKind = "campaign"
	BlockRequest     BlockKind = "request"
	BlockIssue       BlockKind = "issue"
	BlockPullRequest BlockKind = "pull_request"
)

// Block is one typed reference to the work a request blocks. A block never
// changes a request's state (ADR-159 D4).
type Block struct {
	Kind BlockKind `json:"kind"`
	Ref  string    `json:"ref"`
}

// Predicate is a retirement predicate (ADR-159 D4). The set is closed.
type Predicate string

// The five predicates. PredicateSuperseded is not raiser-settable: it is the
// predicate a supersession records on the retired request.
const (
	PredicateRunMerged        Predicate = "run_merged"
	PredicateRunTerminal      Predicate = "run_terminal"
	PredicateCampaignTerminal Predicate = "campaign_terminal"
	PredicateRequestClosed    Predicate = "request_closed"
	PredicateExpiresAt        Predicate = "expires_at"

	// PredicateSuperseded is recorded on a request retired by a superseding
	// raise. It is never accepted in retire_when.
	PredicateSuperseded Predicate = "superseded"
)

// RetirePredicate is one retire_when entry. expires_at carries At (RFC 3339)
// and no Ref; every other predicate carries Ref and no At.
type RetirePredicate struct {
	Predicate Predicate `json:"predicate"`
	Ref       string    `json:"ref,omitempty"`
	At        string    `json:"at,omitempty"`
}

// AtTime parses At as RFC 3339. It is meaningful only for expires_at.
func (p RetirePredicate) AtTime() (time.Time, error) { return time.Parse(time.RFC3339, p.At) }

// RaiseInput is the raiser-supplied body (docs/spec/captain-request-v1).
// Server-derived fields (id, raised_by, raised_at, state, the answer) are not
// members: a body naming "id" is ErrIDNotSettable, and any other unknown
// member is ErrInvalid.
type RaiseInput struct {
	Kind       Kind              `json:"kind"`
	Repository string            `json:"repository"`
	Question   string            `json:"question,omitempty"`
	Step       string            `json:"step,omitempty"`
	Options    []Option          `json:"options,omitempty"`
	Command    string            `json:"command,omitempty"`
	Detail     string            `json:"detail,omitempty"`
	Blocks     []Block           `json:"blocks,omitempty"`
	RetireWhen []RetirePredicate `json:"retire_when,omitempty"`
	Topic      string            `json:"topic,omitempty"`
	Supersedes string            `json:"supersedes,omitempty"`
	SeatLabel  string            `json:"seat_label,omitempty"`
}

// KeyedOptions returns the options with their server-assigned keys, A, B, …
// in body order.
func (in *RaiseInput) KeyedOptions() []KeyedOption {
	out := make([]KeyedOption, len(in.Options))
	for i, o := range in.Options {
		out[i] = KeyedOption{Key: OptionKey(i), Label: o.Label, Recommended: o.Recommended}
	}
	return out
}

// Answer choices that are words rather than option keys. ValidateAnswer
// normalizes a choice to these spellings, or to an upper-case option key.
const (
	ChoiceOther    = "other"
	ChoiceDone     = "done"
	ChoiceDeclined = "declined"
)

// AnswerInput is one reply (ADR-159 D3). A decision takes an option key, or
// "other" with Text, plus an optional Reason. An action takes "done" with an
// optional Reason, or "declined" with a required Reason.
type AnswerInput struct {
	Choice string `json:"choice"`
	Text   string `json:"text,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// State returns the terminal state a validated answer moves the request to.
func (a AnswerInput) State(kind Kind) State {
	if kind == KindDecision {
		return StateAnswered
	}
	if a.Choice == ChoiceDeclined {
		return StateDeclined
	}
	return StateDone
}

// CloseReason is a withdrawal or dismissal reason (ADR-159 D4). The set is
// closed.
type CloseReason string

// The four close reasons.
const (
	CloseMoot              CloseReason = "moot"
	CloseDuplicate         CloseReason = "duplicate"
	CloseAnsweredElsewhere CloseReason = "answered_elsewhere"
	CloseMisaddressed      CloseReason = "misaddressed"
)

// AllCloseReasons is the closed reason set.
var AllCloseReasons = []CloseReason{CloseMoot, CloseDuplicate, CloseAnsweredElsewhere, CloseMisaddressed}

// Sentinel errors. Each maps to one stable wire code through Code; callers
// assert identity with errors.Is, never a message substring.
var (
	// ErrInvalid is a body or field that breaks a D1 rule. The concrete error
	// is a *FieldError naming the field and the rule, never the value.
	ErrInvalid = errors.New("captainrequest: invalid request")
	// ErrIDNotSettable is a raise body naming an "id": the server assigns it.
	ErrIDNotSettable = errors.New("captainrequest: id is server-assigned")
	// ErrDuplicateMember is a body that repeats an object member name. It is
	// always wrapped in a *FieldError, so it is also ErrInvalid.
	ErrDuplicateMember = errors.New("captainrequest: object repeats a member name")
	// ErrNotFound is an unknown ID, or an ID whose repository differs from the
	// qualifier: the same refusal for both (ADR-159 D5).
	ErrNotFound = errors.New("captainrequest: request not found")
	// ErrClosed is an operation on a request that is no longer open.
	ErrClosed = errors.New("captainrequest: request is closed")
	// ErrCapReached is a raise past the per-subject open bound (ADR-159 D2).
	ErrCapReached = errors.New("captainrequest: open request cap reached")
	// ErrTopicOpen is a raise whose topic matches an open request's, without
	// superseding it (ADR-159 D4).
	ErrTopicOpen = errors.New("captainrequest: an open request has this topic")
	// ErrNotRaiser is a withdrawal or supersession by another subject.
	ErrNotRaiser = errors.New("captainrequest: not the raising subject")
	// ErrPredicateMet is a raise whose retirement predicate already holds.
	ErrPredicateMet = errors.New("captainrequest: retirement predicate already met")
	// ErrReferenceNotFound is a run, campaign or request reference that does
	// not resolve in the request's account and repository.
	ErrReferenceNotFound = errors.New("captainrequest: reference not found")
	// ErrDuplicateID is two raised entries with one (account, kind, number).
	// Only a rebuild returns it.
	ErrDuplicateID = errors.New("captainrequest: duplicate request id on the chain")
	// ErrListTooBroad is a list whose visible, state-matching requests exceed
	// Limits.ListScanMax. The caller narrows by repository, kind, raiser or
	// state (README.md § Listing).
	ErrListTooBroad = errors.New("captainrequest: list matches too many requests")
)

// The stable wire codes, one per sentinel.
const (
	CodeInvalid           = "captain_request_invalid"
	CodeIDNotSettable     = "captain_request_id_not_settable"
	CodeNotFound          = "captain_request_not_found"
	CodeClosed            = "captain_request_closed"
	CodeCapReached        = "captain_request_cap_reached"
	CodeTopicOpen         = "captain_request_topic_open"
	CodeNotRaiser         = "captain_request_not_raiser"
	CodePredicateMet      = "captain_request_predicate_met"
	CodeReferenceNotFound = "captain_request_reference_not_found"
	CodeDuplicateID       = "captain_request_duplicate_id"
	CodeListTooBroad      = "captain_request_list_too_broad"
)

// codes maps each sentinel to its wire code. No sentinel wraps another, so at
// most one matches; ErrDuplicateMember has no code of its own because it only
// ever travels inside a *FieldError, which is ErrInvalid.
var codes = []struct {
	err  error
	code string
}{
	{ErrIDNotSettable, CodeIDNotSettable},
	{ErrInvalid, CodeInvalid},
	{ErrNotFound, CodeNotFound},
	{ErrClosed, CodeClosed},
	{ErrCapReached, CodeCapReached},
	{ErrTopicOpen, CodeTopicOpen},
	{ErrNotRaiser, CodeNotRaiser},
	{ErrPredicateMet, CodePredicateMet},
	{ErrReferenceNotFound, CodeReferenceNotFound},
	{ErrDuplicateID, CodeDuplicateID},
	{ErrListTooBroad, CodeListTooBroad},
}

// Code returns the stable wire code for err, or "" when err is nil or carries
// no sentinel of this package.
func Code(err error) string {
	if err == nil {
		return ""
	}
	for _, c := range codes {
		if errors.Is(err, c.err) {
			return c.code
		}
	}
	return ""
}

// Field-error rules. A rule names the class of the violation; the message
// never echoes the offending value, because it is untrusted text.
const (
	RuleRequired        = "required"         // missing or blank after trimming
	RuleNotAllowed      = "not_allowed"      // present on a kind or form that forbids it
	RuleUnknown         = "unknown"          // not in a closed set
	RuleTooLong         = "too_long"         // over a rune bound
	RuleTooManyLines    = "too_many_lines"   // detail over its line bound
	RuleTooFew          = "too_few"          // under an item bound
	RuleTooMany         = "too_many"         // over an item bound
	RuleGrammar         = "grammar"          // fails the field's reference grammar
	RuleRecommended     = "recommended"      // not exactly one recommended option
	RuleReservedWord    = "reserved_word"    // seat_label contains a reserved word
	RuleInvalidUTF8     = "invalid_utf8"     // not valid UTF-8
	RuleControl         = "control"          // a Unicode Cc control character
	RuleLineBreak       = "line_break"       // \n, \r, U+0085, U+2028 or U+2029
	RuleBacktick        = "backtick"         // U+0060
	RuleFormat          = "format"           // a Unicode Cf format character
	RuleReservedGlyph   = "reserved_glyph"   // U+2691 or U+25B6
	RuleDuplicateMember = "duplicate_member" // an object repeats a member name
	RuleEmpty           = "empty"            // a present member is null or ""
	RuleMalformed       = "malformed"        // not one JSON object of the body's shape
)

// FieldError is the concrete ErrInvalid: the offending field (a JSON path
// such as "options[1].label") and the rule it broke.
type FieldError struct {
	Field string
	Rule  string
	// Cause is an optional second sentinel (ErrDuplicateMember) or decode
	// error the field error wraps.
	Cause error
}

func (e *FieldError) Error() string {
	if e.Field == "" {
		return fmt.Sprintf("captain request invalid: %s", e.Rule)
	}
	return fmt.Sprintf("captain request invalid: %s: %s", e.Field, e.Rule)
}

// Unwrap makes every FieldError ErrInvalid, plus its Cause.
func (e *FieldError) Unwrap() []error {
	if e.Cause != nil {
		return []error{ErrInvalid, e.Cause}
	}
	return []error{ErrInvalid}
}

// Limits holds the numeric defaults ADR-159 delegates to this package's
// README (D1 "the bounds are defaults documented in the owning package's
// README"; Consequences, Defaults). The values are implementation choices,
// documented in README.md § Defaults.
type Limits struct {
	// LineMax bounds question, step and command, in runes.
	LineMax int
	// OptionLabelMax bounds an option label, in runes.
	OptionLabelMax int
	// OptionsMax bounds the option count. The minimum, 2, is ADR-159 D1's
	// and is not configurable.
	OptionsMax int
	// DetailMax bounds detail in runes; DetailLinesMax in lines.
	DetailMax      int
	DetailLinesMax int
	// TopicMax and SeatLabelMax bound those fields, in runes.
	TopicMax     int
	SeatLabelMax int
	// ReasonMax bounds an answer reason, answer other-text and a
	// withdrawal or dismissal note, in runes.
	ReasonMax int
	// BlocksMax and RetireWhenMax bound those arrays.
	BlocksMax     int
	RetireWhenMax int
	// Cap is the open requests one subject may hold per repository (D2).
	Cap int
	// StaleAge marks an open request stale (D4) and determines when an
	// expired run-less escalation moves to history (D5).
	StaleAge time.Duration
	// ExpiresHorizon bounds how far ahead an expires_at may lie (D4).
	ExpiresHorizon time.Duration
	// LedgerWindow is how many recently closed IDs the Open ledger shows (D6).
	LedgerWindow int
	// WaitMax bounds a read's long-poll wait (D3, D5).
	WaitMax time.Duration
	// SweepInterval is the retirement sweep period (D4). The evaluator
	// replaces a non-positive value with the default.
	SweepInterval time.Duration
	// RecheckTimeout bounds a Retire Recheck; an expiry retires nothing.
	RecheckTimeout time.Duration
	// SweepBatch bounds the open requests one sweep examines (D4). The
	// evaluator replaces a non-positive value with the default.
	SweepBatch int
	// HookTimeout is the total deadline of one evaluator hook, cascade
	// included; the hook is detached from its caller's cancellation. It is
	// also the deadline of each sweep Retire call. The evaluator replaces a
	// non-positive value with the default.
	HookTimeout time.Duration
	// ListScanMax bounds the visible, state-matching requests one List may
	// return; more is ErrListTooBroad. It bounds the RESULT, not the scan
	// (README.md § Listing). Desk.List replaces a non-positive value with
	// the default.
	ListScanMax int
	// EscalationListMax independently bounds visible, state-matching
	// escalation references before paging. A non-positive value selects
	// its default. The closed count covers the full visible history.
	EscalationListMax int
}

// The list page bounds the route applies (ADR-159 D5 "Pagination is
// bounded"): the page size when limit is absent, and the largest limit
// accepted. README.md § Defaults documents both.
const (
	ListPageDefault = 50
	ListPageMax     = 200
)

// minOptions is ADR-159 D1's "at least 2 entries".
const minOptions = 2

// repositoryMax is the repository grammar's byte bound, shared with
// crew-message-v1's anchor.repository.
const repositoryMax = 255

// DefaultLimits returns the shipped defaults. README.md § Defaults documents
// each one and the ADR-159 clause it serves.
func DefaultLimits() Limits {
	return Limits{
		LineMax:        500,
		OptionLabelMax: 200,
		OptionsMax:     6,
		DetailMax:      4000,
		DetailLinesMax: 60,
		TopicMax:       64,
		SeatLabelMax:   40,
		ReasonMax:      500,
		BlocksMax:      16,
		RetireWhenMax:  8,
		Cap:            10,
		StaleAge:       7 * 24 * time.Hour,
		ExpiresHorizon: 30 * 24 * time.Hour,
		LedgerWindow:   5,
		WaitMax:        60 * time.Second,
		SweepInterval:  5 * time.Minute,
		RecheckTimeout: 5 * time.Second,
		SweepBatch:     200,
		HookTimeout:    2 * time.Second,

		ListScanMax:       2000,
		EscalationListMax: 2000,
	}
}

// Stale reports whether the request is open and was raised more than
// staleAge before now (ADR-159 D4). It is DISPLAY ONLY: no state, column or
// chain entry carries it, and nothing retires a request for being stale.
// Listings compute it with Limits.StaleAge.
func (r *Request) Stale(now time.Time, staleAge time.Duration) bool {
	return r.Open() && now.Sub(r.RaisedAt) > staleAge
}

// Stale is Request.Stale over a projection row.
func (r Row) Stale(now time.Time, staleAge time.Duration) bool {
	return r.State == StateOpen && now.Sub(r.RaisedAt) > staleAge
}
