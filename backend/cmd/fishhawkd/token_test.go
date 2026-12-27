package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/tokenmigrate"
)

// TestOperatorDefaultScopes_IncludesWriteDeploy pins #1390: the deploy gate
// (deploy approval + deploy ship/rollback operator bearer paths) requires the
// write:deploy scope, so every operator token issued with the default set —
// and every `token migrate --apply` promotion, which reuses this same set as
// the target (token.go runTokenMigrate) — must carry it. Without this, a fresh
// operator token could never approve or roll back a deploy.
func TestOperatorDefaultScopes_IncludesWriteDeploy(t *testing.T) {
	if !containsScope(operatorDefaultScopes, "write:deploy") {
		t.Fatalf("operatorDefaultScopes must contain write:deploy; got %v", operatorDefaultScopes)
	}
}

// TestOperatorDefaultScopes_IncludesWriteCampaigns pins #1474: the campaign
// primitive (POST/GET /v0/campaigns and POST /v0/campaigns/{id}/resume) requires
// the write:campaigns scope, so every operator token issued with the default set
// — and every `token migrate --apply` promotion — must carry it. Without this,
// existing operator tokens 403 on all campaign tools.
func TestOperatorDefaultScopes_IncludesWriteCampaigns(t *testing.T) {
	if !containsScope(operatorDefaultScopes, "write:campaigns") {
		t.Fatalf("operatorDefaultScopes must contain write:campaigns; got %v", operatorDefaultScopes)
	}
}

// TestOperatorDefaultScopes_RetainsBaseline guards against an accidental
// replacement (rather than addition) of the scope set when a new scope is
// added: the pre-existing operator scopes must still be present.
func TestOperatorDefaultScopes_RetainsBaseline(t *testing.T) {
	for _, want := range []string{"read:runs", "read:audit", "write:runs", "write:approvals", "write:stages", "write:deploy"} {
		if !containsScope(operatorDefaultScopes, want) {
			t.Errorf("operatorDefaultScopes missing baseline scope %q; got %v", want, operatorDefaultScopes)
		}
	}
}

func containsScope(scopes []string, want string) bool {
	for _, s := range scopes {
		if s == want {
			return true
		}
	}
	return false
}

// TestRunTokenIssue_DefaultsAuthMethodStatic pins #1708: `fishhawkd token
// issue` mints a token through the static apitoken.Issue path, so the persisted
// row must record auth_method='static' (via the column DEFAULT — condition (1):
// the static path is not changed) with a NULL provider. The OAuth
// (auth_method='oauth') path is minted by the login endpoint, not this command.
func TestRunTokenIssue_DefaultsAuthMethodStatic(t *testing.T) {
	url := pgtest.NewURL(t) // freshly migrated per-test database

	var logSink bytes.Buffer
	code := runTokenIssue([]string{"--db", url, "--subject", "github:42"}, &logSink)
	if code != exitOK {
		t.Fatalf("runTokenIssue exit = %d, want %d; log:\n%s", code, exitOK, logSink.String())
	}

	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()

	var authMethod string
	var provider *string
	if err := pool.QueryRow(context.Background(),
		`SELECT auth_method, provider FROM api_tokens WHERE subject = $1`, "github:42",
	).Scan(&authMethod, &provider); err != nil {
		t.Fatalf("read back issued token: %v", err)
	}
	if authMethod != "static" {
		t.Errorf("issued token auth_method = %q, want static", authMethod)
	}
	if provider != nil {
		t.Errorf("issued token provider = %q, want NULL for a static token", *provider)
	}
}

// TestOperatorDefaultScopes_ExcludeSpecialistJobAttestScope pins #4363: the
// specialist-job attestation scope must NOT be in the operator default set.
// That set is the HTTP token-mint ceiling and the `token migrate --apply`
// target, so a member here would let any operator bearer mint (or be
// promoted into) a runner attester and record runner_attested results.
// Attesters are issued only by `fishhawkd token issue --scopes
// attest:specialist-jobs`. The literal is repeated (not
// specialistjob.AttestScope) so this guard has no dependency on the
// constant it guards.
func TestOperatorDefaultScopes_ExcludeSpecialistJobAttestScope(t *testing.T) {
	if containsScope(operatorDefaultScopes, "attest:specialist-jobs") {
		t.Fatalf("operatorDefaultScopes must not contain attest:specialist-jobs; got %v", operatorDefaultScopes)
	}
}

// TestResolveIssueScopes_HostDispatcherProfile pins the ADR-104 Q4 minting
// rule (E88.2 / #4526): a host-dispatcher/<host> subject with no --scopes gets
// exactly the dispatcher profile, never operatorDefaultScopes; a requested
// scope outside the profile is refused naming it; a malformed label is
// refused. Counterfactual run by hand: making the dispatcher branch fall
// through to the operator default turned the default-profile row RED.
func TestResolveIssueScopes_HostDispatcherProfile(t *testing.T) {
	got, note, err := resolveIssueScopes("host-dispatcher/devbox", nil)
	if err != nil {
		t.Fatalf("default profile: %v", err)
	}
	if want := "read:runs,read:audit,write:runs,write:stages"; strings.Join(got, ",") != want {
		t.Fatalf("default dispatcher scopes = %v, want %s", got, want)
	}
	if containsScope(got, "write:approvals") || !strings.Contains(note, "host-dispatcher") {
		t.Fatalf("default dispatcher scopes %v / note %q", got, note)
	}

	got, _, err = resolveIssueScopes("host-dispatcher/devbox", []string{"read:runs", "write:stages"})
	if err != nil || strings.Join(got, ",") != "read:runs,write:stages" {
		t.Fatalf("in-profile request = %v, %v", got, err)
	}

	if _, _, err := resolveIssueScopes("host-dispatcher/devbox", []string{"read:runs", "write:approvals"}); err == nil ||
		!strings.Contains(err.Error(), "write:approvals") {
		t.Fatalf("out-of-profile request err = %v, want a refusal naming write:approvals", err)
	}

	for _, bad := range []string{"host-dispatcher/", "host-dispatcher/a/b", "host-dispatcher/has space"} {
		if _, _, err := resolveIssueScopes(bad, nil); !errors.Is(err, hostdispatcher.ErrInvalidSubject) {
			t.Errorf("resolveIssueScopes(%q) err = %v, want ErrInvalidSubject", bad, err)
		}
	}
}

// TestResolveIssueScopes_NonDispatcherUnchanged pins that the prior rule is
// byte-identical for every other subject.
func TestResolveIssueScopes_NonDispatcherUnchanged(t *testing.T) {
	got, note, err := resolveIssueScopes("github:42", nil)
	if err != nil || strings.Join(got, ",") != strings.Join(operatorDefaultScopes, ",") ||
		note != "applying default operator scope set" {
		t.Fatalf("operator default = %v, %q, %v", got, note, err)
	}
	got, _, err = resolveIssueScopes("github:42", []string{"write:approvals", "custom:scope"})
	if err != nil || strings.Join(got, ",") != "write:approvals,custom:scope" {
		t.Fatalf("explicit operator scopes = %v, %v", got, err)
	}
	got, note, err = resolveIssueScopes("mcp:run:x", nil)
	if err != nil || len(got) != 0 || note != "" {
		t.Fatalf("mcp subject = %v, %q, %v; want no default", got, note, err)
	}
}

// TestRunTokenIssue_RefusesBadDispatcherBeforeDB: the refusal is a usage exit
// raised before any database dial (the --db URL here is unreachable).
func TestRunTokenIssue_RefusesBadDispatcherBeforeDB(t *testing.T) {
	var logSink bytes.Buffer
	code := runTokenIssue([]string{"--db", "postgres://127.0.0.1:1/none", "--subject", "host-dispatcher/devbox",
		"--scopes", "read:runs,write:approvals"}, &logSink)
	if code != exitUsage || !strings.Contains(logSink.String(), "write:approvals") {
		t.Fatalf("exit = %d, log = %q; want usage exit naming write:approvals", code, logSink.String())
	}
}

// Promotion must neither create a ratification credential nor widen one.
// Seed the three rows independently of the issuers and the shipped defaults.
func TestOperatorDefaultScopes_RatificationIsolation(t *testing.T) {
	wantDefaults := []string{
		"read:runs", "read:audit", "write:runs", "write:approvals", "write:stages",
		"write:deploy", "write:campaigns", "read:audit-export",
	}
	if !slices.Equal(operatorDefaultScopes, wantDefaults) {
		t.Errorf("operator defaults = %v, want %v. Review backend/internal/apitoken/README.md and backend/internal/server/docs/auth.md", operatorDefaultScopes, wantDefaults)
	}

	ctx := t.Context()
	pool := pgtest.NewPool(t)
	_, err := pool.Exec(ctx, `INSERT INTO api_tokens
		(id, subject, token_hash, scopes, auth_method, provider, forge_host, forge_user_id) VALUES
		(gen_random_uuid(), 'github:legacy', 'legacy', '{read:runs}', NULL, NULL, NULL, NULL),
		(gen_random_uuid(), 'github:custom', 'custom', '{adr:ratify}', 'static', NULL, NULL, NULL),
		(gen_random_uuid(), 'github:bound', 'bound', '{adr:ratify}', 'oauth', 'github', 'github.com', 9007199254740993)`)
	if err != nil {
		t.Fatal(err)
	}
	for _, dryRun := range []bool{true, false} {
		got, err := tokenmigrate.MigrateScopes(ctx, pool, operatorDefaultScopes, dryRun, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if want := (tokenmigrate.Summary{Scanned: 3, Migrated: 1, Skipped: 2}); got != want {
			t.Errorf("dryRun=%t summary = %+v, want %+v", dryRun, got, want)
		}
		legacy := []string{"read:runs"}
		if !dryRun {
			legacy = wantDefaults
		}
		for subject, want := range map[string][]string{
			"github:legacy": legacy,
			"github:custom": {"adr:ratify"},
			"github:bound":  {"adr:ratify"},
		} {
			var scopes []string
			var host *string
			var id *int64
			err := pool.QueryRow(ctx, `SELECT scopes, forge_host, forge_user_id FROM api_tokens WHERE subject = $1`, subject).
				Scan(&scopes, &host, &id)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(scopes, want) {
				t.Errorf("dryRun=%t %s scopes = %v, want %v", dryRun, subject, scopes, want)
			}
			if subject == "github:bound" {
				if host == nil || *host != "github.com" || id == nil || *id != 9007199254740993 {
					t.Errorf("dryRun=%t dedicated binding changed", dryRun)
				}
			} else if host != nil || id != nil {
				t.Errorf("dryRun=%t %s acquired a binding", dryRun, subject)
			}
		}
	}
}
