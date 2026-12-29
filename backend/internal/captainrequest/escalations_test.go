package captainrequest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
)

const escalationRepo = "orchard/tools"

func escalationMessage(anchor crewmessage.Anchor) crewmessage.Message {
	return crewmessage.Message{
		SchemaVersion: crewmessage.SchemaVersion, Type: crewmessage.TypeEscalation,
		SenderRole: crewmessage.RolePlanner, RecipientRole: crewmessage.RoleCaptain, Anchor: anchor,
		Payload: crewmessage.Payload{Summary: "Choose a path", RecommendedDefault: "Wait", Tradeoffs: "Delay"},
	}
}

// Seed the chain independently of the document's anchor and the projection.
func (f *deskFixture) crewEntry(t *testing.T, run, category string, at time.Time, payload string) *audit.Entry {
	t.Helper()
	if run != "" {
		return seedRunEntry(t, f.pool, run, category, raiserSubject, at, payload)
	}
	return seedEntry(t, f.pool, f.acct, category, raiserSubject, at, payload)
}

func (f *deskFixture) escalation(t *testing.T, run string, anchor crewmessage.Anchor, at time.Time) *audit.Entry {
	t.Helper()
	return f.crewEntry(t, run, crewmessage.CategorySent, at, `{"message":`+string(mustJSON(t, escalationMessage(anchor)))+`}`)
}

func (f *deskFixture) disposition(t *testing.T, run string, seq int64, word string, at time.Time) *audit.Entry {
	t.Helper()
	return f.crewEntry(t, run, crewmessage.CategoryDisposed, at,
		fmt.Sprintf(`{"sent_sequence":%d,"thread_root_sequence":%d,"disposition":%q}`, seq, seq, word))
}

func (f *deskFixture) readCrew(t *testing.T, p ListParams, now time.Time) (escalationResult, error) {
	t.Helper()
	var result escalationResult
	err := f.desk.withTenantReadOnly(t.Context(), p.Account, func(tx pgx.Tx) error {
		var err error
		result, err = readEscalations(t.Context(), tx, p, now, f.desk.Limits().StaleAge)
		return err
	})
	return result, err
}

// Compare multisets so an extra copy of an otherwise eligible root fails too.
func (f *deskFixture) checkCrew(t *testing.T, p ListParams, now time.Time, count int, want ...int64) []Escalation {
	t.Helper()
	got, err := f.readCrew(t, p, now)
	if err != nil {
		t.Fatal(err)
	}
	var seqs []int64
	for _, item := range got.Items {
		seqs = append(seqs, item.SentSequence)
	}
	slices.Sort(seqs)
	want = slices.Clone(want)
	slices.Sort(want)
	if !slices.Equal(seqs, want) || got.ClosedEscalationCount != count {
		t.Errorf("state %q at %s: sequences %v, closed %d, want %v, closed %d",
			p.State, now, seqs, got.ClosedEscalationCount, want, count)
	}
	return got.Items
}

func TestDeskList_EscalationRoots(t *testing.T) {
	f := newDeskFixture(t, Options{})
	run := seedRunIn(t, f.pool, f.acct, escalationRepo, "running")
	global := crewmessage.Anchor{Repository: escalationRepo}
	box := crewmessage.NewMailbox(f.pool, 0)
	send := func(a crewmessage.Anchor) int64 {
		t.Helper()
		row, err := box.Send(t.Context(), crewmessage.SendParams{
			RawMessage: mustJSON(t, escalationMessage(a)), AccountID: f.acct,
			Actor: crewmessage.Actor{Kind: audit.ActorAgent, Subject: raiserSubject},
		})
		if err != nil {
			t.Fatal(err)
		}
		return row.SentSequence
	}

	var want []int64
	for _, a := range []crewmessage.Anchor{global, {RunID: run}} {
		absent := f.escalation(t, a.RunID, a, testBase)
		wrong := send(a)
		if _, err := f.pool.Exec(t.Context(), `UPDATE crew_messages SET state = 'accepted' WHERE sent_sequence = $1`, wrong); err != nil {
			t.Fatal(err)
		}
		want = append(want, absent.Sequence, wrong)
		// Leave both projections open after independent chain rulings.
		f.disposition(t, a.RunID, send(a), "accepted", testBase)
		f.disposition(t, a.RunID, send(a), "rejected", testBase)
	}

	msg := escalationMessage(global)
	raw := string(mustJSON(t, msg))
	seed := func(payload string) int64 {
		return f.crewEntry(t, "", crewmessage.CategorySent, testBase, payload).Sequence
	}
	noResponse := seed(`{"message":` + strings.TrimSuffix(raw, "}") + `,"response_required":false}}`)
	msg.ResponseRequired = true
	msg.Deadline = testBase.Add(time.Minute).Format(time.RFC3339)
	deadline := seed(`{"message":` + string(mustJSON(t, msg)) + `}`)
	want = append(want, noResponse, deadline)

	expired, unknown, ruled := send(global), send(global), send(global)
	f.disposition(t, "", expired, "expired", testBase)
	f.disposition(t, "", unknown, "deferred", testBase)
	f.disposition(t, "", ruled, "expired", testBase)
	f.disposition(t, "", ruled, "accepted", testBase)
	want = append(want, expired, unknown)

	root := send(global)
	reply := seed(fmt.Sprintf(`{"message":%s,"thread_root_sequence":%d}`, raw, root))
	f.crewEntry(t, "", crewmessage.CategoryDisposed, testBase,
		fmt.Sprintf(`{"sent_sequence":%d,"thread_root_sequence":%d,"disposition":"rejected"}`, reply, root))
	// An unruled reply and an explicitly null root key are not roots.
	seed(fmt.Sprintf(`{"message":%s,"thread_root_sequence":%d}`, raw, root))
	seed(`{"message":` + raw + `,"thread_root_sequence":null}`)
	want = append(want, root)

	notice := escalationMessage(global)
	notice.Type, notice.Payload = crewmessage.TypeNotice, crewmessage.Payload{Summary: "FYI"}
	noticeSeq := seed(`{"message":` + string(mustJSON(t, notice)) + `}`)
	f.crewEntry(t, "", crewmessage.CategoryEscalated, testBase, fmt.Sprintf(`{"thread_root_sequence":%d}`, noticeSeq))
	f.crewEntry(t, "", "crew_escalation_page", testBase, fmt.Sprintf(`{"sent_sequence":%d,"disposition":"accepted"}`, root))
	f.crewEntry(t, "", "other", testBase, `{"message":`+raw+`}`)
	seed(`{"message":` + strings.Replace(raw, "captain", "reviewer", 1) + `}`)
	seed(`{"message":` + strings.Replace(raw, "planner", "invalid", 1) + `}`)

	// Snapshot both chain heads and both projections as decoded JSON.
	listSeed(t, f, f.acct, raiserSubject, decisionBody(escalationRepo), testBase)
	snapshot := func() map[string]any {
		t.Helper()
		var out map[string]any
		if err := f.pool.QueryRow(t.Context(), `SELECT jsonb_build_object(
			'global', (SELECT max(sequence) FROM audit_entries WHERE run_id IS NULL),
			'run', (SELECT max(sequence) FROM audit_entries WHERE run_id = $1),
			'crew', (SELECT jsonb_agg(c ORDER BY sent_sequence) FROM crew_messages c),
			'requests', (SELECT jsonb_agg(c ORDER BY raised_sequence) FROM captain_requests c))`, run).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := snapshot()
	for _, state := range []string{"open", ListStateAll} {
		f.checkCrew(t, ListParams{Account: f.acct, Visible: allowAll, State: state}, testBase.Add(time.Hour), 0, want...)
	}
	if !reflect.DeepEqual(before, snapshot()) {
		t.Error("reading escalations changed an audit head or projection")
	}
}

func TestDeskList_EscalationPartitions(t *testing.T) {
	f := newDeskFixture(t, Options{})
	b := newAccounts(t, f.pool, 1)[0]
	run := seedRunIn(t, f.pool, f.acct, escalationRepo, "running")
	other := seedRunIn(t, f.pool, f.acct, escalationRepo, "running")
	global := crewmessage.Anchor{Repository: escalationRepo}
	send := func(id string) int64 {
		a := global
		if id != "" {
			a = crewmessage.Anchor{RunID: id}
		}
		return f.escalation(t, id, a, testBase).Sequence
	}
	// Pin a literal 42.0 against 42 in this disposable database.
	if _, err := f.pool.Exec(t.Context(), `SELECT setval(pg_get_serial_sequence('audit_entries','sequence'), 42, false)`); err != nil {
		t.Fatal(err)
	}
	decimal := send("")
	if decimal != 42 {
		t.Fatalf("expected sequence 42, got %d", decimal)
	}
	f.crewEntry(t, "", crewmessage.CategoryDisposed, testBase, `{"sent_sequence":42.0,"disposition":"accepted"}`)

	crossAccount, crossRun, globalToRun, runToGlobal := send(""), send(run), send(run), send("")
	seedEntry(t, f.pool, &b, crewmessage.CategoryDisposed, raiserSubject, testBase,
		fmt.Sprintf(`{"sent_sequence":%d,"disposition":"accepted"}`, crossAccount))
	f.disposition(t, other, crossRun, "rejected", testBase)
	f.disposition(t, "", globalToRun, "accepted", testBase)
	f.disposition(t, run, runToGlobal, "rejected", testBase)
	box := crewmessage.NewMailbox(f.pool, 0)
	for _, ruling := range []crewmessage.DisposeParams{
		{SentSequence: send(""), Disposition: crewmessage.DispositionRejected, Reason: "Retry"},
		{SentSequence: send(run), Disposition: crewmessage.DispositionAccepted, Reason: "Proceed"},
	} {
		ruling.Actor = crewmessage.Actor{Kind: audit.ActorUser, Subject: captain.Subject}
		if _, err := box.Dispose(t.Context(), ruling); err != nil {
			t.Fatal(err)
		}
	}

	wrongCategory, quoted, missing, malformed, unknown := send(""), send(""), send(""), send(""), send("")
	f.crewEntry(t, "", "other", testBase, fmt.Sprintf(`{"sent_sequence":%d,"disposition":"accepted"}`, wrongCategory))
	f.crewEntry(t, "", crewmessage.CategoryDisposed, testBase, fmt.Sprintf(`{"sent_sequence":"%d","disposition":"rejected"}`, quoted))
	f.crewEntry(t, "", crewmessage.CategoryDisposed, testBase, fmt.Sprintf(`{"thread_root_sequence":%d,"disposition":"accepted"}`, missing))
	f.crewEntry(t, "", crewmessage.CategoryDisposed, testBase, fmt.Sprintf(`{"sent_sequence":"bad","thread_root_sequence":%d,"disposition":"accepted"}`, malformed))
	f.disposition(t, "", unknown, "unknown", testBase)

	payload := `{"message":` + string(mustJSON(t, escalationMessage(global))) + `}`
	bRoot := seedEntry(t, f.pool, &b, crewmessage.CategorySent, raiserSubject, testBase, payload)
	nullRoot := seedEntry(t, f.pool, nil, crewmessage.CategorySent, raiserSubject, testBase, payload)
	nullRun := seedRunIn(t, f.pool, nil, escalationRepo, "pending")
	nullRunRoot := send(nullRun)
	p := ListParams{Account: f.acct, State: ListStateAll, Visible: allowOnly(escalationRepo)}
	f.checkCrew(t, p, testBase, 0, decimal, crossAccount, crossRun, globalToRun, runToGlobal, wrongCategory, quoted, missing, malformed, unknown)
	p.Account = &b
	f.checkCrew(t, p, testBase, 0, bRoot.Sequence)
	p.Account = nil
	f.checkCrew(t, p, testBase, 0, nullRoot.Sequence, nullRunRoot)
}

func TestDeskList_EscalationPartitions_Expiry(t *testing.T) {
	f := newDeskFixture(t, Options{})
	b := newAccounts(t, f.pool, 1)[0]
	// A live run would keep its roots open even if a foreign expiry matched.
	run := seedRunIn(t, f.pool, f.acct, escalationRepo, "succeeded")
	other := seedRunIn(t, f.pool, f.acct, escalationRepo, "running")
	global := crewmessage.Anchor{Repository: escalationRepo}
	onRun := crewmessage.Anchor{RunID: run}
	crossAccount := f.escalation(t, "", global, testBase).Sequence
	crossRun := f.escalation(t, run, onRun, testBase).Sequence
	globalToRun := f.escalation(t, run, onRun, testBase).Sequence
	runToGlobal := f.escalation(t, "", global, testBase).Sequence

	expiry := testBase.Add(time.Minute)
	seedEntry(t, f.pool, &b, crewmessage.CategoryDisposed, raiserSubject, expiry,
		fmt.Sprintf(`{"sent_sequence":%d,"disposition":"expired"}`, crossAccount))
	f.disposition(t, other, crossRun, "expired", expiry)
	f.disposition(t, "", globalToRun, "expired", expiry)
	f.disposition(t, run, runToGlobal, "expired", expiry)

	now := expiry.Add(f.desk.Limits().StaleAge + time.Second)
	f.checkCrew(t, ListParams{Account: f.acct, Visible: allowAll, State: "open"}, now, 0,
		crossAccount, crossRun, globalToRun, runToGlobal)
}

func TestDeskList_EscalationAnchors(t *testing.T) {
	f := newDeskFixture(t, Options{})
	run := seedRunIn(t, f.pool, f.acct, "orchard/live", "pending")
	moved := seedRunIn(t, f.pool, f.acct, "orchard/moved", "running")
	send := func(chain string, a crewmessage.Anchor) *audit.Entry {
		return f.escalation(t, chain, a, testBase.Add(123456*time.Microsecond))
	}
	upper := crewmessage.Anchor{RunID: strings.ToUpper(run)}
	nested := crewmessage.Anchor{Repository: "orchard/group/tools"}
	issue := crewmessage.Anchor{IssueRef: escalationRepo + "#17"}
	live, repo, qualified := send(run, upper), send("", nested), send("", issue)
	send(run, crewmessage.Anchor{RunID: moved})
	send("", upper)
	send(run, crewmessage.Anchor{Repository: "orchard/wrong"})
	send(run, crewmessage.Anchor{IssueRef: "orchard/wrong#12"})
	send("", crewmessage.Anchor{IssueRef: "orchard/excess/path#1"})
	send("", crewmessage.Anchor{DecisionRecordID: "ADR-159"})
	send(moved, crewmessage.Anchor{RunID: moved})
	if _, err := f.pool.Exec(t.Context(), `UPDATE runs SET account_id = $1 WHERE id = $2`, newAccounts(t, f.pool, 1)[0], moved); err != nil {
		t.Fatal(err)
	}
	id := uuid.MustParse(run)
	if repo := escalationRepository(upper, &id, ""); repo != "" {
		t.Errorf("missing run resolved to %q", repo)
	}
	// A failed UUID parse returns uuid.Nil. Even that chain cannot accept
	// a repository anchor as its run ID.
	if repo := escalationRepository(nested, &uuid.Nil, "orchard/zero"); repo != "" {
		t.Errorf("global anchor resolved on a zero-UUID run to %q", repo)
	}

	seen := map[string]int{}
	p := ListParams{Account: f.acct, Visible: func(_ context.Context, repo string) (bool, error) {
		seen[repo]++
		return true, nil
	}}
	items := f.checkCrew(t, p, testBase, 0, live.Sequence, repo.Sequence, qualified.Sequence)
	if !reflect.DeepEqual(seen, map[string]int{"orchard/live": 1, nested.Repository: 1, escalationRepo: 1}) {
		t.Errorf("unexpected visibility lookups: %v", seen)
	}
	want := map[int64]crewmessage.Anchor{live.Sequence: upper, repo.Sequence: nested, qualified.Sequence: issue}
	for _, item := range items {
		if item.Anchor != want[item.SentSequence] || item.SenderRole != crewmessage.RolePlanner || !item.SentAt.Equal(live.Timestamp) {
			t.Errorf("wrong reference metadata: %+v", item)
		}
	}
	clear(seen)
	p.Repository = escalationRepo
	f.checkCrew(t, p, testBase, 0, qualified.Sequence)
	if !reflect.DeepEqual(seen, map[string]int{escalationRepo: 1}) {
		t.Errorf("filtered lookups: %v", seen)
	}
}

func TestEscalationIssueRef(t *testing.T) {
	for _, number := range []string{"1", "17", "9223372036854775807"} {
		if got := escalationIssueRef("owner-1/re.po_s#" + number); got != "owner-1/re.po_s" {
			t.Errorf("valid issue %s resolved to %q", number, got)
		}
	}
	for _, ref := range []string{
		"", "17", "#17", "o/r", "o/r#", "/r#1", "o/#1", "o#1", "o/r/s#1", "o//r#1",
		"o/r##1", "o/r#1#2", "o!/r#1", "o/r #1", "o/r#01", "o/r#0", "o/r#-1", "o/r#+1",
		"o/r# 1", "o/r#1 ", "o/r#1 more", "o/r#17\n", "o/r#9223372036854775808",
		"o/" + strings.Repeat("r", 254) + "#1",
	} {
		if got := escalationIssueRef(ref); got != "" {
			t.Errorf("invalid issue %q resolved to %q", ref, got)
		}
	}
}

func TestDeskList_EscalationExpiry(t *testing.T) {
	limits := DefaultLimits()
	limits.StaleAge = 3 * time.Hour
	limits.EscalationListMax = 1
	f := newDeskFixture(t, Options{Limits: limits})
	sent := testBase.Add(-30 * 24 * time.Hour)
	repo := crewmessage.Anchor{Repository: escalationRepo}
	noExpiry := f.escalation(t, "", repo, sent).Sequence
	global := f.escalation(t, "", repo, sent).Sequence
	issue := f.escalation(t, "", crewmessage.Anchor{IssueRef: escalationRepo + "#17"}, sent).Sequence
	first := f.disposition(t, "", global, "expired", testBase)
	f.disposition(t, "", issue, "expired", testBase)
	// Neither the earliest timestamp nor the last sequence decides expiry.
	f.disposition(t, "", global, "expired", testBase.Add(-time.Hour))
	f.disposition(t, "", global, "expired", testBase.Add(time.Hour))
	cutoff := first.Timestamp.Add(limits.StaleAge)

	var live, ended []int64
	for _, state := range []string{"pending", "running"} {
		run := seedRunIn(t, f.pool, f.acct, escalationRepo, state)
		seq := f.escalation(t, run, crewmessage.Anchor{RunID: run}, sent).Sequence
		f.disposition(t, run, seq, "expired", sent.Add(time.Minute))
		live = append(live, seq)
	}
	for _, state := range []string{"succeeded", "failed", "cancelled"} {
		run := seedRunIn(t, f.pool, f.acct, escalationRepo, state)
		seq := f.escalation(t, run, crewmessage.Anchor{RunID: run}, sent).Sequence
		f.disposition(t, run, seq, "expired", cutoff.Add(-time.Second))
		ended = append(ended, seq)
	}
	terminal := seedRunIn(t, f.pool, f.acct, escalationRepo, "failed")
	unexpired := f.escalation(t, terminal, crewmessage.Anchor{RunID: terminal}, sent).Sequence
	always := []int64{noExpiry, unexpired, live[0], live[1]}
	both := []int64{global, issue}

	// Empty state defaults to open. Return all matches even with a limit of one.
	for _, delta := range []time.Duration{0, -time.Nanosecond, time.Nanosecond} {
		now := cutoff.Add(delta)
		open, closed := slices.Concat(always, both), ended
		if delta > 0 {
			open, closed = always, slices.Concat(ended, both)
		}
		p := ListParams{Account: f.acct, Visible: allowAll}
		f.checkCrew(t, p, now, len(closed), open...)
		p.State = "open"
		f.checkCrew(t, p, now, len(closed), open...)
		p.State = ListStateClosed
		f.checkCrew(t, p, now, len(closed), closed...)
		p.State = ListStateAll
		items := f.checkCrew(t, p, now, len(closed), slices.Concat(open, closed)...)
		for _, item := range items {
			want := 0
			if slices.Contains(live, item.SentSequence) {
				want = 1
			}
			if item.OpenBlocks != want {
				t.Errorf("sequence %d: blocks %d, want %d", item.SentSequence, item.OpenBlocks, want)
			}
		}
	}
	if blocks, closed := escalationState(true, "unknown", &sent, cutoff, limits.StaleAge); blocks != 0 || closed {
		t.Errorf("unknown run state: blocks %d closed %t, want 0 false", blocks, closed)
	}
}

func TestDeskList_EscalationVisibilityBeforeCount(t *testing.T) {
	f := newDeskFixture(t, Options{})
	history := func(repo string) int64 {
		seq := f.escalation(t, "", crewmessage.Anchor{Repository: repo}, testBase).Sequence
		f.disposition(t, "", seq, "expired", testBase)
		return seq
	}
	now := testBase.Add(8 * 24 * time.Hour)
	open := f.escalation(t, "", crewmessage.Anchor{Repository: escalationRepo}, testBase).Sequence
	closed := history(escalationRepo)
	p := ListParams{Account: f.acct, Visible: allowOnly(escalationRepo)}
	baseline := func() {
		t.Helper()
		p.State = ""
		f.checkCrew(t, p, now, 1, open)
		p.State = ListStateAll
		f.checkCrew(t, p, now, 1, open, closed)
	}
	baseline()
	const hidden = "orchard/private"
	a, b := history(hidden), history(hidden)
	baseline()

	calls := map[string]int{}
	p.Visible = func(_ context.Context, repo string) (bool, error) {
		calls[repo]++
		return true, nil
	}
	f.checkCrew(t, p, now, 3, open, closed, a, b)
	if !reflect.DeepEqual(calls, map[string]int{escalationRepo: 1, hidden: 1}) {
		t.Errorf("visibility calls: %v", calls)
	}
	p.Repository = escalationRepo
	f.checkCrew(t, p, now, 1, open, closed)

	p.Repository = ""
	failure := errors.New("visibility unavailable")
	n := 0
	p.Visible = func(context.Context, string) (bool, error) {
		n++
		if n == 2 {
			return true, failure
		}
		return true, nil
	}
	if got, err := f.readCrew(t, p, now); !errors.Is(err, failure) || !reflect.DeepEqual(got, escalationResult{}) {
		t.Errorf("visibility failure after admission returned %+v, %v", got, err)
	}
	p.Visible = nil
	if got, err := f.readCrew(t, p, now); !errors.Is(err, errListNoVisibility) || !reflect.DeepEqual(got, escalationResult{}) {
		t.Errorf("missing visibility returned %+v, %v", got, err)
	}
}

// A failed query makes even a discarded read observable for request-only filters.
type failedCrewQuery struct {
	queryer
	err error
}

func (q failedCrewQuery) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, q.err
}

func TestEscalationRequestFilters(t *testing.T) {
	failure := errors.New("query unavailable")
	q := failedCrewQuery{err: failure}
	for _, p := range []ListParams{
		{Kind: KindAction}, {Kind: KindDecision}, {RaisedBy: raiserSubject},
		{State: "answered"}, {State: "done"}, {State: "declined"}, {State: "withdrawn"}, {State: "dismissed"}, {State: "retired"},
	} {
		p.Visible = allowAll
		got, err := readEscalations(t.Context(), q, p, testBase, DefaultLimits().StaleAge)
		if err != nil || !reflect.DeepEqual(got, escalationResult{}) {
			t.Errorf("request-only %+v: got %+v, %v", p, got, err)
		}
	}
	got, err := readEscalations(t.Context(), q, ListParams{Visible: allowAll}, testBase, DefaultLimits().StaleAge)
	if !errors.Is(err, failure) || !reflect.DeepEqual(got, escalationResult{}) {
		t.Errorf("query failure returned %+v, %v", got, err)
	}
}

// Override the final rows.Err after a successful scan to isolate a late failure.
type failedCrewRows struct {
	pgx.Rows
	err error
}

func (r failedCrewRows) Err() error { return r.err }

type lateCrewError struct {
	queryer
	err error
}

func (q lateCrewError) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := q.queryer.Query(ctx, sql, args...)
	return failedCrewRows{rows, q.err}, err
}

func TestEscalationRowsError(t *testing.T) {
	f := newDeskFixture(t, Options{})
	f.escalation(t, "", crewmessage.Anchor{Repository: escalationRepo}, testBase)
	failure := errors.New("stream interrupted")
	p := ListParams{Account: f.acct, Visible: func(context.Context, string) (bool, error) {
		t.Error("visibility called before read succeeded")
		return true, nil
	}}
	err := f.desk.withTenantReadOnly(t.Context(), f.acct, func(tx pgx.Tx) error {
		got, err := readEscalations(t.Context(), lateCrewError{tx, failure}, p, testBase, f.desk.Limits().StaleAge)
		if !errors.Is(err, failure) || !reflect.DeepEqual(got, escalationResult{}) {
			t.Errorf("rows failure returned %+v, %v", got, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
