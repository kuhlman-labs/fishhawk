package server

// ADR-156 operator merge window REST verbs (#5753, slice 4):
//
//	POST /v0/repos/{owner}/{name}/merge-windows                       (open)
//	POST /v0/repos/{owner}/{name}/merge-windows/{window_id}/release   (release)
//
// Both are operator verbs with merge_run's run-queue authority (write:runs;
// a delegated operator-agent token holds it and is admitted). The rungs run
// before any write: 401 anonymous, 403 run_token_forbidden, 403
// insufficient_scope, the cookie member-write role bound (approval condition
// C5), 403 repo_forbidden, 400 validation_failed, 503 when the window
// capability is not wired. A watch seat never reaches them: neither route is
// on the watch-seat allow-list, so the auth middleware's fenceWatchSeat
// answers 403 watch_route_forbidden. docs/merge-queue.md § "Operator merge
// window" is the contract.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pglock"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// Merge-window request bounds: a per-request bound override is 60..86400
// seconds (X4); reason is operator text stored as data, at most 256 bytes on
// one line with no control characters (approval condition C10).
const (
	mergeWindowMinBoundSeconds = 60
	mergeWindowMaxBoundSeconds = 86400
	mergeWindowMaxReasonBytes  = 256
	mergeWindowMaxBaseRefBytes = 255
	mergeWindowMaxBodyBytes    = 4 << 10
)

// scopeMergeWindowWrite is the verbs' scope: merge_run's run-queue authority,
// which a delegated operator-agent token holds.
const scopeMergeWindowWrite = "write:runs"

// Merge-window window states on the wire.
const (
	mergeWindowStateWaiting  = "waiting"
	mergeWindowStateInEffect = "in_effect"
	mergeWindowStateClosed   = "closed"
)

// mergeWindowOpenRequest is the open body: exactly these fields.
type mergeWindowOpenRequest struct {
	BaseRef          string  `json:"base_ref"`
	PRNumber         int64   `json:"pr_number"`
	WaitBoundSeconds *int64  `json:"wait_bound_seconds,omitempty"`
	OpenBoundSeconds *int64  `json:"open_bound_seconds,omitempty"`
	Reason           *string `json:"reason,omitempty"`
}

// mergeWindowReleaseRequest is the release body (it may be empty).
type mergeWindowReleaseRequest struct {
	Reason *string `json:"reason,omitempty"`
}

// mergeWindowView is one window on the wire: the open / release responses
// and the queue read's merge_window block. last_forge_error is sanitised on
// every render (X8a egress), whatever path wrote the row.
type mergeWindowView struct {
	WindowID         string     `json:"window_id"`
	Repo             string     `json:"repo"`
	BaseRef          string     `json:"base_ref"`
	PRNumber         int64      `json:"pr_number"`
	PRURL            string     `json:"pr_url"`
	State            string     `json:"state"`
	OpenedBy         string     `json:"opened_by"`
	OpenedAt         time.Time  `json:"opened_at"`
	AgeSeconds       int64      `json:"age_seconds"`
	EffectiveAt      *time.Time `json:"effective_at,omitempty"`
	WaitPagedAt      *time.Time `json:"wait_paged_at,omitempty"`
	WaitBoundSeconds int64      `json:"wait_bound_seconds"`
	OpenBoundSeconds int64      `json:"open_bound_seconds"`
	LastForgeError   string     `json:"last_forge_error,omitempty"`
	LastForgeErrorAt *time.Time `json:"last_forge_error_at,omitempty"`
	ClosedAt         *time.Time `json:"closed_at,omitempty"`
	CloseReason      string     `json:"close_reason,omitempty"`
	ClosedBy         string     `json:"closed_by,omitempty"`
	MergeCommitSHA   string     `json:"merge_commit_sha,omitempty"`
}

// mergeWindowOpenResponse is the open verb's 201 body: the window plus the
// take-effect blockers the immediate TryTakeEffect saw (empty when it took
// effect at once).
type mergeWindowOpenResponse struct {
	mergeWindowView
	Blockers []string `json:"blockers"`
}

// mergeWindowReleaseResponse is the release verb's 200 body. Released is
// false when the window had already closed (idempotent).
type mergeWindowReleaseResponse struct {
	Released bool            `json:"released"`
	Window   mergeWindowView `json:"window"`
}

// mergeWindowViewOf projects w at now.
func mergeWindowViewOf(w mergequeue.MergeWindow, now time.Time) mergeWindowView {
	v := mergeWindowView{
		WindowID: w.ID.String(), Repo: w.Repo, BaseRef: w.BaseRef, PRNumber: w.PRNumber, PRURL: w.PRURL,
		OpenedBy: w.OpenedBy, OpenedAt: w.OpenedAt.UTC(), EffectiveAt: utcPtr(w.EffectiveAt),
		WaitPagedAt:      utcPtr(w.WaitPagedAt),
		WaitBoundSeconds: int64(w.WaitBound / time.Second), OpenBoundSeconds: int64(w.OpenBound / time.Second),
		LastForgeErrorAt: utcPtr(w.LastForgeErrorAt), ClosedAt: utcPtr(w.ClosedAt),
		CloseReason: w.CloseReason, ClosedBy: w.ClosedBy, MergeCommitSHA: w.MergeCommitSHA,
	}
	if w.LastForgeError != "" {
		v.LastForgeError = sanitizeForgeReadDetail("", w.LastForgeError) // ADR-156 X8a egress sanitise
	}
	switch {
	case w.ClosedAt != nil:
		v.State = mergeWindowStateClosed
	case w.EffectiveAt != nil:
		v.State = mergeWindowStateInEffect
	default:
		v.State = mergeWindowStateWaiting
	}
	if age := now.Sub(w.OpenedAt); age > 0 {
		v.AgeSeconds = int64(age / time.Second)
	}
	return v
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// mergeWindowRepoInstallation resolves the repository's GitHub App
// installation for the open verb. A package var only as a test seam.
var mergeWindowRepoInstallation = func(ctx context.Context, s *Server, repo forge.RepoRef) (forge.CredentialScope, error) {
	id, err := s.cfg.GitHub.GetRepoInstallation(ctx, repo)
	if err != nil {
		return forge.CredentialScope{}, err
	}
	return forge.FromGitHubInstallationID(id), nil
}

// mergeWindowAuthorize runs the shared rungs of both verbs, all before any
// write, and answers the caller's account ("" untenanted) and repository.
func (s *Server) mergeWindowAuthorize(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	id := IdentityFrom(r.Context())
	if id.IsAnonymous() {
		s.writeError(w, r, http.StatusUnauthorized, "authentication_required",
			"an authenticated token is required", nil)
		return "", "", false
	}
	if isRunBoundSubject(id.Subject) {
		s.writeError(w, r, http.StatusForbidden, "run_token_forbidden",
			"a run-bound agent token may not open or release a merge window; it is an operator action", nil)
		return "", "", false
	}
	if !s.requireWriteScope(w, r, scopeMergeWindowWrite) {
		return "", "", false
	}
	// Cookie role-bounding with the non-run helper pattern (approval
	// condition C5; watch_seat.go watchMemberWrite).
	if !s.enforceAccount(w, r, memberWrite, &run.Run{}) {
		return "", "", false
	}
	repo := r.PathValue("owner") + "/" + r.PathValue("name")
	if !s.enforceRepoVisibility(w, r, repo) {
		return "", "", false
	}
	acct, ok := s.callerAccountUUID(w, r)
	if !ok {
		return "", "", false
	}
	account := ""
	if acct != nil {
		account = acct.String()
	}
	return account, repo, true
}

// mergeWindowCapabilityOr503 answers the wired window store, or writes 503
// merge_queue_unconfigured (no window-capable queue store, or the C3 wiring
// refusal, under which fishhawkd does not boot at all).
func (s *Server) mergeWindowCapabilityOr503(w http.ResponseWriter, r *http.Request) (mergequeue.MergeWindowStore, bool) {
	if s.mergeWindows == nil {
		msg := "operator merge windows require the postgres merge-queue store"
		if s.mergeWindowWiringErr != nil {
			msg = "operator merge windows are unavailable: the merge-window wiring is invalid; see the server log"
		}
		s.writeError(w, r, http.StatusServiceUnavailable, "merge_queue_unconfigured", msg, nil)
		return nil, false
	}
	return s.mergeWindows.store, true
}

// validMergeWindowReason refuses a reason over 256 bytes, spanning lines or
// carrying a control character (approval condition C10).
func validMergeWindowReason(reason *string) error {
	if reason == nil {
		return nil
	}
	if len(*reason) > mergeWindowMaxReasonBytes {
		return fmt.Errorf("reason must be at most %d bytes", mergeWindowMaxReasonBytes)
	}
	if !utf8.ValidString(*reason) {
		return errors.New("reason must be valid UTF-8")
	}
	for _, c := range *reason {
		if unicode.IsControl(c) { // ADR-156 C10 single-line operator text
			return errors.New("reason must be a single line with no control characters")
		}
	}
	return nil
}

// validMergeWindowBaseRef refuses an empty, oversized or control-bearing base
// ref.
func validMergeWindowBaseRef(ref string) bool {
	if ref == "" || len(ref) > mergeWindowMaxBaseRefBytes || strings.TrimSpace(ref) != ref {
		return false
	}
	for _, c := range ref {
		if unicode.IsControl(c) || c == ' ' {
			return false
		}
	}
	return true
}

// resolveMergeWindowBound answers the per-request override when given, else
// the configured default (Config.MergeWindow*Bound, else the built-in
// default; X4).
func resolveMergeWindowBound(override *int64, configured time.Duration) time.Duration {
	if override != nil {
		return time.Duration(*override) * time.Second
	}
	return configured
}

func mergeWindowBoundValid(v *int64) bool {
	return v == nil || (*v >= mergeWindowMinBoundSeconds && *v <= mergeWindowMaxBoundSeconds)
}

// mergeWindowReasonExtra is the audit payload extra carrying the operator's
// reason as data.
func mergeWindowReasonExtra(reason *string) map[string]any {
	if reason == nil || *reason == "" {
		return nil
	}
	return map[string]any{"operator_reason": *reason}
}

// handleOpenMergeWindow serves POST /v0/repos/{owner}/{name}/merge-windows.
func (s *Server) handleOpenMergeWindow(w http.ResponseWriter, r *http.Request) {
	account, repo, ok := s.mergeWindowAuthorize(w, r)
	if !ok {
		return
	}
	var req mergeWindowOpenRequest
	if !s.decodeMergeWindowBody(w, r, &req, false) {
		return
	}
	switch {
	case !validMergeWindowBaseRef(req.BaseRef):
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"base_ref is required: a branch name of at most 255 bytes with no whitespace or control characters",
			map[string]any{"field": "base_ref"})
		return
	case req.PRNumber <= 0:
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"pr_number must be a positive pull-request number", map[string]any{"field": "pr_number"})
		return
	case !mergeWindowBoundValid(req.WaitBoundSeconds):
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			fmt.Sprintf("wait_bound_seconds must be %d..%d", mergeWindowMinBoundSeconds, mergeWindowMaxBoundSeconds),
			map[string]any{"field": "wait_bound_seconds"})
		return
	case !mergeWindowBoundValid(req.OpenBoundSeconds):
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			fmt.Sprintf("open_bound_seconds must be %d..%d", mergeWindowMinBoundSeconds, mergeWindowMaxBoundSeconds),
			map[string]any{"field": "open_bound_seconds"})
		return
	}
	if err := validMergeWindowReason(req.Reason); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", err.Error(), map[string]any{"field": "reason"})
		return
	}
	store, ok := s.mergeWindowCapabilityOr503(w, r)
	if !ok {
		return
	}
	if s.cfg.GitHub == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "merge_window_forge_unsupported",
			"operator merge windows read the named pull request through the GitHub App; this deployment wires none", nil)
		return
	}
	waitBound := resolveMergeWindowBound(req.WaitBoundSeconds, s.mergeWindowWaitBound())
	openBound := resolveMergeWindowBound(req.OpenBoundSeconds, s.mergeWindowOpenBound())

	ctx := r.Context()
	repoRef := forge.RepoRef{Owner: r.PathValue("owner"), Name: r.PathValue("name")}
	inst, err := mergeWindowRepoInstallation(ctx, s, repoRef)
	if err != nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "merge_window_forge_unavailable",
			"resolving the repository installation failed; retry shortly",
			map[string]any{"error": sanitizeForgeReadDetail("forge_read_failed", err.Error())})
		return
	}
	pr, err := s.cfg.GitHub.GetPullRequest(ctx, inst, repoRef, int(req.PRNumber))
	if err == nil && pr == nil {
		err = errors.New("the forge returned no pull request")
	}
	if err != nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "merge_window_forge_unavailable",
			"reading the named pull request failed; retry shortly",
			map[string]any{"error": sanitizeForgeReadDetail("forge_read_failed", err.Error())})
		return
	}
	if pr.Merged || pr.State != "open" {
		s.writeError(w, r, http.StatusConflict, "merge_window_pr_not_open",
			"the named pull request is merged or closed; a merge window names an open pull request",
			map[string]any{"pr_number": req.PRNumber, "merged": pr.Merged})
		return
	}
	if pr.BaseRef != req.BaseRef {
		s.writeError(w, r, http.StatusConflict, "merge_window_pr_base_mismatch",
			"the named pull request targets a different base than base_ref",
			map[string]any{"pr_number": req.PRNumber, "base_ref": req.BaseRef, "pr_base_ref": pr.BaseRef})
		return
	}

	id := IdentityFrom(ctx)
	base := mergequeue.Base{AccountID: account, Repo: repo, BaseRef: req.BaseRef}
	win, err := store.OpenMergeWindow(ctx, mergequeue.OpenWindowRequest{
		Base: base, PRNumber: req.PRNumber,
		PRURL:        fmt.Sprintf("https://github.com/%s/pull/%d", repo, req.PRNumber),
		Installation: inst, OpenedBy: id.Subject, WaitBound: waitBound, OpenBound: openBound,
		PRNumberOf: func(u string) int { return parsePRNumberFromURL(&u) },
		Record:     s.mergeWindowOpenedRecord(actorKindForSubject(id.Subject), id.Subject, mergeWindowReasonExtra(req.Reason)),
	})
	switch {
	case errors.Is(err, mergequeue.ErrMergeWindowExists):
		s.writeError(w, r, http.StatusConflict, "merge_window_exists",
			"a merge window already stands on this base; release it or wait for it to close",
			map[string]any{"base_ref": req.BaseRef})
		return
	case errors.Is(err, mergequeue.ErrMergeWindowPRHasRun):
		s.writeError(w, r, http.StatusConflict, "merge_window_pr_has_run",
			"the named pull request belongs to a run; merge it through the run (merge_run), not a window",
			map[string]any{"pr_number": req.PRNumber})
		return
	case errors.Is(err, mergequeue.ErrInvalidRequest):
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", err.Error(), nil)
		return
	case err != nil:
		s.cfg.Logger.Warn("merge window open failed", "repo", repo, "base_ref", req.BaseRef, "error", err.Error())
		s.writeError(w, r, http.StatusInternalServerError, "internal_error", "opening the merge window failed", nil)
		return
	}
	resp := mergeWindowOpenResponse{Blockers: []string{}}
	res, terr := s.mergeWindowTryTakeEffect(ctx, win.ID)
	if terr == nil && res.Window.ID == win.ID {
		win = res.Window
		if names := res.Blockers.Names(); names != nil {
			resp.Blockers = names
		}
	}
	resp.mergeWindowView = mergeWindowViewOf(win, time.Now())
	s.writeJSON(w, r, http.StatusCreated, resp)
}

// handleReleaseMergeWindow serves POST
// /v0/repos/{owner}/{name}/merge-windows/{window_id}/release. Any operator
// passing the rungs may release any window in its account and repository,
// not only the opener (the deliberate W10 trust decision; docs/merge-queue.md).
func (s *Server) handleReleaseMergeWindow(w http.ResponseWriter, r *http.Request) {
	account, repo, ok := s.mergeWindowAuthorize(w, r)
	if !ok {
		return
	}
	winID, err := uuid.Parse(r.PathValue("window_id"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", "window_id must be a valid UUID",
			map[string]any{"field": "window_id"})
		return
	}
	var req mergeWindowReleaseRequest
	if !s.decodeMergeWindowBody(w, r, &req, true) {
		return
	}
	if err := validMergeWindowReason(req.Reason); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", err.Error(), map[string]any{"field": "reason"})
		return
	}
	store, ok := s.mergeWindowCapabilityOr503(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	id := IdentityFrom(ctx)
	win, released, err := store.ReleaseMergeWindow(ctx, winID, mergequeue.Base{AccountID: account, Repo: repo}, id.Subject,
		s.mergeWindowReleasedRecord(actorKindForSubject(id.Subject), id.Subject, mergeWindowReasonExtra(req.Reason)))
	switch {
	case errors.Is(err, mergequeue.ErrMergeWindowNotFound):
		s.writeError(w, r, http.StatusNotFound, "merge_window_not_found",
			"no merge window with this id exists in this repository", map[string]any{"window_id": winID.String()})
		return
	case err != nil:
		s.cfg.Logger.Warn("merge window release failed", "repo", repo, "window_id", winID.String(), "error", err.Error())
		s.writeError(w, r, http.StatusInternalServerError, "internal_error", "releasing the merge window failed", nil)
		return
	}
	if released {
		// Admission resumes onto the current tip at once.
		s.pumpMergeCandidateQueueDetached(pglock.Detach(ctx), win.Base())
	}
	s.writeJSON(w, r, http.StatusOK, mergeWindowReleaseResponse{Released: released, Window: mergeWindowViewOf(win, time.Now())})
}

// decodeMergeWindowBody decodes a bounded body with unknown fields refused;
// allowEmpty admits an absent or empty body (release).
func (s *Server) decodeMergeWindowBody(w http.ResponseWriter, r *http.Request, v any, allowEmpty bool) bool {
	if r.Body == nil {
		if allowEmpty {
			return true
		}
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", "a JSON request body is required", nil)
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, mergeWindowMaxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if allowEmpty && errors.Is(err, io.EOF) {
			return true
		}
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body is not valid JSON, is too large, or contains unknown fields", nil)
		return false
	}
	if dec.More() {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed", "request body must be one JSON object", nil)
		return false
	}
	return true
}
