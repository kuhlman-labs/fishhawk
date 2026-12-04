package server

// Cross-boundary test for the watch-set dispatch hold enablement (#5714
// slice 6, ADR-151 D2(a)). One request crosses every seam the enablement
// joins: bearerAuth (a minted watch/<repository> token from the Postgres token
// store), resolveWatchSeat (the Postgres seat store and the captain reader),
// fenceWatchSeat (the watchseat route table: the dispatch-hold entry live,
// write:runs in the profile), handleRunDispatchHold's watch arm,
// commitWatchHoldAct (WithLiveSeat's tx), the guarded Postgres chain,
// deliverHoldNotices and the real crewmessage.Mailbox. Every assertion reads
// COMMITTED state after the call.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

const watchHoldE2ERepo = "acme/watch-hold-e2e"

// TestWatchHoldE2E_WatchBearerSetsHoldThroughHandler: a watch bearer holding
// hold_dispatch and the post-#5714 profile sets a hold through s.Handler().
// It asserts the 200 body, the set row's watch setter stamp, the notice
// claimed and sent rows, and the operator crew message (recipient operator,
// run anchor, evidence exactly [{audit_entry: set} {run}], the act reason
// inline per Q3, and no evidence path or expires_at text).
//
// Counterfactuals (RED by construction: the fixture holds the grant, the
// full profile and a valid request): reverting the dispatch-hold route to
// StatusPending gives 403 watch_verb_unavailable; dropping write:runs from
// watchseat.Scopes() refuses the minted token as stored outside the profile
// (401 watch_seat_overscoped).
func TestWatchHoldE2E_WatchBearerSetsHoldThroughHandler(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	ar := audit.NewPostgresRepository(pool)
	rr := run.NewPostgresRepository(pool)
	seats := watchseat.NewPostgresRepository(pool)
	tokens := apitoken.NewPostgresRepository(pool)

	subject, err := watchseat.SubjectFor(watchHoldE2ERepo)
	if err != nil {
		t.Fatal(err)
	}
	// The attach path mints exactly the profile; a pre-#5714 seat's token
	// lacks write:runs (TestWatchHoldE2E_PreChangeSeatRefusedInsufficientScope).
	tok, err := tokens.Issue(ctx, subject, []string{
		watchseat.ScopeReadRuns, watchseat.ScopeReadAudit, watchseat.ScopeWriteMessages, "write:runs"})
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	seat := watchHoldE2EAttach(t, seats, tok.ID.String())

	now := time.Now().UTC()
	s := watchHoldE2EServer(pool, ar, rr, seats, tokens, now)

	runID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'running', 'local')`, runID, watchHoldE2ERepo); err != nil {
		t.Fatalf("seed run: %v", err)
	}

	w := watchHoldE2EPost(s, runID, tok.PlainText,
		`{"action":"set","reason":"E2E-SET-REASON","expires_in_minutes":30,"evidence_paths":["p/E2E-EVIDENCE.go"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("watch set = %d %s; want 200", w.Code, w.Body.String())
	}
	var resp struct {
		Changed        bool  `json:"changed"`
		AuditSequence  int64 `json:"audit_sequence"`
		NoticeSequence int64 `json:"notice_sequence"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || !resp.Changed || resp.AuditSequence == 0 {
		t.Fatalf("response = %s (%v); want changed with an audit_sequence", w.Body.String(), err)
	}

	sets, err := ar.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldSet)
	if err != nil || len(sets) != 1 || sets[0].Sequence != resp.AuditSequence {
		t.Fatalf("set rows = %d (%v); want the one committed at %d", len(sets), err, resp.AuditSequence)
	}
	st := setterOf(sets[0])
	if st.Kind != dispatchHoldSetterWatch || st.SeatID != seat.ID || st.SeatGeneration != seat.Generation ||
		st.DelayThresholdMinutes != 60 || st.DelayKey != holdDelayKeyForLineage(runID) {
		t.Fatalf("setter = %+v; want watch seat %s generation %d threshold 60 keyed lineage:%s", st, seat.ID, seat.Generation, runID)
	}

	notices, err := ar.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldNotice)
	if err != nil {
		t.Fatal(err)
	}
	phases := map[string]int{}
	for _, e := range notices {
		var p dispatchHoldNoticePayload
		_ = json.Unmarshal(e.Payload, &p)
		if p.ActSequence == resp.AuditSequence && p.Recipient == string(crewmessage.RoleOperator) {
			phases[p.Phase]++
		}
	}
	if phases["claimed"] != 1 || phases["sent"] != 1 {
		t.Fatalf("operator notice phases for set %d = %v; want one claimed and one sent", resp.AuditSequence, phases)
	}

	sent, err := ar.ListForRunByCategory(ctx, runID, crewmessage.CategorySent)
	if err != nil || len(sent) != 1 {
		t.Fatalf("crew_message_sent rows on the held run = %d (%v); want the one operator notice", len(sent), err)
	}
	var env struct {
		Message json.RawMessage `json:"message"`
	}
	if err := json.Unmarshal(sent[0].Payload, &env); err != nil {
		t.Fatal(err)
	}
	msg, err := crewmessage.Parse(env.Message)
	if err != nil {
		t.Fatalf("parse notice: %v", err)
	}
	if msg.RecipientRole != crewmessage.RoleOperator || msg.SenderRole != crewmessage.RoleWatch || msg.Anchor.RunID != runID.String() {
		t.Fatalf("notice = recipient %s sender %s anchor %+v; want operator, watch, run %s", msg.RecipientRole, msg.SenderRole, msg.Anchor, runID)
	}
	ev := msg.Evidence
	if len(ev) != 2 || ev[0].Kind != crewmessage.EvidenceAuditEntry || ev[0].Ref != holdNoticeItoa(resp.AuditSequence) ||
		ev[1].Kind != crewmessage.EvidenceRun || ev[1].Ref != runID.String() {
		t.Fatalf("evidence = %+v; want exactly [{audit_entry %d} {run %s}]", ev, resp.AuditSequence, runID)
	}
	doc := string(env.Message)
	if !strings.Contains(doc, "E2E-SET-REASON") {
		t.Errorf("run-anchored notice lacks the inline act reason (Q3): %s", doc)
	}
	var sp runDispatchHoldAuditPayload
	_ = json.Unmarshal(sets[0].Payload, &sp)
	for _, leak := range []string{"E2E-EVIDENCE", sp.ExpiresAt.Format(time.RFC3339Nano), sp.ExpiresAt.Format("2006-01-02T15:04")} {
		if strings.Contains(doc, leak) {
			t.Errorf("run-anchored notice carries cross-run detail %q: %s", leak, doc)
		}
	}
	rows, err := crewmessage.NewStore(pool).ListByAnchor(ctx, crewmessage.AnchorFilter{RunID: &runID})
	if err != nil || len(rows) != 1 || rows[0].RecipientRole != crewmessage.RoleOperator || rows[0].SentSequence != sent[0].Sequence {
		t.Fatalf("crew rows on the run anchor = %+v (%v); want the one operator notice at %d", rows, err, sent[0].Sequence)
	}
}

// TestWatchHoldE2E_PreChangeSeatRefusedInsufficientScope: a seat attached
// before #5714 holds a token without write:runs. It is inside the widened
// profile, so it authenticates, but the verb answers 403 insufficient_scope
// and records nothing until the captain retires and re-attaches the seat
// (server/docs/crew.md).
func TestWatchHoldE2E_PreChangeSeatRefusedInsufficientScope(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	ar := audit.NewPostgresRepository(pool)
	rr := run.NewPostgresRepository(pool)
	seats := watchseat.NewPostgresRepository(pool)
	tokens := apitoken.NewPostgresRepository(pool)
	subject, _ := watchseat.SubjectFor(watchHoldE2ERepo)
	tok, err := tokens.Issue(ctx, subject, []string{watchseat.ScopeReadRuns, watchseat.ScopeReadAudit, watchseat.ScopeWriteMessages})
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	watchHoldE2EAttach(t, seats, tok.ID.String())
	s := watchHoldE2EServer(pool, ar, rr, seats, tokens, time.Now().UTC())
	runID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'running', 'local')`, runID, watchHoldE2ERepo); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	w := watchHoldE2EPost(s, runID, tok.PlainText,
		`{"action":"set","reason":"pre-change","expires_in_minutes":30,"evidence_paths":["p/a.go"]}`)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "insufficient_scope") {
		t.Fatalf("pre-change seat set = %d %s; want 403 insufficient_scope", w.Code, w.Body.String())
	}
	if sets, _ := ar.ListForRunByCategory(ctx, runID, CategoryRunDispatchHoldSet); len(sets) != 0 {
		t.Fatalf("a refused pre-change seat committed %d set rows", len(sets))
	}
}

func watchHoldE2EAttach(t *testing.T, seats *watchseat.PostgresRepository, tokenID string) watchseat.Seat {
	t.Helper()
	d := 60
	seat, err := seats.Attach(context.Background(), watchseat.AttachParams{Repository: watchHoldE2ERepo,
		Grants: []string{watchseat.GrantHoldDispatch}, DelayThresholdMinutes: &d, TokenID: tokenID,
		AttachedBy: "github:captain", CaptainSubject: "github:captain", CaptainSequence: 1,
		Unproven: true, ProofBasis: watchseat.ProofBasisInterimCaptainCredential})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	return seat
}

func watchHoldE2EServer(pool *pgxpool.Pool, ar audit.Repository, rr run.Repository, seats *watchseat.PostgresRepository, tokens apitoken.Repository, now time.Time) *Server {
	s := New(Config{Addr: "127.0.0.1:0", APITokenRepo: tokens, RunRepo: rr, AuditRepo: ar, WatchSeatRepo: seats,
		CampaignRepo: campaign.NewPostgresRepository(pool), CrewMailbox: crewmessage.NewMailbox(pool, 0)})
	s.nowFunc = func() time.Time { return now }
	s.watchCaptainRead = func(context.Context, *uuid.UUID, string) (*captain.Record, error) {
		return &captain.Record{Subject: "github:captain", AssignedSequence: 1}, nil
	}
	return s
}

func watchHoldE2EPost(s *Server, runID uuid.UUID, bearer, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+runID.String()+"/dispatch-hold", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	s.bgHoldNotices.Wait()
	return w
}
