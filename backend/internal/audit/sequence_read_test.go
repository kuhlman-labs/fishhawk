package audit_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

// seqFixture seeds audit rows across account partitions and both chains for
// the sequence read (README.md, "Sequence read").
type seqFixture struct {
	t     *testing.T
	pool  *pgxpool.Pool
	audit audit.Repository
}

func newSeqFixture(t *testing.T, pool *pgxpool.Pool) *seqFixture {
	return &seqFixture{t: t, pool: pool, audit: audit.NewPostgresRepository(pool)}
}

func (f *seqFixture) account() *uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, id, "acct-"+id.String()[:8]); err != nil {
		f.t.Fatalf("insert account: %v", err)
	}
	return &id
}

func (f *seqFixture) run(acct *uuid.UUID) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, account_id)
		 VALUES ($1, 'o/r', 'feature_change', 'sha', 'cli', 'pending', $2)`, id, acct); err != nil {
		f.t.Fatalf("insert run: %v", err)
	}
	return id
}

// appendRun appends a run-chain row; subject "" appends without an actor.
func (f *seqFixture) appendRun(runID uuid.UUID, category, subject string) *audit.Entry {
	f.t.Helper()
	p := audit.ChainAppendParams{RunID: runID, Timestamp: time.Now().UTC(), Category: category, Payload: json.RawMessage(`{}`)}
	if subject != "" {
		k := audit.ActorAgent
		p.ActorKind, p.ActorSubject = &k, &subject
	}
	e, err := f.audit.AppendChained(context.Background(), p)
	if err != nil {
		f.t.Fatalf("AppendChained: %v", err)
	}
	return e
}

// appendGlobal appends a global-chain row in acct's partition (nil:
// untenanted).
func (f *seqFixture) appendGlobal(acct *uuid.UUID, category string) *audit.Entry {
	f.t.Helper()
	e, err := f.audit.AppendGlobalChained(context.Background(), audit.GlobalChainAppendParams{
		Timestamp: time.Now().UTC(), Category: category, Payload: json.RawMessage(`{}`), AccountID: acct,
	})
	if err != nil {
		f.t.Fatalf("AppendGlobalChained: %v", err)
	}
	return e
}

// pageAll pages the read from After 0 until a short page, bounded so a
// cursor that never advances fails instead of hanging.
func pageAll(t *testing.T, r audit.SequenceReader, p audit.SequenceReadParams, maxPages int) []*audit.Entry {
	t.Helper()
	var out []*audit.Entry
	for range maxPages {
		page, err := r.ReadAfterSequence(context.Background(), p)
		if err != nil {
			t.Fatalf("ReadAfterSequence(%+v): %v", p, err)
		}
		out = append(out, page...)
		if len(page) < p.Limit {
			return out
		}
		p.After = page[len(page)-1].Sequence
	}
	t.Fatalf("sequence paging did not reach a short page within %d pages (%d rows read)", maxPages, len(out))
	return nil
}

// TestReadAfterSequence_AscendingPagesComplete pins the keyset paging: from
// After 0 at Limit 500, every row of the asked categories, over both chains
// and every account partition, is returned exactly once in ascending
// sequence order, and no other category leaks in.
func TestReadAfterSequence_AscendingPagesComplete(t *testing.T) {
	pool := pgtest.NewPool(t)
	f := newSeqFixture(t, pool)
	a, b := f.account(), f.account()
	runs := []uuid.UUID{f.run(a), f.run(b), f.run(nil)}
	partitions := []*uuid.UUID{a, b, nil}
	cats := []string{"seq_test_a", "seq_test_b", "seq_test_c"}
	want := map[uuid.UUID]bool{}
	for i := range 1200 {
		// Category, partition and chain vary independently, so every
		// matching category spans every partition and both chains.
		cat, part := cats[i%len(cats)], (i/len(cats))%len(partitions)
		var e *audit.Entry
		if (i/(len(cats)*len(partitions)))%4 == 3 {
			e = f.appendGlobal(partitions[part], cat)
		} else {
			e = f.appendRun(runs[part], cat, "")
		}
		if cat != "seq_test_c" {
			want[e.ID] = true
		}
	}
	r := audit.NewSequenceReader(pool)
	got := pageAll(t, r, audit.SequenceReadParams{Categories: cats[:2], Limit: 500}, 10)
	if len(got) != len(want) {
		t.Fatalf("read %d rows, want %d (every matching row exactly once)", len(got), len(want))
	}
	seen := map[uuid.UUID]bool{}
	var accts, chains = map[string]bool{}, map[bool]bool{}
	for i, e := range got {
		if !want[e.ID] {
			t.Fatalf("row %s (category %s) is not a matching row", e.ID, e.Category)
		}
		if seen[e.ID] {
			t.Fatalf("row %s returned twice", e.ID)
		}
		seen[e.ID] = true
		if i > 0 && got[i-1].Sequence >= e.Sequence {
			t.Fatalf("rows %d and %d out of ascending order: %d then %d", i-1, i, got[i-1].Sequence, e.Sequence)
		}
		accts[fmt.Sprint(e.AccountID)] = true
		chains[e.RunID == nil] = true
	}
	if len(accts) != 3 || len(chains) != 2 {
		t.Fatalf("read covered %d account partitions and %d chains, want 3 and 2", len(accts), len(chains))
	}
}

// TestReadAfterSequence_ActorPrefix pins the actor-subject prefix filter:
// only rows whose actor_subject starts with the prefix return.
func TestReadAfterSequence_ActorPrefix(t *testing.T) {
	pool := pgtest.NewPool(t)
	f := newSeqFixture(t, pool)
	runID := f.run(nil)
	want := map[uuid.UUID]bool{}
	for i := range 20 {
		subject := "user:alice"
		if i%2 == 0 {
			subject = "watch/o/r#" + fmt.Sprint(i)
		}
		e := f.appendRun(runID, "seq_test_prefix", subject)
		if i%2 == 0 {
			want[e.ID] = true
		}
	}
	f.appendRun(runID, "seq_test_prefix", "") // no actor: never matches a prefix
	got := pageAll(t, audit.NewSequenceReader(pool), audit.SequenceReadParams{
		Categories: []string{"seq_test_prefix"}, ActorSubjectPrefix: "watch/", Limit: 7,
	}, 10)
	if len(got) != len(want) {
		t.Fatalf("read %d rows, want the %d watch/ rows only", len(got), len(want))
	}
	for _, e := range got {
		if !want[e.ID] {
			t.Fatalf("row %s (actor %v) does not start with watch/", e.ID, e.ActorSubject)
		}
	}
}

// TestReadAfterSequence_InvalidParams pins the pre-database refusal: every
// malformed read is ErrInvalidSequenceParams with a nil pool, so none
// reaches the database.
func TestReadAfterSequence_InvalidParams(t *testing.T) {
	r := audit.NewSequenceReader(nil)
	seventeen := make([]string, 17)
	for i := range seventeen {
		seventeen[i] = fmt.Sprintf("c%d", i)
	}
	ok := []string{"c"}
	for name, p := range map[string]audit.SequenceReadParams{
		"no categories":  {Limit: 1},
		"17 categories":  {Categories: seventeen, Limit: 1},
		"empty category": {Categories: []string{"c", ""}, Limit: 1},
		"limit 0":        {Categories: ok, Limit: 0},
		"limit 1001":     {Categories: ok, Limit: audit.SequenceReadMaxLimit + 1},
		"after -1":       {Categories: ok, Limit: 1, After: -1},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := r.ReadAfterSequence(context.Background(), p)
			if !errors.Is(err, audit.ErrInvalidSequenceParams) {
				t.Fatalf("ReadAfterSequence(%+v) = (%v, %v), want ErrInvalidSequenceParams", p, got, err)
			}
			if got != nil {
				t.Fatalf("refused read returned %v, want nil", got)
			}
		})
	}
}

// TestReadAfterSequence_ProbeRoleFailsClosed pins the C3 contract: under a
// NOSUPERUSER NOBYPASSRLS role the read ERRORS (SQLSTATE 42501, raised by
// the row-security policy because row_security is off) and never returns a
// silently filtered list. With row_security on, the audit_entries policy
// would filter the tenanted rows away for a probe with no tenant set.
func TestReadAfterSequence_ProbeRoleFailsClosed(t *testing.T) {
	dbURL := pgtest.NewURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	admin, err := postgres.Connect(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	t.Cleanup(admin.Close)
	f := newSeqFixture(t, admin)
	a, b := f.account(), f.account()
	f.appendRun(f.run(a), "seq_test_probe", "")
	f.appendRun(f.run(b), "seq_test_probe", "")
	f.appendGlobal(nil, "seq_test_probe")

	probe := newSeqProbePool(ctx, t, admin, dbURL)
	got, err := audit.NewSequenceReader(probe).ReadAfterSequence(ctx, audit.SequenceReadParams{
		Categories: []string{"seq_test_probe"}, Limit: 100,
	})
	if err == nil {
		t.Fatalf("sequence read under an RLS-subject role = (%d rows, nil), want an error (fail closed, never a filtered list)", len(got))
	}
	if got != nil {
		t.Fatalf("failed read returned %d rows, want nil", len(got))
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" || !strings.Contains(pgErr.Message, "row-level security") {
		t.Fatalf("sequence read error = %v; want SQLSTATE 42501 raised by the row-level security policy", err)
	}
}

// newSeqProbePool is a local copy of allstop_test.go's newProbePool (test
// helpers do not cross packages): a NOSUPERUSER NOBYPASSRLS login with
// SELECT on every table, so the audit_entries policy applies to it.
func newSeqProbePool(ctx context.Context, t *testing.T, admin *pgxpool.Pool, dbURL string) *pgxpool.Pool {
	t.Helper()
	role := "fh_seq_probe_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	const password = "fishhawk-seq-probe"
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
			return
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
	if err := probe.QueryRow(ctx, `SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).Scan(&super, &bypass); err != nil {
		t.Fatal(err)
	}
	if super || bypass {
		t.Fatalf("probe rolsuper=%v rolbypassrls=%v, want false/false", super, bypass)
	}
	return probe
}
