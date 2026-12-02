package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/concurrency"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// ADR-094 Amendment A8 and ADR-115 Amendment A3 (#4650), resolver layer: a
// host-dispatched acceptance stage that A8 item 2 classifies local holds
// host:<host>:preview-target beside host:<host>:capacity, and no repository
// group is added (A3.1). These tests need no database: each resolves a
// constructed run against a captured spec through the real
// resolveStageConcurrency. The admission-level pins (slot rows, audit rows)
// are stage_concurrency_preview_target_admission_test.go.

// ptCapLimit is the host capacity every resolve in this file passes.
const ptCapLimit = 5

var (
	ptG  = concurrency.GroupRequest{Key: "host:h1:preview-target", Limit: 1}
	ptCp = concurrency.GroupRequest{Key: "host:h1:capacity", Limit: ptCapLimit}
)

// ptAcceptance renders one acceptance stage of id, with target block target
// ("" = none; otherwise the lines under `target:`), egress target hosts
// hosts (nil = no egress block) and extra lines (inputs, concurrency).
func ptAcceptance(id, target string, hosts []string, extra string) string {
	var b strings.Builder
	b.WriteString("      - id: " + id + "\n        type: acceptance\n        executor:\n          agent: claude-code\n")
	if target != "" {
		b.WriteString("        target:\n" + target)
	}
	if hosts != nil {
		b.WriteString("        egress:\n          target_hosts:\n")
		for _, h := range hosts {
			b.WriteString("            - \"" + h + "\"\n")
		}
	}
	b.WriteString(extra)
	return b.String()
}

const (
	ptNamed = "          provisioner: dev_preview\n"
	ptNone  = "          provisioner: none\n"
	ptOptIn = "          provisioner: dev_preview\n          stage_environment: true\n"
	// ptDeploymentInput binds the acceptance stage to the deploy stage's
	// deployment artifact (ADR-053).
	ptDeploymentInput = "        inputs:\n          - artifact: deployment\n            from_stage: deploy\n"
)

// ptDoc is a workflow-v2 document for workflow "wf" holding stages.
func ptDoc(stages ...string) string {
	return "version: \"2\"\nworkflows:\n  wf:\n    stages:\n" + strings.Join(stages, "")
}

// mustValidSpec fails the test unless doc parses AND passes spec.Validate, so
// no fixture silently takes the unparseable-spec (local) fallback.
func mustValidSpec(t *testing.T, doc string) string {
	t.Helper()
	parsed, err := spec.ParseBytes([]byte(doc))
	if err != nil {
		t.Fatalf("fixture spec does not parse: %v\n%s", err, doc)
	}
	if err := spec.Validate(parsed); err != nil {
		t.Fatalf("fixture spec does not validate: %v\n%s", err, doc)
	}
	return doc
}

// resolvePT resolves stage type typ of a run of workflowID carrying doc
// (nil = no captured spec) at host h1.
func resolvePT(t *testing.T, s *Server, workflowID string, doc []byte, typ run.StageType) []concurrency.GroupRequest {
	t.Helper()
	runRow := &run.Run{Repo: "org/one", WorkflowID: workflowID, WorkflowSpec: doc}
	got, err := s.resolveStageConcurrency(context.Background(), runRow, &run.Stage{Type: typ}, "h1", hostLimits{capacity: ptCapLimit})
	if err != nil {
		t.Fatalf("resolveStageConcurrency(%s): %v", typ, err)
	}
	return got
}

// TestIsHostLocalTarget pins A8 item 2's host-local predicate over each
// normalization step: case, whitespace, a port, brackets, one terminal dot,
// IP literals (loopback, unspecified, IPv4-mapped), the digit-final-label
// shorthand forms netip rejects, and an entry whose host normalizes to empty.
func TestIsHostLocalTarget(t *testing.T) {
	local := []string{
		"localhost", "LOCALHOST:8090", " Localhost ", "localhost.", "app.localhost", "app.localhost.",
		"127.0.0.1", "127.0.0.1:8090", "127.5.6.7", "127.1", "0x7f.0.0.1", "2130706433",
		"0.0.0.0", "::1", "[::1]", "[::1]:8090", "[::1", "::", "[::]", "[::]:80",
		"0:0:0:0:0:0:0:1", "[0:0:0:0:0:0:0:1]:80", "::0",
		"::ffff:127.0.0.1", "[::ffff:127.0.0.1]:80", "::ffff:0.0.0.0",
		"host.docker.internal", "HOST.DOCKER.INTERNAL:8080", "host.containers.internal", "gateway.docker.internal",
		// An entry whose host normalizes to empty errs toward the group.
		"", "   ", ":8090", "[]:80", ".",
	}
	offHost := []string{
		"staging.example.com", "staging.example.com:443", "10.0.0.5", "192.168.1.10:8080",
		"example.localhost.com", "mylocalhost", "2001:db8::1", "[2001:db8::1]:443",
		"::ffff:10.0.0.1", "host.docker.internal.example.com",
	}
	for _, e := range local {
		if !isHostLocalTarget(e) {
			t.Errorf("isHostLocalTarget(%q) = false, want true (host-local)", e)
		}
	}
	for _, e := range offHost {
		if isHostLocalTarget(e) {
			t.Errorf("isHostLocalTarget(%q) = true, want false (off-host)", e)
		}
	}
}

// TestServedTargetsHostLocal: an empty or nil served list is local, and a list
// is local when ANY entry is, wherever it sits.
func TestServedTargetsHostLocal(t *testing.T) {
	for _, tc := range []struct {
		name  string
		hosts []string
		want  bool
	}{
		{"nil", nil, true},
		{"empty", []string{}, true},
		{"all remote", []string{"staging.example.com", "10.0.0.5"}, false},
		{"remote then local", []string{"staging.example.com", "localhost:8090"}, true},
		{"local then remote", []string{"localhost:8090", "staging.example.com"}, true},
		{"upper-case local", []string{"staging.example.com", "LOCALHOST:8090"}, true},
	} {
		if got := servedTargetsHostLocal(tc.hosts); got != tc.want {
			t.Errorf("%s: servedTargetsHostLocal(%q) = %v, want %v", tc.name, tc.hosts, got, tc.want)
		}
	}
}

// TestResolveStageConcurrency_AcceptancePreviewTargetDefault (A8 items 2-3,
// A3.1): the exact resolved set of an undeclared acceptance stage at h1 over
// the served target list, the opt-in, the stage selection and every
// selection-failure fallback. The provisioner kind and a deployment input
// never change it, and every other stage type resolves as before.
func TestResolveStageConcurrency_AcceptancePreviewTargetDefault(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0"})
	local := []concurrency.GroupRequest{ptG, ptCp}
	offHost := []concurrency.GroupRequest{ptCp}
	remote := []string{"staging.example.com"}

	t.Run("served targets", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			target string
			hosts  []string
			want   []concurrency.GroupRequest
		}{
			{"localhost:8090 under named provisioner", ptNamed, []string{"localhost:8090"}, local},
			{"LOCALHOST:8090", "", []string{"LOCALHOST:8090"}, local},
			{"127.1", "", []string{"127.1"}, local},
			{"0x7f.0.0.1", "", []string{"0x7f.0.0.1"}, local},
			{"127.0.0.1:8090", "", []string{"127.0.0.1:8090"}, local},
			{"host.docker.internal:8080", "", []string{"host.docker.internal:8080"}, local},
			{"app.localhost", "", []string{"app.localhost"}, local},
			{"absent egress block", "", nil, local},
			{"remote then local", "", []string{"staging.example.com", "localhost:8090"}, local},
			{"local then remote", "", []string{"localhost:8090", "staging.example.com"}, local},
			{"remote under named provisioner", ptNamed, remote, offHost},
			{"remote under no target block", "", remote, offHost},
			{"remote under provisioner none", ptNone, remote, offHost},
			{"opted in, localhost:8090", ptOptIn, []string{"localhost:8090"}, offHost},
		} {
			doc := mustValidSpec(t, ptDoc(ptAcceptance("acceptance", tc.target, tc.hosts, "")))
			if got := resolvePT(t, s, "wf", []byte(doc), run.StageTypeAcceptance); !slices.Equal(got, tc.want) {
				t.Errorf("%s: resolved %+v, want %+v", tc.name, got, tc.want)
			}
		}
	})

	t.Run("deployment input is irrelevant", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			target string
			hosts  []string
			want   []concurrency.GroupRequest
		}{
			{"named+remote", ptNamed, remote, offHost},
			{"named+local", ptNamed, []string{"localhost:8090"}, local},
			{"none+local", ptNone, []string{"localhost:8090"}, local},
			{"none+remote", ptNone, remote, offHost},
		} {
			with := mustValidSpec(t, ptDoc(deployStanza("deploy"), ptAcceptance("acceptance", tc.target, tc.hosts, ptDeploymentInput)))
			without := mustValidSpec(t, ptDoc(deployStanza("deploy"), ptAcceptance("acceptance", tc.target, tc.hosts, "")))
			gotWith := resolvePT(t, s, "wf", []byte(with), run.StageTypeAcceptance)
			gotWithout := resolvePT(t, s, "wf", []byte(without), run.StageTypeAcceptance)
			if !slices.Equal(gotWith, tc.want) || !slices.Equal(gotWithout, tc.want) {
				t.Errorf("%s: with deployment input %+v, without %+v; want both %+v", tc.name, gotWith, gotWithout, tc.want)
			}
		}
	})

	t.Run("selection follows execution", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			first, later []string
			want         []concurrency.GroupRequest
		}{
			{"first local, later id acceptance remote", []string{"localhost:8090"}, remote, local},
			{"first remote, later id acceptance local", remote, []string{"localhost:8090"}, offHost},
		} {
			doc := mustValidSpec(t, ptDoc(ptAcceptance("smoke", "", tc.first, ""), ptAcceptance("acceptance", "", tc.later, "")))
			runRow := &run.Run{Repo: "org/one", WorkflowID: "wf", WorkflowSpec: []byte(doc)}
			if served := s.resolveAcceptanceEgressTargetHosts(context.Background(), runRow); !slices.Equal(served, tc.first) {
				t.Fatalf("%s: served egress list %q, want the first acceptance stage's %q", tc.name, served, tc.first)
			}
			if got := resolvePT(t, s, "wf", []byte(doc), run.StageTypeAcceptance); !slices.Equal(got, tc.want) {
				t.Errorf("%s: resolved %+v, want %+v (classified from the FIRST acceptance stage)", tc.name, got, tc.want)
			}
		}
	})

	t.Run("selection failures classify local", func(t *testing.T) {
		remoteDoc := []byte(mustValidSpec(t, ptDoc(ptAcceptance("acceptance", "", remote, ""))))
		noAcceptance := []byte(mustValidSpec(t, ptDoc(specStage(run.StageTypePlan, ""))))
		for _, tc := range []struct {
			name       string
			workflowID string
			doc        []byte
		}{
			{"nil spec", "wf", nil},
			{"unparseable spec", "wf", []byte("version: \"2\"\nworkflows: [not, a, map\n")},
			{"unknown workflow id", "other", remoteDoc},
			{"no acceptance stage", "wf", noAcceptance},
		} {
			if got := resolvePT(t, s, tc.workflowID, tc.doc, run.StageTypeAcceptance); !slices.Equal(got, local) {
				t.Errorf("%s: resolved %+v, want %+v", tc.name, got, local)
			}
		}
	})

	t.Run("other stage types unchanged", func(t *testing.T) {
		doc := []byte(mustValidSpec(t, ptDoc(
			specStage(run.StageTypePlan, ""),
			specStage(run.StageTypeImplement, ""),
			specStage(run.StageTypeReview, ""),
			deployStanza("deploy"),
			ptAcceptance("acceptance", ptNamed, []string{"localhost:8090"}, ""),
		)))
		if got := resolvePT(t, s, "wf", doc, run.StageTypeAcceptance); !slices.Equal(got, local) {
			t.Fatalf("fixture: acceptance resolved %+v, want %+v (host-local)", got, local)
		}
		impl := concurrency.GroupRequest{Key: "local-implement:h1", Limit: concurrency.DefaultLimit}
		for typ, want := range map[run.StageType][]concurrency.GroupRequest{
			run.StageTypePlan:      offHost,
			run.StageTypeImplement: {impl, ptCp},
			run.StageTypeReview:    offHost,
			run.StageTypeDeploy:    offHost,
		} {
			if got := resolvePT(t, s, "wf", doc, typ); !slices.Equal(got, want) {
				t.Errorf("%s: resolved %+v, want %+v (no preview-target group)", typ, got, want)
			}
		}
	})
}

// TestResolveStageConcurrency_ThisRepositoryAcceptanceUnchanged: this
// repository's feature_change acceptance stage declares {group:
// preview-target, scope: host} and is host-local, so the A8 default and the
// declaration deduplicate by key and the resolved set is main's
// [host:h1:preview-target, host:h1:capacity], with one preview-target entry.
func TestResolveStageConcurrency_ThisRepositoryAcceptanceUnchanged(t *testing.T) {
	path := filepath.Join(repoRoot(t), ".fishhawk", "workflows.yaml")
	doc, err := os.ReadFile(path) //nolint:gosec // fixed in-repo spec path
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	parsed, err := spec.ParseBytes(doc)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	wf, ok := parsed.Workflows["feature_change"]
	if !ok {
		t.Fatalf("%s declares no feature_change workflow; update this test's precondition", path)
	}
	i := slices.IndexFunc(wf.Stages, func(st spec.Stage) bool { return st.ID == "acceptance" })
	if i < 0 {
		t.Fatalf("%s feature_change declares no acceptance stage; update this test's precondition", path)
	}
	st := wf.Stages[i]
	declares := st.Concurrency != nil && slices.ContainsFunc(st.Concurrency.Groups, func(g spec.StageConcurrencyGroup) bool {
		return g.Group == concurrency.PreviewTargetGroupName && g.Scope == spec.ConcurrencyScopeHost
	})
	if !declares || (st.Target != nil && st.Target.StageEnvironment) {
		t.Fatalf("precondition: %s feature_change acceptance must declare {group: preview-target, scope: host} and not opt into stage_environment; this test pins that this repository's acceptance set is unchanged by ADR-094 A8, so revisit it with the spec", path)
	}

	s := New(Config{Addr: "127.0.0.1:0"})
	runRow := &run.Run{Repo: "kuhlman-labs/fishhawk", WorkflowID: "feature_change", WorkflowSpec: doc}
	got, err := s.resolveStageConcurrency(context.Background(), runRow, &run.Stage{Type: run.StageTypeAcceptance}, "h1", hostLimits{capacity: ptCapLimit})
	want := []concurrency.GroupRequest{ptG, ptCp}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("resolved %+v, %v; want main's %+v", got, err, want)
	}
	n := 0
	for _, g := range got {
		if g.Key == ptG.Key {
			n++
		}
	}
	if n != 1 {
		t.Errorf("preview-target entries = %d, want exactly 1", n)
	}
}
