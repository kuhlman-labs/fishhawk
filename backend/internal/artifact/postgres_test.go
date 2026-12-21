package artifact_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	artifactdb "github.com/kuhlman-labs/fishhawk/backend/internal/artifact/db"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// makeStage creates a run + a stage, returning the stage's UUID so
// the artifact tests have a valid foreign-key target.
func makeStage(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	repo := run.NewPostgresRepository(pool)
	r, err := repo.CreateRun(context.Background(), run.CreateRunParams{
		Repo:          "kuhlman-labs/fishhawk",
		WorkflowID:    "feature_change",
		WorkflowSHA:   "deadbeef",
		TriggerSource: run.TriggerCLI,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	s, err := repo.CreateStage(context.Background(), run.CreateStageParams{
		RunID:        r.ID,
		Sequence:     0,
		Type:         run.StageTypePlan,
		ExecutorKind: run.ExecutorAgent,
		ExecutorRef:  "claude-code",
	})
	if err != nil {
		t.Fatalf("create stage: %v", err)
	}
	return s.ID
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestPostgres_CreateAndGetArtifact(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := artifact.NewPostgresRepository(pool)
	stageID := makeStage(t, pool)

	body, err := json.Marshal(map[string]any{
		"plan_version": "standard_v1",
		"summary":      "test plan",
	})
	if err != nil {
		t.Fatal(err)
	}
	v := "standard_v1"
	created, err := repo.Create(context.Background(), artifact.CreateParams{
		StageID:       stageID,
		Kind:          artifact.KindPlan,
		SchemaVersion: &v,
		Content:       body,
		ContentHash:   sha256Hex(body),
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.Kind != artifact.KindPlan {
		t.Errorf("Kind = %q, want plan", created.Kind)
	}

	got, err := repo.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.ID != created.ID {
		t.Errorf("id mismatch")
	}
	// Postgres normalizes JSONB whitespace; compare via decoded value
	// rather than raw bytes.
	var roundTripped map[string]any
	if err := json.Unmarshal(got.Content, &roundTripped); err != nil {
		t.Fatalf("decode round-tripped content: %v", err)
	}
	if roundTripped["plan_version"] != "standard_v1" || roundTripped["summary"] != "test plan" {
		t.Errorf("decoded content = %v, want {plan_version: standard_v1, summary: test plan}", roundTripped)
	}
}

// TestPostgres_CreateAndGet_DeploymentKind pins E23.5 / #1385: the
// `deployment` artifact kind (ADR-038) round-trips through Create + Get +
// ListForStage. This is the real-DB assertion that migration 0037 widened
// artifacts_kind_check to admit it — the pgtest template auto-applies 0037,
// so a Create with KindDeployment that would fail SQLSTATE 23514 against the
// un-migrated two-value CHECK succeeds here.
func TestPostgres_CreateAndGet_DeploymentKind(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := artifact.NewPostgresRepository(pool)
	stageID := makeStage(t, pool)

	body, err := json.Marshal(map[string]any{
		"environment":      "production",
		"ref":              "1111111111111111111111111111111111111111",
		"external_run_url": "https://github.com/kuhlman-labs/fishhawk/actions/runs/42",
		"outcome":          "succeeded",
		"rollback_handle":  "deploy-42",
	})
	if err != nil {
		t.Fatal(err)
	}
	created, err := repo.Create(context.Background(), artifact.CreateParams{
		StageID:     stageID,
		Kind:        artifact.KindDeployment,
		Content:     body,
		ContentHash: sha256Hex(body),
	})
	if err != nil {
		t.Fatalf("Create deployment artifact (migration 0037 must admit the kind): %v", err)
	}
	if created.Kind != artifact.KindDeployment {
		t.Errorf("Kind = %q, want deployment", created.Kind)
	}

	got, err := repo.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Kind != artifact.KindDeployment {
		t.Errorf("round-tripped Kind = %q, want deployment", got.Kind)
	}

	listed, err := repo.ListForStage(context.Background(), stageID)
	if err != nil {
		t.Fatalf("ListForStage: %v", err)
	}
	var found bool
	for _, a := range listed {
		if a.ID == created.ID && a.Kind == artifact.KindDeployment {
			found = true
		}
	}
	if !found {
		t.Errorf("ListForStage did not return the deployment artifact; got %d artifacts", len(listed))
	}
}

// TestPostgres_CreateAndGet_AcceptanceKind pins E31.3 / #1531: the
// `acceptance` artifact kind (ADR-049) round-trips through Create + Get +
// ListForStage. This is the real-DB assertion that migration 0045 widened
// artifacts_kind_check to admit it — the pgtest template auto-applies 0045,
// so a Create with KindAcceptance that would fail SQLSTATE 23514 against the
// un-migrated three-value CHECK succeeds here. The constant + migration
// coupling gate: if either is missing, this test fails.
func TestPostgres_CreateAndGet_AcceptanceKind(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := artifact.NewPostgresRepository(pool)
	stageID := makeStage(t, pool)

	body, err := json.Marshal(map[string]any{
		"outcome": "accepted",
		"criteria": []map[string]any{
			{"id": "AC-1", "passed": true, "evidence_hash": "abc123"},
			{"id": "AC-2", "passed": true, "evidence_hash": "def456"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	created, err := repo.Create(context.Background(), artifact.CreateParams{
		StageID:     stageID,
		Kind:        artifact.KindAcceptance,
		Content:     body,
		ContentHash: sha256Hex(body),
	})
	if err != nil {
		t.Fatalf("Create acceptance artifact (migration 0045 must admit the kind): %v", err)
	}
	if created.Kind != artifact.KindAcceptance {
		t.Errorf("Kind = %q, want acceptance", created.Kind)
	}

	got, err := repo.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Kind != artifact.KindAcceptance {
		t.Errorf("round-tripped Kind = %q, want acceptance", got.Kind)
	}

	listed, err := repo.ListForStage(context.Background(), stageID)
	if err != nil {
		t.Fatalf("ListForStage: %v", err)
	}
	var found bool
	for _, a := range listed {
		if a.ID == created.ID && a.Kind == artifact.KindAcceptance {
			found = true
		}
	}
	if !found {
		t.Errorf("ListForStage did not return the acceptance artifact; got %d artifacts", len(listed))
	}
}

// TestPostgres_CreateAndGet_ReleaseNotesKind pins E33.2 / #1587: the
// `release_notes` artifact kind (ADR-051 option B) round-trips through Create +
// Get + ListForStage. This is the real-DB assertion that migration 0051 widened
// artifacts_kind_check to admit it — the pgtest template auto-applies 0051,
// so a Create with KindReleaseNotes that would fail SQLSTATE 23514 against the
// un-migrated four-value CHECK succeeds here. The constant + migration
// coupling gate: if either is missing, this test fails.
func TestPostgres_CreateAndGet_ReleaseNotesKind(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := artifact.NewPostgresRepository(pool)
	stageID := makeStage(t, pool)

	body, err := json.Marshal(map[string]any{
		"repo":     "kuhlman-labs/fishhawk",
		"from":     "v0.1.0",
		"to":       "main",
		"markdown": "# Release notes: kuhlman-labs/fishhawk\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	created, err := repo.Create(context.Background(), artifact.CreateParams{
		StageID:     stageID,
		Kind:        artifact.KindReleaseNotes,
		Content:     body,
		ContentHash: sha256Hex(body),
	})
	if err != nil {
		t.Fatalf("Create release_notes artifact (migration 0051 must admit the kind): %v", err)
	}
	if created.Kind != artifact.KindReleaseNotes {
		t.Errorf("Kind = %q, want release_notes", created.Kind)
	}

	got, err := repo.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Kind != artifact.KindReleaseNotes {
		t.Errorf("round-tripped Kind = %q, want release_notes", got.Kind)
	}

	listed, err := repo.ListForStage(context.Background(), stageID)
	if err != nil {
		t.Fatalf("ListForStage: %v", err)
	}
	var found bool
	for _, a := range listed {
		if a.ID == created.ID && a.Kind == artifact.KindReleaseNotes {
			found = true
		}
	}
	if !found {
		t.Errorf("ListForStage did not return the release_notes artifact; got %d artifacts", len(listed))
	}
}

// TestPostgres_CreateAndGet_GroomingReportKind pins E54.3 / #2235: the
// `grooming_report` artifact kind (ADR-065 §3) round-trips through Create +
// Get + ListForStage. This is the real-DB assertion that migration 0073 widened
// artifacts_kind_check to admit it — the pgtest template auto-applies 0073, so a
// Create with KindGroomingReport that would fail SQLSTATE 23514 against the
// un-migrated five-value CHECK succeeds here. The constant + migration coupling
// gate: if either is missing, this test fails.
func TestPostgres_CreateAndGet_GroomingReportKind(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := artifact.NewPostgresRepository(pool)
	stageID := makeStage(t, pool)

	body, err := json.Marshal(map[string]any{
		"kind":           "grooming_report",
		"report_version": "grooming_report_v1",
		"summary":        "Groomed four alpha-phase items.",
	})
	if err != nil {
		t.Fatal(err)
	}
	schemaVersion := "grooming_report_v1"
	created, err := repo.Create(context.Background(), artifact.CreateParams{
		StageID:       stageID,
		Kind:          artifact.KindGroomingReport,
		SchemaVersion: &schemaVersion,
		Content:       body,
		ContentHash:   sha256Hex(body),
	})
	if err != nil {
		t.Fatalf("Create grooming_report artifact (migration 0073 must admit the kind): %v", err)
	}
	if created.Kind != artifact.KindGroomingReport {
		t.Errorf("Kind = %q, want grooming_report", created.Kind)
	}

	got, err := repo.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Kind != artifact.KindGroomingReport {
		t.Errorf("round-tripped Kind = %q, want grooming_report", got.Kind)
	}
	if got.SchemaVersion == nil || *got.SchemaVersion != schemaVersion {
		t.Errorf("round-tripped SchemaVersion = %v, want %q", got.SchemaVersion, schemaVersion)
	}

	listed, err := repo.ListForStage(context.Background(), stageID)
	if err != nil {
		t.Fatalf("ListForStage: %v", err)
	}
	var found bool
	for _, a := range listed {
		if a.ID == created.ID && a.Kind == artifact.KindGroomingReport {
			found = true
		}
	}
	if !found {
		t.Errorf("ListForStage did not return the grooming_report artifact; got %d artifacts", len(listed))
	}
}

// TestPostgres_CreateAndGet_AcceptanceTranscriptKind pins E72.5 / #3329: the
// `acceptance_transcript` artifact kind round-trips through Create + Get +
// ListForStage on the real DB — the proof that migration 0083 widened
// artifacts_kind_check to admit it (a Create against the un-widened CHECK
// fails SQLSTATE 23514). SchemaVersion is nil, as the endpoint persists it.
func TestPostgres_CreateAndGet_AcceptanceTranscriptKind(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := artifact.NewPostgresRepository(pool)
	stageID := makeStage(t, pool)

	body := []byte(`{"criteria":[{"id":"crit-a","requests":[{"method":"GET","path":"/healthz","status":200,"elapsed_ms":3}],"assertion":"200","outcome":"passed","wall_ms":4}]}`)
	created, err := repo.Create(context.Background(), artifact.CreateParams{
		StageID:     stageID,
		Kind:        artifact.KindAcceptanceTranscript,
		Content:     body,
		ContentHash: sha256Hex(body),
	})
	if err != nil {
		t.Fatalf("Create acceptance_transcript artifact (migration 0083 must admit the kind): %v", err)
	}
	if created.Kind != artifact.KindAcceptanceTranscript {
		t.Errorf("Kind = %q, want acceptance_transcript", created.Kind)
	}
	got, err := repo.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Kind != artifact.KindAcceptanceTranscript {
		t.Errorf("round-tripped Kind = %q, want acceptance_transcript", got.Kind)
	}
	if got.SchemaVersion != nil {
		t.Errorf("round-tripped SchemaVersion = %v, want nil", *got.SchemaVersion)
	}
	listed, err := repo.ListForStage(context.Background(), stageID)
	if err != nil {
		t.Fatalf("ListForStage: %v", err)
	}
	var found bool
	for _, a := range listed {
		if a.ID == created.ID && a.Kind == artifact.KindAcceptanceTranscript {
			found = true
		}
	}
	if !found {
		t.Errorf("ListForStage did not return the acceptance_transcript artifact; got %d artifacts", len(listed))
	}
}

// TestPostgres_CreateAndGet_UpkeepReportKind pins E79.2 / #3726: the
// `upkeep_report` artifact kind, carrying schema version upkeep_report_v1,
// round-trips through Create + Get + ListForStage on the real DB — the proof
// that migration 0095 widened artifacts_kind_check to admit it (a Create
// against the un-widened CHECK fails SQLSTATE 23514).
func TestPostgres_CreateAndGet_UpkeepReportKind(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := artifact.NewPostgresRepository(pool)
	stageID := makeStage(t, pool)

	body := []byte(`{"kind":"upkeep_report","findings":[]}`)
	schemaVersion := "upkeep_report_v1"
	created, err := repo.Create(context.Background(), artifact.CreateParams{
		StageID:       stageID,
		Kind:          artifact.KindUpkeepReport,
		SchemaVersion: &schemaVersion,
		Content:       body,
		ContentHash:   sha256Hex(body),
	})
	if err != nil {
		t.Fatalf("Create upkeep_report artifact (migration 0095 must admit the kind): %v", err)
	}
	if created.Kind != artifact.KindUpkeepReport {
		t.Errorf("Kind = %q, want upkeep_report", created.Kind)
	}
	got, err := repo.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Kind != artifact.KindUpkeepReport {
		t.Errorf("round-tripped Kind = %q, want upkeep_report", got.Kind)
	}
	if got.SchemaVersion == nil || *got.SchemaVersion != schemaVersion {
		t.Errorf("round-tripped SchemaVersion = %v, want %q", got.SchemaVersion, schemaVersion)
	}
	listed, err := repo.ListForStage(context.Background(), stageID)
	if err != nil {
		t.Fatalf("ListForStage: %v", err)
	}
	var found bool
	for _, a := range listed {
		if a.ID == created.ID && a.Kind == artifact.KindUpkeepReport {
			found = true
		}
	}
	if !found {
		t.Errorf("ListForStage did not return the upkeep_report artifact; got %d artifacts", len(listed))
	}
}

// TestPostgres_CreateAndGet_CommsReportKind pins E81.5 / #3775: the
// `comms_report` artifact kind, carrying schema version comms_report_v1,
// round-trips through Create + Get + ListForStage on the real DB — the proof
// that migration 0098 widened artifacts_kind_check to admit it (a Create
// against the un-widened CHECK fails SQLSTATE 23514).
func TestPostgres_CreateAndGet_CommsReportKind(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := artifact.NewPostgresRepository(pool)
	stageID := makeStage(t, pool)

	body := []byte(`{"kind":"comms_report","drafts":[]}`)
	schemaVersion := "comms_report_v1"
	created, err := repo.Create(context.Background(), artifact.CreateParams{
		StageID:       stageID,
		Kind:          artifact.KindCommsReport,
		SchemaVersion: &schemaVersion,
		Content:       body,
		ContentHash:   sha256Hex(body),
	})
	if err != nil {
		t.Fatalf("Create comms_report artifact (migration 0098 must admit the kind): %v", err)
	}
	if created.Kind != artifact.KindCommsReport {
		t.Errorf("Kind = %q, want comms_report", created.Kind)
	}
	got, err := repo.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Kind != artifact.KindCommsReport {
		t.Errorf("round-tripped Kind = %q, want comms_report", got.Kind)
	}
	if got.SchemaVersion == nil || *got.SchemaVersion != schemaVersion {
		t.Errorf("round-tripped SchemaVersion = %v, want %q", got.SchemaVersion, schemaVersion)
	}
	listed, err := repo.ListForStage(context.Background(), stageID)
	if err != nil {
		t.Fatalf("ListForStage: %v", err)
	}
	var found bool
	for _, a := range listed {
		if a.ID == created.ID && a.Kind == artifact.KindCommsReport {
			found = true
		}
	}
	if !found {
		t.Errorf("ListForStage did not return the comms_report artifact; got %d artifacts", len(listed))
	}
}

func TestPostgres_GetArtifact_NotFound(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := artifact.NewPostgresRepository(pool)

	_, err := repo.Get(context.Background(), uuid.New())
	if !errors.Is(err, artifact.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestPostgres_GetByHash_DeduplicatesIdenticalContent(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := artifact.NewPostgresRepository(pool)
	stageID := makeStage(t, pool)

	body := []byte(`{"summary":"x"}`)
	hash := sha256Hex(body)
	first, err := repo.Create(context.Background(), artifact.CreateParams{
		StageID:     stageID,
		Kind:        artifact.KindPlan,
		Content:     body,
		ContentHash: hash,
	})
	if err != nil {
		t.Fatal(err)
	}

	got, err := repo.GetByHash(context.Background(), stageID, hash)
	if err != nil {
		t.Fatalf("GetByHash: %v", err)
	}
	if got.ID != first.ID {
		t.Errorf("dedup miss; expected first.ID = %s, got %s", first.ID, got.ID)
	}
}

func TestPostgres_GetByHash_NotFound(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := artifact.NewPostgresRepository(pool)
	stageID := makeStage(t, pool)

	_, err := repo.GetByHash(context.Background(), stageID, "no-such-hash")
	if !errors.Is(err, artifact.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestPostgres_ListForStage_OrderedByCreatedAt(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := artifact.NewPostgresRepository(pool)
	stageID := makeStage(t, pool)

	for i := 0; i < 3; i++ {
		body := []byte(`{"i":` + string(rune('0'+i)) + `}`)
		if _, err := repo.Create(context.Background(), artifact.CreateParams{
			StageID:     stageID,
			Kind:        artifact.KindPlan,
			Content:     body,
			ContentHash: sha256Hex(body),
		}); err != nil {
			t.Fatal(err)
		}
		// Tiny pause to ensure created_at differs at the
		// microsecond resolution Postgres uses for timestamptz.
		time.Sleep(2 * time.Millisecond)
	}

	got, err := repo.ListForStage(context.Background(), stageID)
	if err != nil {
		t.Fatalf("ListForStage: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3", len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i].CreatedAt.Before(got[i-1].CreatedAt) {
			t.Errorf("ordering violation: created[%d] < created[%d]", i, i-1)
		}
	}
}

// TestPostgres_ConflictResolutionDiff_RoundTripAndCrossCheck pins #4795 E4:
// a conflict_resolution_diff artifact round-trips through Create, Get and
// GetByHash on the real DB (migration 0117 admits the kind), and the loader's
// cross-check over the READ-BACK row decodes the patch and accepts the stored
// hash even though JSONB normalised the content bytes.
func TestPostgres_ConflictResolutionDiff_RoundTripAndCrossCheck(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := artifact.NewPostgresRepository(pool)
	stageID := makeStage(t, pool)

	body, err := json.Marshal(artifact.ConflictResolutionDiffContent{
		Schema: artifact.ConflictResolutionDiffSchema, HeadSHA: "h1", BaseSHA: "h0",
		ResolvedPaths: []string{"backend/x.go"}, Patch: "-<<<<<<< HEAD\n+resolved\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256Hex(body)
	schema := artifact.ConflictResolutionDiffSchema
	created, err := repo.Create(context.Background(), artifact.CreateParams{
		StageID: stageID, Kind: artifact.KindConflictResolutionDiff, SchemaVersion: &schema,
		Content: body, ContentHash: hash,
	})
	if err != nil {
		t.Fatalf("Create conflict_resolution_diff (migration 0117 must admit the kind): %v", err)
	}
	got, err := repo.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if sha256Hex(got.Content) == hash {
		t.Logf("JSONB kept the bytes identical; the column-to-row comparison is still the one exercised")
	}
	byHash, err := repo.GetByHash(context.Background(), stageID, hash)
	if err != nil || byHash.ID != created.ID {
		t.Fatalf("GetByHash = %v, %v; want the created artifact", byHash, err)
	}
	content, cause := artifact.CheckConflictResolutionDiff(got, stageID, hash, "h1")
	if cause != "" {
		t.Fatalf("cross-check over the read-back row failed: %s", cause)
	}
	if content.Patch != "-<<<<<<< HEAD\n+resolved\n" || len(content.ResolvedPaths) != 1 {
		t.Errorf("decoded content = %+v", content)
	}
	if _, cause := artifact.CheckConflictResolutionDiff(got, stageID, hash, "other-head"); cause != artifact.ConflictResolutionDiffCauseHeadMismatch {
		t.Errorf("head mismatch cause = %q", cause)
	}
}

func TestArtifactListForStageTx(t *testing.T) {
	pool := pgtest.NewPool(t)
	repo := artifact.NewPostgresRepository(pool)
	ctx := t.Context()
	other := makeStage(t, pool)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	insert := func(t *testing.T, db artifactdb.DBTX, stageID uuid.UUID, n int) uuid.UUID {
		t.Helper()
		id := uuid.New()
		body := fmt.Sprintf(`{"revision":%d}`, n)
		_, err := db.Exec(ctx, `INSERT INTO artifacts
			(id, stage_id, kind, schema_version, content, content_hash, created_at)
			VALUES ($1, $2, 'plan', 'standard_v1', $3, $4, $5)`,
			id, stageID, body, sha256Hex([]byte(body)), at.Add(time.Duration(n)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	insert(t, pool, other, 1)
	check := func(t *testing.T, stage uuid.UUID, rows []*artifact.Artifact, ids ...uuid.UUID) {
		t.Helper()
		if len(rows) != len(ids) {
			t.Fatalf("got %d artifacts, want %d", len(rows), len(ids))
		}
		for i, a := range rows {
			var content map[string]int
			n := i + 1
			hash := sha256Hex([]byte(fmt.Sprintf(`{"revision":%d}`, n)))
			if a.ID != ids[i] || a.StageID != stage || a.Kind != artifact.KindPlan ||
				a.SchemaVersion == nil || *a.SchemaVersion != "standard_v1" || a.ContentHash != hash ||
				!a.CreatedAt.Equal(at.Add(time.Duration(n)*time.Minute)) ||
				json.Unmarshal(a.Content, &content) != nil || len(content) != 1 || content["revision"] != n {
				t.Fatalf("artifact %d = %+v, want revision %d, id %s", i, a, n, ids[i])
			}
		}
	}
	for _, name := range []string{"newest", "other-stage", "empty", "read-error", "rollback", "commit"} {
		t.Run(name, func(t *testing.T) {
			stage := makeStage(t, pool)
			// Insert out of order so physical order cannot stand in for created_at.
			second := insert(t, pool, stage, 2)
			first := insert(t, pool, stage, 1)
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if name == "read-error" {
				if err := tx.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := artifact.ListForStageTx(ctx, tx, stage); !errors.Is(err, pgx.ErrTxClosed) {
					t.Fatalf("closed artifact read = %v, want ErrTxClosed", err)
				}
				return
			}
			if name == "empty" {
				got, err := artifact.ListForStageTx(ctx, tx, uuid.New())
				if err != nil || got == nil || len(got) != 0 {
					t.Fatalf("empty stage = %v, %v", got, err)
				}
				return
			}
			tail := insert(t, tx, stage, 3)
			got, err := artifact.ListForStageTx(ctx, tx, stage)
			if err != nil {
				t.Fatal(err)
			}
			check(t, stage, got, first, second, tail)
			outside, err := repo.ListForStage(ctx, stage)
			if err != nil {
				t.Fatal(err)
			}
			check(t, stage, outside, first, second)
			want := []uuid.UUID{first, second}
			if name == "commit" {
				err = tx.Commit(ctx)
				want = append(want, tail)
			} else {
				err = tx.Rollback(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			after, err := repo.ListForStage(ctx, stage)
			if err != nil {
				t.Fatal(err)
			}
			check(t, stage, after, want...)
		})
	}
}
