package postgres_test

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	rundb "github.com/kuhlman-labs/fishhawk/backend/internal/run/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

type keySession struct {
	*pgx.Conn
	notices int
}

// Inputs, Matrix and Transactions each own this clone and its sessions.
// Reuse the sessions across driver cycles. After pg16Open's cleanups, check
// for exit by database, PID and login before dropping the clone.
func keyFixture(t *testing.T) (string, func() *keySession) {
	t.Helper()
	dsn := pgtest.NewURL(t)
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid occupancy fixture URL")
	}
	var sessions []*pgx.Conn
	t.Cleanup(func() {
		ctx, cancel := pg16Context()
		defer cancel()
		pg16WaitForExit(t, pg16Open(t, ctx, cfg), sessions)
	})
	return dsn, func() *keySession {
		s := new(keySession)
		c := cfg.Copy()
		c.OnNotice = func(*pgconn.PgConn, *pgconn.Notice) { s.notices++ }
		s.Conn = pg16Open(t, t.Context(), c)
		sessions = append(sessions, s.Conn)
		if !repositoryValue[bool](t, s.Conn, `SELECT pg_backend_pid()=$1 AND current_database()=$2
			AND current_user=$3 AND session_user=current_user AND current_setting('server_version_num')='160016'
			AND current_setting('transaction_isolation')='read committed' AND rolbypassrls
			FROM pg_roles WHERE rolname=current_user`, s.PgConn().PID(), cfg.Database, cfg.User) {
			t.Fatal("wrong PG16 occupancy session")
		}
		return s
	}
}

// Extended protocol admits just one statement and result. Drain the whole
// result, including errors after rows. Never print diagnostics or inputs.
func (s *keySession) query(t *testing.T, sql string, args ...any) string {
	t.Helper()
	params := make([][]byte, len(args))
	types := make([]uint32, len(args))
	for i, v := range args {
		types[i] = pgtype.TextOID
		if v != nil {
			params[i] = []byte(v.(string))
		}
	}
	before := s.notices
	r := s.PgConn().ExecParams(t.Context(), sql, params, types, nil, nil).Read()
	if r.Err != nil {
		var pg *pgconn.PgError
		if s.notices != before || len(r.Rows) != 0 || !errors.As(r.Err, &pg) {
			t.Fatalf("unexpected result, notice or client failure: %s", pg16ErrorCode(r.Err))
		}
		if (pg.Code == "22023" && pg.Message != "invalid occupancy input") ||
			(pg.Code == "42601" && pg.Message != "cannot insert multiple commands into a prepared statement") ||
			(pg.Code == "55000" && pg.Message != "occupancy check unavailable") {
			t.Fatal("wrong occupancy diagnostic")
		}
		return pg.Code
	}
	if len(r.Rows) != 1 || r.CommandTag.String() != "SELECT 1" {
		return "row count"
	}
	if len(r.FieldDescriptions) != 1 || len(r.Rows[0]) != 1 || r.FieldDescriptions[0].DataTypeOID != pgtype.BoolOID {
		return "column shape"
	}
	if r.Rows[0][0] == nil {
		return "NULL"
	}
	raw := string(r.Rows[0][0])
	if raw != "t" && raw != "f" {
		t.Fatal("bad boolean encoding")
	}
	answer := strconv.FormatBool(raw == "t")
	if s.notices != before {
		return "notice with " + answer
	}
	return answer
}

func keyDiff(got, want string) string {
	if got == want {
		return ""
	}
	return got + " instead of " + want
}

func (s *keySession) pair(t *testing.T, repo, key any, start, legacy string) {
	t.Helper()
	for i, want := range []string{start, legacy} {
		fn := keyFunctions[i]
		if diff := keyDiff(s.query(t, "SELECT "+fn+keyBinds, repo, key), want); diff != "" {
			t.Fatalf("%s: %s", fn, diff)
		}
	}
}

type keyEdit struct{ id, from, to string }

func (e keyEdit) trial(t *testing.T, dsn, fn, want, red string, call func() string) {
	t.Helper()
	m := keyFiles(t)
	variant := m.editFunction(t, m.pairs(t), fn, e.from, e.to)
	// The persistent probe session is independent of the migration driver.
	m.trial(t, dsn, e.id+" "+fn, keyDiff(red, want), variant, func(*pgx.Conn) string {
		return keyDiff(call(), want)
	})
}

// A valid, independently referenced retry is the first row attempted.
// Remove only the inert constraint, only on this test's private clone.
func keyLift(t *testing.T, db *pgx.Conn) op137Row {
	t.Helper()
	row := keyTarget(t, db, keyHome)
	row["idempotency_key"] = "Retry"
	op137Deny(t, db, row)
	op137CheckInert(t, db)
	repositoryExec(t, db, op137RemoveBarrier)
	repositoryExec(t, db, op137Insert, row)
	op137CheckRow(t, db, row)
	return row
}

func keyTarget(t *testing.T, db *pgx.Conn, repo string) op137Row {
	t.Helper()
	row := op137Valid(t, db)
	repositoryExec(t, db, "UPDATE public.runs SET repo=$1 WHERE id=$2", repo, row["target_run_id"])
	return row
}

func keyReceipt(t *testing.T, db *pgx.Conn, base op137Row, key any) uuid.UUID {
	t.Helper()
	id := uuid.New()
	row := opDecWith(base, op137Row{"id": id, "idempotency_key": key})
	repositoryExec(t, db, op137Insert, row)
	op137CheckRow(t, db, row)
	return id
}

func keyLookup(t *testing.T, db *pgx.Conn, repo, key string, hit bool) {
	t.Helper()
	run, err := rundb.New(db).GetRunByIdempotencyKey(t.Context(), rundb.GetRunByIdempotencyKeyParams{
		Repo: repo, IdempotencyKey: &key,
	})
	if !hit && errors.Is(err, pgx.ErrNoRows) {
		return
	}
	if !hit || err != nil || run.Repo != repo || run.IdempotencyKey == nil || *run.IdempotencyKey != key {
		t.Fatal("unexpected GetRunByIdempotencyKey result")
	}
}

const keyRefuse = ` THEN
        RAISE EXCEPTION 'invalid occupancy input' USING ERRCODE = '22023';
    END IF;`

const keyEdge = "OR pg_catalog.octet_length($2) <> pg_catalog.octet_length(pg_catalog.btrim($2, whitespace))"

func TestReceiptKeyInputs(t *testing.T) {
	t.Parallel()
	dsn, connect := keyFixture(t)
	s := connect()
	db := s.Conn
	keyLift(t, db)
	const spaces = " \t\n\v\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000"
	// Pair every malformed value with itself, plus the clean binding a
	// silently normalizing implementation would reach.
	const repo = "Inputs"
	keySeed(t, db, "", "clean")
	keySeed(t, db, repo, "clean")
	keyLookup(t, db, "", "clean", true)
	s.pair(t, repo, "clean", "true", "true")
	bad := []string{"", spaces}
	for _, ch := range spaces {
		bad = append(bad, string(ch)+"clean", "clean"+string(ch))
	}
	repositoryExec(t, db, `INSERT INTO public.runs(id,repo,idempotency_key,workflow_id,workflow_sha,trigger_source)
		SELECT gen_random_uuid(),$1,k,'wf','sha','cli' FROM unnest($2::text[]) k`, repo, bad)
	for _, k := range bad {
		keyLookup(t, db, repo, k, true)
		s.pair(t, repo, k, "22023", "22023")
	}
	for _, p := range [][2]any{{nil, "clean"}, {repo, nil}, {nil, nil}, {"", "clean"}} {
		s.pair(t, p[0], p[1], "22023", "22023")
	}
	for _, fn := range keyFunctions {
		if s.query(t, "SELECT "+fn+"($1::text)", repo) != "42883" ||
			s.query(t, "SELECT "+fn+"($1::text,$2::text,$3::text)", repo, "clean", "extra") != "42883" {
			t.Fatalf("%s: unexpected arity resolution", fn)
		}
	}

	// Exercise the actual unique index: differing spellings coexist, an
	// exact repeat must collide with 0011, and sqlc must return exact bytes.
	for _, p := range [][2]string{
		{"   ", "internal spaces"}, {"a 'quoted'/名", "MiXeD,\"':!?"},
		{"Café", "accent"}, {"Cafe\u0301", "accent"}, {"bytes", "\u200bzero\ufeff"},
		{"bytes", "Case"}, {"bytes", "case"}, {"bytes", "é"}, {"bytes", "e\u0301"},
		{"bytes", strings.Repeat("k", 1025)},
	} {
		keyLookup(t, db, p[0], p[1], false)
		s.pair(t, p[0], p[1], "false", "false")
		keySeed(t, db, p[0], p[1])
		keyLookup(t, db, p[0], p[1], true)
		s.pair(t, p[0], p[1], "true", "true")
		repositoryReject(t, db, "23505", "runs_idempotency_key_repo_idx",
			`INSERT INTO public.runs(id,repo,idempotency_key,workflow_id,workflow_sha,trigger_source)
			VALUES ($1,$2,$3,'wf','sha','cli')`, uuid.New(), p[0], p[1])
	}
	spaceTarget := keyTarget(t, db, "   ")
	for _, k := range []string{"A 'quoted' 名", "a 'quoted' 名", "é", "e\u0301", "\u200bzero\ufeff"} {
		s.pair(t, "   ", k, "false", "false")
		keyReceipt(t, db, spaceTarget, k)
		s.pair(t, "   ", k, "true", "false")
	}
	for i, spellings := range [][2]string{{" Org/Repo ", "Org/Repo"}, {"Org/Repo", " Org/Repo "}} {
		stored, other := spellings[0], spellings[1]
		k := fmt.Sprintf("run%d", i)
		keySeed(t, db, stored, k)
		keyLookup(t, db, stored, k, true)
		keyLookup(t, db, other, k, false)
		s.pair(t, stored, k, "true", "true")
		s.pair(t, other, k, "false", "false")
		k = fmt.Sprintf("receipt%d", i)
		keyReceipt(t, db, keyTarget(t, db, stored), k)
		s.pair(t, stored, k, "true", "false")
		s.pair(t, other, k, "false", "false")
	}
	for _, fn := range keyFunctions {
		for _, tc := range []struct {
			keyEdit
			repo, key any
			red       string
		}{
			{keyEdit{"D1", "$1 IS NULL", "false"}, nil, "clean", "false"},
			{keyEdit{"D2", "$2 IS NULL", "false"}, repo, nil, "false"},
			{keyEdit{"D3", "pg_catalog.octet_length($1) = 0", "false"}, "", "clean", "true"},
			{keyEdit{"D4", "pg_catalog.octet_length($2) = 0", "false"}, repo, "", "true"},
			{keyEdit{"D5", keyEdge, ""}, repo, "\u3000clean", "true"},
			{keyEdit{"D6", "CALLED ON NULL INPUT", "STRICT"}, nil, "clean", "NULL"},
			{keyEdit{"trim-key", keyEdge + keyRefuse, keyRefuse + " $2 := pg_catalog.btrim($2, whitespace);"}, repo, "clean ", "true"},
		} {
			tc.trial(t, dsn, fn, "22023", tc.red, func() string {
				return s.query(t, "SELECT "+fn+keyBinds, tc.repo, tc.key)
			})
		}
		edit := keyEdit{"trim-run-repo", "r.repo = $1", "r.repo = pg_catalog.btrim($1, whitespace)"}
		edit.trial(t, dsn, fn, "false", "true", func() string {
			return s.query(t, "SELECT "+fn+keyBinds, " Org/Repo ", "run1")
		})
	}
	edit := keyEdit{"trim-target-repo", "target.repo = $1", "target.repo = pg_catalog.btrim($1, whitespace)"}
	edit.trial(t, dsn, keyStart, "false", "true", func() string {
		return s.query(t, "SELECT "+keyStart+keyBinds, " Org/Repo ", "receipt1")
	})
}

const (
	keyHome    = "Home"
	keyAway    = "Away"
	keyUnkeyed = "Unkeyed"
)

type keyCase struct {
	repo, key     string
	start, legacy bool
}

// The privilege tests can replay these same expectations from each tenant
// and without a tenant. The start is owned by A, the recovery by B. The
// home receipt target is accountless, the away target belongs to B.
type keyMatrix struct {
	accountA, accountB uuid.UUID
	cases              []keyCase
}

func keyQueued(base op137Row) op137Row {
	return opDecWith(base, op137Row{
		"verb": "dispatch", "disposition": "queued", "result_state": "queued", "dispatch_attempt_id": uuid.New(),
	})
}

func keyRefused(base op137Row) op137Row {
	return opDecWith(base, op137Row{
		"disposition": "refused", "result_state": nil, "refusal_code": "retry_not_applicable",
		"decided_at": time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC),
	})
}

func seedKeyMatrix(t *testing.T, db *pgx.Conn) keyMatrix {
	t.Helper()
	home := keyLift(t, db)
	away := keyTarget(t, db, keyAway)
	a, b := home["caller_account_id"].(uuid.UUID), away["caller_account_id"].(uuid.UUID)
	rid := uuid.New()
	repositoryExec(t, db, insertRepository, rid, "github", "github.com", "123", keyAway)
	repositoryExec(t, db, "UPDATE public.runs SET account_id=$1,repository_id=$2,state='failed' WHERE id=$3", b, rid, away["target_run_id"])

	// A NULL parent identifies an original start. A recovery is a child,
	// including after its parent and the recovery have both terminated.
	repositoryExec(t, db, `INSERT INTO public.runs
		(id,repo,idempotency_key,workflow_id,workflow_sha,trigger_source,state,account_id,parent_run_id,repository_id)
		VALUES (gen_random_uuid(),$1,$2,'wf','sha','cli','succeeded',$3,NULL,NULL),
		       (gen_random_uuid(),$4,$5,'wf','sha','cli','failed',$6,$7,$8)`,
		keyHome, "Start", a, keyAway, "Child", b, away["target_run_id"], rid)
	keySeed(t, db, keyHome, "Both")
	keyReceipt(t, db, home, "Both")
	keyReceipt(t, db, home, "Shared")
	keyReceipt(t, db, away, "Shared")
	keyReceipt(t, db, opDecWith(home, op137Row{"caller_account_id": nil}), "Local")
	keyReceipt(t, db, opDecWith(away, op137Row{"caller_account_id": nil}), "LocalTenant")
	keyReceipt(t, db, opDecWith(away, op137Row{"caller_account_id": a}), "CrossAccount")
	keyReceipt(t, db, keyQueued(home), "Queue")
	keyReceipt(t, db, opDecWith(home, op137Row{
		"verb": "dispatch", "dispatch_attempt_id": uuid.New(), "result_state": "dispatched",
		"outcome": "unknown", "unknown_effect": "runner_spawn", "unknown_since": home["decided_at"],
	}), "Dispatch")
	keyReceipt(t, db, keyRefused(home), "Old")
	keyReceipt(t, db, opDecWith(keyRefused(away), op137Row{
		"verb": "dispatch", "refusal_code": "dispatch_not_admissible",
	}), "Denied")
	// The result belongs to Home. Only the target in Away matters.
	keyReceipt(t, db, opDecWith(away, op137Row{
		"verb": "recover", "target_stage_id": nil, "result_run_id": home["target_run_id"],
	}), "Recover")
	keyReceipt(t, db, keyTarget(t, db, keyUnkeyed), nil)

	return keyMatrix{a, b, []keyCase{
		{keyHome, "Absent", false, false},
		{keyHome, "Start", true, true},
		{keyAway, "Child", true, true},
		{keyHome, "Both", true, true},
		{keyHome, "Retry", true, false},
		{keyAway, "Recover", true, false},
		{keyHome, "Dispatch", true, false},
		{keyHome, "Queue", true, false},
		{keyHome, "Old", true, false},
		{keyAway, "Denied", true, false},
		{keyHome, "Shared", true, false},
		{keyAway, "Shared", true, false},
		{keyHome, "Local", true, false},
		{keyAway, "LocalTenant", true, false},
		{keyAway, "CrossAccount", true, false},
		{keyHome, "Recover", false, false},
		{keyHome, "Child", false, false},
		{keyAway, "Retry", false, false},
		{keyUnkeyed, "Absent", false, false},
	}}
}

const (
	keyPin        = ` COLLATE pg_catalog."default"`
	keyRunRepo    = "r.repo = $1" + keyPin
	keyRunKey     = "r.idempotency_key = $2" + keyPin
	keyTargetRepo = "target.repo = $1" + keyPin
	keyReceiptKey = "a.idempotency_key = $2" + keyPin
	keyJoin       = "target.id = a.target_run_id"
	keyCI         = "($1::text COLLATE public.key_ci, $2::text COLLATE public.key_ci)"
)

func keyCollation(t *testing.T, s *keySession) {
	t.Helper()
	repositoryExec(t, s.Conn, `CREATE COLLATION public.key_ci (provider=icu, locale='und-u-ks-level2', deterministic=false)`)
	if !repositoryValue[bool](t, s.Conn, `SELECT indisunique AND indisvalid
		AND indcollation[0]='pg_catalog."default"'::regcollation
		AND indcollation[1]='pg_catalog."default"'::regcollation
		FROM pg_index WHERE indexrelid='public.runs_idempotency_key_repo_idx'::regclass`) {
		t.Fatal("unexpected 0011 index or collation")
	}
	for _, value := range []string{keyHome, "Start", "Retry"} {
		if !repositoryValue[bool](t, s.Conn, `SELECT $1::text = $2::text COLLATE public.key_ci
			AND $1::text <> $2::text COLLATE pg_catalog."default"`, value, strings.ToLower(value)) {
			t.Fatal("case-only witness does not distinguish collations")
		}
	}
	for _, fn := range keyFunctions {
		want := strconv.FormatBool(fn == keyStart)
		if s.query(t, "SELECT "+fn+keyCI, keyHome, "Start") != "true" ||
			s.query(t, "SELECT "+fn+keyCI, keyHome, "Retry") != want {
			t.Fatal("unexpected positive control under caller collation")
		}
	}
}

func TestReceiptKeyMatrix(t *testing.T) {
	t.Parallel()
	dsn, connect := keyFixture(t)
	s := connect()
	data := seedKeyMatrix(t, s.Conn)
	if !repositoryValue[bool](t, s.Conn, `SELECT EXISTS (
		SELECT FROM public.runs WHERE repo=$1 AND idempotency_key=$2
		AND account_id=$3 AND parent_run_id IS NULL AND repository_id IS NULL
	) AND EXISTS (
		SELECT FROM public.runs WHERE repo=$4 AND idempotency_key=$5
		AND account_id=$6 AND parent_run_id IS NOT NULL AND repository_id IS NOT NULL
	)`, keyHome, "Start", data.accountA, keyAway, "Child", data.accountB) {
		t.Fatal("missing distinct start and recovery bindings")
	}
	for i, tc := range data.cases {
		t.Run(fmt.Sprintf("pair-%02d", i), func(t *testing.T) {
			keyLookup(t, s.Conn, tc.repo, tc.key, tc.legacy)
			s.pair(t, tc.repo, tc.key, strconv.FormatBool(tc.start), strconv.FormatBool(tc.legacy))
		})
	}
	keyCollation(t, s)
	type lookup struct {
		keyEdit
		repo, key, binds string
		hit              bool
	}
	check := func(fn string, cases []lookup) {
		t.Helper()
		for _, tc := range cases {
			tc.trial(t, dsn, fn, strconv.FormatBool(tc.hit), strconv.FormatBool(!tc.hit), func() string {
				return s.query(t, "SELECT "+fn+tc.binds, tc.repo, tc.key)
			})
		}
	}
	// Every deleted predicate has a matching key elsewhere and a
	// different key here. The pin probes differ in just one operand.
	for _, fn := range keyFunctions {
		check(fn, []lookup{
			{keyEdit{"D7", keyRunRepo, "true"}, keyHome, "Child", keyBinds, false},
			{keyEdit{"D8", keyRunKey, "true"}, keyHome, "Child", keyBinds, false},
			{keyEdit{"D9", keyRunRepo, "r.repo = $1"}, "home", "Start", keyCI, false},
			{keyEdit{"D10", keyRunKey, "r.idempotency_key = $2"}, keyHome, "start", keyCI, false},
			{keyEdit{"D11", "RETURN legacy_hit", "RETURN false"}, keyAway, "Child", keyBinds, true},
			{keyEdit{"null-run", keyRunKey, "(r.idempotency_key IS NULL OR " + keyRunKey + ")"}, keyUnkeyed, "Absent", keyBinds, false},
			{keyEdit{"run-account", keyRunKey, keyRunKey + " AND r.account_id IS NULL"}, keyHome, "Start", keyBinds, true},
		})
	}
	check(keyStart, []lookup{
		{keyEdit{"D13", keyTargetRepo, "true"}, keyHome, "Recover", keyBinds, false},
		{keyEdit{"D14", keyReceiptKey, "true"}, keyHome, "Recover", keyBinds, false},
		{keyEdit{"D15", keyTargetRepo, "target.repo = $1"}, "home", "Retry", keyCI, false},
		{keyEdit{"D16", keyReceiptKey, "a.idempotency_key = $2"}, keyHome, "retry", keyCI, false},
		{keyEdit{"D17", keyJoin, "true"}, keyHome, "Recover", keyBinds, false},
		{keyEdit{"D18", " OR receipt_hit;", ";"}, keyHome, "Retry", keyBinds, true},
		{keyEdit{"result", keyJoin, "target.id = a.result_run_id"}, keyHome, "Recover", keyBinds, false},
		{keyEdit{"null-receipt", keyReceiptKey, "(a.idempotency_key IS NULL OR " + keyReceiptKey + ")"}, keyUnkeyed, "Absent", keyBinds, false},
		{keyEdit{"caller", keyReceiptKey, keyReceiptKey + " AND a.caller_account_id IS NOT NULL"}, keyHome, "Local", keyBinds, true},
		{keyEdit{"target", keyReceiptKey, keyReceiptKey + " AND target.account_id IS NULL"}, keyAway, "LocalTenant", keyBinds, true},
		{keyEdit{"verb", keyReceiptKey, keyReceiptKey + " AND a.verb='retry'"}, keyHome, "Dispatch", keyBinds, true},
		{keyEdit{"disposition", keyReceiptKey, keyReceiptKey + " AND a.disposition='accepted'"}, keyHome, "Queue", keyBinds, true},
		{keyEdit{"age", keyReceiptKey, keyReceiptKey + " AND a.decided_at > now() - interval '1 year'"}, keyHome, "Old", keyBinds, true},
	})
	check(keyLegacy, []lookup{
		{keyEdit{"D19", "RETURN legacy_hit;", `RETURN legacy_hit OR EXISTS (
			SELECT FROM public.operator_action_receipts a JOIN public.runs target ON ` + keyJoin +
			" WHERE " + keyTargetRepo + " AND " + keyReceiptKey + ");"}, keyHome, "Retry", keyBinds, false},
	})
	keyShape(t, dsn, s)
}

// Exercise the response comparator itself with real protocol results.
// A second statement cannot execute through the typed extended protocol.
func keyShape(t *testing.T, dsn string, s *keySession) {
	t.Helper()
	const call = "SELECT " + keyStart + keyBinds
	for _, tc := range []struct{ id, suffix, red string }{
		{"empty", " WHERE false", "row count"},
		{"duplicate", " FROM generate_series(1,2)", "row count"},
		{"extra-column", ", true", "column shape"},
		{"wrong-type", "::text", "column shape"},
		{"null-result", " AND NULL", "NULL"},
		{"second-result", "; SELECT true", "42601"},
	} {
		keyCounterfactual(t, tc.id, keyDiff(tc.red, "true"), func(edited bool) string {
			sql := call
			if edited {
				sql += tc.suffix
			}
			return keyDiff(s.query(t, sql, keyHome, "Retry"), "true")
		})
	}
	edit := keyEdit{"notice", "RETURN legacy_hit", "RAISE NOTICE 'unexpected'; RETURN legacy_hit"}
	edit.trial(t, dsn, keyStart, "true", "notice with true", func() string {
		return s.query(t, call, keyHome, "Retry")
	})
}

const keyBegin = "BEGIN ISOLATION LEVEL READ COMMITTED"

func keyWriteVisibility(t *testing.T, a, b *keySession, base op137Row) {
	t.Helper()
	for _, receipt := range []bool{false, true} {
		k := uuid.NewString()
		repositoryExec(t, a.Conn, keyBegin)
		if receipt {
			keyReceipt(t, a.Conn, base, k)
		} else {
			keySeed(t, a.Conn, keyHome, k)
		}
		a.pair(t, keyHome, k, "true", strconv.FormatBool(!receipt))
		b.pair(t, keyHome, k, "false", "false")
		repositoryExec(t, a.Conn, "ROLLBACK")
		a.pair(t, keyHome, k, "false", "false")
		b.pair(t, keyHome, k, "false", "false")
	}
}

func keyDelete(t *testing.T, a *keySession, id uuid.UUID, k string) {
	t.Helper()
	repositoryExec(t, a.Conn, keyBegin)
	if repositoryValue[uuid.UUID](t, a.Conn, `DELETE FROM public.operator_action_receipts
		WHERE id=$1 AND idempotency_key=$2 RETURNING id`, id, k) != id {
		t.Fatal("receipt delete did not return the inserted row")
	}
}

func keyLifetime(t *testing.T, a, b *keySession, row op137Row) {
	t.Helper()
	k := uuid.NewString()
	id := keyReceipt(t, a.Conn, row, k)
	// Keep B in the very same transaction throughout. A's RETURNING and
	// B's complete replies order both waits without a sleep or a race.
	repositoryExec(t, b.Conn, keyBegin+" READ ONLY")
	b.pair(t, keyHome, k, "true", "false")
	for _, end := range []string{"ROLLBACK", "COMMIT"} {
		keyDelete(t, a, id, k)
		a.pair(t, keyHome, k, "false", "false")
		b.pair(t, keyHome, k, "true", "false")
		repositoryExec(t, a.Conn, end)
		b.pair(t, keyHome, k, strconv.FormatBool(end == "ROLLBACK"), "false")
	}
	repositoryExec(t, b.Conn, "COMMIT")
}

func keySnapshot(t *testing.T, db *pgx.Conn) string {
	t.Helper()
	return receiptLegacyRows(t, db) + repositoryValue[string](t, db, `SELECT
		coalesce(jsonb_agg(jsonb_build_array(r.xmin,r) ORDER BY id)::text,'[]')
		FROM public.operator_action_receipts r`)
}

// Inspect B from A before transaction end, including the indexes of both
// sources. In particular, legacy must take no receipt lock even on a miss.
func keyReadLocks(t *testing.T, a, b *keySession, fn string) string {
	t.Helper()
	before := keySnapshot(t, a.Conn)
	repositoryExec(t, b.Conn, keyBegin+" READ ONLY")
	want := strconv.FormatBool(fn == keyStart)
	if diff := keyDiff(b.query(t, "SELECT "+fn+keyBinds, keyHome, "Retry"), want); diff != "" {
		t.Fatalf("read-only probe: %s", diff)
	}
	var runs, receipts, other, advisory bool
	err := a.QueryRow(t.Context(), `WITH sources AS (
		SELECT 'public.runs'::regclass AS runs, 'public.operator_action_receipts'::regclass AS receipts
	), locks AS (
		SELECT l.*, coalesce(i.indrelid,l.relation) AS base
		FROM pg_locks l LEFT JOIN pg_index i ON i.indexrelid=l.relation WHERE l.pid=$1
	)
	SELECT EXISTS (SELECT FROM locks WHERE relation=runs AND granted),
	       EXISTS (SELECT FROM locks WHERE base=receipts),
	       EXISTS (SELECT FROM locks WHERE base IN (runs,receipts)
	           AND (locktype <> 'relation' OR mode <> 'AccessShareLock' OR NOT granted)),
	       EXISTS (SELECT FROM locks WHERE locktype='advisory')
	FROM sources`, b.PgConn().PID()).Scan(&runs, &receipts, &other, &advisory)
	if err != nil {
		t.Fatalf("inspect reader locks: %s", pg16ErrorCode(err))
	}
	repositoryExec(t, b.Conn, "COMMIT")
	if keySnapshot(t, a.Conn) != before {
		t.Fatal("read-only call changed committed rows or audit history")
	}
	if !runs || fn == keyStart && !receipts || other {
		t.Fatal("missing or stronger source lock")
	}
	if advisory {
		return "advisory lock"
	}
	if fn == keyLegacy && receipts {
		return "legacy receipt lock"
	}
	return "ordinary reads"
}

// The synthetic literals are intentional: an IMMUTABLE function may fold
// to a plan constant. Repeat the same prepared statement across a commit.
func keyPrepared(t *testing.T, a, b *keySession, fn string) string {
	t.Helper()
	const name = "occupancy_constant"
	const repo, k = "Synthetic", "Constant"
	if _, err := b.Prepare(t.Context(), name, "SELECT "+fn+"('Synthetic'::text,'Constant'::text)"); err != nil {
		t.Fatalf("prepare: %s", pg16ErrorCode(err))
	}
	probe := func() bool {
		var hit bool
		if err := b.QueryRow(t.Context(), name).Scan(&hit); err != nil {
			t.Fatalf("prepared call: %s", pg16ErrorCode(err))
		}
		return hit
	}
	if probe() {
		t.Fatal("unexpected initial prepared hit")
	}
	keySeed(t, a.Conn, repo, k)
	hit := probe()
	if b.query(t, "SELECT "+fn+keyBinds, repo, k) != "true" {
		t.Fatal("fresh statement missed committed run")
	}
	if err := b.Deallocate(t.Context(), name); err != nil {
		t.Fatalf("deallocate: %s", pg16ErrorCode(err))
	}
	repositoryExec(t, a.Conn, "DELETE FROM public.runs WHERE repo=$1 AND idempotency_key=$2", repo, k)
	return strconv.FormatBool(hit)
}

func keySameStatement(t *testing.T, a *keySession, fn, k string) string {
	t.Helper()
	const insert = `WITH inserted AS (
		INSERT INTO public.runs(id,repo,idempotency_key,workflow_id,workflow_sha,trigger_source)
		VALUES (gen_random_uuid(),$1,$2,'wf','sha','cli') RETURNING repo,idempotency_key
	) SELECT `
	repositoryExec(t, a.Conn, keyBegin)
	result := a.query(t, insert+fn+"(repo,idempotency_key) FROM inserted", keyHome, k)
	a.pair(t, keyHome, k, "true", "true")
	repositoryExec(t, a.Conn, "ROLLBACK")
	return result
}

func TestReceiptKeyTransactions(t *testing.T) {
	t.Parallel()
	dsn, connect := keyFixture(t)
	a, b := connect(), connect()
	defer clockRollbackOpen(t, a.Conn)
	defer clockRollbackOpen(t, b.Conn)
	if a.PgConn().PID() == b.PgConn().PID() {
		t.Fatal("writer and peer share a backend")
	}
	repositoryExec(t, b.Conn, "SELECT set_config('statement_timeout',$1,false)",
		strconv.FormatInt(timescale.D(5*time.Second).Milliseconds(), 10))
	base := keyLift(t, a.Conn)
	keyWriteVisibility(t, a, b, base)
	for _, row := range []op137Row{base, keyQueued(base), keyRefused(base)} {
		keyLifetime(t, a, b, row)
	}

	for _, fn := range keyFunctions {
		k := uuid.NewString()
		stable := keyEdit{"D12", " STABLE ", " "}
		stable.trial(t, dsn, fn, "false", "true", func() string {
			return keySameStatement(t, a, fn, k)
		})
		cached := keyEdit{"prepared", " STABLE ", " IMMUTABLE "}
		cached.trial(t, dsn, fn, "true", "false", func() string {
			return keyPrepared(t, a, b, fn)
		})
		lock := keyEdit{"advisory", "RETURN legacy_hit", "PERFORM pg_catalog.pg_advisory_xact_lock(42); RETURN legacy_hit"}
		lock.trial(t, dsn, fn, "ordinary reads", "advisory lock", func() string {
			return keyReadLocks(t, a, b, fn)
		})
	}
	touch := keyEdit{"touch-receipts", "RETURN legacy_hit", "PERFORM FROM public.operator_action_receipts; RETURN legacy_hit"}
	touch.trial(t, dsn, keyLegacy, "ordinary reads", "legacy receipt lock", func() string {
		return keyReadLocks(t, a, b, keyLegacy)
	})
	// FOR UPDATE cannot execute inside a STABLE routine. The pending
	// delete remains open until the answer (or the translated error).
	locking := keyEdit{"locking-read", keyReceiptKey, keyReceiptKey + " FOR UPDATE OF a"}
	locking.trial(t, dsn, keyStart, "true", "55000", func() string {
		keyDelete(t, a, base["id"].(uuid.UUID), "Retry")
		got := b.query(t, "SELECT "+keyStart+keyBinds, keyHome, "Retry")
		repositoryExec(t, a.Conn, "ROLLBACK")
		return got
	})
}
