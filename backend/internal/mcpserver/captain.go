package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fishhawk_captain (E76.2 / #3765, ADR-083 #3751 rules 2-5) is the MCP half of
// the captain record: a thin wrapper over GET /v0/captain and the five POST
// /v0/captain/{offer,withdraw,accept,relinquish,claim} verbs. Every refusal is
// the backend's — this tool neither re-derives the record nor re-checks a
// verb, so an agent calling it is refused by the backend's single guard
// (captain_agent_identity_refused), never by a second copy here.
//
// The response is bounded per ADR-077 through the SHARED machinery
// (elisionLedger, attachAndMeasureOut, marshalledLen, capJSONString) — see
// boundCaptainOutput.

// captainActions is the closed action set; "read" is the default and the only
// action that writes nothing.
var captainActions = map[string]bool{
	"read": true, "offer": true, "withdraw": true, "accept": true, "relinquish": true, "claim": true,
}

// CaptainInput is the fishhawk_captain tool's input schema.
type CaptainInput struct {
	Repo      string `json:"repo,omitempty" jsonschema:"target repo as owner/name; falls back to GITHUB_REPOSITORY env when omitted"`
	Action    string `json:"action,omitempty" jsonschema:"one of read (default — writes nothing), offer, withdraw, accept, relinquish, claim"`
	Successor string `json:"successor,omitempty" jsonschema:"offer only: the subject you are offering the seat to (e.g. github:alice). Refused on every other action"`
}

// CaptainRecord mirrors the backend's current-captain projection.
// ClaimVerified is SEPARATE from IdentityVerified: null for an assigned
// (handed-over) seat, true/false only for a claimed one.
type CaptainRecord struct {
	Subject           string    `json:"subject"`
	IdentityVerified  bool      `json:"identity_verified" jsonschema:"true only for a provider-qualified subject (github:/gitlab:); a static token subject carries false"`
	ClaimVerified     *bool     `json:"claim_verified" jsonschema:"claimed seats only: true when a non-trivial repo approval predicate was checked and satisfied, false when the predicate was positively trivial; null for an assigned seat"`
	Basis             string    `json:"basis" jsonschema:"assigned (accepted a handover) or claimed (fallback claim at a vacant seat)"`
	AssignedSequence  int64     `json:"assigned_sequence"`
	AssignedEntryHash string    `json:"assigned_entry_hash"`
	AssignedAt        time.Time `json:"assigned_at"`
}

// CaptainOffer mirrors the backend's pending-offer projection.
// IdentityVerified is the SUCCESSOR's provider qualification.
type CaptainOffer struct {
	Successor        string    `json:"successor"`
	IdentityVerified bool      `json:"identity_verified"`
	OfferedBy        string    `json:"offered_by"`
	OfferEntryHash   string    `json:"offer_entry_hash"`
	OfferedSequence  int64     `json:"offered_sequence"`
	OfferedAt        time.Time `json:"offered_at"`
}

// CaptainHistoryEntry is one captain chain entry.
type CaptainHistoryEntry struct {
	Sequence  int64          `json:"sequence"`
	EntryHash string         `json:"entry_hash"`
	Category  string         `json:"category"`
	At        time.Time      `json:"at"`
	Payload   map[string]any `json:"payload,omitempty"`
}

// CaptainState mirrors the GET /v0/captain body.
type CaptainState struct {
	Repo           string                `json:"repo"`
	Captain        *CaptainRecord        `json:"captain" jsonschema:"the current captain; null when the seat is vacant"`
	PendingOffer   *CaptainOffer         `json:"pending_offer" jsonschema:"the pending handover offer; null when none"`
	LastCaptain    *string               `json:"last_captain" jsonschema:"the most recent captain to leave the seat — what a claim records as previous_captain"`
	History        []CaptainHistoryEntry `json:"history" jsonschema:"the newest captain chain entries, ascending"`
	HistoryTotal   int                   `json:"history_total" jsonschema:"how many captain entries the chain holds for this repo"`
	SkippedEntries int                   `json:"skipped_entries"`
	Partition      *CaptainPartition     `json:"partition,omitempty" jsonschema:"the repository partition the record above is read from, and the captain records for this repository in OTHER partitions (strays). Absent only against a backend predating #6207"`
}

// CaptainPartition mirrors the GET /v0/captain partition block (#6207,
// Captain ruling D89): the captain record is keyed by the REPOSITORY's
// partition — the workspace account of the installation that maps the
// repository, else untenanted — never by the caller's account or the newest
// run. Strays are SURFACING ONLY: the backend never folds them into the record
// and never mutates the audit chain to reconcile them.
type CaptainPartition struct {
	Record    string                  `json:"record" jsonschema:"the repository partition the record is read from: untenanted or account"`
	AccountID string                  `json:"account_id,omitempty" jsonschema:"the workspace account UUID of the repository partition; present only when record is account"`
	Basis     string                  `json:"basis" jsonschema:"how the repository partition was resolved: installation_account (a registered installation maps the repository to an account), installation_unregistered (the installation is not registered to an account), app_not_installed (no installation maps the repository) or mapping_unwired (this server resolves no installation mapping, so every repository is untenanted)"`
	Strays    []CaptainPartitionStray `json:"strays" jsonschema:"captain records for this repository in OTHER partitions the caller may see, newest last_sequence first. A stray is NEVER the captain: re-claim in the repository partition to reconcile. Every stray is counted; at the floor tier up to 3 are listed and elisions names the exact number dropped"`
}

// CaptainPartitionStray mirrors one stray: a captain record for the repository
// in a partition OTHER than the repository's (#6207). It is NEVER the
// captain. Approval condition C8: the partition kind, entry count and last
// sequence reach every caller the backend admits; account_id and the derived
// captain subject reach only a caller in that partition's account or an
// operator-scoped token, and are otherwise withheld with redacted=true and a
// redaction_note naming the credential that can read them. agrees_with_record
// is withheld with them, because agreement with a known record captain would
// disclose the withheld subject.
type CaptainPartitionStray struct {
	Partition        string  `json:"partition" jsonschema:"the stray's partition: untenanted or account"`
	AccountID        string  `json:"account_id,omitempty" jsonschema:"the stray partition's workspace account UUID; present only when partition is account and the caller may read it"`
	Captain          *string `json:"captain" jsonschema:"the captain subject derived from the stray partition's chain — NEVER the repository's captain; null when that partition's seat is vacant or the value is redacted"`
	Entries          int     `json:"entries" jsonschema:"how many captain chain entries the stray partition holds for this repository"`
	LastSequence     int64   `json:"last_sequence" jsonschema:"the audit sequence of the stray partition's newest captain entry"`
	AgreesWithRecord *bool   `json:"agrees_with_record" jsonschema:"true when the stray's captain subject equals the record's (both vacant counts as agreement); null when redacted"`
	Redacted         bool    `json:"redacted,omitempty" jsonschema:"true when account_id, captain and agrees_with_record are withheld from this caller (approval condition C8)"`
	RedactionNote    string  `json:"redaction_note,omitempty" jsonschema:"set only when redacted: names the credential that can read the withheld fields"`
}

// CaptainVerbResult mirrors every POST verb's 200 body.
type CaptainVerbResult struct {
	Repo         string              `json:"repo"`
	Event        CaptainHistoryEntry `json:"event" jsonschema:"the chain entry this verb appended"`
	Captain      *CaptainRecord      `json:"captain"`
	PendingOffer *CaptainOffer       `json:"pending_offer"`
}

// CaptainOutput is the tool's result: exactly one of Record (action=read) or
// Result (a verb) is set.
type CaptainOutput struct {
	Record   *CaptainState      `json:"record,omitempty" jsonschema:"read action: the derived captain record"`
	Result   *CaptainVerbResult `json:"result,omitempty" jsonschema:"a verb: the recorded event and the record after it"`
	Elisions *Elisions          `json:"elisions,omitempty"`
}

// registerCaptain wires the fishhawk_captain tool.
func registerCaptain(srv *mcp.Server, resolver *runResolver) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "fishhawk_captain",
		Description: strings.TrimSpace(`
Use this when you need to know who is captain of a repository, or when a
HUMAN captain is handing the seat over, stepping down, or claiming a vacant
seat (ADR-083).

ELIGIBILITY: action=read needs read:audit and writes nothing. Every other
action needs write:approvals and is REFUSED for agent and delegated identities
(captain_agent_identity_refused) — an agent can read the record but never hold,
hand over or claim the seat.

Actions (each appends exactly ONE audit chain entry, atomically):
  - read (default): current captain, pending offer, last captain, history,
    and the partition block with its strays.
  - offer (+successor): the sitting captain offers the seat.
  - withdraw: the captain who made the offer withdraws it.
  - accept: the named successor accepts and becomes captain.
  - relinquish: the sitting captain vacates the seat.
  - claim: a fallback claim of a VACANT seat, gated on the repository's
    approval predicate (strictest min_permission / member_of across its
    gates). A positively trivial predicate admits the claim with
    claim_verified=false; an undeterminable one (no run, no or unparseable
    spec, identity provider unavailable) is REFUSED.

identity_verified and claim_verified are separate: the first says the subject
is provider-qualified, the second says a claim was checked against a real
predicate.

PARTITION (#6207): the record is keyed by the REPOSITORY's partition (the
workspace account of the installation that maps the repository, else
untenanted), never by your credential's account. read returns partition
{record, account_id, basis, strays[]}: strays are captain records for this
repository in OTHER partitions. A stray is NEVER the captain; re-claim in the
repository partition to reconcile. A stray's account_id and captain are
redacted (redacted=true, redaction_note names the credential that can read
them) unless your credential is in that account or operator-scoped. Every
stray is counted; up to 3 are listed when the result is reduced to the floor.

Tool errors: repo missing; unknown action; successor on a non-offer action;
authentication_required (401); insufficient_scope (403);
captain_agent_identity_refused / captain_not_captain / captain_not_offerer /
captain_offer_successor_mismatch / captain_predicate_rejected (403);
account_forbidden (403, read: the record belongs to another workspace
account); captain_no_captain / captain_no_offer / captain_exists /
captain_self_handover (409); captain_partition_mismatch (409, a verb: your
credential's partition differs from the repository's; details.remedy names
the credential to retry with — nothing was recorded); captain_successor_required /
validation_failed (400); captain_predicate_undeterminable (422);
captain_unconfigured (501); captain_partition_unavailable (503, the
repository partition could not be resolved; nothing was recorded).
`),
	}, resolver.captain)
}

// captain is the tool handler.
func (r *runResolver) captain(ctx context.Context, req *mcp.CallToolRequest, in CaptainInput) (*mcp.CallToolResult, CaptainOutput, error) {
	repo := strings.TrimSpace(in.Repo)
	if repo == "" {
		repo = strings.TrimSpace(r.getenv("GITHUB_REPOSITORY"))
	}
	if repo == "" {
		return nil, CaptainOutput{}, fmt.Errorf("repo is required: pass repo or set GITHUB_REPOSITORY")
	}
	action := strings.TrimSpace(in.Action)
	if action == "" {
		action = "read"
	}
	if !captainActions[action] {
		return nil, CaptainOutput{}, fmt.Errorf("unknown action %q: one of read, offer, withdraw, accept, relinquish, claim", action)
	}
	successor := strings.TrimSpace(in.Successor)
	if successor != "" && action != "offer" {
		return nil, CaptainOutput{}, fmt.Errorf("successor applies only to action=offer; %s takes repo only", action)
	}
	budget := r.responseBudget(req)
	if action == "read" {
		st, err := r.api.GetCaptain(ctx, repo)
		if err != nil {
			return nil, CaptainOutput{}, fmt.Errorf("get captain: %w", err)
		}
		out, err := boundCaptainOutput(CaptainOutput{Record: st}, repo, budget)
		if err != nil {
			return nil, CaptainOutput{}, err
		}
		return nil, out, nil
	}
	res, err := r.api.PostCaptainVerb(ctx, action, repo, successor)
	if err != nil {
		return nil, CaptainOutput{}, fmt.Errorf("captain %s: %w", action, err)
	}
	out, err := boundCaptainOutput(CaptainOutput{Result: res}, repo, budget)
	if err != nil {
		return nil, CaptainOutput{}, err
	}
	return nil, out, nil
}

// boundCaptainOutput is the ADR-077 ladder for fishhawk_captain. Every tier
// MARKS its truncation.
//
//	B1    drop history from the OLDEST end (halving), keeping the newest
//	      entries — the ones nearest the current record.
//	FLOOR history and the verb event's payload dropped, every retained
//	      string capped: the current captain, pending offer and last captain
//	      are what the record is FOR, and are always kept. The partition
//	      block is kept too (#6207): a stray must never vanish silently, so
//	      the floor lists the newest captainFloorStrayCap strays and names the
//	      exact number dropped. B1 never touches the partition block.
func boundCaptainOutput(out CaptainOutput, repo string, budget responseBudget) (CaptainOutput, error) {
	set := func(o *CaptainOutput, e *Elisions) { o.Elisions = e }
	n, err := marshalledLen(out)
	if err != nil {
		return out, err
	}
	if n <= budget.bytes {
		return out, nil
	}
	pointer := pointerREST("/v0/captain?repo=" + repo)
	if out.Record != nil && len(out.Record.History) > 1 {
		led := &elisionLedger{budget: budget.bytes, source: budget.source, tier: "B1",
			note: "response reduced to fit the tool-result byte budget"}
		total := len(out.Record.History)
		for len(out.Record.History) > 1 {
			keep := len(out.Record.History) / 2
			out.Record.History = out.Record.History[len(out.Record.History)-keep:]
			led.entries = []elidedField{newStoredElision("record.history", fmt.Sprintf(
				"%d oldest history entries were dropped to fit the byte budget; the newest %d are kept and the current captain, pending offer and last captain are intact. The surface below returns the history",
				total-keep, keep), pointer.retrievalPointer, total-keep)}
			fits, ferr := attachAndMeasureOut(&out, led, budget.bytes, set)
			if ferr != nil {
				return out, ferr
			}
			if fits {
				return out, nil
			}
		}
	}
	return captainFloor(out, pointer, budget)
}

// captainFloorStrayCap is how many partition strays the floor lists (#6207,
// approval condition C8): every stray is counted, up to this many are listed,
// and the elisions name the exact number dropped.
const captainFloorStrayCap = 3

// captainFloor keeps the record's identity fields and its partition block with
// every string capped, lists at most captainFloorStrayCap strays, and drops
// every unbounded part (history, event payload) under one aggregate elision.
func captainFloor(out CaptainOutput, pointer unboundedPointer, budget responseBudget) (CaptainOutput, error) {
	floor := CaptainOutput{}
	droppedStrays := 0
	if out.Record != nil {
		st := *out.Record
		st.Repo = capJSONString(st.Repo, floorFieldCap)
		st.Captain = capCaptainRecord(st.Captain)
		st.PendingOffer = capCaptainOffer(st.PendingOffer)
		if st.LastCaptain != nil {
			v := capJSONString(*st.LastCaptain, floorFieldCap)
			st.LastCaptain = &v
		}
		st.History = []CaptainHistoryEntry{}
		st.Partition, droppedStrays = capCaptainPartition(st.Partition)
		floor.Record = &st
	}
	if out.Result != nil {
		res := *out.Result
		res.Repo = capJSONString(res.Repo, floorFieldCap)
		res.Event.Payload = nil
		res.Event.Category = capJSONString(res.Event.Category, floorFieldCap)
		res.Captain = capCaptainRecord(res.Captain)
		res.PendingOffer = capCaptainOffer(res.PendingOffer)
		floor.Result = &res
	}
	led := &elisionLedger{budget: budget.bytes, source: budget.source, tier: floorTierName,
		note: "reduced to the constant-size floor: the current captain, pending offer, last captain and partition block with every string capped. The \"*\" entry below is an AGGREGATE — the floor tier's explicit exception to per-field itemisation"}
	strays := ""
	if droppedStrays > 0 {
		strays = fmt.Sprintf(", %d partition strays beyond the newest %d were omitted", droppedStrays, captainFloorStrayCap)
	}
	led.add(aggregateStoredElision("*", fmt.Sprintf(
		"the history list and the event payload were omitted%s and every retained string was capped to %d bytes; the surface below returns the full record", strays, floorFieldCap),
		[]string{pointer.String()}))
	if droppedStrays > 0 {
		// Every stray is counted: the exact number dropped rides omitted_count
		// so a stray never vanishes silently (approval condition C8).
		led.add(newStoredElision("record.partition.strays", fmt.Sprintf(
			"%d strays beyond the newest %d were omitted; a stray is never the captain. The surface below returns every stray",
			droppedStrays, captainFloorStrayCap), pointer.retrievalPointer, droppedStrays))
	}
	w, err := led.wire()
	if err != nil {
		return out, err
	}
	floor.Elisions = w
	return floor, nil
}

func capCaptainRecord(c *CaptainRecord) *CaptainRecord {
	if c == nil {
		return nil
	}
	v := *c
	v.Subject = capJSONString(v.Subject, floorFieldCap)
	v.Basis = capJSONString(v.Basis, floorFieldCap)
	v.AssignedEntryHash = capJSONString(v.AssignedEntryHash, floorFieldCap)
	return &v
}

// capCaptainPartition caps every string in the partition block and lists at
// most captainFloorStrayCap strays (the newest: the backend orders them by
// last_sequence descending), returning how many it dropped. strays stays a
// non-nil slice so the floor never renders a listed-nothing as null.
func capCaptainPartition(p *CaptainPartition) (*CaptainPartition, int) {
	if p == nil {
		return nil, 0
	}
	v := *p
	v.Record = capJSONString(v.Record, floorFieldCap)
	v.AccountID = capJSONString(v.AccountID, floorFieldCap)
	v.Basis = capJSONString(v.Basis, floorFieldCap)
	dropped := 0
	kept := p.Strays
	if len(kept) > captainFloorStrayCap {
		dropped = len(kept) - captainFloorStrayCap
		kept = kept[:captainFloorStrayCap]
	}
	v.Strays = make([]CaptainPartitionStray, 0, len(kept))
	for _, s := range kept {
		s.Partition = capJSONString(s.Partition, floorFieldCap)
		s.AccountID = capJSONString(s.AccountID, floorFieldCap)
		if s.Captain != nil {
			c := capJSONString(*s.Captain, floorFieldCap)
			s.Captain = &c
		}
		s.RedactionNote = capJSONString(s.RedactionNote, floorFieldCap)
		v.Strays = append(v.Strays, s)
	}
	return &v, dropped
}

func capCaptainOffer(o *CaptainOffer) *CaptainOffer {
	if o == nil {
		return nil
	}
	v := *o
	v.Successor = capJSONString(v.Successor, floorFieldCap)
	v.OfferedBy = capJSONString(v.OfferedBy, floorFieldCap)
	v.OfferEntryHash = capJSONString(v.OfferEntryHash, floorFieldCap)
	return &v
}
