package captainrequest

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
)

// Escalation is the D5 reference and its ordering inputs. Crew prose stays
// on the chain. The list writer derives age from SentAt at the list instant.
type Escalation struct {
	SentSequence int64
	SenderRole   crewmessage.Role
	Anchor       crewmessage.Anchor
	SentAt       time.Time
	OpenBlocks   int
}

type escalationResult struct {
	Items                 []Escalation
	ClosedEscalationCount int
}

// Fold dispositions on the send's own chain and sequence. JSONB equality
// excludes strings but equates 42.0 and 42. Also require the stored number's
// spelling to match the integer, as crewEscalationOpen's int64 decode does.
// Only the trusted sequence is cast. Rulings supersede even an earlier expiry.
const escalationSQL = `
	SELECT s.sequence, s.ts, s.payload->'message', s.run_id,
	       COALESCE(r.repo, ''), COALESCE(r.state, ''),
	       (array_agg(d.ts ORDER BY d.sequence) FILTER (WHERE d.payload->>'disposition' = $6))[1]
	FROM audit_entries s
	LEFT JOIN runs r ON r.id = s.run_id AND r.account_id IS NOT DISTINCT FROM s.account_id
	LEFT JOIN audit_entries d ON d.category = $5
	    AND d.account_id IS NOT DISTINCT FROM s.account_id
	    AND d.run_id IS NOT DISTINCT FROM s.run_id
	    AND d.payload->'sent_sequence' = to_jsonb(s.sequence)
	    AND d.payload->>'sent_sequence' = s.sequence::text
	WHERE s.account_id IS NOT DISTINCT FROM $1
	    AND s.category = $2
	    AND NOT (s.payload ? 'thread_root_sequence')
	    AND s.payload->'message'->>'type' = $3
	    AND s.payload->'message'->>'recipient_role' = $4
	GROUP BY s.id, r.id
	HAVING count(*) FILTER (WHERE d.payload->>'disposition' IN ($7, $8)) = 0`

// readEscalations runs in the caller's tenant read-only transaction q, with
// List's visibility callback, observation instant now and Limits.StaleAge.
// It returns every visible match (empty State means open) and counts visible
// history across states. The caller ranks and applies EscalationListMax.
func readEscalations(ctx context.Context, q queryer, p ListParams, now time.Time, staleAge time.Duration) (escalationResult, error) {
	if p.Kind != "" || p.RaisedBy != "" || State(p.State).Terminal() {
		return escalationResult{}, nil
	}
	if p.Visible == nil {
		return escalationResult{}, errListNoVisibility
	}

	rows, err := q.Query(ctx, escalationSQL, p.Account, crewmessage.CategorySent,
		crewmessage.TypeEscalation, crewmessage.RoleCaptain, crewmessage.CategoryDisposed,
		crewmessage.DispositionExpired, crewmessage.DispositionAccepted, crewmessage.DispositionRejected)
	if err != nil {
		return escalationResult{}, fmt.Errorf("captainrequest: query escalations: %w", err)
	}

	type candidate struct {
		item   Escalation
		closed bool
	}
	byRepo := make(map[string][]candidate)
	var (
		seq               int64
		sentAt            time.Time
		raw               []byte
		runID             *uuid.UUID
		runRepo, runState string
		expiredAt         *time.Time
	)
	// ForEachRow closes rows and checks rows.Err before any visibility call.
	_, err = pgx.ForEachRow(rows, []any{&seq, &sentAt, &raw, &runID, &runRepo, &runState, &expiredAt}, func() error {
		msg, err := crewmessage.Parse(raw)
		if err != nil {
			return nil
		}
		repo := escalationRepository(msg.Anchor, runID, runRepo)
		if repo == "" || (p.Repository != "" && repo != p.Repository) {
			return nil
		}
		blocks, closed := escalationState(runID != nil, runState, expiredAt, now, staleAge)
		item := Escalation{
			SentSequence: seq, SenderRole: msg.SenderRole, Anchor: msg.Anchor,
			SentAt: sentAt.UTC(), OpenBlocks: blocks,
		}
		byRepo[repo] = append(byRepo[repo], candidate{item: item, closed: closed})
		return nil
	})
	if err != nil {
		return escalationResult{}, fmt.Errorf("captainrequest: read escalations: %w", err)
	}

	var out escalationResult
	for repo, roots := range byRepo {
		ok, err := p.Visible(ctx, repo)
		if err != nil {
			return escalationResult{}, fmt.Errorf("captainrequest: list: repository visibility: %w", err)
		}
		if !ok {
			continue
		}
		for _, root := range roots {
			if root.closed {
				out.ClosedEscalationCount++
			}
			if p.State == ListStateAll || root.closed == (p.State == ListStateClosed) {
				out.Items = append(out.Items, root.item)
			}
		}
	}
	return out, nil
}

// escalationRepository resolves a validated, single-member anchor against
// its chain. A missing or account-mismatched run joins to an empty runRepo.
func escalationRepository(anchor crewmessage.Anchor, runID *uuid.UUID, runRepo string) string {
	if runID != nil {
		id, err := uuid.Parse(anchor.RunID)
		if err != nil || id != *runID {
			return ""
		}
		return runRepo
	}
	if anchor.Repository != "" {
		return anchor.Repository
	}
	return escalationIssueRef(anchor.IssueRef)
}

// escalationIssueRef accepts exactly owner/name#<positive decimal int64>.
func escalationIssueRef(ref string) string {
	repo, number, _ := strings.Cut(ref, "#")
	// Unsigned decimal rejects either sign. Limit it to the positive
	// range of an int64 and reject zero and leading zeroes together.
	if _, err := strconv.ParseUint(number, 10, 63); err != nil || strings.HasPrefix(number, "0") {
		return ""
	}
	if strings.Count(repo, "/") != 1 || !validRepository(repo) {
		return ""
	}
	return repo
}

// escalationState counts only known live runs. Expiry alone moves a global
// root to history after staleAge. A run root also needs a known terminal state.
func escalationState(onRun bool, state string, expiredAt *time.Time, now time.Time, staleAge time.Duration) (blocks int, closed bool) {
	if !onRun {
		return 0, expiredAt != nil && now.Sub(*expiredAt) > staleAge
	}
	terminal, err := runStateTerminal(state)
	if err != nil {
		return 0, false
	}
	if !terminal {
		return 1, false
	}
	return 0, expiredAt != nil
}
