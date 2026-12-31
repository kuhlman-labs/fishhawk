package upload

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The number of the attempt goes with the prompt request and both uploads. A
// refusal for the attempt is final: it is sent once and keeps the backend's text.
func TestStageExecution_SentAndRefusedOnce(t *testing.T) {
	priv, _ := makePlanKey(t)
	send := map[string]func(c *Client, execution string) error{
		"prompt": func(c *Client, execution string) error {
			_, err := c.FetchPrompt(context.Background(), FetchPromptArgs{StageID: "s", PrivateKey: priv, StageExecution: execution})
			return err
		},
		"trace": func(c *Client, execution string) error {
			n := map[string]int{"3": 3}[execution]
			_, err := c.ShipTrace(context.Background(), ShipArgs{RunID: "r", StageID: "s", Variant: "raw", Bundle: []byte("b"), PrivateKey: priv, StageExecution: n})
			return err
		},
		"plan": func(c *Client, execution string) error {
			n := map[string]int{"3": 3}[execution]
			_, err := c.ShipPlan(context.Background(), ShipPlanArgs{RunID: "r", StageID: "s", Plan: []byte(`{}`), PrivateKey: priv, StageExecution: n})
			return err
		},
	}
	for name, call := range send {
		for code, want := range map[string]error{
			"stage_attempt_superseded": ErrStageAttemptSuperseded, "stage_attempt_required": ErrStageAttemptRequired, "stage_terminal": nil,
		} {
			t.Run(name+"/"+code, func(t *testing.T) {
				requests := 0
				var sent []string
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests++
					sent = r.Header.Values(StageExecutionHeader)
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"error":{"code":"` + code + `","message":"` + strings.Repeat("x", 600) + ` update the runner"}}`))
				}))
				defer srv.Close()
				c := quickPlanClient(srv)
				err := call(c, "3")
				if err == nil || requests != 1 || len(sent) != 1 || sent[0] != "3" {
					t.Fatalf("err = %v, requests = %d, header = %v; want one refused request for attempt 3", err, requests, sent)
				}
				for _, kind := range []error{ErrStageAttemptSuperseded, ErrStageAttemptRequired} {
					if errors.Is(err, kind) != (kind == want) {
						t.Errorf("errors.Is(%v, %v) = %v", err, kind, kind != want)
					}
				}
				if want != nil && (!strings.Contains(err.Error(), code) || !strings.HasSuffix(err.Error(), "update the runner")) {
					t.Errorf("err = %v, want the code and the whole message", err)
				}
				if _ = call(c, ""); len(sent) != 0 {
					t.Errorf("header = %v without a number, want none", sent)
				}
			})
		}
	}
}
