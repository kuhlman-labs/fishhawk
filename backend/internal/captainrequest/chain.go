package captainrequest

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
)

// The five chain categories (ADR-159 D1 Storage). Each is registered in
// audit/categories.go and recorded as internal in
// docs/issue-comment-surfaces.md. Every entry rides the account's GLOBAL chain
// (run_id NULL), keyed by repository in its payload.
const (
	CategoryRaised    = "captain_request_raised"
	CategoryAnswered  = "captain_request_answered"
	CategoryWithdrawn = "captain_request_withdrawn"
	CategoryDismissed = "captain_request_dismissed"
	CategoryRetired   = "captain_request_retired"
)

// AllCategories is the closed category set, raised first.
var AllCategories = []string{CategoryRaised, CategoryAnswered, CategoryWithdrawn, CategoryDismissed, CategoryRetired}

// The route a withdrawal or dismissal records (ADR-159 D4: "the terminal entry
// records which route closed the request").
const (
	RouteWithdraw = "withdraw"
	RouteDismiss  = "dismiss"
)

// PayloadRef is the request reference every payload carries, so a reader can
// select one request's entries by comparing payload keys as text.
type PayloadRef struct {
	Repository string `json:"repository"`
	Kind       Kind   `json:"kind"`
	Number     int64  `json:"number"`
}

// ID returns the request ID the reference names.
func (r PayloadRef) ID() ID { return ID{Kind: r.Kind, Number: r.Number} }

// valid reports whether the reference can key a request and satisfy the
// projection's CHECKs: a known kind, a positive number the numeric MAX guard
// reads, and a non-empty repository.
func (r PayloadRef) valid() bool {
	return r.Kind.Valid() && r.Number >= 1 && len(strconv.FormatInt(r.Number, 10)) <= maxIDDigits && r.Repository != ""
}

// PayloadOption is a decision option with its server-assigned key.
type PayloadOption struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Recommended bool   `json:"recommended,omitempty"`
}

// RaisedPayload is the captain_request_raised payload: the validated raise body
// plus the server-assigned ID and option keys. The raiser's subject and actor
// kind ride the entry's actor columns, and raised_at is the entry's timestamp.
type RaisedPayload struct {
	PayloadRef
	ID         string            `json:"id"`
	Question   string            `json:"question,omitempty"`
	Step       string            `json:"step,omitempty"`
	Options    []PayloadOption   `json:"options,omitempty"`
	Command    string            `json:"command,omitempty"`
	Detail     string            `json:"detail,omitempty"`
	Blocks     []Block           `json:"blocks,omitempty"`
	RetireWhen []RetirePredicate `json:"retire_when,omitempty"`
	Topic      string            `json:"topic,omitempty"`
	Supersedes string            `json:"supersedes,omitempty"`
	SeatLabel  string            `json:"seat_label,omitempty"`
}

// NewRaisedPayload builds the raised payload for a validated body and its
// allocated ID. Option keys are assigned A, B, … in body order.
func NewRaisedPayload(id ID, in *RaiseInput) RaisedPayload {
	p := RaisedPayload{
		PayloadRef: PayloadRef{Repository: in.Repository, Kind: id.Kind, Number: id.Number},
		ID:         id.String(),
		Question:   in.Question,
		Step:       in.Step,
		Command:    in.Command,
		Detail:     in.Detail,
		Blocks:     in.Blocks,
		RetireWhen: in.RetireWhen,
		Topic:      in.Topic,
		Supersedes: in.Supersedes,
		SeatLabel:  in.SeatLabel,
	}
	for _, o := range in.KeyedOptions() {
		p.Options = append(p.Options, PayloadOption(o))
	}
	return p
}

// Input reconstructs the raise body the payload recorded, with the option keys
// dropped (they are server-assigned). The raise's collapse compares it.
func (p RaisedPayload) Input() *RaiseInput {
	in := &RaiseInput{
		Kind:       p.Kind,
		Repository: p.Repository,
		Question:   p.Question,
		Step:       p.Step,
		Command:    p.Command,
		Detail:     p.Detail,
		Blocks:     p.Blocks,
		RetireWhen: p.RetireWhen,
		Topic:      p.Topic,
		Supersedes: p.Supersedes,
		SeatLabel:  p.SeatLabel,
	}
	for _, o := range p.Options {
		in.Options = append(in.Options, Option{Label: o.Label, Recommended: o.Recommended})
	}
	return in
}

// Flags are ADR-159 D3's marks on an answer or a dismissal. answered_by_raiser
// and non_session_credential are computed by the Desk; not_sitting_captain is
// a caller input (#5934).
// CROSS-MODULE WIRE CONTRACT: httpclient.CaptainRequestFlags (#5939).
type Flags struct {
	AnsweredByRaiser     bool `json:"answered_by_raiser"`
	NonSessionCredential bool `json:"non_session_credential"`
	NotSittingCaptain    bool `json:"not_sitting_captain"`
}

// AnsweredPayload is the captain_request_answered payload. The terminal state
// (answered, done or declined) is derived from the kind and the choice, never
// stored twice.
type AnsweredPayload struct {
	PayloadRef
	Choice         string `json:"choice"`
	Text           string `json:"text,omitempty"`
	Reason         string `json:"reason,omitempty"`
	CredentialKind string `json:"credential_kind"`
	Confirmed      bool   `json:"confirmed"`
	Flags          Flags  `json:"flags"`
}

// WithdrawnPayload is the captain_request_withdrawn payload. Route is always
// RouteWithdraw.
type WithdrawnPayload struct {
	PayloadRef
	Route  string      `json:"route"`
	Reason CloseReason `json:"reason"`
	Note   string      `json:"note"`
}

// DismissedPayload is the captain_request_dismissed payload. Route is always
// RouteDismiss; the actor kind rides the entry's actor column.
type DismissedPayload struct {
	PayloadRef
	Route          string      `json:"route"`
	Reason         CloseReason `json:"reason"`
	Note           string      `json:"note"`
	CredentialKind string      `json:"credential_kind"`
	Confirmed      bool        `json:"confirmed"`
	Flags          Flags       `json:"flags"`
}

// Evidence is what a retirement saw (ADR-159 D4): the audit sequence of the
// triggering entry, or, for the sweep, the observed state and when it was
// observed.
type Evidence struct {
	Sequence      int64      `json:"sequence,omitempty"`
	ObservedState string     `json:"observed_state,omitempty"`
	ObservedAt    *time.Time `json:"observed_at,omitempty"`
}

// Empty reports whether the evidence names nothing: no sequence, and not both
// an observed state and an observation time. Empty evidence retires nothing.
func (e Evidence) Empty() bool {
	return e.Sequence <= 0 && (e.ObservedState == "" || e.ObservedAt == nil)
}

// RetiredPayload is the captain_request_retired payload. Predicate is a D4
// predicate, or PredicateSuperseded with SupersededBy naming the new request.
type RetiredPayload struct {
	PayloadRef
	Predicate    Predicate `json:"predicate"`
	SupersededBy string    `json:"superseded_by,omitempty"`
	Evidence     Evidence  `json:"evidence"`
}

// AppendParams is one chain append.
type AppendParams struct {
	AccountID    *uuid.UUID
	Category     string
	ActorKind    audit.ActorKind
	ActorSubject string
	Payload      any
	At           time.Time
}

// appendEntry marshals p.Payload and appends it on the account's global chain
// inside tx (audit.AppendGlobalChainedTx takes the partition lock, held to the
// caller's commit). An unknown category is refused before any write.
func appendEntry(ctx context.Context, tx pgx.Tx, p AppendParams) (*audit.Entry, error) {
	if !isCategory(p.Category) {
		return nil, fmt.Errorf("captainrequest: append: unknown category %q", p.Category)
	}
	raw, err := json.Marshal(p.Payload)
	if err != nil {
		return nil, fmt.Errorf("captainrequest: marshal %s payload: %w", p.Category, err)
	}
	var kind *audit.ActorKind
	if p.ActorKind != "" {
		k := p.ActorKind
		kind = &k
	}
	var subject *string
	if p.ActorSubject != "" {
		s := p.ActorSubject
		subject = &s
	}
	e, err := audit.AppendGlobalChainedTx(ctx, tx, audit.GlobalChainAppendParams{
		Timestamp:    p.At.UTC(),
		Category:     p.Category,
		ActorKind:    kind,
		ActorSubject: subject,
		Payload:      raw,
		AccountID:    p.AccountID,
	})
	if err != nil {
		return nil, fmt.Errorf("captainrequest: append %s: %w", p.Category, err)
	}
	return e, nil
}

func isCategory(c string) bool {
	for _, v := range AllCategories {
		if c == v {
			return true
		}
	}
	return false
}

// chainColumns is the audit_entries projection every reader scans.
const chainColumns = `sequence, account_id, category, actor_kind, actor_subject, payload, entry_hash, ts`

// categoryIn selects the five captain-request categories. They are SQL
// literals, so TestCategoryIn_NamesEveryCategory pins them to AllCategories.
const categoryIn = `category IN ('captain_request_raised', 'captain_request_answered', 'captain_request_withdrawn',
	'captain_request_dismissed', 'captain_request_retired')`

// chainScope restricts a read to the captain-request categories on one
// account's global chain. $1 is the account; NULL selects the untenanted
// partition.
const chainScope = `run_id IS NULL
	  AND account_id IS NOT DISTINCT FROM $1
	  AND ` + categoryIn

// queryer is the read surface the chain readers need; pgx.Tx and the pool
// both satisfy it.
type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// readRepositoryEntries reads every captain-request entry of one repository on
// account's global chain, in ascending sequence order. The payload key is
// compared as text, so a malformed payload is never cast.
func readRepositoryEntries(ctx context.Context, q queryer, account *uuid.UUID, repository string) ([]*audit.Entry, error) {
	return readEntries(ctx, q, "read repository entries", `SELECT `+chainColumns+` FROM audit_entries
		WHERE `+chainScope+`
		  AND payload->>'repository' = $2
		ORDER BY sequence`, account, repository)
}

// readRequestEntries reads every entry naming one request (account, kind,
// number), in ascending sequence order. It does not filter on repository: the
// caller compares the folded request's repository with its qualifier.
func readRequestEntries(ctx context.Context, q queryer, account *uuid.UUID, id ID) ([]*audit.Entry, error) {
	return readEntries(ctx, q, "read request entries", `SELECT `+chainColumns+` FROM audit_entries
		WHERE `+chainScope+`
		  AND payload->>'kind' = $2
		  AND payload->>'number' = $3
		ORDER BY sequence`, account, string(id.Kind), strconv.FormatInt(id.Number, 10))
}

// maxNumberSQL orders NUMERICALLY (a text MAX would rank "9" above "10"). The
// regular expression in the SAME WHERE admits only ^[1-9][0-9]{0,17}$, which
// always fits a bigint, so a malformed number is skipped and the cast cannot
// fail.
const maxNumberSQL = `SELECT COALESCE(MAX((payload->>'number')::bigint), 0) FROM audit_entries
	WHERE run_id IS NULL
	  AND account_id IS NOT DISTINCT FROM $1
	  AND category = 'captain_request_raised'
	  AND payload->>'kind' = $2
	  AND payload->>'number' ~ '^[1-9][0-9]{0,17}$'`

// maxNumber returns the highest number allocated on the chain for (account,
// kind), or 0 when none has been. The caller holds the account-and-kind
// allocation lock, so under READ COMMITTED this statement sees every committed
// raise of that counter.
func maxNumber(ctx context.Context, q queryer, account *uuid.UUID, kind Kind) (int64, error) {
	var n int64
	if err := q.QueryRow(ctx, maxNumberSQL, account, string(kind)).Scan(&n); err != nil {
		return 0, fmt.Errorf("captainrequest: read max %s number: %w", kind, err)
	}
	return n, nil
}

func readEntries(ctx context.Context, q queryer, op, sql string, args ...any) ([]*audit.Entry, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("captainrequest: %s: %w", op, err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*audit.Entry, error) {
		return scanEntry(row)
	})
	if err != nil {
		return nil, fmt.Errorf("captainrequest: %s: %w", op, err)
	}
	return out, nil
}

func scanEntry(row pgx.Row) (*audit.Entry, error) {
	var (
		e         audit.Entry
		actorKind *string
		payload   []byte
	)
	if err := row.Scan(&e.Sequence, &e.AccountID, &e.Category, &actorKind, &e.ActorSubject, &payload, &e.EntryHash, &e.Timestamp); err != nil {
		return nil, err
	}
	if actorKind != nil {
		k := audit.ActorKind(*actorKind)
		e.ActorKind = &k
	}
	e.Payload = payload
	e.Timestamp = e.Timestamp.UTC()
	return &e, nil
}

// Request is one request as the chain fold derives it: the raised entry, plus
// the FIRST terminal entry in chain order if there is one.
type Request struct {
	AccountID         *uuid.UUID
	Raised            RaisedPayload
	RaisedSequence    int64
	RaisedEntryHash   string
	RaisedBySubject   string
	RaisedByActorKind string
	RaisedAt          time.Time
	State             State

	// The terminal entry, nil while open. Exactly one of Answered, Withdrawn,
	// Dismissed and Retired is set alongside it.
	Terminal  *TerminalEntry
	Answered  *AnsweredPayload
	Withdrawn *WithdrawnPayload
	Dismissed *DismissedPayload
	Retired   *RetiredPayload
}

// TerminalEntry locates the terminal entry that closed a request.
type TerminalEntry struct {
	Category     string
	Sequence     int64
	EntryHash    string
	At           time.Time
	ActorSubject string
	ActorKind    string
}

// ID returns the request's ID.
func (r *Request) ID() ID { return r.Raised.PayloadRef.ID() }

// Repository returns the request's repository.
func (r *Request) Repository() string { return r.Raised.Repository }

// Open reports whether no terminal entry has closed the request.
func (r *Request) Open() bool { return r.Terminal == nil }

// Row derives the projection row. It is the ONLY row builder: the Desk's
// in-transaction projection and Rebuild both call it on a fold's output, which
// is what makes "live equals rebuild" structural.
func (r *Request) Row() Row {
	row := Row{
		RaisedSequence:      r.RaisedSequence,
		RaisedEntryHash:     r.RaisedEntryHash,
		AccountID:           r.AccountID,
		Kind:                r.Raised.Kind,
		Number:              r.Raised.Number,
		Repository:          r.Raised.Repository,
		RaisedBySubject:     r.RaisedBySubject,
		RaisedByActorKind:   r.RaisedByActorKind,
		Topic:               r.Raised.Topic,
		Supersedes:          r.Raised.Supersedes,
		State:               r.State,
		RaisedAt:            r.RaisedAt,
		LastAppliedSequence: r.RaisedSequence,
	}
	if r.Terminal != nil {
		seq, at := r.Terminal.Sequence, r.Terminal.At
		row.TerminalSequence = &seq
		row.ClosedAt = &at
		row.LastAppliedSequence = seq
	}
	if r.Retired != nil {
		row.RetirePredicate = string(r.Retired.Predicate)
		row.SupersededBy = r.Retired.SupersededBy
	}
	return row
}

// FoldSkip is one entry the fold did not apply, with the reason.
type FoldSkip struct {
	Sequence int64
	Category string
	Reason   string
}

// The skip reasons a fold records.
const (
	SkipUndecodable = "undecodable"
	SkipOrphan      = "orphan_terminal"
	SkipIgnored     = "later_terminal_ignored"
)

// Folded is a fold's output.
type Folded struct {
	// Requests holds every request in raised-sequence order.
	Requests []*Request
	// Skipped lists the entries the fold did not apply.
	Skipped []FoldSkip

	byKey map[requestKey]*Request
}

// Lookup returns the folded request with this account and ID, or nil.
func (f *Folded) Lookup(account *uuid.UUID, id ID) *Request {
	return f.byKey[keyOf(account, id)]
}

// Count returns how many skips carry reason.
func (f *Folded) Count(reason string) int {
	n := 0
	for _, s := range f.Skipped {
		if s.Reason == reason {
			n++
		}
	}
	return n
}

type requestKey struct {
	account string
	kind    Kind
	number  int64
}

func keyOf(account *uuid.UUID, id ID) requestKey {
	k := requestKey{kind: id.Kind, number: id.Number}
	if account != nil {
		k.account = account.String()
	}
	return k
}

// fold is the SHARED chain fold. Raise, the terminal operations, Get and
// Rebuild all derive request state through it, so a rebuild reproduces live
// state by construction. In ascending sequence order:
//
//   - a raised entry opens a request; a second raised entry for one (account,
//     kind, number) is ErrDuplicateID and the whole fold fails;
//   - the FIRST terminal entry for a request closes it; a later one is
//     skipped as later_terminal_ignored (ADR-159 D4: first terminal wins);
//   - a terminal entry with no raised entry, or whose repository differs from
//     the raised entry's, is skipped as orphan_terminal;
//   - an entry whose payload does not decode, or does not name a valid
//     request, is skipped as undecodable.
func fold(entries []*audit.Entry) (*Folded, error) {
	sorted := append([]*audit.Entry(nil), entries...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Sequence < sorted[j].Sequence })

	f := &Folded{byKey: map[requestKey]*Request{}}
	skip := func(e *audit.Entry, reason string) {
		f.Skipped = append(f.Skipped, FoldSkip{Sequence: e.Sequence, Category: e.Category, Reason: reason})
	}
	for _, e := range sorted {
		if e == nil {
			continue
		}
		if e.Category == CategoryRaised {
			var p RaisedPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil || !p.valid() || p.ID != p.PayloadRef.ID().String() {
				skip(e, SkipUndecodable)
				continue
			}
			key := keyOf(e.AccountID, p.PayloadRef.ID())
			if prior, dup := f.byKey[key]; dup {
				return nil, fmt.Errorf("%w: %s raised at sequences %d and %d", ErrDuplicateID, p.ID, prior.RaisedSequence, e.Sequence)
			}
			r := &Request{
				AccountID:       e.AccountID,
				Raised:          p,
				RaisedSequence:  e.Sequence,
				RaisedEntryHash: e.EntryHash,
				RaisedAt:        e.Timestamp.UTC(),
				State:           StateOpen,
			}
			if e.ActorSubject != nil {
				r.RaisedBySubject = *e.ActorSubject
			}
			if e.ActorKind != nil {
				r.RaisedByActorKind = string(*e.ActorKind)
			}
			f.byKey[key] = r
			f.Requests = append(f.Requests, r)
			continue
		}
		t, ok := decodeTerminal(e)
		if !ok {
			skip(e, SkipUndecodable)
			continue
		}
		r := f.byKey[keyOf(e.AccountID, t.ref.ID())]
		if r == nil || r.Raised.Repository != t.ref.Repository {
			skip(e, SkipOrphan)
			continue
		}
		if r.Terminal != nil {
			skip(e, SkipIgnored)
			continue
		}
		t.apply(r, e)
	}
	return f, nil
}

// decodedTerminal is one decoded terminal entry.
type decodedTerminal struct {
	ref       PayloadRef
	state     func(kind Kind) State
	answered  *AnsweredPayload
	withdrawn *WithdrawnPayload
	dismissed *DismissedPayload
	retired   *RetiredPayload
}

// decodeTerminal decodes a terminal entry. It refuses an unknown category, a
// payload that does not decode, an invalid request reference, a route that
// does not match the category, and an unknown retirement predicate.
func decodeTerminal(e *audit.Entry) (decodedTerminal, bool) {
	var d decodedTerminal
	switch e.Category {
	case CategoryAnswered:
		var p AnsweredPayload
		if json.Unmarshal(e.Payload, &p) != nil || p.Choice == "" {
			return d, false
		}
		d.ref, d.answered = p.PayloadRef, &p
		d.state = func(kind Kind) State { return AnswerInput{Choice: p.Choice}.State(kind) }
	case CategoryWithdrawn:
		var p WithdrawnPayload
		if json.Unmarshal(e.Payload, &p) != nil || p.Route != RouteWithdraw {
			return d, false
		}
		d.ref, d.withdrawn = p.PayloadRef, &p
		d.state = func(Kind) State { return StateWithdrawn }
	case CategoryDismissed:
		var p DismissedPayload
		if json.Unmarshal(e.Payload, &p) != nil || p.Route != RouteDismiss {
			return d, false
		}
		d.ref, d.dismissed = p.PayloadRef, &p
		d.state = func(Kind) State { return StateDismissed }
	case CategoryRetired:
		var p RetiredPayload
		if json.Unmarshal(e.Payload, &p) != nil || !knownPredicate(p.Predicate) {
			return d, false
		}
		d.ref, d.retired = p.PayloadRef, &p
		d.state = func(Kind) State { return StateRetired }
	default:
		return d, false
	}
	return d, d.ref.valid()
}

func (d decodedTerminal) apply(r *Request, e *audit.Entry) {
	t := &TerminalEntry{Category: e.Category, Sequence: e.Sequence, EntryHash: e.EntryHash, At: e.Timestamp.UTC()}
	if e.ActorSubject != nil {
		t.ActorSubject = *e.ActorSubject
	}
	if e.ActorKind != nil {
		t.ActorKind = string(*e.ActorKind)
	}
	r.Terminal = t
	r.State = d.state(r.Raised.Kind)
	r.Answered, r.Withdrawn, r.Dismissed, r.Retired = d.answered, d.withdrawn, d.dismissed, d.retired
}

func knownPredicate(p Predicate) bool {
	switch p {
	case PredicateRunMerged, PredicateRunTerminal, PredicateCampaignTerminal,
		PredicateRequestClosed, PredicateExpiresAt, PredicateSuperseded:
		return true
	}
	return false
}

// foldOne folds one request's entries (readRequestEntries' output) and returns
// it, or ErrNotFound when the chain holds no decodable raised entry for it.
func foldOne(entries []*audit.Entry, account *uuid.UUID, id ID) (*Request, error) {
	f, err := fold(entries)
	if err != nil {
		return nil, err
	}
	r := f.Lookup(account, id)
	if r == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return r, nil
}
