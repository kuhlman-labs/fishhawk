package server

import (
	"context"
	"encoding/json"
	"errors"
	"hash/crc32"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

type watchClearanceSender interface {
	Send(context.Context, crewmessage.SendParams) (*crewmessage.Row, error)
	SendGuarded(context.Context, crewmessage.SendParams, time.Time, crewmessage.SendGuard) (*crewmessage.Row, error)
}

// Like watchClearanceLockerFor, a seam for servers with in-memory stores.
var watchClearanceSenderFor = func(s *Server) watchClearanceSender {
	if s.cfg.CrewMailbox == nil {
		return nil
	}
	return s.cfg.CrewMailbox
}

// "WCLN" in the two-int key space. Keep clear of the R/A/L high bytes
// reserved in run/docs/receipt-locks.md. Collisions only serialize checks:
// proof always uses the full run, partition, actor, trigger and answer.
const watchClearanceLockNamespace int32 = 0x57434c4e

func watchClearanceNoticeKey(a watchClearanceAnsweredPayload) int32 {
	return int32(crc32.ChecksumIEEE([]byte(a.RunID.String() + "/" + a.Trigger)))
}

func watchClearanceGuardEnds(start, finish time.Time) (waitEnd, guardEnd time.Time) {
	remaining := finish.Sub(start)
	return start.Add(remaining / 2), start.Add(remaining * 2 / 3)
}

// watchClearanceDeliver consumes the record result once, including sequence
// zero on storage failure. An ambiguous write waits for the next event to
// check the chain. Only a guard failure can fall back on this event.
func (s *Server) watchClearanceDeliver(parent context.Context, w watchClearanceWindow, seat watchseat.Seat, a watchClearanceAnsweredPayload, sequence int64) {
	waitEnd, guardEnd := watchClearanceGuardEnds(time.Now(), w.finish)
	ctx, cancel := watchClearanceContext(parent, w.finish)
	defer cancel()
	warn := func(class string) {
		s.cfg.Logger.WarnContext(ctx, "watch clearance notice", "failure", class, "run_id", a.RunID)
	}
	sender := watchClearanceSenderFor(s)
	if sender == nil {
		warn("mailbox_unavailable")
		return
	}
	marked, err := watchClearanceNotice(seat, a, sequence, true)
	if err != nil {
		warn("invalid_notice")
		return
	}
	if sequence > 0 {
		// Identical validated inputs. Only the fixed detail suffix differs.
		ordinary, _ := watchClearanceNotice(seat, a, sequence, false)
		_, err = sender.SendGuarded(ctx, ordinary, guardEnd, func(check context.Context, tx pgx.Tx) (bool, error) {
			wait, stop := context.WithDeadline(check, waitEnd)
			defer stop()
			if _, err := tx.Exec(wait, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
				return false, err
			}
			if _, err := tx.Exec(wait, "SELECT pg_advisory_xact_lock($1, $2)", watchClearanceLockNamespace, watchClearanceNoticeKey(a)); err != nil {
				return false, err
			}
			// A separate statement after handoff sees the winner's commit.
			key, _ := json.Marshal(watchClearanceAnswerKey(a))
			var delivered bool
			err := tx.QueryRow(check, watchClearanceProofSQL, a.RunID, a.Trigger, ordinary.AccountID,
				ordinary.Actor.Kind, ordinary.Actor.Subject, sequence, key, ordinary.RawMessage, marked.RawMessage,
				CategoryWatchClearanceAnswered, crewmessage.CategorySent).Scan(&delivered)
			return !delivered, err
		})
	}
	if sequence <= 0 || errors.Is(err, crewmessage.ErrSendGuard) {
		if err != nil {
			warn("guard_failed")
		}
		_, err = sender.Send(ctx, marked)
	}
	var projection *crewmessage.ProjectionError
	switch {
	case errors.As(err, &projection):
		warn("projection_failed")
	case err != nil:
		warn("send_failed")
	}
}

// Match the entire canonical answer except the request id. Mutual array
// containment gives evidence set semantics (order and duplicates ignored).
// A run-only notice cannot attest to hidden targets, so it breaks continuity
// for that trigger. Bound the interval on BOTH sides: the later answer's
// sender may win the lock. The final a.same is explicit for readability:
// bounds already exclude every non-match except the current row, whose
// equality the first EXISTS requires. Only the boolean leaves Postgres.
//
// The notice templates are the actual send documents. Substitute only the
// audit reference and compare the complete root envelope, including the
// absence of thread_root_sequence. Neither a summary nor an index row proves
// delivery.
const watchClearanceProofSQL = `
WITH answers AS (
    SELECT sequence,
           actor_kind = $4 AND actor_subject = $5
           AND payload - 'amendment_id' - 'evidence' = $7::jsonb - 'evidence'
           AND payload->'evidence' @> ($7::jsonb->'evidence')
           AND payload->'evidence' <@ ($7::jsonb->'evidence') AS same
      FROM audit_entries
     WHERE run_id = $1 AND category = $10 AND account_id IS NOT DISTINCT FROM $3::uuid
       AND payload->>'trigger' = $2
), notices AS (
    SELECT sequence, payload, payload->'message' AS doc
      FROM audit_entries
     WHERE run_id IS NULL AND category = $11 AND account_id IS NOT DISTINCT FROM $3::uuid
       AND actor_kind = $4 AND actor_subject = $5
       AND payload #>> '{message,evidence,0,ref}' = $1::uuid::text
), breaks AS (
    SELECT sequence FROM answers WHERE same IS NOT TRUE
    UNION ALL
    SELECT sequence FROM notices
     WHERE doc #> '{evidence,1}' IS NULL
       AND doc->'anchor' = $8::jsonb->'anchor'
       AND starts_with(doc #>> '{payload,detail}', 'Run ' || $1::uuid::text || '. Trigger ' || $2 || '. ')
), bounds AS (
    SELECT max(sequence) FILTER (WHERE sequence < $6) AS lo,
           min(sequence) FILTER (WHERE sequence > $6) AS hi
      FROM breaks
)
SELECT EXISTS (SELECT FROM answers WHERE sequence = $6 AND same)
   AND EXISTS (
    SELECT FROM answers a
      JOIN notices n ON n.doc #>> '{evidence,1,ref}' = a.sequence::text
      CROSS JOIN bounds b
     WHERE a.same AND n.sequence > a.sequence
       AND (b.lo IS NULL OR a.sequence > b.lo)
       AND (b.hi IS NULL OR a.sequence < b.hi)
       AND n.payload IN (
           jsonb_build_object('message', jsonb_set($8::jsonb, '{evidence,1,ref}', to_jsonb(a.sequence::text))),
           jsonb_build_object('message', jsonb_set($9::jsonb, '{evidence,1,ref}', to_jsonb(a.sequence::text)))
       )
)`
