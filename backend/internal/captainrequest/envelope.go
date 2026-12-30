package captainrequest

// The agent-facing response contract (ADR-159 D6): every rendered form an
// agent can receive sits inside the CAPTAIN REQUEST untrusted-text envelope
// (prompt.RenderCaptainRequest), on a writer-owned attribution line that
// names the qualified reference or marks it unresolved. AgentView and
// LedgerView are the only shapes a bearer or MCP response may carry a
// request in. No raiser or answer text is ever a structured member.
// ContainAuditPayload applies the same envelope to a stored captain_request_*
// audit payload for the generic audit feed. README.md § "Agent-facing
// responses" is the contract.

import (
	"encoding/json"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
)

// AgentView is the ONE structured shape in which a request reaches an agent.
// Its structured members are server-derived (the reference, the repository,
// the server-assigned ID, the kind, the state, the stale mark and the
// timestamps); everything a raiser or a captain wrote reaches the agent only
// through Rendered, and each rendered form is a whole CAPTAIN REQUEST
// envelope, not the bare renderer output.
// CROSS-MODULE WIRE CONTRACT: httpclient.CaptainRequestView (#5939).
type AgentView struct {
	Reference  string     `json:"reference,omitempty"`
	Repository string     `json:"repository,omitempty"`
	ID         string     `json:"id"`
	Kind       Kind       `json:"kind"`
	State      State      `json:"state"`
	Stale      bool       `json:"stale,omitempty"`
	RaisedAt   time.Time  `json:"raised_at"`
	ClosedAt   *time.Time `json:"closed_at,omitempty"`
	Rendered   Rendered   `json:"rendered"`
}

// LedgerView is the Open ledger of one repository in the same contract: the
// repository, and both rendered forms each inside a ledger envelope whose
// attribution line names that repository.
type LedgerView struct {
	Repository string   `json:"repository"`
	Rendered   Rendered `json:"rendered"`
}

// View builds the agent-facing view of r: the block (expanded false) or the
// expanded view (expanded true), each form enveloped under
// QualifiedRef(repository, id). A malformed repository stays inside the
// rendered forms only. Both envelopes then name an unresolved reference.
// Stale is set for an open request raised more than l.StaleAge before now
// (ADR-159 D4, display only). A nil request yields the zero view.
func View(r *Request, expanded bool, now time.Time, l Limits) AgentView {
	if r == nil {
		return AgentView{}
	}
	repo := r.Repository()
	var repository, ref string
	if validRepository(repo) {
		repository = repo
		ref = QualifiedRef(repo, r.ID())
	}
	stale := r.Open() && now.Sub(r.RaisedAt) > l.StaleAge
	opts := RenderOptions{Stale: stale}

	var forms Rendered
	if expanded {
		forms = RenderExpanded(r, opts)
	} else {
		forms = RenderBlock(r, opts)
	}

	v := AgentView{
		Reference:  ref,
		Repository: repository,
		ID:         r.ID().String(),
		Kind:       r.Raised.Kind,
		State:      r.State,
		Stale:      stale,
		RaisedAt:   r.RaisedAt,
		Rendered: Rendered{
			Markdown: prompt.RenderCaptainRequest(ref, forms.Markdown),
			Text:     prompt.RenderCaptainRequest(ref, forms.Text),
		},
	}
	if r.Terminal != nil {
		at := r.Terminal.At
		v.ClosedAt = &at
	}
	return v
}

// Ledger builds the agent-facing Open ledger of repository: RenderLedger's
// forms, each inside a ledger envelope attributed to repository.
func Ledger(repository string, open, closed []*Request) LedgerView {
	forms := RenderLedger(repository, open, closed)
	return LedgerView{
		Repository: repository,
		Rendered: Rendered{
			Markdown: prompt.RenderCaptainRequestLedger(repository, forms.Markdown),
			Text:     prompt.RenderCaptainRequestLedger(repository, forms.Text),
		},
	}
}

// containedPayload is the shape ContainAuditPayload returns. The reference
// members are present only when the stored payload decodes to a valid
// reference; captain_request always carries the whole stored payload inside
// the envelope.
type containedPayload struct {
	Repository     string `json:"repository,omitempty"`
	Kind           Kind   `json:"kind,omitempty"`
	Number         int64  `json:"number,omitempty"`
	ID             string `json:"id,omitempty"`
	Reference      string `json:"reference,omitempty"`
	CaptainRequest string `json:"captain_request"`
}

// ContainAuditPayload rewrites a stored captain_request_* audit payload for
// an agent-reachable read (the generic GET /v0/audit feed). The result is
// {repository, kind, number, id, reference, captain_request}:
//
//   - the reference members are emitted ONLY when the payload decodes to a
//     PayloadRef that is valid and whose repository matches the raise
//     grammar; id and reference are derived from kind and number, never
//     copied from the payload's own id member;
//   - captain_request is prompt.RenderCaptainRequest over the WHOLE stored
//     payload text, attributed to the reference (or to the envelope's
//     unresolved-reference literal).
//
// It is total over the five categories and over malformed payloads, and it
// fails closed: no member outside the envelope is ever copied from a payload
// that does not decode to a valid reference.
func ContainAuditPayload(payload json.RawMessage) json.RawMessage {
	var out containedPayload
	var ref PayloadRef
	if json.Unmarshal(payload, &ref) == nil && ref.valid() && validRepository(ref.Repository) {
		id := ref.ID()
		out.Repository = ref.Repository
		out.Kind = ref.Kind
		out.Number = ref.Number
		out.ID = id.String()
		out.Reference = QualifiedRef(ref.Repository, id)
	}
	out.CaptainRequest = prompt.RenderCaptainRequest(out.Reference, string(payload))
	// A struct of strings and an int always marshals; invalid UTF-8 is
	// replaced, not refused.
	b, _ := json.Marshal(out)
	return b
}

// validRepository is the raise's repository grammar (ValidateRaise).
func validRepository(s string) bool {
	return len(s) >= 3 && len(s) <= repositoryMax && repositoryPattern.MatchString(s)
}
