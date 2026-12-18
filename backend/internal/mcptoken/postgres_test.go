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
	"github.com/jackc/pgx/v5/pgtype"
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
		t.Errorf("PlainText = %q, want prefix %q", tok.PlainText, mcptoken.TokenPrefix)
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
		t.Errorf("PlainText leaked from repository on read: %q", got.PlainText)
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
		t.Errorf("Authenticate returned wrong row: %+v", got)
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

func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func execSQL(t *testing.T, db postgres.Execer, stmt string, args ...any) {
	t.Helper()
	_, err := db.Exec(t.Context(), stmt, args...)
	requireOK(t, err)
}

func beginTx(t *testing.T, pool *pgxpool.Pool) pgx.Tx {
	t.Helper()
	tx, err := pool.Begin(t.Context())
	requireOK(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

const addPredecessor = `INSERT INTO stages(id,run_id,sequence,state,stage_type,executor_kind,executor_ref,dispatched_at)
	SELECT $1,run_id,1,$2,'implement','agent','fixture',dispatched_at FROM stages WHERE id=$3`

func executing(t *testing.T, pool *pgxpool.Pool) mcptoken.IssueParams {
	t.Helper()
	ctx := t.Context()
	repo := run.NewPostgresRepository(pool)
	r, err := repo.CreateRun(ctx, run.CreateRunParams{
		Repo: "example/widget", WorkflowID: "change", WorkflowSHA: "deadbeef", TriggerSource: run.TriggerCLI,
	})
	requireOK(t, err)
	_, err = repo.TransitionRun(ctx, r.ID, run.StateRunning)
	requireOK(t, err)
	s, err := repo.CreateStage(ctx, run.CreateStageParams{
		RunID: r.ID, Sequence: 2, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "test",
	})
	requireOK(t, err)
	for _, state := range []run.StageState{run.StageStateDispatched, run.StageStateRunning} {
		s, err = repo.TransitionStage(ctx, s.ID, state, nil)
		requireOK(t, err)
	}
	return mcptoken.IssueParams{
		RunID: r.ID, Scopes: []string{"mcp:read", "write:scope-amendments", "write:plan-defects"},
		Binding: &mcptoken.Binding{
			StageID: s.ID, StageAttempt: run.StageAttemptToken(s.DispatchedAt), BaseSHA: strings.Repeat("ab12", 10),
		},
	}
}

func setOwner(t *testing.T, pool *pgxpool.Pool, p *mcptoken.IssueParams, owner uuid.UUID) {
	t.Helper()
	p.AccountID = owner.String()
	execSQL(t, pool, "INSERT INTO accounts(id,account_key) VALUES ($1,$2) ON CONFLICT DO NOTHING", owner, p.AccountID)
	execSQL(t, pool, "UPDATE runs SET account_id=$1 WHERE id=$2", owner, p.RunID)
}

func checkCount(t *testing.T, pool *pgxpool.Pool, id uuid.UUID, want int) {
	t.Helper()
	var tokens, events int
	requireOK(t, pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM mcp_tokens WHERE run_id=$1),
		(SELECT count(*) FROM audit_entries WHERE run_id=$1 AND category='mcp_token_issued')`, id).Scan(&tokens, &events))
	if tokens != want || events != 0 {
		t.Errorf("committed tokens=%d want %d, repository issuance events=%d want 0", tokens, want, events)
	}
}

// Never retain query arguments. Hooks execute synchronously in Issue.
type queryHook func(context.Context, string) context.Context

func (hook queryHook) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	name := strings.ToLower(d.SQL)
	if rest, ok := strings.CutPrefix(d.SQL, "-- name: "); ok {
		name, _, _ = strings.Cut(rest, " ")
	}
	return hook(ctx, name)
}

func (queryHook) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func observedRepo(t *testing.T, pool *pgxpool.Pool, hook queryHook) mcptoken.Repository {
	t.Helper()
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = hook
	p, err := pgxpool.NewWithConfig(t.Context(), cfg)
	requireOK(t, err)
	t.Cleanup(p.Close)
	return mcptoken.NewPostgresRepository(p)
}

func TestPostgres_MCPTokenBinding(t *testing.T) {
	pool := pgtest.NewPool(t)
	t.Run("roundtrip", func(t *testing.T) {
		for _, name := range []string{"legacy", "default", "running", "dispatched", "tenant", "expired", "bulk-revoke"} {
			t.Run(name, func(t *testing.T) { checkRoundtrip(t, pool, name) })
		}
	})
	t.Run("grant", func(t *testing.T) {
		for _, name := range []string{"no-grant", "no-binding", "nil-id", "empty", "blank", "short", "long", "uppercase", "nonhex"} {
			t.Run(name, func(t *testing.T) { checkGrant(t, pool, name) })
		}
	})
	t.Run("attempt", func(t *testing.T) {
		t.Run("empty-pair", func(t *testing.T) {
			for _, stamp := range []string{"", " \u2003"} {
				if (mcptoken.Binding{StageAttempt: stamp}).MatchesAttempt(stamp) {
					t.Error("blank stamp matched itself")
				}
			}
		})
		for _, name := range []string{"foreign-run", "missing-run", "terminal", "absent", "earlier", "type", "pending", "parked", "completed", "nil-stamp", "zero-stamp", "changed-dispatch", "spelling", "wrong-id"} {
			t.Run(name, func(t *testing.T) { checkStale(t, pool, name) })
		}
	})
	t.Run("owner", func(t *testing.T) {
		for _, name := range []string{"tenant", "null-owner", "null-request"} {
			t.Run(name, func(t *testing.T) { checkStale(t, pool, name) })
		}
	})
	t.Run("failures", func(t *testing.T) { checkIssueErrors(t, pool) })
}

func checkRoundtrip(t *testing.T, pool *pgxpool.Pool, name string) {
	ctx := t.Context()
	p := executing(t, pool)
	switch name {
	case "legacy", "default":
		p.Binding, p.Scopes = nil, p.Scopes[:2]
		if name == "default" {
			p.Scopes = nil
		}
		execSQL(t, pool, "UPDATE runs SET state='failed' WHERE id=$1", p.RunID)
	case "dispatched":
		var stamp time.Time
		requireOK(t, pool.QueryRow(ctx, "UPDATE stages SET state='dispatched' WHERE id=$1 RETURNING dispatched_at", p.Binding.StageID).Scan(&stamp))
		p.Binding.StageAttempt = run.StageAttemptToken(&stamp)
	case "tenant":
		setOwner(t, pool, &p, uuid.New())
		// Observe the actual insert transaction even with a BYPASSRLS pool.
		execSQL(t, pool, `ALTER TABLE mcp_tokens ADD CONSTRAINT checked_owner CHECK
			(current_setting('app.account_id',true) IS NOT DISTINCT FROM '`+p.AccountID+`') NOT VALID`)
	case "running":
		execSQL(t, pool, addPredecessor, uuid.New(), "succeeded", p.Binding.StageID)
		execSQL(t, pool, `ALTER TABLE mcp_tokens ADD CONSTRAINT bounded_issue CHECK
			(current_setting('lock_timeout') <> '0') NOT VALID`)
	}
	wantScopes := slices.Clone(p.Scopes)
	if name == "default" {
		wantScopes = []string{"mcp:read"}
	}
	var want *mcptoken.Binding
	if p.Binding != nil {
		b := *p.Binding
		want = &b
	}
	repo := mcptoken.NewPostgresRepository(pool)
	tok, err := repo.Issue(ctx, p)
	if name == "tenant" {
		execSQL(t, pool, "ALTER TABLE mcp_tokens DROP CONSTRAINT checked_owner")
	}
	if name == "running" {
		execSQL(t, pool, "ALTER TABLE mcp_tokens DROP CONSTRAINT bounded_issue")
	}
	requireOK(t, err)
	checkCount(t, pool, p.RunID, 1)
	if p.Binding != nil {
		*p.Binding = mcptoken.Binding{}
		p.Scopes[0] = "changed"
	}
	row, err := tokendb.New(pool).GetMCPTokenByID(ctx, tok.ID)
	requireOK(t, err)
	hash, err := mcptoken.HashPlaintext(tok.PlainText)
	requireOK(t, err)
	if tok.ID == uuid.Nil || row.TokenHash != hash || !row.ExpiresAt.Valid || !row.IssuedAt.Valid ||
		!slices.Equal(row.Scopes, wantScopes) || row.LastUsedAt.Valid || row.RevokedAt.Valid {
		t.Fatal("invalid stored token metadata or hash")
	}
	if want == nil {
		if row.StageID != nil || row.StageAttempt != nil || row.BaseSha != nil {
			t.Fatal("legacy binding persisted")
		}
	} else if !reflect.DeepEqual(row.StageID, &want.StageID) || !reflect.DeepEqual(row.StageAttempt, &want.StageAttempt) || !reflect.DeepEqual(row.BaseSha, &want.BaseSHA) {
		t.Fatal("stored tuple differs from dispatch or reported base")
	}
	check := func(op string, got *mcptoken.Token, used, revoked bool) {
		t.Helper()
		if got == nil || got.RunID != p.RunID || got.ID != row.ID || !got.IssuedAt.Equal(row.IssuedAt.Time) ||
			!got.ExpiresAt.Equal(row.ExpiresAt.Time) || (got.LastUsedAt != nil) != used || got.IsRevoked() != revoked ||
			(got.PlainText != "") != (op == "issue") || !slices.Equal(got.Scopes, wantScopes) || !reflect.DeepEqual(got.Binding, want) {
			t.Errorf("%s lost metadata, binding or plaintext boundary", op)
		}
	}
	check("issue", tok, false, false)
	if name == "expired" {
		requireOK(t, pool.QueryRow(ctx, "UPDATE mcp_tokens SET expires_at=$1 WHERE id=$2 RETURNING expires_at", time.Now().Add(-time.Hour), tok.ID).Scan(&row.ExpiresAt))
		if got, err := repo.Authenticate(ctx, tok.PlainText); got != nil || !errors.Is(err, mcptoken.ErrExpired) {
			t.Error("expired credential did not return ErrExpired")
		}
		got, err := repo.GetByID(ctx, tok.ID)
		requireOK(t, err)
		check("expired", got, false, false)
		return
	}
	got, err := repo.Authenticate(ctx, tok.PlainText)
	requireOK(t, err)
	check("authenticate", got, false, false)
	got, err = repo.GetByID(ctx, tok.ID)
	requireOK(t, err)
	check("fetch", got, true, false)
	if name == "bulk-revoke" {
		n, err := repo.RevokeForRun(ctx, p.RunID)
		requireOK(t, err)
		if n != 1 {
			t.Errorf("revoked %d, want 1", n)
		}
	} else {
		got, err = repo.Revoke(ctx, tok.ID)
		requireOK(t, err)
		check("revoke", got, true, true)
	}
	got, err = repo.GetByID(ctx, tok.ID)
	requireOK(t, err)
	check("revoked", got, true, true)
	if got, err = repo.Authenticate(ctx, tok.PlainText); got != nil || !errors.Is(err, mcptoken.ErrNotFound) {
		t.Error("revoked credential did not return ErrNotFound")
	}
}

func checkGrant(t *testing.T, pool *pgxpool.Pool, name string) {
	p := executing(t, pool)
	switch name {
	case "no-grant":
		p.Scopes = p.Scopes[:2]
	case "no-binding":
		p.Binding = nil
	case "nil-id":
		p.Binding.StageID = uuid.Nil
	case "empty":
		p.Binding.StageAttempt = ""
	case "blank":
		p.Binding.StageAttempt = " \t\u2003"
	case "short":
		p.Binding.BaseSHA = p.Binding.BaseSHA[:39]
	case "long":
		p.Binding.BaseSHA += "a"
	case "uppercase":
		p.Binding.BaseSHA = strings.ToUpper(p.Binding.BaseSHA)
	case "nonhex":
		p.Binding.BaseSHA = "g" + p.Binding.BaseSHA[1:]
	}
	expectMismatch(t, pool, p, true)
	// Exercise the independent migration guard with identical values.
	arg := tokendb.CreateMCPTokenParams{ID: uuid.New(), RunID: p.RunID, TokenHash: uuid.NewString(), Scopes: p.Scopes,
		ExpiresAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true}}
	if b := p.Binding; b != nil {
		arg.StageID, arg.StageAttempt, arg.BaseSha = &b.StageID, &b.StageAttempt, &b.BaseSHA
	}
	_, err := tokendb.New(beginTx(t, pool)).CreateMCPToken(t.Context(), arg)
	want := "mcp_tokens_plan_defect_binding"
	if name == "no-grant" || name == "no-binding" {
		want = "mcp_tokens_plan_defect_grant"
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != want {
		t.Errorf("missing database refusal %s", want)
	}
}

func expectMismatch(t *testing.T, pool *pgxpool.Pool, p mcptoken.IssueParams, beforeSQL bool) {
	t.Helper()
	repo := observedRepo(t, pool, func(ctx context.Context, name string) context.Context {
		if beforeSQL || name == "CreateMCPToken" {
			t.Errorf("refusal reached %s", name)
		}
		return ctx
	})
	tok, err := repo.Issue(t.Context(), p)
	checkCount(t, pool, p.RunID, 0)
	if tok != nil || !errors.Is(err, mcptoken.ErrAttemptMismatch) {
		t.Errorf("want ErrAttemptMismatch and no token, token present=%t error=%v", tok != nil, err)
	}
}

func checkStale(t *testing.T, pool *pgxpool.Pool, name string) {
	p := executing(t, pool)
	id := p.Binding.StageID
	switch name {
	case "foreign-run":
		other := executing(t, pool)
		p.RunID = other.RunID
		execSQL(t, pool, "UPDATE stages SET dispatched_at=(SELECT dispatched_at FROM stages WHERE id=$1) WHERE id=$2", id, other.Binding.StageID)
	case "missing-run":
		p.RunID = uuid.New()
	case "terminal":
		execSQL(t, pool, "UPDATE runs SET state='failed' WHERE id=$1", p.RunID)
	case "absent":
		execSQL(t, pool, "DELETE FROM stages WHERE id=$1", id)
	case "earlier":
		execSQL(t, pool, addPredecessor, uuid.New(), "running", id)
	case "type":
		execSQL(t, pool, "UPDATE stages SET stage_type='review' WHERE id=$1", id)
	case "pending", "parked", "completed":
		state := map[string]string{"pending": "pending", "parked": "awaiting_approval", "completed": "succeeded"}[name]
		execSQL(t, pool, "UPDATE stages SET state=$1 WHERE id=$2", state, id)
	case "nil-stamp", "zero-stamp":
		var stamp *time.Time
		if name == "zero-stamp" {
			stamp = new(time.Time)
		}
		execSQL(t, pool, "UPDATE stages SET dispatched_at=$1 WHERE id=$2", stamp, id)
		p.Binding.StageAttempt = run.StageAttemptToken(new(time.Time))
	case "changed-dispatch":
		execSQL(t, pool, "UPDATE stages SET dispatched_at=dispatched_at+interval '1 second' WHERE id=$1", id)
	case "spelling":
		p.Binding.StageAttempt = strings.TrimSuffix(p.Binding.StageAttempt, "Z") + "+00:00"
	case "wrong-id":
		p.Binding.StageID = uuid.New()
	case "tenant":
		setOwner(t, pool, &p, uuid.New())
		p.AccountID = uuid.NewString()
	case "null-owner":
		p.AccountID = uuid.NewString()
	case "null-request":
		setOwner(t, pool, &p, uuid.New())
		p.AccountID = ""
	}
	expectMismatch(t, pool, p, false)
}

func checkIssueErrors(t *testing.T, pool *pgxpool.Pool) {
	for _, fault := range []string{"SetPlanDefectLockTimeout", "LockPlanDefectStages", "LockRunForUpdate", "GetRunAccountID", "ListStagesForRun"} {
		t.Run(fault, func(t *testing.T) {
			p := executing(t, pool)
			var fired, advanced bool
			repo := observedRepo(t, pool, func(ctx context.Context, name string) context.Context {
				if fired && name != "rollback" {
					advanced = true
				}
				if name == fault {
					fired = true
					ctx, cancel := context.WithCancel(ctx)
					cancel()
					return ctx
				}
				return ctx
			})
			tok, err := repo.Issue(t.Context(), p)
			checkCount(t, pool, p.RunID, 0)
			if !fired || advanced || tok != nil || !errors.Is(err, context.Canceled) {
				t.Errorf("lost read failure: fired=%t advanced=%t token=%t err=%v", fired, advanced, tok != nil, err)
			}
		})
	}
	for _, name := range []string{"insert", "commit"} {
		t.Run(name, func(t *testing.T) {
			p := executing(t, pool)
			mode := "IMMEDIATE"
			if name == "commit" {
				mode = "DEFERRED"
			}
			execSQL(t, pool, `CREATE OR REPLACE FUNCTION reject_token() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN RAISE EXCEPTION 'fixture'; END $$;
				CREATE CONSTRAINT TRIGGER reject_token AFTER INSERT ON mcp_tokens DEFERRABLE INITIALLY `+mode+`
				FOR EACH ROW EXECUTE FUNCTION reject_token()`)
			defer execSQL(t, pool, "DROP TRIGGER reject_token ON mcp_tokens")
			var committed bool
			repo := observedRepo(t, pool, func(ctx context.Context, query string) context.Context {
				if query == "commit" {
					committed = true
				}
				return ctx
			})
			tok, err := repo.Issue(t.Context(), p)
			checkCount(t, pool, p.RunID, 0)
			var pgErr *pgconn.PgError
			if tok != nil || !errors.As(err, &pgErr) || pgErr.Code != "P0001" || committed != (name == "commit") {
				t.Errorf("wrong failure boundary: attempted commit=%t token=%t err=%v", committed, tok != nil, err)
			}
		})
	}
	t.Run("bounded-wait", func(t *testing.T) {
		p := executing(t, pool)
		execSQL(t, beginTx(t, pool), "SELECT id FROM stages WHERE id=$1 FOR UPDATE", p.Binding.StageID)
		ctx, cancel := context.WithTimeout(t.Context(), timescale.D(6*time.Second))
		defer cancel()
		tok, err := mcptoken.NewPostgresRepository(pool).Issue(ctx, p)
		checkCount(t, pool, p.RunID, 0)
		assertConflict(t, err)
		if tok != nil {
			t.Fatal("token escaped lock timeout")
		}
	})
}

func assertConflict(t *testing.T, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Errorf("want PostgreSQL lock refusal 55P03, got %v", err)
	}
}

// Pause at the indicated query with the rival transaction already holding
// its lock. The barrier is synchronous, so changing caller inputs here is
// ordered with respect to both validation and the eventual INSERT.
func TestMCPTokenIssueRedispatchRace(t *testing.T) {
	pool := pgtest.NewPool(t)
	for _, name := range []string{"redispatch-first", "new-earlier-row", "membership-only", "owner-change", "pin-input"} {
		t.Run(name, func(t *testing.T) {
			p := executing(t, pool)
			want := *p.Binding
			rival := beginTx(t, pool)
			barrier := "LockRunForUpdate"
			switch name {
			case "redispatch-first":
				barrier = "LockPlanDefectStages"
				execSQL(t, rival, "UPDATE stages SET state='dispatched' WHERE id=$1", want.StageID)
				execSQL(t, rival, "UPDATE stages SET state='running' WHERE id=$1", want.StageID)
			case "new-earlier-row", "membership-only":
				execSQL(t, rival, "SELECT id FROM runs WHERE id=$1 FOR UPDATE", p.RunID)
			case "owner-change":
				setOwner(t, pool, &p, uuid.New())
				execSQL(t, rival, "UPDATE runs SET account_id=NULL WHERE id=$1", p.RunID)
			case "pin-input":
				barrier = "LockPlanDefectStages"
			}
			var trace []string
			repo := observedRepo(t, pool, func(ctx context.Context, query string) context.Context {
				trace = append(trace, query)
				if query == barrier {
					switch name {
					case "pin-input":
						*p.Binding = mcptoken.Binding{StageID: uuid.New(), StageAttempt: "replacement", BaseSHA: strings.Repeat("d", 40)}
						p.Scopes[1] = "write:messages"
					case "new-earlier-row", "membership-only":
						state := "running"
						if name == "membership-only" {
							state = "pending"
						}
						execSQL(t, rival, addPredecessor, uuid.New(), state, want.StageID)
					}
					requireOK(t, rival.Commit(ctx))
				}
				return ctx
			})
			tok, err := repo.Issue(t.Context(), p)
			if !slices.Contains(trace, barrier) {
				t.Fatalf("missing barrier %s", barrier)
			}
			if name == "pin-input" {
				requireOK(t, err)
				checkCount(t, pool, p.RunID, 1)
				got, err := mcptoken.NewPostgresRepository(pool).GetByID(t.Context(), tok.ID)
				requireOK(t, err)
				if !reflect.DeepEqual(got.Binding, &want) || got.Scopes[1] != "write:scope-amendments" {
					t.Error("insert used changed caller input")
				}
				return
			}
			checkCount(t, pool, p.RunID, 0)
			if tok != nil || !errors.Is(err, mcptoken.ErrAttemptMismatch) || slices.Contains(trace, "CreateMCPToken") {
				t.Errorf("race escaped mismatch: token=%t err=%v trace=%v", tok != nil, err, trace)
			}
			runs := run.NewPostgresRepository(pool)
			stages, err := runs.ListStagesForRun(t.Context(), p.RunID)
			requireOK(t, err)
			switch name {
			case "owner-change":
				owner, err := runs.GetRunAccountID(t.Context(), p.RunID)
				requireOK(t, err)
				if owner != "" {
					t.Fatal("owner change lost")
				}
			case "redispatch-first":
				if run.StageAttemptToken(stages[0].DispatchedAt) == want.StageAttempt {
					t.Fatal("dispatch unchanged")
				}
			default:
				if len(stages) != 2 || stages[1].ID != want.StageID || run.StageAttemptToken(stages[1].DispatchedAt) != want.StageAttempt ||
					(stages[0].State == run.StageStatePending) != (name == "membership-only") {
					t.Fatal("wrong committed sibling or original dispatch changed")
				}
			}
		})
	}
	for _, name := range []string{"issue-first", "predecessor", "run-lock"} {
		t.Run(name, func(t *testing.T) {
			p := executing(t, pool)
			id, stmt := p.Binding.StageID, "UPDATE stages SET state='dispatched' WHERE id=$1"
			switch name {
			case "predecessor":
				id = uuid.New()
				execSQL(t, pool, addPredecessor, id, "pending", p.Binding.StageID)
			case "run-lock":
				id, stmt = p.RunID, "UPDATE runs SET state='failed' WHERE id=$1"
			}
			var trace []string
			repo := observedRepo(t, pool, func(ctx context.Context, query string) context.Context {
				trace = append(trace, query)
				if query == "CreateMCPToken" {
					probeWriter(t, pool, stmt, id)
				}
				return ctx
			})
			tok, err := repo.Issue(t.Context(), p)
			requireOK(t, err)
			want := []string{"begin", "SetPlanDefectLockTimeout", "LockPlanDefectStages", "LockRunForUpdate", "GetRunAccountID", "ListStagesForRun", "CreateMCPToken", "commit"}
			if !slices.Equal(trace, want) || !reflect.DeepEqual(tok.Binding, p.Binding) {
				t.Errorf("wrong lock order or issued tuple, trace=%v", trace)
			}
			checkCount(t, pool, p.RunID, 1)
			execSQL(t, pool, stmt, id)
			runs := run.NewPostgresRepository(pool)
			if name == "run-lock" {
				r, err := runs.GetRun(t.Context(), id)
				requireOK(t, err)
				if r.State != run.StateFailed {
					t.Error("run writer lost")
				}
			} else {
				s, err := runs.GetStage(t.Context(), id)
				requireOK(t, err)
				if s.State != run.StageStateDispatched || run.StageAttemptToken(s.DispatchedAt) == p.Binding.StageAttempt {
					t.Error("redispatch lost")
				}
			}
		})
	}
}

func probeWriter(t *testing.T, pool *pgxpool.Pool, stmt string, id uuid.UUID) {
	t.Helper()
	tx := beginTx(t, pool)
	execSQL(t, tx, "SELECT set_config('lock_timeout',$1,true)", strconv.FormatInt(timescale.D(80*time.Millisecond).Milliseconds(), 10))
	_, err := tx.Exec(t.Context(), stmt, id)
	assertConflict(t, err)
	requireOK(t, tx.Rollback(t.Context()))
}

const addArtifact = `INSERT INTO artifacts(id,stage_id,kind,schema_version,content,content_hash)
	VALUES ($1,$2,'plan','standard_v1','{"step":1}',$3)`

func TestPlanDefectGeneratedQueries(t *testing.T) {
	pool := pgtest.NewPool(t)
	t.Run("selectors", func(t *testing.T) { checkSelectors(t, pool) })
	t.Run("lock-order", func(t *testing.T) { checkGateUpgrade(t, pool) })
	for _, name := range []string{"stage-lock", "artifact-lock", "token-lock"} {
		t.Run(name, func(t *testing.T) { checkLock(t, pool, name) })
	}
	t.Run("capacity", func(t *testing.T) { checkCapacity(t, pool) })
	for _, name := range []string{"replay", "rls"} {
		t.Run(name, func(t *testing.T) { checkReplay(t, pool, name == "rls") })
	}
}

func checkSelectors(t *testing.T, pool *pgxpool.Pool) {
	ctx := t.Context()
	p, other := executing(t, pool), executing(t, pool)
	tx := beginTx(t, pool)
	q := tokendb.New(tx)
	first, artifact, sibling := uuid.New(), uuid.New(), uuid.New()
	execSQL(t, tx, addPredecessor, first, "pending", p.Binding.StageID)
	t.Run("stages", func(t *testing.T) {
		rows, err := q.LockPlanDefectStages(ctx, p.RunID)
		requireOK(t, err)
		if len(rows) != 2 || rows[0].ID != first || rows[0].Sequence != 1 || rows[1].ID != p.Binding.StageID ||
			rows[1].RunID != p.RunID || rows[1].Sequence != 2 || rows[1].State != "running" || rows[1].StageType != "implement" ||
			!rows[1].DispatchedAt.Valid || run.StageAttemptToken(&rows[1].DispatchedAt.Time) != p.Binding.StageAttempt {
			t.Fatal("wrong ordered stage set or dispatch")
		}
	})
	execSQL(t, tx, addArtifact, sibling, first, "decoy")
	execSQL(t, tx, addArtifact, artifact, first, "original")
	for _, name := range []string{"artifact", "wrong-stage", "wrong-id"} {
		t.Run(name, func(t *testing.T) {
			arg := tokendb.LockPlanDefectArtifactParams{ID: artifact, StageID: first}
			switch name {
			case "wrong-stage":
				arg.StageID = other.Binding.StageID
			case "wrong-id":
				arg.ID = uuid.New()
			}
			got, err := q.LockPlanDefectArtifact(ctx, arg)
			if name != "artifact" {
				if !errors.Is(err, pgx.ErrNoRows) {
					t.Errorf("foreign artifact matched: %v", err)
				}
				return
			}
			requireOK(t, err)
			var body map[string]int
			requireOK(t, json.Unmarshal(got.Content, &body))
			if got.ID != artifact || got.StageID != first || got.Kind != "plan" || got.SchemaVersion == nil || *got.SchemaVersion != "standard_v1" ||
				body["step"] != 1 || got.ContentHash != "original" || !got.CreatedAt.Valid {
				t.Error("wrong locked artifact metadata")
			}
		})
	}
	var stamp time.Time
	requireOK(t, tx.QueryRow(ctx, "SELECT dispatched_at FROM stages WHERE id=$1", p.Binding.StageID).Scan(&stamp))
	// A revoked, expired token must still be readable under lock. Use
	// distinct lifecycle values so an incorrect scan cannot pass.
	issued, used, revoked, expires := stamp.Add(-4*time.Hour), stamp.Add(-3*time.Hour), stamp.Add(-2*time.Hour), stamp.Add(-time.Hour)
	insert := func(t *testing.T, id uuid.UUID, grants []string, stage *uuid.UUID, attempt, base *string) {
		t.Helper()
		execSQL(t, tx, `INSERT INTO mcp_tokens(id,run_id,token_hash,issued_at,expires_at,last_used_at,revoked_at,scopes,stage_id,stage_attempt,base_sha)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, id, p.RunID, uuid.NewString(), issued, expires, used, revoked, grants, stage, attempt, base)
	}
	b := p.Binding
	insert(t, uuid.New(), p.Scopes, &b.StageID, &b.StageAttempt, &b.BaseSHA)
	for _, name := range []string{"token", "missing-token", "wrong-sha", "missing-scope"} {
		t.Run(name, func(t *testing.T) {
			id := uuid.New()
			if name == "missing-token" {
				if _, err := q.LockPlanDefectToken(ctx, id); !errors.Is(err, pgx.ErrNoRows) {
					t.Errorf("unknown token matched: %v", err)
				}
				return
			}
			grants, stage, attempt, base := p.Scopes, &b.StageID, &b.StageAttempt, &b.BaseSHA
			switch name {
			case "wrong-sha":
				changed := strings.Repeat("c", 40)
				base = &changed
			case "missing-scope":
				grants, stage, attempt, base = p.Scopes[:2], nil, nil, nil
			}
			insert(t, id, grants, stage, attempt, base)
			got, err := q.LockPlanDefectToken(ctx, id)
			requireOK(t, err)
			if got.ID != id || got.RunID != p.RunID || !slices.Equal(got.Scopes, grants) ||
				!reflect.DeepEqual(got.StageID, stage) || !reflect.DeepEqual(got.StageAttempt, attempt) || !reflect.DeepEqual(got.BaseSha, base) ||
				!got.IssuedAt.Time.Equal(issued) || !got.ExpiresAt.Time.Equal(expires) || !got.LastUsedAt.Time.Equal(used) || !got.RevokedAt.Time.Equal(revoked) {
				t.Error("locked credential lost identity, tuple or lifecycle")
			}
		})
	}
	requireOK(t, tx.Rollback(ctx))
	checkCount(t, pool, p.RunID, 0)
	var n int
	requireOK(t, pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM stages WHERE id=$1)+(SELECT count(*) FROM artifacts WHERE stage_id=$1)`, first).Scan(&n))
	if n != 0 {
		t.Error("transaction-local rows survived rollback")
	}
}

func checkLock(t *testing.T, pool *pgxpool.Pool, name string) {
	ctx := t.Context()
	p := executing(t, pool)
	tx := beginTx(t, pool)
	q := tokendb.New(tx)
	id := p.Binding.StageID
	var stmt, read string
	var err error
	switch name {
	case "stage-lock":
		_, err = q.LockPlanDefectStages(ctx, p.RunID)
		stmt, read = "UPDATE stages SET executor_ref='changed' WHERE id=$1", "SELECT executor_ref='changed' FROM stages WHERE id=$1"
	case "token-lock":
		tok, issueErr := mcptoken.NewPostgresRepository(pool).Issue(ctx, p)
		requireOK(t, issueErr)
		id = tok.ID
		_, err = q.LockPlanDefectToken(ctx, id)
		stmt, read = "UPDATE mcp_tokens SET revoked_at=now() WHERE id=$1", "SELECT revoked_at IS NOT NULL FROM mcp_tokens WHERE id=$1"
	case "artifact-lock":
		id = uuid.New()
		execSQL(t, pool, addArtifact, id, p.Binding.StageID, "original")
		_, err = q.LockPlanDefectArtifact(ctx, tokendb.LockPlanDefectArtifactParams{StageID: p.Binding.StageID, ID: id})
		stmt, read = "UPDATE artifacts SET content_hash='changed' WHERE id=$1", "SELECT content_hash='changed' FROM artifacts WHERE id=$1"
	}
	requireOK(t, err)
	probeWriter(t, pool, stmt, id)
	requireOK(t, tx.Commit(ctx))
	execSQL(t, pool, stmt, id)
	var changed bool
	requireOK(t, pool.QueryRow(ctx, read, id).Scan(&changed))
	if !changed {
		t.Error("writer failed after lock release")
	}
}

// Reproduce the opposing artifact FK and gate upgrade. NO KEY UPDATE must
// allow the insert before the run lock, and the later upgrade must contend.
func checkGateUpgrade(t *testing.T, pool *pgxpool.Pool) {
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(8*time.Second))
	defer cancel()
	p := executing(t, pool)
	gate, artifact := uuid.New(), uuid.New()
	execSQL(t, pool, addPredecessor, gate, "succeeded", p.Binding.StageID)
	execSQL(t, pool, "UPDATE stages SET stage_type='plan', requires_approval=true WHERE id=$1", gate)
	writer, rival := beginTx(t, pool), beginTx(t, pool)
	var detector int64
	requireOK(t, writer.QueryRow(ctx, "SELECT setting::bigint FROM pg_settings WHERE name='deadlock_timeout' AND unit='ms'").Scan(&detector))
	wait := min(timescale.D(150*time.Millisecond).Milliseconds(), detector/2)
	execSQL(t, writer, "SELECT set_config('lock_timeout',$1,true)", strconv.FormatInt(wait, 10))
	_, err := tokendb.New(writer).LockPlanDefectStages(ctx, p.RunID)
	requireOK(t, err)
	execSQL(t, rival, "SELECT set_config('lock_timeout',$1,true)", strconv.FormatInt(timescale.D(3*time.Second).Milliseconds(), 10))
	if _, err = rival.Exec(ctx, addArtifact, artifact, gate, "opposing"); err != nil {
		t.Fatalf("stage lock prevented FK insert: %v", err)
	}
	_, err = rundb.New(writer).LockRunForUpdate(ctx, p.RunID)
	requireOK(t, err)
	pid := rival.Conn().PgConn().PID()
	done := make(chan error, 1)
	go func() {
		defer close(done)
		_, err := rundb.New(rival).LockRunForUpdate(ctx, p.RunID)
		done <- err
	}()
	defer func() { cancel(); <-done }()
	for {
		var waiting bool
		requireOK(t, pool.QueryRow(ctx, "SELECT cardinality(pg_blocking_pids($1))>0", pid).Scan(&waiting))
		if waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("opposing run lock completed early: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	_, err = rundb.New(writer).LockStageForUpdate(ctx, gate)
	assertConflict(t, err)
	requireOK(t, writer.Rollback(ctx))
	requireOK(t, <-done)
	requireOK(t, rival.Rollback(ctx))
	var n int
	requireOK(t, pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM artifacts WHERE id=$1)+
		(SELECT count(*) FROM audit_entries WHERE run_id=$2)+(SELECT count(*) FROM plan_defects WHERE run_id=$2)`, artifact, p.RunID).Scan(&n))
	if n != 0 {
		t.Error("contended upgrade left partial state")
	}
}

func appendSource(t *testing.T, tx pgx.Tx, p mcptoken.IssueParams, category string) *audit.Entry {
	t.Helper()
	kind, subject := audit.ActorAgent, "mcp:run:"+p.RunID.String()
	e, err := audit.AppendChainedTx(t.Context(), tx, audit.ChainAppendParams{
		RunID: p.RunID, StageID: &p.Binding.StageID, Timestamp: time.Now().UTC().Truncate(time.Microsecond),
		Category: category, ActorKind: &kind, ActorSubject: &subject, Payload: json.RawMessage(`{"step":1}`),
	})
	requireOK(t, err)
	return e
}

func projection(p mcptoken.IssueParams, e *audit.Entry) tokendb.InsertPlanDefectParams {
	return tokendb.InsertPlanDefectParams{
		SourceSequence: e.Sequence, SourceEntryHash: e.EntryHash, AccountID: e.AccountID, RunID: p.RunID,
		StageID: p.Binding.StageID, StageAttempt: p.Binding.StageAttempt, PlanArtifactID: uuid.New(), BaseSha: p.Binding.BaseSHA,
	}
}

func checkCapacity(t *testing.T, pool *pgxpool.Pool) {
	for _, name := range []string{"null", "owned"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			p, other := executing(t, pool), executing(t, pool)
			var owner *uuid.UUID
			if name == "owned" {
				id := uuid.New()
				owner = &id
				setOwner(t, pool, &p, id)
				setOwner(t, pool, &other, id)
			}
			requireOK(t, postgres.WithTenant(ctx, pool, p.AccountID, func(tx pgx.Tx) error {
				q := tokendb.New(tx)
				probe := func(label string, runID, stageID uuid.UUID, account *uuid.UUID, want bool) {
					t.Run(label, func(t *testing.T) {
						got, err := q.PlanDefectExistsForStage(ctx, tokendb.PlanDefectExistsForStageParams{RunID: runID, StageID: stageID, AccountID: account})
						requireOK(t, err)
						if got != want {
							t.Errorf("occupied=%t want %t", got, want)
						}
					})
				}
				id := p.Binding.StageID
				appendSource(t, tx, p, "plan_generated")
				probe("other-category", p.RunID, id, owner, false)
				source := appendSource(t, tx, p, "plan_defect")
				probe("other-run", other.RunID, id, owner, false)
				probe("other-stage", p.RunID, other.Binding.StageID, owner, false)
				foreign := uuid.New()
				probe("other-tenant", p.RunID, id, &foreign, false)
				if owner != nil {
					probe("null-request", p.RunID, id, nil, false)
				}
				requireOK(t, q.InsertPlanDefect(ctx, projection(p, source)))
				probe("occupied", p.RunID, id, owner, true)
				execSQL(t, tx, "DELETE FROM plan_defects WHERE run_id=$1", p.RunID)
				probe("index-lost", p.RunID, id, owner, true)
				return nil
			}))
			got, err := tokendb.New(pool).PlanDefectExistsForStage(ctx, tokendb.PlanDefectExistsForStageParams{RunID: p.RunID, StageID: p.Binding.StageID, AccountID: owner})
			requireOK(t, err)
			if !got {
				t.Error("preflight missed committed chain after index loss")
			}
		})
	}
}

func checkReplay(t *testing.T, pool *pgxpool.Pool, rls bool) {
	ctx := t.Context()
	a, b := uuid.New(), uuid.New()
	p, peer, foreign, local := executing(t, pool), executing(t, pool), executing(t, pool), executing(t, pool)
	setOwner(t, pool, &p, a)
	setOwner(t, pool, &peer, a)
	setOwner(t, pool, &foreign, b)
	tx := beginTx(t, pool)
	q := tokendb.New(tx)
	appendSource(t, tx, p, "plan_generated")
	one := appendSource(t, tx, p, "plan_defect")
	neighbor := appendSource(t, tx, peer, "plan_defect")
	two := appendSource(t, tx, p, "plan_defect")
	tenant := appendSource(t, tx, foreign, "plan_defect")
	unowned := appendSource(t, tx, local, "plan_defect")
	// Simulate a historical NULL stamp on the very same run. RLS
	// permits this row even for an owned request.
	var stray int64
	requireOK(t, tx.QueryRow(ctx, `INSERT INTO audit_entries(id,run_id,stage_id,category,payload,entry_hash)
		VALUES ($1,$2,$3,'plan_defect','{}','old') RETURNING sequence`, uuid.New(), p.RunID, p.Binding.StageID).Scan(&stray))
	decoy := projection(p, one)
	decoy.SourceSequence, decoy.AccountID, decoy.SourceEntryHash = stray, nil, "old"
	for _, arg := range []tokendb.InsertPlanDefectParams{projection(p, one), projection(peer, neighbor), projection(p, two), projection(foreign, tenant), projection(local, unowned), decoy} {
		requireOK(t, q.InsertPlanDefect(ctx, arg))
		var got tokendb.InsertPlanDefectParams
		requireOK(t, tx.QueryRow(ctx, `SELECT source_sequence, source_entry_hash, account_id, run_id, stage_id, stage_attempt, plan_artifact_id, base_sha
			FROM plan_defects WHERE source_sequence=$1`, arg.SourceSequence).Scan(&got.SourceSequence, &got.SourceEntryHash, &got.AccountID, &got.RunID, &got.StageID, &got.StageAttempt, &got.PlanArtifactID, &got.BaseSha))
		if !reflect.DeepEqual(got, arg) {
			t.Error("projection changed source metadata")
		}
	}
	list := func(name string, id uuid.UUID, account *uuid.UUID, want ...*audit.Entry) {
		t.Run(name, func(t *testing.T) {
			got, err := q.ListPlanDefectSources(ctx, tokendb.ListPlanDefectSourcesParams{RunID: id, AccountID: account})
			requireOK(t, err)
			if len(got) != len(want) {
				t.Fatalf("source count=%d want %d", len(got), len(want))
			}
			for i, e := range want {
				row := got[i]
				var body map[string]int
				requireOK(t, json.Unmarshal(row.Payload, &body))
				if row.ID != e.ID || row.Sequence != e.Sequence || !reflect.DeepEqual(row.RunID, e.RunID) || !reflect.DeepEqual(row.StageID, e.StageID) ||
					row.Category != "plan_defect" || !row.Ts.Time.Equal(e.Timestamp) || !reflect.DeepEqual(row.AccountID, account) ||
					row.ActorKind == nil || *row.ActorKind != "agent" || !reflect.DeepEqual(row.ActorSubject, e.ActorSubject) ||
					row.EntryHash != e.EntryHash || !reflect.DeepEqual(row.PrevHash, e.PrevHash) || body["step"] != 1 {
					t.Errorf("source[%d] metadata or order mismatch", i)
				}
			}
		})
	}
	if rls {
		role := pgx.Identifier{"probe_" + uuid.NewString()}.Sanitize()
		execSQL(t, tx, "CREATE ROLE "+role+" NOSUPERUSER NOBYPASSRLS")
		execSQL(t, tx, "GRANT "+role+" TO CURRENT_USER")
		execSQL(t, tx, "GRANT SELECT ON audit_entries TO "+role)
		execSQL(t, tx, "GRANT SELECT,DELETE ON plan_defects TO "+role)
		execSQL(t, tx, "SET LOCAL ROLE "+role)
		requireOK(t, postgres.SetTenant(ctx, tx, a.String()))
		list("visible", p.RunID, &a, one, two)
		list("hidden", foreign.RunID, &b)
		list("legacy", local.RunID, nil, unowned)
		n, err := q.DeletePlanDefectsForRun(ctx, tokendb.DeletePlanDefectsForRunParams{RunID: foreign.RunID, AccountID: &b})
		requireOK(t, err)
		if n != 0 {
			t.Error("RLS allowed foreign delete")
		}
	} else {
		list("sources", p.RunID, &a, one, two)
		list("foreign", p.RunID, &b)
		list("null", local.RunID, nil, unowned)
		list("null-is-exact", peer.RunID, nil)
		list("tenant", foreign.RunID, &b, tenant)
		t.Run("order", func(t *testing.T) {
			// Chain appends above happen to have matching physical and
			// sequence order. Isolate the selector with reversed heap order.
			r := executing(t, pool)
			execSQL(t, tx, "SET LOCAL enable_indexscan = off")
			execSQL(t, tx, "SET LOCAL enable_bitmapscan = off")
			for _, seq := range []int64{stray + 2, stray + 1} {
				execSQL(t, tx, `INSERT INTO audit_entries(id,sequence,run_id,stage_id,category,payload,entry_hash)
					VALUES ($1,$2,$3,$4,'plan_defect','{}','fixture')`, uuid.New(), seq, r.RunID, r.Binding.StageID)
			}
			rows, err := q.ListPlanDefectSources(ctx, tokendb.ListPlanDefectSourcesParams{RunID: r.RunID})
			requireOK(t, err)
			if len(rows) != 2 || rows[0].Sequence != stray+1 || rows[1].Sequence != stray+2 {
				t.Error("replay followed physical order")
			}
		})
		remove := func(name string, account *uuid.UUID, n int64, want ...int64) {
			t.Run(name, func(t *testing.T) {
				execSQL(t, tx, "SAVEPOINT before_delete")
				defer execSQL(t, tx, "ROLLBACK TO before_delete")
				count, err := q.DeletePlanDefectsForRun(ctx, tokendb.DeletePlanDefectsForRunParams{RunID: p.RunID, AccountID: account})
				requireOK(t, err)
				var remaining []int64
				requireOK(t, tx.QueryRow(ctx, "SELECT array_agg(source_sequence ORDER BY source_sequence) FROM plan_defects").Scan(&remaining))
				if count != n || !slices.Equal(remaining, want) {
					t.Errorf("deleted %d want %d, remaining %v want %v", count, n, remaining, want)
				}
			})
		}
		remove("delete-foreign", &b, 0, one.Sequence, neighbor.Sequence, two.Sequence, tenant.Sequence, unowned.Sequence, stray)
		remove("delete-owner", &a, 2, neighbor.Sequence, tenant.Sequence, unowned.Sequence, stray)
		remove("delete-null", nil, 1, one.Sequence, neighbor.Sequence, two.Sequence, tenant.Sequence, unowned.Sequence)
	}
	requireOK(t, tx.Rollback(ctx))
	var n int
	requireOK(t, pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM plan_defects)+
		(SELECT count(*) FROM audit_entries WHERE run_id IN ($1,$2,$3,$4))`, p.RunID, peer.RunID, foreign.RunID, local.RunID).Scan(&n))
	if n != 0 {
		t.Error("rolled-back sources or projection visible")
	}
}
