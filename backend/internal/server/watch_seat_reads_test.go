package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/campaign"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/firstofficer"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// The watch seat's own D3 reads end to end (ADR-151 D3, #5845), over both
// transports: the stdio MCP server dialing the REAL handler, and /mcp with
// the tool gate, the registered tool and its REST dial-back through
// bearerAuth, resolveWatchSeat and fenceWatchSeat. The successful crew
// send-then-list over /mcp needs Postgres (crewmessage.Mailbox is concrete):
// TestWatchSeat_ReadsOverMCPHTTPCrewRoundTrip in watch_seat_pg_test.go.

const wrdOtherRepo = "other-owner/other"

// wrdReads are the two reads, each with its tool and route suffix.
var wrdReads = []struct{ tool, suffix string }{
	{"fishhawk_get_watch_status", "watch-status"},
	{"fishhawk_await_watch_events", "watch-events"},
}

// wrdSources wires the reads' sources on a watch fixture: a campaign repo
// (with a running campaign a lookout seat can anchor on) and a repository
// feed (an initialize read answers at its horizon).
type wrdSources struct {
	camps *fakeCampaignRepo
	feed  *wevFeed
}

func newWrdSources() wrdSources {
	return wrdSources{camps: newFakeCampaignRepo(), feed: newWevFeed()}
}

// lookouts seeds a running campaign and a live run (both anchors of the
// lookout seat, ADR-155) in acct and mints a lookout token on each anchor
// with the full lookout profile (it holds read:runs and read:audit).
func (src wrdSources) lookouts(f *watchFixture, acct string) map[string]string {
	f.t.Helper()
	cid := uuid.New()
	src.camps.mu.Lock()
	src.camps.campaigns[cid] = &campaign.Campaign{ID: cid, Repo: watchTestRepo, State: campaign.StateRunning}
	src.camps.accounts[cid] = acct
	src.camps.mu.Unlock()
	rid := f.seedRun(watchTestRepo, acct)
	byCampaign, _ := f.mintWatch(campaignSeat(cid), acct, firstofficer.SeatScopes()...)
	byRun, _ := f.mintWatch(runSeat(rid), acct, firstofficer.SeatScopes()...)
	return map[string]string{"lookout campaign anchor": byCampaign, "lookout run anchor": byRun}
}

// wrdNewRows returns the watch_action_refused rows appended since before.
func wrdNewRows(f *watchFixture, before int) []map[string]any {
	return f.refusals()[before:]
}

// wrdRequireOneRefusalRow asserts exactly one new watch_action_refused row
// with code, method GET and path.
func wrdRequireOneRefusalRow(t *testing.T, f *watchFixture, before int, code, method, path string) {
	t.Helper()
	rows := wrdNewRows(f, before)
	if len(rows) != 1 {
		t.Fatalf("watch_action_refused rows = %d (%v), want exactly 1 for %s %s", len(rows), rows, method, path)
	}
	if rows[0]["code"] != code || rows[0]["method"] != method || rows[0]["path"] != path {
		t.Fatalf("refusal row = %v, want code %s, %s %s", rows[0], code, method, path)
	}
}

// TestWatchSeat_ReadsOverStdio: a watch seat on kuhlman-labs/fishhawk reads
// its own repository's watch status and watch events through the stdio MCP
// server (no refusal row); reading another repository fails naming
// watch_repository_mismatch with exactly one watch_action_refused row (GET,
// the requested path); a lookout seat token on either anchor is refused
// watch_status_subject_forbidden.
func TestWatchSeat_ReadsOverStdio(t *testing.T) {
	f := newWatchFixture(t)
	src := newWrdSources()
	f.build(Config{CampaignRepo: src.camps, AuditFeed: src.feed})
	acct := uuid.NewString()
	bearer, _ := f.attach(acct)
	lookouts := src.lookouts(f, acct)
	ts := httptest.NewServer(f.s.Handler())
	t.Cleanup(ts.Close)
	ctx := context.Background()
	seatSession := stdioSession(t, ts.URL, bearer)

	for _, rd := range wrdReads {
		t.Run(rd.tool+"/own repository", func(t *testing.T) {
			before := len(f.refusals())
			res, err := seatSession.CallTool(ctx, &mcp.CallToolParams{Name: rd.tool, Arguments: map[string]any{"repo": watchTestRepo}})
			if err != nil || res.IsError {
				t.Fatalf("%s on the seat's own repository failed: %q", rd.tool, toolFailureText(res, err))
			}
			if rows := wrdNewRows(f, before); len(rows) != 0 {
				t.Fatalf("an own-repository read wrote refusal rows: %v", rows)
			}
		})
		t.Run(rd.tool+"/another repository", func(t *testing.T) {
			before := len(f.refusals())
			res, err := seatSession.CallTool(ctx, &mcp.CallToolParams{Name: rd.tool, Arguments: map[string]any{"repo": wrdOtherRepo}})
			if err == nil && !res.IsError {
				t.Fatalf("%s on %s SUCCEEDED for the seat of %s", rd.tool, wrdOtherRepo, watchTestRepo)
			}
			if text := toolFailureText(res, err); !strings.Contains(text, "watch_repository_mismatch") {
				t.Fatalf("%s failure = %q, want watch_repository_mismatch", rd.tool, text)
			}
			wrdRequireOneRefusalRow(t, f, before, "watch_repository_mismatch", http.MethodGet, "/v0/repos/"+wrdOtherRepo+"/"+rd.suffix)
		})
		for name, lookout := range lookouts {
			t.Run(rd.tool+"/"+name, func(t *testing.T) {
				res, err := stdioSession(t, ts.URL, lookout).CallTool(ctx, &mcp.CallToolParams{Name: rd.tool, Arguments: map[string]any{"repo": watchTestRepo}})
				if err == nil && !res.IsError {
					t.Fatalf("%s SUCCEEDED for a %s token", rd.tool, name)
				}
				if text := toolFailureText(res, err); !strings.Contains(text, "watch_status_subject_forbidden") {
					t.Fatalf("%s failure = %q, want watch_status_subject_forbidden", rd.tool, text)
				}
			})
		}
	}
}

// newWatchMCPFixture is newMCPFixture's shape over the watch fixture: the
// listener is allocated first so MCPSelfURL is known before New, the real
// mcpserver tools dial back over it, and the captain-reader seam is set
// BEFORE the listener starts serving. The crew mailbox has no database: the
// crew arms here are refused before Mailbox.Send.
func newWatchMCPFixture(t *testing.T, src wrdSources) (*watchFixture, *mcpFixture) {
	t.Helper()
	f := newWatchFixture(t)
	ts := httptest.NewUnstartedServer(nil)
	t.Cleanup(ts.Close)
	addr := ts.Listener.Addr().String()
	f.s = New(Config{Addr: addr, MCPSelfURL: "http://" + addr, APITokenRepo: f.tokens, RunRepo: watchRunRepo{f.runs},
		AuditRepo: f.aud, WatchSeatRepo: f.seats, MCPServerFactory: testMCPServerFactory,
		AccountRoles: fakeAccountRoles{role: account.RoleAdmin}, CampaignRepo: src.camps, AuditFeed: src.feed,
		CrewMailbox: crewmessage.NewMailbox(nil, 0)})
	if f.s.mcpRoute.mode != mcpRouteEnabled {
		t.Fatalf("route mode = %v (reason %q), want mcpRouteEnabled", f.s.mcpRoute.mode, f.s.mcpRoute.reason)
	}
	f.s.watchCaptainRead = func(context.Context, *uuid.UUID, string) (*captain.Record, error) {
		f.capReads++
		return f.captain, nil
	}
	ts.Config.Handler = f.s.Handler()
	ts.Start()
	return f, &mcpFixture{ts: ts, server: f.s}
}

// wrdMCPToolError reports whether the /mcp tools/call response carries a
// tool error, after requiring the transport answered 200.
func wrdMCPToolError(t *testing.T, tool string, status int, body string) bool {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("%s over /mcp: status %d, want 200 (the gate admitted it; the tool result carries the outcome):\n%s", tool, status, body)
	}
	return strings.Contains(body, `"isError":true`)
}

// TestWatchSeat_ReadsOverMCPHTTP is TestWatchSeat_ReadsOverStdio over /mcp,
// plus two crew arms that need no working mailbox: a listing by run_id (a
// run of the seat's own repository) is refused watch_repository_mismatch by
// the fence, and a work_request send is refused watch_type_not_permitted by
// the handler's watch lane, each with exactly one watch_action_refused row.
func TestWatchSeat_ReadsOverMCPHTTP(t *testing.T) {
	src := newWrdSources()
	f, mf := newWatchMCPFixture(t, src)
	acct := uuid.NewString()
	bearer, seat := f.attach(acct)
	lookouts := src.lookouts(f, acct)

	for _, rd := range wrdReads {
		t.Run(rd.tool+"/own repository", func(t *testing.T) {
			before := len(f.refusals())
			status, body := mf.postMCP(t, bearer, "", callToolBody(1, rd.tool, map[string]any{"repo": watchTestRepo}))
			if wrdMCPToolError(t, rd.tool, status, body) {
				t.Fatalf("%s on the seat's own repository failed over /mcp:\n%s", rd.tool, body)
			}
			if rows := wrdNewRows(f, before); len(rows) != 0 {
				t.Fatalf("an own-repository read wrote refusal rows: %v", rows)
			}
		})
		t.Run(rd.tool+"/another repository", func(t *testing.T) {
			before := len(f.refusals())
			status, body := mf.postMCP(t, bearer, "", callToolBody(1, rd.tool, map[string]any{"repo": wrdOtherRepo}))
			if !wrdMCPToolError(t, rd.tool, status, body) || !strings.Contains(body, "watch_repository_mismatch") {
				t.Fatalf("%s on %s over /mcp = %s, want a tool error naming watch_repository_mismatch", rd.tool, wrdOtherRepo, body)
			}
			wrdRequireOneRefusalRow(t, f, before, "watch_repository_mismatch", http.MethodGet, "/v0/repos/"+wrdOtherRepo+"/"+rd.suffix)
		})
		for name, lookout := range lookouts {
			t.Run(rd.tool+"/"+name, func(t *testing.T) {
				status, body := mf.postMCP(t, lookout, "", callToolBody(1, rd.tool, map[string]any{"repo": watchTestRepo}))
				if !wrdMCPToolError(t, rd.tool, status, body) || !strings.Contains(body, "watch_status_subject_forbidden") {
					t.Fatalf("%s for a %s token over /mcp = %s, want a tool error naming watch_status_subject_forbidden", rd.tool, name, body)
				}
			})
		}
	}

	t.Run("fishhawk_read_crew_messages/listing by run_id", func(t *testing.T) {
		runID := f.seedRun(watchTestRepo, acct)
		before := len(f.refusals())
		status, body := mf.postMCP(t, bearer, "", callToolBody(1, "fishhawk_read_crew_messages", map[string]any{"run_id": runID.String()}))
		if !wrdMCPToolError(t, "fishhawk_read_crew_messages", status, body) || !strings.Contains(body, "watch_repository_mismatch") {
			t.Fatalf("a run_id listing over /mcp = %s, want a tool error naming watch_repository_mismatch", body)
		}
		wrdRequireOneRefusalRow(t, f, before, "watch_repository_mismatch", http.MethodGet, "/v0/crew-messages")
	})
	t.Run("fishhawk_send_crew_message/work_request", func(t *testing.T) {
		var msg map[string]any
		if err := json.Unmarshal([]byte(workRequestDoc(`{"repository":"`+seat.Repository+`"}`)), &msg); err != nil {
			t.Fatalf("work request doc: %v", err)
		}
		before := len(f.refusals())
		status, body := mf.postMCP(t, bearer, "", callToolBody(1, "fishhawk_send_crew_message", map[string]any{"message": msg}))
		if !wrdMCPToolError(t, "fishhawk_send_crew_message", status, body) || !strings.Contains(body, "watch_type_not_permitted") {
			t.Fatalf("a work_request send over /mcp = %s, want a tool error naming watch_type_not_permitted", body)
		}
		wrdRequireOneRefusalRow(t, f, before, "watch_type_not_permitted", http.MethodPost, "/v0/crew-messages")
	})
	if !watchseat.IsSubject(seat.Subject()) {
		t.Fatalf("seat subject %q is not a watch subject", seat.Subject())
	}
}
