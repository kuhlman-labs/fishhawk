package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/planreview"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// Nil lists mean the source was unavailable. A successful empty read must
// survive encoding, including the verdict list on a round still in flight.
type gateReviewHistory struct {
	RoundsStatus       string              `json:"rounds_status"`
	VerdictsStatus     string              `json:"verdicts_status"`
	CommitsStatus      string              `json:"commits_status"`
	ChildrenStatus     string              `json:"children_status"`
	UnavailableSources []string            `json:"unavailable_sources"`
	Rounds             []gateReviewRound   `json:"rounds,omitzero"`
	UnmatchedVerdicts  []gateReviewVerdict `json:"unmatched_verdicts,omitzero"`
	PostReviewCommits  []gateReviewCommit  `json:"post_review_commits,omitzero"`
	HasChildren        *bool               `json:"has_children,omitempty"`
}

type gateReviewRound struct {
	Sequence     int64               `json:"sequence"`
	StageID      *uuid.UUID          `json:"stage_id,omitempty"`
	RoundOrigin  string              `json:"round_origin,omitempty"`
	RerunOf      int64               `json:"rerun_of,omitempty"`
	RedispatchOf int64               `json:"redispatch_of,omitempty"`
	ReviewedHead gateReviewedHead    `json:"reviewed_head"`
	FixupOnly    bool                `json:"fixup_only"`
	Verdicts     []gateReviewVerdict `json:"verdicts,omitzero"`
}

type gateReviewedHead struct {
	Status              string   `json:"status"`
	UnknownReason       string   `json:"unknown_reason,omitempty"`
	Kind                string   `json:"kind,omitempty"`
	Origin              string   `json:"origin,omitempty"`
	SHA                 string   `json:"sha,omitempty"`
	TreeSHA             string   `json:"tree_sha,omitempty"`
	ChangeID            string   `json:"change_id,omitempty"`
	BaseSHA             string   `json:"base_sha,omitempty"`
	DiffMode            string   `json:"diff_mode,omitempty"`
	PatchRendered       *bool    `json:"patch_rendered,omitempty"`
	Truncated           *bool    `json:"truncated,omitempty"`
	InventoryBestEffort *bool    `json:"inventory_best_effort,omitempty"`
	ChangedFileCount    *int     `json:"changed_file_count,omitempty"`
	FullFileCount       *int     `json:"full_file_count,omitempty"`
	PartialFiles        []string `json:"partial_files,omitzero"`
	OmittedFiles        []string `json:"omitted_files,omitzero"`
}

type gateReviewVerdict struct {
	Sequence            int64      `json:"sequence"`
	StageID             *uuid.UUID `json:"stage_id,omitempty"`
	ReviewRoundSequence int64      `json:"review_round_sequence,omitempty"`
	ReviewerKind        string     `json:"reviewer_kind,omitempty"`
	ReviewerModel       string     `json:"reviewer_model,omitempty"`
	Persona             string     `json:"persona,omitempty"`
	Authority           string     `json:"authority,omitempty"`
	Verdict             string     `json:"verdict,omitempty"`
	Origin              string     `json:"origin,omitempty"`
	HeadSHA             string     `json:"head_sha,omitempty"`
	Reason              string     `json:"reason,omitempty"`
}

type gateReviewCommit struct {
	SHA                string             `json:"sha"`
	Kind               string             `json:"kind"`
	InitialPublication bool               `json:"initial_publication"`
	Records            []gateCommitRecord `json:"records"`
}

type gateCommitRecord struct {
	Category string `json:"category"`
	Sequence int64  `json:"sequence"`
}

func (s *Server) gateReviewHistoryFor(ctx context.Context, runID uuid.UUID, shared map[string][]*audit.Entry) *gateReviewHistory {
	h := &gateReviewHistory{
		RoundsStatus: "ok", VerdictsStatus: "ok", CommitsStatus: "ok", ChildrenStatus: "ok",
		UnavailableSources: []string{},
	}
	warn := func(category string, err error) {
		s.cfg.Logger.Warn("gate-view: review history source unavailable",
			"run_id", runID.String(), "category", category, "error", err.Error())
	}
	read := func(category string) ([]*audit.Entry, bool) {
		if s.cfg.AuditRepo == nil {
			warn(category, errors.New("audit repository unavailable"))
			return nil, false
		}
		if category == "implement_reviewed" || category == CategoryFixupPushed {
			// loadGateViewHistory already logged any read error.
			rows, ok := shared[category]
			return rows, ok
		}
		rows, err := s.cfg.AuditRepo.ListForRunByCategory(ctx, runID, category)
		if err != nil {
			warn(category, err)
		}
		return rows, err == nil
	}
	starts, ok := read("implement_review_started")
	if ok {
		var err error
		h.Rounds, err = reviewRounds(starts)
		if err != nil {
			warn("implement_review_started", err)
		}
	}
	if h.Rounds == nil {
		h.RoundsStatus, h.CommitsStatus = "unavailable", "unavailable"
		h.UnavailableSources = append(h.UnavailableSources, "implement_review_started")
	}

	markVerdictsUnavailable := func() {
		h.VerdictsStatus = "unavailable"
		h.UnavailableSources = append(h.UnavailableSources, "implement_reviewed")
	}
	verdicts, verdictsOK := read("implement_reviewed")
	if !verdictsOK {
		markVerdictsUnavailable()
	} else if err := h.joinVerdicts(verdicts); err != nil {
		warn("implement_reviewed", err)
		markVerdictsUnavailable()
	}

	var commits []reviewCommitEvent
	sources := slices.Concat(gateViewCurrentHeadSources, []struct{ category, field string }{
		{CategoryMergeQueueAdvanced, "new_head_sha"}, {CategoryBranchReset, "reset_to_sha"},
	})
	for _, src := range sources {
		rows, ok := read(src.category)
		if ok {
			var err error
			commits, err = appendCommitEvents(commits, rows, src.field)
			if err != nil {
				warn(src.category, err)
				ok = false
			}
		}
		if !ok {
			h.CommitsStatus = "unavailable"
			h.UnavailableSources = append(h.UnavailableSources, src.category)
		}
	}
	if h.CommitsStatus == "ok" {
		var cutoff int64
		for _, round := range h.Rounds {
			// Repeats read an older source, even if a newer commit now exists.
			if round.RerunOf == 0 && round.RedispatchOf == 0 {
				cutoff = round.Sequence
			}
		}
		h.PostReviewCommits = groupReviewCommits(commits, cutoff)
	}

	children, err := s.cfg.RunRepo.ListRuns(ctx, run.ListRunsFilter{DecomposedFrom: &runID, Limit: 1})
	if err != nil {
		warn("decomposed_children", err)
		h.ChildrenStatus = "unavailable"
		h.UnavailableSources = append(h.UnavailableSources, "decomposed_children")
	} else {
		h.HasChildren = new(len(children) > 0)
	}
	return h
}

func reviewRounds(entries []*audit.Entry) ([]gateReviewRound, error) {
	rounds := make([]gateReviewRound, 0, len(entries))
	for _, e := range entries {
		var started planreview.ReviewStartedPayload
		if err := json.Unmarshal(e.Payload, &started); err != nil {
			return nil, err
		}
		fields, err := reviewObject(e.Payload)
		if err != nil {
			return nil, err
		}
		if _, err := commitField(fields, "head_sha"); err != nil {
			return nil, err
		}
		head := gateReviewedHead{Status: planreview.ReviewedHeadUnknown, UnknownReason: "not_recorded"}
		// The outer head_sha is a deduplication key and can differ from the WIP head.
		if r := started.ReviewedHead; r != nil {
			if r.Status != planreview.ReviewedHeadRecorded && r.Status != planreview.ReviewedHeadUnknown {
				return nil, errors.New("invalid reviewed_head status")
			}
			nested, _ := fields["reviewed_head"].(map[string]any)
			if r.SHA, err = commitField(nested, "sha"); err != nil {
				return nil, err
			}
			if r.TreeSHA, err = commitField(nested, "tree_sha"); err != nil {
				return nil, err
			}
			if r.BaseSHA, err = commitField(nested, "base_sha"); err != nil {
				return nil, err
			}
			head = gateReviewedHead{
				Status: r.Status, UnknownReason: r.UnknownReason, Kind: r.Kind, Origin: r.Origin,
				SHA: r.SHA, TreeSHA: r.TreeSHA, ChangeID: r.ChangeID, BaseSHA: r.BaseSHA, DiffMode: r.DiffMode,
				PatchRendered: &r.PatchRendered, Truncated: &r.Truncated, InventoryBestEffort: &r.InventoryBestEffort,
				ChangedFileCount: &r.ChangedFileCount, FullFileCount: new(len(r.Files)),
				PartialFiles: nonNilSlice(r.PartialFiles), OmittedFiles: nonNilSlice(r.OmittedFiles),
			}
		}
		rounds = append(rounds, gateReviewRound{
			StageID: e.StageID, Sequence: e.Sequence, RoundOrigin: started.RoundOrigin,
			RerunOf: started.RerunOf, RedispatchOf: started.RedispatchOf, ReviewedHead: head,
			FixupOnly: started.RoundOrigin == reviewRoundOriginFixupPush || head.Origin == reviewRoundOriginFixupPush || head.DiffMode == planreview.ReviewedHeadDiffDelta,
		})
	}
	slices.SortFunc(rounds, func(a, b gateReviewRound) int { return cmp.Compare(a.Sequence, b.Sequence) })
	return rounds, nil
}

// Decode the whole source before attaching any verdicts. A damaged row
// invalidates both the nested and the unmatched lists.
func (h *gateReviewHistory) joinVerdicts(entries []*audit.Entry) error {
	verdicts := make([]gateReviewVerdict, 0, len(entries))
	for _, e := range entries {
		var p planreview.ImplementReviewedPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return err
		}
		fields, err := reviewObject(e.Payload)
		if err != nil {
			return err
		}
		sha, err := commitField(fields, "head_sha")
		if err != nil {
			return err
		}
		verdicts = append(verdicts, gateReviewVerdict{
			Sequence: e.Sequence, StageID: e.StageID, ReviewRoundSequence: p.ReviewRoundSequence,
			ReviewerKind: p.ReviewerKind, ReviewerModel: p.ReviewerModel, Persona: p.Persona,
			Authority: string(p.Authority), Verdict: string(p.Verdict), Origin: p.Origin, HeadSHA: sha,
		})
	}
	bySequence := make(map[int64]*gateReviewRound, len(h.Rounds))
	for i := range h.Rounds {
		r := &h.Rounds[i]
		r.Verdicts = []gateReviewVerdict{}
		bySequence[r.Sequence] = r
	}
	h.UnmatchedVerdicts = []gateReviewVerdict{}
	for _, verdict := range verdicts {
		round := bySequence[verdict.ReviewRoundSequence]
		switch {
		case h.Rounds == nil:
			verdict.Reason = "rounds_unavailable"
		case verdict.ReviewRoundSequence <= 0:
			verdict.Reason = "missing_round_sequence"
		case round == nil:
			verdict.Reason = "round_not_found"
		case round.StageID == nil || verdict.StageID == nil:
			verdict.Reason = "missing_stage"
		case !strictSameStage(round.StageID, verdict.StageID):
			verdict.Reason = "stage_mismatch"
		default:
			round.Verdicts = append(round.Verdicts, verdict)
			continue
		}
		h.UnmatchedVerdicts = append(h.UnmatchedVerdicts, verdict)
	}
	return nil
}

// One merge record may describe both the merge and a different observed tip.
// Only the merge contributes base_merge to the run-wide classification.
type reviewCommitEvent struct {
	gateCommitRecord
	sha  string
	kind string
}

func appendCommitEvents(events []reviewCommitEvent, rows []*audit.Entry, field string) ([]reviewCommitEvent, error) {
	for _, e := range rows {
		p, err := reviewObject(e.Payload)
		if err != nil {
			return nil, err
		}
		sha, err := commitField(p, field)
		if err != nil {
			return nil, err
		}
		record := gateCommitRecord{Category: e.Category, Sequence: e.Sequence}
		kind := "other"
		switch e.Category {
		case CategoryBranchRebased, CategoryMergeQueueAdvanced:
			merge, err := commitField(p, "merge_commit_sha")
			if err != nil {
				return nil, err
			}
			if e.Category == CategoryBranchRebased && p["already_up_to_date"] == true {
				continue
			}
			kind = "base_merge"
			if merge != "" && sha != "" && merge != sha {
				events = append(events, reviewCommitEvent{record, merge, kind})
				kind = "other"
			} else if merge != "" {
				sha = merge
			}
		case CategoryFixupPushed:
			kind = "fixup"
		case "pull_request_opened":
			kind = "pr_opened"
		}
		if sha != "" {
			events = append(events, reviewCommitEvent{record, sha, kind})
		}
	}
	return events, nil
}

// A string field on a typed payload cannot distinguish null from a missing key.
func reviewObject(payload []byte) (map[string]any, error) {
	var fields map[string]any
	if err := json.Unmarshal(payload, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, errors.New("expected an audit object")
	}
	return fields, nil
}

// Absent and empty fields are commitless. An explicit null or other
// non-string value is damaged evidence.
func commitField(p map[string]any, field string) (string, error) {
	v, exists := p[field]
	sha, ok := v.(string)
	if exists && !ok {
		return "", fmt.Errorf("%s must be a string", field)
	}
	return sha, nil
}

func groupReviewCommits(events []reviewCommitEvent, cutoff int64) []gateReviewCommit {
	slices.SortStableFunc(events, func(a, b reviewCommitEvent) int { return cmp.Compare(a.Sequence, b.Sequence) })
	priority := map[string]int{"other": 1, "pr_opened": 2, "fixup": 3, "base_merge": 4}
	kinds := map[string]string{}
	var firstPublication int64
	for _, e := range events {
		if priority[e.kind] > priority[kinds[e.sha]] {
			kinds[e.sha] = e.kind
		}
		if firstPublication == 0 && (e.Category == "pull_request_opened" || e.Category == "child_pushed") {
			firstPublication = e.Sequence
		}
	}

	commits := []gateReviewCommit{}
	index := map[string]int{}
	for _, record := range events {
		if record.Sequence > cutoff {
			if record.Category == CategoryBranchReset {
				commits = append(commits, gateReviewCommit{SHA: record.sha, Kind: "other", Records: []gateCommitRecord{record.gateCommitRecord}})
				continue
			}
			i, seen := index[record.sha]
			if !seen {
				i = len(commits)
				index[record.sha] = i
				commits = append(commits, gateReviewCommit{SHA: record.sha, Kind: kinds[record.sha]})
			}
			c := &commits[i]
			c.InitialPublication = c.InitialPublication || record.Sequence == firstPublication
			c.Records = append(c.Records, record.gateCommitRecord)
		}
	}
	return commits
}
