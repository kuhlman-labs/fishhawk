package repoidentity

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
)

var pkgSrcDir, pkgDirErr = os.Getwd()

func TestREADME_ListsRegistryTables(t *testing.T) {
	rowOK(t, pkgDirErr)
	b, err := os.ReadFile(filepath.Join(pkgSrcDir, "README.md"))
	rowOK(t, err)
	_, section, _ := strings.Cut(string(b), "\n## Inventory\n")
	section, _, _ = strings.Cut(section, "\n## ")
	_, divider, _ := strings.Cut(section, "\n|---")
	_, rows, _ := strings.Cut(divider, "\n")
	var got, want []string
	for line := range strings.Lines(rows) {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "|"); ok {
			name, _, _ := strings.Cut(rest, "|")
			got = append(got, strings.Trim(strings.TrimSpace(name), "`"))
		}
	}
	for _, table := range tables() {
		want = append(want, table.name)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("update repoidentity/README.md Inventory to match tables.go exactly once per table: got %v, want %v", got, want)
	}
}

// Reserve an independent connection before Run. All checks below read committed
// state directly, without using the inventory or decision code to find rows.
type integrationDB struct {
	pool *pgxpool.Pool
	read *pgxpool.Conn
}

func newIntegrationDB(t *testing.T) integrationDB {
	t.Helper()
	pool := pgtest.NewPool(t)
	conn, err := pool.Acquire(t.Context())
	rowOK(t, err)
	t.Cleanup(conn.Release)
	return integrationDB{pool, conn}
}

func readValue[T any](t *testing.T, db integrationDB, sql string, args ...any) T {
	t.Helper()
	var v T
	rowOK(t, db.read.QueryRow(t.Context(), sql, args...).Scan(&v))
	return v
}

// Compare whole rows as decoded JSON, including mutable clocks, seats, audit
// and policy definitions. For a preview or retry also include links and xmin
// to catch even a same-value rewrite.
func (db integrationDB) state(t *testing.T, full bool) map[string]any {
	t.Helper()
	out := make(map[string]any)
	for _, table := range tables() {
		expr := "to_jsonb(x) - 'repository_id'"
		if full {
			expr = "jsonb_build_array(x.xmin::text, to_jsonb(x))"
		}
		query := fmt.Sprintf("SELECT jsonb_agg(v ORDER BY v) FROM (SELECT %s AS v FROM %s x) s",
			expr, pgx.Identifier{table.name}.Sanitize())
		out[table.name] = readValue[any](t, db, query)
	}
	other := []string{"accounts", "installations", "audit_entries"}
	if full {
		other = append(other, "repositories", "repository_names")
	}
	for _, name := range other {
		out[name] = readValue[any](t, db, "SELECT jsonb_agg(jsonb_build_array(x.xmin::text, to_jsonb(x)) ORDER BY to_jsonb(x)) FROM "+pgx.Identifier{name}.Sanitize()+" x")
	}
	out["RLS"] = readValue[any](t, db, `SELECT jsonb_agg(jsonb_build_array(relname,relrowsecurity,relforcerowsecurity,relacl) ORDER BY relname)
		FROM pg_class WHERE relnamespace='public'::regnamespace AND relkind='r'`)
	out["policies"] = readValue[any](t, db, `SELECT jsonb_agg(to_jsonb(p) ORDER BY tablename,policyname) FROM pg_policies p WHERE schemaname='public'`)
	return out
}

func (db integrationDB) unchanged(t *testing.T, before map[string]any, full bool) {
	t.Helper()
	after := db.state(t, full)
	for name, old := range before {
		if !reflect.DeepEqual(old, after[name]) {
			t.Errorf("%s changed: before %v, after %v", name, old, after[name])
		}
	}
}

func (db integrationDB) link(t *testing.T, k rowKey) *uuid.UUID {
	t.Helper()
	if k.Table == "alert_incidents" {
		return readValue[*uuid.UUID](t, db, `SELECT repository_id FROM alert_incidents WHERE (source_id,repo,fingerprint)=($1,$2,$3)`,
			k.Incident[0], k.Incident[1], k.Incident[2])
	}
	spec, _ := tableFor(k.Table)
	var key any = k.ID
	if k.Sequence != 0 {
		key = k.Sequence
	}
	return readValue[*uuid.UUID](t, db, "SELECT repository_id FROM "+pgx.Identifier{k.Table}.Sanitize()+
		" WHERE "+pgx.Identifier{spec.pk}.Sanitize()+"=$1", key)
}

type decisions struct {
	hits   map[rowKey]identityKey
	misses map[rowKey]string
}

func (db integrationDB) check(t *testing.T, r *Report, apply bool, want decisions) {
	t.Helper()
	if r == nil || r.Apply != apply || r.Committed != (apply && len(want.hits) > 0) || r.CommitUnknown || r.ReadbackFailed ||
		len(r.Rows) != len(want.hits)+len(want.misses) {
		t.Fatalf("unexpected backfill outcome for apply=%t, want %d hits and %d misses: %+v", apply, len(want.hits), len(want.misses), r)
	}
	seen := make(map[rowKey]bool)
	for _, d := range r.Rows {
		k := d.Key
		if seen[k] || d.Readback != "" {
			t.Fatalf("%s %s duplicated or absent", k.Table, k)
		}
		seen[k] = true
		link := db.link(t, k)
		if reason, ok := want.misses[k]; ok {
			if d.Status != "unresolved" || d.Reason != reason || d.RepositoryID != nil || link != nil {
				t.Errorf("%s %s want NULL (%s), got %+v link=%v", k.Table, k, reason, d, link)
			}
			continue
		}
		id, ok := want.hits[k]
		if !ok || d.Identity != id || d.Reason != "" {
			t.Errorf("%s %s want %+v, got %+v", k.Table, k, id, d)
		}
		if !apply {
			if d.Status != "planned" || link != nil || d.RepositoryID != nil {
				t.Errorf("%s %s preview %+v link=%v", k.Table, k, d, link)
			}
			continue
		}
		uid := readValue[uuid.UUID](t, db, `SELECT id FROM repositories WHERE provider=$1 AND forge_host=$2 AND forge_repo_id=$3`,
			id.Provider, id.Host, id.ForgeRepoID)
		if d.Status != "committed" || d.RepositoryID == nil || *d.RepositoryID != uid || link == nil || *link != uid {
			t.Errorf("%s %s want committed %s, got %+v link=%v", k.Table, k, uid, d, link)
		}
	}
}

type currentRepo struct {
	id          identityKey
	owner       *uuid.UUID
	name, alias string
}

// On a fresh catalog every accepted name should start in the apply
// transaction. A redirected spelling has a zero-width interval there.
func (db integrationDB) history(t *testing.T, start time.Time, repos ...currentRepo) {
	t.Helper()
	var claims int
	for _, repo := range repos {
		id := repo.id
		for _, name := range []string{repo.name, repo.alias} {
			if name == "" {
				continue
			}
			claims++
			ok := readValue[bool](t, db, `SELECT count(*)=1 FROM repositories r JOIN repository_names n
				ON (r.id,r.provider,r.forge_host)=(n.repository_id,n.provider,n.forge_host)
				WHERE r.provider=$1 AND r.forge_host=$2 AND r.forge_repo_id=$3
				AND r.account_id IS NOT DISTINCT FROM $4 AND r.display_name=$5
				AND n.display_name=$6 AND n.name_folded=lower($6)
				AND n.first_seen BETWEEN $7 AND clock_timestamp() AND n.verified_at=n.first_seen
				AND CASE WHEN $8 THEN n.superseded_at=n.first_seen ELSE n.superseded_at IS NULL END`,
				id.Provider, id.Host, id.ForgeRepoID, repo.owner, repo.name, name, start, name == repo.alias)
			if !ok {
				t.Errorf("missing or incorrect owner, spelling or observation interval for %+v %q", id, name)
			}
		}
	}
	if n := readValue[int](t, db, "SELECT count(*) FROM repositories"); n != len(repos) {
		t.Errorf("identities=%d want %d", n, len(repos))
	}
	if n := readValue[int](t, db, "SELECT count(*) FROM repository_names"); n != claims {
		t.Errorf("claims=%d want %d", n, claims)
	}
}

func (db integrationDB) runRow(t *testing.T, name, kind string, ref *string, installation *int64, account *uuid.UUID) rowKey {
	t.Helper()
	k := rowKey{Table: "runs", ID: uuid.New()}
	rowExec(t, db.pool, `INSERT INTO runs(id,repo,workflow_id,workflow_sha,trigger_source,runner_kind,installation_ref,installation_id,account_id,created_at)
		VALUES($1,$2,'wf','sha','cli',$3,$4,$5,$6,'2025-01-01 UTC')`, k.ID, name, kind, ref, installation, account)
	return k
}

const repo101 = `{"id":101,"full_name":"Acme/Listed","created_at":"2020-01-01T00:00:00Z"}`
const listed101 = `{"total_count":1,"repositories":[` + repo101 + `]}`

func TestBackfill_EndToEnd_LocalNullAccount(t *testing.T) {
	db := newIntegrationDB(t)
	listed := db.runRow(t, "acme/listed", "local", nil, new(int64(77)), nil)
	old := db.runRow(t, "acme/old", "local", new(""), new(int64(77)), nil)
	gone := db.runRow(t, "acme/gone", "local", nil, new(int64(77)), nil)
	rowExec(t, db.pool, `INSERT INTO audit_entries(id,run_id,category,payload,entry_hash)
		VALUES(gen_random_uuid(),$1,'fixture','{"repo":"acme/old"}','hash')`, old.ID)
	want := decisions{map[rowKey]identityKey{
		listed: {"github", "github.com", "101"}, old: {"github", "github.com", "202"},
	}, map[rowKey]string{gone: "not found or invisible"}}
	// fakeSources checks the entire ordered request log and the reachable decoy.
	steps := []sourceReply{mintReply(ghHost, "77"), reply(ghHost+list1, listed101), statusReply(ghHost+"/repos/acme/gone", 404),
		{target: ghHost + "/repos/acme/old", status: 301, location: "https://decoy.example/repositories/202"},
		reply(ghHost+by202, repo202), reply(ghHost+appNew, `{"id":77}`), reply(ghHost+by202, repo202)}
	for i := range steps {
		steps[i].scope = "77"
	}
	t.Run("preview", func(t *testing.T) {
		before := db.state(t, true)
		r, err := Run(t.Context(), db.pool, Options{Sources: fakeSources(t, steps...).SourceConfig})
		rowOK(t, err)
		db.check(t, r, false, want)
		db.unchanged(t, before, true)
		db.history(t, time.Time{})
	})
	t.Run("apply", func(t *testing.T) {
		before := db.state(t, false)
		start := readValue[time.Time](t, db, "SELECT clock_timestamp()")
		r, err := Run(t.Context(), db.pool, Options{Apply: true, Sources: fakeSources(t, steps...).SourceConfig})
		rowOK(t, err)
		db.check(t, r, true, want)
		db.unchanged(t, before, false)
		db.history(t, start, currentRepo{want.hits[listed], nil, "Acme/Listed", ""}, currentRepo{want.hits[old], nil, "Acme/New", "acme/old"})
		t.Run("retry", func(t *testing.T) {
			applied := db.state(t, true)
			retry, err := Run(t.Context(), db.pool, Options{Apply: true, Sources: fakeSources(t, steps[:3]...).SourceConfig})
			rowOK(t, err)
			db.check(t, retry, true, decisions{misses: want.misses})
			db.unchanged(t, applied, true)
		})
	})
}

const (
	enterprise    = "ghe.example:9443/api/v3"
	sharedList    = `{"total_count":1,"repositories":[{"id":9,"full_name":"Acme/Listed","created_at":"2020-01-01T00:00:00Z"}]}`
	sharedProject = `{"id":9,"path_with_namespace":"acme/listed","created_at":"2020-01-01T00:00:00Z"}`
)

func (db integrationDB) tenants(t *testing.T) (uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	rowExec(t, db.pool, `INSERT INTO accounts(id,provider,account_key,granularity) VALUES
		($1,'github','tenant-a','enterprise'),($2,'github','tenant-b','enterprise'),($3,'gitlab','acme','group')`, a, b, c)
	rowExec(t, db.pool, `INSERT INTO installations(id,provider,account_id,installation_ref,forge_base_url,project_path) VALUES
		(gen_random_uuid(),'github',$1,'7',NULL,NULL),
		(gen_random_uuid(),'github',$2,'8',$4,NULL),
		(gen_random_uuid(),'gitlab',$3,'gitlab:9',$5,'acme/listed')`, a, b, c, "https://"+enterprise, "https://"+labHost)
	return a, b, c
}

func tenantSources(t *testing.T, second string, lookups ...sourceReply) SourceConfig {
	t.Helper()
	steps := []sourceReply{
		mintReply(ghHost, "7"), reply(ghHost+list1, sharedList),
		mintReply(enterprise, "8"), reply(enterprise+list1, second).forScope("8"),
		reply(labHost+labID, sharedProject),
	}
	steps = append(steps, lookups...)
	steps = append(steps, reply(labHost+"/api/v4/projects/acme%2Flisted", sharedProject), reply(labHost+labID, sharedProject))
	f := fakeSources(t, steps...)
	f.GitHubAllowedHosts = []string{"ghe.example"}
	f.GitLabBaseURL, f.GitLabToken = "https://"+labHost, "synthetic-lab"
	f.GitLabAllowedHosts = []string{labHost}
	return f.SourceConfig
}

func TestBackfill_EndToEnd_IsolationAndProof(t *testing.T) {
	public := identityKey{"github", "github.com", "9"}
	ghes := identityKey{"github", "ghe.example:9443", "9"}
	lab := identityKey{"gitlab", labHost, "9"}
	t.Run("partitions", func(t *testing.T) {
		db := newIntegrationDB(t)
		a, b, c := db.tenants(t)
		const name = "acme/listed"
		parent := db.runRow(t, name, "local", new("7"), nil, &a)
		hits := map[rowKey]identityKey{
			parent: public,
			db.runRow(t, name, "local", new("8"), nil, &b):         ghes,
			db.runRow(t, name, "local", new("gitlab:9"), nil, &c):  lab,
			db.runRow(t, name, "gitlab_ci", nil, nil, &c):          lab,
			db.runRow(t, name, "local", new("7"), nil, nil):        public,
			db.runRow(t, name, "local", new("8"), nil, nil):        ghes,
			db.runRow(t, name, "local", new("gitlab:9"), nil, nil): lab,
		}
		window, campaign, cursor := uuid.New(), uuid.New(), uuid.New()
		rowExec(t, db.pool, `INSERT INTO merge_windows(id,repo,base_ref,pr_number,pr_url,installation_id,opened_by,wait_bound_seconds,open_bound_seconds)
			VALUES($1,'acme/listed','main',1,'fake',8,'user',1,1)`, window)
		hits[rowKey{Table: "merge_windows", ID: window}] = ghes
		rowExec(t, db.pool, `INSERT INTO campaigns(id,repo,epic_ref) VALUES($1,'acme/listed','issue:1')`, campaign)
		// cursor_at predates creation, but updated_at is the observation clock.
		rowExec(t, db.pool, `INSERT INTO user_report_cursors(id,account_id,repo,source,cursor_at,updated_at)
			VALUES($1,$2,'acme/listed','fixture','2019-01-01 UTC','2025-01-01 UTC')`, cursor, a)
		hits[rowKey{Table: "user_report_cursors", ID: cursor}] = public
		rowExec(t, db.pool, rowDecisionSQL, 31, parent.ID, a, "acme/other")
		rowExec(t, db.pool, rowDecisionSQL, 32, parent.ID, b, name)
		// The slash-joined keys collide. Only the first has a run partition.
		rowExec(t, db.pool, `INSERT INTO alert_incidents(source_id,repo,fingerprint,claim_token,run_id) VALUES
			('s','acme/listed','acme/listed/x',gen_random_uuid(),$1),
			('s/acme/listed','acme/listed','x',gen_random_uuid(),NULL)`, parent.ID)
		hits[rowKey{Table: "alert_incidents", Incident: [3]string{"s", name, "acme/listed/x"}}] = public
		stale := db.runRow(t, name, "local", new("7"), nil, &a)
		rowExec(t, db.pool, "UPDATE runs SET created_at='2019-01-01 UTC' WHERE id=$1", stale.ID)
		misses := map[rowKey]string{
			stale:                                   "row predates repository",
			{Table: "campaigns", ID: campaign}:      "ambiguous repository",
			{Table: "decision_index", Sequence: 31}: "parent repository mismatch",
			{Table: "decision_index", Sequence: 32}: "parent account mismatch",
			{Table: "alert_incidents", Incident: [3]string{"s/acme/listed", name, "x"}}: "ambiguous repository",
			db.runRow(t, name, "local", nil, nil, nil):                                  "ambiguous repository",
			db.runRow(t, name, "local", new("7"), new(int64(8)), &a):                    "conflicting installations",
			db.runRow(t, "only-a/unknown", "local", new("77"), nil, &a):                 "no matching registration",
			db.runRow(t, "only-a/public", "local", nil, nil, &a):                        "unproven installation",
			db.runRow(t, "only-b/missing", "local", nil, nil, &b):                       "not found or invisible",
			db.runRow(t, "acme/c-only", "gitlab_ci", nil, nil, &c):                      "not found or invisible",
		}
		// Only the account's own endpoint may receive a tenant-specific name.
		config := tenantSources(t, sharedList,
			reply(ghHost+"/repos/only-a/public", `{"id":88,"full_name":"only-a/public","created_at":"2020-01-01T00:00:00Z"}`),
			statusReply(ghHost+"/repos/only-a/public/installation", 404),
			statusReply(enterprise+"/repos/only-b/missing", 404).forScope("8"),
			statusReply(labHost+"/api/v4/projects/acme%2Fc-only", 404))
		before := db.state(t, false)
		start := readValue[time.Time](t, db, "SELECT clock_timestamp()")
		r, err := Run(t.Context(), db.pool, Options{Sources: config, Apply: true})
		rowOK(t, err)
		db.check(t, r, true, decisions{hits, misses})
		db.unchanged(t, before, false)
		db.history(t, start, currentRepo{public, &a, "Acme/Listed", ""}, currentRepo{ghes, &b, "Acme/Listed", ""}, currentRepo{lab, &c, name, ""})
	})
	for _, tc := range []struct {
		name   string
		status int
	}{{"secondRouteMiss", 404}, {"secondRouteIncomplete", 500}} {
		t.Run(tc.name, func(t *testing.T) {
			db := newIntegrationDB(t)
			a, b, c := db.tenants(t)
			hits := map[rowKey]identityKey{
				db.runRow(t, "acme/listed", "local", nil, nil, &a):     public,
				db.runRow(t, "acme/listed", "gitlab_ci", nil, nil, &c): lab,
			}
			unscoped := db.runRow(t, "acme/listed", "local", nil, nil, nil)
			dependent := db.runRow(t, "acme/listed", "local", nil, nil, &b)
			campaign := rowKey{Table: "campaigns", ID: uuid.New()}
			rowExec(t, db.pool, "INSERT INTO campaigns(id,repo,epic_ref) VALUES($1,'acme/listed','issue:1')", campaign.ID)
			config := tenantSources(t, noRepos, statusReply(enterprise+"/repos/acme/listed", tc.status).forScope("8"))
			start := readValue[time.Time](t, db, "SELECT clock_timestamp()")
			r, err := Run(t.Context(), db.pool, Options{Sources: config, Apply: true})
			misses := map[rowKey]string{}
			if tc.status == 404 {
				rowOK(t, err)
				hits[unscoped] = public
				misses[dependent] = "not found or invisible"
				// One GitHub match still competes with the GitLab project.
				misses[campaign] = "ambiguous repository"
			} else {
				const reason = "github[8] forge error"
				if err == nil || err.Error() != "incomplete forge evidence" || r == nil || !slices.Equal(r.Failures, []string{reason}) {
					t.Fatalf("incomplete route not reported: %+v %v", r, err)
				}
				misses[unscoped], misses[dependent], misses[campaign] = reason, reason, reason
			}
			db.check(t, r, true, decisions{hits, misses})
			db.history(t, start, currentRepo{public, &a, "Acme/Listed", ""}, currentRepo{lab, &c, "acme/listed", ""})
		})
	}
	t.Run("changedSinceRead", func(t *testing.T) {
		db := newIntegrationDB(t)
		first := db.runRow(t, "Acme/Listed", "local", new("7"), nil, nil)
		changed := rowKey{Table: "merge_windows", ID: uuid.New()}
		rowExec(t, db.pool, `INSERT INTO merge_windows(id,repo,base_ref,pr_number,pr_url,installation_id,opened_by,wait_bound_seconds,open_bound_seconds)
			VALUES($1,'acme/listed','main',1,'fake',7,'user',1,1)`, changed.ID)
		f := fakeSources(t, mintReply(ghHost, "7"), reply(ghHost+list1, listed101))
		tr := f.Transport
		f.Transport = sourceTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/installation/repositories" {
				// Same values, fresh xmin after inventory. The earlier run write must roll back.
				rowExec(t, db.pool, "UPDATE merge_windows SET repo=repo WHERE id=$1", changed.ID)
			}
			return tr.RoundTrip(req)
		})
		r, err := Run(t.Context(), db.pool, Options{Sources: f.SourceConfig, Apply: true})
		if err == nil || !strings.Contains(err.Error(), "repeat inventory in an offline window with writers quiescent") {
			t.Fatalf("missing drift retry diagnostic: %v", err)
		}
		db.check(t, r, true, decisions{nil, map[rowKey]string{first: "batch rolled back", changed: "changed since read"}})
		db.history(t, time.Time{})
	})
	for _, name := range []string{"sameAccount", "local", "unknown", "unproven", "crossAccount"} {
		t.Run(name, func(t *testing.T) { testNamespaceMove(t, name) })
	}
}

func testNamespaceMove(t *testing.T, name string) {
	db := newIntegrationDB(t)
	a, b, prior := uuid.New(), uuid.New(), uuid.New()
	var account, owner *uuid.UUID
	if name != "local" {
		account, owner = &a, &a
		rowExec(t, db.pool, `INSERT INTO accounts(id,account_key) VALUES($1,'enterprise'),($2,'other')`, a, b)
		rowExec(t, db.pool, `INSERT INTO installations(id,account_id,installation_ref) VALUES(gen_random_uuid(),$1,'7')`, a)
	}
	if name == "unknown" {
		owner = nil
	}
	if name == "crossAccount" {
		owner = &b
	}
	rowExec(t, db.pool, `INSERT INTO repositories(id,provider,forge_host,forge_repo_id,account_id,display_name)
		VALUES($1,'github','github.com','202',$2,'Prior/Old')`, prior, owner)
	rowExec(t, db.pool, `INSERT INTO repository_names VALUES('github','github.com','prior/old','Prior/Old',$1,'2021-01-01 UTC','2022-01-01 UTC',NULL)`, prior)
	run := db.runRow(t, "prior/old", "local", new("7"), nil, account)
	steps := []sourceReply{mintReply(ghHost, "7"), reply(ghHost+list1, noRepos),
		{target: ghHost + "/repos/prior/old", status: 301, location: by202}, reply(ghHost+by202, repo202)}
	if name == "unproven" {
		steps = append(steps, statusReply(ghHost+appNew, 404))
	} else {
		steps = append(steps, reply(ghHost+appNew, `{"id":7}`), reply(ghHost+by202, repo202))
	}
	f := fakeSources(t, steps...)
	reason := map[string]string{"unknown": "unproven namespace move", "unproven": "unproven installation", "crossAccount": "recorded owner differs"}[name]
	before := db.state(t, reason != "")
	r, err := Run(t.Context(), db.pool, Options{Sources: f.SourceConfig, Apply: true})
	rowOK(t, err)
	db.unchanged(t, before, reason != "")
	if reason != "" {
		db.check(t, r, true, decisions{nil, map[rowKey]string{run: reason}})
		return
	}
	db.check(t, r, true, decisions{map[rowKey]identityKey{run: {"github", "github.com", "202"}}, nil})
	ok := readValue[bool](t, db, `SELECT count(*)=1 FROM repositories r
		JOIN repository_names old ON old.repository_id=r.id AND old.display_name='Prior/Old'
		JOIN repository_names live ON live.repository_id=r.id AND live.display_name='Acme/New'
		WHERE r.id=$1 AND r.account_id IS NOT DISTINCT FROM $2 AND r.display_name=live.display_name
		AND old.first_seen='2021-01-01 UTC' AND old.verified_at='2022-01-01 UTC'
		AND old.superseded_at=live.first_seen AND live.first_seen=live.verified_at AND live.superseded_at IS NULL
		AND (SELECT count(*) FROM repository_names)=2`, prior, owner)
	if !ok {
		t.Error("move did not preserve original UUID, owner and closed history")
	}
}

func TestBackfill_AllTables(t *testing.T) {
	db := newIntegrationDB(t)
	listed := identityKey{"github", "github.com", "101"}
	other := identityKey{"github", "github.com", "202"}
	hits := make(map[rowKey]identityKey)
	// Register expected PKs at insertion, independently of the scan.
	id := func(table string, target identityKey) uuid.UUID {
		k := rowKey{Table: table, ID: uuid.New()}
		hits[k] = target
		return k.ID
	}
	run := db.runRow(t, "Acme/Listed", "local", new("7"), nil, nil)
	hits[run] = listed
	rowExec(t, db.pool, `INSERT INTO audit_entries(id,run_id,category,payload,entry_hash)
		VALUES(gen_random_uuid(),$1,'fixture','{"repo":"Acme/Listed"}','hash')`, run.ID)
	rowExec(t, db.pool, `INSERT INTO campaigns(id,repo,epic_ref) VALUES($1,'acme/new','issue:1')`, id("campaigns", other))
	rowExec(t, db.pool, `INSERT INTO refinement_drafts(id,session_id,brief,draft,repo)
		VALUES($1,$1,'brief','{}','ACME/NEW')`, id("refinement_drafts", other))
	draft := seedFiling(t, db.pool, nil, nil, nil)
	hits[rowKey{Table: "refinement_filing_sessions", ID: draft}] = listed
	rowExec(t, db.pool, `INSERT INTO repo_acl_entries(id,provider,subject,repo,permission)
		VALUES($1,'github','user','Acme/Listed','read')`, id("repo_acl_entries", listed))
	rowExec(t, db.pool, rowDecisionSQL, 1, run.ID, nil, "acme/LISTED")
	hits[rowKey{Table: "decision_index", Sequence: 1}] = listed
	rowExec(t, db.pool, `INSERT INTO captain_read_watermarks(id,captain_subject,repo,sequence)
		VALUES($1,'captain','Acme/New',2)`, id("captain_read_watermarks", other))
	rowExec(t, db.pool, rowCrewSQL, 3, "ACME/Listed", nil, "", "")
	rowExec(t, db.pool, rowCrewSQL, 4, "", run.ID, "", "")
	hits[rowKey{Table: "crew_messages", Sequence: 3}] = listed
	rowExec(t, db.pool, `INSERT INTO user_report_cursors(id,repo,source,cursor_at)
		VALUES($1,'Acme/New','fixture',now())`, id("user_report_cursors", other))
	rowExec(t, db.pool, `INSERT INTO alert_incidents(source_id,repo,fingerprint,claim_token,run_id)
		VALUES('s','acme/listed','x',gen_random_uuid(),$1)`, run.ID)
	hits[rowKey{Table: "alert_incidents", Incident: [3]string{"s", "acme/listed", "x"}}] = listed
	rowExec(t, db.pool, `INSERT INTO merge_candidate_queue_entries(id,run_id,repo,base_ref,state,anchored_head_sha)
		VALUES($1,$2,'ACME/LISTED','main','held','sha')`, id("merge_candidate_queue_entries", listed), run.ID)
	job := uuid.New()
	rowExec(t, db.pool, `INSERT INTO specialist_jobs(id,kind,state,requester_seat,requester_actor_kind,requester_subject,
		subject_run_id,subject_repo,inputs,requested_sequence) VALUES
		($1,'inventory','queued','operator','user','me',$3,'acme/new','{}',5),
		($2,'inventory','queued','operator','user','me',$3,NULL,'{}',6)`, id("specialist_jobs", other), job, run.ID)
	rowExec(t, db.pool, `INSERT INTO merge_queue_trains(id,repo,base_ref)
		VALUES($1,'acme/new','main')`, id("merge_queue_trains", other))
	rowExec(t, db.pool, `INSERT INTO merge_queue_verdicts(id,repo,verify_config,predecessor_tree_sha,candidate_tree_sha,outcome)
		VALUES($1,'ACME/New','verify','prior','candidate','passed')`, id("merge_queue_verdicts", other))
	rowExec(t, db.pool, `INSERT INTO watch_seats(id,repository,generation,grants,token_id,attached_by,captain_subject,
		captain_sequence,unproven,proof_basis,retired_at,retired_reason) VALUES
		($1,'acme/listed',1,'{all_stop}',gen_random_uuid(),'one','captain',1,false,'fixture',now(),'retired_by_human'),
		($2,'acme/listed',2,'{}',gen_random_uuid(),'two','captain',2,true,'fixture',NULL,NULL)`,
		id("watch_seats", listed), id("watch_seats", listed))
	rowExec(t, db.pool, `INSERT INTO merge_base_occupancies(run_id,repo,base_ref,path,head_sha,claimed_at)
		VALUES($1,'acme/LISTED','main','inline','sha',now())`, run.ID)
	hits[rowKey{Table: "merge_base_occupancies", ID: run.ID}] = listed
	rowExec(t, db.pool, `INSERT INTO merge_windows(id,repo,base_ref,pr_number,pr_url,installation_id,opened_by,wait_bound_seconds,open_bound_seconds)
		VALUES($1,'Acme/New','main',1,'fake',7,'user',1,1)`, id("merge_windows", other))
	rowExec(t, db.pool, `INSERT INTO captain_requests(raised_sequence,raised_entry_hash,kind,number,repository,raised_by_subject,state,raised_at,last_applied_sequence)
		VALUES(7,'hash','decision',1,'Acme/Listed','captain','open',now(),7)`)
	hits[rowKey{Table: "captain_requests", Sequence: 7}] = listed
	rowExec(t, db.pool, `INSERT INTO merge_queue_external_advances(id,repo,base_ref,observed_tip_sha,pushed_commit_sha,attribution,attribution_basis)
		VALUES($1,'Acme/New','main','tip','sha','external','fixture')`, id("merge_queue_external_advances", other))
	misses := map[rowKey]string{
		{Table: "refinement_drafts", ID: draft}: "no repository text",
		{Table: "crew_messages", Sequence: 4}:   "no repository text",
		{Table: "specialist_jobs", ID: job}:     "no repository text",
	}
	const list = `{"total_count":2,"repositories":[` + repo101 + "," + repo202 + `]}`
	f := fakeSources(t, mintReply(ghHost, "7"), reply(ghHost+list1, list))
	before := db.state(t, false)
	start := readValue[time.Time](t, db, "SELECT clock_timestamp()")
	r, err := Run(t.Context(), db.pool, Options{Sources: f.SourceConfig, Apply: true})
	rowOK(t, err)
	db.check(t, r, true, decisions{hits, misses})
	db.history(t, start, currentRepo{listed, nil, "Acme/Listed", ""}, currentRepo{other, nil, "Acme/New", ""})
	db.unchanged(t, before, false)
	totals := r.Totals()
	if len(totals) != len(tables()) {
		t.Fatalf("reported %d tables, want %d", len(totals), len(tables()))
	}
	for _, total := range totals {
		wantHits, wantExcluded := 1, 0
		switch total.Table {
		case "watch_seats":
			wantHits = 2
		case "refinement_drafts", "crew_messages", "specialist_jobs":
			wantExcluded = 1
		}
		if total.Resolved != wantHits || total.Unresolved != wantExcluded || total.Excluded != wantExcluded || total.Absent != 0 {
			t.Errorf("unexpected inventory totals %+v", total)
		}
	}
}

func TestBackfill_ContradictoryLookup(t *testing.T) {
	for _, change := range []string{"name", "creation"} {
		t.Run(change, func(t *testing.T) {
			db := newIntegrationDB(t)
			run := func(name string) rowKey { return db.runRow(t, name, "local", new("7"), nil, nil) }
			alias := "acme/old"
			fresh := strings.Replace(repo202, "New", "Changed", 1)
			if change == "creation" {
				alias = "acme/before" // sort the failed lookup ahead of the list hit
				fresh = strings.Replace(repo202, "2020", "2021", 1)
			}
			listed, old, independent := run("acme/new"), run(alias), run("acme/listed")
			list := `{"total_count":2,"repositories":[` + repo202 + "," + repo101 + "]}"
			f := fakeSources(t, mintReply(ghHost, "7"), reply(ghHost+list1, list),
				sourceReply{target: ghHost + "/repos/" + alias, status: 301, location: by202},
				reply(ghHost+by202, repo202), reply(ghHost+appNew, `{"id":7}`), reply(ghHost+by202, fresh))
			start := readValue[time.Time](t, db, "SELECT clock_timestamp()")
			r, err := Run(t.Context(), db.pool, Options{Sources: f.SourceConfig, Apply: true})
			const reason = "inconsistent repository identity"
			const failure = "github[7] " + reason
			if err == nil || err.Error() != "incomplete forge evidence" || r == nil || !slices.Equal(r.Failures, []string{failure}) {
				t.Fatalf("lost source failure: %+v %v", r, err)
			}
			id := identityKey{"github", "github.com", "101"}
			db.check(t, r, true, decisions{map[rowKey]identityKey{independent: id}, map[rowKey]string{listed: reason, old: failure}})
			db.history(t, start, currentRepo{id, nil, "Acme/Listed", ""})
		})
	}
}

func TestBackfill_CompetingLookup(t *testing.T) {
	const other = `{"id":303,"full_name":"Acme/Other","created_at":"2020-01-01T00:00:00Z"}`
	const list = `{"total_count":3,"repositories":[` + repo101 + "," + repo202 + "," + other + "]}"
	const reason = "inconsistent repository identity"
	const failure = "github[7] " + reason
	// Lists are always fetched first. The resolver visits each scope's
	// listing and lookups together, in installation order.
	for _, tc := range []struct{ order, listedRef string }{{"listFirst", "7"}, {"conflictFirst", "8"}} {
		t.Run(tc.order, func(t *testing.T) {
			db := newIntegrationDB(t)
			run := func(name string) rowKey { return db.runRow(t, name, "local", &tc.listedRef, nil, nil) }
			id := identityKey{"github", "github.com", "303"}
			want := decisions{map[rowKey]identityKey{run("acme/other"): id}, map[rowKey]string{
				run("acme/listed"): "ambiguous repository",
				run("acme/zulu"):   "ambiguous repository",
				run("acme/new"):    reason,
				db.runRow(t, "acme/old", "local", new("7"), nil, nil): failure,
			}}
			steps := []sourceReply{mintReply(ghHost, "7")}
			if tc.listedRef == "8" {
				steps = append(steps, reply(ghHost+list1, noRepos), mintReply(ghHost, "8"))
			}
			steps = append(steps, reply(ghHost+list1, list).forScope(tc.listedRef),
				sourceReply{target: ghHost + "/repos/acme/old", status: 301, location: by202},
				reply(ghHost+by202, repo202), reply(ghHost+appNew, `{"id":7}`),
				reply(ghHost+by202, strings.Replace(repo202, "New", "Listed", 1)),
				sourceReply{target: ghHost + "/repos/acme/zulu", scope: tc.listedRef, status: 301, location: "/repositories/101"},
				reply(ghHost+"/repositories/101", repo101).forScope(tc.listedRef),
				reply(ghHost+"/repos/Acme/Listed/installation", `{"id":`+tc.listedRef+"}"),
				reply(ghHost+"/repositories/101", repo101).forScope(tc.listedRef))
			check := func(apply bool) {
				t.Helper()
				r, err := Run(t.Context(), db.pool, Options{Sources: fakeSources(t, steps...).SourceConfig, Apply: apply})
				if err == nil || err.Error() != "incomplete forge evidence" || r == nil || !slices.Equal(r.Failures, []string{failure}) {
					t.Fatalf("lost source failure: %+v %v", r, err)
				}
				db.check(t, r, apply, want)
			}
			before := db.state(t, true)
			check(false)
			db.unchanged(t, before, true)
			start := readValue[time.Time](t, db, "SELECT clock_timestamp()")
			check(true)
			db.history(t, start, currentRepo{id, nil, "Acme/Other", ""})
			applied := db.state(t, true)
			want.hits = nil
			check(true)
			db.unchanged(t, applied, true)
		})
	}
}

func TestBackfill_CompetingLookupScope(t *testing.T) {
	f := fakeSources(t, mintReply(ghHost, "7"), reply(ghHost+list1, noRepos),
		sourceReply{target: ghHost + "/repos/acme/old", status: 301, location: by202},
		reply(ghHost+by202, repo202), reply(ghHost+appNew, `{"id":7}`),
		reply(ghHost+by202, strings.Replace(repo202, "New", "Listed", 1)))
	conflict := f.collect(t, inventory{Rows: []observation{sourceRow("acme/old", "7")}})[0]
	for _, tc := range []struct {
		name, ref, spelling, prior, reason string
		id                                 identityKey
	}{
		{"firstRead", "8", "Acme/New", "", "ambiguous repository", forgeID},
		{"lookupAlias", "8", "Acme/Old", "", "ambiguous repository", forgeID},
		{"priorName", "8", "Acme/Current", "ACME/LISTED", "repository name reused", forgeID},
		{"otherHost", "8", "Acme/Listed", "", "", identityKey{"github", "ghe.example", "101"}},
		{"otherProvider", "gitlab:101", "Acme/Listed", "", "", identityKey{"gitlab", "github.com", "101"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixture()
			if tc.prior != "" {
				s.prior(nil, tc.prior)
			}
			row := legacy(1)
			row.Ref, row.Repo = &tc.ref, &tc.spelling
			sc := routeFact(tc.ref, nil, tc.id)
			sc.ByName = map[string]sourceFact{foldName(tc.spelling): {Identity: tc.id, DisplayName: tc.spelling, Proven: true, CreatedAt: birth}}
			r := newResolver(s.before, []scopeEvidence{conflict, sc})
			if p, reason := r.decide(row, nil, ""); reason != tc.reason || p.Identity != tc.id {
				t.Fatalf("decision %+v %q, want %+v %q (see repoidentity/README.md Proof for one key)", p, reason, tc.id, tc.reason)
			}
		})
	}
}
