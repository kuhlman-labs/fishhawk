package captainrequest

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
)

// The terminal operation names afterTerminalCheck receives.
const (
	opAnswer   = "answer"
	opWithdraw = "withdraw"
	opDismiss  = "dismiss"
	opRetire   = "retire"
)

// AnswerParams is one answer (ADR-159 D3).
//
// The Desk performs NO authorization. The caller (#5934) must refuse agent,
// run-bound, seat and dispatcher subjects, and must derive Actor (including
// CredentialKind), NotSittingCaptain and Confirmed server-side.
type AnswerParams struct {
	Account    *uuid.UUID
	Repository string
	ID         ID
	Actor      Actor
	Input      AnswerInput
	// NotSittingCaptain flags an answer from someone other than the sitting
	// captain (ADR-083 rule 6). Caller-derived.
	NotSittingCaptain bool
	// Confirmed is the client-asserted confirmation mark (ADR-159 D3).
	// Caller-derived; it confers nothing.
	Confirmed bool
}

// CloseParams is one withdrawal or dismissal (ADR-159 D4). Withdraw ignores
// NotSittingCaptain and Confirmed.
type CloseParams struct {
	Account           *uuid.UUID
	Repository        string
	ID                ID
	Actor             Actor
	Reason            CloseReason
	Note              string
	NotSittingCaptain bool
	Confirmed         bool
}

// Recheck re-reads a retirement predicate's authoritative source (ADR-159 D4
// Evaluation). It returns the evidence it saw and whether the predicate holds.
//
// Contract: Recheck runs under the request lock inside the Desk's transaction.
// It MUST be read-only and MUST take no advisory lock (either would break the
// documented lock order). Its context carries a deadline the Desk sets
// (Limits.RecheckTimeout, 5 s by default). A false result, an error, empty
// evidence, or an expired deadline retires nothing.
type Recheck func(ctx context.Context, tx pgx.Tx) (Evidence, bool, error)

// RetireParams is one retirement by the evaluator (evaluate.go). It runs as
// the system actor.
type RetireParams struct {
	Account    *uuid.UUID
	Repository string
	ID         ID
	// Predicate is the D4 predicate that fired. It must be one the request
	// declared in retire_when; PredicateSuperseded is the raise's path, not
	// Retire's.
	Predicate Predicate
	// Recheck is REQUIRED; nil is ErrInvalid.
	Recheck Recheck
}

// errNotRetired is the internal outcome of a Recheck that did not admit the
// retirement; it rolls the transaction back and Retire reports retired=false.
var errNotRetired = errors.New("captainrequest: predicate does not hold")

// closeCheck is an operation's own check, run under the request lock after the
// chain check admitted it. It returns the entry to append, or a refusal.
type closeCheck func(ctx context.Context, tx pgx.Tx, r *Request) (AppendParams, error)

// closeLocked is the ONE terminal-transition path. In a single tenant
// transaction it:
//
//  1. takes the request lock (requestLockKey), held through commit;
//  2. re-reads the request's entries from the CHAIN and folds them;
//  3. refuses ErrNotFound (an unknown ID, or another repository) or
//     ErrClosed (any terminal entry already on the chain: the first in chain
//     order wins, ADR-159 D4);
//  4. runs the op's own check;
//  5. appends the terminal entry;
//  6. projects with the monotonic Upsert of the post-append fold;
//
// and then, only AFTER that transaction committed, fires the Desk's
// request-terminal observer (the evaluator's request_closed cascade, ADR-159
// D4 Cascade), so the cascade runs in its own transactions and never holds
// this request's lock.
//
// Steps 1 and 3 are the SOLE terminal-ordering controls; the projection is
// never read to admit or refuse. Every refusal appends nothing.
func (d *Desk) closeLocked(ctx context.Context, account *uuid.UUID, repository string, id ID, op string, check closeCheck) (*Request, error) {
	var out *Request
	err := d.withTenant(ctx, account, func(tx pgx.Tx) error {
		if err := lockXact(ctx, tx, requestLockKey(account, id), "request"); err != nil {
			return err
		}
		r, err := loadRequest(ctx, tx, account, repository, id)
		if err != nil {
			return err
		}
		if !r.Open() {
			return fmt.Errorf("%w: %s is %s", ErrClosed, id, r.State)
		}
		if d.afterTerminalCheck != nil {
			d.afterTerminalCheck(ctx, op)
		}
		p, err := check(ctx, tx, r)
		if err != nil {
			return err
		}
		if _, err := appendEntry(ctx, tx, p); err != nil {
			return err
		}
		out, err = project(ctx, tx, account, repository, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	d.notifyTerminal(ctx, account, repository, id)
	return out, nil
}

// flags computes ADR-159 D3's marks: answered_by_raiser and
// non_session_credential from the actor, not_sitting_captain from the caller.
func flags(r *Request, a Actor, notSittingCaptain bool) Flags {
	return Flags{
		AnsweredByRaiser:     a.Subject == r.RaisedBySubject,
		NonSessionCredential: a.CredentialKind != identity.CredentialSession,
		NotSittingCaptain:    notSittingCaptain,
	}
}

func requireActor(a Actor) error {
	if a.Subject == "" {
		return &FieldError{Field: "actor.subject", Rule: RuleRequired}
	}
	if a.Kind == "" {
		return &FieldError{Field: "actor.kind", Rule: RuleRequired}
	}
	return nil
}

// Answer records one answer (ADR-159 D3). The form is validated against the
// request's kind and option count, read from the chain; the terminal state is
// answered (decision), done or declined (action). An invalid form appends
// nothing. The Desk performs NO authorization (see AnswerParams).
func (d *Desk) Answer(ctx context.Context, p AnswerParams) (*Request, error) {
	if err := requireActor(p.Actor); err != nil {
		return nil, err
	}
	return d.closeLocked(ctx, p.Account, p.Repository, p.ID, opAnswer, func(_ context.Context, _ pgx.Tx, r *Request) (AppendParams, error) {
		in, err := d.limits.ValidateAnswer(r.Raised.Kind, len(r.Raised.Options), p.Input)
		if err != nil {
			return AppendParams{}, err
		}
		return AppendParams{
			AccountID: p.Account, Category: CategoryAnswered, ActorKind: p.Actor.Kind, ActorSubject: p.Actor.Subject, At: d.now(),
			Payload: AnsweredPayload{
				PayloadRef: r.Raised.PayloadRef, Choice: in.Choice, Text: in.Text, Reason: in.Reason,
				CredentialKind: p.Actor.CredentialKind, Confirmed: p.Confirmed,
				Flags: flags(r, p.Actor, p.NotSittingCaptain),
			},
		}, nil
	})
}

// Withdraw closes a request by its raiser (ADR-159 D4), route withdraw. Only
// the raising subject is admitted (ErrNotRaiser otherwise): this is the ONLY
// identity check inside the package. The caller (#5934) still owns raise
// eligibility and the write:stages check.
func (d *Desk) Withdraw(ctx context.Context, p CloseParams) (*Request, error) {
	if err := requireActor(p.Actor); err != nil {
		return nil, err
	}
	if err := d.limits.ValidateClose(p.Reason, p.Note); err != nil {
		return nil, err
	}
	return d.closeLocked(ctx, p.Account, p.Repository, p.ID, opWithdraw, func(_ context.Context, _ pgx.Tx, r *Request) (AppendParams, error) {
		if p.Actor.Subject != r.RaisedBySubject {
			return AppendParams{}, fmt.Errorf("%w: %s", ErrNotRaiser, r.ID())
		}
		return AppendParams{
			AccountID: p.Account, Category: CategoryWithdrawn, ActorKind: p.Actor.Kind, ActorSubject: p.Actor.Subject, At: d.now(),
			Payload: WithdrawnPayload{PayloadRef: r.Raised.PayloadRef, Route: RouteWithdraw, Reason: p.Reason, Note: p.Note},
		}, nil
	})
}

// Dismiss closes a request by a human (ADR-159 D4), route dismiss, recording
// the actor kind, the credential kind, the confirmation mark and D3's flags.
// The Desk performs NO authorization (see AnswerParams).
func (d *Desk) Dismiss(ctx context.Context, p CloseParams) (*Request, error) {
	if err := requireActor(p.Actor); err != nil {
		return nil, err
	}
	if err := d.limits.ValidateClose(p.Reason, p.Note); err != nil {
		return nil, err
	}
	return d.closeLocked(ctx, p.Account, p.Repository, p.ID, opDismiss, func(_ context.Context, _ pgx.Tx, r *Request) (AppendParams, error) {
		return AppendParams{
			AccountID: p.Account, Category: CategoryDismissed, ActorKind: p.Actor.Kind, ActorSubject: p.Actor.Subject, At: d.now(),
			Payload: DismissedPayload{
				PayloadRef: r.Raised.PayloadRef, Route: RouteDismiss, Reason: p.Reason, Note: p.Note,
				CredentialKind: p.Actor.CredentialKind, Confirmed: p.Confirmed,
				Flags: flags(r, p.Actor, p.NotSittingCaptain),
			},
		}, nil
	})
}

// declares reports whether the request declared predicate in retire_when.
func declares(r *Request, predicate Predicate) bool {
	for _, w := range r.Raised.RetireWhen {
		if w.Predicate == predicate {
			return true
		}
	}
	return false
}

// Retire is the evaluator primitive (evaluate.go, ADR-159 D4 Evaluation). Under the
// request lock, after the chain check admits the request, it requires that the
// request declared p.Predicate, then runs p.Recheck with a context bounded by
// Limits.RecheckTimeout. It appends a system-actor captain_request_retired
// entry ONLY when Recheck returns true with non-empty evidence before the
// deadline. A false result returns (the open request, false, nil); a Recheck
// error, empty evidence or an expired deadline returns an error; each of
// these retires nothing.
//
// Recheck must be read-only and must take no advisory lock (see Recheck). The
// Desk performs NO authorization: only the evaluator may call Retire.
func (d *Desk) Retire(ctx context.Context, p RetireParams) (*Request, bool, error) {
	if p.Recheck == nil {
		return nil, false, &FieldError{Field: "recheck", Rule: RuleRequired}
	}
	if p.Predicate == PredicateSuperseded || !knownPredicate(p.Predicate) {
		return nil, false, &FieldError{Field: "predicate", Rule: RuleUnknown}
	}
	var open *Request
	r, err := d.closeLocked(ctx, p.Account, p.Repository, p.ID, opRetire, func(ctx context.Context, tx pgx.Tx, r *Request) (AppendParams, error) {
		if !declares(r, p.Predicate) {
			return AppendParams{}, &FieldError{Field: "predicate", Rule: RuleNotAllowed}
		}
		rctx, cancel := context.WithTimeout(ctx, d.limits.RecheckTimeout)
		defer cancel()
		ev, holds, err := p.Recheck(rctx, tx)
		if err != nil {
			return AppendParams{}, fmt.Errorf("captainrequest: retire %s: recheck: %w", r.ID(), err)
		}
		if rctx.Err() != nil {
			return AppendParams{}, fmt.Errorf("captainrequest: retire %s: recheck deadline: %w", r.ID(), rctx.Err())
		}
		if !holds {
			open = r
			return AppendParams{}, errNotRetired
		}
		if ev.Empty() {
			return AppendParams{}, &FieldError{Field: "evidence", Rule: RuleRequired}
		}
		return AppendParams{
			AccountID: p.Account, Category: CategoryRetired, ActorKind: audit.ActorSystem, ActorSubject: SystemSubject, At: d.now(),
			Payload: RetiredPayload{PayloadRef: r.Raised.PayloadRef, Predicate: p.Predicate, Evidence: ev},
		}, nil
	})
	if errors.Is(err, errNotRetired) {
		return open, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return r, true, nil
}
