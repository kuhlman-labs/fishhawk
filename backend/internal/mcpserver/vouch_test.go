package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// --- fishhawk_vouch_commit (ADR-035 remediation, #1044) ---

// vouchFakeBackend is a self-contained backend stub for the vouch-commit
// tool: it serves only POST /v0/runs/{run_id}/vouch-commit. vouchBody
// captures the last decoded body so tests assert sha/reason threading.
// vouchStatus drives the HTTP status (default 200); vouchErrBody, when set,
// is written verbatim for the error-path tests. vouchCalledByID counts
// calls per run id.
type vouchFakeBackend struct {
	mu              sync.Mutex
	vouchBody       vouchCommitRequest
	vouchResp       map[uuid.UUID]VouchCommitResult
	vouchStatus     int
	vouchErrBody    string
	vouchCalledByID map[uuid.UUID]int
}

func newVouchFakeBackend(t *testing.T) (*vouchFakeBackend, *httptest.Server) {
	fb := &vouchFakeBackend{
		vouchResp:       map[uuid.UUID]VouchCommitResult{},
		vouchStatus:     http.StatusOK,
		vouchCalledByID: map[uuid.UUID]int{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v0/runs/{run_id}/vouch-commit", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		id, perr := uuid.Parse(r.PathValue("run_id"))
		if perr != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var body vouchCommitRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		fb.mu.Lock()
		fb.vouchCalledByID[id]++
		fb.vouchBody = body
		status := fb.vouchStatus
		errBody := fb.vouchErrBody
		resp, ok := fb.vouchResp[id]
		fb.mu.Unlock()
		w.WriteHeader(status)
		if errBody != "" {
			_, _ = w.Write([]byte(errBody))
			return
		}
		if !ok {
			resp = VouchCommitResult{RunID: id.String(), VouchedSHA: body.SHA, Reason: body.Reason}
		}
		_ = json.NewEncoder(w).Encode(resp)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return fb, srv
}

// vouchFullSHA is a well-formed 40-hex commit id for fixtures that must reach a
// branch AFTER the full-sha guard (#4435).
const vouchFullSHA = "891e084aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestVouchCommit_HappyPath_ThreadsSHAAndReason(t *testing.T) {
	fb, srv := newVouchFakeBackend(t)
	r := newResolver(srv, nil)
	runID := uuid.New()

	_, out, err := r.vouchCommit(context.Background(), nil, VouchCommitInput{
		RunID:  runID.String(),
		SHA:    "891e084aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Reason: "sync-schemas remediation",
	})
	if err != nil {
		t.Fatalf("vouchCommit: %v", err)
	}
	if out.Result.VouchedSHA != "891e084aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Errorf("VouchedSHA = %q", out.Result.VouchedSHA)
	}
	if fb.vouchCalledByID[runID] != 1 {
		t.Errorf("vouch called %d times, want 1", fb.vouchCalledByID[runID])
	}
	if fb.vouchBody.SHA != "891e084aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Errorf("body sha = %q", fb.vouchBody.SHA)
	}
	if fb.vouchBody.Reason != "sync-schemas remediation" {
		t.Errorf("body reason = %q", fb.vouchBody.Reason)
	}
}

func TestVouchCommit_InvalidUUID_FailsLocally(t *testing.T) {
	fb, srv := newVouchFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.vouchCommit(context.Background(), nil, VouchCommitInput{
		RunID: "not-a-uuid", SHA: vouchFullSHA, Reason: "x",
	})
	if err == nil || !strings.Contains(err.Error(), "not a valid UUID") {
		t.Fatalf("err = %v, want UUID parse error", err)
	}
	if len(fb.vouchCalledByID) != 0 {
		t.Errorf("backend vouch called %d times, want 0", len(fb.vouchCalledByID))
	}
}

func TestVouchCommit_EmptySHA_FailsLocally(t *testing.T) {
	fb, srv := newVouchFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.vouchCommit(context.Background(), nil, VouchCommitInput{
		RunID: uuid.NewString(), SHA: "  ", Reason: "x",
	})
	if err == nil || !strings.Contains(err.Error(), "sha is required") {
		t.Fatalf("err = %v, want sha-required error", err)
	}
	if len(fb.vouchCalledByID) != 0 {
		t.Errorf("backend vouch called %d times, want 0", len(fb.vouchCalledByID))
	}
}

func TestVouchCommit_EmptyReason_FailsLocally(t *testing.T) {
	fb, srv := newVouchFakeBackend(t)
	r := newResolver(srv, nil)

	_, _, err := r.vouchCommit(context.Background(), nil, VouchCommitInput{
		RunID: uuid.NewString(), SHA: vouchFullSHA, Reason: "   ",
	})
	if err == nil || !strings.Contains(err.Error(), "reason is required") {
		t.Fatalf("err = %v, want reason-required error", err)
	}
	if len(fb.vouchCalledByID) != 0 {
		t.Errorf("backend vouch called %d times, want 0", len(fb.vouchCalledByID))
	}
}

func TestVouchCommit_RunTokenForbidden_PropagatesAs403(t *testing.T) {
	fb, srv := newVouchFakeBackend(t)
	fb.vouchStatus = http.StatusForbidden
	fb.vouchErrBody = `{"error":{"code":"run_token_forbidden","message":"a run-bound agent token may not vouch a commit"}}`
	r := newResolver(srv, nil)

	_, _, err := r.vouchCommit(context.Background(), nil, VouchCommitInput{
		RunID: uuid.NewString(), SHA: vouchFullSHA, Reason: "x",
	})
	if err == nil || !strings.Contains(err.Error(), "run_token_forbidden") {
		t.Fatalf("err = %v, want run_token_forbidden", err)
	}
}

// TestVouchCommit_NonFullSHA_FailsLocally pins the #4435 fast fail: an
// abbreviated or otherwise non-full sha is refused locally, naming the
// full-sha requirement, and the backend is never called. The fake backend
// accepts ANY body with a 200, so with the guard deleted the tool would
// succeed and record one backend call — the zero-call assertion goes RED.
//
// COUNTERFACTUAL: deleting the `!isFullObjectName(sha)` guard in vouchCommit
// turns every subtest RED (no error, one backend call).
func TestVouchCommit_NonFullSHA_FailsLocally(t *testing.T) {
	cases := []struct{ name, sha string }{
		{"8-char prefix", vouchFullSHA[:8]},
		{"40-char non-hex", strings.Repeat("g", 40)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newVouchFakeBackend(t)
			r := newResolver(srv, nil)

			_, _, err := r.vouchCommit(context.Background(), nil, VouchCommitInput{
				RunID: uuid.NewString(), SHA: tc.sha, Reason: "x",
			})
			if err == nil || !strings.Contains(err.Error(), "not a full commit id") {
				t.Fatalf("err = %v, want the full-sha refusal", err)
			}
			for _, want := range []string{"40 hex", "64", "git rev-parse"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err should name %q: %v", want, err)
				}
			}
			if len(fb.vouchCalledByID) != 0 {
				t.Errorf("backend vouch called %d times, want 0", len(fb.vouchCalledByID))
			}
		})
	}
}

// TestVouchCommit_FullSHA_ReachesBackend guards against over-tightening: a
// 64-hex (SHA-256) id and an upper-case 40-hex id both pass the local guard and
// reach the backend, which owns the lowercase canonicalization.
func TestVouchCommit_FullSHA_ReachesBackend(t *testing.T) {
	cases := []struct{ name, sha string }{
		{"64-hex", strings.Repeat("ab12", 16)},
		{"upper-case 40-hex", strings.ToUpper(vouchFullSHA)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb, srv := newVouchFakeBackend(t)
			r := newResolver(srv, nil)
			runID := uuid.New()

			if _, _, err := r.vouchCommit(context.Background(), nil, VouchCommitInput{
				RunID: runID.String(), SHA: tc.sha, Reason: "x",
			}); err != nil {
				t.Fatalf("vouchCommit: %v", err)
			}
			if fb.vouchCalledByID[runID] != 1 {
				t.Errorf("vouch called %d times, want 1", fb.vouchCalledByID[runID])
			}
			if fb.vouchBody.SHA != tc.sha {
				t.Errorf("body sha = %q, want %q", fb.vouchBody.SHA, tc.sha)
			}
		})
	}
}

// TestFullObjectName_ShaAcceptanceParity runs the SAME inputs as the backend's
// TestVouchCommit_ShaAcceptanceParity (server/vouch_test.go) through this
// package's duplicated fast-fail predicate, so it cannot drift from the
// authoritative backend one (#4435). Keep the two tables identical.
func TestFullObjectName_ShaAcceptanceParity(t *testing.T) {
	cases := []struct {
		name string
		sha  string
		want bool
	}{
		{"7 hex", strings.Repeat("a", 7), false},
		{"8 hex", strings.Repeat("a", 8), false},
		{"39 hex", strings.Repeat("a", 39), false},
		{"40 hex", strings.Repeat("a", 40), true},
		{"41 hex", strings.Repeat("a", 41), false},
		{"63 hex", strings.Repeat("a", 63), false},
		{"64 hex", strings.Repeat("a", 64), true},
		{"40 non-hex", strings.Repeat("g", 40), false},
		{"40 upper-case hex", strings.Repeat("A", 40), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isFullObjectName(tc.sha); got != tc.want {
				t.Errorf("isFullObjectName(%q) = %v, want %v", tc.sha, got, tc.want)
			}
		})
	}
}

// TestVouchCommit_SurfacesHeadAdvanceAndRepublishFields (#4856): the tool
// result carries all four response fields the backend writes, including the
// two audit-check fields the mirror previously dropped on decode.
func TestVouchCommit_SurfacesHeadAdvanceAndRepublishFields(t *testing.T) {
	fb, srv := newVouchFakeBackend(t)
	r := newResolver(srv, nil)
	runID := uuid.New()
	want := VouchCommitResult{
		RunID: runID.String(), VouchedSHA: vouchFullSHA, Reason: "remediation",
		AuditCheckRepublished:      true,
		AuditCheckRepublishWarning: "republish warning text",
		RecordedHeadAdvanced:       true,
		RecordedHeadAdvanceNote:    "advance note text",
	}
	fb.mu.Lock()
	fb.vouchResp[runID] = want
	fb.mu.Unlock()
	_, out, err := r.vouchCommit(context.Background(), nil, VouchCommitInput{RunID: runID.String(), SHA: vouchFullSHA, Reason: "remediation"})
	if err != nil {
		t.Fatalf("vouchCommit: %v", err)
	}
	if out.Result != want {
		t.Errorf("result = %+v, want %+v", out.Result, want)
	}
	raw, _ := json.Marshal(out.Result)
	for _, key := range []string{"audit_check_republished", "audit_check_republish_warning", "recorded_head_advanced", "recorded_head_advance_note"} {
		if !strings.Contains(string(raw), `"`+key+`"`) {
			t.Errorf("tool result JSON %s is missing %s", raw, key)
		}
	}
}

// TestVouchCommit_DescriptionWarnsConsolidatedUnionMerge pins the #5215 rule 10
// CONSOLIDATED BRANCHES paragraph on the SERVED fishhawk_vouch_commit
// description: a hand-pushed union merge of slice branches on a decomposed
// parent's consolidated branch, vouched, skips the fan-in verify, the review
// round and acceptance, so slice work routes through the loop instead.
func TestVouchCommit_DescriptionWarnsConsolidatedUnionMerge(t *testing.T) {
	desc := fixupGuidanceFlatten(registeredToolDescription(t, "fishhawk_vouch_commit"))
	start := strings.Index(desc, "consolidated branches (#5215)")
	if start < 0 {
		t.Fatalf("fishhawk_vouch_commit description lacks the CONSOLIDATED BRANCHES paragraph")
	}
	end := strings.Index(desc[start:], "returns the recorded declaration")
	if end < 0 {
		t.Fatalf("CONSOLIDATED BRANCHES paragraph is not followed by the returns paragraph")
	}
	section := desc[start : start+end]
	for _, want := range []string{
		"union merge",
		"consolidated branch",
		"vouch exemption",
		"before its fan-in rule",
		"fan-in verify",
		"review round",
		"acceptance",
		"re-drive or resume the child",
		"fishhawk_fixup_stage",
	} {
		if !strings.Contains(section, want) {
			t.Errorf("CONSOLIDATED BRANCHES paragraph lacks %q:\n%s", want, section)
		}
	}
	// The paragraph follows APPROVAL AND ORDER (#5213) rather than replacing it.
	if ao := strings.Index(desc, "approval and order."); ao < 0 || ao > start {
		t.Errorf("CONSOLIDATED BRANCHES must follow the APPROVAL AND ORDER paragraph (approval-and-order at %d, consolidated at %d)", ao, start)
	}
	mergeGuidanceADR110(t, "fishhawk_vouch_commit CONSOLIDATED BRANCHES", section)
}

// Check the advice an MCP client receives, including the unsafe remedies it
// must never recommend alongside the new procedure.
func TestVouchCommit_DescriptionExplainsHandBaseMerge(t *testing.T) {
	desc := fixupGuidanceFlatten(registeredToolDescription(t, "fishhawk_vouch_commit"))
	section := fixupGuidanceSlice(t, desc, "returns the recorded declaration", "tool errors")
	const sites = "check mcpserver/vouch.go, client.go and README.md, server/docs/{merge,acceptance}.md and docs/api/v0.{md,openapi.yaml}"
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"source", []string{"decomposed parent's system fan-in", "slices_integrated", "integration_commit_recorded", "kind=base_fold", "standalone runs have no fallback"}},
		{"parents", []string{"exactly the ordered parents [p, b]", "b and every gap in p...t", "rechecks t"}},
		{"identity", []string{"same tracked pr", "consolidated branch and target including case", "never infer ancestry from missing history"}},
		{"timing", []string{"pause writes", "wait for delegated fix-ups", "confirm p and live v", "vouch v before another push or server rebase"}},
		{"edits", []string{"exact tree", "arbitrary edits and conflict resolutions"}},
		{"confirmation", []string{"recorded_head_advanced=true for v", "operator_commit_vouched", "prior_head_sha=p", "vouched_sha=v", "head_advance_verified=true", "gate view alone cannot confirm", "only the observed p and v"}},
		{"hold", []string{"suspect stamp", "foreign history", "hold dispatch, approval and merge", "reviewed recovery or a fresh run"}},
		{"retry", []string{"recorded_head_advance_note", "retry proof only after transient recovery at unchanged p and v"}},
		{"reset", []string{"reset can refuse an attributed tip", "cannot repair missed edges or past pins", "revoke a stamp"}},
		{"publication", []string{"audit_check_republished separately", "fresh live head read after append", "audit_check_republish_warning", "same confirmed, authorized live v"}},
		{"candidate", []string{"only after confirming the edge", "up-to-date rebase", "adr-090 d8 amendment 1", "adr-093 queue passes", "actual candidate sha", "stop if the head changes"}},
		{"approval", []string{"change author", "breaks adr-112 approval carry-forward", "fresh independent approval"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, fact := range tc.want {
				if !strings.Contains(section, fact) {
					t.Errorf("missing %q from fishhawk_vouch_commit, %s", fact, sites)
				}
			}
		})
	}
	for _, advice := range []string{"fresh push or reset", "move the branch back", "re-vouch naming the live", "re-invoke naming the live", "use fishhawk_reset_run_branch", "re-vouch it"} {
		t.Run(strings.ReplaceAll(advice, " ", "-"), func(t *testing.T) {
			if strings.Contains(desc, advice) {
				t.Errorf("unsafe advice %q in fishhawk_vouch_commit, %s", advice, sites)
			}
		})
	}
}
