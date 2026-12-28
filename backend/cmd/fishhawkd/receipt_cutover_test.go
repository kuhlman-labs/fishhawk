package main

import (
	"context"
	"io/fs"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// A journal version alone cannot distinguish the two states in ADR-179.
// Take one unfiltered snapshot on a fresh session at each boundary. Like
// receiptcutover's baseline, look for any tracker binding, even disabled.
func inertReceiptJournal(t *testing.T, dsn string, version int, listening bool) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(10*time.Second))
	defer cancel()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect receipt observer: %T", err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, "SET row_security = off; SET search_path = pg_catalog, pg_temp"); err != nil {
		t.Fatal(err)
	}
	var xmin string
	var clean, seed, empty, barriers, detached, connected bool
	err = c.QueryRow(ctx, `
		SELECT (SELECT xmin::text FROM public.schema_migrations),
			(SELECT version = $1 AND NOT dirty FROM public.schema_migrations),
			(SELECT singleton IS TRUE AND cursor_id IS NULL FROM public.receipt_expiry_progress),
			NOT EXISTS (SELECT FROM public.operator_action_receipts)
				AND NOT EXISTS (SELECT FROM public.run_terminal_clocks)
				AND NOT EXISTS (SELECT FROM public.receipt_cutover_observation),
			(SELECT count(*) = 3 FROM pg_constraint c JOIN pg_class r ON r.oid = c.conrelid
				WHERE r.oid IN ('public.operator_action_receipts'::regclass,
					'public.run_terminal_clocks'::regclass, 'public.receipt_cutover_observation'::regclass)
				AND c.conname = r.relname || '_inert' AND c.contype = 'c'
				AND c.convalidated AND pg_get_constraintdef(c.oid) = 'CHECK (false)'),
			NOT EXISTS (SELECT FROM pg_trigger
				WHERE tgfoid = 'public.fishhawk_track_run_terminal_clock()'::regprocedure
				OR (tgrelid = 'public.runs'::regclass AND tgname = 'track_terminal')),
			EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database()
				AND application_name = 'receipt-inert-daemon' AND pid <> pg_backend_pid())`, version).
		Scan(&xmin, &clean, &seed, &empty, &barriers, &detached, &connected)
	if err != nil {
		t.Fatalf("read inert state at %d: %v", version, err)
	}
	t.Logf("observer=%d expected version=%d journal xmin=%s", c.PgConn().PID(), version, xmin)
	if !clean || !seed || !empty || !barriers || !detached {
		t.Errorf("want inert database at %d: clean=%t seed=%t empty=%t barriers=%t detached=%t",
			version, clean, seed, empty, barriers, detached)
	}
	if listening && !connected {
		t.Error("no daemon connection on the observed clone after DBPing")
	}
	return xmin
}

func TestServe_ReceiptCutoverInert(t *testing.T) {
	// Keep a developer's daemon configuration out of this real boot.
	for _, entry := range os.Environ() {
		if key, _, _ := strings.Cut(entry, "="); strings.HasPrefix(key, "FISHHAWKD_") {
			t.Setenv(key, "")
		}
	}
	dsn := pgtest.NewURL(t)
	// The clone already starts at tip. Rewind later files so the first
	// migrate command actually upgrades the 0139 boundary.
	files, err := fs.Glob(postgres.Migrations(), "*.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	var tip int
	for _, name := range files {
		prefix, _, _ := strings.Cut(name, "_")
		n, err := strconv.Atoi(prefix)
		if err != nil {
			t.Fatal(err)
		}
		tip = max(tip, n)
		if n > 139 {
			if err := postgres.MigrateDown(dsn); err != nil {
				t.Fatalf("rewind clone: %T", err)
			}
		}
	}
	if tip <= 139 {
		t.Fatal("missing post-0139 upgrade")
	}
	inertReceiptJournal(t, dsn, 139, false)
	migrate := func() string {
		t.Helper()
		var log strings.Builder
		code := run([]string{"migrate", "up", "--db", dsn}, &log)
		if code != exitOK || !strings.Contains(log.String(), "migrate up complete") {
			t.Fatalf("migrate up did not complete, exit=%d", code)
		}
		return inertReceiptJournal(t, dsn, tip, false)
	}
	journal := migrate()
	if got := migrate(); got != journal {
		t.Errorf("repeat rewrote journal xmin %s to %s", journal, got)
	}

	// Tag just the daemon pool. Preserve pgtest's socket and session options.
	daemon, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse clone URL: %T", err)
	}
	q := daemon.Query()
	q.Set("application_name", "receipt-inert-daemon")
	daemon.RawQuery = q.Encode()
	cfg := captureServerConfig(t)
	var listening bool
	code, log, constructed := serveUntil(t, func(string) bool {
		listening = true
		// A subtest lets serveUntil cancel and join runServe even if the
		// observer fails. Ping the real pool before looking for its session.
		t.Run("listening", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), timescale.D(10*time.Second))
			defer cancel()
			if cfg.DBPing == nil || cfg.DBPing(ctx) != nil {
				t.Fatal("listening daemon has no working database pool")
			}
			if got := inertReceiptJournal(t, dsn, tip, true); got != journal {
				t.Errorf("startup rewrote journal xmin %s to %s", journal, got)
			}
		})
		return true
	}, "--db", daemon.String())
	if !constructed || !listening || code != exitOK || !strings.Contains(log, "shutdown complete") {
		t.Fatalf("want normal daemon lifecycle: constructed=%t listening=%t exit=%d", constructed, listening, code)
	}
	t.Run("shutdown", func(t *testing.T) {
		if got := inertReceiptJournal(t, dsn, tip, false); got != journal {
			t.Errorf("shutdown rewrote journal xmin %s to %s", journal, got)
		}
	})
}
