package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

const (
	repoDB    = "FISHHAWKD_DATABASE_URL"
	appIDEnv  = "FISHHAWKD_GITHUB_APP_ID"
	appKeyEnv = "FISHHAWKD_GITHUB_APP_PRIVATE_KEY_FILE"
	hubAPI    = "FISHHAWKD_GITHUB_API_URL"
	labAPI    = "FISHHAWKD_GITLAB_BASE_URL"
	labToken  = "FISHHAWKD_GITLAB_TOKEN"
	hubAllow  = "FISHHAWKD_GITHUB_INSTALLATION_HOST_ALLOWLIST"
	labAllow  = "FISHHAWKD_GITLAB_INSTALLATION_HOST_ALLOWLIST"
	badDSN    = "postgres://dsn-sentinel@127.0.0.1:bad/db"
)

// Only installation 77 is minted by the CLI fixture.
var repoMint77 = rand.Text()

var repoCLIEnv = []string{repoDB, appIDEnv, appKeyEnv, hubAPI, labAPI, labToken, hubAllow, labAllow}

func repoOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

var repoPEM = sync.OnceValues(func() ([]byte, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), nil
})

func repoApp(t *testing.T) {
	t.Helper()
	b, err := repoPEM()
	repoOK(t, err)
	path := filepath.Join(t.TempDir(), "key-sentinel.pem")
	repoOK(t, os.WriteFile(path, b, 0600))
	t.Setenv(appIDEnv, "42")
	t.Setenv(appKeyEnv, path)
}

func repoLab(t *testing.T) {
	t.Helper()
	t.Setenv(labAPI, "https://lab.example")
	t.Setenv(labToken, "lab-sentinel")
}

// Capture the real dispatcher and stdout in-process as well as in the
// subprocess below. No parallel tests while the process globals are swapped.
func repoCommand(t *testing.T, want int, diagnostic string, args ...string) string {
	t.Helper()
	out, err := os.CreateTemp(t.TempDir(), "stdout")
	repoOK(t, err)
	var logs strings.Builder
	orig := os.Stdout
	os.Stdout = out
	defer func() { os.Stdout = orig }()
	code := run(append([]string{"repo"}, args...), &logs)
	repoOK(t, out.Close())
	b, err := os.ReadFile(out.Name())
	repoOK(t, err)
	stdout, stderr := string(b), logs.String()
	repoClean(t, stdout)
	repoClean(t, stderr)
	if code != want {
		t.Errorf("exit=%d want %d", code, want)
	}
	if !strings.Contains(stderr, diagnostic) || (diagnostic == "" && stderr != "") {
		t.Errorf("stderr want %q, got %q", diagnostic, stderr)
	}
	if strings.Contains(stderr, "mode=") || strings.Contains(stderr, " key=") {
		t.Error("report on stderr")
	}
	if want == 2 || strings.Contains(diagnostic, "Usage:") {
		if !strings.Contains(stderr, "Usage: fishhawkd repo backfill") || !strings.Contains(stderr, "--apply") ||
			!strings.Contains(stderr, "offline maintenance window with quiescent writers") {
			t.Error("missing usage, write switch or apply prerequisite (update fishhawkd/README.md and repoidentity/README.md together)")
		}
	}
	if !strings.HasPrefix(stdout, "mode=") && stdout != "" {
		t.Error("diagnostic on stdout")
	}
	return stdout
}

func repoClean(t *testing.T, output string) {
	t.Helper()
	for _, secret := range []string{"dsn-sentinel", "key-sentinel", "lab-sentinel", repoMint77, "body-sentinel", "arg-sentinel", "PRIVATE KEY-----", "\x1b", "\x7f"} {
		if strings.Contains(output, secret) {
			t.Fatal("output leaked sentinel")
		}
	}
}

// All authorities (including defaults and would-be redirects) terminate on
// this test's TLS listener. No proxy, DNS or fallback transport.
type repoForge struct {
	server              *httptest.Server
	dials, calls, pages atomic.Int32
}

func (f *repoForge) start(t *testing.T, mode string) {
	t.Helper()
	f.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		path := r.URL.Path
		switch r.Host {
		case "enterprise.example:8443":
			if !strings.HasPrefix(path, "/api/v3/") {
				t.Error("lost API prefix")
			}
			path = strings.TrimPrefix(path, "/api/v3")
		case "api.github.com":
		case "lab.example":
			if r.Header.Get("Private-Token") != "lab-sentinel" {
				t.Error("missing GitLab token")
			}
		default:
			t.Errorf("unexpected host %q", r.Host)
		}
		if (path == "/installation/repositories" || path == "/repositories/202" || path == "/repos/acme/old" || path == "/repos/acme/gone") &&
			r.Header.Get("Authorization") != "Bearer "+repoMint77 {
			t.Errorf("wrong installation credential on %s, want scope 77", path)
		}
		switch path {
		case "/app/installations/77/access_tokens":
			parts := strings.Split(r.Header.Get("Authorization"), ".")
			if len(parts) != 3 {
				t.Error("missing App JWT")
			} else if b, _ := base64.RawURLEncoding.DecodeString(parts[1]); !strings.Contains(string(b), `"iss":42`) {
				t.Error("wrong App issuer")
			}
			w.WriteHeader(201)
			if err := json.NewEncoder(w).Encode(map[string]any{"token": repoMint77, "expires_at": time.Now().Add(time.Hour)}); err != nil {
				t.Error(err)
			}
		case "/installation/repositories":
			n := f.pages.Add(1)
			switch mode {
			case "ForgeErrorExitsFailure", "Secrets":
				http.Error(w, "body-sentinel", 500)
			case "TruncationExitsFailure":
				if r.URL.Query().Get("page") != strconv.Itoa(int(n)) {
					t.Error("discontinuous listing")
				}
				w.Header().Set("Link", fmt.Sprintf(`<https://decoy.example/?page=%d>; rel="next"`, n+1))
				fmt.Fprintf(w, `{"total_count":51,"repositories":[{"id":%d,"full_name":"Acme/r%d","created_at":"2020-01-01T00:00:00Z"}]}`, n, n)
			default:
				fmt.Fprint(w, `{"total_count":1,"repositories":[{"id":101,"full_name":"Acme/Listed","created_at":"2020-01-01T00:00:00Z"}]}`)
			}
		case "/repos/acme/old":
			w.Header().Set("Location", "https://decoy.example/repositories/202")
			w.WriteHeader(301)
		case "/repositories/202":
			fmt.Fprint(w, `{"id":202,"full_name":"Acme/New","created_at":"2020-01-01T00:00:00Z"}`)
		case "/repos/Acme/New/installation":
			fmt.Fprint(w, `{"id":77}`)
		case "/repos/acme/gone":
			http.Error(w, "body-sentinel", 404)
		case "/api/v4/projects/9", "/api/v4/projects/acme/listed":
			fmt.Fprint(w, `{"id":9,"path_with_namespace":"acme/listed","created_at":"2020-01-01T00:00:00Z"}`)
		default:
			t.Errorf("unexpected request %q", path)
			w.WriteHeader(500)
		}
	}))
	t.Cleanup(f.server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(f.server.Certificate())
	f.pin(t, roots, f.server.Listener.Addr().String())
}

func (f *repoForge) pin(t *testing.T, roots *x509.CertPool, addr string) {
	t.Helper()
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "127.0.0.1"},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			f.dials.Add(1)
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}
	orig := http.DefaultTransport
	http.DefaultTransport = tr
	t.Cleanup(func() { http.DefaultTransport = orig; tr.CloseIdleConnections() })
}

func (f *repoForge) quiet(t *testing.T) {
	t.Helper()
	if n := f.dials.Load(); n != 0 {
		t.Errorf("forge dials=%d want 0", n)
	}
}

func repoSQL(t *testing.T, p *pgxpool.Pool, query string, args ...any) {
	t.Helper()
	_, err := p.Exec(t.Context(), query, args...)
	repoOK(t, err)
}

func repoFixture(t *testing.T) *pgxpool.Pool {
	t.Helper()
	p := pgtest.NewPool(t)
	u, err := url.Parse(p.Config().ConnString())
	repoOK(t, err)
	q := u.Query()
	q.Set("application_name", "dsn-sentinel")
	u.RawQuery = q.Encode()
	t.Setenv(repoDB, u.String())
	return p
}

// Snapshot whole rows, including versions so a same-value rewrite is visible.
// This pool is independent of the connection opened and closed by runRepo.
func repoState(t *testing.T, p *pgxpool.Pool) string {
	t.Helper()
	var state string
	repoOK(t, p.QueryRow(t.Context(), `SELECT jsonb_build_array(
		(SELECT jsonb_agg(jsonb_build_array(xmin::text,r) ORDER BY id) FROM runs r),
		(SELECT jsonb_agg(jsonb_build_array(xmin::text,r) ORDER BY id) FROM repositories r),
		(SELECT jsonb_agg(jsonb_build_array(xmin::text,n) ORDER BY name_folded) FROM repository_names n),
		(SELECT jsonb_agg(jsonb_build_array(xmin::text,a) ORDER BY source_id) FROM alert_incidents a))::text`).Scan(&state))
	return state
}

func repoSeed(t *testing.T, p *pgxpool.Pool, names ...string) []string {
	t.Helper()
	var ids []string
	for _, name := range names {
		id := uuid.NewString()
		repoSQL(t, p, `INSERT INTO runs(id,repo,workflow_id,workflow_sha,trigger_source,runner_kind,installation_ref,installation_id,created_at)
			VALUES($1,$2,'wf','sha','cli','local',CASE WHEN $2='acme/old' THEN '' END,77,'2025-01-01 UTC')`, id, name)
		ids = append(ids, id)
	}
	return ids
}

func repoContains(t *testing.T, output string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if strings.Count(output, part) != 1 {
			t.Errorf("want once %q, got %d", part, strings.Count(output, part))
		}
	}
}

func repoReport(t *testing.T, out, mode string, resolved, unresolved int) {
	t.Helper()
	repoContains(t, out, "mode="+mode+" current evidence only", fmt.Sprintf("runs resolved=%d unresolved=%d excluded=0 (subset of unresolved) absent=0", resolved, unresolved))
	for _, name := range strings.Fields(`campaigns refinement_drafts refinement_filing_sessions repo_acl_entries decision_index
		captain_read_watermarks crew_messages user_report_cursors alert_incidents merge_candidate_queue_entries specialist_jobs
		merge_queue_trains merge_queue_verdicts watch_seats merge_base_occupancies merge_windows captain_requests merge_queue_external_advances`) {
		repoContains(t, out, "\n"+name+" resolved=0 unresolved=0 excluded=0 (subset of unresolved) absent=0")
	}
	if strings.Count(out, " resolved=") != 19 || strings.Count(out, " key=") != resolved+unresolved {
		t.Error("incorrect inventory size")
	}
}

func repoLine(id string) string { return `runs key=["` + id + `"] ` }

func TestRunRepoBackfill(t *testing.T) {
	for _, k := range repoCLIEnv {
		t.Setenv(k, "")
	}
	for _, tc := range []struct {
		name string
		args string
		code int
		want string
	}{
		{"Help", "backfill --help", 0, "Usage:"},
		{"ShortHelp", "backfill -h", 0, "Usage:"},
		{"RepoHelp", "--help", 0, "Usage:"},
		{"RepoShortHelp", "-h", 0, "Usage:"},
		{"RepoHelpVerb", "help", 0, "Usage:"},
		{"UnknownSubcommand", "arg-sentinel", 2, "expected backfill"},
		{"BadFlag", "backfill --token=arg-sentinel", 2, "invalid flag"},
		{"BadBool", "backfill --apply=arg-sentinel", 2, "invalid flag"},
		{"TrailingArgs", "backfill arg-sentinel", 2, "unexpected argument"},
		{"MissingDB", "backfill", 2, "--db or FISHHAWKD_DATABASE_URL is required"},
		{"ConnectFailure", "backfill --db " + badDSN, 1, "connection failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "BadBool" {
				t.Setenv(repoDB, badDSN)
			}
			if out := repoCommand(t, tc.code, tc.want, strings.Fields(tc.args)...); out != "" {
				t.Error("unexpected stdout")
			}
		})
	}
	for _, tc := range []struct{ name, env, value, diagnostic string }{
		{"UnconfiguredDry", "", "", "warning: no forge credentials"},
		{"UnconfiguredApply", "", "", "apply requires configured forge credentials"},
		{"HalfAppID", appKeyEnv, "", "set both"},
		{"HalfAppKey", appIDEnv, "", "set both"},
		{"HalfGitLabURL", labToken, "", "configuration or registration check failed"},
		{"HalfGitLabToken", labAPI, "", "configuration or registration check failed"},
		{"InvalidAppID", appIDEnv, "arg-sentinel", "positive integer"},
		{"OverflowAppID", appIDEnv, "9223372036854775808", "positive integer"},
		{"NonpositiveAppID", appIDEnv, "0", "positive integer"},
		{"KeyRead", appKeyEnv, "missing-key-sentinel", "cannot read"},
		{"KeyParse", appKeyEnv, "", "RSA private key"},
		{"BadBase", hubAPI, "http://enterprise.example", "unsafe repository API base"},
		{"BadLabBase", labAPI, "https://arg-sentinel@lab.example", "unsafe repository API base"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f repoForge
			f.start(t, tc.name)
			p := repoFixture(t)
			ids := repoSeed(t, p, "acme/listed", "acme/old")
			if tc.env == appIDEnv || tc.env == appKeyEnv || tc.env == hubAPI {
				// Give the other credential pair a working route and a bindable
				// key. A bad App must stop even that independent request.
				ids = append(ids, repoRegistration(t, p, "gitlab"))
			}
			before := repoState(t, p)
			reason := "no forge configured"
			code, mode, args := 1, "apply", []string{"backfill", "--apply"}
			if tc.name == "UnconfiguredDry" {
				code, mode, args = 0, "dry-run", []string{"backfill"}
			}
			if tc.env != "" {
				repoApp(t)
				repoLab(t)
				value := tc.value
				if tc.name == "KeyRead" {
					value = filepath.Join(t.TempDir(), value)
				}
				if tc.name == "KeyParse" {
					value = filepath.Join(t.TempDir(), "key-sentinel")
					repoOK(t, os.WriteFile(value, []byte("key-sentinel"), 0600))
				}
				t.Setenv(tc.env, value)
				reason = "configuration or registration check failed"
				if strings.Contains(tc.name, "Base") {
					reason = tc.diagnostic
				}
			}
			out := repoCommand(t, code, tc.diagnostic, args...)
			f.quiet(t)
			repoReport(t, out, mode, 0, len(ids))
			for _, id := range ids {
				repoContains(t, out, repoLine(id)+`unresolved reason="`+reason+`"`)
			}
			if repoState(t, p) != before {
				t.Error("configuration refusal wrote data")
			}
		})
	}
	for _, name := range []string{"RLSRefusal", "MissingSchema"} {
		t.Run(name, func(t *testing.T) {
			var f repoForge
			f.start(t, name)
			p := repoFixture(t)
			repoApp(t)
			repoSeed(t, p, "acme/listed")
			want := "schema and permissions"
			u, err := url.Parse(os.Getenv(repoDB))
			repoOK(t, err)
			q := u.Query()
			if name == "RLSRefusal" {
				role := "probe_" + strings.ReplaceAll(uuid.NewString(), "-", "")
				repoSQL(t, p, "CREATE ROLE "+role+" NOSUPERUSER NOBYPASSRLS; GRANT "+role+" TO CURRENT_USER")
				defer repoSQL(t, p, "DROP ROLE "+role)
				q.Set("role", role)
				want = "BYPASSRLS"
			} else {
				q.Set("search_path", "pg_catalog")
			}
			u.RawQuery = q.Encode()
			before := repoState(t, p)
			if out := repoCommand(t, 1, want, "backfill", "--apply", "--db", u.String()); out != "" {
				t.Error("partial inventory")
			}
			f.quiet(t)
			if repoState(t, p) != before {
				t.Error("preflight wrote data")
			}
		})
	}
	for _, name := range []string{"DryRunDefault", "ExplicitFalse", "ApplyWithFakeGitHub", "OutputError"} {
		t.Run(name, func(t *testing.T) { testRepoGitHub(t, name) })
	}
	t.Run("Executable", testRepoExecutable)
	t.Run("GitLabOnly", testRepoGitLab)
	t.Run("AllowlistEnv", func(t *testing.T) {
		for _, provider := range []string{"github", "gitlab"} {
			t.Run(provider, func(t *testing.T) { testRepoAllowlist(t, provider) })
		}
	})
	for _, name := range []string{"ForgeErrorExitsFailure", "TruncationExitsFailure", "WriteSkip", "Secrets"} {
		t.Run(name, func(t *testing.T) { testRepoFailure(t, name) })
	}
}

func testRepoGitHub(t *testing.T, name string) {
	var f repoForge
	f.start(t, name)
	repoApp(t)
	p := repoFixture(t)
	ids := repoSeed(t, p, "acme/listed", "acme/old", "acme/gone")
	before := repoState(t, p)
	args := []string{"backfill"}
	mode, status, host := "dry-run", "planned", "github.com"
	switch name {
	case "ExplicitFalse":
		t.Setenv(hubAPI, "https://enterprise.example:8443/api/v3")
		host = "enterprise.example:8443"
		args = append(args, "--apply=false", "--db", os.Getenv(repoDB))
		t.Setenv(repoDB, badDSN)
	case "ApplyWithFakeGitHub", "OutputError":
		args = append(args, "--apply")
		mode, status = "apply", "committed"
	}
	var out string
	gone := repoLine(ids[2]) + `unresolved reason="not found or invisible"`
	if name == "OutputError" {
		f.closedPipe(t, args)
	} else {
		out = repoCommand(t, 0, "", args...)
		repoReport(t, out, mode, 2, 1)
		repoContains(t, out, gone)
	}
	if n := f.calls.Load(); n != 7 {
		t.Errorf("forge requests=%d want one pass of 7", n)
	}
	if mode == "dry-run" && repoState(t, p) != before {
		t.Error("preview changed durable state")
	}
	for i, forgeID := range []string{"101", "202"} {
		want := repoLine(ids[i]) + status + ` provider=github host="` + host + `" forge_repo_id=` + forgeID
		if mode == "apply" {
			var id string
			repoOK(t, p.QueryRow(t.Context(), `SELECT r.id::text FROM runs x JOIN repositories r ON r.id=x.repository_id
				JOIN repository_names n ON n.repository_id=r.id AND n.superseded_at IS NULL
				WHERE x.id=$1 AND x.repo=$2 AND x.account_id IS NULL AND x.installation_id=77 AND r.account_id IS NULL
				AND r.provider='github' AND r.forge_host='github.com' AND r.forge_repo_id=$3
				AND r.display_name=$4 AND n.display_name=$4 AND n.first_seen=n.verified_at`, ids[i],
				[]string{"acme/listed", "acme/old"}[i], forgeID, []string{"Acme/Listed", "Acme/New"}[i]).Scan(&id))
			want += " repository_id=" + id
		}
		if name != "OutputError" {
			repoContains(t, out, want+"\n")
		}
	}
	if mode == "dry-run" {
		return
	}
	var ok bool
	repoOK(t, p.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM repositories)=2
		AND (SELECT count(*) FROM repository_names)=3
		AND EXISTS(SELECT FROM repository_names n JOIN runs x USING(repository_id)
			WHERE x.id=$1 AND n.display_name='acme/old' AND n.first_seen=n.superseded_at AND n.first_seen=n.verified_at)
		AND EXISTS(SELECT FROM runs WHERE id=$2 AND repo='acme/gone' AND repository_id IS NULL)`, ids[1], ids[2]).Scan(&ok))
	if !ok {
		t.Error("wrong committed alias, residue or counts")
	}
	if name == "ApplyWithFakeGitHub" {
		applied := repoState(t, p)
		retry := repoCommand(t, 0, "", args...)
		repoReport(t, retry, "apply", 0, 1)
		repoContains(t, retry, gone)
		if repoState(t, p) != applied {
			t.Error("repeat apply rewrote rows")
		}
	}
}

func repoRegistration(t *testing.T, p *pgxpool.Pool, provider string) string {
	t.Helper()
	ref, base := "77", "https://enterprise.example:8443/api/v3"
	var path *string
	if provider == "gitlab" {
		ref, base, path = "gitlab:9", "https://lab.example", new("acme/listed")
	}
	id, owner := uuid.NewString(), uuid.NewString()
	repoSQL(t, p, `INSERT INTO accounts(id,provider,account_key,granularity) VALUES($1,$2,'acme',$3)`, owner, provider, map[string]string{"github": "organization", "gitlab": "group"}[provider])
	repoSQL(t, p, `INSERT INTO installations(id,provider,account_id,installation_ref,forge_base_url,project_path)
		VALUES(gen_random_uuid(),$1,$2,$3,$4,$5)`, provider, owner, ref, base, path)
	repoSQL(t, p, `INSERT INTO runs(id,repo,workflow_id,workflow_sha,trigger_source,runner_kind,installation_ref,account_id)
		VALUES($1,'acme/listed','wf','sha','cli','local',$2,$3)`, id, ref, owner)
	return id
}

func testRepoGitLab(t *testing.T) {
	var f repoForge
	f.start(t, "")
	repoLab(t)
	p := repoFixture(t)
	id := repoRegistration(t, p, "gitlab")
	t.Setenv(labAllow, "other.example, LAB.EXAMPLE ")
	out := repoCommand(t, 0, "", "backfill", "--apply")
	repoReport(t, out, "apply", 1, 0)
	var bound string
	repoOK(t, p.QueryRow(t.Context(), `SELECT r.id::text FROM runs x JOIN repositories r ON x.repository_id=r.id
		WHERE x.id=$1 AND x.account_id=r.account_id AND r.provider='gitlab' AND r.forge_host='lab.example' AND r.forge_repo_id='9'`, id).Scan(&bound))
	repoContains(t, out, repoLine(id)+`committed provider=gitlab host="lab.example" forge_repo_id=9 repository_id=`+bound)
	if f.calls.Load() != 3 {
		t.Error("missing GitLab reads")
	}
}

func testRepoAllowlist(t *testing.T, provider string) {
	var f repoForge
	f.start(t, "")
	p := repoFixture(t)
	id := repoRegistration(t, p, provider)
	scope := "github[77]"
	if provider == "github" {
		repoApp(t)
		t.Setenv(hubAllow, "other.example")
		t.Setenv(labAllow, "enterprise.example")
	} else {
		repoLab(t)
		t.Setenv(labAllow, "other.example")
		t.Setenv(hubAllow, "lab.example")
		scope = "gitlab[gitlab:9]"
	}
	before := repoState(t, p)
	reason := scope + " unsafe installation route"
	out := repoCommand(t, 1, reason, "backfill", "--apply")
	f.quiet(t)
	repoContains(t, out, repoLine(id)+`unresolved reason="`+reason+`"`)
	if repoState(t, p) != before {
		t.Error("disallowed route bound")
	}
}

func testRepoFailure(t *testing.T, name string) {
	var f repoForge
	f.start(t, name)
	repoApp(t)
	p := repoFixture(t)
	id := repoSeed(t, p, "acme/listed")[0]
	reason := "github[77] forge error"
	diagnostic := reason
	switch name {
	case "TruncationExitsFailure":
		reason = "github[77] listing truncated"
		diagnostic = reason
	case "WriteSkip":
		// A zero-row UPDATE must roll back the identity and live claim too.
		repoSQL(t, p, `CREATE FUNCTION skip_bind() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;
			CREATE TRIGGER skip_bind BEFORE UPDATE OF repository_id ON runs FOR EACH ROW EXECUTE FUNCTION skip_bind()`)
		reason = "changed since read"
		diagnostic = "repeat inventory in an offline window with writers quiescent"
	case "Secrets":
		repoLab(t)
		repoSQL(t, p, `INSERT INTO alert_incidents(source_id,repo,fingerprint,claim_token)
			VALUES($1,'',$2,gen_random_uuid())`, "src\n", "fp\x1b\x7f")
	}
	before := repoState(t, p)
	out := repoCommand(t, 1, diagnostic, "backfill", "--apply")
	repoContains(t, out, repoLine(id)+`unresolved reason="`+reason+`"`)
	if name == "Secrets" {
		repoContains(t, out, "alert_incidents resolved=0 unresolved=1 excluded=1 (subset of unresolved)",
			`alert_incidents key=["src\n","","fp\u001b\u007f"] unresolved reason="no repository text"`)
	} else {
		repoReport(t, out, "apply", 0, 1)
	}
	if name == "TruncationExitsFailure" && f.pages.Load() != 50 {
		t.Errorf("pages=%d want 50", f.pages.Load())
	}
	if repoState(t, p) != before {
		t.Error("failed batch wrote data")
	}
}

// Exercise the executable entry point on fd 1, with a real pipe whose last
// reader has already closed. Only synthetic config crosses the exec boundary.
func (f *repoForge) closedPipe(t *testing.T, args []string) {
	t.Helper()
	exe, err := os.Executable()
	repoOK(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(30*time.Second))
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, append([]string{"-test.run=^TestRepoCLIProcess$", "--", "repo"}, args...)...)
	cmd.Env = []string{"REPO_TEST_ADDR=" + f.server.Listener.Addr().String(), "REPO_TEST_CERT=" + base64.StdEncoding.EncodeToString(f.server.Certificate().Raw)}
	for _, key := range repoCLIEnv {
		cmd.Env = append(cmd.Env, key+"="+os.Getenv(key))
	}
	checkClosedPipe(t, cmd, "apply=true committed=true")
}

// Also build and execute the standalone daemon with no credentials. The
// subprocess above exercises the same main with a test-only TLS transport.
func testRepoExecutable(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fishhawkd")
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(3*time.Minute))
	defer cancel()
	build := exec.CommandContext(ctx, "go", "build", "-o", bin, "github.com/kuhlman-labs/fishhawk/backend/cmd/fishhawkd")
	build.Env = append(os.Environ(), "GOPROXY=off")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fishhawkd: %v %s", err, output)
	}
	p := repoFixture(t)
	id := repoSeed(t, p, "acme/listed")[0]
	before := repoState(t, p)
	preview := func() *exec.Cmd {
		cmd := exec.CommandContext(ctx, bin, "repo", "backfill")
		cmd.Env = []string{repoDB + "=" + os.Getenv(repoDB)}
		return cmd
	}
	var logs strings.Builder
	cmd := preview()
	cmd.Stderr = &logs
	out, err := cmd.Output()
	repoOK(t, err)
	repoClean(t, string(out)+logs.String())
	repoReport(t, string(out), "dry-run", 0, 1)
	repoContains(t, string(out), repoLine(id)+`unresolved reason="no forge configured"`)
	repoContains(t, logs.String(), "warning: no forge credentials")
	checkClosedPipe(t, preview(), "apply=false committed=false")
	if repoState(t, p) != before {
		t.Error("executable preview wrote data")
	}
}

func checkClosedPipe(t *testing.T, cmd *exec.Cmd, status string) {
	t.Helper()
	r, w, err := os.Pipe()
	repoOK(t, err)
	repoOK(t, r.Close())
	defer w.Close()
	var logs strings.Builder
	cmd.Stdout, cmd.Stderr = w, &logs
	err = cmd.Run()
	if cmd.ProcessState == nil {
		t.Fatal(err)
	}
	repoClean(t, logs.String())
	if code := cmd.ProcessState.ExitCode(); code != 1 {
		t.Errorf("closed pipe exit=%d want 1 (%v)", code, err)
	}
	repoContains(t, logs.String(), "report write failed ("+status+" commit_unknown=false)")
}

func TestRepoCLIProcess(t *testing.T) {
	addr := os.Getenv("REPO_TEST_ADDR")
	if addr == "" || flag.Arg(0) != "repo" {
		return
	}
	raw, err := base64.StdEncoding.DecodeString(os.Getenv("REPO_TEST_CERT"))
	repoOK(t, err)
	cert, err := x509.ParseCertificate(raw)
	repoOK(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	var f repoForge
	f.pin(t, roots, addr)
	os.Args = append([]string{"fishhawkd"}, flag.Args()...)
	main()
}
