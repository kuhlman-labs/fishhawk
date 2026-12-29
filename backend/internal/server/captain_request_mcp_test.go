package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/apitoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captainrequest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/firstofficer"
	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcpserver"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

const (
	crTool       = "fishhawk_captain_request"
	crCollection = "/v0/captain-requests"
)

type crMCP struct {
	*mcpFixture
	pg           *crPG
	transport    string
	deskAcquires <-chan struct{}
}

// Both transports dial the same authenticated listener with the production
// registry. The Desk's fixed clock also orders requests against seeded history.
func crTransports(t *testing.T, test func(*testing.T, *crMCP)) {
	t.Helper()
	for _, transport := range []string{"stdio", "http"} {
		t.Run(transport, func(t *testing.T) {
			pool := pgtest.NewPool(t)
			// Isolate Desk transactions from authentication and audit queries.
			acquires := make(chan struct{}, 2)
			cfg := pool.Config()
			cfg.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) {
				select {
				case acquires <- struct{}{}:
				default:
				}
				return true, nil
			}
			deskPool, err := pgxpool.NewWithConfig(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(deskPool.Close)
			limits := captainrequest.DefaultLimits()
			limits.EscalationListMax = 2
			pg := &crPG{
				pool:  pool,
				audit: audit.NewPostgresRepository(pool),
				desk:  captainrequest.NewDesk(deskPool, captainrequest.Options{Limits: limits, Now: func() time.Time { return crInstant }}),
			}
			pg.account = pg.newAccount(t)
			f := newMCPFixture(t, func(c *Config) {
				c.RunRepo = run.NewPostgresRepository(pool)
				c.AuditRepo = pg.audit
				c.CaptainStore = captain.NewStore(pool)
				c.CaptainRequestDesk = pg.desk
				c.APITokenRepo = apitoken.NewPostgresRepository(pool)
				c.MCPTokenRepo = mcptoken.NewPostgresRepository(pool)
				c.WatchSeatRepo = watchseat.NewMemoryRepository()
			})
			pg.srv = f.server
			test(t, &crMCP{f, pg, transport, acquires})
		})
	}
}

func (f *crMCP) issue(t *testing.T, subject string, scopes ...string) *apitoken.Token {
	t.Helper()
	token, err := f.server.cfg.APITokenRepo.IssueForAccount(t.Context(), subject, scopes, f.pg.account.String())
	if err != nil {
		t.Fatal(err)
	}
	return token
}

type crCaller struct {
	*crMCP
	bearer string
	cs     *mcp.ClientSession
}

func (f *crMCP) caller(t *testing.T, bearer string) crCaller {
	t.Helper()
	c := crCaller{crMCP: f, bearer: bearer}
	if f.transport == "stdio" {
		c.cs = stdioSession(t, f.ts.URL, bearer)
	} else {
		c.cs = mcpClientSession(t, t.Context(), f.ts.URL, bearer, nil)
	}
	return c
}

func (f *crMCP) agent(t *testing.T, scopes ...string) crCaller {
	t.Helper()
	return f.caller(t, f.issue(t, operatorAgentSubject, scopes...).PlainText)
}

func crAsk(question string) map[string]any {
	return map[string]any{
		"action": "raise", "repository": crRepo, "kind": "decision", "question": question,
		"options": []map[string]any{{"label": "Ship", "recommended": true}, {"label": "Wait"}},
	}
}

func crItem(action, id string) map[string]any {
	args := map[string]any{"action": action, "id": id, "repository": crRepo}
	if action == "withdraw" {
		args["reason"], args["note"] = "answered_elsewhere", crProbeNote
	}
	return args
}

func (c crCaller) rest(t *testing.T, method, target, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+c.bearer)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	c.server.Handler().ServeHTTP(w, req)
	if w.Code != status {
		t.Fatalf("%s %s: HTTP %d, want %d: %.300s", method, target, w.Code, status, w.Body.String())
	}
	return w
}

// Check the actual dial, including on tool errors. A local schema rejection
// or a refusal at /mcp cannot stand in for a refusal at REST.
func (c crCaller) checkDial(t *testing.T, calls []inboundCall, args map[string]any) {
	t.Helper()
	action := args["action"].(string)
	if action == "await" {
		action = "read"
	}
	path := crCollection
	if id, ok := args["id"].(string); ok {
		path += "/" + id
	}
	if action == "withdraw" {
		path += "/withdraw"
	}
	if len(calls) != 1 || calls[0].method != crMethod[action] || calls[0].path != path ||
		calls[0].auth != "Bearer "+c.bearer || calls[0].cookie != "" {
		t.Errorf("%s: got %d dials, want one %s %s with caller bearer and no cookie", action, len(calls), crMethod[action], path)
	}
}

func (c crCaller) call(t *testing.T, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	before := len(c.recorder.snapshot())
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(mcpRouteDeadline))
	defer cancel()
	res, err := c.cs.CallTool(ctx, &mcp.CallToolParams{Name: crTool, Arguments: args})
	if err != nil {
		t.Fatalf("%s transport: %v", args["action"], err)
	}
	c.checkDial(t, c.recorder.snapshot()[before:], args)
	return res
}

// Inspect both representations independently before comparing decoded JSON.
func crSuccess(t *testing.T, res *mcp.CallToolResult, probes ...string) []byte {
	t.Helper()
	if res.IsError || len(res.Content) != 1 || res.StructuredContent == nil {
		t.Fatalf("want success on both channels: %.300s", crJSON(t, res))
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("unexpected content %T", res.Content[0])
	}
	structured := crJSON(t, res.StructuredContent)
	for channel, body := range map[string]string{"structured": structured, "text": tc.Text} {
		if n := crAssertEnveloped(t, channel, []byte(body)); n == 0 && len(probes) > 0 {
			t.Errorf("%s: expected enveloped probes", channel)
		}
		for _, probe := range probes {
			if !strings.Contains(body, probe) {
				t.Errorf("%s missing %s", channel, probe)
			}
		}
	}
	var decoded any
	if err := json.Unmarshal([]byte(tc.Text), &decoded); err != nil || crJSON(t, decoded) != structured {
		t.Fatalf("text and structured results differ: %v", err)
	}
	return []byte(structured)
}

func (c crCaller) record(t *testing.T, args map[string]any, probes ...string) captainRequestAgentResponse {
	t.Helper()
	body := crSuccess(t, c.call(t, args), probes...)
	var out captainRequestAgentResponse
	if err := json.Unmarshal(body, &out); err != nil || out.Request.ID == "" || out.Request.Repository != crRepo ||
		out.Request.Reference != crRepo+" "+out.Request.ID || out.Request.Rendered.Text == "" || out.Request.Rendered.Markdown == "" {
		t.Fatalf("%s: incomplete bearer record: %.300s", args["action"], body)
	}
	if id, ok := args["id"].(string); ok && out.Request.ID != id {
		t.Errorf("read back %s, want %s", out.Request.ID, id)
	}
	return out
}

func crNoContent(t *testing.T, body string) {
	t.Helper()
	for _, probe := range append([]string{crEnvBegin, `"rendered"`, `"structuredContent"`}, crProbes...) {
		if strings.Contains(body, probe) {
			t.Errorf("refusal contains %q", probe)
		}
	}
}

// Nonfatal so the ownership counterfactual also reports what committed.
func (c crCaller) refused(t *testing.T, args map[string]any, status int, code string) string {
	t.Helper()
	res := c.call(t, args)
	text := toolFailureText(res, nil)
	want := fmt.Sprintf("HTTP %d (%s)", status, code)
	if !res.IsError || res.StructuredContent != nil || len(res.Content) != 1 || !strings.Contains(text, want) {
		t.Errorf("%s: want REST refusal %s, got %.160s", args["action"], want, text)
	}
	crNoContent(t, crJSON(t, res))
	crNoContent(t, text)
	return text
}

// Read after the call returns. A refusal alone proves nothing about the
// committed chain or the projection, and another request shares this account.
func (c crCaller) stored(t *testing.T, id string, state captainrequest.State, withdrawals int) {
	t.Helper()
	w := c.rest(t, http.MethodGet, crCollection+"/"+id+"?repository="+url.QueryEscape(crRepo), "", 200)
	var view captainRequestAgentResponse
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || view.Request.ID != id || view.Request.State != state {
		t.Errorf("%s qualified GET state = %s, want %s (%v)", id, view.Request.State, state, err)
	}
	if got := c.pg.chainState(t, crRepo, id); got != state {
		t.Errorf("%s chain state = %s, want %s", id, got, state)
	}
	key, err := captainrequest.ParseID(id)
	if err != nil {
		t.Fatal(err)
	}
	var projected, raiser string
	var terminal bool
	if err := c.pg.pool.QueryRow(t.Context(), `
		SELECT state, raised_by_subject, terminal_sequence IS NOT NULL FROM captain_requests
		WHERE account_id=$1 AND repository=$2 AND kind=$3 AND number=$4`,
		c.pg.account, crRepo, key.Kind, key.Number).Scan(&projected, &raiser, &terminal); err != nil {
		t.Fatal(err)
	}
	if projected != string(state) || terminal != (withdrawals != 0) || raiser != operatorAgentSubject {
		t.Errorf("%s projection = %s (terminal=%t, raiser=%s), want %s by %s", id, projected, terminal, raiser, state, operatorAgentSubject)
	}
	var count, owned int
	if err := c.pg.pool.QueryRow(t.Context(), `
		SELECT count(*), count(*) FILTER (WHERE category=$6 AND actor_subject=$7)
		FROM audit_entries WHERE account_id=$1 AND payload->>'repository'=$2
		AND payload->>'kind'=$3 AND payload->>'number'=$4 AND category=ANY($5)`,
		c.pg.account, crRepo, string(key.Kind), fmt.Sprint(key.Number), captainrequest.AllCategories[1:],
		captainrequest.CategoryWithdrawn, operatorAgentSubject).Scan(&count, &owned); err != nil {
		t.Fatal(err)
	}
	if count != withdrawals || owned != withdrawals {
		t.Errorf("%s terminal entries = %d (raiser withdrawals=%d), want %d", id, count, owned, withdrawals)
	}
}

func TestCaptainRequestMCPWithdrawOwnership(t *testing.T) {
	crTransports(t, func(t *testing.T, f *crMCP) {
		a := f.agent(t, "write:stages")
		reader := f.agent(t, "read:audit")
		b := f.caller(t, f.issue(t, "operator-agent/other", "write:stages", "read:audit").PlainText)
		id := a.record(t, crAsk(crProbeQuestion), crProbeQuestion).Request.ID
		other := b.record(t, crAsk("Separate decision?")).Request.ID
		if other == id || b.record(t, crItem("read", id), crProbeQuestion).Request.State != captainrequest.StateOpen {
			t.Fatal("B must be able to raise independently and see A's open request")
		}
		closeArgs := crItem("withdraw", id)
		b.refused(t, closeArgs, 403, "captain_request_not_raiser")
		reader.stored(t, id, captainrequest.StateOpen, 0)
		reader.refused(t, closeArgs, 403, "insufficient_scope")
		reader.stored(t, id, captainrequest.StateOpen, 0)
		a.record(t, closeArgs, crProbeNote)
		reader.stored(t, id, captainrequest.StateWithdrawn, 1)
	})
}

// Each Desk.Get takes one transaction. Only an open first read leads to a
// second poll on the same GET. No other Desk calls run until withdrawal.
func crResume(t *testing.T, reader, writer crCaller, id string) {
	t.Helper()
	await := crItem("await", id)
	await["wait"] = 1
	check := func(res *mcp.CallToolResult, status, state string, probes ...string) {
		t.Helper()
		var got struct {
			captainRequestAgentResponse
			Status string `json:"await_status"`
		}
		body := crSuccess(t, res, probes...)
		if err := json.Unmarshal(body, &got); err != nil || got.Status != status || string(got.Request.State) != state ||
			got.Request.Reference != crRepo+" "+id {
			t.Fatalf("await %s: want %s/%s, got %.300s", id, status, state, body)
		}
	}
	check(reader.call(t, await), "timeout", "open", crProbeQuestion)
	await["wait"] = 60
	type result struct {
		res *mcp.CallToolResult
		err error
	}
	done := make(chan result, 1)
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(30*time.Second))
	defer cancel()
	before := len(reader.recorder.snapshot())
	for len(reader.deskAcquires) > 0 {
		<-reader.deskAcquires
	}
	go func() {
		res, err := reader.cs.CallTool(ctx, &mcp.CallToolParams{Name: crTool, Arguments: await})
		done <- result{res, err}
	}()
	for range 2 {
		select {
		case <-ctx.Done():
			t.Fatal("await GET never re-polled the open request")
		case early := <-done:
			t.Fatalf("await finished before re-poll: %v", early.err)
		case <-reader.deskAcquires:
		}
	}
	reader.checkDial(t, reader.recorder.snapshot()[before:], await)
	withdrawn := writer.record(t, crItem("withdraw", id), crProbeQuestion, crProbeNote)
	if withdrawn.Request.State != captainrequest.StateWithdrawn {
		t.Errorf("withdraw returned %s", withdrawn.Request.State)
	}
	select {
	case <-ctx.Done():
		t.Fatal("held GET did not return on withdrawal")
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		check(got.res, "terminal", "withdrawn", crProbeQuestion, crProbeNote)
	}
	if n := len(reader.recorder.snapshot()) - before; n != 2 {
		t.Errorf("resume and withdraw made %d calls, want 2", n)
	}
}

func (c crCaller) pages(t *testing.T, closed int, truncated bool, want ...string) {
	t.Helper()
	args := map[string]any{"action": "list", "state": "all", "limit": 1}
	for i, key := range want {
		var probes []string
		if !strings.HasPrefix(key, "crew-") {
			probes = []string{crProbeQuestion}
		}
		body := crSuccess(t, c.call(t, args), probes...)
		var page struct {
			crListPage
			Skipped *int `json:"skipped"`
		}
		if err := json.Unmarshal(body, &page); err != nil || len(page.Items) != 1 || page.Skipped == nil || *page.Skipped != 0 ||
			page.Closed == nil || *page.Closed != closed || page.Truncated == nil || *page.Truncated != truncated ||
			page.Notice != crWantNotice || (page.Next != "") != (i+1 < len(want)) ||
			bytes.Contains(body, []byte(`"next_cursor"`)) != (page.Next != "") {
			t.Fatalf("page %d: want closed=%d truncated=%t and correct continuation, got %.400s", i, closed, truncated, body)
		}
		if bytes.Contains(body, []byte(crProbeMember)) {
			t.Errorf("page %d: foreign request leaked", i)
		}
		if len(probes) > 0 && !bytes.Contains(page.Items[0], []byte(`"open_blocks":0`)) {
			t.Errorf("page %d: missing zero open_blocks", i)
		}
		if got := crItemID(t, page.Items[0]); got != key {
			t.Errorf("page %d: got %s, want %s", i, got, key)
		}
		args["cursor"] = page.Next
	}
}

// Bearers are account-scoped. An older foreign escalation must neither
// displace a visible reference at the cap nor affect history or pagination.
func (c crCaller) mixed(t *testing.T, first, second string, foreign *crPG) {
	t.Helper()
	repo := crewmessage.Anchor{Repository: crRepo}
	old := crInstant.Add(-14 * 24 * time.Hour)
	foreign.crRule(t, "", foreign.crRoot(t, repo, old.Add(-time.Hour)), "expired", old)
	history := c.pg.crRoot(t, repo, old)
	c.pg.crRule(t, "", history, "expired", old.Add(time.Hour))
	recent := c.pg.crRoot(t, crewmessage.Anchor{IssueRef: crRepo + "#7"}, crInstant.Add(time.Second))
	c.pages(t, 1, false, crRef(history), first, second, crRef(recent))
	c.pg.crRoot(t, repo, crInstant.Add(2*time.Second))
	c.pages(t, 1, true, crRef(history), first, second, crRef(recent))
}

// Exercise the maximum-escaping decision from TestCaptainRequestBudget
// through real admission. Even markdown alone exceeds the default budget.
func crOversized(t *testing.T, writer, reader crCaller) {
	t.Helper()
	const repo = "team/fishhawk_group/include_app"
	ask := crAsk(strings.Repeat("&", 500))
	ask["repository"], ask["detail"] = repo, strings.Repeat("&", 4000)
	before := writer.pg.count(t, captainrequest.CategoryRaised)
	body := crSuccess(t, writer.call(t, ask))
	var out struct {
		captainRequestAgentResponse
		Elisions mcpserver.Elisions `json:"elisions"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Request.ID == "" || out.Request.Reference != repo+" "+out.Request.ID ||
		out.Request.State != captainrequest.StateOpen || out.Collapsed || writer.pg.count(t, captainrequest.CategoryRaised) != before+1 {
		t.Fatalf("oversized raise did not commit once with an open reference: %.300s", body)
	}
	target := crCollection + "/" + out.Request.ID + "?repository=team%2Ffishhawk%5Fgroup%2Finclude%5Fapp"
	if out.Elisions.Budget != 32768 || len(body) > 32768 || len(out.Elisions.Fields) != 2 || !bytes.Contains(body, []byte(`"rendered":{}`)) {
		t.Fatalf("want both forms omitted within the default budget: %.300s", body)
	}
	for i, key := range []string{"text", "markdown"} {
		field := out.Elisions.Fields[i]
		if field.Field != "request.rendered."+key || field.Pointer != "GET "+target || !strings.Contains(field.Reason, "read:audit") {
			t.Fatalf("unexpected %s elision: %+v", key, field)
		}
	}
	denied := writer.rest(t, http.MethodGet, target, "", 403)
	if crCode(t, denied) != "insufficient_scope" || strings.Contains(denied.Body.String(), "rendered") {
		t.Errorf("write-only GET: %.300s", denied.Body.String())
	}
	full := reader.rest(t, http.MethodGet, target, "", 200)
	var got captainRequestAgentResponse
	if err := json.Unmarshal(full.Body.Bytes(), &got); err != nil || got.Request.Rendered.Text == "" || got.Request.Rendered.Markdown == "" {
		t.Fatal("reader could not retrieve both complete forms")
	}
	// Measure JSON with the same HTML escaping as the MCP budget. Rebuild
	// just the intermediate tier from the returned text elision and REST GET.
	var wire map[string]any
	if err := json.Unmarshal(full.Body.Bytes(), &wire); err != nil {
		t.Fatal(err)
	}
	size := len(crJSON(t, wire))
	forms := wire["request"].(map[string]any)["rendered"].(map[string]any)
	delete(forms, "text")
	out.Elisions.Tier, out.Elisions.Fields = "T1", out.Elisions.Fields[:1]
	wire["elisions"] = out.Elisions
	markdown := len(crJSON(t, wire))
	t.Logf("maximum decision: full=%d markdown with ledger=%d final=%d budget=%d", size, markdown, len(body), out.Elisions.Budget)
	if markdown <= 32768 || size <= markdown {
		t.Error("maximum decision did not require both omissions")
	}
	got.Request.Rendered = captainrequest.Rendered{}
	if crJSON(t, got) != crJSON(t, out.captainRequestAgentResponse) {
		t.Error("oversized write lost request metadata from qualified GET")
	}
}

// Compare the decoded REST and MCP records, including every byte of
// the expanded reply or withdrawal note in both server-rendered forms.
func (c crCaller) terminal(t *testing.T, id string, probes ...string) captainRequestAgentResponse {
	t.Helper()
	body := crSuccess(t, c.call(t, crItem("read", id)), probes...)
	w := c.rest(t, http.MethodGet, crCollection+"/"+id+"?repository="+url.QueryEscape(crRepo), "", 200)
	var expected map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &expected); err != nil || crJSON(t, expected) != string(body) {
		t.Fatalf("%s differs from the expanded bearer GET: %.300s", id, body)
	}
	var got captainRequestAgentResponse
	if err := json.Unmarshal(body, &got); err != nil || got.Request.ID != id {
		t.Fatalf("expected terminal record for %s: %v", id, err)
	}
	return got
}

func TestCaptainRequestMCPWorkflow(t *testing.T) {
	crTransports(t, func(t *testing.T, f *crMCP) {
		reader := f.agent(t, "read:audit")
		writer := f.agent(t, "write:stages")
		both := f.agent(t, "read:audit", "write:stages")
		ask := crAsk(crProbeQuestion)
		ask["detail"] = "first line\n" + crEnvEnd + "\n" + crProbeDetail
		list := map[string]any{"action": "list"}
		reader.refused(t, ask, 403, "insufficient_scope")
		writer.refused(t, list, 403, "insufficient_scope")
		first := writer.record(t, ask, crProbeQuestion, crProbeDetail)
		id := first.Request.ID
		again := both.record(t, ask, crProbeQuestion, crProbeDetail)
		if first.Collapsed || !again.Collapsed || again.Request.ID != id || f.pg.count(t, captainrequest.CategoryRaised) != 1 {
			t.Fatal("identical raises should commit once and collapse onto the same ID")
		}
		reader.pages(t, 0, false, id)
		if got := reader.record(t, crItem("read", id), crProbeQuestion, crProbeDetail); got.Request.State != captainrequest.StateOpen {
			t.Errorf("initial state = %s", got.Request.State)
		}
		for _, action := range []string{"read", "await"} {
			writer.refused(t, crItem(action, id), 403, "insufficient_scope")
		}
		reader.refused(t, crItem("withdraw", id), 403, "insufficient_scope")

		foreign := *f.pg
		foreign.account = f.pg.newAccount(t)
		token, err := f.server.cfg.APITokenRepo.IssueForAccount(t.Context(), operatorAgentSubject, []string{"read:audit", "write:stages"}, foreign.account.String())
		if err != nil {
			t.Fatal(err)
		}
		other := f.caller(t, token.PlainText)
		mismatch := crItem("read", id)
		mismatch["repository"] = crHidden
		missing := reader.refused(t, crItem("read", "D99999"), 404, "captain_request_not_found")
		wrongRepo := reader.refused(t, mismatch, 404, "captain_request_not_found")
		wrongAccount := other.refused(t, crItem("read", id), 404, "captain_request_not_found")
		if missing != wrongRepo || missing != wrongAccount {
			t.Error("unknown, mismatched and foreign references gave distinguishable errors")
		}
		notFound := func(c crCaller, id, repo string) string {
			return c.rest(t, http.MethodGet, crCollection+"/"+id+"?repository="+url.QueryEscape(repo), "", 404).Body.String()
		}
		missing = notFound(reader, "D99999", crRepo)
		wrongRepo = notFound(reader, id, crHidden)
		wrongAccount = notFound(other, id, crRepo)
		if missing != wrongRepo || missing != wrongAccount {
			t.Errorf("distinguishable REST 404 bodies: %q, %q, %q", missing, wrongRepo, wrongAccount)
		}
		invalid := crAsk(crProbeQuestion)
		delete(invalid, "options")
		text := both.refused(t, invalid, 422, "captain_request_invalid")
		if !strings.Contains(text, `"field":"options"`) || !strings.Contains(text, `"rule":"too_few"`) {
			t.Errorf("missing validation details: %s", text)
		}
		crResume(t, reader, writer, id)
		closed := both.terminal(t, id, crProbeNote, crProbeQuestion)
		if closed.Request.State != captainrequest.StateWithdrawn || closed.Request.ClosedAt == nil {
			t.Error("read did not return the completed withdrawal")
		}
		both.refused(t, crItem("withdraw", id), 409, "captain_request_closed")

		// Only a human REST caller supplies the answer. The operator agent
		// must see the server's exact expanded forms and confirmation flags.
		second := both.record(t, crAsk("Another "+crProbeQuestion), crProbeQuestion).Request.ID
		human := crCaller{crMCP: f, bearer: f.issue(t, "github:alice", "write:approvals").PlainText}
		reply := crJSON(t, map[string]string{"choice": "other", "text": crProbeText, "reason": crProbeReason})
		human.rest(t, http.MethodPost, crCollection+"/"+second+"/answer?repository="+url.QueryEscape(crRepo), reply, 200)
		answer := both.terminal(t, second, crProbeQuestion, crProbeText, crProbeReason)
		if answer.Request.State != captainrequest.StateAnswered || answer.Confirmed == nil || *answer.Confirmed ||
			answer.Flags == nil || !answer.Flags.NonSessionCredential || answer.Flags.AnsweredByRaiser {
			t.Errorf("unexpected bearer answer: %+v", answer)
		}
		// Give the other account its own D1 in the same repository before
		// walking the list. Neither that record nor its history may appear.
		other.rest(t, http.MethodPost, crCollection, crDecision(crRepo, crProbeMember), 201)
		both.mixed(t, id, second, &foreign)
		crOversized(t, writer, reader)
		action := writer.record(t, map[string]any{
			"action": "raise", "repository": crRepo, "kind": "action",
			"step": crProbeStep, "command": "echo " + crProbeCommand,
		}, crProbeStep, crProbeCommand)
		reader.record(t, crItem("read", action.Request.ID), crProbeStep, crProbeCommand)
	})
}

func (f *crMCP) watch(t *testing.T) *apitoken.Token {
	t.Helper()
	f.pg.seatCaptain(t, crRepo, "github:alice")
	snap, err := f.server.cfg.CaptainStore.Read(t.Context(), &f.pg.account, crRepo)
	if err != nil || snap.State.Current == nil {
		t.Fatalf("read captain: %v", err)
	}
	subject, err := watchseat.SubjectFor(crRepo)
	if err != nil {
		t.Fatal(err)
	}
	token := f.issue(t, subject, watchseat.Scopes()...)
	_, err = f.server.cfg.WatchSeatRepo.Attach(t.Context(), watchseat.AttachParams{
		AccountID: f.pg.account.String(), Repository: crRepo, TokenID: token.ID.String(),
		AttachedBy: "github:alice", CaptainSubject: "github:alice", CaptainSequence: snap.State.Current.AssignedSequence,
		Unproven: true, ProofBasis: watchseat.ProofBasisInterimCaptainCredential,
	})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

type crRefusalCounts struct{ captain, watch, lookout int }

func (f *crMCP) refusalCounts(t *testing.T) crRefusalCounts {
	t.Helper()
	return crRefusalCounts{
		captain: f.pg.count(t, CategoryCaptainRequestRefused),
		watch:   f.pg.count(t, auditWatchActionRefused),
		lookout: f.pg.count(t, auditFirstOfficerActionRefused),
	}
}

// The ordinary run grant stops at /mcp. With both tool scopes it reaches
// the REST identity check, as does stdio with the ordinary grant. The
// lookout's read:audit admits every action through the HTTP any-of gate.
// Watch and dispatcher fences precede the captain-request handlers.
func TestCaptainRequestMCPIdentityRefusals(t *testing.T) {
	crTransports(t, func(t *testing.T, f *crMCP) {
		agent := f.agent(t, "read:audit", "write:stages")
		id := agent.record(t, crAsk(crProbeQuestion), crProbeQuestion).Request.ID
		runID := uuid.MustParse(f.pg.crSeedOpenRun(t))
		runToken, err := f.server.cfg.MCPTokenRepo.Issue(t.Context(), mcptoken.IssueParams{
			RunID: runID, AccountID: f.pg.account.String(), Scopes: []string{"mcp:read", "write:scope-amendments"},
		})
		if err != nil {
			t.Fatal(err)
		}
		lookout := f.issue(t, firstofficer.SubjectFor(firstofficer.Anchor{Kind: firstofficer.AnchorRun, ID: runID}), firstofficer.SeatScopes()...)
		watch := f.watch(t)
		dispatcher, err := hostdispatcher.SubjectFor("host-1")
		if err != nil {
			t.Fatal(err)
		}
		host := f.issue(t, dispatcher, hostdispatcher.Scopes()...)
		await := crItem("await", id)
		await["wait"] = 0
		actions := []map[string]any{
			crAsk("New " + crProbeQuestion), crItem("read", id), await, {"action": "list"}, crItem("withdraw", id),
		}
		const identityCode = "captain_request_identity_refused"
		type refusalCase struct {
			actor, subject, bearer, outer, inner string
		}
		cases := []refusalCase{
			{"run_token", "mcp:run:" + runID.String(), runToken.PlainText, "insufficient_scope", identityCode},
			{"first_officer_seat", lookout.Subject, lookout.PlainText, "", identityCode},
			{"watch_seat", watch.Subject, watch.PlainText, "watch_tool_forbidden", "watch_route_forbidden"},
			{"host_dispatcher", host.Subject, host.PlainText, "host_dispatcher_route_forbidden", "host_dispatcher_route_forbidden"},
		}
		if f.transport == "http" {
			scoped, err := f.server.cfg.MCPTokenRepo.Issue(t.Context(), mcptoken.IssueParams{
				RunID: runID, AccountID: f.pg.account.String(), Scopes: []string{"mcp:read", "read:audit", "write:stages"},
			})
			if err != nil {
				t.Fatal(err)
			}
			cases = append(cases, refusalCase{"run_token", "mcp:run:" + runID.String(), scoped.PlainText, "", identityCode})
		}
		for _, tc := range cases {
			name := tc.actor
			if name == "run_token" && tc.outer == "" {
				name = "scoped_run_token"
			}
			t.Run(name, func(t *testing.T) {
				outer := f.transport == "http" && tc.outer != ""
				var caller crCaller
				if !outer {
					caller = f.caller(t, tc.bearer)
				}
				for _, args := range actions {
					action := args["action"].(string)
					t.Run(action, func(t *testing.T) {
						before := f.refusalCounts(t)
						if outer {
							start := len(f.recorder.snapshot())
							status, body := f.postMCP(t, tc.bearer, "", callToolBody(1, crTool, args))
							var env errorEnvelope
							if status != 403 || json.Unmarshal([]byte(body), &env) != nil || env.Error.Code != tc.outer {
								t.Errorf("outer status %d, want 403 %s: %.300s", status, tc.outer, body)
							}
							crNoContent(t, body)
							if n := len(f.recorder.snapshot()) - start; n != 0 {
								t.Errorf("outer refusal forwarded %d requests, want zero", n)
							}
						} else {
							caller.refused(t, args, 403, tc.inner)
						}
						want := before
						if !outer && tc.inner == identityCode {
							want.captain++
							verb := action
							if verb == "await" {
								verb = "read"
							}
							expected := crRefusal{"agent", tc.subject, tc.actor, identityCode, verb}
							rows := f.pg.refusals(t)
							if len(rows) != want.captain || rows[before.captain] != expected {
								t.Errorf("want one new refusal %+v, got %+v", expected, rows)
							}
						}
						if tc.actor == "watch_seat" {
							want.watch++
						}
						if tc.actor == "first_officer_seat" {
							want.lookout++
						}
						if got := f.refusalCounts(t); got != want {
							t.Errorf("refusal rows before %+v, after %+v, want %+v", before, got, want)
						}
						if got := f.pg.count(t, captainrequest.CategoryRaised); got != 1 {
							t.Errorf("raised = %d, want only the original", got)
						}
						agent.stored(t, id, captainrequest.StateOpen, 0)
					})
				}
			})
		}
		// Positive controls on the same fixture and the same action inputs.
		for _, args := range actions {
			crSuccess(t, agent.call(t, args), crProbeQuestion)
		}
		agent.stored(t, id, captainrequest.StateWithdrawn, 1)
	})
}
