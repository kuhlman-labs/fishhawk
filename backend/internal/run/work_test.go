package run_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

const workClosedCategory = "pr_closed_without_merge"

type workFixture struct {
	t     *testing.T
	pool  *pgxpool.Pool
	repo  run.Repository
	audit audit.Repository
	now   time.Time
}

func newWorkFixture(t *testing.T) *workFixture {
	pool := pgtest.NewPool(t)
	return &workFixture{t: t, pool: pool, repo: run.NewPostgresRepository(pool), audit: audit.NewPostgresRepository(pool),
		now: time.Now().UTC().Truncate(time.Second)}
}

// add seeds one run `age` old in state; mut adjusts the create params.
func (f *workFixture) add(ref string, state run.State, age time.Duration, mut func(*run.CreateRunParams)) uuid.UUID {
	f.t.Helper()
	p := run.CreateRunParams{Repo: "acme/app", WorkflowID: "feature_change", WorkflowSHA: "sha", TriggerSource: run.TriggerCLI}
	if ref != "" {
		p.TriggerRef = &ref
	}
	if mut != nil {
		mut(&p)
	}
	r, err := f.repo.CreateRun(context.Background(), p)
	if err != nil {
		f.t.Fatalf("create run: %v", err)
	}
	f.exec(`UPDATE runs SET state=$1, created_at=$2 WHERE id=$3`, string(state), f.now.Add(-age), r.ID)
	return r.ID
}

func (f *workFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

func (f *workFixture) stage(runID uuid.UUID, seq int, typ run.StageType, state run.StageState, endedAgo time.Duration) uuid.UUID {
	f.t.Helper()
	st, err := f.repo.CreateStage(context.Background(), run.CreateStageParams{
		RunID: runID, Sequence: seq, Type: typ, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code"})
	if err != nil {
		f.t.Fatalf("create stage: %v", err)
	}
	f.exec(`UPDATE stages SET state=$1 WHERE id=$2`, string(state), st.ID)
	if endedAgo > 0 {
		f.exec(`UPDATE stages SET ended_at=$1 WHERE id=$2`, f.now.Add(-endedAgo), st.ID)
	}
	return st.ID
}

func (f *workFixture) entry(runID uuid.UUID, category string, ago time.Duration, payload map[string]any) {
	f.t.Helper()
	raw, _ := json.Marshal(payload)
	kind := audit.ActorSystem
	if _, err := f.audit.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID: runID, Timestamp: f.now.Add(-ago), Category: category, ActorKind: &kind, Payload: raw}); err != nil {
		f.t.Fatalf("append %s: %v", category, err)
	}
}

func (f *workFixture) list(account string, limit int) []uuid.UUID {
	f.t.Helper()
	rows, err := f.repo.(run.WorkReader).ListWorkRuns(context.Background(), run.WorkRunsFilter{
		AccountID: account, SettledAfter: f.now.Add(-7 * 24 * time.Hour), ClosedCategory: workClosedCategory, Limit: limit})
	if err != nil {
		f.t.Fatalf("list work runs: %v", err)
	}
	ids := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	return ids
}

func (f *workFixture) want(got []uuid.UUID, want ...uuid.UUID) {
	f.t.Helper()
	if len(got) != len(want) {
		f.t.Fatalf("runs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			f.t.Fatalf("runs = %v, want %v", got, want)
		}
	}
}

const day = 24 * time.Hour

func TestListWorkRuns_StatesAndLookback(t *testing.T) {
	t.Parallel()
	f := newWorkFixture(t)
	oldLive := f.add("", run.StateRunning, 90*day, nil) // an open run never ages out
	failedOld := f.add("", run.StateFailed, 80*day, nil)
	f.stage(failedOld, 1, run.StageTypePlan, run.StageStateFailed, 8*day)
	// A later write bumped updated_at (seeding just did): the stage end decides.
	failedNew := f.add("", run.StateFailed, 70*day, nil)
	f.stage(failedNew, 1, run.StageTypePlan, run.StageStateFailed, 6*day)
	f.add("", run.StateCancelled, 5*day, nil)
	f.add("", run.StateSucceeded, 4*day, nil) // no pull request: finished
	unmerged := f.add("", run.StateSucceeded, 3*day, nil)
	f.exec(`UPDATE runs SET pull_request_url='https://github.com/acme/app/pull/1' WHERE id=$1`, unmerged)
	closed := f.add("", run.StateSucceeded, 3*day, nil)
	f.exec(`UPDATE runs SET pull_request_url='https://github.com/acme/app/pull/2' WHERE id=$1`, closed)
	f.entry(closed, workClosedCategory, day, nil)
	pending := f.add("", run.StatePending, day, nil)

	f.want(f.list("", 50), oldLive, failedNew, unmerged, pending)
	// The oldest unfinished work survives the cut.
	f.want(f.list("", 2), oldLive, failedNew)
}

func TestListWorkRuns_MergedIsFinishedUnlessDeployOpen(t *testing.T) {
	t.Parallel()
	f := newWorkFixture(t)
	stranded := f.add("", run.StateRunning, 3*day, nil)
	f.stage(stranded, 1, run.StageTypeReview, run.StageStatePending, 0)
	f.entry(stranded, "pr_merged", day, nil)
	deploying := f.add("", run.StateRunning, 2*day, nil)
	f.stage(deploying, 1, run.StageTypeDeploy, run.StageStateAwaitingDeployApproval, 0)
	f.entry(deploying, "pr_merged", day, nil)

	f.want(f.list("", 50), deploying)
	rows, err := f.repo.(run.WorkReader).ListWorkRuns(context.Background(), run.WorkRunsFilter{SettledAfter: f.now, Limit: 5})
	if err != nil || len(rows) != 1 || !rows[0].Merged {
		t.Fatalf("rows = %+v err = %v, want the deploying run marked merged", rows, err)
	}
}

func TestListWorkRuns_NewestAttemptOnly(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		older, newer run.State
		link         string // parent | ref | slice | other_repo
		newerEnded   time.Duration
		want         string // both | newer | older | none
	}{
		{"failed replaced by a retry made from it", run.StateFailed, run.StateRunning, "parent", 0, "newer"},
		{"failed replaced by a later run on the issue", run.StateFailed, run.StateRunning, "ref", 0, "newer"},
		{"two live runs on the issue are two rows", run.StateRunning, run.StateRunning, "ref", 0, "both"},
		{"live beside a live run made from it", run.StateRunning, run.StateRunning, "parent", 0, "both"},
		{"live survives a later run that succeeded", run.StateRunning, run.StateSucceeded, "ref", 0, "older"},
		{"live survives a run made from it that succeeded", run.StateRunning, run.StateSucceeded, "parent", 0, "older"},
		{"failed stays hidden when its retry was cancelled", run.StateFailed, run.StateCancelled, "ref", 0, "none"},
		{"live survives a cancelled later attempt", run.StateRunning, run.StateCancelled, "ref", 0, "older"},
		{"live survives a cancelled run made from it", run.StateRunning, run.StateCancelled, "parent", 0, "older"},
		{"live beside a recently failed later attempt", run.StateRunning, run.StateFailed, "ref", day, "both"},
		{"live survives a later attempt that aged out", run.StateRunning, run.StateFailed, "ref", 9 * day, "older"},
		{"a slice never replaces its parent", run.StateRunning, run.StateRunning, "slice", 0, "older"},
		{"another repository is other work", run.StateRunning, run.StateRunning, "other_repo", 0, "both"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newWorkFixture(t)
			older := f.add("issue:42", tc.older, 20*day, nil)
			f.stage(older, 1, run.StageTypePlan, run.StageStateFailed, 2*day)
			ref := "issue:42"
			if tc.link == "parent" {
				ref = ""
			}
			newer := f.add(ref, tc.newer, 10*day, func(p *run.CreateRunParams) {
				switch tc.link {
				case "parent":
					p.ParentRunID = &older
				case "slice":
					p.ParentRunID, p.DecomposedFrom = &older, &older
				case "other_repo":
					p.Repo = "acme/other"
				}
			})
			if tc.newerEnded > 0 {
				f.stage(newer, 1, run.StageTypePlan, run.StageStateFailed, tc.newerEnded)
			}
			switch tc.want {
			case "both":
				f.want(f.list("", 50), older, newer)
			case "newer":
				f.want(f.list("", 50), newer)
			case "older":
				f.want(f.list("", 50), older)
			default:
				f.want(f.list("", 50))
			}
		})
	}
}

// A finished run whose pull request is still open is replaced by a later
// attempt that is work itself, not by a cancelled one.
func TestListWorkRuns_UnmergedRunAndLaterAttempt(t *testing.T) {
	t.Parallel()
	for state, hidden := range map[run.State]bool{run.StateRunning: true, run.StateCancelled: false} {
		f := newWorkFixture(t)
		older := f.add("issue:42", run.StateSucceeded, 3*day, nil)
		f.exec(`UPDATE runs SET pull_request_url='https://github.com/acme/app/pull/1' WHERE id=$1`, older)
		newer := f.add("issue:42", state, 2*day, nil)
		want := older
		if hidden {
			want = newer
		}
		f.want(f.list("", 50), want)
	}
}

func TestListWorkRuns_AccountPartition(t *testing.T) {
	t.Parallel()
	f := newWorkFixture(t)
	a, b := seedAccount(t, f.pool), seedAccount(t, f.pool)
	own := f.add("issue:7", run.StateFailed, 3*day, nil)
	f.exec(`UPDATE runs SET account_id=$1 WHERE id=$2`, a, own)
	// Another account's later run on the same ref is neither listed nor
	// allowed to hide this account's work.
	foreign := f.add("issue:7", run.StateRunning, 2*day, nil)
	f.exec(`UPDATE runs SET account_id=$1 WHERE id=$2`, b, foreign)
	untenanted := f.add("", run.StateRunning, day, nil)

	f.want(f.list(a.String(), 50), own, untenanted)
	wr := f.repo.(run.WorkReader)
	if _, err := wr.ListWorkRuns(context.Background(), run.WorkRunsFilter{AccountID: "nope", Limit: 5}); err == nil {
		t.Error("a malformed account id read every account")
	}
	if _, _, err := wr.ListShippedWork(context.Background(), run.ShippedWorkFilter{AccountID: "nope", Limit: 5}); err == nil {
		t.Error("a malformed account id read every account's merges")
	}
	for _, id := range []uuid.UUID{own, foreign, untenanted} {
		f.entry(id, "pr_merged", time.Hour, nil)
	}
	shipped, _, err := wr.ListShippedWork(context.Background(), run.ShippedWorkFilter{AccountID: a.String(), Since: f.now.Add(-day), Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range shipped {
		if s.ID == foreign {
			t.Errorf("another account's merge is listed: %+v", shipped)
		}
	}
	if len(shipped) != 2 {
		t.Errorf("shipped = %+v, want the own and untenanted merges", shipped)
	}
}

func TestListShippedWork_EarliestMergeTimeAndLimit(t *testing.T) {
	t.Parallel()
	f := newWorkFixture(t)
	wr := f.repo.(run.WorkReader)
	reobserved := f.add("", run.StateSucceeded, 9*day, nil)
	f.entry(reobserved, "pr_merged", 3*day, nil)
	f.entry(reobserved, "post_merge_observed", time.Hour, nil)
	lateRecorded := f.add("", run.StateSucceeded, 8*day, nil)
	f.entry(lateRecorded, "merge_observation_recorded", time.Hour, map[string]any{"merged_at": f.now.Add(-4 * day).Format(time.RFC3339)})
	first := f.add("", run.StateSucceeded, 7*day, nil)
	f.entry(first, "pr_merged", 5*time.Hour, map[string]any{"pr_url": "https://github.com/acme/app/pull/3"})
	f.entry(first, "post_merge_observed", 4*time.Hour, nil)
	second := f.add("", run.StateSucceeded, 6*day, nil)
	f.entry(second, "merge_observation_recorded", 2*time.Hour, map[string]any{"merged_at": f.now.Add(-3 * time.Hour).Format(time.RFC3339)})

	got, truncated, err := wr.ListShippedWork(context.Background(), run.ShippedWorkFilter{Since: f.now.Add(-day), Limit: 10})
	if err != nil || truncated || len(got) != 2 {
		t.Fatalf("shipped = %+v truncated = %v err = %v, want second and first only", got, truncated, err)
	}
	if got[0].ID != second || !got[0].MergedAt.Equal(f.now.Add(-3*time.Hour)) {
		t.Errorf("first row = %+v, want the forge's own merge time", got[0])
	}
	if got[1].ID != first || !got[1].MergedAt.Equal(f.now.Add(-5*time.Hour)) || got[1].PullRequestURL != "https://github.com/acme/app/pull/3" {
		t.Errorf("second row = %+v, want the earliest evidence and its pull request", got[1])
	}
	if _, truncated, err = wr.ListShippedWork(context.Background(), run.ShippedWorkFilter{Since: f.now.Add(-day), Limit: 3}); err != nil || !truncated {
		t.Errorf("truncated = %v err = %v, want a visible bite", truncated, err)
	}
}

func TestListWorkChildrenAndStages(t *testing.T) {
	t.Parallel()
	f := newWorkFixture(t)
	wr := f.repo.(run.WorkReader)
	parent := f.add("issue:1", run.StateRunning, 2*day, nil)
	idx := 3
	child := f.add("issue:1", run.StateFailed, day, func(p *run.CreateRunParams) {
		p.ParentRunID, p.DecomposedFrom, p.SliceIndex = &parent, &parent, &idx
	})
	st := f.stage(child, 2, run.StageTypeReview, run.StageStatePending, 0)
	first := f.stage(child, 1, run.StageTypeImplement, run.StageStateRunning, 0)
	if ok, err := f.repo.(run.StageProgressStore).RecordStageProgress(context.Background(), first, run.StageProgress{LastEvent: "x"}); err != nil || !ok {
		t.Fatalf("record progress: %v %v", ok, err)
	}
	kids, err := wr.ListWorkChildren(context.Background(), "", []uuid.UUID{parent})
	if err != nil || len(kids) != 1 || kids[0].ID != child || *kids[0].SliceIndex != 3 || *kids[0].DecomposedFrom != parent {
		t.Fatalf("children = %+v err = %v", kids, err)
	}
	stages, err := wr.ListWorkStages(context.Background(), []uuid.UUID{parent, child})
	if err != nil {
		t.Fatal(err)
	}
	got := stages[child]
	if len(got) != 2 || got[0].ID != first || got[1].ID != st || got[0].LastReportAt == nil || got[1].LastReportAt != nil {
		t.Fatalf("stages = %+v, want sequence order with the heartbeat on the first", got)
	}
	// The heartbeat and the row's updated_at come from one statement's now():
	// the work list relies on that to tell a heartbeat from a transition.
	if !got[0].LastReportAt.Equal(got[0].UpdatedAt) {
		t.Errorf("heartbeat %s != updated_at %s", got[0].LastReportAt, got[0].UpdatedAt)
	}
}

func TestWorkReader_BoundsAndFailures(t *testing.T) {
	t.Parallel()
	f := newWorkFixture(t)
	ctx := context.Background()
	wr := f.repo.(run.WorkReader)
	if _, err := wr.ListWorkRuns(ctx, run.WorkRunsFilter{}); err == nil {
		t.Error("an unbounded run scan was allowed")
	}
	if _, _, err := wr.ListShippedWork(ctx, run.ShippedWorkFilter{}); err == nil {
		t.Error("an unbounded shipped scan was allowed")
	}
	if _, err := wr.ListWorkChildren(ctx, "nope", nil); err == nil {
		t.Error("a malformed account id read every account's children")
	}
	f.pool.Close()
	if kids, err := wr.ListWorkChildren(ctx, "", nil); err != nil || kids != nil {
		t.Errorf("no parents: %v, %v, want nothing read", kids, err)
	}
	if st, err := wr.ListWorkStages(ctx, nil); err != nil || len(st) != 0 {
		t.Errorf("no runs: %v, %v, want nothing read", st, err)
	}
	ids := []uuid.UUID{uuid.New()}
	if _, err := wr.ListWorkRuns(ctx, run.WorkRunsFilter{Limit: 1}); err == nil {
		t.Error("ListWorkRuns hid a failed read")
	}
	if _, _, err := wr.ListShippedWork(ctx, run.ShippedWorkFilter{Limit: 1}); err == nil {
		t.Error("ListShippedWork hid a failed read")
	}
	if _, err := wr.ListWorkChildren(ctx, "", ids); err == nil {
		t.Error("ListWorkChildren hid a failed read")
	}
	if _, err := wr.ListWorkStages(ctx, ids); err == nil {
		t.Error("ListWorkStages hid a failed read")
	}
}
