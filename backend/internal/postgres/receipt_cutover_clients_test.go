package postgres_test

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	rundb "github.com/kuhlman-labs/fishhawk/backend/internal/run/db"
)

// Down replaces the journal tuple. Everything else, including row identities,
// must match the populated prefix plus only the verified intervening writes.
func cutoverCheck138(t *testing.T, read *pgx.Conn, prefix opCatState) {
	t.Helper()
	got := clockCheck(t, read)
	prefix.journal = got.journal
	if got != prefix || !repositoryValue[bool](t, read, "SELECT "+cutoverAbsent) {
		t.Fatal("expected exact 0138 catalog and rows including xmin without observation objects. " + cutoverGuides)
	}
}

func TestReceiptCutoverClients(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := clockClone(t, timer)
	populateProgressHistory(t, db)
	bound := db.boundRun(t)
	repositoryExec(t, db.writer, insertRepositoryName, "github", "github.com", strings.ToLower(bound.Repo), bound.Repo, bound.RepositoryID)
	terminal := historical0135.roundTrip(t, db, historicalInput(t, "already-terminal", "succeeded"))
	saved := []historicalRun{bound, terminal}
	prefix := clockCheck(t, db.reader)
	current := rundb.New(db.writer)
	for _, phase := range []string{"before", "up", "down", "reapply"} {
		version := uint(138)
		switch phase {
		case "up", "reapply":
			if err := op137Step(db.url, cutoverPairs(t), true); err != nil {
				t.Fatalf("%s: %v", phase, err)
			}
			version = 139
		case "down":
			if err := postgres.MigrateDown(db.url); err != nil {
				t.Fatalf("0139 down: %v", err)
			}
		}

		// Keep the sqlc sessions open across DDL. Use a fresh observer for
		// catalog and xmin checks so no prepared query retains a dropped OID.
		read := clockRead(t, db.url)
		checkReceiptVersion(t, db.url, read, version, false)
		if version == 139 {
			cutoverPrevious(t, read, prefix)
		} else {
			cutoverCheck138(t, read, prefix)
		}
		before := opCatSnapshot(t, read)
		crossReadProgressRuns(t, db.reader, saved)
		added := opClientWrites(t, db, phase)
		added = append(added, clockClientEdit(t, db, current, phase, bound))
		saved = append(saved, added...)
		crossReadProgressRuns(t, db.reader, saved)
		prefix.legacy = opClientCheckWrites(t, read, before, added)
		t.Logf("%s: clean %d clocks=%s receipts=%s observation=%s seed xmin=%s cross-read=%d",
			phase, version, before.clockRows, before.rows, before.cutoverRows, before.seed, len(saved))
	}
}
