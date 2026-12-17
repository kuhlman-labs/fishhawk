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
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/redaction"
)

const (
	planDefectWireLimit  = 65536
	planDefectFieldLimit = 12000
)

var errDefectTarget = errors.New("invalid plan reference")

// handlePlanDefect accepts outbound, advisory evidence only (ADR-165 D1).
// Only the transactional writer may spend the stage's single open slot.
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
	if errors.Is(err, run.ErrNotFound) || (err == nil && row == nil) {
		s.writeError(w, r, http.StatusNotFound, "run_not_found", "run not found", nil)
		return
	}
	if err != nil || row.ID != id {
		s.writeDefectError(w, r, err)
		return
	}
	// The account wrapper may have fallen through on a failed first read.
	if !s.enforceAccount(w, r, memberWrite, row) {
		return
	}
	auth := s.planDefectBearerPreflight(w, r, row, IdentityFrom(ctx))
	if auth == nil {
		return
	}
	writer, ok := s.cfg.RunRepo.(run.PlanDefectStore)
	if !ok || s.cfg.ArtifactRepo == nil || s.cfg.ApprovalRepo == nil || s.cfg.AuditRepo == nil {
		s.defectUnconfigured(w, r)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, planDefectWireLimit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.writeError(w, r, http.StatusRequestEntityTooLarge, "body_too_large", "report exceeds wire byte limit", nil)
		} else {
			s.invalidDefect(w, r, "body_read_failed")
		}
		return
	}
	raw, reason := decodeDefect(body)
	if reason != "" {
		if reason == "field_too_large" {
			s.writeError(w, r, http.StatusRequestEntityTooLarge, "plan_defect_field_too_large", "report field exceeds decoded byte limit", nil)
		} else {
			s.invalidDefect(w, r, reason)
		}
		return
	}
	pins := run.PlanDefectAuthority{RunID: id, StageID: auth.Binding.StageID, StageAttempt: auth.Binding.StageAttempt, BaseSHA: auth.Binding.BaseSHA, TokenID: auth.TokenID, Subject: auth.Subject}
	targets := run.PlanDefectTargets{Step: raw.Step}
	if raw.CriterionID != "" {
		targets.CriterionHash = sha256.Sum256([]byte(raw.CriterionID))
	}
	proof, err := s.proveDefect(ctx, row, pins, targets)
	if err != nil {
		s.writeDefectError(w, r, err)
		return
	}
	report, ok := sanitizeDefect(raw, auth.Bearer)
	if !ok {
		s.writeError(w, r, http.StatusBadRequest, "plan_defect_invalid_path", "relative evidence path required", nil)
		return
	}
	receipt, err := writer.AppendPlanDefect(ctx, run.PlanDefectAppendParams{Proof: proof, Report: report})
	if err != nil || receipt == nil {
		s.writeDefectError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusCreated, receipt)
}

func (s *Server) invalidDefect(w http.ResponseWriter, r *http.Request, reason string) {
	s.writeError(w, r, http.StatusBadRequest, "validation_failed", "invalid plan defect report", map[string]any{"reason": reason})
}

func (s *Server) defectUnconfigured(w http.ResponseWriter, r *http.Request) {
	s.writeError(w, r, http.StatusServiceUnavailable, "plan_defect_unconfigured", "report stores unavailable", nil)
}

func (s *Server) writeDefectError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errDefectTarget):
		s.invalidDefect(w, r, "invalid_target")
	case errors.Is(err, run.ErrPlanDefectAuthentication):
		s.writeError(w, r, http.StatusUnauthorized, "authentication_required", "agent token no longer active", nil)
	case errors.Is(err, run.ErrPlanDefectAuthority):
		s.writeError(w, r, http.StatusForbidden, "agent_token_required", "run-bound agent token required", nil)
	case errors.Is(err, run.ErrPlanDefectScope):
		s.writeError(w, r, http.StatusForbidden, "insufficient_scope", "plan defect reporting scope required", nil)
	case errors.Is(err, run.ErrPlanDefectAttemptMismatch):
		s.writePlanDefectAttemptMismatch(w, r)
	case errors.Is(err, run.ErrPlanDefectPlanUnavailable):
		s.writeError(w, r, http.StatusConflict, "plan_defect_plan_unavailable", "approved plan could not be verified", nil)
	case errors.Is(err, run.ErrPlanDefectBudgetExhausted):
		s.writeError(w, r, http.StatusUnprocessableEntity, "plan_defect_budget_exhausted", "stage already has a report", nil)
	default:
		s.writeError(w, r, http.StatusInternalServerError, "internal_error", "plan defect storage failed", nil)
	}
}

// Only a run without a plan stage may inherit. Stop at the first plan,
// including an unapproved or ambiguous one. The same pure proof checks the
// complete path and evidence here and again under the writer's locks.
func (s *Server) proveDefect(ctx context.Context, row *run.Run, auth run.PlanDefectAuthority, targets run.PlanDefectTargets) (*run.PlanDefectProof, error) {
	var snapshot run.PlanDefectSnapshot
	seen := make(map[uuid.UUID]bool)
	for {
		seen[row.ID] = true
		stages, err := s.cfg.RunRepo.ListStagesForRun(ctx, row.ID)
		if err != nil {
			return nil, err
		}
		snapshot.Lineage = append(snapshot.Lineage, run.PlanDefectRun{Run: row, Stages: stages})
		var gate *run.Stage
		for _, st := range stages {
			if st == nil || st.RunID != row.ID {
				return nil, run.ErrPlanDefectPlanUnavailable
			}
			if st.Type == run.StageTypePlan {
				if gate != nil {
					return nil, run.ErrPlanDefectPlanUnavailable
				}
				gate = st
			}
		}
		if gate != nil {
			snapshot.Artifacts, err = s.cfg.ArtifactRepo.ListForStage(ctx, gate.ID)
			if err != nil {
				return nil, err
			}
			snapshot.Approvals, err = s.cfg.ApprovalRepo.ListForStage(ctx, gate.ID)
			if err != nil {
				return nil, err
			}
			snapshot.Entries, err = s.cfg.AuditRepo.ListForRun(ctx, row.ID)
			if err != nil {
				return nil, err
			}
			return run.ProvePlanDefect(snapshot, auth, targets, run.PlanDefectPolicy{Gate: defectGate, Validate: validateDefectTargets})
		}
		if row.ParentRunID == nil || seen[*row.ParentRunID] || len(snapshot.Lineage) >= retryPlanChainDepth {
			return nil, run.ErrPlanDefectPlanUnavailable
		}
		parentID := *row.ParentRunID
		parent, err := s.clearanceInheritedRun(ctx, row, parentID)
		if errors.Is(err, run.ErrNotFound) || errors.Is(err, errClearanceScopeUnresolved) {
			return nil, run.ErrPlanDefectPlanUnavailable
		}
		if err != nil {
			return nil, err
		}
		// clearance allows visible NULL-account peers. Evidence requires an
		// exact match, even before reading the ancestor's stages.
		if parent.ID != parentID || parent.AccountID != row.AccountID {
			return nil, run.ErrPlanDefectPlanUnavailable
		}
		row = parent
	}
}

func defectGate(owner *run.Run) (run.PlanDefectGate, error) {
	approvals, err := approvalsForRun(owner, run.StageTypePlan)
	if errors.Is(err, errNoCachedWorkflowSpec) {
		return run.PlanDefectGate{}, nil
	}
	if err != nil {
		return run.PlanDefectGate{}, err
	}
	// A nil predicate alone doesn't distinguish a legacy approval from
	// a missing gate. Inspect the same pinned bytes for that distinction.
	parsed, err := spec.ParseBytes(owner.WorkflowSpec)
	if err != nil {
		return run.PlanDefectGate{}, err
	}
	plans, gates := 0, 0
	for _, st := range parsed.Workflows[owner.WorkflowID].Stages {
		if st.Type != spec.StageTypePlan {
			continue
		}
		plans++
		for _, g := range st.Gates {
			if g.Type == spec.GateTypeApproval {
				gates++
			}
		}
	}
	if plans != 1 || gates != 1 {
		return run.PlanDefectGate{}, run.ErrPlanDefectPlanUnavailable
	}
	return run.PlanDefectGate{Approvals: approvals, AllowComments: spec.VersionMajor(parsed.Version) < 2 && !commentGateNonLegacyApproval(parsed, owner.WorkflowID, run.StageTypePlan)}, nil
}

func validateDefectTargets(owner *run.Run, p *plan.Plan, decisions []*audit.Entry, targets run.PlanDefectTargets) error {
	pending, err := defectAmendments(p, decisions)
	if err != nil {
		return err
	}
	// This private receiver has no audit store. Only the generation's
	// matched, sequence-ordered approvals can contribute amendments.
	eff, err := new(Server).resolveEffectiveAcceptanceCriteria(context.Background(), owner.ID, p, pending)
	if err != nil {
		return run.ErrPlanDefectPlanUnavailable
	}
	if targets.Step != 0 {
		matches := 0
		for _, step := range p.Approach {
			if int64(step.Step) == targets.Step {
				matches++
			}
		}
		if matches != 1 {
			return errDefectTarget
		}
	}
	if targets.CriterionHash != [32]byte{} {
		matches := 0
		for _, c := range eff.Live {
			if sha256.Sum256([]byte(c.ID)) == targets.CriterionHash {
				matches++
			}
		}
		if matches != 1 {
			return errDefectTarget
		}
	}
	return nil
}

// The general acceptance resolver tolerates invalid or redundant historical
// rows. Refuse ambiguous amendments before passing this generation to it.
func defectAmendments(p *plan.Plan, decisions []*audit.Entry) ([]acceptanceCriteriaAmendment, error) {
	var pending []acceptanceCriteriaAmendment
	known := map[string]bool{} // present if declared, true while live
	for _, c := range p.Verification.AcceptanceCriteria {
		known[c.ID] = true
	}
	for _, d := range decisions {
		const key = "amend_acceptance_criteria"
		var payload map[string]jsontext.Value
		if jsonv2.Unmarshal(d.Payload, &payload) != nil {
			return nil, run.ErrPlanDefectPlanUnavailable
		}
		// The general reader matches names case-insensitively. A lookalike
		// must never silently disappear from this generation's fold.
		for name := range payload {
			if name != key && strings.EqualFold(name, key) {
				return nil, run.ErrPlanDefectPlanUnavailable
			}
		}
		amendments := payload[key]
		if amendments == nil {
			continue
		}
		var changes []acceptanceCriteriaAmendment
		// The report's byte budget does not apply to operator amendments.
		if defectWireCheck(amendments, len(amendments)) != "" ||
			jsonv2.Unmarshal(amendments, &changes, jsonv2.RejectUnknownMembers(true)) != nil || len(changes) == 0 {
			return nil, run.ErrPlanDefectPlanUnavailable
		}
		seen := map[string]bool{}
		for _, a := range changes {
			if seen[a.ID] || strings.TrimSpace(a.Reason) == "" {
				return nil, run.ErrPlanDefectPlanUnavailable
			}
			seen[a.ID] = true
			switch a.Action {
			case acceptanceAmendActionAdd:
				_, exists := known[a.ID]
				if exists || len(known) == 0 || !acceptanceCriterionIDRe.MatchString(a.ID) || strings.TrimSpace(a.Statement) == "" {
					return nil, run.ErrPlanDefectPlanUnavailable
				}
				known[a.ID] = true
			case acceptanceAmendActionRestate, acceptanceAmendActionRetire:
				if !known[a.ID] || (a.Action == acceptanceAmendActionRestate && strings.TrimSpace(a.Statement) == "") ||
					(a.Action == acceptanceAmendActionRetire && a.Statement != "") {
					return nil, run.ErrPlanDefectPlanUnavailable
				}
				known[a.ID] = a.Action != acceptanceAmendActionRetire
			case acceptanceAmendActionRetireScenario:
				if !isScenarioRow(a.ID) || a.ID == acceptanceScenarioIDPrefix || a.Statement != "" {
					return nil, run.ErrPlanDefectPlanUnavailable
				}
			default:
				return nil, run.ErrPlanDefectPlanUnavailable
			}
			pending = append(pending, a)
		}
	}
	return pending, nil
}

// Keep optional fields distinguishable from zero and empty values until
// variant checks are complete. No caller-supplied metadata is accepted.
type defectRequest struct {
	Step        *int64  `json:"step"`
	CriterionID *string `json:"criterion_id"`
	Assumption  string  `json:"assumption"`
	Remedy      string  `json:"remedy"`
	Evidence    []struct {
		Kind          string  `json:"kind"`
		Path          *string `json:"path"`
		StartLine     *int64  `json:"start_line"`
		EndLine       *int64  `json:"end_line"`
		Lines         *string `json:"lines"`
		Command       *string `json:"command"`
		ExitStatus    *int64  `json:"exit_status"`
		OutputExcerpt *string `json:"output_excerpt"`
	} `json:"evidence"`
}

// jsontext enforces unique decoded names and rejects unpaired surrogates
// before any lossy conversion. Inspect keys too for PostgreSQL-incompatible
// NUL. Count decoded value bytes, never escape spelling or rune count.
func defectWireCheck(body []byte, limit int) string {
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
			// v1 syntax accepts unpaired surrogates. Use it only to classify
			// a strict syntax rejection, never to obtain a decoded string.
			if json.Valid(body) {
				return "invalid_text"
			}
			return "invalid_json"
		}
		switch tok.Kind() {
		case 'n':
			return "null_member"
		case '"':
			value := tok.String()
			if strings.IndexByte(value, 0) >= 0 {
				return "invalid_text"
			}
			kind, count := dec.StackIndex(dec.StackDepth())
			name := kind == '{' && count%2 == 1
			if !name && len(value) > limit {
				return "field_too_large"
			}
		}
	}
}

func decodeDefect(body []byte) (*run.PlanDefectReport, string) {
	if reason := defectWireCheck(body, planDefectFieldLimit); reason != "" {
		return nil, reason
	}
	var req defectRequest
	// v2 uses exact member names, one document and strict integer grammar.
	if jsonv2.Unmarshal(body, &req, jsonv2.RejectUnknownMembers(true)) != nil {
		return nil, "invalid_report"
	}
	if req.Step == nil && req.CriterionID == nil {
		return nil, "missing_target"
	}
	raw := &run.PlanDefectReport{Assumption: req.Assumption}
	if req.Step != nil {
		if *req.Step <= 0 {
			return nil, "invalid_step"
		}
		raw.Step = *req.Step
	}
	if req.CriterionID != nil {
		if !acceptanceCriterionIDRe.MatchString(*req.CriterionID) {
			return nil, "invalid_criterion_id"
		}
		raw.CriterionID = *req.CriterionID
	}
	if strings.TrimSpace(req.Assumption) == "" {
		return nil, "invalid_assumption"
	}
	switch req.Remedy {
	case "scope":
		raw.Remedy = "scope"
	case "contract":
		raw.Remedy = "contract"
	case "criterion":
		raw.Remedy = "criterion"
	default:
		return nil, "invalid_remedy"
	}
	if len(req.Evidence) == 0 {
		return nil, "missing_evidence"
	}
	for _, item := range req.Evidence {
		switch item.Kind {
		case "path":
			if item.Path == nil || *item.Path == "" || item.StartLine == nil || item.EndLine == nil || item.Lines == nil ||
				*item.StartLine < 1 || *item.EndLine < *item.StartLine || item.Command != nil || item.ExitStatus != nil || item.OutputExcerpt != nil {
				return nil, "invalid_path_evidence"
			}
			raw.Evidence = append(raw.Evidence, run.PlanDefectEvidence{Kind: "path", Path: *item.Path, StartLine: *item.StartLine, EndLine: *item.EndLine, Lines: item.Lines})
		case "command":
			if item.Command == nil || strings.TrimSpace(*item.Command) == "" || item.ExitStatus == nil || item.OutputExcerpt == nil ||
				item.Path != nil || item.StartLine != nil || item.EndLine != nil || item.Lines != nil {
				return nil, "invalid_command_evidence"
			}
			raw.Evidence = append(raw.Evidence, run.PlanDefectEvidence{Kind: "command", Command: *item.Command, ExitStatus: item.ExitStatus, OutputExcerpt: item.OutputExcerpt})
		default:
			return nil, "invalid_kind"
		}
	}
	return raw, ""
}

const defectMarker = "[REDACTED:credential]"

var defectNative = redaction.Pattern{Name: "fishhawk", Regex: regexp.MustCompile(`fh[kmscor]_[A-Za-z0-9_-]{43}`), Replace: defectMarker}

// Collect intersections on the original spelling. Sequential substitutions
// can otherwise destroy the start of another secret and expose its suffix.
func scrubDefect(text string, known *redaction.KnownValues) string {
	input := []byte(text)
	shared, _ := redaction.RedactDefaultKnown(input, known)
	type span struct{ start, end int }
	var spans []span
	for _, pattern := range append(slices.Clone(redaction.DefaultPatterns), defectNative) {
		for offset := 0; offset < len(text); {
			pair := pattern.Regex.FindStringIndex(text[offset:])
			if pair == nil {
				break
			}
			match := span{offset + pair[0], offset + pair[1]}
			spans = append(spans, match)
			// Native bodies may themselves contain the start of a credential.
			offset = match.start + 1
		}
	}
	if len(spans) == 0 {
		return string(shared)
	}
	slices.SortFunc(spans, func(a, b span) int { return a.start - b.start })
	merged := spans[:0]
	for _, m := range spans {
		if n := len(merged); n > 0 && m.start < merged[n-1].end {
			merged[n-1].end = max(merged[n-1].end, m.end)
		} else {
			merged = append(merged, m)
		}
	}
	transformed, hits := known.Redact(input)
	if len(hits) == 0 && len(merged) == len(spans) {
		out, _ := redaction.Redact(shared, []redaction.Pattern{defectNative})
		return string(out)
	}
	// A known-value transform may be encoded (e.g. Basic auth). If splitting
	// at span boundaries changes it, we cannot safely attribute the bytes.
	var out, check bytes.Buffer
	gap := func(b []byte) {
		safe, _ := known.Redact(b)
		check.Write(safe)
		out.Write(safe)
	}
	start := 0
	for _, m := range merged {
		gap(input[start:m.start])
		covered, _ := known.Redact(input[m.start:m.end])
		check.Write(covered)
		out.WriteString(defectMarker)
		start = m.end
	}
	gap(input[start:])
	if !bytes.Equal(check.Bytes(), transformed) {
		return defectMarker
	}
	return out.String()
}

func sanitizeDefect(raw *run.PlanDefectReport, bearer string) (run.PlanDefectReport, bool) {
	known, _ := redaction.NewKnownValues(redaction.KnownValue{Name: "bearer", Value: bearer})
	clean := run.PlanDefectReport{Step: raw.Step, Remedy: raw.Remedy,
		CriterionID: scrubDefect(raw.CriterionID, known), Assumption: scrubDefect(raw.Assumption, known)}
	for _, e := range raw.Evidence {
		item := run.PlanDefectEvidence{Kind: e.Kind}
		if e.Kind == "path" {
			item.Path = scrubDefect(e.Path, known)
			item.Lines = new(scrubDefect(*e.Lines, known))
			item.StartLine, item.EndLine = e.StartLine, e.EndLine
			if !defectPathsAllowed(e.Path, item.Path) {
				return run.PlanDefectReport{}, false
			}
		} else {
			item.Command = scrubDefect(e.Command, known)
			item.ExitStatus = new(*e.ExitStatus)
			item.OutputExcerpt = new(scrubDefect(*e.OutputExcerpt, known))
		}
		clean.Evidence = append(clean.Evidence, item)
	}
	return clean, true
}

func defectPathsAllowed(original, stored string) bool {
	return defectRelativePath(original) && defectRelativePath(stored)
}

var defectRoot = regexp.MustCompile(`^(?:[a-zA-Z]:)?[/\\]`)

func defectRelativePath(path string) bool {
	if defectRoot.MatchString(path) {
		return false
	}
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return false
		}
	}
	return true
}
