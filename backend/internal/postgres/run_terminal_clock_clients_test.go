package postgres_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	rundb "github.com/kuhlman-labs/fishhawk/backend/internal/run/db"
)

// Keep both historical projections and the current client on the same
// sessions across DDL. Check committed state on an independent connection.
func TestRunTerminalClockClients(t *testing.T) {
	timer := pg16StartTiming(t)
	defer timer.done()
	db := op137Clone(t, timer)
	populateProgressHistory(t, db)
	bound := db.boundRun(t)
	repositoryExec(t, db.writer, insertRepositoryName, "github", "github.com", strings.ToLower(bound.Repo), bound.Repo, bound.RepositoryID)
	opCatCheck(t, db.reader)
	prefix := opCatSnapshot(t, db.reader)
	saved := []historicalRun{bound}
	current := rundb.New(db.writer)
	for _, phase := range []string{"before", "up", "down", "reapply"} {
		version := uint(137)
		switch phase {
		case "up", "reapply":
			if err := op137Step(db.url, clockPairs(t), true); err != nil {
				t.Fatalf("%s: %v", phase, err)
			}
			version = 138
		case "down":
			if err := postgres.MigrateDown(db.url); err != nil {
				t.Fatalf("0138 down: %v", err)
			}
		}

		read := clockRead(t, db.url)
		checkReceiptVersion(t, db.url, read, version, false)
		before := opCatSnapshot(t, read)
		if version == 138 {
			clockPrevious(t, read, prefix)
		} else {
			prefix.journal = before.journal
			if before.clockOID != 0 || before.trackerOID != 0 || before != prefix {
				t.Fatal("expected exact 0137 catalog, receipts, progress and prior rows including xmin")
			}
		}

		crossReadProgressRuns(t, db.reader, saved)
		added := opClientWrites(t, db, phase)
		edited := clockClientEdit(t, db, current, phase, bound)
		added = append(added, edited)
		saved = append(saved, added...)
		crossReadProgressRuns(t, db.reader, saved)
		prefix.legacy = opClientCheckWrites(t, read, before, added)
		t.Logf("%s: clean %d clock=%s receipts=%s seed xmin=%s cross-read=%d",
			phase, version, before.clockRows, before.rows, before.seed, len(saved))
	}
}

// A binding alone preserves updated_at. A terminal transition and subsequent
// edit must still run the existing setter, with no clock or receipt writes.
func clockClientEdit(t *testing.T, db historicalDB, current *rundb.Queries, phase string, bound historicalRun) historicalRun {
	t.Helper()
	run := historical0135.roundTrip(t, db, historicalInput(t, phase+"-bound", "running"))
	run.RepositoryID = bound.RepositoryID
	repositoryExec(t, db.writer, "UPDATE public.runs SET repository_id=$1 WHERE id=$2", run.RepositoryID, run.ID)
	if got := historical0135.read(t, db.reader, run); !reflect.DeepEqual(got, run) {
		t.Fatalf("%s: first binding changed another column, updated_at %v -> %v", phase, run.UpdatedAt, got.UpdatedAt)
	}

	run.State = "cancelled"
	row, err := current.UpdateRunState(t.Context(), rundb.UpdateRunStateParams{ID: run.ID, State: run.State})
	historicalCheck(t, "current terminal entry", historicalCurrent(row), err, run)
	if !row.UpdatedAt.Time.After(run.UpdatedAt.Time) {
		t.Fatal("terminal entry did not advance updated_at")
	}
	run.PredictedRuntimeMinutes = 42
	edited, err := current.SetRunPredictedRuntimeMinutes(t.Context(), rundb.SetRunPredictedRuntimeMinutesParams{
		ID: run.ID, PredictedRuntimeMinutes: run.PredictedRuntimeMinutes,
	})
	historicalCheck(t, "current terminal edit", historicalCurrent(edited), err, run)
	if !edited.UpdatedAt.Time.After(row.UpdatedAt.Time) || edited.PredictedRuntimeMinutes != run.PredictedRuntimeMinutes {
		t.Fatal("terminal edit did not update predicted runtime and updated_at")
	}
	run.UpdatedAt = edited.UpdatedAt
	if got := historical0135.read(t, db.reader, run); !reflect.DeepEqual(got, run) {
		t.Fatal("terminal edit changed the 0135 projection")
	}
	legacy := run
	legacy.RepositoryID = nil
	if got := historical0132.read(t, db.reader, legacy); !reflect.DeepEqual(got, legacy) {
		t.Fatal("terminal edit changed the 0132 projection")
	}
	return run
}
