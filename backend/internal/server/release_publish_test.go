package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// --- fakes for the release-publish path (offline: artifact load -> GitHub
// round-trip -> audit append) ---

// fakePublisherAsset mirrors a stored GitHub Release asset with its bytes, so a
// test can assert the replaced asset carries the new content.
type fakePublisherAsset struct {
	id      int64
	name    string
	content []byte
}

// fakeReleasePublisher is the offline stand-in for the production GitHub client
// on the publish path. Pointer receiver so body/asset mutations persist across
// the two handler invocations an idempotency test drives.
type fakeReleasePublisher struct {
	mu sync.Mutex

	instID     int64
	installErr error
	getErr     error
	notFound   bool // GetReleaseByTag returns ErrNotFound

	releaseID int64
	htmlURL   string
	body      string
	assets    []fakePublisherAsset
	// omitDigest reports assets with no digest.
	omitDigest bool

	updateErr error
	deleteErr error
	uploadErr error
	// uploadLeavesAsset makes a failing upload still store the asset: an
	// errored call that applied server-side.
	uploadLeavesAsset bool
	onUpload          func()

	// immutable mirrors GitHub's immutable Release: the flag is reported and
	// every asset call is refused before any other effect.
	immutable         bool
	refusedAssetCalls int
	// calls is the ordered log of attempted writes (delete, upload, patch).
	calls []string

	patchCalls  int
	deleteCalls int
	uploadCalls int
	nextAssetID int64
}

func (f *fakeReleasePublisher) GetRepoInstallation(_ context.Context, _ githubclient.RepoRef) (int64, error) {
	if f.installErr != nil {
		return 0, f.installErr
	}
	return f.instID, nil
}

func (f *fakeReleasePublisher) GetReleaseByTag(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef, tag string) (*githubclient.Release, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	if f.notFound {
		return nil, githubclient.ErrNotFound
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	assets := make([]githubclient.ReleaseAsset, 0, len(f.assets))
	for _, a := range f.assets {
		digest := ""
		if !f.omitDigest {
			digest = "sha256:" + sha256Hex(a.content)
		}
		assets = append(assets, githubclient.ReleaseAsset{ID: a.id, Name: a.name, Digest: digest})
	}
	return &githubclient.Release{ID: f.releaseID, TagName: tag, Body: f.body, HTMLURL: f.htmlURL, Immutable: f.immutable, Assets: assets}, nil
}

var errImmutableReleaseAsset = errors.New("HTTP 422: cannot modify assets of an immutable release")

func (f *fakeReleasePublisher) UpdateReleaseBody(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef, _ int64, body string) error {
	f.calls = append(f.calls, "patch")
	if f.updateErr != nil {
		return f.updateErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patchCalls++
	f.body = body
	return nil
}

func (f *fakeReleasePublisher) DeleteReleaseAsset(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef, assetID int64) error {
	f.calls = append(f.calls, "delete")
	if f.immutable {
		f.refusedAssetCalls++
		return errImmutableReleaseAsset
	}
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls++
	kept := f.assets[:0:0]
	for _, a := range f.assets {
		if a.id != assetID {
			kept = append(kept, a)
		}
	}
	f.assets = kept
	return nil
}

func (f *fakeReleasePublisher) UploadReleaseAsset(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef, _ int64, name, _ string, data []byte) error {
	f.calls = append(f.calls, "upload")
	if f.immutable {
		f.refusedAssetCalls++
		return errImmutableReleaseAsset
	}
	if f.onUpload != nil {
		f.onUpload()
	}
	if f.uploadErr != nil && !f.uploadLeavesAsset {
		return f.uploadErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploadCalls++
	f.nextAssetID++
	f.assets = append(f.assets, fakePublisherAsset{id: 1000 + f.nextAssetID, name: name, content: append([]byte(nil), data...)})
	return f.uploadErr
}

// assetByName returns the stored asset with the given name (and whether found).
func (f *fakeReleasePublisher) assetByName(name string) (fakePublisherAsset, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.assets {
		if a.name == name {
			return a, true
		}
	}
	return fakePublisherAsset{}, false
}

// fakeChainAuditRepo records AppendChained entries and returns them from
// ListForRun, so the content-hash idempotency read (lastReleasePublishedHash)
// resolves offline.
type fakeChainAuditRepo struct {
	audit.BaseFake
	mu         sync.Mutex
	entries    []*audit.Entry
	appendErr  error
	listErr    error
	appendSeen []audit.ChainAppendParams
	// partialAppendErr fails only the release_publish_partial append.
	partialAppendErr error
}

func (f *fakeChainAuditRepo) AppendChained(ctx context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.appendErr != nil {
		return nil, f.appendErr
	}
	if f.partialAppendErr != nil && p.Category == CategoryReleasePublishPartial {
		return nil, f.partialAppendErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.appendSeen = append(f.appendSeen, p)
	e := &audit.Entry{
		ID:        uuid.New(),
		Sequence:  int64(len(f.entries) + 1),
		RunID:     &p.RunID,
		StageID:   p.StageID,
		Timestamp: p.Timestamp,
		Category:  p.Category,
		ActorKind: p.ActorKind,
		Payload:   p.Payload,
	}
	f.entries = append(f.entries, e)
	return e, nil
}

func (f *fakeChainAuditRepo) ListForRun(_ context.Context, runID uuid.UUID) ([]*audit.Entry, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*audit.Entry
	for _, e := range f.entries {
		if e.RunID != nil && *e.RunID == runID {
			out = append(out, e)
		}
	}
	return out, nil
}

// publishHarness wires a Server over the fake run + artifact + audit repos and
// the fake publisher, plus a seeded run, stage, and release_notes artifact.
type publishHarness struct {
	t          *testing.T
	server     *Server
	runRepo    *approvalRunRepo
	artRepo    *fakeArtifactRepo
	auditRepo  *fakeChainAuditRepo
	publisher  *fakeReleasePublisher
	artifactID uuid.UUID
	runID      uuid.UUID
	stageID    uuid.UUID
	markdown   string
}

func newPublishHarness(t *testing.T, markdown string, pub *fakeReleasePublisher) *publishHarness {
	t.Helper()
	runID := uuid.New()
	stageID := uuid.New()
	runRepo := newApprovalRunRepo()
	runRepo.runs[runID] = &run.Run{
		ID:    runID,
		Repo:  "kuhlman-labs/fishhawk",
		State: run.StateRunning,
	}
	runRepo.stages[stageID] = &run.Stage{
		ID:    stageID,
		RunID: runID,
		Type:  run.StageTypeDeploy,
		State: run.StageStateRunning,
	}
	artRepo := newFakeArtifactRepo()
	content, _ := json.Marshal(releaseNotesContent{
		Repo: "kuhlman-labs/fishhawk", From: "v0.1.0", To: "v0.2.0", Markdown: markdown,
	})
	created, err := artRepo.Create(context.Background(), artifact.CreateParams{
		StageID:     stageID,
		Kind:        artifact.KindReleaseNotes,
		Content:     content,
		ContentHash: sha256Hex(content),
	})
	if err != nil {
		t.Fatalf("seed artifact: %v", err)
	}
	auditRepo := &fakeChainAuditRepo{}
	s := New(Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      runRepo,
		ArtifactRepo: artRepo,
		AuditRepo:    auditRepo,
	})
	s.releasePublisherOverride = pub
	return &publishHarness{
		t:          t,
		server:     s,
		runRepo:    runRepo,
		artRepo:    artRepo,
		auditRepo:  auditRepo,
		publisher:  pub,
		artifactID: created.ID,
		runID:      runID,
		stageID:    stageID,
		markdown:   markdown,
	}
}

// post builds a publish request with the harness's ids and the supplied identity
// decorator, and runs the handler.
func (h *publishHarness) post(reqBody string, decorate func(*http.Request) *http.Request) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/releases/publish", strings.NewReader(reqBody))
	rec := httptest.NewRecorder()
	h.server.handleReleasePublish(rec, decorate(req))
	return rec
}

func (h *publishHarness) validBody() string {
	b, _ := json.Marshal(releasePublishRequest{
		Repo: "kuhlman-labs/fishhawk", Tag: "v0.2.0",
		RunID: h.runID.String(), ArtifactID: h.artifactID.String(),
	})
	return string(b)
}

// appended returns the recorded appends of one category.
func (h *publishHarness) appended(category string) []audit.ChainAppendParams {
	var out []audit.ChainAppendParams
	for _, p := range h.auditRepo.appendSeen {
		if p.Category == category {
			out = append(out, p)
		}
	}
	return out
}

// jsonObject decodes raw into an untyped map, so a test asserts the wire keys
// rather than a Go struct's tags.
func jsonObject(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, raw)
	}
	return m
}

// assertKeys asserts each want key has that value; a nil want means the key must
// be absent.
func assertKeys(t *testing.T, what string, got, want map[string]any) {
	t.Helper()
	for k, w := range want {
		v, present := got[k]
		switch {
		case w == nil && present:
			t.Errorf("%s: key %q = %v, want absent", what, k, v)
		case w != nil && v != w:
			t.Errorf("%s: key %q = %v (present %v), want %v", what, k, v, present, w)
		}
	}
}

// assertPublishFailure asserts the SHIPPED 502 body: the code, and the details
// that survive the 5xx allow-list.
func assertPublishFailure(t *testing.T, rec *httptest.ResponseRecorder, want map[string]any) {
	t.Helper()
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502:\n%s", rec.Code, rec.Body.String())
	}
	var env errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	if env.Error.Code != "release_publish_failed" {
		t.Errorf("code = %q, want release_publish_failed", env.Error.Code)
	}
	assertKeys(t, "details", env.Error.Details, want)
	assertKeys(t, "details", env.Error.Details, map[string]any{"error": nil})
}

// assertAssetBeforePatch asserts the ordered write log.
func assertAssetBeforePatch(t *testing.T, pub *fakeReleasePublisher, want ...string) {
	t.Helper()
	if !slices.Equal(pub.calls, want) {
		t.Errorf("write order = %v, want %v", pub.calls, want)
	}
}

// TestReleasePublish_HappyPath crosses every layer: artifact load -> GitHub
// round-trip -> audit append. It asserts the Release body is set to the notes
// markdown, the markdown asset is uploaded, and a release_published audit row
// carries the content_hash.
func TestReleasePublish_HappyPath(t *testing.T) {
	md := "# Release v0.2.0\n\n- assemble release evidence\n"
	pub := &fakeReleasePublisher{instID: 77, releaseID: 555, body: "stale body",
		htmlURL: "https://github.com/kuhlman-labs/fishhawk/releases/tag/v0.2.0"}
	h := newPublishHarness(t, md, pub)

	rec := h.post(h.validBody(), withReleaseOperator)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", rec.Code, rec.Body.String())
	}
	var resp releasePublishResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.Published || resp.Idempotent {
		t.Errorf("flags = %+v, want published:true idempotent:false", resp)
	}
	if resp.ContentHash != sha256Hex([]byte(md)) {
		t.Errorf("content_hash = %q, want %q", resp.ContentHash, sha256Hex([]byte(md)))
	}
	if resp.ReleaseURL != pub.htmlURL {
		t.Errorf("release_url = %q", resp.ReleaseURL)
	}

	assertKeys(t, "response", jsonObject(t, rec.Body.Bytes()),
		map[string]any{"asset": true, "asset_skipped_reason": nil})
	assertAssetBeforePatch(t, pub, "upload", "patch")
	// Body set to the notes markdown.
	if pub.body != md {
		t.Errorf("release body = %q, want the notes markdown", pub.body)
	}
	// Markdown asset uploaded with the fixed name + markdown content.
	asset, ok := pub.assetByName(releaseNotesAssetName)
	if !ok {
		t.Fatalf("no %s asset uploaded", releaseNotesAssetName)
	}
	if string(asset.content) != md {
		t.Errorf("asset content = %q, want the notes markdown", asset.content)
	}
	// release_published audit row carrying the content_hash.
	if len(h.auditRepo.appendSeen) != 1 {
		t.Fatalf("audit appends = %d, want 1", len(h.auditRepo.appendSeen))
	}
	got := h.auditRepo.appendSeen[0]
	assertKeys(t, "release_published payload", jsonObject(t, got.Payload),
		map[string]any{"asset": true, "asset_skipped_reason": nil})
	if got.Category != CategoryReleasePublished {
		t.Errorf("category = %q, want %q", got.Category, CategoryReleasePublished)
	}
	if got.RunID != h.runID {
		t.Errorf("run_id = %s, want %s", got.RunID, h.runID)
	}
	if got.ActorKind == nil || *got.ActorKind != audit.ActorSystem {
		t.Errorf("actor kind = %v, want system", got.ActorKind)
	}
	var payload struct {
		Tag         string `json:"tag"`
		ReleaseURL  string `json:"release_url"`
		ArtifactID  string `json:"artifact_id"`
		ContentHash string `json:"content_hash"`
	}
	if err := json.Unmarshal(got.Payload, &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if payload.ContentHash != sha256Hex([]byte(md)) || payload.Tag != "v0.2.0" ||
		payload.ArtifactID != h.artifactID.String() || payload.ReleaseURL != pub.htmlURL {
		t.Errorf("payload = %+v", payload)
	}
}

// TestReleasePublish_IdempotentReinvoke pins the content-hash no-op: after a
// first publish, a second identical call PATCHes/uploads nothing, returns
// idempotent:true, and appends no second audit row (the done-means test that a
// mere asset-name-presence check would wrongly let publish again).
func TestReleasePublish_IdempotentReinvoke(t *testing.T) {
	md := "# Release v0.2.0\n\nnotes\n"
	pub := &fakeReleasePublisher{instID: 77, releaseID: 555, body: "stale",
		htmlURL: "https://github.com/kuhlman-labs/fishhawk/releases/tag/v0.2.0"}
	h := newPublishHarness(t, md, pub)

	if rec := h.post(h.validBody(), withReleaseOperator); rec.Code != http.StatusOK {
		t.Fatalf("first publish status = %d:\n%s", rec.Code, rec.Body.String())
	}
	patchAfterFirst, uploadAfterFirst := pub.patchCalls, pub.uploadCalls

	rec := h.post(h.validBody(), withReleaseOperator)
	if rec.Code != http.StatusOK {
		t.Fatalf("reinvoke status = %d:\n%s", rec.Code, rec.Body.String())
	}
	var resp releasePublishResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Published || !resp.Idempotent {
		t.Errorf("flags = %+v, want published:false idempotent:true", resp)
	}
	if pub.patchCalls != patchAfterFirst {
		t.Errorf("patch calls = %d, want unchanged %d (no-op reinvoke)", pub.patchCalls, patchAfterFirst)
	}
	if pub.uploadCalls != uploadAfterFirst {
		t.Errorf("upload calls = %d, want unchanged %d (no-op reinvoke)", pub.uploadCalls, uploadAfterFirst)
	}
	if len(h.auditRepo.appendSeen) != 1 {
		t.Errorf("audit appends = %d, want 1 (no second row on no-op)", len(h.auditRepo.appendSeen))
	}
}

// TestReleasePublish_StaleAssetReplaced pins the binding stale-asset case: an
// existing asset with the fixed name but DIFFERENT content is replaced, so
// after publish the asset carries the new content and release_published records
// the new hash.
func TestReleasePublish_StaleAssetReplaced(t *testing.T) {
	md := "# Release v0.2.0\n\nfresh notes\n"
	pub := &fakeReleasePublisher{
		instID: 77, releaseID: 555, body: "old body that differs",
		htmlURL: "https://github.com/kuhlman-labs/fishhawk/releases/tag/v0.2.0",
		assets:  []fakePublisherAsset{{id: 9001, name: releaseNotesAssetName, content: []byte("STALE asset content")}},
	}
	h := newPublishHarness(t, md, pub)

	rec := h.post(h.validBody(), withReleaseOperator)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d:\n%s", rec.Code, rec.Body.String())
	}
	if pub.deleteCalls != 1 {
		t.Errorf("delete calls = %d, want 1 (stale asset deleted before re-upload)", pub.deleteCalls)
	}
	asset, ok := pub.assetByName(releaseNotesAssetName)
	if !ok {
		t.Fatalf("no %s asset after publish", releaseNotesAssetName)
	}
	if string(asset.content) != md {
		t.Errorf("asset content = %q, want the fresh markdown (stale content must be replaced)", asset.content)
	}
	if asset.id == 9001 {
		t.Errorf("asset id = 9001, want a new asset (delete+upload, not left stale)")
	}
	if pub.body != md {
		t.Errorf("body = %q, want fresh markdown", pub.body)
	}
	// release_published records the NEW hash.
	if len(h.auditRepo.appendSeen) != 1 {
		t.Fatalf("audit appends = %d, want 1", len(h.auditRepo.appendSeen))
	}
	assertAssetBeforePatch(t, pub, "delete", "upload", "patch")
	assertKeys(t, "response", jsonObject(t, rec.Body.Bytes()),
		map[string]any{"asset": true, "asset_skipped_reason": nil})
	assertKeys(t, "release_published payload", jsonObject(t, h.auditRepo.appendSeen[0].Payload),
		map[string]any{"asset": true, "asset_skipped_reason": nil})
	var payload struct {
		ContentHash string `json:"content_hash"`
	}
	_ = json.Unmarshal(h.auditRepo.appendSeen[0].Payload, &payload)
	if payload.ContentHash != sha256Hex([]byte(md)) {
		t.Errorf("recorded content_hash = %q, want the fresh hash %q", payload.ContentHash, sha256Hex([]byte(md)))
	}
}

// --- fail-closed / defensive branches (one behavioral test per named mode) ---

func newAuthedPublisher() *fakeReleasePublisher {
	return &fakeReleasePublisher{instID: 77, releaseID: 555, htmlURL: "https://x/releases/tag/v0.2.0"}
}

// TestReleasePublish_Anonymous pins the 401 branch (via the routed mux, no
// identity).
func TestReleasePublish_Anonymous(t *testing.T) {
	h := newPublishHarness(t, "md", newAuthedPublisher())
	req := httptest.NewRequest(http.MethodPost, "/v0/releases/publish", strings.NewReader(h.validBody()))
	rec := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401:\n%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "authentication_required") {
		t.Errorf("body missing authentication_required:\n%s", rec.Body.String())
	}
}

// TestReleasePublish_MissingScope pins the 403 branch: an authenticated bearer
// token without write:runs cannot publish.
func TestReleasePublish_MissingScope(t *testing.T) {
	h := newPublishHarness(t, "md", newAuthedPublisher())
	rec := h.post(h.validBody(), withReleaseReader)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "insufficient_scope") {
		t.Errorf("body missing insufficient_scope:\n%s", rec.Body.String())
	}
}

// TestReleasePublish_Unconfigured pins the 503 nil-dependency branch: an
// authenticated caller on a zero-Config server clears the auth ladder then hits
// releasePublishConfigured.
func TestReleasePublish_Unconfigured(t *testing.T) {
	s := New(Config{})
	req := httptest.NewRequest(http.MethodPost, "/v0/releases/publish",
		strings.NewReader(`{"repo":"o/n","tag":"v1","run_id":"`+uuid.New().String()+`","artifact_id":"`+uuid.New().String()+`"}`))
	rec := httptest.NewRecorder()
	s.handleReleasePublish(rec, withReleaseOperator(req))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "release_publish_unconfigured") {
		t.Errorf("body missing release_publish_unconfigured:\n%s", rec.Body.String())
	}
}

// TestReleasePublish_BadBody pins the 400 branches: missing required field,
// malformed run_id, malformed artifact_id. Each field-level case additionally
// asserts the response NAMES the offending field in details.field — a generic
// validation error for every case must not satisfy [publish-validates-required-
// fields]. The unknown-field case is a JSON decode failure (no field name), so
// it only asserts the code.
func TestReleasePublish_BadBody(t *testing.T) {
	h := newPublishHarness(t, "md", newAuthedPublisher())
	cases := []struct {
		name      string
		body      string
		wantField string // "" when the case is a decode error with no field
	}{
		{"missing-repo", `{"tag":"v1","run_id":"` + h.runID.String() + `","artifact_id":"` + h.artifactID.String() + `"}`, "repo"},
		{"missing-tag", `{"repo":"o/n","run_id":"` + h.runID.String() + `","artifact_id":"` + h.artifactID.String() + `"}`, "tag"},
		{"missing-run", `{"repo":"o/n","tag":"v1","artifact_id":"` + h.artifactID.String() + `"}`, "run_id"},
		{"missing-artifact", `{"repo":"o/n","tag":"v1","run_id":"` + h.runID.String() + `"}`, "artifact_id"},
		{"bad-run", `{"repo":"o/n","tag":"v1","run_id":"nope","artifact_id":"` + h.artifactID.String() + `"}`, "run_id"},
		{"bad-artifact", `{"repo":"o/n","tag":"v1","run_id":"` + h.runID.String() + `","artifact_id":"nope"}`, "artifact_id"},
		{"unknown-field", `{"repo":"o/n","tag":"v1","run_id":"` + h.runID.String() + `","artifact_id":"` + h.artifactID.String() + `","x":1}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := h.post(tc.body, withReleaseOperator)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400:\n%s", rec.Code, rec.Body.String())
			}
			var env errorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatalf("decode error envelope: %v\n%s", err, rec.Body.String())
			}
			if env.Error.Code != "validation_failed" {
				t.Errorf("code = %q, want validation_failed:\n%s", env.Error.Code, rec.Body.String())
			}
			if tc.wantField == "" {
				return
			}
			gotField, _ := env.Error.Details["field"].(string)
			if gotField != tc.wantField {
				t.Errorf("details.field = %q, want %q (a generic validation error must name the offending field)\n%s",
					gotField, tc.wantField, rec.Body.String())
			}
		})
	}
}

// TestReleasePublish_ArtifactNotFound pins the 404 artifact_not_found branch.
func TestReleasePublish_ArtifactNotFound(t *testing.T) {
	h := newPublishHarness(t, "md", newAuthedPublisher())
	body, _ := json.Marshal(releasePublishRequest{
		Repo: "kuhlman-labs/fishhawk", Tag: "v0.2.0",
		RunID: h.runID.String(), ArtifactID: uuid.New().String(), // no such artifact
	})
	rec := h.post(string(body), withReleaseOperator)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404:\n%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "artifact_not_found") {
		t.Errorf("body missing artifact_not_found:\n%s", rec.Body.String())
	}
}

// TestReleasePublish_WrongKind pins the 409 branch: an artifact that is not a
// release_notes kind is rejected.
func TestReleasePublish_WrongKind(t *testing.T) {
	pub := newAuthedPublisher()
	h := newPublishHarness(t, "md", pub)
	// Seed a non-release_notes artifact and target it.
	planContent, _ := json.Marshal(map[string]any{"kind": "plan"})
	planArt, err := h.artRepo.Create(context.Background(), artifact.CreateParams{
		StageID: h.stageID, Kind: artifact.KindPlan, Content: planContent, ContentHash: sha256Hex(planContent),
	})
	if err != nil {
		t.Fatalf("seed plan artifact: %v", err)
	}
	body, _ := json.Marshal(releasePublishRequest{
		Repo: "kuhlman-labs/fishhawk", Tag: "v0.2.0",
		RunID: h.runID.String(), ArtifactID: planArt.ID.String(),
	})
	rec := h.post(string(body), withReleaseOperator)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "artifact_wrong_kind") {
		t.Errorf("body missing artifact_wrong_kind:\n%s", rec.Body.String())
	}
}

// TestReleasePublish_ReleaseNotFound pins the 404 release_not_found branch.
func TestReleasePublish_ReleaseNotFound(t *testing.T) {
	pub := newAuthedPublisher()
	pub.notFound = true
	h := newPublishHarness(t, "md", pub)
	rec := h.post(h.validBody(), withReleaseOperator)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404:\n%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "release_not_found") {
		t.Errorf("body missing release_not_found:\n%s", rec.Body.String())
	}
}

// TestReleasePublish_AppNotInstalled pins the 503 github_app_not_installed
// branch.
func TestReleasePublish_AppNotInstalled(t *testing.T) {
	pub := newAuthedPublisher()
	pub.installErr = githubclient.ErrNotInstalled
	h := newPublishHarness(t, "md", pub)
	rec := h.post(h.validBody(), withReleaseOperator)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503:\n%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "github_app_not_installed") {
		t.Errorf("body missing github_app_not_installed:\n%s", rec.Body.String())
	}
}

// TestReleasePublish_ReleaseLookupError pins the 502 release_lookup_failed
// branch: a non-ErrNotFound error from GetReleaseByTag fails closed.
func TestReleasePublish_ReleaseLookupError(t *testing.T) {
	pub := newAuthedPublisher()
	pub.getErr = context.DeadlineExceeded
	h := newPublishHarness(t, "md", pub)
	rec := h.post(h.validBody(), withReleaseOperator)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502:\n%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "release_lookup_failed") {
		t.Errorf("body missing release_lookup_failed:\n%s", rec.Body.String())
	}
}

// TestReleasePublish_UpdateBodyError pins a body PATCH failure after the asset
// was replaced: 502 naming asset_replaced, a release_publish_partial row, and no
// release_published row.
func TestReleasePublish_UpdateBodyError(t *testing.T) {
	pub := &fakeReleasePublisher{instID: 77, releaseID: 555, body: "stale", htmlURL: "https://x/tag/v0.2.0",
		assets: []fakePublisherAsset{{id: 9001, name: releaseNotesAssetName, content: []byte("stale")}}}
	pub.updateErr = context.DeadlineExceeded
	h := newPublishHarness(t, "notes", pub)
	rec := h.post(h.validBody(), withReleaseOperator)
	assertPublishFailure(t, rec, map[string]any{
		"publish_step": "body_update", "asset_replaced": true, "partial_state_recorded": true,
	})
	if pub.uploadCalls != 1 {
		t.Errorf("upload calls = %d, want 1 (the asset is replaced before the body)", pub.uploadCalls)
	}
	assertAssetBeforePatch(t, pub, "delete", "upload", "patch")
	if n := len(h.appended(CategoryReleasePublished)); n != 0 {
		t.Errorf("release_published rows = %d, want 0", n)
	}
	partial := h.appended(CategoryReleasePublishPartial)
	if len(partial) != 1 {
		t.Fatalf("release_publish_partial rows = %d, want 1", len(partial))
	}
	assertKeys(t, "partial payload", jsonObject(t, partial[0].Payload), map[string]any{
		"tag": "v0.2.0", "step": "body_update", "asset_deleted": true, "asset_replaced": true,
		"content_hash": sha256Hex([]byte("notes")), "artifact_id": h.artifactID.String(),
	})
	if partial[0].RunID != h.runID || partial[0].ActorKind == nil || *partial[0].ActorKind != audit.ActorSystem {
		t.Errorf("partial row run/actor = %s/%v, want %s/system", partial[0].RunID, partial[0].ActorKind, h.runID)
	}
}

// TestReleasePublish_AuditFailure pins the durable-before-response 500 branch:
// an audit append error surfaces as release_publish_audit_failed rather than a
// false 200.
func TestReleasePublish_AuditFailure(t *testing.T) {
	pub := &fakeReleasePublisher{instID: 77, releaseID: 555, body: "stale", htmlURL: "https://x/tag/v0.2.0"}
	h := newPublishHarness(t, "notes", pub)
	h.auditRepo.appendErr = context.DeadlineExceeded
	rec := h.post(h.validBody(), withReleaseOperator)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "release_publish_audit_failed") {
		t.Errorf("body missing release_publish_audit_failed:\n%s", rec.Body.String())
	}
	var env errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	assertKeys(t, "details", env.Error.Details, map[string]any{"publish_step": "audit_append", "error": nil})
	if pub.body != "notes" {
		t.Errorf("body = %q, want the notes: this failure lands after the body PATCH", pub.body)
	}
}

// TestReleasePublish_DetailKeysSurviveRedaction pins the #4521 allow-list
// entries through the real writeError on a 502, with a paired non-allow-listed
// key so the test cannot pass by disabling the redactor.
func TestReleasePublish_DetailKeysSurviveRedaction(t *testing.T) {
	s := New(Config{})
	rec := httptest.NewRecorder()
	want := map[string]any{
		"publish_step": "asset_upload", "body_modified": false, "asset_deleted": true,
		"asset_replaced": true, "partial_state_recorded": false,
	}
	details := map[string]any{"step": "free text", "error": "raw cause"}
	for k, v := range want {
		details[k] = v
	}
	s.writeError(rec, httptest.NewRequest(http.MethodPost, "/v0/releases/publish", nil),
		http.StatusBadGateway, "release_publish_failed", "failed", details)
	var env errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	assertKeys(t, "details", env.Error.Details, want)
	assertKeys(t, "details", env.Error.Details, map[string]any{"step": nil, "error": nil})
}

// TestReleasePublish_InstallResolutionError pins the 502
// installation_resolution_failed branch: a NON-ErrNotInstalled error from
// GetRepoInstallation fails closed as a bad-gateway (the ErrNotInstalled->503
// path is covered by TestReleasePublish_AppNotInstalled).
func TestReleasePublish_InstallResolutionError(t *testing.T) {
	pub := newAuthedPublisher()
	pub.installErr = context.DeadlineExceeded
	h := newPublishHarness(t, "md", pub)
	rec := h.post(h.validBody(), withReleaseOperator)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502:\n%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "installation_resolution_failed") {
		t.Errorf("body missing installation_resolution_failed:\n%s", rec.Body.String())
	}
}

// TestReleasePublish_DecodeContentError pins the 500 release_publish_failed
// branch on a release_notes artifact whose stored content is not valid JSON:
// the kind check passes but the releaseNotesContent unmarshal fails closed.
func TestReleasePublish_DecodeContentError(t *testing.T) {
	h := newPublishHarness(t, "md", newAuthedPublisher())
	bad, err := h.artRepo.Create(context.Background(), artifact.CreateParams{
		StageID:     h.stageID,
		Kind:        artifact.KindReleaseNotes,
		Content:     []byte("this is not json"),
		ContentHash: sha256Hex([]byte("this is not json")),
	})
	if err != nil {
		t.Fatalf("seed bad-content artifact: %v", err)
	}
	body, _ := json.Marshal(releasePublishRequest{
		Repo: "kuhlman-labs/fishhawk", Tag: "v0.2.0",
		RunID: h.runID.String(), ArtifactID: bad.ID.String(),
	})
	rec := h.post(string(body), withReleaseOperator)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500:\n%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "release_publish_failed") {
		t.Errorf("body missing release_publish_failed:\n%s", rec.Body.String())
	}
	if len(h.auditRepo.appendSeen) != 0 {
		t.Errorf("audit appends = %d, want 0 (no audit on a decode failure)", len(h.auditRepo.appendSeen))
	}
}

// TestReleasePublish_DeleteAssetError pins a failed stale-asset delete: no
// upload, the body untouched, and the failure recorded.
func TestReleasePublish_DeleteAssetError(t *testing.T) {
	md := "# Release v0.2.0\n\nfresh\n"
	pub := &fakeReleasePublisher{
		instID: 77, releaseID: 555, body: "old body that differs",
		htmlURL:   "https://x/tag/v0.2.0",
		assets:    []fakePublisherAsset{{id: 9001, name: releaseNotesAssetName, content: []byte("stale")}},
		deleteErr: context.DeadlineExceeded,
	}
	h := newPublishHarness(t, md, pub)
	rec := h.post(h.validBody(), withReleaseOperator)
	assertPublishFailure(t, rec, map[string]any{
		"publish_step": "asset_delete", "body_modified": false, "asset_deleted": false, "partial_state_recorded": true,
	})
	if pub.patchCalls != 0 || pub.body != "old body that differs" {
		t.Errorf("patch calls = %d, body = %q; want the body untouched", pub.patchCalls, pub.body)
	}
	if pub.uploadCalls != 0 {
		t.Errorf("upload calls = %d, want 0 (delete failed before upload)", pub.uploadCalls)
	}
	if n := len(h.appended(CategoryReleasePublished)); n != 0 {
		t.Errorf("release_published rows = %d, want 0", n)
	}
	if n := len(h.appended(CategoryReleasePublishPartial)); n != 1 {
		t.Errorf("release_publish_partial rows = %d, want 1", n)
	}
}

// TestReleasePublish_UploadAssetError pins a failed upload with no prior asset:
// the body is untouched and asset_deleted is false.
func TestReleasePublish_UploadAssetError(t *testing.T) {
	pub := &fakeReleasePublisher{instID: 77, releaseID: 555, body: "stale", htmlURL: "https://x/tag/v0.2.0"}
	pub.uploadErr = context.DeadlineExceeded
	h := newPublishHarness(t, "notes", pub)
	rec := h.post(h.validBody(), withReleaseOperator)
	assertPublishFailure(t, rec, map[string]any{
		"publish_step": "asset_upload", "body_modified": false, "asset_deleted": false, "partial_state_recorded": true,
	})
	if pub.patchCalls != 0 || pub.body != "stale" {
		t.Errorf("patch calls = %d, body = %q; want the body untouched", pub.patchCalls, pub.body)
	}
	if n := len(h.appended(CategoryReleasePublished)); n != 0 {
		t.Errorf("release_published rows = %d, want 0", n)
	}
}

// TestReleasePublish_UploadAssetErrorAfterDelete pins the partial state where a
// prior asset was removed and its replacement refused: the 502 and the audit
// row both say the asset is gone.
func TestReleasePublish_UploadAssetErrorAfterDelete(t *testing.T) {
	pub := &fakeReleasePublisher{instID: 77, releaseID: 555, body: "stale", htmlURL: "https://x/tag/v0.2.0",
		assets:    []fakePublisherAsset{{id: 9001, name: releaseNotesAssetName, content: []byte("old")}},
		uploadErr: context.DeadlineExceeded}
	h := newPublishHarness(t, "notes", pub)
	rec := h.post(h.validBody(), withReleaseOperator)
	assertPublishFailure(t, rec, map[string]any{
		"publish_step": "asset_upload", "body_modified": false, "asset_deleted": true,
	})
	if _, ok := pub.assetByName(releaseNotesAssetName); ok {
		t.Error("asset still present, want it removed (the fixture's partial state)")
	}
	if pub.patchCalls != 0 || pub.body != "stale" {
		t.Errorf("patch calls = %d, body = %q; want the body untouched", pub.patchCalls, pub.body)
	}
	partial := h.appended(CategoryReleasePublishPartial)
	if len(partial) != 1 {
		t.Fatalf("release_publish_partial rows = %d, want 1", len(partial))
	}
	assertKeys(t, "partial payload", jsonObject(t, partial[0].Payload), map[string]any{
		"step": "asset_upload", "asset_deleted": true, "asset_replaced": false,
	})
}

// --- immutable Release (#4521) ---

func newImmutablePublisher() *fakeReleasePublisher {
	return &fakeReleasePublisher{instID: 77, releaseID: 555, body: "stale", immutable: true,
		htmlURL: "https://x/releases/tag/v0.2.0",
		assets:  []fakePublisherAsset{{id: 9001, name: releaseNotesAssetName, content: []byte("locked")}}}
}

// TestReleasePublish_ImmutableBodyOnly pins the immutable path: no asset call,
// the body updated, and asset:false with its reason on both the wire and the
// audit row. The seeded asset means a missing branch would reach the delete.
func TestReleasePublish_ImmutableBodyOnly(t *testing.T) {
	md := "# Release v0.2.0\n\nnotes\n"
	pub := newImmutablePublisher()
	h := newPublishHarness(t, md, pub)
	rec := h.post(h.validBody(), withReleaseOperator)
	if pub.refusedAssetCalls != 0 || pub.deleteCalls != 0 || pub.uploadCalls != 0 {
		t.Errorf("asset calls refused/delete/upload = %d/%d/%d, want 0/0/0",
			pub.refusedAssetCalls, pub.deleteCalls, pub.uploadCalls)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", rec.Code, rec.Body.String())
	}
	assertKeys(t, "response", jsonObject(t, rec.Body.Bytes()), map[string]any{
		"published": true, "idempotent": false, "asset": false, "asset_skipped_reason": "release_immutable",
	})
	if pub.body != md {
		t.Errorf("body = %q, want the notes markdown", pub.body)
	}
	rows := h.appended(CategoryReleasePublished)
	if len(rows) != 1 || len(h.auditRepo.appendSeen) != 1 {
		t.Fatalf("release_published rows = %d of %d appends, want 1 of 1", len(rows), len(h.auditRepo.appendSeen))
	}
	assertKeys(t, "release_published payload", jsonObject(t, rows[0].Payload), map[string]any{
		"asset": false, "asset_skipped_reason": "release_immutable",
	})
}

// TestReleasePublish_ImmutableIdempotentReinvoke pins the no-op on an immutable
// Release, including one that carries no release-notes asset at all.
func TestReleasePublish_ImmutableIdempotentReinvoke(t *testing.T) {
	pub := newImmutablePublisher()
	pub.assets = nil
	h := newPublishHarness(t, "notes", pub)
	if rec := h.post(h.validBody(), withReleaseOperator); rec.Code != http.StatusOK {
		t.Fatalf("first publish status = %d:\n%s", rec.Code, rec.Body.String())
	}
	rec := h.post(h.validBody(), withReleaseOperator)
	if rec.Code != http.StatusOK {
		t.Fatalf("reinvoke status = %d:\n%s", rec.Code, rec.Body.String())
	}
	assertKeys(t, "response", jsonObject(t, rec.Body.Bytes()), map[string]any{
		"published": false, "idempotent": true, "asset": false, "asset_skipped_reason": "release_immutable",
	})
	if pub.patchCalls != 1 || pub.refusedAssetCalls != 0 {
		t.Errorf("patch/refused calls = %d/%d, want 1/0", pub.patchCalls, pub.refusedAssetCalls)
	}
	if len(h.auditRepo.appendSeen) != 1 {
		t.Errorf("audit appends = %d, want 1", len(h.auditRepo.appendSeen))
	}
}

// TestReleasePublish_ImmutableUpdateBodyError pins a body PATCH failure on an
// immutable Release: no asset call, and the failure recorded, because the errored
// PATCH may still have applied.
func TestReleasePublish_ImmutableUpdateBodyError(t *testing.T) {
	pub := newImmutablePublisher()
	pub.updateErr = context.DeadlineExceeded
	h := newPublishHarness(t, "notes", pub)
	rec := h.post(h.validBody(), withReleaseOperator)
	assertPublishFailure(t, rec, map[string]any{
		"publish_step": "body_update", "asset_replaced": false, "partial_state_recorded": true,
	})
	assertAssetBeforePatch(t, pub, "patch")
	partial := h.appended(CategoryReleasePublishPartial)
	if len(partial) != 1 || len(h.auditRepo.appendSeen) != 1 {
		t.Fatalf("release_publish_partial rows = %d of %d appends, want 1 of 1", len(partial), len(h.auditRepo.appendSeen))
	}
	assertKeys(t, "partial payload", jsonObject(t, partial[0].Payload), map[string]any{
		"step": "body_update", "asset_deleted": false, "asset_replaced": false,
	})
}

// --- the content-hash no-op after a partial publish (#4521) ---

// bodyFor seeds a second release_notes artifact and returns a publish request
// for it under tag.
func (h *publishHarness) bodyFor(markdown, tag string) string {
	h.t.Helper()
	if _, ok := h.runRepo.runs[h.runID]; !ok {
		h.runRepo.runs[h.runID] = &run.Run{
			ID:    h.runID,
			Repo:  "kuhlman-labs/fishhawk",
			State: run.StateRunning,
		}
	}
	stageID := uuid.New()
	h.runRepo.stages[stageID] = &run.Stage{
		ID:    stageID,
		RunID: h.runID,
		Type:  run.StageTypeDeploy,
		State: run.StageStateRunning,
	}
	content, _ := json.Marshal(releaseNotesContent{Repo: "kuhlman-labs/fishhawk", Markdown: markdown})
	art, err := h.artRepo.Create(context.Background(), artifact.CreateParams{
		StageID: stageID, Kind: artifact.KindReleaseNotes, Content: content, ContentHash: sha256Hex(content),
	})
	if err != nil {
		h.t.Fatalf("seed artifact: %v", err)
	}
	b, _ := json.Marshal(releasePublishRequest{
		Repo: "kuhlman-labs/fishhawk", Tag: tag, RunID: h.runID.String(), ArtifactID: art.ID.String(),
	})
	return string(b)
}

func (h *publishHarness) mustPublish(reqBody string) map[string]any {
	h.t.Helper()
	rec := h.post(reqBody, withReleaseOperator)
	if rec.Code != http.StatusOK {
		h.t.Fatalf("publish status = %d:\n%s", rec.Code, rec.Body.String())
	}
	return jsonObject(h.t, rec.Body.Bytes())
}

// assertRewritten re-publishes the harness's own notes (A) and asserts a real
// rewrite that restores both surfaces, after which the no-op applies again.
func (h *publishHarness) assertRewritten() {
	h.t.Helper()
	assertKeys(h.t, "re-publish", h.mustPublish(h.validBody()),
		map[string]any{"published": true, "idempotent": false, "asset": true})
	asset, ok := h.publisher.assetByName(releaseNotesAssetName)
	if !ok || string(asset.content) != h.markdown {
		h.t.Errorf("asset = %q (present %v), want %q", asset.content, ok, h.markdown)
	}
	if h.publisher.body != h.markdown {
		h.t.Errorf("body = %q, want %q", h.publisher.body, h.markdown)
	}
	assertKeys(h.t, "settled re-publish", h.mustPublish(h.validBody()),
		map[string]any{"published": false, "idempotent": true})
}

// TestReleasePublish_NoopRefusedAfterFailedPublish drives A, then a failing B,
// then A again. Both hashes still match A, but the asset does not.
func TestReleasePublish_NoopRefusedAfterFailedPublish(t *testing.T) {
	cases := []struct {
		name string
		fail func(*fakeReleasePublisher)
	}{
		{"upload-failed-asset-absent", func(p *fakeReleasePublisher) { p.uploadErr = context.DeadlineExceeded }},
		{"upload-errored-asset-left-behind", func(p *fakeReleasePublisher) {
			p.uploadErr = context.DeadlineExceeded
			p.uploadLeavesAsset = true
		}},
		{"upload-succeeded-body-patch-failed", func(p *fakeReleasePublisher) { p.updateErr = context.DeadlineExceeded }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pub := newAuthedPublisher()
			h := newPublishHarness(t, "notes A", pub)
			h.mustPublish(h.validBody())

			tc.fail(pub)
			if rec := h.post(h.bodyFor("notes B", "v0.2.0"), withReleaseOperator); rec.Code != http.StatusBadGateway {
				t.Fatalf("B status = %d, want 502:\n%s", rec.Code, rec.Body.String())
			}
			if pub.body != "notes A" {
				t.Fatalf("body after failed B = %q, want notes A", pub.body)
			}
			pub.uploadErr, pub.updateErr, pub.uploadLeavesAsset = nil, nil, false

			h.assertRewritten()
		})
	}
}

// TestReleasePublish_NoopRefusedWhenAssetUnestablished pins the live-asset half
// with no failed publish on record: both hashes match, but the asset is gone,
// holds other content, or reports no digest.
func TestReleasePublish_NoopRefusedWhenAssetUnestablished(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*fakeReleasePublisher)
	}{
		{"absent", func(p *fakeReleasePublisher) { p.assets = nil }},
		{"other-content", func(p *fakeReleasePublisher) { p.assets[0].content = []byte("notes B") }},
		{"no-digest", func(p *fakeReleasePublisher) { p.omitDigest = true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pub := newAuthedPublisher()
			h := newPublishHarness(t, "notes A", pub)
			h.mustPublish(h.validBody())
			tc.mutate(pub)
			assertKeys(t, "re-publish", h.mustPublish(h.validBody()),
				map[string]any{"published": true, "idempotent": false, "asset": true})
			asset, ok := pub.assetByName(releaseNotesAssetName)
			if !ok || string(asset.content) != h.markdown {
				t.Errorf("asset = %q (present %v), want %q", asset.content, ok, h.markdown)
			}
		})
	}
}

// TestReleasePublish_NoopRefusedWithoutPartialRow drives A, then a B whose asset
// upload lands and whose body PATCH fails, with B's failure invisible to this
// run's chain: its partial row cannot be written, or B ran under another run.
// Re-publishing A must restore A's asset.
func TestReleasePublish_NoopRefusedWithoutPartialRow(t *testing.T) {
	cases := []struct {
		name       string
		appendFail bool
		otherRun   bool
	}{
		{"partial-append-failed", true, false},
		{"failed-publish-under-another-run", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pub := newAuthedPublisher()
			h := newPublishHarness(t, "notes A", pub)
			h.mustPublish(h.validBody())

			runA := h.runID
			if tc.otherRun {
				h.runID = uuid.New()
			}
			bodyB := h.bodyFor("notes B", "v0.2.0")
			h.runID = runA
			if tc.appendFail {
				h.auditRepo.partialAppendErr = context.DeadlineExceeded
			}
			pub.updateErr = context.DeadlineExceeded
			if rec := h.post(bodyB, withReleaseOperator); rec.Code != http.StatusBadGateway {
				t.Fatalf("B status = %d, want 502:\n%s", rec.Code, rec.Body.String())
			}
			if asset, ok := pub.assetByName(releaseNotesAssetName); !ok || string(asset.content) != "notes B" || pub.body != "notes A" {
				t.Fatalf("after failed B: asset = %q (present %v), body = %q; want asset B beside body A", asset.content, ok, pub.body)
			}
			pub.updateErr, h.auditRepo.partialAppendErr = nil, nil

			h.assertRewritten()
		})
	}
}

// TestReleasePublish_PartialAppendFailure pins the 502 when the partial row
// cannot be written: it says so rather than claiming a record.
func TestReleasePublish_PartialAppendFailure(t *testing.T) {
	pub := newAuthedPublisher()
	pub.uploadErr = context.DeadlineExceeded
	h := newPublishHarness(t, "notes", pub)
	h.auditRepo.partialAppendErr = context.DeadlineExceeded
	rec := h.post(h.validBody(), withReleaseOperator)
	assertPublishFailure(t, rec, map[string]any{"publish_step": "asset_upload", "partial_state_recorded": false})
	if len(h.auditRepo.appendSeen) != 0 {
		t.Errorf("audit appends = %d, want 0", len(h.auditRepo.appendSeen))
	}
}

// TestReleasePublish_PartialRowSurvivesClientDisconnect pins that the partial
// append is detached from the request context: the disconnect that fails the
// upload must not also drop the row.
func TestReleasePublish_PartialRowSurvivesClientDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pub := newAuthedPublisher()
	pub.uploadErr = context.Canceled
	pub.onUpload = cancel
	h := newPublishHarness(t, "notes", pub)
	h.post(h.validBody(), func(r *http.Request) *http.Request { return withReleaseOperator(r.WithContext(ctx)) })
	if n := len(h.appended(CategoryReleasePublishPartial)); n != 1 {
		t.Errorf("release_publish_partial rows = %d, want 1", n)
	}
}

// TestReleasePublish_HistoryUnreadableRewrites pins that an unreadable chain
// forces a rewrite, and that an undecodable release_published row is skipped.
func TestReleasePublish_HistoryUnreadableRewrites(t *testing.T) {
	t.Run("lookup-error", func(t *testing.T) {
		pub := newAuthedPublisher()
		h := newPublishHarness(t, "notes", pub)
		h.mustPublish(h.validBody())
		h.auditRepo.listErr = context.DeadlineExceeded
		assertKeys(t, "re-publish", h.mustPublish(h.validBody()), map[string]any{"published": true, "idempotent": false})
	})
	// The bad row has a type error after a usable content_hash, which
	// json.Unmarshal keeps:
	// only skipping the row keeps the earlier good hash and yields the no-op.
	t.Run("undecodable-row", func(t *testing.T) {
		pub := newAuthedPublisher()
		pub.body = "notes"
		pub.assets = []fakePublisherAsset{{id: 1, name: releaseNotesAssetName, content: []byte("notes")}}
		h := newPublishHarness(t, "notes", pub)
		good := `{"tag":"v0.2.0","content_hash":"` + sha256Hex([]byte("notes")) + `"}`
		h.auditRepo.entries = []*audit.Entry{
			{RunID: &h.runID, Category: CategoryReleasePublished, Payload: []byte(good)},
			{RunID: &h.runID, Category: CategoryReleasePublished, Payload: []byte(`{"content_hash":"deadbeef","content_hash":1}`)},
		}
		assertKeys(t, "publish", h.mustPublish(h.validBody()), map[string]any{"published": false, "idempotent": true})
	})
}

// TestReleasePublish_RunBoundTokenRefused pins #5676 check 1: a run-bound
// (`mcp:run:`) token is refused with 403 run_token_forbidden even when it
// holds write:runs and matches the run's own ID and workspace account.
//
// COUNTERFACTUAL: delete the isRunBoundSubject check in handleReleasePublish —
// the run-bound token carrying write:runs and matching account publishes the
// release and returns 200 → RED.
func TestReleasePublish_RunBoundTokenRefused(t *testing.T) {
	pub := newAuthedPublisher()
	h := newPublishHarness(t, "# Release v0.2.0\n", pub)
	h.runRepo.runs[h.runID].AccountID = "acct-a"

	withRunBound := func(req *http.Request) *http.Request {
		return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
			Subject:   "mcp:run:" + h.runID.String(),
			TokenID:   "tok-run",
			AccountID: "acct-a",
			Scopes:    []string{"write:runs"},
		}))
	}

	rec := h.post(h.validBody(), withRunBound)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403:\n%s", rec.Code, rec.Body.String())
	}
	var env errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	if env.Error.Code != "run_token_forbidden" {
		t.Errorf("code = %q, want run_token_forbidden", env.Error.Code)
	}
	if len(pub.calls) != 0 || len(h.auditRepo.appendSeen) != 0 {
		t.Errorf("expected zero side effects; calls=%v audits=%d", pub.calls, len(h.auditRepo.appendSeen))
	}
}

// TestReleasePublish_ForeignAccountRunRefused pins #5676 check 2: an operator
// bearer bound to account B (or untenanted) cannot publish against a run owned
// by account A (403 account_forbidden), while an operator in account A succeeds.
//
// COUNTERFACTUAL: delete the enforceAccount(w, r, memberWrite, runRow) check
// in handleReleasePublish — the foreign-account caller publishes the release
// and returns 200 → RED.
func TestReleasePublish_ForeignAccountRunRefused(t *testing.T) {
	pub := newAuthedPublisher()
	h := newPublishHarness(t, "# Release v0.2.0\n", pub)
	h.runRepo.runs[h.runID].AccountID = "acct-a"

	withAccount := func(acct string) func(*http.Request) *http.Request {
		return func(req *http.Request) *http.Request {
			return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
				Subject:   "github:ops",
				TokenID:   "tok-op",
				AccountID: acct,
				Scopes:    []string{"write:runs"},
			}))
		}
	}

	for _, acct := range []string{"acct-b", ""} {
		t.Run("caller_account_"+acct, func(t *testing.T) {
			rec := h.post(h.validBody(), withAccount(acct))
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403:\n%s", rec.Code, rec.Body.String())
			}
			var env errorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatalf("decode error envelope: %v", err)
			}
			if env.Error.Code != "account_forbidden" {
				t.Errorf("code = %q, want account_forbidden", env.Error.Code)
			}
			if len(pub.calls) != 0 || len(h.auditRepo.appendSeen) != 0 {
				t.Errorf("expected zero side effects; calls=%v audits=%d", pub.calls, len(h.auditRepo.appendSeen))
			}
		})
	}

	// Same-account operator succeeds.
	recOK := h.post(h.validBody(), withAccount("acct-a"))
	if recOK.Code != http.StatusOK {
		t.Fatalf("same-account status = %d, want 200:\n%s", recOK.Code, recOK.Body.String())
	}
}

// TestReleasePublish_ForeignArtifactRefused pins #5676 check 3: publishing a
// release_notes artifact whose stage belongs to a different run (even in the
// same account) is refused with 409 artifact_run_mismatch and never leaks the
// foreign run's ID or touches GitHub/audit.
//
// COUNTERFACTUAL: delete the artStage.RunID != runID check in
// handleReleasePublish — the foreign-run artifact is published onto run A and
// returns 200 → RED.
func TestReleasePublish_ForeignArtifactRefused(t *testing.T) {
	pub := newAuthedPublisher()
	h := newPublishHarness(t, "# Release v0.2.0\n", pub)
	h.runRepo.runs[h.runID].AccountID = "acct-a"

	otherRunID := uuid.New()
	otherStageID := uuid.New()
	h.runRepo.runs[otherRunID] = &run.Run{
		ID:        otherRunID,
		AccountID: "acct-a",
		Repo:      "kuhlman-labs/fishhawk",
		State:     run.StateRunning,
	}
	h.runRepo.stages[otherStageID] = &run.Stage{
		ID:    otherStageID,
		RunID: otherRunID,
		Type:  run.StageTypeDeploy,
		State: run.StageStateRunning,
	}
	otherContent, _ := json.Marshal(releaseNotesContent{
		Repo: "kuhlman-labs/fishhawk", From: "v0.1.0", To: "v0.2.0", Markdown: "# Foreign notes\n",
	})
	otherArt, err := h.artRepo.Create(context.Background(), artifact.CreateParams{
		StageID:     otherStageID,
		Kind:        artifact.KindReleaseNotes,
		Content:     otherContent,
		ContentHash: sha256Hex(otherContent),
	})
	if err != nil {
		t.Fatalf("seed foreign artifact: %v", err)
	}

	body, _ := json.Marshal(releasePublishRequest{
		Repo: "kuhlman-labs/fishhawk", Tag: "v0.2.0",
		RunID: h.runID.String(), ArtifactID: otherArt.ID.String(),
	})
	withAcctA := func(req *http.Request) *http.Request {
		return req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, Identity{
			Subject:   "github:ops",
			TokenID:   "tok-op",
			AccountID: "acct-a",
			Scopes:    []string{"write:runs"},
		}))
	}

	rec := h.post(string(body), withAcctA)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409:\n%s", rec.Code, rec.Body.String())
	}
	var env errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	if env.Error.Code != "artifact_run_mismatch" {
		t.Errorf("code = %q, want artifact_run_mismatch", env.Error.Code)
	}
	if strings.Contains(rec.Body.String(), otherRunID.String()) {
		t.Errorf("error body leaked foreign run_id %s:\n%s", otherRunID, rec.Body.String())
	}
	if len(pub.calls) != 0 || len(h.auditRepo.appendSeen) != 0 {
		t.Errorf("expected zero side effects; calls=%v audits=%d", pub.calls, len(h.auditRepo.appendSeen))
	}
}

type errRunRepo struct {
	run.Repository
	getRunErr   error
	getStageErr error
}

func (r *errRunRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	if r.getRunErr != nil {
		return nil, r.getRunErr
	}
	return r.Repository.GetRun(ctx, id)
}

func (r *errRunRepo) GetStage(ctx context.Context, id uuid.UUID) (*run.Stage, error) {
	if r.getStageErr != nil {
		return nil, r.getStageErr
	}
	return r.Repository.GetStage(ctx, id)
}

// TestReleasePublish_RunAndStageLookupRefusals pins companion bounds for #5676:
// missing run_id -> 404 run_not_found, run lookup error -> 500, optional
// stage_id missing or from another run -> 404 stage_not_found, optional stage
// lookup error -> 500, artifact stage missing -> 409 artifact_run_mismatch,
// and artifact stage lookup error -> 500.
func TestReleasePublish_RunAndStageLookupRefusals(t *testing.T) {
	t.Run("missing-run", func(t *testing.T) {
		h := newPublishHarness(t, "# Notes\n", newAuthedPublisher())
		body, _ := json.Marshal(releasePublishRequest{
			Repo: "kuhlman-labs/fishhawk", Tag: "v0.2.0",
			RunID: uuid.New().String(), ArtifactID: h.artifactID.String(),
		})
		rec := h.post(string(body), withReleaseOperator)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "run_not_found") {
			t.Fatalf("status=%d body=%s, want 404 run_not_found", rec.Code, rec.Body.String())
		}
	})
	t.Run("run-lookup-error", func(t *testing.T) {
		h := newPublishHarness(t, "# Notes\n", newAuthedPublisher())
		h.server.cfg.RunRepo = &errRunRepo{Repository: h.runRepo, getRunErr: errors.New("db down")}
		rec := h.post(h.validBody(), withReleaseOperator)
		if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "load run failed") {
			t.Fatalf("status=%d body=%s, want 500 load run failed", rec.Code, rec.Body.String())
		}
	})
	t.Run("optional-stage-missing", func(t *testing.T) {
		h := newPublishHarness(t, "# Notes\n", newAuthedPublisher())
		body, _ := json.Marshal(releasePublishRequest{
			Repo: "kuhlman-labs/fishhawk", Tag: "v0.2.0",
			RunID: h.runID.String(), StageID: uuid.New().String(), ArtifactID: h.artifactID.String(),
		})
		rec := h.post(string(body), withReleaseOperator)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "stage_not_found") {
			t.Fatalf("status=%d body=%s, want 404 stage_not_found", rec.Code, rec.Body.String())
		}
	})
	t.Run("optional-stage-lookup-error", func(t *testing.T) {
		h := newPublishHarness(t, "# Notes\n", newAuthedPublisher())
		h.server.cfg.RunRepo = &errRunRepo{Repository: h.runRepo, getStageErr: errors.New("db down")}
		body, _ := json.Marshal(releasePublishRequest{
			Repo: "kuhlman-labs/fishhawk", Tag: "v0.2.0",
			RunID: h.runID.String(), StageID: h.stageID.String(), ArtifactID: h.artifactID.String(),
		})
		rec := h.post(string(body), withReleaseOperator)
		if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "load stage failed") {
			t.Fatalf("status=%d body=%s, want 500 load stage failed", rec.Code, rec.Body.String())
		}
	})
	t.Run("optional-stage-foreign", func(t *testing.T) {
		h := newPublishHarness(t, "# Notes\n", newAuthedPublisher())
		foreignStage := uuid.New()
		h.runRepo.stages[foreignStage] = &run.Stage{ID: foreignStage, RunID: uuid.New(), Type: run.StageTypeDeploy}
		body, _ := json.Marshal(releasePublishRequest{
			Repo: "kuhlman-labs/fishhawk", Tag: "v0.2.0",
			RunID: h.runID.String(), StageID: foreignStage.String(), ArtifactID: h.artifactID.String(),
		})
		rec := h.post(string(body), withReleaseOperator)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "stage_not_found") {
			t.Fatalf("status=%d body=%s, want 404 stage_not_found", rec.Code, rec.Body.String())
		}
	})
	t.Run("artifact-stage-missing", func(t *testing.T) {
		h := newPublishHarness(t, "# Notes\n", newAuthedPublisher())
		delete(h.runRepo.stages, h.stageID)
		rec := h.post(h.validBody(), withReleaseOperator)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "artifact_run_mismatch") {
			t.Fatalf("status=%d body=%s, want 409 artifact_run_mismatch", rec.Code, rec.Body.String())
		}
	})
	t.Run("artifact-stage-lookup-error", func(t *testing.T) {
		h := newPublishHarness(t, "# Notes\n", newAuthedPublisher())
		h.server.cfg.RunRepo = &errRunRepo{Repository: h.runRepo, getStageErr: errors.New("db down")}
		rec := h.post(h.validBody(), withReleaseOperator)
		if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "load artifact stage failed") {
			t.Fatalf("status=%d body=%s, want 500 load artifact stage failed", rec.Code, rec.Body.String())
		}
	})
}
