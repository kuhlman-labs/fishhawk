package captainrequest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
)

// RuleBeyondHorizon is the FieldError rule of an expires_at that lies further
// ahead than Limits.ExpiresHorizon (ADR-159 D4: "a time within a bounded
// horizon"). The raise checks it in its transaction with the Desk's clock.
const RuleBeyondHorizon = "beyond_horizon"

// RaiseParams is one raise (ADR-159 D1, D4).
//
// The Desk performs NO raise-eligibility check. The caller (#5934) derives
// Actor server-side and refuses ineligible subjects (D2) first.
type RaiseParams struct {
	AccountID *uuid.UUID
	Actor     Actor
	// Input is the raise body. Raise re-validates it, so a body that did not
	// come through ParseRaise is held to the same rules.
	Input *RaiseInput
}

// RaiseResult is a raise's outcome.
type RaiseResult struct {
	// Request is the new request, or the open request the raise collapsed
	// into.
	Request *Request
	// Collapsed reports that the raise matched an open request of the same
	// account, repository and subject on every semantic field, so it appended
	// nothing and returned that request (ADR-159 D4 Collapse).
	Collapsed bool
}

// Raise creates a request, or returns the open request it collapses into.
// Inside ONE tenant transaction, holding every lock through commit, it:
//
//  1. takes subjectLockKey(account, repository, subject);
//  2. reads the repository's entries from the CHAIN and folds them, keeping
//     this subject's open requests (never the projection, D4);
//  3. COLLAPSE: an open request equal on every semantic field (kind, topic,
//     question or step, options, command, detail, blocks, retire_when) is
//     returned with Collapsed = true, and nothing is appended;
//  4. TOPIC: a non-empty topic equal to an open request's is ErrTopicOpen,
//     unless supersedes names that request; an empty topic never conflicts;
//  5. SUPERSEDES: takes the target's requestLockKey, re-reads the target from
//     the chain, and refuses ErrNotFound (unknown, or another repository),
//     ErrNotRaiser (another subject) or ErrClosed (no longer open);
//  6. CAP: an open count at Limits.Cap is ErrCapReached, except for a
//     superseding raise, which leaves the open count unchanged (D4);
//  7. REFERENCES: every run, campaign and request reference, in blocks and
//     in retire_when, must resolve in the request's account AND repository
//     (D5), else ErrReferenceNotFound; a store-owned predicate that already
//     holds (expires_at not after now, request_closed on a terminal request
//     or on the request being superseded) is ErrPredicateMet; an expires_at
//     past the horizon is ErrInvalid (RuleBeyondHorizon);
//  8. takes allocLockKey(account, kind), allocates MAX(number)+1 read from
//     the CHAIN, and appends captain_request_raised;
//  9. when superseding, appends the target's captain_request_retired
//     (predicate superseded, superseded_by the new ID, evidence the raised
//     entry's sequence) as the system actor;
//  10. projects every request it appended for with the monotonic Upsert of
//     the post-append fold.
//
// Every refusal appends nothing. The subject lock plus the chain re-read of
// the target under its request lock are the SOLE collapse, topic, cap and
// supersession controls; the projection is never read to admit or refuse
// (approval condition C2). The lock order is subject -> target request ->
// alloc -> the audit partition lock (desk.go).
func (d *Desk) Raise(ctx context.Context, p RaiseParams) (*RaiseResult, error) {
	if err := requireActor(p.Actor); err != nil {
		return nil, err
	}
	// ValidateRaise refuses a nil Input (RuleRequired).
	if err := d.limits.ValidateRaise(p.Input); err != nil {
		return nil, err
	}
	in := cloneInput(p.Input)
	canonicalize(in)

	var out *RaiseResult
	err := d.withTenant(ctx, p.AccountID, func(tx pgx.Tx) error {
		res, err := d.raiseTx(ctx, tx, p.AccountID, p.Actor, in)
		out = res
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (d *Desk) raiseTx(ctx context.Context, tx pgx.Tx, account *uuid.UUID, actor Actor, in *RaiseInput) (*RaiseResult, error) {
	repo := in.Repository
	if err := lockXact(ctx, tx, subjectLockKey(account, repo, actor.Subject), "subject"); err != nil {
		return nil, err
	}
	entries, err := readRepositoryEntries(ctx, tx, account, repo)
	if err != nil {
		return nil, err
	}
	folded, err := fold(entries)
	if err != nil {
		return nil, err
	}
	if d.afterChainRead != nil {
		d.afterChainRead(ctx)
	}
	var mine []*Request
	for _, r := range folded.Requests {
		if r.Open() && r.RaisedBySubject == actor.Subject && r.Repository() == repo {
			mine = append(mine, r)
		}
	}

	// Collapse is checked first: before topic, supersession and the cap (D4).
	want, err := semanticKey(in)
	if err != nil {
		return nil, err
	}
	for _, r := range mine {
		got, err := semanticKey(r.Raised.Input())
		if err != nil {
			return nil, err
		}
		if got == want {
			return &RaiseResult{Request: r, Collapsed: true}, nil
		}
	}

	if in.Topic != "" {
		for _, r := range mine {
			if r.Raised.Topic == in.Topic && in.Supersedes != r.ID().String() {
				return nil, fmt.Errorf("%w: %s", ErrTopicOpen, QualifiedRef(repo, r.ID()))
			}
		}
	}

	var target *Request
	if in.Supersedes != "" {
		target, err = lockTarget(ctx, tx, account, repo, actor, in.Supersedes)
		if err != nil {
			return nil, err
		}
	}

	if target == nil && len(mine) >= d.limits.Cap {
		return nil, fmt.Errorf("%w: %d open in %s", ErrCapReached, len(mine), repo)
	}

	if err := d.resolveReferences(ctx, tx, account, repo, in, target); err != nil {
		return nil, err
	}

	if err := lockXact(ctx, tx, allocLockKey(account, in.Kind), "alloc"); err != nil {
		return nil, err
	}
	n, err := maxNumber(ctx, tx, account, in.Kind)
	if err != nil {
		return nil, err
	}
	if d.afterCounterRead != nil {
		d.afterCounterRead(ctx)
	}
	id := ID{Kind: in.Kind, Number: n + 1}
	at := d.now()
	raised, err := appendEntry(ctx, tx, AppendParams{
		AccountID: account, Category: CategoryRaised, ActorKind: actor.Kind, ActorSubject: actor.Subject, At: at,
		Payload: NewRaisedPayload(id, in),
	})
	if err != nil {
		return nil, err
	}
	if target != nil {
		if _, err := appendEntry(ctx, tx, AppendParams{
			AccountID: account, Category: CategoryRetired, ActorKind: audit.ActorSystem, ActorSubject: SystemSubject, At: at,
			Payload: RetiredPayload{
				PayloadRef: target.Raised.PayloadRef, Predicate: PredicateSuperseded, SupersededBy: id.String(),
				Evidence: Evidence{Sequence: raised.Sequence},
			},
		}); err != nil {
			return nil, err
		}
	}
	// The hook runs after EVERY append of the raise, so a failure here proves
	// the raised and retired entries commit or roll back together.
	if d.afterRaisedAppend != nil {
		if err := d.afterRaisedAppend(ctx); err != nil {
			return nil, err
		}
	}

	r, err := project(ctx, tx, account, repo, id)
	if err != nil {
		return nil, err
	}
	if target != nil {
		if _, err := project(ctx, tx, account, repo, target.ID()); err != nil {
			return nil, err
		}
	}
	return &RaiseResult{Request: r}, nil
}

// lockTarget takes the supersession target's request lock and re-reads it
// from the chain under that lock. Only the raising subject may supersede, and
// only an open request (D4). The re-read is the control that makes a
// superseding raise lose to an answer that committed first.
func lockTarget(ctx context.Context, tx pgx.Tx, account *uuid.UUID, repo string, actor Actor, ref string) (*Request, error) {
	id, err := ParseID(ref)
	if err != nil {
		return nil, &FieldError{Field: "supersedes", Rule: RuleGrammar}
	}
	if err := lockXact(ctx, tx, requestLockKey(account, id), "request"); err != nil {
		return nil, err
	}
	t, err := loadRequest(ctx, tx, account, repo, id)
	if err != nil {
		return nil, err
	}
	if t.RaisedBySubject != actor.Subject {
		return nil, fmt.Errorf("%w: %s", ErrNotRaiser, id)
	}
	if !t.Open() {
		return nil, fmt.Errorf("%w: %s is %s", ErrClosed, id, t.State)
	}
	return t, nil
}

// runInScopeSQL and campaignInScopeSQL resolve a reference in the request's
// account AND repository (ADR-159 D5). $2 NULL matches the untenanted rows.
const (
	runInScopeSQL      = `SELECT EXISTS (SELECT 1 FROM runs WHERE id = $1 AND account_id IS NOT DISTINCT FROM $2 AND repo = $3)`
	campaignInScopeSQL = `SELECT EXISTS (SELECT 1 FROM campaigns WHERE id = $1 AND account_id IS NOT DISTINCT FROM $2 AND repo = $3)`
)

// resolveReferences resolves every run, campaign and request reference in
// blocks and retire_when within the request's account and repository, and
// refuses the store-owned predicates that already hold. issue and
// pull_request blocks are display references and are not resolved. The run
// and campaign predicates' "already met" checks are the evaluator's (#5935).
func (d *Desk) resolveReferences(ctx context.Context, tx pgx.Tx, account *uuid.UUID, repo string, in *RaiseInput, target *Request) error {
	for i, b := range in.Blocks {
		field := fmt.Sprintf("blocks[%d].ref", i)
		switch b.Kind {
		case BlockRun:
			if err := resolveRow(ctx, tx, runInScopeSQL, field, b.Ref, account, repo); err != nil {
				return err
			}
		case BlockCampaign:
			if err := resolveRow(ctx, tx, campaignInScopeSQL, field, b.Ref, account, repo); err != nil {
				return err
			}
		case BlockRequest:
			if _, err := resolveRequest(ctx, tx, field, b.Ref, account, repo); err != nil {
				return err
			}
		}
	}
	now := d.now()
	for i, w := range in.RetireWhen {
		field := fmt.Sprintf("retire_when[%d]", i)
		switch w.Predicate {
		case PredicateRunMerged, PredicateRunTerminal:
			if err := resolveRow(ctx, tx, runInScopeSQL, field+".ref", w.Ref, account, repo); err != nil {
				return err
			}
		case PredicateCampaignTerminal:
			if err := resolveRow(ctx, tx, campaignInScopeSQL, field+".ref", w.Ref, account, repo); err != nil {
				return err
			}
		case PredicateRequestClosed:
			r, err := resolveRequest(ctx, tx, field+".ref", w.Ref, account, repo)
			if err != nil {
				return err
			}
			if !r.Open() {
				return fmt.Errorf("%w: %s: %s is %s", ErrPredicateMet, field, r.ID(), r.State)
			}
			// The supersession retires the target in this transaction, so a
			// request_closed on it would hold at commit.
			if target != nil && r.ID() == target.ID() {
				return fmt.Errorf("%w: %s: %s is retired by this raise", ErrPredicateMet, field, r.ID())
			}
		case PredicateExpiresAt:
			t, err := w.AtTime()
			if err != nil {
				return &FieldError{Field: field + ".at", Rule: RuleGrammar}
			}
			if !t.After(now) {
				return fmt.Errorf("%w: %s", ErrPredicateMet, field)
			}
			if !d.limits.ExpiresWithinHorizon(t, now) {
				return &FieldError{Field: field + ".at", Rule: RuleBeyondHorizon}
			}
		}
	}
	return nil
}

// resolveRow runs one in-scope existence query; a miss is
// ErrReferenceNotFound naming the field, never the reference.
func resolveRow(ctx context.Context, tx pgx.Tx, sql, field, ref string, account *uuid.UUID, repo string) error {
	var ok bool
	if err := tx.QueryRow(ctx, sql, ref, account, repo).Scan(&ok); err != nil {
		return fmt.Errorf("captainrequest: resolve %s: %w", field, err)
	}
	if !ok {
		return fmt.Errorf("%w: %s", ErrReferenceNotFound, field)
	}
	return nil
}

// resolveRequest resolves a request reference from the CHAIN in the request's
// account and repository. An unknown ID and one in another repository are the
// same ErrReferenceNotFound.
func resolveRequest(ctx context.Context, tx pgx.Tx, field, ref string, account *uuid.UUID, repo string) (*Request, error) {
	id, err := ParseID(ref)
	if err != nil {
		return nil, &FieldError{Field: field, Rule: RuleGrammar}
	}
	r, err := loadRequest(ctx, tx, account, repo, id)
	if errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("%w: %s", ErrReferenceNotFound, field)
	}
	return r, err
}

// semanticFields are the fields collapse compares (ADR-159 D4 Collapse), in
// order. seat_label and supersedes are deliberately absent: neither changes
// what is asked.
type semanticFields struct {
	Kind       Kind              `json:"kind"`
	Topic      string            `json:"topic"`
	Question   string            `json:"question"`
	Step       string            `json:"step"`
	Options    []Option          `json:"options"`
	Command    string            `json:"command"`
	Detail     string            `json:"detail"`
	Blocks     []Block           `json:"blocks"`
	RetireWhen []RetirePredicate `json:"retire_when"`
}

// semanticKey is the canonical JSON of the semantic fields. Options, blocks
// and retire_when compare in order; an absent and an empty list are equal.
func semanticKey(in *RaiseInput) (string, error) {
	s := semanticFields{
		Kind: in.Kind, Topic: in.Topic, Question: in.Question, Step: in.Step,
		Options: in.Options, Command: in.Command, Detail: in.Detail,
		Blocks: in.Blocks, RetireWhen: in.RetireWhen,
	}
	if len(s.Options) == 0 {
		s.Options = nil
	}
	if len(s.Blocks) == 0 {
		s.Blocks = nil
	}
	if len(s.RetireWhen) == 0 {
		s.RetireWhen = nil
	}
	b, err := json.Marshal(s)
	if err != nil {
		return "", fmt.Errorf("captainrequest: collapse key: %w", err)
	}
	return string(b), nil
}

// cloneInput deep-copies a raise body so canonicalizing it never writes
// through to the caller's slices.
func cloneInput(in *RaiseInput) *RaiseInput {
	c := *in
	c.Options = append([]Option(nil), in.Options...)
	c.Blocks = append([]Block(nil), in.Blocks...)
	c.RetireWhen = append([]RetirePredicate(nil), in.RetireWhen...)
	return &c
}
