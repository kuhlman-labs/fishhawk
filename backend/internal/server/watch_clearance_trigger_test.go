package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/specialistjob"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

const clearanceRequestedPath = "backend/internal/server/extra.go" // validAmendmentBody

// The real guard needs a transaction. Here each fresh fixture has no prior
// delivery. Validate the document and record the same global envelope as Send.
type clearanceRouteSender struct {
	audit *auditFake
	fail  bool
}

func (s *clearanceRouteSender) SendGuarded(ctx context.Context, p crewmessage.SendParams, _ time.Time, _ crewmessage.SendGuard) (*crewmessage.Row, error) {
	return s.Send(ctx, p)
}

func (s *clearanceRouteSender) Send(ctx context.Context, p crewmessage.SendParams) (*crewmessage.Row, error) {
	if s.fail {
		return nil, errors.New("private send failure")
	}
	if _, err := crewmessage.Parse(p.RawMessage); err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]json.RawMessage{"message": p.RawMessage})
	if err != nil {
		return nil, err
	}
	_, err = s.audit.AppendGlobalChained(ctx, audit.GlobalChainAppendParams{
		Category: crewmessage.CategorySent, Payload: body, AccountID: p.AccountID,
		ActorKind: &p.Actor.Kind, ActorSubject: &p.Actor.Subject, Timestamp: time.Now().UTC(),
	})
	return &crewmessage.Row{}, err
}

type clearanceRouteWork struct {
	concurrency.Store
	SpecialistJobStore
	jobs, slots atomic.Int32
}

func (w *clearanceRouteWork) Admit(context.Context, concurrency.Request) (concurrency.Admission, error) {
	w.slots.Add(1)
	return concurrency.Admission{}, errors.New("unexpected slot")
}

func (w *clearanceRouteWork) Create(context.Context, specialistjob.CreateParams) (*specialistjob.Job, error) {
	w.jobs.Add(1)
	return nil, errors.New("unexpected job")
}

func (w *clearanceRouteWork) AdmitJob(context.Context, specialistjob.AdmitParams) (*specialistjob.Admission, error) {
	w.jobs.Add(1)
	return nil, errors.New("unexpected job admission")
}

// Shared by signed plan uploads and bearer-authenticated amendments. The
// subject starts without stages so each test can choose the stored event.
type watchClearanceRouteFixture struct {
	*watchClearanceFixture
	subject  *run.Run
	seats    *watchseat.MemoryRepository
	seat     watchseat.Seat
	captain  captain.Record
	signing  *signingFake
	token    string
	page     pageClassRecorder
	sender   *clearanceRouteSender
	reviewer fakePlanReviewer
	work     clearanceRouteWork
}

func newWatchClearanceRoute(t *testing.T, account string, grant bool) *watchClearanceRouteFixture {
	t.Helper()
	f := &watchClearanceRouteFixture{watchClearanceFixture: newWatchClearanceFixture(t),
		seats: watchseat.NewMemoryRepository(), signing: newSigningFake()}
	f.subject = f.rr.seedRun()
	f.subject.AccountID = account
	f.au.stampSequence = true
	seat := decideSeat(t)
	if grant {
		seat = grantedSeat(t)
	}
	seat.AccountID, seat.Generation, seat.CaptainSequence = account, 4, 19
	f.seat = f.seats.Put(seat)
	f.captain = captain.Record{Subject: seat.CaptainSubject, AssignedSequence: seat.CaptainSequence}
	tokens := newFakeMCPTokenRepo()
	token, err := tokens.Issue(t.Context(), mcptoken.IssueParams{RunID: f.subject.ID,
		Scopes: []string{"mcp:read", "write:scope-amendments"}})
	if err != nil {
		t.Fatal(err)
	}
	f.token = token.PlainText
	cfg := f.s.cfg
	cfg.RunRepo = &clearanceRouteRuns{overlapRunRepo: f.rr}
	cfg.MCPTokenRepo, cfg.SigningRepo, cfg.WatchSeatRepo = tokens, f.signing, f.seats
	cfg.PlanReviewers = singleReviewerSet{reviewer: &f.reviewer}
	cfg.Concurrency, cfg.SpecialistJobs = &f.work, &f.work
	f.s = New(cfg)
	f.s.issueNotifier = &f.page
	f.s.watchCaptainRead = func(context.Context, *uuid.UUID, string) (*captain.Record, error) {
		rec := f.captain
		return &rec, nil
	}
	f.sender = &clearanceRouteSender{audit: f.au}
	old := watchClearanceSenderFor
	watchClearanceSenderFor = func(s *Server) watchClearanceSender {
		if s == f.s {
			if f.sender == nil {
				return nil
			}
			return f.sender
		}
		return old(s)
	}
	t.Cleanup(func() { watchClearanceSenderFor = old })
	return f
}

func (f *watchClearanceRouteFixture) implement(t *testing.T) *run.Stage {
	t.Helper()
	f.subject.WorkflowID, f.subject.WorkflowSpec = "feature_change", []byte(implementSpec3600)
	first := f.rr.seedStage(f.subject.ID, 0, run.StageStateSucceeded)
	seedBudgetPlanArtifact(t, f.art, first.ID, overlapPlan("original.go"))
	stage := f.rr.seedStage(f.subject.ID, 1, run.StageStateRunning)
	stage.Type = run.StageTypeImplement
	return stage
}

func (f *watchClearanceRouteFixture) request(ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, "/v0/runs/"+f.subject.ID.String()+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+f.token)
	w := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(w, req)
	return w
}

func (f *watchClearanceRouteFixture) post(t *testing.T, stage *run.Stage) scopeAmendmentResponse {
	t.Helper()
	w := f.request(t.Context(), http.MethodPost, "/scope-amendments", validAmendmentBody)
	var r scopeAmendmentResponse
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &r) != nil ||
		r.Status != "pending" || r.RunID != f.subject.ID || r.StageID != stage.ID || r.ID == uuid.Nil ||
		r.Reason != "the seam needs these" || len(r.Paths) != 2 || r.Paths[0].Path != clearanceRequestedPath ||
		strings.Contains(w.Body.String(), "watch_clearance") {
		t.Fatalf("amendment response %d %s", w.Code, w.Body)
	}
	a, err := f.sa.GetByID(t.Context(), r.ID)
	if err != nil || a.Status != scopeamendment.StatusPending || stage.State != run.StageStateRunning ||
		!slices.Equal(f.page.pageClass, []uuid.UUID{r.RunID}) {
		t.Fatalf("pending row %+v (%v), stage %s, pages %v", a, err, stage.State, f.page.pageClass)
	}
	if len(f.au.appended) == 0 || f.au.appended[0].Category != CategoryScopeAmendmentRequested ||
		!strings.Contains(string(f.au.appended[0].Payload), r.ID.String()) {
		t.Fatalf("missing filing audit for %s", r.ID)
	}
	if len(f.reviewer.calls) != 0 || f.work.jobs.Load() != 0 || f.work.slots.Load() != 0 {
		t.Fatalf("unexpected reviews/jobs/slots %d/%d/%d", len(f.reviewer.calls), f.work.jobs.Load(), f.work.slots.Load())
	}
	return r
}

func (f *watchClearanceRouteFixture) notice(t *testing.T, outcome string, sequence int64) *crewmessage.Message {
	t.Helper()
	if len(f.au.globalAppended) != 1 {
		t.Fatalf("global rows = %d, want one notice", len(f.au.globalAppended))
	}
	row := f.au.globalAppended[0]
	var envelope struct{ Message json.RawMessage }
	if err := json.Unmarshal(row.Payload, &envelope); err != nil {
		t.Fatal(err)
	}
	m, err := crewmessage.Parse(envelope.Message)
	if err != nil || row.Category != crewmessage.CategorySent || row.ActorSubject == nil || *row.ActorSubject != f.seat.Subject() ||
		row.ActorKind == nil || *row.ActorKind != audit.ActorAgent || (row.AccountID == nil) != (f.subject.AccountID == "") ||
		(row.AccountID != nil && row.AccountID.String() != f.subject.AccountID) ||
		m.Anchor.Repository != f.subject.Repo || m.SenderRole != "watch" || m.RecipientRole != "captain" ||
		!strings.HasPrefix(m.Payload.Summary, outcome+" ") {
		t.Fatalf("wrong notice %+v (%v)", row, err)
	}
	want := []crewmessage.EvidenceReference{{Kind: "run", Ref: f.subject.ID.String()}}
	if sequence > 0 {
		want = append(want, crewmessage.EvidenceReference{Kind: "audit_entry", Ref: strconv.FormatInt(sequence, 10)})
	}
	if !slices.Equal(m.Evidence, want) || strings.Contains(m.Payload.Detail, "without a check for a repeat") != (sequence == 0) {
		t.Fatalf("notice evidence or marking = %+v, want %v", m, want)
	}
	return m
}

func (f *watchClearanceRouteFixture) answer(t *testing.T, stageID uuid.UUID, amendmentID, outcome, reason string) watchClearanceAnsweredPayload {
	t.Helper()
	trigger := "plan_submitted"
	if amendmentID != "" {
		trigger = "scope_amendment_pending"
		if len(f.au.appended) != 2 {
			t.Fatalf("run rows = %d, want filing and answer only", len(f.au.appended))
		}
	}
	var a watchClearanceAnsweredPayload
	sequence := 0
	for i, row := range f.au.appended {
		if row.Category != CategoryWatchClearanceAnswered {
			if strings.Contains(row.Category, "hold") || strings.Contains(row.Category, "delay") {
				t.Fatalf("unexpected act %s", row.Category)
			}
			continue
		}
		if row.CurrentAttemptOnly {
			t.Fatal("clearance cannot lock a stage after run rows: update run/testdata/stage_order_rows.txt if the lock order changes")
		}
		if sequence != 0 || row.RunID != f.subject.ID || row.StageID == nil || *row.StageID != stageID ||
			row.ActorKind == nil || *row.ActorKind != audit.ActorAgent || row.ActorSubject == nil || *row.ActorSubject != f.seat.Subject() {
			t.Fatalf("duplicate or misattributed answer %+v", row)
		}
		sequence = i + 1
		if err := json.Unmarshal(row.Payload, &a); err != nil {
			t.Fatal(err)
		}
	}
	if sequence == 0 || a.Trigger != trigger || a.RunID != f.subject.ID || a.SeatGeneration != f.seat.Generation ||
		a.AmendmentID != amendmentID || a.Outcome != outcome || a.Reason != reason ||
		a.HoldSequence != 0 || a.OverlapKey != "" || a.ClearanceID != "" {
		t.Fatalf("answer = %+v, want %s %s/%s without an act", a, trigger, outcome, reason)
	}
	if f.sender != nil && !f.sender.fail {
		m := f.notice(t, outcome, int64(sequence))
		if !strings.Contains(m.Payload.Detail, "Reason "+reason+".") ||
			(reason == "untenanted_peer_only" && !strings.Contains(m.Payload.Summary, "Captain attention required")) {
			t.Fatalf("wrong triage %+v", m.Payload)
		}
	}
	return a
}

func (f *watchClearanceRouteFixture) amend(t *testing.T, outcome, reason string) watchClearanceAnsweredPayload {
	t.Helper()
	r := f.post(t, f.implement(t))
	return f.answer(t, r.StageID, r.ID.String(), outcome, reason)
}

func TestWatchClearanceRoutes(t *testing.T) {
	t.Run("pending overlap", func(t *testing.T) {
		f := newWatchClearanceRoute(t, "", true)
		peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan(clearanceRequestedPath))
		a := f.amend(t, "hold_recommended", "automatic_holds_unavailable")
		if !slices.Equal(a.LiveTargets, []uuid.UUID{peer.ID}) ||
			!slices.Equal(a.CodeOverlaps, []watchClearanceOverlapCount{{RunID: peer.ID, PathCount: 2}}) {
			t.Fatalf("null partition overlap %+v", a)
		}
	})
	t.Run("count only", func(t *testing.T) {
		f := newWatchClearanceRoute(t, uuid.NewString(), true)
		peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan(clearanceRequestedPath))
		a := f.amend(t, "hold_withheld", "untenanted_peer_only")
		if a.UntenantedPeers != 1 || len(a.CodeOverlaps)+len(a.LiveTargets) != 0 ||
			strings.Contains(string(f.au.appended[1].Payload)+string(f.au.globalAppended[0].Payload), peer.ID.String()) {
			t.Fatalf("unassigned peer escaped count %+v", a)
		}
	})
	for _, status := range []scopeamendment.Status{scopeamendment.StatusPending, scopeamendment.StatusApproved} {
		t.Run("prior "+string(status), func(t *testing.T) {
			f := newWatchClearanceRoute(t, uuid.NewString(), false)
			peer := f.seedPlannedRun(t, run.StatePending, overlapPlan("prior.go"))
			peer.AccountID = f.subject.AccountID
			f.seedAmendment(t, f.subject.ID, scopeamendment.StatusPending, "prior.go")
			if status == scopeamendment.StatusApproved {
				f.onPage(func() {
					if _, err := f.sa.Decide(t.Context(), scopeamendment.DecideParams{ID: f.sa.order[0], Status: status}); err != nil {
						t.Fatal(err)
					}
				})
			}
			a := f.amend(t, "hold_recommended", "no_grant")
			if !slices.Equal(a.LiveTargets, []uuid.UUID{peer.ID}) {
				t.Fatalf("prior amendment lost %+v", a)
			}
		})
	}
	t.Run("docs only", func(t *testing.T) {
		f := newWatchClearanceRoute(t, "", true)
		peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan("docs/new.md"))
		a := f.amend(t, "clearance", "no_code_overlap")
		if !slices.Equal(a.DocsOnlyOverlaps, []watchClearanceOverlapCount{{RunID: peer.ID, PathCount: 1}}) {
			t.Fatalf("docs overlap %+v", a)
		}
	})
	t.Run("stale", func(t *testing.T) {
		f := newWatchClearanceRoute(t, "", true)
		peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan(clearanceRequestedPath))
		f.seedAuditRow(peer.ID, CategoryPRMerged)
		a := f.amend(t, "clearance_stale", "targets_stale")
		if !slices.Equal(a.StaleTargets, []uuid.UUID{peer.ID}) {
			t.Fatalf("merged target %+v", a)
		}
	})
	for _, kind := range []string{"campaign", "lineage"} {
		t.Run(kind+" excluded", func(t *testing.T) {
			f := newWatchClearanceRoute(t, "", true)
			peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan(clearanceRequestedPath))
			if kind == "campaign" {
				c := uuid.New()
				f.link(peer.ID, c, false)
				f.link(f.subject.ID, c, false)
			} else {
				peer.ParentRunID = &f.subject.ID
			}
			if a := f.amend(t, "clearance", "no_code_overlap"); len(a.CodeOverlaps) != 0 {
				t.Fatalf("excluded peer counted %+v", a)
			}
		})
	}
	for _, n := range []int{10, 11} {
		t.Run(strconv.Itoa(n)+" live targets", func(t *testing.T) {
			f := newWatchClearanceRoute(t, "", true)
			for range n {
				f.seedPlannedRun(t, run.StateRunning, overlapPlan(clearanceRequestedPath))
			}
			reason := "automatic_holds_unavailable"
			if n == 11 {
				reason = "target_overflow"
			}
			a := f.amend(t, "hold_recommended", reason)
			if len(a.LiveTargets) != 10 || a.Overflow != n-10 || len(a.CodeOverlaps) != n {
				t.Fatalf("wrong cap %+v", a)
			}
		})
	}
	t.Run("reciprocal", func(t *testing.T) {
		f := newWatchClearanceRoute(t, "", true)
		peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan(clearanceRequestedPath))
		f.seedUntilMergedHold(t, peer.ID, 1, f.subject.ID)
		f.amend(t, "hold_recommended", "reciprocal_hold_present")
	})
	t.Run("own releasable episode", func(t *testing.T) {
		f := newWatchClearanceRoute(t, "", true)
		f.seedClearanceEpisode(t, f.subject.ID, 1, f.seat, true)
		f.amend(t, "hold_withheld", "already_held")
	})
	t.Run("inherited hold", func(t *testing.T) {
		f := newWatchClearanceRoute(t, "", true)
		parent := f.rr.seedRun()
		f.subject.ParentRunID = &parent.ID
		f.seedHoldRow(t, parent.ID, CategoryRunDispatchHoldSet, 1, map[string]any{"action": "set"})
		f.amend(t, "hold_withheld", "already_held")
	})
	t.Run("satisfied and new", func(t *testing.T) {
		f := newWatchClearanceRoute(t, "", true)
		old := f.seedPlannedRun(t, run.StateSucceeded, nil)
		f.seedUntilMergedHold(t, f.subject.ID, 1, old.ID)
		f.seedAuditRow(old.ID, CategoryPRMerged)
		f.seedPlannedRun(t, run.StateRunning, overlapPlan(clearanceRequestedPath))
		f.amend(t, "hold_recommended", "satisfied_hold_new_overlap")
	})
	clearanceRoutePlans(t)
	clearanceRouteFailures(t)
	clearanceRouteSeats(t)
	for _, phase := range []string{"scope", "scan"} {
		t.Run("late "+phase+" success", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newWatchClearanceRoute(t, "", false)
				spy := &watchClearanceBoundaryAudit{overlapClassAuditFake: f.oa}
				f.s.cfg.AuditRepo = spy
				if phase == "scope" {
					f.onPage(func() { f.s.cfg.ScopeAmendmentRepo = clearanceRouteLateScope{f.sa} })
				} else {
					f.s.cfg.RunRepo = &clearanceRouteRuns{f.rr, func(ctx context.Context) { <-ctx.Done() }}
				}
				f.amend(t, "unknown", "check_timeout")
				if phase == "scope" && f.rr.listRunsCalls != 0 {
					t.Fatal("late scope started a scan")
				}
				if len(spy.holds) != 0 {
					t.Fatalf("late result used for hold reads %v", spy.holds)
				}
			})
		})
	}
}

type clearanceRouteLateScope struct{ scopeamendment.Repository }

func (r clearanceRouteLateScope) ListByRun(ctx context.Context, id uuid.UUID) ([]*scopeamendment.Amendment, error) {
	<-ctx.Done()
	return r.Repository.ListByRun(ctx, id)
}

func clearanceRoutePlans(t *testing.T) {
	for _, name := range []string{"second plan", "earlier only", "malformed plan", "other stage", "sibling artifact", "cancelled request"} {
		t.Run(name, func(t *testing.T) {
			f := newWatchClearanceRoute(t, "", false)
			first, second := "first.go", "second.go"
			peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan(second))
			if name == "earlier only" {
				first, second = second, first
			}
			old := f.rr.seedStage(f.subject.ID, 0, run.StageStateSucceeded)
			seedBudgetPlanArtifact(t, f.art, old.ID, overlapPlan(first))
			stage := f.rr.seedStage(f.subject.ID, 1, run.StageStateAwaitingApproval)
			body, err := json.Marshal(overlapPlan(second))
			if err != nil {
				t.Fatal(err)
			}
			kind := artifact.KindPlan
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch name {
			case "other stage":
				stage.Type = run.StageTypeImplement
			case "sibling artifact":
				kind = artifact.KindPullRequest
			case "malformed plan":
				body = []byte("{")
			case "cancelled request":
				cancel()
			}
			created, err := f.art.Create(t.Context(), artifact.CreateParams{Kind: kind, StageID: stage.ID, Content: body})
			if err != nil {
				t.Fatal(err)
			}
			// Neither the first stage nor a superseding upload can supply
			// the current event's scope.
			seedBudgetPlanArtifact(t, f.art, stage.ID, overlapPlan(first))
			f.s.watchClearancePlan(ctx, time.Now(), f.subject.ID, stage, created, body)
			switch name {
			case "other stage", "sibling artifact":
				if len(f.au.appended)+len(f.au.globalAppended) != 0 {
					t.Fatal("non-plan event emitted clearance")
				}
			case "malformed plan":
				f.answer(t, stage.ID, "", "unknown", "scope_read_failed")
			case "earlier only":
				f.answer(t, stage.ID, "", "clearance", "no_code_overlap")
			default:
				a := f.answer(t, stage.ID, "", "hold_recommended", "no_grant")
				if !slices.Equal(a.LiveTargets, []uuid.UUID{peer.ID}) {
					t.Fatalf("created plan lost %+v", a)
				}
			}
		})
	}
}

type clearanceRoutePage struct {
	*pageClassRecorder
	before func()
}

func (p clearanceRoutePage) NotifyPageClassForRun(ctx context.Context, id uuid.UUID) error {
	p.before()
	return p.pageClassRecorder.NotifyPageClassForRun(ctx, id)
}

func (f *watchClearanceRouteFixture) onPage(before func()) {
	f.s.issueNotifier = clearanceRoutePage{&f.page, before}
}

type clearanceRouteRuns struct {
	*overlapRunRepo
	first func(context.Context)
}

// orchestratorRepo defaults to an empty account for every token lookup.
func (r *clearanceRouteRuns) GetRunAccountID(ctx context.Context, id uuid.UUID) (string, error) {
	row, err := r.GetRun(ctx, id)
	if err != nil {
		return "", err
	}
	return row.AccountID, nil
}

func (r *clearanceRouteRuns) ListRuns(ctx context.Context, filter run.ListRunsFilter) ([]*run.Run, error) {
	if first := r.first; first != nil {
		r.first = nil
		first(ctx)
	}
	return r.overlapRunRepo.ListRuns(ctx, filter)
}

func clearanceRouteFailures(t *testing.T) {
	for _, status := range []scopeamendment.Status{scopeamendment.StatusDenied, scopeamendment.StatusLapsed, scopeamendment.StatusPending} {
		for _, prior := range []scopeamendment.Status{scopeamendment.StatusApproved, scopeamendment.StatusPending, "nil"} {
			t.Run("trigger "+string(status)+" after malformed "+string(prior), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f := newWatchClearanceRoute(t, "", true)
					stage := f.implement(t)
					stage.DispatchedAt = new(time.Now())
					f.onPage(func() {
						time.Sleep(2 * time.Second)
						row := *f.sa.rows[f.sa.order[0]]
						row.Status = status
						var bad *scopeamendment.Amendment
						if prior != "nil" {
							bad = clearanceRequest(row.RunID, "../bad.go")
							bad.Status = prior
						}
						f.s.cfg.ScopeAmendmentRepo = &clearanceSnapshotRepo{Repository: f.sa, runID: row.RunID,
							items: []*scopeamendment.Amendment{bad, &row}}
					})
					r := f.post(t, stage)
					if status == scopeamendment.StatusPending {
						f.answer(t, stage.ID, r.ID.String(), "unknown", "scope_unresolved")
						return
					}
					if len(f.au.appended) != 1 || len(f.au.globalAppended) != 0 {
						t.Errorf("closed request: rows %d, notices %d", len(f.au.appended), len(f.au.globalAppended))
					}
					if r.StageDeadlineSecondsRemaining == nil || *r.StageDeadlineSecondsRemaining != 3600 {
						t.Error("closed request lost filing time")
					}
				})
			})
		}
	}
	for _, status := range []scopeamendment.Status{scopeamendment.StatusDenied, scopeamendment.StatusLapsed} {
		t.Run("trigger "+string(status), func(t *testing.T) {
			f := newWatchClearanceRoute(t, "", true)
			f.implement(t)
			f.onPage(func() {
				// Replace the stored row without changing the original POST result.
				id := f.sa.order[0]
				row := *f.sa.rows[id]
				row.Status = status
				f.sa.rows[id] = &row
			})
			w := f.request(t.Context(), http.MethodPost, "/scope-amendments", validAmendmentBody)
			if w.Code != http.StatusCreated || len(f.au.appended) != 1 || f.au.appended[0].Category != CategoryScopeAmendmentRequested ||
				len(f.au.globalAppended) != 0 || f.rr.listRunsCalls != 0 {
				t.Fatalf("closed request: status %d, rows %d, notices %d, scans %d", w.Code, len(f.au.appended), len(f.au.globalAppended), f.rr.listRunsCalls)
			}
		})
	}
	t.Run("denied request", func(t *testing.T) {
		f := newWatchClearanceRoute(t, "", false)
		f.implement(t)
		f.token = ""
		w := f.request(t.Context(), http.MethodPost, "/scope-amendments", validAmendmentBody)
		if w.Code != 401 || len(f.au.appended)+len(f.au.globalAppended)+len(f.page.pageClass)+len(f.sa.rows) != 0 {
			t.Fatalf("denied request emitted effects or wrong status %d %s", w.Code, w.Body)
		}
	})
	for _, tc := range []struct{ name, reason string }{
		{"no plan", "plan_absent"}, {"bad path", "scope_unresolved"}, {"read failure", "scope_read_failed"},
		{"full page", "scan_truncated"}, {"list failure", "run_list_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchClearanceRoute(t, "", true)
			stage := f.implement(t)
			switch tc.name {
			case "no plan":
				f.s.cfg.ArtifactRepo = newFakeArtifactRepo()
			case "bad path":
				f.seedAmendment(t, f.subject.ID, scopeamendment.StatusApproved, "valid.go")
				f.sa.rows[f.sa.order[0]].Paths[0].Path = "../bad.go"
			case "read failure":
				f.sa.failRun = f.subject.ID
			case "full page":
				for range scopeOverlapListLimit {
					f.seedPlannedRun(t, run.StatePending, overlapPlan("other.go"))
				}
			case "list failure":
				f.rr.failListRuns = true
			}
			spy := &watchClearanceStatusBoundsTItems{Repository: f.cmp, armed: true, ids: map[uuid.UUID]int{}}
			f.s.cfg.CampaignRepo = spy
			r := f.post(t, stage)
			a := f.answer(t, stage.ID, r.ID.String(), "unknown", tc.reason)
			if !slices.Contains(a.Evidence, tc.reason) {
				t.Fatalf("missing failure evidence %+v", a)
			}
			if tc.name == "list failure" && spy.ids[f.subject.ID] != 1 {
				t.Fatalf("unknown scan repeated subject lineage reads %v", spy.ids)
			}
			if tc.name == "no plan" && f.rr.listRunsCalls != 0 {
				t.Fatalf("scanned without a scope %d", f.rr.listRunsCalls)
			}
		})
	}
	t.Run("answer append failed", func(t *testing.T) {
		f := newWatchClearanceRoute(t, "", true)
		f.au.appendErrCategory = CategoryWatchClearanceAnswered
		f.au.appendErrCategoryErr = errors.New("private audit failure")
		f.seedPlannedRun(t, run.StateRunning, overlapPlan(clearanceRequestedPath))
		f.post(t, f.implement(t))
		if len(f.au.appended) != 1 || !strings.Contains(f.log.String(), "record_failed") || strings.Contains(f.log.String(), "private audit") {
			t.Fatalf("failed answer rows %d log %s", len(f.au.appended), f.log)
		}
		f.notice(t, "hold_recommended", 0)
	})
	for _, failure := range []string{"send_failed", "mailbox_unavailable"} {
		t.Run(failure, func(t *testing.T) {
			f := newWatchClearanceRoute(t, "", false)
			if failure == "send_failed" {
				f.sender.fail = true
			} else {
				f.sender = nil
			}
			f.amend(t, "clearance", "no_code_overlap")
			if len(f.au.globalAppended) != 0 || !strings.Contains(f.log.String(), failure) || strings.Contains(f.log.String(), "private send") {
				t.Fatalf("failed delivery rows %d log %s", len(f.au.globalAppended), f.log)
			}
		})
	}
}

type clearanceUnconfirmedSeat struct {
	watchseat.Repository
	expire bool
}

func (s clearanceUnconfirmedSeat) WithLiveSeat(ctx context.Context, _, _ string, _ func(context.Context, pgx.Tx, watchseat.Seat) error) error {
	if s.expire {
		<-ctx.Done()
		return ctx.Err()
	}
	return errors.New("private admission failure")
}

func clearanceRouteSeats(t *testing.T) {
	for _, class := range []string{"seat_unconfirmed", "check_timeout"} {
		t.Run(class, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newWatchClearanceRoute(t, "", true)
				f.s.cfg.WatchSeatRepo = clearanceUnconfirmedSeat{f.seats, class == "check_timeout"}
				r := f.post(t, f.implement(t))
				log := f.log.String()
				if len(f.au.appended) != 1 || len(f.au.globalAppended) != 0 ||
					!strings.Contains(log, class) || !strings.Contains(log, r.RunID.String()) ||
					!strings.Contains(log, r.StageID.String()) || strings.Contains(log, "private admission") {
					t.Fatalf("unconfirmed seat: %d rows, %d notices, log %s", len(f.au.appended), len(f.au.globalAppended), log)
				}
			})
		})
	}
	for _, name := range []string{"unwired seats", "unwired captain", "no seat", "retired", "captain change", "reassigned",
		"lost during scan", "lost at record"} {
		t.Run(name, func(t *testing.T) {
			f := newWatchClearanceRoute(t, "", true)
			retire := func() {
				now := time.Now()
				f.seat.RetiredAt = &now
				f.seats.Put(f.seat)
			}
			switch name {
			case "unwired seats":
				f.s.cfg.WatchSeatRepo = nil
			case "unwired captain":
				f.s.watchCaptainRead = nil
			case "no seat":
				f.s.cfg.WatchSeatRepo = watchseat.NewMemoryRepository()
			case "retired":
				retire()
			case "captain change":
				f.captain.Subject = "github:next"
			case "reassigned":
				f.captain.AssignedSequence++
			case "lost during scan":
				f.s.cfg.RunRepo = &clearanceRouteRuns{f.rr, func(context.Context) { retire() }}
			case "lost at record":
				calls := 0
				f.s.watchCaptainRead = func(context.Context, *uuid.UUID, string) (*captain.Record, error) {
					calls++
					if calls == 2 {
						retire()
					}
					return &f.captain, nil
				}
			}
			f.post(t, f.implement(t))
			if len(f.au.appended) != 1 || len(f.au.globalAppended) != 0 || (f.rr.listRunsCalls != 0) != strings.HasPrefix(name, "lost") {
				t.Fatalf("unauthorized check: run rows %d, global %d, lists %d", len(f.au.appended), len(f.au.globalAppended), f.rr.listRunsCalls)
			}
		})
	}
	for _, confirm := range []bool{true, false} {
		t.Run("probe confirmation "+strconv.FormatBool(confirm), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newWatchClearanceRoute(t, "", false)
				var calls int
				f.s.cfg.WatchSeatRepo = clearanceProbeSeats{Repository: f.seats, get: func(ctx context.Context, account, repo string) (watchseat.Seat, error) {
					calls++
					if calls == 1 {
						<-ctx.Done()
						return watchseat.Seat{}, ctx.Err()
					}
					if !confirm {
						return watchseat.Seat{}, watchseat.ErrNotFound
					}
					return f.seats.GetLive(ctx, account, repo)
				}}
				stage := f.implement(t)
				anchor := time.Now()
				stage.DispatchedAt = &anchor
				r := f.post(t, stage)
				if calls != 2 || f.rr.listRunsCalls != 0 {
					t.Fatalf("probe calls %d, scans %d", calls, f.rr.listRunsCalls)
				}
				want := 3600
				if confirm {
					want = 3580
					f.answer(t, stage.ID, r.ID.String(), "unknown", "check_timeout")
				} else if len(f.au.appended) != 1 || len(f.au.globalAppended) != 0 {
					t.Fatal("unconfirmed timeout produced an answer or notice")
				}
				if r.StageDeadlineSecondsRemaining == nil || *r.StageDeadlineSecondsRemaining != want {
					t.Fatalf("response %+v, want %d seconds", r, want)
				}
			})
		})
	}
}

// Read the ordinary run-bound feed and the watch-status overlap section
// while the pending amendment exists. Neither admits its private projection.
func (f *watchClearanceRouteFixture) restricted(t *testing.T, peer *run.Run) {
	t.Helper()
	w := f.request(t.Context(), http.MethodGet, "/audit", "")
	var feed struct{ Items []auditEntryResponse }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &feed) != nil || len(feed.Items) != 1 ||
		feed.Items[0].Category != CategoryScopeAmendmentRequested {
		t.Fatalf("run-bound audit %d %s", w.Code, w.Body)
	}
	c := watchComposer{s: f.s, ctx: t.Context(), repo: f.subject.Repo, seat: true,
		runs: map[uuid.UUID]*run.Run{}, stages: map[uuid.UUID][]*run.Stage{}}
	sec := c.watchClearanceStatusOverlap([]*run.Run{f.subject, peer}, false, nil)
	if sec.ScannedRuns != 2 || len(sec.Unknown)+len(sec.Pairs) != 0 {
		t.Fatalf("watch status must use approved scope %+v", sec)
	}
}

func TestWatchClearanceAmendmentPageFirst(t *testing.T) {
	// Virtual time lets the handler use its full production read window.
	// The page itself takes two ticks to distinguish an unseated response
	// from a refresh, and handler entry from a fresh budget at the hook.
	for _, name := range []string{"scan timeout", "exhausted", "missing anchor", "legacy retry", "unseated", "lost after scan"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newWatchClearanceRoute(t, "", true)
				stage := f.implement(t)
				peer := f.seedPlannedRun(t, run.StateRunning, overlapPlan(clearanceRequestedPath))
				start := time.Now().UTC()
				old, dispatch := start.Add(-2*time.Hour), start.Add(-30*time.Second)
				stage.StartedAt, stage.DispatchedAt, stage.SelfRetryCount = &old, &dispatch, 1
				wantFiling := 3570
				switch name {
				case "exhausted":
					dispatch = start.Add(-3590 * time.Second)
					wantFiling = 10
				case "missing anchor":
					stage.StartedAt, stage.DispatchedAt, stage.SelfRetryCount = nil, nil, 0
					wantFiling = 0
				case "legacy retry":
					stage.StartedAt, stage.DispatchedAt = &dispatch, nil
					wantFiling = 0
				case "unseated":
					f.s.cfg.WatchSeatRepo = watchseat.NewMemoryRepository()
				}
				f.onPage(func() {
					if len(f.au.appended) != 1 || f.au.appended[0].Category != CategoryScopeAmendmentRequested {
						t.Fatal("page preceded the filing audit")
					}
					time.Sleep(2 * time.Second)
				})
				scanned := false
				f.s.cfg.RunRepo = &clearanceRouteRuns{f.rr, func(ctx context.Context) {
					scanned = true
					if !f.page.pagedRun(f.subject.ID) || len(f.au.appended) != 1 || len(f.au.globalAppended) != 0 {
						t.Fatalf("at scan: pages %v, run rows %d, global %d", f.page.pageClass, len(f.au.appended), len(f.au.globalAppended))
					}
					f.restricted(t, peer)
					end, ok := ctx.Deadline()
					if !ok || end.Sub(start) != 20600*time.Millisecond {
						t.Fatalf("read deadline from entry %v", end.Sub(start))
					}
					<-ctx.Done()
					f.rr.listRunsErr = ctx.Err()
					if name == "lost after scan" {
						f.captain.AssignedSequence++
					}
				}}
				r := f.post(t, stage)
				elapsed := time.Since(start)
				if scanned != (name != "unseated") || (scanned && elapsed != 20600*time.Millisecond) {
					t.Fatalf("scan %t, elapsed %v", scanned, elapsed)
				}
				if !scanned || name == "lost after scan" {
					if len(f.au.appended) != 1 || len(f.au.globalAppended) != 0 {
						t.Fatal("unauthorized effects")
					}
				} else {
					f.answer(t, stage.ID, r.ID.String(), "unknown", "check_timeout")
				}
				f.restricted(t, peer)
				var filed scopeAmendmentResponse
				if err := json.Unmarshal(f.au.appended[0].Payload, &filed); err != nil {
					t.Fatal(err)
				}
				check := func(which string, got scopeAmendmentResponse, seconds int) {
					t.Helper()
					if seconds <= 0 {
						if got.StageDeadlineSecondsRemaining != nil || got.AmendmentPollWindowSeconds != nil {
							t.Fatalf("%s deadline should be omitted", which)
						}
						return
					}
					if got.StageDeadlineSecondsRemaining == nil || got.AmendmentPollWindowSeconds == nil ||
						*got.AmendmentPollWindowSeconds != 900 {
						t.Fatalf("%s missing deadline or changed poll window", which)
					}
					if *got.StageDeadlineSecondsRemaining != seconds {
						t.Fatalf("%s seconds %d, want %d", which, *got.StageDeadlineSecondsRemaining, seconds)
					}
				}
				check("filing", filed, wantFiling)
				wantResponse := wantFiling
				if scanned && wantFiling > 0 {
					wantResponse = 3600 - int(start.Add(elapsed).Sub(dispatch)/time.Second)
				}
				check("response", r, wantResponse)
			})
		})
	}
}
