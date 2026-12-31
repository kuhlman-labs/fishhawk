package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/alerttrigger"
	"github.com/kuhlman-labs/fishhawk/backend/internal/anthropic"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	authpkg "github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaigndriver"
	"github.com/kuhlman-labs/fishhawk/backend/internal/childcompletion"
	"github.com/kuhlman-labs/fishhawk/backend/internal/claudecode"
	"github.com/kuhlman-labs/fishhawk/backend/internal/codex"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionindex"
	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	forgegitlab "github.com/kuhlman-labs/fishhawk/backend/internal/forge/gitlab"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge/stub"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubapp"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/issuecomment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergereconciler"
	"github.com/kuhlman-labs/fishhawk/backend/internal/modeloracle"
	"github.com/kuhlman-labs/fishhawk/backend/internal/operatorrole"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/precedent"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pushnotify"
	"github.com/kuhlman-labs/fishhawk/backend/internal/refinement"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repoacl"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repodoc"
	"github.com/kuhlman-labs/fishhawk/backend/internal/reviewresolver"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scheduler"
	"github.com/kuhlman-labs/fishhawk/backend/internal/server"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stallwatch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/tracestore"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
	"github.com/kuhlman-labs/fishhawk/backend/internal/workmgmt"
	workmgmtgitlab "github.com/kuhlman-labs/fishhawk/backend/internal/workmgmt/gitlab"
	"github.com/kuhlman-labs/fishhawk/directory/pkg/handoff"
)

// resolveMaxParallelChildren mirrors runServe's --max-parallel-children
// flag wiring (E24.6 / #1146) so the resolution precedence — explicit flag
// arg > FISHHAWKD_MAX_PARALLEL_CHILDREN env > the built-in 0 default — is
// unit-testable without booting the whole server. It is the same shape as
// the live `fs.Int("max-parallel-children", envOrInt(...), ...)` call.
func resolveMaxParallelChildren(t *testing.T, args []string) int {
	t.Helper()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	v := fs.Int("max-parallel-children",
		envOrInt("FISHHAWKD_MAX_PARALLEL_CHILDREN", 0),
		"test")
	if err := fs.Parse(args); err != nil {
		t.Fatalf("parse: %v", err)
	}
	return *v
}

// resolveImplementModelConfig mirrors runServe's --implement-model-default and
// --implement-allowed-models flag wiring (#1013) so the env > flag resolution
// and the ParseAllowedModels handoff are unit-testable without booting the
// server. Same shape as the live fs.String(... envOr(...) ...) calls.
func resolveImplementModelConfig(t *testing.T, args []string) (string, server.AllowedModels) {
	t.Helper()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	deflt := fs.String("implement-model-default",
		envOr("FISHHAWKD_IMPLEMENT_MODEL_DEFAULT", ""), "test")
	allowed := fs.String("implement-allowed-models",
		envOr("FISHHAWKD_IMPLEMENT_ALLOWED_MODELS", ""), "test")
	if err := fs.Parse(args); err != nil {
		t.Fatalf("parse: %v", err)
	}
	return *deflt, server.ParseAllowedModels(*allowed)
}

// resolveBudgetTierConfig mirrors runServe's --budget-limit-override-usd /
// --budget-ack-multiple / --budget-page-multiple flag wiring (#1371) and
// the handoff into server.Config (serve.go line ~553), so the env > flag
// resolution AND the Config wiring are unit-testable without booting the
// server. It returns a server.Config carrying only the three #1371 fields,
// built exactly as runServe builds them.
func resolveBudgetTierConfig(t *testing.T, args []string) server.Config {
	t.Helper()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	limitOverride := fs.Float64("budget-limit-override-usd",
		envOrFloat("FISHHAWKD_BUDGET_LIMIT_OVERRIDE_USD", 0), "test")
	ackMultiple := fs.Float64("budget-ack-multiple",
		envOrFloat("FISHHAWKD_BUDGET_ACK_MULTIPLE", 2.0), "test")
	pageMultiple := fs.Float64("budget-page-multiple",
		envOrFloat("FISHHAWKD_BUDGET_PAGE_MULTIPLE", 3.0), "test")
	if err := fs.Parse(args); err != nil {
		t.Fatalf("parse: %v", err)
	}
	return server.Config{
		BudgetLimitOverrideUSD: *limitOverride,
		BudgetAckMultiple:      *ackMultiple,
		BudgetPageMultiple:     *pageMultiple,
	}
}

// TestResolveBudgetTierConfig is binding condition (1): the three #1371
// budget env vars parse and wire into server.Config — both the defaults
// (0 / 2.0 / 3.0) and an explicit override.
func TestResolveBudgetTierConfig(t *testing.T) {
	t.Run("defaults when unset", func(t *testing.T) {
		t.Setenv("FISHHAWKD_BUDGET_LIMIT_OVERRIDE_USD", "")
		t.Setenv("FISHHAWKD_BUDGET_ACK_MULTIPLE", "")
		t.Setenv("FISHHAWKD_BUDGET_PAGE_MULTIPLE", "")
		cfg := resolveBudgetTierConfig(t, nil)
		if cfg.BudgetLimitOverrideUSD != 0 {
			t.Errorf("BudgetLimitOverrideUSD = %g, want 0 (spec limit)", cfg.BudgetLimitOverrideUSD)
		}
		if cfg.BudgetAckMultiple != 2.0 {
			t.Errorf("BudgetAckMultiple = %g, want 2.0", cfg.BudgetAckMultiple)
		}
		if cfg.BudgetPageMultiple != 3.0 {
			t.Errorf("BudgetPageMultiple = %g, want 3.0", cfg.BudgetPageMultiple)
		}
	})
	t.Run("explicit overrides via flags wire into Config", func(t *testing.T) {
		cfg := resolveBudgetTierConfig(t, []string{
			"--budget-limit-override-usd", "250",
			"--budget-ack-multiple", "1.5",
			"--budget-page-multiple", "2.5",
		})
		if cfg.BudgetLimitOverrideUSD != 250 {
			t.Errorf("BudgetLimitOverrideUSD = %g, want 250", cfg.BudgetLimitOverrideUSD)
		}
		if cfg.BudgetAckMultiple != 1.5 {
			t.Errorf("BudgetAckMultiple = %g, want 1.5", cfg.BudgetAckMultiple)
		}
		if cfg.BudgetPageMultiple != 2.5 {
			t.Errorf("BudgetPageMultiple = %g, want 2.5", cfg.BudgetPageMultiple)
		}
	})
	t.Run("env override wins over default", func(t *testing.T) {
		t.Setenv("FISHHAWKD_BUDGET_LIMIT_OVERRIDE_USD", "500")
		t.Setenv("FISHHAWKD_BUDGET_ACK_MULTIPLE", "2.25")
		t.Setenv("FISHHAWKD_BUDGET_PAGE_MULTIPLE", "4")
		cfg := resolveBudgetTierConfig(t, nil)
		if cfg.BudgetLimitOverrideUSD != 500 || cfg.BudgetAckMultiple != 2.25 || cfg.BudgetPageMultiple != 4 {
			t.Errorf("env values not wired: %+v", cfg)
		}
	})
}

// resolveReviewResolution mirrors runServe's --review-resolution flag wiring
// (ADR-031 Phase 2) so the env > flag resolution and the reviewresolver.Select
// handoff are unit-testable without booting the server. Same shape as the live
// fs.String("review-resolution", envOr("FISHHAWKD_REVIEW_RESOLUTION",
// reviewresolver.DefaultResolution), ...) call followed by reviewresolver.Select.
func resolveReviewResolution(t *testing.T, args []string) (reviewresolver.Resolver, error) {
	t.Helper()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	v := fs.String("review-resolution",
		envOr("FISHHAWKD_REVIEW_RESOLUTION", reviewresolver.DefaultResolution), "test")
	if err := fs.Parse(args); err != nil {
		t.Fatalf("parse: %v", err)
	}
	return reviewresolver.Select(*v)
}

// noopReviewResolver is a named reviewresolver.Resolver for the serve-wiring
// test: it records nothing and resolves to nil, standing in for a registered
// provider so Select can return it.
type noopReviewResolver struct{ name string }

func (n noopReviewResolver) Name() string { return n.name }

func (n noopReviewResolver) ResolveReviewFromPollState(context.Context, uuid.UUID, bool, string) error {
	return nil
}

// TestResolveReviewResolution covers the --review-resolution /
// FISHHAWKD_REVIEW_RESOLUTION wiring (ADR-031 Phase 2 binding condition): the
// flag default resolves to github_merge, an explicit value is parsed and
// selected, and an UNKNOWN value fails closed (reviewresolver.Select returns
// UnknownResolverError — runServe fails startup, not silently defaulting).
func TestResolveReviewResolution(t *testing.T) {
	// Register the github_merge provider (as runServe does after srv is built)
	// plus a second named provider so the explicit-value branch resolves to a
	// real registration. The registry is global per-process; registering here
	// mirrors the startup wiring without booting a server.
	reviewresolver.Register(noopReviewResolver{name: reviewresolver.DefaultResolution})
	reviewresolver.Register(noopReviewResolver{name: "alt_merge"})

	t.Run("flag default resolves to github_merge", func(t *testing.T) {
		t.Setenv("FISHHAWKD_REVIEW_RESOLUTION", "")
		got, err := resolveReviewResolution(t, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Name() != reviewresolver.DefaultResolution {
			t.Errorf("resolved provider = %q, want github_merge", got.Name())
		}
	})

	t.Run("explicit value is parsed and selected", func(t *testing.T) {
		t.Setenv("FISHHAWKD_REVIEW_RESOLUTION", "")
		got, err := resolveReviewResolution(t, []string{"--review-resolution", "alt_merge"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Name() != "alt_merge" {
			t.Errorf("resolved provider = %q, want alt_merge (explicit flag value selected)", got.Name())
		}
	})

	t.Run("env value is parsed and selected", func(t *testing.T) {
		t.Setenv("FISHHAWKD_REVIEW_RESOLUTION", "alt_merge")
		got, err := resolveReviewResolution(t, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Name() != "alt_merge" {
			t.Errorf("resolved provider = %q, want alt_merge (env value selected)", got.Name())
		}
	})

	t.Run("unknown value fails closed", func(t *testing.T) {
		t.Setenv("FISHHAWKD_REVIEW_RESOLUTION", "")
		_, err := resolveReviewResolution(t, []string{"--review-resolution", "nonexistent"})
		var unknown *reviewresolver.UnknownResolverError
		if !errors.As(err, &unknown) {
			t.Fatalf("error = %v, want *UnknownResolverError (runServe would fail startup, not default)", err)
		}
		if unknown.ID != "nonexistent" {
			t.Errorf("UnknownResolverError.ID = %q, want nonexistent", unknown.ID)
		}
	})
}

// TestRunRepoCASWiringError pins the boot-time CAS-capability refusal (#2672):
// a nil repo and a CAS-capable repo boot clean; a non-nil repo lacking
// run.StageCASTransitioner refuses startup with an error naming the missing
// interface. runpkg.BaseFake is the no-capability vehicle (it implements
// Repository but not TransitionStageFrom); runpkg.NewPostgresRepository(nil) is
// the CAS-capable vehicle, constructed pool-free.
func TestRunRepoCASWiringError(t *testing.T) {
	for _, tc := range []struct {
		name    string
		repo    runpkg.Repository
		wantErr bool
	}{
		{"nil repo boots (DB-less)", nil, false},
		{"non-CAS repo refuses startup", runpkg.BaseFake{}, true},
		{"postgres repo boots", runpkg.NewPostgresRepository(nil), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Fail fast if the no-capability vehicle silently regained the
			// capability — a vacuous pass otherwise.
			if _, ok := tc.repo.(runpkg.StageCASTransitioner); ok && tc.wantErr {
				t.Fatalf("vehicle %T unexpectedly implements StageCASTransitioner", tc.repo)
			}
			err := runRepoCASWiringError(tc.repo)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("runRepoCASWiringError(%T) = nil, want an error", tc.repo)
				}
				if !strings.Contains(err.Error(), "StageCASTransitioner") {
					t.Errorf("error does not name the missing interface: %v", err)
				}
			} else if err != nil {
				t.Errorf("runRepoCASWiringError(%T) = %v, want nil", tc.repo, err)
			}
		})
	}
}

// TestNewAuditRepository_WiredRepoKeepsEveryCapability pins the E75.2 / #3730
// wrap at the single audit-repository construction point: the wired value IS
// the decision-index decorator, and it still satisfies every optional audit
// capability server/*.go type-asserts off cfg.AuditRepo
// (acceptance_arbitration.go, grooming_dispositions.go, grooming_apply.go,
// upkeep_dispositions.go, the retry-budget and deduped paths). A wrap that
// dropped one would turn that assertion into ok=false and silently disable
// the feature. The source-scan
// drift guard for NEW capabilities lives in decisionindex/capabilities_test.go.
func TestNewAuditRepository_WiredRepoKeepsEveryCapability(t *testing.T) {
	repo, err := newAuditRepository(nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newAuditRepository: %v", err)
	}
	if _, ok := repo.(*decisionindex.IndexingRepository); !ok {
		t.Fatalf("wired audit repository is %T, want *decisionindex.IndexingRepository (decisions would not be indexed)", repo)
	}
	if _, ok := repo.(audit.AnchoredChainAppender); !ok {
		t.Error("wired audit repository lost audit.AnchoredChainAppender (acceptance arbitration)")
	}
	if _, ok := repo.(audit.DedupedChainAppender); !ok {
		t.Error("wired audit repository lost audit.DedupedChainAppender")
	}
	if _, ok := repo.(audit.GroomingWindowAppender); !ok {
		t.Error("wired audit repository lost audit.GroomingWindowAppender (grooming dispositions)")
	}
	// #3923 / #3924: without it the upkeep capture silently takes the
	// NON-ATOMIC fallback (no in-transaction binding re-check, partial rows on
	// a mid-batch failure) and the apply cannot settle its window atomically.
	if _, ok := repo.(audit.UpkeepWindowAppender); !ok {
		t.Error("wired audit repository lost audit.UpkeepWindowAppender (upkeep dispositions + apply window)")
	}
	// #4012: the generic family-keyed window capability the comms capture and
	// apply settle through; without it they take the NON-ATOMIC fallback.
	if _, ok := repo.(audit.FamilyWindowAppender); !ok {
		t.Error("wired audit repository lost audit.FamilyWindowAppender (family-keyed comms dispositions + apply window)")
	}
	if _, ok := repo.(audit.RetryBudgetAppender); !ok {
		t.Error("wired audit repository lost audit.RetryBudgetAppender")
	}
	// E80.28 / #5229 (ADR-143 A1): every waive-proposal state write requires
	// the atomic guarded append and FAILS CLOSED without it — there is no
	// non-atomic fallback. Counterfactual H7 (performed): drop the forward from
	// decisionindex.FullRepository and its override → RED here.
	if _, ok := repo.(audit.GuardedChainAppender); !ok {
		t.Error("wired audit repository lost audit.GuardedChainAppender (waive-proposal propose/confirm/reject would answer 503)")
	}
	// #6184: every notice-obligation claim stamps its attempt under the run
	// lock through this capability, and every per-obligation notice read is
	// bounded through ObligationReader. Dropping either puts the notice
	// engines on their fallbacks (a pre-read attempt hint, an unbounded read).
	if _, ok := repo.(audit.GuardedStampAppender); !ok {
		t.Error("wired audit repository lost audit.GuardedStampAppender (notice claims would lose the locked attempt stamp)")
	}
	if _, ok := repo.(audit.ObligationReader); !ok {
		t.Error("wired audit repository lost audit.ObligationReader (per-obligation notice reads would be unbounded)")
	}
}

// TestNewAuditRepository_GuardedWaiveIndexes drives the wired repository's
// guarded append (E80.28 / #5229) against a real migrated database: a
// proposal-linked concern_waived appended through the value runServe installs,
// with an admitting guard that reads the chain through the tx-bound reader,
// lands exactly one concern_waive decision_index row naming that entry's
// sequence, and a refusing guard on a second append lands nothing. It is the
// seam the confirm verb crosses: the guarded path is the ONLY one a confirmed
// waive proposal reaches the chain through.
//
// Counterfactual H8 (performed): delete only r.index(ctx, e) from
// decisionindex.IndexingRepository.AppendChainedGuarded's body → RED with 0
// rows. H7 (performed): drop the forward → RED on the type assertion.
func TestNewAuditRepository_GuardedWaiveIndexes(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	repo, err := newAuditRepository(pool, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newAuditRepository: %v", err)
	}
	g, ok := repo.(audit.GuardedChainAppender)
	if !ok {
		t.Fatalf("wired audit repository %T lost audit.GuardedChainAppender", repo)
	}
	runID, stageID := uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		VALUES ($1, 'acme/widgets', 'feature_change', 'sha', 'cli', 'pending', 'local')`, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		VALUES ($1, $2, 0, 'implement', 'agent', 'claude-code', 'pending')`, stageID, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AppendChained(ctx, audit.ChainAppendParams{
		RunID: runID, StageID: &stageID, Timestamp: time.Now().UTC(),
		Category: "pull_request_opened", Payload: json.RawMessage(`{"head_sha":"aaaa"}`),
	}); err != nil {
		t.Fatalf("append pull_request_opened: %v", err)
	}
	kind, subject := audit.ActorUser, "github:human"
	waive := func(salt string) audit.ChainAppendParams {
		return audit.ChainAppendParams{
			RunID: runID, StageID: &stageID, Timestamp: time.Now().UTC(), Category: "concern_waived",
			ActorKind: &kind, ActorSubject: &subject,
			Payload: json.RawMessage(`{"concern_id":"` + uuid.NewString() + `","reason":"confirmed agent waive proposal ` + salt +
				`","severity":"high","category":"diff_secrets_detected","proposal_sequence":2,"proposed_by":"operator-agent/1","proposed_by_actor_kind":"agent","proposal_head_sha":"aaaa"}`),
		}
	}
	headIsA := func(ctx context.Context, read audit.ChainReader) error {
		es, err := read.ListForRunByCategory(ctx, runID, "pull_request_opened")
		if err != nil {
			return err
		}
		if len(es) != 1 {
			return errors.New("head not recorded")
		}
		return nil
	}
	e, err := g.AppendChainedGuarded(ctx, waive("a"), headIsA)
	if err != nil {
		t.Fatalf("guarded concern_waived: %v", err)
	}
	var n int
	var class string
	var src int64
	if err := pool.QueryRow(ctx, `SELECT count(*), coalesce(max(decision_class),''), coalesce(max(source_sequence),0) FROM decision_index WHERE run_id = $1`, runID).Scan(&n, &class, &src); err != nil {
		t.Fatal(err)
	}
	if n != 1 || class != "concern_waive" || src != e.Sequence {
		t.Fatalf("decision_index for the run: %d rows, class %q, source_sequence %d; want exactly 1 concern_waive row for entry %d", n, class, src, e.Sequence)
	}

	refused := errors.New("proposal no longer live")
	if _, err := g.AppendChainedGuarded(ctx, waive("b"), func(context.Context, audit.ChainReader) error { return refused }); !errors.Is(err, refused) {
		t.Fatalf("refusing guard: err = %v, want the guard's refusal", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM decision_index WHERE run_id = $1`, runID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("decision_index rows after a refused guarded append = %d, want still 1", n)
	}
	var waived int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_entries WHERE run_id = $1 AND category = 'concern_waived'`, runID).Scan(&waived); err != nil {
		t.Fatal(err)
	}
	if waived != 1 {
		t.Fatalf("committed concern_waived rows = %d, want 1 (the refused append wrote nothing)", waived)
	}
}

// TestNewAuditRepository_IndexesDecisionsEndToEnd drives the wired repository
// against a real migrated database: a decision-bearing append made through the
// value runServe installs lands a decision_index row, and a non-decision append
// does not — so a wiring that constructed the decorator over the wrong pool, or
// not at all, fails here rather than only in the package's own tests.
func TestNewAuditRepository_IndexesDecisionsEndToEnd(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	repo, err := newAuditRepository(pool, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newAuditRepository: %v", err)
	}
	runID, stageID := uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		VALUES ($1, 'acme/widgets', 'feature_change', 'sha', 'cli', 'pending', 'local')`, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO stages (id, run_id, sequence, stage_type, executor_kind, executor_ref, state)
		VALUES ($1, $2, 0, 'plan', 'agent', 'claude-code', 'pending')`, stageID, runID); err != nil {
		t.Fatal(err)
	}
	for _, cat := range []string{"run_started", "approval_submitted"} {
		if _, err := repo.AppendChained(ctx, audit.ChainAppendParams{
			RunID: runID, StageID: &stageID, Timestamp: time.Now().UTC(),
			Category: cat, Payload: json.RawMessage(`{"decision":"approve"}`),
		}); err != nil {
			t.Fatalf("append %s: %v", cat, err)
		}
	}
	var n int
	var class string
	if err := pool.QueryRow(ctx, `SELECT count(*), max(decision_class) FROM decision_index WHERE run_id = $1`, runID).Scan(&n, &class); err != nil {
		t.Fatal(err)
	}
	if n != 1 || class != "plan_approval" {
		t.Fatalf("decision_index for the run: %d rows, class %q; want exactly 1 plan_approval row", n, class)
	}
}

// TestServe_BootsWithNilRunRepo pins that the nil-RunRepo branch of the #2672
// boot check stays inert: a database-less runServe leaves cfg.RunRepo nil and
// must NOT emit "run repository wiring refused startup". The bootstrapAbortFlag
// carries startup past the boot check (which precedes server.New) to a
// deliberately-invalid --review-resolution, so reaching exitFailure without the
// refusal log proves the nil branch did not fire.
func TestServe_BootsWithNilRunRepo(t *testing.T) {
	code, log := serveWithProfile(t, bootstrapAbortFlag)
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d (aborts at the invalid --review-resolution, AFTER the boot check); log:\n%s", code, exitFailure, log)
	}
	if strings.Contains(log, "run repository wiring refused startup") {
		t.Errorf("a DB-less boot (nil RunRepo) must not emit the wiring-refusal log:\n%s", log)
	}
}

// TestResolveImplementModelConfig covers the implement-model deployment config
// resolution (#1013): the default model env/flag and the per-adapter
// allowed-model policy parse, plus the empty/fail-open default.
func TestResolveImplementModelConfig(t *testing.T) {
	t.Run("unset yields empty default and fail-open policy", func(t *testing.T) {
		t.Setenv("FISHHAWKD_IMPLEMENT_MODEL_DEFAULT", "")
		t.Setenv("FISHHAWKD_IMPLEMENT_ALLOWED_MODELS", "")
		deflt, policy := resolveImplementModelConfig(t, nil)
		if deflt != "" {
			t.Errorf("default = %q, want empty", deflt)
		}
		if !policy.IsAllowed("claudecode", "anything") {
			t.Error("empty policy must fail open")
		}
	})
	t.Run("env values parse into default and policy", func(t *testing.T) {
		t.Setenv("FISHHAWKD_IMPLEMENT_MODEL_DEFAULT", "claude-sonnet-4-6")
		t.Setenv("FISHHAWKD_IMPLEMENT_ALLOWED_MODELS", "claudecode=claude-opus-4-8;codex=gpt-5.5")
		deflt, policy := resolveImplementModelConfig(t, nil)
		if deflt != "claude-sonnet-4-6" {
			t.Errorf("default = %q, want claude-sonnet-4-6", deflt)
		}
		if !policy.IsAllowed("claudecode", "claude-opus-4-8") {
			t.Error("claudecode opus should be allowed")
		}
		if policy.IsAllowed("claudecode", "gpt-5.5") {
			t.Error("claudecode should reject a codex-only model")
		}
		if !policy.IsAllowed("codex", "gpt-5.5") {
			t.Error("codex gpt-5.5 should be allowed")
		}
	})
	t.Run("flag arg wins over env for the default", func(t *testing.T) {
		t.Setenv("FISHHAWKD_IMPLEMENT_MODEL_DEFAULT", "claude-sonnet-4-6")
		deflt, _ := resolveImplementModelConfig(t, []string{"--implement-model-default", "claude-opus-4-8"})
		if deflt != "claude-opus-4-8" {
			t.Errorf("default = %q, want claude-opus-4-8 (flag wins)", deflt)
		}
	})
}

// TestPlanReviewerSet_CodexReasoningEffort covers the #1493 per-reviewer
// reasoning-effort ladder applied deployment-side: the spec value wins over the
// FISHHAWKD_CODEX_REASONING_EFFORT default; an empty spec value falls back to
// the env default; both empty carries no override; and For("codex", ...) routes
// the resolved value into a constructed codex reviewer.
func TestPlanReviewerSet_CodexReasoningEffort(t *testing.T) {
	t.Run("spec value overrides the deployment default", func(t *testing.T) {
		set := &planReviewerSet{opts: planReviewerOptions{codexEffort: "low"}}
		if got := set.resolveCodexEffort("high"); got != "high" {
			t.Errorf("resolveCodexEffort = %q, want high (spec overrides env default)", got)
		}
	})
	t.Run("empty spec value falls back to the deployment default", func(t *testing.T) {
		set := &planReviewerSet{opts: planReviewerOptions{codexEffort: "medium"}}
		if got := set.resolveCodexEffort(""); got != "medium" {
			t.Errorf("resolveCodexEffort = %q, want medium (env default is the lowest rung)", got)
		}
	})
	t.Run("both empty carries no override", func(t *testing.T) {
		set := &planReviewerSet{opts: planReviewerOptions{codexEffort: ""}}
		if got := set.resolveCodexEffort(""); got != "" {
			t.Errorf("resolveCodexEffort = %q, want empty (host config inherited)", got)
		}
	})
	t.Run("For codex constructs a reviewer with the resolved effort", func(t *testing.T) {
		// lookPath is stubbed to resolve: this subtest is about the
		// reasoning-effort ladder, not the #3583 PATH precondition, and the
		// host running the suite need not have the `codex` CLI installed.
		set := &planReviewerSet{opts: planReviewerOptions{
			enableCodexReviewer: true,
			codexModel:          "gpt-5.5",
			codexEffort:         "low",
		}, lookPath: resolvingLookPath}
		reviewer, err := set.For("codex", "", "high")
		if err != nil {
			t.Fatalf("For(codex): %v", err)
		}
		if reviewer == nil {
			t.Fatal("For(codex) returned a nil reviewer")
		}
	})
}

// TestPlanReviewerSet_ClaudeCodeReasoningEffort pins the claudecode reviewer
// effort routing (E28.5 / #3896): For("claudecode", m, e) constructs a reviewer
// carrying the spec effort verbatim, and an absent spec effort carries EMPTY
// even when the codex deployment default (FISHHAWKD_CODEX_REASONING_EFFORT) is
// set — that default is codex-scoped and must not fall through to claude.
// Default() (the bare count form) carries empty too.
func TestPlanReviewerSet_ClaudeCodeReasoningEffort(t *testing.T) {
	newSet := func() *planReviewerSet {
		return &planReviewerSet{opts: planReviewerOptions{
			enableLocalClaudeReviewer: true,
			localClaudeModel:          "claude-sonnet-4-6",
			codexEffort:               "low",
		}, lookPath: resolvingLookPath}
	}
	effortOf := func(t *testing.T, rv server.PlanReviewer) string {
		t.Helper()
		cc, ok := rv.(*claudecode.Reviewer)
		if !ok {
			t.Fatalf("reviewer = %T, want *claudecode.Reviewer", rv)
		}
		return cc.ReasoningEffort()
	}

	t.Run("spec effort reaches the reviewer verbatim", func(t *testing.T) {
		rv, err := newSet().For("claudecode", "claude-sonnet-4-6", "xhigh")
		if err != nil {
			t.Fatalf("For(claudecode): %v", err)
		}
		if got := effortOf(t, rv); got != "xhigh" {
			t.Errorf("claudecode reviewer effort = %q, want xhigh (spec value)", got)
		}
	})
	t.Run("absent spec effort does not fall through to the codex env default", func(t *testing.T) {
		rv, err := newSet().For("claudecode", "claude-sonnet-4-6")
		if err != nil {
			t.Fatalf("For(claudecode): %v", err)
		}
		if got := effortOf(t, rv); got != "" {
			t.Errorf("claudecode reviewer effort = %q, want empty (codexEffort=low must stay codex-scoped)", got)
		}
	})
	t.Run("Default carries no effort", func(t *testing.T) {
		if got := effortOf(t, newSet().Default()); got != "" {
			t.Errorf("Default() claudecode reviewer effort = %q, want empty", got)
		}
	})
}

// TestResolveMaxParallelChildren covers the FISHHAWKD_MAX_PARALLEL_CHILDREN
// resolution branches: the default applies when unset, the env value wins
// over the default, an explicit env 0 is honored as the unlimited semantic
// (not coerced), and a flag arg wins over the env.
func TestResolveMaxParallelChildren(t *testing.T) {
	const key = "FISHHAWKD_MAX_PARALLEL_CHILDREN"

	t.Run("unset resolves to default 0 (unlimited)", func(t *testing.T) {
		t.Setenv(key, "")
		if got := resolveMaxParallelChildren(t, nil); got != 0 {
			t.Errorf("got %d, want 0 (default unlimited)", got)
		}
	})

	t.Run("env value wins over default", func(t *testing.T) {
		t.Setenv(key, "4")
		if got := resolveMaxParallelChildren(t, nil); got != 4 {
			t.Errorf("got %d, want 4 (env over default)", got)
		}
	})

	t.Run("explicit env 0 is honored as unlimited", func(t *testing.T) {
		t.Setenv(key, "0")
		if got := resolveMaxParallelChildren(t, nil); got != 0 {
			t.Errorf("got %d, want 0 (explicit 0 must reach the cap as unlimited, not be coerced)", got)
		}
	})

	t.Run("flag arg wins over env", func(t *testing.T) {
		t.Setenv(key, "4")
		if got := resolveMaxParallelChildren(t, []string{"--max-parallel-children", "7"}); got != 7 {
			t.Errorf("got %d, want 7 (explicit flag over env)", got)
		}
	})
}

// TestEnvOrInt_MaxParallelChildren pins the FISHHAWKD_MAX_PARALLEL_CHILDREN
// env name the flag default resolves through envOrInt, so the env name can't
// silently drift from the flag wiring in runServe. Mirrors the explicit-0
// discipline of the plan-review-max-retries test: an env "0" must reach the
// setter as 0 (unlimited), not be treated as empty.
func TestEnvOrInt_MaxParallelChildren(t *testing.T) {
	const key = "FISHHAWKD_MAX_PARALLEL_CHILDREN"
	t.Run("unset returns default 0", func(t *testing.T) {
		t.Setenv(key, "")
		if got := envOrInt(key, 0); got != 0 {
			t.Errorf("got %d, want 0", got)
		}
	})
	t.Run("explicit 0 resolves to 0", func(t *testing.T) {
		t.Setenv(key, "0")
		if got := envOrInt(key, 0); got != 0 {
			t.Errorf("got %d, want 0 (explicit 0 is the unlimited sentinel, not empty)", got)
		}
	})
	t.Run("positive value resolves verbatim", func(t *testing.T) {
		t.Setenv(key, "5")
		if got := envOrInt(key, 0); got != 5 {
			t.Errorf("got %d, want 5", got)
		}
	})
}

// TestNewStageOrchestrator_WiresDriveEngine pins the construction-site
// wiring (E24.3 / #1143): the orchestrator runServe builds must carry a
// non-nil Drive engine, so the RuleChildrenDispatch run_auto_advanced
// trail for concurrent decomposed-child dispatch can't be silently
// dropped behind the orchestrator-fake behavioral tests.
func TestNewStageOrchestrator_WiresDriveEngine(t *testing.T) {
	o := newStageOrchestrator(server.Config{}, slog.Default())
	if o == nil {
		t.Fatal("newStageOrchestrator returned nil")
	}
	if o.Drive == nil {
		t.Error("orchestrator Drive engine is nil; the RuleChildrenDispatch trail would be dropped")
	}
}

// TestNewStageOrchestrator_ThreadsExternalURL pins the cross-layer wiring
// (#1774, binding condition 2): newStageOrchestrator must thread
// cfg.ExternalURL into the Orchestrator's ExternalURL field so the consolidated
// PR body's audit-log footer renders the operator-facing base URL rather than a
// relative path. A regression here silently degrades every decomposed-parent PR
// footer to a relative URL.
func TestNewStageOrchestrator_ThreadsExternalURL(t *testing.T) {
	const want = "https://app.fishhawk.test"
	o := newStageOrchestrator(server.Config{ExternalURL: want}, slog.Default())
	if o == nil {
		t.Fatal("newStageOrchestrator returned nil")
	}
	if o.ExternalURL != want {
		t.Errorf("orchestrator ExternalURL = %q, want %q (cfg.ExternalURL not threaded)", o.ExternalURL, want)
	}
}

// TestNewStageOrchestrator_WiresDefaultBranch pins the construction-site
// wiring (#4660): newStageOrchestrator threads cfg.DefaultBranch into the
// orchestrator as the SAME instance, so the orchestrator's base reads share the
// server's resolver cache.
//
// COUNTERFACTUAL (CF-A9): delete `DefaultBranch: cfg.DefaultBranch` from
// newStageOrchestrator → the orchestrator's DefaultBranch is nil → RED.
func TestNewStageOrchestrator_WiresDefaultBranch(t *testing.T) {
	src := defaultbranch.New(nil)
	o := newStageOrchestrator(server.Config{DefaultBranch: src}, slog.Default())
	if got, ok := o.DefaultBranch.(*defaultbranch.Resolver); !ok || got != src {
		t.Fatalf("orchestrator DefaultBranch = %#v, want the cfg.DefaultBranch instance %p", o.DefaultBranch, src)
	}
}

// TestDefaultBranchSource pins the production Source (#4660): a nil GitHub
// client yields an UNTYPED nil interface (a typed-nil *Resolver would read as
// configured), and a real client yields exactly gh.DefaultBranches() — the
// resolver ListRulesetRequiredChecks also reads through, so the ruleset read,
// the server and the orchestrator share ONE cache.
//
// COUNTERFACTUAL (CF-A9): make defaultBranchSource return nil for a non-nil
// client → RED.
func TestDefaultBranchSource(t *testing.T) {
	if src := defaultBranchSource(nil); src != nil {
		t.Fatalf("defaultBranchSource(nil) = %#v, want an untyped nil interface", src)
	}
	gh := &githubclient.Client{}
	got, ok := defaultBranchSource(gh).(*defaultbranch.Resolver)
	if !ok || got == nil || got != gh.DefaultBranches() {
		t.Fatalf("defaultBranchSource(gh) = %#v, want gh.DefaultBranches() %p", got, gh.DefaultBranches())
	}
}

// TestWireDefaultBranch_SharesOneResolver (approval condition C1): the
// function runServe calls sets cfg.DefaultBranch from cfg.GitHub, and the
// orchestrator built from that cfg holds the SAME instance.
//
// COUNTERFACTUAL: delete the assignment in wireDefaultBranch → cfg.DefaultBranch
// stays nil → RED.
func TestWireDefaultBranch_SharesOneResolver(t *testing.T) {
	gh := &githubclient.Client{}
	cfg := server.Config{GitHub: gh}
	wireDefaultBranch(&cfg)
	want := gh.DefaultBranches()
	if got, ok := cfg.DefaultBranch.(*defaultbranch.Resolver); !ok || got != want {
		t.Fatalf("cfg.DefaultBranch = %#v, want gh.DefaultBranches() %p", cfg.DefaultBranch, want)
	}
	o := newStageOrchestrator(cfg, slog.Default())
	if got, ok := o.DefaultBranch.(*defaultbranch.Resolver); !ok || got != want {
		t.Fatalf("orchestrator DefaultBranch = %#v, want the same instance %p", o.DefaultBranch, want)
	}

	none := server.Config{}
	wireDefaultBranch(&none)
	if none.DefaultBranch != nil {
		t.Fatalf("cfg.DefaultBranch without a GitHub client = %#v, want nil", none.DefaultBranch)
	}
}

// TestServeGo_WiresDefaultBranchBeforeOrchestrator (approval condition C1)
// pins runServe's ACTUAL configuration path: its parsed body calls
// `wireDefaultBranch(&cfg)` after the LAST `cfg.GitHub = …` assignment (both
// the App and the dev-stub branches) and before `newStageOrchestrator(cfg, …)`,
// so the server and the orchestrator runServe builds share the GitHub client's
// resolver. It walks the AST, so a comment naming the call cannot satisfy it.
//
// COUNTERFACTUAL: delete the `wireDefaultBranch(&cfg)` call from runServe →
// RED (no call found).
func TestServeGo_WiresDefaultBranchBeforeOrchestrator(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "serve.go", nil, 0)
	if err != nil {
		t.Fatalf("parse serve.go: %v", err)
	}
	var fn *ast.FuncDecl
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "runServe" {
			fn = fd
			break
		}
	}
	if fn == nil || fn.Body == nil {
		t.Fatal("serve.go has no runServe function body to inspect")
	}
	var wirePos, orchPos, lastGitHubAssign token.Pos
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			id, ok := n.Fun.(*ast.Ident)
			if !ok {
				return true
			}
			switch id.Name {
			case "wireDefaultBranch":
				if len(n.Args) == 1 {
					if u, ok := n.Args[0].(*ast.UnaryExpr); ok && u.Op == token.AND {
						if x, ok := u.X.(*ast.Ident); ok && x.Name == "cfg" && wirePos == token.NoPos {
							wirePos = n.Pos()
						}
					}
				}
			case "newStageOrchestrator":
				if orchPos == token.NoPos {
					orchPos = n.Pos()
				}
			}
		case *ast.AssignStmt:
			for _, lhs := range n.Lhs {
				if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "GitHub" {
					if x, ok := sel.X.(*ast.Ident); ok && x.Name == "cfg" && n.Pos() > lastGitHubAssign {
						lastGitHubAssign = n.Pos()
					}
				}
			}
		}
		return true
	})
	if wirePos == token.NoPos {
		t.Fatal("runServe never calls wireDefaultBranch(&cfg); cfg.DefaultBranch would stay nil and every server-side base read would refuse resolver_unconfigured")
	}
	if orchPos == token.NoPos || lastGitHubAssign == token.NoPos {
		t.Fatalf("runServe anchors missing: newStageOrchestrator at %v, last cfg.GitHub assignment at %v", orchPos, lastGitHubAssign)
	}
	if wirePos < lastGitHubAssign || wirePos > orchPos {
		t.Fatalf("wireDefaultBranch(&cfg) at %v must sit after the last cfg.GitHub assignment (%v) and before newStageOrchestrator (%v)", wirePos, lastGitHubAssign, orchPos)
	}
}

// TestNewChildCompletionSweeper_WiresDispatchBackstop pins the
// construction-site wiring (E24.3 / #1143): the sweeper runServe builds
// must carry a non-nil Dispatch backstop (the childCompletionAdvancer
// adapter), so the fail-closed concurrent-dispatch top-up can't be
// silently omitted. Advance + Integrate are asserted alongside so the
// extraction can't regress the pre-existing wiring either, and WaveIntegrate
// (#2363) is asserted for the same reason the Dispatch assertion exists: the
// between-wave fan-in is injected directly by every behavioral test, so an
// unwired adapter here would leave a real deployment never integrating at a
// wave boundary while the sweeper tests stayed green.
func TestNewChildCompletionSweeper_WiresDispatchBackstop(t *testing.T) {
	sw := newChildCompletionSweeper(server.Config{}, slog.Default(), time.Minute)
	if sw == nil {
		t.Fatal("newChildCompletionSweeper returned nil")
	}
	if sw.Dispatch == nil {
		t.Error("sweeper Dispatch backstop is nil; the fail-closed dispatch top-up would be omitted")
	}
	if sw.Advance == nil {
		t.Error("sweeper Advance adapter is nil")
	}
	if sw.Integrate == nil {
		t.Error("sweeper Integrate adapter is nil")
	}
	if sw.WaveIntegrate == nil {
		t.Error("sweeper WaveIntegrate is nil; a dependent wave would never be integrated between waves (#2363)")
	}
	if sw.SettleLock == nil {
		t.Error("sweeper SettleLock is nil; the sweeper would settle a decomposed parent outside the per-parent fan-in settle lock the event-driven settle and /consolidate share (#4610)")
	}
}

// TestChildCompletionAdvancer_LockFanInSettle_NilOrchestrator pins the
// adapter's nil-safe posture (#4610): a nil-orchestrator adapter returns a
// callable no-op unlock rather than panicking, and a wired one delegates to the
// orchestrator's real per-parent lock (a second acquisition blocks until the
// first unlock).
func TestChildCompletionAdvancer_LockFanInSettle_NilOrchestrator(t *testing.T) {
	unlock := childCompletionAdvancer{}.LockFanInSettle(uuid.New())
	if unlock == nil {
		t.Fatal("nil-orchestrator LockFanInSettle returned a nil unlock")
	}
	unlock()

	parent := uuid.New()
	a := childCompletionAdvancer{o: &orchestrator.Orchestrator{}}
	first := a.LockFanInSettle(parent)
	acquired := make(chan func(), 1)
	go func() { acquired <- a.LockFanInSettle(parent) }()
	select {
	case <-acquired:
		t.Fatal("second LockFanInSettle for the same parent acquired while the first was held; the adapter does not delegate to the orchestrator's lock")
	case <-time.After(50 * time.Millisecond):
	}
	first()
	select {
	case second := <-acquired:
		second()
	case <-time.After(5 * time.Second):
		t.Fatal("second LockFanInSettle did not acquire after the first unlock")
	}
}

// TestCampaignDriverStartDecision is the binding-condition serve-level test
// (E25.5 / #1444): the fail-closed switch does NOT construct/start the ticker
// when the flag is false, and skips with a reason when a required dependency
// is unwired. Each branch of campaignDriverStartDecision is asserted (mode a:
// DISABLED in serve.go).
func TestCampaignDriverStartDecision(t *testing.T) {
	wired := server.Config{
		CampaignRepo: campaign.BaseFake{},
		RunRepo:      runpkg.BaseFake{},
		AuditRepo:    audit.BaseFake{},
		GitHub:       &githubclient.Client{},
	}

	// (a) DISABLED: the flag is false → the ticker is NOT started and there is
	// no warn reason (a flag-off skip is silent, not a misconfiguration).
	if start, reason := campaignDriverStartDecision(false, wired); start || reason != "" {
		t.Fatalf("flag-off: start=%v reason=%q; want false + empty (ticker must NOT be constructed/started)", start, reason)
	}

	// Enabled + fully wired → started, no reason.
	if start, reason := campaignDriverStartDecision(true, wired); !start || reason != "" {
		t.Fatalf("wired: start=%v reason=%q; want true + empty", start, reason)
	}

	// Enabled but a required repo missing → fail-closed skip with a reason.
	missingRepo := wired
	missingRepo.CampaignRepo = nil
	if start, reason := campaignDriverStartDecision(true, missingRepo); start || reason == "" {
		t.Fatalf("missing campaign repo: start=%v reason=%q; want false + a reason", start, reason)
	}

	// Enabled but the GitHub client is missing → fail-closed skip (the
	// run-starter needs it to resolve the workflow spec the campaign lacks).
	missingGitHub := wired
	missingGitHub.GitHub = nil
	if start, reason := campaignDriverStartDecision(true, missingGitHub); start || reason == "" {
		t.Fatalf("missing github: start=%v reason=%q; want false + a reason", start, reason)
	}
}

// TestNewCampaignDriver_WiresDependencies asserts the constructor binds every
// required dependency (a nil Starter/Audit would make Run() refuse to start).
func TestNewCampaignDriver_WiresDependencies(t *testing.T) {
	cfg := server.Config{
		Addr:         "127.0.0.1:0",
		CampaignRepo: campaign.BaseFake{},
		RunRepo:      runpkg.BaseFake{},
		AuditRepo:    audit.BaseFake{},
		GitHub:       &githubclient.Client{},
	}
	srv := server.New(cfg)
	notifier := issuecomment.New(issuecomment.Deps{
		GitHub:      cfg.GitHub,
		Runs:        cfg.RunRepo,
		Audit:       cfg.AuditRepo,
		ExternalURL: "https://app.fishhawk.test",
	})
	tk := newCampaignDriver(cfg, srv, slog.Default(), notifier, time.Minute, "feature_change", "", "")
	if tk == nil {
		t.Fatal("newCampaignDriver returned nil")
	}
	if tk.Campaigns == nil || tk.Runs == nil || tk.Starter == nil || tk.Audit == nil {
		t.Fatalf("ticker has a nil required dependency: %+v", tk)
	}
	if tk.Interval != time.Minute {
		t.Errorf("interval = %v, want 1m", tk.Interval)
	}
	// E25.6: with the GitHub client wired the constructor binds a live
	// GateActor so the driver auto-acts on each run gate.
	if tk.GateActor == nil {
		t.Error("ticker GateActor is nil despite a configured GitHub client; auto-drive would never run")
	}
	// E25.7: a concrete notifier is bound as the page seam so the Paged branch
	// fires the human page.
	if tk.Notifier == nil {
		t.Error("ticker Notifier is nil despite a configured notifier; the Paged branch would never page")
	}
}

// TestNewCampaignDriver_NilNotifier_ObserveOnly guards the typed-nil trap: a nil
// *issuecomment.Notifier (the unconfigured-deps case) must leave the seam a true
// nil interface so the driver's Paged branch takes the observe-only path rather
// than calling a nil pointer.
func TestNewCampaignDriver_NilNotifier_ObserveOnly(t *testing.T) {
	cfg := server.Config{
		Addr:         "127.0.0.1:0",
		CampaignRepo: campaign.BaseFake{},
		RunRepo:      runpkg.BaseFake{},
		AuditRepo:    audit.BaseFake{},
		GitHub:       &githubclient.Client{},
	}
	srv := server.New(cfg)
	tk := newCampaignDriver(cfg, srv, slog.Default(), nil, time.Minute, "feature_change", "", "")
	if tk.Notifier != nil {
		t.Errorf("ticker Notifier = %#v, want a true nil interface (observe-only)", tk.Notifier)
	}
}

// TestCampaignOperatorIdentity asserts the in-process actor identity carries
// the operator-agent attribution, the gate-action write scopes, and a non-empty
// TokenID (scope-acceptance parity — the handler scope check must apply rather
// than the cookie-session bypass). E25.6 / ADR-047 slice 3.
func TestCampaignOperatorIdentity(t *testing.T) {
	id := campaignOperatorIdentity()
	if id.Subject != operatorrole.CampaignActorSubject {
		t.Errorf("Subject = %q, want %q", id.Subject, operatorrole.CampaignActorSubject)
	}
	if id.TokenID == "" {
		t.Error("TokenID is empty; the handler scope check would be bypassed (cookie-session path) instead of enforced")
	}
	want := operatorrole.CampaignActorScopes()
	if len(id.Scopes) != len(want) {
		t.Fatalf("Scopes = %v, want %v", id.Scopes, want)
	}
	have := map[string]bool{}
	for _, s := range id.Scopes {
		have[s] = true
	}
	for _, s := range want {
		if !have[s] {
			t.Errorf("Scopes missing %q (have %v)", s, id.Scopes)
		}
	}
}

// TestNewCampaignGateActor covers the serve-wiring construction AND the
// fail-closed observe-only path (E25.6 / ADR-047 slice 3): a configured GitHub
// client yields a live actor binding the campaign identity + GitHub merger; an
// unconfigured client returns nil so the driver runs observe-only.
func TestNewCampaignGateActor(t *testing.T) {
	srv := server.New(server.Config{Addr: "127.0.0.1:0"})

	// Configured: GitHub client present → a non-nil actor binding the campaign
	// identity and a GitHubMerger.
	actor := newCampaignGateActor(server.Config{GitHub: &githubclient.Client{}}, srv, slog.Default())
	if actor == nil {
		t.Fatal("newCampaignGateActor returned nil with a configured GitHub client; auto-drive would never run")
	}
	cga, ok := actor.(campaignGateActor)
	if !ok {
		t.Fatalf("actor concrete = %T, want campaignGateActor", actor)
	}
	if cga.id.Subject != operatorrole.CampaignActorSubject {
		t.Errorf("actor identity subject = %q, want %q", cga.id.Subject, operatorrole.CampaignActorSubject)
	}
	if cga.merger == nil {
		t.Error("actor GitHubMerger is nil; a delegated may_merge could not be honoured")
	}
	// The merger is the forge-resolved server.ForgeMerger (E45.47 / #3464)
	// wrapping the githubAutoMerger leaf, not the bare leaf.
	fm, ok := cga.merger.(server.ForgeMerger)
	if !ok {
		t.Fatalf("actor merger = %T, want server.ForgeMerger", cga.merger)
	}
	if _, ok := fm.GitHub.(githubAutoMerger); !ok {
		t.Errorf("ForgeMerger github leaf = %T, want githubAutoMerger", fm.GitHub)
	}

	// Fail-closed: no GitHub client → nil actor (the driver runs observe-only).
	if got := newCampaignGateActor(server.Config{GitHub: nil}, srv, slog.Default()); got != nil {
		t.Errorf("newCampaignGateActor(nil GitHub) = %T, want nil (observe-only fail-closed)", got)
	}
}

// TestCampaignGateActor_DelegatesToDriveCampaignRunGate pins the E88.4 / #4528
// wiring: the adapter's outcome and error presence equal
// Server.DriveCampaignRunGate's for the same run, for both the base and the
// campaign-aware seam, so the translation lives only in the server.
func TestCampaignGateActor_DelegatesToDriveCampaignRunGate(t *testing.T) {
	srv := server.New(server.Config{Addr: "127.0.0.1:0"})
	actor := campaignGateActor{srv: srv, id: campaignOperatorIdentity(), merger: newForgeMerger(nil)}
	runRow := &runpkg.Run{ID: uuid.New(), State: runpkg.StateRunning}
	override := []byte(`{"may_retry":"infra_flake"}`)
	ctx := context.Background()

	want, wantErr := srv.DriveCampaignRunGate(ctx, runRow, actor.id, actor.merger, override)
	got, gotErr := actor.DriveRunGateWithCampaign(ctx, runRow, override)
	if !reflect.DeepEqual(got, want) || (gotErr == nil) != (wantErr == nil) {
		t.Fatalf("adapter = (%+v, %v), want DriveCampaignRunGate's (%+v, %v)", got, gotErr, want, wantErr)
	}
	if got.Note == "" {
		t.Fatal("adapter outcome note is empty; the outcome was not translated")
	}

	wantBase, wantBaseErr := srv.DriveCampaignRunGate(ctx, runRow, actor.id, actor.merger, nil)
	gotBase, gotBaseErr := actor.DriveRunGate(ctx, runRow)
	if !reflect.DeepEqual(gotBase, wantBase) || (gotBaseErr == nil) != (wantBaseErr == nil) {
		t.Fatalf("base adapter = (%+v, %v), want (%+v, %v)", gotBase, gotBaseErr, wantBase, wantBaseErr)
	}
	var _ campaigndriver.CampaignGateActor = actor
}

// TestNewForgeMerger_NilGitHub_LeavesGitHubSeamNil pins the typed-nil trap
// (E45.47 / #3464): with no GitHub client the ForgeMerger's github leaf must be
// a NIL INTERFACE, not a githubAutoMerger wrapping a nil client (a non-nil
// interface that would panic on a github-family merge). A github-family merge
// through it must error, not panic.
func TestNewForgeMerger_NilGitHub_LeavesGitHubSeamNil(t *testing.T) {
	m := newForgeMerger(nil)
	fm, ok := m.(server.ForgeMerger)
	if !ok {
		t.Fatalf("newForgeMerger(nil) = %T, want server.ForgeMerger", m)
	}
	if fm.GitHub != nil {
		t.Errorf("ForgeMerger.GitHub = %v (%T), want a nil interface", fm.GitHub, fm.GitHub)
	}
	err := m.MergePullRequest(context.Background(), &runpkg.Run{ID: uuid.New()}, "")
	if err == nil {
		t.Error("MergePullRequest(github family, nil leaf) = nil, want an error (no panic)")
	}
}

// TestNewForgeMerger_WithGitHub_WrapsAutoMerger asserts a configured client is
// carried as the githubAutoMerger leaf of the ForgeMerger.
func TestNewForgeMerger_WithGitHub_WrapsAutoMerger(t *testing.T) {
	gh := &githubclient.Client{}
	fm, ok := newForgeMerger(gh).(server.ForgeMerger)
	if !ok {
		t.Fatalf("newForgeMerger(gh) not a server.ForgeMerger")
	}
	leaf, ok := fm.GitHub.(githubAutoMerger)
	if !ok {
		t.Fatalf("github leaf = %T, want githubAutoMerger", fm.GitHub)
	}
	if leaf.gh != gh {
		t.Error("githubAutoMerger.gh does not carry the configured client")
	}
}

// TestMergeReconcilerForgeAvailable pins the merge-reconciler startup gate: the
// ticker starts when EITHER a GitHub client or a GitLab forge is configured.
func TestMergeReconcilerForgeAvailable(t *testing.T) {
	gh := &githubclient.Client{}
	gl := &forgegitlab.Forge{}
	cases := []struct {
		name string
		gh   *githubclient.Client
		gl   *forgegitlab.Forge
		want bool
	}{
		{"neither", nil, nil, false},
		{"github only", gh, nil, true},
		{"gitlab only", nil, gl, true},
		{"both", gh, gl, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mergeReconcilerForgeAvailable(tc.gh, tc.gl); got != tc.want {
				t.Errorf("mergeReconcilerForgeAvailable = %v, want %v", got, tc.want)
			}
		})
	}
}

// stubGitHubMerger is a minimal server.GitHubMerger used only to stand in for
// an "already bound" GateMerger in TestBindGitLabOnlyGateMerger's table — its
// identity (distinct from nil and from newForgeMerger's server.ForgeMerger)
// is what the "current already set" rows need to prove the helper leaves an
// existing binding untouched.
type stubGitHubMerger struct{}

func (stubGitHubMerger) MergePullRequest(context.Context, *runpkg.Run, string) error { return nil }

// TestBindGitLabOnlyGateMerger pins bindGitLabOnlyGateMerger's four-row
// decision table (E45.47 / #3464, binding approval condition 2): it binds the
// GitLab-only fallback merger (a nil-github-leaf server.ForgeMerger) iff no
// GateMerger is bound yet AND a GitLab forge is configured, and never
// overwrites an existing binding.
func TestBindGitLabOnlyGateMerger(t *testing.T) {
	gl := &forgegitlab.Forge{}
	existing := stubGitHubMerger{}
	cases := []struct {
		name        string
		current     server.GitHubMerger
		gl          *forgegitlab.Forge
		wantBound   bool
		wantNilLeaf bool // only checked when wantBound
	}{
		{"neither", nil, nil, false, false},
		{"gitlab-only", nil, gl, true, true},
		{"existing+gitlab", existing, gl, false, false},
		{"existing-only", existing, nil, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			merger, bound := bindGitLabOnlyGateMerger(tc.current, tc.gl)
			if bound != tc.wantBound {
				t.Fatalf("bound = %v, want %v", bound, tc.wantBound)
			}
			if !tc.wantBound {
				if merger != nil {
					t.Errorf("merger = %v, want nil when not bound", merger)
				}
				return
			}
			fm, ok := merger.(server.ForgeMerger)
			if !ok {
				t.Fatalf("merger = %T, want server.ForgeMerger", merger)
			}
			if tc.wantNilLeaf && fm.GitHub != nil {
				t.Errorf("ForgeMerger.GitHub = %v (%T), want a nil interface (github family must fail closed, not panic)", fm.GitHub, fm.GitHub)
			}
		})
	}
}

// TestMergeReconcilerPollSources pins mergeReconcilerPollSources's two poll
// sources (E45.47 / #3464, binding approval condition 2). PRGetter must be a
// nil INTERFACE (not a typed-nil *githubclient.Client) when gh is nil — the
// pre-#3464 typed-nil trap that made a GitLab-only deployment's github-family
// resolvePoll panic instead of skip. The resolver always resolves via the
// process forge registry.
func TestMergeReconcilerPollSources(t *testing.T) {
	t.Run("nil client leaves PRGetter a nil interface", func(t *testing.T) {
		prGetter, _ := mergeReconcilerPollSources(nil)
		if prGetter != nil {
			t.Errorf("PRGetter = %v, want nil interface (not a typed-nil *githubclient.Client)", prGetter)
		}
	})

	t.Run("non-nil client is carried through", func(t *testing.T) {
		gh := &githubclient.Client{}
		prGetter, _ := mergeReconcilerPollSources(gh)
		if prGetter != mergereconciler.PRGetter(gh) {
			t.Errorf("PRGetter = %v, want the configured client", prGetter)
		}
	})

	t.Run("resolver resolves via the process registry", func(t *testing.T) {
		snap := forge.SnapshotRegistry()
		t.Cleanup(func() { forge.RestoreRegistry(snap) })
		fake := &fakeMergeForgeReconcilerTest{name: "gitlab"}
		forge.Register(fake)

		_, resolver := mergeReconcilerPollSources(nil)
		f, err := resolver("gitlab")
		if err != nil || f != forge.Forge(fake) {
			t.Fatalf("resolver(gitlab) = (%v, %v), want the registered fake and no error", f, err)
		}

		_, err = resolver("unknown-forge")
		var unknown *forge.UnknownForgeError
		if !errors.As(err, &unknown) {
			t.Fatalf("resolver(unknown-forge) error = %v (%T), want *forge.UnknownForgeError", err, err)
		}
	})
}

// fakeMergeForgeReconcilerTest is a minimal named forge.Forge for
// TestMergeReconcilerPollSources's registry-resolution subtest. The rest
// embeds a nil forge.Forge, unreachable in this test.
type fakeMergeForgeReconcilerTest struct {
	forge.Forge
	name string
}

func (f *fakeMergeForgeReconcilerTest) Name() string { return f.name }

// TestServeGo_WiresMergeReconcilerPollHelpers is a body-grep pin (binding
// approval condition 2): the honest counterfactual for bindGitLabOnlyGateMerger
// / mergeReconcilerPollSources is the helper unit tests above ONLY — a
// call-site bypass (e.g. assigning cfg.GitHub directly into the ticker
// literal instead of calling mergeReconcilerPollSources) is not detectable by
// them, since the helper itself would still pass. This pin closes that gap
// the same way TestWebhookDispatcher_WiresGitLabFileFetcher pins the
// webhook.Dispatcher literal: it reads serve.go as text and asserts both call
// sites are present, so a direct-assignment regression at either call site
// fails here even though the helpers' own tests stay green.
func TestServeGo_WiresMergeReconcilerPollHelpers(t *testing.T) {
	src, err := os.ReadFile("serve.go")
	if err != nil {
		t.Fatalf("read serve.go: %v", err)
	}
	body := string(src)
	// The call-site argument is part of the pattern (not just the function
	// name) so this cannot match the helper's own "func …(" definition line —
	// only an actual call at the wiring site satisfies it.
	for _, want := range []struct{ call, consequence string }{
		{"bindGitLabOnlyGateMerger(cfg.GateMerger", "the GitLab-only GateMerger fallback binding would bypass its table-tested decision logic"},
		{"mergeReconcilerPollSources(cfg.GitHub)", "the merge-reconciler ticker's PRGetter/ForgeResolver wiring would bypass the typed-nil-safe helper"},
	} {
		if !strings.Contains(body, want.call) {
			t.Errorf("serve.go does not call %s; %s", want.call, want.consequence)
		}
	}
}

// TestServeGo_EnablesCampaignDependencyRefresh pins the production wiring of
// the monotone campaign dependency refresh (E86.47 / #4358). The flag defaults
// false so fake-backed server tests make no forge read; without this literal
// in serve.go a deployed campaign's DAG would stay frozen at assembly and no
// server-package test could see it.
func TestServeGo_EnablesCampaignDependencyRefresh(t *testing.T) {
	src, err := os.ReadFile("serve.go")
	if err != nil {
		t.Fatalf("read serve.go: %v", err)
	}
	if !strings.Contains(string(src), "cfg.CampaignDependencyRefresh = true") {
		t.Errorf("serve.go does not set cfg.CampaignDependencyRefresh = true; campaign status polls and item starts would never re-read tracker dependency edges")
	}
}

// TestServeGo_WiresWatchEventsAuditFeed pins the ADR-151 D3 / #5716 watch
// events read's feed wiring: serve.go must assign
// `cfg.AuditFeed = audit.NewRepositoryFeedReader(pool)` in the SAME block that
// assigns cfg.AuditRepo, so the route is live whenever the audit log is. Without
// it GET /v0/repos/{owner}/{name}/watch-events answers 503
// watch_events_unconfigured in production and no server-package test can see
// it. It walks the parsed file, so a comment naming the call cannot satisfy it.
func TestServeGo_WiresWatchEventsAuditFeed(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "serve.go", nil, 0)
	if err != nil {
		t.Fatalf("parse serve.go: %v", err)
	}
	isCfgField := func(e ast.Expr, field string) bool {
		sel, ok := e.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != field {
			return false
		}
		id, ok := sel.X.(*ast.Ident)
		return ok && id.Name == "cfg"
	}
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		block, ok := n.(*ast.BlockStmt)
		if !ok {
			return true
		}
		var repo, feed bool
		for _, st := range block.List {
			as, ok := st.(*ast.AssignStmt)
			if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
				continue
			}
			if isCfgField(as.Lhs[0], "AuditRepo") {
				repo = true
			}
			if !isCfgField(as.Lhs[0], "AuditFeed") {
				continue
			}
			call, ok := as.Rhs[0].(*ast.CallExpr)
			if !ok || len(call.Args) != 1 {
				continue
			}
			fn, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || fn.Sel.Name != "NewRepositoryFeedReader" {
				continue
			}
			if pkg, ok := fn.X.(*ast.Ident); ok && pkg.Name == "audit" {
				feed = true
			}
		}
		if repo && feed {
			found = true
		}
		return true
	})
	if !found {
		t.Fatal("serve.go does not assign cfg.AuditFeed = audit.NewRepositoryFeedReader(pool) beside cfg.AuditRepo; the watch events read would answer 503 watch_events_unconfigured")
	}
}

// TestServeGo_StartsMergeQueueLoops pins the ADR-092 held-pass queue's liveness
// wiring (#4302, M3) and its yield re-probe (ADR-112): runServe must START both
// loops, as `srv.StartMergeCandidateQueuePump(ctx,
// server.MergeCandidateQueuePumpInterval)` and `srv.StartMergeQueueYieldReprobe(...)`
// inside `if cfg.MergeQueue != nil`. Without the pump the queue loses its boot
// sweep and its one-tick liveness bound — a base stalled behind a terminal live
// run waits for a manual rebase — and no server-package test can see it, because
// the loops themselves are exercised directly.
//
// It walks the PARSED runServe body rather than grepping text, so the
// explanatory comment above the call cannot satisfy it, and neither can the
// statement moved into an uncalled helper (M3c) or out from under the MergeQueue
// guard, or into a function literal, which could run on its own goroutine or not
// at all. A bare `go srv.X(...)` is refused for every server method: a starter
// registers with the server's drain on the caller's goroutine, and `go` would
// move that registration into a race with Shutdown (#6017).
func TestServeGo_StartsMergeQueueLoops(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "serve.go", nil, 0)
	if err != nil {
		t.Fatalf("parse serve.go: %v", err)
	}
	var fn *ast.FuncDecl
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "runServe" {
			fn = fd
			break
		}
	}
	if fn == nil || fn.Body == nil {
		t.Fatal("serve.go has no runServe function body to inspect")
	}

	started := map[string]bool{}
	var stack []ast.Node
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		switch n := n.(type) {
		case *ast.GoStmt:
			if name, ok := srvMethod(n.Call); ok {
				t.Errorf("runServe runs `go srv.%s(...)`; call a Start method without `go`, so it joins the drain before its goroutine starts", name)
			}
		case *ast.ExprStmt:
			if name, ok := mergeQueueLoopStart(n); ok && guardedByMergeQueueNonNil(stack, n) && !insideFuncLit(stack) {
				started[name] = true
			}
		}
		stack = append(stack, n)
		return true
	})
	for _, name := range []string{"StartMergeCandidateQueuePump", "StartMergeQueueYieldReprobe"} {
		if !started[name] {
			t.Errorf("runServe has no `srv.%s(ctx, server.MergeCandidateQueuePumpInterval)` statement inside `if cfg.MergeQueue != nil`", name)
		}
	}
}

// TestServeGo_StartsWatchActNoticeSweep pins the #6019 (ADR-151 D2(c)) watch
// act-notice wiring in runServe, following
// TestServeGo_StartsMergeQueueLoops's AST precedent: runServe assigns
// cfg.AuditSequence = audit.NewSequenceReader(pool) (the sweep's act and
// notice reads) and calls srv.StartWatchActNoticeSweep(ctx,
// server.WatchActNoticeSweepInterval) as a plain statement, never a bare `go`
// (the Start registers with the server's drain before its goroutine starts).
// COUNTERFACTUAL: delete the Start call or the AuditSequence assignment, or
// wrap the Start in `go` -> RED.
func TestServeGo_StartsWatchActNoticeSweep(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "serve.go", nil, 0)
	if err != nil {
		t.Fatalf("parse serve.go: %v", err)
	}
	var fn *ast.FuncDecl
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "runServe" {
			fn = fd
			break
		}
	}
	if fn == nil || fn.Body == nil {
		t.Fatal("serve.go has no runServe function body to inspect")
	}
	isSel := func(e ast.Expr, pkg, name string) bool {
		sel, ok := e.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != name {
			return false
		}
		id, ok := sel.X.(*ast.Ident)
		return ok && id.Name == pkg
	}
	var started, assigned bool
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.GoStmt:
			return false // a bare `go` Start does not count
		case *ast.ExprStmt:
			call, ok := n.X.(*ast.CallExpr)
			if ok && isSel(call.Fun, "srv", "StartWatchActNoticeSweep") && len(call.Args) == 2 {
				if id, ok := call.Args[0].(*ast.Ident); ok && id.Name == "ctx" && isSel(call.Args[1], "server", "WatchActNoticeSweepInterval") {
					started = true
				}
			}
		case *ast.AssignStmt:
			if len(n.Lhs) == 1 && len(n.Rhs) == 1 && isSel(n.Lhs[0], "cfg", "AuditSequence") {
				if call, ok := n.Rhs[0].(*ast.CallExpr); ok && isSel(call.Fun, "audit", "NewSequenceReader") {
					assigned = true
				}
			}
		}
		return true
	})
	if !started {
		t.Error("runServe has no `srv.StartWatchActNoticeSweep(ctx, server.WatchActNoticeSweepInterval)` statement; " +
			"watch act notices the detached inline delivery missed would never be delivered")
	}
	if !assigned {
		t.Error("runServe does not assign cfg.AuditSequence = audit.NewSequenceReader(...); " +
			"the watch act-notice sweep would log a WARN and never start")
	}
}

// TestServeGo_WiresPublicationAuditReaders pins that runServe assigns both
// audit readers of the operator-publication hold (ADR-180, #5444). Without
// cfg.AuditSequence the hold falls back to a reader that row-level security
// can narrow without an error.
func TestServeGo_WiresPublicationAuditReaders(t *testing.T) {
	src, err := os.ReadFile("serve.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"\n\t\tcfg.AuditRepo = auditRepo\n", "\n\t\tcfg.AuditSequence = audit.NewSequenceReader(pool)\n"} {
		if strings.Count(string(src), line) != 1 {
			t.Errorf("serve.go does not assign %q exactly once", strings.TrimSpace(line))
		}
	}
}

// TestServeGo_WiresCaptainRequestRetirement pins the ADR-159 D4 retirement
// wiring in runServe (#5935, approval conditions C2 and C3), following
// TestServeGo_StartsMergeQueueLoops's AST precedent. In source order:
//  1. captainrequest.InstallRetirementHooks is called AFTER
//     scopeamendment.InstallLapseHooks (the lapse hook keeps the run
//     observer's Set slot; the retirement hook is appended beside it);
//  2. cfg.CaptainRequestRetirer is assigned;
//  3. captainRequestEvaluator.RunSweeper is started in a `go` statement.
//
// It also pins exactly ONE captainrequest.NewDesk call, bound to
// captainRequestDesk, with NewEvaluator built on that same variable: a second
// Desk fires no request_closed cascade.
// COUNTERFACTUAL: delete any one of the three, add a second NewDesk, or build
// the evaluator on another Desk -> RED.
func TestServeGo_WiresCaptainRequestRetirement(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "serve.go", nil, 0)
	if err != nil {
		t.Fatalf("parse serve.go: %v", err)
	}
	var fn *ast.FuncDecl
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "runServe" {
			fn = fd
			break
		}
	}
	if fn == nil || fn.Body == nil {
		t.Fatal("serve.go has no runServe function body to inspect")
	}

	isPkgCall := func(n ast.Node, pkg, name string) (*ast.CallExpr, bool) {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return nil, false
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != name {
			return nil, false
		}
		id, ok := sel.X.(*ast.Ident)
		return call, ok && id.Name == pkg
	}
	var (
		lapsePos, installPos, retirerPos, sweeperPos token.Pos
		newDesks                                     int
		deskBoundTo                                  string
		evaluatorOnDesk                              bool
	)
	// sweeperGuarded: the go statement's nearest enclosing if is
	// `captainRequestEvaluator != nil` (a database-less boot has no evaluator).
	var sweeperGuarded bool
	var stack []ast.Node
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		defer func() { stack = append(stack, n) }()
		if _, ok := isPkgCall(n, "scopeamendment", "InstallLapseHooks"); ok && lapsePos == token.NoPos {
			lapsePos = n.Pos()
		}
		if _, ok := isPkgCall(n, "captainrequest", "InstallRetirementHooks"); ok && installPos == token.NoPos {
			installPos = n.Pos()
		}
		if _, ok := isPkgCall(n, "captainrequest", "NewDesk"); ok {
			newDesks++
		}
		if call, ok := isPkgCall(n, "captainrequest", "NewEvaluator"); ok && len(call.Args) > 0 {
			if id, ok := call.Args[0].(*ast.Ident); ok && id.Name == "captainRequestDesk" {
				evaluatorOnDesk = true
			}
		}
		if as, ok := n.(*ast.AssignStmt); ok {
			for i, lhs := range as.Lhs {
				if i < len(as.Rhs) {
					if _, ok := isPkgCall(as.Rhs[i], "captainrequest", "NewDesk"); ok {
						if id, ok := lhs.(*ast.Ident); ok {
							deskBoundTo = id.Name
						}
					}
				}
				sel, ok := lhs.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "CaptainRequestRetirer" {
					continue
				}
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "cfg" {
					retirerPos = as.Pos()
				}
			}
		}
		if gs, ok := n.(*ast.GoStmt); ok {
			if sel, ok := gs.Call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "RunSweeper" {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "captainRequestEvaluator" {
					sweeperPos = gs.Pos()
					for i := len(stack) - 1; i >= 0; i-- {
						ifs, ok := stack[i].(*ast.IfStmt)
						if !ok {
							continue
						}
						if be, ok := ifs.Cond.(*ast.BinaryExpr); ok && be.Op == token.NEQ {
							x, xok := be.X.(*ast.Ident)
							y, yok := be.Y.(*ast.Ident)
							sweeperGuarded = xok && yok && x.Name == "captainRequestEvaluator" && y.Name == "nil"
						}
						break
					}
				}
			}
		}
		return true
	})

	if lapsePos == token.NoPos {
		t.Fatal("runServe no longer calls scopeamendment.InstallLapseHooks; this pin orders the retirement hooks after it")
	}
	if installPos == token.NoPos {
		t.Error("runServe does not call captainrequest.InstallRetirementHooks: no run or campaign transition retires a captain request until the next sweep")
	} else if installPos < lapsePos {
		t.Error("captainrequest.InstallRetirementHooks is called BEFORE scopeamendment.InstallLapseHooks; it must follow it")
	}
	if retirerPos == token.NoPos {
		t.Error("runServe does not assign cfg.CaptainRequestRetirer: merge-evidence appends never retire a run_merged request")
	} else if installPos != token.NoPos && retirerPos < installPos {
		t.Error("cfg.CaptainRequestRetirer is assigned before captainrequest.InstallRetirementHooks; keep the wiring order")
	}
	if sweeperPos == token.NoPos {
		t.Error("runServe has no `go captainRequestEvaluator.RunSweeper(ctx)`: missed transitions and expires_at are never retired")
	} else if retirerPos != token.NoPos && sweeperPos < retirerPos {
		t.Error("the captain-request sweeper starts before cfg.CaptainRequestRetirer is assigned; keep the wiring order")
	} else if !sweeperGuarded {
		t.Error("`go captainRequestEvaluator.RunSweeper(ctx)` is not inside `if captainRequestEvaluator != nil`: a database-less boot would start a sweeper on a nil evaluator")
	}
	if newDesks != 1 {
		t.Errorf("runServe has %d captainrequest.NewDesk calls, want exactly 1 (one Desk per process, shared with the routes)", newDesks)
	}
	if deskBoundTo != "captainRequestDesk" {
		t.Errorf("captainrequest.NewDesk is bound to %q, want captainRequestDesk", deskBoundTo)
	}
	if !evaluatorOnDesk {
		t.Error("captainrequest.NewEvaluator is not built on captainRequestDesk")
	}
}

// srvMethod returns the method name when call is `srv.<method>(...)`.
func srvMethod(call *ast.CallExpr) (string, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	recv, ok := sel.X.(*ast.Ident)
	return sel.Sel.Name, ok && recv.Name == "srv"
}

// insideFuncLit reports whether any of the ancestors in stack is a function
// literal.
func insideFuncLit(stack []ast.Node) bool {
	for _, n := range stack {
		if _, ok := n.(*ast.FuncLit); ok {
			return true
		}
	}
	return false
}

// mergeQueueLoopStart returns the method name when stmt is `srv.<method>(ctx,
// server.MergeCandidateQueuePumpInterval)`.
func mergeQueueLoopStart(stmt *ast.ExprStmt) (string, bool) {
	call, ok := stmt.X.(*ast.CallExpr)
	if !ok || len(call.Args) != 2 {
		return "", false
	}
	name, ok := srvMethod(call)
	if !ok {
		return "", false
	}
	if ctx, ok := call.Args[0].(*ast.Ident); !ok || ctx.Name != "ctx" {
		return "", false
	}
	interval, ok := call.Args[1].(*ast.SelectorExpr)
	if !ok || interval.Sel.Name != "MergeCandidateQueuePumpInterval" {
		return "", false
	}
	pkg, ok := interval.X.(*ast.Ident)
	return name, ok && pkg.Name == "server"
}

// guardedByMergeQueueNonNil reports whether the nearest IfStmt enclosing stmt (stmt
// inside its Body) has the condition `cfg.MergeQueue != nil`. stack is stmt's
// ancestors, outermost first.
func guardedByMergeQueueNonNil(stack []ast.Node, stmt ast.Stmt) bool {
	for i := len(stack) - 1; i >= 0; i-- {
		ifs, ok := stack[i].(*ast.IfStmt)
		if !ok {
			continue
		}
		if stmt.Pos() < ifs.Body.Pos() || stmt.End() > ifs.Body.End() {
			continue // stmt sits in this if's init/cond/else, not its guarded body
		}
		cond, ok := ifs.Cond.(*ast.BinaryExpr)
		if !ok || cond.Op != token.NEQ {
			return false
		}
		x, ok := cond.X.(*ast.SelectorExpr)
		if !ok || x.Sel.Name != "MergeQueue" {
			return false
		}
		if base, ok := x.X.(*ast.Ident); !ok || base.Name != "cfg" {
			return false
		}
		y, ok := cond.Y.(*ast.Ident)
		return ok && y.Name == "nil"
	}
	return false
}

// bootAtStore is a mergequeue.Store fake; the embedded nil interface panics on
// any method the boot-instant capture must not call.
type bootAtStore struct{ mergequeue.Store }

// bootAtResumer adds the Resumer capability with a canned DatabaseNow answer.
type bootAtResumer struct {
	bootAtStore
	at    time.Time
	err   error
	calls int
}

func (r *bootAtResumer) DatabaseNow(context.Context) (time.Time, error) {
	r.calls++
	return r.at, r.err
}

func (r *bootAtResumer) AdmitNextReclaiming(context.Context, mergequeue.ReclaimRequest) (mergequeue.Admission, error) {
	panic("captureMergeQueueBootAt must not admit")
}

// TestCaptureMergeQueueBootAt (ADR-093 D8 / #4298, ruling R8a): a Resumer's
// database-clock instant becomes the boot instant; a read error, a store that
// is not a Resumer, or no queue at all answer zero (the boot re-claim off),
// the first two with a WARN. Counterfactual C3b: returning zero
// unconditionally fails the resumer arm.
func TestCaptureMergeQueueBootAt(t *testing.T) {
	at := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	logged := func() (*slog.Logger, *bytes.Buffer) {
		var buf bytes.Buffer
		return slog.New(slog.NewTextHandler(&buf, nil)), &buf
	}
	t.Run("resumer", func(t *testing.T) {
		lg, buf := logged()
		r := &bootAtResumer{at: at}
		if got := captureMergeQueueBootAt(context.Background(), r, lg); !got.Equal(at) || r.calls != 1 {
			t.Fatalf("boot instant = %v after %d reads, want %v after one", got, r.calls, at)
		}
		if buf.Len() != 0 {
			t.Fatalf("a successful read logged %q", buf.String())
		}
	})
	t.Run("resumer_error", func(t *testing.T) {
		lg, buf := logged()
		r := &bootAtResumer{at: at, err: errors.New("db down")}
		if got := captureMergeQueueBootAt(context.Background(), r, lg); !got.IsZero() {
			t.Fatalf("boot instant = %v on a read error, want zero", got)
		}
		if !strings.Contains(buf.String(), "level=WARN") || !strings.Contains(buf.String(), "db down") {
			t.Fatalf("log = %q, want a WARN naming the read error", buf.String())
		}
	})
	t.Run("not_resumer", func(t *testing.T) {
		lg, buf := logged()
		if got := captureMergeQueueBootAt(context.Background(), bootAtStore{}, lg); !got.IsZero() {
			t.Fatalf("boot instant = %v for a non-Resumer, want zero", got)
		}
		if !strings.Contains(buf.String(), "level=WARN") {
			t.Fatalf("log = %q, want a WARN that the boot re-claim is off", buf.String())
		}
	})
	t.Run("nil_queue", func(t *testing.T) {
		lg, buf := logged()
		if got := captureMergeQueueBootAt(context.Background(), nil, lg); !got.IsZero() || buf.Len() != 0 {
			t.Fatalf("boot instant = %v log %q with no queue, want zero and silence", got, buf.String())
		}
	})
}

// TestServeGo_CapturesMergeQueueBootAtBeforeServing (ADR-093 D8 / #4298,
// ruling R8a) walks the PARSED runServe body: the assignment
// `cfg.MergeQueueBootAt = captureMergeQueueBootAt(...)` must precede
// `srv = newServer(cfg)` and every go statement in runServe, so no goroutine
// of THIS process can admit an entry before the boot instant and have the
// boot pump re-claim its own admission. Counterfactual C3a: moving the capture
// after `go srv.Start()` fails it.
func TestServeGo_CapturesMergeQueueBootAtBeforeServing(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "serve.go", nil, 0)
	if err != nil {
		t.Fatalf("parse serve.go: %v", err)
	}
	var fn *ast.FuncDecl
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "runServe" {
			fn = fd
			break
		}
	}
	if fn == nil || fn.Body == nil {
		t.Fatal("serve.go has no runServe function body to inspect")
	}
	var capture, newSrv token.Pos
	var goStmts []token.Pos
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.GoStmt:
			goStmts = append(goStmts, x.Pos())
		case *ast.AssignStmt:
			if len(x.Lhs) != 1 || len(x.Rhs) != 1 {
				return true
			}
			call, ok := x.Rhs[0].(*ast.CallExpr)
			if !ok {
				return true
			}
			fun, ok := call.Fun.(*ast.Ident)
			if !ok {
				return true
			}
			if sel, ok := x.Lhs[0].(*ast.SelectorExpr); ok && sel.Sel.Name == "MergeQueueBootAt" && fun.Name == "captureMergeQueueBootAt" {
				if base, ok := sel.X.(*ast.Ident); ok && base.Name == "cfg" && capture == token.NoPos {
					capture = x.Pos()
				}
			}
			if id, ok := x.Lhs[0].(*ast.Ident); ok && id.Name == "srv" && fun.Name == "newServer" && newSrv == token.NoPos {
				newSrv = x.Pos()
			}
		}
		return true
	})
	if capture == token.NoPos {
		t.Fatal("runServe never assigns cfg.MergeQueueBootAt = captureMergeQueueBootAt(...); the boot re-claim would be off")
	}
	if newSrv == token.NoPos || capture > newSrv {
		t.Fatal("cfg.MergeQueueBootAt is not captured before `srv = newServer(cfg)`; the Server would copy a zero boot instant")
	}
	if len(goStmts) == 0 {
		t.Fatal("runServe has no go statement; the ordering check would be vacuous")
	}
	for _, g := range goStmts {
		if g < capture {
			t.Fatal("a go statement in runServe precedes the boot-instant capture; a goroutine could admit before the boot instant and the boot pump would re-claim THIS process's admission")
		}
	}
}

// TestGithubAutoMerger_FailsClosed asserts the merger refuses — before any
// HTTP call — a run that lacks the installation id or PR url the merge needs,
// or whose PR url is unparseable. These are the defensive guards the merge seam
// adds; each returns an error the actor surfaces rather than a silent no-op.
func TestGithubAutoMerger_FailsClosed(t *testing.T) {
	m := githubAutoMerger{gh: &githubclient.Client{}}
	ctx := context.Background()
	inst := int64(42)
	prURL := "https://github.com/x/y/pull/7"
	bad := "not-a-url"

	cases := []struct {
		name string
		run  *runpkg.Run
	}{
		{"no installation id", &runpkg.Run{ID: uuid.New(), PullRequestURL: &prURL}},
		{"no pull request url", &runpkg.Run{ID: uuid.New(), InstallationID: &inst}},
		{"unparseable pull request url", &runpkg.Run{ID: uuid.New(), InstallationID: &inst, PullRequestURL: &bad}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := m.MergePullRequest(ctx, tc.run, ""); err == nil {
				t.Fatalf("MergePullRequest(%s) = nil, want an error (fail-closed before HTTP)", tc.name)
			}
		})
	}
}

// mergeFallbackGitHub is a minimal GitHub stand-in for the githubAutoMerger
// clean-status REST fallback test (E48.7 / #1954). It answers the three calls
// the merge seam makes — GET pull (node id, head and mergeable_state), POST
// /graphql (auto-merge enable), PUT pull merge (REST squash) — and records
// whether the REST merge fired so a test can assert the fallback is taken
// exactly on the clean-status class. The GET serves mergeableState (empty →
// clean) for the head-pinned readiness check (#4676).
type mergeFallbackGitHub struct {
	mergeableState string // the GET's mergeable_state ("" → clean)
	graphqlBody    string // the enable-auto-merge graphql response body
	mergeStatus    int    // status for the REST merge PUT (0 → 200)
	mergeHits      int    // number of REST merge PUTs served
	graphqlHits    int    // number of POST /graphql (auto-merge enable) served
	mergeBody      []byte // the last REST merge PUT body
	graphqlReq     []byte // the last POST /graphql request body
}

func newMergeFallbackClient(t *testing.T, fg *mergeFallbackGitHub) *githubclient.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls/{number}",
		func(w http.ResponseWriter, _ *http.Request) {
			state := fg.mergeableState
			if state == "" {
				state = "clean"
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"number":7,"node_id":"PR_node","state":"open","mergeable_state":"`+state+`","head":{"sha":"abc"}}`)
		})
	mux.HandleFunc("POST /graphql",
		func(w http.ResponseWriter, r *http.Request) {
			fg.graphqlHits++
			fg.graphqlReq, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, fg.graphqlBody)
		})
	mux.HandleFunc("PUT /repos/{owner}/{repo}/pulls/{number}/merge",
		func(w http.ResponseWriter, r *http.Request) {
			fg.mergeHits++
			fg.mergeBody, _ = io.ReadAll(r.Body)
			st := fg.mergeStatus
			if st == 0 {
				st = http.StatusOK
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(st)
			_, _ = io.WriteString(w, `{"merged":true,"sha":"deadbeef"}`)
		})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &githubclient.Client{
		BaseURL:    srv.URL,
		WebBaseURL: githubWebBaseURL,
		Tokens:     fakeTokenProvider{},
		HTTP:       &http.Client{Timeout: 5 * time.Second},
	}
}

func mergeFallbackRun() *runpkg.Run {
	inst := int64(42)
	pr := "https://github.com/x/y/pull/7"
	return &runpkg.Run{ID: uuid.New(), Repo: "x/y", InstallationID: &inst, PullRequestURL: &pr}
}

// TestGithubAutoMerger_CleanStatus_RESTFallback is the binding-condition-3
// guard: the DELEGATED may_merge seam (githubAutoMerger, the GateMerger the
// auto-driver dispatches through) receives the clean-status REST fallback — an
// already-merge-ready PR whose enablePullRequestAutoMerge is rejected is merged
// synchronously via the REST squash merge instead.
func TestGithubAutoMerger_CleanStatus_RESTFallback(t *testing.T) {
	fg := &mergeFallbackGitHub{
		graphqlBody: `{"errors":[{"message":"Pull request is in clean status","type":"UNPROCESSABLE"}]}`,
	}
	m := githubAutoMerger{gh: newMergeFallbackClient(t, fg)}
	if err := m.MergePullRequest(context.Background(), mergeFallbackRun(), ""); err != nil {
		t.Fatalf("MergePullRequest: %v", err)
	}
	if fg.mergeHits != 1 {
		t.Errorf("REST merge fired %d times, want 1 (clean-status must fall back)", fg.mergeHits)
	}
}

// TestGithubAutoMerger_PinnedHead_ThreadsToForge pins (#4641, #4676) that the
// serve.go github leaf threads the evaluated head to the forge as a
// SYNCHRONOUS pinned merge: zero /graphql requests (no auto-merge armed, even
// though the fixture would accept the enable) and exactly one REST PUT whose
// sha is the head. The fixture's GET answers head "abc" with mergeable_state
// clean, so the readiness check passes. Counterfactual: passing "" to
// QueueMerge sends the unpinned enable instead (one /graphql, zero PUTs).
func TestGithubAutoMerger_PinnedHead_ThreadsToForge(t *testing.T) {
	fg := &mergeFallbackGitHub{
		graphqlBody: `{"data":{"enablePullRequestAutoMerge":{"pullRequest":{"number":7,"state":"OPEN"}}}}`,
	}
	m := githubAutoMerger{gh: newMergeFallbackClient(t, fg)}
	const head = "abc"
	if err := m.MergePullRequest(context.Background(), mergeFallbackRun(), head); err != nil {
		t.Fatalf("MergePullRequest(pinned): %v", err)
	}
	if fg.graphqlHits != 0 {
		t.Errorf("/graphql requests = %d, want 0 (a head-pinned dispatch never arms auto-merge): %s", fg.graphqlHits, fg.graphqlReq)
	}
	if fg.mergeHits != 1 {
		t.Fatalf("REST merge PUTs = %d, want 1 (one synchronous pinned merge)", fg.mergeHits)
	}
	var body map[string]string
	if err := json.Unmarshal(fg.mergeBody, &body); err != nil {
		t.Fatalf("decode merge body %q: %v", fg.mergeBody, err)
	}
	if body["sha"] != head {
		t.Errorf("REST merge sha = %q, want %q (pinned)", body["sha"], head)
	}
}

// TestGithubAutoMerger_PinnedHead_BlockedSendsNothing (#4676): a head-pinned
// dispatch on a PR GitHub reports blocked sends NOTHING — no auto-merge enable
// and no PUT — and surfaces forge.ErrPullRequestNotMergeReady naming the state.
// The fixture's PUT would answer 200, so only the leaf's readiness check keeps
// the PR from merging.
func TestGithubAutoMerger_PinnedHead_BlockedSendsNothing(t *testing.T) {
	fg := &mergeFallbackGitHub{
		mergeableState: "blocked",
		graphqlBody:    `{"data":{"enablePullRequestAutoMerge":{"pullRequest":{"number":7,"state":"OPEN"}}}}`,
	}
	m := githubAutoMerger{gh: newMergeFallbackClient(t, fg)}
	err := m.MergePullRequest(context.Background(), mergeFallbackRun(), "abc")
	if !errors.Is(err, forge.ErrPullRequestNotMergeReady) {
		t.Fatalf("err = %v, want forge.ErrPullRequestNotMergeReady", err)
	}
	var nmr *forge.NotMergeReadyError
	if !errors.As(err, &nmr) || nmr.MergeableState != "blocked" || nmr.ExpectedHeadSHA != "abc" {
		t.Errorf("NotMergeReadyError = %+v, want state blocked head abc", nmr)
	}
	if fg.graphqlHits != 0 || fg.mergeHits != 0 {
		t.Errorf("requests = %d graphql / %d PUT, want 0 / 0 (nothing sent)", fg.graphqlHits, fg.mergeHits)
	}
}

// TestGithubAutoMerger_UnstableStatus_NoRESTFallback is the binding-condition-2
// exclusion guard (E67.56 / #2717): an UNSTABLE-status enable rejection (the
// PR's required checks have not all passed) must NOT take the clean-status REST
// fallback — merging it synchronously would land the change before its pending
// checks report. The error surfaces (wrapping the unstable sentinel) and the
// REST merge PUT is NEVER served. Counterfactual: widening the fallback guard
// from errors.Is(err, forge.ErrPullRequestCleanStatus) to a bare err != nil
// makes this test RED on mergeHits.
func TestGithubAutoMerger_UnstableStatus_NoRESTFallback(t *testing.T) {
	fg := &mergeFallbackGitHub{
		graphqlBody: `{"errors":[{"message":"Pull request Pull request is in unstable status","type":"UNPROCESSABLE"}]}`,
	}
	m := githubAutoMerger{gh: newMergeFallbackClient(t, fg)}
	err := m.MergePullRequest(context.Background(), mergeFallbackRun(), "")
	if err == nil {
		t.Fatal("MergePullRequest = nil, want the unstable-status enable error surfaced (no REST fallback)")
	}
	if !errors.Is(err, forge.ErrPullRequestUnstableStatus) {
		t.Errorf("err = %v, want it to wrap forge.ErrPullRequestUnstableStatus", err)
	}
	if fg.mergeHits != 0 {
		t.Errorf("REST merge fired %d times on an unstable-status PR, want 0 (checks pending — must not merge)", fg.mergeHits)
	}
}

// TestGithubAutoMerger_EnableSuccess_NoFallback: a successful auto-merge enable
// takes no REST fallback (the PR is queued, not merged synchronously).
func TestGithubAutoMerger_EnableSuccess_NoFallback(t *testing.T) {
	fg := &mergeFallbackGitHub{
		graphqlBody: `{"data":{"enablePullRequestAutoMerge":{"pullRequest":{"number":7,"state":"OPEN"}}}}`,
	}
	m := githubAutoMerger{gh: newMergeFallbackClient(t, fg)}
	if err := m.MergePullRequest(context.Background(), mergeFallbackRun(), ""); err != nil {
		t.Fatalf("MergePullRequest: %v", err)
	}
	if fg.mergeHits != 0 {
		t.Errorf("REST merge fired %d times on a successful enable, want 0", fg.mergeHits)
	}
}

// TestGithubAutoMerger_UnrelatedEnableError_NoFallback: an enable error that is
// NOT the clean-status class surfaces unchanged and takes no fallback.
func TestGithubAutoMerger_UnrelatedEnableError_NoFallback(t *testing.T) {
	fg := &mergeFallbackGitHub{
		graphqlBody: `{"errors":[{"message":"Auto-merge is not allowed for this repository","type":"UNPROCESSABLE"}]}`,
	}
	m := githubAutoMerger{gh: newMergeFallbackClient(t, fg)}
	if err := m.MergePullRequest(context.Background(), mergeFallbackRun(), ""); err == nil {
		t.Fatal("MergePullRequest = nil, want the unrelated enable error surfaced")
	}
	if fg.mergeHits != 0 {
		t.Errorf("REST merge fired %d times on an unrelated enable error, want 0", fg.mergeHits)
	}
}

// TestGithubAutoMerger_RefusesForeignLink pins that both merge dispatches
// refuse, with nothing sent, a run whose link names another repository or
// another host than the run's own forge.
func TestGithubAutoMerger_RefusesForeignLink(t *testing.T) {
	for _, link := range []string{
		"https://github.com/x/other/pull/7",
		"https://ghes.example/x/y/pull/7",
		"https://github.com/x/y/pull/7\n",
	} {
		fg := &mergeFallbackGitHub{graphqlBody: `{"data":{"enablePullRequestAutoMerge":{"pullRequest":{"number":7,"state":"OPEN"}}}}`}
		m := githubAutoMerger{gh: newMergeFallbackClient(t, fg)}
		row := mergeFallbackRun()
		row.PullRequestURL = &link
		for name, err := range map[string]error{
			"unpinned": m.MergePullRequest(context.Background(), row, ""),
			"pinned":   m.MergePullRequest(context.Background(), row, "abc"),
			"on pass":  m.MergePullRequestAtHead(context.Background(), row, "abc"),
		} {
			if !errors.Is(err, forge.ErrPullRequestNotMergeable) {
				t.Errorf("%s %q: err = %v, want ErrPullRequestNotMergeable", name, link, err)
			}
		}
		if fg.graphqlHits != 0 || fg.mergeHits != 0 {
			t.Errorf("%q: %d graphql and %d merge calls reached the forge, want none", link, fg.graphqlHits, fg.mergeHits)
		}
	}
}

// TestGithubAutoMerger_TargetIsTheRunsRepository pins the forge target itself:
// the run's own spelling of its repository, and the link's number.
func TestGithubAutoMerger_TargetIsTheRunsRepository(t *testing.T) {
	m := githubAutoMerger{gh: newMergeFallbackClient(t, &mergeFallbackGitHub{})}
	row := mergeFallbackRun()
	link := "https://GitHub.com/X/Y/pull/9"
	row.PullRequestURL = &link
	_, repo, number, err := m.mergeTarget(context.Background(), row)
	if err != nil || repo.String() != row.Repo || number != 9 {
		t.Errorf("mergeTarget = %s#%d, %v, want %s#9", repo, number, err, row.Repo)
	}
}

// TestParseInstallationHostAllowlist pins the Mode-2 allowlist config parser
// (E44.15 / #2093): comma-split, trim, lower-case, drop empties; an empty /
// all-whitespace value yields nil (the default scheme/parse-only posture).
func TestParseInstallationHostAllowlist(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want []string
	}{
		{"empty", "", nil},
		{"whitespace only", "   ", nil},
		{"commas only", " , ,, ", nil},
		{"single entry", "acme.ghe.com", []string{"acme.ghe.com"}},
		{"comma list with whitespace", " acme.ghe.com , .ghe.com ", []string{"acme.ghe.com", ".ghe.com"}},
		{"case normalization", "ACME.GHE.COM", []string{"acme.ghe.com"}},
		{"trailing + duplicate empties dropped", "acme.ghe.com,,", []string{"acme.ghe.com"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseInstallationHostAllowlist(tc.raw)
			if len(got) != len(tc.want) {
				t.Fatalf("parseInstallationHostAllowlist(%q) = %v, want %v", tc.raw, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("entry %d = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// writeTempAppKey writes a PKCS#1 RSA private key to a temp PEM file and
// returns the path, for driving runServe's GitHub-App block.
func writeTempAppKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	path := filepath.Join(t.TempDir(), "app-key.pem")
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestServe_InstallationHostAllowlistWiring pins the E44.15 / #2093 boot wiring
// by driving runServe ITSELF: a configured
// FISHHAWKD_GITHUB_INSTALLATION_HOST_ALLOWLIST is parsed and threaded onto the
// App client (proven by the presence log line), and startup proceeds past the
// GitHub-App block (aborting later at the deliberately-invalid
// --review-resolution). An UNSET allowlist must NOT emit the presence log —
// pinning the default-off posture end to end through runServe.
func TestServe_InstallationHostAllowlistWiring(t *testing.T) {
	keyFile := writeTempAppKey(t)

	t.Run("configured allowlist is threaded and logged", func(t *testing.T) {
		code, log := serveWithProfile(t,
			"-github-app-id", "12345",
			"-github-app-private-key-file", keyFile,
			"-github-installation-host-allowlist", "acme.ghe.com, .ghe.com",
			bootstrapAbortFlag)
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d (startup aborts at the invalid --review-resolution, AFTER the App block); log:\n%s", code, exitFailure, log)
		}
		if !strings.Contains(log, "installation host allowlist configured") {
			t.Errorf("configured allowlist did not emit the presence log line:\n%s", log)
		}
	})

	t.Run("unset allowlist stays silent (default-off)", func(t *testing.T) {
		code, log := serveWithProfile(t,
			"-github-app-id", "12345",
			"-github-app-private-key-file", keyFile,
			bootstrapAbortFlag)
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
		}
		if strings.Contains(log, "installation host allowlist configured") {
			t.Errorf("an unset allowlist must not emit the presence log line (default-off posture):\n%s", log)
		}
	})
}

// TestServe_GitLabInstallationHostAllowlistWiring pins the per-forge GitLab
// Mode-2 allowlist (E44.16 / #2094): --gitlab-installation-host-allowlist is a
// SEPARATE flag from GitHub's (a workspace's github.com and gitlab.com hosts
// differ) and emits its own fail-closed presence log when set. bootstrapAbortFlag
// aborts startup AFTER the forge-registration block, so the log line is
// observable. The log fires independent of GitHub App / GitLab base+token config
// (it is gated only on the allowlist flag).
func TestServe_GitLabInstallationHostAllowlistWiring(t *testing.T) {
	t.Run("configured gitlab allowlist is threaded and logged", func(t *testing.T) {
		code, log := serveWithProfile(t,
			"-gitlab-installation-host-allowlist", "gitlab.acme.example, .gitlab.example.com",
			bootstrapAbortFlag)
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d (startup aborts at the invalid --review-resolution, AFTER the forge-registration block); log:\n%s", code, exitFailure, log)
		}
		if !strings.Contains(log, "gitlab installation host allowlist configured") {
			t.Errorf("configured gitlab allowlist did not emit the presence log line:\n%s", log)
		}
	})

	t.Run("unset gitlab allowlist stays silent (default-off)", func(t *testing.T) {
		code, log := serveWithProfile(t, bootstrapAbortFlag)
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
		}
		if strings.Contains(log, "gitlab installation host allowlist configured") {
			t.Errorf("an unset gitlab allowlist must not emit the presence log line (default-off posture):\n%s", log)
		}
	})
}

// TestInstallationBaseURLResolver pins the shared per-installation base-URL
// closure factory (E44.16 / #2094) that the App mint, the githubclient REST
// client, and the gitlab forge all consume. A nil resolver yields a nil hook
// (deployment default); a configured resolver returns the provider's
// forge_base_url and propagates a real DB fault UNCHANGED so the consumer fails
// closed; a NULL column resolves to "" (deployment default). The provider
// discriminator is routed verbatim so github and gitlab installs resolve
// independently.
func TestInstallationBaseURLResolver(t *testing.T) {
	t.Run("nil resolver yields a nil hook (deployment default)", func(t *testing.T) {
		if installationBaseURLResolver(nil, "github") != nil {
			t.Fatal("a nil resolver must yield a nil hook so the consumer's ResolveBaseURL stays nil")
		}
	})

	t.Run("github resolves forge_base_url and routes the provider", func(t *testing.T) {
		base := "https://acme.ghe.com"
		fg := &fakeInstGetter{inst: accountdb.Installation{ForgeBaseUrl: &base}}
		hook := installationBaseURLResolver(account.NewEndpointResolver(fg), "github")
		got, err := hook(context.Background(), "1001")
		if err != nil {
			t.Fatalf("hook returned error: %v", err)
		}
		if got != base {
			t.Errorf("resolved base = %q, want %q", got, base)
		}
		if fg.gotProvider != "github" || fg.gotRef != "1001" {
			t.Errorf("resolver called with (%q, %q), want (github, 1001)", fg.gotProvider, fg.gotRef)
		}
	})

	t.Run("gitlab routes the gitlab provider discriminator", func(t *testing.T) {
		base := "https://gitlab.acme.example"
		fg := &fakeInstGetter{inst: accountdb.Installation{ForgeBaseUrl: &base}}
		hook := installationBaseURLResolver(account.NewEndpointResolver(fg), "gitlab")
		got, err := hook(context.Background(), "gitlab:42")
		if err != nil {
			t.Fatalf("hook returned error: %v", err)
		}
		if got != base {
			t.Errorf("resolved base = %q, want %q", got, base)
		}
		if fg.gotProvider != "gitlab" {
			t.Errorf("resolver called with provider %q, want gitlab", fg.gotProvider)
		}
	})

	t.Run("DB fault propagates (fail-closed)", func(t *testing.T) {
		sentinel := errors.New("connection refused")
		fg := &fakeInstGetter{err: sentinel}
		hook := installationBaseURLResolver(account.NewEndpointResolver(fg), "github")
		if _, err := hook(context.Background(), "1001"); !errors.Is(err, sentinel) {
			t.Fatalf("hook error = %v, want the sentinel propagated so the consumer fails closed", err)
		}
	})

	t.Run("NULL column resolves to empty (deployment default)", func(t *testing.T) {
		fg := &fakeInstGetter{} // ForgeBaseUrl nil, no error
		hook := installationBaseURLResolver(account.NewEndpointResolver(fg), "github")
		got, err := hook(context.Background(), "1001")
		if err != nil {
			t.Fatalf("hook returned error: %v", err)
		}
		if got != "" {
			t.Errorf("resolved base = %q, want empty (deployment default) for a NULL column", got)
		}
	})
}

// fakeInstGetter is an account.InstallationGetter that records the lookup key
// and returns a programmed Installation / error, exercising the resolver closure
// without a live database.
type fakeInstGetter struct {
	inst        accountdb.Installation
	err         error
	gotProvider string
	gotRef      string
}

func (f *fakeInstGetter) GetInstallationByRef(_ context.Context, arg accountdb.GetInstallationByRefParams) (accountdb.Installation, error) {
	f.gotProvider = arg.Provider
	f.gotRef = arg.InstallationRef
	return f.inst, f.err
}

// TestBuildModelProviders covers the live ModelOracle provider-registration
// wiring (#1341, binding condition 1 — the previously-untested serve.go
// activation seam). A provider is registered ONLY when its API key is present;
// an absent key leaves it UNREGISTERED so its Snapshot reports ok=false (the
// fail-open / never-a-boot-blocker invariant). Keyed under the existing
// "claudecode"/"codex" strings the allow-list and #1339 already use.
func TestBuildModelProviders(t *testing.T) {
	t.Run("both keys present registers both providers", func(t *testing.T) {
		p := buildModelProviders("anthropic-key", "openai-key")
		if _, ok := p["claudecode"]; !ok {
			t.Error("claudecode not registered with an anthropic key present")
		}
		if _, ok := p["codex"]; !ok {
			t.Error("codex not registered with an openai key present")
		}
		if len(p) != 2 {
			t.Errorf("len(providers) = %d, want 2", len(p))
		}
	})

	t.Run("anthropic key only registers claudecode and leaves codex unregistered", func(t *testing.T) {
		p := buildModelProviders("anthropic-key", "")
		if _, ok := p["claudecode"]; !ok {
			t.Error("claudecode not registered with an anthropic key present")
		}
		if _, ok := p["codex"]; ok {
			t.Error("codex registered despite an absent openai key")
		}
	})

	t.Run("openai key only registers codex and leaves claudecode unregistered", func(t *testing.T) {
		p := buildModelProviders("", "openai-key")
		if _, ok := p["codex"]; !ok {
			t.Error("codex not registered with an openai key present")
		}
		if _, ok := p["claudecode"]; ok {
			t.Error("claudecode registered despite an absent anthropic key")
		}
	})

	t.Run("no keys registers nothing and Snapshot fails open", func(t *testing.T) {
		p := buildModelProviders("", "")
		if len(p) != 0 {
			t.Fatalf("len(providers) = %d, want 0 with no keys", len(p))
		}
		// An unregistered provider must report ok=false so #1339 fails open
		// (never a boot blocker, never a false rejection).
		o := modeloracle.NewCached(p, 24*time.Hour, slog.Default())
		if _, _, ok := o.Snapshot(context.Background(), "claudecode"); ok {
			t.Error("Snapshot ok=true for an unregistered provider, want false (fail-open)")
		}
	})
}

// stubFetcher is an in-memory modeloracle.Fetcher (no network) for the
// newModelOracle wiring tests.
type stubFetcher struct{ ids []string }

func (f stubFetcher) Fetch(_ context.Context) ([]string, error) {
	return append([]string(nil), f.ids...), nil
}

// TestNewModelOracle_AnthropicAliasesClaudecode pins the single-cell wiring
// (#3578): with FISHHAWKD_MODEL_BASE_URL empty, newModelOracle aliases the
// `anthropic` provider key to the `claudecode` snapshot, so a reviewer declared
// provider: anthropic is validated against the claudecode served-model set.
// Deleting the WithAlias arm turns this RED (Snapshot(anthropic) → ok=false).
func TestNewModelOracle_AnthropicAliasesClaudecode(t *testing.T) {
	providers := map[string]modeloracle.Fetcher{"claudecode": stubFetcher{ids: []string{"claude-opus-4-8", "claude-sonnet-4-6"}}}
	o := newModelOracle(providers, "", "", 24*time.Hour, slog.Default())
	o.Refresh(context.Background())

	models, fresh, ok := o.Snapshot(context.Background(), "anthropic")
	if !ok || !fresh {
		t.Fatalf("Snapshot(anthropic) fresh=%v ok=%v, want both true (aliased to claudecode)", fresh, ok)
	}
	found := false
	for _, m := range models {
		if m == "claude-opus-4-8" {
			found = true
		}
	}
	if !found {
		t.Errorf("aliased models = %v, want the claudecode set", models)
	}
}

// TestNewModelOracle_RegionRegistersSeparateAnthropicFetcher pins binding
// condition (1): when FISHHAWKD_MODEL_BASE_URL is SET, the anthropic reviewer
// hits its own region endpoint, so newModelOracle registers a SEPARATE anthropic
// fetcher against that endpoint (NOT an alias) and the reviewer is verified
// against the REGIONAL served set — which here differs from the default
// claudecode set. A model served only by the region endpoint verifies; a model
// served only by the default endpoint is rejected for the anthropic reviewer.
func TestNewModelOracle_RegionRegistersSeparateAnthropicFetcher(t *testing.T) {
	// Region endpoint serves a DIFFERENT model set than the default claudecode
	// fetcher below.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"regional-model","type":"model"}],"has_more":false}`)
	}))
	t.Cleanup(srv.Close)

	providers := map[string]modeloracle.Fetcher{"claudecode": stubFetcher{ids: []string{"default-model"}}}
	o := newModelOracle(providers, srv.URL, "region-key", 24*time.Hour, slog.Default(), srv.Client())
	o.Refresh(context.Background())

	// The anthropic snapshot is the REGIONAL set, not the default one, and NOT
	// aliased to claudecode.
	anthModels, fresh, ok := o.Snapshot(context.Background(), "anthropic")
	if !ok || !fresh || len(anthModels) != 1 || anthModels[0] != "regional-model" {
		t.Fatalf("Snapshot(anthropic) = (%v,%v,%v), want the regional [regional-model] set", anthModels, fresh, ok)
	}
	if def, _, _ := o.Snapshot(context.Background(), "claudecode"); len(def) != 1 || def[0] != "default-model" {
		t.Fatalf("Snapshot(claudecode) = %v, want the unchanged [default-model] set", def)
	}

	// The reviewer set is verified against the REGIONAL set: the region model
	// resolves, the default-only model is rejected for the anthropic reviewer.
	set := &planReviewerSet{opts: planReviewerOptions{
		anthropicAPIKey: "sk-key", modelBaseURL: srv.URL, modelAPIKey: "region-key", modelOracle: o,
	}}
	if _, err := set.For("anthropic", "regional-model"); err != nil {
		t.Errorf("For(anthropic, regional-model) = %v, want nil (served by the region endpoint)", err)
	}
	if _, err := set.For("anthropic", "default-model"); err == nil {
		t.Error("For(anthropic, default-model) = nil, want a rejection (absent from the region set)")
	}
}

// TestPlanReviewerSet_For_RejectsModelAbsentFromFreshSnapshot pins the core
// control (#3578): For() rejects a reviewer whose model is authoritatively
// absent from a fresh snapshot, on all three provider branches, with the
// did-you-mean / available message. Deleting the verifyModel/ModelRejected arm
// turns this RED.
func TestPlanReviewerSet_For_RejectsModelAbsentFromFreshSnapshot(t *testing.T) {
	oracle := modeloracle.Static{
		Models: map[string][]string{
			"claudecode": {"claude-opus-4-8"},
			"codex":      {"gpt-5.5"},
		},
		Fresh: true,
	}
	// anthropic is aliased to claudecode in the single-cell posture; model the
	// oracle keys under "claudecode" and register the anthropic entry too so the
	// Static fixture answers the anthropic branch directly.
	oracle.Models["anthropic"] = []string{"claude-opus-4-8"}

	set := &planReviewerSet{opts: planReviewerOptions{
		anthropicAPIKey:           "sk-key",
		planReviewModel:           "claude-opus-4-8",
		enableLocalClaudeReviewer: true,
		localClaudeModel:          "claude-opus-4-8",
		enableCodexReviewer:       true,
		codexModel:                "gpt-5.5",
		modelOracle:               oracle,
	}, lookPath: resolvingLookPath}

	for _, tc := range []struct{ provider, model string }{
		{"anthropic", "claude-fable-5-1"},
		{"codex", "gpt-nope"},
		{"claudecode", "claude-opus-4-9"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			_, err := set.For(tc.provider, tc.model)
			if err == nil {
				t.Fatalf("For(%s, %s) = nil, want a rejection", tc.provider, tc.model)
			}
			if !strings.Contains(err.Error(), tc.model) || !strings.Contains(err.Error(), "available:") {
				t.Errorf("error %q does not name the model and available set", err.Error())
			}
		})
	}
}

// TestPlanReviewerSet_For_VerifiesResolvedDefaultModel pins binding condition
// (2): when the spec OMITS the model, For() verifies the RESOLVED deployment
// default. A bad default rejects; a good default resolves.
func TestPlanReviewerSet_For_VerifiesResolvedDefaultModel(t *testing.T) {
	oracle := modeloracle.Static{Models: map[string][]string{"claudecode": {"claude-opus-4-8"}}, Fresh: true}

	t.Run("bad default rejects", func(t *testing.T) {
		set := &planReviewerSet{opts: planReviewerOptions{
			enableLocalClaudeReviewer: true,
			localClaudeModel:          "claude-typo-9", // deployment default absent from the fresh set
			modelOracle:               oracle,
		}, lookPath: resolvingLookPath}
		if _, err := set.For("claudecode", ""); err == nil {
			t.Fatal("For(claudecode, \"\") = nil, want the resolved default to be rejected")
		}
	})

	t.Run("good default resolves", func(t *testing.T) {
		set := &planReviewerSet{opts: planReviewerOptions{
			enableLocalClaudeReviewer: true,
			localClaudeModel:          "claude-opus-4-8",
			modelOracle:               oracle,
		}, lookPath: resolvingLookPath}
		if _, err := set.For("claudecode", ""); err != nil {
			t.Fatalf("For(claudecode, \"\") = %v, want nil (default is served)", err)
		}
	})
}

// TestPlanReviewerSet_For_FailsOpenWhenUnverifiable pins the three fail-open
// modes: a nil oracle, a stale snapshot, and a provider with no snapshot each
// resolve the adapter with a nil error — the model can't be authoritatively
// rejected, so the reviewer proceeds (byte-identical to pre-#3578).
func TestPlanReviewerSet_For_FailsOpenWhenUnverifiable(t *testing.T) {
	base := planReviewerOptions{enableLocalClaudeReviewer: true, localClaudeModel: "claude-opus-4-8"}
	for _, tc := range []struct {
		name   string
		oracle modeloracle.ModelOracle
	}{
		{"nil oracle", nil},
		{"stale snapshot", modeloracle.Static{Models: map[string][]string{"claudecode": {"other"}}, Fresh: false}},
		{"no snapshot for provider", modeloracle.Static{Models: map[string][]string{"codex": {"gpt-5.5"}}, Fresh: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := base
			opts.modelOracle = tc.oracle
			set := &planReviewerSet{opts: opts, lookPath: resolvingLookPath}
			if rv, err := set.For("claudecode", "claude-anything"); err != nil || rv == nil {
				t.Fatalf("For = (%v, %v), want a non-nil adapter and nil error (fail-open)", rv, err)
			}
		})
	}
}

// resolveModelsFlags mirrors runServe's --models-refresh-interval /
// --models-staleness-threshold flag wiring (#1341) so the duration defaults
// (12h refresh / 24h staleness) are unit-testable without booting the server —
// binding condition 1's "assert the two duration-flag defaults parse" clause.
func resolveModelsFlags(t *testing.T, args []string) (refresh, staleness time.Duration) {
	t.Helper()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	r := fs.Duration("models-refresh-interval",
		envOrDuration("FISHHAWKD_MODELS_REFRESH_INTERVAL", 12*time.Hour), "test")
	s := fs.Duration("models-staleness-threshold",
		envOrDuration("FISHHAWKD_MODELS_STALENESS_THRESHOLD", 24*time.Hour), "test")
	if err := fs.Parse(args); err != nil {
		t.Fatalf("parse: %v", err)
	}
	return *r, *s
}

// TestResolveModelsFlags asserts the model-oracle duration defaults parse to 12h
// / 24h, an env override is honored, and an explicit flag wins — the done-means
// defaults from #1341's plan (binding condition 1).
func TestResolveModelsFlags(t *testing.T) {
	t.Run("defaults parse to 12h / 24h", func(t *testing.T) {
		t.Setenv("FISHHAWKD_MODELS_REFRESH_INTERVAL", "")
		t.Setenv("FISHHAWKD_MODELS_STALENESS_THRESHOLD", "")
		refresh, staleness := resolveModelsFlags(t, nil)
		if refresh != 12*time.Hour {
			t.Errorf("refresh default = %s, want 12h", refresh)
		}
		if staleness != 24*time.Hour {
			t.Errorf("staleness default = %s, want 24h", staleness)
		}
	})

	t.Run("env override honored", func(t *testing.T) {
		t.Setenv("FISHHAWKD_MODELS_REFRESH_INTERVAL", "6h")
		t.Setenv("FISHHAWKD_MODELS_STALENESS_THRESHOLD", "48h")
		refresh, staleness := resolveModelsFlags(t, nil)
		if refresh != 6*time.Hour {
			t.Errorf("refresh = %s, want 6h from env", refresh)
		}
		if staleness != 48*time.Hour {
			t.Errorf("staleness = %s, want 48h from env", staleness)
		}
	})

	t.Run("explicit flag wins over env", func(t *testing.T) {
		t.Setenv("FISHHAWKD_MODELS_REFRESH_INTERVAL", "6h")
		refresh, _ := resolveModelsFlags(t, []string{"--models-refresh-interval", "1h"})
		if refresh != time.Hour {
			t.Errorf("refresh = %s, want 1h from the explicit flag", refresh)
		}
	})
}

// TestResolveRefinementDrafter asserts the agent-backed drafter is wired only
// when the local claude adapter is configured — the seam serve.go reads to
// populate Config.RefinementDrafter.
func TestResolveRefinementDrafter(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("wired when local claude enabled", func(t *testing.T) {
		d := resolveRefinementDrafter(planReviewerOptions{
			enableLocalClaudeReviewer: true,
			localClaudeBinary:         "claude",
			localClaudeModel:          "claude-opus-4-8",
		}, logger)
		if d == nil {
			t.Fatal("resolveRefinementDrafter returned nil with the local claude adapter enabled")
		}
		// The drafter binds no conventions at startup (ADR-110 / ADR-114,
		// #4626): it is a bare *refinement.Drafter whose Draft takes the
		// session's resolved conventions per call.
		if _, ok := d.(*refinement.Drafter); !ok {
			t.Fatalf("resolveRefinementDrafter = %T, want *refinement.Drafter", d)
		}
	})

	t.Run("nil when unconfigured", func(t *testing.T) {
		if d := resolveRefinementDrafter(planReviewerOptions{}, logger); d != nil {
			t.Fatalf("resolveRefinementDrafter = %v, want nil (literal) when unconfigured", d)
		}
	})
}

// TestServeWiresRefinementConfig locks the operator binding condition: the
// production serve path populates BOTH Config.RefinementRepo (always-on
// Postgres adapter, the DB-block call) and Config.RefinementDrafter (agent-
// backed, when the local claude adapter is configured) non-nil. The route-level
// unconfigured-503 tests in the server package cover the nil branches; this
// asserts the wired branch the serve path takes.
func TestServeWiresRefinementConfig(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	var cfg server.Config
	// Drive the SAME production helpers the serve DB block calls, rather than
	// re-constructing the repo inline — a hand-rolled refinement.NewPostgresRepository
	// here would stay green even if the DB block stopped populating the field. A
	// nil pool is fine: the constructor stores it without dialing, and we only
	// assert the field is populated (non-nil), exactly as production wires.
	cfg.RefinementRepo = resolveRefinementRepo(nil)
	cfg.RefinementDrafter = resolveRefinementDrafter(planReviewerOptions{
		enableLocalClaudeReviewer: true,
		localClaudeBinary:         "claude",
		localClaudeModel:          "claude-opus-4-8",
	}, logger)

	if cfg.RefinementRepo == nil {
		t.Error("serve path left Config.RefinementRepo nil")
	}
	if cfg.RefinementDrafter == nil {
		t.Error("serve path left Config.RefinementDrafter nil")
	}
}

// TestResolveIdentityProvider exercises the OAuth-config-gated wiring
// seam the serve OAuth block calls (E39.1 / #1706, binding condition):
// an OAuth client_id present → the constructed Config carries a GitHub
// identity provider; absent → the field is left nil so server.New falls
// back to its NoOp default. Driving the SAME resolveIdentityProvider
// helper the serve block calls (not a hand-rolled construction) keeps
// the assertion honest if the gate ever changes.
func TestResolveIdentityProvider(t *testing.T) {
	// Present: a GitHub provider is constructed.
	present := resolveIdentityProvider("client-id", "client-secret", nil, "", "")
	if present == nil {
		t.Fatal("resolveIdentityProvider with a client_id returned nil; want a GitHub provider")
	}
	if _, ok := present.(*identity.GitHubIdentityProvider); !ok {
		t.Errorf("provider = %T, want *identity.GitHubIdentityProvider", present)
	}

	// Passthrough: the accessor handed to resolveIdentityProvider must reach
	// the constructed provider's unexported token field (E39.10 / #1753) —
	// otherwise the REST reads stay anonymous even when serve wires an
	// accessor. Reflection reads the field's nil-ness without invoking it.
	accessor := func(context.Context) (string, error) { return "tok", nil }
	withTok := resolveIdentityProvider("client-id", "client-secret", accessor, "", "")
	if got := identityProviderTokenIsNil(t, withTok); got {
		t.Error("resolveIdentityProvider dropped the token accessor; provider.token is nil, want non-nil")
	}
	if got := identityProviderTokenIsNil(t, present); !got {
		t.Error("resolveIdentityProvider(nil) left provider.token non-nil, want nil")
	}

	// Client secret (#4627): the configured secret must reach the provider's
	// unexported clientSecret field, or every token-login mint refuses with
	// ErrClientCredentialUnconfigured (503) in production.
	if got := identityProviderClientSecret(t, present); got != "client-secret" {
		t.Errorf("provider clientSecret = %q, want %q: resolveIdentityProvider dropped the OAuth client secret", got, "client-secret")
	}

	// Endpoint override (E44.2 / #1826): a configured API/OAuth base threads
	// onto the provider's unexported apiBaseURL/oauthBaseURL fields. Empty
	// leaves the GitHub defaults; a configured value overrides them.
	if got := identityProviderBaseURLs(t, present); got.api != identity.DefaultAPIBaseURL || got.oauth != identity.DefaultOAuthBaseURL {
		t.Errorf("default provider base URLs = %+v, want GitHub defaults", got)
	}
	configured := resolveIdentityProvider("client-id", "client-secret", nil, "https://ghes.example.com/api/v3", "https://ghes.example.com")
	if got := identityProviderBaseURLs(t, configured); got.api != "https://ghes.example.com/api/v3" || got.oauth != "https://ghes.example.com" {
		t.Errorf("configured provider base URLs = %+v, want the GHES hosts", got)
	}

	// Absent: nil so server.New defaults to NoOp. Feeding it through
	// server.New proves the end-to-end fallback the seam relies on.
	absent := resolveIdentityProvider("", "", nil, "", "")
	if absent != nil {
		t.Fatalf("resolveIdentityProvider with no client_id = %#v, want nil", absent)
	}
	srv := server.New(server.Config{IdentityProvider: absent})
	if srv == nil {
		t.Fatal("server.New returned nil")
	}
}

// TestResolveGitHubEndpoints pins the Mode-1 (per-deployment) endpoint
// resolution helper (E44.2 / #1826): unset env → empty override fields so
// every GitHub client keeps its github.com / api.github.com default; a
// configured deployment → each raw env string lands on the matching per-client
// override surface, and the identity device-flow host is derived from the
// scheme+host of the OAuth authorize URL.
func TestResolveGitHubEndpoints(t *testing.T) {
	// Unset: every override empty → clients keep their defaults.
	unset := resolveGitHubEndpoints("", "", "", "", "", "")
	if unset.APIBaseURL != "" || unset.UploadBaseURL != "" || unset.IdentityAPIURL != "" || unset.IdentityOAuthURL != "" {
		t.Errorf("unset endpoints carried non-empty overrides: %+v", unset)
	}
	if unset.OAuth != (authpkg.OAuthURLs{}) {
		t.Errorf("unset OAuth URLs = %+v, want zero (NewGitHubOAuth fills defaults)", unset.OAuth)
	}

	// Configured GHES/EMU deployment: raw strings map onto per-client fields.
	got := resolveGitHubEndpoints(
		"https://ghes.example.com/api/v3",
		"https://ghes.example.com/api/uploads",
		"https://ghes.example.com/login/oauth/authorize",
		"https://ghes.example.com/login/oauth/access_token",
		"https://ghes.example.com/api/v3/user",
		"https://ghes.example.com/api/v3/user/orgs",
	)
	if got.APIBaseURL != "https://ghes.example.com/api/v3" {
		t.Errorf("APIBaseURL = %q", got.APIBaseURL)
	}
	if got.UploadBaseURL != "https://ghes.example.com/api/uploads" {
		t.Errorf("UploadBaseURL = %q", got.UploadBaseURL)
	}
	if got.IdentityAPIURL != "https://ghes.example.com/api/v3" {
		t.Errorf("IdentityAPIURL = %q", got.IdentityAPIURL)
	}
	wantOAuth := authpkg.OAuthURLs{
		AuthorizeURL: "https://ghes.example.com/login/oauth/authorize",
		TokenURL:     "https://ghes.example.com/login/oauth/access_token",
		UserURL:      "https://ghes.example.com/api/v3/user",
		OrgsURL:      "https://ghes.example.com/api/v3/user/orgs",
	}
	if got.OAuth != wantOAuth {
		t.Errorf("OAuth = %+v, want %+v", got.OAuth, wantOAuth)
	}
	// Identity device-flow host derived from the authorize URL's scheme+host.
	if got.IdentityOAuthURL != "https://ghes.example.com" {
		t.Errorf("IdentityOAuthURL = %q, want https://ghes.example.com", got.IdentityOAuthURL)
	}

	// An unparseable authorize URL leaves IdentityOAuthURL empty (default host)
	// rather than propagating a malformed value.
	bad := resolveGitHubEndpoints("", "", "://no-scheme", "", "", "")
	if bad.IdentityOAuthURL != "" {
		t.Errorf("unparseable authorize URL yielded IdentityOAuthURL = %q, want empty", bad.IdentityOAuthURL)
	}
}

// The E44.8 membership-lister registration matrix: github registers
// with OAuth configured; gitlab registers on the BASE URL ALONE (the
// login gate reads groups with the signing-in user's OAuth token, so it
// needs no FISHHAWKD_GITLAB_TOKEN) and stays unregistered otherwise —
// an unregistered provider denies.
func TestResolveMembershipListers(t *testing.T) {
	gh := authpkg.NewGitHubOAuth("id", "secret", "https://example.com/cb", authpkg.OAuthURLs{})

	t.Run("github only when gitlab is unconfigured", func(t *testing.T) {
		got := resolveMembershipListers(gh, "")
		if _, ok := got["github"]; !ok {
			t.Error("github lister not registered")
		}
		if _, ok := got["gitlab"]; ok {
			t.Error("gitlab lister registered with no base URL; an unconfigured forge must deny")
		}
	})
	t.Run("gitlab registers on the base URL alone", func(t *testing.T) {
		got := resolveMembershipListers(gh, "https://gitlab.example.com")
		gl, ok := got["gitlab"]
		if !ok {
			t.Fatal("gitlab lister not registered with a base URL set")
		}
		if gl == nil {
			t.Error("gitlab lister registered as a nil interface value")
		}
		if want := []string{"github", "gitlab"}; !reflect.DeepEqual(sortedKeys(got), want) {
			t.Errorf("providers = %v, want %v", sortedKeys(got), want)
		}
	})
	t.Run("no oauth leaves github unregistered", func(t *testing.T) {
		got := resolveMembershipListers(nil, "")
		if len(got) != 0 {
			t.Errorf("listers = %v, want empty", sortedKeys(got))
		}
	})
}

// TestResolveGitLabOAuth pins the production-reachability config boundary for
// the GitLab browser sign-in flow (E44.22 / #2109, binding condition 1): the
// all-three-or-error credential validation AND the constructed-client path,
// exercised through the same pure resolver serve() calls — no server boot.
func TestResolveGitLabOAuth(t *testing.T) {
	const base = "https://gitlab.example.com"

	t.Run("none set → nil, no error (feature off)", func(t *testing.T) {
		got, err := resolveGitLabOAuth(base, "", "", "")
		if err != nil {
			t.Fatalf("err = %v, want nil (unconfigured is not an error)", err)
		}
		if got != nil {
			t.Errorf("client = %+v, want nil when no GitLab OAuth creds are set", got)
		}
	})

	// Each partial trio (exactly one or two of the three set) must error,
	// covering the all-three-or-error guard on every missing-field branch.
	for _, tc := range []struct {
		name                             string
		clientID, clientSecret, callback string
	}{
		{"only client_id", "cid", "", ""},
		{"only client_secret", "", "csec", ""},
		{"only callback", "", "", "https://ex/cb"},
		{"missing callback", "cid", "csec", ""},
		{"missing client_secret", "cid", "", "https://ex/cb"},
		{"missing client_id", "", "csec", "https://ex/cb"},
	} {
		t.Run("partial config errors: "+tc.name, func(t *testing.T) {
			got, err := resolveGitLabOAuth(base, tc.clientID, tc.clientSecret, tc.callback)
			if err == nil {
				t.Fatalf("err = nil, want all-three-or-error rejection for %s", tc.name)
			}
			if got != nil {
				t.Errorf("client = %+v, want nil on misconfiguration", got)
			}
		})
	}

	t.Run("all three set but no base URL → error", func(t *testing.T) {
		got, err := resolveGitLabOAuth("", "cid", "csec", "https://ex/cb")
		if err == nil {
			t.Fatal("err = nil, want error when the GitLab OAuth creds are set but FISHHAWKD_GITLAB_BASE_URL is empty (no host to reach)")
		}
		if got != nil {
			t.Errorf("client = %+v, want nil", got)
		}
	})

	t.Run("all three + base URL → constructed client on the base host", func(t *testing.T) {
		got, err := resolveGitLabOAuth(base, "cid", "csec", "https://ex/cb")
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if got == nil {
			t.Fatal("client = nil, want a constructed *auth.GitLabOAuth")
		}
		// The authorize URL is hosted on the configured base (the endpoint
		// host is FISHHAWKD_GITLAB_BASE_URL), and requests the read_api scope.
		authURL := got.AuthorizeURL("state-1")
		if !strings.HasPrefix(authURL, base+"/oauth/authorize") {
			t.Errorf("AuthorizeURL = %q, want prefixed by %s/oauth/authorize", authURL, base)
		}
		if !strings.Contains(authURL, "scope=read_api") {
			t.Errorf("AuthorizeURL = %q, want scope=read_api", authURL)
		}
	})
}

// TestServeWiresGitLabOAuthConfig drives runServe ITSELF to pin the
// production-reachability boundary the earlier vacuous form only claimed to
// cover (E44.22 / #2109 fix-up). That form assigned resolveGitLabOAuth's result
// to a LOCAL anonymous struct — never touching runServe, env parsing, or the
// real Config wiring — so it would have passed even if runServe never set
// cfg.GitLabOAuth. Here a full GitLab OAuth trio + base URL flows env/flag →
// validate → construct → cfg.GitLabOAuth through the actual boot path (proven by
// the "gitlab oauth sign-in configured" startup log emitted only from that
// assignment branch in serve.go), and a partial trio aborts startup at the
// misconfigured-refusal branch BEFORE the flow is wired. bootstrapAbortFlag
// halts the boot at the invalid review-resolution AFTER the GitLab OAuth block,
// so the full-trio log line is observable.
func TestServeWiresGitLabOAuthConfig(t *testing.T) {
	t.Run("full trio is validated, constructed, and wired", func(t *testing.T) {
		code, log := serveWithProfile(t,
			"-gitlab-base-url", "https://gitlab.example.com",
			"-gitlab-oauth-client-id", "cid",
			"-gitlab-oauth-client-secret", "csec",
			"-gitlab-oauth-callback-url", "https://ex/cb",
			bootstrapAbortFlag)
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d (startup aborts at the invalid review-resolution AFTER the GitLab OAuth block); log:\n%s", code, exitFailure, log)
		}
		if !strings.Contains(log, "gitlab oauth sign-in configured") {
			t.Errorf("a complete GitLab OAuth trio did not wire cfg.GitLabOAuth through runServe (missing the sign-in-configured log); /v0/auth/gitlab/* would stay 503. log:\n%s", log)
		}

		// The log above proves the client was CONSTRUCTED, but it is now guarded
		// on cfg.GitLabOAuth (the field the routes read) rather than the local
		// var — so deleting `cfg.GitLabOAuth = gitlabOAuth` in runServe stops the
		// log AND fails the assertion above. Beyond that, exercise the ROUTE that
		// consumes the field so the Config field — not a bare non-nil check — is
		// the load-bearing observation (#2109 fix-up): build a server from a
		// Config carrying the SAME resolveGitLabOAuth-constructed client runServe
		// wires and drive GET /v0/auth/gitlab/login. A wired field 302-redirects
		// to the authorize URL and sets the state cookie; a nil field (the
		// deleted-assignment regression) would 503 oauth_unconfigured.
		oauth, err := resolveGitLabOAuth("https://gitlab.example.com", "cid", "csec", "https://ex/cb")
		if err != nil {
			t.Fatalf("resolveGitLabOAuth: %v", err)
		}
		srv := server.New(server.Config{Addr: "127.0.0.1:0", GitLabOAuth: oauth})
		req := httptest.NewRequest(http.MethodGet, "/v0/auth/gitlab/login", nil)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusFound {
			t.Fatalf("GET /v0/auth/gitlab/login with the wired cfg.GitLabOAuth = %d, want 302 (a nil field would 503 oauth_unconfigured):\n%s", w.Code, w.Body.String())
		}
		var stateCookie *http.Cookie
		for _, c := range w.Result().Cookies() {
			if c.Name == authpkg.StateCookieName {
				stateCookie = c
			}
		}
		if stateCookie == nil {
			t.Error("GET /v0/auth/gitlab/login did not set the OAuth state cookie; cfg.GitLabOAuth did not reach the route")
		}
	})

	t.Run("partial trio aborts startup with the misconfigured refusal", func(t *testing.T) {
		code, log := serveWithProfile(t,
			"-gitlab-base-url", "https://gitlab.example.com",
			"-gitlab-oauth-client-id", "cid",
			// client-secret and callback deliberately omitted → all-three-or-error.
			bootstrapAbortFlag)
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d (a partial GitLab OAuth trio must refuse to boot); log:\n%s", code, exitFailure, log)
		}
		if !strings.Contains(log, "gitlab oauth misconfigured") {
			t.Errorf("partial GitLab OAuth trio did not emit the misconfigured refusal from runServe; log:\n%s", log)
		}
		if strings.Contains(log, "gitlab oauth sign-in configured") {
			t.Errorf("a partial trio must NOT wire the sign-in flow; log:\n%s", log)
		}
	})

	// A GitLab-ONLY deployment (a database + GitLab OAuth, NO GitHub OAuth) must
	// build the membership resolver — the #2109 fix-up decoupled it from the
	// GitHub OAuth block. Before the fix cfg.AuthMembership stayed nil here, so
	// /v0/auth/gitlab/callback denied every sign-in with a nil-resolver 503 even
	// though cfg.GitLabOAuth was built. The "membership resolver configured" log
	// fires only from that construction branch, so its presence — with NO
	// "github oauth sign-in configured" line — proves the resolver is wired
	// independent of GitHub OAuth.
	t.Run("gitlab-only deployment with a database wires the membership resolver", func(t *testing.T) {
		url := pgtest.NewURL(t)
		code, log := serveWithProfile(t,
			"-db", url,
			"-gitlab-base-url", "https://gitlab.example.com",
			"-gitlab-oauth-client-id", "cid",
			"-gitlab-oauth-client-secret", "csec",
			"-gitlab-oauth-callback-url", "https://ex/cb",
			bootstrapAbortFlag)
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
		}
		if strings.Contains(log, "github oauth sign-in configured") {
			t.Fatalf("test drove a GitLab-only deployment but GitHub OAuth was configured; log:\n%s", log)
		}
		if !strings.Contains(log, "membership resolver configured") {
			t.Errorf("a GitLab-only deployment with a database did not build the membership resolver; the gitlab callback would 503 on a nil resolver. log:\n%s", log)
		}
		if !strings.Contains(log, "gitlab oauth sign-in configured") {
			t.Errorf("gitlab sign-in flow not wired in a GitLab-only deployment; log:\n%s", log)
		}
	})
}

// EMU enterprise auto-join is ON exactly for a data-resident GHEC OAuth
// endpoint — the posture the serve wiring derives from the already-parsed
// endpoint config, with no new flag.
func TestEMUPostureFromGitHubEndpoints(t *testing.T) {
	ghec := resolveGitHubEndpoints("", "",
		"https://acme.ghe.com/login/oauth/authorize", "", "", "")
	if !authpkg.IsEMUOAuthHost(ghec.OAuth.AuthorizeURL) {
		t.Error("data-resident GHEC authorize URL did not yield EMU posture")
	}
	for _, authorize := range []string{
		"", // github.com default
		"https://github.com/login/oauth/authorize",
		"https://ghes.example.com/login/oauth/authorize",
	} {
		ep := resolveGitHubEndpoints("", "", authorize, "", "", "")
		if authpkg.IsEMUOAuthHost(ep.OAuth.AuthorizeURL) {
			t.Errorf("authorize URL %q yielded EMU posture, want off", authorize)
		}
	}
}

// identityProviderTokenIsNil reports whether the constructed provider's
// unexported REST-read token accessor is nil. It reads (never invokes) the
// field via reflection so the passthrough assertion needs no exported test
// hook on the identity package.
func identityProviderTokenIsNil(t *testing.T, p identity.IdentityProvider) bool {
	t.Helper()
	gh, ok := p.(*identity.GitHubIdentityProvider)
	if !ok {
		t.Fatalf("provider = %T, want *identity.GitHubIdentityProvider", p)
	}
	f := reflect.ValueOf(gh).Elem().FieldByName("token")
	if !f.IsValid() {
		t.Fatal("GitHubIdentityProvider has no token field; passthrough test is stale")
	}
	return f.IsNil()
}

// identityProviderClientSecret reads the constructed provider's unexported
// clientSecret via reflection (#4627), mirroring identityProviderTokenIsNil,
// so the secret-threading assertion needs no exported test hook.
func identityProviderClientSecret(t *testing.T, p identity.IdentityProvider) string {
	t.Helper()
	gh, ok := p.(*identity.GitHubIdentityProvider)
	if !ok {
		t.Fatalf("provider = %T, want *identity.GitHubIdentityProvider", p)
	}
	f := reflect.ValueOf(gh).Elem().FieldByName("clientSecret")
	if !f.IsValid() {
		t.Fatal("GitHubIdentityProvider has no clientSecret field; secret-threading test is stale")
	}
	return f.String()
}

// identityProviderBaseURLs reads the constructed provider's unexported
// apiBaseURL / oauthBaseURL via reflection (E44.2 / #1826), so the endpoint-
// override wiring assertion needs no exported test hook on identity.
func identityProviderBaseURLs(t *testing.T, p identity.IdentityProvider) struct{ api, oauth string } {
	t.Helper()
	gh, ok := p.(*identity.GitHubIdentityProvider)
	if !ok {
		t.Fatalf("provider = %T, want *identity.GitHubIdentityProvider", p)
	}
	v := reflect.ValueOf(gh).Elem()
	api := v.FieldByName("apiBaseURL")
	oauth := v.FieldByName("oauthBaseURL")
	if !api.IsValid() || !oauth.IsValid() {
		t.Fatal("GitHubIdentityProvider missing apiBaseURL/oauthBaseURL fields; base-URL test is stale")
	}
	return struct{ api, oauth string }{api.String(), oauth.String()}
}

// fakeTokenProvider is a non-nil githubapp.TokenProvider for the wiring seam
// test. TestResolveOperatorRepoToken only asserts accessor nil-ness at
// construction, so Token is never invoked.
type fakeTokenProvider struct{}

func (fakeTokenProvider) Token(context.Context, int64) (string, error) { return "tok", nil }

// TestResolveOperatorRepoToken pins the serve-construction seam the
// fake-driven server tests cannot reach (E39.10 / #1753, same lesson as
// resolveRefinementRepo): the operator-repo REST-read accessor is non-nil
// exactly when a GitHub client + TokenProvider + an "owner/name" operator
// repo are all present, and nil (→ anonymous reads) when any is absent or the
// repo is malformed. The current serve wiring passed nil here, which is the
// defect this asserts against.
func TestResolveOperatorRepoToken(t *testing.T) {
	gh := &githubclient.Client{}
	var tokens githubapp.TokenProvider = fakeTokenProvider{}

	if acc := resolveOperatorRepoToken(gh, tokens, "kuhlman-labs/fishhawk"); acc == nil {
		t.Error("resolveOperatorRepoToken with gh+tokens+repo returned nil accessor, want non-nil")
	}

	nilCases := []struct {
		name   string
		gh     *githubclient.Client
		tokens githubapp.TokenProvider
		repo   string
	}{
		{"gh nil", nil, tokens, "kuhlman-labs/fishhawk"},
		{"tokens nil", gh, nil, "kuhlman-labs/fishhawk"},
		{"repo empty", gh, tokens, ""},
		{"repo no slash", gh, tokens, "fishhawk"},
		{"repo empty owner", gh, tokens, "/fishhawk"},
		{"repo empty name", gh, tokens, "kuhlman-labs/"},
		{"repo extra slash", gh, tokens, "kuhlman-labs/fishhawk/extra"},
	}
	for _, tc := range nilCases {
		t.Run(tc.name, func(t *testing.T) {
			if acc := resolveOperatorRepoToken(tc.gh, tc.tokens, tc.repo); acc != nil {
				t.Errorf("resolveOperatorRepoToken(%s) = non-nil accessor, want nil (fail-closed → anonymous reads)", tc.name)
			}
		})
	}
}

// TestResolveGitLabClient covers the FISHHAWKD_GITLAB_BASE_URL /
// FISHHAWKD_GITLAB_TOKEN all-or-warn gate (ADR-058 #1856), mirroring the jira
// gating: both set constructs the client (no warn); exactly one set leaves the
// provider disabled with partial=true so the caller warns naming both vars;
// both empty is simply-unconfigured (nil client, no warn).
func TestResolveGitLabClient(t *testing.T) {
	t.Run("both set constructs the client", func(t *testing.T) {
		client, partial := resolveGitLabClient("https://gitlab.com", "glpat-tok")
		if client == nil {
			t.Fatal("client = nil with both base URL and token set, want a constructed client")
		}
		if partial {
			t.Error("partial = true with a complete config, want false")
		}
	})
	t.Run("only base URL is a partial config (disabled + warn)", func(t *testing.T) {
		client, partial := resolveGitLabClient("https://gitlab.com", "")
		if client != nil {
			t.Errorf("client = %v with token missing, want nil (disabled)", client)
		}
		if !partial {
			t.Error("partial = false with only the base URL set, want true so the caller warns")
		}
	})
	t.Run("only token is a partial config (disabled + warn)", func(t *testing.T) {
		client, partial := resolveGitLabClient("", "glpat-tok")
		if client != nil {
			t.Errorf("client = %v with base URL missing, want nil (disabled)", client)
		}
		if !partial {
			t.Error("partial = false with only the token set, want true so the caller warns")
		}
	})
	t.Run("both empty is unconfigured (no client, no warn)", func(t *testing.T) {
		client, partial := resolveGitLabClient("", "")
		if client != nil {
			t.Errorf("client = %v with nothing set, want nil", client)
		}
		if partial {
			t.Error("partial = true with nothing set, want false (not a misconfiguration)")
		}
	})
}

// gitlabBranchServer is a TLS httptest server answering the single
// Repository-branch read GetBranchSHA issues, counting requests (atomic) and
// recording the PRIVATE-TOKEN it saw. It mirrors the forge/gitlab package's
// countingBranchServer so the serve-seam test can observe which host
// resolveGitLabForge's constructed adapter actually reaches — proving the
// per-installation resolver + allowlist opts are forwarded, not dropped. TLS so
// a resolved base passes account.ValidateResolvedBaseURL's https requirement.
func gitlabBranchServer(t *testing.T) (*httptest.Server, *int64, *string) {
	t.Helper()
	var count int64
	var gotToken string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v4/projects/42/repository/branches/{branch}", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&count, 1)
		gotToken = r.Header.Get("PRIVATE-TOKEN")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"name":"main","commit":{"id":"deadbeef"}}`)
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	return srv, &count, &gotToken
}

// mustHostname returns rawURL's host with any port stripped — the shape
// account.HostAllowed matches an allowlist entry against.
func mustHostname(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse %q: %v", rawURL, err)
	}
	return u.Hostname()
}

// TestResolveGitLabForge pins the gated registration of the gitlab
// forge.Forge adapter (ADR-058 / E45.5, #1859): a complete config
// (both base URL and token) yields a registerable "gitlab" adapter, and any
// partial/empty config yields nil so the forge registry is left without a
// gitlab entry. The both-set case also drives the adapter through
// forge.Register / forge.Get to prove it is dispatchable under the id the
// registry keys it on.
func TestResolveGitLabForge(t *testing.T) {
	t.Run("both set constructs a registerable adapter", func(t *testing.T) {
		glForge := resolveGitLabForge("https://gitlab.com", "glpat-tok")
		if glForge == nil {
			t.Fatal("adapter = nil with both base URL and token set, want a constructed adapter")
		}
		if glForge.Name() != "gitlab" {
			t.Errorf("Name() = %q, want gitlab", glForge.Name())
		}
		// Dispatchable through the registry under "gitlab".
		forge.Register(glForge)
		got, err := forge.Get("gitlab")
		if err != nil {
			t.Fatalf("forge.Get(gitlab) after register: %v", err)
		}
		if got.Name() != "gitlab" {
			t.Errorf("resolved forge Name() = %q, want gitlab", got.Name())
		}
	})
	t.Run("only base URL is not registered", func(t *testing.T) {
		if glForge := resolveGitLabForge("https://gitlab.com", ""); glForge != nil {
			t.Errorf("adapter = %v with token missing, want nil (not registered)", glForge)
		}
	})
	t.Run("only token is not registered", func(t *testing.T) {
		if glForge := resolveGitLabForge("", "glpat-tok"); glForge != nil {
			t.Errorf("adapter = %v with base URL missing, want nil (not registered)", glForge)
		}
	})
	t.Run("both empty is not registered", func(t *testing.T) {
		if glForge := resolveGitLabForge("", ""); glForge != nil {
			t.Errorf("adapter = %v with nothing set, want nil (not registered)", glForge)
		}
	})
	t.Run("threads per-installation resolver + allowlist options", func(t *testing.T) {
		// The variadic opts (E44.16 / #2094) plumb the per-installation base-URL
		// resolver + host allowlist onto the underlying factory. A non-nil +
		// Name()=="gitlab" assertion is VACUOUS for this seam — it would pass
		// unchanged if resolveGitLabForge silently DROPPED the opts. So drive a
		// real scope-taking forge op through the constructed adapter and observe
		// the outbound host: if WithResolveBaseURL is dropped the request lands
		// on the deployment default instead of the resolved host, and if
		// WithAllowedInstallationHosts is dropped a reachable-but-disallowed
		// resolved host is admitted instead of failing closed. The forge-package
		// tests pin the resolver→client→outbound-host contract itself; this pins
		// that serve.go's helper actually forwards the opts into it.

		// Forwarded resolver → the outbound request lands on the RESOLVED host.
		resolvedSrv, resolvedCount, _ := gitlabBranchServer(t)
		defaultSrv, defaultCount, _ := gitlabBranchServer(t)
		glForge := resolveGitLabForge(defaultSrv.URL, "glpat-tok",
			forgegitlab.WithHTTPClient(resolvedSrv.Client()),
			forgegitlab.WithResolveBaseURL(func(context.Context, string) (string, error) { return resolvedSrv.URL, nil }),
			forgegitlab.WithAllowedInstallationHosts([]string{mustHostname(t, resolvedSrv.URL)}))
		if glForge == nil || glForge.Name() != "gitlab" {
			t.Fatalf("adapter = %v, want a constructed gitlab adapter", glForge)
		}
		if _, _, err := glForge.GetBranchSHA(context.Background(),
			forge.FromRef("gitlab:42"), forge.RepoRef{}, "main"); err != nil {
			t.Fatalf("GetBranchSHA: %v", err)
		}
		if got := atomic.LoadInt64(resolvedCount); got != 1 {
			t.Errorf("resolved host received %d requests, want 1 (WithResolveBaseURL must reach the factory through resolveGitLabForge)", got)
		}
		if got := atomic.LoadInt64(defaultCount); got != 0 {
			t.Errorf("default host received %d requests, want 0 (a forwarded override wins)", got)
		}

		// Forwarded allowlist → a reachable-but-disallowed resolved host FAILS
		// CLOSED. resolvedSrv is reachable, so WITHOUT the allowlist opt this op
		// would succeed; a non-matching allowlist must make it error and ship
		// no request (no token to the disallowed host).
		disSrv, disCount, disToken := gitlabBranchServer(t)
		glForge = resolveGitLabForge("https://gitlab.com", "glpat-tok",
			forgegitlab.WithHTTPClient(disSrv.Client()),
			forgegitlab.WithResolveBaseURL(func(context.Context, string) (string, error) { return disSrv.URL, nil }),
			forgegitlab.WithAllowedInstallationHosts([]string{"not-the-resolved-host.example"}))
		_, _, err := glForge.GetBranchSHA(context.Background(),
			forge.FromRef("gitlab:42"), forge.RepoRef{}, "main")
		if err == nil {
			t.Fatal("GetBranchSHA succeeded on a disallowed resolved host, want fail-closed (WithAllowedInstallationHosts must reach the factory through resolveGitLabForge)")
		}
		if got := atomic.LoadInt64(disCount); got != 0 {
			t.Errorf("disallowed host received %d requests, want 0 (token must never ship past the allowlist)", got)
		}
		if *disToken != "" {
			t.Errorf("disallowed host saw PRIVATE-TOKEN = %q, want empty (fail-closed before the token ships)", *disToken)
		}
	})
	t.Run("nil resolver option is a backward-compatible no-op", func(t *testing.T) {
		// installationBaseURLResolver(nil, …) returns a nil hook; passing it
		// through WithResolveBaseURL must leave a working deployment-default
		// adapter (not panic, not fail).
		glForge := resolveGitLabForge("https://gitlab.com", "glpat-tok",
			forgegitlab.WithResolveBaseURL(installationBaseURLResolver(nil, "gitlab")))
		if glForge == nil {
			t.Fatal("adapter = nil with a nil resolver hook, want a deployment-default adapter")
		}
	})
}

// TestLoadConventionsOverride covers the FISHHAWKD_WORKMGMT_CONVENTIONS
// startup override (ADR-058 #1856), retained as the per-repo loader's
// break-glass fallback (#2022): an empty path is a no-op (nil func, nil
// error — the loader falls to Default()); an unreadable path fails fast with
// an error naming the path; an invalid document STILL fails startup fast
// with an error naming the path + parse cause; a valid file returns the
// break-glass func serving the parsed conventions.
func TestLoadConventionsOverride(t *testing.T) {
	t.Run("empty path is a no-op", func(t *testing.T) {
		loader, err := loadConventionsOverride("")
		if err != nil {
			t.Fatalf("loadConventionsOverride(\"\") err = %v, want nil", err)
		}
		if loader != nil {
			t.Error("loader != nil for an empty path, want nil (no override)")
		}
	})

	t.Run("unreadable path fails fast naming the path", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "does-not-exist.yaml")
		loader, err := loadConventionsOverride(missing)
		if err == nil {
			t.Fatal("err = nil for a missing file, want a read failure")
		}
		if loader != nil {
			t.Error("loader != nil on a read failure, want nil")
		}
		if !strings.Contains(err.Error(), missing) {
			t.Errorf("err = %v, want it to name the path %q", err, missing)
		}
	})

	t.Run("invalid document fails fast naming path and parse cause", func(t *testing.T) {
		bad := filepath.Join(t.TempDir(), "bad.yaml")
		// A structurally-invalid conventions doc: missing the required
		// spec_version/types, so workmgmt.Parse returns a typed error.
		if werr := os.WriteFile(bad, []byte("provider: gitlab\n"), 0o600); werr != nil {
			t.Fatalf("write bad file: %v", werr)
		}
		loader, err := loadConventionsOverride(bad)
		if err == nil {
			t.Fatal("err = nil for an invalid document, want a parse failure")
		}
		if loader != nil {
			t.Error("loader != nil on a parse failure, want nil")
		}
		if !strings.Contains(err.Error(), bad) {
			t.Errorf("err = %v, want it to name the path %q", err, bad)
		}
	})

	t.Run("valid file returns the parsed break-glass conventions", func(t *testing.T) {
		good := filepath.Join(t.TempDir(), "work-management.yaml")
		doc := "spec_version: work-management-v0\n" +
			"provider: gitlab\n" +
			"gitlab:\n" +
			"  project: group/subgroup/app\n" +
			"required_fields: [Summary, Done-means, complexity]\n" +
			"types: {feature: {body_skeleton: [Summary]}}\n"
		if werr := os.WriteFile(good, []byte(doc), 0o600); werr != nil {
			t.Fatalf("write good file: %v", werr)
		}
		loader, err := loadConventionsOverride(good)
		if err != nil {
			t.Fatalf("loadConventionsOverride(valid) err = %v, want nil", err)
		}
		if loader == nil {
			t.Fatal("loader = nil for a valid file, want the break-glass func")
		}
		conv, ok := loader()
		if !ok {
			t.Fatal("loader() ok = false, want true (override present)")
		}
		if conv.Provider != workmgmtgitlab.ProviderName {
			t.Errorf("Provider = %q, want %q (parsed from the override file)", conv.Provider, workmgmtgitlab.ProviderName)
		}
		if conv.GitLab == nil || conv.GitLab.Project != "group/subgroup/app" {
			t.Errorf("GitLab = %+v, want the parsed project override", conv.GitLab)
		}
	})
}

// TestBuildRepoConventionsLoader_OverrideAsFallback pins the #2022 wiring
// contract: buildRepoConventionsLoader assembles the per-repo loader with the
// break-glass override as its fallback, so on a deployment with no accounts
// database (nil resolver) and no registered forges a filing resolves the
// override conventions — and with no override, workmgmt.Default(). Together
// with TestLoadConventionsOverride's invalid-document branch this covers the
// serve.go contract that a broken override still fails startup fail-fast
// while a healthy one only surfaces when per-repo resolution falls through.
func TestBuildRepoConventionsLoader_OverrideAsFallback(t *testing.T) {
	srv := server.New(server.Config{})

	override := workmgmt.Default()
	override.Provider = workmgmtgitlab.ProviderName
	override.GitLab = &workmgmt.GitLabConnection{Project: "group/app"}
	loader := buildRepoConventionsLoader(srv, nil, func() (workmgmt.Conventions, bool) { return override, true }, nil)
	conv, err := loader.Load(context.Background(), "acme/widgets")
	if err != nil {
		t.Fatalf("Load err = %v, want nil", err)
	}
	if conv.Provider != workmgmtgitlab.ProviderName {
		t.Errorf("Provider = %q, want %q (the break-glass override must be the fallback)", conv.Provider, workmgmtgitlab.ProviderName)
	}

	noOverride := buildRepoConventionsLoader(srv, nil, nil, nil)
	conv, err = noOverride.Load(context.Background(), "acme/widgets")
	if err != nil {
		t.Fatalf("Load (no override) err = %v, want nil", err)
	}
	if conv.Provider != workmgmt.Default().Provider {
		t.Errorf("Provider = %q, want the Default() provider %q", conv.Provider, workmgmt.Default().Provider)
	}

	// The same loader's Resolve (installed as the conventionsResolver seam,
	// ADR-114 / #4626) names the nil-resolver fall-through and the fallback
	// kind instead of returning a silent default.
	res, err := loader.Resolve(context.Background(), "acme/widgets")
	if err != nil {
		t.Fatalf("Resolve err = %v, want nil", err)
	}
	if res.State != server.ConventionsStateDegraded || res.DegradedReason != server.ConventionsDegradedProviderResolverUnconfigured || res.Fallback != server.ConventionsFallbackDeploymentOverride {
		t.Errorf("Resolve = {state %q, reason %q, fallback %q}, want {degraded, provider_resolver_unconfigured, deployment_override}",
			res.State, res.DegradedReason, res.Fallback)
	}
	if res, err = noOverride.Resolve(context.Background(), "acme/widgets"); err != nil || res.Fallback != server.ConventionsFallbackShippedDefault {
		t.Errorf("Resolve (no override) = {fallback %q}, %v, want shipped_default, nil", res.Fallback, err)
	}
}

// TestServe_WorkMgmtAllowedDestinations pins the E44.14 / #2090 boot wiring
// by driving runServe ITSELF: a MALFORMED
// FISHHAWKD_WORKMGMT_ALLOWED_DESTINATIONS FAILS startup with an error naming
// the variable — it must never log-and-continue or degrade to an empty
// (strict) allow-list, because a typo silently reverting to strict would
// masquerade as the security posture working while breaking a legitimate
// cross-namespace deployment. A well-formed value is accepted and startup
// proceeds past the guard (aborting later at the deliberately-invalid
// --review-resolution), proving the value was parsed rather than rejected.
// That the parsed value reaches the loader is compile-enforced by
// buildRepoConventionsLoader's signature and behaviorally covered by
// server.TestConventionsLoader_DestinationAllowListed.
func TestServe_WorkMgmtAllowedDestinations(t *testing.T) {
	t.Run("malformed value fails boot", func(t *testing.T) {
		for _, raw := range []string{"acme:github_projects", "acme:bitbucket:acme", ":github_projects:acme"} {
			code, log := serveWithProfile(t, "-workmgmt-allowed-destinations", raw)
			if code != exitFailure {
				t.Fatalf("runServe(%q) exit = %d, want %d (a malformed allow-list must fail boot); log:\n%s", raw, code, exitFailure, log)
			}
			if !strings.Contains(log, "FISHHAWKD_WORKMGMT_ALLOWED_DESTINATIONS") {
				t.Errorf("runServe(%q) log does not name the offending variable:\n%s", raw, log)
			}
			if !strings.Contains(log, raw) {
				t.Errorf("runServe(%q) log does not name the offending entry:\n%s", raw, log)
			}
		}
	})

	t.Run("well-formed value is accepted at boot", func(t *testing.T) {
		code, log := serveWithProfile(t,
			"-workmgmt-allowed-destinations", "acme:github_projects:enterprise,acme:jira:FISH",
			bootstrapAbortFlag)
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d (startup aborts at the invalid --review-resolution, AFTER the allow-list guard); log:\n%s", code, exitFailure, log)
		}
		if strings.Contains(log, "invalid FISHHAWKD_WORKMGMT_ALLOWED_DESTINATIONS") {
			t.Errorf("a well-formed allow-list was rejected at boot:\n%s", log)
		}
		if !strings.Contains(log, "review-resolution") {
			t.Errorf("startup did not reach the later --review-resolution guard, so the allow-list guard was not passed:\n%s", log)
		}
	})
}

// TestWebhookStoreNeeded pins the delivery-store gating (E45.6 / #1860):
// the shared webhook delivery store is created when EITHER forge's
// webhook secret is set — including the GitLab-only case, which the
// prior GitHub-secret-only gate would have skipped — and NOT created
// when neither is set. The GitHub-only case stays unchanged.
func TestWebhookStoreNeeded(t *testing.T) {
	cases := []struct {
		name         string
		githubSecret string
		gitlabSecret string
		alert        bool
		want         bool
	}{
		{"neither", "", "", false, false},
		{"github-only", "gh", "", false, true},
		{"gitlab-only", "", "gl", false, true},
		{"both", "gh", "gl", false, true},
		// E35.4 / #1601 approval condition 1: alert sources alone need the
		// store (the alert ingress's replay nonce lives there).
		{"alert-sources-only", "", "", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := webhookStoreNeeded(tc.githubSecret, tc.gitlabSecret, tc.alert); got != tc.want {
				t.Errorf("webhookStoreNeeded(%q,%q,%v) = %v, want %v",
					tc.githubSecret, tc.gitlabSecret, tc.alert, got, tc.want)
			}
		})
	}
}

// TestNewWebhookDeliveryStore pins that the delivery-store CONSTRUCTION
// (not just the webhookStoreNeeded predicate) consults both forge secrets:
// a GitLab-only-secret deployment gets a store just as a GitHub-only one
// does, neither-secret gets nil, and a pool selects the Postgres store with
// its evictor handle (E45.6 binding condition 2 / concern 4). Testing the
// extracted constructor closes most of the "runServe re-inlines a
// GitHub-only gate" seam the predicate test alone left open.
func TestNewWebhookDeliveryStore(t *testing.T) {
	const retention = time.Hour
	// A zero-value pool is non-nil; NewPostgresStore only stores the
	// pointer, so no DB connection is needed to exercise store selection.
	pool := &pgxpool.Pool{}

	cases := []struct {
		name         string
		pool         *pgxpool.Pool
		githubSecret string
		gitlabSecret string
		alert        bool
		wantStore    bool
		wantEvictor  bool
	}{
		{"neither-secret-no-store", nil, "", "", false, false, false},
		{"neither-secret-no-store-with-pool", pool, "", "", false, false, false},
		{"github-only-memory", nil, "gh", "", false, true, false},
		{"gitlab-only-memory", nil, "", "gl", false, true, false},
		{"gitlab-only-postgres", pool, "", "gl", false, true, true},
		{"both-postgres", pool, "gh", "gl", false, true, true},
		// E35.4 / #1601 approval condition 1: a sources-file-only deployment
		// (no GitHub/GitLab webhook secret) still gets the delivery store, on
		// the same Postgres-vs-memory selection and evictor wiring, so a
		// configured alert ingress never answers a permanent 503 for want of
		// its replay nonce.
		{"alert-sources-only-memory", nil, "", "", true, true, false},
		{"alert-sources-only-postgres", pool, "", "", true, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, evictor := newWebhookDeliveryStore(tc.pool, tc.githubSecret, tc.gitlabSecret, tc.alert, retention)
			if (store != nil) != tc.wantStore {
				t.Errorf("store != nil = %v, want %v", store != nil, tc.wantStore)
			}
			if (evictor != nil) != tc.wantEvictor {
				t.Errorf("evictor != nil = %v, want %v", evictor != nil, tc.wantEvictor)
			}
			// The Postgres path must return the SAME object for both
			// returns so the evictor is wired to the live store.
			if tc.wantEvictor {
				var _ webhook.DeliveryStore = evictor
				if store != webhook.DeliveryStore(evictor) {
					t.Errorf("postgres path: store and evictor differ; evictor must be the store")
				}
			}
		})
	}
}

// --- Alert trigger ingress: serve wiring (E35.4 / #1601, ADR-053) -----------

// alertSecret is a 32-byte (MinSecretBytes) HMAC secret for the fixtures.
const alertSecret = "0123456789abcdef0123456789abcdef"

func writeAlertSources(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "alert-sources.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func alertGetenv(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

const twoAlertSources = `version: 1
sources:
  - id: grafana-prod
    secret_env: GRAFANA_SECRET
    repo: acme/shop
    auto_start: true
  - id: pagerduty
    secret_env: PD_SECRET
    repo: acme/shop
  - id: sentry
    secret_env: SENTRY_SECRET
    repo: acme/api
    auto_start: true
`

func twoAlertSourcesEnv() func(string) string {
	return alertGetenv(map[string]string{
		"GRAFANA_SECRET": alertSecret, "PD_SECRET": alertSecret, "SENTRY_SECRET": alertSecret,
	})
}

// TestResolveAlertTriggerConfig pins the startup contract: an empty path is
// the ingress OFF (zero sources) with the default 5m window; a valid file
// loads every source; and every malformed input FAILS rather than booting a
// half-configured ingress — one row per refusal.
func TestResolveAlertTriggerConfig(t *testing.T) {
	t.Run("empty path is ingress off with the default window", func(t *testing.T) {
		ac, err := resolveAlertTriggerConfig("", alerttrigger.DefaultReplayWindow.String(), alertGetenv(nil))
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if ac.Sources.Len() != 0 {
			t.Errorf("Sources.Len() = %d, want 0 (ingress off)", ac.Sources.Len())
		}
		if ac.Window != 5*time.Minute {
			t.Errorf("Window = %s, want 5m", ac.Window)
		}
	})

	t.Run("valid file loads every source", func(t *testing.T) {
		ac, err := resolveAlertTriggerConfig(writeAlertSources(t, twoAlertSources), "15m", twoAlertSourcesEnv())
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if got := strings.Join(ac.Sources.IDs(), ","); got != "grafana-prod,pagerduty,sentry" {
			t.Errorf("IDs = %q", got)
		}
		if ac.Window != 15*time.Minute {
			t.Errorf("Window = %s, want 15m (the inclusive upper bound)", ac.Window)
		}
	})

	// Each refusal is isolated: the window rows use NO sources file, so only
	// the window check can refuse them, and the file rows use a valid window.
	for _, tc := range []struct {
		name, file, window string
		env                map[string]string
		wantSubstr         string
	}{
		{"window zero", "", "0s", nil, "out of range"},
		{"window negative", "", "-1m", nil, "out of range"},
		{"window 16m", "", "16m", nil, "out of range"},
		{"window unparseable", "", "five minutes", nil, "not a duration"},
		{"missing file", "/nonexistent/alert-sources.yaml", "5m", nil, "FISHHAWKD_ALERT_SOURCES_FILE"},
		{"malformed yaml", "version: 1\nsources: [", "5m", nil, "FISHHAWKD_ALERT_SOURCES_FILE"},
		{"unknown key", "version: 1\nsources:\n  - id: a\n    secret_env: S\n    repo: o/n\n    bogus: 1\n", "5m",
			map[string]string{"S": alertSecret}, "bogus"},
		{"unset secret env", "version: 1\nsources:\n  - id: a\n    secret_env: S\n    repo: o/n\n", "5m", nil, "FISHHAWKD_ALERT_SOURCES_FILE"},
		{"short secret", "version: 1\nsources:\n  - id: a\n    secret_env: S\n    repo: o/n\n", "5m",
			map[string]string{"S": alertSecret[:31]}, "FISHHAWKD_ALERT_SOURCES_FILE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.file
			if path != "" && !strings.HasPrefix(path, "/nonexistent") {
				path = writeAlertSources(t, tc.file)
			}
			ac, err := resolveAlertTriggerConfig(path, tc.window, alertGetenv(tc.env))
			if err == nil {
				t.Fatalf("resolveAlertTriggerConfig = %+v, nil; want a startup failure", ac)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Errorf("error %q does not contain %q", err, tc.wantSubstr)
			}
			if strings.Contains(err.Error(), alertSecret[:31]) {
				t.Errorf("error %q echoes the secret", err)
			}
		})
	}
}

// TestServe_MalformedAlertSourcesFileFailsBoot drives runServe ITSELF: a
// malformed FISHHAWKD_ALERT_SOURCES_FILE fails startup naming the variable,
// and an out-of-range window does too — before anything dials a database.
//
// Both invocations also carry bootstrapAbortFlag, so with the alert guard
// deleted startup still aborts at the LATER --review-resolution check instead
// of booting a real listener; the log assertion is then what goes RED (the
// abort reason names review-resolution, not the alert configuration).
func TestServe_MalformedAlertSourcesFileFailsBoot(t *testing.T) {
	code, log := serveWithProfile(t, "-alert-sources-file", writeAlertSources(t, "version: 2\n"), bootstrapAbortFlag)
	if code != exitFailure {
		t.Fatalf("exit = %d, want %d; log:\n%s", code, exitFailure, log)
	}
	if !strings.Contains(log, "invalid alert trigger configuration") || !strings.Contains(log, "FISHHAWKD_ALERT_SOURCES_FILE") {
		t.Errorf("log does not name the alert sources failure:\n%s", log)
	}

	code, log = serveWithProfile(t, "-alert-replay-window", "20m", bootstrapAbortFlag)
	if code != exitFailure {
		t.Fatalf("window exit = %d, want %d; log:\n%s", code, exitFailure, log)
	}
	if !strings.Contains(log, "invalid alert trigger configuration") || !strings.Contains(log, "FISHHAWKD_ALERT_REPLAY_WINDOW") {
		t.Errorf("log does not name the replay window failure:\n%s", log)
	}
}

// TestWireAlertTrigger pins the cfg assignments and the startup log lines:
// the INFO names every configured source, the auto_start WARN names EXACTLY
// the sources with auto_start true, and each missing dependency gets its own
// WARN; with no sources nothing is wired or logged.
//
// Counterfactual: drop the `cfg.GitHub != nil` guard and the no-GitHub row's
// AlertSpecSource becomes a non-nil interface wrapping a nil client — RED.
func TestWireAlertTrigger(t *testing.T) {
	pool := &pgxpool.Pool{}
	gh := &githubclient.Client{}
	loaded, err := resolveAlertTriggerConfig(writeAlertSources(t, twoAlertSources), "5m", twoAlertSourcesEnv())
	if err != nil {
		t.Fatal(err)
	}

	t.Run("no sources wires and logs nothing", func(t *testing.T) {
		var buf bytes.Buffer
		cfg := server.Config{GitHub: gh}
		wireAlertTrigger(&cfg, alertTriggerConfig{Window: 7 * time.Minute}, pool, slog.New(slog.NewTextHandler(&buf, nil)))
		if cfg.AlertIncidents != nil || cfg.AlertSpecSource != nil || cfg.AlertSources.Len() != 0 {
			t.Errorf("ingress-off wiring assigned alert fields: %+v %+v", cfg.AlertIncidents, cfg.AlertSpecSource)
		}
		if cfg.AlertReplayWindow != 7*time.Minute {
			t.Errorf("AlertReplayWindow = %s, want 7m", cfg.AlertReplayWindow)
		}
		if buf.Len() != 0 {
			t.Errorf("ingress-off wiring logged:\n%s", buf.String())
		}
	})

	t.Run("fully wired", func(t *testing.T) {
		var buf bytes.Buffer
		cfg := server.Config{GitHub: gh, WebhookDeliveries: webhook.NewMemoryStore(time.Hour)}
		wireAlertTrigger(&cfg, loaded, pool, slog.New(slog.NewTextHandler(&buf, nil)))
		if cfg.AlertSources.Len() != 3 || cfg.AlertIncidents == nil || cfg.AlertSpecSource == nil {
			t.Fatalf("wired cfg = sources %d, incidents %v, spec source %v", cfg.AlertSources.Len(), cfg.AlertIncidents, cfg.AlertSpecSource)
		}
		log := buf.String()
		if !strings.Contains(log, `sources=grafana-prod,pagerduty,sentry`) {
			t.Errorf("INFO line does not name every source:\n%s", log)
		}
		if !strings.Contains(log, `auto_start_sources=grafana-prod,sentry`) {
			t.Errorf("auto_start WARN does not name exactly grafana-prod,sentry:\n%s", log)
		}
		if strings.Contains(log, "alert_store_unconfigured") {
			t.Errorf("fully wired ingress logged a missing dependency:\n%s", log)
		}
	})

	t.Run("no auto_start source logs no auto_start WARN", func(t *testing.T) {
		var buf bytes.Buffer
		ac, err := resolveAlertTriggerConfig(writeAlertSources(t, "version: 1\nsources:\n  - id: a\n    secret_env: S\n    repo: o/n\n"), "5m",
			alertGetenv(map[string]string{"S": alertSecret}))
		if err != nil {
			t.Fatal(err)
		}
		cfg := server.Config{GitHub: gh, WebhookDeliveries: webhook.NewMemoryStore(time.Hour)}
		wireAlertTrigger(&cfg, ac, pool, slog.New(slog.NewTextHandler(&buf, nil)))
		if strings.Contains(buf.String(), "AUTO-START") {
			t.Errorf("auto_start WARN logged for a source that omits auto_start:\n%s", buf.String())
		}
	})

	t.Run("missing dependencies each WARN", func(t *testing.T) {
		var buf bytes.Buffer
		cfg := server.Config{}
		wireAlertTrigger(&cfg, loaded, nil, slog.New(slog.NewTextHandler(&buf, nil)))
		if cfg.AlertIncidents != nil {
			t.Errorf("AlertIncidents = %v with no pool, want nil", cfg.AlertIncidents)
		}
		if cfg.AlertSpecSource != nil {
			t.Errorf("AlertSpecSource = %#v with no GitHub client, want a nil interface", cfg.AlertSpecSource)
		}
		log := buf.String()
		for _, want := range []string{"no database", "GitHub App is unconfigured", "no webhook delivery store"} {
			if !strings.Contains(log, want) {
				t.Errorf("log does not WARN %q:\n%s", want, log)
			}
		}
	})
}

// --- Regional cells: serve wiring (ADR-062, E44.7 / #1831) ------------------

// stubAccountQueries is a minimal account.RegionPinnerQueries so
// resolveRegionPin's "a database is configured" input can be supplied without
// a pool. It records the pin it was asked for.
type stubAccountQueries struct {
	calls []accountdb.PinAccountHomeRegionParams
}

func (s *stubAccountQueries) PinAccountHomeRegion(_ context.Context, arg accountdb.PinAccountHomeRegionParams) (accountdb.Account, error) {
	s.calls = append(s.calls, arg)
	return accountdb.Account{Provider: arg.Provider, AccountKey: arg.AccountKey, HomeRegion: arg.HomeRegion}, nil
}

func (s *stubAccountQueries) GetAccountByKey(_ context.Context, arg accountdb.GetAccountByKeyParams) (accountdb.Account, error) {
	return accountdb.Account{Provider: arg.Provider, AccountKey: arg.AccountKey}, nil
}

// TestResolveRegionPin_Postures covers every branch of the construction gate:
// the surface is built only when the region, the secret AND a query surface are
// all present, and each individual absence disables it.
func TestResolveRegionPin_Postures(t *testing.T) {
	q := &stubAccountQueries{}
	for _, tc := range []struct {
		name        string
		region      string
		secret      string
		queries     account.RegionPinnerQueries
		wantSecret  string
		wantEnabled bool
		wantLog     string
	}{
		{"all three set", "eu", "s3cret", q, "s3cret", true, "region-pin surface enabled"},
		{"region unset", "", "s3cret", q, "", false, "FISHHAWKD_HOME_REGION"},
		{"secret unset", "eu", "", q, "", false, "FISHHAWKD_HANDOFF_SECRET"},
		{"no database", "eu", "s3cret", nil, "", false, "FISHHAWKD_DATABASE_URL"},
		{"nothing set", "", "", nil, "", false, "FISHHAWKD_HOME_REGION"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf strings.Builder
			logger := slog.New(slog.NewTextHandler(&buf, nil))
			secret, pinner := resolveRegionPin(regionPinOptions{
				homeRegion:    tc.region,
				handoffSecret: tc.secret,
			}, tc.queries, logger)

			if secret != tc.wantSecret {
				t.Errorf("secret = %q, want %q", secret, tc.wantSecret)
			}
			if pinner.Enabled() != tc.wantEnabled {
				t.Errorf("pinner.Enabled() = %v, want %v", pinner.Enabled(), tc.wantEnabled)
			}
			if !tc.wantEnabled && pinner != nil {
				t.Errorf("pinner = %v, want nil when the surface is disabled", pinner)
			}
			if !strings.Contains(buf.String(), tc.wantLog) {
				t.Errorf("startup log = %q, want it to mention %q", buf.String(), tc.wantLog)
			}
		})
	}
}

// signedOnboardingRequest returns the routed onboarding GET carrying a handoff
// actually signed with secret — not a hand-built parameter set.
func signedOnboardingRequest(t *testing.T, secret, region string) *http.Request {
	t.Helper()
	signed, err := handoff.Sign(secret, handoff.Params{
		Provider:   "github",
		AccountKey: "acme",
		HomeRegion: region,
		ExpiresAt:  time.Now().Add(5 * time.Minute),
		Nonce:      "nonce-abcdef0123456789",
	})
	if err != nil {
		t.Fatalf("sign handoff: %v", err)
	}
	return httptest.NewRequest(http.MethodGet,
		server.RoutedOnboardingPath+"?"+signed.Encode(), nil)
}

// serveRegionPinResponse runs a signed routed request through a server whose
// region-pin config came from resolveRegionPin, i.e. exactly the wiring
// runServe performs.
func serveRegionPinResponse(t *testing.T, opts regionPinOptions, q account.RegionPinnerQueries, signSecret, signRegion string) *httptest.ResponseRecorder {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := server.Config{Logger: logger}
	cfg.HandoffSecret, cfg.RegionPinner = resolveRegionPin(opts, q, logger)

	rec := httptest.NewRecorder()
	server.New(cfg).Handler().ServeHTTP(rec, signedOnboardingRequest(t, signSecret, signRegion))
	return rec
}

// TestServeWiring_SecretSetRegionUnsetRefusesSignedRequest is the fail-closed
// behavioral assertion (binding condition 8). Asserting only that the pinner
// was not constructed would not prove the surface REFUSES rather than bypasses,
// so this sends a genuinely-signed handoff — one the configured secret would
// verify if the region were set — and asserts it is turned away.
func TestServeWiring_SecretSetRegionUnsetRefusesSignedRequest(t *testing.T) {
	const secret = "shared-cell-directory-secret"
	q := &stubAccountQueries{}

	rec := serveRegionPinResponse(t, regionPinOptions{
		homeRegion:    "", // the fail-closed input under test
		handoffSecret: secret,
	}, q, secret, "eu")

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d (a signed handoff must be REFUSED, not bypassed, when the cell region is unset); body: %s",
			rec.Code, http.StatusServiceUnavailable, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "region_pin_disabled") {
		t.Errorf("body = %s, want the region_pin_disabled error code", rec.Body.String())
	}
	if len(q.calls) != 0 {
		t.Errorf("PinAccountHomeRegion called %d times, want 0 — a disabled cell must not write", len(q.calls))
	}
}

// TestServeWiring_RegionSetSecretUnsetRefusesSignedRequest is the mirror
// fail-closed case: the cell knows its region but shares no secret, so it
// cannot verify a residency claim and must refuse rather than serve.
func TestServeWiring_RegionSetSecretUnsetRefusesSignedRequest(t *testing.T) {
	q := &stubAccountQueries{}

	rec := serveRegionPinResponse(t, regionPinOptions{
		homeRegion:    "eu",
		handoffSecret: "", // the fail-closed input under test
	}, q, "some-other-secret", "eu")

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusServiceUnavailable, rec.Body.String())
	}
	if len(q.calls) != 0 {
		t.Errorf("PinAccountHomeRegion called %d times, want 0", len(q.calls))
	}
}

// TestServeWiring_BothSetHonoursSignedRequest is the positive control: with
// both env values set the wiring really does construct a working surface, so
// the two refusals above are fail-closed behavior and not a dead route.
func TestServeWiring_BothSetHonoursSignedRequest(t *testing.T) {
	const secret = "shared-cell-directory-secret"
	q := &stubAccountQueries{}

	rec := serveRegionPinResponse(t, regionPinOptions{
		homeRegion:    "eu",
		handoffSecret: secret,
	}, q, secret, "eu")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if len(q.calls) != 1 {
		t.Fatalf("PinAccountHomeRegion called %d times, want exactly 1", len(q.calls))
	}
	got := q.calls[0]
	if got.Provider != "github" || got.AccountKey != "acme" || got.HomeRegion == nil || *got.HomeRegion != "eu" {
		t.Errorf("pin = %+v, want the identity carried by the signed handoff (github/acme/eu)", got)
	}
}

// TestInferenceAPIKey_RegionKeyWinsElseAnthropicKey pins the credential
// precedence for the region-scoped inference endpoint.
func TestInferenceAPIKey_RegionKeyWinsElseAnthropicKey(t *testing.T) {
	for _, tc := range []struct {
		name      string
		anthropic string
		region    string
		baseURL   string
		want      string
	}{
		// A region-scoped key with NO region endpoint is half-configured in the
		// direction that EGRESSES: the SDK would present it — and the review
		// text — to its global default endpoint. Fail closed.
		{"region key without a region endpoint", "deployment-key", "region-key", "", ""},
		{"falls back to the anthropic key on the default endpoint", "deployment-key", "", "", "deployment-key"},
		{"both empty", "", "", "", ""},
		// A custom endpoint with no region key must NOT receive the
		// deployment credential — that would ship a production secret (and
		// the review text it authenticates) to an operator-supplied host.
		{"no fallback to a custom endpoint", "deployment-key", "", "https://eu.inference.example.com", ""},
		{"region key still wins on a custom endpoint", "deployment-key", "region-key", "https://eu.inference.example.com", "region-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := planReviewerOptions{anthropicAPIKey: tc.anthropic, modelAPIKey: tc.region, modelBaseURL: tc.baseURL}
			if got := opts.inferenceAPIKey(); got != tc.want {
				t.Errorf("inferenceAPIKey() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestResolvePlanReviewers_DeploymentKeyNeverReachesCustomEndpoint is the
// behavioral half of the no-fallback rule: with a custom endpoint configured
// and NO region-scoped key, the reviewer must not present
// FISHHAWKD_ANTHROPIC_API_KEY — nor any ambient Anthropic credential — to that
// endpoint. Asserting the resolved string alone would not prove what the adapter
// puts on the wire, so this drives the real resolvePlanReviewers -> Default() ->
// Review path through an httptest endpoint and inspects the observed headers.
//
// It proves PRODUCTION behavior, not an environment-cleared artifact: an
// operator shell commonly exports ambient Anthropic credentials, so this SETS
// ANTHROPIC_API_KEY and ANTHROPIC_AUTH_TOKEN to distinct sentinels (never clears
// them). With the fix (anthropic.NewClient appending
// option.WithoutEnvironmentDefaults() on an empty key), the SDK autoloader is
// suppressed, so a request may legitimately reach the mock carrying NO
// credential — the security invariant is header-ABSENCE on the wire, not a
// request count or a NoCredentialsError. The assertion is therefore that neither
// the deployment key nor either ambient sentinel appears in any observed
// x-api-key / Authorization header.
func TestResolvePlanReviewers_DeploymentKeyNeverReachesCustomEndpoint(t *testing.T) {
	const (
		deploymentKey    = "deployment-anthropic-key"
		ambientAPIKey    = "ambient-api-key-sentinel"
		ambientAuthToken = "ambient-auth-token-sentinel"
	)
	// SET the ambient sources to distinct sentinels — the production posture —
	// rather than blanking them, so the test proves the autoloader is neutralized
	// and not merely that the host environment happened to be empty.
	t.Setenv("ANTHROPIC_API_KEY", ambientAPIKey)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", ambientAuthToken)

	var mu sync.Mutex
	var seenAPIKey, seenAuth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenAPIKey = append(seenAPIKey, r.Header.Get("x-api-key"))
		seenAuth = append(seenAuth, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_test","type":"message","role":"assistant",` +
			`"content":[{"type":"text","text":"{\"verdict\":\"approve\"}"}],` +
			`"model":"claude-sonnet-4-6","stop_reason":"end_turn",` +
			`"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer srv.Close()

	set, err := resolvePlanReviewers(planReviewerOptions{
		anthropicAPIKey:     deploymentKey,
		planReviewModel:     "claude-sonnet-4-6",
		planReviewMaxTokens: 1024,
		planReviewTimeout:   10 * time.Second,
		modelBaseURL:        srv.URL,
		modelAPIKey:         "", // the half-configured input under test
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("resolvePlanReviewers error = %v, want nil (no FISHHAWKD_HOME_REGION, so no fail-closed refusal)", err)
	}

	reviewer := set.Default()
	if reviewer == nil {
		t.Fatal("Default() = nil, want the anthropic adapter (the deployment key still selects it)")
	}
	// Whether this reaches the 200 stub or errors before opening a connection is
	// irrelevant post-fix: with the autoloader suppressed and an empty explicit
	// key the request carries no credential either way. The return is ignored;
	// the observed wire headers are the invariant.
	_, _, _ = reviewer.Review(context.Background(), "criteria\n### Plan artifact\n\nthe plan")

	mu.Lock()
	defer mu.Unlock()
	// No operator or ambient credential may travel to FISHHAWKD_MODEL_BASE_URL —
	// one assertion per named credential source, across every observed request.
	for i := range seenAPIKey {
		for _, secret := range []struct{ name, val string }{
			{"deployment FISHHAWKD_ANTHROPIC_API_KEY", deploymentKey},
			{"ambient ANTHROPIC_API_KEY", ambientAPIKey},
			{"ambient ANTHROPIC_AUTH_TOKEN", ambientAuthToken},
		} {
			if strings.Contains(seenAPIKey[i], secret.val) || strings.Contains(seenAuth[i], secret.val) {
				t.Errorf("request %d carried the %s to the custom endpoint (x-api-key=%q Authorization=%q); "+
					"no operator or ambient credential may reach FISHHAWKD_MODEL_BASE_URL",
					i, secret.name, seenAPIKey[i], seenAuth[i])
			}
		}
	}
}

// TestResolvePlanReviewers_WarnsOnBaseURLWithoutRegionKey pins the operator
// signal for that half-configured posture: it fails closed, and says so.
func TestResolvePlanReviewers_WarnsOnBaseURLWithoutRegionKey(t *testing.T) {
	var buf strings.Builder
	resolvePlanReviewers(planReviewerOptions{
		anthropicAPIKey: "deployment-key",
		modelBaseURL:    "https://eu.inference.example.com",
	}, slog.New(slog.NewTextHandler(&buf, nil)))

	if !strings.Contains(buf.String(), "FISHHAWKD_MODEL_API_KEY") {
		t.Errorf("startup log = %q, want a warning naming FISHHAWKD_MODEL_API_KEY", buf.String())
	}
}

// TestResolvePlanReviewers_RegionKeyWithoutEndpointWithholdsAnthropic is the
// mirror fail-closed posture: FISHHAWKD_MODEL_API_KEY set with no
// FISHHAWKD_MODEL_BASE_URL would point the SDK at its GLOBAL default endpoint,
// sending both the region-scoped credential and the review text out of region.
// Withholding the credential alone would not help — the request body still
// travels — so the adapter itself must be withheld, on both resolution paths.
func TestResolvePlanReviewers_RegionKeyWithoutEndpointWithholdsAnthropic(t *testing.T) {
	var buf strings.Builder
	set, err := resolvePlanReviewers(planReviewerOptions{
		anthropicAPIKey:     "deployment-key",
		planReviewModel:     "claude-sonnet-4-6",
		planReviewMaxTokens: 1024,
		planReviewTimeout:   10 * time.Second,
		modelAPIKey:         "eu-region-scoped-key",
		modelBaseURL:        "", // the half-configured input under test
	}, slog.New(slog.NewTextHandler(&buf, nil)))
	if err != nil {
		t.Fatalf("resolvePlanReviewers error = %v, want nil (no FISHHAWKD_HOME_REGION, so the withhold-and-warn path stays, not a refusal)", err)
	}

	if got := set.Default(); got != nil {
		t.Errorf("Default() = %T, want nil — the anthropic adapter must not be constructed against the global default endpoint with a region key", got)
	}
	if _, err := set.For("anthropic", ""); err == nil {
		t.Error("For(\"anthropic\") = nil error, want a refusal naming FISHHAWKD_MODEL_BASE_URL")
	} else if !strings.Contains(err.Error(), "FISHHAWKD_MODEL_BASE_URL") {
		t.Errorf("For(\"anthropic\") error = %v, want it to name FISHHAWKD_MODEL_BASE_URL", err)
	}
	if !strings.Contains(buf.String(), "FISHHAWKD_MODEL_BASE_URL") {
		t.Errorf("startup log = %q, want a warning naming FISHHAWKD_MODEL_BASE_URL", buf.String())
	}
}

// TestResolvePlanReviewers_RegionScopedHalfConfiguredRefusesAllAdapters is the
// #2107 fix and inverts the former
// ...RegionKeyWithoutEndpointFallsThroughToOtherAdapters test: when the cell is
// REGION-SCOPED (FISHHAWKD_HOME_REGION set), a subprocess adapter is no longer a
// safe fall-through — it would egress residency-sensitive review text via its
// own unverified global endpoint. So in the region-key-without-endpoint posture
// with claudecode enabled, resolvePlanReviewers refuses: a nil set and a
// non-nil error naming the missing FISHHAWKD_MODEL_BASE_URL. Mode (1) of the
// per-mode matrix.
func TestResolvePlanReviewers_RegionScopedHalfConfiguredRefusesAllAdapters(t *testing.T) {
	set, err := resolvePlanReviewers(planReviewerOptions{
		homeRegion:                "eu",
		anthropicAPIKey:           "deployment-key",
		enableLocalClaudeReviewer: true,
		localClaudeBinary:         "claude",
		localClaudeModel:          "claude-sonnet-4-6",
		modelAPIKey:               "eu-region-scoped-key",
		modelBaseURL:              "", // region-scoped, in-region endpoint missing
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if err == nil {
		t.Fatal("resolvePlanReviewers error = nil, want a fail-closed refusal (a region-scoped cell must not fall through to the claudecode subprocess, which egresses out of region)")
	}
	if !strings.Contains(err.Error(), "FISHHAWKD_MODEL_BASE_URL") {
		t.Errorf("refusal error = %v, want it to name the missing FISHHAWKD_MODEL_BASE_URL", err)
	}
	if set != nil {
		t.Errorf("resolvePlanReviewers set = %T, want nil on refusal (no reviewer may run)", set)
	}
}

// TestServe_RegionScopedHalfConfiguredRefusesToBoot pins the binding-condition
// call-site wiring (#2107): the serve() production path MUST consume the
// resolvePlanReviewers error and return exitFailure — an implementer who writes
// `set, _ := resolvePlanReviewers(...)` and drops the error must be caught here,
// not silently boot. It drives runServe ITSELF in a region-scoped half-configured
// posture (FISHHAWKD_HOME_REGION set, region endpoint missing, claudecode
// enabled). bootstrapAbortFlag is included so that IF the error were discarded,
// startup would continue past the reviewer-resolution point and abort later at
// the review-resolution guard (still exitFailure) WITHOUT the reviewer-refusal
// log line — so the log assertion, not the exit code alone, is what fails when
// the call site ignores the error.
func TestServe_RegionScopedHalfConfiguredRefusesToBoot(t *testing.T) {
	code, log := serveWithProfile(t,
		"-home-region=eu",
		"-model-api-key=eu-region-scoped-key",
		"-enable-local-claude-reviewer",
		bootstrapAbortFlag)

	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d — a region-scoped cell with half-configured in-region inference must refuse to boot; log:\n%s", code, exitFailure, log)
	}
	// "plan-review configuration refused startup" is emitted ONLY by the serve()
	// call site's error branch (the resolver returns the error, it does not log
	// it). So this phrase's presence proves the boot aborted AT the reviewer
	// resolution because the call site consumed the error — not later at the
	// bootstrapAbortFlag guard because the call site discarded it.
	if !strings.Contains(log, "plan-review configuration refused startup") {
		t.Errorf("startup log did not carry the call-site refusal; the call site likely discarded the resolvePlanReviewers error and aborted elsewhere. log:\n%s", log)
	}
	if !strings.Contains(log, "FISHHAWKD_MODEL_BASE_URL") {
		t.Errorf("refusal log = %q, want it to name the missing FISHHAWKD_MODEL_BASE_URL", log)
	}
}

// TestServe_RegionScopedBaseURLWithoutKeyRefusesToBoot is the mirror call-site
// wiring assertion for the other half-configured posture (endpoint set, key
// missing): runServe returns exitFailure and the refusal names
// FISHHAWKD_MODEL_API_KEY.
func TestServe_RegionScopedBaseURLWithoutKeyRefusesToBoot(t *testing.T) {
	code, log := serveWithProfile(t,
		"-home-region=eu",
		"-model-base-url=https://eu.inference.example.com",
		"-enable-local-claude-reviewer",
		bootstrapAbortFlag)

	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
	}
	if !strings.Contains(log, "plan-review configuration refused startup") || !strings.Contains(log, "FISHHAWKD_MODEL_API_KEY") {
		t.Errorf("startup log did not carry the call-site reviewer refusal naming FISHHAWKD_MODEL_API_KEY; log:\n%s", log)
	}
}

// TestResolvePlanReviewers_RegionScopedBaseURLWithoutKeyRefuses is mode (2): the
// other half-configured posture (FISHHAWKD_MODEL_BASE_URL set, API key unset) on
// a region-scoped cell refuses too, and the error names the missing
// FISHHAWKD_MODEL_API_KEY.
func TestResolvePlanReviewers_RegionScopedBaseURLWithoutKeyRefuses(t *testing.T) {
	set, err := resolvePlanReviewers(planReviewerOptions{
		homeRegion:      "eu",
		anthropicAPIKey: "deployment-key",
		modelBaseURL:    "https://eu.inference.example.com",
		modelAPIKey:     "", // region-scoped, credential missing
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if err == nil {
		t.Fatal("resolvePlanReviewers error = nil, want a fail-closed refusal for a region-scoped cell with FISHHAWKD_MODEL_API_KEY unset")
	}
	if !strings.Contains(err.Error(), "FISHHAWKD_MODEL_API_KEY") {
		t.Errorf("refusal error = %v, want it to name the missing FISHHAWKD_MODEL_API_KEY", err)
	}
	if set != nil {
		t.Errorf("resolvePlanReviewers set = %T, want nil on refusal", set)
	}
}

// TestResolvePlanReviewers_RegionScopedNoInferenceNamesBothVars is mode (3): a
// region-scoped cell with BOTH region knobs unset and only FISHHAWKD_ANTHROPIC_API_KEY
// set — the posture that would otherwise run the anthropic adapter on the SDK's
// global default endpoint — refuses, and the error names BOTH missing variables.
func TestResolvePlanReviewers_RegionScopedNoInferenceNamesBothVars(t *testing.T) {
	set, err := resolvePlanReviewers(planReviewerOptions{
		homeRegion:      "eu",
		anthropicAPIKey: "deployment-key",
		// both region knobs unset
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if err == nil {
		t.Fatal("resolvePlanReviewers error = nil, want a refusal — the anthropic adapter would otherwise run on the SDK global default endpoint out of region")
	}
	if !strings.Contains(err.Error(), "FISHHAWKD_MODEL_BASE_URL") || !strings.Contains(err.Error(), "FISHHAWKD_MODEL_API_KEY") {
		t.Errorf("refusal error = %v, want it to name BOTH FISHHAWKD_MODEL_BASE_URL and FISHHAWKD_MODEL_API_KEY", err)
	}
	if set != nil {
		t.Errorf("resolvePlanReviewers set = %T, want nil on refusal", set)
	}
}

// TestResolvePlanReviewers_RegionScopedFullyConfiguredBoots is mode (4): the
// happy regional path — a region-scoped cell with both region knobs set and an
// anthropic key boots with no error, and Default() returns the region-pinned
// anthropic adapter.
func TestResolvePlanReviewers_RegionScopedFullyConfiguredBoots(t *testing.T) {
	set, err := resolvePlanReviewers(planReviewerOptions{
		homeRegion:      "eu",
		anthropicAPIKey: "deployment-key",
		planReviewModel: "claude-sonnet-4-6",
		modelBaseURL:    "https://eu.inference.example.com",
		modelAPIKey:     "eu-region-scoped-key",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("resolvePlanReviewers error = %v, want nil on the fully-configured regional path", err)
	}
	if _, ok := set.Default().(*anthropic.Reviewer); !ok {
		t.Errorf("Default() = %T, want the region-pinned *anthropic.Reviewer", set.Default())
	}
}

// TestResolvePlanReviewers_HomeRegionUnsetPreservesFallThrough is mode (5) and
// guards against over-reach: with FISHHAWKD_HOME_REGION UNSET (every deployment
// today) the region-key-without-endpoint posture still falls through to the
// claudecode subprocess adapter, byte-for-byte as before the #2107 fix — the
// refusal keys on the cell being region-scoped, not on the inference config
// alone.
func TestResolvePlanReviewers_HomeRegionUnsetPreservesFallThrough(t *testing.T) {
	set, err := resolvePlanReviewers(planReviewerOptions{
		// homeRegion deliberately unset
		anthropicAPIKey:           "deployment-key",
		enableLocalClaudeReviewer: true,
		localClaudeBinary:         "claude",
		localClaudeModel:          "claude-sonnet-4-6",
		modelAPIKey:               "eu-region-scoped-key",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("resolvePlanReviewers error = %v, want nil when FISHHAWKD_HOME_REGION is unset (fall-through preserved)", err)
	}
	if _, ok := set.Default().(*claudecode.Reviewer); !ok {
		t.Errorf("Default() = %T, want the claudecode adapter (the preserved fall-through)", set.Default())
	}
}

// TestResolvePlanReviewers_RegionScopedNoReviewerBoots is mode (6): a
// region-scoped cell with in-region inference NOT fully configured but NO
// reviewer adapter configured has no egress risk, so it still boots (nil error)
// and keeps the existing configured==0 warning. The refusal fires only when a
// reviewer would actually run.
func TestResolvePlanReviewers_RegionScopedNoReviewerBoots(t *testing.T) {
	var buf strings.Builder
	set, err := resolvePlanReviewers(planReviewerOptions{
		homeRegion: "eu",
		// no reviewer adapter, region inference not fully configured
	}, slog.New(slog.NewTextHandler(&buf, nil)))
	if err != nil {
		t.Fatalf("resolvePlanReviewers error = %v, want nil — a reviewer-less region-scoped cell has no egress risk and must still boot", err)
	}
	if set == nil {
		t.Fatal("resolvePlanReviewers set = nil, want a usable (empty) set")
	}
	if got := set.Default(); got != nil {
		t.Errorf("Default() = %T, want nil when no adapter is configured", got)
	}
	if !strings.Contains(buf.String(), "plan-review agent not configured") {
		t.Errorf("startup log = %q, want the existing configured==0 warning preserved", buf.String())
	}
}

// TestResolvePlanReviewers_RegionKeyAloneDoesNotSelectAnthropic guards the
// documented non-effect: FISHHAWKD_MODEL_API_KEY redirects a credential, it
// does not enable an adapter FISHHAWKD_ANTHROPIC_API_KEY did not select.
func TestResolvePlanReviewers_RegionKeyAloneDoesNotSelectAnthropic(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	set, err := resolvePlanReviewers(planReviewerOptions{
		modelAPIKey:  "region-key",
		modelBaseURL: "https://eu.inference.example.com",
	}, logger)
	if err != nil {
		t.Fatalf("resolvePlanReviewers error = %v, want nil (no FISHHAWKD_HOME_REGION, no reviewer adapter)", err)
	}
	if set.Default() != nil {
		t.Errorf("Default() = %T, want nil — a region key alone must not select the anthropic adapter", set.Default())
	}
}

// TestResolvePlanReviewers_AnthropicReviewerUsesRegionEndpoint is the
// serve-side half of binding condition 7: the reviewer this wiring actually
// hands the server calls the region endpoint with the region key. The
// per-review-path coverage lives in
// backend/internal/anthropic/client_test.go's
// TestRegionScopedInference_BothReviewPaths, which drives both the plan and the
// implement-review prompt shape through the same adapter.
func TestResolvePlanReviewers_AnthropicReviewerUsesRegionEndpoint(t *testing.T) {
	const regionKey = "eu-region-scoped-key"
	var gotHost, gotAPIKey, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotAPIKey, gotAuth = r.Host, r.Header.Get("x-api-key"), r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_test","type":"message","role":"assistant",` +
			`"content":[{"type":"text","text":"{\"verdict\":\"approve\"}"}],` +
			`"model":"claude-sonnet-4-6","stop_reason":"end_turn",` +
			`"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer srv.Close()

	set, err := resolvePlanReviewers(planReviewerOptions{
		anthropicAPIKey:     "deployment-key",
		planReviewModel:     "claude-sonnet-4-6",
		planReviewMaxTokens: 1024,
		planReviewTimeout:   10 * time.Second,
		modelBaseURL:        srv.URL,
		modelAPIKey:         regionKey,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("resolvePlanReviewers error = %v, want nil (fully configured, no FISHHAWKD_HOME_REGION)", err)
	}

	reviewer := set.Default()
	if reviewer == nil {
		t.Fatal("Default() = nil, want the anthropic adapter")
	}
	if _, _, err := reviewer.Review(context.Background(), "criteria\n### Plan artifact\n\nthe plan"); err != nil {
		t.Fatalf("Review: %v", err)
	}

	if want := strings.TrimPrefix(srv.URL, "http://"); gotHost != want {
		t.Errorf("request reached host %q, want the region endpoint %q", gotHost, want)
	}
	if gotAPIKey != regionKey && gotAuth != "Bearer "+regionKey {
		t.Errorf("credential = x-api-key:%q Authorization:%q, want the region-scoped key %q",
			gotAPIKey, gotAuth, regionKey)
	}
}

// --- Single-tenant deployment profile (ADR-057 Mode 1, E44.9 / #1833) -------
//
// These drive runServe ITSELF, not account.EnsureSingleTenantAccount, so the
// startup-bootstrap criterion cannot pass while serve.go fails to invoke it
// (binding condition 2). Each configured-profile case aborts startup at the
// deliberately-invalid --review-resolution guard, which runs AFTER the
// bootstrap and BEFORE the listener binds — so runServe returns rather than
// serving, and the assertion is on what it wrote (or did not write) to the
// database on the way there.
const bootstrapAbortFlag = "-review-resolution=not-a-real-resolver"

func serveWithProfile(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var logSink bytes.Buffer
	code := runServe(args, &logSink)
	return code, logSink.String()
}

func countAccounts(t *testing.T, url, accountKey string) int {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM accounts WHERE $1 = '' OR account_key = $1`, accountKey).Scan(&n); err != nil {
		t.Fatalf("count accounts: %v", err)
	}
	return n
}

// (b) A configured profile: runServe REALLY performs the bootstrap — the
// accounts row exists afterwards, carrying the internally-defaulted
// granularity and a non-NULL auto-join role.
func TestServe_SingleTenantProfileBootstrapsAccountRow(t *testing.T) {
	url := pgtest.NewURL(t)

	code, log := serveWithProfile(t, "-db", url,
		"-single-tenant-account-key", "acme-corp", bootstrapAbortFlag)
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d (startup aborts at the invalid review-resolution AFTER the bootstrap); log:\n%s", code, exitFailure, log)
	}

	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	var granularity, provider string
	var role *string
	if err := pool.QueryRow(context.Background(),
		`SELECT provider, granularity, auto_join_role FROM accounts WHERE account_key = $1`, "acme-corp",
	).Scan(&provider, &granularity, &role); err != nil {
		t.Fatalf("runServe did not bootstrap the account row: %v; log:\n%s", err, log)
	}
	if provider != account.DefaultSingleTenantProvider || granularity != account.DefaultSingleTenantGranularity {
		t.Errorf("(provider, granularity) = (%q, %q), want the internal defaults (%q, %q)",
			provider, granularity, account.DefaultSingleTenantProvider, account.DefaultSingleTenantGranularity)
	}
	if role == nil || *role != account.DefaultSingleTenantAutoJoinRole {
		t.Errorf("auto_join_role = %v, want the internal default %q (a NULL role admits nobody)",
			role, account.DefaultSingleTenantAutoJoinRole)
	}
}

// (a) Nothing set: runServe writes NO accounts row — the hosted multi-tenant
// path is unchanged.
func TestServe_NoSingleTenantProfile_WritesNoAccount(t *testing.T) {
	url := pgtest.NewURL(t)

	code, log := serveWithProfile(t, "-db", url, bootstrapAbortFlag)
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
	}

	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM accounts`).Scan(&n); err != nil {
		t.Fatalf("count accounts: %v", err)
	}
	if n != 0 {
		t.Errorf("accounts rows = %d, want 0 — an unconfigured deployment must not bootstrap anything", n)
	}
}

// (c) A single-tenant field set with the account key EMPTY fails startup with
// a message naming the missing flag — the partial-configuration path, which
// must never degrade to hosted mode.
func TestServe_SingleTenantPartialConfig_FailsStartup(t *testing.T) {
	url := pgtest.NewURL(t)

	for _, tc := range []struct {
		name string
		flag []string
	}{
		{"granularity without a key", []string{"-single-tenant-granularity", "organization"}},
		{"auto-join role without a key", []string{"-single-tenant-auto-join-role", "admin"}},
		{"provider without a key", []string{"-single-tenant-provider", "gitlab"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, log := serveWithProfile(t, append([]string{"-db", url}, tc.flag...)...)
			if code != exitFailure {
				t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
			}
			if !strings.Contains(log, "--single-tenant-account-key") {
				t.Errorf("log does not name the missing --single-tenant-account-key:\n%s", log)
			}
			if n := countAccounts(t, url, ""); n != 0 {
				t.Errorf("accounts rows = %d, want 0", n)
			}
		})
	}
}

// denyAllMembership returns an empty admission set without touching the
// captured config's closed database pool.
type denyAllMembership struct{}

func (denyAllMembership) ResolveAccounts(_ context.Context, _, _ string, _ authpkg.GitHubProfile) ([]uuid.UUID, error) {
	return nil, nil
}

func (denyAllMembership) ResolveAdmissions(context.Context, string, string, authpkg.GitHubProfile) ([]authpkg.Admission, error) {
	return nil, nil
}

// stubGitHubOAuthForDenial mirrors the server package's OAuth stub in package
// main: an httptest forge returning the given login, wrapped in a real
// *auth.GitHubOAuth so the callback exercises the full exchange + profile fetch.
func stubGitHubOAuthForDenial(t *testing.T, login string) *authpkg.GitHubOAuth {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/login/oauth/access_token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"gho_xxx"}`))
	})
	mux.HandleFunc("/user", func(w http.ResponseWriter, _ *http.Request) {
		body, _ := json.Marshal(map[string]any{"id": int64(42), "login": login, "name": "The Octo Cat", "email": "octo@example.com"})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return authpkg.NewGitHubOAuth("client-id", "secret", "https://example.com/cb",
		authpkg.OAuthURLs{
			AuthorizeURL: srv.URL + "/login/oauth/authorize",
			TokenURL:     srv.URL + "/login/oauth/access_token",
			UserURL:      srv.URL + "/user",
		})
}

// TestServe_SingleTenantProfileReachesDenialLog is the WHOLE-PATH test
// (operator condition 1/3): FLAGS → serve wiring → server.Config → a denied
// OAuth callback → the emitted denial log record. It captures the FULLY
// CONSTRUCTED server.Config through the newServer seam — reached because the
// --review-resolution abort (bootstrapAbortFlag) runs AFTER newServer(cfg) and
// before the listener binds — then rebuilds a server from that captured config
// (overriding only Logger, GitHubOAuth, AuthMembership: exactly the three the
// deny path touches; the deny path never calls SignIn or reaches the closed
// pool stores) and drives the denied callback. It asserts the denial record
// carries the account key and granularity that came FROM THE FLAGS through
// serve.go's wiring, not from a hand-built Config — so it goes red both when
// auth.go stops reading the field and when serve.go stops assigning it, the
// seam mismatch neither per-layer half alone catches.
func TestServe_SingleTenantProfileReachesDenialLog(t *testing.T) {
	var captured server.Config
	orig := newServer
	newServer = func(cfg server.Config) *server.Server {
		captured = cfg
		return orig(cfg)
	}
	t.Cleanup(func() { newServer = orig })

	code, log := serveWithProfile(t, "-db", pgtest.NewURL(t),
		"-single-tenant-provider", "github",
		"-single-tenant-account-key", "Octocat",
		"-single-tenant-granularity", "user",
		bootstrapAbortFlag)
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d (aborts at the invalid review-resolution, AFTER newServer); log:\n%s", code, exitFailure, log)
	}
	if !captured.SingleTenantProfile.Enabled() {
		t.Fatalf("captured server.Config carries no single-tenant profile — the flags did not reach cfg.SingleTenantProfile; log:\n%s", log)
	}

	// Rebuild a server from the CAPTURED config, overriding only the three
	// fields the deny path exercises.
	var buf bytes.Buffer
	captured.Logger = slog.New(slog.NewJSONHandler(&buf, nil))
	captured.GitHubOAuth = stubGitHubOAuthForDenial(t, "octocat")
	captured.AuthMembership = denyAllMembership{}
	denialSrv := server.New(captured)

	req := httptest.NewRequest(http.MethodGet, "/v0/auth/github/callback?code=abc&state=st", nil)
	req.AddCookie(&http.Cookie{Name: authpkg.StateCookieName, Value: "st"})
	w := httptest.NewRecorder()
	denialSrv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusFound {
		t.Fatalf("callback status = %d, want 302:\n%s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Location"); got != "/access-denied?reason=no_admitting_account" {
		t.Errorf("denial redirect = %q, want only the no_admitting_account reason", got)
	}

	var rec map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("unmarshal log line %q: %v", line, err)
		}
		if m["msg"] == "oauth sign-in denied: no admitting account" {
			rec = m
			break
		}
	}
	if rec == nil {
		t.Fatalf("no denial record in log:\n%s", buf.String())
	}
	if rec["provider"] != "github" || rec["login"] != "octocat" || rec["configured_provider"] != "github" {
		t.Errorf("wrong authenticated or configured identity in denial record: %+v", rec)
	}
	if got, _ := rec["configured_account_key"].(string); got != "Octocat" {
		t.Errorf("configured_account_key = %q, want %q (the flag value threaded through serve.go)\nrecord: %+v", got, "Octocat", rec)
	}
	if got, _ := rec["configured_granularity"].(string); got != "user" {
		t.Errorf("configured_granularity = %q, want %q (the flag value threaded through serve.go)\nrecord: %+v", got, "user", rec)
	}
}

// TestEnvExampleDocumentsSingleTenantProfile is the done-means test for the
// residual-B .env.example block (operator condition 6): a config-file change no
// compiler enforces. It asserts, at the same width as the acceptance criterion,
// that the five FISHHAWKD_SINGLE_TENANT_* names occur, each COMMENTED OUT (so a
// fresh copy never accidentally enables the profile), that the enablement
// guidance names the account key as the sole signal AND states the partial-
// configuration startup error, that the personal-namespace guidance names
// granularity `user`, and that the block points at docs/deploy/self-hosted.md.
func TestEnvExampleDocumentsSingleTenantProfile(t *testing.T) {
	raw, err := os.ReadFile("../../../.env.example")
	if err != nil {
		t.Fatalf("read .env.example: %v", err)
	}
	text := string(raw)

	names := []string{
		"FISHHAWKD_SINGLE_TENANT_ACCOUNT_KEY",
		"FISHHAWKD_SINGLE_TENANT_GRANULARITY",
		"FISHHAWKD_SINGLE_TENANT_AUTO_JOIN_ROLE",
		"FISHHAWKD_SINGLE_TENANT_DISPLAY_NAME",
		"FISHHAWKD_SINGLE_TENANT_PROVIDER",
	}
	lines := strings.Split(text, "\n")
	for _, name := range names {
		found, commented := false, true
		for _, ln := range lines {
			if strings.Contains(ln, name) {
				found = true
				if !strings.HasPrefix(strings.TrimSpace(ln), "#") {
					commented = false
				}
			}
		}
		if !found {
			t.Errorf(".env.example does not document %s", name)
		}
		if !commented {
			t.Errorf(".env.example has an UNCOMMENTED %s line — a fresh copy would enable the profile", name)
		}
	}

	// Enablement guidance: the account key is the SOLE enablement signal, and a
	// non-key variable with the key empty is a startup error.
	if !strings.Contains(text, "FISHHAWKD_SINGLE_TENANT_ACCOUNT_KEY alone enables") {
		t.Error(".env.example does not state that the account key ALONE enables the profile")
	}
	if !strings.Contains(text, "startup error") {
		t.Error(".env.example does not warn that a partially-configured profile is a startup error")
	}
	// Personal-namespace guidance names granularity `user`.
	if !strings.Contains(text, "GRANULARITY=user") {
		t.Error(".env.example does not document the personal-namespace GRANULARITY=user posture")
	}
	// Pointer to the operator doc.
	if !strings.Contains(text, "docs/deploy/self-hosted.md") {
		t.Error(".env.example does not point at docs/deploy/self-hosted.md")
	}
}

// A configured profile with NO database fails startup rather than booting a
// deployment whose bootstrap silently did not happen.
func TestServe_SingleTenantConfiguredWithoutPool(t *testing.T) {
	code, log := serveWithProfile(t, "-single-tenant-account-key", "acme-corp")
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
	}
	if !strings.Contains(log, "FISHHAWKD_DATABASE_URL") {
		t.Errorf("log does not name the missing database:\n%s", log)
	}
}

// An invalid granularity fails startup with an actionable message rather than
// a raw SQLSTATE 23514 from the accounts_granularity_check constraint.
func TestServe_SingleTenantInvalidGranularity_FailsStartup(t *testing.T) {
	url := pgtest.NewURL(t)

	code, log := serveWithProfile(t, "-db", url,
		"-single-tenant-account-key", "acme-corp",
		"-single-tenant-granularity", "team")
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
	}
	if !strings.Contains(log, "--single-tenant-granularity") {
		t.Errorf("log does not name the offending flag:\n%s", log)
	}
	if n := countAccounts(t, url, "acme-corp"); n != 0 {
		t.Errorf("accounts rows = %d, want 0 — validation must precede the write", n)
	}
}

// ---- repo-ACL mirror wiring (ADR-057 Amendment A2, E44.10 / #2071) --------

// stubRepoACLStore is a repoacl.Store that is never actually queried by these
// wiring tests — they assert construction and gating, not mirror behavior.
type stubRepoACLStore struct{}

func (stubRepoACLStore) Get(context.Context, string, string, string) (repoacl.Entry, bool, error) {
	return repoacl.Entry{}, false, nil
}

func (stubRepoACLStore) Upsert(context.Context, string, string, string, identity.Permission, int64) error {
	return nil
}

func (stubRepoACLStore) EnsurePurgeGeneration(context.Context, string, string) (int64, error) {
	return 0, nil
}

func (stubRepoACLStore) BumpPurgeWatermark(context.Context, string, string) error { return nil }

func (stubRepoACLStore) DeleteForSubject(context.Context, string, string) error { return nil }

// stubPermissionResolver stands in for a configured IdentityProvider.
type stubPermissionResolver struct{}

func (stubPermissionResolver) PermissionLevel(context.Context, string, string) (identity.Permission, error) {
	return identity.PermissionRead, nil
}

// TestResolveRepoVisibility_BothRequired pins the gating contract: the mirror
// is constructed only when a store AND a permission resolver are both present.
// Anything less leaves the seam nil, which is server.Config's untenanted-allow
// posture — the pre-#2071 read surface, not a deny-all.
func TestResolveRepoVisibility_BothRequired(t *testing.T) {
	cases := []struct {
		name     string
		store    repoacl.Store
		resolver repoacl.PermissionResolver
		wantNil  bool
	}{
		{name: "both present", store: stubRepoACLStore{}, resolver: stubPermissionResolver{}},
		{name: "no store (no database)", resolver: stubPermissionResolver{}, wantNil: true},
		{name: "no resolver (no identity provider)", store: stubRepoACLStore{}, wantNil: true},
		{name: "neither", wantNil: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveRepoVisibility(tc.store, tc.resolver, 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if tc.wantNil {
				// Must be an UNTYPED nil interface. A typed (*Mirror)(nil)
				// would pass a `!= nil` check in the server and then report
				// ErrNotConfigured on every call, turning the unwired posture
				// into a 503 on every read.
				if got != nil {
					t.Fatalf("resolveRepoVisibility = %#v, want a nil interface", got)
				}
				return
			}
			if got == nil {
				t.Fatal("resolveRepoVisibility = nil, want a constructed mirror")
			}
			if _, ok := got.(*repoacl.Mirror); !ok {
				t.Errorf("mirror = %T, want *repoacl.Mirror", got)
			}
		})
	}
}

// TestResolveRepoVisibility_ShipsDefaultTTL is the DONE-MEANS behavioral test.
// The shipped TTL is a config value the compiler cannot enforce, so this
// asserts the value the constructed mirror actually carries: unset →
// repoacl.DefaultTTL, set → the operator's value. A comment-only touch of the
// wiring fails here where a scope-presence check would pass.
func TestResolveRepoVisibility_ShipsDefaultTTL(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// The flag's default is what an unset FISHHAWKD_REPO_ACL_TTL resolves to.
	t.Setenv("FISHHAWKD_REPO_ACL_TTL", "")
	if got := envOrDuration("FISHHAWKD_REPO_ACL_TTL", repoacl.DefaultTTL); got != repoacl.DefaultTTL {
		t.Fatalf("unset env TTL = %s, want the shipped default %s", got, repoacl.DefaultTTL)
	}
	shipped := resolveRepoVisibility(stubRepoACLStore{}, stubPermissionResolver{},
		envOrDuration("FISHHAWKD_REPO_ACL_TTL", repoacl.DefaultTTL), logger)
	if got := shipped.(*repoacl.Mirror).TTL(); got != repoacl.DefaultTTL {
		t.Errorf("shipped mirror TTL = %s, want repoacl.DefaultTTL (%s)", got, repoacl.DefaultTTL)
	}

	// A configured value overrides it end to end.
	t.Setenv("FISHHAWKD_REPO_ACL_TTL", "90s")
	overridden := resolveRepoVisibility(stubRepoACLStore{}, stubPermissionResolver{},
		envOrDuration("FISHHAWKD_REPO_ACL_TTL", repoacl.DefaultTTL), logger)
	if got := overridden.(*repoacl.Mirror).TTL(); got != 90*time.Second {
		t.Errorf("overridden mirror TTL = %s, want 90s", got)
	}
}

// TestServeRegistersRepoACLTTLFlag pins the operator-facing surface: the flag
// exists, is documented, and defaults to the shipped TTL.
//
// It inspects the flag set runServe ITSELF builds, by driving runServe with
// -h: flag.ContinueOnError makes Parse print the usage of the real flag set to
// the log sink and return ErrHelp, before any listener is bound. So renaming,
// removing, or re-defaulting --repo-acl-ttl fails this test — which the
// earlier hand-rolled FlagSet mirror of the registration could not do.
func TestServeRegistersRepoACLTTLFlag(t *testing.T) {
	t.Setenv("FISHHAWKD_REPO_ACL_TTL", "")
	var logSink bytes.Buffer
	if code := runServe([]string{"-h"}, &logSink); code != exitFailure {
		t.Fatalf("runServe(-h) = %d, want %d (parse aborts before serving)", code, exitFailure)
	}
	usage := logSink.String()
	// PrintDefaults emits "  -<name> <type>\n    \t<usage> (default <v>)\n",
	// so slice from this flag's header to the next flag's to assert against
	// THIS flag's entry rather than anywhere in the whole usage block.
	const header = "  -repo-acl-ttl duration\n"
	i := strings.Index(usage, header)
	if i < 0 {
		t.Fatalf("runServe usage does not register --repo-acl-ttl as a duration flag; got:\n%s", usage)
	}
	entry := usage[i+len(header):]
	if j := strings.Index(entry, "\n  -"); j >= 0 {
		entry = entry[:j]
	}
	if want := "(default " + repoacl.DefaultTTL.String() + ")"; !strings.Contains(entry, want) {
		t.Errorf("--repo-acl-ttl entry = %q, want it to carry %s", entry, want)
	}
	if !strings.Contains(entry, "ADR-057 Amendment A2") {
		t.Errorf("--repo-acl-ttl usage text lost its operator-facing documentation; got %q", entry)
	}
}

// TestResolveMCPRouteMode tables the --mcp-route / FISHHAWKD_MCP_ROUTE
// normalizer (ADR-076 / #2390). The unrecognized-value row is the
// load-bearing one: an operator who typed --mcp-route=disabled intending to
// close the tool surface must have the process REFUSE to start, not be served
// the route because the string wasn't exactly "off".
func TestResolveMCPRouteMode(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{name: "empty defaults to on", in: "", want: "on"},
		{name: "on", in: "on", want: "on"},
		{name: "off", in: "off", want: "off"},
		{name: "case insensitive", in: "OFF", want: "off"},
		{name: "surrounding whitespace", in: "  on  ", want: "on"},
		{name: "unrecognized fails closed", in: "disabled", wantErr: true},
		{name: "true is not on", in: "true", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveMCPRouteMode(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("resolveMCPRouteMode(%q) = %q, nil; want an error", tc.in, got)
				}
				if !strings.Contains(err.Error(), "must be on or off") {
					t.Errorf("err = %v, want it to name the accepted values", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveMCPRouteMode(%q): %v", tc.in, err)
			}
			if got != tc.want {
				t.Errorf("resolveMCPRouteMode(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestServeRejectsInvalidMCPRoute pins the same fail-closed decision THROUGH
// runServe, so a refactor that drops the call site (leaving the pure helper
// green) still fails.
func TestServeRejectsInvalidMCPRoute(t *testing.T) {
	var log bytes.Buffer
	if code := runServe([]string{"--mcp-route=disabled"}, &log); code != exitFailure {
		t.Fatalf("exit code = %d, want exitFailure for an unrecognized --mcp-route", code)
	}
	if !strings.Contains(log.String(), "invalid --mcp-route") {
		t.Errorf("log = %s, want the invalid --mcp-route diagnosis", log.String())
	}
}

// TestValidateIssueSetResolutionBudget covers the pure startup gate's four
// branches (E54.59 / #3113): unset/0 accepted (the read site substitutes
// server.DefaultIssueSetResolutionBudget), an in-range value accepted, a
// NEGATIVE value refused, and a value ABOVE server.MaxIssueSetResolutionBudget
// refused NAMING BOTH numbers — the configured value and the permitted maximum
// — because the operator cannot act on a refusal that names neither.
func TestValidateIssueSetResolutionBudget(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      time.Duration
		wantErr bool
		// mustName are substrings the refusal must carry.
		mustName []string
	}{
		{name: "unset uses the default", in: 0},
		{name: "in-range is accepted", in: 5 * time.Minute},
		{name: "at the maximum is accepted", in: server.MaxIssueSetResolutionBudget},
		{
			name:     "negative is refused",
			in:       -time.Second,
			wantErr:  true,
			mustName: []string{"-1s", server.DefaultIssueSetResolutionBudget.String()},
		},
		{
			name:     "above the maximum is refused naming both numbers",
			in:       server.MaxIssueSetResolutionBudget + time.Minute,
			wantErr:  true,
			mustName: []string{(server.MaxIssueSetResolutionBudget + time.Minute).String(), server.MaxIssueSetResolutionBudget.String()},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateIssueSetResolutionBudget(tc.in)
			if tc.wantErr && err == nil {
				t.Fatalf("validateIssueSetResolutionBudget(%s) = nil, want a refusal", tc.in)
			}
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("validateIssueSetResolutionBudget(%s) = %v, want nil", tc.in, err)
				}
				return
			}
			for _, want := range tc.mustName {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %q does not name %q", err.Error(), want)
				}
			}
		})
	}
}

// TestServe_IssueSetResolutionBudget pins the SAME decision THROUGH runServe, so
// a refactor that drops the call site (leaving the pure helper green) still
// fails, and so the in-range branch is proven to reach the wiring rather than
// only the helper. The bootstrapAbortFlag carries an accepted value past the
// guard to a deliberately-invalid --review-resolution, which is how "accepted"
// is observable without booting a server.
func TestServe_IssueSetResolutionBudget(t *testing.T) {
	t.Run("above the maximum refuses boot naming both numbers", func(t *testing.T) {
		over := server.MaxIssueSetResolutionBudget + time.Minute
		code, log := serveWithProfile(t, "-issue-set-resolution-budget="+over.String())
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d (an over-maximum budget must refuse to boot); log:\n%s", code, exitFailure, log)
		}
		if !strings.Contains(log, "invalid --issue-set-resolution-budget") {
			t.Errorf("log does not carry the diagnosis:\n%s", log)
		}
		for _, want := range []string{over.String(), server.MaxIssueSetResolutionBudget.String()} {
			if !strings.Contains(log, want) {
				t.Errorf("refusal log does not name %q:\n%s", want, log)
			}
		}
	})

	t.Run("negative refuses boot", func(t *testing.T) {
		code, log := serveWithProfile(t, "-issue-set-resolution-budget=-1s")
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d (a negative budget must refuse to boot); log:\n%s", code, exitFailure, log)
		}
		if !strings.Contains(log, "invalid --issue-set-resolution-budget") {
			t.Errorf("log does not carry the diagnosis:\n%s", log)
		}
	})

	t.Run("in-range boots past the guard", func(t *testing.T) {
		code, log := serveWithProfile(t, "-issue-set-resolution-budget=90s", bootstrapAbortFlag)
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d (startup aborts at the invalid --review-resolution, AFTER the budget guard); log:\n%s", code, exitFailure, log)
		}
		if strings.Contains(log, "invalid --issue-set-resolution-budget") {
			t.Errorf("an in-range budget was rejected at boot:\n%s", log)
		}
		if !strings.Contains(log, "review-resolution") {
			t.Errorf("startup did not reach the later --review-resolution guard, so the budget guard was not passed:\n%s", log)
		}
	})

	// The three subtests above prove the GUARD is reached; none of them proves
	// the accepted value is WIRED, because that needs a booted server. A source
	// pin closes the gap the same way the other serve.go wiring pins do: the
	// server.Config literal must carry the flag, so an edit that validates the
	// budget and then forgets to hand it to the server fails here rather than
	// shipping a flag that does nothing.
	t.Run("the accepted value is wired into server.Config", func(t *testing.T) {
		src, err := os.ReadFile("serve.go")
		if err != nil {
			t.Fatalf("read serve.go: %v", err)
		}
		if !strings.Contains(string(src), "IssueSetResolutionBudget: *issueSetResolutionBudget") {
			t.Error("serve.go's server.Config literal does not carry IssueSetResolutionBudget: *issueSetResolutionBudget — the flag would be validated and then discarded")
		}
	})

	t.Run("unset boots past the guard", func(t *testing.T) {
		t.Setenv("FISHHAWKD_ISSUE_SET_RESOLUTION_BUDGET", "")
		code, log := serveWithProfile(t, bootstrapAbortFlag)
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
		}
		if strings.Contains(log, "invalid --issue-set-resolution-budget") {
			t.Errorf("an unset budget was rejected at boot:\n%s", log)
		}
	})
}

// TestResolveDefaultHostCapacity covers the pure startup gate on
// --default-host-capacity / FISHHAWKD_DEFAULT_HOST_CAPACITY (ADR-094 Amendment
// A5 item 2(b)): unset and whitespace read as 0 (the server's ladder falls to
// concurrency.DefaultHostCapacity), a trimmed integer in 1..MaxLimit passes,
// and everything else is refused NAMING the flag and the environment variable,
// so the operator knows which knob to fix.
func TestResolveDefaultHostCapacity(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    int
		wantErr bool
	}{
		{in: "", want: 0},
		{in: " ", want: 0},
		{in: "1", want: 1},
		{in: "64", want: 64},
		{in: " 4 ", want: 4},
		{in: "0", wantErr: true},
		{in: "65", wantErr: true},
		{in: "-1", wantErr: true},
		{in: "abc", wantErr: true},
		{in: "4.5", wantErr: true},
	} {
		t.Run(fmt.Sprintf("%q", tc.in), func(t *testing.T) {
			got, err := resolveDefaultHostCapacity(tc.in)
			if !tc.wantErr {
				if err != nil || got != tc.want {
					t.Fatalf("resolveDefaultHostCapacity(%q) = (%d, %v), want (%d, nil)", tc.in, got, err, tc.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("resolveDefaultHostCapacity(%q) = (%d, nil), want a refusal", tc.in, got)
			}
			if got != 0 {
				t.Errorf("resolveDefaultHostCapacity(%q) refused but returned %d, want 0", tc.in, got)
			}
			for _, want := range []string{"--default-host-capacity", "FISHHAWKD_DEFAULT_HOST_CAPACITY", tc.in, "1..64"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %q does not name %q", err.Error(), want)
				}
			}
		})
	}
}

// TestServe_InvalidDefaultHostCapacityRefusesStart pins the A5 item 2(b)
// refusal THROUGH runServe, by flag and by environment variable, so dropping
// the call site fails even while the pure helper stays green. Every case also
// carries bootstrapAbortFlag: with the guard gone, runServe still exits
// exitFailure at the later invalid --review-resolution (no hang), but the
// "invalid --default-host-capacity" diagnosis is absent, which is what reddens.
func TestServe_InvalidDefaultHostCapacityRefusesStart(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  string
		args []string
	}{
		{name: "flag 0", args: []string{"-default-host-capacity=0"}},
		{name: "env 65", env: "65"},
		{name: "env abc", env: "abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FISHHAWKD_DEFAULT_HOST_CAPACITY", tc.env)
			code, log := serveWithProfile(t, append(tc.args, bootstrapAbortFlag)...)
			if code != exitFailure {
				t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
			}
			if !strings.Contains(log, "invalid --default-host-capacity") {
				t.Errorf("an invalid default host capacity did not refuse start-up with its own diagnosis:\n%s", log)
			}
		})
	}
}

// TestServe_ValidDefaultHostCapacityBoots proves an in-range value passes the
// guard (startup reaches the later --review-resolution abort) and is handed to
// server.Config: the guard alone cannot show the wiring without a booted
// server, so a source pin closes that gap as TestServe_IssueSetResolutionBudget
// does.
func TestServe_ValidDefaultHostCapacityBoots(t *testing.T) {
	t.Setenv("FISHHAWKD_DEFAULT_HOST_CAPACITY", "")
	code, log := serveWithProfile(t, "-default-host-capacity=4", bootstrapAbortFlag)
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d (aborts at the invalid --review-resolution, AFTER the capacity guard); log:\n%s", code, exitFailure, log)
	}
	if strings.Contains(log, "invalid --default-host-capacity") {
		t.Errorf("an in-range default host capacity was refused:\n%s", log)
	}
	if !strings.Contains(log, "review-resolution") {
		t.Errorf("startup did not reach the later --review-resolution guard:\n%s", log)
	}
	if !strings.Contains(log, `"default_host_capacity":4`) {
		t.Errorf("start-up did not log the resolved default host capacity 4:\n%s", log)
	}
	src, err := os.ReadFile("serve.go")
	if err != nil {
		t.Fatalf("read serve.go: %v", err)
	}
	if !strings.Contains(string(src), "cfg.DefaultHostCapacity = defaultHostCapacityResolved") {
		t.Error("serve.go does not hand the resolved --default-host-capacity to server.Config.DefaultHostCapacity; the flag would be validated and then discarded")
	}
}

// TestResolveDefaultHostImplementLimit covers the pure startup gate on
// --default-host-implement-limit / FISHHAWKD_DEFAULT_HOST_IMPLEMENT_LIMIT
// (ADR-154 D2): unset and whitespace read as 0 (no host fallback, the spec
// value governs), a trimmed integer in 1..MaxLimit passes, and everything else
// is refused NAMING the flag, the environment variable, the value and the
// range, so the operator knows which knob to fix.
func TestResolveDefaultHostImplementLimit(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    int
		wantErr bool
	}{
		{in: "", want: 0},
		{in: " ", want: 0},
		{in: "1", want: 1},
		{in: "64", want: 64},
		{in: " 2 ", want: 2},
		{in: "0", wantErr: true},
		{in: "65", wantErr: true},
		{in: "-1", wantErr: true},
		{in: "abc", wantErr: true},
		{in: "2.5", wantErr: true},
	} {
		t.Run(fmt.Sprintf("%q", tc.in), func(t *testing.T) {
			got, err := resolveDefaultHostImplementLimit(tc.in)
			if !tc.wantErr {
				if err != nil || got != tc.want {
					t.Fatalf("resolveDefaultHostImplementLimit(%q) = (%d, %v), want (%d, nil)", tc.in, got, err, tc.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("resolveDefaultHostImplementLimit(%q) = (%d, nil), want a refusal", tc.in, got)
			}
			if got != 0 {
				t.Errorf("resolveDefaultHostImplementLimit(%q) refused but returned %d, want 0", tc.in, got)
			}
			for _, want := range []string{"--default-host-implement-limit", "FISHHAWKD_DEFAULT_HOST_IMPLEMENT_LIMIT", tc.in, "1..64", "spec value"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %q does not name %q", err.Error(), want)
				}
			}
		})
	}
}

// TestServe_InvalidDefaultHostImplementLimitRefusesStart pins the ADR-154 D2
// refusal THROUGH runServe, by flag and by environment variable, so dropping
// the call site fails even while the pure helper stays green. Every case also
// carries bootstrapAbortFlag: with the guard gone, runServe still exits
// exitFailure at the later invalid --review-resolution (no hang), but the
// "invalid --default-host-implement-limit" diagnosis is absent, which is what
// reddens.
func TestServe_InvalidDefaultHostImplementLimitRefusesStart(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  string
		args []string
	}{
		{name: "flag 0", args: []string{"-default-host-implement-limit=0"}},
		{name: "env 65", env: "65"},
		{name: "env abc", env: "abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FISHHAWKD_DEFAULT_HOST_IMPLEMENT_LIMIT", tc.env)
			code, log := serveWithProfile(t, append(tc.args, bootstrapAbortFlag)...)
			if code != exitFailure {
				t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
			}
			if !strings.Contains(log, "invalid --default-host-implement-limit") {
				t.Errorf("an invalid default host implement limit did not refuse start-up with its own diagnosis:\n%s", log)
			}
		})
	}
}

// TestServe_ValidDefaultHostImplementLimitBoots proves an in-range value
// passes the guard (startup reaches the later --review-resolution abort) and
// is handed to server.Config: the guard alone cannot show the wiring without a
// booted server, so a source pin closes that gap as
// TestServe_ValidDefaultHostCapacityBoots does.
func TestServe_ValidDefaultHostImplementLimitBoots(t *testing.T) {
	t.Setenv("FISHHAWKD_DEFAULT_HOST_IMPLEMENT_LIMIT", "")
	code, log := serveWithProfile(t, "-default-host-implement-limit=2", bootstrapAbortFlag)
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d (aborts at the invalid --review-resolution, AFTER the implement-limit guard); log:\n%s", code, exitFailure, log)
	}
	if strings.Contains(log, "invalid --default-host-implement-limit") {
		t.Errorf("an in-range default host implement limit was refused:\n%s", log)
	}
	if !strings.Contains(log, "review-resolution") {
		t.Errorf("startup did not reach the later --review-resolution guard:\n%s", log)
	}
	if !strings.Contains(log, `"default_host_implement_limit":2`) {
		t.Errorf("start-up did not log the resolved default host implement limit 2:\n%s", log)
	}
	src, err := os.ReadFile("serve.go")
	if err != nil {
		t.Fatalf("read serve.go: %v", err)
	}
	if !strings.Contains(string(src), "cfg.DefaultHostImplementLimit = defaultHostImplementLimitResolved") {
		t.Error("serve.go does not hand the resolved --default-host-implement-limit to server.Config.DefaultHostImplementLimit; the flag would be validated and then discarded")
	}
}

// TestResolveDefaultHostGroupLimits covers the pure startup gate on
// --default-host-group-limit / FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS (ADR-094
// Amendment A6 item 2(b)): an unset, empty or whitespace env and no flags give
// no defaults; the env list and the flags form ONE list, so a name given in
// both is a duplicate; every refusal names the flag, the environment
// variable, the entry and the 1..64 range. Counterfactual (PR Notes):
// concatenating nothing from the env passed "cross-source duplicate", RED.
func TestResolveDefaultHostGroupLimits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		env   string
		flags []string
		want  string
	}{
		{name: "unset", want: "map[]"},
		{name: "whitespace env", env: "  ", want: "map[]"},
		{name: "env list", env: "verify=2, preview-target=3", want: "map[preview-target:3 verify:2]"},
		{name: "flags only", flags: []string{"verify=2", "gpu=1"}, want: "map[gpu:1 verify:2]"},
		{name: "env plus flags", env: "verify=2", flags: []string{"preview-target=4"}, want: "map[preview-target:4 verify:2]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveDefaultHostGroupLimits(tc.env, tc.flags)
			if err != nil || fmt.Sprint(got) != tc.want {
				t.Fatalf("resolveDefaultHostGroupLimits(%q, %q) = (%v, %v), want (%s, nil)", tc.env, tc.flags, got, err, tc.want)
			}
			if tc.want == "map[]" && got != nil {
				t.Errorf("no entries returned a non-nil map %v; want nil (unset)", got)
			}
		})
	}
	seventeen := make([]string, 0, 17)
	for i := range 17 {
		seventeen = append(seventeen, fmt.Sprintf("g%02d=1", i))
	}
	for _, tc := range []struct {
		name   string
		env    string
		flags  []string
		naming string
	}{
		{name: "cross-source duplicate", env: "verify=2", flags: []string{"verify=3"}, naming: `"verify=3"`},
		{name: "reserved capacity", env: "capacity=4", naming: `"capacity=4"`},
		{name: "flag value 0", flags: []string{"verify=0"}, naming: `"verify=0"`},
		{name: "env empty entry", env: "verify=2,,gpu=1", naming: `""`},
		{name: "17 entries across sources", env: strings.Join(seventeen[:9], ","), flags: seventeen[9:], naming: "17 entries"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveDefaultHostGroupLimits(tc.env, tc.flags)
			if err == nil || got != nil {
				t.Fatalf("resolveDefaultHostGroupLimits(%q, %q) = (%v, %v), want a refusal", tc.env, tc.flags, got, err)
			}
			for _, want := range []string{"--default-host-group-limit", "FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS", tc.naming, "1..64"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %q does not name %s", err.Error(), want)
				}
			}
		})
	}
}

// TestServe_InvalidDefaultHostGroupLimitsRefusesStart pins the A6 item 2(b)
// refusal THROUGH runServe, by flag, by environment variable and across both,
// so dropping the call site fails even while the pure helper stays green.
// Each case carries bootstrapAbortFlag, so with the guard gone runServe still
// exits at the later invalid --review-resolution, but the "invalid
// --default-host-group-limit" diagnosis is absent. Counterfactual (PR Notes):
// resolveDefaultHostGroupLimits' error branch returning nil, nil, RED on
// every case.
func TestServe_InvalidDefaultHostGroupLimitsRefusesStart(t *testing.T) {
	seventeen := make([]string, 0, 17)
	for i := range 17 {
		seventeen = append(seventeen, fmt.Sprintf("g%02d=1", i))
	}
	for _, tc := range []struct {
		name string
		env  string
		args []string
	}{
		{name: "env capacity=4", env: "capacity=4"},
		{name: "flag verify=0", args: []string{"-default-host-group-limit=verify=0"}},
		{name: "env verify=2 plus flag verify=3", env: "verify=2", args: []string{"-default-host-group-limit=verify=3"}},
		{name: "env 17 entries", env: strings.Join(seventeen, ",")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS", tc.env)
			code, log := serveWithProfile(t, append(tc.args, bootstrapAbortFlag)...)
			if code != exitFailure {
				t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
			}
			if !strings.Contains(log, "invalid --default-host-group-limit") {
				t.Errorf("an invalid default host group limit did not refuse start-up with its own diagnosis:\n%s", log)
			}
		})
	}
}

// TestServe_ValidDefaultHostGroupLimitsBoots proves a valid list passes the
// guard (startup reaches the later --review-resolution abort), is logged, and
// is handed to server.Config (a source pin, as the capacity test does).
func TestServe_ValidDefaultHostGroupLimitsBoots(t *testing.T) {
	t.Setenv("FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS", "verify=2")
	code, log := serveWithProfile(t, "-default-host-group-limit=preview-target=3", bootstrapAbortFlag)
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d (aborts at the invalid --review-resolution, AFTER the group-limit guard); log:\n%s", code, exitFailure, log)
	}
	if strings.Contains(log, "invalid --default-host-group-limit") {
		t.Errorf("a valid default host group limit list was refused:\n%s", log)
	}
	if !strings.Contains(log, "review-resolution") {
		t.Errorf("startup did not reach the later --review-resolution guard:\n%s", log)
	}
	if !strings.Contains(log, `"default_host_group_limits":{"preview-target":3,"verify":2}`) {
		t.Errorf("start-up did not log the resolved default host group limits:\n%s", log)
	}
	src, err := os.ReadFile("serve.go")
	if err != nil {
		t.Fatalf("read serve.go: %v", err)
	}
	if !strings.Contains(string(src), "cfg.DefaultHostGroupLimits = defaultHostGroupLimitsResolved") {
		t.Error("serve.go does not hand the resolved --default-host-group-limit list to server.Config.DefaultHostGroupLimits; the flag would be validated and then discarded")
	}
}

// TestServe_UnsetDefaultHostGroupLimitsLogsUnset: with neither source set,
// start-up logs the fallback as unset rather than refusing.
func TestServe_UnsetDefaultHostGroupLimitsLogsUnset(t *testing.T) {
	t.Setenv("FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS", "")
	code, log := serveWithProfile(t, bootstrapAbortFlag)
	if code != exitFailure || strings.Contains(log, "invalid --default-host-group-limit") {
		t.Fatalf("runServe exit = %d; log:\n%s", code, log)
	}
	if !strings.Contains(log, `"default_host_group_limits":"unset"`) {
		t.Errorf("start-up did not log the unset default host group limits:\n%s", log)
	}
}

// TestServe_DispatchWatchdogWithoutLivenessRefusesToBoot pins the #2744
// CONDITION 3 fail-closed startup refusal THROUGH runServe: enabling the
// dispatch watchdog on a RunRepo that cannot supply the dispatch-liveness signal
// must refuse to boot and say why, not silently run a heartbeat-defeatable or
// never-firing watchdog. With no -db configured cfg.RunRepo is nil, which does
// not satisfy run.DispatchLivenessLister — the same absence a non-Postgres repo
// would present. Asserts the observable outcome (exitFailure) plus the naming of
// the missing capability, not an error string alone. Deleting the serve.go guard
// leaves the process booting (exitOK/hang) and reddens this test.
func TestServe_DispatchWatchdogWithoutLivenessRefusesToBoot(t *testing.T) {
	t.Setenv("FISHHAWKD_ENABLE_DISPATCH_WATCHDOG", "")
	var log bytes.Buffer
	code := runServe([]string{"-enable-dispatch-watchdog"}, &log)
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d — --enable-dispatch-watchdog with no capable RunRepo must refuse to boot; log:\n%s", code, exitFailure, log.String())
	}
	if !strings.Contains(log.String(), "dispatch-liveness capability") {
		t.Errorf("refusal log did not name the missing dispatch-liveness capability; log:\n%s", log.String())
	}
}

// TestDispatchWatchdogCapabilityError pins BOTH directions of the #2744
// boot-time dispatch-liveness pre-check that TestServe_DispatchWatchdogWithout...
// only exercises negatively. The runServe negative path cannot reach the POSITIVE
// case: it would need a live database-backed RunRepo. Driving the pure helper
// closes that gap — runpkg.NewPostgresRepository(nil) carries
// run.DispatchLivenessLister (the compile-time assertion in
// run/dispatchliveness.go guarantees it) and must boot clean, so a decorator or
// wiring change that hid the capability from a valid deployment would redden this
// test rather than only misfire in production. runpkg.BaseFake and a nil repo are
// the no-capability vehicles that must refuse startup.
func TestDispatchWatchdogCapabilityError(t *testing.T) {
	for _, tc := range []struct {
		name    string
		repo    runpkg.Repository
		wantErr bool
	}{
		{"nil repo refuses (DB-less, watchdog enabled)", nil, true},
		{"non-liveness repo refuses startup", runpkg.BaseFake{}, true},
		{"postgres repo boots (positive path)", runpkg.NewPostgresRepository(nil), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Fail fast if the no-capability vehicle silently regained the
			// capability — a vacuous pass otherwise.
			if _, ok := tc.repo.(runpkg.DispatchLivenessLister); ok && tc.wantErr {
				t.Fatalf("vehicle %T unexpectedly implements DispatchLivenessLister", tc.repo)
			}
			err := dispatchWatchdogCapabilityError(tc.repo)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("dispatchWatchdogCapabilityError(%T) = nil, want an error", tc.repo)
				}
				if !strings.Contains(err.Error(), "dispatch-liveness capability") {
					t.Errorf("error does not name the missing capability: %v", err)
				}
			} else if err != nil {
				t.Errorf("dispatchWatchdogCapabilityError(%T) = %v, want nil (positive path)", tc.repo, err)
			}
		})
	}
}

// TestResolveOAuthIssuer covers the AS issuer validation (ADR-076 slice 3,
// #2436), including CONDITION 4: a path-bearing issuer is refused at startup
// because the fixed /.well-known route does not serve its RFC 8414 discovery
// URL.
func TestResolveOAuthIssuer(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{name: "empty leaves AS off", in: "", want: ""},
		{name: "valid https origin", in: "https://as.example", want: "https://as.example"},
		{name: "trailing slash normalized", in: "https://as.example/", want: "https://as.example"},
		{name: "non-https refused", in: "http://as.example", wantErr: true},
		{name: "path-bearing refused (CONDITION 4)", in: "https://as.example/sub", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveOAuthIssuer(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("resolveOAuthIssuer(%q) = %q, nil; want an error", tc.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveOAuthIssuer(%q): %v", tc.in, err)
			}
			if got != tc.want {
				t.Errorf("resolveOAuthIssuer(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestResolveOAuthResource(t *testing.T) {
	if got, err := resolveOAuthResource(""); err != nil || got != "" {
		t.Fatalf("empty resource: got %q, %v; want \"\", nil", got, err)
	}
	if got, err := resolveOAuthResource("https://as.example/mcp"); err != nil || got != "https://as.example/mcp" {
		t.Fatalf("valid resource: got %q, %v", got, err)
	}
	if _, err := resolveOAuthResource("not a uri"); err == nil {
		t.Fatal("unparseable resource must be refused")
	}
}

// TestResolveOAuthTTLs_DefaultsApplied pins the flag defaults (60s / 1h / 336h).
func TestResolveOAuthTTLs_DefaultsApplied(t *testing.T) {
	t.Setenv("FISHHAWKD_OAUTH_CODE_TTL", "")
	t.Setenv("FISHHAWKD_OAUTH_ACCESS_TOKEN_TTL", "")
	t.Setenv("FISHHAWKD_OAUTH_REFRESH_TOKEN_TTL", "")
	if got := envOrDuration("FISHHAWKD_OAUTH_CODE_TTL", 60*time.Second); got != 60*time.Second {
		t.Errorf("code ttl default = %v", got)
	}
	if got := envOrDuration("FISHHAWKD_OAUTH_ACCESS_TOKEN_TTL", 15*time.Minute); got != 15*time.Minute {
		t.Errorf("access ttl default = %v", got)
	}
	if got := envOrDuration("FISHHAWKD_OAUTH_REFRESH_TOKEN_TTL", 336*time.Hour); got != 336*time.Hour {
		t.Errorf("refresh ttl default = %v", got)
	}
}

// TestServeFlagDefault_OAuthAccessTokenTTL pins the REGISTERED default of
// --oauth-access-token-ttl at 15m (E66.5 / #2393) by driving runServe's own
// usage output, the way TestServeRegistersRepoACLTTLFlag does: the literal in
// serve.go is the value under test, not a copy the test supplies itself. The
// server-side resolved default is pinned separately by
// TestResolveOAuthASState_DefaultAccessTokenTTLIsFifteenMinutes; both must
// agree, and the credstore refresh skew is derived from this value.
func TestServeFlagDefault_OAuthAccessTokenTTL(t *testing.T) {
	t.Setenv("FISHHAWKD_OAUTH_ACCESS_TOKEN_TTL", "")
	var logSink bytes.Buffer
	if code := runServe([]string{"-h"}, &logSink); code != exitFailure {
		t.Fatalf("runServe(-h) = %d, want %d (parse aborts before serving)", code, exitFailure)
	}
	usage := logSink.String()
	const header = "  -oauth-access-token-ttl duration\n"
	i := strings.Index(usage, header)
	if i < 0 {
		t.Fatalf("runServe usage does not register --oauth-access-token-ttl as a duration flag; got:\n%s", usage)
	}
	entry := usage[i+len(header):]
	if j := strings.Index(entry, "\n  -"); j >= 0 {
		entry = entry[:j]
	}
	if want := "(default 15m0s)"; !strings.Contains(entry, want) {
		t.Errorf("--oauth-access-token-ttl entry = %q, want it to carry %s", entry, want)
	}
}

// resolveOAuthCIMDLimiterFlags drives serve.go's OWN registerOAuthCIMDLimiterFlags
// on a fresh flag set and parses args, so the test asserts the production flag
// declarations — names, env fallbacks, and defaults — rather than re-deriving
// them from literals it supplies itself. A misspelled/deleted flag, a broken
// flag-over-env precedence, or a flipped default in serve.go fails here.
func resolveOAuthCIMDLimiterFlags(t *testing.T, args []string) *oauthCIMDLimiterFlags {
	t.Helper()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := registerOAuthCIMDLimiterFlags(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatalf("parse: %v", err)
	}
	return f
}

// TestResolveOAuthCIMDLimiterFlags pins the five #2441 knobs by driving
// serve.go's registerOAuthCIMDLimiterFlags directly (runServe's cfg.X assignment
// is the systemic gap tracked at #2443, deliberately not claimed here). It
// covers the registered defaults (env unset), the env fallback, and the
// explicit-flag-over-env precedence — including the DEFAULT-OFF pin for the
// loopback gate: flipping any production default fails here where a duplicated
// literal or a scope-presence check would pass.
func TestResolveOAuthCIMDLimiterFlags(t *testing.T) {
	for _, k := range []string{
		"FISHHAWKD_OAUTH_CIMD_RATE_BURST", "FISHHAWKD_OAUTH_CIMD_RATE_INTERVAL",
		"FISHHAWKD_OAUTH_CIMD_GLOBAL_RATE_BURST", "FISHHAWKD_OAUTH_CIMD_GLOBAL_RATE_INTERVAL",
		"FISHHAWKD_OAUTH_REQUIRE_LOOPBACK",
	} {
		t.Setenv(k, "")
	}

	t.Run("registered defaults with the env unset", func(t *testing.T) {
		f := resolveOAuthCIMDLimiterFlags(t, nil)
		if *f.rateBurst != 5 {
			t.Errorf("source burst default = %d, want 5", *f.rateBurst)
		}
		if *f.rateInterval != 10*time.Second {
			t.Errorf("source interval default = %v, want 10s", *f.rateInterval)
		}
		if *f.globalRateBurst != 30 {
			t.Errorf("global burst default = %d, want 30", *f.globalRateBurst)
		}
		if *f.globalRateInterval != time.Second {
			t.Errorf("global interval default = %v, want 1s", *f.globalRateInterval)
		}
		// DEFAULT-OFF pin: the production flag default is false with the env
		// unset. A serve.go default flipped to true fails HERE.
		if *f.requireLoopback {
			t.Error("loopback gate must default OFF (false) with the env unset")
		}
	})

	t.Run("env override wins over the registered default", func(t *testing.T) {
		t.Setenv("FISHHAWKD_OAUTH_CIMD_RATE_BURST", "9")
		t.Setenv("FISHHAWKD_OAUTH_CIMD_RATE_INTERVAL", "3s")
		t.Setenv("FISHHAWKD_OAUTH_CIMD_GLOBAL_RATE_BURST", "77")
		t.Setenv("FISHHAWKD_OAUTH_CIMD_GLOBAL_RATE_INTERVAL", "2s")
		t.Setenv("FISHHAWKD_OAUTH_REQUIRE_LOOPBACK", "true")
		f := resolveOAuthCIMDLimiterFlags(t, nil)
		if *f.rateBurst != 9 {
			t.Errorf("source burst override = %d, want 9", *f.rateBurst)
		}
		if *f.rateInterval != 3*time.Second {
			t.Errorf("source interval override = %v, want 3s", *f.rateInterval)
		}
		if *f.globalRateBurst != 77 {
			t.Errorf("global burst override = %d, want 77", *f.globalRateBurst)
		}
		if *f.globalRateInterval != 2*time.Second {
			t.Errorf("global interval override = %v, want 2s", *f.globalRateInterval)
		}
		if !*f.requireLoopback {
			t.Error("loopback gate env override to true must win")
		}
	})

	t.Run("explicit flag arg wins over the env", func(t *testing.T) {
		// Env says one thing; the explicit flag must override each knob,
		// including flipping the loopback gate back OFF.
		t.Setenv("FISHHAWKD_OAUTH_CIMD_RATE_BURST", "9")
		t.Setenv("FISHHAWKD_OAUTH_CIMD_GLOBAL_RATE_BURST", "77")
		t.Setenv("FISHHAWKD_OAUTH_REQUIRE_LOOPBACK", "true")
		f := resolveOAuthCIMDLimiterFlags(t, []string{
			"--oauth-cimd-rate-burst", "11",
			"--oauth-cimd-rate-interval", "7s",
			"--oauth-cimd-global-rate-burst", "88",
			"--oauth-cimd-global-rate-interval", "4s",
			"--oauth-require-loopback=false",
		})
		if *f.rateBurst != 11 {
			t.Errorf("source burst = %d, want 11 (flag over env)", *f.rateBurst)
		}
		if *f.rateInterval != 7*time.Second {
			t.Errorf("source interval = %v, want 7s (flag over env)", *f.rateInterval)
		}
		if *f.globalRateBurst != 88 {
			t.Errorf("global burst = %d, want 88 (flag over env)", *f.globalRateBurst)
		}
		if *f.globalRateInterval != 4*time.Second {
			t.Errorf("global interval = %v, want 4s (flag over env)", *f.globalRateInterval)
		}
		if *f.requireLoopback {
			t.Error("explicit --oauth-require-loopback=false must win over the env true")
		}
	})
}

// TestServe_ConstructsDefaultCIMDFetcherWhenIssuerConfigured is the production
// half of FIX 2: an issuer makes the fetcher non-nil (so the misconfigured
// verdict is unreachable in production); no issuer leaves it nil.
func TestServe_ConstructsDefaultCIMDFetcherWhenIssuerConfigured(t *testing.T) {
	if f := newOAuthCIMDFetcher(""); f != nil {
		t.Fatal("no issuer must leave the fetcher nil")
	}
	if f := newOAuthCIMDFetcher("https://as.example"); f == nil {
		t.Fatal("an issuer must construct a non-nil CIMD fetcher")
	}
}

// TestMcpRouteServerConfig pins the /mcp route's production wiring (#2479): the
// factory must build its mcpserver.Config with HTTPTransport:true (fishhawkd is
// a long-lived daemon, so the runner-spawning verbs must refuse an omitted or
// relative working_dir), plus the URL/token passthrough. Without this the
// mcpserver-level behaviour could be perfect while the route shipped the
// permissive zero value.
func TestMcpRouteServerConfig(t *testing.T) {
	cfg := mcpRouteServerConfig("http://127.0.0.1:8080", "fhk_x", "")
	if !cfg.HTTPTransport {
		t.Error("HTTPTransport = false, want true (the /mcp route serves over HTTP on the daemon)")
	}
	if cfg.BackendURL != "http://127.0.0.1:8080" {
		t.Errorf("BackendURL = %q, want http://127.0.0.1:8080", cfg.BackendURL)
	}
	if cfg.APIToken != "fhk_x" {
		t.Errorf("APIToken = %q, want fhk_x", cfg.APIToken)
	}
	// The FAIL-CLOSED posture (E66.63 / #3589): an empty raw list yields ZERO
	// roots, which refuses every path-taking verb — not an unrestricted route.
	if len(cfg.AllowedRoots) != 0 {
		t.Errorf("AllowedRoots = %v, want empty for an empty raw list (fail closed)", cfg.AllowedRoots)
	}
}

// TestMCPRouteServerConfig_CarriesAllowedRoots is the DONE-MEANS wiring test for
// the E66.63 / #3589 allow-list on the /mcp route, whose correctness no compiler
// enforces: it asserts the SHIPPED mcpserver.Config value, so a comment-only
// touch of mcpRouteServerConfig fails it. It pins the split on the OS path-list
// separator, blank-entry dropping (a trailing or doubled separator must not
// become an empty root, which would admit everything), and the empty-string case
// yielding zero roots — the fail-closed posture.
func TestMCPRouteServerConfig_CarriesAllowedRoots(t *testing.T) {
	sep := string(os.PathListSeparator)
	ps := string(filepath.Separator)
	a := filepath.Join(ps+"repos", "one")
	b := filepath.Join(ps+"repos", "two")

	cfg := mcpRouteServerConfig("u", "t", a+sep+sep+b+sep)
	want := []string{a, b}
	if len(cfg.AllowedRoots) != len(want) {
		t.Fatalf("AllowedRoots = %v, want %v (split on %q, blanks dropped)", cfg.AllowedRoots, want, sep)
	}
	for i := range want {
		if cfg.AllowedRoots[i] != want[i] {
			t.Errorf("AllowedRoots[%d] = %q, want %q", i, cfg.AllowedRoots[i], want[i])
		}
	}
	// Whitespace-only entries are blanks too.
	if got := mcpRouteServerConfig("u", "t", "   "+sep+"  ").AllowedRoots; len(got) != 0 {
		t.Errorf("AllowedRoots = %v, want empty for a whitespace-only list", got)
	}
	// HTTPTransport stays true regardless — the route always serves over HTTP.
	if !cfg.HTTPTransport {
		t.Error("HTTPTransport = false, want true")
	}
}

// TestRegisterMCPAllowedRootsFlag_WiresFlagAndEnv pins the PRODUCTION
// --mcp-allowed-roots registration runServe uses (E66.63 / #3589), replacing an
// earlier test that asserted only a non-zero runServe exit on an argv which also
// carried --nonexistent-flag — satisfied by the unknown flag alone, so it
// distinguished nothing (the routed test-vacuity concern).
//
// Every row here registers the REAL helper on its own flag.FlagSet and asserts
// the parsed VALUE, so a renamed flag, a renamed env var, a dropped env default
// or an inverted precedence each fail here. It is not a test-local mirror:
// runServe calls this same function.
func TestRegisterMCPAllowedRootsFlag_WiresFlagAndEnv(t *testing.T) {
	newFS := func() *flag.FlagSet {
		fs := flag.NewFlagSet("fishhawkd serve", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		return fs
	}

	t.Run("env_supplies_the_default", func(t *testing.T) {
		t.Setenv("FISHHAWKD_MCP_ALLOWED_ROOTS", "/env/root")
		fs := newFS()
		got := registerMCPAllowedRootsFlag(fs)
		if err := fs.Parse(nil); err != nil {
			t.Fatalf("parse with no args: %v", err)
		}
		if *got != "/env/root" {
			t.Errorf("parsed value = %q, want /env/root from FISHHAWKD_MCP_ALLOWED_ROOTS", *got)
		}
		// The registered DEFAULT (not just the parsed value) must carry the env
		// value, which is what makes the flag omissible in an env-configured
		// deployment.
		if f := fs.Lookup("mcp-allowed-roots"); f == nil {
			t.Fatal("the flag must be registered as mcp-allowed-roots")
		} else if f.DefValue != "/env/root" {
			t.Errorf("DefValue = %q, want /env/root", f.DefValue)
		}
	})

	t.Run("explicit_flag_wins_over_env", func(t *testing.T) {
		t.Setenv("FISHHAWKD_MCP_ALLOWED_ROOTS", "/env/root")
		fs := newFS()
		got := registerMCPAllowedRootsFlag(fs)
		// The flag NAME is asserted by parsing it: a rename in serve.go makes
		// this Parse fail with "flag provided but not defined".
		if err := fs.Parse([]string{"--mcp-allowed-roots", "/flag/root"}); err != nil {
			t.Fatalf("the production flag name must parse: %v", err)
		}
		if *got != "/flag/root" {
			t.Errorf("parsed value = %q, want /flag/root — an explicit flag must beat the env default", *got)
		}
	})

	t.Run("unset_env_is_the_empty_fail_closed_default", func(t *testing.T) {
		t.Setenv("FISHHAWKD_MCP_ALLOWED_ROOTS", "")
		fs := newFS()
		got := registerMCPAllowedRootsFlag(fs)
		if err := fs.Parse(nil); err != nil {
			t.Fatalf("parse with no args: %v", err)
		}
		if *got != "" {
			t.Errorf("parsed value = %q, want empty (the fail-closed default)", *got)
		}
		// And the empty raw value is what mcpRouteServerConfig turns into ZERO
		// roots — the fail-closed posture, not an unrestricted route.
		if roots := mcpRouteServerConfig("u", "t", *got).AllowedRoots; len(roots) != 0 {
			t.Errorf("AllowedRoots = %v, want empty for the unset default", roots)
		}
	})
}

// TestRunServe_RegistersMCPAllowedRootsFlag binds the helper above to the REAL
// runServe flag set, which the helper test alone cannot: it asserts that
// runServe's own parse ACCEPTS --mcp-allowed-roots by name. Discrimination comes
// from a self-paired argv — the same invocation with a deliberately unknown flag
// must produce the "not defined" parse error, and the known-flag invocation must
// NOT. An argv carrying only --mcp-allowed-roots is failed deliberately AFTER
// parsing, by an invalid --operator-min-permission, so runServe returns without
// dialing a database or binding a port.
func TestRunServe_RegistersMCPAllowedRootsFlag(t *testing.T) {
	run := func(args ...string) string {
		var sink bytes.Buffer
		if code := runServe(args, &sink); code == 0 {
			t.Fatalf("runServe(%v) = 0, want non-zero; output: %s", args, sink.String())
		}
		return sink.String()
	}

	known := run("--mcp-allowed-roots", "/repos", "--operator-min-permission", "not-a-permission")
	if strings.Contains(known, "not defined") {
		t.Errorf("runServe rejected --mcp-allowed-roots as an unknown flag; output: %s", known)
	}
	if !strings.Contains(known, "invalid --operator-min-permission") {
		t.Errorf("expected the post-parse failure, meaning both flags parsed; output: %s", known)
	}

	// The self-pair: an actually-unknown flag in the same shape DOES produce the
	// parse error, so the assertion above is not vacuous.
	unknown := run("--definitely-not-a-fishhawkd-flag", "/repos")
	if !strings.Contains(unknown, "not defined") {
		t.Errorf("an unknown flag must draw a parse error; output: %s", unknown)
	}
}

// resolveReviewGroundingConfig mirrors runServe's --review-grounding and
// --reviewer-env-passthrough flag wiring (#2486) and the handoff into
// server.Config, so the env > flag resolution AND the Config wiring are
// unit-testable without booting the server. It builds the two Config fields
// exactly as runServe builds them (ReviewGroundingDisabled = !review-grounding).
// The unset default MUST track serve.go's — a drifted mirror asserts a posture
// the daemon does not ship, which is exactly what #2522 found here.
func resolveReviewGroundingConfig(t *testing.T, args []string) server.Config {
	t.Helper()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	grounding := fs.Bool("review-grounding",
		envOrBool("FISHHAWKD_REVIEW_GROUNDING", false), "test")
	passthrough := fs.String("reviewer-env-passthrough",
		envOr("FISHHAWKD_REVIEWER_ENV_PASSTHROUGH", ""), "test")
	if err := fs.Parse(args); err != nil {
		t.Fatalf("parse: %v", err)
	}
	return server.Config{
		ReviewGroundingDisabled: !*grounding,
		ReviewerEnvPassthrough:  parseReviewerEnvPassthrough(*passthrough),
	}
}

// TestResolveReviewGroundingConfig pins the #2486 env vars: grounding is OFF when
// unset (ReviewGroundingDisabled true), OFF when FISHHAWKD_REVIEW_GROUNDING is
// false, and the passthrough list parses to trimmed, case-preserving names.
//
// The unset default was corrected DOWN to false here (#2522): this mirror helper
// had drifted from serve.go's real default, so the subtest asserted — and named —
// a posture the daemon does not ship. Flipping the default is a SEPARATE
// operator-filed follow-up gated on a recorded operator harness run passing on
// BOTH adapters.
func TestResolveReviewGroundingConfig(t *testing.T) {
	t.Run("grounding off by default", func(t *testing.T) {
		t.Setenv("FISHHAWKD_REVIEW_GROUNDING", "")
		t.Setenv("FISHHAWKD_REVIEWER_ENV_PASSTHROUGH", "")
		cfg := resolveReviewGroundingConfig(t, nil)
		if !cfg.ReviewGroundingDisabled {
			t.Error("unset FISHHAWKD_REVIEW_GROUNDING must leave grounding OFF")
		}
		if len(cfg.ReviewerEnvPassthrough) != 0 {
			t.Errorf("passthrough = %v, want empty", cfg.ReviewerEnvPassthrough)
		}
	})

	t.Run("kill switch via env", func(t *testing.T) {
		t.Setenv("FISHHAWKD_REVIEW_GROUNDING", "false")
		cfg := resolveReviewGroundingConfig(t, nil)
		if !cfg.ReviewGroundingDisabled {
			t.Error("FISHHAWKD_REVIEW_GROUNDING=false must disable grounding")
		}
	})

	t.Run("passthrough parses case-preserving trimmed names", func(t *testing.T) {
		t.Setenv("FISHHAWKD_REVIEWER_ENV_PASSTHROUGH", " AWS_REGION , , BEDROCK_ENDPOINT ")
		cfg := resolveReviewGroundingConfig(t, nil)
		want := []string{"AWS_REGION", "BEDROCK_ENDPOINT"}
		if len(cfg.ReviewerEnvPassthrough) != len(want) {
			t.Fatalf("passthrough = %v, want %v", cfg.ReviewerEnvPassthrough, want)
		}
		for i := range want {
			if cfg.ReviewerEnvPassthrough[i] != want[i] {
				t.Errorf("passthrough[%d] = %q, want %q", i, cfg.ReviewerEnvPassthrough[i], want[i])
			}
		}
	})
}

// TestEnvOrBool pins the #2486 fix-up parse: a boolean env var honours the
// operator-friendly ParseBool forms (1, TRUE, t, True and their false
// counterparts), not only the exact string "true". An unset or unrecognized
// value falls back to the default. The old `== "true"` comparison silently
// disabled grounding for =1 / =TRUE; this is the counterfactual vehicle for that
// footgun.
func TestEnvOrBool(t *testing.T) {
	const key = "FISHHAWKD_REVIEW_GROUNDING"
	cases := []struct {
		val  string
		def  bool
		want bool
	}{
		{"", true, true},        // unset → default
		{"", false, false},      // unset → default
		{"true", false, true},   // canonical true
		{"false", true, false},  // canonical false
		{"1", false, true},      // the footgun: 1 must mean ON
		{"0", true, false},      // 0 must mean OFF
		{"TRUE", false, true},   // upper case must mean ON
		{"True", false, true},   // title case must mean ON
		{"t", false, true},      // ParseBool short form
		{"garbage", true, true}, // unrecognized → default (true)
		{"garbage", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.val+"/"+map[bool]string{true: "def-on", false: "def-off"}[tc.def], func(t *testing.T) {
			t.Setenv(key, tc.val)
			if got := envOrBool(key, tc.def); got != tc.want {
				t.Errorf("envOrBool(%q, %v) = %v, want %v", tc.val, tc.def, got, tc.want)
			}
		})
	}
}

// TestServe_ReviewGroundingWiring pins the REAL runServe handoff (#2486 fix-up)
// by driving runServe itself and reading the "review grounding configured" log
// line, which logs the RESOLVED cfg fields. This closes the gap the mirror-only
// TestResolveReviewGroundingConfig left: deleting either
// `cfg.ReviewGroundingDisabled = !*reviewGrounding` or the passthrough assignment
// from runServe changes the logged value and fails here. bootstrapAbortFlag
// aborts startup at the invalid --review-resolution, which runs AFTER the
// grounding block, so the log line is observable.
func TestServe_ReviewGroundingWiring(t *testing.T) {
	const line = "review grounding configured"

	// Grounding ships DORMANT (#2522): reviewer reads are not confined to the
	// export, so an unset env var must resolve to disabled=true. This subtest is
	// the pin on that default — flipping serve.go's envOrBool default back to
	// true reddens it, so the dormant posture cannot be undone silently.
	t.Run("unset: grounding OFF, no passthrough", func(t *testing.T) {
		t.Setenv("FISHHAWKD_REVIEW_GROUNDING", "")
		t.Setenv("FISHHAWKD_REVIEWER_ENV_PASSTHROUGH", "")
		code, log := serveWithProfile(t, bootstrapAbortFlag)
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
		}
		if !strings.Contains(log, line) || !strings.Contains(log, `"disabled":true`) {
			t.Errorf("unset must resolve to disabled=true (grounding dormant, #2522):\n%s", log)
		}
		if !strings.Contains(log, `"env_passthrough":0`) {
			t.Errorf("unset passthrough must resolve to env_passthrough=0:\n%s", log)
		}
	})

	t.Run("kill switch env disables", func(t *testing.T) {
		t.Setenv("FISHHAWKD_REVIEW_GROUNDING", "false")
		code, log := serveWithProfile(t, bootstrapAbortFlag)
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
		}
		if !strings.Contains(log, line) || !strings.Contains(log, `"disabled":true`) {
			t.Errorf("FISHHAWKD_REVIEW_GROUNDING=false must resolve to disabled=true:\n%s", log)
		}
	})

	t.Run("operator-friendly =1 keeps grounding on", func(t *testing.T) {
		// The concern-5 footgun end to end: =1 must mean ON (disabled=false), not
		// silently disable grounding as the old `== \"true\"` comparison did.
		t.Setenv("FISHHAWKD_REVIEW_GROUNDING", "1")
		code, log := serveWithProfile(t, bootstrapAbortFlag)
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
		}
		if !strings.Contains(log, line) || !strings.Contains(log, `"disabled":false`) {
			t.Errorf("FISHHAWKD_REVIEW_GROUNDING=1 must keep grounding ON (disabled=false):\n%s", log)
		}
	})

	t.Run("passthrough count wired through", func(t *testing.T) {
		t.Setenv("FISHHAWKD_REVIEW_GROUNDING", "")
		t.Setenv("FISHHAWKD_REVIEWER_ENV_PASSTHROUGH", "AWS_REGION,BEDROCK_ENDPOINT")
		code, log := serveWithProfile(t, bootstrapAbortFlag)
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
		}
		if !strings.Contains(log, line) || !strings.Contains(log, `"env_passthrough":2`) {
			t.Errorf("passthrough must resolve to env_passthrough=2 in the real handoff:\n%s", log)
		}
	})
}

// ---------------------------------------------------------------------------
// Repo-document injection wiring (charter consumer, E54.2 / #2234)
// ---------------------------------------------------------------------------

// docWiringForge is a minimal forge.Forge that can also read files, resolve a
// branch to a commit and report a default branch — the three capabilities the
// document-injection wiring consumes. The rest of the (large) Forge surface is
// embedded from a nil interface, the same trick forge's own registry tests
// use: no other method is called.
type docWiringForge struct {
	forge.Forge
	name          string
	defaultBranch string
	repoErr       error
	gotScope      forge.CredentialScope
	repoCalls     int
	noFetch       bool
}

func (f *docWiringForge) Name() string { return f.name }

func (f *docWiringForge) GetRepository(_ context.Context, scope forge.CredentialScope, _ forge.RepoRef) (*forge.Repository, error) {
	f.repoCalls++
	f.gotScope = scope
	if f.repoErr != nil {
		return nil, f.repoErr
	}
	return &forge.Repository{DefaultBranch: f.defaultBranch}, nil
}

func (f *docWiringForge) FetchFile(context.Context, forge.CredentialScope, forge.RepoRef, string, string) (*forge.FileContent, error) {
	return nil, forge.ErrNotFound
}

func (f *docWiringForge) GetBranchSHA(context.Context, forge.CredentialScope, forge.RepoRef, string) (string, bool, error) {
	return "", false, nil
}

// fetchlessForge satisfies forge.Forge but NOT forge.FileFetcher, so it can
// never be selected for document reads.
type fetchlessForge struct {
	forge.Forge
	name string
}

func (f *fetchlessForge) Name() string { return f.name }

// docGetter builds a forgeGetter over a fixed map, so the preference order is
// asserted without mutating the process-wide forge registry.
func docGetter(m map[string]forge.Forge) forgeGetter {
	return func(id string) (forge.Forge, error) {
		f, ok := m[id]
		if !ok {
			return nil, &forge.UnknownForgeError{ID: id}
		}
		return f, nil
	}
}

func docDeclarationsStub(context.Context, *runpkg.Run, *runpkg.Stage) ([]repodoc.Declaration, string, error) {
	return nil, "", nil
}

// TestSelectDocumentForge_PreferenceOrder pins github-then-gitlab-then-none,
// and that a forge which cannot read files is never selected.
func TestSelectDocumentForge_PreferenceOrder(t *testing.T) {
	gh := &docWiringForge{name: "github", defaultBranch: "main"}
	gl := &docWiringForge{name: "gitlab", defaultBranch: "trunk"}

	for _, tc := range []struct {
		name     string
		registry map[string]forge.Forge
		want     string
	}{
		{"both registered prefers github", map[string]forge.Forge{"github": gh, "gitlab": gl}, "github"},
		{"gitlab only falls back", map[string]forge.Forge{"gitlab": gl}, "gitlab"},
		{"github only", map[string]forge.Forge{"github": gh}, "github"},
		{"neither registered", map[string]forge.Forge{}, ""},
		{"registered but cannot read files", map[string]forge.Forge{"github": &fetchlessForge{name: "github"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, got := selectDocumentForge(docGetter(tc.registry))
			if got != tc.want {
				t.Errorf("selected forge = %q, want %q", got, tc.want)
			}
		})
	}
	if _, _, got := selectDocumentForge(nil); got != "" {
		t.Errorf("selectDocumentForge(nil) = %q, want \"\"", got)
	}
}

// TestWireDocumentInjection_AllFourOrNone is the invariant that keeps
// resolveInjectedDocuments's misconfiguration branch (a configured declaration
// seam with a nil resolver, which fails EVERY prompt request) unreachable in
// production: the four Config members are installed together or not at all.
func TestWireDocumentInjection_AllFourOrNone(t *testing.T) {
	ghScope := func(context.Context, string, string) (forge.CredentialScope, error) {
		return forge.FromRef("github:1"), nil
	}

	t.Run("forge registered wires all four", func(t *testing.T) {
		var cfg server.Config
		id := wireDocumentInjection(&cfg, docGetter(map[string]forge.Forge{
			"github": &docWiringForge{name: "github", defaultBranch: "main"},
		}), ghScope, docDeclarationsStub)
		if id != "github" {
			t.Fatalf("selected forge = %q, want github", id)
		}
		if cfg.DocumentResolver == nil || cfg.DocumentScope == nil || cfg.DocumentBaseRef == nil || cfg.DocumentDeclarations == nil {
			t.Fatalf("wiring left a member nil: resolver=%v scope=%v baseRef=%v decls=%v",
				cfg.DocumentResolver != nil, cfg.DocumentScope != nil, cfg.DocumentBaseRef != nil, cfg.DocumentDeclarations != nil)
		}
	})

	t.Run("no forge leaves all four nil", func(t *testing.T) {
		var cfg server.Config
		if id := wireDocumentInjection(&cfg, docGetter(map[string]forge.Forge{}), ghScope, docDeclarationsStub); id != "" {
			t.Fatalf("selected forge = %q, want \"\" (nothing registered)", id)
		}
		if cfg.DocumentDeclarations != nil && cfg.DocumentResolver == nil {
			t.Fatal("DocumentDeclarations is wired while DocumentResolver is nil — every prompt request would fail")
		}
		if cfg.DocumentResolver != nil || cfg.DocumentScope != nil || cfg.DocumentBaseRef != nil || cfg.DocumentDeclarations != nil {
			t.Fatal("a no-forge deployment must leave the whole document seam nil")
		}
	})

	t.Run("github without a scope resolver wires nothing", func(t *testing.T) {
		var cfg server.Config
		if id := wireDocumentInjection(&cfg, docGetter(map[string]forge.Forge{
			"github": &docWiringForge{name: "github", defaultBranch: "main"},
		}), nil, docDeclarationsStub); id != "" {
			t.Fatalf("selected forge = %q, want \"\"", id)
		}
		if cfg.DocumentDeclarations != nil || cfg.DocumentResolver != nil {
			t.Fatal("a partial github wiring must install nothing")
		}
	})

	t.Run("gitlab fallback uses the deployment credential scope", func(t *testing.T) {
		var cfg server.Config
		gl := &docWiringForge{name: "gitlab", defaultBranch: "trunk"}
		if id := wireDocumentInjection(&cfg, docGetter(map[string]forge.Forge{"gitlab": gl}), nil, docDeclarationsStub); id != "gitlab" {
			t.Fatalf("selected forge = %q, want gitlab", id)
		}
		scope, err := cfg.DocumentScope(context.Background(), forge.RepoRef{Owner: "g", Name: "p"})
		if err != nil {
			t.Fatalf("DocumentScope: %v", err)
		}
		if scope != forge.FromRef(gitlabDeploymentScopeRef) {
			t.Errorf("gitlab document scope = %v, want the deployment scope %q", scope, gitlabDeploymentScopeRef)
		}
	})
}

// docProviderResolver is a fixed-answer server.ProviderResolver keyed by
// "owner/name". It is the COLLISION fixture: the same owner/name names a real,
// readable repository on BOTH forges, and the accounts row is the only thing
// that says which one the run actually belongs to.
type docProviderResolver struct {
	byRepo map[string]string
	err    error
}

func (d docProviderResolver) ResolveProvider(_ context.Context, repo string) (string, bool, error) {
	if d.err != nil {
		return "", false, d.err
	}
	p, ok := d.byRepo[repo]
	return p, ok, nil
}

// TestWireDocumentInjection_CrossForgeOwnershipGuard is the cross-repository
// provenance control. Selecting github for a MIXED deployment does not by
// itself stop a gitlab-hosted repo from resolving: forge.RepoRef carries only
// owner/name, so `acme/widgets` on gitlab would be read as `acme/widgets` on
// github and the prompt would carry THAT repository's charter — a wrong
// document, not the refusal the mixed-forge guarantee claims.
//
// Every subtest drives the COLLISION directly: one owner/name, two forges.
func TestWireDocumentInjection_CrossForgeOwnershipGuard(t *testing.T) {
	ctx := context.Background()
	ghScope := func(context.Context, string, string) (forge.CredentialScope, error) {
		return forge.FromRef("github:1"), nil
	}
	// acme/widgets exists on BOTH forges. Note the github fake resolves this
	// ref happily — the bad outcome is available BY CONSTRUCTION, so a missing
	// guard shows up as a successful read of the wrong repository rather than
	// as an unrelated transport error.
	collision := forge.RepoRef{Owner: "acme", Name: "widgets"}

	mixedRegistry := func() (map[string]forge.Forge, *docWiringForge) {
		gh := &docWiringForge{name: "github", defaultBranch: "main"}
		return map[string]forge.Forge{
			"github": gh,
			"gitlab": &docWiringForge{name: "gitlab", defaultBranch: "trunk"},
		}, gh
	}

	t.Run("gitlab-owned repo is refused by the selected github forge", func(t *testing.T) {
		reg, gh := mixedRegistry()
		var cfg server.Config
		cfg.RepoProviders = docProviderResolver{byRepo: map[string]string{"acme/widgets": "gitlab"}}
		if id := wireDocumentInjection(&cfg, docGetter(reg), ghScope, docDeclarationsStub); id != "github" {
			t.Fatalf("selected forge = %q, want github", id)
		}
		_, err := cfg.DocumentScope(ctx, collision)
		if err == nil {
			t.Fatal("a gitlab-registered repo resolved a github credential scope; owner/name does not identify a repository across forges")
		}
		if !strings.Contains(err.Error(), "gitlab") || !strings.Contains(err.Error(), "acme/widgets") {
			t.Errorf("err = %v, want a message naming the owning forge and the repo", err)
		}
		// The default-branch lookup rides the same scope resolver, so it is
		// refused too — and with ZERO calls into the github forge.
		if _, err := cfg.DocumentBaseRef(ctx, collision); err == nil {
			t.Error("the default-branch lookup resolved through github for a gitlab-registered repo")
		}
		if gh.repoCalls != 0 {
			t.Errorf("github forge called %d times for a gitlab-registered repo, want 0", gh.repoCalls)
		}
	})

	t.Run("github-owned repo with the identical owner/name still resolves", func(t *testing.T) {
		reg, gh := mixedRegistry()
		var cfg server.Config
		cfg.RepoProviders = docProviderResolver{byRepo: map[string]string{"acme/widgets": "github"}}
		wireDocumentInjection(&cfg, docGetter(reg), ghScope, docDeclarationsStub)
		scope, err := cfg.DocumentScope(ctx, collision)
		if err != nil {
			t.Fatalf("a github-registered repo was refused by the github forge: %v", err)
		}
		if scope != forge.FromRef("github:1") {
			t.Errorf("scope = %v, want the resolved github installation scope", scope)
		}
		ref, err := cfg.DocumentBaseRef(ctx, collision)
		if err != nil || ref != "main" {
			t.Errorf("base ref = %q, err = %v; want the github default branch", ref, err)
		}
		if gh.repoCalls != 1 {
			t.Errorf("github forge called %d times, want 1", gh.repoCalls)
		}
	})

	t.Run("gitlab selected refuses a github-registered repo", func(t *testing.T) {
		var cfg server.Config
		cfg.RepoProviders = docProviderResolver{byRepo: map[string]string{"acme/widgets": "github"}}
		gl := &docWiringForge{name: "gitlab", defaultBranch: "trunk"}
		if id := wireDocumentInjection(&cfg, docGetter(map[string]forge.Forge{"gitlab": gl}), nil, docDeclarationsStub); id != "gitlab" {
			t.Fatalf("selected forge = %q, want gitlab", id)
		}
		if _, err := cfg.DocumentScope(ctx, collision); err == nil {
			t.Fatal("a github-registered repo resolved through the gitlab forge")
		}
		if gl.repoCalls != 0 {
			t.Errorf("gitlab forge called %d times for a github-registered repo, want 0", gl.repoCalls)
		}
	})

	t.Run("ambiguous owner on a MIXED deployment is refused", func(t *testing.T) {
		reg, _ := mixedRegistry()
		var cfg server.Config
		cfg.RepoProviders = docProviderResolver{byRepo: map[string]string{}} // found=false
		wireDocumentInjection(&cfg, docGetter(reg), ghScope, docDeclarationsStub)
		if _, err := cfg.DocumentScope(ctx, collision); err == nil {
			t.Fatal("an unattributable repo resolved through github on a deployment where gitlab could own it")
		}
	})

	t.Run("ambiguous owner on a SINGLE-forge deployment still resolves", func(t *testing.T) {
		var cfg server.Config
		cfg.RepoProviders = docProviderResolver{byRepo: map[string]string{}}
		wireDocumentInjection(&cfg, docGetter(map[string]forge.Forge{
			"github": &docWiringForge{name: "github", defaultBranch: "main"},
		}), ghScope, docDeclarationsStub)
		if _, err := cfg.DocumentScope(ctx, collision); err != nil {
			t.Fatalf("the guard switched document injection off for a single-forge deployment with no accounts row: %v", err)
		}
	})

	t.Run("no provider resolver on a MIXED deployment is refused", func(t *testing.T) {
		reg, _ := mixedRegistry()
		var cfg server.Config // RepoProviders nil (no database)
		wireDocumentInjection(&cfg, docGetter(reg), ghScope, docDeclarationsStub)
		if _, err := cfg.DocumentScope(ctx, collision); err == nil {
			t.Fatal("a mixed deployment with no discriminator read a document through github anyway")
		}
	})

	t.Run("provider resolution error fails closed", func(t *testing.T) {
		reg, gh := mixedRegistry()
		var cfg server.Config
		cfg.RepoProviders = docProviderResolver{err: errors.New("db down")}
		wireDocumentInjection(&cfg, docGetter(reg), ghScope, docDeclarationsStub)
		_, err := cfg.DocumentScope(ctx, collision)
		if err == nil || !strings.Contains(err.Error(), "db down") {
			t.Fatalf("err = %v, want the discriminator failure surfaced as a refusal", err)
		}
		if gh.repoCalls != 0 {
			t.Errorf("github forge called %d times after a discriminator failure, want 0", gh.repoCalls)
		}
	})
}

// TestDocumentBaseRefResolver pins the base-ref adapter: it returns the
// forge's DEFAULT BRANCH, surfaces a forge error, and REFUSES an empty default
// branch rather than handing repodoc the empty ref (which a forge reads as the
// default branch — a mutable read).
func TestDocumentBaseRefResolver(t *testing.T) {
	repo := forge.RepoRef{Owner: "o", Name: "r"}
	scope := func(context.Context, forge.RepoRef) (forge.CredentialScope, error) {
		return forge.FromRef("github:7"), nil
	}

	t.Run("returns the default branch", func(t *testing.T) {
		f := &docWiringForge{name: "github", defaultBranch: "trunk"}
		got, err := documentBaseRefResolver(f, scope)(context.Background(), repo)
		if err != nil {
			t.Fatalf("resolver err = %v", err)
		}
		if got != "trunk" {
			t.Errorf("base ref = %q, want the forge's default branch %q", got, "trunk")
		}
		if f.gotScope != forge.FromRef("github:7") {
			t.Errorf("forge called with scope %v, want the resolved credential scope", f.gotScope)
		}
	})

	t.Run("refuses an empty default branch", func(t *testing.T) {
		_, err := documentBaseRefResolver(&docWiringForge{name: "github"}, scope)(context.Background(), repo)
		if err == nil {
			t.Fatal("an empty default branch was accepted; it must be refused (an empty ref is a mutable read)")
		}
		if !strings.Contains(err.Error(), "no default branch") {
			t.Errorf("err = %v, want a message naming the missing default branch", err)
		}
	})

	t.Run("surfaces a forge error", func(t *testing.T) {
		_, err := documentBaseRefResolver(&docWiringForge{name: "github", repoErr: errors.New("boom")}, scope)(context.Background(), repo)
		if err == nil || !strings.Contains(err.Error(), "boom") {
			t.Errorf("err = %v, want the forge error surfaced", err)
		}
	})

	t.Run("surfaces a credential-scope error", func(t *testing.T) {
		bad := func(context.Context, forge.RepoRef) (forge.CredentialScope, error) {
			return forge.CredentialScope{}, errors.New("no installation")
		}
		_, err := documentBaseRefResolver(&docWiringForge{name: "github", defaultBranch: "main"}, bad)(context.Background(), repo)
		if err == nil || !strings.Contains(err.Error(), "no installation") {
			t.Errorf("err = %v, want the scope error surfaced", err)
		}
	})
}

// -------- GitLab federated identity wiring (E66.4 / #2392) --------

// TestResolveGitLabIdentityProvider_BothOrNeither pins the config gate:
// the device flow needs BOTH the instance base URL and the NON-Confidential
// device client id, and there is deliberately NO fallback from the device
// client id to the Confidential browser-leg client id (binding constraint 7).
func TestResolveGitLabIdentityProvider_BothOrNeither(t *testing.T) {
	for _, tc := range []struct {
		name           string
		baseURL, devID string
		wantProvider   bool
	}{
		{"both", "https://gitlab.example.test", "gl-device", true},
		{"base url alone", "https://gitlab.example.test", "", false},
		{"device client id alone", "", "gl-device", false},
		{"neither", "", "", false},
		{"whitespace-only device id", "https://gitlab.example.test", "   ", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveGitLabIdentityProvider(tc.baseURL, tc.devID, nil)
			if (got != nil) != tc.wantProvider {
				t.Fatalf("resolveGitLabIdentityProvider(%q, %q) = %#v, want non-nil: %v",
					tc.baseURL, tc.devID, got, tc.wantProvider)
			}
			if got == nil {
				return
			}
			if _, ok := got.(*identity.GitLabIdentityProvider); !ok {
				t.Errorf("provider = %T, want *identity.GitLabIdentityProvider", got)
			}
		})
	}
}

// TestResolveGitLabIdentityProvider_NoFallbackFromBrowserClientID is the
// explicit no-fallback assertion (binding constraint 7). A deployment with
// the full Confidential BROWSER trio but no FISHHAWKD_GITLAB_DEVICE_CLIENT_ID
// must leave the GitLab identity provider NIL: a Confidential application
// cannot serve the client_id-only RFC 8628 device grant, so silently reusing
// the browser id would advertise an id the CLI cannot drive. This fails if a
// fallback is ever reintroduced, which a comment-only touch of the flag block
// could not satisfy.
func TestResolveGitLabIdentityProvider_NoFallbackFromBrowserClientID(t *testing.T) {
	// The browser-leg client id is a real, plausible value; the point is that
	// it is NOT reachable from this call at all.
	const browserClientID = "gl-confidential-browser-app"
	if got := resolveGitLabIdentityProvider("https://gitlab.example.test", "", nil); got != nil {
		t.Fatalf("provider = %#v, want nil: the Confidential browser client id %q must not be used as a device-flow fallback",
			got, browserClientID)
	}
	body, err := os.ReadFile("serve.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "resolveGitLabIdentityProvider(*gitlabBaseURL, *gitlabOAuthClientID") {
		t.Error("serve.go wires the Confidential browser client id into the device-flow gate; the two ids must stay independent")
	}
}

// TestResolveGitLabIdentityProvider_TokenAccessorReaches pins that the
// deployment-credential accessor serve.go builds actually reaches the
// constructed provider's unexported token field — otherwise the members reads
// stay anonymous even when FISHHAWKD_GITLAB_TOKEN is configured.
func TestResolveGitLabIdentityProvider_TokenAccessorReaches(t *testing.T) {
	accessor := func(context.Context) (string, error) { return "glpat-deployment", nil }
	for _, tc := range []struct {
		name    string
		token   func(context.Context) (string, error)
		wantNil bool
	}{
		{"accessor wired", accessor, false},
		{"no accessor", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := resolveGitLabIdentityProvider("https://gitlab.example.test", "gl-device", tc.token)
			gl, ok := p.(*identity.GitLabIdentityProvider)
			if !ok {
				t.Fatalf("provider = %T, want *identity.GitLabIdentityProvider", p)
			}
			f := reflect.ValueOf(gl).Elem().FieldByName("token")
			if !f.IsValid() {
				t.Fatal("GitLabIdentityProvider has no token field; passthrough test is stale")
			}
			if f.IsNil() != tc.wantNil {
				t.Errorf("provider.token IsNil = %v, want %v", f.IsNil(), tc.wantNil)
			}
		})
	}
}

// TestGitLabIdentityWarnings covers BOTH half-configured directions, each on
// its own: a configured device leg with no deployment credential (reads go
// anonymous → the mint denies on a private operator repo) and a base URL with
// no device client id (the device flow stays unconfigured, and the
// Confidential browser id is not a fallback).
func TestGitLabIdentityWarnings(t *testing.T) {
	const anonymous = "REST reads stay anonymous"
	const unconfigured = "gitlab device flow unconfigured"
	for _, tc := range []struct {
		name                    string
		baseURL, devID, depTok  string
		wantAnon, wantUnconfigd bool
	}{
		{"fully configured", "https://gl.test", "gl-device", "glpat", false, false},
		{"device leg without deployment token", "https://gl.test", "gl-device", "", true, false},
		{"base url without device client id", "https://gl.test", "", "glpat", false, true},
		{"base url alone", "https://gl.test", "", "", false, true},
		{"gitlab entirely unconfigured", "", "", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(gitlabIdentityWarnings(tc.baseURL, tc.devID, tc.depTok), "\n")
			if strings.Contains(got, anonymous) != tc.wantAnon {
				t.Errorf("anonymous-reads warning present = %v, want %v; warnings:\n%s",
					strings.Contains(got, anonymous), tc.wantAnon, got)
			}
			if strings.Contains(got, unconfigured) != tc.wantUnconfigd {
				t.Errorf("device-unconfigured warning present = %v, want %v; warnings:\n%s",
					strings.Contains(got, unconfigured), tc.wantUnconfigd, got)
			}
		})
	}
	// Call-site guard: the pure helper is only meaningful if serve.go still
	// logs what it returns.
	body, err := os.ReadFile("serve.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "gitlabIdentityWarnings(*gitlabBaseURL, *gitlabDeviceClientID, *gitlabToken)") {
		t.Error("serve.go no longer calls gitlabIdentityWarnings with the three config values; the warnings would stop firing")
	}
}

// TestRegisteredCIRequirementReader pins the three-way resolution the GitLab
// dispatcher's RequiredChecksSnapshot capture depends on (E45.55 / #3490):
// an unregistered id and a registered forge that lacks the read capability
// both yield nil (greenness unknown — the run is still minted with a nil
// snapshot), while the real GitLab adapter resolves as the reader. It mutates
// the process-wide registry, so each id is unique to this test except
// "gitlab", which TestResolveGitLabForge registers the same adapter under.
func TestRegisteredCIRequirementReader(t *testing.T) {
	if r := registeredCIRequirementReader("cireq-unregistered"); r != nil {
		t.Errorf("unregistered id resolved %T, want nil", r)
	}
	forge.Register(&fetchlessForge{name: "cireq-readerless"})
	if r := registeredCIRequirementReader("cireq-readerless"); r != nil {
		t.Errorf("forge without ReadCIRequirement resolved %T, want nil", r)
	}
	glForge := resolveGitLabForge("https://gitlab.com", "glpat-tok")
	if glForge == nil {
		t.Fatal("resolveGitLabForge = nil with both base URL and token set")
	}
	forge.Register(glForge)
	r := registeredCIRequirementReader("gitlab")
	if r == nil {
		t.Fatal("registered gitlab adapter did not resolve as a forge.CIRequirementReader")
	}
	if _, ok := r.(forge.Forge); !ok || r.(forge.Forge).Name() != "gitlab" {
		t.Errorf("resolved reader is %T, want the registered gitlab adapter", r)
	}
}

// TestWebhookDispatcher_WiresGitLabFileFetcher pins the GitLab run-creation
// wiring (E45.22 / #2043). The dispatcher literal lives inside serve's
// several-hundred-line config assembly, which no unit test can construct, so
// the pin is a body-grep on the source — the same technique the repo uses for
// other un-constructible wiring sites.
//
// It is load-bearing rather than cosmetic. BOTH pinned lines fail silently
// when dropped, in opposite directions, and neither shows up in any
// backend/internal/webhook unit test:
//
//   - GitLabFiles nil leaves an admitted GitLab trigger logging and skipping
//     (see TestHandle_GitLabTrigger_NoFileReader_SkipsWithoutCreating).
//   - GitLabProjects nil FAILS CLOSED (concerns cbe8d579 / 435fad9b): every
//     GitLab delivery — creation and CI retry alike — refuses with
//     gitlab_project_registry_unwired. Safe, but it turns GitLab go-live off
//     entirely while the whole unit suite stays green, because those tests
//     supply their own authorizer.
//   - GitLabCIRequirements nil (E45.55 / #3490) mints every GitLab run with a
//     NIL RequiredChecksSnapshot and a WARN, so every GitLab deploy gate
//     parks at snapshot_absent — safe, but ci_green never becomes a real
//     signal, and the webhook unit tests supply their own reader.
func TestWebhookDispatcher_WiresGitLabFileFetcher(t *testing.T) {
	src, err := os.ReadFile("serve.go")
	if err != nil {
		t.Fatalf("read serve.go: %v", err)
	}
	body := string(src)
	i := strings.Index(body, "cfg.WebhookDispatcher = &webhook.Dispatcher{")
	if i < 0 {
		t.Fatal("webhook.Dispatcher literal not found in serve.go; update this pin")
	}
	end := strings.Index(body[i:], "\n\t\t}\n")
	if end < 0 {
		t.Fatal("could not bound the webhook.Dispatcher literal; update this pin")
	}
	literal := body[i : i+end]
	for _, want := range []struct{ line, consequence string }{
		{`GitLabFiles: registeredFileFetcher("gitlab")`,
			"GitLab run creation would be a silent no-op"},
		{`GitLabProjects: gitlabProjects`,
			"every GitLab delivery would fail closed as gitlab_project_registry_unwired"},
		{`GitLabCIRequirements: registeredCIRequirementReader("gitlab")`,
			"every GitLab run would carry a nil RequiredChecksSnapshot and its deploy gate would park at snapshot_absent"},
	} {
		if !strings.Contains(literal, want.line) {
			t.Errorf("webhook.Dispatcher literal is missing %s; %s. Literal:\n%s",
				want.line, want.consequence, literal)
		}
	}
}

// fakeGitLabRegistryQueries is a gitLabProjectRegistryQueries that serves a
// programmed installation + account, or a programmed error, and records the
// lookup key — so the registry's binding can be exercised without a database.
type fakeGitLabRegistryQueries struct {
	inst    accountdb.Installation
	instErr error
	acct    accountdb.Account
	acctErr error

	gotProvider string
	gotRef      string
}

func (f *fakeGitLabRegistryQueries) GetInstallationByRef(_ context.Context, arg accountdb.GetInstallationByRefParams) (accountdb.Installation, error) {
	f.gotProvider = arg.Provider
	f.gotRef = arg.InstallationRef
	return f.inst, f.instErr
}

func (f *fakeGitLabRegistryQueries) GetAccount(_ context.Context, _ uuid.UUID) (accountdb.Account, error) {
	return f.acct, f.acctErr
}

// TestGitLabProjectRegistry_AuthorizedGitLabProject pins the production
// authorization binding the webhook dispatcher fails closed on (E45.22 /
// #2043, tightened by E45.26 / #2877): a GitLab payload's project is authorized
// only when its credential ref resolves to a REGISTERED gitlab installation
// AND the project path equals that installation's recorded project_path
// EXACTLY, with the path still living in the owning account's namespace.
//
// The registered cells are the paired control — without them, "refuses" could
// be satisfied by a function that returns false unconditionally.
//
// COUNTERFACTUAL ATTAINABILITY. The two retained comparisons are pinned by
// cases that ISOLATE them, so deleting either lands the RED on that comparison
// and not on a downstream guard:
//
//   - registered_ref_sibling_project_refuses shares the namespace with the
//     account key and differs ONLY in the project segment. The namespace check
//     admits it; only the exact-path compare refuses.
//   - registered_ref_foreign_namespace_refuses records the SAME path the
//     payload sends ("other/widgets" both sides) under an account keyed
//     "acme". The exact-path compare ADMITS it — recorded == payload — so only
//     the namespace check refuses. A fixture keeping the recorded path at
//     "acme/widgets" while sending "other/widgets" would be refused by the
//     exact compare on its own and would prove nothing about the namespace
//     invariant.
//
// That second fixture is reachable in production: the write path now validates
// namespace consistency, but a row written by the hand-rolled SQL
// docs/deploy/gitlab.md used to prescribe, or one whose account was re-keyed
// after registration, can carry a path outside its account's namespace.
func TestGitLabProjectRegistry_AuthorizedGitLabProject(t *testing.T) {
	acctID := uuid.New()
	acmeAccount := accountdb.Account{ID: acctID, Provider: "gitlab", AccountKey: "acme"}
	// boundTo builds a registered installation whose recorded project_path is
	// path. Cases seed the row BY CONSTRUCTION rather than through
	// account.RegisterInstallation, which now refuses to create an unbound or
	// namespace-inconsistent row — so a RED lands on the behavioral assertion,
	// never on fixture setup.
	boundTo := func(path string) accountdb.Installation {
		p := path
		return accountdb.Installation{
			AccountID: acctID, Provider: "gitlab", InstallationRef: "gitlab:4242",
			ProjectPath: &p,
		}
	}
	// unbound is the shape EVERY installations row registered before migration
	// 0078 has: registered, but recording no project path.
	unbound := accountdb.Installation{AccountID: acctID, Provider: "gitlab", InstallationRef: "gitlab:4242"}
	registered := boundTo("acme/widgets")

	cases := []struct {
		name string
		q    gitLabProjectRegistryQueries
		ref  string
		path string
		want bool
		// wantErr means ANY error; wantUnbound additionally requires it to be
		// the ErrGitLabProjectPathUnbound sentinel, which is what makes the
		// dispatcher able to name the refusal instead of auditing a generic
		// lookup failure.
		wantErr     bool
		wantUnbound bool
	}{
		{
			name: "registered_ref_in_account_namespace_authorizes",
			q:    &fakeGitLabRegistryQueries{inst: registered, acct: acmeAccount},
			ref:  "gitlab:4242", path: "acme/widgets", want: true,
		},
		{
			// A nested group binds on its WHOLE path, and its namespace still
			// resolves on the first segment — matching account.Resolver's
			// owner-segment convention. Binding condition 4: nested groups
			// must stay registerable and admittable.
			name: "registered_ref_nested_group_authorizes",
			q:    &fakeGitLabRegistryQueries{inst: boundTo("acme/platform/widgets"), acct: acmeAccount},
			ref:  "gitlab:4242", path: "acme/platform/widgets", want: true,
		},
		{
			// THE EXACT-PATH ISOLATION CASE. The registered id paired with a
			// SIBLING project in the SAME namespace — the namespace check
			// admits it, so only the exact-path compare can refuse. This is the
			// admit the pre-#2877 namespace-only binding allowed.
			name: "registered_ref_sibling_project_refuses",
			q:    &fakeGitLabRegistryQueries{inst: registered, acct: acmeAccount},
			ref:  "gitlab:4242", path: "acme/other-project", want: false,
		},
		{
			// THE NAMESPACE ISOLATION CASE (binding condition 1). Recorded and
			// payload paths are IDENTICAL, so the exact compare ADMITS; the
			// account is keyed "acme" while the path lives under "other", so
			// only the retained tenancy check refuses. Deleting that check
			// flips this case alone from refuse to admit.
			name: "registered_ref_foreign_namespace_refuses",
			q:    &fakeGitLabRegistryQueries{inst: boundTo("other/widgets"), acct: acmeAccount},
			ref:  "gitlab:4242", path: "other/widgets", want: false,
		},
		{
			// A nested-group path under a FOREIGN namespace, recorded exactly
			// as sent: the same isolation, one segment deeper, so the tenancy
			// check cannot be satisfied by a two-segment special case.
			name: "registered_ref_foreign_nested_namespace_refuses",
			q:    &fakeGitLabRegistryQueries{inst: boundTo("other/platform/widgets"), acct: acmeAccount},
			ref:  "gitlab:4242", path: "other/platform/widgets", want: false,
		},
		{
			// Comparison is case-SENSITIVE. GitLab canonicalises project path
			// case, so a case difference means the payload does not name the
			// recorded project. Documented in docs/deploy/gitlab.md rather
			// than left to be inferred from the code.
			name: "registered_ref_case_difference_refuses",
			q:    &fakeGitLabRegistryQueries{inst: boundTo("acme/Widgets"), acct: acmeAccount},
			ref:  "gitlab:4242", path: "acme/widgets", want: false,
		},
		{
			// NULL project_path — the pre-0078 row shape. Fails closed with
			// the NAMED sentinel rather than degrading to the old
			// namespace-only admit, which for this exact payload would have
			// been an ADMIT.
			name: "unbound_null_project_path_refuses_with_sentinel",
			q:    &fakeGitLabRegistryQueries{inst: unbound, acct: acmeAccount},
			ref:  "gitlab:4242", path: "acme/widgets", want: false,
			wantErr: true, wantUnbound: true,
		},
		{
			// A *string has THREE states and two of them are unbound: an
			// empty recorded path must not compare equal to an empty payload
			// path, nor admit anything else.
			name: "unbound_empty_project_path_refuses_with_sentinel",
			q:    &fakeGitLabRegistryQueries{inst: boundTo(""), acct: acmeAccount},
			ref:  "gitlab:4242", path: "acme/widgets", want: false,
			wantErr: true, wantUnbound: true,
		},
		{
			name: "unbound_whitespace_project_path_refuses_with_sentinel",
			q:    &fakeGitLabRegistryQueries{inst: boundTo("   "), acct: acmeAccount},
			ref:  "gitlab:4242", path: "acme/widgets", want: false,
			wantErr: true, wantUnbound: true,
		},
		{
			name: "unregistered_ref_refuses",
			q:    &fakeGitLabRegistryQueries{instErr: pgx.ErrNoRows},
			ref:  "gitlab:9999", path: "acme/widgets", want: false,
		},
		{
			name: "installation_without_account_refuses",
			q:    &fakeGitLabRegistryQueries{inst: registered, acctErr: pgx.ErrNoRows},
			ref:  "gitlab:4242", path: "acme/widgets", want: false,
		},
		{
			name: "installation_query_fault_errors",
			q:    &fakeGitLabRegistryQueries{instErr: errors.New("connection reset")},
			ref:  "gitlab:4242", path: "acme/widgets", want: false, wantErr: true,
		},
		{
			name: "account_query_fault_errors",
			q:    &fakeGitLabRegistryQueries{inst: registered, acctErr: errors.New("connection reset")},
			ref:  "gitlab:4242", path: "acme/widgets", want: false, wantErr: true,
		},
		{
			name: "namespaceless_path_refuses_without_a_query",
			q:    &fakeGitLabRegistryQueries{inst: registered, acct: acmeAccount},
			ref:  "gitlab:4242", path: "widgets", want: false,
		},
		{
			name: "empty_ref_refuses",
			q:    &fakeGitLabRegistryQueries{inst: registered, acct: acmeAccount},
			ref:  "", path: "acme/widgets", want: false,
		},
		{
			name: "nil_queries_refuses",
			q:    nil,
			ref:  "gitlab:4242", path: "acme/widgets", want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := gitLabProjectRegistry{q: tc.q}
			got, err := r.AuthorizedGitLabProject(context.Background(), tc.ref, tc.path)
			if tc.wantErr && err == nil {
				t.Fatal("err = nil, want the fault/refusal surfaced (the dispatcher fails closed on it)")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			// Error IDENTITY, not merely presence: the dispatcher classifies
			// the unbound refusal by errors.Is, so an unbound row returning a
			// generic error would audit as a lookup failure and lose the
			// operator-actionable reason.
			if tc.wantUnbound && !errors.Is(err, webhook.ErrGitLabProjectPathUnbound) {
				t.Errorf("err = %v, want webhook.ErrGitLabProjectPathUnbound", err)
			}
			if !tc.wantUnbound && errors.Is(err, webhook.ErrGitLabProjectPathUnbound) {
				t.Errorf("err = %v, want NOT the unbound sentinel (only an unbound row may carry it)", err)
			}
			if got != tc.want {
				t.Errorf("authorized = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestGitLabProjectRegistry_LooksUpTheGitLabProvider pins the discriminator the
// lookup is keyed by: an installations row is per (provider, ref), and querying
// the wrong provider would authorize a GitHub installation whose ref happened
// to collide with a GitLab project ref.
func TestGitLabProjectRegistry_LooksUpTheGitLabProvider(t *testing.T) {
	q := &fakeGitLabRegistryQueries{instErr: pgx.ErrNoRows}
	if _, err := (gitLabProjectRegistry{q: q}).AuthorizedGitLabProject(
		context.Background(), "gitlab:4242", "acme/widgets"); err != nil {
		t.Fatalf("AuthorizedGitLabProject: %v", err)
	}
	if q.gotProvider != "gitlab" {
		t.Errorf("provider = %q, want gitlab", q.gotProvider)
	}
	if q.gotRef != "gitlab:4242" {
		t.Errorf("installation_ref = %q, want gitlab:4242", q.gotRef)
	}
}

// --- Dev-fixtures wiring (E72.2 / #3326) ---------------------------------

// TestResolveDevTraceStore tables the pure in-memory trace-store default:
// the store is selected iff the dev flag is on, no bucket is configured
// and nothing else wired one. This is the done-means test for the
// wiring — a no-op touch of serve.go that drops the helper fails it.
//
// `selected` must be true EXACTLY on the mem row: serve.go gates the
// "trace store: in-memory (dev fixtures)" boot line on it, so a true on a
// passthrough row (an already-wired store handed back unchanged) would
// make the log announce a dev store that was never minted (#3326 fix-up,
// concern f37940f4). COUNTERFACTUAL: make the helper return `current, true`
// on its passthrough arm → the four non-mem rows go RED (observed).
//
// Since E45.76 / #3601 the helper also answers WHICH knob selected the
// store, so the boot line can name it: --dev-fixtures wins when both are
// set (that daemon is in dev mode either way), --dev-trace-store otherwise,
// and the passthrough arm reports no source at all.
func TestResolveDevTraceStore(t *testing.T) {
	s3 := tracestore.NewS3Storage(nil, "bucket")
	for _, tc := range []struct {
		name          string
		devFixtures   bool
		devTraceStore bool
		bucket        string
		current       tracestore.Storage
		wantMem       bool
		wantCurrent   bool
		wantSource    string
	}{
		{name: "both off/no-bucket → nil"},
		{name: "fixtures/no-bucket → mem", devFixtures: true, wantMem: true, wantSource: "dev fixtures"},
		{name: "trace-store knob/no-bucket → mem", devTraceStore: true, wantMem: true, wantSource: "dev trace store"},
		{name: "both knobs → mem sourced to dev fixtures", devFixtures: true, devTraceStore: true, wantMem: true, wantSource: "dev fixtures"},
		{name: "fixtures/bucket → current unchanged", devFixtures: true, bucket: "b", current: s3, wantCurrent: true},
		{name: "trace-store knob/bucket → current unchanged", devTraceStore: true, bucket: "b", current: s3, wantCurrent: true},
		{name: "off/bucket → current", bucket: "b", current: s3, wantCurrent: true},
		{name: "fixtures/no-bucket but already wired → current", devFixtures: true, current: s3, wantCurrent: true},
		{name: "trace-store knob/no-bucket but already wired → current", devTraceStore: true, current: s3, wantCurrent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, source, selected := resolveDevTraceStore(tc.devFixtures, tc.devTraceStore, tc.bucket, tc.current)
			if selected != tc.wantMem {
				t.Fatalf("selected = %v, want %v (true only when the helper minted the mem store)", selected, tc.wantMem)
			}
			if source != tc.wantSource {
				t.Fatalf("source = %q, want %q (the boot line names the knob that selected the store)", source, tc.wantSource)
			}
			_, isMem := got.(*tracestore.MemStorage)
			switch {
			case tc.wantMem && !isMem:
				t.Fatalf("got %T, want *tracestore.MemStorage", got)
			case tc.wantCurrent && got != tc.current:
				t.Fatalf("got %T, want the current store unchanged", got)
			case !tc.wantMem && !tc.wantCurrent && got != nil:
				t.Fatalf("got %T, want nil", got)
			}
		})
	}
}

// TestDevModeBootWarning tables the dev-mode consequence WARN (E45.76 /
// #3601) across all four mounted-surface combinations. The neither row is
// load-bearing in the opposite direction from the other three: a production
// daemon must log NOTHING new, so warn=false with an empty message is the
// assertion that this change leaves a production boot byte-identical.
//
// Each warning row asserts the message names its own mounted surface(s) AND
// every dev-mode consequence, because the whole point of the line is that an
// operator today learns the forge-write denial only by reading
// runner/cmd/fishhawk-runner/forgewrites.go.
func TestDevModeBootWarning(t *testing.T) {
	for _, tc := range []struct {
		name          string
		fixtures      bool
		stubForge     bool
		wantWarn      bool
		wantSurfaces  []string
		wantNoSurface []string
	}{
		{name: "neither → silent", wantWarn: false},
		{name: "fixtures only", fixtures: true, wantWarn: true,
			wantSurfaces: []string{"dev_fixtures"}, wantNoSurface: []string{"dev_stub_forge"}},
		{name: "stub forge only", stubForge: true, wantWarn: true,
			wantSurfaces: []string{"dev_stub_forge"}, wantNoSurface: []string{"dev_fixtures"}},
		{name: "both", fixtures: true, stubForge: true, wantWarn: true,
			wantSurfaces: []string{"dev_fixtures", "dev_stub_forge"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg, warn := devModeBootWarning(tc.fixtures, tc.stubForge)
			if warn != tc.wantWarn {
				t.Fatalf("warn = %v, want %v", warn, tc.wantWarn)
			}
			if !tc.wantWarn {
				if msg != "" {
					t.Fatalf("msg = %q with no dev surface mounted, want empty (a production boot logs nothing new)", msg)
				}
				return
			}
			for _, s := range tc.wantSurfaces {
				if !strings.Contains(msg, s) {
					t.Errorf("msg does not name the mounted surface %q: %s", s, msg)
				}
			}
			for _, s := range tc.wantNoSurface {
				if strings.Contains(msg, s) {
					t.Errorf("msg names %q, which is NOT mounted: %s", s, msg)
				}
			}
			// Every dev-mode consequence, in one line.
			for _, want := range []string{
				"forge writes are DENIED",
				"no branch push",
				"host_dispatch_refused_dev_mode",
				"dev_mode: true",
				"FISHHAWKD_S3_BUCKET",
				"--dev-trace-store",
			} {
				if !strings.Contains(msg, want) {
					t.Errorf("msg does not carry %q: %s", want, msg)
				}
			}
		})
	}
}

// TestResolveDevStubForge tables the dev stub forge posture (E72.3 / #3327):
// disabled is the zero value, enabled defaults BOTH receiver secrets to the
// stub constants, an operator-supplied secret wins per family, and a
// configured GitHub App id OR GitLab token is refused — each coexistence
// refusal is its own row so deleting either half of the guard reddens a
// named case.
func TestResolveDevStubForge(t *testing.T) {
	for _, tc := range []struct {
		name         string
		enabled      bool
		githubAppID  string
		gitlabToken  string
		githubSecret string
		gitlabSecret string
		want         devStubForgeWiring
		wantErr      bool
	}{
		{name: "disabled → zero value even with credentials", enabled: false, githubAppID: "12", gitlabToken: "glpat", githubSecret: "s"},
		{name: "enabled defaults both secrets", enabled: true, want: devStubForgeWiring{
			Enabled:                      true,
			GitHubWebhookSecret:          stub.GitHubWebhookSecret,
			GitHubWebhookSecretDefaulted: true,
			GitLabWebhookSecret:          stub.GitLabWebhookToken,
			GitLabWebhookSecretDefaulted: true,
		}},
		{name: "operator github secret wins, gitlab defaulted", enabled: true, githubSecret: "op-gh", want: devStubForgeWiring{
			Enabled:                      true,
			GitHubWebhookSecret:          "op-gh",
			GitLabWebhookSecret:          stub.GitLabWebhookToken,
			GitLabWebhookSecretDefaulted: true,
		}},
		{name: "operator gitlab secret wins, github defaulted", enabled: true, gitlabSecret: "op-gl", want: devStubForgeWiring{
			Enabled:                      true,
			GitHubWebhookSecret:          stub.GitHubWebhookSecret,
			GitHubWebhookSecretDefaulted: true,
			GitLabWebhookSecret:          "op-gl",
		}},
		{name: "github_app_configured", enabled: true, githubAppID: "12", wantErr: true},
		{name: "gitlab_token_configured", enabled: true, gitlabToken: "glpat-x", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveDevStubForge(tc.enabled, tc.githubAppID, tc.gitlabToken, tc.githubSecret, tc.gitlabSecret)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected a coexistence refusal, got nil error and %+v", got)
				}
				if !strings.Contains(err.Error(), "--dev-stub-forge cannot coexist") {
					t.Errorf("error = %q, want it to name --dev-stub-forge and the coexistence rule", err)
				}
				if got != (devStubForgeWiring{}) {
					t.Errorf("refusal must return the zero wiring, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("wiring = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestServe_DevStubForgeFlagWiresStubAndReceivers: a boot with
// -dev-stub-forge (no DB, no App, no GitLab token) reaches server.New with
// the stub mounted: DevStubForge non-nil, cfg.GitHub pointed at the stub's
// base URL over its transport, a static token provider, BOTH receiver
// secrets defaulted to the stub constants, the delivery store wired (so
// both receivers accept), the gate merger bound, the gitlab forge
// registered in the process registry, and the never-in-production WARN in
// the log. Counterfactual: delete the `else if stubForgeWiring.Enabled`
// arm → RED on the DevStubForge assertion.
func TestServe_DevStubForgeFlagWiresStubAndReceivers(t *testing.T) {
	captured := captureServerConfig(t)
	code, log := serveWithProfile(t, "-dev-stub-forge", "-s3-bucket=", bootstrapAbortFlag)
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d (aborts at the invalid review-resolution, AFTER newServer); log:\n%s", code, exitFailure, log)
	}
	if captured.DevStubForge == nil {
		t.Fatalf("captured server.Config.DevStubForge is nil — the -dev-stub-forge flag did not mount the stub; log:\n%s", log)
	}
	if captured.GitHub == nil || captured.GitHub.BaseURL != stub.GitHubBaseURL {
		t.Fatalf("captured cfg.GitHub = %+v, want a client at %s", captured.GitHub, stub.GitHubBaseURL)
	}
	if _, ok := captured.GitHubTokens.(stub.StaticTokens); !ok {
		t.Errorf("captured cfg.GitHubTokens = %T, want stub.StaticTokens", captured.GitHubTokens)
	}
	if string(captured.GitHubWebhookSecret) != stub.GitHubWebhookSecret {
		t.Errorf("GitHubWebhookSecret = %q, want the stub default", captured.GitHubWebhookSecret)
	}
	if string(captured.GitLabWebhookSecret) != stub.GitLabWebhookToken {
		t.Errorf("GitLabWebhookSecret = %q, want the stub default", captured.GitLabWebhookSecret)
	}
	if captured.WebhookDeliveries == nil {
		t.Error("WebhookDeliveries is nil — the delivery store must come up on the defaulted secrets")
	}
	if captured.GateMerger == nil {
		t.Error("GateMerger is nil — the stub path must bind it as the App block does")
	}
	if _, err := forge.Get("gitlab"); err != nil {
		t.Errorf("gitlab forge not registered on the stub path: %v", err)
	}
	if !strings.Contains(log, "DEV STUB FORGE ENABLED") {
		t.Errorf("log does not carry the never-in-production WARN:\n%s", log)
	}
	// The stub is REACHABLE through the captured client: the wired transport
	// serves a seeded issue with no socket.
	if _, err := captured.DevStubForge.SeedIssue(stub.Issue{Forge: "github", Repo: "o/r", Number: 1}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	resp, err := captured.GitHub.HTTP.Get(stub.GitHubBaseURL + "/repos/o/r/issues/1")
	if err != nil {
		t.Fatalf("GET through the wired client: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /repos/o/r/issues/1 through the stub transport = %d, want 200", resp.StatusCode)
	}
}

// TestServe_DevStubForgeOperatorSecretWins: an operator-supplied receiver
// secret is kept verbatim beside the stub; only the absent one defaults.
func TestServe_DevStubForgeOperatorSecretWins(t *testing.T) {
	captured := captureServerConfig(t)
	code, log := serveWithProfile(t, "-dev-stub-forge", "-github-webhook-secret=op-gh", "-s3-bucket=", bootstrapAbortFlag)
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
	}
	if string(captured.GitHubWebhookSecret) != "op-gh" {
		t.Errorf("GitHubWebhookSecret = %q, want the operator's op-gh", captured.GitHubWebhookSecret)
	}
	if string(captured.GitLabWebhookSecret) != stub.GitLabWebhookToken {
		t.Errorf("GitLabWebhookSecret = %q, want the stub default", captured.GitLabWebhookSecret)
	}
}

// TestServe_DevStubForgeRefusesCoexistence: -dev-stub-forge beside a
// configured GitLab token (one representative of the two refusals the pure
// helper tables) fails boot BEFORE newServer with the named reason.
func TestServe_DevStubForgeRefusesCoexistence(t *testing.T) {
	captured := captureServerConfig(t)
	code, log := serveWithProfile(t, "-dev-stub-forge", "-gitlab-token=glpat-x", "-s3-bucket=", bootstrapAbortFlag)
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
	}
	if !strings.Contains(log, "dev stub forge misconfigured") || !strings.Contains(log, "cannot coexist") {
		t.Errorf("log does not carry the coexistence refusal:\n%s", log)
	}
	if captured.DevStubForge != nil {
		t.Errorf("newServer must not be reached after the refusal; captured DevStubForge = %v", captured.DevStubForge)
	}
}

// TestServe_DevStubForgeOff_LeavesConfigNil: the default (flag off) leaves
// DevStubForge nil and cfg.GitHub unset, and never mentions the stub.
func TestServe_DevStubForgeOff_LeavesConfigNil(t *testing.T) {
	captured := captureServerConfig(t)
	code, log := serveWithProfile(t, "-s3-bucket=", bootstrapAbortFlag)
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
	}
	if captured.DevStubForge != nil {
		t.Errorf("DevStubForge = %v with the flag off, want nil", captured.DevStubForge)
	}
	if captured.GitHub != nil {
		t.Errorf("cfg.GitHub = %+v with the flag off and no App, want nil", captured.GitHub)
	}
	if strings.Contains(log, "STUB FORGE") {
		t.Errorf("flag-off boot mentions the stub forge:\n%s", log)
	}
}

// captureServerConfig hooks the newServer seam so a test can read the
// FULLY CONSTRUCTED server.Config that runServe hands to server.New —
// reachable because the bootstrapAbortFlag aborts AFTER newServer(cfg).
func captureServerConfig(t *testing.T) *server.Config {
	t.Helper()
	captured := &server.Config{}
	orig := newServer
	newServer = func(cfg server.Config) *server.Server {
		*captured = cfg
		return orig(cfg)
	}
	t.Cleanup(func() { newServer = orig })
	return captured
}

// captureServerConfigAndProbe is captureServerConfig plus a probe hook run
// against the CONSTRUCTED *server.Server, so a test can drive the REAL serve
// wiring's HTTP surface (s.Handler()) instead of only inspecting the Config
// that produced it.
//
// The probe runs INSIDE the newServer seam, while runServe is still on the
// stack: the database pool the server was wired with is closed on runServe's
// unwind, so a request issued after runServe returns draws
// `503 service_unavailable database unavailable` from every DB-backed route.
func captureServerConfigAndProbe(t *testing.T, probe func(*server.Server)) *server.Config {
	t.Helper()
	captured := &server.Config{}
	orig := newServer
	newServer = func(cfg server.Config) *server.Server {
		*captured = cfg
		srv := orig(cfg)
		probe(srv)
		return srv
	}
	t.Cleanup(func() { newServer = orig })
	return captured
}

// TestServe_Readyz_PingsConfiguredDatabase is the cross-boundary test for
// GET /readyz (#5224 G7): the -db flag, serve.go's pool wiring
// (cfg.DBPing = pool.Ping), the router and the handler, against a real
// Postgres. Without the wiring DBPing is nil and /readyz answers 503
// not_configured on a database-backed daemon.
func TestServe_Readyz_PingsConfiguredDatabase(t *testing.T) {
	dbURL := pgtest.NewURL(t)
	var probed bool
	captureServerConfigAndProbe(t, func(srv *server.Server) {
		probed = true
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if rec.Code != http.StatusOK {
			t.Errorf("/readyz status = %d, want 200 against a reachable database:\n%s", rec.Code, rec.Body.String())
			return
		}
		var body struct {
			Status string `json:"status"`
			Checks struct {
				Database string `json:"database"`
			} `json:"checks"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Errorf("decode /readyz: %v\n%s", err, rec.Body.String())
			return
		}
		if body.Status != "ok" || body.Checks.Database != "ok" {
			t.Errorf("/readyz body = {status:%q database:%q}, want {ok ok}", body.Status, body.Checks.Database)
		}
	})
	code, log := serveWithProfile(t, "-db", dbURL, "-s3-bucket=", bootstrapAbortFlag)
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d (aborts AFTER newServer); log:\n%s", code, exitFailure, log)
	}
	if !probed {
		t.Fatalf("newServer was never reached, so /readyz was not probed; log:\n%s", log)
	}
}

// TestServe_DevTraceStoreFlag_WiresMemStoreWithoutDevMode is the done-means
// test for --dev-trace-store (E45.76 / #3601), and it asserts BOTH halves of
// the claim TOGETHER at the PROCESS BOUNDARY, on the real serve wiring:
//
//   - /healthz OMITS dev_mode — no dev surface was mounted, so
//     server.devModeActive() is false and forge writes stay LIVE. This is the
//     half that distinguishes the new knob from --dev-fixtures; asserting the
//     store alone would be half the claim.
//   - GET /v0/onboarding/readiness reports trace_store {configured: true,
//     kind: "memory"} — the store an operator actually asked for.
//
// A mis-wiring of the knob into cfg.DevFixtures (which would silently
// re-couple the forge-write denial to it) fails the first half; dropping the
// resolver's new input fails the second.
func TestServe_DevTraceStoreFlag_WiresMemStoreWithoutDevMode(t *testing.T) {
	dbURL := pgtest.NewURL(t)
	bearer := issueOperatorToken(t, dbURL)
	var probed bool
	captured := captureServerConfigAndProbe(t, func(srv *server.Server) {
		probed = true

		// Boundary half 1: /healthz OMITS dev_mode. Decoded into a map, not
		// a struct: the claim is about the FIELD's absence on the wire,
		// which a bool field would silently render as false either way.
		healthRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if healthRec.Code != http.StatusOK {
			t.Errorf("/healthz status = %d, want 200:\n%s", healthRec.Code, healthRec.Body.String())
			return
		}
		var health map[string]any
		if err := json.Unmarshal(healthRec.Body.Bytes(), &health); err != nil {
			t.Errorf("decode /healthz: %v\n%s", err, healthRec.Body.String())
			return
		}
		if v, present := health["dev_mode"]; present {
			t.Errorf("/healthz carries dev_mode = %v under --dev-trace-store; it must be OMITTED (no dev surface mounted)", v)
		}

		// Boundary half 2: the readiness report's trace_store rung.
		readyReq := httptest.NewRequest(http.MethodGet,
			"/v0/onboarding/readiness?forge=github&repo=acme%2Fwidgets", nil)
		readyReq.Header.Set("Authorization", "Bearer "+bearer)
		readyRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(readyRec, readyReq)
		if readyRec.Code != http.StatusOK {
			t.Errorf("/v0/onboarding/readiness status = %d, want 200:\n%s", readyRec.Code, readyRec.Body.String())
			return
		}
		var ready struct {
			TraceStore *struct {
				Configured bool   `json:"configured"`
				Kind       string `json:"kind"`
				Note       string `json:"note"`
			} `json:"trace_store"`
		}
		if err := json.Unmarshal(readyRec.Body.Bytes(), &ready); err != nil {
			t.Errorf("decode readiness: %v\n%s", err, readyRec.Body.String())
			return
		}
		if ready.TraceStore == nil {
			t.Errorf("readiness carries no trace_store rung:\n%s", readyRec.Body.String())
			return
		}
		if !ready.TraceStore.Configured || ready.TraceStore.Kind != "memory" {
			t.Errorf("readiness trace_store = {configured:%v kind:%q}, want {true memory}",
				ready.TraceStore.Configured, ready.TraceStore.Kind)
		}
		if !strings.Contains(ready.TraceStore.Note, "EPHEMERAL") {
			t.Errorf("readiness trace_store note does not carry the ephemerality warning: %q", ready.TraceStore.Note)
		}
	})
	code, log := serveWithProfile(t, "-db", dbURL, "-dev-trace-store", "-s3-bucket=", bootstrapAbortFlag)
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d (aborts at the invalid review-resolution, AFTER newServer); log:\n%s", code, exitFailure, log)
	}
	if !probed {
		t.Fatalf("newServer was never reached, so neither boundary half was asserted; log:\n%s", log)
	}
	// Config-level: the store is wired and NEITHER dev surface is.
	if _, ok := captured.TraceStore.(*tracestore.MemStorage); !ok {
		t.Fatalf("captured server.Config.TraceStore = %T, want *tracestore.MemStorage; log:\n%s", captured.TraceStore, log)
	}
	if captured.DevFixtures != nil || captured.DevStubForge != nil {
		t.Fatalf("--dev-trace-store mounted a dev surface (DevFixtures=%T DevStubForge=%T); it must not — forge writes stay live",
			captured.DevFixtures, captured.DevStubForge)
	}

	// The boot log names the knob AND the ephemerality, and does NOT claim
	// dev mode.
	if !strings.Contains(log, "trace store: in-memory (dev trace store)") {
		t.Errorf("log does not name --dev-trace-store as the knob that selected the store:\n%s", log)
	}
	if !strings.Contains(log, "trace store is EPHEMERAL") {
		t.Errorf("log does not announce the store's ephemerality:\n%s", log)
	}
	if strings.Contains(log, "DEV MODE ACTIVE") {
		t.Errorf("--dev-trace-store boot claims dev mode; it mounts no dev surface:\n%s", log)
	}
	if strings.Contains(log, "/v0/runs/{id}/trace will respond 503") {
		t.Errorf("log still warns the trace route will 503 although the store was selected:\n%s", log)
	}
}

// issueOperatorToken mints a real bearer token in the target database so a
// test can drive an authenticated route through the booted server's Handler.
func issueOperatorToken(t *testing.T, dbURL string) string {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), dbURL)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	tok, err := apitoken.NewPostgresRepository(pool).Issue(context.Background(),
		"operator-agent/v1:serve-test", operatorDefaultScopes)
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}
	return tok.PlainText
}

// TestServeRegistersDevFlagForgeWriteConsequence pins the operator-facing
// FLAG HELP (E45.76 / #3601): the coupling between a dev surface and the
// forge-write denial must be discoverable where an operator reads about the
// flag, not only in runner/cmd/fishhawk-runner/forgewrites.go.
//
// Same shape as TestServeRegistersRepoACLTTLFlag: -h makes the REAL flag set
// print its usage before any listener binds, and the block is sliced to each
// flag's own entry so the assertion cannot be satisfied by text belonging to
// a different flag.
//
// COUNTERFACTUAL: delete the forge-write clause from the --dev-fixtures usage
// string in serve.go → the --dev-fixtures subtest goes RED (observed).
func TestServeRegistersDevFlagForgeWriteConsequence(t *testing.T) {
	var logSink bytes.Buffer
	if code := runServe([]string{"-h"}, &logSink); code != exitFailure {
		t.Fatalf("runServe(-h) = %d, want %d (parse aborts before serving)", code, exitFailure)
	}
	usage := logSink.String()
	entry := func(t *testing.T, header string) string {
		t.Helper()
		i := strings.Index(usage, header)
		if i < 0 {
			t.Fatalf("runServe usage does not register %q; got:\n%s", strings.TrimSpace(header), usage)
		}
		e := usage[i+len(header):]
		if j := strings.Index(e, "\n  -"); j >= 0 {
			e = e[:j]
		}
		return e
	}
	for _, tc := range []struct {
		name   string
		header string
	}{
		{"dev-fixtures", "  -dev-fixtures\n"},
		{"dev-stub-forge", "  -dev-stub-forge\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := entry(t, tc.header)
			for _, want := range []string{"DEV MODE", "DENIES every forge write", "host-dispatch"} {
				if !strings.Contains(e, want) {
					t.Errorf("--%s usage does not name %q; got %q", tc.name, want, e)
				}
			}
		})
	}
	t.Run("dev-trace-store", func(t *testing.T) {
		e := entry(t, "  -dev-trace-store\n")
		// It must say the OPPOSITE: no dev mode, forge writes stay live.
		for _, want := range []string{"does NOT put the daemon in dev mode", "forge writes stay live", "EPHEMERAL", "FISHHAWKD_S3_BUCKET"} {
			if !strings.Contains(e, want) {
				t.Errorf("--dev-trace-store usage does not name %q; got %q", want, e)
			}
		}
	})
}

// TestServe_DevFixturesFlagWiresApplierAndMemTraceStore: a DB-backed boot
// with -dev-fixtures reaches server.New with a non-nil DevFixtures applier
// AND a *tracestore.MemStorage trace store (no -s3-bucket). Counterfactual:
// delete the pool-block `if *devFixtures { cfg.DevFixtures = ... }` → RED
// on the applier assertion.
func TestServe_DevFixturesFlagWiresApplierAndMemTraceStore(t *testing.T) {
	captured := captureServerConfig(t)
	code, log := serveWithProfile(t, "-db", pgtest.NewURL(t), "-dev-fixtures", "-s3-bucket=", bootstrapAbortFlag)
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d (aborts at the invalid review-resolution, AFTER newServer); log:\n%s", code, exitFailure, log)
	}
	if captured.DevFixtures == nil {
		t.Fatalf("captured server.Config.DevFixtures is nil — the -dev-fixtures flag did not wire the applier; log:\n%s", log)
	}
	if _, ok := captured.TraceStore.(*tracestore.MemStorage); !ok {
		t.Fatalf("captured server.Config.TraceStore = %T, want *tracestore.MemStorage; log:\n%s", captured.TraceStore, log)
	}
	if !strings.Contains(log, "trace store: in-memory (dev fixtures)") {
		t.Errorf("log does not announce the in-memory trace store:\n%s", log)
	}
	if !strings.Contains(log, "dev fixtures surface ENABLED") {
		t.Errorf("log does not carry the dev-only / loopback-only WARN:\n%s", log)
	}
	// E45.76 / #3601: a dev-mode boot must NAME the forge-write denial, not
	// leave an operator to discover it in the runner source. COUNTERFACTUAL:
	// delete the devModeBootWarning emit in serve.go → RED here (observed).
	if !strings.Contains(log, "DEV MODE ACTIVE") || !strings.Contains(log, "forge writes are DENIED") {
		t.Errorf("dev-fixtures boot log does not carry the dev-mode forge-write denial warning:\n%s", log)
	}
	if !strings.Contains(log, "trace store is EPHEMERAL") {
		t.Errorf("log does not name the in-memory store's ephemerality:\n%s", log)
	}
	// The in-memory store CLOSES the 503, so the S3-unset warning that
	// announces it must not fire alongside — a stale claim in the boot log.
	if strings.Contains(log, "/v0/runs/{id}/trace will respond 503") {
		t.Errorf("log still warns the trace route will 503 although the dev store was selected:\n%s", log)
	}
	// The applier is the real one: it lists the catalog.
	if names := captured.DevFixtures.Names(); len(names) == 0 {
		t.Errorf("wired applier lists no scenarios")
	}
}

// TestServe_DevFixturesWithoutDB_StaysOff: the flag without -db leaves the
// applier nil (the routes never register) and logs the reason. The
// in-memory trace store is still selected — it does not need a pool.
func TestServe_DevFixturesWithoutDB_StaysOff(t *testing.T) {
	captured := captureServerConfig(t)
	code, log := serveWithProfile(t, "-dev-fixtures", "-s3-bucket=", bootstrapAbortFlag)
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
	}
	if captured.DevFixtures != nil {
		t.Fatalf("captured server.Config.DevFixtures = %T without a database, want nil", captured.DevFixtures)
	}
	if !strings.Contains(log, "dev fixtures requested but no database configured; surface stays off") {
		t.Errorf("log does not carry the no-database reason:\n%s", log)
	}
	// E45.76 / #3601, the load-bearing case for keying the warning on the
	// MOUNTED surface rather than on the flag: cfg.DevFixtures stays nil here,
	// so server.devModeActive() is false and forge writes are NOT denied. A
	// daemon must never warn about a denial it is not applying.
	if strings.Contains(log, "DEV MODE ACTIVE") {
		t.Errorf("no dev surface was mounted, yet the boot log claims dev mode:\n%s", log)
	}
	// The in-memory trace store is still selected — it does not need a pool.
	if _, ok := captured.TraceStore.(*tracestore.MemStorage); !ok {
		t.Errorf("captured server.Config.TraceStore = %T, want *tracestore.MemStorage; log:\n%s", captured.TraceStore, log)
	}
}

// TestServe_DevFixturesOff_LeavesConfigNil: the default (flag off) wires
// neither the applier nor an in-memory trace store, even with a database.
func TestServe_DevFixturesOff_LeavesConfigNil(t *testing.T) {
	captured := captureServerConfig(t)
	code, log := serveWithProfile(t, "-db", pgtest.NewURL(t), "-s3-bucket=", bootstrapAbortFlag)
	if code != exitFailure {
		t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
	}
	if captured.DevFixtures != nil {
		t.Fatalf("captured server.Config.DevFixtures = %T with the flag off, want nil", captured.DevFixtures)
	}
	if captured.TraceStore != nil {
		t.Fatalf("captured server.Config.TraceStore = %T with the flag off and no bucket, want nil", captured.TraceStore)
	}
	if strings.Contains(log, "dev fixtures") {
		t.Errorf("flag-off boot mentions dev fixtures:\n%s", log)
	}
	if !strings.Contains(log, "/v0/runs/{id}/trace will respond 503") {
		t.Errorf("flag-off, bucket-less boot must keep the S3-unset 503 warning:\n%s", log)
	}
}

// resolvingLookPath is the always-resolves lookPath stub used by the reviewer
// tests that are NOT about the #3583 PATH precondition — the suite must not
// depend on whether the host running it happens to have `claude` or `codex`
// installed.
func resolvingLookPath(name string) (string, error) { return "/stub/bin/" + name, nil }

// TestPlanReviewerSetForRequiresBinaryOnPATH pins the #3583 PATH precondition
// on the two SUBPROCESS reviewer providers: claudecode and codex are spawned BY
// fishhawkd, so a deployment whose image carries no such CLI — the shipped
// runtime image is distroless — must get an honest refusal at reviewer
// resolution instead of a false "available: true".
//
// One subtest per enumerated branch. The two refusal subtests assert error
// IDENTITY, not merely non-nil: a refusal produced by the pre-existing
// enabling-flag check (whose message names FISHHAWKD_ENABLE_*) must NOT green
// them, and the flag-off subtest asserts the inverse so branch ORDER is pinned
// in both directions (binding condition 4).
func TestPlanReviewerSetForRequiresBinaryOnPATH(t *testing.T) {
	// notFound is the bad state, seeded BY CONSTRUCTION: the stub simply returns
	// exec.ErrNotFound, so nothing in any fixture routes through the control
	// under test.
	notFound := func(string) (string, error) { return "", exec.ErrNotFound }

	t.Run("claudecode enabled but CLI absent is refused", func(t *testing.T) {
		set := &planReviewerSet{
			opts:     planReviewerOptions{enableLocalClaudeReviewer: true, localClaudeModel: "claude-sonnet-4-6"},
			lookPath: notFound,
		}
		rv, err := set.For("claudecode", "")
		if err == nil {
			t.Fatalf("For(claudecode) = (%v, nil), want a refusal when `claude` is absent from PATH", rv)
		}
		msg := err.Error()
		for _, want := range []string{"claude", "PATH", "anthropic"} {
			if !strings.Contains(msg, want) {
				t.Errorf("refusal %q does not mention %q", msg, want)
			}
		}
		// Error IDENTITY: the pre-existing flag refusal must not be what greened
		// this subtest.
		if strings.Contains(msg, "FISHHAWKD_ENABLE_LOCAL_CLAUDE_REVIEWER") {
			t.Errorf("refusal %q is the OLD flag-not-set error, not the PATH refusal", msg)
		}
	})

	t.Run("codex enabled but CLI absent is refused", func(t *testing.T) {
		set := &planReviewerSet{
			opts:     planReviewerOptions{enableCodexReviewer: true, codexModel: "gpt-5.5"},
			lookPath: notFound,
		}
		rv, err := set.For("codex", "")
		if err == nil {
			t.Fatalf("For(codex) = (%v, nil), want a refusal when `codex` is absent from PATH", rv)
		}
		msg := err.Error()
		for _, want := range []string{"codex", "PATH", "anthropic"} {
			if !strings.Contains(msg, want) {
				t.Errorf("refusal %q does not mention %q", msg, want)
			}
		}
		if strings.Contains(msg, "FISHHAWKD_ENABLE_CODEX_REVIEWER") {
			t.Errorf("refusal %q is the OLD flag-not-set error, not the PATH refusal", msg)
		}
	})

	t.Run("claudecode resolves when the CLI is on PATH", func(t *testing.T) {
		set := &planReviewerSet{
			opts:     planReviewerOptions{enableLocalClaudeReviewer: true, localClaudeModel: "claude-sonnet-4-6"},
			lookPath: resolvingLookPath,
		}
		rv, err := set.For("claudecode", "")
		if err != nil {
			t.Fatalf("For(claudecode) = %v, want nil when the CLI resolves", err)
		}
		if _, ok := rv.(*claudecode.Reviewer); !ok {
			t.Errorf("For(claudecode) = %T, want *claudecode.Reviewer", rv)
		}
	})

	t.Run("codex resolves when the CLI is on PATH", func(t *testing.T) {
		set := &planReviewerSet{
			opts:     planReviewerOptions{enableCodexReviewer: true, codexModel: "gpt-5.5"},
			lookPath: resolvingLookPath,
		}
		rv, err := set.For("codex", "")
		if err != nil {
			t.Fatalf("For(codex) = %v, want nil when the CLI resolves", err)
		}
		if _, ok := rv.(*codex.Reviewer); !ok {
			t.Errorf("For(codex) = %T, want *codex.Reviewer", rv)
		}
	})

	t.Run("anthropic is never PATH-probed", func(t *testing.T) {
		calls := 0
		set := &planReviewerSet{
			opts: planReviewerOptions{anthropicAPIKey: "sk-ant", planReviewModel: "claude-sonnet-4-6"},
			// Counter read only after For returns, from this single goroutine.
			lookPath: func(name string) (string, error) { calls++; return "/stub/bin/" + name, nil },
		}
		if _, err := set.For("anthropic", ""); err != nil {
			t.Fatalf("For(anthropic) = %v, want nil", err)
		}
		if calls != 0 {
			t.Errorf("lookPath called %d times for the anthropic SDK adapter, want 0 (it spawns no subprocess)", calls)
		}
	})

	t.Run("flag off still wins over the PATH check", func(t *testing.T) {
		// Branch ORDER, asserted in the inverse direction: an operator who never
		// enabled the provider must keep the existing knob-naming message and
		// must NOT be told about PATH.
		set := &planReviewerSet{opts: planReviewerOptions{}, lookPath: resolvingLookPath}
		_, err := set.For("claudecode", "")
		if err == nil {
			t.Fatal("For(claudecode) with the flag off = nil, want the not-configured refusal")
		}
		if !strings.Contains(err.Error(), "FISHHAWKD_ENABLE_LOCAL_CLAUDE_REVIEWER") {
			t.Errorf("refusal %q does not name the enabling flag; PATH check ran ahead of the flag check", err)
		}
		if strings.Contains(err.Error(), "not found on PATH") {
			t.Errorf("refusal %q is the PATH refusal; the flag check must win when the flag is off", err)
		}
	})

	t.Run("configured absolute path is what gets resolved", func(t *testing.T) {
		var got []string
		set := &planReviewerSet{
			opts: planReviewerOptions{enableLocalClaudeReviewer: true, localClaudeBinary: "/opt/agents/claude"},
			lookPath: func(name string) (string, error) {
				got = append(got, name)
				return name, nil
			},
		}
		if _, err := set.For("claudecode", "claude-sonnet-4-6"); err != nil {
			t.Fatalf("For(claudecode) = %v, want nil", err)
		}
		if len(got) != 1 || got[0] != "/opt/agents/claude" {
			t.Errorf("lookPath received %v, want exactly [/opt/agents/claude] (the configured override, not the bare default)", got)
		}
	})

	t.Run("empty configured binary falls back to the adapter default", func(t *testing.T) {
		var got []string
		record := func(name string) (string, error) { got = append(got, name); return name, nil }
		set := &planReviewerSet{
			opts:     planReviewerOptions{enableLocalClaudeReviewer: true},
			lookPath: record,
		}
		if _, err := set.For("claudecode", "claude-sonnet-4-6"); err != nil {
			t.Fatalf("For(claudecode) = %v, want nil", err)
		}
		// Mirrors claudecode.NewClient's own zero-value defaulting, so the check
		// validates the binary that WILL be spawned.
		if len(got) != 1 || got[0] != claudecode.DefaultBinary {
			t.Errorf("lookPath received %v, want [%s]", got, claudecode.DefaultBinary)
		}
		got = nil
		set = &planReviewerSet{opts: planReviewerOptions{enableCodexReviewer: true}, lookPath: record}
		if _, err := set.For("codex", "gpt-5.5"); err != nil {
			t.Fatalf("For(codex) = %v, want nil", err)
		}
		if len(got) != 1 || got[0] != codex.DefaultBinary {
			t.Errorf("lookPath received %v, want [%s]", got, codex.DefaultBinary)
		}
	})

	t.Run("default is not path gated", func(t *testing.T) {
		// Documented residual: Default() has no error channel, so it cannot
		// refuse. Pinned so a future change to it is deliberate.
		set := &planReviewerSet{
			opts:     planReviewerOptions{enableLocalClaudeReviewer: true, localClaudeModel: "claude-sonnet-4-6"},
			lookPath: notFound,
		}
		if got := set.Default(); got == nil {
			t.Fatal("Default() = nil, want the claudecode adapter (Default is deliberately NOT PATH-gated)")
		}
	})
}

// TestBuildPushDispatcher_BootPath pins the #2292 startup contract: no
// FISHHAWKD_NOTIFY_* → no dispatcher and no error (byte-identical to a build
// without push); a webhook URL WITH its secret → one sink; a webhook URL
// WITHOUT its secret, or a half-configured email sink → a startup error that
// NAMES the missing variable and echoes no configured value.
func TestBuildPushDispatcher_BootPath(t *testing.T) {
	const canary = "BOOTCANARY9911"
	cases := []struct {
		name      string
		env       map[string]string
		wantSinks []string
		wantErrIn string
	}{
		{name: "empty_env", env: map[string]string{}},
		{name: "webhook_with_secret", env: map[string]string{
			pushnotify.EnvWebhookURL:    "https://hooks.example.com/" + canary,
			pushnotify.EnvWebhookSecret: "s3cret-" + canary,
		}, wantSinks: []string{"webhook"}},
		{name: "webhook_without_secret", env: map[string]string{
			pushnotify.EnvWebhookURL: "https://" + canary + ":pw@hooks.example.com/" + canary + "?q=" + canary,
		}, wantErrIn: pushnotify.EnvWebhookSecret},
		{name: "half_configured_email", env: map[string]string{
			pushnotify.EnvEmailSMTPAddr: "smtp.example.com:587",
			pushnotify.EnvEmailTo:       "ops@example.com",
			pushnotify.EnvEmailPassword: canary,
			pushnotify.EnvEmailUsername: "ops",
		}, wantErrIn: pushnotify.EnvEmailFrom},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			d, err := buildPushDispatcher(func(k string) string { return tc.env[k] }, nil, logger)
			if d != nil {
				t.Cleanup(func() { closePushDispatcher(d, time.Second, logger) })
			}
			if tc.wantErrIn != "" {
				if err == nil || d != nil {
					t.Fatalf("want startup error naming %s and no dispatcher; got d=%v err=%v", tc.wantErrIn, d, err)
				}
				if !strings.Contains(err.Error(), tc.wantErrIn) {
					t.Errorf("error %q does not name %s", err, tc.wantErrIn)
				}
				if strings.Contains(err.Error(), canary) || strings.Contains(logs.String(), canary) {
					t.Errorf("configured value echoed: err=%q logs=%q", err, logs.String())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := strings.Join(d.SinkNames(), ","); got != strings.Join(tc.wantSinks, ",") {
				t.Errorf("sinks = %q, want %q", got, strings.Join(tc.wantSinks, ","))
			}
			if tc.wantSinks == nil && d != nil {
				t.Errorf("empty env built a dispatcher")
			}
			if strings.Contains(logs.String(), canary) {
				t.Errorf("startup log echoed a configured value: %s", logs.String())
			}
		})
	}
}

// TestClosePushDispatcher_BoundedByDeadline: shutdown never waits on an
// abandoned Deliver — a sink that ignores its context cannot hold the drain
// past the overall deadline. A nil dispatcher is a no-op.
func TestClosePushDispatcher_BoundedByDeadline(t *testing.T) {
	closePushDispatcher(nil, time.Second, slog.Default())
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	d := pushnotify.NewDispatcher([]pushnotify.Sink{ignoringSink{release}}, pushnotify.Options{SinkTimeout: time.Hour})
	d.Enqueue(pushnotify.Event{RunID: "r", SourceSequence: 1})
	var logs bytes.Buffer
	start := time.Now()
	closePushDispatcher(d, 200*time.Millisecond, slog.New(slog.NewTextHandler(&logs, nil)))
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("closePushDispatcher took %v; the drain deadline did not bound shutdown", el)
	}
	if !strings.Contains(logs.String(), "push notification drain did not finish") {
		t.Errorf("missed drain deadline was not logged: %s", logs.String())
	}
}

type ignoringSink struct{ release chan struct{} }

func (ignoringSink) Name() string { return "webhook" }
func (s ignoringSink) Deliver(context.Context, pushnotify.Event) error {
	<-s.release
	return nil
}

// TestCrewResponderRegistry_RegistersHistorian is the DONE-MEANS test for the
// E77.8 (#3742) wiring: a config-shaped change the scope-completeness gate
// cannot decide, and one a comment-only touch of serve.go would otherwise
// satisfy. It asserts the SHIPPED registry resolves `historian` and NOTHING
// else — returning the pre-change empty registry fails it.
func TestCrewResponderRegistry_RegistersHistorian(t *testing.T) {
	reg, err := crewResponderRegistry(decisionindex.NewStore(nil))
	if err != nil {
		t.Fatalf("crewResponderRegistry: %v", err)
	}
	got, ok := reg.Lookup(crewmessage.RoleHistorian)
	if !ok || got == nil {
		t.Fatal("the shipped registry does not resolve the historian responder")
	}
	for _, role := range []crewmessage.Role{
		crewmessage.RolePlanner, crewmessage.RoleArchitect,
		crewmessage.RoleSecurity, crewmessage.RoleReviewer,
	} {
		if _, found := reg.Lookup(role); found {
			t.Fatalf("the shipped registry resolves %q; the historian is the ONLY registered responder (ADR-081 rule 8)", role)
		}
	}
	// A nil index is refused rather than silently yielding a registry that
	// looks wired and answers 422 for every consult.
	if _, err := crewResponderRegistry(nil); err == nil {
		t.Fatal("crewResponderRegistry(nil) returned no error")
	}
}

// divergenceEnv is a getenv over a fixed map, for divergenceConfigFromEnv.
func divergenceEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// TestDivergenceConfigFromEnv_DefaultIsDisabled pins the shipped default
// (E75.5 / #3733): with no FISHHAWKD_PRECEDENT_DIVERGENCE_* override, and with
// _ENABLED=false, server.Config.DivergenceConfig is NIL — nothing evaluated,
// nothing recorded.
func TestDivergenceConfigFromEnv_DefaultIsDisabled(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"unset":                 {},
		"explicit false":        {envDivergenceEnabled: "false"},
		"tuned but not enabled": {envDivergenceMinDecisions: "8", envDivergenceWindow: "90d"},
	} {
		cfg, err := divergenceConfigFromEnv(divergenceEnv(env))
		if err != nil || cfg != nil {
			t.Errorf("%s: cfg = %+v, err = %v; want nil, nil (disabled)", name, cfg, err)
		}
	}
}

func TestDivergenceConfigFromEnv_EnabledParsesEveryKnob(t *testing.T) {
	cfg, err := divergenceConfigFromEnv(divergenceEnv(map[string]string{
		envDivergenceEnabled:      "true",
		envDivergenceMinDecisions: "8",
		envDivergenceMinAgreement: "0.9",
		envDivergenceWindow:       "90d",
		envDivergenceClasses:      "concern_waive, plan_approval",
	}))
	if err != nil || cfg == nil {
		t.Fatalf("cfg = %v, err = %v", cfg, err)
	}
	if !cfg.Enabled || cfg.MinDecisions != 8 || cfg.MinAgreement != 0.9 || cfg.Window != 90*24*time.Hour ||
		!reflect.DeepEqual(cfg.AllowedClasses, []string{"concern_waive", "plan_approval"}) {
		t.Fatalf("cfg = %+v", cfg)
	}
	def, err := divergenceConfigFromEnv(divergenceEnv(map[string]string{envDivergenceEnabled: "1"}))
	if err != nil || def == nil || def.MinDecisions != precedent.DefaultDivergenceConfig().MinDecisions ||
		def.Window != precedent.DefaultDivergenceConfig().Window || len(def.AllowedClasses) != 0 {
		t.Fatalf("enabled-with-defaults cfg = %+v, err = %v", def, err)
	}
}

// TestDivergenceConfigFromEnv_MalformedFailsClosed: one case per malformed
// knob. Each REFUSES (a non-nil error naming the variable) rather than falling
// back to a default, and does so even when the feature is not enabled.
func TestDivergenceConfigFromEnv_MalformedFailsClosed(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"enabled not a bool":       {map[string]string{envDivergenceEnabled: "yes please"}, envDivergenceEnabled},
		"min decisions not an int": {map[string]string{envDivergenceEnabled: "true", envDivergenceMinDecisions: "five"}, envDivergenceMinDecisions},
		"min agreement not a num":  {map[string]string{envDivergenceEnabled: "true", envDivergenceMinAgreement: "most"}, envDivergenceMinAgreement},
		"window malformed":         {map[string]string{envDivergenceEnabled: "true", envDivergenceWindow: "half a year"}, envDivergenceWindow},
		"min decisions zero":       {map[string]string{envDivergenceEnabled: "true", envDivergenceMinDecisions: "0"}, "min decisions"},
		"agreement above one":      {map[string]string{envDivergenceEnabled: "true", envDivergenceMinAgreement: "1.5"}, "min agreement"},
		"malformed while disabled": {map[string]string{envDivergenceMinAgreement: "most"}, envDivergenceMinAgreement},
	} {
		cfg, err := divergenceConfigFromEnv(divergenceEnv(tc.env))
		if err == nil || cfg != nil {
			t.Errorf("%s: cfg = %+v, err = nil; want a refusal", name, cfg)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %q, want it to name %q", name, err, tc.want)
		}
	}
	_, err := divergenceConfigFromEnv(divergenceEnv(map[string]string{
		envDivergenceEnabled: "true", envDivergenceClasses: "concern_waive,merge_verdict",
	}))
	if !errors.Is(err, precedent.ErrUnknownDivergenceClass) {
		t.Fatalf("unknown class: err = %v, want ErrUnknownDivergenceClass", err)
	}
}

// TestSchedulerStartDecision is the scheduler's fail-closed switch (E79.1 /
// #3725, approval condition 7): flag-off is a SILENT skip that builds nothing,
// and an enabled scheduler missing any dependency is a logged skip naming it,
// never a ticker that no-ops every tick. One case per refusal branch.
func TestSchedulerStartDecision(t *testing.T) {
	wired := server.Config{
		RunRepo:   runpkg.BaseFake{},
		AuditRepo: audit.BaseFake{},
		GitHub:    &githubclient.Client{},
	}
	repos := []string{"kuhlman-labs/fishhawk"}

	if start, reason := schedulerStartDecision(false, wired, repos); start || reason != "" {
		t.Fatalf("flag-off: start=%v reason=%q; want false + empty (the scheduler is OFF by default)", start, reason)
	}
	if start, reason := schedulerStartDecision(true, wired, repos); !start || reason != "" {
		t.Fatalf("wired: start=%v reason=%q; want true + empty", start, reason)
	}

	noRunRepo := wired
	noRunRepo.RunRepo = nil
	noAuditRepo := wired
	noAuditRepo.AuditRepo = nil
	noGitHub := wired
	noGitHub.GitHub = nil
	for _, tc := range []struct {
		name  string
		cfg   server.Config
		repos []string
		want  string
	}{
		{"missing run repo", noRunRepo, repos, "RunRepo or AuditRepo"},
		{"missing audit repo", noAuditRepo, repos, "RunRepo or AuditRepo"},
		{"missing github", noGitHub, repos, "GitHub client"},
		{"no repos", wired, nil, "--scheduler-repos"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, reason := schedulerStartDecision(true, tc.cfg, tc.repos)
			if start {
				t.Fatalf("start = true; want a fail-closed skip")
			}
			if !strings.Contains(reason, tc.want) || !strings.Contains(reason, "scheduler not started") {
				t.Errorf("reason = %q; want it to name %q and say the scheduler was not started", reason, tc.want)
			}
		})
	}
}

func TestValidateSchedulerRunnerKind(t *testing.T) {
	for _, ok := range []string{runpkg.RunnerKindGitHubActions, runpkg.RunnerKindLocal} {
		if err := validateSchedulerRunnerKind(ok); err != nil {
			t.Errorf("validateSchedulerRunnerKind(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "Local", "kubernetes"} {
		err := validateSchedulerRunnerKind(bad)
		if err == nil {
			t.Errorf("validateSchedulerRunnerKind(%q) = nil, want a refusal", bad)
			continue
		}
		if !strings.Contains(err.Error(), "github_actions") || !strings.Contains(err.Error(), "local") {
			t.Errorf("refusal %q must name the accepted set", err)
		}
	}
}

func TestParseSchedulerRepos(t *testing.T) {
	got, err := parseSchedulerRepos(" kuhlman-labs/fishhawk, ,acme/widgets,kuhlman-labs/fishhawk ")
	if err != nil {
		t.Fatalf("parseSchedulerRepos: %v", err)
	}
	if want := []string{"kuhlman-labs/fishhawk", "acme/widgets"}; !reflect.DeepEqual(got, want) {
		t.Errorf("repos = %v, want %v (trimmed, empties dropped, first occurrence wins)", got, want)
	}
	if got, err := parseSchedulerRepos(""); err != nil || len(got) != 0 {
		t.Errorf("empty input = %v, %v; want no repos and no error", got, err)
	}
	for _, bad := range []string{"fishhawk", "/fishhawk", "kuhlman-labs/", "a/b/c", "ok/repo,broken"} {
		if _, err := parseSchedulerRepos(bad); err == nil {
			t.Errorf("parseSchedulerRepos(%q) = nil error, want a refusal", bad)
		}
	}
}

// TestRunServe_SchedulerFlagsFailStartup binds the validators above to the
// REAL runServe flag set: an invalid --scheduler-runner-kind or
// --scheduler-repos must fail startup with its named log line. The self-pair
// is a VALID value of each, which must get past the scheduler checks and fail
// on the deliberately invalid --operator-min-permission validated next — so
// the refusal is the validator's, not a parse error, and runServe returns
// before dialing a database.
func TestRunServe_SchedulerFlagsFailStartup(t *testing.T) {
	run := func(args ...string) string {
		var sink bytes.Buffer
		if code := runServe(args, &sink); code == 0 {
			t.Fatalf("runServe(%v) = 0, want non-zero; output: %s", args, sink.String())
		}
		return sink.String()
	}

	// Every invocation also carries the invalid --operator-min-permission
	// backstop, so a deleted scheduler check fails on THAT line (and the
	// assertion goes RED) instead of runServe booting a real server.
	if out := run("--scheduler-runner-kind", "kubernetes", "--operator-min-permission", "not-a-permission"); !strings.Contains(out, "invalid --scheduler-runner-kind") {
		t.Errorf("an unknown runner kind must fail startup naming the flag; output: %s", out)
	}
	if out := run("--scheduler-repos", "not-a-repo", "--operator-min-permission", "not-a-permission"); !strings.Contains(out, "invalid --scheduler-repos") {
		t.Errorf("a malformed repo must fail startup naming the flag; output: %s", out)
	}

	valid := run("--enable-scheduler", "--scheduler-runner-kind", "local", "--scheduler-repos", "kuhlman-labs/fishhawk",
		"--scheduler-interval", "30s", "--operator-min-permission", "not-a-permission")
	if strings.Contains(valid, "invalid --scheduler") || strings.Contains(valid, "not defined") {
		t.Errorf("valid scheduler flags were refused; output: %s", valid)
	}
	if !strings.Contains(valid, "invalid --operator-min-permission") {
		t.Errorf("expected the post-scheduler-check failure, meaning the scheduler flags parsed and validated; output: %s", valid)
	}
}

// fakeScheduleSpecFetcher records the GitHub calls githubScheduleSpecSource
// makes and serves canned results.
type fakeScheduleSpecFetcher struct {
	instID     int64
	instErr    error
	fc         *githubclient.FileContent
	specErr    error
	gotRepo    forge.RepoRef
	gotScope   forge.CredentialScope
	gotRef     string
	specCalled bool
}

func (f *fakeScheduleSpecFetcher) GetRepoInstallation(_ context.Context, repo forge.RepoRef) (int64, error) {
	f.gotRepo = repo
	return f.instID, f.instErr
}

func (f *fakeScheduleSpecFetcher) GetWorkflowSpec(_ context.Context, scope forge.CredentialScope, repo forge.RepoRef, ref string) (*githubclient.FileContent, error) {
	f.specCalled = true
	f.gotScope, f.gotRef = scope, ref
	return f.fc, f.specErr
}

func TestGitHubScheduleSpecSource(t *testing.T) {
	ctx := context.Background()

	t.Run("fetches at the default branch under the repo's installation", func(t *testing.T) {
		f := &fakeScheduleSpecFetcher{instID: 42, fc: &githubclient.FileContent{Content: []byte("version: \"2\""), SHA: "blob123"}}
		content, sha, err := githubScheduleSpecSource{gh: f}.FetchSpec(ctx, "kuhlman-labs/fishhawk")
		if err != nil {
			t.Fatalf("FetchSpec: %v", err)
		}
		if string(content) != "version: \"2\"" || sha != "blob123" {
			t.Errorf("FetchSpec = %q, %q; want the fetched content and blob SHA", content, sha)
		}
		if f.gotRepo != (forge.RepoRef{Owner: "kuhlman-labs", Name: "fishhawk"}) {
			t.Errorf("installation looked up for %+v", f.gotRepo)
		}
		if f.gotRef != "" {
			t.Errorf("spec ref = %q, want \"\" (the default branch)", f.gotRef)
		}
		if f.gotScope != forge.FromGitHubInstallationID(42) {
			t.Errorf("spec scope = %q, want the installation's scope", f.gotScope.Ref())
		}
	})

	t.Run("installation error", func(t *testing.T) {
		f := &fakeScheduleSpecFetcher{instErr: forge.ErrNotInstalled}
		_, _, err := githubScheduleSpecSource{gh: f}.FetchSpec(ctx, "kuhlman-labs/fishhawk")
		if !errors.Is(err, forge.ErrNotInstalled) || !strings.Contains(err.Error(), "resolve installation") {
			t.Errorf("err = %v; want the wrapped installation error", err)
		}
		if f.specCalled {
			t.Error("spec fetched despite the installation failure")
		}
	})

	t.Run("spec fetch error", func(t *testing.T) {
		f := &fakeScheduleSpecFetcher{instID: 42, specErr: forge.ErrNotFound}
		_, _, err := githubScheduleSpecSource{gh: f}.FetchSpec(ctx, "kuhlman-labs/fishhawk")
		if !errors.Is(err, forge.ErrNotFound) || !strings.Contains(err.Error(), "fetch workflow spec") {
			t.Errorf("err = %v; want the wrapped spec-fetch error", err)
		}
	})

	t.Run("nil content is an error, not a panic", func(t *testing.T) {
		f := &fakeScheduleSpecFetcher{instID: 42}
		if _, _, err := (githubScheduleSpecSource{gh: f}).FetchSpec(ctx, "kuhlman-labs/fishhawk"); err == nil || !strings.Contains(err.Error(), "no content") {
			t.Errorf("err = %v; want a no-content error", err)
		}
	})

	t.Run("malformed repo", func(t *testing.T) {
		f := &fakeScheduleSpecFetcher{instID: 42}
		if _, _, err := (githubScheduleSpecSource{gh: f}).FetchSpec(ctx, "fishhawk"); err == nil || !strings.Contains(err.Error(), "owner/name") {
			t.Errorf("err = %v; want an owner/name refusal", err)
		}
		if f.gotRepo != (forge.RepoRef{}) {
			t.Error("a malformed repo reached the GitHub client")
		}
	})
}

// TestScheduledRunStarter_MapsOutcomes pins the adapter between the scheduler
// and Server.StartScheduledRun: every StartRequest field reaches
// ScheduledRunParams, each server kind maps to its scheduler kind, an error
// passes through (the scheduler's transient path), and an unrecognized kind is
// an ERROR rather than a guessed definitive outcome.
func TestScheduledRunStarter_MapsOutcomes(t *testing.T) {
	runID := uuid.New()
	req := scheduler.StartRequest{
		Repo: "kuhlman-labs/fishhawk", WorkflowID: "upkeep", WorkflowSHA: "blob",
		WorkflowSpec: []byte("spec"), IdempotencyKey: "scheduled:upkeep:2026-10-02T09:00:00Z",
		IssueNumber: 3112, RunnerKind: runpkg.RunnerKindLocal,
	}
	starterReturning := func(out server.ScheduledStartOutcome, err error, got *server.ScheduledRunParams) scheduledRunStarter {
		return scheduledRunStarter{start: func(_ context.Context, p server.ScheduledRunParams) (server.ScheduledStartOutcome, error) {
			if got != nil {
				*got = p
			}
			return out, err
		}}
	}

	var gotParams server.ScheduledRunParams
	out, err := starterReturning(server.ScheduledStartOutcome{Kind: server.ScheduledStartStarted, RunID: runID, Status: 201}, nil, &gotParams).
		StartScheduledRun(context.Background(), req)
	if err != nil || out.Kind != scheduler.OutcomeStarted || out.RunID != runID.String() {
		t.Fatalf("started: out=%+v err=%v; want started with the run id", out, err)
	}
	wantParams := server.ScheduledRunParams{
		Repo: req.Repo, WorkflowID: req.WorkflowID, WorkflowSHA: req.WorkflowSHA, WorkflowSpec: req.WorkflowSpec,
		IdempotencyKey: req.IdempotencyKey, IssueNumber: req.IssueNumber, RunnerKind: req.RunnerKind,
	}
	if !reflect.DeepEqual(gotParams, wantParams) {
		t.Errorf("params = %+v, want %+v", gotParams, wantParams)
	}

	out, err = starterReturning(server.ScheduledStartOutcome{Kind: server.ScheduledStartAlreadyStarted, RunID: runID, Status: 200}, nil, nil).
		StartScheduledRun(context.Background(), req)
	if err != nil || out.Kind != scheduler.OutcomeAlreadyStarted || out.RunID != runID.String() {
		t.Errorf("already_started: out=%+v err=%v", out, err)
	}

	out, err = starterReturning(server.ScheduledStartOutcome{Kind: server.ScheduledStartRefused, Status: 402, Code: "budget_exhausted", Message: "over"}, nil, nil).
		StartScheduledRun(context.Background(), req)
	if err != nil || out.Kind != scheduler.OutcomeRefused || out.Code != "budget_exhausted" || out.Message != "over" || out.Status != 402 || out.RunID != "" {
		t.Errorf("refused: out=%+v err=%v; want code/message/status carried verbatim and no run id", out, err)
	}

	// A key-occupied refusal NAMES the occupant: the adapter copies a non-nil
	// RunID for EVERY kind (the copy sits outside the kind switch), so the
	// scheduler's refused payload can carry run_id.
	//
	// Counterfactual: move the RunID copy inside the started/already_started
	// arms and out.RunID reads "" here — RED.
	out, err = starterReturning(server.ScheduledStartOutcome{
		Kind: server.ScheduledStartRefused, RunID: runID, Status: 409,
		Code: server.ScheduledKeyOccupiedCode, Message: "occupied",
	}, nil, nil).StartScheduledRun(context.Background(), req)
	if err != nil || out.Kind != scheduler.OutcomeRefused || out.Code != "scheduled_key_occupied" || out.Message != "occupied" || out.Status != 409 || out.RunID != runID.String() {
		t.Errorf("key-occupied refusal: out=%+v err=%v; want refused/409 scheduled_key_occupied carrying the occupant run id %s", out, err, runID)
	}

	transient := errors.New("transient status 503")
	if _, err := starterReturning(server.ScheduledStartOutcome{}, transient, nil).StartScheduledRun(context.Background(), req); !errors.Is(err, transient) {
		t.Errorf("error passthrough = %v, want %v", err, transient)
	}

	if out, err := starterReturning(server.ScheduledStartOutcome{Kind: "mystery", Status: 299}, nil, nil).StartScheduledRun(context.Background(), req); err == nil || !strings.Contains(err.Error(), "mystery") {
		t.Errorf("unknown kind: out=%+v err=%v; want an error naming the kind", out, err)
	}
}

// recordingSchedulerAudit records the scheduler's global-chain appends for
// the snapshot adapter test (BaseFake supplies the rest of audit.Repository).
type recordingSchedulerAudit struct {
	audit.BaseFake
	mu         sync.Mutex
	categories []string
}

func (r *recordingSchedulerAudit) AppendGlobalChained(_ context.Context, p audit.GlobalChainAppendParams) (*audit.Entry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.categories = append(r.categories, p.Category)
	return &audit.Entry{}, nil
}

type staticScheduleSpecs struct{ content string }

func (s staticScheduleSpecs) FetchSpec(context.Context, string) ([]byte, string, error) {
	return []byte(s.content), "blob", nil
}

const serveScheduledSpec = `version: "2"
workflows:
  upkeep:
    applies_to:
      trigger:
        - scheduled
    schedule:
      cron: "0 9 * * *"
      timezone: America/Chicago
      issue: 3112
    stages:
      - id: implement
        type: implement
        executor:
          agent: claude-code
        produces:
          - artifact: pull_request
`

// TestSchedulerSnapshotSource maps a REAL ticker's snapshot onto the
// server.ScheduleSource shape behind GET /v0/schedules: a scanned repository
// carries its tick time and each schedule's window, next due time and last
// outcome; an unscanned repository is ok=false but still reports the
// deployment-level runner kind (so the local dispatch note renders).
func TestSchedulerSnapshotSource(t *testing.T) {
	runID := uuid.New()
	now := time.Date(2026, 10, 2, 15, 30, 0, 0, time.UTC) // 10:30 in Chicago
	tk := newScheduler(server.Config{AuditRepo: &recordingSchedulerAudit{}, GitHub: &githubclient.Client{}},
		func(context.Context, server.ScheduledRunParams) (server.ScheduledStartOutcome, error) {
			return server.ScheduledStartOutcome{Kind: server.ScheduledStartStarted, RunID: runID, Status: 201}, nil
		}, slog.Default(), time.Minute, []string{"kuhlman-labs/fishhawk"}, runpkg.RunnerKindLocal)
	tk.Specs = staticScheduleSpecs{content: serveScheduledSpec}
	tk.Now = func() time.Time { return now }
	tk.Tick(context.Background())

	src := schedulerSnapshotSource{ticker: tk}
	snap, ok := src.ScheduleSnapshot("kuhlman-labs/fishhawk")
	if !ok {
		t.Fatal("configured repo reported ok=false")
	}
	if snap.RunnerKind != runpkg.RunnerKindLocal || !snap.LastTickAt.Equal(now) || snap.SpecError != "" {
		t.Errorf("snapshot header = %+v", snap)
	}
	if len(snap.Schedules) != 1 {
		t.Fatalf("schedules = %+v, want one", snap.Schedules)
	}
	e := snap.Schedules[0]
	wantWindow := time.Date(2026, 10, 2, 14, 0, 0, 0, time.UTC) // 09:00 CDT
	wantNext := time.Date(2026, 10, 3, 14, 0, 0, 0, time.UTC)
	if e.WorkflowID != "upkeep" || e.Cron != "0 9 * * *" || e.Timezone != "America/Chicago" || e.Issue != 3112 {
		t.Errorf("entry = %+v", e)
	}
	if !e.CurrentWindowStart.Equal(wantWindow) || !e.NextDueAt.Equal(wantNext) {
		t.Errorf("window = %v next = %v; want %v / %v", e.CurrentWindowStart, e.NextDueAt, wantWindow, wantNext)
	}
	if e.LastOutcome == nil || e.LastOutcome.Kind != server.ScheduleOutcomeKindStarted || e.LastOutcome.RunID != runID.String() ||
		!e.LastOutcome.WindowStart.Equal(wantWindow) || !e.LastOutcome.At.Equal(now) {
		t.Errorf("last outcome = %+v", e.LastOutcome)
	}

	other, ok := src.ScheduleSnapshot("acme/widgets")
	if ok {
		t.Error("an unconfigured repo reported ok=true")
	}
	if other.RunnerKind != runpkg.RunnerKindLocal || len(other.Schedules) != 0 {
		t.Errorf("unconfigured snapshot = %+v; want only the deployment runner kind", other)
	}
}

// TestScheduleOutcomeKindForWire pins every scheduler outcome kind to its
// server wire constant, so a rename on either side reddens here.
func TestScheduleOutcomeKindForWire(t *testing.T) {
	for k, want := range map[scheduler.OutcomeKind]string{
		scheduler.OutcomeStarted:        server.ScheduleOutcomeKindStarted,
		scheduler.OutcomeAlreadyStarted: server.ScheduleOutcomeKindAlreadyStarted,
		scheduler.OutcomeRefused:        server.ScheduleOutcomeKindRefused,
		scheduler.OutcomeTransientError: server.ScheduleOutcomeKindTransientError,
		"future_kind":                   "future_kind",
	} {
		if got := scheduleOutcomeKindForWire(k); got != want {
			t.Errorf("scheduleOutcomeKindForWire(%q) = %q, want %q", k, got, want)
		}
	}
}

// TestNewScheduler_WiresDependencies asserts the constructor binds every field
// Ticker.Run requires (a nil one makes Run refuse to start).
func TestNewScheduler_WiresDependencies(t *testing.T) {
	cfg := server.Config{RunRepo: runpkg.BaseFake{}, AuditRepo: audit.BaseFake{}, GitHub: &githubclient.Client{}}
	tk := newScheduler(cfg, func(context.Context, server.ScheduledRunParams) (server.ScheduledStartOutcome, error) {
		return server.ScheduledStartOutcome{}, nil
	}, slog.Default(), 2*time.Minute, []string{"kuhlman-labs/fishhawk"}, runpkg.RunnerKindGitHubActions)
	if tk.Specs == nil || tk.Starter == nil || tk.Audit == nil || len(tk.Repos) != 1 {
		t.Fatalf("ticker has a nil required dependency: %+v", tk)
	}
	if tk.Interval != 2*time.Minute || tk.RunnerKind != runpkg.RunnerKindGitHubActions {
		t.Errorf("interval/runner kind = %v/%q", tk.Interval, tk.RunnerKind)
	}
}

// TestServe_SchedulerWiresScheduleSource is the WHOLE-PATH wiring test for the
// scheduler (E79.1 / #3725): FLAGS → runServe → the server.Config handed to
// server.New. It captures the constructed Config through the newServer seam
// (reached because bootstrapAbortFlag aborts AFTER newServer and BEFORE the
// ticker goroutine starts, so nothing ever ticks or calls GitHub) over a real
// database and a configured GitHub App, so schedulerStartDecision's
// dependencies are genuinely wired. With --enable-scheduler, cfg.Schedules
// must be the ticker's snapshot adapter; without it — the default — it must
// stay nil so GET /v0/schedules answers enabled:false (approval condition 7);
// and enabled-but-no-repos must log the skip and leave it nil.
func TestServe_SchedulerWiresScheduleSource(t *testing.T) {
	keyFile := writeTempAppKey(t)
	capture := func(t *testing.T, extra ...string) (server.Config, string) {
		t.Helper()
		var captured server.Config
		orig := newServer
		newServer = func(cfg server.Config) *server.Server {
			captured = cfg
			return orig(cfg)
		}
		t.Cleanup(func() { newServer = orig })
		args := append([]string{"-db", pgtest.NewURL(t),
			"-github-app-id", "12345",
			"-github-app-private-key-file", keyFile}, extra...)
		args = append(args, bootstrapAbortFlag)
		code, log := serveWithProfile(t, args...)
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d (aborts at the invalid review-resolution, AFTER newServer); log:\n%s", code, exitFailure, log)
		}
		return captured, log
	}

	t.Run("enabled wires the snapshot source", func(t *testing.T) {
		cfg, log := capture(t, "--enable-scheduler", "--scheduler-repos", "kuhlman-labs/fishhawk", "--scheduler-runner-kind", "local")
		if cfg.Schedules == nil {
			t.Fatalf("cfg.Schedules is nil with --enable-scheduler and every dependency wired; log:\n%s", log)
		}
		snap, ok := cfg.Schedules.ScheduleSnapshot("kuhlman-labs/fishhawk")
		if !ok || snap.RunnerKind != runpkg.RunnerKindLocal {
			t.Errorf("configured repo snapshot = %+v, ok=%v; want ok with runner kind local (the flag value)", snap, ok)
		}
		if _, ok := cfg.Schedules.ScheduleSnapshot("acme/widgets"); ok {
			t.Error("a repo outside --scheduler-repos reported ok=true")
		}
	})

	t.Run("default off leaves the source nil", func(t *testing.T) {
		cfg, log := capture(t, "--scheduler-repos", "kuhlman-labs/fishhawk")
		if cfg.Schedules != nil {
			t.Errorf("cfg.Schedules = %#v without --enable-scheduler; the scheduler must be OFF by default", cfg.Schedules)
		}
		if strings.Contains(log, "scheduler not started") {
			t.Errorf("a flag-off boot must skip silently; log:\n%s", log)
		}
	})

	t.Run("enabled without repos is a logged skip", func(t *testing.T) {
		cfg, log := capture(t, "--enable-scheduler")
		if cfg.Schedules != nil {
			t.Errorf("cfg.Schedules = %#v with no --scheduler-repos; want nil", cfg.Schedules)
		}
		if !strings.Contains(log, "--scheduler-repos") || !strings.Contains(log, "scheduler not started") {
			t.Errorf("missing the no-repos skip reason in the log:\n%s", log)
		}
	})
}

// TestChildCompletionAdvancer_TranslatesSliceHeadMissing is CONTROL A (#4079,
// approval condition C1). childCompletionAdvancer holds a concrete
// *orchestrator.Orchestrator, so the bridge is factored into
// translateSliceHeadMissing — which BOTH IntegrateSlices and
// IntegrateCompletedWave route their error through — and tested directly: an
// orchestrator *SliceHeadMissingError, bare or wrapped, must come out as
// childcompletion's *SliceHeadMissingError carrying the same fields and the
// original error text; anything else passes through untranslated.
func TestChildCompletionAdvancer_TranslatesSliceHeadMissing(t *testing.T) {
	childID := uuid.New()
	typed := &orchestrator.SliceHeadMissingError{SliceIndex: 3, ChildRunID: childID, Branch: "fishhawk/run-abcd1234/slice-3"}
	for _, tc := range []struct {
		name string
		in   error
	}{
		{"bare typed error", typed},
		{"wrapped typed error", fmt.Errorf("orchestrator: wave integration: %w", typed)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := translateSliceHeadMissing(tc.in)
			var missing *childcompletion.SliceHeadMissingError
			if !errors.As(got, &missing) {
				t.Fatalf("translateSliceHeadMissing(%v) = %T %v, want a *childcompletion.SliceHeadMissingError", tc.in, got, got)
			}
			if missing.SliceIndex != 3 || missing.ChildRunID != childID || missing.Branch != typed.Branch {
				t.Errorf("translated = %+v, want slice 3 child %s branch %q", missing, childID, typed.Branch)
			}
			if missing.Detail != tc.in.Error() {
				t.Errorf("Detail = %q, want the original error text %q", missing.Detail, tc.in.Error())
			}
			if !errors.Is(got, childcompletion.ErrSliceHeadMissing) {
				t.Error("errors.Is(translated, childcompletion.ErrSliceHeadMissing) = false, want true")
			}
		})
	}

	t.Run("generic error passes through", func(t *testing.T) {
		generic := errors.New("merge slice 0: githubclient: 502")
		got := translateSliceHeadMissing(generic)
		if got != generic {
			t.Errorf("translateSliceHeadMissing(generic) = %v, want the same error untranslated", got)
		}
		var missing *childcompletion.SliceHeadMissingError
		if errors.As(got, &missing) {
			t.Error("a generic error was translated into a SliceHeadMissingError")
		}
	})
	t.Run("nil passes through", func(t *testing.T) {
		if got := translateSliceHeadMissing(nil); got != nil {
			t.Errorf("translateSliceHeadMissing(nil) = %v, want nil", got)
		}
	})
}

// TestServe_MergeCandidateTransferMode pins the E87.2 / #4293 switch: unset is
// shadow (ADR-098 D3), off and enforce resolve with the real classifier, and
// an unknown value REFUSES startup naming the value and the allowed set.
//
// The bogus invocation carries bootstrapAbortFlag, so with the validation
// deleted startup still aborts at the LATER --review-resolution check rather
// than booting a listener; the log assertion is then what goes RED.
func TestServe_MergeCandidateTransferMode(t *testing.T) {
	t.Run("unset", func(t *testing.T) {
		t.Setenv("FISHHAWKD_MERGE_CANDIDATE_TRANSFER", "")
		v := envOr("FISHHAWKD_MERGE_CANDIDATE_TRANSFER", defaultMergeCandidateTransferMode)
		cfg, err := resolveMergeCandidateTransferConfig(v)
		if err != nil || cfg.Mode != server.MergeCandidateTransferShadow || cfg.Classifier == nil {
			t.Fatalf("unset = %+v, %v; want shadow with a classifier", cfg, err)
		}
	})
	for _, mode := range []server.MergeCandidateTransferMode{server.MergeCandidateTransferOff, server.MergeCandidateTransferEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			cfg, err := resolveMergeCandidateTransferConfig(string(mode))
			if err != nil || cfg.Mode != mode || cfg.Classifier == nil {
				t.Fatalf("%s = %+v, %v", mode, cfg, err)
			}
		})
	}
	t.Run("bogus", func(t *testing.T) {
		if _, err := resolveMergeCandidateTransferConfig("bogus"); err == nil {
			t.Fatal("bogus resolved")
		}
		code, log := serveWithProfile(t, "-merge-candidate-transfer", "bogus", bootstrapAbortFlag)
		if code != exitFailure {
			t.Fatalf("exit = %d, want %d; log:\n%s", code, exitFailure, log)
		}
		for _, want := range []string{"invalid merge-candidate transfer configuration", `\"bogus\"`, "off, shadow, enforce"} {
			if !strings.Contains(log, want) {
				t.Errorf("log does not name %q:\n%s", want, log)
			}
		}
	})
}

// TestServe_MergeQueueApprovalWait pins the ADR-112 R3 window flag (#4632):
// unset is the 30-minute default, a positive duration resolves, and 0s, a
// negative duration and garbage each REFUSE startup naming the flag. The
// refusing invocation carries bootstrapAbortFlag, so with the validation
// deleted startup still aborts at the later --review-resolution check and the
// log assertion is what goes RED.
func TestServe_MergeQueueApprovalWait(t *testing.T) {
	t.Run("unset", func(t *testing.T) {
		t.Setenv("FISHHAWKD_MERGE_QUEUE_APPROVAL_WAIT", "")
		d, err := resolveMergeQueueApprovalWait(envOr("FISHHAWKD_MERGE_QUEUE_APPROVAL_WAIT", server.DefaultMergeQueueApprovalWait.String()))
		if err != nil || d != 30*time.Minute {
			t.Fatalf("unset = %s, %v; want 30m", d, err)
		}
	})
	t.Run("positive", func(t *testing.T) {
		if d, err := resolveMergeQueueApprovalWait("45m"); err != nil || d != 45*time.Minute {
			t.Fatalf("45m = %s, %v", d, err)
		}
	})
	for _, bad := range []string{"0s", "-1m", "garbage"} {
		t.Run(bad, func(t *testing.T) {
			if d, err := resolveMergeQueueApprovalWait(bad); err == nil {
				t.Fatalf("%s resolved to %s", bad, d)
			}
			code, log := serveWithProfile(t, "-merge-queue-approval-wait", bad, bootstrapAbortFlag)
			if code != exitFailure {
				t.Fatalf("exit = %d, want %d; log:\n%s", code, exitFailure, log)
			}
			for _, want := range []string{"invalid merge-queue approval wait", "FISHHAWKD_MERGE_QUEUE_APPROVAL_WAIT"} {
				if !strings.Contains(log, want) {
					t.Errorf("log does not name %q:\n%s", want, log)
				}
			}
		})
	}
}

// TestResolveMergeQueueGateWait pins the docs/adr/112 A3.2 merge-gate window
// flag (#4780): empty answers the approval wait, a positive duration resolves,
// and 0s, a negative duration and garbage each REFUSE startup naming the flag
// and its env var. The refusing invocation carries bootstrapAbortFlag, so with
// the validation deleted startup still aborts at the later --review-resolution
// check and the log assertion is what goes RED.
func TestResolveMergeQueueGateWait(t *testing.T) {
	t.Run("empty is the approval wait", func(t *testing.T) {
		if d, err := resolveMergeQueueGateWait("", 17*time.Minute); err != nil || d != 17*time.Minute {
			t.Fatalf("empty = %s, %v; want the approval wait 17m", d, err)
		}
	})
	t.Run("positive", func(t *testing.T) {
		if d, err := resolveMergeQueueGateWait("12m", 30*time.Minute); err != nil || d != 12*time.Minute {
			t.Fatalf("12m = %s, %v", d, err)
		}
	})
	for _, bad := range []string{"0s", "-1m", "garbage"} {
		t.Run(bad, func(t *testing.T) {
			d, err := resolveMergeQueueGateWait(bad, 30*time.Minute)
			if err == nil {
				t.Fatalf("%s resolved to %s", bad, d)
			}
			for _, want := range []string{"--merge-queue-gate-wait", "FISHHAWKD_MERGE_QUEUE_GATE_WAIT"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err, want)
				}
			}
			code, log := serveWithProfile(t, "-merge-queue-gate-wait", bad, bootstrapAbortFlag)
			if code != exitFailure {
				t.Fatalf("exit = %d, want %d; log:\n%s", code, exitFailure, log)
			}
			for _, want := range []string{"invalid merge-queue gate wait", "FISHHAWKD_MERGE_QUEUE_GATE_WAIT"} {
				if !strings.Contains(log, want) {
					t.Errorf("log does not name %q:\n%s", want, log)
				}
			}
		})
	}
}

// TestToChildcompletionConflict pins the ONE orchestrator → childcompletion
// SliceConflict copy (ADR-096 D4 / #4294): every field, the base attribution
// included, crosses the bridge, and nil maps to nil. A field the helper drops
// would silently vanish from the sweeper's slice_integration_conflict payload.
func TestToChildcompletionConflict(t *testing.T) {
	childID := uuid.New()
	in := &orchestrator.SliceConflict{
		SliceIndex:           4,
		ChildRunID:           childID,
		Detail:               "slice integration conflict: slice 4; conflicting base paths: a.go, b.go",
		BaseSHA:              "basesha",
		ConflictingBasePaths: []string{"a.go", "b.go"},
		BaseAttribution:      "paths_overlap",
		CompareTruncated:     true,
	}
	got := toChildcompletionConflict(in)
	want := &childcompletion.SliceConflict{
		SliceIndex:           4,
		ChildRunID:           childID,
		Detail:               in.Detail,
		BaseSHA:              "basesha",
		ConflictingBasePaths: []string{"a.go", "b.go"},
		BaseAttribution:      "paths_overlap",
		CompareTruncated:     true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("toChildcompletionConflict = %+v, want %+v", got, want)
	}
	// Field-count tripwire: a new orchestrator.SliceConflict field must be
	// copied here AND asserted above, or this fails naming the drift.
	if a, b := reflect.TypeOf(orchestrator.SliceConflict{}).NumField(), reflect.TypeOf(childcompletion.SliceConflict{}).NumField(); a != b {
		t.Errorf("orchestrator.SliceConflict has %d fields, childcompletion.SliceConflict %d: extend both and toChildcompletionConflict together", a, b)
	}
	if toChildcompletionConflict(nil) != nil {
		t.Error("toChildcompletionConflict(nil) != nil")
	}
}

// TestChildCompletionAdvancer_ConflictCarriesBaseAttribution drives BOTH
// adapter integration methods against a real *orchestrator.Orchestrator whose
// slice-0 merge conflicts, and asserts the childcompletion conflict each
// returns carries the orchestrator's base attribution — i.e. both route the
// conflict through toChildcompletionConflict rather than a hand copy.
func TestChildCompletionAdvancer_ConflictCarriesBaseAttribution(t *testing.T) {
	parentID := uuid.New()
	planStageID := uuid.New()
	inst := int64(7)
	parent := &runpkg.Run{ID: parentID, Repo: "acme/widgets", InstallationID: &inst}
	zero, one := 0, 1
	child0 := &runpkg.Run{ID: uuid.New(), State: runpkg.StateSucceeded, SliceIndex: &zero}
	child1 := &runpkg.Run{ID: uuid.New(), State: runpkg.StateRunning, SliceIndex: &one}
	planJSON, err := json.Marshal(map[string]any{
		"decomposition": map[string]any{
			"rationale": "two slices",
			"sub_plans": []map[string]any{
				{"title": "s0", "scope_hint": "a", "predicted_runtime_minutes": 1, "predicted_runtime_confidence": "low"},
				{"title": "s1", "scope_hint": "b", "predicted_runtime_minutes": 1, "predicted_runtime_confidence": "low", "depends_on": []int{0}},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal plan: %v", err)
	}
	sv := "standard_v1"
	o := &orchestrator.Orchestrator{
		Runs: &conflictAdapterRuns{
			parent:   parent,
			children: []*runpkg.Run{child0, child1},
			stages:   []*runpkg.Stage{{ID: planStageID, RunID: parentID, Type: runpkg.StageTypePlan}},
		},
		Artifacts: &conflictAdapterArtifacts{arts: []*artifact.Artifact{{
			ID: uuid.New(), StageID: planStageID, Kind: artifact.KindPlan, SchemaVersion: &sv, Content: planJSON,
		}}},
		GitHub:        &conflictAdapterGitHub{},
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		DefaultBranch: defaultbranch.Static("main"),
	}
	a := childCompletionAdvancer{o: o}
	ctx := context.Background()

	check := func(t *testing.T, c *childcompletion.SliceConflict) {
		t.Helper()
		if c == nil {
			t.Fatal("conflict = nil, want slice 0's conflict")
		}
		if c.SliceIndex != 0 || c.ChildRunID != child0.ID {
			t.Errorf("conflict names slice %d child %s, want slice 0 child %s", c.SliceIndex, c.ChildRunID, child0.ID)
		}
		if c.BaseSHA != "basesha" || c.BaseAttribution != "paths_overlap" || !c.CompareTruncated {
			t.Errorf("base attribution = (%q, %q, truncated=%v), want (basesha, paths_overlap, true)", c.BaseSHA, c.BaseAttribution, c.CompareTruncated)
		}
		if !reflect.DeepEqual(c.ConflictingBasePaths, []string{"y.go"}) {
			t.Errorf("ConflictingBasePaths = %v, want [y.go]", c.ConflictingBasePaths)
		}
	}
	t.Run("IntegrateSlices", func(t *testing.T) {
		c, err := a.IntegrateSlices(ctx, parentID)
		if err != nil {
			t.Fatalf("IntegrateSlices: %v", err)
		}
		check(t, c)
	})
	t.Run("IntegrateCompletedWave", func(t *testing.T) {
		integrated, c, err := a.IntegrateCompletedWave(ctx, parentID)
		if err != nil {
			t.Fatalf("IntegrateCompletedWave: %v", err)
		}
		if integrated {
			t.Error("integrated = true on a conflict")
		}
		check(t, c)
	})
}

// conflictAdapterRuns is the run.Repository slice the adapter test drives;
// any other method panics on the nil embedded interface.
type conflictAdapterRuns struct {
	runpkg.Repository
	parent   *runpkg.Run
	children []*runpkg.Run
	stages   []*runpkg.Stage
}

func (r *conflictAdapterRuns) GetRun(context.Context, uuid.UUID) (*runpkg.Run, error) {
	return r.parent, nil
}

func (r *conflictAdapterRuns) ListRuns(_ context.Context, f runpkg.ListRunsFilter) ([]*runpkg.Run, error) {
	if f.Offset > 0 {
		return nil, nil
	}
	return r.children, nil
}

func (r *conflictAdapterRuns) ListStagesForRun(context.Context, uuid.UUID) ([]*runpkg.Stage, error) {
	return r.stages, nil
}

type conflictAdapterArtifacts struct {
	artifact.Repository
	arts []*artifact.Artifact
}

func (a *conflictAdapterArtifacts) ListForStage(context.Context, uuid.UUID) ([]*artifact.Artifact, error) {
	return a.arts, nil
}

// conflictAdapterGitHub resolves main to "basesha", reports the consolidated
// branch absent, conflicts every slice merge, and answers the attribution
// compares: main since the slice touched {x.go, y.go} (truncated), the slice
// touched {y.go, z.go}.
type conflictAdapterGitHub struct {
	orchestrator.GitHubAPI
}

func (g *conflictAdapterGitHub) GetBranchSHA(_ context.Context, _ forge.CredentialScope, _ forge.RepoRef, branch string) (string, bool, error) {
	if branch == "main" {
		return "basesha", true, nil
	}
	return "", false, nil
}

func (g *conflictAdapterGitHub) CreateRef(context.Context, forge.CredentialScope, forge.RepoRef, string, string) error {
	return nil
}

func (g *conflictAdapterGitHub) MergeBranch(context.Context, forge.CredentialScope, forge.RepoRef, string, string, string) (string, error) {
	return "", forge.ErrMergeConflict
}

func (g *conflictAdapterGitHub) ComparePatch(_ context.Context, _ forge.CredentialScope, _ forge.RepoRef, base, _ string) (*forge.ComparePatchResult, error) {
	if base == "basesha" {
		return &forge.ComparePatchResult{Files: []forge.ComparePatchFile{{Path: "y.go"}, {Path: "z.go"}}}, nil
	}
	return &forge.ComparePatchResult{Files: []forge.ComparePatchFile{{Path: "x.go"}, {Path: "y.go"}}, Truncated: true}, nil
}

// TestServeGo_WiresSpecialistJobStore pins approval condition C5 (E85.9 /
// #4300): runServe must assign `cfg.SpecialistJobs = specialistjob.NewStore(
// pool)`. Without it every /v0/specialist-jobs route answers 503
// specialist_jobs_unconfigured and no server-package test can see it, because
// those tests construct the Config themselves. It walks the PARSED runServe
// body, so a comment naming the call cannot satisfy it.
func TestServeGo_WiresSpecialistJobStore(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "serve.go", nil, 0)
	if err != nil {
		t.Fatalf("parse serve.go: %v", err)
	}
	var fn *ast.FuncDecl
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "runServe" {
			fn = fd
			break
		}
	}
	if fn == nil || fn.Body == nil {
		t.Fatal("serve.go has no runServe function body to inspect")
	}
	var found bool
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
			return true
		}
		lhs, ok := as.Lhs[0].(*ast.SelectorExpr)
		if !ok || lhs.Sel.Name != "SpecialistJobs" {
			return true
		}
		if x, ok := lhs.X.(*ast.Ident); !ok || x.Name != "cfg" {
			return true
		}
		call, ok := as.Rhs[0].(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "NewStore" {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "specialistjob" {
			found = true
		}
		return true
	})
	if !found {
		t.Error("runServe does not assign `cfg.SpecialistJobs = specialistjob.NewStore(pool)`; " +
			"every /v0/specialist-jobs route would answer 503 specialist_jobs_unconfigured")
	}
}

// TestCampaignRunStarter_ExpeditedItemUsesRecordedWorkflow pins the driver's
// workflow binding (#4234): an expedited item starts under the workflow its
// hotfix recorded, every other item under --campaign-driver-workflow-id.
func TestCampaignRunStarter_ExpeditedItemUsesRecordedWorkflow(t *testing.T) {
	a := campaignRunStarter{workflowID: "feature_change", workflowRef: "main"}
	c := &campaign.Campaign{Repo: "kuhlman-labs/fishhawk"}
	plain := &campaign.Item{IssueRef: "issue:10"}
	hot := &campaign.Item{IssueRef: "issue:42", Expedite: &campaign.Expedite{Kind: campaign.ExpediteKindHotfix, Workflow: "hotfix_change"}}
	if got := a.startParams(plain, c); got != (server.StartRunForCampaignIssueParams{Repo: c.Repo, IssueRef: "issue:10", WorkflowID: "feature_change", WorkflowRef: "main", AutoDispatch: true}) {
		t.Errorf("plain item params = %+v", got)
	}
	if got := a.startParams(hot, c); got.WorkflowID != "hotfix_change" || got.IssueRef != "issue:42" || got.WorkflowRef != "main" {
		t.Errorf("expedited item params = %+v, want workflow hotfix_change", got)
	}
}

// TestGithubAutoMerger_MergePullRequestAtHead_RESTWithSha_NeverGraphQL pins the
// merge-on-pass leaf (ADR-093 D3, E87.5 / #4296): ONE synchronous REST merge
// PUT whose body carries sha == the verified head and squash, and ZERO /graphql
// hits — the pinned merge never queues auto-merge. Counterfactual: routing the
// pinned leaf through MergePullRequest (the EnableAutoMerge ladder) makes this
// RED on graphqlHits and on the missing sha.
func TestGithubAutoMerger_MergePullRequestAtHead_RESTWithSha_NeverGraphQL(t *testing.T) {
	fg := &mergeFallbackGitHub{
		// An auto-merge enable would SUCCEED here, so only the pinned path's own
		// shape keeps graphqlHits at zero.
		graphqlBody: `{"data":{"enablePullRequestAutoMerge":{"pullRequest":{"number":7,"state":"OPEN"}}}}`,
	}
	m := githubAutoMerger{gh: newMergeFallbackClient(t, fg)}
	const head = "0123456789abcdef0123456789abcdef01234567"
	if err := m.MergePullRequestAtHead(context.Background(), mergeFallbackRun(), head); err != nil {
		t.Fatalf("MergePullRequestAtHead: %v", err)
	}
	if fg.graphqlHits != 0 {
		t.Errorf("/graphql hits = %d, want 0 (pinned merge must never enable auto-merge)", fg.graphqlHits)
	}
	if fg.mergeHits != 1 {
		t.Fatalf("REST merge PUTs = %d, want 1", fg.mergeHits)
	}
	var body map[string]string
	if err := json.Unmarshal(fg.mergeBody, &body); err != nil {
		t.Fatalf("decode merge body %q: %v", fg.mergeBody, err)
	}
	if body["sha"] != head || body["merge_method"] != "squash" {
		t.Errorf("merge body = %v, want sha=%s merge_method=squash", body, head)
	}
}

// TestGithubAutoMerger_MergePullRequestAtHead_HeadMoved409IsMergeConflict: a
// PUT answering 409 (head does not match sha) surfaces forge.ErrMergeConflict,
// the sentinel merge-on-pass re-advances on, with no auto-merge fallback.
func TestGithubAutoMerger_MergePullRequestAtHead_HeadMoved409IsMergeConflict(t *testing.T) {
	fg := &mergeFallbackGitHub{mergeStatus: http.StatusConflict}
	m := githubAutoMerger{gh: newMergeFallbackClient(t, fg)}
	err := m.MergePullRequestAtHead(context.Background(), mergeFallbackRun(), "abc")
	if !errors.Is(err, forge.ErrMergeConflict) {
		t.Fatalf("err = %v, want forge.ErrMergeConflict", err)
	}
	if fg.graphqlHits != 0 {
		t.Errorf("/graphql hits = %d, want 0", fg.graphqlHits)
	}
}

// TestGithubAutoMerger_MergePullRequestAtHead_FailsClosed: the pinned leaf
// shares MergePullRequest's pre-HTTP refusals (no installation id, no / bad PR
// url) and refuses an empty head, all with zero requests served.
func TestGithubAutoMerger_MergePullRequestAtHead_FailsClosed(t *testing.T) {
	fg := &mergeFallbackGitHub{}
	m := githubAutoMerger{gh: newMergeFallbackClient(t, fg)}
	inst := int64(42)
	prURL := "https://github.com/x/y/pull/7"
	bad := "not-a-url"
	cases := []struct {
		name string
		run  *runpkg.Run
		head string
	}{
		{"no installation id", &runpkg.Run{ID: uuid.New(), PullRequestURL: &prURL}, "abc"},
		{"no pull request url", &runpkg.Run{ID: uuid.New(), InstallationID: &inst}, "abc"},
		{"unparseable pull request url", &runpkg.Run{ID: uuid.New(), InstallationID: &inst, PullRequestURL: &bad}, "abc"},
		{"empty head", mergeFallbackRun(), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := m.MergePullRequestAtHead(context.Background(), tc.run, tc.head); err == nil {
				t.Fatalf("MergePullRequestAtHead(%s) = nil, want an error", tc.name)
			}
		})
	}
	if fg.mergeHits != 0 || fg.graphqlHits != 0 {
		t.Errorf("requests served merge=%d graphql=%d, want 0/0", fg.mergeHits, fg.graphqlHits)
	}
}

// mmWireGitHub is the E93.2 / #4658 cross-boundary GitHub stand-in: it records
// the GraphQL auto-merge enable's `method` variable, the REST merge PUT's
// merge_method + sha, and answers the repository merge-settings query
// (mergeCommitAllowed / squashMergeAllowed / rebaseMergeAllowed) separately
// from the enable mutation.
type mmWireGitHub struct {
	mu            sync.Mutex
	enableBody    string
	settingsBody  string
	mergeStatus   int
	enableMethods []any
	settingsHits  int
	restMethods   []string
	restSHAs      []string
}

func newMMWireClient(t *testing.T, fg *mmWireGitHub) *githubclient.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls/{number}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"number":7,"node_id":"PR_node","state":"open","head":{"sha":"abc"}}`)
	})
	mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, r *http.Request) {
		fg.mu.Lock()
		defer fg.mu.Unlock()
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "mergeCommitAllowed") {
			fg.settingsHits++
			_, _ = io.WriteString(w, fg.settingsBody)
			return
		}
		fg.enableMethods = append(fg.enableMethods, req.Variables["method"])
		_, _ = io.WriteString(w, fg.enableBody)
	})
	mux.HandleFunc("PUT /repos/{owner}/{repo}/pulls/{number}/merge", func(w http.ResponseWriter, r *http.Request) {
		fg.mu.Lock()
		defer fg.mu.Unlock()
		var body map[string]string
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		fg.restMethods = append(fg.restMethods, body["merge_method"])
		fg.restSHAs = append(fg.restSHAs, body["sha"])
		st := fg.mergeStatus
		if st == 0 {
			st = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		_, _ = io.WriteString(w, `{"merged":true,"sha":"deadbeef"}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &githubclient.Client{BaseURL: srv.URL, WebBaseURL: githubWebBaseURL, Tokens: fakeTokenProvider{}, HTTP: &http.Client{Timeout: 5 * time.Second}}
}

// mmWireSpec is a minimal non-Fishhawk workflow-v2 admission spec; decl, when
// non-empty, is appended as the top-level merge_method declaration.
func mmWireSpec(decl string) []byte {
	doc := `version: "2"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        produces:
          - artifact: plan
            schema: standard_v1
      - id: implement
        type: implement
        executor:
          agent: claude-code
        produces:
          - artifact: pull_request
`
	if decl != "" {
		doc += "merge_method: " + decl + "\n"
	}
	return []byte(doc)
}

func mmWireRun(specBytes []byte) *runpkg.Run {
	inst := int64(42)
	pr := "https://github.com/acme/widgets/pull/7"
	return &runpkg.Run{ID: uuid.New(), Repo: "acme/widgets", InstallationID: &inst, PullRequestURL: &pr, WorkflowSpec: specBytes}
}

const (
	mmEnableOK         = `{"data":{"enablePullRequestAutoMerge":{"pullRequest":{"number":7,"state":"OPEN"}}}}`
	mmEnableCleanState = `{"errors":[{"message":"Pull request is in clean status","type":"UNPROCESSABLE"}]}`
)

// TestForgeMerger_MergeMethodCrossBoundary is the E93.2 / #4658 CROSS-BOUNDARY
// test: a run row's cached admission spec (run.WorkflowSpec) flows through
// newForgeMerger -> server.ForgeMerger -> githubAutoMerger -> a REAL
// githubclient -> the wire. A `merge_method: merge` declaration sends GraphQL
// mergeMethod MERGE, a clean-status rejection falls back to REST merge_method
// `merge`, and the pinned merge sends REST merge_method `merge` + sha; with no
// declaration every arm sends SQUASH / `squash`, byte-identical to before.
func TestForgeMerger_MergeMethodCrossBoundary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		spec     []byte
		wantGQL  string
		wantREST string
	}{
		{"declared merge", mmWireSpec("merge"), "MERGE", "merge"},
		{"declared rebase", mmWireSpec("rebase"), "REBASE", "rebase"},
		{"no declaration", mmWireSpec(""), "SQUASH", "squash"},
		{"no cached spec", nil, "SQUASH", "squash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("auto-merge enable", func(t *testing.T) {
				fg := &mmWireGitHub{enableBody: mmEnableOK}
				m := newForgeMerger(newMMWireClient(t, fg))
				if err := m.MergePullRequest(context.Background(), mmWireRun(tc.spec), ""); err != nil {
					t.Fatalf("MergePullRequest: %v", err)
				}
				if len(fg.enableMethods) != 1 || fg.enableMethods[0] != tc.wantGQL {
					t.Errorf("GraphQL mergeMethod = %v, want [%s]", fg.enableMethods, tc.wantGQL)
				}
				if len(fg.restMethods) != 0 {
					t.Errorf("REST merges = %v, want none", fg.restMethods)
				}
			})
			t.Run("clean-status REST fallback", func(t *testing.T) {
				fg := &mmWireGitHub{enableBody: mmEnableCleanState}
				m := newForgeMerger(newMMWireClient(t, fg))
				if err := m.MergePullRequest(context.Background(), mmWireRun(tc.spec), ""); err != nil {
					t.Fatalf("MergePullRequest: %v", err)
				}
				if len(fg.restMethods) != 1 || fg.restMethods[0] != tc.wantREST {
					t.Errorf("REST merge_method = %v, want [%s]", fg.restMethods, tc.wantREST)
				}
			})
			t.Run("pinned REST merge", func(t *testing.T) {
				fg := &mmWireGitHub{enableBody: mmEnableOK}
				pinned, ok := newForgeMerger(newMMWireClient(t, fg)).(server.HeadPinnedMerger)
				if !ok {
					t.Fatal("newForgeMerger does not implement server.HeadPinnedMerger")
				}
				if err := pinned.MergePullRequestAtHead(context.Background(), mmWireRun(tc.spec), "abc"); err != nil {
					t.Fatalf("MergePullRequestAtHead: %v", err)
				}
				if len(fg.restMethods) != 1 || fg.restMethods[0] != tc.wantREST || fg.restSHAs[0] != "abc" {
					t.Errorf("REST merge = %v sha %v, want [%s] sha abc", fg.restMethods, fg.restSHAs, tc.wantREST)
				}
				if len(fg.enableMethods) != 0 {
					t.Errorf("GraphQL enables = %v, want none on the pinned path", fg.enableMethods)
				}
			})
		})
	}
}

// TestForgeMerger_MergeMethodAttributionCrossBoundary: a REST 405 plus a
// repository settings read answering mergeCommitAllowed:false attributes the
// refusal as ErrMergeMethodNotAllowed while keeping ErrPullRequestNotMergeable;
// a settings read answering ALLOWED leaves the plain refusal unchanged.
func TestForgeMerger_MergeMethodAttributionCrossBoundary(t *testing.T) {
	t.Run("disallowed", func(t *testing.T) {
		fg := &mmWireGitHub{
			mergeStatus:  http.StatusMethodNotAllowed,
			settingsBody: `{"data":{"repository":{"mergeCommitAllowed":false,"squashMergeAllowed":true,"rebaseMergeAllowed":true}}}`,
		}
		pinned := newForgeMerger(newMMWireClient(t, fg)).(server.HeadPinnedMerger)
		err := pinned.MergePullRequestAtHead(context.Background(), mmWireRun(mmWireSpec("merge")), "abc")
		if !errors.Is(err, forge.ErrMergeMethodNotAllowed) {
			t.Errorf("err = %v, want errors.Is ErrMergeMethodNotAllowed", err)
		}
		if !errors.Is(err, forge.ErrPullRequestNotMergeable) {
			t.Errorf("err = %v, want errors.Is ErrPullRequestNotMergeable (original sentinel kept)", err)
		}
		var ref *server.MergeMethodRefusalError
		if !errors.As(err, &ref) {
			t.Fatalf("err = %v, want a *server.MergeMethodRefusalError", err)
		}
		if ref.Method != "merge" || ref.Source != server.MergeMethodSourceDeclared || ref.Reason != server.MergeMethodRefusalForgeDisallows {
			t.Errorf("refusal = %+v, want merge/declared/forge_disallows", ref)
		}
		if want := []string{"squash", "rebase"}; strings.Join(ref.Allowed, ",") != strings.Join(want, ",") {
			t.Errorf("Allowed = %v, want %v", ref.Allowed, want)
		}
		if fg.settingsHits != 1 {
			t.Errorf("settings reads = %d, want 1", fg.settingsHits)
		}
	})
	t.Run("allowed", func(t *testing.T) {
		fg := &mmWireGitHub{
			mergeStatus:  http.StatusMethodNotAllowed,
			settingsBody: `{"data":{"repository":{"mergeCommitAllowed":true,"squashMergeAllowed":true,"rebaseMergeAllowed":true}}}`,
		}
		pinned := newForgeMerger(newMMWireClient(t, fg)).(server.HeadPinnedMerger)
		err := pinned.MergePullRequestAtHead(context.Background(), mmWireRun(mmWireSpec("merge")), "abc")
		if !errors.Is(err, forge.ErrPullRequestNotMergeable) || errors.Is(err, forge.ErrMergeMethodNotAllowed) {
			t.Errorf("err = %v, want the plain not-mergeable refusal (method allowed)", err)
		}
		if fg.settingsHits != 1 {
			t.Errorf("settings reads = %d, want 1", fg.settingsHits)
		}
	})
}

// TestGithubAutoMerger_UnparseableSpecFailsClosed: the leaf resolves the
// method itself and refuses an unparseable admission spec with zero requests.
func TestGithubAutoMerger_UnparseableSpecFailsClosed(t *testing.T) {
	fg := &mmWireGitHub{enableBody: mmEnableOK}
	m := githubAutoMerger{gh: newMMWireClient(t, fg)}
	r := mmWireRun([]byte("version: [\n"))
	if err := m.MergePullRequest(context.Background(), r, ""); !errors.Is(err, server.ErrMergeMethodUndeterminable) {
		t.Errorf("MergePullRequest err = %v, want ErrMergeMethodUndeterminable", err)
	}
	if err := m.MergePullRequestAtHead(context.Background(), r, "abc"); !errors.Is(err, server.ErrMergeMethodUndeterminable) {
		t.Errorf("MergePullRequestAtHead err = %v, want ErrMergeMethodUndeterminable", err)
	}
	if len(fg.enableMethods)+len(fg.restMethods)+fg.settingsHits != 0 {
		t.Errorf("requests served, want none")
	}
}

// TestGithubAutoMerger_AllowedMergeMethods: the leaf's settings read fails
// before any HTTP call on a missing installation id and otherwise reads the
// repository's settings through githubclient.
func TestGithubAutoMerger_AllowedMergeMethods(t *testing.T) {
	fg := &mmWireGitHub{settingsBody: `{"data":{"repository":{"mergeCommitAllowed":true,"squashMergeAllowed":false,"rebaseMergeAllowed":true}}}`}
	m := githubAutoMerger{gh: newMMWireClient(t, fg)}
	got, err := m.AllowedMergeMethods(context.Background(), mmWireRun(nil))
	if err != nil {
		t.Fatalf("AllowedMergeMethods: %v", err)
	}
	if got != (forge.AllowedMergeMethods{Merge: true, Rebase: true}) {
		t.Errorf("got %+v", got)
	}
	noInst := mmWireRun(nil)
	noInst.InstallationID = nil
	if _, err := m.AllowedMergeMethods(context.Background(), noInst); err == nil {
		t.Error("no installation id: err = nil")
	}
	if fg.settingsHits != 1 {
		t.Errorf("settings reads = %d, want 1", fg.settingsHits)
	}
}

// TestValidateAutoStartRunnerKind pins the --auto-start-runner-kind accepted
// set (#4525): github_actions and local only. gitlab_ci is refused because the
// GitHub webhook intake cannot fire a GitLab pipeline.
func TestValidateAutoStartRunnerKind(t *testing.T) {
	for _, ok := range []string{runpkg.RunnerKindGitHubActions, runpkg.RunnerKindLocal} {
		if err := validateAutoStartRunnerKind(ok); err != nil {
			t.Errorf("validateAutoStartRunnerKind(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"bogus", runpkg.RunnerKindGitLabCI, "", "Local"} {
		err := validateAutoStartRunnerKind(bad)
		if err == nil {
			t.Errorf("validateAutoStartRunnerKind(%q) = nil, want a refusal", bad)
			continue
		}
		if !strings.Contains(err.Error(), "github_actions, local") {
			t.Errorf("refusal %q must name the accepted set", err)
		}
	}
}

// TestRunServe_AutoStartRunnerKindFailsStartup binds validateAutoStartRunnerKind
// to the REAL runServe flag set. Like TestRunServe_SchedulerFlagsFailStartup,
// every invocation carries an invalid --operator-min-permission backstop, so a
// deleted check exits on THAT line (and the assertion goes RED) instead of
// booting a server, and the exit is pre-database either way.
func TestRunServe_AutoStartRunnerKindFailsStartup(t *testing.T) {
	run := func(args ...string) string {
		var sink bytes.Buffer
		if code := runServe(args, &sink); code == 0 {
			t.Fatalf("runServe(%v) = 0, want non-zero; output: %s", args, sink.String())
		}
		return sink.String()
	}
	for _, bad := range []string{"bogus", runpkg.RunnerKindGitLabCI} {
		if out := run("--auto-start-runner-kind", bad, "--operator-min-permission", "not-a-permission"); !strings.Contains(out, "invalid --auto-start-runner-kind") {
			t.Errorf("--auto-start-runner-kind %s must fail startup naming the flag; output: %s", bad, out)
		}
	}
	valid := run("--auto-start-runner-kind", "local", "--operator-min-permission", "not-a-permission")
	if strings.Contains(valid, "invalid --auto-start-runner-kind") || strings.Contains(valid, "not defined") {
		t.Errorf("a valid --auto-start-runner-kind was refused; output: %s", valid)
	}
}

// TestCampaignRunStarter_StampsAutoDispatch pins the ADR-104 Q3 starter stamp
// (E88.2 / #4526): the campaign driver marks EVERY run it starts with
// auto_dispatch, for a local campaign and a github_actions one alike, and for
// an expedited item too. Deleting the stamp in startParams turns every row RED.
func TestCampaignRunStarter_StampsAutoDispatch(t *testing.T) {
	const dir = "/work/checkout"
	item := &campaign.Item{IssueRef: "issue:10"}
	hot := &campaign.Item{IssueRef: "issue:42", Expedite: &campaign.Expedite{Kind: campaign.ExpediteKindHotfix, Workflow: "hotfix_change"}}
	cases := []struct {
		name    string
		starter campaignRunStarter
		c       *campaign.Campaign
		item    *campaign.Item
		kind    string
	}{
		{"local campaign", campaignRunStarter{workflowID: "feature_change", workflowRef: "main"},
			&campaign.Campaign{Repo: "kuhlman-labs/fishhawk", RunnerKind: runpkg.RunnerKindLocal, WorkingDir: dir}, item, runpkg.RunnerKindLocal},
		{"github_actions campaign", campaignRunStarter{workflowID: "feature_change", workflowRef: "main"},
			&campaign.Campaign{Repo: "kuhlman-labs/fishhawk"}, item, ""},
		{"expedited item", campaignRunStarter{workflowID: "feature_change", workflowRef: "main", runnerKind: runpkg.RunnerKindLocal},
			&campaign.Campaign{Repo: "kuhlman-labs/fishhawk", WorkingDir: dir}, hot, runpkg.RunnerKindLocal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if r := tc.starter.startRefusal(tc.c); r != nil {
				t.Fatalf("campaign refused: %+v", r)
			}
			got := tc.starter.startParams(tc.item, tc.c)
			if !got.AutoDispatch {
				t.Errorf("startParams AutoDispatch = false, want true (the campaign driver is the auto_dispatch starter); params %+v", got)
			}
			if got.RunnerKind != tc.kind {
				t.Errorf("startParams RunnerKind = %q, want %q", got.RunnerKind, tc.kind)
			}
		})
	}
}

// TestCampaignRunStarter_AutoStartKind pins the serve adapter's mapping of
// server.ResolveCampaignAutoStart onto the run-start params (#4525).
func TestCampaignRunStarter_AutoStartKind(t *testing.T) {
	item := &campaign.Item{IssueRef: "issue:10"}
	const dir = "/work/checkout"

	// Default deployment, unrecorded bound campaign: params byte-identical to
	// the pre-#4525 starter (no RunnerKind, no WorkingDir) apart from the
	// ADR-104 Q3 AutoDispatch stamp every driver start carries (#4526).
	def := campaignRunStarter{workflowID: "feature_change", workflowRef: "main"}
	bound := &campaign.Campaign{Repo: "kuhlman-labs/fishhawk", WorkingDir: dir}
	if got, want := def.startParams(item, bound), (server.StartRunForCampaignIssueParams{Repo: bound.Repo, IssueRef: "issue:10", WorkflowID: "feature_change", WorkflowRef: "main", AutoDispatch: true}); got != want {
		t.Errorf("default params = %+v, want %+v", got, want)
	}
	if r := def.startRefusal(bound); r != nil {
		t.Errorf("default bound campaign refused: %+v", r)
	}

	// --auto-start-runner-kind local + bound: a local run inheriting the binding.
	local := campaignRunStarter{workflowID: "feature_change", workflowRef: "main", runnerKind: runpkg.RunnerKindLocal}
	if got := local.startParams(item, bound); got.RunnerKind != runpkg.RunnerKindLocal || got.WorkingDir != dir {
		t.Errorf("local bound params = %+v, want RunnerKind local + WorkingDir %s", got, dir)
	}

	// A recorded gitlab_ci passes through, as handleStartCampaignItemRun
	// accepts it (approval condition C2), unbound.
	gl := &campaign.Campaign{Repo: "kuhlman-labs/fishhawk", RunnerKind: runpkg.RunnerKindGitLabCI, WorkingDir: dir}
	if got := def.startParams(item, gl); got.RunnerKind != runpkg.RunnerKindGitLabCI || got.WorkingDir != "" {
		t.Errorf("recorded gitlab_ci params = %+v, want RunnerKind gitlab_ci and no WorkingDir", got)
	}
	if r := def.startRefusal(gl); r != nil {
		t.Errorf("recorded gitlab_ci refused: %+v", r)
	}

	// --auto-start-runner-kind local + unbound: StartCampaignRun refuses BEFORE
	// any forge call (srv is nil here, so reaching it would panic).
	unbound := &campaign.Campaign{Repo: "kuhlman-labs/fishhawk"}
	runRow, err := local.StartCampaignRun(context.Background(), item, unbound)
	var refusal *campaigndriver.StartRefusal
	if runRow != nil || !errors.As(err, &refusal) {
		t.Fatalf("StartCampaignRun(local, unbound) = %v, %v; want a *campaigndriver.StartRefusal", runRow, err)
	}
	if refusal.Reason != server.CampaignAutoStartRefusalWorkingDirUnbound || refusal.RunnerKind != runpkg.RunnerKindLocal ||
		refusal.RunnerKindSource != server.CampaignAutoStartSourceFlag || refusal.Detail == "" {
		t.Errorf("refusal = %+v, want working_dir_unbound / local / auto_start_flag with a detail", refusal)
	}
}

// TestCampaignAutoStartStatusKind pins the Config.CampaignAutoStartRunnerKind
// gating (#4525): the kind only when the campaign driver starts.
func TestCampaignAutoStartStatusKind(t *testing.T) {
	wired := server.Config{
		CampaignRepo: campaign.BaseFake{},
		RunRepo:      runpkg.BaseFake{},
		AuditRepo:    audit.BaseFake{},
		GitHub:       &githubclient.Client{},
	}
	unwired := wired
	unwired.GitHub = nil
	for _, tc := range []struct {
		name    string
		enabled bool
		cfg     server.Config
		kind    string
		want    string
	}{
		{"driver starts, local", true, wired, runpkg.RunnerKindLocal, runpkg.RunnerKindLocal},
		{"driver starts, default", true, wired, runpkg.RunnerKindGitHubActions, runpkg.RunnerKindGitHubActions},
		{"driver flag off", false, wired, runpkg.RunnerKindLocal, ""},
		{"driver skipped (no GitHub)", true, unwired, runpkg.RunnerKindLocal, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, _ := campaignDriverStartDecision(tc.enabled, tc.cfg)
			if got := campaignAutoStartStatusKind(start, tc.kind); got != tc.want {
				t.Errorf("campaignAutoStartStatusKind = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestServeGo_AutoStartRunnerKindWiring walks the PARSED runServe body
// (#4525): the webhook.Dispatcher literal must set RunnerKind from
// *autoStartRunnerKind, newCampaignDriver must receive it, and
// cfg.CampaignAutoStartRunnerKind must be assigned through
// campaignAutoStartStatusKind. Without them the flag is accepted but inert,
// which no unit test over the helpers can see.
func TestServeGo_AutoStartRunnerKindWiring(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "serve.go", nil, 0)
	if err != nil {
		t.Fatalf("parse serve.go: %v", err)
	}
	var fn *ast.FuncDecl
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "runServe" {
			fn = fd
			break
		}
	}
	if fn == nil || fn.Body == nil {
		t.Fatal("serve.go has no runServe function body to inspect")
	}
	isFlagDeref := func(e ast.Expr) bool {
		star, ok := e.(*ast.StarExpr)
		if !ok {
			return false
		}
		id, ok := star.X.(*ast.Ident)
		return ok && id.Name == "autoStartRunnerKind"
	}
	var dispatcherWired, driverWired, statusWired bool
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CompositeLit:
			sel, ok := x.Type.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Dispatcher" {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "webhook" {
				return true
			}
			for _, el := range x.Elts {
				kv, ok := el.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "RunnerKind" && isFlagDeref(kv.Value) {
					dispatcherWired = true
				}
			}
		case *ast.CallExpr:
			if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "newCampaignDriver" && len(x.Args) > 0 && isFlagDeref(x.Args[len(x.Args)-1]) {
				driverWired = true
			}
		case *ast.AssignStmt:
			if len(x.Lhs) != 1 || len(x.Rhs) != 1 {
				return true
			}
			lhs, ok := x.Lhs[0].(*ast.SelectorExpr)
			if !ok || lhs.Sel.Name != "CampaignAutoStartRunnerKind" {
				return true
			}
			call, ok := x.Rhs[0].(*ast.CallExpr)
			if !ok || len(call.Args) != 2 || !isFlagDeref(call.Args[1]) {
				return true
			}
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "campaignAutoStartStatusKind" {
				statusWired = true
			}
		}
		return true
	})
	if !dispatcherWired {
		t.Error("runServe's webhook.Dispatcher literal does not set `RunnerKind: *autoStartRunnerKind`; webhook intake would ignore --auto-start-runner-kind")
	}
	if !driverWired {
		t.Error("runServe does not pass *autoStartRunnerKind to newCampaignDriver; the campaign driver would ignore --auto-start-runner-kind")
	}
	if !statusWired {
		t.Error("runServe does not assign cfg.CampaignAutoStartRunnerKind = campaignAutoStartStatusKind(..., *autoStartRunnerKind); the status read would never report auto_start_refusal")
	}
}

// TestServeGo_CampaignDriverWorkflowIDWiring walks the PARSED runServe body
// (#5267): cfg.CampaignDriverWorkflowID must be assigned from
// *campaignDriverWorkflowID so the advisory campaign admission screen checks
// the workflow the driver actually starts. The default deployment
// (feature_change) behaves identically without the assignment, so only this
// pin sees a deleted call site.
func TestServeGo_CampaignDriverWorkflowIDWiring(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "serve.go", nil, 0)
	if err != nil {
		t.Fatalf("parse serve.go: %v", err)
	}
	var fn *ast.FuncDecl
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "runServe" {
			fn = fd
			break
		}
	}
	if fn == nil || fn.Body == nil {
		t.Fatal("serve.go has no runServe function body to inspect")
	}
	var wired bool
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		x, ok := n.(*ast.AssignStmt)
		if !ok || len(x.Lhs) != 1 || len(x.Rhs) != 1 {
			return true
		}
		lhs, ok := x.Lhs[0].(*ast.SelectorExpr)
		if !ok || lhs.Sel.Name != "CampaignDriverWorkflowID" {
			return true
		}
		if recv, ok := lhs.X.(*ast.Ident); !ok || recv.Name != "cfg" {
			return true
		}
		star, ok := x.Rhs[0].(*ast.StarExpr)
		if !ok {
			return true
		}
		if id, ok := star.X.(*ast.Ident); ok && id.Name == "campaignDriverWorkflowID" {
			wired = true
		}
		return true
	})
	if !wired {
		t.Error("runServe does not assign cfg.CampaignDriverWorkflowID = *campaignDriverWorkflowID; the campaign admission screen would check feature_change instead of --campaign-driver-workflow-id")
	}
}

// --- TestCampaignDriver_AutoStartLocal_EndToEnd harness (#4525) ---
//
// Store approach (approval condition C5): no store-backed campaign or run
// harness exists in this package and run.BaseFake / campaign.BaseFake
// materialize nothing, so the minimal stores below are hand-written over the
// BaseFakes. The GitHub side is a real githubclient.Client pointed at an
// httptest server serving the installation and a valid workflow spec (the
// newMergeFallbackClient pattern); every other GitHub path 404s, which the
// best-effort capture/hydration seams degrade on.

// autoStartE2ECampaigns serves one running campaign and its items, with
// in-memory item start claims carrying the Postgres semantics (#5266): a
// linked item or a live claim refuses, an expired claim is replaced, a link
// consumes only its own claim, and release is claim-scoped.
type autoStartE2ECampaigns struct {
	campaign.BaseFake
	mu     sync.Mutex
	c      *campaign.Campaign
	items  []*campaign.Item
	claims map[uuid.UUID]*campaign.StartClaim
}

func (s *autoStartE2ECampaigns) itemLocked(id uuid.UUID) *campaign.Item {
	for _, it := range s.items {
		if it.ID == id {
			return it
		}
	}
	return nil
}

func (s *autoStartE2ECampaigns) ClaimCampaignItemStart(_ context.Context, p campaign.ClaimCampaignItemStartParams) (*campaign.StartClaim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it := s.itemLocked(p.ItemID)
	if it == nil {
		return nil, campaign.ErrNotFound
	}
	if it.RunID != nil {
		w := *it.RunID
		return nil, &campaign.ItemStartConflictError{ItemID: it.ID, Reason: campaign.StartConflictLinked, WinnerRunID: &w}
	}
	now := p.Clock()
	if held := s.claims[it.ID]; held != nil && held.ExpiresAt.After(now) {
		h := *held
		return nil, &campaign.ItemStartConflictError{ItemID: it.ID, Reason: campaign.StartConflictClaimed, HeldClaim: &h}
	}
	cl := &campaign.StartClaim{ItemID: it.ID, ClaimID: uuid.New(), Starter: p.Starter, ClaimedAt: now, ExpiresAt: now.Add(campaign.ItemStartClaimTTL)}
	if s.claims == nil {
		s.claims = map[uuid.UUID]*campaign.StartClaim{}
	}
	s.claims[it.ID] = cl
	out := *cl
	return &out, nil
}

func (s *autoStartE2ECampaigns) LinkClaimedCampaignItemRun(_ context.Context, p campaign.LinkClaimedCampaignItemRunParams) (*campaign.Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it := s.itemLocked(p.ItemID)
	if it == nil {
		return nil, campaign.ErrNotFound
	}
	if it.RunID != nil {
		if *it.RunID == p.RunID {
			return it, nil
		}
		w := *it.RunID
		return nil, &campaign.ItemStartConflictError{ItemID: it.ID, Reason: campaign.StartConflictLinked, WinnerRunID: &w}
	}
	if held := s.claims[it.ID]; held == nil || held.ClaimID != p.ClaimID {
		return nil, &campaign.ItemStartConflictError{ItemID: it.ID, Reason: campaign.StartConflictClaimLost}
	}
	delete(s.claims, it.ID)
	rid := p.RunID
	it.RunID = &rid
	return it, nil
}

func (s *autoStartE2ECampaigns) ReleaseCampaignItemStart(_ context.Context, itemID, claimID uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.claims[itemID]; c != nil && c.ClaimID == claimID {
		delete(s.claims, itemID)
	}
	return nil
}

func (s *autoStartE2ECampaigns) ListCampaigns(context.Context, campaign.ListCampaignsFilter) ([]*campaign.Campaign, error) {
	return []*campaign.Campaign{s.c}, nil
}

func (s *autoStartE2ECampaigns) ListCampaignItemsForCampaign(context.Context, uuid.UUID) ([]*campaign.Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.items, nil
}

func (s *autoStartE2ECampaigns) SetCampaignItemRun(_ context.Context, id uuid.UUID, runID *uuid.UUID) (*campaign.Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it.ID == id {
			it.RunID = runID
			return it, nil
		}
	}
	return nil, campaign.ErrNotFound
}

func (s *autoStartE2ECampaigns) TransitionCampaignItem(_ context.Context, id uuid.UUID, to campaign.ItemState) (*campaign.Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it.ID == id {
			it.State = to
			return it, nil
		}
	}
	return nil, campaign.ErrNotFound
}

func (s *autoStartE2ECampaigns) TransitionCampaign(_ context.Context, _ uuid.UUID, to campaign.State) (*campaign.Campaign, error) {
	s.c.State = to
	return s.c, nil
}

// autoStartE2ERuns materializes the runs and stages CreateRunForTrigger mints.
type autoStartE2ERuns struct {
	runpkg.BaseFake
	mu   sync.Mutex
	runs []*runpkg.Run
}

func (s *autoStartE2ERuns) CreateRun(_ context.Context, p runpkg.CreateRunParams) (*runpkg.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := &runpkg.Run{
		ID: uuid.New(), Repo: p.Repo, WorkflowID: p.WorkflowID, TriggerSource: p.TriggerSource,
		TriggerRef: p.TriggerRef, RunnerKind: p.RunnerKind, WorkingDir: p.WorkingDir,
		InstallationID: p.InstallationID, State: runpkg.StatePending,
	}
	s.runs = append(s.runs, r)
	return r, nil
}

func (s *autoStartE2ERuns) CreateStage(_ context.Context, p runpkg.CreateStageParams) (*runpkg.Stage, error) {
	return &runpkg.Stage{ID: uuid.New(), RunID: p.RunID, Sequence: p.Sequence, Type: p.Type, State: runpkg.StageStatePending}, nil
}

func (s *autoStartE2ERuns) GetRun(_ context.Context, id uuid.UUID) (*runpkg.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.runs {
		if r.ID == id {
			return r, nil
		}
	}
	return nil, runpkg.ErrNotFound
}

// autoStartE2EAudit records the driver's global-chain appends with payloads.
type autoStartE2EAudit struct {
	audit.BaseFake
	mu      sync.Mutex
	entries []audit.GlobalChainAppendParams
}

func (a *autoStartE2EAudit) AppendGlobalChained(_ context.Context, p audit.GlobalChainAppendParams) (*audit.Entry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, p)
	return &audit.Entry{}, nil
}

func (a *autoStartE2EAudit) byCategory(category string) []audit.GlobalChainAppendParams {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []audit.GlobalChainAppendParams
	for _, e := range a.entries {
		if e.Category == category {
			out = append(out, e)
		}
	}
	return out
}

const autoStartE2ESpec = `version: "0.3"
roles:
  tech_lead:
    members: ["@kuhlman-labs"]
workflows:
  feature_change:
    description: Test workflow
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        gates:
          - type: approval
            approvers:
              any_of: [tech_lead]
            sla: 4_business_hours
`

func newAutoStartE2EGitHub(t *testing.T) *githubclient.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/kuhlman-labs/fishhawk/installation":
			_, _ = io.WriteString(w, `{"id":42}`)
		case "/repos/kuhlman-labs/fishhawk/contents/.fishhawk/workflows.yaml":
			body, _ := json.Marshal(map[string]string{
				"type": "file", "path": ".fishhawk/workflows.yaml", "sha": "specsha",
				"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(autoStartE2ESpec)),
			})
			_, _ = w.Write(body)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"Not Found"}`)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &githubclient.Client{
		BaseURL: srv.URL,
		Tokens:  fakeTokenProvider{},
		HTTP:    &http.Client{Timeout: 5 * time.Second},
		AppJWT:  func() (string, error) { return "jwt", nil },
	}
}

// TestCampaignDriver_AutoStartLocal_EndToEnd crosses the whole #4525 campaign
// path: the flag value -> newCampaignDriver -> campaignRunStarter ->
// campaigndriver.Ticker.Tick -> server.StartRunForCampaignIssue ->
// CreateRunForTrigger -> the minted run row. The default-flag rows pin
// approval condition C2: a recorded runner_kind wins under the default flag.
func TestCampaignDriver_AutoStartLocal_EndToEnd(t *testing.T) {
	const dir = "/work/checkout"
	for _, tc := range []struct {
		name         string
		flagKind     string
		recordedKind string
		workingDir   string
		wantKind     string // minted run's RunnerKind ("" = repo-layer default); ignored on refusal
		wantDir      string
		wantRefusal  string
	}{
		{name: "flag local, bound", flagKind: runpkg.RunnerKindLocal, workingDir: dir, wantKind: runpkg.RunnerKindLocal, wantDir: dir},
		{name: "flag local, unbound", flagKind: runpkg.RunnerKindLocal, wantRefusal: server.CampaignAutoStartRefusalWorkingDirUnbound},
		{name: "default flag, recorded local, bound", flagKind: "", recordedKind: runpkg.RunnerKindLocal, workingDir: dir, wantKind: runpkg.RunnerKindLocal, wantDir: dir},
		{name: "default flag, recorded local, unbound", flagKind: "", recordedKind: runpkg.RunnerKindLocal, wantRefusal: server.CampaignAutoStartRefusalWorkingDirUnbound},
		{name: "default flag, unrecorded, bound (no inference)", flagKind: runpkg.RunnerKindGitHubActions, workingDir: dir, wantKind: "", wantDir: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &campaign.Campaign{
				ID: uuid.New(), Repo: "kuhlman-labs/fishhawk", State: campaign.StateRunning,
				RunnerKind: tc.recordedKind, WorkingDir: tc.workingDir,
			}
			camps := &autoStartE2ECampaigns{c: c, items: []*campaign.Item{
				{ID: uuid.New(), CampaignID: c.ID, IssueRef: "issue:10", State: campaign.ItemStatePending},
			}}
			runs := &autoStartE2ERuns{}
			au := &autoStartE2EAudit{}
			cfg := server.Config{
				Addr:         "127.0.0.1:0",
				CampaignRepo: camps,
				RunRepo:      runs,
				AuditRepo:    au,
				GitHub:       newAutoStartE2EGitHub(t),
			}
			if start, reason := campaignDriverStartDecision(true, cfg); !start {
				t.Fatalf("campaign driver would not start: %s", reason)
			}
			srv := server.New(cfg)
			tk := newCampaignDriver(cfg, srv, slog.Default(), nil, time.Minute, "feature_change", "", tc.flagKind)
			tk.Tick(context.Background())

			refused := au.byCategory("campaign_auto_start_refused")
			if tc.wantRefusal != "" {
				if len(runs.runs) != 0 {
					t.Fatalf("minted %d runs, want 0 for a refused campaign", len(runs.runs))
				}
				if len(refused) != 1 {
					t.Fatalf("campaign_auto_start_refused entries = %d, want 1", len(refused))
				}
				var payload map[string]any
				if err := json.Unmarshal(refused[0].Payload, &payload); err != nil {
					t.Fatalf("decode refusal payload: %v", err)
				}
				if payload["reason"] != tc.wantRefusal || payload["runner_kind"] != runpkg.RunnerKindLocal {
					t.Errorf("refusal payload = %v, want reason %s, runner_kind local", payload, tc.wantRefusal)
				}
				if camps.items[0].RunID != nil || camps.items[0].State != campaign.ItemStatePending {
					t.Errorf("refused item was touched: %+v", camps.items[0])
				}
				return
			}
			if len(refused) != 0 {
				t.Fatalf("unexpected campaign_auto_start_refused entries: %d", len(refused))
			}
			if len(runs.runs) != 1 {
				t.Fatalf("minted %d runs, want exactly 1", len(runs.runs))
			}
			got := runs.runs[0]
			if got.RunnerKind != tc.wantKind || got.WorkingDir != tc.wantDir {
				t.Errorf("minted run RunnerKind=%q WorkingDir=%q, want %q / %q", got.RunnerKind, got.WorkingDir, tc.wantKind, tc.wantDir)
			}
			if camps.items[0].RunID == nil || *camps.items[0].RunID != got.ID {
				t.Errorf("item not linked to the minted run: %+v", camps.items[0])
			}
		})
	}
}

// cancellableE2ERuns adds a TransitionRun (the cancel path) and an optional
// stage-creation failure to autoStartE2ERuns.
type cancellableE2ERuns struct {
	*autoStartE2ERuns
	createStageErr error
}

func (s *cancellableE2ERuns) TransitionRun(_ context.Context, id uuid.UUID, to runpkg.State) (*runpkg.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.runs {
		if r.ID == id {
			r.State = to
			return r, nil
		}
	}
	return nil, runpkg.ErrNotFound
}

func (s *cancellableE2ERuns) CreateStage(ctx context.Context, p runpkg.CreateStageParams) (*runpkg.Stage, error) {
	if s.createStageErr != nil {
		return nil, s.createStageErr
	}
	return s.autoStartE2ERuns.CreateStage(ctx, p)
}

// TestCampaignRunStarter_CancelCampaignRun_CancelsThroughServer (#5266): the
// adapter's RunCanceller seam reaches server.CancelCampaignRun, so a run the
// driver abandons reads back cancelled.
func TestCampaignRunStarter_CancelCampaignRun_CancelsThroughServer(t *testing.T) {
	runs := &cancellableE2ERuns{autoStartE2ERuns: &autoStartE2ERuns{}}
	r := &runpkg.Run{ID: uuid.New(), State: runpkg.StatePending}
	runs.runs = append(runs.runs, r)
	srv := server.New(server.Config{Addr: "127.0.0.1:0", RunRepo: runs})
	var canceller campaigndriver.RunCanceller = campaignRunStarter{srv: srv}

	if err := canceller.CancelCampaignRun(context.Background(), r.ID); err != nil {
		t.Fatalf("CancelCampaignRun: %v", err)
	}
	if r.State != runpkg.StateCancelled {
		t.Fatalf("run state = %s, want cancelled", r.State)
	}
}

// TestCampaignRunStarter_StartIncomplete_MapsToDriverType (#5266): a start
// whose run committed but whose stages failed surfaces to the driver as
// *campaigndriver.StartIncompleteError naming the committed run.
func TestCampaignRunStarter_StartIncomplete_MapsToDriverType(t *testing.T) {
	runs := &cancellableE2ERuns{autoStartE2ERuns: &autoStartE2ERuns{}, createStageErr: errors.New("stage insert boom")}
	srv := server.New(server.Config{Addr: "127.0.0.1:0", RunRepo: runs, AuditRepo: &autoStartE2EAudit{}, GitHub: newAutoStartE2EGitHub(t)})
	a := campaignRunStarter{srv: srv, workflowID: "feature_change", runnerKind: runpkg.RunnerKindLocal}
	c := &campaign.Campaign{ID: uuid.New(), Repo: "kuhlman-labs/fishhawk", State: campaign.StateRunning, WorkingDir: "/work/checkout"}
	it := &campaign.Item{ID: uuid.New(), CampaignID: c.ID, IssueRef: "issue:10", State: campaign.ItemStatePending}

	_, err := a.StartCampaignRun(context.Background(), it, c)

	var incomplete *campaigndriver.StartIncompleteError
	if !errors.As(err, &incomplete) {
		t.Fatalf("StartCampaignRun error = %v (%T), want *campaigndriver.StartIncompleteError", err, err)
	}
	if len(runs.runs) != 1 || incomplete.RunID != runs.runs[0].ID {
		t.Fatalf("incomplete.RunID = %s, runs = %d, want the one committed run", incomplete.RunID, len(runs.runs))
	}
}

// TestMCPRouteServerConfig_SetsRequestBearerSource pins the #5227 route
// posture: the source names the request bearer, and the host-local doctor
// rungs stay OFF with no presence seam, so the daemon's host and credential
// store are never read on a caller's behalf (condition S1).
func TestMCPRouteServerConfig_SetsRequestBearerSource(t *testing.T) {
	cfg := mcpRouteServerConfig("u", "t", "")
	if cfg.CredentialSource != "mcp_route_request_bearer" {
		t.Errorf("CredentialSource = %q, want mcp_route_request_bearer", cfg.CredentialSource)
	}
	if cfg.LocalHostRungs {
		t.Error("LocalHostRungs = true on the /mcp route, want false")
	}
	if cfg.StoredLoginPresent != nil {
		t.Error("StoredLoginPresent set on the /mcp route, want nil")
	}
}

// serveUsageEntry drives runServe -h and returns one flag's PrintDefaults
// entry (header line excluded), or fails when the flag is not registered.
func serveUsageEntry(t *testing.T, header string) string {
	t.Helper()
	var sink bytes.Buffer
	if code := runServe([]string{"-h"}, &sink); code != exitFailure {
		t.Fatalf("runServe(-h) = %d, want %d", code, exitFailure)
	}
	usage := sink.String()
	i := strings.Index(usage, header)
	if i < 0 {
		t.Fatalf("runServe usage does not register %q; got:\n%s", strings.TrimSpace(header), usage)
	}
	entry := usage[i+len(header):]
	if j := strings.Index(entry, "\n  -"); j >= 0 {
		entry = entry[:j]
	}
	return entry
}

// TestServeRegistersStallWatchFlags pins the four --stall-watch-* flags
// (#5497) on the flag set runServe itself builds: registered, typed and
// defaulted (disabled, 30m, 5m, 168h), with the enable flag's usage saying it
// is off by default and page-only.
func TestServeRegistersStallWatchFlags(t *testing.T) {
	t.Setenv("FISHHAWKD_ENABLE_STALL_WATCH", "")
	enable := serveUsageEntry(t, "  -enable-stall-watch\n")
	if strings.Contains(enable, "(default true)") {
		t.Errorf("--enable-stall-watch defaults on; entry %q", enable)
	}
	if !strings.Contains(enable, "Off by default") || !strings.Contains(enable, "never retries") {
		t.Errorf("--enable-stall-watch usage lost its off-by-default / page-only text; got %q", enable)
	}
	// ADR-152 D2 (#4832): the third condition's bound is the merge-queue
	// approval wait, not --stall-watch-threshold.
	if !strings.Contains(enable, "merge-queue approval wait") || !strings.Contains(enable, "not --stall-watch-threshold") {
		t.Errorf("--enable-stall-watch usage does not name the merge-base condition's approval-wait bound; got %q", enable)
	}
	for flagName, want := range map[string]time.Duration{
		"stall-watch-threshold": 30 * time.Minute,
		"stall-watch-interval":  5 * time.Minute,
		"stall-watch-lookback":  168 * time.Hour,
	} {
		entry := serveUsageEntry(t, "  -"+flagName+" duration\n")
		if w := "(default " + want.String() + ")"; !strings.Contains(entry, w) {
			t.Errorf("--%s entry = %q, want %s", flagName, entry, w)
		}
	}
}

// TestServe_StallWatchDegenerateConfigRefusesToBoot: with the watch enabled,
// each degenerate duration refuses to boot and names the stall watch, and
// the same durations with the watch disabled do not trip the check. The
// disabled arm needs a LATER deterministic boot refusal to stop runServe
// before it serves: a --single-tenant-provider with no account key fails the
// single-tenant bootstrap, which runs after the stall-watch pre-check.
func TestServe_StallWatchDegenerateConfigRefusesToBoot(t *testing.T) {
	t.Setenv("FISHHAWKD_ENABLE_STALL_WATCH", "")
	t.Setenv("FISHHAWKD_SINGLE_TENANT_ACCOUNT_KEY", "")
	const stallRefusal = "stall watch config pre-check refused startup"
	const laterRefusal = "single-tenant profile bootstrap failed"
	for name, args := range map[string][]string{
		"zero threshold":           {"-stall-watch-threshold", "0s"},
		"zero interval":            {"-stall-watch-interval", "0s"},
		"lookback below threshold": {"-stall-watch-threshold", "2h", "-stall-watch-lookback", "1h"},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			code := runServe(append([]string{"-enable-stall-watch"}, args...), &log)
			if code != exitFailure {
				t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log.String())
			}
			if !strings.Contains(log.String(), stallRefusal) {
				t.Errorf("refusal log did not name the stall watch pre-check; log:\n%s", log.String())
			}
		})
		t.Run(name+" disabled", func(t *testing.T) {
			var log bytes.Buffer
			code := runServe(append(append([]string{}, args...), "-single-tenant-provider", "github"), &log)
			if code != exitFailure {
				t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log.String())
			}
			if strings.Contains(log.String(), stallRefusal) {
				t.Errorf("the disabled watch's durations tripped the pre-check; log:\n%s", log.String())
			}
			if !strings.Contains(log.String(), laterRefusal) {
				t.Errorf("boot did not reach the later single-tenant refusal; log:\n%s", log.String())
			}
		})
	}
}

// TestStallWatchScanner pins the adapter both ways: stallwatch.Params map
// field for field onto server.StallScanParams (distinct durations, so a
// Threshold/Lookback swap is visible), and the server report and error map
// back onto stallwatch.Report.
func TestStallWatchScanner(t *testing.T) {
	now := time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)
	scanErr := errors.New("scan failed")
	var got server.StallScanParams
	scan := stallWatchScanner(func(_ context.Context, p server.StallScanParams) (server.StallScanReport, error) {
		got = p
		return server.StallScanReport{Scanned: 3, Paged: 2, Skipped: 1}, scanErr
	})
	rep, err := scan(context.Background(), stallwatch.Params{Threshold: 30 * time.Minute, Lookback: 168 * time.Hour, Now: now})
	if want := (server.StallScanParams{Threshold: 30 * time.Minute, Lookback: 168 * time.Hour, Now: now}); got != want {
		t.Errorf("server params = %+v, want %+v", got, want)
	}
	if want := (stallwatch.Report{Scanned: 3, Paged: 2, Skipped: 1}); rep != want {
		t.Errorf("report = %+v, want %+v", rep, want)
	}
	if !errors.Is(err, scanErr) {
		t.Errorf("err = %v, want the scan's error", err)
	}
}

// TestServeGo_StallWatchTickerWiring pins the stallwatch.Ticker literal in
// runServe (#5497): each scanner slot adapts its OWN server scan, and each
// duration field reads its own flag. A swap of either pair compiles and
// passes every behavioural test, so the parsed body is the only witness.
func TestServeGo_StallWatchTickerWiring(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "serve.go", nil, 0)
	if err != nil {
		t.Fatalf("parse serve.go: %v", err)
	}
	var fn *ast.FuncDecl
	for _, d := range file.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "runServe" {
			fn = fd
			break
		}
	}
	if fn == nil || fn.Body == nil {
		t.Fatal("serve.go has no runServe function body to inspect")
	}
	render := func(e ast.Expr) string {
		switch x := e.(type) {
		case *ast.StarExpr:
			if id, ok := x.X.(*ast.Ident); ok {
				return "*" + id.Name
			}
		case *ast.CallExpr:
			fun, ok := x.Fun.(*ast.Ident)
			if !ok || len(x.Args) != 1 {
				return ""
			}
			if sel, ok := x.Args[0].(*ast.SelectorExpr); ok {
				if recv, ok := sel.X.(*ast.Ident); ok {
					return fun.Name + "(" + recv.Name + "." + sel.Sel.Name + ")"
				}
			}
		}
		return ""
	}
	var literals []map[string]string
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		sel, ok := lit.Type.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Ticker" {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "stallwatch" {
			return true
		}
		fields := map[string]string{}
		for _, el := range lit.Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok {
				if k, ok := kv.Key.(*ast.Ident); ok {
					fields[k.Name] = render(kv.Value)
				}
			}
		}
		literals = append(literals, fields)
		return true
	})
	if len(literals) != 1 {
		t.Fatalf("runServe builds %d stallwatch.Ticker literals, want 1", len(literals))
	}
	want := map[string]string{
		"FailedStages": "stallWatchScanner(srv.ScanFailedStageStalls)",
		"Children":     "stallWatchScanner(srv.ScanUndispatchedChildStalls)",
		"MergeBase":    "stallWatchScanner(srv.ScanMergeBaseOverdue)",
		"Threshold":    "*stallWatchThreshold",
		"Lookback":     "*stallWatchLookback",
		"Interval":     "*stallWatchInterval",
	}
	for k, v := range want {
		if got := literals[0][k]; got != v {
			t.Errorf("stallwatch.Ticker.%s = %q, want %q", k, got, v)
		}
	}
}

// TestStallWatchConfigError pins the pure pre-check in both directions.
func TestStallWatchConfigError(t *testing.T) {
	if err := stallWatchConfigError(30*time.Minute, 5*time.Minute, 168*time.Hour); err != nil {
		t.Errorf("shipped defaults refused: %v", err)
	}
	for name, d := range map[string][3]time.Duration{
		"zero threshold":   {0, 5 * time.Minute, time.Hour},
		"zero interval":    {30 * time.Minute, 0, time.Hour},
		"lookback too low": {30 * time.Minute, 5 * time.Minute, 29 * time.Minute},
	} {
		if err := stallWatchConfigError(d[0], d[1], d[2]); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// TestServeGo_WiresHostDispatcherHeartbeatRepo pins the production wiring of
// the host-dispatcher heartbeat store (#5489). A nil repository is the legacy
// path (the endpoint answers 503 and the awaiting block stays unchanged), so
// without this line production would silently never see a heartbeat and no
// server-package test could tell. The assignment must sit in the pool-wired
// repository block, after the ConcernRepo wiring.
func TestServeGo_WiresHostDispatcherHeartbeatRepo(t *testing.T) {
	src, err := os.ReadFile("serve.go")
	if err != nil {
		t.Fatalf("read serve.go: %v", err)
	}
	body := string(src)
	const want = "cfg.HostDispatcherHeartbeatRepo = dispatcherheartbeat.NewPostgresRepository(pool)"
	at := strings.Index(body, want)
	if at < 0 {
		t.Fatalf("serve.go does not assign %s; host-dispatcher heartbeats would answer 503 and the campaign awaiting block would never read them", want)
	}
	concern := strings.Index(body, "cfg.ConcernRepo = concern.NewPostgresRepository(pool)")
	repos := strings.Index(body, `logger.Info("repositories configured`)
	if concern < 0 || repos < 0 || at < concern || at > repos {
		t.Errorf("the heartbeat repo assignment (offset %d) is outside the pool-wired repository block (ConcernRepo at %d, block end at %d)", at, concern, repos)
	}
}

// TestServe_MergeWindowBounds pins the ADR-156 merge-window bound flags
// (#5753, X4): the env-or-default resolves to 30m and 15m, a positive
// duration resolves, and an empty, unparseable, zero or negative value is
// refused naming the flag and its env var, failing startup.
func TestServe_MergeWindowBounds(t *testing.T) {
	type bound struct {
		flag, env string
		def       time.Duration
		want      time.Duration
		logLine   string
	}
	for _, b := range []bound{
		{"--merge-window-wait-bound", "FISHHAWKD_MERGE_WINDOW_WAIT_BOUND", server.DefaultMergeWindowWaitBound, 30 * time.Minute, "invalid merge-window wait bound"},
		{"--merge-window-open-bound", "FISHHAWKD_MERGE_WINDOW_OPEN_BOUND", server.DefaultMergeWindowOpenBound, 15 * time.Minute, "invalid merge-window open bound"},
	} {
		t.Run(b.flag+"/unset", func(t *testing.T) {
			t.Setenv(b.env, "")
			d, err := resolveMergeWindowBound(b.flag, b.env, envOr(b.env, b.def.String()))
			if err != nil || d != b.want {
				t.Fatalf("unset = %s, %v; want %s", d, err, b.want)
			}
		})
		t.Run(b.flag+"/45m", func(t *testing.T) {
			if d, err := resolveMergeWindowBound(b.flag, b.env, "45m"); err != nil || d != 45*time.Minute {
				t.Fatalf("45m = %s, %v", d, err)
			}
		})
		for _, bad := range []string{"", "abc", "0s", "-5m"} {
			t.Run(b.flag+"/"+bad, func(t *testing.T) {
				d, err := resolveMergeWindowBound(b.flag, b.env, bad)
				if err == nil {
					t.Fatalf("%q resolved to %s", bad, d)
				}
				for _, want := range []string{b.flag, b.env} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not name %q", err, want)
					}
				}
			})
		}
		t.Run(b.flag+"/startup-refused", func(t *testing.T) {
			code, log := serveWithProfile(t, "-"+strings.TrimPrefix(b.flag, "--"), "0s", bootstrapAbortFlag)
			if code != exitFailure {
				t.Fatalf("exit = %d, want %d; log:\n%s", code, exitFailure, log)
			}
			for _, want := range []string{b.logLine, b.env} {
				if !strings.Contains(log, want) {
					t.Errorf("log does not name %q:\n%s", want, log)
				}
			}
		})
	}
}

// TestServe_WatchAllStopMaxExpiryStartup binds the ADR-151 D5 watch all-stop
// expiry bound (#6185) to the REAL runServe flag set and process environment:
// an unparseable or non-positive value through FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY
// or through --watch-all-stop-max-expiry fails startup naming the flag, the
// env var and the value; an explicitly EMPTY env value is unset (approval
// condition 10), so startup gets past the check to the later
// bootstrapAbortFlag backstop without the refusal log.
func TestServe_WatchAllStopMaxExpiryStartup(t *testing.T) {
	const logLine = "invalid watch all-stop max expiry"
	for _, tc := range []struct {
		name, env, value string
		args             []string
	}{
		{name: "env abc", env: "abc", value: "abc"},
		{name: "env -1h", env: "-1h", value: "-1h"},
		{name: "flag 0s", args: []string{"-watch-all-stop-max-expiry", "0s"}, value: "0s"},
		{name: "flag abc beats env 48h", env: "48h", args: []string{"-watch-all-stop-max-expiry", "abc"}, value: "abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(server.WatchAllStopMaxExpiryEnv, tc.env)
			code, log := serveWithProfile(t, append(tc.args, bootstrapAbortFlag)...)
			if code != exitFailure {
				t.Fatalf("exit = %d, want %d; log:\n%s", code, exitFailure, log)
			}
			for _, want := range []string{logLine, "--watch-all-stop-max-expiry", server.WatchAllStopMaxExpiryEnv, tc.value} {
				if !strings.Contains(log, want) {
					t.Errorf("log does not name %q:\n%s", want, log)
				}
			}
		})
	}
	for _, env := range []string{"", "48h"} {
		t.Run("env ["+env+"] passes", func(t *testing.T) {
			t.Setenv(server.WatchAllStopMaxExpiryEnv, env)
			code, log := serveWithProfile(t, bootstrapAbortFlag)
			if code != exitFailure {
				t.Fatalf("exit = %d, want %d (aborts at the later --review-resolution backstop); log:\n%s", code, exitFailure, log)
			}
			if strings.Contains(log, logLine) {
				t.Fatalf("a valid or empty (unset) env value was refused:\n%s", log)
			}
		})
	}
}

// TestServeGo_WiresWatchAllStopMaxExpiry is a SUPPLEMENTARY source pin
// (#6185): serve.go registers the watch all-stop bound through the server
// seam, resolves it before the first database dial, and applies it to the
// server.Config. The behavioural flag/env -> HTTP answer chain is
// TestWatchAllStopBound_FlagOrEnvChangesHTTPAnswer in the server package.
func TestServeGo_WiresWatchAllStopMaxExpiry(t *testing.T) {
	src, err := os.ReadFile("serve.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	register := strings.Index(body, "server.RegisterWatchAllStopMaxExpiry(fs, os.Getenv)")
	parse := strings.Index(body, "if err := fs.Parse(args); err != nil {")
	resolve := strings.Index(body, "watchAllStopMaxExpiry.Resolve()")
	dial := strings.Index(body, "pgxpool.New(")
	apply := strings.Index(body, "watchAllStopMaxExpiry.Apply(&cfg)")
	cfg := strings.Index(body, "cfg := server.Config{")
	if register < 0 || resolve < 0 || apply < 0 || parse < 0 || dial < 0 || cfg < 0 {
		t.Fatalf("serve.go wiring missing: register=%d parse=%d resolve=%d dial=%d cfg=%d apply=%d",
			register, parse, resolve, dial, cfg, apply)
	}
	if register >= parse || parse >= resolve || resolve >= dial || cfg >= apply {
		t.Fatalf("serve.go order wrong: register=%d parse=%d resolve=%d dial=%d cfg=%d apply=%d; want register < parse < resolve < first dial, and apply after cfg",
			register, parse, resolve, dial, cfg, apply)
	}
	if strings.Contains(body, "FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY") {
		t.Fatal("serve.go reads FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY itself; the seam owns the env read (no duplicate parsing)")
	}
}

// TestRunServe_AcceptanceSpecProvisionerReposFailStartup binds ADR-160 D3's
// entitlement flag (#5989) to the REAL runServe flag set: a malformed entry,
// through the flag and separately through
// FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS, must fail startup naming
// `invalid --acceptance-spec-provisioner-repos`. Every invocation carries the
// invalid --operator-min-permission backstop validated later, so a deleted
// check fails on THAT line (the assertion goes RED) instead of booting a real
// server, and a valid value must get past the check to that backstop.
func TestRunServe_AcceptanceSpecProvisionerReposFailStartup(t *testing.T) {
	run := func(args ...string) string {
		t.Helper()
		var sink bytes.Buffer
		if code := runServe(args, &sink); code == 0 {
			t.Fatalf("runServe(%v) = 0, want non-zero; output: %s", args, sink.String())
		}
		return sink.String()
	}
	const refusal = "invalid --acceptance-spec-provisioner-repos"

	if out := run("--acceptance-spec-provisioner-repos", "not-a-repo", "--operator-min-permission", "not-a-permission"); !strings.Contains(out, refusal) {
		t.Errorf("a malformed flag entry must fail startup naming the flag; output: %s", out)
	}

	t.Run("env var", func(t *testing.T) {
		t.Setenv("FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS", "not-a-repo")
		if out := run("--operator-min-permission", "not-a-permission"); !strings.Contains(out, refusal) {
			t.Errorf("a malformed env entry must fail startup naming the flag; output: %s", out)
		}
	})

	valid := run("--acceptance-spec-provisioner-repos", "kuhlman-labs/fishhawk,acme/widgets", "--operator-min-permission", "not-a-permission")
	if strings.Contains(valid, refusal) || strings.Contains(valid, "not defined") {
		t.Errorf("a valid entitlement list was refused; output: %s", valid)
	}
	if !strings.Contains(valid, "invalid --operator-min-permission") {
		t.Errorf("expected the later backstop failure, meaning the list parsed; output: %s", valid)
	}
}

// TestServe_AcceptanceSpecProvisionerReposReachConfig asserts the parsed list
// reaches the server.Config runServe hands to server.New: entries trimmed,
// empties dropped, order kept; unset yields an empty list (entitles none).
func TestServe_AcceptanceSpecProvisionerReposReachConfig(t *testing.T) {
	t.Run("set", func(t *testing.T) {
		captured := captureServerConfig(t)
		code, log := serveWithProfile(t, "-acceptance-spec-provisioner-repos= kuhlman-labs/fishhawk, ,acme/widgets", "-s3-bucket=", bootstrapAbortFlag)
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
		}
		want := []string{"kuhlman-labs/fishhawk", "acme/widgets"}
		if !reflect.DeepEqual(captured.AcceptanceSpecProvisionerRepos, want) {
			t.Errorf("AcceptanceSpecProvisionerRepos = %q, want %q; log:\n%s", captured.AcceptanceSpecProvisionerRepos, want, log)
		}
	})
	t.Run("unset", func(t *testing.T) {
		t.Setenv("FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS", "")
		captured := captureServerConfig(t)
		captured.AcceptanceSpecProvisionerRepos = []string{"sentinel/not-overwritten"}
		code, log := serveWithProfile(t, "-s3-bucket=", bootstrapAbortFlag)
		if code != exitFailure {
			t.Fatalf("runServe exit = %d, want %d; log:\n%s", code, exitFailure, log)
		}
		if len(captured.AcceptanceSpecProvisionerRepos) != 0 {
			t.Errorf("AcceptanceSpecProvisionerRepos = %q with the flag unset, want empty", captured.AcceptanceSpecProvisionerRepos)
		}
	})
}

// Exercise the actual startup sink and the Config handed to newServer. Stop
// at the existing post-construction abort flag, before binding a listener.
func TestServeGo_StartsWatchAllStopPageSweep(t *testing.T) {
	prev, original := slog.Default(), newServer
	t.Cleanup(func() { slog.SetDefault(prev); newServer = original })
	var captured server.Config
	newServer = func(cfg server.Config) *server.Server {
		captured = cfg
		return original(cfg)
	}
	code, log := serveWithProfile(t, "-db", pgtest.NewURL(t), bootstrapAbortFlag)
	if code != exitFailure || captured.Logger == nil {
		t.Fatalf("did not reach server construction and startup abort: %d, %s", code, log)
	}
	if captured.AuditSequence == nil || captured.AllStopStore == nil || captured.CrewMailbox == nil {
		t.Errorf("page sweep missing dependency: AuditSequence=%T AllStopStore=%T CrewMailbox present=%t",
			captured.AuditSequence, captured.AllStopStore, captured.CrewMailbox != nil)
	}
	if strings.Count(log, "charter-lease check is inactive") != 1 {
		t.Errorf("want one warning on runServe log sink, got %s", log)
	}

	// The abort precedes the tickers. Pin both calls as direct statements
	// in runServe, excluding comments, bare go, closures and deferred calls.
	src, err := os.ReadFile("serve.go")
	if err != nil {
		t.Fatal(err)
	}
	file, err := parser.ParseFile(token.NewFileSet(), "serve.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "runServe" {
			continue
		}
		for _, stmt := range fn.Body.List {
			if expr, ok := stmt.(*ast.ExprStmt); ok {
				calls[string(src[expr.Pos()-1:expr.End()-1])]++
			}
		}
	}
	for _, call := range []string{
		"warnInactiveCharterLeases(logger, cfg.CharterLeases)",
		"srv.StartWatchAllStopPageSweep(ctx, server.WatchAllStopPageSweepInterval)",
	} {
		if calls[call] != 1 {
			t.Errorf("runServe has %d direct calls to %s, want one (see fishhawkd README watch all-stop startup)", calls[call], call)
		}
	}
}

type configuredCharterReader struct{}

func (configuredCharterReader) Active(context.Context, pgx.Tx, *uuid.UUID, string) (bool, error) {
	panic("startup must not query leases")
}

func TestServe_CharterLeaseWarning(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	warnInactiveCharterLeases(logger, configuredCharterReader{})
	if buf.Len() != 0 {
		t.Errorf("configured lease reader warned: %s", buf.String())
	}
	buf.Reset()
	warnInactiveCharterLeases(logger, nil)
	if strings.Count(buf.String(), "\n") != 1 {
		t.Fatalf("want exactly one log line, got %q", buf.String())
	}
	for _, want := range []string{"level=WARN", "charter-lease check is inactive",
		"watch release proceeds without that check", "ADR-101 lease storage requires an authoritative reader"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("missing %q in %s", want, buf.String())
		}
	}
}

func TestServeGitHubGrantWarning(t *testing.T) {
	const setting = "FISHHAWKD_OAUTH_AUTHORIZE_URL"
	const value = "https://api.github.com/private-marker"
	c := newMemberCLI(t)
	t.Setenv(setting, value)
	var ready int
	captureServerConfigAndProbe(t, func(srv *server.Server) {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		ready = w.Code
	})
	_, log := serveWithProfile(t, "-db", c.db, "-oauth-client-id", "id", "-oauth-client-secret", "secret", "-oauth-callback-url", "https://example.com/cb", bootstrapAbortFlag)
	if ready != http.StatusOK || !strings.Contains(log, "new GitHub auto-join disabled") || !strings.Contains(log, setting) || strings.Contains(log, "private-marker") {
		t.Errorf("readiness=%d, expected redacted warning naming %s: %s", ready, setting, log)
	}
	code, out, diag := c.run(t, "invite", memberLogin+" --unbound")
	if code != exitUsage || out != "" || !strings.Contains(diag, setting) || strings.Contains(diag, "private-marker") || len(c.snapshot(t)) != 0 {
		t.Errorf("CLI exit=%d out=%q log=%q", code, out, diag)
	}
}
