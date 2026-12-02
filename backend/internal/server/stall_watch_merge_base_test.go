package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// baseOwnOverdueFixture is the slice-2 world: a real pool shared by the run,
// audit and merge-queue stores, and a Server whose approval wait is 10m.
type baseOwnOverdueFixture struct {
	t     *testing.T
	pool  *pgxpool.Pool
	repo  run.Repository
	audit audit.Repository
	store *mergequeue.PostgresStore
	srv   *Server
}

const baseOwnOverdueWait = 10 * time.Minute

func newBaseOwnOverdueFixture(t *testing.T) *baseOwnOverdueFixture {
	t.Helper()
	pool := pgtest.NewPool(t)
	f := &baseOwnOverdueFixture{t: t, pool: pool, repo: run.NewPostgresRepository(pool),
		audit: audit.NewPostgresRepository(pool), store: mergequeue.NewPostgresStore(pool)}
	f.srv = New(Config{Addr: "127.0.0.1:0", RunRepo: f.repo, AuditRepo: f.audit, MergeQueue: f.store,
		MergeQueueApprovalWait: baseOwnOverdueWait})
	return f
}

// baseOwnOverdueParams are the ticker's params with a threshold (1h) that
// differs from the approval wait (10m).
func baseOwnOverdueParams() StallScanParams {
	return StallScanParams{Threshold: time.Hour, Lookback: 168 * time.Hour, Now: time.Now().UTC()}
}

func (f *baseOwnOverdueFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("exec %q: %v", sql, err)
	}
}

// occupy seeds a running run with a PR and an inline claim on base main,
// occupied for age.
func (f *baseOwnOverdueFixture) occupy(age time.Duration) uuid.UUID {
	f.t.Helper()
	ctx := context.Background()
	r, err := f.repo.CreateRun(ctx, run.CreateRunParams{Repo: "x/y", WorkflowID: "feature_change",
		WorkflowSHA: "deadbeef", TriggerSource: run.TriggerCLI})
	if err != nil {
		f.t.Fatalf("create run: %v", err)
	}
	f.exec(`UPDATE runs SET state = 'running' WHERE id = $1`, r.ID)
	if _, err := f.repo.SetRunPullRequestURL(ctx, r.ID, "https://github.com/x/y/pull/7"); err != nil {
		f.t.Fatalf("set pr url: %v", err)
	}
	if _, err := f.store.ClaimMergeDispatchAt(ctx, mergequeue.ClaimRequest{RunID: r.ID,
		Path: mergequeue.DispatchPathInline, HeadSHA: "head-" + r.ID.String()[:8], BaseRef: "main"}); err != nil {
		f.t.Fatalf("claim: %v", err)
	}
	f.age(r.ID, age)
	return r.ID
}

func (f *baseOwnOverdueFixture) age(runID uuid.UUID, age time.Duration) {
	f.t.Helper()
	f.exec(`UPDATE merge_base_occupancies SET occupied_since = clock_timestamp() - make_interval(secs => $2::float8)
WHERE run_id = $1`, runID, age.Seconds())
}

func (f *baseOwnOverdueFixture) rows(runID uuid.UUID, category string) []map[string]any {
	f.t.Helper()
	es, err := f.audit.ListForRunByCategory(context.Background(), runID, category)
	if err != nil {
		f.t.Fatalf("list %s: %v", category, err)
	}
	var out []map[string]any
	for _, e := range es {
		var m map[string]any
		if err := json.Unmarshal(e.Payload, &m); err != nil {
			f.t.Fatalf("decode: %v", err)
		}
		out = append(out, m)
	}
	return out
}

func (f *baseOwnOverdueFixture) scan() StallScanReport {
	f.t.Helper()
	rep, err := f.srv.ScanMergeBaseOverdue(context.Background(), baseOwnOverdueParams())
	if err != nil {
		f.t.Fatalf("scan: %v", err)
	}
	return rep
}

// end ends the run's occupancy through the real store with the real Record
// callback (slice 3's single ender wraps exactly this).
func (f *baseOwnOverdueFixture) end(runID uuid.UUID) {
	f.t.Helper()
	_, ended, err := f.store.EndMergeBaseOccupancy(context.Background(), mergequeue.EndRequest{
		RunID: runID, Reason: mergequeue.EndReasonPRMerged,
		Record: func(ctx context.Context, tx pgx.Tx, e mergequeue.EndedOccupancy) error {
			return f.srv.recordMergeBaseOccupancyEndedTx(ctx, tx, e, mergequeue.EndReasonPRMerged, "webhook")
		},
	})
	if err != nil || !ended {
		f.t.Fatalf("end occupancy: ended=%v err=%v", ended, err)
	}
}

// TestBaseOwnScanOverdue_BoundIsApprovalWait (T2a, P4): with the approval
// wait at 10m and --stall-watch-threshold at 1h, an occupancy aged 20m is
// paged and one aged 5m is not.
func TestBaseOwnScanOverdue_BoundIsApprovalWait(t *testing.T) {
	f := newBaseOwnOverdueFixture(t)
	old, young := f.occupy(20*time.Minute), f.occupy(5*time.Minute)
	rep := f.scan()
	if rep.Scanned != 1 || rep.Paged != 1 || rep.Skipped != 0 {
		t.Errorf("report = %+v, want 1 scanned, 1 paged", rep)
	}
	if n := len(f.rows(old, CategoryMergeBaseOccupancyOverdue)); n != 1 {
		t.Errorf("20m occupancy overdue rows = %d, want 1 (the bound is the 10m approval wait, not the 1h threshold)", n)
	}
	if n := len(f.rows(young, CategoryMergeBaseOccupancyOverdue)); n != 0 {
		t.Errorf("5m occupancy overdue rows = %d, want 0", n)
	}
	if got := f.rows(old, CategoryMergeBaseOccupancyOverdue)[0]["bound_seconds"]; got != float64(600) {
		t.Errorf("bound_seconds = %v, want 600", got)
	}
}

// TestBaseOwnScanOverdue_ClosedFieldsAndRemedy (T2b, P2, R9): the payload
// keys are exactly the closed set, a stored forge cause carrying markdown
// never appears, and the remedy follows claim_state and path: inline
// dispatched waits for the sweep, an orphaned queue dispatched claim (no
// active entry) reconciles, dispatch_failed re-arms, none merges or closes.
func TestBaseOwnScanOverdue_ClosedFieldsAndRemedy(t *testing.T) {
	f := newBaseOwnOverdueFixture(t)
	ctx := context.Background()
	inline := f.occupy(20 * time.Minute)
	failed := f.occupy(20 * time.Minute)
	const cause = "**boom** [click](https://evil.example) githubclient: merge conflict"
	if err := f.store.MarkMergeDispatchFailed(ctx, failed, cause); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	none := f.occupy(20 * time.Minute)
	f.exec(`DELETE FROM merge_dispatch_claims WHERE run_id = $1`, none)
	orphanQueue := f.occupy(20 * time.Minute)
	f.exec(`UPDATE merge_dispatch_claims SET path = 'queue' WHERE run_id = $1`, orphanQueue)
	f.exec(`UPDATE merge_base_occupancies SET path = 'queue' WHERE run_id = $1`, orphanQueue)
	if rep := f.scan(); rep.Paged != 4 {
		t.Fatalf("report = %+v, want 4 paged", rep)
	}
	wantKeys := []string{"age_seconds", "base_ref", "bound_seconds", "claim_state", "failure_class",
		"occupied_since", "path", "pr_url", "remedy", "repo", "uncertain"}
	for _, tc := range []struct {
		name                       string
		id                         uuid.UUID
		claim, remedy, class, path string
		uncertain                  bool
	}{
		{"inline dispatched", inline, "dispatched", MergeBaseRemedyAwaitCrashSweep, "none", "inline", false},
		{"dispatch_failed", failed, "dispatch_failed", MergeBaseRemedyRearm, "merge_conflict", "inline", true},
		{"no claim", none, "none", MergeBaseRemedyMergeOrClose, "none", "inline", false},
		{"orphaned queue dispatched", orphanQueue, "dispatched", MergeBaseRemedyReconcile, "none", "queue", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			es, err := f.audit.ListForRunByCategory(ctx, tc.id, CategoryMergeBaseOccupancyOverdue)
			if err != nil || len(es) != 1 {
				t.Fatalf("rows = %d, err %v", len(es), err)
			}
			if strings.Contains(string(es[0].Payload), "evil") || strings.Contains(string(es[0].Payload), "**") {
				t.Errorf("payload carries stored forge text: %s", es[0].Payload)
			}
			var m map[string]any
			_ = json.Unmarshal(es[0].Payload, &m)
			var keys []string
			for k := range m {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			if fmt.Sprint(keys) != fmt.Sprint(wantKeys) {
				t.Errorf("payload keys = %v, want %v", keys, wantKeys)
			}
			if m["claim_state"] != tc.claim || m["remedy"] != tc.remedy || m["failure_class"] != tc.class ||
				m["path"] != tc.path || m["uncertain"] != tc.uncertain {
				t.Errorf("payload = %v, want claim %s remedy %s class %s path %s uncertain %v",
					m, tc.claim, tc.remedy, tc.class, tc.path, tc.uncertain)
			}
			if m["repo"] != "x/y" || m["base_ref"] != "main" || m["pr_url"] != "https://github.com/x/y/pull/7" {
				t.Errorf("payload addressing = %v", m)
			}
			if age, _ := m["age_seconds"].(float64); age < 1199 {
				t.Errorf("age_seconds = %v, want about 1200", m["age_seconds"])
			}
		})
	}
}

// TestBaseOwnOverdueRemedyAndFailureClass pins the two closed mappings in
// full.
func TestBaseOwnOverdueRemedyAndFailureClass(t *testing.T) {
	for _, tc := range []struct{ path, claim, want string }{
		{"inline", "dispatched", MergeBaseRemedyAwaitCrashSweep},
		{"queue", "dispatched", MergeBaseRemedyReconcile},
		{"delegated", "dispatched", MergeBaseRemedyReconcile},
		{"inline", "dispatch_failed", MergeBaseRemedyRearm},
		{"queue", "dispatch_failed", MergeBaseRemedyRearm},
		{"inline", "none", MergeBaseRemedyMergeOrClose},
		{"queue", "none", MergeBaseRemedyMergeOrClose},
	} {
		if got := mergeBaseOverdueRemedy(tc.path, tc.claim); got != tc.want {
			t.Errorf("remedy(%s, %s) = %s, want %s", tc.path, tc.claim, got, tc.want)
		}
	}
	for st, want := range map[mergequeue.DispatchState]string{
		mergequeue.DispatchDispatched: "dispatched", mergequeue.DispatchFailed: "dispatch_failed",
		"": "none", mergequeue.DispatchUnknown: "none",
	} {
		if got := mergeBaseClaimState(st); got != want {
			t.Errorf("claim state %q = %s, want %s", st, got, want)
		}
	}
	for cause, want := range map[string]string{
		"":                    "none",
		"orphaned_by_restart": "orphaned_by_restart",
		"merge: pull request head moved: expected a, observed b (basis x): githubclient: merge conflict": "head_mismatch_uncertain",
		"x: githubclient: pull request checks have not settled (unstable status)":                        "unstable_status",
		"x: forge: pull request not merge-ready at the pinned head":                                      "not_merge_ready",
		"x: githubclient: pull request not mergeable":                                                    "not_mergeable",
		"x: githubclient: merge conflict":                                                                "merge_conflict",
		"x: forge: merge refused as unprocessable":                                                       "unprocessable",
		"x: githubclient: validation failed":                                                             "validation_envelope",
		"x: githubclient: forbidden":                                                                     "forbidden",
		"x: context canceled":                                                                            "canceled",
		"x: context deadline exceeded":                                                                   "canceled",
		"dial tcp 1.2.3.4:443: connect: connection refused":                                              "transport",
		"something **else**":                                                                             "unknown",
	} {
		if got := mergeBaseFailureClass(cause); got != want {
			t.Errorf("failure class(%q) = %s, want %s", cause, got, want)
		}
	}
}

// TestBaseOwnScanOverdue_DedupedPerOccupiedSince (T2c): two ticks write one
// row; a new occupied_since for the same run pages again.
func TestBaseOwnScanOverdue_DedupedPerOccupiedSince(t *testing.T) {
	f := newBaseOwnOverdueFixture(t)
	id := f.occupy(20 * time.Minute)
	if rep := f.scan(); rep.Paged != 1 {
		t.Fatalf("first tick = %+v, want 1 paged", rep)
	}
	if rep := f.scan(); rep.Paged != 0 || rep.Scanned != 1 {
		t.Errorf("second tick = %+v, want 0 paged of 1 scanned", rep)
	}
	if n := len(f.rows(id, CategoryMergeBaseOccupancyOverdue)); n != 1 {
		t.Errorf("rows after two ticks = %d, want 1", n)
	}
	f.age(id, 30*time.Minute) // a new occupancy instant
	if rep := f.scan(); rep.Paged != 1 {
		t.Errorf("tick on a new occupied_since = %+v, want 1 paged", rep)
	}
	rows := f.rows(id, CategoryMergeBaseOccupancyOverdue)
	if len(rows) != 2 || rows[0]["occupied_since"] == rows[1]["occupied_since"] {
		t.Errorf("rows = %v, want two distinct occupied_since", rows)
	}
}

// baseOwnOverdueStore wraps the real store to inject faults and races.
type baseOwnOverdueStore struct {
	*mergequeue.PostgresStore
	listErr     error
	standingErr error
	afterList   func([]mergequeue.OccupancyStatus)
}

func (s *baseOwnOverdueStore) OccupanciesOlderThan(ctx context.Context, bound time.Duration) ([]mergequeue.OccupancyStatus, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	out, err := s.PostgresStore.OccupanciesOlderThan(ctx, bound)
	if err == nil && s.afterList != nil {
		s.afterList(out)
	}
	return out, err
}

func (s *baseOwnOverdueStore) WithStandingOccupancy(ctx context.Context, runID uuid.UUID, since time.Time,
	fn func(context.Context, pgx.Tx) error) error {
	if s.standingErr != nil {
		return s.standingErr
	}
	return s.PostgresStore.WithStandingOccupancy(ctx, runID, since, fn)
}

// TestBaseOwnScanOverdue_EndedBeforeAppend (T2d, P4): the occupancy ends
// between the list and the append, so no overdue row lands.
func TestBaseOwnScanOverdue_EndedBeforeAppend(t *testing.T) {
	f := newBaseOwnOverdueFixture(t)
	id := f.occupy(20 * time.Minute)
	f.srv.cfg.MergeQueue = &baseOwnOverdueStore{PostgresStore: f.store, afterList: func([]mergequeue.OccupancyStatus) {
		f.end(id)
	}}
	rep := f.scan()
	if rep.Paged != 0 || rep.Skipped != 0 || rep.Scanned != 1 {
		t.Errorf("report = %+v, want 1 scanned, 0 paged, 0 skipped", rep)
	}
	if n := len(f.rows(id, CategoryMergeBaseOccupancyOverdue)); n != 0 {
		t.Errorf("overdue rows = %d after the occupancy ended before the append, want 0", n)
	}
	if n := len(f.rows(id, CategoryMergeBaseOccupancyEnded)); n != 0 {
		t.Errorf("ended rows = %d for a never-paged occupancy, want 0", n)
	}
}

// TestBaseOwnScanOverdue_FailClosedArms (T2e): a list error fails the scan
// and pages nothing; a standing-transaction (dedupe read or append) error or
// an occupying-run read error skips only that occupancy; an unwired server
// or a degenerate scan refuses; no queue, or one without the occupancy
// capability, pages nothing.
func TestBaseOwnScanOverdue_FailClosedArms(t *testing.T) {
	boom := errors.New("boom")
	t.Run("list error", func(t *testing.T) {
		f := newBaseOwnOverdueFixture(t)
		id := f.occupy(20 * time.Minute)
		f.srv.cfg.MergeQueue = &baseOwnOverdueStore{PostgresStore: f.store, listErr: boom}
		rep, err := f.srv.ScanMergeBaseOverdue(context.Background(), baseOwnOverdueParams())
		if !errors.Is(err, boom) || rep.Paged != 0 {
			t.Errorf("scan = %+v, %v; want the list error and nothing paged", rep, err)
		}
		if n := len(f.rows(id, CategoryMergeBaseOccupancyOverdue)); n != 0 {
			t.Errorf("rows = %d, want 0", n)
		}
	})
	t.Run("standing transaction error", func(t *testing.T) {
		f := newBaseOwnOverdueFixture(t)
		id := f.occupy(20 * time.Minute)
		f.srv.cfg.MergeQueue = &baseOwnOverdueStore{PostgresStore: f.store, standingErr: boom}
		if rep := f.scan(); rep.Skipped != 1 || rep.Paged != 0 {
			t.Errorf("report = %+v, want 1 skipped, 0 paged", rep)
		}
		if n := len(f.rows(id, CategoryMergeBaseOccupancyOverdue)); n != 0 {
			t.Errorf("rows = %d, want 0", n)
		}
	})
	t.Run("occupying run read error", func(t *testing.T) {
		f := newBaseOwnOverdueFixture(t)
		id := f.occupy(20 * time.Minute)
		f.srv.cfg.RunRepo = baseOwnGetRunErrRepo{Repository: f.repo, err: boom}
		if rep := f.scan(); rep.Skipped != 1 || rep.Paged != 0 {
			t.Errorf("report = %+v, want 1 skipped, 0 paged", rep)
		}
		if n := len(f.rows(id, CategoryMergeBaseOccupancyOverdue)); n != 0 {
			t.Errorf("rows = %d, want 0", n)
		}
	})
	t.Run("unwired and degenerate", func(t *testing.T) {
		f := newBaseOwnOverdueFixture(t)
		bad := baseOwnOverdueParams()
		bad.Now = time.Time{}
		if _, err := f.srv.ScanMergeBaseOverdue(context.Background(), bad); err == nil {
			t.Error("a zero scan clock was accepted")
		}
		f.srv.cfg.AuditRepo = nil
		if _, err := f.srv.ScanMergeBaseOverdue(context.Background(), baseOwnOverdueParams()); !errors.Is(err, errStallWatchUnwired) {
			t.Errorf("unwired scan err = %v, want errStallWatchUnwired", err)
		}
	})
	t.Run("no occupancy capability", func(t *testing.T) {
		f := newBaseOwnOverdueFixture(t)
		id := f.occupy(20 * time.Minute)
		for name, q := range map[string]mergequeue.Store{"nil queue": nil, "no capability": baseOwnPlainStore{f.store}} {
			f.srv.cfg.MergeQueue = q
			if rep := f.scan(); rep != (StallScanReport{}) {
				t.Errorf("%s: report = %+v, want empty", name, rep)
			}
		}
		if n := len(f.rows(id, CategoryMergeBaseOccupancyOverdue)); n != 0 {
			t.Errorf("rows = %d, want 0", n)
		}
	})
}

// baseOwnPlainStore hides every capability beyond mergequeue.Store.
type baseOwnPlainStore struct{ mergequeue.Store }

type baseOwnGetRunErrRepo struct {
	run.Repository
	err error
}

func (r baseOwnGetRunErrRepo) GetRun(context.Context, uuid.UUID) (*run.Run, error) { return nil, r.err }

// TestBaseOwnOverdue_PageLifecycleE2E (T2f, P4): the rows the REAL scanner
// and the REAL Record callback, driven through EndMergeBaseOccupancy,
// produce are fed into issuecomment's page projection: paged while the
// occupancy stands (also after the occupying run is cancelled), resolved
// after it ends; an ending without a prior page appends no row.
func TestBaseOwnOverdue_PageLifecycleE2E(t *testing.T) {
	f := newBaseOwnOverdueFixture(t)
	ctx := context.Background()
	id := f.occupy(20 * time.Minute)
	quiet := f.occupy(1 * time.Minute)
	f.scan()
	unresolved := func(runID uuid.UUID) []string {
		t.Helper()
		r, err := f.repo.GetRun(ctx, runID)
		if err != nil {
			t.Fatalf("get run: %v", err)
		}
		entries, err := f.audit.ListForRun(ctx, runID)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		return issuecomment.UnresolvedPageClassEventKindsForRun(r, entries, nil)
	}
	if got := unresolved(id); fmt.Sprint(got) != "[merge_base_overdue]" {
		t.Fatalf("standing occupancy unresolved kinds = %v, want [merge_base_overdue]", got)
	}
	f.exec(`UPDATE runs SET state = 'cancelled' WHERE id = $1`, id)
	if got := unresolved(id); fmt.Sprint(got) != "[merge_base_overdue]" {
		t.Errorf("cancelled run with a standing occupancy: unresolved = %v, want the page", got)
	}
	f.end(id)
	if got := unresolved(id); len(got) != 0 {
		t.Errorf("after the occupancy ended: unresolved = %v, want none", got)
	}
	ended := f.rows(id, CategoryMergeBaseOccupancyEnded)
	if len(ended) != 1 || ended[0]["reason"] != "pr_merged" || ended[0]["source"] != "webhook" ||
		ended[0]["occupied_since"] != f.rows(id, CategoryMergeBaseOccupancyOverdue)[0]["occupied_since"] {
		t.Errorf("ended rows = %v", ended)
	}
	f.end(quiet)
	if n := len(f.rows(quiet, CategoryMergeBaseOccupancyEnded)); n != 0 {
		t.Errorf("a never-paged ending appended %d ended rows, want 0", n)
	}
}
