package run

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

// Independent signed literals for both implementations. The two split
// cases have identical unframed bytes, and "clé 🐟" occupies nine bytes.
var receiptLockVectors = []struct {
	name    string
	tag     byte
	repo    string
	account uuid.UUID
	key     string
	want    receiptLockPair
}{
	{"repo", receiptRepoTag, "acme/widgets", uuid.Nil, "build-41", receiptLockPair{1379532565, 1976958324}},
	{"account", receiptAccountTag, "", uuid.MustParse("01234567-89ab-cdef-0123-456789abcdef"), "build-41", receiptLockPair{1104557186, 1745548860}},
	{"local", receiptLocalTag, "", uuid.Nil, "build-41", receiptLockPair{1281126035, -1972395246}},
	{"split-ab", receiptRepoTag, "acme/ab", uuid.Nil, "c", receiptLockPair{1389989785, -590162223}},
	{"split-a", receiptRepoTag, "acme/a", uuid.Nil, "bc", receiptLockPair{1377139314, -749176140}},
	{"utf8-repo", receiptRepoTag, "café/雪", uuid.Nil, "clé 🐟", receiptLockPair{1380193277, -2146426762}},
	{"utf8-account", receiptAccountTag, "", uuid.MustParse("01234567-89ab-cdef-0123-456789abcdef"), "clé 🐟", receiptLockPair{1099255350, 62921529}},
	{"utf8-local", receiptLocalTag, "", uuid.Nil, "clé 🐟", receiptLockPair{1283166761, 988986615}},
	{"decomposed-repo", receiptRepoTag, "cafe\u0301/雪", uuid.Nil, "clé 🐟", receiptLockPair{1386510709, 1872274873}},
	{"decomposed-key", receiptRepoTag, "café/雪", uuid.Nil, "cle\u0301 🐟", receiptLockPair{1390248779, -1102582096}},
	{"other-account", receiptAccountTag, "", uuid.MustParse("11111111-2222-3333-8444-555555555555"), "build-41", receiptLockPair{1096125734, 444034340}},
	{"repo-case", receiptRepoTag, "Acme/widgets", uuid.Nil, "build-41", receiptLockPair{1389135178, 486333653}},
	{"key-case", receiptRepoTag, "acme/widgets", uuid.Nil, "Build-41", receiptLockPair{1381085782, 1499623173}},
	{"interior-space", receiptRepoTag, "café/雪", uuid.Nil, "clé  🐟", receiptLockPair{1382921479, -986546141}},
}

func TestReceiptLockKeyVectors(t *testing.T) {
	for _, v := range receiptLockVectors {
		t.Run(v.name, func(t *testing.T) {
			scope := []byte(v.repo)
			if v.tag == receiptAccountTag {
				scope = v.account[:]
			}
			if got := receiptLockKey(v.tag, scope, v.key, sha256.Sum256); got != v.want {
				t.Errorf("Go pair = %v, want %v", got, v.want)
			}
		})
	}

	t.Run("forced-collision", func(t *testing.T) {
		same := func([]byte) [sha256.Size]byte { return [sha256.Size]byte{1, 2, 3, 4, 5, 6, 7} }
		for tag, hi := range map[byte]int32{
			receiptRepoTag:    0x52010203,
			receiptAccountTag: 0x41010203,
			receiptLocalTag:   0x4c010203,
		} {
			want := receiptLockPair{hi, 0x04050607}
			if got := receiptLockKey(tag, nil, "key", same); got != want {
				t.Errorf("tag %c under identical digests = %x, want %x", tag, got, want)
			}
		}
	})
}

func TestReceiptLockKeySQLParity(t *testing.T) {
	pool := pgtest.NewPool(t)
	const query = `
WITH parts AS (
    SELECT convert_to($1::text, 'UTF8') AS tag,
           CASE $1::text
             WHEN 'R' THEN convert_to($2::text, 'UTF8')
             WHEN 'A' THEN uuid_send($3::uuid)
             WHEN 'L' THEN ''::bytea
           END AS scope,
           convert_to($4::text, 'UTF8') AS key
), framed AS (
    SELECT tag, convert_to('fishhawk:receipt-key:v1', 'UTF8') || decode('00','hex') || tag
             || int8send(octet_length(scope)::bigint) || scope
             || int8send(octet_length(key)::bigint) || key AS input
    FROM parts
), pair AS (
    SELECT tag || substr(sha256(input), 1, 7) AS b FROM framed
)
SELECT (get_byte(b,0) << 24) | (get_byte(b,1) << 16) | (get_byte(b,2) << 8) | get_byte(b,3),
       (get_byte(b,4) << 24) | (get_byte(b,5) << 16) | (get_byte(b,6) << 8) | get_byte(b,7)
FROM pair`
	for _, v := range receiptLockVectors {
		t.Run(v.name, func(t *testing.T) {
			rows, err := pool.Query(t.Context(), query, string(v.tag), v.repo, v.account, v.key)
			if err != nil {
				t.Fatal(err)
			}
			got, err := pgx.CollectExactlyOneRow(rows, func(row pgx.CollectableRow) (receiptLockPair, error) {
				var p receiptLockPair
				err := row.Scan(&p.hi, &p.lo)
				return p, err
			})
			if err != nil || got != v.want {
				t.Errorf("SQL pair = %v err=%v, want one row %v", got, err, v.want)
			}
		})
	}
}

func TestReceiptLockKeyTry(t *testing.T) {
	url := pgtest.NewURL(t)
	pair := receiptLockPair{1281126035, -1972395246}
	packed := int64(pair.hi)<<32 | int64(uint32(pair.lo))
	begin := func(t *testing.T, ctx context.Context) pgx.Tx {
		t.Helper()
		conn, err := pgx.Connect(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close(context.Background()) })
		tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}

	for _, end := range []string{"commit", "rollback"} {
		t.Run(end, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), timescale.D(5*time.Second))
			defer cancel()
			owner, rival := begin(t, ctx), begin(t, ctx)
			// The same bits in the bigint namespace must not block the pair.
			var held bool
			if err := rival.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1::bigint)", packed).Scan(&held); err != nil || !held {
				t.Fatalf("packed bigint held=%v err=%v", held, err)
			}
			if got, err := tryReceiptLock(ctx, owner, pair); err != nil || !got {
				t.Fatalf("pair with bigint held=%v err=%v, want true, nil", got, err)
			}
			const grant = `
SELECT classid, objid, objsubid, mode FROM pg_catalog.pg_locks
WHERE locktype = 'advisory' AND granted AND pid = $1
  AND database = (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())`
			var hi, lo uint32
			var sub int16
			var mode string
			if err := rival.QueryRow(ctx, grant, owner.Conn().PgConn().PID()).Scan(&hi, &lo, &sub, &mode); err != nil {
				t.Fatal(err)
			}
			if hi != uint32(pair.hi) || lo != uint32(pair.lo) || sub != 2 || mode != "ExclusiveLock" {
				t.Fatalf("grant = (%d,%d,%d,%s), want (%d,%d,2,ExclusiveLock)", hi, lo, sub, mode, uint32(pair.hi), uint32(pair.lo))
			}

			// A blocking overload will abort the rival's transaction while
			// the owner still holds the lock. A try must leave it usable.
			timeout := fmt.Sprintf("%dms", timescale.D(250*time.Millisecond).Milliseconds())
			if _, err := rival.Exec(ctx, "SELECT set_config('lock_timeout', $1, true)", timeout); err != nil {
				t.Fatal(err)
			}
			if got, err := tryReceiptLock(ctx, rival, pair); err != nil || got {
				t.Errorf("contended pair=%v err=%v, want false, nil", got, err)
			}
			var one int
			if err := rival.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
				t.Fatalf("rival unusable after miss: SELECT 1 = %d err=%v", one, err)
			}
			finish := owner.Commit
			if end == "rollback" {
				finish = owner.Rollback
			}
			if err := finish(ctx); err != nil {
				t.Fatal(err)
			}
			// Keep the owner's session open to expose leaked session locks.
			if got, err := tryReceiptLock(ctx, rival, pair); err != nil || !got {
				t.Fatalf("pair after %s=%v err=%v, want true, nil", end, got, err)
			}
			if got, err := tryReceiptLock(ctx, owner, pair); got || err != errReceiptLockProbe {
				t.Errorf("closed tx=%v err=%v, want false, errReceiptLockProbe", got, err)
			}
			if err := rival.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}

	t.Run("canceled", func(t *testing.T) {
		tx := begin(t, t.Context())
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if got, err := tryReceiptLock(ctx, tx, pair); got || err != context.Canceled {
			t.Errorf("canceled work=%v err=%v, want false, context.Canceled", got, err)
		}
	})
	t.Run("expired", func(t *testing.T) {
		tx := begin(t, t.Context())
		ctx, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
		defer cancel()
		if got, err := tryReceiptLock(ctx, tx, pair); got || err != context.DeadlineExceeded {
			t.Errorf("expired work=%v err=%v, want false, context.DeadlineExceeded", got, err)
		}
	})
}
