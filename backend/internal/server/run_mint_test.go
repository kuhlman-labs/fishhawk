package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/scopeamendment"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
)

// Inject application errors while the underlying transaction is still committable.
type mintProbeRepo struct {
	run.Repository
	t                          *testing.T
	tenant, fault              string
	candidate                  uuid.UUID
	cancel                     context.CancelFunc
	attempts, commits, cancels int
	rolledBack                 bool
}

type mintProbeTx struct {
	pgMintTx
	probe *mintProbeRepo
}

func (p *mintProbeRepo) beginMint(ctx context.Context, _ run.Repository, _ scopeamendment.Repository) (mintTx, error) {
	p.attempts++
	tx, err := p.Repository.(runCreationOpener).BeginRunCreation(ctx)
	if err != nil {
		return nil, err
	}
	return &mintProbeTx{pgMintTx{tx}, p}, nil
}

func (tx *mintProbeTx) CreateRun(ctx context.Context, params run.CreateRunParams) (*run.Run, error) {
	p := tx.probe
	var tenant string
	if err := tx.QueryRow(ctx, "SELECT coalesce(current_setting('app.account_id', true), '')").Scan(&tenant); err != nil || tenant != p.tenant {
		p.t.Errorf("tenant before insert = %q, want %q, err=%v", tenant, p.tenant, err)
	}
	row, err := tx.pgMintTx.CreateRun(ctx, params)
	if err == nil {
		p.candidate = row.ID
	}
	return row, err
}

var errMintProbe = errors.New("private mint probe fault")

func (tx *mintProbeTx) CreateStage(ctx context.Context, params run.CreateStageParams) (*run.Stage, error) {
	p := tx.probe
	if p.fault == fmt.Sprintf("stage-%d", params.Sequence) {
		row, err := run.GetRunTx(ctx, tx.Tx, p.candidate)
		if err != nil || row.ID != params.RunID {
			p.t.Fatalf("open run=%v err=%v", row, err)
		}
		stages, err := run.ListStagesForRunTx(ctx, tx.Tx, row.ID)
		if err != nil || len(stages) != params.Sequence {
			p.t.Fatalf("open stages=%v err=%v", stages, err)
		}
		return nil, errMintProbe
	}
	st, err := tx.pgMintTx.CreateStage(ctx, params)
	if err == nil && p.fault == "cancel" && params.Type == run.StageTypeReview {
		p.cancel()
	}
	return st, err
}

func (tx *mintProbeTx) Decide(ctx context.Context, params scopeamendment.DecideParams) (*scopeamendment.Amendment, error) {
	p := tx.probe
	rows, err := scopeamendment.ListByRunTx(ctx, tx.Tx, p.candidate)
	if err != nil {
		p.t.Fatal(err)
	}
	if p.fault == "operator" && len(rows) == 1 || p.fault == "inherited" && len(rows) == 2 {
		for _, a := range rows {
			if a.ID == params.ID {
				if a.Status != scopeamendment.StatusPending {
					p.t.Fatalf("expected pending: %+v", a)
				}
			} else if a.Status != scopeamendment.StatusApproved || a.Reason != "operator request" {
				p.t.Fatalf("expected approved operator row: %+v", a)
			}
		}
		return nil, errMintProbe
	}
	return tx.pgMintTx.Decide(ctx, params)
}

func (tx *mintProbeTx) Commit(ctx context.Context) error {
	p := tx.probe
	p.commits++
	if p.fault == "lost-absent" {
		if err := tx.Tx.Rollback(ctx); err != nil {
			p.t.Fatal(err)
		}
		return errMintProbe
	}
	if err := tx.Tx.Commit(ctx); err != nil {
		return err
	}
	if p.fault == "disconnect" {
		p.cancel()
	}
	if strings.HasPrefix(p.fault, "lost") {
		if p.fault == "lost-disconnect" {
			p.cancel()
		}
		return errMintProbe
	}
	return nil
}

func (tx *mintProbeTx) Rollback(ctx context.Context) error {
	p := tx.probe
	if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil {
		p.t.Error("rollback must be live and bounded")
	}
	err := tx.Tx.Rollback(ctx)
	p.rolledBack = err == nil
	return err
}

func (p *mintProbeRepo) TransitionRun(ctx context.Context, id uuid.UUID, to run.State) (*run.Run, error) {
	if to == run.StateCancelled {
		p.cancels++
		if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil {
			p.t.Error("cancellation must be live and bounded")
		}
		if p.fault == "lost-cancel-failed" {
			return nil, errMintProbe
		}
	}
	return p.Repository.TransitionRun(ctx, id, to)
}

type runMintFixture struct {
	s                     *Server
	repo                  *mintProbeRepo
	token, path, workflow string
	body                  map[string]any
	parent                *run.Run
	parentStages          []*run.Stage
	log                   bytes.Buffer
}

func runMintAcceptanceWorkflow() string {
	return strings.Replace(scenarioOnlySpecYAML, "      - id: review", "        egress:\n          target_hosts: [staging.example.com]\n      - id: review", 1)
}

func newRunMintFixture(t *testing.T, recovery bool, fault string) *runMintFixture {
	pool := pgtest.NewPool(t)
	ctx := t.Context()
	tokens := stubToken("write:runs", "read:runs")
	tokens.tok.AccountID = seedPGAccount(t, pool).String()
	p := &mintProbeRepo{Repository: run.NewPostgresRepository(pool), t: t, tenant: tokens.tok.AccountID, fault: fault}
	f := &runMintFixture{repo: p, token: tokens.tok.PlainText, path: "/v0/runs"}
	f.workflow = runMintAcceptanceWorkflow()
	f.s = New(Config{RunRepo: p, AuditRepo: audit.NewPostgresRepository(pool), ScopeAmendmentRepo: scopeamendment.NewPostgresRepository(pool),
		ArtifactRepo: artifact.NewPostgresRepository(pool), APITokenRepo: tokens, AccountRoles: fakeAccountRoles{role: account.RoleAdmin},
		Logger: slog.New(slog.NewJSONHandler(&f.log, nil))})
	f.body = charterRunBody("feature_change", f.workflow)
	if !recovery {
		return f
	}

	parent, err := p.CreateRun(ctx, run.CreateRunParams{Repo: "x/y", WorkflowID: "feature_change", WorkflowSHA: "abc", WorkflowSpec: []byte(f.workflow),
		TriggerSource: run.TriggerCLI, RetryAttempt: 2, MaxRetriesSnapshot: 4, IssueContext: &run.IssueContext{Title: "parent"},
		RequiredChecksSnapshot: &run.RequiredChecksSnapshot{Contexts: []string{"ci"}}})
	if err != nil {
		t.Fatal(err)
	}
	stages, err := webhook.CreateStagesFromSpec(ctx, p, parent.ID, mustParseWorkflow(t, f.workflow, parent.WorkflowID).Stages)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.s.cfg.ArtifactRepo.Create(ctx, artifact.CreateParams{StageID: stages[0].ID, Kind: artifact.KindPlan, SchemaVersion: new("standard_v1"), Content: validPlanBytes(t), ContentHash: strings.Repeat("a", 64)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, "UPDATE stages SET state='succeeded' WHERE id=$1", stages[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, "UPDATE stages SET state='failed', failure_category='B' WHERE id=$1", stages[1].ID); err != nil {
		t.Fatal(err)
	}
	f.parent, err = p.GetRun(ctx, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.parentStages, err = p.ListStagesForRun(ctx, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.path += "/" + parent.ID.String() + "/recover"
	f.body = map[string]any{}
	return f
}

func (f *runMintFixture) post(t *testing.T, status int, message string) uuid.UUID {
	t.Helper()
	raw, err := json.Marshal(f.body)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.repo.cancel = cancel
	req := httptest.NewRequestWithContext(ctx, "POST", f.path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", " mint-key ")
	w := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(w, req)
	if w.Code != status {
		t.Fatalf("status=%d want %d: %s", w.Code, status, w.Body)
	}
	if status == 500 {
		e := decodeEnvelope(t, w)
		if e.ErrorRef == "" || e.Code != "internal_error" || e.Message != message || strings.Contains(w.Body.String(), errMintProbe.Error()) {
			t.Fatalf("expected redacted %q: %s", message, w.Body)
		}
		if f.repo.fault == "lost" && ctx.Err() != nil {
			t.Fatal("lost reply cancelled request")
		}
		if f.repo.candidate == uuid.Nil {
			t.Fatalf("fault before insert: %s", f.log.String())
		}
		return f.repo.candidate
	}
	var result runResponse
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.ID == uuid.Nil || result.State != "pending" {
		t.Fatalf("response=%s err=%v", w.Body, err)
	}
	return result.ID
}

func (f *runMintFixture) assertAbsent(t *testing.T, id uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	p := f.repo
	_, byID := p.GetRun(ctx, id)
	_, byKey := p.GetRunByIdempotencyKey(ctx, "x/y", "mint-key")
	stages, err := p.ListStagesForRun(ctx, id)
	if err != nil && !errors.Is(err, run.ErrNotFound) {
		t.Fatal(err)
	}
	rows, err := f.s.cfg.ScopeAmendmentRepo.ListByRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := f.s.cfg.AuditRepo.ListForRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(byID, run.ErrNotFound) || !errors.Is(byKey, run.ErrNotFound) || len(stages)+len(rows)+len(entries) != 0 || p.commits != 0 || !p.rolledBack {
		var statuses []scopeamendment.Status
		for _, a := range rows {
			statuses = append(statuses, a.Status)
		}
		t.Errorf("after rollback: run error=%v key error=%v stages=%d scope=%v audits=%d commits=%d rollback=%t", byID, byKey, len(stages), statuses, len(entries), p.commits, p.rolledBack)
	}
	if f.parent != nil {
		children, err := p.ListRuns(ctx, run.ListRunsFilter{ParentRunID: &f.parent.ID, Limit: 10})
		if err != nil || len(children) != 0 {
			t.Errorf("children=%d err=%v", len(children), err)
		}
		parent, err := p.GetRun(ctx, f.parent.ID)
		if err != nil || !reflect.DeepEqual(parent, f.parent) {
			t.Fatalf("changed parent: %v %v", parent, err)
		}
		got, err := p.ListStagesForRun(ctx, f.parent.ID)
		if err != nil || !reflect.DeepEqual(got, f.parentStages) {
			t.Fatalf("changed parent stages: %v %v", got, err)
		}
	}
}

func (f *runMintFixture) checkSaved(t *testing.T, id uuid.UUID) []*run.Stage {
	t.Helper()
	ctx := t.Context()
	row, err := f.repo.GetRunByIdempotencyKey(ctx, "x/y", "mint-key")
	if err != nil || row.ID != id || string(row.WorkflowSpec) != f.workflow || row.WorkflowSHA != "abc" || row.State != run.StatePending {
		t.Fatalf("saved row=%+v err=%v", row, err)
	}
	want := []run.StageType{run.StageTypePlan, run.StageTypeImplement, run.StageTypeAcceptance, run.StageTypeReview}
	if parent := f.parent; parent != nil {
		want = want[1:]
		if row.ParentRunID == nil || *row.ParentRunID != parent.ID || row.RetryAttempt != parent.RetryAttempt || row.MaxRetriesSnapshot != parent.MaxRetriesSnapshot || !reflect.DeepEqual(row.IssueContext, parent.IssueContext) || !reflect.DeepEqual(row.RequiredChecksSnapshot, parent.RequiredChecksSnapshot) {
			t.Fatalf("child snapshots: %+v", row)
		}
	} else if row.ParentRunID != nil || row.RequiresCharter == nil || *row.RequiresCharter || row.MaxRetriesSnapshot != spec.DefaultMaxRetries {
		t.Fatalf("start snapshots: %+v", row)
	}
	stages, err := f.repo.ListStagesForRun(ctx, id)
	if err != nil || len(stages) != len(want) {
		t.Fatalf("saved stages=%v err=%v", stages, err)
	}
	w := exportAuthGET(f.s, "/v0/runs/"+id.String()+"/stages", f.token)
	var result struct{ Items []stageResponse }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Items) != len(want) {
		t.Fatalf("read route: %d %s", w.Code, w.Body)
	}
	for i, st := range stages {
		wire := result.Items[i]
		gated := want[i] == run.StageTypeReview
		if st.Sequence != i || st.Type != want[i] || st.RunID != id || st.State != run.StageStatePending || st.RequiresApproval != gated || (st.Gate != nil) != gated || gated && st.Gate.Kind != run.GateKindApproval || wire.ID != st.ID || wire.Sequence != i || wire.Type != string(st.Type) {
			t.Fatalf("stage %d: %+v wire=%+v", i, st, wire)
		}
	}
	return stages
}

func TestRunMintAtomicPG(t *testing.T) {
	for _, op := range []string{"start", "recover"} {
		for _, fault := range []string{"stage-0", "stage-1"} {
			t.Run(op+"/"+fault, func(t *testing.T) {
				f := newRunMintFixture(t, op == "recover", fault)
				msg := "create run failed"
				if f.parent != nil {
					msg = "create recovery stages failed"
				}
				id := f.post(t, 500, msg)
				f.assertAbsent(t, id)
				f.repo.fault = ""
				f.checkSaved(t, f.post(t, 201, ""))
			})
		}
	}
}

func TestRecoveryScopeAtomicPG(t *testing.T) {
	for _, fault := range []string{"operator", "inherited"} {
		t.Run(fault, func(t *testing.T) {
			f := newRunMintFixture(t, true, fault)
			ctx := t.Context()
			store := f.s.cfg.ScopeAmendmentRepo
			inherited := []scopeamendment.PathEntry{{Path: "parent.go", Operation: "create"}}
			operator := []scopeamendment.PathEntry{{Path: "both.go", Operation: "modify"}, {Path: "operator.go", Operation: "create"}}
			exempt := []scopeExemption{{Path: "kept.go", Reason: "already correct"}}
			parentPaths := append(inherited, scopeamendment.PathEntry{Path: "both.go", Operation: "create"})
			a, err := store.Create(ctx, scopeamendment.CreateParams{RunID: f.parent.ID, StageID: f.parentStages[1].ID, Paths: parentPaths, Reason: "parent scope"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = store.Decide(ctx, scopeamendment.DecideParams{ID: a.ID, Status: scopeamendment.StatusApproved, DecidedBy: "parent operator", Reason: "approved"}); err != nil {
				t.Fatal(err)
			}
			f.body = map[string]any{"add_scope_files": operator, "reason": "operator request", "exempt_scope_files": exempt}
			msg := "could not record the inherited scope amendment"
			if fault == "operator" {
				msg = "could not record the operator-named scope amendment"
			}
			id := f.post(t, 500, msg)
			f.assertAbsent(t, id)
			if rows, err := store.ListByRun(ctx, f.parent.ID); err != nil || len(rows) != 1 || rows[0].ID != a.ID || rows[0].Status != scopeamendment.StatusApproved || !reflect.DeepEqual(rows[0].Paths, parentPaths) {
				t.Fatalf("parent approvals=%v err=%v", rows, err)
			}
			f.repo.fault = ""
			child := f.post(t, 201, "")
			stages := f.checkSaved(t, child)
			rows, err := store.ListByRun(ctx, child)
			if err != nil || len(rows) != 2 {
				t.Fatalf("child approvals=%v err=%v", rows, err)
			}
			want := map[string][]scopeamendment.PathEntry{"operator request": operator, "inherited APPROVED scope amendment from parent run " + f.parent.ID.String(): inherited}
			for _, a := range rows {
				if a.StageID != stages[0].ID || a.RunID != child || a.Status != scopeamendment.StatusApproved || a.DecidedBy == nil || *a.DecidedBy != "github:op" || a.DecisionReason == nil || *a.DecisionReason != "pre-approved by the recovering operator" || !reflect.DeepEqual(a.Paths, want[a.Reason]) {
					t.Fatalf("approval=%+v", a)
				}
				delete(want, a.Reason)
			}
			entries, err := f.s.cfg.AuditRepo.ListForRun(ctx, child)
			if err != nil || len(entries) != 1 || entries[0].Category != CategoryPlanReusedFrom {
				t.Fatalf("provenance=%v err=%v", entries, err)
			}
			var payload struct {
				Exempt    []scopeExemption           `json:"exempted_paths"`
				Added     []scopeamendment.PathEntry `json:"added_paths"`
				Inherited []scopeamendment.PathEntry `json:"inherited_amendments"`
			}
			if err := json.Unmarshal(entries[0].Payload, &payload); err != nil || !reflect.DeepEqual(payload.Exempt, exempt) || !reflect.DeepEqual(payload.Added, operator) || !reflect.DeepEqual(payload.Inherited, inherited) {
				t.Fatalf("provenance=%s", entries[0].Payload)
			}
		})
	}
}

func TestRunMintCancellationPG(t *testing.T) {
	for _, fault := range []string{"cancel", "lost", "lost-recovery"} {
		t.Run(fault, func(t *testing.T) {
			f := newRunMintFixture(t, fault == "lost-recovery", fault)
			msg := "create run failed"
			if f.parent != nil {
				msg = "create recovery run failed"
			}
			id := f.post(t, 500, msg)
			if fault == "cancel" {
				f.assertAbsent(t, id)
				f.repo.fault = ""
				f.checkSaved(t, f.post(t, 201, ""))
				return
			}
			f.checkSaved(t, id)
			if other := f.post(t, 200, ""); other != id || f.repo.commits != 1 || f.repo.attempts != 1 {
				t.Fatalf("replay=%s want %s, commits=%d attempts=%d", other, id, f.repo.commits, f.repo.attempts)
			}
			if entries, err := f.s.cfg.AuditRepo.ListForRun(t.Context(), id); err != nil || len(entries) != 0 {
				t.Fatalf("unexpected completion=%v err=%v", entries, err)
			}
			if strings.Count(f.log.String(), `"level":"WARN","msg":"could not confirm run save","run_id":"`+id.String()+`"`) != 1 {
				t.Fatalf("expected one warning for %s: %s", id, f.log.String())
			}
		})
	}
}

// A replay returns current state even after acceptance omission changed the
// persisted stage set. Neither replay should reconstruct the original spec.
func checkMintReplay(t *testing.T, repo run.Repository, first *httptest.ResponseRecorder, acceptance int, replay func() *httptest.ResponseRecorder, omit func(uuid.UUID, uuid.UUID)) uuid.UUID {
	t.Helper()
	var created runResponse
	if first.Code != 201 || json.Unmarshal(first.Body.Bytes(), &created) != nil || created.ID == uuid.Nil {
		t.Fatalf("start=%d %s", first.Code, first.Body)
	}
	id := created.ID
	before, err := repo.ListStagesForRun(t.Context(), id)
	if err != nil || len(before) != acceptance+2 || before[acceptance].Type != run.StageTypeAcceptance || before[acceptance].State != run.StageStatePending {
		t.Fatalf("initial stages=%v err=%v", before, err)
	}
	var want []uuid.UUID
	for _, st := range before {
		want = append(want, st.ID)
	}
	for _, state := range []run.State{run.StatePending, run.StateCancelled} {
		if state == run.StateCancelled {
			omit(id, want[acceptance])
			want = append(want[:acceptance], want[acceptance+1:]...)
			if _, err := repo.TransitionRun(t.Context(), id, state); err != nil {
				t.Fatal(err)
			}
		}
		w := replay()
		var got runResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != id || got.State != string(state) {
			t.Fatalf("replay=%d %s want %s %s", w.Code, w.Body, id, state)
		}
		stages, err := repo.ListStagesForRun(t.Context(), id)
		if err != nil || len(stages) != len(want) {
			t.Fatalf("replayed stages=%v want %v err=%v", stages, want, err)
		}
		for i, st := range stages {
			if st.ID != want[i] {
				t.Fatalf("replay changed stage %d: %s want %s", i, st.ID, want[i])
			}
		}
	}
	return id
}
