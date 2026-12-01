package mcpserver

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
)

// host_dispatcher_head_of_line_e2e_test.go is the #5683 x2 cross-boundary
// e2e: the REAL hostDispatchLoop under the host-dispatcher token lists runs
// over real HTTP with include=merge_candidate_pass, the real server resolves
// the pass from the real merge-queue store and the real audit chain, the MCP
// client decodes the block, and order() ranks the live head's pass first.

// TestHostDispatcherE2E_HeadOfLineTierLivePassReachedFirst: a live queue
// entry, a live stage_merge_candidate_verify_triggered row and a re-opened
// pending implement on an auto_dispatch local run, plus an OLDER plain
// auto_dispatch run, at PerTickCap 1. The tick evaluates the pass run's
// implement stage and never reaches the plain run. Counterfactual: delete
// Include from listCandidates → the pass run sorts by created_at behind the
// older plain run, which takes the only charged unit → RED.
func TestHostDispatcherE2E_HeadOfLineTierLivePassReachedFirst(t *testing.T) {
	var store *mergequeue.PostgresStore
	h := newAdE2EHarnessWith(t, adE2EPlanSpecYAML, func(cfg *server.Config, pool *pgxpool.Pool) {
		store = mergequeue.NewPostgresStore(pool)
		cfg.MergeQueue = store
		cfg.Concurrency = concurrency.NewPostgresStore(pool)
	})
	start := func(ref string) *runpkg.Run {
		t.Helper()
		r, err := adE2EStarter{h: h}.StartCampaignRun(h.ctx, &campaign.Item{IssueRef: ref}, h.campaign)
		if err != nil {
			t.Fatalf("create run %s: %v", ref, err)
		}
		return r
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := h.pool.Exec(h.ctx, sql, args...); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}

	plain := start("issue:9101") // created FIRST: the older candidate
	pass := start("issue:9102")
	h.ensureRunRunning(pass.ID)
	exec(`UPDATE stages SET state = 'succeeded' WHERE run_id = $1 AND stage_type = 'plan'`, pass.ID)
	exec(`UPDATE stages SET state = 'pending' WHERE run_id = $1 AND stage_type = 'implement'`, pass.ID)
	impl := h.stageOf(pass.ID, runpkg.StageTypeImplement)
	h.appendRunAudit(pass.ID, &impl.ID, server.CategoryStageMergeCandidateVerifyTriggered, map[string]any{
		"branch": "fishhawk/run-" + pass.ID.String(), "base_ref": "main", "expected_head_sha": "p0",
		"cause": "base_advance", "verify_command": "scripts/test verify", "prior_state": "succeeded",
	})
	if _, err := store.Enqueue(h.ctx, mergequeue.EnqueueRequest{RunID: pass.ID, BaseRef: "main", HeadSHA: "p0"}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if adm, err := store.AdmitNext(h.ctx, mergequeue.Base{Repo: adE2ERepo, BaseRef: "main"}); err != nil || !adm.Admitted || adm.Entry == nil || adm.Entry.RunID != pass.ID {
		t.Fatalf("AdmitNext = %+v, %v; want the pass run live", adm, err)
	}

	listed, err := h.loop.listCandidates(h.ctx)
	if err != nil {
		t.Fatalf("listCandidates: %v", err)
	}
	var got *runMergeCandidatePass
	for _, r := range listed {
		if r.ID == pass.ID.String() {
			got = r.MergeCandidatePass
		}
	}

	h.loop.cfg.PerTickCap = 1
	h.dispatcherTick()
	o, ok := outcomeFor(h.loop, pass.ID.String())
	if !ok || o.StageID != impl.ID.String() {
		t.Fatalf("pass run outcome = %+v (found %v); want its implement stage %s evaluated", o, ok, impl.ID)
	}
	if o, ok := outcomeFor(h.loop, plain.ID.String()); ok {
		t.Fatalf("older plain run was reached (%+v); the live head's pass must take the only charged unit", o)
	}

	// The block crossed the wire and decoded (read BEFORE the tick, which
	// spawns the pass; asserted after it, so the ordering assertion is the
	// counterfactual's RED).
	if got == nil || got.StageID != impl.ID.String() || got.TriggerSequence <= 0 || !got.LiveHead {
		t.Fatalf("listed merge_candidate_pass = %+v; want stage %s, a trigger sequence and live_head true", got, impl.ID)
	}
}
