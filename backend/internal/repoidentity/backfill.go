package repoidentity

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	db "github.com/kuhlman-labs/fishhawk/backend/internal/repoidentity/db"
)

// Options defaults to a preview. InvalidConfig allows a caller that could
// not parse credentials to inventory safely without attempting collection.
type Options struct {
	Sources              SourceConfig
	Apply, InvalidConfig bool
}

// Decision describes one typed key. Only successful decisions expose the
// current forge identity. A preview can lack a local UUID.
type Decision struct {
	Key            rowKey
	Status, Reason string
	Identity       identityKey
	RepositoryID   *uuid.UUID
	// Readback is a later observation of a key absent from the NULL scan.
	Readback string
}

// Report separates transaction outcome from source and output failures.
// An error does not imply that a nonempty apply rolled back.
type Report struct {
	Apply, InventoryOnly     bool
	Committed, CommitUnknown bool
	ReadbackFailed           bool
	Rows                     []Decision
	Failures                 []string
}

// Run performs one offline inventory, collection and optional atomic apply.
// A nil report means even the initial inventory could not be obtained.
func Run(ctx context.Context, pool *pgxpool.Pool, opts Options) (*Report, error) {
	c := opts.Sources
	return runBackfill(ctx, store{pool, c.githubBase(), c.GitLabBaseURL}, opts, collectSources)
}

type backfillStore interface {
	snapshot(context.Context) (inventory, error)
	checkRegistrations(context.Context, registrations) error
	apply(context.Context, inventory, []binding) (applyResult, error)
	readMissing(context.Context, []rowKey) (map[rowKey]string, error)
}

type collector func(context.Context, SourceConfig, inventory, func(context.Context, registrations) error) ([]scopeEvidence, error)

func runBackfill(ctx context.Context, s backfillStore, opts Options, collect collector) (*Report, error) {
	before, err := s.snapshot(ctx)
	if err != nil {
		if errors.Is(err, errVisibility) {
			return nil, errVisibility
		}
		return nil, errors.New("repository inventory failed, check the offline connection, schema and permissions")
	}
	report := &Report{Apply: opts.Apply}
	c := opts.Sources
	var scopes []scopeEvidence
	var blocked string
	switch {
	case opts.InvalidConfig:
		err = errors.New("invalid configuration")
	case c.GitHubSigner == nil && c.GitLabToken == "":
		_, err = freezeRoutes(c, before)
		report.InventoryOnly = err == nil
		blocked = "no forge configured"
	default:
		scopes, err = collect(ctx, c, before, s.checkRegistrations)
	}
	if err != nil {
		scopes = nil
		blocked = "configuration or registration check failed"
		for _, known := range []error{errRegistrations, errResidency, errUnsafeBase, errRegistry, errVisibility} {
			if errors.Is(err, known) {
				blocked = known.Error()
			}
		}
		err = errors.New(blocked)
	} else if report.InventoryOnly && opts.Apply {
		err = errors.New("apply requires configured forge credentials")
	}

	r := newResolver(before, scopes)
	batch := report.plan(before.Rows, r, blocked)
	report.Failures = r.failures
	if len(report.Failures) != 0 {
		err = errors.New("incomplete forge evidence")
	}
	if opts.Apply && len(batch) > 0 {
		result, applyErr := s.apply(ctx, before, batch)
		if outcome := report.reconcile(ctx, s, result, applyErr); outcome != nil {
			err = errors.Join(err, outcome)
		}
	}
	return report, err
}

func compareKeys(a, b rowKey) int {
	if a.Table != b.Table {
		for _, t := range tables() {
			if a.Table == t.name {
				return -1
			}
			if b.Table == t.name {
				return 1
			}
		}
	}
	return cmp.Or(bytes.Compare(a.ID[:], b.ID[:]), cmp.Compare(a.Sequence, b.Sequence), slices.Compare(a.Incident[:], b.Incident[:]))
}

func (report *Report) plan(rows []observation, r *resolver, blocked string) []binding {
	rows = slices.Clone(rows)
	slices.SortFunc(rows, func(a, b observation) int { return compareKeys(a.Key, b.Key) })
	parents := make(map[rowKey]identityKey)
	var batch []binding
	for _, row := range rows {
		p, reason := r.decide(row, parents, blocked)
		d := Decision{Key: row.Key, Status: "unresolved", Reason: reason}
		if reason == "" {
			d.Status, d.Identity = "planned", p.Identity
			if old, ok := r.identities[p.Identity]; ok {
				d.RepositoryID = &old.ID
			}
			parents[row.Key] = p.Identity
			batch = append(batch, binding{row.Key, p.Identity, &p})
		}
		report.Rows = append(report.Rows, d)
	}
	return batch
}

func applyFailure(err error) string {
	var pg *pgconn.PgError
	switch {
	case errors.Is(err, errCommitUnknown):
		return "commit unknown"
	case errors.Is(err, errRowChanged), errors.Is(err, errHistory), errors.Is(err, errRegistrations):
		return "changed since read"
	case errors.Is(err, errConflict), errors.Is(err, errProof):
		return "binding conflict"
	case errors.As(err, &pg) && pg.Code == "55P03":
		return "locked"
	default:
		return "batch rolled back"
	}
}

func (report *Report) reconcile(ctx context.Context, s backfillStore, result applyResult, applyErr error) error {
	report.Committed = applyErr == nil
	report.CommitUnknown = errors.Is(applyErr, errCommitUnknown)
	report.ReadbackFailed = result.ReadbackErr != nil
	remaining := make(map[rowKey]bool)
	for _, o := range result.Remaining {
		remaining[o.Key] = true
	}
	var missing []rowKey
	var err error
	if report.CommitUnknown {
		err = errCommitUnknown
	} else if applyErr != nil {
		err = errors.New(applyFailure(applyErr) + ", repeat inventory in an offline window with writers quiescent")
	}
	for i, d := range report.Rows {
		if d.Status == "planned" {
			if bound, ok := result.Bound[d.Key]; report.Committed && ok && !remaining[d.Key] {
				report.Rows[i].Status = "committed"
				report.Rows[i].RepositoryID = &bound.RepositoryID
				continue
			}
			reason := "batch rolled back"
			switch {
			case report.Committed:
				reason = "write skipped"
				err = errors.New("incomplete binding result, check persisted bindings before retrying")
			case result.Failed == (rowKey{}) || result.Failed == d.Key || report.CommitUnknown:
				reason = applyFailure(applyErr)
			}
			report.Rows[i] = Decision{Key: d.Key, Status: "unresolved", Reason: reason}
		}
		if !remaining[d.Key] && !report.ReadbackFailed {
			missing = append(missing, d.Key)
		}
		delete(remaining, d.Key)
	}
	for k := range remaining {
		report.Rows = append(report.Rows, Decision{Key: k, Status: "unresolved", Reason: "unobserved"})
	}
	if len(missing) > 0 {
		state, readErr := s.readMissing(ctx, missing)
		report.ReadbackFailed = readErr != nil
		for i, d := range report.Rows {
			status := state[d.Key]
			if status == "bound" && !report.CommitUnknown {
				status = "externally bound"
			}
			report.Rows[i].Readback = status
		}
	}
	slices.SortFunc(report.Rows, func(a, b Decision) int { return compareKeys(a.Key, b.Key) })
	if report.ReadbackFailed {
		err = errors.Join(err, errors.New("readback failed, verify persisted bindings before retrying"))
	}
	return err
}

// The store returns the NULL set at the transaction snapshot. Absence
// alone cannot distinguish a deletion from a concurrent binding. Annotate
// such keys separately, never crediting a later binding to this batch.
func (s store) readMissing(ctx context.Context, keys []rowKey) (map[rowKey]string, error) {
	var state map[rowKey]string
	err := pgx.BeginTxFunc(ctx, s.pool, inventoryOptions, func(tx pgx.Tx) error {
		var err error
		state, err = readAbsent(ctx, tx, keys)
		return err
	})
	return state, err
}

func readAbsent(ctx context.Context, tx pgx.Tx, keys []rowKey) (map[rowKey]string, error) {
	allowed, err := db.New(tx).OfflineRole(ctx)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, errVisibility
	}
	state := make(map[rowKey]string)
	for _, key := range keys {
		status, err := readKey(ctx, tx, key)
		if err != nil {
			return nil, err
		}
		state[key] = status
	}
	return state, nil
}

func readKey(ctx context.Context, tx pgx.Tx, key rowKey) (string, error) {
	t, _ := tableFor(key.Table) // keys come exclusively from the original scan
	var predicates []string
	var args []any
	for _, col := range t.keyColumns(&key) {
		args = append(args, col.value)
		predicates = append(predicates, fmt.Sprintf("%s = $%d", col.operand(), len(args)))
	}
	query := "SELECT repository_id FROM " + pgx.Identifier{t.name}.Sanitize() + " WHERE " + strings.Join(predicates, " AND ")
	var id *uuid.UUID
	err := tx.QueryRow(ctx, query, args...).Scan(&id)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "vanished", nil
	case err != nil:
		return "", err
	case id == nil:
		return "NULL again", nil
	default:
		return "bound", nil
	}
}

// TableTotal counts excluded rows within unresolved. Absent keys are
// reported separately because they were outside the final NULL inventory.
type TableTotal struct {
	Table                                  string
	Resolved, Unresolved, Excluded, Absent int
}

// Totals returns the registry in order, or nil if readback failed.
func (report *Report) Totals() []TableTotal {
	if report.ReadbackFailed {
		return nil
	}
	counts := make(map[string]*TableTotal)
	var out []TableTotal
	for _, t := range tables() {
		out = append(out, TableTotal{Table: t.name})
	}
	for i := range out {
		counts[out[i].Table] = &out[i]
	}
	for _, d := range report.Rows {
		c := counts[d.Key.Table]
		switch {
		case d.Readback != "":
			c.Absent++
		case d.Status == "unresolved":
			c.Unresolved++
			if d.Reason == excluded {
				c.Excluded++
			}
		default:
			c.Resolved++
		}
	}
	return out
}

// JSON escapes C0 controls. Escape DEL and C1 in incident text as well.
func reportKey(k rowKey) string {
	raw := k.String()
	if strings.IndexFunc(raw, unicode.IsControl) < 0 {
		return raw
	}
	var b strings.Builder
	for _, ch := range raw {
		if unicode.IsControl(ch) {
			fmt.Fprintf(&b, `\u%04x`, ch)
		} else {
			b.WriteRune(ch)
		}
	}
	return b.String()
}

// Write emits deterministic operator output. A failed report write must
// never retry a committed transaction. Diagnostics belong on stderr.
func (report *Report) Write(w io.Writer) error {
	var b strings.Builder
	mode := "dry-run"
	if report.Apply {
		mode = "apply"
	}
	fmt.Fprintf(&b, "mode=%s current evidence only, no historical proof\n", mode)
	if report.ReadbackFailed {
		b.WriteString("final inventory unavailable\n")
	}
	for _, c := range report.Totals() {
		fmt.Fprintf(&b, "%s resolved=%d unresolved=%d excluded=%d (subset of unresolved) absent=%d\n", c.Table, c.Resolved, c.Unresolved, c.Excluded, c.Absent)
	}
	for _, d := range report.Rows {
		fmt.Fprintf(&b, "%s key=%s %s", d.Key.Table, reportKey(d.Key), d.Status)
		if d.Reason != "" {
			fmt.Fprintf(&b, " reason=%q", d.Reason)
		} else {
			fmt.Fprintf(&b, " provider=%s host=%q forge_repo_id=%s", d.Identity.Provider, d.Identity.Host, d.Identity.ForgeRepoID)
			if d.RepositoryID != nil {
				fmt.Fprintf(&b, " repository_id=%s", d.RepositoryID)
			}
		}
		if d.Readback != "" {
			fmt.Fprintf(&b, " absent=true later_readback=%q", d.Readback)
		}
		b.WriteByte('\n')
	}
	n, err := io.WriteString(w, b.String())
	if err == nil && n != b.Len() {
		return io.ErrShortWrite
	}
	return err
}
