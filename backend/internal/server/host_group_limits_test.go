package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/dispatcherheartbeat"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/specialistjob"
)

// ADR-094 Amendment A6, the resolution half (#5661): every host-scoped group
// other than capacity and implement takes its GOVERNING limit, resolved once
// per marker request from (a) the fresh exact-account heartbeat's
// host_group_limits entry, (b) fishhawkd's --default-host-group-limit, (c) the
// built-in 1; and specialist-job admission compares against the resolved
// verify limit (A6 item 3). Cross-boundary: each test drives the REAL
// heartbeat handler into the REAL Postgres heartbeat table, then the REAL
// host-dispatch marker against the Postgres slot store and the REAL
// specialist-job admission handler against specialistjob.NewStore on the same
// pool, and reads the 200/409 bodies and the committed rows back. Host
// capacity is 8 (fishhawkd's default) in every admission test, so the
// capacity group never masks the verify or preview-target group.

// hglHostCapacity keeps host:h1:capacity out of every admission path.
const hglHostCapacity = 8

// newHGL is an hcdFixture with host capacity 8, fishhawkd's default host
// group limits defaults (nil: unset), the specialist-job store wired over the
// same pool, and the Postgres heartbeat repository (or repo when non-nil).
func newHGL(t *testing.T, defaults map[string]int, repo dispatcherheartbeat.Repository) *hcdFixture {
	t.Helper()
	logs := &bytes.Buffer{}
	f := &hcdFixture{now: hcdT0, logs: logs}
	f.scPG = newSCPGWith(t, pgStore, func(cfg *Config, pool *pgxpool.Pool) {
		cfg.DefaultHostCapacity = hglHostCapacity
		cfg.DefaultHostGroupLimits = defaults
		cfg.HostDispatcherHeartbeatRepo = repo
		if repo == nil {
			cfg.HostDispatcherHeartbeatRepo = dispatcherheartbeat.NewPostgresRepository(pool)
		}
		cfg.SpecialistJobs = specialistjob.NewStore(pool)
		cfg.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	f.srv.nowFunc = func() time.Time { return f.now }
	return f
}

// declareGroups POSTs a heartbeat for h1 in account declaring groups as its
// host_group_limits.
func (f *hcdFixture) declareGroups(account string, groups map[string]int) {
	f.t.Helper()
	f.heartbeat("h1", account, func(h *hostdispatcher.Heartbeat) { h.HostGroupLimits = groups })
}

// pass creates an implement stage (in account when non-empty) carrying a LIVE
// merge-candidate verify trigger on base at head.
func (f *hcdFixture) pass(account, base, head string) *run.Stage {
	f.t.Helper()
	st := f.stage(fhRepo, run.StageTypeImplement)
	if account != "" {
		f.exec(`UPDATE runs SET account_id = $1 WHERE id = $2`, account, st.RunID)
	}
	trig := mcTrigger(head)
	trig.BaseRef = base
	f.appendStageAudit(st, CategoryStageMergeCandidateVerifyTriggered, trig)
	return st
}

// admittedAt asserts the marker admits st holding key at limit.
func (f *hcdFixture) admittedAt(st *run.Stage, key string, limit int) {
	f.t.Helper()
	resp := f.admitted(st, hostBody("h1"))
	if !hasGroupRef(resp.Concurrency.Groups, key, limit) {
		f.t.Fatalf("stage %s admitted with groups %+v, want %s at limit %d", st.ID, resp.Concurrency.Groups, key, limit)
	}
}

// queuedAt asserts the marker queues st in key at limit and position, and
// returns the raw details.
func (f *hcdFixture) queuedAt(st *run.Stage, key string, limit, position int) string {
	f.t.Helper()
	_, _, raw := f.queued(st, hostBody("h1"))
	g, ok := groupStateOf(queuedGroups(f.t, raw), key)
	if !ok || g.Limit != limit || g.Position != position {
		f.t.Fatalf("stage %s queued details = %s, want %s at limit %d position %d", st.ID, raw, key, limit, position)
	}
	return raw
}

// TestHostGroupLimits_DeclaredVerifyTwoAdmitsTwoPasses (done-means): a fresh
// {"verify": 2} lets two merge-candidate verify passes on h1 (on different
// bases and heads) hold local-verify:h1 at once; a third queues at limit 2.
// With the declared rung never matching, or the pass arm's
// applyHostGroupLimits call deleted, B resolves to the built-in 1 and queues.
func TestHostGroupLimits_DeclaredVerifyTwoAdmitsTwoPasses(t *testing.T) {
	f := newHGL(t, nil, nil)
	f.declareGroups("", map[string]int{"verify": 2})
	f.admittedAt(f.pass("", "main", "aaaa0001"), "local-verify:h1", 2)
	f.admittedAt(f.pass("", "release", "bbbb0002"), "local-verify:h1", 2)
	f.queuedAt(f.pass("", "main", "cccc0003"), "local-verify:h1", 2, 1)
	if n := f.heldRows("local-verify:h1"); n != 2 {
		t.Errorf("held local-verify:h1 rows = %d, want 2", n)
	}
}

// TestHostGroupLimits_StaleDeclarationFallsToFishhawkdDefault (done-means):
// a declaration of 3 read past StaleAfter is skipped, so fishhawkd's default
// {"verify": 2} governs: A and B are admitted at 2 and C queues at 2. With the
// default rung never matching, B resolves to the built-in 1 and queues.
func TestHostGroupLimits_StaleDeclarationFallsToFishhawkdDefault(t *testing.T) {
	f := newHGL(t, map[string]int{"verify": 2}, nil)
	f.declareGroups("", map[string]int{"verify": 3})
	f.now = hcdT0.Add(2 * time.Minute)
	f.admittedAt(f.pass("", "main", "aaaa0001"), "local-verify:h1", 2)
	f.admittedAt(f.pass("", "release", "bbbb0002"), "local-verify:h1", 2)
	f.queuedAt(f.pass("", "main", "cccc0003"), "local-verify:h1", 2, 1)
}

// TestHostGroupLimits_NeitherUsesBuiltinOne: a stale declaration and no
// fishhawkd default leave local-verify:h1 on the built-in 1.
func TestHostGroupLimits_NeitherUsesBuiltinOne(t *testing.T) {
	f := newHGL(t, nil, nil)
	f.declareGroups("", map[string]int{"verify": 3})
	f.now = hcdT0.Add(2 * time.Minute)
	f.admittedAt(f.pass("", "main", "aaaa0001"), "local-verify:h1", 1)
	f.queuedAt(f.pass("", "release", "bbbb0002"), "local-verify:h1", 1, 1)
}

// TestHostGroupLimits_TenantedRunIgnoresUntenantedDeclaration (done-means,
// A5 item 7 read through A6): an UNTENANTED {"verify": 2} never sizes a run
// bound to account X, so B queues at the built-in 1; an account-X
// declaration then admits B at 2.
func TestHostGroupLimits_TenantedRunIgnoresUntenantedDeclaration(t *testing.T) {
	f := newHGL(t, nil, nil)
	acct := f.account()
	f.declareGroups("", map[string]int{"verify": 2})
	f.admittedAt(f.pass(acct, "main", "aaaa0001"), "local-verify:h1", 1)
	b := f.pass(acct, "release", "bbbb0002")
	f.queuedAt(b, "local-verify:h1", 1, 1)
	f.declareGroups(acct, map[string]int{"verify": 2})
	f.admittedAt(b, "local-verify:h1", 2)
}

// TestHostGroupLimits_PreviewTargetEntrySizesSharedTarget (done-means): a
// fresh {"preview-target": 2} sizes host:h1:preview-target, so two runs whose
// plan stage declares {group: preview-target, scope: host} are both admitted
// at limit 2 and a third queues at 2. With the ordinary arm's
// applyHostGroupLimits call deleted, declaredGroupRequests' built-in 1
// governs and the second queues.
func TestHostGroupLimits_PreviewTargetEntrySizesSharedTarget(t *testing.T) {
	f := newHGL(t, nil, nil)
	f.declareGroups("", map[string]int{"preview-target": 2})
	doc := mustParseSpec(t, typedSpec(run.StageTypePlan, groupsSpec(groupEntry("preview-target", "host", 0))))
	mk := func() *run.Stage { return f.specStageOf(fhRepo, run.StageTypePlan, doc) }
	f.admittedAt(mk(), "host:h1:preview-target", 2)
	f.admittedAt(mk(), "host:h1:preview-target", 2)
	f.queuedAt(mk(), "host:h1:preview-target", 2, 1)
}

// TestHostGroupLimits_ChangedLimitKeepsWaiterPosition: at verify 1, A holds
// and B and C queue at positions 1 and 2. A re-declared {"verify": 2} never
// reorders: C polls first and stays queued behind live B, B is then
// admitted, and C stays queued at limit 2 behind A and B.
func TestHostGroupLimits_ChangedLimitKeepsWaiterPosition(t *testing.T) {
	f := newHGL(t, nil, nil)
	a, b, c := f.pass("", "main", "aaaa0001"), f.pass("", "main", "bbbb0002"), f.pass("", "main", "cccc0003")
	f.admittedAt(a, "local-verify:h1", 1)
	f.queuedAt(b, "local-verify:h1", 1, 1)
	f.queuedAt(c, "local-verify:h1", 1, 2)
	f.declareGroups("", map[string]int{"verify": 2})
	f.queuedAt(c, "local-verify:h1", 2, 2)
	f.admittedAt(b, "local-verify:h1", 2)
	f.queuedAt(c, "local-verify:h1", 2, 1)
	if n := f.heldRows("local-verify:h1"); n != 2 {
		t.Errorf("held local-verify:h1 rows = %d, want 2", n)
	}
}

// TestHostGroupLimits_DroppedDeclarationNotCarriedForward: {"verify": 2}
// then a heartbeat whose host_group_limits names the reserved key capacity
// drops the whole declaration, so B queues at the built-in 1 and capacity
// is back on fishhawkd's default (the dropped host_capacity 4 is not used).
func TestHostGroupLimits_DroppedDeclarationNotCarriedForward(t *testing.T) {
	f := newHGL(t, nil, nil)
	f.declareGroups("", map[string]int{"verify": 2})
	w := f.heartbeat("h1", "", func(h *hostdispatcher.Heartbeat) {
		h.HostCapacity = hcdIntp(4)
		h.HostGroupLimits = map[string]int{"capacity": 4}
	})
	var resp hostdispatcher.HeartbeatResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.DroppedDeclaration != "host_group_limits.capacity" {
		t.Fatalf("heartbeat response = %s (%v), want dropped_declaration host_group_limits.capacity", w.Body.String(), err)
	}
	f.admittedAt(f.pass("", "main", "aaaa0001"), "local-verify:h1", 1)
	raw := f.queuedAt(f.pass("", "release", "bbbb0002"), "local-verify:h1", 1, 1)
	if g, ok := groupStateOf(queuedGroups(t, raw), "host:h1:capacity"); !ok || g.Limit != hglHostCapacity {
		t.Fatalf("queued details = %s, want host:h1:capacity at the fishhawkd default %d", raw, hglHostCapacity)
	}
}

// TestHostGroupLimits_ReadErrorFallsBack: a heartbeat read error WARN-logs
// on both paths and falls back to fishhawkd's default {"verify": 2}, never
// the row's fresh {"verify": 3}: pass A and a specialist job are admitted
// (1 holder < 2), and pass B then queues at 2 behind A and the job.
func TestHostGroupLimits_ReadErrorFallsBack(t *testing.T) {
	mem := dispatcherheartbeat.NewMemoryRepository()
	if err := mem.Upsert(context.Background(), dispatcherheartbeat.Record{
		HostLabel: "h1", ReceivedAt: hcdT0,
		Heartbeat: hostdispatcher.Heartbeat{IntervalSeconds: 30, HostGroupLimits: map[string]int{"verify": 3}},
	}); err != nil {
		t.Fatal(err)
	}
	mem.GetErr = errors.New("heartbeat store unavailable")
	f := newHGL(t, map[string]int{"verify": 2}, mem)
	f.admittedAt(f.pass("", "main", "aaaa0001"), "local-verify:h1", 2)
	job := hglQueuedJob(f, sjOperator)
	if adm := hglAdmit(f, job, sjOperator); !adm.Admitted {
		t.Fatalf("job admission = %+v, want admitted at the fishhawkd default verify 2", adm)
	}
	f.queuedAt(f.pass("", "release", "bbbb0002"), "local-verify:h1", 2, 1)
	logs := f.logs.String()
	for _, want := range []string{"host dispatch: heartbeat declaration read failed", "specialist job admission: heartbeat declaration read failed"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs = %q, want a WARN %q", logs, want)
		}
	}
	if !strings.Contains(logs, "level=WARN") {
		t.Errorf("logs = %q, want WARN level", logs)
	}
}

// hglQueuedJob requests an inventory specialist job as decorate's identity
// and returns its id.
func hglQueuedJob(f *hcdFixture, decorate func(*http.Request) *http.Request) string {
	f.t.Helper()
	w := sjCall(f.t, f.srv.handleRequestSpecialistJob, http.MethodPost, "/v0/specialist-jobs", "",
		sjRequestBody(f.t, specialistjob.KindInventory, map[string]any{"repo": fhRepo, "head_sha": sjSHA1}), decorate)
	return decodeSJ[specialistJobResponse](f.t, w, http.StatusCreated).JobID
}

// hglAdmit POSTs the job's admission for host h1 through the real handler.
func hglAdmit(f *hcdFixture, jobID string, decorate func(*http.Request) *http.Request) specialistJobAdmissionResponse {
	f.t.Helper()
	w := sjCall(f.t, f.srv.handleAdmitSpecialistJob, http.MethodPost, "/v0/specialist-jobs/"+jobID+"/admission", jobID,
		`{"host":"h1","nonce":"`+uuid.NewString()+`"}`, decorate)
	return decodeSJ[specialistJobAdmissionResponse](f.t, w, http.StatusOK)
}

// hglJobState reads the job's committed state.
func hglJobState(f *hcdFixture, jobID string) string {
	f.t.Helper()
	var state string
	if err := f.pool.QueryRow(context.Background(), `SELECT state FROM specialist_jobs WHERE id = $1`, jobID).Scan(&state); err != nil {
		f.t.Fatalf("read job %s: %v", jobID, err)
	}
	return state
}

// TestHostGroupLimits_SpecialistJobAdmitsBesideLivePassAtVerifyTwo
// (done-means, A6 item 3): with one pass holding local-verify:h1, a queued
// job is admitted under a fresh {"verify": 2}. The control arm, with no
// declaration, leaves the same kind of job queued at position 1. Replacing
// admitTx's effectiveVerifyLimit with DefaultVerifyLimit, or dropping the
// handler's VerifyLimit, queues the declared arm's job too.
func TestHostGroupLimits_SpecialistJobAdmitsBesideLivePassAtVerifyTwo(t *testing.T) {
	t.Run("control: no declaration queues", func(t *testing.T) {
		f := newHGL(t, nil, nil)
		f.admittedAt(f.pass("", "main", "aaaa0001"), "local-verify:h1", 1)
		job := hglQueuedJob(f, sjOperator)
		if adm := hglAdmit(f, job, sjOperator); adm.Admitted || adm.Position != 1 {
			t.Fatalf("job admission = %+v, want queued at position 1", adm)
		}
		if got := hglJobState(f, job); got != string(specialistjob.StateQueued) {
			t.Fatalf("job state = %s, want queued", got)
		}
	})
	t.Run("declared verify 2 admits", func(t *testing.T) {
		f := newHGL(t, nil, nil)
		f.declareGroups("", map[string]int{"verify": 2})
		f.admittedAt(f.pass("", "main", "aaaa0001"), "local-verify:h1", 2)
		job := hglQueuedJob(f, sjOperator)
		if adm := hglAdmit(f, job, sjOperator); !adm.Admitted {
			t.Fatalf("job admission = %+v, want admitted beside the live pass at verify 2", adm)
		}
		if got := hglJobState(f, job); got != string(specialistjob.StateRunning) {
			t.Fatalf("job state = %s, want running", got)
		}
	})
}

// TestHostGroupLimits_SpecialistJobTenantIgnoresUntenantedDeclaration
// (approval condition F4): a job and its caller in account X, beside one live
// account-X pass. An UNTENANTED {"verify": 2} leaves the job QUEUED (the
// caller's exact account declares nothing, so the built-in 1 governs); an
// account-X declaration then admits it. Passing "" as the account in
// handleAdmitSpecialistJob reads the untenanted row and admits it at once.
func TestHostGroupLimits_SpecialistJobTenantIgnoresUntenantedDeclaration(t *testing.T) {
	f := newHGL(t, nil, nil)
	acct := f.account()
	tenant := sjIdentity(Identity{Subject: "github:tenant", TokenID: "t", Scopes: []string{"write:stages", "read:runs"}, AccountID: acct})
	f.declareGroups("", map[string]int{"verify": 2})
	f.admittedAt(f.pass(acct, "main", "aaaa0001"), "local-verify:h1", 1)
	job := hglQueuedJob(f, tenant)
	if adm := hglAdmit(f, job, tenant); adm.Admitted || adm.Position != 1 {
		t.Fatalf("job admission under an untenanted declaration = %+v, want queued at position 1", adm)
	}
	if got := hglJobState(f, job); got != string(specialistjob.StateQueued) {
		t.Fatalf("job state = %s, want queued", got)
	}
	f.declareGroups(acct, map[string]int{"verify": 2})
	if adm := hglAdmit(f, job, tenant); !adm.Admitted {
		t.Fatalf("job admission under an account-X declaration = %+v, want admitted", adm)
	}
	if got := hglJobState(f, job); got != string(specialistjob.StateRunning) {
		t.Fatalf("job state = %s, want running", got)
	}
}
