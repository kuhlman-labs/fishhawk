package artifact_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/stagepin"
)

// A plan belongs to the attempt that stored it: a repeat inside the attempt is
// the stored plan, the same bytes in the next attempt are another one.
func TestPostgres_Create_PlanOfAnAttempt(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo, stage := artifact.NewPostgresRepository(pool), makeStage(t, pool)
	v, body := "standard_v1", []byte(`{"summary":"a plan"}`)
	params := func(attempt int) artifact.CreateParams {
		return artifact.CreateParams{StageID: stage, Kind: artifact.KindPlan, SchemaVersion: &v,
			Content: body, ContentHash: sha256Hex(body), Execution: &attempt}
	}
	count := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM artifacts WHERE stage_id = $1", stage).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	first, err := repo.Create(t.Context(), params(1))
	if err != nil || first.Execution == nil || *first.Execution != 1 {
		t.Fatalf("Create = %+v, %v; want a plan of attempt 1", first, err)
	}
	_, err = repo.Create(t.Context(), params(1))
	var dup *artifact.DuplicateError
	if !errors.As(err, &dup) || dup.Existing.ID != first.ID || !strings.Contains(err.Error(), first.ID.String()) || count() != 1 {
		t.Errorf("repeat = %v with %d plans, want DuplicateError with plan %s", err, count(), first.ID)
	}
	second, err := repo.Create(t.Context(), params(2))
	if err != nil || second.ID == first.ID || *second.Execution != 2 || count() != 2 {
		t.Errorf("attempt 2 = %+v, %v; want its own plan", second, err)
	}

	// A repeat is found before the state is looked at.
	settled := params(2)
	settled.RefuseStageStates = []string{"pending"}
	if _, err := repo.Create(t.Context(), settled); !errors.As(err, &dup) || dup.Existing.ID != second.ID {
		t.Errorf("repeat to a settled stage = %v, want DuplicateError with plan %s", err, second.ID)
	}
	settled = params(3)
	settled.RefuseStageStates = []string{"pending"}
	var refused *artifact.StageSettledError
	if _, err := repo.Create(t.Context(), settled); !errors.As(err, &refused) || refused.State != "pending" || count() != 2 {
		t.Errorf("settled stage = %v with %d plans, want StageSettledError and 2 plans", err, count())
	}

	// Artifacts that name no attempt carry none.
	plain := params(1)
	plain.Execution = nil
	if got, err := repo.Create(t.Context(), plain); err != nil || got.Execution != nil {
		t.Errorf("Create = %+v, %v; want no attempt", got, err)
	}
}

func TestPostgres_Create_PinnedToAnAttempt(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo, stage := artifact.NewPostgresRepository(pool), makeStage(t, pool)
	body := []byte(`{}`)
	p := artifact.CreateParams{StageID: stage, Kind: artifact.KindPlan, Content: body, ContentHash: sha256Hex(body)}

	var superseded stagepin.SupersededError
	if _, err := repo.Create(stagepin.With(t.Context(), stage, 2), p); !errors.As(err, &superseded) || superseded.Actual != 1 {
		t.Errorf("another attempt = %v, want SupersededError", err)
	}
	if all, err := repo.ListForStage(t.Context(), stage); err != nil || len(all) != 0 {
		t.Errorf("artifacts = %v, %v; want none stored", all, err)
	}
	if _, err := repo.Create(stagepin.With(t.Context(), stage, 1), p); err != nil {
		t.Errorf("the current attempt: %v", err)
	}
	p.StageID = uuid.New()
	if _, err := repo.Create(stagepin.With(t.Context(), p.StageID, 1), p); err == nil {
		t.Error("a stage that does not exist was accepted")
	}
}
