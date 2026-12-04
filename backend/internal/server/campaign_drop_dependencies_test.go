package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/operatorrole"
)

// DropCampaignItemDependencies is the in-memory drop for handler tests
// (#4512). It mirrors the Postgres adapter's contract: ValidateDropParams
// before any read; then, under the fake's mutex (the row locks), the campaign,
// terminal and item checks and the PRODUCTION ValidateDropTarget and
// ClassifyDrop over the LIVE fake state; then it stages the depends_on
// rewrite and the recorded refs, calls Record, and applies the staged writes
// ONLY when Record succeeds (record-before-commit).
func (f *fakeCampaignRepo) DropCampaignItemDependencies(ctx context.Context, p campaign.DropCampaignItemDependenciesParams) (*campaign.DropOutcome, error) {
	if err := campaign.ValidateDropParams(p); err != nil {
		return nil, err
	}
	f.mu.Lock()
	before := f.beforeDrop
	f.mu.Unlock()
	if before != nil {
		before()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dropCalls++
	if f.dropErr != nil {
		return nil, f.dropErr
	}
	c, ok := f.campaigns[p.CampaignID]
	if !ok {
		return nil, campaign.ErrCampaignNotFound
	}
	if c.State.IsTerminal() {
		return nil, campaign.InvalidTransitionError{Kind: "campaign", From: string(c.State), To: "drop_dependencies"}
	}
	members := f.itemsByCmp[p.CampaignID]
	var it *campaign.Item
	for _, m := range members {
		if m.ID == p.ItemID {
			it = m
		}
	}
	if it == nil {
		return nil, campaign.ErrCampaignItemNotFound
	}
	if err := campaign.ValidateDropTarget(it); err != nil {
		return nil, err
	}
	dropped, err := campaign.ClassifyDrop(it, members, p.Refs)
	if err != nil {
		return nil, err
	}
	beforeDeps := append([]string{}, it.DependsOn...)
	after := campaign.RemoveDependsOn(it.DependsOn, p.Refs)
	post := *it
	post.DependsOn = after
	out := campaign.DropOutcome{Campaign: c, Item: &post, Dropped: dropped, DependsOnBefore: beforeDeps}
	if err := p.Record(ctx, out); err != nil {
		return nil, fmt.Errorf("%w: %w", campaign.ErrDropUnrecorded, err)
	}
	it.DependsOn = after
	if f.droppedDeps == nil {
		f.droppedDeps = map[uuid.UUID][]string{}
	}
	f.droppedDeps[it.ID] = campaign.MergeDependsOn(f.droppedDeps[it.ID], p.Refs)
	sort.Strings(f.droppedDeps[it.ID])
	return &out, nil
}

// ListDroppedDependencies reads the fake's recorded drops for one campaign.
func (f *fakeCampaignRepo) ListDroppedDependencies(_ context.Context, campaignID uuid.UUID) (map[uuid.UUID][]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listDroppedCalls++
	if f.listDroppedErr != nil {
		return nil, f.listDroppedErr
	}
	out := map[uuid.UUID][]string{}
	for _, it := range f.itemsByCmp[campaignID] {
		if d := f.droppedDeps[it.ID]; len(d) > 0 {
			out[it.ID] = append([]string{}, d...)
		}
	}
	return out, nil
}

func (f *fakeCampaignRepo) droppedFor(id uuid.UUID) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.droppedDeps[id]...)
}

func (f *fakeCampaignRepo) droppedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, d := range f.droppedDeps {
		n += len(d)
	}
	return n
}

func (f *fakeCampaignRepo) itemByRef(campaignID uuid.UUID, ref string) *campaign.Item {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, it := range f.itemsByCmp[campaignID] {
		if it.IssueRef == ref {
			return it
		}
	}
	return nil
}

func postDrop(t *testing.T, s *Server, campaignID, body string, ident Identity) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/campaigns/"+campaignID+"/drop-dependencies", strings.NewReader(body))
	req.SetPathValue("campaign_id", campaignID)
	w := httptest.NewRecorder()
	s.handleDropCampaignDependencies(w, withIdentity(req, ident))
	return w
}

func decodeDrop(t *testing.T, w *httptest.ResponseRecorder) dropCampaignDependenciesResponse {
	t.Helper()
	var b dropCampaignDependenciesResponse
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatalf("decode drop: %v (%s)", err, w.Body.String())
	}
	return b
}

func dropWriteToken(subject, acct string) Identity {
	return Identity{Subject: subject, TokenID: "tok-" + subject, Scopes: []string{"write:campaigns"}, AccountID: acct}
}

const dropExternal999 = `{"item":"issue:10","refs":["issue:999"],"reason":"tracked elsewhere"}`

// seedDropFixture seeds issue:10 holding issue:999 (a non-member) and
// issue:11 (a member in state target), plus issue:11 itself.
func seedDropFixture(h *appendHarness, target campaign.ItemState) *campaign.Campaign {
	return h.seed(
		cItem("issue:10", []string{"issue:11", "issue:999"}, campaign.ItemStatePending),
		cItem("issue:11", nil, target),
	)
}

// assertDropNothingWritten asserts the item's depends_on is unchanged, no drop
// is recorded and no campaign_dependencies_dropped row was written.
func assertDropNothingWritten(t *testing.T, h *appendHarness, c *campaign.Campaign, wantDeps []string, auditCount int) {
	t.Helper()
	if got := h.itemDeps(c.ID, "issue:10"); !reflect.DeepEqual(got, wantDeps) {
		t.Errorf("depends_on = %v, want %v unchanged", got, wantDeps)
	}
	if n := h.repo.droppedCount(); n != 0 {
		t.Errorf("recorded drops = %d, want 0", n)
	}
	if auditCount != 0 {
		t.Errorf("campaign_dependencies_dropped rows = %d, want 0", auditCount)
	}
}

func wantDropCode(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status || decodeCampaignError(t, w) != code {
		t.Fatalf("drop = %d %s, want %d %s", w.Code, w.Body.String(), status, code)
	}
}

var fixtureDeps = []string{"issue:11", "issue:999"}

func TestDropCampaignDependencies_RepoUnconfigured503(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	w := postDrop(t, s, uuid.NewString(), dropExternal999, testOperatorIdentity())
	wantDropCode(t, w, http.StatusServiceUnavailable, "campaign_repo_unconfigured")
}

func TestDropCampaignDependencies_AnonymousRefused401(t *testing.T) {
	h := newAppendHarness(t, Config{})
	c := seedDropFixture(h, campaign.ItemStateCancelled)
	w := postDrop(t, h.s, c.ID.String(), dropExternal999, Identity{})
	wantDropCode(t, w, http.StatusUnauthorized, "authentication_required")
	assertDropNothingWritten(t, h, c, fixtureDeps, h.aud.count(categoryCampaignDependenciesDropped))
}

func TestDropCampaignDependencies_ReadOnlyRefusedWritesNothing(t *testing.T) {
	h := newAppendHarness(t, Config{})
	c := seedDropFixture(h, campaign.ItemStateCancelled)
	ro := Identity{Subject: "github:reader", TokenID: "tok-ro", Scopes: []string{"read:campaigns"}, AccountID: testOperatorAccountID}
	w := postDrop(t, h.s, c.ID.String(), dropExternal999, ro)
	wantDropCode(t, w, http.StatusForbidden, "insufficient_scope")
	assertDropNothingWritten(t, h, c, fixtureDeps, h.aud.count(categoryCampaignDependenciesDropped))
}

// TestDropCampaignDependencies_RunBoundRefusedWritesNothing: the run-bound
// identity HOLDS write:campaigns and the campaign is visible and untenanted, so
// only the run-bound check refuses (C1.1 vehicle).
func TestDropCampaignDependencies_RunBoundRefusedWritesNothing(t *testing.T) {
	h := newAppendHarness(t, Config{})
	c := seedDropFixture(h, campaign.ItemStateCancelled)
	w := postDrop(t, h.s, c.ID.String(), dropExternal999, dropWriteToken("mcp:run:"+uuid.NewString(), testOperatorAccountID))
	wantDropCode(t, w, http.StatusForbidden, "run_token_forbidden")
	assertDropNothingWritten(t, h, c, fixtureDeps, h.aud.count(categoryCampaignDependenciesDropped))
	if h.repo.dropCalls != 0 {
		t.Errorf("repository drop calls = %d, want 0", h.repo.dropCalls)
	}
}

// TestDropCampaignDependencies_CrossAccountRefusedWritesNothing: the campaign
// is in account A, the caller in account B with write:campaigns, and the repo
// is visible, so only the account check refuses (C1.2 vehicle).
func TestDropCampaignDependencies_CrossAccountRefusedWritesNothing(t *testing.T) {
	h := newAppendHarness(t, Config{})
	c := seedDropFixture(h, campaign.ItemStateCancelled)
	h.repo.accounts[c.ID] = uuid.NewString()
	w := postDrop(t, h.s, c.ID.String(), dropExternal999, dropWriteToken("github:other-tenant", testOperatorAccountID))
	wantDropCode(t, w, http.StatusForbidden, "account_forbidden")
	assertDropNothingWritten(t, h, c, fixtureDeps, h.aud.count(categoryCampaignDependenciesDropped))
}

// TestDropCampaignDependencies_RepoInvisibleRefusedWritesNothing: the account
// matches and the repo is filtered out, so only the visibility check refuses
// (C1.3 vehicle).
func TestDropCampaignDependencies_RepoInvisibleRefusedWritesNothing(t *testing.T) {
	h := newAppendHarness(t, Config{})
	h.s.cfg.AccountRoles = fakeAccountRoles{role: account.RoleMember}
	vis := newFakeRepoVisibility(map[string]bool{})
	h.s.cfg.RepoVisibility = vis
	c := seedDropFixture(h, campaign.ItemStateCancelled)
	h.repo.accounts[c.ID] = testOperatorAccountID
	w := postDrop(t, h.s, c.ID.String(), dropExternal999, testOperatorIdentity())
	wantDropCode(t, w, http.StatusForbidden, "repo_forbidden")
	if vis.callCount() == 0 {
		t.Errorf("visibility asked %d times, want the refusal to come from the visibility check", vis.callCount())
	}
	assertDropNothingWritten(t, h, c, fixtureDeps, h.aud.count(categoryCampaignDependenciesDropped))
}

func TestDropCampaignDependencies_ValidationFailed400(t *testing.T) {
	refs51 := make([]string, 51)
	for i := range refs51 {
		refs51[i] = fmt.Sprintf("%q", fmt.Sprintf("issue:%d", 100+i))
	}
	cases := map[string]struct{ path, body string }{
		"bad campaign id":  {"not-a-uuid", dropExternal999},
		"bad json":         {"", `{"item":`},
		"unknown field":    {"", `{"item":"issue:10","refs":["issue:999"],"force":true}`},
		"missing item":     {"", `{"refs":["issue:999"]}`},
		"empty refs":       {"", `{"item":"issue:10","refs":[]}`},
		"over 50 refs":     {"", `{"item":"issue:10","refs":[` + strings.Join(refs51, ",") + `]}`},
		"duplicate ref":    {"", `{"item":"issue:10","refs":["issue:999","#999"]}`},
		"reason too large": {"", `{"item":"issue:10","refs":["issue:999"],"reason":"` + strings.Repeat("x", maxDropReasonBytes+1) + `"}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newAppendHarness(t, Config{})
			c := seedDropFixture(h, campaign.ItemStateCancelled)
			path := tc.path
			if path == "" {
				path = c.ID.String()
			}
			w := postDrop(t, h.s, path, tc.body, testOperatorIdentity())
			wantDropCode(t, w, http.StatusBadRequest, "validation_failed")
			assertDropNothingWritten(t, h, c, fixtureDeps, h.aud.count(categoryCampaignDependenciesDropped))
		})
	}
}

func TestDropCampaignDependencies_MalformedRef422(t *testing.T) {
	for name, body := range map[string]string{
		"ref":  `{"item":"issue:10","refs":["not-an-issue"]}`,
		"item": `{"item":"nope","refs":["issue:999"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			h := newAppendHarness(t, Config{})
			c := seedDropFixture(h, campaign.ItemStateCancelled)
			wantDropCode(t, postDrop(t, h.s, c.ID.String(), body, testOperatorIdentity()), http.StatusUnprocessableEntity, "campaign_item_ref_invalid")
			assertDropNothingWritten(t, h, c, fixtureDeps, h.aud.count(categoryCampaignDependenciesDropped))
		})
	}
}

func TestDropCampaignDependencies_CampaignNotFound404(t *testing.T) {
	h := newAppendHarness(t, Config{})
	c := seedDropFixture(h, campaign.ItemStateCancelled)
	wantDropCode(t, postDrop(t, h.s, uuid.NewString(), dropExternal999, testOperatorIdentity()), http.StatusNotFound, "campaign_not_found")
	assertDropNothingWritten(t, h, c, fixtureDeps, h.aud.count(categoryCampaignDependenciesDropped))
}

func TestDropCampaignDependencies_StoreErrors500(t *testing.T) {
	for name, set := range map[string]func(*fakeCampaignRepo){
		"get campaign": func(f *fakeCampaignRepo) { f.getErr = errors.New("secret-store-detail") },
		"list items":   func(f *fakeCampaignRepo) { f.itemsErr = errors.New("secret-store-detail") },
	} {
		t.Run(name, func(t *testing.T) {
			h := newAppendHarness(t, Config{})
			c := seedDropFixture(h, campaign.ItemStateCancelled)
			set(h.repo)
			w := postDrop(t, h.s, c.ID.String(), dropExternal999, testOperatorIdentity())
			wantDropCode(t, w, http.StatusInternalServerError, "internal_error")
			if strings.Contains(w.Body.String(), "secret-store-detail") {
				t.Errorf("500 body echoes the cause: %s", w.Body.String())
			}
			h.repo.getErr, h.repo.itemsErr = nil, nil
			assertDropNothingWritten(t, h, c, fixtureDeps, h.aud.count(categoryCampaignDependenciesDropped))
		})
	}
}

func TestDropCampaignDependencies_ItemNotFound404(t *testing.T) {
	h := newAppendHarness(t, Config{})
	c := seedDropFixture(h, campaign.ItemStateCancelled)
	w := postDrop(t, h.s, c.ID.String(), `{"item":"issue:77","refs":["issue:999"]}`, testOperatorIdentity())
	wantDropCode(t, w, http.StatusNotFound, "campaign_item_not_found")
	assertDropNothingWritten(t, h, c, fixtureDeps, h.aud.count(categoryCampaignDependenciesDropped))
}

func TestDropCampaignDependencies_TerminalCampaign409(t *testing.T) {
	h := newAppendHarness(t, Config{})
	c := seedDropFixture(h, campaign.ItemStateCancelled)
	h.repo.mu.Lock()
	h.repo.campaigns[c.ID].State = campaign.StateCancelled
	h.repo.mu.Unlock()
	wantDropCode(t, postDrop(t, h.s, c.ID.String(), dropExternal999, testOperatorIdentity()), http.StatusConflict, "campaign_terminal")
	assertDropNothingWritten(t, h, c, fixtureDeps, h.aud.count(categoryCampaignDependenciesDropped))
}

func TestDropCampaignDependencies_ItemStarted409(t *testing.T) {
	cases := map[string]func(*campaign.Item){
		"running":        func(it *campaign.Item) { it.State = campaign.ItemStateRunning; id := uuid.New(); it.RunID = &id },
		"cancelled":      func(it *campaign.Item) { it.State = campaign.ItemStateCancelled },
		"linked pending": func(it *campaign.Item) { id := uuid.New(); it.RunID = &id },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			h := newAppendHarness(t, Config{})
			c := seedDropFixture(h, campaign.ItemStateCancelled)
			mutate(h.repo.itemByRef(c.ID, "issue:10"))
			w := postDrop(t, h.s, c.ID.String(), dropExternal999, testOperatorIdentity())
			wantDropCode(t, w, http.StatusConflict, "campaign_item_started")
			if h.repo.dropCalls != 0 {
				t.Errorf("repository drop calls = %d, want 0 (the pre-lock check refuses without a transaction)", h.repo.dropCalls)
			}
			assertDropNothingWritten(t, h, c, fixtureDeps, h.aud.count(categoryCampaignDependenciesDropped))
		})
	}
}

func TestDropCampaignDependencies_RefNotHeld422(t *testing.T) {
	h := newAppendHarness(t, Config{})
	c := seedDropFixture(h, campaign.ItemStateCancelled)
	w := postDrop(t, h.s, c.ID.String(), `{"item":"issue:10","refs":["issue:555"]}`, testOperatorIdentity())
	code, details := decodeCampaignErrorDetails(t, w)
	if w.Code != http.StatusUnprocessableEntity || code != "campaign_dependency_not_held" {
		t.Fatalf("drop = %d %s, want 422 campaign_dependency_not_held", w.Code, w.Body.String())
	}
	if refs, _ := details["refs"].([]any); len(refs) != 1 || refs[0] != "issue:555" {
		t.Errorf("details.refs = %v, want [issue:555]", details["refs"])
	}
	assertDropNothingWritten(t, h, c, fixtureDeps, h.aud.count(categoryCampaignDependenciesDropped))
}

func TestDropCampaignDependencies_UnsafeMemberDrop409(t *testing.T) {
	for _, st := range []campaign.ItemState{campaign.ItemStatePending, campaign.ItemStateRunning, campaign.ItemStateSucceeded} {
		t.Run(string(st), func(t *testing.T) {
			h := newAppendHarness(t, Config{})
			c := seedDropFixture(h, st)
			w := postDrop(t, h.s, c.ID.String(), `{"item":"issue:10","refs":["issue:11"]}`, testOperatorIdentity())
			code, details := decodeCampaignErrorDetails(t, w)
			if w.Code != http.StatusConflict || code != "campaign_dependency_drop_unsafe" {
				t.Fatalf("drop = %d %s, want 409 campaign_dependency_drop_unsafe", w.Code, w.Body.String())
			}
			targets, _ := details["targets"].([]any)
			first, _ := func() (map[string]any, bool) {
				if len(targets) != 1 {
					return nil, false
				}
				m, ok := targets[0].(map[string]any)
				return m, ok
			}()
			if first["ref"] != "issue:11" || first["state"] != string(st) || details["remedy"] == nil {
				t.Errorf("details = %v, want the target named with its state and a remedy", details)
			}
			assertDropNothingWritten(t, h, c, fixtureDeps, h.aud.count(categoryCampaignDependenciesDropped))
		})
	}
}

// TestDropCampaignDependencies_AuditFailureFailsClosed: the audit store fails
// only campaign_dependencies_dropped; the fake applies its staged writes only
// when Record succeeds, so the drop commits nothing (C1.4 vehicle).
func TestDropCampaignDependencies_AuditFailureFailsClosed(t *testing.T) {
	h := newAppendHarness(t, Config{})
	fa := &categoryFailingAudit{fail: categoryCampaignDependenciesDropped}
	h.s.cfg.AuditRepo = fa
	c := seedDropFixture(h, campaign.ItemStateCancelled)
	w := postDrop(t, h.s, c.ID.String(), dropExternal999, testOperatorIdentity())
	wantDropCode(t, w, http.StatusServiceUnavailable, "campaign_audit_unavailable")
	if strings.Contains(w.Body.String(), "audit chain unavailable") {
		t.Errorf("503 body echoes the cause: %s", w.Body.String())
	}
	assertDropNothingWritten(t, h, c, fixtureDeps, fa.count(categoryCampaignDependenciesDropped))
}

// TestDropCampaignDependencies_UnderLockStartRaceRefused: the item starts
// after the handler's pre-lock checks and before the repository's lock; the
// repository's re-validation refuses it and nothing is written.
func TestDropCampaignDependencies_UnderLockStartRaceRefused(t *testing.T) {
	h := newAppendHarness(t, Config{})
	c := seedDropFixture(h, campaign.ItemStateCancelled)
	a := h.repo.itemByRef(c.ID, "issue:10")
	h.repo.beforeDrop = func() {
		h.repo.mu.Lock()
		defer h.repo.mu.Unlock()
		id := uuid.New()
		a.State, a.RunID = campaign.ItemStateRunning, &id
	}
	w := postDrop(t, h.s, c.ID.String(), dropExternal999, testOperatorIdentity())
	code, details := decodeCampaignErrorDetails(t, w)
	if w.Code != http.StatusConflict || code != "campaign_item_started" || details["state"] != string(campaign.ItemStateRunning) || details["linked"] != true {
		t.Fatalf("drop = %d %s, want 409 campaign_item_started (running, linked)", w.Code, w.Body.String())
	}
	assertDropNothingWritten(t, h, c, fixtureDeps, h.aud.count(categoryCampaignDependenciesDropped))
}

// TestDropCampaignDependencies_RepositoryErrorMap injects each sentinel
// through the fake's dropErr (after every pre-lock check passed) and asserts
// the complete error map. The plain error is the only 500, and its text never
// reaches the body.
func TestDropCampaignDependencies_RepositoryErrorMap(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{fmt.Errorf("%w: x", campaign.ErrDropUnrecorded), http.StatusServiceUnavailable, "campaign_audit_unavailable"},
		{campaign.ErrItemNotDroppable, http.StatusConflict, "campaign_item_started"},
		{campaign.ErrDependencyNotHeld, http.StatusUnprocessableEntity, "campaign_dependency_not_held"},
		{campaign.ErrUnsafeDependencyDrop, http.StatusConflict, "campaign_dependency_drop_unsafe"},
		{campaign.ErrCampaignNotFound, http.StatusNotFound, "campaign_not_found"},
		{campaign.ErrCampaignItemNotFound, http.StatusNotFound, "campaign_item_not_found"},
		{campaign.InvalidTransitionError{Kind: "campaign", From: "cancelled", To: "drop_dependencies"}, http.StatusConflict, "campaign_terminal"},
		{campaign.ErrInvalidDependencyRef, http.StatusUnprocessableEntity, "campaign_item_ref_invalid"},
		{campaign.ErrDropInvalid, http.StatusBadRequest, "validation_failed"},
		{errors.New("pool exhausted: secret-dsn-detail"), http.StatusInternalServerError, "internal_error"},
	}
	for _, tc := range cases {
		t.Run(tc.code+"/"+tc.err.Error(), func(t *testing.T) {
			h := newAppendHarness(t, Config{})
			c := seedDropFixture(h, campaign.ItemStateCancelled)
			h.repo.dropErr = tc.err
			w := postDrop(t, h.s, c.ID.String(), dropExternal999, testOperatorIdentity())
			wantDropCode(t, w, tc.status, tc.code)
			if h.repo.dropCalls != 1 {
				t.Fatalf("repository drop calls = %d, want 1 (the injected error must come from the repository)", h.repo.dropCalls)
			}
			if strings.Contains(w.Body.String(), "secret-dsn-detail") {
				t.Errorf("body echoes the unexpected error: %s", w.Body.String())
			}
			assertDropNothingWritten(t, h, c, fixtureDeps, h.aud.count(categoryCampaignDependenciesDropped))
		})
	}
}

// TestDropCampaignDependencies_ReleasesExternalEdgeEligible: dropping the only
// held edge onto a non-member releases the item: 200 eligible, the status
// rollup lists it Eligible, and the audit row names the actor and the edge.
func TestDropCampaignDependencies_ReleasesExternalEdgeEligible(t *testing.T) {
	h := newAppendHarness(t, Config{})
	c := h.seed(cItem("issue:10", []string{"issue:999"}, campaign.ItemStatePending))
	w := postDrop(t, h.s, c.ID.String(), dropExternal999, testOperatorIdentity())
	if w.Code != http.StatusOK {
		t.Fatalf("drop = %d %s, want 200", w.Code, w.Body.String())
	}
	b := decodeDrop(t, w)
	if b.Eligibility != "eligible" || len(b.RemainingBlockers) != 0 || len(b.Item.DependsOn) != 0 {
		t.Errorf("response = %+v, want eligible with no blockers", b)
	}
	if len(b.Dropped) != 1 || b.Dropped[0].Ref != "issue:999" || b.Dropped[0].Shape != campaign.DropShapeExternal {
		t.Errorf("dropped = %+v, want issue:999 external", b.Dropped)
	}
	if got := h.repo.droppedFor(h.repo.itemByRef(c.ID, "issue:10").ID); !reflect.DeepEqual(got, []string{"issue:999"}) {
		t.Errorf("recorded drops = %v, want [issue:999]", got)
	}
	st := mustStatus(t, h.s, c.ID)
	if !containsRef(st.Rollup.Eligible, "issue:10") {
		t.Errorf("status rollup eligible = %v, want issue:10", st.Rollup.Eligible)
	}
	rows := h.auditPayloads(categoryCampaignDependenciesDropped)
	if len(rows) != 1 {
		t.Fatalf("campaign_dependencies_dropped rows = %d, want 1", len(rows))
	}
	row := rows[0]
	if row["actor"] != testOperatorIdentity().Subject || row["issue_ref"] != "issue:10" || row["reason"] != "tracked elsewhere" || row["repo"] != c.Repo {
		t.Errorf("audit row = %v", row)
	}
	dropped, _ := row["dropped"].([]any)
	d0, _ := func() (map[string]any, bool) {
		if len(dropped) != 1 {
			return nil, false
		}
		m, ok := dropped[0].(map[string]any)
		return m, ok
	}()
	if d0["ref"] != "issue:999" || d0["shape"] != campaign.DropShapeExternal {
		t.Errorf("audit dropped = %v, want issue:999 external", row["dropped"])
	}
	for _, k := range []string{"campaign_id", "item_id", "depends_on_before", "depends_on_after"} {
		if _, ok := row[k]; !ok {
			t.Errorf("audit payload missing %q: %v", k, row)
		}
	}
}

func TestDropCampaignDependencies_ReleasesCancelledAndFailedMemberEdge(t *testing.T) {
	for _, st := range []campaign.ItemState{campaign.ItemStateCancelled, campaign.ItemStateFailed} {
		t.Run(string(st), func(t *testing.T) {
			h := newAppendHarness(t, Config{})
			c := h.seed(cItem("issue:10", []string{"issue:11"}, campaign.ItemStatePending), cItem("issue:11", nil, st))
			w := postDrop(t, h.s, c.ID.String(), `{"item":"#10","refs":["issue:11"]}`, testOperatorIdentity())
			if w.Code != http.StatusOK {
				t.Fatalf("drop = %d %s, want 200", w.Code, w.Body.String())
			}
			b := decodeDrop(t, w)
			if len(b.Dropped) != 1 || b.Dropped[0].Shape != campaign.DropShapeCancelledMember || b.Dropped[0].TargetState != st {
				t.Errorf("dropped = %+v, want cancelled_member with target_state %s", b.Dropped, st)
			}
			if b.Eligibility != "eligible" {
				t.Errorf("eligibility = %q, want eligible", b.Eligibility)
			}
		})
	}
}

func TestDropCampaignDependencies_PartialDropStaysBlocked(t *testing.T) {
	h := newAppendHarness(t, Config{})
	c := h.seed(cItem("issue:10", []string{"issue:998", "issue:999"}, campaign.ItemStatePending))
	w := postDrop(t, h.s, c.ID.String(), dropExternal999, testOperatorIdentity())
	if w.Code != http.StatusOK {
		t.Fatalf("drop = %d %s, want 200", w.Code, w.Body.String())
	}
	b := decodeDrop(t, w)
	if b.Eligibility != "blocked" || !reflect.DeepEqual(b.RemainingBlockers, []string{"issue:998"}) {
		t.Errorf("response = eligibility %q blockers %v, want blocked on [issue:998]", b.Eligibility, b.RemainingBlockers)
	}
	if got := h.itemDeps(c.ID, "issue:10"); !reflect.DeepEqual(got, []string{"issue:998"}) {
		t.Errorf("depends_on = %v, want [issue:998]", got)
	}
}

// TestDropCampaignDependencies_RelistFailureStillAnswers: the drop committed
// but the post-commit re-list failed; the response is still 200, computed on
// the pre-drop list with the post-drop item substituted.
func TestDropCampaignDependencies_RelistFailureStillAnswers(t *testing.T) {
	h := newAppendHarness(t, Config{})
	c := h.seed(cItem("issue:10", []string{"issue:999"}, campaign.ItemStatePending))
	h.repo.mu.Lock()
	h.repo.itemsErrOnCall = h.repo.itemsCalls + 2
	h.repo.mu.Unlock()
	w := postDrop(t, h.s, c.ID.String(), dropExternal999, testOperatorIdentity())
	if w.Code != http.StatusOK {
		t.Fatalf("drop = %d %s, want 200", w.Code, w.Body.String())
	}
	if b := decodeDrop(t, w); b.Eligibility != "eligible" || len(b.Item.DependsOn) != 0 {
		t.Errorf("response = %+v, want the post-drop item eligible", b)
	}
}

// TestDropCampaignDependencies_OperatorAgentTokenAdmitted: a delegated
// operator-agent token holding write:campaigns may drop (plan item 13).
func TestDropCampaignDependencies_OperatorAgentTokenAdmitted(t *testing.T) {
	h := newAppendHarness(t, Config{})
	c := h.seed(cItem("issue:10", []string{"issue:999"}, campaign.ItemStatePending))
	w := postDrop(t, h.s, c.ID.String(), dropExternal999, dropWriteToken(operatorrole.TokenSubjectPrefix+"operator-role-v0", testOperatorAccountID))
	if w.Code != http.StatusOK {
		t.Fatalf("drop = %d %s, want 200", w.Code, w.Body.String())
	}
}

// TestDropCampaignDependencies_StartAdmittedAfterDrop is the fake-backed
// cross-boundary test: the real append, drop, status refresh and start
// handlers. An item appended with allow_external_blockers is refused start;
// after the drop it is admitted and mints one run, while the tracker still
// reports the edge.
func TestDropCampaignDependencies_StartAdmittedAfterDrop(t *testing.T) {
	s, rr, rrepo, aud, res := newRefreshStartServer(t)
	c := rr.seedCampaignWithItems("kuhlman-labs/fishhawk", "", []*campaign.Item{cItem("issue:5", nil, campaign.ItemStateSucceeded)})
	res.deps[10] = []int{999}
	w := postAppend(t, s, c.ID.String(), `{"items":["issue:10"],"allow_external_blockers":true}`, testOperatorIdentity())
	if w.Code != http.StatusCreated {
		t.Fatalf("append = %d %s, want 201", w.Code, w.Body.String())
	}
	if w := postStartItemRun(t, s, c.ID, startP); w.Code != http.StatusConflict || decodeCampaignError(t, w) != "item_not_eligible" {
		t.Fatalf("start before drop = %d %s, want 409 item_not_eligible", w.Code, w.Body.String())
	}
	if w := postDrop(t, s, c.ID.String(), dropExternal999, testOperatorIdentity()); w.Code != http.StatusOK || decodeDrop(t, w).Eligibility != "eligible" {
		t.Fatalf("drop = %d %s, want 200 eligible", w.Code, w.Body.String())
	}
	if code, st := getRefreshStatus(t, s, c.ID, refreshWriteIdentity(testOperatorAccountID)); code != http.StatusOK || !containsRef(st.Rollup.Eligible, "issue:10") {
		t.Fatalf("status after drop = %d %+v, want issue:10 eligible", code, st.Rollup)
	}
	appendsBefore := rr.appendCount()
	w = postStartItemRun(t, s, c.ID, startP)
	if w.Code != http.StatusCreated {
		t.Fatalf("start after drop = %d %s, want 201", w.Code, w.Body.String())
	}
	if runCount(rrepo) != 1 {
		t.Errorf("runs minted = %d, want 1", runCount(rrepo))
	}
	if rr.appendCount() != appendsBefore || containsRef(rr.itemByRef(c.ID, "issue:10").DependsOn, "issue:999") {
		t.Errorf("the start's refresh re-added the dropped edge (appends %d -> %d, depends_on %v)",
			appendsBefore, rr.appendCount(), rr.itemByRef(c.ID, "issue:10").DependsOn)
	}
	if n := aud.count(categoryCampaignDependenciesDropped); n != 1 {
		t.Errorf("campaign_dependencies_dropped rows = %d, want 1", n)
	}
}
