package run

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	approvaldb "github.com/kuhlman-labs/fishhawk/backend/internal/approval/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	artifactdb "github.com/kuhlman-labs/fishhawk/backend/internal/artifact/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	auditdb "github.com/kuhlman-labs/fishhawk/backend/internal/audit/db"
	tokendb "github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	rundb "github.com/kuhlman-labs/fishhawk/backend/internal/run/db"
)

// PlanDefectStore is optional. There is no nontransactional append path.
type PlanDefectStore interface {
	PlanDefectExistsForStage(ctx context.Context, runID, stageID uuid.UUID, accountID string) (bool, error)
	AppendPlanDefect(context.Context, PlanDefectAppendParams) (*PlanDefectReceipt, error)
	RebuildPlanDefectsForRun(ctx context.Context, runID uuid.UUID, accountID string) error
}

var _ PlanDefectStore = (*postgresRepo)(nil)

// Reporting refusals identify the failed check without exposing caller data.
var (
	ErrPlanDefectAuthentication  = errors.New("plan defect: credential inactive")
	ErrPlanDefectScope           = errors.New("plan defect: reporting grant missing")
	ErrPlanDefectBudgetExhausted = errors.New("plan defect: stage already reported")
	ErrPlanDefectInvalidSource   = errors.New("plan defect: invalid audit source")
)

// PlanDefectReads is used only before opening a transaction. Parent must
// perform inherited-run clearance against the original, authorized reporter.
type PlanDefectReads struct {
	Parent    func(context.Context, *Run, uuid.UUID) (*Run, error)
	Stages    func(context.Context, uuid.UUID) ([]*Stage, error)
	Artifacts func(context.Context, uuid.UUID) ([]*artifact.Artifact, error)
	Approvals func(context.Context, uuid.UUID) ([]*approval.Approval, error)
	Audit     func(context.Context, uuid.UUID) ([]*audit.Entry, error)
}

// LoadPlanDefectSnapshot stops at the first plan, including an invalid one.
// No caller can recover a partial snapshot from a failed read.
func LoadPlanDefectSnapshot(ctx context.Context, origin *Run, reads PlanDefectReads) (PlanDefectSnapshot, error) {
	var empty, s PlanDefectSnapshot
	if origin == nil || origin.ID == uuid.Nil || origin.Repo == "" || reads.Stages == nil ||
		reads.Artifacts == nil || reads.Approvals == nil || reads.Audit == nil {
		return empty, ErrPlanDefectPlanUnavailable
	}
	seen := make(map[uuid.UUID]bool)
	current := origin
	for {
		seen[current.ID] = true
		stages, err := reads.Stages(ctx, current.ID)
		if err != nil {
			return empty, err
		}
		if stages == nil {
			return empty, ErrPlanDefectPlanUnavailable
		}
		hasPlan := false
		for i, st := range stages {
			if st == nil || st.ID == uuid.Nil || st.RunID != current.ID || (i > 0 && stages[i-1].Sequence >= st.Sequence) {
				return empty, ErrPlanDefectPlanUnavailable
			}
			hasPlan = hasPlan || st.Type == StageTypePlan
		}
		s.Lineage = append(s.Lineage, PlanDefectRun{current, stages})
		if hasPlan {
			var id defectIdentity
			gate := id.resolveGate(s.Lineage)
			if gate == nil {
				return empty, ErrPlanDefectPlanUnavailable
			}
			if err := s.loadEvidence(ctx, reads, gate.ID); err != nil {
				return empty, err
			}
			return s, nil
		}
		if len(s.Lineage) == 8 || current.ParentRunID == nil || *current.ParentRunID == uuid.Nil ||
			seen[*current.ParentRunID] || reads.Parent == nil {
			return empty, ErrPlanDefectPlanUnavailable
		}
		parentID := *current.ParentRunID
		if current.SliceIndex != nil || current.DecomposedFrom != nil {
			if current.SliceIndex == nil || *current.SliceIndex < 0 || current.DecomposedFrom == nil || *current.DecomposedFrom != parentID {
				return empty, ErrPlanDefectPlanUnavailable
			}
		}
		if len(s.Lineage) > 1 && s.Lineage[len(s.Lineage)-2].Run.DecomposedFrom != nil {
			return empty, ErrPlanDefectPlanUnavailable
		}
		parent, err := reads.Parent(ctx, origin, parentID)
		if err != nil {
			return empty, err
		}
		if parent == nil || parent.ID != parentID || parent.AccountID != origin.AccountID || parent.Repo != origin.Repo {
			return empty, ErrPlanDefectPlanUnavailable
		}
		current = parent
	}
}

func (s *PlanDefectSnapshot) loadEvidence(ctx context.Context, reads PlanDefectReads, gate uuid.UUID) error {
	owner := s.Lineage[len(s.Lineage)-1].Run
	var err error
	s.Artifacts, err = reads.Artifacts(ctx, gate)
	if err != nil {
		return err
	}
	if len(s.Artifacts) == 0 || slices.ContainsFunc(s.Artifacts, func(a *artifact.Artifact) bool { return a == nil || a.StageID != gate }) {
		return ErrPlanDefectPlanUnavailable
	}
	s.Approvals, err = reads.Approvals(ctx, gate)
	if err != nil {
		return err
	}
	if len(s.Approvals) == 0 || slices.ContainsFunc(s.Approvals, func(v *approval.Approval) bool { return v == nil || v.StageID != gate }) {
		return ErrPlanDefectPlanUnavailable
	}
	s.Entries, err = reads.Audit(ctx, owner.ID)
	if err != nil {
		return err
	}
	if len(s.Entries) == 0 || slices.ContainsFunc(s.Entries, func(e *audit.Entry) bool {
		return e == nil || e.RunID == nil || *e.RunID != owner.ID || defectAccount(e.AccountID) != owner.AccountID
	}) {
		return ErrPlanDefectPlanUnavailable
	}
	return nil
}

// PlanDefectReport contains only validated and redacted values. It is
// never populated directly from the request.
type PlanDefectReport struct {
	Step        int64                `json:"step,omitzero"`
	CriterionID string               `json:"criterion_id,omitzero"`
	Assumption  string               `json:"assumption"`
	Remedy      string               `json:"remedy"`
	Evidence    []PlanDefectEvidence `json:"evidence"`
}

// PlanDefectEvidence distinguishes absent variant members from explicit zero or empty values.
type PlanDefectEvidence struct {
	Kind          string  `json:"kind"`
	Path          *string `json:"path,omitzero"`
	StartLine     *int64  `json:"start_line,omitzero"`
	EndLine       *int64  `json:"end_line,omitzero"`
	Lines         *string `json:"lines,omitzero"`
	Command       *string `json:"command,omitzero"`
	ExitStatus    *int64  `json:"exit_status,omitzero"`
	OutputExcerpt *string `json:"output_excerpt,omitzero"`
}

// PlanDefectAppendParams pairs a preflight proof with the sanitized report.
type PlanDefectAppendParams struct {
	Proof  *PlanDefectProof
	Report PlanDefectReport
}

// PlanDefectReceipt identifies the committed report without disclosing evidence.
type PlanDefectReceipt struct {
	Sequence       int64     `json:"sequence"`
	StageID        uuid.UUID `json:"stage_id"`
	StageAttempt   string    `json:"stage_attempt"`
	PlanArtifactID uuid.UUID `json:"plan_artifact_id"`
	BaseSHA        string    `json:"base_sha"`
}

const defectCategory = "plan_defect"

type defectPayload struct {
	RunID          uuid.UUID        `json:"run_id"`
	StageID        uuid.UUID        `json:"stage_id"`
	StageAttempt   string           `json:"stage_attempt"`
	PlanArtifactID uuid.UUID        `json:"plan_artifact_id"`
	BaseSHA        string           `json:"base_sha"`
	Report         PlanDefectReport `json:"report"`
}

// PlanDefectExistsForStage is advisory. A free read reserves nothing.
func (r *postgresRepo) PlanDefectExistsForStage(ctx context.Context, runID, stageID uuid.UUID, accountID string) (bool, error) {
	var occupied bool
	err := postgres.WithTenant(ctx, r.pool, accountID, func(tx pgx.Tx) error {
		var err error
		occupied, err = tokendb.New(tx).PlanDefectExistsForStage(ctx, tokendb.PlanDefectExistsForStageParams{
			RunID: runID, StageID: stageID, AccountID: accountIDArg(accountID),
		})
		return err
	})
	return occupied, err
}

// AppendPlanDefect freezes the sanitized bytes before waiting. The original
// criterion digest stays in the proof, even if redaction changed the ID.
func (r *postgresRepo) AppendPlanDefect(ctx context.Context, p PlanDefectAppendParams) (*PlanDefectReceipt, error) {
	proof := p.Proof
	if proof == nil || len(proof.identity.Path) == 0 || p.Report.Step != proof.targets.Step ||
		(p.Report.CriterionID == "") != (proof.targets.CriterionHash == [32]byte{}) {
		return nil, ErrPlanDefectPlanUnavailable
	}
	a := proof.authority
	payload, err := json.Marshal(defectPayload{a.RunID, a.StageID, a.StageAttempt, proof.ArtifactID(), a.BaseSHA, p.Report})
	if err != nil {
		return nil, ErrPlanDefectInvalidSource
	}
	account := proof.identity.Path[0].Account
	var receipt *PlanDefectReceipt
	err = postgres.WithTenant(ctx, r.pool, account, func(tx pgx.Tx) error {
		q := tokendb.New(tx)
		if err := q.SetPlanDefectLockTimeout(ctx); err != nil {
			return err
		}
		var snapshot PlanDefectSnapshot
		if err := proof.lockLineage(ctx, rundb.New(tx), q, &snapshot); err != nil {
			return err
		}
		token, err := q.LockPlanDefectToken(ctx, a.TokenID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrPlanDefectAuthentication
		}
		if err != nil {
			return defectLockError(err)
		}
		if err := checkDefectToken(token, a); err != nil {
			return err
		}
		// A separate READ COMMITTED statement after the run lock sees the
		// winner even when both requests passed the advisory check.
		occupied, err := q.PlanDefectExistsForStage(ctx, tokendb.PlanDefectExistsForStageParams{
			RunID: a.RunID, StageID: a.StageID, AccountID: accountIDArg(account),
		})
		if err != nil {
			return err
		}
		if occupied {
			return ErrPlanDefectBudgetExhausted
		}
		if err := proof.reprove(ctx, tx, q, snapshot); err != nil {
			return err
		}
		// FOR SHARE prevents revocation, but time can pass at the gate.
		now := time.Now().UTC()
		if !token.ExpiresAt.Time.After(now) {
			return ErrPlanDefectAuthentication
		}
		entry, err := audit.AppendChainedTx(ctx, tx, audit.ChainAppendParams{
			RunID: a.RunID, StageID: &a.StageID, Timestamp: now, Category: defectCategory,
			ActorKind: new(audit.ActorAgent), ActorSubject: &a.Subject, Payload: payload,
		})
		if err != nil {
			return err
		}
		receipt, err = projectDefect(ctx, q, entry, a.RunID, account, 0)
		return err
	})
	if err != nil {
		return nil, defectConflict(err)
	}
	return receipt, nil
}

func defectConflict(err error) error {
	var pg *pgconn.PgError
	if errors.Is(err, pgx.ErrNoRows) || errors.As(err, &pg) && (pg.Code == "55P03" || pg.Code == "40P01") {
		return ErrPlanDefectPlanUnavailable
	}
	return err
}

func defectLockError(err error) error {
	var pg *pgconn.PgError
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &pg) && pg.Code == "57014" {
		return ErrPlanDefectPlanUnavailable
	}
	return err
}

func checkDefectToken(t tokendb.LockPlanDefectTokenRow, a PlanDefectAuthority) error {
	if t.RevokedAt.Valid || !t.ExpiresAt.Valid || !t.ExpiresAt.Time.After(time.Now()) {
		return ErrPlanDefectAuthentication
	}
	if t.ID != a.TokenID || t.RunID != a.RunID {
		return ErrPlanDefectAuthority
	}
	if !slices.Contains(t.Scopes, "write:plan-defects") {
		return ErrPlanDefectScope
	}
	if t.StageID == nil || *t.StageID != a.StageID || t.StageAttempt == nil || *t.StageAttempt != a.StageAttempt ||
		t.BaseSha == nil || *t.BaseSha != a.BaseSHA {
		return ErrPlanDefectAttemptMismatch
	}
	return nil
}

func lockDefectRun(ctx context.Context, runs *rundb.Queries, id uuid.UUID, account string) (*Run, error) {
	row, err := runs.LockRunForUpdate(ctx, id)
	if err != nil {
		return nil, defectLockError(err)
	}
	actual, err := runs.GetRunAccountID(ctx, id)
	if err != nil {
		return nil, err
	}
	if defectAccount(actual) != account {
		return nil, ErrPlanDefectPlanUnavailable
	}
	return rowToRun(row), nil
}

// Never discover a new hop under lock. Take every stage set before any
// run lock, then rebuild the snapshot in reporter-to-owner order.
func (p *PlanDefectProof) lockLineage(ctx context.Context, runs *rundb.Queries, q *tokendb.Queries, s *PlanDefectSnapshot) error {
	ordered := slices.Clone(p.identity.Path)
	slices.SortFunc(ordered, func(a, b defectHop) int { return bytes.Compare(a.ID[:], b.ID[:]) })
	locked := make(map[uuid.UUID][]uuid.UUID)
	for _, h := range ordered {
		row, err := runs.GetRun(ctx, h.ID)
		if err != nil {
			return err
		}
		if row.Repo != h.Repo || defectAccount(row.AccountID) != h.Account {
			return ErrPlanDefectPlanUnavailable
		}
		stages, err := q.LockPlanDefectStages(ctx, h.ID)
		if err != nil {
			return defectLockError(err)
		}
		for _, st := range stages {
			locked[h.ID] = append(locked[h.ID], st.ID)
		}
	}
	rows := make(map[uuid.UUID]*Run)
	for _, h := range ordered {
		row, err := lockDefectRun(ctx, runs, h.ID, h.Account)
		if err != nil {
			return err
		}
		if row.Repo != h.Repo {
			return ErrPlanDefectPlanUnavailable
		}
		rows[h.ID] = row
	}
	for _, h := range p.identity.Path {
		stages, err := runs.ListStagesForRun(ctx, h.ID)
		if err != nil {
			return err
		}
		fresh := make([]uuid.UUID, len(stages))
		hop := PlanDefectRun{Run: rows[h.ID]}
		for i, st := range stages {
			fresh[i] = st.ID
			hop.Stages = append(hop.Stages, rowToStage(st))
		}
		if !SamePlanDefectStageIDs(locked[h.ID], fresh) {
			if h.ID == p.authority.RunID {
				return ErrPlanDefectAttemptMismatch
			}
			return ErrPlanDefectPlanUnavailable
		}
		s.Lineage = append(s.Lineage, hop)
	}
	if defectAttempt(s.Lineage[0], p.authority) == nil {
		return ErrPlanDefectAttemptMismatch
	}
	var id defectIdentity
	if gate := id.resolveGate(s.Lineage); gate == nil || gate.ID != p.identity.GateID {
		return ErrPlanDefectPlanUnavailable
	}
	return nil
}

func (p *PlanDefectProof) reprove(ctx context.Context, tx pgx.Tx, q *tokendb.Queries, s PlanDefectSnapshot) error {
	// Upgrade only the cleared plan stage. This excludes new FK inserts
	// before listing all generations and votes, including discarded ones.
	gate := p.identity.GateID
	if _, err := rundb.New(tx).LockStageForUpdate(ctx, gate); err != nil {
		return defectLockError(err)
	}
	if _, err := q.LockPlanDefectArtifact(ctx, tokendb.LockPlanDefectArtifactParams{StageID: gate, ID: p.ArtifactID()}); err != nil {
		return defectLockError(err)
	}
	artifacts, err := artifactdb.New(tx).ListArtifactsForStage(ctx, gate)
	if err != nil {
		return err
	}
	for _, a := range artifacts {
		s.Artifacts = append(s.Artifacts, &artifact.Artifact{ID: a.ID, StageID: a.StageID, Kind: artifact.Kind(a.Kind),
			SchemaVersion: a.SchemaVersion, Content: a.Content, ContentHash: a.ContentHash, CreatedAt: a.CreatedAt.Time})
	}
	votes, err := approvaldb.New(tx).ListApprovalsForStage(ctx, gate)
	if err != nil {
		return err
	}
	for _, v := range votes {
		s.Approvals = append(s.Approvals, &approval.Approval{ID: v.ID, StageID: v.StageID, ApproverSubject: v.ApproverSubject,
			Comment: v.Comment, Decision: approval.Decision(v.Decision), Surface: approval.Surface(v.Surface), SubmittedAt: v.SubmittedAt.Time})
	}
	events, err := auditdb.New(tx).ListAuditEntriesForRun(ctx, &s.Lineage[len(s.Lineage)-1].Run.ID)
	if err != nil {
		return err
	}
	for _, e := range events {
		s.Entries = append(s.Entries, defectEntry(e))
	}
	current, err := ProvePlanDefect(s, p.authority, p.targets, p.policy)
	if err != nil || !p.SamePins(current) {
		return ErrPlanDefectPlanUnavailable
	}
	return nil
}

func defectEntry(row auditdb.AuditEntry) *audit.Entry {
	return &audit.Entry{ID: row.ID, Sequence: row.Sequence, RunID: row.RunID, StageID: row.StageID, Timestamp: row.Ts.Time,
		Category: row.Category, ActorKind: (*audit.ActorKind)(row.ActorKind), ActorSubject: row.ActorSubject, Payload: row.Payload,
		PrevHash: row.PrevHash, EntryHash: row.EntryHash, AccountID: row.AccountID}
}

// RebuildPlanDefectsForRun replaces one exact tenant/run projection. The
// source chain survives credential expiry, stage retries and index loss.
func (r *postgresRepo) RebuildPlanDefectsForRun(ctx context.Context, runID uuid.UUID, accountID string) error {
	err := postgres.WithTenant(ctx, r.pool, accountID, func(tx pgx.Tx) error {
		q := tokendb.New(tx)
		if err := q.SetPlanDefectLockTimeout(ctx); err != nil {
			return err
		}
		if _, err := lockDefectRun(ctx, rundb.New(tx), runID, accountID); err != nil {
			return err
		}
		filter := tokendb.ListPlanDefectSourcesParams{RunID: runID, AccountID: accountIDArg(accountID)}
		sources, err := q.ListPlanDefectSources(ctx, filter)
		if err != nil {
			return err
		}
		if _, err := q.DeletePlanDefectsForRun(ctx, tokendb.DeletePlanDefectsForRunParams(filter)); err != nil {
			return err
		}
		var previous int64
		for _, row := range sources {
			e := defectEntry(auditdb.AuditEntry(row))
			if _, err := projectDefect(ctx, q, e, runID, accountID, previous); err != nil {
				return err
			}
			previous = e.Sequence
		}
		return nil
	})
	return defectConflict(err)
}

func projectDefect(ctx context.Context, q *tokendb.Queries, e *audit.Entry, runID uuid.UUID, account string, previous int64) (*PlanDefectReceipt, error) {
	var p defectPayload
	if e.Sequence <= previous || e.Category != defectCategory || e.RunID == nil || *e.RunID != runID ||
		defectAccount(e.AccountID) != account || e.StageID == nil || *e.StageID == uuid.Nil ||
		e.ActorKind == nil || *e.ActorKind != audit.ActorAgent || e.ActorSubject == nil || *e.ActorSubject != "mcp:run:"+runID.String() ||
		json.Unmarshal(e.Payload, &p, json.RejectUnknownMembers(true)) != nil || p.RunID != runID || p.StageID != *e.StageID ||
		p.PlanArtifactID == uuid.Nil || strings.TrimSpace(p.StageAttempt) == "" || !defectBase.MatchString(p.BaseSHA) ||
		!p.Report.validSource() {
		return nil, ErrPlanDefectInvalidSource
	}
	hash, err := audit.ComputeEntryHash(audit.HashInputs{RunID: e.RunID, StageID: e.StageID, Timestamp: e.Timestamp,
		Category: e.Category, ActorKind: e.ActorKind, ActorSubject: e.ActorSubject, Payload: e.Payload, PrevHash: e.PrevHash})
	if err != nil || hash != e.EntryHash {
		return nil, ErrPlanDefectInvalidSource
	}
	err = q.InsertPlanDefect(ctx, tokendb.InsertPlanDefectParams{SourceSequence: e.Sequence, SourceEntryHash: hash,
		AccountID: e.AccountID, RunID: p.RunID, StageID: p.StageID, StageAttempt: p.StageAttempt, PlanArtifactID: p.PlanArtifactID, BaseSha: p.BaseSHA})
	if err != nil {
		return nil, err
	}
	return &PlanDefectReceipt{e.Sequence, p.StageID, p.StageAttempt, p.PlanArtifactID, p.BaseSHA}, nil
}

// Check the stored variants without interpreting any evidence as a command
// or assuming the redacted criterion is still a slug.
func (r PlanDefectReport) validSource() bool {
	if r.Step < 0 || (r.Step == 0 && r.CriterionID == "") || strings.TrimSpace(r.Assumption) == "" ||
		(r.Remedy != "scope" && r.Remedy != "contract" && r.Remedy != "criterion") || len(r.Evidence) == 0 {
		return false
	}
	for _, e := range r.Evidence {
		switch e.Kind {
		case "command":
			if e.Command == nil || strings.TrimSpace(*e.Command) == "" || e.ExitStatus == nil || e.OutputExcerpt == nil ||
				e.Path != nil || e.StartLine != nil || e.EndLine != nil || e.Lines != nil {
				return false
			}
		case "path":
			if e.Path == nil || *e.Path == "" || e.StartLine == nil || *e.StartLine < 1 ||
				e.EndLine == nil || *e.EndLine < *e.StartLine || e.Lines == nil ||
				e.Command != nil || e.ExitStatus != nil || e.OutputExcerpt != nil {
				return false
			}
		default:
			return false
		}
	}
	return true
}
