package audit_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

func TestNewestForRuns(t *testing.T) {
	t.Parallel()
	pool := pgtest.NewPool(t)
	ctx := context.Background()
	repo := audit.NewPostgresRepository(pool)
	reader := repo.(audit.NewestForRunsReader)
	add := func() uuid.UUID {
		r, err := run.NewPostgresRepository(pool).CreateRun(ctx, run.CreateRunParams{
			Repo: "acme/app", WorkflowID: "w", WorkflowSHA: "s", TriggerSource: run.TriggerCLI})
		if err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	entry := func(id uuid.UUID, category, payload string) {
		kind := audit.ActorSystem
		if _, err := repo.AppendChained(ctx, audit.ChainAppendParams{RunID: id, Timestamp: time.Now().UTC(),
			Category: category, ActorKind: &kind, Payload: json.RawMessage(payload)}); err != nil {
			t.Fatal(err)
		}
	}
	a, b, other := add(), add(), add()
	entry(a, "x", `{"n":1}`)
	entry(a, "x", `{"n":2}`)
	entry(a, "y", `{"n":3}`)
	entry(a, "z", `{"n":4}`) // not asked for
	entry(b, "x", `{"n":5}`)
	entry(other, "x", `{"n":6}`) // not asked for

	got, err := reader.NewestForRuns(ctx, []uuid.UUID{a, b}, []string{"x", "y"})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, e := range got {
		var p struct{ N int }
		if err := json.Unmarshal(e.Payload, &p); err != nil || e.Sequence == 0 || e.Timestamp.IsZero() {
			t.Fatalf("entry = %+v err = %v", e, err)
		}
		seen[e.RunID.String()+e.Category] = p.N
	}
	if len(got) != 3 || seen[a.String()+"x"] != 2 || seen[a.String()+"y"] != 3 || seen[b.String()+"x"] != 5 {
		t.Errorf("newest = %v, want a/x=2 a/y=3 b/x=5", seen)
	}
	pool.Close()
	if got, err := reader.NewestForRuns(ctx, nil, []string{"x"}); err != nil || got != nil {
		t.Errorf("no runs: %v, %v, want nothing read", got, err)
	}
	if _, err := reader.NewestForRuns(ctx, []uuid.UUID{a}, []string{"x"}); err == nil {
		t.Error("a failed read returned no error")
	}
}
