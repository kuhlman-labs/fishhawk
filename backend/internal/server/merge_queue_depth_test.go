package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/mergequeue"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
)

// The cross-layer TestTrainDepth_* tests drive a REAL githubclient.Client
// against an httptest fake GitHub, so the path HTTP → githubclient decode →
// resolver cache → mergequeue.ResolveDepth is exercised end to end.

// depthSpecBase is a minimal valid workflow-v2 document (spec's mqBaseDoc
// shape); tests append a top-level merge_queue / merge_method to it.
const depthSpecBase = `version: "2"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor:
          agent: claude-code
        produces:
          - artifact: plan
            schema: standard_v1
      - id: implement
        type: implement
        executor:
          agent: claude-code
        produces:
          - artifact: pull_request
`

const (
	depthSpec3       = depthSpecBase + "merge_queue:\n  depth: 3\n"
	depthSpec3Rebase = depthSpec3 + "merge_method: rebase\n"
)

var depthBase = mergequeue.Base{AccountID: "", Repo: "o/r", BaseRef: "main"}

// depthFakeGitHub serves classic protection, the branch-rules listing and the
// GraphQL merge-queue read with a configurable status and body per endpoint
// and a request counter per endpoint. Its defaults are an unprotected base:
// classic 404, rules [], a null mergeQueue.
type depthFakeGitHub struct {
	mu               sync.Mutex
	protectionStatus int
	protectionBody   string
	rulesStatus      int
	rulesBody        string
	graphqlStatus    int
	graphqlBody      string
	protectionCalls  int
	rulesCalls       int
	graphqlCalls     int
	// graphqlBranches records each GraphQL request's variables.branch.
	graphqlBranches []string
	paths           []string
}

func (f *depthFakeGitHub) set(fn func(f *depthFakeGitHub)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *depthFakeGitHub) calls() (protection, rules int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.protectionCalls, f.rulesCalls
}

// graphql returns the GraphQL request count and the branch variable of each.
func (f *depthFakeGitHub) graphql() (int, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.graphqlCalls, append([]string(nil), f.graphqlBranches...)
}

// requested returns every request path served, in order.
func (f *depthFakeGitHub) requested() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...)
}

// depthTokens records every installation id a token was minted for.
type depthTokens struct {
	mu  sync.Mutex
	ids []int64
}

func (d *depthTokens) Token(_ context.Context, installationID int64) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ids = append(d.ids, installationID)
	return "ghs_depth", nil
}

func (d *depthTokens) minted() []int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]int64(nil), d.ids...)
}

func newDepthFakeGitHub(t *testing.T) (*depthFakeGitHub, *githubclient.Client, *depthTokens) {
	t.Helper()
	f := &depthFakeGitHub{
		protectionStatus: http.StatusNotFound,
		protectionBody:   `{"message":"Branch not protected"}`,
		rulesStatus:      http.StatusOK,
		rulesBody:        `[]`,
		graphqlStatus:    http.StatusOK,
		graphqlBody:      `{"data":{"repository":{"mergeQueue":null}}}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		path := r.URL.EscapedPath()
		f.paths = append(f.paths, path)
		switch {
		case strings.HasPrefix(path, "/repos/o/r/branches/") && strings.HasSuffix(path, "/protection"):
			f.protectionCalls++
			w.WriteHeader(f.protectionStatus)
			_, _ = w.Write([]byte(f.protectionBody))
		case strings.HasPrefix(path, "/repos/o/r/rules/branches/"):
			f.rulesCalls++
			w.WriteHeader(f.rulesStatus)
			_, _ = w.Write([]byte(f.rulesBody))
		case r.Method == http.MethodPost && path == "/graphql":
			f.graphqlCalls++
			var body struct {
				Variables struct {
					Branch string `json:"branch"`
				} `json:"variables"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.graphqlBranches = append(f.graphqlBranches, body.Variables.Branch)
			w.WriteHeader(f.graphqlStatus)
			_, _ = w.Write([]byte(f.graphqlBody))
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	tokens := &depthTokens{}
	return f, &githubclient.Client{BaseURL: srv.URL, WebBaseURL: testGitHubWebBaseURL, Tokens: tokens, HTTP: &http.Client{Timeout: 5 * time.Second}}, tokens
}

// depthState is a fake trainDepthStateReader with per-read counters.
type depthState struct {
	mu          sync.Mutex
	train       mergequeue.Train
	trainFound  bool
	trainErr    error
	reading     mergequeue.CapabilityReading
	readFound   bool
	readErr     error
	trainCalls  int
	readCalls   int
	lastAccount string
	lastRepo    string
}

func (d *depthState) Train(_ context.Context, base mergequeue.Base) (mergequeue.Train, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.trainCalls++
	return d.train, d.trainFound, d.trainErr
}

func (d *depthState) CapabilityOutcome(_ context.Context, accountID, repo string) (mergequeue.CapabilityReading, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.readCalls++
	d.lastAccount, d.lastRepo = accountID, repo
	return d.reading, d.readFound, d.readErr
}

type depthClock struct{ t time.Time }

func (c *depthClock) now() time.Time { return c.t }

func newDepthClock() *depthClock {
	return &depthClock{t: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)}
}

func depthRun(specDoc string) *run.Run {
	ref := "42"
	id := int64(42)
	return &run.Run{Repo: "o/r", WorkflowSpec: []byte(specDoc), InstallationRef: &ref, InstallationID: &id}
}

// depthFixture is one resolver over a fake GitHub, a fake state reader and a
// controllable clock.
type depthFixture struct {
	gh     *depthFakeGitHub
	tokens *depthTokens
	state  *depthState
	clock  *depthClock
	r      *trainDepthResolver
}

func newDepthFixture(t *testing.T) *depthFixture {
	t.Helper()
	gh, client, tokens := newDepthFakeGitHub(t)
	fx := &depthFixture{gh: gh, tokens: tokens, state: &depthState{}, clock: newDepthClock()}
	fx.r = newTrainDepthResolver(client, fx.state, fx.clock.now, nil)
	return fx
}

func (fx *depthFixture) resolve(t *testing.T, base mergequeue.Base, runRow *run.Run) mergequeue.EffectiveDepth {
	t.Helper()
	return fx.r.Resolve(context.Background(), trainDepthRequestForRun(base, runRow))
}

func assertDepth(t *testing.T, got mergequeue.EffectiveDepth, wantDepth int, wantReasons ...mergequeue.DepthReason) {
	t.Helper()
	if len(wantReasons) == 0 {
		wantReasons = nil
	}
	if got.Depth != wantDepth || !reflect.DeepEqual(got.Reasons, wantReasons) {
		t.Fatalf("effective depth = (%d, %#v), want (%d, %#v)", got.Depth, got.Reasons, wantDepth, wantReasons)
	}
}

func strictRules(strict bool) string {
	if strict {
		return `[{"type":"required_status_checks","ruleset_id":5,"parameters":{"strict_required_status_checks_policy":true}}]`
	}
	return `[{"type":"required_status_checks","ruleset_id":5,"parameters":{"strict_required_status_checks_policy":false}}]`
}

func TestTrainDepth_RulesetStrict(t *testing.T) {
	t.Run("strict true clamps", func(t *testing.T) {
		fx := newDepthFixture(t)
		fx.gh.set(func(f *depthFakeGitHub) { f.rulesBody = strictRules(true) })
		got := fx.resolve(t, depthBase, depthRun(depthSpec3))
		assertDepth(t, got, 1, mergequeue.DepthReasonBaseRequiresUpToDate)
		if !got.Inputs.RulesetStrict || got.Inputs.ClassicStrict || got.Inputs.MergeQueueRule {
			t.Errorf("inputs = %+v, want RulesetStrict only", got.Inputs)
		}
	})
	t.Run("strict false does not clamp", func(t *testing.T) {
		fx := newDepthFixture(t)
		fx.gh.set(func(f *depthFakeGitHub) { f.rulesBody = strictRules(false) })
		assertDepth(t, fx.resolve(t, depthBase, depthRun(depthSpec3)), 3)
	})
}

func TestTrainDepth_RulesForbiddenUnreadable(t *testing.T) {
	fx := newDepthFixture(t)
	fx.gh.set(func(f *depthFakeGitHub) {
		f.rulesStatus = http.StatusForbidden
		f.rulesBody = `{"message":"forbidden"}`
	})
	assertDepth(t, fx.resolve(t, depthBase, depthRun(depthSpec3)), 1, mergequeue.DepthReasonProtectionUnreadable)
}

// TestTrainDepth_RulesUndecodableUnreadable: a 200 rules listing that does not
// decode is protection_unreadable, never "no strict rule".
func TestTrainDepth_RulesUndecodableUnreadable(t *testing.T) {
	fx := newDepthFixture(t)
	fx.gh.set(func(f *depthFakeGitHub) { f.rulesBody = `{"not":"a list"}` })
	assertDepth(t, fx.resolve(t, depthBase, depthRun(depthSpec3)), 1, mergequeue.DepthReasonProtectionUnreadable)
}

func TestTrainDepth_ClassicNotFoundReadableRulesNoClamp(t *testing.T) {
	fx := newDepthFixture(t)
	assertDepth(t, fx.resolve(t, depthBase, depthRun(depthSpec3)), 3)
	if protection, rules := fx.gh.calls(); protection != 1 || rules != 1 {
		t.Errorf("requests = (protection %d, rules %d), want (1, 1)", protection, rules)
	}
	if n, _ := fx.gh.graphql(); n != 1 {
		t.Errorf("GraphQL requests = %d, want 1", n)
	}
}

func TestTrainDepth_ClassicForbiddenUnreadable(t *testing.T) {
	fx := newDepthFixture(t)
	fx.gh.set(func(f *depthFakeGitHub) {
		f.protectionStatus = http.StatusForbidden
		f.protectionBody = `{"message":"Resource not accessible by integration"}`
	})
	assertDepth(t, fx.resolve(t, depthBase, depthRun(depthSpec3)), 1, mergequeue.DepthReasonProtectionUnreadable)
}

func TestTrainDepth_ClassicStrictClamps(t *testing.T) {
	fx := newDepthFixture(t)
	fx.gh.set(func(f *depthFakeGitHub) {
		f.protectionStatus = http.StatusOK
		f.protectionBody = `{"required_status_checks":{"strict":true,"contexts":["ci"]}}`
	})
	got := fx.resolve(t, depthBase, depthRun(depthSpec3))
	assertDepth(t, got, 1, mergequeue.DepthReasonBaseRequiresUpToDate)
	if !got.Inputs.ClassicStrict {
		t.Errorf("inputs = %+v, want ClassicStrict", got.Inputs)
	}
}

func TestTrainDepth_MergeQueueRuleClamps(t *testing.T) {
	fx := newDepthFixture(t)
	fx.gh.set(func(f *depthFakeGitHub) { f.rulesBody = `[{"type":"merge_queue","ruleset_id":8,"parameters":{}}]` })
	got := fx.resolve(t, depthBase, depthRun(depthSpec3))
	assertDepth(t, got, 1, mergequeue.DepthReasonBaseRequiresUpToDate)
	if !got.Inputs.MergeQueueRule {
		t.Errorf("inputs = %+v, want MergeQueueRule", got.Inputs)
	}
	if n, _ := fx.gh.graphql(); n != 1 {
		t.Errorf("GraphQL requests = %d, want 1: the merge-queue read is made even when a merge_queue rule already applied", n)
	}
}

// TestTrainDepth_ClassicMergeQueueClamps is #5765's done-means: a merge queue
// required only through classic protection (classic strict false, no ruleset
// rules) is reported by the GraphQL read alone and clamps a declared 3 to 1.
func TestTrainDepth_ClassicMergeQueueClamps(t *testing.T) {
	fx := newDepthFixture(t)
	fx.gh.set(func(f *depthFakeGitHub) {
		f.protectionStatus = http.StatusOK
		f.protectionBody = `{"required_status_checks":{"strict":false,"contexts":["ci"]}}`
		f.rulesBody = `[]`
		f.graphqlBody = `{"data":{"repository":{"mergeQueue":{"id":"MQ_kwDOtest"}}}}`
	})
	got := fx.resolve(t, depthBase, depthRun(depthSpec3))
	assertDepth(t, got, 1, mergequeue.DepthReasonBaseRequiresUpToDate)
	if !got.Inputs.MergeQueueRule || got.Inputs.ClassicStrict || got.Inputs.RulesetStrict {
		t.Errorf("inputs = %+v, want MergeQueueRule only", got.Inputs)
	}
}

// TestTrainDepth_MergeQueueReadFailureUnreadable: classic 404 and rules [] are
// readable and unclamping, so each failure mode of the merge-queue read is the
// only thing that can produce protection_unreadable.
func TestTrainDepth_MergeQueueReadFailureUnreadable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"forbidden", http.StatusForbidden, `{"message":"Resource not accessible by integration"}`},
		{"server error", http.StatusInternalServerError, `boom`},
		{"errors envelope", http.StatusOK, `{"errors":[{"message":"Field 'mergeQueue' doesn't exist on type 'Repository'"}]}`},
		{"null repository", http.StatusOK, `{"data":{"repository":null}}`},
		{"mergeQueue absent", http.StatusOK, `{"data":{"repository":{}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newDepthFixture(t) // classic 404, rules []
			fx.gh.set(func(f *depthFakeGitHub) { f.graphqlStatus, f.graphqlBody = tc.status, tc.body })
			assertDepth(t, fx.resolve(t, depthBase, depthRun(depthSpec3)), 1, mergequeue.DepthReasonProtectionUnreadable)
			if n, _ := fx.gh.graphql(); n != 1 {
				t.Errorf("GraphQL requests = %d, want 1", n)
			}
		})
	}
}

func TestTrainDepth_MergeMethodRebase(t *testing.T) {
	fx := newDepthFixture(t) // otherwise unprotected: classic 404, rules []
	assertDepth(t, fx.resolve(t, depthBase, depthRun(depthSpec3Rebase)), 1, mergequeue.DepthReasonMergeMethodRebase)
}

func TestTrainDepth_GitLabForgeUnsupported(t *testing.T) {
	fx := newDepthFixture(t)
	ref := "gitlab:42"
	runRow := &run.Run{Repo: "o/r", WorkflowSpec: []byte(depthSpec3), InstallationRef: &ref}
	assertDepth(t, fx.resolve(t, depthBase, runRow), 1, mergequeue.DepthReasonForgeUnsupported)
	if protection, rules := fx.gh.calls(); protection != 0 || rules != 0 {
		t.Errorf("requests = (protection %d, rules %d), want none for an unsupported forge", protection, rules)
	}
}

func TestTrainDepth_CapabilityAbsentAndLift(t *testing.T) {
	for _, tc := range []struct {
		name        string
		reading     mergequeue.CapabilityReading
		found       bool
		wantDepth   int
		wantReasons []mergequeue.DepthReason
	}{
		{"absent clamps", mergequeue.CapabilityReading{Outcome: mergequeue.CapabilityAbsent}, true, 1,
			[]mergequeue.DepthReason{mergequeue.DepthReasonCapabilityAbsent}},
		{"newer present lifts", mergequeue.CapabilityReading{Outcome: mergequeue.CapabilityPresent}, true, 3, nil},
		{"none recorded", mergequeue.CapabilityReading{}, false, 3, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newDepthFixture(t)
			fx.state.reading, fx.state.readFound = tc.reading, tc.found
			base := mergequeue.Base{AccountID: "acct-1", Repo: "o/r", BaseRef: "main"}
			runRow := depthRun(depthSpec3)
			runRow.AccountID = "acct-1"
			assertDepth(t, fx.resolve(t, base, runRow), tc.wantDepth, tc.wantReasons...)
			if fx.state.lastAccount != "acct-1" || fx.state.lastRepo != "o/r" {
				t.Errorf("CapabilityOutcome read (%q, %q), want the base's (acct-1, o/r)", fx.state.lastAccount, fx.state.lastRepo)
			}
		})
	}
}

func TestTrainDepth_BaseStopped(t *testing.T) {
	fx := newDepthFixture(t)
	fx.state.train, fx.state.trainFound = mergequeue.Train{Stopped: true}, true
	assertDepth(t, fx.resolve(t, depthBase, depthRun(depthSpec3)), 1, mergequeue.DepthReasonBaseStopped)

	fx2 := newDepthFixture(t)
	fx2.state.train, fx2.state.trainFound = mergequeue.Train{Stopped: false}, true
	assertDepth(t, fx2.resolve(t, depthBase, depthRun(depthSpec3)), 3)
}

func TestTrainDepth_TrainStateReadErrorFailsClosed(t *testing.T) {
	t.Run("train read", func(t *testing.T) {
		fx := newDepthFixture(t)
		fx.state.trainErr = errors.New("db down")
		assertDepth(t, fx.resolve(t, depthBase, depthRun(depthSpec3)), 1, mergequeue.DepthReasonTrainStateUnreadable)
	})
	t.Run("capability read", func(t *testing.T) {
		fx := newDepthFixture(t)
		fx.state.readErr = errors.New("db down")
		assertDepth(t, fx.resolve(t, depthBase, depthRun(depthSpec3)), 1, mergequeue.DepthReasonTrainStateUnreadable)
	})
}

func TestTrainDepth_UndeclaredMakesNoReads(t *testing.T) {
	for _, tc := range []struct {
		name string
		doc  string
	}{
		{"no merge_queue", depthSpecBase},
		{"depth 1", depthSpecBase + "merge_queue:\n  depth: 1\n"},
		{"depth 1 rebase", depthSpecBase + "merge_queue:\n  depth: 1\nmerge_method: rebase\n"},
		{"empty spec", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newDepthFixture(t)
			fx.state.train, fx.state.trainFound = mergequeue.Train{Stopped: true}, true
			assertDepth(t, fx.resolve(t, depthBase, depthRun(tc.doc)), 1)
			if protection, rules := fx.gh.calls(); protection != 0 || rules != 0 {
				t.Errorf("requests = (protection %d, rules %d), want none", protection, rules)
			}
			if n, _ := fx.gh.graphql(); n != 0 {
				t.Errorf("GraphQL requests = %d, want none", n)
			}
			if fx.state.trainCalls != 0 || fx.state.readCalls != 0 {
				t.Errorf("state reads = (train %d, capability %d), want none", fx.state.trainCalls, fx.state.readCalls)
			}
		})
	}
}

func TestTrainDepth_UnparseableSpecFailsClosed(t *testing.T) {
	fx := newDepthFixture(t)
	assertDepth(t, fx.resolve(t, depthBase, depthRun("version: [unterminated\n")), 1, mergequeue.DepthReasonDeclarationUnreadable)
	if protection, rules := fx.gh.calls(); protection != 0 || rules != 0 || fx.state.trainCalls != 0 {
		t.Errorf("an unparseable spec made reads (protection %d, rules %d, train %d)", protection, rules, fx.state.trainCalls)
	}
}

func TestTrainDepth_EmptyScopeUnreadable(t *testing.T) {
	fx := newDepthFixture(t)
	runRow := &run.Run{Repo: "o/r", WorkflowSpec: []byte(depthSpec3)} // no ref, no id
	assertDepth(t, fx.resolve(t, depthBase, runRow), 1, mergequeue.DepthReasonProtectionUnreadable)
	if protection, rules := fx.gh.calls(); protection != 0 || rules != 0 {
		t.Errorf("requests = (protection %d, rules %d), want none for an empty scope", protection, rules)
	}
	// The resolver's own refusal makes no read attempt, so it stores no
	// cache entry (a refused attempt would negative-cache).
	if n := len(fx.r.cache); n != 0 {
		t.Errorf("cache entries = %d, want 0: an empty scope must not attempt the read", n)
	}
}

func TestTrainDepth_NilReaderOrMalformedRepoUnreadable(t *testing.T) {
	t.Run("nil reader", func(t *testing.T) {
		r := newTrainDepthResolver(nil, &depthState{}, newDepthClock().now, nil)
		got := r.Resolve(context.Background(), trainDepthRequestForRun(depthBase, depthRun(depthSpec3)))
		assertDepth(t, got, 1, mergequeue.DepthReasonProtectionUnreadable)
	})
	t.Run("malformed repo", func(t *testing.T) {
		fx := newDepthFixture(t)
		base := mergequeue.Base{Repo: "no-slash", BaseRef: "main"}
		runRow := depthRun(depthSpec3)
		runRow.Repo = "no-slash"
		assertDepth(t, fx.resolve(t, base, runRow), 1, mergequeue.DepthReasonProtectionUnreadable)
		if protection, rules := fx.gh.calls(); protection != 0 || rules != 0 {
			t.Errorf("requests = (protection %d, rules %d), want none", protection, rules)
		}
		if n := len(fx.r.cache); n != 0 {
			t.Errorf("cache entries = %d, want 0: a malformed repo must not attempt the read", n)
		}
	})
}

func TestTrainDepth_InstallationRefPrecedence(t *testing.T) {
	t.Run("ref without an id reads protection", func(t *testing.T) {
		fx := newDepthFixture(t)
		ref := "42"
		runRow := &run.Run{Repo: "o/r", WorkflowSpec: []byte(depthSpec3), InstallationRef: &ref}
		assertDepth(t, fx.resolve(t, depthBase, runRow), 3)
		if protection, rules := fx.gh.calls(); protection != 1 || rules != 1 {
			t.Errorf("requests = (protection %d, rules %d), want (1, 1)", protection, rules)
		}
		if got := fx.tokens.minted(); !reflect.DeepEqual(got, []int64{42, 42, 42}) {
			t.Errorf("installations minted = %v, want [42 42 42]: protection, rules and the merge-queue read", got)
		}
	})
	t.Run("ref wins over a disagreeing id", func(t *testing.T) {
		fx := newDepthFixture(t)
		ref := "42"
		id := int64(7)
		runRow := &run.Run{Repo: "o/r", WorkflowSpec: []byte(depthSpec3), InstallationRef: &ref, InstallationID: &id}
		assertDepth(t, fx.resolve(t, depthBase, runRow), 3)
		if got := fx.tokens.minted(); !reflect.DeepEqual(got, []int64{42, 42, 42}) {
			t.Errorf("installations minted = %v, want [42 42 42] (the ref, never the id 7)", got)
		}
	})
	t.Run("id is the fallback without a ref", func(t *testing.T) {
		fx := newDepthFixture(t)
		id := int64(7)
		runRow := &run.Run{Repo: "o/r", WorkflowSpec: []byte(depthSpec3), InstallationID: &id}
		assertDepth(t, fx.resolve(t, depthBase, runRow), 3)
		if got := fx.tokens.minted(); !reflect.DeepEqual(got, []int64{7, 7, 7}) {
			t.Errorf("installations minted = %v, want [7 7 7]", got)
		}
	})
}

func TestTrainDepth_RepoMismatchFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(r *run.Run)
	}{
		{"repo differs", func(r *run.Run) { r.Repo = "o/other" }},
		{"account differs", func(r *run.Run) { r.AccountID = "acct-other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newDepthFixture(t)
			runRow := depthRun(depthSpec3)
			tc.mutate(runRow)
			assertDepth(t, fx.resolve(t, depthBase, runRow), 1, mergequeue.DepthReasonProtectionUnreadable)
			if protection, rules := fx.gh.calls(); protection != 0 || rules != 0 {
				t.Errorf("requests = (protection %d, rules %d), want no forge read on a mismatch", protection, rules)
			}
		})
	}
	// A nil run declares nothing, so it resolves (1, nil) on the fast path:
	// no reason and no read. It is still marked a mismatch.
	t.Run("nil run", func(t *testing.T) {
		fx := newDepthFixture(t)
		req := trainDepthRequestForRun(depthBase, nil)
		if !req.RunMismatch {
			t.Fatalf("nil run request = %+v, want RunMismatch", req)
		}
		assertDepth(t, fx.r.Resolve(context.Background(), req), 1)
		if protection, rules := fx.gh.calls(); protection != 0 || rules != 0 || fx.state.trainCalls != 0 || fx.state.readCalls != 0 {
			t.Errorf("a nil run made reads (protection %d, rules %d, train %d, capability %d)",
				protection, rules, fx.state.trainCalls, fx.state.readCalls)
		}
		if n, _ := fx.gh.graphql(); n != 0 {
			t.Errorf("a nil run made %d GraphQL requests, want none", n)
		}
	})
}

func TestTrainDepth_ProtectionReadCachedPerBase(t *testing.T) {
	fx := newDepthFixture(t)
	runRow := depthRun(depthSpec3)
	assertDepth(t, fx.resolve(t, depthBase, runRow), 3)
	assertDepth(t, fx.resolve(t, depthBase, runRow), 3)
	// requestsAre asserts all three reads share the per-base cache entry:
	// each fill makes exactly one request of each.
	requestsAre := func(when string, want int) {
		t.Helper()
		protection, rules := fx.gh.calls()
		graphql, _ := fx.gh.graphql()
		if protection != want || rules != want || graphql != want {
			t.Fatalf("%s: requests = (protection %d, rules %d, graphql %d), want (%d, %d, %d)",
				when, protection, rules, graphql, want, want, want)
		}
	}
	requestsAre("within the TTL", 1)

	other := mergequeue.Base{Repo: "o/r", BaseRef: "release"}
	assertDepth(t, fx.resolve(t, other, runRow), 3)
	requestsAre("a different base", 2)
	// The read targets the base's own branch: reading a fixed or wrong branch
	// would let an unprotected main unclamp a strict release.
	paths := fx.gh.requested()
	wantPaths := []string{"/repos/o/r/branches/release/protection", "/repos/o/r/rules/branches/release", "/graphql"}
	if got := paths[len(paths)-3:]; !reflect.DeepEqual(got, wantPaths) {
		t.Fatalf("release base read paths = %v, want %v", got, wantPaths)
	}
	if _, branches := fx.gh.graphql(); branches[len(branches)-1] != "release" {
		t.Fatalf("release base merge-queue read branch = %q, want release", branches[len(branches)-1])
	}

	otherInstall := depthRun(depthSpec3)
	ref := "43"
	otherInstall.InstallationRef = &ref
	assertDepth(t, fx.resolve(t, depthBase, otherInstall), 3)
	requestsAre("same base, different installation", 3)

	fx.clock.t = fx.clock.t.Add(trainProtectionCacheTTL + time.Second)
	assertDepth(t, fx.resolve(t, depthBase, runRow), 3)
	requestsAre("past the TTL", 4)
}

func TestTrainDepth_NegativeCacheShorter(t *testing.T) {
	fx := newDepthFixture(t)
	fx.gh.set(func(f *depthFakeGitHub) { f.rulesStatus = http.StatusInternalServerError })
	runRow := depthRun(depthSpec3)
	assertDepth(t, fx.resolve(t, depthBase, runRow), 1, mergequeue.DepthReasonProtectionUnreadable)

	fx.gh.set(func(f *depthFakeGitHub) { f.rulesStatus = http.StatusOK })
	fx.clock.t = fx.clock.t.Add(trainProtectionNegativeCacheTTL - time.Second)
	assertDepth(t, fx.resolve(t, depthBase, runRow), 1, mergequeue.DepthReasonProtectionUnreadable)
	if _, rules := fx.gh.calls(); rules != 1 {
		t.Fatalf("inside the negative TTL: rules requests = %d, want 1 (served from cache)", rules)
	}

	fx.clock.t = fx.clock.t.Add(2 * time.Second) // past 30 s, far short of 5 min
	assertDepth(t, fx.resolve(t, depthBase, runRow), 3)
	if _, rules := fx.gh.calls(); rules != 2 {
		t.Fatalf("past the negative TTL: rules requests = %d, want 2", rules)
	}
}

func TestTrainDepth_CancelledContextNotCached(t *testing.T) {
	fx := newDepthFixture(t)
	runRow := depthRun(depthSpec3)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assertDepth(t, fx.r.Resolve(ctx, trainDepthRequestForRun(depthBase, runRow)), 1, mergequeue.DepthReasonProtectionUnreadable)

	assertDepth(t, fx.resolve(t, depthBase, runRow), 3)
	if protection, rules := fx.gh.calls(); protection != 1 || rules != 1 {
		t.Fatalf("live call after a cancelled one: requests = (protection %d, rules %d), want (1, 1)", protection, rules)
	}
}

// TestTrainDepth_FailureLoggedOncePerFill: a protection read failure logs one
// WARN when it fills the cache, none when served from the negative cache, and
// none for the caller's own cancellation.
func TestTrainDepth_FailureLoggedOncePerFill(t *testing.T) {
	gh, client, _ := newDepthFakeGitHub(t)
	gh.set(func(f *depthFakeGitHub) { f.rulesStatus = http.StatusInternalServerError })
	var buf bytes.Buffer
	clock := newDepthClock()
	r := newTrainDepthResolver(client, &depthState{}, clock.now, slog.New(slog.NewTextHandler(&buf, nil)))
	req := trainDepthRequestForRun(depthBase, depthRun(depthSpec3))
	const msg = "merge train: base protection unreadable"
	warns := func() int { return strings.Count(buf.String(), msg) }

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assertDepth(t, r.Resolve(ctx, req), 1, mergequeue.DepthReasonProtectionUnreadable)
	if n := warns(); n != 0 {
		t.Fatalf("WARNs after a cancelled call = %d, want 0:\n%s", n, buf.String())
	}

	assertDepth(t, r.Resolve(context.Background(), req), 1, mergequeue.DepthReasonProtectionUnreadable)
	assertDepth(t, r.Resolve(context.Background(), req), 1, mergequeue.DepthReasonProtectionUnreadable)
	if n := warns(); n != 1 {
		t.Fatalf("WARNs after one fill and one cache hit = %d, want 1:\n%s", n, buf.String())
	}
	if out := buf.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "repo=o/r") || !strings.Contains(out, "base_ref=main") {
		t.Errorf("WARN line lacks level, repo or base_ref:\n%s", out)
	}

	clock.t = clock.t.Add(trainProtectionNegativeCacheTTL + time.Second)
	assertDepth(t, r.Resolve(context.Background(), req), 1, mergequeue.DepthReasonProtectionUnreadable)
	if n := warns(); n != 2 {
		t.Fatalf("WARNs after a second fill = %d, want 2:\n%s", n, buf.String())
	}
}

// depthStaticReader answers every protection read with req, err. It takes no
// lock, so between concurrent Resolves the resolver's own mutex is the only
// synchronization the race detector sees (an HTTP fake's I/O would mask it).
type depthStaticReader struct {
	req githubclient.UpToDateRequirement
	err error
}

func (d depthStaticReader) ReadBaseUpToDateRequirement(context.Context, forge.CredentialScope, forge.RepoRef, string) (githubclient.UpToDateRequirement, error) {
	return d.req, d.err
}

// TestTrainDepth_ConcurrentResolve drives Resolve from many goroutines over
// several bases, so the race detector exercises the cache's locking.
// Concurrent misses on one key may each read (no single-flight); afterwards
// every key is cached.
func TestTrainDepth_ConcurrentResolve(t *testing.T) {
	clock := newDepthClock()
	r := newTrainDepthResolver(depthStaticReader{}, &depthState{}, clock.now, nil)
	runRow := depthRun(depthSpec3)
	var bases []mergequeue.Base
	for _, ref := range []string{"main", "release", "dev", "next"} {
		bases = append(bases, mergequeue.Base{Repo: "o/r", BaseRef: ref})
	}
	const workers, rounds = 16, 8
	results := make([][]mergequeue.EffectiveDepth, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := range rounds {
				base := bases[(i+j)%len(bases)]
				results[i] = append(results[i], r.Resolve(context.Background(), trainDepthRequestForRun(base, runRow)))
			}
		}()
	}
	close(start)
	wg.Wait()
	for _, perWorker := range results {
		for _, got := range perWorker {
			assertDepth(t, got, 3)
		}
	}
	if n := len(r.cache); n != len(bases) {
		t.Fatalf("cache entries = %d, want %d", n, len(bases))
	}
	// A read now fails, so a depth-3 answer proves each base is served from
	// the cache the fan-out filled.
	r.protection = depthStaticReader{err: errors.New("must be served from cache")}
	for _, b := range bases {
		assertDepth(t, r.Resolve(context.Background(), trainDepthRequestForRun(b, runRow)), 3)
	}
}

// depthGatedStep is one scripted protection read. A step with a gate signals
// entered once the read has begun and blocks until the gate closes, so a test
// holds an OLDER read open while a NEWER one completes.
type depthGatedStep struct {
	req     githubclient.UpToDateRequirement
	err     error
	entered chan struct{}
	gate    chan struct{}
}

// depthGatedReader answers the n-th protection read with steps[n].
type depthGatedReader struct {
	mu    sync.Mutex
	calls int
	steps []depthGatedStep
}

func (d *depthGatedReader) ReadBaseUpToDateRequirement(ctx context.Context, _ forge.CredentialScope, _ forge.RepoRef, _ string) (githubclient.UpToDateRequirement, error) {
	d.mu.Lock()
	if d.calls >= len(d.steps) {
		d.mu.Unlock()
		return githubclient.UpToDateRequirement{}, errors.New("unscripted protection read")
	}
	step := d.steps[d.calls]
	d.calls++
	d.mu.Unlock()
	if step.entered != nil {
		close(step.entered)
	}
	if step.gate != nil {
		select {
		case <-step.gate:
		case <-ctx.Done():
			return githubclient.UpToDateRequirement{}, ctx.Err()
		case <-time.After(5 * time.Second):
			return githubclient.UpToDateRequirement{}, errors.New("gated read never released")
		}
	}
	return step.req, step.err
}

func (d *depthGatedReader) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

// TestTrainDepthResolver_OlderFillNeverOverwritesNewer: two concurrent cache
// misses on one base both read; the OLDER read (started first) returns after
// the NEWER one has filled the cache. The cache must keep the newer read's
// answer, whichever way the protection flipped between the reads, so an old
// unclamped read can never unclamp a newer strict result (#5648). Run with
// -race: the gated reader takes its own lock only around its script index, so
// the resolver's mutex is what orders the cache writes.
func TestTrainDepthResolver_OlderFillNeverOverwritesNewer(t *testing.T) {
	strict := githubclient.UpToDateRequirement{RulesetStrict: true}
	cases := []struct {
		name        string
		older       depthGatedStep
		newer       depthGatedStep
		wantDepth   int
		wantReasons []mergequeue.DepthReason
	}{
		{name: "older strict lands after newer unclamped", older: depthGatedStep{req: strict},
			newer: depthGatedStep{}, wantDepth: 3},
		{name: "older unclamped lands after newer strict", older: depthGatedStep{},
			newer: depthGatedStep{req: strict}, wantDepth: 1,
			wantReasons: []mergequeue.DepthReason{mergequeue.DepthReasonBaseRequiresUpToDate}},
		{name: "older unreadable lands after newer readable", older: depthGatedStep{err: errors.New("rules 500")},
			newer: depthGatedStep{}, wantDepth: 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			older := tc.older
			older.entered, older.gate = make(chan struct{}), make(chan struct{})
			reader := &depthGatedReader{steps: []depthGatedStep{older, tc.newer}}
			clock := newDepthClock()
			r := newTrainDepthResolver(reader, &depthState{}, clock.now, nil)
			req := trainDepthRequestForRun(depthBase, depthRun(depthSpec3))

			olderDone := make(chan mergequeue.EffectiveDepth, 1)
			go func() { olderDone <- r.Resolve(context.Background(), req) }()
			select {
			case <-older.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the older read never started")
			}
			// The newer read starts after the older one and completes first.
			assertDepth(t, r.Resolve(context.Background(), req), tc.wantDepth, tc.wantReasons...)
			close(older.gate)
			<-olderDone

			if n := reader.count(); n != 2 {
				t.Fatalf("protection reads = %d, want 2 (both concurrent misses read)", n)
			}
			// No further read is scripted, so this answer is the cache's.
			assertDepth(t, r.Resolve(context.Background(), req), tc.wantDepth, tc.wantReasons...)
			if n := reader.count(); n != 2 {
				t.Fatalf("protection reads after the fills = %d, want 2 (served from cache)", n)
			}
		})
	}

	// An older read arriving after the newer entry has EXPIRED must not
	// revive the key with stale data under a fresh expiry: the key stays
	// empty and the next Resolve reads afresh.
	t.Run("older read never revives an expired newer entry", func(t *testing.T) {
		older := depthGatedStep{req: strict, entered: make(chan struct{}), gate: make(chan struct{})}
		reader := &depthGatedReader{steps: []depthGatedStep{older, {}, {}}}
		clock := &depthLockedClock{t: newDepthClock().t}
		r := newTrainDepthResolver(reader, &depthState{}, clock.now, nil)
		req := trainDepthRequestForRun(depthBase, depthRun(depthSpec3))

		olderDone := make(chan struct{})
		go func() { r.Resolve(context.Background(), req); close(olderDone) }()
		<-older.entered
		assertDepth(t, r.Resolve(context.Background(), req), 3)
		clock.advance(trainProtectionCacheTTL + time.Second)
		close(older.gate)
		<-olderDone

		assertDepth(t, r.Resolve(context.Background(), req), 3)
		if n := reader.count(); n != 3 {
			t.Fatalf("protection reads = %d, want 3 (the expired key is read afresh, not served the older strict read)", n)
		}
	})
}

// depthLockedClock is a clock safe to advance while a gated Resolve runs.
type depthLockedClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *depthLockedClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *depthLockedClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// TestTrainDepth_StorePrunesExpiredEntries: a store drops entries already past
// their expiry and keeps live ones.
func TestTrainDepth_StorePrunesExpiredEntries(t *testing.T) {
	fx := newDepthFixture(t)
	runRow := depthRun(depthSpec3)
	release := mergequeue.Base{Repo: "o/r", BaseRef: "release"}
	dev := mergequeue.Base{Repo: "o/r", BaseRef: "dev"}
	assertDepth(t, fx.resolve(t, depthBase, runRow), 3) // expires t0+5m
	fx.clock.t = fx.clock.t.Add(time.Minute)
	assertDepth(t, fx.resolve(t, release, runRow), 3) // expires t0+6m
	fx.clock.t = fx.clock.t.Add(trainProtectionCacheTTL - time.Minute + time.Second)
	assertDepth(t, fx.resolve(t, dev, runRow), 3) // main is now expired

	scope := mergeObservationScope(runRow).Ref()
	for _, tc := range []struct {
		base mergequeue.Base
		want bool
	}{{depthBase, false}, {release, true}, {dev, true}} {
		if _, ok := fx.r.cache[trainProtectionCacheKey{base: tc.base, scope: scope}]; ok != tc.want {
			t.Errorf("cache has %s = %v, want %v", tc.base.BaseRef, ok, tc.want)
		}
	}
	if n := len(fx.r.cache); n != 2 {
		t.Errorf("cache entries = %d, want 2", n)
	}
}

func TestTrainDepth_SignalChangesWhenProtectionFlips(t *testing.T) {
	fx := newDepthFixture(t)
	fx.gh.set(func(f *depthFakeGitHub) { f.rulesBody = strictRules(true) })
	runRow := depthRun(depthSpec3)
	first := fx.resolve(t, depthBase, runRow).Signal()

	fx.clock.t = fx.clock.t.Add(trainProtectionCacheTTL + time.Second)
	again := fx.resolve(t, depthBase, runRow).Signal()
	if again != first {
		t.Fatalf("an unchanged re-resolve changed the signal: %+v vs %+v", first, again)
	}

	fx.gh.set(func(f *depthFakeGitHub) { f.rulesBody = strictRules(false) })
	fx.clock.t = fx.clock.t.Add(trainProtectionCacheTTL + time.Second)
	flipped := fx.resolve(t, depthBase, runRow).Signal()
	if flipped == first {
		t.Fatalf("strict true → false left the signal unchanged: %+v", flipped)
	}
	if flipped.Depth != 3 || first.Depth != 1 {
		t.Errorf("depths = (%d → %d), want (1 → 3)", first.Depth, flipped.Depth)
	}
}

// depthPlainStore is a mergequeue.Store WITHOUT TrainStore. It carries
// Train/CapabilityOutcome methods that would clamp, so a reader that asserted
// the narrower interface instead of TrainStore would be caught.
type depthPlainStore struct {
	mergequeue.Store
}

func (depthPlainStore) Train(context.Context, mergequeue.Base) (mergequeue.Train, bool, error) {
	return mergequeue.Train{Stopped: true}, true, nil
}

func (depthPlainStore) CapabilityOutcome(context.Context, string, string) (mergequeue.CapabilityReading, bool, error) {
	return mergequeue.CapabilityReading{Outcome: mergequeue.CapabilityAbsent}, true, nil
}

// depthTrainStore is a mergequeue.Store that implements mergequeue.TrainStore;
// only Train and CapabilityOutcome are live.
type depthTrainStore struct {
	mergequeue.Store
	mergequeue.TrainStore
	state *depthState
}

func (d depthTrainStore) Train(ctx context.Context, base mergequeue.Base) (mergequeue.Train, bool, error) {
	return d.state.Train(ctx, base)
}

func (d depthTrainStore) CapabilityOutcome(ctx context.Context, accountID, repo string) (mergequeue.CapabilityReading, bool, error) {
	return d.state.CapabilityOutcome(ctx, accountID, repo)
}

func TestTrainDepthStateReaderFor_StoreWithoutTrainStore(t *testing.T) {
	for name, store := range map[string]mergequeue.Store{"nil": nil, "no TrainStore": depthPlainStore{}} {
		t.Run(name, func(t *testing.T) {
			r := trainDepthStateReaderFor(store)
			if _, ok := r.(noTrainDepthState); !ok {
				t.Fatalf("reader = %T, want noTrainDepthState", r)
			}
			if _, found, err := r.Train(context.Background(), depthBase); found || err != nil {
				t.Errorf("Train = (found %v, err %v), want not found", found, err)
			}
			if _, found, err := r.CapabilityOutcome(context.Background(), "", "o/r"); found || err != nil {
				t.Errorf("CapabilityOutcome = (found %v, err %v), want not found", found, err)
			}
		})
	}
	ts := depthTrainStore{state: &depthState{}}
	if _, ok := trainDepthStateReaderFor(ts).(depthTrainStore); !ok {
		t.Errorf("a TrainStore was not used as the reader")
	}
}

func TestResolveTrainDepth_ThroughNew(t *testing.T) {
	runRow := depthRun(depthSpec3) // InstallationRef "42", InstallationID 42

	t.Run("unprotected base", func(t *testing.T) {
		gh, client, _ := newDepthFakeGitHub(t)
		s := New(Config{Addr: "127.0.0.1:0", GitHub: client, MergeQueue: depthTrainStore{state: &depthState{}}})
		assertDepth(t, s.resolveTrainDepth(context.Background(), depthBase, runRow), 3)
		if protection, rules := gh.calls(); protection != 1 || rules != 1 {
			t.Errorf("requests = (protection %d, rules %d), want (1, 1)", protection, rules)
		}
		if n, _ := gh.graphql(); n != 1 {
			t.Errorf("GraphQL requests = %d, want 1", n)
		}
	})
	t.Run("stopped base through the TrainStore", func(t *testing.T) {
		_, client, _ := newDepthFakeGitHub(t)
		state := &depthState{train: mergequeue.Train{Stopped: true}, trainFound: true}
		s := New(Config{Addr: "127.0.0.1:0", GitHub: client, MergeQueue: depthTrainStore{state: state}})
		assertDepth(t, s.resolveTrainDepth(context.Background(), depthBase, runRow), 1, mergequeue.DepthReasonBaseStopped)
	})
	t.Run("nil GitHub", func(t *testing.T) {
		s := New(Config{Addr: "127.0.0.1:0", MergeQueue: depthTrainStore{state: &depthState{}}})
		assertDepth(t, s.resolveTrainDepth(context.Background(), depthBase, runRow), 1, mergequeue.DepthReasonProtectionUnreadable)
	})
	for name, store := range map[string]mergequeue.Store{"nil MergeQueue": nil, "non-TrainStore MergeQueue": depthPlainStore{}} {
		t.Run(name, func(t *testing.T) {
			_, client, _ := newDepthFakeGitHub(t)
			s := New(Config{Addr: "127.0.0.1:0", GitHub: client, MergeQueue: store})
			assertDepth(t, s.resolveTrainDepth(context.Background(), depthBase, runRow), 3)
		})
	}
	t.Run("clock closure follows a reassigned nowFunc", func(t *testing.T) {
		gh, client, _ := newDepthFakeGitHub(t)
		s := New(Config{Addr: "127.0.0.1:0", GitHub: client})
		clk := newDepthClock()
		s.nowFunc = clk.now
		assertDepth(t, s.resolveTrainDepth(context.Background(), depthBase, runRow), 3)
		clk.t = clk.t.Add(trainProtectionCacheTTL + time.Second)
		assertDepth(t, s.resolveTrainDepth(context.Background(), depthBase, runRow), 3)
		if protection, _ := gh.calls(); protection != 2 {
			t.Errorf("protection requests = %d, want 2: the resolver must read the reassigned s.nowFunc", protection)
		}
	})
}
