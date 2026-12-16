package localrunnere2e_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v3"

	"github.com/kuhlman-labs/fishhawk/backend/internal/approval"
	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/bundle"
	runpkg "github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/signing"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
	"github.com/kuhlman-labs/fishhawk/backend/internal/timescale"
	"github.com/kuhlman-labs/fishhawk/backend/internal/tracestore"
)

type object = map[string]any

func mustOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func encode(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	mustOK(t, err)
	return b
}

func decode(t *testing.T, b []byte) object {
	t.Helper()
	var v object
	mustOK(t, json.Unmarshal(b, &v))
	return v
}

func digest(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

// Compare JSON semantically, including absent vs null vs an empty array.
func fields(t *testing.T, where string, got, want object) {
	t.Helper()
	for k, v := range want {
		actual, present := got[k]
		gotJSON, wantJSON := encode(t, actual), encode(t, v)
		if !present || !bytes.Equal(gotJSON, wantJSON) {
			t.Errorf("%s.%s present=%t got %.512s, want %.512s", where, k, present, gotJSON, wantJSON)
		}
	}
}

func absent(t *testing.T, where string, got object, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if _, ok := got[key]; ok {
			t.Errorf("%s: unexpected %s", where, key)
		}
	}
}

type exchange struct {
	path, signature string
	query           url.Values
	body, response  []byte
	status          int
	public          ed25519.PublicKey
}

type acceptanceRecorder struct {
	inside       func(http.Handler) http.Handler // optional size responder before the real handler
	healthChecks int
	mu           sync.Mutex
	exchanges    []exchange
}

type recordingWriter struct {
	http.ResponseWriter
	status int
	out    bytes.Buffer
}

func (w *recordingWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *recordingWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.out.Write(b[:n])
	return n, err
}

// Allowlist endpoints before touching either body. In particular the key
// issuance and installation-token endpoints never pass through the recorder.
func (rec *acceptanceRecorder) wrap(next http.Handler, keys signing.Repository) http.Handler {
	if rec.inside != nil {
		next = rec.inside(next)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.URL.Path == "/healthz" {
			rec.mu.Lock()
			rec.healthChecks++
			rec.mu.Unlock()
		}
		parts := strings.SplitN(r.URL.Path, "/", 5)
		if len(parts) != 5 || parts[1] != "v0" {
			next.ServeHTTP(w, r)
			return
		}
		name := parts[4]
		post := r.Method == "POST" && parts[2] == "runs" && slices.Contains([]string{"trace", "acceptance", "acceptance/transcript", "pull-request"}, name)
		prompt := r.Method == "GET" && parts[2] == "stages" && name == "prompt"
		if !post && !prompt {
			next.ServeHTTP(w, r)
			return
		}
		x := exchange{path: r.URL.Path, query: r.URL.Query(), signature: r.Header.Get("X-Fishhawk-Signature")}
		if post {
			// A size responder can reject by Content-Length without reading.
			// Capture the exact signed bytes even on that first attempt.
			var err error
			x.body, err = io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(x.body))
			if key, err := keys.Get(r.Context(), uuid.MustParse(parts[3])); err == nil {
				x.public = key.PublicKey
			}
		}
		rw := &recordingWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(rw, r)
		x.response, x.status = rw.out.Bytes(), rw.status
		rec.mu.Lock()
		rec.exchanges = append(rec.exchanges, x)
		rec.mu.Unlock()
	})
}

type healthReply struct {
	status int
	body   string
}

func verifiedHead(head string) healthReply {
	return healthReply{200, fmt.Sprintf(`{"git_sha":%q}`, head)}
}

// The last programmed reply repeats. Each observed HTTP request advances
// the sequence once, independently of TLS handshake failures.
type acceptanceTarget struct {
	*httptest.Server
	mu               sync.Mutex
	replies, history []healthReply
	changed          chan struct{}
}

func newAcceptanceTarget(t *testing.T, replies ...healthReply) *acceptanceTarget {
	target := &acceptanceTarget{replies: replies, changed: make(chan struct{})}
	target.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/healthz" {
			t.Errorf("unexpected probe: %s %s", r.Method, r.URL.Path)
		}
		target.mu.Lock()
		defer target.mu.Unlock()
		reply := target.replies[0]
		if len(target.replies) > 1 {
			target.replies = target.replies[1:]
		}
		w.WriteHeader(reply.status)
		_, _ = io.WriteString(w, reply.body)
		target.history = append(target.history, reply)
		close(target.changed)
		target.changed = make(chan struct{})
	}))
	t.Cleanup(target.Close)
	return target
}

func (p *acceptanceTarget) serve(replies ...healthReply) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.replies = replies
}

func (p *acceptanceTarget) samples() []healthReply {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.history)
}

func (p *acceptanceTarget) wait(ctx context.Context, n int) error {
	for {
		p.mu.Lock()
		have, ch := len(p.history), p.changed
		p.mu.Unlock()
		if have >= n {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("health requests %d, waiting for %d: %w", have, n, ctx.Err())
		case <-ch:
		}
	}
}

type acceptanceCase struct {
	repo                                       *acceptanceRepo
	noTarget, alternate                        bool
	nonblocking, retireCriterion, addCriterion bool
	body, transcript                           string
	keyedFile                                  bool
	initial                                    []healthReply
	ready                                      func(context.Context, *acceptanceTarget, func()) error
	helperArgs                                 []string // compiled test selection and prefix before the runner flags
	insideRecorder                             func(http.Handler) http.Handler
}

type acceptanceRepo struct {
	dir, home, head, origin string
	env                     []string
	corpus                  bool
}

const (
	priorPath     = "acceptance/scenarios/issue-7/crit-c.yaml"
	addedPath     = "acceptance/scenarios/issue-101/run-readable.yaml"
	ledgerPath    = "acceptance/scenarios/retired.yaml"
	runBranch     = "fishhawk/run-x"
	priorScenario = `id: scenario:issue-7/crit-c
statement: Previously recorded widget lookup
steps: GET /widgets/7
assertions:
  expected: widget seven
  observed_at_record: widget seven
origin:
  issue: 7
  pr: 700
  run_id: 00000000-0000-4000-8000-000000000007
  head_sha: abcdef1234567890abcdef1234567890abcdef12
  recorded_at: 2026-01-01T00:00:00Z
`
)

func (r *acceptanceRepo) git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(30*time.Second))
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env = dir, r.env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, stderr.String())
	}
	return strings.TrimSuffix(string(out), "\n")
}

func newAcceptanceRepo(t *testing.T, corpus, retirement bool) *acceptanceRepo {
	t.Helper()
	r := &acceptanceRepo{dir: t.TempDir(), home: t.TempDir(), corpus: corpus}
	config := filepath.Join(r.home, "gitconfig")
	mustOK(t, os.WriteFile(config, []byte(`[maintenance]
	auto = false
[core]
	hooksPath = /dev/null
[commit]
	gpgsign = false
[credential]
	helper =
`), 0600))
	r.env = []string{"PATH=/usr/bin:/bin", "HOME=" + r.home, "TMPDIR=" + t.TempDir(),
		"GIT_CONFIG_GLOBAL=" + config, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=file",
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_AUTHOR_DATE=2026-01-02T00:00:00Z", "GIT_COMMITTER_DATE=2026-01-02T00:00:00Z"}
	gitRepoInitEnv(t, r.dir, r.env)
	if corpus {
		r.git(t, r.dir, "switch", "-c", runBranch)
		path := filepath.Join(r.dir, priorPath)
		mustOK(t, os.MkdirAll(filepath.Dir(path), 0700))
		mustOK(t, os.WriteFile(path, []byte(priorScenario), 0600))
		r.git(t, r.dir, "add", priorPath)
		r.git(t, r.dir, "commit", "-m", "Record previous widget lookup")
	}
	r.head = r.git(t, r.dir, "rev-parse", "HEAD")
	if retirement {
		r.origin = filepath.Join(r.home, "origin.git")
		r.git(t, r.dir, "init", "--bare", "--initial-branch=main", r.origin)
		r.git(t, r.dir, "push", r.origin, "main", runBranch)
		if r.git(t, r.origin, "rev-parse", runBranch) != r.head || r.git(t, r.origin, "rev-parse", "main") != r.git(t, r.dir, "rev-parse", "main") ||
			r.git(t, r.origin, "ls-tree", "-r", "--name-only", r.head) != "README.md\n"+priorPath {
			t.Fatal("unexpected starting refs or tree in bare origin")
		}
	}
	return r
}

// Build once per suite, from the workspace (never the candidate). The gate
// provides an offline module input. Keep build caches private to this suite.
type acceptanceSuite struct {
	dir, src, cli, helper string
}

var pkgSrcDir = mustGetwd()

func mustGetwd() string {
	dir, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	return dir
}

func newAcceptanceSuite(t *testing.T) *acceptanceSuite {
	return &acceptanceSuite{dir: t.TempDir(), src: filepath.Join(pkgSrcDir, "../../../../runner/cmd/fishhawk-runner")}
}

func (s *acceptanceSuite) binary(t *testing.T, helper bool) string {
	t.Helper()
	dst, cmdArgs := &s.cli, []string{"build"}
	if helper {
		dst, cmdArgs = &s.helper, []string{"test", "-c"}
	}
	if *dst != "" {
		return *dst
	}
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(8*time.Minute))
	defer cancel()

	// Resolve both the selected Go installation and its effective module
	// directory before replacing HOME. A host can supply GOMODCACHE or
	// select it via GOPATH / go env. The gate supplies it explicitly.
	probe := exec.CommandContext(ctx, "go", "env", "-json", "GOROOT", "GOMODCACHE")
	probe.Dir = s.src
	probe.Env = []string{"GOPROXY=off", "GOTOOLCHAIN=" + runtime.Version(), "GOFLAGS=-trimpath"}
	for _, key := range []string{"PATH", "HOME", "GOPATH", "GOMODCACHE", "GOENV", "XDG_CONFIG_HOME"} {
		if value, ok := os.LookupEnv(key); ok {
			probe.Env = append(probe.Env, key+"="+value)
		}
	}
	var env struct{ GOROOT, GOMODCACHE string }
	var diagnostics bytes.Buffer
	probe.Stderr = &diagnostics
	out, err := probe.Output()
	if err != nil {
		t.Fatalf("resolve offline Go inputs: %v: %s", err, diagnostics.String())
	}
	mustOK(t, json.Unmarshal(out, &env))
	path := filepath.Join(s.dir, "runner-"+cmdArgs[0])
	const pkg = "github.com/kuhlman-labs/fishhawk/runner/cmd/fishhawk-runner"
	// go test -c links the package under its import path, with a generated main.
	symbol := "main"
	if helper {
		symbol = pkg
	}
	linked := path + ".linked"
	cmdArgs = append(cmdArgs, "-ldflags", "-X '"+symbol+".legacyAcceptanceVerdictPath="+path+".json'", "-o", linked, pkg)
	cmd := exec.CommandContext(ctx, filepath.Join(env.GOROOT, "bin", "go"), cmdArgs...)
	cmd.Dir = s.src
	cmd.Env = []string{"HOME=" + s.dir, "TMPDIR=" + s.dir, "PATH=" + filepath.Dir(cmd.Path) + ":/usr/bin:/bin",
		"GOENV=off", "GOTOOLCHAIN=local", "GOFLAGS=-trimpath", "GOPROXY=off", "GOMODCACHE=" + env.GOMODCACHE,
		"GOCACHE=" + filepath.Join(s.dir, "build"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=file"}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %v\n%s", cmdArgs, err, out)
	}
	// A misspelled -X symbol silently succeeds. With -trimpath this
	// unique path is present only when linked into the executable.
	// Fail before launching a binary that could sweep the host path.
	image, err := os.ReadFile(linked)
	mustOK(t, err)
	if !bytes.Contains(image, []byte(path+".json")) {
		t.Fatal("private legacy verdict missing from linked runner")
	}
	// Install the checked bytes directly into the suite's private directory.
	mustOK(t, os.WriteFile(path, image, 0700))
	*dst = path
	return path
}

const (
	readStatement = "A widget run is readable"
	listStatement = "The widget stages are listed"
	addStatement  = "A widget label is displayed"
)

type acceptanceResult struct {
	hosts                  []string
	fx                     *localRunnerFixture
	runID, stageID, planID uuid.UUID
	head                   string
	retired                []object
	prompt, stderr         string
	exit                   int
	probes, decoy          []healthReply
	wire                   []exchange
	artifacts              []*artifact.Artifact
	audits                 map[string][]*audit.Entry
	httpAudit              map[string][]object
	traces                 map[string][]bundle.Line
	remote                 *branchSnapshot
}

func seedAcceptance(t *testing.T, fx *localRunnerFixture, c acceptanceCase, hosts []string) *acceptanceResult {
	t.Helper()
	workflow := `version: "2"
workflows:
  feature_change:
    stages:
      - id: plan
        type: plan
        executor: {agent: claude-code}
        produces: [{artifact: plan, schema: standard_v1}]
      - id: implement
        type: implement
        executor: {agent: claude-code}
        produces: [{artifact: pull_request}]
      - id: acceptance
        type: acceptance
        executor: {agent: claude-code}
        produces: [{artifact: acceptance}]
`
	if len(hosts) > 0 {
		workflow += "        target: {provisioner: none}\n        egress:\n          target_hosts: " + string(encode(t, hosts)) + "\n"
	}
	parsed, err := spec.ParseBytes([]byte(workflow))
	mustOK(t, err)
	mustOK(t, spec.Validate(parsed))
	ctx := t.Context()
	retirement := c.repo.origin != ""
	p := runpkg.CreateRunParams{Repo: "acme/widgets", WorkflowID: "feature_change", WorkflowSHA: digest([]byte(workflow)),
		TriggerSource: runpkg.TriggerCLI, RunnerKind: runpkg.RunnerKindLocal, WorkflowSpec: []byte(workflow)}
	if retirement {
		ref := "issue:101"
		p.TriggerRef = &ref
		p.IssueContext = &runpkg.IssueContext{Title: "Widget runs", Body: "Display widget runs", Number: 101, URL: "https://github.com/acme/widgets/issues/101"}
	}
	r, err := fx.runRepo.CreateRun(ctx, p)
	mustOK(t, err)
	_, err = fx.runRepo.TransitionRun(ctx, r.ID, runpkg.StateRunning)
	mustOK(t, err)
	res := &acceptanceResult{fx: fx, runID: r.ID, head: c.repo.head}
	transition := func(id uuid.UUID, state runpkg.StageState) {
		_, err := fx.runRepo.TransitionStage(ctx, id, state, nil)
		mustOK(t, err)
	}
	stage := func(n int, kind runpkg.StageType) uuid.UUID {
		st, err := fx.runRepo.CreateStage(ctx, runpkg.CreateStageParams{RunID: r.ID, Sequence: n, Type: kind, ExecutorKind: runpkg.ExecutorAgent,
			ExecutorRef: "claude-code", RequiresApproval: kind == runpkg.StageTypePlan})
		mustOK(t, err)
		transition(st.ID, runpkg.StageStateDispatched)
		if kind != runpkg.StageTypeAcceptance {
			transition(st.ID, runpkg.StageStateRunning)
		}
		return st.ID
	}
	record := func(id uuid.UUID, category string, payload object) {
		_, err := fx.auditRepo.AppendChained(ctx, audit.ChainAppendParams{RunID: r.ID, StageID: &id, Category: category, Timestamp: time.Now().UTC(), Payload: encode(t, payload)})
		mustOK(t, err)
	}
	save := func(id uuid.UUID, kind artifact.Kind, body object, schema *string) {
		raw := encode(t, body)
		_, err := fx.artifactRepo.Create(ctx, artifact.CreateParams{StageID: id, Kind: kind, Content: raw, ContentHash: digest(raw), SchemaVersion: schema})
		mustOK(t, err)
	}
	plan := stage(1, runpkg.StageTypePlan)
	doc := decode(t, cannedPlanJSON(t))
	doc["ticket_reference"] = object{"type": "github_issue", "id": "acme/widgets#101", "url": "https://github.com/acme/widgets/issues/101"}
	criteria := []object{{"id": "run-readable", "statement": readStatement, "source": "explicit", "source_ref": "run", "blocking": true}}
	if !retirement {
		criteria = append(criteria, object{"id": "stages-listed", "statement": listStatement, "source": "explicit", "source_ref": "stages", "blocking": !c.nonblocking})
	}
	doc["verification"].(object)["acceptance_criteria"] = criteria
	schema := "standard_v1"
	save(plan, artifact.KindPlan, doc, &schema)
	transition(plan, runpkg.StageStateAwaitingApproval)
	_, err = fx.approvalRepo.Submit(ctx, approval.SubmitParams{StageID: plan, ApproverSubject: "reviewer", Decision: approval.DecisionApprove, Surface: approval.SurfaceCLI})
	mustOK(t, err)
	approved := object{"decision": "approve"}
	var changes []object
	if c.retireCriterion {
		changes = append(changes, object{"action": "retire", "id": "run-readable", "reason": "No longer exposed"})
	}
	if c.addCriterion {
		changes = append(changes, object{"action": "add", "id": "label-visible", "statement": addStatement, "reason": "Review requested label coverage"})
	}
	if len(changes) > 0 {
		approved["amend_acceptance_criteria"] = changes
	}
	if retirement {
		res.retired = []object{{"id": "scenario:issue-7/crit-c", "reason": "Widget lookup was replaced", "run_id": r.ID.String(), "pr": 742, "retired_at": "2026-09-12T00:00:00Z"}}
		approved["retired_scenarios"] = res.retired
	}
	record(plan, "approval_submitted", approved)
	transition(plan, runpkg.StageStateSucceeded)
	impl := stage(2, runpkg.StageTypeImplement)
	pr := object{"pr_number": 742, "pr_url": "https://github.com/acme/widgets/pull/742", "head_sha": res.head}
	if retirement {
		pr["branch"] = runBranch
	}
	save(impl, artifact.KindPullRequest, pr, nil)
	record(impl, "pull_request_opened", pr)
	transition(impl, runpkg.StageStateSucceeded)
	res.planID = plan
	res.stageID = stage(3, runpkg.StageTypeAcceptance)
	record(res.stageID, "acceptance_dispatched", object{"head_sha": res.head})
	return res
}

// Use files for the full literal input, including duplicate JSON keys and
// payloads too large for argv. The runner scrubs arbitrary environment keys.
func acceptanceShim(t *testing.T, c acceptanceCase, res *acceptanceResult) string {
	t.Helper()
	key := res.runID.String() + "-" + res.stageID.String() + ".json"
	verdict := "/tmp/fishhawk-acceptance-" + key
	transcript := "/tmp/fishhawk-acceptance-transcript-" + key
	t.Cleanup(func() { _ = os.Remove(verdict); _ = os.Remove(transcript) })
	end := `printf '{"type":"result","structured_output":'
cat "$dir/body"
printf '}\n'
`
	if c.keyedFile {
		end = fmt.Sprintf("cat \"$dir/body\" > %s\nprintf '{\"type\":\"result\"}\\n'\n", verdict)
	}
	if c.transcript != "" {
		end = "cat \"$dir/transcript\" > " + transcript + "\n" + end
	}
	dir := writeClaudeShim(t, `set -eu
dir=${0%/*}
while [ "$1" != "-p" ]; do shift; done
printf '%s' "$2" > "$dir/prompt"
: > "$dir/ready"
while [ ! -e "$dir/release" ]; do sleep 0.02; done
`+end)
	mustOK(t, os.WriteFile(filepath.Join(dir, "body"), []byte(c.body), 0600))
	mustOK(t, os.WriteFile(filepath.Join(dir, "transcript"), []byte(c.transcript), 0600))
	return dir
}

// The deadline releases a waiting shim even if the expected probe never
// arrives. Calling the returned function synchronizes with any rescue.
func shimRelease(ctx context.Context, dir string) func() error {
	release := sync.OnceValue(func() error { return os.WriteFile(filepath.Join(dir, "release"), nil, 0600) })
	context.AfterFunc(ctx, func() { _ = release() })
	return release
}

// run expects normal completion and delivery. Fault and rebound cases
// can use invoke directly and inspect every attempt before checking success.
func (s *acceptanceSuite) run(t *testing.T, c acceptanceCase) *acceptanceResult {
	t.Helper()
	r := s.invoke(t, c)
	r.checkSuccess(t, c, 1)
	return r
}

func (s *acceptanceSuite) invoke(t *testing.T, c acceptanceCase) *acceptanceResult {
	t.Helper()
	if c.repo.origin != "" && len(c.helperArgs) == 0 {
		c.helperArgs = []string{"-test.run=^TestHelperProcessAcceptanceRetirement$", "--", "local-runner-retirement"}
	}
	helper := len(c.helperArgs) != 0
	bin := s.binary(t, helper)
	legacy := bin + ".json"
	sentinel := filepath.Join(s.dir, "fishhawk-acceptance.json")
	mustOK(t, os.WriteFile(legacy, []byte("stale"), 0600))
	mustOK(t, os.WriteFile(sentinel, []byte("untouched"), 0600))
	rec := &acceptanceRecorder{inside: c.insideRecorder}
	fx := newLocalRunnerBackend(t, false, rec)
	if len(c.initial) == 0 {
		c.initial = []healthReply{verifiedHead(c.repo.head)}
	}
	target, decoy := newAcceptanceTarget(t, c.initial...), newAcceptanceTarget(t, healthReply{503, "decoy"})
	first, second := target, decoy
	if c.alternate {
		first, second = second, first
		first.serve(c.initial...)
		second.serve(healthReply{503, "decoy"})
	}
	hosts := []string{first.Listener.Addr().String(), second.Listener.Addr().String()}
	if c.noTarget {
		hosts = nil
	}
	res := seedAcceptance(t, fx, c, hosts)
	res.hosts = hosts
	dir := acceptanceShim(t, c, res)
	args := []string{"--run-id", res.runID.String(), "--stage-id", res.stageID.String(), "--backend-url", fx.url, "--working-dir", c.repo.dir,
		"--agent", "claude-code", "--workflow", "feature_change", "--stage", "acceptance", "--fetch-prompt", "--upload-trace"}
	args = append(slices.Clone(c.helperArgs), args...)
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(90*time.Second))
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = c.repo.dir
	if helper {
		cmd.Dir = s.src
	}
	cmd.Env = append(slices.Clone(c.repo.env), "PATH="+dir+":/usr/bin:/bin")
	var stderr, stdout bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = timescale.D(5 * time.Second)
	mustOK(t, cmd.Start())
	done := make(chan struct{})
	var runErr error
	go func() { runErr = cmd.Wait(); close(done) }()
	readyCtx, stop := context.WithTimeout(ctx, timescale.D(45*time.Second))
	defer stop()
	unblock := shimRelease(readyCtx, dir)
	release := func() {
		if err := unblock(); err != nil {
			t.Errorf("release shim: %v", err)
		}
	}
	defer func() { release(); <-done }()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	var readyErr error
waiting:
	for {
		select {
		case <-done:
			t.Fatalf("exit before shim readiness: %v\n%s\n%s", runErr, runnerLogLines(stderr.String()), stdout.String())
		case <-readyCtx.Done():
			readyErr = readyCtx.Err()
			break waiting
		case <-tick.C:
			if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
				if c.ready != nil {
					readyErr = c.ready(readyCtx, first, release)
				}
				break waiting
			}
		}
	}
	release()
	<-done
	res.stderr, res.exit = stderr.String(), cmd.ProcessState.ExitCode()
	if ctx.Err() != nil || readyErr != nil || (runErr != nil && res.exit == 0) {
		t.Errorf("runner exit %v, shim barrier %v\n%s\n%s", runErr, readyErr, runnerLogLines(res.stderr), stdout.String())
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Errorf("private legacy verdict was not swept: %v", err)
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "untouched" {
		t.Errorf("unrelated private sentinel changed: %q, %v", data, err)
	}
	swept := 0
	for line := range strings.SplitSeq(res.stderr, "\n") {
		var event object
		if json.Unmarshal([]byte(line), &event) == nil && event["event"] == "acceptance_verdict_swept" {
			swept++
			fields(t, "private sweep", event, object{"path": legacy, "run_id": res.runID, "stage_id": res.stageID})
		}
	}
	if swept != 1 {
		t.Errorf("got %d sweeps, want only the private legacy verdict", swept)
	}
	prompt, err := os.ReadFile(filepath.Join(dir, "prompt"))
	mustOK(t, err)
	res.prompt = string(prompt)
	res.probes, res.decoy = first.samples(), second.samples()
	rec.mu.Lock()
	if rec.healthChecks != 1 {
		t.Errorf("backend dev-mode probe count %d, want one", rec.healthChecks)
	}
	res.wire = slices.Clone(rec.exchanges)
	rec.mu.Unlock()
	res.readBack(t)
	return res
}

const (
	outcomeCategory = "acceptance_outcome_recorded"
	pushCategory    = "acceptance_scenarios_pushed"
)

type branchSnapshot struct {
	head, parent  string
	changes, tree []string
	files         map[string]string
	ledger        object
}

func (repo *acceptanceRepo) snapshot(t *testing.T) *branchSnapshot {
	git := func(args ...string) string { return repo.git(t, repo.origin, args...) }
	head := git("rev-parse", runBranch)
	b := &branchSnapshot{head: head, parent: git("rev-parse", head+"^"),
		changes: strings.Fields(git("diff", "--name-only", repo.head, head)),
		tree:    strings.Fields(git("ls-tree", "-r", "--name-only", head)), files: map[string]string{}}
	for _, path := range b.tree {
		b.files[path] = git("show", head+":"+path) + "\n"
	}
	if err := yaml.Unmarshal([]byte(b.files[ledgerPath]), &b.ledger); err != nil {
		t.Errorf("decode ledger: %v", err)
	}
	return b
}

func (r *acceptanceResult) get(t *testing.T, path string) ([]byte, http.Header) {
	t.Helper()
	// Keep the compressed bytes for exact comparison with the signed trace.
	client := http.Client{Timeout: timescale.D(10 * time.Second), Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: true}}
	resp, err := client.Get(r.fx.url + path)
	mustOK(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	mustOK(t, err)
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s: %d %.512s", path, resp.StatusCode, b)
	}
	return b, resp.Header
}

func (r *acceptanceResult) readAudit(t *testing.T, category string) {
	ctx := t.Context()
	db := stageAudit(ctx, t, r.fx, r.runID, r.stageID, category)
	r.audits[category] = db
	q := url.Values{"stage_id": {r.stageID.String()}, "category": {category}, "limit": {"1"}}
	var items []object
	for {
		b, _ := r.get(t, "/v0/runs/"+r.runID.String()+"/audit?"+q.Encode())
		var page struct {
			Items []object
			Next  string `json:"next_cursor"`
		}
		mustOK(t, json.Unmarshal(b, &page))
		if len(page.Items) > 1 || (page.Next != "" && (len(page.Items) == 0 || len(items) >= len(db))) {
			t.Fatalf("%s: invalid audit page at offset %d", category, len(items))
		}
		items = append(items, page.Items...)
		if page.Next == "" {
			break
		}
		q.Set("cursor", page.Next)
	}
	r.httpAudit[category] = items
	// The ordinary read projection withholds untrusted non-push reasons
	// from callers without read:audit. Keep the chain rows separately.
	if category == "acceptance_scenarios_not_pushed" {
		if len(items) != 0 {
			t.Errorf("non-push audit unexpectedly visible: %d rows", len(items))
		}
		return
	}
	if len(items) != len(db) {
		t.Errorf("%s: GET returned %d entries, database has %d", category, len(items), len(db))
	}
	for i, e := range db {
		if e.RunID == nil || *e.RunID != r.runID || e.Sequence <= 0 || e.Category != category {
			t.Errorf("wrong chain coordinates for %s", category)
		}
		if i < len(items) {
			fields(t, category+" GET", items[i], object{"id": e.ID, "run_id": r.runID, "stage_id": r.stageID, "sequence": e.Sequence, "category": category, "payload": decode(t, e.Payload)})
		}
	}
}

func (r *acceptanceResult) requests(name, variant string) []exchange {
	path := "/v0/runs/" + r.runID.String() + "/" + name
	if name == "prompt" {
		path = "/v0/stages/" + r.stageID.String() + "/prompt"
	}
	var matches []exchange
	for _, x := range r.wire {
		if x.path == path && x.query.Get("variant") == variant {
			matches = append(matches, x)
		}
	}
	return matches
}

func (r *acceptanceResult) request(t *testing.T, name, variant string, status int) exchange {
	t.Helper()
	var matches []exchange
	for _, x := range r.requests(name, variant) {
		if x.status == status {
			matches = append(matches, x)
		}
	}
	if len(matches) != 1 {
		t.Fatalf("%s %s: got %d exchanges with status %d, want 1", name, variant, len(matches), status)
	}
	return matches[0]
}

func (r *acceptanceResult) readBack(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	var err error
	r.artifacts, err = r.fx.artifactRepo.ListForStage(ctx, r.stageID)
	mustOK(t, err)
	r.audits = make(map[string][]*audit.Entry)
	r.httpAudit = make(map[string][]object)
	for _, cat := range []string{"trace_uploaded", outcomeCategory, pushCategory, "acceptance_scenario_retirement_dropped", "acceptance_scenarios_not_pushed", "acceptance_reopened", "acceptance_dispatched"} {
		r.readAudit(t, cat)
	}
	if len(r.audits["acceptance_dispatched"]) != 1 {
		t.Fatal("expected one dispatch")
	}
	fields(t, "dispatch", decode(t, r.audits["acceptance_dispatched"][0].Payload), object{"head_sha": r.head})
	var variants []string
	for _, x := range r.wire {
		if strings.HasSuffix(x.path, "/prompt") {
			continue
		}
		if strings.HasSuffix(x.path, "/trace") {
			variants = append(variants, x.query.Get("variant"))
		}
		sig, err := hex.DecodeString(x.signature)
		hash := sha256.Sum256(x.body)
		if err != nil || len(x.public) != ed25519.PublicKeySize || !ed25519.Verify(x.public, hash[:], sig) {
			t.Errorf("invalid Ed25519 signature on %s", x.path)
		}
		if x.query.Get("stage_id") != r.stageID.String() {
			t.Errorf("%s: wrong stage %v", x.path, x.query)
		}
	}
	wantVariants := []string{"raw", "redacted"}
	if !slices.Equal(variants, wantVariants) {
		t.Errorf("signed trace order %v, want raw then redacted", variants)
	}
	if len(r.audits["trace_uploaded"]) != 2 {
		t.Fatalf("want two trace uploads\n%s", runnerLogLines(r.stderr))
	}
	r.traces = make(map[string][]bundle.Line)
	for i, e := range r.audits["trace_uploaded"] {
		p := decode(t, e.Payload)
		variant := p["variant"].(string)
		hash := p["content_hash"].(string)
		x := r.request(t, "trace", variant, 202)
		fields(t, variant+" audit", p, object{"variant": wantVariants[i], "run_id": r.runID, "stage_id": r.stageID, "content_hash": digest(x.body), "size_bytes": len(x.body)})
		fields(t, variant+" response", decode(t, x.response), object{"run_id": r.runID, "stage_id": r.stageID, "content_hash": digest(x.body), "variant": variant})
		rc, err := r.fx.traceStore.Get(ctx, tracestore.BundleRef{RunID: r.runID, Variant: tracestore.Variant(variant), ContentHash: hash})
		mustOK(t, err)
		stored, err := io.ReadAll(rc)
		mustOK(t, rc.Close())
		mustOK(t, err)
		if !bytes.Equal(stored, x.body) || digest(stored) != hash {
			t.Errorf("%s trace differs from signed bundle", variant)
		}
		r.traces[variant], err = bundle.ReadEvents(stored)
		mustOK(t, err)
		r.checkTraceEnvelope(t, variant, stored)
		if variant == "redacted" {
			b, h := r.get(t, "/v0/stages/"+r.stageID.String()+"/trace")
			if h.Get("X-Fishhawk-Content-Hash") != hash || !bytes.Equal(b, stored) {
				t.Error("trace GET did not serve the redacted bundle")
			}
		}
	}
	if r.traces["raw"] == nil || r.traces["redacted"] == nil {
		t.Error("missing raw or redacted trace")
	}
}

func (r *acceptanceResult) checkSuccess(t *testing.T, c acceptanceCase, verdictAttempts int) {
	t.Helper()
	if r.exit != 0 {
		t.Errorf("runner exit %d\n%s", r.exit, runnerLogLines(r.stderr))
	}
	if c.repo.origin != "" {
		r.remote = c.repo.snapshot(t)
		if len(c.helperArgs) == 0 && !strings.Contains(r.stderr, "local-runner-retirement: run returned 0") {
			t.Error("retirement driver did not execute run successfully")
		}
	}
	wantPaths := []string{"prompt", "trace", "trace"}
	if c.transcript != "" {
		wantPaths = append(wantPaths, "acceptance/transcript")
	}
	for range verdictAttempts {
		wantPaths = append(wantPaths, "acceptance")
	}
	wantPaths = append(wantPaths, "pull-request")
	var gotPaths []string
	for _, x := range r.wire {
		gotPaths = append(gotPaths, strings.SplitN(x.path, "/", 5)[4])
	}
	if !slices.Equal(gotPaths, wantPaths) {
		t.Errorf("HTTP exchanges %v, want %v", gotPaths, wantPaths)
	}
	if len(r.audits[outcomeCategory]) != 1 {
		t.Fatalf("expected one dispatch and outcome\n%s", runnerLogLines(r.stderr))
	}
	if r.audits[outcomeCategory][0].Sequence <= r.audits["acceptance_dispatched"][0].Sequence {
		t.Error("outcome precedes dispatch")
	}
}

// The trailer hashes the decompressed, newline-terminated lines before
// itself. The signature and trace_uploaded cover the entire gzip stream.
func (r *acceptanceResult) checkTraceEnvelope(t *testing.T, variant string, stored []byte) {
	t.Helper()
	lines := r.traces[variant]
	if len(lines) < 2 || lines[0].Kind != "manifest" || lines[len(lines)-1].Kind != "trailer" {
		t.Fatalf("%s incomplete bundle", variant)
	}
	fields(t, variant+" manifest", decode(t, lines[0].Data), object{"run_id": r.runID, "stage_id": r.stageID})
	z, err := gzip.NewReader(bytes.NewReader(stored))
	mustOK(t, err)
	body, err := io.ReadAll(z)
	mustOK(t, err)
	mustOK(t, z.Close())
	beforeTrailer := bytes.LastIndexByte(bytes.TrimSuffix(body, []byte("\n")), '\n') + 1
	fields(t, variant+" trailer", decode(t, lines[len(lines)-1].Data), object{"event_count": len(lines) - 2, "content_hash": digest(body[:beforeTrailer])})
}

func (r *acceptanceResult) checkArtifact(t *testing.T, kind artifact.Kind, name string) object {
	t.Helper()
	x := r.request(t, name, "", 201)
	response := decode(t, x.response)
	hash := digest(x.body)
	n := 0
	for _, a := range r.artifacts {
		if a.Kind != kind {
			continue
		}
		n++
		if a.StageID != r.stageID || a.ContentHash != hash || !reflect.DeepEqual(decode(t, a.Content), decode(t, x.body)) {
			t.Errorf("%s stored artifact differs from signed POST", kind)
		}
		fields(t, name+" response", response, object{"id": a.ID, "stage_id": r.stageID, "content_hash": hash, "idempotent": false})
		b, _ := r.get(t, "/v0/artifacts/"+a.ID.String())
		fields(t, name+" GET", decode(t, b), object{"id": a.ID, "stage_id": r.stageID, "kind": kind, "content_hash": hash, "content": decode(t, x.body)})
	}
	if n != 1 {
		t.Errorf("got %d %s artifacts, want one", n, kind)
	}
	return response
}

const (
	readPass       = `{"id":"run-readable","result":"passed","steps_taken":"GET /runs/101","expected":"widget run","observed":"widget run 101"}`
	listPass       = `{"id":"stages-listed","result":"passed","expected":"stages","observed":"three stages"}`
	replayPass     = `{"id":"scenario:issue-7/crit-c","result":"passed","expected":"widget seven","observed":"widget seven returned"}`
	threePass      = `{"verdict":"passed","criteria":[` + readPass + "," + listPass + "," + replayPass + `]}`
	onePass        = `{"verdict":"passed","criteria":[` + readPass + `]}`
	oneUndecidable = `{"verdict":"passed","criteria":[{"id":"run-readable","result":"undecidable","undecidable_reason":"No matching run in this fixture"}]}`
	retiredFailure = `{"verdict":"failed","failure_mode":"assertion_fail","criteria":[{"id":"run-readable","result":"failed","observed":"run missing"},` + listPass + `]}`
	excludedOnly   = `{"verdict":"passed","criteria":[` + readPass + `,{"id":"label-visible","result":"passed","observed":"label displayed"}]}`
	passTranscript = `{"criteria":[{"id":"run-readable","requests":[{"method":"GET","path":"/runs/101","status":200,"elapsed_ms":13}],"assertion":"run exists","outcome":"passed","wall_ms":19}]}`
)

func TestE2E_LocalRunner_AcceptanceBaseline(t *testing.T) {
	suite := newAcceptanceSuite(t)
	for _, name := range []string{"healthyVerified", "alternate", "noTarget", "retiredFailure", "blockingSurvivor", "excludedOnly", "keyedFile", "keyedObject", "transcript", "retirementWithPass", "retirementNoPass"} {
		t.Run(name, func(t *testing.T) {
			retirement := strings.HasPrefix(name, "retirement")
			c := acceptanceCase{body: threePass}
			switch name {
			case "alternate":
				c.alternate = true
				c.ready = func(ctx context.Context, p *acceptanceTarget, release func()) error {
					if err := p.wait(ctx, 1); err != nil {
						return err
					}
					release()
					return nil
				}
			case "noTarget":
				c.noTarget = true
			case "retiredFailure", "blockingSurvivor":
				c.retireCriterion, c.nonblocking, c.body = true, name == "retiredFailure", retiredFailure
			case "excludedOnly":
				c.retireCriterion, c.addCriterion, c.body = true, true, excludedOnly
			case "keyedFile":
				c.keyedFile = true
			case "keyedObject":
				c.body = `{"verdict":"passed","criteria":{"run-readable":{"result":"passed","observed":"map row"}}}`
			case "transcript":
				c.transcript = passTranscript
			case "retirementWithPass":
				c.body = onePass
			case "retirementNoPass":
				c.body = oneUndecidable
			}
			c.repo = newAcceptanceRepo(t, !c.retireCriterion && name != "keyedObject", retirement)
			c.initial = []healthReply{verifiedHead(c.repo.head)}
			r := suite.run(t, c)
			r.checkBaseline(t, c)
		})
	}
	t.Run("targetControls", testTargetControls)
	t.Run("recorderControls", testRecorderControls)
}

// Neither excluded exchanges nor a partial POST may enter the evidence
// list. Only complete signed requests should reach the key repository.
func testRecorderControls(t *testing.T) {
	rec := &acceptanceRecorder{}
	h := rec.wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), nil)
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/healthz", 204},
		{"/v0/runs/id/signing-key", 204},
		{"/v0/runs/id/installation-token", 204},
		{"/other/runs/id/trace", 204},
		{"/v0/runs/id/trace", 400},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", tc.path, iotest.ErrReader(io.ErrUnexpectedEOF)))
		if w.Code != tc.want || len(rec.exchanges) != 0 {
			t.Errorf("%s: status %d, captured %d exchanges, want %d and none", tc.path, w.Code, len(rec.exchanges), tc.want)
		}
	}
}

func (r *acceptanceResult) checkPrompt(t *testing.T, c acceptanceCase) {
	t.Helper()
	p := decode(t, r.request(t, "prompt", "", 200).response)
	served, _ := p["prompt"].(string)
	if served == "" || !strings.HasPrefix(r.prompt, served) || p["prompt_hash"] != digest([]byte(served)) {
		t.Error("shim did not receive the hashed prompt before runner additions")
	}
	approvals := stageAudit(t.Context(), t, r.fx, r.runID, r.planID, "approval_submitted")
	if len(approvals) != 1 {
		t.Fatalf("got %d approvals", len(approvals))
	}
	approved := decode(t, approvals[0].Payload)
	fields(t, "approval", approved, object{"decision": "approve"})
	if c.repo.origin != "" {
		fields(t, "approved retirement", approved, object{"retired_scenarios": r.retired})
	}
	if c.retireCriterion {
		plans, err := r.fx.artifactRepo.ListForStage(t.Context(), r.planID)
		mustOK(t, err)
		rows := decode(t, plans[0].Content)["verification"].(object)["acceptance_criteria"].([]any)
		fields(t, "reviewed survivor", rows[1].(object), object{"id": "stages-listed", "blocking": !c.nonblocking})
	}
	ids := []string{"run-readable"}
	var live []object
	if !c.retireCriterion {
		live = append(live, object{"id": "run-readable", "statement": readStatement, "drivable": true})
	}
	if c.repo.origin == "" {
		ids = append(ids, "stages-listed")
		live = append(live, object{"id": "stages-listed", "statement": listStatement, "drivable": true})
		absent(t, "ordinary prompt", p, "acceptance_run_branch", "acceptance_issue_number", "acceptance_retired_scenarios")
	} else {
		fields(t, "retirement prompt", p, object{"acceptance_issue_number": 101, "acceptance_pull_request_number": 742,
			"acceptance_run_branch": runBranch, "acceptance_retired_scenarios": r.retired})
	}
	if c.addCriterion {
		ids = append(ids, "label-visible")
		live = append(live, object{"id": "label-visible", "statement": addStatement, "drivable": true})
	}
	fields(t, "prompt", p, object{"stage_id": r.stageID, "stage_type": "acceptance", "acceptance_expected_head_sha": r.head,
		"acceptance_criteria_ids": ids, "acceptance_criteria": live})
	if c.noTarget {
		absent(t, "prompt", p, "egress_target_hosts")
	} else {
		fields(t, "prompt", p, object{"egress_target_hosts": r.hosts, "acceptance_provisioner": "none"})
	}
	for _, row := range live {
		for _, key := range []string{"id", "statement"} {
			if !strings.Contains(r.prompt, row[key].(string)) {
				t.Errorf("shim prompt missing %s %q", key, row[key])
			}
		}
	}
	for _, s := range []string{"### Regression corpus", "- scenario: scenario:issue-7/crit-c", "Previously recorded widget lookup", "GET /widgets/7"} {
		if strings.Contains(r.prompt, s) != (c.repo.corpus && c.repo.origin == "") {
			t.Errorf("unexpected replay prompt membership for %q", s)
		}
	}
	if len(r.decoy) != 0 || (len(r.probes) == 0) != c.noTarget {
		t.Errorf("probes %v, decoy %v", r.probes, r.decoy)
	}
}

// Check each row against literal input independently. An aggregate disposition
// alone cannot distinguish a missing replay row from a misclassified one.
func checkReport(t *testing.T, where string, got, want object) {
	t.Helper()
	gotRows, _ := got["criteria"].([]any)
	wantRows := want["criteria"].([]any)
	byID := map[string][]object{}
	for _, raw := range gotRows {
		row := raw.(object)
		id := row["id"].(string)
		byID[id] = append(byID[id], row)
	}
	for i, raw := range wantRows {
		row := raw.(object)
		id := row["id"].(string)
		matches := byID[id]
		delete(byID, id)
		switch len(matches) {
		case 0:
			t.Errorf("%s missing %s", where, id)
		case 1:
			if !reflect.DeepEqual(row, matches[0]) {
				t.Errorf("%s %s got %.512v, want %.512v", where, id, matches[0], row)
			}
			if i >= len(gotRows) || gotRows[i].(object)["id"] != id {
				t.Errorf("%s row %d should be %s", where, i, id)
			}
		default:
			t.Errorf("%s duplicate %s (%d rows)", where, id, len(matches))
		}
	}
	for id := range byID {
		t.Errorf("%s extra row %s", where, id)
	}
	if !bytes.Equal(encode(t, got), encode(t, want)) {
		t.Errorf("%s report got %.1024s, want %.1024s", where, encode(t, got), encode(t, want))
	}
}

// This header is independently specified, never taken from the POST.
func (r *acceptanceResult) replay(retirement bool) object {
	if retirement {
		return object{"cap": 25, "seed": r.runID, "sampled_out": 0, "corpus_size": 0, "served": 0, "retired_excluded": 1, "scenarios": []object{}}
	}
	return object{"cap": 25, "seed": r.runID, "sampled_out": 0, "corpus_size": 1, "served": 1, "retired_excluded": 0,
		"scenarios": []object{{"scenario_id": "scenario:issue-7/crit-c", "origin_issue": 7, "origin_pr": 700,
			"origin_run_id": "00000000-0000-4000-8000-000000000007", "path": priorPath}}}
}

func (r *acceptanceResult) checkOutcome(t *testing.T, reported, recorded, label string, counts object) {
	t.Helper()
	x := r.request(t, "acceptance", "", 201)
	response := r.checkArtifact(t, artifact.KindAcceptance, "acceptance")
	p := decode(t, r.audits[outcomeCategory][0].Payload)
	fields(t, "acceptance response", response, object{"verdict": reported})
	fields(t, "outcome", p, object{"auth_method": "ed25519", "run_id": r.runID, "stage_id": r.stageID, "artifact_id": response["id"],
		"content_hash": digest(x.body), "head_sha": r.head, "verdict": recorded, "outcome": label})
	fields(t, "outcome", p, counts)
	absent(t, "outcome", p, "head_unresolved", "undecidable_basis")
	for _, key := range []string{"basis", "downgrade_basis", "retired_criterion_ids"} {
		if _, ok := counts[key]; !ok {
			absent(t, "outcome", p, key)
		}
	}
	if reported == recorded {
		absent(t, "response", response, "effective_verdict")
		absent(t, "outcome", p, "verdict_reported")
	} else {
		fields(t, "response", response, object{"effective_verdict": recorded})
		fields(t, "outcome", p, object{"verdict_reported": reported})
	}
}

func (r *acceptanceResult) checkBaseline(t *testing.T, c acceptanceCase) {
	t.Helper()
	retirement := c.repo.origin != ""
	noPass := c.body == oneUndecidable
	if retirement {
		r.checkRetirement(t, !noPass)
	} else {
		x := r.request(t, "pull-request", "", 200)
		fields(t, "ordinary report", decode(t, x.body), object{"outcome": "acceptance_scenarios_not_pushed", "persist_outcome": "persist_skipped", "reason": "no_run_branch"})
		if len(r.audits[pushCategory]) != 0 || len(r.audits["acceptance_scenarios_not_pushed"]) != 1 {
			t.Error("expected one non-push and no pushed scenario report")
		}
	}
	want := decode(t, []byte(c.body))
	counts := object{"criteria_passed": 2, "criteria_total": 2, "criteria_undecidable": 0, "criteria_failed": 0, "criteria_skipped": 0,
		"failure_mode": "", "transcript": nil, "replay": nil}
	recorded, label := "passed", "accepted"
	switch {
	case c.retireCriterion && !c.addCriterion:
		counts["criteria_passed"], counts["criteria_failed"], counts["failure_mode"] = 1, 1, "assertion_fail"
		counts["downgrade_basis"], counts["retired_criterion_ids"] = "retired_criteria_only", []string{"run-readable"}
	case c.addCriterion:
		recorded, label = "not_validated", "not_validated"
		counts["basis"] = "added-only-observed"
	case retirement:
		counts["criteria_passed"], counts["criteria_total"] = 1, 1
		if noPass {
			recorded, label = "undecidable", "undecidable"
			counts["criteria_passed"], counts["criteria_undecidable"] = 0, 1
		}
	case !c.repo.corpus:
		// ID-keyed object delivered through structured_output.
		want = decode(t, []byte(`{"verdict":"passed","criteria":[{"id":"run-readable","result":"passed","observed":"map row"}]}`))
		counts["criteria_passed"], counts["criteria_total"] = 1, 1
		if !strings.Contains(r.stderr, "acceptance_verdict_criteria_coerced") {
			t.Error("missing criterion-map coercion")
		}
	}
	if c.repo.corpus {
		want["replay"] = r.replay(retirement)
		replay := r.replay(retirement)
		delete(replay, "scenarios")
		replay["scenarios_passed"] = replay["served"]
		replay["scenarios_failed"], replay["scenarios_skipped"] = 0, 0
		replay["coverage_mismatch"], replay["served_mismatch"] = false, false
		replay["unattributed_served_count"] = 0
		for _, key := range []string{"scenarios_unreported", "scenarios_duplicated", "scenarios_unexpected"} {
			replay[key], replay[key+"_total"] = []string{}, 0
		}
		counts["replay"] = replay
	}
	for variant, events := range r.traces {
		n, results := 0, 0
		for _, ev := range events {
			switch ev.Kind {
			case "result":
				results++
				result := decode(t, ev.Data)
				if c.keyedFile {
					absent(t, "file transport", result, "structured_output")
				} else {
					fields(t, "structured transport", result, object{"structured_output": decode(t, []byte(c.body))})
				}
			case "acceptance_evidence":
				n++
				checkReport(t, variant, decode(t, ev.Data), want)
			case "policy_event":
				if decode(t, ev.Data)["check"] == "acceptance_target_lost" {
					t.Errorf("%s spurious target loss", variant)
				}
			}
		}
		if results != 1 {
			t.Errorf("%s shim result count %d", variant, results)
		}
		if n != 1 {
			t.Errorf("%s acceptance_evidence count %d", variant, n)
		}
	}
	if c.transcript != "" {
		resp := r.checkArtifact(t, artifact.KindAcceptanceTranscript, "acceptance/transcript")
		transcript := r.request(t, "acceptance/transcript", "", 201)
		if !reflect.DeepEqual(decode(t, transcript.body), decode(t, []byte(c.transcript))) {
			t.Errorf("unexpected stored transcript: %s", transcript.body)
		}
		want["transcript"] = object{"artifact_id": resp["id"], "content_hash": digest(transcript.body)}
		counts["transcript"] = object{"artifact_id": resp["id"], "content_hash": digest(transcript.body),
			"criteria": []object{{"id": "run-readable", "outcome": "passed", "request_count": 1, "failing_request": nil}}}
	}
	checkReport(t, "wire", decode(t, r.request(t, "acceptance", "", 201).body), want)
	for _, a := range r.artifacts {
		if a.Kind == artifact.KindAcceptance {
			checkReport(t, "database", decode(t, a.Content), want)
		}
	}
	r.checkOutcome(t, want["verdict"].(string), recorded, label, counts)
	r.checkPrompt(t, c)
	for _, sample := range r.probes {
		if sample != verifiedHead(r.head) {
			t.Errorf("unhealthy baseline: %v", sample)
		}
	}
	if (!c.noTarget && !strings.Contains(r.stderr, "acceptance_target_verified")) ||
		strings.Contains(r.stderr, "acceptance_target_lost") || strings.Contains(r.stderr, "acceptance_verdict_demoted") ||
		strings.Contains(r.stderr, "acceptance_verdict_legacy_path") {
		t.Errorf("unexpected baseline log:\n%s", runnerLogLines(r.stderr))
	}
}

// Decode keys before maps or structs can collapse aliases and duplicates.
func rawKeys(t *testing.T, body []byte) []string {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(body))
	_, err := d.Token()
	mustOK(t, err)
	var keys []string
	for d.More() {
		key, err := d.Token()
		mustOK(t, err)
		keys = append(keys, key.(string))
		var value json.RawMessage
		mustOK(t, d.Decode(&value))
	}
	slices.Sort(keys)
	return keys
}

// Read the full tree even if the POST or outcome disagrees. In particular
// a retirement always commits, including when it is the only change.
func (r *acceptanceResult) checkRetirement(t *testing.T, added bool) {
	t.Helper()
	b := r.remote
	ids := []string{}
	paths := []string{ledgerPath}
	keys := []string{"base_sha", "branch", "head_sha", "outcome", "retired"}
	if added {
		ids = append(ids, "scenario:issue-101/run-readable")
		paths = []string{addedPath, ledgerPath}
		keys = append(keys, "scenario_ids")
	}
	if b.parent != r.head || b.head == r.head {
		t.Errorf("branch %s first parent %s, want fresh commit on %s", b.head, b.parent, r.head)
	}
	if !slices.Equal(b.changes, paths) {
		t.Errorf("branch diff %v want %v", b.changes, paths)
	}
	tree := append([]string{"README.md", priorPath}, paths...)
	slices.Sort(tree)
	if !slices.Equal(b.tree, tree) || b.files[priorPath] != priorScenario {
		t.Errorf("unexpected branch tree or modified prior scenario: %v", b.tree)
	}
	fields(t, "retirement ledger", b.ledger, object{"retired": r.retired})
	var fromFiles []string
	for path, body := range b.files {
		if path == priorPath || path == ledgerPath || !strings.HasPrefix(path, "acceptance/scenarios/") {
			continue
		}
		var sc object
		mustOK(t, yaml.Unmarshal([]byte(body), &sc))
		fromFiles = append(fromFiles, fmt.Sprint(sc["id"]))
		fields(t, "new scenario", sc, object{"id": "scenario:issue-101/run-readable", "statement": readStatement, "steps": "GET /runs/101",
			"assertions": object{"expected": "widget run", "observed_at_record": "widget run 101"}})
		origin, _ := sc["origin"].(object)
		fields(t, "scenario origin", origin, object{"issue": 101, "pr": 742, "run_id": r.runID, "head_sha": r.head})
		if recorded, ok := origin["recorded_at"].(time.Time); !ok || recorded.IsZero() {
			t.Errorf("scenario timestamp: %v", origin["recorded_at"])
		}
	}
	if !slices.Equal(fromFiles, ids) {
		t.Errorf("new scenario IDs from files %v, want %v", fromFiles, ids)
	}
	x := r.request(t, "pull-request", "", 200)
	if actual := rawKeys(t, x.body); !slices.Equal(actual, keys) {
		t.Errorf("signed push keys %v, want %v", actual, keys)
	}
	post := decode(t, x.body)
	fields(t, "signed push", post, object{"outcome": pushCategory, "branch": runBranch, "base_sha": r.head, "head_sha": b.head, "retired": r.retired})
	if added {
		fields(t, "signed push", post, object{"scenario_ids": ids})
	}
	resp := decode(t, x.response)
	fields(t, "push response", resp, object{"stage_id": r.stageID, "outcome": pushCategory, "branch": runBranch, "head_sha": b.head})
	absent(t, "push response", resp, "scenario_ids")
	want := object{"run_id": r.runID, "stage_id": r.stageID, "auth_method": "ed25519", "branch": runBranch,
		"base_sha": r.head, "head_sha": b.head, "retired": r.retired, "scenario_ids": ids, "scenario_count": len(ids)}
	outcomeSeq := r.audits[outcomeCategory][0].Sequence
	for _, e := range r.audits[pushCategory] {
		if e.Sequence <= outcomeSeq {
			t.Errorf("pushed sequence %d not after outcome %d", e.Sequence, outcomeSeq)
		}
		fields(t, "database push", decode(t, e.Payload), want)
	}
	for _, item := range r.httpAudit[pushCategory] {
		fields(t, "GET push", item["payload"].(object), want)
	}
	if len(r.audits[pushCategory]) != 1 || len(r.httpAudit[pushCategory]) != 1 {
		t.Error("expected one push in chain and HTTP audit")
	}
	for _, cat := range []string{"acceptance_scenario_retirement_dropped", "acceptance_scenarios_not_pushed", "acceptance_reopened"} {
		if len(r.audits[cat]) != 0 {
			t.Errorf("unexpected %s", cat)
		}
	}
	st, err := r.fx.runRepo.GetStage(t.Context(), r.stageID)
	mustOK(t, err)
	if st.State != runpkg.StageStateSucceeded {
		t.Errorf("stage after scenario push: %s", st.State)
	}
}

func testTargetControls(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), timescale.D(5*time.Second))
	defer cancel()
	ok, stale, down := verifiedHead(strings.Repeat("1", 40)), verifiedHead(strings.Repeat("2", 40)), healthReply{503, "unavailable"}
	p := newAcceptanceTarget(t, ok)
	client := &http.Client{Timeout: timescale.D(time.Second), Transport: &http.Transport{DisableKeepAlives: true}}
	probe := func(want healthReply) {
		t.Helper()
		resp, err := client.Get(p.URL + "/healthz")
		mustOK(t, err)
		body, err := io.ReadAll(resp.Body)
		mustOK(t, resp.Body.Close())
		mustOK(t, err)
		if resp.StatusCode != want.status || string(body) != want.body {
			t.Fatalf("health %d %s, want %v", resp.StatusCode, body, want)
		}
	}
	probe(ok)
	p.serve(stale, down, ok)
	waited := make(chan error, 1)
	go func() { waited <- p.wait(ctx, 4) }()
	probe(stale)
	probe(down)
	probe(ok)
	mustOK(t, <-waited)
	probe(ok)
	if !slices.Equal(p.samples(), []healthReply{ok, stale, down, ok, ok}) {
		t.Errorf("unexpected history %v", p.samples())
	}
	mustOK(t, p.Listener.Close())
	if resp, err := client.Get(p.URL + "/healthz"); err == nil {
		resp.Body.Close()
		t.Error("new connection after listener close")
	}
	p.Close()
	q := newAcceptanceTarget(t, ok)
	q.Close()
	if resp, err := client.Get(q.URL + "/healthz"); err == nil {
		resp.Body.Close()
		t.Error("probe after full close succeeded")
	}
	dir := t.TempDir()
	rescue, stop := context.WithCancel(ctx)
	release := shimRelease(rescue, dir)
	stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := os.Stat(filepath.Join(dir, "release")); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("emergency release did not unblock shim")
		case <-tick.C:
		}
	}
	mustOK(t, os.Remove(filepath.Join(dir, "release")))
	mustOK(t, release())
	if _, err := os.Stat(filepath.Join(dir, "release")); !os.IsNotExist(err) {
		t.Error("shim released twice")
	}
	if err := p.wait(rescue, 6); err == nil {
		t.Error("unsatisfied barrier succeeded after cancellation")
	}
}
