package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
)

// CategoryReleasePublished is the audit category the publish endpoint appends
// to the release run's chain after it sets the GitHub Release body + asset
// (E33.3 / #1588). Free-form audit category (no CHECK constraint, no central
// enum), so it needs no migration. It is an INTERNAL audit kind with no
// issue-comment surface — see docs/issue-comment-surfaces.md.
const CategoryReleasePublished = "release_published"

// CategoryReleasePublishPartial is appended when a publish to a MUTABLE Release
// fails at or after its first asset write (#4521): the release-notes.md asset
// may be changed or absent. A row newer than the tag's last release_published
// row makes the next publish rewrite instead of answering a content-hash no-op.
// INTERNAL like release_published; no issue-comment surface.
const CategoryReleasePublishPartial = "release_publish_partial"

// releaseNotesAssetName is the FIXED asset name the publish integration uses on
// every invocation (binding approval condition). A fixed name is what lets a
// publish to a mutable Release replace the asset in place (delete-by-name then
// upload).
const releaseNotesAssetName = "release-notes.md"

// releaseNotesAssetContentType is the media type the markdown asset is uploaded
// with.
const releaseNotesAssetContentType = "text/markdown"

// releaseAssetSkipImmutable is the asset_skipped_reason recorded and returned
// when the Release is immutable, so its assets are locked (#4521).
const releaseAssetSkipImmutable = "release_immutable"

// releasePublishPartialAppendTimeout bounds the release_publish_partial append,
// which runs detached from the request context.
const releasePublishPartialAppendTimeout = 5 * time.Second

// The failed-step enum: details.publish_step on a publish failure, and `step` on
// a release_publish_partial row (which never carries audit_append).
const (
	releaseStepAssetDelete = "asset_delete"
	releaseStepAssetUpload = "asset_upload"
	releaseStepBodyUpdate  = "body_update"
	releaseStepAuditAppend = "audit_append"
)

// releaseAssetSkipReason returns why the publish must not touch the Release's
// assets, or "" when the release-notes asset is managed.
func releaseAssetSkipReason(rel *githubclient.Release) string {
	if rel.Immutable {
		return releaseAssetSkipImmutable
	}
	return ""
}

// hasReleaseNotesAsset reports whether the Release carries the fixed-name asset.
func hasReleaseNotesAsset(rel *githubclient.Release) bool {
	for _, a := range rel.Assets {
		if a.Name == releaseNotesAssetName {
			return true
		}
	}
	return false
}

// releasePublisher is the narrow GitHub surface the publish handler needs: the
// installation lookup + the three Release write operations + asset delete. The
// production *githubclient.Client satisfies it directly; tests inject a fake so
// the path runs offline. Mirrors the releaseNotesResolverOverride seam.
type releasePublisher interface {
	GetRepoInstallation(ctx context.Context, repo githubclient.RepoRef) (int64, error)
	GetReleaseByTag(ctx context.Context, scope forge.CredentialScope, repo githubclient.RepoRef, tag string) (*githubclient.Release, error)
	UpdateReleaseBody(ctx context.Context, scope forge.CredentialScope, repo githubclient.RepoRef, releaseID int64, body string) error
	DeleteReleaseAsset(ctx context.Context, scope forge.CredentialScope, repo githubclient.RepoRef, assetID int64) error
	UploadReleaseAsset(ctx context.Context, scope forge.CredentialScope, repo githubclient.RepoRef, releaseID int64, name, contentType string, data []byte) error
}

// releasePublishRequest is the JSON body of POST /v0/releases/publish. repo +
// tag identify the published GitHub Release; artifact_id names the persisted
// release_notes artifact whose markdown becomes the Release body + asset;
// run_id + stage_id key the release_published audit entry on the release run's
// chain (run_id is required — AppendChained needs a non-nil RunID; stage_id is
// optional).
type releasePublishRequest struct {
	Repo       string `json:"repo"`
	Tag        string `json:"tag"`
	RunID      string `json:"run_id"`
	StageID    string `json:"stage_id"`
	ArtifactID string `json:"artifact_id"`
}

// releasePublishResponse is the 200 body: the release URL + tag + source
// artifact + content hash, published/idempotent flags distinguishing a real
// publish from a no-op re-invoke, and whether the release-notes asset is
// managed on this Release (with the reason when it is not).
type releasePublishResponse struct {
	ReleaseURL         string `json:"release_url"`
	Tag                string `json:"tag"`
	ArtifactID         string `json:"artifact_id"`
	ContentHash        string `json:"content_hash"`
	Published          bool   `json:"published"`
	Idempotent         bool   `json:"idempotent"`
	Asset              bool   `json:"asset"`
	AssetSkippedReason string `json:"asset_skipped_reason,omitempty"`
}

// handleReleasePublish implements POST /v0/releases/publish (E33.3 / #1588,
// ADR-051 option B, publish half): given a published GitHub Release (by tag)
// and a persisted release_notes artifact, it sets the Release body to the
// persisted notes markdown and, on a mutable Release, attaches the notes as a
// fixed-name markdown asset via the App installation token, then records a
// release_published audit entry on the release run's chain.
//
// An immutable Release (#4521) has locked assets and an editable body: the
// handler makes no asset call, PATCHes the body only, and records and returns
// asset:false with asset_skipped_reason:"release_immutable".
//
// On a mutable Release the asset is replaced FIRST (delete-by-name then upload)
// and the body PATCH runs LAST, so a failed asset call leaves the body
// unchanged. The asset itself may then be changed or absent, and a failed body
// PATCH leaves the new asset beside a body that was not confirmed updated. Both
// are 502 release_publish_failed and append release_publish_partial; a retry
// rewrites. The one failure that lands after the body changed is the
// release_published append (500 release_publish_audit_failed).
//
// Idempotency keys on CONTENT HASH (binding approval condition): a re-invoke is
// a no-op only when the desired notes hash equals the last recorded
// release_published hash AND the live Release body already hashes to the
// desired notes. On a mutable Release it additionally requires the fixed-name
// asset to be present and no release_publish_partial row for the tag newer than
// its last release_published row on this run's chain.
//
// Auth mirrors handleReleaseNotesPersist exactly: anonymous → 401; an
// authenticated bearer token additionally requires write:runs → 403; a cookie
// session (empty TokenID) is not scope-gated. A new endpoint, so no existing
// token is tightened (auth-change impact inventory empty). No App permission
// change: the Releases REST endpoints are covered by the App's existing
// contents:write grant (ADR-051 accepted-condition 3, confirmed on #1588).
func (s *Server) handleReleasePublish(w http.ResponseWriter, r *http.Request) {
	id := IdentityFrom(r.Context())
	if id.IsAnonymous() {
		s.writeError(w, r, http.StatusUnauthorized, "authentication_required",
			"an authenticated token is required", nil)
		return
	}
	if id.TokenID != "" && !hasScope(id, "write:runs") {
		s.writeError(w, r, http.StatusForbidden, "insufficient_scope",
			"token is missing required scope: write:runs",
			map[string]any{"required_scope": "write:runs"})
		return
	}
	if !s.releasePublishConfigured(w, r) {
		return
	}

	var req releasePublishRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"request body must be valid JSON",
			map[string]any{"error": err.Error()})
		return
	}
	repo := strings.TrimSpace(req.Repo)
	tag := strings.TrimSpace(req.Tag)
	runIDRaw := strings.TrimSpace(req.RunID)
	stageIDRaw := strings.TrimSpace(req.StageID)
	artifactIDRaw := strings.TrimSpace(req.ArtifactID)
	if missing := firstMissingPublishParam(repo, tag, runIDRaw, artifactIDRaw); missing != "" {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"repo, tag, run_id, and artifact_id are required",
			map[string]any{"field": missing})
		return
	}
	runID, err := uuid.Parse(runIDRaw)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"run_id must be a valid UUID",
			map[string]any{"field": "run_id", "got": runIDRaw})
		return
	}
	artifactID, err := uuid.Parse(artifactIDRaw)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"artifact_id must be a valid UUID",
			map[string]any{"field": "artifact_id", "got": artifactIDRaw})
		return
	}
	var stageID *uuid.UUID
	if stageIDRaw != "" {
		parsed, err := uuid.Parse(stageIDRaw)
		if err != nil {
			s.writeError(w, r, http.StatusBadRequest, "validation_failed",
				"stage_id must be a valid UUID when provided",
				map[string]any{"field": "stage_id", "got": stageIDRaw})
			return
		}
		stageID = &parsed
	}

	// Load the persisted release_notes artifact and decode its markdown.
	art, err := s.cfg.ArtifactRepo.Get(r.Context(), artifactID)
	if err != nil {
		if errors.Is(err, artifact.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "artifact_not_found",
				"no artifact with that id",
				map[string]any{"artifact_id": artifactID.String()})
			return
		}
		s.writeError(w, r, http.StatusInternalServerError, "release_publish_failed",
			"load release_notes artifact failed",
			map[string]any{"error": err.Error(), "artifact_id": artifactID.String()})
		return
	}
	if art.Kind != artifact.KindReleaseNotes {
		s.writeError(w, r, http.StatusConflict, "artifact_wrong_kind",
			"artifact is not a release_notes artifact",
			map[string]any{"artifact_id": artifactID.String(), "kind": string(art.Kind)})
		return
	}
	var content releaseNotesContent
	if err := json.Unmarshal(art.Content, &content); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "release_publish_failed",
			"decode release_notes artifact content failed",
			map[string]any{"error": err.Error(), "artifact_id": artifactID.String()})
		return
	}
	markdown := content.Markdown
	desiredHash := sha256Hex([]byte(markdown))

	// Resolve the GitHub publisher + the App installation for the repo.
	pub := s.releasePublisher()
	owner, name, ok := splitRepoFullName(repo)
	if !ok {
		s.writeError(w, r, http.StatusBadRequest, "validation_failed",
			"repo must be owner/name",
			map[string]any{"field": "repo", "got": repo})
		return
	}
	repoRef := githubclient.RepoRef{Owner: owner, Name: name}
	instID, err := pub.GetRepoInstallation(r.Context(), repoRef)
	if err != nil {
		if errors.Is(err, githubclient.ErrNotInstalled) {
			s.writeError(w, r, http.StatusServiceUnavailable, "github_app_not_installed",
				"the GitHub App is not installed on the target repo",
				map[string]any{"repo": repo})
			return
		}
		s.writeError(w, r, http.StatusBadGateway, "installation_resolution_failed",
			"could not resolve the GitHub App installation for the target repo",
			map[string]any{"error": err.Error()})
		return
	}

	scope := forge.FromGitHubInstallationID(instID)
	rel, err := pub.GetReleaseByTag(r.Context(), scope, repoRef, tag)
	if err != nil {
		if errors.Is(err, githubclient.ErrNotFound) {
			s.writeError(w, r, http.StatusNotFound, "release_not_found",
				"no published GitHub Release for that tag",
				map[string]any{"repo": repo, "tag": tag})
			return
		}
		s.writeError(w, r, http.StatusBadGateway, "release_lookup_failed",
			"could not look up the GitHub Release",
			map[string]any{"error": err.Error()})
		return
	}

	skipReason := releaseAssetSkipReason(rel)
	assetManaged := skipReason == ""

	// Content-hash idempotency (binding approval condition). The recorded and
	// body hashes say nothing about a managed asset that a later, failed publish
	// of other notes deleted or replaced, so a managed asset must also be
	// present and settled.
	history := s.releasePublishHistory(r.Context(), runID, tag)
	bodyHash := sha256Hex([]byte(rel.Body))
	assetEstablished := !assetManaged || (!history.assetUnsettled && hasReleaseNotesAsset(rel))
	if history.publishedHash == desiredHash && bodyHash == desiredHash && assetEstablished {
		s.writeJSON(w, r, http.StatusOK, releasePublishResponse{
			ReleaseURL:         rel.HTMLURL,
			Tag:                tag,
			ArtifactID:         artifactID.String(),
			ContentHash:        desiredHash,
			Published:          false,
			Idempotent:         true,
			Asset:              assetManaged,
			AssetSkippedReason: skipReason,
		})
		return
	}

	attempt := releasePublishAttempt{
		runID:        runID,
		stageID:      stageID,
		tag:          tag,
		releaseURL:   rel.HTMLURL,
		artifactID:   artifactID.String(),
		contentHash:  desiredHash,
		assetManaged: assetManaged,
	}

	// A managed asset is replaced BEFORE the body PATCH: delete any existing
	// copy by name, then upload the current markdown. A failure here returns
	// with the body untouched.
	if assetManaged {
		for _, a := range rel.Assets {
			if a.Name != releaseNotesAssetName {
				continue
			}
			if err := pub.DeleteReleaseAsset(r.Context(), scope, repoRef, a.ID); err != nil {
				s.failReleasePublish(w, r, attempt, releaseStepAssetDelete, err)
				return
			}
			attempt.assetDeleted = true
		}
		if err := pub.UploadReleaseAsset(r.Context(), scope, repoRef, rel.ID,
			releaseNotesAssetName, releaseNotesAssetContentType, []byte(markdown)); err != nil {
			s.failReleasePublish(w, r, attempt, releaseStepAssetUpload, err)
			return
		}
		attempt.assetReplaced = true
	}

	// The body PATCH runs last.
	if err := pub.UpdateReleaseBody(r.Context(), scope, repoRef, rel.ID, markdown); err != nil {
		s.failReleasePublish(w, r, attempt, releaseStepBodyUpdate, err)
		return
	}

	// Record the release_published audit entry on the run's chain. Durable
	// before response: an append failure is a 500, not a silent success.
	systemKind := audit.ActorSystem
	published := map[string]any{
		"tag":          tag,
		"release_url":  rel.HTMLURL,
		"artifact_id":  artifactID.String(),
		"content_hash": desiredHash,
		"asset":        assetManaged,
	}
	if skipReason != "" {
		published["asset_skipped_reason"] = skipReason
	}
	payload, _ := json.Marshal(published)
	if _, err := s.cfg.AuditRepo.AppendChained(r.Context(), audit.ChainAppendParams{
		RunID:     runID,
		StageID:   stageID,
		Timestamp: time.Now().UTC(),
		Category:  CategoryReleasePublished,
		ActorKind: &systemKind,
		Payload:   payload,
	}); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "release_publish_audit_failed",
			"record release_published audit entry failed",
			map[string]any{"error": err.Error(), "run_id": runID.String(), "publish_step": releaseStepAuditAppend})
		return
	}

	s.writeJSON(w, r, http.StatusOK, releasePublishResponse{
		ReleaseURL:         rel.HTMLURL,
		Tag:                tag,
		ArtifactID:         artifactID.String(),
		ContentHash:        desiredHash,
		Published:          true,
		Idempotent:         false,
		Asset:              assetManaged,
		AssetSkippedReason: skipReason,
	})
}

// releasePublishAttempt is what one publish has done to the Release so far, plus
// the identifiers a release_publish_partial row records.
type releasePublishAttempt struct {
	runID       uuid.UUID
	stageID     *uuid.UUID
	tag         string
	releaseURL  string
	artifactID  string
	contentHash string

	assetManaged  bool // false on an immutable Release: no asset call is made
	assetDeleted  bool // a prior fixed-name asset was removed
	assetReplaced bool // the new asset was uploaded
}

// failReleasePublish answers the 502 for a failed GitHub write at step. When the
// asset is managed it first records release_publish_partial, because the asset
// may have changed (an errored call can still have applied). The append is
// detached from the request context, so a client disconnect that failed the
// GitHub call does not also drop the row.
func (s *Server) failReleasePublish(w http.ResponseWriter, r *http.Request, a releasePublishAttempt, step string, cause error) {
	details := map[string]any{"error": cause.Error(), "publish_step": step}
	var msg string
	switch {
	case step != releaseStepBodyUpdate:
		msg = "replace release-notes asset failed; the Release body was not modified, but the release-notes.md asset may be changed or absent. Retry the publish; an immutable Release refuses asset changes"
		details["body_modified"] = false
		details["asset_deleted"] = a.assetDeleted
	case a.assetReplaced:
		msg = "update GitHub Release body failed after the release-notes.md asset was replaced. Retry the publish to rewrite both"
		details["asset_replaced"] = true
	default:
		msg = "update GitHub Release body failed; no asset was touched. Retry the publish"
		details["asset_replaced"] = false
	}

	if a.assetManaged {
		systemKind := audit.ActorSystem
		payload, _ := json.Marshal(map[string]any{
			"tag":            a.tag,
			"release_url":    a.releaseURL,
			"artifact_id":    a.artifactID,
			"content_hash":   a.contentHash,
			"step":           step,
			"asset_deleted":  a.assetDeleted,
			"asset_replaced": a.assetReplaced,
		})
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), releasePublishPartialAppendTimeout)
		defer cancel()
		_, err := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
			RunID:     a.runID,
			StageID:   a.stageID,
			Timestamp: time.Now().UTC(),
			Category:  CategoryReleasePublishPartial,
			ActorKind: &systemKind,
			Payload:   payload,
		})
		details["partial_state_recorded"] = err == nil
		if err != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelError, "record release_publish_partial audit entry failed",
				slog.String("run_id", a.runID.String()),
				slog.String("tag", a.tag),
				slog.String("step", step),
				slog.String("error", err.Error()),
			)
		}
	}

	s.writeError(w, r, http.StatusBadGateway, "release_publish_failed", msg, details)
}

// releasePublisher returns the test override when set, else the production
// GitHub client (which satisfies the interface). Returns nil only when neither
// is configured — releasePublishConfigured guards against that before the
// handler dereferences the result.
func (s *Server) releasePublisher() releasePublisher {
	if s.releasePublisherOverride != nil {
		return s.releasePublisherOverride
	}
	if s.cfg.GitHub == nil {
		return nil
	}
	return s.cfg.GitHub
}

// releasePublishConfigured writes a 503 and returns false when a dependency the
// publish handler needs (artifact repo, audit repo, or a GitHub publisher) is
// nil — the nil-dependency fail-closed posture the sibling handlers share. Runs
// AFTER the auth ladder so an anonymous caller on an unconfigured server still
// gets 401 rather than leaking configuration state.
func (s *Server) releasePublishConfigured(w http.ResponseWriter, r *http.Request) bool {
	if s.cfg.ArtifactRepo == nil || s.cfg.AuditRepo == nil || s.releasePublisher() == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "release_publish_unconfigured",
			"release-publish endpoint requires artifact + audit repositories and a configured GitHub client", nil)
		return false
	}
	return true
}

// releasePublishState is what the run's chain records about earlier publishes.
type releasePublishState struct {
	// publishedHash is the content_hash of the most recent release_published
	// row, or "".
	publishedHash string
	// assetUnsettled is true when a release_publish_partial row for the tag is
	// newer than the tag's last release_published row.
	assetUnsettled bool
}

// releasePublishHistory reads releasePublishState from the run's chain (ListForRun
// is sequence-ordered). A failed lookup returns the zero value, whose empty hash
// forces a rewrite rather than a wrongful no-op.
func (s *Server) releasePublishHistory(ctx context.Context, runID uuid.UUID, tag string) releasePublishState {
	var state releasePublishState
	entries, err := s.cfg.AuditRepo.ListForRun(ctx, runID)
	if err != nil {
		return state
	}
	for _, e := range entries {
		if e.Category != CategoryReleasePublished && e.Category != CategoryReleasePublishPartial {
			continue
		}
		var p struct {
			Tag         string `json:"tag"`
			ContentHash string `json:"content_hash"`
		}
		if json.Unmarshal(e.Payload, &p) != nil {
			continue
		}
		if e.Category == CategoryReleasePublishPartial {
			if p.Tag == tag {
				state.assetUnsettled = true
			}
			continue
		}
		if p.ContentHash != "" {
			state.publishedHash = p.ContentHash
		}
		if p.Tag == tag {
			state.assetUnsettled = false
		}
	}
	return state
}

// firstMissingPublishParam returns the name of the first empty required field,
// or "" when all are present.
func firstMissingPublishParam(repo, tag, runID, artifactID string) string {
	switch {
	case repo == "":
		return "repo"
	case tag == "":
		return "tag"
	case runID == "":
		return "run_id"
	case artifactID == "":
		return "artifact_id"
	default:
		return ""
	}
}
