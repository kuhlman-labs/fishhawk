package run

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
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
	mcptokendb "github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	rundb "github.com/kuhlman-labs/fishhawk/backend/internal/run/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// PlanDefectStore is the optional transactional capability for ADR-165 D1.
type PlanDefectStore interface {
	AppendPlanDefect(context.Context, PlanDefectAppendParams) (*PlanDefectReceipt, error)
	RebuildPlanDefectsForRun(ctx context.Context, runID uuid.UUID, accountID string) error
}

var _ PlanDefectStore = (*postgresRepo)(nil)

// Refusals are safe to classify without examining database diagnostics.
var (
	ErrPlanDefectPlanUnavailable = errors.New("plan defect: approved generation unavailable")
	ErrPlanDefectAttemptMismatch = errors.New("plan defect: implement attempt changed")
	ErrPlanDefectAuthentication  = errors.New("plan defect: credential no longer active")
	ErrPlanDefectAuthority       = errors.New("plan defect: invalid credential identity")
	ErrPlanDefectScope           = errors.New("plan defect: missing scope")
	ErrPlanDefectBudgetExhausted = errors.New("plan defect: stage already reported")
	ErrPlanDefectInvalidSource   = errors.New("plan defect: invalid source")
)

const defectCategory = "plan_defect"

var defectBase = regexp.MustCompile("^[0-9a-f]{40}$")
var defectUploadHash = regexp.MustCompile("^[0-9a-f]{64}$")

// PlanDefectAuthority contains server-resolved pins only. Never carry the bearer.
type PlanDefectAuthority struct {
	RunID, StageID, TokenID        uuid.UUID
	Subject, StageAttempt, BaseSHA string
}

// MatchesAttempt compares opaque stamps. Two missing stamps never match.
func (a PlanDefectAuthority) MatchesAttempt(actual string) bool {
	return actual != "" && a.StageAttempt == actual
}

// PlanDefectRun is one cleared hop, starting at the reporting run.
type PlanDefectRun struct {
	Run    *Run
	Stages []*Stage
}

// PlanDefectSnapshot contains the cleared path through the first plan stage
// and the complete artifact, approval and ordered audit reads for its owner.
type PlanDefectSnapshot struct {
	Lineage   []PlanDefectRun
	Artifacts []*artifact.Artifact
	Approvals []*approval.Approval
	Entries   []*audit.Entry
}

// PlanDefectTargets pins the original references across redaction. Zero means
// absent. CriterionHash is SHA-256 over the exact decoded criterion ID.
type PlanDefectTargets struct {
	Step          int64
	CriterionHash [32]byte
}

// PlanDefectGate describes the cached declaration, including whether the
// legacy comment path is available. A nil Approvals means first vote.
type PlanDefectGate struct {
	Approvals     *spec.Approvals
	AllowComments bool
}

// PlanDefectPolicy supplies pure server functions. Gate resolves the owner's
// cached workflow. Validate folds only the matched decisions in chain order.
// Neither callback may consult a store, mutate inputs or close over raw text.
type PlanDefectPolicy struct {
	Gate     func(*Run) (PlanDefectGate, error)
	Validate func(*Run, *plan.Plan, []*audit.Entry, PlanDefectTargets) error
}

// PlanDefectReport is rebuilt by the handler after validation and scrubbing.
type PlanDefectReport struct {
	Step        int64                `json:"step,omitempty"`
	CriterionID string               `json:"criterion_id,omitempty"`
	Assumption  string               `json:"assumption"`
	Remedy      string               `json:"remedy"`
	Evidence    []PlanDefectEvidence `json:"evidence"`
}

// PlanDefectEvidence preserves zero exit status and empty captures.
type PlanDefectEvidence struct {
	Kind          string  `json:"kind"`
	Path          string  `json:"path,omitempty"`
	StartLine     int64   `json:"start_line,omitempty"`
	EndLine       int64   `json:"end_line,omitempty"`
	Lines         *string `json:"lines,omitempty"`
	Command       string  `json:"command,omitempty"`
	ExitStatus    *int64  `json:"exit_status,omitempty"`
	OutputExcerpt *string `json:"output_excerpt,omitempty"`
}

// PlanDefectAppendParams pairs an opaque preflight result with sanitized data.
type PlanDefectAppendParams struct {
	Proof  *PlanDefectProof
	Report PlanDefectReport
}

// PlanDefectReceipt is released only after both writes commit.
type PlanDefectReceipt struct {
	Sequence       int64     `json:"sequence"`
	StageID        uuid.UUID `json:"stage_id"`
	StageAttempt   string    `json:"stage_attempt"`
	PlanArtifactID uuid.UUID `json:"plan_artifact_id"`
	BaseSHA        string    `json:"base_sha"`
}

type defectPayload struct {
	RunID          uuid.UUID        `json:"run_id"`
	StageID        uuid.UUID        `json:"stage_id"`
	StageAttempt   string           `json:"stage_attempt"`
	PlanArtifactID uuid.UUID        `json:"plan_artifact_id"`
	BaseSHA        string           `json:"base_sha"`
	Report         PlanDefectReport `json:"report"`
}

// PlanDefectProof retains values, never pointers into a mutable preflight read.
type PlanDefectProof struct {
	authority PlanDefectAuthority
	targets   PlanDefectTargets
	policy    PlanDefectPolicy
	identity  defectIdentity
}

// ArtifactID returns the proved owner artifact, also for an inherited plan.
func (p *PlanDefectProof) ArtifactID() uuid.UUID { return p.identity.ArtifactID }

type defectHop struct {
	ID, Parent, DecomposedFrom uuid.UUID
	Slice                      int
	Repo, Account              string
}
type defectEvent struct {
	Sequence int64
	Hash     string
	Payload  [32]byte
}
type defectIdentity struct {
	Path                     []defectHop
	WorkflowID, WorkflowSpec string
	GateID, ArtifactID       uuid.UUID
	Dispatch, Created        time.Time
	UploadHash               string
	Content                  [32]byte
	Events                   []defectEvent
	Votes                    []approval.Approval
}

// ProvePlanDefect is shared by preflight and locked admission. The active
// dispatch is the upper bound in the database clock domain. The daemon's
// end stamp is only a terminal consistency bit.
func ProvePlanDefect(s PlanDefectSnapshot, a PlanDefectAuthority, targets PlanDefectTargets, policy PlanDefectPolicy) (*PlanDefectProof, error) {
	if len(s.Lineage) == 0 || len(s.Lineage) > 8 || policy.Gate == nil || policy.Validate == nil {
		return nil, ErrPlanDefectPlanUnavailable
	}
	if a.RunID == uuid.Nil || a.TokenID == uuid.Nil || a.Subject != "mcp:run:"+a.RunID.String() {
		return nil, ErrPlanDefectAuthority
	}
	reporter := s.Lineage[0]
	if reporter.Run == nil || reporter.Run.ID != a.RunID || reporter.Run.State != StateRunning || !defectBase.MatchString(a.BaseSHA) {
		return nil, ErrPlanDefectAttemptMismatch
	}
	active := defectAttempt(reporter.Stages, a)
	if active == nil {
		return nil, ErrPlanDefectAttemptMismatch
	}
	proof := &PlanDefectProof{authority: a, targets: targets, policy: policy}
	id := &proof.identity
	gate := id.resolveGate(s.Lineage)
	if gate == nil {
		return nil, ErrPlanDefectPlanUnavailable
	}
	owner := s.Lineage[len(s.Lineage)-1].Run
	requirement, err := policy.Gate(owner)
	if err != nil {
		return nil, ErrPlanDefectPlanUnavailable
	}
	id.WorkflowID, id.WorkflowSpec = owner.WorkflowID, string(owner.WorkflowSpec)
	id.GateID, id.Dispatch = gate.ID, gate.DispatchedAt.UTC()
	parsed := id.generation(s.Artifacts)
	if parsed == nil {
		return nil, ErrPlanDefectPlanUnavailable
	}
	for _, hop := range id.Path {
		if hop.Slice >= 0 && (parsed.Decomposition == nil || hop.Slice >= len(parsed.Decomposition.SubPlans)) {
			return nil, ErrPlanDefectPlanUnavailable
		}
	}
	decisions := id.decisions(s, requirement, *active.DispatchedAt)
	if len(decisions) == 0 {
		return nil, ErrPlanDefectPlanUnavailable
	}
	if err := policy.Validate(owner, parsed, decisions, targets); err != nil {
		return nil, err
	}
	return proof, nil
}

func defectAttempt(stages []*Stage, a PlanDefectAuthority) *Stage {
	for _, st := range stages {
		if st == nil {
			return nil
		}
		if st.State != StageStateDispatched && st.State != StageStateRunning {
			continue
		}
		if st.RunID != a.RunID || st.ID != a.StageID || st.Type != StageTypeImplement ||
			st.DispatchedAt == nil || st.DispatchedAt.IsZero() || !a.MatchesAttempt(StageAttemptToken(st.DispatchedAt)) {
			return nil
		}
		return st
	}
	return nil
}

func (id *defectIdentity) resolveGate(path []PlanDefectRun) *Stage {
	first := path[0].Run
	want := first.ID
	seen := make(map[uuid.UUID]bool)
	var gate *Stage
	for i, hop := range path {
		r := hop.Run
		if r == nil || r.ID == uuid.Nil || r.ID != want || seen[r.ID] || r.Repo != first.Repo || r.AccountID != first.AccountID {
			return nil
		}
		seen[r.ID] = true
		pin := defectHop{ID: r.ID, Repo: r.Repo, Account: r.AccountID, Slice: -1}
		if r.ParentRunID != nil {
			pin.Parent = *r.ParentRunID
			if pin.Parent == uuid.Nil || seen[pin.Parent] {
				return nil
			}
		}
		if r.DecomposedFrom != nil || r.SliceIndex != nil {
			// A retry can inherit a fan-out edge, but there is only one
			// decomposition whose slice we can prove, on the direct owner.
			if r.DecomposedFrom == nil || *r.DecomposedFrom != pin.Parent ||
				r.SliceIndex == nil || *r.SliceIndex < 0 || i != len(path)-2 {
				return nil
			}
			pin.DecomposedFrom, pin.Slice = *r.DecomposedFrom, *r.SliceIndex
		}
		id.Path = append(id.Path, pin)
		want = pin.Parent
		for j, st := range hop.Stages {
			if st == nil || st.RunID != r.ID || st.ID == uuid.Nil || (j > 0 && st.Sequence <= hop.Stages[j-1].Sequence) {
				return nil
			}
			if st.Type != StageTypePlan {
				continue
			}
			if gate != nil || i != len(path)-1 || !st.RequiresApproval || st.State != StageStateSucceeded ||
				st.DispatchedAt == nil || st.DispatchedAt.IsZero() || st.EndedAt == nil || (st.Gate != nil && st.Gate.Kind != GateKindApproval) {
				return nil
			}
			gate = st
		}
	}
	return gate
}

func (id *defectIdentity) generation(rows []*artifact.Artifact) *plan.Plan {
	var candidate *artifact.Artifact
	for _, row := range rows {
		if row == nil || row.StageID != id.GateID {
			return nil
		}
		if row.Kind != artifact.KindPlan {
			continue
		}
		if row.CreatedAt.IsZero() {
			return nil
		}
		if row.CreatedAt.Before(id.Dispatch) {
			continue
		}
		if candidate != nil || row.CreatedAt.Equal(id.Dispatch) || row.ID == uuid.Nil ||
			row.SchemaVersion == nil || *row.SchemaVersion != "standard_v1" || !defectUploadHash.MatchString(row.ContentHash) {
			return nil
		}
		candidate = row
	}
	if candidate == nil {
		return nil
	}
	parsed, err := plan.Parse(candidate.Content)
	if err != nil {
		return nil
	}
	id.ArtifactID, id.Created = candidate.ID, candidate.CreatedAt.UTC()
	// The original bytes are gone. Pin both the recorded upload digest and
	// the read-back JSONB independently, never substitute one for the other.
	id.UploadHash, id.Content = candidate.ContentHash, sha256.Sum256(candidate.Content)
	return parsed
}

type defectGeneration struct {
	RunID      uuid.UUID `json:"run_id"`
	StageID    uuid.UUID `json:"stage_id"`
	ArtifactID uuid.UUID `json:"artifact_id"`
	Schema     string    `json:"schema_version"`
	Hash       string    `json:"content_hash"`
}

type defectSubject struct {
	Subject string `json:"subject"`
}
type defectDecision struct {
	StageID   uuid.UUID         `json:"stage_id"`
	Approver  string            `json:"approver"`
	Decision  approval.Decision `json:"decision"`
	Surface   approval.Surface  `json:"surface"`
	Identity  json.RawMessage   `json:"identity"`
	Delegated string            `json:"delegated"`
	Snapshot  json.RawMessage   `json:"predicate_snapshot"`
}

type defectPredicate struct {
	Identity          defectSubject `json:"identity"`
	Required          int           `json:"count_required"`
	Eligible          *int          `json:"count_eligible"`
	Reached           *bool         `json:"quorum_reached"`
	Class             string        `json:"submitter_class"`
	Channel           string        `json:"channel"`
	Result            string        `json:"predicate_result"`
	Listed            *bool         `json:"members_listed"`
	Member            *bool         `json:"member_resolved"`
	MinPermission     string        `json:"min_permission"`
	MemberOf          string        `json:"member_of"`
	Escalated         bool          `json:"escalated"`
	EscalatedMemberOf []string      `json:"escalated_member_of"`
}

// Match rows by subject only within the dispatch epoch. No vote has an
// artifact key. Every current row must have exactly one subsequent event.
func (id *defectIdentity) decisions(s PlanDefectSnapshot, gate PlanDefectGate, report time.Time) []*audit.Entry {
	votes := make(map[string]*approval.Approval)
	stageApprovers := make(map[string]struct{})
	for _, v := range s.Approvals {
		if v == nil || v.StageID != id.GateID || v.SubmittedAt.IsZero() {
			return nil
		}
		if v.Decision == approval.DecisionApprove {
			stageApprovers[v.ApproverSubject] = struct{}{}
		}
		if v.SubmittedAt.Before(id.Dispatch) {
			continue
		}
		if !id.Created.Before(v.SubmittedAt) || !v.SubmittedAt.Before(report) ||
			v.Decision != approval.DecisionApprove || v.ID == uuid.Nil || v.ApproverSubject == "" || votes[v.ApproverSubject] != nil {
			return nil
		}
		votes[v.ApproverSubject] = v
	}
	owner := id.Path[len(id.Path)-1]
	var epoch []*audit.Entry
	var previous int64
	for _, e := range s.Entries {
		if e == nil || e.Sequence <= previous {
			return nil
		}
		previous = e.Sequence
		switch e.Category {
		case "plan_generated", "plan_revised", "approval_submitted":
		default:
			continue
		}
		// Ignore decisions for other gates. A disagreement between the
		// payload and the envelope cannot make an owner event disappear.
		var key struct {
			StageID uuid.UUID `json:"stage_id"`
		}
		if json.Unmarshal(e.Payload, &key) != nil || e.StageID == nil || *e.StageID != key.StageID {
			return nil
		}
		if key.StageID != id.GateID {
			continue
		}
		if e.RunID == nil || *e.RunID != owner.ID || defectAccount(e.AccountID) != owner.Account || e.EntryHash == "" {
			return nil
		}
		if e.Category == "plan_revised" {
			for _, prior := range epoch {
				if prior.Category == "plan_generated" {
					var g defectGeneration
					if json.Unmarshal(prior.Payload, &g) != nil || g.ArtifactID == id.ArtifactID {
						return nil
					}
				}
			}
			epoch = nil
			id.pinEvent(e)
			continue
		}
		epoch = append(epoch, e)
	}
	generated := false
	counted := make(map[string]defectPredicate)
	var matched []*audit.Entry
	for _, e := range epoch {
		if e.Category == "plan_generated" {
			var g defectGeneration
			if json.Unmarshal(e.Payload, &g) != nil || g.RunID != owner.ID ||
				e.ActorKind == nil || *e.ActorKind != audit.ActorSystem || generated {
				return nil
			}
			if g.ArtifactID != id.ArtifactID {
				// A scope retry can redispatch a revised plan without
				// another plan_revised event. Require a pre-dispatch match.
				if !id.priorArtifact(s.Artifacts, g) {
					return nil
				}
				continue
			}
			if g.Schema != "standard_v1" || g.Hash != id.UploadHash {
				return nil
			}
			generated = true
			id.pinEvent(e)
			continue
		}
		var d defectDecision
		if json.Unmarshal(e.Payload, &d) != nil || e.ActorSubject == nil || *e.ActorSubject != d.Approver {
			return nil
		}
		if !generated {
			if len(id.Events) != 0 || !id.priorVote(s.Approvals, d) {
				return nil
			}
			continue
		}
		v := votes[d.Approver]
		if v == nil || d.Decision != v.Decision || d.Surface != v.Surface {
			return nil
		}
		if d.Identity != nil {
			var subject defectSubject
			if json.Unmarshal(d.Identity, &subject) != nil || subject.Subject != d.Approver {
				return nil
			}
		}
		if gate.Approvals == nil {
			comment := d.Surface == approval.SurfaceGitHubComment || d.Surface == approval.SurfaceGitHubReplyComment
			if d.Snapshot != nil || (d.Surface != approval.SurfaceAPI && (!gate.AllowComments || !comment)) {
				return nil
			}
		} else if !d.recordPredicate(e, gate.Approvals, counted) {
			return nil
		}
		delete(votes, d.Approver)
		id.pinEvent(e)
		vote := *v
		vote.SubmittedAt = v.SubmittedAt.UTC()
		if v.Comment != nil {
			vote.Comment = new(*v.Comment)
		}
		id.Votes = append(id.Votes, vote)
		matched = append(matched, e)
	}
	if len(votes) != 0 || (gate.Approvals != nil && !defectQuorumReached(counted, len(stageApprovers))) {
		return nil
	}
	return matched
}

func (id *defectIdentity) pinEvent(e *audit.Entry) {
	id.Events = append(id.Events, defectEvent{e.Sequence, e.EntryHash, sha256.Sum256(e.Payload)})
}

func (id *defectIdentity) priorArtifact(rows []*artifact.Artifact, g defectGeneration) bool {
	for _, r := range rows {
		if r.ID == g.ArtifactID && r.Kind == artifact.KindPlan && r.CreatedAt.Before(id.Dispatch) &&
			r.ContentHash == g.Hash && r.SchemaVersion != nil && *r.SchemaVersion == g.Schema {
			return true
		}
	}
	return false
}

func (id *defectIdentity) priorVote(rows []*approval.Approval, d defectDecision) bool {
	for _, r := range rows {
		if r.SubmittedAt.Before(id.Dispatch) && r.ApproverSubject == d.Approver && r.Decision == d.Decision && r.Surface == d.Surface {
			return true
		}
	}
	return false
}

// Count only distinct humans on this generation. The recorded count can
// include discarded generations because revisions reuse the stage UUID.
func (d defectDecision) recordPredicate(e *audit.Entry, gate *spec.Approvals, counted map[string]defectPredicate) bool {
	var p defectPredicate
	if d.Surface != approval.SurfaceAPI || json.Unmarshal(d.Snapshot, &p) != nil ||
		p.Identity.Subject != d.Approver || p.Required <= 0 || (gate.Count != nil && p.Required < *gate.Count) ||
		p.Eligible == nil || *p.Eligible < 0 || p.Reached == nil {
		return false
	}
	human := p.Class == "eligible" || (p.Class == "author" && !slices.Contains(gate.Not, "author"))
	forgePredicate := gate.MinPermission != "" || gate.MemberOf != "" || p.MinPermission != "" || len(p.EscalatedMemberOf) > 0
	eligible := human && d.Delegated == "" && p.Channel != "delegated" && e.ActorKind != nil && *e.ActorKind == audit.ActorUser &&
		(p.Listed == nil || *p.Listed) && (len(gate.Members) == 0 || p.Listed != nil) &&
		(p.Member == nil || *p.Member) && (p.Result == "satisfied" || (!forgePredicate && p.Result == ""))
	if eligible && *p.Eligible > 0 {
		counted[d.Approver] = p
	}
	return !*p.Reached || (eligible && *p.Eligible >= p.Required)
}

// Votes commit before their audit entries. A reached snapshot can be
// appended first, so check it against all matched votes under the same
// membership requirements without reordering the decisions.
func defectQuorumReached(counted map[string]defectPredicate, stageApprovers int) bool {
	for _, p := range counted {
		if !*p.Reached {
			continue
		}
		fresh := 0
		for _, vote := range counted {
			if vote.MinPermission == p.MinPermission && vote.MemberOf == p.MemberOf && slices.Equal(vote.EscalatedMemberOf, p.EscalatedMemberOf) {
				fresh++
			}
		}
		if len(p.EscalatedMemberOf) > 0 || (p.Escalated && p.MinPermission != "") {
			// Escalated forge checks re-evaluate the whole stage but record
			// only a total. Every approver outside the matching fresh set
			// could be in that total, including votes on discarded plans.
			if *p.Eligible > stageApprovers {
				continue
			}
			fresh = *p.Eligible - (stageApprovers - fresh)
		}
		if fresh >= p.Required {
			return true
		}
	}
	return false
}

func defectAccount(account *uuid.UUID) string {
	if account == nil {
		return ""
	}
	return account.String()
}

// AppendPlanDefect replays the proof under locks. READ COMMITTED is
// essential: both the post-lock membership read and the capacity read must
// see a competitor that committed while this transaction was waiting.
func (r *postgresRepo) AppendPlanDefect(ctx context.Context, p PlanDefectAppendParams) (*PlanDefectReceipt, error) {
	proof := p.Proof
	if proof == nil || len(proof.identity.Path) == 0 {
		return nil, ErrPlanDefectPlanUnavailable
	}
	// Redaction can replace the criterion text, but cannot add or remove
	// a target. Only the original digest is used for the live-set lookup.
	if p.Report.Step != proof.targets.Step || (p.Report.CriterionID == "") != (proof.targets.CriterionHash == [32]byte{}) {
		return nil, ErrPlanDefectPlanUnavailable
	}
	a := proof.authority
	account := proof.identity.Path[0].Account
	var receipt *PlanDefectReceipt
	err := postgres.WithTenant(ctx, r.pool, account, func(tx pgx.Tx) error {
		q := mcptokendb.New(tx)
		lockCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		snapshot, token, err := proof.lock(lockCtx, tx, q)
		if err != nil {
			return defectLockError(err)
		}
		if err = loadDefectEvidence(ctx, tx, &snapshot, proof.identity.GateID); err != nil {
			return err
		}
		current, err := ProvePlanDefect(snapshot, a, proof.targets, proof.policy)
		if errors.Is(err, ErrPlanDefectAttemptMismatch) {
			return err
		}
		if err != nil || !reflect.DeepEqual(current.identity, proof.identity) {
			return ErrPlanDefectPlanUnavailable
		}
		occupied, err := q.PlanDefectExistsForStage(ctx, mcptokendb.PlanDefectExistsForStageParams{RunID: a.RunID, StageID: a.StageID})
		if err != nil {
			return err
		}
		// A FOR SHARE lock freezes revocation, not the passage of time.
		now := time.Now().UTC()
		if !token.ExpiresAt.Time.After(now) {
			return ErrPlanDefectAuthentication
		}
		if occupied {
			return ErrPlanDefectBudgetExhausted
		}
		payload, err := json.Marshal(defectPayload{a.RunID, a.StageID, a.StageAttempt, current.ArtifactID(), a.BaseSHA, p.Report})
		if err != nil {
			return err
		}
		actor := audit.ActorAgent
		source, err := audit.AppendChainedTx(ctx, tx, audit.ChainAppendParams{
			RunID: a.RunID, StageID: &a.StageID, ActorKind: &actor, ActorSubject: &a.Subject,
			Timestamp: now, Category: defectCategory, Payload: payload,
		})
		if err != nil {
			return err
		}
		receipt, err = projectDefect(ctx, q, source, a.RunID, account, 0)
		return err
	})
	if err != nil {
		return nil, defectConflict(err)
	}
	return receipt, nil
}

func defectConflict(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && (pg.Code == "40P01" || pg.Code == "55P03") {
		return ErrPlanDefectPlanUnavailable
	}
	return err
}

func defectLockError(err error) error {
	var pg *pgconn.PgError
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &pg) && pg.Code == "57014") {
		return ErrPlanDefectPlanUnavailable
	}
	return err
}

func (p *PlanDefectProof) lock(ctx context.Context, tx pgx.Tx, q *mcptokendb.Queries) (PlanDefectSnapshot, mcptokendb.LockPlanDefectTokenRow, error) {
	var s PlanDefectSnapshot
	var token mcptokendb.LockPlanDefectTokenRow
	path := p.identity.Path
	ordered := slices.Clone(path)
	slices.SortFunc(ordered, func(a, b defectHop) int { return bytes.Compare(a.ID[:], b.ID[:]) })
	runs := rundb.New(tx)
	membership := make(map[uuid.UUID][]mcptokendb.LockPlanDefectStagesRow)
	// Only visit ancestors already cleared at preflight. Recheck ownership
	// before reading their stages and again under the run locks.
	for _, hop := range ordered {
		row, err := runs.GetRun(ctx, hop.ID)
		if err != nil {
			return s, token, err
		}
		if row.Repo != hop.Repo || defectAccount(row.AccountID) != hop.Account {
			return s, token, ErrPlanDefectPlanUnavailable
		}
		membership[hop.ID], err = q.LockPlanDefectStages(ctx, hop.ID)
		if err != nil {
			return s, token, err
		}
	}
	locked := make(map[uuid.UUID]*Run)
	for _, hop := range ordered {
		row, _, err := lockDefectRun(ctx, runs, hop.ID, hop.Account)
		if err != nil {
			return s, token, err
		}
		if row.Repo != hop.Repo {
			return s, token, ErrPlanDefectPlanUnavailable
		}
		locked[hop.ID] = row
	}
	for _, hop := range path {
		rows, err := runs.ListStagesForRun(ctx, hop.ID)
		if err != nil {
			return s, token, err
		}
		if !slices.EqualFunc(membership[hop.ID], rows, func(a mcptokendb.LockPlanDefectStagesRow, b rundb.Stage) bool { return a.ID == b.ID }) {
			if hop.ID != p.authority.RunID {
				return s, token, ErrPlanDefectPlanUnavailable
			}
			return s, token, ErrPlanDefectAttemptMismatch
		}
		h := PlanDefectRun{Run: locked[hop.ID]}
		for _, row := range rows {
			h.Stages = append(h.Stages, rowToStage(row))
		}
		s.Lineage = append(s.Lineage, h)
	}
	a := p.authority
	// Do not upgrade or load evidence for a gate that moved outside the
	// cleared and locked stage set. The complete proof runs on fresh reads.
	owner := s.Lineage[len(s.Lineage)-1]
	if !slices.ContainsFunc(owner.Stages, func(st *Stage) bool { return st.ID == p.identity.GateID }) {
		return s, token, ErrPlanDefectPlanUnavailable
	}
	token, err := q.LockPlanDefectToken(ctx, a.TokenID)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, token, ErrPlanDefectAuthentication
	}
	if err != nil {
		return s, token, err
	}
	if token.RevokedAt.Valid || !token.ExpiresAt.Valid || !token.ExpiresAt.Time.After(time.Now()) {
		return s, token, ErrPlanDefectAuthentication
	}
	if token.ID != a.TokenID || token.RunID != a.RunID {
		return s, token, ErrPlanDefectAuthority
	}
	if !slices.Contains(token.Scopes, "write:plan-defects") {
		return s, token, ErrPlanDefectScope
	}
	if token.StageID == nil || *token.StageID != a.StageID || token.StageAttempt == nil || *token.StageAttempt != a.StageAttempt ||
		token.BaseSha == nil || *token.BaseSha != a.BaseSHA {
		return s, token, ErrPlanDefectAttemptMismatch
	}
	// Upgrade only after the chain locks. New artifact and approval FK
	// key-share locks now wait until commit. A pre-existing inserter taking
	// the opposite order can deadlock, in which case the whole proof fails.
	if _, err = runs.LockStageForUpdate(ctx, p.identity.GateID); err != nil {
		return s, token, err
	}
	_, err = q.LockPlanDefectArtifact(ctx, mcptokendb.LockPlanDefectArtifactParams{StageID: p.identity.GateID, ID: p.ArtifactID()})
	return s, token, err
}

func lockDefectRun(ctx context.Context, q *rundb.Queries, id uuid.UUID, account string) (*Run, *uuid.UUID, error) {
	row, err := q.LockRunForUpdate(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	actual, err := q.GetRunAccountID(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if defectAccount(actual) != account {
		return nil, nil, ErrPlanDefectPlanUnavailable
	}
	return rowToRun(row), actual, nil
}

func loadDefectEvidence(ctx context.Context, tx pgx.Tx, s *PlanDefectSnapshot, gateID uuid.UUID) error {
	artifacts, err := artifactdb.New(tx).ListArtifactsForStage(ctx, gateID)
	if err != nil {
		return err
	}
	for _, a := range artifacts {
		s.Artifacts = append(s.Artifacts, &artifact.Artifact{ID: a.ID, StageID: a.StageID, Kind: artifact.Kind(a.Kind),
			SchemaVersion: a.SchemaVersion, Content: a.Content, ContentHash: a.ContentHash, CreatedAt: a.CreatedAt.Time})
	}
	votes, err := approvaldb.New(tx).ListApprovalsForStage(ctx, gateID)
	if err != nil {
		return err
	}
	for _, v := range votes {
		s.Approvals = append(s.Approvals, &approval.Approval{ID: v.ID, StageID: v.StageID, ApproverSubject: v.ApproverSubject,
			Decision: approval.Decision(v.Decision), Comment: v.Comment, Surface: approval.Surface(v.Surface), SubmittedAt: v.SubmittedAt.Time})
	}
	owner := s.Lineage[len(s.Lineage)-1].Run
	events, err := auditdb.New(tx).ListAuditEntriesForRun(ctx, &owner.ID)
	if err != nil {
		return err
	}
	for _, e := range events {
		s.Entries = append(s.Entries, defectEntry(e))
	}
	return nil
}

func defectEntry(e auditdb.AuditEntry) *audit.Entry {
	return &audit.Entry{ID: e.ID, Sequence: e.Sequence, RunID: e.RunID, StageID: e.StageID,
		Timestamp: e.Ts.Time, Category: e.Category, ActorSubject: e.ActorSubject, ActorKind: (*audit.ActorKind)(e.ActorKind),
		Payload: e.Payload, PrevHash: e.PrevHash, EntryHash: e.EntryHash, AccountID: e.AccountID}
}

// RebuildPlanDefectsForRun replaces only this tenant/run's projection.
// Historical sources need neither a live attempt nor a free stage slot.
func (r *postgresRepo) RebuildPlanDefectsForRun(ctx context.Context, runID uuid.UUID, accountID string) error {
	err := postgres.WithTenant(ctx, r.pool, accountID, func(tx pgx.Tx) error {
		lockCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, account, err := lockDefectRun(lockCtx, rundb.New(tx), runID, accountID)
		if err != nil {
			return defectLockError(err)
		}
		q := mcptokendb.New(tx)
		sources, err := q.ListPlanDefectSources(ctx, mcptokendb.ListPlanDefectSourcesParams{RunID: runID, AccountID: account})
		if err != nil {
			return err
		}
		if _, err = q.DeletePlanDefectsForRun(ctx, mcptokendb.DeletePlanDefectsForRunParams{RunID: runID, AccountID: account}); err != nil {
			return err
		}
		var previous int64
		for _, source := range sources {
			entry := defectEntry(auditdb.AuditEntry(source))
			if _, err = projectDefect(ctx, q, entry, runID, accountID, previous); err != nil {
				return err
			}
			previous = entry.Sequence
		}
		return nil
	})
	return defectConflict(err)
}

func projectDefect(ctx context.Context, q *mcptokendb.Queries, e *audit.Entry, runID uuid.UUID, account string, previous int64) (*PlanDefectReceipt, error) {
	var p defectPayload
	if e.Sequence <= previous || e.Category != defectCategory || e.RunID == nil || *e.RunID != runID ||
		defectAccount(e.AccountID) != account || e.StageID == nil || *e.StageID == uuid.Nil ||
		e.ActorKind == nil || *e.ActorKind != audit.ActorAgent || e.ActorSubject == nil || *e.ActorSubject != "mcp:run:"+runID.String() ||
		json.Unmarshal(e.Payload, &p) != nil || p.RunID != runID || p.StageID != *e.StageID ||
		p.PlanArtifactID == uuid.Nil || strings.TrimSpace(p.StageAttempt) == "" || !defectBase.MatchString(p.BaseSHA) ||
		len(p.Report.Evidence) == 0 {
		return nil, ErrPlanDefectInvalidSource
	}
	hash, err := audit.ComputeEntryHash(audit.HashInputs{RunID: e.RunID, StageID: e.StageID, Timestamp: e.Timestamp,
		Category: e.Category, ActorKind: e.ActorKind, ActorSubject: e.ActorSubject, Payload: e.Payload, PrevHash: e.PrevHash})
	if err != nil || hash != e.EntryHash {
		return nil, ErrPlanDefectInvalidSource
	}
	if err = q.InsertPlanDefect(ctx, mcptokendb.InsertPlanDefectParams{
		SourceSequence: e.Sequence, SourceEntryHash: hash, AccountID: e.AccountID, RunID: p.RunID, StageID: p.StageID,
		StageAttempt: p.StageAttempt, PlanArtifactID: p.PlanArtifactID, BaseSha: p.BaseSHA,
	}); err != nil {
		return nil, err
	}
	return &PlanDefectReceipt{e.Sequence, p.StageID, p.StageAttempt, p.PlanArtifactID, p.BaseSHA}, nil
}
