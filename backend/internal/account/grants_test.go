package account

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
	"github.com/jackc/pgx/v5/pgxpool"

	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
)

type cancelGrantQuery string

func (name cancelGrantQuery) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if name != "" && strings.Contains(d.SQL, string(name)) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return canceled
	}
	return ctx
}

func (cancelGrantQuery) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// Keep the fixture pool independent of the transaction under test. The
// single writer connection also lets us check SET LOCAL after it returns.
func grantWriter(f grantQueryFixture) *accountdb.Queries {
	return grantWriterWithFault(f, "")
}

func grantWriterWithFault(f grantQueryFixture, fault string) *accountdb.Queries {
	cfg := f.pool.Config()
	cfg.MaxConns = 1
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	cfg.ConnConfig.Tracer = cancelGrantQuery(fault)
	pool, err := pgxpool.NewWithConfig(f.t.Context(), cfg)
	grantOK(f.t, err)
	f.t.Cleanup(pool.Close)
	return accountdb.New(pool)
}

func TestGrantTransaction(t *testing.T) {
	t.Run("foreign-key-insert", func(t *testing.T) {
		f := newGrantQueryFixture(t)
		ctx := t.Context()
		grantOK(t, WithGrantTransaction(ctx, grantWriter(f), f.account, func(GrantTx) error {
			return pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, "SELECT set_config('lock_timeout',$1,true)", fmt.Sprintf("%dms", timescale.D(time.Second).Milliseconds())); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, "INSERT INTO api_tokens(id,subject,token_hash,account_id) VALUES(gen_random_uuid(),'github:alice','token',$1)", f.account)
				return err
			})
		}))
	})
	t.Run("no-pool", func(t *testing.T) {
		f := newGrantQueryFixture(t)
		tx, err := f.pool.Begin(t.Context())
		grantOK(t, err)
		defer tx.Rollback(t.Context())
		for _, q := range []*accountdb.Queries{nil, accountdb.New(nil), accountdb.New((*pgxpool.Pool)(nil)), accountdb.New(tx)} {
			err := WithGrantTransaction(t.Context(), q, f.account, func(GrantTx) error { return nil })
			if err == nil || !strings.Contains(err.Error(), "requires a database pool") {
				t.Errorf("unsupported handle: %v", err)
			}
		}
	})
	for _, tc := range []struct{ name, fault, reason string }{
		{"zero-account", "", "missing or mismatched grant tenant"},
		{"begin", "", "closed pool"},
		{"set", "SET LOCAL app.account_id", "set tenant:"},
		{"read", "CurrentGrantTenant", "read grant tenant:"},
		{"missing-account", "", "lock grant account:"},
		{"commit", "", "deferred grant failure"},
		{"success", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGrantQueryFixture(t)
			ctx := t.Context()
			q := grantWriterWithFault(f, tc.fault)
			id := f.account
			switch tc.name {
			case "zero-account":
				id = uuid.Nil
				f.exec("INSERT INTO accounts(id,account_key,granularity) VALUES($1,'zero','organization')", id)
			case "missing-account":
				id = uuid.New()
			case "begin":
				q.DBTX().(*pgxpool.Pool).Close()
			case "commit":
				f.exec(`CREATE FUNCTION fail_commit() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN RAISE EXCEPTION 'deferred grant failure'; END $$;
				CREATE CONSTRAINT TRIGGER fail_commit AFTER INSERT ON account_members
				DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION fail_commit()`)
			}
			called := false
			err := WithGrantTransaction(ctx, q, id, func(g GrantTx) error {
				called = true
				if g.Queries.DBTX() != g.Tx || g.Account.ID != id {
					t.Fatal("transaction or account changed")
				}
				var tenant, level string
				grantOK(t, g.Tx.QueryRow(ctx, "SELECT current_setting('app.account_id'),current_setting('transaction_isolation')").Scan(&tenant, &level))
				if tenant != id.String() || level != "read committed" {
					t.Fatalf("tenant=%q isolation=%q", tenant, level)
				}
				_, err := g.Tx.Exec(ctx, "INSERT INTO account_members(id,account_id,member_ref) VALUES($1,$2,'alice')", uuid.New(), id)
				return err
			})
			if tc.reason == "" {
				grantOK(t, err)
			} else if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("transaction error=%v, want %s", err, tc.reason)
			}
			if called != (tc.name == "commit" || tc.name == "success") {
				t.Errorf("callback called=%v err=%v", called, err)
			}
			var wrote bool
			grantOK(t, f.pool.QueryRow(ctx, "SELECT EXISTS(SELECT FROM account_members WHERE account_id=$1)", id).Scan(&wrote))
			if wrote != (tc.name == "success") {
				t.Errorf("committed grant=%v", wrote)
			}
			if tc.name != "begin" {
				var leaked *string
				grantOK(t, q.DBTX().QueryRow(ctx, "SELECT current_setting('app.account_id',true)").Scan(&leaked))
				if leaked != nil && *leaked != "" {
					t.Errorf("leaked setting %q", *leaked)
				}
			}
		})
	}
	for _, name := range []string{"absent", "empty", "wrong"} {
		t.Run(name, func(t *testing.T) {
			f := newGrantQueryFixture(t)
			ctx := t.Context()
			id := f.grant("alice")
			sid := f.session(f.account, f.user, &id)
			tx, err := f.pool.Begin(ctx)
			grantOK(t, err)
			defer tx.Rollback(ctx)
			var bypass bool
			grantOK(t, tx.QueryRow(ctx, "SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname=current_user").Scan(&bypass))
			if !bypass {
				t.Fatal("need a bypass reader to isolate tenant verification")
			}
			if name != "absent" {
				setting := ""
				if name == "wrong" {
					setting = f.other.String()
				}
				_, err = tx.Exec(ctx, "SELECT set_config('app.account_id',$1,true)", setting)
				grantOK(t, err)
			}
			g := GrantTx{Tx: tx, Queries: accountdb.New(tx)}
			g.Account, err = g.Queries.LockGrantAccount(ctx, f.account)
			grantOK(t, err)
			m, err := g.lockGrant(ctx, id)
			grantOK(t, err)
			n, err := g.endGrantSessions(ctx, m, false)
			if err == nil || !strings.Contains(err.Error(), "missing or mismatched grant tenant") || n != 0 {
				t.Errorf("%s tenant allowed sweep: ended=%d err=%v", name, n, err)
			}
			grantOK(t, tx.Commit(ctx))
			var live bool
			grantOK(t, f.pool.QueryRow(ctx, "SELECT revoked_at IS NULL FROM sessions WHERE id=$1", sid).Scan(&live))
			if !live {
				t.Error("unverified tenant committed revocation")
			}
		})
	}
}

// Start a transaction before a competing writer finishes. Observe the
// actual lock wait on the blocking connection before completing the write.
func behindGrantLock(f grantQueryFixture, run func(context.Context) error, finish func(pgx.Tx)) error {
	t := f.t
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(10*time.Second))
	defer cancel()
	tx, err := f.pool.Begin(ctx)
	grantOK(t, err)
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, "SELECT id FROM accounts WHERE id=$1 FOR NO KEY UPDATE", f.account)
	grantOK(t, err)
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	for {
		select {
		case err := <-done:
			t.Fatalf("passed workspace lock before competitor committed: %v", err)
		default:
		}
		var waiting bool
		grantOK(t, tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_locks WHERE NOT granted
			AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&waiting))
		if waiting {
			break
		}
	}
	finish(tx)
	grantOK(t, tx.Commit(ctx))
	return <-done
}

func grantClaim() accountdb.ListGrantConflictsParams {
	return accountdb.ListGrantConflictsParams{Provider: "github", MemberRef: "alice", ForgeHost: new("forge:443"), ForgeUserID: new(int64(42))}
}

func grantPolicy(f grantQueryFixture) accountdb.LockGrantAccountRow {
	return accountdb.LockGrantAccountRow{ID: f.account, Provider: "github", AccountKey: "acme", Granularity: "organization", AutoJoinRole: new("admin")}
}

func TestAutoJoinGrantRace(t *testing.T) {
	for _, name := range []string{"unbound-same", "unbound-revoked", "unbound-role", "unbound-bound", "same", "different", "host", "role", "rename", "invited", "revoked", "disabled", "retired", "stale-policy", "split", "unexplained", "write-error"} {
		t.Run(name, func(t *testing.T) {
			f := newGrantQueryFixture(t)
			q := grantWriter(f)
			ctx := t.Context()
			id := uuid.New()
			claim := grantClaim()
			if strings.HasPrefix(name, "unbound-") {
				claim.ForgeHost = nil
			}
			var got *accountdb.GrantInventoryRow
			var before []accountdb.GrantInventoryRow
			err := behindGrantLock(f, func(ctx context.Context) error {
				var err error
				got, err = AutoJoinGrant(ctx, q, grantPolicy(f), claim)
				return err
			}, func(tx pgx.Tx) {
				var err error
				switch name {
				case "disabled":
					_, err = tx.Exec(ctx, "UPDATE accounts SET auto_join_role=NULL WHERE id=$1", f.account)
				case "stale-policy":
					_, err = tx.Exec(ctx, "UPDATE accounts SET auto_join_role='member' WHERE id=$1", f.account)
				case "unexplained", "write-error":
					body := "RETURN NULL;"
					if name == "write-error" {
						body = "RAISE EXCEPTION 'mint failed';"
					}
					_, err = tx.Exec(ctx, `CREATE FUNCTION block_mint() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN `+body+` END $$;
					CREATE TRIGGER stop_mint BEFORE INSERT ON account_members FOR EACH ROW EXECUTE FUNCTION block_mint()`)
				default:
					ref, origin, role, host, number := "alice", "auto_join", "admin", "forge:443", 42
					switch name {
					case "different":
						number++
					case "host":
						host = "forge"
					case "role", "unbound-role":
						role = "member"
					case "unbound-bound":
						// A different login reserves this ID on another host.
						ref = "former"
					case "rename", "split":
						ref = "former"
					case "invited":
						origin = "invited"
					}
					var boundHost, boundID any = host, number
					if claim.ForgeHost == nil && name != "unbound-bound" {
						boundHost, boundID = nil, nil
					}
					_, err = tx.Exec(ctx, `INSERT INTO account_members(id,account_id,member_ref,origin,role,forge_host,forge_user_id,revoked_at,retired_member_ref)
						VALUES($1,$2,CASE WHEN NOT $8 THEN $3::text END,$4,$5,$6,$7,CASE WHEN $9 THEN now() END,CASE WHEN $8 THEN $3 END)`,
						id, f.account, ref, origin, role, boundHost, boundID, name == "retired", name == "retired" || name == "revoked" || name == "unbound-revoked")
					if name == "split" {
						grantOK(t, err)
						_, err = tx.Exec(ctx, `INSERT INTO account_members(id,account_id,member_ref,origin,role) VALUES($1,$2,'alice','auto_join','admin')`, uuid.New(), f.account)
					}
				}
				grantOK(t, err)
				before, err = accountdb.New(tx).ListGrantInventory(ctx)
				grantOK(t, err)
			})
			switch name {
			case "write-error":
				if err == nil || !strings.Contains(err.Error(), "mint failed") {
					t.Errorf("write error=%v", err)
				}
			case "unexplained":
				if err == nil || !strings.Contains(err.Error(), "without a conflicting grant") {
					t.Errorf("unexplained miss = %v", err)
				}
			default:
				grantOK(t, err)
			}
			if name == "same" || name == "unbound-same" {
				if got == nil || got.ID != id || !reflect.DeepEqual(*got, before[0]) {
					t.Errorf("lost exact automatic winner: %+v", got)
				}
			} else if got != nil {
				t.Errorf("%s admitted competing grant %s", name, got.ID)
			}
			after, err := accountdb.New(f.pool).ListGrantInventory(ctx)
			grantOK(t, err)
			if !reflect.DeepEqual(after, before) {
				t.Errorf("winner changed: before=%+v after=%+v", before, after)
			}
		})
	}
}

func TestGrantSessionSweep(t *testing.T) {
	t.Run("partial-holder", func(t *testing.T) {
		f := newGrantQueryFixture(t)
		id := f.grant("alice")
		f.session(f.account, f.user, &id)
		for _, enrollment := range []bool{true, false} {
			for _, hostOnly := range []bool{true, false} {
				holder := accountdb.MemberGrant{AccountID: f.account, ID: id, Provider: "github", MemberRef: new("alice")}
				if hostOnly {
					holder.ForgeHost = new("forge")
				} else {
					holder.ForgeUserID = new(int64(42))
				}
				err := WithGrantTransaction(t.Context(), grantWriter(f), f.account, func(g GrantTx) error {
					_, err := g.endGrantSessions(t.Context(), holder, enrollment)
					return err
				})
				if !errors.Is(err, ErrGrantConflict) {
					t.Errorf("host only=%t enrollment=%t: %v, want grant conflict", hostOnly, enrollment, err)
				}
			}
		}
	})
	for _, name := range []string{
		"pinned", "unbound-link", "partial", "suppressed", "readback", "missing-readback", "redirected",
		"renamed", "pre-observation", "legacy-subject", "login-only", "empty", "prior-revocation",
		"other-host", "other-user", "other-provider", "other-account", "enrollment", "revoke", "replace",
	} {
		t.Run(name, func(t *testing.T) {
			f := newGrantQueryFixture(t)
			ctx := t.Context()
			id, other := f.grant("alice"), f.grant("other")
			linked := func() uuid.UUID { return f.session(f.account, f.user, &id) }
			legacy := func() uuid.UUID { return f.session(f.account, f.user, nil) }
			observed := func(ref, host string, number int64) uuid.UUID {
				sid := legacy()
				f.observe(sid, "github:"+ref, host, number)
				return sid
			}
			f.session(f.account, f.user, &other)
			f.session(f.other, f.user, &id)
			var want []uuid.UUID
			var prior uuid.UUID
			var refusal string
			if name != "unbound-link" && name != "legacy-subject" && name != "login-only" && name != "enrollment" {
				f.exec("UPDATE account_members SET forge_host='forge:443',forge_user_id=42 WHERE id=$1", id)
			}
			switch name {
			case "pinned":
				f.exec("UPDATE users SET github_login='renamed' WHERE id=$1", f.user)
				want = []uuid.UUID{observed("former", "forge:443", 42), legacy()}
				observed("alice", "forge", 42)
				observed("alice", "forge:443", 43)
				f.session(f.other, f.user, nil)
			case "unbound-link":
				f.exec("UPDATE users SET github_login='moved' WHERE id=$1", f.user)
				want = []uuid.UUID{linked()}
				old := uuid.New()
				f.exec("INSERT INTO users(id,github_user_id,github_login,name) VALUES($1,43,'alice','New')", old)
				f.session(f.account, old, &other)
			case "renamed":
				f.exec("UPDATE users SET github_login='moved' WHERE id=$1", f.user)
				want = []uuid.UUID{observed("former", "forge:443", 42)}
			case "pre-observation":
				f.exec("UPDATE users SET github_login='moved' WHERE id=$1", f.user)
				want = []uuid.UUID{legacy()}
				f.exec("UPDATE sessions SET sliding_expires_at=now()-interval '1 hour' WHERE id=$1", want[0])
			case "legacy-subject":
				f.exec("UPDATE users SET github_login='moved' WHERE id=$1", f.user)
				want = []uuid.UUID{observed("alice", "forge", 43)}
				observed("alias", "forge", 42)
				legacy()
			case "login-only":
				want = []uuid.UUID{legacy()}
				observed("former", "forge:443", 42)
			case "prior-revocation":
				prior = linked()
				f.exec("UPDATE sessions SET revoked_at='2000-01-01' WHERE id=$1", prior)
				want = []uuid.UUID{linked()}
			case "other-host":
				want = []uuid.UUID{observed("alice", "forge:443", 42)}
				observed("alice", "forge", 42)
			case "other-user", "other-provider":
				want = []uuid.UUID{legacy()}
				provider, num := "github", 43
				if name == "other-provider" {
					provider, num = "gitlab", 42
				}
				user := uuid.New()
				f.exec("INSERT INTO users(id,provider,github_user_id,github_login,name) VALUES($1,$2,$3,'alice','New')", user, provider, num)
				f.session(f.account, user, nil)
				f.observe(legacy(), provider+":alice", "forge:443", int64(num))
			case "other-account":
				want = []uuid.UUID{legacy()}
				f.session(f.other, f.user, nil)
			case "enrollment", "revoke", "replace":
				if name == "replace" {
					f.exec("UPDATE account_members SET revoked_at=now() WHERE id=$1", id)
				}
				mismatch, matching, old := linked(), linked(), legacy()
				f.observe(mismatch, "github:alice", "forge:443", 43)
				f.observe(matching, "github:former", "forge:443", 42)
				f.observe(f.session(f.account, f.user, &other), "github:alice", "forge:443", 43)
				want = []uuid.UUID{mismatch}
				if name != "enrollment" {
					want = append(want, matching, old)
				}
			case "readback", "missing-readback", "redirected":
				linked()
				action := "NEW.revoked_at := NULL;"
				refusal = "revocation not persisted"
				if name == "missing-readback" {
					action = "NEW.account_id := '" + f.other.String() + "';"
					refusal = "incomplete grant session sweep"
				}
				if name == "redirected" {
					action = "NEW.id := gen_random_uuid();"
					refusal = "incomplete grant session sweep"
				}
				f.exec(`CREATE FUNCTION divert_end() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN ` + action + ` RETURN NEW; END $$;
					CREATE TRIGGER divert_end BEFORE UPDATE ON sessions FOR EACH ROW EXECUTE FUNCTION divert_end()`)
			case "partial", "suppressed":
				refusal = "incomplete grant session sweep"
				first, second := linked(), linked()
				f.exec(fmt.Sprintf(`CREATE FUNCTION suppress_end() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN IF OLD.id='%s' OR %t THEN RETURN NULL; END IF; RETURN NEW; END $$;
					CREATE TRIGGER suppress_end BEFORE UPDATE ON sessions FOR EACH ROW EXECUTE FUNCTION suppress_end()`, first, name == "suppressed"))
				want = []uuid.UUID{first, second}
			}
			var count int
			err := WithGrantTransaction(ctx, grantWriter(f), f.account, func(g GrantTx) error {
				m, err := g.lockGrant(ctx, id)
				if err != nil {
					return err
				}
				p := grantUpdate(m)
				switch name {
				case "enrollment":
					m.ForgeHost, m.ForgeUserID = new("forge:443"), new(int64(42))
					p.ForgeHost, p.ForgeUserID = m.ForgeHost, m.ForgeUserID
				case "revoke":
					p.Revoked = true
				case "replace":
					p.MemberRef = nil
				}
				count, err = g.endGrantSessions(ctx, m, name == "enrollment")
				if err != nil {
					return err
				}
				if _, err = g.updateGrant(ctx, p); err != nil {
					return err
				}
				if name == "replace" {
					_, err = g.Queries.InsertInvitedGrant(ctx, accountdb.InsertInvitedGrantParams{ID: uuid.New(), AccountID: f.account, Provider: "github", MemberRef: "alice", Role: "member", ForgeHost: m.ForgeHost, ForgeUserID: new(int64(43))})
				}
				return err
			})
			if refusal != "" {
				if err == nil || !strings.Contains(err.Error(), refusal) {
					t.Errorf("incomplete sweep returned %d, err=%v", count, err)
				}
				var live int
				grantOK(t, f.pool.QueryRow(ctx, "SELECT count(*) FROM sessions WHERE id=ANY($1::uuid[]) AND revoked_at IS NULL", want).Scan(&live))
				if live != len(want) {
					t.Errorf("rollback left %d of two targets live", live)
				}
				want = nil
			} else {
				grantOK(t, err)
			}
			if count != len(want) {
				t.Errorf("ended %d, want %d", count, len(want))
			}
			if name == "enrollment" || name == "revoke" || name == "replace" {
				var bound, revoked, retired, replaced bool
				grantOK(t, f.pool.QueryRow(ctx, `SELECT forge_user_id=42, revoked_at IS NOT NULL, member_ref IS NULL,
					EXISTS(SELECT FROM account_members WHERE member_ref='alice' AND forge_user_id=43)
					FROM account_members WHERE id=$1`, id).Scan(&bound, &revoked, &retired, &replaced))
				if !bound || revoked != (name != "enrollment") || retired != (name == "replace") || replaced != retired {
					t.Errorf("bound=%v revoked=%v retired=%v replaced=%v", bound, revoked, retired, replaced)
				}
			}
			if prior != uuid.Nil {
				var preserved bool
				grantOK(t, f.pool.QueryRow(ctx, "SELECT revoked_at='2000-01-01' FROM sessions WHERE id=$1", prior).Scan(&preserved))
				if !preserved {
					t.Error("prior revocation changed")
				}
				want = append(want, prior)
			}
			rows, err := f.pool.Query(ctx, "SELECT id FROM sessions WHERE revoked_at IS NOT NULL")
			grantOK(t, err)
			actual, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
			grantOK(t, err)
			checkGrantIDs(t, "durable revocations", actual, want)
		})
	}
}

func grantUpdate(m accountdb.MemberGrant) accountdb.UpdateMemberGrantParams {
	return accountdb.UpdateMemberGrantParams{Expected: m, MemberRef: m.MemberRef, Role: m.Role, Origin: m.Origin,
		ForgeHost: m.ForgeHost, ForgeUserID: m.ForgeUserID, Revoked: m.RevokedAt.Valid}
}

func TestGrantFreshness(t *testing.T) {
	for _, action := range []string{"no-op", "revoke", "demote", "tenant", "stale", "infinite"} {
		t.Run(action, func(t *testing.T) {
			f := newGrantQueryFixture(t)
			ctx := t.Context()
			id := f.grant("alice")
			sid := f.session(f.account, f.user, &id)
			f.exec("UPDATE sessions SET issued_at='infinity' WHERE id=$1", sid)
			before, err := accountdb.New(f.pool).ListGrantInventory(ctx)
			grantOK(t, err)
			err = WithGrantTransaction(ctx, grantWriter(f), f.account, func(g GrantTx) error {
				m, err := g.lockGrant(ctx, id)
				if err != nil {
					return err
				}
				p := grantUpdate(m)
				switch action {
				case "revoke":
					p.Revoked = true
				case "demote":
					p.Role = new(RoleMember)
				case "tenant", "stale", "infinite":
					p.MemberRef = new("alias")
					if action == "tenant" {
						_, err = g.Tx.Exec(ctx, "SET LOCAL app.account_id=''")
						grantOK(t, err)
					}
					if action == "stale" {
						p.Expected.GrantRevision++
					}
				}
				_, err = g.updateGrant(ctx, p)
				return err
			})
			after, readErr := accountdb.New(f.pool).ListGrantInventory(ctx)
			grantOK(t, readErr)
			switch action {
			case "stale":
				if !errors.Is(err, pgx.ErrNoRows) {
					t.Errorf("stale update=%v", err)
				}
			case "tenant":
				if err == nil || !strings.Contains(err.Error(), "grant tenant") {
					t.Errorf("unscoped freshness query: %v", err)
				}
			case "infinite":
				if !errors.Is(err, ErrGrantConflict) {
					t.Errorf("infinite issue: %v", err)
				}
			case "revoke", "demote":
				grantOK(t, err)
				if after[0].GrantRevision != 2 || after[0].RevokedAt.Valid != (action == "revoke") || (*after[0].Role == RoleMember) != (action == "demote") {
					t.Errorf("unchanged: %+v", after)
				}
				return
			default:
				grantOK(t, err)
			}
			if !reflect.DeepEqual(before, after) {
				t.Errorf("unexpected timestamp or state change: %+v", after)
			}
		})
	}
	for _, name := range []string{"promotion-wait", "unordered", "retry-conflict"} {
		t.Run(name, func(t *testing.T) {
			f := newGrantQueryFixture(t)
			ctx := t.Context()
			id := f.grant("alice")
			f.exec("UPDATE account_members SET role='member' WHERE id=$1", id)
			q := grantWriter(f)
			attempts := 0
			promote := func(ctx context.Context) error {
				return WithGrantTransaction(ctx, q, f.account, func(g GrantTx) error {
					attempts++
					if attempts > 2 {
						return errors.New("excessive freshness retries")
					}
					m, err := g.lockGrant(ctx, id)
					if err != nil {
						return err
					}
					if m.GrantRevision != 1 {
						return fmt.Errorf("original selection changed to %d", m.GrantRevision)
					}
					p := grantUpdate(m)
					p.Role = new(RoleAdmin)
					if name == "unordered" {
						// Exact equality with the trigger's transaction time.
						if _, err := g.Tx.Exec(ctx, "UPDATE sessions SET issued_at=now() WHERE admitted_grant_id=$1", id); err != nil {
							return err
						}
					}
					_, err = g.updateGrant(ctx, p)
					return err
				})
			}
			var err error
			if name == "promotion-wait" {
				err = behindGrantLock(f, promote, func(tx pgx.Tx) {
					// Issue after the promotion's transaction began, while
					// holding the lock that prevents it seeing the grant.
					_, err := tx.Exec(ctx, `INSERT INTO sessions(id,account_id,user_id,token_hash,admitted_grant_id,
						issued_at,sliding_expires_at,absolute_expires_at)
						VALUES($1,$2,$3,'competing',$4,clock_timestamp(),now()+interval '1 day',now()+interval '7 days')`,
						uuid.New(), f.account, f.user, id)
					grantOK(t, err)
				})
			} else {
				sid := f.session(f.account, f.user, &id)
				f.exec("UPDATE sessions SET issued_at=now()+interval '1 hour' WHERE id=$1", sid)
				err = promote(ctx)
			}
			var role string
			var revision int
			var later bool
			grantOK(t, f.pool.QueryRow(ctx, `SELECT m.role,m.grant_revision,m.updated_at>s.issued_at
				FROM account_members m JOIN sessions s ON s.admitted_grant_id=m.id WHERE m.id=$1`, id).Scan(&role, &revision, &later))
			if name == "promotion-wait" {
				grantOK(t, err)
				if role != RoleAdmin || revision != 2 || !later {
					t.Errorf("promotion role=%s revision=%d newer than cookie=%v", role, revision, later)
				}
			} else if !errors.Is(err, ErrGrantConflict) || !errors.Is(err, errGrantOrdering) || role != RoleMember || revision != 1 {
				t.Errorf("unordered promotion err=%v durable role=%s revision=%d", err, role, revision)
			}
			if attempts != 2 {
				t.Errorf("attempts=%d, want exactly one fresh retry", attempts)
			}
		})
	}
}

// Check the filtered rows themselves. A later holder rejection or an
// invitation in a different workspace can mask a dropped reservation.
func TestAdmissionConflicts(t *testing.T) {
	id := uuid.New()
	prior := accountdb.GrantInventoryRow{MemberGrant: accountdb.MemberGrant{
		ID: uuid.New(), AccountID: id, RetiredMemberRef: new("alice"), ForgeHost: new("prior"), ForgeUserID: new(int64(42))}}
	prior.RevokedAt.Valid = true
	for _, name := range []string{"foreign", "revoked", "bound", "other-login", "automatic", "uncertain", "invited"} {
		t.Run(name, func(t *testing.T) {
			row := accountdb.GrantInventoryRow{MemberGrant: accountdb.MemberGrant{
				ID: uuid.New(), AccountID: id, MemberRef: new("alice"), Origin: "invited"}}
			switch name {
			case "foreign":
				row.AccountID = uuid.New()
			case "revoked":
				row.RevokedAt.Valid = true
			case "bound":
				row.ForgeHost, row.ForgeUserID = new("other"), new(int64(43))
			case "other-login":
				row.MemberRef = new("bob")
			case "automatic":
				row.Origin = "auto_join"
			}
			got := AdmissionConflicts([]accountdb.GrantInventoryRow{prior, row}, "alice", name != "uncertain")
			want := []accountdb.GrantInventoryRow{prior, row}
			if name == "invited" {
				want = want[1:]
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("kept %d conflicts, want %d (check auth/README.md and docs/deploy/self-hosted.md)", len(got), len(want))
			}
		})
	}
}

func TestGrantSnapshot(t *testing.T) {
	f := newGrantQueryFixture(t)
	ctx := t.Context()
	id := f.grant("alice")
	f.exec("UPDATE account_members SET origin='auto_join',forge_host='forge:443',forge_user_id=42 WHERE id=$1", id)
	inventory, err := accountdb.New(f.pool).ListGrantInventory(ctx)
	grantOK(t, err)
	want := inventory[0]
	q := grantWriter(f)
	check := func(t *testing.T, w accountdb.GrantInventoryRow, c accountdb.ListGrantConflictsParams, reason error) {
		t.Helper()
		err := WithGrantTransaction(ctx, q, f.account, func(g GrantTx) error {
			got, err := g.RecheckGrant(ctx, w, c, false)
			if err == nil {
				f.checkLocked("SELECT id FROM accounts WHERE id=$1 FOR UPDATE NOWAIT", f.account)
				f.checkLocked("SELECT id FROM account_members WHERE id=$1 FOR UPDATE NOWAIT", id)
				if !reflect.DeepEqual(got, w.MemberGrant) {
					t.Errorf("returned a different grant: %+v", got)
				}
			} else if got.ID != uuid.Nil {
				t.Errorf("leaked rejected grant %s", got.ID)
			}
			return err
		})
		if !errors.Is(err, reason) {
			t.Errorf("recheck=%v, want %v", err, reason)
		}
	}
	check(t, want, grantClaim(), nil)
	for _, name := range []string{"id", "account", "provider", "key", "login", "role", "origin", "revision", "host", "holder", "revoked",
		"grain", "policy", "disabled", "claim-provider", "claim-login", "claim-host", "claim-id", "no-proof"} {
		t.Run(name, func(t *testing.T) {
			w, c, reason := want, grantClaim(), ErrGrantConflict
			switch name {
			case "id":
				w.ID = uuid.New()
				reason = pgx.ErrNoRows
			case "account":
				w.AccountID = f.other
			case "provider":
				w.Provider = "gitlab"
			case "key":
				w.AccountKey = "other"
			case "login":
				w.MemberRef = new("other")
			case "role":
				w.Role = nil
			case "origin":
				w.Origin = "invited"
			case "revision":
				w.GrantRevision++
			case "host":
				w.ForgeHost = new("forge")
			case "holder":
				w.ForgeUserID = new(int64(43))
			case "revoked":
				w.RevokedAt = w.CreatedAt
			case "grain":
				w.Granularity = "user"
			case "policy":
				w.AutoJoinRole = new("member")
			case "disabled":
				w.AutoJoinRole = nil
			case "claim-provider":
				c.Provider = "gitlab"
			case "claim-login":
				c.MemberRef = "other"
			case "claim-host":
				c.ForgeHost = new("forge")
			case "claim-id":
				c.ForgeUserID = new(int64(43))
			case "no-proof":
				c.ForgeHost = nil
			}
			// A provider mismatch would also make the conflict lookup miss.
			// Isolate the snapshot decision before that second fence.
			if name == "claim-provider" && (GrantTx{Account: grantPolicy(f)}).matchesSnapshot(want.MemberGrant, w, c) {
				t.Error("snapshot accepted a different claim provider")
			}
			check(t, w, c, reason)
		})
	}
	f.exec("UPDATE account_members SET revoked_at=now() WHERE id=$1", id)
	check(t, want, grantClaim(), ErrGrantConflict)
	f.exec("UPDATE account_members SET revoked_at=NULL,origin='invited',role=NULL,forge_host=NULL,forge_user_id=NULL WHERE id=$1", id)
	rows, err := accountdb.New(f.pool).ListGrantInventory(ctx)
	grantOK(t, err)
	f.exec("UPDATE accounts SET auto_join_role=NULL WHERE id=$1", f.account)
	f.exec(`INSERT INTO account_members(id,account_id,member_ref,forge_host,forge_user_id)
		VALUES($1,$2,'alice','forge:443',42)`, uuid.New(), f.other)
	check(t, rows[0], grantClaim(), nil)
	f.exec(`INSERT INTO account_members(id,account_id,member_ref,retired_member_ref,revoked_at,forge_host,forge_user_id)
		VALUES($1,$2,NULL,'former',now(),'forge:443',42)`, uuid.New(), f.account)
	check(t, rows[0], grantClaim(), ErrGrantConflict)
	uncertain := grantClaim()
	uncertain.ForgeHost = nil
	check(t, rows[0], uncertain, ErrGrantConflict)
}

func TestAutoJoinGrantMint(t *testing.T) {
	for _, name := range []string{"bound", "unsupported", "enterprise", "reserved", "provider", "commit"} {
		t.Run(name, func(t *testing.T) {
			f := newGrantQueryFixture(t)
			ctx := t.Context()
			p, c := grantPolicy(f), grantClaim()
			switch name {
			case "unsupported":
				c.ForgeHost = nil
			case "enterprise":
				p.Granularity = "enterprise"
				f.exec("UPDATE accounts SET granularity='enterprise' WHERE id=$1", f.account)
			case "reserved":
				c.ForgeHost = nil
				f.exec(`INSERT INTO account_members(id,account_id,member_ref,retired_member_ref,revoked_at,forge_host,forge_user_id)
					VALUES($1,$2,NULL,'former',now(),'forge:443',42)`, uuid.New(), f.account)
			case "provider":
				c.Provider = "gitlab"
			case "commit":
				f.exec(`CREATE FUNCTION block_commit() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN RAISE EXCEPTION 'commit failed'; END $$;
				CREATE CONSTRAINT TRIGGER block_commit AFTER INSERT ON account_members
				DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION block_commit()`)
			}
			got, err := AutoJoinGrant(ctx, grantWriter(f), p, c)
			if name == "commit" {
				if err == nil || !strings.Contains(err.Error(), "commit failed") {
					t.Errorf("commit error=%v", err)
				}
			} else {
				grantOK(t, err)
			}
			rows, err := accountdb.New(f.pool).ListGrantInventory(ctx)
			grantOK(t, err)
			if name == "reserved" || name == "provider" || name == "commit" {
				if got != nil || len(rows) > 0 && (len(rows) != 1 || rows[0].MemberRef != nil) {
					t.Errorf("unexpected mint: got=%+v rows=%+v", got, rows)
				}
				return
			}
			if got == nil || len(rows) != 1 || !reflect.DeepEqual(*got, rows[0]) || got.Origin != "auto_join" || *got.Role != "admin" || got.GrantRevision != 1 {
				t.Fatalf("wrong automatic snapshot: got=%+v rows=%+v", got, rows)
			}
			if name == "bound" {
				if *got.ForgeHost != "forge:443" || *got.ForgeUserID != 42 {
					t.Errorf("wrong binding: %+v", got)
				}
			} else if got.ForgeHost != nil || got.ForgeUserID != nil {
				t.Errorf("unexpected binding: %+v", got)
			}
		})
	}
}

func TestGrantStatementFaults(t *testing.T) {
	for _, stmt := range []string{"LockMemberGrant", "ListGrantConflicts", "UpdateMemberGrant", "LatestGrantSessionIssue", "LockGrantSessions", "RevokeGrantSessions", "ReadGrantSessions"} {
		t.Run(stmt, func(t *testing.T) {
			f := newGrantQueryFixture(t)
			ctx := t.Context()
			id := f.grant("alice")
			sid := f.session(f.account, f.user, &id)
			before, err := accountdb.New(f.pool).ListGrantInventory(ctx)
			grantOK(t, err)
			q := grantWriterWithFault(f, stmt)
			err = WithGrantTransaction(ctx, q, f.account, func(g GrantTx) error {
				m, err := g.RecheckGrant(ctx, before[0], grantClaim(), false)
				if err != nil {
					return err
				}
				p := grantUpdate(m)
				p.MemberRef = new("moved")
				if _, err = g.updateGrant(ctx, p); err != nil {
					return err
				}
				_, err = g.endGrantSessions(ctx, m, false)
				return err
			})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("%s error=%v", stmt, err)
			}
			after, err := accountdb.New(f.pool).ListGrantInventory(ctx)
			grantOK(t, err)
			var live bool
			grantOK(t, f.pool.QueryRow(ctx, "SELECT revoked_at IS NULL FROM sessions WHERE id=$1", sid).Scan(&live))
			if !live || !reflect.DeepEqual(before, after) {
				t.Errorf("%s failed to roll back", stmt)
			}
			if stmt == "ListGrantConflicts" {
				for _, c := range []accountdb.ListGrantConflictsParams{grantClaim(), {Provider: "github", MemberRef: "alice"}} {
					if got, err := AutoJoinGrant(ctx, q, grantPolicy(f), c); got != nil || !errors.Is(err, context.Canceled) {
						t.Errorf("reservation fault: got=%v err=%v", got, err)
					}
				}
			}
		})
	}
}

func TestGrantSweepEvidence(t *testing.T) {
	f := newGrantQueryFixture(t)
	ctx := t.Context()
	id := f.grant("alice")
	f.session(f.account, f.user, &id)
	f.exec("INSERT INTO account_members(id,account_id,member_ref,role) VALUES($1,$2,'other','member')", uuid.New(), f.other)
	rows, err := accountdb.New(f.pool).ListGrantInventory(ctx)
	grantOK(t, err)
	err = WithGrantTransaction(ctx, grantWriter(f), f.account, func(g GrantTx) error {
		m, err := g.lockGrant(ctx, id)
		if err != nil {
			return err
		}
		p := grantUpdate(rows[1].MemberGrant)
		p.MemberRef = new("changed")
		if _, err := g.updateGrant(ctx, p); !errors.Is(err, ErrGrantConflict) {
			t.Errorf("foreign account write=%v", err)
		}
		for _, name := range []string{"no-host", "no-id", "retired"} {
			bad := m
			switch name {
			case "no-host":
				bad.ForgeUserID = new(int64(42))
			case "no-id":
				bad.ForgeHost = new("forge")
			case "retired":
				bad.MemberRef = nil
			}
			if _, err := g.endGrantSessions(ctx, bad, name != "retired"); !errors.Is(err, ErrGrantConflict) {
				t.Errorf("%s sweep=%v", name, err)
			}
		}
		return nil
	})
	grantOK(t, err)
	after, err := accountdb.New(f.pool).ListGrantInventory(ctx)
	grantOK(t, err)
	if !reflect.DeepEqual(rows, after) {
		t.Error("wrote outside locked account")
	}
	// Equal counts alone cannot establish that the selected, updated and
	// read-back UUIDs are the same. Change just one set at a time.
	selected := []uuid.UUID{uuid.New()}
	read := []accountdb.ReadGrantSessionsRow{{ID: selected[0], RevokedAt: rows[0].CreatedAt}}
	if n, err := verifyGrantSweep(selected, []uuid.UUID{uuid.New()}, read); n != 0 || err == nil {
		t.Errorf("substituted update accepted: n=%d err=%v", n, err)
	}
	read[0].ID = uuid.New()
	if n, err := verifyGrantSweep(selected, selected, read); n != 0 || err == nil {
		t.Errorf("substituted readback accepted: n=%d err=%v", n, err)
	}
}
