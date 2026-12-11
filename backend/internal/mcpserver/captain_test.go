package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const captainTestRepo = "kuhlman-labs/captain-mcp"

// captainStubBackend answers GET /v0/captain with getBody and every POST
// verb with postStatus/postBody, recording each request line.
type captainStubBackend struct {
	requests   []string
	bodies     []string
	getStatus  int
	getBody    string
	postStatus int
	postBody   string
}

func (b *captainStubBackend) serve(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		b.requests = append(b.requests, r.Method+" "+r.URL.RequestURI())
		b.bodies = append(b.bodies, string(raw))
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			if b.getStatus != 0 {
				w.WriteHeader(b.getStatus)
			}
			_, _ = io.WriteString(w, b.getBody)
			return
		}
		if b.postStatus != 0 {
			w.WriteHeader(b.postStatus)
		}
		_, _ = io.WriteString(w, b.postBody)
	}))
	t.Cleanup(ts.Close)
	return ts
}

const captainReadBody = `{"repo":"` + captainTestRepo + `","captain":{"subject":"github:alice","identity_verified":true,"claim_verified":false,"basis":"claimed","assigned_sequence":2,"assigned_entry_hash":"h2","assigned_at":"2026-09-01T00:00:00Z"},"pending_offer":{"successor":"ops@local","identity_verified":false,"offered_by":"github:alice","offer_entry_hash":"h3","offered_sequence":3,"offered_at":"2026-09-01T00:00:00Z"},"last_captain":null,"history":[],"history_total":3,"skipped_entries":0}`

// TestCaptainTool_ReadRendersFlagsSeparately: the default action GETs
// /v0/captain and the output carries claim_verified and identity_verified as
// separate fields — the one state where they disagree.
func TestCaptainTool_ReadRendersFlagsSeparately(t *testing.T) {
	b := &captainStubBackend{getBody: captainReadBody}
	r := digestResolver(b.serve(t).URL, nil)
	_, out, err := r.captain(context.Background(), nil, CaptainInput{Repo: captainTestRepo})
	if err != nil {
		t.Fatalf("captain read: %v", err)
	}
	if len(b.requests) != 1 || b.requests[0] != "GET /v0/captain?repo=kuhlman-labs%2Fcaptain-mcp" {
		t.Errorf("requests = %v, want one GET /v0/captain", b.requests)
	}
	raw, _ := json.Marshal(out)
	var wire struct {
		Record struct {
			Captain      map[string]any `json:"captain"`
			PendingOffer map[string]any `json:"pending_offer"`
		} `json:"record"`
	}
	_ = json.Unmarshal(raw, &wire)
	if wire.Record.Captain["identity_verified"] != true || wire.Record.Captain["claim_verified"] != false {
		t.Errorf("captain = %v, want identity_verified true and claim_verified false", wire.Record.Captain)
	}
	if wire.Record.PendingOffer["identity_verified"] != false {
		t.Errorf("pending_offer = %v, want identity_verified false", wire.Record.PendingOffer)
	}
	if out.Result != nil || out.Elisions != nil {
		t.Errorf("read output = %+v, want record only, unbounded", out)
	}
}

// TestCaptainTool_VerbPostsAndReturnsEvent: each verb POSTs its route with
// the successor only on offer.
func TestCaptainTool_VerbPostsAndReturnsEvent(t *testing.T) {
	b := &captainStubBackend{postBody: `{"repo":"` + captainTestRepo + `","event":{"sequence":4,"entry_hash":"h4","category":"captain_claimed","at":"2026-09-01T00:00:00Z","payload":{"claim_verified":false}},"captain":null,"pending_offer":null}`}
	r := digestResolver(b.serve(t).URL, nil)
	for _, in := range []CaptainInput{
		{Repo: captainTestRepo, Action: "offer", Successor: "github:bob"},
		{Repo: captainTestRepo, Action: "withdraw"},
		{Repo: captainTestRepo, Action: "accept"},
		{Repo: captainTestRepo, Action: "relinquish"},
		{Repo: captainTestRepo, Action: "claim"},
	} {
		_, out, err := r.captain(context.Background(), nil, in)
		if err != nil {
			t.Fatalf("%s: %v", in.Action, err)
		}
		if out.Result == nil || out.Result.Event.Sequence != 4 || out.Record != nil {
			t.Errorf("%s output = %+v, want the verb result", in.Action, out)
		}
	}
	want := []string{"POST /v0/captain/offer", "POST /v0/captain/withdraw", "POST /v0/captain/accept", "POST /v0/captain/relinquish", "POST /v0/captain/claim"}
	for i, w := range want {
		if b.requests[i] != w {
			t.Errorf("request %d = %s, want %s", i, b.requests[i], w)
		}
	}
	if !strings.Contains(b.bodies[0], `"successor":"github:bob"`) || strings.Contains(b.bodies[4], "successor") {
		t.Errorf("bodies = %v, want successor only on offer", b.bodies)
	}
}

// TestCaptainTool_LocalRefusals: an unknown action, a successor on a
// non-offer action, and a missing repo are refused BEFORE any request.
func TestCaptainTool_LocalRefusals(t *testing.T) {
	b := &captainStubBackend{}
	r := digestResolver(b.serve(t).URL, nil)
	for _, in := range []CaptainInput{
		{Repo: captainTestRepo, Action: "seize"},
		{Repo: captainTestRepo, Action: "claim", Successor: "github:bob"},
		{Repo: captainTestRepo, Successor: "github:bob"},
		{},
	} {
		if _, _, err := r.captain(context.Background(), nil, in); err == nil {
			t.Errorf("captain(%+v) = nil error, want a refusal", in)
		}
	}
	if len(b.requests) != 0 {
		t.Errorf("requests = %v, want none (refused locally)", b.requests)
	}
}

// TestCaptainTool_RepoFallsBackToEnv: an omitted repo resolves from
// GITHUB_REPOSITORY.
func TestCaptainTool_RepoFallsBackToEnv(t *testing.T) {
	b := &captainStubBackend{getBody: captainReadBody}
	r := digestResolver(b.serve(t).URL, map[string]string{"GITHUB_REPOSITORY": captainTestRepo})
	if _, _, err := r.captain(context.Background(), nil, CaptainInput{}); err != nil {
		t.Fatalf("captain: %v", err)
	}
	if b.requests[0] != "GET /v0/captain?repo=kuhlman-labs%2Fcaptain-mcp" {
		t.Errorf("request = %s", b.requests[0])
	}
}

// TestCaptainTool_RefusalPassthrough: one backend refusal per status class
// surfaces as the typed *apiError with its code intact.
func TestCaptainTool_RefusalPassthrough(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusBadRequest, "captain_successor_required"},
		{http.StatusForbidden, "captain_agent_identity_refused"},
		{http.StatusConflict, "captain_no_offer"},
		{http.StatusConflict, "captain_partition_mismatch"},
		{http.StatusUnprocessableEntity, "captain_predicate_undeterminable"},
		{http.StatusNotImplemented, "captain_unconfigured"},
		{http.StatusServiceUnavailable, "captain_partition_unavailable"},
	} {
		b := &captainStubBackend{postStatus: tc.status, postBody: `{"error":{"code":"` + tc.code + `","message":"refused"}}`}
		r := digestResolver(b.serve(t).URL, nil)
		_, _, err := r.captain(context.Background(), nil, CaptainInput{Repo: captainTestRepo, Action: "claim"})
		var ae *apiError
		if !errors.As(err, &ae) || ae.StatusCode != tc.status || ae.Code != tc.code {
			t.Errorf("err = %v, want *apiError %d %s", err, tc.status, tc.code)
		}
	}
}

// captainLongHistory renders a GET body with n history entries each carrying
// a long payload.
func captainLongHistory(n int) string {
	var items []string
	for i := 1; i <= n; i++ {
		items = append(items, fmt.Sprintf(`{"sequence":%d,"entry_hash":"%s","category":"captain_handover_offered","at":"2026-09-01T00:00:00Z","payload":{"note":"%s"}}`,
			i, strings.Repeat("a", 64), strings.Repeat("p", 300)))
	}
	return `{"repo":"` + captainTestRepo + `","captain":{"subject":"github:alice","identity_verified":true,"claim_verified":null,"basis":"assigned","assigned_sequence":1,"assigned_entry_hash":"h1","assigned_at":"2026-09-01T00:00:00Z"},"pending_offer":null,"last_captain":null,"history":[` +
		strings.Join(items, ",") + `],"history_total":` + strconv.Itoa(n) + `,"skipped_entries":0}`
}

// TestCaptainTool_BoundsHistoryAtSessionBudget: a history exceeding the
// session budget is trimmed from the OLDEST end, the result fits, the
// elisions block names the dropped count, and the captain survives.
func TestCaptainTool_BoundsHistoryAtSessionBudget(t *testing.T) {
	const budget = mcpConvergenceFloorBytes
	b := &captainStubBackend{getBody: captainLongHistory(50)}
	r := digestResolver(b.serve(t).URL, map[string]string{mcpResponseBudgetEnvVar: strconv.Itoa(budget)})
	_, out, err := r.captain(context.Background(), nil, CaptainInput{Repo: captainTestRepo})
	if err != nil {
		t.Fatalf("captain: %v", err)
	}
	raw, _ := json.Marshal(out)
	if len(raw) > budget {
		t.Errorf("output is %d bytes, want <= %d", len(raw), budget)
	}
	if out.Elisions == nil || len(out.Elisions.Fields) != 1 || out.Elisions.Fields[0].Field != "record.history" {
		t.Fatalf("elisions = %+v, want one record.history entry", out.Elisions)
	}
	h := out.Record.History
	if len(h) == 0 || h[len(h)-1].Sequence != 50 {
		t.Errorf("history kept %d entries ending at %v, want the NEWEST kept", len(h), h)
	}
	if out.Elisions.Fields[0].OmittedCount != 50-len(h) {
		t.Errorf("omitted_count = %d, want %d", out.Elisions.Fields[0].OmittedCount, 50-len(h))
	}
	if out.Record.Captain == nil || out.Record.Captain.Subject != "github:alice" {
		t.Errorf("captain = %+v, want kept", out.Record.Captain)
	}
}

// TestCaptainTool_FloorWhenOneEntryDoesNotFit: a single oversized history
// entry forces the floor — history dropped under an aggregate elision, the
// captain kept with capped strings, and the result within the floor.
func TestCaptainTool_FloorWhenOneEntryDoesNotFit(t *testing.T) {
	huge := `{"repo":"` + captainTestRepo + `","captain":{"subject":"github:` + strings.Repeat("x", 9000) + `","identity_verified":true,"claim_verified":null,"basis":"assigned","assigned_sequence":1,"assigned_entry_hash":"h1","assigned_at":"2026-09-01T00:00:00Z"},"pending_offer":null,"last_captain":null,"history":[{"sequence":1,"entry_hash":"h1","category":"captain_assigned","at":"2026-09-01T00:00:00Z","payload":{"note":"` + strings.Repeat("p", 9000) + `"}}],"history_total":1,"skipped_entries":0}`
	b := &captainStubBackend{getBody: huge}
	r := digestResolver(b.serve(t).URL, map[string]string{mcpResponseBudgetEnvVar: strconv.Itoa(mcpConvergenceFloorBytes)})
	_, out, err := r.captain(context.Background(), nil, CaptainInput{Repo: captainTestRepo})
	if err != nil {
		t.Fatalf("captain: %v", err)
	}
	raw, _ := json.Marshal(out)
	if len(raw) > mcpConvergenceFloorBytes {
		t.Errorf("floor output is %d bytes, want <= %d", len(raw), mcpConvergenceFloorBytes)
	}
	if out.Elisions == nil || out.Elisions.Tier != floorTierName || len(out.Record.History) != 0 {
		t.Errorf("elisions = %+v history = %d, want the floor tier with history dropped", out.Elisions, len(out.Record.History))
	}
	if out.Record.Captain == nil || !strings.HasPrefix(out.Record.Captain.Subject, "github:") {
		t.Errorf("captain = %+v, want kept (capped)", out.Record.Captain)
	}
}

// captainPartitionBody renders a GET body whose partition block carries the
// given strays JSON, with history entries of historyNote bytes each.
func captainPartitionBody(strays string, historyN, historyNote int) string {
	var items []string
	for i := 1; i <= historyN; i++ {
		items = append(items, fmt.Sprintf(`{"sequence":%d,"entry_hash":"h%d","category":"captain_claimed","at":"2026-09-01T00:00:00Z","payload":{"note":"%s"}}`,
			i, i, strings.Repeat("p", historyNote)))
	}
	return `{"repo":"` + captainTestRepo + `","captain":{"subject":"github:kuhlman-labs","identity_verified":true,"claim_verified":true,"basis":"claimed","assigned_sequence":216044,"assigned_entry_hash":"h216044","assigned_at":"2026-12-01T00:00:00Z"},"pending_offer":null,"last_captain":null,"history":[` +
		strings.Join(items, ",") + `],"history_total":` + strconv.Itoa(historyN) + `,"skipped_entries":0,` +
		`"partition":{"record":"untenanted","basis":"installation_unregistered","strays":[` + strays + `]}}`
}

const (
	captainStrayAccount  = "2b0dd787-0000-4000-8000-000000000001"
	captainVisibleStray  = `{"partition":"account","account_id":"` + captainStrayAccount + `","captain":"github:bob","entries":1,"last_sequence":215990,"agrees_with_record":false}`
	captainRedactedStray = `{"partition":"account","captain":null,"entries":4,"last_sequence":215001,"agrees_with_record":null,"redacted":true,"redaction_note":"read with a credential in that account or an operator-scoped token"}`
)

// TestCaptainTool_ReadSurfacesPartitionStrays (#6207): the read output
// carries the backend's partition block verbatim — the repository partition
// the record is keyed by and each stray with its partition, captain and
// agreement — and a C8-redacted stray keeps its counts while its account_id,
// captain and agreement stay withheld (absent / null), never defaulted.
func TestCaptainTool_ReadSurfacesPartitionStrays(t *testing.T) {
	b := &captainStubBackend{getBody: captainPartitionBody(captainVisibleStray+","+captainRedactedStray, 0, 0)}
	r := digestResolver(b.serve(t).URL, nil)
	_, out, err := r.captain(context.Background(), nil, CaptainInput{Repo: captainTestRepo})
	if err != nil {
		t.Fatalf("captain read: %v", err)
	}
	raw, _ := json.Marshal(out)
	var wire struct {
		Record struct {
			Partition struct {
				Record    string           `json:"record"`
				AccountID *string          `json:"account_id"`
				Basis     string           `json:"basis"`
				Strays    []map[string]any `json:"strays"`
			} `json:"partition"`
		} `json:"record"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	p := wire.Record.Partition
	if p.Record != "untenanted" || p.Basis != "installation_unregistered" || p.AccountID != nil {
		t.Errorf("partition = %+v, want record untenanted, basis installation_unregistered, no account_id", p)
	}
	if len(p.Strays) != 2 {
		t.Fatalf("strays = %v, want 2", p.Strays)
	}
	s0 := p.Strays[0]
	if s0["partition"] != "account" || s0["account_id"] != captainStrayAccount || s0["captain"] != "github:bob" ||
		s0["agrees_with_record"] != false || s0["entries"] != float64(1) || s0["last_sequence"] != float64(215990) {
		t.Errorf("strays[0] = %v, want the visible account stray", s0)
	}
	if _, ok := s0["redacted"]; ok {
		t.Errorf("strays[0] = %v, want no redacted key on a readable stray", s0)
	}
	s1 := p.Strays[1]
	if s1["redacted"] != true || s1["redaction_note"] == nil || s1["entries"] != float64(4) || s1["last_sequence"] != float64(215001) {
		t.Errorf("strays[1] = %v, want the redacted stray with its counts", s1)
	}
	if v, ok := s1["captain"]; !ok || v != nil {
		t.Errorf("strays[1].captain = %v (present %v), want an explicit null", v, ok)
	}
	if v, ok := s1["agrees_with_record"]; !ok || v != nil {
		t.Errorf("strays[1].agrees_with_record = %v (present %v), want an explicit null", v, ok)
	}
	if _, ok := s1["account_id"]; ok {
		t.Errorf("strays[1] = %v, want account_id withheld", s1)
	}
	if out.Elisions != nil {
		t.Errorf("elisions = %+v, want an unbounded read", out.Elisions)
	}
}

// TestCaptainTool_ReadWithoutPartitionFromOlderBackend: a backend predating
// #6207 sends no partition block; the output omits it rather than inventing
// an empty one (the mixed-version degrade).
func TestCaptainTool_ReadWithoutPartitionFromOlderBackend(t *testing.T) {
	b := &captainStubBackend{getBody: captainReadBody}
	r := digestResolver(b.serve(t).URL, nil)
	_, out, err := r.captain(context.Background(), nil, CaptainInput{Repo: captainTestRepo})
	if err != nil {
		t.Fatalf("captain read: %v", err)
	}
	raw, _ := json.Marshal(out)
	if out.Record == nil || out.Record.Partition != nil || strings.Contains(string(raw), `"partition"`) {
		t.Errorf("output = %s, want no partition block", raw)
	}
}

// TestCaptainTool_ReadRefusalPassthrough (#6207): the read path's new
// refusals surface as the typed *apiError with their codes.
func TestCaptainTool_ReadRefusalPassthrough(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusForbidden, "account_forbidden"},
		{http.StatusServiceUnavailable, "captain_partition_unavailable"},
	} {
		b := &captainStubBackend{getStatus: tc.status, getBody: `{"error":{"code":"` + tc.code + `","message":"refused"}}`}
		r := digestResolver(b.serve(t).URL, nil)
		_, _, err := r.captain(context.Background(), nil, CaptainInput{Repo: captainTestRepo})
		var ae *apiError
		if !errors.As(err, &ae) || ae.StatusCode != tc.status || ae.Code != tc.code {
			t.Errorf("err = %v, want *apiError %d %s", err, tc.status, tc.code)
		}
	}
}

// captainFloorStrays renders n strays, newest first, each with every string
// field far past floorFieldCap.
func captainFloorStrays(n int) string {
	var out []string
	for i := 0; i < n; i++ {
		out = append(out, fmt.Sprintf(`{"partition":"account","account_id":"%s","captain":"github:%s","entries":%d,"last_sequence":%d,"agrees_with_record":null,"redacted":false,"redaction_note":"%s"}`,
			strings.Repeat("a", 2000), strings.Repeat("c", 2000), i+1, 1000-i, strings.Repeat("n", 2000)))
	}
	return strings.Join(out, ",")
}

// TestCaptainTool_FloorKeepsPartitionStrays (#6207, approval condition C8):
// an oversized history forces the floor, and the floor STILL carries the
// partition block — record and basis, the newest captainFloorStrayCap strays
// with every string capped — and names the exact number of strays dropped in
// a record.partition.strays elision, so no stray vanishes silently. The whole
// result stays within the floor budget even with every stray string oversized.
func TestCaptainTool_FloorKeepsPartitionStrays(t *testing.T) {
	const total = 5
	b := &captainStubBackend{getBody: captainPartitionBody(captainFloorStrays(total), 1, 9000)}
	r := digestResolver(b.serve(t).URL, map[string]string{mcpResponseBudgetEnvVar: strconv.Itoa(mcpConvergenceFloorBytes)})
	_, out, err := r.captain(context.Background(), nil, CaptainInput{Repo: captainTestRepo})
	if err != nil {
		t.Fatalf("captain: %v", err)
	}
	raw, _ := json.Marshal(out)
	if len(raw) > mcpConvergenceFloorBytes {
		t.Errorf("floor output is %d bytes, want <= %d", len(raw), mcpConvergenceFloorBytes)
	}
	if out.Elisions == nil || out.Elisions.Tier != floorTierName {
		t.Fatalf("elisions = %+v, want the floor tier", out.Elisions)
	}
	p := out.Record.Partition
	if p == nil || p.Record != "untenanted" || p.Basis != "installation_unregistered" {
		t.Fatalf("partition = %+v, want the record partition kept at the floor", p)
	}
	if len(p.Strays) != captainFloorStrayCap {
		t.Fatalf("floor strays = %d, want %d", len(p.Strays), captainFloorStrayCap)
	}
	for i, s := range p.Strays {
		if s.LastSequence != int64(1000-i) {
			t.Errorf("strays[%d].last_sequence = %d, want %d (the newest kept, in order)", i, s.LastSequence, 1000-i)
		}
		if s.Captain == nil || !strings.HasPrefix(*s.Captain, "github:") || len(*s.Captain) > floorFieldCap ||
			len(s.AccountID) > floorFieldCap || len(s.RedactionNote) > floorFieldCap {
			t.Errorf("strays[%d] = %+v, want every string capped to %d", i, s, floorFieldCap)
		}
	}
	var strayEntry *ElidedField
	for i, f := range out.Elisions.Fields {
		if f.Field == "record.partition.strays" {
			strayEntry = &out.Elisions.Fields[i]
		}
	}
	if strayEntry == nil || strayEntry.OmittedCount != total-captainFloorStrayCap || strayEntry.Pointer == "" {
		t.Errorf("elisions = %+v, want a record.partition.strays entry with omitted_count %d and a pointer", out.Elisions.Fields, total-captainFloorStrayCap)
	}
	if out.Record.Captain == nil || out.Record.Captain.Subject != "github:kuhlman-labs" {
		t.Errorf("captain = %+v, want kept", out.Record.Captain)
	}
}

// TestCaptainTool_FloorWithinStrayCapNamesNoStrayElision: at the floor with
// no more strays than the cap, every stray is listed and no strays elision is
// claimed (an omitted_count of zero would be a lie about a dropped set).
func TestCaptainTool_FloorWithinStrayCapNamesNoStrayElision(t *testing.T) {
	b := &captainStubBackend{getBody: captainPartitionBody(captainVisibleStray, 1, 9000)}
	r := digestResolver(b.serve(t).URL, map[string]string{mcpResponseBudgetEnvVar: strconv.Itoa(mcpConvergenceFloorBytes)})
	_, out, err := r.captain(context.Background(), nil, CaptainInput{Repo: captainTestRepo})
	if err != nil {
		t.Fatalf("captain: %v", err)
	}
	if out.Elisions == nil || out.Elisions.Tier != floorTierName {
		t.Fatalf("elisions = %+v, want the floor tier", out.Elisions)
	}
	if p := out.Record.Partition; p == nil || len(p.Strays) != 1 || p.Strays[0].AccountID != captainStrayAccount {
		t.Errorf("partition = %+v, want the one stray listed", p)
	}
	for _, f := range out.Elisions.Fields {
		if f.Field == "record.partition.strays" {
			t.Errorf("elisions = %+v, want no strays entry when none was dropped", out.Elisions.Fields)
		}
	}
}

// TestCaptainTool_PartitionPassesSDKOutputSchemaValidation: the go-sdk
// validates the MARSHALLED output against the reflected schema inside the
// handler, so the partition block — a nullable captain, a nullable
// agrees_with_record, the redaction fields — is driven through a real MCP
// session, unbounded and at the floor.
func TestCaptainTool_PartitionPassesSDKOutputSchemaValidation(t *testing.T) {
	for _, row := range []struct {
		name string
		body string
		env  map[string]string
	}{
		{name: "unbounded", body: captainPartitionBody(captainVisibleStray+","+captainRedactedStray, 0, 0)},
		{name: "floor", body: captainPartitionBody(captainFloorStrays(5), 1, 9000), env: map[string]string{mcpResponseBudgetEnvVar: strconv.Itoa(mcpConvergenceFloorBytes)}},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx := context.Background()
			b := &captainStubBackend{getBody: row.body}
			cfg := config{backendURL: b.serve(t).URL, apiToken: "tok-test"}
			srv := buildServer(cfg)
			registerTools(srv, &runResolver{api: newAPIClient(cfg), getenv: envFuncFromMap(row.env)})
			serverTransport, clientTransport := mcp.NewInMemoryTransports()
			serverSession, err := srv.Connect(ctx, serverTransport, nil)
			if err != nil {
				t.Fatalf("server connect: %v", err)
			}
			defer serverSession.Close()
			clientSession, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil).Connect(ctx, clientTransport, nil)
			if err != nil {
				t.Fatalf("client connect: %v", err)
			}
			defer clientSession.Close()
			res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_captain", Arguments: map[string]any{"repo": captainTestRepo}})
			if err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			if res.IsError {
				t.Fatalf("CallTool returned IsError; content: %+v", res.Content)
			}
			structured, err := json.Marshal(res.StructuredContent)
			if err != nil {
				t.Fatalf("marshal structured content: %v", err)
			}
			var out CaptainOutput
			if err := json.Unmarshal(structured, &out); err != nil {
				t.Fatalf("decode %s: %v", structured, err)
			}
			if out.Record == nil || out.Record.Partition == nil || len(out.Record.Partition.Strays) == 0 {
				t.Errorf("structured output = %s, want the partition block with strays", structured)
			}
		})
	}
}
