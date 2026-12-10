package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/agent/antigravity"
	"github.com/kuhlman-labs/fishhawk/runner/internal/agent/codex"
)

// apiKeyForAgent resolves the host env var carrying the agent's API key,
// keyed by provider id. claude-code reads ANTHROPIC_API_KEY (the
// historical default, unchanged); codex reads OPENAI_API_KEY; antigravity
// reads GEMINI_API_KEY (ADR-162 D3). An unknown id falls back to
// ANTHROPIC_API_KEY — harmless, since selectInvoker rejects it before the
// key is used. The customer supplies the key via GitHub Secrets
// (MVP_SPEC §5.3); the selected adapter forwards it to the child as the
// provider's expected env var.
func apiKeyForAgent(agentID string) string {
	switch agentID {
	case "codex":
		return os.Getenv("OPENAI_API_KEY")
	case "antigravity":
		return os.Getenv("GEMINI_API_KEY")
	default:
		return os.Getenv("ANTHROPIC_API_KEY")
	}
}

// errUnknownAgent is the sentinel a caller switches on when the
// requested agent id matches no known provider. selectInvoker wraps it
// with the offending id; the run() entrypoint maps it to a category-A
// runner/agent failure and exits before any agent is invoked.
var errUnknownAgent = errors.New("agent: unknown provider")

// newCodexInvoker is the seam for the codex provider, wiring the real
// codex adapter (#840). Kept as a var so the adapter is constructed in
// one place and tests can swap it for a fake (e.g. redirecting to a
// fake-binary seam) without standing up the real `codex` binary. The
// binary arg is the operator FISHHAWK_CODEX_BIN override; empty leaves
// the adapter .Binary empty so it resolves codex.DefaultBinary (#1741).
var newCodexInvoker = func(apiKey, binary string) agent.Invoker {
	inv := codex.New(apiKey)
	inv.Binary = binary
	return inv
}

// newAntigravityInvoker is the seam for the antigravity provider, wiring the
// real antigravity adapter (ADR-162 D1/D3, #6094). Kept as a var so tests can
// swap it without standing up the real `agy` binary. The binary arg is the
// operator FISHHAWK_ANTIGRAVITY_BIN override; empty leaves inv.Binary empty so
// the adapter resolves antigravity.DefaultBinary ("agy").
var newAntigravityInvoker = func(apiKey, binary string) agent.Invoker {
	inv := antigravity.New(apiKey)
	inv.Binary = binary
	return inv
}

// selectInvoker maps an agent id to a concrete agent.Invoker.
//
//	claude-code → the claudecode adapter (via the newInvoker seam)
//	codex       → the codex adapter (via the newCodexInvoker seam)
//	antigravity → the antigravity adapter (via the newAntigravityInvoker seam)
//	(anything)  → errUnknownAgent wrapping the offending id
//
// binary is the operator binary override for the selected provider
// (FISHHAWK_AGENT_BIN for claude-code, FISHHAWK_CODEX_BIN for codex,
// FISHHAWK_ANTIGRAVITY_BIN for antigravity), threaded onto the concrete
// invoker's .Binary; empty leaves .Binary empty so the adapter resolves its
// DefaultBinary — preserving the historical PATH-resolution path for
// invocations that set no override.
//
// The default agent id is claude-code (set on the --agent flag), so an
// invocation that omits the flag selects the historical Claude adapter
// and behaves exactly as before.
func selectInvoker(agentID, apiKey, binary string) (agent.Invoker, error) {
	switch agentID {
	case "claude-code":
		return newInvoker(apiKey, binary), nil
	case "codex":
		return newCodexInvoker(apiKey, binary), nil
	case "antigravity":
		return newAntigravityInvoker(apiKey, binary), nil
	default:
		return nil, fmt.Errorf("%w: %q", errUnknownAgent, agentID)
	}
}
