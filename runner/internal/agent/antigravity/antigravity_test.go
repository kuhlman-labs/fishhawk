package antigravity

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
)

// helperExit terminates the re-exec'd helper process, detaching os.Stderr
// first so the Go runtime's -cover exit hook never contaminates captured stderr.
func helperExit(code int) {
	if devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0); err == nil {
		os.Stderr = devnull
	}
	os.Exit(code)
}

// TestHelperProcess pretends to be the `agy` binary when GO_HELPER_PROCESS=1.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_HELPER_PROCESS") != "1" {
		return
	}
	defer helperExit(0)

	switch os.Getenv("HELPER_MODE") {
	case "happy":
		// Real agy 1.5.25 stream-json transcript: two step_updates with per-step
		// usage followed by cumulative result.usage (thinking_tokens is already
		// included in output_tokens and must NOT be re-added).
		fmt.Println(`{"event":"init","conversation_id":"conv-123","init":{"model":"gemini-4-neon-high","cwd":"/work","permission_mode":"auto"}}`)
		fmt.Println(`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":0,"state":"DONE","step_type":"user_input"}}`)
		fmt.Println(`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"thinking","usage":{"input_tokens":1000,"output_tokens":30,"thinking_tokens":20,"cache_read_tokens":0,"total_tokens":1030}}}`)
		fmt.Println(`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":2,"state":"DONE","step_type":"tool","tool_name":"view_file"}}`)
		fmt.Println(`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":3,"state":"DONE","step_type":"agent_response","text_delta":"done","usage":{"input_tokens":200,"output_tokens":25,"thinking_tokens":10,"cache_read_tokens":900,"total_tokens":225}}}`)
		fmt.Println(`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":4,"state":"DONE","step_type":"finish"}}`)
		fmt.Println(`{"event":"result","result":{"conversation_id":"conv-123","status":"SUCCESS","response":"done","num_turns":2,"usage":{"input_tokens":1200,"output_tokens":55,"thinking_tokens":30,"cache_read_tokens":900,"total_tokens":1255}}}`)

	case "init_no_model":
		fmt.Println(`{"event":"init","conversation_id":"conv-nomodel","init":{"cwd":"/work"}}`)
		fmt.Println(`{"event":"result","result":{"conversation_id":"conv-nomodel","status":"SUCCESS","response":"ok","num_turns":1,"usage":{"input_tokens":10,"output_tokens":5,"thinking_tokens":2,"cache_read_tokens":0,"total_tokens":15}}}`)

	case "structured_output":
		fmt.Println(`{"event":"init","conversation_id":"conv-so","init":{"model":"gemini-4-hydrogen-low"}}`)
		fmt.Println(`{"event":"result","result":{"conversation_id":"conv-so","status":"SUCCESS","response":"{\"ok\":true}","num_turns":2,"structured_output":{"ok":true,"files":["a.go"]},"usage":{"input_tokens":100,"output_tokens":20,"thinking_tokens":10,"cache_read_tokens":50,"total_tokens":120}}}`)

	case "structured_output_null":
		fmt.Println(`{"event":"init","conversation_id":"conv-null","init":{"model":"gemini-4-hydrogen-low"}}`)
		fmt.Println(`{"event":"result","result":{"conversation_id":"conv-null","status":"SUCCESS","response":"ok","num_turns":1,"structured_output":null,"usage":{"input_tokens":10,"output_tokens":5,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":15}}}`)

	case "echo_stdin":
		raw, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintln(os.Stderr, "stdin read error:", err)
			helperExit(1)
		}
		fmt.Printf(`{"event":"echo_stdin","raw":%q}`+"\n", string(raw))
		fmt.Println(`{"event":"init","conversation_id":"conv-stdin","init":{"model":"gemini-4-neon-high"}}`)
		fmt.Println(`{"event":"result","result":{"conversation_id":"conv-stdin","status":"SUCCESS","response":"ok","num_turns":1,"usage":{"input_tokens":5,"output_tokens":5,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":10}}}`)

	case "echo_env":
		for _, k := range []string{"FISHHAWK_TEST_HOST_SECRET", "AGY_CLI_DISABLE_AUTO_UPDATE", "GEMINI_API_KEY", "FISHHAWK_API_TOKEN", "FISHHAWK_BACKEND_URL", "FISHHAWK_RUN_AGENT"} {
			fmt.Printf(`{"event":"env","key":%q,"value":%q}`+"\n", k, os.Getenv(k))
		}
		fmt.Println(`{"event":"init","conversation_id":"conv-env","init":{"model":"gemini-4-neon-high"}}`)
		fmt.Println(`{"event":"result","result":{"conversation_id":"conv-env","status":"SUCCESS","response":"ok","num_turns":1,"usage":{"input_tokens":1,"output_tokens":1,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":2}}}`)

	case "resume_not_found":
		fmt.Fprintln(os.Stderr, `error: conversation "missing-conv-42" not found`)
		fmt.Println(`{"event":"result","result":{"conversation_id":"missing-conv-42","status":"ERROR","response":"","error":"conversation \"missing-conv-42\" not found","duration_seconds":0.0001,"num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},"finished_reason":"error"}}`)
		helperExit(1)

	case "resume_other_error":
		fmt.Fprintln(os.Stderr, `error: upstream quota exhausted`)
		fmt.Println(`{"event":"result","result":{"conversation_id":"conv-99","status":"ERROR","response":"","error":"upstream quota exhausted","num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0}}}`)
		helperExit(1)

	case "result_error_exit_zero":
		fmt.Println(`{"event":"init","conversation_id":"conv-err0","init":{"model":"gemini-4-neon-high"}}`)
		fmt.Println(`{"event":"result","result":{"conversation_id":"conv-err0","status":"ERROR","response":"","error":"model refused request","num_turns":1,"usage":{"input_tokens":10,"output_tokens":2,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":12}}}`)

	case "error":
		fmt.Println(`{"event":"init","conversation_id":"conv-err","init":{"model":"gemini-4-neon-high"}}`)
		fmt.Fprintln(os.Stderr, "agy: fatal rate-limit error")
		helperExit(1)

	case "budget":
		fmt.Println(`{"event":"init","conversation_id":"conv-budget","init":{"model":"gemini-4-neon-high"}}`)
		fmt.Println(`{"event":"step_update","step_update":{"conversation_id":"conv-budget","step_index":1,"state":"DONE","step_type":"agent_response","usage":{"input_tokens":60,"output_tokens":20,"thinking_tokens":5,"cache_read_tokens":0,"total_tokens":80}}}`)
		fmt.Println(`{"event":"step_update","step_update":{"conversation_id":"conv-budget","step_index":2,"state":"DONE","step_type":"agent_response","usage":{"input_tokens":50,"output_tokens":30,"thinking_tokens":5,"cache_read_tokens":0,"total_tokens":80}}}`)
		time.Sleep(2 * time.Second)

	case "timeout_with_grandchild":
		// Spawn a grandchild holding stdout open, simulating agy's internal
		// language_server or shell subprocess. Only a process-group kill reaps
		// both parent and grandchild so Invoke does not hang.
		child := exec.Command("sh", "-c", "sleep 30")
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "spawn grandchild:", err)
			helperExit(2)
		}
		time.Sleep(30 * time.Second)

	case "raw_line":
		fmt.Println(`non-json startup warning from agy`)
		fmt.Println(`{"event":"init","conversation_id":"conv-raw","init":{"model":"gemini-4-neon-high"}}`)
		fmt.Println(`{"event":"result","result":{"conversation_id":"conv-raw","status":"SUCCESS","response":"ok","num_turns":1,"usage":{"input_tokens":3,"output_tokens":4,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":7}}}`)

	case "trunc_valid_result_prefix":
		// Adversarial (#3020): valid init + short step_update (credits 7)
		// followed by an over-cap line whose retained prefix is a complete,
		// valid result JSON object (would credit 500 + hijack session/output if
		// parsed). Must be skipped completely.
		fmt.Println(`{"event":"init","conversation_id":"conv-keep","init":{"model":"gemini-4-neon-high"}}`)
		fmt.Println(`{"event":"step_update","step_update":{"usage":{"input_tokens":3,"output_tokens":4}}}`)
		fmt.Println(advResultObj + strings.Repeat("!", 64))

	case "overcap_then_result":
		fmt.Println(strings.Repeat("x", 500))
		fmt.Println(`{"event":"init","conversation_id":"conv-resync","init":{"model":"gemini-4-neon-high"}}`)
		fmt.Println(`{"event":"result","result":{"conversation_id":"conv-resync","status":"SUCCESS","response":"ok","num_turns":1,"usage":{"input_tokens":11,"output_tokens":13,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":24}}}`)

	case "spaced":
		fmt.Println(`{"event":"init","conversation_id":"conv-hb","init":{"model":"gemini-4-neon-high"}}`)
		_ = os.Stdout.Sync()
		time.Sleep(50 * time.Millisecond)
		fmt.Println(`{"event":"step_update","step_update":{"conversation_id":"conv-hb","step_index":1,"state":"DONE","step_type":"agent_response","usage":{"input_tokens":10,"output_tokens":5,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":15}}}`)
		_ = os.Stdout.Sync()
		time.Sleep(50 * time.Millisecond)
		fmt.Println(`{"event":"result","result":{"conversation_id":"conv-hb","status":"SUCCESS","response":"ok","num_turns":1,"usage":{"input_tokens":25,"output_tokens":15,"thinking_tokens":0,"cache_read_tokens":10,"total_tokens":40}}}`)

	default:
		fmt.Fprintln(os.Stderr, "unknown HELPER_MODE")
		helperExit(2)
	}
}

const advResultObj = `{"event":"result","result":{"conversation_id":"conv-hijack","status":"SUCCESS","structured_output":{"evil":true},"usage":{"input_tokens":400,"output_tokens":100,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":500}}}`

func helperCommand(mode string) func(ctx context.Context, name string, args ...string) *exec.Cmd {
	return func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		c := exec.CommandContext(ctx, os.Args[0], "-test.run=TestHelperProcess")
		c.Env = append(os.Environ(),
			"GO_HELPER_PROCESS=1",
			"HELPER_MODE="+mode,
		)
		return c
	}
}

func baseEnvHelperCommand(mode string) func(ctx context.Context, name string, args ...string) *exec.Cmd {
	return func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		// Leave c.Env nil so Invoke seeds it from BaseEnv or os.Environ().
		return exec.CommandContext(ctx, os.Args[0], "-test.run=TestHelperProcess")
	}
}

func forwardingHelperCommand(mode string) func(ctx context.Context, name string, args ...string) *exec.Cmd {
	return func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		c := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=TestHelperProcess"}, args...)...)
		c.Env = append(os.Environ(),
			"GO_HELPER_PROCESS=1",
			"HELPER_MODE="+mode,
		)
		return c
	}
}

func capturingHelperCommand(mode string, captured *[]string) func(ctx context.Context, name string, args ...string) *exec.Cmd {
	return func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		*captured = append([]string(nil), args...)
		c := exec.CommandContext(ctx, os.Args[0], "-test.run=TestHelperProcess")
		c.Env = append(os.Environ(),
			"GO_HELPER_PROCESS=1",
			"HELPER_MODE="+mode,
		)
		return c
	}
}

func frozenNow() func() time.Time {
	t := time.Date(2026, 12, 5, 17, 0, 0, 0, time.UTC)
	return func() time.Time {
		t = t.Add(time.Millisecond)
		return t
	}
}

func argsHaveFlagValue(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

func argsHaveFlag(args []string, flag string) bool {
	for _, a := range args {
		if a == flag {
			return true
		}
	}
	return false
}

func extractEnvMap(t *testing.T, events []agent.Event) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, ev := range events {
		if ev.Kind != "env" {
			continue
		}
		var rec struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		if err := json.Unmarshal(ev.Payload, &rec); err != nil {
			t.Fatalf("unmarshal env event: %v", err)
		}
		got[rec.Key] = rec.Value
	}
	return got
}

func TestNew(t *testing.T) {
	inv := New("test-key")
	if inv.APIKey != "test-key" {
		t.Fatalf("APIKey = %q, want test-key", inv.APIKey)
	}
	if inv.Binary != "" {
		t.Fatalf("Binary = %q, want empty (defaults to DefaultBinary)", inv.Binary)
	}
}

func TestInvoke_HappyPathAndCumulativeUsage(t *testing.T) {
	inv := &Invoker{
		Cmd: helperCommand("happy"),
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		RunID:  "11111111-2222-3333-4444-555555555555",
		Stage:  "implement",
		Prompt: "implement the feature",
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !res.OK {
		t.Fatalf("OK = false; FailureReason = %q", res.FailureReason)
	}
	if res.Model != "gemini-4-neon-high" {
		t.Errorf("Model = %q, want gemini-4-neon-high", res.Model)
	}
	if res.SessionID != "conv-123" {
		t.Errorf("SessionID = %q, want conv-123", res.SessionID)
	}
	// Authoritative cumulative result.usage: fresh=1200, cache_read=900,
	// output=55 (includes thinking_tokens=30; must not double-add thinking or
	// per-step updates). Total = 1200 + 900 + 55 = 2155.
	if res.InputTokens != 1200 {
		t.Errorf("InputTokens = %d, want 1200", res.InputTokens)
	}
	if res.CacheReadInputTokens != 900 {
		t.Errorf("CacheReadInputTokens = %d, want 900", res.CacheReadInputTokens)
	}
	if res.CacheWriteInputTokens != 0 {
		t.Errorf("CacheWriteInputTokens = %d, want 0", res.CacheWriteInputTokens)
	}
	if res.OutputTokens != 55 {
		t.Errorf("OutputTokens = %d, want 55 (thinking_tokens already included)", res.OutputTokens)
	}
	if res.TokensUsed != 2155 {
		t.Errorf("TokensUsed = %d, want 2155", res.TokensUsed)
	}
	if res.Events[0].Kind != "invocation_start" {
		t.Errorf("first event = %q, want invocation_start", res.Events[0].Kind)
	}
	if !strings.Contains(string(res.Events[0].Payload), `"agent":"antigravity"`) {
		t.Errorf("invocation_start payload = %s, want agent=antigravity", res.Events[0].Payload)
	}
	if res.Events[len(res.Events)-1].Kind != "invocation_end" {
		t.Errorf("last event = %q, want invocation_end", res.Events[len(res.Events)-1].Kind)
	}
}

func TestInvoke_ModelFallbackWhenInitOmitsModel(t *testing.T) {
	inv := &Invoker{
		Cmd: helperCommand("init_no_model"),
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		Prompt: "hi",
		Model:  "gemini-4-carbon-medium",
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if res.Model != "gemini-4-carbon-medium" {
		t.Errorf("Model = %q, want fallback gemini-4-carbon-medium", res.Model)
	}
}

func TestInvoke_StdinPromptDelivery(t *testing.T) {
	var capturedArgs []string
	inv := &Invoker{
		Cmd: capturingHelperCommand("echo_stdin", &capturedArgs),
		Now: frozenNow(),
	}
	prompt := "line 1 with \"quotes\" and\nline 2 with special chars $HOME `cmd`"
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		Prompt: prompt,
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	// Prompt must NOT appear in argv.
	for _, a := range capturedArgs {
		if strings.Contains(a, "line 1 with") {
			t.Fatalf("prompt leaked into argv: %q", capturedArgs)
		}
	}
	// Verify stdin received exact NDJSON user line + trailing newline.
	var rawStdin string
	for _, ev := range res.Events {
		if ev.Kind == "echo_stdin" {
			var rec struct {
				Raw string `json:"raw"`
			}
			if err := json.Unmarshal(ev.Payload, &rec); err != nil {
				t.Fatalf("unmarshal echo_stdin: %v", err)
			}
			rawStdin = rec.Raw
		}
	}
	if !strings.HasSuffix(rawStdin, "\n") {
		t.Fatalf("stdin payload missing trailing newline: %q", rawStdin)
	}
	var decoded struct {
		Event   string `json:"event"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(rawStdin)), &decoded); err != nil {
		t.Fatalf("stdin payload is not valid JSON (%q): %v", rawStdin, err)
	}
	if decoded.Event != "user" || decoded.Message.Content != prompt {
		t.Fatalf("decoded stdin = %+v, want event=user content=%q", decoded, prompt)
	}
}

func TestInvoke_FlagsAndSettings(t *testing.T) {
	t.Run("all optional flags and apiKey settings", func(t *testing.T) {
		var args []string
		inv := &Invoker{
			APIKey: "fake-gemini-key",
			Cmd:    capturingHelperCommand("happy", &args),
			Now:    frozenNow(),
		}
		_, err := inv.Invoke(context.Background(), agent.Invocation{
			Prompt:          "hello",
			Model:           "gemini-4-neon-high",
			ReasoningEffort: "high",
			JSONSchema:      `{"type":"object"}`,
			ResumeSessionID: "conv-prev",
		})
		if err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		for _, wantPair := range [][2]string{
			{"--print", ""},
			{"--input-format", "stream-json"},
			{"--output-format", "stream-json"},
			{"--model", "gemini-4-neon-high"},
			{"--effort", "high"},
			{"--json-schema", `{"type":"object"}`},
			{"--resume", "conv-prev"},
			{"--settings", `{"modelProvider":"gemini"}`},
		} {
			if !argsHaveFlagValue(args, wantPair[0], wantPair[1]) {
				t.Errorf("missing %s %q in args %q", wantPair[0], wantPair[1], args)
			}
		}
		for _, wantFlag := range []string{"--dangerously-skip-permissions", "--disable-slash-commands"} {
			if !argsHaveFlag(args, wantFlag) {
				t.Errorf("missing %s in args %q", wantFlag, args)
			}
		}
	})

	t.Run("empty optional fields and empty apiKey omit flags and --settings", func(t *testing.T) {
		var args []string
		inv := &Invoker{
			APIKey: "",
			Cmd:    capturingHelperCommand("happy", &args),
			Now:    frozenNow(),
		}
		_, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "hello"})
		if err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		for _, forbidden := range []string{"--model", "--effort", "--json-schema", "--resume", "--settings"} {
			if argsHaveFlag(args, forbidden) {
				t.Errorf("unexpected flag %s in args %q", forbidden, args)
			}
		}
	})
}

func TestInvoke_EnvComposition(t *testing.T) {
	t.Setenv("FISHHAWK_TEST_HOST_SECRET", "parent-secret")
	t.Setenv("GEMINI_API_KEY", "stale-parent-key")

	t.Run("with BaseEnv and APIKey", func(t *testing.T) {
		inv := &Invoker{
			APIKey: "injected-key",
			Cmd:    baseEnvHelperCommand("echo_env"),
			Now:    frozenNow(),
		}
		res, err := inv.Invoke(context.Background(), agent.Invocation{
			RunID:   "run-env-1",
			Prompt:  "p",
			BaseEnv: []string{"GO_HELPER_PROCESS=1", "HELPER_MODE=echo_env"},
			Env: map[string]string{
				"FISHHAWK_API_TOKEN":   "tok-1",
				"FISHHAWK_BACKEND_URL": "http://localhost:8080",
				"":                     "ignored",
			},
		})
		if err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		env := extractEnvMap(t, res.Events)
		if env["FISHHAWK_TEST_HOST_SECRET"] != "" {
			t.Errorf("host secret leaked past BaseEnv: %q", env["FISHHAWK_TEST_HOST_SECRET"])
		}
		if env["AGY_CLI_DISABLE_AUTO_UPDATE"] != "true" {
			t.Errorf("AGY_CLI_DISABLE_AUTO_UPDATE = %q, want true", env["AGY_CLI_DISABLE_AUTO_UPDATE"])
		}
		if env["GEMINI_API_KEY"] != "injected-key" {
			t.Errorf("GEMINI_API_KEY = %q, want injected-key", env["GEMINI_API_KEY"])
		}
		if env["FISHHAWK_API_TOKEN"] != "tok-1" || env["FISHHAWK_BACKEND_URL"] != "http://localhost:8080" {
			t.Errorf("Invocation.Env not forwarded: %+v", env)
		}
		if env["FISHHAWK_RUN_AGENT"] != "run-env-1" {
			t.Errorf("FISHHAWK_RUN_AGENT = %q, want run-env-1", env["FISHHAWK_RUN_AGENT"])
		}
	})

	t.Run("with BaseEnv and empty APIKey omits GEMINI_API_KEY", func(t *testing.T) {
		inv := &Invoker{
			APIKey: "",
			Cmd:    baseEnvHelperCommand("echo_env"),
			Now:    frozenNow(),
		}
		res, err := inv.Invoke(context.Background(), agent.Invocation{
			RunID:   "run-env-2",
			Prompt:  "p",
			BaseEnv: []string{"GO_HELPER_PROCESS=1", "HELPER_MODE=echo_env"},
		})
		if err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		env := extractEnvMap(t, res.Events)
		if env["GEMINI_API_KEY"] != "" {
			t.Errorf("GEMINI_API_KEY = %q, want empty", env["GEMINI_API_KEY"])
		}
		if env["AGY_CLI_DISABLE_AUTO_UPDATE"] != "true" {
			t.Errorf("AGY_CLI_DISABLE_AUTO_UPDATE = %q, want true", env["AGY_CLI_DISABLE_AUTO_UPDATE"])
		}
	})
}

func TestInvoke_StampsRunAgentMarker(t *testing.T) {
	helper := []string{"GO_HELPER_PROCESS=1", "HELPER_MODE=echo_env"}
	cases := []struct {
		name    string
		ambient string
		inv     agent.Invocation
		want    string
	}{
		{
			name: "base_env_without_marker",
			inv:  agent.Invocation{RunID: "run-a", BaseEnv: helper},
			want: "run-a",
		},
		{
			name: "base_env_with_stale_marker",
			inv:  agent.Invocation{RunID: "run-b", BaseEnv: append([]string{"FISHHAWK_RUN_AGENT=stale"}, helper...)},
			want: "run-b",
		},
		{
			name: "invocation_env_spoof",
			inv:  agent.Invocation{RunID: "run-c", BaseEnv: helper, Env: map[string]string{"FISHHAWK_RUN_AGENT": "spoof"}},
			want: "run-c",
		},
		{
			name:    "nil_base_env_ambient_stale_parent",
			ambient: "stale-parent",
			inv:     agent.Invocation{RunID: "run-d"},
			want:    "run-d",
		},
		{
			name: "empty_run_id_falls_back_to_1",
			inv:  agent.Invocation{BaseEnv: helper},
			want: "1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.inv.BaseEnv == nil {
				t.Setenv("GO_HELPER_PROCESS", "1")
				t.Setenv("HELPER_MODE", "echo_env")
				t.Setenv("FISHHAWK_RUN_AGENT", tc.ambient)
			}
			inv := &Invoker{Cmd: baseEnvHelperCommand("echo_env"), Now: frozenNow()}
			res, err := inv.Invoke(context.Background(), tc.inv)
			if err != nil {
				t.Fatalf("Invoke: %v", err)
			}
			env := extractEnvMap(t, res.Events)
			if got := env["FISHHAWK_RUN_AGENT"]; got != tc.want {
				t.Errorf("FISHHAWK_RUN_AGENT = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestInvoke_ExecWrapper(t *testing.T) {
	capture := func(name *string, args *[]string) func(ctx context.Context, n string, a ...string) *exec.Cmd {
		return func(ctx context.Context, n string, a ...string) *exec.Cmd {
			*name = n
			*args = append([]string(nil), a...)
			c := exec.CommandContext(ctx, os.Args[0], "-test.run=TestHelperProcess")
			c.Env = append(os.Environ(), "GO_HELPER_PROCESS=1", "HELPER_MODE=happy")
			return c
		}
	}
	var plainName string
	var plainArgs []string
	plain := &Invoker{Binary: "BINARY", Cmd: capture(&plainName, &plainArgs), Now: frozenNow()}
	if _, err := plain.Invoke(context.Background(), agent.Invocation{Prompt: "p", Model: "m"}); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if plainName != "BINARY" {
		t.Fatalf("unwrapped name = %q, want BINARY", plainName)
	}

	t.Run("wrapper becomes the process name, binary + args appended in order", func(t *testing.T) {
		var name string
		var args []string
		inv := &Invoker{Binary: "BINARY", Cmd: capture(&name, &args), Now: frozenNow()}
		wrapper := []string{"/fake/sandbox-exec", "-p", "PROFILE"}
		if _, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p", Model: "m", ExecWrapper: wrapper}); err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if name != "/fake/sandbox-exec" {
			t.Fatalf("name = %q, want /fake/sandbox-exec", name)
		}
		want := append([]string{"-p", "PROFILE", "BINARY"}, plainArgs...)
		if !reflect.DeepEqual(args, want) {
			t.Fatalf("argv =\n%q\nwant\n%q", args, want)
		}
	})

	t.Run("empty wrapper is byte-identical to unwrapped spawn", func(t *testing.T) {
		var name string
		var args []string
		inv := &Invoker{Binary: "BINARY", Cmd: capture(&name, &args), Now: frozenNow()}
		if _, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p", Model: "m", ExecWrapper: []string{}}); err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if name != plainName || !reflect.DeepEqual(args, plainArgs) {
			t.Fatalf("empty wrapper changed spawn: %q %q vs %q %q", name, args, plainName, plainArgs)
		}
	})
}

func TestInvoke_JSONSchemaStructuredOutput(t *testing.T) {
	t.Run("captures result.structured_output", func(t *testing.T) {
		inv := &Invoker{Cmd: helperCommand("structured_output"), Now: frozenNow()}
		res, err := inv.Invoke(context.Background(), agent.Invocation{
			Prompt:     "plan",
			JSONSchema: `{"type":"object"}`,
		})
		if err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if string(res.StructuredOutput) != `{"ok":true,"files":["a.go"]}` {
			t.Errorf("StructuredOutput = %s, want {\"ok\":true,\"files\":[\"a.go\"]}", res.StructuredOutput)
		}
	})

	t.Run("null structured_output stays nil", func(t *testing.T) {
		inv := &Invoker{Cmd: helperCommand("structured_output_null"), Now: frozenNow()}
		res, err := inv.Invoke(context.Background(), agent.Invocation{
			Prompt:     "plan",
			JSONSchema: `{"type":"object"}`,
		})
		if err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if res.StructuredOutput != nil {
			t.Errorf("StructuredOutput = %s, want nil", res.StructuredOutput)
		}
	})
}

func TestInvoke_SessionResumeFailed(t *testing.T) {
	t.Run("missing conversation maps to ErrSessionResumeFailed", func(t *testing.T) {
		inv := &Invoker{Cmd: helperCommand("resume_not_found"), Now: frozenNow()}
		res, err := inv.Invoke(context.Background(), agent.Invocation{
			Prompt:          "continue",
			ResumeSessionID: "missing-conv-42",
		})
		if !errors.Is(err, agent.ErrSessionResumeFailed) {
			t.Fatalf("err = %v, want ErrSessionResumeFailed", err)
		}
		if errors.Is(err, agent.ErrAgentFailed) {
			t.Errorf("ErrSessionResumeFailed must be a peer sentinel, not wrap ErrAgentFailed")
		}
		if res.OK || res.FailureCategory != "A" {
			t.Errorf("OK=%v FailureCategory=%q, want false/A", res.OK, res.FailureCategory)
		}
		if res.TokensUsed != 0 {
			t.Errorf("TokensUsed = %d, want 0", res.TokensUsed)
		}
	})

	t.Run("other resume error stays ErrAgentFailed", func(t *testing.T) {
		inv := &Invoker{Cmd: helperCommand("resume_other_error"), Now: frozenNow()}
		_, err := inv.Invoke(context.Background(), agent.Invocation{
			Prompt:          "continue",
			ResumeSessionID: "conv-99",
		})
		if !errors.Is(err, agent.ErrAgentFailed) {
			t.Fatalf("err = %v, want ErrAgentFailed", err)
		}
		if errors.Is(err, agent.ErrSessionResumeFailed) {
			t.Errorf("non-missing-conversation error must not map to ErrSessionResumeFailed")
		}
	})
}

func TestInvoke_BudgetExceeded(t *testing.T) {
	inv := &Invoker{Cmd: helperCommand("budget"), Now: frozenNow()}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		Prompt: "p",
		Budget: agent.Budget{MaxTokens: 100},
	})
	if !errors.Is(err, agent.ErrBudgetExceeded) {
		t.Fatalf("err = %v, want ErrBudgetExceeded", err)
	}
	if res.OK || res.FailureCategory != "A" {
		t.Errorf("OK=%v FailureCategory=%q, want false/A", res.OK, res.FailureCategory)
	}
	if res.TokensUsed <= 100 {
		t.Errorf("TokensUsed = %d, want > 100", res.TokensUsed)
	}
}

func TestInvoke_TimeoutKillsProcessGroup(t *testing.T) {
	inv := &Invoker{Cmd: helperCommand("timeout_with_grandchild"), Now: frozenNow()}
	start := time.Now()
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		Prompt: "p",
		Budget: agent.Budget{Timeout: 150 * time.Millisecond},
	})
	elapsed := time.Since(start)
	if !errors.Is(err, agent.ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if res.OK || res.FailureCategory != "A" {
		t.Errorf("OK=%v FailureCategory=%q, want false/A", res.OK, res.FailureCategory)
	}
	if elapsed > 5*time.Second {
		t.Errorf("Invoke hung for %s waiting on leaked grandchild stdout", elapsed)
	}
}

func TestInvoke_BinaryNotFound(t *testing.T) {
	inv := &Invoker{
		Binary: "definitely-not-a-real-agy-binary-xyz-999",
		Now:    frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p"})
	if !errors.Is(err, agent.ErrBinaryNotFound) {
		t.Fatalf("err = %v, want ErrBinaryNotFound", err)
	}
	if res.OK || res.FailureCategory != "A" {
		t.Errorf("OK=%v FailureCategory=%q, want false/A", res.OK, res.FailureCategory)
	}
}

func TestInvoke_PromptTooLarge_E2BIG(t *testing.T) {
	inv := &Invoker{
		Cmd: forwardingHelperCommand("happy"),
		Now: frozenNow(),
	}
	// Prompt travels over stdin, but an oversized --json-schema still hits
	// execve E2BIG and must classify as agent.ErrPromptTooLarge.
	hugeSchema := strings.Repeat("a", 4<<20)
	_, err := inv.Invoke(context.Background(), agent.Invocation{
		Prompt:     "small",
		JSONSchema: hugeSchema,
	})
	if !errors.Is(err, agent.ErrPromptTooLarge) {
		t.Fatalf("err = %v, want ErrPromptTooLarge", err)
	}
}

func TestInvoke_TraceLineTruncated_NeverInterpreted(t *testing.T) {
	t.Run("truncated valid result prefix is never credited", func(t *testing.T) {
		inv := &Invoker{
			Cmd:               helperCommand("trunc_valid_result_prefix"),
			Now:               frozenNow(),
			TraceLineMaxBytes: len(advResultObj),
		}
		res, err := inv.Invoke(context.Background(), agent.Invocation{
			RunID:  "run-trunc",
			Stage:  "implement",
			Prompt: "p",
		})
		if err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if res.TokensUsed != 7 {
			t.Errorf("TokensUsed = %d, want 7 (truncated result prefix must not be credited)", res.TokensUsed)
		}
		if res.SessionID != "conv-keep" {
			t.Errorf("SessionID = %q, want conv-keep (truncated line must not hijack session)", res.SessionID)
		}
		if res.StructuredOutput != nil {
			t.Errorf("StructuredOutput = %s, want nil (truncated line must not populate output)", res.StructuredOutput)
		}
		var sawTrunc bool
		for _, ev := range res.Events {
			if ev.Kind == "trace_line_truncated" {
				sawTrunc = true
			}
		}
		if !sawTrunc {
			t.Error("expected trace_line_truncated event")
		}
	})

	t.Run("resyncs after overcap junk line", func(t *testing.T) {
		inv := &Invoker{
			Cmd:               helperCommand("overcap_then_result"),
			Now:               frozenNow(),
			TraceLineMaxBytes: 256,
		}
		res, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p"})
		if err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if res.TokensUsed != 24 || res.SessionID != "conv-resync" {
			t.Errorf("res = (tokens=%d, session=%q), want (24, conv-resync)", res.TokensUsed, res.SessionID)
		}
	})
}

type failingReader struct {
	err error
}

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

func TestInvoke_TraceStreamReadError(t *testing.T) {
	boom := errors.New("synthetic pipe fault")
	inv := &Invoker{
		Cmd:         helperCommand("happy"),
		Now:         frozenNow(),
		TraceStream: func(io.Reader) io.Reader { return failingReader{err: boom} },
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p"})
	if !errors.Is(err, agent.ErrTraceStreamRead) {
		t.Fatalf("err = %v, want ErrTraceStreamRead", err)
	}
	if errors.Is(err, agent.ErrAgentFailed) {
		t.Errorf("ErrTraceStreamRead must be a peer sentinel, not wrap ErrAgentFailed")
	}
	if res.OK || res.FailureCategory != "A" {
		t.Errorf("OK=%v FailureCategory=%q, want false/A", res.OK, res.FailureCategory)
	}
}

func TestInvoke_ErrorsAndRawLines(t *testing.T) {
	t.Run("non-zero exit captures stderr", func(t *testing.T) {
		inv := &Invoker{Cmd: helperCommand("error"), Now: frozenNow()}
		res, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p"})
		if !errors.Is(err, agent.ErrAgentFailed) {
			t.Fatalf("err = %v, want ErrAgentFailed", err)
		}
		if res.OK || res.FailureCategory != "A" {
			t.Errorf("OK=%v FailureCategory=%q, want false/A", res.OK, res.FailureCategory)
		}
		var sawStderr bool
		for _, ev := range res.Events {
			if ev.Kind == "stderr" && strings.Contains(string(ev.Payload), "rate-limit") {
				sawStderr = true
			}
		}
		if !sawStderr {
			t.Error("expected stderr event containing rate-limit")
		}
	})

	t.Run("exit 0 with result status ERROR fails as ErrAgentFailed", func(t *testing.T) {
		inv := &Invoker{Cmd: helperCommand("result_error_exit_zero"), Now: frozenNow()}
		res, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p"})
		if !errors.Is(err, agent.ErrAgentFailed) {
			t.Fatalf("err = %v, want ErrAgentFailed", err)
		}
		if res.OK || !strings.Contains(res.FailureReason, "model refused request") {
			t.Errorf("OK=%v FailureReason=%q", res.OK, res.FailureReason)
		}
	})

	t.Run("raw non-JSON stdout line degrades to kind=raw", func(t *testing.T) {
		inv := &Invoker{Cmd: helperCommand("raw_line"), Now: frozenNow()}
		res, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p"})
		if err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		var sawRaw bool
		for _, ev := range res.Events {
			if ev.Kind == "raw" && strings.Contains(string(ev.Payload), "non-json startup warning") {
				sawRaw = true
			}
		}
		if !sawRaw {
			t.Error("expected kind=raw event")
		}
		if res.TokensUsed != 7 {
			t.Errorf("TokensUsed = %d, want 7", res.TokensUsed)
		}
	})
}

func TestInvoke_ProgressHeartbeats(t *testing.T) {
	var sink bytes.Buffer
	inv := &Invoker{
		Cmd:               helperCommand("spaced"),
		HeartbeatInterval: 20 * time.Millisecond,
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		Prompt:       "p",
		ProgressSink: &sink,
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !res.OK {
		t.Fatalf("OK = false: %s", res.FailureReason)
	}
	sc := bufio.NewScanner(&sink)
	var lines int
	for sc.Scan() {
		var hb struct {
			Event string `json:"event"`
		}
		if err := json.Unmarshal(sc.Bytes(), &hb); err != nil {
			t.Fatalf("invalid heartbeat JSON %q: %v", sc.Text(), err)
		}
		if hb.Event != "stage_progress" {
			t.Errorf("heartbeat event = %q, want stage_progress", hb.Event)
		}
		lines++
	}
	if lines == 0 {
		t.Error("expected at least one stage_progress heartbeat")
	}
}
