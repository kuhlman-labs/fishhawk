package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
)

type auditReadScopeGuardRepo struct {
	audit.BaseFake
	entries []*audit.Entry
}

func (r *auditReadScopeGuardRepo) ListForRun(_ context.Context, _ uuid.UUID) ([]*audit.Entry, error) {
	return append([]*audit.Entry(nil), r.entries...), nil
}

func (r *auditReadScopeGuardRepo) ListForRunByCategory(_ context.Context, _ uuid.UUID, category string) ([]*audit.Entry, error) {
	var out []*audit.Entry
	for _, e := range r.entries {
		if e.Category == category {
			out = append(out, e)
		}
	}
	return out, nil
}

func (r *auditReadScopeGuardRepo) ChainsByParent(_ context.Context, _ uuid.UUID, _ bool) ([]*audit.Entry, error) {
	return append([]*audit.Entry(nil), r.entries...), nil
}

func (r *auditReadScopeGuardRepo) ListAll(_ context.Context, params audit.ListAllParams) ([]*audit.Entry, error) {
	var out []*audit.Entry
	for _, e := range r.entries {
		if params.Category != nil && e.Category != *params.Category {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// TestAuditReads_WithoutReadAuditScopeWithholdCrossRunAndRefuseChain pins #5637:
//   - An anonymous caller (including a run-bound agent omitting its token) and
//     an authenticated bearer token lacking read:audit have cross-run /
//     restricted audit categories (plan_scope_overlap, merge_overlap_overridden,
//     merge_queue_overlap_refused, scope_amendment_refused,
//     run_dispatch_hold_set) withheld on BOTH GET /v0/runs/{run_id}/audit and
//     GET /v0/audit — on unfiltered reads AND on category-named reads — while
//     the compliance exports, which show these rows under their own
//     read:audit-export scope (ADR-054; ADR-106 A1 decisions 2 and 3), are not
//     covered here;
//     ordinary non-restricted rows (e.g. stage_started, split_parent_closed)
//     stay readable (preserving the dev-forge anonymous read).
//   - GET /v0/runs/{run_id}/audit?chain=true refuses anonymous callers with
//     401 authentication_required and bearer tokens lacking read:audit with
//     403 insufficient_scope (required_scope: read:audit), while preserving
//     403 run_token_forbidden for mcp:run: subjects.
//   - An operator bearer holding read:audit and an interactive cookie session
//     are unchanged and still read both the restricted rows and chain=true.
func TestAuditReads_WithoutReadAuditScopeWithholdCrossRunAndRefuseChain(t *testing.T) {
	runID := uuid.New()
	stageID := uuid.New()

	restrictedCats := []string{
		planScopeOverlapCategory,
		CategoryMergeOverlapOverridden,
		CategoryMergeQueueOverlapRefused,
		CategoryScopeAmendmentRefused,
		CategoryRunDispatchHoldSet,
		CategorySigningKeyIssued,
	}

	au := &auditReadScopeGuardRepo{}
	seq := int64(1)
	addEntry := func(cat string, payload string) {
		rid := runID
		sid := stageID
		e := &audit.Entry{
			ID:       uuid.New(),
			RunID:    &rid,
			StageID:  &sid,
			Sequence: seq,
			Category: cat,
			Payload:  json.RawMessage(payload),
		}
		seq++
		au.entries = append(au.entries, e)
	}
	addEntry("stage_started", `{"stage":"plan"}`)
	addEntry(splitParentClosedCategory, `{"outcome":"closed"}`)
	for _, cat := range restrictedCats {
		addEntry(cat, `{"blocking_run_id":"other-run-secret","shared_paths":["secret/other.go"]}`)
	}

	s := New(Config{Addr: "127.0.0.1:0", AuditRepo: au})

	callRunAudit := func(query string, id *Identity) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v0/runs/"+runID.String()+"/audit"+query, nil)
		req.SetPathValue("run_id", runID.String())
		if id != nil {
			req = withIdentity(req, *id)
		}
		w := httptest.NewRecorder()
		s.handleListRunAudit(w, req)
		return w
	}
	callGlobalAudit := func(query string, id *Identity) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v0/audit"+query, nil)
		if id != nil {
			req = withIdentity(req, *id)
		}
		w := httptest.NewRecorder()
		s.handleListGlobalAudit(w, req)
		return w
	}

	unprivileged := []struct {
		name           string
		id             *Identity
		wantChainCode  int
		wantChainError string
		wantReqScope   string
	}{
		{
			name:           "anonymous (no identity)",
			id:             nil,
			wantChainCode:  http.StatusUnauthorized,
			wantChainError: "authentication_required",
		},
		{
			name:           "explicit anonymous subject",
			id:             &Identity{Subject: "anonymous"},
			wantChainCode:  http.StatusUnauthorized,
			wantChainError: "authentication_required",
		},
		{
			name:           "bearer token lacking read:audit",
			id:             &Identity{Subject: "github:limited", TokenID: "tok-limited", Scopes: []string{"read:runs", "write:approvals"}},
			wantChainCode:  http.StatusForbidden,
			wantChainError: "insufficient_scope",
			wantReqScope:   scopeGateViewRead,
		},
		{
			name:           "run-bound subject holding read:audit",
			id:             &Identity{Subject: "mcp:run:" + runID.String(), TokenID: "tok-run", Scopes: []string{"read:runs", scopeGateViewRead}},
			wantChainCode:  http.StatusForbidden,
			wantChainError: "run_token_forbidden",
		},
	}

	for _, tc := range unprivileged {
		t.Run(tc.name, func(t *testing.T) {
			// 1. Unfiltered per-run & global feeds withhold every restricted category
			//    while keeping ordinary rows readable.
			for feedName, w := range map[string]*httptest.ResponseRecorder{
				"per-run unfiltered": callRunAudit("", tc.id),
				"global unfiltered":  callGlobalAudit("?run_id="+runID.String(), tc.id),
			} {
				items := readAuditItems(t, w)
				if countAuditItemsInCategory(items, "stage_started") != 1 {
					t.Errorf("%s: expected stage_started to remain visible, got %+v", feedName, items)
				}
				if countAuditItemsInCategory(items, splitParentClosedCategory) != 1 {
					t.Errorf("%s: expected %s to remain visible, got %+v", feedName, splitParentClosedCategory, items)
				}
				for _, cat := range restrictedCats {
					if n := countAuditItemsInCategory(items, cat); n != 0 {
						t.Errorf("%s: leaked %d %s row(s) without read:audit", feedName, n, cat)
					}
				}
			}

			// 2. Category-named reads cannot bypass the withhold.
			for _, cat := range restrictedCats {
				if items := readAuditItems(t, callRunAudit("?category="+cat, tc.id)); len(items) != 0 {
					t.Errorf("per-run category=%s: leaked %d row(s) without read:audit", cat, len(items))
				}
				if items := readAuditItems(t, callGlobalAudit("?run_id="+runID.String()+"&category="+cat, tc.id)); len(items) != 0 {
					t.Errorf("global category=%s: leaked %d row(s) without read:audit", cat, len(items))
				}
			}

			// 3. chain=true is refused with the exact expected status & code.
			w := callRunAudit("?chain=true", tc.id)
			if w.Code != tc.wantChainCode {
				t.Fatalf("chain=true status = %d, want %d; body = %s", w.Code, tc.wantChainCode, w.Body.String())
			}
			var errResp struct {
				Error struct {
					Code    string         `json:"code"`
					Details map[string]any `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &errResp); err != nil {
				t.Fatalf("decode chain=true error: %v (%s)", err, w.Body.String())
			}
			if errResp.Error.Code != tc.wantChainError {
				t.Errorf("chain=true error.code = %q, want %q", errResp.Error.Code, tc.wantChainError)
			}
			if tc.wantReqScope != "" {
				if got, _ := errResp.Error.Details["required_scope"].(string); got != tc.wantReqScope {
					t.Errorf("chain=true required_scope = %q, want %q", got, tc.wantReqScope)
				}
			}
		})
	}

	// Positive controls: operator bearer with read:audit and interactive cookie
	// session both keep full access to restricted rows and chain=true.
	authorized := []struct {
		name string
		id   Identity
	}{
		{
			name: "operator bearer with read:audit",
			id:   Identity{Subject: "github:operator", TokenID: "tok-op", Scopes: []string{"read:runs", scopeGateViewRead}},
		},
		{
			name: "interactive cookie session",
			id:   Identity{Subject: "github:operator", SessionID: "sess-1", UserID: "user-1"},
		},
	}

	for _, tc := range authorized {
		t.Run(tc.name, func(t *testing.T) {
			for feedName, w := range map[string]*httptest.ResponseRecorder{
				"per-run unfiltered": callRunAudit("", &tc.id),
				"global unfiltered":  callGlobalAudit("?run_id="+runID.String(), &tc.id),
			} {
				items := readAuditItems(t, w)
				for _, cat := range restrictedCats {
					if n := countAuditItemsInCategory(items, cat); n != 1 {
						t.Errorf("%s: got %d %s row(s), want 1 for %s", feedName, n, cat, tc.name)
					}
				}
			}
			w := callRunAudit("?chain=true", &tc.id)
			items := readAuditItems(t, w)
			if len(items) != len(au.entries) {
				t.Fatalf("chain=true returned %d items, want %d for %s", len(items), len(au.entries), tc.name)
			}
		})
	}
}
