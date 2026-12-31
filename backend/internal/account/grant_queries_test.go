package account

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

//go:embed queries.sql
var grantSQL string

//go:embed db/queries.sql.go
var grantMirror string

func TestGrantQueries(t *testing.T) {
	t.Run("legacy-upserts", testLegacyGrantUpserts)
	t.Run("exact", testExactGrantUpdate)
	t.Run("delete-login-only", testDeleteLoginOnlyGrant)
	t.Run("policy", testGrantPolicy)
	t.Run("link", testGrantLink)
	t.Run("role", testGrantRole)
	t.Run("projection", testGrantProjection)
	t.Run("inventory", testGrantInventory)
	t.Run("sweep", testGrantSweep)
	t.Run("tenant", testGrantTenant)
	t.Run("freshness", testGrantFreshnessQuery)
	t.Run("mirror", testGrantMirror)
	t.Run("query-error", testGrantQueryError)
}

// Seed committed rows independently of the statements under test. Hold the
// writer connection until cleanup so pool readbacks use another connection.
type grantQueryFixture struct {
	t                    *testing.T
	pool                 *pgxpool.Pool
	account, other, user uuid.UUID
}

func newGrantQueryFixture(t *testing.T) grantQueryFixture {
	f := grantQueryFixture{t, pgtest.NewPool(t), uuid.New(), uuid.New(), uuid.New()}
	f.exec(`INSERT INTO accounts(id,account_key,granularity,auto_join_role)
		VALUES ($1,'acme','organization','admin'),($2,'other','organization',NULL)`, f.account, f.other)
	f.exec(`INSERT INTO users(id,github_user_id,github_login,name) VALUES ($1,42,'alice','Alice')`, f.user)
	return f
}

func (f grantQueryFixture) exec(sql string, args ...any) {
	f.t.Helper()
	_, err := f.pool.Exec(f.t.Context(), sql, args...)
	grantOK(f.t, err)
}

func grantOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f grantQueryFixture) queries() (*accountdb.Queries, func()) {
	t := f.t
	ctx := t.Context()
	conn, err := f.pool.Acquire(ctx)
	grantOK(t, err)
	t.Cleanup(conn.Release)
	tx, err := conn.Begin(ctx)
	grantOK(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	grantOK(t, postgres.SetTenant(ctx, tx, f.account.String()))
	return accountdb.New(tx), func() { grantOK(t, tx.Commit(ctx)) }
}

func (f grantQueryFixture) grant(ref string) uuid.UUID {
	id := uuid.New()
	f.exec(`INSERT INTO account_members(id,account_id,member_ref,role)
		VALUES ($1,$2,$3,'admin')`, id, f.account, ref)
	return id
}

func (f grantQueryFixture) session(account, user uuid.UUID, link *uuid.UUID) uuid.UUID {
	id := uuid.New()
	f.exec(`INSERT INTO sessions(id,user_id,account_id,admitted_grant_id,token_hash,sliding_expires_at,absolute_expires_at)
		VALUES ($1,$2,$3,$4,$5,now()+interval '1 day',now()+interval '7 days')`, id, user, account, link, id.String())
	return id
}

func (f grantQueryFixture) observe(id uuid.UUID, subject, host string, number int64) {
	f.exec(`UPDATE sessions SET forge_subject=$2,forge_host=$3,forge_user_id=$4 WHERE id=$1`, id, subject, host, number)
}

func testLegacyGrantUpserts(t *testing.T) {
	for _, writer := range []string{"UpsertAccountMember", "UpsertInvitedAccountMember", "UpsertAccountMemberWithOrigin"} {
		t.Run(writer, func(t *testing.T) {
			f := newGrantQueryFixture(t)
			ctx := t.Context()
			bound, revoked := f.grant("bound"), f.grant("revoked")
			f.exec("UPDATE account_members SET forge_host='forge',forge_user_id=42 WHERE id=$1", bound)
			f.exec("UPDATE account_members SET revoked_at=now() WHERE id=$1", revoked)
			q, commit := f.queries()
			for _, ref := range []string{"bound", "revoked", "free"} {
				p := accountdb.UpsertAccountMemberParams{ID: uuid.New(), AccountID: f.account, Provider: "github", MemberRef: ref, Role: new("member")}
				var err error
				switch writer {
				case "UpsertAccountMember":
					_, err = q.UpsertAccountMember(ctx, p)
				case "UpsertInvitedAccountMember":
					_, err = q.UpsertInvitedAccountMember(ctx, accountdb.UpsertInvitedAccountMemberParams(p))
				case "UpsertAccountMemberWithOrigin":
					err = q.UpsertAccountMemberWithOrigin(ctx, accountdb.UpsertAccountMemberWithOriginParams{
						ID: p.ID, AccountID: p.AccountID, Provider: p.Provider, MemberRef: ref, Role: p.Role, Origin: "auto_join"})
				}
				if ref == "free" || writer == "UpsertAccountMemberWithOrigin" {
					grantOK(t, err)
				} else if !errors.Is(err, pgx.ErrNoRows) {
					t.Errorf("%s conflict = %v, want no rows", ref, err)
				}
			}
			commit()
			for _, ref := range []string{"bound", "revoked", "free"} {
				var role, origin string
				var revision int64
				grantOK(t, f.pool.QueryRow(ctx, "SELECT role,origin,grant_revision FROM account_members WHERE member_ref=$1", ref).Scan(&role, &origin, &revision))
				if ref == "free" {
					if role != "member" {
						t.Errorf("new role = %s", role)
					}
				} else if role != "admin" || origin != "invited" || revision != 1 {
					t.Errorf("%s overwritten: role=%s origin=%s revision=%d", ref, role, origin, revision)
				}
			}
		})
	}
}

func testDeleteLoginOnlyGrant(t *testing.T) {
	f := newGrantQueryFixture(t)
	ctx := t.Context()
	q, commit := f.queries()
	cases := []string{"active", "bound", "foreign", "stale", "renamed", "wrong-id"}
	for _, name := range cases {
		m := accountdb.MemberGrant{ID: f.grant(name), AccountID: f.account, MemberRef: &name, GrantRevision: 1}
		if name != "active" {
			f.exec("UPDATE account_members SET revoked_at=now() WHERE id=$1", m.ID)
		}
		switch name {
		case "bound":
			f.exec("UPDATE account_members SET forge_host='forge',forge_user_id=42 WHERE id=$1", m.ID)
		case "foreign":
			m.AccountID = f.other
		case "stale":
			m.GrantRevision++
		case "renamed":
			m.MemberRef = new("other")
		case "wrong-id":
			m.ID = uuid.New()
		}
		if err := q.DeleteLoginOnlyGrant(ctx, m); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("deleted %s grant: %v", name, err)
		}
	}
	commit()
	var count int
	grantOK(t, f.pool.QueryRow(ctx, "SELECT count(*) FROM account_members").Scan(&count))
	if count != len(cases) {
		t.Fatalf("unexpected committed deletion: %d grants remain", count)
	}
}

func testExactGrantUpdate(t *testing.T) {
	f := newGrantQueryFixture(t)
	ctx := t.Context()
	id := f.grant("alice")
	f.exec("UPDATE account_members SET role=NULL, forge_host='forge:443',forge_user_id=42 WHERE id=$1", id)
	q, commit := f.queries()
	a, err := q.LockGrantAccount(ctx, f.account)
	grantOK(t, err)
	if a.ID != f.account || a.AccountKey != "acme" || a.Provider != "github" || a.Granularity != "organization" || *a.AutoJoinRole != "admin" {
		t.Fatalf("locked account = %+v", a)
	}
	f.checkLocked("SELECT id FROM accounts WHERE id=$1 FOR UPDATE NOWAIT", f.account)
	_, err = q.LockGrantAccount(ctx, uuid.New())
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("missing account lock = %v", err)
	}
	m, err := q.LockMemberGrant(ctx, accountdb.LockMemberGrantParams{AccountID: f.account, ID: id})
	grantOK(t, err)
	f.checkLocked("SELECT id FROM account_members WHERE id=$1 FOR UPDATE NOWAIT", id)
	_, err = q.LockMemberGrant(ctx, accountdb.LockMemberGrantParams{AccountID: f.account, ID: uuid.New()})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("missing grant lock = %v", err)
	}
	if m.ID != id || m.Role != nil || m.GrantRevision != 1 || m.RevokedAt.Valid || *m.ForgeHost != "forge:443" || *m.ForgeUserID != 42 {
		t.Fatalf("locked grant = %+v", m)
	}
	_, err = q.LockMemberGrant(ctx, accountdb.LockMemberGrantParams{AccountID: f.other, ID: id})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("cross-account lock = %v", err)
	}
	p := accountdb.UpdateMemberGrantParams{Expected: m, MemberRef: m.MemberRef, Role: new("member"), Origin: m.Origin, ForgeHost: m.ForgeHost, ForgeUserID: m.ForgeUserID}
	for _, tc := range []struct {
		name   string
		change func(*accountdb.MemberGrant)
	}{
		{"id", func(g *accountdb.MemberGrant) { g.ID = uuid.New() }},
		{"account", func(g *accountdb.MemberGrant) { g.AccountID = f.other }},
		{"provider", func(g *accountdb.MemberGrant) { g.Provider = "gitlab" }},
		{"ref", func(g *accountdb.MemberGrant) { g.MemberRef = new("bob") }},
		{"retired-ref", func(g *accountdb.MemberGrant) { g.RetiredMemberRef = new("bob") }},
		{"revision", func(g *accountdb.MemberGrant) { g.GrantRevision++ }},
		{"role", func(g *accountdb.MemberGrant) { g.Role = new("admin") }},
		{"origin", func(g *accountdb.MemberGrant) { g.Origin = "auto_join" }},
		{"host", func(g *accountdb.MemberGrant) { g.ForgeHost = new("forge") }},
		{"holder", func(g *accountdb.MemberGrant) { g.ForgeUserID = new(int64(43)) }},
		{"revocation", func(g *accountdb.MemberGrant) { g.RevokedAt = g.CreatedAt }},
	} {
		stale := p
		tc.change(&stale.Expected)
		got, err := q.UpdateMemberGrant(ctx, stale)
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("stale %s returned revision %d, err=%v", tc.name, got.GrantRevision, err)
		}
	}
	commit()
	var unchanged bool
	grantOK(t, f.pool.QueryRow(ctx, "SELECT role IS NULL AND grant_revision=1 FROM account_members WHERE id=$1", id).Scan(&unchanged))
	if !unchanged {
		t.Fatal("stale write committed")
	}
	q, commit = f.queries()
	p.Revoked = true
	r, err := q.UpdateMemberGrant(ctx, p)
	grantOK(t, err)
	if !r.RevokedAt.Valid || r.GrantRevision != 2 || *r.Role != "member" || r.ID != id {
		t.Fatalf("revoked = %+v", r)
	}
	commit()
	q, commit = f.queries()
	p.Expected, p.MemberRef = r, nil
	retired, err := q.UpdateMemberGrant(ctx, p)
	grantOK(t, err)
	if retired.ID != id || retired.MemberRef != nil || *retired.RetiredMemberRef != "alice" || retired.GrantRevision != 3 || retired.RevokedAt != r.RevokedAt {
		t.Fatalf("retired = %+v", retired)
	}
	commit()
	var preserved bool
	grantOK(t, f.pool.QueryRow(ctx, `SELECT member_ref IS NULL AND retired_member_ref='alice'
		AND grant_revision=3 AND revoked_at=$2 AND forge_user_id=42 FROM account_members WHERE id=$1`, id, r.RevokedAt).Scan(&preserved))
	if !preserved {
		t.Error("retirement lost original identity or revocation")
	}
}

func testGrantPolicy(t *testing.T) {
	f := newGrantQueryFixture(t)
	ctx := t.Context()
	p := accountdb.InsertAutoJoinGrantParams{ID: uuid.New(), AccountID: f.account, Provider: "github", MemberRef: "alice",
		AccountKey: "acme", Granularity: "organization", AutoJoinRole: "admin", ForgeHost: new("forge"), ForgeUserID: new(int64(42))}
	q, commit := f.queries()
	for _, field := range []string{"account", "provider", "key", "grain", "role", "disabled"} {
		bad := p
		switch field {
		case "account":
			bad.AccountID = uuid.New()
		case "provider":
			bad.Provider = "gitlab"
		case "key":
			bad.AccountKey = "elsewhere"
		case "grain":
			bad.Granularity = "user"
		case "role":
			bad.AutoJoinRole = "member"
		case "disabled":
			bad.AccountID, bad.AccountKey, bad.ID = f.other, "other", uuid.New()
		}
		got, err := q.InsertAutoJoinGrant(ctx, bad)
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("%s policy inserted %s, err=%v", field, got.ID, err)
		}
	}
	commit()
	var count int
	grantOK(t, f.pool.QueryRow(ctx, "SELECT count(*) FROM account_members").Scan(&count))
	if count != 0 {
		t.Fatalf("mismatched policy committed %d grants", count)
	}
	revoked := f.grant("revoked")
	f.exec("UPDATE account_members SET revoked_at=now(),role='member',forge_host='forge',forge_user_id=44 WHERE id=$1", revoked)
	q, commit = f.queries()
	got, err := q.InsertAutoJoinGrant(ctx, p)
	grantOK(t, err)
	if got.ID != p.ID || got.AccountID != f.account || *got.MemberRef != "alice" || got.Origin != "auto_join" || *got.Role != "admin" || *got.ForgeUserID != 42 {
		t.Fatalf("mint = %+v", got)
	}
	p.ID, p.MemberRef, p.ForgeUserID = uuid.New(), "revoked", new(int64(43))
	_, err = q.InsertAutoJoinGrant(ctx, p)
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("occupied slot = %v", err)
	}
	p.MemberRef, p.ForgeUserID = "alias", new(int64(44))
	_, err = q.InsertAutoJoinGrant(ctx, p)
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("reserved holder = %v", err)
	}
	commit()
	var n int
	grantOK(t, f.pool.QueryRow(ctx, "SELECT count(*) FROM account_members WHERE id=$1 AND role='admin' AND origin='auto_join' AND forge_user_id=42", got.ID).Scan(&n))
	if n != 1 {
		t.Errorf("persisted automatic grants = %d", n)
	}
	grantOK(t, f.pool.QueryRow(ctx, "SELECT count(*) FROM account_members WHERE id=$1 AND role='member' AND revoked_at IS NOT NULL AND grant_revision=1", revoked).Scan(&n))
	if n != 1 {
		t.Error("automatic insert changed the revoked grant")
	}
}

func testGrantLink(t *testing.T) {
	f := newGrantQueryFixture(t)
	ctx := t.Context()
	g := f.grant("alice")
	otherUser, old := uuid.New(), uuid.New()
	f.exec("INSERT INTO users(id,github_user_id,github_login,name) VALUES ($1,43,'bob','Bob')", otherUser)
	fresh := f.session(f.account, f.user, nil)
	f.observe(fresh, "github:alice", "forge", 42)
	owner, tenant, linked := f.session(f.account, otherUser, nil), f.session(f.other, f.user, nil), f.session(f.account, f.user, &old)
	q, commit := f.queries()
	for _, tc := range []struct {
		name string
		id   uuid.UUID
		want int64
	}{
		{"owner", owner, 0}, {"tenant", tenant, 0}, {"linked", linked, 0}, {"unknown", uuid.New(), 0}, {"fresh", fresh, 1},
	} {
		n, err := q.LinkSessionGrant(ctx, accountdb.LinkSessionGrantParams{ID: tc.id, UserID: f.user, AccountID: f.account, AdmittedGrantID: g})
		grantOK(t, err)
		if n != tc.want {
			t.Errorf("%s affected %d, want %d", tc.name, n, tc.want)
		}
	}
	read := accountdb.GetSessionAdmissionParams{ID: fresh, AccountID: f.account, TokenHash: fresh.String()}
	receipt, err := q.GetSessionAdmission(ctx, read)
	grantOK(t, err)
	if receipt.ID != fresh || receipt.UserID != f.user || receipt.AccountID != f.account || receipt.AdmittedGrantID == nil || *receipt.AdmittedGrantID != g ||
		!receipt.TokenMatches || !receipt.IssuedAt.Valid ||
		*receipt.ForgeSubject != "github:alice" || *receipt.ForgeHost != "forge" || *receipt.ForgeUserID != 42 {
		t.Errorf("receipt = %+v", receipt)
	}
	unknown := read
	unknown.ID = uuid.New()
	_, err = q.GetSessionAdmission(ctx, unknown)
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("unknown session receipt = %v", err)
	}
	read.TokenHash = "wrong"
	wrong, err := q.GetSessionAdmission(ctx, read)
	grantOK(t, err)
	if wrong.TokenMatches {
		t.Error("accepted wrong token hash")
	}
	read.AccountID = f.other
	_, err = q.GetSessionAdmission(ctx, read)
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("other tenant receipt = %v", err)
	}
	commit()
	for id, want := range map[uuid.UUID]uuid.UUID{fresh: g, owner: uuid.Nil, tenant: uuid.Nil, linked: old} {
		var got uuid.UUID
		grantOK(t, f.pool.QueryRow(ctx, "SELECT coalesce(admitted_grant_id,$2) FROM sessions WHERE id=$1", id, uuid.Nil).Scan(&got))
		if got != want {
			t.Errorf("persisted link %s = %s, want %s", id, got, want)
		}
	}
}

func testGrantRole(t *testing.T) {
	f := newGrantQueryFixture(t)
	ctx := t.Context()
	g, other := f.grant("alice"), f.grant("bob")
	f.exec("UPDATE account_members SET forge_host='forge',forge_user_id=42 WHERE id=$1", g)
	live := f.session(f.account, f.user, &g)
	f.observe(live, "github:alice", "forge", 42)
	wrong := f.session(f.account, f.user, &other)
	missing, orphan := f.session(f.account, f.user, nil), f.session(f.account, f.user, new(uuid.New()))
	for _, id := range []uuid.UUID{wrong, missing, orphan} {
		f.observe(id, "github:alice", "forge", 42)
	}
	q, commit := f.queries()
	p := accountdb.GetSessionGrantRoleParams{SessionID: live, UserID: f.user, AccountID: f.account, Provider: "github", Subject: "github:alice"}
	row, err := q.GetSessionGrantRole(ctx, p)
	grantOK(t, err)
	if row.ID != g || *row.Role != "admin" || row.Origin != "invited" || *row.ForgeHost != "forge" || *row.ForgeUserID != 42 ||
		*row.ForgeSubject != "github:alice" || *row.SessionHost != "forge" || *row.SessionForgeUserID != 42 {
		t.Fatalf("role = %+v", row)
	}
	deny := func(name string, bad accountdb.GetSessionGrantRoleParams) {
		t.Helper()
		got, err := q.GetSessionGrantRole(ctx, bad)
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("%s returned grant %s, err=%v", name, got.ID, err)
		}
	}
	for name, id := range map[string]uuid.UUID{"wrong-grant": wrong, "null": missing, "orphan": orphan, "unknown": uuid.New()} {
		bad := p
		bad.SessionID = id
		deny(name, bad)
	}
	bad := p
	bad.UserID = uuid.New()
	deny("wrong owner", bad)
	bad = p
	bad.AccountID = f.other
	deny("wrong account", bad)
	bad = p
	bad.Provider = "gitlab"
	deny("wrong provider", bad)
	bad = p
	bad.Subject = "github:bob"
	deny("wrong subject", bad)
	for _, field := range []string{"revoked_at", "sliding_expires_at", "absolute_expires_at", "issued_at"} {
		id := f.session(f.account, f.user, &g)
		f.exec("UPDATE sessions SET "+field+"=now()-interval '1 day' WHERE id=$1", id)
		bad = p
		bad.SessionID = id
		deny(field, bad)
	}
	// READ COMMITTED sees the new states. Keep issuance later than every
	// grant update so the freshness check cannot mask the other refusals.
	f.exec("UPDATE sessions SET issued_at=now()+interval '1 hour' WHERE id=$1", live)
	f.exec("UPDATE account_members SET account_id=$2 WHERE id=$1", g, f.other)
	deny("cross-account link", p)
	f.exec("UPDATE account_members SET account_id=$2,revoked_at=now() WHERE id=$1", g, f.account)
	deny("revoked grant", p)
	f.exec("UPDATE account_members SET revoked_at=NULL,origin='auto_join' WHERE id=$1", g)
	f.exec("UPDATE accounts SET auto_join_role=NULL WHERE id=$1", f.account)
	deny("policy off", p)
	f.exec("UPDATE accounts SET auto_join_role='member' WHERE id=$1", f.account)
	deny("policy changed", p)
	f.exec("UPDATE accounts SET auto_join_role='admin' WHERE id=$1", f.account)
	row, err = q.GetSessionGrantRole(ctx, p)
	grantOK(t, err)
	if row.Origin != "auto_join" || *row.AutoJoinRole != "admin" {
		t.Errorf("enabled policy = %+v", row)
	}
	f.exec("UPDATE users SET provider='gitlab' WHERE id=$1", f.user)
	bad = p
	bad.Provider, bad.Subject = "gitlab", "gitlab:alice"
	deny("grant provider", bad)
	f.exec("UPDATE users SET provider='github' WHERE id=$1", f.user)
	f.exec("UPDATE account_members SET origin='invited',role=NULL,forge_host=NULL,forge_user_id=NULL WHERE id=$1", g)
	f.exec("UPDATE sessions SET forge_subject=NULL,forge_host=NULL,forge_user_id=NULL WHERE id=$1", live)
	row, err = q.GetSessionGrantRole(ctx, p)
	grantOK(t, err)
	if row.Role != nil || row.ForgeHost != nil || row.ForgeUserID != nil || row.SessionHost != nil || row.SessionForgeUserID != nil || row.ForgeSubject != nil {
		t.Errorf("unbound projection = %+v", row)
	}
	commit()
}

// Compare the membership statements to the executable mirror independently
// of the behavioral checks. The pre-existing pair query uses sqlc.arg.
func testGrantMirror(t *testing.T) {
	for _, part := range strings.Split(grantSQL, "-- name: ")[1:] {
		header, body, _ := strings.Cut(part, "\n")
		if !strings.Contains(header, "Member") && !strings.Contains(header, "Grant") && !strings.Contains(header, "Session") {
			continue
		}
		var lines []string
		for line := range strings.SplitSeq(body, "\n") {
			if !strings.HasPrefix(line, "--") {
				lines = append(lines, line)
			}
		}
		want := "-- name: " + header + "\n" + strings.TrimSuffix(strings.TrimSpace(strings.Join(lines, "\n")), ";") + "\n"
		if !strings.Contains(grantMirror, want) {
			t.Errorf("%s differs between queries.sql and db/queries.sql.go", header)
		}
	}
}

func testGrantProjection(t *testing.T) {
	f := newGrantQueryFixture(t)
	ctx := t.Context()
	bound, revoked, retired := f.grant("bound"), f.grant("revoked"), f.grant("retired")
	f.exec("UPDATE account_members SET forge_host='forge',forge_user_id=42 WHERE id=$1", bound)
	f.exec("UPDATE account_members SET revoked_at=now() WHERE id=$1", revoked)
	f.exec("UPDATE account_members SET revoked_at=now(), retired_member_ref=member_ref, member_ref=NULL, forge_host='forge', forge_user_id=43 WHERE id=$1", retired)
	q, commit := f.queries()
	for _, ref := range []string{"bound", "revoked", "retired"} {
		_, err := q.GetAccountMemberRole(ctx, accountdb.GetAccountMemberRoleParams{AccountID: f.account, Provider: "github", MemberRef: ref})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("%s login-only role = %v", ref, err)
		}
		grants, err := q.ListMemberGrantsByRef(ctx, accountdb.ListMemberGrantsByRefParams{Provider: "github", MemberRef: ref})
		grantOK(t, err)
		if len(grants) != 0 {
			t.Errorf("%s login-only grants = %v", ref, grants)
		}
	}
	p := accountdb.UpsertAccountMemberParams{ID: uuid.New(), AccountID: f.account, Provider: "github", MemberRef: "alice"}
	row, err := q.UpsertAccountMember(ctx, p)
	grantOK(t, err)
	if row.ID != p.ID || row.Role != nil || row.MemberRef != "alice" || !row.CreatedAt.Valid || !row.UpdatedAt.Valid {
		t.Fatalf("compatibility member = %+v", row)
	}
	role, err := q.GetAccountMemberRole(ctx, accountdb.GetAccountMemberRoleParams{AccountID: f.account, Provider: "github", MemberRef: "alice"})
	grantOK(t, err)
	if role != nil {
		t.Errorf("NULL role returned %v", role)
	}
	grants, err := q.ListMemberGrantsByRef(ctx, accountdb.ListMemberGrantsByRefParams{Provider: "github", MemberRef: "alice"})
	grantOK(t, err)
	if len(grants) != 1 || grants[0].Origin != "invited" || grants[0].AccountID != f.account {
		t.Errorf("login grants = %v", grants)
	}
	current, err := q.ListAccountMembers(ctx, f.account)
	grantOK(t, err)
	if len(current) != 2 || current[0].ID != bound || current[1].ID != p.ID {
		t.Errorf("current members = %v", current)
	}
	roster, err := q.ListAccountMembersWithAccountKey(ctx)
	grantOK(t, err)
	if len(roster) != 2 || roster[0].ID != bound || roster[1].ID != p.ID || roster[1].Role != nil {
		t.Errorf("roster = %v", roster)
	}
	commit()
}

func testGrantInventory(t *testing.T) {
	f := newGrantQueryFixture(t)
	ctx := t.Context()
	old, revoked := f.grant("alice"), f.grant("bob")
	f.exec(`UPDATE account_members SET member_ref=NULL,retired_member_ref='alice',revoked_at=now(),
		forge_host='forge:443',forge_user_id=42,role=NULL,origin='auto_join',grant_revision=7 WHERE id=$1`, old)
	f.exec("UPDATE account_members SET revoked_at=now() WHERE id=$1", revoked)
	lab, labGrant, other := uuid.New(), uuid.New(), uuid.New()
	f.exec("INSERT INTO accounts(id,provider,account_key,granularity) VALUES ($1,'gitlab','acme','group')", lab)
	f.exec(`INSERT INTO account_members(id,account_id,provider,member_ref,forge_host,forge_user_id)
		VALUES ($1,$2,'gitlab','alice','forge:443',42),($3,$4,'github','alias','elsewhere',42)`, labGrant, lab, other, f.other)
	q, commit := f.queries()
	p := accountdb.InsertInvitedGrantParams{ID: uuid.New(), AccountID: f.account, Provider: "github",
		MemberRef: "alice", Role: "member", ForgeHost: new("forge:443"), ForgeUserID: new(int64(44))}
	g, err := q.InsertInvitedGrant(ctx, p)
	grantOK(t, err)
	if g.ID != p.ID || g.Origin != "invited" || *g.MemberRef != "alice" || *g.Role != "member" || g.GrantRevision != 1 || *g.ForgeUserID != 44 {
		t.Fatalf("new invitation = %+v", g)
	}
	p.ID, p.MemberRef = uuid.New(), "reserved"
	p.ForgeUserID = new(int64(42))
	_, err = q.InsertInvitedGrant(ctx, p)
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("reserved invitation = %v", err)
	}
	p.MemberRef, p.ForgeUserID = "bob", new(int64(46))
	_, err = q.InsertInvitedGrant(ctx, p)
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("revoked invitation = %v", err)
	}
	rows, err := q.ListGrantInventory(ctx)
	grantOK(t, err)
	if len(rows) != 5 {
		t.Fatalf("inventory = %+v", rows)
	}
	first := rows[0]
	if first.ID != old || first.MemberRef != nil || *first.RetiredMemberRef != "alice" || first.Role != nil || first.Origin != "auto_join" ||
		!first.RevokedAt.Valid || first.GrantRevision != 7 ||
		first.AccountKey != "acme" || *first.AutoJoinRole != "admin" || first.Granularity != "organization" || *first.ForgeHost != "forge:443" || *first.ForgeUserID != 42 {
		t.Errorf("historical row = %+v", first)
	}
	if rows[1].ID != revoked || !rows[1].RevokedAt.Valid || *rows[1].MemberRef != "bob" || rows[1].RetiredMemberRef != nil ||
		rows[2].ID != g.ID || rows[3].AutoJoinRole != nil || rows[4].ID != labGrant {
		t.Errorf("inventory projections = %+v", rows)
	}
	for _, tc := range []struct {
		ref    string
		host   *string
		number *int64
		want   []uuid.UUID
	}{
		{"bob", nil, nil, []uuid.UUID{revoked}},
		{"alice", nil, nil, []uuid.UUID{g.ID}},
		{"alice", new("forge:443"), new(int64(42)), []uuid.UUID{old, g.ID}},
		{"new", new("forge"), new(int64(42)), nil},
		{"new", nil, new(int64(42)), []uuid.UUID{old, other}},
	} {
		got, err := q.ListGrantConflicts(ctx, accountdb.ListGrantConflictsParams{Provider: "github", MemberRef: tc.ref, ForgeHost: tc.host, ForgeUserID: tc.number})
		grantOK(t, err)
		var ids []uuid.UUID
		for _, r := range got {
			ids = append(ids, r.ID)
		}
		checkGrantIDs(t, tc.ref, ids, tc.want)
	}
	commit()
	var n int
	grantOK(t, f.pool.QueryRow(ctx, "SELECT count(*) FROM account_members WHERE id=$1 AND role='member' AND origin='invited'", g.ID).Scan(&n))
	if n != 1 {
		t.Errorf("persisted invitations = %d", n)
	}
}

func checkGrantIDs(t *testing.T, label string, got, want []uuid.UUID) {
	t.Helper()
	order := func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }
	slices.SortFunc(got, order)
	slices.SortFunc(want, order)
	if !slices.Equal(got, want) {
		t.Errorf("%s IDs = %v, want %v", label, got, want)
	}
}

func testGrantTenant(t *testing.T) {
	f := newGrantQueryFixture(t)
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	grantOK(t, err)
	defer tx.Rollback(ctx)
	q := accountdb.New(tx)
	unset, err := q.CurrentGrantTenant(ctx)
	grantOK(t, err)
	if unset != nil {
		t.Errorf("new connection already scoped to %q", *unset)
	}
	if q.DBTX() != tx {
		t.Fatal("hand-written DBTX accessor lost the transaction; keep it in account/db and account/README.md")
	}
	for _, want := range []string{"", f.other.String(), f.account.String()} {
		_, err := tx.Exec(ctx, "SELECT set_config('app.account_id',$1,true)", want)
		grantOK(t, err)
		got, err := q.CurrentGrantTenant(ctx)
		grantOK(t, err)
		if got == nil || *got != want {
			t.Errorf("tenant = %v, want %q", got, want)
		}
	}
}

func (f grantQueryFixture) checkLocked(query string, id uuid.UUID) {
	f.t.Helper()
	_, err := f.pool.Exec(f.t.Context(), query, id)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		f.t.Errorf("%s: expected lock_not_available, got %v", query, err)
	}
}

func testGrantSweep(t *testing.T) {
	f := newGrantQueryFixture(t)
	ctx := t.Context()
	g, other := f.grant("alice"), f.grant("bob")
	bob, lab := uuid.New(), uuid.New()
	f.exec(`INSERT INTO users(id,provider,github_user_id,github_login,name)
		VALUES ($1,'github',43,'bob','Bob'),($2,'gitlab',42,'alice','Alice')`, bob, lab)
	linked := func(user uuid.UUID) uuid.UUID { return f.session(f.account, user, &g) }
	legacy := func(user uuid.UUID) uuid.UUID { return f.session(f.account, user, nil) }
	good, conflict, wrongID, wrongProvider, old, oldConflict := linked(f.user), linked(f.user), linked(f.user), linked(f.user), linked(f.user), linked(bob)
	otherProvider := linked(lab)
	f.observe(good, "github:former", "forge", 42)
	f.observe(conflict, "github:alice", "forge:443", 42)
	f.observe(wrongID, "github:alice", "forge", 43)
	f.observe(wrongProvider, "gitlab:alice", "forge", 42)
	renamed, subject, unobserved := legacy(f.user), legacy(bob), legacy(f.user)
	f.observe(renamed, "github:former", "forge", 42)
	f.observe(subject, "github:alice", "forge", 43)
	f.observe(legacy(f.user), "github:other", "forge:443", 42)
	f.observe(legacy(f.user), "gitlab:alice", "forge", 42)
	f.observe(legacy(f.user), "github", "forge", 42)
	f.observe(legacy(f.user), "github:other", "forge", 43)
	legacy(bob)
	legacy(lab)
	neighbor := f.session(f.account, f.user, &other)
	outside := f.session(f.other, f.user, &g)
	prior := linked(f.user)
	f.exec("UPDATE sessions SET revoked_at='2001-01-01' WHERE id=$1", prior)
	f.exec("UPDATE sessions SET sliding_expires_at=now()-interval '1 hour' WHERE id=$1", oldConflict)
	q, commit := f.queries()
	p := accountdb.LockGrantSessionsParams{AccountID: f.account, GrantID: g, Provider: "github", MemberRef: "alice",
		ForgeHost: new("forge"), ForgeUserID: new(int64(42)), EnrollmentOnly: true}
	mismatched, err := q.LockGrantSessions(ctx, p)
	grantOK(t, err)
	checkGrantIDs(t, "enrollment", mismatched, []uuid.UUID{conflict, wrongID, wrongProvider, oldConflict, otherProvider})
	f.checkLocked("SELECT id FROM sessions WHERE id=$1 FOR UPDATE NOWAIT", conflict)
	p.EnrollmentOnly = false
	linkedIDs := []uuid.UUID{good, conflict, wrongID, wrongProvider, old, oldConflict, otherProvider}
	login := p
	login.ForgeHost, login.ForgeUserID = nil, nil
	byLogin, err := q.LockGrantSessions(ctx, login)
	grantOK(t, err)
	checkGrantIDs(t, "login", byLogin, append(slices.Clone(linkedIDs), subject, unobserved))
	selected, err := q.LockGrantSessions(ctx, p)
	grantOK(t, err)
	want := append(slices.Clone(linkedIDs), renamed, unobserved)
	checkGrantIDs(t, "holder", selected, want)
	// Even a supplied ID must be in this account and still unrevoked.
	decoys := accountdb.GrantSessionIDs{AccountID: f.account, IDs: []uuid.UUID{outside, prior}}
	skipped, err := q.RevokeGrantSessions(ctx, decoys)
	grantOK(t, err)
	checkGrantIDs(t, "protected", skipped, nil)
	external, err := q.ReadGrantSessions(ctx, accountdb.GrantSessionIDs{AccountID: f.account, IDs: []uuid.UUID{outside}})
	grantOK(t, err)
	if len(external) != 0 {
		t.Errorf("cross-account read returned %d sessions", len(external))
	}
	ids := accountdb.GrantSessionIDs{AccountID: f.account, IDs: selected}
	revoked, err := q.RevokeGrantSessions(ctx, ids)
	grantOK(t, err)
	checkGrantIDs(t, "revoked", revoked, want)
	read, err := q.ReadGrantSessions(ctx, ids)
	grantOK(t, err)
	var got []uuid.UUID
	for _, r := range read {
		if !r.RevokedAt.Valid {
			t.Errorf("unrevoked %s", r.ID)
		}
		got = append(got, r.ID)
	}
	checkGrantIDs(t, "readback", got, want)
	commit()
	rows, err := f.pool.Query(ctx, "SELECT id FROM sessions WHERE revoked_at IS NOT NULL")
	grantOK(t, err)
	durable, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	grantOK(t, err)
	checkGrantIDs(t, "committed", durable, append(want, prior))
	var preserved bool
	grantOK(t, f.pool.QueryRow(ctx, `SELECT (SELECT revoked_at='2001-01-01' FROM sessions WHERE id=$1)
		AND (SELECT revoked_at IS NULL FROM sessions WHERE id=$2)`, prior, neighbor).Scan(&preserved))
	if !preserved {
		t.Error("changed prior revocation or another grant's session")
	}
}

func testGrantFreshnessQuery(t *testing.T) {
	f := newGrantQueryFixture(t)
	ctx := t.Context()
	g := f.grant("alice")
	live := f.session(f.account, f.user, &g)
	older := f.session(f.account, f.user, &g)
	f.exec("UPDATE sessions SET issued_at=now()-interval '1 hour' WHERE id=$1", older)
	for _, field := range []string{"sliding_expires_at", "absolute_expires_at", "revoked_at"} {
		id := f.session(f.account, f.user, &g)
		f.exec("UPDATE sessions SET "+field+"=now()-interval '1 minute',issued_at=now()+interval '1 hour' WHERE id=$1", id)
	}
	otherGrant, otherAccount := f.session(f.account, f.user, new(uuid.New())), f.session(f.other, f.user, &g)
	f.exec("UPDATE sessions SET issued_at=now()+interval '1 hour' WHERE id IN ($1,$2)", otherGrant, otherAccount)
	q, commit := f.queries()
	var want pgtype.Timestamptz
	grantOK(t, f.pool.QueryRow(ctx, "SELECT issued_at FROM sessions WHERE id=$1", live).Scan(&want))
	p := accountdb.LatestGrantSessionIssueParams{AccountID: f.account, AdmittedGrantID: g}
	latest, err := q.LatestGrantSessionIssue(ctx, p)
	grantOK(t, err)
	if !latest.Valid || latest != want {
		t.Errorf("latest live issue = %v, want %v", latest, want)
	}
	p.AdmittedGrantID = uuid.New()
	none, err := q.LatestGrantSessionIssue(ctx, p)
	grantOK(t, err)
	if none.Valid {
		t.Errorf("unused grant issue = %v", none)
	}
	commit()
}

// An unavailable transaction must not look like an empty result, especially
// for conflict detection and session sweeps.
func testGrantQueryError(t *testing.T) {
	f := newGrantQueryFixture(t)
	ctx := t.Context()
	q, commit := f.queries()
	commit()
	check := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, pgx.ErrTxClosed) {
			t.Errorf("%s returned %v, want closed transaction", name, err)
		}
	}
	_, err := q.ListGrantInventory(ctx)
	check("inventory", err)
	_, err = q.ListGrantConflicts(ctx, accountdb.ListGrantConflictsParams{})
	check("conflicts", err)
	_, err = q.LockGrantSessions(ctx, accountdb.LockGrantSessionsParams{})
	check("selection", err)
	_, err = q.RevokeGrantSessions(ctx, accountdb.GrantSessionIDs{})
	check("revocation", err)
	_, err = q.ReadGrantSessions(ctx, accountdb.GrantSessionIDs{})
	check("readback", err)
}
