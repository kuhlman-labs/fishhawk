// Package repoidentity inventories legacy repository observations for the
// offline ADR-105 backfill. A binding records evidence and conveys no access.
package repoidentity

import (
	"encoding/json"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type tableSpec struct {
	name, pk, repo, clock string
	ownAccount            bool
	parent                string
}

// Return a fresh allowlist in parent-first order. pk names the first key
// column (only alert_incidents has a composite key). Physical account columns
// matter even where the current writer omits them or RLS is not enabled.
func tables() []tableSpec {
	return []tableSpec{
		{"runs", "id", "repo", "created_at", true, ""},
		{"campaigns", "id", "repo", "created_at", true, ""},
		{"refinement_drafts", "id", "repo", "created_at", true, ""},
		{"refinement_filing_sessions", "draft_id", "repo", "created_at", true, "refinement_drafts"},
		{"repo_acl_entries", "id", "repo", "created_at", false, ""},
		{"decision_index", "source_sequence", "repo", "decided_at", true, "runs"},
		{"captain_read_watermarks", "id", "repo", "updated_at", true, ""},
		{"crew_messages", "sent_sequence", "repository", "sent_at", true, ""},
		{"user_report_cursors", "id", "repo", "updated_at", true, ""},
		{"alert_incidents", "source_id", "repo", "first_seen_at", false, "runs"},
		{"merge_candidate_queue_entries", "id", "repo", "enqueued_at", false, "runs"},
		{"specialist_jobs", "id", "subject_repo", "requested_at", true, ""},
		{"merge_queue_trains", "id", "repo", "created_at", true, ""},
		{"merge_queue_verdicts", "id", "repo", "recorded_at", true, ""},
		{"watch_seats", "id", "repository", "attached_at", true, ""},
		{"merge_base_occupancies", "run_id", "repo", "occupied_since", true, "runs"},
		{"merge_windows", "id", "repo", "opened_at", true, ""},
		{"captain_requests", "raised_sequence", "repository", "raised_at", true, ""},
		{"merge_queue_external_advances", "id", "repo", "observed_at", true, ""},
	}
}

func tableFor(name string) (tableSpec, bool) {
	for _, t := range tables() {
		if t.name == name {
			return t, true
		}
	}
	return tableSpec{}, false
}

// rowKey is comparable. Reports use a JSON tuple so a slash in a source or
// fingerprint cannot change the key boundary. Sequences remain JSON numbers.
type rowKey struct {
	Table    string
	ID       uuid.UUID
	Sequence int64
	Incident [3]string
}

func (k rowKey) String() string {
	t, _ := tableFor(k.Table)
	var tuple []any
	for _, col := range t.keyColumns(&k) {
		tuple = append(tuple, col.ptr)
	}
	b, _ := json.Marshal(tuple) // UUID, bigint and text only
	return string(b)
}

// A projection and its typed pgx scan destination are also the exact
// comparison operands for the lock and conditional update.
type column struct {
	name  string
	ptr   any
	value any
}

// Bind the typed value itself. Passing the scan destination (e.g. **uuid.UUID)
// to pgx can invoke driver.Valuer on a nil inner pointer.
func field[T any](name string, ptr *T) column {
	return column{name, ptr, *ptr}
}

func (c column) sql() string {
	return pgx.Identifier{c.name}.Sanitize()
}

// Force byte equality even under a nondeterministic database collation.
func (c column) operand() string {
	switch c.ptr.(type) {
	case *string, **string:
		return c.sql() + ` COLLATE "C"`
	}
	return c.sql()
}

func (t tableSpec) keyColumns(k *rowKey) []column {
	switch t.pk {
	case "source_id":
		return []column{field(t.pk, &k.Incident[0]), field("repo", &k.Incident[1]), field("fingerprint", &k.Incident[2])}
	case "source_sequence", "sent_sequence", "raised_sequence":
		return []column{field(t.pk, &k.Sequence)}
	default:
		return []column{field(t.pk, &k.ID)}
	}
}

func (t tableSpec) facts(r *rowFacts) []column {
	cols := []column{field(t.repo, &r.Repo), field(t.clock, &r.At)}
	if t.ownAccount {
		cols = append(cols, field("account_id", &r.AccountID))
	}
	switch t.name {
	case "runs":
		cols = append(cols, field("runner_kind", &r.RunnerKind), field("installation_ref", &r.Ref),
			field("installation_id", &r.InstallationID))
	case "campaigns":
		cols = append(cols, field("runner_kind", &r.RunnerKind))
	case "repo_acl_entries":
		cols = append(cols, field("provider", &r.Provider))
	case "merge_windows":
		cols = append(cols, field("installation_id", &r.InstallationID))
	case "crew_messages":
		cols = append(cols, field("run_id", &r.RunID), field("issue_ref", &r.IssueRef),
			field("decision_record_id", &r.DecisionRecordID))
	case "decision_index", "alert_incidents", "merge_candidate_queue_entries":
		cols = append(cols, field("run_id", &r.RunID))
	}
	return cols
}
