package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionindex"
	"github.com/kuhlman-labs/fishhawk/backend/internal/digest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/operatorrole"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// captainPG drives the REAL captain handlers against a pgtest database: the
// production captain.Store, the Postgres run repository that links a caller
// to the repository, a fake default branch and a fake identity provider.
type captainPG struct {
	pool  *pgxpool.Pool
	audit audit.Repository
	srv   *Server
}

func newCaptainPG(t *testing.T, idp *fakeIdentityProvider) *captainPG {
	t.Helper()
	pool := pgtest.NewPool(t)
	cfg := Config{
		Addr:         "127.0.0.1:0",
		RunRepo:      run.NewPostgresRepository(pool),
		CaptainStore: captain.NewStore(pool),
	}
	if idp != nil {
		cfg.IdentityProvider = &repoRuleIDP{fakeIdentityProvider: idp}
	}
	return &captainPG{pool: pool, audit: audit.NewPostgresRepository(pool), srv: New(cfg)}
}

// seedRule puts specBytes on the default branch (nil = no file there) and
// seeds one untenanted run of repo that caches no spec.
func (f *captainPG) seedRule(t *testing.T, repo string, specBytes []byte) {
	t.Helper()
	f.seedRunSpec(t, repo, nil)
	withRepoRule(f.srv, specBytes)
}

// seedRunSpec seeds one run for repo carrying specBytes (nil = no cached
// spec) as its cached WorkflowSpec.
func (f *captainPG) seedRunSpec(t *testing.T, repo string, specBytes []byte) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind, workflow_spec)
		VALUES ($1, $2, 'feature_change', 'sha', 'cli', 'succeeded', 'local', $3)`, uuid.New(), repo, specBytes); err != nil {
		t.Fatalf("seed run: %v", err)
	}
}

// seedEntry appends a captain entry BY CONSTRUCTION (straight onto the
// global chain, bypassing every transition control) and returns it.
func (f *captainPG) seedEntry(t *testing.T, category string, payload map[string]any) *audit.Entry {
	t.Helper()
	raw, _ := json.Marshal(payload)
	kind := audit.ActorUser
	subject, _ := payload["subject"].(string)
	e, err := f.audit.AppendGlobalChained(context.Background(), audit.GlobalChainAppendParams{
		Timestamp: time.Now().UTC(), Category: category, ActorKind: &kind, ActorSubject: &subject, Payload: raw,
	})
	if err != nil {
		t.Fatalf("seed %s: %v", category, err)
	}
	return e
}

func (f *captainPG) seedCaptain(t *testing.T, repo, subject string) {
	f.seedEntry(t, captain.CategoryAssigned, map[string]any{
		"repo": repo, "subject": subject, "identity_verified": captain.IdentityVerified(subject)})
}

func (f *captainPG) seedOffer(t *testing.T, repo, by, successor string) *audit.Entry {
	return f.seedEntry(t, captain.CategoryHandoverOffered, map[string]any{
		"repo": repo, "subject": by, "identity_verified": true, "successor": successor})
}

type captainChainRow struct {
	Category string
	Payload  map[string]any
}

// chain reads repo's captain entries straight from audit_entries (not
// through the code under test), ascending.
func (f *captainPG) chain(t *testing.T, repo string) []captainChainRow {
	t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT category, payload FROM audit_entries
		WHERE run_id IS NULL AND category LIKE 'captain_%' AND payload->>'repo' = $1 ORDER BY sequence`, repo)
	if err != nil {
		t.Fatalf("read chain: %v", err)
	}
	defer rows.Close()
	var out []captainChainRow
	for rows.Next() {
		var r captainChainRow
		var raw []byte
		if err := rows.Scan(&r.Category, &raw); err != nil {
			t.Fatalf("scan: %v", err)
		}
		_ = json.Unmarshal(raw, &r.Payload)
		out = append(out, r)
	}
	return out
}

func (f *captainPG) get(t *testing.T, repo string) (captainResponse, string) {
	t.Helper()
	w := serveCaptain(t, f.srv, http.MethodGet, "/v0/captain?repo="+repo, "", &Identity{Subject: "github:reader"})
	if w.Code != http.StatusOK {
		t.Fatalf("GET /v0/captain = %d:\n%s", w.Code, w.Body.String())
	}
	var body captainResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return body, w.Body.String()
}

// verb POSTs one verb as subject (a cookie-session identity) and returns
// status + body.
func (f *captainPG) verb(t *testing.T, name, subject, body string) (int, string) {
	t.Helper()
	w := serveCaptain(t, f.srv, http.MethodPost, "/v0/captain/"+name, body, repoRuleSession(subject))
	return w.Code, w.Body.String()
}

func captainBody(repo string) string { return `{"repo":"` + repo + `"}` }

func captainCode(t *testing.T, body string) string {
	t.Helper()
	var env errorEnvelope
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("decode error envelope: %v\n%s", err, body)
	}
	return env.Error.Code
}

var trivialSpec = captainApprovalSpec([2]string{})

// TestCaptain_HandoverEndToEnd: offer then accept returns 200, GET reports
// the NEW captain and the chain holds a captain_assigned naming the offer.
func TestCaptain_HandoverEndToEnd(t *testing.T) {
	f := newCaptainPG(t, nil)
	const repo = "acme/handover"
	f.seedCaptain(t, repo, "github:alice")
	if code, body := f.verb(t, "offer", "github:alice", `{"repo":"`+repo+`","successor":"github:bob"}`); code != 200 {
		t.Fatalf("offer = %d %s", code, body)
	}
	got, _ := f.get(t, repo)
	if got.PendingOffer == nil || got.PendingOffer.Successor != "github:bob" || got.PendingOffer.OfferedBy != "github:alice" {
		t.Fatalf("pending_offer = %+v, want alice -> bob", got.PendingOffer)
	}
	if code, body := f.verb(t, "accept", "github:bob", captainBody(repo)); code != 200 {
		t.Fatalf("accept = %d %s", code, body)
	}
	got, _ = f.get(t, repo)
	if got.Captain == nil || got.Captain.Subject != "github:bob" || got.Captain.Basis != "assigned" || got.Captain.ClaimVerified != nil {
		t.Errorf("captain = %+v, want github:bob assigned with claim_verified null", got.Captain)
	}
	if got.PendingOffer != nil {
		t.Errorf("pending_offer = %+v, want cleared", got.PendingOffer)
	}
	chain := f.chain(t, repo)
	last := chain[len(chain)-1]
	if last.Category != captain.CategoryAssigned || last.Payload["previous_captain"] != "github:alice" || last.Payload["offer_entry_hash"] != got.History[1].EntryHash {
		t.Errorf("last entry = %+v, want captain_assigned naming the offer and alice", last)
	}
}

// TestCaptain_OfferThenWithdraw: GET reports the ORIGINAL captain and no
// pending offer.
func TestCaptain_OfferThenWithdraw(t *testing.T) {
	f := newCaptainPG(t, nil)
	const repo = "acme/withdraw"
	f.seedCaptain(t, repo, "github:alice")
	if code, body := f.verb(t, "offer", "github:alice", `{"repo":"`+repo+`","successor":"github:bob"}`); code != 200 {
		t.Fatalf("offer = %d %s", code, body)
	}
	if code, body := f.verb(t, "withdraw", "github:alice", captainBody(repo)); code != 200 {
		t.Fatalf("withdraw = %d %s", code, body)
	}
	got, _ := f.get(t, repo)
	if got.Captain == nil || got.Captain.Subject != "github:alice" || got.PendingOffer != nil {
		t.Errorf("record = captain %+v offer %+v, want alice and no offer", got.Captain, got.PendingOffer)
	}
}

// TestCaptain_WithdrawByNonOffererRefused: the ONE withdraw-authorization
// check through the real handler — the offer survives.
func TestCaptain_WithdrawByNonOffererRefused(t *testing.T) {
	f := newCaptainPG(t, nil)
	const repo = "acme/withdraw-other"
	f.seedCaptain(t, repo, "github:alice")
	f.seedOffer(t, repo, "github:alice", "github:carol")
	code, body := f.verb(t, "withdraw", "github:bob", captainBody(repo))
	if code != http.StatusForbidden || captainCode(t, body) != "captain_not_offerer" {
		t.Fatalf("withdraw by bob = %d %s, want 403 captain_not_offerer", code, body)
	}
	if got, _ := f.get(t, repo); got.PendingOffer == nil {
		t.Error("the offer was cleared by a non-offerer")
	}
}

// TestCaptain_AcceptWithoutOfferLeavesChainUnchanged (C3): 409
// captain_no_offer and the GET body is byte-unchanged.
func TestCaptain_AcceptWithoutOfferLeavesChainUnchanged(t *testing.T) {
	f := newCaptainPG(t, nil)
	const repo = "acme/no-offer"
	f.seedCaptain(t, repo, "github:alice")
	_, before := f.get(t, repo)
	code, body := f.verb(t, "accept", "github:bob", captainBody(repo))
	if code != http.StatusConflict || captainCode(t, body) != "captain_no_offer" {
		t.Errorf("accept = %d %s, want 409 captain_no_offer", code, body)
	}
	if _, after := f.get(t, repo); after != before {
		t.Errorf("GET changed after a refused accept:\nbefore %s\nafter  %s", before, after)
	}
}

// TestCaptain_OfferByNonCaptainLeavesChainUnchanged (C2): bob, a non-agent
// who is not captain, cannot offer alice's seat.
func TestCaptain_OfferByNonCaptainLeavesChainUnchanged(t *testing.T) {
	f := newCaptainPG(t, nil)
	const repo = "acme/offer-other"
	f.seedCaptain(t, repo, "github:alice")
	code, body := f.verb(t, "offer", "github:bob", `{"repo":"`+repo+`","successor":"github:carol"}`)
	if code != http.StatusForbidden || captainCode(t, body) != "captain_not_captain" {
		t.Errorf("offer by bob = %d %s, want 403 captain_not_captain", code, body)
	}
	if n := len(f.chain(t, repo)); n != 1 {
		t.Errorf("chain has %d entries, want 1 (no offer appended)", n)
	}
	if got, _ := f.get(t, repo); got.PendingOffer != nil {
		t.Errorf("pending_offer = %+v, want none", got.PendingOffer)
	}
}

// TestCaptain_ClaimWhileCaptainExistsRefused (C4): bob satisfies a
// non-trivial predicate, so only the seat-held check refuses him.
func TestCaptain_ClaimWhileCaptainExistsRefused(t *testing.T) {
	f := newCaptainPG(t, &fakeIdentityProvider{perm: identity.PermissionAdmin})
	const repo = "acme/held"
	f.seedRule(t, repo, captainApprovalSpec([2]string{"admin", ""}))
	f.seedCaptain(t, repo, "github:alice")
	code, body := f.verb(t, "claim", "github:bob", captainBody(repo))
	if code != http.StatusConflict || captainCode(t, body) != "captain_exists" {
		t.Errorf("claim = %d %s, want 409 captain_exists", code, body)
	}
	if n := len(f.chain(t, repo)); n != 1 {
		t.Errorf("chain has %d entries, want 1", n)
	}
	if got, _ := f.get(t, repo); got.Captain == nil || got.Captain.Subject != "github:alice" {
		t.Errorf("captain = %+v, want alice", got.Captain)
	}
}

// TestCaptain_RelinquishByCaptainVacates: 200 and GET reports a vacant seat.
func TestCaptain_RelinquishByCaptainVacates(t *testing.T) {
	f := newCaptainPG(t, nil)
	const repo = "acme/relinquish"
	f.seedCaptain(t, repo, "github:alice")
	if code, body := f.verb(t, "relinquish", "github:alice", captainBody(repo)); code != 200 {
		t.Fatalf("relinquish = %d %s", code, body)
	}
	got, _ := f.get(t, repo)
	if got.Captain != nil || got.LastCaptain == nil || *got.LastCaptain != "github:alice" {
		t.Errorf("record = captain %+v last %v, want vacant with last_captain alice", got.Captain, got.LastCaptain)
	}
}

// TestCaptain_RelinquishByNonCaptainRefused (C7).
func TestCaptain_RelinquishByNonCaptainRefused(t *testing.T) {
	f := newCaptainPG(t, nil)
	const repo = "acme/relinquish-other"
	f.seedCaptain(t, repo, "github:alice")
	_, before := f.get(t, repo)
	code, body := f.verb(t, "relinquish", "github:bob", captainBody(repo))
	if code != http.StatusForbidden || captainCode(t, body) != "captain_not_captain" {
		t.Errorf("relinquish by bob = %d %s, want 403 captain_not_captain", code, body)
	}
	if _, after := f.get(t, repo); after != before {
		t.Errorf("GET changed after a refused relinquish:\nbefore %s\nafter  %s", before, after)
	}
}

// TestCaptain_TrivialPredicateClaimIsUnverified (C11): a claim under a
// positively-trivial predicate records claim_verified FALSE on the persisted
// payload and the GET body.
func TestCaptain_TrivialPredicateClaimIsUnverified(t *testing.T) {
	f := newCaptainPG(t, nil)
	const repo = "acme/trivial"
	f.seedRule(t, repo, trivialSpec)
	if code, body := f.verb(t, "claim", "github:qualified", captainBody(repo)); code != 200 {
		t.Fatalf("claim = %d %s", code, body)
	}
	chain := f.chain(t, repo)
	if len(chain) != 1 || chain[0].Category != captain.CategoryClaimed {
		t.Fatalf("chain = %+v, want one captain_claimed", chain)
	}
	p := chain[0].Payload
	if p["claim_verified"] != false || p["identity_verified"] != true || p["predicate_basis"] != captainTrivialBasis || p["page_pending"] != true {
		t.Errorf("payload = %v, want claim_verified false, identity_verified true, trivial basis, page_pending", p)
	}
	got, _ := f.get(t, repo)
	if got.Captain == nil || got.Captain.ClaimVerified == nil || *got.Captain.ClaimVerified {
		t.Errorf("GET captain = %+v, want claim_verified false", got.Captain)
	}
}

// TestCaptain_ReadRendersClaimVerifiedSeparately (C12): the one state where
// the two flags DISAGREE — identity_verified true, claim_verified false —
// asserted on the raw GET body.
func TestCaptain_ReadRendersClaimVerifiedSeparately(t *testing.T) {
	f := newCaptainPG(t, nil)
	const repo = "acme/separate"
	f.seedRule(t, repo, trivialSpec)
	if code, body := f.verb(t, "claim", "github:qualified", captainBody(repo)); code != 200 {
		t.Fatalf("claim = %d %s", code, body)
	}
	_, raw := f.get(t, repo)
	var body struct {
		Captain map[string]any `json:"captain"`
	}
	_ = json.Unmarshal([]byte(raw), &body)
	if body.Captain["identity_verified"] != true || body.Captain["claim_verified"] != false {
		t.Errorf("captain = %v, want identity_verified true and claim_verified false", body.Captain)
	}
}

// TestCaptain_NonTrivialSatisfiedClaimIsVerified: claim_verified TRUE.
func TestCaptain_NonTrivialSatisfiedClaimIsVerified(t *testing.T) {
	f := newCaptainPG(t, &fakeIdentityProvider{perm: identity.PermissionAdmin})
	const repo = "acme/verified"
	f.seedRule(t, repo, captainApprovalSpec([2]string{"admin", ""}))
	if code, body := f.verb(t, "claim", "github:bob", captainBody(repo)); code != 200 {
		t.Fatalf("claim = %d %s", code, body)
	}
	chain := f.chain(t, repo)
	if len(chain) != 1 || chain[0].Payload["claim_verified"] != true || chain[0].Payload["predicate_basis"] != "min_permission:admin" {
		t.Errorf("chain = %+v, want one claim with claim_verified true", chain)
	}
	if got, _ := f.get(t, repo); got.Captain == nil || got.Captain.ClaimVerified == nil || !*got.Captain.ClaimVerified {
		t.Errorf("GET captain = %+v, want claim_verified true", got.Captain)
	}
}

// TestCaptain_ClaimFailingStrictestPredicateRefused (C8): min_permission
// admin on ONE gate, the claimant resolves to read — 403 and no entry.
func TestCaptain_ClaimFailingStrictestPredicateRefused(t *testing.T) {
	f := newCaptainPG(t, &fakeIdentityProvider{perm: identity.PermissionRead})
	const repo = "acme/rejected"
	f.seedRule(t, repo, captainApprovalSpec([2]string{}, [2]string{"admin", ""}))
	code, body := f.verb(t, "claim", "github:bob", captainBody(repo))
	if code != http.StatusForbidden || captainCode(t, body) != "captain_predicate_rejected" {
		t.Errorf("claim = %d %s, want 403 captain_predicate_rejected", code, body)
	}
	if n := len(f.chain(t, repo)); n != 0 {
		t.Errorf("chain has %d entries, want 0", n)
	}
	if got, _ := f.get(t, repo); got.Captain != nil {
		t.Errorf("captain = %+v, want vacant", got.Captain)
	}
}

// TestCaptain_ClaimWithUndeterminablePredicateRefused (C9/C10): each
// undeterminable basis refuses 422 and appends nothing.
func TestCaptain_ClaimWithUndeterminablePredicateRefused(t *testing.T) {
	cases := []struct {
		name      string
		idp       *fakeIdentityProvider
		spec      []byte
		seedRun   bool
		wantBasis string
	}{
		{"no run", nil, nil, false, "undeterminable:no_run"},
		{"no rule on the default branch", nil, nil, true, "undeterminable:rule_missing"},
		{"malformed spec", nil, []byte("version: [broken"), true, "undeterminable:spec_unparseable"},
		{"identity provider erroring", &fakeIdentityProvider{permErr: errors.New("forge down")}, captainApprovalSpec([2]string{"admin", ""}), true, "undeterminable:identity_unavailable"},
		{"identity provider unwired", nil, captainApprovalSpec([2]string{"admin", ""}), true, "undeterminable:identity_unconfigured"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCaptainPG(t, tc.idp)
			const repo = "acme/undeterminable"
			if tc.seedRun {
				f.seedRule(t, repo, tc.spec)
			}
			code, body := f.verb(t, "claim", "github:bob", captainBody(repo))
			if code != http.StatusUnprocessableEntity || captainCode(t, body) != "captain_predicate_undeterminable" {
				t.Fatalf("claim = %d %s, want 422 captain_predicate_undeterminable", code, body)
			}
			var env errorEnvelope
			_ = json.Unmarshal([]byte(body), &env)
			if env.Error.Details["predicate_basis"] != tc.wantBasis {
				t.Errorf("predicate_basis = %v, want %s", env.Error.Details["predicate_basis"], tc.wantBasis)
			}
			if n := len(f.chain(t, repo)); n != 0 {
				t.Errorf("chain has %d entries, want 0", n)
			}
			if got, _ := f.get(t, repo); got.Captain != nil {
				t.Errorf("captain = %+v, want vacant", got.Captain)
			}
		})
	}
}

// TestCaptain_ClaimAfterRelinquishRecordsPreviousCaptain (C14):
// assigned(alice) -> relinquished(alice) -> claim(bob) records
// previous_captain alice on the persisted payload.
func TestCaptain_ClaimAfterRelinquishRecordsPreviousCaptain(t *testing.T) {
	f := newCaptainPG(t, nil)
	const repo = "acme/previous"
	f.seedRule(t, repo, trivialSpec)
	f.seedCaptain(t, repo, "github:alice")
	if code, body := f.verb(t, "relinquish", "github:alice", captainBody(repo)); code != 200 {
		t.Fatalf("relinquish = %d %s", code, body)
	}
	if code, body := f.verb(t, "claim", "github:bob", captainBody(repo)); code != 200 {
		t.Fatalf("claim = %d %s", code, body)
	}
	chain := f.chain(t, repo)
	last := chain[len(chain)-1]
	if last.Category != captain.CategoryClaimed || last.Payload["previous_captain"] != "github:alice" {
		t.Errorf("last entry = %+v, want captain_claimed with previous_captain github:alice", last)
	}
}

// TestCaptain_StaticSubjectCarriesIdentityUnverified (C13): a static subject
// that claims (and is then offered to) carries identity_verified FALSE on
// the GET captain, the GET pending offer, and every entry payload.
func TestCaptain_StaticSubjectCarriesIdentityUnverified(t *testing.T) {
	f := newCaptainPG(t, nil)
	const repo = "acme/static"
	f.seedRule(t, repo, trivialSpec)
	if code, body := f.verb(t, "claim", "brett@local-mcp", captainBody(repo)); code != 200 {
		t.Fatalf("claim = %d %s", code, body)
	}
	if code, body := f.verb(t, "offer", "brett@local-mcp", `{"repo":"`+repo+`","successor":"ops@local"}`); code != 200 {
		t.Fatalf("offer = %d %s", code, body)
	}
	got, _ := f.get(t, repo)
	if got.Captain == nil || got.Captain.IdentityVerified {
		t.Errorf("GET captain = %+v, want identity_verified false", got.Captain)
	}
	if got.PendingOffer == nil || got.PendingOffer.IdentityVerified {
		t.Errorf("GET pending_offer = %+v, want identity_verified false", got.PendingOffer)
	}
	for _, e := range f.chain(t, repo) {
		if e.Payload["identity_verified"] != false {
			t.Errorf("%s payload identity_verified = %v, want false", e.Category, e.Payload["identity_verified"])
		}
		if v, ok := e.Payload["successor_identity_verified"]; ok && v != false {
			t.Errorf("%s payload successor_identity_verified = %v, want false", e.Category, v)
		}
	}
}

// TestCaptain_AgentSubjectRefusedOnEveryVerb (C1): an operator-agent token
// holding write:approvals is refused 403 on every verb, in the one state per
// verb where it would otherwise succeed, and the chain gains nothing. A
// delegated:true human claim is refused the same way.
func TestCaptain_AgentSubjectRefusedOnEveryVerb(t *testing.T) {
	f := newCaptainPG(t, nil)
	agent := operatorrole.CampaignActorSubject
	agentID := &Identity{Subject: agent, TokenID: "tok-agent", Scopes: []string{scopeCaptainRead, scopeCaptainWrite}}
	cases := []struct {
		verb, repo, body string
		seed             func(repo string)
	}{
		{"claim", "acme/agent-claim", "", func(repo string) { f.seedRule(t, repo, trivialSpec) }},
		{"offer", "acme/agent-offer", `,"successor":"github:bob"`, func(repo string) { f.seedCaptain(t, repo, agent) }},
		{"relinquish", "acme/agent-relinquish", "", func(repo string) { f.seedCaptain(t, repo, agent) }},
		{"accept", "acme/agent-accept", "", func(repo string) {
			f.seedCaptain(t, repo, "github:alice")
			f.seedOffer(t, repo, "github:alice", agent)
		}},
		{"withdraw", "acme/agent-withdraw", "", func(repo string) {
			f.seedCaptain(t, repo, agent)
			f.seedOffer(t, repo, agent, "github:bob")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.verb, func(t *testing.T) {
			tc.seed(tc.repo)
			before := len(f.chain(t, tc.repo))
			_, getBefore := f.get(t, tc.repo)
			w := serveCaptain(t, f.srv, http.MethodPost, "/v0/captain/"+tc.verb, `{"repo":"`+tc.repo+`"`+tc.body+`}`, agentID)
			if w.Code != http.StatusForbidden || captainErrCode(t, w) != "captain_agent_identity_refused" {
				t.Errorf("%s by agent = %d %s, want 403 captain_agent_identity_refused", tc.verb, w.Code, w.Body.String())
			}
			if after := len(f.chain(t, tc.repo)); after != before {
				t.Errorf("chain grew %d -> %d on a refused agent %s", before, after, tc.verb)
			}
			if _, getAfter := f.get(t, tc.repo); getAfter != getBefore {
				t.Errorf("GET changed after a refused agent %s:\nbefore %s\nafter  %s", tc.verb, getBefore, getAfter)
			}
		})
	}
	t.Run("delegated human claim", func(t *testing.T) {
		const repo = "acme/delegated-claim"
		f.seedRule(t, repo, trivialSpec)
		code, body := f.verb(t, "claim", "github:alice", `{"repo":"`+repo+`","delegated":true}`)
		if code != http.StatusForbidden || captainCode(t, body) != "captain_agent_identity_refused" {
			t.Errorf("delegated claim = %d %s, want 403 captain_agent_identity_refused", code, body)
		}
		if n := len(f.chain(t, repo)); n != 0 {
			t.Errorf("chain has %d entries, want 0", n)
		}
	})
}

// TestCaptain_SeatedCaptainDoesNotAffectApproval (ADR-083 rule 1): with a
// captain seated for the run's repo on a real captain store, a normal gate
// approval by a DIFFERENT subject advances with the same status, the same
// stage state and the same approval_submitted payload shape as the identical
// approval on a server with no captain record at all.
func TestCaptain_SeatedCaptainDoesNotAffectApproval(t *testing.T) {
	approve := func(withCaptain bool) (int, run.StageState, []string) {
		s, _, rr, au, _ := newApprovalServerWithIdentity(t, &fakeIdentityProvider{perm: identity.PermissionAdmin})
		stage := seedPredicateStage(rr, au, 1, "write", "", "github:author")
		if withCaptain {
			f := newCaptainPG(t, nil)
			repo := rr.runs[stage.RunID].Repo
			f.seedCaptain(t, repo, "github:captain-a")
			s.cfg.CaptainStore = f.srv.cfg.CaptainStore
			if got, _ := f.get(t, repo); got.Captain == nil || got.Captain.Subject != "github:captain-a" {
				t.Fatalf("captain not seated: %+v", got.Captain)
			}
		}
		w := submitApprovalAs(t, s, stage.ID, "github:approver-b", `{"decision":"approve"}`)
		var keys []string
		for _, p := range au.appended {
			if p.Category != "approval_submitted" {
				continue
			}
			var m map[string]any
			_ = json.Unmarshal(p.Payload, &m)
			for k := range m {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		return w.Code, rr.stages[stage.ID].State, keys
	}
	c0, s0, k0 := approve(false)
	c1, s1, k1 := approve(true)
	if c0 != http.StatusOK || c1 != c0 || s1 != s0 || !reflect.DeepEqual(k1, k0) {
		t.Errorf("with captain: status %d state %s keys %v; without: status %d state %s keys %v — want identical 200s",
			c1, s1, k1, c0, s0, k0)
	}
}

// seedAccountCaptain seats subject on repo inside acct's partition, by
// construction on the global chain.
func (f *captainPG) seedAccountCaptain(t *testing.T, acct uuid.UUID, repo, subject string) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO accounts (id, account_key) VALUES ($1, $2)`, acct, "acct-"+acct.String()[:8]); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	raw, _ := json.Marshal(map[string]any{"repo": repo, "subject": subject, "identity_verified": captain.IdentityVerified(subject)})
	kind := audit.ActorUser
	if _, err := f.audit.AppendGlobalChained(context.Background(), audit.GlobalChainAppendParams{
		Timestamp: time.Now().UTC(), Category: captain.CategoryAssigned, ActorKind: &kind, ActorSubject: &subject,
		Payload: raw, AccountID: &acct,
	}); err != nil {
		t.Fatalf("seed account captain: %v", err)
	}
}

// TestCurrentCaptain_Trichotomy pins the shared read (E76.3 / #3766): each
// basis on its own fixture, against the REAL captain.Store.
func TestCurrentCaptain_Trichotomy(t *testing.T) {
	f := newCaptainPG(t, nil)
	f.seedCaptain(t, "acme/seated", "github:alice")
	f.seedCaptain(t, "acme/vacated", "github:bob")
	f.seedEntry(t, captain.CategoryRelinquished, map[string]any{"repo": "acme/vacated", "subject": "github:bob", "identity_verified": true})
	ctx := context.Background()

	t.Run("captain", func(t *testing.T) {
		subject, verified, basis := f.srv.currentCaptain(ctx, nil, "acme/seated")
		if subject != "github:alice" || !verified || basis != captainBasisCaptain {
			t.Errorf("got (%q, %v, %q), want (github:alice, true, captain)", subject, verified, basis)
		}
	})
	t.Run("static subject is seated but unverified", func(t *testing.T) {
		f.seedCaptain(t, "acme/static", "brett@local-mcp")
		subject, verified, basis := f.srv.currentCaptain(ctx, nil, "acme/static")
		if subject != "brett@local-mcp" || verified || basis != captainBasisCaptain {
			t.Errorf("got (%q, %v, %q), want (brett@local-mcp, false, captain)", subject, verified, basis)
		}
	})
	t.Run("vacant after relinquish", func(t *testing.T) {
		subject, _, basis := f.srv.currentCaptain(ctx, nil, "acme/vacated")
		if subject != "" || basis != captainBasisVacant {
			t.Errorf("got (%q, %q), want vacant", subject, basis)
		}
	})
	t.Run("vacant with no history", func(t *testing.T) {
		if _, _, basis := f.srv.currentCaptain(ctx, nil, "acme/never"); basis != captainBasisVacant {
			t.Errorf("basis = %q, want vacant", basis)
		}
	})
	t.Run("unavailable on a read error", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		subject, _, basis := f.srv.currentCaptain(cancelled, nil, "acme/seated")
		if subject != "" || basis != captainBasisUnavailable {
			t.Errorf("a failed read must be unavailable (never vacant); got (%q, %q)", subject, basis)
		}
	})
	t.Run("unavailable when the store is not wired", func(t *testing.T) {
		bare := New(Config{Addr: "127.0.0.1:0"})
		if _, _, basis := bare.currentCaptain(ctx, nil, "acme/seated"); basis != captainBasisUnavailable {
			t.Errorf("basis = %q, want unavailable", basis)
		}
		if bare.issueCommentCaptainResolver() != nil {
			t.Errorf("an unwired store must leave the notifier's resolver nil (today's notifier)")
		}
	})
}

// TestIssueCommentCaptainResolver_UsesRunAccountNotCtx pins approval
// condition 4: the notifier's resolver reads the partition named by the
// account id it is GIVEN (the run's), from a context carrying NO request
// identity. The seat exists only in acct's partition, so resolving from ctx
// (which names no account → the untenanted partition) would report vacant.
func TestIssueCommentCaptainResolver_UsesRunAccountNotCtx(t *testing.T) {
	f := newCaptainPG(t, nil)
	acct := uuid.New()
	f.seedAccountCaptain(t, acct, "acme/tenant", "github:alice")
	resolve := f.srv.issueCommentCaptainResolver()
	if resolve == nil {
		t.Fatal("a wired CaptainStore must yield a resolver")
	}
	ctx := context.Background() // no request identity
	if IdentityFrom(ctx).AccountID != "" {
		t.Fatal("fixture: ctx must carry no identity")
	}

	got := resolve(ctx, acct.String(), "acme/tenant")
	if got.Basis != captainBasisCaptain || got.Subject != "github:alice" || !got.IdentityVerified {
		t.Errorf("run-account read = %+v, want the seated github:alice", got)
	}
	if other := resolve(ctx, "", "acme/tenant"); other.Basis != captainBasisVacant {
		t.Errorf("the untenanted partition holds no seat; got %+v", other)
	}
	if bad := resolve(ctx, "not-a-uuid", "acme/tenant"); bad.Basis != captainBasisUnavailable {
		t.Errorf("an unparseable run account must be unavailable, never the untenanted read; got %+v", bad)
	}
}

// captainHTTP uses the same private TLS forge for each browser of a workspace.
// The code selects a fixed profile, so no mutable current-login state is shared.
type captainHTTP struct {
	pool        *pgxpool.Pool
	reader      *pgxpool.Conn
	account     uuid.UUID
	host        string
	srv         *Server
	permissions *captainPermissions
	rules       map[string][]byte
	secrets     []string
	briefHead   int64
}

type captainPermissions struct {
	fakeIdentityProvider
	holderID, checkedID int64
	byID                map[int64]identity.Permission
	host, repo, subject string
}

func (p *captainPermissions) PermissionIdentity(_ context.Context, repo, subject string) (identity.ForgeUser, identity.Permission, error) {
	p.permCalls++
	p.repo, p.subject, p.checkedID = repo, subject, p.holderID
	return identity.ForgeUser{Provider: "github", Subject: subject, Host: p.host, UserID: p.holderID}, p.byID[p.holderID], nil
}

func (p *captainPermissions) VerifyDeviceIdentity(context.Context, string) (identity.ForgeUser, error) {
	return identity.ForgeUser{}, errors.New("not used")
}

type captainClient struct {
	session, csrf, bearer string
}

func newCaptainHTTP(t *testing.T) *captainHTTP {
	t.Helper()
	ctx := t.Context()
	pool := pgtest.NewPool(t)
	read, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(read.Release)
	acct := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO accounts (id,provider,account_key) VALUES ($1,'github','demo')`, acct); err != nil {
		t.Fatal(err)
	}
	for _, login := range []string{"alice", "bob"} {
		if _, err := pool.Exec(ctx, `INSERT INTO account_members(id,account_id,provider,member_ref,origin,role)
			VALUES (gen_random_uuid(),$1,'github',$2,'invited','member')`, acct, login); err != nil {
			t.Fatal(err)
		}
	}
	const secret = "private-captain-client-secret"
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("client_secret") != secret {
			t.Error("missing client secret")
		}
		accessToken := "private-token-" + r.FormValue("code")
		if err := json.NewEncoder(w).Encode(map[string]string{"access_token": accessToken}); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer private-token-code-a":
			fmt.Fprint(w, `{"id":71,"login":"alice"}`)
		case "Bearer private-token-code-b":
			fmt.Fprint(w, `{"id":82,"login":"bob"}`)
		case "Bearer private-token-code-reused":
			fmt.Fprint(w, `{"id":93,"login":"alice"}`)
		case "Bearer private-token-code-legacy":
			http.Redirect(w, r, "/indirect", http.StatusFound)
		default:
			http.Error(w, "unknown token", http.StatusForbidden)
		}
	})
	mux.HandleFunc("GET /indirect", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"id":71,"login":"alice"}`)
	})
	forge := httptest.NewTLSServer(mux)
	t.Cleanup(forge.Close)
	perms := &captainPermissions{host: forge.Listener.Addr().String(), holderID: 71, byID: map[int64]identity.Permission{71: identity.PermissionWrite}}
	srv := New(Config{
		Addr: "127.0.0.1:0", AuthRepo: auth.NewPostgresRepository(pool), AuthRedirectAfterLogin: "/app",
		AuthMembership: auth.NewMembershipResolver(auth.NewAccountMembershipStore(accountdb.New(pool)), nil),
		AccountRoles:   account.NewStore(accountdb.New(pool)), APITokenRepo: apitoken.NewPostgresRepository(pool),
		GitHubOAuth: auth.NewGitHubOAuth("client", secret, "https://app.example/v0/auth/github/callback",
			auth.OAuthURLs{AuthorizeURL: forge.URL + "/authorize", TokenURL: forge.URL + "/token", UserURL: forge.URL + "/user"},
			auth.WithOAuthTransport(forge.Client().Transport)),
		IdentityProvider: perms, RunRepo: run.NewPostgresRepository(pool), CaptainStore: captain.NewStore(pool),
		AuditRepo: audit.NewPostgresRepository(pool), DigestStore: digest.NewStore(pool), DigestIndex: decisionindex.NewStore(pool),
	})
	f := &captainHTTP{pool: pool, reader: read, account: acct, host: forge.Listener.Addr().String(), srv: srv,
		permissions: perms, secrets: []string{secret}, rules: make(map[string][]byte)}
	srv.readRepoRule = func(_ context.Context, repo string) ([]byte, string, error) {
		if spec := f.rules[repo]; spec != nil {
			return spec, f.host, nil
		}
		return nil, "", errRepoRuleMissing
	}
	return f
}

func (f *captainHTTP) login(t *testing.T, who string) captainClient {
	t.Helper()
	h := f.srv.Handler()
	start := httptest.NewRecorder()
	h.ServeHTTP(start, httptest.NewRequest("GET", "/v0/auth/github/login", nil))
	loc, err := url.Parse(start.Header().Get("Location"))
	if err != nil || start.Code != 302 || loc.Query().Get("state") == "" {
		t.Fatal("missing OAuth state")
	}
	code := "code-" + who
	req := httptest.NewRequest("GET", "/v0/auth/github/callback?code="+code+"&state="+url.QueryEscape(loc.Query().Get("state")), nil)
	for _, c := range start.Result().Cookies() {
		if c.Name == auth.StateCookieName {
			req.AddCookie(c)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var client captainClient
	for _, c := range w.Result().Cookies() {
		switch c.Name {
		case auth.SessionCookieName:
			client.session = c.Value
		case CSRFCookieName:
			client.csrf = c.Value
		}
	}
	if w.Code != 302 || w.Header().Get("Location") != "/app" || client.session == "" || client.csrf == "" {
		t.Fatalf("callback %s failed (%d)", who, w.Code)
	}
	if who == "legacy" {
		var empty bool
		if err := f.reader.QueryRow(t.Context(), `SELECT forge_subject IS NULL AND forge_host IS NULL AND forge_user_id IS NULL
			FROM sessions WHERE token_hash=$1 AND account_id=$2`, fmt.Sprintf("%x", sha256.Sum256([]byte(client.session))), f.account).Scan(&empty); err != nil || !empty {
			t.Fatalf("expected a NULL observation on the older session: %v", err)
		}
	}
	f.secrets = append(f.secrets, code, "private-token-"+code, client.session, client.csrf)
	return client
}

func (f *captainHTTP) bearer(t *testing.T, kind string) captainClient {
	t.Helper()
	repo := apitoken.NewPostgresRepository(f.pool)
	scopes := []string{scopeCaptainWrite, scopeCaptainRead}
	var tok *apitoken.Token
	var err error
	switch kind {
	case "unbound":
		tok, err = repo.Issue(t.Context(), "github:alice", scopes)
	case "ratify":
		tok, err = repo.(apitoken.RatificationIssuer).IssueRatificationOAuth(t.Context(), identity.ForgeUser{Provider: "github", Subject: "github:alice", Host: f.host, UserID: 71})
	default:
		tok, err = repo.IssueForAccount(t.Context(), "github:"+kind, scopes, f.account.String())
	}
	if err != nil {
		t.Fatal(err)
	}
	f.secrets = append(f.secrets, tok.PlainText)
	return captainClient{bearer: tok.PlainText}
}

func (f *captainHTTP) noCredentials(t *testing.T, raw []byte) {
	t.Helper()
	for _, secret := range f.secrets {
		if strings.Contains(string(raw), secret) || strings.Contains(string(raw), fmt.Sprintf("%x", sha256.Sum256([]byte(secret)))) {
			t.Error("credential or hash in Captain response or audit payload")
		}
	}
}

// seed puts spec on the default branch (nil = no file there) and links the
// account to repo by one run that caches no spec.
func (f *captainHTTP) seed(t *testing.T, repo string, spec []byte, account *uuid.UUID) {
	t.Helper()
	f.rules[repo] = spec
	runID := uuid.New()
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO runs
		(id,account_id,repo,workflow_id,workflow_sha,trigger_source,state,runner_kind)
		VALUES ($1,$2,$3,'feature_change','sha','cli','succeeded','local')`, runID, account, repo); err != nil {
		t.Fatal(err)
	}
	// The brief's upper sequence comes from run entries.
	entry, err := f.srv.cfg.AuditRepo.AppendChained(t.Context(), audit.ChainAppendParams{
		RunID: runID, Timestamp: time.Now().UTC(), Category: "merge_verdict_recorded", Payload: json.RawMessage(`{"verdict":"merged"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.briefHead = entry.Sequence
}

func (f *captainHTTP) request(t *testing.T, c captainClient, verb, repo, extra string) *httptest.ResponseRecorder {
	t.Helper()
	method, path, body := "POST", "/v0/captain/"+verb, fmt.Sprintf(`{"repo":%q%s}`, repo, extra)
	if verb == "get" {
		method, path, body = "GET", "/v0/captain?repo="+url.QueryEscape(repo), ""
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if c.session != "" {
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: c.session})
		req.AddCookie(&http.Cookie{Name: CSRFCookieName, Value: c.csrf})
		req.Header.Set(CSRFHeaderName, c.csrf)
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, req)
	f.noCredentials(t, w.Body.Bytes())
	return w
}

func (f *captainHTTP) count(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.reader.QueryRow(t.Context(), `SELECT count(*) FROM audit_entries WHERE category = ANY($1)`, captain.Categories()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *captainHTTP) refuse(t *testing.T, c, reader captainClient, verb, repo, extra string, status int, code string) errorEnvelope {
	t.Helper()
	total := func() int {
		t.Helper()
		w := f.request(t, reader, "get", repo, "")
		var get struct {
			Total *int `json:"history_total"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &get) != nil || get.Total == nil {
			t.Fatalf("GET history_total = %d %s", w.Code, w.Body)
		}
		return *get.Total
	}
	before, history := f.count(t), total()
	w := f.request(t, c, verb, repo, extra)
	var env errorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if w.Code != status || env.Error.Code != code {
		t.Errorf("%s = %d %s, want %d %s", verb, w.Code, w.Body, status, code)
	}
	if after := f.count(t); after != before {
		t.Errorf("refusal changed Captain row count %d -> %d", before, after)
	}
	if after := total(); after != history {
		t.Errorf("refusal changed history_total %d -> %d", history, after)
	}
	return env
}

func (f *captainHTTP) committed(t *testing.T, repo string, account *uuid.UUID) []captain.ChainEntry {
	t.Helper()
	rows, err := f.reader.Query(t.Context(), `SELECT sequence,entry_hash,category,ts,payload,actor_kind,actor_subject,account_id
		FROM audit_entries WHERE run_id IS NULL AND category=ANY($1) AND payload->>'repo'=$2 ORDER BY sequence`, captain.Categories(), repo)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var entries []captain.ChainEntry
	for rows.Next() {
		var e captain.ChainEntry
		var kind, actor string
		var acct *uuid.UUID
		if err := rows.Scan(&e.Sequence, &e.EntryHash, &e.Category, &e.Timestamp, &e.Payload, &kind, &actor, &acct); err != nil {
			t.Fatal(err)
		}
		f.noCredentials(t, e.Payload)
		var p struct{ Subject string }
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatal(err)
		}
		if kind != "user" || actor != p.Subject || !reflect.DeepEqual(acct, account) {
			t.Fatalf("row actor or account = %q %q %v", kind, actor, acct)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return entries
}

func seatPayload(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var p map[string]any
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// Check the response and every GET history item against the committed chain,
// including the identity of each offer even after it has been resolved.
func (f *captainHTTP) success(t *testing.T, c captainClient, repo, verb, id string, account *uuid.UUID) captainVerbResponse {
	t.Helper()
	before := f.count(t)
	extra := ""
	if verb == "offer" {
		extra = `,"successor":"github:bob"`
	}
	w := f.request(t, c, verb, repo, extra)
	if w.Code != 200 {
		t.Fatalf("POST %s = %d %s", verb, w.Code, w.Body)
	}
	var post captainVerbResponse
	if err := json.Unmarshal(w.Body.Bytes(), &post); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t); n != before+1 {
		t.Fatalf("%s appended %d rows", verb, n-before)
	}
	entries := f.committed(t, repo, account)
	if len(entries) == 0 {
		t.Fatal("no committed row")
	}
	last := entries[len(entries)-1]
	w = f.request(t, c, "get", repo, "")
	if w.Code != 200 {
		t.Fatalf("GET = %d %s", w.Code, w.Body)
	}
	var get captainResponse
	if err := json.Unmarshal(w.Body.Bytes(), &get); err != nil {
		t.Fatal(err)
	}
	if get.HistoryTotal != len(entries) || len(get.History) != len(entries) || get.SkippedEntries != 0 || get.Repo != repo || post.Repo != repo {
		t.Fatalf("GET history = %+v", get)
	}
	check := func(item captainHistoryItem, e captain.ChainEntry) {
		t.Helper()
		if item.EntryHash != e.EntryHash || item.Sequence != e.Sequence || item.Category != e.Category || !item.At.Equal(e.Timestamp) ||
			!reflect.DeepEqual(seatPayload(t, item.Payload), seatPayload(t, e.Payload)) {
			t.Fatalf("event %s did not match committed %s", item.EntryHash, e.EntryHash)
		}
	}
	check(post.Event, last)
	for i, e := range entries {
		check(get.History[i], e)
		// Keep the database instant for Derive, but match the wire location
		// for DeepEqual. pgx can return time.Local where JSON decodes Z as UTC.
		entries[i].Timestamp = e.Timestamp.In(get.History[i].At.Location())
	}
	if n := f.count(t); n != before+1 {
		t.Fatal("GET appended a row")
	}
	p := seatPayload(t, last.Payload)
	category := map[string]string{"claim": captain.CategoryClaimed, "offer": captain.CategoryHandoverOffered, "withdraw": captain.CategoryHandoverWithdrawn, "accept": captain.CategoryAssigned, "relinquish": captain.CategoryRelinquished}[verb]
	actor := "github:alice"
	if verb == "accept" || verb == "relinquish" {
		actor = "github:bob"
	}
	if last.Category != category || p["subject"] != actor || p["identity_verified"] != true {
		t.Fatalf("%s category or actor: %s %s", verb, last.Category, last.Payload)
	}
	stamp, _ := p["seat_precommit_at"].(string)
	at, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil || at.IsZero() || at.UTC().Format(time.RFC3339Nano) != stamp {
		t.Errorf("bad %s timestamp %q", verb, stamp)
	}
	got, present := p["verified_forge_identity"]
	want := map[string]any{"provider": "github", "host": f.host, "user_id": id}
	if present != (id != "") || (present && !reflect.DeepEqual(got, want)) {
		t.Errorf("%s identity = %v, want ID %q", verb, got, id)
	}
	state := captain.Derive(repo, entries)
	if !reflect.DeepEqual(post.Captain, get.Captain) || !reflect.DeepEqual(post.PendingOffer, get.PendingOffer) ||
		!reflect.DeepEqual(get.Captain, renderCaptainRecord(state.Current)) || !reflect.DeepEqual(get.PendingOffer, renderCaptainOffer(state.PendingOffer)) {
		t.Fatalf("%s disagrees across POST, GET and Derive: %+v %+v %+v", verb, post, get, state)
	}
	if verb == "relinquish" {
		if state.Current != nil || post.Captain != nil || get.LastCaptain == nil || *get.LastCaptain != "github:bob" {
			t.Fatal("loss did not vacate Bob's seat")
		}
	} else if state.Current == nil || state.Current.Subject != actor || post.Captain == nil || post.Captain.Subject != actor || !post.Captain.IdentityVerified {
		t.Fatalf("%s current Captain = %+v", verb, post.Captain)
	}
	if verb == "offer" {
		o := post.PendingOffer
		if o == nil || o.OfferedBy != "github:alice" || o.Successor != "github:bob" || !o.IdentityVerified || o.OfferEntryHash != last.EntryHash ||
			o.BriefHash == "" || p["brief_hash"] != o.BriefHash || o.BriefUnavailable ||
			p["brief_from_sequence"] != float64(o.BriefFromSequence) || p["brief_to_sequence"] != float64(o.BriefToSequence) ||
			o.BriefFromSequence != 1 || o.BriefToSequence != f.briefHead || p["successor"] != o.Successor || p["successor_identity_verified"] != true {
			t.Fatalf("offer or brief = %+v, payload %s", o, last.Payload)
		}
	} else if state.PendingOffer != nil || post.PendingOffer != nil {
		t.Fatalf("%s left an offer pending", verb)
	}
	if verb == "withdraw" || verb == "accept" {
		if len(entries) < 2 || p["offer_entry_hash"] != entries[len(entries)-2].EntryHash || entries[len(entries)-2].Category != captain.CategoryHandoverOffered {
			t.Fatalf("wrong offer link: %s", last.Payload)
		}
	}
	if verb == "accept" && (p["previous_captain"] != "github:alice" || get.LastCaptain == nil || *get.LastCaptain != "github:alice" ||
		post.Captain.Basis != "assigned" || post.Captain.ClaimVerified != nil || post.Captain.AssignedEntryHash != last.EntryHash) {
		t.Fatalf("assignment = %+v", post)
	}
	return post
}

func TestCaptainSessionEvidence_Postgres(t *testing.T) {
	const repo = "acme/widget"
	spec := captainApprovalSpec([2]string{"write", ""})
	claim := func(t *testing.T, f *captainHTTP, c captainClient, seat, id string, acct *uuid.UUID, verified bool) {
		t.Helper()
		before := f.permissions.permCalls
		post := f.success(t, c, seat, "claim", id, acct)
		p := seatPayload(t, post.Event.Payload)
		basis := captainTrivialBasis
		if verified {
			basis = "min_permission:write"
			if f.permissions.permCalls != before+1 || f.permissions.subject != "github:alice" || f.permissions.repo != seat {
				t.Errorf("permission lookup = %+v", f.permissions)
			}
		} else if f.permissions.permCalls != before {
			t.Error("unexpected permission lookup")
		}
		if post.Captain.Basis != "claimed" || post.Captain.ClaimVerified == nil || *post.Captain.ClaimVerified != verified ||
			p["claim_verified"] != verified || p["predicate_basis"] != basis || p["page_pending"] != true {
			t.Fatalf("claim = %+v, payload %v", post.Captain, p)
		}
	}
	for _, name := range []string{"matching-offer", "bearer-offer", "reused-login-offer"} {
		t.Run(name, func(t *testing.T) {
			f := newCaptainHTTP(t)
			f.seed(t, repo, spec, &f.account)
			a, b := f.login(t, "a"), f.login(t, "b")
			claim(t, f, a, repo, "71", &f.account, true)
			f.success(t, a, repo, "offer", "71", &f.account)
			f.success(t, a, repo, "withdraw", "", &f.account)
			by, id := a, "71"
			switch name {
			case "bearer-offer":
				by, id = f.bearer(t, "alice"), ""
			case "reused-login-offer":
				by, id = f.login(t, "reused"), "93"
			}
			f.success(t, by, repo, "offer", id, &f.account)
			f.success(t, b, repo, "accept", "82", &f.account)
			f.success(t, b, repo, "relinquish", "", &f.account)
			if f.permissions.permCalls != 1 {
				t.Errorf("unexpected permission reads: %d", f.permissions.permCalls)
			}
		})
	}
	for _, name := range []string{"legacy-cookie", "unbound-bearer", "trivial-claim", "second-browser", "cookie-precedence"} {
		t.Run(name, func(t *testing.T) {
			f := newCaptainHTTP(t)
			acct, workflow := &f.account, spec
			var a captainClient
			id := "71"
			switch name {
			case "legacy-cookie", "second-browser":
				a, id = f.login(t, "legacy"), ""
			case "unbound-bearer":
				// A bearer proves no numeric ID, so only a trivial rule admits it.
				a, id, acct = f.bearer(t, "unbound"), "", nil
				workflow = captainApprovalSpec([2]string{})
			case "trivial-claim":
				a = f.login(t, "a")
				workflow = append(captainApprovalSpec([2]string{}), []byte("              members: [alice]\n")...)
			case "cookie-precedence":
				a = f.login(t, "a")
				a.bearer = f.bearer(t, "bob").bearer
			}
			f.seed(t, repo, workflow, acct)
			if name == "second-browser" {
				fresh := f.login(t, "a")
				oldUser, oldSession, err := f.srv.cfg.AuthRepo.Authenticate(t.Context(), a.session)
				if err != nil {
					t.Fatal(err)
				}
				newUser, newSession, err := f.srv.cfg.AuthRepo.Authenticate(t.Context(), fresh.session)
				if err != nil || oldUser.ID != newUser.ID || oldSession.ID == newSession.ID || oldSession.AccountID != newSession.AccountID {
					t.Fatalf("expected separate sessions for the same member: %v", err)
				}
				f.seed(t, "acme/other", spec, acct)
				claim(t, f, fresh, "acme/other", "71", acct, true)
			}
			claim(t, f, a, repo, id, acct, name != "trivial-claim" && name != "unbound-bearer")
			if name == "trivial-claim" {
				f.seed(t, "acme/positive", spec, acct)
				if got, _, err := f.srv.readRepoRule(t.Context(), repo); err != nil || !reflect.DeepEqual(got, workflow) {
					t.Errorf("second seed changed rule for %s: %s, %v", repo, got, err)
				}
				if _, _, err := f.srv.readRepoRule(t.Context(), "acme/unseeded"); !errors.Is(err, errRepoRuleMissing) {
					t.Errorf("unseeded rule: got %v, want errRepoRuleMissing", err)
				}
				claim(t, f, a, "acme/positive", "71", acct, true)
			}
		})
	}
	for _, tc := range []struct {
		name, verb, extra string
		status            int
		code              string
	}{
		{"unknown-identity", "claim", `,"verified_forge_identity":{"provider":"github","host":"github.com","user_id":"71"}`, 400, "validation_failed"},
		{"unknown-time", "claim", `,"seat_precommit_at":"2026-12-01T02:03:04Z"`, 400, "validation_failed"},
		{"adr-ratify", "claim", "", 403, "insufficient_scope"},
		{"anonymous-get", "get", "", 401, "authentication_required"},
		{"anonymous-post", "claim", "", 401, "authentication_required"},
		{"rejected-predicate", "claim", "", 403, "captain_predicate_rejected"},
		{"missing-rule", "claim", "", 422, "captain_predicate_undeterminable"},
		{"bearer-under-permission", "claim", "", 422, "captain_predicate_undeterminable"},
		{"unbound-bearer-under-permission", "claim", "", 422, "captain_predicate_undeterminable"},
		{"login-reuse-at-permission", "claim", "", 422, "captain_predicate_undeterminable"},
		{"delegated", "claim", `,"delegated":true`, 403, "captain_agent_identity_refused"},
		{"wrong-successor", "accept", "", 403, "captain_offer_successor_mismatch"},
		{"duplicate-claim", "claim", "", 409, "captain_exists"},
		{"csrf", "claim", "", 403, "csrf_required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCaptainHTTP(t)
			workflow, acct := spec, &f.account
			switch tc.name {
			case "missing-rule":
				workflow = nil
			case "unbound-bearer-under-permission":
				acct = nil
			}
			f.seed(t, repo, workflow, acct)
			var c captainClient
			switch tc.name {
			case "anonymous-get", "anonymous-post":
			case "adr-ratify":
				c = f.bearer(t, "ratify")
			case "bearer-under-permission":
				c = f.bearer(t, "alice")
			case "unbound-bearer-under-permission":
				c = f.bearer(t, "unbound")
			default:
				c = f.login(t, "a")
			}
			switch tc.name {
			case "csrf":
				c.csrf = ""
			case "rejected-predicate":
				f.permissions.byID[71] = identity.PermissionRead
			case "login-reuse-at-permission":
				f.permissions.holderID = 93
				f.permissions.byID[93] = identity.PermissionWrite
			case "duplicate-claim", "wrong-successor":
				claim(t, f, c, repo, "71", &f.account, true)
				if tc.name == "wrong-successor" {
					f.success(t, c, repo, "offer", "71", &f.account)
				}
			}
			reader := c
			if acct != nil {
				reader = f.bearer(t, "alice")
			}
			env := f.refuse(t, c, reader, tc.verb, repo, tc.extra, tc.status, tc.code)
			if basis := map[string]string{
				"missing-rule":                    repoRuleMissing,
				"bearer-under-permission":         repoRuleIdentityUnproven,
				"unbound-bearer-under-permission": repoRuleIdentityUnproven,
				"login-reuse-at-permission":       repoRuleIdentityMismatch,
			}[tc.name]; basis != "" && env.Error.Details["predicate_basis"] != basis {
				t.Errorf("predicate_basis = %v, want %s", env.Error.Details["predicate_basis"], basis)
			}
			if p := f.permissions; tc.name == "login-reuse-at-permission" &&
				(p.permCalls != 1 || p.repo != repo || p.subject != "github:alice" || p.checkedID != 93) {
				t.Errorf("permission lookup = %+v, want one of github:alice held by 93", p)
			}
		})
	}
}
