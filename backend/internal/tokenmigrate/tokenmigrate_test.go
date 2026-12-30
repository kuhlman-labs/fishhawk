package tokenmigrate

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/hostdispatcher"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// --- unit tests (no DB) ---

func TestIsSubset_AllPresent(t *testing.T) {
	defaults := []string{"read:runs", "read:audit", "write:runs", "write:approvals", "write:stages"}
	if !isSubset(defaults, defaults) {
		t.Error("full default set should be a subset of itself")
	}
}

func TestIsSubset_StrictSubset(t *testing.T) {
	defaults := []string{"read:runs", "read:audit", "write:runs", "write:approvals", "write:stages"}
	partial := []string{"read:runs", "read:audit"}
	if !isSubset(partial, defaults) {
		t.Error("partial set should be a subset of defaults")
	}
}

func TestIsSubset_EmptyTokenScopes(t *testing.T) {
	defaults := []string{"read:runs", "read:audit", "write:runs", "write:approvals", "write:stages"}
	if !isSubset([]string{}, defaults) {
		t.Error("empty set should be a subset of any set")
	}
}

func TestIsSubset_NonDefaultScope(t *testing.T) {
	defaults := []string{"read:runs", "read:audit", "write:runs", "write:approvals", "write:stages"}
	extra := []string{"read:runs", "read:audit", "custom:scope"}
	if isSubset(extra, defaults) {
		t.Error("set with custom:scope should not be a subset of defaults")
	}
}

func TestMissingScopes_AllPresent(t *testing.T) {
	defaults := []string{"read:runs", "read:audit", "write:runs", "write:approvals", "write:stages"}
	if got := missingScopes(defaults, defaults); len(got) != 0 {
		t.Errorf("missing from full set = %v, want empty", got)
	}
}

func TestMissingScopes_StrictSubset(t *testing.T) {
	defaults := []string{"read:runs", "read:audit", "write:runs", "write:approvals", "write:stages"}
	partial := []string{"read:runs", "read:audit"}
	got := missingScopes(partial, defaults)
	if len(got) != 3 {
		t.Errorf("missing count = %d, want 3; got %v", len(got), got)
	}
}

func TestMissingScopes_EmptyHave(t *testing.T) {
	defaults := []string{"read:runs", "read:audit", "write:runs", "write:approvals", "write:stages"}
	got := missingScopes([]string{}, defaults)
	if len(got) != len(defaults) {
		t.Errorf("missing from empty = %d, want %d", len(got), len(defaults))
	}
}
func seedToken(t *testing.T, pool *pgxpool.Pool, subject string, scopes []string) string {
	t.Helper()
	id := uuid.New().String()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO api_tokens (id, subject, token_hash, scopes)
		 VALUES ($1, $2, $3, $4)`,
		id, subject, "hash-"+id, scopes)
	if err != nil {
		t.Fatalf("seed token subject=%s: %v", subject, err)
	}
	return id
}

func queryScopes(t *testing.T, pool *pgxpool.Pool, id string) []string {
	t.Helper()
	var scopes []string
	err := pool.QueryRow(context.Background(),
		`SELECT scopes FROM api_tokens WHERE id = $1`, id).Scan(&scopes)
	if err != nil {
		t.Fatalf("query scopes id=%s: %v", id, err)
	}
	return scopes
}

var testDefaults = []string{"read:runs", "read:audit", "write:runs", "write:approvals", "write:stages"}

func TestMigrateScopes_Integration(t *testing.T) {
	pool := pgtest.NewPool(t)

	// Token A: full default set — should be skipped.
	idA := seedToken(t, pool, "operator:full", testDefaults)
	// Token B: strict subset — should be migrated.
	idB := seedToken(t, pool, "operator:subset", []string{"read:runs", "read:audit"})
	// Token C: has a non-default scope — should be skipped.
	idC := seedToken(t, pool, "operator:custom", []string{"read:runs", "custom:scope"})

	var buf bytes.Buffer

	// Dry-run: correct summary, nothing written.
	summary, err := MigrateScopes(context.Background(), pool, testDefaults, true, &buf)
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if summary.Scanned != 3 || summary.Migrated != 1 || summary.Skipped != 2 {
		t.Errorf("dry-run summary = %+v, want Scanned=3 Migrated=1 Skipped=2", summary)
	}
	if got := queryScopes(t, pool, idB); len(got) != 2 {
		t.Errorf("dry-run mutated token B: scopes=%v, want original 2", got)
	}

	buf.Reset()

	// Apply: promotes token B.
	summary, err = MigrateScopes(context.Background(), pool, testDefaults, false, &buf)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if summary.Scanned != 3 || summary.Migrated != 1 || summary.Skipped != 2 {
		t.Errorf("apply summary = %+v, want Scanned=3 Migrated=1 Skipped=2", summary)
	}
	if got := queryScopes(t, pool, idB); !equalStringSlices(got, testDefaults) {
		t.Errorf("token B scopes after apply = %v, want %v", got, testDefaults)
	}
	// A and C unchanged.
	if got := queryScopes(t, pool, idA); !equalStringSlices(got, testDefaults) {
		t.Errorf("token A unexpectedly changed: %v", got)
	}
	if got := queryScopes(t, pool, idC); !equalStringSlices(got, []string{"read:runs", "custom:scope"}) {
		t.Errorf("token C unexpectedly changed: %v", got)
	}

	buf.Reset()

	// Second apply is a no-op.
	summary, err = MigrateScopes(context.Background(), pool, testDefaults, false, &buf)
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if summary.Migrated != 0 {
		t.Errorf("second apply Migrated = %d, want 0 (idempotent)", summary.Migrated)
	}
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[string]int, len(a))
	for _, s := range a {
		set[s]++
	}
	for _, s := range b {
		set[s]--
		if set[s] < 0 {
			return false
		}
	}
	return true
}

// TestMigrateScopes_SkipsHostDispatcherToken pins R3 (E88.2 / #4526): a
// host-dispatcher token's profile is a strict subset of the operator default,
// so without the skip `--apply` would promote it to the full operator set,
// write:approvals included. Counterfactual run by hand: deleting the
// hostdispatcher.IsSubject skip made --apply promote the row, RED.
func TestMigrateScopes_SkipsHostDispatcherToken(t *testing.T) {
	profile := hostdispatcher.Scopes()
	// Precondition: the profile is a strict subset of the defaults, so the
	// subset rule WOULD promote it.
	if !isSubset(profile, testDefaults) || len(missingScopes(profile, testDefaults)) == 0 {
		t.Fatalf("precondition: profile %v must be a strict subset of %v", profile, testDefaults)
	}

	pool := pgtest.NewPool(t)
	idD := seedToken(t, pool, "host-dispatcher/devbox", profile)
	idB := seedToken(t, pool, "operator:subset", []string{"read:runs", "read:audit"})

	for _, dry := range []bool{true, false} {
		var buf bytes.Buffer
		summary, err := MigrateScopes(context.Background(), pool, testDefaults, dry, &buf)
		if err != nil {
			t.Fatalf("dry=%v: %v", dry, err)
		}
		if summary.Scanned != 2 || summary.Migrated != 1 || summary.Skipped != 1 {
			t.Errorf("dry=%v summary = %+v, want Scanned=2 Migrated=1 Skipped=1", dry, summary)
		}
		if !strings.Contains(buf.String(), `skip  subject="host-dispatcher/devbox" id=`+idD+" (host-dispatcher profile)") {
			t.Errorf("dry=%v output does not name the dispatcher skip:\n%s", dry, buf.String())
		}
		if got := queryScopes(t, pool, idD); !equalStringSlices(got, profile) {
			t.Fatalf("dry=%v dispatcher token scopes = %v, want unchanged %v", dry, got, profile)
		}
	}
	// The operator subset token is still promoted, so the skip is
	// dispatcher-only.
	if got := queryScopes(t, pool, idB); !equalStringSlices(got, testDefaults) {
		t.Errorf("operator subset token = %v, want promoted to %v", got, testDefaults)
	}
}

// TestMigrateScopes_QuotesSubjects: a subject is free text. Each candidate stays
// one line whatever it holds, so a reader of the inventory cannot be shown a
// line that no token stands behind (#6679).
func TestMigrateScopes_QuotesSubjects(t *testing.T) {
	pool := pgtest.NewPool(t)
	forged := "a\nmigrate subject=\"b\" id=11111111-1111-1111-1111-111111111111 add=[read:runs]"
	id := seedToken(t, pool, forged, []string{"read:runs"})
	skipped := seedToken(t, pool, "c\nd", []string{"custom:scope"})

	var buf bytes.Buffer
	if _, err := MigrateScopes(context.Background(), pool, testDefaults, true, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if got := strings.Count(out, "\n"); got != 3 {
		t.Errorf("%d lines, want the mode line and one per token:\n%s", got, out)
	}
	for _, want := range []string{
		"\nmigrate subject=" + strconv.Quote(forged) + " id=" + id + " add=[",
		"\nskip  subject=" + strconv.Quote("c\nd") + " id=" + skipped + " (has non-default scope)\n",
	} {
		if !strings.Contains("\n"+out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// TestMigrateScopes_SkipsWatchSeatToken pins the watch seat exclusion
// (E116.2 / #5711) as a SUBJECT rule. Since E116.4 / #5713 the profile
// carries write:messages, outside the operator default, so a current watch
// token would also fall to the subset rule's "has non-default scope" skip.
// The test therefore proves the subject skip two ways: a current-profile
// token is skipped with the "watch seat profile" reason, not the subset
// reason; and a pre-E116.4 seat's read:runs + read:audit token, a strict
// SUBSET that the subset rule alone would promote (and the server would then
// refuse as watch_seat_overscoped, bricking the seat), reads back unchanged
// after a dry run AND an apply. The operator subset token beside them is
// still promoted, so the skip is watch-only.
func TestMigrateScopes_SkipsWatchSeatToken(t *testing.T) {
	profile := watchseat.Scopes()
	if isSubset(profile, testDefaults) {
		t.Fatalf("precondition: profile %v must carry a scope outside %v (write:messages)", profile, testDefaults)
	}
	legacy := []string{watchseat.ScopeReadRuns, watchseat.ScopeReadAudit}
	if !isSubset(legacy, testDefaults) || len(missingScopes(legacy, testDefaults)) == 0 {
		t.Fatalf("precondition: pre-E116.4 profile %v must be a strict subset of %v", legacy, testDefaults)
	}

	pool := pgtest.NewPool(t)
	idW := seedToken(t, pool, "watch/kuhlman-labs/fishhawk", profile)
	// A seat attached before E116.4: the subset rule alone would promote it.
	idL := seedToken(t, pool, "watch/kuhlman-labs/legacy", legacy)
	// A malformed watch/ subject is still a watch (prefix match) and skipped.
	idM := seedToken(t, pool, "watch/owner", legacy)
	idB := seedToken(t, pool, "operator:subset", []string{"read:runs", "read:audit"})

	want := map[string]struct {
		id     string
		scopes []string
	}{
		"watch/kuhlman-labs/fishhawk": {idW, profile},
		"watch/kuhlman-labs/legacy":   {idL, legacy},
		"watch/owner":                 {idM, legacy},
	}
	for _, dry := range []bool{true, false} {
		var buf bytes.Buffer
		summary, err := MigrateScopes(context.Background(), pool, testDefaults, dry, &buf)
		if err != nil {
			t.Fatalf("dry=%v: %v", dry, err)
		}
		if summary.Scanned != 4 || summary.Migrated != 1 || summary.Skipped != 3 {
			t.Errorf("dry=%v summary = %+v, want Scanned=4 Migrated=1 Skipped=3", dry, summary)
		}
		for subj, w := range want {
			if !strings.Contains(buf.String(), `skip  subject="`+subj+`" id=`+w.id+" (watch seat profile)") {
				t.Errorf("dry=%v output does not name the %s subject skip:\n%s", dry, subj, buf.String())
			}
			if got := queryScopes(t, pool, w.id); !equalStringSlices(got, w.scopes) {
				t.Fatalf("dry=%v %s scopes = %v, want unchanged %v", dry, subj, got, w.scopes)
			}
		}
	}
	if got := queryScopes(t, pool, idB); !equalStringSlices(got, testDefaults) {
		t.Errorf("operator subset token = %v, want promoted to %v", got, testDefaults)
	}
}
