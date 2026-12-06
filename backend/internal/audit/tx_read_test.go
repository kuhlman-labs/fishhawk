package audit_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

// txReadAppend appends one chained entry of category to runID.
func txReadAppend(t *testing.T, repo audit.Repository, runID uuid.UUID, category string, n int) *audit.Entry {
	t.Helper()
	e, err := repo.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID:     runID,
		Timestamp: time.Now().UTC(),
		Category:  category,
		Payload:   json.RawMessage(fmt.Sprintf(`{"n":%d}`, n)),
	})
	if err != nil {
		t.Fatalf("AppendChained(%s): %v", category, err)
	}
	return e
}

// txRead runs ListForRunByCategoryTx inside WithTenant(account) on pool.
func txRead(t *testing.T, pool *pgxpool.Pool, account string, runID uuid.UUID, categories []string, limit int) []*audit.Entry {
	t.Helper()
	var got []*audit.Entry
	if err := postgres.WithTenant(context.Background(), pool, account, func(tx pgx.Tx) error {
		var err error
		got, err = audit.ListForRunByCategoryTx(context.Background(), tx, runID, categories, limit)
		return err
	}); err != nil {
		t.Fatalf("ListForRunByCategoryTx under account %q: %v", account, err)
	}
	return got
}

func seqsOf(es []*audit.Entry) []int64 {
	out := make([]int64, 0, len(es))
	for _, e := range es {
		out = append(out, e.Sequence)
	}
	return out
}

// TestListForRunByCategoryTx_MatchesPoolRead (U1b, W6): the tx-bound read
// returns the rows the pool read returns, in the same order and decoding,
// over a category SET; the limit bounds it; and its cross-account row runs
// under a NOSUPERUSER NOBYPASSRLS probe role so the audit_entries policy, not
// a superuser bypass, decides what each tenant sees.
func TestListForRunByCategoryTx_MatchesPoolRead(t *testing.T) {
	dbURL := pgtest.NewURL(t)
	ctx := context.Background()
	admin, err := postgres.Connect(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	t.Cleanup(admin.Close)
	repo := audit.NewPostgresRepository(admin)

	runID := makeRun(t, admin)
	other := makeRun(t, admin)
	for i, cat := range []string{"cat_a", "cat_b", "cat_c", "cat_a", "cat_b", "cat_a"} {
		txReadAppend(t, repo, runID, cat, i)
	}
	txReadAppend(t, repo, other, "cat_a", 99) // another run's row never leaks in

	var want []*audit.Entry
	for _, cat := range []string{"cat_a", "cat_b"} {
		es, err := repo.ListForRunByCategory(ctx, runID, cat)
		if err != nil {
			t.Fatalf("ListForRunByCategory(%s): %v", cat, err)
		}
		want = append(want, es...)
	}
	sort.Slice(want, func(i, j int) bool { return want[i].Sequence < want[j].Sequence })
	if len(want) != 5 {
		t.Fatalf("pool read = %d rows, want 5", len(want))
	}

	got := txRead(t, admin, "", runID, []string{"cat_a", "cat_b"}, 500)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tx read = %v, want the pool read %v (same rows, order and decoding)", seqsOf(got), seqsOf(want))
	}
	if got := txRead(t, admin, "", runID, []string{"cat_a", "cat_b"}, 2); !reflect.DeepEqual(seqsOf(got), seqsOf(want[:2])) {
		t.Fatalf("limit 2 = %v, want the first two by sequence %v", seqsOf(got), seqsOf(want[:2]))
	}

	t.Run("cross-account probe role", func(t *testing.T) {
		acctA, acctB := makeAccount(t, admin), makeAccount(t, admin)
		runB := makeRun(t, admin)
		if _, err := admin.Exec(ctx, `UPDATE runs SET account_id = $1 WHERE id = $2`, acctB, runB); err != nil {
			t.Fatalf("bind run to account B: %v", err)
		}
		bRows := []*audit.Entry{txReadAppend(t, repo, runB, "cat_a", 1), txReadAppend(t, repo, runB, "cat_b", 2)}
		for _, e := range bRows {
			if e.AccountID == nil || *e.AccountID != acctB {
				t.Fatalf("seeded row account = %v, want account B %s", e.AccountID, acctB)
			}
		}

		probe := newTxReadProbePool(t, ctx, admin, dbURL)
		if got := txRead(t, probe, acctA.String(), runB, []string{"cat_a", "cat_b"}, 500); len(got) != 0 {
			t.Errorf("tenant A read of account B's run = %v, want no rows (RLS)", seqsOf(got))
		}
		// The control row: the same role and query under tenant B sees B's
		// rows, so A's zero is the policy, not a missing grant.
		if got := txRead(t, probe, acctB.String(), runB, []string{"cat_a", "cat_b"}, 500); !reflect.DeepEqual(seqsOf(got), seqsOf(bRows)) {
			t.Errorf("tenant B read of its own run = %v, want %v", seqsOf(got), seqsOf(bRows))
		}
	})
}

// newTxReadProbePool creates a per-test NOSUPERUSER NOBYPASSRLS login role and
// returns a pool connected as it, after asserting the premise (the
// crewmessage newCrewProbePool shape).
func newTxReadProbePool(t *testing.T, ctx context.Context, admin *pgxpool.Pool, dbURL string) *pgxpool.Pool {
	t.Helper()
	role := "fh_audit_probe_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	const password = "fishhawk-audit-probe"
	for _, sql := range []string{
		fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD '%s' NOSUPERUSER NOBYPASSRLS", role, password),
		"GRANT USAGE ON SCHEMA public TO " + role,
		"GRANT SELECT ON ALL TABLES IN SCHEMA public TO " + role,
	} {
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, err := pgx.Connect(ctx, dbURL)
		if err != nil {
			return // best-effort: the per-test database is dropped regardless
		}
		defer func() { _ = c.Close(ctx) }()
		_, _ = c.Exec(ctx, "DROP OWNED BY "+role)
		_, _ = c.Exec(ctx, "DROP ROLE IF EXISTS "+role)
	})
	u, err := url.Parse(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, password)
	probe, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatalf("connect probe: %v", err)
	}
	t.Cleanup(probe.Close)
	var super, bypass bool
	if err := probe.QueryRow(ctx, `SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).
		Scan(&super, &bypass); err != nil {
		t.Fatal(err)
	}
	if super || bypass {
		t.Fatalf("probe rolsuper=%v rolbypassrls=%v, want false/false", super, bypass)
	}
	return probe
}

// TestListForRunByCategoryTx_RefusesNonPositiveLimit: a non-positive limit,
// an empty or nil category list and a nil transaction are refused with
// ErrTxReadRefused before any query. The calls run on a REAL transaction over
// a run that has matching rows, so a deleted guard would run the query and
// answer rows or a database error, never the sentinel.
func TestListForRunByCategoryTx_RefusesNonPositiveLimit(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := audit.NewPostgresRepository(pool)
	runID := makeRun(t, pool)
	txReadAppend(t, repo, runID, "cat_a", 1)
	ctx := context.Background()

	cases := []struct {
		name       string
		categories []string
		limit      int
	}{
		{"zero limit", []string{"cat_a"}, 0},
		{"negative limit", []string{"cat_a"}, -1},
		{"empty categories", []string{}, 10},
		{"nil categories", nil, 10},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []*audit.Entry
			err := postgres.WithTenant(ctx, pool, "", func(tx pgx.Tx) error {
				var err error
				got, err = audit.ListForRunByCategoryTx(ctx, tx, runID, tc.categories, tc.limit)
				return err
			})
			if !errors.Is(err, audit.ErrTxReadRefused) || got != nil {
				t.Fatalf("got (%v, %v), want (nil, ErrTxReadRefused)", seqsOf(got), err)
			}
		})
	}
	t.Run("nil transaction", func(t *testing.T) {
		if got, err := audit.ListForRunByCategoryTx(ctx, nil, runID, []string{"cat_a"}, 10); !errors.Is(err, audit.ErrTxReadRefused) || got != nil {
			t.Fatalf("got (%v, %v), want (nil, ErrTxReadRefused)", seqsOf(got), err)
		}
	})
}

// TestListForRunByCategoryTx_NoPoolAcquire (U1c): on a ONE-connection pool
// whose only connection the caller's transaction holds, the read completes:
// it runs on the transaction and never waits for a pool connection.
func TestListForRunByCategoryTx_NoPoolAcquire(t *testing.T) {
	dbURL := pgtest.NewURL(t)
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	repo := audit.NewPostgresRepository(pool)
	runID := makeRun(t, pool)
	txReadAppend(t, repo, runID, "cat_a", 1)

	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var got []*audit.Entry
	if err := postgres.WithTenant(rctx, pool, "", func(tx pgx.Tx) error {
		var err error
		got, err = audit.ListForRunByCategoryTx(rctx, tx, runID, []string{"cat_a"}, 10)
		return err
	}); err != nil {
		t.Fatalf("read on the only connection's tx: %v (a pool acquire would wait out the 2s bound)", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d rows, want 1", len(got))
	}
}
