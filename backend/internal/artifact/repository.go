package artifact

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
)

// ErrNotFound signals a missing artifact. The Postgres adapter
// translates pgx.ErrNoRows into this so callers don't depend on
// the database driver's error type.
var ErrNotFound = errors.New("artifact not found")

// CreateParams collects the inputs needed to insert an artifact.
// ContentHash is computed by the caller (typically sha256 over the
// canonical bytes of Content) so the same value can be used for
// dedup lookups via GetByHash.
type CreateParams struct {
	StageID       uuid.UUID
	Kind          Kind
	SchemaVersion *string
	Content       json.RawMessage
	ContentHash   string

	// RefuseStageStates, when set, makes Create lock the stage row and insert
	// only while the stage is in none of these states; otherwise it inserts
	// nothing and returns a *StageSettledError. The lock is the one every
	// stage transition takes, so an insert cannot slip in behind a transition.
	RefuseStageStates []string

	// Execution is the attempt a plan belongs to. When set, Create locks the
	// stage row and, if that attempt already stored this content, inserts nothing
	// and returns a *DuplicateError: two simultaneous uploads get one plan.
	Execution *int
}

// DuplicateError is Create's answer when the attempt named by
// CreateParams.Execution already stored the same content.
type DuplicateError struct{ Existing *Artifact }

func (e *DuplicateError) Error() string {
	return "artifact: this attempt already stored the content as " + e.Existing.ID.String()
}

// StageSettledError is Create's refusal under CreateParams.RefuseStageStates.
type StageSettledError struct{ State string }

func (e *StageSettledError) Error() string {
	return "artifact: stage no longer accepts this artifact (state " + e.State + ")"
}

// A context pinned to an attempt of the stage (package stagepin) makes Create
// refuse with a stagepin.SupersededError once the stage is in another attempt.

// Repository persists artifacts and resolves them by id, by stage,
// or by content hash within a stage.
type Repository interface {
	Create(ctx context.Context, p CreateParams) (*Artifact, error)
	Get(ctx context.Context, id uuid.UUID) (*Artifact, error)
	ListForStage(ctx context.Context, stageID uuid.UUID) ([]*Artifact, error)

	// GetByHash returns an existing artifact in the given stage that
	// has the given content hash, or ErrNotFound. Used to dedup the
	// re-upload case during retry, where an idempotent runner ships
	// identical plan bytes a second time. Not for plans: an earlier attempt's
	// plan with the same bytes is another plan. Compare Artifact.Execution.
	GetByHash(ctx context.Context, stageID uuid.UUID, contentHash string) (*Artifact, error)
}
