package repoidentity

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	db "github.com/kuhlman-labs/fishhawk/backend/internal/repoidentity/db"
)

var (
	errVisibility    = errors.New("repository inventory requires an authorized offline superuser or BYPASSRLS connection")
	errRegistrations = errors.New("registration changed, repeat inventory with writers quiescent")
	errHistory       = errors.New("repository history changed, repeat inventory with writers quiescent")
	errProof         = errors.New("repository binding proof does not match the observed partition or route")
	errConflict      = errors.New("repository owner or name claim conflict")
	errCommitUnknown = errors.New("unknown commit outcome, check persisted bindings before retrying")
)

// Deployment defaults are the exact API roots frozen for collection. A
// per-installation override replaces the root, including any path prefix.
type store struct {
	pool                   *pgxpool.Pool
	githubBase, gitlabBase string
}

type registrations struct {
	Accounts      []db.AccountsRow
	Installations []db.InstallationsRow
}

type inventory struct {
	registrations
	Identities []db.IdentitiesRow
	Claims     []db.ClaimsRow
	Rows       []observation
}

type identityKey struct {
	Provider, Host, ForgeRepoID string
}

// Only corroborated evidence enters a binding. The resolver decides
// completeness, uniqueness, creation time and redirect history before apply.
// SameAccountMove requires affirmative D5 evidence even on a local deployment.
// Enrich is separate permission to record a previously unknown owner.
type bindingProof struct {
	Identity                identityKey
	DisplayName             string
	Scope                   forge.CredentialScope
	Endpoint                string
	AccountID               *uuid.UUID
	SameAccountMove, Enrich bool
}

type binding struct {
	Key      rowKey
	Identity identityKey
	Proof    *bindingProof
}

type applyResult struct {
	Bound     map[rowKey]rowBinding
	Remaining []observation
	Failed    rowKey
	// A failed readback must never be reported as zero remaining.
	ReadbackErr error
}

func readRegistrations(ctx context.Context, q *db.Queries) (registrations, error) {
	allowed, err := q.OfflineRole(ctx)
	if err != nil {
		return registrations{}, err
	}
	if !allowed {
		return registrations{}, errVisibility
	}
	accounts, err := q.Accounts(ctx)
	if err != nil {
		return registrations{}, err
	}
	installs, err := q.Installations(ctx)
	return registrations{accounts, installs}, err
}

func readCatalog(ctx context.Context, q *db.Queries) (inventory, error) {
	var s inventory
	var err error
	if s.registrations, err = readRegistrations(ctx, q); err != nil {
		return inventory{}, err
	}
	if s.Identities, err = q.Identities(ctx); err != nil {
		return inventory{}, err
	}
	s.Claims, err = q.Claims(ctx)
	return s, err
}

var inventoryOptions = pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}

// snapshot is the common preflight for preview and apply. Release the
// connection before the caller constructs clients or collects any evidence.
func (s store) snapshot(ctx context.Context) (inventory, error) {
	var snap inventory
	err := pgx.BeginTxFunc(ctx, s.pool, inventoryOptions, func(tx pgx.Tx) error {
		var err error
		snap, err = readCatalog(ctx, db.New(tx))
		if err != nil {
			return err
		}
		snap.Rows, err = scanRows(ctx, tx)
		return err
	})
	if err != nil {
		return inventory{}, err
	}
	return snap, nil
}

// checkRegistrations also runs after fetch in preview mode. Both projections
// are ordered by PK. Compare values behind nullable pointers, including xmin.
func (s store) checkRegistrations(ctx context.Context, before registrations) error {
	return pgx.BeginTxFunc(ctx, s.pool, inventoryOptions, func(tx pgx.Tx) error {
		current, err := readRegistrations(ctx, db.New(tx))
		if err != nil {
			return err
		}
		return before.compare(current)
	})
}

func (r registrations) compare(current registrations) error {
	if !reflect.DeepEqual(r, current) {
		return errRegistrations
	}
	return nil
}

func lockCatalog(ctx context.Context, q *db.Queries) error {
	if err := q.BoundLockWait(ctx); err != nil {
		return err
	}
	if err := q.LockRegistrations(ctx); err != nil {
		return err
	}
	return q.LockHistory(ctx)
}

func (s store) apply(ctx context.Context, before inventory, batch []binding) (applyResult, error) {
	if len(batch) == 0 {
		return applyResult{Remaining: before.Rows}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var result applyResult
	var committing bool
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		q := db.New(tx)
		// No SELECT before LOCK. Otherwise REPEATABLE READ could pin a
		// snapshot from before a contending writer committed.
		if err := lockCatalog(ctx, q); err != nil {
			return err
		}
		fresh, err := readCatalog(ctx, q)
		if err != nil {
			return err
		}
		if err := before.compare(fresh.registrations); err != nil {
			return err
		}
		if !reflect.DeepEqual(before.Identities, fresh.Identities) || !reflect.DeepEqual(before.Claims, fresh.Claims) {
			return errHistory
		}
		// Use the original parent-first inventory, never a substitute
		// observation supplied with a decision. Carry each RETURNING
		// version into its children's locks.
		pending := make(map[rowKey]binding, len(batch))
		for _, b := range batch {
			pending[b.Key] = b
		}
		catalog := indexCatalog(fresh)
		result.Bound = make(map[rowKey]rowBinding, len(batch))
		for _, row := range before.Rows {
			b, ok := pending[row.Key]
			if !ok {
				continue
			}
			bound, err := s.writeBinding(ctx, tx, catalog, row, b, result.Bound)
			if err != nil {
				result.Failed = row.Key
				return err
			}
			result.Bound[row.Key] = bound
		}
		if len(result.Bound) != len(batch) {
			return errRowChanged // duplicate or never observed
		}
		result.Remaining, err = scanRows(ctx, tx)
		committing = err == nil
		return err
	})
	if err == nil {
		return result, nil
	}
	if committing && !errors.Is(err, pgx.ErrTxCommitRollback) {
		err = errors.Join(errCommitUnknown, err)
	}
	// The write transaction has ended. Never expose provisional successes.
	after, readErr := s.snapshot(ctx)
	return applyResult{Failed: result.Failed, Remaining: after.Rows, ReadbackErr: readErr},
		fmt.Errorf("repository apply failed, recheck in an offline window with writers quiescent: %w", err)
}

func namespace(name string) string {
	owner, _, _ := strings.Cut(foldName(name), "/")
	return owner
}

type installationKey struct {
	provider, ref string
}

type lockedCatalog struct {
	installs   map[installationKey]db.InstallationsRow
	identities map[identityKey]db.IdentitiesRow
	live       map[uuid.UUID]string
}

// The indexes use the database unique keys. A large batch should not
// rescan the entire catalog under the write locks for each legacy row.
func indexCatalog(fresh inventory) lockedCatalog {
	c := lockedCatalog{
		installs:   make(map[installationKey]db.InstallationsRow),
		identities: make(map[identityKey]db.IdentitiesRow),
		live:       make(map[uuid.UUID]string),
	}
	for _, claim := range fresh.Claims {
		if !claim.SupersededAt.Valid {
			c.live[claim.RepositoryID] = claim.NameFolded
		}
	}
	for _, i := range fresh.Installations {
		c.installs[installationKey{i.Provider, i.InstallationRef}] = i
	}
	for _, r := range fresh.Identities {
		c.identities[identityKey{r.Provider, r.ForgeHost, r.ForgeRepoID}] = r
	}
	return c
}

// A missing identity has no live name, even if the catalog contains a
// different repository whose primary key is the zero UUID.
func (c lockedCatalog) liveName(id identityKey) string {
	if old, ok := c.identities[id]; ok {
		return c.live[old.ID]
	}
	return ""
}

func (c lockedCatalog) namespaceMove(name string, p *bindingProof) bool {
	ns := namespace(p.DisplayName)
	old, known := c.identities[p.Identity]
	live := c.liveName(p.Identity)
	return namespace(name) != ns || (known && namespace(old.DisplayName) != ns) || (live != "" && namespace(live) != ns)
}

// An unscoped local row needs prior history for this exact identity.
// A route discovered from another row cannot establish its partition.
func (c lockedCatalog) provesMove(h rowHints, p *bindingProof) bool {
	if !h.Partitioned || p.Enrich || !sameUUID(h.AccountID, p.AccountID) {
		return false
	}
	if old, known := c.identities[p.Identity]; known {
		return sameUUID(old.AccountID, p.AccountID)
	}
	return h.AccountID != nil || h.Scope == p.Scope
}

func (s store) validateProof(c lockedCatalog, row observation, b binding) error {
	h := row.effectiveHints()
	p := b.Proof
	if p == nil || p.Identity != b.Identity || h.Reason != "" || p.Scope.IsZero() ||
		(h.Provider != "" && h.Provider != p.Identity.Provider) ||
		(!h.Scope.IsZero() && h.Scope != p.Scope) ||
		(h.AccountID != nil && !sameUUID(h.AccountID, p.AccountID)) {
		return errProof
	}

	base := s.githubBase
	i, ok := c.installs[installationKey{p.Identity.Provider, p.Scope.Ref()}]
	if p.Identity.Provider == "gitlab" {
		base = s.gitlabBase
		// GitLab scopes are registered projects. GitHub installation
		// numbers, in contrast, are independent of repository numbers.
		if p.Scope.Ref() != "gitlab:"+p.Identity.ForgeRepoID || i.ProjectPath == nil || *i.ProjectPath != p.DisplayName {
			return errProof
		}
	}
	var registered *uuid.UUID
	if ok {
		registered = &i.AccountID
		if i.ForgeBaseUrl != nil {
			base = *i.ForgeBaseUrl
		}
	}
	if !sameUUID(registered, p.AccountID) || base != p.Endpoint {
		return errProof
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" {
		return errProof
	}
	host := strings.ToLower(u.Host)
	if p.Identity.Provider == "github" && host == "api.github.com" {
		host = "github.com"
	}
	if host != p.Identity.Host {
		return errProof
	}

	if c.namespaceMove(*row.Repo, p) && (!p.SameAccountMove || !c.provesMove(h, p)) {
		return errProof
	}
	return nil
}

func (s store) writeBinding(ctx context.Context, tx pgx.Tx, c lockedCatalog, row observation, b binding, applied map[rowKey]rowBinding) (rowBinding, error) {
	if err := s.validateProof(c, row, b); err != nil {
		return rowBinding{}, err
	}
	q := db.New(tx)
	p := b.Proof
	repo, err := q.UpsertRepository(ctx, db.UpsertRepositoryParams{
		Provider: p.Identity.Provider, ForgeHost: p.Identity.Host, ForgeRepoID: p.Identity.ForgeRepoID,
		AccountID: p.AccountID, DisplayName: p.DisplayName, Enrich: p.Enrich,
	})
	if err != nil {
		return rowBinding{}, claimError(err)
	}
	if old, exists := c.identities[b.Identity]; (exists && old.ID != repo.ID) ||
		(identityKey{repo.Provider, repo.ForgeHost, repo.ForgeRepoID}) != p.Identity ||
		!sameUUID(repo.AccountID, p.AccountID) || repo.DisplayName != p.DisplayName {
		return rowBinding{}, errConflict
	}
	fold := foldName(repo.DisplayName)
	if err := q.SupersedeName(ctx, db.SupersedeNameParams{RepositoryID: repo.ID, NameFolded: fold}); err != nil {
		return rowBinding{}, err
	}
	live, err := q.UpsertLiveName(ctx, db.UpsertLiveNameParams{
		Provider: repo.Provider, ForgeHost: repo.ForgeHost, RepositoryID: repo.ID,
		NameFolded: fold, DisplayName: repo.DisplayName,
	})
	if err != nil {
		return rowBinding{}, claimError(err)
	}
	if live.RepositoryID != repo.ID || live.DisplayName != repo.DisplayName || live.NameFolded != fold || live.SupersededAt.Valid {
		return rowBinding{}, errConflict
	}
	if alias := foldName(*row.Repo); alias != fold {
		recorded, err := q.RecordAlias(ctx, db.RecordAliasParams{
			Provider: repo.Provider, ForgeHost: repo.ForgeHost, RepositoryID: repo.ID,
			NameFolded: alias, DisplayName: *row.Repo,
		})
		if err != nil {
			return rowBinding{}, err
		}
		if !recorded {
			return rowBinding{}, errConflict
		}
	}
	return bindRow(ctx, tx, row, repo.ID, applied)
}

func claimError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return errConflict
	}
	return err
}
