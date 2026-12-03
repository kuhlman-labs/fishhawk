package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
)

// recordingRetirer is a MergeEvidenceRetirer that records every call.
type recordingRetirer struct {
	mu    sync.Mutex
	calls []uuid.UUID
}

func (r *recordingRetirer) OnMergeEvidence(_ context.Context, runID uuid.UUID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, runID)
}

func (r *recordingRetirer) snapshot() []uuid.UUID {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]uuid.UUID(nil), r.calls...)
}

// mergeEvidenceAudit records AppendChained categories; fail makes every
// append return an error.
type mergeEvidenceAudit struct {
	audit.BaseFake
	fail bool

	mu         sync.Mutex
	categories []string
}

func (a *mergeEvidenceAudit) AppendChained(_ context.Context, p audit.ChainAppendParams) (*audit.Entry, error) {
	if a.fail {
		return nil, errors.New("append boom")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.categories = append(a.categories, p.Category)
	return &audit.Entry{ID: uuid.New(), RunID: &p.RunID, Category: p.Category}, nil
}

// TestMergeEvidenceAppend_NotifiesCaptainRequestRetirer (#5935): each of the
// three merge-evidence append sites notifies Config.CaptainRequestRetirer
// exactly once with the run after a SUCCESSFUL append, never after a failed
// one, and a nil retirer is a no-op.
// COUNTERFACTUAL: delete the notify at one site -> its success sub-test RED;
// move it before the append-error check -> its append_fails sub-test RED.
func TestMergeEvidenceAppend_NotifiesCaptainRequestRetirer(t *testing.T) {
	sites := []struct {
		name     string
		category string
		call     func(s *Server, ctx context.Context, runID uuid.UUID)
	}{
		{"writePRMergedAudit", CategoryPRMerged, func(s *Server, ctx context.Context, runID uuid.UUID) {
			s.writePRMergedAudit(ctx, runID, nil, reviewMergeMeta{prURL: "https://example.test/pr/1", actorLogin: "octocat", actorKind: audit.ActorUser})
		}},
		{"writePostMergeObservedAudit", CategoryPostMergeObserved, func(s *Server, ctx context.Context, runID uuid.UUID) {
			s.writePostMergeObservedAudit(ctx, runID, nil, reviewMergeMeta{prURL: "https://example.test/pr/1"})
		}},
		{"appendMergeObservation", CategoryMergeObservationRecorded, func(s *Server, ctx context.Context, runID uuid.UUID) {
			_ = s.appendMergeObservation(ctx, runID, "github:octocat", mergeObservation{
				PullRequestURL: "https://example.test/pr/1", PullRequestNumber: 1, observedAtTime: time.Now().UTC(),
			})
		}},
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()

	for _, site := range sites {
		t.Run(site.name+"/success", func(t *testing.T) {
			rec, auditRepo := &recordingRetirer{}, &mergeEvidenceAudit{}
			s := &Server{cfg: Config{AuditRepo: auditRepo, Logger: logger, CaptainRequestRetirer: rec}}
			runID := uuid.New()
			site.call(s, ctx, runID)
			if len(auditRepo.categories) != 1 || auditRepo.categories[0] != site.category {
				t.Fatalf("appended categories = %v, want [%s]", auditRepo.categories, site.category)
			}
			if got := rec.snapshot(); len(got) != 1 || got[0] != runID {
				t.Fatalf("OnMergeEvidence calls = %v, want exactly [%s]", got, runID)
			}
		})
		t.Run(site.name+"/append_fails", func(t *testing.T) {
			rec := &recordingRetirer{}
			s := &Server{cfg: Config{AuditRepo: &mergeEvidenceAudit{fail: true}, Logger: logger, CaptainRequestRetirer: rec}}
			site.call(s, ctx, uuid.New())
			if got := rec.snapshot(); len(got) != 0 {
				t.Fatalf("OnMergeEvidence calls after a failed append = %v, want none", got)
			}
		})
		t.Run(site.name+"/nil_retirer", func(t *testing.T) {
			auditRepo := &mergeEvidenceAudit{}
			s := &Server{cfg: Config{AuditRepo: auditRepo, Logger: logger}}
			site.call(s, ctx, uuid.New()) // must not panic
			if len(auditRepo.categories) != 1 {
				t.Fatalf("appended categories = %v, want one %s entry", auditRepo.categories, site.category)
			}
		})
	}
}
