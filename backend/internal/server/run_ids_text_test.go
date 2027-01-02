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
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/account"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captainrequest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/concern"
	"github.com/kuhlman-labs/fishhawk/backend/internal/crewmessage"
	"github.com/kuhlman-labs/fishhawk/backend/internal/decisionindex"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/watchseat"
)

// runIDTextRepo fails the read of one run, so a failed lookup is separate from
// a run that isn't there.
type runIDTextRepo struct {
	*attnRunRepo
	fail uuid.UUID
}

func (r *runIDTextRepo) GetRun(ctx context.Context, id uuid.UUID) (*run.Run, error) {
	if id == r.fail {
		return nil, errors.New("read failed")
	}
	return r.attnRunRepo.GetRun(ctx, id)
}

// TestRunIDsInReviewText drives the four reads that show a review point. The
// text keeps the ids of the run itself, a visible run, a stage, a review point
// and an unknown id. It loses the id of a run the caller can't see, and of one
// that couldn't be read. An admin gets the stored text.
func TestRunIDsInReviewText(t *testing.T) {
	const (
		own, stage, point, visible, broken, unknown = 1, 2, 3, 4, 6, 7
	)
	// Unlike attnID's, its first digits are found nowhere else in an answer.
	hidden := uuid.MustParse("c0ffee42-0000-4000-8000-000000000005")
	ids := map[string]int{"own": own, "stage": stage, "point": point, "visible": visible, "unknown": unknown}
	routes := []struct {
		name string
		get  func(*Server, http.ResponseWriter, *http.Request)
	}{
		{"attention", (*Server).handleListAttention},
		{"gate view", (*Server).handleGetRunGateView},
		{"concerns", (*Server).handleListRunConcerns},
		{"run", (*Server).handleGetRun},
	}
	for _, rt := range routes {
		read := func(t *testing.T, role string, text string) string {
			t.Helper()
			f := newAttnFixture()
			f.seedConcernRun(attnID(own), attnID(stage), attnID(point), "alpha/one", attnT0)
			f.concerns.rows[0].Note, f.concerns.rows[0].Category = text, text
			f.runs.seed(attnID(visible), "alpha/one", run.StateSucceeded, attnT0, "")
			f.runs.seed(hidden, "beta/two", run.StateSucceeded, attnT0, "")
			cfg := f.config()
			cfg.RunRepo = &runIDTextRepo{attnRunRepo: f.runs, fail: attnID(broken)}
			cfg.AccountRoles = fakeAccountRoles{role: role}
			cfg.RepoVisibility = newFakeRepoVisibility(map[string]bool{"alpha/one": true})
			req := httptest.NewRequest(http.MethodGet, "/v0/x", nil)
			req.SetPathValue("run_id", attnID(own).String())
			rec := httptest.NewRecorder()
			rt.get(New(cfg), rec, withIdentity(req, memberIdentity()))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d; body %s", rec.Code, rec.Body.String())
			}
			return rec.Body.String()
		}
		t.Run(rt.name, func(t *testing.T) {
			for name, n := range ids {
				if want := "keeps " + attnID(n).String(); !strings.Contains(read(t, account.RoleMember, want), want) {
					t.Errorf("%s id was replaced", name)
				}
			}
			for name, id := range map[string]uuid.UUID{"hidden": hidden, "unreadable": attnID(broken)} {
				body := read(t, account.RoleMember, "drops "+id.String())
				if strings.Contains(body, id.String()) || !strings.Contains(body, "drops "+redactedRunToken) {
					t.Errorf("%s run's id was kept", name)
				}
			}
			if want := "all " + hidden.String(); !strings.Contains(read(t, account.RoleAdmin, want), want) {
				t.Error("an admin doesn't get the stored text")
			}
			// The short text is cut at 100 bytes: it must not end in half an id.
			body := read(t, account.RoleMember, strings.Repeat("x", 80)+" "+hidden.String())
			if strings.Contains(body, hidden.String()[:8]) {
				t.Error("a cut text shows part of a hidden run's id")
			}
		})
	}
}

// textFieldDecisions names, for each of the four answers, the text fields that
// TestRunIDsInReviewText_EveryField finds unfiltered, as "block:number of
// fields", and why that is right. A field belongs to the longest block that fits
// its path. Ids, times, numbers and named string types are no text here: the
// test doesn't fill them.
var textFieldDecisions = map[string]map[string]string{
	"attention": {
		"the server writes it: ids, kinds, states, names and its own sentences":  "items[]:8 items[].context:19 items[].context.crew_escalation:4 degraded:4 captain_inbox:1",
		"readable in full with the run, its issue or its plan":                   "items[].title:1 items[].context.plan_summary:1",
		"filtered before it is rendered, see TestRunIDsInReviewText_OtherBlocks": "items[].context.captain_request:1",
		"the answer is matched by it":                                            "items[].context.questions:1",
		"a repository path, the id of a criterion or the type of an assertion":   "items[].context.unsatisfied_assertions:2 items[].context.requested_paths:2 items[].context.missing_paths:1 items[].context.build_required_paths:1 items[].context.failed_criteria:2",
	},
	"gate view": {
		"diagnostics of the runner about its host":                                "gate_isolation:14",
		"the server writes it: ids, kinds, states, names and its own sentences":   "fixup_warning:1 fixup_routes:3 stage_kind:1 open:20 settled:9 suppressed_relitigations:2 history_gaps:1 live_validation:2 review_head_mismatch:5 captain:3 divergence:10 merge_readiness:8 specialist_jobs:4 slice_reviews_lost:6 demand_sources:5 review_history:6 review_history.rounds[].verdicts:7 review_history.unmatched_verdicts:7",
		"paths, commits and messages of the forge or the merge checks":            "review_diff_truncated:2 diff_secrets_suppressed:9 merge_candidate_queue:25 merge_queue_ejection:12 merge_candidate_verdict:18 fan_in_conflict:7 scope_overlap:10 merge_candidate_staleness:7 review_history.rounds[].reviewed_head:11 review_history.post_review_commits:3 review_history.rounds[].verdicts[].head_sha:1 review_history.unmatched_verdicts[].head_sha:1",
		"filtered before it is shortened, see TestGateView_CrewTextFiltersRunIDs": "crew_messages:6",
		"filtered before it is shortened, see TestRunIDsInReviewText_OtherBlocks": "precedent.items[].reason_excerpt:1",
		"ids, commits, keys and fixed values of a decision or a consult":          "precedent:28 consults:6",
	},
	"concerns": {
		"the server writes it: ids, kinds, states, names and its own sentences": "run_id:1 state:1 items:5 children:2",
	},
	// Blocks that are built from a stored row or request show only what it holds.
	// This counts the fields they have.
	"item": {
		"built from the filtered row, see concerns and run":                       "listed:16 shown:7",
		"built from the filtered request, see TestRunIDsInReviewText_OtherBlocks": "session:34 token:6",
	},
	"run": {
		"the server writes it: ids, kinds, states, names and its own sentences":     "state:1 runner_kind:1 default_branch_unresolved_reason:1 capabilities:2 campaign_link:3 dispatch_budget:10 budget_override_binding:1 concerns:2 fixup_warning:1 fixup_routes:3 derived_status:1 next_action:3 auto_advanced:3 fixup_model:2 live_validation:2 review_head_mismatch:5 fan_in_verify_unavailable:4 waive_proposals:5 divergence:10 completion_blocked:5 merge_candidate_rerun:4 merge_candidate_pass:1",
		"configuration of the run and its repository":                               "repo:1 workflow_id:1 workflow_sha:1 trigger_source:1 trigger_ref:1 forge:1 forge_base_url:1 default_branch:1 resolved_model:1 working_dir:1 document_base_commit:1 delegation:17 review_authority:4 escalations:8 permissions:6",
		"paths, commits, the issue and messages of the forge or the merge checks":   "pull_request_url:1 issue_context:7 security_findings:6 merge_candidate_queue:25 merge_queue_ejection:12 merge_candidate_staleness:7",
		"filtered when the run is rendered, see TestRunIDsInReviewText_OtherBlocks": "all_stop:9 precedent.items[].reason_excerpt:1",
		"ids, commits, keys and fixed values of a decision":                         "precedent:28",
		"filtered when the run is rendered, see run_lineage_redact_test.go":         "dispatch_hold:17",
	},
}

// fillText puts x into every text field v can show, one element per list. A
// named string type is a fixed set of values, so it stays empty.
func fillText(v reflect.Value, x string) {
	switch v.Kind() {
	case reflect.String:
		if v.Type().PkgPath() == "" {
			v.SetString(x)
		}
	case reflect.Interface:
		v.Set(reflect.ValueOf(x))
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillText(v.Elem(), x)
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			v.SetBytes([]byte(strconv.Quote(x)))
			return
		}
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillText(v.Index(0), x)
	case reflect.Map:
		key, elem := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fillText(key, "key")
		fillText(elem, x)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(key, elem)
	case reflect.Struct:
		for i := range v.NumField() {
			// The exported fields of an embedded unexported struct are in the answer too.
			if f := v.Field(i); f.CanSet() || v.Type().Field(i).Anonymous && f.Kind() == reflect.Struct {
				fillText(f, x)
			}
		}
	}
}

// pathsWith lists the JSON paths of value whose text contains x.
func pathsWith(t *testing.T, value any, x string) []string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var tree any
	if err := json.Unmarshal(raw, &tree); err != nil {
		t.Fatal(err)
	}
	var paths []string
	var walk func(path string, n any)
	walk = func(path string, n any) {
		switch n := n.(type) {
		case string:
			if strings.Contains(n, x) {
				paths = append(paths, path)
			}
		case []any:
			for _, e := range n {
				walk(path+"[]", e)
			}
		case map[string]any:
			for k, e := range n {
				walk(strings.TrimPrefix(path+"."+k, "."), e)
			}
		}
	}
	walk("", tree)
	sort.Strings(paths)
	return paths
}

// TestRunIDsInReviewText_EveryField fills every text field of the four answers
// with a hidden run's id and filters them. Each field that still shows the id
// must be counted in textFieldDecisions. So a new text field fails here until
// it is filtered, or counted there with a reason. What a field holds is not
// checked: text that the server puts into its own sentence needs its own case,
// see TestRunIDsInReviewText_Copies.
func TestRunIDsInReviewText_EveryField(t *testing.T) {
	f := newAttnFixture()
	hidden := attnID(5)
	f.runs.seed(hidden, "beta/two", run.StateSucceeded, attnT0, "")
	s := attnMemberServer(f, newFakeRepoVisibility(map[string]bool{"alpha/one": true}))
	v := s.newRunLineageViewer(withIdentity(httptest.NewRequest(http.MethodGet, "/", nil), memberIdentity()).Context())
	x := hidden.String()

	var list attentionResponse
	fillText(reflect.ValueOf(&list).Elem(), x)
	list.Items[0].RunID = attnID(1).String()
	stored := list.Items[0].Context.UnsatisfiedAssertions
	v.projectAttentionPoints(list.Items)
	v.projectAttention(&list.Items[0])
	if stored[0].Literal != x {
		t.Error("the stage row's assertion was changed")
	}

	var gate gateViewResponse
	fillText(reflect.ValueOf(&gate).Elem(), x)
	gate.RunID = attnID(1)
	v.projectGateView(&gate)
	v.projectConsults(gate.Consults, attnID(1))
	project := func(text string) string { return v.projectRunIDs(text, attnID(1)) }
	gate.Precedent.projectText(project)

	var row concern.Concern
	fillText(reflect.ValueOf(&row).Elem(), x)
	row.RunID, row.State = attnID(1), concern.StateRaised
	rows := v.projectConcerns(attnID(1), []*concern.Concern{&row}, false, true)
	if row.Note != x || row.Category != x {
		t.Error("the stored row was changed")
	}
	var concerns runConcernListResponse
	fillText(reflect.ValueOf(&concerns).Elem(), x)
	concerns.Items = appendRunConcernItems(nil, rows, runConcernsStateAll, nil)
	var one runResponse
	fillText(reflect.ValueOf(&one).Elem(), x)
	one.Concerns = buildRunConcernsPayload(rows, nil)
	v.projectDelegation(one.Delegation, attnID(1))
	one.Precedent.projectText(project)

	var item struct {
		Listed runConcernListItem `json:"listed"`
		Shown  runConcernsPayload `json:"shown"`

		Session captainRequestResponse      `json:"session"`
		Token   captainRequestAgentResponse `json:"token"`
	}
	fillText(reflect.ValueOf(&item).Elem(), x)

	for name, answer := range map[string]any{"attention": list, "gate view": gate, "concerns": concerns, "item": item, "run": one} {
		want, got := map[string]int{}, map[string][]string{}
		for why, blocks := range textFieldDecisions[name] {
			for _, b := range strings.Fields(blocks) {
				i := strings.LastIndex(b, ":")
				n, err := strconv.Atoi(b[i+1:])
				if err != nil || want[b[:i]] != 0 {
					t.Fatalf("%s: bad or repeated entry %q under %q", name, b, why)
				}
				want[b[:i]] = n
			}
		}
		for _, path := range pathsWith(t, answer, x) {
			block := path
			for want[block] == 0 && block != "" {
				block = block[:max(strings.LastIndexAny(block, ".["), 0)]
			}
			got[block] = append(got[block], path)
		}
		for block, n := range want {
			if len(got[block]) != n {
				t.Errorf("%s: block %q shows %d text fields unfiltered, %d are decided: filter the new one or count it with its reason\n%s",
					name, block, len(got[block]), n, strings.Join(got[block], "\n"))
			}
		}
		if len(got[""]) != 0 {
			t.Errorf("%s: no decision for %q", name, got[""])
		}
	}
}

// TestRunIDsInReviewText_OtherBlocks covers the text that is filtered before its
// block is rendered: captain requests, reasons of earlier decisions and the
// reason of a repository's stop. An admin gets the stored text.
func TestRunIDsInReviewText_OtherBlocks(t *testing.T) {
	hidden := uuid.MustParse("c0ffee42-0000-4000-8000-000000000005")
	own, stage, cited := attnID(1), attnID(2), attnID(3)
	text := "like " + hidden.String() + " in " + stage.String()
	server := func(t *testing.T, role, account string) *Server {
		t.Helper()
		f := newAttnFixture()
		f.runs.seed(own, "alpha/one", run.StateRunning, attnT0, "")
		f.runs.addStage(own, stage, run.StageTypePlan, run.StageStateAwaitingApproval, attnT0)
		f.runs.seed(cited, "alpha/one", run.StateSucceeded, attnT0, "")
		f.runs.seed(hidden, "beta/two", run.StateSucceeded, attnT0, "").AccountID = account
		// The second id sits across the cut of the excerpt.
		reason := text + " "
		reason += strings.Repeat("x", precedentReasonExcerptCap-10-len(reason)) + hidden.String()
		payload, err := json.Marshal(map[string]string{"reason": reason})
		if err != nil {
			t.Fatal(err)
		}
		f.audit.seeded = append(f.audit.seeded, &audit.Entry{RunID: &cited, Sequence: 70, Payload: payload})
		row := gpRows(1)[0]
		row.RunID, row.Repo, row.ReasonSequence, row.ReasonKey = cited, "alpha/one", 70, "reason"
		row.ConcernCategory, row.Severity, row.Outcome = text, text, text
		cfg := f.config()
		cfg.AccountRoles = fakeAccountRoles{role: role}
		cfg.RepoVisibility = newFakeRepoVisibility(map[string]bool{"alpha/one": true})
		cfg.PrecedentIndex = &fakePrecedentIndex{rows: []decisionindex.Row{row}, gate: decisionindex.GateContext{Repo: "alpha/one", StageKind: "plan"}}
		stops := newFakeAllStopStore()
		partition := uuid.MustParse(testOperatorAccountID)
		engageAllStopForTest(t, stops, &partition, "alpha/one", allStopTestOwner, text)
		cfg.AllStopStore = stops
		cfg.CaptainRequestDesk = captainrequest.NewDesk(nil, captainrequest.Options{})
		return New(cfg)
	}
	request := &captainrequest.Request{State: captainrequest.StateOpen, RaisedAt: crInstant, Raised: captainrequest.RaisedPayload{
		PayloadRef: captainrequest.PayloadRef{Repository: "alpha/one", Kind: captainrequest.KindDecision, Number: 7}, ID: "D7",
		Question: text, Step: text, Command: text, Detail: text, Topic: text, SeatLabel: text,
		Options: []captainrequest.PayloadOption{{Key: "A", Label: text}},
	}}
	list := func(context.Context, captainrequest.ListParams) (captainrequest.ListResult, error) {
		return captainrequest.ListResult{AsOf: crInstant, Items: []captainrequest.Listed{{Request: request}}}, nil
	}
	token := memberIdentity()
	token.SessionID, token.TokenID, token.Scopes = "", "tok", []string{scopeGateViewRead}
	for name, tc := range map[string]struct {
		id      Identity
		get     func(*Server, http.ResponseWriter, *http.Request)
		account string // of the hidden run
		want    int
	}{
		// All seven texts of the request.
		"request, session": {memberIdentity(), func(s *Server, w http.ResponseWriter, r *http.Request) { s.listAttention(w, r, list) }, "", 7},
		// A token may read every run of its account. Its block shows the seat label,
		// the question and the option. Only the plain form is counted, as Markdown
		// escapes the brackets.
		"request, token": {token, func(s *Server, w http.ResponseWriter, r *http.Request) { s.listAttention(w, r, list) }, "other", 3},
		// The category, the severity, the outcome, its copy in the summary and both
		// ids of the excerpt.
		"gate view": {memberIdentity(), (*Server).handleGetRunGateView, "", 6},
		// The same and the stop's reason.
		"run": {memberIdentity(), (*Server).handleGetRun, "", 7},
	} {
		t.Run(name, func(t *testing.T) {
			read := func(role, account string) string {
				req := httptest.NewRequest(http.MethodGet, "/v0/x", nil)
				req.SetPathValue("run_id", own.String())
				rec := httptest.NewRecorder()
				tc.get(server(t, role, account), rec, withIdentity(req, tc.id))
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d; body %s", rec.Code, rec.Body.String())
				}
				return rec.Body.String()
			}
			body := read(account.RoleMember, tc.account)
			if strings.Contains(body, hidden.String()[:8]) {
				t.Errorf("a member reads (part of) the hidden run's id: %s", body)
			}
			if got := strings.Count(body, redactedRunToken); got != tc.want {
				t.Errorf("%d ids replaced, want %d: %s", got, tc.want, body)
			}
			if !strings.Contains(read(account.RoleAdmin, ""), text) {
				t.Error("an admin doesn't get the stored text")
			}
		})
	}
	if request.Raised.Question != text || request.Raised.Options[0].Label != text {
		t.Error("the stored request was changed")
	}
}

// TestGatePrecedent_CitedRunIsChecked: a watch seat of an account can get a
// decision of a run without an account, which it may not open. The reason doesn't
// tell it that run's id. The id of the run it reads costs no lookup.
func TestGatePrecedent_CitedRunIsChecked(t *testing.T) {
	own, cited := attnID(1), attnID(3)
	f := newAttnFixture()
	f.runs.seed(own, "alpha/one", run.StateRunning, attnT0, "").AccountID = testOperatorAccountID
	f.runs.addStage(own, attnID(2), run.StageTypePlan, run.StageStateAwaitingApproval, attnT0)
	f.runs.seed(cited, "alpha/one", run.StateSucceeded, attnT0, "")
	f.audit.seeded = append(f.audit.seeded, &audit.Entry{RunID: &cited, Sequence: 70, Payload: json.RawMessage(`{"reason":"` + own.String() + " repeats " + cited.String() + `"}`)})
	row := gpRows(1)[0]
	row.RunID, row.Repo, row.ReasonSequence, row.ReasonKey = cited, "alpha/one", 70, "reason"
	cfg := f.config()
	cfg.PrecedentIndex = &fakePrecedentIndex{rows: []decisionindex.Row{row}, gate: decisionindex.GateContext{Repo: "alpha/one", StageKind: "plan"}}
	s := New(cfg)
	var loads []uuid.UUID
	seat := &watchseat.Seat{AccountID: testOperatorAccountID, Repository: "alpha/one"}
	req := withIdentity(httptest.NewRequest(http.MethodGet, "/", nil), Identity{Subject: seat.Subject(), AccountID: seat.AccountID})
	ctx := withLineageViewerProbe(withWatchSeat(req.Context(), seat), func(id uuid.UUID) { loads = append(loads, id) })
	block := s.gatePrecedentFor(ctx, f.runs.runs[own], nil, true, s.newRunLineageViewer(ctx))
	if block == nil || len(block.Items) != 1 {
		t.Fatalf("block = %+v, want one decision", block)
	}
	if got, want := block.Items[0].ReasonExcerpt, own.String()+" repeats "+redactedRunToken; got != want {
		t.Errorf("reason = %q, want %q", got, want)
	}
	if len(loads) != 1 || loads[0] != cited {
		t.Errorf("looked up %v, want only the cited run", loads)
	}
}

// TestRunIDsInReviewText_Copies covers the copies of a review point's severity
// and category: the reason of an unmet delegation condition and the keys by which
// an earlier decision matches.
func TestRunIDsInReviewText_Copies(t *testing.T) {
	hidden := uuid.MustParse("c0ffee42-0000-4000-8000-000000000005")
	own, stage, cited := attnID(1), attnID(2), attnID(3)
	text := "like " + hidden.String()
	category, _ := decisionindex.NormalizeConcernCategory(text)
	read := func(t *testing.T, role string, get func(*Server, http.ResponseWriter, *http.Request)) string {
		t.Helper()
		f := newAttnFixture()
		f.seedConcernRun(own, stage, attnID(4), "alpha/one", attnT0)
		f.runs.runs[own].WorkflowSpec = []byte(autoDriveSpecYAML)
		f.runs.addStage(own, attnID(6), run.StageTypeReview, run.StageStateAwaitingApproval, attnT0)
		f.concerns.rows[0].Severity, f.concerns.rows[0].Category = text, text
		f.runs.seed(cited, "alpha/one", run.StateSucceeded, attnT0, "")
		f.runs.seed(hidden, "beta/two", run.StateSucceeded, attnT0, "")
		row := gpRows(1)[0]
		row.RunID, row.Repo, row.StageKind, row.DecisionClass = cited, "alpha/one", "implement", decisionindex.ClassConcernWaive
		row.ConcernCategory, row.Severity = category, text
		cfg := f.config()
		cfg.AccountRoles = fakeAccountRoles{role: role}
		cfg.RepoVisibility = newFakeRepoVisibility(map[string]bool{"alpha/one": true})
		cfg.PrecedentIndex = &fakePrecedentIndex{rows: []decisionindex.Row{row}, gate: decisionindex.GateContext{Repo: "alpha/one", StageKind: "implement"}}
		req := httptest.NewRequest(http.MethodGet, "/v0/x", nil)
		req.SetPathValue("run_id", own.String())
		rec := httptest.NewRecorder()
		get(New(cfg), rec, withIdentity(req, memberIdentity()))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d; body %s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	for name, tc := range map[string]struct {
		get   func(*Server, http.ResponseWriter, *http.Request)
		texts []string
	}{
		"gate view": {(*Server).handleGetRunGateView, []string{`"concern_category":"like-%s","severity":"like %s"`}},
		"run":       {(*Server).handleGetRun, []string{`"concern_category":"like-%s","severity":"like %s"`, `the open concern's severity is like %s`}},
	} {
		t.Run(name, func(t *testing.T) {
			member, admin := read(t, account.RoleMember, tc.get), read(t, account.RoleAdmin, tc.get)
			if strings.Contains(member, hidden.String()) {
				t.Errorf("a member reads the hidden run's id: %s", member)
			}
			for _, text := range tc.texts {
				if !strings.Contains(member, strings.ReplaceAll(text, "%s", redactedRunToken)) {
					t.Errorf("no filtered %s: %s", text, member)
				}
				if !strings.Contains(admin, strings.ReplaceAll(text, "%s", hidden.String())) {
					t.Errorf("an admin doesn't get the stored %s: %s", text, admin)
				}
			}
		})
	}
}

// TestAttention_CommandsKeepTheirRunIDs: the other texts of the answer, parked
// items and requests, name more ids than the limit allows. The command of the
// last request still keeps the id of a run its reader may see.
func TestAttention_CommandsKeepTheirRunIDs(t *testing.T) {
	many := func(from int) (text string) {
		for n := range lineageTextMaxLoads + 1 {
			text += attnID(from+n).String() + " "
		}
		return text
	}
	f := newAttnFixture()
	f.seedConcernRun(attnID(1), attnID(2), attnID(3), "alpha/one", attnT0)
	f.concerns.rows[0].Note = many(100)
	visible := attnID(4)
	f.runs.seed(visible, "alpha/one", run.StateSucceeded, attnT0, "")
	cfg := f.config()
	cfg.AccountRoles = fakeAccountRoles{role: account.RoleMember}
	cfg.RepoVisibility = newFakeRepoVisibility(map[string]bool{"alpha/one": true})
	cfg.CaptainRequestDesk = captainrequest.NewDesk(nil, captainrequest.Options{})
	command := "fishhawk run status " + visible.String()
	request := func(n int64, question, command string) captainrequest.Listed {
		return captainrequest.Listed{Request: &captainrequest.Request{State: captainrequest.StateOpen, RaisedAt: crInstant, Raised: captainrequest.RaisedPayload{
			PayloadRef: captainrequest.PayloadRef{Repository: "alpha/one", Kind: captainrequest.KindAction, Number: n},
			Step:       question, Command: command,
		}}}
	}
	req := withIdentity(httptest.NewRequest(http.MethodGet, "/v0/attention", nil), memberIdentity())
	rec := httptest.NewRecorder()
	New(cfg).listAttention(rec, req, func(context.Context, captainrequest.ListParams) (captainrequest.ListResult, error) {
		return captainrequest.ListResult{AsOf: crInstant, Items: []captainrequest.Listed{
			request(1, many(200), ""), request(2, many(300), command),
		}}, nil
	})
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, command) {
		t.Errorf("status %d: the command lost its run: %s", rec.Code, body)
	}
	if !strings.Contains(body, redactedRunToken) {
		t.Error("the limit wasn't reached, so this test shows nothing")
	}
}

// TestAttention_QuestionsFilterRunIDs covers the parked questions end to end.
func TestAttention_QuestionsFilterRunIDs(t *testing.T) {
	f := newAttnFixture()
	hidden := attnID(5)
	f.runs.seed(attnID(1), "alpha/one", run.StateRunning, attnT0, "")
	f.runs.addStage(attnID(1), attnID(2), run.StageTypePlan, run.StageStateAwaitingInput, attnT0)
	f.runs.seed(hidden, "beta/two", run.StateSucceeded, attnT0, "")
	entry := attnClarificationEntry(attnID(1), attnID(2), 50, attnT0)
	entry.Payload = bytes.ReplaceAll(entry.Payload, []byte("Ship it behind a flag?"), []byte("Like "+hidden.String()+" in "+attnID(2).String()+"?"))
	f.audit.seeded = append(f.audit.seeded, entry)
	s := attnMemberServer(f, newFakeRepoVisibility(map[string]bool{"alpha/one": true}))
	got := decodeAttention(t, getAttention(t, s, memberIdentity(), ""))
	want := "Like " + redactedRunToken + " in " + attnID(2).String() + "?"
	if len(got.Items) != 1 || len(got.Items[0].Context.Questions) != 2 || got.Items[0].Context.Questions[1].Question != want {
		t.Fatalf("items = %+v, want the question %q", got.Items, want)
	}
}

// TestRunIDsInReviewText_LookupLimit: past the limit an id is replaced, and one
// warning without any id is logged for the response.
func TestRunIDsInReviewText_LookupLimit(t *testing.T) {
	var log bytes.Buffer
	cfg := newAttnFixture().config()
	cfg.Logger = slog.New(slog.NewTextHandler(&log, nil))
	v := New(cfg).newRunLineageViewer(context.Background())
	log.Reset()
	for n := range lineageTextMaxLoads + 2 {
		id := attnID(100 + n).String()
		want := id
		if n >= lineageTextMaxLoads {
			want = redactedRunToken
		}
		if got := v.projectRunIDs(id, attnID(1)); got != want {
			t.Fatalf("id %d = %q, want %q", n, got, want)
		}
	}
	if got := log.String(); strings.Count(got, "\n") != 1 || runIDPattern.MatchString(got) {
		t.Fatalf("log = %q, want one line without an id", got)
	}
}

// TestRunConcerns_ChildrenFilterRunIDs covers include_children, whose rows come
// from other runs than the one in the path, and state=all with a settled row.
func TestRunConcerns_ChildrenFilterRunIDs(t *testing.T) {
	f := newAttnFixture()
	parent, hidden := attnID(1), attnID(5)
	f.runs.seed(parent, "alpha/one", run.StateRunning, attnT0, "")
	f.seedConcernRun(attnID(2), attnID(3), attnID(4), "alpha/one", attnT0)
	f.runs.runs[attnID(2)].DecomposedFrom = &parent
	f.concerns.rows[0].Note = "like " + hidden.String()
	settled := *f.concerns.rows[0]
	settled.ID, settled.State, settled.Category, settled.TradeoffCost = attnID(6), concern.StateWaived, "like "+hidden.String(), "like "+hidden.String()
	f.concerns.rows = append(f.concerns.rows, &settled)
	f.runs.seed(hidden, "beta/two", run.StateSucceeded, attnT0, "")
	s := attnMemberServer(f, newFakeRepoVisibility(map[string]bool{"alpha/one": true}))
	read := func() (got runConcernListResponse, loads int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v0/x?include_children=true&state=all", nil)
		req.SetPathValue("run_id", parent.String())
		req = req.WithContext(withLineageViewerProbe(req.Context(), func(uuid.UUID) { loads++ }))
		rec := httptest.NewRecorder()
		s.handleListRunConcerns(rec, withIdentity(req, memberIdentity()))
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("status %d, error %v: %s", rec.Code, err, rec.Body.String())
		}
		return got, loads
	}
	got, _ := read()
	want := "like " + redactedRunToken
	if len(got.Items) != 2 || got.Items[0].ShortSummary != want || got.Items[1].ShortSummary != want || got.Items[1].Category != want || got.Items[1].TradeoffCost != want {
		t.Fatalf("items = %+v, want the child's two points without the id", got.Items)
	}
	// The child's own id is checked too, but it costs no lookup, also in a point
	// of the parent, which is read first.
	f.concerns.rows = f.concerns.rows[:1]
	own := *f.concerns.rows[0]
	own.ID, own.RunID, own.Note = attnID(7), parent, "in "+attnID(2).String()
	f.concerns.rows = append(f.concerns.rows, &own)
	f.concerns.rows[0].Note = "in " + attnID(2).String()
	for other, want := range map[string]string{"": f.concerns.rows[0].Note, "other": "in " + redactedRunToken} {
		f.runs.runs[attnID(2)].AccountID = other
		got, loads := read()
		if len(got.Items) != 2 || got.Items[0].ShortSummary != want || got.Items[1].ShortSummary != want || loads != 0 {
			t.Errorf("account %q: %+v after %d lookups, want %q twice after none", other, got.Items, loads, want)
		}
	}
}

// TestGateView_CrewTextFiltersRunIDs covers the consults and the open crew
// messages. Both are shortened, so the ids sit across the cut as well.
func TestGateView_CrewTextFiltersRunIDs(t *testing.T) {
	f := newCrewPG(t)
	runID, hidden := f.seedRun(t, run.StageTypePlan), uuid.New()
	late := uuid.New()  // only a consult names it
	shown := uuid.New() // only the crew message names it
	stage := f.stageOf(t, runID)
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO runs (id, repo, workflow_id, workflow_sha, trigger_source, state, runner_kind)
		VALUES ($1, 'beta/two', 'feature_change', 'sha', 'cli', 'running', 'local')`, hidden); err != nil {
		t.Fatal(err)
	}
	text := "like " + hidden.String() + " in " + stage.String() + " "
	want := "like " + redactedRunToken + " in " + stage.String() + " "
	// The last id starts inside the part that is kept and ends after it.
	across := func(limit int) string {
		return text + strings.Repeat("x", limit-10-len(text)) + hidden.String()
	}
	long := across(gateViewConsultTextCap)
	message := across(prompt.MaxCrewMessageBytes - len("| summary: "))
	f.withResponders(t, map[crewmessage.Role]CrewResponder{crewmessage.RoleHistorian: &fakeResponder{
		answer: CrewConsultAnswer{Summary: long, Evidence: []crewmessage.EvidenceReference{
			{Kind: crewmessage.EvidenceRun, Ref: hidden.String()}, {Kind: crewmessage.EvidenceStage, Ref: stage.String()},
			{Kind: crewmessage.EvidenceStage, Ref: late.String()},
		}},
		seen: make(chan CrewConsultRequest, 1),
	}})
	sent := f.send(t, consultDoc("historian", runAnchor(runID), `{"question":"`+long+`"}`),
		runBound(runID, "mcp:read", scopeWriteMessages))
	f.awaitState(t, sent.SentSequence, 10*time.Second)
	doc := crewDoc("finding", "", "architect", runAnchor(runID), `{"summary":"`+message+`","severity":"high"}`)
	doc = strings.TrimSuffix(doc, "}") + `,"evidence":[{"kind":"run","ref":"` + hidden.String() + `"},{"kind":"stage","ref":"` + shown.String() + `"}` +
		strings.Repeat(`,{"kind":"stage","ref":"`+stage.String()+`"}`, prompt.MaxCrewMessageEvidenceRefs-2) +
		`,{"kind":"stage","ref":"` + uuid.NewString() + `"}]}` // the rendering leaves the last one out
	f.send(t, doc, operator("write:stages"))

	s := crewGateServer(f, f.audit)
	s.cfg.RepoVisibility = newFakeRepoVisibility(map[string]bool{"kuhlman-labs/fishhawk": true})
	read := func(role string) (gateViewResponse, string) {
		t.Helper()
		s.cfg.AccountRoles = fakeAccountRoles{role: role}
		w := callGateView(s, runID, "", memberIdentity())
		resp := decodeGateView(t, w)
		if len(resp.Consults) != 1 || !resp.Consults[0].Answered || len(resp.CrewMessages) != 1 {
			t.Fatalf("%s: consults %+v, messages %+v; want one of each", role, resp.Consults, resp.CrewMessages)
		}
		return resp, w.Body.String()
	}
	resp, body := read("member")
	if strings.Contains(body, hidden.String()[:8]) {
		t.Errorf("a member reads (part of) the hidden run's id: %s", body)
	}
	c := resp.Consults[0]
	for name, got := range map[string]string{
		"question": c.Question, "answer": c.AnswerSummary, "message": resp.CrewMessages[0].Rendered,
	} {
		if !strings.Contains(got, strings.TrimSpace(want)) {
			t.Errorf("%s = %q, want it to contain %q", name, got, want)
		}
	}
	if got := strings.Join(c.CitedEntryRefs, " "); got != "run:"+redactedRunToken+" stage:"+stage.String()+" stage:"+late.String() {
		t.Errorf("cited refs = %q", got)
	}
	if !strings.Contains(resp.CrewMessages[0].Rendered, "run:"+redactedRunToken) {
		t.Errorf("the message's reference is missing: %q", resp.CrewMessages[0].Rendered)
	}
	resp, _ = read("admin")
	c = resp.Consults[0]
	if full := gateViewExcerpt(long); c.Question != full || c.AnswerSummary != full ||
		c.CitedEntryRefs[0] != "run:"+hidden.String() || !strings.Contains(resp.CrewMessages[0].Rendered, strings.TrimSpace(text)) {
		t.Errorf("an admin doesn't get the stored text: %+v", resp.Consults)
	}

	// The agent under review writes the consults, so they can't use up the
	// lookups of anything else.
	point := uuid.New()
	concerns := newFakeConcernRepo()
	concerns.rows = append(concerns.rows, &concern.Concern{
		ID: uuid.New(), RunID: runID, StageID: stage, StageKind: concern.StageKindPlan, Note: "see " + point.String(), State: concern.StateRaised,
	})
	s.cfg.ConcernRepo = concerns
	lookups := func(s *Server) (loads []uuid.UUID) {
		req := httptest.NewRequest(http.MethodGet, "/v0/x", nil)
		req.SetPathValue("run_id", runID.String())
		req = withIdentity(req, memberIdentity())
		s.handleGetRunGateView(httptest.NewRecorder(), req.WithContext(withLineageViewerProbe(req.Context(), func(id uuid.UUID) { loads = append(loads, id) })))
		return loads
	}
	if got, want := lookups(s), []uuid.UUID{point, hidden, stage, shown, late}; !slices.Equal(got, want) {
		t.Errorf("looked up %v, want %v: the review point's first, the consult's last and not the reference left out", got, want)
	}
	// A block that is given up, because one of its documents can't be read, costs
	// no lookup.
	bad := seedCrewMail(t, f, runID, crewmessage.TypeNotice, crewmessage.RolePlanner, "unreadable")
	s.cfg.AuditRepo = &deliveryAuditRepo{Repository: f.audit, tamper: map[int64]bool{bad: true}}
	if got := lookups(s); slices.Contains(got, shown) || !slices.Contains(got, late) {
		t.Errorf("looked up %v, want the consult's %s and not the dropped message's %s", got, late, shown)
	}
}

// TestRunIDsInReviewText_LookupOrder: what a decision needs most is looked up
// first, whatever else the answer shows.
func TestRunIDsInReviewText_LookupOrder(t *testing.T) {
	f := newAttnFixture()
	s := attnMemberServer(f, newFakeRepoVisibility(nil))
	id := func(n int) string { return attnID(n).String() }
	order := func(project func(*runLineageViewer)) (got []uuid.UUID) {
		req := withIdentity(httptest.NewRequest(http.MethodGet, "/", nil), memberIdentity())
		project(s.newRunLineageViewer(withLineageViewerProbe(req.Context(), func(id uuid.UUID) { got = append(got, id) })))
		return got
	}
	want := func(name string, got []uuid.UUID, n int) {
		t.Helper()
		var ids []uuid.UUID
		for i := range n {
			ids = append(ids, attnID(10+i))
		}
		if !slices.Equal(got, ids) {
			t.Errorf("%s: looked up %v, want %v", name, got, ids)
		}
	}
	want("gate view", order(func(v *runLineageViewer) {
		v.projectGateView(&gateViewResponse{
			Open: []gateViewConcern{
				{Note: id(10), Resolutions: []gateViewResolution{{Note: id(12)}}, WaiveProposal: &waiveProposalView{Reason: id(14)}},
				{Note: id(11), Resolutions: []gateViewResolution{{Note: id(13)}}, WaiveProposal: &waiveProposalView{Reason: id(15)}},
			},
			Settled: []gateViewSettledConcern{{Note: id(16)}},
		})
	}), 7)
	list := func(context.Context, captainrequest.ListParams) (captainrequest.ListResult, error) {
		return captainrequest.ListResult{AsOf: crInstant, Items: []captainrequest.Listed{{Request: &captainrequest.Request{
			State: captainrequest.StateOpen, RaisedAt: crInstant, Raised: captainrequest.RaisedPayload{
				PayloadRef: captainrequest.PayloadRef{Repository: "alpha/one", Kind: captainrequest.KindAction, Number: 7},
				Command:    "show " + id(10), Step: id(12), Detail: id(14), Topic: id(13),
			}}}}}, nil
	}
	token := memberIdentity()
	token.SessionID, token.TokenID, token.Scopes = "", "tok", []string{scopeGateViewRead}
	for name, shown := range map[string]struct {
		id Identity
		n  int
	}{"session": {memberIdentity(), 5}, "token": {token, 3}} { // a token isn't shown the topic and the detail
		f := newAttnFixture()
		f.seedConcernRun(attnID(1), attnID(2), attnID(3), "alpha/one", attnT0)
		// The reviewer's note comes before the request's step.
		f.concerns.rows[0].Note = id(11)
		cfg := f.config()
		cfg.AccountRoles, cfg.RepoVisibility = fakeAccountRoles{role: account.RoleMember}, newFakeRepoVisibility(map[string]bool{"alpha/one": true})
		cfg.CaptainRequestDesk = captainrequest.NewDesk(nil, captainrequest.Options{})
		var got []uuid.UUID
		req := withIdentity(httptest.NewRequest(http.MethodGet, "/v0/attention", nil), shown.id)
		rec := httptest.NewRecorder()
		New(cfg).listAttention(rec, req.WithContext(withLineageViewerProbe(req.Context(), func(id uuid.UUID) { got = append(got, id) })), list)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", name, rec.Code, rec.Body.String())
		}
		want(name, got, shown.n)
	}
	want("attention", order(func(v *runLineageViewer) {
		items := []attentionItem{
			{RunID: id(1), Context: attentionContext{Reason: id(12)}},
			{RunID: id(1), Context: attentionContext{Note: id(10), DisputeReasons: []string{id(11)}}},
		}
		v.projectAttentionPoints(items)
		for i := range items {
			v.projectAttention(&items[i])
		}
	}), 3)
}

// TestProjectRunIDs_Overlap: the last digits of one id can be the first of the
// next. A hidden run's id is replaced there too.
func TestProjectRunIDs_Overlap(t *testing.T) {
	f := newAttnFixture()
	hidden, other := uuid.MustParse("c0ffee42-0000-4000-8000-0000deadbeef"), uuid.MustParse("deadbeef-0000-4000-8000-000000000005")
	f.runs.seed(hidden, "beta/two", run.StateSucceeded, attnT0, "")
	s := attnMemberServer(f, newFakeRepoVisibility(map[string]bool{"alpha/one": true}))
	project := func(text string) string {
		v := s.newRunLineageViewer(withIdentity(httptest.NewRequest(http.MethodGet, "/", nil), memberIdentity()).Context())
		return v.projectRunIDs(text, attnID(1))
	}
	const before, after = "see 11111111-2222-4333-8444-5555", "-0000-4000-8000-000000000005 end"
	if got, want := project(before+hidden.String()+" end"), before+redactedRunToken+" end"; got != want {
		t.Errorf("after an unknown id: %q, want %q", got, want)
	}
	if got, want := project("see "+hidden.String()+after), "see "+redactedRunToken+after; got != want {
		t.Errorf("before an unknown id: %q, want %q", got, want)
	}
	f.runs.seed(other, "beta/two", run.StateSucceeded, attnT0, "")
	if got, want := project("see "+hidden.String()+after), "see "+redactedRunToken+" end"; got != want {
		t.Errorf("two hidden ids: %q, want %q", got, want)
	}
}

// TestProjectRunIDs_FailedCheckRunsOnce: an id is checked once per response,
// also when the check fails.
func TestProjectRunIDs_FailedCheckRunsOnce(t *testing.T) {
	f := newAttnFixture()
	f.runs.seed(attnID(5), "beta/two", run.StateSucceeded, attnT0, "")
	visibility := newFakeRepoVisibility(nil)
	visibility.err = errors.New("offline")
	v := attnMemberServer(f, visibility).newRunLineageViewer(withIdentity(httptest.NewRequest(http.MethodGet, "/", nil), memberIdentity()).Context())
	for range 2 {
		if got := v.projectRunIDs(strings.Repeat(attnID(5).String()+" ", 3), attnID(1)); got != strings.Repeat(redactedRunToken+" ", 3) {
			t.Errorf("text = %q", got)
		}
	}
	if len(visibility.calls) != 1 {
		t.Errorf("%d visibility checks, want 1", len(visibility.calls))
	}
}

// TestRunIDsInReviewText_OnlyShownTextCosts: the settled points before an open
// one name more ids than the limit allows, and the open one's id still stays.
func TestRunIDsInReviewText_OnlyShownTextCosts(t *testing.T) {
	for name, get := range map[string]func(*Server, http.ResponseWriter, *http.Request){
		"concerns": (*Server).handleListRunConcerns, "run": (*Server).handleGetRun, "attention": (*Server).handleListAttention,
	} {
		t.Run(name, func(t *testing.T) {
			f := newAttnFixture()
			f.seedConcernRun(attnID(1), attnID(2), attnID(3), "alpha/one", attnT0)
			open := f.concerns.rows[0]
			open.Note = "keeps " + attnID(999).String()
			f.concerns.rows = nil
			for n := range lineageTextMaxLoads + 1 {
				settled := *open
				settled.ID, settled.State = attnID(100+n), concern.StateWaived
				settled.Note = "settled " + attnID(200+n).String()
				f.concerns.rows = append(f.concerns.rows, &settled)
			}
			f.concerns.rows = append(f.concerns.rows, open)
			query := "/v0/x?state=open"
			if name == "run" {
				// This answer leaves the tradeoff cost out.
				for n := range lineageTextMaxLoads + 1 {
					open.TradeoffCost += " " + attnID(400+n).String()
				}
			}
			if name == "attention" {
				// A second item, cut by the limit, whose text would use it up.
				query = "/v0/x?limit=1"
				f.seedConcernRun(attnID(4), attnID(5), attnID(6), "alpha/one", attnT0.Add(time.Hour))
				last := f.concerns.rows[len(f.concerns.rows)-1]
				for n := range lineageTextMaxLoads + 1 {
					last.Note += " " + attnID(300+n).String()
				}
			}
			req := httptest.NewRequest(http.MethodGet, query, nil)
			req.SetPathValue("run_id", attnID(1).String())
			loads := 0
			req = req.WithContext(withLineageViewerProbe(req.Context(), func(uuid.UUID) { loads++ }))
			rec := httptest.NewRecorder()
			get(attnMemberServer(f, newFakeRepoVisibility(map[string]bool{"alpha/one": true})), rec, withIdentity(req, memberIdentity()))
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), open.Note) {
				t.Errorf("status %d: the shown id was replaced: %s", rec.Code, rec.Body.String())
			}
			if loads != 1 {
				t.Errorf("%d lookups, want one for the one id shown", loads)
			}
		})
	}
}
