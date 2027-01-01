package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	accountdb "github.com/kuhlman-labs/fishhawk/backend/internal/account/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/auth"
	"github.com/kuhlman-labs/fishhawk/backend/internal/identity"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
)

const memberUsage = `Usage: fishhawkd member <command> [--db URL] (defaults to FISHHAWKD_DATABASE_URL)
  invite  <login> [<selection>] [--role admin|member] (<proof> | --unbound)
  list    [--provider github|gitlab] [--account-key KEY] or <login> <selection>
  bind    <login> <selection> [--new-member-ref LOGIN | --renew | --replace] (<proof> | --unbound with --renew or --replace)
  revoke  <login> <selection> [<proof> | --acknowledge-login-only]
  <login>      --provider github|gitlab --account-key KEY --member-ref LOGIN
  <selection>  --grant-id UUID --revision N from member list
  <proof>      --forge-host HOST[:PORT] --forge-user-id ID
Mirror effective serve endpoints in the environment. Independently verify login, host
and numeric ID with a trusted forge administrator and the intended person.
Invite creates a member by default. Re-inviting an admin requires --role.
Use --unbound only for unsupported authorities or enterprise auto-join renewal.
Bind enrolls by default. A revoked login-only entry can be replaced only
by returning a proven retired holder at this login. Otherwise bind before replacement.`

func runMember(args []string, logSink io.Writer) int {
	cmd, rest := splitCommand(args)
	switch cmd {
	case "invite", "list", "bind", "revoke":
	default:
		_, _ = fmt.Fprintf(logSink, "fishhawkd member: unknown subcommand %q\n%s\n", cmd, memberUsage)
		return exitUsage
	}
	if len(rest) == 1 && (rest[0] == "-h" || rest[0] == "--help") {
		_, _ = fmt.Fprintf(logSink, "Usage of fishhawkd member %s:\n%s\n", cmd, memberUsage)
		return exitUsage
	}
	db, change, err := parseMember(cmd, rest)
	if err != nil {
		_, _ = fmt.Fprintf(logSink, "fishhawkd member %s: %v\nUsage of fishhawkd member %s:\n%s\n", cmd, err, cmd, memberUsage)
		return exitUsage
	}
	return executeMember(cmd, db, change, logSink)
}

// Carry the parsed selector and the verified authority through to ChangeMember.
// The environment may no longer describe the endpoints we checked.
func executeMember(cmd, db string, change account.MemberChange, logSink io.Writer) int {
	ctx := context.Background()
	pool, err := postgres.Connect(ctx, db)
	if err != nil {
		_, _ = fmt.Fprintf(logSink, "fishhawkd member %s: connect: %v\n", cmd, err)
		return exitFailure
	}
	defer pool.Close()
	q := accountdb.New(pool)
	if cmd == "list" {
		err = listMemberGrants(ctx, q, change.MemberSelection)
	} else {
		var result account.MemberResult
		result, err = account.ChangeMember(ctx, q, change)
		if err == nil {
			printMemberResult(change, result)
		}
	}
	if err != nil {
		_, _ = fmt.Fprintf(logSink, "fishhawkd member %s: %v\n", cmd, err)
		if errors.Is(err, account.ErrValidation) {
			return exitUsage
		}
		return exitFailure
	}
	return exitOK
}

// Consume exactly one long flag at a time. A following flag can never be
// swallowed as a value. Presence switches take no value, even "=false".
func memberFlags(cmd string, args []string) (map[string]string, error) {
	flags := make(map[string]string)
	for len(args) > 0 {
		raw, rest := args[0], args[1:]
		name, value, inline := strings.Cut(raw, "=")
		if !strings.HasPrefix(name, "--") || name == "--" {
			return nil, errors.New("unexpected argument, use named --flags only")
		}
		if flags[name] != "" {
			return nil, fmt.Errorf("duplicate %s", name)
		}
		var allowed, toggle bool
		switch name {
		case "--db", "--provider", "--account-key", "--member-ref", "--grant-id", "--revision":
			allowed = true
		case "--role":
			allowed = cmd == "invite"
		case "--forge-host", "--forge-user-id":
			allowed = cmd != "list"
		case "--new-member-ref":
			allowed = cmd == "bind"
		case "--renew", "--replace":
			allowed, toggle = cmd == "bind", true
		case "--unbound":
			allowed, toggle = cmd == "invite" || cmd == "bind", true
		case "--acknowledge-login-only":
			allowed, toggle = cmd == "revoke", true
		}
		if !allowed {
			return nil, fmt.Errorf("unknown flag %q", name)
		}
		if toggle {
			if inline {
				return nil, fmt.Errorf("%s takes no value", name)
			}
			value = "true"
		} else if !inline {
			if len(rest) == 0 || strings.HasPrefix(rest[0], "--") {
				return nil, fmt.Errorf("%s requires a value", name)
			}
			value, rest = rest[0], rest[1:]
		}
		if value == "" || strings.TrimSpace(value) != value || strings.HasPrefix(value, "--") {
			return nil, fmt.Errorf("%s requires a nonempty, unpadded value", name)
		}
		flags[name], args = value, rest
	}
	return flags, nil
}

func memberNumber(name, raw string) (int64, error) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != raw {
		return 0, fmt.Errorf("%s requires a positive decimal int64", name)
	}
	return n, nil
}

func memberSelection(cmd string, f map[string]string) (account.MemberSelection, error) {
	s := account.MemberSelection{Provider: f["--provider"], AccountKey: f["--account-key"], MemberRef: f["--member-ref"]}
	id, revision := f["--grant-id"], f["--revision"]
	if s.Provider != "" {
		if err := account.ValidateMemberProvider(s.Provider); err != nil {
			return s, err
		}
	}
	if cmd == "list" && s.MemberRef == "" && id == "" && revision == "" {
		return s, nil
	}
	for _, name := range []string{"--provider", "--account-key", "--member-ref"} {
		if f[name] == "" {
			return s, fmt.Errorf("%s required", name)
		}
	}
	if cmd == "invite" && id == "" && revision == "" {
		return s, nil
	}
	if id == "" {
		return s, errors.New("--grant-id required")
	}
	var err error
	s.GrantID, err = uuid.Parse(id)
	if err != nil || s.GrantID == uuid.Nil || s.GrantID.String() != id {
		return s, errors.New("--grant-id requires a canonical nonzero UUID")
	}
	s.Revision, err = memberNumber("--revision", revision)
	return s, err
}

func parseMember(cmd string, args []string) (string, account.MemberChange, error) {
	var r account.MemberChange
	f, err := memberFlags(cmd, args)
	if err != nil {
		return "", r, err
	}
	db := f["--db"]
	if db == "" {
		db = os.Getenv("FISHHAWKD_DATABASE_URL")
	}
	if db == "" || strings.TrimSpace(db) != db {
		return "", r, errors.New("--db (or FISHHAWKD_DATABASE_URL) required and must be unpadded")
	}
	r.MemberSelection, err = memberSelection(cmd, f)
	if err != nil || cmd == "list" {
		return db, r, err
	}
	r.Role, r.NewMemberRef = f["--role"], f["--new-member-ref"]
	r.Unbound, r.AcknowledgeLoginOnly = f["--unbound"] != "", f["--acknowledge-login-only"] != ""
	r.Action = account.MemberAction(cmd)
	if cmd == "bind" {
		r.Action = account.MemberEnroll
		for _, mode := range []struct {
			flag   string
			action account.MemberAction
		}{{"--renew", account.MemberRenew}, {"--replace", account.MemberReplace}, {"--new-member-ref", account.MemberRename}} {
			if f[mode.flag] != "" {
				if r.Action != account.MemberEnroll {
					return "", r, errors.New("choose only one of --renew, --replace or --new-member-ref")
				}
				r.Action = mode.action
			}
		}
	}
	if err := memberProof(&r, f["--forge-host"], f["--forge-user-id"]); err != nil {
		return "", r, err
	}
	return db, r, r.Validate()
}

// A stored binding suffices for revocation, even if serve configuration
// is unavailable. The locked transition requires acknowledgement otherwise.
func memberProof(r *account.MemberChange, host, number string) error {
	provided := host != "" || number != ""
	if r.Action == account.MemberRevoke && !provided {
		return nil
	}
	if provided && (r.Unbound || r.AcknowledgeLoginOnly) {
		return errors.New("cannot combine holder proof with --unbound or --acknowledge-login-only")
	}
	if !r.Unbound {
		if host == "" {
			return errors.New("--forge-host required with --forge-user-id")
		}
		id, err := memberNumber("--forge-user-id", number)
		if err != nil {
			return err
		}
		ref := r.MemberRef
		if r.Action == account.MemberRename {
			ref = r.NewMemberRef
		}
		r.Proof = identity.ForgeUser{Provider: r.Provider, Subject: r.Provider + ":" + ref, Host: host, UserID: id}
	}
	authority, err := memberAuthority(r.Provider)
	if err != nil {
		return fmt.Errorf("invalid %s web OAuth configuration, mirror effective serve endpoints: %w", r.Provider, err)
	}
	if provided && authority == "" {
		switch r.Action {
		case account.MemberRevoke:
			return errors.New("this authority cannot verify proof, omit proof and use --acknowledge-login-only for an unbound grant")
		case account.MemberEnroll:
			return errors.New("enrollment is unavailable on this authority")
		case account.MemberRename:
			return errors.New("rename is unavailable on this authority")
		default:
			return errors.New("this authority cannot verify proof, use --unbound")
		}
	}
	if provided && host != authority {
		return errors.New("--forge-host must match the canonical configured web OAuth authority including port")
	}
	r.Authority, r.Unsupported = authority, authority == ""
	return nil
}

func memberAuthority(provider string) (string, error) {
	ep := resolveGitHubEndpoints(os.Getenv("FISHHAWKD_GITHUB_API_URL"), os.Getenv("FISHHAWKD_GITHUB_UPLOAD_URL"),
		os.Getenv("FISHHAWKD_OAUTH_AUTHORIZE_URL"), os.Getenv("FISHHAWKD_OAUTH_TOKEN_URL"),
		os.Getenv("FISHHAWKD_OAUTH_USER_URL"), os.Getenv("FISHHAWKD_OAUTH_ORGS_URL"))
	return auth.ConfiguredGrantAuthority(provider, ep.OAuth, os.Getenv("FISHHAWKD_GITLAB_BASE_URL"))
}

func listMemberGrants(ctx context.Context, q *accountdb.Queries, s account.MemberSelection) error {
	rows, err := account.MemberInventory(ctx, q)
	if err != nil {
		return err
	}
	found := false
	for _, row := range rows {
		if s.Provider != "" && row.Provider != s.Provider || s.AccountKey != "" && row.AccountKey != s.AccountKey {
			continue
		}
		ref := row.MemberRef
		if ref == nil {
			ref = row.RetiredMemberRef
		}
		if s.GrantID != uuid.Nil && (row.ID != s.GrantID || row.GrantRevision != s.Revision || *ref != s.MemberRef) {
			continue
		}
		fmt.Println(memberLine(row.AccountKey, row.MemberGrant))
		found = true
	}
	if !found {
		if s.GrantID != uuid.Nil {
			return errors.New("stale or missing grant selection, refresh with member list")
		}
		fmt.Println("no members granted")
	}
	return nil
}

// Preserve the single-line record boundary even for unusual legacy values.
func memberField(value string) string {
	if value == "" || strings.ContainsAny(value, " \t\n\r\"\\") || !strconv.CanBackquote(value) {
		return strconv.Quote(value)
	}
	return value
}

func memberLine(key string, m accountdb.MemberGrant) string {
	status, refName, ref := "active", "member_ref", m.MemberRef
	if m.RetiredMemberRef != nil {
		status, refName, ref = "retired", "retired_member_ref", m.RetiredMemberRef
	} else if m.RevokedAt.Valid {
		status = "revoked"
	}
	role := "NULL"
	if m.Role != nil {
		role = memberField(*m.Role)
	}
	binding := "unbound (ineligible for ratification, login reuse can transfer access)"
	if m.ForgeHost != nil {
		binding = fmt.Sprintf("forge_host=%s forge_user_id=%d", memberField(*m.ForgeHost), *m.ForgeUserID)
	}
	return fmt.Sprintf("id=%s revision=%d account_key=%s provider=%s %s=%s role=%s origin=%s status=%s %s",
		m.ID, m.GrantRevision, memberField(key), m.Provider, refName, memberField(*ref), role, m.Origin, status, binding)
}

func printMemberResult(r account.MemberChange, result account.MemberResult) {
	action := map[account.MemberAction]string{
		account.MemberInvite: "invited", account.MemberEnroll: "enrolled", account.MemberRename: "renamed",
		account.MemberRenew: "renewed", account.MemberReplace: "replaced", account.MemberRevoke: "revoked",
	}
	if result.Returned {
		action[r.Action] = "returned"
	}
	fmt.Printf("%s member %s ended_sessions=%d\n", action[r.Action], memberLine(r.AccountKey, result.Grant), result.EndedSessions)
	if result.RemovedLoginOnly {
		fmt.Println("removed the login-only entry")
	}
	if r.Action == account.MemberRevoke || r.Action == account.MemberReplace {
		fmt.Println(memberRemovalWarning)
		if r.Action == account.MemberRevoke && result.Grant.ForgeUserID == nil {
			fmt.Println("Login-only revocation cannot identify a renamed holder's unlinked sessions or reserve an unknown ID.")
			fmt.Println("A login-only revocation can't be matched to an account ID, so automatic joining may admit the person again. Also remove them from the forge organization or group, or turn off auto-join.")
		}
	}
}

const memberRemovalWarning = `First remove the person's permission on the operator repository to prevent fresh login tokens.
Only this workspace's selected browser sessions ended. Remaining sessions can retain member access
until expiry (24-hour idle and seven-day absolute limits). Review login reuse before cleanup.
Membership changes neither API nor OAuth tokens. Inventory and revoke them separately for all
reviewed current and previous subjects, including account-bound, accountless and dedicated tokens.
Use a separate valid owner credential. Inventory API tokens and revoke each reviewed ID (204).
curl -fsS -H "Authorization: Bearer $OWNER_TOKEN" "$BASE/v0/tokens"
curl -fsS -X DELETE -H "Authorization: Bearer $OWNER_TOKEN" "$BASE/v0/tokens/$TOKEN_ID"
Inventory all unrevoked API tokens with full visibility. Substitute each subject for github:alice.
SELECT id, subject, account_id FROM api_tokens WHERE subject = 'github:alice' AND revoked_at IS NULL;
If no owner is available, use a superuser or BYPASSRLS with update permission. Expect UPDATE 1.
UPDATE api_tokens SET revoked_at = now() WHERE id = '<reviewed-id>' AND revoked_at IS NULL
Review OAuth grants for each qualified subject. Substitute the actual subject for github:alice.
This is subject-wide across all clients and revokes refresh and access tokens.
Set FISHHAWKD_DATABASE_URL to the same database used for removal.
fishhawkd oauth token revoke --subject 'github:alice'
Re-inventory after outstanding exchanges and remove the cleanup credential last.`
