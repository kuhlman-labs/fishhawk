package account

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

// ErrGrantConflict requires a fresh selection. Only the internal timestamp
// collision is retryable with the original selection.
var (
	ErrGrantConflict = errors.New("account: grant or policy changed")
	errGrantOrdering = errors.New("account: grant update does not postdate live sessions")
)

// GrantTx holds the workspace lock until the callback returns. Use Tx for
// other packages' queries (in particular, the sign-in writes).
type GrantTx struct {
	Tx      pgx.Tx
	Queries *accountdb.Queries
	Account accountdb.LockGrantAccountRow
}

// WithGrantTransaction serializes grant changes and issuance on the account
// before taking any grant lock. fn must recheck the original selector on
// every invocation and publish results only after successful commit.
func WithGrantTransaction(ctx context.Context, q *accountdb.Queries, accountID uuid.UUID, fn func(GrantTx) error) error {
	for range 2 {
		err := withGrantTenant(ctx, q, accountID, func(tx pgx.Tx, local *accountdb.Queries) error {
			a, err := local.LockGrantAccount(ctx, accountID)
			if errors.Is(err, pgx.ErrNoRows) {
				err = ErrGrantConflict
			}
			if err != nil {
				return fmt.Errorf("lock grant account: %w", err)
			}
			return fn(GrantTx{Tx: tx, Queries: local, Account: a})
		})
		if !errors.Is(err, errGrantOrdering) {
			return err
		}
	}
	return fmt.Errorf("%w: %w", ErrGrantConflict, errGrantOrdering)
}

// Reads that do not need the workspace lock still need a transaction-local
// setting, even on a connection that bypasses RLS.
func withGrantTenant(ctx context.Context, q *accountdb.Queries, accountID uuid.UUID, fn func(pgx.Tx, *accountdb.Queries) error) error {
	var pool *pgxpool.Pool
	if q != nil {
		pool, _ = q.DBTX().(*pgxpool.Pool)
	}
	if pool == nil {
		return errors.New("account: grant transaction requires a database pool")
	}
	return pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := postgres.SetTenant(ctx, tx, accountID.String()); err != nil {
			return err
		}
		local := accountdb.New(tx)
		if err := checkGrantTenant(ctx, local, accountID); err != nil {
			return err
		}
		return fn(tx, local)
	})
}

func checkGrantTenant(ctx context.Context, q *accountdb.Queries, accountID uuid.UUID) error {
	setting, err := q.CurrentGrantTenant(ctx)
	if err != nil {
		return fmt.Errorf("read grant tenant: %w", err)
	}
	if accountID == uuid.Nil || setting == nil || *setting != accountID.String() {
		return errors.New("account: missing or mismatched grant tenant")
	}
	return nil
}

func (g GrantTx) lockGrant(ctx context.Context, id uuid.UUID) (accountdb.MemberGrant, error) {
	return g.Queries.LockMemberGrant(ctx, accountdb.LockMemberGrantParams{AccountID: g.Account.ID, ID: id})
}

// Include displaced reservations. A numeric ID without a verified host
// widens the exclusion query only, never the evidence used for binding.
func (g GrantTx) conflicts(ctx context.Context, claim accountdb.ListGrantConflictsParams) ([]accountdb.GrantInventoryRow, error) {
	rows, err := g.Queries.ListGrantConflicts(ctx, claim)
	return slices.DeleteFunc(rows, func(r accountdb.GrantInventoryRow) bool {
		return r.AccountID != g.Account.ID
	}), err
}

func sameValue[T comparable](a, b *T) bool {
	return a == b || a != nil && b != nil && *a == *b
}

func (g GrantTx) matchesPolicy(want accountdb.LockGrantAccountRow) bool {
	a := g.Account
	return a.ID == want.ID && a.Provider == want.Provider && a.AccountKey == want.AccountKey &&
		a.Granularity == want.Granularity && a.AutoJoinRole != nil && sameValue(a.AutoJoinRole, want.AutoJoinRole)
}

// AdmissionConflicts excludes a displaced login's own reservations only
// for explicit login-only invitations on a known unsupported authority.
// Keep all reservations for auto-join and uncertain or verified profiles.
func AdmissionConflicts(rows []accountdb.GrantInventoryRow, login string, unsupported bool) []accountdb.GrantInventoryRow {
	if !unsupported {
		return rows
	}
	invited := make(map[uuid.UUID]bool)
	for _, row := range rows {
		if row.Origin == "invited" && !row.RevokedAt.Valid && row.ForgeUserID == nil && sameValue(row.MemberRef, &login) {
			invited[row.AccountID] = true
		}
	}
	return slices.DeleteFunc(rows, func(row accountdb.GrantInventoryRow) bool {
		return invited[row.AccountID] && sameValue(row.RetiredMemberRef, &login)
	})
}

// RecheckGrant locks by the resolved UUID, then rechecks the exact admission
// snapshot and any competing reservation before sign-in. claim is the same
// provider, login and profile evidence used in the resolver's conflict walk.
func (g GrantTx) RecheckGrant(ctx context.Context, want accountdb.GrantInventoryRow, claim accountdb.ListGrantConflictsParams, unsupported bool) (accountdb.MemberGrant, error) {
	m, err := g.lockGrant(ctx, want.ID)
	if err != nil {
		return accountdb.MemberGrant{}, fmt.Errorf("lock admitted grant: %w", err)
	}
	if !g.matchesSnapshot(m, want, claim) {
		return accountdb.MemberGrant{}, ErrGrantConflict
	}
	rows, err := g.conflicts(ctx, claim)
	if err != nil {
		return accountdb.MemberGrant{}, err
	}
	rows = AdmissionConflicts(rows, claim.MemberRef, unsupported)
	if len(rows) != 1 || rows[0].ID != m.ID {
		return accountdb.MemberGrant{}, ErrGrantConflict
	}
	return m, nil
}

func (g GrantTx) matchesSnapshot(m accountdb.MemberGrant, want accountdb.GrantInventoryRow, claim accountdb.ListGrantConflictsParams) bool {
	if m.AccountID != want.AccountID || m.Provider != want.Provider || g.Account.AccountKey != want.AccountKey ||
		m.GrantRevision != want.GrantRevision || m.Origin != want.Origin || !sameValue(m.Role, want.Role) ||
		m.RevokedAt.Valid || want.RevokedAt.Valid || !sameValue(m.MemberRef, want.MemberRef) ||
		!sameValue(m.ForgeHost, want.ForgeHost) || !sameValue(m.ForgeUserID, want.ForgeUserID) ||
		m.Provider != claim.Provider || !sameValue(m.MemberRef, &claim.MemberRef) {
		return false
	}
	if m.ForgeUserID != nil && (!sameValue(m.ForgeHost, claim.ForgeHost) || !sameValue(m.ForgeUserID, claim.ForgeUserID)) {
		return false
	}
	return m.Origin == "invited" || g.matchesPolicy(accountdb.LockGrantAccountRow{
		ID: want.AccountID, Provider: want.Provider, AccountKey: want.AccountKey,
		Granularity: want.Granularity, AutoJoinRole: want.AutoJoinRole,
	})
}

// AutoJoinGrant is for a first mint authorized by the resolver. A nil result
// without error excludes this workspace. The caller supplies a host only
// from verified proof, and must never request a mint on uncertain evidence.
func AutoJoinGrant(ctx context.Context, q *accountdb.Queries, policy accountdb.LockGrantAccountRow, claim accountdb.ListGrantConflictsParams) (*accountdb.GrantInventoryRow, error) {
	var result *accountdb.GrantInventoryRow
	err := WithGrantTransaction(ctx, q, policy.ID, func(g GrantTx) error {
		if !g.matchesPolicy(policy) || claim.Provider != policy.Provider {
			return nil
		}
		p := accountdb.InsertAutoJoinGrantParams{
			ID: uuid.New(), AccountID: policy.ID, Provider: policy.Provider, MemberRef: claim.MemberRef,
			AccountKey: policy.AccountKey, Granularity: policy.Granularity, AutoJoinRole: *policy.AutoJoinRole,
		}
		if claim.ForgeHost != nil && policy.Granularity != "enterprise" {
			p.ForgeHost, p.ForgeUserID = claim.ForgeHost, claim.ForgeUserID
		} else {
			// An unbound insert cannot hit the immutable unique constraint.
			rows, err := g.conflicts(ctx, claim)
			if err != nil {
				return err
			}
			for _, row := range rows {
				if row.ForgeUserID != nil {
					return nil
				}
			}
		}
		m, err := g.Queries.InsertAutoJoinGrant(ctx, p)
		if errors.Is(err, pgx.ErrNoRows) {
			m, err = g.autoJoinWinner(ctx, claim)
		}
		if err != nil {
			return err
		}
		if m.Origin == "auto_join" && !m.RevokedAt.Valid && sameValue(m.MemberRef, &p.MemberRef) &&
			sameValue(m.Role, &p.AutoJoinRole) && sameValue(m.ForgeHost, p.ForgeHost) && sameValue(m.ForgeUserID, p.ForgeUserID) {
			result = &accountdb.GrantInventoryRow{MemberGrant: m, AccountKey: g.Account.AccountKey,
				Granularity: g.Account.Granularity, AutoJoinRole: g.Account.AutoJoinRole}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (g GrantTx) autoJoinWinner(ctx context.Context, claim accountdb.ListGrantConflictsParams) (accountdb.MemberGrant, error) {
	rows, err := g.conflicts(ctx, claim)
	if err != nil {
		return accountdb.MemberGrant{}, err
	}
	switch len(rows) {
	case 0:
		return accountdb.MemberGrant{}, errors.New("account: auto-join insert missed without a conflicting grant")
	case 1:
		return g.lockGrant(ctx, rows[0].ID)
	default:
		// Separate rows occupy the login and reserve the holder.
		return accountdb.MemberGrant{}, nil
	}
}

// updateGrant takes the locked pre-change row as Expected. Avoid firing the
// timestamp trigger on a no-op. A revoked or retired row cannot confer admin
// and must remain removable even when a session has a future issued_at.
func (g GrantTx) updateGrant(ctx context.Context, p accountdb.UpdateMemberGrantParams) (accountdb.MemberGrant, error) {
	old := p.Expected
	if old.AccountID != g.Account.ID {
		return accountdb.MemberGrant{}, ErrGrantConflict
	}
	if sameValue(old.MemberRef, p.MemberRef) && old.Origin == p.Origin && sameValue(old.Role, p.Role) &&
		sameValue(old.ForgeHost, p.ForgeHost) && sameValue(old.ForgeUserID, p.ForgeUserID) && old.RevokedAt.Valid == p.Revoked {
		return old, nil
	}
	m, err := g.Queries.UpdateMemberGrant(ctx, p)
	if err != nil {
		return accountdb.MemberGrant{}, err
	}
	if !m.RevokedAt.Valid && m.Role != nil && *m.Role == RoleAdmin {
		if err := checkGrantTenant(ctx, g.Queries, m.AccountID); err != nil {
			return accountdb.MemberGrant{}, err
		}
		last, err := g.Queries.LatestGrantSessionIssue(ctx, accountdb.LatestGrantSessionIssueParams{AccountID: m.AccountID, AdmittedGrantID: m.ID})
		if err != nil {
			return accountdb.MemberGrant{}, err
		}
		// The update trigger uses transaction time, which can precede a
		// sign-in that finished while we were waiting for the account lock.
		if last.Valid && (last.InfinityModifier == pgtype.Infinity || !m.UpdatedAt.Time.After(last.Time)) {
			return accountdb.MemberGrant{}, errGrantOrdering
		}
	}
	return m, nil
}

// endGrantSessions uses the pre-change slot with its stored or independently
// confirmed holder. Enrollment ends only conflicting links. Removal also
// ends matching links and historical unlinked sessions across login changes.
// The caller must propagate any error to roll back the whole transaction.
func (g GrantTx) endGrantSessions(ctx context.Context, holder accountdb.MemberGrant, enrollmentOnly bool) (int, error) {
	if holder.MemberRef == nil || (holder.ForgeHost == nil) != (holder.ForgeUserID == nil) || enrollmentOnly && holder.ForgeHost == nil {
		return 0, ErrGrantConflict
	}
	if err := checkGrantTenant(ctx, g.Queries, holder.AccountID); err != nil {
		return 0, err
	}
	selected, err := g.Queries.LockGrantSessions(ctx, accountdb.LockGrantSessionsParams{
		AccountID: holder.AccountID, GrantID: holder.ID, Provider: holder.Provider, MemberRef: *holder.MemberRef,
		ForgeHost: holder.ForgeHost, ForgeUserID: holder.ForgeUserID, EnrollmentOnly: enrollmentOnly,
	})
	if err != nil {
		return 0, err
	}
	targets := accountdb.GrantSessionIDs{AccountID: holder.AccountID, IDs: selected}
	ended, err := g.Queries.RevokeGrantSessions(ctx, targets)
	if err != nil {
		return 0, err
	}
	read, err := g.Queries.ReadGrantSessions(ctx, targets)
	if err != nil {
		return 0, err
	}
	return verifyGrantSweep(selected, ended, read)
}

func verifyGrantSweep(selected, ended []uuid.UUID, read []accountdb.ReadGrantSessionsRow) (int, error) {
	// Both SELECTs order by UUID. UPDATE RETURNING has no order guarantee.
	slices.SortFunc(ended, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	if !slices.Equal(selected, ended) || len(read) != len(selected) {
		return 0, errors.New("account: incomplete grant session sweep")
	}
	for i, row := range read {
		if row.ID != selected[i] || !row.RevokedAt.Valid {
			return 0, errors.New("account: grant session revocation not persisted")
		}
	}
	return len(ended), nil
}
