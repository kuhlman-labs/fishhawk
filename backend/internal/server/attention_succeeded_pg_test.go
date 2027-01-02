package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// The completed server-check waiver contract (#6876) is also exercised by
// frontend/src/routes/completed-decision.test.tsx, from the shared mux golden.
func TestAttention_SucceededServerCheckSessionMerge(t *testing.T) {
	ctx := t.Context()
	w, _ := newMQEWorld(t)
	const head = "6876a6876a6876a6876a6876a6876a6876a6876a"
	r := w.verified("fixture", head)
	w.mergeable(r, "clean")
	// verified uses mcvUndelegatedSpecYAML, which ends at implement.
	// Remove the queue fixture's synthetic review so Advance sees that end.
	w.exec("DELETE FROM stages WHERE id=$1", r.review.ID)
	cfg := w.srv.cfg
	// The fresh server checks that the queue and audit store share a pool.
	cfg.AuditRepo = w.mcqFixture.audit
	cfg.GateMerger = mqeAutoMerger{gh: cfg.GitHub}
	raised, err := cfg.ConcernRepo.InsertRaised(ctx, concern.InsertRaisedParams{
		RunID: r.id, StageID: r.impl.ID, StageKind: concern.StageKindImplement,
		OriginReviewSequence: 1, Provenance: concern.ProvenanceServerCheck,
		Concerns: []concern.RaisedConcern{{Severity: "high", Category: "security", Note: "server check: secret-shaped string in the diff", CheckKey: serverCheckKey}},
	})
	if err != nil {
		t.Fatal(err)
	}
	id := raised[0].ID
	orch := orchestrator.Orchestrator{Runs: w.repo, Audit: w.audit}
	if _, err := orch.Advance(ctx, r.id); err != nil {
		t.Fatal(err)
	}
	ru, err := w.repo.GetRun(ctx, r.id)
	if err != nil || ru.State != run.StateSucceeded || ru.PullRequestURL == nil || *ru.PullRequestURL != r.prURL {
		t.Fatalf("after Advance: %+v %v", ru, err)
	}
	stages, err := w.repo.ListStagesForRun(ctx, r.id)
	if err != nil || len(stages) != 2 || stages[1].ID != r.impl.ID || stages[1].Type != run.StageTypeImplement || stages[1].State != run.StageStateSucceeded {
		t.Fatalf("final stages: %+v %v", stages, err)
	}
	readConcern := func() *concern.Concern {
		t.Helper()
		rows, err := cfg.ConcernRepo.GetByIDs(ctx, []uuid.UUID{id})
		if err != nil || len(rows) != 1 {
			t.Fatalf("read concern: %v %v", rows, err)
		}
		return rows[0]
	}
	merged := func() bool {
		w.gh.mu.Lock()
		defer w.gh.mu.Unlock()
		return w.gh.prs[r.pr].merged
	}
	if c := readConcern(); !c.State.IsOpen() || !c.IsServerCheck() || merged() {
		t.Fatalf("want open check and unmerged PR: %+v merged=%t", c, merged())
	}

	cfg.AuthRepo = auth.NewPostgresRepository(w.pool)
	cfg.APITokenRepo = apitoken.NewPostgresRepository(w.pool)
	s := New(cfg)
	t.Cleanup(s.bgMergeQueuePump.Wait)
	handler := s.Handler()
	accountID := uuid.New()
	w.exec("INSERT INTO accounts (id, provider, account_key) VALUES ($1,'github','acme')", accountID)
	_, sess, err := cfg.AuthRepo.SignIn(ctx, "github", auth.GitHubProfile{ID: 4242, Login: "alice"}, accountID)
	if err != nil {
		t.Fatal(err)
	}
	csrf, err := generateCSRFToken()
	if err != nil {
		t.Fatal(err)
	}
	operator, err := cfg.APITokenRepo.Issue(ctx, "github:operator", []string{"write:approvals"})
	if err != nil {
		t.Fatal(err)
	}
	merge := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+r.id.String()+"/merge", strings.NewReader(`{"verdict":"ship it"}`))
		req.Header.Set("Authorization", "Bearer "+operator.PlainText)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	session := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: sess.PlainText})
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
			req.AddCookie(&http.Cookie{Name: CSRFCookieName, Value: csrf})
			req.Header.Set(CSRFHeaderName, csrf)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	attention := func() []attentionItem {
		t.Helper()
		return decodeAttention(t, session(http.MethodGet, "/v0/attention?limit=500", "")).Items
	}
	bcRequireBlocking(t, merge(), id.String())
	if len(w.rows(r, "merge_verdict_recorded")) != 0 || len(w.gh.putCalls()) != 0 {
		t.Fatal("held merge recorded a verdict or dispatched a PUT")
	}

	items := attention()
	if len(items) != 1 || items[0].ID != id.String() {
		t.Fatalf("Needs you lost the only completed decision: %+v", items)
	}
	var item attentionItem
	for _, candidate := range attention() {
		if candidate.ID == items[0].ID {
			item = candidate
		}
	}
	if item.ConcernID != id.String() || item.StageID != r.impl.ID.String() || item.DetailPath != "/runs/"+r.id.String()+"/stages/"+item.StageID || item.Context.Provenance != "server_check" {
		t.Fatalf("decision reload: %+v", item)
	}
	rec := session(http.MethodPost, "/v0/concerns/"+item.ConcernID+"/waive", `{"reason":"Checked the fixture.","judgement":"no_defect"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("waive: %d %s", rec.Code, rec.Body)
	}
	if c := readConcern(); c.State != concern.StateWaived || c.Judgement != concern.JudgementNoDefect || c.StateReason != "Checked the fixture." {
		t.Fatalf("committed waiver: %+v", c)
	}
	entries := w.rows(r, "concern_waived")
	if len(entries) != 1 {
		t.Fatalf("waiver count=%d", len(entries))
	}
	var payload map[string]any
	if err := json.Unmarshal(entries[0].Payload, &payload); err != nil || payload["concern_id"] != item.ConcernID || payload["reason"] != "Checked the fixture." || payload["judgement"] != "no_defect" || payload["provenance"] != "server_check" {
		t.Fatalf("waiver audit: %v %v", payload, err)
	}
	if left := attention(); len(left) != 0 {
		t.Fatalf("after waiver: %+v", left)
	}
	if rec := merge(); rec.Code != http.StatusOK {
		t.Fatalf("merge after waiver: %d %s", rec.Code, rec.Body)
	}
	puts := w.gh.putCalls()
	if len(w.rows(r, "merge_verdict_recorded")) != 1 || len(puts) != 1 || puts[0].PR != r.pr || puts[0].SHA != head || !merged() {
		t.Fatalf("want one verdict and one pinned merge, puts=%+v merged=%t", puts, merged())
	}
}
