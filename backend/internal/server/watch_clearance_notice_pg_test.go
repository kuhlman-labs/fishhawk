package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

type clearanceDeliveryPG struct {
	*crewPG
	t    *testing.T
	seat watchseat.Seat
	a    watchClearanceAnsweredPayload
}

func clearanceNewDeliveryPG(t *testing.T, account string) *clearanceDeliveryPG {
	t.Helper()
	f := &clearanceDeliveryPG{crewPG: newCrewPG(t), t: t}
	f.seedAccounts(t)
	f.seat = watchseat.Seat{Repository: crewRepo, AccountID: account, Generation: 17}
	f.a = watchClearanceAnsweredFrom(f.accountRun(t, account), watchClearanceTriggerPlanSubmitted, "", 17, watchClearancePairs{},
		watchClearanceDecision{Outcome: "hold_recommended", Reason: "no_grant", Targets: []uuid.UUID{uuid.New()}}, watchClearanceCommitResult{})
	return f
}

func (f *clearanceDeliveryPG) seed(a watchClearanceAnsweredPayload) int64 {
	f.t.Helper()
	return f.seedOnStage(a, nil)
}

func (f *clearanceDeliveryPG) seedOnStage(a watchClearanceAnsweredPayload, stage *uuid.UUID) int64 {
	f.t.Helper()
	payload, err := json.Marshal(a)
	if err != nil {
		f.t.Fatal(err)
	}
	kind, actor := audit.ActorAgent, f.seat.Subject()
	e, err := f.audit.AppendChained(f.t.Context(), audit.ChainAppendParams{RunID: a.RunID, StageID: stage, Category: CategoryWatchClearanceAnswered,
		Timestamp: time.Now().UTC(), ActorKind: &kind, ActorSubject: &actor, Payload: payload})
	if err != nil {
		f.t.Fatal(err)
	}
	return e.Sequence
}

func (f *clearanceDeliveryPG) deliver(a watchClearanceAnsweredPayload, seq int64) {
	f.srv.watchClearanceDeliver(f.t.Context(), watchClearanceWindow{finish: time.Now().Add(timescale.D(5 * time.Second))}, f.seat, a, seq)
}

func (f *clearanceDeliveryPG) send(a watchClearanceAnsweredPayload) int64 {
	f.t.Helper()
	seq := f.seed(a)
	f.deliver(a, seq)
	return seq
}

func (f *clearanceDeliveryPG) counts(answers, notices int) {
	f.t.Helper()
	if aa, nn := f.count(f.t, CategoryWatchClearanceAnswered), f.count(f.t, crewmessage.CategorySent); aa != answers || nn != notices {
		f.t.Fatalf("committed answers/notices = %d/%d, want %d/%d", aa, nn, answers, notices)
	}
}

// Compare the entire envelope on the authoritative global chain. The fixed
// text and both document variants have independent goldens in TestWatchClearanceNotice.
func (f *clearanceDeliveryPG) expectNotice(a watchClearanceAnsweredPayload, seq int64, marked bool) int64 {
	f.t.Helper()
	p, err := watchClearanceNotice(f.seat, a, seq, marked)
	if err != nil {
		f.t.Fatal(err)
	}
	var sent int64
	err = f.pool.QueryRow(f.t.Context(), `SELECT sequence FROM audit_entries WHERE run_id IS NULL AND category='crew_message_sent'
		AND account_id IS NOT DISTINCT FROM $1::uuid AND actor_kind='agent' AND actor_subject=$2
		AND sequence > $3 AND payload=jsonb_build_object('message',$4::jsonb) ORDER BY sequence DESC LIMIT 1`,
		p.AccountID, p.Actor.Subject, seq, p.RawMessage).Scan(&sent)
	if err != nil {
		f.t.Fatalf("no exact notice for answer %d marked=%t: %v", seq, marked, err)
	}
	return sent
}

// Each sender has just one connection. Block at the entrance to the global
// chain append, after negative proof, so an unlocked rival also sees a miss.
type clearanceDeliveryDB struct {
	*pgxpool.Pool
	beforeAppend                 func(context.Context)
	beforeProjection             func(context.Context)
	fault                        string
	begins                       []time.Time
	waitEnd, proofEnd, commitEnd time.Time
}

func (d *clearanceDeliveryDB) Begin(ctx context.Context) (pgx.Tx, error) {
	end, _ := ctx.Deadline()
	d.begins = append(d.begins, end)
	if d.fault == "begin" && len(d.begins) == 1 {
		return nil, errors.New("private begin failure")
	}
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &clearanceDeliveryTx{Tx: tx, db: d}, nil
}

type clearanceDeliveryTx struct {
	pgx.Tx
	db *clearanceDeliveryDB
}

func (tx *clearanceDeliveryTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.HasPrefix(sql, "SET TRANSACTION") && tx.db.fault == "isolation" {
		// A client-side refusal leaves the transaction usable, so the
		// next statement cannot mask a missing error check.
		return pgconn.CommandTag{}, errors.New("private isolation refusal")
	}
	if len(args) == 2 && strings.Contains(sql, "pg_advisory_xact_lock") {
		tx.db.waitEnd, _ = ctx.Deadline()
		if tx.db.fault == "lock refusal" {
			return pgconn.CommandTag{}, errors.New("private lock refusal")
		}
	}
	if len(args) == 1 && strings.Contains(sql, "pg_advisory_xact_lock") && tx.db.beforeAppend != nil {
		tx.db.beforeAppend(ctx)
	}
	return tx.Tx.Exec(ctx, sql, args...)
}

func (f *clearanceDeliveryPG) replica() *clearanceDeliveryDB {
	f.t.Helper()
	cfg := f.pool.Config()
	cfg.MinConns, cfg.MaxConns = 0, 1
	// A missed READ COMMITTED override would reuse the pre-handoff snapshot.
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	pool, err := pgxpool.NewWithConfig(f.t.Context(), cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(pool.Close)
	if err := pool.Ping(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	return &clearanceDeliveryDB{Pool: pool}
}

func (f *clearanceDeliveryPG) race() {
	t := f.t
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(3*time.Second))
	defer cancel()
	start, release := make(chan struct{}), make(chan struct{})
	parked := make(chan struct{}, 2)
	var wg sync.WaitGroup
	defer func() { close(release); wg.Wait() }()
	finish := time.Now().Add(timescale.D(10 * time.Second))
	for range 2 {
		db := f.replica()
		db.beforeAppend = func(c context.Context) {
			parked <- struct{}{}
			select {
			case <-release:
			case <-c.Done():
			}
		}
		s := New(Config{CrewMailbox: crewmessage.NewMailbox(db, 0)})
		seq := f.seed(f.a)
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-start:
			case <-release: // fixture setup failed before both replicas were ready
				return
			}
			s.watchClearanceDeliver(ctx, watchClearanceWindow{finish: finish}, f.seat, f.a, seq)
		}()
	}
	close(start)
	select {
	case <-parked:
	case <-ctx.Done():
		t.Fatal("neither sender reached append")
	}
	for {
		var waiting bool
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_locks WHERE locktype='advisory' AND
			database=(SELECT oid FROM pg_database WHERE datname=current_database())
			AND classid= $1::int::oid AND objsubid=2 AND NOT granted)`, watchClearanceLockNamespace).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		select {
		case <-parked:
			t.Error("second negative proof before first commit")
			return
		case <-ctx.Done():
			t.Fatal("no waiting two-int transaction lock")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestWatchClearanceDeliveryPG(t *testing.T) {
	t.Run("different stages", func(t *testing.T) {
		f := clearanceNewDeliveryPG(t, "")
		first, second := f.stageOf(t, f.a.RunID), uuid.New()
		if _, err := f.pool.Exec(t.Context(), `INSERT INTO stages(id,run_id,sequence,stage_type,executor_kind,executor_ref,state)
			VALUES ($1,$2,2,'plan','agent','claude-code','running')`, second, f.a.RunID); err != nil {
			t.Fatal(err)
		}
		seq := f.seedOnStage(f.a, &first)
		f.deliver(f.a, seq)
		f.deliver(f.a, f.seedOnStage(f.a, &second))
		var stages int
		if err := f.pool.QueryRow(t.Context(), `SELECT count(DISTINCT stage_id) FROM audit_entries
			WHERE run_id=$1 AND category=$2`, f.a.RunID, CategoryWatchClearanceAnswered).Scan(&stages); err != nil || stages != 2 {
			t.Fatalf("distinct answer stages = %d, want 2 (err %v)", stages, err)
		}
		f.counts(2, 1)
		f.expectNotice(f.a, seq, false)
	})
	t.Run("interval", clearanceDeliveryIntervals)
	t.Run("decoy", clearanceDeliveryDecoys)
	t.Run("replicas", func(t *testing.T) {
		f := clearanceNewDeliveryPG(t, crewAccountA)
		f.race()
		f.counts(2, 1)
		var seq int64
		if err := f.pool.QueryRow(t.Context(), `SELECT (payload #>> '{message,evidence,1,ref}')::bigint FROM audit_entries WHERE category='crew_message_sent'`).Scan(&seq); err != nil {
			t.Fatal(err)
		}
		sent := f.expectNotice(f.a, seq, false)
		f.requireOwnership(t, sent, crewAccountA, nil)
		resp := decodeCrewGet(t, f.get(t, sent, "", asIdentity(crewBearer(crewAccountA, "read:audit"))))
		requireOnlyInsideEnvelope(t, resp.Rendered, "hold_recommended Captain attention required.")
	})
	t.Run("reverse", func(t *testing.T) {
		f := clearanceNewDeliveryPG(t, "")
		first := f.seed(f.a)
		last := f.send(f.a)
		f.deliver(f.a, first)
		f.counts(2, 1)
		f.expectNotice(f.a, last, false)
	})
}

func clearanceDeliveryIntervals(t *testing.T) {
	// The same actor may speak for many runs. An answer on another run
	// or in another account must neither supply proof nor interrupt ours.
	for _, scope := range []string{"other run", "foreign account", "other category", "different answer actor", "different answer kind", "missing current answer"} {
		t.Run(scope, func(t *testing.T) {
			f := clearanceNewDeliveryPG(t, crewAccountA)
			f.send(f.a)
			if scope == "missing current answer" {
				// Simulate a caller with a reference that cannot be verified.
				// A prior exact notice alone must not suppress this event.
				f.deliver(f.a, 999999)
				f.counts(1, 2)
				return
			}
			b := f.a
			b.Overflow++
			id, account, category, actor := b.RunID, crewAccountA, CategoryWatchClearanceAnswered, f.seat.Subject()
			kind := "agent"
			wantAnswers, wantNotices := 3, 1
			switch scope {
			case "other run":
				id = f.accountRun(t, crewAccountA)
			case "foreign account":
				account = crewAccountB
			case "other category":
				category, wantAnswers = "unrelated", 2
			case "different answer kind":
				kind, b, wantNotices = "user", f.a, 2
			case "different answer actor":
				actor, b, wantNotices = "watch/acme/other", f.a, 2
			}
			raw, err := json.Marshal(b)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.pool.Exec(t.Context(), `INSERT INTO audit_entries(id,run_id,account_id,category,actor_kind,actor_subject,payload,entry_hash)
				VALUES(gen_random_uuid(),$1,$2,$3,$4,$5,$6,'fixture')`, id, account, category, kind, actor, raw); err != nil {
				t.Fatal(err)
			}
			f.send(f.a)
			f.counts(wantAnswers, wantNotices)
		})
	}
	t.Run("interleaved trigger and normalized evidence", func(t *testing.T) {
		f := clearanceNewDeliveryPG(t, "")
		a := f.a
		a.Trigger, a.AmendmentID = watchClearanceTriggerAmendmentPending, uuid.NewString()
		a.Evidence = []string{"plan_absent", "scan_truncated", "plan_absent"}
		first := f.send(a)
		f.send(f.a)
		a.AmendmentID = uuid.NewString()
		a.Evidence = []string{"scan_truncated", "plan_absent"}
		f.send(a)
		f.counts(3, 2)
		f.expectNotice(a, first, false)
	})
	for _, name := range []string{"ABA", "unsent B", "reverse unsent B"} {
		t.Run(name, func(t *testing.T) {
			f := clearanceNewDeliveryPG(t, "")
			b := f.a
			b.LiveTargets = []uuid.UUID{uuid.New()}
			first := f.seed(f.a)
			middle := f.seed(b)
			last := f.seed(f.a)
			want := 2
			if name == "reverse unsent B" {
				first, last = last, first
			}
			f.deliver(f.a, first)
			if name == "ABA" {
				f.deliver(b, middle)
				want++
			}
			f.deliver(f.a, last)
			f.counts(3, want)
			f.expectNotice(f.a, first, false)
			f.expectNotice(f.a, last, false)
		})
	}
	t.Run("long equal interval", func(t *testing.T) {
		f := clearanceNewDeliveryPG(t, crewAccountA)
		first := f.send(f.a)
		f.history(1200, CategoryWatchClearanceAnswered)
		f.send(f.a)
		f.counts(1202, 1)
		f.expectNotice(f.a, first, false)
	})
	for _, tc := range []struct {
		name   string
		change func(*watchClearanceAnsweredPayload)
	}{
		{"generation", func(a *watchClearanceAnsweredPayload) { a.SeatGeneration++ }},
		{"reason", func(a *watchClearanceAnsweredPayload) { a.Reason = "automatic_holds_unavailable" }},
		{"outcome", func(a *watchClearanceAnsweredPayload) { a.Outcome, a.Reason = "clearance", "no_code_overlap" }},
		{"more evidence", func(a *watchClearanceAnsweredPayload) { a.Evidence = []string{"scan_truncated"} }},
		{"less evidence", func(a *watchClearanceAnsweredPayload) { a.Evidence = []string{} }},
		{"anonymous", func(a *watchClearanceAnsweredPayload) { a.UntenantedPeers++ }},
		{"overflow", func(a *watchClearanceAnsweredPayload) { a.Overflow++ }},
		{"new live target", func(a *watchClearanceAnsweredPayload) { a.LiveTargets = []uuid.UUID{uuid.New()} }},
		{"excluded", func(a *watchClearanceAnsweredPayload) { a.ExcludedTargets = []uuid.UUID{uuid.New()} }},
		{"stale", func(a *watchClearanceAnsweredPayload) { a.StaleTargets = []uuid.UUID{uuid.New()} }},
		{"peer", func(a *watchClearanceAnsweredPayload) { a.CodeOverlaps[0].RunID = uuid.New() }},
		{"code count", func(a *watchClearanceAnsweredPayload) { a.CodeOverlaps[0].PathCount++ }},
		{"docs count", func(a *watchClearanceAnsweredPayload) { a.DocsOnlyOverlaps[0].PathCount++ }},
		{"trigger", func(a *watchClearanceAnsweredPayload) { a.Trigger = watchClearanceTriggerAmendmentPending }},
		{"run", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := clearanceNewDeliveryPG(t, crewAccountA)
			a := f.a
			a.CodeOverlaps = []watchClearanceOverlapCount{{RunID: uuid.New(), PathCount: 2}}
			a.DocsOnlyOverlaps = []watchClearanceOverlapCount{{RunID: uuid.New(), PathCount: 3}}
			if tc.name == "less evidence" {
				a.Evidence = []string{"scan_truncated"}
			}
			f.send(a)
			if tc.change == nil {
				a.RunID = f.accountRun(t, crewAccountA)
			} else {
				tc.change(&a)
			}
			last := f.send(a)
			f.counts(2, 2)
			f.expectNotice(a, last, false)
		})
	}
}

// Bulk fixture outside a recent page. Only the sequence, partition and
// actual payload matter to proof, so these rows need no chain computation.
func (f *clearanceDeliveryPG) history(n int, category string) {
	f.t.Helper()
	raw, err := json.Marshal(f.a)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err = f.pool.Exec(f.t.Context(), `INSERT INTO audit_entries(id,run_id,account_id,category,actor_kind,actor_subject,payload,entry_hash)
		SELECT gen_random_uuid(),$1,NULLIF($2,'')::uuid,$3,'agent',$4,$5,'fixture' FROM generate_series(1,$6::int)`,
		f.a.RunID, f.seat.AccountID, category, f.seat.Subject(), raw, n); err != nil {
		f.t.Fatal(err)
	}
}

// Seed exactly one near-match, without calling the mailbox validation that
// would reject malformed decoys. A partial proof loses the second message.
func clearanceDeliveryDecoys(t *testing.T) {
	for _, name := range []string{"account", "null account", "actor", "actor kind", "repository", "sender", "recipient", "anchor", "type", "thread", "evidence link", "evidence kind", "summary suffix", "detail suffix", "response", "absent flag", "extra field", "extra root", "category", "run anchored", "notice precedes answer"} {
		t.Run(name, func(t *testing.T) {
			f := clearanceNewDeliveryPG(t, crewAccountA)
			var ref int64
			if name == "notice precedes answer" {
				if err := f.pool.QueryRow(t.Context(), `SELECT nextval('audit_entries_sequence_seq')+2`).Scan(&ref); err != nil {
					t.Fatal(err)
				}
			} else {
				ref = f.seed(f.a)
			}
			p, err := watchClearanceNotice(f.seat, f.a, ref, false)
			if err != nil {
				t.Fatal(err)
			}
			var doc map[string]any
			if err := json.Unmarshal(p.RawMessage, &doc); err != nil {
				t.Fatal(err)
			}
			root := map[string]any{"message": doc}
			payload := doc["payload"].(map[string]any)
			link := doc["evidence"].([]any)[1].(map[string]any)
			category := crewmessage.CategorySent
			switch name {
			case "account":
				id := uuid.MustParse(crewAccountB)
				p.AccountID = &id
			case "null account":
				p.AccountID = nil
			case "actor":
				p.Actor.Subject = "watch/acme/other"
			case "actor kind":
				p.Actor.Kind = "user"
			case "repository":
				doc["anchor"] = map[string]string{"repository": "acme/other"}
			case "sender":
				doc["sender_role"] = "planner"
			case "recipient":
				doc["recipient_role"] = "planner"
			case "anchor":
				doc["anchor"] = map[string]string{"issue_ref": "acme/tools#1"}
			case "type":
				doc["type"] = "consult"
			case "thread":
				root["thread_root_sequence"] = ref
			case "evidence link":
				link["ref"] = "999999"
			case "evidence kind":
				link["kind"] = "run"
			case "summary suffix":
				payload["summary"] = payload["summary"].(string) + " extra"
			case "detail suffix":
				payload["detail"] = payload["detail"].(string) + " extra"
			case "response":
				doc["response_required"] = true
			case "absent flag":
				delete(doc, "response_required")
			case "extra field":
				doc["extra"] = false
			case "extra root":
				root["extra"] = false
			case "category":
				category = "unrelated"
			}
			body, err := json.Marshal(root)
			if err != nil {
				t.Fatal(err)
			}
			if name == "run anchored" {
				_, err = f.audit.AppendChained(t.Context(), audit.ChainAppendParams{RunID: f.a.RunID, Category: category,
					Timestamp: time.Now().UTC(), ActorKind: &p.Actor.Kind, ActorSubject: &p.Actor.Subject, Payload: body})
			} else {
				_, err = f.audit.AppendGlobalChained(t.Context(), audit.GlobalChainAppendParams{AccountID: p.AccountID, Category: category,
					Timestamp: time.Now().UTC(), ActorKind: &p.Actor.Kind, ActorSubject: &p.Actor.Subject, Payload: body})
			}
			if err != nil {
				t.Fatal(err)
			}
			if name == "notice precedes answer" && f.seed(f.a) != ref {
				t.Fatal("fixture missed future answer sequence")
			}
			last := f.send(f.a)
			want := 2
			if category != crewmessage.CategorySent {
				want = 1
			}
			f.counts(2, want)
			f.expectNotice(f.a, last, false)
		})
	}
}

// Fail just one stage of a real mailbox transaction. The one-connection
// pool also catches an ordinary fallback started before guard rollback.
func (d *clearanceDeliveryDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if d.beforeProjection != nil {
		d.beforeProjection(ctx)
	}
	if d.fault == "projection" || d.fault == "marked projection" {
		return pgconn.CommandTag{}, errors.New("private projection failure")
	}
	return d.Pool.Exec(ctx, sql, args...)
}

func (tx *clearanceDeliveryTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if sql == watchClearanceProofSQL {
		tx.db.proofEnd, _ = ctx.Deadline()
		switch tx.db.fault {
		case "proof", "marked projection":
			return tx.Tx.QueryRow(ctx, "SELECT 1/0")
		case "proof timeout":
			return tx.Tx.QueryRow(ctx, "SELECT true FROM pg_sleep($1)", timescale.D(8*time.Second).Seconds())
		}
	}
	return tx.Tx.QueryRow(ctx, sql, args...)
}

func (tx *clearanceDeliveryTx) Commit(ctx context.Context) error {
	tx.db.commitEnd, _ = ctx.Deadline()
	switch tx.db.fault {
	case "rollback":
		_, _ = tx.Tx.Exec(ctx, "SELECT 1/0") // COMMIT on the aborted transaction reports rollback.
	case "uncertain absent":
		if err := tx.Rollback(ctx); err != nil {
			return err
		}
		return errors.New("private uncertain result")
	case "uncertain committed":
		if err := tx.Tx.Commit(ctx); err != nil {
			return err
		}
		return errors.New("private uncertain result")
	}
	return tx.Tx.Commit(ctx)
}

func (f *clearanceDeliveryPG) block() func() {
	f.t.Helper()
	tx, err := f.pool.Begin(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	release := sync.OnceFunc(func() { _ = tx.Rollback(context.Background()) })
	f.t.Cleanup(release)
	if _, err = tx.Exec(f.t.Context(), "SELECT pg_advisory_xact_lock($1,$2)", watchClearanceLockNamespace, watchClearanceNoticeKey(f.a)); err != nil {
		f.t.Fatal(err)
	}
	return release
}

func (f *clearanceDeliveryPG) checkAnswer(seq int64) {
	f.t.Helper()
	raw, err := json.Marshal(f.a)
	if err != nil {
		f.t.Fatal(err)
	}
	var ok bool
	if err := f.pool.QueryRow(f.t.Context(), `SELECT payload=$1::jsonb FROM audit_entries
		WHERE sequence=$2 AND run_id=$3 AND category=$4`, raw, seq, f.a.RunID, CategoryWatchClearanceAnswered).Scan(&ok); err != nil || !ok {
		f.t.Fatalf("lost original answer %d: %v", seq, err)
	}
}

// Once the fault clears only missing proof may trigger a fresh send.
func (f *clearanceDeliveryPG) successors(answers, notices int, proof bool) {
	f.t.Helper()
	f.srv.cfg.CrewMailbox = f.mailbox
	next := f.send(f.a)
	if !proof {
		notices++
		f.expectNotice(f.a, next, false)
	}
	f.counts(answers+1, notices)
	f.send(f.a)
	f.counts(answers+2, notices)
}

// Count calls before mailbox validation can mask invalid notice construction.
type clearanceDeliveryProbe struct {
	watchClearanceSender
	calls int
}

func (p *clearanceDeliveryProbe) Send(ctx context.Context, params crewmessage.SendParams) (*crewmessage.Row, error) {
	p.calls++
	return p.watchClearanceSender.Send(ctx, params)
}

func (p *clearanceDeliveryProbe) SendGuarded(ctx context.Context, params crewmessage.SendParams, end time.Time, guard crewmessage.SendGuard) (*crewmessage.Row, error) {
	p.calls++
	return p.watchClearanceSender.SendGuarded(ctx, params, end, guard)
}

func TestWatchClearanceRecoveryPG(t *testing.T) {
	t.Run("bounds and namespace", func(t *testing.T) {
		if got := watchClearanceLockNamespace; got != 0x57434c4e {
			t.Fatalf("lock namespace %#x: update crewmessage/README.md and run/docs/receipt-locks.md", got)
		}
		a := watchClearanceAnsweredPayload{RunID: uuid.MustParse("238d09cc-2c66-410e-b787-d65691d32188"), Trigger: "plan_submitted"}
		if got := uint32(watchClearanceNoticeKey(a)); got != 0x836b72c1 {
			t.Fatalf("plan lock key %#x", got)
		}
		a.Trigger = "scope_amendment_pending"
		if got := uint32(watchClearanceNoticeKey(a)); got != 0x2524393b {
			t.Fatalf("amendment lock key %#x", got)
		}
		start := time.Now()
		finish := start.Add(1200 * time.Millisecond)
		wait, proof := watchClearanceGuardEnds(start, finish)
		if wait.Sub(start) != 600*time.Millisecond || finish.Sub(proof) != 400*time.Millisecond {
			t.Fatalf("wait %v, reserve %v: update crewmessage/README.md", wait.Sub(start), finish.Sub(proof))
		}
	})
	for _, tc := range []struct {
		fault, class                 string
		marked, committed, projected bool
	}{
		{"lock expiry", "guard_failed", true, true, true},
		{"lock refusal", "guard_failed", true, true, true},
		{"prior delivery lock expiry", "guard_failed", true, true, true},
		{"proof", "guard_failed", true, true, true},
		{"prior delivery proof", "guard_failed", true, true, true},
		{"proof timeout", "guard_failed", true, true, true},
		{"begin", "guard_failed", true, true, true},
		{"isolation", "guard_failed", true, true, true},
		{"rollback", "send_failed", false, false, false},
		{"uncertain absent", "send_failed", false, false, false},
		{"uncertain committed", "send_failed", false, true, false},
		{"projection", "projection_failed", false, true, false},
		{"marked projection", "projection_failed", true, true, false},
		{"notice insert", "send_failed", false, false, false},
		{"ordinary", "", false, true, true},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			f := clearanceNewDeliveryPG(t, crewAccountA)
			db := f.replica()
			db.fault = strings.TrimPrefix(tc.fault, "prior delivery ")
			prior := 0
			if db.fault != tc.fault {
				f.send(f.a)
				prior++
			}
			if db.fault == "notice insert" {
				if _, err := db.Exec(t.Context(), `ALTER TABLE audit_entries ADD CONSTRAINT refuse_notice CHECK(category <> 'crew_message_sent')`); err != nil {
					t.Fatal(err)
				}
			}
			seq := f.seed(f.a)
			f.srv.cfg.CrewMailbox = crewmessage.NewMailbox(db, 0)
			logs := captureLogger(f.srv)
			release := func() {}
			if db.fault == "lock expiry" {
				release = f.block()
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			start := time.Now()
			budget := timescale.D(1200 * time.Millisecond)
			finish := start.Add(budget)
			f.srv.watchClearanceDeliver(ctx, watchClearanceWindow{finish: finish}, f.seat, f.a, seq)
			elapsed := time.Since(start)
			release()
			f.checkAnswer(seq)
			notices := prior
			if tc.committed {
				notices++
			}
			f.counts(prior+1, notices)
			if tc.committed {
				sent := f.expectNotice(f.a, seq, tc.marked)
				_, err := f.mailbox.Store().Get(t.Context(), sent)
				if (tc.projected && err != nil) || (!tc.projected && !errors.Is(err, crewmessage.ErrMessageNotFound)) {
					t.Fatalf("projected=%v, get: %v", tc.projected, err)
				}
			}
			if strings.Contains(logs.String(), "private") || tc.class != "" && !strings.Contains(logs.String(), "failure="+tc.class) || tc.class == "" && logs.Len() != 0 {
				t.Errorf("wrong closed failure for %s: %s", tc.fault, logs)
			}
			if db.fault == "lock expiry" && (elapsed < budget*4/10 || elapsed > budget) {
				t.Errorf("handoff elapsed %v, budget %v", elapsed, budget)
			}
			if db.fault == "proof timeout" && (elapsed < budget*6/10 || elapsed > budget) {
				t.Errorf("proof elapsed %v, budget %v", elapsed, budget)
			}
			wantBegins := 1
			if tc.marked {
				wantBegins++
			}
			if len(db.begins) != wantBegins || tc.marked && !db.begins[1].Equal(finish) {
				t.Fatalf("admissions %v, want %d, finish %v", db.begins, wantBegins, finish)
			}
			if db.fault == "ordinary" && (!db.begins[0].Equal(db.proofEnd) || !db.commitEnd.Equal(finish) ||
				db.proofEnd.Sub(start) < budget*65/100 || db.proofEnd.Sub(start) > budget*70/100 ||
				db.waitEnd.Sub(start) < budget*49/100 || db.waitEnd.Sub(start) > budget*55/100) {
				t.Errorf("admission %v wait %v proof %v commit %v finish %v", db.begins, db.waitEnd, db.proofEnd, db.commitEnd, finish)
			}
			if db.fault == "notice insert" {
				if _, err := db.Exec(t.Context(), `ALTER TABLE audit_entries DROP CONSTRAINT refuse_notice`); err != nil {
					t.Fatal(err)
				}
			}
			f.successors(prior+1, notices, tc.committed)
		})
	}
	t.Run("answer insert failed", func(t *testing.T) {
		f := clearanceNewDeliveryPG(t, "")
		body, err := json.Marshal(f.a)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.pool.Exec(t.Context(), `ALTER TABLE audit_entries ADD CONSTRAINT refuse_answer CHECK(category <> 'watch_clearance_answered')`); err != nil {
			t.Fatal(err)
		}
		_, err = f.audit.AppendChained(t.Context(), audit.ChainAppendParams{RunID: f.a.RunID, Timestamp: time.Now().UTC(), Category: CategoryWatchClearanceAnswered, Payload: body})
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.ConstraintName != "refuse_answer" {
			t.Fatalf("expected answer insert rejection: %v", err)
		}
		f.deliver(f.a, 0)
		f.counts(0, 1)
		sent := f.expectNotice(f.a, 0, true)
		var doc []byte
		if err := f.pool.QueryRow(t.Context(), `SELECT payload->'message' FROM audit_entries WHERE sequence=$1`, sent).Scan(&doc); err != nil {
			t.Fatal(err)
		}
		m, err := crewmessage.Parse(doc)
		if err != nil || len(m.Evidence) != 1 || m.Evidence[0].Kind != "run" || m.Evidence[0].Ref != f.a.RunID.String() ||
			!strings.Contains(m.Payload.Detail, "there is no audit reference") || !strings.HasSuffix(m.Payload.Detail, "This notice went out without a check for a repeat.") {
			t.Fatalf("missing marked run-only evidence: %s (%v)", doc, err)
		}
		if _, err = f.pool.Exec(t.Context(), `ALTER TABLE audit_entries DROP CONSTRAINT refuse_answer`); err != nil {
			t.Fatal(err)
		}
		f.successors(0, 1, false)
	})
	t.Run("conflicting unreferenced B", func(t *testing.T) {
		f := clearanceNewDeliveryPG(t, crewAccountA)
		f.send(f.a)
		b := f.a
		b.Outcome, b.Reason = "unknown", "check_timeout"
		f.deliver(b, 0)
		f.counts(1, 2)
		f.expectNotice(b, 0, true)
		f.successors(1, 2, false)
	})
	t.Run("other trigger run only", func(t *testing.T) {
		f := clearanceNewDeliveryPG(t, "")
		f.send(f.a)
		b := f.a
		b.Trigger = watchClearanceTriggerAmendmentPending
		f.deliver(b, 0)
		f.counts(1, 2)
		f.successors(1, 2, true)
	})
	t.Run("orphan index", func(t *testing.T) {
		f := clearanceNewDeliveryPG(t, "")
		seq := f.seed(f.a)
		if err := f.mailbox.Store().Upsert(t.Context(), crewmessage.Row{SentSequence: 9000, SentEntryHash: "orphan", Repository: f.seat.Repository,
			MessageType: crewmessage.TypeNotice, SenderRole: crewmessage.RoleWatch, RecipientRole: crewmessage.RoleCaptain,
			ThreadRootSequence: 9000, State: crewmessage.StateOpen, SentAt: time.Now().UTC(), LastAppliedSequence: 9000}); err != nil {
			t.Fatal(err)
		}
		f.deliver(f.a, seq)
		f.counts(1, 1)
		f.expectNotice(f.a, seq, false)
		f.successors(1, 1, true)
	})
	t.Run("corrupt proof", func(t *testing.T) {
		f := clearanceNewDeliveryPG(t, "")
		f.seed(f.a)
		kind, actor := audit.ActorAgent, f.seat.Subject()
		if _, err := f.audit.AppendGlobalChained(t.Context(), audit.GlobalChainAppendParams{
			Category: crewmessage.CategorySent, ActorKind: &kind, ActorSubject: &actor, Timestamp: time.Now().UTC(),
			Payload: json.RawMessage(`{"message":{"evidence":"bad","payload":null}}`)}); err != nil {
			t.Fatal(err)
		}
		f.counts(1, 1)
		f.successors(1, 1, false)
	})
	t.Run("unrelated history", func(t *testing.T) {
		f := clearanceNewDeliveryPG(t, "")
		f.send(f.a)
		f.history(1200, "unrelated")
		// Bury the proof on the global chain too.
		if _, err := f.pool.Exec(t.Context(), `INSERT INTO audit_entries(id,category,actor_kind,actor_subject,payload,entry_hash)
			SELECT gen_random_uuid(),'crew_message_sent','agent',$1,'{"message":{}}','fixture' FROM generate_series(1,1200)`, f.seat.Subject()); err != nil {
			t.Fatal(err)
		}
		f.successors(1, 1201, true)
	})
	t.Run("delayed projection", func(t *testing.T) {
		f := clearanceNewDeliveryPG(t, crewAccountA)
		db := f.replica()
		parked, release := make(chan struct{}), make(chan struct{})
		db.beforeProjection = func(ctx context.Context) {
			close(parked)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		s := New(Config{CrewMailbox: crewmessage.NewMailbox(db, 0)})
		seq := f.seed(f.a)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.watchClearanceDeliver(t.Context(), watchClearanceWindow{finish: time.Now().Add(timescale.D(10 * time.Second))}, f.seat, f.a, seq)
		}()
		resume := sync.OnceFunc(func() { close(release); wg.Wait() })
		defer resume()
		select {
		case <-parked:
		case <-time.After(timescale.D(3 * time.Second)):
			t.Fatal("no post-commit projection")
		}
		f.counts(1, 1)
		sent := f.expectNotice(f.a, seq, false)
		if _, err := f.mailbox.Store().Get(t.Context(), sent); !errors.Is(err, crewmessage.ErrMessageNotFound) {
			t.Fatalf("projection not delayed: %v", err)
		}
		f.successors(1, 1, true)
		resume()
		f.requireOwnership(t, sent, crewAccountA, nil)
	})
	for _, fault := range []string{"mailbox_unavailable", "invalid_notice", "send_failed"} {
		t.Run(fault, func(t *testing.T) {
			f := clearanceNewDeliveryPG(t, "")
			seq := f.seed(f.a)
			logs := captureLogger(f.srv)
			seat := f.seat
			probe := &clearanceDeliveryProbe{watchClearanceSender: f.mailbox}
			if fault != "mailbox_unavailable" {
				setVar(t, &watchClearanceSenderFor, func(*Server) watchClearanceSender { return probe })
			}
			switch fault {
			case "mailbox_unavailable":
				f.srv.cfg.CrewMailbox = nil
			case "invalid_notice":
				f.seat.AccountID = "private invalid account"
			case "send_failed":
				f.seat.Repository = "not a repository"
			}
			f.deliver(f.a, seq)
			f.counts(1, 0)
			f.checkAnswer(seq)
			want := 0
			if fault == "send_failed" {
				want = 1
			}
			if probe.calls != want {
				t.Fatalf("sender calls %d, want %d", probe.calls, want)
			}
			if !strings.Contains(logs.String(), "failure="+fault) || strings.Contains(logs.String(), "private") {
				t.Fatalf("wrong failure log: %s", logs)
			}
			f.seat = seat
			f.successors(1, 0, false)
		})
	}
}
