package server

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// Each fixture owns a pgtest clone. All requests, including the six uploads,
// share a server, a seat and the real chain and mailbox stores in that clone.
type clearanceRoutesPG struct {
	*crewPG
	account, watch, operator string
	seat                     watchseat.Seat
}

func clearanceNewRoutesPG(t *testing.T, account string, seated bool) *clearanceRoutesPG {
	t.Helper()
	f := &clearanceRoutesPG{crewPG: newCrewPG(t), account: account}
	f.seedAccounts(t)
	cfg := f.srv.cfg
	cfg.APITokenRepo = apitoken.NewPostgresRepository(f.pool)
	cfg.MCPTokenRepo = mcptoken.NewPostgresRepository(f.pool)
	cfg.SigningRepo = signing.NewPostgresRepository(f.pool)
	cfg.WatchSeatRepo = watchseat.NewPostgresRepository(f.pool)
	cfg.ArtifactRepo = artifact.NewPostgresRepository(f.pool)
	cfg.ScopeAmendmentRepo = scopeamendment.NewPostgresRepository(f.pool)
	cfg.CampaignRepo = campaign.NewPostgresRepository(f.pool)
	cfg.ConcernRepo = concern.NewPostgresRepository(f.pool)
	f.srv = New(cfg)
	f.operator = f.token(t, "github:captain", account, "read:runs", "read:audit").PlainText
	if seated {
		tok := f.token(t, watchseat.SubjectPrefix+crewRepo, account, watchseat.Scopes()...)
		f.watch = tok.PlainText
		delay := 60
		seat, err := cfg.WatchSeatRepo.Attach(t.Context(), watchseat.AttachParams{
			AccountID: account, Repository: crewRepo, TokenID: tok.ID.String(), AttachedBy: "github:captain",
			CaptainSubject: "github:captain", CaptainSequence: 7, ProofBasis: "test",
			Grants: []string{watchseat.GrantHoldDispatch}, DelayThresholdMinutes: &delay,
		})
		if err != nil {
			t.Fatal(err)
		}
		f.seat = seat
	}
	f.srv.watchCaptainRead = func(context.Context, *uuid.UUID, string) (*captain.Record, error) {
		return &captain.Record{Subject: "github:captain", AssignedSequence: 7}, nil
	}
	return f
}

func (f *clearanceRoutesPG) token(t *testing.T, subject, account string, scopes ...string) *apitoken.Token {
	t.Helper()
	repo := f.srv.cfg.APITokenRepo
	var tok *apitoken.Token
	var err error
	if account == "" {
		tok, err = repo.Issue(t.Context(), subject, scopes)
	} else {
		tok, err = repo.IssueForAccount(t.Context(), subject, scopes, account)
	}
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func (f *clearanceRoutesPG) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func (f *clearanceRoutesPG) planned(t *testing.T, account, path string) uuid.UUID {
	t.Helper()
	id := f.accountRun(t, account)
	if path != "" {
		body := scopePlanBody(t, mkScope(path).Files)
		_, err := f.srv.cfg.ArtifactRepo.Create(t.Context(), artifact.CreateParams{StageID: f.stageOf(t, id), Kind: artifact.KindPlan, SchemaVersion: new("standard_v1"), Execution: new(1), Content: body, ContentHash: sha256Hex(body)})
		if err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func (f *clearanceRoutesPG) appendRow(t *testing.T, id uuid.UUID, category string) int64 {
	t.Helper()
	row, err := f.audit.AppendChained(t.Context(), audit.ChainAppendParams{RunID: id, Category: category, Timestamp: time.Now().UTC(), Payload: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	return row.Sequence
}

type clearancePostPG struct {
	*clearanceRoutesPG
	id, stage       uuid.UUID
	trigger, bearer string
	initialHold     int64
	req             *http.Request
}

// Prepare authentication and input before starting any handler clocks.
func (f *clearanceRoutesPG) prepare(t *testing.T, trigger, path string) *clearancePostPG {
	t.Helper()
	p := &clearancePostPG{clearanceRoutesPG: f, trigger: trigger}
	var req *http.Request
	scopes := []string{"mcp:read"}
	if trigger == "plan_submitted" {
		p.id = f.accountRun(t, f.account)
		p.stage = f.stageOf(t, p.id)
		f.exec(t, "UPDATE stages SET requires_approval=true WHERE id=$1", p.stage)
		key, err := f.srv.cfg.SigningRepo.Issue(t.Context(), p.id, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		body := scopePlanBody(t, mkScope(path).Files)
		req = httptest.NewRequest(http.MethodPost, "/v0/runs/"+p.id.String()+"/plan?stage_id="+p.stage.String(), strings.NewReader(string(body)))
		req.Header.Set("X-Fishhawk-Signature", hex.EncodeToString(ed25519.Sign(key.PrivateKey, signing.ComputeMessage(body))))
		req.Header.Set(stageExecutionHeader, "1")
	} else {
		scopes = append(scopes, "write:scope-amendments")
		p.id = f.planned(t, f.account, "old/original.go")
		f.exec(t, "UPDATE stages SET state='succeeded' WHERE run_id=$1", p.id)
		f.exec(t, "UPDATE runs SET workflow_spec=$2 WHERE id=$1", p.id, []byte(implementSpec3600))
		p.stage = uuid.New()
		f.exec(t, `INSERT INTO stages(id,run_id,sequence,stage_type,executor_kind,executor_ref,state,dispatched_at)
        VALUES ($1,$2,2,'implement','agent','claude-code','running',$3)`, p.stage, p.id, time.Now().UTC())
		req = httptest.NewRequest(http.MethodPost, "/v0/runs/"+p.id.String()+"/scope-amendments", strings.NewReader(validAmendmentBody))
	}
	tok, err := f.srv.cfg.MCPTokenRepo.Issue(t.Context(), mcptoken.IssueParams{RunID: p.id, Scopes: scopes})
	if err != nil {
		t.Fatal(err)
	}
	p.bearer = tok.PlainText
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok.PlainText)
	p.req = req
	return p
}

func (p *clearancePostPG) post() *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	p.srv.Handler().ServeHTTP(w, p.req)
	return w
}

func (p *clearancePostPG) stored(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	if w.Code != http.StatusCreated || strings.Contains(w.Body.String(), "clearance") {
		t.Fatalf("%s response %d %s", p.trigger, w.Code, w.Body)
	}
	stage, err := p.srv.cfg.RunRepo.GetStage(t.Context(), p.stage)
	if err != nil {
		t.Fatal(err)
	}
	if p.trigger == "plan_submitted" {
		var r planResponse
		if json.Unmarshal(w.Body.Bytes(), &r) != nil || r.StageID != p.stage || r.Idempotent || r.SchemaVersion != "standard_v1" ||
			stage.State != run.StageStateAwaitingApproval || !stage.RequiresApproval {
			t.Fatalf("plan %s, stage %s, approval %v", w.Body, stage.State, stage.RequiresApproval)
		}
		a, err := p.srv.cfg.ArtifactRepo.Get(t.Context(), r.ID)
		if err != nil || a.StageID != p.stage || a.Kind != artifact.KindPlan || a.ContentHash != r.ContentHash {
			t.Fatalf("plan %s, stored artifact %+v (%v)", w.Body, a, err)
		}
		return ""
	}
	var r scopeAmendmentResponse
	if json.Unmarshal(w.Body.Bytes(), &r) != nil || r.RunID != p.id || r.StageID != p.stage || r.Status != "pending" || stage.State != run.StageStateRunning {
		t.Fatalf("amendment %s, stage %s", w.Body, stage.State)
	}
	a, err := p.srv.cfg.ScopeAmendmentRepo.GetByID(t.Context(), r.ID)
	if err != nil || a.Status != scopeamendment.StatusPending || a.RunID != p.id || a.StageID != p.stage || len(a.Paths) != 2 || a.Paths[0].Path != clearanceRequestedPath {
		t.Fatalf("amendment %s, stored %+v (%v)", w.Body, a, err)
	}
	return r.ID.String()
}

func (p *clearancePostPG) read(t *testing.T, bearer, path string) *httptest.ResponseRecorder {
	t.Helper()
	return (&watchFixture{t: t, s: p.srv}).do(http.MethodGet, path, bearer, "")
}

func (p *clearancePostPG) answer(t *testing.T, amendment, outcome, reason string) (watchClearanceAnsweredPayload, int64) {
	t.Helper()
	rows, err := p.audit.ListForRun(t.Context(), p.id)
	if err != nil {
		t.Fatal(err)
	}
	var a watchClearanceAnsweredPayload
	var seq, ordinary, held int64
	for _, e := range rows {
		switch e.Category {
		case "plan_generated":
			if amendment == "" {
				ordinary = e.Sequence
			}
		case CategoryScopeAmendmentRequested:
			if amendment != "" && strings.Contains(string(e.Payload), amendment) {
				ordinary = e.Sequence
			}
		case CategoryRunDispatchHoldSet:
			if held != 0 {
				t.Fatal("second hold set")
			}
			held = e.Sequence
		case CategoryWatchClearanceAnswered:
			if seq != 0 || e.StageID == nil || *e.StageID != p.stage || e.ActorKind == nil || *e.ActorKind != audit.ActorAgent ||
				e.ActorSubject == nil || *e.ActorSubject != p.seat.Subject() || (e.AccountID == nil) != (p.account == "") ||
				e.AccountID != nil && e.AccountID.String() != p.account || strings.Contains(string(e.Payload), clearanceRequestedPath) {
				t.Fatalf("duplicate, wrong binding or path in answer %+v: %s", e, e.Payload)
			}
			seq = e.Sequence
			if err := json.Unmarshal(e.Payload, &a); err != nil {
				t.Fatal(err)
			}
		default:
			if strings.Contains(e.Category, "hold") || strings.Contains(e.Category, "delay") {
				t.Fatalf("advisory check wrote %s", e.Category)
			}
		}
	}
	if held != p.initialHold {
		t.Fatalf("hold changed from %d to %d", p.initialHold, held)
	}
	if ordinary == 0 || (outcome == "" && seq != 0) || outcome != "" && (seq <= ordinary || a.Trigger != p.trigger || a.AmendmentID != amendment ||
		a.RunID != p.id || a.SeatGeneration != p.seat.Generation || a.Outcome != outcome || a.Reason != reason ||
		a.HoldSequence != 0 || a.ClearanceID != "" || a.OverlapKey != "") {
		t.Fatalf("%s ordinary row %d, answer %d %+v, want %s/%s amendment %q", p.trigger, ordinary, seq, a, outcome, reason, amendment)
	}
	return a, seq
}

func (p *clearancePostPG) noticePG(t *testing.T, seq int64, outcome, reason string, peers ...uuid.UUID) int64 {
	t.Helper()
	rows, err := p.audit.ListGlobal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var sent int64
	for _, e := range rows {
		if e.Category != crewmessage.CategorySent {
			continue
		}
		var envelope struct{ Message json.RawMessage }
		if err := json.Unmarshal(e.Payload, &envelope); err != nil {
			t.Fatal(err)
		}
		m, err := crewmessage.Parse(envelope.Message)
		if err != nil {
			t.Fatal(err)
		}
		if len(m.Evidence) == 0 || m.Evidence[0].Ref != p.id.String() {
			continue
		}
		evidence := []crewmessage.EvidenceReference{{Kind: "run", Ref: p.id.String()}}
		if seq != 0 {
			evidence = append(evidence, crewmessage.EvidenceReference{Kind: "audit_entry", Ref: strconv.FormatInt(seq, 10)})
		}
		if sent != 0 || e.Sequence <= seq || e.ActorSubject == nil || *e.ActorSubject != p.seat.Subject() || e.ActorKind == nil || *e.ActorKind != audit.ActorAgent ||
			m.SenderRole != "watch" || m.RecipientRole != "captain" || m.Anchor.Repository != crewRepo || m.ResponseRequired ||
			!slices.Equal(m.Evidence, evidence) || !strings.HasPrefix(m.Payload.Summary, outcome+" ") ||
			!strings.Contains(m.Payload.Detail, "Trigger "+p.trigger+". Reason "+reason+".") ||
			strings.Contains(m.Payload.Detail, "without a check for a repeat") != (seq == 0) ||
			strings.Contains(m.Payload.Detail, "there is no audit reference") != (seq == 0) ||
			slices.ContainsFunc(peers, func(id uuid.UUID) bool { return strings.Contains(string(e.Payload), id.String()) }) || strings.Contains(string(e.Payload), clearanceRequestedPath) {
			t.Fatalf("notice for %s, answer %d: %s", p.id, seq, e.Payload)
		}
		sent = e.Sequence
		p.requireOwnership(t, sent, p.account, nil)
		detail := decodeCrewGet(t, p.read(t, p.operator, "/v0/crew-messages/"+strconv.FormatInt(sent, 10)))
		requireOnlyInsideEnvelope(t, detail.Rendered, m.Payload.Summary)
		if detail.SentSequence != sent || !strings.Contains(detail.Rendered, p.id.String()) {
			t.Fatalf("rendered notice %+v", detail)
		}
		feed := p.read(t, p.operator, "/v0/audit?category=crew_message_sent")
		items := watchClearanceAuditItems(t, feed.Body.String())
		if feed.Code != 200 || !slices.ContainsFunc(items, func(item auditEntryResponse) bool {
			return item.Sequence == sent && strings.Contains(string(item.Payload), m.Payload.Summary)
		}) {
			t.Fatalf("missing summary %d in %s", sent, feed.Body)
		}
	}
	if sent == 0 {
		t.Fatalf("no committed notice for %s", p.id)
	}
	return sent
}

type clearanceLostAck struct {
	watchseat.Repository
	calls int
}

func (s *clearanceLostAck) WithLiveSeat(ctx context.Context, account, id string, fn func(context.Context, pgx.Tx, watchseat.Seat) error) error {
	s.calls++
	if err := s.Repository.WithLiveSeat(ctx, account, id, fn); err != nil {
		return err
	}
	return errors.New("commit acknowledgement lost")
}

func TestWatchClearanceRoutesPG(t *testing.T) {
	t.Run("answer committed without acknowledgement", func(t *testing.T) {
		p := clearanceNewRoutesPG(t, crewAccountA, true).prepare(t, "plan_submitted", "p/a.go")
		seats := &clearanceLostAck{Repository: p.srv.cfg.WatchSeatRepo}
		p.srv.cfg.WatchSeatRepo = seats
		p.stored(t, p.post())
		p.answer(t, "", "clearance", "no_code_overlap")
		if seats.calls != 1 {
			t.Fatalf("retried ambiguous transaction: %d calls", seats.calls)
		}
		p.noticePG(t, 0, "unknown", "commit_failed")
	})
	t.Run("equal pending requests", func(t *testing.T) {
		p := clearanceNewRoutesPG(t, crewAccountA, true).prepare(t, "scope_amendment_pending", "")
		first := p.stored(t, p.post())
		_, seq := p.answer(t, first, "clearance", "no_code_overlap")
		client := watchFixture{t: t, s: p.srv}
		second := p.stored(t, client.do(http.MethodPost, "/v0/runs/"+p.id.String()+"/scope-amendments", p.bearer, validAmendmentBody))
		rows, err := p.audit.ListForRunByCategory(t.Context(), p.id, CategoryWatchClearanceAnswered)
		var a watchClearanceAnsweredPayload
		if err != nil || first == second || len(rows) != 2 || rows[0].Sequence != seq ||
			json.Unmarshal(rows[1].Payload, &a) != nil || a.AmendmentID != second || a.Outcome != "clearance" ||
			p.count(t, crewmessage.CategorySent) != 1 {
			t.Fatalf("two equal requests should commit two answers and one notice: %+v (%v)", rows, err)
		}
		p.noticePG(t, seq, "clearance", "no_code_overlap")
	})
	for _, trigger := range []string{"plan_submitted", "scope_amendment_pending"} {
		for _, tc := range []struct{ name, account, outcome, reason string }{
			{"clear", crewAccountA, "clearance", "no_code_overlap"},
			{"named null pair", "", "hold_recommended", "automatic_holds_unavailable"},
			{"anonymous peer", crewAccountA, "hold_withheld", "untenanted_peer_only"},
			{"existing hold", crewAccountA, "hold_withheld", "already_held"},
			{"merged", crewAccountA, "clearance_stale", "targets_stale"},
			{"unplanned", crewAccountA, "unknown", "plan_absent"},
			{"answer insert failed", crewAccountA, "hold_recommended", "automatic_holds_unavailable"},
		} {
			t.Run(trigger+"/"+tc.name, func(t *testing.T) {
				f := clearanceNewRoutesPG(t, tc.account, true)
				p := f.prepare(t, trigger, clearanceRequestedPath)
				account, path := tc.account, clearanceRequestedPath
				switch tc.name {
				case "existing hold":
					p.initialHold = f.appendRow(t, p.id, CategoryRunDispatchHoldSet)
				case "clear":
					path = "other/file.go"
				case "anonymous peer":
					account = ""
				case "unplanned":
					path = ""
				case "answer insert failed":
					f.exec(t, "ALTER TABLE audit_entries ADD CONSTRAINT refuse_answer CHECK (category <> 'watch_clearance_answered')")
				}
				peer := f.planned(t, account, path)
				if tc.name == "merged" {
					f.appendRow(t, peer, CategoryPRMerged)
				}
				amendment := p.stored(t, p.post())
				want := tc.outcome
				if tc.name == "answer insert failed" {
					want = ""
				}
				a, seq := p.answer(t, amendment, want, tc.reason)
				switch tc.name {
				case "named null pair":
					if !slices.Equal(a.LiveTargets, []uuid.UUID{peer}) || len(a.CodeOverlaps) != 1 || a.CodeOverlaps[0].RunID != peer || a.UntenantedPeers != 0 {
						t.Fatalf("null partition %+v", a)
					}
				case "anonymous peer":
					if a.UntenantedPeers != 1 || len(a.LiveTargets)+len(a.CodeOverlaps)+len(a.StaleTargets)+len(a.ExcludedTargets)+len(a.DocsOnlyOverlaps) != 0 {
						t.Fatalf("count-only peer %+v", a)
					}
				case "merged":
					if !slices.Equal(a.StaleTargets, []uuid.UUID{peer}) {
						t.Fatalf("stale targets %+v", a)
					}
				}
				p.noticePG(t, seq, tc.outcome, tc.reason, peer)
				if f.count(t, crewmessage.CategorySent) != 1 {
					t.Fatal("expected one notice")
				}
			})
		}
	}
}

// Compare entire restricted responses across independent databases. Preserve
// field presence, cursors, counts, categories, evidence and error details.
// Check forbidden values before substituting incidental identifiers.
func clearanceSnapshotPG(t *testing.T, w *httptest.ResponseRecorder, ids ...uuid.UUID) string {
	t.Helper()
	body := w.Body.String()
	for _, marker := range []string{CategoryWatchClearanceAnswered, crewmessage.CategorySent, clearanceRequestedPath,
		"hold_recommended", "hold_withheld", "untenanted_peer_only", "automatic_holds_unavailable", "live_targets", "Captain attention required"} {
		if strings.Contains(body, marker) {
			t.Fatalf("restricted response contains %q: %s", marker, body)
		}
	}
	for _, id := range ids {
		if strings.Contains(body, id.String()) {
			t.Fatalf("restricted response contains peer %s: %s", id, body)
		}
	}
	var v any
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	var normalize func(any)
	normalize = func(x any) {
		switch y := x.(type) {
		case []any:
			for _, item := range y {
				normalize(item)
			}
		case map[string]any:
			for k, item := range y {
				switch k {
				case "request_id", "id", "run_id", "token_run_id", "stage_id", "artifact_id", "entry_hash", "prev_hash", "sequence", "ts", "created_at", "updated_at", "started_at", "completed_at":
					if item != nil {
						y[k] = "<" + k + ">"
					}
				default:
					normalize(item)
				}
			}
		}
	}
	normalize(v)
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Check every page against the unpaginated result in the same database,
// including the last cursor. A hidden row must not cost a visible slot.
func (p *clearancePostPG) pages(t *testing.T, bearer, path string, whole *httptest.ResponseRecorder) {
	t.Helper()
	items := watchClearanceAuditItems(t, whole.Body.String())
	if !watchClearanceHasCategory(items, "run_started") || !watchClearanceHasCategory(items, "plan_generated") ||
		!watchClearanceHasCategory(items, "stage_started") {
		t.Fatalf("ordinary rows lost: %s", whole.Body)
	}
	cursor := ""
	for i, item := range items {
		w := p.read(t, bearer, path+"?limit=1&cursor="+url.QueryEscape(cursor))
		var page struct {
			Items []auditEntryResponse
			Next  string `json:"next_cursor"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) != 1 ||
			!reflect.DeepEqual(page.Items[0], item) || (page.Next == "") != (i == len(items)-1) {
			t.Fatalf("%s page %d: %d %s, want row %d of %d", path, i, w.Code, w.Body, item.Sequence, len(items))
		}
		cursor = page.Next
	}
}

const clearanceCrewListPG = "/v0/crew-messages?repository=" + crewRepo

func (p *clearancePostPG) visible(t *testing.T, seq, sent int64, outcome string, hidden, foreign uuid.UUID) {
	t.Helper()
	path := "/v0/runs/" + p.id.String()
	for _, token := range []string{p.operator, p.watch} {
		queries := []string{"/audit", "/audit?category=watch_clearance_answered"}
		if token == p.operator {
			queries = append(queries, "/audit?chain=true")
		} else {
			requireCrewRefusal(t, p.read(t, token, path+"/audit?chain=true"), 403, "watch_route_forbidden")
		}
		for _, q := range queries {
			w := p.read(t, token, path+q)
			rows := watchClearanceAuditItems(t, w.Body.String())
			if w.Code != 200 || !slices.ContainsFunc(rows, func(e auditEntryResponse) bool {
				return e.Sequence == seq && e.Category == CategoryWatchClearanceAnswered && strings.Contains(string(e.Payload), outcome) &&
					!strings.Contains(string(e.Payload), clearanceRequestedPath) && !strings.Contains(string(e.Payload), hidden.String()) && !strings.Contains(string(e.Payload), foreign.String())
			}) {
				t.Fatalf("authorized audit %s %d %s", q, w.Code, w.Body)
			}
		}
		w := p.read(t, token, clearanceCrewListPG)
		var list crewMessageListResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list.Items) != 1 || list.Items[0].SentSequence != sent ||
			strings.Contains(w.Body.String(), outcome) || strings.Contains(w.Body.String(), "summary") {
			t.Fatalf("crew metadata %d %s", w.Code, w.Body)
		}
		detail := decodeCrewGet(t, p.read(t, token, "/v0/crew-messages/"+strconv.FormatInt(sent, 10)))
		requireOnlyInsideEnvelope(t, detail.Rendered, outcome+" Captain attention required.")
		if w := p.read(t, token, path); w.Code != 200 || strings.Contains(w.Body.String(), outcome) {
			t.Fatalf("run %d %s", w.Code, w.Body)
		}
	}
	requireCrewRefusal(t, p.read(t, p.watch, "/v0/audit"), 403, "watch_route_forbidden")
	requireCrewRefusal(t, p.read(t, p.watch, path+"/gate-view"), 403, "watch_route_forbidden")
	if w := p.read(t, p.operator, path+"/gate-view"); w.Code != 200 || strings.Contains(w.Body.String(), outcome) {
		t.Fatalf("gate %d %s", w.Code, w.Body)
	}
	w := p.read(t, p.operator, "/v0/audit?category=watch_clearance_answered")
	if rows := watchClearanceAuditItems(t, w.Body.String()); w.Code != 200 || len(rows) != 1 || rows[0].Sequence != seq {
		t.Fatalf("operator feed %d %s", w.Code, w.Body)
	}
}

func clearanceVisibilityStatePG(t *testing.T, collision bool) map[string]string {
	t.Helper()
	f := clearanceNewRoutesPG(t, crewAccountA, true)
	p := f.prepare(t, "plan_submitted", clearanceRequestedPath)
	hidden := f.planned(t, "", clearanceRequestedPath)
	foreign := f.planned(t, crewAccountB, clearanceRequestedPath)
	file, outcome, reason := "disjoint.go", "hold_withheld", "untenanted_peer_only"
	if collision {
		file, outcome, reason = clearanceRequestedPath, "hold_recommended", "automatic_holds_unavailable"
	}
	named := f.planned(t, crewAccountA, file)
	f.appendRow(t, p.id, "run_started")
	p.stored(t, p.post())
	f.appendRow(t, p.id, "stage_started")
	a, seq := p.answer(t, "", outcome, reason)
	if a.UntenantedPeers != 1 || slices.Contains(a.LiveTargets, named) != collision || slices.Contains(a.LiveTargets, foreign) {
		t.Fatalf("partition or verdict did not distinguish the fixtures: %+v", a)
	}
	sent := p.noticePG(t, seq, outcome, reason, hidden, foreign, named)
	path := "/v0/runs/" + p.id.String()
	point := "/v0/crew-messages/" + strconv.FormatInt(sent, 10)
	runSubject := "mcp:run:" + p.id.String()
	snapshots := map[string]string{}
	for _, reader := range []struct{ name, bearer, chain, crew string }{
		{"run", p.bearer, "run_token_forbidden", "insufficient_scope"},
		{"run with audit", f.token(t, runSubject, f.account, "read:runs", "read:audit", "write:messages").PlainText, "run_token_forbidden", "cross_run_crew_message"},
		{"without audit", f.token(t, "github:dev", f.account, "read:runs").PlainText, "insufficient_scope", "insufficient_scope"},
		{"anonymous", "", "account_forbidden", "authentication_required"},
	} {
		get := func(key, route string, code int, refusal string) *httptest.ResponseRecorder {
			t.Helper()
			w := p.read(t, reader.bearer, route)
			if refusal != "" {
				requireCrewRefusal(t, w, code, refusal)
			} else if w.Code != 200 {
				t.Fatalf("%s %s: %d %s", reader.name, route, w.Code, w.Body)
			}
			snapshots[reader.name+"/"+key] = clearanceSnapshotPG(t, w, hidden, foreign, named)
			return w
		}
		for _, feed := range []string{path + "/audit", "/v0/audit"} {
			key := "global"
			if feed != "/v0/audit" {
				key = "run audit"
			}
			if reader.name == "anonymous" && key == "run audit" {
				get(key, feed, 403, "account_forbidden")
				get(key+" filtered", feed+"?category=watch_clearance_answered", 403, "account_forbidden")
				continue
			}
			whole := get(key, feed, 200, "")
			p.pages(t, reader.bearer, feed, whole)
			for _, category := range []string{"watch_clearance_answered", "crew_message_sent"} {
				w := get(key+category, feed+"?category="+category, 200, "")
				if len(watchClearanceAuditItems(t, w.Body.String())) != 0 {
					t.Fatalf("unexpected rows: %s", w.Body)
				}
			}
		}
		get("chain", path+"/audit?chain=true", 403, reader.chain)
		if reader.name == "anonymous" {
			get("run", path, 403, "account_forbidden")
			get("gate", path+"/gate-view", 403, "account_forbidden")
		} else {
			get("run", path, 200, "")
			if reader.name == "without audit" {
				get("gate", path+"/gate-view", 403, "insufficient_scope")
			} else {
				get("gate", path+"/gate-view", 200, "")
			}
		}
		status := 403
		if reader.name == "anonymous" {
			status = 401
		}
		get("list", clearanceCrewListPG, status, reader.crew)
		get("point", point, status, reader.crew)
	}
	p.visible(t, seq, sent, outcome, hidden, foreign)
	p.otherAccount(t, crewAccountB, sent)
	return snapshots
}

func TestWatchClearanceVisibilityPG(t *testing.T) {
	t.Run("different answers same restricted views", func(t *testing.T) {
		baseline := clearanceVisibilityStatePG(t, false)
		changed := clearanceVisibilityStatePG(t, true)
		if len(changed) != len(baseline) {
			t.Fatalf("view count changed from %d to %d", len(baseline), len(changed))
		}
		for k, body := range changed {
			if baseline[k] != body {
				t.Errorf("answer changed %s: %s vs %s", k, baseline[k], body)
			}
		}
	})
	t.Run("account reader of unassigned run notice", func(t *testing.T) {
		f := clearanceNewRoutesPG(t, "", true)
		p := f.prepare(t, "plan_submitted", clearanceRequestedPath)
		p.stored(t, p.post())
		_, seq := p.answer(t, "", "clearance", "no_code_overlap")
		sent := p.noticePG(t, seq, "clearance", "no_code_overlap")
		p.otherAccount(t, crewAccountA, sent)
		path := "/v0/runs/" + p.id.String()
		requireCrewRefusal(t, p.read(t, "", path+"/audit?chain=true"), 401, "authentication_required")
		requireCrewRefusal(t, p.read(t, "", path+"/gate-view"), 401, "authentication_required")
		for _, feed := range []string{path + "/audit", "/v0/audit"} {
			w := p.read(t, "", feed)
			clearanceSnapshotPG(t, w)
			if w.Code != 200 || !watchClearanceHasCategory(watchClearanceAuditItems(t, w.Body.String()), "plan_generated") {
				t.Fatalf("anonymous ordinary audit %d %s", w.Code, w.Body)
			}
		}
	})
}

// #6635 includes repository-anchored messages without an account. Even
// knowing the sequence must not distinguish one from a nonexistent message.
func (p *clearancePostPG) otherAccount(t *testing.T, account string, sent int64) {
	t.Helper()
	token := p.token(t, "github:other", account, "read:audit", "read:runs").PlainText
	point := func(n int64) *httptest.ResponseRecorder {
		return p.read(t, token, "/v0/crew-messages/"+strconv.FormatInt(n, 10))
	}
	requireCrewMissing(t, point(sent), point(crewMissingSequence))
	for _, route := range []string{clearanceCrewListPG, "/v0/audit?category=crew_message_sent"} {
		w := p.read(t, token, route)
		var list struct{ Items []json.RawMessage }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &list) != nil || list.Items == nil || len(list.Items) != 0 {
			t.Fatalf("foreign notice in %s: %d %s", route, w.Code, w.Body)
		}
	}
}

// Ordinary plan overlap also calls ListRuns. Intercept only the first page
// of the deadline-bound scan, retaining the real repository and stage CAS.
type clearanceScanPG struct {
	run.Repository
	run.StageCASTransitioner
	first func(context.Context)
}

func (r clearanceScanPG) ListRuns(ctx context.Context, q run.ListRunsFilter) ([]*run.Run, error) {
	if end, ok := ctx.Deadline(); ok && q.State == string(run.StatePending) {
		ctx.Value(clearanceTimingKey{}).(*clearanceTimedPG).readEnd = end
		if r.first != nil {
			r.first(ctx)
		}
	}
	return r.Repository.ListRuns(ctx, q)
}

func (f *clearanceRoutesPG) scan(first func(context.Context)) {
	r := f.srv.cfg.RunRepo
	f.srv.cfg.RunRepo = clearanceScanPG{r, r.(run.StageCASTransitioner), first}
}

func (f *clearanceRoutesPG) listings(t *testing.T, list clearanceListing) {
	t.Helper()
	f.exec(t, "UPDATE runs SET installation_id=42")
	f.srv.cfg.GitHub = &githubclient.Client{Tokens: &fakeTokenProvider{tok: "ghs_test"}, HTTP: &http.Client{Transport: list}}
}

func (p *clearancePostPG) sweep(t *testing.T, incomplete bool, listed int) TestSweepPayload {
	t.Helper()
	rows, err := p.audit.ListForRunByCategory(t.Context(), p.id, categoryPlanTestSweep)
	var sweep TestSweepPayload
	if err != nil || len(rows) != 1 || rows[0].StageID == nil || *rows[0].StageID != p.stage ||
		json.Unmarshal(rows[0].Payload, &sweep) != nil || sweep.Incomplete != incomplete || sweep.ListedDirs != listed {
		t.Fatalf("sweep for %s: %d rows, %+v (%v)", p.id, len(rows), sweep, err)
	}
	return sweep
}

// The six uploads share a repository. Match each scan deadline to its request.
type clearanceTimingKey struct{}

type clearanceTimedPG struct {
	response       *httptest.ResponseRecorder
	start, readEnd time.Time
	elapsed        time.Duration
}

func (p *clearancePostPG) timed() clearanceTimedPG {
	result := clearanceTimedPG{response: httptest.NewRecorder()}
	req := p.req.WithContext(context.WithValue(p.req.Context(), clearanceTimingKey{}, &result))
	handler := p.srv.Handler()
	result.start = time.Now()
	handler.ServeHTTP(result.response, req)
	result.elapsed = time.Since(result.start)
	return result
}

func (p *clearancePostPG) checkTime(t *testing.T, result clearanceTimedPG, minimum time.Duration, outcome, reason string) {
	t.Helper()
	t.Logf("%s %s took %s", p.trigger, p.id, result.elapsed)
	// Pin both production bounds. Only scheduling between ServeHTTP and
	// handler entry gets a tolerance. Unseated requests have no scan.
	if outcome != "" {
		delta := result.readEnd.Sub(result.start) - 20600*time.Millisecond
		if delta < 0 || delta > min(timescale.D(time.Second), 1250*time.Millisecond) {
			t.Fatalf("%s scan cutoff drift %v", p.trigger, delta)
		}
	}
	if result.elapsed < minimum || result.elapsed > 25*time.Second {
		t.Fatalf("route took %v, minimum %v, target 25s", result.elapsed, minimum)
	}
	amendment := p.stored(t, result.response)
	_, seq := p.answer(t, amendment, outcome, reason)
	if outcome != "" {
		p.noticePG(t, seq, outcome, reason)
	}
}

// Both delayed preambles spend the original handler budget. A fresh 20.6s
// scan after either one would leave the wrong absolute deadline.
func clearanceExpiredRoutesPG(t *testing.T) {
	plan := clearanceNewRoutesPG(t, crewAccountA, true).prepare(t, "plan_submitted", "p/a.go")
	amend := clearanceNewRoutesPG(t, crewAccountA, true).prepare(t, "scope_amendment_pending", "")
	var canceled bool
	plan.listings(t, func(ctx context.Context, _ string) (string, error) {
		start := time.Now()
		select {
		case <-ctx.Done():
			canceled = ctx.Err() == context.DeadlineExceeded && time.Since(start) >= 6*time.Second
			return "", ctx.Err()
		case <-time.After(timescale.D(10 * time.Second)):
			return "", errors.New("sweep did not cancel listing")
		}
	})
	page := &pageClassRecorder{}
	amend.srv.issueNotifier = clearanceRoutePage{page, func() { time.Sleep(min(timescale.D(1500*time.Millisecond), 3*time.Second)) }}
	var wg sync.WaitGroup
	posts := []*clearancePostPG{plan, amend}
	results := make([]clearanceTimedPG, len(posts))
	for i, p := range posts {
		wg.Go(func() {
			p.scan(func(ctx context.Context) {
				select {
				case <-ctx.Done():
				case <-time.After(timescale.D(24 * time.Second)):
					t.Error("peer scan did not expire")
				}
			})
			results[i] = p.timed()
		})
	}
	wg.Wait()
	if !canceled || !slices.Equal(page.pageClass, []uuid.UUID{amend.id}) {
		t.Fatalf("listing canceled %v, pages %v", canceled, page.pageClass)
	}
	plan.sweep(t, true, 0)
	for i, p := range posts {
		p.checkTime(t, results[i], 20600*time.Millisecond, "unknown", "check_timeout")
	}
	amend.deadline(t, results[1], true)
}

func (p *clearancePostPG) deadline(t *testing.T, result clearanceTimedPG, checked bool) {
	t.Helper()
	w := result.response
	rows, err := p.audit.ListForRunByCategory(t.Context(), p.id, CategoryScopeAmendmentRequested)
	var filing, response scopeAmendmentResponse
	if err != nil || len(rows) != 1 || json.Unmarshal(rows[0].Payload, &filing) != nil || json.Unmarshal(w.Body.Bytes(), &response) != nil ||
		filing.StageDeadlineSecondsRemaining == nil || response.StageDeadlineSecondsRemaining == nil ||
		filing.AmendmentPollWindowSeconds == nil || *filing.AmendmentPollWindowSeconds != 900 ||
		response.AmendmentPollWindowSeconds == nil || *response.AmendmentPollWindowSeconds != 900 {
		t.Fatalf("missing deadline snapshots: %s (%v)", w.Body, err)
	}
	diff := *filing.StageDeadlineSecondsRemaining - *response.StageDeadlineSecondsRemaining
	if checked && (diff < 19 || diff > int(result.elapsed/time.Second)+1) || !checked && diff != 0 {
		t.Fatalf("check=%v, filing and response differ by %d seconds", checked, diff)
	}
}

// A mutex around a repository's clearance checks would prevent the sixth
// first page from arriving. Each request has a different run and scope.
func clearanceSixUploadsPG(t *testing.T) {
	f := clearanceNewRoutesPG(t, crewAccountA, true)
	const n = 6
	var posts [n]*clearancePostPG
	var results [n]clearanceTimedPG
	for i := range posts {
		posts[i] = f.prepare(t, "plan_submitted", "p"+strconv.Itoa(i)+"/a.go")
	}
	// Keep this real delay below the fixed production 8s listing cutoff.
	delay := min(timescale.D(6*time.Second), 6200*time.Millisecond)
	f.listings(t, func(ctx context.Context, _ string) (string, error) {
		select {
		case <-time.After(delay):
			return `[{"name":"a_test.go","type":"file"}]`, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	entered := make(chan struct{}, n)
	start, release := make(chan struct{}), make(chan struct{})
	f.scan(func(ctx context.Context) {
		select {
		case entered <- struct{}{}:
		case <-ctx.Done():
			return
		}
		select {
		case <-release:
		case <-ctx.Done():
			t.Error("scan expired at barrier")
		}
	})
	var wg sync.WaitGroup
	for i, p := range posts {
		wg.Go(func() { <-start; results[i] = p.timed() })
	}
	close(start)
	func() {
		defer wg.Wait()
		defer close(release)
		end := time.Now().Add(min(timescale.D(15*time.Second), 19*time.Second))
		for range n {
			clearanceAwait(t, entered, end)
		}
	}()
	for i, p := range posts {
		p.checkTime(t, results[i], delay, "clearance", "no_code_overlap")
		if sweep := p.sweep(t, false, 1); len(sweep.Findings) != 1 || sweep.Findings[0].TriggerPath != "p"+strconv.Itoa(i)+"/a.go" {
			t.Fatalf("wrong sweep %+v", sweep)
		}
	}
	if f.count(t, crewmessage.CategorySent) != n || f.count(t, CategoryWatchClearanceAnswered) != n {
		t.Fatal("lost or duplicated concurrent work")
	}
}

func clearanceRunWaitPG(t *testing.T, p *clearancePostPG) {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	p.scan(func(ctx context.Context) {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	var wg sync.WaitGroup
	var result clearanceTimedPG
	wg.Go(func() { result = p.timed() })
	defer wg.Wait()
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(6*time.Second))
	defer cancel()
	end, _ := ctx.Deadline()
	clearanceAwait(t, entered, end)
	// Take the lock after ordinary writes. Observe a real PG waiter before
	// measuring the delay, which must fit the shared two-second lock budget.
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(ctx, "SELECT id FROM runs WHERE id=$1 FOR UPDATE", p.id)
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	for {
		var waiting bool
		err = p.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database()
            AND $1=ANY(pg_blocking_pids(pid)))`, tx.Conn().PgConn().PID()).Scan(&waiting)
		if err != nil {
			t.Fatalf("no waiting run lock: %v", err)
		}
		if waiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	hold := min(timescale.D(1150*time.Millisecond), 1250*time.Millisecond)
	time.Sleep(hold)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	p.checkTime(t, result, hold, "clearance", "no_code_overlap")
}

func TestWatchClearanceRouteBudgetPG(t *testing.T) {
	t.Run("six simultaneous uploads", clearanceSixUploadsPG)
	t.Run("expired scans after listing cutoff and page", clearanceExpiredRoutesPG)
	for _, trigger := range []string{"plan_submitted", "scope_amendment_pending"} {
		t.Run(trigger+"/run lock", func(t *testing.T) {
			clearanceRunWaitPG(t, clearanceNewRoutesPG(t, crewAccountA, true).prepare(t, trigger, "p/a.go"))
		})
		for _, category := range []string{"watch_clearance_answered", "crew_message_sent"} {
			t.Run(trigger+"/slow "+category, func(t *testing.T) {
				p := clearanceNewRoutesPG(t, crewAccountA, true).prepare(t, trigger, "p/a.go")
				// Stall just this insert beyond the reserved 1.2s, inside
				// Postgres, so success requires time donated by earlier work.
				delay := min(timescale.D(1350*time.Millisecond), 2*time.Second)
				p.exec(t, `CREATE FUNCTION delay_insert() RETURNS trigger LANGUAGE plpgsql AS $$
                    BEGIN
                      IF NEW.category = TG_ARGV[0] THEN PERFORM pg_sleep(TG_ARGV[1]::float8); END IF;
                      RETURN NEW;
                    END $$;
                    CREATE TRIGGER delay_clearance BEFORE INSERT ON audit_entries
                    FOR EACH ROW EXECUTE FUNCTION delay_insert('`+category+`','`+strconv.FormatFloat(delay.Seconds(), 'f', 3, 64)+`')`)
				p.scan(nil)
				p.checkTime(t, p.timed(), delay, "clearance", "no_code_overlap")
			})
		}
	}
	t.Run("unseated listing beyond eight seconds", func(t *testing.T) {
		p := clearanceNewRoutesPG(t, crewAccountA, false).prepare(t, "plan_submitted", "p/a.go")
		delay := min(timescale.D(8250*time.Millisecond), 9*time.Second)
		parent, cancel := context.WithTimeout(p.req.Context(), timescale.D(20*time.Second))
		defer cancel()
		p.req = p.req.WithContext(parent)
		original, _ := parent.Deadline()
		p.listings(t, func(ctx context.Context, _ string) (string, error) {
			if end, ok := ctx.Deadline(); !ok || !end.Equal(original) {
				t.Errorf("unseated deadline %v, want %v", end, original)
			}
			select {
			case <-time.After(delay):
				return `[{"name":"a_test.go","type":"file"}]`, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		})
		p.checkTime(t, p.timed(), delay, "", "")
		sweep := p.sweep(t, false, 1)
		if len(sweep.Findings) != 1 || !slices.Equal(sweep.Findings[0].MissingTests, []string{"p/a_test.go"}) || p.count(t, crewmessage.CategorySent) != 0 {
			t.Fatalf("unseated sweep %+v", sweep)
		}
	})
	t.Run("unseated filing time", func(t *testing.T) {
		p := clearanceNewRoutesPG(t, crewAccountA, false).prepare(t, "scope_amendment_pending", "")
		delay := min(timescale.D(1200*time.Millisecond), 2*time.Second)
		p.srv.issueNotifier = clearanceRoutePage{&pageClassRecorder{}, func() { time.Sleep(delay) }}
		result := p.timed()
		p.checkTime(t, result, delay, "", "")
		p.deadline(t, result, false)
		if p.count(t, crewmessage.CategorySent) != 0 {
			t.Fatal("notice without a seat")
		}
	})
}
