// Package agent defines the abstraction the runner uses to invoke a
// coding agent (Claude Code in v0; pluggable for v1+) and capture
// its execution as an ordered stream of trace events.
//
// The runner is agent-agnostic: it speaks this package's Invoker
// interface and never imports Claude Code internals directly. The
// concrete adapter for Claude Code lives in
// runner/internal/agent/claudecode.
//
// Trace event vocabulary aligns with docs/ARCHITECTURE.md §5.3. The
// bundling step (E5.3) consumes Result.Events to produce the signed
// trace bundle that ships to the backend.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"syscall"
	"time"
)

// Invocation is everything an Invoker needs for a single stage run.
// The runner constructs this from the workflow spec, the stage
// definition, and the resolved inputs (issue body, prior-stage
// artifact, etc.).
type Invocation struct {
	// RunID and Stage are carried through so trace events can be
	// tagged and correlated server-side.
	RunID string
	Stage string

	// Prompt is the constructed text the runner hands the agent.
	// Construction lives outside this package — by the time the
	// Invoker sees the prompt, every variable is already
	// substituted.
	Prompt string

	// WorkingDir is the customer's checked-out repo. The agent runs
	// with this as its CWD; relative paths in tool calls resolve
	// here. The agent must NOT escape this directory; enforcement
	// is via OS sandboxing in v0.x, not v0.
	WorkingDir string

	// Budget bounds the agent's resource consumption. Zero values
	// mean "no limit from this layer" — the runner sets sensible
	// defaults; the workflow spec can override them per stage.
	Budget Budget

	// BaseEnv, when non-nil, REPLACES the os.Environ() seed for the
	// child process env: adapters seed cmd.Env from exactly these
	// "KEY=value" entries instead of inheriting the runner's full
	// environment. The API-key overlay and the Env overlays below
	// still apply on top, in the existing order, so the model key
	// keeps working. A NIL BaseEnv preserves today's
	// inherit-parent-env behavior byte-for-byte; a non-nil EMPTY
	// slice means "start from an empty env" — the default-deny
	// posture, in which the child receives the run-agent marker
	// (RunAgentEnvVar, stamped last by every adapter, #3945) and
	// nothing else.
	//
	// As a SEAM contract the nil case above remains exactly as
	// specified. What changed is who sets the field: the runner now
	// seeds BaseEnv on EVERY stage — runner/internal/acceptenv for
	// the acceptance stage (ADR-050 / #1535) and
	// runner/internal/agentenv for every other stage (#2894) — so a
	// spawn that inherits the runner's full environment is no longer
	// a path the runner takes. #2894 closed that asymmetry: the
	// implement/plan/review agent was the one subprocess class with
	// no env allow-list, and it therefore saw the ambient operator
	// bearer FISHHAWK_API_TOKEN. A nil BaseEnv now means only "this
	// caller composed no env", which in-tree is the local replay /
	// test path.
	//
	// It applies only at the seed point: a Cmd builder that pre-sets
	// a non-nil cmd.Env (the test seam) keeps its env, exactly as
	// with the os.Environ() seed today. Adapters must not mutate the
	// slice.
	BaseEnv []string

	// Env carries additional environment variables to layer onto
	// the child process. The harness seeds the child env from
	// os.Environ() (or BaseEnv when non-nil) first, then overlays
	// these; later keys win. Used by the runner (E19.8 / #348) to
	// pass the MCP token + backend URL so the agent can call the
	// Fishhawk MCP server mid-execution. Empty / nil is fine — the
	// child inherits the seed env unchanged.
	Env map[string]string

	// Model is the resolved implement model id the backend chose via the
	// implement-model resolution ladder (#1013), carried on the prompt
	// response and threaded here by the runner. A non-empty value is passed to
	// the agent CLI as its model-override flag (`--model <Model>`); an EMPTY
	// value (the common case — no plan recommendation, no spec executor.model,
	// no operator override, no deployment default) appends NO flag, so the
	// adapter spawns the agent on its built-in default exactly as today,
	// byte-for-byte. Adapters MUST treat empty as "omit the flag".
	Model string

	// ReasoningEffort is the resolved reasoning-effort level (low|medium|high|
	// xhigh|max) for this stage, declared by the workflow spec's
	// executor.reasoning_effort and carried on the prompt response (#3896). A
	// non-empty value is passed through verbatim to the agent CLI's effort
	// override — claudecode `--effort <e>`, codex `-c model_reasoning_effort=<e>`
	// — and the CLI rejects a level the model does not support. An EMPTY value
	// (the common case) appends NO flag, so the adapter spawns the agent on its
	// built-in default effort, byte-for-byte as today. Adapters MUST treat empty
	// as "omit the flag".
	ReasoningEffort string

	// JSONSchema is an optional structured-output schema (#1325): the verbatim
	// JSON Schema text the agent's terminal output must conform to. When
	// non-empty the claudecode adapter passes it to the CLI's --json-schema
	// flag, which constrains the model's structured_output object and surfaces
	// it on Result.StructuredOutput. The runner populates this ONLY for the
	// plan stage (with a CLI-subset-compatible derivation of the standard_v1
	// schema) so a schema-invalid plan SHAPE becomes (near-)impossible rather
	// than the auto-retried norm. An EMPTY value appends NO flag, so the spawn
	// is byte-identical to today's behavior — the feature is gated entirely on
	// this field being non-empty. Honored only by the claudecode backend; a
	// documented graceful no-op on any other backend (the field is ignored and
	// StructuredOutput stays nil).
	JSONSchema string

	// ResumeSessionID, when non-empty, asks the agent CLI to RESUME the
	// recorded session with that id and send Prompt as the next turn of it,
	// instead of starting a fresh conversation (#4089): the runner sets it on
	// an operator fix-up pass so the implement agent's context carries over
	// and only the delta turn is sent. The claudecode adapter appends
	// `--resume <id>`; a resumed spawn the CLI refuses before any model call
	// (no such session) fails with ErrSessionResumeFailed so the caller can
	// fall back to a fresh spawn. An EMPTY value appends NO flag, so the
	// spawn is byte-identical to today's behavior. Honored only by the
	// claudecode backend, like JSONSchema; any other backend ignores it and
	// spawns fresh.
	ResumeSessionID string

	// ExecWrapper, when non-empty, is an OS-level confinement wrapper the
	// adapter execs INSTEAD of the agent binary: the process name becomes
	// ExecWrapper[0] and the argv is ExecWrapper[1:] ++ [binary] ++ args
	// (see WrapArgv — both adapters route through it so they cannot
	// drift). The wrapper must enclose the WHOLE process tree (the runner
	// wires runner/internal/netsandbox's `sandbox-exec -p <profile>` here
	// at two consumers: the acceptance stage's composed profile, #3393 /
	// #4855, and the signal-only SignalProfile() on every implement-stage
	// spawn — implement, fix-up, conflict resolution — #4858), so adapters
	// MUST NOT reorder, drop, or interpolate it, and everything
	// downstream — cmd.Dir, env composition, Setpgid, the kill-tree, the
	// out-of-tree detector — is unchanged: the wrapped process is still
	// the direct child and group leader. Nil / empty is byte-identical to
	// today's spawn.
	ExecWrapper []string

	// ProgressSink receives single-line JSON stage_progress
	// heartbeats emitted at a fixed cadence during the invocation
	// (#580). Each line is a complete `{"event":"stage_progress",...}`
	// JSON object terminated by '\n' carrying coarse, structural
	// liveness metadata (elapsed seconds, turn count, tokens-so-far,
	// last event kind) — never agent payload text, so it has no
	// redaction exposure. The runner wires this to its logSink (the
	// structured stderr stream the fishhawk-mcp relay forwards as
	// progress notifications). Heartbeats are written ONLY here, never
	// appended to Result.Events, so the signed trace bundle is
	// unchanged. A nil ProgressSink disables heartbeats entirely
	// (zero writes), preserving the pre-#580 behavior and tests.
	ProgressSink io.Writer
}

// Budget caps an agent invocation. Per MVP_SPEC §4.2 (`budget`
// block) v0 budgets are advisory. The harness enforces them anyway:
// a hard cap is more useful than a polite warning when it's burning
// money.
type Budget struct {
	// MaxTokens is the cap on total tokens (input + output)
	// reported by the agent. The harness terminates the agent
	// when it exceeds the cap.
	MaxTokens int

	// Timeout is the wall-clock cap on the invocation.
	Timeout time.Duration
}

// Result is what the harness produces for a single Invoke call.
// OK distinguishes clean completion from any kind of failure;
// FailureCategory maps to MVP_SPEC §6 (always 'A' — agent failure —
// for anything originating in this package).
type Result struct {
	OK              bool
	FailureCategory string
	FailureReason   string

	// Events is the captured trace, in order. The first event is
	// always kind=invocation_start; the last is invocation_end.
	// Bundling (E5.3) wraps these with manifest/trailer events.
	Events []Event

	// TokensUsed is the agent-reported token total when known
	// (Claude Code emits a final result event with usage). Zero
	// when the agent didn't report or didn't get that far.
	TokensUsed int

	// InputTokens and OutputTokens split TokensUsed into the
	// prompt-side and completion-side counts the agent reported.
	// They feed the GenAI-semconv observability spans
	// (gen_ai.usage.input_tokens / output_tokens) and the backend
	// cost rollup, which prices input and output at different rates.
	// Both are cumulative across in-driver retries, exactly like
	// TokensUsed, so cost stays honest when a retry doubles spend.
	// Zero when the agent didn't report usage — reporting token usage
	// is part of the Invoker contract (see Invoker), and the backend
	// records a 0/0 split downstream as known_usage=false rather than a
	// silent $0 (#682). claudecode, the sole current backend, always
	// populates these from the result event, so it records
	// known_usage=true.
	InputTokens  int
	OutputTokens int

	// CacheReadInputTokens and CacheWriteInputTokens split out the
	// prompt-cache portions of the input side (ADR-044 / #1349), so the
	// backend can price cache reads at the family discount and cache
	// writes at the premium rather than at the flat input rate. They follow
	// the same cache-exclusive normalization contract as InputTokens:
	// InputTokens carries FRESH (cache-exclusive) input, CacheReadInputTokens
	// the cache-served (read) portion, and CacheWriteInputTokens the
	// cache-creation (write) portion. Both are cumulative across in-driver
	// retries, exactly like InputTokens/OutputTokens, so cost stays honest
	// when a retry doubles spend. A backend that cannot surface cache usage
	// leaves them zero, which the backend prices as no cache — fully
	// back-compatible (CostWithCache(model, in, 0, 0, out) reduces to the
	// flat Cost(model, in, out)).
	CacheReadInputTokens  int
	CacheWriteInputTokens int

	// Model is the resolved model id the agent reported (the `model`
	// field on Claude Code's assistant/result events), e.g.
	// "claude-opus-4-8". Pinned for cost pricing and reproducibility
	// (G6): the same model id keys pricing.Cost and is recorded on
	// the run/audit trail. Empty when the agent didn't surface it.
	Model string

	// SessionID is the agent CLI's session id for this invocation (the
	// top-level `session_id` on Claude Code's stream-json events), the
	// handle a later invocation passes back as Invocation.ResumeSessionID
	// (#4089). Like Model it is the latest non-empty value seen across
	// in-driver retries, so after a thinking-block retry it names the
	// fresh attempt's session. Empty when the agent didn't surface one;
	// only the claudecode backend populates it. On a failed resume the CLI
	// echoes the REQUESTED id here, so a caller must not record a session
	// from a Result whose OK is false.
	SessionID string

	// APIErrorStatus is the terminal result event's api_error_status when a
	// 5xx external-API error (e.g. 529 overloaded) killed the invocation with
	// the agent's in-run retries exhausted; 0 otherwise. It is lifted onto the
	// Result (paired with agent.ErrExternalAPI) so the runner_completed event
	// and the operator next_actions hint can name the real upstream cause
	// instead of flattening it to a generic category-A agent error. Only the
	// claudecode backend populates this.
	APIErrorStatus int

	// StructuredOutput is the schema-guaranteed object the agent emitted
	// when the invocation carried a structured-output schema (#1325): the
	// raw JSON bytes of the terminal result event's top-level
	// `structured_output` field. The runner adopts it as the plan artifact
	// when present. NIL when the invocation carried no JSONSchema, the
	// backend does not support structured output, or the model did not /
	// could not conform — which is the documented fallback trigger (the
	// runner then keeps the agent-written file and runs the
	// TryCoerce+validate path). Only the claudecode backend ever populates
	// this.
	StructuredOutput []byte
}

// Event is one entry in the captured trace. Kind is the discriminant
// for Payload's shape; bundling treats Payload as opaque bytes so
// we can evolve event schemas independently of the trace format.
type Event struct {
	Kind      string          `json:"kind"`
	Timestamp time.Time       `json:"ts"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// Invoker runs an agent and produces a Result. Implementations are
// agent-specific; the runner wires whichever Invoker matches the
// workflow stage's `executor.agent` value.
//
// Reporting token usage is part of the contract: an implementation
// that can surface usage MUST populate Result.InputTokens/OutputTokens
// (and Model). A backend that cannot report usage leaves the token
// fields zero, and the backend cost rollup records that bundle as
// known_usage=false at usd=0 rather than a silent $0 (#682). claudecode
// is the only current backend and always reports usage.
//
// Cache usage is OPTIONAL (ADR-044 / #1349): a backend that can surface
// the prompt-cache split SHOULD populate
// Result.CacheReadInputTokens/CacheWriteInputTokens (with InputTokens
// normalized to the cache-exclusive fresh portion); a backend that cannot
// leaves them zero, which the backend prices as no cache — fully
// back-compatible with the flat input rate.
type Invoker interface {
	Invoke(ctx context.Context, inv Invocation) (Result, error)
}

// Errors callers may want to switch on. All concrete failures wrap
// one of these.
var (
	ErrAgentFailed    = errors.New("agent: agent failed")
	ErrBudgetExceeded = errors.New("agent: budget exceeded")
	ErrTimeout        = errors.New("agent: timeout")
	ErrBinaryNotFound = errors.New("agent: binary not found")

	// ErrAgentThinkingBlock marks the transient interleaved-thinking
	// API 400 ("thinking/redacted_thinking blocks in the latest
	// assistant message cannot be modified") that kills long agent
	// runs at high turn counts. It is a peer sentinel — it does NOT
	// wrap ErrAgentFailed — so err_class classification stays
	// unambiguous. Downstream category-A handling keys off
	// Result.FailureCategory=="A" (still set on this path), not
	// errors.Is(ErrAgentFailed).
	ErrAgentThinkingBlock = errors.New("agent: api thinking-block 400")

	// ErrLoopDetected marks a no-progress / duplicate-action loop the
	// runner aborted: the agent emitted the same tool-call signature N
	// times in an unbroken consecutive run (see LoopDetector). Like
	// ErrAgentThinkingBlock it is a peer sentinel and does NOT wrap
	// ErrAgentFailed, so err_class classification stays unambiguous;
	// downstream category-A handling keys off Result.FailureCategory=="A"
	// (still set on this path). Unlike a thinking-block fault a loop is
	// NOT retried — re-running the same prompt would just loop again — so
	// it is returned on the first attempt with no in-driver retry.
	ErrLoopDetected = errors.New("agent: loop detected")

	// ErrExternalAPI marks a terminal external-API error that killed the
	// agent invocation with the agent's own in-run retries exhausted — a
	// 5xx api_error_status (e.g. 529 overloaded / 503 / 502 / 500) from
	// the model provider during an upstream incident, as during the
	// 2026-07-02 "Elevated errors on Opus 4.8" event. Like
	// ErrAgentThinkingBlock and ErrLoopDetected it is a peer sentinel and
	// does NOT wrap ErrAgentFailed, so err_class classification stays
	// unambiguous; downstream category-A handling keys off
	// Result.FailureCategory=="A" (still set on this path). The real
	// status code is carried on Result.APIErrorStatus and embedded in the
	// stable failure-reason phrase so the operator surface can name it
	// without trace archaeology.
	ErrExternalAPI = errors.New("agent: terminal external API error")

	// ErrAgentQuotaUnavailable marks a model-quota exhaustion (a usage /
	// rate cap): the agent exited non-zero having reached NO model call —
	// zero reported tokens and no model id seen — within a short wall-clock
	// bound of spawn, after runner-side init already succeeded. This is the
	// "cannot obtain model quota" fingerprint from run a75b0765 (#2085): a
	// capped account's post-init exit (~2s / 0 tokens) is indistinguishable
	// from a genuine transient crash (~11min / ~52000 tokens) only when both
	// collapse to a generic agent_failed, so a memoryless operator thrashes
	// doomed auto-retries against the wall. Like ErrAgentThinkingBlock,
	// ErrLoopDetected, and ErrExternalAPI it is a PEER sentinel and does NOT
	// wrap ErrAgentFailed, so err_class classification stays unambiguous;
	// downstream category-A handling keys off Result.FailureCategory=="A"
	// (still set on this path). No new Result field is needed (unlike
	// APIErrorStatus): the classification is carried entirely by the sentinel
	// plus the stable failure-reason phrase. It is NOT retried in-driver —
	// re-running the same prompt against an unreset cap would fail
	// identically.
	ErrAgentQuotaUnavailable = errors.New("agent: model quota unavailable")

	// ErrTraceStreamRead marks a genuine non-EOF I/O error reading the child
	// agent's trace stream — a fault on the stdout pipe itself, which line
	// truncation cannot absorb (an over-long line is now truncated and reading
	// continues; #3020). Like ErrAgentThinkingBlock, ErrLoopDetected,
	// ErrExternalAPI and ErrAgentQuotaUnavailable it is a PEER sentinel and
	// deliberately does NOT wrap ErrAgentFailed, so err_class classification is
	// unambiguous and the label names the READER rather than the agent
	// (err_class=trace_stream_read, not agent_failed). Downstream category-A
	// handling keys off Result.FailureCategory=="A" (still set on this path), so
	// stage retryability and the bundle signal are unchanged — only the label
	// moves off the agent.
	ErrTraceStreamRead = errors.New("agent: trace stream read failed")

	// ErrPromptTooLarge marks a spawn that the OS refused with E2BIG
	// ("argument list too long"): every adapter hands the whole prompt to the
	// child as ONE argv string, so a prompt past the per-string (Linux
	// MAX_ARG_STRLEN, 128 KiB) or total (macOS kern.argmax, 1 MiB) execve
	// limit dies at fork/exec before the agent sees a byte (#3408). Like the
	// sentinels above it is a PEER and does NOT wrap ErrAgentFailed, so
	// err_class classification stays unambiguous (prompt_too_large). It is
	// DETERMINISTIC — the same prompt fails the same way every time — so it is
	// never retried in-driver and the verify-fix loop does not spend its
	// second in-place attempt on it. Adapters wrap it with the prompt and
	// argv byte counts (ArgvBytes) so the cause is named, never a raw
	// fork/exec string.
	ErrPromptTooLarge = errors.New("agent: prompt exceeds the OS argument-size limit")

	// ErrSessionResumeFailed marks a RESUMED spawn (Invocation.ResumeSessionID
	// set) that the agent CLI refused before any model call because it could
	// not find the session — claude's `No conversation found with session ID`
	// exit (#4089). It is a PEER sentinel and does NOT wrap ErrAgentFailed, so
	// err_class classification stays unambiguous; Result.FailureCategory stays
	// "A". It is recoverable rather than terminal: the caller re-invokes the
	// same prompt fresh, without the resume id. Adapters classify it only when
	// the CLI's not-found marker is present, so a resumed spawn that dies with
	// zero tokens for any OTHER reason (a quota cap) keeps its own sentinel and
	// never triggers a doomed fresh re-spawn. Not retried in-driver.
	ErrSessionResumeFailed = errors.New("agent: session resume failed")

	// ErrAmendmentWaitExpired marks an agent the runner stopped because it
	// issued more than its bound of CONSECUTIVE sanctioned scope-amendment
	// wait-polls (GET .../scope-amendments?wait=30; see
	// DefaultAmendmentWaitPollLimit, #5412). The loop detector exempts that
	// poll (#1273), so without this bound an agent can wait on an undecided
	// amendment until the stage budget runs out. It is a PEER sentinel and
	// does NOT wrap ErrAgentFailed, so err_class classification stays
	// unambiguous. Unlike every other agent sentinel the adapter leaves
	// Result.FailureCategory EMPTY: the runner either parks the stage for
	// the pending amendment or stamps category C itself after the ADR-023
	// self-retry loop, so a wait-expired pass is never failed category A and
	// never self-retried. Not retried in-driver.
	ErrAmendmentWaitExpired = errors.New("agent: scope-amendment wait-poll bound exceeded")
)

// ArgvBytes returns the execve accounting size of args: the length of each
// string plus its NUL terminator. It is the number an E2BIG diagnostic should
// name alongside the prompt length, so the operator sees how far past the OS
// limit the spawn was.
func ArgvBytes(args []string) int {
	n := 0
	for _, a := range args {
		n += len(a) + 1
	}
	return n
}

// IsArgListTooLong reports whether err is the OS E2BIG spawn refusal.
// exec.Cmd.Start surfaces it as *fs.PathError{Op: "fork/exec"} wrapping a
// syscall.Errno, and errors.Is unwraps through PathError, so the test is a
// single errors.Is against syscall.E2BIG.
func IsArgListTooLong(err error) bool {
	return errors.Is(err, syscall.E2BIG)
}

// WrapArgv applies an Invocation.ExecWrapper to a spawn: with an empty
// wrapper it returns (binary, args) unchanged — byte-identical to today's
// spawn — and with a non-empty wrapper it returns (wrapper[0],
// wrapper[1:] ++ [binary] ++ args). args is appended verbatim, never
// interpolated into the wrapper, so a prompt carrying quotes or shell
// metacharacters rides through positionally. Shared by every adapter so
// the wrapper ordering lives in one place.
func WrapArgv(wrapper []string, binary string, args []string) (name string, argv []string) {
	if len(wrapper) == 0 {
		return binary, args
	}
	out := make([]string, 0, len(wrapper)+len(args))
	out = append(out, wrapper[1:]...)
	out = append(out, binary)
	out = append(out, args...)
	return wrapper[0], out
}

// MakePayload marshals v to a json.RawMessage or panics. Helper for
// adapters; payloads are constructed from typed Go values whose
// shapes we control, so a marshal failure is a programmer error.
func MakePayload(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic("agent: payload marshal: " + err.Error())
	}
	return b
}

// AppendEnvOverride returns env with every existing "key=" entry removed
// and a single "key=value" appended. A subprocess resolves a variable to
// the FIRST matching "NAME=..." entry in its environment, so a plain
// append onto os.Environ() would be silently shadowed by an inherited
// same-named value; stripping the prior entries first guarantees the
// override actually takes effect (#899). Mirrors the reference helper in
// backend/internal/codex (#898); shared here by both runner adapters
// (codex, claudecode) so the strip-then-append logic lives in one place.
//
// The result is built into a fresh slice (env[:0:0]) so the caller's
// backing array is never aliased or mutated — callers pass cmd.Env, which
// they continue to read after the call.
func AppendEnvOverride(env []string, key, value string) []string {
	prefix := key + "="
	out := env[:0:0]
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, prefix+value)
}

// RunAgentEnvVar is the dedicated run-agent marker (#3945): every runner
// agent spawn carries it, so a process can tell it is running inside a
// Fishhawk run agent's tree by its environment alone. It is the primary
// signal scripts/is-run-agent is to read once the operator-authored script
// half lands (#3947); until then nothing reads it.
//
// Consumers MUST treat ANY non-empty value as "this is a run agent". The
// value is the run id when the invocation carries one and "1" otherwise,
// so a consumer that keys on a specific value would miss a run-id-less
// spawn.
const RunAgentEnvVar = "FISHHAWK_RUN_AGENT"

// WithRunAgentMarker returns env with exactly one RunAgentEnvVar entry,
// positioned LAST: "FISHHAWK_RUN_AGENT=<runID>", or "FISHHAWK_RUN_AGENT=1"
// when runID is empty. Every adapter applies it after every other env
// overlay (the BaseEnv / os.Environ() seed, the API-key overlay and the
// Invocation.Env overlay), so neither an ambient value, a BaseEnv entry nor
// an Invocation.Env key can shadow or re-point it. Built on
// AppendEnvOverride, so any prior same-named entry is stripped and the
// caller's slice is never aliased.
func WithRunAgentMarker(env []string, runID string) []string {
	v := runID
	if v == "" {
		v = "1"
	}
	return AppendEnvOverride(env, RunAgentEnvVar, v)
}
