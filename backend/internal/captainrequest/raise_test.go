package captainrequest

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
)

var otherRaiser = Actor{Subject: "agent:run-2", Kind: audit.ActorAgent, CredentialKind: identity.CredentialStatic}

// qBody is a decision body with no references, so a raise needs no seeded
// run or campaign.
func qBody(repo, question string) *RaiseInput {
	return &RaiseInput{
		Kind: KindDecision, Repository: repo, Question: question,
		Options: []Option{{Label: "yes", Recommended: true}, {Label: "no"}},
	}
}

func capLimits(n int) Options {
	l := DefaultLimits()
	l.Cap = n
	return Options{Limits: l}
}

func (f *deskFixture) raiseAs(a Actor, in *RaiseInput) (*RaiseResult, error) {
	return f.desk.Raise(context.Background(), RaiseParams{AccountID: f.acct, Actor: a, Input: in})
}

func (f *deskFixture) mustRaise(t *testing.T, a Actor, in *RaiseInput) *Request {
	t.Helper()
	res, err := f.raiseAs(a, in)
	if err != nil {
		t.Fatalf("raise %q: %v", in.Question+in.Step, err)
	}
	if res.Collapsed {
		t.Fatalf("raise %q collapsed into %s", in.Question+in.Step, res.Request.ID())
	}
	return res.Request
}

// raisedCount counts the committed captain_request_raised entries of the
// fixture account on the CHAIN: the state the raise controls protect.
func (f *deskFixture) raisedCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_entries
		WHERE run_id IS NULL AND account_id IS NOT DISTINCT FROM $1 AND category = 'captain_request_raised'`,
		f.acct).Scan(&n); err != nil {
		t.Fatalf("count raised entries: %v", err)
	}
	return n
}

// openCount counts the fixture subject's open requests in repo by the fold.
func (f *deskFixture) openIDs(t *testing.T, repo, subject string) []ID {
	t.Helper()
	entries, err := readRepositoryEntries(context.Background(), f.pool, f.acct, repo)
	if err != nil {
		t.Fatal(err)
	}
	folded, err := fold(entries)
	if err != nil {
		t.Fatal(err)
	}
	var out []ID
	for _, r := range folded.Requests {
		if r.Open() && r.RaisedBySubject == subject {
			out = append(out, r.ID())
		}
	}
	return out
}

// assertProjected asserts the projection row equals Get's fold.
func (f *deskFixture) assertProjected(t *testing.T, repo string, id ID) *Request {
	t.Helper()
	r, err := f.desk.Get(context.Background(), f.acct, repo, id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	if row, ok := f.row(t, id); !ok || !reflect.DeepEqual(row, r.Row()) {
		t.Errorf("%s: projection %+v (present %v), want the fold's %+v", id, row, ok, r.Row())
	}
	return r
}

func seedRun(t *testing.T, pool *pgxpool.Pool, account *uuid.UUID, repo string) string {
	t.Helper()
	id := uuid.New()
	if _, err := pool.Exec(context.Background(), `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, account_id)
		VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'running', $3)`, id, repo, account); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	return id.String()
}

func seedCampaign(t *testing.T, pool *pgxpool.Pool, account *uuid.UUID, repo string) string {
	t.Helper()
	id := uuid.New()
	if _, err := pool.Exec(context.Background(), `INSERT INTO campaigns (id, repo, epic_ref, state, account_id)
		VALUES ($1, $2, 'issue:1', 'running', $3)`, id, repo, account); err != nil {
		t.Fatalf("seed campaign: %v", err)
	}
	return id.String()
}

// TestDesk_Raise_AllocatesPerAccountAndKind (ADR-159 D1): one counter per
// account and kind, across repositories: D1, D2 (another repository), A1;
// another account and the untenanted partition each start at D1. Each new
// row is projected and equals Get's fold.
// COUNTERFACTUAL: pass KindDecision to maxNumber for every kind -> the action
// is A3 -> red; pass a nil account to maxNumber -> every account reads the
// untenanted counter, so the second raise re-allocates D1 -> red.
func TestDesk_Raise_AllocatesPerAccountAndKind(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	got := []ID{
		f.mustRaise(t, raiser, qBody("o/r", "First?")).ID(),
		f.mustRaise(t, otherRaiser, qBody("o/other", "Second?")).ID(),
		f.mustRaise(t, raiser, actionBody("o/r")).ID(),
	}
	want := []ID{{KindDecision, 1}, {KindDecision, 2}, {KindAction, 1}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("IDs = %v, want %v", got, want)
	}
	f.assertProjected(t, "o/r", want[0])
	f.assertProjected(t, "o/other", want[1])
	f.assertProjected(t, "o/r", want[2])

	other := newAccounts(t, f.pool, 1)[0]
	for _, acct := range []*uuid.UUID{&other, nil} {
		res, err := f.desk.Raise(ctx, RaiseParams{AccountID: acct, Actor: raiser, Input: qBody("o/r", "First?")})
		if err != nil {
			t.Fatalf("raise in account %v: %v", acct, err)
		}
		if res.Request.ID() != (ID{KindDecision, 1}) || res.Collapsed {
			t.Errorf("account %v: got %s collapsed=%v, want a new D1", acct, res.Request.ID(), res.Collapsed)
		}
	}
}

// TestDesk_Raise_AllocatesPastNine (approval condition C3): with raised D9
// and D10 already on the chain, the next raise is D11.
// COUNTERFACTUAL: compare as text in maxNumberSQL (MAX(payload->>'number'))
// -> "9" -> the raise allocates D10, which is already on the chain -> red.
func TestDesk_Raise_AllocatesPastNine(t *testing.T) {
	f := newDeskFixture(t, Options{})
	seedEntry(t, f.pool, f.acct, CategoryRaised, "agent:seed", testBase, raisedJSON("o/seed", KindDecision, 9))
	seedEntry(t, f.pool, f.acct, CategoryRaised, "agent:seed", testBase, raisedJSON("o/seed", KindDecision, 10))
	res, err := f.raiseAs(raiser, qBody("o/r", "Past nine?"))
	if err != nil {
		t.Fatalf("raise: %v", err)
	}
	if res.Request.ID() != (ID{KindDecision, 11}) {
		t.Errorf("ID = %s, want D11", res.Request.ID())
	}
}

// TestDesk_Raise_CounterReadsTheChain: after D1 and D2, the projection is
// truncated; the next raise is still D3, because the counter is the chain's.
// COUNTERFACTUAL: read the MAX from captain_requests in raiseTx -> D1 ->
// red.
func TestDesk_Raise_CounterReadsTheChain(t *testing.T) {
	f := newDeskFixture(t, Options{})
	f.mustRaise(t, raiser, qBody("o/r", "One?"))
	f.mustRaise(t, raiser, qBody("o/r", "Two?"))
	if err := NewStore(f.pool).Truncate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if id := f.mustRaise(t, raiser, qBody("o/r", "Three?")).ID(); id != (ID{KindDecision, 3}) {
		t.Errorf("ID = %s, want D3", id)
	}
}

// TestDesk_Raise_CollapseIdentical (ADR-159 D4 Collapse): an identical raise
// by the same subject returns the open request with Collapsed = true and
// appends nothing. seat_label is not a semantic field.
// COUNTERFACTUAL: delete the collapse match in raiseTx -> the topic-less
// identical raise appends a second raised entry (and the topical one is
// refused ErrTopicOpen) -> red.
func TestDesk_Raise_CollapseIdentical(t *testing.T) {
	f := newDeskFixture(t, Options{})
	body := qBody("o/r", "Collapse?")
	body.Detail = "line one\nline two"
	body.Topic = "t"
	first := f.mustRaise(t, raiser, body)
	head := f.head(t)

	again := qBody("o/r", "Collapse?")
	again.Detail = "line one\nline two"
	again.Topic = "t"
	again.SeatLabel = "C10 first officer"
	res, err := f.raiseAs(raiser, again)
	switch {
	case err != nil:
		t.Errorf("identical raise: %v", err)
	case !res.Collapsed || res.Request.ID() != first.ID():
		t.Errorf("identical raise = %s collapsed=%v, want %s collapsed", res.Request.ID(), res.Collapsed, first.ID())
	}
	if n := f.raisedCount(t); n != 1 || f.head(t) != head {
		t.Errorf("chain holds %d raised entries (head %d -> %d), want 1 and no append", n, head, f.head(t))
	}

	// Without a topic the topic check cannot mask a missing collapse: the
	// identical raise must still append nothing.
	plain := f.mustRaise(t, raiser, qBody("o/r", "No topic?"))
	res, err = f.raiseAs(raiser, qBody("o/r", "No topic?"))
	if err != nil || !res.Collapsed || res.Request.ID() != plain.ID() {
		t.Errorf("identical topic-less raise = %+v, %v; want %s collapsed", res, err, plain.ID())
	}
	if n := f.raisedCount(t); n != 2 {
		t.Errorf("chain holds %d raised entries, want 2", n)
	}
}

// TestDesk_Raise_ChangedFieldDoesNotCollapse: a raise that differs from an
// open request in any one semantic field is a new request.
// COUNTERFACTUAL: drop Detail from semanticKey -> the changed-detail raise
// collapses -> red (executed); dropping each other field reddens its row the
// same way.
func TestDesk_Raise_ChangedFieldDoesNotCollapse(t *testing.T) {
	f := newDeskFixture(t, Options{})
	base := func() *RaiseInput {
		b := qBody("o/r", "Base?")
		b.Detail = "d"
		return b
	}
	f.mustRaise(t, raiser, base())
	future := testBase.Add(time.Hour).Format(time.RFC3339)
	cases := map[string]func(*RaiseInput){
		"detail":      func(b *RaiseInput) { b.Detail = "d2" },
		"question":    func(b *RaiseInput) { b.Question = "Base!" },
		"recommended": func(b *RaiseInput) { b.Options = []Option{{Label: "yes"}, {Label: "no", Recommended: true}} },
		"label":       func(b *RaiseInput) { b.Options = []Option{{Label: "yes", Recommended: true}, {Label: "nope"}} },
		"blocks":      func(b *RaiseInput) { b.Blocks = []Block{{Kind: BlockIssue, Ref: "12"}} },
		"retire_when": func(b *RaiseInput) { b.RetireWhen = []RetirePredicate{{Predicate: PredicateExpiresAt, At: future}} },
		"topic":       func(b *RaiseInput) { b.Topic = "new-topic" },
	}
	for name, mutate := range cases {
		b := base()
		mutate(b)
		res, err := f.raiseAs(raiser, b)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if res.Collapsed {
			t.Errorf("%s: a changed raise collapsed into %s", name, res.Request.ID())
		}
	}
}

// TestDesk_Raise_CollapseScope: a raise by another subject never collapses,
// and a closed request is never a collapse target.
// COUNTERFACTUAL: drop the subject filter on `mine` -> the other subject's
// raise collapses -> red; drop the Open() filter -> the raise after the
// withdrawal collapses into the withdrawn request -> red.
func TestDesk_Raise_CollapseScope(t *testing.T) {
	f := newDeskFixture(t, Options{})
	first := f.mustRaise(t, raiser, qBody("o/r", "Scope?"))
	if res, err := f.raiseAs(otherRaiser, qBody("o/r", "Scope?")); err != nil || res.Collapsed {
		t.Fatalf("other subject's identical raise = %+v, %v; want a new request", res, err)
	}
	if _, err := f.desk.Withdraw(context.Background(), closeBy(f, raiser, first.ID())); err != nil {
		t.Fatal(err)
	}
	res, err := f.raiseAs(raiser, qBody("o/r", "Scope?"))
	if err != nil || res.Collapsed || res.Request.ID() == first.ID() {
		t.Fatalf("raise after withdrawal = %+v, %v; want a new request", res, err)
	}
	if n := f.raisedCount(t); n != 3 {
		t.Errorf("chain holds %d raised entries, want 3", n)
	}
}

// TestDesk_Raise_TopicOpenRefusedUnlessSuperseding (ADR-159 D4): a differing
// raise on an open topic is ErrTopicOpen and appends nothing; the same topic
// in another repository or by another subject is admitted; two raises
// without a topic never conflict; naming the open request in supersedes is
// admitted and retires it.
// COUNTERFACTUAL: delete the topic check -> the conflicting raise is
// admitted -> red; treat "" as a topic (drop `in.Topic != ""`) -> the second
// empty-topic raise is refused -> red.
func TestDesk_Raise_TopicOpenRefusedUnlessSuperseding(t *testing.T) {
	f := newDeskFixture(t, Options{})
	withTopic := func(repo, q, topic string) *RaiseInput {
		b := qBody(repo, q)
		b.Topic = topic
		return b
	}
	a := f.mustRaise(t, raiser, withTopic("o/r", "First?", "deploy"))
	before := f.raisedCount(t)
	if _, err := f.raiseAs(raiser, withTopic("o/r", "Second?", "deploy")); !errors.Is(err, ErrTopicOpen) {
		t.Fatalf("conflicting topic: err = %v, want ErrTopicOpen", err)
	}
	if n := f.raisedCount(t); n != before {
		t.Fatalf("refused raise appended: %d -> %d raised entries", before, n)
	}
	f.mustRaise(t, raiser, withTopic("o/other", "Second?", "deploy"))
	f.mustRaise(t, otherRaiser, withTopic("o/r", "Second?", "deploy"))
	f.mustRaise(t, raiser, qBody("o/r", "No topic one?"))
	f.mustRaise(t, raiser, qBody("o/r", "No topic two?"))

	sup := withTopic("o/r", "Second?", "deploy")
	sup.Supersedes = a.ID().String()
	b := f.mustRaise(t, raiser, sup)
	if r := f.assertProjected(t, "o/r", a.ID()); r.State != StateRetired || r.Retired.SupersededBy != b.ID().String() {
		t.Errorf("superseded request = %s %+v, want retired by %s", r.State, r.Retired, b.ID())
	}
}

// TestDesk_Raise_CapAtLimitAndOneOver (ADR-159 D2, Cap = 3): three open
// requests are admitted and the fourth is ErrCapReached with nothing
// appended; another subject and another repository are separate scopes; a
// withdrawal frees a slot.
// COUNTERFACTUAL: `>=` to `>` in the cap check -> the fourth is admitted ->
// red.
func TestDesk_Raise_CapAtLimitAndOneOver(t *testing.T) {
	f := newDeskFixture(t, capLimits(3))
	var ids []ID
	for _, q := range []string{"One?", "Two?", "Three?"} {
		ids = append(ids, f.mustRaise(t, raiser, qBody("o/r", q)).ID())
	}
	if _, err := f.raiseAs(raiser, qBody("o/r", "Four?")); !errors.Is(err, ErrCapReached) {
		t.Fatalf("fourth raise: err = %v, want ErrCapReached", err)
	}
	if n := f.raisedCount(t); n != 3 {
		t.Fatalf("chain holds %d raised entries, want 3", n)
	}
	f.mustRaise(t, otherRaiser, qBody("o/r", "Four?"))
	f.mustRaise(t, raiser, qBody("o/other", "Four?"))
	if _, err := f.desk.Withdraw(context.Background(), closeBy(f, raiser, ids[0])); err != nil {
		t.Fatal(err)
	}
	f.mustRaise(t, raiser, qBody("o/r", "Four?"))
	if open := f.openIDs(t, "o/r", raiserSubject); len(open) != 3 {
		t.Errorf("open = %v, want 3", open)
	}
}

// TestDesk_Raise_CollapseCheckedBeforeCap (ADR-159 D4): at the cap, an
// identical raise returns the existing request.
// COUNTERFACTUAL: move the cap check before collapse -> ErrCapReached ->
// red.
func TestDesk_Raise_CollapseCheckedBeforeCap(t *testing.T) {
	f := newDeskFixture(t, capLimits(3))
	first := f.mustRaise(t, raiser, qBody("o/r", "One?"))
	f.mustRaise(t, raiser, qBody("o/r", "Two?"))
	f.mustRaise(t, raiser, qBody("o/r", "Three?"))
	res, err := f.raiseAs(raiser, qBody("o/r", "One?"))
	if err != nil || !res.Collapsed || res.Request.ID() != first.ID() {
		t.Fatalf("identical raise at the cap = %+v, %v; want %s collapsed", res, err, first.ID())
	}
}

// TestDesk_Raise_SupersedingAtCapAdmitted (ADR-159 D4): at the cap, a raise
// superseding one of the subject's open requests is admitted, and the open
// count is unchanged.
// COUNTERFACTUAL: drop the `target == nil` exemption -> ErrCapReached -> red.
func TestDesk_Raise_SupersedingAtCapAdmitted(t *testing.T) {
	f := newDeskFixture(t, capLimits(3))
	first := f.mustRaise(t, raiser, qBody("o/r", "One?"))
	f.mustRaise(t, raiser, qBody("o/r", "Two?"))
	f.mustRaise(t, raiser, qBody("o/r", "Three?"))
	sup := qBody("o/r", "One, revised?")
	sup.Supersedes = first.ID().String()
	res, err := f.raiseAs(raiser, sup)
	if err != nil {
		t.Fatalf("superseding raise at the cap: %v", err)
	}
	if open := f.openIDs(t, "o/r", raiserSubject); len(open) != 3 {
		t.Errorf("open = %v, want 3", open)
	}
	if r := f.assertProjected(t, "o/r", first.ID()); r.State != StateRetired {
		t.Errorf("superseded request is %s, want retired", r.State)
	}
	f.assertProjected(t, "o/r", res.Request.ID())
}

// TestDesk_Raise_SupersessionAtomic (ADR-159 D4): the superseded request
// retires in the SAME transaction as the new raise. A failure after both
// appends leaves NEITHER entry on the chain; on success the retired entry is
// a system-actor entry naming the new request, with the raised entry's
// sequence as evidence.
// COUNTERFACTUAL: append the retirement in its own committed transaction ->
// the failed raise leaves A's retired entry on the chain -> red.
func TestDesk_Raise_SupersessionAtomic(t *testing.T) {
	f := newDeskFixture(t, Options{})
	a := f.mustRaise(t, raiser, qBody("o/r", "Old?"))
	sup := qBody("o/r", "New?")
	sup.Supersedes = a.ID().String()

	boom := errors.New("injected failure after the appends")
	f.desk.afterRaisedAppend = func(context.Context) error { return boom }
	if _, err := f.raiseAs(raiser, sup); !errors.Is(err, boom) {
		t.Fatalf("raise with a failing hook: err = %v, want the injected failure", err)
	}
	f.desk.afterRaisedAppend = nil
	if n, m := f.raisedCount(t), f.terminalCount(t, a.ID()); n != 1 || m != 0 {
		t.Fatalf("after a failed supersession the chain holds %d raised and %d terminal entries for %s, want 1 and 0", n, m, a.ID())
	}

	b := f.mustRaise(t, raiser, sup)
	r := f.assertProjected(t, "o/r", a.ID())
	if r.State != StateRetired || r.Retired.Predicate != PredicateSuperseded || r.Retired.SupersededBy != b.ID().String() ||
		r.Retired.Evidence.Sequence != b.RaisedSequence || r.Terminal.ActorSubject != SystemSubject || r.Terminal.ActorKind != string(audit.ActorSystem) {
		t.Errorf("superseded request = %s %+v %+v, want retired superseded by %s at evidence %d by the system actor", r.State, r.Retired, r.Terminal, b.ID(), b.RaisedSequence)
	}
	if b.Raised.Supersedes != a.ID().String() {
		t.Errorf("new request supersedes %q, want %s", b.Raised.Supersedes, a.ID())
	}
}

// TestDesk_Raise_SupersedingLosesToAnswer (ADR-159 D4): once the target is
// answered, a superseding raise is ErrClosed and creates nothing. The racing
// variant is in raise_race_test.go.
// COUNTERFACTUAL: delete the `!t.Open()` refusal in lockTarget -> the new
// request is raised (2 raised entries on the CHAIN) -> red.
func TestDesk_Raise_SupersedingLosesToAnswer(t *testing.T) {
	f := newDeskFixture(t, Options{})
	a := f.mustRaise(t, raiser, qBody("o/r", "Old?"))
	if _, err := f.desk.Answer(context.Background(), AnswerParams{Account: f.acct, Repository: "o/r", ID: a.ID(), Actor: captain, Input: AnswerInput{Choice: "A"}}); err != nil {
		t.Fatal(err)
	}
	sup := qBody("o/r", "New?")
	sup.Supersedes = a.ID().String()
	if _, err := f.raiseAs(raiser, sup); !errors.Is(err, ErrClosed) {
		t.Fatalf("superseding an answered request: err = %v, want ErrClosed", err)
	}
	if n, m := f.raisedCount(t), f.terminalCount(t, a.ID()); n != 1 || m != 1 {
		t.Errorf("chain holds %d raised and %d terminal entries, want 1 and 1", n, m)
	}
}

// TestDesk_Raise_SupersedeOtherSubjectOrRepoRefused (ADR-159 D4, D5): only
// the raising subject supersedes (ErrNotRaiser); a target in another
// repository and an unknown target are the same ErrNotFound; each refusal
// appends nothing.
// COUNTERFACTUAL: delete the subject comparison in lockTarget -> the other
// subject's raise is admitted -> red.
func TestDesk_Raise_SupersedeOtherSubjectOrRepoRefused(t *testing.T) {
	f := newDeskFixture(t, Options{})
	a := f.mustRaise(t, raiser, qBody("o/r", "Old?"))
	cases := []struct {
		name  string
		actor Actor
		repo  string
		ref   string
		want  error
	}{
		{"other subject", otherRaiser, "o/r", a.ID().String(), ErrNotRaiser},
		{"other repository", raiser, "o/other", a.ID().String(), ErrNotFound},
		{"unknown", raiser, "o/r", "D99", ErrNotFound},
	}
	for _, c := range cases {
		b := qBody(c.repo, "New?")
		b.Supersedes = c.ref
		if _, err := f.raiseAs(c.actor, b); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
	}
	if n, m := f.raisedCount(t), f.terminalCount(t, a.ID()); n != 1 || m != 0 {
		t.Errorf("chain holds %d raised and %d terminal entries, want 1 and 0", n, m)
	}
}

// TestDesk_Raise_ReferencesResolveInAccountAndRepo (ADR-159 D5, approval
// condition C7): every run, campaign and request reference, in blocks AND in
// retire_when, resolves only in the request's account and repository; a miss
// is ErrReferenceNotFound and appends nothing. issue and pull_request blocks
// are display references.
// COUNTERFACTUAL: drop `AND repo = $3` from runInScopeSQL and
// campaignInScopeSQL -> the other-repository run and campaign resolve -> red;
// drop the account predicate -> the other-account run resolves -> red; skip
// the request resolution in blocks or retire_when -> the other-repository
// request is admitted -> red.
func TestDesk_Raise_ReferencesResolveInAccountAndRepo(t *testing.T) {
	f := newDeskFixture(t, Options{})
	other := newAccounts(t, f.pool, 1)[0]
	run := seedRun(t, f.pool, f.acct, "o/r")
	runOtherAcct := seedRun(t, f.pool, &other, "o/r")
	runOtherRepo := seedRun(t, f.pool, f.acct, "o/other")
	camp := seedCampaign(t, f.pool, f.acct, "o/r")
	campOtherAcct := seedCampaign(t, f.pool, &other, "o/r")
	campOtherRepo := seedCampaign(t, f.pool, f.acct, "o/other")
	reqOtherRepo := f.mustRaise(t, otherRaiser, qBody("o/other", "Elsewhere?")).ID().String()
	reqHere := f.mustRaise(t, otherRaiser, qBody("o/r", "Here?")).ID().String()

	refused := map[string]func(*RaiseInput){
		"block run other account":         func(b *RaiseInput) { b.Blocks = []Block{{Kind: BlockRun, Ref: runOtherAcct}} },
		"block run other repository":      func(b *RaiseInput) { b.Blocks = []Block{{Kind: BlockRun, Ref: runOtherRepo}} },
		"block run unknown":               func(b *RaiseInput) { b.Blocks = []Block{{Kind: BlockRun, Ref: uuid.NewString()}} },
		"block campaign other account":    func(b *RaiseInput) { b.Blocks = []Block{{Kind: BlockCampaign, Ref: campOtherAcct}} },
		"block campaign other repository": func(b *RaiseInput) { b.Blocks = []Block{{Kind: BlockCampaign, Ref: campOtherRepo}} },
		"block request other repository":  func(b *RaiseInput) { b.Blocks = []Block{{Kind: BlockRequest, Ref: reqOtherRepo}} },
		"block request unknown":           func(b *RaiseInput) { b.Blocks = []Block{{Kind: BlockRequest, Ref: "D99"}} },
		"run_merged other repository": func(b *RaiseInput) {
			b.RetireWhen = []RetirePredicate{{Predicate: PredicateRunMerged, Ref: runOtherRepo}}
		},
		"run_terminal other account": func(b *RaiseInput) {
			b.RetireWhen = []RetirePredicate{{Predicate: PredicateRunTerminal, Ref: runOtherAcct}}
		},
		"campaign_terminal other repository": func(b *RaiseInput) {
			b.RetireWhen = []RetirePredicate{{Predicate: PredicateCampaignTerminal, Ref: campOtherRepo}}
		},
		"request_closed other repository": func(b *RaiseInput) {
			b.RetireWhen = []RetirePredicate{{Predicate: PredicateRequestClosed, Ref: reqOtherRepo}}
		},
		"request_closed unknown": func(b *RaiseInput) { b.RetireWhen = []RetirePredicate{{Predicate: PredicateRequestClosed, Ref: "D99"}} },
		"second block refused after a good first": func(b *RaiseInput) {
			b.Blocks = []Block{{Kind: BlockRun, Ref: run}, {Kind: BlockRun, Ref: runOtherRepo}}
		},
	}
	before := f.raisedCount(t)
	for name, set := range refused {
		b := qBody("o/r", "Refs?")
		set(b)
		if _, err := f.raiseAs(raiser, b); !errors.Is(err, ErrReferenceNotFound) {
			t.Errorf("%s: err = %v, want ErrReferenceNotFound", name, err)
		}
	}
	if n := f.raisedCount(t); n != before {
		t.Fatalf("refused raises appended: %d -> %d raised entries", before, n)
	}

	ok := qBody("o/r", "Refs?")
	ok.Blocks = []Block{{Kind: BlockRun, Ref: run}, {Kind: BlockCampaign, Ref: camp}, {Kind: BlockRequest, Ref: reqHere},
		{Kind: BlockIssue, Ref: "12"}, {Kind: BlockPullRequest, Ref: "34"}}
	ok.RetireWhen = []RetirePredicate{{Predicate: PredicateRunMerged, Ref: run}, {Predicate: PredicateRunTerminal, Ref: run},
		{Predicate: PredicateCampaignTerminal, Ref: camp}, {Predicate: PredicateRequestClosed, Ref: reqHere}}
	f.mustRaise(t, raiser, ok)
}

// TestDesk_Raise_StoreOwnedPredicateMet (ADR-159 D4): a store-owned predicate
// that already holds at raise is ErrPredicateMet: expires_at at or before
// now, request_closed on a closed request, and request_closed on the request
// this raise supersedes. An expires_at one second past the horizon is
// ErrInvalid (RuleBeyondHorizon); one exactly at the horizon is admitted.
// Every refusal appends nothing.
// COUNTERFACTUAL: delete the `!t.After(now)` refusal -> the past expiry is
// admitted -> red; delete the request_closed `!r.Open()` refusal -> red;
// delete the supersede-target refusal -> red; delete the horizon check ->
// the far expiry is admitted -> red.
func TestDesk_Raise_StoreOwnedPredicateMet(t *testing.T) {
	f := newDeskFixture(t, Options{})
	closed := f.mustRaise(t, otherRaiser, qBody("o/r", "Closed?"))
	if _, err := f.desk.Withdraw(context.Background(), closeBy(f, otherRaiser, closed.ID())); err != nil {
		t.Fatal(err)
	}
	target := f.mustRaise(t, raiser, qBody("o/r", "Target?"))
	horizon := f.desk.Limits().ExpiresHorizon
	at := func(d time.Duration) string { return testBase.Add(d).Format(time.RFC3339) }

	cases := []struct {
		name string
		set  func(*RaiseInput)
		want error
		rule string
	}{
		{"expires_at past", func(b *RaiseInput) {
			b.RetireWhen = []RetirePredicate{{Predicate: PredicateExpiresAt, At: at(-time.Second)}}
		}, ErrPredicateMet, ""},
		{"expires_at now", func(b *RaiseInput) { b.RetireWhen = []RetirePredicate{{Predicate: PredicateExpiresAt, At: at(0)}} }, ErrPredicateMet, ""},
		{"request_closed on a closed request", func(b *RaiseInput) {
			b.RetireWhen = []RetirePredicate{{Predicate: PredicateRequestClosed, Ref: closed.ID().String()}}
		}, ErrPredicateMet, ""},
		{"request_closed on the superseded request", func(b *RaiseInput) {
			b.Supersedes = target.ID().String()
			b.RetireWhen = []RetirePredicate{{Predicate: PredicateRequestClosed, Ref: target.ID().String()}}
		}, ErrPredicateMet, ""},
		{"expires_at past the horizon", func(b *RaiseInput) {
			b.RetireWhen = []RetirePredicate{{Predicate: PredicateExpiresAt, At: at(horizon + time.Second)}}
		}, ErrInvalid, RuleBeyondHorizon},
	}
	before, head := f.raisedCount(t), f.head(t)
	for _, c := range cases {
		b := qBody("o/r", "Predicate?")
		c.set(b)
		_, err := f.raiseAs(raiser, b)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
			continue
		}
		var fe *FieldError
		if c.rule != "" && (!errors.As(err, &fe) || fe.Rule != c.rule) {
			t.Errorf("%s: err = %v, want rule %s", c.name, err, c.rule)
		}
	}
	if n := f.raisedCount(t); n != before || f.head(t) != head {
		t.Fatalf("refused raises appended: %d -> %d raised entries", before, n)
	}
	b := qBody("o/r", "Predicate?")
	b.RetireWhen = []RetirePredicate{{Predicate: PredicateExpiresAt, At: at(horizon)}}
	f.mustRaise(t, raiser, b)
}

// TestDesk_Raise_RevalidatesAndCanonicalizes: Raise re-runs ValidateRaise on
// a body that did not come through ParseRaise, requires an actor, and
// canonicalizes ID references ("d1" supersedes D1 on its open topic) without
// writing through to the caller's body.
// COUNTERFACTUAL: skip ValidateRaise in Raise -> the one-option decision is
// appended -> red; skip canonicalize -> "d1" does not name D1 in the topic
// check -> ErrTopicOpen -> red; canonicalize p.Input in place -> the
// caller's block ref becomes "D1" -> red.
func TestDesk_Raise_RevalidatesAndCanonicalizes(t *testing.T) {
	f := newDeskFixture(t, Options{})
	bad := qBody("o/r", "One option?")
	bad.Options = bad.Options[:1]
	if _, err := f.raiseAs(raiser, bad); !errors.Is(err, ErrInvalid) {
		t.Errorf("one-option decision: err = %v, want ErrInvalid", err)
	}
	if _, err := f.desk.Raise(context.Background(), RaiseParams{AccountID: f.acct, Actor: raiser}); !errors.Is(err, ErrInvalid) {
		t.Errorf("nil input: err = %v, want ErrInvalid", err)
	}
	if _, err := f.raiseAs(Actor{Kind: audit.ActorAgent}, qBody("o/r", "No subject?")); !errors.Is(err, ErrInvalid) {
		t.Errorf("empty actor subject: err = %v, want ErrInvalid", err)
	}
	if n := f.raisedCount(t); n != 0 {
		t.Fatalf("refused raises appended %d raised entries", n)
	}

	first := qBody("o/r", "First?")
	first.Topic = "t"
	a := f.mustRaise(t, raiser, first)
	sup := qBody("o/r", "Second?")
	sup.Topic = "t"
	sup.Supersedes = "d1"
	sup.Blocks = []Block{{Kind: BlockRequest, Ref: "d1"}}
	b := f.mustRaise(t, raiser, sup)
	if b.Raised.Supersedes != a.ID().String() || b.Raised.Blocks[0].Ref != "D1" {
		t.Errorf("stored supersedes %q block %q, want canonical D1", b.Raised.Supersedes, b.Raised.Blocks[0].Ref)
	}
	if sup.Supersedes != "d1" || sup.Blocks[0].Ref != "d1" {
		t.Errorf("Raise wrote through to the caller's body: %q %q", sup.Supersedes, sup.Blocks[0].Ref)
	}
}

// TestDesk_LiveProjectionEqualsRebuildAndGet is the CROSS-LAYER test: it
// drives Raise (with collapse and supersession), Answer, Withdraw, Dismiss and
// Retire through the Desk, snapshots captain_requests, truncates and
// rebuilds, and asserts the rebuilt rows equal the live rows and each equals
// the chain fold Get returns. It crosses validation, the chain, the
// in-transaction projection, Rebuild and the tenant transactions.
// COUNTERFACTUAL: drop the superseded target's projection in raiseTx -> the
// live row stays open while the rebuilt row is retired -> red.
func TestDesk_LiveProjectionEqualsRebuildAndGet(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	run := seedRun(t, f.pool, f.acct, "o/r")

	topical := qBody("o/r", "Old?")
	topical.Topic = "t"
	old := f.mustRaise(t, raiser, topical)
	if res, err := f.raiseAs(raiser, topical); err != nil || !res.Collapsed {
		t.Fatalf("collapse: %+v, %v", res, err)
	}
	sup := qBody("o/r", "New?")
	sup.Topic = "t"
	sup.Supersedes = old.ID().String()
	newer := f.mustRaise(t, raiser, sup)
	answered := f.mustRaise(t, raiser, qBody("o/r", "Answer me?"))
	withdrawn := f.mustRaise(t, raiser, actionBody("o/r"))
	dismissed := f.mustRaise(t, otherRaiser, qBody("o/other", "Dismiss me?"))
	retiring := qBody("o/r", "Retire me?")
	retiring.RetireWhen = []RetirePredicate{{Predicate: PredicateRunMerged, Ref: run}}
	retired := f.mustRaise(t, raiser, retiring)

	if _, err := f.desk.Answer(ctx, AnswerParams{Account: f.acct, Repository: "o/r", ID: answered.ID(), Actor: captain, Input: AnswerInput{Choice: "B", Reason: "safer"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.desk.Withdraw(ctx, closeBy(f, raiser, withdrawn.ID())); err != nil {
		t.Fatal(err)
	}
	dp := closeBy(f, captain, dismissed.ID())
	dp.Repository = "o/other"
	if _, err := f.desk.Dismiss(ctx, dp); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := f.desk.Retire(ctx, RetireParams{Account: f.acct, Repository: "o/r", ID: retired.ID(), Predicate: PredicateRunMerged, Recheck: recheckHolds(1)}); err != nil || !ok {
		t.Fatalf("retire: %v, %v", ok, err)
	}

	live := listAll(t, f.pool)
	if len(live) != 6 {
		t.Fatalf("live projection holds %d rows, want 6", len(live))
	}
	if _, err := Rebuild(ctx, f.pool, RebuildOptions{Truncate: true}); err != nil {
		t.Fatal(err)
	}
	rebuilt := listAll(t, f.pool)
	if !reflect.DeepEqual(live, rebuilt) {
		t.Errorf("live projection != rebuild:\nlive    %+v\nrebuilt %+v", live, rebuilt)
	}
	wantState := map[ID]State{old.ID(): StateRetired, newer.ID(): StateOpen, answered.ID(): StateAnswered,
		withdrawn.ID(): StateWithdrawn, dismissed.ID(): StateDismissed, retired.ID(): StateRetired}
	for _, row := range rebuilt {
		r, err := f.desk.Get(ctx, f.acct, row.Repository, row.ID())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(row, r.Row()) {
			t.Errorf("%s: rebuilt row %+v != Get's fold %+v", row.ID(), row, r.Row())
		}
		if row.State != wantState[row.ID()] {
			t.Errorf("%s: state %s, want %s", row.ID(), row.State, wantState[row.ID()])
		}
	}
}

// TestDesk_Raise_RunAndCampaignPredicateMet (ADR-159 D4: "a predicate already
// true at raise is refused"): a failed run with run_terminal, a run carrying a
// pr_merged entry with run_merged, and a cancelled campaign with
// campaign_terminal are each refused captain_request_predicate_met, and the
// CHAIN holds no new raised entry. Isolation: a succeeded run with no merge
// evidence + run_merged, and a running run + run_terminal, are admitted.
// COUNTERFACTUAL: delete the holds -> ErrPredicateMet branch -> fixtures 1-3
// are admitted -> raised count rises -> red; make run_merged hold on a
// succeeded run -> fixture 4 is refused -> red.
func TestDesk_Raise_RunAndCampaignPredicateMet(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	failed := seedRunIn(t, f.pool, f.acct, "o/r", "failed")
	merged := seedRun(t, f.pool, f.acct, "o/r")
	seedRunEntry(t, f.pool, merged, "pr_merged", "system:webhook", testBase, `{"merged":true}`)
	cancelled := seedCampaignIn(t, f.pool, f.acct, "o/r", "cancelled")
	for _, tc := range []struct {
		name string
		w    RetirePredicate
	}{
		{"run_terminal on failed", RetirePredicate{Predicate: PredicateRunTerminal, Ref: failed}},
		{"run_merged with pr_merged", RetirePredicate{Predicate: PredicateRunMerged, Ref: merged}},
		{"campaign_terminal on cancelled", RetirePredicate{Predicate: PredicateCampaignTerminal, Ref: cancelled}},
	} {
		before := f.raisedCount(t)
		b := qBody("o/r", tc.name)
		b.RetireWhen = []RetirePredicate{tc.w}
		_, err := f.desk.Raise(ctx, RaiseParams{AccountID: f.acct, Actor: raiser, Input: b})
		if !errors.Is(err, ErrPredicateMet) || Code(err) != CodePredicateMet {
			t.Errorf("%s: err = %v, want captain_request_predicate_met", tc.name, err)
		}
		if got := f.raisedCount(t); got != before {
			t.Errorf("%s: raised entries %d -> %d, want unchanged", tc.name, before, got)
		}
	}
	succeeded := seedRunIn(t, f.pool, f.acct, "o/r", "succeeded")
	running := seedRun(t, f.pool, f.acct, "o/r")
	for _, w := range []RetirePredicate{
		{Predicate: PredicateRunMerged, Ref: succeeded},
		{Predicate: PredicateRunTerminal, Ref: running},
	} {
		b := qBody("o/r", "admitted "+string(w.Predicate))
		b.RetireWhen = []RetirePredicate{w}
		if _, err := f.desk.Raise(ctx, RaiseParams{AccountID: f.acct, Actor: raiser, Input: b}); err != nil {
			t.Errorf("%s on a not-yet-met run: %v, want admitted", w.Predicate, err)
		}
	}
}

// TestDesk_Raise_PredicateSourceErrorRefuses: a run whose state the source
// does not recognize refuses the raise with that error (fail closed) and
// appends nothing. The state is seeded past the runs CHECK constraint by
// dropping it in this test's own database.
// COUNTERFACTUAL: ignore the source error in refuseIfHolds -> admitted ->
// red.
func TestDesk_Raise_PredicateSourceErrorRefuses(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	runID := seedRun(t, f.pool, f.acct, "o/r")
	if _, err := f.pool.Exec(ctx, `DO $$ DECLARE c text; BEGIN
		FOR c IN SELECT conname FROM pg_constraint WHERE conrelid = 'runs'::regclass AND contype = 'c' LOOP
			EXECUTE format('ALTER TABLE runs DROP CONSTRAINT %I', c);
		END LOOP; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE runs SET state = 'mystery' WHERE id = $1`, runID); err != nil {
		t.Fatal(err)
	}
	b := qBody("o/r", "q")
	b.RetireWhen = []RetirePredicate{{Predicate: PredicateRunTerminal, Ref: runID}}
	before := f.raisedCount(t)
	_, err := f.desk.Raise(ctx, RaiseParams{AccountID: f.acct, Actor: raiser, Input: b})
	if !errors.Is(err, errUnknownEvidence) {
		t.Fatalf("err = %v, want the source's unknown-evidence error", err)
	}
	if got := f.raisedCount(t); got != before {
		t.Fatalf("raised entries %d -> %d, want unchanged", before, got)
	}
}
