package mcptoken_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	tokendb "github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	rundb "github.com/kuhlman-labs/fishhawk/backend/internal/run/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

func newRepoWithRun(t *testing.T) (mcptoken.Repository, uuid.UUID) {
	t.Helper()
	url := pgtest.NewURL(t)
	if err := postgres.MigrateUp(url); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	runRepo := run.NewPostgresRepository(pool)
	r, err := runRepo.CreateRun(context.Background(), run.CreateRunParams{
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "feature_change",
		WorkflowSHA:   "deadbeef",
		TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	return mcptoken.NewPostgresRepository(pool), r.ID
}

func TestPostgres_Issue_ReturnsPlaintextOnce(t *testing.T) {
	r, runID := newRepoWithRun(t)
	tok, err := r.Issue(context.Background(), mcptoken.IssueParams{RunID: runID})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if tok.PlainText == "" {
		t.Error("Issue returned empty PlainText")
	}
	if !strings.HasPrefix(tok.PlainText, mcptoken.TokenPrefix) {
		t.Errorf("PlainText lacks prefix %q", mcptoken.TokenPrefix)
	}
	if tok.ID == uuid.Nil {
		t.Error("ID is zero")
	}
	if tok.RunID != runID {
		t.Errorf("RunID = %s, want %s", tok.RunID, runID)
	}
	if tok.IsRevoked() {
		t.Error("freshly-issued token marked revoked")
	}
	if tok.ExpiresAt.IsZero() {
		t.Error("ExpiresAt zero on issued token")
	}
	// GetByID should NOT carry the plaintext.
	got, err := r.GetByID(context.Background(), tok.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.PlainText != "" {
		t.Error("PlainText leaked from repository on read")
	}
}

func TestPostgres_Issue_RejectsNilRunID(t *testing.T) {
	r, _ := newRepoWithRun(t)
	_, err := r.Issue(context.Background(), mcptoken.IssueParams{})
	if err == nil {
		t.Fatal("Issue with nil RunID should error")
	}
}

func TestPostgres_Issue_DefaultTTLApplied(t *testing.T) {
	r, runID := newRepoWithRun(t)
	before := time.Now().UTC()
	tok, _ := r.Issue(context.Background(), mcptoken.IssueParams{RunID: runID})
	after := time.Now().UTC()

	// ExpiresAt should be ~DefaultTTL from now.
	lo := before.Add(mcptoken.DefaultTTL - time.Minute)
	hi := after.Add(mcptoken.DefaultTTL + time.Minute)
	if tok.ExpiresAt.Before(lo) || tok.ExpiresAt.After(hi) {
		t.Errorf("ExpiresAt %v outside expected range [%v, %v]",
			tok.ExpiresAt, lo, hi)
	}
}

func TestPostgres_Issue_CustomTTLApplied(t *testing.T) {
	r, runID := newRepoWithRun(t)
	before := time.Now().UTC()
	tok, _ := r.Issue(context.Background(), mcptoken.IssueParams{
		RunID: runID,
		TTL:   5 * time.Minute,
	})
	after := time.Now().UTC()
	lo := before.Add(4 * time.Minute)
	hi := after.Add(6 * time.Minute)
	if tok.ExpiresAt.Before(lo) || tok.ExpiresAt.After(hi) {
		t.Errorf("ExpiresAt %v outside expected 5-minute range", tok.ExpiresAt)
	}
}

func TestPostgres_Authenticate_HappyPath(t *testing.T) {
	r, runID := newRepoWithRun(t)
	tok, err := r.Issue(context.Background(), mcptoken.IssueParams{RunID: runID})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Authenticate(context.Background(), tok.PlainText)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if got.ID != tok.ID || got.RunID != tok.RunID {
		t.Error("Authenticate returned wrong row")
	}
	// last_used_at should now be set.
	got2, _ := r.GetByID(context.Background(), tok.ID)
	if got2.LastUsedAt == nil {
		t.Error("Authenticate did not stamp last_used_at")
	}
}

func TestPostgres_Authenticate_Malformed(t *testing.T) {
	r, _ := newRepoWithRun(t)
	_, err := r.Authenticate(context.Background(), "not-a-token")
	if !errors.Is(err, mcptoken.ErrMalformedToken) {
		t.Errorf("err = %v, want ErrMalformedToken", err)
	}
}

func TestPostgres_Authenticate_NotFound(t *testing.T) {
	r, _ := newRepoWithRun(t)
	// Well-formed prefix but never-issued.
	_, err := r.Authenticate(context.Background(),
		mcptoken.TokenPrefix+"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	if !errors.Is(err, mcptoken.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestPostgres_Authenticate_RevokedRejected(t *testing.T) {
	r, runID := newRepoWithRun(t)
	tok, _ := r.Issue(context.Background(), mcptoken.IssueParams{RunID: runID})
	if _, err := r.Revoke(context.Background(), tok.ID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	_, err := r.Authenticate(context.Background(), tok.PlainText)
	if !errors.Is(err, mcptoken.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound on revoked token", err)
	}
}

func TestPostgres_Authenticate_ExpiredRejected(t *testing.T) {
	r, runID := newRepoWithRun(t)
	// Issue with a tiny TTL so it lapses immediately.
	tok, err := r.Issue(context.Background(), mcptoken.IssueParams{
		RunID: runID,
		TTL:   1 * time.Nanosecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Sleep past the TTL boundary.
	time.Sleep(10 * time.Millisecond)
	_, err = r.Authenticate(context.Background(), tok.PlainText)
	if !errors.Is(err, mcptoken.ErrExpired) {
		t.Errorf("err = %v, want ErrExpired", err)
	}
}

func TestPostgres_Revoke_Idempotent(t *testing.T) {
	r, runID := newRepoWithRun(t)
	tok, _ := r.Issue(context.Background(), mcptoken.IssueParams{RunID: runID})

	first, err := r.Revoke(context.Background(), tok.ID)
	if err != nil {
		t.Fatalf("first Revoke: %v", err)
	}
	if !first.IsRevoked() {
		t.Error("first Revoke didn't mark revoked")
	}
	firstAt := *first.RevokedAt

	second, err := r.Revoke(context.Background(), tok.ID)
	if err != nil {
		t.Fatalf("second Revoke: %v", err)
	}
	if !second.RevokedAt.Equal(firstAt) {
		t.Errorf("second Revoke changed RevokedAt: %v vs %v",
			*second.RevokedAt, firstAt)
	}
}

func TestPostgres_Revoke_NotFound(t *testing.T) {
	r, _ := newRepoWithRun(t)
	_, err := r.Revoke(context.Background(), uuid.New())
	if !errors.Is(err, mcptoken.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestPostgres_RevokeForRun_RevokesEveryActive(t *testing.T) {
	r, runID := newRepoWithRun(t)
	// Issue three tokens for the same run; revoke one manually
	// (so it stays revoked but the bulk call shouldn't count it).
	tok1, _ := r.Issue(context.Background(), mcptoken.IssueParams{RunID: runID})
	tok2, _ := r.Issue(context.Background(), mcptoken.IssueParams{RunID: runID})
	_, _ = r.Issue(context.Background(), mcptoken.IssueParams{RunID: runID})
	if _, err := r.Revoke(context.Background(), tok1.ID); err != nil {
		t.Fatal(err)
	}

	n, err := r.RevokeForRun(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("RevokeForRun count = %d, want 2 (the two unrevoked tokens)", n)
	}
	// Both remaining tokens should now reject on Authenticate.
	if _, err := r.Authenticate(context.Background(), tok2.PlainText); !errors.Is(err, mcptoken.ErrNotFound) {
		t.Errorf("tok2 still authenticates: %v", err)
	}
}

func TestPostgres_GetByID_NotFound(t *testing.T) {
	r, _ := newRepoWithRun(t)
	_, err := r.GetByID(context.Background(), uuid.New())
	if !errors.Is(err, mcptoken.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

const testSHA = "0123456789abcdef0123456789abcdef01234567"

func mustOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func execSQL(t *testing.T, db postgres.Execer, sql string, args ...any) {
	t.Helper()
	_, err := db.Exec(t.Context(), sql, args...)
	mustOK(t, err)
}

func issueFixture(t *testing.T, pool *pgxpool.Pool) mcptoken.IssueParams {
	t.Helper()
	ctx := t.Context()
	runs := run.NewPostgresRepository(pool)
	r, err := runs.CreateRun(ctx, run.CreateRunParams{
		Repo: "example/widget", WorkflowID: "change", WorkflowSHA: "deadbeef", TriggerSource: run.TriggerCLI,
	})
	mustOK(t, err)
	_, err = runs.TransitionRun(ctx, r.ID, run.StateRunning)
	mustOK(t, err)
	s, err := runs.CreateStage(ctx, run.CreateStageParams{
		RunID: r.ID, Sequence: 2, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "test",
	})
	mustOK(t, err)
	for _, state := range []run.StageState{run.StageStateDispatched, run.StageStateRunning} {
		s, err = runs.TransitionStage(ctx, s.ID, state, nil)
		mustOK(t, err)
	}
	if s.DispatchedAt == nil {
		t.Fatal("fixture missing dispatch")
	}
	return mcptoken.IssueParams{
		RunID: r.ID, Scopes: []string{"mcp:read", "write:scope-amendments", "write:plan-defects"},
		Binding: &mcptoken.Binding{StageID: s.ID, StageAttempt: run.StageAttemptToken(s.DispatchedAt), BaseSHA: testSHA},
	}
}

func setOwner(t *testing.T, pool *pgxpool.Pool, p *mcptoken.IssueParams, account uuid.UUID) {
	t.Helper()
	execSQL(t, pool, "INSERT INTO accounts (id, account_key) VALUES ($1, $2) ON CONFLICT DO NOTHING", account, account.String())
	execSQL(t, pool, "UPDATE runs SET account_id=$1 WHERE id=$2", account, p.RunID)
	p.AccountID = account.String()
}

func tokenCount(t *testing.T, pool *pgxpool.Pool, id uuid.UUID, want int) {
	t.Helper()
	var n int
	mustOK(t, pool.QueryRow(t.Context(), "SELECT count(*) FROM mcp_tokens WHERE run_id=$1", id).Scan(&n))
	if n != want {
		t.Errorf("committed tokens = %d, want %d", n, want)
	}
}

// Observe statement boundaries only. Never retain SQL arguments.
type issueTrace func(context.Context, string) context.Context

func (f issueTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	return f(ctx, d.SQL)
}
func (issueTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func tracedRepo(t *testing.T, pool *pgxpool.Pool, trace issueTrace) mcptoken.Repository {
	t.Helper()
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	mustOK(t, err)
	t.Cleanup(traced.Close)
	return mcptoken.NewPostgresRepository(traced)
}

func TestPostgres_MCPTokenBinding(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := mcptoken.NewPostgresRepository(pool)
	for _, name := range []string{"running", "dispatched", "tenant", "legacy"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			p := issueFixture(t, pool)
			switch name {
			case "dispatched":
				var stamp time.Time
				mustOK(t, pool.QueryRow(ctx, "UPDATE stages SET state='dispatched' WHERE id=$1 RETURNING dispatched_at", p.Binding.StageID).Scan(&stamp))
				p.Binding.StageAttempt = run.StageAttemptToken(&stamp)
			case "tenant":
				setOwner(t, pool, &p, uuid.New())
				// pgtest bypasses RLS. Observe the actual transaction's
				// tenant setting at insertion even with that privilege.
				execSQL(t, pool, `ALTER TABLE mcp_tokens ADD CONSTRAINT fixture_tenant CHECK (
					current_setting('app.account_id',true) IS NOT DISTINCT FROM '`+p.AccountID+`') NOT VALID`)
			case "legacy":
				p.Binding, p.Scopes = nil, []string{"mcp:read", "write:scope-amendments"}
				execSQL(t, pool, "UPDATE runs SET state='failed' WHERE id=$1", p.RunID)
			}
			want := p.Binding
			if want != nil {
				copyBinding := *want
				want = &copyBinding
			}
			tok, err := repo.Issue(ctx, p)
			if name == "tenant" {
				execSQL(t, pool, "ALTER TABLE mcp_tokens DROP CONSTRAINT fixture_tenant")
			}
			mustOK(t, err)
			tokenCount(t, pool, p.RunID, 1)
			if tok.PlainText == "" || tok.ID == uuid.Nil || tok.IssuedAt.IsZero() || tok.ExpiresAt.IsZero() {
				t.Fatal("incomplete issuance")
			}
			check := func(op string, got *mcptoken.Token, revoked, used bool) {
				t.Helper()
				if got.ID != tok.ID || got.RunID != p.RunID || !slices.Equal(got.Scopes, p.Scopes) ||
					!got.IssuedAt.Equal(tok.IssuedAt) || !got.ExpiresAt.Equal(tok.ExpiresAt) ||
					got.IsRevoked() != revoked || (got.LastUsedAt != nil) != used || (got.PlainText != "") != (op == "issue") {
					t.Errorf("%s: wrong token metadata", op)
				}
				if !reflect.DeepEqual(got.Binding, want) {
					t.Errorf("%s: binding = %+v, want %+v", op, got.Binding, want)
				}
			}
			check("issue", tok, false, false)
			row, err := tokendb.New(pool).GetMCPTokenByID(ctx, tok.ID)
			mustOK(t, err)
			hash, err := mcptoken.HashPlaintext(tok.PlainText)
			mustOK(t, err)
			if row.TokenHash != hash {
				t.Error("wrong persisted hash")
			}
			if want == nil {
				if row.StageID != nil || row.StageAttempt != nil || row.BaseSha != nil {
					t.Error("legacy row has a binding")
				}
			} else if !reflect.DeepEqual(row.StageID, &want.StageID) || !reflect.DeepEqual(row.StageAttempt, &want.StageAttempt) || !reflect.DeepEqual(row.BaseSha, &want.BaseSHA) {
				t.Error("persisted binding differs from dispatch or signed base")
			}
			got, err := repo.Authenticate(ctx, tok.PlainText)
			mustOK(t, err)
			check("authenticate", got, false, false)
			got, err = repo.GetByID(ctx, tok.ID)
			mustOK(t, err)
			check("get", got, false, true)
			got, err = repo.Revoke(ctx, tok.ID)
			mustOK(t, err)
			check("revoke", got, true, true)
			got, err = repo.GetByID(ctx, tok.ID)
			mustOK(t, err)
			check("revoked", got, true, true)
			if got, err = repo.Authenticate(ctx, tok.PlainText); !errors.Is(err, mcptoken.ErrNotFound) || got != nil {
				t.Error("revoked token authenticated")
			}
		})
	}
	t.Run("locked-issue", func(t *testing.T) {
		testLockedIssue(t, pool)
	})
	t.Run("failures", func(t *testing.T) {
		testIssueFailures(t, pool)
	})
}

const earlierStage = `INSERT INTO stages (id,run_id,sequence,stage_type,executor_kind,executor_ref,state,dispatched_at)
	SELECT $1,run_id,1,'implement','agent','test',$2,dispatched_at FROM stages WHERE id=$3`

func testLockedIssue(t *testing.T, pool *pgxpool.Pool) {
	t.Run("empty-pair", func(t *testing.T) {
		if (mcptoken.Binding{}).MatchesAttempt("") {
			t.Fatal("empty attempt matched missing dispatch")
		}
	})
	for _, name := range []string{"no-grant", "no-binding", "nil-id", "blank", "empty", "short", "long", "uppercase", "nonhex"} {
		t.Run(name, func(t *testing.T) {
			p := issueFixture(t, pool)
			switch name {
			case "no-grant":
				p.Scopes = p.Scopes[:2]
			case "no-binding":
				p.Binding = nil
			case "nil-id":
				p.Binding.StageID = uuid.Nil
			case "blank":
				p.Binding.StageAttempt = " \t\u2003"
			case "empty":
				p.Binding.StageAttempt = ""
			case "short":
				p.Binding.BaseSHA = testSHA[:39]
			case "long":
				p.Binding.BaseSHA += "1"
			case "uppercase":
				p.Binding.BaseSHA = strings.ToUpper(testSHA)
			case "nonhex":
				p.Binding.BaseSHA = "g" + testSHA[1:]
			}
			statements := 0
			repo := tracedRepo(t, pool, func(ctx context.Context, _ string) context.Context {
				statements++
				return ctx
			})
			assertMismatch(t, pool, repo, p)
			if statements != 0 {
				t.Errorf("invalid binding reached SQL (%d statements)", statements)
			}
			// Independently exercise the database CHECK with the same values.
			// UUID zero is non-NULL in Postgres and is rejected by Go alone.
			args := tokendb.CreateMCPTokenParams{ID: uuid.New(), RunID: p.RunID, TokenHash: uuid.NewString(), Scopes: p.Scopes}
			args.ExpiresAt.Valid, args.ExpiresAt.Time = true, time.Now().UTC().Add(time.Hour)
			if p.Binding != nil {
				args.StageID, args.StageAttempt, args.BaseSha = &p.Binding.StageID, &p.Binding.StageAttempt, &p.Binding.BaseSHA
			}
			tx, err := pool.Begin(t.Context())
			mustOK(t, err)
			defer func() { _ = tx.Rollback(t.Context()) }()
			_, err = tokendb.New(tx).CreateMCPToken(t.Context(), args)
			if name == "nil-id" {
				mustOK(t, err)
			} else {
				want := "mcp_tokens_plan_defect_binding"
				if name == "no-grant" || name == "no-binding" {
					want = "mcp_tokens_plan_defect_grant"
				}
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.ConstraintName != want || pgErr.Code != "23514" {
					t.Fatalf("direct insert did not hit %s", want)
				}
			}
			mustOK(t, tx.Rollback(t.Context()))
			tokenCount(t, pool, p.RunID, 0)
		})
	}
	for _, name := range []string{"foreign-run", "missing-run", "tenant", "null-owner", "null-request", "terminal", "absent", "earlier", "type", "pending", "parked", "completed", "nil-stamp", "zero-stamp", "changed-dispatch"} {
		t.Run(name, func(t *testing.T) {
			p := issueFixture(t, pool)
			id := p.Binding.StageID
			switch name {
			case "foreign-run":
				other := issueFixture(t, pool)
				p.RunID = other.RunID
				execSQL(t, pool, "UPDATE stages SET dispatched_at=(SELECT dispatched_at FROM stages WHERE id=$1) WHERE id=$2", id, other.Binding.StageID)
			case "missing-run":
				p.RunID = uuid.New()
			case "tenant":
				setOwner(t, pool, &p, uuid.New())
				p.AccountID = uuid.NewString()
			case "null-owner":
				p.AccountID = uuid.NewString()
			case "null-request":
				setOwner(t, pool, &p, uuid.New())
				p.AccountID = ""
			case "terminal":
				execSQL(t, pool, "UPDATE runs SET state='failed' WHERE id=$1", p.RunID)
			case "absent":
				execSQL(t, pool, "DELETE FROM stages WHERE id=$1", id)
			case "earlier":
				execSQL(t, pool, earlierStage, uuid.New(), "running", id)
			case "type":
				execSQL(t, pool, "UPDATE stages SET stage_type='review' WHERE id=$1", id)
			case "pending", "parked", "completed":
				state := map[string]string{"pending": "pending", "parked": "awaiting_approval", "completed": "succeeded"}[name]
				execSQL(t, pool, "UPDATE stages SET state=$1 WHERE id=$2", state, id)
			case "nil-stamp":
				execSQL(t, pool, "UPDATE stages SET dispatched_at=NULL WHERE id=$1", id)
			case "zero-stamp":
				execSQL(t, pool, "UPDATE stages SET dispatched_at=$1 WHERE id=$2", time.Time{}, id)
				p.Binding.StageAttempt = run.StageAttemptToken(new(time.Time))
			case "changed-dispatch":
				execSQL(t, pool, "UPDATE stages SET dispatched_at=dispatched_at + interval '1 second' WHERE id=$1", id)
			}
			repo := tracedRepo(t, pool, func(ctx context.Context, sql string) context.Context {
				if strings.Contains(sql, "name: CreateMCPToken ") {
					t.Error("locked mismatch reached insert")
				}
				return ctx
			})
			assertMismatch(t, pool, repo, p)
		})
	}
}

func assertMismatch(t *testing.T, pool *pgxpool.Pool, repo mcptoken.Repository, p mcptoken.IssueParams) {
	t.Helper()
	tok, err := repo.Issue(t.Context(), p)
	tokenCount(t, pool, p.RunID, 0)
	if !errors.Is(err, mcptoken.ErrAttemptMismatch) || tok != nil {
		t.Errorf("expected attempt mismatch and no token, got %v (token present=%t)", err, tok != nil)
	}
}

func testIssueFailures(t *testing.T, pool *pgxpool.Pool) {
	for _, name := range []string{"LockPlanDefectStages", "LockRunForUpdate", "GetRunAccountID", "ListStagesForRun"} {
		t.Run(name, func(t *testing.T) {
			p := issueFixture(t, pool)
			fired, inserted := false, false
			repo := tracedRepo(t, pool, func(ctx context.Context, sql string) context.Context {
				if strings.Contains(sql, "name: CreateMCPToken ") {
					inserted = true
				}
				if strings.Contains(sql, "name: "+name+" ") {
					fired = true
					canceled, cancel := context.WithCancel(ctx)
					cancel()
					return canceled
				}
				return ctx
			})
			tok, err := repo.Issue(t.Context(), p)
			tokenCount(t, pool, p.RunID, 0)
			if !fired || !errors.Is(err, context.Canceled) || inserted || tok != nil {
				t.Errorf("read failure lost: fired=%t inserted=%t token=%t error=%v", fired, inserted, tok != nil, err)
			}
		})
	}
	for _, name := range []string{"insert", "commit"} {
		t.Run(name, func(t *testing.T) {
			p := issueFixture(t, pool)
			// Constraint triggers fire at statement end or at commit.
			mode := "IMMEDIATE"
			if name == "commit" {
				mode = "DEFERRED"
			}
			execSQL(t, pool, `CREATE OR REPLACE FUNCTION refuse_issue() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN RAISE EXCEPTION 'fixture refusal' USING ERRCODE='P0001'; END $$;
				CREATE CONSTRAINT TRIGGER refuse_issue AFTER INSERT ON mcp_tokens DEFERRABLE INITIALLY `+mode+`
				FOR EACH ROW EXECUTE FUNCTION refuse_issue()`)
			t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP TRIGGER refuse_issue ON mcp_tokens") })
			commit := false
			repo := tracedRepo(t, pool, func(ctx context.Context, sql string) context.Context {
				if strings.EqualFold(sql, "commit") {
					commit = true
				}
				return ctx
			})
			tok, err := repo.Issue(t.Context(), p)
			tokenCount(t, pool, p.RunID, 0)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || tok != nil || commit != (name == "commit") {
				t.Errorf("failure not propagated: reached commit=%t token=%t error=%v", commit, tok != nil, err)
			}
		})
	}
}

// blockedWrite starts an independent writer, waits for Postgres to report
// actual contention, and returns a join to call after releasing the lock.
func blockedWrite(t *testing.T, pool *pgxpool.Pool, stmt string, id uuid.UUID) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(5*time.Second))
	t.Cleanup(cancel)
	conn, err := pool.Acquire(ctx)
	mustOK(t, err)
	pid := conn.Conn().PgConn().PID()
	done := make(chan error, 1)
	go func() {
		defer conn.Release()
		tag, err := conn.Exec(ctx, stmt, id)
		if err == nil && tag.RowsAffected() != 1 {
			err = errors.New("expected one updated row")
		}
		done <- err
	}()
	for {
		var waiting bool
		mustOK(t, pool.QueryRow(ctx, "SELECT cardinality(pg_blocking_pids($1)) > 0", pid).Scan(&waiting))
		if waiting {
			return func() { mustOK(t, <-done) }
		}
		select {
		case err := <-done:
			t.Errorf("writer completed before lock release: %v", err)
			return func() {}
		case <-ctx.Done():
			t.Fatal("writer never blocked")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestMCPTokenIssueRedispatchRace(t *testing.T) {
	pool := pgtest.NewPool(t)
	const redispatch = "UPDATE stages SET state='dispatched' WHERE id=$1"
	t.Run("redispatch-first", func(t *testing.T) {
		p := issueFixture(t, pool)
		execSQL(t, pool, redispatch, p.Binding.StageID)
		execSQL(t, pool, "UPDATE stages SET state='running' WHERE id=$1", p.Binding.StageID)
		s, err := run.NewPostgresRepository(pool).GetStage(t.Context(), p.Binding.StageID)
		mustOK(t, err)
		if s.DispatchedAt == nil || run.StageAttemptToken(s.DispatchedAt) == p.Binding.StageAttempt {
			t.Fatal("redispatch did not replace stamp")
		}
		assertMismatch(t, pool, mcptoken.NewPostgresRepository(pool), p)
	})
	for _, name := range []string{"issue-first", "predecessor", "run-lock"} {
		t.Run(name, func(t *testing.T) {
			p := issueFixture(t, pool)
			stmt, id := redispatch, p.Binding.StageID
			switch name {
			case "predecessor":
				id = uuid.New()
				execSQL(t, pool, earlierStage, id, "pending", p.Binding.StageID)
			case "run-lock":
				stmt, id = "UPDATE runs SET state='failed' WHERE id=$1", p.RunID
			}
			var join func()
			repo := tracedRepo(t, pool, func(ctx context.Context, sql string) context.Context {
				if strings.Contains(sql, "name: CreateMCPToken ") {
					join = blockedWrite(t, pool, stmt, id)
				}
				return ctx
			})
			ctx, cancel := context.WithTimeout(t.Context(), timescale.D(5*time.Second))
			defer cancel()
			tok, err := repo.Issue(ctx, p)
			mustOK(t, err)
			if join == nil {
				t.Fatal("never reached insert barrier")
			}
			join()
			tokenCount(t, pool, p.RunID, 1)
			got, err := repo.GetByID(t.Context(), tok.ID)
			mustOK(t, err)
			if !reflect.DeepEqual(got.Binding, p.Binding) {
				t.Fatal("issued binding did not pin original dispatch")
			}
			if name == "run-lock" {
				r, err := run.NewPostgresRepository(pool).GetRun(t.Context(), id)
				mustOK(t, err)
				if r.State != run.StateFailed {
					t.Error("run writer lost")
				}
			} else {
				s, err := run.NewPostgresRepository(pool).GetStage(t.Context(), id)
				mustOK(t, err)
				if s.State != run.StageStateDispatched || s.DispatchedAt == nil || run.StageAttemptToken(s.DispatchedAt) == p.Binding.StageAttempt {
					t.Error("stage writer lost")
				}
			}
		})
	}
	t.Run("new-earlier-row", func(t *testing.T) {
		p := issueFixture(t, pool)
		earlier := uuid.New()
		repo := tracedRepo(t, pool, func(ctx context.Context, sql string) context.Context {
			if strings.Contains(sql, "name: LockRunForUpdate ") {
				execSQL(t, pool, earlierStage, earlier, "running", p.Binding.StageID)
			}
			return ctx
		})
		assertMismatch(t, pool, repo, p)
		stages, err := run.NewPostgresRepository(pool).ListStagesForRun(t.Context(), p.RunID)
		mustOK(t, err)
		if len(stages) != 2 || stages[0].ID != earlier || stages[0].State != run.StageStateRunning ||
			run.StageAttemptToken(stages[0].DispatchedAt) != p.Binding.StageAttempt {
			t.Fatal("predecessor was not committed at the barrier")
		}
	})
	t.Run("pin-input", func(t *testing.T) {
		p := issueFixture(t, pool)
		want := *p.Binding
		repo := tracedRepo(t, pool, func(ctx context.Context, sql string) context.Context {
			if strings.Contains(sql, "name: LockPlanDefectStages ") {
				p.Binding.BaseSHA = strings.Repeat("d", 40)
				p.Scopes[1] = "write:messages"
			}
			return ctx
		})
		tok, err := repo.Issue(t.Context(), p)
		mustOK(t, err)
		got, err := repo.GetByID(t.Context(), tok.ID)
		mustOK(t, err)
		if p.Binding.BaseSHA == want.BaseSHA || !reflect.DeepEqual(got.Binding, &want) || got.Scopes[1] != "write:scope-amendments" {
			t.Error("input changed after validation")
		}
	})
}

func beginTestTx(t *testing.T, pool *pgxpool.Pool) pgx.Tx {
	t.Helper()
	tx, err := pool.Begin(t.Context())
	mustOK(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

const insertArtifact = `INSERT INTO artifacts (id, stage_id, kind, schema_version, content, content_hash)
	VALUES ($1, $2, 'plan', 'standard_v1', '{"step":1}', $3)`

func TestPlanDefectGeneratedQueries(t *testing.T) {
	pool := pgtest.NewPool(t)
	t.Run("selectors", func(t *testing.T) { testSelectors(t, pool) })
	t.Run("replay", func(t *testing.T) { testReplay(t, pool) })
	for _, name := range []string{"stage-lock", "token-lock", "artifact-lock"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			p := issueFixture(t, pool)
			tok, err := mcptoken.NewPostgresRepository(pool).Issue(ctx, p)
			mustOK(t, err)
			artifact := uuid.New()
			execSQL(t, pool, insertArtifact, artifact, p.Binding.StageID, "original")
			tx := beginTestTx(t, pool)
			q := tokendb.New(tx)
			var join func()
			var read string
			var id uuid.UUID
			switch name {
			case "stage-lock":
				_, err = q.LockPlanDefectStages(ctx, p.RunID)
				mustOK(t, err)
				id = p.Binding.StageID
				join = blockedWrite(t, pool, "UPDATE stages SET executor_ref='changed' WHERE id=$1", id)
				read = "SELECT executor_ref='changed' FROM stages WHERE id=$1"
			case "token-lock":
				_, err = q.LockPlanDefectToken(ctx, tok.ID)
				mustOK(t, err)
				id = tok.ID
				join = blockedWrite(t, pool, "UPDATE mcp_tokens SET revoked_at=now() WHERE id=$1", id)
				read = "SELECT revoked_at IS NOT NULL FROM mcp_tokens WHERE id=$1"
			case "artifact-lock":
				_, err = q.LockPlanDefectArtifact(ctx, tokendb.LockPlanDefectArtifactParams{StageID: p.Binding.StageID, ID: artifact})
				mustOK(t, err)
				id = artifact
				join = blockedWrite(t, pool, "UPDATE artifacts SET content_hash='changed' WHERE id=$1", id)
				read = "SELECT content_hash='changed' FROM artifacts WHERE id=$1"
			}
			mustOK(t, tx.Rollback(ctx))
			join()
			var changed bool
			mustOK(t, pool.QueryRow(ctx, read, id).Scan(&changed))
			if !changed {
				t.Error("writer did not commit after release")
			}
		})
	}
	t.Run("lock-order", func(t *testing.T) { testGateUpgrade(t, pool) })
}

func testSelectors(t *testing.T, pool *pgxpool.Pool) {
	ctx := t.Context()
	p := issueFixture(t, pool)
	other := issueFixture(t, pool)
	tx := beginTestTx(t, pool)
	q := tokendb.New(tx)
	first := uuid.New()
	execSQL(t, tx, earlierStage, first, "pending", p.Binding.StageID)
	t.Run("stages", func(t *testing.T) {
		rows, err := q.LockPlanDefectStages(ctx, p.RunID)
		mustOK(t, err)
		if len(rows) != 2 || rows[0].ID != first || rows[0].Sequence != 1 || rows[1].ID != p.Binding.StageID ||
			rows[1].Sequence != 2 || rows[1].RunID != p.RunID || rows[1].StageType != "implement" ||
			rows[1].State != "running" || !rows[1].DispatchedAt.Valid || run.StageAttemptToken(&rows[1].DispatchedAt.Time) != p.Binding.StageAttempt {
			t.Fatal("wrong locked stage set, order or dispatch")
		}
	})
	artifact, sibling := uuid.New(), uuid.New()
	execSQL(t, tx, insertArtifact, sibling, first, "decoy")
	execSQL(t, tx, insertArtifact, artifact, first, "target")
	for _, tc := range []struct {
		name      string
		stage, id uuid.UUID
	}{
		{"artifact", first, artifact}, {"wrong-stage", other.Binding.StageID, artifact}, {"wrong-id", first, uuid.New()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := q.LockPlanDefectArtifact(ctx, tokendb.LockPlanDefectArtifactParams{StageID: tc.stage, ID: tc.id})
			if tc.name != "artifact" {
				if !errors.Is(err, pgx.ErrNoRows) {
					t.Errorf("foreign artifact returned: id=%s err=%v", got.ID, err)
				}
				return
			}
			mustOK(t, err)
			var body map[string]int
			mustOK(t, json.Unmarshal(got.Content, &body))
			if got.ID != artifact || got.StageID != first || got.Kind != "plan" || got.SchemaVersion == nil ||
				*got.SchemaVersion != "standard_v1" || got.ContentHash != "target" || !got.CreatedAt.Valid || body["step"] != 1 {
				t.Error("wrong artifact or metadata")
			}
		})
	}
	// Distinct lifecycle values make swapped reads visible, including
	// expired and revoked rows the writer must recheck itself.
	var stamp time.Time
	mustOK(t, tx.QueryRow(ctx, "SELECT dispatched_at FROM stages WHERE id=$1", p.Binding.StageID).Scan(&stamp))
	issued, expires, used, revoked := stamp.Add(-4*time.Hour), stamp.Add(-time.Hour), stamp.Add(-3*time.Hour), stamp.Add(-2*time.Hour)
	const tokenRow = `INSERT INTO mcp_tokens(id,run_id,token_hash,issued_at,expires_at,last_used_at,revoked_at,scopes,stage_id,stage_attempt,base_sha)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`
	// This twin must exist even when only the missing-token arm runs.
	execSQL(t, tx, tokenRow, uuid.New(), p.RunID, uuid.NewString(), issued, expires, used, revoked, p.Scopes, p.Binding.StageID, p.Binding.StageAttempt, p.Binding.BaseSHA)
	for _, name := range []string{"token", "wrong-sha", "missing-scope", "missing-token"} {
		t.Run(name, func(t *testing.T) {
			id := uuid.New()
			scopes := p.Scopes
			stage, attempt, base := &p.Binding.StageID, &p.Binding.StageAttempt, &p.Binding.BaseSHA
			switch name {
			case "missing-token":
				if _, err := q.LockPlanDefectToken(ctx, id); !errors.Is(err, pgx.ErrNoRows) {
					t.Errorf("missing token matched: %v", err)
				}
				return
			case "wrong-sha":
				wrong := strings.Repeat("e", 40)
				base = &wrong
			case "missing-scope":
				scopes, stage, attempt, base = scopes[:2], nil, nil, nil
			}
			execSQL(t, tx, tokenRow, id, p.RunID, uuid.NewString(), issued, expires, used, revoked, scopes, stage, attempt, base)
			got, err := q.LockPlanDefectToken(ctx, id)
			mustOK(t, err)
			if got.ID != id || got.RunID != p.RunID || !slices.Equal(got.Scopes, scopes) || !reflect.DeepEqual(got.StageID, stage) ||
				!reflect.DeepEqual(got.StageAttempt, attempt) || !reflect.DeepEqual(got.BaseSha, base) ||
				!got.IssuedAt.Time.Equal(issued) || !got.ExpiresAt.Time.Equal(expires) || !got.LastUsedAt.Time.Equal(used) || !got.RevokedAt.Time.Equal(revoked) {
				t.Error("wrong token row, binding or lifecycle")
			}
		})
	}
	mustOK(t, tx.Rollback(ctx))
	tokenCount(t, pool, p.RunID, 0)
	var count int
	mustOK(t, pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM stages WHERE id=$1)+(SELECT count(*) FROM artifacts WHERE id IN ($2,$3))`, first, artifact, sibling).Scan(&count))
	if count != 0 {
		t.Fatal("transaction-local stages or artifacts leaked")
	}
}

// Reproduce the FK key-share / run / gate-upgrade cycle at the SQL
// boundary. The run writer owns mapping the conflict to a proof refusal.
func testGateUpgrade(t *testing.T, pool *pgxpool.Pool) {
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(8*time.Second))
	defer cancel()
	p := issueFixture(t, pool)
	gate, artifact := uuid.New(), uuid.New()
	execSQL(t, pool, earlierStage, gate, "succeeded", p.Binding.StageID)
	execSQL(t, pool, "UPDATE stages SET stage_type='plan', requires_approval=true WHERE id=$1", gate)
	writer, foreign := beginTestTx(t, pool), beginTestTx(t, pool)
	// The foreign transaction waits first. Leave it half the detector
	// interval for the blocking check before the writer starts waiting.
	var detectorMS int64
	mustOK(t, writer.QueryRow(ctx, "SELECT setting::bigint FROM pg_settings WHERE name='deadlock_timeout' AND unit='ms'").Scan(&detectorMS))
	if detectorMS < 2 {
		t.Fatalf("cannot set a positive lock_timeout below deadlock_timeout=%dms", detectorMS)
	}
	lockMS := min(timescale.D(250*time.Millisecond).Milliseconds(), detectorMS/2)
	execSQL(t, writer, "SELECT set_config('lock_timeout',$1,true)", strconv.FormatInt(lockMS, 10))
	_, err := tokendb.New(writer).LockPlanDefectStages(ctx, p.RunID)
	mustOK(t, err)
	execSQL(t, foreign, "SELECT set_config('lock_timeout',$1,true)", strconv.FormatInt(timescale.D(2*time.Second).Milliseconds(), 10))
	_, err = foreign.Exec(ctx, insertArtifact, artifact, gate, "fk")
	if err != nil {
		t.Fatalf("stage lock prevented FK insert before upgrade: %v", err)
	}
	_, err = rundb.New(writer).LockRunForUpdate(ctx, p.RunID)
	mustOK(t, err)
	pid := foreign.Conn().PgConn().PID()
	done := make(chan error, 1)
	defer func() { cancel(); <-done }()
	go func() {
		defer close(done)
		_, err := rundb.New(foreign).LockRunForUpdate(ctx, p.RunID)
		done <- err
	}()
	for {
		var waiting bool
		mustOK(t, pool.QueryRow(ctx, "SELECT cardinality(pg_blocking_pids($1))>0", pid).Scan(&waiting))
		if waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("foreign run lock escaped: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	_, err = rundb.New(writer).LockStageForUpdate(ctx, gate)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Errorf("gate upgrade did not hit bounded lock conflict: %v", err)
	}
	mustOK(t, writer.Rollback(ctx))
	mustOK(t, <-done)
	mustOK(t, foreign.Rollback(ctx))
	var n int
	mustOK(t, pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM artifacts WHERE id=$1)
		+(SELECT count(*) FROM audit_entries WHERE run_id=$2)+(SELECT count(*) FROM plan_defects WHERE run_id=$2)`, artifact, p.RunID).Scan(&n))
	if n != 0 {
		t.Error("lock conflict left partial state")
	}
}

func testReplay(t *testing.T, pool *pgxpool.Pool) {
	ctx := t.Context()
	a, b := uuid.New(), uuid.New()
	p, other, foreign, legacy := issueFixture(t, pool), issueFixture(t, pool), issueFixture(t, pool), issueFixture(t, pool)
	setOwner(t, pool, &p, a)
	setOwner(t, pool, &other, a)
	setOwner(t, pool, &foreign, b)
	execSQL(t, pool, "UPDATE runs SET repo='example/other' WHERE id=$1", other.RunID)
	tx := beginTestTx(t, pool)
	q := tokendb.New(tx)
	var bypass bool
	mustOK(t, tx.QueryRow(ctx, "SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname=current_user").Scan(&bypass))
	if !bypass {
		t.Fatal("explicit tenant controls need a bypass role")
	}
	add := func(r mcptoken.IssueParams, category string) *audit.Entry {
		t.Helper()
		e, err := audit.AppendChainedTx(ctx, tx, audit.ChainAppendParams{
			RunID: r.RunID, StageID: &r.Binding.StageID, Timestamp: time.Now().UTC(), Category: category, Payload: json.RawMessage(`{"step":1}`),
		})
		mustOK(t, err)
		return e
	}
	budget := func(name string, runID, stageID uuid.UUID, want bool) {
		t.Run(name, func(t *testing.T) {
			got, err := q.PlanDefectExistsForStage(ctx, tokendb.PlanDefectExistsForStageParams{RunID: runID, StageID: stageID})
			mustOK(t, err)
			if got != want {
				t.Errorf("stage occupied=%t, want %t", got, want)
			}
		})
	}
	add(p, "plan_generated")
	budget("other-category", p.RunID, p.Binding.StageID, false)
	one := add(p, "plan_defect")
	budget("occupied", p.RunID, p.Binding.StageID, true)
	budget("other-stage", p.RunID, other.Binding.StageID, false)
	budget("other-run", other.RunID, p.Binding.StageID, false)
	neighbor := add(other, "plan_defect")
	two := add(p, "plan_defect")
	tenant := add(foreign, "plan_defect")
	unowned := add(legacy, "plan_defect")
	// Same run with distinct owner stamps isolates the explicit account
	// predicate even under a role that bypasses all tenant policies.
	var stray int64
	mustOK(t, tx.QueryRow(ctx, `INSERT INTO audit_entries(id,run_id,stage_id,category,payload,entry_hash)
		VALUES ($1,$2,$3,'plan_defect','{}','stray') RETURNING sequence`, uuid.New(), p.RunID, p.Binding.StageID).Scan(&stray))
	list := func(t *testing.T, name string, runID uuid.UUID, owner *uuid.UUID, want ...*audit.Entry) {
		t.Run(name, func(t *testing.T) {
			rows, err := q.ListPlanDefectSources(ctx, tokendb.ListPlanDefectSourcesParams{RunID: runID, AccountID: owner})
			mustOK(t, err)
			if len(rows) != len(want) {
				t.Fatalf("source count=%d, want %d", len(rows), len(want))
			}
			for i, e := range want {
				row := rows[i]
				var body map[string]int
				mustOK(t, json.Unmarshal(row.Payload, &body))
				if row.ID != e.ID || row.Sequence != e.Sequence || row.EntryHash != e.EntryHash || !reflect.DeepEqual(row.PrevHash, e.PrevHash) ||
					!reflect.DeepEqual(row.AccountID, owner) || !reflect.DeepEqual(row.RunID, e.RunID) || !reflect.DeepEqual(row.StageID, e.StageID) ||
					row.Category != "plan_defect" || body["step"] != 1 || !row.Ts.Time.Equal(e.Timestamp) {
					t.Errorf("source[%d] wrong metadata or order: sequence=%d want %d", i, row.Sequence, e.Sequence)
				}
			}
		})
	}
	list(t, "sources", p.RunID, &a, one, two)
	list(t, "foreign", p.RunID, &b)
	list(t, "null", legacy.RunID, nil, unowned)
	list(t, "null-is-exact", other.RunID, nil)
	list(t, "tenant", foreign.RunID, &b, tenant)
	// Verify every projection column by an independent read.
	project := func(e *audit.Entry, r mcptoken.IssueParams) tokendb.InsertPlanDefectParams {
		return tokendb.InsertPlanDefectParams{
			SourceSequence: e.Sequence, SourceEntryHash: e.EntryHash, AccountID: e.AccountID, RunID: r.RunID, StageID: r.Binding.StageID,
			StageAttempt: r.Binding.StageAttempt, PlanArtifactID: uuid.New(), BaseSha: r.Binding.BaseSHA,
		}
	}
	decoy := project(one, p)
	decoy.SourceSequence, decoy.AccountID = stray, nil
	for _, v := range []tokendb.InsertPlanDefectParams{project(one, p), project(two, p), project(neighbor, other), project(tenant, foreign), project(unowned, legacy), decoy} {
		mustOK(t, q.InsertPlanDefect(ctx, v))
		var got tokendb.InsertPlanDefectParams
		mustOK(t, tx.QueryRow(ctx, `SELECT source_sequence,source_entry_hash,account_id,run_id,stage_id,stage_attempt,plan_artifact_id,base_sha
			FROM plan_defects WHERE source_sequence=$1`, v.SourceSequence).Scan(&got.SourceSequence, &got.SourceEntryHash, &got.AccountID,
			&got.RunID, &got.StageID, &got.StageAttempt, &got.PlanArtifactID, &got.BaseSha))
		if !reflect.DeepEqual(got, v) {
			t.Fatal("projection did not preserve metadata")
		}
	}
	t.Run("rls", func(t *testing.T) {
		role := pgx.Identifier{"replay_" + uuid.NewString()}.Sanitize()
		execSQL(t, tx, "CREATE ROLE "+role+" NOSUPERUSER NOBYPASSRLS")
		execSQL(t, tx, "GRANT "+role+" TO CURRENT_USER")
		execSQL(t, tx, "GRANT SELECT ON audit_entries TO "+role)
		execSQL(t, tx, "GRANT SELECT,DELETE ON plan_defects TO "+role)
		execSQL(t, tx, "SET LOCAL ROLE "+role)
		defer execSQL(t, tx, "RESET ROLE")
		mustOK(t, postgres.SetTenant(ctx, tx, a.String()))
		list(t, "visible", p.RunID, &a, one, two)
		list(t, "hidden", foreign.RunID, &b)
		list(t, "legacy", legacy.RunID, nil, unowned)
		n, err := q.DeletePlanDefectsForRun(ctx, tokendb.DeletePlanDefectsForRunParams{RunID: foreign.RunID, AccountID: &b})
		mustOK(t, err)
		if n != 0 {
			t.Error("foreign index deleted through RLS")
		}
	})
	remove := func(name string, owner *uuid.UUID, n int64, want ...int64) {
		t.Run(name, func(t *testing.T) {
			execSQL(t, tx, "SAVEPOINT before_delete")
			defer execSQL(t, tx, "ROLLBACK TO before_delete")
			count, err := q.DeletePlanDefectsForRun(ctx, tokendb.DeletePlanDefectsForRunParams{RunID: p.RunID, AccountID: owner})
			mustOK(t, err)
			var remaining []int64
			mustOK(t, tx.QueryRow(ctx, "SELECT array_agg(source_sequence ORDER BY source_sequence) FROM plan_defects").Scan(&remaining))
			if count != n || !slices.Equal(remaining, want) {
				t.Errorf("deleted %d, remaining %v, want %d and %v", count, remaining, n, want)
			}
		})
	}
	remove("delete-foreign", &b, 0, one.Sequence, neighbor.Sequence, two.Sequence, tenant.Sequence, unowned.Sequence, stray)
	remove("delete-owner", &a, 2, neighbor.Sequence, tenant.Sequence, unowned.Sequence, stray)
	remove("delete-null", nil, 1, one.Sequence, neighbor.Sequence, two.Sequence, tenant.Sequence, unowned.Sequence)
	execSQL(t, tx, "DELETE FROM plan_defects WHERE run_id=$1", p.RunID)
	budget("index-lost", p.RunID, p.Binding.StageID, true)
	mustOK(t, tx.Rollback(ctx))
	var count int
	mustOK(t, pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM plan_defects)+(SELECT count(*) FROM audit_entries WHERE run_id IN ($1,$2,$3,$4))`,
		p.RunID, other.RunID, foreign.RunID, legacy.RunID).Scan(&count))
	if count != 0 {
		t.Error("rolled-back sources or projection visible")
	}
}
