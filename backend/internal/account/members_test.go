package account

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
)

// Observe attempted writes before the database's independent conditional
// predicates and CHECK constraints. Let every statement reach Postgres.
type memberSpy struct {
	locked uuid.UUID
	calls  []string
	fault  cancelGrantQuery
}

func (s *memberSpy) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, "LockMemberGrant") {
		s.locked, _ = d.Args[1].(uuid.UUID)
	}
	for _, name := range []string{"LockGrantSessions", "RevokeGrantSessions", "UpdateMemberGrant", "InsertInvitedGrant"} {
		if strings.Contains(d.SQL, name) {
			s.calls = append(s.calls, name)
		}
	}
	return s.fault.TraceQueryStart(ctx, nil, d)
}

func (*memberSpy) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type memberFixture struct {
	grantQueryFixture
	writer *accountdb.Queries
	spy    *memberSpy
}

func newMemberFixture(t *testing.T) memberFixture {
	f := newGrantQueryFixture(t)
	cfg := f.pool.Config()
	spy := &memberSpy{}
	cfg.ConnConfig.Tracer = spy
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	grantOK(t, err)
	t.Cleanup(pool.Close)
	return memberFixture{f, accountdb.New(pool), spy}
}

func memberRequest(action MemberAction) MemberChange {
	return MemberChange{
		MemberSelection: MemberSelection{Provider: "github", AccountKey: "acme", MemberRef: "alice"},
		Action:          action, Authority: "forge:443",
		Proof: identity.ForgeUser{Provider: "github", Subject: "github:alice", Host: "forge:443", UserID: 42},
	}
}

func (f memberFixture) seed(action MemberAction, bound, revoked bool) MemberChange {
	r := memberRequest(action)
	r.GrantID, r.Revision = f.grant("alice"), 1
	if bound {
		f.exec("UPDATE account_members SET forge_host='forge:443',forge_user_id=42 WHERE id=$1", r.GrantID)
	}
	if revoked {
		f.exec("UPDATE account_members SET revoked_at=now() WHERE id=$1", r.GrantID)
	}
	return r
}

type memberState struct {
	roster   []accountdb.GrantInventoryRow
	sessions map[uuid.UUID]pgtype.Timestamptz
	tokens   string
}

// Use an independent pool throughout. Capture the entire roster (including
// timestamps), every session revocation clock and both token families.
func (f memberFixture) read() memberState {
	t := f.t
	t.Helper()
	ctx := t.Context()
	grants, err := MemberInventory(ctx, accountdb.New(f.pool))
	grantOK(t, err)
	state := memberState{roster: grants, sessions: make(map[uuid.UUID]pgtype.Timestamptz)}
	rows, err := f.pool.Query(ctx, "SELECT id,revoked_at FROM sessions")
	grantOK(t, err)
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var stamp pgtype.Timestamptz
		grantOK(t, rows.Scan(&id, &stamp))
		state.sessions[id] = stamp
	}
	grantOK(t, rows.Err())
	grantOK(t, f.pool.QueryRow(ctx, `SELECT jsonb_build_array(
		(SELECT jsonb_agg(a ORDER BY id) FROM api_tokens a),
		(SELECT jsonb_agg(a ORDER BY id) FROM oauth_access_tokens a),
		(SELECT jsonb_agg(r ORDER BY id) FROM oauth_refresh_tokens r))::text`).Scan(&state.tokens))
	return state
}

func (f memberFixture) unchanged(before memberState, got MemberResult, err, want error, reason string) {
	t := f.t
	t.Helper()
	if want != nil && !errors.Is(err, want) || err == nil || !strings.Contains(err.Error(), reason) || got != (MemberResult{}) {
		t.Errorf("got %+v, %v; want empty result and %v (%s)", got, err, want, reason)
	}
	if after := f.read(); !reflect.DeepEqual(before, after) {
		t.Errorf("committed state changed on refusal: before %+v, after %+v", before, after)
	}
}

func (f memberFixture) refuse(r MemberChange, want error, reason string) {
	f.t.Helper()
	before := f.read()
	f.spy.calls, f.spy.locked = nil, uuid.Nil
	got, err := ChangeMember(f.t.Context(), f.writer, r)
	// A different row can occupy the same login and independently cause
	// a conflict. Make sure the writer asked for the selected UUID.
	if want == ErrGrantConflict && f.spy.locked != r.GrantID {
		f.t.Errorf("requested grant lock %s, want %s", f.spy.locked, r.GrantID)
	}
	if len(f.spy.calls) != 0 {
		f.t.Errorf("refused operation reached %v", f.spy.calls)
	}
	f.unchanged(before, got, err, want, reason)
}

func TestMemberLifecycle(t *testing.T) {
	testMemberRefusals(t)
	testMemberChanges(t)
	t.Run("stale-revision", func(t *testing.T) {
		f := newMemberFixture(t)
		r := f.seed(MemberInvite, true, false)
		r.Role = RoleMember
		r.Revision = f.read().roster[0].GrantRevision
		// Change after inventory without altering the visible holder. Without
		// the locked comparison this re-invite demotes the current admin.
		f.exec("UPDATE account_members SET grant_revision=grant_revision+1 WHERE id=$1", r.GrantID)
		f.refuse(r, ErrGrantConflict, "")
	})
	t.Run("renew-wrong-id", func(t *testing.T) {
		f := newMemberFixture(t)
		r := f.seed(MemberRenew, true, true)
		r.Proof.UserID = 43
		f.refuse(r, ErrGrantConflict, "contradicts")
	})
	t.Run("ack-required", func(t *testing.T) {
		f := newMemberFixture(t)
		r := f.seed(MemberRevoke, false, false)
		f.session(f.account, f.user, &r.GrantID)
		r.Proof = identity.ForgeUser{}
		r.Authority = ""
		f.refuse(r, ErrValidation, "--acknowledge-login-only")
	})
	t.Run("replace-port", func(t *testing.T) {
		f := newMemberFixture(t)
		r := f.seed(MemberReplace, true, true)
		r.Proof.Host, r.Authority = "forge", "forge"
		result, err := ChangeMember(t.Context(), f.writer, r)
		grantOK(t, err)
		if result.Grant.ID == r.GrantID || *result.Grant.ForgeHost != "forge" || *result.Grant.ForgeUserID != 42 {
			t.Fatalf("expected new holder on forge, distinct from forge:443: %+v", result)
		}
	})
	t.Run("replace-active", func(t *testing.T) {
		f := newMemberFixture(t)
		r := f.seed(MemberReplace, true, false)
		f.session(f.account, f.user, &r.GrantID)
		r.Proof.UserID = 43
		f.refuse(r, ErrGrantConflict, "replacement requires")
	})
}

func TestMemberReturn(t *testing.T) {
	for _, name := range []string{"other-login", "other-account", "other-row", "wrong-host", "wrong-id", "no-proof", "active", "invite", "rollback", "bound-rollback", "delete-missed", "enterprise"} {
		t.Run(name, func(t *testing.T) {
			f := newMemberFixture(t)
			r := f.seed(MemberReplace, false, name != "active")
			sid := f.session(f.account, f.user, &r.GrantID)
			id, workspace, login := uuid.New(), f.account, "alice"
			switch name {
			case "other-login":
				login = "bob"
			case "other-account":
				workspace = f.other
			case "wrong-host":
				r.Authority, r.Proof.Host = "forge", "forge"
			case "wrong-id":
				r.Proof.UserID++
			case "no-proof":
				unboundMember(f, &r)
			case "enterprise":
				enterpriseMember(f, &r)
			}
			f.exec(`INSERT INTO account_members(id,account_id,member_ref,retired_member_ref,role,origin,forge_host,forge_user_id,revoked_at)
				VALUES($1,$2,NULL,$3,'admin','auto_join','forge:443',42,now())`, id, workspace, login)
			switch name {
			case "other-row":
				f.exec("UPDATE account_members SET member_ref='bob',retired_member_ref=NULL WHERE id=$1", id)
			case "invite":
				f.exec("DELETE FROM account_members WHERE id=$1", r.GrantID)
				r = memberRequest(MemberInvite)
			case "rollback", "bound-rollback", "delete-missed":
				if name == "bound-rollback" {
					f.exec("UPDATE account_members SET forge_host='other',forge_user_id=42 WHERE id=$1", r.GrantID)
				}
				event, reason := "UPDATE", "restore blocked"
				body := "IF OLD.retired_member_ref IS NOT NULL THEN RAISE EXCEPTION 'restore blocked'; END IF; RETURN NEW;"
				switch name {
				case "delete-missed":
					event, reason, body = "DELETE", "no rows", "RETURN NULL;"
				case "bound-rollback":
					// Suppress only the restore. Ignoring ErrNoRows would
					// commit the session sweep and the retirement.
					reason, body = "no rows", "IF OLD.retired_member_ref IS NOT NULL THEN RETURN NULL; END IF; RETURN NEW;"
				}
				f.exec(`CREATE FUNCTION refuse_return() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN ` + body + ` END $$;
					CREATE TRIGGER refuse_return BEFORE ` + event + ` ON account_members FOR EACH ROW EXECUTE FUNCTION refuse_return()`)
				before := f.read()
				got, err := ChangeMember(t.Context(), f.writer, r)
				f.unchanged(before, got, err, nil, reason)
				return
			case "enterprise":
				// This login-only sweep must not use the returning holder's proof.
				legacy := f.session(f.account, f.user, nil)
				f.observe(legacy, "github:alice", "other", 43)
				got, err := ChangeMember(t.Context(), f.writer, r)
				grantOK(t, err)
				after := f.read()
				if !got.Returned || !got.RemovedLoginOnly || got.Grant.ID != id || got.EndedSessions != 2 ||
					!after.sessions[legacy].Valid || !after.sessions[sid].Valid || len(after.roster) != 1 || !reflect.DeepEqual(got.Grant, after.roster[0].MemberGrant) {
					t.Fatalf("return=%+v state=%+v", got, after)
				}
				checkMember(t, got.Grant, "alice", "member", "invited", 42, 2, false)
				return
			}
			f.refuse(r, ErrGrantConflict, "")
		})
	}
}

func (f memberFixture) seedTokens() {
	f.exec(`INSERT INTO api_tokens(id,subject,token_hash,account_id)
		VALUES(gen_random_uuid(),'github:alice','api',$1),(gen_random_uuid(),'github:alice','personal',NULL)`, f.account)
	f.exec(`WITH code AS (
		INSERT INTO oauth_authorization_codes(id,code_hash,client_id,redirect_uri,code_challenge,code_challenge_method,subject,expires_at)
		VALUES(gen_random_uuid(),'code','client','https://example.test','challenge','S256','github:alice',now()) RETURNING id
	), access AS (
		INSERT INTO oauth_access_tokens(id,token_hash,subject,client_id,audience,authorization_code_id,expires_at)
		SELECT gen_random_uuid(),'access','github:alice','client','aud',id,now()+interval '1 day' FROM code
		RETURNING id,authorization_code_id
	)
	INSERT INTO oauth_refresh_tokens(id,token_hash,subject,client_id,audience,authorization_code_id,access_token_id,expires_at)
	SELECT gen_random_uuid(),'refresh','github:alice','client','aud',authorization_code_id,id,now()+interval '1 day' FROM access`)
}

func testMemberRefusals(t *testing.T) {
	for _, tc := range []struct {
		name           string
		action         MemberAction
		bound, revoked bool
		change         func(memberFixture, *MemberChange)
		want           error
		reason         string
	}{
		{"missing-account", MemberInvite, true, false, func(_ memberFixture, r *MemberChange) { r.AccountKey = "absent" }, ErrAccountNotFound, "fishhawkd account create"},
		{"invalid-role", MemberInvite, true, false, func(_ memberFixture, r *MemberChange) { r.Role = "admn" }, ErrValidation, `"admn"`},
		{"partial-proof", MemberRevoke, true, false, func(_ memberFixture, r *MemberChange) { r.Proof.UserID = 0 }, ErrValidation, "--forge-user-id"},
		{"partial-host", MemberRevoke, true, false, func(_ memberFixture, r *MemberChange) { r.Proof.Host = "" }, ErrValidation, "--forge-host"},
		{"wrong-authority", MemberEnroll, false, false, func(_ memberFixture, r *MemberChange) { r.Authority = "forge" }, ErrValidation, "--forge-host"},
		{"stale-id", MemberInvite, true, false, func(_ memberFixture, r *MemberChange) { r.GrantID = uuid.New() }, ErrGrantConflict, ""},
		{"wrong-account", MemberInvite, true, false, func(_ memberFixture, r *MemberChange) { r.AccountKey = "other" }, ErrGrantConflict, ""},
		{"wrong-provider", MemberInvite, true, false, func(f memberFixture, r *MemberChange) {
			f.exec("INSERT INTO accounts(id,provider,account_key,granularity) VALUES(gen_random_uuid(),'gitlab','acme','group')")
			r.Provider, r.Proof.Provider, r.Proof.Subject = "gitlab", "gitlab", "gitlab:alice"
		}, ErrGrantConflict, ""},
		{"wrong-ref", MemberInvite, true, false, func(_ memberFixture, r *MemberChange) { r.MemberRef, r.Proof.Subject = "bob", "github:bob" }, ErrGrantConflict, ""},
		{"wrong-mode", MemberRenew, true, true, func(_ memberFixture, r *MemberChange) { r.NewMemberRef = "bob" }, ErrValidation, "conflicting"},
		{"occupied", MemberInvite, true, false, func(_ memberFixture, r *MemberChange) { r.GrantID, r.Revision, r.Proof.UserID = uuid.Nil, 0, 43 }, ErrGrantConflict, "occupied"},
		{"reserved", MemberEnroll, false, false, func(f memberFixture, _ *MemberChange) { f.reserve(42) }, ErrGrantConflict, "reserved"},
		{"enterprise", MemberEnroll, false, false, enterpriseMember, ErrGrantConflict, "enterprise auto-join"},
		{"enterprise-revoke", MemberRevoke, false, false, enterpriseMember, ErrGrantConflict, "enterprise auto-join"},
		{"enterprise-renew-proof", MemberRenew, false, true, enterpriseMember, ErrGrantConflict, "enterprise auto-join"},
		{"enroll-bound", MemberEnroll, true, false, nil, ErrGrantConflict, "already bound"},
		{"implicit-enrollment", MemberInvite, false, false, nil, ErrGrantConflict, "unchanged binding"},
		{"unverified-old", MemberRename, false, false, renameMember, ErrGrantConflict, "enroll before rename"},
		{"rename-collision", MemberRename, true, false, func(f memberFixture, r *MemberChange) { renameMember(f, r); f.grant("bob") }, ErrGrantConflict, "occupied"},
		{"rename-wrong-id", MemberRename, true, false, func(f memberFixture, r *MemberChange) { renameMember(f, r); r.Proof.UserID++ }, ErrGrantConflict, "contradicts"},
		{"renew-active", MemberRenew, true, false, nil, ErrGrantConflict, "renewal requires"},
		{"renew-unverified", MemberRenew, false, true, func(_ memberFixture, r *MemberChange) { r.Unbound, r.Proof = true, identity.ForgeUser{} }, ErrGrantConflict, "renewal requires"},
		{"renew-strip-binding", MemberRenew, true, true, unboundMember, ErrGrantConflict, "renewal requires"},
		{"reinvite-revoked", MemberInvite, true, true, nil, ErrGrantConflict, "active grant"},
		{"ack-mixed", MemberRevoke, false, false, func(_ memberFixture, r *MemberChange) { r.AcknowledgeLoginOnly = true }, ErrValidation, "conflicting"},
		{"conflicting-proof", MemberRevoke, true, false, func(_ memberFixture, r *MemberChange) { r.Proof.UserID++ }, ErrGrantConflict, "contradicts"},
		{"conflicting-host", MemberRevoke, true, false, func(_ memberFixture, r *MemberChange) { r.Authority, r.Proof.Host = "forge", "forge" }, ErrGrantConflict, "contradicts"},
		{"replace-unbound", MemberReplace, false, true, func(_ memberFixture, r *MemberChange) { r.Proof.UserID++ }, ErrGrantConflict, "replacement requires"},
		{"replace-supported-unbound", MemberReplace, true, true, func(_ memberFixture, r *MemberChange) { r.Unbound, r.Proof = true, identity.ForgeUser{} }, ErrValidation, "--unbound"},
		{"renew-unknown-authority", MemberRenew, false, true, func(_ memberFixture, r *MemberChange) {
			r.Unbound, r.Proof, r.Authority = true, identity.ForgeUser{}, ""
		}, ErrValidation, "--unbound"},
		{"renew-inconsistent-authority", MemberRenew, false, true, func(_ memberFixture, r *MemberChange) {
			r.Unbound, r.Proof, r.Unsupported = true, identity.ForgeUser{}, true
		}, ErrValidation, "--unbound"},
		{"replace-same-id", MemberReplace, true, true, nil, ErrGrantConflict, "replacement requires"},
		{"replace-wrong-host", MemberReplace, true, true, func(_ memberFixture, r *MemberChange) { r.Proof.Host = "forge" }, ErrValidation, "--forge-host"},
		{"replace-reserved", MemberReplace, true, true, func(f memberFixture, r *MemberChange) { r.Proof.UserID++; f.reserve(43) }, ErrGrantConflict, "reserved"},
		{"replace-admin", MemberReplace, true, true, func(_ memberFixture, r *MemberChange) { r.Proof.UserID++; r.Role = "admin" }, ErrValidation, "conflicting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMemberFixture(t)
			r := f.seed(tc.action, tc.bound, tc.revoked)
			if tc.change != nil {
				tc.change(f, &r)
			}
			f.refuse(r, tc.want, tc.reason)
		})
	}
	for _, name := range []string{"account-changed", "provider-changed"} {
		t.Run(name, func(t *testing.T) {
			f := newMemberFixture(t)
			r := memberRequest(MemberInvite)
			err := behindGrantLock(f.grantQueryFixture, func(ctx context.Context) error {
				_, err := ChangeMember(ctx, f.writer, r)
				return err
			}, func(tx pgx.Tx) {
				sql := "UPDATE accounts SET account_key='renamed' WHERE id=$1"
				if name == "provider-changed" {
					sql = "UPDATE accounts SET provider='gitlab',granularity='group' WHERE id=$1"
				}
				_, err := tx.Exec(t.Context(), sql, f.account)
				grantOK(t, err)
			})
			if !errors.Is(err, ErrGrantConflict) || len(f.spy.calls) > 0 || len(f.read().roster) > 0 {
				t.Fatalf("account changed during lock wait: %v, writes %v", err, f.spy.calls)
			}
		})
	}
	for _, stmt := range []string{"LockMemberGrant", "ListGrantConflicts", "UpdateMemberGrant", "InsertInvitedGrant"} {
		t.Run(stmt, func(t *testing.T) {
			f := newMemberFixture(t)
			r := memberRequest(MemberInvite)
			if stmt != "InsertInvitedGrant" {
				r = f.seed(MemberInvite, true, false)
				r.Role = RoleMember
			}
			before := f.read()
			got, err := ChangeMember(t.Context(), grantWriterWithFault(f.grantQueryFixture, stmt), r)
			f.unchanged(before, got, err, context.Canceled, "")
		})
	}
}

func (f memberFixture) reserve(id int64) {
	f.exec(`INSERT INTO account_members(id,account_id,member_ref,retired_member_ref,forge_host,forge_user_id,revoked_at)
		VALUES(gen_random_uuid(),$1,NULL,'former','forge:443',$2,now())`, f.account, id)
}

func renameMember(_ memberFixture, r *MemberChange) {
	r.NewMemberRef, r.Proof.Subject = "bob", "github:bob"
}

func enterpriseMember(f memberFixture, r *MemberChange) {
	f.exec("UPDATE accounts SET granularity='enterprise' WHERE id=$1", f.account)
	f.exec("UPDATE account_members SET origin='auto_join' WHERE id=$1", r.GrantID)
}

func unboundMember(_ memberFixture, r *MemberChange) {
	r.Proof, r.Authority, r.Unsupported, r.Unbound = identity.ForgeUser{}, "", true, true
}

// Cross-check the receipt against the committed inventory, including nullable
// fields and clocks. A matching result alone cannot catch a rolled-back write.
func (f memberFixture) change(r MemberChange, count int) accountdb.MemberGrant {
	t := f.t
	t.Helper()
	got, err := ChangeMember(t.Context(), f.writer, r)
	grantOK(t, err)
	rows := f.read().roster
	if len(rows) != 1 || rows[0].AccountKey != r.AccountKey || rows[0].Provider != r.Provider ||
		!reflect.DeepEqual(rows[0].MemberGrant, got.Grant) || got.EndedSessions != count ||
		got.Grant.ID == uuid.Nil || r.GrantID != uuid.Nil && got.Grant.ID != r.GrantID {
		t.Fatalf("result %+v, inventory %+v, want one grant and %d ended sessions", got, rows, count)
	}
	return got.Grant
}

func checkMember(t *testing.T, m accountdb.MemberGrant, ref, role, origin string, id, revision int64, revoked bool) {
	t.Helper()
	var host *string
	var number *int64
	if id != 0 {
		host, number = new("forge:443"), &id
	}
	var wantRole *string
	if role != "" {
		wantRole = &role
	}
	if !sameValue(m.MemberRef, &ref) || m.RetiredMemberRef != nil || !sameValue(m.Role, wantRole) ||
		m.Origin != origin || !sameValue(m.ForgeHost, host) || !sameValue(m.ForgeUserID, number) ||
		m.GrantRevision != revision || m.RevokedAt.Valid != revoked {
		t.Fatalf("grant %+v, want %s %s %s holder %d revision %d revoked %v", m, ref, role, origin, id, revision, revoked)
	}
}

func testMemberChanges(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		f := newMemberFixture(t)
		checkMember(t, f.change(memberRequest(MemberInvite), 0), "alice", "member", "invited", 42, 1, false)
	})
	t.Run("identical", func(t *testing.T) {
		f := newMemberFixture(t)
		r := f.seed(MemberInvite, true, false)
		r.Role = "admin"
		before := f.read()
		f.change(r, 0)
		if !reflect.DeepEqual(before, f.read()) || len(f.spy.calls) > 0 {
			t.Fatal("identical invitation rewrote grant")
		}
	})
	t.Run("role-change", func(t *testing.T) {
		f := newMemberFixture(t)
		r := f.seed(MemberInvite, true, false)
		r.Role = RoleMember
		checkMember(t, f.change(r, 0), "alice", "member", "invited", 42, 2, false)
	})
	t.Run("origin-upgrade", func(t *testing.T) {
		f := newMemberFixture(t)
		r := f.seed(MemberInvite, true, false)
		f.exec("UPDATE account_members SET origin='auto_join'")
		r.Role = "admin"
		checkMember(t, f.change(r, 0), "alice", "admin", "invited", 42, 2, false)
	})
	for _, name := range []string{"unbound", "unsupported-renew", "unsupported-enroll"} {
		t.Run(name, func(t *testing.T) {
			for _, provider := range []string{"github", "gitlab"} {
				t.Run(provider, func(t *testing.T) {
					f := newMemberFixture(t)
					r := memberRequest(MemberInvite)
					r.Provider = provider
					if provider == "gitlab" {
						f.exec("UPDATE accounts SET provider='gitlab',granularity='group' WHERE id=$1", f.account)
					}
					unboundMember(f, &r)
					if name == "unbound" {
						checkMember(t, f.change(r, 0), "alice", "member", "invited", 0, 1, false)
						return
					}
					r.GrantID, r.Revision = uuid.New(), 1
					f.exec(`INSERT INTO account_members(id,account_id,provider,member_ref,revoked_at)
						VALUES($1,$2,$3,'alice',now())`, r.GrantID, f.account, provider)
					if name == "unsupported-enroll" {
						r.Action = MemberEnroll
						f.refuse(r, ErrValidation, "--unbound")
						r.Unbound = false
						r.Proof = identity.ForgeUser{Provider: provider, Subject: provider + ":alice", Host: "forge:443", UserID: 42}
						f.refuse(r, ErrValidation, "--forge-host")
						return
					}
					r.Action = MemberRenew
					checkMember(t, f.change(r, 0), "alice", "", "invited", 0, 2, false)
				})
			}
		})
	}
	t.Run("enterprise-renew", func(t *testing.T) {
		f := newMemberFixture(t)
		r := f.seed(MemberRenew, false, true)
		enterpriseMember(f, &r)
		r.Unbound, r.Proof = true, identity.ForgeUser{}
		checkMember(t, f.change(r, 0), "alice", "admin", "auto_join", 0, 2, false)
	})
	t.Run("enterprise-invite", func(t *testing.T) {
		f := newMemberFixture(t)
		f.exec("UPDATE accounts SET granularity='enterprise' WHERE id=$1", f.account)
		checkMember(t, f.change(memberRequest(MemberInvite), 0), "alice", "member", "invited", 42, 1, false)
	})
	t.Run("enroll", func(t *testing.T) {
		f := newMemberFixture(t)
		r := f.seed(MemberEnroll, false, false)
		f.exec("UPDATE account_members SET origin='auto_join',role=NULL")
		other := f.grant("other")
		// Keep the conflicting observation identical on both decoys, so
		// only grant and workspace scoping can protect them.
		observed := func(account, grant uuid.UUID, id int64) uuid.UUID {
			sid := f.session(account, f.user, &grant)
			f.observe(sid, "github:alice", "forge:443", id)
			return sid
		}
		observed(f.account, other, 43)
		observed(f.other, r.GrantID, 43)
		observed(f.account, r.GrantID, 42)
		wrong := observed(f.account, r.GrantID, 43)
		before := f.read()
		got, err := ChangeMember(t.Context(), f.writer, r)
		grantOK(t, err)
		after := f.read()
		if got.Grant.ID != r.GrantID || got.EndedSessions != 1 || len(after.sessions) != 4 ||
			len(after.roster) != 2 || !reflect.DeepEqual(got.Grant, after.roster[0].MemberGrant) ||
			!reflect.DeepEqual(before.roster[1], after.roster[1]) {
			t.Fatalf("wrong enrollment result or decoy changed: %+v, %+v", got, after)
		}
		checkMember(t, got.Grant, "alice", "", "auto_join", 42, 2, false)
		for id, stamp := range after.sessions {
			if stamp.Valid != (id == wrong) {
				t.Errorf("enrollment ended wrong sessions: %s revoked=%v", id, stamp.Valid)
			}
		}
	})
	t.Run("enroll-rollback", func(t *testing.T) {
		f := newMemberFixture(t)
		r := f.seed(MemberEnroll, false, false)
		f.observe(f.session(f.account, f.user, &r.GrantID), "github:alice", "forge:443", 43)
		f.exec(`CREATE FUNCTION reject_enrollment() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'enrollment failed'; END $$;
			CREATE TRIGGER fail_enroll BEFORE UPDATE ON account_members FOR EACH ROW EXECUTE FUNCTION reject_enrollment()`)
		before := f.read()
		got, err := ChangeMember(t.Context(), f.writer, r)
		f.unchanged(before, got, err, nil, "enrollment failed")
	})
	t.Run("enroll-revoked", func(t *testing.T) {
		f := newMemberFixture(t)
		r := f.seed(MemberEnroll, false, true)
		before := f.read().roster[0].RevokedAt
		m := f.change(r, 0)
		checkMember(t, m, "alice", "admin", "invited", 42, 2, true)
		if m.RevokedAt != before {
			t.Error("enrollment changed first revocation")
		}
	})
	t.Run("rename", func(t *testing.T) {
		f := newMemberFixture(t)
		r := f.seed(MemberRename, true, true)
		renameMember(f, &r)
		f.exec("UPDATE account_members SET origin='auto_join'")
		checkMember(t, f.change(r, 0), "bob", "admin", "auto_join", 42, 2, true)
	})
	t.Run("renew-revoked", func(t *testing.T) {
		f := newMemberFixture(t)
		r := f.seed(MemberRenew, true, true)
		f.exec("UPDATE account_members SET origin='auto_join'")
		checkMember(t, f.change(r, 0), "alice", "admin", "auto_join", 42, 2, false)
	})
	for _, action := range []MemberAction{MemberRenew, MemberRevoke} {
		t.Run(string(action)+"-and-enroll", func(t *testing.T) {
			f := newMemberFixture(t)
			r := f.seed(action, false, action == MemberRenew)
			f.exec("UPDATE users SET github_login='renamed'")
			sid := f.session(f.account, f.user, nil)
			n := 0
			if action == MemberRevoke {
				n = 1
			}
			checkMember(t, f.change(r, n), "alice", "admin", "invited", 42, 2, action == MemberRevoke)
			if f.read().sessions[sid].Valid != (action == MemberRevoke) {
				t.Error("wrong historical sweep")
			}
		})
	}
	t.Run("login-only", func(t *testing.T) {
		f := newMemberFixture(t)
		r := f.seed(MemberRevoke, false, false)
		enterpriseMember(f, &r)
		r.Proof, r.Authority, r.AcknowledgeLoginOnly = identity.ForgeUser{}, "", true
		f.session(f.account, f.user, &r.GrantID)
		checkMember(t, f.change(r, 1), "alice", "admin", "auto_join", 0, 2, true)
	})
	t.Run("repeat-revoke", func(t *testing.T) {
		f := newMemberFixture(t)
		r := f.seed(MemberRevoke, true, true)
		r.Authority, r.Proof = "", identity.ForgeUser{}
		before := f.read().roster
		sid := f.session(f.account, f.user, &r.GrantID)
		f.change(r, 1)
		after := f.read()
		if !reflect.DeepEqual(before, after.roster) || !after.sessions[sid].Valid {
			t.Fatal("repeat revoke changed grant or missed session")
		}
	})
}

func TestMemberRemovalAtomicity(t *testing.T) {
	for _, action := range []MemberAction{MemberRevoke, MemberReplace} {
		t.Run(string(action), func(t *testing.T) {
			cases := []string{"success", "no-sessions", "sweep-error", "partial-sweep", "grant-error", "commit-error", "concurrent-sign-in", "grant-suppressed"}
			if action == MemberReplace {
				cases = append(cases, "insert-error", "insert-suppressed")
			}
			for _, name := range cases {
				t.Run(name, func(t *testing.T) { testMemberRemoval(t, action, name) })
			}
		})
	}
}

func testMemberRemoval(t *testing.T, action MemberAction, name string) {
	f := newMemberFixture(t)
	r := f.seed(action, true, action == MemberReplace)
	if action == MemberReplace {
		r.Proof.UserID = 43
	} else {
		r.Proof = identity.ForgeUser{}
		r.Authority = ""
	}
	f.seedTokens()
	var targets []uuid.UUID
	if name != "no-sessions" {
		linked := f.session(f.account, f.user, &r.GrantID)
		f.observe(linked, "github:alice", "forge:443", 99)
		targets = []uuid.UUID{linked, f.session(f.account, f.user, nil)}
		// Even with the same holder, only the selected link may be swept.
		other := f.grant("other")
		f.observe(f.session(f.account, f.user, &other), "github:alice", "forge:443", 99)
		f.observe(f.session(f.other, f.user, &r.GrantID), "github:alice", "forge:443", 99)
	}
	before := f.read()
	var want error
	var reason string
	switch name {
	case "sweep-error":
		f.exec(`CREATE FUNCTION fail_sweep() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'member sweep failed'; END $$;
			CREATE TRIGGER fail_sweep BEFORE UPDATE ON sessions FOR EACH ROW EXECUTE FUNCTION fail_sweep()`)
		reason = "member sweep failed"
	case "partial-sweep":
		f.exec(`CREATE FUNCTION partial() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN IF OLD.admitted_grant_id IS NULL THEN RETURN NULL; END IF; RETURN NEW; END $$;
			CREATE TRIGGER partial BEFORE UPDATE ON sessions FOR EACH ROW EXECUTE FUNCTION partial()`)
		reason = "incomplete grant session sweep"
	case "grant-error", "insert-error", "commit-error":
		f.exec(`CREATE FUNCTION fail_grant() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'member grant failed at %', TG_NAME; END $$`)
		switch name {
		case "grant-error":
			f.exec("CREATE TRIGGER grant_write BEFORE UPDATE ON account_members FOR EACH ROW EXECUTE FUNCTION fail_grant()")
			reason = "member grant failed at grant_write"
		case "insert-error":
			f.exec("CREATE TRIGGER insert_write BEFORE INSERT ON account_members FOR EACH ROW EXECUTE FUNCTION fail_grant()")
			reason = "member grant failed at insert_write"
		case "commit-error":
			f.exec(`CREATE CONSTRAINT TRIGGER deferred_write AFTER UPDATE ON account_members
				DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION fail_grant()`)
			reason = "member grant failed at deferred_write"
		}
	case "grant-suppressed", "insert-suppressed":
		f.exec(`CREATE FUNCTION suppress_write() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$`)
		if name == "grant-suppressed" {
			f.exec("CREATE TRIGGER suppress BEFORE UPDATE ON account_members FOR EACH ROW EXECUTE FUNCTION suppress_write()")
		} else {
			f.exec("CREATE TRIGGER suppress BEFORE INSERT ON account_members FOR EACH ROW EXECUTE FUNCTION suppress_write()")
		}
		want = pgx.ErrNoRows
	}
	var got MemberResult
	run := func(ctx context.Context) error {
		var err error
		got, err = ChangeMember(ctx, f.writer, r)
		return err
	}
	var err error
	if name == "concurrent-sign-in" {
		// Complete issuance under the shared workspace lock after removal
		// starts. The waiting transaction must also end this new link.
		newID := uuid.New()
		err = behindGrantLock(f.grantQueryFixture, run, func(tx pgx.Tx) {
			_, e := tx.Exec(t.Context(), `INSERT INTO sessions(id,user_id,account_id,admitted_grant_id,token_hash,sliding_expires_at,absolute_expires_at)
				VALUES ($1,$2,$3,$4,'concurrent',now()+interval '1 day',now()+interval '7 days')`, newID, f.user, f.account, r.GrantID)
			grantOK(t, e)
		})
		targets = append(targets, newID)
		before.sessions[newID] = pgtype.Timestamptz{}
	} else {
		err = run(t.Context())
	}
	if reason != "" || want != nil {
		// A missed retirement and a conflicting insert can both return
		// pgx.ErrNoRows. Verify that the failed retirement stops the insert.
		if (name == "grant-suppressed" || name == "grant-error") && slices.Contains(f.spy.calls, "InsertInvitedGrant") {
			t.Errorf("attempted replacement after failed retirement: %v", f.spy.calls)
		}
		f.unchanged(before, got, err, want, reason)
		return
	}
	grantOK(t, err)
	after := f.read()
	if got.EndedSessions != len(targets) || len(before.sessions) != len(after.sessions) || before.tokens != after.tokens {
		t.Fatalf("ended %d sessions, want %d; session counts %d -> %d, tokens changed=%v", got.EndedSessions, len(targets), len(before.sessions), len(after.sessions), before.tokens != after.tokens)
	}
	for id, stamp := range before.sessions {
		end, ok := after.sessions[id]
		if !ok || end.Valid != slices.Contains(targets, id) || stamp.Valid {
			t.Errorf("session %s: before %v, after %v, present %v", id, stamp, end, ok)
		}
	}
	old := before.roster[0].MemberGrant
	changed := after.roster[0].MemberGrant
	if changed.ID != r.GrantID || old.ID != changed.ID || !changed.RevokedAt.Valid || changed.GrantRevision != 2 ||
		!sameValue(changed.Role, new("admin")) || !sameValue(changed.ForgeUserID, new(int64(42))) ||
		!sameValue(changed.ForgeHost, new("forge:443")) || changed.Origin != old.Origin ||
		!reflect.DeepEqual(before.roster[1:], after.roster[1:len(before.roster)]) {
		t.Fatalf("wrong removed grant or decoy changed: %+v", after.roster)
	}
	if action == MemberRevoke {
		if len(after.roster) != len(before.roster) || !reflect.DeepEqual(got.Grant, changed) {
			t.Fatal("wrong revocation result")
		}
		checkMember(t, changed, "alice", "admin", "invited", 42, 2, true)
		return
	}
	if len(after.roster) != len(before.roster)+1 || changed.MemberRef != nil || !sameValue(changed.RetiredMemberRef, new("alice")) ||
		old.RevokedAt != changed.RevokedAt || got.Grant.ID == old.ID || got.Grant.ID == uuid.Nil ||
		!reflect.DeepEqual(got.Grant, after.roster[len(before.roster)].MemberGrant) {
		t.Fatalf("replacement failed to retire predecessor or persist fresh grant: %+v", after.roster)
	}
	checkMember(t, got.Grant, "alice", "member", "invited", 43, 1, false)
	if name == "success" {
		// Neither renewal by the old selector nor re-use of the old
		// immutable reservation at a free login may revive the holder.
		retired := memberRequest(MemberRenew)
		retired.GrantID, retired.Revision = changed.ID, changed.GrantRevision
		f.refuse(retired, ErrGrantConflict, "")
		alias := memberRequest(MemberInvite)
		alias.MemberRef, alias.Proof.Subject = "alias", "github:alias"
		f.refuse(alias, ErrGrantConflict, "reserved")
	}
}

func TestInviteMemberRequestValidate(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*MemberChange)
		want string
	}{
		{"empty member ref", func(r *MemberChange) { r.MemberRef = "" }, "member ref must be non-empty"},
		{"whitespace member ref", func(r *MemberChange) { r.MemberRef = "   " }, "member ref must be non-empty"},
		{"unknown provider", func(r *MemberChange) { r.Provider = "bitbucket" }, `"bitbucket"`},
		{"unknown role", func(r *MemberChange) { r.Role = "admn" }, `"admn"`},
		{"no-key", func(r *MemberChange) { r.AccountKey = "" }, "--account-key"},
		{"padded-key", func(r *MemberChange) { r.AccountKey += " " }, "unpadded"},
		{"padded-provider", func(r *MemberChange) { r.Provider += " " }, "unpadded"},
		{"padded-ref", func(r *MemberChange) { r.MemberRef += " "; r.Proof.Subject += " " }, "unpadded"},
		{"padded-role", func(r *MemberChange) { r.Role = " admin " }, "unpadded"},
		{"missing-id", func(r *MemberChange) { r.Revision = 1 }, "--grant-id"},
		{"missing-revision", func(r *MemberChange) { r.GrantID = uuid.New() }, "--revision"},
		{"negative-revision", func(r *MemberChange) { r.GrantID = uuid.New(); r.Revision = -1 }, "--revision"},
		{"no-selection", func(r *MemberChange) { r.Action = MemberEnroll }, "--grant-id"},
		{"unknown-action", func(r *MemberChange) { r.Action = "modify"; r.GrantID = uuid.New(); r.Revision = 1 }, "unknown member action"},
		{"mixed-ack", func(r *MemberChange) { unboundMember(memberFixture{}, r); r.AcknowledgeLoginOnly = true }, "conflicting"},
		{"missing-proof", func(r *MemberChange) { r.Proof = identity.ForgeUser{} }, "--forge-host"},
		{"noncanonical", func(r *MemberChange) { r.Proof.Host, r.Authority = "FORGE", "FORGE" }, "--forge-host"},
		{"negative-id", func(r *MemberChange) { r.Proof.UserID = -42 }, "--forge-user-id"},
		{"provider", func(r *MemberChange) { r.Proof.Provider, r.Proof.Subject = "gitlab", "gitlab:alice" }, "--forge-host"},
		{"login", func(r *MemberChange) { r.Proof.Subject = "github:bob" }, "--forge-host"},
		{"unreadable", func(r *MemberChange) { r.Authority = ""; r.Unbound = true; r.Proof = identity.ForgeUser{} }, "--unbound"},
		{"unsupported-with-host", func(r *MemberChange) { r.Unsupported = true }, "--forge-host"},
		{"supported-unbound", func(r *MemberChange) { r.Unbound = true; r.Proof = identity.ForgeUser{} }, "--unbound"},
		{"mixed-proof", func(r *MemberChange) { r.Authority = ""; r.Unbound, r.Unsupported = true, true }, "--unbound"},
		{"missing-new-ref", func(r *MemberChange) { r.Action = MemberRename; r.GrantID = uuid.New(); r.Revision = 1 }, "conflicting"},
		{"padded-new-ref", func(r *MemberChange) {
			r.Action = MemberRename
			r.GrantID = uuid.New()
			r.Revision = 1
			r.NewMemberRef = "bob "
			r.Proof.Subject = "github:bob "
		}, "conflicting"},
		{"same-ref", func(r *MemberChange) {
			r.Action = MemberRename
			r.GrantID = uuid.New()
			r.Revision = 1
			r.NewMemberRef = r.MemberRef
		}, "conflicting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := memberRequest(MemberInvite)
			tc.edit(&r)
			if err := r.Validate(); !errors.Is(err, ErrValidation) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("validation returned %v, want ErrValidation naming %q", err, tc.want)
			}
		})
	}
}

func TestInviteMemberRequestResolveDefaults(t *testing.T) {
	// The shared defaults helper still trims every field. Exact selectors
	// reject padding separately, before any database lookup.
	r := memberRequest(MemberInvite)
	r.Provider, r.AccountKey, r.MemberRef = " github ", " acme ", " octocat "
	got := r.inviteDefaults()
	if got.Role != RoleMember || got.Provider != "github" || got.AccountKey != "acme" || got.MemberRef != "octocat" {
		t.Fatalf("wrong resolved defaults: %+v", got)
	}
	r.Role = " admin "
	if got := r.inviteDefaults().Role; got != RoleAdmin {
		t.Fatalf("explicit role = %q, want admin", got)
	}
}

func TestInviteMember_UnknownRoleIsValidationError(t *testing.T) {
	f := newMemberFixture(t)
	r := memberRequest(MemberInvite)
	r.Role = "admn"
	f.refuse(r, ErrValidation, `"admn"`)
}

func TestInviteMember_UnknownAccountRefuses(t *testing.T) {
	f := newMemberFixture(t)
	r := memberRequest(MemberInvite)
	r.AccountKey = "missing"
	before := f.read()
	got, err := ChangeMember(t.Context(), f.writer, r)
	f.unchanged(before, got, err, ErrAccountNotFound, "fishhawkd account create")
	if err == nil || !strings.Contains(err.Error(), `"missing"`) || errors.Is(err, ErrValidation) || len(f.spy.calls) != 0 {
		t.Errorf("unknown account: %v, writes %v", err, f.spy.calls)
	}
}

func TestInviteMember_PropagatesDBFault(t *testing.T) {
	f := newMemberFixture(t)
	before := f.read()
	f.spy.fault = "GetAccountByKey"
	got, err := ChangeMember(t.Context(), f.writer, memberRequest(MemberInvite))
	f.unchanged(before, got, err, context.Canceled, "")
	if errors.Is(err, ErrValidation) || errors.Is(err, ErrAccountNotFound) || len(f.spy.calls) != 0 {
		t.Errorf("store error: %v, writes %v", err, f.spy.calls)
	}
}

func TestInviteMember_WritesInvitedGrantAndIsIdempotent(t *testing.T) {
	f := newMemberFixture(t)
	r := memberRequest(MemberInvite)
	r.MemberRef, r.Proof.Subject = "octocat", "github:octocat"
	m := f.change(r, 0)
	checkMember(t, m, "octocat", "member", "invited", 42, 1, false)
	r.GrantID, r.Revision, r.Role = m.ID, m.GrantRevision, "admin"
	m = f.change(r, 0)
	checkMember(t, m, "octocat", "admin", "invited", 42, 2, false)
	r.Revision = m.GrantRevision
	if !reflect.DeepEqual(m, f.change(r, 0)) {
		t.Fatal("repeated invitation changed the grant")
	}

	auto := uuid.New()
	f.exec(`INSERT INTO account_members(id,account_id,member_ref,role,origin,forge_host,forge_user_id)
		VALUES($1,$2,'hubber','member','auto_join','forge:443',43)`, auto, f.account)
	r.GrantID, r.Revision, r.Role, r.MemberRef = auto, 1, "member", "hubber"
	r.Proof.UserID, r.Proof.Subject = 43, "github:hubber"
	got, err := ChangeMember(t.Context(), f.writer, r)
	grantOK(t, err)
	rows := f.read().roster
	if len(rows) != 2 || !reflect.DeepEqual(rows[0].MemberGrant, m) || rows[1].ID != auto || !reflect.DeepEqual(got.Grant, rows[1].MemberGrant) {
		t.Fatalf("expected in-place auto_join upgrade and unchanged first grant, got %+v", rows)
	}
	checkMember(t, rows[1].MemberGrant, "hubber", "member", "invited", 43, 2, false)
}

func TestInviteMember_FailsClosedOnUnknownAccountCommittedState(t *testing.T) {
	f := newMemberFixture(t)
	r := memberRequest(MemberInvite)
	r.AccountKey = "never-created-" + uuid.NewString()
	f.refuse(r, ErrAccountNotFound, r.AccountKey)
	var count int
	grantOK(t, f.pool.QueryRow(t.Context(), "SELECT count(*) FROM account_members").Scan(&count))
	if count != 0 {
		t.Fatalf("unknown account left %d grants", count)
	}
}

func TestListMembers_RendersRosterWithAccountKey(t *testing.T) {
	f := newMemberFixture(t)
	r := memberRequest(MemberInvite)
	r.MemberRef, r.Proof.Subject, r.Role = "octocat", "github:octocat", "admin"
	m := f.change(r, 0)
	checkMember(t, m, "octocat", "admin", "invited", 42, 1, false)
	if m.AccountID != f.account {
		t.Fatal("wrong owning account")
	}
	rows, err := MemberInventory(t.Context(), grantWriterWithFault(f.grantQueryFixture, "ListGrantInventory"))
	if !errors.Is(err, context.Canceled) || len(rows) != 0 {
		t.Fatalf("inventory fault: %+v, %v", rows, err)
	}
}
