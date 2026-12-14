package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kuhlman-labs/fishhawk/runner/internal/acceptenv"
	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/egressproxy"
	"github.com/kuhlman-labs/fishhawk/runner/internal/netsandbox"
)

func TestAcceptanceDestinations(t *testing.T) {
	targets := []string{"localhost:8090"}
	const backend = "https://backend.example.test"
	before := egressproxy.BuildAllowlist(targets, backend)
	for _, tc := range []struct {
		name, grant, provider, mode, extra string
		want                               bool
	}{
		{"local", "1", "codex", "auto", "", true},
		{"next invocation", "", "codex", "auto", "", false},
		{"not exact", "1 ", "codex", "auto", "", false},
		{"other provider", "1", "claude-code", "auto", "", false},
		{"Gemini", "1", "antigravity", "auto", "", false},
		{"credential off", "1", "codex", "off", "", false},
		{"required with key", "1", "codex", "require", "OPENAI_API_KEY=example", false},
		{"key", "1", "codex", "auto", "OPENAI_API_KEY=example", false},
		{"target key", "1", "codex", "auto", "FISHHAWK_ACCEPTANCE_ENV_OPENAI_API_KEY=example", false},
		{"GitHub", "1", "codex", "auto", "GITHUB_ACTIONS=true", false},
		{"GitLab", "1", "codex", "auto", "CI_PIPELINE_ID=1", false},
		{"other CI", "1", "codex", "auto", "CI=true", false},
		{"overlay", "", "codex", "auto", "FISHHAWK_ACCEPTANCE_ENV_FISHHAWK_ACCEPTANCE_CODEX_CHATGPT=1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := []string{acceptenv.CodexChatGPTVar + "=" + tc.grant, acceptanceCredentialIsolationEnvVar + "=" + tc.mode, tc.extra}
			getenv := func(k string) string { v, _ := envValue(base, k); return v }
			iso, fail, _ := resolveAcceptanceCredentialIsolation(getenv, base, tc.provider, func() []string { return nil }, io.Discard)
			if fail != "" {
				t.Fatal(fail)
			}
			got, enabled := acceptanceDestinations(getenv, tc.provider, iso, targets, backend)
			want := slices.Clone(before)
			if tc.want {
				want = append(want, "chatgpt.com:443")
			}
			if enabled != tc.want || !slices.Equal(got, want) {
				t.Fatalf("got %v, grant %t; want %v, grant %t", got, enabled, want, tc.want)
			}
			if tc.want {
				checkChatGPTAuthority(t, got)
			}
		})
	}
}

// A resolver that always stops before dialing distinguishes an authorized
// lookup from an actual policy refusal. No request leaves loopback.
func checkChatGPTAuthority(t *testing.T, hosts []string) {
	t.Helper()
	var lookups atomic.Int32
	p, err := egressproxy.Start(egressproxy.Config{AllowHosts: hosts, LookupIP: func(context.Context, string) ([]net.IP, error) {
		lookups.Add(1)
		return nil, errors.New("test lookup stopped")
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	u, err := url.Parse(p.URL())
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(u)}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	for _, target := range []string{"chatgpt.com:443", "chatgpt.com:80", "chatgpt.com:444", "sub.chatgpt.com:443", "auth.openai.com:443"} {
		prev := lookups.Load()
		resp, err := client.Get("http://" + target + "/")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		want, calls := http.StatusForbidden, int32(0)
		if target == "chatgpt.com:443" {
			want, calls = http.StatusBadGateway, 1
		}
		if resp.StatusCode != want || lookups.Load()-prev != calls {
			t.Errorf("%s: status %d, lookups %d", target, resp.StatusCode, lookups.Load()-prev)
		}
	}
}

func TestRun_AcceptanceStage_CodexChatGPT(t *testing.T) {
	for _, tc := range []struct {
		name, network        string
		available, failLogin bool
	}{
		{"confined", "auto", true, false},
		{"expired login", "auto", true, true},
		{"no sandbox", "auto", false, false},
		{"sandbox disabled", "off", true, false},
		{"sandbox required", "require", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, fu, args := acceptanceStageSetup(t)
			for _, key := range []string{"CI", "GITHUB_ACTIONS", "GITHUB_RUN_ID", "GITLAB_CI", "CI_PIPELINE_ID", "FISHHAWK_ACCEPTANCE_ENV_OPENAI_API_KEY"} {
				t.Setenv(key, "")
			}
			t.Setenv(acceptenv.CodexChatGPTVar, "1")
			t.Setenv(acceptenv.PassthroughPrefix+acceptenv.CodexChatGPTVar, "1")
			t.Setenv(acceptanceNetSandboxEnvVar, tc.network)
			withNetSandboxProbe(t, tc.available, "fixture")
			fake := &fakeInvoker{canned: agent.Result{OK: true, StructuredOutput: []byte(passedVerdict)}}
			if tc.failLogin {
				fake.canned = agent.Result{FailureCategory: "A", FailureReason: "login expired"}
			}
			old := newCodexInvoker
			newCodexInvoker = func(_, _ string) agent.Invoker { return fake }
			t.Cleanup(func() { newCodexInvoker = old })
			var logs strings.Builder
			code := run(append(args, "--agent", "codex"), &logs)
			if !tc.available || tc.network == "off" {
				if code != exitFailure || fake.callIdx != 0 || fu.gotAcceptanceArgs != nil || !strings.Contains(logs.String(), `"reason":"acceptance_net_sandbox_required"`) || !strings.Contains(logs.String(), `"granted":false`) {
					t.Fatalf("unconfined grant did not stop before spawn: %s", logs.String())
				}
				return
			}
			if fake.callIdx != 1 || fake.gotInv == nil || len(fake.gotInv.ExecWrapper) < 3 || !strings.Contains(logs.String(), `"event":"acceptance_codex_chatgpt","granted":true`) {
				t.Fatalf("expected confined invocation: %s", logs.String())
			}
			if slices.Contains(netsandbox.AdmittedPorts(fake.gotInv.ExecWrapper[2]), 443) {
				t.Error("profile grants direct port 443")
			}
			if _, count := envValue(fake.gotInv.BaseEnv, acceptenv.CodexChatGPTVar); count != 0 {
				t.Error("host switch reached the agent")
			}
			if tc.failLogin {
				if code != exitFailure || fu.gotAcceptanceArgs != nil || len(fu.gotShipCalls) == 0 {
					t.Fatalf("failed login must ship only failure evidence: %s", logs.String())
				}
			} else if code != exitOK || fu.gotAcceptanceArgs == nil {
				t.Fatalf("expected acceptance evidence: %s", logs.String())
			}
		})
	}
}
