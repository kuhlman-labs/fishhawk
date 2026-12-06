package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeCmd builds a *exec.Cmd running a tiny POSIX sh script so tests exercise
// real exec.CommandContext + procgroup.Harden + stdin/stdout/stderr pipes.
func fakeShCmd(script string) func(ctx context.Context, name string, args ...string) *exec.Cmd {
	return func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		all := append([]string{"-c", script, "fake-agy"}, args...)
		return exec.CommandContext(ctx, "/bin/sh", all...)
	}
}

func TestClient_Inference_StructuredOutputAndUsage(t *testing.T) {
	var capturedArgs []string
	var capturedStdin string
	var capturedSchema string

	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")
	stdinFile := filepath.Join(dir, "stdin.txt")
	schemaCopy := filepath.Join(dir, "schema.json")

	script := `
cat > "` + stdinFile + `"
printf '%s\n' "$@" > "` + argsFile + `"
prev=""
for a in "$@"; do
  if [ "$prev" = "--json-schema" ]; then
    cp "$a" "` + schemaCopy + `"
  fi
  prev="$a"
done
printf 'non-json startup notice\n'
printf '{"event":"init","conversation_id":"c-1","init":{"model":"gemini-3.1-pro","cwd":".","permission_mode":"request-review"}}\n'
printf '{"event":"step_update","step_update":{"step_index":1,"state":"DONE","usage":{"input_tokens":50,"output_tokens":10}}}\n'
printf '{"event":"result","result":{"status":"SUCCESS","response":"fallback text","num_turns":2,"structured_output":{"verdict":"approve","summary":"looks good"},"usage":{"input_tokens":120,"output_tokens":45,"thinking_tokens":20,"cache_read_tokens":300,"total_tokens":465}}}\n'
`

	c := NewClient(Config{
		Model:           "gemini-2.5-pro",
		ReasoningEffort: "high",
		APIKey:          "gemini-test-key",
		Timeout:         10 * time.Second,
	})
	c.cfg.MaxRetries = 0
	c.Cmd = fakeShCmd(script)

	text, model, usage, err := c.Inference(context.Background(), "Review this plan:\nline 2")
	if err != nil {
		t.Fatalf("Inference: %v", err)
	}
	if model != "gemini-3.1-pro" {
		t.Errorf("model = %q, want init.model %q", model, "gemini-3.1-pro")
	}
	if text != `{"verdict":"approve","summary":"looks good"}` {
		t.Errorf("text = %q, want structured_output JSON", text)
	}
	if !usage.Known {
		t.Fatalf("usage.Known = false, want true")
	}
	// output_tokens (45) already includes thinking_tokens (20); must not double-add.
	if usage.InputTokens != 120 || usage.CacheReadInputTokens != 300 || usage.CacheWriteInputTokens != 0 || usage.OutputTokens != 45 || usage.Turns != 2 {
		t.Errorf("usage = %+v, want Input=120 CacheRead=300 CacheWrite=0 Output=45 Turns=2", usage)
	}

	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read args: %v", err)
	}
	capturedArgs = strings.Split(strings.TrimSuffix(string(rawArgs), "\n"), "\n")
	for _, want := range []string{"--print", "--input-format", "stream-json", "--output-format", "--disable-slash-commands", "--sandbox", "--model", "gemini-2.5-pro", "--effort", "high"} {
		if !slices.Contains(capturedArgs, want) {
			t.Errorf("argv missing %q; got %v", want, capturedArgs)
		}
	}
	// Verify --print is followed by empty string "" (required on agy 1.5.25).
	printIdx := slices.Index(capturedArgs, "--print")
	if printIdx < 0 || printIdx+1 >= len(capturedArgs) || capturedArgs[printIdx+1] != "" {
		t.Errorf("--print must be followed by empty string argument; got %v", capturedArgs)
	}
	// Verify --mode plan and --dangerously-skip-permissions are NOT passed.
	for _, forbidden := range []string{"--mode", "--dangerously-skip-permissions"} {
		if slices.Contains(capturedArgs, forbidden) {
			t.Errorf("argv must not contain %q; got %v", forbidden, capturedArgs)
		}
	}

	// Verify --settings carries both modelProvider=gemini and permissions.deny.
	settingsIdx := slices.Index(capturedArgs, "--settings")
	if settingsIdx < 0 || settingsIdx+1 >= len(capturedArgs) {
		t.Fatalf("argv missing --settings value; got %v", capturedArgs)
	}
	var parsedSettings agySettings
	if err := json.Unmarshal([]byte(capturedArgs[settingsIdx+1]), &parsedSettings); err != nil {
		t.Fatalf("unmarshal --settings: %v", err)
	}
	if parsedSettings.ModelProvider != "gemini" {
		t.Errorf("settings.modelProvider = %q, want gemini", parsedSettings.ModelProvider)
	}
	if parsedSettings.Permissions == nil || !slices.Contains(parsedSettings.Permissions.Deny, "command(*)") || !slices.Contains(parsedSettings.Permissions.Deny, "write_file(*)") {
		t.Errorf("settings.permissions.deny = %+v, want command(*) and write_file(*)", parsedSettings.Permissions)
	}

	// Verify prompt rode on stdin as NDJSON user event, never in argv.
	rawStdin, err := os.ReadFile(stdinFile)
	if err != nil {
		t.Fatalf("read stdin: %v", err)
	}
	capturedStdin = string(rawStdin)
	var ev stdinUserEvent
	if err := json.Unmarshal([]byte(strings.TrimSpace(capturedStdin)), &ev); err != nil {
		t.Fatalf("unmarshal stdin event %q: %v", capturedStdin, err)
	}
	if ev.Event != "user" || ev.Message.Content != "Review this plan:\nline 2" {
		t.Errorf("stdin event = %+v, want prompt content", ev)
	}
	for _, a := range capturedArgs {
		if strings.Contains(a, "Review this plan") {
			t.Errorf("prompt leaked into argv element %q", a)
		}
	}

	// Verify verdict schema temp file was valid JSON and cleaned up after return.
	rawSchema, err := os.ReadFile(schemaCopy)
	if err != nil {
		t.Fatalf("read copied schema: %v", err)
	}
	capturedSchema = string(rawSchema)
	if !json.Valid([]byte(capturedSchema)) || !strings.Contains(capturedSchema, `"verdict"`) {
		t.Errorf("schema file invalid: %s", capturedSchema)
	}
	schemaIdx := slices.Index(capturedArgs, "--json-schema")
	if schemaIdx >= 0 && schemaIdx+1 < len(capturedArgs) {
		if _, err := os.Stat(capturedArgs[schemaIdx+1]); !os.IsNotExist(err) {
			t.Errorf("temp schema file %q was not cleaned up", capturedArgs[schemaIdx+1])
		}
	}
}

func TestClient_Inference_FallbackResponseAndConfigModel(t *testing.T) {
	script := `
cat >/dev/null
printf '%s\n' '{"event":"result","result":{"status":"SUCCESS","response":"{\"verdict\":\"approve\"}","structured_output":null}}'
`
	c := NewClient(Config{Model: "gemini-2.5-flash"})
	c.cfg.MaxRetries = 0
	c.Cmd = fakeShCmd(script)

	text, model, usage, err := c.Inference(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Inference: %v", err)
	}
	if text != `{"verdict":"approve"}` {
		t.Errorf("text = %q, want fallback response", text)
	}
	if model != "gemini-2.5-flash" {
		t.Errorf("model = %q, want config fallback gemini-2.5-flash", model)
	}
	if usage.Known {
		t.Errorf("usage.Known = true when result.usage omitted, want false")
	}
}

func TestClient_Inference_LargePromptOverStdin(t *testing.T) {
	// 300 KiB exceeds Linux MAX_ARG_STRLEN (128 KiB); stdin transport must carry it cleanly.
	bigPrompt := strings.Repeat("diff-line-payload-0123456789\n", 11000)
	stdinOut := filepath.Join(t.TempDir(), "captured-stdin.ndjson")
	script := `
cat > "` + stdinOut + `"
printf '%s\n' '{"event":"result","result":{"status":"SUCCESS","response":"{\"verdict\":\"approve\"}"}}'
`
	c := NewClient(Config{})
	c.cfg.MaxRetries = 0
	c.Cmd = fakeShCmd(script)

	if _, _, _, err := c.Inference(context.Background(), bigPrompt); err != nil {
		t.Fatalf("Inference with large prompt failed: %v", err)
	}
	data, err := os.ReadFile(stdinOut)
	if err != nil {
		t.Fatalf("read captured stdin: %v", err)
	}
	var ev stdinUserEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		t.Fatalf("unmarshal captured stdin: %v", err)
	}
	if ev.Message.Content != bigPrompt {
		t.Errorf("captured prompt length = %d, want %d", len(ev.Message.Content), len(bigPrompt))
	}
}

func TestClient_Inference_ErrorHandlingAndRetryClassification(t *testing.T) {
	t.Run("binary missing is not retried", func(t *testing.T) {
		calls := 0
		c := NewClient(Config{Binary: "/nonexistent/agy-binary-test"})
		c.Cmd = func(ctx context.Context, name string, args ...string) *exec.Cmd {
			calls++
			return exec.CommandContext(ctx, name, args...)
		}
		_, _, _, err := c.Inference(context.Background(), "hi")
		if err == nil || !strings.Contains(err.Error(), "binary not found") {
			t.Fatalf("err = %v, want binary not found", err)
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1 (binary missing must not retry)", calls)
		}
	})

	t.Run("deterministic stdout error result on non-zero exit is not retried", func(t *testing.T) {
		calls := 0
		c := NewClient(Config{})
		c.Cmd = func(ctx context.Context, name string, args ...string) *exec.Cmd {
			calls++
			return fakeShCmd(`
cat >/dev/null
printf '{"event":"result","result":{"status":"ERROR","error":"invalid api key"}}\n'
exit 1
`)(ctx, name, args...)
		}
		_, _, _, err := c.Inference(context.Background(), "hi")
		if err == nil || !strings.Contains(err.Error(), "invalid api key") {
			t.Fatalf("err = %v, want deterministic error message", err)
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1 (deterministic error must not retry)", calls)
		}
	})

	t.Run("exit 0 with status ERROR returns error", func(t *testing.T) {
		c := NewClient(Config{})
		c.cfg.MaxRetries = 0
		c.Cmd = fakeShCmd(`
cat >/dev/null
printf '{"event":"result","result":{"status":"ERROR","error":"quota exceeded"}}\n'
`)
		_, _, _, err := c.Inference(context.Background(), "hi")
		if err == nil || !strings.Contains(err.Error(), "quota exceeded") {
			t.Fatalf("err = %v, want quota exceeded", err)
		}
	})

	t.Run("missing result event returns error", func(t *testing.T) {
		c := NewClient(Config{})
		c.cfg.MaxRetries = 0
		c.Cmd = fakeShCmd(`
cat >/dev/null
printf '{"event":"init","init":{"model":"gemini-2.5-pro"}}\n'
`)
		_, _, _, err := c.Inference(context.Background(), "hi")
		if err == nil || !strings.Contains(err.Error(), "no result event") {
			t.Fatalf("err = %v, want no result event", err)
		}
	})

	t.Run("empty response in result returns error", func(t *testing.T) {
		c := NewClient(Config{})
		c.cfg.MaxRetries = 0
		c.Cmd = fakeShCmd(`
cat >/dev/null
printf '{"event":"result","result":{"status":"SUCCESS","response":"   "}}\n'
`)
		_, _, _, err := c.Inference(context.Background(), "hi")
		if err == nil || !strings.Contains(err.Error(), "empty response") {
			t.Fatalf("err = %v, want empty response", err)
		}
	})

	t.Run("transient crash retries once and succeeds", func(t *testing.T) {
		calls := 0
		c := NewClient(Config{}) // MaxRetries defaults to 1
		c.Cmd = func(ctx context.Context, name string, args ...string) *exec.Cmd {
			calls++
			if calls == 1 {
				return fakeShCmd(`cat >/dev/null; echo "oom" >&2; exit 137`)(ctx, name, args...)
			}
			return fakeShCmd(`
cat >/dev/null
printf '%s\n' '{"event":"result","result":{"status":"SUCCESS","response":"{\"verdict\":\"approve\"}"}}'
`)(ctx, name, args...)
		}
		text, _, _, err := c.Inference(context.Background(), "hi")
		if err != nil {
			t.Fatalf("expected retry to succeed, got %v", err)
		}
		if text != `{"verdict":"approve"}` || calls != 2 {
			t.Errorf("text=%q calls=%d, want approve on attempt 2", text, calls)
		}
	})
}

func TestClient_Inference_TimeoutKillsProcessGroup(t *testing.T) {
	origGrace := killGrace
	killGrace = 200 * time.Millisecond
	t.Cleanup(func() { killGrace = origGrace })

	calls := 0
	c := NewClient(Config{Timeout: 150 * time.Millisecond})
	// Spawn a background grandchild inheriting stdout; procgroup.Harden must
	// SIGKILL the entire group so cmd.Output() returns promptly instead of hanging.
	c.Cmd = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		calls++
		return fakeShCmd(`(sleep 30) & sleep 30`)(ctx, name, args...)
	}

	start := time.Now()
	_, _, _, err := c.Inference(context.Background(), "hi")
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "(timeout)") {
		t.Fatalf("err = %v, want timeout error", err)
	}
	if elapsed > 3*time.Second {
		t.Errorf("timeout took %s; process group was not killed promptly", elapsed)
	}
	if calls != 1 {
		t.Errorf("calls = %d, want 1 (timeout must not retry)", calls)
	}
}

func TestClient_ProbeVersion(t *testing.T) {
	t.Run("returns trimmed first non-empty line", func(t *testing.T) {
		c := NewClient(Config{})
		c.Cmd = fakeShCmd(`printf '\n  1.5.25  \nextra line\n'`)
		if got := c.ProbeVersion(context.Background()); got != "1.5.25" {
			t.Errorf("ProbeVersion = %q, want 1.5.25", got)
		}
	})

	t.Run("degrades to unknown on exit error or empty output", func(t *testing.T) {
		c := NewClient(Config{})
		c.Cmd = fakeShCmd(`exit 1`)
		if got := c.ProbeVersion(context.Background()); got != "unknown" {
			t.Errorf("ProbeVersion(exit 1) = %q, want unknown", got)
		}
		c.Cmd = fakeShCmd(`printf '   \n\n'`)
		if got := c.ProbeVersion(context.Background()); got != "unknown" {
			t.Errorf("ProbeVersion(empty) = %q, want unknown", got)
		}
	})

	t.Run("degrades to unknown on missing binary", func(t *testing.T) {
		c := NewClient(Config{Binary: "/nonexistent/agy-version-probe"})
		if got := c.ProbeVersion(context.Background()); got != "unknown" {
			t.Errorf("ProbeVersion(missing) = %q, want unknown", got)
		}
	})
}

func TestAppendEnvOverride(t *testing.T) {
	got := appendEnvOverride([]string{"A=1", "GEMINI_API_KEY=old", "B=2", "GEMINI_API_KEY=older"}, "GEMINI_API_KEY", "new")
	want := []string{"A=1", "B=2", "GEMINI_API_KEY=new"}
	if !slices.Equal(got, want) {
		t.Errorf("appendEnvOverride = %v, want %v", got, want)
	}
}

func TestIsBinaryMissing(t *testing.T) {
	if !isBinaryMissing(exec.ErrNotFound) {
		t.Error("expected exec.ErrNotFound to be detected")
	}
	if isBinaryMissing(errors.New("some other error")) {
		t.Error("unexpected true for unrelated error")
	}
}
