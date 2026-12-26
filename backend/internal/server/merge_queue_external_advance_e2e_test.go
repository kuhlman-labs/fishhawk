package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
)

// merge_queue_external_advance_e2e_test.go is the CROSS-BOUNDARY test of
// #5721 slice 1: a signed push through s.Handler() → ParsePush → pre-scan →
// detached observer → a REAL *githubclient.Client against an httptest GitHub
// mux → account-scoped attribution over the pgtest run repository, dispatch
// claims and settled history → the store transaction → the global audit chain.

type extAdvE2EPR struct {
	number int
	head   string
	merger string
}

type extAdvE2E struct {
	t     *testing.T
	pool  *pgxpool.Pool
	runs  run.Repository
	audit audit.Repository
	store *mergequeue.PostgresStore
	ghURL string
	hits  atomic.Int32
	mu    sync.Mutex
	prs   map[string]extAdvE2EPR // tip -> PR merged at it
}

func newExtAdvE2E(t *testing.T) *extAdvE2E {
	t.Helper()
	pool := pgtest.NewPool(t)
	f := &extAdvE2E{t: t, pool: pool, runs: run.NewPostgresRepository(pool), audit: audit.NewPostgresRepository(pool),
		store: mergequeue.NewPostgresStore(pool), prs: map[string]extAdvE2EPR{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/x/y/commits/{sha}/pulls", func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		f.mu.Lock()
		pr, ok := f.prs[r.PathValue("sha")]
		f.mu.Unlock()
		if !ok {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_, _ = fmt.Fprintf(w, `[{"number":%d,"html_url":"https://github.com/x/y/pull/%d","merged_at":"2026-12-01T00:00:00Z"}]`, pr.number, pr.number)
	})
	mux.HandleFunc("/repos/x/y/pulls/{n}", func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		f.mu.Lock()
		defer f.mu.Unlock()
		for tip, pr := range f.prs {
			if fmt.Sprint(pr.number) == r.PathValue("n") {
				_, _ = fmt.Fprintf(w, `{"node_id":"PR_x","number":%d,"state":"closed","merged":true,"merge_commit_sha":%q,"merged_by":{"login":%q},"head":{"sha":%q}}`,
					pr.number, tip, pr.merger, pr.head)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.ghURL = srv.URL
	return f
}

// server is a fresh Server on the fixture's pool with its own delivery store.
func (f *extAdvE2E) server() *Server {
	client := githubclient.New(seamTokenProvider{})
	client.BaseURL = f.ghURL
	client.HTTP = &http.Client{Timeout: 10 * time.Second}
	return New(Config{Addr: "127.0.0.1:0", GitHubWebhookSecret: []byte(testSecret), WebhookDeliveries: webhook.NewMemoryStore(0),
		RunRepo: f.runs, AuditRepo: f.audit, GitHub: client, MergeQueue: f.store})
}

func (f *extAdvE2E) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("exec %q: %v", sql, err)
	}
}

func (f *extAdvE2E) account() uuid.UUID {
	acct := uuid.New()
	f.exec(`INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, acct, "ea-"+acct.String())
	return acct
}

// newRun creates a run in acct, on PR pr when pr > 0.
func (f *extAdvE2E) newRun(acct uuid.UUID, pr int) uuid.UUID {
	f.t.Helper()
	ctx := context.Background()
	r, err := f.runs.CreateRun(ctx, run.CreateRunParams{Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc",
		TriggerSource: run.TriggerCLI, WorkflowSpec: []byte(autoDriveAcceptanceSpecYAML)})
	if err != nil {
		f.t.Fatalf("create run: %v", err)
	}
	f.exec(`UPDATE runs SET account_id = $1 WHERE id = $2`, acct, r.ID)
	if pr > 0 {
		if _, err := f.runs.SetRunPullRequestURL(ctx, r.ID, fmt.Sprintf("https://github.com/x/y/pull/%d", pr)); err != nil {
			f.t.Fatalf("set pr url: %v", err)
		}
	}
	return r.ID
}

// own seeds a live queue entry on (acct, baseRef) for an owner run.
func (f *extAdvE2E) own(acct uuid.UUID, baseRef string) {
	id := uuid.New()
	f.exec(`INSERT INTO merge_candidate_queue_entries (id, run_id, repo, base_ref, state, phase, enqueued_at, anchored_head_sha, admitted_at)
VALUES ($1::uuid, $2, 'x/y', $3, 'live', 'verifying', clock_timestamp(), 'h-' || $1::text, clock_timestamp())`, id, f.newRun(acct, 0), baseRef)
}

func (f *extAdvE2E) merged(tip string, pr extAdvE2EPR) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prs[tip] = pr
}

func (f *extAdvE2E) push(s *Server, delivery, baseRef, tip string) int {
	f.t.Helper()
	body, err := json.Marshal(map[string]any{"ref": "refs/heads/" + baseRef, "before": "b-" + tip, "after": tip,
		"repository":   map[string]any{"full_name": "x/y", "html_url": "https://github.com/x/y", "default_branch": "main"},
		"installation": map[string]any{"id": 9}, "sender": map[string]any{"login": "web-flow", "type": "User"},
		"head_commit": map[string]any{"id": tip, "message": "Merge"}})
	if err != nil {
		f.t.Fatal(err)
	}
	code := postPush(f.t, s, context.Background(), delivery, body)
	pushObservers.Wait()
	return code
}

type extAdvE2ERow struct {
	acct, attribution, basis, actor string
	runID                           *uuid.UUID
	pr                              int64
}

func (f *extAdvE2E) rows(baseRef string) []extAdvE2ERow {
	f.t.Helper()
	rs, err := f.pool.Query(context.Background(), `SELECT COALESCE(account_id::text, ''), attribution, attribution_basis,
  COALESCE(actor, ''), attributed_run_id, COALESCE(pr_number, 0) FROM merge_queue_external_advances
WHERE repo = 'x/y' AND base_ref = $1 ORDER BY account_id`, baseRef)
	if err != nil {
		f.t.Fatalf("read rows: %v", err)
	}
	defer rs.Close()
	var out []extAdvE2ERow
	for rs.Next() {
		var r extAdvE2ERow
		if err := rs.Scan(&r.acct, &r.attribution, &r.basis, &r.actor, &r.runID, &r.pr); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func (f *extAdvE2E) auditRows(baseRef string) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_entries
WHERE category = $1 AND run_id IS NULL AND payload->>'base_ref' = $2`, CategoryMergeQueueExternalAdvance, baseRef).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// one asserts exactly one record (and one global-chain row) on baseRef.
func (f *extAdvE2E) one(baseRef, attribution, basis string, runID *uuid.UUID) extAdvE2ERow {
	f.t.Helper()
	rows := f.rows(baseRef)
	if len(rows) != 1 || rows[0].attribution != attribution || rows[0].basis != basis {
		f.t.Fatalf("%s rows = %+v, want one %s/%s", baseRef, rows, attribution, basis)
	}
	if (runID == nil) != (rows[0].runID == nil) || (runID != nil && *runID != *rows[0].runID) {
		f.t.Fatalf("%s attributed run = %v, want %v", baseRef, rows[0].runID, runID)
	}
	if n := f.auditRows(baseRef); n != 1 {
		f.t.Fatalf("%s global-chain rows = %d, want 1", baseRef, n)
	}
	return rows[0]
}

func TestMergeQueueExternalAdvance_PushWebhookE2E(t *testing.T) {
	f := newExtAdvE2E(t)
	ctx := context.Background()
	s := f.server()
	acct := f.account()

	// External: an owned base advanced by PR 7, merged by alice, no run.
	f.own(acct, "main")
	f.merged("t-ext", extAdvE2EPR{number: 7, head: "h7", merger: "alice"})
	if code := f.push(s, "g-1", "main", "t-ext"); code != http.StatusAccepted {
		t.Fatalf("push status = %d, want 202", code)
	}
	if r := f.one("main", "external", "merged_by", nil); r.actor != "alice" || r.pr != 7 {
		t.Fatalf("row = %+v", r)
	}

	// Same-GUID redelivery is refused at the DELIVERY-DEDUP layer (K4,
	// concerns f130785c/724ebf24). g-dup first reaches an unowned base and
	// records nothing; the base is then owned and its tip merged, so the
	// tip is NOT yet recorded and the observer's replay pre-check would let
	// a redelivery through. Only the dedup layer refuses it: no record and
	// no forge call.
	f.push(s, "g-dup", "rel-dup", "t-dup")
	f.own(acct, "rel-dup")
	f.merged("t-dup", extAdvE2EPR{number: 14, head: "h14", merger: "alice"})
	before := f.hits.Load()
	if code := f.push(s, "g-dup", "rel-dup", "t-dup"); code != http.StatusAccepted {
		t.Fatalf("same-GUID redelivery status = %d, want 202", code)
	}
	if rows := f.rows("rel-dup"); len(rows) != 0 || f.hits.Load() != before {
		t.Fatalf("same-GUID redelivery of an unrecorded tip: rows %+v, forge calls %d (want none, %d)", rows, f.hits.Load(), before)
	}

	// Restart replay (approval condition K4): a NEW Server with a fresh
	// delivery store, under a FRESH delivery id, reaches the observer; the
	// replay pre-check makes zero forge calls and nothing new is written.
	replay := f.server()
	f.push(replay, "g-2", "main", "t-ext")
	if got := f.hits.Load(); got != before {
		t.Fatalf("forge calls on restart replay = %d, want %d (pre-check skips before the forge)", got, before)
	}
	f.one("main", "external", "merged_by", nil)

	// Late landing (ADR-109 A2): run R's claim was released; only its
	// merge_dispatch_settled history remains.
	f.own(acct, "rel-late")
	late := f.newRun(acct, 8)
	if _, err := f.audit.Append(ctx, audit.AppendParams{RunID: &late, Timestamp: time.Now().UTC(), Category: categoryMergeDispatchSettled,
		Payload: json.RawMessage(`{"outcome":"released"}`), EntryHash: strings.Repeat("a", 64)}); err != nil {
		t.Fatalf("seed settled: %v", err)
	}
	f.merged("t-late", extAdvE2EPR{number: 8, head: "h8", merger: "alice"})
	f.push(s, "g-3", "rel-late", "t-late")
	f.one("rel-late", "fishhawk", "dispatch_settled", &late)

	// Claim-head mismatch: a queue claim still dispatched at h0 while the PR
	// merged at h9.
	f.own(acct, "rel-mismatch")
	mis := f.newRun(acct, 9)
	if _, err := f.store.ClaimMergeDispatch(ctx, mis, mergequeue.DispatchPathQueue, "h9"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	f.exec(`UPDATE merge_dispatch_claims SET head_sha = 'h0' WHERE run_id = $1`, mis)
	f.merged("t-mis", extAdvE2EPR{number: 9, head: "h9", merger: "alice"})
	f.push(s, "g-4", "rel-mismatch", "t-mis")
	f.one("rel-mismatch", "fishhawk", "queue_claim_other_head", &mis)

	// dispatch_failed queue claim at the merged head: the break-glass merge
	// is recorded, never the landing skip.
	f.own(acct, "rel-failed")
	failed := f.newRun(acct, 10)
	if _, err := f.store.ClaimMergeDispatch(ctx, failed, mergequeue.DispatchPathQueue, "h10"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := f.store.MarkMergeDispatchFailed(ctx, failed, "timeout"); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	f.merged("t-failed", extAdvE2EPR{number: 10, head: "h10", merger: "alice"})
	f.push(s, "g-5", "rel-failed", "t-failed")
	f.one("rel-failed", "fishhawk", "queue_claim_dispatch_failed", &failed)

	// A queue landing (claim dispatched at the merged head) writes nothing.
	f.own(acct, "rel-landed")
	landed := f.newRun(acct, 12)
	if _, err := f.store.ClaimMergeDispatch(ctx, landed, mergequeue.DispatchPathQueue, "h12"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	f.merged("t-landed", extAdvE2EPR{number: 12, head: "h12", merger: "fishhawk-dev[bot]"})
	f.push(s, "g-6", "rel-landed", "t-landed")
	if rows := f.rows("rel-landed"); len(rows) != 0 || f.auditRows("rel-landed") != 0 {
		t.Fatalf("queue landing recorded %+v, want nothing", rows)
	}

	// A Fishhawk queue landing on a rebase-merged tip whose commit->PR
	// association lags (no listed PR, no subject pointer) while the run's
	// queue claim stands on the base: unknown/pr_association_missing, never
	// external (concern 7625408f).
	f.own(acct, "rel-rebase")
	rebased := f.newRun(acct, 13)
	f.exec(`INSERT INTO merge_candidate_queue_entries (id, run_id, repo, base_ref, state, phase, enqueued_at, anchored_head_sha, admitted_at)
VALUES (gen_random_uuid(), $1, 'x/y', 'rel-rebase', 'live', 'verifying', clock_timestamp(), 'h13', clock_timestamp())`, rebased)
	if _, err := f.store.ClaimMergeDispatch(ctx, rebased, mergequeue.DispatchPathQueue, "h13"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	f.push(s, "g-8", "rel-rebase", "t-rebase")
	f.one("rel-rebase", "unknown", "pr_association_missing", nil)

	// Two accounts own the same repo and base: B's run carries the inline
	// claim, so B's record is fishhawk and A's stays external with no run.
	a, b := f.account(), f.account()
	f.own(a, "rel-two")
	f.own(b, "rel-two")
	runB := f.newRun(b, 11)
	if _, err := f.store.ClaimMergeDispatch(ctx, runB, mergequeue.DispatchPathInline, "h11"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	f.merged("t-two", extAdvE2EPR{number: 11, head: "h11", merger: "alice"})
	f.push(s, "g-7", "rel-two", "t-two")
	got := map[string]extAdvE2ERow{}
	for _, r := range f.rows("rel-two") {
		got[r.acct] = r
	}
	ra, rb := got[a.String()], got[b.String()]
	if len(got) != 2 || ra.attribution != "external" || ra.runID != nil || rb.attribution != "fishhawk" ||
		rb.runID == nil || *rb.runID != runB {
		t.Fatalf("two-account rows = %+v, want A external with no run, B fishhawk naming %s", got, runB)
	}
	if n := f.auditRows("rel-two"); n != 2 {
		t.Fatalf("two-account global-chain rows = %d, want 2", n)
	}
}
