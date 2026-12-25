package postgres_test

import (
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

const opIDPrefix = "operator_action_receipts_"

// Keep the fixture's independent control and any earlier decisions visible.
// Recover only the failed statement so even an unexpected success is read
// back in full before the case rolls back.
func opIDCase(t *testing.T, db *pgx.Conn, row op137Row, code, name string, earlier ...op137Row) {
	t.Helper()
	op137Savepoint(t, db, func() {
		for _, prior := range earlier {
			repositoryExec(t, db, op137Insert, prior)
			op137CheckRow(t, db, prior)
		}
		repositoryExec(t, db, "SAVEPOINT candidate")
		_, err := db.Exec(t.Context(), op137Insert, row)
		if err != nil {
			op137Rollback(t, db, "ROLLBACK TO candidate")
		}
		n := repositoryValue[int](t, db, "SELECT count(*) FROM "+op137Table)
		for _, prior := range earlier {
			op137CheckRow(t, db, prior)
		}
		want := 1 + len(earlier)
		if err == nil {
			op137CheckRow(t, db, row)
			want++
			if code != "" {
				t.Errorf("want %s %s, stored exact candidate (rows=%d including control)", code, name, n)
			}
		} else {
			var pg *pgconn.PgError
			if code == "" {
				t.Errorf("want exact candidate, got %v (rows=%d including control)", err, n)
			} else if !errors.As(err, &pg) || pg.Code != code || pg.SchemaName != "public" || pg.TableName != "operator_action_receipts" ||
				(code == "23502" && pg.ColumnName != name) || (code != "23502" && pg.ConstraintName != name) {
				t.Errorf("want %q %s, got %v (rows=%d including control)", code, name, err, n)
			}
		}
		if n != want {
			t.Errorf("receipt count=%d, want %d including control", n, want)
		}
	})
}

func opIDNext(row op137Row) op137Row {
	next := maps.Clone(row)
	next["id"] = uuid.New()
	return next
}

// I1 admits the named duplicate without uniqueness, I2 admits other targets
// under a widened key, I3 admits local duplicates with distinct NULLs, and
// I4 rejects unkeyed history without the partial predicate.
func TestOperatorReceiptKeys(t *testing.T) {
	op137WithRows(t, func(db *pgx.Conn, base op137Row) {
		second := uuid.New()
		repositoryExec(t, db, "INSERT INTO public.accounts(id,account_key) VALUES ($1,$2)", second, second.String())
		binding, same, other := uuid.New(), uuid.New(), uuid.New()
		repositoryExec(t, db, insertRepository, binding, "github", "github.com", "137", "example/demo")
		repositoryExec(t, db, "UPDATE public.runs SET repository_id=$1 WHERE id=$2", binding, base["target_run_id"])
		repositoryExec(t, db, `INSERT INTO public.runs (id,repo,repository_id,workflow_id,workflow_sha,trigger_source)
			VALUES ($1,'example/demo',$2,'wf','sha','cli'), ($3,'another/repo',NULL,'wf','sha','cli')`, same, binding, other)

		first := maps.Clone(base)
		first["verb"], first["target_stage_id"], first["result_run_id"] = "recover", nil, uuid.New()
		for _, partition := range []struct {
			name   string
			caller any
		}{
			{"local", nil}, {"named", base["caller_account_id"]},
		} {
			a := maps.Clone(first)
			a["caller_account_id"] = partition.caller
			conflict := func(name string, prior, next op137Row) {
				t.Run(name+"/"+partition.name, func(t *testing.T) {
					opIDCase(t, db, next, "23505", opIDPrefix+"caller_key_idx", prior)
				})
			}
			conflict("same-target", a, opIDNext(a))
			for _, target := range []struct {
				name string
				id   uuid.UUID
			}{{"same-repo", same}, {"other-repo", other}} {
				next := opIDNext(a)
				next["target_run_id"] = target.id
				conflict(target.name, a, next)
			}
			retry := opIDNext(base)
			retry["caller_account_id"] = partition.caller
			conflict("different-verb", a, retry)
			changed := opIDNext(a)
			changed["payload_fingerprint"] = childPRDigest("changed")
			conflict("different-fingerprint", a, changed)
			refused := maps.Clone(a)
			refused["disposition"], refused["result_run_id"], refused["result_state"] = "refused", nil, nil
			refused["refusal_code"] = "recovery_not_eligible"
			conflict("retained-refusal", refused, opIDNext(a))
		}

		local, named := opIDNext(first), opIDNext(first)
		local["caller_account_id"], named["caller_account_id"] = nil, second
		t.Run("three-callers", func(t *testing.T) {
			opIDCase(t, db, local, "", "", first, named)
		})
		for _, tc := range []struct {
			name string
			row  op137Row
		}{{"local", local}, {"first", first}, {"second", named}} {
			t.Run("unkeyed/"+tc.name, func(t *testing.T) {
				unkeyed := maps.Clone(tc.row)
				unkeyed["idempotency_key"] = nil
				opIDCase(t, db, opIDNext(unkeyed), "", "", unkeyed)
			})
		}

		// A synthetic historical result in the opposite repository distinguishes
		// the target join. This does not authorize attaching that result.
		for _, tc := range []struct {
			name, repo              string
			target, result, binding any
		}{
			{"bound", "example/demo", first["target_run_id"], other, binding},
			{"unbound", "another/repo", other, first["target_run_id"], nil},
		} {
			t.Run("accountless/"+tc.name, func(t *testing.T) {
				op137Savepoint(t, db, func() {
					row := maps.Clone(first)
					row["target_run_id"], row["result_run_id"] = tc.target, tc.result
					repositoryExec(t, db, op137Insert, row)
					op137CheckRow(t, db, row)
					if !repositoryValue[bool](t, db, `SELECT r.account_id IS NULL AND r.repo=$2
						AND r.repository_id IS NOT DISTINCT FROM $3::uuid
						FROM public.operator_action_receipts a JOIN public.runs r ON r.id=a.target_run_id
						WHERE a.id=$1`, row["id"], tc.repo, tc.binding) {
						t.Errorf("expected accountless target %s with binding %v", tc.repo, tc.binding)
					}
				})
			})
		}
		opCatIndexes(t, db, repositoryValue[uint32](t, db, "SELECT 'public.operator_action_receipts'::regclass::oid"))
	})
}

// I5–I16 remove one NOT NULL each (nullable UNIQUE for id). A refused
// retry keeps the transition check independent of the missing verb in I8.
// I17 keeps id required but admits the same id under another key.
func opIDRequired(t *testing.T, db *pgx.Conn, base op137Row) {
	t.Helper()
	for i, column := range []string{
		"id", "decided_at", "target_run_id", "verb", "actor_kind", "actor_subject",
		"fingerprint_version", "payload_fingerprint", "audit_entry_id", "audit_sequence", "disposition", "outcome",
	} {
		t.Run(fmt.Sprintf("I%d-null-%s", i+5, column), func(t *testing.T) {
			r := maps.Clone(base)
			if column == "verb" {
				r["disposition"], r["result_state"], r["refusal_code"] = "refused", nil, "retry_not_applicable"
			}
			r[column] = nil
			opIDCase(t, db, r, "23502", column)
			if !repositoryValue[bool](t, db, `SELECT attnotnull FROM pg_attribute
				WHERE attrelid='public.operator_action_receipts'::regclass AND attname=$1`, column) {
				t.Errorf("%s is nullable", column)
			}
		})
	}
	t.Run("I17-duplicate-id", func(t *testing.T) {
		r := maps.Clone(base)
		r["idempotency_key"] = uuid.NewString()
		opIDCase(t, db, r, "23505", opIDPrefix+"pkey", base)
	})
}

func TestOperatorReceiptScalars(t *testing.T) {
	op137WithRows(t, func(db *pgx.Conn, base op137Row) {
		opIDRequired(t, db, base)

		// I18–I23: dropping each UUID check admits zero. Give every
		// referenced zero a real parent so no FK can hide that change.
		repositoryExec(t, db, "INSERT INTO public.accounts(id,account_key) VALUES ($1,'zero')", uuid.Nil)
		repositoryExec(t, db, insertRepositoryRun, uuid.Nil)
		repositoryExec(t, db, `INSERT INTO public.audit_entries(id,sequence,run_id,category,payload,entry_hash)
			VALUES ($1,$2,$1,'stage_started','{}','zero')`, uuid.Nil, base["audit_sequence"])

		// An empty check suffix denotes an exact positive round trip.
		probe := func(name, field string, value any, check string) {
			t.Run(name, func(t *testing.T) {
				r := maps.Clone(base)
				if field == "result_run_id" {
					r["verb"], r["target_stage_id"] = "recover", nil
				}
				r[field] = value
				if check == "" {
					opIDCase(t, db, r, "", "")
				} else {
					opIDCase(t, db, r, "23514", opIDPrefix+check)
				}
			})
		}
		probe("I18-zero-id", "id", uuid.Nil, "id")
		probe("I19-zero-caller", "caller_account_id", uuid.Nil, "caller")
		probe("I20-zero-target", "target_run_id", uuid.Nil, "target")
		probe("I21-zero-audit", "audit_entry_id", uuid.Nil, "audit")
		probe("I22-zero-stage", "target_stage_id", uuid.Nil, "stage_id")
		probe("I23-zero-result", "result_run_id", uuid.Nil, "result_id")

		// I24–I31: each relaxed domain stores the indicated invalid value.
		probe("I24-future", "decided_at", pgtype.Timestamptz{InfinityModifier: pgtype.Infinity, Valid: true}, "decided")
		probe("I24-past", "decided_at", pgtype.Timestamptz{InfinityModifier: pgtype.NegativeInfinity, Valid: true}, "decided")
		probe("I25-kind", "actor_kind", "robot", "actor_kind")
		probe("I26-empty-subject", "actor_subject", "", "actor_subject")
		probe("padded-subject", "actor_subject", " a b ", "")
		probe("I27-version", "fingerprint_version", 2, "version")
		probe("I28-short", "payload_fingerprint", make([]byte, 31), "fingerprint")
		probe("I28-long", "payload_fingerprint", make([]byte, 33), "fingerprint")
		probe("I29-zero", "audit_sequence", 0, "sequence")
		probe("I29-negative", "audit_sequence", -1, "sequence")
		probe("I30-empty-key", "idempotency_key", "", "key")

		// Match 0134 independently of the database locale. Each rune is
		// forbidden at either edge but must survive inside the stored key.
		const spaces = " \t\n\v\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000"
		for _, ch := range spaces {
			s, label := string(ch), fmt.Sprintf("/U+%04X", ch)
			probe("I26-blank-subject"+label, "actor_subject", s, "actor_subject")
			probe("I31-blank"+label, "idempotency_key", s, "key")
			probe("I31-leading"+label, "idempotency_key", s+"key", "key")
			probe("I31-trailing"+label, "idempotency_key", "key"+s, "key")
			probe("internal"+label, "idempotency_key", "a"+s+"b", "")
		}
		t.Run("case-sensitive", func(t *testing.T) {
			a, b := maps.Clone(base), opIDNext(base)
			a["idempotency_key"], b["idempotency_key"] = "Key: !?", "key: !?"
			opIDCase(t, db, b, "", "", a)
		})

		// I32–I35 admit wrong characters, lengths or padding at just one
		// end. I36–I40 instead exclude one otherwise valid input each.
		head := strings.Repeat("0123456789abcdef", 4)
		probe("I32-uppercase", "head_at_decision", strings.ToUpper(head[:40]), "head")
		probe("I32-nonhex", "head_at_decision", "g"+head[1:40], "head")
		probe("I33-short", "head_at_decision", head[:39], "head")
		probe("I33-between", "head_at_decision", head[:63], "head")
		probe("I33-long", "head_at_decision", head+"0", "head")
		digits := strings.Repeat("1", 40)
		probe("I34-prefix", "head_at_decision", "!"+digits, "head")
		probe("I35-suffix", "head_at_decision", digits+"!", "head")
		probe("no-head", "head_at_decision", nil, "")
		probe("I36-sha1", "head_at_decision", head[:40], "")
		probe("I37-sha256", "head_at_decision", head, "")
		probe("I38-user", "actor_kind", "user", "")
		probe("I39-agent", "actor_kind", "agent", "")
		probe("I40-system", "actor_kind", "system", "")
	})
}
