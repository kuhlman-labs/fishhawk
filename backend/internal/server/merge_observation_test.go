package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	forgegitlab "github.com/kuhlman-labs/fishhawk/backend/internal/forge/gitlab"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/webhook"
)

// fakeForgeReader is a full forge.Forge whose GetPullRequest is the only
// implemented method (the rest embed a nil forge.Forge, unreachable in these
// tests). It is what the ForgeResolver / process-registry dispatch resolves for
// a NON-github run, and it counts calls so a test can prove a github run never
// reaches it.
type fakeForgeReader struct {
	forge.Forge
	name  string
	pr    *forge.PullRequest
	err   error
	calls int
}

func (f *fakeForgeReader) Name() string { return f.name }

func (f *fakeForgeReader) GetPullRequest(_ context.Context, _ forge.CredentialScope,
	_ forge.RepoRef, _ int) (*forge.PullRequest, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.pr, nil
}

// ptrString is a tiny helper for the *string InstallationRef fields the
// cross-forge tests set.
func ptrString(s string) *string { return &s }

// realGitLabForge builds a real *forgegitlab.Forge (satisfying
// PullRequestStateReader) pointed at an httptest GitLab mux serving the single
// MR read the observe verb performs. It is what proves the adapter's merge
// fields reach the recorded row end to end, rather than only a fake's.
func realGitLabForge(t *testing.T, body string, status int) *forgegitlab.Forge {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v4/projects/5/merge_requests/7", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return forgegitlab.New(srv.URL, forgegitlab.NewStaticCredentialProvider("glpat-test"),
		forgegitlab.WithHTTPClient(srv.Client()))
}

// fakePRStateReader is the injected forge seam. It is DEFINITIONAL bad state:
// a reader constructed with pr.Merged=false IS a not-merged forge answer, so a
// refusal test's RED lands on the handler's behavioural assertion and never on
// fixture setup.
type fakePRStateReader struct {
	pr    *forge.PullRequest
	err   error
	calls int
	// lastScope records what credential scope the handler resolved, so a test
	// can assert the run's installation ref actually reached the forge read.
	lastScope forge.CredentialScope
	lastRepo  forge.RepoRef
	lastNum   int
}

func (f *fakePRStateReader) GetPullRequest(_ context.Context, scope forge.CredentialScope,
	repo forge.RepoRef, number int) (*forge.PullRequest, error) {
	f.calls++
	f.lastScope, f.lastRepo, f.lastNum = scope, repo, number
	if f.err != nil {
		return nil, f.err
	}
	return f.pr, nil
}

// mergedPR is the canonical merged forge answer: merged, with a real merge
// commit SHA and a real merge timestamp — every field the success ladder needs.
func mergedPR() *forge.PullRequest {
	at := time.Date(2026, 8, 30, 12, 34, 56, 0, time.UTC)
	return &forge.PullRequest{
		NodeID:         "PR_x",
		State:          "closed",
		Merged:         true,
		MergeCommitSHA: "cafebabe1234",
		MergedAt:       &at,
	}
}

// observationFixture wraps the shared pg-backed supersede fixture with the two
// things the observe verb needs: a recorded pull request URL on the run, and an
// injected forge reader.
type observationFixture struct {
	*supersedeFixture
	reader *fakePRStateReader
}

// newObservationFixture seeds the exact shape #3136 describes: a running run
// with a review stage parked at awaiting_approval, a PR URL, and NO merge
// evidence of any category on its chain.
func newObservationFixture(t *testing.T, reader *fakePRStateReader) *observationFixture {
	t.Helper()
	f := newSupersedeFixture(t, parkedShape())
	if _, err := f.runRepo.SetRunPullRequestURL(context.Background(), f.runID,
		"https://github.com/x/y/pull/3064"); err != nil {
		t.Fatalf("set pr url: %v", err)
	}
	f.s.cfg.PRStateReader = reader
	return &observationFixture{supersedeFixture: f, reader: reader}
}

// observationSubject is the KNOWN authenticated subject every observe POST in
// this file installs unless a test deliberately posts anonymously. It exists so
// the attribution assertion can name an identity the test SUPPLIED: asserting
// only that ActorSubject is non-empty passes with identity propagation entirely
// broken, because the handler substitutes "anonymous".
const observationSubject = "operator@example.test"

func (f *observationFixture) postObserve(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	return f.postObserveID(t, f.runID.String())
}

func (f *observationFixture) postObserveID(t *testing.T, id string) *httptest.ResponseRecorder {
	t.Helper()
	return f.postObserveAs(t, id, observationSubject)
}

// postObserveAs posts with an explicit authenticated subject, as a BEARER
// holding write:runs — the identity the handler's rung-0 scope check admits
// (E45.95 / #3635). An EMPTY subject installs no identity at all, which is the
// un-authenticated shape rung 0 refuses 401.
//
// The TokenID is non-empty on purpose: requireWriteScope EXEMPTS a cookie
// session (TokenID == ""), so a helper installing an identity with an empty
// TokenID would route every test in this file down the bypass and leave the
// scope predicate unexercised by the whole suite.
func (f *observationFixture) postObserveAs(t *testing.T, id, subject string) *httptest.ResponseRecorder {
	t.Helper()
	if subject == "" {
		return f.postObserveWith(t, id, nil)
	}
	return f.postObserveWith(t, id, &Identity{
		Subject: subject, TokenID: "tok", Scopes: []string{"write:runs"},
	})
}

// postObserveWith posts with an ARBITRARY identity, or with NO identity at all
// when id is nil. It is the knob the rung-0 auth cases need: an arbitrary scope
// set, a run-bound subject, or a cookie session (TokenID == "").
func (f *observationFixture) postObserveWith(t *testing.T, runID string, identity *Identity) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+runID+"/record-merge-observation", nil)
	req.SetPathValue("run_id", runID)
	if identity != nil {
		req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, *identity))
	}
	w := httptest.NewRecorder()
	f.s.handleRecordMergeObservation(w, req)
	return w
}

// observeWriteRunsBearer is the admitted operator identity every non-auth test
// in this file posts under.
func observeWriteRunsBearer() Identity {
	return Identity{Subject: observationSubject, TokenID: "tok", Scopes: []string{"write:runs"}}
}

// seedObservationRun creates an ADDITIONAL run in the fixture's repository,
// carrying the given repo string / credential fields and pull request URL. It
// is how the tests that need a DIFFERENT run shape (an unparseable repo field,
// a credential ref, a mismatched URL) get one without reshaping the shared
// supersede fixture every other test in this package depends on.
func (f *observationFixture) seedObservationRun(t *testing.T, p run.CreateRunParams, prURL string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	if p.WorkflowID == "" {
		p.WorkflowID = "feature_change"
	}
	if p.WorkflowSHA == "" {
		p.WorkflowSHA = "abc"
	}
	if p.TriggerSource == "" {
		p.TriggerSource = run.TriggerCLI
	}
	r, err := f.runRepo.CreateRun(ctx, p)
	if err != nil {
		t.Fatalf("create run %+v: %v", p, err)
	}
	if prURL != "" {
		if _, err := f.runRepo.SetRunPullRequestURL(ctx, r.ID, prURL); err != nil {
			t.Fatalf("set pr url: %v", err)
		}
	}
	return r.ID
}

// observationRowsFor is observationRows for a run other than the fixture's own.
func (f *observationFixture) observationRowsFor(t *testing.T, runID uuid.UUID) []*audit.Entry {
	t.Helper()
	entries, err := f.audit.ListForRunByCategory(context.Background(), runID, CategoryMergeObservationRecorded)
	if err != nil {
		t.Fatalf("list merge_observation_recorded rows: %v", err)
	}
	return entries
}

// observationRows reads the run's merge_observation_recorded entries back
// through the REAL audit repository. Every refusal test calls this: error
// IDENTITY alone is insufficient for a control whose effect is COMMITTED STATE,
// so the state read-back is what makes the assertion real.
func (f *observationFixture) observationRows(t *testing.T) []*audit.Entry {
	t.Helper()
	// Read through the real repository even when a test swapped a failing stub
	// into cfg, so a stub cannot hide a row it refused to report.
	entries, err := f.audit.ListForRunByCategory(context.Background(), f.runID, CategoryMergeObservationRecorded)
	if err != nil {
		t.Fatalf("list merge_observation_recorded rows: %v", err)
	}
	return entries
}

// assertObserveRefusal asserts BOTH the HTTP status and the machine error code
// of a refusal. Status and code are asserted together deliberately: a rung that
// returns the right code under the wrong status is still a wire-contract defect.
func assertObserveRefusal(t *testing.T, w *httptest.ResponseRecorder, wantStatus int, wantCode string) {
	t.Helper()
	if w.Code != wantStatus {
		t.Fatalf("status = %d, want %d:\n%s", w.Code, wantStatus, w.Body.String())
	}
	assertErrorCode(t, w, wantCode)
}

// ---------------------------------------------------------------------------
// Refusal rungs. One test per named failure mode, each asserting BOTH the
// status/code AND that the run's chain carries ZERO merge_observation_recorded
// entries afterwards.
// ---------------------------------------------------------------------------

// Rung 1.
func TestRecordMergeObservationRejectsNonUUIDRunID(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
	w := f.postObserveID(t, "not-a-uuid")
	assertObserveRefusal(t, w, http.StatusBadRequest, "validation_failed")
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want 0 on a refusal", len(rows))
	}
	if f.reader.calls != 0 {
		t.Errorf("forge calls = %d, want 0: a malformed id must not reach the forge", f.reader.calls)
	}
}

// Rung 2. TWO distinct ways to reach the same rung, both asserted: the
// repositories being unwired, and the forge reader being unwired.
func TestRecordMergeObservationUnconfigured(t *testing.T) {
	t.Parallel()
	t.Run("repositories unwired", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0", PRStateReader: &fakePRStateReader{pr: mergedPR()}})
		req := httptest.NewRequest(http.MethodPost, "/v0/runs/"+uuid.NewString()+"/record-merge-observation", nil)
		req.SetPathValue("run_id", uuid.NewString())
		// An ADMITTED identity: this subtest asserts the 503 rung, not rung 0,
		// so it must get past the scope check to reach it.
		req = req.WithContext(context.WithValue(req.Context(), ctxKeyIdentity, observeWriteRunsBearer()))
		w := httptest.NewRecorder()
		s.handleRecordMergeObservation(w, req)
		assertObserveRefusal(t, w, http.StatusServiceUnavailable, "record_merge_observation_unconfigured")
	})
	t.Run("no forge pull-request reader", func(t *testing.T) {
		// Repositories ARE wired; only the reader is missing. cfg.GitHub is nil
		// too, so the fallback resolves to nil and the rung must still fire —
		// recording forge evidence the server could not read is exactly what
		// this refusal exists to prevent.
		f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
		f.s.cfg.PRStateReader = nil
		w := f.postObserve(t)
		assertObserveRefusal(t, w, http.StatusServiceUnavailable, "record_merge_observation_unconfigured")
		if rows := f.observationRows(t); len(rows) != 0 {
			t.Errorf("rows = %d, want 0 on a refusal", len(rows))
		}
	})
}

// Rung 3.
func TestRecordMergeObservationRunNotFound(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
	w := f.postObserveID(t, uuid.NewString())
	assertObserveRefusal(t, w, http.StatusNotFound, "run_not_found")
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want 0 on a refusal", len(rows))
	}
	if f.reader.calls != 0 {
		t.Errorf("forge calls = %d, want 0", f.reader.calls)
	}
}

// Rung 4.
func TestRecordMergeObservationNoPullRequest(t *testing.T) {
	t.Parallel()
	// newSupersedeFixture directly: the run never gets a PullRequestURL, which
	// is the state under test — a run that never reached a PR.
	base := newSupersedeFixture(t, parkedShape())
	reader := &fakePRStateReader{pr: mergedPR()}
	base.s.cfg.PRStateReader = reader
	f := &observationFixture{supersedeFixture: base, reader: reader}

	w := f.postObserve(t)
	assertObserveRefusal(t, w, http.StatusConflict, "record_merge_observation_no_pull_request")
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want 0 on a refusal", len(rows))
	}
	if f.reader.calls != 0 {
		t.Errorf("forge calls = %d, want 0", f.reader.calls)
	}
}

// Rung 5. The recorded URL carries no /pull/<n> segment, so no PR number
// resolves.
func TestRecordMergeObservationMalformedPRURL(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
	if _, err := f.runRepo.SetRunPullRequestURL(context.Background(), f.runID,
		"https://github.com/x/y/issues/3064"); err != nil {
		t.Fatalf("set malformed pr url: %v", err)
	}
	w := f.postObserve(t)
	assertObserveRefusal(t, w, http.StatusBadRequest, "record_merge_observation_malformed_pr_url")
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want 0 on a refusal", len(rows))
	}
	if f.reader.calls != 0 {
		t.Errorf("forge calls = %d, want 0", f.reader.calls)
	}
}

// Rung 5, OTHER trigger condition. The rung guards TWO independent failures —
// an unparseable runRow.Repo and an unresolvable PR number — and the test above
// drives only the second. Here the URL is perfectly well formed and it is the
// RUN's repo field that is not owner/name, so the RED lands on the repo half
// specifically. Without both halves driven, the rung's counterfactual only ever
// proved one of its two conditions.
func TestRecordMergeObservationUnparseableRepoField(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
	id := f.seedObservationRun(t, run.CreateRunParams{Repo: "not-owner-slash-name"},
		"https://github.com/x/y/pull/3064")

	w := f.postObserveID(t, id.String())
	assertObserveRefusal(t, w, http.StatusBadRequest, "record_merge_observation_malformed_pr_url")
	if rows := f.observationRowsFor(t, id); len(rows) != 0 {
		t.Errorf("rows = %d, want 0 on a refusal", len(rows))
	}
	if f.reader.calls != 0 {
		t.Errorf("forge calls = %d, want 0: an unresolvable repository must not reach the forge", f.reader.calls)
	}
}

// Rung 5b — THE routed security guard. The forge read is scoped by
// runRow.Repo while the PR number comes from runRow.PullRequestURL, and the
// appended row records that URL as the pull request observed merged. Without
// this rung the handler confirms a DIFFERENT repository's pull request and then
// writes trusted evidence naming this run's URL, which reconcile-merge reads to
// settle the run.
//
// Each case pairs a mismatching URL with a run whose repo field is otherwise
// fine, so the refusal can only come from the comparison — never from rung 5
// catching a malformed value first. Every case asserts the zero-row chain AND
// that the forge was never called: refusing BEFORE the read is half the point.
func TestRecordMergeObservationPRURLRepoMismatch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		repo  string
		prURL string
	}{
		{"different owner", "x/y", "https://github.com/attacker/y/pull/3064"},
		{"different repository", "x/y", "https://github.com/x/other/pull/3064"},
		{"both differ", "x/y", "https://github.com/attacker/other/pull/3064"},
		// A deeper path is not this run's repo either: the two segments ahead
		// of /pull/ must BE the repo, not merely contain it.
		{"nested path", "x/y", "https://github.com/org/x/y/pull/3064"},
		{"no host", "x/y", "/x/y/pull/3064"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
			id := f.seedObservationRun(t, run.CreateRunParams{Repo: tc.repo}, tc.prURL)

			w := f.postObserveID(t, id.String())
			assertObserveRefusal(t, w, http.StatusConflict, "record_merge_observation_pr_url_repo_mismatch")
			if rows := f.observationRowsFor(t, id); len(rows) != 0 {
				t.Errorf("rows = %d, want 0: a URL that is not this run's PR must never gain merge evidence", len(rows))
			}
			if f.reader.calls != 0 {
				t.Errorf("forge calls = %d, want 0: a mismatch must be refused BEFORE the forge read", f.reader.calls)
			}
		})
	}
}

// Rung 5b, forge half. The run authenticates against a NON-GitHub forge (a
// "<forge>:<id>" credential ref), so a GitHub-style /pull/ URL cannot be its
// pull request. The repo field MATCHES the URL here deliberately: this case can
// only pass because of the forge condition, not the owner/name comparison.
func TestRecordMergeObservationForgeMismatch(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
	ref := "gitlab:4242"
	id := f.seedObservationRun(t, run.CreateRunParams{Repo: "x/y", InstallationRef: &ref},
		"https://github.com/x/y/pull/3064")

	w := f.postObserveID(t, id.String())
	assertObserveRefusal(t, w, http.StatusConflict, "record_merge_observation_pr_url_repo_mismatch")
	if rows := f.observationRowsFor(t, id); len(rows) != 0 {
		t.Errorf("rows = %d, want 0", len(rows))
	}
	if f.reader.calls != 0 {
		t.Errorf("forge calls = %d, want 0", f.reader.calls)
	}
}

// Rung 5b must not refuse a legitimate run. Two shapes that LOOK like
// mismatches and are not: a case-differing URL spelling (GitHub repo names are
// case-insensitive, so it is the SAME repository) and an enterprise host (the
// run row records no host, so the host is not what is being compared).
func TestRecordMergeObservationAcceptsEquivalentPRURLs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		repo  string
		prURL string
	}{
		{"case differs", "x/y", "https://github.com/X/Y/pull/3064"},
		{"enterprise host", "x/y", "https://github.example.test/x/y/pull/3064"},
		{"trailing path segment", "x/y", "https://github.com/x/y/pull/3064/files"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
			id := f.seedObservationRun(t, run.CreateRunParams{Repo: tc.repo}, tc.prURL)

			w := f.postObserveID(t, id.String())
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (this URL names the run's own repository):\n%s",
					w.Code, w.Body.String())
			}
			if rows := f.observationRowsFor(t, id); len(rows) != 1 {
				t.Errorf("rows = %d, want exactly 1", len(rows))
			}
		})
	}
}

// Rung 6, fail-closed half: an unreadable chain is a 500 and NEVER a write. A
// verb whose whole job is deciding whether evidence is MISSING must not treat
// "unknown" as "absent".
func TestRecordMergeObservationChainReadFailureFailsClosed(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
	f.s.cfg.AuditRepo = &msListCategoryErrAudit{
		Repository: f.audit, failCategory: CategoryPRMerged, err: errors.New("chain unreadable"),
	}
	w := f.postObserve(t)
	assertObserveRefusal(t, w, http.StatusInternalServerError, "internal_error")
	f.s.cfg.AuditRepo = f.audit
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want 0: an unreadable chain must not license a write", len(rows))
	}
	if f.reader.calls != 0 {
		t.Errorf("forge calls = %d, want 0: unknown evidence must not reach the forge", f.reader.calls)
	}
}

// Rung 7.
func TestRecordMergeObservationForgeUnavailable(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{err: errors.New("forge down")})
	w := f.postObserve(t)
	assertObserveRefusal(t, w, http.StatusBadGateway, "record_merge_observation_forge_unavailable")
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want 0 on a refusal", len(rows))
	}
}

// Rung 8 — THE guard that stops the verb manufacturing evidence for a change
// that never shipped. Bad state is definitional: Merged:false IS a not-merged
// forge answer.
func TestRecordMergeObservationPRNotMerged(t *testing.T) {
	t.Parallel()
	notMerged := mergedPR()
	notMerged.Merged = false
	notMerged.State = "open"
	f := newObservationFixture(t, &fakePRStateReader{pr: notMerged})

	w := f.postObserve(t)
	assertObserveRefusal(t, w, http.StatusConflict, "record_merge_observation_pr_not_merged")
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want 0: an unmerged PR must never gain merge evidence", len(rows))
	}
	// And the consequence that matters: reconcile-merge is still refused, so no
	// path exists from an unmerged PR to a `succeeded` run.
	rec := f.postReconcile(t)
	assertObserveRefusal(t, rec, http.StatusConflict, "reconcile_merge_pr_not_merged")
}

// Rung 9 — merged but no merge commit SHA. This is also the rung that gives a
// GitLab run a truthful NAMED refusal until that adapter's deferred half lands.
func TestRecordMergeObservationNoMergeCommit(t *testing.T) {
	t.Parallel()
	noSHA := mergedPR()
	noSHA.MergeCommitSHA = ""
	f := newObservationFixture(t, &fakePRStateReader{pr: noSHA})

	w := f.postObserve(t)
	assertObserveRefusal(t, w, http.StatusConflict, "record_merge_observation_no_merge_commit")
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want 0: an observation with no commit must not be recorded", len(rows))
	}
}

// Rung 10 (binding approval condition 2) — merged, WITH a SHA, but a nil
// merged_at. The payload and the response both promise the forge's real merge
// time, so a row here would claim evidence it does not carry. The SHA is
// deliberately present: this test can only pass because of the timestamp guard
// specifically, not because the rung-9 SHA guard caught it first.
func TestRecordMergeObservationNoMergeTimestamp(t *testing.T) {
	t.Parallel()
	noTime := mergedPR()
	noTime.MergedAt = nil
	f := newObservationFixture(t, &fakePRStateReader{pr: noTime})

	w := f.postObserve(t)
	assertObserveRefusal(t, w, http.StatusConflict, "record_merge_observation_no_merge_timestamp")
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want 0: a partial observation must not be recorded", len(rows))
	}
	// The refusal must be reachable, i.e. the run is otherwise fully eligible:
	// giving it a timestamp turns the SAME request into a success.
	noTime.MergedAt = mergedPR().MergedAt
	ok := f.postObserve(t)
	if ok.Code != http.StatusOK {
		t.Fatalf("with a timestamp status = %d, want 200 (the run must be otherwise eligible):\n%s",
			ok.Code, ok.Body.String())
	}
}

// A nil *forge.PullRequest with a nil error is the same UNKNOWN as an error and
// must never be read as a merge. Guarded alongside rung 8 in one condition, so
// it gets its own assertion.
func TestRecordMergeObservationNilPRIsNotAMerge(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: nil})
	w := f.postObserve(t)
	assertObserveRefusal(t, w, http.StatusConflict, "record_merge_observation_pr_not_merged")
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want 0", len(rows))
	}
}

// An audit append failure is a 500, and the chain stays empty.
func TestRecordMergeObservationAppendFailureIsAnError(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
	f.s.cfg.AuditRepo = &msAppendErrAudit{Repository: f.audit, err: errors.New("chain down")}
	w := f.postObserve(t)
	assertObserveRefusal(t, w, http.StatusInternalServerError, "internal_error")
	f.s.cfg.AuditRepo = f.audit
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want 0: a failed append must not be reported as recorded", len(rows))
	}
}

// plantedObserveAppendErrCause is a marker-bearing error text (E45.94/#3631,
// binding approval condition 2) in the style of
// error_redaction_integration_test.go's planted internals.
const plantedObserveAppendErrCause = "storage: pgx: SQLSTATE 08006 dialing host=db.internal.example.com:5432 failed"

// TestRecordMergeObservationAppendFailure_CauseIsOperatorOnly is E45.94/#3631's
// SURFACE B control. The append-failure 500 body must carry run_id + error_ref
// and NEITHER the planted marker NOR an `error` details key, while the
// captured operator log record carries the marker under the dedicated `cause`
// attribute. This is a CONFORMANCE change, not a body-content fix: the body
// assertions here are expected to pass BOTH before and after the production
// edit (the 5xx default-deny allow-list already stripped a plain "error" key);
// only the `cause`-log-attribute assertion discriminates the internalCauseKey
// routing.
// COUNTERFACTUAL VEHICLE: reverting to the plain map[string]any{"error":
// aerr.Error()} details key turns ONLY the cause-attribute assertion RED.
func TestRecordMergeObservationAppendFailure_CauseIsOperatorOnly(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
	var logBuf bytes.Buffer
	f.s.cfg.Logger = slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.s.cfg.AuditRepo = &msAppendErrAudit{Repository: f.audit, err: errors.New(plantedObserveAppendErrCause)}
	w := f.postObserve(t)
	f.s.cfg.AuditRepo = f.audit

	assertObserveRefusal(t, w, http.StatusInternalServerError, "internal_error")

	body := w.Body.String()
	if strings.Contains(body, plantedObserveAppendErrCause) {
		t.Errorf("shipped body leaked the planted cause: %s", body)
	}
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v\n%s", err, body)
	}
	// This fixture posts directly to the handler (bypassing the requestID
	// middleware, per postObserveWith's contract), so error_ref is empty by
	// this test's own construction — not asserted here; see
	// TestWriteError_5xxSetsErrorRefFromRequestID for that contract.
	if _, ok := env.Error.Details["error"]; ok {
		t.Error("details carries an `error` key, want it absent")
	}
	if got, ok := env.Error.Details["run_id"]; !ok || got == "" {
		t.Errorf("details.run_id = %v, want the run's id present", got)
	}

	if !strings.Contains(logBuf.String(), plantedObserveAppendErrCause) {
		t.Errorf("operator log must carry the planted cause; log:\n%s", logBuf.String())
	}
	var logLine struct {
		Cause string `json:"cause"`
	}
	found := false
	for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
		if line == "" {
			continue
		}
		if err := json.Unmarshal([]byte(line), &logLine); err == nil && logLine.Cause == plantedObserveAppendErrCause {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("no log record carried the planted cause under the `cause` attribute; log:\n%s", logBuf.String())
	}
}

// ---------------------------------------------------------------------------
// Happy path + idempotence.
// ---------------------------------------------------------------------------

// TestRecordMergeObservationAppendsOneEntry pins the success ladder end to end:
// exactly one entry, actor_kind user with the authenticated subject, and EVERY
// payload key — including the two timestamps whose separation is the reason
// this category is distinct from pr_merged.
func TestRecordMergeObservationAppendsOneEntry(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
	before := time.Now().UTC()

	w := f.postObserve(t)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp recordMergeObservationResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.AlreadyRecorded {
		t.Error("already_recorded = true, want false on the first observation")
	}
	if resp.Observation.MergeCommitSHA != "cafebabe1234" {
		t.Errorf("response merge_commit_sha = %q, want cafebabe1234", resp.Observation.MergeCommitSHA)
	}

	// The forge read used the run's own repo and PR number.
	if f.reader.lastRepo.Owner != "x" || f.reader.lastRepo.Name != "y" {
		t.Errorf("forge repo = %v, want x/y", f.reader.lastRepo)
	}
	if f.reader.lastNum != 3064 {
		t.Errorf("forge pr number = %d, want 3064", f.reader.lastNum)
	}

	rows := f.observationRows(t)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want exactly 1", len(rows))
	}
	e := rows[0]
	if e.ActorKind == nil || *e.ActorKind != audit.ActorUser {
		t.Errorf("actor_kind = %v, want user (an operator-invoked observation)", e.ActorKind)
	}
	// The EXACT subject the request installed, not merely "non-empty": the
	// handler substitutes "anonymous" when no identity is present, so a
	// non-empty assertion passes with identity propagation entirely broken
	// while guarding an audit-accountability claim.
	if e.ActorSubject == nil {
		t.Errorf("actor_subject = nil, want the authenticated %q", observationSubject)
	} else if *e.ActorSubject != observationSubject {
		t.Errorf("actor_subject = %q, want the authenticated %q", *e.ActorSubject, observationSubject)
	}
	var p struct {
		RunID                  string `json:"run_id"`
		PullRequestURL         string `json:"pull_request_url"`
		PullRequestNumber      int    `json:"pull_request_number"`
		MergeCommitSHA         string `json:"merge_commit_sha"`
		MergedAt               string `json:"merged_at"`
		ObservedAt             string `json:"observed_at"`
		ReconciledAfterTheFact bool   `json:"reconciled_after_the_fact"`
	}
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if p.RunID != f.runID.String() {
		t.Errorf("payload run_id = %q, want %q", p.RunID, f.runID)
	}
	if p.PullRequestURL != "https://github.com/x/y/pull/3064" {
		t.Errorf("payload pull_request_url = %q", p.PullRequestURL)
	}
	if p.PullRequestNumber != 3064 {
		t.Errorf("payload pull_request_number = %d, want 3064", p.PullRequestNumber)
	}
	if p.MergeCommitSHA != "cafebabe1234" {
		t.Errorf("payload merge_commit_sha = %q, want cafebabe1234", p.MergeCommitSHA)
	}
	if !p.ReconciledAfterTheFact {
		t.Error("payload reconciled_after_the_fact = false, want true")
	}
	// merged_at is the FORGE's value, not now(); observed_at is now(). The two
	// being DIFFERENT is the whole reason this category is not a synthetic
	// pr_merged row.
	gotMerged, err := time.Parse(time.RFC3339Nano, p.MergedAt)
	if err != nil {
		t.Fatalf("parse merged_at %q: %v", p.MergedAt, err)
	}
	wantMerged := time.Date(2026, 8, 30, 12, 34, 56, 0, time.UTC)
	if !gotMerged.Equal(wantMerged) {
		t.Errorf("payload merged_at = %v, want the FORGE's %v (never now())", gotMerged, wantMerged)
	}
	gotObserved, err := time.Parse(time.RFC3339Nano, p.ObservedAt)
	if err != nil {
		t.Fatalf("parse observed_at %q: %v", p.ObservedAt, err)
	}
	if gotObserved.Before(before) {
		t.Errorf("payload observed_at = %v, want >= the pre-call wall clock %v", gotObserved, before)
	}
	if gotObserved.Equal(gotMerged) {
		t.Error("observed_at equals merged_at; the two timestamps must be recorded independently")
	}
}

// ---------------------------------------------------------------------------
// Rung 0 — the write:runs auth rung (E45.95 / #3635). One test per named mode.
//
// This SUPERSEDES the former TestRecordMergeObservationAnonymousFallback, which
// posted with no identity and asserted 200 with actor_subject "anonymous". That
// shape is no longer reachable through the route: an anonymous POST is refused
// 401 before the run_id is even parsed. The handler's "anonymous" substitution
// survives only as a defensive default.
//
// Every refusal case asserts the status AND the machine error code AND reads
// COMMITTED STATE back through the real audit repository (zero
// merge_observation_recorded rows) AND that the forge was never called — error
// identity alone is insufficient for a control whose effect is a persisted row.
// ---------------------------------------------------------------------------

// (a) No identity at all -> 401.
func TestRecordMergeObservationRequiresAuthentication(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})

	w := f.postObserveWith(t, f.runID.String(), nil)
	assertObserveRefusal(t, w, http.StatusUnauthorized, "authentication_required")
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want 0: an unauthenticated POST must append nothing", len(rows))
	}
	if f.reader.calls != 0 {
		t.Errorf("forge calls = %d, want 0: rung 0 precedes the forge read", f.reader.calls)
	}
}

// (b) A bearer whose scope set is DISJOINT from the requirement -> 403, with
// details.required_scope naming write:runs. The scope set is disjoint BY
// CONSTRUCTION, so the refusal cannot come from a fixture guard.
func TestRecordMergeObservationRefusesInsufficientScope(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})

	w := f.postObserveWith(t, f.runID.String(), &Identity{
		Subject: "svc:operator", TokenID: "tok", Scopes: []string{"read:runs"},
	})
	assertObserveRefusal(t, w, http.StatusForbidden, "insufficient_scope")
	if body := w.Body.String(); !strings.Contains(body, `"required_scope"`) ||
		!strings.Contains(body, "write:runs") {
		t.Errorf("body = %s, want details.required_scope naming write:runs", body)
	}
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want 0 on a refusal", len(rows))
	}
	if f.reader.calls != 0 {
		t.Errorf("forge calls = %d, want 0", f.reader.calls)
	}
}

// (c) A run-bound fhm_ token -> 403. It carries mcp:read (plus the two
// conditional run-bound write scopes), never write:runs, and this handler does
// NOT authorize a run-bound token by SUBJECT — which is what the /mcp table's
// runBoundSubjectOK:false mirrors.
func TestRecordMergeObservationRefusesRunBoundToken(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})

	w := f.postObserveWith(t, f.runID.String(), &Identity{
		Subject: "mcp:run:" + f.runID.String(),
		TokenID: "tok",
		Scopes:  []string{scopeRunBoundRead, scopeRunBoundRetry, scopeRunBoundScopeAmendments},
	})
	assertObserveRefusal(t, w, http.StatusForbidden, "insufficient_scope")
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want 0 on a refusal", len(rows))
	}
	if f.reader.calls != 0 {
		t.Errorf("forge calls = %d, want 0", f.reader.calls)
	}
}

// (d) A COOKIE SESSION (TokenID == "") is ADMITTED. requireWriteScope exempts
// it by its documented contract, so this change tightens nothing on the
// browser/OAuth-session path. Pinned so the exemption cannot silently vanish
// either — a cookie operator locked out of a recovery verb would be a
// regression with no other failing test.
func TestRecordMergeObservationAdmitsCookieSession(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})

	w := f.postObserveWith(t, f.runID.String(), &Identity{Subject: observationSubject})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (cookie sessions bypass scope enforcement):\n%s",
			w.Code, w.Body.String())
	}
	rows := f.observationRows(t)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want exactly 1", len(rows))
	}
	if rows[0].ActorSubject == nil || *rows[0].ActorSubject != observationSubject {
		t.Errorf("actor_subject = %v, want %q", rows[0].ActorSubject, observationSubject)
	}
	if rows[0].ActorKind == nil || *rows[0].ActorKind != audit.ActorUser {
		t.Errorf("actor_kind = %v, want user", rows[0].ActorKind)
	}
}

// (e) A bearer HOLDING write:runs is ADMITTED — the positive control that makes
// every refusal above evidence rather than an artifact of a broken fixture.
func TestRecordMergeObservationAdmitsWriteRunsBearer(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})

	id := observeWriteRunsBearer()
	w := f.postObserveWith(t, f.runID.String(), &id)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if rows := f.observationRows(t); len(rows) != 1 {
		t.Fatalf("rows = %d, want exactly 1", len(rows))
	}
	if f.reader.calls != 1 {
		t.Errorf("forge calls = %d, want 1: an admitted call reads the forge", f.reader.calls)
	}
}

// TestRecordMergeObservationCredentialScope pins the credential-scope ladder
// the handler resolves for the forge read. The fake reader records lastScope
// and nothing read it, so a regression in the InstallationRef / legacy
// InstallationID selection passed the suite while live forge reads used the
// wrong scope — or none at all.
func TestRecordMergeObservationCredentialScope(t *testing.T) {
	t.Parallel()
	legacyID := int64(777)
	ref := "424242"
	otherRef := "515151"
	cases := []struct {
		name    string
		params  run.CreateRunParams
		wantRef string
	}{
		// The ADR-057 / ADR-058 forge-neutral ref is authoritative when set.
		{"installation ref", run.CreateRunParams{Repo: "x/y", InstallationRef: &ref}, "424242"},
		// Legacy fallback: no ref recorded, so the GitHub installation id is
		// what the scope must carry.
		{"legacy installation id", run.CreateRunParams{Repo: "x/y", InstallationID: &legacyID}, "777"},
		// Both present: the ref WINS. Asserting the fallback alone would pass
		// with the ladder inverted.
		{
			"ref wins over legacy id",
			run.CreateRunParams{Repo: "x/y", InstallationRef: &otherRef, InstallationID: &legacyID},
			"515151",
		},
		// Neither recorded: the zero scope, which the production reader
		// rejects — surfacing as the forge-unavailable rung rather than a
		// silent unauthenticated read.
		{"neither recorded", run.CreateRunParams{Repo: "x/y"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
			id := f.seedObservationRun(t, tc.params, "https://github.com/x/y/pull/3064")

			w := f.postObserveID(t, id.String())
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
			}
			if f.reader.calls != 1 {
				t.Fatalf("forge calls = %d, want 1", f.reader.calls)
			}
			if got := f.reader.lastScope.Ref(); got != tc.wantRef {
				t.Errorf("credential scope ref = %q, want %q", got, tc.wantRef)
			}
		})
	}
}

// TestRecordMergeObservationIsIdempotent pins the claim the code actually
// makes (binding approval condition 3): a SEQUENTIAL repeat POST appends
// nothing and reports already_recorded. It deliberately does NOT claim
// exactly-one under concurrency — the read-then-append is not atomic and this
// test structurally cannot observe that; the handler's doc comment states the
// weaker guarantee and why a concurrent duplicate is inert.
func TestRecordMergeObservationIsIdempotent(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})

	if w := f.postObserve(t); w.Code != http.StatusOK {
		t.Fatalf("first POST status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	callsAfterFirst := f.reader.calls

	w := f.postObserve(t)
	if w.Code != http.StatusOK {
		t.Fatalf("second POST status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp recordMergeObservationResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.AlreadyRecorded {
		t.Error("already_recorded = false on the second POST, want true")
	}
	if resp.Observation.MergeCommitSHA != "" {
		t.Errorf("observation = %+v, want empty on a no-op: the call appended nothing and must not claim it did",
			resp.Observation)
	}
	if rows := f.observationRows(t); len(rows) != 1 {
		t.Errorf("rows = %d, want still exactly 1 after a sequential repeat POST", len(rows))
	}
	if f.reader.calls != callsAfterFirst {
		t.Errorf("forge calls = %d, want unchanged at %d: an already-observed run must not round-trip the forge",
			f.reader.calls, callsAfterFirst)
	}
}

// A run whose merge was already seen LIVE (a pr_merged row) must no-op rather
// than adding a second, competing observation under a different category.
func TestRecordMergeObservationNoOpsOnExistingPRMerged(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
	f.observeMerge(t) // seeds pr_merged

	w := f.postObserve(t)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var resp recordMergeObservationResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.AlreadyRecorded {
		t.Error("already_recorded = false, want true when pr_merged is already on the chain")
	}
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("merge_observation_recorded rows = %d, want 0: a live observation must not draw a second, competing record", len(rows))
	}
	if f.reader.calls != 0 {
		t.Errorf("forge calls = %d, want 0", f.reader.calls)
	}
}

// ---------------------------------------------------------------------------
// Cross-layer.
// ---------------------------------------------------------------------------

// TestRecordThenReconcileSettlesStrandedRun walks the issue's OWN shape in one
// pass, across every layer scope.files spans — forge read -> audit append ->
// evidence gate -> stage transition -> run completion. Per-layer units all pass
// while this seam breaks, which is the #618 shape.
//
// The run starts exactly as run 96dcade0 sits today: merged on the forge, zero
// merge evidence on its chain, review stage parked at awaiting_approval, run
// stuck `running`.
func TestRecordThenReconcileSettlesStrandedRun(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})

	// 1. Before the observation, reconcile is correctly refused — the evidence
	//    it needs cannot appear, which is the defect #3136 reports.
	assertObserveRefusal(t, f.postReconcile(t), http.StatusConflict, "reconcile_merge_pr_not_merged")
	if got := f.stageState(t, f.stages[run.StageTypeReview].ID); got != run.StageStateAwaitingApproval {
		t.Fatalf("review stage = %q, want still awaiting_approval", got)
	}

	// 2. Observe. The forge answers merged; exactly one entry lands carrying
	//    the forge's SHA and timestamp.
	if w := f.postObserve(t); w.Code != http.StatusOK {
		t.Fatalf("observe status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	rows := f.observationRows(t)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want exactly 1", len(rows))
	}
	var p struct {
		MergeCommitSHA string `json:"merge_commit_sha"`
		MergedAt       string `json:"merged_at"`
	}
	if err := json.Unmarshal(rows[0].Payload, &p); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if p.MergeCommitSHA != "cafebabe1234" || p.MergedAt == "" {
		t.Errorf("payload carries sha=%q merged_at=%q, want the forge's values", p.MergeCommitSHA, p.MergedAt)
	}

	// 3. Settle. The settling verb reads only the chain and now finds evidence.
	w := f.postReconcile(t)
	if w.Code != http.StatusOK {
		t.Fatalf("reconcile status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	var rec reconcileMergeResponse
	if err := json.Unmarshal(w.Body.Bytes(), &rec); err != nil {
		t.Fatalf("decode reconcile response: %v", err)
	}
	foundReview := false
	for _, sup := range rec.Superseded {
		if sup.StageType == string(run.StageTypeReview) {
			foundReview = true
			if sup.Reason != supersedeReasonOperatorReconcile {
				t.Errorf("review supersede reason = %q, want %q", sup.Reason, supersedeReasonOperatorReconcile)
			}
		}
	}
	if !foundReview {
		t.Errorf("reconcile superseded %+v, want the review stage among them", rec.Superseded)
	}
	if got := f.stageState(t, f.stages[run.StageTypeReview].ID); got != run.StageStateSuperseded {
		t.Errorf("review stage = %q, want superseded", got)
	}
	after, err := f.runRepo.GetRun(context.Background(), f.runID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if after.State != run.StateSucceeded {
		t.Fatalf("run state = %q, want succeeded: the observe/settle pair must fully settle a stranded run", after.State)
	}
	if rec.RunState != string(run.StateSucceeded) {
		t.Errorf("reconcile response run_state = %q, want succeeded", rec.RunState)
	}
}

// TestRecordMergeObservationRouteRegistered pins the wire surface: the route
// exists on the real mux at the documented method+path, so an operator calling
// the documented verb reaches the handler rather than a 404.
func TestRecordMergeObservationRouteRegistered(t *testing.T) {
	t.Parallel()
	s := New(Config{Addr: "127.0.0.1:0"})
	req := httptest.NewRequest(http.MethodPost,
		"/v0/runs/"+uuid.NewString()+"/record-merge-observation", nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code == http.StatusNotFound || w.Code == http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want the route to resolve (any non-404/405):\n%s", w.Code, w.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Forge-family resolution (E64.40 / #3151). The handler was GitHub-URL-shaped
// end to end; these tests pin the widened family-aware resolution + per-forge
// reader dispatch, without which the GitLab acceptance criterion is unreachable.
// ---------------------------------------------------------------------------

// A GitLab run resolves its canonical /-/merge_requests/<n> URL, dispatches
// through the (fake) reader, and records ONE row carrying the forge's SHA and
// merged_at. Before the widening a gitlab:<id> run drew a 409 at rung 5b BEFORE
// the forge was ever read.
func TestRecordMergeObservationGitLabHappyPath(t *testing.T) {
	t.Parallel()
	reader := &fakePRStateReader{pr: mergedPR()}
	f := newObservationFixture(t, reader)
	id := f.seedObservationRun(t, run.CreateRunParams{
		Repo: "group/project", InstallationRef: ptrString("gitlab:5"),
	}, "https://gitlab.com/group/project/-/merge_requests/7")

	w := f.postObserveID(t, id.String())
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if reader.calls != 1 {
		t.Errorf("forge calls = %d, want 1", reader.calls)
	}
	if reader.lastNum != 7 {
		t.Errorf("forge merge-request number = %d, want 7 (the iid from the URL)", reader.lastNum)
	}
	rows := f.observationRowsFor(t, id)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want exactly 1", len(rows))
	}
	var p struct {
		MergeCommitSHA string `json:"merge_commit_sha"`
		MergedAt       string `json:"merged_at"`
	}
	if err := json.Unmarshal(rows[0].Payload, &p); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if p.MergeCommitSHA != "cafebabe1234" || p.MergedAt == "" {
		t.Errorf("payload sha=%q merged_at=%q, want the forge's values", p.MergeCommitSHA, p.MergedAt)
	}
}

// Binding approval condition 1: a run whose persisted URL uses the LEGACY bare
// /merge_requests/<n> shape (no /-/ separator) must also resolve and record.
func TestRecordMergeObservationGitLabLegacyURLShape(t *testing.T) {
	t.Parallel()
	reader := &fakePRStateReader{pr: mergedPR()}
	f := newObservationFixture(t, reader)
	id := f.seedObservationRun(t, run.CreateRunParams{
		Repo: "group/project", InstallationRef: ptrString("gitlab:5"),
	}, "https://gitlab.com/group/project/merge_requests/7")

	w := f.postObserveID(t, id.String())
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (the legacy /merge_requests/ shape must resolve):\n%s", w.Code, w.Body.String())
	}
	if reader.lastNum != 7 {
		t.Errorf("forge merge-request number = %d, want 7", reader.lastNum)
	}
	if rows := f.observationRowsFor(t, id); len(rows) != 1 {
		t.Errorf("rows = %d, want exactly 1", len(rows))
	}
}

// Cross-forge refusals, both directions. The URL shape's forge family must
// match the run's forge family; if it does not, the handler confirms a pull
// request that is not this run's — refused at 409 BEFORE the reader is dialed.
func TestRecordMergeObservationCrossForgeRefused(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		repo  string
		ref   *string
		prURL string
	}{
		{
			"github ref + gitlab merge-request url", "group/project", nil,
			"https://gitlab.com/group/project/-/merge_requests/7",
		},
		{
			"gitlab ref + github pull url", "x/y", ptrString("gitlab:5"),
			"https://github.com/x/y/pull/7",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reader := &fakePRStateReader{pr: mergedPR()}
			f := newObservationFixture(t, reader)
			id := f.seedObservationRun(t, run.CreateRunParams{Repo: tc.repo, InstallationRef: tc.ref}, tc.prURL)

			w := f.postObserveID(t, id.String())
			assertObserveRefusal(t, w, http.StatusConflict, "record_merge_observation_pr_url_repo_mismatch")
			if rows := f.observationRowsFor(t, id); len(rows) != 0 {
				t.Errorf("rows = %d, want 0: a cross-forge URL must never gain merge evidence", len(rows))
			}
			if reader.calls != 0 {
				t.Errorf("forge calls = %d, want 0: a family mismatch must be refused BEFORE the forge read", reader.calls)
			}
		})
	}
}

// An UNKNOWN forge id has no recognised URL shape, so it fails closed at the
// mismatch rung rather than dispatching a github/gitlab reader at it.
func TestRecordMergeObservationUnknownForgeRefused(t *testing.T) {
	t.Parallel()
	reader := &fakePRStateReader{pr: mergedPR()}
	f := newObservationFixture(t, reader)
	id := f.seedObservationRun(t, run.CreateRunParams{
		Repo: "x/y", InstallationRef: ptrString("bitbucket:9"),
	}, "https://github.com/x/y/pull/7")

	w := f.postObserveID(t, id.String())
	assertObserveRefusal(t, w, http.StatusConflict, "record_merge_observation_pr_url_repo_mismatch")
	if rows := f.observationRowsFor(t, id); len(rows) != 0 {
		t.Errorf("rows = %d, want 0", len(rows))
	}
	if reader.calls != 0 {
		t.Errorf("forge calls = %d, want 0: an unimplemented forge must not reach the reader", reader.calls)
	}
}

// Reader fallback contract, GitHub half (binding approval condition 2): a
// github-family run resolves ONLY through cfg.GitHub. With cfg.GitHub nil and
// cfg.PRStateReader nil it returns 503 EVEN WITH a populated registry — registry
// availability must never change a GitHub outcome, so the registered forge is
// never dialed.
func TestRecordMergeObservationGitHubNeverFallsToRegistry(t *testing.T) {
	registrySnap := forge.SnapshotRegistry()
	t.Cleanup(func() { forge.RestoreRegistry(registrySnap) })
	registered := &fakeForgeReader{name: observationForgeGitHub, pr: mergedPR()}
	forge.Register(registered)

	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
	f.s.cfg.PRStateReader = nil // cfg.GitHub is already nil in the fixture
	// The fixture run carries no InstallationRef, so it is a github-family run.
	w := f.postObserve(t)
	assertObserveRefusal(t, w, http.StatusServiceUnavailable, "record_merge_observation_unconfigured")
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want 0", len(rows))
	}
	if registered.calls != 0 {
		t.Errorf("registered forge calls = %d, want 0: a github run must never fall through to the registry", registered.calls)
	}
}

// Reader fallback contract, non-github half: a gitlab-family run with
// cfg.PRStateReader nil and a ForgeResolver that ERRORS fails closed to 503 with
// no rows, never a nil dispatch.
func TestRecordMergeObservationResolverErrorFailsClosed(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
	f.s.cfg.PRStateReader = nil
	// The resolver returns a WORKING reader ALONGSIDE the error, so the
	// error-return arm is the SOLE control: if it is deleted the merged reader
	// is dialed and a row lands. The fake counts calls, so the counterfactual
	// RED cannot pass for the wrong reason (an unreachable reader).
	resolved := &fakeForgeReader{name: observationForgeGitLab, pr: mergedPR()}
	f.s.cfg.ForgeResolver = func(string) (forge.Forge, error) {
		return resolved, errors.New("resolver down")
	}
	id := f.seedObservationRun(t, run.CreateRunParams{
		Repo: "group/project", InstallationRef: ptrString("gitlab:5"),
	}, "https://gitlab.com/group/project/-/merge_requests/7")

	w := f.postObserveID(t, id.String())
	assertObserveRefusal(t, w, http.StatusServiceUnavailable, "record_merge_observation_unconfigured")
	if rows := f.observationRowsFor(t, id); len(rows) != 0 {
		t.Errorf("rows = %d, want 0: a resolver error must not license a write", len(rows))
	}
	if resolved.calls != 0 {
		t.Errorf("resolved forge calls = %d, want 0: a resolver error must not dial the reader", resolved.calls)
	}
}

// A ForgeResolver that returns a TYPED-NIL forge (a nil *fakeForgeReader
// wrapped in a non-nil forge.Forge interface) must fail closed to 503, never
// panic on the first GetPullRequest dispatch. isNilForge guards the typed-nil
// case a bare `f == nil` misses; without it this run would dispatch against a
// nil pointer and crash the handler.
func TestRecordMergeObservationResolverTypedNilFailsClosed(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
	f.s.cfg.PRStateReader = nil
	f.s.cfg.ForgeResolver = func(string) (forge.Forge, error) {
		var typedNil *fakeForgeReader // (*fakeForgeReader)(nil)
		return typedNil, nil          // non-nil interface wrapping a nil pointer
	}
	id := f.seedObservationRun(t, run.CreateRunParams{
		Repo: "group/project", InstallationRef: ptrString("gitlab:5"),
	}, "https://gitlab.com/group/project/-/merge_requests/7")

	w := f.postObserveID(t, id.String())
	assertObserveRefusal(t, w, http.StatusServiceUnavailable, "record_merge_observation_unconfigured")
	if rows := f.observationRowsFor(t, id); len(rows) != 0 {
		t.Errorf("rows = %d, want 0: a typed-nil resolver forge must not license a write", len(rows))
	}
}

// The DEFAULT resolver (nil ForgeResolver -> forge.Get) dispatches a gitlab run
// through the process registry. Registers a fake under "gitlab" and leaves
// ForgeResolver nil, proving the production default reaches the registered forge.
func TestRecordMergeObservationDefaultResolverUsesRegistry(t *testing.T) {
	registrySnap := forge.SnapshotRegistry()
	t.Cleanup(func() { forge.RestoreRegistry(registrySnap) })
	registered := &fakeForgeReader{name: observationForgeGitLab, pr: mergedPR()}
	forge.Register(registered)

	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
	f.s.cfg.PRStateReader = nil // force the fallback ladder
	f.s.cfg.ForgeResolver = nil // and the forge.Get default within it
	id := f.seedObservationRun(t, run.CreateRunParams{
		Repo: "group/project", InstallationRef: ptrString("gitlab:5"),
	}, "https://gitlab.com/group/project/-/merge_requests/7")

	w := f.postObserveID(t, id.String())
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 via the registry default:\n%s", w.Code, w.Body.String())
	}
	if registered.calls != 1 {
		t.Errorf("registered forge calls = %d, want 1", registered.calls)
	}
	if rows := f.observationRowsFor(t, id); len(rows) != 1 {
		t.Errorf("rows = %d, want exactly 1", len(rows))
	}
}

// Cross-layer end to end through the REAL *forgegitlab.Forge against an httptest
// GitLab mux — proving the adapter's merged_at + merge_commit_sha decode reaches
// the recorded row, not only a fake's. Per-layer units each pass while the seam
// (a handler that refused the URL before the adapter ran) stays broken.
func TestRecordMergeObservationGitLabRealAdapterEndToEnd(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, nil)
	f.s.cfg.PRStateReader = realGitLabForge(t,
		`{"iid":7,"state":"merged","merge_commit_sha":"gl-mc-7","merged_at":"2026-08-30T12:34:56Z","target_branch":"main"}`,
		http.StatusOK)
	id := f.seedObservationRun(t, run.CreateRunParams{
		Repo: "group/project", InstallationRef: ptrString("gitlab:5"),
	}, "https://gitlab.com/group/project/-/merge_requests/7")

	w := f.postObserveID(t, id.String())
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	rows := f.observationRowsFor(t, id)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want exactly 1", len(rows))
	}
	var p struct {
		MergeCommitSHA string `json:"merge_commit_sha"`
		MergedAt       string `json:"merged_at"`
	}
	if err := json.Unmarshal(rows[0].Payload, &p); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if p.MergeCommitSHA != "gl-mc-7" {
		t.Errorf("payload merge_commit_sha = %q, want gl-mc-7 (read off the real adapter)", p.MergeCommitSHA)
	}
	gotMerged, err := time.Parse(time.RFC3339Nano, p.MergedAt)
	if err != nil {
		t.Fatalf("parse merged_at %q: %v", p.MergedAt, err)
	}
	if want := time.Date(2026, 8, 30, 12, 34, 56, 0, time.UTC); !gotMerged.Equal(want) {
		t.Errorf("payload merged_at = %v, want %v", gotMerged, want)
	}
}

// The partial-evidence rungs (no merge commit, no merge timestamp) fire for a
// GitLab run too, driven through the real adapter — the refusal is now generic,
// not a GitHub-only guard.
func TestRecordMergeObservationGitLabPartialEvidenceRefused(t *testing.T) {
	t.Parallel()
	t.Run("merged with null merge_commit_sha -> no_merge_commit", func(t *testing.T) {
		f := newObservationFixture(t, nil)
		f.s.cfg.PRStateReader = realGitLabForge(t,
			`{"iid":7,"state":"merged","merge_commit_sha":null,"merged_at":"2026-08-30T12:34:56Z","target_branch":"main"}`,
			http.StatusOK)
		id := f.seedObservationRun(t, run.CreateRunParams{
			Repo: "group/project", InstallationRef: ptrString("gitlab:5"),
		}, "https://gitlab.com/group/project/-/merge_requests/7")

		w := f.postObserveID(t, id.String())
		assertObserveRefusal(t, w, http.StatusConflict, "record_merge_observation_no_merge_commit")
		if rows := f.observationRowsFor(t, id); len(rows) != 0 {
			t.Errorf("rows = %d, want 0", len(rows))
		}
	})
	t.Run("merged with a SHA but null merged_at -> no_merge_timestamp", func(t *testing.T) {
		f := newObservationFixture(t, nil)
		f.s.cfg.PRStateReader = realGitLabForge(t,
			`{"iid":7,"state":"merged","merge_commit_sha":"gl-mc-7","merged_at":null,"target_branch":"main"}`,
			http.StatusOK)
		id := f.seedObservationRun(t, run.CreateRunParams{
			Repo: "group/project", InstallationRef: ptrString("gitlab:5"),
		}, "https://gitlab.com/group/project/-/merge_requests/7")

		w := f.postObserveID(t, id.String())
		assertObserveRefusal(t, w, http.StatusConflict, "record_merge_observation_no_merge_timestamp")
		if rows := f.observationRowsFor(t, id); len(rows) != 0 {
			t.Errorf("rows = %d, want 0", len(rows))
		}
	})
}

// TestObserveForgeMerge_Discriminators pins the SHARED forge-read ladder
// extracted in E45.87 / #3622, independently of either handler. It is what
// makes the extraction's behaviour-preservation checkable in one place: the
// observe verb's ten refusal rungs are the handler's mapping OF these
// discriminators, and the merge endpoint's observe rung falls open on every
// value but obsForgeOK.
//
// Bad state is seeded BY CONSTRUCTION — a PullRequest literal with Merged
// false, or an empty MergeCommitSHA, or a nil MergedAt; a recorded URL that
// names another repository — never by calling a guard inside the setup, so a
// deletion's RED lands on the classification assertion.
func TestObserveForgeMerge_Discriminators(t *testing.T) {
	t.Parallel()
	notMerged := func() *forge.PullRequest { p := mergedPR(); p.Merged = false; return p }
	noSHA := func() *forge.PullRequest { p := mergedPR(); p.MergeCommitSHA = ""; return p }
	noTS := func() *forge.PullRequest { p := mergedPR(); p.MergedAt = nil; return p }

	cases := []struct {
		name           string
		repo           string
		prURL          string
		ref            *string
		reader         *fakePRStateReader
		wantReason     obsForgeReason
		wantState      string
		wantForgeError bool
		wantForgeCalls int
	}{
		{
			name: "merged_with_sha_and_timestamp", repo: "x/y",
			prURL: "https://github.com/x/y/pull/7", reader: &fakePRStateReader{pr: mergedPR()},
			wantReason: obsForgeOK, wantState: "merged", wantForgeCalls: 1,
		},
		{
			name: "malformed_pr_url", repo: "x/y", prURL: "not-a-pull-request",
			reader:     &fakePRStateReader{pr: mergedPR()},
			wantReason: obsForgeMalformedTarget, wantState: "malformed_pr_url",
		},
		{
			name: "pr_url_names_another_repository", repo: "x/y",
			prURL: "https://github.com/other/repo/pull/7", reader: &fakePRStateReader{pr: mergedPR()},
			wantReason: obsForgeMismatchTarget, wantState: "pr_url_repo_mismatch",
		},
		{
			name: "pr_url_names_another_forge_family", repo: "x/y",
			prURL: "https://gitlab.com/x/y/-/merge_requests/7", reader: &fakePRStateReader{pr: mergedPR()},
			wantReason: obsForgeMismatchTarget, wantState: "pr_url_repo_mismatch",
		},
		{
			name: "no_forge_reader_wired", repo: "x/y", prURL: "https://github.com/x/y/pull/7",
			reader: nil, wantReason: obsForgeNoReader, wantState: "no_forge_reader",
		},
		{
			name: "get_pull_request_errors", repo: "x/y", prURL: "https://github.com/x/y/pull/7",
			reader: &fakePRStateReader{err: errors.New("forge boom")}, wantReason: obsForgeUnavailable,
			wantState: "forge_unavailable", wantForgeError: true, wantForgeCalls: 1,
		},
		{
			name: "forge_answers_nil_pull_request", repo: "x/y", prURL: "https://github.com/x/y/pull/7",
			reader: &fakePRStateReader{}, wantReason: obsForgeNotMerged, wantState: "not_merged", wantForgeCalls: 1,
		},
		{
			name: "forge_reports_not_merged", repo: "x/y", prURL: "https://github.com/x/y/pull/7",
			reader: &fakePRStateReader{pr: notMerged()}, wantReason: obsForgeNotMerged,
			wantState: "not_merged", wantForgeCalls: 1,
		},
		{
			name: "merged_without_merge_commit_sha", repo: "x/y", prURL: "https://github.com/x/y/pull/7",
			reader: &fakePRStateReader{pr: noSHA()}, wantReason: obsForgeNoMergeCommit,
			wantState: "merged_without_commit_sha", wantForgeCalls: 1,
		},
		{
			name: "merged_without_merge_timestamp", repo: "x/y", prURL: "https://github.com/x/y/pull/7",
			reader: &fakePRStateReader{pr: noTS()}, wantReason: obsForgeNoMergeTimestamp,
			wantState: "merged_without_timestamp", wantForgeCalls: 1,
		},
		{
			// A GitLab-family run whose recorded URL matches its family
			// resolves and reads exactly like the github one.
			name: "gitlab_family_merged", repo: "grp/proj",
			prURL: "https://gitlab.example.test/grp/proj/-/merge_requests/9",
			ref:   ptrString("gitlab:5"), reader: &fakePRStateReader{pr: mergedPR()},
			wantReason: obsForgeOK, wantState: "merged", wantForgeCalls: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Config{Addr: "127.0.0.1:0"})
			if tc.reader != nil {
				s.cfg.PRStateReader = tc.reader
			}
			prURL := tc.prURL
			runRow := &run.Run{
				ID: uuid.New(), Repo: tc.repo, PullRequestURL: &prURL, InstallationRef: tc.ref,
			}

			obs, reason, ferr := s.observeForgeMerge(context.Background(), runRow)
			if reason != tc.wantReason {
				t.Fatalf("reason = %d, want %d", reason, tc.wantReason)
			}
			if got := reason.forgeMergeState(); got != tc.wantState {
				t.Errorf("forgeMergeState() = %q, want %q", got, tc.wantState)
			}
			if (ferr != nil) != tc.wantForgeError {
				t.Errorf("forgeErr = %v, want non-nil = %v", ferr, tc.wantForgeError)
			}
			if tc.reader != nil && tc.reader.calls != tc.wantForgeCalls {
				t.Errorf("GetPullRequest calls = %d, want %d", tc.reader.calls, tc.wantForgeCalls)
			}
			if tc.wantReason != obsForgeOK {
				if obs != nil {
					t.Errorf("observation = %+v, want nil on a non-OK verdict", obs)
				}
				return
			}
			if obs == nil {
				t.Fatal("observation = nil on obsForgeOK")
			}
			if obs.PullRequestURL != prURL {
				t.Errorf("observation pr url = %q, want %q", obs.PullRequestURL, prURL)
			}
			if obs.MergeCommitSHA != "cafebabe1234" || obs.MergedAt != "2026-08-30T12:34:56Z" {
				t.Errorf("observation = %+v, want the forge's SHA and merge timestamp", obs)
			}
			if obs.ObservedAt == "" || obs.observedAtTime.IsZero() {
				t.Errorf("observed_at = %q / %v must both be set", obs.ObservedAt, obs.observedAtTime)
			}
			if obs.observedAtTime.Format(time.RFC3339Nano) != obs.ObservedAt {
				t.Errorf("observedAtTime %v and ObservedAt %q must be the SAME instant",
					obs.observedAtTime, obs.ObservedAt)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// E83.95 / #4222 gap 1 — the repository-installation credential fallback.
//
// Every test here reads through a REAL *githubclient.Client pointed at an
// httptest GitHub mux (cfg.PRStateReader nil, so prStateReaderFor resolves
// cfg.GitHub). That is load-bearing for the counterfactuals: with the fallback
// absent, the real client refuses the zero scope ("credential scope is empty")
// before issuing any request, which surfaces as the 502 forge-unavailable rung
// — a fake reader that ignores the scope could not tell the two apart.
// ---------------------------------------------------------------------------

// ghFallbackMux is the httptest GitHub serving the two reads the fallback
// performs: GET /repos/x/y/installation and GET /repos/x/y/pulls/{n}. Its hit
// counters are atomic because the handlers run on the server's goroutines.
type ghFallbackMux struct {
	installHits atomic.Int32
	prHits      atomic.Int32
	mu          sync.Mutex
	lastPR      string
	tokens      *fakeTokenProvider
	client      *githubclient.Client
}

// newGHFallbackMux answers /installation with installStatus (the id body on
// 200) and every pull request read with a merged PR carrying a SHA and a merge
// timestamp.
func newGHFallbackMux(t *testing.T, installStatus int, installID int64) *ghFallbackMux {
	t.Helper()
	m := &ghFallbackMux{tokens: &fakeTokenProvider{tok: "ghs_test"}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/x/y/installation", func(w http.ResponseWriter, _ *http.Request) {
		m.installHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(installStatus)
		if installStatus == http.StatusOK {
			_, _ = fmt.Fprintf(w, `{"id":%d}`, installID)
			return
		}
		_, _ = w.Write([]byte(`{"message":"Not Found"}`))
	})
	mux.HandleFunc("GET /repos/x/y/pulls/{num}", func(w http.ResponseWriter, r *http.Request) {
		m.prHits.Add(1)
		m.mu.Lock()
		m.lastPR = r.PathValue("num")
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"node_id":"PR_x","state":"closed","merged":true,` +
			`"merge_commit_sha":"cafebabe1234","merged_at":"2026-08-30T12:34:56Z"}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	m.client = &githubclient.Client{BaseURL: srv.URL, WebBaseURL: testGitHubWebBaseURL, Tokens: m.tokens,
		HTTP: srv.Client(), AppJWT: func() (string, error) { return "jwt", nil }}
	return m
}

func (m *ghFallbackMux) lastPRNumber() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastPR
}

// newFallbackFixture is an observation fixture whose forge read goes through
// the real client on mux, plus a credential-LESS run (no InstallationRef, no
// InstallationID) carrying the x/y #3064 URL — the e57262eb / 3ce12d9f shape.
func newFallbackFixture(t *testing.T, mux *ghFallbackMux) (*observationFixture, uuid.UUID) {
	t.Helper()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
	f.s.cfg.PRStateReader = nil
	f.s.cfg.GitHub = mux.client
	id := f.seedObservationRun(t, run.CreateRunParams{Repo: "x/y"}, "https://github.com/x/y/pull/3064")
	return f, id
}

// observationPayload decodes the source keys of a merge_observation_recorded row.
type observationPayload struct {
	PullRequestURL       string `json:"pull_request_url"`
	PullRequestNumber    int    `json:"pull_request_number"`
	CredentialSource     string `json:"credential_source"`
	PullRequestURLSource string `json:"pull_request_url_source"`
}

func decodeObservationPayload(t *testing.T, e *audit.Entry) observationPayload {
	t.Helper()
	var p observationPayload
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	return p
}

// errorDetail reads one details key off a refusal envelope.
func errorDetail(t *testing.T, w *httptest.ResponseRecorder, key string) any {
	t.Helper()
	var env struct {
		Error struct {
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v\n%s", err, w.Body.String())
	}
	return env.Error.Details[key]
}

// (a) A credential-less run reads through the App's installation on its own
// repository. COUNTERFACTUAL: delete the resolveRepoScope call (keep the zero
// scope) and the real client refuses before any request — 502
// record_merge_observation_forge_unavailable, zero rows — RED on the status.
func TestRecordMergeObservation_FallsBackToRepositoryInstallation(t *testing.T) {
	t.Parallel()
	mux := newGHFallbackMux(t, http.StatusOK, 4242)
	f, id := newFallbackFixture(t, mux)

	w := f.postObserveID(t, id.String())
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if got := mux.tokens.gotInst; got != 4242 {
		t.Errorf("installation token minted for %d, want the resolved 4242", got)
	}
	if n := mux.installHits.Load(); n != 1 {
		t.Errorf("installation lookups = %d, want 1", n)
	}
	if n := mux.prHits.Load(); n != 1 || mux.lastPRNumber() != "3064" {
		t.Errorf("pull request reads = %d (last #%s), want 1 of #3064", n, mux.lastPRNumber())
	}
	var resp recordMergeObservationResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Observation.CredentialSource != credentialSourceRepositoryInstallation {
		t.Errorf("response credential_source = %q, want %q",
			resp.Observation.CredentialSource, credentialSourceRepositoryInstallation)
	}
	rows := f.observationRowsFor(t, id)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want exactly 1", len(rows))
	}
	p := decodeObservationPayload(t, rows[0])
	if p.CredentialSource != "repository_installation" {
		t.Errorf("payload credential_source = %q, want repository_installation", p.CredentialSource)
	}
	if p.PullRequestURLSource != "run_row" {
		t.Errorf("payload pull_request_url_source = %q, want run_row", p.PullRequestURLSource)
	}
}

// (b) App not installed: a NAMED 409 stating the remedy, zero rows, and the
// pull request is never read. COUNTERFACTUAL: neutralize the scope.IsZero()
// refusal (fall through with the zero scope) and the real client produces the
// 502 — RED on the status/code.
func TestRecordMergeObservation_AppNotInstalledNamesRemedy(t *testing.T) {
	t.Parallel()
	mux := newGHFallbackMux(t, http.StatusNotFound, 0)
	f, id := newFallbackFixture(t, mux)

	w := f.postObserveID(t, id.String())
	assertObserveRefusal(t, w, http.StatusConflict, "record_merge_observation_no_credential")
	if got := errorDetail(t, w, "reason"); got != noCredentialAppNotInstalled {
		t.Errorf("details.reason = %v, want %q", got, noCredentialAppNotInstalled)
	}
	if !strings.Contains(w.Body.String(), "install the App on the repository") {
		t.Errorf("message does not name the remedy:\n%s", w.Body.String())
	}
	if rows := f.observationRowsFor(t, id); len(rows) != 0 {
		t.Errorf("rows = %d, want 0 on a refusal", len(rows))
	}
	if n := mux.prHits.Load(); n != 0 {
		t.Errorf("pull request reads = %d, want 0", n)
	}
}

// (c) The installation lookup itself failing is the 502 forge-unavailable
// rung — the merge state is unknown — with zero rows and no PR read.
func TestRecordMergeObservation_InstallationLookupFailureIs502(t *testing.T) {
	t.Parallel()
	mux := newGHFallbackMux(t, http.StatusInternalServerError, 0)
	f, id := newFallbackFixture(t, mux)

	w := f.postObserveID(t, id.String())
	assertObserveRefusal(t, w, http.StatusBadGateway, "record_merge_observation_forge_unavailable")
	if rows := f.observationRowsFor(t, id); len(rows) != 0 {
		t.Errorf("rows = %d, want 0 on a refusal", len(rows))
	}
	if n := mux.prHits.Load(); n != 0 {
		t.Errorf("pull request reads = %d, want 0", n)
	}
}

// (d) A run carrying its OWN credential never looks the installation up.
// COUNTERFACTUAL: delete the !cred.scope.IsZero() short-circuit (always
// resolve) and the installation hit count becomes 1 — RED.
func TestRecordMergeObservation_RunCredentialSkipsFallback(t *testing.T) {
	t.Parallel()
	mux := newGHFallbackMux(t, http.StatusOK, 9999)
	f, _ := newFallbackFixture(t, mux)
	ref := "4242"
	id := f.seedObservationRun(t, run.CreateRunParams{Repo: "x/y", InstallationRef: &ref},
		"https://github.com/x/y/pull/3064")

	w := f.postObserveID(t, id.String())
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if n := mux.installHits.Load(); n != 0 {
		t.Errorf("installation lookups = %d, want 0 for a run carrying its own credential", n)
	}
	if got := mux.tokens.gotInst; got != 4242 {
		t.Errorf("installation token minted for %d, want the run's own 4242", got)
	}
	rows := f.observationRowsFor(t, id)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want exactly 1", len(rows))
	}
	if p := decodeObservationPayload(t, rows[0]); p.CredentialSource != "run" {
		t.Errorf("payload credential_source = %q, want run", p.CredentialSource)
	}
}

// tenantedRunRepo stamps AccountID onto every GetRun — the TENANTED-run state
// binding approval condition 1 is about, seeded by construction (the fixture's
// pg repository mints untenanted runs).
type tenantedRunRepo struct {
	run.Repository
	accountID string
}

func (r tenantedRunRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	rr, err := r.Repository.GetRun(ctx, id)
	if rr != nil {
		rr.AccountID = r.accountID
	}
	return rr, err
}

// stubInstallationAccounts is the webhook InstallationAccountLookup seam the
// account condition reads through.
type stubInstallationAccounts struct {
	acct    string
	err     error
	calls   int
	gotInst int64
}

func (s *stubInstallationAccounts) AccountIDForInstallation(_ context.Context, installationID int64) (string, error) {
	s.calls++
	s.gotInst = installationID
	return s.acct, s.err
}

// TestRecordMergeObservation_FallbackAccountCondition pins binding approval
// condition 1 (the Captain account condition): the repository installation is
// used ONLY for an untenanted run (test (a)) or a run whose OWN account the
// installation maps to. Every other shape is 409
// record_merge_observation_no_credential with zero rows and ZERO pull request
// reads. COUNTERFACTUAL for the cross-account row: delete the
// installationAccountRefusal call and the PR is read (prHits 1, 200) — RED.
func TestRecordMergeObservation_FallbackAccountCondition(t *testing.T) {
	t.Parallel()
	const runAccount = "11111111-1111-4111-8111-111111111111"
	const otherAccount = "22222222-2222-4222-8222-222222222222"
	cases := []struct {
		name       string
		lookup     *stubInstallationAccounts // nil = seam unwired
		wantStatus int
		wantReason string
	}{
		{name: "cross_account_installation", lookup: &stubInstallationAccounts{acct: otherAccount},
			wantStatus: http.StatusConflict, wantReason: noCredentialInstallationAccountMismatch},
		{name: "installation_mapped_to_no_account", lookup: &stubInstallationAccounts{acct: ""},
			wantStatus: http.StatusConflict, wantReason: noCredentialInstallationAccountMismatch},
		{name: "account_lookup_errors", lookup: &stubInstallationAccounts{err: errors.New("db down")},
			wantStatus: http.StatusConflict, wantReason: noCredentialInstallationAccountUnproven},
		{name: "account_seam_unwired", lookup: nil,
			wantStatus: http.StatusConflict, wantReason: noCredentialInstallationAccountUnproven},
		{name: "installation_is_the_runs_own_account", lookup: &stubInstallationAccounts{acct: runAccount},
			wantStatus: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux := newGHFallbackMux(t, http.StatusOK, 4242)
			f, id := newFallbackFixture(t, mux)
			f.s.cfg.RunRepo = tenantedRunRepo{Repository: f.runRepo, accountID: runAccount}
			if tc.lookup != nil {
				f.s.cfg.WebhookDispatcher = &webhook.Dispatcher{Accounts: tc.lookup}
			}

			w := f.postObserveID(t, id.String())
			if tc.lookup != nil && tc.lookup.gotInst != 4242 {
				t.Errorf("account lookup for installation %d, want the resolved 4242", tc.lookup.gotInst)
			}
			if tc.wantStatus == http.StatusOK {
				if w.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
				}
				rows := f.observationRowsFor(t, id)
				if len(rows) != 1 {
					t.Fatalf("rows = %d, want exactly 1", len(rows))
				}
				if p := decodeObservationPayload(t, rows[0]); p.CredentialSource != "repository_installation" {
					t.Errorf("payload credential_source = %q, want repository_installation", p.CredentialSource)
				}
				return
			}
			assertObserveRefusal(t, w, tc.wantStatus, "record_merge_observation_no_credential")
			if got := errorDetail(t, w, "reason"); got != tc.wantReason {
				t.Errorf("details.reason = %v, want %q", got, tc.wantReason)
			}
			if strings.Contains(w.Body.String(), otherAccount) {
				t.Errorf("refusal leaks the other account's id:\n%s", w.Body.String())
			}
			if n := mux.prHits.Load(); n != 0 {
				t.Errorf("pull request reads = %d, want 0: an unproven installation must not be read through", n)
			}
			if rows := f.observationRowsFor(t, id); len(rows) != 0 {
				t.Errorf("rows = %d, want 0 on a refusal", len(rows))
			}
		})
	}
}

// TestMergeRun_ObserveRungNeverLooksUpRepositoryInstallation pins binding
// approval condition 2: POST /v0/runs/{run_id}/merge's observe rung reads only
// under the run's OWN credential, so a credential-less run's resume costs ZERO
// installation lookups (and, with the real client refusing the zero scope,
// zero pull request reads) — it falls open to the dispatch exactly as before
// #4222. COUNTERFACTUAL: move the fallback into observeForgeMerge and the
// installation hit count becomes 1 — RED.
func TestMergeRun_ObserveRungNeverLooksUpRepositoryInstallation(t *testing.T) {
	t.Parallel()
	mux := newGHFallbackMux(t, http.StatusOK, 4242)

	t.Run("through the merge endpoint", func(t *testing.T) {
		merger := &fakeMerger{}
		s, repo, au := newAutoDriveMergeServer(t, merger)
		s.cfg.GitHub = mux.client
		runID := uuid.New()
		seedObserveMergeRun(t, repo, runID, "https://github.com/x/y/pull/3064")
		seedMergeVerdict(au, runID, 11) // a RESUME: the rung reads the forge

		before := mux.installHits.Load()
		w := postMergeRun(t, s, runID, mergeRunRequest{Verdict: "ship"}, withMergeOperator)
		if n := mux.installHits.Load() - before; n != 0 {
			t.Errorf("installation lookups = %d, want 0 on the merge endpoint (status %d)", n, w.Code)
		}
		if rows := mergeObservationRows(au); len(rows) != 0 {
			t.Errorf("merge_observation_recorded rows = %d, want 0", len(rows))
		}
	})
	t.Run("observe rung", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0", GitHub: mux.client})
		prURL := "https://github.com/x/y/pull/3064"
		runRow := &run.Run{ID: uuid.New(), Repo: "x/y", PullRequestURL: &prURL}
		before := mux.installHits.Load()
		obs, reason, ferr := s.observeForgeMerge(context.Background(), runRow)
		if n := mux.installHits.Load() - before; n != 0 {
			t.Errorf("installation lookups = %d, want 0", n)
		}
		if reason != obsForgeUnavailable || ferr == nil || obs != nil {
			t.Errorf("reason = %q err = %v obs = %+v, want forge_unavailable from the zero scope",
				reason.forgeMergeState(), ferr, obs)
		}
	})
}

// ---------------------------------------------------------------------------
// E83.95 / #4222 gap 3 — deriving the pull request URL from the run's newest
// pull_request_opened entry when the run row carries none.
// ---------------------------------------------------------------------------

// newNoURLObservationFixture is the fixture run with NO pull request URL on
// its row (the 4152c113 / b50f7945 shape).
func newNoURLObservationFixture(t *testing.T) *observationFixture {
	t.Helper()
	base := newSupersedeFixture(t, parkedShape())
	reader := &fakePRStateReader{pr: mergedPR()}
	base.s.cfg.PRStateReader = reader
	return &observationFixture{supersedeFixture: base, reader: reader}
}

// seedPullRequestOpened appends one pull_request_opened entry with the given
// raw payload to the fixture run's chain.
func (f *observationFixture) seedPullRequestOpened(t *testing.T, payload string) {
	t.Helper()
	if _, err := f.audit.AppendChained(context.Background(), audit.ChainAppendParams{
		RunID:     f.runID,
		Timestamp: time.Now().UTC(),
		Category:  "pull_request_opened",
		Payload:   []byte(payload),
	}); err != nil {
		t.Fatalf("append pull_request_opened: %v", err)
	}
}

// (e) COUNTERFACTUAL: delete the derivation call and rung 4 sees an empty URL
// — 409 record_merge_observation_no_pull_request — RED on the status.
func TestRecordMergeObservation_DerivesPRURLFromPullRequestOpened(t *testing.T) {
	t.Parallel()
	f := newNoURLObservationFixture(t)
	const derived = "https://github.com/x/y/pull/224"
	f.seedPullRequestOpened(t, `{"pr_url":"`+derived+`"}`)

	w := f.postObserve(t)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if f.reader.lastNum != 224 {
		t.Errorf("forge pr number = %d, want the derived 224", f.reader.lastNum)
	}
	rows := f.observationRows(t)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want exactly 1", len(rows))
	}
	p := decodeObservationPayload(t, rows[0])
	if p.PullRequestURL != derived || p.PullRequestNumber != 224 {
		t.Errorf("payload url/number = %q/%d, want %q/224", p.PullRequestURL, p.PullRequestNumber, derived)
	}
	if p.PullRequestURLSource != "pull_request_opened_audit" {
		t.Errorf("payload pull_request_url_source = %q, want pull_request_opened_audit", p.PullRequestURLSource)
	}
	// Read-time only: the run row is never written.
	runRow, err := f.runRepo.GetRun(context.Background(), f.runID)
	if err != nil {
		t.Fatalf("re-read run: %v", err)
	}
	if runRow.PullRequestURL != nil && *runRow.PullRequestURL != "" {
		t.Errorf("run row pull_request_url = %q, want it left unwritten", *runRow.PullRequestURL)
	}
}

// (f) The NEWEST entry wins. COUNTERFACTUAL: pick the first decodable entry
// instead and #100 is read — RED.
func TestRecordMergeObservation_DerivationPicksNewestEntry(t *testing.T) {
	t.Parallel()
	f := newNoURLObservationFixture(t)
	f.seedPullRequestOpened(t, `{"pr_url":"https://github.com/x/y/pull/100"}`)
	f.seedPullRequestOpened(t, `{"pr_url":"https://github.com/x/y/pull/224"}`)
	f.seedPullRequestOpened(t, `{"branch":"no-url-here"}`) // newer but carries no pr_url

	w := f.postObserve(t)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if f.reader.lastNum != 224 {
		t.Errorf("forge pr number = %d, want the newest usable entry's 224", f.reader.lastNum)
	}
}

// Entries that carry no usable pr_url (an empty one, an undecodable payload)
// are skipped, so the run still has no URL: the updated 409.
func TestRecordMergeObservation_DerivationNoUsableEntry(t *testing.T) {
	t.Parallel()
	f := newNoURLObservationFixture(t)
	f.seedPullRequestOpened(t, `{"pr_url":""}`)
	f.seedPullRequestOpened(t, `{"pr_url":42}`)

	w := f.postObserve(t)
	assertObserveRefusal(t, w, http.StatusConflict, "record_merge_observation_no_pull_request")
	if !strings.Contains(w.Body.String(), "pull_request_opened") {
		t.Errorf("message does not say the chain was consulted:\n%s", w.Body.String())
	}
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want 0", len(rows))
	}
	if f.reader.calls != 0 {
		t.Errorf("forge calls = %d, want 0", f.reader.calls)
	}
}

// (g) A derived URL naming another repository is still refused by rung 5b
// before any forge read. COUNTERFACTUAL: route the derived URL around
// resolveObservationTarget and the forge is read — RED on reader.calls.
func TestRecordMergeObservation_DerivedURLStillRepoChecked(t *testing.T) {
	t.Parallel()
	f := newNoURLObservationFixture(t)
	f.seedPullRequestOpened(t, `{"pr_url":"https://github.com/other/repo/pull/9"}`)

	w := f.postObserve(t)
	assertObserveRefusal(t, w, http.StatusConflict, "record_merge_observation_pr_url_repo_mismatch")
	if f.reader.calls != 0 {
		t.Errorf("forge calls = %d, want 0", f.reader.calls)
	}
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want 0", len(rows))
	}
}

// (h) An unreadable pull_request_opened chain is a 500 and never a write.
// COUNTERFACTUAL: swallow the read error (treat as no entry) and the answer is
// the 409 no_pull_request — RED on the status.
func TestRecordMergeObservation_DerivationChainReadErrorFailsClosed(t *testing.T) {
	t.Parallel()
	f := newNoURLObservationFixture(t)
	f.seedPullRequestOpened(t, `{"pr_url":"https://github.com/x/y/pull/224"}`)
	f.s.cfg.AuditRepo = &msListCategoryErrAudit{
		Repository: f.audit, failCategory: "pull_request_opened", err: errors.New("chain unreadable"),
	}

	w := f.postObserve(t)
	assertObserveRefusal(t, w, http.StatusInternalServerError, "internal_error")
	f.s.cfg.AuditRepo = f.audit
	if rows := f.observationRows(t); len(rows) != 0 {
		t.Errorf("rows = %d, want 0", len(rows))
	}
	if f.reader.calls != 0 {
		t.Errorf("forge calls = %d, want 0", f.reader.calls)
	}
}

// (i) The run row's own URL is preferred over any pull_request_opened entry.
// COUNTERFACTUAL: derive unconditionally and #224 is read — RED.
func TestRecordMergeObservation_RunRowURLPreferred(t *testing.T) {
	t.Parallel()
	f := newObservationFixture(t, &fakePRStateReader{pr: mergedPR()})
	f.seedPullRequestOpened(t, `{"pr_url":"https://github.com/x/y/pull/224"}`)

	w := f.postObserve(t)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200:\n%s", w.Code, w.Body.String())
	}
	if f.reader.lastNum != 3064 {
		t.Errorf("forge pr number = %d, want the run row's 3064", f.reader.lastNum)
	}
	rows := f.observationRows(t)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want exactly 1", len(rows))
	}
	if p := decodeObservationPayload(t, rows[0]); p.PullRequestURLSource != "run_row" {
		t.Errorf("payload pull_request_url_source = %q, want run_row", p.PullRequestURLSource)
	}
}

// (j) The new reason's stable merge-endpoint token.
func TestObserveForgeMerge_NoCredentialState(t *testing.T) {
	t.Parallel()
	if got := obsForgeNoCredential.forgeMergeState(); got != "no_forge_credential" {
		t.Errorf("forgeMergeState() = %q, want no_forge_credential", got)
	}
}
