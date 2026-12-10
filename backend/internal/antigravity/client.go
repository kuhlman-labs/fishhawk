// Package antigravity provides a local-mode PlanReviewer adapter that spawns
// the Google Antigravity (`agy`) CLI as a subprocess for plan/implement review
// (ADR-162 D6, #6098).
//
// The adapter shells out to `agy --print "" --input-format stream-json
// --output-format stream-json --disable-slash-commands --sandbox
// --json-schema <file> --settings <json>` with the prompt delivered as a single
// NDJSON user message on STDIN (`{"event":"user","message":{"content":...}}\n`)
// and reads NDJSON events from stdout. Passing `--print ""` is required on
// `agy 1.5.25` (bare `--print` consumes the next flag as its prompt). Because
// the prompt rides on stdin rather than argv, large consolidated review prompts
// cannot fail at fork/exec with E2BIG.
//
// The adapter runs one of two postures per invocation:
//
//   - UNGROUNDED (treeDir == ""): runs from a fresh EMPTY scratch directory
//     with `--sandbox` and `--settings` denying `command(*)` and `write_file(*)`.
//   - GROUNDED (treeDir != ""): runs from an EXPORTED read-only source tree
//     (reviewsandbox.ExportTree — tracked files at one commit, no `.git`) with
//     `--sandbox` and `--settings permissions.deny` populated from
//     reviewsandbox.AntigravityDenyRules (a static credential-root `read_file`
//     blocklist plus `command(*)` and `write_file(*)`).
//
// Antigravity's grounded posture is honestly classified as a tool-layer
// BLOCKLIST (defence-in-depth, NOT OS-enforced confinement): empirically pinned
// against `agy 1.5.25`, `--sandbox` sandboxes shell commands (already denied by
// `command(*)`), whereas built-in `read_file` runs in-process and paths outside
// the fixed credential-root blocklist remain readable.
//
// Either posture seeds the child environment from reviewsandbox.Env with
// reviewsandbox.AntigravityAllow plus the operator passthrough — never a
// wholesale os.Environ() — sets AGY_CLI_DISABLE_AUTO_UPDATE=true, and when
// Config.APIKey is non-empty sets GEMINI_API_KEY and `"modelProvider":"gemini"`
// in the `--settings` JSON object.
package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/procgroup"
	"github.com/kuhlman-labs/fishhawk/backend/internal/reviewsandbox"
)

// DefaultBinary is the executable name resolved against PATH when
// Config.Binary is empty.
const DefaultBinary = "agy"

// killGrace is the procgroup.Harden WaitDelay applied to every `agy`
// subprocess: after the review deadline fires and the whole-group SIGKILL runs,
// os/exec waits at most this long for inherited pipe fds to close before
// force-closing the parent-side descriptors so cmd.Output() returns.
var killGrace = 5 * time.Second

// Config holds the settings needed to spawn the `agy` CLI for review inference.
type Config struct {
	// Binary is the executable name or absolute path. Empty means DefaultBinary.
	Binary string
	// APIKey is forwarded as GEMINI_API_KEY to the child and activates
	// `"modelProvider":"gemini"` in `--settings`. Empty is NOT an error: the
	// operator may have `agy` authenticated via host Google/OAuth login under
	// ~/.gemini instead.
	APIKey string
	// Model is passed to the CLI as `--model <model>`. Empty means inherit the
	// host `agy` default (no `--model` flag is passed). When the `init` stream
	// event reports a model, Inference prefers that reported value and falls
	// back to Config.Model.
	Model string
	// ReasoningEffort is passed to the CLI as `--effort <effort>`
	// (low|medium|high|xhigh|max). Empty omits `--effort` so the CLI uses its
	// own default.
	ReasoningEffort string
	// MaxTokens caps the response length. Reserved for parity with the SDK and
	// codex/claudecode adapters; `agy` has no per-call max-tokens flag, so it
	// is currently advisory only.
	MaxTokens int
	// Timeout bounds a single inference call via context.WithTimeout when the
	// caller's ctx carries no deadline. When the caller already set a deadline
	// (the server's size-aware review budget), that deadline wins.
	Timeout time.Duration
	// MaxRetries bounds the in-adapter retry for a transient subprocess crash
	// (an external/OOM SIGKILL surfacing as *exec.ExitError with no structured
	// result error). Counts RETRIES, not attempts (MaxRetries+1 total).
	// NewClient normalises a zero value to 1; call Reviewer.SetMaxRetries(0)
	// after construction to disable retries.
	MaxRetries int
	// EnvPassthrough is the operator-configured list of EXACT environment
	// variable names appended to reviewsandbox.AntigravityAllow when scrubbing
	// the child environment.
	EnvPassthrough []string
}

// Client wraps the `agy` CLI for one-shot review inference calls.
type Client struct {
	cfg Config
	// Cmd builds the *exec.Cmd. Defaults to exec.CommandContext; overridable
	// by tests to redirect to a fake binary.
	Cmd func(ctx context.Context, name string, args ...string) *exec.Cmd
	// HostPaths is the injectable host-filesystem seam AntigravityDenyRules
	// builds from in grounded mode. nil means reviewsandbox.DefaultHostPaths().
	HostPaths *reviewsandbox.HostPaths
	// GOOS selects the platform deny-root table. Empty means runtime.GOOS.
	GOOS string
}

// NewClient constructs a Client from cfg, defaulting Binary to DefaultBinary,
// MaxRetries to 1, and Cmd to exec.CommandContext.
func NewClient(cfg Config) *Client {
	if cfg.Binary == "" {
		cfg.Binary = DefaultBinary
	}
	if cfg.MaxRetries == 0 {
		cfg.MaxRetries = 1
	}
	return &Client{cfg: cfg, Cmd: exec.CommandContext}
}

type agySettings struct {
	ModelProvider string          `json:"modelProvider,omitempty"`
	Permissions   *agyPermissions `json:"permissions,omitempty"`
}

type agyPermissions struct {
	Deny []string `json:"deny,omitempty"`
}

type stdinUserEvent struct {
	Event   string           `json:"event"`
	Message stdinUserMessage `json:"message"`
}

type stdinUserMessage struct {
	Content string `json:"content"`
}

// streamEvent is one NDJSON line emitted by `agy --output-format stream-json`
// (pinned empirically against `agy 1.5.25`).
type streamEvent struct {
	Event  string       `json:"event"`
	Init   *initBlock   `json:"init"`
	Result *resultBlock `json:"result"`
	Error  string       `json:"error"`
}

type initBlock struct {
	Model string `json:"model"`
}

type resultBlock struct {
	Status           string          `json:"status"`
	Response         string          `json:"response"`
	Error            string          `json:"error"`
	NumTurns         int             `json:"num_turns"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	Usage            *usageBlock     `json:"usage"`
}

// usageBlock matches `agy 1.5.25`'s cumulative `result.usage` payload:
//
//	{"input_tokens":N,"output_tokens":N,"thinking_tokens":N,
//	 "cache_read_tokens":N,"total_tokens":N}
//
// Empirically pinned on `agy 1.5.25`:
//   - `input_tokens` is fresh (cache-exclusive) input; `cache_read_tokens` is
//     reported separately (no cache-write field).
//   - `output_tokens` ALREADY INCLUDES `thinking_tokens`, so `thinking_tokens`
//     is NOT added again when populating planreview.Usage.OutputTokens.
type usageBlock struct {
	InputTokens     int `json:"input_tokens"`
	OutputTokens    int `json:"output_tokens"`
	ThinkingTokens  int `json:"thinking_tokens"`
	CacheReadTokens int `json:"cache_read_tokens"`
}

// Inference runs an ungrounded review inference call against `agy` from an
// empty scratch directory.
func (c *Client) Inference(ctx context.Context, prompt string) (responseText, model string, usage planreview.Usage, err error) {
	return c.InferenceInTree(ctx, prompt, "")
}

// InferenceInTree runs a review inference call with an optional grounding tree.
// When treeDir is non-empty, `agy` runs from the canonicalized exported
// read-only tree under `--sandbox` and reviewsandbox.AntigravityDenyRules; when
// empty, it runs from a fresh empty scratch directory.
func (c *Client) InferenceInTree(ctx context.Context, prompt, treeDir string) (responseText, model string, usage planreview.Usage, err error) {
	maxAttempts := c.cfg.MaxRetries + 1

	for attempt := 1; ; attempt++ {
		text, mdl, u, retryable, ierr := c.invokeOnce(ctx, prompt, treeDir)
		if ierr == nil {
			return text, mdl, u, nil
		}
		if !retryable || attempt >= maxAttempts || ctx.Err() != nil {
			return "", "", planreview.Usage{}, ierr
		}
	}
}

func (c *Client) invokeOnce(ctx context.Context, prompt, treeDir string) (responseText, model string, usage planreview.Usage, retryable bool, err error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline && c.cfg.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.cfg.Timeout)
		defer cancel()
	}

	cmdFn := c.Cmd
	if cmdFn == nil {
		cmdFn = exec.CommandContext
	}

	workDir := treeDir
	denyRules := []string{"command(*)", "write_file(*)"}
	if workDir == "" {
		scratchDir, serr := os.MkdirTemp("", "fishhawk-antigravity-review-")
		if serr != nil {
			return "", "", planreview.Usage{}, false, fmt.Errorf("antigravity: create scratch workspace dir: %w", serr)
		}
		defer func() { _ = os.RemoveAll(scratchDir) }()
		workDir = scratchDir
	} else {
		hp := reviewsandbox.DefaultHostPaths()
		if c.HostPaths != nil {
			hp = *c.HostPaths
		}
		goos := c.GOOS
		if goos == "" {
			goos = runtime.GOOS
		}
		canonTree, cerr := filepath.EvalSymlinks(treeDir)
		if hp.Canonical != nil {
			canonTree, cerr = hp.Canonical(treeDir)
		}
		if cerr != nil {
			return "", "", planreview.Usage{}, false, fmt.Errorf("antigravity: canonicalize review tree: %w", cerr)
		}
		rules, derr := reviewsandbox.AntigravityDenyRules(hp, treeDir, goos)
		if derr != nil {
			return "", "", planreview.Usage{}, false, fmt.Errorf("antigravity: build reviewer deny rules: %w", derr)
		}
		denyRules = rules
		workDir = canonTree
	}

	schemaJSON, err := planreview.VerdictSchemaJSON()
	if err != nil {
		return "", "", planreview.Usage{}, false, fmt.Errorf("antigravity: marshal verdict schema: %w", err)
	}
	schemaFile, err := os.CreateTemp("", "fishhawk-antigravity-schema-*.json")
	if err != nil {
		return "", "", planreview.Usage{}, false, fmt.Errorf("antigravity: create verdict schema file: %w", err)
	}
	schemaPath := schemaFile.Name()
	defer func() { _ = os.Remove(schemaPath) }()
	if _, werr := schemaFile.Write(schemaJSON); werr != nil {
		_ = schemaFile.Close()
		return "", "", planreview.Usage{}, false, fmt.Errorf("antigravity: write verdict schema file: %w", werr)
	}
	if cerr := schemaFile.Close(); cerr != nil {
		return "", "", planreview.Usage{}, false, fmt.Errorf("antigravity: close verdict schema file: %w", cerr)
	}

	settings := agySettings{
		Permissions: &agyPermissions{Deny: denyRules},
	}
	if c.cfg.APIKey != "" {
		settings.ModelProvider = "gemini"
	}
	settingsJSON, err := json.Marshal(settings)
	if err != nil {
		return "", "", planreview.Usage{}, false, fmt.Errorf("antigravity: marshal settings: %w", err)
	}

	stdinPayload, err := json.Marshal(stdinUserEvent{
		Event:   "user",
		Message: stdinUserMessage{Content: prompt},
	})
	if err != nil {
		return "", "", planreview.Usage{}, false, fmt.Errorf("antigravity: encode stdin prompt: %w", err)
	}
	stdinPayload = append(stdinPayload, '\n')

	args := []string{
		"--print", "",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--disable-slash-commands",
		"--sandbox",
		"--json-schema", schemaPath,
		"--settings", string(settingsJSON),
	}
	if c.cfg.Model != "" {
		args = append(args, "--model", c.cfg.Model)
	}
	if c.cfg.ReasoningEffort != "" {
		args = append(args, "--effort", c.cfg.ReasoningEffort)
	}

	cmd := cmdFn(ctx, c.cfg.Binary, args...)
	procgroup.Harden(cmd, killGrace)
	cmd.Dir = workDir
	cmd.Stdin = bytes.NewReader(stdinPayload)

	if cmd.Env == nil {
		cmd.Env = reviewsandbox.Env(os.Environ(), reviewsandbox.AntigravityAllow, c.cfg.EnvPassthrough)
	}
	cmd.Env = appendEnvOverride(cmd.Env, "AGY_CLI_DISABLE_AUTO_UPDATE", "true")
	if c.cfg.APIKey != "" {
		cmd.Env = appendEnvOverride(cmd.Env, "GEMINI_API_KEY", c.cfg.APIKey)
	}

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	start := time.Now()
	out, runErr := cmd.Output()
	elapsed := time.Since(start)
	if runErr != nil {
		if isBinaryMissing(runErr) {
			return "", "", planreview.Usage{}, false, fmt.Errorf("antigravity: binary not found: %s", c.cfg.Binary)
		}
		stderrText := strings.TrimSpace(stderr.String())
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", "", planreview.Usage{}, false, fmt.Errorf("antigravity: agy killed after %s (timeout): %v%s", elapsed, runErr, stderrSuffix(stderrText))
		}
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			if streamMsg, ok := antigravityStreamError(out); ok {
				detail := streamMsg
				if detail == "" {
					detail = "agy reported a result error"
				}
				return "", "", planreview.Usage{}, false, fmt.Errorf("antigravity: agy review failed after %s: %s%s", elapsed, detail, stderrSuffix(stderrText))
			}
			return "", "", planreview.Usage{}, true, fmt.Errorf("antigravity: agy killed after %s (external/OOM): %v%s", elapsed, runErr, stderrSuffix(stderrText))
		}
		return "", "", planreview.Usage{}, false, fmt.Errorf("antigravity: agy invocation failed: %w", runErr)
	}

	verdictText, streamModel, usageOut, parseErr := parseStream(out)
	if parseErr != nil {
		return "", "", planreview.Usage{}, false, parseErr
	}
	resolvedModel := streamModel
	if resolvedModel == "" {
		resolvedModel = c.cfg.Model
	}
	return verdictText, resolvedModel, usageOut, false, nil
}

// parseStream scans `agy --output-format stream-json` NDJSON stdout and
// returns the final verdict text, reported model (if any), and cumulative
// token usage. Non-JSON lines are skipped fail-open.
func parseStream(out []byte) (verdictText, streamModel string, usage planreview.Usage, err error) {
	var (
		haveResult bool
		lastResult *resultBlock
	)
	for _, line := range bytes.Split(out, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var ev streamEvent
		if jerr := json.Unmarshal(trimmed, &ev); jerr != nil {
			continue
		}
		switch ev.Event {
		case "init":
			if ev.Init != nil && ev.Init.Model != "" {
				streamModel = ev.Init.Model
			}
		case "result":
			if ev.Result != nil {
				r := *ev.Result
				lastResult = &r
				haveResult = true
			}
		}
	}

	if !haveResult || lastResult == nil {
		return "", "", planreview.Usage{}, fmt.Errorf("antigravity: no result event found in agy output")
	}
	if strings.EqualFold(lastResult.Status, "ERROR") || lastResult.Error != "" {
		detail := strings.TrimSpace(lastResult.Error)
		if detail == "" {
			detail = fmt.Sprintf("status=%q", lastResult.Status)
		}
		return "", "", planreview.Usage{}, fmt.Errorf("antigravity: agy reported error result: %s", detail)
	}

	structured := bytes.TrimSpace(lastResult.StructuredOutput)
	if len(structured) > 0 && !bytes.Equal(structured, []byte("null")) {
		verdictText = string(structured)
	} else {
		verdictText = lastResult.Response
	}
	if strings.TrimSpace(verdictText) == "" {
		return "", "", planreview.Usage{}, fmt.Errorf("antigravity: empty response in agy result event")
	}

	if lastResult.Usage != nil {
		usage = planreview.Usage{
			InputTokens:           lastResult.Usage.InputTokens,
			CacheReadInputTokens:  lastResult.Usage.CacheReadTokens,
			CacheWriteInputTokens: 0,
			OutputTokens:          lastResult.Usage.OutputTokens,
			Turns:                 lastResult.NumTurns,
			Known:                 true,
		}
	}
	return verdictText, streamModel, usage, nil
}

// antigravityStreamError scans captured stdout for a structured error result
// event (`{"event":"result","result":{"status":"ERROR","error":"..."}}`),
// distinguishing deterministic CLI/API faults from transient external/OOM kills.
func antigravityStreamError(out []byte) (msg string, found bool) {
	for _, line := range bytes.Split(out, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var ev streamEvent
		if jerr := json.Unmarshal(trimmed, &ev); jerr != nil {
			continue
		}
		if ev.Event == "result" && ev.Result != nil {
			if strings.EqualFold(ev.Result.Status, "ERROR") || ev.Result.Error != "" {
				msg = strings.TrimSpace(ev.Result.Error)
				found = true
			}
		}
	}
	return msg, found
}

func appendEnvOverride(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, prefix+value)
}

func stderrSuffix(stderrText string) string {
	if stderrText == "" {
		return ""
	}
	return ": " + stderrText
}

const probeVersionTimeout = 10 * time.Second

// ProbeVersion runs `<binary> --version` from an empty scratch dir and returns
// the trimmed first non-empty line of stdout (e.g. "1.5.25"), or "unknown" on
// any failure so the server's agent_version compatibility guard degrades to
// proceed on an unprobeable CLI.
func (c *Client) ProbeVersion(ctx context.Context) string {
	cmdFn := c.Cmd
	if cmdFn == nil {
		cmdFn = exec.CommandContext
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeVersionTimeout)
	defer cancel()

	scratchDir, err := os.MkdirTemp("", "fishhawk-antigravity-version-")
	if err != nil {
		return "unknown"
	}
	defer func() { _ = os.RemoveAll(scratchDir) }()

	cmd := cmdFn(probeCtx, c.cfg.Binary, "--version")
	procgroup.Harden(cmd, killGrace)
	cmd.Dir = scratchDir
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = appendEnvOverride(cmd.Env, "AGY_CLI_DISABLE_AUTO_UPDATE", "true")
	out, err := cmd.Output()
	if err != nil {
		return "unknown"
	}
	for _, line := range strings.Split(string(out), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return "unknown"
}

// ProbeVersion exposes the underlying Client's CLI version probe on Reviewer
// for the server's pre-dispatch agent_version semver check.
func (r *Reviewer) ProbeVersion(ctx context.Context) string {
	return r.client.ProbeVersion(ctx)
}

func isBinaryMissing(err error) bool {
	if errors.Is(err, exec.ErrNotFound) {
		return true
	}
	return strings.Contains(err.Error(), "executable file not found") ||
		strings.Contains(err.Error(), "no such file or directory")
}
