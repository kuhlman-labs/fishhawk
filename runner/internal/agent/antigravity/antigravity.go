// Package antigravity adapts Google's Antigravity CLI (`agy`) to the runner's
// agent.Invoker interface (ADR-162 D1–D3, E120.3 / #6093), mirroring the
// sibling adapters in runner/internal/agent/claudecode and
// runner/internal/agent/codex.
//
// The adapter spawns `agy --print "" --input-format stream-json --output-format
// stream-json --dangerously-skip-permissions --disable-slash-commands` (with
// optional `--model`, `--effort`, `--json-schema`, `--resume`, and
// `--settings '{"modelProvider":"gemini"}'` when GEMINI_API_KEY is supplied)
// and delivers the prompt over stdin as one NDJSON line:
//
//	{"event":"user","message":{"content":"<prompt>"}}
//
// followed by immediate stdin EOF. Every spawn forces
// AGY_CLI_DISABLE_AUTO_UPDATE=true to prevent mid-run auto-update drift and
// stamps FISHHAWK_RUN_AGENT last.
//
// The flag set and stream-json event shapes are pinned against agy 1.5.25
// (ADR-162 D2). Usage is read from the authoritative cumulative `result.usage`
// block (last-wins), where `input_tokens` is fresh non-cached input,
// `cache_read_tokens` is separate cached input, and `output_tokens` already
// includes `thinking_tokens`. Per-step `step_update.usage` blocks drive
// mid-run heartbeats and budget checks without double-counting once `result`
// lands.
package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
)

// DefaultBinary is the executable name resolved against PATH when
// Invoker.Binary is empty (ADR-162 D1).
const DefaultBinary = "agy"

// geminiProviderSettings is the ephemeral inline settings JSON passed via
// `--settings` when GEMINI_API_KEY is supplied, selecting the Gemini API
// provider without writing to host config (ADR-162 D3).
const geminiProviderSettings = `{"modelProvider":"gemini"}`

// defaultHeartbeatInterval is the cadence of stage_progress liveness
// heartbeats written to Invocation.ProgressSink during an invocation (#580).
// Matches claudecode and codex so all three adapters present an identical
// liveness cadence to the runner.
const defaultHeartbeatInterval = 15 * time.Second

// Compile-time check that *Invoker satisfies agent.Invoker.
var _ agent.Invoker = (*Invoker)(nil)

// Invoker is the agent.Invoker implementation for the Antigravity CLI (`agy`).
type Invoker struct {
	// Binary is the executable name or absolute path. Empty means
	// DefaultBinary ("agy").
	Binary string

	// APIKey is forwarded as GEMINI_API_KEY to the child together with
	// `--settings '{"modelProvider":"gemini"}'`. Empty means the runner did
	// not supply an API key and relies on local host Google Account login
	// (omitting both GEMINI_API_KEY overlay and `--settings`; ADR-162 D3).
	APIKey string

	// Cmd builds the *exec.Cmd. Defaults to exec.CommandContext;
	// overridable by tests to redirect to a fake binary.
	Cmd func(ctx context.Context, name string, args ...string) *exec.Cmd

	// Now returns the current time. Defaults to time.Now().UTC;
	// overridable for deterministic event timestamps in tests.
	Now func() time.Time

	// HeartbeatInterval is the cadence of stage_progress liveness
	// heartbeats written to Invocation.ProgressSink during an
	// invocation (#580). Zero means defaultHeartbeatInterval (15s).
	HeartbeatInterval time.Duration

	// TraceLineMaxBytes is the retained-content cap handed to the trace-line
	// reader (#3020). Zero — the production value — selects
	// agent.MaxTraceLineBytes (16 MiB). Test seam.
	TraceLineMaxBytes int

	// TraceStream, when non-nil, wraps the child's stdout before the
	// trace-line reader consumes it (#3020). Test seam.
	TraceStream func(io.Reader) io.Reader
}

// traceStream applies the TraceStream seam, defaulting to the identity.
func (i *Invoker) traceStream(r io.Reader) io.Reader {
	if i.TraceStream != nil {
		return i.TraceStream(r)
	}
	return r
}

// New returns an Invoker configured to use the system `agy` binary with the
// given GEMINI_API_KEY (empty for local Google Account login).
func New(apiKey string) *Invoker {
	return &Invoker{APIKey: apiKey}
}

// Invoke runs the Antigravity CLI under the given Invocation and returns the
// captured trace. The returned error is non-nil only on failure — Result.OK is
// the canonical success signal so callers can treat Result as the source of
// truth even on error.
func (i *Invoker) Invoke(ctx context.Context, inv agent.Invocation) (agent.Result, error) {
	binary := i.Binary
	if binary == "" {
		binary = DefaultBinary
	}
	cmdFn := i.Cmd
	if cmdFn == nil {
		cmdFn = exec.CommandContext
	}
	now := i.now

	if inv.Budget.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, inv.Budget.Timeout)
		defer cancel()
	}

	res := agent.Result{
		Events: []agent.Event{
			{
				Kind:      "invocation_start",
				Timestamp: now(),
				Payload: agent.MakePayload(map[string]string{
					"agent":  "antigravity",
					"run_id": inv.RunID,
					"stage":  inv.Stage,
				}),
			},
		},
	}

	stdinPayload, err := marshalUserPrompt(inv.Prompt)
	if err != nil {
		return res, fmt.Errorf("antigravity: marshal prompt: %w", err)
	}

	// Flag rationale (pinned against agy 1.5.25, ADR-162 D2–D3):
	//
	//   --print ""                   — headless print mode; the explicit empty
	//                                  argument keeps --print from consuming
	//                                  --input-format as a positional prompt.
	//   --input-format stream-json   — read the user prompt as an NDJSON line
	//                                  on stdin, avoiding OS E2BIG limits on
	//                                  large prompts.
	//   --output-format stream-json  — emit one NDJSON event per line on stdout
	//                                  (init, step_update, result).
	//   --dangerously-skip-permissions
	//                                — non-interactive stage execution; no
	//                                  human is present to answer tool prompts.
	//   --disable-slash-commands     — prevent slash-command / skill expansion
	//                                  inside stage prompts.
	args := []string{
		"--print", "",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--dangerously-skip-permissions",
		"--disable-slash-commands",
	}
	if inv.Model != "" {
		args = append(args, "--model", inv.Model)
	}
	if inv.ReasoningEffort != "" {
		args = append(args, "--effort", inv.ReasoningEffort)
	}
	if inv.JSONSchema != "" {
		args = append(args, "--json-schema", inv.JSONSchema)
	}
	if inv.ResumeSessionID != "" {
		args = append(args, "--resume", inv.ResumeSessionID)
	}
	if i.APIKey != "" {
		args = append(args, "--settings", geminiProviderSettings)
	}

	spawnName, spawnArgs := agent.WrapArgv(inv.ExecWrapper, binary, args)
	cmd := cmdFn(ctx, spawnName, spawnArgs...)
	cmd.Dir = inv.WorkingDir

	// Put the child in its own process group so a budget/timeout kill reaps
	// agy AND its internal language_server / shell grandchildren, preventing
	// leaked stdout descriptors from hanging the drain or cmd.Wait.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return killProcessGroup(cmd.Process)
	}

	// Compose child environment: seed from BaseEnv (or os.Environ when nil),
	// force AGY_CLI_DISABLE_AUTO_UPDATE=true (ADR-162 D1), overlay
	// GEMINI_API_KEY when non-empty (ADR-162 D3), layer Invocation.Env, and
	// stamp FISHHAWK_RUN_AGENT last (#3945).
	if cmd.Env == nil {
		if inv.BaseEnv != nil {
			cmd.Env = append([]string{}, inv.BaseEnv...)
		} else {
			cmd.Env = os.Environ()
		}
	}
	cmd.Env = agent.AppendEnvOverride(cmd.Env, "AGY_CLI_DISABLE_AUTO_UPDATE", "true")
	if i.APIKey != "" {
		cmd.Env = agent.AppendEnvOverride(cmd.Env, "GEMINI_API_KEY", i.APIKey)
	}
	for k, v := range inv.Env {
		if k == "" {
			continue
		}
		cmd.Env = agent.AppendEnvOverride(cmd.Env, k, v)
	}
	cmd.Env = agent.WithRunAgentMarker(cmd.Env, inv.RunID)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return res, fmt.Errorf("antigravity: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return res, fmt.Errorf("antigravity: stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return res, fmt.Errorf("antigravity: stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		if isBinaryMissing(err) {
			return failureResult(res, now(), "A",
				fmt.Sprintf("agent binary not found: %s", binary),
				"binary_not_found",
			), agent.ErrBinaryNotFound
		}
		// Prompt travels on stdin, but large --json-schema or ExecWrapper args
		// can still hit E2BIG at fork/exec; classify consistently (#3408).
		if agent.IsArgListTooLong(err) {
			return res, fmt.Errorf("%w: prompt %d bytes, argv %d bytes (%s): %v",
				agent.ErrPromptTooLarge, len(inv.Prompt), agent.ArgvBytes(append([]string{spawnName}, spawnArgs...)), binary, err)
		}
		return res, fmt.Errorf("antigravity: start: %w", err)
	}

	// Write the single NDJSON user prompt line and close stdin immediately.
	// Writing concurrently avoids blocking if a large prompt exceeds the pipe
	// buffer while the child starts emitting stdout or exits early (e.g.
	// missing --resume conversation).
	stdinDone := make(chan struct{})
	go func() {
		defer close(stdinDone)
		_, _ = stdinPipe.Write(stdinPayload)
		_ = stdinPipe.Close()
	}()

	// Drain stderr concurrently to avoid pipe-buffer deadlocks.
	var stderrBuf bytes.Buffer
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(&stderrBuf, stderr)
	}()

	var (
		tokensUsed           int
		inputTokens          int
		cacheReadInputTokens int
		outputTokens         int
		sawResultUsage       bool

		stepInputTokens     int
		stepCacheReadTokens int
		stepOutputTokens    int

		model            string
		sawInit          bool
		sessionID        string
		structuredOutput []byte
		lastResult       *resultInfo
		budgetHit        bool
	)

	var (
		progMu   sync.Mutex
		turns    int
		lastKind string
	)
	start := now()

	var (
		hbDone    chan struct{}
		hbStopped chan struct{}
	)
	if inv.ProgressSink != nil {
		interval := i.HeartbeatInterval
		if interval <= 0 {
			interval = defaultHeartbeatInterval
		}
		hbDone = make(chan struct{})
		hbStopped = make(chan struct{})
		go func() {
			defer close(hbStopped)
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-hbDone:
					return
				case <-ticker.C:
					progMu.Lock()
					t, tok, lk := turns, tokensUsed, lastKind
					progMu.Unlock()
					_, _ = fmt.Fprintf(inv.ProgressSink,
						`{"event":"stage_progress","elapsed_seconds":%d,"turns":%d,"tokens_so_far":%d,"last_event_kind":%q}`+"\n",
						int(now().Sub(start).Seconds()), t, tok, lk)
				}
			}
		}()
	}

	reader := agent.NewTraceLineReader(i.traceStream(stdout), i.TraceLineMaxBytes)
	for reader.Scan() {
		// Never interpret a truncated line (#3020): a truncated prefix can
		// itself be valid JSON carrying fabricated usage or state.
		if reader.Truncated() {
			res.Events = append(res.Events, agent.Event{
				Kind:      "trace_line_truncated",
				Timestamp: now(),
				Payload: agent.MakePayload(map[string]any{
					"original_bytes": reader.OriginalBytes(),
					"retained_bytes": reader.RetainedBytes(),
					"run_id":         inv.RunID,
					"stage":          inv.Stage,
				}),
			})
			continue
		}
		line := append([]byte(nil), reader.Bytes()...)
		ev, info := parseLine(line, now())
		if info.IsInit {
			sawInit = true
		}
		if info.Model != "" {
			model = info.Model
		}
		if info.SessionID != "" {
			sessionID = info.SessionID
		}
		if len(info.StructuredOutput) > 0 {
			structuredOutput = info.StructuredOutput
		}
		if info.Result != nil {
			lastResult = info.Result
		}
		res.Events = append(res.Events, ev)

		progMu.Lock()
		turns++
		lastKind = ev.Kind
		var curTokens int
		switch {
		case info.Result != nil && info.HasUsage:
			// Authoritative cumulative usage from terminal result (last-wins,
			// ADR-162 D2). Overwrites any running per-step totals so step
			// updates and result.usage are never double-counted.
			sawResultUsage = true
			inputTokens = info.InputTokens
			cacheReadInputTokens = info.CacheReadInputTokens
			outputTokens = info.OutputTokens
			tokensUsed = inputTokens + cacheReadInputTokens + outputTokens
			curTokens = tokensUsed
		case info.HasStepUsage && !sawResultUsage:
			// Running mid-run total from per-step updates for heartbeats and
			// budget enforcement before the terminal result arrives.
			stepInputTokens += info.InputTokens
			stepCacheReadTokens += info.CacheReadInputTokens
			stepOutputTokens += info.OutputTokens
			inputTokens = stepInputTokens
			cacheReadInputTokens = stepCacheReadTokens
			outputTokens = stepOutputTokens
			tokensUsed = inputTokens + cacheReadInputTokens + outputTokens
			curTokens = tokensUsed
		default:
			curTokens = tokensUsed
		}
		progMu.Unlock()

		if (info.HasUsage || info.HasStepUsage) && inv.Budget.MaxTokens > 0 && curTokens > inv.Budget.MaxTokens {
			budgetHit = true
			_ = killProcessGroup(cmd.Process)
			break
		}
	}
	readErr := reader.Err()

	if hbDone != nil {
		close(hbDone)
		<-hbStopped
	}

	_, _ = io.Copy(io.Discard, stdout)
	<-stderrDone
	<-stdinDone

	if stderrBuf.Len() > 0 {
		res.Events = append(res.Events, agent.Event{
			Kind:      "stderr",
			Timestamp: now(),
			Payload: agent.MakePayload(map[string]string{
				"text": stderrBuf.String(),
			}),
		})
	}

	waitErr := cmd.Wait()

	// Fall back to inv.Model when init.model was omitted on a started session.
	if model == "" && sawInit && inv.Model != "" {
		model = inv.Model
	}

	res.TokensUsed = tokensUsed
	res.InputTokens = inputTokens
	res.CacheReadInputTokens = cacheReadInputTokens
	res.OutputTokens = outputTokens
	res.Model = model
	res.SessionID = sessionID
	res.StructuredOutput = structuredOutput

	switch {
	case budgetHit:
		return failureResult(res, now(), "A",
			fmt.Sprintf("token budget exceeded: used %d, max %d", tokensUsed, inv.Budget.MaxTokens),
			"budget_exceeded",
		), agent.ErrBudgetExceeded

	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return failureResult(res, now(), "A",
			fmt.Sprintf("agent timeout after %s", inv.Budget.Timeout),
			"timeout",
		), agent.ErrTimeout

	case isSessionResumeFailed(inv.ResumeSessionID, lastResult, tokensUsed, stderrBuf.String()):
		detail := fmt.Sprintf("antigravity could not resume conversation %s (%s): %v",
			inv.ResumeSessionID, resumeErrorDetail(lastResult, stderrBuf.String()), waitErr)
		return failureResult(res, now(), "A", "session resume failed: "+detail, "session_resume_failed"),
			fmt.Errorf("%w: %s", agent.ErrSessionResumeFailed, detail)

	case waitErr != nil:
		return failureResult(res, now(), "A",
			fmt.Sprintf("agent exited with error: %v", waitErr),
			"agent_error",
		), fmt.Errorf("%w: %v", agent.ErrAgentFailed, waitErr)

	case readErr != nil:
		return failureResult(res, now(), "A",
			fmt.Sprintf("trace stream read error: %v", readErr),
			"trace_stream_read",
		), fmt.Errorf("%w: %v", agent.ErrTraceStreamRead, readErr)

	case lastResult != nil && strings.EqualFold(lastResult.Status, "ERROR"):
		reason := strings.TrimSpace(lastResult.ErrorText)
		if reason == "" {
			reason = "antigravity reported terminal result status ERROR"
		}
		return failureResult(res, now(), "A",
			fmt.Sprintf("agent returned error result: %s", reason),
			"agent_error",
		), fmt.Errorf("%w: %s", agent.ErrAgentFailed, reason)
	}

	res.OK = true
	res.Events = append(res.Events, agent.Event{
		Kind:      "invocation_end",
		Timestamp: now(),
		Payload:   agent.MakePayload(map[string]any{"outcome": "ok", "tokens_used": tokensUsed}),
	})
	return res, nil
}

func (i *Invoker) now() time.Time {
	if i.Now != nil {
		return i.Now()
	}
	return time.Now().UTC()
}

// marshalUserPrompt encodes the single NDJSON user-message input line expected
// by `agy --input-format stream-json` (ADR-162 D2).
func marshalUserPrompt(prompt string) ([]byte, error) {
	type userMsg struct {
		Content string `json:"content"`
	}
	type userEvent struct {
		Event   string  `json:"event"`
		Message userMsg `json:"message"`
	}
	b, err := json.Marshal(userEvent{
		Event:   "user",
		Message: userMsg{Content: prompt},
	})
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// killProcessGroup sends SIGKILL to the entire process group led by p.
func killProcessGroup(p *os.Process) error {
	if p == nil {
		return nil
	}
	return syscall.Kill(-p.Pid, syscall.SIGKILL)
}

func failureResult(res agent.Result, ts time.Time, category, reason, outcome string) agent.Result {
	res.OK = false
	res.FailureCategory = category
	res.FailureReason = reason
	res.Events = append(res.Events, agent.Event{
		Kind:      "invocation_end",
		Timestamp: ts,
		Payload: agent.MakePayload(map[string]string{
			"outcome": outcome,
			"reason":  reason,
		}),
	})
	return res
}

type usageBlock struct {
	InputTokens     int `json:"input_tokens"`
	OutputTokens    int `json:"output_tokens"`
	ThinkingTokens  int `json:"thinking_tokens"`
	CacheReadTokens int `json:"cache_read_tokens"`
	TotalTokens     int `json:"total_tokens"`
}

type resultInfo struct {
	Status    string
	ErrorText string
	NumTurns  int
}

type lineInfo struct {
	IsInit               bool
	Model                string
	SessionID            string
	StructuredOutput     []byte
	InputTokens          int
	CacheReadInputTokens int
	OutputTokens         int
	HasUsage             bool
	HasStepUsage         bool
	Result               *resultInfo
}

// parseLine parses one NDJSON line from `agy --output-format stream-json` into
// an agent.Event and structured lineInfo. Non-JSON lines degrade fail-open to
// kind=raw so trace bytes are never lost.
func parseLine(line []byte, ts time.Time) (agent.Event, lineInfo) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return agent.Event{Kind: "raw", Timestamp: ts}, lineInfo{}
	}

	var meta struct {
		Event          string `json:"event"`
		ConversationID string `json:"conversation_id"`
		Init           *struct {
			Model string `json:"model"`
		} `json:"init"`
		StepUpdate *struct {
			ConversationID string      `json:"conversation_id"`
			StepType       string      `json:"step_type"`
			Usage          *usageBlock `json:"usage"`
		} `json:"step_update"`
		Result *struct {
			ConversationID   string          `json:"conversation_id"`
			Status           string          `json:"status"`
			Error            string          `json:"error"`
			NumTurns         int             `json:"num_turns"`
			StructuredOutput json.RawMessage `json:"structured_output"`
			Usage            *usageBlock     `json:"usage"`
		} `json:"result"`
	}
	if err := json.Unmarshal(trimmed, &meta); err != nil {
		return agent.Event{
			Kind:      "raw",
			Timestamp: ts,
			Payload:   agent.MakePayload(map[string]string{"text": string(trimmed)}),
		}, lineInfo{}
	}

	kind := meta.Event
	if kind == "" {
		kind = "raw"
	}

	var info lineInfo
	info.SessionID = meta.ConversationID

	switch meta.Event {
	case "init":
		info.IsInit = true
		if meta.Init != nil && meta.Init.Model != "" {
			info.Model = meta.Init.Model
		}
	case "step_update":
		if meta.StepUpdate != nil {
			if meta.StepUpdate.ConversationID != "" {
				info.SessionID = meta.StepUpdate.ConversationID
			}
			if u := meta.StepUpdate.Usage; u != nil {
				in, cr, out := normalizeUsage(u)
				if in+cr+out > 0 {
					info.InputTokens = in
					info.CacheReadInputTokens = cr
					info.OutputTokens = out
					info.HasStepUsage = true
				}
			}
		}
	case "result":
		if meta.Result != nil {
			if meta.Result.ConversationID != "" {
				info.SessionID = meta.Result.ConversationID
			}
			info.Result = &resultInfo{
				Status:    meta.Result.Status,
				ErrorText: meta.Result.Error,
				NumTurns:  meta.Result.NumTurns,
			}
			if so := bytes.TrimSpace(meta.Result.StructuredOutput); len(so) > 0 && !bytes.Equal(so, []byte("null")) {
				info.StructuredOutput = append([]byte(nil), so...)
			}
			if u := meta.Result.Usage; u != nil {
				in, cr, out := normalizeUsage(u)
				if in+cr+out > 0 {
					info.InputTokens = in
					info.CacheReadInputTokens = cr
					info.OutputTokens = out
					info.HasUsage = true
				}
			}
		}
	}

	return agent.Event{
		Kind:      kind,
		Timestamp: ts,
		Payload:   json.RawMessage(trimmed),
	}, info
}

// normalizeUsage maps agy's usageBlock into Fishhawk's cache-exclusive buckets
// (ADR-162 D2): input_tokens is already fresh (cache-exclusive),
// cache_read_tokens is reported separately, and output_tokens already includes
// thinking_tokens (so thinking_tokens is not re-added). Negative values are
// clamped to zero.
func normalizeUsage(u *usageBlock) (freshInput, cacheRead, output int) {
	if u.InputTokens > 0 {
		freshInput = u.InputTokens
	}
	if u.CacheReadTokens > 0 {
		cacheRead = u.CacheReadTokens
	}
	if u.OutputTokens > 0 {
		output = u.OutputTokens
	}
	return freshInput, cacheRead, output
}

// isSessionResumeFailed classifies agy's missing-conversation resume failure
// into agent.ErrSessionResumeFailed (ADR-162 D2): requires a resumed spawn,
// terminal result status ERROR with 0 turns and 0 usage, and the conversation
// not-found error fingerprint in result.error or stderr.
func isSessionResumeFailed(resumeID string, res *resultInfo, tokensUsed int, stderr string) bool {
	if resumeID == "" || res == nil {
		return false
	}
	if !strings.EqualFold(res.Status, "ERROR") || res.NumTurns != 0 || tokensUsed != 0 {
		return false
	}
	return hasConversationNotFound(res.ErrorText) || hasConversationNotFound(stderr)
}

func hasConversationNotFound(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, `conversation "`) && strings.Contains(low, `" not found`)
}

func resumeErrorDetail(res *resultInfo, stderr string) string {
	if res != nil && strings.TrimSpace(res.ErrorText) != "" {
		return strings.TrimSpace(res.ErrorText)
	}
	return strings.TrimSpace(stderr)
}

func isBinaryMissing(err error) bool {
	if errors.Is(err, exec.ErrNotFound) {
		return true
	}
	return strings.Contains(err.Error(), "executable file not found") ||
		strings.Contains(err.Error(), "no such file or directory")
}
