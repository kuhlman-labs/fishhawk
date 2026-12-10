package captainrequest

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// This file holds the predicate sources (ADR-159 D4 Evaluation): ONE
// read-only, lock-free source per retirement predicate. Every reader of a
// predicate's truth — the raise-time "already met" refusal, the evaluator's
// hooks and sweep, and the Recheck Desk.Retire runs under the request lock —
// calls the same source, so they can never disagree.
//
// A source returns (evidence, holds, err). Its contract:
//
//   - read-only, and it takes no advisory lock (the Recheck contract in
//     terminal.go: either would break the Desk's lock order);
//   - every run, campaign and request it reads must resolve in the request's
//     account AND repository (D5); a reference that does not is
//     ErrReferenceNotFound, never "does not hold";
//   - unknown evidence never retires: a state string this package does not
//     recognize is errUnknownEvidence, and an unparseable reference or time is
//     ErrInvalid; each returns holds=false and empty evidence;
//   - references are compared after uuid.Parse (runs, campaigns) or ParseID
//     (requests), never as raw text;
//   - evidence names what the source saw: the audit sequence of the entry
//     that made a run_merged or request_closed predicate true, or the
//     observed state and observation time for run_terminal,
//     campaign_terminal and expires_at, which have no audit entry to cite.

// errUnknownEvidence is a source that read a state it does not recognize.
// It is internal: it has no wire code, and it retires nothing.
var errUnknownEvidence = errors.New("captainrequest: unknown predicate evidence")

// observedExpired is the ObservedState an expires_at retirement records.
const observedExpired = "expired"

// The in-scope state reads (ADR-159 D5). $2 NULL matches the untenanted rows.
const (
	runStateSQL      = `SELECT state FROM runs WHERE id = $1 AND account_id IS NOT DISTINCT FROM $2 AND repo = $3`
	campaignStateSQL = `SELECT state FROM campaigns WHERE id = $1 AND account_id IS NOT DISTINCT FROM $2 AND repo = $3`
)

// runMergeEvidenceSQL reads the FIRST merge-evidence entry on the run's OWN
// chain. The run was resolved in scope first, and a run ID names one run, so
// run_id alone scopes the read. NULL means no merge evidence.
const runMergeEvidenceSQL = `SELECT MIN(sequence) FROM audit_entries WHERE run_id = $1 AND category = ANY($2)`

// source dispatches one declared retirement predicate to its source. now is
// the caller's clock reading: the observation time the evidence records and
// the instant expires_at is compared with. PredicateSuperseded and an unknown
// predicate are ErrInvalid: neither has a source.
func source(ctx context.Context, q queryer, account *uuid.UUID, repository string, w RetirePredicate, now time.Time) (Evidence, bool, error) {
	switch w.Predicate {
	case PredicateRunTerminal:
		return sourceRunTerminal(ctx, q, account, repository, w.Ref, now)
	case PredicateRunMerged:
		return sourceRunMerged(ctx, q, account, repository, w.Ref)
	case PredicateCampaignTerminal:
		return sourceCampaignTerminal(ctx, q, account, repository, w.Ref, now)
	case PredicateRequestClosed:
		return sourceRequestClosed(ctx, q, account, repository, w.Ref)
	case PredicateExpiresAt:
		return sourceExpiresAt(w, now)
	}
	return Evidence{}, false, &FieldError{Field: "predicate", Rule: RuleUnknown}
}

// recheckFor adapts one declared predicate's source to the Recheck that
// Desk.Retire runs in its transaction under the request lock. The clock is
// read when the Recheck runs, so the evidence records the observation time
// under the lock.
func recheckFor(account *uuid.UUID, repository string, w RetirePredicate, clock func() time.Time) Recheck {
	return func(ctx context.Context, tx pgx.Tx) (Evidence, bool, error) {
		return source(ctx, tx, account, repository, w, clock())
	}
}

// sourceRunTerminal holds when the run, resolved in the request's account and
// repository, is in a terminal run.State. The evidence is the observed state
// and now. TransitionRun appends no audit entry to cite, so the observed state
// is the evidence on every path.
func sourceRunTerminal(ctx context.Context, q queryer, account *uuid.UUID, repository, ref string, now time.Time) (Evidence, bool, error) {
	id, err := parseUUIDRef(ref)
	if err != nil {
		return Evidence{}, false, err
	}
	state, err := readState(ctx, q, runStateSQL, "run", id, account, repository)
	if err != nil {
		return Evidence{}, false, err
	}
	terminal, err := runStateTerminal(state)
	if err != nil {
		return Evidence{}, false, err
	}
	if !terminal {
		return Evidence{}, false, nil
	}
	return observed(state, now), true, nil
}

// sourceRunMerged holds when the run, resolved in the request's account and
// repository, carries an entry of audit.MergeEvidenceCategories on its own
// chain: the SAME category set server.runPRObservablyMerged reads. The
// evidence is the first such entry's sequence. A run that succeeded with no
// merge evidence does NOT hold (ADR-159 D4).
func sourceRunMerged(ctx context.Context, q queryer, account *uuid.UUID, repository, ref string) (Evidence, bool, error) {
	id, err := parseUUIDRef(ref)
	if err != nil {
		return Evidence{}, false, err
	}
	if _, err := readState(ctx, q, runStateSQL, "run", id, account, repository); err != nil {
		return Evidence{}, false, err
	}
	var seq *int64
	if err := q.QueryRow(ctx, runMergeEvidenceSQL, id, audit.MergeEvidenceCategories()).Scan(&seq); err != nil {
		return Evidence{}, false, fmt.Errorf("captainrequest: read run merge evidence: %w", err)
	}
	if seq == nil {
		return Evidence{}, false, nil
	}
	return Evidence{Sequence: *seq}, true, nil
}

// sourceCampaignTerminal holds when the campaign, resolved in the request's
// account and repository, is in a terminal campaign.State. The evidence is
// the observed state and now, as for sourceRunTerminal.
func sourceCampaignTerminal(ctx context.Context, q queryer, account *uuid.UUID, repository, ref string, now time.Time) (Evidence, bool, error) {
	id, err := parseUUIDRef(ref)
	if err != nil {
		return Evidence{}, false, err
	}
	state, err := readState(ctx, q, campaignStateSQL, "campaign", id, account, repository)
	if err != nil {
		return Evidence{}, false, err
	}
	terminal, err := campaignStateTerminal(state)
	if err != nil {
		return Evidence{}, false, err
	}
	if !terminal {
		return Evidence{}, false, nil
	}
	return observed(state, now), true, nil
}

// sourceRequestClosed holds when the other request, read from the CHAIN in
// the request's account and repository, is terminal. The evidence is its
// first terminal entry's sequence. An unknown ID, or one in another
// repository, is ErrReferenceNotFound.
func sourceRequestClosed(ctx context.Context, q queryer, account *uuid.UUID, repository, ref string) (Evidence, bool, error) {
	id, err := ParseID(ref)
	if err != nil {
		return Evidence{}, false, &FieldError{Field: "ref", Rule: RuleGrammar}
	}
	r, err := loadRequest(ctx, q, account, repository, id)
	if errors.Is(err, ErrNotFound) {
		return Evidence{}, false, fmt.Errorf("%w: request %s", ErrReferenceNotFound, id)
	}
	if err != nil {
		return Evidence{}, false, err
	}
	if r.Open() {
		return Evidence{}, false, nil
	}
	return Evidence{Sequence: r.Terminal.Sequence}, true, nil
}

// sourceExpiresAt holds once now is not before at: the boundary instant
// itself holds. The evidence is the observed state "expired" and now. A
// malformed at is ErrInvalid.
func sourceExpiresAt(w RetirePredicate, now time.Time) (Evidence, bool, error) {
	at, err := w.AtTime()
	if err != nil {
		return Evidence{}, false, &FieldError{Field: "at", Rule: RuleGrammar}
	}
	if now.Before(at) {
		return Evidence{}, false, nil
	}
	return observed(observedExpired, now), true, nil
}

// runStateTerminal classifies a runs.state value. run.State.IsTerminal decides
// terminal; pending and running are the known non-terminal states; anything
// else is errUnknownEvidence, so a state this package does not know retires
// nothing.
func runStateTerminal(state string) (bool, error) {
	s := run.State(state)
	if s.IsTerminal() {
		return true, nil
	}
	switch s {
	case run.StatePending, run.StateRunning:
		return false, nil
	}
	return false, fmt.Errorf("%w: run state %q", errUnknownEvidence, state)
}

// campaignStateTerminal classifies a campaigns.state value as
// runStateTerminal does runs.state.
func campaignStateTerminal(state string) (bool, error) {
	s := campaign.State(state)
	if s.IsTerminal() {
		return true, nil
	}
	switch s {
	case campaign.StatePending, campaign.StateRunning, campaign.StatePaused, campaign.StateAwaitingHuman:
		return false, nil
	}
	return false, fmt.Errorf("%w: campaign state %q", errUnknownEvidence, state)
}

// parseUUIDRef parses a run or campaign reference. An unparseable one is
// ErrInvalid naming the field, never the value.
func parseUUIDRef(ref string) (uuid.UUID, error) {
	id, err := uuid.Parse(ref)
	if err != nil {
		return uuid.Nil, &FieldError{Field: "ref", Rule: RuleGrammar}
	}
	return id, nil
}

// readState reads one row's state in the request's account and repository.
// A row that is absent, or in another account or repository, is
// ErrReferenceNotFound naming the kind, never the reference.
func readState(ctx context.Context, q queryer, sql, kind string, id uuid.UUID, account *uuid.UUID, repository string) (string, error) {
	var state string
	err := q.QueryRow(ctx, sql, id, account, repository).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("%w: %s", ErrReferenceNotFound, kind)
	}
	if err != nil {
		return "", fmt.Errorf("captainrequest: read %s state: %w", kind, err)
	}
	return state, nil
}

// observed is observed-state evidence at now, in UTC.
func observed(state string, now time.Time) Evidence {
	at := now.UTC()
	return Evidence{ObservedState: state, ObservedAt: &at}
}
