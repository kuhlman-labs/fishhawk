package server

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mcptoken"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
)

func TestHandleIssueMCPToken_AccountPersistence(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.NewPool(t)
	runs := run.NewPostgresRepository(pool)
	keys := signing.NewPostgresRepository(pool)
	tokens := mcptoken.NewPostgresRepository(pool)
	events := audit.NewPostgresRepository(pool)
	owner, foreign := seedPGAccount(t, pool), seedPGAccount(t, pool)
	row, err := runs.CreateRun(ctx, run.CreateRunParams{
		Repo: "example/project", WorkflowID: "feature_change", WorkflowSHA: "deadbeef",
		TriggerSource: run.TriggerCLI, RunnerKind: run.RunnerKindLocal,
	})
	if err != nil {
		t.Fatal("create fixture run")
	}
	if _, err := pool.Exec(ctx, "UPDATE runs SET account_id = $1 WHERE id = $2", owner, row.ID); err != nil {
		t.Fatal("assign fixture account")
	}
	row, err = runs.TransitionRun(ctx, row.ID, run.StateRunning)
	if err != nil || row.AccountID != owner.String() {
		t.Fatal("start owned fixture run")
	}
	stage, err := runs.CreateStage(ctx, run.CreateStageParams{
		RunID: row.ID, Sequence: 1, Type: run.StageTypeImplement, ExecutorKind: run.ExecutorAgent, ExecutorRef: "claude-code",
	})
	if err != nil {
		t.Fatal("create implement stage")
	}
	for _, state := range []run.StageState{run.StageStateDispatched, run.StageStateRunning} {
		stage, err = runs.TransitionStage(ctx, stage.ID, state, nil)
		if err != nil {
			t.Fatalf("transition implement stage to %s", state)
		}
	}
	key, err := keys.Issue(ctx, row.ID, signing.DefaultTTL)
	if err != nil {
		t.Fatal("issue fixture signing key")
	}
	attempt := run.StageAttemptToken(stage.DispatchedAt)
	if attempt == "" {
		t.Fatal("missing persisted dispatch attempt")
	}
	tuple, err := json.Marshal(map[string]string{
		"stage_id": stage.ID.String(), "stage_attempt": attempt, "base_sha": strings.Repeat("a", 40),
	})
	if err != nil {
		t.Fatal("encode signed tuple")
	}

	snapshot := func(t *testing.T) (int, []*audit.Entry) {
		t.Helper()
		var count int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM mcp_tokens WHERE run_id = $1", row.ID).Scan(&count); err != nil {
			t.Fatal("count persisted tokens")
		}
		entries, err := events.ListForRunByCategory(ctx, row.ID, CategoryMCPTokenIssued)
		if err != nil {
			t.Fatal("list issuance events")
		}
		return count, entries
	}

	// Sign once per body. The tuple is opaque on main, so compare with
	// stable issuance for the same bytes instead of pinning future grants.
	for _, body := range []struct {
		name string
		data []byte
	}{{"empty", nil}, {"tuple", tuple}} {
		t.Run(body.name, func(t *testing.T) {
			sig := hex.EncodeToString(ed25519.Sign(key.PrivateKey, signing.ComputeMessage(body.data)))

			request := func(t *testing.T, caller uuid.UUID, fault bool) []string {
				t.Helper()
				before, prior := snapshot(t)
				script := &mcpAccountRuns{Repository: runs}
				if fault {
					script.firstErr = errors.New("synthetic first read fault")
				}
				api := stubToken()
				api.tok.AccountID = caller.String()
				s := New(Config{
					Logger: slog.New(slog.DiscardHandler), RunRepo: script, SigningRepo: keys,
					MCPTokenRepo: tokens, AuditRepo: events, APITokenRepo: api,
				})

				var bearer string
				if caller != uuid.Nil {
					bearer = api.tok.PlainText
				}
				res, data := postSignedMCPToken(t, s.Handler(), row.ID, body.data, sig, bearer)
				if !slices.Equal(script.reads, []uuid.UUID{row.ID, row.ID}) {
					t.Error("expected wrapper and handler reads of the same run")
				}
				after, issued := snapshot(t)
				if caller != owner {
					checkMCPRefusal(t, res.StatusCode, res.Header, data, 403, "account_forbidden", sig, api.tok.PlainText, owner.String(), foreign.String(), "synthetic first read fault")
					if after != before || !reflect.DeepEqual(issued, prior) {
						t.Errorf("denied request changed tokens %d -> %d or audit rows %d -> %d", before, after, len(prior), len(issued))
					}
					return nil
				}
				var resp mcpTokenResponse
				if res.StatusCode != http.StatusCreated || json.Unmarshal(data, &resp) != nil || resp.RunID != row.ID ||
					resp.Token == "" || after != before+1 || len(issued) != len(prior)+1 {
					t.Fatalf("expected one new token and audit row, status=%d tokens=%d->%d audit=%d->%d", res.StatusCode, before, after, len(prior), len(issued))
				}
				stored, err := tokens.GetByID(ctx, resp.TokenID)
				if err != nil || stored.PlainText != "" || stored.ID != resp.TokenID || stored.RunID != row.ID || !stored.ExpiresAt.Equal(resp.ExpiresAt) ||
					!slices.Contains(stored.Scopes, "mcp:read") || !slices.Contains(stored.Scopes, "write:scope-amendments") {
					t.Fatal("persisted token does not match implement grant")
				}
				authed, err := tokens.Authenticate(ctx, resp.Token)
				if err != nil || authed.PlainText != "" || authed.ID != stored.ID || authed.RunID != stored.RunID || !slices.Equal(authed.Scopes, stored.Scopes) {
					t.Fatal("authenticated token does not match storage")
				}
				entry := issued[len(prior)]
				if entry.RunID == nil || *entry.RunID != row.ID || entry.AccountID == nil || *entry.AccountID != owner {
					t.Error("issuance event attributed to wrong run or account")
				}
				checkMCPIssuedAudit(t, entry.Payload, resp, stored.Scopes)

				return stored.Scopes
			}
			t.Run("anonymous", func(t *testing.T) { request(t, uuid.Nil, true) })
			t.Run("foreign", func(t *testing.T) { request(t, foreign, true) })
			t.Run("owner", func(t *testing.T) {
				scopes := request(t, owner, true)
				t.Logf("persisted scopes %v", scopes)
				if !slices.Equal(scopes, request(t, owner, false)) {
					t.Error("first-read fault changed the owner's grant")
				}
			})
		})
	}
}

func postSignedMCPToken(t *testing.T, handler http.Handler, runID uuid.UUID, body []byte, sig, bearer string) (*http.Response, []byte) {
	t.Helper()
	ts := httptest.NewServer(handler)
	defer ts.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v0/runs/"+runID.String()+"/mcp-token", bytes.NewReader(body))
	if err != nil {
		t.Fatal("build issuance request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Fishhawk-Signature", sig)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal("send issuance request")
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal("read issuance response")
	}
	return res, data
}
