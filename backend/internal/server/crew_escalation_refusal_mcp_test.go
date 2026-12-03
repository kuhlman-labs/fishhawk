package server

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// The crew-escalation ruling verb's agent refusal (#5927, ADR-081 rule 2)
// across BOTH MCP transports. Each reaches the real handleDecideCrewEscalation:
// stdio (mcpserver.NewServer over the SDK's in-memory transport, dialling the
// fixture listener) and HTTP /mcp (the route's per-request tool server
// re-dialling fishhawkd's own listener). The stores are Postgres-backed so the
// assertions read COMMITTED state: the escalation row, the
// crew_message_disposed count and the crew_escalation_decision_refused count,
// each selected by category.
//
// The positive control on each transport is a human bearer through the SAME
// tool on the SAME transport: it succeeds, the row reads back accepted with a
// user-kind disposition, and no refusal row is added — so a transport that
// never reached the handler cannot pass the refusal arm.

// operatorAgentScopes is the operator-agent default scope set
// (operatorAgentIdentity), which holds write:stages.
var operatorAgentScopes = []string{"read:runs", "read:audit", "write:runs", "write:approvals", "write:stages"}

// crewMCPFixture is newMCPFixture with Postgres-backed run, audit and crew
// mailbox stores, viewed through a crewPG so the committed-state helpers apply.
type crewMCPFixture struct {
	*mcpFixture
	pg *crewPG
}

func newCrewMCPFixture(t *testing.T) *crewMCPFixture {
	t.Helper()
	pool := pgtest.NewPool(t)
	pg := &crewPG{pool: pool, mailbox: crewmessage.NewMailbox(pool, 0), audit: audit.NewPostgresRepository(pool)}
	fx := newMCPFixture(t, func(c *Config) {
		c.RunRepo = run.NewPostgresRepository(pool)
		c.AuditRepo = pg.audit
		c.CrewMailbox = pg.mailbox
	})
	pg.srv = fx.server
	return &crewMCPFixture{mcpFixture: fx, pg: pg}
}

// seedEscalation seeds a review-stage run and an open root escalation sent by
// the run's own run-bound token, returning the run and the escalation sequence.
func (fx *crewMCPFixture) seedEscalation(t *testing.T) (uuid.UUID, int64) {
	t.Helper()
	runID := fx.pg.seedRun(t, run.StageTypeReview)
	esc := fx.pg.send(t, escalationDoc(runAnchor(runID), "MCP-AGENT-RULING"),
		runBound(runID, "mcp:read", scopeWriteMessages))
	return runID, esc.SentSequence
}

func decideArgs(seq int64) map[string]any {
	return map[string]any{"sequence": seq, "decision": "accepted", "reason": "ruling over MCP"}
}

// assertToolRefusedWith checks a tool call failed naming code.
func assertToolRefusedWith(t *testing.T, res *mcp.CallToolResult, err error, code string) {
	t.Helper()
	if err == nil && !res.IsError {
		t.Fatalf("fishhawk_decide_crew_escalation SUCCEEDED; want a tool error naming %s", code)
	}
	if text := toolFailureText(res, err); !strings.Contains(text, code) {
		t.Fatalf("tool failure = %q, want it to name %s", text, code)
	}
}

// assertStillOpen asserts committed state after a refused ruling: the row is
// open, no crew_message_disposed entry exists, and wantRefusals
// crew_escalation_decision_refused rows exist.
func (fx *crewMCPFixture) assertStillOpen(t *testing.T, seq int64, wantRefusals int) {
	t.Helper()
	if st := crewRowState(t, fx.pg, seq); st != crewmessage.StateOpen {
		t.Errorf("escalation state after a refused ruling = %s, want open", st)
	}
	if n := fx.pg.count(t, crewmessage.CategoryDisposed); n != 0 {
		t.Errorf("crew_message_disposed entries = %d after a refused ruling, want 0", n)
	}
	if n := fx.pg.count(t, CategoryCrewEscalationDecisionRefused); n != wantRefusals {
		t.Errorf("crew_escalation_decision_refused entries = %d, want %d", n, wantRefusals)
	}
}

// assertHumanRulingBinds is the transport's positive control: the human
// bearer's ruling through the same tool is admitted, the row reads back
// accepted with a user-kind disposition, and the refusal count is unchanged.
func (fx *crewMCPFixture) assertHumanRulingBinds(t *testing.T, ctx context.Context, cs *mcp.ClientSession, runID uuid.UUID, seq int64, wantRefusals int) {
	t.Helper()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_decide_crew_escalation", Arguments: decideArgs(seq)})
	if err != nil || res.IsError {
		t.Fatalf("positive control: human ruling over MCP failed: %s", toolFailureText(res, err))
	}
	if st := crewRowState(t, fx.pg, seq); st != crewmessage.StateAccepted {
		t.Errorf("escalation state after the human ruling = %s, want accepted", st)
	}
	if kind, subject := fx.pg.runEntryActor(t, runID, crewmessage.CategoryDisposed); kind != audit.ActorUser || subject != "github:alice" {
		t.Errorf("crew_message_disposed actor = %s/%s, want user/github:alice", kind, subject)
	}
	if n := fx.pg.count(t, CategoryCrewEscalationDecisionRefused); n != wantRefusals {
		t.Errorf("crew_escalation_decision_refused entries after the human ruling = %d, want still %d", n, wantRefusals)
	}
}

// TestDecideCrewEscalation_AgentRefusedOverMCPStdio: an operator-agent bearer
// holding write:stages calls fishhawk_decide_crew_escalation through the stdio
// MCP server and gets a tool error naming crew_escalation_requires_human; the
// escalation stays open with one crew_escalation_decision_refused row. A human
// bearer through a stdio session on the same listener then rules and binds.
func TestDecideCrewEscalation_AgentRefusedOverMCPStdio(t *testing.T) {
	fx := newCrewMCPFixture(t)
	runID, seq := fx.seedEscalation(t)
	ctx := context.Background()

	agent := stdioSession(t, fx.ts.URL, fx.issueToken(t, operatorAgentSubject, operatorAgentScopes...))
	res, err := agent.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_decide_crew_escalation", Arguments: decideArgs(seq)})
	assertToolRefusedWith(t, res, err, errCodeCrewEscalationRequiresHuman)
	fx.assertStillOpen(t, seq, 1)

	human := stdioSession(t, fx.ts.URL, fx.issueToken(t, "github:alice", "read:runs", "read:audit", "write:stages"))
	fx.assertHumanRulingBinds(t, ctx, human, runID, seq, 1)
}

// TestDecideCrewEscalation_AgentRefusedOverMCPRoute: the same refusal over
// the HTTP /mcp route. The recorded inner re-dial to the ruling route carried
// the SAME bearer, so the refusal is the handler's agent arm on that
// credential. The human positive control rules through the same route.
//
// The without-scope subtest pins the transport boundary (approval condition
// 1): an operator-agent bearer WITHOUT write:stages is stopped by the route's
// scope check (insufficient_scope) before any handler: the SDK call fails, the
// raw /mcp envelope names insufficient_scope, no inner request is made, the
// escalation stays open, no crew_message_disposed entry exists and no refusal
// row is written — still fail-closed, by the existing check.
func TestDecideCrewEscalation_AgentRefusedOverMCPRoute(t *testing.T) {
	t.Run("agent holding write:stages", func(t *testing.T) {
		fx := newCrewMCPFixture(t)
		runID, seq := fx.seedEscalation(t)
		ctx, cancel := context.WithTimeout(context.Background(), mcpRouteDeadline)
		defer cancel()

		bearer := fx.issueToken(t, operatorAgentSubject, operatorAgentScopes...)
		agent := mcpClientSession(t, ctx, fx.ts.URL, bearer, nil)
		fx.recorder.reset()
		res, err := agent.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_decide_crew_escalation", Arguments: decideArgs(seq)})
		assertToolRefusedWith(t, res, err, errCodeCrewEscalationRequiresHuman)
		fx.assertStillOpen(t, seq, 1)
		path := "/v0/crew-messages/" + strconv.FormatInt(seq, 10) + "/escalation-decision"
		if inner := lastInboundFor(t, fx.recorder.snapshot(), path); inner.auth != "Bearer "+bearer {
			t.Errorf("inner re-dial to the ruling route carried %q, want the outer agent bearer", inner.auth)
		}

		human := mcpClientSession(t, ctx, fx.ts.URL, fx.issueToken(t, "github:alice", "read:runs", "read:audit", "write:stages"), nil)
		fx.assertHumanRulingBinds(t, ctx, human, runID, seq, 1)
	})

	t.Run("agent without write:stages stopped by the route scope check", func(t *testing.T) {
		fx := newCrewMCPFixture(t)
		_, seq := fx.seedEscalation(t)
		ctx, cancel := context.WithTimeout(context.Background(), mcpRouteDeadline)
		defer cancel()

		bearer := fx.issueToken(t, operatorAgentSubject, "read:runs", "read:audit", "write:runs", "write:approvals")
		agent := mcpClientSession(t, ctx, fx.ts.URL, bearer, nil)
		fx.recorder.reset()
		res, err := agent.CallTool(ctx, &mcp.CallToolParams{Name: "fishhawk_decide_crew_escalation", Arguments: decideArgs(seq)})
		if err == nil && !res.IsError {
			t.Fatal("fishhawk_decide_crew_escalation SUCCEEDED through /mcp for an agent bearer without write:stages")
		}
		// The route refuses at the HTTP layer before any tool registry exists,
		// so the SDK sees a transport-level Forbidden; the raw /mcp envelope
		// for the same tools/call carries the code (mcproute_integration_test's
		// two-halves pattern).
		status, envelope := fx.postMCP(t, bearer, "", callToolBody(1, "fishhawk_decide_crew_escalation", decideArgs(seq)))
		if status != http.StatusForbidden || !strings.Contains(envelope, "insufficient_scope") {
			t.Fatalf("/mcp status = %d, envelope = %s; want 403 naming insufficient_scope", status, envelope)
		}
		if calls := fx.recorder.snapshot(); len(calls) != 0 {
			t.Errorf("the scope-refused tools/call reached %d inner /v0/ request(s) (%v); the route check precedes the handler", len(calls), calls)
		}
		fx.assertStillOpen(t, seq, 0)
	})
}
