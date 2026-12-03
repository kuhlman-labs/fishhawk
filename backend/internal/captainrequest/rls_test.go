package captainrequest

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

const pgInsufficientPrivilege = "42501"

// TestCaptainRequests_RLSIsolation proves 0128's tenant policy at the database,
// through the Store, under a purpose-created NOSUPERUSER NOBYPASSRLS probe
// role: the admin role is a superuser and bypasses RLS even under FORCE, so a
// test run under it would pass with zero enforcement.
//
// MECHANISM: account B's row exists BEFORE the probe reads (seeded through the
// admin pool), so absent the USING predicate the same List returns it. An
// untenanted row stays visible to every tenant (the #1829 window), and an
// unset app.account_id sees ONLY it.
// COUNTERFACTUAL: replace the policy's USING / WITH CHECK with (true) -> the
// read assertions and the 42501 assertion go red.
func TestCaptainRequests_RLSIsolation(t *testing.T) {
	dbURL := pgtest.NewURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	admin, err := postgres.Connect(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	t.Cleanup(admin.Close)

	accts := newAccounts(t, admin, 2)
	accountA, accountB := accts[0], accts[1]
	adminStore := NewStore(admin)
	for _, r := range []Row{
		openRow(11, &accountA, KindDecision, 1, "o/r", "agent:a"),
		openRow(12, &accountB, KindDecision, 1, "o/r", "agent:b"),
		openRow(13, nil, KindDecision, 1, "o/r", "agent:n"),
	} {
		if err := adminStore.Insert(ctx, r); err != nil {
			t.Fatalf("seed %d: %v", r.RaisedSequence, err)
		}
	}

	probe := newProbePool(t, ctx, admin, dbURL)
	read := func(account string) string {
		t.Helper()
		var got []Row
		if err := postgres.WithTenant(ctx, probe, account, func(tx pgx.Tx) error {
			var err error
			got, err = NewStore(tx).List(ctx, ListFilter{AnyAccount: true})
			return err
		}); err != nil {
			t.Fatalf("list under account %q: %v", account, err)
		}
		var seqs []int64
		for _, r := range got {
			seqs = append(seqs, r.RaisedSequence)
		}
		return fmt.Sprint(seqs)
	}
	if got := read(accountA.String()); got != "[11 13]" {
		t.Errorf("probe under account A sees %s, want [11 13] (own row + untenanted)", got)
	}
	if got := read(accountB.String()); got != "[12 13]" {
		t.Errorf("probe under account B sees %s, want [12 13]", got)
	}
	if got := read(""); got != "[13]" {
		t.Errorf("probe with no account sees %s, want [13] (fail closed to untenanted rows)", got)
	}

	// Get is filtered too: A cannot read B's row by its key.
	if err := postgres.WithTenant(ctx, probe, accountA.String(), func(tx pgx.Tx) error {
		_, err := NewStore(tx).Get(ctx, &accountB, ID{KindDecision, 1})
		return err
	}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get(B's row) under account A err = %v, want ErrNotFound", err)
	}

	// A write of account B's row from account A's session is refused.
	err = postgres.WithTenant(ctx, probe, accountA.String(), func(tx pgx.Tx) error {
		return NewStore(tx).Upsert(ctx, openRow(14, &accountB, KindAction, 1, "o/r", "agent:a"))
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != pgInsufficientPrivilege {
		t.Errorf("cross-account upsert err = %v, want SQLSTATE %s", err, pgInsufficientPrivilege)
	}
}

// TestRebuild_TenantScopedTruncateKeepsOtherAccounts pins Rebuild's Truncate
// under a NOSUPERUSER NOBYPASSRLS probe role: a call scoped to account A, and
// a call with no app.account_id, each delete and re-create only the rows
// they can see, so account B's row survives both and the index after equals
// the index before.
// MECHANISM: the probe is GRANTED TRUNCATE on captain_requests, so a
// whole-table TRUNCATE would succeed rather than fail on privilege; the
// assertion is on the surviving rows, not on an error.
// COUNTERFACTUAL: make Store.Truncate issue `TRUNCATE captain_requests` ->
// the account-A call wipes B's row (and the no-account call wipes A's) ->
// the index differs from before -> red.
func TestRebuild_TenantScopedTruncateKeepsOtherAccounts(t *testing.T) {
	dbURL := pgtest.NewURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	admin, err := postgres.Connect(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	t.Cleanup(admin.Close)

	accts := newAccounts(t, admin, 2)
	accountA, accountB := accts[0], accts[1]
	seedEntry(t, admin, &accountA, CategoryRaised, "agent:a", testBase, raisedJSON("o/r", KindAction, 1))
	seedEntry(t, admin, &accountB, CategoryRaised, "agent:b", testBase, raisedJSON("o/r", KindAction, 1))
	seedEntry(t, admin, nil, CategoryRaised, "agent:n", testBase, raisedJSON("o/r", KindAction, 1))
	if _, err := Rebuild(ctx, admin, RebuildOptions{Truncate: true, Logger: quietLogger}); err != nil {
		t.Fatalf("admin rebuild: %v", err)
	}
	before := listAll(t, admin)
	if len(before) != 3 {
		t.Fatalf("precondition: admin rebuild = %d rows, want 3 (A, B, untenanted)", len(before))
	}

	probe := newProbePool(t, ctx, admin, dbURL)
	var role string
	if err := probe.QueryRow(ctx, `SELECT current_user`).Scan(&role); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "GRANT TRUNCATE ON captain_requests TO "+role); err != nil {
		t.Fatalf("grant truncate: %v", err)
	}
	for _, account := range []string{accountA.String(), ""} {
		var stats RebuildStats
		if err := postgres.WithTenant(ctx, probe, account, func(tx pgx.Tx) error {
			var err error
			stats, err = Rebuild(ctx, tx, RebuildOptions{Truncate: true, Logger: quietLogger})
			return err
		}); err != nil {
			t.Fatalf("probe rebuild under account %q: %v", account, err)
		}
		wantRows := 2 // own + untenanted
		if account == "" {
			wantRows = 1
		}
		if stats.RowsUpserted != wantRows {
			t.Errorf("probe rebuild under account %q upserted %d rows, want %d", account, stats.RowsUpserted, wantRows)
		}
		if after := listAll(t, admin); !reflect.DeepEqual(after, before) {
			t.Errorf("index after a probe rebuild under account %q:\n%+v\nwant the index before:\n%+v", account, after, before)
		}
	}
}

// newProbePool creates a per-test NOSUPERUSER NOBYPASSRLS login role and
// returns a pool connected as it (crewmessage's newCrewProbePool shape).
func newProbePool(t *testing.T, ctx context.Context, admin *pgxpool.Pool, dbURL string) *pgxpool.Pool {
	t.Helper()
	role := "fh_cr_probe_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	const password = "fishhawk-cr-probe"
	for _, sql := range []string{
		fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD '%s' NOSUPERUSER NOBYPASSRLS", role, password),
		"GRANT USAGE ON SCHEMA public TO " + role,
		"GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO " + role,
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

	// Premise guard: a superuser or BYPASSRLS probe would pass vacuously.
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
