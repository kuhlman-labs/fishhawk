package repoidentity

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	db "github.com/kuhlman-labs/fishhawk/backend/internal/repoidentity/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

const testRoot = "https://ghe.example:9443/api/v3"

type storeFixture struct {
	rowFixture
	store
	run uuid.UUID
}

func newStoreFixture(t *testing.T, tenant bool) storeFixture {
	t.Helper()
	r := newRowFixture(t)
	f := storeFixture{r, store{pool: r.db, githubBase: testRoot}, uuid.New()}
	var account *uuid.UUID
	if tenant {
		account = &f.a
		f.register(t)
	}
	rowExec(t, f.db, rowRunSQL, f.run, "local", "7", nil, account, nil)
	return f
}

func (f storeFixture) register(t *testing.T) {
	t.Helper()
	rowExec(t, f.db, `INSERT INTO installations(id,account_id,installation_ref,forge_base_url,oauth_base_url)
		VALUES(gen_random_uuid(),$1,'7',$2,'https://login.example')`, f.a, testRoot)
}

func (f storeFixture) inventory(t *testing.T) inventory {
	t.Helper()
	snap, err := f.snapshot(t.Context())
	rowOK(t, err)
	return snap
}

func proposed(o observation) binding {
	key := identityKey{"github", "ghe.example:9443", "202"}
	return binding{o.Key, key, &bindingProof{Identity: key, Scope: forge.FromRef("7"), Endpoint: testRoot,
		AccountID: o.effectiveHints().AccountID, DisplayName: "Acme/Listed"}}
}

func (f storeFixture) assertClean(t *testing.T) {
	t.Helper()
	var dirty bool
	rowOK(t, f.read.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM runs WHERE repository_id IS NOT NULL)
		OR EXISTS(SELECT FROM repositories WHERE forge_repo_id='202')
		OR EXISTS(SELECT FROM repository_names WHERE forge_host='ghe.example:9443')`).Scan(&dirty))
	if dirty {
		t.Fatal("partial binding persisted")
	}
}

func (f storeFixture) refused(t *testing.T, snap inventory, want error, batch ...binding) {
	t.Helper()
	r, err := f.store.apply(t.Context(), snap, batch)
	if !errors.Is(err, want) {
		t.Errorf("want %v, got %v", want, err)
	}
	if len(r.Bound) != 0 || r.ReadbackErr != nil || len(r.Remaining) == 0 {
		t.Errorf("missing rollback inventory or provisional success: %+v", r)
	}
	f.assertClean(t)
}

func TestStore_PreflightRefusesRLSSubjectRole(t *testing.T) {
	f := newStoreFixture(t, true)
	local := uuid.New()
	rowExec(t, f.db, rowRunSQL, local, "local", "7", nil, nil, nil)
	rowExec(t, f.db, seedNames)
	role := pgx.Identifier{"inventory_" + uuid.NewString()}.Sanitize()
	rowExec(t, f.db, "CREATE ROLE "+role+" NOSUPERUSER NOBYPASSRLS; GRANT "+role+" TO CURRENT_USER")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), timescale.D(10*time.Second))
		defer cancel()
		_, err := f.db.Exec(ctx, "DROP OWNED BY "+role+"; DROP ROLE "+role)
		rowOK(t, err)
	})
	rowExec(t, f.db, "GRANT USAGE ON SCHEMA public TO "+role+"; GRANT SELECT ON ALL TABLES IN SCHEMA public TO "+role)
	cfg := f.db.Config()
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE "+role)
		return err
	}
	probe, err := pgxpool.NewWithConfig(t.Context(), cfg)
	rowOK(t, err)
	t.Cleanup(probe.Close)
	var partial bool
	rowOK(t, probe.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM runs)=1 AND EXISTS(SELECT FROM runs WHERE id=$1)
		AND NOT EXISTS(SELECT FROM repositories) AND NOT EXISTS(SELECT FROM repository_names)`, local).Scan(&partial))
	if !partial || len(f.inventory(t).Claims) != 2 {
		t.Fatal("probe did not have partial visibility")
	}
	// Both modes start with this read-only inventory, before any source or write.
	for _, mode := range []string{"preview", "apply"} {
		t.Run(mode, func(t *testing.T) {
			got, err := (store{pool: probe}).snapshot(t.Context())
			if !errors.Is(err, errVisibility) || !strings.Contains(err.Error(), "BYPASSRLS") || len(got.Rows) != 0 {
				t.Errorf("partial inventory released: rows=%d err=%v", len(got.Rows), err)
			}
		})
	}
	f.assertClean(t)
}

func TestStore_ApplyRefusesReregisteredInstallation(t *testing.T) {
	for name, change := range map[string]string{
		"owner":              "UPDATE installations SET account_id=(SELECT id FROM accounts WHERE account_key='b')",
		"ref":                "UPDATE installations SET installation_ref='8'",
		"base":               "UPDATE installations SET forge_base_url='https://other.example'",
		"oauth":              "UPDATE installations SET oauth_base_url=NULL",
		"path":               "UPDATE installations SET project_path='acme/repo'",
		"added":              "INSERT INTO installations(id,account_id,installation_ref) SELECT gen_random_uuid(),account_id,'8' FROM installations",
		"deleted":            "DELETE FROM installations",
		"alias":              "INSERT INTO installations(id,account_id,installation_ref) SELECT gen_random_uuid(),account_id,'07' FROM installations",
		"localNowRegistered": "",
		"account":            "UPDATE accounts SET account_key='third' WHERE account_key='b'",
		"accountABA":         "ALTER TABLE accounts DISABLE TRIGGER accounts_set_updated_at; UPDATE accounts SET account_key='tmp' WHERE account_key='b'; UPDATE accounts SET account_key='b' WHERE account_key='tmp'; ALTER TABLE accounts ENABLE TRIGGER accounts_set_updated_at",
		"ABA":                "ALTER TABLE installations DISABLE TRIGGER installations_set_updated_at; UPDATE installations SET installation_ref='8'; UPDATE installations SET installation_ref='7'; ALTER TABLE installations ENABLE TRIGGER installations_set_updated_at",
		"sameValuesReinsert": "CREATE TEMP TABLE saved AS TABLE installations; DELETE FROM installations; INSERT INTO installations SELECT * FROM saved",
	} {
		t.Run(name, func(t *testing.T) {
			f := newStoreFixture(t, change != "")
			before := f.inventory(t)
			if change == "" {
				f.register(t)
			} else {
				rowExec(t, f.db, change)
			}
			now := f.inventory(t)
			switch name {
			case "ABA", "sameValuesReinsert":
				was, is := before.Installations[0], now.Installations[0]
				if was.Version == is.Version {
					t.Fatal("installation xmin unchanged")
				}
				is.Version = was.Version
				if !reflect.DeepEqual(is, was) {
					t.Fatal("installation values changed")
				}
			case "accountABA":
				for i, a := range before.Accounts {
					if a.AccountKey == "b" {
						b := now.Accounts[i]
						if a.Version == b.Version {
							t.Fatal("account xmin unchanged")
						}
						b.Version = a.Version
						if a != b {
							t.Fatal("account values changed")
						}
					}
				}
			}
			if err := f.checkRegistrations(t.Context(), before.registrations); !errors.Is(err, errRegistrations) {
				t.Errorf("preview released stale registration: %v", err)
			}
			f.refused(t, before, errRegistrations, proposed(before.Rows[0]))
		})
	}
}

const seedNames = `INSERT INTO repository_names SELECT provider,forge_host,lower(display_name),display_name,id,
	'2020-01-01 UTC','2021-01-01 UTC',NULL FROM repositories`

func TestStore_ApplyClaimRace(t *testing.T) {
	for name, change := range map[string]string{
		"newLive":       "UPDATE repository_names SET superseded_at=now(); " + seedNames,
		"newHistorical": `INSERT INTO repository_names SELECT provider,forge_host,'a/old','A/Old',id,now(),now(),now() FROM repositories`,
		"renamed":       "UPDATE repositories SET display_name='Acme/Renamed'",
		"ownerChange":   "UPDATE repositories SET account_id=(SELECT id FROM accounts LIMIT 1)",
		"ABA":           "UPDATE repository_names SET verified_at=now(); UPDATE repository_names SET verified_at='2021-01-01 UTC'",
		"identityABA":   "UPDATE repositories SET display_name=lower(display_name); UPDATE repositories SET display_name=initcap(display_name)",
	} {
		t.Run(name, func(t *testing.T) {
			f := newStoreFixture(t, true)
			rowExec(t, f.db, seedNames)
			before := f.inventory(t)
			rowExec(t, f.db, change)
			f.refused(t, before, errHistory, proposed(before.Rows[0]))
		})
	}
}

func TestStore_TenantProof(t *testing.T) {
	for name, alter := range map[string]func(*binding, storeFixture){
		"missing":       func(b *binding, _ storeFixture) { b.Proof = nil },
		"otherAccount":  func(b *binding, f storeFixture) { b.Proof.AccountID = &f.b },
		"otherRef":      func(b *binding, _ storeFixture) { b.Proof.Scope = forge.FromRef("8") },
		"otherHost":     func(b *binding, _ storeFixture) { b.Proof.Identity.Host = "ghe.example"; b.Identity = b.Proof.Identity },
		"otherID":       func(b *binding, _ storeFixture) { b.Identity.ForgeRepoID = "7" },
		"otherEndpoint": func(b *binding, _ storeFixture) { b.Proof.Endpoint += "/other" },
		"emptyScope":    func(b *binding, _ storeFixture) { b.Proof.Scope = forge.CredentialScope{} },
		"wrongProvider": func(b *binding, _ storeFixture) { b.Identity.Provider = "gitlab"; b.Proof.Identity = b.Identity },
		"unregistered":  func(_ *binding, _ storeFixture) {},
		"unproven":      func(b *binding, _ storeFixture) { b.Proof.DisplayName = "Other/New" },
		"enrichMove": func(b *binding, _ storeFixture) {
			b.Proof.DisplayName = "Other/New"
			b.Proof.SameAccountMove = true
			b.Proof.Enrich = true
		},
		"crossAccount": func(b *binding, f storeFixture) {
			b.Proof.DisplayName = "Other/New"
			b.Proof.SameAccountMove = true
			b.Proof.AccountID = &f.b
		},
		"unknown": func(b *binding, _ storeFixture) { b.Proof.AccountID = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := newStoreFixture(t, true)
			switch name {
			case "unregistered", "unknown":
				rowExec(t, f.db, "DELETE FROM installations")
			case "crossAccount":
				rowExec(t, f.db, "UPDATE installations SET account_id=$1", f.b)
			case "otherRef":
				rowExec(t, f.db, "UPDATE installations SET installation_ref='8'")
			}
			before := f.inventory(t)
			b := proposed(before.Rows[0])
			alter(&b, f)
			f.refused(t, before, errProof, b)
		})
	}
}

func TestStore_Locks(t *testing.T) {
	for name, update := range map[string]string{
		"registration": "UPDATE installations SET project_path='changed'",
		"account":      "UPDATE accounts SET display_name='changed'",
		"claim":        "UPDATE repository_names SET verified_at=now()",
		"identity":     "UPDATE repositories SET display_name='Acme/Changed'",
		"parent":       "UPDATE runs SET repo='Acme/Changed'",
	} {
		t.Run(name, func(t *testing.T) {
			f := newStoreFixture(t, true)
			rowExec(t, f.db, seedNames)
			rowExec(t, f.db, "UPDATE runs SET repository_id=$1", f.target)
			rowExec(t, f.db, rowDecisionSQL, 1, f.run, f.a, "Acme/Listed")
			child := f.inventory(t).Rows[0]
			ctx, cancel := context.WithTimeout(t.Context(), timescale.D(10*time.Second))
			defer cancel()
			tx, err := f.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
			rowOK(t, err)
			defer tx.Rollback(ctx)
			rowOK(t, lockCatalog(ctx, db.New(tx)))
			if name == "parent" {
				_, err = bindRow(ctx, tx, child, f.target, nil)
				rowOK(t, err)
			}
			// Both operations above are synchronous. The contender starts
			// only after the holder has returned, but before its rollback.
			_, err = f.read.Exec(ctx, fmt.Sprintf("SET lock_timeout='%dms'", timescale.D(100*time.Millisecond).Milliseconds()))
			rowOK(t, err)
			_, err = f.read.Exec(ctx, update)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
				t.Errorf("writer escaped lock: %v", err)
			}
			rowOK(t, tx.Rollback(ctx))
			tag, err := f.read.Exec(ctx, update)
			rowOK(t, err)
			if tag.RowsAffected() == 0 {
				t.Fatal("no row after release")
			}
		})
	}
}

func TestStore_ApplyLockTimeout(t *testing.T) {
	f := newStoreFixture(t, true)
	before := f.inventory(t)
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(12*time.Second))
	defer cancel()
	tx, err := f.db.Begin(ctx)
	rowOK(t, err)
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, "UPDATE installations SET project_path='hold'")
	rowOK(t, err)
	r, err := f.store.apply(ctx, before, []binding{proposed(before.Rows[0])})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" || !strings.Contains(err.Error(), "quiescent") || len(r.Remaining) != 1 {
		t.Errorf("want lock_timeout 55P03 and retry inventory, got %v", err)
	}
	f.assertClean(t)
}

func TestStore_ApplyAtomic(t *testing.T) {
	for _, name := range []string{"zeroReturning", "lateFault", "rollback", "changedParent", "parentFirst", "changedReturning", "changedOwner", "changedID", "changedLive", "changedCase", "noIdentity", "noClaim"} {
		t.Run(name, func(t *testing.T) {
			f := newStoreFixture(t, true)
			rowExec(t, f.db, rowDecisionSQL, 1, f.run, f.a, "Acme/Listed")
			before := f.inventory(t)
			parent, child := proposed(before.Rows[0]), proposed(before.Rows[1])
			// A row arriving between collection and apply is never targeted.
			late := uuid.New()
			rowExec(t, f.db, rowRunSQL, late, "local", "7", nil, f.a, nil)
			want := errRowChanged
			switch name {
			case "zeroReturning":
				rowExec(t, f.db, `UPDATE decision_index SET repo='Acme/Other'`)
			case "lateFault":
				rowExec(t, f.db, `ALTER TABLE decision_index ADD CHECK (repository_id IS NULL)`)
			case "rollback":
				child.Proof = nil
				want = errProof
			case "changedParent":
				rowExec(t, f.db, `UPDATE runs SET repo='Acme/Other'`)
			case "changedReturning", "changedOwner", "changedID", "changedLive", "changedCase", "noIdentity", "noClaim":
				table := "repositories"
				body := "NEW.display_name := 'Acme/Mismatch'; RETURN NEW;"
				switch name {
				case "changedOwner":
					body = "NEW.account_id := NULL; RETURN NEW;"
				case "changedID":
					body = "NEW.forge_repo_id := '303'; RETURN NEW;"
				case "changedCase":
					table = "repository_names"
					body = "NEW.display_name := lower(NEW.display_name); RETURN NEW;"
				case "changedLive", "noClaim":
					table = "repository_names"
					body = "NEW.superseded_at := now(); RETURN NEW;"
				}
				if strings.HasPrefix(name, "no") {
					body = "RETURN NULL;"
				}
				rowExec(t, f.db, `CREATE FUNCTION disrupt() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN `+body+` END $$;
					CREATE TRIGGER disrupt BEFORE INSERT ON `+table+` FOR EACH ROW EXECUTE FUNCTION disrupt()`)
				want = errConflict
			case "parentFirst":
				r, err := f.store.apply(t.Context(), before, []binding{child, parent})
				rowOK(t, err)
				if len(r.Bound) != 2 || len(r.Remaining) != 1 || r.Remaining[0].Key.ID != late {
					t.Fatal("wrong parent or late row inventory")
				}
				id := r.Bound[parent.Key].RepositoryID
				f.check(t, &id, "SELECT repository_id FROM runs WHERE id=$1", f.run)
				f.check(t, &id, "SELECT repository_id FROM decision_index")
				f.check(t, nil, "SELECT repository_id FROM runs WHERE id=$1", late)
				return
			}
			r, err := f.store.apply(t.Context(), before, []binding{parent, child})
			if name == "lateFault" {
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
					t.Errorf("want late check violation got %v", err)
				}
			} else if !errors.Is(err, want) {
				t.Errorf("want %v got %v", want, err)
			}
			if r.Failed.Table == "" || len(r.Bound) != 0 || len(r.Remaining) != 3 || r.ReadbackErr != nil {
				t.Errorf("rollback report lost late row or failure: %+v", r)
			}
			f.check(t, nil, "SELECT repository_id FROM decision_index")
			f.assertClean(t)
		})
	}
}

func TestStore_UpsertRepositoryNeverMovesOwner(t *testing.T) {
	for _, name := range []string{"AtoB", "AtoNull", "nullWithoutProof", "nullProven", "same"} {
		t.Run(name, func(t *testing.T) {
			f := newRowFixture(t)
			var prior, next *uuid.UUID
			prior, next = &f.a, &f.b
			switch name {
			case "AtoNull":
				next = nil
			case "nullWithoutProof", "nullProven":
				prior = nil
			case "same":
				next = prior
			}
			rowExec(t, f.db, "UPDATE repositories SET account_id=$1 WHERE id=$2", prior, f.target)
			tx, err := f.db.Begin(t.Context())
			rowOK(t, err)
			defer tx.Rollback(t.Context())
			got, err := db.New(tx).UpsertRepository(t.Context(), db.UpsertRepositoryParams{
				Provider: "github", ForgeHost: "github.com", ForgeRepoID: "1", DisplayName: "Acme/New", AccountID: next, Enrich: name != "nullWithoutProof",
			})
			rowOK(t, tx.Commit(t.Context()))
			display := "Acme/Listed"
			if name == "nullProven" || name == "same" {
				rowOK(t, err)
				display = "Acme/New"
				prior = next
				if got.ID != f.target {
					t.Error("identity changed")
				}
			} else if !errors.Is(err, pgx.ErrNoRows) {
				t.Errorf("owner write accepted: %v", err)
			}
			f.check(t, prior, "SELECT account_id FROM repositories WHERE id=$1", f.target)
			var stored string
			rowOK(t, f.read.QueryRow(t.Context(), "SELECT display_name FROM repositories WHERE id=$1", f.target).Scan(&stored))
			if stored != display {
				t.Errorf("stored display %q", stored)
			}
		})
	}
}

func TestStore_UpsertLiveNameRefusesOtherRepository(t *testing.T) {
	f := newRowFixture(t)
	rowExec(t, f.db, seedNames+" WHERE id=$1", f.target)
	tx, err := f.db.Begin(t.Context())
	rowOK(t, err)
	defer tx.Rollback(t.Context())
	_, err = db.New(tx).UpsertLiveName(t.Context(), db.UpsertLiveNameParams{
		Provider: "github", ForgeHost: "github.com", NameFolded: "acme/listed", DisplayName: "ACME/listed", RepositoryID: f.other,
	})
	rowOK(t, tx.Commit(t.Context()))
	var untouched bool
	rowOK(t, f.read.QueryRow(t.Context(), `SELECT repository_id=$1 AND display_name='Acme/Listed'
		AND first_seen='2020-01-01 UTC' AND verified_at='2021-01-01 UTC' FROM repository_names`, f.target).Scan(&untouched))
	if !errors.Is(err, pgx.ErrNoRows) || !untouched {
		t.Errorf("live claim overwritten: %v", err)
	}
}

func TestStore_ApplyRenameRefreshesDisplayName(t *testing.T) {
	for _, name := range []string{"case", "rename", "redirect", "oldHistory", "otherClaim", "tenantMove", "localMove", "localUnknown", "priorNamespace", "enrichment", "unprovenOwner"} {
		t.Run(name, func(t *testing.T) {
			local := strings.HasPrefix(name, "local")
			f := newStoreFixture(t, !local)
			rowExec(t, f.db, seedNames+" WHERE id=$1", f.other)
			var owner *uuid.UUID
			if !local && name != "enrichment" && name != "unprovenOwner" {
				owner = &f.a
			}
			old := "Acme/Listed"
			if name == "priorNamespace" {
				old = "Former/Listed"
			}
			rowExec(t, f.db, `INSERT INTO repositories(id,provider,forge_host,forge_repo_id,account_id,display_name)
				VALUES($1,'github','ghe.example:9443','202',$2,$3)`, uuid.New(), owner, old)
			if name == "otherClaim" {
				rowExec(t, f.db, `INSERT INTO repositories(provider,forge_host,forge_repo_id,display_name) VALUES('github','ghe.example:9443','203','Acme/New')`)
			}
			if name != "redirect" {
				rowExec(t, f.db, seedNames+" WHERE forge_host='ghe.example:9443'")
			}
			if name == "oldHistory" {
				rowExec(t, f.db, "UPDATE repository_names SET superseded_at='2022-01-01 UTC' WHERE forge_host='ghe.example:9443'")
			}
			before := f.inventory(t)
			b := proposed(before.Rows[0])
			b.Proof.DisplayName = "Acme/New"
			switch name {
			case "case":
				b.Proof.DisplayName = "ACME/LISTED"
			case "tenantMove", "localMove", "localUnknown":
				b.Proof.DisplayName = "NewOrg/Listed"
				b.Proof.SameAccountMove = name != "localUnknown"
			case "enrichment":
				b.Proof.Enrich = true
			}
			r, err := f.store.apply(t.Context(), before, []binding{b})
			if name == "otherClaim" || name == "unprovenOwner" || name == "localUnknown" || name == "priorNamespace" {
				want := errConflict
				if name == "localUnknown" || name == "priorNamespace" {
					want = errProof
				}
				if !errors.Is(err, want) {
					t.Errorf("wrong rename refusal: %v", err)
				}
				f.check(t, nil, "SELECT repository_id FROM runs")
				if !reflect.DeepEqual(before, f.inventory(t)) {
					t.Fatal("refusal changed history")
				}
				return
			}
			rowOK(t, err)
			id := r.Bound[b.Key].RepositoryID
			f.check(t, &id, "SELECT repository_id FROM runs")
			f.check(t, b.Proof.AccountID, "SELECT account_id FROM repositories WHERE id=$1", id)
			f.check(t, b.Proof.AccountID, "SELECT account_id FROM runs")
			var exact bool
			rowOK(t, f.read.QueryRow(t.Context(), `SELECT r.display_name=$2 AND n.display_name=$2 AND n.name_folded=lower($2)
				AND n.verified_at>'2021-01-01 UTC' AND (CASE WHEN $3 THEN n.first_seen='2020-01-01 UTC' ELSE n.first_seen=n.verified_at END)
				FROM repositories r JOIN repository_names n ON n.repository_id=r.id WHERE r.id=$1 AND n.superseded_at IS NULL`,
				id, b.Proof.DisplayName, name == "case").Scan(&exact))
			if !exact {
				t.Error("wrong live interval or case")
			}
			rowOK(t, f.read.QueryRow(t.Context(), `SELECT superseded_at IS NULL AND verified_at='2021-01-01 UTC' FROM repository_names WHERE repository_id=$1`, f.other).Scan(&exact))
			if !exact {
				t.Error("unrelated claim changed")
			}
			var closed int
			rowOK(t, f.read.QueryRow(t.Context(), `SELECT count(*) FROM repository_names WHERE repository_id=$1 AND superseded_at IS NOT NULL`, id).Scan(&closed))
			if name == "case" {
				if closed != 0 {
					t.Error("case change closed interval")
				}
				return
			}
			if closed != 1 {
				t.Fatalf("closed aliases=%d", closed)
			}
			rowOK(t, f.read.QueryRow(t.Context(), `SELECT display_name='Acme/Listed' AND name_folded='acme/listed' AND
				CASE WHEN $2 THEN first_seen=verified_at AND verified_at=superseded_at
				ELSE first_seen='2020-01-01 UTC' AND verified_at='2021-01-01 UTC' AND
					CASE WHEN $3 THEN superseded_at='2022-01-01 UTC' ELSE superseded_at=(SELECT first_seen FROM repository_names WHERE repository_id=$1 AND superseded_at IS NULL) END END
				FROM repository_names WHERE repository_id=$1 AND superseded_at IS NOT NULL`, id, name == "redirect", name == "oldHistory").Scan(&exact))
			if !exact {
				t.Error("wrong alias interval")
			}
		})
	}
}

func TestStore_ApplyPreservesUpdatedAt(t *testing.T) {
	f := newStoreFixture(t, true)
	before := f.inventory(t)
	var original, updated time.Time
	rowOK(t, f.read.QueryRow(t.Context(), "SELECT updated_at FROM runs").Scan(&original))
	r, err := f.store.apply(t.Context(), before, []binding{proposed(before.Rows[0])})
	rowOK(t, err)
	var version string
	rowOK(t, f.read.QueryRow(t.Context(), "SELECT updated_at,xmin::text FROM runs").Scan(&updated, &version))
	if !original.Equal(updated) || version == before.Rows[0].Version || version != r.Bound[before.Rows[0].Key].Version {
		t.Fatal("binding changed clock or lost version")
	}
}

func TestStore_ApplyIdempotentRetry(t *testing.T) {
	f := newStoreFixture(t, true)
	before := f.inventory(t)
	rowOK(t, f.checkRegistrations(t.Context(), before.registrations))
	b := proposed(before.Rows[0])
	b.Proof.DisplayName = "Acme/New"
	_, err := f.store.apply(t.Context(), before, []binding{b})
	rowOK(t, err)
	snap := f.inventory(t)
	if len(snap.Rows) != 0 {
		t.Fatal("still eligible")
	}
	count := f.db.Stat().AcquireCount()
	empty, err := f.store.apply(t.Context(), snap, nil)
	rowOK(t, err)
	if count != f.db.Stat().AcquireCount() || len(empty.Bound) != 0 {
		t.Fatal("empty batch opened transaction")
	}
	if !reflect.DeepEqual(f.inventory(t), snap) {
		t.Error("empty retry changed versions")
	}
}

// Synchronous query boundaries let a separate connection interleave a
// committed edit, or cancel exactly one statement without a timing race.
type queryHook func(context.Context, string) context.Context

func (h queryHook) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	return h(ctx, d.SQL)
}
func (queryHook) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (f storeFixture) traced(t *testing.T, hook queryHook) store {
	t.Helper()
	cfg := f.db.Config()
	cfg.ConnConfig.Tracer = hook
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	rowOK(t, err)
	t.Cleanup(pool.Close)
	s := f.store
	s.pool = pool
	return s
}

func TestStore_Snapshot(t *testing.T) {
	t.Run("consistent", func(t *testing.T) {
		f := newStoreFixture(t, true)
		original := f.inventory(t)
		readOnly := false
		s := f.traced(t, func(ctx context.Context, sql string) context.Context {
			if strings.HasPrefix(sql, "begin") {
				readOnly = strings.Contains(sql, "read only")
			}
			if strings.Contains(sql, "name: Installations ") {
				rowExec(t, f.db, "UPDATE installations SET project_path='changed'; UPDATE runs SET repo='Acme/Changed'")
			}
			return ctx
		})
		got, err := s.snapshot(t.Context())
		rowOK(t, err)
		if !readOnly || !reflect.DeepEqual(got, original) || reflect.DeepEqual(got, f.inventory(t)) || s.pool.Stat().AcquiredConns() != 0 {
			t.Fatal("mixed or open snapshot")
		}
	})
	t.Run("locksFirst", func(t *testing.T) {
		f := newStoreFixture(t, true)
		before := f.inventory(t)
		s := f.traced(t, func(ctx context.Context, sql string) context.Context {
			if strings.Contains(sql, "name: LockRegistrations ") {
				rowExec(t, f.db, "UPDATE installations SET project_path='changed'")
			}
			return ctx
		})
		_, err := s.apply(t.Context(), before, []binding{proposed(before.Rows[0])})
		if !errors.Is(err, errRegistrations) {
			t.Errorf("stale apply snapshot: %v", err)
		}
		f.assertClean(t)
	})
	for _, table := range []string{"accounts", "installations", "repositories", "repository_names", "runs"} {
		t.Run(table, func(t *testing.T) {
			f := newStoreFixture(t, true)
			rowExec(t, f.db, "ALTER TABLE "+pgx.Identifier{table}.Sanitize()+" RENAME TO missing")
			got, err := f.snapshot(t.Context())
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "42P01" || !reflect.DeepEqual(got, inventory{}) {
				t.Errorf("missing table released partial snapshot: %v", err)
			}
		})
	}
}

func TestStore_ApplyFault(t *testing.T) {
	for _, statement := range []string{"BoundLockWait", "LockRegistrations", "LockHistory", "OfflineRole", "Accounts", "Installations", "Identities", "Claims", "UpsertRepository", "SupersedeName", "UpsertLiveName", "RecordAlias", "inventory", "commit"} {
		t.Run(statement, func(t *testing.T) {
			f := newStoreFixture(t, true)
			before := f.inventory(t)
			b := proposed(before.Rows[0])
			b.Proof.DisplayName = "Acme/New"
			fired := false
			s := f.traced(t, func(ctx context.Context, sql string) context.Context {
				match := strings.Contains(sql, "name: "+statement+" ")
				if statement == "commit" {
					match = sql == "commit"
				}
				if statement == "inventory" {
					match = strings.Contains(sql, `FROM "runs"`)
				}
				if !fired && match {
					fired = true
					c, cancel := context.WithCancel(ctx)
					cancel()
					return c
				}
				return ctx
			})
			r, err := s.apply(t.Context(), before, []binding{b})
			if !fired || !errors.Is(err, context.Canceled) || errors.Is(err, errCommitUnknown) != (statement == "commit") {
				t.Errorf("wrong failure at %s: %v", statement, err)
			}
			if r.ReadbackErr != nil || len(r.Remaining) != 1 || len(r.Bound) != 0 {
				t.Errorf("wrong failure inventory: %+v", r)
			}
			f.assertClean(t)
		})
	}
}

func TestStore_BatchKeys(t *testing.T) {
	for _, name := range []string{"unobserved", "duplicate"} {
		t.Run(name, func(t *testing.T) {
			f := newStoreFixture(t, true)
			before := f.inventory(t)
			b := proposed(before.Rows[0])
			other := b
			if name == "unobserved" {
				other.Key.ID = uuid.New()
				rowExec(t, f.db, rowRunSQL, other.Key.ID, "local", "7", nil, f.a, nil)
			}
			f.refused(t, before, errRowChanged, b, other)
		})
	}
}

func TestStore_ProofRoute(t *testing.T) {
	for _, name := range []string{"public", "override", "scheme", "userinfo", "malformed", "hostless", "invalidHints", "localEmpty", "provider", "partition", "overrideMismatch", "unregisteredMove", "gitlab", "gitlabID", "gitlabPath", "gitlabMissing", "gitlabLocal"} {
		t.Run(name, func(t *testing.T) {
			f := newStoreFixture(t, false)
			if strings.HasPrefix(name, "gitlab") {
				f.gitlabBase = testRoot
				rowExec(t, f.db, "UPDATE runs SET installation_ref='gitlab:202'")
				if name != "gitlabLocal" {
					rowExec(t, f.db, `INSERT INTO accounts(id,provider,account_key,granularity) VALUES($1,'gitlab','Acme','group')`, uuid.New())
					rowExec(t, f.db, `INSERT INTO installations(id,account_id,provider,installation_ref,project_path)
						SELECT gen_random_uuid(),id,provider,'gitlab:202','Acme/Listed' FROM accounts WHERE provider='gitlab'`)
					rowExec(t, f.db, "UPDATE runs SET account_id=(SELECT id FROM accounts WHERE provider='gitlab')")
				}
			}
			switch name {
			case "gitlabPath":
				rowExec(t, f.db, "UPDATE installations SET project_path='Acme/Other'")
			case "gitlabMissing":
				rowExec(t, f.db, "UPDATE installations SET project_path=NULL")
			case "scheme":
				f.githubBase = "http://ghe.example:9443/api/v3"
			case "userinfo":
				f.githubBase = "https://user@ghe.example:9443/api/v3"
			case "hostless":
				f.githubBase = "https:///api/v3"
			case "malformed":
				f.githubBase = "https://%zz"
			case "public":
				f.githubBase = "https://api.github.com"
			case "invalidHints":
				rowExec(t, f.db, "UPDATE runs SET installation_ref='07'")
			case "provider":
				rowExec(t, f.db, "UPDATE runs SET runner_kind='gitlab_ci', installation_ref=NULL")
			case "localEmpty":
				rowExec(t, f.db, "UPDATE runs SET installation_ref=NULL")
			case "override", "overrideMismatch", "partition", "unregisteredMove":
				f.register(t)
				f.githubBase = "https://api.github.com"
				if name == "partition" {
					rowExec(t, f.db, "UPDATE runs SET account_id=$1", f.b)
				}
			}
			before := f.inventory(t)
			b := proposed(before.Rows[0])
			b.Proof.Endpoint = f.githubBase
			if strings.HasPrefix(name, "gitlab") {
				b.Identity.Provider = "gitlab"
				if name == "gitlabID" {
					b.Identity.ForgeRepoID = "203"
				}
				b.Proof.Scope = forge.FromRef("gitlab:202")
			}
			switch name {
			case "public":
				b.Identity.Host = "github.com"
			case "hostless":
				b.Identity.Host = ""
			case "localEmpty":
				b.Proof.Scope = forge.FromRef("")
			case "override", "overrideMismatch", "partition", "unregisteredMove":
				b.Proof.AccountID = &f.a
				if name == "overrideMismatch" {
					b.Identity.Host = "github.com"
				} else {
					b.Proof.Endpoint = testRoot
				}
				if name == "unregisteredMove" {
					b.Proof.DisplayName = "Other/New"
					b.Proof.SameAccountMove = true
				}
			}
			b.Proof.Identity = b.Identity
			if name != "public" && name != "override" && name != "gitlab" {
				f.refused(t, before, errProof, b)
				return
			}
			r, err := f.store.apply(t.Context(), before, []binding{b})
			rowOK(t, err)
			id := r.Bound[b.Key].RepositoryID
			f.check(t, &id, "SELECT repository_id FROM runs")
			f.check(t, b.Proof.AccountID, "SELECT account_id FROM repositories WHERE id=$1", id)
		})
	}
}

func TestStore_Selection(t *testing.T) {
	f := newStoreFixture(t, true)
	skip := uuid.New()
	rowExec(t, f.db, rowRunSQL, skip, "local", "7", nil, f.a, nil)
	before := f.inventory(t)
	b := proposed(before.Rows[0])
	b.Key.ID = f.run
	r, err := f.store.apply(t.Context(), before, []binding{b})
	rowOK(t, err)
	if len(r.Bound) != 1 || len(r.Remaining) != 1 || r.Remaining[0].Key.ID != skip {
		t.Fatal("wrong selected keys")
	}
	f.check(t, nil, "SELECT repository_id FROM runs WHERE id=$1", skip)
	id := r.Bound[b.Key].RepositoryID
	f.check(t, &id, "SELECT repository_id FROM runs WHERE id=$1", f.run)
}

func TestStore_RecheckFailure(t *testing.T) {
	f := newStoreFixture(t, true)
	before := f.inventory(t)
	rowExec(t, f.db, "ALTER TABLE installations RENAME TO missing")
	var pgErr *pgconn.PgError
	if err := f.checkRegistrations(t.Context(), before.registrations); !errors.As(err, &pgErr) || pgErr.Code != "42P01" {
		t.Fatalf("missing registration read error: %v", err)
	}
	r, err := f.store.apply(t.Context(), before, []binding{proposed(before.Rows[0])})
	if err == nil || !errors.As(r.ReadbackErr, &pgErr) || pgErr.Code != "42P01" || r.Remaining != nil {
		t.Fatal("missing readback error")
	}
	f.assertClean(t)
}

func TestStore_ChangedUUID(t *testing.T) {
	f := newStoreFixture(t, true)
	rowExec(t, f.db, `INSERT INTO repositories(provider,forge_host,forge_repo_id,account_id,display_name)
		VALUES('github','ghe.example:9443','202',$1,'Acme/Listed')`, f.a)
	rowExec(t, f.db, `CREATE FUNCTION replace_uuid() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN NEW.id := gen_random_uuid(); RETURN NEW; END $$;
		CREATE TRIGGER replace_uuid BEFORE UPDATE ON repositories FOR EACH ROW EXECUTE FUNCTION replace_uuid()`)
	before := f.inventory(t)
	_, err := f.store.apply(t.Context(), before, []binding{proposed(before.Rows[0])})
	if !errors.Is(err, errConflict) || !reflect.DeepEqual(before, f.inventory(t)) {
		t.Fatal("replaced existing UUID")
	}
	f.check(t, nil, "SELECT repository_id FROM runs")
}

// Exercise the proof boundary before any writer can dereference a missing proof.
func TestStore_MissingProof(t *testing.T) {
	f := newStoreFixture(t, true)
	snap := f.inventory(t)
	b := proposed(snap.Rows[0])
	b.Proof = nil
	if !errors.Is(f.validateProof(indexCatalog(snap), snap.Rows[0], b), errProof) {
		t.Fatal("missing proof accepted")
	}
}

func TestStore_ClaimReturning(t *testing.T) {
	for _, name := range []string{"wrongID", "wrongFold"} {
		t.Run(name, func(t *testing.T) {
			f := newStoreFixture(t, true)
			body := "NEW.name_folded := 'other/fold';"
			if name == "wrongID" {
				rowExec(t, f.db, `INSERT INTO repositories(provider,forge_host,forge_repo_id,account_id,display_name)
					VALUES('github','ghe.example:9443','203',$1,'Acme/Other')`, f.a)
				body = "NEW.repository_id := (SELECT id FROM repositories WHERE forge_repo_id='203');"
			} else {
				// Isolate the RETURNING check from the independent D2 constraint.
				rowExec(t, f.db, "ALTER TABLE repository_names DROP CONSTRAINT repository_names_name_folded_check")
			}
			rowExec(t, f.db, `CREATE FUNCTION change_claim() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN `+body+` RETURN NEW; END $$;
				CREATE TRIGGER change_claim BEFORE INSERT ON repository_names FOR EACH ROW EXECUTE FUNCTION change_claim()`)
			snap := f.inventory(t)
			f.refused(t, snap, errConflict, proposed(snap.Rows[0]))
		})
	}
}

func TestStore_AliasGuard(t *testing.T) {
	for _, name := range []string{"suppressed", "otherLive", "otherClosed", "mixed", "repeated"} {
		t.Run(name, func(t *testing.T) {
			f := newStoreFixture(t, true)
			switch name {
			case "suppressed":
				rowExec(t, f.db, `CREATE FUNCTION skip_alias() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN IF NEW.superseded_at IS NOT NULL THEN RETURN NULL; END IF; RETURN NEW; END $$;
					CREATE TRIGGER skip_alias BEFORE INSERT ON repository_names FOR EACH ROW EXECUTE FUNCTION skip_alias()`)
			case "repeated":
				rowExec(t, f.db, rowRunSQL, uuid.New(), "local", "7", nil, f.a, nil)
			default:
				rowExec(t, f.db, `INSERT INTO repositories(provider,forge_host,forge_repo_id,account_id,display_name)
					VALUES('github','ghe.example:9443','203',$1,'Acme/Listed')`, f.a)
				rowExec(t, f.db, seedNames+" WHERE forge_repo_id='203'")
				if name != "otherLive" {
					rowExec(t, f.db, "UPDATE repository_names SET superseded_at=now()")
				}
				if name == "mixed" {
					rowExec(t, f.db, `INSERT INTO repositories(provider,forge_host,forge_repo_id,account_id,display_name)
						VALUES('github','ghe.example:9443','202',$1,'Acme/Listed')`, f.a)
					rowExec(t, f.db, seedNames+" WHERE forge_repo_id='202'")
				}
			}
			before := f.inventory(t)
			var batch []binding
			for _, row := range before.Rows {
				b := proposed(row)
				b.Proof.DisplayName = "Acme/New"
				batch = append(batch, b)
			}
			r, err := f.store.apply(t.Context(), before, batch)
			if name == "repeated" {
				rowOK(t, err)
				var aliases int
				rowOK(t, f.read.QueryRow(t.Context(), "SELECT count(*) FROM repository_names WHERE superseded_at IS NOT NULL").Scan(&aliases))
				if aliases != 1 || len(r.Bound) != 2 {
					t.Fatalf("aliases=%d bound=%d", aliases, len(r.Bound))
				}
				return
			}
			if !errors.Is(err, errConflict) {
				t.Errorf("alias accepted: %v", err)
			}
			f.check(t, nil, "SELECT repository_id FROM runs")
			if !reflect.DeepEqual(before, f.inventory(t)) {
				t.Error("alias collision persisted")
			}
		})
	}
}

func TestStore_ApplySnapshot(t *testing.T) {
	f := newStoreFixture(t, true)
	before := f.inventory(t)
	late := uuid.New()
	var bounded, insert bool
	s := f.traced(t, func(ctx context.Context, sql string) context.Context {
		if strings.Contains(sql, "name: UpsertRepository ") {
			deadline, ok := ctx.Deadline()
			bounded = ok && time.Until(deadline) <= 5*time.Minute
			rowExec(t, f.db, rowRunSQL, late, "local", "7", nil, f.a, nil)
			insert = true
		}
		return ctx
	})
	r, err := s.apply(t.Context(), before, []binding{proposed(before.Rows[0])})
	rowOK(t, err)
	if !bounded || !insert || len(r.Remaining) != 0 {
		t.Fatal("unbounded or mixed apply snapshot")
	}
	f.check(t, nil, "SELECT repository_id FROM runs WHERE id=$1", late)
	if after := f.inventory(t); len(after.Rows) != 1 || after.Rows[0].Key.ID != late {
		t.Fatal("lost later observation")
	}
}

func TestStore_UnattestedMove(t *testing.T) {
	for _, table := range []string{"repo_acl_entries", "alert_incidents", "campaigns"} {
		t.Run(table, func(t *testing.T) {
			// Only the unrelated run supplies installation 7.
			f := newStoreFixture(t, false)
			switch table {
			case "repo_acl_entries":
				rowExec(t, f.db, "INSERT INTO repo_acl_entries(id,provider,subject,repo,permission) VALUES(gen_random_uuid(),'github','user','acme/listed','read')")
			case "alert_incidents":
				rowExec(t, f.db, "INSERT INTO alert_incidents(source_id,repo,fingerprint,claim_token) VALUES('s','acme/listed','x',gen_random_uuid())")
			case "campaigns":
				rowExec(t, f.db, "INSERT INTO campaigns(id,repo,epic_ref) VALUES(gen_random_uuid(),'acme/listed','issue:1')")
			}
			snap := f.inventory(t)
			b := proposed(snap.Rows[1])
			b.Proof.DisplayName, b.Proof.SameAccountMove = "Other/New", true
			f.refused(t, snap, errProof, b)
			f.check(t, nil, "SELECT repository_id FROM "+table)
		})
	}
}

func TestStore_MoveEvidence(t *testing.T) {
	s := store{githubBase: testRoot}
	row := legacy(1)
	row.Ref = new("7")
	b := proposed(row)
	b.Proof.DisplayName, b.Proof.SameAccountMove = "Other/New", true
	if err := s.validateProof(indexCatalog(inventory{}), row, b); err != nil {
		t.Fatalf("explicit local installation refused: %v", err)
	}
	old := db.IdentitiesRow{ID: localID, Provider: "github", ForgeHost: b.Identity.Host, ForgeRepoID: "202", DisplayName: "Acme/Old", AccountID: &tenantA}
	snap := inventory{Identities: []db.IdentitiesRow{old}}
	if err := s.validateProof(indexCatalog(snap), row, b); err != errProof {
		t.Errorf("move across recorded owner: %v", err)
	}
	snap.Identities[0].AccountID = nil
	snap.Claims = []db.ClaimsRow{{RepositoryID: localID, NameFolded: "other/live"}}
	b.Proof.DisplayName, b.Proof.SameAccountMove = "Acme/New", false
	if err := s.validateProof(indexCatalog(snap), row, b); err != errProof {
		t.Errorf("move across live namespace: %v", err)
	}
}
