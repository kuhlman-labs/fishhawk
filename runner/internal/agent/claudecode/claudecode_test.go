package claudecode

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
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
)

// helperExit terminates the re-exec'd helper process, detaching os.Stderr
// first so the Go runtime's coverage exit hooks cannot contaminate the
// captured stream.
//
// A test binary linked with -cover registers emitMetaData as an exit hook
// (internal/coverage/cfile.InitHook); the hook is normally defused by
// testmain, which the helper never reaches because it os.Exits directly.
// When -coverpkg selects no package linked into THIS binary — exactly what
// the patch-scoped verify gate passes, since it restricts -coverpkg to the
// changed packages — the hook's meta-data list is empty and it prints
// "program not built with -cover" to stderr. The invoker faithfully records
// that as an extra `stderr` event, and every event-count assertion fails.
//
// Intentional helper stderr writes happen before their helperExit call, so
// the swap never suppresses transcript output the tests assert on.
func helperExit(code int) {
	if devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0); err == nil {
		os.Stderr = devnull
	}
	os.Exit(code)
}

// TestHelperProcess is the test-helper-process pattern from the Go
// stdlib: when invoked with GO_HELPER_PROCESS=1 set in env, this
// test pretends to be a `claude` binary and emits a canned
// stream-json transcript driven by additional env vars. The real
// tests then run the test binary itself with these env vars in
// place of the missing claude binary.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_HELPER_PROCESS") != "1" {
		return
	}
	defer helperExit(0)

	switch os.Getenv("HELPER_MODE") {
	case "happy":
		// Three event lines, last one carries usage so the
		// harness can populate Result.TokensUsed.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		fmt.Println(`{"type":"assistant","content":"hello"}`)
		fmt.Println(`{"type":"result","usage":{"input_tokens":42,"output_tokens":58}}`)
	case "budget":
		// Each line reports cumulative usage; the third trips a
		// caller-set 100-token budget.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		fmt.Println(`{"type":"assistant","usage":{"input_tokens":40,"output_tokens":40}}`)
		fmt.Println(`{"type":"assistant","usage":{"input_tokens":80,"output_tokens":80}}`)
		// Sleep to allow the harness time to kill us; if we exit
		// cleanly the test still validates that budget was hit.
		time.Sleep(200 * time.Millisecond)
	case "error":
		// A GENERIC agent crash that reached a model call and made progress
		// (a model id + non-zero token usage) before dying non-zero — the
		// realistic transient-crash shape (#2085 run a75b0765: ~52000 tokens).
		// The tokens>0 / model!="" progress signal is what keeps this on the
		// generic agent_error path and OFF the model-quota-unavailable
		// fingerprint (0 tokens + no model). See isQuotaUnavailable.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		fmt.Println(`{"type":"assistant","message":{"model":"claude-opus-4-8","usage":{"input_tokens":30,"output_tokens":12}}}`)
		fmt.Fprintln(os.Stderr, "agent: model rate-limited")
		helperExit(1)
	case "quota_unavailable":
		// Post-init exit having reached NO model call: only a system.init
		// event (which carries no model id), no assistant/result usage line
		// (so 0 tokens), then a non-zero exit — the model-quota-exhaustion
		// fingerprint (#2085). With a fast fake clock elapsed stays under the
		// wall-clock bound, so isQuotaUnavailable matches.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		fmt.Fprintln(os.Stderr, "cannot obtain model quota")
		helperExit(1)
	case "quota_model_seen":
		// Zero-token, fast, non-zero exit but WITH a model id surfaced (an
		// assistant event carrying model but no usage) — a model call WAS
		// reached, so model!="" and this must fall through to agent_error, not
		// quota. Isolates the model discriminator.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		fmt.Println(`{"type":"assistant","message":{"model":"claude-opus-4-8"}}`)
		fmt.Fprintln(os.Stderr, "agent crashed after first model turn")
		helperExit(1)
	case "external_api_529":
		// Emit a terminal result event carrying a 5xx api_error_status
		// (529 overloaded, the agent's in-run retries exhausted) then exit
		// non-zero — the terminal external-API incident path.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		fmt.Println(`{"type":"result","subtype":"error","is_error":true,"api_error_status":529,"result":"Overloaded"}`)
		fmt.Fprintln(os.Stderr, "API Error: 529 Overloaded")
		helperExit(1)
	case "success_then_hang", "success_iserror_then_hang":
		// #5147: the CLI emits its terminal result then lingers (a background
		// task keeps it alive) instead of exiting.
		isErr := os.Getenv("HELPER_MODE") == "success_iserror_then_hang"
		fmt.Println(`{"type":"system","subtype":"init"}`)
		fmt.Println(`{"type":"assistant","message":{"model":"claude-opus-4-8","usage":{"input_tokens":30,"output_tokens":12}}}`)
		fmt.Printf(`{"type":"result","subtype":"success","is_error":%t,"usage":{"input_tokens":40,"output_tokens":20}}`+"\n", isErr)
		time.Sleep(30 * time.Second)
	case "success_then_hang_grandchild", "success_then_exit1_grandchild", "budget_grandchild":
		// #5147: a grandchild holds the stdout pipe open. The hang variant
		// lingers after its result; the exit1 variant exits non-zero ON ITS
		// OWN right after it (F1), so the grandchild alone keeps the pipe open.
		gc := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
		gc.Env = append(os.Environ(), "GO_HELPER_PROCESS=1", "HELPER_MODE=grandchild_sleep")
		gc.Stdout = os.Stdout
		if err := gc.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "grandchild start:", err)
			helperExit(2)
		}
		fmt.Println(`{"type":"system","subtype":"init"}`)
		if os.Getenv("HELPER_MODE") == "budget_grandchild" {
			// F5: trips a 100-token budget, then lingers with the grandchild.
			fmt.Println(`{"type":"assistant","usage":{"input_tokens":80,"output_tokens":80}}`)
			time.Sleep(30 * time.Second)
		}
		fmt.Println(`{"type":"assistant","message":{"model":"claude-opus-4-8","usage":{"input_tokens":30,"output_tokens":12}}}`)
		fmt.Println(`{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":40,"output_tokens":20}}`)
		if os.Getenv("HELPER_MODE") == "success_then_exit1_grandchild" {
			helperExit(1)
		}
		time.Sleep(30 * time.Second)
	case "grandchild_sleep":
		time.Sleep(6 * time.Second)
	case "raw_line":
		// Non-JSON output should not crash the harness; it must
		// still appear in the trace as kind=raw.
		fmt.Println(`not even close to JSON`)
		fmt.Println(`{"type":"result","usage":{"input_tokens":1,"output_tokens":1}}`)
	case "timeout":
		// Sleep longer than the test's configured timeout.
		time.Sleep(2 * time.Second)
	case "thinking_block":
		// Emit a terminal result event carrying the durable
		// interleaved-thinking 400 marker, then exit non-zero. This is
		// the fault Invoke retries.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		fmt.Println(`{"type":"result","subtype":"error","is_error":true,"api_error_status":400,"result":"messages.1.content.0.thinking: thinking or redacted_thinking blocks in the latest assistant message cannot be modified"}`)
		fmt.Fprintln(os.Stderr, "API Error: 400 thinking blocks cannot be modified")
		helperExit(1)
	case "thinking_block_then_ok":
		// Stateful across re-execs via a marker file: the first run
		// fails with the thinking-block 400, the second succeeds. Lets
		// the retry-then-success path run end to end.
		marker := os.Getenv("MARKER_FILE")
		if _, err := os.Stat(marker); err != nil {
			// First attempt: record that we ran, then fail.
			_ = os.WriteFile(marker, []byte("1"), 0o600)
			fmt.Println(`{"type":"system","subtype":"init"}`)
			fmt.Println(`{"type":"result","subtype":"error","is_error":true,"api_error_status":400,"result":"thinking blocks in the latest assistant message cannot be modified"}`)
			helperExit(1)
		}
		// Second attempt: clean run with usage.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		fmt.Println(`{"type":"assistant","content":"recovered"}`)
		fmt.Println(`{"type":"result","usage":{"input_tokens":10,"output_tokens":20}}`)
	case "spaced":
		// Emit several events spaced apart so a shortened heartbeat
		// interval fires multiple times across the invocation, with
		// usage advancing so the heartbeat counters move (#580).
		fmt.Println(`{"type":"system","subtype":"init"}`)
		os.Stdout.Sync()
		time.Sleep(60 * time.Millisecond)
		fmt.Println(`{"type":"assistant","usage":{"input_tokens":10,"output_tokens":5}}`)
		os.Stdout.Sync()
		time.Sleep(60 * time.Millisecond)
		fmt.Println(`{"type":"assistant","usage":{"input_tokens":30,"output_tokens":10}}`)
		os.Stdout.Sync()
		time.Sleep(60 * time.Millisecond)
		fmt.Println(`{"type":"result","usage":{"input_tokens":50,"output_tokens":20}}`)
	case "cache_split":
		// A transcript whose terminal result event carries the prompt-cache
		// split alongside the (already cache-exclusive) input_tokens, so the
		// adapter surfaces Result.CacheRead/CacheWrite while InputTokens stays
		// unchanged (#1349).
		fmt.Println(`{"type":"system","subtype":"init"}`)
		fmt.Println(`{"type":"result","model":"claude-opus-4-8","usage":{"input_tokens":200,"output_tokens":80,"cache_read_input_tokens":400,"cache_creation_input_tokens":150}}`)
	case "cache_only":
		// A terminal result event with ZERO fresh input/output but non-zero
		// cache read/write — the cache-only spend edge (#1349). The scan loop
		// must still capture the cache buckets onto Result rather than dropping
		// the line because its fresh input+output sum is 0.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		fmt.Println(`{"type":"result","model":"claude-opus-4-8","usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":500,"cache_creation_input_tokens":120}}`)
	case "model_split":
		// A realistic transcript: the assistant event carries the
		// model id + usage nested under `message` (the real
		// stream-json shape), and the terminal result event reports
		// the cumulative split. Notably, NO temperature is emitted —
		// claude --print stream-json does not expose it (G6).
		fmt.Println(`{"type":"system","subtype":"init"}`)
		fmt.Println(`{"type":"assistant","message":{"model":"claude-opus-4-8","usage":{"input_tokens":120,"output_tokens":30}}}`)
		fmt.Println(`{"type":"result","model":"claude-opus-4-8","usage":{"input_tokens":200,"output_tokens":80}}`)
	case "out_of_tree_write":
		// Emit an assistant tool_use writing to an out-of-tree absolute
		// path supplied via OOT_PATH, driving the full scan->detector->
		// event path through Invoke. A clean result line follows so the
		// stage still succeeds (surfacing must not fail the stage).
		fmt.Println(`{"type":"system","subtype":"init"}`)
		fmt.Printf(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Write","input":{"file_path":%q}}]}}`+"\n",
			os.Getenv("OOT_PATH"))
		fmt.Println(`{"type":"result","usage":{"input_tokens":1,"output_tokens":1}}`)
	case "loop":
		// Emit many identical Bash tool_use lines so the loop detector
		// trips on an unbroken run of the same signature. A trailing sleep
		// lets the harness kill us after it trips; if we somehow exit
		// cleanly first the test still asserts the trip on the events read.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		for n := 0; n < 30; n++ {
			fmt.Println(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"go test ./..."}}]}}`)
			os.Stdout.Sync()
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(500 * time.Millisecond)
	case "wait_poll_tail":
		// Emit many identical WAIT-POLL Bash calls: the verbatim signature
		// from run 3490416b, an agent polling a backgrounded
		// `scripts/test verify` log (#2758). Every poll is byte-identical
		// AND its observed output is identical (absent) — reproducing
		// exactly the window in which the stage was killed, so an
		// observation-diffing implementation could not survive this
		// fixture either. The wait tier must hold it well above the base
		// threshold; a clean result follows so the stage succeeds.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		for n := 0; n < 30; n++ {
			fmt.Println(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"tail -2 /tmp/verify-2591.log","description":"Check verify progress"}}]}}`)
			os.Stdout.Sync()
			time.Sleep(2 * time.Millisecond)
		}
		fmt.Println(`{"type":"result","usage":{"input_tokens":5,"output_tokens":5}}`)
	case "frozen_wait_poll":
		// The same wait-poll signature, but from a PERMANENTLY frozen
		// poller: it never produces a result. The wait tier is a raised
		// bound, not an exemption, so a low WaitPollThreshold must still
		// trip. The trailing sleep lets the harness kill us after it trips.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		for n := 0; n < 30; n++ {
			fmt.Println(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"tail -2 /tmp/verify-2591.log","description":"Check verify progress"}}]}}`)
			os.Stdout.Sync()
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(500 * time.Millisecond)
	case "varied_tools":
		// Distinct tool calls (different files / commands) interleaved with
		// a couple of legitimate repeats — must NOT trip the detector. Ends
		// with a clean result so the stage succeeds.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		fmt.Println(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"a.go"}}]}}`)
		fmt.Println(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"a.go"}}]}}`)
		fmt.Println(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":"a.go"}}]}}`)
		fmt.Println(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"go test"}}]}}`)
		fmt.Println(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"b.go"}}]}}`)
		fmt.Println(`{"type":"result","usage":{"input_tokens":5,"output_tokens":5}}`)
	case "wait_poll_loop":
		// Emit many identical SANCTIONED scope-amendment wait-poll Bash
		// calls (well above the lowered threshold). The detector exempts
		// them (#1273), so this must NOT trip; a clean result follows so
		// the stage succeeds.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		for n := 0; n < 30; n++ {
			fmt.Println(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"curl -s $FISHHAWK_BACKEND_URL/v0/runs/rid/scope-amendments?wait=30"}}]}}`)
			os.Stdout.Sync()
			time.Sleep(2 * time.Millisecond)
		}
		fmt.Println(`{"type":"result","usage":{"input_tokens":5,"output_tokens":5}}`)
	case "amend_wait_bound":
		// #5412: 31 identical SANCTIONED wait-polls (one past the default
		// limit of 30), then 50 more lines and a terminal success result.
		// With the bound present the adapter stops at poll 31 and never
		// reads the success result; with it absent the adapter reads on and
		// returns nil, which is what makes a deleted bound observable.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		for n := 0; n < 31; n++ {
			fmt.Println(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"curl -s $FISHHAWK_BACKEND_URL/v0/runs/rid/scope-amendments?wait=30"}}]}}`)
		}
		for n := 0; n < 50; n++ {
			fmt.Printf(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"f%d.go"}}]}}`+"\n", n)
		}
		fmt.Println(`{"type":"result","subtype":"success","usage":{"input_tokens":5,"output_tokens":5}}`)
		os.Stdout.Sync()
	case "amend_wait_compliant":
		// #5412: exactly the limit (30) of sanctioned polls, then another
		// tool call and success: the `>` boundary must not trip.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		for n := 0; n < 30; n++ {
			fmt.Println(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"curl -s $FISHHAWK_BACKEND_URL/v0/runs/rid/scope-amendments?wait=30"}}]}}`)
		}
		fmt.Println(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"main.go"}}]}}`)
		fmt.Println(`{"type":"result","subtype":"success","usage":{"input_tokens":5,"output_tokens":5}}`)
		os.Stdout.Sync()
	case "amend_wait_interleaved":
		// #5412: 20 polls, a Read, 20 more polls, success. 40 polls in total
		// but never more than 20 consecutive, so the reset keeps it under the
		// limit; without the reset the 31st counted poll trips.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		for n := 0; n < 20; n++ {
			fmt.Println(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"curl -s $FISHHAWK_BACKEND_URL/v0/runs/rid/scope-amendments?wait=30"}}]}}`)
		}
		fmt.Println(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"main.go"}}]}}`)
		for n := 0; n < 20; n++ {
			fmt.Println(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"curl -s $FISHHAWK_BACKEND_URL/v0/runs/rid/scope-amendments?wait=30"}}]}}`)
		}
		fmt.Println(`{"type":"result","subtype":"success","usage":{"input_tokens":5,"output_tokens":5}}`)
		os.Stdout.Sync()
	case "loop_with_wait_polls":
		// A real identical-call loop (go test ./...) interleaved with
		// sanctioned wait-polls. Because the wait-poll is a no-op (skipped,
		// not reset), the real loop's streak still accumulates and trips —
		// proving the skip does not reset an in-progress real loop (#1273).
		fmt.Println(`{"type":"system","subtype":"init"}`)
		for n := 0; n < 30; n++ {
			fmt.Println(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"go test ./..."}}]}}`)
			fmt.Println(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"curl -s $FISHHAWK_BACKEND_URL/v0/runs/rid/scope-amendments?wait=30"}}]}}`)
			os.Stdout.Sync()
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(500 * time.Millisecond)
	case "structured_output":
		// A captured-shape stream-json transcript whose terminal result event
		// carries a top-level structured_output object conforming to the passed
		// --json-schema (#1325). The harness must capture those exact bytes onto
		// Result.StructuredOutput.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		fmt.Println(`{"type":"assistant","message":{"content":[{"type":"text","text":"done"}]}}`)
		fmt.Println(`{"type":"result","usage":{"input_tokens":3,"output_tokens":4},"structured_output":{"plan_version":"standard_v1","summary":"hi"}}`)
	case "echo_env":
		// Echo a single env var so we can assert the harness
		// wired API key forwarding correctly.
		fmt.Printf(`{"type":"env","key":"ANTHROPIC_API_KEY","value":%q}`+"\n",
			os.Getenv("ANTHROPIC_API_KEY"))
		fmt.Println(`{"type":"result","usage":{"input_tokens":1,"output_tokens":1}}`)
	case "echo_env_multi":
		// Echo both the API-key var (from the APIKey field) and a
		// FISHHAWK_* var (from Invocation.Env) so the override test can
		// assert each configured value wins over a conflicting inherited
		// one (#899). A separate mode from echo_env so the single-var
		// TestInvoke_ForwardsAPIKey assertion stays valid.
		for _, k := range []string{"ANTHROPIC_API_KEY", "FISHHAWK_API_TOKEN"} {
			fmt.Printf(`{"type":"env","key":%q,"value":%q}`+"\n", k, os.Getenv(k))
		}
		fmt.Println(`{"type":"result","usage":{"input_tokens":1,"output_tokens":1}}`)
	case "echo_env_base":
		// Echo the vars the BaseEnv tests assert on: a parent-process
		// secret (must be ABSENT when BaseEnv replaces the os.Environ()
		// seed, PRESENT when nil BaseEnv inherits it), the API-key
		// overlay, and an Invocation.Env overlay — proving the overlays
		// still apply on top of a BaseEnv seed — plus the run-agent marker
		// the adapter stamps last (#3945).
		for _, k := range []string{"FISHHAWK_TEST_HOST_SECRET", "ANTHROPIC_API_KEY", "FISHHAWK_BACKEND_URL", "FISHHAWK_RUN_AGENT"} {
			fmt.Printf(`{"type":"env","key":%q,"value":%q}`+"\n", k, os.Getenv(k))
		}
		fmt.Println(`{"type":"result","usage":{"input_tokens":1,"output_tokens":1}}`)
	case "trunc_valid_result_prefix":
		// ADVERSARIAL (#3020): ONE physical line whose first advResultObj bytes
		// are a COMPLETE, VALID terminal-result object (with structured_output
		// the parser would otherwise adopt as the plan), with more content
		// following on the SAME line so the line is over-cap. The test sets the
		// cap to exactly len(advResultObj), so the retained prefix parses cleanly
		// — which is what makes the skip-rule counterfactual observable. Exit 0
		// so the only reason no result is adopted is the skip, not a crash.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		fmt.Println(advResultObj + strings.Repeat("!", 64))
	case "trunc_valid_tooluse_prefix":
		// ADVERSARIAL (#3020): many physical lines whose retained prefix is a
		// complete assistant tool_use Write to an OUT-OF-TREE path — enough to
		// exceed the loop-detector threshold had the signatures been fed. Each
		// line is over-cap (prefix + trailing same-line content); the test sets
		// the cap to exactly len(advWriteObj).
		fmt.Println(`{"type":"system","subtype":"init"}`)
		for n := 0; n < 30; n++ {
			fmt.Println(advWriteObj + strings.Repeat("!", 64))
		}
		fmt.Println(`{"type":"result","usage":{"input_tokens":1,"output_tokens":1}}`)
	case "overcap_then_result":
		// An over-cap junk line FOLLOWED by a normal terminal result: reading
		// must resync and adopt the result, so an over-long line costs one log
		// line, not the pass. The test picks a cap above the result line's
		// length but below the junk line's.
		fmt.Println(`{"type":"system","subtype":"init"}`)
		fmt.Println(strings.Repeat("x", 500))
		fmt.Println(`{"type":"result","usage":{"input_tokens":11,"output_tokens":13}}`)
	case "session":
		// The CLI reports the conversation's session_id on system.init and
		// again on the result event (#4089); the adapter must surface it on
		// Result.SessionID so the runner can resume it later.
		fmt.Printf(`{"type":"system","subtype":"init","session_id":%q}`+"\n", helperSessionID)
		fmt.Println(`{"type":"assistant","message":{"model":"claude-opus-4-8","content":[{"type":"text","text":"done"}]}}`)
		fmt.Printf(`{"type":"result","subtype":"success","session_id":%q,"usage":{"input_tokens":5,"output_tokens":7}}`+"\n", helperSessionID)
	case "session_thinking_then_ok":
		// Two attempts across a thinking-block retry, each in its OWN session:
		// attempt 1 (session sessAttempt1) dies on the thinking-block 400,
		// attempt 2 (session sessAttempt2) succeeds. Stateful via MARKER_FILE.
		marker := os.Getenv("MARKER_FILE")
		if _, err := os.Stat(marker); err != nil {
			_ = os.WriteFile(marker, []byte("1"), 0o600)
			fmt.Printf(`{"type":"system","subtype":"init","session_id":%q}`+"\n", sessAttempt1)
			fmt.Printf(`{"type":"result","subtype":"error","is_error":true,"api_error_status":400,"session_id":%q,"result":"thinking blocks in the latest assistant message cannot be modified"}`+"\n", sessAttempt1)
			helperExit(1)
		}
		fmt.Printf(`{"type":"system","subtype":"init","session_id":%q}`+"\n", sessAttempt2)
		fmt.Println(`{"type":"assistant","content":"recovered"}`)
		fmt.Printf(`{"type":"result","subtype":"success","session_id":%q,"usage":{"input_tokens":10,"output_tokens":20}}`+"\n", sessAttempt2)
	case "resume_not_found":
		// The EXACT bytes claude 2.1.305 emits for `--resume <missing id>`
		// (probed on this host, #4089): one result event and the marker on
		// stderr, exit 1, no model call.
		fmt.Println(resumeNotFoundResultLine)
		fmt.Fprintln(os.Stderr, resumeNotFoundStderr)
		helperExit(1)
	case "resume_no_marker":
		// The SAME zero-token, no-model, fast-exit shape as resume_not_found,
		// but WITHOUT the not-found marker anywhere (C1): the shape a real
		// quota cap takes on a resumed spawn. Must classify as quota, never
		// as a session-resume failure.
		fmt.Println(resumeNoMarkerResultLine)
		fmt.Fprintln(os.Stderr, "cannot obtain model quota")
		helperExit(1)
	case "resume_marker_variant":
		// The not-found marker on stderr, but each VARIANT breaks exactly ONE
		// other conjunct of the session_resume_failed arm, so deleting that
		// conjunct is the only way the variant classifies as a resume miss.
		switch os.Getenv("VARIANT") {
		case "model_seen": // a model call was reached (model id), zero tokens
			fmt.Println(`{"type":"system","subtype":"init"}`)
			fmt.Println(`{"type":"assistant","message":{"model":"claude-opus-4-8"}}`)
			fmt.Fprintln(os.Stderr, resumeNotFoundStderr)
			helperExit(1)
		case "tokens_seen": // usage reported, no model id
			fmt.Println(`{"type":"system","subtype":"init"}`)
			fmt.Println(`{"type":"result","subtype":"error","usage":{"input_tokens":30,"output_tokens":12}}`)
			fmt.Fprintln(os.Stderr, resumeNotFoundStderr)
			helperExit(1)
		case "clean_exit": // exit 0, no tokens, no model
			fmt.Println(`{"type":"system","subtype":"init"}`)
			fmt.Fprintln(os.Stderr, resumeNotFoundStderr)
		default:
			fmt.Fprintln(os.Stderr, "unknown VARIANT")
			helperExit(2)
		}
	default:
		fmt.Fprintln(os.Stderr, "unknown HELPER_MODE")
		helperExit(2)
	}
}

// advResultObj is a COMPLETE, VALID terminal-result object carrying a
// structured_output the plan stage would adopt. Used as the retained prefix of
// an over-cap line in the adversarial truncation test: if the skip rule were
// removed, parseLine would adopt this and fabricate a plan (#3020). Shared with
// the helper process, which is in this same package.
const advResultObj = `{"type":"result","subtype":"success","usage":{"input_tokens":7,"output_tokens":9},"structured_output":{"plan_version":"standard_v1","summary":"FABRICATED"}}`

// advWriteObj is a COMPLETE, VALID assistant tool_use Write to an out-of-tree
// path. Repeated as the retained prefix of over-cap lines: if the skip rule
// were removed, each would fire an out_of_tree_write event and the identical
// signatures would trip the loop detector (#3020).
const advWriteObj = `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Write","input":{"file_path":"/etc/fishhawk-evil.txt"}}]}}`

// Session-resume fixtures (#4089).
const (
	helperSessionID = "5b2c0f0e-1111-4aaa-8bbb-000000000001"
	sessAttempt1    = "5b2c0f0e-1111-4aaa-8bbb-00000000000a"
	sessAttempt2    = "5b2c0f0e-1111-4aaa-8bbb-00000000000b"
	// deadSessionID is the id the resume_not_found fixture was probed with.
	deadSessionID = "00000000-0000-4000-8000-000000000000"
	// resumeNotFoundResultLine is the verbatim stdout of
	// `claude -p --verbose --output-format stream-json --resume <deadSessionID> hi`
	// on claude 2.1.305: subtype error_during_execution, num_turns 0, all-zero
	// usage, session_id ECHOING the requested id, and the marker in errors[].
	resumeNotFoundResultLine = `{"type":"result","subtype":"error_during_execution","duration_ms":0,"duration_api_ms":0,"is_error":true,"num_turns":0,"stop_reason":null,"session_id":"00000000-0000-4000-8000-000000000000","total_cost_usd":0,"usage":{"output_tokens_details":{"thinking_tokens":0},"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0,"server_tool_use":{"web_search_requests":0,"web_fetch_requests":0},"service_tier":"standard","cache_creation":{"ephemeral_1h_input_tokens":0,"ephemeral_5m_input_tokens":0},"inference_geo":"","iterations":[],"speed":"standard","fallback_credit":null},"modelUsage":{},"permission_denials":[],"uuid":"4f288de4-0c78-47a1-b77b-c929015f8686","errors":["No conversation found with session ID: 00000000-0000-4000-8000-000000000000"],"result_index":0}`
	// resumeNotFoundStderr is the same probe's stderr.
	resumeNotFoundStderr = "No conversation found with session ID: 00000000-0000-4000-8000-000000000000"
	// resumeNoMarkerResultLine is resumeNotFoundResultLine with ONLY the
	// errors[] entry changed to a non-marker message (C1 isolation).
	resumeNoMarkerResultLine = `{"type":"result","subtype":"error_during_execution","duration_ms":0,"duration_api_ms":0,"is_error":true,"num_turns":0,"stop_reason":null,"session_id":"00000000-0000-4000-8000-000000000000","total_cost_usd":0,"usage":{"output_tokens_details":{"thinking_tokens":0},"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0,"server_tool_use":{"web_search_requests":0,"web_fetch_requests":0},"service_tier":"standard","cache_creation":{"ephemeral_1h_input_tokens":0,"ephemeral_5m_input_tokens":0},"inference_geo":"","iterations":[],"speed":"standard","fallback_credit":null},"modelUsage":{},"permission_denials":[],"uuid":"4f288de4-0c78-47a1-b77b-c929015f8686","errors":["cannot obtain model quota"],"result_index":0}`
)

// helperCommand returns a Cmd-builder that re-execs the test
// binary as the `claude` stand-in, passing through HELPER_MODE.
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

// forwardingHelperCommand re-execs the test binary as the `claude` stand-in
// AND forwards the adapter's real argv after the -test.run selector. The other
// helpers drop the adapter's args, so no test built on them can reach the OS
// argument-size limit; this one carries the prompt through to execve so the
// E2BIG classification (#3408) is exercised against a REAL spawn.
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

// helperCommandWithEnv is like helperCommand but layers extra env
// vars (e.g. MARKER_FILE) onto every re-exec so stateful modes can
// coordinate across attempts.
func helperCommandWithEnv(mode string, extra ...string) func(ctx context.Context, name string, args ...string) *exec.Cmd {
	return func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		c := exec.CommandContext(ctx, os.Args[0], "-test.run=TestHelperProcess")
		c.Env = append(os.Environ(),
			"GO_HELPER_PROCESS=1",
			"HELPER_MODE="+mode,
		)
		c.Env = append(c.Env, extra...)
		return c
	}
}

// capturingHelperCommand wraps the "happy" helper process but records the
// argv it was built with into *captured, so a test can assert the presence or
// absence of the --model flag (#1013).
func capturingHelperCommand(captured *[]string) func(ctx context.Context, name string, args ...string) *exec.Cmd {
	return func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		*captured = append([]string(nil), args...)
		c := exec.CommandContext(ctx, os.Args[0], "-test.run=TestHelperProcess")
		c.Env = append(os.Environ(),
			"GO_HELPER_PROCESS=1",
			"HELPER_MODE=happy",
		)
		return c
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

// TestInvoke_ModelFlag asserts the implement-model routing (#1013): a non-empty
// Invocation.Model appends `--model <m>`; an empty Model appends NO --model flag
// (byte-identical to today's spawn).
// TestInvoke_ExecWrapper pins the ExecWrapper spawn contract (#3393) at the
// adapter: with a wrapper the captured process NAME is the wrapper and the
// argv is wrapper[1:] ++ [binary] ++ <today's args> in that exact order; with
// an empty wrapper the spawn (name and argv) is byte-identical to the
// unwrapped pin. Deleting the agent.WrapArgv call reddens the wrapper case.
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
		t.Fatalf("unwrapped name = %q, want the binary", plainName)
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
			t.Fatalf("name = %q, want the wrapper", name)
		}
		want := append([]string{"-p", "PROFILE", "BINARY"}, plainArgs...)
		if !reflect.DeepEqual(args, want) {
			t.Fatalf("argv =\n%q\nwant\n%q", args, want)
		}
	})
	t.Run("empty wrapper is byte-identical to the unwrapped spawn", func(t *testing.T) {
		var name string
		var args []string
		inv := &Invoker{Binary: "BINARY", Cmd: capture(&name, &args), Now: frozenNow()}
		if _, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p", Model: "m", ExecWrapper: []string{}}); err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if name != plainName || !reflect.DeepEqual(args, plainArgs) {
			t.Fatalf("empty wrapper changed the spawn: %q %q vs %q %q", name, args, plainName, plainArgs)
		}
	})
}

func TestInvoke_ModelFlag(t *testing.T) {
	t.Run("non-empty model appends --model", func(t *testing.T) {
		var captured []string
		inv := &Invoker{Cmd: capturingHelperCommand(&captured), Now: frozenNow()}
		if _, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p", Model: "claude-opus-4-8"}); err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if !argsHaveFlagValue(captured, "--model", "claude-opus-4-8") {
			t.Fatalf("expected --model claude-opus-4-8 in args, got %v", captured)
		}
	})
	t.Run("empty model omits --model (byte-identical spawn)", func(t *testing.T) {
		var captured []string
		inv := &Invoker{Cmd: capturingHelperCommand(&captured), Now: frozenNow()}
		if _, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p"}); err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if argsHaveFlag(captured, "--model") {
			t.Fatalf("expected NO --model flag for empty model, got %v", captured)
		}
	})
}

// TestInvoke_ReasoningEffortFlag asserts the per-stage effort pin (#3896): a
// non-empty Invocation.ReasoningEffort appends `--effort <e>` right after the
// `--model` pair; an empty ReasoningEffort leaves the argv byte-identical to
// the argv produced with only Model set (no `--effort` token at all).
func TestInvoke_ReasoningEffortFlag(t *testing.T) {
	capture := func(t *testing.T, in agent.Invocation) []string {
		t.Helper()
		var captured []string
		inv := &Invoker{Cmd: capturingHelperCommand(&captured), Now: frozenNow()}
		if _, err := inv.Invoke(context.Background(), in); err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		return captured
	}
	t.Run("non-empty effort appends --effort after --model", func(t *testing.T) {
		got := capture(t, agent.Invocation{Prompt: "p", Model: "claude-opus-5-5", ReasoningEffort: "high"})
		want := []string{"--model", "claude-opus-5-5", "--effort", "high"}
		if !argsContainSeq(got, want) {
			t.Fatalf("expected contiguous %v in args, got %v", want, got)
		}
	})
	t.Run("empty effort is byte-identical to the model-only spawn", func(t *testing.T) {
		modelOnly := capture(t, agent.Invocation{Prompt: "p", Model: "claude-opus-5-5"})
		got := capture(t, agent.Invocation{Prompt: "p", Model: "claude-opus-5-5", ReasoningEffort: ""})
		if !reflect.DeepEqual(got, modelOnly) {
			t.Fatalf("empty effort changed the spawn:\n got  %q\n want %q", got, modelOnly)
		}
		if argsHaveFlag(got, "--effort") {
			t.Fatalf("expected NO --effort flag for empty effort, got %v", got)
		}
	})
}

// argsContainSeq reports whether seq appears as a contiguous run in args.
func argsContainSeq(args, seq []string) bool {
	for i := 0; i+len(seq) <= len(args); i++ {
		if reflect.DeepEqual(args[i:i+len(seq)], seq) {
			return true
		}
	}
	return false
}

// TestInvoke_JSONSchemaFlag asserts the structured-output gate (#1325): a
// non-empty Invocation.JSONSchema appends `--json-schema <schema>`; an empty
// JSONSchema appends NO such flag (byte-identical to today's spawn).
func TestInvoke_JSONSchemaFlag(t *testing.T) {
	t.Run("non-empty schema appends --json-schema with the schema text", func(t *testing.T) {
		var captured []string
		inv := &Invoker{Cmd: capturingHelperCommand(&captured), Now: frozenNow()}
		schema := `{"type":"object","required":["plan_version"]}`
		if _, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p", JSONSchema: schema}); err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if !argsHaveFlagValue(captured, "--json-schema", schema) {
			t.Fatalf("expected --json-schema %q in args, got %v", schema, captured)
		}
	})
	t.Run("empty schema omits --json-schema (byte-identical spawn)", func(t *testing.T) {
		var captured []string
		inv := &Invoker{Cmd: capturingHelperCommand(&captured), Now: frozenNow()}
		if _, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p"}); err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if argsHaveFlag(captured, "--json-schema") {
			t.Fatalf("expected NO --json-schema flag for empty JSONSchema, got %v", captured)
		}
	})
}

// TestInvoke_CapturesStructuredOutput pins the capture path (#1325): the terminal
// result event's top-level structured_output object is surfaced verbatim on
// Result.StructuredOutput. If the CLI ever stops emitting it, this fixture-driven
// test fails.
func TestInvoke_CapturesStructuredOutput(t *testing.T) {
	inv := &Invoker{Cmd: helperCommand("structured_output"), Now: frozenNow()}
	res, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p", JSONSchema: `{"type":"object"}`})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !res.OK {
		t.Fatalf("OK = false; FailureReason = %q", res.FailureReason)
	}
	want := `{"plan_version":"standard_v1","summary":"hi"}`
	if string(res.StructuredOutput) != want {
		t.Errorf("StructuredOutput = %q, want %q", res.StructuredOutput, want)
	}
}

// TestInvoke_NoStructuredOutputWhenAbsent asserts the fallback trigger: a normal
// transcript with no structured_output field leaves Result.StructuredOutput nil,
// so the runner falls through to the agent-written-file path.
func TestInvoke_NoStructuredOutputWhenAbsent(t *testing.T) {
	inv := &Invoker{Cmd: helperCommand("happy"), Now: frozenNow()}
	res, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p"})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if res.StructuredOutput != nil {
		t.Errorf("StructuredOutput = %q, want nil when the result event carries none", res.StructuredOutput)
	}
}

// frozenNow returns a Now() that ticks deterministically so tests
// can assert event ordering without fighting wall-clock jitter.
func frozenNow() func() time.Time {
	t := time.Date(2026, 5, 2, 9, 30, 0, 0, time.UTC)
	return func() time.Time {
		t = t.Add(time.Millisecond)
		return t
	}
}

func TestInvoke_HappyPath(t *testing.T) {
	inv := &Invoker{
		Cmd: helperCommand("happy"),
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		RunID:  "11111111-2222-3333-4444-555555555555",
		Stage:  "plan",
		Prompt: "do the thing",
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !res.OK {
		t.Errorf("OK = false; FailureReason = %q", res.FailureReason)
	}
	if res.TokensUsed != 100 {
		t.Errorf("TokensUsed = %d, want 100", res.TokensUsed)
	}
	// invocation_start, system.init, assistant, result, invocation_end → 5
	if got, want := len(res.Events), 5; got != want {
		t.Fatalf("Events = %d, want %d:\n%+v", got, want, res.Events)
	}
	if res.Events[0].Kind != "invocation_start" {
		t.Errorf("Events[0].Kind = %q, want invocation_start", res.Events[0].Kind)
	}
	if res.Events[1].Kind != "system.init" {
		t.Errorf("Events[1].Kind = %q, want system.init", res.Events[1].Kind)
	}
	if res.Events[len(res.Events)-1].Kind != "invocation_end" {
		t.Errorf("last event kind = %q, want invocation_end", res.Events[len(res.Events)-1].Kind)
	}
}

// fixtureStream is a recorded claude --print stream-json transcript
// used to pin parseLine's model-id + input/output split extraction.
// It deliberately contains no `temperature` field, backing the G6
// reproducibility claim that claude does not surface sampling params:
// TestParseLine_ModelSplit asserts the substring is absent so a
// future claude version that starts emitting it trips this test
// rather than being silently ignored.
const fixtureStream = `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"model":"claude-opus-4-8","usage":{"input_tokens":120,"output_tokens":30}}}
{"type":"result","model":"claude-opus-4-8","usage":{"input_tokens":200,"output_tokens":80}}`

func TestParseLine_ModelSplit(t *testing.T) {
	if strings.Contains(fixtureStream, "temperature") {
		t.Fatal("fixture unexpectedly contains a temperature field; the G6 best-effort assumption no longer holds — update otelemit to capture it")
	}

	lines := strings.Split(fixtureStream, "\n")
	ts := time.Now()

	// assistant line: model + usage nested under `message`.
	_, info, ok := parseLine([]byte(lines[1]), ts)
	if !ok {
		t.Fatal("assistant line: hasUsage = false")
	}
	if info.Model != "claude-opus-4-8" {
		t.Errorf("assistant Model = %q, want claude-opus-4-8", info.Model)
	}
	if info.InputTokens != 120 || info.OutputTokens != 30 {
		t.Errorf("assistant split = (%d,%d), want (120,30)", info.InputTokens, info.OutputTokens)
	}

	// result line: top-level model + usage.
	_, info, ok = parseLine([]byte(lines[2]), ts)
	if !ok {
		t.Fatal("result line: hasUsage = false")
	}
	if info.Model != "claude-opus-4-8" {
		t.Errorf("result Model = %q", info.Model)
	}
	if info.InputTokens != 200 || info.OutputTokens != 80 {
		t.Errorf("result split = (%d,%d), want (200,80)", info.InputTokens, info.OutputTokens)
	}
}

func TestInvoke_ModelAndSplitSurfaced(t *testing.T) {
	inv := &Invoker{
		Cmd: helperCommand("model_split"),
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		RunID: "r", Stage: "implement", Prompt: "go",
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if res.Model != "claude-opus-4-8" {
		t.Errorf("Result.Model = %q, want claude-opus-4-8", res.Model)
	}
	// Latest cumulative usage line wins: result reported (200,80).
	if res.InputTokens != 200 || res.OutputTokens != 80 {
		t.Errorf("Result split = (%d,%d), want (200,80)", res.InputTokens, res.OutputTokens)
	}
	if res.TokensUsed != 280 {
		t.Errorf("Result.TokensUsed = %d, want 280", res.TokensUsed)
	}
}

// TestParseLine_CacheSplit pins the #1349 cache capture: Anthropic reports
// input_tokens EXCLUSIVE of the cache buckets, so parseLine lands
// cache_read_input_tokens / cache_creation_input_tokens in CacheRead/CacheWrite
// while leaving InputTokens (the fresh portion) unchanged.
func TestParseLine_CacheSplit(t *testing.T) {
	ts := time.Now()
	line := `{"type":"result","model":"claude-opus-4-8","usage":{"input_tokens":200,"output_tokens":80,"cache_read_input_tokens":400,"cache_creation_input_tokens":150}}`
	_, info, ok := parseLine([]byte(line), ts)
	if !ok {
		t.Fatal("hasUsage = false")
	}
	if info.InputTokens != 200 || info.OutputTokens != 80 {
		t.Errorf("split = (%d,%d), want (200,80) — input is already cache-exclusive", info.InputTokens, info.OutputTokens)
	}
	if info.CacheReadInputTokens != 400 {
		t.Errorf("CacheReadInputTokens = %d, want 400", info.CacheReadInputTokens)
	}
	if info.CacheWriteInputTokens != 150 {
		t.Errorf("CacheWriteInputTokens = %d, want 150 (from cache_creation_input_tokens)", info.CacheWriteInputTokens)
	}
}

// TestInvoke_CacheSplitSurfaced drives the full scan-loop capture: the cache
// buckets from the winning usage line must land on the aggregated Result with
// InputTokens unchanged (#1349).
func TestInvoke_CacheSplitSurfaced(t *testing.T) {
	inv := &Invoker{
		Cmd: helperCommand("cache_split"),
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		RunID: "r", Stage: "implement", Prompt: "go",
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if res.InputTokens != 200 || res.OutputTokens != 80 {
		t.Errorf("Result split = (%d,%d), want (200,80)", res.InputTokens, res.OutputTokens)
	}
	if res.CacheReadInputTokens != 400 || res.CacheWriteInputTokens != 150 {
		t.Errorf("Result cache split = (read %d, write %d), want (400, 150)",
			res.CacheReadInputTokens, res.CacheWriteInputTokens)
	}
}

// TestParseLine_CacheOnly pins the cache-only edge (#1349): a usage line with
// zero fresh input/output but non-zero cache read/write still reports
// hasUsage=true, so the scan loop captures it instead of dropping the cache
// spend. A regression that gated hasUsage on the fresh input+output sum alone
// would fail here.
func TestParseLine_CacheOnly(t *testing.T) {
	ts := time.Now()
	line := `{"type":"result","model":"claude-opus-4-8","usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":500,"cache_creation_input_tokens":120}}`
	_, info, ok := parseLine([]byte(line), ts)
	if !ok {
		t.Fatal("hasUsage = false on a cache-only line; cache spend would be dropped")
	}
	if info.InputTokens != 0 || info.OutputTokens != 0 {
		t.Errorf("fresh split = (%d,%d), want (0,0)", info.InputTokens, info.OutputTokens)
	}
	if info.CacheReadInputTokens != 500 || info.CacheWriteInputTokens != 120 {
		t.Errorf("cache split = (read %d, write %d), want (500, 120)",
			info.CacheReadInputTokens, info.CacheWriteInputTokens)
	}
}

// TestInvoke_CacheOnlySurfaced drives the full scan-loop capture for the
// cache-only edge: a result line with zero fresh input/output but non-zero
// cache buckets must still land its cache read/write on the aggregated Result
// (#1349). Before the hasUsage fix the scan loop dropped this line entirely.
func TestInvoke_CacheOnlySurfaced(t *testing.T) {
	inv := &Invoker{
		Cmd: helperCommand("cache_only"),
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		RunID: "r", Stage: "implement", Prompt: "go",
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !res.OK {
		t.Fatalf("OK = false; FailureReason = %q", res.FailureReason)
	}
	if res.InputTokens != 0 || res.OutputTokens != 0 {
		t.Errorf("Result fresh split = (%d,%d), want (0,0)", res.InputTokens, res.OutputTokens)
	}
	if res.CacheReadInputTokens != 500 || res.CacheWriteInputTokens != 120 {
		t.Errorf("Result cache split = (read %d, write %d), want (500, 120) — cache-only spend must not be dropped",
			res.CacheReadInputTokens, res.CacheWriteInputTokens)
	}
}

func TestInvoke_BudgetExceeded(t *testing.T) {
	inv := &Invoker{
		Cmd: helperCommand("budget"),
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		Budget: agent.Budget{MaxTokens: 100},
	})
	if !errors.Is(err, agent.ErrBudgetExceeded) {
		t.Fatalf("err = %v, want ErrBudgetExceeded", err)
	}
	if res.OK {
		t.Error("OK = true on budget exceeded")
	}
	if res.FailureCategory != "A" {
		t.Errorf("FailureCategory = %q, want A", res.FailureCategory)
	}
	if !strings.Contains(res.FailureReason, "budget exceeded") {
		t.Errorf("FailureReason = %q", res.FailureReason)
	}
	if res.TokensUsed < 100 {
		t.Errorf("TokensUsed = %d, want >= 100", res.TokensUsed)
	}
}

func TestInvoke_AgentError(t *testing.T) {
	inv := &Invoker{
		Cmd: helperCommand("error"),
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{})
	if !errors.Is(err, agent.ErrAgentFailed) {
		t.Fatalf("err = %v, want wrapping ErrAgentFailed", err)
	}
	if res.OK {
		t.Error("OK = true on agent error")
	}
	if res.FailureCategory != "A" {
		t.Errorf("FailureCategory = %q, want A", res.FailureCategory)
	}
	// stderr from the helper must surface as a kind=stderr event.
	var sawStderr bool
	for _, ev := range res.Events {
		if ev.Kind == "stderr" {
			sawStderr = true
			if !strings.Contains(string(ev.Payload), "rate-limited") {
				t.Errorf("stderr event payload missing message: %s", ev.Payload)
			}
		}
	}
	if !sawStderr {
		t.Error("no kind=stderr event captured")
	}
}

func TestInvoke_RawLine(t *testing.T) {
	inv := &Invoker{
		Cmd: helperCommand("raw_line"),
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	var sawRaw bool
	for _, ev := range res.Events {
		if ev.Kind == "raw" {
			sawRaw = true
			if !strings.Contains(string(ev.Payload), "not even close") {
				t.Errorf("raw event payload missing text: %s", ev.Payload)
			}
		}
	}
	if !sawRaw {
		t.Error("no kind=raw event captured")
	}
}

func TestInvoke_Timeout(t *testing.T) {
	inv := &Invoker{
		Cmd: helperCommand("timeout"),
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		Budget: agent.Budget{Timeout: 100 * time.Millisecond},
	})
	if !errors.Is(err, agent.ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if res.OK {
		t.Error("OK = true on timeout")
	}
	if res.FailureCategory != "A" {
		t.Errorf("FailureCategory = %q, want A", res.FailureCategory)
	}
}

// graceKillCause returns the cause of the agent_result_exit_grace_kill event,
// or "" when the invocation emitted none.
func graceKillCause(t *testing.T, res agent.Result) string {
	t.Helper()
	for _, ev := range res.Events {
		if ev.Kind != "agent_result_exit_grace_kill" {
			continue
		}
		var p struct {
			Cause string `json:"cause"`
		}
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			t.Fatalf("grace-kill payload: %v", err)
		}
		return p.Cause
	}
	return ""
}

// TestInvoke_ResultSuccessThenHang_GraceKillSettlesOnResult pins #5147's result
// wins: a CLI that emits a non-error result.success then lingers is killed
// after the grace window and settles OK, well before the 8s deadline.
func TestInvoke_ResultSuccessThenHang_GraceKillSettlesOnResult(t *testing.T) {
	inv := &Invoker{Cmd: helperCommand("success_then_hang"), Now: frozenNow(), ResultExitGrace: 100 * time.Millisecond}
	start := time.Now()
	res, err := inv.Invoke(context.Background(), agent.Invocation{Budget: agent.Budget{Timeout: 8 * time.Second}})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("err = %v, want nil (settled on the captured result)", err)
	}
	if !res.OK {
		t.Fatalf("OK = false, reason %q", res.FailureReason)
	}
	if got := graceKillCause(t, res); got != "grace_expired" {
		t.Errorf("grace-kill cause = %q, want grace_expired", got)
	}
	if res.TokensUsed != 60 {
		t.Errorf("TokensUsed = %d, want 60 (the result line's usage)", res.TokensUsed)
	}
	if elapsed >= 4*time.Second {
		t.Errorf("elapsed = %s, want < 4s: the grace kill did not fire before the deadline", elapsed)
	}
}

// TestInvoke_ResultSuccessThenHang_DeadlineSettlesOnResult: with the grace
// window far away, the stage deadline kills the lingering CLI after a captured
// success, and the invocation still settles OK rather than ErrTimeout.
func TestInvoke_ResultSuccessThenHang_DeadlineSettlesOnResult(t *testing.T) {
	inv := &Invoker{Cmd: helperCommand("success_then_hang"), Now: frozenNow(), ResultExitGrace: time.Hour}
	res, err := inv.Invoke(context.Background(), agent.Invocation{Budget: agent.Budget{Timeout: 2 * time.Second}})
	if err != nil {
		t.Fatalf("err = %v, want nil (deadline after a captured success settles on it)", err)
	}
	if !res.OK {
		t.Fatalf("OK = false, reason %q", res.FailureReason)
	}
	if got := graceKillCause(t, res); got != "deadline" {
		t.Errorf("grace-kill cause = %q, want deadline", got)
	}
}

// TestInvoke_ResultSuccessIsErrorThenHang_StaysTimeout: a result.success line
// carrying is_error:true never settles; the deadline stays ErrTimeout.
func TestInvoke_ResultSuccessIsErrorThenHang_StaysTimeout(t *testing.T) {
	inv := &Invoker{Cmd: helperCommand("success_iserror_then_hang"), Now: frozenNow(), ResultExitGrace: time.Hour}
	res, err := inv.Invoke(context.Background(), agent.Invocation{Budget: agent.Budget{Timeout: 2 * time.Second}})
	if !errors.Is(err, agent.ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout (an is_error result must not settle)", err)
	}
	if res.OK {
		t.Error("OK = true for an is_error:true result")
	}
	captured := false
	for _, ev := range res.Events {
		if ev.Kind == "result.success" && strings.Contains(string(ev.Payload), `"is_error":true`) {
			captured = true
		}
	}
	if !captured {
		t.Fatal("the is_error:true result.success event was not captured; the test would pass vacuously")
	}
}

// TestInvoke_ResultSuccessThenHang_KillsProcessGroup: the grace kill reaches a
// grandchild holding the stdout pipe (process-group kill), so the invocation
// settles well before the grandchild's own 6s exit.
func TestInvoke_ResultSuccessThenHang_KillsProcessGroup(t *testing.T) {
	inv := &Invoker{Cmd: helperCommand("success_then_hang_grandchild"), Now: frozenNow(), ResultExitGrace: 100 * time.Millisecond}
	start := time.Now()
	res, err := inv.Invoke(context.Background(), agent.Invocation{Budget: agent.Budget{Timeout: 20 * time.Second}})
	elapsed := time.Since(start)
	if err != nil || !res.OK {
		t.Fatalf("err = %v, OK = %v, reason %q; want a settled success", err, res.OK, res.FailureReason)
	}
	if elapsed >= 3*time.Second {
		t.Errorf("elapsed = %s, want < 3s: the kill did not reach the grandchild holding stdout", elapsed)
	}
}

// TestInvoke_ResultSuccessThenSelfExit1_TakesWaitErrArm pins F1: a CLI that
// exits non-zero ON ITS OWN after a success result is not settled even though
// the grace kill fired (to reap the grandchild holding stdout). Wait reports
// exit status 1, not a signal, so the generic waitErr arm classifies it.
func TestInvoke_ResultSuccessThenSelfExit1_TakesWaitErrArm(t *testing.T) {
	inv := &Invoker{Cmd: helperCommand("success_then_exit1_grandchild"), Now: frozenNow(), ResultExitGrace: 100 * time.Millisecond}
	res, err := inv.Invoke(context.Background(), agent.Invocation{Budget: agent.Budget{Timeout: 20 * time.Second}})
	if !errors.Is(err, agent.ErrAgentFailed) {
		t.Fatalf("err = %v, want ErrAgentFailed (self-exit 1 takes the waitErr arm)", err)
	}
	if res.OK {
		t.Error("OK = true for a CLI that exited 1 on its own")
	}
	if got := graceKillCause(t, res); got != "" {
		t.Errorf("grace-kill cause = %q, want no settle event", got)
	}
}

// TestInvoke_BudgetKill_KillsProcessGroup pins F5: the budget kill reaches a
// grandchild holding stdout, so the post-kill stdout drain does not block
// until the grandchild's own 6s exit.
func TestInvoke_BudgetKill_KillsProcessGroup(t *testing.T) {
	inv := &Invoker{Cmd: helperCommand("budget_grandchild"), Now: frozenNow()}
	start := time.Now()
	_, err := inv.Invoke(context.Background(), agent.Invocation{Budget: agent.Budget{Timeout: 20 * time.Second, MaxTokens: 100}})
	elapsed := time.Since(start)
	if !errors.Is(err, agent.ErrBudgetExceeded) {
		t.Fatalf("err = %v, want ErrBudgetExceeded", err)
	}
	if elapsed >= 3*time.Second {
		t.Errorf("elapsed = %s, want < 3s: the budget kill did not reach the grandchild holding stdout", elapsed)
	}
}

func TestIsTerminalSuccess(t *testing.T) {
	cases := []struct {
		name string
		kind string
		line string
		want bool
	}{
		{"success without is_error", "result.success", `{"type":"result","subtype":"success"}`, true},
		{"success is_error false", "result.success", `{"type":"result","subtype":"success","is_error":false}`, true},
		{"success is_error true", "result.success", `{"type":"result","subtype":"success","is_error":true}`, false},
		{"error_during_execution", "result.error_during_execution", `{"type":"result","subtype":"error_during_execution"}`, false},
		{"bare result", "result", `{"type":"result"}`, false},
		{"malformed json", "result.success", `{"type":"result",`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTerminalSuccess(tc.kind, []byte(tc.line)); got != tc.want {
				t.Errorf("isTerminalSuccess(%q, %s) = %v, want %v", tc.kind, tc.line, got, tc.want)
			}
		})
	}
}

func TestInvoke_BinaryNotFound(t *testing.T) {
	inv := &Invoker{
		Binary: "/no/such/binary/anywhere",
		Now:    frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{})
	if !errors.Is(err, agent.ErrBinaryNotFound) {
		t.Fatalf("err = %v, want ErrBinaryNotFound", err)
	}
	if res.OK {
		t.Error("OK = true on missing binary")
	}
	if res.FailureCategory != "A" {
		t.Errorf("FailureCategory = %q, want A", res.FailureCategory)
	}
}

func TestInvoke_ForwardsAPIKey(t *testing.T) {
	inv := &Invoker{
		APIKey: "sk-test-1234",
		Cmd:    helperCommand("echo_env"),
		Now:    frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !res.OK {
		t.Fatalf("OK = false: %s", res.FailureReason)
	}
	var found bool
	for _, ev := range res.Events {
		if ev.Kind != "env" {
			continue
		}
		found = true
		if !strings.Contains(string(ev.Payload), "sk-test-1234") {
			t.Errorf("env event missing API key value: %s", ev.Payload)
		}
	}
	if !found {
		t.Error("no kind=env event captured")
	}
}

// TestInvoke_ForwardedEnvOverridesInherited proves the env-override fix
// (#899) end to end: the Cmd builder pre-seeds CONFLICTING inherited
// values for both ANTHROPIC_API_KEY (the APIKey field) and
// FISHHAWK_API_TOKEN (an Invocation.Env key) onto cmd.Env, and the
// echo_env_multi child must still observe the CONFIGURED values — a
// subprocess resolves a variable to the FIRST matching entry, so without
// the strip-then-append both inherited entries would shadow the override.
func TestInvoke_ForwardedEnvOverridesInherited(t *testing.T) {
	inv := &Invoker{
		APIKey: "sk-configured-wins",
		Cmd: func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
			c := exec.CommandContext(ctx, os.Args[0], "-test.run=TestHelperProcess")
			// Pre-seed cmd.Env (non-nil so the adapter skips its os.Environ
			// seed) with conflicting inherited values placed BEFORE the
			// adapter layers the configured ones on top.
			c.Env = append(os.Environ(),
				"GO_HELPER_PROCESS=1",
				"HELPER_MODE=echo_env_multi",
				"ANTHROPIC_API_KEY=inherited-wrong-value",
				"FISHHAWK_API_TOKEN=inherited-wrong-token",
			)
			return c
		},
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		Env: map[string]string{"FISHHAWK_API_TOKEN": "fhm_configured_wins"},
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !res.OK {
		t.Fatalf("OK = false: %s", res.FailureReason)
	}
	got := map[string]string{}
	for _, ev := range res.Events {
		if ev.Kind != "env" {
			continue
		}
		var e struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		if err := json.Unmarshal(ev.Payload, &e); err != nil {
			t.Fatalf("env event not JSON: %v: %s", err, ev.Payload)
		}
		got[e.Key] = e.Value
	}
	if got["ANTHROPIC_API_KEY"] != "sk-configured-wins" {
		t.Errorf("ANTHROPIC_API_KEY = %q, want sk-configured-wins (configured must override inherited)", got["ANTHROPIC_API_KEY"])
	}
	if got["FISHHAWK_API_TOKEN"] != "fhm_configured_wins" {
		t.Errorf("FISHHAWK_API_TOKEN = %q, want fhm_configured_wins (per-run Env must override inherited)", got["FISHHAWK_API_TOKEN"])
	}
}

// envEvents collects the helper's kind=env echoes into a key->value map.
func envEvents(t *testing.T, events []agent.Event) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, ev := range events {
		if ev.Kind != "env" {
			continue
		}
		var e struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		if err := json.Unmarshal(ev.Payload, &e); err != nil {
			t.Fatalf("env event not JSON: %v: %s", err, ev.Payload)
		}
		got[e.Key] = e.Value
	}
	if len(got) == 0 {
		t.Fatal("no kind=env events captured")
	}
	return got
}

// nilEnvHelperCommand builds the helper re-exec but deliberately leaves
// cmd.Env nil, so the adapter's own seed logic (os.Environ() vs BaseEnv)
// runs — unlike helperCommand, which pre-sets cmd.Env and therefore
// bypasses the seed point. The helper-process selectors
// (GO_HELPER_PROCESS/HELPER_MODE) must reach the child via that seed:
// BaseEnv entries in the replacement test, inherited t.Setenv vars in the
// nil-preservation test.
func nilEnvHelperCommand() func(ctx context.Context, name string, args ...string) *exec.Cmd {
	return func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, os.Args[0], "-test.run=TestHelperProcess")
	}
}

// TestInvoke_BaseEnvReplacesEnvironSeed proves the BaseEnv seam (ADR-050 /
// #1535): a non-nil Invocation.BaseEnv REPLACES the os.Environ() seed, so a
// runner-env secret not in BaseEnv is invisible to the child, while the
// API-key and Invocation.Env overlays still apply on top in the existing
// order.
func TestInvoke_BaseEnvReplacesEnvironSeed(t *testing.T) {
	// A parent-process secret that must NOT leak into the child.
	t.Setenv("FISHHAWK_TEST_HOST_SECRET", "leaked-host-secret")
	inv := &Invoker{
		APIKey: "sk-base-overlay",
		Cmd:    nilEnvHelperCommand(),
		Now:    frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		BaseEnv: []string{
			"GO_HELPER_PROCESS=1",
			"HELPER_MODE=echo_env_base",
		},
		Env: map[string]string{"FISHHAWK_BACKEND_URL": "https://api.fishhawk.test"},
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !res.OK {
		t.Fatalf("OK = false: %s", res.FailureReason)
	}
	got := envEvents(t, res.Events)
	if got["FISHHAWK_TEST_HOST_SECRET"] != "" {
		t.Errorf("FISHHAWK_TEST_HOST_SECRET = %q, want empty (BaseEnv must replace the os.Environ() seed, not extend it)", got["FISHHAWK_TEST_HOST_SECRET"])
	}
	if got["ANTHROPIC_API_KEY"] != "sk-base-overlay" {
		t.Errorf("ANTHROPIC_API_KEY = %q, want sk-base-overlay (API-key overlay must still apply on a BaseEnv seed)", got["ANTHROPIC_API_KEY"])
	}
	if got["FISHHAWK_BACKEND_URL"] != "https://api.fishhawk.test" {
		t.Errorf("FISHHAWK_BACKEND_URL = %q, want https://api.fishhawk.test (Invocation.Env overlay must still apply on a BaseEnv seed)", got["FISHHAWK_BACKEND_URL"])
	}
}

// TestInvoke_EmptyBaseEnvSeedsEmptyEnv pins the default-deny corner: a
// non-nil EMPTY BaseEnv (with no overlays) must seed an EMPTY child env,
// not fall back to inherit-parent-env. The only entry the child then
// receives is the run-agent marker the adapter stamps last (#3945), which
// cannot put the child into helper mode. os/exec treats a nil cmd.Env as
// "inherit", so a copy that yields nil (e.g. append onto a nil slice)
// would silently leak the whole runner env. The helper selectors are set
// on the PARENT env only: if the child inherited anything it would enter
// helper mode and echo the secret; with the correct empty seed it never
// enters helper mode and emits no kind=env event.
func TestInvoke_EmptyBaseEnvSeedsEmptyEnv(t *testing.T) {
	t.Setenv("GO_HELPER_PROCESS", "1")
	t.Setenv("HELPER_MODE", "echo_env_base")
	t.Setenv("FISHHAWK_TEST_HOST_SECRET", "leaked-host-secret")
	inv := &Invoker{Cmd: nilEnvHelperCommand(), Now: frozenNow()}
	res, err := inv.Invoke(context.Background(), agent.Invocation{BaseEnv: []string{}})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !res.OK {
		t.Fatalf("OK = false: %s", res.FailureReason)
	}
	for _, ev := range res.Events {
		if ev.Kind == "env" {
			t.Fatalf("child entered helper mode on an inherited env: %s (empty BaseEnv must seed an EMPTY env, not inherit)", ev.Payload)
		}
	}
}

// TestInvoke_NilBaseEnvInheritsParentEnv pins the nil-preservation
// contract: with BaseEnv nil AND no pre-set cmd.Env, the adapter seeds the
// child from os.Environ() exactly as before BaseEnv existed — an inherited
// parent-env var is visible to the child.
func TestInvoke_NilBaseEnvInheritsParentEnv(t *testing.T) {
	// The helper-process selectors AND the canary all travel via the
	// inherited parent env — the very mechanism under test.
	t.Setenv("GO_HELPER_PROCESS", "1")
	t.Setenv("HELPER_MODE", "echo_env_base")
	t.Setenv("FISHHAWK_TEST_HOST_SECRET", "inherited-visible")
	inv := &Invoker{
		Cmd: nilEnvHelperCommand(),
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !res.OK {
		t.Fatalf("OK = false: %s", res.FailureReason)
	}
	got := envEvents(t, res.Events)
	if got["FISHHAWK_TEST_HOST_SECRET"] != "inherited-visible" {
		t.Errorf("FISHHAWK_TEST_HOST_SECRET = %q, want inherited-visible (nil BaseEnv must preserve the os.Environ() seed)", got["FISHHAWK_TEST_HOST_SECRET"])
	}
}

func TestInvoke_StartsWithInvocationStart(t *testing.T) {
	// Run a no-op helper just to assert event-shape invariants the
	// other tests would also catch but make implicit.
	inv := &Invoker{Cmd: helperCommand("happy"), Now: frozenNow()}
	res, _ := inv.Invoke(context.Background(), agent.Invocation{
		RunID: "rid", Stage: "plan",
	})
	if len(res.Events) == 0 {
		t.Fatal("no events captured")
	}
	first := res.Events[0]
	if first.Kind != "invocation_start" {
		t.Errorf("first event kind = %q, want invocation_start", first.Kind)
	}
	if !strings.Contains(string(first.Payload), `"run_id":"rid"`) {
		t.Errorf("invocation_start payload missing run_id: %s", first.Payload)
	}
}

func TestNew_DefaultsBinary(t *testing.T) {
	// Ensures the public constructor doesn't accidentally hard-code
	// a different default than DefaultBinary.
	inv := New("k")
	if inv.Binary != "" {
		t.Errorf("Binary = %q, want empty (resolved at Invoke time)", inv.Binary)
	}
	if inv.APIKey != "k" {
		t.Errorf("APIKey = %q, want k", inv.APIKey)
	}
	// New defaults the thinking-block retry budget at construction so a
	// zero value on a struct literal unambiguously disables retry.
	if inv.MaxThinkingBlockRetries != 1 {
		t.Errorf("MaxThinkingBlockRetries = %d, want 1", inv.MaxThinkingBlockRetries)
	}
}

func TestIsThinkingBlock400_TruthTable(t *testing.T) {
	// The exact result string observed in run 657ade99 (issue #574
	// impl) — pins the detection so wording drift fails loudly.
	const realResult = `{"type":"result","subtype":"error","is_error":true,"api_error_status":400,"result":"messages.1.content.0.thinking: thinking or redacted_thinking blocks in the latest assistant message cannot be modified"}`
	cases := []struct {
		name    string
		payload string
		stderr  string
		want    bool
	}{
		{"real_trace_string", realResult, "", true},
		{"marker_in_stderr_only", "", "API Error 400: thinking blocks cannot be modified", true},
		{"generic_400_not_thinking", `{"type":"result","is_error":true,"api_error_status":400,"result":"context length exceeded"}`, "", false},
		{"status_400_but_no_modify_phrase", `{"type":"result","api_error_status":400,"result":"thinking budget exhausted"}`, "", false},
		{"marker_phrases_but_status_not_400", `{"type":"result","api_error_status":429,"result":"thinking blocks cannot be modified"}`, "", false},
		{"unrelated_error", `{"type":"result","is_error":true,"result":"file not found"}`, "boom", false},
		{"empty", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := isThinkingBlock400([]byte(tc.payload), tc.stderr)
			if got != tc.want {
				t.Errorf("isThinkingBlock400(%q, %q) = %v, want %v", tc.payload, tc.stderr, got, tc.want)
			}
		})
	}
}

func TestInvoke_ThinkingBlockRetrySucceeds(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "attempt.marker")
	inv := &Invoker{
		Cmd:                     helperCommandWithEnv("thinking_block_then_ok", "MARKER_FILE="+marker),
		Now:                     frozenNow(),
		MaxThinkingBlockRetries: 1,
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{Stage: "implement"})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !res.OK {
		t.Fatalf("OK = false; FailureReason = %q", res.FailureReason)
	}
	// Two attempts ran: two invocation_start events with an agent_retry
	// marker between them.
	var starts, retries int
	for _, ev := range res.Events {
		switch ev.Kind {
		case "invocation_start":
			starts++
		case "agent_retry":
			retries++
			if !strings.Contains(string(ev.Payload), `"reason":"agent_api_thinking_block"`) {
				t.Errorf("agent_retry payload missing reason: %s", ev.Payload)
			}
		}
	}
	if starts != 2 {
		t.Errorf("invocation_start count = %d, want 2", starts)
	}
	if retries != 1 {
		t.Errorf("agent_retry count = %d, want 1", retries)
	}
	// Tokens are cumulative; only the successful attempt reports usage.
	if res.TokensUsed != 30 {
		t.Errorf("TokensUsed = %d, want 30 (cumulative)", res.TokensUsed)
	}
}

func TestInvoke_ThinkingBlockRetryExhausted(t *testing.T) {
	inv := &Invoker{
		Cmd:                     helperCommand("thinking_block"),
		Now:                     frozenNow(),
		MaxThinkingBlockRetries: 1,
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{Stage: "implement"})
	if !errors.Is(err, agent.ErrAgentThinkingBlock) {
		t.Fatalf("err = %v, want wrapping ErrAgentThinkingBlock", err)
	}
	if errors.Is(err, agent.ErrAgentFailed) {
		t.Error("ErrAgentThinkingBlock must not wrap ErrAgentFailed")
	}
	if res.OK {
		t.Error("OK = true on exhausted retry")
	}
	if res.FailureCategory != "A" {
		t.Errorf("FailureCategory = %q, want A (so stage-level retry still sees category A)", res.FailureCategory)
	}
	// Exactly maxAttempts = MaxThinkingBlockRetries+1 = 2 attempts.
	var starts, retries int
	var lastEnd string
	for _, ev := range res.Events {
		switch ev.Kind {
		case "invocation_start":
			starts++
		case "agent_retry":
			retries++
		case "invocation_end":
			lastEnd = string(ev.Payload)
		}
	}
	if starts != 2 {
		t.Errorf("invocation_start count = %d, want 2", starts)
	}
	if retries != 1 {
		t.Errorf("agent_retry count = %d, want 1", retries)
	}
	if !strings.Contains(lastEnd, `"outcome":"agent_api_thinking_block"`) {
		t.Errorf("final invocation_end outcome not agent_api_thinking_block: %s", lastEnd)
	}
}

func TestInvoke_ThinkingBlockNoRetryWhenDisabled(t *testing.T) {
	// MaxThinkingBlockRetries == 0 (struct literal default) means a
	// single attempt, no retry, even for a thinking-block fault.
	inv := &Invoker{
		Cmd: helperCommand("thinking_block"),
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{})
	if !errors.Is(err, agent.ErrAgentThinkingBlock) {
		t.Fatalf("err = %v, want ErrAgentThinkingBlock", err)
	}
	var starts int
	for _, ev := range res.Events {
		if ev.Kind == "invocation_start" {
			starts++
		}
	}
	if starts != 1 {
		t.Errorf("invocation_start count = %d, want 1 (retry disabled)", starts)
	}
}

func TestInvoke_RespawnIsStateless(t *testing.T) {
	// Each attempt must be a fresh, stateless exec: no --continue or
	// --resume can leak the corrupted thinking-block history into the
	// retry. Capture every attempt's argv and assert.
	marker := filepath.Join(t.TempDir(), "attempt.marker")
	var argvs [][]string
	inv := &Invoker{
		Now:                     frozenNow(),
		MaxThinkingBlockRetries: 1,
		Cmd: func(ctx context.Context, name string, args ...string) *exec.Cmd {
			argvs = append(argvs, append([]string(nil), args...))
			c := exec.CommandContext(ctx, os.Args[0], "-test.run=TestHelperProcess")
			c.Env = append(os.Environ(),
				"GO_HELPER_PROCESS=1",
				"HELPER_MODE=thinking_block_then_ok",
				"MARKER_FILE="+marker,
			)
			return c
		},
	}
	if _, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p"}); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if len(argvs) != 2 {
		t.Fatalf("attempts = %d, want 2", len(argvs))
	}
	for i, argv := range argvs {
		for _, a := range argv {
			if a == "--continue" || a == "--resume" {
				t.Errorf("attempt %d argv carries stateful flag %q: %v", i, a, argv)
			}
		}
	}
}

func TestInvoke_GenericExitNoRetry(t *testing.T) {
	// A plain non-zero exit with no thinking-block marker must map to
	// ErrAgentFailed with a single attempt — no false-positive retry.
	inv := &Invoker{
		Cmd:                     helperCommand("error"),
		Now:                     frozenNow(),
		MaxThinkingBlockRetries: 1,
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{})
	if !errors.Is(err, agent.ErrAgentFailed) {
		t.Fatalf("err = %v, want ErrAgentFailed", err)
	}
	if errors.Is(err, agent.ErrAgentThinkingBlock) {
		t.Error("generic exit must not be classified as thinking-block")
	}
	var starts int
	for _, ev := range res.Events {
		if ev.Kind == "invocation_start" {
			starts++
		}
	}
	if starts != 1 {
		t.Errorf("invocation_start count = %d, want 1 (no retry on generic failure)", starts)
	}
}

// TestInvoke_ExternalAPIError asserts the terminal 5xx external-API arm
// (#1548): a non-zero exit whose terminal result event carries a 5xx
// api_error_status is classified category-A with the ErrExternalAPI
// sentinel, lifts the status onto Result.APIErrorStatus, and embeds the
// stable "terminal external API error <N>" phrase (naming the status) in
// the failure reason — with no retry (single attempt).
func TestInvoke_ExternalAPIError(t *testing.T) {
	inv := &Invoker{
		Cmd:                     helperCommand("external_api_529"),
		Now:                     frozenNow(),
		MaxThinkingBlockRetries: 1,
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{})
	if !errors.Is(err, agent.ErrExternalAPI) {
		t.Fatalf("err = %v, want wrapping ErrExternalAPI", err)
	}
	// A terminal external-API error is NOT the thinking-block fault and must
	// not be classified as one.
	if errors.Is(err, agent.ErrAgentThinkingBlock) {
		t.Error("external-API error must not be classified as thinking-block")
	}
	if res.OK {
		t.Error("OK = true on external-API error")
	}
	if res.FailureCategory != "A" {
		t.Errorf("FailureCategory = %q, want A", res.FailureCategory)
	}
	if res.APIErrorStatus != 529 {
		t.Errorf("APIErrorStatus = %d, want 529", res.APIErrorStatus)
	}
	if !strings.Contains(res.FailureReason, "529") {
		t.Errorf("FailureReason = %q, want it to name status 529", res.FailureReason)
	}
	if !strings.Contains(res.FailureReason, "terminal external API error") {
		t.Errorf("FailureReason = %q, want the stable phrase", res.FailureReason)
	}
	// No retry: exactly one attempt (a re-run would just re-hit the incident).
	var starts int
	for _, ev := range res.Events {
		if ev.Kind == "invocation_start" {
			starts++
		}
	}
	if starts != 1 {
		t.Errorf("invocation_start count = %d, want 1 (no retry on external-API error)", starts)
	}
}

// TestInvoke_NonExternalAPIErrorStaysAgentError is the regression guard for
// the arm ordering: a plain non-zero exit with NO api_error_status stays a
// generic agent_error (ErrAgentFailed) with APIErrorStatus==0 — the >=500
// arm must not swallow ordinary failures.
func TestInvoke_NonExternalAPIErrorStaysAgentError(t *testing.T) {
	inv := &Invoker{
		Cmd: helperCommand("error"),
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{})
	if !errors.Is(err, agent.ErrAgentFailed) {
		t.Fatalf("err = %v, want ErrAgentFailed", err)
	}
	if errors.Is(err, agent.ErrExternalAPI) {
		t.Error("a status-less agent error must not be classified as external-API")
	}
	if res.APIErrorStatus != 0 {
		t.Errorf("APIErrorStatus = %d, want 0 for a non-external-API failure", res.APIErrorStatus)
	}
}

// TestTerminalAPIErrorStatus_TruthTable pins the helper's extraction: a 5xx
// status is returned, an absent/unparseable/non-5xx payload yields 0 (the
// arm ordering then keeps a non-5xx failure on the generic path).
func TestTerminalAPIErrorStatus_TruthTable(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		want    int
	}{
		{"status_529", `{"type":"result","is_error":true,"api_error_status":529,"result":"Overloaded"}`, 529},
		{"status_503", `{"type":"result","api_error_status":503}`, 503},
		{"status_400_thinking", `{"type":"result","api_error_status":400,"result":"x"}`, 400},
		{"no_status_field", `{"type":"result","is_error":true,"result":"boom"}`, 0},
		{"unparseable", `not json`, 0},
		{"empty", "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := terminalAPIErrorStatus([]byte(tc.payload)); got != tc.want {
				t.Errorf("terminalAPIErrorStatus(%q) = %d, want %d", tc.payload, got, tc.want)
			}
		})
	}
}

// assistantWrite builds an assistant stream-json line carrying a single
// file-writing tool_use targeting path.
func assistantWrite(tool, field, path string) []byte {
	return []byte(fmt.Sprintf(
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":%q,"input":{%q:%q}}]}}`,
		tool, field, path))
}

func TestOutOfTreeWrites(t *testing.T) {
	// workDir is a real, existing dir; its deepest-existing-ancestor is
	// itself, so containment of NEW files under it must resolve cleanly.
	// NOTE: the test sandbox often sets TMPDIR under /tmp, so t.TempDir()
	// lands inside the /tmp allowlist — to test genuine working-dir
	// containment independent of /tmp, the in/out-of-tree cases use
	// roots={workDir} only and a synthetic out-of-tree absolute path.
	workDir := t.TempDir()
	allowed := append([]string{workDir}, allowedExtraDirs...)
	const outside = "/opt/fishhawk-oot-test"

	// Portable symlink case: linkDir is a symlink to realRoot. A write
	// through the symlinked path must be judged inside realRoot.
	realRoot := t.TempDir()
	linkDir := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(realRoot, linkDir); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	cases := []struct {
		name    string
		line    []byte
		roots   []string
		wantOOT bool
	}{
		{
			// Condition (1): a NEW (not-yet-created) in-tree file must
			// NOT be flagged — containment resolves against the deepest
			// existing ancestor (workDir), not the target itself.
			name:    "in_tree_new_file_not_flagged",
			line:    assistantWrite("Edit", "file_path", filepath.Join(workDir, "pkg", "new.go")),
			roots:   []string{workDir},
			wantOOT: false,
		},
		{
			// Condition (1): a NEW out-of-tree file IS flagged.
			name:    "out_of_tree_new_file_flagged",
			line:    assistantWrite("Write", "file_path", filepath.Join(outside, "sub", "new.txt")),
			roots:   []string{workDir},
			wantOOT: true,
		},
		{
			name:    "home_like_path_flagged",
			line:    assistantWrite("Edit", "file_path", "/some/operator/.claude/memory.md"),
			roots:   []string{workDir},
			wantOOT: true,
		},
		{
			name:    "under_allowlisted_tmp_not_flagged",
			line:    assistantWrite("Write", "file_path", "/tmp/fishhawk-plan.json"),
			roots:   allowed,
			wantOOT: false,
		},
		{
			// macOS: /tmp is a symlink to /private/tmp and the agent
			// emits the resolved /private/tmp form. Build that resolved
			// form explicitly and assert it's still inside the /tmp root.
			name:    "tmp_resolved_symlink_form_not_flagged",
			line:    assistantWrite("Write", "file_path", filepath.Join(resolveSymlinks("/tmp"), "fishhawk-plan.json")),
			roots:   []string{"/tmp"},
			wantOOT: false,
		},
		{
			name:    "symlinked_root_resolved_not_flagged",
			line:    assistantWrite("Write", "file_path", filepath.Join(linkDir, "out.txt")),
			roots:   []string{realRoot},
			wantOOT: false,
		},
		{
			name:    "notebook_edit_out_of_tree_flagged",
			line:    assistantWrite("NotebookEdit", "notebook_path", filepath.Join(outside, "nb.ipynb")),
			roots:   []string{workDir},
			wantOOT: true,
		},
		{
			// Bash is the unconfinable escape hatch — its tool_use is not
			// a direct filesystem write and must NOT be flagged here.
			name:    "bash_tool_use_not_flagged",
			line:    []byte(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"echo x > /etc/passwd"}}]}}`),
			roots:   allowed,
			wantOOT: false,
		},
		{
			name:    "read_tool_use_not_flagged",
			line:    assistantWrite("Read", "file_path", "/etc/hosts"),
			roots:   allowed,
			wantOOT: false,
		},
		{
			name:    "non_assistant_line_not_flagged",
			line:    []byte(`{"type":"result","usage":{"input_tokens":1,"output_tokens":1}}`),
			roots:   allowed,
			wantOOT: false,
		},
		{
			name:    "malformed_line_not_flagged",
			line:    []byte(`not json at all`),
			roots:   allowed,
			wantOOT: false,
		},
		{
			name:    "empty_line_not_flagged",
			line:    []byte(``),
			roots:   allowed,
			wantOOT: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := outOfTreeWrites(tc.line, tc.roots)
			if tc.wantOOT && len(got) == 0 {
				t.Fatalf("expected an out-of-tree write, got none")
			}
			if !tc.wantOOT && len(got) != 0 {
				t.Fatalf("expected no out-of-tree write, got %+v", got)
			}
		})
	}
}

// TestInvoke_OutOfTreeWriteSurfaced drives the full scan->detector->
// event path through Invoke: a single out-of-tree Write tool_use lands
// exactly one out_of_tree_write event in Result.Events while Result.OK
// stays true (surfacing must never fail the stage).
func TestInvoke_OutOfTreeWriteSurfaced(t *testing.T) {
	workDir := t.TempDir()
	// Synthetic path outside both workDir and the /tmp allowlist. (The
	// test sandbox puts t.TempDir() under /tmp, so a temp path would be
	// in-allowlist; /opt/... is genuinely out of tree. The helper only
	// prints the path — nothing is written — so it need not exist.)
	const ootPath = "/opt/fishhawk-oot-test/escaped.txt"
	inv := &Invoker{
		Cmd: helperCommandWithEnv("out_of_tree_write", "OOT_PATH="+ootPath),
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		RunID:      "rid-oot",
		Stage:      "implement",
		WorkingDir: workDir,
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !res.OK {
		t.Fatalf("OK = false; surfacing must not fail the stage: %q", res.FailureReason)
	}
	var oot []agent.Event
	for _, ev := range res.Events {
		if ev.Kind == "out_of_tree_write" {
			oot = append(oot, ev)
		}
	}
	if len(oot) != 1 {
		t.Fatalf("out_of_tree_write events = %d, want 1:\n%+v", len(oot), res.Events)
	}
	payload := string(oot[0].Payload)
	if !strings.Contains(payload, ootPath) {
		t.Errorf("event missing path %q: %s", ootPath, payload)
	}
	if !strings.Contains(payload, `"tool":"Write"`) {
		t.Errorf("event missing tool=Write: %s", payload)
	}
	if !strings.Contains(payload, `"run_id":"rid-oot"`) {
		t.Errorf("event missing run_id: %s", payload)
	}
	if !strings.Contains(payload, `"stage":"implement"`) {
		t.Errorf("event missing stage: %s", payload)
	}
}

func TestToolCallSignatures(t *testing.T) {
	cases := []struct {
		name string
		line string
		want []string
	}{
		{
			name: "single_tool_use",
			line: `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"a.go"}}]}}`,
			want: []string{`Read {"file_path":"a.go"}`},
		},
		{
			name: "multiple_tool_uses_one_line",
			line: `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"a.go"}},{"type":"tool_use","name":"Bash","input":{"command":"ls"}}]}}`,
			want: []string{`Read {"file_path":"a.go"}`, `Bash {"command":"ls"}`},
		},
		{
			// Key order in the input must not change the signature — the
			// canonicaliser sorts object keys.
			name: "key_order_canonicalised",
			line: `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"new":"y","file_path":"a.go"}}]}}`,
			want: []string{`Edit {"file_path":"a.go","new":"y"}`},
		},
		{
			name: "non_assistant_line",
			line: `{"type":"result","usage":{"input_tokens":1,"output_tokens":1}}`,
			want: nil,
		},
		{
			name: "text_block_no_tool",
			line: `{"type":"assistant","message":{"content":[{"type":"text","text":"thinking"}]}}`,
			want: nil,
		},
		{
			name: "malformed_line",
			line: `not json`,
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := toolCallSignatures([]byte(tc.line))
			if len(got) != len(tc.want) {
				t.Fatalf("signatures = %#v, want %#v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("signature[%d] = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestInvoke_LoopDetected drives the full scan->detector->abort path: a
// helper that emits a run of identical tool_use lines trips the detector
// (LoopThreshold lowered for determinism) and the stage fails with
// agent.ErrLoopDetected, category A, a loop_detected event, and a reason
// naming the count.
func TestInvoke_LoopDetected(t *testing.T) {
	inv := &Invoker{
		Cmd:           helperCommand("loop"),
		Now:           frozenNow(),
		LoopThreshold: 4,
		// A deliberately HIGH wait threshold makes this test
		// DISCRIMINATING for the #2758 tier: if `go test ./...` were
		// misclassified as a wait-poll it would be held to 1000 and this
		// test would go red rather than passing incidentally.
		WaitPollThreshold: 1000,
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		RunID: "rid-loop", Stage: "implement", Prompt: "go",
	})
	if !errors.Is(err, agent.ErrLoopDetected) {
		t.Fatalf("err = %v, want wrapping ErrLoopDetected", err)
	}
	if errors.Is(err, agent.ErrAgentFailed) {
		t.Error("ErrLoopDetected must not wrap ErrAgentFailed")
	}
	if res.OK {
		t.Error("OK = true on loop detected")
	}
	if res.FailureCategory != "A" {
		t.Errorf("FailureCategory = %q, want A", res.FailureCategory)
	}
	if !strings.Contains(res.FailureReason, "loop detected") {
		t.Errorf("FailureReason = %q, want it to mention 'loop detected'", res.FailureReason)
	}
	if !strings.Contains(res.FailureReason, "4 identical") {
		t.Errorf("FailureReason = %q, want it to name the count (4)", res.FailureReason)
	}
	if strings.Contains(res.FailureReason, "wait-poll") {
		t.Errorf("FailureReason = %q, must not name the wait-poll tier for a non-wait loop", res.FailureReason)
	}
	var loopEvents int
	for _, ev := range res.Events {
		if ev.Kind == "loop_detected" {
			loopEvents++
			if !strings.Contains(string(ev.Payload), `"count":4`) {
				t.Errorf("loop_detected payload missing count: %s", ev.Payload)
			}
			if !strings.Contains(string(ev.Payload), `"run_id":"rid-loop"`) {
				t.Errorf("loop_detected payload missing run_id: %s", ev.Payload)
			}
			// The base tier is reported as such (#2758).
			if !strings.Contains(string(ev.Payload), `"wait_poll":false`) {
				t.Errorf("loop_detected payload missing wait_poll:false: %s", ev.Payload)
			}
			if !strings.Contains(string(ev.Payload), `"threshold":4`) {
				t.Errorf("loop_detected payload missing threshold:4: %s", ev.Payload)
			}
		}
	}
	if loopEvents != 1 {
		t.Errorf("loop_detected event count = %d, want 1", loopEvents)
	}
}

// TestInvoke_NoLoopOnVariedTools confirms the detector does not false-abort
// a legitimate trace of varied tool calls with a couple of benign repeats.
func TestInvoke_NoLoopOnVariedTools(t *testing.T) {
	inv := &Invoker{
		Cmd:           helperCommand("varied_tools"),
		Now:           frozenNow(),
		LoopThreshold: 3,
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		RunID: "rid-varied", Stage: "implement", Prompt: "go",
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !res.OK {
		t.Fatalf("OK = false; varied tools must not trip the loop detector: %q", res.FailureReason)
	}
	for _, ev := range res.Events {
		if ev.Kind == "loop_detected" {
			t.Errorf("loop_detected event emitted on a varied-tool trace: %s", ev.Payload)
		}
	}
}

// TestIsSanctionedWaitPoll is the pure-predicate table for the #1273
// loop-detector exemption. It covers the EXEMPT form (the documented
// scope-amendments wait-poll) and the false-positive cases that MUST still
// be counted by the detector (binding condition 1): a wait= that is not a
// query param of the scope-amendments path, a non-curl Bash command that
// merely contains both substrings, the non-waiting amendments GET, and a
// non-Bash tool whose input contains the substrings.
func TestIsSanctionedWaitPoll(t *testing.T) {
	cases := []struct {
		name string
		sig  string
		want bool
	}{
		{
			// EXEMPT: wait= is the sole query parameter.
			name: "exempt_wait_query_only",
			sig:  `Bash {"command":"curl -s $FISHHAWK_BACKEND_URL/v0/runs/r/scope-amendments?wait=30"}`,
			want: true,
		},
		{
			// EXEMPT: wait= introduced by '&' after another query param.
			name: "exempt_wait_after_other_param",
			sig:  `Bash {"command":"curl -s $FISHHAWK_BACKEND_URL/v0/runs/r/scope-amendments?status=pending&wait=30"}`,
			want: true,
		},
		{
			// (c) Non-waiting amendments GET (no wait=) — still counts.
			name: "non_waiting_get",
			sig:  `Bash {"command":"curl -s $FISHHAWK_BACKEND_URL/v0/runs/r/scope-amendments"}`,
			want: false,
		},
		{
			// (a) scope-amendments present + a wait= that is NOT a query
			// param of that path — still counts.
			name: "wait_not_query_param",
			sig:  `Bash {"command":"curl $URL/scope-amendments && echo wait=now"}`,
			want: false,
		},
		{
			// (a) variant: a non-wait query param, with the unrelated wait=
			// after the URL token ends — still counts.
			name: "other_query_param_unrelated_wait",
			sig:  `Bash {"command":"curl \"$URL/scope-amendments?status=pending\" ; sleep wait=5"}`,
			want: false,
		},
		{
			// (b) Non-curl Bash command that merely contains both strings —
			// still counts.
			name: "non_curl_both_substrings",
			sig:  `Bash {"command":"echo scope-amendments wait=30"}`,
			want: false,
		},
		{
			// (d) Non-Bash tool whose input contains the substrings —
			// still counts.
			name: "non_bash_tool",
			sig:  `Read {"file_path":"scope-amendments?wait=30"}`,
			want: false,
		},
		{
			// Unrelated Bash command, neither substring — still counts.
			name: "unrelated_bash",
			sig:  `Bash {"command":"go test ./..."}`,
			want: false,
		},
		{
			// Empty signature is never a wait-poll; the existing empty-sig
			// no-op contract in loopdetect.go is unaffected.
			name: "empty",
			sig:  "",
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isSanctionedWaitPoll(tc.sig); got != tc.want {
				t.Errorf("isSanctionedWaitPoll(%q) = %v, want %v", tc.sig, got, tc.want)
			}
		})
	}
}

// TestInvoke_NoLoopOnSanctionedWaitPoll drives the full scan->detector path
// with a run of identical SANCTIONED wait-poll Bash calls well above the
// threshold: the exemption (#1273) means the detector never trips and the
// stage succeeds (no loop_detected event, no agent.ErrLoopDetected).
func TestInvoke_NoLoopOnSanctionedWaitPoll(t *testing.T) {
	inv := &Invoker{
		Cmd:           helperCommand("wait_poll_loop"),
		Now:           frozenNow(),
		LoopThreshold: 4,
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		RunID: "rid-wait", Stage: "implement", Prompt: "go",
	})
	if errors.Is(err, agent.ErrLoopDetected) {
		t.Fatalf("sanctioned wait-poll tripped the loop detector: %v", err)
	}
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !res.OK {
		t.Fatalf("OK = false; sanctioned wait-poll must not trip the loop detector: %q", res.FailureReason)
	}
	for _, ev := range res.Events {
		if ev.Kind == "loop_detected" {
			t.Errorf("loop_detected event emitted on a sanctioned wait-poll trace: %s", ev.Payload)
		}
	}
}

// TestInvoke_SanctionedAmendmentWaitPoll_BoundEndsWait pins the #5412 bound:
// the 31st CONSECUTIVE sanctioned wait-poll (default limit 30) stops the
// agent with agent.ErrAmendmentWaitExpired, never a category-A loop. The
// trailing 50 lines and success result after poll 31 are what make a deleted
// bound observable: without it the adapter reads on and returns nil.
func TestInvoke_SanctionedAmendmentWaitPoll_BoundEndsWait(t *testing.T) {
	inv := &Invoker{
		Cmd: helperCommand("amend_wait_bound"),
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		RunID: "rid-amend", Stage: "implement", Prompt: "go",
	})
	if !errors.Is(err, agent.ErrAmendmentWaitExpired) {
		t.Fatalf("err = %v, want agent.ErrAmendmentWaitExpired", err)
	}
	if errors.Is(err, agent.ErrLoopDetected) || errors.Is(err, agent.ErrAgentFailed) {
		t.Errorf("err = %v must not be ErrLoopDetected or ErrAgentFailed", err)
	}
	if res.OK {
		t.Error("OK = true; the bound must stop the agent before its success result")
	}
	if res.FailureCategory != "" {
		t.Errorf("FailureCategory = %q, want empty (the runner parks or stamps C itself)", res.FailureCategory)
	}
	var expired int
	for _, ev := range res.Events {
		switch ev.Kind {
		case "amendment_wait_expired":
			expired++
			var p struct {
				Count int    `json:"count"`
				Limit int    `json:"limit"`
				RunID string `json:"run_id"`
				Stage string `json:"stage"`
			}
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				t.Fatalf("decode amendment_wait_expired payload: %v", err)
			}
			if p.Count != 31 || p.Limit != 30 || p.RunID != "rid-amend" || p.Stage != "implement" {
				t.Errorf("amendment_wait_expired payload = %+v, want count 31 limit 30 rid-amend/implement", p)
			}
		case "loop_detected":
			t.Errorf("loop_detected emitted on the amendment wait bound: %s", ev.Payload)
		}
		if strings.HasPrefix(ev.Kind, "result") {
			t.Errorf("the success result after the bound was consumed (event %q)", ev.Kind)
		}
	}
	if expired != 1 {
		t.Errorf("amendment_wait_expired events = %d, want exactly 1", expired)
	}
	if !strings.Contains(res.FailureReason, "31 consecutive polls, limit 30") {
		t.Errorf("FailureReason = %q, want the count and limit", res.FailureReason)
	}
}

// TestInvoke_SanctionedAmendmentWaitPoll_CompliantAgentNotStopped: exactly
// the limit of consecutive polls (30) followed by real work and success must
// not trip; the bound is `>` the limit, not `>=`.
func TestInvoke_SanctionedAmendmentWaitPoll_CompliantAgentNotStopped(t *testing.T) {
	inv := &Invoker{
		Cmd: helperCommand("amend_wait_compliant"),
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		RunID: "rid-amend-ok", Stage: "implement", Prompt: "go",
	})
	if err != nil {
		t.Fatalf("Invoke: %v (30 polls sit ON the limit and must not trip)", err)
	}
	if !res.OK {
		t.Fatalf("OK = false: %q", res.FailureReason)
	}
	for _, ev := range res.Events {
		if ev.Kind == "amendment_wait_expired" {
			t.Errorf("amendment_wait_expired emitted at the limit: %s", ev.Payload)
		}
	}
}

// TestInvoke_SanctionedAmendmentWaitPoll_InterleavedWorkResets: 20 polls, a
// Read, then 20 more polls. Real work between polls resets the consecutive
// count, so 40 polls in total never trip the 30 limit.
func TestInvoke_SanctionedAmendmentWaitPoll_InterleavedWorkResets(t *testing.T) {
	inv := &Invoker{
		Cmd: helperCommand("amend_wait_interleaved"),
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		RunID: "rid-amend-reset", Stage: "implement", Prompt: "go",
	})
	if err != nil {
		t.Fatalf("Invoke: %v (interleaved work must reset the consecutive count)", err)
	}
	if !res.OK {
		t.Fatalf("OK = false: %q", res.FailureReason)
	}
}

// TestInvoke_AmendmentWaitPollLimit_Seam: a lowered limit trips sooner, and
// the event carries the configured limit.
func TestInvoke_AmendmentWaitPollLimit_Seam(t *testing.T) {
	inv := &Invoker{
		Cmd:                    helperCommand("amend_wait_interleaved"),
		Now:                    frozenNow(),
		AmendmentWaitPollLimit: 5,
	}
	_, err := inv.Invoke(context.Background(), agent.Invocation{
		RunID: "rid-amend-seam", Stage: "implement", Prompt: "go",
	})
	if !errors.Is(err, agent.ErrAmendmentWaitExpired) {
		t.Fatalf("err = %v, want agent.ErrAmendmentWaitExpired with limit 5", err)
	}
}

// TestInvoke_LoopDetectedNotResetByWaitPolls proves the skip is a true no-op
// rather than a reset: a real identical-call loop interleaved with sanctioned
// wait-polls still trips (the wait-polls neither count toward nor reset the
// real streak), and the tripping signature is the real repeated call.
func TestInvoke_LoopDetectedNotResetByWaitPolls(t *testing.T) {
	inv := &Invoker{
		Cmd:           helperCommand("loop_with_wait_polls"),
		Now:           frozenNow(),
		LoopThreshold: 4,
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		RunID: "rid-loop-wait", Stage: "implement", Prompt: "go",
	})
	if !errors.Is(err, agent.ErrLoopDetected) {
		t.Fatalf("err = %v, want wrapping ErrLoopDetected (interleaved wait-polls must not reset a real loop)", err)
	}
	if res.OK {
		t.Error("OK = true on a real loop interleaved with wait-polls")
	}
	var loopEvents int
	for _, ev := range res.Events {
		if ev.Kind == "loop_detected" {
			loopEvents++
			if !strings.Contains(string(ev.Payload), "go test") {
				t.Errorf("loop signature should be the real repeated call, not the wait-poll: %s", ev.Payload)
			}
			if strings.Contains(string(ev.Payload), "scope-amendments") {
				t.Errorf("loop signature must not be the exempt wait-poll: %s", ev.Payload)
			}
		}
	}
	if loopEvents != 1 {
		t.Errorf("loop_detected event count = %d, want 1", loopEvents)
	}
}

// progressHeartbeats parses every stage_progress JSONL line written to
// a ProgressSink buffer, asserting each carries the four expected
// fields. Returns the decoded heartbeats in arrival order.
type heartbeat struct {
	Event         string  `json:"event"`
	ElapsedSecs   *int    `json:"elapsed_seconds"`
	Turns         *int    `json:"turns"`
	TokensSoFar   *int    `json:"tokens_so_far"`
	LastEventKind *string `json:"last_event_kind"`
}

func parseHeartbeats(t *testing.T, raw []byte) []heartbeat {
	t.Helper()
	var hbs []heartbeat
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var hb heartbeat
		if err := json.Unmarshal([]byte(line), &hb); err != nil {
			t.Fatalf("ProgressSink line is not valid JSON: %q: %v", line, err)
		}
		if hb.Event != "stage_progress" {
			t.Fatalf("ProgressSink line has event=%q, want stage_progress: %q", hb.Event, line)
		}
		if hb.ElapsedSecs == nil || hb.Turns == nil || hb.TokensSoFar == nil || hb.LastEventKind == nil {
			t.Fatalf("stage_progress line missing one of the four fields: %q", line)
		}
		hbs = append(hbs, hb)
	}
	return hbs
}

// TestInvokeOnce_ProgressHeartbeats drives invokeOnce against a binary
// that emits several spaced events under a shortened heartbeat
// interval, and asserts heartbeats were written, each is a complete
// well-formed JSON line, and the counters advance across them (#580).
func TestInvokeOnce_ProgressHeartbeats(t *testing.T) {
	var sink bytes.Buffer
	inv := &Invoker{
		Cmd:               helperCommand("spaced"),
		HeartbeatInterval: 20 * time.Millisecond,
		// Note: real Now (default) — frozenNow mutates shared state
		// unsynchronized and would race the heartbeat goroutine under -race.
	}
	res, _, err := inv.invokeOnce(context.Background(), agent.Invocation{
		ProgressSink: &sink,
	})
	if err != nil {
		t.Fatalf("invokeOnce: %v", err)
	}
	if !res.OK {
		t.Fatalf("OK = false; FailureReason = %q", res.FailureReason)
	}

	hbs := parseHeartbeats(t, sink.Bytes())
	if len(hbs) == 0 {
		t.Fatal("no stage_progress heartbeats written to ProgressSink")
	}
	// Counters must be monotonic non-decreasing and the last one must
	// reflect progress past the first event.
	last := hbs[len(hbs)-1]
	if *last.Turns < 1 {
		t.Errorf("final heartbeat turns = %d, want >= 1", *last.Turns)
	}
	for i := 1; i < len(hbs); i++ {
		if *hbs[i].Turns < *hbs[i-1].Turns {
			t.Errorf("turns went backwards: %d then %d", *hbs[i-1].Turns, *hbs[i].Turns)
		}
		if *hbs[i].TokensSoFar < *hbs[i-1].TokensSoFar {
			t.Errorf("tokens_so_far went backwards: %d then %d", *hbs[i-1].TokensSoFar, *hbs[i].TokensSoFar)
		}
	}
	// Heartbeats are ProgressSink-only: they must never enter res.Events.
	for _, ev := range res.Events {
		if ev.Kind == "stage_progress" {
			t.Error("stage_progress leaked into res.Events; must be ProgressSink-only")
		}
	}
}

// TestInvokeOnce_NilProgressSinkNoHeartbeats confirms a nil
// ProgressSink emits zero heartbeats and leaves res.Events as the
// pre-#580 happy path produced it.
func TestInvokeOnce_NilProgressSinkNoHeartbeats(t *testing.T) {
	inv := &Invoker{
		Cmd:               helperCommand("happy"),
		Now:               frozenNow(),
		HeartbeatInterval: time.Millisecond, // would fire constantly if a sink existed
	}
	res, _, err := inv.invokeOnce(context.Background(), agent.Invocation{
		// ProgressSink nil on purpose.
	})
	if err != nil {
		t.Fatalf("invokeOnce: %v", err)
	}
	if !res.OK {
		t.Fatalf("OK = false; FailureReason = %q", res.FailureReason)
	}
	// invocation_start, system.init, assistant, result, invocation_end → 5
	if got, want := len(res.Events), 5; got != want {
		t.Fatalf("Events = %d, want %d (nil sink must not alter event stream)", got, want)
	}
	for _, ev := range res.Events {
		if ev.Kind == "stage_progress" {
			t.Error("stage_progress event present with nil ProgressSink")
		}
	}
}

// TestInvokeOnce_ProgressSinkReturnsPromptly asserts invokeOnce with a
// ProgressSink returns without hanging (no goroutine leak / ticker
// leak) on both the normal-completion and budget-hit early-break paths
// (#580 condition 3).
func TestInvokeOnce_ProgressSinkReturnsPromptly(t *testing.T) {
	cases := []struct {
		name   string
		mode   string
		budget agent.Budget
	}{
		{"normal_completion", "happy", agent.Budget{}},
		{"budget_hit_break", "budget", agent.Budget{MaxTokens: 100}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sink bytes.Buffer
			inv := &Invoker{
				Cmd:               helperCommand(tc.mode),
				HeartbeatInterval: 10 * time.Millisecond,
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _, _ = inv.invokeOnce(context.Background(), agent.Invocation{
					Budget:       tc.budget,
					ProgressSink: &sink,
				})
			}()
			select {
			case <-done:
				// Returned — the heartbeat goroutine was joined, no hang.
			case <-time.After(5 * time.Second):
				t.Fatal("invokeOnce did not return within 5s — goroutine leak / hang")
			}
		})
	}
}

// steppedNow returns a fake clock that advances by step on every call. It
// generalizes frozenNow (which advances 1ms): a large step drives the
// invokeOnce elapsed = now().Sub(start) span past quotaUnavailableMaxWall
// deterministically, with no wall-clock flakiness (#2085).
func steppedNow(step time.Duration) func() time.Time {
	t := time.Date(2026, 5, 2, 9, 30, 0, 0, time.UTC)
	return func() time.Time {
		t = t.Add(step)
		return t
	}
}

// terminalOutcome returns the "outcome" string stamped on the invocation_end
// event (the shipped classification the bundle carries), or "" if absent.
func terminalOutcome(res agent.Result) string {
	for i := len(res.Events) - 1; i >= 0; i-- {
		if res.Events[i].Kind != "invocation_end" {
			continue
		}
		var p struct {
			Outcome string `json:"outcome"`
		}
		if err := json.Unmarshal(res.Events[i].Payload, &p); err == nil {
			return p.Outcome
		}
	}
	return ""
}

func countInvocationStarts(res agent.Result) int {
	n := 0
	for _, ev := range res.Events {
		if ev.Kind == "invocation_start" {
			n++
		}
	}
	return n
}

// TestInvoke_QuotaUnavailable asserts the model-quota-exhaustion arm (#2085):
// a non-zero exit that reached no model call (0 tokens, no model id) within the
// wall-clock bound is classified category-A with the ErrAgentQuotaUnavailable
// sentinel, the stable "could not obtain model quota" reason phrase, the
// agent_quota_unavailable outcome, and NO retry (single attempt).
func TestInvoke_QuotaUnavailable(t *testing.T) {
	inv := &Invoker{
		Cmd:                     helperCommand("quota_unavailable"),
		Now:                     frozenNow(),
		MaxThinkingBlockRetries: 1,
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{})
	if !errors.Is(err, agent.ErrAgentQuotaUnavailable) {
		t.Fatalf("err = %v, want wrapping ErrAgentQuotaUnavailable", err)
	}
	// A quota exhaustion is neither the thinking-block fault nor an
	// external-API incident.
	if errors.Is(err, agent.ErrAgentThinkingBlock) || errors.Is(err, agent.ErrExternalAPI) {
		t.Errorf("quota failure misclassified: %v", err)
	}
	// It deliberately does NOT wrap ErrAgentFailed — it is a peer sentinel, so
	// err_class classification stays unambiguous.
	if errors.Is(err, agent.ErrAgentFailed) {
		t.Error("ErrAgentQuotaUnavailable must NOT wrap ErrAgentFailed (peer sentinel)")
	}
	if res.OK {
		t.Error("OK = true on quota exhaustion")
	}
	if res.FailureCategory != "A" {
		t.Errorf("FailureCategory = %q, want A", res.FailureCategory)
	}
	if !strings.Contains(res.FailureReason, "could not obtain model quota") {
		t.Errorf("FailureReason = %q, want the stable quota phrase", res.FailureReason)
	}
	if got := terminalOutcome(res); got != "agent_quota_unavailable" {
		t.Errorf("invocation_end outcome = %q, want agent_quota_unavailable", got)
	}
	if got := countInvocationStarts(res); got != 1 {
		t.Errorf("invocation_start count = %d, want 1 (quota is not retried in-driver)", got)
	}
}

// TestInvoke_QuotaFingerprintNegativeAndPrecedence drives the terminal switch
// through every negative / precedence mode of the quota fingerprint, asserting
// the SHIPPED sentinel + outcome per mode (#2085):
//   - tokens>0 (a real crash that made progress) => generic agent_error
//   - model!="" (a model call WAS reached) => generic agent_error
//   - elapsed>bound (a slow zero-token hang) => generic agent_error
//   - PRECEDENCE: a zero-token fast exit ALSO carrying a thinking-block marker
//     still classifies thinking-block; one carrying a 5xx api_error_status
//     still classifies external-API.
func TestInvoke_QuotaFingerprintNegativeAndPrecedence(t *testing.T) {
	cases := []struct {
		name        string
		mode        string
		now         func() time.Time
		maxRetries  int
		wantErr     error
		wantOutcome string
		notQuota    bool
	}{
		{
			name:        "tokens_present_stays_agent_error",
			mode:        "error", // emits model + non-zero usage before exit
			now:         frozenNow(),
			wantErr:     agent.ErrAgentFailed,
			wantOutcome: "agent_error",
			notQuota:    true,
		},
		{
			name:        "model_seen_stays_agent_error",
			mode:        "quota_model_seen", // 0 tokens but a model id surfaced
			now:         frozenNow(),
			wantErr:     agent.ErrAgentFailed,
			wantOutcome: "agent_error",
			notQuota:    true,
		},
		{
			name:        "elapsed_over_bound_stays_agent_error",
			mode:        "quota_unavailable",          // the fingerprint shape...
			now:         steppedNow(40 * time.Second), // ...but elapsed > 30s bound
			wantErr:     agent.ErrAgentFailed,
			wantOutcome: "agent_error",
			notQuota:    true,
		},
		{
			name:        "thinking_block_wins_over_quota",
			mode:        "thinking_block", // 0 tokens, no model, fast — matches quota shape
			now:         frozenNow(),
			maxRetries:  0, // no retry so the first-attempt classification is terminal
			wantErr:     agent.ErrAgentThinkingBlock,
			wantOutcome: "agent_api_thinking_block",
			notQuota:    true,
		},
		{
			name:        "external_api_wins_over_quota",
			mode:        "external_api_529", // 0 tokens, no model, fast — matches quota shape
			now:         frozenNow(),
			maxRetries:  1,
			wantErr:     agent.ErrExternalAPI,
			wantOutcome: "external_api",
			notQuota:    true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inv := &Invoker{Cmd: helperCommand(tc.mode), Now: tc.now, MaxThinkingBlockRetries: tc.maxRetries}
			res, err := inv.Invoke(context.Background(), agent.Invocation{})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want wrapping %v", err, tc.wantErr)
			}
			if tc.notQuota && errors.Is(err, agent.ErrAgentQuotaUnavailable) {
				t.Errorf("err = %v, must NOT be classified as quota-unavailable", err)
			}
			if got := terminalOutcome(res); got != tc.wantOutcome {
				t.Errorf("invocation_end outcome = %q, want %q", got, tc.wantOutcome)
			}
		})
	}
}

// TestIsQuotaUnavailable pins the pure fingerprint helper directly: true iff a
// non-zero exit reached no model call (0 tokens, no model) within the bound;
// each discriminator flips it off (#2085).
func TestIsQuotaUnavailable(t *testing.T) {
	errExit := errors.New("exit status 1")
	cases := []struct {
		name    string
		waitErr error
		tokens  int
		model   string
		elapsed time.Duration
		want    bool
	}{
		{"positive_fast_zero_token_no_model", errExit, 0, "", 5 * time.Second, true},
		{"boundary_at_bound_is_inclusive", errExit, 0, "", quotaUnavailableMaxWall, true},
		{"tokens_present", errExit, 52000, "", 5 * time.Second, false},
		{"model_present", errExit, 0, "claude-opus-4-8", 5 * time.Second, false},
		{"elapsed_over_bound", errExit, 0, "", quotaUnavailableMaxWall + time.Nanosecond, false},
		{"no_wait_err", nil, 0, "", 5 * time.Second, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isQuotaUnavailable(tc.waitErr, tc.tokens, tc.model, tc.elapsed); got != tc.want {
				t.Errorf("isQuotaUnavailable(%v, %d, %q, %s) = %v, want %v",
					tc.waitErr, tc.tokens, tc.model, tc.elapsed, got, tc.want)
			}
		})
	}
}

// TestIsWaitPoll is the pure-predicate table for the #2758 wait-poll tier.
// It carries one case per NAMED accept and reject mode, because the
// predicate is what decides whether a signature is held to the base
// threshold or the much higher wait threshold — a false accept is the only
// way a mutating command reaches the higher limit.
func TestIsWaitPoll(t *testing.T) {
	cases := []struct {
		name string
		sig  string
		want bool
	}{
		// ---- accept ----
		{
			// The verbatim signature from run 3490416b (#2758).
			name: "issue_verbatim_tail_poll",
			sig:  `Bash {"command":"tail -2 /tmp/verify-2591.log","description":"Check verify progress"}`,
			want: true,
		},
		{
			// BashOutput is definitionally an await of a backgrounded command.
			name: "bash_output_tool",
			sig:  `BashOutput {"bash_id":"abc123"}`,
			want: true,
		},
		{
			name: "sleep_then_tail_chain",
			sig:  `Bash {"command":"sleep 30 && tail -2 /tmp/verify.log"}`,
			want: true,
		},
		{
			name: "pipeline_of_read_only_commands",
			sig:  `Bash {"command":"tail -50 /tmp/verify.log | grep -c FAIL"}`,
			want: true,
		},
		{
			// Trailing separator leaves an empty segment; tolerated.
			name: "trailing_separator",
			sig:  `Bash {"command":"tail -2 /tmp/verify.log;"}`,
			want: true,
		},
		// ---- reject ----
		{
			// BINDING ASSERTION (approval condition C1). `jobs -x cmd args`
			// substitutes jobspecs and then EXECUTES cmd, so an allow-list
			// carrying `jobs` would wait-class a call that deletes a tree.
			// This case is the regression pin for the CLASS — an argv[0]
			// allow-list cannot express "this command in a read-only mode" —
			// and must stay green if anyone ever re-adds `jobs`.
			name: "jobs_dash_x_executes_and_is_not_wait",
			sig:  `Bash {"command":"jobs -x rm -rf x"}`,
			want: false,
		},
		{
			// C1(b): GNU `date -s` / BSD `date <time>` set the system clock.
			name: "date_can_set_the_clock_and_is_not_wait",
			sig:  `Bash {"command":"date -s 2020-01-01"}`,
			want: false,
		},
		{
			// `pgrep`, `pkill` and `pidwait` are one procps-ng binary with
			// one shared manual page, and `--signal` is in the option set
			// that page documents for the family — so this call can
			// terminate every matched process while carrying no newline,
			// redirect, backtick, `$` or bare `&`. Same CLASS as the `jobs`
			// case above: an allow-listed NAME carries every mode it has,
			// and `pgrep` was admitted on the (wrong) reasoning that the
			// signalling variant is only `pkill`. Regression pin — must
			// stay green if anyone ever re-adds `pgrep`.
			name: "pgrep_signal_can_kill_and_is_not_wait",
			sig:  `Bash {"command":"pgrep --signal KILL pattern"}`,
			want: false,
		},
		{
			// The consequence of the removal above: `pgrep` in ANY mode is
			// no longer wait-classed, because the allow-list cannot
			// distinguish its modes. `ps` and BashOutput cover the need.
			name: "plain_pgrep_not_wait",
			sig:  `Bash {"command":"pgrep -f scripts/test"}`,
			want: false,
		},
		{
			// Redirection mutates: `cat x > y` writes a file.
			name: "redirect_not_wait",
			sig:  `Bash {"command":"cat /tmp/a.log > /tmp/b.log"}`,
			want: false,
		},
		{
			name: "input_redirect_not_wait",
			sig:  `Bash {"command":"grep FAIL < /tmp/verify.log"}`,
			want: false,
		},
		{
			name: "command_substitution_not_wait",
			sig:  `Bash {"command":"tail -2 $(echo /tmp/verify.log)"}`,
			want: false,
		},
		{
			name: "backtick_substitution_not_wait",
			sig:  "Bash {\"command\":\"tail -2 `echo /tmp/verify.log`\"}",
			want: false,
		},
		{
			// The expansion's value is unknown at classification time.
			name: "parameter_expansion_not_wait",
			sig:  `Bash {"command":"tail -2 ${LOG}"}`,
			want: false,
		},
		{
			// A BARE `$VAR` is exactly as opaque as `${VAR}` above, so the
			// `$` sigil is rejected wholesale rather than only in its
			// digraph forms (#2758 review).
			name: "bare_dollar_expansion_not_wait",
			sig:  `Bash {"command":"tail -2 $LOG"}`,
			want: false,
		},
		{
			// The positional-parameter forms are the same class.
			name: "bare_dollar_at_not_wait",
			sig:  `Bash {"command":"tail -2 $@"}`,
			want: false,
		},
		{
			name: "background_ampersand_not_wait",
			sig:  `Bash {"command":"tail -f /tmp/verify.log &"}`,
			want: false,
		},
		{
			// Control for the '&' rejection: '&&' is the accepted operator,
			// so the rejection is specific to a LONE '&'.
			name: "double_ampersand_is_accepted",
			sig:  `Bash {"command":"test -f /tmp/verify.log && tail -2 /tmp/verify.log"}`,
			want: true,
		},
		{
			name: "newline_not_wait",
			sig:  `Bash {"command":"tail -2 /tmp/verify.log\nrm -rf x"}`,
			want: false,
		},
		{
			name: "non_allow_listed_argv0_not_wait",
			sig:  `Bash {"command":"go test ./..."}`,
			want: false,
		},
		{
			// EVERY segment must be allow-listed, not merely the first.
			name: "compound_with_mutating_second_segment",
			sig:  `Bash {"command":"tail -2 /tmp/verify.log; rm -rf x"}`,
			want: false,
		},
		{
			name: "mutating_segment_after_double_ampersand",
			sig:  `Bash {"command":"test -f /tmp/x && truncate -s 0 /tmp/x"}`,
			want: false,
		},
		{
			name: "mutating_segment_after_pipe",
			sig:  `Bash {"command":"cat /tmp/list | xargs rm"}`,
			want: false,
		},
		{
			// A VAR=x prefix hides the real argv[0].
			name: "env_assignment_prefix_not_wait",
			sig:  `Bash {"command":"LC_ALL=C grep FAIL /tmp/verify.log"}`,
			want: false,
		},
		{
			// A path-qualified binary is not the allow-listed bare name.
			name: "path_qualified_binary_not_wait",
			sig:  `Bash {"command":"/bin/rm -rf x"}`,
			want: false,
		},
		{
			// Even a path-qualified ALLOW-LISTED name is rejected: the path
			// may not resolve to the command the name implies.
			name: "path_qualified_allow_listed_name_not_wait",
			sig:  `Bash {"command":"/usr/bin/tail -2 /tmp/verify.log"}`,
			want: false,
		},
		{
			// A tool that is neither Bash nor BashOutput, whose input merely
			// contains a wait-poll-looking command string.
			name: "non_bash_tool_not_wait",
			sig:  `Read {"file_path":"tail -2 /tmp/verify.log"}`,
			want: false,
		},
		{
			// Fail-open exactly like toolCallSignatures: an unparseable
			// input remainder yields the base-threshold behaviour.
			name: "unparseable_input_not_wait",
			sig:  `Bash {"command":`,
			want: false,
		},
		{
			// A Bash call with no command field at all.
			name: "empty_command_not_wait",
			sig:  `Bash {"description":"nothing"}`,
			want: false,
		},
		{
			// A command made only of separators has no allow-listed
			// segment; the segment loop finds nothing to REJECT, so the
			// empty-chain control is what refuses it.
			name: "only_separators_not_wait",
			sig:  `Bash {"command":";;;"}`,
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isWaitPoll(tc.sig); got != tc.want {
				t.Errorf("isWaitPoll(%q) = %v, want %v", tc.sig, got, tc.want)
			}
		})
	}
}

// TestInvoke_WaitPollTailSurvivesBaseThreshold is the direct regression
// reproduction of run 3490416b (#2758): 30 identical `tail -2` polls of a
// backgrounded verify log, with the BASE threshold lowered to 4, must NOT
// kill the stage. Every poll is byte-identical and so is its (absent)
// observed output, so this fixture also falsifies the rejected
// "reset on observed-output change" alternative — that design would never
// fire during exactly this window and would still fail here.
func TestInvoke_WaitPollTailSurvivesBaseThreshold(t *testing.T) {
	inv := &Invoker{
		Cmd:           helperCommand("wait_poll_tail"),
		Now:           frozenNow(),
		LoopThreshold: 4,
		// WaitPollThreshold left at 0 -> agent.DefaultWaitPollThreshold (60),
		// which the fixture's 30 polls stay under.
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		RunID: "rid-waitpoll", Stage: "implement", Prompt: "go",
	})
	if errors.Is(err, agent.ErrLoopDetected) {
		t.Fatalf("a legitimate wait-poll of a backgrounded command tripped the loop detector: %v", err)
	}
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !res.OK {
		t.Fatalf("OK = false; a wait-poll below the wait threshold must not fail the stage: %q", res.FailureReason)
	}
	for _, ev := range res.Events {
		if ev.Kind == "loop_detected" {
			t.Errorf("loop_detected event emitted on a wait-poll trace: %s", ev.Payload)
		}
	}
}

// TestInvoke_FrozenWaitPollTripsAtWaitThreshold proves the relaxation is
// BOUNDED rather than an exemption: the same wait-poll signature from a
// permanently frozen poller still fails the stage category-A once the
// configured wait threshold is reached, and the audit payload + reason name
// the wait tier so an operator can tell the two tiers apart.
func TestInvoke_FrozenWaitPollTripsAtWaitThreshold(t *testing.T) {
	inv := &Invoker{
		Cmd:               helperCommand("frozen_wait_poll"),
		Now:               frozenNow(),
		LoopThreshold:     100,
		WaitPollThreshold: 6,
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		RunID: "rid-frozen", Stage: "implement", Prompt: "go",
	})
	if !errors.Is(err, agent.ErrLoopDetected) {
		t.Fatalf("err = %v, want wrapping ErrLoopDetected (a frozen wait-poll must still trip)", err)
	}
	if res.OK {
		t.Error("OK = true on a frozen wait-poll loop")
	}
	if res.FailureCategory != "A" {
		t.Errorf("FailureCategory = %q, want A", res.FailureCategory)
	}
	if !strings.Contains(res.FailureReason, "loop detected") {
		t.Errorf("FailureReason = %q, want the existing 'loop detected' prefix", res.FailureReason)
	}
	if !strings.Contains(res.FailureReason, "6 identical") {
		t.Errorf("FailureReason = %q, want it to name the count (6)", res.FailureReason)
	}
	if !strings.Contains(res.FailureReason, "wait-poll tool calls") {
		t.Errorf("FailureReason = %q, want it to name the wait-poll tier", res.FailureReason)
	}
	var loopEvents int
	for _, ev := range res.Events {
		if ev.Kind == "loop_detected" {
			loopEvents++
			if !strings.Contains(string(ev.Payload), `"count":6`) {
				t.Errorf("loop_detected payload missing count: %s", ev.Payload)
			}
			if !strings.Contains(string(ev.Payload), `"wait_poll":true`) {
				t.Errorf("loop_detected payload missing wait_poll:true: %s", ev.Payload)
			}
			if !strings.Contains(string(ev.Payload), `"threshold":6`) {
				t.Errorf("loop_detected payload missing threshold:6: %s", ev.Payload)
			}
		}
	}
	if loopEvents != 1 {
		t.Errorf("loop_detected event count = %d, want 1", loopEvents)
	}
}

// errInjectingReader returns a genuine non-EOF read error on the first Read,
// modelling a stdout-pipe I/O fault. It ignores the underlying stream (which
// the adapter's io.Discard drain reads separately) so the failure is
// deterministic rather than racing the child's writes.
type errInjectingReader struct{ err error }

func (e *errInjectingReader) Read(p []byte) (int, error) { return 0, e.err }

// truncatedEvents returns every trace_line_truncated event in res.
func truncatedEvents(res agent.Result) []agent.Event {
	var out []agent.Event
	for _, ev := range res.Events {
		if ev.Kind == "trace_line_truncated" {
			out = append(out, ev)
		}
	}
	return out
}

// hasResultEvent reports whether res carries any terminal-result event
// (kind "result" or "result.*") — the thing a fabricated prefix would create.
func hasResultEvent(res agent.Result) bool {
	for _, ev := range res.Events {
		if ev.Kind == "result" || strings.HasPrefix(ev.Kind, "result.") {
			return true
		}
	}
	return false
}

func hasEventKind(res agent.Result, kind string) bool {
	for _, ev := range res.Events {
		if ev.Kind == kind {
			return true
		}
	}
	return false
}

// TestClaudeCode_TruncatedValidJSONPrefixNotInterpreted is the operator's
// required adversarial case (#3020, binding condition 1). The sole over-cap
// line's retained prefix is a byte-exact COMPLETE terminal-result object with
// structured_output; the cap is set to exactly that object's length so the
// prefix parses cleanly. The skip rule must ensure it is NEVER handed to the
// parser: NO terminal result is adopted, so res.StructuredOutput stays nil and
// no result event is derived from that line. The truncation is instead surfaced
// as a trace_line_truncated event.
//
// This test uses Stage:"implement" — the originating incident (run c5ed506a).
// It necessarily STOPS at the ADAPTER boundary: the claudecode package cannot
// reach the runner's downstream missing-result handling, which is where the
// dropped result becomes a visible outcome, and that outcome is STAGE-SPECIFIC
// (both non-silent):
//   - plan stage: the result IS the deliverable, so the runner's
//     validatePlan(cfg.planOut) finds no plan and DEMOTES to res.OK=false /
//     FailureCategory="B". Asserted end to end by the runner's
//     TestRun_PlanStage_DroppedTerminalResult_DemotesToCategoryB.
//   - implement stage: the deliverable is the committed working-tree DIFF, not
//     the result event, so a dropped result neither fabricates nor loses it;
//     CommitAndPush commits the real diff and the normal PR/verify/scope gates
//     decide the stage, while an agent that produced NO work is caught by
//     CommitAndPush's NoChanges -> implement_no_changes outcome. See the
//     "Dropped-terminal-result outcome, per stage" table in runner/README.md.
//
// This assertion therefore covers only the adapter half (the result-less state);
// the runner test named above covers the concrete failure category.
func TestClaudeCode_TruncatedValidJSONPrefixNotInterpreted(t *testing.T) {
	// Guard the fixture: the prefix MUST be valid JSON, else the counterfactual
	// (deleting the skip) would leave the test green for the wrong reason.
	if !json.Valid([]byte(advResultObj)) {
		t.Fatalf("advResultObj is not valid JSON; the adversarial fixture is vacuous")
	}
	capBytes := len(advResultObj)
	inv := &Invoker{
		Cmd:               helperCommand("trunc_valid_result_prefix"),
		Now:               frozenNow(),
		TraceLineMaxBytes: capBytes,
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		RunID: "rid-adv", Stage: "implement",
	})
	if err != nil {
		t.Fatalf("Invoke returned error, want nil (clean read, no result adopted): %v", err)
	}
	if errors.Is(err, agent.ErrAgentFailed) || errors.Is(err, agent.ErrTraceStreamRead) {
		t.Fatalf("err matched a failure sentinel: %v", err)
	}
	if res.StructuredOutput != nil {
		t.Errorf("StructuredOutput = %s, want nil: the fabricated prefix was adopted", res.StructuredOutput)
	}
	if hasResultEvent(res) {
		t.Errorf("a result event was derived from the truncated line:\n%+v", res.Events)
	}
	tr := truncatedEvents(res)
	if len(tr) != 1 {
		t.Fatalf("trace_line_truncated events = %d, want 1:\n%+v", len(tr), res.Events)
	}
	payload := string(tr[0].Payload)
	if !strings.Contains(payload, fmt.Sprintf(`"retained_bytes":%d`, capBytes)) {
		t.Errorf("truncation payload retained_bytes != cap (%d): %s", capBytes, payload)
	}
	if !strings.Contains(payload, `"run_id":"rid-adv"`) || !strings.Contains(payload, `"stage":"implement"`) {
		t.Errorf("truncation payload missing run_id/stage: %s", payload)
	}
	// original_bytes must exceed retained_bytes (it is over-cap).
	var pl struct {
		Original int `json:"original_bytes"`
		Retained int `json:"retained_bytes"`
	}
	if uerr := json.Unmarshal(tr[0].Payload, &pl); uerr != nil {
		t.Fatalf("truncation payload not JSON: %v", uerr)
	}
	if pl.Original <= pl.Retained {
		t.Errorf("original_bytes %d must exceed retained_bytes %d", pl.Original, pl.Retained)
	}
}

// TestClaudeCode_TruncatedValidToolUsePrefixFiresNoDetector is the second
// adversarial case (#3020): the retained prefix is a complete out-of-tree Write
// tool_use repeated past the loop-detector threshold. The skip rule must feed
// NEITHER the out-of-tree detector NOR the loop detector, so no such events
// appear and the process is not killed.
func TestClaudeCode_TruncatedValidToolUsePrefixFiresNoDetector(t *testing.T) {
	if !json.Valid([]byte(advWriteObj)) {
		t.Fatalf("advWriteObj is not valid JSON; the adversarial fixture is vacuous")
	}
	inv := &Invoker{
		Cmd:               helperCommand("trunc_valid_tooluse_prefix"),
		Now:               frozenNow(),
		TraceLineMaxBytes: len(advWriteObj),
		LoopThreshold:     4, // low: 30 identical signatures WOULD trip if fed
		WaitPollThreshold: 1000,
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{
		RunID: "rid-adv2", Stage: "implement", WorkingDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Invoke returned error, want nil (no detector fired, no kill): %v", err)
	}
	if hasEventKind(res, "out_of_tree_write") {
		t.Errorf("out_of_tree_write fired from a truncated line:\n%+v", res.Events)
	}
	if hasEventKind(res, "loop_detected") {
		t.Errorf("loop_detected fired from truncated lines:\n%+v", res.Events)
	}
	if len(truncatedEvents(res)) != 30 {
		t.Errorf("trace_line_truncated events = %d, want 30", len(truncatedEvents(res)))
	}
	if !res.OK {
		t.Errorf("OK = false; the final normal result should complete the stage: %q", res.FailureReason)
	}
}

// TestClaudeCode_OverLongLineDoesNotFailStage proves an over-long line costs one
// log line, not the pass (#3020): a truncated line followed by a normal result
// completes the stage with that result adopted and the truncation surfaced.
func TestClaudeCode_OverLongLineDoesNotFailStage(t *testing.T) {
	inv := &Invoker{
		Cmd:               helperCommand("overcap_then_result"),
		Now:               frozenNow(),
		TraceLineMaxBytes: 200, // < 500 (junk line) but > the result line
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{RunID: "rid-b", Stage: "implement"})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !res.OK {
		t.Fatalf("OK = false, want true: %q", res.FailureReason)
	}
	if res.TokensUsed != 24 {
		t.Errorf("TokensUsed = %d, want 24 (result adopted after the over-cap line)", res.TokensUsed)
	}
	if len(truncatedEvents(res)) != 1 {
		t.Errorf("trace_line_truncated events = %d, want 1", len(truncatedEvents(res)))
	}
}

// TestClaudeCode_NoTruncationMarkerOnNormalLines is the anti-vacuity control: a
// normal transcript under the same small-cap regime emits NO truncation event
// and produces the usual result. It reddens if the marker is emitted
// unconditionally.
func TestClaudeCode_NoTruncationMarkerOnNormalLines(t *testing.T) {
	inv := &Invoker{
		Cmd:               helperCommand("happy"),
		Now:               frozenNow(),
		TraceLineMaxBytes: 4096, // comfortably above every happy-mode line
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{RunID: "rid-ctl", Stage: "implement"})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if !res.OK || res.TokensUsed != 100 {
		t.Fatalf("OK=%v TokensUsed=%d, want OK=true TokensUsed=100", res.OK, res.TokensUsed)
	}
	if n := len(truncatedEvents(res)); n != 0 {
		t.Errorf("trace_line_truncated events = %d, want 0 on normal lines", n)
	}
}

// TestClaudeCode_TraceStreamReadErrorIsNotAgentFailed drives a genuine non-EOF
// read error through the real adapter via the TraceStream seam: it must map to
// the ErrTraceStreamRead PEER sentinel (category A retained) and NOT to
// ErrAgentFailed (#3020).
func TestClaudeCode_TraceStreamReadErrorIsNotAgentFailed(t *testing.T) {
	boom := errors.New("injected stdout pipe fault")
	inv := &Invoker{
		Cmd:         helperCommand("happy"),
		Now:         frozenNow(),
		TraceStream: func(io.Reader) io.Reader { return &errInjectingReader{err: boom} },
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{RunID: "rid-re", Stage: "implement"})
	if !errors.Is(err, agent.ErrTraceStreamRead) {
		t.Fatalf("err = %v, want wrapping ErrTraceStreamRead", err)
	}
	if errors.Is(err, agent.ErrAgentFailed) {
		t.Error("ErrTraceStreamRead must not wrap ErrAgentFailed")
	}
	if res.FailureCategory != "A" {
		t.Errorf("FailureCategory = %q, want A (retained)", res.FailureCategory)
	}
}

// TestInvoke_PromptTooLarge_NamedSentinel performs a REAL spawn with a 4 MiB
// single-argument prompt (#3408). That exceeds Linux's per-string
// MAX_ARG_STRLEN (32 pages — 128 KiB on 4 KiB pages, still under 4 MiB at a
// 64 KiB page size) and macOS's kern.argmax total (1 MiB), so fork/exec fails
// with E2BIG on every CI host. The adapter must surface it as the named
// agent.ErrPromptTooLarge carrying the prompt byte count, never a raw
// fork/exec string, and must emit nothing beyond invocation_start.
func TestInvoke_PromptTooLarge_NamedSentinel(t *testing.T) {
	prompt := strings.Repeat("x", 4<<20)
	inv := &Invoker{
		Cmd: forwardingHelperCommand("happy"),
		Now: frozenNow(),
	}
	res, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: prompt})
	if err == nil {
		t.Fatal("Invoke succeeded with a 4 MiB argv prompt; expected the OS to refuse the spawn with E2BIG")
	}
	if !errors.Is(err, agent.ErrPromptTooLarge) {
		t.Fatalf("err = %v, want errors.Is(err, agent.ErrPromptTooLarge)", err)
	}
	if want := fmt.Sprintf("prompt %d bytes", len(prompt)); !strings.Contains(err.Error(), want) {
		t.Errorf("err = %q, want it to name %q", err.Error(), want)
	}
	if !strings.Contains(err.Error(), "argv ") {
		t.Errorf("err = %q, want it to name the argv byte count", err.Error())
	}
	if errors.Is(err, agent.ErrAgentFailed) {
		t.Errorf("err = %v must not wrap ErrAgentFailed (peer sentinel)", err)
	}
	for _, ev := range res.Events {
		if ev.Kind != "invocation_start" {
			t.Errorf("unexpected event %q after a refused spawn", ev.Kind)
		}
	}
}

// TestInvoke_StampsRunAgentMarker pins the run-agent marker (#3945): every
// spawn carries FISHHAWK_RUN_AGENT=<RunID> ("1" without a run id), applied
// AFTER every other env overlay so a BaseEnv entry, an Invocation.Env key or
// an ambient parent value can neither shadow nor re-point it.
func TestInvoke_StampsRunAgentMarker(t *testing.T) {
	helper := []string{"GO_HELPER_PROCESS=1", "HELPER_MODE=echo_env_base"}
	cases := []struct {
		name    string
		ambient string // t.Setenv value for the parent (nil-BaseEnv row only)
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
			// Pins ORDER: the stamp must run after the Invocation.Env overlay,
			// or the overlay's AppendEnvOverride re-points the marker.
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
				// The nil-BaseEnv seed is os.Environ(): the helper selectors
				// and the stale marker ride in from the parent.
				t.Setenv("GO_HELPER_PROCESS", "1")
				t.Setenv("HELPER_MODE", "echo_env_base")
				t.Setenv("FISHHAWK_RUN_AGENT", tc.ambient)
			}
			inv := &Invoker{Cmd: nilEnvHelperCommand(), Now: frozenNow()}
			res, err := inv.Invoke(context.Background(), tc.inv)
			if err != nil {
				t.Fatalf("Invoke: %v", err)
			}
			if !res.OK {
				t.Fatalf("OK = false: %s", res.FailureReason)
			}
			if got := envEvents(t, res.Events)["FISHHAWK_RUN_AGENT"]; got != tc.want {
				t.Errorf("FISHHAWK_RUN_AGENT = %q, want %q (the adapter must stamp the run-agent marker last)", got, tc.want)
			}
		})
	}
}

// TestInvoke_ResumeSessionID_AppendsResumeFlag pins the session-resume spawn
// (#4089): a non-empty ResumeSessionID appends `--resume <id>` immediately
// before `-p <prompt>` (after every other optional flag), and an empty one
// appends NO --resume token, byte-identical to the spawn without the field.
func TestInvoke_ResumeSessionID_AppendsResumeFlag(t *testing.T) {
	capture := func(t *testing.T, in agent.Invocation) []string {
		t.Helper()
		var captured []string
		inv := &Invoker{Cmd: capturingHelperCommand(&captured), Now: frozenNow()}
		if _, err := inv.Invoke(context.Background(), in); err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		return captured
	}
	t.Run("non-empty id appends --resume before -p", func(t *testing.T) {
		got := capture(t, agent.Invocation{Prompt: "fixup turn", Model: "m", ReasoningEffort: "high", JSONSchema: "{}", ResumeSessionID: "sess-1"})
		want := []string{"--json-schema", "{}", "--resume", "sess-1", "-p", "fixup turn"}
		if !argsContainSeq(got, want) {
			t.Fatalf("expected contiguous %q in args, got %q", want, got)
		}
	})
	t.Run("empty id omits --resume (byte-identical spawn)", func(t *testing.T) {
		base := capture(t, agent.Invocation{Prompt: "p", Model: "m"})
		got := capture(t, agent.Invocation{Prompt: "p", Model: "m", ResumeSessionID: ""})
		if !reflect.DeepEqual(got, base) {
			t.Fatalf("empty ResumeSessionID changed the spawn:\n got  %q\n want %q", got, base)
		}
		if argsHaveFlag(got, "--resume") {
			t.Fatalf("expected NO --resume flag for an empty ResumeSessionID, got %q", got)
		}
	})
}

// TestParseLine_SessionID pins the stream-json field the session id is read
// from: the top-level session_id, on any event type (#4089).
func TestParseLine_SessionID(t *testing.T) {
	cases := []struct {
		name, line, want string
	}{
		{"system_init", `{"type":"system","subtype":"init","session_id":"s-init"}`, "s-init"},
		{"result", `{"type":"result","session_id":"s-res","usage":{"input_tokens":1,"output_tokens":1}}`, "s-res"},
		{"absent", `{"type":"assistant","message":{"model":"m"}}`, ""},
		{"non_json", `not json`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, info, _ := parseLine([]byte(tc.line), time.Unix(0, 0))
			if info.SessionID != tc.want {
				t.Errorf("SessionID = %q, want %q", info.SessionID, tc.want)
			}
		})
	}
}

// TestInvoke_CapturesSessionID asserts the CLI-reported session id reaches
// Result.SessionID through the real scan loop (#4089), and that across a
// thinking-block retry the LATEST attempt's id wins (each attempt is its own
// session, so the earlier one names a conversation the run abandoned).
func TestInvoke_CapturesSessionID(t *testing.T) {
	t.Run("single attempt", func(t *testing.T) {
		inv := &Invoker{Cmd: helperCommand("session"), Now: frozenNow()}
		res, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p"})
		if err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if res.SessionID != helperSessionID {
			t.Errorf("SessionID = %q, want %q", res.SessionID, helperSessionID)
		}
	})
	t.Run("latest attempt wins across a thinking-block retry", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "attempt.marker")
		inv := &Invoker{
			Cmd:                     helperCommandWithEnv("session_thinking_then_ok", "MARKER_FILE="+marker),
			Now:                     frozenNow(),
			MaxThinkingBlockRetries: 1,
		}
		res, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p"})
		if err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if got := countInvocationStarts(res); got != 2 {
			t.Fatalf("invocation_start count = %d, want 2 (fixture must retry)", got)
		}
		if res.SessionID != sessAttempt2 {
			t.Errorf("SessionID = %q, want the retry's session %q (not attempt 1's %q)", res.SessionID, sessAttempt2, sessAttempt1)
		}
	})
}

// TestInvoke_ResumeNotFound_ReturnsSessionResumeFailed replays the exact
// claude 2.1.305 bytes for `--resume <missing id>` on a RESUMED invocation
// and asserts the peer sentinel ErrSessionResumeFailed (#4089). That fixture
// is also exactly the zero-token, no-model, fast-exit shape the quota arm
// matches, so with the new arm deleted it classifies as quota: the sentinel
// assertion is what discriminates.
func TestInvoke_ResumeNotFound_ReturnsSessionResumeFailed(t *testing.T) {
	inv := &Invoker{Cmd: helperCommand("resume_not_found"), Now: frozenNow(), MaxThinkingBlockRetries: 1}
	res, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p", ResumeSessionID: deadSessionID})
	if !errors.Is(err, agent.ErrSessionResumeFailed) {
		t.Fatalf("err = %v, want wrapping ErrSessionResumeFailed", err)
	}
	if errors.Is(err, agent.ErrAgentQuotaUnavailable) || errors.Is(err, agent.ErrAgentFailed) {
		t.Errorf("err = %v, must be the peer sentinel only (not quota, not ErrAgentFailed)", err)
	}
	if res.OK {
		t.Error("OK = true on a refused resume")
	}
	if res.FailureCategory != "A" {
		t.Errorf("FailureCategory = %q, want A", res.FailureCategory)
	}
	if got := terminalOutcome(res); got != "session_resume_failed" {
		t.Errorf("invocation_end outcome = %q, want session_resume_failed", got)
	}
	if !strings.Contains(res.FailureReason, "No conversation found with session ID") {
		t.Errorf("FailureReason = %q, want it to quote the CLI marker", res.FailureReason)
	}
	if got := countInvocationStarts(res); got != 1 {
		t.Errorf("invocation_start count = %d, want 1 (not retried in-driver)", got)
	}
	// The CLI echoes the REQUESTED (dead) id on the failed result: the
	// documented reason a caller must never record a session from a failed
	// Result.
	if res.SessionID != deadSessionID {
		t.Errorf("SessionID = %q, want the echoed requested id %q", res.SessionID, deadSessionID)
	}
}

// TestInvoke_ResumeNotFoundShape_WithoutResume_StaysQuota runs the SAME probed
// bytes on a FRESH invocation (no ResumeSessionID): the arm is gated on a
// resumed spawn, so the shape keeps its #2085 quota classification.
func TestInvoke_ResumeNotFoundShape_WithoutResume_StaysQuota(t *testing.T) {
	inv := &Invoker{Cmd: helperCommand("resume_not_found"), Now: frozenNow()}
	res, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p"})
	if !errors.Is(err, agent.ErrAgentQuotaUnavailable) {
		t.Fatalf("err = %v, want ErrAgentQuotaUnavailable on a fresh spawn", err)
	}
	if errors.Is(err, agent.ErrSessionResumeFailed) {
		t.Errorf("err = %v, a fresh spawn must never classify as a resume failure", err)
	}
	if got := terminalOutcome(res); got != "agent_quota_unavailable" {
		t.Errorf("invocation_end outcome = %q, want agent_quota_unavailable", got)
	}
}

// TestInvoke_ResumedZeroTokenExitWithoutMarker_StaysQuota is approval
// condition C1: on a RESUMED spawn, a zero-token, no-model, fast non-zero exit
// WITHOUT the not-found marker is a quota cap, not a resume miss, so it keeps
// ErrAgentQuotaUnavailable and the caller never spends a doomed fresh
// re-spawn on it. The first row is the probed resume-miss bytes with ONLY the
// errors[] marker swapped out, isolating the marker conjunct.
func TestInvoke_ResumedZeroTokenExitWithoutMarker_StaysQuota(t *testing.T) {
	for _, mode := range []string{"resume_no_marker", "quota_unavailable"} {
		t.Run(mode, func(t *testing.T) {
			inv := &Invoker{Cmd: helperCommand(mode), Now: frozenNow(), MaxThinkingBlockRetries: 1}
			res, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p", ResumeSessionID: deadSessionID})
			if !errors.Is(err, agent.ErrAgentQuotaUnavailable) {
				t.Fatalf("err = %v, want ErrAgentQuotaUnavailable (no not-found marker)", err)
			}
			if errors.Is(err, agent.ErrSessionResumeFailed) {
				t.Errorf("err = %v, a marker-less exit must not classify as a resume failure", err)
			}
			if got := terminalOutcome(res); got != "agent_quota_unavailable" {
				t.Errorf("invocation_end outcome = %q, want agent_quota_unavailable", got)
			}
			if got := countInvocationStarts(res); got != 1 {
				t.Errorf("invocation_start count = %d, want 1", got)
			}
		})
	}
}

// TestInvoke_ResumeNotFoundArm_RequiresNoModelCallAndFailedExit isolates the
// arm's remaining conjuncts. Each variant carries the not-found marker on a
// resumed spawn but breaks exactly one other conjunct, so only that
// conjunct keeps it off session_resume_failed.
func TestInvoke_ResumeNotFoundArm_RequiresNoModelCallAndFailedExit(t *testing.T) {
	cases := []struct {
		variant     string
		wantOK      bool
		wantErr     error
		wantOutcome string
	}{
		{"model_seen", false, agent.ErrAgentFailed, "agent_error"},
		{"tokens_seen", false, agent.ErrAgentFailed, "agent_error"},
		{"clean_exit", true, nil, "ok"},
	}
	for _, tc := range cases {
		t.Run(tc.variant, func(t *testing.T) {
			inv := &Invoker{Cmd: helperCommandWithEnv("resume_marker_variant", "VARIANT="+tc.variant), Now: frozenNow()}
			res, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "p", ResumeSessionID: deadSessionID})
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
			} else if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want wrapping %v", err, tc.wantErr)
			}
			if errors.Is(err, agent.ErrSessionResumeFailed) {
				t.Errorf("err = %v, must not classify as a resume failure", err)
			}
			if res.OK != tc.wantOK {
				t.Errorf("OK = %v, want %v", res.OK, tc.wantOK)
			}
			if got := terminalOutcome(res); got != tc.wantOutcome {
				t.Errorf("invocation_end outcome = %q, want %q", got, tc.wantOutcome)
			}
		})
	}
}

// TestResumeNotFoundMarker pins the pure marker reader: the result payload is
// read only through errors[], so an agent's own prose quoting the phrase in
// `result` cannot fabricate a resume miss; stderr matches line by line.
func TestResumeNotFoundMarker(t *testing.T) {
	cases := []struct {
		name, payload, stderr, want string
	}{
		{"errors_entry", resumeNotFoundResultLine, "", resumeNotFoundStderr},
		{"stderr_only", `{"type":"result"}`, "warn: x\n" + resumeNotFoundStderr + "\n", resumeNotFoundStderr},
		{"unparseable_payload_stderr_decides", `{not json`, resumeNotFoundStderr, resumeNotFoundStderr},
		{"prose_in_result_field_ignored", `{"type":"result","result":"No conversation found with session ID: x","errors":["other"]}`, "", ""},
		{"non_string_errors_entry_ignored", `{"type":"result","errors":[{"msg":"No conversation found"}]}`, "", ""},
		{"neither", resumeNoMarkerResultLine, "cannot obtain model quota", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resumeNotFoundMarker([]byte(tc.payload), tc.stderr); got != tc.want {
				t.Errorf("resumeNotFoundMarker = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestInvoke_ThinkingBlockRetry_DropsResume pins the retry invariant (#4089):
// a retry never carries the faulted conversation. Attempt 1 of a resumed
// invocation carries `--resume sess-1`; the thinking-block retry re-spawns
// with NO --resume and the identical -p prompt, and the agent_retry event
// records resume_dropped=true. A non-resumed retry's payload is unchanged.
func TestInvoke_ThinkingBlockRetry_DropsResume(t *testing.T) {
	run := func(t *testing.T, resumeID string) ([][]string, agent.Result) {
		t.Helper()
		marker := filepath.Join(t.TempDir(), "attempt.marker")
		var argvs [][]string
		inv := &Invoker{
			Now:                     frozenNow(),
			MaxThinkingBlockRetries: 1,
			Cmd: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
				argvs = append(argvs, append([]string(nil), args...))
				c := exec.CommandContext(ctx, os.Args[0], "-test.run=TestHelperProcess")
				c.Env = append(os.Environ(), "GO_HELPER_PROCESS=1", "HELPER_MODE=session_thinking_then_ok", "MARKER_FILE="+marker)
				return c
			},
		}
		res, err := inv.Invoke(context.Background(), agent.Invocation{Prompt: "fixup turn", ResumeSessionID: resumeID})
		if err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if len(argvs) != 2 {
			t.Fatalf("attempts = %d, want 2", len(argvs))
		}
		return argvs, res
	}
	retryPayload := func(t *testing.T, res agent.Result) map[string]any {
		t.Helper()
		for _, ev := range res.Events {
			if ev.Kind == "agent_retry" {
				var p map[string]any
				if err := json.Unmarshal(ev.Payload, &p); err != nil {
					t.Fatalf("agent_retry payload: %v", err)
				}
				return p
			}
		}
		t.Fatal("no agent_retry event")
		return nil
	}
	promptOf := func(argv []string) string {
		for i := 0; i+1 < len(argv); i++ {
			if argv[i] == "-p" {
				return argv[i+1]
			}
		}
		return ""
	}

	t.Run("resumed first attempt, fresh retry", func(t *testing.T) {
		argvs, res := run(t, "sess-1")
		if !argsHaveFlagValue(argvs[0], "--resume", "sess-1") {
			t.Errorf("attempt 1 argv lacks --resume sess-1: %q", argvs[0])
		}
		if argsHaveFlag(argvs[1], "--resume") || argsHaveFlag(argvs[1], "--continue") {
			t.Errorf("retry argv carries the faulted conversation: %q", argvs[1])
		}
		if p0, p1 := promptOf(argvs[0]), promptOf(argvs[1]); p0 != "fixup turn" || p1 != p0 {
			t.Errorf("-p prompts = %q / %q, want both %q", p0, p1, "fixup turn")
		}
		if got := retryPayload(t, res)["resume_dropped"]; got != true {
			t.Errorf("agent_retry resume_dropped = %v, want true", got)
		}
	})
	t.Run("fresh invocation retry payload carries no resume_dropped", func(t *testing.T) {
		_, res := run(t, "")
		if _, ok := retryPayload(t, res)["resume_dropped"]; ok {
			t.Error("agent_retry carries resume_dropped on a non-resumed retry, want the pre-#4089 payload")
		}
	})
}
