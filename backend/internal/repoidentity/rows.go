package repoidentity

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
)

// Keep NULL, empty and zero distinct at the persistence boundary. Only Scope
// crosses into credential selection. Version is short-lived xmin evidence.
type rowFacts struct {
	Key                        rowKey
	Version                    string
	RepositoryID               *uuid.UUID
	Repo                       *string
	At                         time.Time
	AccountID                  *uuid.UUID
	RunnerKind                 string
	Ref                        *string
	InstallationID             pgtype.Int8
	Provider                   string
	RunID                      *uuid.UUID
	IssueRef, DecisionRecordID string
}

type observation struct {
	rowFacts
	Parent *rowFacts
}

type rowHints struct {
	Partitioned bool // physical account column or validated run parent, even when NULL
	AccountID   *uuid.UUID
	Provider    string
	Scope       forge.CredentialScope
	Reason      string
}

func (r rowFacts) parentKey(t tableSpec) rowKey {
	switch t.pk {
	case "draft_id", "run_id":
		return rowKey{Table: t.parent, ID: r.Key.ID}
	}
	if t.parent != "" && r.RunID != nil {
		return rowKey{Table: t.parent, ID: *r.RunID}
	}
	return rowKey{}
}

// foldName is the D2 key for comparisons and claim grouping. EqualFold
// would also equate spellings whose lower-case keys differ.
func foldName(name string) string { return strings.ToLower(name) }

// effectiveHints never falls back from a contradictory partition or anchor.
// A filing is independently pinned, but must respect any existing draft pin.
func (o observation) effectiveHints() rowHints {
	t, ok := tableFor(o.Key.Table)
	if !ok {
		return rowHints{Reason: "unsupported table"}
	}
	if o.Repo == nil || *o.Repo == "" {
		return rowHints{Reason: "no repository text"}
	}
	h := rowHints{AccountID: o.AccountID, Partitioned: t.ownAccount}
	switch t.name {
	case "runs":
		return o.runHints()
	case "campaigns":
		if o.RunnerKind == "gitlab_ci" {
			h.Provider = "gitlab"
		}
	case "repo_acl_entries":
		h.Provider = o.Provider
	case "merge_windows":
		if o.InstallationID.Valid {
			if o.InstallationID.Int64 <= 0 {
				return rowHints{Reason: "invalid window installation"}
			}
			h.Provider = "github"
			h.Scope = forge.FromGitHubInstallationID(o.InstallationID.Int64)
		}
	case "crew_messages":
		if o.RunID != nil || o.IssueRef != "" || o.DecisionRecordID != "" {
			return rowHints{Reason: "mixed crew anchors"}
		}
	case "alert_incidents":
		if o.RunID == nil {
			return h
		}
	}
	if t.parent == "" {
		return h
	}
	p := o.Parent
	if p == nil || p.Key != o.parentKey(t) {
		return rowHints{Reason: "missing parent"}
	}
	draft := t.parent == "refinement_drafts"
	if t.ownAccount && (!draft || p.AccountID != nil) && !sameUUID(o.AccountID, p.AccountID) {
		return rowHints{Reason: "parent account mismatch"}
	}
	if (p.Repo == nil && !draft) || (p.Repo != nil && foldName(*p.Repo) != foldName(*o.Repo)) {
		return rowHints{Reason: "parent repository mismatch"}
	}
	if draft {
		return h
	}
	return p.runHints()
}

func sameUUID(a, b *uuid.UUID) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// Migration 0076 leaves both NULL and empty refs eligible for fallback.
// gitlab_ci independently rules out a numeric GitHub installation.
func (r rowFacts) runHints() rowHints {
	h := rowHints{AccountID: r.AccountID, Partitioned: true, Provider: forge.FamilyOfInstallationRef(r.Ref)}
	ci := r.RunnerKind == "gitlab_ci"
	var fallback string
	if r.InstallationID.Valid {
		if r.InstallationID.Int64 < 0 {
			return rowHints{Reason: "negative installation"}
		}
		fallback = forge.FromGitHubInstallationID(r.InstallationID.Int64).Ref()
	}
	ref := fallback
	if r.Ref != nil && *r.Ref != "" {
		ref = *r.Ref
		if account.ValidateInstallationRef(h.Provider, ref) != nil {
			return rowHints{Reason: "invalid installation ref"}
		}
		// The account validator permits whitespace, signs and leading zeroes
		// in a GitHub ref.
		digits := strings.TrimPrefix(ref, "gitlab:")
		n, err := strconv.ParseInt(digits, 10, 64)
		if err != nil || strconv.FormatInt(n, 10) != digits {
			return rowHints{Reason: "noncanonical installation ref"}
		}
		if fallback != "" && ref != fallback {
			return rowHints{Reason: "conflicting installations"}
		}
	}
	if ci {
		if ref != "" && h.Provider != "gitlab" {
			return rowHints{Reason: "gitlab_ci with GitHub installation"}
		}
		h.Provider = "gitlab"
	}
	h.Scope = forge.FromRef(ref)
	return h
}

// scanRows runs inside the caller's consistent snapshot. Bound runs and
// drafts supply parent evidence only. No inner join can hide dangling rows.
func scanRows(ctx context.Context, tx pgx.Tx) ([]observation, error) {
	parents := make(map[rowKey]*rowFacts)
	var out []observation
	for _, t := range tables() {
		isParent := t.name == "runs" || t.name == "refinement_drafts"
		var r rowFacts
		r.Key.Table = t.name
		var names []string
		var dest []any
		for _, col := range append(t.keyColumns(&r.Key), t.facts(&r)...) {
			names = append(names, col.sql())
			dest = append(dest, col.ptr)
		}
		query := "SELECT " + strings.Join(names, ",") + ",repository_id,xmin::text FROM " + pgx.Identifier{t.name}.Sanitize()
		if !isParent {
			query += " WHERE repository_id IS NULL"
		}
		rows, err := tx.Query(ctx, query)
		if err != nil {
			return nil, err
		}
		_, err = pgx.ForEachRow(rows, append(dest, &r.RepositoryID, &r.Version), func() error {
			if isParent {
				parent := r
				parents[r.Key] = &parent
			}
			if r.RepositoryID == nil {
				out = append(out, observation{rowFacts: r, Parent: parents[r.parentKey(t)]})
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("inventory %s: %w", t.name, err)
		}
	}
	return out, nil
}

var errRowChanged = errors.New("repository observation changed, repeat inventory")

type rowBinding struct {
	RepositoryID uuid.UUID
	Version      string
}

// bindRow must run parent-first in one transaction. applied holds only
// successful RETURNING results from this transaction. Roll back on any error.
func bindRow(ctx context.Context, tx pgx.Tx, o observation, id uuid.UUID, applied map[rowKey]rowBinding) (rowBinding, error) {
	if reason := o.effectiveHints().Reason; reason != "" {
		return rowBinding{}, fmt.Errorf("%w: %s", errRowChanged, reason)
	}
	if o.Parent != nil {
		p := *o.Parent
		if b, ok := applied[p.Key]; ok {
			p.RepositoryID, p.Version = &b.RepositoryID, b.Version
		}
		if (p.RepositoryID == nil && p.Key.Table == "runs") || (p.RepositoryID != nil && *p.RepositoryID != id) {
			return rowBinding{}, fmt.Errorf("%w: parent binding", errRowChanged)
		}
		if _, err := compareRow(ctx, tx, p, nil); err != nil {
			return rowBinding{}, err
		}
	}
	version, err := compareRow(ctx, tx, o.rowFacts, &id)
	return rowBinding{RepositoryID: id, Version: version}, err
}

// compareRow uses one predicate set for both FOR UPDATE and UPDATE. The
// caller passes nil for a parent lock, including an unbound draft. A write
// always requires the stored binding to be NULL, even for a stale caller.
func compareRow(ctx context.Context, tx pgx.Tx, r rowFacts, bind *uuid.UUID) (string, error) {
	t, _ := tableFor(r.Key.Table) // effectiveHints checked the table and parent key
	name := pgx.Identifier{t.name}.Sanitize()
	var keys, conditions []string
	var args []any
	param := func(value any) string {
		args = append(args, value)
		return "$" + strconv.Itoa(len(args))
	}
	for _, c := range t.keyColumns(&r.Key) {
		keys = append(keys, c.sql())
		conditions = append(conditions, c.operand()+" = "+param(c.value))
	}
	for _, c := range t.facts(&r) {
		conditions = append(conditions, c.operand()+" IS NOT DISTINCT FROM "+param(c.value))
	}
	conditions = append(conditions, "xmin::text = "+param(r.Version))
	where := strings.Join(conditions, " AND ")
	projection := strings.Join(keys, ",") + ",repository_id,xmin::text"
	var query string
	expected := r.RepositoryID
	if bind == nil {
		query = "SELECT " + projection + " FROM " + name + " WHERE " + where + " FOR UPDATE"
	} else {
		expected = bind
		query = "UPDATE " + name + " SET repository_id = " + param(bind) + " WHERE " + where + " AND repository_id IS NULL RETURNING " + projection
	}
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return "", err
	}
	got, err := pgx.CollectExactlyOneRow(rows, func(row pgx.CollectableRow) (rowFacts, error) {
		var result rowFacts
		result.Key.Table = t.name
		var dest []any
		for _, c := range t.keyColumns(&result.Key) {
			dest = append(dest, c.ptr)
		}
		err := row.Scan(append(dest, &result.RepositoryID, &result.Version)...)
		return result, err
	})
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, pgx.ErrTooManyRows) {
		return "", errRowChanged
	}
	if err != nil {
		return "", err
	}
	if got.Key != r.Key || !sameUUID(got.RepositoryID, expected) {
		return "", errRowChanged
	}
	return got.Version, nil
}
