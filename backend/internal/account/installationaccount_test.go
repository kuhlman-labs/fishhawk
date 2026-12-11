package account

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

// fakeInstallationAccountQueries serves rows keyed by (provider, ref) with
// real lookup semantics (an unseeded key is pgx.ErrNoRows), records every
// params it was queried with, and can be programmed to fail.
type fakeInstallationAccountQueries struct {
	rows map[accountdb.GetInstallationByRefParams]accountdb.Installation
	err  error
	got  []accountdb.GetInstallationByRefParams
}

func (f *fakeInstallationAccountQueries) GetInstallationByRef(_ context.Context, arg accountdb.GetInstallationByRefParams) (accountdb.Installation, error) {
	f.got = append(f.got, arg)
	if f.err != nil {
		return accountdb.Installation{}, f.err
	}
	row, ok := f.rows[arg]
	if !ok {
		return accountdb.Installation{}, pgx.ErrNoRows
	}
	return row, nil
}

func githubRef(ref string) accountdb.GetInstallationByRefParams {
	return accountdb.GetInstallationByRefParams{Provider: "github", InstallationRef: ref}
}

func TestInstallationAccounts_HitReturnsAccountID(t *testing.T) {
	acct := uuid.New()
	f := &fakeInstallationAccountQueries{rows: map[accountdb.GetInstallationByRefParams]accountdb.Installation{
		githubRef("4242"): {ID: uuid.New(), AccountID: acct, Provider: "github", InstallationRef: "4242"},
	}}
	got, err := NewInstallationAccounts(f).AccountIDForInstallation(context.Background(), 4242)
	if err != nil {
		t.Fatalf("AccountIDForInstallation: %v", err)
	}
	if got != acct.String() {
		t.Errorf("account = %q, want %q", got, acct)
	}
}

// The lookup is pinned to provider "github" and the DECIMAL installation id:
// a gitlab row sharing the ref string, or a differently formatted ref, must
// never be what is asked for.
func TestInstallationAccounts_QueriesGitHubProviderAndDecimalRef(t *testing.T) {
	f := &fakeInstallationAccountQueries{}
	if _, err := NewInstallationAccounts(f).AccountIDForInstallation(context.Background(), 9007199254740993); err != nil {
		t.Fatalf("AccountIDForInstallation: %v", err)
	}
	want := []accountdb.GetInstallationByRefParams{githubRef("9007199254740993")}
	if len(f.got) != 1 || f.got[0] != want[0] {
		t.Errorf("queried %+v, want exactly %+v", f.got, want)
	}
}

// pgx.ErrNoRows is "not registered" — "" with a nil error, the untenanted
// answer — not a failure.
func TestInstallationAccounts_MissIsUnregistered(t *testing.T) {
	f := &fakeInstallationAccountQueries{}
	got, err := NewInstallationAccounts(f).AccountIDForInstallation(context.Background(), 7)
	if err != nil || got != "" {
		t.Errorf("miss = (%q, %v), want (\"\", nil)", got, err)
	}
	if len(f.got) != 1 {
		t.Errorf("calls = %d, want 1", len(f.got))
	}
}

// Any other query error propagates so the caller can fail closed instead of
// reading a transient fault as "unregistered". Counterfactual vehicle for the
// errors.Is(err, pgx.ErrNoRows) narrowing.
func TestInstallationAccounts_QueryErrorPropagates(t *testing.T) {
	boom := errors.New("connection reset")
	f := &fakeInstallationAccountQueries{err: boom}
	got, err := NewInstallationAccounts(f).AccountIDForInstallation(context.Background(), 7)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the query error propagated", err)
	}
	if got != "" {
		t.Errorf("account = %q alongside an error, want \"\"", got)
	}
}

func TestInstallationAccounts_NilReceiverOrQueries(t *testing.T) {
	var nilA *InstallationAccounts
	if got, err := nilA.AccountIDForInstallation(context.Background(), 7); got != "" || err != nil {
		t.Errorf("nil receiver = (%q, %v), want (\"\", nil)", got, err)
	}
	if got, err := NewInstallationAccounts(nil).AccountIDForInstallation(context.Background(), 7); got != "" || err != nil {
		t.Errorf("nil queries = (%q, %v), want (\"\", nil)", got, err)
	}
}

// A non-positive id is never a real GitHub App installation: no query is made
// even when a row is (wrongly) registered under that ref.
func TestInstallationAccounts_NonPositiveIDNoQuery(t *testing.T) {
	acct := uuid.New()
	f := &fakeInstallationAccountQueries{rows: map[accountdb.GetInstallationByRefParams]accountdb.Installation{
		githubRef("0"):  {AccountID: acct, Provider: "github", InstallationRef: "0"},
		githubRef("-1"): {AccountID: acct, Provider: "github", InstallationRef: "-1"},
	}}
	a := NewInstallationAccounts(f)
	for _, id := range []int64{0, -1} {
		if got, err := a.AccountIDForInstallation(context.Background(), id); got != "" || err != nil {
			t.Errorf("id %d = (%q, %v), want (\"\", nil)", id, got, err)
		}
	}
	if len(f.got) != 0 {
		t.Errorf("queried %+v for non-positive ids, want no query", f.got)
	}
}

// A row carrying the zero UUID reads as unregistered (""), never as the nil
// UUID string an account parse would accept.
func TestInstallationAccounts_ZeroAccountUUIDIsUnregistered(t *testing.T) {
	f := &fakeInstallationAccountQueries{rows: map[accountdb.GetInstallationByRefParams]accountdb.Installation{
		githubRef("7"): {Provider: "github", InstallationRef: "7"},
	}}
	if got, err := NewInstallationAccounts(f).AccountIDForInstallation(context.Background(), 7); got != "" || err != nil {
		t.Errorf("zero-UUID row = (%q, %v), want (\"\", nil)", got, err)
	}
}

// TestInstallationAccounts_Postgres drives the lookup against the real
// installations table: a registered github installation resolves to its
// account, an unregistered id is "", and a GITLAB row whose ref happens to
// equal the decimal id is never returned (the provider filter).
func TestInstallationAccounts_Postgres(t *testing.T) {
	pool := pgtest.NewPool(t)
	q := accountdb.New(pool)
	ctx := context.Background()

	gh, err := CreateAccount(ctx, q, CreateAccountRequest{Provider: "github", AccountKey: "acme"})
	if err != nil {
		t.Fatalf("create github account: %v", err)
	}
	if _, err := RegisterInstallation(ctx, q, RegisterInstallationRequest{
		Provider: "github", AccountKey: "acme", InstallationRef: "4242",
	}); err != nil {
		t.Fatalf("register github installation: %v", err)
	}
	if _, err := CreateAccount(ctx, q, CreateAccountRequest{Provider: "gitlab", AccountKey: "other"}); err != nil {
		t.Fatalf("create gitlab account: %v", err)
	}
	// Written directly: the registry refuses a bare-int gitlab ref.
	if _, err := pool.Exec(ctx,
		`INSERT INTO installations (id, account_id, provider, installation_ref, project_path)
		 SELECT $1, id, 'gitlab', '5151', 'other/p' FROM accounts WHERE provider = 'gitlab' AND account_key = 'other'`,
		uuid.New()); err != nil {
		t.Fatalf("insert gitlab row: %v", err)
	}

	a := NewInstallationAccounts(q)
	got, err := a.AccountIDForInstallation(ctx, 4242)
	if err != nil {
		t.Fatalf("AccountIDForInstallation(4242): %v", err)
	}
	if got != gh.ID.String() {
		t.Errorf("4242 → %q, want the registering account %q", got, gh.ID)
	}
	if got, err := a.AccountIDForInstallation(ctx, 9999); got != "" || err != nil {
		t.Errorf("unregistered 9999 = (%q, %v), want (\"\", nil)", got, err)
	}
	if got, err := a.AccountIDForInstallation(ctx, 5151); got != "" || err != nil {
		t.Errorf("gitlab ref 5151 = (%q, %v), want (\"\", nil): the lookup is github-only", got, err)
	}
}
