package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaigndriver"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
)

type workQueryCounter struct{ n atomic.Int64 }

func (c *workQueryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}
func (c *workQueryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type workPG struct {
	t     *testing.T
	pool  *pgxpool.Pool
	runs  run.Repository
	audit audit.Repository
	s     *Server
	count *workQueryCounter
}

func newWorkPG(t *testing.T) *workPG {
	c := &workQueryCounter{}
	pool := newFilingTestPool(t, pgtest.NewURL(t), c)
	w := &workPG{t: t, pool: pool, runs: run.NewPostgresRepository(pool), audit: audit.NewPostgresRepository(pool), count: c}
	w.s = New(Config{Addr: "127.0.0.1:0", RunRepo: w.runs, AuditRepo: w.audit,
		CampaignRepo: campaign.NewPostgresRepository(pool), ScopeAmendmentRepo: scopeamendment.NewPostgresRepository(pool)})
	return w
}

func (w *workPG) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.pool.Exec(context.Background(), sql, args...); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
}

func (w *workPG) add(ref string, parent *uuid.UUID, stages ...run.Stage) (uuid.UUID, []uuid.UUID) {
	w.t.Helper()
	p := run.CreateRunParams{Repo: "acme/app", WorkflowID: "feature_change", WorkflowSHA: "sha", TriggerSource: run.TriggerCLI,
		TriggerRef: &ref, ParentRunID: parent, DecomposedFrom: parent, IssueContext: &run.IssueContext{Title: "Title of " + ref}}
	r, err := w.runs.CreateRun(context.Background(), p)
	if err != nil {
		w.t.Fatal(err)
	}
	w.exec(`UPDATE runs SET state='running' WHERE id=$1`, r.ID)
	var ids []uuid.UUID
	for i, st := range stages {
		c, err := w.runs.CreateStage(context.Background(), run.CreateStageParams{RunID: r.ID, Sequence: i + 1, Type: st.Type,
			ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code"})
		if err != nil {
			w.t.Fatal(err)
		}
		w.exec(`UPDATE stages SET state=$1 WHERE id=$2`, string(st.State), c.ID)
		ids = append(ids, c.ID)
	}
	return r.ID, ids
}

// entry is stamped a minute ahead: the container's clock stamps the stages, and
// a marker must not look older than the stage it follows.
func (w *workPG) entry(runID uuid.UUID, category string, payload any) {
	w.t.Helper()
	raw, _ := json.Marshal(payload)
	kind := audit.ActorSystem
	if _, err := w.audit.AppendChained(context.Background(), audit.ChainAppendParams{RunID: runID, Timestamp: time.Now().UTC().Add(time.Minute),
		Category: category, ActorKind: &kind, Payload: raw}); err != nil {
		w.t.Fatal(err)
	}
}

func (w *workPG) get() (workListResponse, int64) {
	w.t.Helper()
	before := w.count.n.Load()
	got := decodeWork(w.t, getWork(w.t, w.s, attnReader(""), ""))
	return got, w.count.n.Load() - before
}

// TestWork_Postgres_EndToEnd reads every source from Postgres, then grows the
// data and requires the same number of queries.
func TestWork_Postgres_EndToEnd(t *testing.T) {
	w := newWorkPG(t)
	seed := func(tag string) (want map[string]string) {
		want = map[string]string{}
		ref := func(s string) string { return fmt.Sprintf("issue:%s-%s", tag, s) }

		// Parked on a scope amendment while running, and linked to a campaign.
		am, st := w.add(ref("amend"), nil, run.Stage{Type: tImpl, State: stRunning})
		w.exec(`INSERT INTO scope_amendments (id, run_id, stage_id, paths, reason, status, requested_at) VALUES ($1,$2,$3,'[]','r','pending',now())`, uuid.New(), am, st[0])
		camp := uuid.New()
		w.exec(`INSERT INTO campaigns (id, repo, epic_ref, state) VALUES ($1,'acme/app','issue:1','running')`, camp)
		w.exec(`INSERT INTO campaign_items (id, campaign_id, issue_ref, run_id, state) VALUES ($1,$2,'issue:2',$3,'running')`, uuid.New(), camp, am)
		want[am.String()] = workStateNeedsPerson + "/" + camp.String()

		// A campaign decision marker: current, cleared, and left behind on a
		// run whose stage runs again.
		required := map[string]any{"gate": campaigndriver.GateRunLevel, "decision_state": "s", "action": "a"}
		mk, _ := w.add(ref("marker"), nil, run.Stage{Type: tImpl, State: stPending})
		w.entry(mk, campaigndriver.CategoryCampaignGateDecisionRequired, required)
		want[mk.String()] = workStateNeedsPerson + "/"
		cl, _ := w.add(ref("cleared"), nil, run.Stage{Type: tImpl, State: stPending})
		w.entry(cl, campaigndriver.CategoryCampaignGateDecisionRequired, required)
		w.entry(cl, campaigndriver.CategoryCampaignGateDecisionCleared, map[string]any{"gate": campaigndriver.GateRunLevel})
		want[cl.String()] = workStateNotStarted + "/"
		stale, _ := w.add(ref("stale"), nil, run.Stage{Type: tImpl, State: stRunning})
		w.entry(stale, campaigndriver.CategoryCampaignGateDecisionRequired, required)
		want[stale.String()] = workStateMoving + "/"

		// A review gate whose next move this read cannot tell.
		gate, _ := w.add(ref("gate"), nil, run.Stage{Type: tImpl, State: stDone}, run.Stage{Type: tReview, State: stApproval})
		want[gate.String()] = workStateWaiting + "/"

		// A decomposed parent with one child parked on a person.
		parent, _ := w.add(ref("parent"), nil, run.Stage{Type: tImpl, State: run.StageStateAwaitingChildren})
		w.add(ref("parent"), &parent, run.Stage{Type: tImpl, State: run.StageStateAwaitingScopeDecision})
		want[parent.String()] = workStateNeedsPerson + "/"

		merged, _ := w.add(ref("merged"), nil, run.Stage{Type: tImpl, State: stDone})
		w.exec(`UPDATE runs SET state='succeeded' WHERE id=$1`, merged)
		w.entry(merged, CategoryPRMerged, map[string]any{"pr_url": "https://github.com/acme/app/pull/" + tag})
		return want
	}
	check := func(got workListResponse, want map[string]string, shipped int) {
		t.Helper()
		if len(got.Items) != len(want) || len(got.Shipped) != shipped || len(got.Degraded) != 0 || got.Truncated {
			t.Fatalf("items = %d (want %d) shipped = %d (want %d) degraded = %+v truncated = %v",
				len(got.Items), len(want), len(got.Shipped), shipped, got.Degraded, got.Truncated)
		}
		for _, it := range got.Items {
			if s := it.State + "/" + it.CampaignID; s != want[it.RunID] {
				t.Errorf("%s (%s): got %s, want %s", it.Title, it.IssueRef, s, want[it.RunID])
			}
			if !strings.HasPrefix(it.Title, "Title of issue:") || !strings.HasPrefix(it.IssueRef, "issue:") {
				t.Errorf("title = %q issue_ref = %q", it.Title, it.IssueRef)
			}
		}
	}

	want := seed("0")
	got, small := w.get()
	check(got, want, 1)
	for i := 1; i <= 8; i++ {
		for k, v := range seed(fmt.Sprint(i)) {
			want[k] = v
		}
	}
	got, large := w.get()
	check(got, want, 9)
	if small != large || small != 7 {
		t.Errorf("queries = %d for %d runs and %d for %d, want 7 both times", small, 6, large, len(want))
	}
}
