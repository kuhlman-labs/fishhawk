package captainrequest

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

const raiserSubject = "agent:run-1"

var (
	raiser  = Actor{Subject: raiserSubject, Kind: audit.ActorAgent, CredentialKind: identity.CredentialStatic}
	captain = Actor{Subject: "github:alice", Kind: audit.ActorUser, CredentialKind: identity.CredentialSession}
)

// deskFixture is a Desk on a fresh database with one tenant account.
type deskFixture struct {
	pool *pgxpool.Pool
	desk *Desk
	acct *uuid.UUID
	next int64
}

func newDeskFixture(t *testing.T, opts Options) *deskFixture {
	t.Helper()
	pool := pgtest.NewPool(t)
	acct := newAccounts(t, pool, 1)[0]
	if opts.Now == nil {
		opts.Now = func() time.Time { return testBase }
	}
	return &deskFixture{pool: pool, desk: NewDesk(pool, opts), acct: &acct}
}

func decisionBody(repo string) *RaiseInput {
	return &RaiseInput{
		Kind: KindDecision, Repository: repo, Question: "Ship the migration first?",
		Options:    []Option{{Label: "yes", Recommended: true}, {Label: "no"}},
		RetireWhen: []RetirePredicate{{Predicate: PredicateRunMerged, Ref: "4f1c8f0e-8a43-4b5e-9a57-0c1f0f3c2a11"}},
	}
}

func actionBody(repo string) *RaiseInput {
	return &RaiseInput{Kind: KindAction, Repository: repo, Step: "Rotate the webhook secret"}
}

// seed appends a raised entry for in on the fixture account's chain, raised
// by raiserSubject, and projects it, as the raise does. The raise itself is
// raise.go's; the terminal tests need only a chain-open request.
func (f *deskFixture) seed(t *testing.T, in *RaiseInput) ID {
	t.Helper()
	f.next++
	id := ID{Kind: in.Kind, Number: f.next}
	ctx := context.Background()
	if err := f.desk.withTenant(ctx, f.acct, func(tx pgx.Tx) error {
		if _, err := appendEntry(ctx, tx, AppendParams{
			AccountID: f.acct, Category: CategoryRaised, ActorKind: raiser.Kind, ActorSubject: raiser.Subject,
			Payload: NewRaisedPayload(id, in), At: testBase,
		}); err != nil {
			return err
		}
		// Insert, not project: the seed must not share the code path the
		// terminal tests mutate.
		r, err := loadRequest(ctx, tx, f.acct, in.Repository, id)
		if err != nil {
			return err
		}
		return NewStore(tx).Insert(ctx, r.Row())
	}); err != nil {
		t.Fatalf("seed %s: %v", id, err)
	}
	return id
}

// terminalCount counts the committed terminal entries naming id on the
// CHAIN: the state the terminal-ordering controls protect.
func (f *deskFixture) terminalCount(t *testing.T, id ID) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_entries
		WHERE run_id IS NULL AND account_id IS NOT DISTINCT FROM $1
		  AND category IN ('captain_request_answered', 'captain_request_withdrawn',
		                   'captain_request_dismissed', 'captain_request_retired')
		  AND payload->>'kind' = $2 AND payload->>'number' = $3`,
		f.acct, string(id.Kind), strconv.FormatInt(id.Number, 10)).Scan(&n); err != nil {
		t.Fatalf("count terminal entries: %v", err)
	}
	return n
}

// head is the newest audit sequence: unchanged means nothing was appended.
func (f *deskFixture) head(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := f.pool.QueryRow(context.Background(), `SELECT COALESCE(MAX(sequence), 0) FROM audit_entries`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// row reads the projection row, or reports it missing.
func (f *deskFixture) row(t *testing.T, id ID) (Row, bool) {
	t.Helper()
	r, err := NewStore(f.pool).Get(context.Background(), f.acct, id)
	if errors.Is(err, ErrNotFound) {
		return Row{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return r, true
}

func recheckHolds(seq int64) Recheck {
	return func(context.Context, pgx.Tx) (Evidence, bool, error) { return Evidence{Sequence: seq}, true, nil }
}

func closeBy(f *deskFixture, a Actor, id ID) CloseParams {
	return CloseParams{Account: f.acct, Repository: "o/r", ID: id, Actor: a, Reason: CloseMoot, Note: "no longer needed"}
}

// TestDesk_SecondTerminalRefused: after an answer, a dismissal, a withdrawal
// and a retirement are each ErrClosed, and the CHAIN holds exactly one
// terminal entry. The projection is not consulted (C2), so this is the chain
// check's own test.
// COUNTERFACTUAL: delete the `!r.Open()` refusal in closeLocked -> each later
// op appends -> 4 terminal entries on the chain -> red.
func TestDesk_SecondTerminalRefused(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	id := f.seed(t, decisionBody("o/r"))
	if _, err := f.desk.Answer(ctx, AnswerParams{Account: f.acct, Repository: "o/r", ID: id, Actor: captain, Input: AnswerInput{Choice: "a"}}); err != nil {
		t.Fatalf("answer: %v", err)
	}
	if _, err := f.desk.Dismiss(ctx, closeBy(f, captain, id)); !errors.Is(err, ErrClosed) || Code(err) != CodeClosed {
		t.Errorf("dismiss after answer = %v, want ErrClosed", err)
	}
	if _, err := f.desk.Withdraw(ctx, closeBy(f, raiser, id)); !errors.Is(err, ErrClosed) {
		t.Errorf("withdraw after answer = %v, want ErrClosed", err)
	}
	if _, _, err := f.desk.Retire(ctx, RetireParams{Account: f.acct, Repository: "o/r", ID: id, Predicate: PredicateRunMerged, Recheck: recheckHolds(1)}); !errors.Is(err, ErrClosed) {
		t.Errorf("retire after answer = %v, want ErrClosed", err)
	}
	if n := f.terminalCount(t, id); n != 1 {
		t.Fatalf("chain holds %d terminal entries for %s, want exactly 1", n, id)
	}
	if got, err := f.desk.Get(ctx, f.acct, "o/r", id); err != nil || got.State != StateAnswered {
		t.Errorf("Get = %+v, %v; want answered", got, err)
	}
}

// TestDesk_RacingTerminalOps_ExactlyOneTerminal: answer, dismiss, withdraw and
// retire race on one request. The afterTerminalCheck barrier (approval
// condition C5) holds an op that passed the chain check until every OTHER op
// is either past its check too or observed waiting on THIS request's advisory
// lock in pg_locks (granted = false); 5 s is only a backstop. With the request
// lock, one op is inside and the other three wait, so the barrier releases at
// once, the winner commits, and the others re-read the chain and see its
// terminal entry. Exactly one terminal entry is committed.
// COUNTERFACTUAL: drop the requestLockKey acquisition in closeLocked -> all
// four pass the check together -> 4 terminal entries on the chain -> red.
func TestDesk_RacingTerminalOps_ExactlyOneTerminal(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	obs, err := pgx.Connect(ctx, f.pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = obs.Close(context.Background()) })

	for iter := 0; iter < 3; iter++ {
		id := f.seed(t, decisionBody("o/r"))
		key := uint64(requestLockKey(f.acct, id))
		var obsMu sync.Mutex
		waiting := func() int {
			obsMu.Lock()
			defer obsMu.Unlock()
			var n int
			if err := obs.QueryRow(ctx, `SELECT count(*) FROM pg_locks
				WHERE locktype = 'advisory' AND classid = $1::bigint::oid AND objid = $2::bigint::oid
				  AND objsubid = 1 AND NOT granted
				  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`,
				int64(key>>32), int64(key&0xffffffff)).Scan(&n); err != nil {
				t.Errorf("read pg_locks: %v", err)
				return 0
			}
			return n
		}
		ops := []func() error{
			func() error {
				_, err := f.desk.Answer(ctx, AnswerParams{Account: f.acct, Repository: "o/r", ID: id, Actor: captain, Input: AnswerInput{Choice: "B"}})
				return err
			},
			func() error { _, err := f.desk.Dismiss(ctx, closeBy(f, captain, id)); return err },
			func() error { _, err := f.desk.Withdraw(ctx, closeBy(f, raiser, id)); return err },
			func() error {
				_, _, err := f.desk.Retire(ctx, RetireParams{Account: f.acct, Repository: "o/r", ID: id, Predicate: PredicateRunMerged, Recheck: recheckHolds(1)})
				return err
			},
		}
		var passed, backstops atomic.Int32
		f.desk.afterTerminalCheck = func(context.Context, string) {
			passed.Add(1)
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if int(passed.Load())-1+waiting() >= len(ops)-1 {
					return
				}
				time.Sleep(2 * time.Millisecond)
			}
			backstops.Add(1)
		}
		errs := make([]error, len(ops))
		var wg sync.WaitGroup
		for i, op := range ops {
			wg.Add(1)
			go func() { defer wg.Done(); errs[i] = op() }()
		}
		wg.Wait()
		f.desk.afterTerminalCheck = nil

		ok := 0
		for i, err := range errs {
			switch {
			case err == nil:
				ok++
			case !errors.Is(err, ErrClosed):
				t.Errorf("iter %d op %d: %v, want nil or ErrClosed", iter, i, err)
			}
		}
		if n := f.terminalCount(t, id); n != 1 || ok != 1 {
			t.Fatalf("iter %d: chain holds %d terminal entries and %d ops succeeded, want exactly 1 of each", iter, n, ok)
		}
		if b := backstops.Load(); b != 0 {
			t.Logf("iter %d: barrier backstop fired %d times", iter, b)
		}
		got, err := f.desk.Get(ctx, f.acct, "o/r", id)
		if err != nil {
			t.Fatal(err)
		}
		if row, _ := f.row(t, id); !reflect.DeepEqual(row, got.Row()) {
			t.Errorf("iter %d: projection %+v != fold %+v", iter, row, got.Row())
		}
	}
}

// TestDesk_WithdrawOwnershipAndRoute: a withdrawal by another subject is
// ErrNotRaiser with ZERO terminal entries on the chain; the raiser's own
// withdrawal records route withdraw, the reason and the note.
// COUNTERFACTUAL: delete the ownership comparison in Withdraw -> another
// subject's withdrawn entry is appended -> red; skip ValidateClose in Withdraw
// -> the unknown reason appends -> red.
func TestDesk_WithdrawOwnershipAndRoute(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	id := f.seed(t, actionBody("o/r"))
	other := Actor{Subject: "agent:run-2", Kind: audit.ActorAgent, CredentialKind: identity.CredentialStatic}
	for _, a := range []Actor{other, captain} {
		if _, err := f.desk.Withdraw(ctx, closeBy(f, a, id)); !errors.Is(err, ErrNotRaiser) || Code(err) != CodeNotRaiser {
			t.Errorf("withdraw by %s = %v, want ErrNotRaiser", a.Subject, err)
		}
	}
	bad := closeBy(f, raiser, id)
	bad.Reason = "stale"
	if _, err := f.desk.Withdraw(ctx, bad); !errors.Is(err, ErrInvalid) {
		t.Errorf("withdraw with an unknown reason = %v, want ErrInvalid", err)
	}
	if n := f.terminalCount(t, id); n != 0 {
		t.Fatalf("refused withdrawals appended %d terminal entries", n)
	}
	p := closeBy(f, raiser, id)
	p.Reason, p.Note = CloseAnsweredElsewhere, "captain replied A2 done in chat"
	got, err := f.desk.Withdraw(ctx, p)
	if err != nil {
		t.Fatalf("raiser withdraw: %v", err)
	}
	want := WithdrawnPayload{PayloadRef: PayloadRef{Repository: "o/r", Kind: KindAction, Number: id.Number}, Route: RouteWithdraw, Reason: CloseAnsweredElsewhere, Note: p.Note}
	if got.State != StateWithdrawn || got.Withdrawn == nil || *got.Withdrawn != want {
		t.Fatalf("withdrawn = %s %+v, want %+v", got.State, got.Withdrawn, want)
	}
	if got.Terminal.ActorSubject != raiserSubject || got.Terminal.ActorKind != string(audit.ActorAgent) {
		t.Errorf("withdrawal actor = %s/%s, want the raiser", got.Terminal.ActorKind, got.Terminal.ActorSubject)
	}
}

// TestDesk_AnswerRecordsFlagsAndCredential: answered_by_raiser and
// non_session_credential are computed from the actor; not_sitting_captain and
// confirmed pass through; the credential kind is recorded; the choice is
// normalized and the state follows the kind and the choice.
// COUNTERFACTUAL: hard-code each computed flag false (or drop a passthrough)
// -> its row goes red.
func TestDesk_AnswerRecordsFlagsAndCredential(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	raiserSession := Actor{Subject: raiserSubject, Kind: audit.ActorUser, CredentialKind: identity.CredentialSession}
	for _, tc := range []struct {
		name      string
		body      *RaiseInput
		actor     Actor
		in        AnswerInput
		nsc, conf bool
		choice    string
		state     State
		flags     Flags
	}{
		{"captain session", decisionBody("o/r"), captain, AnswerInput{Choice: "b"}, false, false, "B", StateAnswered, Flags{}},
		{"raiser static", decisionBody("o/r"), raiser, AnswerInput{Choice: "A"}, false, false, "A", StateAnswered, Flags{AnsweredByRaiser: true, NonSessionCredential: true}},
		{"raiser session", decisionBody("o/r"), raiserSession, AnswerInput{Choice: "a"}, false, false, "A", StateAnswered, Flags{AnsweredByRaiser: true}},
		{"not sitting, confirmed", decisionBody("o/r"), captain, AnswerInput{Choice: "Other", Text: "both, in order"}, true, true, "other", StateAnswered, Flags{NotSittingCaptain: true}},
		{"empty credential kind", actionBody("o/r"), Actor{Subject: "github:bob", Kind: audit.ActorUser}, AnswerInput{Choice: "DONE"}, false, false, "done", StateDone, Flags{NonSessionCredential: true}},
		{"declined", actionBody("o/r"), captain, AnswerInput{Choice: "declined", Reason: "not this week"}, false, false, "declined", StateDeclined, Flags{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := f.seed(t, tc.body)
			got, err := f.desk.Answer(ctx, AnswerParams{Account: f.acct, Repository: "o/r", ID: id, Actor: tc.actor, Input: tc.in, NotSittingCaptain: tc.nsc, Confirmed: tc.conf})
			if err != nil {
				t.Fatal(err)
			}
			// Read back through the chain, not the returned value alone.
			chain, err := f.desk.Get(ctx, f.acct, "o/r", id)
			if err != nil {
				t.Fatal(err)
			}
			a := chain.Answered
			if a == nil || chain.State != tc.state || a.Choice != tc.choice || a.Flags != tc.flags ||
				a.Confirmed != tc.conf || a.CredentialKind != tc.actor.CredentialKind {
				t.Fatalf("answered = %s %+v, want %s choice %s flags %+v confirmed %v credential %q", chain.State, a, tc.state, tc.choice, tc.flags, tc.conf, tc.actor.CredentialKind)
			}
			if !reflect.DeepEqual(got, chain) {
				t.Errorf("returned request differs from the chain fold")
			}
		})
	}
}

// TestDesk_AnswerInvalidFormAppendsNothing: every invalid form is ErrInvalid
// and leaves the chain head unchanged; the request stays open.
// COUNTERFACTUAL: skip ValidateAnswer in Answer -> the invalid answers append
// -> head moves -> red; requireActor admits an empty subject or kind -> that
// answer appends -> red.
func TestDesk_AnswerInvalidFormAppendsNothing(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	dec := f.seed(t, decisionBody("o/r"))
	act := f.seed(t, actionBody("o/r"))
	head := f.head(t)
	for _, tc := range []struct {
		id ID
		in AnswerInput
	}{
		{dec, AnswerInput{Choice: "C"}},                   // a 2-option decision has no C
		{dec, AnswerInput{Choice: "done"}},                // an action word on a decision
		{dec, AnswerInput{Choice: "other"}},               // other needs text
		{dec, AnswerInput{Choice: "A", Text: "extra"}},    // an option takes no text
		{act, AnswerInput{Choice: "declined"}},            // declined needs a reason
		{act, AnswerInput{Choice: "A"}},                   // an option key on an action
		{act, AnswerInput{Choice: "done", Reason: "a`b"}}, // text rules on the reason
	} {
		if _, err := f.desk.Answer(ctx, AnswerParams{Account: f.acct, Repository: "o/r", ID: tc.id, Actor: captain, Input: tc.in}); !errors.Is(err, ErrInvalid) {
			t.Errorf("answer %s %+v = %v, want ErrInvalid", tc.id, tc.in, err)
		}
	}
	if _, err := f.desk.Answer(ctx, AnswerParams{Account: f.acct, Repository: "o/r", ID: dec, Actor: Actor{Kind: audit.ActorUser}, Input: AnswerInput{Choice: "A"}}); !errors.Is(err, ErrInvalid) {
		t.Errorf("answer without a subject = %v, want ErrInvalid", err)
	}
	if _, err := f.desk.Answer(ctx, AnswerParams{Account: f.acct, Repository: "o/r", ID: dec, Actor: Actor{Subject: "github:bob"}, Input: AnswerInput{Choice: "A"}}); !errors.Is(err, ErrInvalid) {
		t.Errorf("answer without an actor kind = %v, want ErrInvalid", err)
	}
	if got := f.head(t); got != head {
		t.Fatalf("invalid answers moved the chain head %d -> %d", head, got)
	}
}

// TestDesk_DismissRecordsRouteAndFlags: a dismissal records route dismiss,
// the reason, the note, the actor kind, the credential kind, the confirmation
// mark and D3's flags; an invalid reason or a missing note appends nothing.
// COUNTERFACTUAL: hard-code the dismissal's flags to Flags{} -> red; skip
// ValidateClose in Dismiss -> the invalid close appends -> red.
func TestDesk_DismissRecordsRouteAndFlags(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	id := f.seed(t, decisionBody("o/r"))
	head := f.head(t)
	for _, p := range []CloseParams{
		{Account: f.acct, Repository: "o/r", ID: id, Actor: captain, Reason: "stale", Note: "x"},
		{Account: f.acct, Repository: "o/r", ID: id, Actor: captain, Reason: CloseMoot},
	} {
		if _, err := f.desk.Dismiss(ctx, p); !errors.Is(err, ErrInvalid) {
			t.Errorf("dismiss %+v = %v, want ErrInvalid", p, err)
		}
	}
	if got := f.head(t); got != head {
		t.Fatalf("invalid dismissals moved the chain head")
	}
	tok := Actor{Subject: raiserSubject, Kind: audit.ActorUser, CredentialKind: identity.CredentialStatic}
	got, err := f.desk.Dismiss(ctx, CloseParams{Account: f.acct, Repository: "o/r", ID: id, Actor: tok, Reason: CloseMisaddressed, Note: "wrong repo", NotSittingCaptain: true, Confirmed: true})
	if err != nil {
		t.Fatal(err)
	}
	want := DismissedPayload{
		PayloadRef: PayloadRef{Repository: "o/r", Kind: KindDecision, Number: id.Number}, Route: RouteDismiss,
		Reason: CloseMisaddressed, Note: "wrong repo", CredentialKind: identity.CredentialStatic, Confirmed: true,
		Flags: Flags{AnsweredByRaiser: true, NonSessionCredential: true, NotSittingCaptain: true},
	}
	if got.State != StateDismissed || got.Dismissed == nil || *got.Dismissed != want || got.Terminal.ActorKind != string(audit.ActorUser) {
		t.Fatalf("dismissed = %s %+v (actor %s), want %+v", got.State, got.Dismissed, got.Terminal.ActorKind, want)
	}
}

// TestDesk_RetireRequiresRecheck: Retire appends a system-actor retirement
// ONLY when Recheck holds with evidence before its deadline, for a predicate
// the request declared. Each other outcome appends nothing.
// COUNTERFACTUAL: ignore the Recheck result (treat false as true) -> the
// false case retires -> red; drop the deadline check -> the slow case retires
// -> red; drop ev.Empty() -> the empty-evidence case retires -> red; drop
// declares() -> the undeclared predicate retires -> red; drop the nil check
// -> a nil Recheck panics -> red; drop the superseded refusal -> a request
// that declares superseded retires through Retire -> red.
func TestDesk_RetireRequiresRecheck(t *testing.T) {
	lim := DefaultLimits()
	lim.RecheckTimeout = 50 * time.Millisecond
	f := newDeskFixture(t, Options{Limits: lim})
	ctx := context.Background()
	retire := func(id ID, pred Predicate, rc Recheck) (*Request, bool, error) {
		return f.desk.Retire(ctx, RetireParams{Account: f.acct, Repository: "o/r", ID: id, Predicate: pred, Recheck: rc})
	}
	boom := errors.New("source unreadable")
	called := false
	for _, tc := range []struct {
		name  string
		pred  Predicate
		rc    Recheck
		check func(r *Request, retired bool, err error) bool
	}{
		{"nil recheck", PredicateRunMerged, nil, func(_ *Request, ok bool, err error) bool { return !ok && errors.Is(err, ErrInvalid) }},
		{"false", PredicateRunMerged, func(context.Context, pgx.Tx) (Evidence, bool, error) { return Evidence{Sequence: 9}, false, nil },
			func(r *Request, ok bool, err error) bool { return !ok && err == nil && r != nil && r.Open() }},
		{"error", PredicateRunMerged, func(context.Context, pgx.Tx) (Evidence, bool, error) { return Evidence{Sequence: 9}, true, boom },
			func(_ *Request, ok bool, err error) bool { return !ok && errors.Is(err, boom) }},
		{"empty evidence", PredicateRunMerged, func(context.Context, pgx.Tx) (Evidence, bool, error) {
			return Evidence{ObservedState: "merged"}, true, nil
		},
			func(_ *Request, ok bool, err error) bool { return !ok && errors.Is(err, ErrInvalid) }},
		{"deadline", PredicateRunMerged, func(context.Context, pgx.Tx) (Evidence, bool, error) {
			time.Sleep(150 * time.Millisecond) // ignores its context, then claims success
			return Evidence{Sequence: 9}, true, nil
		}, func(_ *Request, ok bool, err error) bool { return !ok && errors.Is(err, context.DeadlineExceeded) }},
		{"undeclared predicate", PredicateExpiresAt, func(context.Context, pgx.Tx) (Evidence, bool, error) {
			called = true
			return Evidence{Sequence: 9}, true, nil
		},
			func(_ *Request, ok bool, err error) bool { return !ok && errors.Is(err, ErrInvalid) && !called }},
		{"superseded is the raise's", PredicateSuperseded, recheckHolds(9), func(_ *Request, ok bool, err error) bool { return !ok && errors.Is(err, ErrInvalid) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The body declares the predicate under test (superseded included,
			// seeded past validation), so declares() cannot mask the
			// predicate-set check; the undeclared case uses a body without it.
			body := decisionBody("o/r")
			if tc.pred != PredicateExpiresAt {
				body.RetireWhen = []RetirePredicate{{Predicate: tc.pred, Ref: "4f1c8f0e-8a43-4b5e-9a57-0c1f0f3c2a11"}}
			}
			id := f.seed(t, body)
			r, ok, err := retire(id, tc.pred, tc.rc)
			if !tc.check(r, ok, err) {
				t.Errorf("retire = (%v, %v, %v)", r, ok, err)
			}
			if n := f.terminalCount(t, id); n != 0 {
				t.Errorf("%d terminal entries appended, want 0", n)
			}
		})
	}
	id := f.seed(t, decisionBody("o/r"))
	at := testBase.Add(time.Minute)
	ev := Evidence{ObservedState: "merged", ObservedAt: &at}
	r, ok, err := retire(id, PredicateRunMerged, func(ctx context.Context, tx pgx.Tx) (Evidence, bool, error) {
		if _, has := ctx.Deadline(); !has {
			return Evidence{}, false, errors.New("recheck context has no deadline")
		}
		return ev, true, nil
	})
	if err != nil || !ok {
		t.Fatalf("retire = %v, %v; want retired", ok, err)
	}
	if r.State != StateRetired || r.Retired == nil || r.Retired.Predicate != PredicateRunMerged ||
		r.Retired.Evidence.ObservedState != "merged" || !r.Retired.Evidence.ObservedAt.Equal(at) ||
		r.Terminal.ActorKind != string(audit.ActorSystem) || r.Terminal.ActorSubject != SystemSubject {
		t.Fatalf("retired = %+v %+v", r.Retired, r.Terminal)
	}
	if n := f.terminalCount(t, id); n != 1 {
		t.Fatalf("%d terminal entries, want 1", n)
	}
}

// TestDesk_GetRefusesOtherRepository: Get and every terminal op return the
// same ErrNotFound for an ID qualified by another repository as for an
// unknown ID, and append nothing.
// COUNTERFACTUAL: drop the repository comparison in loadRequest -> Get
// returns the request and the dismissal appends -> red.
func TestDesk_GetRefusesOtherRepository(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	id := f.seed(t, decisionBody("o/r"))
	head := f.head(t)
	for _, tc := range []struct {
		repo string
		id   ID
	}{{"o/other", id}, {"o/r", ID{Kind: KindDecision, Number: 99}}, {"o/r", ID{Kind: KindAction, Number: id.Number}}} {
		if r, err := f.desk.Get(ctx, f.acct, tc.repo, tc.id); !errors.Is(err, ErrNotFound) || Code(err) != CodeNotFound || r != nil {
			t.Errorf("Get(%s %s) = %v, %v; want ErrNotFound", tc.repo, tc.id, r, err)
		}
		p := closeBy(f, captain, tc.id)
		p.Repository = tc.repo
		if _, err := f.desk.Dismiss(ctx, p); !errors.Is(err, ErrNotFound) {
			t.Errorf("Dismiss(%s %s) = %v, want ErrNotFound", tc.repo, tc.id, err)
		}
	}
	if _, err := f.desk.Get(ctx, nil, "o/r", id); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get from the untenanted partition = %v, want ErrNotFound", err)
	}
	if got := f.head(t); got != head {
		t.Fatalf("refusals moved the chain head")
	}
	if r, err := f.desk.Get(ctx, f.acct, "o/r", id); err != nil || r.ID() != id || !r.Open() {
		t.Fatalf("Get(o/r %s) = %+v, %v", id, r, err)
	}
}

// TestDesk_GetWritesNothing: Get appends no entry and repairs no projection
// (ADR-159 D4: admitted reads write nothing).
// COUNTERFACTUAL: make Get project (call project instead of loadRequest) ->
// the truncated row reappears -> red.
func TestDesk_GetWritesNothing(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	id := f.seed(t, decisionBody("o/r"))
	if err := NewStore(f.pool).Truncate(ctx); err != nil {
		t.Fatal(err)
	}
	head := f.head(t)
	if _, err := f.desk.Get(ctx, f.acct, "o/r", id); err != nil {
		t.Fatal(err)
	}
	if got := f.head(t); got != head {
		t.Errorf("Get moved the chain head %d -> %d", head, got)
	}
	if _, ok := f.row(t, id); ok {
		t.Errorf("Get wrote a projection row")
	}
}

// TestDesk_TerminalOpAfterTruncateReprojects (approval condition C2): with
// the projection truncated, Answer, Withdraw, Dismiss and Retire each succeed
// on chain-open requests, and each projection row equals Get's fold.
// COUNTERFACTUAL: restore a pending-only close in project (UPDATE ... WHERE
// state = 'open', zero rows -> ErrNotFound) -> every op is refused -> red.
func TestDesk_TerminalOpAfterTruncateReprojects(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	ids := []ID{f.seed(t, decisionBody("o/r")), f.seed(t, actionBody("o/r")), f.seed(t, decisionBody("o/r")), f.seed(t, decisionBody("o/r"))}
	if err := NewStore(f.pool).Truncate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.desk.Answer(ctx, AnswerParams{Account: f.acct, Repository: "o/r", ID: ids[0], Actor: captain, Input: AnswerInput{Choice: "A"}}); err != nil {
		t.Errorf("answer: %v", err)
	}
	if _, err := f.desk.Withdraw(ctx, closeBy(f, raiser, ids[1])); err != nil {
		t.Errorf("withdraw: %v", err)
	}
	if _, err := f.desk.Dismiss(ctx, closeBy(f, captain, ids[2])); err != nil {
		t.Errorf("dismiss: %v", err)
	}
	if _, _, err := f.desk.Retire(ctx, RetireParams{Account: f.acct, Repository: "o/r", ID: ids[3], Predicate: PredicateRunMerged, Recheck: recheckHolds(1)}); err != nil {
		t.Errorf("retire: %v", err)
	}
	for i, id := range ids {
		r, err := f.desk.Get(ctx, f.acct, "o/r", id)
		if err != nil {
			t.Fatal(err)
		}
		row, ok := f.row(t, id)
		if !ok || !reflect.DeepEqual(row, r.Row()) || r.Open() {
			t.Errorf("op %d: projection %+v (present %v), want the fold's %+v", i, row, ok, r.Row())
		}
	}
}

// TestLockKeys_DomainSeparated (pure): the three lock-key spaces are
// disjoint, the account is part of every key, and length-prefixed parts
// cannot be re-split into another key.
// COUNTERFACTUAL: drop the length prefix in lockKey -> ("o/ab", "c") and
// ("o/a", "bc") collide -> red; drop the account -> the untenanted and
// tenant keys collide -> red.
func TestLockKeys_DomainSeparated(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	keys := map[int64]string{}
	add := func(name string, k int64) {
		if prior, dup := keys[k]; dup {
			t.Errorf("lock key collision: %s and %s", prior, name)
		}
		keys[k] = name
	}
	add("subject a o/ab c", subjectLockKey(&a, "o/ab", "c"))
	add("subject a o/a bc", subjectLockKey(&a, "o/a", "bc"))
	add("subject b o/a bc", subjectLockKey(&b, "o/a", "bc"))
	add("subject nil o/a bc", subjectLockKey(nil, "o/a", "bc"))
	add("request a D1", requestLockKey(&a, ID{KindDecision, 1}))
	add("request a A1", requestLockKey(&a, ID{KindAction, 1}))
	add("request a D11", requestLockKey(&a, ID{KindDecision, 11}))
	add("request nil D1", requestLockKey(nil, ID{KindDecision, 1}))
	add("alloc a decision", allocLockKey(&a, KindDecision))
	add("alloc a action", allocLockKey(&a, KindAction))
	add("alloc b decision", allocLockKey(&b, KindDecision))
	add("alloc nil decision", allocLockKey(nil, KindDecision))
	if lockKey(allocLockDomain, &a, "decision") == lockKey(requestLockDomain, &a, "decision") {
		t.Error("alloc and request domains share a key")
	}
	a2 := a // a distinct pointer to the same account
	if requestLockKey(&a, ID{KindDecision, 1}) != requestLockKey(&a2, ID{KindDecision, 1}) {
		t.Error("lock key depends on the account pointer, not its value")
	}
}

// TestNewDesk_DefaultsAndNoHooks (pure): zero Options select DefaultLimits
// and time.Now, and production Desks carry no test hook.
func TestNewDesk_DefaultsAndNoHooks(t *testing.T) {
	d := NewDesk(nil, Options{})
	if d.Limits() != DefaultLimits() || d.now == nil {
		t.Fatalf("NewDesk defaults = %+v", d.Limits())
	}
	if d.afterTerminalCheck != nil || d.afterChainRead != nil || d.afterCounterRead != nil || d.afterRaisedAppend != nil {
		t.Fatal("a production Desk carries a test hook")
	}
	lim := DefaultLimits()
	lim.Cap = 3
	if got := NewDesk(nil, Options{Limits: lim}).Limits(); got != lim {
		t.Errorf("Limits = %+v, want %+v", got, lim)
	}
}

// TestDesk_TerminalObserverFiresAfterCommit (ADR-159 D4 Cascade): the
// request-terminal observer fires once per successful terminal operation,
// AFTER its transaction committed (a pool read inside the observer already
// sees the request closed), and a refused operation fires nothing.
// COUNTERFACTUAL: fire the observer inside closeLocked's transaction -> the
// pool read sees the request open -> red; fire it on a refusal -> 2 calls ->
// red.
func TestDesk_TerminalObserverFiresAfterCommit(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	id := f.seed(t, actionBody("o/r"))
	var (
		calls   int
		sawOpen bool
	)
	f.desk.setTerminalObserver(func(ctx context.Context, account *uuid.UUID, repository string, got ID) {
		calls++
		r, err := loadRequest(ctx, f.pool, account, repository, got)
		if err != nil || r.Open() {
			sawOpen = true
		}
	})
	if _, err := f.desk.Withdraw(ctx, closeBy(f, raiser, id)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.desk.Dismiss(ctx, closeBy(f, captain, id)); !errors.Is(err, ErrClosed) {
		t.Fatalf("second close: %v, want ErrClosed", err)
	}
	if calls != 1 || sawOpen {
		t.Fatalf("observer calls %d (saw open %v), want 1 after commit", calls, sawOpen)
	}
}
