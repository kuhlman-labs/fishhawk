package server

// Cross-boundary tests for the repository-anchored escalation page (E116.16 /
// #5769, ADR-151 D10). Each send crosses every seam the page joins: the HTTP
// handler and bearerAuth (a real Postgres token store; for the watch, the real
// seat store and resolveWatchSeat), the watch send lane, the real crew
// mailbox and audit chain, the captain record seam (watchCaptainRead over the
// real captain.Store), the push claim on the global chain, the
// crew_escalation_page record, the Router, the push channel, the dispatcher
// and a recording sink. Every verdict is read back from COMMITTED state.

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pushnotify"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// escalationPagePG is newWatchPG with the real crew mailbox and a real
// Router -> PushChannel -> Dispatcher over a recording sink as the notifier.
type escalationPagePG struct {
	*watchPG
	sink *gatedPushSink
	d    *pushnotify.Dispatcher
}

func newEscalationPagePG(t *testing.T) *escalationPagePG {
	t.Helper()
	f := newWatchPG(t)
	auditRepo := audit.NewPostgresRepository(f.pool)
	f.srv = New(Config{
		Addr:          "127.0.0.1:0",
		APITokenRepo:  f.tokens,
		RunRepo:       run.NewPostgresRepository(f.pool),
		AuditRepo:     auditRepo,
		CaptainStore:  captain.NewStore(f.pool),
		WatchSeatRepo: f.seats,
		CrewMailbox:   crewmessage.NewMailbox(f.pool, 0),
	})
	e := &escalationPagePG{watchPG: f, sink: &gatedPushSink{name: "webhook"}}
	e.d = realPushRouter(t, f.srv, auditRepo, e.sink, pushnotify.Options{})
	return e
}

// send POSTs a captain-addressed escalation anchored on watchPGRepo.
func (e *escalationPagePG) send(bearer, summary string) int64 {
	e.t.Helper()
	w := e.do("POST", "/v0/crew-messages", bearer, escalationDoc(`{"repository":"`+watchPGRepo+`"}`, summary))
	e.mustStatus(w, http.StatusCreated, "escalation send")
	var resp crewMessageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		e.t.Fatal(err)
	}
	waitDetachedPages(e.t, e.srv)
	if err := e.d.Close(context.Background()); err != nil {
		e.t.Fatalf("drain: %v", err)
	}
	return resp.SentSequence
}

// pageRow reads the committed crew_escalation_page rows for source_sequence
// seq; each must be run-less. An iteration error fails the test, so an
// absence assertion is conclusive only over a completed read.
func (e *escalationPagePG) pageRows(seq int64) []crewEscalationPagePayload {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(),
		`SELECT payload, run_id FROM audit_entries WHERE category = $1 AND payload->>'source_sequence' = $2 ORDER BY sequence`,
		CategoryCrewEscalationPage, strconv.FormatInt(seq, 10))
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []crewEscalationPagePayload
	for rows.Next() {
		var raw []byte
		var runID *uuid.UUID
		if err := rows.Scan(&raw, &runID); err != nil {
			e.t.Fatal(err)
		}
		if runID != nil {
			e.t.Fatalf("crew_escalation_page row chained on run %s; want the global chain", runID)
		}
		var p crewEscalationPagePayload
		if err := json.Unmarshal(raw, &p); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		e.t.Fatalf("crew_escalation_page rows: %v", err)
	}
	return out
}

// claimSequences returns the committed run-less push_notification_sent rows
// for source_sequence seq.
func (e *escalationPagePG) claimSequences(seq int64) []int64 {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(),
		`SELECT sequence FROM audit_entries WHERE category = $1 AND run_id IS NULL AND payload->>'source_sequence' = $2 ORDER BY sequence`,
		issuecomment.CategoryPushNotificationSent, strconv.FormatInt(seq, 10))
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var s int64
		if err := rows.Scan(&s); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		e.t.Fatalf("push claim rows: %v", err)
	}
	return out
}

// A real watch-seat token escalates to the sitting captain: 201, ONE
// crew_escalation_page row (paged, citing the committed push claim), the
// claim row on the global chain, and one run-less delivery to the captain
// under delivery id global:<sent_sequence>.
func TestWatchEscalationPage_PagesSittingCaptainEndToEnd(t *testing.T) {
	e := newEscalationPagePG(t)
	// The captain claim needs a run of the repository and its default-branch rule.
	withRepoRule(e.srv, trivialSpec)
	e.exec(`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, workflow_spec)
		VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'running', 'local', $3)`, uuid.New(), watchPGRepo, trivialSpec)
	capB := e.bearer("github:captain", "write:approvals", "write:runs", "read:runs")
	e.mustStatus(e.do("POST", "/v0/captain/claim", capB, `{"repo":"`+watchPGRepo+`"}`), http.StatusOK, "captain claim")
	seat := e.attach(capB, `{"repository":"`+watchPGRepo+`","grant":[]}`)

	seq := e.send(seat.Token, "WATCH-PAGE queue stalled")

	rows := e.pageRows(seq)
	if len(rows) != 1 {
		t.Fatalf("crew_escalation_page rows = %+v; want exactly one", rows)
	}
	claims := e.claimSequences(seq)
	if len(claims) != 1 {
		t.Fatalf("push_notification_sent claim rows = %v; want exactly one on the global chain", claims)
	}
	r := rows[0]
	if r.Outcome != "paged" || r.CaptainSubject != "github:captain" || r.Repository != watchPGRepo ||
		len(r.ClaimSequences) != 1 || r.ClaimSequences[0] != claims[0] || len(r.Sinks) != 1 || r.Sinks[0] != "webhook" {
		t.Fatalf("row = %+v; want paged to github:captain citing claim %d", r, claims[0])
	}
	evs := e.sink.delivered()
	if len(evs) != 1 {
		t.Fatalf("deliveries = %d; want 1", len(evs))
	}
	ev := evs[0]
	if ev.RunID != "" || ev.Repo != watchPGRepo || ev.Captain != "github:captain" || ev.Event != "crew_escalation_sent" ||
		pushnotify.DeliveryID(ev) != "global:"+strconv.FormatInt(seq, 10) {
		t.Fatalf("delivery = %+v (id %s); want a run-less page to github:captain under global:%d", ev, pushnotify.DeliveryID(ev), seq)
	}
}

// Constraint 3: a vacant seat is decided with an OPERATOR token — a watch
// token cannot reach the send with no sitting captain (resolveWatchSeat
// answers 401 watch_seat_retired). The escalation commits (201), the row
// records vacant, and nothing is claimed or delivered.
func TestWatchEscalationPage_VacantSeatRecordsVacantEndToEnd(t *testing.T) {
	e := newEscalationPagePG(t)
	opB := e.bearer("github:operator", "read:runs", "read:audit", "write:stages")

	seq := e.send(opB, "OPERATOR-PAGE nobody sits")

	rows := e.pageRows(seq)
	if len(rows) != 1 || rows[0].Outcome != "vacant" || rows[0].CaptainSubject != "" {
		t.Fatalf("crew_escalation_page rows = %+v; want exactly one vacant", rows)
	}
	if claims := e.claimSequences(seq); len(claims) != 0 {
		t.Fatalf("push claim rows = %v; want none for a vacant seat", claims)
	}
	if evs := e.sink.delivered(); len(evs) != 0 {
		t.Fatalf("deliveries = %+v; want none", evs)
	}
}
