package server

// run_dispatch_hold_watch.go is the SHARED EPISODE VOCABULARY of the watch-set
// dispatch hold (E116.5 / #5714, ADR-151 D2(a)): every category, payload
// field, decoder, derivation and constant the policy, notice, delay, sweep
// and verb files read or seed. It holds no handler and no policy decision, so
// each of those files compiles against this one alone.
//
// Facts it defines, all additive payload keys or new INTERNAL categories (no
// migration; a reverted binary ignores every key):
//
//   - The SETTER of a set row ({kind watch, seat_id, seat_generation,
//     delay_threshold_minutes, campaign_id, delay_key} for a watch, or
//     {kind operator|human, subject}). A row with no setter (every pre-#5714
//     row) reads as kind operator, never as watch (setterOf).
//   - A watch-PROTECTED episode: a watch-set episode, or an operator set that
//     superseded one (supersedes_watch_set_sequence). Its clear, renew and
//     supersede need the clear authority.
//   - The EFFECTIVE EXPIRY of an episode: the newest renewal stamped for its
//     set sequence, else the set's own expires_at, else none. An episode
//     LAPSES by derivation once its effective expiry is <= now.
//   - The DELAY KEY of a watch set ('campaign:<id>', or 'lineage:<root run
//     id>' for a run outside every campaign) and the STABLE ANCHOR of a key:
//     the run of the lowest-sequence watch-set row carrying it whose timestamp
//     is at least holdDelayAnchorSettle old. Audit rows are append-only, so
//     later rows and campaign item replacement never move the anchor, and
//     whatever moves it moves it only DOWN. The residual: sequences are
//     allocated at INSERT and transactions commit in any order, so each
//     LOWER-sequence row that commits more than the settle after its own
//     timestamp moves the anchor once more, to a lower sequence. The
//     escalation it guards is therefore at most one per (key, multiple) under
//     in-order commits, and at most 1 + the number of such downward moves
//     otherwise (run_dispatch_hold_delay.go enforces both halves: one claim
//     per anchor, and no claim on an anchor once a lower row is visible).
//   - commitWatchHoldAct: every watch act commits under the seat's
//     WithLiveSeat lock (ADR-151 D1), so a retire between authentication and
//     commit records nothing. Its body is commitWatchHoldActWith, whose fn
//     runs on the live-seat transaction; the verb's watch set passes the
//     grant-checked clearanceCommitHoldSet core (run_dispatch_hold.go).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// The watch-set hold's added categories (registered INTERNAL in
// audit/categories.go). None is an issue-comment surface.
const (
	// CategoryRunDispatchHoldRenewed replaces an active episode's expiry
	// (dispatchHoldRenewedPayload). Withheld from run-bound readers.
	CategoryRunDispatchHoldRenewed = "run_dispatch_hold_renewed"
	// CategoryRunDispatchHoldClearRefused records one refused clear, renew or
	// supersede of a watch-protected episode per (set_sequence, actor, code)
	// (dispatchHoldClearRefusedPayload). Run-bound readable.
	CategoryRunDispatchHoldClearRefused = "run_dispatch_hold_clear_refused"
	// CategoryRunDispatchHoldNotice is the durable claim / outcome protocol of
	// a mandatory hold notice (dispatchHoldNoticePayload). Withheld from
	// run-bound readers.
	CategoryRunDispatchHoldNotice = "run_dispatch_hold_notice"
	// CategoryRunDispatchHoldDelayEscalated is the claim / outcome protocol of
	// one bounded-delay escalation per (delay_key, multiple), on the key's
	// anchor run (dispatchHoldDelayPayload). Withheld from run-bound readers.
	CategoryRunDispatchHoldDelayEscalated = "run_dispatch_hold_delay_escalated"
)

// Setter kinds. A set row with no setter key reads as operator.
const (
	dispatchHoldSetterWatch    = "watch"
	dispatchHoldSetterOperator = "operator"
	dispatchHoldSetterHuman    = "human"
)

// Release tokens on a cleared row.
const (
	dispatchHoldReleaseManual               = "manual"
	dispatchHoldReleaseExpired              = "expired"
	dispatchHoldReleaseUntilMergedSatisfied = "until_merged_satisfied"
	dispatchHoldReleaseSuperseded           = "superseded"
)

// Notice and escalation protocol phases. A hold NOTICE obligation is OWED,
// SENT or REFUSED (noticePhaseRefused, notice_obligation.go, #6184): no new
// notice row is exhausted, and a pre-#6184 exhausted notice row is read only
// as legacy (D60 Q2). exhausted stays the delay escalation's terminal
// (run_dispatch_hold_delay.go, until #6190).
const (
	holdNoticePhaseClaimed   = "claimed"
	holdNoticePhaseSent      = "sent"
	holdNoticePhaseFailed    = "failed"
	holdNoticePhaseExhausted = "exhausted"
)

// Delay key prefixes: a campaign, or the lineage root of a run outside every
// campaign.
const (
	holdDelayKeyCampaignPrefix = "campaign:"
	holdDelayKeyLineagePrefix  = "lineage:"
)

// Protocol constants (approver-accepted plan choices, #5714 condition Q5).
const (
	// holdNoticeClaimLease is how long an unanswered notice or escalation
	// claim blocks a competing claim. After it, a crash between a committed
	// send and its outcome row can re-send: delivery is AT-LEAST-ONCE.
	holdNoticeClaimLease = 2 * time.Minute
	// holdNoticeMaxAttempts bounds the claims of one DELAY ESCALATION
	// (run_dispatch_hold_delay.go only, until #6190). A hold notice has no
	// attempt bound: it stays owed under noticeRetryBackoff (#6184).
	holdNoticeMaxAttempts = 5
	// holdNoticeRetryBackoffBase is the first step of both ladders: a delay
	// escalation's holdNoticeRetryBackoff (30 s, 1 m, 2 m, 4 m) and a notice's
	// capped noticeRetryBackoff (30 s doubling to the 30 m cap). A transient
	// send failure cannot spend every attempt in one instant.
	holdNoticeRetryBackoffBase = 30 * time.Second
	// holdDelayAnchorSettle is the age a watch-set row needs before it can be
	// a delay key's anchor.
	holdDelayAnchorSettle = 2 * time.Minute
)

// dispatchHoldSetter is the setter of a set row.
type dispatchHoldSetter struct {
	Kind                  string `json:"kind"`
	Subject               string `json:"subject,omitempty"`
	SeatID                string `json:"seat_id,omitempty"`
	SeatGeneration        int    `json:"seat_generation,omitempty"`
	DelayThresholdMinutes int    `json:"delay_threshold_minutes,omitempty"`
	CampaignID            string `json:"campaign_id,omitempty"`
	DelayKey              string `json:"delay_key,omitempty"`
}

// dispatchHoldSetFields are the set row's added keys, flattened into
// runDispatchHoldAuditPayload by embedding.
type dispatchHoldSetFields struct {
	Setter                     *dispatchHoldSetter `json:"setter,omitempty"`
	ExpiresAt                  *time.Time          `json:"expires_at,omitempty"`
	EvidencePaths              []string            `json:"evidence_paths,omitempty"`
	SupersedesWatchSetSequence int64               `json:"supersedes_watch_set_sequence,omitempty"`
}

// dispatchHoldAuthority is the clear authority an admitted human act carries:
// which leg admitted it (sitting captain, an approval gate, captain tier),
// its basis, and whether it was admitted unverified.
type dispatchHoldAuthority struct {
	Kind       string `json:"kind"`
	Basis      string `json:"basis,omitempty"`
	Unverified bool   `json:"unverified,omitempty"`
}

// dispatchHoldClearFields are the cleared row's added keys, flattened into
// runDispatchHoldAuditPayload by embedding.
type dispatchHoldClearFields struct {
	Release                 string                 `json:"release,omitempty"`
	ClearedSetterKind       string                 `json:"cleared_setter_kind,omitempty"`
	SupersededBySetSequence int64                  `json:"superseded_by_set_sequence,omitempty"`
	Authority               *dispatchHoldAuthority `json:"authority,omitempty"`
}

// dispatchHoldRenewedPayload is a run_dispatch_hold_renewed row: the set it
// renews, the fresh reason, the replacing expiry and the actor.
type dispatchHoldRenewedPayload struct {
	RenewsSetSequence int64     `json:"renews_set_sequence"`
	Reason            string    `json:"reason"`
	ExpiresAt         time.Time `json:"expires_at"`
	Actor             string    `json:"actor"`
}

// dispatchHoldClearRefusedPayload is a run_dispatch_hold_clear_refused row.
// action is clear, renew or supersede.
type dispatchHoldClearRefusedPayload struct {
	SetSequence int64  `json:"set_sequence"`
	SetterKind  string `json:"setter_kind"`
	Actor       string `json:"actor"`
	Code        string `json:"code"`
	Action      string `json:"action"`
}

// dispatchHoldNoticePayload is a run_dispatch_hold_notice row: one phase of
// the notice owed for the act row act_sequence to recipient.
type dispatchHoldNoticePayload struct {
	Phase         string `json:"phase"`
	ActSequence   int64  `json:"act_sequence"`
	Act           string `json:"act"`
	Recipient     string `json:"recipient"`
	Attempt       int    `json:"attempt,omitempty"`
	ClaimSequence int64  `json:"claim_sequence,omitempty"`
	CrewSequence  int64  `json:"crew_sequence,omitempty"`
	ErrorClass    string `json:"error_class,omitempty"`
	// DedupeKey is the obligation's holdNoticeKey, on every claim and outcome
	// row and in the notice's detail (#6184).
	DedupeKey string `json:"dedupe_key,omitempty"`
	// RetryAt is a failed row's next admissible claim (#6184).
	RetryAt *time.Time `json:"retry_at,omitempty"`
}

// dispatchHoldDelayPayload is a run_dispatch_hold_delay_escalated row: one
// phase of the escalation of delay_key at multiple, on the key's anchor run.
type dispatchHoldDelayPayload struct {
	Phase            string   `json:"phase"`
	DelayKey         string   `json:"delay_key"`
	Multiple         int      `json:"multiple"`
	ThresholdMinutes int      `json:"threshold_minutes,omitempty"`
	TotalMinutes     int      `json:"total_minutes,omitempty"`
	SeatID           string   `json:"seat_id,omitempty"`
	SeatGeneration   int      `json:"seat_generation,omitempty"`
	HeldRuns         []string `json:"held_runs,omitempty"`
	SetSequences     []int64  `json:"set_sequences,omitempty"`
	Attempt          int      `json:"attempt,omitempty"`
	ClaimSequence    int64    `json:"claim_sequence,omitempty"`
	CrewSequence     int64    `json:"crew_sequence,omitempty"`
	ErrorClass       string   `json:"error_class,omitempty"`
}

// holdDelayKeyForCampaign is the delay key of a campaign item's lineage.
func holdDelayKeyForCampaign(campaignID uuid.UUID) string {
	return holdDelayKeyCampaignPrefix + campaignID.String()
}

// holdDelayKeyForLineage is the delay key of a run outside every campaign:
// its lineage root.
func holdDelayKeyForLineage(rootRunID uuid.UUID) string {
	return holdDelayKeyLineagePrefix + rootRunID.String()
}

// decodeHoldPayload decodes e's payload into out; false for a nil entry or a
// malformed payload.
func decodeHoldPayload(e *audit.Entry, out any) bool {
	if e == nil || len(e.Payload) == 0 {
		return false
	}
	return json.Unmarshal(e.Payload, out) == nil
}

// decodeHoldSetFields reads a set row's added keys.
func decodeHoldSetFields(e *audit.Entry) (dispatchHoldSetFields, bool) {
	var f dispatchHoldSetFields
	if !decodeHoldPayload(e, &f) {
		return dispatchHoldSetFields{}, false
	}
	return f, true
}

// decodeHoldClearFields reads a cleared row's added keys.
func decodeHoldClearFields(e *audit.Entry) (dispatchHoldClearFields, bool) {
	var f dispatchHoldClearFields
	if !decodeHoldPayload(e, &f) {
		return dispatchHoldClearFields{}, false
	}
	return f, true
}

// decodeHoldRenewed reads a renewed row. A row that names no set sequence is
// not a renewal of anything.
func decodeHoldRenewed(e *audit.Entry) (dispatchHoldRenewedPayload, bool) {
	var p dispatchHoldRenewedPayload
	if !decodeHoldPayload(e, &p) || p.RenewsSetSequence <= 0 {
		return dispatchHoldRenewedPayload{}, false
	}
	return p, true
}

// setterOf returns a set row's setter. A row with no setter key (a legacy
// row), a malformed payload or an unrecognised kind reads as kind operator
// with the row's actor as subject, never as a watch setter: only a setter the
// server stamped kind watch is a watch episode.
func setterOf(e *audit.Entry) dispatchHoldSetter {
	var p struct {
		Setter *dispatchHoldSetter `json:"setter"`
		Actor  string              `json:"actor"`
	}
	_ = decodeHoldPayload(e, &p)
	if p.Setter != nil {
		switch p.Setter.Kind {
		case dispatchHoldSetterWatch, dispatchHoldSetterOperator, dispatchHoldSetterHuman:
			return *p.Setter
		}
	}
	subject := p.Actor
	if subject == "" && e != nil && e.ActorSubject != nil {
		subject = *e.ActorSubject
	}
	return dispatchHoldSetter{Kind: dispatchHoldSetterOperator, Subject: subject}
}

// watchSetEpisode reports whether the set row was set by a watch seat.
func watchSetEpisode(e *audit.Entry) bool {
	return setterOf(e).Kind == dispatchHoldSetterWatch
}

// watchProtectedEpisode reports whether the set row's episode needs the clear
// authority: a watch set, or a set that superseded a watch set.
func watchProtectedEpisode(e *audit.Entry) bool {
	if watchSetEpisode(e) {
		return true
	}
	f, ok := decodeHoldSetFields(e)
	return ok && f.SupersedesWatchSetSequence > 0
}

// effectiveExpiry is set's expiry after renewals: the newest (by Sequence)
// renewal stamped renews_set_sequence == set.Sequence, else the set's own
// expires_at, else none (false). A renewal stamped for another set never
// moves this one.
func effectiveExpiry(set *audit.Entry, renewals []*audit.Entry) (time.Time, bool) {
	if set == nil {
		return time.Time{}, false
	}
	var (
		newest *audit.Entry
		at     time.Time
	)
	for _, r := range renewals {
		p, ok := decodeHoldRenewed(r)
		if !ok || p.RenewsSetSequence != set.Sequence || p.ExpiresAt.IsZero() {
			continue
		}
		if newest == nil || r.Sequence >= newest.Sequence {
			newest, at = r, p.ExpiresAt
		}
	}
	if newest != nil {
		return at, true
	}
	if f, ok := decodeHoldSetFields(set); ok && f.ExpiresAt != nil && !f.ExpiresAt.IsZero() {
		return *f.ExpiresAt, true
	}
	return time.Time{}, false
}

// episodeLapsed reports whether set's episode has lapsed at now: its
// effective expiry is at or before now. An episode with no expiry never
// lapses.
func episodeLapsed(set *audit.Entry, renewals []*audit.Entry, now time.Time) bool {
	exp, ok := effectiveExpiry(set, renewals)
	return ok && !exp.After(now)
}

// errHoldAuditUnavailable: the server has no audit repository to read.
var errHoldAuditUnavailable = errors.New("dispatch hold: audit repository is not configured")

// watchHoldDelayRows returns every watch-setter run_dispatch_hold_set row
// carrying delayKey in accountID's partition, on ANY run, sorted by Sequence
// ascending. Campaign item membership is never consulted, so a replaced item
// run's episodes stay counted. An empty accountID reads every account (the
// system reader shape); a set accountID keeps that account's rows and
// untenanted rows, the ListAll #1829 window.
func (s *Server) watchHoldDelayRows(ctx context.Context, accountID, delayKey string) ([]*audit.Entry, error) {
	if s.cfg.AuditRepo == nil {
		return nil, errHoldAuditUnavailable
	}
	category := CategoryRunDispatchHoldSet
	rows, err := s.cfg.AuditRepo.ListAll(ctx, audit.ListAllParams{Category: &category, AccountID: accountID, Limit: 0})
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", CategoryRunDispatchHoldSet, err)
	}
	out := make([]*audit.Entry, 0, len(rows))
	for _, e := range rows {
		if e == nil || e.RunID == nil || e.Category != CategoryRunDispatchHoldSet {
			continue
		}
		if accountID != "" && e.AccountID != nil && e.AccountID.String() != accountID {
			continue
		}
		setter := setterOf(e)
		if setter.Kind != dispatchHoldSetterWatch || setter.DelayKey != delayKey {
			continue
		}
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Sequence < out[j].Sequence })
	return out, nil
}

// watchHoldDelayAnchor returns the run of the lowest-Sequence row in rows
// whose Timestamp is at least holdDelayAnchorSettle before now, or false when
// no row has settled. It is a pure function of immutable rows: a later row
// never moves it, and it moves only to a LOWER sequence (each row committed
// late past the settle moves it once; see the file header for the bound).
func watchHoldDelayAnchor(rows []*audit.Entry, now time.Time) (uuid.UUID, bool) {
	anchor := watchHoldDelayAnchorRow(rows, now)
	if anchor == nil {
		return uuid.Nil, false
	}
	return *anchor.RunID, true
}

// watchHoldDelayAnchorRow is watchHoldDelayAnchor's row: the lowest-Sequence
// settled row itself (nil when none), whose Sequence the escalation re-checks
// before claiming.
func watchHoldDelayAnchorRow(rows []*audit.Entry, now time.Time) *audit.Entry {
	var anchor *audit.Entry
	for _, e := range rows {
		if e == nil || e.RunID == nil || now.Sub(e.Timestamp) < holdDelayAnchorSettle {
			continue
		}
		if anchor == nil || e.Sequence < anchor.Sequence {
			anchor = e
		}
	}
	return anchor
}

// commitWatchHoldAct errors.
var (
	// errWatchHoldSeatRetired: the seat retired between authentication and
	// commit; nothing was recorded (401 watch_seat_retired).
	errWatchHoldSeatRetired = errors.New("dispatch hold: the watch seat retired before the act committed")
	// errWatchHoldCommitUnavailable: no seat store, or no guarded append on
	// the memory path; nothing was recorded (503 dispatch_hold_unavailable).
	errWatchHoldCommitUnavailable = errors.New("dispatch hold: a watch act needs the watch seat store and the audit repository's guarded append")
)

// watchHoldBeforeCommit is a test-only hook. It runs after the seat is on ctx
// and before WithLiveSeat, so a test can retire the seat in that window.
var watchHoldBeforeCommit func(ctx context.Context, seat watchseat.Seat)

// commitWatchHoldAct appends one watch act row under seat's WithLiveSeat lock
// (ADR-151 D1): a retire either waits for the act to commit or the act is
// refused with errWatchHoldSeatRetired and nothing is recorded. On Postgres
// the guarded append runs on WithLiveSeat's own READ COMMITTED transaction
// (audit.AppendChainedGuardedTx, the run-row lock then guard then append); on
// the memory store (nil tx) it goes through the repository's
// GuardedChainAppender. A guard refusal is returned unwrapped. It is a thin
// wrapper over commitWatchHoldActWith (#6036 slice 2): the nil-guard check,
// then the store checks, then the watchHoldBeforeCommit hook, in that order.
func (s *Server) commitWatchHoldAct(ctx context.Context, seat watchseat.Seat, p audit.ChainAppendParams, guard audit.AppendGuard) (*audit.Entry, error) {
	if guard == nil {
		return nil, audit.ErrNilAppendGuard
	}
	return s.commitWatchHoldActWith(ctx, seat, func(ctx context.Context, tx pgx.Tx, _ watchseat.Seat) (*audit.Entry, error) {
		return s.watchHoldAppendTx(ctx, tx, p, guard)
	})
}

// commitWatchHoldActWith runs fn under seat's WithLiveSeat lock and returns
// the row fn committed. fn receives WithLiveSeat's transaction (nil on the
// memory store) and the seat as read under the lock. A seat retired before
// the lock is errWatchHoldSeatRetired with nothing recorded; no seat store or
// audit repository is errWatchHoldCommitUnavailable. The verb's watch set
// passes fn = clearanceCommitHoldSet; every other watch act passes
// watchHoldAppendTx through commitWatchHoldAct.
func (s *Server) commitWatchHoldActWith(ctx context.Context, seat watchseat.Seat, fn func(ctx context.Context, tx pgx.Tx, live watchseat.Seat) (*audit.Entry, error)) (*audit.Entry, error) {
	if s.cfg.WatchSeatRepo == nil || s.cfg.AuditRepo == nil {
		return nil, errWatchHoldCommitUnavailable
	}
	if hook := watchHoldBeforeCommit; hook != nil {
		hook(ctx, seat)
	}
	var entry *audit.Entry
	err := s.cfg.WatchSeatRepo.WithLiveSeat(ctx, seat.AccountID, seat.ID, func(ctx context.Context, tx pgx.Tx, live watchseat.Seat) error {
		var ferr error
		entry, ferr = fn(ctx, tx, live)
		return ferr
	})
	if errors.Is(err, watchseat.ErrSeatRetired) {
		return nil, errWatchHoldSeatRetired
	}
	if err != nil {
		return nil, err
	}
	return entry, nil
}

// watchHoldAppendTx appends p under guard on the caller's live-seat
// transaction: audit.AppendChainedGuardedTx on a non-nil tx (Postgres), else
// the audit repository's GuardedChainAppender (the memory store), else
// errWatchHoldCommitUnavailable. A guard refusal is returned unwrapped.
func (s *Server) watchHoldAppendTx(ctx context.Context, tx pgx.Tx, p audit.ChainAppendParams, guard audit.AppendGuard) (*audit.Entry, error) {
	if tx != nil {
		return audit.AppendChainedGuardedTx(ctx, tx, p, guard)
	}
	ga, ok := s.cfg.AuditRepo.(audit.GuardedChainAppender)
	if !ok {
		return nil, errWatchHoldCommitUnavailable
	}
	return ga.AppendChainedGuarded(ctx, p, guard)
}

// watchHoldCommitRefusal maps a commitWatchHoldAct infrastructure error to its
// HTTP refusal. ok is false for any other error (a guard refusal the caller
// maps itself, or a store failure it answers 500).
func watchHoldCommitRefusal(err error) (status int, code, message string, ok bool) {
	switch {
	case errors.Is(err, errWatchHoldSeatRetired):
		return http.StatusUnauthorized, "watch_seat_retired",
			"this watch seat retired before the act committed; nothing was recorded. The captain may attach a new seat", true
	case errors.Is(err, errWatchHoldCommitUnavailable):
		return http.StatusServiceUnavailable, runDispatchHoldCodeUnavailable,
			"a watch dispatch hold act needs the watch seat store and the audit repository's atomic guarded append; nothing was recorded", true
	}
	return 0, "", "", false
}
