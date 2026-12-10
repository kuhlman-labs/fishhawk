package onboarding

import (
	"context"
	"errors"
	"strings"
	"testing"

	yaml "go.yaml.in/yaml/v3"

	"github.com/kuhlman-labs/fishhawk/backend/internal/bridge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// --- ScaffoldFiles content tests ---

func TestScaffoldFiles_Content(t *testing.T) {
	files, err := ScaffoldFiles(spec.PresetMedium)
	if err != nil {
		t.Fatalf("ScaffoldFiles: %v", err)
	}

	// All four paths present.
	for _, p := range []string{specPath, agentsPath, claudePath, workflowPath} {
		if _, ok := files[p]; !ok {
			t.Errorf("missing scaffold file %q", p)
		}
	}

	// workflows.yaml is a schema-valid workflow spec.
	if _, err := spec.ParseBytes(files[specPath]); err != nil {
		t.Errorf("scaffolded %s does not validate: %v", specPath, err)
	}

	// AGENTS.md carries the Fishhawk managed block markers.
	agents := string(files[agentsPath])
	if !strings.Contains(agents, bridge.BeginMarker) || !strings.Contains(agents, bridge.EndMarker) {
		t.Errorf("AGENTS.md missing managed-block markers")
	}

	// CLAUDE.md imports AGENTS.md.
	claude := string(files[claudePath])
	if !strings.Contains(claude, bridge.ImportLine) {
		t.Errorf("CLAUDE.md missing import line %q", bridge.ImportLine)
	}

	// fishhawk.yml is valid YAML and references the published runner action.
	wf := files[workflowPath]
	var parsed map[string]any
	if err := yaml.Unmarshal(wf, &parsed); err != nil {
		t.Errorf("fishhawk.yml does not parse as YAML: %v", err)
	}
	if !strings.Contains(string(wf), "kuhlman-labs/fishhawk/runner@") {
		t.Errorf("fishhawk.yml does not reference the published runner action")
	}
	// It must reference the PUBLISHED action, not the local ./runner path.
	if strings.Contains(string(wf), "uses: ./runner") {
		t.Errorf("fishhawk.yml references the local ./runner path, not the published action")
	}
	if !strings.Contains(string(wf), "gemini-api-key: ${{ secrets.GEMINI_API_KEY }}") {
		t.Errorf("fishhawk.yml does not forward gemini-api-key secret for antigravity")
	}
}

// --- GitLab CI template tests ---

// TestGitLabCITemplate_ParsesAndInvokesRunner locks the customer-side
// .gitlab-ci.yml: it must parse as YAML and invoke the PUBLISHED runner image
// (never a local ./runner path), the GitLab analog of fishhawk.yml.
func TestGitLabCITemplate_ParsesAndInvokesRunner(t *testing.T) {
	tmpl := GitLabCITemplate()
	if len(tmpl) == 0 {
		t.Fatal("GitLabCITemplate() returned no bytes")
	}

	// Valid GitLab CI YAML.
	var parsed map[string]any
	if err := yaml.Unmarshal(tmpl, &parsed); err != nil {
		t.Fatalf(".gitlab-ci.yml does not parse as YAML: %v", err)
	}
	if _, ok := parsed["fishhawk"]; !ok {
		t.Errorf(".gitlab-ci.yml missing the fishhawk job")
	}

	s := string(tmpl)
	// It invokes the backend-agnostic runner against the GitLab forge.
	if !strings.Contains(s, "fishhawk-runner") {
		t.Errorf(".gitlab-ci.yml does not invoke fishhawk-runner")
	}
	if !strings.Contains(s, "--forge gitlab") {
		t.Errorf(".gitlab-ci.yml does not select the gitlab forge")
	}
	// It pins the PUBLISHED runner image, not a local ./runner path.
	if !strings.Contains(s, "image: ghcr.io/kuhlman-labs/fishhawk-runner:") {
		t.Errorf(".gitlab-ci.yml does not pin the published runner image")
	}
	if strings.Contains(s, "uses: ./runner") || strings.Contains(s, "./cmd/fishhawk-runner") {
		t.Errorf(".gitlab-ci.yml references a local runner path, not the published image")
	}
	// The backend-supplied run/stage identifiers are wired through.
	for _, v := range []string{
		"$FISHHAWK_RUN_ID", "$FISHHAWK_STAGE_ID", "$FISHHAWK_WORKFLOW_ID", "$FISHHAWK_STAGE", "GEMINI_API_KEY",
	} {
		if !strings.Contains(s, v) {
			t.Errorf(".gitlab-ci.yml does not reference %s", v)
		}
	}
}

// TestGitLabCITemplate_NotInGitHubScaffold locks the additive-embed invariant:
// the GitLab pipeline must NOT leak into the GitHub App-PR scaffold, whose
// four files seed a GitHub repository (a stray .gitlab-ci.yml would be dead
// config there).
func TestGitLabCITemplate_NotInGitHubScaffold(t *testing.T) {
	files, err := ScaffoldFiles(spec.PresetMedium)
	if err != nil {
		t.Fatalf("ScaffoldFiles: %v", err)
	}
	if _, ok := files[".gitlab-ci.yml"]; ok {
		t.Errorf("ScaffoldFiles must not include .gitlab-ci.yml")
	}
	for p := range files {
		if strings.HasSuffix(p, ".gitlab-ci.yml") {
			t.Errorf("ScaffoldFiles leaked a GitLab CI file at %q", p)
		}
	}
	if len(files) != 4 {
		t.Errorf("ScaffoldFiles has %d entries, want 4 (GitHub scaffold unchanged)", len(files))
	}
}

// TestGitLabCITemplate_ReturnsCopy verifies the accessor hands back a copy so a
// caller cannot mutate the embedded bytes.
func TestGitLabCITemplate_ReturnsCopy(t *testing.T) {
	a := GitLabCITemplate()
	if len(a) == 0 {
		t.Fatal("GitLabCITemplate() returned no bytes")
	}
	a[0] ^= 0xff
	b := GitLabCITemplate()
	if b[0] == a[0] {
		t.Errorf("GitLabCITemplate() returned a shared slice; mutation leaked into the embed")
	}
}

func TestScaffoldFiles_UnknownPreset(t *testing.T) {
	_, err := ScaffoldFiles(spec.Preset("nonsense"))
	if err == nil {
		t.Fatal("want error for unknown preset, got nil")
	}
}

// --- fakeClient: records the call sequence for Scaffolder tests ---

type fakeClient struct {
	calls []string

	getFileResult *githubclient.FileContent
	getFileErr    error

	repoDefaultBranch string
	getRepoErr        error

	baseBranchSHA    string
	baseBranchExists bool
	baseBranchErr    error

	// onboardingExists controls the SECOND GetBranchSHA (the onboarding
	// branch probe). getBranchCall counts invocations so the two probes
	// return different answers.
	onboardingExists bool
	getBranchCall    int

	commitTreeSHA string
	getCommitErr  error

	createTreeSHA string
	createTreeErr error
	baseTreeSeen  string
	entriesSeen   []githubclient.TreeEntry

	createCommitSHA string
	createCommitErr error
	commitParents   []string
	commitTree      string

	createRefErr      error
	createRefBranch   string
	createRefSHA      string
	forceUpdateErr    error
	forceUpdateBranch string
	forceUpdateSHA    string

	createPRErr  error
	createPRHead string
	createPRBase string
	// createPRBody captures the body the scaffolder actually SENDS, so the
	// #3161 merge-gate step is asserted on shipped output rather than on the
	// prBody const a no-op touch could leave unwired.
	createPRBody string
	createPRURL  string
}

func (f *fakeClient) GetFile(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef, _, _ string) (*githubclient.FileContent, error) {
	f.calls = append(f.calls, "GetFile")
	return f.getFileResult, f.getFileErr
}

func (f *fakeClient) GetRepository(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef) (*githubclient.Repository, error) {
	f.calls = append(f.calls, "GetRepository")
	if f.getRepoErr != nil {
		return nil, f.getRepoErr
	}
	return &githubclient.Repository{DefaultBranch: f.repoDefaultBranch}, nil
}

func (f *fakeClient) GetBranchSHA(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef, branch string) (string, bool, error) {
	f.calls = append(f.calls, "GetBranchSHA:"+branch)
	f.getBranchCall++
	if branch == OnboardingBranch {
		return "", f.onboardingExists, nil
	}
	// Base (default) branch probe.
	return f.baseBranchSHA, f.baseBranchExists, f.baseBranchErr
}

func (f *fakeClient) GetCommit(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef, _ string) (*githubclient.GitCommit, error) {
	f.calls = append(f.calls, "GetCommit")
	if f.getCommitErr != nil {
		return nil, f.getCommitErr
	}
	return &githubclient.GitCommit{SHA: f.baseBranchSHA, TreeSHA: f.commitTreeSHA}, nil
}

func (f *fakeClient) CreateTree(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef, baseTree string, entries []githubclient.TreeEntry) (string, error) {
	f.calls = append(f.calls, "CreateTree")
	f.baseTreeSeen = baseTree
	f.entriesSeen = entries
	return f.createTreeSHA, f.createTreeErr
}

func (f *fakeClient) CreateCommit(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef, _, treeSHA string, parents []string) (string, error) {
	f.calls = append(f.calls, "CreateCommit")
	f.commitTree = treeSHA
	f.commitParents = parents
	return f.createCommitSHA, f.createCommitErr
}

func (f *fakeClient) CreateRef(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef, branch, sha string) error {
	f.calls = append(f.calls, "CreateRef")
	f.createRefBranch = branch
	f.createRefSHA = sha
	return f.createRefErr
}

func (f *fakeClient) ForceUpdateRef(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef, branch, newSHA string) error {
	f.calls = append(f.calls, "ForceUpdateRef")
	f.forceUpdateBranch = branch
	f.forceUpdateSHA = newSHA
	return f.forceUpdateErr
}

func (f *fakeClient) CreatePullRequest(_ context.Context, _ forge.CredentialScope, _ githubclient.RepoRef, head, base, _, body string) (*githubclient.PullRequest, error) {
	f.calls = append(f.calls, "CreatePullRequest")
	f.createPRHead = head
	f.createPRBase = base
	f.createPRBody = body
	if f.createPRErr != nil {
		return nil, f.createPRErr
	}
	return &githubclient.PullRequest{HTMLURL: f.createPRURL}, nil
}

// happyClient returns a fake wired for the full create path (spec absent,
// base branch present, onboarding branch absent, PR opens).
func happyClient() *fakeClient {
	return &fakeClient{
		getFileErr:        githubclient.ErrNotFound, // not onboarded yet
		repoDefaultBranch: "main",
		baseBranchSHA:     "basecommit",
		baseBranchExists:  true,
		onboardingExists:  false,
		commitTreeSHA:     "basetree",
		createTreeSHA:     "newtree",
		createCommitSHA:   "newcommit",
		createPRURL:       "https://github.com/x/y/pull/1",
	}
}

func TestOpenScaffoldPR_HappyPath(t *testing.T) {
	f := happyClient()
	s := NewScaffolder(f)
	res, err := s.OpenScaffoldPR(context.Background(), forge.FromGitHubInstallationID(42), githubclient.RepoRef{Owner: "x", Name: "y"})
	if err != nil {
		t.Fatalf("OpenScaffoldPR: %v", err)
	}
	if res.Skipped {
		t.Fatalf("unexpected skip: %+v", res)
	}
	if res.PullRequestURL != "https://github.com/x/y/pull/1" {
		t.Errorf("PullRequestURL = %q", res.PullRequestURL)
	}
	if res.RefForceUpdated {
		t.Errorf("RefForceUpdated = true, want false on the create path")
	}

	// Call sequence: probe → repo → base branch → base commit → tree →
	// commit → onboarding-branch probe → create ref → open PR.
	want := []string{
		"GetFile", "GetRepository", "GetBranchSHA:main", "GetCommit",
		"CreateTree", "CreateCommit", "GetBranchSHA:" + OnboardingBranch,
		"CreateRef", "CreatePullRequest",
	}
	if strings.Join(f.calls, ",") != strings.Join(want, ",") {
		t.Errorf("call sequence =\n  %v\nwant\n  %v", f.calls, want)
	}

	// The tree is built on the base tree and carries all four scaffold paths.
	if f.baseTreeSeen != "basetree" {
		t.Errorf("base_tree = %q, want basetree (a tree sha, not a commit sha)", f.baseTreeSeen)
	}
	gotPaths := map[string]bool{}
	for _, e := range f.entriesSeen {
		gotPaths[e.Path] = true
	}
	for _, p := range []string{specPath, agentsPath, claudePath, workflowPath} {
		if !gotPaths[p] {
			t.Errorf("tree entry missing %q", p)
		}
	}
	// The commit parents onto the base commit; ref/PR use the new commit.
	if len(f.commitParents) != 1 || f.commitParents[0] != "basecommit" {
		t.Errorf("commit parents = %v, want [basecommit]", f.commitParents)
	}
	if f.commitTree != "newtree" {
		t.Errorf("commit tree = %q, want newtree", f.commitTree)
	}
	if f.createRefSHA != "newcommit" {
		t.Errorf("ref sha = %q, want newcommit", f.createRefSHA)
	}
	if f.createPRHead != OnboardingBranch || f.createPRBase != "main" {
		t.Errorf("PR head/base = %q/%q, want %q/main", f.createPRHead, f.createPRBase, OnboardingBranch)
	}
	assertScaffoldPRBodyNamesMergeGateStep(t, f.createPRBody)
}

// assertScaffoldPRBodyNamesMergeGateStep is the E64.44 / #3161 done-means
// assertion on the scaffold PR copy. Installing the App does NOT make the
// published fishhawk_audit_complete check enforce anything: the scaffold
// installation holds no `administration: write`, so adding the check to branch
// protection is a manual operator step. The scaffold PR is where an operator
// first meets the product, so it is where that step has to be named — and it is
// prose, which no compiler enforces, so it is pinned here on the body the
// scaffolder actually sends.
func assertScaffoldPRBodyNamesMergeGateStep(t *testing.T, body string) {
	t.Helper()
	if body == "" {
		t.Fatal("scaffold PR body is empty — nothing to assert on")
	}
	for _, want := range []string{
		// the check by its wire name
		"fishhawk_audit_complete",
		// why the scaffold cannot do it
		"administration: write",
		// the action the operator must take
		"required status checks",
		// how to confirm it landed
		"fishhawk doctor",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("scaffold PR body no longer names %q — the manual merge-gate step is the one thing the scaffold cannot do for the operator (#3161)\n\nbody:\n%s", want, body)
		}
	}
}

func TestOpenScaffoldPR_AlreadyOnboardedSkips(t *testing.T) {
	f := happyClient()
	f.getFileErr = nil
	f.getFileResult = &githubclient.FileContent{Path: specPath, Content: []byte("version: 1.0\n")}

	s := NewScaffolder(f)
	res, err := s.OpenScaffoldPR(context.Background(), forge.FromGitHubInstallationID(42), githubclient.RepoRef{Owner: "x", Name: "y"})
	if err != nil {
		t.Fatalf("OpenScaffoldPR: %v", err)
	}
	if !res.Skipped {
		t.Errorf("Skipped = false, want true when already onboarded")
	}
	// Only the probe ran — no writes.
	if strings.Join(f.calls, ",") != "GetFile" {
		t.Errorf("calls = %v, want only GetFile", f.calls)
	}
}

func TestOpenScaffoldPR_PRAlreadyExistsIsIdempotent(t *testing.T) {
	f := happyClient()
	f.createPRErr = githubclient.ErrPullRequestExists

	s := NewScaffolder(f)
	res, err := s.OpenScaffoldPR(context.Background(), forge.FromGitHubInstallationID(42), githubclient.RepoRef{Owner: "x", Name: "y"})
	if err != nil {
		t.Fatalf("OpenScaffoldPR: %v", err)
	}
	if !res.PRAlreadyExisted {
		t.Errorf("PRAlreadyExisted = false, want true")
	}
	if res.Skipped {
		t.Errorf("Skipped = true, want false (the create path ran)")
	}
}

func TestOpenScaffoldPR_RefAlreadyExistsForceUpdates(t *testing.T) {
	f := happyClient()
	f.onboardingExists = true // a prior attempt left the branch behind

	s := NewScaffolder(f)
	res, err := s.OpenScaffoldPR(context.Background(), forge.FromGitHubInstallationID(42), githubclient.RepoRef{Owner: "x", Name: "y"})
	if err != nil {
		t.Fatalf("OpenScaffoldPR: %v", err)
	}
	if !res.RefForceUpdated {
		t.Errorf("RefForceUpdated = false, want true when the onboarding ref already exists")
	}
	// Force-update targets the onboarding branch at the FRESH commit — not a
	// bare no-op, so the existing PR reflects the newly-generated scaffold.
	if f.forceUpdateBranch != OnboardingBranch || f.forceUpdateSHA != "newcommit" {
		t.Errorf("force-update branch/sha = %q/%q, want %q/newcommit",
			f.forceUpdateBranch, f.forceUpdateSHA, OnboardingBranch)
	}
	// CreateRef must NOT run on the already-exists path.
	for _, c := range f.calls {
		if c == "CreateRef" {
			t.Errorf("CreateRef ran on the ref-already-exists path; want ForceUpdateRef only")
		}
	}
}

func TestOpenScaffoldPR_ForbiddenReadSurfacesNoBranch(t *testing.T) {
	f := happyClient()
	f.getRepoErr = githubclient.ErrForbidden

	s := NewScaffolder(f)
	res, err := s.OpenScaffoldPR(context.Background(), forge.FromGitHubInstallationID(42), githubclient.RepoRef{Owner: "x", Name: "y"})
	if err == nil || !errors.Is(err, githubclient.ErrForbidden) {
		t.Fatalf("err = %v, want ErrForbidden", err)
	}
	if res != nil {
		t.Errorf("res = %+v, want nil on error", res)
	}
	// No branch/PR side effects.
	for _, c := range f.calls {
		if c == "CreateRef" || c == "ForceUpdateRef" || c == "CreatePullRequest" || c == "CreateTree" {
			t.Errorf("unexpected write %q after a forbidden pre-commit read", c)
		}
	}
}

func TestOpenScaffoldPR_EmptyRepoSkips(t *testing.T) {
	f := happyClient()
	f.baseBranchExists = false // empty repo: default branch has no commit

	s := NewScaffolder(f)
	res, err := s.OpenScaffoldPR(context.Background(), forge.FromGitHubInstallationID(42), githubclient.RepoRef{Owner: "x", Name: "y"})
	if err != nil {
		t.Fatalf("OpenScaffoldPR: %v", err)
	}
	if !res.Skipped {
		t.Errorf("Skipped = false, want true for an empty repo")
	}
	for _, c := range f.calls {
		if c == "CreateTree" || c == "CreatePullRequest" {
			t.Errorf("unexpected write %q for an empty repo", c)
		}
	}
}
