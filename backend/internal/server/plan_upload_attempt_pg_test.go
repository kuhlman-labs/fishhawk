package server

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan/planfixture"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagepin"
)

// earlierRunner is a runner whose attempt is over and that still runs.
type earlierRunner struct {
	key    ed25519.PrivateKey
	number int
}

// succeedRunner gives the next attempt its own key and returns the runner before it.
func (f *planRevision) succeedRunner() earlierRunner {
	f.t.Helper()
	old := earlierRunner{f.priv, f.number}
	key, err := f.s.cfg.SigningRepo.Issue(f.t.Context(), f.run, time.Hour)
	if err != nil {
		f.t.Fatal(err)
	}
	f.priv, f.number = key.PrivateKey, 0
	return old
}

func (f *planRevision) as(r earlierRunner, do func()) {
	f.t.Helper()
	key, number := f.priv, f.number
	f.priv, f.number = r.key, r.number
	do()
	f.priv, f.number = key, number
}

func (f *planRevision) fail() {
	f.t.Helper()
	if _, err := run.FailStage(f.t.Context(), f.runs, f.plan, run.FailureC, "runner lost"); err != nil {
		f.t.Fatal(err)
	}
}

func (f *planRevision) retry() {
	f.t.Helper()
	f.fail()
	f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/retry", nil, `{}`, http.StatusOK)
}

// put sets the plan stage's state without starting an attempt.
func (f *planRevision) put(state run.StageState) {
	f.t.Helper()
	number := f.stage(f.plan).Execution
	for _, q := range []string{"state = '" + string(state) + "'", "execution = " + strconv.Itoa(number)} {
		if _, err := f.pool.Exec(f.t.Context(), "UPDATE stages SET "+q+" WHERE id = $1", f.plan); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *planRevision) value(query string, args ...any) string {
	f.t.Helper()
	var out string
	if err := f.pool.QueryRow(context.Background(), query, args...).Scan(&out); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *planRevision) plans() int {
	f.t.Helper()
	all, err := f.s.cfg.ArtifactRepo.ListForStage(context.Background(), f.plan)
	if err != nil {
		f.t.Fatal(err)
	}
	return len(all)
}

func (f *planRevision) entries(category string) []*audit.Entry {
	f.t.Helper()
	out, err := f.s.cfg.AuditRepo.ListForRunByCategory(context.Background(), f.run, category)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

// snapshot is everything a refused request must leave alone.
func (f *planRevision) snapshot() string {
	f.t.Helper()
	return f.value(`SELECT jsonb_build_array(
		(SELECT to_jsonb(s) FROM stages s WHERE id = $1),
		(SELECT to_jsonb(r) FROM runs r WHERE id = $2),
		(SELECT jsonb_agg(id ORDER BY id) FROM artifacts WHERE stage_id = $1),
		(SELECT jsonb_agg(sequence ORDER BY sequence) FROM audit_entries WHERE run_id = $2 AND category <> $3))::text`,
		f.plan, f.run, CategoryPlanUploadRefused)
}

// uploadKinds is one body for every branch of the upload.
func uploadKinds(t *testing.T) map[string][]byte {
	return map[string][]byte{
		"plan": validPlanBytes(t), "invalid plan": invalidPlanBytes(), "clarification": validClarificationBytes(t),
		"grooming report": []byte(`{"kind":"grooming_report"}`), "upkeep report": []byte(`{"kind":"upkeep_report"}`),
		"comms report": []byte(`{"kind":"comms_report"}`), "not JSON": []byte("x"),
	}
}

// openStates are the states of a stage whose attempt is not over.
var openStates = []run.StageState{run.StageStatePending, run.StageStateAwaitingHostDispatch, run.StageStateDispatched,
	run.StageStateRunning, run.StageStateAwaitingApproval, run.StageStateAwaitingInput}

// Every way to a new attempt, driven to the point where the earlier runner is
// still alive.
var newAttempts = map[string]func(f *planRevision) (earlierRunner, []byte){
	"retry": func(f *planRevision) (earlierRunner, []byte) {
		f.prompt(f.plan)
		f.retry()
		return f.succeedRunner(), nil
	},
	"revision": func(f *planRevision) (earlierRunner, []byte) {
		f.attempt(validPlanBytes(f.t))
		f.revise()
		return f.succeedRunner(), validPlanBytes(f.t)
	},
	"answered clarification": func(f *planRevision) (earlierRunner, []byte) {
		f.prompt(f.plan)
		f.upload(validClarificationBytes(f.t), http.StatusCreated)
		f.state(run.StageStateAwaitingInput)
		f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/clarification", nil,
			`{"answers":[{"id":"auth-backend","answer":"Postgres"}]}`, http.StatusOK)
		return f.succeedRunner(), validClarificationBytes(f.t)
	},
	"revive": func(f *planRevision) (earlierRunner, []byte) {
		f.prompt(f.plan)
		f.fail()
		if _, err := f.pool.Exec(f.t.Context(), "UPDATE runs SET state = 'failed' WHERE id = $1", f.run); err != nil {
			f.t.Fatal(err)
		}
		f.call(http.MethodPost, "/v0/runs/"+f.run.String()+"/revive", nil, ``, http.StatusOK)
		if _, err := f.s.cfg.Orchestrator.Advance(f.t.Context(), f.run); err != nil {
			f.t.Fatal(err)
		}
		return f.succeedRunner(), nil
	},
}

func TestPlanUpload_EarlierAttemptIsRefused(t *testing.T) {
	for name, reopen := range newAttempts {
		t.Run(name, func(t *testing.T) {
			f := newPlanRevision(t)
			old, sentBefore := reopen(f)
			now := f.stage(f.plan)
			if old.number != 1 || now.Attempt() != 2 {
				t.Fatalf("attempts = %d and %d, want 1 and 2", old.number, now.Attempt())
			}
			bodies := uploadKinds(t)
			if sentBefore != nil {
				bodies["repeat of an accepted upload"] = sentBefore
			}
			refused, sizes := 0, map[string]int{}
			for _, body := range bodies {
				sizes[sha256Hex(body)] = len(body)
			}
			for _, state := range openStates {
				f.put(state)
				before := f.snapshot()
				f.as(old, func() {
					for kind, body := range bodies {
						for sent, code := range map[string]string{"1": stageAttemptSupersededCode, "": stageAttemptRequiredCode, "3": stageAttemptSupersededCode} {
							got := f.uploadAs(sent, body, http.StatusConflict)
							if !strings.Contains(got, `"`+code+`"`) {
								t.Errorf("%s, %s, attempt %q: %s; want %s", state, kind, sent, got, code)
							}
							refused++
						}
					}
				})
				if after := f.snapshot(); after != before {
					t.Errorf("%s: a refused upload changed something\nbefore %s\nafter  %s", state, before, after)
				}
			}
			rows := f.entries(CategoryPlanUploadRefused)
			if len(rows) != refused {
				t.Errorf("%s entries = %d, want one for each of %d refusals", CategoryPlanUploadRefused, len(rows), refused)
			}
			for _, row := range rows {
				var keys map[string]any
				if err := json.Unmarshal(row.Payload, &keys); err != nil {
					t.Fatal(err)
				}
				for k := range keys {
					switch k {
					case "stage_id", "reason", "current_attempt", "sent_attempt", "content_hash", "size_bytes":
					default:
						t.Errorf("entry carries %q: %s", k, row.Payload)
					}
				}
				size, _ := keys["size_bytes"].(float64)
				if hash, _ := keys["content_hash"].(string); keys["current_attempt"] != 2.0 || sizes[hash] != int(size) || size == 0 {
					t.Errorf("entry = %s, want the hash and size of one of the bodies", row.Payload)
				}
			}
			f.put(run.StageStateDispatched)
			b := f.attempt(secondPlan(t))
			f.implementsB(b, `{"decision":"approve","plan_artifact_id":"`+b+`"}`)
		})
	}
}

func TestPlanUpload_EarlierAttemptIsRefusedAfterTheEnd(t *testing.T) {
	f := newPlanRevision(t)
	f.attempt(validPlanBytes(t))
	f.revise()
	old := f.succeedRunner()
	f.attempt(secondPlan(t))
	f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/approvals", nil, `{"decision":"approve"}`, http.StatusOK)
	f.state(run.StageStateSucceeded)
	if got := f.upload(secondPlan(t), http.StatusOK); !strings.Contains(got, `"idempotent":true`) {
		t.Errorf("repeat in the same attempt = %s, want the stored plan", got)
	}
	f.as(old, func() {
		if got := f.upload(validPlanBytes(t), http.StatusConflict); !strings.Contains(got, stageAttemptSupersededCode) {
			t.Errorf("answer = %s, want %s", got, stageAttemptSupersededCode)
		}
	})
}

// An older runner names no attempt. In the first one there is nothing to mistake
// it for.
func TestPlanUpload_NoNumberInTheFirstAttempt(t *testing.T) {
	f := newPlanRevision(t)
	f.promptAs("", f.plan, http.StatusOK)
	f.trace()
	f.uploadAs("", validPlanBytes(t), http.StatusCreated)
	f.s.bgReviews.Wait()
	f.state(run.StageStateAwaitingApproval)
	for _, bad := range []string{"0", "-1", "01", "+1", "1.0", "manual", "unknown", "x"} {
		f.uploadAs(bad, validPlanBytes(t), http.StatusBadRequest)
	}
}

// The first attempt stored its plan and was given up before the review. The same
// plan from the second attempt is another one: it has its own review, and only
// that one opens the gate.
func TestPlanUpload_SamePlanInANewAttemptIsReviewed(t *testing.T) {
	f := newPlanRevision(t)
	f.prompt(f.plan)
	first := f.storeUnreviewed(validPlanBytes(t))
	f.retry()
	f.succeedRunner()
	f.reviewer.hold = make(chan struct{})
	second := f.ship(validPlanBytes(t))
	if first == second {
		t.Fatalf("the second attempt was answered with plan %s of the first", first)
	}
	approvals, vote := "/v0/stages/"+f.plan.String()+"/approvals", `{"decision":"approve","plan_artifact_id":"`+second+`"}`
	if got := f.call(http.MethodPost, approvals, nil, vote, http.StatusConflict); !strings.Contains(got, "agent_review_pending") {
		t.Errorf("refusal = %s, want agent_review_pending", got)
	}
	close(f.reviewer.hold)
	f.s.bgReviews.Wait()
	if n := len(f.entries("plan_review_started")); n != 1 {
		t.Errorf("review rounds = %d, want 1", n)
	}
	f.call(http.MethodPost, approvals, nil, vote, http.StatusOK)
	f.state(run.StageStateSucceeded)
}

func (f *planRevision) storeUnreviewed(body []byte) string {
	f.t.Helper()
	v, attempt := "standard_v1", f.stage(f.plan).Attempt()
	a, err := f.s.cfg.ArtifactRepo.Create(f.t.Context(), artifact.CreateParams{StageID: f.plan, Kind: artifact.KindPlan,
		SchemaVersion: &v, Content: body, ContentHash: sha256Hex(body), Execution: &attempt})
	if err != nil {
		f.t.Fatal(err)
	}
	return a.ID.String()
}

// The upload retry inside one attempt gets the same plan and id back, also when
// both arrive at once.
func TestPlanUpload_RepeatInTheSameAttempt(t *testing.T) {
	f := newPlanRevision(t)
	a := f.attempt(validPlanBytes(t))
	if got := f.upload(validPlanBytes(t), http.StatusOK); !strings.Contains(got, a) {
		t.Errorf("repeat = %s, want plan %s", got, a)
	}
	f.revise()
	f.succeedRunner()
	f.prompt(f.plan)
	f.trace()

	start := make(chan struct{})
	var wg sync.WaitGroup
	codes, ids := make([]int, 4), make([]uuid.UUID, 4)
	for i := range codes {
		wg.Go(func() {
			<-start
			w := f.serve("2", http.MethodPost, f.uploadPath(), validPlanBytes(t), string(validPlanBytes(t)))
			var got planResponse
			_ = json.Unmarshal(w.Body.Bytes(), &got)
			codes[i], ids[i] = w.Code, got.ID
		})
	}
	close(start)
	wg.Wait()
	f.s.bgReviews.Wait()
	created := 0
	for i, code := range codes {
		if code == http.StatusCreated {
			created++
		} else if code != http.StatusOK {
			t.Errorf("upload %d = %d", i, code)
		}
		if ids[i] != ids[0] || ids[i].String() == a || ids[i] == uuid.Nil {
			t.Errorf("ids = %v, want one new id", ids)
		}
	}
	if created != 1 || f.plans() != 2 || len(f.entries("plan_review_started")) != 2 {
		t.Errorf("created = %d, plans = %d, rounds = %d; want 1, 2, 2", created, f.plans(), len(f.entries("plan_review_started")))
	}
}

// overtake runs upload while another transaction holds the stage, lets it reach
// its first write, and reopens the stage before it can go on.
func (f *planRevision) overtake(upload func()) {
	f.t.Helper()
	ctx := f.t.Context()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT 1 FROM stages WHERE id = $1 FOR NO KEY UPDATE", f.plan); err != nil {
		f.t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); upload() }()
	for deadline := time.Now().Add(20 * time.Second); f.value(`SELECT count(*)::text FROM pg_stat_activity
		WHERE datname = current_database() AND wait_event_type = 'Lock'`) == "0"; {
		select {
		case <-done:
			f.t.Fatal("the upload never waited for the stage")
		default:
		}
		if time.Now().After(deadline) {
			f.t.Fatal("the upload did not reach the stage lock")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// An upload that waits for the stage must not hold the run: whoever reopens the
	// stage takes both, the stage first.
	if _, err := tx.Exec(ctx, "SELECT 1 FROM runs WHERE id = $1 FOR UPDATE NOWAIT", f.run); err != nil {
		f.t.Fatal(err)
	}
	f.reopenIn(tx)
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	<-done
}

func (f *planRevision) reopenIn(q interface {
	SendBatch(context.Context, *pgx.Batch) pgx.BatchResults
}) {
	b := &pgx.Batch{}
	for _, to := range []string{"failed", "pending", "dispatched"} {
		b.Queue("UPDATE stages SET state = $2 WHERE id = $1", f.plan, to)
	}
	if err := q.SendBatch(context.Background(), b).Close(); err != nil {
		f.t.Error(err)
	}
}

func (f *planRevision) wantOvertaken(before string, code int, answer string) {
	f.t.Helper()
	var body errorEnvelope
	dec := json.NewDecoder(strings.NewReader(answer))
	if err := dec.Decode(&body); err != nil || code != http.StatusConflict || body.Error.Code != stageAttemptSupersededCode {
		f.t.Errorf("answer = %d %s (%v), want %s", code, answer, err, stageAttemptSupersededCode)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		f.t.Errorf("answer = %s, want one JSON object", answer)
	}
	if st := f.stage(f.plan); st.Attempt() != 2 || st.State != run.StageStateDispatched || st.FailureCategory != nil {
		f.t.Errorf("stage = %s in attempt %d, want the new attempt untouched", st.State, st.Attempt())
	}
	if n := len(f.entries(CategoryPlanUploadRefused)); n != 1 {
		f.t.Errorf("%s entries = %d, want 1", CategoryPlanUploadRefused, n)
	}
	if before != "" {
		if after := f.value(writtenByUpload, f.plan, f.run, CategoryPlanUploadRefused); after != before {
			f.t.Errorf("the overtaken upload wrote something\nbefore %s\nafter  %s", before, after)
		}
	}
}

const writtenByUpload = `SELECT jsonb_build_array(
	(SELECT count(*) FROM artifacts WHERE stage_id = $1),
	(SELECT jsonb_agg(category ORDER BY sequence) FROM audit_entries WHERE run_id = $2 AND category <> $3))::text`

// The stage is reopened after the upload was accepted and before its first write.
func TestPlanUpload_OvertakenBeforeItsFirstWrite(t *testing.T) {
	for kind, body := range map[string][]byte{"plan": validPlanBytes(t), "invalid plan": invalidPlanBytes(), "clarification": validClarificationBytes(t),
		"coerced plan": coercedPlan(t), "grooming report": validGroomingReportBytes(t)} {
		t.Run(kind, func(t *testing.T) {
			f := newPlanRevision(t)
			f.prompt(f.plan)
			before := f.value(writtenByUpload, f.plan, f.run, CategoryPlanUploadRefused)
			var code int
			var answer string
			f.overtake(func() {
				w := f.serve("1", http.MethodPost, f.uploadPath(), body, string(body))
				code, answer = w.Code, w.Body.String()
			})
			f.wantOvertaken(before, code, answer)
			f.succeedRunner()
			f.attempt(secondPlan(t))
		})
	}
}

// afterCreate runs then once an artifact was stored.
type afterCreate struct {
	artifact.Repository
	then func()
}

func (a *afterCreate) Create(ctx context.Context, p artifact.CreateParams) (*artifact.Artifact, error) {
	out, err := a.Repository.Create(ctx, p)
	a.then()
	return out, err
}

// The stage is reopened after the plan was stored: nobody reviews it, and the
// new attempt stays as it is.
func TestPlanUpload_OvertakenBeforeItsReview(t *testing.T) {
	f := newPlanRevision(t)
	f.prompt(f.plan)
	// Later than the check before the reviews, so that only the entry itself can
	// notice it.
	records := f.s.cfg.AuditRepo
	f.reopenBefore("plan_review_started")
	got := f.upload(validPlanBytes(t), http.StatusConflict)
	f.s.bgReviews.Wait()
	f.wantOvertaken("", http.StatusConflict, got)
	if n := len(f.reviewer.calls) + len(f.entries("plan_review_started")); n != 0 {
		t.Errorf("reviews and rounds = %d, want none", n)
	}
	f.s.cfg.AuditRepo = records
	f.succeedRunner()
	f.attempt(validPlanBytes(t))
}

// The same for a report: no entry of the earlier attempt lands in the new one.
func TestPlanUpload_OvertakenReportLeavesNoEntry(t *testing.T) {
	f := newPlanRevision(t)
	f.prompt(f.plan)
	f.s.cfg.ArtifactRepo = &afterCreate{Repository: f.s.cfg.ArtifactRepo, then: func() { f.reopenIn(f.pool) }}
	f.wantOvertaken("", http.StatusConflict, f.upload(validGroomingReportBytes(t), http.StatusConflict))
	if n := len(f.entries(CategoryGroomingReportRecorded)); n != 0 {
		t.Errorf("%s entries = %d, want none", CategoryGroomingReportRecorded, n)
	}
}

// A round lost to a restart is not started again for a plan whose attempt is over.
func TestPlanUpload_LostRoundOfAnEarlierAttemptIsNotRestarted(t *testing.T) {
	f := newPlanRevision(t)
	f.attempt(validPlanBytes(t))
	round, calls := f.entries("plan_review_started")[0], len(f.reviewer.calls)
	if slug := f.s.redispatchPlanRound(t.Context(), f.run, round.Sequence); slug != "" {
		t.Fatalf("restart in the same attempt = %s, want a round", slug)
	}
	f.s.bgReviews.Wait()
	if n := len(f.entries("plan_review_started")); n != 2 || len(f.reviewer.calls) == calls {
		t.Fatalf("rounds = %d, reviews = %d; want a second round", n, len(f.reviewer.calls))
	}
	calls = len(f.reviewer.calls)
	f.revise()
	f.s.redispatchPlanRound(t.Context(), f.run, round.Sequence)
	f.s.bgReviews.Wait()
	if n := len(f.entries("plan_review_started")); n != 2 || len(f.reviewer.calls) != calls {
		t.Errorf("rounds = %d, reviews = %d after the revision, want no more", n, len(f.reviewer.calls))
	}
}

// beforeAppend runs then before an entry of category is appended.
type beforeAppend struct {
	audit.Repository
	category string
	then     func(ctx context.Context) error
}

func (b *beforeAppend) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if p.Category == b.category {
		if err := b.then(ctx); err != nil {
			return nil, err
		}
	}
	return b.Repository.AppendChained(ctx, p)
}

func (f *planRevision) reopenBefore(category string) {
	reopen := sync.OnceFunc(func() { f.reopenIn(f.pool) })
	f.s.cfg.AuditRepo = &beforeAppend{f.s.cfg.AuditRepo, category, func(context.Context) error { reopen(); return nil }}
}

// coercedPlan is a plan the server completes with the time of the attempt.
func coercedPlan(t *testing.T) []byte {
	t.Helper()
	b, err := json.Marshal(planfixture.Valid(func(p map[string]any) { p["generated_by"] = "claude-code" }))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The server completes such a plan with a time. A repeat still finds it.
func TestPlanUpload_RepeatOfACoercedPlan(t *testing.T) {
	f := newPlanRevision(t)
	f.prompt(f.plan)
	f.trace()
	if _, err := f.pool.Exec(t.Context(), "UPDATE stages SET dispatched_at = '2026-01-02T03:04:05Z' WHERE id = $1", f.plan); err != nil {
		t.Fatal(err)
	}
	f.upload(coercedPlan(t), http.StatusCreated)
	if got := f.value("SELECT content::text FROM artifacts WHERE stage_id = $1", f.plan); !strings.Contains(got, "2026-01-02T03:04:05Z") {
		t.Errorf("plan = %s, want the time of the attempt", got)
	}
	f.s.bgReviews.Wait()
	f.upload(coercedPlan(t), http.StatusOK)
	f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/approvals", nil, `{"decision":"approve"}`, http.StatusOK)
	f.state(run.StageStateSucceeded)
	f.upload(coercedPlan(t), http.StatusOK)
	if n := f.plans(); n != 1 {
		t.Errorf("plans = %d, want 1", n)
	}
}

func TestPlanUpload_CoercedPlanWithoutADispatchTime(t *testing.T) {
	f := newPlanRevision(t)
	f.prompt(f.plan)
	f.trace()
	if _, err := f.pool.Exec(t.Context(), "UPDATE stages SET dispatched_at = NULL WHERE id = $1", f.plan); err != nil {
		t.Fatal(err)
	}
	f.upload(coercedPlan(t), http.StatusCreated)
	f.s.bgReviews.Wait()
	var by struct {
		Timestamp time.Time `json:"timestamp"`
	}
	if err := json.Unmarshal([]byte(f.value("SELECT content->>'generated_by' FROM artifacts WHERE stage_id = $1", f.plan)), &by); err != nil {
		t.Fatal(err)
	}
	if age := time.Since(by.Timestamp); age < -time.Second || age > time.Minute {
		t.Errorf("time in the plan = %s, want now", by.Timestamp)
	}
}

// The refusal of a plan with both a decomposition and a split proposal found no
// retry left, and the stage is reopened before it writes its entry.
func TestPlanUpload_OvertakenRefusalLeavesNoEntry(t *testing.T) {
	f := newPlanRevision(t)
	f.prompt(f.plan)
	f.s.cfg.Orchestrator = nil // no automatic retry
	f.reopenBefore(planDecompositionWithSplitProposalCode)
	f.wantOvertaken("", http.StatusConflict, f.upload(uploadExclusivityBody(t, true, true), http.StatusConflict))
	if n := len(f.entries(planDecompositionWithSplitProposalCode)); n != 0 {
		t.Errorf("entries = %d, want none", n)
	}
}

// The first upload stored the report and failed on its entry. The repeat repairs
// that, but not for an attempt that is over by then.
func TestPlanUpload_OvertakenRepairLeavesNoEntry(t *testing.T) {
	f := newPlanRevision(t)
	f.prompt(f.plan)
	entries := f.s.cfg.AuditRepo
	f.s.cfg.AuditRepo = &beforeAppend{entries, CategoryGroomingReportRecorded, func(context.Context) error { return errors.New("no") }}
	f.upload(validGroomingReportBytes(t), http.StatusInternalServerError)
	f.s.cfg.AuditRepo = entries
	f.reopenBefore(CategoryGroomingReportRecorded)
	f.wantOvertaken("", http.StatusConflict, f.upload(validGroomingReportBytes(t), http.StatusConflict))
	if n := len(f.entries(CategoryGroomingReportRecorded)); n != 0 {
		t.Errorf("entries = %d, want none", n)
	}
}

// beforeAttempts makes the run's rows look the way migration 0144 leaves
// existing ones: every stage in attempt 2, and no attempt on a stored plan.
func (f *planRevision) beforeAttempts() {
	f.t.Helper()
	for _, q := range []string{"UPDATE stages SET execution = 2 WHERE run_id = $1",
		"UPDATE artifacts SET execution = NULL WHERE stage_id IN (SELECT id FROM stages WHERE run_id = $1)"} {
		if _, err := f.pool.Exec(f.t.Context(), q, f.run); err != nil {
			f.t.Fatal(err)
		}
	}
}

// A plan that was at its gate before stages counted their attempts, with its
// reviews done, is approved, rejected and revised as before.
func TestPlanFromBeforeAttempts(t *testing.T) {
	parked := func(t *testing.T) (*planRevision, string) {
		f := newPlanRevision(t)
		id := f.attempt(secondPlan(t))
		f.beforeAttempts()
		return f, id
	}
	approve := func(id string) string { return `{"decision":"approve","plan_artifact_id":"` + id + `"}` }

	t.Run("approve", func(t *testing.T) {
		f, id := parked(t)
		calls := len(f.reviewer.calls)
		f.implementsB(id, approve(id))
		if len(f.reviewer.calls) != calls || len(f.entries("plan_review_started")) != 1 {
			t.Errorf("reviews = %d, want the %d from before and no new round", len(f.reviewer.calls), calls)
		}
	})
	t.Run("approve without a plan id", func(t *testing.T) {
		f, id := parked(t)
		f.implementsB(id, `{"decision":"approve"}`)
	})
	t.Run("reject", func(t *testing.T) {
		f, id := parked(t)
		f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/approvals", nil,
			`{"decision":"reject","comment":"not like this","plan_artifact_id":"`+id+`"}`, http.StatusOK)
		f.state(run.StageStateFailed)
		if st := f.stage(f.impl); st.State != run.StageStatePending {
			t.Errorf("implement stage = %s, want pending", st.State)
		}
	})
	t.Run("revise", func(t *testing.T) {
		f, old := parked(t)
		f.revise()
		// The same bytes: the plan of attempt 3 is another plan, with its own review.
		id := f.attempt(secondPlan(t))
		if id == old || f.number != 3 || len(f.entries("plan_review_started")) != 2 {
			t.Errorf("plan %s (before: %s) in attempt %d with %d rounds, want its own in attempt 3 and 2 rounds",
				id, old, f.number, len(f.entries("plan_review_started")))
		}
		f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/approvals", nil, approve(old), http.StatusConflict)
		f.implementsB(id, approve(id))
	})
	t.Run("never started", func(t *testing.T) {
		f := newPlanRevision(t)
		f.beforeAttempts()
		f.put(run.StageStatePending)
		got := f.call(http.MethodPost, "/v0/runs/"+f.run.String()+"/stages/"+f.plan.String()+"/host-dispatch", nil, "{}", http.StatusOK)
		if !strings.Contains(got, `"transitioned":true`) || !strings.Contains(got, `"stage_execution":2`) {
			t.Errorf("host-dispatch = %s, want a start of attempt 2", got)
		}
		id := f.attempt(secondPlan(t))
		if f.number != 2 {
			t.Errorf("the prompt names attempt %d, want 2", f.number)
		}
		f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/approvals", nil, approve(id), http.StatusOK)
		f.state(run.StageStateSucceeded)
	})
}

// A plan from before plans carried an attempt: its lost round belongs to the
// attempt the restart found. Here the plan is revised after that.
func TestReconcile_LostRoundOfAnUnnumberedPlan(t *testing.T) {
	for _, revised := range []bool{false, true} {
		t.Run(strconv.FormatBool(revised), func(t *testing.T) {
			f := newPlanRevision(t)
			f.attempt(validPlanBytes(t))
			if _, err := f.pool.Exec(t.Context(), "UPDATE artifacts SET execution = NULL WHERE stage_id = $1", f.plan); err != nil {
				t.Fatal(err)
			}
			round := f.entries("plan_review_started")[0]
			system := audit.ActorKind("system")
			if _, err := f.s.cfg.AuditRepo.AppendChained(t.Context(), audit.ChainAppendParams{RunID: f.run, StageID: &f.plan,
				Timestamp: time.Now().UTC(), Category: round.Category, ActorKind: &system, Payload: round.Payload}); err != nil {
				t.Fatal(err)
			}
			calls := len(f.reviewer.calls)
			f.s.processStart = time.Now().Add(time.Hour)
			f.s.cfg.AuditRepo = &beforeAppend{f.s.cfg.AuditRepo, categoryReviewRoundRedispatched, func(context.Context) error {
				if revised {
					f.reopenIn(f.pool)
				}
				return nil
			}}
			if _, err := f.s.reconcileRunOrphanedReviewsForBoot(t.Context(), f.run); err != nil {
				t.Fatal(err)
			}
			f.s.bgReviews.Wait()
			if n := len(f.entries(categoryReviewRoundRedispatched)); n != 1 {
				t.Fatalf("%s entries = %d, want 1", categoryReviewRoundRedispatched, n)
			}
			if n := len(f.entries("plan_review_started")); (n == 3) == revised || (len(f.reviewer.calls) > calls) == revised {
				t.Errorf("rounds = %d, reviews = %d (before: %d), revised = %v", n, len(f.reviewer.calls), calls, revised)
			}
		})
	}
}

// The stage is reopened during a gating review. Neither verdict moves the new
// attempt.
func TestPlanUpload_OvertakenDuringItsReview(t *testing.T) {
	gating := strings.NewReplacer("authority: advisory", "authority: gating", "human: 1", "human: 0").Replace(planRevisionSpec)
	for _, verdict := range []planreview.Verdict{planreview.VerdictApprove, planreview.VerdictReject} {
		t.Run(string(verdict), func(t *testing.T) {
			f := newPlanRevisionFor(t, gating)
			f.prompt(f.plan)
			f.trace()
			f.reviewer.verdict = &planreview.ReviewVerdict{Verdict: verdict}
			f.reviewer.during = sync.OnceFunc(func() { f.reopenIn(f.pool) })
			f.wantOvertaken("", http.StatusConflict, f.upload(validPlanBytes(t), http.StatusConflict))
			id := f.value("SELECT id::text FROM artifacts WHERE stage_id = $1", f.plan)
			if rows := f.entries("plan_reviewed"); len(rows) == 0 || planreview.PlanArtifactID(rows[0].Payload) != id || !strings.Contains(string(rows[0].Payload), string(verdict)) {
				t.Errorf("plan_reviewed = %v, want the %s of plan %s", rows, verdict, id)
			}
		})
	}
}

// A gating round lost to a restart refuses the repeat of its own plan, not the
// repeat of the next attempt's.
func TestPlanUpload_LostRoundOfAnotherPlan(t *testing.T) {
	for _, own := range []bool{false, true} {
		t.Run(strconv.FormatBool(own), func(t *testing.T) {
			f := newPlanRevision(t)
			f.prompt(f.plan)
			reviewed := f.storeUnreviewed(validPlanBytes(t))
			f.retry()
			f.succeedRunner()
			f.prompt(f.plan)
			if second := f.storeUnreviewed(validPlanBytes(t)); own {
				reviewed = second
			}
			payload, _ := json.Marshal(map[string]any{"configured_agents": 1, "authority": "gating", "plan_artifact_id": reviewed})
			system := audit.ActorKind("system")
			if _, err := f.s.cfg.AuditRepo.AppendChained(t.Context(), audit.ChainAppendParams{RunID: f.run, StageID: &f.plan,
				Timestamp: time.Now().UTC(), Category: "plan_review_started", ActorKind: &system, Payload: payload}); err != nil {
				t.Fatal(err)
			}
			f.s.processStart = time.Now().Add(time.Hour)
			want := http.StatusOK
			if own {
				want = http.StatusConflict
			}
			f.upload(validPlanBytes(t), want)
		})
	}
}

// The new attempt has already ended when the failure of the earlier one reaches
// the stage. That is a refusal for the attempt, not for the state.
func TestFailStage_OfAnEarlierAttempt(t *testing.T) {
	for _, state := range []run.StageState{run.StageStateSucceeded, run.StageStateCancelled, run.StageStateFailed, run.StageStateAwaitingChildren} {
		t.Run(string(state), func(t *testing.T) {
			f := newPlanRevision(t)
			f.reopenIn(f.pool)
			f.put(state)
			before := f.snapshot()
			ctx := stagepin.With(t.Context(), f.plan, 1)
			var superseded stagepin.SupersededError
			if _, err := run.FailStage(ctx, f.runs, f.plan, run.FailureB, "x"); !errors.As(err, &superseded) || !planUploadOvertaken(ctx, f.plan) {
				t.Errorf("err = %v, want a SupersededError that the pin remembers", err)
			}
			if after := f.snapshot(); after != before {
				t.Errorf("before %s\nafter  %s", before, after)
			}
		})
	}
}

// afterRunning runs then once a stage was moved to running.
type afterRunning struct {
	run.Repository
	then func()
}

func (a *afterRunning) TransitionStageFrom(ctx context.Context, id uuid.UUID, from, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	out, err := a.Repository.(run.StageCASTransitioner).TransitionStageFrom(ctx, id, from, to, c)
	if to == run.StageStateRunning && err == nil {
		a.then()
	}
	return out, err
}

// The stage is reopened between the two steps dispatched -> running -> failed,
// and the new attempt is running as well: only the attempt tells them apart.
func TestReap_ReopenedBetweenItsTwoSteps(t *testing.T) {
	f := newPlanRevision(t)
	repo := &afterRunning{f.runs, func() { f.reopenIn(f.pool); f.put(run.StageStateRunning) }}
	ctx := stagepin.With(t.Context(), f.plan, 1)
	var superseded stagepin.SupersededError
	if _, err := failStageForReap(ctx, repo, f.plan, run.StageStateDispatched, run.FailureC, "x", true, ""); !errors.As(err, &superseded) {
		t.Errorf("err = %v, want a SupersededError", err)
	}
	if st := f.stage(f.plan); st.State != run.StageStateRunning || st.Attempt() != 2 {
		t.Errorf("stage = %s in attempt %d, want running in 2", st.State, st.Attempt())
	}
}

// The three automatic retries share one body. Each of its four ends is told
// apart, and only a completed retry spends budget.
func TestPlanUpload_AutomaticRetryIsOneTransaction(t *testing.T) {
	for _, category := range []string{categoryPlanSchemaRetry, categoryPlanScopeRetry, categoryPlanGeneratedSurfaceRetry} {
		t.Run(category, func(t *testing.T) {
			f := newPlanRevision(t)
			f.prompt(f.plan)
			reopen := func(attempt int) (bool, bool) {
				ctx := stagepin.With(t.Context(), f.plan, attempt)
				granted, _ := f.s.reopenPlanStageUnderBudget(ctx, f.run, f.plan, category, 1, "x",
					func(n int) (json.RawMessage, error) { return json.Marshal(map[string]any{"attempt": n}) })
				return granted, planUploadOvertaken(ctx, f.plan)
			}
			check := func(what string, attempt int, granted, overtaken bool, spent, current int) {
				t.Helper()
				g, o := reopen(attempt)
				if n, st := len(f.entries(category)), f.stage(f.plan); g != granted || o != overtaken || n != spent || st.Attempt() != current {
					t.Errorf("%s: granted %v, overtaken %v, entries %d, attempt %d; want %v, %v, %d, %d", what, g, o, n, st.Attempt(), granted, overtaken, spent, current)
				}
			}
			exec := func(sql string) {
				t.Helper()
				if _, err := f.pool.Exec(t.Context(), sql); err != nil {
					t.Fatal(err)
				}
			}
			exec(`CREATE FUNCTION refuse_pending() RETURNS trigger AS $$ BEGIN
				IF NEW.state = 'pending' THEN RAISE EXCEPTION 'no'; END IF; RETURN NEW; END $$ LANGUAGE plpgsql`)
			exec(`CREATE TRIGGER refuse_pending BEFORE UPDATE ON stages FOR EACH ROW EXECUTE FUNCTION refuse_pending()`)
			check("failed", 1, false, false, 0, 1)
			f.state(run.StageStateRunning)
			exec(`DROP TRIGGER refuse_pending ON stages`)
			check("of another attempt", 2, false, true, 0, 1)
			check("completed", 1, true, false, 1, 2)
			f.state(run.StageStateDispatched)
			check("spent", 2, false, false, 1, 2)
			f.state(run.StageStateDispatched)
		})
	}
}

// Each automatic retry through its own route: a completed one opens the next
// attempt, one that cannot reopen the stage leaves nothing behind.
func TestPlanUpload_AutomaticRetryRoutes(t *testing.T) {
	files := func(paths ...string) []byte {
		var out []plan.ScopeFile
		for _, p := range paths {
			out = append(out, plan.ScopeFile{Path: p, Operation: plan.FileOpModify})
		}
		return genSurfacePlanBody(t, out, nil)
	}
	for category, tc := range map[string]struct {
		base, body         []byte
		answer, failedWith int
		failedState        run.StageState
	}{
		categoryPlanSchemaRetry:           {nil, invalidPlanBytes(), http.StatusBadRequest, http.StatusBadRequest, run.StageStateFailed},
		categoryPlanScopeRetry:            {files("a.go", "b.go"), files("a.go"), http.StatusCreated, http.StatusCreated, run.StageStateAwaitingApproval},
		categoryPlanGeneratedSurfaceRetry: {nil, files(gsOpenAPI), http.StatusCreated, http.StatusCreated, run.StageStateAwaitingApproval},
	} {
		for _, fails := range []bool{false, true} {
			t.Run(category+"/fails "+strconv.FormatBool(fails), func(t *testing.T) {
				f := newPlanRevision(t)
				if tc.base != nil {
					f.attempt(tc.base)
					f.revise()
				}
				f.prompt(f.plan)
				f.trace()
				attempt := f.stage(f.plan).Attempt()
				if fails {
					for _, sql := range []string{`CREATE FUNCTION refuse_pending() RETURNS trigger AS $$ BEGIN
						IF NEW.state = 'pending' THEN RAISE EXCEPTION 'no'; END IF; RETURN NEW; END $$ LANGUAGE plpgsql`,
						`CREATE TRIGGER refuse_pending BEFORE UPDATE ON stages FOR EACH ROW EXECUTE FUNCTION refuse_pending()`} {
						if _, err := f.pool.Exec(t.Context(), sql); err != nil {
							t.Fatal(err)
						}
					}
				}
				answer, state, entries, next := tc.answer, run.StageStateDispatched, 1, attempt+1
				if fails {
					answer, state, entries, next = tc.failedWith, tc.failedState, 0, attempt
				}
				f.upload(tc.body, answer)
				f.s.bgReviews.Wait()
				st := f.stage(f.plan)
				if n := len(f.entries(category)); n != entries || st.State != state || st.Attempt() != next {
					t.Errorf("entries = %d, stage = %s in attempt %d; want %d, %s, %d", n, st.State, st.Attempt(), entries, state, next)
				}
			})
		}
	}
}

// A stage that FailStage does not fail is not reopened by an automatic retry
// either, in any state, and the budget is not touched. The same holds for a stage
// that has failed already: a person may have rejected the plan.
func TestPlanUpload_AutomaticRetryRefusesWhatFailStageRefuses(t *testing.T) {
	refused := 0
	for _, state := range []run.StageState{run.StageStatePending, run.StageStateAwaitingHostDispatch, run.StageStateDispatched,
		run.StageStateRunning, run.StageStateAwaitingApproval, run.StageStateAwaitingChildren, run.StageStateAwaitingInput,
		run.StageStateAwaitingScopeDecision, run.StageStateAwaitingDeployApproval, run.StageStateAwaitingDeployment,
		run.StageStateSucceeded, run.StageStateFailed, run.StageStateCancelled, run.StageStateSuperseded} {
		t.Run(string(state), func(t *testing.T) {
			f := newPlanRevision(t)
			f.put(state)
			before := f.snapshot()
			ctx := stagepin.With(t.Context(), f.plan, 1)
			system := audit.ActorKind("system")
			_, err := f.runs.(run.PinnedStageReopener).ReopenStageUnderBudget(ctx, f.plan, run.FailureA, "x", audit.ChainAppendParams{
				RunID: f.run, StageID: &f.plan, Timestamp: time.Now().UTC(), Category: categoryPlanSchemaRetry, ActorKind: &system,
			}, 1, func(int) (json.RawMessage, error) { return json.RawMessage(`{}`), nil })
			after := f.snapshot()
			if err == nil {
				f.put(state)
			}
			_, failErr := run.FailStage(t.Context(), f.runs, f.plan, run.FailureA, "x")
			var a, b run.InvalidTransitionError
			if state == run.StageStateFailed {
				if !errors.As(err, &a) {
					t.Errorf("retry of a failed stage = %v, want a refusal", err)
				}
			} else if (err == nil) != (failErr == nil) || errors.Is(err, run.ErrStageParked) != errors.Is(failErr, run.ErrStageParked) || errors.As(err, &a) != errors.As(failErr, &b) {
				t.Errorf("retry = %v, FailStage = %v; want the same refusal", err, failErr)
			}
			if err != nil {
				refused++
				if after != before {
					t.Errorf("a refused retry changed something\nbefore %s\nafter  %s", before, after)
				}
			}
		})
	}
	if refused != 5 {
		t.Errorf("refused states = %d, want 5", refused)
	}
}

// The same through the upload: a plan stage that waits for child runs stays.
func TestPlanUpload_InvalidPlanForAParkedStage(t *testing.T) {
	f := newPlanRevision(t)
	f.prompt(f.plan)
	f.put(run.StageStateAwaitingChildren)
	f.upload(invalidPlanBytes(), http.StatusBadRequest)
	f.state(run.StageStateAwaitingChildren)
	if n := len(f.entries(categoryPlanSchemaRetry)); n != 0 || f.stage(f.plan).Attempt() != 1 {
		t.Errorf("entries = %d, attempt = %d; want 0 and 1", n, f.stage(f.plan).Attempt())
	}
}

// overtakenAt makes the stage move on just before an entry of category, for
// repositories without a stage lock.
func overtakenAt(repo audit.Repository, category string, stageID uuid.UUID) *beforeAppend {
	return &beforeAppend{repo, category, func(ctx context.Context) error { return stagepin.Check(ctx, stageID, 2) }}
}

// What a prompt shows is recorded for the attempt it is served to: later checks
// read the newest entry. An overtaken request records nothing and gets no prompt.
func TestPrompt_OvertakenBeforeItRecordsWhatItShows(t *testing.T) {
	refused := func(t *testing.T, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), stageAttemptSupersededCode) {
			t.Errorf("answer = %d %s, want %s", w.Code, w.Body, stageAttemptSupersededCode)
		}
	}
	t.Run("user reports", func(t *testing.T) {
		f := newCSHandlerFixture(t, nil)
		f.s.cfg.AuditRepo = overtakenAt(f.au, CategoryCommsScanGathered, f.plan.ID)
		refused(t, f.signed(t))
	})
	t.Run("issue", func(t *testing.T) {
		h := newICRefreshHarness(t)
		runID, stageID, priv := h.seed(t, credentialedRefreshRun(), run.StageTypePlan)
		h.serveLateSteer("new body")
		h.s.cfg.AuditRepo = overtakenAt(h.au, issueContextRenderedCategory, stageID)
		refused(t, promptRequest(t, h.s, runID, stageID, priv, ""))
		if n := len(h.refreshedRows(t, "")); n != 0 {
			t.Errorf("%s entries = %d, want none", issueContextRefreshedCategory, n)
		}
	})
	t.Run("on postgres", func(t *testing.T) {
		f := newPlanRevision(t)
		row, err := f.runs.GetRun(t.Context(), f.run)
		if err != nil {
			t.Fatal(err)
		}
		f.reopenIn(f.pool)
		ctx := stagepin.With(t.Context(), f.plan, 1)
		if _, _, err := f.s.recordCommsScanGathered(ctx, f.run, f.plan, commsTestPayload("1", "UR-issue-1")); err == nil {
			t.Error("the gather was recorded")
		}
		f.s.appendIssueContextRendered(ctx, row, f.plan, 1, issueContextRefresh{digest: "x"})
		if n := len(f.entries(CategoryCommsScanGathered)) + len(f.entries(issueContextRenderedCategory)); n != 0 {
			t.Errorf("entries = %d, want none", n)
		}
	})
}

// A delegated approval of the new attempt waits for the new plan's reviews too.
func TestPlanUpload_DelegatedApprovalInANewAttempt(t *testing.T) {
	f := newPlanRevisionFor(t, delegationSpecYAML)
	f.s.cfg.ConcernRepo = newFakeConcernRepo()
	f.attempt(inBudgetPlanBytes(t))
	f.revise()
	f.succeedRunner()
	f.reviewer.hold = make(chan struct{})
	second := f.ship(inBudgetPlanBytes(t))
	approvals, vote := "/v0/stages/"+f.plan.String()+"/approvals", `{"decision":"approve","delegated":true,"plan_artifact_id":"`+second+`"}`
	if w := f.serve("", http.MethodPost, approvals, nil, vote); w.Code < 400 {
		t.Errorf("answer = %d %s, want a refusal before the reviews", w.Code, w.Body)
	}
	f.state(run.StageStateAwaitingApproval)
	close(f.reviewer.hold)
	f.s.bgReviews.Wait()
	f.call(http.MethodPost, approvals, nil, vote, http.StatusOK)
	f.state(run.StageStateSucceeded)
}

// A runner that comes for its prompt late must not take the new attempt over.
func TestPrompt_EarlierAttemptIsRefused(t *testing.T) {
	f := newPlanRevision(t)
	f.prompt(f.plan)
	f.retry()
	old := f.succeedRunner()
	for _, state := range append(openStates, run.StageStateSucceeded, run.StageStateFailed) {
		f.put(state)
		before := f.snapshot()
		f.as(old, func() {
			if got := f.promptAs("1", f.plan, http.StatusConflict); !strings.Contains(got, stageAttemptSupersededCode) {
				t.Errorf("%s: %s, want %s", state, got, stageAttemptSupersededCode)
			}
		})
		if after := f.snapshot(); after != before {
			t.Errorf("%s: a refused prompt changed something\nbefore %s\nafter  %s", state, before, after)
		}
	}
	f.put(run.StageStateDispatched)
	before := f.snapshot()
	for _, older := range []string{"", stageExecutionUnknown} {
		if got := f.promptAs(older, f.plan, http.StatusConflict); !strings.Contains(got, stageAttemptRequiredCode) {
			t.Errorf("attempt %q: %s, want %s", older, got, stageAttemptRequiredCode)
		}
	}
	for _, bad := range []string{"0", "Manual", "02"} {
		f.promptAs(bad, f.plan, http.StatusBadRequest)
	}
	if after := f.snapshot(); after != before {
		t.Errorf("a refused prompt changed something\nbefore %s\nafter  %s", before, after)
	}
	if got := f.promptAs(stageExecutionManual, f.plan, http.StatusOK); !strings.Contains(got, `"stage_execution":2`) {
		t.Errorf("a runner started by hand gets %s, want attempt 2", got)
	}
	f.state(run.StageStateRunning)
}

// The stage is reopened after the prompt request was accepted and before it moves
// the stage. The earlier runner does not start the new attempt.
func TestPrompt_OvertakenBeforeItStartsTheStage(t *testing.T) {
	f := newPlanRevision(t)
	var code int
	var answer string
	f.overtake(func() {
		w := f.serve("1", http.MethodGet, "/v0/stages/"+f.plan.String()+"/prompt", []byte("prompt:"+f.plan.String()), "")
		code, answer = w.Code, w.Body.String()
	})
	if code != http.StatusConflict || !strings.Contains(answer, stageAttemptSupersededCode) {
		t.Errorf("answer = %d %s, want %s", code, answer, stageAttemptSupersededCode)
	}
	if st := f.stage(f.plan); st.Attempt() != 2 || st.State != run.StageStateDispatched || st.StartedAt != nil {
		t.Errorf("stage = %s in attempt %d, want the new attempt not started", st.State, st.Attempt())
	}
}

// An unsigned request learns nothing about the attempt.
func TestPrompt_EarlierAttemptNeedsASignature(t *testing.T) {
	f := newPlanRevision(t)
	f.prompt(f.plan)
	f.retry()
	if w := f.serve("1", http.MethodGet, "/v0/stages/"+f.plan.String()+"/prompt", nil, ""); strings.Contains(w.Body.String(), stageAttemptSupersededCode) || w.Code < 400 {
		t.Errorf("answer = %d %s", w.Code, w.Body)
	}
}

// Other stages accept a runner that names no attempt; one that names another
// attempt is refused there as well.
func TestPrompt_ImplementStage(t *testing.T) {
	f := newPlanRevision(t)
	b := f.attempt(validPlanBytes(t))
	f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/approvals", nil, `{"decision":"approve","plan_artifact_id":"`+b+`"}`, http.StatusOK)
	if _, err := run.FailStage(t.Context(), f.runs, f.impl, run.FailureC, "runner lost"); err != nil {
		t.Fatal(err)
	}
	f.call(http.MethodPost, "/v0/stages/"+f.impl.String()+"/retry", nil, `{}`, http.StatusOK)
	f.promptAs("1", f.impl, http.StatusConflict)
	f.promptAs("", f.impl, http.StatusOK)
	f.promptAs("2", f.impl, http.StatusOK)
}

// The host reports the end of a runner. A report about an earlier attempt, or one
// that does not say which attempt it is about, leaves the new one alone.
func TestReapFailure_NamesItsAttempt(t *testing.T) {
	path := func(f *planRevision) string {
		return "/v0/runs/" + f.run.String() + "/stages/" + f.plan.String() + "/reap-failure"
	}
	body := func(more string) string { return `{"category":"C","reason":"runner died","exit_code":1` + more + `}` }

	f := newPlanRevision(t)
	f.prompt(f.plan)
	f.retry()
	for _, state := range openStates {
		f.put(state)
		before := f.snapshot()
		for more, code := range map[string]string{
			`,"expected_execution":1`: stageAttemptSupersededCode,
			``:                        stageAttemptRequiredCode,
		} {
			if got := f.call(http.MethodPost, path(f), nil, body(more), http.StatusConflict); !strings.Contains(got, code) {
				t.Errorf("%s: %s, want %s", state, got, code)
			}
		}
		if after := f.snapshot(); after != before {
			t.Errorf("%s: a refused report changed something\nbefore %s\nafter  %s", state, before, after)
		}
	}
	for _, bad := range []string{"0", `"2"`, "2.0", "null", "-1"} {
		f.call(http.MethodPost, path(f), nil, body(`,"expected_execution":`+bad), http.StatusBadRequest)
	}
	for _, state := range []run.StageState{run.StageStateDispatched, run.StageStateRunning} {
		f.put(state)
		f.call(http.MethodPost, path(f), nil, body(`,"expected_execution":2`), http.StatusOK)
		f.state(run.StageStateFailed)
	}

	t.Run("an older host in the first attempt", func(t *testing.T) {
		f := newPlanRevision(t)
		f.call(http.MethodPost, path(f), nil, body(``), http.StatusOK)
		f.state(run.StageStateFailed)
	})
	t.Run("reopened inside the report", func(t *testing.T) {
		for more := range map[string]bool{``: true, `,"expected_execution":1`: true} {
			f := newPlanRevision(t)
			f.prompt(f.plan)
			var code int
			var answer string
			f.overtake(func() {
				w := f.serve("", http.MethodPost, path(f), nil, body(more))
				code, answer = w.Code, w.Body.String()
			})
			if code != http.StatusConflict || !strings.Contains(answer, stageAttemptSupersededCode) {
				t.Errorf("answer = %d %s, want %s", code, answer, stageAttemptSupersededCode)
			}
			f.state(run.StageStateDispatched)
		}
	})
}

// The stage is reopened after the report failed it and before the report
// advances the run: the next attempt is not dispatched on its behalf.
func TestReapFailure_ReopenedBeforeTheAdvance(t *testing.T) {
	for _, more := range []string{`,"expected_execution":1`, ``} {
		f := newPlanRevision(t)
		f.prompt(f.plan)
		f.s.cfg.AuditRepo = &beforeAppend{f.s.cfg.AuditRepo, CategoryDispatchReaperFailed, func(ctx context.Context) error {
			f.state(run.StageStateFailed)
			_, err := f.runs.RetryStage(context.WithoutCancel(t.Context()), f.plan, run.StageStatePending)
			return err
		}}
		f.call(http.MethodPost, "/v0/runs/"+f.run.String()+"/stages/"+f.plan.String()+"/reap-failure", nil,
			`{"category":"C","reason":"runner died","exit_code":1`+more+`}`, http.StatusOK)
		f.state(run.StageStatePending)
		if got := f.stage(f.plan).Attempt(); got != 2 {
			t.Errorf("attempt = %d, want 2", got)
		}
	}
}

// The host learns the number of the attempt it starts from every successful
// answer of the marker, and the stage read carries the same one.
func TestStageExecution_OnTheHostRoutes(t *testing.T) {
	f := newPlanRevision(t)
	f.prompt(f.plan)
	f.retry()
	f.put(run.StageStateAwaitingHostDispatch)
	marker := "/v0/runs/" + f.run.String() + "/stages/" + f.plan.String() + "/host-dispatch"
	for _, want := range []string{`"transitioned":true`, `"transitioned":false`} {
		if got := f.call(http.MethodPost, marker, nil, `{}`, http.StatusOK); !strings.Contains(got, want) || !strings.Contains(got, `"stage_execution":2`) {
			t.Errorf("host-dispatch = %s, want %s and attempt 2", got, want)
		}
	}
	for _, read := range []string{"/v0/stages/" + f.plan.String(), "/v0/runs/" + f.run.String() + "/stages"} {
		if got := f.call(http.MethodGet, read, nil, "", http.StatusOK); !strings.Contains(got, `"stage_execution":2`) {
			t.Errorf("%s = %s, want attempt 2", read, got)
		}
	}
}

// A repository that names the attempt refuses a repeat under its lock.
func TestPlanArtifact_DuplicateUnderTheLock(t *testing.T) {
	f := newPlanRevision(t)
	f.prompt(f.plan)
	id := f.storeUnreviewed(validPlanBytes(t))
	v, one, body := "standard_v1", 1, validPlanBytes(t)
	_, err := f.s.cfg.ArtifactRepo.Create(t.Context(), artifact.CreateParams{StageID: f.plan, Kind: artifact.KindPlan,
		SchemaVersion: &v, Content: body, ContentHash: sha256Hex(body), Execution: &one})
	var dup *artifact.DuplicateError
	if !errors.As(err, &dup) || dup.Existing.ID.String() != id {
		t.Errorf("err = %v, want DuplicateError with plan %s", err, id)
	}
}

// failsDuring checks what an upload leaves behind whose stage failed while it
// was processed: the stage as the failure left it, no review, no next stage. After
// a reported failure a retry plans again; a rejected plan needs a new run. The
// document is stored, and a repeat still finds it.
func (f *planRevision) failsDuring(before *run.Stage, rounds int, body []byte, answer string) {
	f.t.Helper()
	f.s.bgReviews.Wait()
	var refusal errorEnvelope
	dec := json.NewDecoder(strings.NewReader(answer))
	if err := dec.Decode(&refusal); err != nil || refusal.Error.Code != "stage_terminal" || refusal.Error.Details["state"] != "failed" {
		f.t.Errorf("answer = %s (%v), want stage_terminal", answer, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		f.t.Errorf("answer = %s, want one JSON object", answer)
	}
	stored := f.value("SELECT id::text FROM artifacts WHERE stage_id = $1 ORDER BY created_at DESC, id LIMIT 1", f.plan)
	var repeat planResponse
	if got := f.upload(body, http.StatusOK); json.Unmarshal([]byte(got), &repeat) != nil || !repeat.Idempotent || repeat.ID.String() != stored {
		f.t.Errorf("repeat = %s, want %s again", got, stored)
	}
	st := f.stage(f.plan)
	if st.State != run.StageStateFailed || st.FailureCategory == nil || *st.FailureCategory != *before.FailureCategory ||
		st.FailureReason == nil || *st.FailureReason != *before.FailureReason || st.Attempt() != before.Attempt() {
		f.t.Errorf("stage = %s, want it as the failure left it", f.value("SELECT to_jsonb(s)::text FROM stages s WHERE id = $1", f.plan))
	}
	if n := len(f.entries("plan_review_started")); n != rounds {
		f.t.Errorf("review rounds = %d, want %d", n, rounds)
	}
	if n := len(f.entries(categoryPlanScopeRetry)) + len(f.entries(categoryPlanGeneratedSurfaceRetry)); n != 0 {
		f.t.Errorf("automatic retries = %d, want 0", n)
	}
	if st := f.stage(f.impl); st.State != run.StageStatePending {
		f.t.Errorf("implement stage = %s, want pending", st.State)
	}
	if *before.FailureCategory == run.FailureD {
		return
	}
	attempt := st.Attempt()
	f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/retry", nil, `{}`, http.StatusOK)
	f.prompt(f.plan)
	f.put(run.StageStateRunning)
	f.upload(validPlanBytes(f.t), http.StatusCreated)
	if st := f.stage(f.plan); st.Attempt() != attempt+1 || (st.State != run.StageStateAwaitingApproval && st.State != run.StageStateSucceeded) {
		f.t.Errorf("after the retry the stage = %s in attempt %d", st.State, st.Attempt())
	}
	f.s.bgReviews.Wait()
}

// A person rejects the plan at the gate while another plan of the same attempt
// is being processed. The rejection stands, also where the server would have
// retried by itself.
func TestPlanUpload_RejectedWhileItIsProcessed(t *testing.T) {
	files := func(paths ...string) []byte {
		var out []plan.ScopeFile
		for _, p := range paths {
			out = append(out, plan.ScopeFile{Path: p, Operation: plan.FileOpModify})
		}
		return genSurfacePlanBody(t, out, nil)
	}
	for name, body := range map[string][]byte{"plan": files("a.go", "b.go", "c.go"), "narrower plan": files("a.go"),
		"generated file missing": files("a.go", "b.go", gsOpenAPI)} {
		t.Run(name, func(t *testing.T) {
			f := newPlanRevision(t)
			f.attempt(files("a.go", "b.go"))
			f.revise()
			f.attempt(files("a.go", "b.go"))
			rounds := len(f.entries("plan_review_started"))
			var rejected *run.Stage
			reject := sync.OnceFunc(func() {
				f.call(http.MethodPost, "/v0/stages/"+f.plan.String()+"/approvals", nil, `{"decision":"reject","comment":"no"}`, http.StatusOK)
				rejected = f.stage(f.plan)
			})
			f.s.cfg.AuditRepo = &beforeAppend{f.s.cfg.AuditRepo, "plan_generated", func(context.Context) error { reject(); return nil }}
			answer := f.upload(body, http.StatusConflict)
			if rejected == nil || rejected.State != run.StageStateFailed {
				t.Fatalf("stage after the rejection = %v", rejected)
			}
			f.failsDuring(rejected, rounds, body, answer)
		})
	}
}

// The runner is reported as gone during the last step before the upload settles
// the stage. Without an approval gate the next stage would start.
func TestPlanUpload_FailedBeforeItSettles(t *testing.T) {
	gating := strings.NewReplacer("authority: advisory", "authority: gating", "human: 1", "human: 0").Replace(planRevisionSpec)
	for _, gate := range []bool{true, false} {
		for _, kind := range []string{"plan", "grooming report"} {
			t.Run(kind+"/gate "+strconv.FormatBool(gate), func(t *testing.T) {
				f := newPlanRevisionFor(t, gating)
				if _, err := f.pool.Exec(t.Context(), "UPDATE stages SET requires_approval = $2 WHERE id = $1", f.plan, gate); err != nil {
					t.Fatal(err)
				}
				f.prompt(f.plan)
				f.trace()
				var failed *run.Stage
				fail := sync.OnceFunc(func() { f.fail(); failed = f.stage(f.plan) })
				body, rounds := validPlanBytes(t), 1
				if kind == "plan" {
					f.reviewer.during = fail
				} else {
					body, rounds = validGroomingReportBytes(t), 0
					f.s.cfg.AuditRepo = &beforeAppend{f.s.cfg.AuditRepo, CategoryGroomingReportRecorded, func(context.Context) error { fail(); return nil }}
				}
				answer := f.upload(body, http.StatusConflict)
				if failed == nil {
					t.Fatal("the stage did not fail during the upload")
				}
				f.failsDuring(failed, rounds, body, answer)
			})
		}
	}
}

// movesBeforeSettle moves the stage between the read and the move of
// settleStage.
type movesBeforeSettle struct {
	run.Repository
	move func()
}

func (m *movesBeforeSettle) TransitionStageFrom(ctx context.Context, id uuid.UUID, from, to run.StageState, c *run.StageCompletion) (*run.Stage, error) {
	m.move()
	return m.Repository.(run.StageCASTransitioner).TransitionStageFrom(ctx, id, from, to, c)
}

func TestSettleStage_StageMovesInBetween(t *testing.T) {
	for state, want := range map[run.StageState]error{run.StageStateFailed: errStageFailed, run.StageStateAwaitingApproval: nil} {
		t.Run(string(state), func(t *testing.T) {
			f := newPlanRevision(t)
			f.put(run.StageStateRunning)
			f.s.cfg.RunRepo = &movesBeforeSettle{f.runs, sync.OnceFunc(func() { f.put(state) })}
			if _, err := f.s.settleStage(t.Context(), f.plan, run.StageStateAwaitingApproval); !errors.Is(err, want) {
				t.Errorf("err = %v, want %v", err, want)
			}
			f.state(state)
		})
	}
}
