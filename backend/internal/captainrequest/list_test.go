package captainrequest

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
)

// listSeed appends a raised entry for in on account's chain at the given
// time, raised by subject, and projects it. It bypasses Raise so a block may
// name a missing or terminal reference (seeded BY CONSTRUCTION, not through
// the control under test). The number is the chain's next one for the kind.
func listSeed(t *testing.T, f *deskFixture, account *uuid.UUID, subject string, in *RaiseInput, at time.Time) ID {
	t.Helper()
	ctx := context.Background()
	var id ID
	if err := f.desk.withTenant(ctx, account, func(tx pgx.Tx) error {
		n, err := maxNumber(ctx, tx, account, in.Kind)
		if err != nil {
			return err
		}
		id = ID{Kind: in.Kind, Number: n + 1}
		if _, err := appendEntry(ctx, tx, AppendParams{
			AccountID: account, Category: CategoryRaised, ActorKind: audit.ActorAgent, ActorSubject: subject,
			Payload: NewRaisedPayload(id, in), At: at,
		}); err != nil {
			return err
		}
		_, err = project(ctx, tx, account, in.Repository, id)
		return err
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return id
}

// allowAll and allowOnly are Visible functions.
func allowAll(context.Context, string) (bool, error) { return true, nil }

func allowOnly(repos ...string) func(context.Context, string) (bool, error) {
	return func(_ context.Context, repo string) (bool, error) {
		for _, r := range repos {
			if r == repo {
				return true, nil
			}
		}
		return false, nil
	}
}

func (f *deskFixture) list(t *testing.T, p ListParams) []ID {
	t.Helper()
	if p.Visible == nil {
		p.Visible = allowAll
	}
	result, err := f.desk.List(context.Background(), p)
	if err != nil {
		t.Fatalf("list %+v: %v", p, err)
	}
	return listedIDs(t, result.Items)
}

func listedRequest(t *testing.T, it Listed) *Request {
	t.Helper()
	if it.Request == nil || it.Escalation != nil {
		t.Fatalf("expected request only, got %+v", it)
	}
	return it.Request
}

func listedIDs(t *testing.T, items []Listed) []ID {
	t.Helper()
	out := []ID{}
	for _, it := range items {
		out = append(out, listedRequest(t, it).ID())
	}
	return out
}

func (f *deskFixture) answer(t *testing.T, account *uuid.UUID, repo string, id ID) {
	t.Helper()
	if _, err := f.desk.Answer(context.Background(), AnswerParams{
		Account: account, Repository: repo, ID: id, Actor: captain, Input: AnswerInput{Choice: "A"},
	}); err != nil {
		t.Fatalf("answer %s: %v", id, err)
	}
}

// TestDeskList_TenantScoped (ADR-159 D5): List reads one account's requests,
// never AnyAccount. Accounts A and B and the untenanted partition each raise
// under one repository name; each sees only its own.
// COUNTERFACTUAL: list with ListFilter{AnyAccount: true} (dropping Account) ->
// the pgtest role bypasses row-level security, so A's list also takes B's D1
// row, which folds to A's D1 again (three items, not two) -> red.
func TestDeskList_TenantScoped(t *testing.T) {
	f := newDeskFixture(t, Options{})
	b := newAccounts(t, f.pool, 1)[0]
	a1 := listSeed(t, f, f.acct, raiserSubject, qBody("o/r", "A one?"), testBase)
	a2 := listSeed(t, f, f.acct, raiserSubject, qBody("o/r", "A two?"), testBase)
	b1 := listSeed(t, f, &b, raiserSubject, qBody("o/r", "B one?"), testBase)
	u1 := listSeed(t, f, nil, raiserSubject, qBody("o/r", "Untenanted?"), testBase)

	for _, tc := range []struct {
		name    string
		account *uuid.UUID
		repo    string
		want    []ID
	}{
		{"A", f.acct, "", []ID{a1, a2}},
		{"A in repo", f.acct, "o/r", []ID{a1, a2}},
		{"B", &b, "", []ID{b1}},
		{"B in repo", &b, "o/r", []ID{b1}},
		{"untenanted", nil, "", []ID{u1}},
	} {
		got, err := f.desk.List(context.Background(), ListParams{Account: tc.account, Repository: tc.repo, Visible: allowAll})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if ids := listedIDs(t, got.Items); !reflect.DeepEqual(ids, tc.want) {
			t.Errorf("%s: listed %v, want %v", tc.name, ids, tc.want)
		}
		for _, it := range got.Items {
			if req := listedRequest(t, it); !reflect.DeepEqual(req.AccountID, tc.account) {
				t.Errorf("%s: %s belongs to account %v", tc.name, req.ID(), req.AccountID)
			}
		}
	}
}

// TestDeskList_Filters: repository, kind, raiser and every state word narrow
// the listing; "" is open; an unknown state or kind is ErrInvalid.
func TestDeskList_Filters(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	d1 := listSeed(t, f, f.acct, raiserSubject, qBody("o/r", "Open decision?"), testBase)
	a1 := listSeed(t, f, f.acct, otherRaiser.Subject, actionBody("o/r"), testBase)
	d2 := listSeed(t, f, f.acct, raiserSubject, qBody("o/r", "Answered decision?"), testBase)
	f.answer(t, f.acct, "o/r", d2)
	a2 := listSeed(t, f, f.acct, raiserSubject, actionBody("o/r"), testBase)
	if _, err := f.desk.Withdraw(ctx, CloseParams{Account: f.acct, Repository: "o/r", ID: a2, Actor: raiser, Reason: CloseMoot, Note: "moot"}); err != nil {
		t.Fatal(err)
	}
	d3 := listSeed(t, f, f.acct, raiserSubject, qBody("o/other", "Other repo?"), testBase)

	for _, tc := range []struct {
		name string
		p    ListParams
		want []ID
	}{
		{"default is open", ListParams{}, []ID{d1, a1, d3}},
		{"open", ListParams{State: "open"}, []ID{d1, a1, d3}},
		{"repository", ListParams{Repository: "o/r"}, []ID{d1, a1}},
		{"kind", ListParams{Kind: KindAction, State: ListStateAll}, []ID{a1, a2}},
		{"raised_by", ListParams{RaisedBy: otherRaiser.Subject}, []ID{a1}},
		{"closed", ListParams{State: ListStateClosed}, []ID{d2, a2}},
		{"all", ListParams{State: ListStateAll}, []ID{d1, a1, d2, a2, d3}},
		{"answered", ListParams{State: string(StateAnswered)}, []ID{d2}},
		{"withdrawn", ListParams{State: string(StateWithdrawn)}, []ID{a2}},
		{"dismissed", ListParams{State: string(StateDismissed)}, []ID{}},
	} {
		tc.p.Account = f.acct
		if got := f.list(t, tc.p); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: listed %v, want %v", tc.name, got, tc.want)
		}
	}
	for _, p := range []ListParams{{State: "bogus"}, {State: "Open"}, {Kind: "fyi"}} {
		p.Account, p.Visible = f.acct, allowAll
		result, err := f.desk.List(ctx, p)
		var fe *FieldError
		if !errors.As(err, &fe) || Code(err) != CodeInvalid || !reflect.DeepEqual(result, ListResult{}) {
			t.Errorf("%+v: (%v, %v), want ErrInvalid and no items", p, result, err)
		}
	}
}

// TestDeskList_ChainAuthoritative: the projection is an index; state, the
// raiser and existence come from the chain fold.
// COUNTERFACTUAL: push the state word into ListFilter.State -> the open
// request whose row reads 'answered' drops out of the open list -> red. Drop
// the raiser re-check -> the row whose raised_by_subject was rewritten lists
// under the other raiser -> red.
func TestDeskList_ChainAuthoritative(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	open := listSeed(t, f, f.acct, raiserSubject, qBody("o/r", "Open on the chain?"), testBase)
	answered := listSeed(t, f, f.acct, raiserSubject, qBody("o/r", "Answered on the chain?"), testBase)
	f.answer(t, f.acct, "o/r", answered)
	for id, state := range map[ID]State{open: StateAnswered, answered: StateOpen} {
		if _, err := f.pool.Exec(ctx, `UPDATE captain_requests SET state = $1, raised_by_subject = $2
			WHERE account_id = $3 AND kind = $4 AND number = $5`,
			string(state), otherRaiser.Subject, f.acct, string(id.Kind), id.Number); err != nil {
			t.Fatal(err)
		}
	}
	// A projection row with no chain entry at all.
	ghost := Row{
		RaisedSequence: 1 << 40, RaisedEntryHash: "ghost", AccountID: f.acct, Kind: KindDecision, Number: 99,
		Repository: "o/r", RaisedBySubject: raiserSubject, RaisedByActorKind: "agent", State: StateOpen,
		RaisedAt: testBase, LastAppliedSequence: 1 << 40,
	}
	if err := NewStore(f.pool).Insert(ctx, ghost); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		p    ListParams
		want []ID
	}{
		{"open", ListParams{State: "open"}, []ID{open}},
		{"answered", ListParams{State: string(StateAnswered)}, []ID{answered}},
		{"closed", ListParams{State: ListStateClosed}, []ID{answered}},
		{"all", ListParams{State: ListStateAll}, []ID{open, answered}},
		{"projection raiser ignored", ListParams{State: ListStateAll, RaisedBy: otherRaiser.Subject}, []ID{}},
	} {
		tc.p.Account = f.acct
		if got := f.list(t, tc.p); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: listed %v, want %v", tc.name, got, tc.want)
		}
	}
	result, err := f.desk.List(ctx, ListParams{Account: f.acct, Visible: allowAll})
	if err != nil || len(result.Items) != 1 {
		t.Fatalf("open list = (%+v, %v), want one request", result, err)
	}
	if req := listedRequest(t, result.Items[0]); req.State != StateOpen || req.Terminal != nil {
		t.Fatalf("open list = (%+v, %v), want the FOLDED open request", result, err)
	}
}

// TestDeskList_VisibilityBeforeCap (ADR-159 D5, K2): hidden requests are
// dropped before they are counted, so they cannot reach ErrListTooBroad.
// ListScanMax 3: five open requests in a denied repository plus one allowed
// list exactly one item under open and all; three visible list; four visible
// are ErrListTooBroad. Visible is called once per distinct repository.
// COUNTERFACTUAL: make the denied-repository skip a no-op -> six items over a
// cap of 3 -> ErrListTooBroad instead of one item -> red. Change "exceed" to
// "reach" (== scanMax-1) -> three visible refused -> red.
func TestDeskList_VisibilityBeforeCap(t *testing.T) {
	l := DefaultLimits()
	l.ListScanMax = 3
	f := newDeskFixture(t, Options{Limits: l})
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		listSeed(t, f, f.acct, raiserSubject, qBody("o/hidden", "Hidden?"), testBase)
	}
	shown := listSeed(t, f, f.acct, raiserSubject, qBody("o/shown", "Shown?"), testBase)

	calls := map[string]int{}
	visible := func(_ context.Context, repo string) (bool, error) {
		calls[repo]++
		return repo == "o/shown", nil
	}
	for _, state := range []string{"open", ListStateAll} {
		clear(calls)
		result, err := f.desk.List(ctx, ListParams{Account: f.acct, State: state, Visible: visible})
		if err != nil {
			t.Fatalf("%s: %v, want one item (hidden requests must not count toward the cap)", state, err)
		}
		if ids := listedIDs(t, result.Items); !reflect.DeepEqual(ids, []ID{shown}) {
			t.Fatalf("%s: listed %v, want [%s]", state, ids, shown)
		}
		if !reflect.DeepEqual(calls, map[string]int{"o/hidden": 1, "o/shown": 1}) {
			t.Fatalf("%s: Visible calls %v, want one per repository", state, calls)
		}
	}

	listSeed(t, f, f.acct, raiserSubject, qBody("o/shown", "Shown two?"), testBase)
	listSeed(t, f, f.acct, raiserSubject, qBody("o/shown", "Shown three?"), testBase)
	if result, err := f.desk.List(ctx, ListParams{Account: f.acct, Visible: visible}); err != nil || len(result.Items) != 3 {
		t.Fatalf("three visible at ListScanMax 3 = (%d items, %v), want 3 and no error", len(result.Items), err)
	}
	listSeed(t, f, f.acct, raiserSubject, qBody("o/shown", "Shown four?"), testBase)
	result, err := f.desk.List(ctx, ListParams{Account: f.acct, Visible: visible})
	if !errors.Is(err, ErrListTooBroad) || Code(err) != CodeListTooBroad || !reflect.DeepEqual(result, ListResult{}) {
		t.Fatalf("four visible = (%v, %v), want ErrListTooBroad", result, err)
	}
	// Narrowing to the hidden repository's state lists nothing, still no
	// refusal: the hidden five are never counted.
	if got := f.list(t, ListParams{Account: f.acct, Repository: "o/hidden", Visible: visible}); len(got) != 0 {
		t.Fatalf("hidden repository listed %v", got)
	}
}

// TestDeskList_ScanMaxDefault: a non-positive ListScanMax selects 2000, not
// "refuse everything".
func TestDeskList_ScanMaxDefault(t *testing.T) {
	l := DefaultLimits()
	l.ListScanMax = 0
	f := newDeskFixture(t, Options{Limits: l})
	id := listSeed(t, f, f.acct, raiserSubject, qBody("o/r", "One?"), testBase)
	if got := f.list(t, ListParams{Account: f.acct}); !reflect.DeepEqual(got, []ID{id}) {
		t.Fatalf("listed %v, want [%s]", got, id)
	}
}

// TestDeskList_NilVisibleRefused: listing never assumes visibility.
// COUNTERFACTUAL: treat a nil Visible as allow-all -> the request lists and
// no error returns -> red.
func TestDeskList_NilVisibleRefused(t *testing.T) {
	f := newDeskFixture(t, Options{})
	listSeed(t, f, f.acct, raiserSubject, qBody("o/r", "Visible?"), testBase)
	result, err := f.desk.List(context.Background(), ListParams{Account: f.acct})
	if !errors.Is(err, errListNoVisibility) || !reflect.DeepEqual(result, ListResult{}) {
		t.Fatalf("nil Visible = (%v, %v), want errListNoVisibility and no items", result, err)
	}
}

// TestDeskList_VisibleErrorPropagated: a visibility fault is returned, never
// read as allow or deny.
// COUNTERFACTUAL: skip the repository on a Visible error -> an empty list and
// no error -> red.
func TestDeskList_VisibleErrorPropagated(t *testing.T) {
	f := newDeskFixture(t, Options{})
	listSeed(t, f, f.acct, raiserSubject, qBody("o/r", "Visible?"), testBase)
	probe := errors.New("visibility mirror unavailable")
	result, err := f.desk.List(context.Background(), ListParams{
		Account: f.acct, Visible: func(context.Context, string) (bool, error) { return true, probe },
	})
	if !errors.Is(err, probe) || !reflect.DeepEqual(result, ListResult{}) {
		t.Fatalf("Visible error = (%v, %v), want the probe error and no items", result, err)
	}
}

// TestDeskList_OpenBlocks (ADR-159 D5 Order, key 1): run, campaign and
// request blocks count in a KNOWN non-terminal state read in the request's
// account and repository; issue and pull-request blocks never count; a
// missing, terminal, out-of-scope or unparseable reference does not count.
// COUNTERFACTUAL: count every run block -> the terminal, unknown and
// out-of-scope run rows read 1 -> red; drop the repository from the state
// read -> the other repository's run counts -> red.
func TestDeskList_OpenBlocks(t *testing.T) {
	f := newDeskFixture(t, Options{})
	ctx := context.Background()
	other := newAccounts(t, f.pool, 1)[0]
	runOpen := seedRun(t, f.pool, f.acct, "o/r")
	runDone := seedRun(t, f.pool, f.acct, "o/r")
	if _, err := f.pool.Exec(ctx, `UPDATE runs SET state = 'succeeded' WHERE id = $1`, runDone); err != nil {
		t.Fatal(err)
	}
	runOtherRepo := seedRun(t, f.pool, f.acct, "o/other")
	runOtherAcct := seedRun(t, f.pool, &other, "o/r")
	campOpen := seedCampaign(t, f.pool, f.acct, "o/r")
	campDone := seedCampaign(t, f.pool, f.acct, "o/r")
	if _, err := f.pool.Exec(ctx, `UPDATE campaigns SET state = 'cancelled' WHERE id = $1`, campDone); err != nil {
		t.Fatal(err)
	}
	reqOpen := listSeed(t, f, f.acct, raiserSubject, qBody("o/r", "Referenced open?"), testBase)
	reqClosed := listSeed(t, f, f.acct, raiserSubject, qBody("o/r", "Referenced closed?"), testBase)
	f.answer(t, f.acct, "o/r", reqClosed)
	reqOtherRepo := listSeed(t, f, f.acct, raiserSubject, qBody("o/other", "Other repository?"), testBase)

	cases := []struct {
		name  string
		block Block
		want  int
	}{
		{"open run", Block{BlockRun, runOpen}, 1},
		{"terminal run", Block{BlockRun, runDone}, 0},
		{"unknown run", Block{BlockRun, uuid.NewString()}, 0},
		{"run in another repository", Block{BlockRun, runOtherRepo}, 0},
		{"run in another account", Block{BlockRun, runOtherAcct}, 0},
		{"unparseable run", Block{BlockRun, "not-a-uuid"}, 0},
		{"open campaign", Block{BlockCampaign, campOpen}, 1},
		{"terminal campaign", Block{BlockCampaign, campDone}, 0},
		{"unknown campaign", Block{BlockCampaign, uuid.NewString()}, 0},
		{"open request", Block{BlockRequest, reqOpen.String()}, 1},
		{"closed request", Block{BlockRequest, reqClosed.String()}, 0},
		{"unknown request", Block{BlockRequest, "D999"}, 0},
		{"request in another repository", Block{BlockRequest, reqOtherRepo.String()}, 0},
		{"issue", Block{BlockIssue, "12"}, 0},
		{"pull request", Block{BlockPullRequest, "34"}, 0},
	}
	want := map[ID]int{}
	for _, tc := range cases {
		in := qBody("o/r", "Blocks "+tc.name+"?")
		in.Blocks = []Block{tc.block}
		want[listSeed(t, f, f.acct, raiserSubject, in, testBase)] = tc.want
	}
	all := qBody("o/r", "Blocks all?")
	all.Blocks = []Block{{BlockRun, runOpen}, {BlockCampaign, campOpen}, {BlockRequest, reqOpen.String()}, {BlockRun, runDone}, {BlockIssue, "1"}}
	want[listSeed(t, f, f.acct, raiserSubject, all, testBase)] = 3

	result, err := f.desk.List(ctx, ListParams{Account: f.acct, Repository: "o/r", Visible: allowAll})
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, it := range result.Items {
		req := listedRequest(t, it)
		w, ok := want[req.ID()]
		if !ok {
			continue
		}
		seen++
		if it.OpenBlocks != w {
			t.Errorf("%s (%v): OpenBlocks = %d, want %d", req.ID(), req.Raised.Blocks, it.OpenBlocks, w)
		}
	}
	if seen != len(want) {
		t.Fatalf("listed %d of the %d block fixtures", seen, len(want))
	}
}

// TestDeskList_Stale (ADR-159 D4): stale is open and strictly older than
// StaleAge at Now; a closed request is never stale.
// COUNTERFACTUAL: '>' to '>=' in Request.Stale -> the boundary row is stale
// -> red; drop Stale from Listed -> the over row is not stale -> red.
func TestDeskList_Stale(t *testing.T) {
	f := newDeskFixture(t, Options{})
	now := testBase.Add(30 * 24 * time.Hour)
	age := f.desk.Limits().StaleAge
	atAge := listSeed(t, f, f.acct, raiserSubject, qBody("o/r", "At age?"), now.Add(-age))
	over := listSeed(t, f, f.acct, raiserSubject, qBody("o/r", "Over age?"), now.Add(-age-time.Second))
	closed := listSeed(t, f, f.acct, raiserSubject, qBody("o/r", "Closed old?"), now.Add(-2*age))
	f.answer(t, f.acct, "o/r", closed)

	result, err := f.desk.List(context.Background(), ListParams{Account: f.acct, State: ListStateAll, Now: now, Visible: allowAll})
	if err != nil {
		t.Fatal(err)
	}
	got := map[ID]bool{}
	for _, it := range result.Items {
		got[listedRequest(t, it).ID()] = it.Stale
	}
	if want := map[ID]bool{atAge: false, over: true, closed: false}; !reflect.DeepEqual(got, want) {
		t.Fatalf("stale = %v, want %v", got, want)
	}
}

// TestDeskList_WritesNothing: List appends nothing and changes no projection
// row (ADR-159 D4: admitted reads write nothing).
func TestDeskList_WritesNothing(t *testing.T) {
	f := newDeskFixture(t, Options{})
	id := listSeed(t, f, f.acct, raiserSubject, qBody("o/r", "Read only?"), testBase)
	before, _ := f.row(t, id)
	head := f.head(t)
	for _, state := range []string{"open", ListStateClosed, ListStateAll} {
		f.list(t, ListParams{Account: f.acct, State: state})
	}
	if f.head(t) != head {
		t.Fatal("List appended to the audit chain")
	}
	if after, _ := f.row(t, id); !reflect.DeepEqual(after, before) {
		t.Fatalf("List changed the projection row: %+v -> %+v", before, after)
	}
}

func listed(kind Kind, number int64, raisedAt time.Time, openBlocks int) Listed {
	return Listed{
		Request:    &Request{Raised: RaisedPayload{PayloadRef: PayloadRef{Repository: "o/r", Kind: kind, Number: number}}, RaisedAt: raisedAt},
		OpenBlocks: openBlocks,
	}
}

// TestSortListed (ADR-159 D5 Order): one case per key, every earlier key
// tied. The source kind is ListSource for every request, so its case pins
// the constant and that the tie falls through to the ID.
// COUNTERFACTUAL: sort open blocks ascending, the age newest first, the kind
// word descending, or the number as text (D10 before D9) -> that case red.
func TestSortListed(t *testing.T) {
	t0 := testBase
	for _, tc := range []struct {
		name string
		in   []Listed
		want []ID
	}{
		{"open blocks descending", []Listed{listed(KindDecision, 1, t0, 0), listed(KindDecision, 2, t0.Add(time.Hour), 2), listed(KindDecision, 3, t0.Add(2*time.Hour), 1)},
			[]ID{{KindDecision, 2}, {KindDecision, 3}, {KindDecision, 1}}},
		{"oldest first", []Listed{listed(KindDecision, 1, t0.Add(time.Hour), 1), listed(KindDecision, 2, t0, 1)},
			[]ID{{KindDecision, 2}, {KindDecision, 1}}},
		{"source kind ties to the ID", []Listed{listed(KindDecision, 2, t0, 0), listed(KindDecision, 1, t0, 0)},
			[]ID{{KindDecision, 1}, {KindDecision, 2}}},
		{"kind word ascending", []Listed{listed(KindDecision, 1, t0, 0), listed(KindAction, 5, t0, 0)},
			[]ID{{KindAction, 5}, {KindDecision, 1}}},
		{"number ascending, numerically", []Listed{listed(KindDecision, 10, t0, 0), listed(KindDecision, 9, t0, 0)},
			[]ID{{KindDecision, 9}, {KindDecision, 10}}},
	} {
		SortListed(tc.in)
		if got := listedIDs(t, tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: order %v, want %v", tc.name, got, tc.want)
		}
		for _, it := range tc.in {
			if it.Source() != "captain_request" {
				t.Fatalf("source kind %q, want captain_request", it.Source())
			}
		}
	}
}

func TestDeskList_EscalationFilters(t *testing.T) {
	f := newDeskFixture(t, Options{Now: func() time.Time { t.Fatal("Desk clock sampled despite override"); return time.Time{} }})
	now := testBase.Add(10 * 24 * time.Hour)
	listSeed(t, f, f.acct, raiserSubject, qBody(escalationRepo, "Release?"), testBase)
	other := "orchard/other"
	var roots []int64
	for _, repo := range []string{escalationRepo, other} {
		anchor := crewmessage.Anchor{Repository: repo}
		old := f.escalation(t, "", anchor, testBase)
		f.disposition(t, "", old.Sequence, "expired", testBase)
		if repo == other {
			anchor = crewmessage.Anchor{RunID: seedRunIn(t, f.pool, f.acct, repo, "running")}
		}
		roots = append(roots, f.escalation(t, anchor.RunID, anchor, testBase).Sequence)
	}
	calls := map[string]int{}
	deny := false
	read := func(p ListParams, count, requests int, want ...int64) {
		t.Helper()
		clear(calls)
		p.Account, p.Now = f.acct, now
		p.Visible = func(_ context.Context, repo string) (bool, error) {
			calls[repo]++
			if calls[repo] > 1 {
				return false, errors.New("second lookup changed")
			}
			return !deny || repo != escalationRepo, nil
		}
		got, err := f.desk.List(t.Context(), p)
		if err != nil || got.AsOf != now || got.ClosedEscalationCount != count || got.EscalationsTruncated {
			t.Fatalf("filters %+v: result %+v, err %v, want closed %d", p, got, err, count)
		}
		var seqs []int64
		var reqs []Listed
		for _, item := range got.Items {
			if item.Escalation != nil {
				if item.Request != nil || item.Source() != "crew_escalation" {
					t.Fatalf("mixed variant %+v", item)
				}
				seq := item.Escalation.SentSequence
				if (seq == roots[1] && item.OpenBlocks != 1) || (seq == roots[0] && item.OpenBlocks != 0) {
					t.Fatalf("open blocks for sequence %d = %d, want one for live run and zero for repository", seq, item.OpenBlocks)
				}
				seqs = append(seqs, seq)
			} else {
				reqs = append(reqs, item)
			}
		}
		slices.Sort(seqs)
		if !slices.Equal(seqs, want) || len(listedIDs(t, reqs)) != requests {
			t.Fatalf("filters %+v: got %d requests and %v, want %d and %v", p, len(reqs), seqs, requests, want)
		}
	}
	read(ListParams{}, 2, 1, roots...)
	if !reflect.DeepEqual(calls, map[string]int{escalationRepo: 1, other: 1}) {
		t.Fatal(calls)
	}
	deny = true
	read(ListParams{}, 1, 0, roots[1])
	deny = false
	read(ListParams{Repository: escalationRepo}, 1, 1, roots[0])
	if !reflect.DeepEqual(calls, map[string]int{escalationRepo: 1}) {
		t.Fatal(calls)
	}
	read(ListParams{Repository: other}, 1, 0, roots[1])
	read(ListParams{Kind: KindAction}, 0, 0)
	read(ListParams{Kind: KindDecision}, 0, 1)
	read(ListParams{RaisedBy: raiserSubject}, 0, 1)
	for _, state := range AllStates[1:] {
		read(ListParams{State: string(state)}, 0, 0)
	}

	probe := errors.New("crew visibility")
	got, err := f.desk.List(t.Context(), ListParams{Account: f.acct, Now: now, Visible: func(_ context.Context, repo string) (bool, error) {
		if repo == other {
			return false, probe
		}
		return true, nil
	}})
	if !errors.Is(err, probe) || !reflect.DeepEqual(got, ListResult{}) {
		t.Fatalf("crew visibility: %+v, %v", got, err)
	}
}

func TestDeskList_EscalationLimitDefault(t *testing.T) {
	f := newDeskFixture(t, Options{})
	want := DefaultLimits().EscalationListMax
	msg := escalationMessage(crewmessage.Anchor{Repository: escalationRepo})
	if _, err := f.pool.Exec(t.Context(), `
		INSERT INTO audit_entries (id, account_id, ts, category, payload, entry_hash)
		SELECT gen_random_uuid(), $1, $2, $3, jsonb_build_object('message', $4::jsonb), lpad(to_hex(i), 64, '0')
		FROM generate_series(1, $5::int) AS i`,
		f.acct, testBase, crewmessage.CategorySent, mustJSON(t, msg), want+1); err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{0, -1} {
		limits := DefaultLimits()
		limits.ListScanMax, limits.EscalationListMax = 1, limit
		desk := NewDesk(f.pool, Options{Limits: limits})
		got, err := desk.List(t.Context(), ListParams{Account: f.acct, Visible: allowAll})
		if err != nil || len(got.Items) != want || !got.EscalationsTruncated {
			t.Errorf("limit %d: got %d items, truncated %t, err %v, want %d and truncated",
				limit, len(got.Items), got.EscalationsTruncated, err, want)
		}
	}
}

func TestSortListed_Mixed(t *testing.T) {
	ref := func(seq int64, at time.Time, n int) Listed {
		return Listed{Escalation: &Escalation{SentSequence: seq, SentAt: at, OpenBlocks: n}, OpenBlocks: n}
	}
	later := testBase.Add(time.Microsecond)
	want := []Listed{
		listed(KindDecision, 1, later, 2), ref(13, later, 1),
		ref(12, testBase, 0), listed(KindAction, 9, later, 0), listed(KindAction, 10, later, 0),
		listed(KindDecision, 9, later, 0), listed(KindDecision, 10, later, 0),
		ref(9, later, 0), ref(10, later, 0),
	}
	got := slices.Clone(want)
	slices.Reverse(got)
	SortListed(got)
	if !slices.Equal(got, want) {
		t.Fatalf("D5 mixed order: got %+v want %+v", got, want)
	}
}
