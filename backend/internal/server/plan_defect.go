package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/escalation"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/redaction"
)

const (
	defectWireLimit   = 65536
	defectStringLimit = 12000
	defectOccupied    = "A report is already recorded for this stage. Ask an authorized operator to check the audit chain. A new token or another attempt cannot free this slot. Further reports for this stage are unavailable until report closure is supported."
)

var errDefectTarget = errors.New("invalid plan defect target")

// handlePlanDefect records advisory evidence only (ADR-165 D1).
func (s *Server) handlePlanDefect(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := uuid.Parse(r.PathValue("run_id"))
	if err != nil {
		s.invalidDefect(w, r, "invalid_run_id")
		return
	}
	if s.cfg.RunRepo == nil {
		s.defectUnconfigured(w, r)
		return
	}
	row, err := s.cfg.RunRepo.GetRun(ctx, id)
	switch {
	case errors.Is(err, run.ErrNotFound), err == nil && row == nil:
		s.writeError(w, r, http.StatusNotFound, "run_not_found", "run not found", nil)
		return
	case err != nil || row.ID != id:
		s.defectStorageError(w, r)
		return
	}
	// The wrapper can fall through on a failed read. Authorize the very
	// row whose account and lineage we will use for the proof.
	if !s.enforceAccount(w, r, memberWrite, row) {
		return
	}
	grant := s.planDefectBearerPreflight(w, r, row, IdentityFrom(ctx))
	if grant == nil {
		return
	}
	store, ok := s.cfg.RunRepo.(run.PlanDefectStore)
	if !ok || s.cfg.ArtifactRepo == nil || s.cfg.ApprovalRepo == nil || s.cfg.AuditRepo == nil {
		s.defectUnconfigured(w, r)
		return
	}
	request := s.readDefect(w, r)
	if request == nil {
		return
	}
	binding := grant.Binding
	// A free probe reserves nothing. Append repeats it after locking the run.
	spent, err := store.PlanDefectExistsForStage(ctx, id, binding.StageID, row.AccountID)
	if err != nil {
		s.defectStorageError(w, r)
		return
	}
	if spent {
		s.defectError(w, r, run.ErrPlanDefectBudgetExhausted)
		return
	}
	authority := run.PlanDefectAuthority{RunID: id, TokenID: grant.TokenID, Subject: grant.Subject,
		StageID: binding.StageID, StageAttempt: binding.StageAttempt, BaseSHA: binding.BaseSHA}
	proof, err := s.proveDefect(ctx, row, authority, request.targets())
	if err != nil {
		s.defectError(w, r, err)
		return
	}
	report, ok := request.sanitize(grant.Bearer)
	if !ok {
		s.writeError(w, r, http.StatusBadRequest, "plan_defect_invalid_path", "relative evidence path required", nil)
		return
	}
	receipt, err := store.AppendPlanDefect(ctx, run.PlanDefectAppendParams{Proof: proof, Report: report})
	if err != nil || receipt == nil {
		s.defectError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusCreated, receipt)
}

func (s *Server) defectStorageError(w http.ResponseWriter, r *http.Request) {
	s.writeError(w, r, http.StatusInternalServerError, "internal_error", "plan defect storage failed", nil)
}

func (s *Server) defectUnconfigured(w http.ResponseWriter, r *http.Request) {
	s.writeError(w, r, http.StatusServiceUnavailable, "plan_defect_unconfigured", "report stores unavailable", nil)
}

func (s *Server) invalidDefect(w http.ResponseWriter, r *http.Request, reason string) {
	s.writeError(w, r, http.StatusBadRequest, "validation_failed", "invalid plan defect report", map[string]any{"reason": reason})
}

func (s *Server) defectError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errDefectTarget):
		s.invalidDefect(w, r, "invalid_target")
	case errors.Is(err, run.ErrPlanDefectAttemptMismatch):
		s.writePlanDefectAttemptMismatch(w, r)
	case errors.Is(err, run.ErrPlanDefectPlanUnavailable):
		s.writeError(w, r, http.StatusConflict, "plan_defect_plan_unavailable", "approved plan could not be verified", nil)
	case errors.Is(err, run.ErrPlanDefectBudgetExhausted):
		s.writeError(w, r, http.StatusUnprocessableEntity, "plan_defect_budget_exhausted", defectOccupied, nil)
	case errors.Is(err, run.ErrPlanDefectAuthentication):
		s.writeError(w, r, http.StatusUnauthorized, "authentication_required", "agent token no longer active", nil)
	case errors.Is(err, run.ErrPlanDefectAuthority):
		s.writeError(w, r, http.StatusForbidden, "agent_token_required", "run-bound agent token required", nil)
	case errors.Is(err, run.ErrPlanDefectScope):
		s.writeError(w, r, http.StatusForbidden, "insufficient_scope", "plan defect reporting scope required", nil)
	default:
		s.defectStorageError(w, r)
	}
}

func (s *Server) proveDefect(ctx context.Context, row *run.Run, a run.PlanDefectAuthority, t run.PlanDefectTargets) (*run.PlanDefectProof, error) {
	snapshot, err := run.LoadPlanDefectSnapshot(ctx, row, run.PlanDefectReads{
		Parent: func(ctx context.Context, origin *run.Run, id uuid.UUID) (*run.Run, error) {
			parent, err := s.clearanceInheritedRun(ctx, origin, id)
			if errors.Is(err, errClearanceScopeUnresolved) || errors.Is(err, run.ErrNotFound) {
				return nil, run.ErrPlanDefectPlanUnavailable
			}
			// The loader also requires exact parent ID, repo and nullable tenant
			// before moving to the next stage list.
			return parent, err
		},
		Stages: s.cfg.RunRepo.ListStagesForRun, Artifacts: s.cfg.ArtifactRepo.ListForStage,
		Approvals: s.cfg.ApprovalRepo.ListForStage, Audit: s.cfg.AuditRepo.ListForRun,
	})
	if err != nil {
		return nil, err
	}
	return run.ProvePlanDefect(snapshot, a, t, run.PlanDefectPolicy{
		Gate: defectGate, Classify: actorKindForSubject, Validate: validateDefectTargets,
	})
}

// Match the original approval policy from the owner's pinned inputs.
// No repository, forge or request is reachable from the replay callbacks.
func defectGate(owner *run.Run, p *plan.Plan) (run.PlanDefectGate, error) {
	var gate run.PlanDefectGate
	base, err := approvalsForRun(owner, run.StageTypePlan)
	if errors.Is(err, errNoCachedWorkflowSpec) {
		return gate, nil // legacy API first vote, never a comment
	}
	if err != nil {
		return gate, err
	}
	parsed, err := spec.ParseBytes(owner.WorkflowSpec)
	if err != nil {
		return gate, err
	}
	return defectWorkflowGate(owner, p, parsed, base)
}

func defectWorkflowGate(owner *run.Run, p *plan.Plan, parsed *spec.Spec, base *spec.Approvals) (run.PlanDefectGate, error) {
	var gate run.PlanDefectGate
	wf := parsed.Workflows[owner.WorkflowID]
	plans, approvals := 0, 0
	for _, stage := range wf.Stages {
		if stage.Type == spec.StageTypePlan {
			plans++
			for _, g := range stage.Gates {
				if g.Type == spec.GateTypeApproval {
					approvals++
				}
			}
		}
	}
	if plans != 1 || approvals != 1 {
		return gate, run.ErrPlanDefectPlanUnavailable
	}
	gate.AllowComments = spec.VersionMajor(parsed.Version) < 2 && !commentGateNonLegacyApproval(parsed, owner.WorkflowID, run.StageTypePlan)
	if base == nil {
		return gate, nil
	}
	change := escalationAdmissionChange(owner)
	change.Paths = planGateScopePaths(p)
	fired, err := escalation.Evaluate(wf.Escalations, change)
	if err != nil {
		return gate, err
	}
	req := fired.Requirements
	effective := effectiveApprovals(base, req)
	gate.Approvals = base
	gate.Forge = observationForgeID(owner.InstallationRef)
	gate.EffectiveCount = effective.count
	gate.MinPermission = effective.minPermission
	if !req.IsZero() {
		gate.Escalated = true
		gate.EscalatedMemberOf = effective.memberOf
		// Count-time revalidation depends on what fired, even if the
		// resulting permission or groups equal the baseline.
		gate.CountOnly = defectCountOnly(req)
	}
	return gate, nil
}

func defectCountOnly(req spec.ComposedRequirements) bool {
	return req.Count != nil && req.MinPermission == "" && len(req.MemberOf) == 0
}

// ProvePlanDefect has already joined each decision once to the owner,
// gate, subject and final epoch, and pinned its actual sequence and bytes.
func validateDefectTargets(owner *run.Run, p *plan.Plan, decisions []*audit.Entry, t run.PlanDefectTargets) error {
	pending, err := defectAmendments(owner.ID, p, decisions)
	if err != nil {
		return err
	}
	// A fresh zero receiver makes the recorded-amendments reader inert,
	// including under the append locks. Pending provenance is intentionally zero.
	eff, err := new(Server).resolveEffectiveAcceptanceCriteria(context.Background(), owner.ID, p, pending)
	if err != nil {
		return run.ErrPlanDefectPlanUnavailable
	}
	if t.Step != 0 {
		count := 0
		for _, item := range p.Approach {
			if int64(item.Step) == t.Step {
				count++
			}
		}
		if count != 1 {
			return errDefectTarget
		}
	}
	if t.CriterionHash != [32]byte{} {
		count := 0
		for _, item := range eff.Live {
			if sha256.Sum256([]byte(item.ID)) == t.CriterionHash {
				count++
			}
		}
		if count != 1 {
			return errDefectTarget
		}
	}
	return nil
}

// Reject ambiguous histories before the tolerant canonical fold. The
// reservation map checks operation preconditions only, never target validity.
func defectAmendments(owner uuid.UUID, p *plan.Plan, decisions []*audit.Entry) ([]acceptanceCriteriaAmendment, error) {
	invalid := run.ErrPlanDefectPlanUnavailable
	reserved := make(map[string]bool) // true once retired, IDs cannot be reused
	for _, c := range p.Verification.AcceptanceCriteria {
		if _, exists := reserved[c.ID]; exists {
			return nil, invalid
		}
		reserved[c.ID] = false
	}
	var pending []acceptanceCriteriaAmendment
	for _, e := range decisions {
		changes, retired, ok := defectDecision(e.Payload)
		if !ok {
			return nil, invalid
		}
		seen := make(map[string]bool)
		for _, a := range changes {
			ended, exists := reserved[a.ID]
			if seen[a.ID] || ended || strings.TrimSpace(a.Reason) == "" {
				return nil, invalid
			}
			seen[a.ID] = true
			switch a.Action {
			case acceptanceAmendActionAdd:
				if exists || len(p.Verification.AcceptanceCriteria) == 0 || !acceptanceCriterionIDRe.MatchString(a.ID) || strings.TrimSpace(a.Statement) == "" {
					return nil, invalid
				}
				reserved[a.ID] = false
			case acceptanceAmendActionRestate:
				if !exists || strings.TrimSpace(a.Statement) == "" {
					return nil, invalid
				}
			case acceptanceAmendActionRetire:
				if !exists || a.Statement != "" {
					return nil, invalid
				}
				reserved[a.ID] = true
			case acceptanceAmendActionRetireScenario:
				if !isScenarioRow(a.ID) || strings.TrimSpace(strings.TrimPrefix(a.ID, acceptanceScenarioIDPrefix)) == "" || a.Statement != "" || len(retired) == 0 {
					return nil, invalid
				}
				record := retired[0]
				if record.ID != a.ID || record.Reason != a.Reason || record.RunID != owner.String() || record.PR == nil || *record.PR != 0 || record.RetiredAt.IsZero() {
					return nil, invalid
				}
				retired = retired[1:]
				reserved[a.ID] = true
				continue
			default:
				return nil, invalid
			}
			pending = append(pending, a)
		}
		if len(retired) != 0 {
			return nil, invalid
		}
	}
	return pending, nil
}

type defectRetirement struct {
	ID        string    `json:"id"`
	Reason    string    `json:"reason"`
	RunID     string    `json:"run_id"`
	PR        *int      `json:"pr"`
	RetiredAt time.Time `json:"retired_at"`
}

// Only accept keys emitted by writeApprovalAudit and writeSlashApprovalAudit.
// In particular, case aliases must never hide an edit from the exact decoder.
func defectDecision(payload []byte) ([]acceptanceCriteriaAmendment, []defectRetirement, bool) {
	var fields map[string]jsontext.Value
	if jsonv2.Unmarshal(payload, &fields) != nil {
		return nil, nil, false
	}
	for key := range fields {
		switch key {
		case "decision", "stage_id", "approver", "surface", "auth_method", "identity", "channel", "predicate_snapshot",
			"approver_github_login", "comment", "add_scope_files", "add_scope_files_to_slice", "move_scope_files_to_slice",
			"move_scope_files_resolved", "remove_scope_files", "scope_files_before", "scope_files_after", "binding_assertions",
			"amend_acceptance_criteria", "retired_scenarios", "claims_concern_ids", "claims_all_open_plan_concerns",
			"claims_all_open_plan_concerns_expanded", "delegated", "on_behalf_of", "on_behalf_of_basis", "captain_subject",
			"plan_artifact_id":
		default:
			return nil, nil, false
		}
	}
	var decision string
	if jsonv2.Unmarshal(fields["decision"], &decision) != nil || decision != "approve" {
		return nil, nil, false
	}
	var changes []acceptanceCriteriaAmendment
	var retired []defectRetirement
	if !defectList(fields["amend_acceptance_criteria"], &changes) || !defectList(fields["retired_scenarios"], &retired) {
		return nil, nil, false
	}
	return changes, retired, true
}

// The operator's recorded amendments have their own text budget.
func defectList[T any](value jsontext.Value, dst *[]T) bool {
	return value == nil || (defectJSON(value, len(value)) == "" && jsonv2.Unmarshal(value, dst, jsonv2.RejectUnknownMembers(true)) == nil && len(*dst) > 0)
}

// Pointers distinguish omitted fields from explicit zero and empty captures.
// Nulls are rejected at the token boundary before decoding.
type defectRequest struct {
	Step        *int64       `json:"step"`
	CriterionID *string      `json:"criterion_id"`
	Assumption  string       `json:"assumption"`
	Remedy      string       `json:"remedy"`
	Evidence    []defectItem `json:"evidence"`
}

type defectItem struct {
	Kind          string  `json:"kind"`
	Path          *string `json:"path"`
	StartLine     *int64  `json:"start_line"`
	EndLine       *int64  `json:"end_line"`
	Lines         *string `json:"lines"`
	Command       *string `json:"command"`
	ExitStatus    *int64  `json:"exit_status"`
	OutputExcerpt *string `json:"output_excerpt"`
}

func (s *Server) readDefect(w http.ResponseWriter, r *http.Request) *defectRequest {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, defectWireLimit))
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			s.writeError(w, r, http.StatusRequestEntityTooLarge, "body_too_large", "report exceeds wire byte limit", nil)
		} else {
			s.invalidDefect(w, r, "body_read_failed")
		}
		return nil
	}
	req, reason := decodeDefect(body)
	switch reason {
	case "":
		return req
	case "field_too_large":
		s.writeError(w, r, http.StatusRequestEntityTooLarge, "plan_defect_field_too_large", "report field exceeds decoded byte limit", nil)
	default:
		s.invalidDefect(w, r, reason)
	}
	return nil
}

func defectJSON(body []byte, limit int) string {
	if !utf8.Valid(body) {
		return "invalid_text"
	}
	dec := jsontext.NewDecoder(bytes.NewReader(body))
	for {
		tok, err := dec.ReadToken()
		if err == io.EOF {
			return ""
		}
		if err != nil {
			if errors.Is(err, jsontext.ErrDuplicateName) {
				return "duplicate_member"
			}
			// v1 accepts isolated surrogate escapes. Use it solely to classify
			// these strict decoder failures, never for the decoded values.
			if json.Valid(body) {
				return "invalid_text"
			}
			return "invalid_json"
		}
		switch tok.Kind() {
		case 'n':
			return "null_member"
		case '"':
			str := tok.String()
			if strings.ContainsRune(str, 0) {
				return "invalid_text"
			}
			container, n := dec.StackIndex(dec.StackDepth())
			key := container == '{' && n%2 == 1
			if !key && len(str) > limit {
				return "field_too_large"
			}
		}
	}
}

func decodeDefect(body []byte) (*defectRequest, string) {
	if reason := defectJSON(body, defectStringLimit); reason != "" {
		return nil, reason
	}
	var req defectRequest
	if jsonv2.Unmarshal(body, &req, jsonv2.RejectUnknownMembers(true)) != nil {
		return nil, "invalid_report"
	}
	switch {
	case req.Step == nil && req.CriterionID == nil:
		return nil, "missing_target"
	case req.Step != nil && *req.Step < 1:
		return nil, "invalid_step"
	case req.CriterionID != nil && !acceptanceCriterionIDRe.MatchString(*req.CriterionID):
		return nil, "invalid_criterion_id"
	case strings.TrimSpace(req.Assumption) == "":
		return nil, "invalid_assumption"
	}
	switch req.Remedy {
	case "scope":
		req.Remedy = "scope"
	case "contract":
		req.Remedy = "contract"
	case "criterion":
		req.Remedy = "criterion"
	default:
		return nil, "invalid_remedy"
	}
	if len(req.Evidence) == 0 {
		return nil, "missing_evidence"
	}
	for _, e := range req.Evidence {
		switch e.Kind {
		case "path":
			if e.Path == nil || *e.Path == "" || e.StartLine == nil || e.EndLine == nil || e.Lines == nil ||
				*e.StartLine <= 0 || *e.EndLine < *e.StartLine || e.Command != nil || e.OutputExcerpt != nil || e.ExitStatus != nil {
				return nil, "invalid_path_evidence"
			}
		case "command":
			if e.Command == nil || strings.TrimSpace(*e.Command) == "" || e.OutputExcerpt == nil || e.ExitStatus == nil ||
				e.Path != nil || e.Lines != nil || e.StartLine != nil || e.EndLine != nil {
				return nil, "invalid_command_evidence"
			}
		default:
			return nil, "invalid_kind"
		}
	}
	return &req, ""
}

func (req *defectRequest) targets() run.PlanDefectTargets {
	var t run.PlanDefectTargets
	if req.Step != nil {
		t.Step = *req.Step
	}
	if req.CriterionID != nil {
		t.CriterionHash = sha256.Sum256([]byte(*req.CriterionID))
	}
	return t
}

func (req *defectRequest) sanitize(bearer string) (run.PlanDefectReport, bool) {
	known, _ := redaction.NewKnownValues(redaction.KnownValue{Name: "bearer", Value: bearer})
	report := run.PlanDefectReport{Remedy: req.Remedy, Assumption: scrubDefect(req.Assumption, known)}
	if req.Step != nil {
		report.Step = *req.Step
	}
	if req.CriterionID != nil {
		report.CriterionID = scrubDefect(*req.CriterionID, known)
	}
	for _, e := range req.Evidence {
		var item run.PlanDefectEvidence
		if e.Kind == "path" {
			item.Kind = "path"
			item.Path = new(scrubDefect(*e.Path, known))
			if !defectPathsAllowed(*e.Path, *item.Path) {
				return run.PlanDefectReport{}, false
			}
			item.StartLine, item.EndLine = new(*e.StartLine), new(*e.EndLine)
			item.Lines = new(scrubDefect(*e.Lines, known))
		} else {
			item.Kind = "command"
			item.Command = new(scrubDefect(*e.Command, known))
			item.ExitStatus = new(*e.ExitStatus)
			item.OutputExcerpt = new(scrubDefect(*e.OutputExcerpt, known))
		}
		report.Evidence = append(report.Evidence, item)
	}
	return report, true
}

var defectUnsafePath = regexp.MustCompile(`^(?:[A-Za-z]:)?[/\\]|(?:^|[/\\])\.\.(?:[/\\]|$)`)

func defectPathsAllowed(original, stored string) bool {
	return !defectUnsafePath.MatchString(original) && !defectUnsafePath.MatchString(stored)
}

const defectMarker = "[REDACTED:credential]"

var nativeCredential = regexp.MustCompile(`fh[kmscor]_[A-Za-z0-9_-]{43}`)

// Find every start on the original input. A substitution can destroy the
// prefix of a second (even same-family) credential embedded in the first.
func scrubDefect(text string, known *redaction.KnownValues) string {
	input := []byte(text)
	shared, _ := redaction.RedactDefaultKnown(input, known)
	type span struct{ lo, hi int }
	var spans []span
	collect := func(re *regexp.Regexp) {
		for offset := 0; offset < len(input); {
			loc := re.FindIndex(input[offset:])
			if loc == nil {
				break
			}
			spans = append(spans, span{offset + loc[0], offset + loc[1]})
			offset += loc[0] + 1
		}
	}
	collect(nativeCredential)
	for _, pattern := range redaction.DefaultPatterns {
		collect(pattern.Regex)
	}
	if len(spans) == 0 {
		return string(shared)
	}
	slices.SortFunc(spans, func(a, b span) int { return a.lo - b.lo })
	merged := spans[:0]
	for _, m := range spans {
		if n := len(merged); n > 0 && merged[n-1].hi > m.lo {
			merged[n-1].hi = max(merged[n-1].hi, m.hi)
		} else {
			merged = append(merged, m)
		}
	}
	// Keep the shared library's native markers on disjoint matches.
	transformed, hits := known.Redact(input)
	if len(hits) == 0 && len(merged) == len(spans) {
		return nativeCredential.ReplaceAllString(string(shared), defectMarker)
	}
	// Preserve known-value encodings in the gaps. If a transform straddles
	// a boundary (e.g. encoded Basic auth), discard the whole ambiguous field.
	var out, check bytes.Buffer
	gap := func(part []byte) {
		clean, _ := known.Redact(part)
		check.Write(clean)
		out.Write(clean)
	}
	pos := 0
	for _, m := range merged {
		gap(input[pos:m.lo])
		covered, _ := known.Redact(input[m.lo:m.hi])
		check.Write(covered)
		out.WriteString(defectMarker)
		pos = m.hi
	}
	gap(input[pos:])
	if !bytes.Equal(transformed, check.Bytes()) {
		return defectMarker
	}
	return out.String()
}
