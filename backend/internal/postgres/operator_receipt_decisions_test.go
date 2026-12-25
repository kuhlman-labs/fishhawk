package postgres_test

import (
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// Each tuple starts with the same referenced decision, including its audit
// link even on refusals. Only the columns under test vary.
func opDecWith(base, changes op137Row) op137Row {
	row := maps.Clone(base)
	maps.Copy(row, changes)
	return row
}

// An empty constraint suffix means the entire row must round-trip. Read even
// an unexpected success before undoing it. After an error PostgreSQL requires
// rollback to the savepoint before the independent absence check can run.
func opDecProbe(t *testing.T, db *pgx.Conn, row op137Row, suffix string) {
	t.Helper()
	code := "23514"
	if suffix == "attempt_idx" {
		code = "23505"
	}
	constraint := "operator_action_receipts_" + suffix
	op137Savepoint(t, db, func() {
		_, err := db.Exec(t.Context(), op137Insert, row)
		if err == nil {
			op137CheckRow(t, db, row)
			if suffix != "" {
				t.Errorf("want %s %s, read exact row before rollback", code, constraint)
			}
			return
		}
		var pg *pgconn.PgError
		if suffix == "" {
			t.Errorf("want exact row, got %v", err)
		} else if !errors.As(err, &pg) || pg.Code != code ||
			pg.TableName != "operator_action_receipts" || pg.ConstraintName != constraint {
			t.Errorf("want %s %s, got %v", code, constraint, err)
		}
	})
	if n := repositoryValue[int](t, db, "SELECT count(*) FROM "+op137Table+" WHERE id=$1", row["id"]); n != 0 {
		t.Errorf("found %d candidate receipts after savepoint rollback", n)
	}
}

func TestOperatorReceiptDecisions(t *testing.T) {
	op137WithRows(t, func(db *pgx.Conn, base op137Row) {
		check := func(name string, row op137Row, suffix string) {
			t.Run(name, func(t *testing.T) { opDecProbe(t, db, row, suffix) })
		}
		child, attempt := uuid.New(), uuid.New()
		target := base["target_run_id"]
		decided := base["decided_at"].(time.Time)
		recovery := opDecWith(base, op137Row{"verb": "recover", "target_stage_id": nil, "result_run_id": child})
		inPlace := opDecWith(recovery, op137Row{"result_run_id": target, "result_state": "running"})
		queued := opDecWith(base, op137Row{
			"verb": "dispatch", "disposition": "queued", "result_state": "queued", "dispatch_attempt_id": attempt,
		})
		spawn := opDecWith(queued, op137Row{
			"disposition": "accepted", "result_state": "dispatched",
			"outcome": "unknown", "unknown_effect": "runner_spawn", "unknown_since": decided,
		})
		refused := opDecWith(base, op137Row{"disposition": "refused", "result_state": nil})
		recoverDenied := opDecWith(refused, op137Row{
			"verb": "recover", "target_stage_id": nil, "refusal_code": "recovery_not_eligible",
		})
		retryDenied := opDecWith(refused, op137Row{"refusal_code": "retry_not_applicable"})
		dispatchDenied := opDecWith(refused, op137Row{"verb": "dispatch", "refusal_code": "dispatch_not_admissible"})
		expired := opDecWith(dispatchDenied, op137Row{"refusal_code": "slot_waiter_expired", "dispatch_attempt_id": attempt})

		// D17–19 and D25–29 remove one allowed state or code at a time.
		// The corresponding exact row then fails transition or refusal.
		allowed := []struct {
			name string
			row  op137Row
		}{
			{"recover/pending", recovery},
			{"recover/running", inPlace},
			{"D17/retry/pending", base},
			{"D18/retry/awaiting_approval", opDecWith(base, op137Row{"result_state": "awaiting_approval"})},
			{"D19/retry/awaiting_children", opDecWith(base, op137Row{"result_state": "awaiting_children"})},
			{"dispatch/queued", queued},
			{"dispatch/dispatched/equal", spawn},
			{"dispatch/dispatched/later", opDecWith(spawn, op137Row{"unknown_since": decided.Add(time.Microsecond)})},
			{"D25/recover/recovery_not_eligible", recoverDenied},
			{"D26/retry/retry_not_applicable", retryDenied},
			{"D27/retry/delegation_condition_unmet", opDecWith(retryDenied, op137Row{"refusal_code": "delegation_condition_unmet"})},
			{"D28/dispatch/dispatch_not_admissible", dispatchDenied},
			{"D29/dispatch/slot_waiter_expired", expired},
		}
		for _, tc := range allowed {
			check("allowed/"+tc.name, tc.row, "")
			if tc.row["disposition"] == "refused" {
				continue
			}
			// Keep the recovery result ID fixed so only its own state is valid.
			for _, state := range []string{"pending", "running", "awaiting_approval", "awaiting_children", "queued", "dispatched", "bogus", ""} {
				if state == tc.row["result_state"] || (tc.row["verb"] == "retry" &&
					slices.Contains([]string{"pending", "awaiting_approval", "awaiting_children"}, state)) {
					continue
				}
				check("transition/"+tc.name+"/"+state, opDecWith(tc.row, op137Row{"result_state": state}), "transition")
			}
		}

		// D1–16. Removing one discriminator, presence direction or value
		// comparison admits its row. Keep the other CASE arms satisfied,
		// including the queued state for both prohibited verbs.
		for _, tc := range []struct {
			name, suffix  string
			from, changes op137Row
		}{
			{"D1/start", "verb", retryDenied, op137Row{"verb": "start"}},
			{"D1/start_run", "verb", retryDenied, op137Row{"verb": "start_run"}},
			{"D1/bogus", "verb", retryDenied, op137Row{"verb": "bogus"}},
			{"D1/start-accepted", "verb", base, op137Row{"verb": "start", "result_state": "dispatched"}},
			{"D1/bogus-accepted", "verb", base, op137Row{"verb": "bogus", "result_state": "dispatched"}},
			{"D2/recover", "disposition", recovery, op137Row{"disposition": "bogus", "result_run_id": nil}},
			{"D2/retry", "disposition", base, op137Row{"disposition": "bogus"}},
			{"D2/dispatch", "disposition", base, op137Row{"verb": "dispatch", "disposition": "bogus", "result_state": "dispatched"}},
			{"D3/recover", "queue", queued, op137Row{"verb": "recover", "target_stage_id": nil, "dispatch_attempt_id": nil}},
			{"D3/retry", "queue", queued, op137Row{"verb": "retry", "dispatch_attempt_id": nil}},
			{"D4/recover", "stage", recovery, op137Row{"target_stage_id": base["target_stage_id"]}},
			{"D5/retry", "stage", base, op137Row{"target_stage_id": nil}},
			{"D5/dispatch", "stage", spawn, op137Row{"target_stage_id": nil}},
			{"D5/queued", "stage", queued, op137Row{"target_stage_id": nil}},
			{"D4/refused", "stage", recoverDenied, op137Row{"target_stage_id": base["target_stage_id"]}},
			{"D5/refused-retry", "stage", retryDenied, op137Row{"target_stage_id": nil}},
			{"D5/refused-dispatch", "stage", dispatchDenied, op137Row{"target_stage_id": nil}},
			{"D6/pending", "result", recovery, op137Row{"result_run_id": nil}},
			{"D6/running", "result", inPlace, op137Row{"result_run_id": nil}},
			{"D7/pending", "state", recovery, op137Row{"result_state": nil}},
			{"D7/running", "state", inPlace, op137Row{"result_state": nil}},
			{"D7/retry", "state", base, op137Row{"result_state": nil}},
			{"D7/dispatch", "state", spawn, op137Row{"result_state": nil}},
			{"D7/queued", "state", queued, op137Row{"result_state": nil}},
			{"D8/recover", "transition", recovery, op137Row{"result_state": "dispatched"}},
			{"D9/pending-target", "transition", recovery, op137Row{"result_run_id": target}},
			{"D10/running-child", "transition", inPlace, op137Row{"result_run_id": child}},
			{"D11/retry", "result", base, op137Row{"result_run_id": target}},
			{"D11/dispatch", "result", spawn, op137Row{"result_run_id": child}},
			{"D11/queued", "result", queued, op137Row{"result_run_id": target}},
			{"D12/retry", "transition", base, op137Row{"result_state": "running"}},
			{"D13/dispatch", "transition", spawn, op137Row{"result_state": "queued"}},
			{"D14/queued", "transition", queued, op137Row{"result_state": "dispatched"}},
			{"D15/recover", "result", recoverDenied, op137Row{"result_run_id": child}},
			{"D15/retry", "result", retryDenied, op137Row{"result_run_id": target}},
			{"D15/dispatch", "result", dispatchDenied, op137Row{"result_run_id": target}},
			{"D16/recover", "state", recoverDenied, op137Row{"result_state": "pending"}},
			{"D16/retry", "state", retryDenied, op137Row{"result_state": "pending"}},
			{"D16/dispatch", "state", dispatchDenied, op137Row{"result_state": "dispatched"}},
			{"D15/expired", "result", expired, op137Row{"result_run_id": target}},
			{"D16/expired", "state", expired, op137Row{"result_state": "queued"}},
			{"zero-result", "result_id", recovery, op137Row{"result_run_id": uuid.Nil}},
			{"zero-stage", "stage_id", base, op137Row{"target_stage_id": uuid.Nil}},
			{"zero-sequence", "sequence", retryDenied, op137Row{"audit_sequence": 0}},
			{"negative-sequence", "sequence", retryDenied, op137Row{"audit_sequence": -1}},
		} {
			check(tc.name, opDecWith(tc.from, tc.changes), tc.suffix)
		}

		// D20–24. Open only one verb's vocabulary and every foreign code
		// below becomes storable on that verb. A foreign expiry never gets
		// an attempt. SQL cannot classify a live use of an allowed token.
		for _, tc := range []struct {
			id, verb string
			row      op137Row
		}{
			{"D22", "recover", recoverDenied},
			{"D23", "retry", retryDenied},
			{"D24", "dispatch", dispatchDenied},
		} {
			check("D20/"+tc.verb, opDecWith(tc.row, op137Row{"refusal_code": nil}), "refusal")
			for _, other := range allowed {
				code, ok := other.row["refusal_code"].(string)
				if ok && other.row["verb"] != tc.verb {
					check(tc.id+"/"+tc.verb+"/foreign/"+code, opDecWith(tc.row, op137Row{"refusal_code": code}), "refusal")
				}
			}
			for _, code := range []string{
				"recovery_unsupported", "resume_unsupported_decomposed", "invalid_state_transition",
				"agent_token_forbidden", "delegation_not_configured", "cross_run_retry", "operator_only",
				"amendment_path_owned_by_sibling_slice", "dependency_not_satisfied", "wave_not_integrated",
				"acceptance_integration_incomplete", "authentication_required", "insufficient_scope",
				"validation_failed", "malformed_input", "run_not_found", "stage_not_found", "missing_target",
				"replay", "idempotency_key_conflict", "admission_parked", "capacity", "host_memory_pressure",
				"capacity_exhausted", "rate_limited", "unavailable", "internal_error", "", "arbitrary refusal prose",
			} {
				name := tc.id + "/" + tc.verb + "/excluded/" + code
				if code == "" {
					name += "empty"
				}
				check(name, opDecWith(tc.row, op137Row{"refusal_code": code}), "refusal")
			}
		}
		for _, tc := range []struct {
			name string
			row  op137Row
			code string
		}{
			{"recover", recovery, "recovery_not_eligible"},
			{"retry", base, "retry_not_applicable"},
			{"dispatch", spawn, "dispatch_not_admissible"},
			{"queued", queued, "slot_waiter_expired"},
		} {
			check("D21/"+tc.name, opDecWith(tc.row, op137Row{"refusal_code": tc.code}), "refusal")
		}

		// D30–34 isolate zero, missing and surplus attempts. D35 without
		// uniqueness admits a second complete row alongside the original.
		for _, tc := range []struct {
			name, suffix string
			row          op137Row
			value        any
		}{
			{"D30/accepted", "attempt_id", spawn, uuid.Nil},
			{"D30/queued", "attempt_id", queued, uuid.Nil},
			{"D30/expired", "attempt_id", expired, uuid.Nil},
			{"D31/accepted", "attempt", spawn, nil},
			{"D31/queued", "attempt", queued, nil},
			{"D32/expired", "attempt", expired, nil},
			{"D33/ordinary", "attempt", dispatchDenied, attempt},
			{"D34/recover", "attempt", recovery, attempt},
			{"D34/retry", "attempt", base, attempt},
			{"D34/recover-refused", "attempt", recoverDenied, attempt},
			{"D34/retry-refused", "attempt", retryDenied, attempt},
		} {
			check(tc.name, opDecWith(tc.row, op137Row{"dispatch_attempt_id": tc.value}), tc.suffix)
		}
		t.Run("null-code-with-attempt", func(t *testing.T) {
			row := opDecWith(expired, op137Row{"refusal_code": nil})
			opDecProbe(t, db, row, "attempt")
			op137Savepoint(t, db, func() {
				repositoryExec(t, db, "ALTER TABLE "+op137Table+" DROP CONSTRAINT operator_action_receipts_refusal")
				opDecProbe(t, db, row, "attempt")
			})
		})
		t.Run("D35/repeated-attempt", func(t *testing.T) {
			op137Savepoint(t, db, func() {
				repositoryExec(t, db, op137Insert, queued)
				op137CheckRow(t, db, queued)
				for _, next := range []op137Row{spawn, expired} {
					second := opDecWith(next, op137Row{"id": uuid.New(), "idempotency_key": uuid.NewString()})
					opDecProbe(t, db, second, "attempt_idx")
				}
				op137CheckRow(t, db, queued)
			})
		})

		// D36–44. Vary outcome independently of either detail. D37 admits
		// a wrong effect, whereas losing IS TRUE (D44) admits NULL alone.
		for _, tc := range allowed {
			id, opposite := "D41", "unknown"
			if tc.row["outcome"] == "unknown" {
				id, opposite = "D36", "none"
			}
			for _, outcome := range []string{opposite, "bogus", "observed", "failed"} {
				check(id+"/"+tc.name+"/"+outcome, opDecWith(tc.row, op137Row{"outcome": outcome}), "outcome")
			}
			if tc.row["outcome"] == "none" {
				check("D42/"+tc.name, opDecWith(tc.row, op137Row{"unknown_effect": "runner_spawn"}), "outcome")
				check("D43/"+tc.name, opDecWith(tc.row, op137Row{"unknown_since": decided}), "outcome")
				check("extra-both/"+tc.name, opDecWith(tc.row, op137Row{
					"unknown_effect": "runner_spawn", "unknown_since": decided,
				}), "outcome")
				check("surplus-spawn/"+tc.name, opDecWith(tc.row, op137Row{
					"outcome": "unknown", "unknown_effect": "runner_spawn", "unknown_since": decided,
				}), "outcome")
			}
		}
		for _, tc := range []struct {
			name    string
			changes op137Row
		}{
			{"D37/wrong-effect", op137Row{"unknown_effect": "other"}},
			{"D38/missing-since", op137Row{"unknown_since": nil}},
			{"D39/infinite", op137Row{"unknown_since": pgtype.Timestamptz{InfinityModifier: pgtype.Infinity, Valid: true}}},
			{"D39/negative-infinite", op137Row{"unknown_since": pgtype.Timestamptz{InfinityModifier: pgtype.NegativeInfinity, Valid: true}}},
			{"D40/earlier", op137Row{"unknown_since": decided.Add(-time.Microsecond)}},
			{"D44/missing-effect", op137Row{"unknown_effect": nil}},
			{"missing-both", op137Row{"unknown_effect": nil, "unknown_since": nil}},
			{"missing-spawn", op137Row{"outcome": "none", "unknown_effect": nil, "unknown_since": nil}},
		} {
			check(tc.name, opDecWith(spawn, tc.changes), "outcome")
		}
	})
}
