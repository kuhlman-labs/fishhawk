package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"syscall"
	"testing"
)

func TestMakePayload_RoundTrips(t *testing.T) {
	p := MakePayload(map[string]any{"k": "v", "n": 7})
	var got map[string]any
	if err := json.Unmarshal(p, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["k"] != "v" {
		t.Errorf(`got["k"] = %v, want "v"`, got["k"])
	}
	// JSON numbers decode to float64; check via formatted equal.
	if n, ok := got["n"].(float64); !ok || n != 7 {
		t.Errorf(`got["n"] = %v, want 7`, got["n"])
	}
}

func TestMakePayload_PanicsOnUnmarshalable(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected panic on unmarshalable input")
		}
	}()
	// Channels can't be marshaled — any panic is fine.
	MakePayload(make(chan int))
}

func TestAppendEnvOverride(t *testing.T) {
	t.Run("removes_conflicting_entry_and_appends_sole_match", func(t *testing.T) {
		env := []string{"PATH=/bin", "OPENAI_API_KEY=inherited-wrong", "HOME=/root"}
		got := AppendEnvOverride(env, "OPENAI_API_KEY", "configured-right")
		want := []string{"PATH=/bin", "HOME=/root", "OPENAI_API_KEY=configured-right"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
		// Exactly one entry for the key — a subprocess reads the first
		// match, so a lingering duplicate would re-shadow the override.
		var n int
		for _, kv := range got {
			if kv == "OPENAI_API_KEY=configured-right" || kv == "OPENAI_API_KEY=inherited-wrong" {
				n++
			}
		}
		if n != 1 {
			t.Errorf("OPENAI_API_KEY entries = %d, want exactly 1", n)
		}
	})

	t.Run("appends_when_no_prior_entry", func(t *testing.T) {
		env := []string{"PATH=/bin"}
		got := AppendEnvOverride(env, "OPENAI_API_KEY", "v")
		want := []string{"PATH=/bin", "OPENAI_API_KEY=v"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("leaves_unrelated_entries_order_stable", func(t *testing.T) {
		// A key that is a prefix of an unrelated one must not be stripped:
		// matching is on the full "KEY=" prefix, so FOO= leaves FOOBAR=.
		env := []string{"A=1", "FOOBAR=keep", "B=2", "FOO=old"}
		got := AppendEnvOverride(env, "FOO", "new")
		want := []string{"A=1", "FOOBAR=keep", "B=2", "FOO=new"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("does_not_mutate_or_alias_input", func(t *testing.T) {
		env := []string{"PATH=/bin", "FOO=old", "HOME=/root"}
		orig := append([]string(nil), env...)
		got := AppendEnvOverride(env, "FOO", "new")
		if !reflect.DeepEqual(env, orig) {
			t.Errorf("input slice mutated: got %q, want %q", env, orig)
		}
		// The result must not share backing storage with the input: writing
		// through one must not be visible through the other.
		if len(got) > 0 {
			got[0] = "MUTATED=1"
			if env[0] == "MUTATED=1" {
				t.Error("result aliases the caller's backing array")
			}
		}
	})
}

// TestWithRunAgentMarker pins the run-agent marker helper (#3945): the result
// holds EXACTLY ONE FISHHAWK_RUN_AGENT entry, positioned LAST, carrying the run
// id ("1" for an empty run id), and the caller's slice is never aliased.
func TestWithRunAgentMarker(t *testing.T) {
	if RunAgentEnvVar != "FISHHAWK_RUN_AGENT" {
		t.Fatalf("RunAgentEnvVar = %q, want FISHHAWK_RUN_AGENT (scripts/is-run-agent keys on this exact name)", RunAgentEnvVar)
	}
	cases := []struct {
		name  string
		env   []string
		runID string
		want  string
	}{
		{"empty_env", nil, "run-1", "FISHHAWK_RUN_AGENT=run-1"},
		{"no_prior_marker", []string{"PATH=/bin", "HOME=/root"}, "run-2", "FISHHAWK_RUN_AGENT=run-2"},
		// The stale entry sits FIRST: a plain append would leave two entries,
		// and a child resolving first-match would read the stale one.
		{"stale_marker_first", []string{"FISHHAWK_RUN_AGENT=stale", "PATH=/bin"}, "run-3", "FISHHAWK_RUN_AGENT=run-3"},
		{"empty_run_id_falls_back_to_1", []string{"PATH=/bin"}, "", "FISHHAWK_RUN_AGENT=1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := WithRunAgentMarker(tc.env, tc.runID)
			var n int
			for _, kv := range got {
				if len(kv) >= len(RunAgentEnvVar)+1 && kv[:len(RunAgentEnvVar)+1] == RunAgentEnvVar+"=" {
					n++
				}
			}
			if n != 1 {
				t.Errorf("FISHHAWK_RUN_AGENT entries = %d in %q, want exactly 1", n, got)
			}
			if len(got) == 0 || got[len(got)-1] != tc.want {
				t.Errorf("last entry of %q, want %q (the marker must be applied last)", got, tc.want)
			}
		})
	}

	t.Run("does_not_mutate_or_alias_input", func(t *testing.T) {
		env := []string{"FISHHAWK_RUN_AGENT=stale", "PATH=/bin"}
		orig := append([]string(nil), env...)
		got := WithRunAgentMarker(env, "run-4")
		if !reflect.DeepEqual(env, orig) {
			t.Errorf("input slice mutated: got %q, want %q", env, orig)
		}
		got[0] = "MUTATED=1"
		if env[0] == "MUTATED=1" || env[1] == "MUTATED=1" {
			t.Error("result aliases the caller's backing array")
		}
	})
}

// TestStructuredOutput_ZeroValues pins the feature-gate default (#1325): an
// Invocation with no JSONSchema and a Result with no StructuredOutput are the
// zero values, so the structured-output path is inert unless explicitly wired —
// every existing caller keeps today's byte-for-byte behavior.
func TestStructuredOutput_ZeroValues(t *testing.T) {
	if (Invocation{}).JSONSchema != "" {
		t.Error("zero-value Invocation.JSONSchema should be empty (no --json-schema flag)")
	}
	if (Result{}).StructuredOutput != nil {
		t.Error("zero-value Result.StructuredOutput should be nil")
	}
}

// TestResult_CacheTokenZeroValues pins the #1349 back-compat default: a
// Result from a backend that cannot surface the prompt-cache split leaves
// both cache buckets at zero, which the backend prices as no cache
// (CostWithCache(model, in, 0, 0, out) reduces to the flat Cost). Every
// existing backend that does not populate them keeps today's flat-rate
// pricing byte-for-byte.
func TestResult_CacheTokenZeroValues(t *testing.T) {
	var r Result
	if r.CacheReadInputTokens != 0 {
		t.Errorf("zero-value Result.CacheReadInputTokens = %d, want 0", r.CacheReadInputTokens)
	}
	if r.CacheWriteInputTokens != 0 {
		t.Errorf("zero-value Result.CacheWriteInputTokens = %d, want 0", r.CacheWriteInputTokens)
	}
}

func TestErrors_AreDistinct(t *testing.T) {
	pairs := []struct {
		a, b error
	}{
		{ErrAgentFailed, ErrBudgetExceeded},
		{ErrAgentFailed, ErrTimeout},
		{ErrAgentFailed, ErrBinaryNotFound},
		{ErrBudgetExceeded, ErrTimeout},
		{ErrBudgetExceeded, ErrBinaryNotFound},
		{ErrTimeout, ErrBinaryNotFound},
		{ErrAgentThinkingBlock, ErrAgentFailed},
		{ErrAgentThinkingBlock, ErrBudgetExceeded},
		{ErrAgentThinkingBlock, ErrTimeout},
		{ErrAgentThinkingBlock, ErrBinaryNotFound},
		{ErrTraceStreamRead, ErrAgentFailed},
		{ErrTraceStreamRead, ErrBudgetExceeded},
		{ErrTraceStreamRead, ErrTimeout},
		{ErrTraceStreamRead, ErrBinaryNotFound},
		{ErrTraceStreamRead, ErrAgentThinkingBlock},
		{ErrTraceStreamRead, ErrLoopDetected},
		{ErrTraceStreamRead, ErrExternalAPI},
		{ErrTraceStreamRead, ErrAgentQuotaUnavailable},
		{ErrPromptTooLarge, ErrAgentFailed},
		{ErrPromptTooLarge, ErrBudgetExceeded},
		{ErrPromptTooLarge, ErrTimeout},
		{ErrPromptTooLarge, ErrBinaryNotFound},
		{ErrPromptTooLarge, ErrAgentThinkingBlock},
		{ErrPromptTooLarge, ErrLoopDetected},
		{ErrPromptTooLarge, ErrExternalAPI},
		{ErrPromptTooLarge, ErrAgentQuotaUnavailable},
		{ErrPromptTooLarge, ErrTraceStreamRead},
		{ErrSessionResumeFailed, ErrAgentFailed},
		{ErrSessionResumeFailed, ErrBudgetExceeded},
		{ErrSessionResumeFailed, ErrTimeout},
		{ErrSessionResumeFailed, ErrBinaryNotFound},
		{ErrSessionResumeFailed, ErrAgentThinkingBlock},
		{ErrSessionResumeFailed, ErrLoopDetected},
		{ErrSessionResumeFailed, ErrExternalAPI},
		{ErrSessionResumeFailed, ErrAgentQuotaUnavailable},
		{ErrSessionResumeFailed, ErrTraceStreamRead},
		{ErrSessionResumeFailed, ErrPromptTooLarge},
		{ErrAgentFailed, ErrSessionResumeFailed},
		{ErrAgentQuotaUnavailable, ErrSessionResumeFailed},
		{ErrAmendmentWaitExpired, ErrAgentFailed},
		{ErrAgentFailed, ErrAmendmentWaitExpired},
		{ErrAmendmentWaitExpired, ErrLoopDetected},
		{ErrLoopDetected, ErrAmendmentWaitExpired},
		{ErrAmendmentWaitExpired, ErrTimeout},
		{ErrAmendmentWaitExpired, ErrBudgetExceeded},
	}
	for _, p := range pairs {
		if errors.Is(p.a, p.b) {
			t.Errorf("errors.Is(%v, %v) = true, want false", p.a, p.b)
		}
	}
}

// TestErrAmendmentWaitExpired_IsPeerNotWrapper pins that the #5412 bound
// sentinel is a PEER of ErrAgentFailed in both directions. If it wrapped
// ErrAgentFailed the runner's classifyErr would label it agent_failed and the
// category-A paths keyed off that sentinel would claim a pass the runner must
// park or fail category C.
func TestErrAmendmentWaitExpired_IsPeerNotWrapper(t *testing.T) {
	if errors.Is(ErrAmendmentWaitExpired, ErrAgentFailed) {
		t.Error("errors.Is(ErrAmendmentWaitExpired, ErrAgentFailed) = true, want false (peer, not wrapper)")
	}
	if errors.Is(ErrAgentFailed, ErrAmendmentWaitExpired) {
		t.Error("errors.Is(ErrAgentFailed, ErrAmendmentWaitExpired) = true, want false")
	}
	wrapped := fmt.Errorf("claudecode: %w", ErrAmendmentWaitExpired)
	if !errors.Is(wrapped, ErrAmendmentWaitExpired) {
		t.Error("wrapped ErrAmendmentWaitExpired not recognized by errors.Is")
	}
	if errors.Is(wrapped, ErrAgentFailed) || errors.Is(wrapped, ErrLoopDetected) {
		t.Error("wrapped ErrAmendmentWaitExpired matched ErrAgentFailed or ErrLoopDetected, want false")
	}
}

// TestAgentSentinels_TraceStreamReadIsPeer pins the load-bearing property of
// the trace-stream-read reclassification (#3020): ErrTraceStreamRead is a PEER
// of ErrAgentFailed, not a wrapper of it, in BOTH directions. If it wrapped
// ErrAgentFailed the runner's classifyErr would still stamp agent_failed and
// the whole point — naming the reader, not the agent — would be lost.
func TestAgentSentinels_TraceStreamReadIsPeer(t *testing.T) {
	if errors.Is(ErrTraceStreamRead, ErrAgentFailed) {
		t.Error("errors.Is(ErrTraceStreamRead, ErrAgentFailed) = true, want false (peer, not wrapper)")
	}
	if errors.Is(ErrAgentFailed, ErrTraceStreamRead) {
		t.Error("errors.Is(ErrAgentFailed, ErrTraceStreamRead) = true, want false")
	}
	// A wrapped ErrTraceStreamRead is still itself and still not ErrAgentFailed.
	wrapped := fmt.Errorf("trace stream read error: %w", ErrTraceStreamRead)
	if !errors.Is(wrapped, ErrTraceStreamRead) {
		t.Error("wrapped ErrTraceStreamRead not recognized by errors.Is")
	}
	if errors.Is(wrapped, ErrAgentFailed) {
		t.Error("wrapped ErrTraceStreamRead matched ErrAgentFailed, want false")
	}
}

// TestAgentSentinels_PromptTooLargeIsPeer pins that ErrPromptTooLarge (#3408)
// is a PEER of ErrAgentFailed in both directions, so classifyErr labels it
// prompt_too_large rather than agent_failed, and that a wrapped instance is
// still recognised.
func TestAgentSentinels_PromptTooLargeIsPeer(t *testing.T) {
	if errors.Is(ErrPromptTooLarge, ErrAgentFailed) {
		t.Error("errors.Is(ErrPromptTooLarge, ErrAgentFailed) = true, want false (peer, not wrapper)")
	}
	if errors.Is(ErrAgentFailed, ErrPromptTooLarge) {
		t.Error("errors.Is(ErrAgentFailed, ErrPromptTooLarge) = true, want false")
	}
	wrapped := fmt.Errorf("%w: prompt 5 bytes, argv 9 bytes (claude): fork/exec claude: argument list too long", ErrPromptTooLarge)
	if !errors.Is(wrapped, ErrPromptTooLarge) {
		t.Error("wrapped ErrPromptTooLarge not recognized by errors.Is")
	}
	if errors.Is(wrapped, ErrAgentFailed) {
		t.Error("wrapped ErrPromptTooLarge matched ErrAgentFailed, want false")
	}
}

// TestArgvBytes pins the execve accounting: each string plus its NUL.
func TestArgvBytes(t *testing.T) {
	cases := []struct {
		args []string
		want int
	}{
		{nil, 0},
		{[]string{}, 0},
		{[]string{"a", "bc"}, 5},
		{[]string{""}, 1},
	}
	for _, c := range cases {
		if got := ArgvBytes(c.args); got != c.want {
			t.Errorf("ArgvBytes(%q) = %d, want %d", c.args, got, c.want)
		}
	}
}

// TestIsArgListTooLong pins that the classifier sees E2BIG through the
// *fs.PathError exec.Cmd.Start wraps it in, and nothing else.
func TestIsArgListTooLong(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"fork/exec E2BIG", &fs.PathError{Op: "fork/exec", Path: "/usr/bin/claude", Err: syscall.E2BIG}, true},
		{"bare E2BIG", syscall.E2BIG, true},
		{"wrapped E2BIG", fmt.Errorf("start: %w", &fs.PathError{Op: "fork/exec", Path: "codex", Err: syscall.E2BIG}), true},
		{"fork/exec ENOENT", &fs.PathError{Op: "fork/exec", Path: "/usr/bin/claude", Err: syscall.ENOENT}, false},
		{"plain error", errors.New("argument list too long"), false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := IsArgListTooLong(c.err); got != c.want {
			t.Errorf("%s: IsArgListTooLong(%v) = %v, want %v", c.name, c.err, got, c.want)
		}
	}
}

// TestWrapArgv pins the ExecWrapper spawn contract (#3393): an empty wrapper
// is byte-identical to the unwrapped spawn; a non-empty wrapper becomes the
// process name with wrapper[1:] ++ [binary] ++ args as argv, in that exact
// order; and args ride through positionally — never interpolated into the
// wrapper — so quotes, spaces and $(...) reach the child verbatim.
func TestWrapArgv(t *testing.T) {
	args := []string{"-p", `it's "quoted" $(rm -rf /) with spaces`, "--model", "m"}

	t.Run("empty wrapper is identity", func(t *testing.T) {
		for _, w := range [][]string{nil, {}} {
			name, argv := WrapArgv(w, "/usr/local/bin/claude", args)
			if name != "/usr/local/bin/claude" {
				t.Fatalf("name = %q, want the binary", name)
			}
			if !reflect.DeepEqual(argv, args) {
				t.Fatalf("argv = %q, want byte-identical %q", argv, args)
			}
		}
	})
	t.Run("wrapper prefix ordering", func(t *testing.T) {
		wrapper := []string{"sandbox-exec", "-p", "(version 1)\n(allow default)\n"}
		name, argv := WrapArgv(wrapper, "/usr/local/bin/claude", args)
		if name != "sandbox-exec" {
			t.Fatalf("name = %q, want wrapper[0]", name)
		}
		want := []string{"-p", "(version 1)\n(allow default)\n", "/usr/local/bin/claude",
			"-p", `it's "quoted" $(rm -rf /) with spaces`, "--model", "m"}
		if !reflect.DeepEqual(argv, want) {
			t.Fatalf("argv =\n%q\nwant\n%q", argv, want)
		}
	})
	t.Run("single-element wrapper", func(t *testing.T) {
		name, argv := WrapArgv([]string{"/usr/bin/env"}, "bin", []string{"a"})
		if name != "/usr/bin/env" || !reflect.DeepEqual(argv, []string{"bin", "a"}) {
			t.Fatalf("got %q %q", name, argv)
		}
	})
	t.Run("caller slices not aliased", func(t *testing.T) {
		wrapper := []string{"w", "-x"}
		_, argv := WrapArgv(wrapper, "bin", args)
		argv[0] = "mutated"
		if wrapper[1] != "-x" || args[0] != "-p" {
			t.Fatal("WrapArgv aliased a caller slice")
		}
	})
}
