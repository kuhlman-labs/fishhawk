package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
)

// #4190: the verify-head pin.

// verifyRunAt is a verify_run event carrying head (and a derived tree id), the
// shape runVerifyCommittedTree emits.
func verifyRunAt(head string) agent.Event {
	tree := ""
	if head != "" {
		tree = "tree-of-" + head
	}
	return verifyRunEvent("scripts/test verify", head, tree, 1, "FAIL", "failed")
}

// TestLastVerifyRunHead: the LAST verify_run with a non-empty head wins, an
// empty-head run never blanks out an earlier real one, and other event kinds
// are ignored.
func TestLastVerifyRunHead(t *testing.T) {
	other := agent.Event{Kind: "verify_summary", Payload: agent.MakePayload(map[string]any{"head_sha": "not-a-verify-run"})}
	cases := []struct {
		name     string
		events   []agent.Event
		wantHead string
	}{
		{name: "last_wins", events: []agent.Event{verifyRunAt("A"), verifyRunAt(""), verifyRunAt("B")}, wantHead: "B"},
		{name: "empty_head_skipped", events: []agent.Event{verifyRunAt("A"), verifyRunAt("")}, wantHead: "A"},
		{name: "other_kinds_ignored", events: []agent.Event{verifyRunAt("A"), other}, wantHead: "A"},
		{name: "undecodable_payload_skipped", events: []agent.Event{verifyRunAt("A"), {Kind: "verify_run", Payload: []byte("{")}}, wantHead: "A"},
		{name: "none", events: nil, wantHead: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			head, tree := lastVerifyRunHead(tc.events)
			if head != tc.wantHead {
				t.Fatalf("head = %q, want %q", head, tc.wantHead)
			}
			wantTree := ""
			if tc.wantHead != "" {
				wantTree = "tree-of-" + tc.wantHead
			}
			if tree != wantTree {
				t.Errorf("tree = %q, want %q", tree, wantTree)
			}
		})
	}
}

// TestPinVerifyHead_PinsHeadAndBase: the -verify ref is created at the last
// verify_run head, resolves from the repository AND from a second linked
// worktree (refs/fishhawk/* is shared, git-worktree(1) "REFS"), and the base is
// the head's parent.
func TestPinVerifyHead_PinsHeadAndBase(t *testing.T) {
	repo, _, _, headSHA, treeSHA := pushResumeRepo(t)
	cfg := checkpointResumeCfg(repo)
	var logSink strings.Builder
	pin, ok := pinVerifyHead(context.Background(), cfg, repo, []agent.Event{verifyRunAt("ignored-earlier"), verifyRunEvent("v", headSHA, treeSHA, 1, "FAIL", "failed")}, &logSink)
	if !ok {
		t.Fatalf("pin not ok:\n%s", logSink.String())
	}
	ref := checkpointVerifyRef(cfg.runID, cfg.stageID)
	if pin.ref != ref || pin.headSHA != headSHA || pin.treeSHA != treeSHA {
		t.Errorf("pin = %+v, want ref %s head %s tree %s", pin, ref, headSHA, treeSHA)
	}
	if want := cprGit(t, repo, "rev-parse", headSHA+"^"); pin.baseSHA != want {
		t.Errorf("base = %q, want head^ %q", pin.baseSHA, want)
	}
	if got, ok := refTarget(repo, ref); !ok || got != headSHA {
		t.Fatalf("ref %s = %q (exists %v), want %s", ref, got, ok, headSHA)
	}
	wt := filepath.Join(t.TempDir(), "linked")
	cprGit(t, repo, "worktree", "add", "--detach", wt, "main")
	if got, ok := refTarget(wt, ref); !ok || got != headSHA {
		t.Errorf("ref %s from a linked worktree = %q (exists %v), want %s", ref, got, ok, headSHA)
	}
	if !strings.Contains(logSink.String(), `"event":"verify_head_pinned"`) {
		t.Errorf("missing verify_head_pinned:\n%s", logSink.String())
	}
	if !strings.HasSuffix(ref, "/"+cfg.stageID+checkpointVerifySuffix) {
		t.Errorf("ref %q must be the checkpoint ref with the -verify suffix", ref)
	}
}

// TestPinVerifyHead_FailOpen: every refusal returns ok=false with nothing
// pinned and a named log line — never a panic or an error the caller must
// handle.
func TestPinVerifyHead_FailOpen(t *testing.T) {
	ctx := context.Background()
	t.Run("no_verify_run_head", func(t *testing.T) {
		repo, _, _, _, _ := pushResumeRepo(t)
		cfg := checkpointResumeCfg(repo)
		var logSink strings.Builder
		if _, ok := pinVerifyHead(ctx, cfg, repo, []agent.Event{verifyRunAt("")}, &logSink); ok {
			t.Fatal("an empty head must not pin")
		}
		if _, exists := refTarget(repo, checkpointVerifyRef(cfg.runID, cfg.stageID)); exists {
			t.Error("nothing may be pinned without a head")
		}
		if !strings.Contains(logSink.String(), `"event":"verify_head_pin_skipped"`) {
			t.Errorf("missing verify_head_pin_skipped:\n%s", logSink.String())
		}
	})
	t.Run("invalid_refname", func(t *testing.T) {
		repo, _, _, headSHA, treeSHA := pushResumeRepo(t)
		cfg := checkpointResumeCfg(repo)
		// git check-ref-format refuses ".." in a refname BY CONSTRUCTION.
		cfg.runID = "bad..run"
		var logSink strings.Builder
		if _, ok := pinVerifyHead(ctx, cfg, repo, []agent.Event{verifyRunEvent("v", headSHA, treeSHA, 1, "x", "failed")}, &logSink); ok {
			t.Fatal("git must refuse a '..' refname")
		}
		if !strings.Contains(logSink.String(), `"event":"verify_head_pin_failed"`) {
			t.Errorf("missing verify_head_pin_failed:\n%s", logSink.String())
		}
	})
	t.Run("parentless_head", func(t *testing.T) {
		repo, _, _, _, treeSHA := pushResumeRepo(t)
		cfg := checkpointResumeCfg(repo)
		root := cprGit(t, repo, "commit-tree", treeSHA, "-m", "a root commit has no parent")
		var logSink strings.Builder
		if _, ok := pinVerifyHead(ctx, cfg, repo, []agent.Event{verifyRunEvent("v", root, treeSHA, 1, "x", "failed")}, &logSink); ok {
			t.Fatal("a head with no parent must not pin (no base to record)")
		}
		if _, exists := refTarget(repo, checkpointVerifyRef(cfg.runID, cfg.stageID)); exists {
			t.Error("the base is resolved BEFORE the pin: nothing may be pinned")
		}
		if !strings.Contains(logSink.String(), `"event":"verify_head_pin_failed"`) {
			t.Errorf("missing verify_head_pin_failed:\n%s", logSink.String())
		}
	})
}

// TestVerifyHeadFailureSuffix names the sha and the ref, and renders nothing
// when either is absent so an unpinned reason is byte-identical.
func TestVerifyHeadFailureSuffix(t *testing.T) {
	ref := checkpointVerifyRef("r", "s")
	if ref != "refs/fishhawk/checkpoints/r/s-verify" {
		t.Errorf("verify ref = %q", ref)
	}
	got := verifyHeadFailureSuffix("abc123", ref)
	if got != "; verified head abc123 pinned at refs/fishhawk/checkpoints/r/s-verify" {
		t.Errorf("suffix = %q", got)
	}
	if verifyHeadFailureSuffix("", ref) != "" || verifyHeadFailureSuffix("abc123", "") != "" {
		t.Error("an absent sha or ref must render nothing")
	}
}

// TestReleaseVerifyHeadRef releases ONLY the -verify pin.
func TestReleaseVerifyHeadRef(t *testing.T) {
	repo, _, _, headSHA, _ := pushResumeRepo(t)
	cfg := checkpointResumeCfg(repo)
	pinBothCheckpointRefs(t, repo, cfg, headSHA)
	verifyRef := checkpointVerifyRef(cfg.runID, cfg.stageID)
	cprGit(t, repo, "update-ref", verifyRef, headSHA)
	var logSink strings.Builder
	releaseVerifyHeadRef(context.Background(), repo, cfg.runID, cfg.stageID, &logSink)
	if _, ok := refTarget(repo, verifyRef); ok {
		t.Errorf("%s survived its release", verifyRef)
	}
	for _, ref := range []string{checkpointRef(cfg.runID, cfg.stageID), checkpointStashRef(cfg.runID, cfg.stageID)} {
		if _, ok := refTarget(repo, ref); !ok {
			t.Errorf("%s must survive a verify-head-only release", ref)
		}
	}
	if !strings.Contains(logSink.String(), `"event":"checkpoint_refs_released"`) {
		t.Errorf("missing checkpoint_refs_released:\n%s", logSink.String())
	}
}

// Compare committed trees independently of any reverify veto.
func TestVerifyHeadNotAgentPass(t *testing.T) {
	repo, runGit := compileGateRepo(t)
	mustWrite(t, filepath.Join(repo, "a.go"), "package a\n")
	runGit("add", "-A")
	runGit("commit", "-m", "agent pass", "--no-verify")
	agentPass := cprGit(t, repo, "rev-parse", "HEAD")
	sameTree := cprGit(t, repo, "commit-tree", agentPass+"^{tree}", "-m", "no-op re-commit")
	mustWrite(t, filepath.Join(repo, "a.go"), "package a\n\n// fix edit\n")
	runGit("commit", "-am", "fix iteration", "--no-verify")
	changed := cprGit(t, repo, "rev-parse", "HEAD")
	if sameTree == agentPass {
		t.Fatal("fixture: the no-op re-commit must be a DISTINCT commit")
	}
	const missing1, missing2 = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"

	cases := []struct {
		name   string
		events []agent.Event
		want   string
	}{
		{"single_head", []agent.Event{verifyRunAt(agentPass)}, ""},
		{"no_heads", nil, ""},
		{"distinct_commit_same_tree", []agent.Event{verifyRunAt(agentPass), verifyRunAt(sameTree)}, ""},
		{"tree_changed", []agent.Event{verifyRunAt(agentPass), verifyRunAt(changed)}, "tree_changed_after_agent_pass"},
		{"unresolvable_fails_closed", []agent.Event{verifyRunAt(missing1), verifyRunAt(missing2)}, "verify_tree_unresolvable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := verifyHeadNotAgentPass(context.Background(), repo, tc.events); got != tc.want {
				t.Fatalf("verifyHeadNotAgentPass = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestPinFailedVerifyHead keeps HEAD at base, with sibling WIP commits like
// the fix loop's soft resets. Only Git can distinguish the two trees here.
func TestPinFailedVerifyHead(t *testing.T) {
	repo := gateFailRepo(t)
	base := gitHead(t, repo)
	commit := func(msg string) string {
		cprGit(t, repo, "add", "pkg/a/a.go")
		tree := cprGit(t, repo, "write-tree")
		return cprGit(t, repo, "commit-tree", tree, "-p", base, "-m", msg)
	}
	first, same := commit("agent"), commit("no-op")
	mustWrite(t, filepath.Join(repo, "pkg/a/a.go"), fixedSource)
	changed := commit("fix")
	runAt := func(head string) agent.Event {
		return verifyRunEvent("v", head, "identical-hint", 1, "FAIL", "failed")
	}
	for _, tc := range []struct {
		name                      string
		last                      string
		folded, plumbing, expired bool
		skip                      string
		fail                      string
	}{
		{name: "changed", last: changed},
		{name: "replace_existing", last: changed},
		{name: "same_tree", last: same},
		{name: "changed_folded", last: changed, folded: true},
		{name: "changed_plumbing_after_red", last: changed, plumbing: true},
		{name: "changed_wait_expired", last: changed, expired: true},
		{name: "combined", last: changed, folded: true, plumbing: true, expired: true},
		{name: "folded", last: same, folded: true, skip: "scope_amendment_folded"},
		{name: "plumbing_after_red", last: same, plumbing: true, skip: "plumbing_failure_after_red_verify"},
		{name: "wait_expired", last: same, expired: true, skip: "amendment_wait_expired_after_red_verify"},
		{name: "unresolvable", last: changed, skip: "verify_tree_unresolvable"},
		{name: "no_head", skip: "no_verify_run_head"},
		{name: "parentless", last: base, fail: "resolve parent"},
		{name: "write_failure", last: changed, fail: "injected write failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config{runID: verifyFixRunID, stageID: tc.name}
			ref := "refs/fishhawk/checkpoints/" + cfg.runID + "/" + cfg.stageID + "-verify"
			events := []agent.Event{runAt(first), runAt(tc.last), runAt("")}
			switch tc.name {
			case "replace_existing":
				cprGit(t, repo, "update-ref", ref, first)
			case "unresolvable":
				events[0] = runAt(strings.Repeat("1", 40))
			case "no_head":
				events = []agent.Event{runAt("")}
			case "write_failure":
				orig := checkpointGitRun
				checkpointGitRun = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
					if len(args) > 0 && args[0] == "update-ref" {
						return nil, errors.New("injected write failure")
					}
					return orig(ctx, dir, args...)
				}
				t.Cleanup(func() { checkpointGitRun = orig })
			}
			if tc.plumbing {
				events = append(events, agent.Event{Kind: "verify_summary", Payload: agent.MakePayload(map[string]any{"outcome": "skipped"})})
			}
			var log strings.Builder
			clause, candidate := pinFailedVerifyHead(t.Context(), cfg, repo, events, tc.folded, tc.expired, &log)
			target, exists := refTarget(repo, ref)
			switch {
			case tc.skip != "" || tc.fail != "":
				if exists || clause != "" || candidate != nil {
					t.Errorf("unexpected ref=%q clause=%q candidate=%+v", target, clause, candidate)
				}
				if tc.skip != "" && (!strings.Contains(log.String(), `"event":"verify_head_pin_skipped"`) || !strings.Contains(log.String(), `"reason":"`+tc.skip+`"`)) {
					t.Errorf("want skip %s, got %s", tc.skip, log.String())
				}
				if tc.fail != "" && (!strings.Contains(log.String(), `"event":"verify_head_pin_failed"`) || !strings.Contains(log.String(), tc.fail)) {
					t.Errorf("want pin failure %s, got %s", tc.fail, log.String())
				}
			case tc.last == same:
				if target != same || clause != "; verified head "+same+" pinned at "+ref || candidate == nil ||
					candidate.headSHA != same || candidate.baseSHA != base || candidate.ref != ref {
					t.Errorf("same-tree reverify: ref=%q clause=%q candidate=%+v", target, clause, candidate)
				}
			default:
				if target != changed || clause != "; inspection-only verify head "+changed+" pinned at "+ref || candidate != nil {
					t.Errorf("want inspection only at %s, got ref=%q clause=%q candidate=%+v. Check runner/README.md, runner/cmd/fishhawk-runner/README.md and backend/internal/server/docs/dispatch.md", changed, target, clause, candidate)
				}
				if tc.name == "replace_existing" {
					cprGit(t, repo, "show", ref)
					cprGit(t, repo, "show", first)
				}
			}
		})
	}
}
