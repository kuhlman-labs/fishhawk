package run

import (
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// Plan defect proof refusals carry no input text.
var (
	ErrPlanDefectPlanUnavailable = errors.New("plan defect: approved generation unavailable")
	ErrPlanDefectAttemptMismatch = errors.New("plan defect: implement attempt changed")
	ErrPlanDefectAuthority       = errors.New("plan defect: invalid credential identity")
	defectBase                   = regexp.MustCompile("^[0-9a-f]{40}$")
	defectUploadHash             = regexp.MustCompile("^[0-9a-f]{64}$")
)

// PlanDefectAuthority binds the reporting child to one dispatch. BaseSHA is
// runner-reported. The bearer itself must never enter the proof.
type PlanDefectAuthority struct {
	RunID, StageID, TokenID        uuid.UUID
	Subject, StageAttempt, BaseSHA string
}

// MatchesAttempt compares opaque stamps, including their exact spelling.
func (a PlanDefectAuthority) MatchesAttempt(actual string) bool {
	return strings.TrimSpace(actual) != "" && actual == a.StageAttempt
}

// SamePlanDefectStageIDs checks the ordered membership after taking locks.
func SamePlanDefectStageIDs(locked, fresh []uuid.UUID) bool {
	return slices.Equal(locked, fresh)
}

// PlanDefectRun is a cleared run with its complete ordered stage list.
type PlanDefectRun struct {
	Run    *Run
	Stages []*Stage
}

// PlanDefectSnapshot ends at the first plan. Supply all artifacts and
// approvals of that stage and the owner's audit entries in sequence order.
type PlanDefectSnapshot struct {
	Lineage   []PlanDefectRun
	Artifacts []*artifact.Artifact
	Approvals []*approval.Approval
	Entries   []*audit.Entry
}

// PlanDefectTargets preserves the original step and SHA-256 of the decoded
// criterion ID across redaction. Zero values denote absent targets.
type PlanDefectTargets struct {
	Step          int64
	CriterionHash [32]byte
}

// PlanDefectGate carries the declaration and the effective requirements
// derived from the cached workflow and proven plan. Nil Approvals selects
// legacy first-vote semantics. For a predicate gate supply EffectiveCount,
// MinPermission and, on escalation, the full effective group conjunction.
// Set CountOnly only for a proven count-only escalation. A fired forge
// requirement equal to the baseline still causes count-time revalidation.
type PlanDefectGate struct {
	Approvals            *spec.Approvals
	AllowComments        bool
	Forge                string
	EffectiveCount       int
	MinPermission        string
	Escalated, CountOnly bool
	EscalatedMemberOf    []string
}

// PlanDefectPolicy callbacks are pure, take read-only inputs and must not
// capture a request, report, store or server. Classify is actorKindForSubject.
// Validate receives only this generation's matched decisions in audit order.
type PlanDefectPolicy struct {
	Gate     func(*Run, *plan.Plan) (PlanDefectGate, error)
	Classify func(string) audit.ActorKind
	Validate func(*Run, *plan.Plan, []*audit.Entry, PlanDefectTargets) error
}

// PlanDefectProof retains only value pins and the same functions for replay.
type PlanDefectProof struct {
	authority PlanDefectAuthority
	targets   PlanDefectTargets
	policy    PlanDefectPolicy
	identity  defectIdentity
}

// ArtifactID identifies the approved artifact, including on inherited plans.
func (p *PlanDefectProof) ArtifactID() uuid.UUID { return p.identity.ArtifactID }

// SamePins compares independent successful proofs without comparing functions.
func (p *PlanDefectProof) SamePins(other *PlanDefectProof) bool {
	return p.authority == other.authority && p.targets == other.targets && reflect.DeepEqual(p.identity, other.identity)
}

type defectHop struct {
	ID, Parent, DecomposedFrom uuid.UUID
	Account, Repo              string
	Slice                      int
	Stages                     []uuid.UUID
}

type defectIdentity struct {
	Path               []defectHop
	GateID, ArtifactID uuid.UUID
	Dispatch, Created  time.Time
	Policy             [32]byte
	Sources            []defectSource
	Votes              []defectVote
	Events             []defectEvent
}

type defectVote struct {
	approval.Approval
	Kind audit.ActorKind
}

type defectSource struct {
	ID         uuid.UUID
	Created    time.Time
	UploadHash string
	Content    [32]byte
}

type defectEvent struct {
	Sequence       int64
	Category, Hash string
	Payload        [32]byte
	Actor          audit.ActorKind
	Subject        string
}

// ProvePlanDefect is the common admission check before and under locks.
// Only database stamps delimit the epoch. The stage end clock can be skewed.
func ProvePlanDefect(s PlanDefectSnapshot, a PlanDefectAuthority, targets PlanDefectTargets, policy PlanDefectPolicy) (*PlanDefectProof, error) {
	if len(s.Lineage) == 0 || len(s.Lineage) > 8 || policy.Gate == nil || policy.Classify == nil || policy.Validate == nil {
		return nil, ErrPlanDefectPlanUnavailable
	}
	if a.RunID == uuid.Nil || a.TokenID == uuid.Nil || a.Subject != "mcp:run:"+a.RunID.String() {
		return nil, ErrPlanDefectAuthority
	}
	active := defectAttempt(s.Lineage[0], a)
	if active == nil {
		return nil, ErrPlanDefectAttemptMismatch
	}
	proof := &PlanDefectProof{authority: a, targets: targets, policy: policy}
	id := &proof.identity
	stage := id.resolveGate(s.Lineage)
	if stage == nil || (len(s.Lineage) == 1 && stage.Sequence >= active.Sequence) {
		return nil, ErrPlanDefectPlanUnavailable
	}
	id.GateID, id.Dispatch = stage.ID, stage.DispatchedAt.UTC()
	candidate := id.generation(s.Artifacts)
	if candidate == nil {
		return nil, ErrPlanDefectPlanUnavailable
	}
	id.ArtifactID, id.Created = candidate.ID, candidate.CreatedAt.UTC()
	parsed, err := plan.Parse(candidate.Content)
	if err != nil {
		return nil, ErrPlanDefectPlanUnavailable
	}
	for _, hop := range id.Path {
		if hop.Slice >= 0 && (parsed.Decomposition == nil || hop.Slice >= len(parsed.Decomposition.SubPlans)) {
			return nil, ErrPlanDefectPlanUnavailable
		}
	}
	owner := s.Lineage[len(s.Lineage)-1].Run
	gate, err := policy.Gate(owner, parsed)
	if err != nil || !gate.valid() {
		return nil, ErrPlanDefectPlanUnavailable
	}
	var labels []string
	if owner.IssueContext != nil {
		labels = owner.IssueContext.Labels
	}
	// Hash the exact workflow bytes, immutable admission inputs, persisted
	// gate and resolved requirements together, without retaining their slices.
	pins, err := json.Marshal([]any{owner.WorkflowID, owner.WorkflowSpec, owner.InstallationRef, owner.InstallationID,
		owner.TriggerSource, owner.TriggerRef, labels, stage.Sequence, stage.Gate, gate})
	if err != nil {
		return nil, ErrPlanDefectPlanUnavailable
	}
	id.Policy = sha256.Sum256(pins)
	decisions := id.decisions(s, gate, policy.Classify, *active.DispatchedAt)
	if len(decisions) == 0 {
		return nil, ErrPlanDefectPlanUnavailable
	}
	if err := policy.Validate(owner, parsed, decisions, targets); err != nil {
		return nil, err
	}
	return proof, nil
}

func defectAttempt(reporter PlanDefectRun, a PlanDefectAuthority) *Stage {
	r := reporter.Run
	if r == nil || r.ID != a.RunID || r.State != StateRunning || !defectBase.MatchString(a.BaseSHA) {
		return nil
	}
	for _, st := range reporter.Stages {
		if st == nil {
			return nil
		}
		if st.State != StageStateDispatched && st.State != StageStateRunning {
			continue
		}
		if st.ID != a.StageID || st.Type != StageTypeImplement || st.DispatchedAt == nil ||
			st.DispatchedAt.IsZero() || !a.MatchesAttempt(StageAttemptToken(st.DispatchedAt)) {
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
	stages := make(map[uuid.UUID]bool)
	var gate *Stage
	for i, hop := range path {
		r := hop.Run
		if r == nil || r.ID == uuid.Nil || r.ID != want || r.AccountID != first.AccountID || r.Repo != first.Repo {
			return nil
		}
		seen[r.ID] = true
		pin := defectHop{ID: r.ID, Account: r.AccountID, Repo: r.Repo, Slice: -1}
		if r.ParentRunID != nil {
			pin.Parent = *r.ParentRunID
			if pin.Parent == uuid.Nil || seen[pin.Parent] {
				return nil
			}
		}
		// Retry hops can precede a fan-out. Only the direct parent of a
		// slice can supply the decomposition against which to check it.
		if r.DecomposedFrom != nil || r.SliceIndex != nil {
			if r.DecomposedFrom == nil || *r.DecomposedFrom != pin.Parent || r.SliceIndex == nil ||
				*r.SliceIndex < 0 || i != len(path)-2 {
				return nil
			}
			pin.DecomposedFrom, pin.Slice = *r.DecomposedFrom, *r.SliceIndex
		}
		for j, st := range hop.Stages {
			if st == nil || st.ID == uuid.Nil || stages[st.ID] || st.RunID != r.ID || (j > 0 && hop.Stages[j-1].Sequence >= st.Sequence) {
				return nil
			}
			stages[st.ID] = true
			pin.Stages = append(pin.Stages, st.ID)
			if st.Type != StageTypePlan {
				continue
			}
			if i != len(path)-1 || gate != nil || !st.RequiresApproval || st.State != StageStateSucceeded ||
				st.DispatchedAt == nil || st.DispatchedAt.IsZero() || st.EndedAt == nil ||
				(st.Gate != nil && st.Gate.Kind != GateKindApproval) {
				return nil
			}
			gate = st
		}
		id.Path = append(id.Path, pin)
		want = pin.Parent
	}
	return gate
}

func (id *defectIdentity) generation(rows []*artifact.Artifact) *artifact.Artifact {
	var candidate *artifact.Artifact
	for _, row := range rows {
		if row == nil || row.StageID != id.GateID {
			return nil
		}
		if row.Kind != artifact.KindPlan {
			continue
		}
		if row.ID == uuid.Nil || row.CreatedAt.IsZero() || row.CreatedAt.Equal(id.Dispatch) ||
			row.SchemaVersion == nil || *row.SchemaVersion != "standard_v1" || !defectUploadHash.MatchString(row.ContentHash) {
			return nil
		}
		// JSONB may have changed the spelling. The upload digest joins
		// the audit event. A separate digest pins the read-back bytes.
		id.Sources = append(id.Sources, defectSource{row.ID, row.CreatedAt.UTC(), row.ContentHash, sha256.Sum256(row.Content)})
		if row.CreatedAt.Before(id.Dispatch) {
			continue
		}
		if candidate != nil {
			return nil
		}
		candidate = row
	}
	return candidate
}

func defectAccount(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}

type defectSubject struct {
	Subject  string `json:"subject"`
	Provider string `json:"provider"`
}

// Decode the stage key and category-specific fields together. Unknown
// enrichment (including amendments) remains in the pinned payload.
type defectEventPayload struct {
	StageID    uuid.UUID                `json:"stage_id"`
	RunID      uuid.UUID                `json:"run_id"`
	ArtifactID uuid.UUID                `json:"artifact_id"`
	Schema     string                   `json:"schema_version"`
	Hash       string                   `json:"content_hash"`
	Approver   string                   `json:"approver"`
	Decision   approval.Decision        `json:"decision"`
	Surface    approval.Surface         `json:"surface"`
	Identity   jsontext.Value           `json:"identity"`
	Channel    string                   `json:"channel"`
	Delegated  spec.DelegationCondition `json:"delegated"`
	Snapshot   jsontext.Value           `json:"predicate_snapshot"`
}

type defectPredicate struct {
	Identity      defectSubject `json:"identity"`
	Class         string        `json:"submitter_class"`
	Channel       string        `json:"channel"`
	Required      int           `json:"count_required"`
	Eligible      *int          `json:"count_eligible"`
	Reached       *bool         `json:"quorum_reached"`
	MinPermission string        `json:"min_permission"`
	MemberOf      string        `json:"member_of"`
	Escalated     bool          `json:"escalated"`
	Groups        []string      `json:"escalated_member_of"`
	Members       []string      `json:"members"`
	Principal     string        `json:"members_principal"`
	Listed        *bool         `json:"members_listed"`
	Credential    string        `json:"members_credential"`
	Permission    string        `json:"resolved_permission"`
	Member        *bool         `json:"member_resolved"`
	Result        string        `json:"predicate_result"`
}

// possible includes unresolved discarded humans. fresh is populated only
// after the one-to-one join and all effective predicates have been proven.
type defectQuorum struct {
	possible map[string]bool
	fresh    []defectPredicate
}

// Consume each generation and decision at most once. A prior vote may
// lack an audit record (and remain possible), but an unjoined current
// vote or any decision without a matching row invalidates the proof.
func (id *defectIdentity) decisions(s PlanDefectSnapshot, gate PlanDefectGate, classify func(string) audit.ActorKind, report time.Time) []*audit.Entry {
	votes := make(map[string]*defectVote)
	q := defectQuorum{possible: make(map[string]bool)}
	for _, row := range s.Approvals {
		if row == nil || row.StageID != id.GateID || row.ID == uuid.Nil || row.SubmittedAt.IsZero() ||
			!row.Decision.Valid() || !row.Surface.Valid() || strings.TrimSpace(row.ApproverSubject) == "" || votes[row.ApproverSubject] != nil {
			return nil
		}
		if !row.SubmittedAt.Before(id.Dispatch) && (row.Decision != approval.DecisionApprove ||
			!id.Created.Before(row.SubmittedAt) || !row.SubmittedAt.Before(report)) {
			return nil
		}
		kind := classify(row.ApproverSubject)
		if row.Decision == approval.DecisionApprove && kind != audit.ActorAgent {
			q.possible[row.ApproverSubject] = true
		}
		pin := defectVote{*row, kind}
		pin.SubmittedAt = row.SubmittedAt.UTC()
		if row.Comment != nil {
			pin.Comment = new(*row.Comment)
		}
		id.Votes = append(id.Votes, pin)
		votes[row.ApproverSubject] = &pin
	}

	sources := make(map[uuid.UUID]defectSource)
	for _, src := range id.Sources {
		if _, duplicate := sources[src.ID]; duplicate {
			return nil
		}
		sources[src.ID] = src
	}
	owner := id.Path[len(id.Path)-1]
	var matched []*audit.Entry
	var previous int64
	var generated time.Time
	final := false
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
		var event defectEventPayload
		if json.Unmarshal(e.Payload, &event) != nil || e.StageID == nil || *e.StageID != event.StageID {
			return nil
		}
		if event.StageID != id.GateID {
			continue
		}
		if e.RunID == nil || *e.RunID != owner.ID || defectAccount(e.AccountID) != owner.Account ||
			e.EntryHash == "" || e.ActorKind == nil {
			return nil
		}
		pin := defectEvent{Sequence: e.Sequence, Category: e.Category, Hash: e.EntryHash, Payload: sha256.Sum256(e.Payload), Actor: *e.ActorKind}
		if e.ActorSubject != nil {
			pin.Subject = *e.ActorSubject
		}
		id.Events = append(id.Events, pin)
		switch e.Category {
		case "plan_revised":
			if final || generated.IsZero() {
				return nil
			}
			generated = time.Time{}
		case "plan_generated":
			// A scope retry may have no revision boundary. Consume each
			// earlier upload exactly once, always before the final one.
			if final || *e.ActorKind != audit.ActorSystem || e.ActorSubject != nil ||
				event.RunID != owner.ID || event.Schema != "standard_v1" {
				return nil
			}
			src, ok := sources[event.ArtifactID]
			if !ok || src.UploadHash != event.Hash {
				return nil
			}
			delete(sources, event.ArtifactID)
			generated, final = src.Created, event.ArtifactID == id.ArtifactID
		case "approval_submitted":
			if event.Approver != pin.Subject {
				return nil
			}
			v := votes[event.Approver]
			if v == nil || v.Decision != event.Decision || v.Surface != event.Surface || v.Kind != pin.Actor ||
				generated.IsZero() || final != v.SubmittedAt.After(id.Dispatch) || (!final && !generated.Before(v.SubmittedAt)) {
				return nil
			}
			delete(votes, event.Approver)
			if !q.record(event, pin.Actor, gate, final) {
				return nil
			}
			if final {
				matched = append(matched, e)
			}
		}
	}
	if len(sources) != 0 {
		return nil
	}
	for _, v := range votes {
		if !v.SubmittedAt.Before(id.Dispatch) {
			return nil
		}
	}
	if gate.Approvals != nil && !q.proven(gate) {
		return nil
	}
	return matched
}

func (g PlanDefectGate) valid() bool {
	if g.Approvals == nil {
		return !g.Escalated
	}
	floor := 1
	if g.Approvals.Count != nil {
		floor = *g.Approvals.Count
	}
	if g.EffectiveCount < floor || floor < 1 {
		return false
	}
	if g.Approvals.MinPermission != "" && !identity.Permission(g.MinPermission).AtLeast(identity.Permission(g.Approvals.MinPermission)) {
		return false
	}
	var baseline []string
	if g.Approvals.MemberOf != "" {
		baseline = []string{g.Approvals.MemberOf}
	}
	if !g.Escalated {
		return g.EffectiveCount == floor && g.MinPermission == g.Approvals.MinPermission && len(g.EscalatedMemberOf) == 0
	}
	if g.CountOnly {
		return g.MinPermission == g.Approvals.MinPermission && slices.Equal(g.EscalatedMemberOf, baseline)
	}
	return g.Approvals.MemberOf == "" || slices.Contains(g.EscalatedMemberOf, g.Approvals.MemberOf)
}

func (q *defectQuorum) record(d defectEventPayload, kind audit.ActorKind, g PlanDefectGate, current bool) bool {
	want := defectSubject{d.Approver, identity.ProviderOf(d.Approver)}
	var who defectSubject
	if d.Identity != nil && (json.Unmarshal(d.Identity, &who) != nil || who != want) {
		return false
	}
	delegated := d.Delegated != ""
	if delegated && d.Delegated != spec.ConditionCleanDualApproval {
		return false
	}
	if kind != audit.ActorUser && kind != audit.ActorAgent {
		return false
	}
	if d.Decision == approval.DecisionReject {
		return !delegated && d.Snapshot == nil
	}
	if g.Approvals == nil {
		comment := d.Surface == approval.SurfaceGitHubComment || d.Surface == approval.SurfaceGitHubReplyComment
		if d.Snapshot != nil || (comment && (!g.AllowComments || kind != audit.ActorUser || delegated || d.Channel != "")) {
			return false
		}
		return comment || (d.Surface == approval.SurfaceAPI && (delegated == (d.Channel == "delegated")) &&
			(delegated || d.Channel == "" || d.Channel == "api" || d.Channel == "interactive"))
	}

	var p defectPredicate
	if d.Surface != approval.SurfaceAPI || d.Identity == nil || json.Unmarshal(d.Snapshot, &p) != nil ||
		p.Identity != want || p.Channel != d.Channel || p.Eligible == nil || *p.Eligible < 0 || p.Reached == nil || p.Required < 1 {
		return false
	}
	if current && (p.Required != g.EffectiveCount || p.Escalated != g.Escalated ||
		p.MinPermission != g.MinPermission || !slices.Equal(p.Groups, g.EscalatedMemberOf)) {
		return false
	}
	if p.MemberOf != g.Approvals.MemberOf || !slices.Equal(p.Members, g.Approvals.Members) {
		return false
	}
	if kind == audit.ActorAgent || delegated {
		// Agent-kind subjects are unconditionally excluded. For a
		// human-kind delegated vote, only this corroborated recorded-only
		// decision can remove a subject from the possible count.
		if d.Channel != "delegated" || *p.Reached || p.Member != nil || p.Permission != "" ||
			(g.Approvals.Count != nil && p.Required < *g.Approvals.Count) {
			return false
		}
		// Only the allow-list leg can emit a resolution on this path.
		if p.Listed != nil {
			if !*p.Listed || p.Result != "satisfied" || !identity.SubjectListed(p.Members, p.Principal, g.Forge) {
				return false
			}
		} else if p.Result != "" {
			return false
		}
		if kind == audit.ActorAgent {
			return p.Class == "agent"
		}
		if p.Class != "eligible" && p.Class != "author" {
			return false
		}
		delete(q.possible, d.Approver)
		return true
	}
	if d.Channel != "api" && d.Channel != "interactive" {
		return false
	}
	if !current {
		return true
	}
	if !p.eligible(g) {
		return false
	}
	q.fresh = append(q.fresh, p)
	return true
}

func (p defectPredicate) eligible(g PlanDefectGate) bool {
	if p.Class != "eligible" && (p.Class != "author" || slices.Contains(g.Approvals.Not, "author")) {
		return false
	}
	if len(p.Members) > 0 && (p.Principal != p.Identity.Subject || !identity.SubjectListed(p.Members, p.Principal, g.Forge) ||
		p.Listed == nil || !identity.ForgeVerifiedCredential(p.Credential)) {
		return false
	}
	if p.Listed != nil && !*p.Listed {
		return false
	}
	if p.MinPermission != "" {
		resolved, ok := identity.ParsePermission(p.Permission)
		if !ok || !resolved.AtLeast(identity.Permission(p.MinPermission)) {
			return false
		}
	}
	group := p.MemberOf != "" || len(p.Groups) > 0
	if group && p.Member == nil || p.Member != nil && !*p.Member {
		return false
	}
	needsResult := group || p.MinPermission != "" || len(p.Members) > 0
	return (p.Result == "satisfied" || (!needsResult && p.Result == "")) && *p.Eligible > 0
}

// Audit publication can lag a committed vote. Evaluate each witness against
// the complete fresh set, keeping the chain order intact for amendments.
// All fresh votes already matched the same effective predicate. For a forge
// recheck every possible subject outside that set could explain one unit of
// the aggregate. Only a proven count-only raise avoids this subtraction.
func (q defectQuorum) proven(g PlanDefectGate) bool {
	fresh, possible := len(q.fresh), len(q.possible)
	proven := false
	for _, p := range q.fresh {
		if *p.Eligible > possible || *p.Reached != (*p.Eligible >= p.Required) {
			return false
		}
		if !*p.Reached || fresh < p.Required {
			continue
		}
		if g.Escalated && !g.CountOnly && *p.Eligible-(possible-fresh) < p.Required {
			continue
		}
		proven = true
	}
	return proven
}
