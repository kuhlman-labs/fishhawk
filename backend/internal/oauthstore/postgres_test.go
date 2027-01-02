package oauthstore_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthas"
	"github.com/kuhlman-labs/fishhawk/backend/internal/oauthstore"
	oauthstoredb "github.com/kuhlman-labs/fishhawk/backend/internal/oauthstore/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

const (
	testClientID    = "https://client.example.com/oauth/client"
	testAltClientID = "https://other.example.com/oauth/client"
	testSubject     = "github:octocat"
	testAudience    = "https://app.fishhawk.dev/mcp"
)

// newRepo returns the Repository AND the raw pool. Several assertions must read
// COMMITTED state back over raw SQL on a connection OUTSIDE the repository's
// own transaction — that is the whole point of the reuse-revocation proof.
func newRepo(t *testing.T) (oauthstore.Repository, *pgxpool.Pool) {
	t.Helper()
	pool := pgtest.NewPool(t)
	return oauthstore.NewPostgresRepository(pool), pool
}

func newCode(t *testing.T, repo oauthstore.Repository, expiresAt time.Time) *oauthstore.AuthorizationCode {
	t.Helper()
	return newCodeFor(t, repo, testClientID, expiresAt)
}

func newCodeFor(t *testing.T, repo oauthstore.Repository, clientID string, expiresAt time.Time) *oauthstore.AuthorizationCode {
	t.Helper()
	return newCodeSpec(t, repo, codeSpec(clientID, expiresAt))
}

// codeSpec is the default authorization-code input. A test that needs a grant
// with DISTINCTIVE authority mutates this and creates the code from it: since
// redemption derives every authority field from the code row, the code is now
// the only place that authority can be set.
func codeSpec(clientID string, expiresAt time.Time) oauthstore.NewAuthorizationCode {
	return oauthstore.NewAuthorizationCode{
		ClientID:            clientID,
		RedirectURI:         "http://127.0.0.1:8765/callback",
		CodeChallenge:       oauthas.DeriveS256Challenge("verifier-verifier-verifier-verifier"),
		CodeChallengeMethod: oauthas.CodeChallengeMethodS256,
		Scopes:              []string{"runs:read"},
		Resource:            testAudience,
		Subject:             testSubject,
		Provider:            "github",
		ExpiresAt:           expiresAt,
	}
}

func newCodeSpec(t *testing.T, repo oauthstore.Repository, in oauthstore.NewAuthorizationCode) *oauthstore.AuthorizationCode {
	t.Helper()
	code, err := repo.CreateAuthorizationCode(context.Background(), nil, in)
	if err != nil {
		t.Fatalf("CreateAuthorizationCode: %v", err)
	}
	return code
}

// redeemReq is the WHOLE of a redemption caller's input. Like rotateReq it
// carries no authority field, because RedemptionRequest cannot express one —
// see TestRedeemAuthorizationCode_AuthorityIsDerivedNotCallerSupplied.
func redeemReq() oauthstore.RedemptionRequest {
	now := time.Now().UTC()
	return oauthstore.RedemptionRequest{
		AccessTokenExpiry:  now.Add(time.Hour),
		RefreshTokenExpiry: now.Add(24 * time.Hour),
	}
}

// rotateReq is the WHOLE of a rotation caller's input. It carries no authority
// field because RotationRequest cannot express one — see
// TestRotateRefreshToken_AuthorityIsDerivedNotCallerSupplied.
func rotateReq() oauthstore.RotationRequest {
	now := time.Now().UTC()
	return oauthstore.RotationRequest{
		AccessTokenExpiry:  now.Add(time.Hour),
		RefreshTokenExpiry: now.Add(24 * time.Hour),
	}
}

func hexSHA256(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func scanString(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) string {
	t.Helper()
	var out string
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&out); err != nil {
		t.Fatalf("query %q: %v", sql, err)
	}
	return out
}

func scanTimestamp(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) pgtype.Timestamptz {
	t.Helper()
	var out pgtype.Timestamptz
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&out); err != nil {
		t.Fatalf("query %q: %v", sql, err)
	}
	return out
}

func scanInt(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var out int
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&out); err != nil {
		t.Fatalf("query %q: %v", sql, err)
	}
	return out
}

// authority is the six columns a minted pair must inherit from the row the store
// derived it from — the consumed authorization code at redemption, the presented
// refresh token at rotation.
type authority struct {
	Subject   string
	ClientID  string
	Audience  string
	Scopes    []string
	Provider  string
	AccountID string
}

// assertGrantAuthority reads all six authority columns of BOTH rows of a grant
// back over RAW SQL and compares them to want. source names the row the values
// were supposed to be derived FROM, so a failure says which derivation broke.
//
// Reading the database rather than the returned structs is load-bearing: the
// returned structs are the repository's own mappers, and the claim is about what
// was PERSISTED.
func assertGrantAuthority(t *testing.T, pool *pgxpool.Pool, grant *oauthstore.IssuedGrant, source string, want authority) {
	t.Helper()
	for _, tc := range []struct {
		name  string
		table string
		id    uuid.UUID
	}{
		{"access", "oauth_access_tokens", grant.Access.ID},
		{"refresh", "oauth_refresh_tokens", grant.Refresh.ID},
	} {
		var subject, clientID, audience, provider string
		var scopes []string
		// account_id is nullable, and a NULL is exactly what dropping the
		// derivation would write — so it is scanned as a pointer and reported as a
		// failed assertion rather than a scan error.
		var acctPtr *string
		if err := pool.QueryRow(context.Background(),
			`SELECT subject, client_id, audience, scopes, provider, account_id::text FROM `+tc.table+` WHERE id = $1`,
			tc.id).Scan(&subject, &clientID, &audience, &scopes, &provider, &acctPtr); err != nil {
			t.Fatalf("read %s row: %v", tc.name, err)
		}
		acct := "NULL"
		if acctPtr != nil {
			acct = *acctPtr
		}
		if subject != want.Subject {
			t.Errorf("%s subject = %q, want %s's %q", tc.name, subject, source, want.Subject)
		}
		if clientID != want.ClientID {
			t.Errorf("%s client_id = %q, want %s's %q", tc.name, clientID, source, want.ClientID)
		}
		if audience != want.Audience {
			t.Errorf("%s audience = %q, want %s's %q", tc.name, audience, source, want.Audience)
		}
		if !reflect.DeepEqual(scopes, want.Scopes) {
			t.Errorf("%s scopes = %v, want %s's %v — a mint must never widen or replace the granted scope set",
				tc.name, scopes, source, want.Scopes)
		}
		if provider != want.Provider {
			t.Errorf("%s provider = %q, want %s's %q (never the column default)", tc.name, provider, source, want.Provider)
		}
		if acct != want.AccountID {
			t.Errorf("%s account_id = %q, want %s's tenant %q", tc.name, acct, source, want.AccountID)
		}
	}
}

// ---------------------------------------------------------------------------
// Done-means: credentials hashed at rest, plaintext only at mint
// ---------------------------------------------------------------------------

// TestCredentials_HashedAtRest reads the stored digests back over RAW SQL
// against the migrated schema: the persisted value must neither equal nor
// CONTAIN the plaintext, and must equal a hex sha256 computed independently in
// this test from crypto/sha256 rather than restated from the implementation.
func TestCredentials_HashedAtRest(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)

	code := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	storedCode := scanString(t, pool, `SELECT code_hash FROM oauth_authorization_codes WHERE id = $1`, code.ID)
	if storedCode == code.PlainText || strings.Contains(storedCode, code.PlainText) {
		t.Fatalf("code_hash %q leaks the plaintext", storedCode)
	}
	if want := hexSHA256(code.PlainText); storedCode != want {
		t.Errorf("code_hash = %q, want %q", storedCode, want)
	}

	grant, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode: %v", err)
	}

	storedAccess := scanString(t, pool, `SELECT token_hash FROM oauth_access_tokens WHERE id = $1`, grant.Access.ID)
	if storedAccess == grant.Access.PlainText || strings.Contains(storedAccess, grant.Access.PlainText) {
		t.Fatalf("access token_hash %q leaks the plaintext", storedAccess)
	}
	if want := hexSHA256(grant.Access.PlainText); storedAccess != want {
		t.Errorf("access token_hash = %q, want %q", storedAccess, want)
	}

	storedRefresh := scanString(t, pool, `SELECT token_hash FROM oauth_refresh_tokens WHERE id = $1`, grant.Refresh.ID)
	if storedRefresh == grant.Refresh.PlainText || strings.Contains(storedRefresh, grant.Refresh.PlainText) {
		t.Fatalf("refresh token_hash %q leaks the plaintext", storedRefresh)
	}
	if want := hexSHA256(grant.Refresh.PlainText); storedRefresh != want {
		t.Errorf("refresh token_hash = %q, want %q", storedRefresh, want)
	}
}

// TestCredentials_PlaintextReturnedOnlyAtMint establishes the acceptance claim
// the digest assertions alone do NOT: the mint paths return a non-empty
// PlainText, and EVERY read path this Repository exposes returns it EMPTY. An
// implementation that memoised a plaintext or re-emitted it on a read fails.
//
// Coverage is EXHAUSTIVE over the interface, not illustrative: every exported
// method that can return a credential struct is asserted here. The mint paths
// (CreateAuthorizationCode, RedeemAuthorizationCode, RotateRefreshToken) return
// a non-empty PlainText; the five non-mint paths that return one —
// LookupAuthorizationCode, the code carried on RedeemAuthorizationCode's grant,
// AuthenticateAccessToken, RevokeAccessToken and RevokeRefreshToken — return it
// EMPTY. RevokeRefreshToken is the only public path that hands back a PERSISTED
// refresh-token row, so omitting it would leave the refresh class asserted on
// mint output alone. (GetClient/UpsertClient return a *Client, which carries no
// PlainText field at all; GetRefreshTokenByHash lives only in the generated
// layer, as an implementation detail of RotateRefreshToken.)
func TestCredentials_PlaintextReturnedOnlyAtMint(t *testing.T) {
	ctx := context.Background()
	repo, _ := newRepo(t)

	// Mint path 1: CreateAuthorizationCode.
	code := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	if code.PlainText == "" {
		t.Fatal("CreateAuthorizationCode returned an empty PlainText, want the minted code")
	}

	// Read path 1: LookupAuthorizationCode.
	looked, err := repo.LookupAuthorizationCode(ctx, code.PlainText)
	if err != nil {
		t.Fatalf("LookupAuthorizationCode: %v", err)
	}
	if looked.PlainText != "" {
		t.Errorf("LookupAuthorizationCode PlainText = %q, want empty", looked.PlainText)
	}

	// Mint path 2: RedeemAuthorizationCode mints the pair...
	grant, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode: %v", err)
	}
	if grant.Access.PlainText == "" || grant.Refresh.PlainText == "" {
		t.Fatal("RedeemAuthorizationCode returned an empty token PlainText, want both minted")
	}
	// ...but the code it CONSUMED is a read, not a mint.
	if grant.Code == nil || grant.Code.PlainText != "" {
		t.Errorf("redeemed grant.Code PlainText = %q, want empty", grant.Code.PlainText)
	}

	// Read path 2: AuthenticateAccessToken.
	authed, err := repo.AuthenticateAccessToken(ctx, grant.Access.PlainText)
	if err != nil {
		t.Fatalf("AuthenticateAccessToken: %v", err)
	}
	if authed.PlainText != "" {
		t.Errorf("AuthenticateAccessToken PlainText = %q, want empty", authed.PlainText)
	}

	// Mint path 3: rotation mints a fresh pair and carries no code plaintext.
	rotated, err := repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, nil, rotateReq())
	if err != nil {
		t.Fatalf("RotateRefreshToken: %v", err)
	}
	if rotated.Access.PlainText == "" || rotated.Refresh.PlainText == "" {
		t.Fatal("RotateRefreshToken returned an empty token PlainText, want both minted")
	}
	if rotated.Refresh.PlainText == grant.Refresh.PlainText {
		t.Error("rotation re-emitted the PRESENTED refresh token's plaintext, want a fresh successor")
	}
	if rotated.Code != nil {
		t.Errorf("rotation grant.Code = %+v, want nil (rotation does not re-read the code)", rotated.Code)
	}

	// Read path 3: the successor access token authenticates with no plaintext.
	authed2, err := repo.AuthenticateAccessToken(ctx, rotated.Access.PlainText)
	if err != nil {
		t.Fatalf("AuthenticateAccessToken (successor): %v", err)
	}
	if authed2.PlainText != "" {
		t.Errorf("successor AuthenticateAccessToken PlainText = %q, want empty", authed2.PlainText)
	}

	// Read path 4: RevokeRefreshToken — the ONLY public path that returns a
	// PERSISTED refresh-token row. Without this the refresh class would be
	// asserted on mint output alone, which is exactly what the invariant is
	// about: the row that came BACK OUT of the database must not carry a
	// plaintext.
	revokedRefresh, err := repo.RevokeRefreshToken(ctx, rotated.Refresh.ID)
	if err != nil {
		t.Fatalf("RevokeRefreshToken: %v", err)
	}
	if revokedRefresh.PlainText != "" {
		t.Errorf("RevokeRefreshToken PlainText = %q, want empty", revokedRefresh.PlainText)
	}
	// And it really is the row we minted, not some empty struct that would make
	// the assertion above pass vacuously.
	if revokedRefresh.ID != rotated.Refresh.ID || revokedRefresh.RevokedAt == nil {
		t.Errorf("RevokeRefreshToken returned %+v, want the persisted successor row with revoked_at set", revokedRefresh)
	}

	// Read path 5: RevokeAccessToken, the same for the access class.
	revokedAccess, err := repo.RevokeAccessToken(ctx, rotated.Access.ID)
	if err != nil {
		t.Fatalf("RevokeAccessToken: %v", err)
	}
	if revokedAccess.PlainText != "" {
		t.Errorf("RevokeAccessToken PlainText = %q, want empty", revokedAccess.PlainText)
	}
	if revokedAccess.ID != rotated.Access.ID || revokedAccess.RevokedAt == nil {
		t.Errorf("RevokeAccessToken returned %+v, want the persisted successor row with revoked_at set", revokedAccess)
	}
}

// ---------------------------------------------------------------------------
// Verify-before-consume + single use
// ---------------------------------------------------------------------------

// TestRedeemAuthorizationCode_VerifyRejectionRollsBack is the CROSS-BOUNDARY
// seam proof: it spans the migration DDL, the sqlc-typed layer and the
// repository. A failing verify must return that error UNCHANGED, leave
// consumed_at NULL and mint zero tokens — and the legitimate client's later
// redemption must still succeed. A per-layer unit on either side would pass
// while the transaction boundary leaked.
func TestRedeemAuthorizationCode_VerifyRejectionRollsBack(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	code := newCode(t, repo, time.Now().UTC().Add(time.Minute))

	sentinel := errors.New("pkce mismatch")
	_, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, func(pgx.Tx, *oauthstore.AuthorizationCode) error {
		return sentinel
	}, redeemReq())
	if !errors.Is(err, sentinel) {
		t.Fatalf("RedeemAuthorizationCode error = %v, want the verify error unchanged", err)
	}

	consumed := scanTimestamp(t, pool, `SELECT consumed_at FROM oauth_authorization_codes WHERE id = $1`, code.ID)
	if consumed.Valid {
		t.Errorf("consumed_at = %v after a rejected verify, want NULL (the grant must not be burned)", consumed.Time)
	}
	if n := scanInt(t, pool, `SELECT count(*) FROM oauth_access_tokens WHERE authorization_code_id = $1`, code.ID); n != 0 {
		t.Errorf("minted %d access tokens on a rejected verify, want 0", n)
	}

	// The concrete proof: an intercepted code plus a wrong verifier does not
	// burn the legitimate client's code.
	grant, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, func(pgx.Tx, *oauthstore.AuthorizationCode) error {
		return nil
	}, redeemReq())
	if err != nil {
		t.Fatalf("second RedeemAuthorizationCode after a rejected verify: %v", err)
	}
	if grant.Access == nil || grant.Refresh == nil {
		t.Fatal("second redemption returned an incomplete grant")
	}
}

// TestRedeemAuthorizationCode_VerifySeesTheLoadedRow proves verify is handed
// the persisted row (not a stub), which is what makes the caller-side
// client-binding / PKCE / redirect checks in #2391 possible at all.
//
// #2433 approval condition 6: this exercises the CALLER-SUPPLIED verify seam,
// NOT a repository-level control. RedeemAuthorizationCode takes no client_id
// and enforces no client binding itself — the binding below is the test's own
// verify callback standing in for #2391's token endpoint. Do not read this as a
// database-enforced binding.
func TestRedeemAuthorizationCode_VerifySeesTheLoadedRow(t *testing.T) {
	ctx := context.Background()
	repo, _ := newRepo(t)
	code := newCode(t, repo, time.Now().UTC().Add(time.Minute))

	var seen *oauthstore.AuthorizationCode
	bindTo := func(clientID string) func(pgx.Tx, *oauthstore.AuthorizationCode) error {
		return func(_ pgx.Tx, c *oauthstore.AuthorizationCode) error {
			seen = c
			if c.ClientID != clientID {
				return &oauthas.Error{Code: oauthas.ErrCodeInvalidGrant, Description: "client_id mismatch"}
			}
			return nil
		}
	}

	// A code issued to testClientID, presented under a DIFFERENT client, is
	// refused — by the caller's verifier.
	if _, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, bindTo(testAltClientID), redeemReq()); !errors.Is(err, &oauthas.Error{Code: oauthas.ErrCodeInvalidGrant}) {
		t.Fatalf("redemption under a mismatched client_id = %v, want an invalid_grant *oauthas.Error", err)
	}
	if seen == nil {
		t.Fatal("verify was never invoked on a live code")
	}
	if seen.ClientID != testClientID {
		t.Errorf("verify saw client_id %q, want the persisted %q", seen.ClientID, testClientID)
	}
	if seen.CodeChallengeMethod != oauthas.CodeChallengeMethodS256 {
		t.Errorf("verify saw code_challenge_method %q, want S256", seen.CodeChallengeMethod)
	}
	if seen.Subject != testSubject || seen.Resource != testAudience {
		t.Errorf("verify saw subject/resource %q/%q, want %q/%q", seen.Subject, seen.Resource, testSubject, testAudience)
	}
	if seen.PlainText != "" {
		t.Errorf("verify saw PlainText %q, want empty", seen.PlainText)
	}

	// The matching client still redeems.
	if _, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, bindTo(testClientID), redeemReq()); err != nil {
		t.Fatalf("redemption under the matching client_id: %v", err)
	}
}

// TestRedeemAuthorizationCode_ExpiredSkipsVerify pins the TTL branch AND its
// ordering: an expired code is refused with ErrExpired and the verify callback
// is NEVER invoked (an implementation that verified before checking expiry
// fails the counter assertion).
func TestRedeemAuthorizationCode_ExpiredSkipsVerify(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	code := newCode(t, repo, time.Now().UTC().Add(-time.Minute))

	calls := 0
	_, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, func(pgx.Tx, *oauthstore.AuthorizationCode) error {
		calls++
		return nil
	}, redeemReq())
	if !errors.Is(err, oauthstore.ErrExpired) {
		t.Fatalf("RedeemAuthorizationCode on an expired code = %v, want ErrExpired", err)
	}
	if calls != 0 {
		t.Errorf("verify invoked %d times on an expired code, want 0", calls)
	}
	consumed := scanTimestamp(t, pool, `SELECT consumed_at FROM oauth_authorization_codes WHERE id = $1`, code.ID)
	if consumed.Valid {
		t.Error("an expired redemption stamped consumed_at, want NULL")
	}
}

// TestRedeemAuthorizationCode_ConsumedCodeSkipsVerify pins the POST-LOCK
// consumed check where IT is individually observable — via the verify-call
// counter. MANDATED COUNTERFACTUAL (b): deleting that check in
// RedeemAuthorizationCode makes verify run against a dead code and this
// assertion fails. The redundant conditional UPDATE predicate would still
// refuse the redemption, so error identity alone would NOT catch it; the
// counter is the seam that can.
func TestRedeemAuthorizationCode_ConsumedCodeSkipsVerify(t *testing.T) {
	ctx := context.Background()
	repo, _ := newRepo(t)
	code := newCode(t, repo, time.Now().UTC().Add(time.Minute))

	if _, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, redeemReq()); err != nil {
		t.Fatalf("first RedeemAuthorizationCode: %v", err)
	}

	calls := 0
	_, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, func(pgx.Tx, *oauthstore.AuthorizationCode) error {
		calls++
		return nil
	}, redeemReq())
	if !errors.Is(err, oauthstore.ErrCodeConsumed) {
		t.Fatalf("replayed RedeemAuthorizationCode = %v, want ErrCodeConsumed", err)
	}
	if calls != 0 {
		t.Errorf("verify invoked %d times on an already-consumed code, want 0", calls)
	}
}

// TestConsumeAuthorizationCode_PredicateRejectsConsumedRow pins the
// LOAD-BEARING single-use control DIRECTLY at the query level. It issues the
// ConsumeAuthorizationCode UPDATE against an already-consumed row on a PLAIN
// pool connection — no row lock, no repository-level check in front of it — so
// the `AND consumed_at IS NULL` predicate is the only thing that can refuse it.
//
// MANDATED COUNTERFACTUAL (a): delete that predicate from queries.sql and this
// test fails, because the UPDATE then succeeds and returns a row.
func TestConsumeAuthorizationCode_PredicateRejectsConsumedRow(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	code := newCode(t, repo, time.Now().UTC().Add(time.Minute))

	q := oauthstoredb.New(pool)
	first, err := q.ConsumeAuthorizationCode(ctx, oauthstoredb.ConsumeAuthorizationCodeParams{
		ID:         code.ID,
		ConsumedAt: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
	})
	if err != nil {
		t.Fatalf("first ConsumeAuthorizationCode: %v", err)
	}
	if !first.ConsumedAt.Valid {
		t.Fatal("first consume did not stamp consumed_at")
	}

	_, err = q.ConsumeAuthorizationCode(ctx, oauthstoredb.ConsumeAuthorizationCodeParams{
		ID:         code.ID,
		ConsumedAt: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
	})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("second ConsumeAuthorizationCode = %v, want pgx.ErrNoRows (zero rows affected)", err)
	}

	// And the original stamp is untouched — the rejected UPDATE wrote nothing.
	after := scanTimestamp(t, pool, `SELECT consumed_at FROM oauth_authorization_codes WHERE id = $1`, code.ID)
	if !after.Valid || !after.Time.Equal(first.ConsumedAt.Time) {
		t.Errorf("consumed_at = %v after the rejected UPDATE, want the original %v", after, first.ConsumedAt.Time)
	}
}

// TestRedeemAuthorizationCode_ConcurrentSingleUse proves the CONJUNCTION of the
// two single-use controls under real contention: N goroutines redeem the SAME
// code, exactly one wins, every loser gets ErrCodeConsumed specifically, and
// exactly one access-token row exists for that code.
//
// THIS TEST IS NOT A COUNTERFACTUAL VEHICLE for either control, and it cannot
// be made into one. The post-lock consumed check and the conditional UPDATE
// predicate are DELIBERATELY REDUNDANT: deleting either alone leaves the other
// rejecting every loser, so this test stays green. Mandating a red here would
// mandate an unattainable result. The individual controls are pinned where each
// IS individually observable — the predicate by
// TestConsumeAuthorizationCode_PredicateRejectsConsumedRow (counterfactual a),
// the post-lock check by TestRedeemAuthorizationCode_ConsumedCodeSkipsVerify
// (counterfactual b).
func TestRedeemAuthorizationCode_ConcurrentSingleUse(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	code := newCode(t, repo, time.Now().UTC().Add(time.Minute))

	const racers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	grants := make([]*oauthstore.IssuedGrant, racers)
	errs := make([]error, racers)

	for i := range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			grants[i], errs[i] = repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, redeemReq())
		}()
	}
	close(start)
	wg.Wait()

	winners, losers := 0, 0
	for i, err := range errs {
		switch {
		case err == nil:
			winners++
			if grants[i] == nil || grants[i].Access == nil {
				t.Errorf("racer %d won with an incomplete grant", i)
			}
		case errors.Is(err, oauthstore.ErrCodeConsumed):
			losers++
		default:
			t.Errorf("racer %d error = %v, want nil or ErrCodeConsumed (no other class)", i, err)
		}
	}
	if winners != 1 {
		t.Errorf("winners = %d, want exactly 1", winners)
	}
	if losers != racers-1 {
		t.Errorf("ErrCodeConsumed losers = %d, want %d", losers, racers-1)
	}
	if n := scanInt(t, pool, `SELECT count(*) FROM oauth_access_tokens WHERE authorization_code_id = $1`, code.ID); n != 1 {
		t.Errorf("access-token rows for the code = %d, want exactly 1", n)
	}
	if n := scanInt(t, pool, `SELECT count(*) FROM oauth_refresh_tokens WHERE authorization_code_id = $1`, code.ID); n != 1 {
		t.Errorf("refresh-token rows for the code = %d, want exactly 1", n)
	}
}

// ---------------------------------------------------------------------------
// Access-token authentication: revoked / expired / unknown stay DISTINCT
// ---------------------------------------------------------------------------

// TestAuthenticateAccessToken_RevokedExpiredUnknownAreDistinct asserts all
// three outcomes in ONE test with errors.Is on each sentinel, so an
// implementation that collapses any pair fails. This is reachable only because
// GetAccessTokenByHash is UNFILTERED on revoked_at and the repository
// classifies: re-adding `AND revoked_at IS NULL` would turn the revoked case
// into ErrNotFound and redden this test.
func TestAuthenticateAccessToken_RevokedExpiredUnknownAreDistinct(t *testing.T) {
	ctx := context.Background()
	repo, _ := newRepo(t)

	// Revoked.
	revokedCode := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	revokedGrant, err := repo.RedeemAuthorizationCode(ctx, revokedCode.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("redeem (revoked case): %v", err)
	}
	if _, err := repo.RevokeAccessToken(ctx, revokedGrant.Access.ID); err != nil {
		t.Fatalf("RevokeAccessToken: %v", err)
	}
	if _, err := repo.AuthenticateAccessToken(ctx, revokedGrant.Access.PlainText); !errors.Is(err, oauthstore.ErrRevoked) {
		t.Errorf("revoked token = %v, want ErrRevoked (NOT ErrNotFound — revocation is an observable state)", err)
	}

	// Expired.
	expiredCode := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	expiredMint := redeemReq()
	expiredMint.AccessTokenExpiry = time.Now().UTC().Add(-time.Minute)
	expiredGrant, err := repo.RedeemAuthorizationCode(ctx, expiredCode.PlainText, nil, expiredMint)
	if err != nil {
		t.Fatalf("redeem (expired case): %v", err)
	}
	if _, err := repo.AuthenticateAccessToken(ctx, expiredGrant.Access.PlainText); !errors.Is(err, oauthstore.ErrExpired) {
		t.Errorf("expired token = %v, want ErrExpired", err)
	}

	// Never issued.
	never, err := oauthstore.GeneratePlaintext(oauthstore.AccessTokenPrefix)
	if err != nil {
		t.Fatalf("GeneratePlaintext: %v", err)
	}
	if _, err := repo.AuthenticateAccessToken(ctx, never); !errors.Is(err, oauthstore.ErrNotFound) {
		t.Errorf("never-issued token = %v, want ErrNotFound", err)
	}
}

// TestAuthenticateAccessToken_MalformedNoRoundTrip pins the malformed branch:
// a plaintext without the access-token prefix is refused with
// ErrMalformedCredential. The pool is CLOSED first, so any database round-trip
// would surface as a connection error instead — which is the observable proof
// that the guard short-circuits before touching the database.
func TestAuthenticateAccessToken_MalformedNoRoundTrip(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	pool.Close()

	for _, plaintext := range []string{
		"not-a-fishhawk-token",
		oauthstore.RefreshTokenPrefix + "wrong-class-but-well-formed",
		oauthstore.AccessTokenPrefix,
	} {
		if _, err := repo.AuthenticateAccessToken(ctx, plaintext); !errors.Is(err, oauthstore.ErrMalformedCredential) {
			t.Errorf("AuthenticateAccessToken(%q) = %v, want ErrMalformedCredential with no round-trip", plaintext, err)
		}
	}
	// Same guard on the other credential-consuming entry points.
	if _, err := repo.LookupAuthorizationCode(ctx, "nope"); !errors.Is(err, oauthstore.ErrMalformedCredential) {
		t.Errorf("LookupAuthorizationCode = %v, want ErrMalformedCredential", err)
	}
	if _, err := repo.RedeemAuthorizationCode(ctx, "nope", nil, redeemReq()); !errors.Is(err, oauthstore.ErrMalformedCredential) {
		t.Errorf("RedeemAuthorizationCode = %v, want ErrMalformedCredential", err)
	}
	if _, err := repo.RotateRefreshToken(ctx, "nope", nil, rotateReq()); !errors.Is(err, oauthstore.ErrMalformedCredential) {
		t.Errorf("RotateRefreshToken = %v, want ErrMalformedCredential", err)
	}
}

// TestLookupAuthorizationCode_UnknownIsNotFound covers the read-only load's
// miss branch, and that the load never mutates the row it read.
func TestLookupAuthorizationCode_UnknownIsNotFound(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)

	never, err := oauthstore.GeneratePlaintext(oauthstore.CodePrefix)
	if err != nil {
		t.Fatalf("GeneratePlaintext: %v", err)
	}
	if _, err := repo.LookupAuthorizationCode(ctx, never); !errors.Is(err, oauthstore.ErrNotFound) {
		t.Errorf("LookupAuthorizationCode(unknown) = %v, want ErrNotFound", err)
	}

	// A live code loads WITHOUT being burned — the whole point of the split.
	code := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	if _, err := repo.LookupAuthorizationCode(ctx, code.PlainText); err != nil {
		t.Fatalf("LookupAuthorizationCode: %v", err)
	}
	if consumed := scanTimestamp(t, pool, `SELECT consumed_at FROM oauth_authorization_codes WHERE id = $1`, code.ID); consumed.Valid {
		t.Error("LookupAuthorizationCode stamped consumed_at, want a read-only load")
	}
	if _, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, redeemReq()); err != nil {
		t.Fatalf("redemption after a lookup: %v", err)
	}
}

// TestRedeemAuthorizationCode_UnknownIsNotFound covers the transactional
// path's miss branch, which is distinct from LookupAuthorizationCode's.
func TestRedeemAuthorizationCode_UnknownIsNotFound(t *testing.T) {
	ctx := context.Background()
	repo, _ := newRepo(t)

	never, err := oauthstore.GeneratePlaintext(oauthstore.CodePrefix)
	if err != nil {
		t.Fatalf("GeneratePlaintext: %v", err)
	}
	if _, err := repo.RedeemAuthorizationCode(ctx, never, nil, redeemReq()); !errors.Is(err, oauthstore.ErrNotFound) {
		t.Errorf("RedeemAuthorizationCode(unknown) = %v, want ErrNotFound", err)
	}
}

// ---------------------------------------------------------------------------
// Rotation, lineage and reuse
// ---------------------------------------------------------------------------

// TestRotateRefreshToken_RotatesAndChains pins the happy rotation: a successor
// pair is minted, the presented token has consumed_at AND replaced_by_id
// stamped, the successor access token authenticates, and the successor's
// authorization_code_id (read by raw SQL) equals the ORIGINATING code's id.
// That last assertion plus the NOT NULL column is what makes the lineage sweep
// in the reuse test reachable.
func TestRotateRefreshToken_RotatesAndChains(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	code := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	grant, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode: %v", err)
	}

	rotated, err := repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, nil, rotateReq())
	if err != nil {
		t.Fatalf("RotateRefreshToken: %v", err)
	}
	if rotated.Access == nil || rotated.Refresh == nil {
		t.Fatal("rotation returned an incomplete grant")
	}
	if rotated.Refresh.ID == grant.Refresh.ID {
		t.Fatal("rotation returned the presented token, want a fresh successor")
	}

	consumed := scanTimestamp(t, pool, `SELECT consumed_at FROM oauth_refresh_tokens WHERE id = $1`, grant.Refresh.ID)
	if !consumed.Valid {
		t.Error("presented refresh token consumed_at is NULL after rotation, want stamped")
	}
	replacedBy := scanString(t, pool, `SELECT replaced_by_id::text FROM oauth_refresh_tokens WHERE id = $1`, grant.Refresh.ID)
	if replacedBy != rotated.Refresh.ID.String() {
		t.Errorf("replaced_by_id = %s, want the successor %s", replacedBy, rotated.Refresh.ID)
	}

	// Lineage, read from the DATABASE rather than the returned struct.
	accessLineage := scanString(t, pool, `SELECT authorization_code_id::text FROM oauth_access_tokens WHERE id = $1`, rotated.Access.ID)
	if accessLineage != code.ID.String() {
		t.Errorf("successor access authorization_code_id = %s, want the originating code %s", accessLineage, code.ID)
	}
	refreshLineage := scanString(t, pool, `SELECT authorization_code_id::text FROM oauth_refresh_tokens WHERE id = $1`, rotated.Refresh.ID)
	if refreshLineage != code.ID.String() {
		t.Errorf("successor refresh authorization_code_id = %s, want the originating code %s", refreshLineage, code.ID)
	}

	if _, err := repo.AuthenticateAccessToken(ctx, rotated.Access.PlainText); err != nil {
		t.Errorf("successor access token does not authenticate: %v", err)
	}
}

// TestRotateRefreshToken_LineageIsDerivedNotCallerSupplied is the falsifying
// test for #2433 approval condition 1: the lineage guarantee must be
// STRUCTURAL, not conventional.
//
// The condition's stated remedy was "derive it and ignore any caller-supplied
// value"; this implementation goes one step further and makes the wrong value
// INEXPRESSIBLE — neither request type carries an authorization-code id at all,
// so there is nothing for a caller to get wrong and no mismatch error to define.
// The reflection guard below is what keeps that structural: a future refactor
// that re-adds the field (the exact hole the condition names) reddens this test.
//
// The behavioural half then proves derivation end to end: rotate a token
// belonging to code A while an UNRELATED grant B (different client_id, audience
// and scopes) exists alongside it, and assert the successor is swept by
// RevokeGrantsForCode(A) and untouched by RevokeGrantsForCode(B).
//
// The AUTHORITY fields the successor inherits are the sibling guarantee, pinned
// separately by TestRotateRefreshToken_AuthorityIsDerivedNotCallerSupplied.
func TestRotateRefreshToken_LineageIsDerivedNotCallerSupplied(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)

	for _, reqType := range []reflect.Type{
		reflect.TypeOf(oauthstore.RedemptionRequest{}),
		reflect.TypeOf(oauthstore.RotationRequest{}),
	} {
		if f, ok := reqType.FieldByName("AuthorizationCodeID"); ok {
			t.Fatalf("%s carries a caller-supplied lineage field %s — condition 1 forbids it; both mint paths "+
				"must DERIVE authorization_code_id from a row the store owns", reqType.Name(), f.Name)
		}
	}

	codeA := newCodeFor(t, repo, testClientID, time.Now().UTC().Add(time.Minute))
	grantA, err := repo.RedeemAuthorizationCode(ctx, codeA.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("redeem A: %v", err)
	}
	// B's authority is distinctive, which it can now only be by being distinctive
	// on the CODE — a redemption caller cannot express it.
	specB := codeSpec(testAltClientID, time.Now().UTC().Add(time.Minute))
	specB.Resource = "https://elsewhere.example.com"
	specB.Scopes = []string{"runs:write"}
	codeB := newCodeSpec(t, repo, specB)
	grantB, err := repo.RedeemAuthorizationCode(ctx, codeB.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("redeem B: %v", err)
	}

	// Rotate A's refresh token. B's grant is live alongside it, so a successor
	// stamped with anything other than A's code would be a real escape rather
	// than an unobservable one.
	rotated, err := repo.RotateRefreshToken(ctx, grantA.Refresh.PlainText, nil, rotateReq())
	if err != nil {
		t.Fatalf("RotateRefreshToken: %v", err)
	}
	lineage := scanString(t, pool, `SELECT authorization_code_id::text FROM oauth_access_tokens WHERE id = $1`, rotated.Access.ID)
	if lineage != codeA.ID.String() {
		t.Fatalf("successor lineage = %s, want the PRESENTED token's code %s (never the unrelated grant B's %s)",
			lineage, codeA.ID, codeB.ID)
	}

	// Sweeping B must NOT reach the successor...
	if _, err := repo.RevokeGrantsForCode(ctx, codeB.ID); err != nil {
		t.Fatalf("RevokeGrantsForCode(B): %v", err)
	}
	if _, err := repo.AuthenticateAccessToken(ctx, rotated.Access.PlainText); err != nil {
		t.Fatalf("successor was swept by an UNRELATED code's revocation: %v", err)
	}
	if _, err := repo.AuthenticateAccessToken(ctx, grantB.Access.PlainText); !errors.Is(err, oauthstore.ErrRevoked) {
		t.Errorf("B's own access token after RevokeGrantsForCode(B) = %v, want ErrRevoked", err)
	}

	// ...and sweeping A MUST.
	n, err := repo.RevokeGrantsForCode(ctx, codeA.ID)
	if err != nil {
		t.Fatalf("RevokeGrantsForCode(A): %v", err)
	}
	if n == 0 {
		t.Error("RevokeGrantsForCode(A) revoked 0 rows, want the successor lineage")
	}
	if _, err := repo.AuthenticateAccessToken(ctx, rotated.Access.PlainText); !errors.Is(err, oauthstore.ErrRevoked) {
		t.Errorf("successor after RevokeGrantsForCode(A) = %v, want ErrRevoked — it escaped the sweep", err)
	}
}

// TestRotateRefreshToken_AuthorityIsDerivedNotCallerSupplied is the falsifying
// test for the implement-review follow-up to #2433 approval condition 1.
//
// Condition 1 made the LINEAGE store-owned, which stops a successor escaping the
// revocation sweep. It does not close the other half: while a rotation caller
// could still supply subject / client_id / audience / scopes / provider /
// account_id, anyone holding ONE refresh token could mint a successor under a
// DIFFERENT client, subject, audience, scope set, forge or tenant — an
// authorization-escalation surface no chaining test can see, because those tests
// pass the expected values.
//
// The remedy is the same shape as condition 1's: make the wrong value
// INEXPRESSIBLE rather than validated. RotationRequest carries the successor
// expiries and nothing else.
//
// Structural half: a reflection guard over RotationRequest's fields, so a future
// refactor re-adding an authority field reddens this test rather than silently
// reopening the hole.
//
// Behavioural half: mint a grant whose authority is distinctive on EVERY axis
// (tenanted account, non-default provider, two scopes, the alternate client and
// a distinct audience), rotate it, and read all six columns of BOTH successor
// rows back over RAW SQL. An implementation that took authority from the
// caller's request would write the request's zero values — and 'provider' in
// particular would come back as the defaulted 'github' rather than the presented
// 'gitlab', so the assertion cannot be satisfied vacuously.
//
// The distinctive authority is now set on the CODE, because redemption derives
// it too — see TestRedeemAuthorizationCode_AuthorityIsDerivedNotCallerSupplied.
func TestRotateRefreshToken_AuthorityIsDerivedNotCallerSupplied(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)

	for _, forbidden := range []string{
		"Subject", "ClientID", "Audience", "Scopes", "Provider", "AccountID", "AuthorizationCodeID",
	} {
		if f, ok := reflect.TypeOf(oauthstore.RotationRequest{}).FieldByName(forbidden); ok {
			t.Fatalf("RotationRequest carries the caller-supplied authority field %s — rotation must DERIVE "+
				"every authority field from the presented token's row so cross-client, cross-scope and "+
				"cross-tenant issuance stay inexpressible", f.Name)
		}
	}

	accountID := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO accounts (id, provider, account_key, granularity) VALUES ($1, 'github', $2, 'enterprise')`,
		accountID, "acct-"+accountID.String()); err != nil {
		t.Fatalf("seed account: %v", err)
	}

	spec := codeSpec(testAltClientID, time.Now().UTC().Add(time.Minute))
	spec.Subject = "gitlab:victim"
	spec.Resource = "https://tenant.example.com/mcp"
	spec.Scopes = []string{"runs:read", "runs:write"}
	spec.Provider = "gitlab"
	spec.AccountID = accountID.String()
	code := newCodeSpec(t, repo, spec)
	grant, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode: %v", err)
	}

	rotated, err := repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, nil, rotateReq())
	if err != nil {
		t.Fatalf("RotateRefreshToken: %v", err)
	}

	assertGrantAuthority(t, pool, rotated, "the presented token", authority{
		Subject:   spec.Subject,
		ClientID:  spec.ClientID,
		Audience:  spec.Resource,
		Scopes:    spec.Scopes,
		Provider:  spec.Provider,
		AccountID: accountID.String(),
	})
}

// TestRedeemAuthorizationCode_AuthorityIsDerivedNotCallerSupplied closes the
// REDEMPTION half of the same principle, and is the falsifying test for the
// implement-review finding that rotation's fix left it open.
//
// The hole, stated concretely as the review did: RedeemAuthorizationCode derived
// only authorization_code_id from the locked code, while subject, client_id,
// audience, scopes, provider and account_id came from a caller-supplied request
// and were never checked against the code's OWN row — even though that row
// carries all six, a prior authority record exactly analogous to a presented
// refresh token's. So a github, untenanted code issued for github:octocat with
// runs:read could be redeemed into gitlab:victim tokens for a newly supplied
// tenant, a different audience and a WIDENED runs:read+runs:write scope set.
// Possession of one authorization code minted credentials carrying authority the
// code never granted, and #2391 was left having to reconstruct every field
// perfectly for the boundary to hold.
//
// Structural half: RedemptionRequest cannot express any of the six. That is the
// counterfactual vehicle — re-adding a field to make the escalation expressible
// again reddens this test immediately, before any behaviour is written. It is
// also the only vehicle that CAN pin it: once the field is gone there is no
// divergent value to pass, so no behavioural test can distinguish "derived" from
// "the caller happened to pass the right thing" (the blindness the README names).
//
// Behavioural half: a code distinctive on every axis — tenanted, gitlab, two
// scopes, the alternate client, its own resource indicator — redeems into a pair
// whose six persisted columns are exactly the code's, read back over raw SQL.
// 'provider' again cannot pass vacuously: dropping the derivation writes the
// column-defaulted 'github', not the code's 'gitlab'.
func TestRedeemAuthorizationCode_AuthorityIsDerivedNotCallerSupplied(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)

	for _, forbidden := range []string{
		"Subject", "ClientID", "Audience", "Scopes", "Provider", "AccountID", "AuthorizationCodeID",
	} {
		if f, ok := reflect.TypeOf(oauthstore.RedemptionRequest{}).FieldByName(forbidden); ok {
			t.Fatalf("RedemptionRequest carries the caller-supplied authority field %s — redemption must DERIVE "+
				"every authority field from the consumed code's row, so minting a pair with authority the code "+
				"never granted (a different subject or tenant, a widened scope set, another forge) stays "+
				"inexpressible rather than merely validated", f.Name)
		}
	}

	accountID := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO accounts (id, provider, account_key, granularity) VALUES ($1, 'github', $2, 'enterprise')`,
		accountID, "acct-"+accountID.String()); err != nil {
		t.Fatalf("seed account: %v", err)
	}

	spec := codeSpec(testAltClientID, time.Now().UTC().Add(time.Minute))
	spec.Subject = "gitlab:octocat"
	spec.Resource = "https://tenant.example.com/mcp"
	spec.Scopes = []string{"runs:read", "runs:write"}
	spec.Provider = "gitlab"
	spec.AccountID = accountID.String()
	code := newCodeSpec(t, repo, spec)

	grant, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode: %v", err)
	}
	assertGrantAuthority(t, pool, grant, "the consumed code", authority{
		Subject:   spec.Subject,
		ClientID:  spec.ClientID,
		Audience:  spec.Resource,
		Scopes:    spec.Scopes,
		Provider:  spec.Provider,
		AccountID: accountID.String(),
	})

	// The audience mapping is the one non-identity projection, so it is pinned
	// separately at its other boundary: a code with NO resource indicator mints an
	// empty audience rather than one the token caller chose. An implementation
	// that fell back to a default or to caller input would write something else.
	noResource := codeSpec(testClientID, time.Now().UTC().Add(time.Minute))
	noResource.Resource = ""
	plain := newCodeSpec(t, repo, noResource)
	plainGrant, err := repo.RedeemAuthorizationCode(ctx, plain.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode (no resource): %v", err)
	}
	if aud := scanString(t, pool,
		`SELECT audience FROM oauth_access_tokens WHERE id = $1`, plainGrant.Access.ID); aud != "" {
		t.Errorf("audience for a code with no resource indicator = %q, want empty — the store must not invent "+
			"an audience the authorization request never named", aud)
	}
}

// TestRotateRefreshToken_VerifyRejectionRollsBack pins the read/verify seam the
// same implement-review concern named. Deriving authority stops a token holder
// minting under SOMEONE ELSE's authority; it does not stop a THIEF presenting a
// stolen token and receiving a valid successor under the victim's authority.
// Only an RFC 6749 §6 "was this token issued to the authenticated client?" check
// does that, and the opaque plaintext API exposed no seam through which #2391
// could make it. Rotation now takes one, mirroring RedeemAuthorizationCode's.
//
// Three claims, each load-bearing:
//   - verify SEES the presented row (client_id, subject, lineage) and sees it
//     with an EMPTY PlainText, so the seam cannot become a plaintext leak;
//   - a verify error is returned UNCHANGED and rolls the transaction back —
//     consumed_at and replaced_by_id stay NULL and NO successor rows are minted,
//     so a wrong presenter cannot burn the legitimate client's refresh token;
//   - the legitimate rotation afterwards still succeeds.
//
// Counterfactual, stated at the strength it actually holds: dropping the verify
// call — or ignoring its error — reddens this test. The ROLLBACK half is NOT
// independently observable, and is deliberately not claimed to be: pgx.BeginFunc
// rolls back on ANY non-nil callback return, so moving the verify call BELOW
// mintPair/ConsumeRefreshToken leaves this test green. That was checked
// empirically rather than argued. The state assertions are therefore an
// INVARIANT check that the seam sits inside that single transaction, not a
// control with a counterfactual of its own; the ordering claim that IS
// individually observable is pinned next door by
// TestRotateRefreshToken_ClassificationSkipsVerify's call counter.
func TestRotateRefreshToken_VerifyRejectionRollsBack(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	code := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	grant, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode: %v", err)
	}

	countTokens := func() int {
		t.Helper()
		return scanInt(t, pool,
			`SELECT count(*) FROM oauth_access_tokens WHERE authorization_code_id = $1`, code.ID)
	}
	before := countTokens()

	wrongClient := errors.New("presenting client is not the token's client")
	var seen *oauthstore.RefreshToken
	if _, err := repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, func(_ pgx.Tx, rt *oauthstore.RefreshToken, _ *oauthstore.AuthorizationCode) error {
		seen = rt
		return wrongClient
	}, rotateReq()); !errors.Is(err, wrongClient) {
		t.Fatalf("RotateRefreshToken with a rejecting verify = %v, want the caller's error unchanged", err)
	}

	if seen == nil {
		t.Fatal("verify was never called on a live refresh token")
	}
	if seen.ID != grant.Refresh.ID || seen.ClientID != testClientID || seen.Subject != testSubject {
		t.Errorf("verify saw %+v, want the PRESENTED row (id %s, client %q, subject %q)",
			seen, grant.Refresh.ID, testClientID, testSubject)
	}
	if seen.AuthorizationCodeID != code.ID {
		t.Errorf("verify saw authorization_code_id %s, want the originating code %s — #2391 needs the lineage "+
			"to make its binding decision", seen.AuthorizationCodeID, code.ID)
	}
	if seen.PlainText != "" {
		t.Errorf("verify saw PlainText %q, want empty — the seam must not re-emit a credential", seen.PlainText)
	}

	// Rolled back: nothing consumed, nothing minted.
	if consumed := scanTimestamp(t, pool,
		`SELECT consumed_at FROM oauth_refresh_tokens WHERE id = $1`, grant.Refresh.ID); consumed.Valid {
		t.Error("a rejected rotation stamped consumed_at, burning the legitimate client's refresh token")
	}
	if replaced := scanInt(t, pool,
		`SELECT count(*) FROM oauth_refresh_tokens WHERE id = $1 AND replaced_by_id IS NULL`,
		grant.Refresh.ID); replaced != 1 {
		t.Error("a rejected rotation stamped replaced_by_id")
	}
	if after := countTokens(); after != before {
		t.Errorf("a rejected rotation minted %d access token(s), want 0", after-before)
	}

	// The legitimate rotation still succeeds.
	rotated, err := repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, func(pgx.Tx, *oauthstore.RefreshToken, *oauthstore.AuthorizationCode) error {
		return nil
	}, rotateReq())
	if err != nil {
		t.Fatalf("rotation after a rejected one: %v", err)
	}
	if rotated.Refresh.ID == grant.Refresh.ID {
		t.Fatal("rotation returned the presented token, want a fresh successor")
	}
}

// TestRotateRefreshToken_ClassificationSkipsVerify pins the ordering half of the
// seam's contract: verify runs ONLY on a live token. A revoked, reused or expired
// token is refused without paying for the caller's callback, and the reuse sweep
// in particular — a security response — must not be gated on it. The counter is
// the vehicle: a verify call moved above the classification block reddens it.
func TestRotateRefreshToken_ClassificationSkipsVerify(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)

	calls := 0
	counting := func(pgx.Tx, *oauthstore.RefreshToken, *oauthstore.AuthorizationCode) error {
		calls++
		return nil
	}

	// Reused: rotate once, then replay the consumed token.
	code := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	grant, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode: %v", err)
	}
	successor, err := repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, nil, rotateReq())
	if err != nil {
		t.Fatalf("RotateRefreshToken: %v", err)
	}
	if _, err := repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, counting, rotateReq()); !errors.Is(err, oauthstore.ErrRefreshReused) {
		t.Fatalf("replay = %v, want ErrRefreshReused", err)
	}
	if calls != 0 {
		t.Errorf("verify was called %d time(s) on a REUSED token, want 0 — the sweep must not be gated on the "+
			"caller's callback", calls)
	}
	// And the sweep still happened, callback or not.
	if revoked := scanTimestamp(t, pool,
		`SELECT revoked_at FROM oauth_refresh_tokens WHERE id = $1`, successor.Refresh.ID); !revoked.Valid {
		t.Error("the reuse sweep did not revoke the successor when a verify callback was supplied")
	}

	// Revoked: the successor was just swept.
	if _, err := repo.RotateRefreshToken(ctx, successor.Refresh.PlainText, counting, rotateReq()); !errors.Is(err, oauthstore.ErrRevoked) {
		t.Fatalf("rotating a revoked token = %v, want ErrRevoked", err)
	}

	// Expired but never rotated.
	expiredCode := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	expiredMint := redeemReq()
	expiredMint.RefreshTokenExpiry = time.Now().UTC().Add(-time.Minute)
	expiredGrant, err := repo.RedeemAuthorizationCode(ctx, expiredCode.PlainText, nil, expiredMint)
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode (expired): %v", err)
	}
	if _, err := repo.RotateRefreshToken(ctx, expiredGrant.Refresh.PlainText, counting, rotateReq()); !errors.Is(err, oauthstore.ErrExpired) {
		t.Fatalf("rotating an expired token = %v, want ErrExpired", err)
	}

	if calls != 0 {
		t.Errorf("verify was called %d time(s) across the revoked/reused/expired paths, want 0", calls)
	}
}

// TestRotateRefreshToken_ReuseRevokesLineageAfterReturn is where rejection
// defect 1 is pinned. Presenting an already-rotated refresh token must return
// ErrRefreshReused AND leave the whole lineage revoked in COMMITTED state.
//
// The revoked_at assertions read from a pool connection acquired AFTER the call
// returned — never from inside the repository's transaction — which is exactly
// what a rollback-on-error implementation cannot satisfy.
//
// MANDATED COUNTERFACTUAL (c): return ErrRefreshReused from inside
// RotateRefreshToken's pgx.BeginFunc callback instead of setting the captured
// flag and returning nil. The RETURNED error is unchanged, so an
// error-identity-only test stays green; these post-call raw-SQL assertions go
// RED because BeginFunc rolls the revocation back.
func TestRotateRefreshToken_ReuseRevokesLineageAfterReturn(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	code := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	grant, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode: %v", err)
	}
	successor, err := repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, nil, rotateReq())
	if err != nil {
		t.Fatalf("RotateRefreshToken: %v", err)
	}

	// Present the ALREADY-ROTATED token a second time.
	if _, err := repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, nil, rotateReq()); !errors.Is(err, oauthstore.ErrRefreshReused) {
		t.Fatalf("reused refresh token = %v, want ErrRefreshReused", err)
	}

	// COMMITTED state, read after the call returned.
	for _, tc := range []struct {
		what  string
		table string
		id    uuid.UUID
	}{
		{"descendant access token", "oauth_access_tokens", grant.Access.ID},
		{"successor access token", "oauth_access_tokens", successor.Access.ID},
		{"presented refresh token", "oauth_refresh_tokens", grant.Refresh.ID},
		{"successor refresh token", "oauth_refresh_tokens", successor.Refresh.ID},
	} {
		got := scanTimestamp(t, pool, `SELECT revoked_at FROM `+tc.table+` WHERE id = $1`, tc.id)
		if !got.Valid {
			t.Errorf("%s revoked_at is NULL after the reuse call returned, want NON-NULL (the sweep must be COMMITTED, not rolled back)", tc.what)
		}
	}

	// The same fact through the public API — reachable only because the
	// access-token lookup is unfiltered on revoked_at.
	if _, err := repo.AuthenticateAccessToken(ctx, successor.Access.PlainText); !errors.Is(err, oauthstore.ErrRevoked) {
		t.Errorf("successor access token after reuse = %v, want ErrRevoked", err)
	}
	if _, err := repo.AuthenticateAccessToken(ctx, grant.Access.PlainText); !errors.Is(err, oauthstore.ErrRevoked) {
		t.Errorf("descendant access token after reuse = %v, want ErrRevoked", err)
	}

	// A THIRD presentation pins the post-sweep classification ORDER: the token
	// is now revoked, so ErrRevoked wins over the reuse verdict.
	if _, err := repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, nil, rotateReq()); !errors.Is(err, oauthstore.ErrRevoked) {
		t.Errorf("third presentation = %v, want ErrRevoked (revoked is classified before consumed)", err)
	}
}

// TestRotateRefreshToken_ReuseSweepSerializesOnLineage is the COUNTERFACTUAL
// VEHICLE for the lineage lock, and therefore for the whole-lineage revocation
// guarantee holding under CONCURRENCY rather than only in isolation.
//
// The hole it closes: per-token row locks do not serialize a rotation against a
// sweep of the same lineage. The sweep's `UPDATE … WHERE authorization_code_id
// = $1` takes its statement snapshot when the statement starts, so a rotation
// that INSERTs a successor pair and commits after that instant produces rows the
// sweep can never see — a usable descendant credential surviving reuse
// detection, which is exactly what the API's guarantee forbids.
//
// A racing test cannot pin that reliably (the losing interleaving is timing
// dependent), so this asserts the MECHANISM directly and deterministically: an
// outside transaction holds the authorization-code row's FOR UPDATE lock, and
// the reuse call must BLOCK on it. Delete lockLineage from RotateRefreshToken
// and the call sails straight through — the sweep's UPDATEs never touch the code
// row — so the first assertion goes red.
func TestRotateRefreshToken_ReuseSweepSerializesOnLineage(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	code := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	grant, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode: %v", err)
	}
	successor, err := repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, nil, rotateReq())
	if err != nil {
		t.Fatalf("RotateRefreshToken: %v", err)
	}

	// Hold the lineage row lock from OUTSIDE the repository — this stands in for
	// a concurrent rotation that is mid-flight and has not yet committed.
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin blocking transaction: %v", err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	if _, err := blocker.Exec(ctx,
		`SELECT id FROM oauth_authorization_codes WHERE id = $1 FOR UPDATE`, code.ID); err != nil {
		t.Fatalf("lock the lineage row: %v", err)
	}

	// Replay the already-rotated token. It must queue behind the lineage lock.
	done := make(chan error, 1)
	go func() {
		_, e := repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, nil, rotateReq())
		done <- e
	}()

	select {
	case e := <-done:
		t.Fatalf("the reuse sweep completed (err = %v) while an outside transaction held the lineage row lock — "+
			"RotateRefreshToken does not serialize on the lineage, so a concurrent rotation can commit a successor "+
			"pair the sweep's snapshot never sees", e)
	case <-time.After(timescale.D(500 * time.Millisecond)):
		// Still blocked: the lineage lock is real.
	}

	// Release it; the sweep now proceeds and commits.
	if err := blocker.Rollback(ctx); err != nil {
		t.Fatalf("release the lineage lock: %v", err)
	}
	select {
	case e := <-done:
		if !errors.Is(e, oauthstore.ErrRefreshReused) {
			t.Fatalf("reuse after the lineage lock was released = %v, want ErrRefreshReused", e)
		}
	case <-time.After(timescale.D(15 * time.Second)):
		t.Fatal("the reuse sweep never completed after the lineage lock was released — it is deadlocked, not serialized")
	}

	if n := scanInt(t, pool,
		`SELECT count(*) FROM oauth_access_tokens WHERE authorization_code_id = $1 AND revoked_at IS NULL`,
		code.ID); n != 0 {
		t.Errorf("%d access tokens still live after the sweep, want 0", n)
	}
	if _, err := repo.AuthenticateAccessToken(ctx, successor.Access.PlainText); !errors.Is(err, oauthstore.ErrRevoked) {
		t.Errorf("successor access token after the serialized sweep = %v, want ErrRevoked", err)
	}
}

// TestRotateRefreshToken_ReuseLeavesNoLiveDescendantUnderConcurrency asserts the
// END-TO-END invariant the lineage lock exists to deliver, under a real race: a
// legitimate rotation of the LIVE successor runs concurrently with a replay of
// the CONSUMED predecessor, and once the reuse verdict is returned NO credential
// in that lineage may still be usable.
//
// Both admissible interleavings are safe and both are accepted here: either the
// rotation commits first (and the sweep, queued behind the lineage lock, sees its
// successor), or the sweep commits first (and the rotation's post-lock re-read
// observes revoked_at and returns ErrRevoked, minting nothing). What is NOT
// admissible — a successful rotation whose tokens survive the sweep — is what the
// live-row count and the AuthenticateAccessToken assertion below reject.
//
// This is the invariant, NOT the counterfactual vehicle: the losing interleaving
// is timing dependent, so removing the lock would make this test FLAKY rather
// than reliably red. TestRotateRefreshToken_ReuseSweepSerializesOnLineage is
// where the mechanism is pinned deterministically.
func TestRotateRefreshToken_ReuseLeavesNoLiveDescendantUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)

	const rounds = 8
	for round := range rounds {
		code := newCode(t, repo, time.Now().UTC().Add(time.Minute))
		grant, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, redeemReq())
		if err != nil {
			t.Fatalf("round %d redeem: %v", round, err)
		}
		// One clean rotation, so the predecessor is consumed (the reuse trigger)
		// and the successor is live (the credential that must not survive).
		successor, err := repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, nil, rotateReq())
		if err != nil {
			t.Fatalf("round %d first rotation: %v", round, err)
		}

		var wg sync.WaitGroup
		start := make(chan struct{})
		var rotateGrant *oauthstore.IssuedGrant
		var rotateErr, reuseErr error

		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			rotateGrant, rotateErr = repo.RotateRefreshToken(ctx, successor.Refresh.PlainText, nil, rotateReq())
		}()
		go func() {
			defer wg.Done()
			<-start
			_, reuseErr = repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, nil, rotateReq())
		}()
		close(start)
		wg.Wait()

		if !errors.Is(reuseErr, oauthstore.ErrRefreshReused) {
			t.Fatalf("round %d replay of the consumed predecessor = %v, want ErrRefreshReused", round, reuseErr)
		}
		if rotateErr != nil && !errors.Is(rotateErr, oauthstore.ErrRevoked) {
			t.Fatalf("round %d concurrent rotation = %v, want nil or ErrRevoked (no other class)", round, rotateErr)
		}

		if n := scanInt(t, pool,
			`SELECT count(*) FROM oauth_access_tokens WHERE authorization_code_id = $1 AND revoked_at IS NULL`,
			code.ID); n != 0 {
			t.Errorf("round %d: %d access tokens in the lineage are still live after reuse detection, want 0", round, n)
		}
		if n := scanInt(t, pool,
			`SELECT count(*) FROM oauth_refresh_tokens WHERE authorization_code_id = $1 AND revoked_at IS NULL`,
			code.ID); n != 0 {
			t.Errorf("round %d: %d refresh tokens in the lineage are still live after reuse detection, want 0", round, n)
		}
		// The concrete harm, through the public API: if the racing rotation won,
		// its access token must NOT authenticate.
		if rotateErr == nil {
			if _, err := repo.AuthenticateAccessToken(ctx, rotateGrant.Access.PlainText); !errors.Is(err, oauthstore.ErrRevoked) {
				t.Errorf("round %d: the successor minted by the racing rotation = %v, want ErrRevoked — it escaped the reuse sweep",
					round, err)
			}
		}
	}
}

// TestRotateRefreshToken_ExpiredReuseStillSweepsLineage pins the reused-BEFORE-
// expired classification order. An already-rotated token that has ALSO lapsed is
// still a replay, and a replay is the compromise signal the sweep exists for —
// the presented token's expiry says nothing about its SUCCESSORS, which carry
// later expiries and are the credentials actually at risk.
//
// COUNTERFACTUAL: move the IsExpired check ahead of IsConsumed in
// RotateRefreshToken and this test goes red twice over — the returned error
// becomes ErrExpired and the live successor is never swept.
func TestRotateRefreshToken_ExpiredReuseStillSweepsLineage(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	code := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	grant, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode: %v", err)
	}
	successor, err := repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, nil, rotateReq())
	if err != nil {
		t.Fatalf("RotateRefreshToken: %v", err)
	}

	// The stolen predecessor lapses before it is replayed. Only its OWN
	// expires_at moves; the successor pair keeps the live expiries it was minted
	// with, which is the whole point.
	if _, err := pool.Exec(ctx,
		`UPDATE oauth_refresh_tokens SET expires_at = now() - interval '1 minute' WHERE id = $1`,
		grant.Refresh.ID); err != nil {
		t.Fatalf("lapse the presented token: %v", err)
	}

	if _, err := repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, nil, rotateReq()); !errors.Is(err, oauthstore.ErrRefreshReused) {
		t.Fatalf("replay of an expired-AND-consumed token = %v, want ErrRefreshReused (a late replay is still a replay)", err)
	}

	// The signal was acted on, not merely reported: the successor pair — whose
	// expiries have NOT lapsed — is revoked.
	if _, err := repo.AuthenticateAccessToken(ctx, successor.Access.PlainText); !errors.Is(err, oauthstore.ErrRevoked) {
		t.Errorf("successor access token after an expired replay = %v, want ErrRevoked — the sweep was skipped", err)
	}
	if n := scanInt(t, pool,
		`SELECT count(*) FROM oauth_refresh_tokens WHERE authorization_code_id = $1 AND revoked_at IS NULL`,
		code.ID); n != 0 {
		t.Errorf("%d refresh tokens still live after an expired replay, want 0", n)
	}
}

// TestRotateRefreshToken_ExpiredUnknownAreDistinct covers the remaining
// rotation failure branches: a lapsed token that was NEVER rotated yields
// ErrExpired (the expired-AND-consumed combination is a reuse signal instead —
// see TestRotateRefreshToken_ExpiredReuseStillSweepsLineage) and a never-issued
// one ErrNotFound. (Revoked is covered by the third presentation in the reuse
// test above.)
func TestRotateRefreshToken_ExpiredUnknownAreDistinct(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)

	code := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	expiredMint := redeemReq()
	expiredMint.RefreshTokenExpiry = time.Now().UTC().Add(-time.Minute)
	grant, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, expiredMint)
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode: %v", err)
	}
	if _, err := repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, nil, rotateReq()); !errors.Is(err, oauthstore.ErrExpired) {
		t.Errorf("expired refresh token = %v, want ErrExpired", err)
	}
	// An expired rotation must not consume or mint.
	if consumed := scanTimestamp(t, pool, `SELECT consumed_at FROM oauth_refresh_tokens WHERE id = $1`, grant.Refresh.ID); consumed.Valid {
		t.Error("an expired rotation stamped consumed_at, want NULL")
	}
	if n := scanInt(t, pool, `SELECT count(*) FROM oauth_refresh_tokens WHERE authorization_code_id = $1`, code.ID); n != 1 {
		t.Errorf("refresh rows after an expired rotation = %d, want 1 (no successor minted)", n)
	}

	never, err := oauthstore.GeneratePlaintext(oauthstore.RefreshTokenPrefix)
	if err != nil {
		t.Fatalf("GeneratePlaintext: %v", err)
	}
	if _, err := repo.RotateRefreshToken(ctx, never, nil, rotateReq()); !errors.Is(err, oauthstore.ErrNotFound) {
		t.Errorf("never-issued refresh token = %v, want ErrNotFound", err)
	}
}

// TestRevokeGrantsForCode_ScopedToLineage is the RFC 6749 §4.1.2 replay
// response: revoking one code's grants must revoke exactly that code's
// descendants and leave an unrelated code's tokens untouched.
func TestRevokeGrantsForCode_ScopedToLineage(t *testing.T) {
	ctx := context.Background()
	repo, _ := newRepo(t)

	codeA := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	grantA, err := repo.RedeemAuthorizationCode(ctx, codeA.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("redeem A: %v", err)
	}
	codeB := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	grantB, err := repo.RedeemAuthorizationCode(ctx, codeB.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("redeem B: %v", err)
	}

	n, err := repo.RevokeGrantsForCode(ctx, codeA.ID)
	if err != nil {
		t.Fatalf("RevokeGrantsForCode: %v", err)
	}
	if n != 2 {
		t.Errorf("revoked %d rows, want 2 (one access + one refresh)", n)
	}
	if _, err := repo.AuthenticateAccessToken(ctx, grantA.Access.PlainText); !errors.Is(err, oauthstore.ErrRevoked) {
		t.Errorf("A's access token = %v, want ErrRevoked", err)
	}
	if _, err := repo.AuthenticateAccessToken(ctx, grantB.Access.PlainText); err != nil {
		t.Errorf("B's access token was caught by A's sweep: %v", err)
	}
	if _, err := repo.RotateRefreshToken(ctx, grantA.Refresh.PlainText, nil, rotateReq()); !errors.Is(err, oauthstore.ErrRevoked) {
		t.Errorf("A's refresh token = %v, want ErrRevoked", err)
	}

	// Idempotent: a second sweep finds nothing still active.
	if n, err := repo.RevokeGrantsForCode(ctx, codeA.ID); err != nil || n != 0 {
		t.Errorf("second RevokeGrantsForCode = (%d, %v), want (0, nil)", n, err)
	}
	// An unknown code id revokes nothing rather than erroring.
	if n, err := repo.RevokeGrantsForCode(ctx, uuid.New()); err != nil || n != 0 {
		t.Errorf("RevokeGrantsForCode(unknown) = (%d, %v), want (0, nil)", n, err)
	}
}

// TestRevokeToken_IdempotentAndNotFound covers both by-id revoke paths: the
// COALESCE idempotence (a second revoke keeps the ORIGINAL revoked_at) and the
// unknown-id miss branch.
func TestRevokeToken_IdempotentAndNotFound(t *testing.T) {
	ctx := context.Background()
	repo, _ := newRepo(t)

	code := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	grant, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode: %v", err)
	}

	first, err := repo.RevokeAccessToken(ctx, grant.Access.ID)
	if err != nil {
		t.Fatalf("RevokeAccessToken: %v", err)
	}
	second, err := repo.RevokeAccessToken(ctx, grant.Access.ID)
	if err != nil {
		t.Fatalf("second RevokeAccessToken: %v", err)
	}
	if first.RevokedAt == nil || second.RevokedAt == nil || !first.RevokedAt.Equal(*second.RevokedAt) {
		t.Errorf("access revoked_at moved on the second revoke: %v → %v", first.RevokedAt, second.RevokedAt)
	}

	firstR, err := repo.RevokeRefreshToken(ctx, grant.Refresh.ID)
	if err != nil {
		t.Fatalf("RevokeRefreshToken: %v", err)
	}
	secondR, err := repo.RevokeRefreshToken(ctx, grant.Refresh.ID)
	if err != nil {
		t.Fatalf("second RevokeRefreshToken: %v", err)
	}
	if firstR.RevokedAt == nil || secondR.RevokedAt == nil || !firstR.RevokedAt.Equal(*secondR.RevokedAt) {
		t.Errorf("refresh revoked_at moved on the second revoke: %v → %v", firstR.RevokedAt, secondR.RevokedAt)
	}

	if _, err := repo.RevokeAccessToken(ctx, uuid.New()); !errors.Is(err, oauthstore.ErrNotFound) {
		t.Errorf("RevokeAccessToken(unknown) = %v, want ErrNotFound", err)
	}
	if _, err := repo.RevokeRefreshToken(ctx, uuid.New()); !errors.Is(err, oauthstore.ErrNotFound) {
		t.Errorf("RevokeRefreshToken(unknown) = %v, want ErrNotFound", err)
	}
}

// ---------------------------------------------------------------------------
// Clients
// ---------------------------------------------------------------------------

// TestUpsertClient_RefreshesOnClientIDConflict is the acceptance criterion for
// #2433 approval condition 3: a CHANGED CIMD document UPDATES the persisted row
// (refresh-on-fetch), rather than being pinned to its first-use snapshot.
// first_seen_at is preserved across the refresh; updated_at moves.
//
// It also carries the DONE-MEANS assertion for #2437: the conflict target is
// client_id ALONE, so the tail of this test is the INVERSE of what it asserted
// under 0063. Where a second registration of the same CIMD URL "under a
// different provider" used to produce a DISTINCT row, it must now return the
// SAME registration id — one CIMD document URL is one registration globally.
//
// This test is also the first half of the mandated counterfactual: deleting the
// migration's `ADD CONSTRAINT oauth_clients_client_id_key UNIQUE (client_id)`
// makes the very first UpsertClient fail with SQLSTATE 42P10 ("there is no
// unique or exclusion constraint matching the ON CONFLICT specification"),
// because `ON CONFLICT (client_id)` infers its arbiter index from that
// constraint. TestSchema_OAuthClientsKeyedOnClientIDAlone is the other half.
func TestUpsertClient_RefreshesOnClientIDConflict(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)

	first, err := repo.UpsertClient(ctx, oauthstore.NewClient{
		Metadata: oauthas.ClientMetadata{
			ClientID:                testClientID,
			RedirectURIs:            []string{"http://127.0.0.1:8765/callback"},
			GrantTypes:              []string{"authorization_code"},
			ResponseTypes:           []string{"code"},
			TokenEndpointAuthMethod: "none",
			ClientName:              "Fishhawk CLI",
		},
	})
	if err != nil {
		t.Fatalf("UpsertClient: %v", err)
	}

	// The client rotates its redirect URIs and renames itself. Refresh-on-fetch
	// means the persisted row FOLLOWS the document.
	second, err := repo.UpsertClient(ctx, oauthstore.NewClient{
		Metadata: oauthas.ClientMetadata{
			ClientID:                testClientID,
			RedirectURIs:            []string{"http://127.0.0.1:9999/cb", "http://[::1]:9999/cb"},
			GrantTypes:              []string{"authorization_code", "refresh_token"},
			ResponseTypes:           []string{"code"},
			TokenEndpointAuthMethod: "none",
			ClientName:              "Fishhawk CLI v2",
			ClientURI:               "https://client.example.com",
			Scope:                   "runs:read runs:write",
		},
	})
	if err != nil {
		t.Fatalf("UpsertClient (refresh): %v", err)
	}
	if second.ID != first.ID {
		t.Errorf("refresh created a NEW row (%s → %s), want the same registration updated", first.ID, second.ID)
	}
	if len(second.RedirectURIs) != 2 || second.RedirectURIs[0] != "http://127.0.0.1:9999/cb" {
		t.Errorf("redirect_uris = %v, want the refreshed document's", second.RedirectURIs)
	}
	if second.ClientName != "Fishhawk CLI v2" || second.Scope != "runs:read runs:write" {
		t.Errorf("client_name/scope = %q/%q, want the refreshed document's", second.ClientName, second.Scope)
	}
	if !second.FirstSeenAt.Equal(first.FirstSeenAt) {
		t.Errorf("first_seen_at moved on refresh: %v → %v", first.FirstSeenAt, second.FirstSeenAt)
	}
	// STRICTLY after. The previous `after || equal` form was not load-bearing:
	// it permitted an unchanged updated_at, so a DO UPDATE that dropped
	// `updated_at = now()` would have passed it — the very half of "first_seen_at
	// is preserved, updated_at MOVES" it was there to assert. The two upserts run
	// in separate transactions, so their now() values are distinct by
	// construction.
	if !second.UpdatedAt.After(first.UpdatedAt) {
		t.Errorf("updated_at = %v, want strictly after the first insert's %v — refresh-on-fetch must move it", second.UpdatedAt, first.UpdatedAt)
	}

	// A read returns the refreshed document, not the pinned original.
	got, err := repo.GetClientByID(ctx, testClientID)
	if err != nil {
		t.Fatalf("GetClientByID: %v", err)
	}
	if len(got.RedirectURIs) != 2 {
		t.Errorf("GetClientByID redirect_uris = %v, want the refreshed pair", got.RedirectURIs)
	}
	if got.ClientURI != "https://client.example.com" {
		t.Errorf("GetClientByID client_uri = %q, want the refreshed value", got.ClientURI)
	}

	// THE #2437 INVERSION. This upsert is byte-for-byte the one that used to be
	// seeded "under gitlab" and produced a SECOND row. With provider gone from
	// the key it must collapse onto the SAME registration — and, being a
	// refresh, overwrite the metadata with this document's.
	third, err := repo.UpsertClient(ctx, oauthstore.NewClient{
		Metadata: oauthas.ClientMetadata{
			ClientID:                testClientID,
			RedirectURIs:            []string{"http://127.0.0.1:1234/cb"},
			TokenEndpointAuthMethod: "none",
		},
	})
	if err != nil {
		t.Fatalf("UpsertClient (second registration of the same client_id): %v", err)
	}
	if third.ID != first.ID {
		t.Errorf("a second registration of the same client_id created a NEW row (%s → %s); one CIMD document URL "+
			"must be ONE registration globally now that oauth_clients is keyed on client_id alone", first.ID, third.ID)
	}
	// And exactly one row exists for that client_id — the id equality above
	// would also hold if a stray duplicate sat beside it unread.
	if n := scanInt(t, pool, `SELECT count(*) FROM oauth_clients WHERE client_id = $1`, testClientID); n != 1 {
		t.Errorf("oauth_clients rows for client_id = %d, want exactly 1", n)
	}
	if _, err := repo.GetClientByID(ctx, testAltClientID); !errors.Is(err, oauthstore.ErrNotFound) {
		t.Errorf("GetClientByID(unknown) = %v, want ErrNotFound", err)
	}
}

// TestUpsertClient_AccountIDIsStickyAcrossRefreshes pins the ONE column the
// refresh-on-fetch rationale does not cover.
//
// account_id is a tenant discriminator, not CIMD document metadata: nothing in
// the client-controlled document determines it, so "the document is
// authoritative" — which justifies overwriting redirect_uris, grant_types and
// the rest — says nothing about it. Overwriting it would make a later fetch made
// in a DIFFERENT account context silently re-assign the registration's tenant.
// That is inert today (no shipped query filters on oauth_clients.account_id) and
// this test is why it stays that way: when a later child adds the RLS policy
// 0063's header anticipates, a regression here is a cross-tenant move.
//
// The decision is COALESCE — sticky first assignment, never a move. The four
// upserts below walk each transition, and the case that carries the security
// claim is the third: a refresh under tenant B leaves the row on tenant A.
func TestUpsertClient_AccountIDIsStickyAcrossRefreshes(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)

	seed := func(name string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		if _, err := pool.Exec(ctx,
			`INSERT INTO accounts (id, provider, account_key, granularity) VALUES ($1, 'github', $2, 'enterprise')`,
			id, name+"-"+id.String()); err != nil {
			t.Fatalf("seed account %s: %v", name, err)
		}
		return id
	}
	tenantA, tenantB := seed("a"), seed("b")

	upsert := func(accountID string) *oauthstore.Client {
		t.Helper()
		got, err := repo.UpsertClient(ctx, oauthstore.NewClient{
			Metadata: oauthas.ClientMetadata{
				ClientID:                testClientID,
				RedirectURIs:            []string{"http://127.0.0.1:8765/callback"},
				TokenEndpointAuthMethod: "none",
			},
			AccountID: accountID,
		})
		if err != nil {
			t.Fatalf("UpsertClient(account=%q): %v", accountID, err)
		}
		return got
	}

	// 1. First seen untenanted — the alpha window.
	if got := upsert(""); got.AccountID != "" {
		t.Errorf("first upsert AccountID = %q, want empty", got.AccountID)
	}
	// 2. Adopted once: a NULL tenant is still assignable, so a backfilling fetch
	//    does not need a migration to claim an existing registration.
	if got := upsert(tenantA.String()); got.AccountID != tenantA.String() {
		t.Errorf("adoption upsert AccountID = %q, want tenant A %s", got.AccountID, tenantA)
	}
	// 3. THE LOAD-BEARING CASE: a refresh in tenant B's context does NOT move the
	//    registration. EXCLUDED.account_id here would return tenant B.
	if got := upsert(tenantB.String()); got.AccountID != tenantA.String() {
		t.Errorf("refresh under tenant B moved the registration to %q, want it pinned to tenant A %s — a CIMD "+
			"refresh must not re-assign a registration's tenant", got.AccountID, tenantA)
	}
	// 4. And an untenanted refresh does not orphan it either.
	if got := upsert(""); got.AccountID != tenantA.String() {
		t.Errorf("untenanted refresh AccountID = %q, want tenant A %s", got.AccountID, tenantA)
	}

	// Read back over raw SQL: the claim is about the persisted column.
	if got := scanString(t, pool,
		`SELECT account_id::text FROM oauth_clients WHERE client_id = $1`,
		testClientID); got != tenantA.String() {
		t.Errorf("persisted account_id = %q, want tenant A %s", got, tenantA)
	}
	// The metadata columns still follow the document — stickiness is scoped to the
	// tenant column, it did not turn the whole row into a pin-at-first-use
	// snapshot.
	if got, err := repo.GetClientByID(ctx, testClientID); err != nil {
		t.Fatalf("GetClientByID: %v", err)
	} else if got.TokenEndpointAuthMethod != "none" || len(got.RedirectURIs) != 1 {
		t.Errorf("GetClientByID = %+v, want the refreshed document's metadata", got)
	}
}

// TestUpsertClient_RejectsMissingIdentifiers covers the ONE remaining
// required-field guard, which refuses before any database round-trip. The
// provider-required case is gone with the column (0064 / #2437): a client
// registration has no identity provider, so there is nothing left to require.
func TestUpsertClient_RejectsMissingIdentifiers(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	pool.Close()

	if _, err := repo.UpsertClient(ctx, oauthstore.NewClient{}); err == nil ||
		!strings.Contains(err.Error(), "client_id required") {
		t.Errorf("UpsertClient with no client_id = %v, want a client_id-required error", err)
	}
}

// TestCreateAuthorizationCode_RejectsMissingIdentifiers covers the mirror
// guards on the code-mint path.
func TestCreateAuthorizationCode_RejectsMissingIdentifiers(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	pool.Close()

	if _, err := repo.CreateAuthorizationCode(ctx, nil, oauthstore.NewAuthorizationCode{ClientID: testClientID}); err == nil ||
		!strings.Contains(err.Error(), "subject required") {
		t.Errorf("CreateAuthorizationCode with no subject = %v, want a subject-required error", err)
	}
	if _, err := repo.CreateAuthorizationCode(ctx, nil, oauthstore.NewAuthorizationCode{Subject: testSubject}); err == nil ||
		!strings.Contains(err.Error(), "client_id required") {
		t.Errorf("CreateAuthorizationCode with no client_id = %v, want a client_id-required error", err)
	}
}

// TestAccountID_RoundTripsAndRejectsMalformed covers the tenant column both
// ways: a real account uuid round-trips onto every row of the grant, an unset
// account persists as NULL (the untenanted window), and a malformed string is
// REFUSED rather than silently dropping the tenant.
func TestAccountID_RoundTripsAndRejectsMalformed(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)

	accountID := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO accounts (id, provider, account_key, granularity) VALUES ($1, 'github', $2, 'enterprise')`,
		accountID, "acct-"+accountID.String()); err != nil {
		t.Fatalf("seed account: %v", err)
	}

	code, err := repo.CreateAuthorizationCode(ctx, nil, oauthstore.NewAuthorizationCode{
		ClientID:            testClientID,
		RedirectURI:         "http://127.0.0.1:8765/callback",
		CodeChallenge:       oauthas.DeriveS256Challenge("verifier-verifier-verifier-verifier"),
		CodeChallengeMethod: oauthas.CodeChallengeMethodS256,
		Subject:             testSubject,
		AccountID:           accountID.String(),
		ExpiresAt:           time.Now().UTC().Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateAuthorizationCode: %v", err)
	}
	if code.AccountID != accountID.String() {
		t.Errorf("code AccountID = %q, want %q", code.AccountID, accountID)
	}
	// Provider defaulted to 'github' from the empty input, matching the column
	// DEFAULT rather than failing the provider CHECK on an empty string.
	if code.Provider != "github" {
		t.Errorf("code Provider = %q, want the defaulted \"github\"", code.Provider)
	}

	// The grant's tenant comes from the CODE, not from the redemption caller —
	// which is why no AccountID is passed here and none can be.
	grant, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode: %v", err)
	}
	if grant.Access.AccountID != accountID.String() || grant.Refresh.AccountID != accountID.String() {
		t.Errorf("token AccountID = %q/%q, want %q", grant.Access.AccountID, grant.Refresh.AccountID, accountID)
	}
	if grant.Access.Provider != "github" {
		t.Errorf("token Provider = %q, want the defaulted \"github\"", grant.Access.Provider)
	}

	// Untenanted rows persist as NULL.
	untenanted := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	if untenanted.AccountID != "" {
		t.Errorf("untenanted code AccountID = %q, want empty", untenanted.AccountID)
	}
	if n := scanInt(t, pool,
		`SELECT count(*) FROM oauth_authorization_codes WHERE id = $1 AND account_id IS NULL`, untenanted.ID); n != 1 {
		t.Error("untenanted code did not persist a NULL account_id")
	}

	// Malformed is refused, not dropped.
	if _, err := repo.CreateAuthorizationCode(ctx, nil, oauthstore.NewAuthorizationCode{
		ClientID:  testClientID,
		Subject:   testSubject,
		AccountID: "not-a-uuid",
		ExpiresAt: time.Now().UTC().Add(time.Minute),
	}); err == nil || !strings.Contains(err.Error(), "invalid account_id") {
		t.Errorf("CreateAuthorizationCode with a malformed account_id = %v, want an invalid-account_id error", err)
	}
	if _, err := repo.UpsertClient(ctx, oauthstore.NewClient{
		Metadata:  oauthas.ClientMetadata{ClientID: testClientID},
		AccountID: "not-a-uuid",
	}); err == nil || !strings.Contains(err.Error(), "invalid account_id") {
		t.Errorf("UpsertClient with a malformed account_id = %v, want an invalid-account_id error", err)
	}
	// There is deliberately NO redemption case here. RedemptionRequest cannot
	// carry an account_id at all (see
	// TestRedeemAuthorizationCode_AuthorityIsDerivedNotCallerSupplied), and the
	// value the mint path now uses comes off the code row — always a valid uuid or
	// NULL. The malformed input is refused at the two entry points that still
	// accept one, which is where it can actually arrive.
}

// TestRepository_DatabaseErrorsAreNotMisclassified is the store-unavailable
// failure mode. Every entry point must surface a real error when the database
// is unreachable — NEVER a sentinel, because reporting ErrNotFound for an
// outage would tell #2391's token endpoint "no such credential" when the truth
// is "we could not look".
func TestRepository_DatabaseErrorsAreNotMisclassified(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)

	// Mint real credentials, THEN take the database away.
	code := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	grant, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode: %v", err)
	}
	live := newCode(t, repo, time.Now().UTC().Add(time.Minute))
	pool.Close()

	sentinels := []error{
		oauthstore.ErrNotFound, oauthstore.ErrRevoked, oauthstore.ErrExpired,
		oauthstore.ErrCodeConsumed, oauthstore.ErrRefreshReused, oauthstore.ErrMalformedCredential,
	}
	check := func(name string, err error) {
		t.Helper()
		if err == nil {
			t.Errorf("%s succeeded against a closed pool, want an error", name)
			return
		}
		for _, s := range sentinels {
			if errors.Is(err, s) {
				t.Errorf("%s = %v, want a raw database error rather than the %v sentinel", name, err, s)
			}
		}
	}

	_, err = repo.UpsertClient(ctx, oauthstore.NewClient{
		Metadata: oauthas.ClientMetadata{ClientID: testClientID},
	})
	check("UpsertClient", err)
	_, err = repo.GetClientByID(ctx, testClientID)
	check("GetClientByID", err)
	_, err = repo.CreateAuthorizationCode(ctx, nil, oauthstore.NewAuthorizationCode{
		ClientID: testClientID, Subject: testSubject, ExpiresAt: time.Now().UTC().Add(time.Minute),
	})
	check("CreateAuthorizationCode", err)
	_, err = repo.LookupAuthorizationCode(ctx, live.PlainText)
	check("LookupAuthorizationCode", err)
	_, err = repo.RedeemAuthorizationCode(ctx, live.PlainText, nil, redeemReq())
	check("RedeemAuthorizationCode", err)
	_, err = repo.AuthenticateAccessToken(ctx, grant.Access.PlainText)
	check("AuthenticateAccessToken", err)
	_, err = repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, nil, rotateReq())
	check("RotateRefreshToken", err)
	_, err = repo.RevokeGrantsForCode(ctx, code.ID)
	check("RevokeGrantsForCode", err)
	_, err = repo.RevokeAccessToken(ctx, grant.Access.ID)
	check("RevokeAccessToken", err)
	_, err = repo.RevokeRefreshToken(ctx, grant.Refresh.ID)
	check("RevokeRefreshToken", err)
}

// TestSchema_RejectsUnsupportedEnumValues pins the two database-level CHECK
// constraints the domain contract is encoded in: a non-S256 PKCE method and an
// unknown forge are refused by POSTGRES, not only by oauthas. The repository
// surfaces those as database errors (its own guards are about identifiers, not
// enums), which is the branch asserted here.
func TestSchema_RejectsUnsupportedEnumValues(t *testing.T) {
	ctx := context.Background()
	repo, _ := newRepo(t)

	if _, err := repo.CreateAuthorizationCode(ctx, nil, oauthstore.NewAuthorizationCode{
		ClientID:            testClientID,
		Subject:             testSubject,
		CodeChallengeMethod: "plain",
		ExpiresAt:           time.Now().UTC().Add(time.Minute),
	}); err == nil || !strings.Contains(err.Error(), "challenge_method_check") {
		t.Errorf("CreateAuthorizationCode with method=plain = %v, want the S256 CHECK violation", err)
	}
	if _, err := repo.CreateAuthorizationCode(ctx, nil, oauthstore.NewAuthorizationCode{
		ClientID:            testClientID,
		Subject:             testSubject,
		CodeChallengeMethod: oauthas.CodeChallengeMethodS256,
		Provider:            "bitbucket",
		ExpiresAt:           time.Now().UTC().Add(time.Minute),
	}); err == nil || !strings.Contains(err.Error(), "provider_check") {
		t.Errorf("CreateAuthorizationCode with provider=bitbucket = %v, want the provider CHECK violation", err)
	}

	// The mint path can no longer REACH the token tables' provider CHECK from the
	// public API, and that is a strictly stronger property than the refusal this
	// block used to assert: a redemption's provider is derived from the code row,
	// which the CHECK above already constrained, so an unsupported forge is
	// refused one step earlier — at code creation — and never gets as far as a
	// half-built grant. What remains observable is that the derived value is the
	// code's own, including the non-default one.
	gitlabSpec := codeSpec(testClientID, time.Now().UTC().Add(time.Minute))
	gitlabSpec.Provider = "gitlab"
	gitlabCode := newCodeSpec(t, repo, gitlabSpec)
	grant, err := repo.RedeemAuthorizationCode(ctx, gitlabCode.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode (gitlab code): %v", err)
	}
	if grant.Access.Provider != "gitlab" || grant.Refresh.Provider != "gitlab" {
		t.Errorf("token provider = %q/%q, want the code's \"gitlab\" (never the column default)",
			grant.Access.Provider, grant.Refresh.Provider)
	}
}

// TestSchema_OAuthClientsKeyedOnClientIDAlone is the SCHEMA-level proof for
// #2437, and it carries the whole argument for deleting a security control: the
// resolver's divergent-duplicate fail-closed branch (#2436) was removed on the
// claim that the database can no longer represent the state it guarded against.
// Nothing in the resolver can hold that claim up — only this can. If it stays
// green while the constraint is missing, the resolver is silently first-matching
// again.
//
// So it asserts against the LIVE catalog, not against the migration text:
//
//   - oauth_clients has NO provider column, and no oauth_clients_provider_check;
//   - EXACTLY ONE unique-or-primary-key constraint has the column set
//     {client_id};
//   - NO constraint has a column set that includes provider.
//
// The column-set framing is deliberate and is the operator's binding
// CONDITION 1. oauth_clients has a PRIMARY KEY on id, and a PK *is* a unique
// constraint — so a naive "exactly one unique constraint" assertion would
// either fail confusingly or get written to pass by filtering contype down to
// 'u' and thereby stop seeing a PK that drifted onto the wrong columns. Both
// contypes are enumerated and the discrimination is done on COLUMNS.
//
// MANDATED COUNTERFACTUAL (a): delete `ADD CONSTRAINT oauth_clients_client_id_key
// UNIQUE (client_id)` from 0064's up-migration and this test goes RED on the
// {client_id} count (0, want 1), alongside
// TestUpsertClient_RefreshesOnClientIDConflict failing with SQLSTATE 42P10.
func TestSchema_OAuthClientsKeyedOnClientIDAlone(t *testing.T) {
	ctx := context.Background()
	_, pool := newRepo(t)

	if n := scanInt(t, pool,
		`SELECT count(*) FROM information_schema.columns
          WHERE table_name = 'oauth_clients' AND column_name = 'provider'`); n != 0 {
		t.Errorf("oauth_clients.provider column count = %d, want 0 — a client registration names which SOFTWARE "+
			"is asking (a CIMD document URL), not who authenticated, so it has no identity provider", n)
	}
	if n := scanInt(t, pool,
		`SELECT count(*) FROM pg_constraint con
            JOIN pg_class rel ON rel.oid = con.conrelid
           WHERE rel.relname = 'oauth_clients' AND con.conname = 'oauth_clients_provider_check'`); n != 0 {
		t.Errorf("oauth_clients_provider_check count = %d, want 0 — DROP COLUMN must have taken the CHECK with it", n)
	}

	// Every unique-or-PK constraint on the table with its column set, ordered by
	// name so a failure prints a stable, readable inventory.
	rows, err := pool.Query(ctx,
		`SELECT con.conname, con.contype::text,
                (SELECT array_agg(att.attname ORDER BY att.attname)
                   FROM unnest(con.conkey) AS k(attnum)
                   JOIN pg_attribute att
                     ON att.attrelid = rel.oid AND att.attnum = k.attnum) AS cols
           FROM pg_constraint con
           JOIN pg_class rel ON rel.oid = con.conrelid
          WHERE rel.relname = 'oauth_clients' AND con.contype IN ('u', 'p')
          ORDER BY con.conname`)
	if err != nil {
		t.Fatalf("query oauth_clients unique/pk constraints: %v", err)
	}
	defer rows.Close()

	type constraintShape struct {
		name    string
		contype string
		cols    []string
	}
	var shapes []constraintShape
	for rows.Next() {
		var s constraintShape
		if err := rows.Scan(&s.name, &s.contype, &s.cols); err != nil {
			t.Fatalf("scan constraint row: %v", err)
		}
		shapes = append(shapes, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate constraint rows: %v", err)
	}

	clientIDOnly := 0
	for _, s := range shapes {
		if len(s.cols) == 1 && s.cols[0] == "client_id" {
			clientIDOnly++
		}
		for _, c := range s.cols {
			if c == "provider" {
				t.Errorf("constraint %s (contype %s) has column set %v, which includes provider — oauth_clients "+
					"must carry NO forge discriminator in any key", s.name, s.contype, s.cols)
			}
		}
	}
	if clientIDOnly != 1 {
		t.Errorf("unique/PK constraints on oauth_clients with column set {client_id} = %d, want exactly 1; "+
			"full inventory = %+v. Without it `ON CONFLICT (client_id)` has no arbiter index (SQLSTATE 42P10) "+
			"AND one CIMD document URL could be registered twice, which is the state the resolver's deleted "+
			"ambiguity guard existed for", clientIDOnly, shapes)
	}
}

// upsertClientFor registers a minimal client under clientID, returning the
// persisted row. A test helper so the ListClients/DeleteClient tests do not
// hand-roll an INSERT and drift from the store's own column mapping.
func upsertClientFor(t *testing.T, repo oauthstore.Repository, clientID string) *oauthstore.Client {
	t.Helper()
	c, err := repo.UpsertClient(context.Background(), oauthstore.NewClient{
		Metadata: oauthas.ClientMetadata{
			ClientID:                clientID,
			RedirectURIs:            []string{"http://127.0.0.1:8765/callback"},
			GrantTypes:              []string{"authorization_code", "refresh_token"},
			ResponseTypes:           []string{"code"},
			TokenEndpointAuthMethod: "none",
			ClientName:              "Fishhawk CLI",
		},
	})
	if err != nil {
		t.Fatalf("UpsertClient(%s): %v", clientID, err)
	}
	return c
}

// TestListClients_EmptyIsEmptySlice pins the empty-table contract: no rows is an
// empty slice and no error, NOT ErrNotFound — absence of any registration is not
// a lookup failure.
func TestListClients_EmptyIsEmptySlice(t *testing.T) {
	ctx := context.Background()
	repo, _ := newRepo(t)

	got, err := repo.ListClients(ctx)
	if err != nil {
		t.Fatalf("ListClients on empty table: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("ListClients on empty table = %d rows, want 0", len(got))
	}
}

// TestListClients_OrdersAndRoundTrips seeds two registrations and asserts they
// come back ordered by client_id with metadata intact, and that an untenanted
// row renders account_id as the empty string (the NULL → "" mapping).
func TestListClients_OrdersAndRoundTrips(t *testing.T) {
	ctx := context.Background()
	repo, _ := newRepo(t)

	// Insert in DESCENDING client_id order, so insertion order is the REVERSE of
	// the sorted order. A query that returned rows in insertion order (no ORDER
	// BY) would hand back [alt, client] and fail the assertion below — only
	// `ORDER BY client_id` can satisfy it, so the ordering claim is distinguished
	// from insertion order rather than accidentally agreeing with it.
	upsertClientFor(t, repo, testAltClientID) // https://other.example.com/... (sorts LAST)
	upsertClientFor(t, repo, testClientID)    // https://client.example.com/... (sorts FIRST)

	got, err := repo.ListClients(ctx)
	if err != nil {
		t.Fatalf("ListClients: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("ListClients = %d rows, want 2", len(got))
	}
	if got[0].ClientID != testClientID || got[1].ClientID != testAltClientID {
		t.Errorf("ListClients order = [%q, %q], want [%q, %q]", got[0].ClientID, got[1].ClientID, testClientID, testAltClientID)
	}
	if got[0].TokenEndpointAuthMethod != "none" || len(got[0].RedirectURIs) != 1 {
		t.Errorf("ListClients[0] metadata = %+v, want the seeded document's", got[0])
	}
	if !containsStr(got[0].GrantTypes, "refresh_token") {
		t.Errorf("ListClients[0] grant_types = %v, want to include refresh_token", got[0].GrantTypes)
	}
	// Untenanted rows: NULL account_id maps to the empty string via accountIDString.
	if got[0].AccountID != "" {
		t.Errorf("ListClients[0] account_id = %q, want empty for an untenanted row", got[0].AccountID)
	}
}

// TestDeleteClient_RemovesRowThenNotFound removes a seeded registration and
// asserts the following GetClientByID returns ErrNotFound.
func TestDeleteClient_RemovesRowThenNotFound(t *testing.T) {
	ctx := context.Background()
	repo, _ := newRepo(t)
	upsertClientFor(t, repo, testClientID)

	if err := repo.DeleteClient(ctx, testClientID); err != nil {
		t.Fatalf("DeleteClient: %v", err)
	}
	if _, err := repo.GetClientByID(ctx, testClientID); !errors.Is(err, oauthstore.ErrNotFound) {
		t.Errorf("GetClientByID after delete = %v, want ErrNotFound", err)
	}
}

// TestDeleteClient_UnknownIDDeletesNothing pins the fail-closed miss: an unknown
// client_id returns ErrNotFound AND removes nothing. The row count before and
// after is what distinguishes a fired guard from an over-broad DELETE that
// happened to also error — an error-identity assertion alone cannot.
func TestDeleteClient_UnknownIDDeletesNothing(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	upsertClientFor(t, repo, testClientID)

	before := scanInt(t, pool, `SELECT count(*) FROM oauth_clients`)
	if err := repo.DeleteClient(ctx, "https://nonexistent.example.com/oauth/client"); !errors.Is(err, oauthstore.ErrNotFound) {
		t.Errorf("DeleteClient(unknown) = %v, want ErrNotFound", err)
	}
	after := scanInt(t, pool, `SELECT count(*) FROM oauth_clients`)
	if before != after {
		t.Errorf("DeleteClient(unknown) changed the row count %d → %d, want it unchanged", before, after)
	}
}

func containsStr(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

// --- RevokeGrantsForSubject (E66.5 / #2393) ---------------------------------

// liveRowsForSubject counts the still-active (revoked_at IS NULL) rows in one
// token table for a subject, read over RAW SQL on a connection outside the
// repository. Every RevokeGrantsForSubject assertion below is a COMMITTED-STATE
// read of this shape rather than an error-identity check, because a control
// that fires and is rolled back returns byte-identical counts.
func liveRowsForSubject(t *testing.T, pool *pgxpool.Pool, table, subject string) int {
	t.Helper()
	return scanInt(t, pool, `SELECT count(*) FROM `+table+` WHERE subject = $1 AND revoked_at IS NULL`, subject)
}

// redeemFor mints one grant for the given subject/client through the real
// redemption path, so every token under test descends from a real lineage root
// (the row the subject sweep must lock).
func redeemFor(t *testing.T, repo oauthstore.Repository, subject, clientID string) *oauthstore.IssuedGrant {
	t.Helper()
	spec := codeSpec(clientID, time.Now().UTC().Add(time.Minute))
	spec.Subject = subject
	code := newCodeSpec(t, repo, spec)
	grant, err := repo.RedeemAuthorizationCode(context.Background(), code.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode for %s/%s: %v", subject, clientID, err)
	}
	return grant
}

// TestRevokeGrantsForSubject_EndToEnd is the CROSS-BOUNDARY walk for the
// operator revocation primitive: a grant minted through RedeemAuthorizationCode
// is revoked by subject, and BOTH consuming paths — AuthenticateAccessToken and
// RotateRefreshToken — must then refuse their credential with ErrRevoked (an
// observable state, not ErrNotFound). The counts come back split so the verb
// can report them separately.
func TestRevokeGrantsForSubject_EndToEnd(t *testing.T) {
	ctx := context.Background()
	repo, _ := newRepo(t)
	grant := redeemFor(t, repo, testSubject, testClientID)

	if _, err := repo.AuthenticateAccessToken(ctx, grant.Access.PlainText); err != nil {
		t.Fatalf("access token not live before the sweep: %v", err)
	}
	access, refresh, err := repo.RevokeGrantsForSubject(ctx, testSubject, "")
	if err != nil {
		t.Fatalf("RevokeGrantsForSubject: %v", err)
	}
	if access != 1 || refresh != 1 {
		t.Errorf("counts = (access %d, refresh %d), want (1, 1)", access, refresh)
	}
	if _, err := repo.AuthenticateAccessToken(ctx, grant.Access.PlainText); !errors.Is(err, oauthstore.ErrRevoked) {
		t.Errorf("AuthenticateAccessToken after the subject sweep = %v, want ErrRevoked", err)
	}
	if _, err := repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, nil, rotateReq()); !errors.Is(err, oauthstore.ErrRevoked) {
		t.Errorf("RotateRefreshToken after the subject sweep = %v, want ErrRevoked", err)
	}
}

// TestRevokeGrantsForSubject_LeavesOtherSubjectsLive is the counterfactual
// vehicle for the `subject = $1` predicate. Because the control's effect is
// COMMITTED STATE, the assertion READS the other subject's rows back after the
// call and requires revoked_at IS NULL — deleting the predicate revokes them
// while returning the same shape of counts, and this goes red on the read-back.
func TestRevokeGrantsForSubject_LeavesOtherSubjectsLive(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	const other = "github:hubot"
	target := redeemFor(t, repo, testSubject, testClientID)
	bystander := redeemFor(t, repo, other, testClientID)

	access, refresh, err := repo.RevokeGrantsForSubject(ctx, testSubject, "")
	if err != nil {
		t.Fatalf("RevokeGrantsForSubject: %v", err)
	}
	if access != 1 || refresh != 1 {
		t.Errorf("counts = (access %d, refresh %d), want (1, 1) — only the target subject's pair", access, refresh)
	}
	if n := liveRowsForSubject(t, pool, "oauth_access_tokens", other); n != 1 {
		t.Errorf("%d live access tokens for the OTHER subject after the sweep, want 1 (it must be untouched)", n)
	}
	if n := liveRowsForSubject(t, pool, "oauth_refresh_tokens", other); n != 1 {
		t.Errorf("%d live refresh tokens for the OTHER subject after the sweep, want 1 (it must be untouched)", n)
	}
	if _, err := repo.AuthenticateAccessToken(ctx, bystander.Access.PlainText); err != nil {
		t.Errorf("the other subject's access token was caught by the sweep: %v", err)
	}
	if _, err := repo.AuthenticateAccessToken(ctx, target.Access.PlainText); !errors.Is(err, oauthstore.ErrRevoked) {
		t.Errorf("target's access token = %v, want ErrRevoked", err)
	}
}

// TestRevokeGrantsForSubject_ClientFilterSparesOtherClients is the
// counterfactual vehicle for the optional client_id filter, same
// read-back-after shape: the SAME subject holds grants under two clients, the
// sweep names one, and the other client's rows must still be live afterwards.
func TestRevokeGrantsForSubject_ClientFilterSparesOtherClients(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	filtered := redeemFor(t, repo, testSubject, testClientID)
	spared := redeemFor(t, repo, testSubject, testAltClientID)

	access, refresh, err := repo.RevokeGrantsForSubject(ctx, testSubject, testClientID)
	if err != nil {
		t.Fatalf("RevokeGrantsForSubject: %v", err)
	}
	if access != 1 || refresh != 1 {
		t.Errorf("counts = (access %d, refresh %d), want (1, 1) — only the named client's pair", access, refresh)
	}
	liveAccess := scanInt(t, pool,
		`SELECT count(*) FROM oauth_access_tokens WHERE subject = $1 AND client_id = $2 AND revoked_at IS NULL`,
		testSubject, testAltClientID)
	liveRefresh := scanInt(t, pool,
		`SELECT count(*) FROM oauth_refresh_tokens WHERE subject = $1 AND client_id = $2 AND revoked_at IS NULL`,
		testSubject, testAltClientID)
	if liveAccess != 1 || liveRefresh != 1 {
		t.Errorf("live rows under the OTHER client after a filtered sweep = (access %d, refresh %d), want (1, 1)", liveAccess, liveRefresh)
	}
	if _, err := repo.AuthenticateAccessToken(ctx, spared.Access.PlainText); err != nil {
		t.Errorf("the other client's access token was caught by the filtered sweep: %v", err)
	}
	if _, err := repo.AuthenticateAccessToken(ctx, filtered.Access.PlainText); !errors.Is(err, oauthstore.ErrRevoked) {
		t.Errorf("the named client's access token = %v, want ErrRevoked", err)
	}

	// An empty filter is "every client": the spared pair falls now.
	access, refresh, err = repo.RevokeGrantsForSubject(ctx, testSubject, "")
	if err != nil {
		t.Fatalf("unfiltered RevokeGrantsForSubject: %v", err)
	}
	if access != 1 || refresh != 1 {
		t.Errorf("unfiltered counts = (access %d, refresh %d), want (1, 1) — the remaining pair only", access, refresh)
	}
}

// TestRevokeGrantsForSubject_AlreadyRevokedNotDoubleCounted pins the
// `AND revoked_at IS NULL` predicate on both sweep UPDATEs: a second sweep of
// the same subject transitions nothing and reports (0, 0, nil), and the first
// sweep's revoked_at stamp is preserved rather than re-stamped.
func TestRevokeGrantsForSubject_AlreadyRevokedNotDoubleCounted(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	grant := redeemFor(t, repo, testSubject, testClientID)

	if a, r, err := repo.RevokeGrantsForSubject(ctx, testSubject, ""); err != nil || a != 1 || r != 1 {
		t.Fatalf("first sweep = (%d, %d, %v), want (1, 1, nil)", a, r, err)
	}
	first := scanTimestamp(t, pool, `SELECT revoked_at FROM oauth_access_tokens WHERE id = $1`, grant.Access.ID)

	time.Sleep(timescale.D(20 * time.Millisecond)) // so a re-stamp would be observable
	if a, r, err := repo.RevokeGrantsForSubject(ctx, testSubject, ""); err != nil || a != 0 || r != 0 {
		t.Errorf("second sweep = (%d, %d, %v), want (0, 0, nil) — already-revoked rows must not be double-counted", a, r, err)
	}
	second := scanTimestamp(t, pool, `SELECT revoked_at FROM oauth_access_tokens WHERE id = $1`, grant.Access.ID)
	if !first.Valid || !second.Valid || !first.Time.Equal(second.Time) {
		t.Errorf("revoked_at moved from %v to %v across the second sweep, want it preserved", first.Time, second.Time)
	}
}

// TestRevokeGrantsForSubject_UnknownSubjectReturnsZeroNotError pins that a
// subject with no rows is a committed no-op, not a lookup failure: the operator
// verb reports "0 revoked" rather than failing on a subject that never logged
// in.
func TestRevokeGrantsForSubject_UnknownSubjectReturnsZeroNotError(t *testing.T) {
	repo, _ := newRepo(t)
	access, refresh, err := repo.RevokeGrantsForSubject(context.Background(), "github:never-logged-in", "")
	if err != nil {
		t.Fatalf("RevokeGrantsForSubject(unknown) error = %v, want nil", err)
	}
	if access != 0 || refresh != 0 {
		t.Errorf("counts = (%d, %d), want (0, 0)", access, refresh)
	}
}

// TestRevokeGrantsForSubject_RefreshRevokedBeforeAccess pins the ORDER inside
// the transaction: refresh tokens are swept BEFORE access tokens. A BEFORE
// UPDATE trigger on oauth_access_tokens records, at the instant the access
// sweep fires, how many of the subject's refresh tokens are ALREADY revoked
// inside the same transaction; it must see the refresh sweep's stamp. Swap the
// two UPDATEs and the probe records zero → red. (The trigger does not raise, so
// this test proves order, not atomicity — see _PartialSweepRollsBack for that.)
func TestRevokeGrantsForSubject_RefreshRevokedBeforeAccess(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	redeemFor(t, repo, testSubject, testClientID)

	for _, ddl := range []string{
		`CREATE TABLE sweep_order_probe (refresh_already_revoked integer NOT NULL)`,
		`CREATE FUNCTION probe_sweep_order() RETURNS trigger LANGUAGE plpgsql AS $$
		 BEGIN
		   IF NEW.revoked_at IS NOT NULL AND OLD.revoked_at IS NULL THEN
		     INSERT INTO sweep_order_probe
		       SELECT count(*) FROM oauth_refresh_tokens
		        WHERE subject = NEW.subject AND revoked_at IS NOT NULL;
		   END IF;
		   RETURN NEW;
		 END $$`,
		`CREATE TRIGGER probe_sweep_order BEFORE UPDATE ON oauth_access_tokens
		   FOR EACH ROW EXECUTE FUNCTION probe_sweep_order()`,
	} {
		if _, err := pool.Exec(ctx, ddl); err != nil {
			t.Fatalf("install order probe: %v\n%s", err, ddl)
		}
	}

	if a, r, err := repo.RevokeGrantsForSubject(ctx, testSubject, ""); err != nil || a != 1 || r != 1 {
		t.Fatalf("sweep = (%d, %d, %v), want (1, 1, nil)", a, r, err)
	}
	probes := scanInt(t, pool, `SELECT count(*) FROM sweep_order_probe`)
	if probes != 1 {
		t.Fatalf("order probe fired %d times, want exactly 1 (one access row transitioned)", probes)
	}
	if seen := scanInt(t, pool, `SELECT refresh_already_revoked FROM sweep_order_probe`); seen != 1 {
		t.Errorf("at the instant the access sweep fired, %d of the subject's refresh tokens were already revoked, want 1 — refresh tokens must be swept FIRST", seen)
	}
}

// TestRevokeGrantsForSubject_PartialSweepRollsBack is the counterfactual vehicle
// for the SINGLE TRANSACTION. A BEFORE UPDATE trigger on oauth_access_tokens
// raises the moment the access sweep (the SECOND statement) tries to stamp a
// row, so the refresh sweep has already run inside the transaction; the call
// must fail AND the read-back must show the subject's refresh tokens STILL
// LIVE. Replace the transaction with two pool-direct statements and the refresh
// revocation commits on its own → red on the read-back, not on the error.
func TestRevokeGrantsForSubject_PartialSweepRollsBack(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	grant := redeemFor(t, repo, testSubject, testClientID)

	for _, ddl := range []string{
		`CREATE FUNCTION fail_access_sweep() RETURNS trigger LANGUAGE plpgsql AS $$
		 BEGIN
		   IF NEW.revoked_at IS NOT NULL AND OLD.revoked_at IS NULL THEN
		     RAISE EXCEPTION 'forced mid-sweep failure';
		   END IF;
		   RETURN NEW;
		 END $$`,
		`CREATE TRIGGER fail_access_sweep BEFORE UPDATE ON oauth_access_tokens
		   FOR EACH ROW EXECUTE FUNCTION fail_access_sweep()`,
	} {
		if _, err := pool.Exec(ctx, ddl); err != nil {
			t.Fatalf("install failing trigger: %v\n%s", err, ddl)
		}
	}

	_, _, err := repo.RevokeGrantsForSubject(ctx, testSubject, "")
	if err == nil || !strings.Contains(err.Error(), "forced mid-sweep failure") {
		t.Fatalf("RevokeGrantsForSubject under the failing trigger = %v, want the forced failure surfaced", err)
	}
	if n := liveRowsForSubject(t, pool, "oauth_refresh_tokens", testSubject); n != 1 {
		t.Errorf("%d live refresh tokens after the failed sweep, want 1 — the refresh half must roll back with the access half", n)
	}
	if n := liveRowsForSubject(t, pool, "oauth_access_tokens", testSubject); n != 1 {
		t.Errorf("%d live access tokens after the failed sweep, want 1", n)
	}
	// Both consuming paths still accept the pair: nothing was half-revoked.
	if _, err := repo.AuthenticateAccessToken(ctx, grant.Access.PlainText); err != nil {
		t.Errorf("access token after the rolled-back sweep = %v, want live", err)
	}
	if _, err := repo.RotateRefreshToken(ctx, grant.Refresh.PlainText, nil, rotateReq()); err != nil {
		t.Errorf("refresh token after the rolled-back sweep = %v, want a successful rotation", err)
	}
}

// TestRevokeGrantsForSubject_SerializesOnLineage is the counterfactual vehicle
// for approval condition 2 (the subject sweep locks every lineage root FOR
// UPDATE, in the order rotation already uses). Mirroring
// TestRotateRefreshToken_ReuseSweepSerializesOnLineage, it asserts the
// MECHANISM deterministically: an outside transaction holds one of the
// subject's authorization-code rows FOR UPDATE — standing in for a rotation
// that is mid-flight and has not committed — and the sweep must BLOCK on it.
// Delete LockAuthorizationCodesForSubject from the transaction and the sweep
// sails straight through (its UPDATEs never touch the code row) → red on the
// first assertion.
func TestRevokeGrantsForSubject_SerializesOnLineage(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)
	spec := codeSpec(testClientID, time.Now().UTC().Add(time.Minute))
	code := newCodeSpec(t, repo, spec)
	grant, err := repo.RedeemAuthorizationCode(ctx, code.PlainText, nil, redeemReq())
	if err != nil {
		t.Fatalf("RedeemAuthorizationCode: %v", err)
	}

	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin blocking transaction: %v", err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	if _, err := blocker.Exec(ctx,
		`SELECT id FROM oauth_authorization_codes WHERE id = $1 FOR UPDATE`, code.ID); err != nil {
		t.Fatalf("lock the lineage row: %v", err)
	}

	type result struct {
		access, refresh int64
		err             error
	}
	done := make(chan result, 1)
	go func() {
		a, r, e := repo.RevokeGrantsForSubject(ctx, testSubject, "")
		done <- result{a, r, e}
	}()

	select {
	case res := <-done:
		t.Fatalf("the subject sweep completed (%+v) while an outside transaction held a lineage row lock — "+
			"RevokeGrantsForSubject does not serialize on the subject's lineage roots, so a concurrent rotation can "+
			"commit a successor pair the sweep's snapshot never sees", res)
	case <-time.After(timescale.D(500 * time.Millisecond)):
		// Still blocked: the lineage locks are real.
	}

	if err := blocker.Rollback(ctx); err != nil {
		t.Fatalf("release the lineage lock: %v", err)
	}
	select {
	case res := <-done:
		if res.err != nil || res.access != 1 || res.refresh != 1 {
			t.Fatalf("sweep after the lock was released = %+v, want (1, 1, nil)", res)
		}
	case <-time.After(timescale.D(15 * time.Second)):
		t.Fatal("the subject sweep never completed after the lineage lock was released — it is deadlocked, not serialized")
	}
	if _, err := repo.AuthenticateAccessToken(ctx, grant.Access.PlainText); !errors.Is(err, oauthstore.ErrRevoked) {
		t.Errorf("access token after the serialized sweep = %v, want ErrRevoked", err)
	}
}

// TestRevokeGrantsForSubject_RacesRotationLeavesNoLiveToken is approval
// condition 2's committed-state assertion under a REAL race: a legitimate
// rotation chain of the subject's refresh token runs concurrently with the
// subject sweep, several rounds over. After both settle, NO live access or
// refresh token may remain for the subject — whichever side committed first,
// the lineage locks force the other to observe it (the sweep's later snapshot
// includes the successor, or the rotation reads revoked_at and mints nothing).
// A racing test cannot pin the losing interleaving deterministically — that is
// _SerializesOnLineage's job — so this is the invariant the lock delivers,
// asserted end to end.
func TestRevokeGrantsForSubject_RacesRotationLeavesNoLiveToken(t *testing.T) {
	ctx := context.Background()
	repo, pool := newRepo(t)

	const rounds = 5
	for round := 0; round < rounds; round++ {
		subject := "github:racer-" + uuid.NewString()
		grant := redeemFor(t, repo, subject, testClientID)

		var wg sync.WaitGroup
		var lastMinted *oauthstore.IssuedGrant
		var rotateErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			refresh := grant.Refresh.PlainText
			for {
				next, err := repo.RotateRefreshToken(ctx, refresh, nil, rotateReq())
				if err != nil {
					rotateErr = err
					return
				}
				lastMinted = next
				refresh = next.Refresh.PlainText
			}
		}()
		go func() {
			defer wg.Done()
			time.Sleep(timescale.D(time.Duration(round) * 5 * time.Millisecond))
			if _, _, err := repo.RevokeGrantsForSubject(ctx, subject, ""); err != nil {
				t.Errorf("round %d: RevokeGrantsForSubject: %v", round, err)
			}
		}()
		wg.Wait()

		if !errors.Is(rotateErr, oauthstore.ErrRevoked) {
			t.Errorf("round %d: the rotation chain stopped with %v, want ErrRevoked once the sweep committed", round, rotateErr)
		}
		if n := liveRowsForSubject(t, pool, "oauth_access_tokens", subject); n != 0 {
			t.Errorf("round %d: %d live access tokens survived the sweep, want 0", round, n)
		}
		if n := liveRowsForSubject(t, pool, "oauth_refresh_tokens", subject); n != 0 {
			t.Errorf("round %d: %d live refresh tokens survived the sweep, want 0", round, n)
		}
		if lastMinted != nil {
			if _, err := repo.AuthenticateAccessToken(ctx, lastMinted.Access.PlainText); !errors.Is(err, oauthstore.ErrRevoked) {
				t.Errorf("round %d: the last successor minted by the racing rotation = %v, want ErrRevoked", round, err)
			}
		}
	}
}

// The code belongs to the caller's transaction, which checked the role.
func TestCreateAuthorizationCode_InCallersTransaction(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := oauthstore.NewPostgresRepository(pool)
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	code, err := repo.CreateAuthorizationCode(t.Context(), tx, oauthstore.NewAuthorizationCode{
		ClientID: testClientID, RedirectURI: "http://127.0.0.1:8765/callback", CodeChallenge: "x",
		CodeChallengeMethod: oauthas.CodeChallengeMethodS256, Subject: testSubject, ExpiresAt: time.Now().Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.LookupAuthorizationCode(t.Context(), code.PlainText); !errors.Is(err, oauthstore.ErrNotFound) {
		t.Errorf("after the rollback: %v, want ErrNotFound", err)
	}
}
