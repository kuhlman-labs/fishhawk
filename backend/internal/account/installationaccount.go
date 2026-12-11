package account

import (
	"context"
	"errors"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
)

// InstallationAccountQueries is the query surface InstallationAccounts needs.
// *accountdb.Queries (accountdb.New(pool)) satisfies it; tests inject a fake.
type InstallationAccountQueries interface {
	GetInstallationByRef(ctx context.Context, arg accountdb.GetInstallationByRefParams) (accountdb.Installation, error)
}

var _ InstallationAccountQueries = (*accountdb.Queries)(nil)

// InstallationAccounts maps a GitHub App installation id to the workspace
// account that registered it in the installations table (ADR-057 / #1828).
// It is the production backing of the narrow lookup seam the webhook
// dispatcher and the server's captain repository-partition resolver consume
// (webhook.InstallationAccountLookup, #6207 / Captain ruling D89): its method
// set matches that interface structurally, so this package does not import
// webhook.
type InstallationAccounts struct {
	q InstallationAccountQueries
}

// NewInstallationAccounts wraps the installation queries (accountdb.New(pool))
// into an InstallationAccounts. A nil query surface is tolerated: every
// lookup then reports "" (unregistered), mirroring NewGitLabProjectResolver's
// no-database posture.
func NewInstallationAccounts(q InstallationAccountQueries) *InstallationAccounts {
	return &InstallationAccounts{q: q}
}

// AccountIDForInstallation returns the account UUID string owning the github
// installation registered under installation_ref = the decimal installation
// id, or "" with a nil error when no row registers it (pgx.ErrNoRows), when
// the receiver or its query surface is nil, or when installationID is not a
// positive id (no query is made). Any other query error is propagated, so a
// caller can fail closed on a transient database fault instead of treating
// the installation as unregistered.
func (a *InstallationAccounts) AccountIDForInstallation(ctx context.Context, installationID int64) (string, error) {
	if a == nil || a.q == nil || installationID <= 0 {
		return "", nil
	}
	row, err := a.q.GetInstallationByRef(ctx, accountdb.GetInstallationByRefParams{
		Provider:        "github",
		InstallationRef: strconv.FormatInt(installationID, 10),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return accountIDString(row), nil
}

// accountIDString renders an installation row's account_id, collapsing the
// zero UUID (a row the column's NOT NULL constraint never produces, but a
// hand-built fake can) to "" so it reads as unregistered, never as a nil
// account.
func accountIDString(row accountdb.Installation) string {
	if row.AccountID == uuid.Nil {
		return ""
	}
	return row.AccountID.String()
}
