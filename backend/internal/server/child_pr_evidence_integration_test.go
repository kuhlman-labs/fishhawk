package server

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/artifact"
	"github.com/kuhlman-labs/fishhawk/backend/internal/bundle"
	"github.com/kuhlman-labs/fishhawk/backend/internal/defaultbranch"
	"github.com/kuhlman-labs/fishhawk/backend/internal/orchestrator"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/run"
	"github.com/kuhlman-labs/fishhawk/backend/internal/tracestore"
)

// Use the runner's signed fixture as slice zero. Its siblings have separate
// keys. The last delivery drives the real child and parent state machines.
type evidenceFamily struct {
	*childWire
	parent, impl uuid.UUID
	gh           *prBodyCapturingGitHub
	logs         bytes.Buffer
}

func newEvidenceFamily(t *testing.T) *evidenceFamily {
	t.Helper()
	f := &evidenceFamily{childWire: newChildWire(t), gh: &prBodyCapturingGitHub{consolidateGitHub: newConsolidateGitHub()}, impl: uuid.New()}
	if err := f.pool.QueryRow(t.Context(), "SELECT decomposed_from FROM runs WHERE id=$1", f.Run).Scan(&f.parent); err != nil {
		t.Fatal(err)
	}
	f.exec(t, "UPDATE runs SET state='running'")
	f.exec(t, `UPDATE runs SET installation_id=42, issue_context='{"number":6199,"title":"Consolidate"}' WHERE id=$1`, f.parent)
	return f
}

// Attach the parent after failed attempts so the test can drive dispatch
// clocks directly, independent of the retry scheduler.
func (f *evidenceFamily) wire(t *testing.T, n int, partial bool) {
	t.Helper()
	planID := uuid.New()
	f.exec(t, `INSERT INTO stages(id,run_id,sequence,stage_type,executor_kind,executor_ref,state) VALUES
	($1,$2,0,'plan','agent','claude-code','succeeded'),($3,$2,1,'implement','agent','claude-code','awaiting_children'),
	($4,$2,2,'review','human','owner','pending')`, planID, f.parent, f.impl, uuid.New())
	p := plan.Plan{Summary: "Check each child.", Decomposition: &plan.Decomposition{}}
	if partial {
		p.Delivery = plan.DeliveryPartial
	}
	for i := range n {
		title := fmt.Sprintf("Part %d", i)
		if n > 3 {
			title += strings.Repeat("t", 200)
		}
		p.Decomposition.SubPlans = append(p.Decomposition.SubPlans, plan.SubPlanSummary{Title: title})
	}
	arts := newFakeArtifactRepo()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	version := "standard_v1"
	if _, err = arts.Create(t.Context(), artifact.CreateParams{StageID: planID, Kind: artifact.KindPlan, SchemaVersion: &version, Content: raw}); err != nil {
		t.Fatal(err)
	}
	cfg := f.server.cfg
	cfg.Logger = slog.New(slog.NewTextHandler(&f.logs, nil))
	o := &orchestrator.Orchestrator{Runs: cfg.RunRepo, Audit: cfg.AuditRepo, GitHub: f.gh, Artifacts: arts, DefaultBranch: defaultbranch.Static("main"), Logger: cfg.Logger, ExternalURL: "https://example.test/"}
	cfg.Orchestrator = o
	f.server = New(cfg)
	o.ConsolidatedReview = nil // reviewer dispatch is exercised separately
}

func (f *evidenceFamily) sibling(t *testing.T, index int, body string) func() uuid.UUID {
	t.Helper()
	id, stage := uuid.New(), uuid.New()
	f.exec(t, `INSERT INTO runs(id,repo,workflow_id,workflow_sha,trigger_source,decomposed_from,slice_index,state)
	VALUES($1,'example/handoff','wf','sha','cli',$2,$3,'running')`, id, f.parent, index)
	f.exec(t, `INSERT INTO stages(id,run_id,sequence,stage_type,executor_kind,executor_ref,state,dispatched_at)
	VALUES($1,$2,0,'implement','agent','claude-code','running',$3)`, stage, id, f.A)
	priv, _ := f.server.cfg.SigningRepo.(*signingFake).issue(t, id)
	m := map[string]any{"outcome": "pushed", "branch": fmt.Sprintf("fishhawk/run-%.8s/slice-%d", f.parent.String(), index), "head_sha": f.Head, "base_sha": f.Base, "files_changed_count": 1}
	if body != "" {
		m["body"] = body
	}
	raw, _ := json.Marshal(m)
	return func() uuid.UUID {
		t.Helper()
		if w := shipPRRequest(t, f.server, id, stage, priv, raw, ""); w.Code != 200 {
			t.Fatalf("sibling report HTTP %d", w.Code)
		}
		rows, err := f.server.cfg.AuditRepo.ListForRunByCategory(t.Context(), id, "child_pushed")
		if err != nil || len(rows) != 1 || orchestrator.ChildPushedPRBody(rows[0].Payload) != body {
			t.Fatal("sibling push not committed")
		}
		return id
	}
}

func (f *evidenceFamily) forgeBody(t *testing.T) string {
	t.Helper()
	got := f.gh.capturedBodies()
	if len(got) != 1 {
		t.Fatalf("consolidated opens=%d", len(got))
	}
	body := got[0]
	base := "https://example.test"
	if len(body)+len(base) > 65536 && strings.Contains(body, "more slices omitted") {
		base = ""
	}
	if len([]byte(body)) > 65536 || !utf8.ValidString(body) || strings.Count(body, "\n## Notes\n") != 1 || strings.Count(body, "_Opened by [Fishhawk]") != 1 || !strings.Contains(body, f.impl.String()) || !strings.HasSuffix(body, base+"/v0/runs/"+f.parent.String()+"/audit`._\n") {
		t.Fatalf("invalid forge body or parent footer, %d bytes", len(body))
	}
	for _, v := range []string{f.Run.String(), f.Stage.String(), f.Hash, f.Digest, "handoff-tail-6199", run.StageAttemptToken(&f.A)} {
		if strings.Contains(body, v) {
			t.Fatal("private evidence in forge body")
		}
	}
	return body
}

func (f *evidenceFamily) get(t *testing.T, path string, status int) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	f.server.registerRoutes(mux)
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", path, nil)
	mux.ServeHTTP(w, withIdentity(req, memberIdentity()))
	if w.Code != status {
		t.Fatalf("GET %s HTTP %d, want %d", path, w.Code, status)
	}
	return w
}

// Resolve the public short reference through visible runs and stages. Hash
// the exact returned compressed bytes and independently decode the event.
func (f *evidenceFamily) readTrace(t *testing.T, state, actual string, status int) {
	t.Helper()
	var runs struct{ Items []runResponse }
	if err := json.Unmarshal(f.get(t, "/v0/runs?repo=example/handoff", 200).Body.Bytes(), &runs); err != nil {
		t.Fatal(err)
	}
	var child uuid.UUID
	for _, r := range runs.Items {
		if r.DecomposedFrom != nil && *r.DecomposedFrom == f.parent && strings.HasPrefix(r.ID.String(), f.Run.String()[:8]) {
			child = r.ID
		}
	}
	if child != f.Run {
		t.Fatal("child reference unresolved")
	}
	var stages struct{ Items []stageResponse }
	if err := json.Unmarshal(f.get(t, "/v0/runs/"+child.String()+"/stages", 200).Body.Bytes(), &stages); err != nil {
		t.Fatal(err)
	}
	var stage uuid.UUID
	for _, s := range stages.Items {
		if s.Type == "implement" {
			stage = s.ID
		}
	}
	if stage != f.Stage {
		t.Fatal("implement stage unresolved")
	}
	f.store.reads = nil
	w := f.get(t, "/v0/stages/"+stage.String()+"/trace", status)
	h := w.Header()
	expected, digest := h.Get("X-Fishhawk-Expected-Child-PR-Bundle-SHA256"), h.Get("X-Fishhawk-Expected-Child-PR-Body-SHA256")
	if h.Get("X-Fishhawk-Child-PR-Copy") != state {
		t.Fatal("wrong protected copy disposition")
	}
	if status != 200 {
		if expected != "" || digest != "" || strings.Contains(w.Body.String(), f.Digest) {
			t.Fatal("proof in error")
		}
		return
	}
	raw := w.Body.Bytes()
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != actual || h.Get("X-Fishhawk-Content-Hash") != actual || expected != f.Hash || digest != f.Digest {
		t.Fatal("actual or protected identity changed")
	}
	if state == "unavailable" {
		if expected == actual {
			t.Fatal("replacement authenticated")
		}
		return
	}
	pub := f.server.cfg.SigningRepo.(*signingFake).keys[child].Public().(ed25519.PublicKey)
	sig, _ := hex.DecodeString(f.Signature)
	if !ed25519.Verify(pub, sum[:], sig) || !bytes.Equal(raw, f.Gzip) {
		t.Fatal("signature or bytes changed")
	}
	lines, err := bundle.ReadEvents(raw)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range lines {
		if line.Kind != "child_pr_body" {
			continue
		}
		n++
		var data map[string]string
		if json.Unmarshal(line.Data, &data) != nil || len(data) != 1 || fmt.Sprintf("%x", sha256.Sum256([]byte(data["body"]))) != digest || data["body"] != f.Body || strings.Count(data["body"], "handoff-tail-6199") != 1 {
			t.Fatal("decoded handoff mismatch")
		}
	}
	if n != 1 {
		t.Fatal("missing unique recovery event")
	}
}

func TestChildPushEvidence_ThreeSlices(t *testing.T) {
	for _, mode := range []string{"cut", "drop", "denied", "expired", "replaced", "afterDenied", "afterExpired", "afterReplaced"} {
		t.Run(mode, func(t *testing.T) {
			f := newEvidenceFamily(t)
			f.wire(t, 3, false)
			last := f.sibling(t, 1, "")
			right := f.sibling(t, 2, "## Test plan\nright test\n## Notes\nright note")
			f.upload(t)
			vector, loss := "truncated", "cut before consolidation"
			if mode == "drop" {
				vector, loss = "dropped_over_cap", "dropped the PR text"
			}
			f.post(t, vector, nil)
			e, _ := f.newest(t, "child_pushed")
			f.binding(t, e, "pushed")
			if bytes.Contains(e.Payload, []byte("handoff-tail-6199")) || strings.Contains(f.Reports[vector].JSON, "handoff-tail-6199") {
				t.Fatal("tail already in report")
			}
			right()
			change := func() (string, string, int) {
				switch strings.ToLower(mode) {
				case "expired", "afterexpired":
					f.store.getErr = tracestore.ErrNotFound
					return "", "", 410
				case "denied", "afterdenied":
					f.store.getErr = tracePRDenied{}
					return "", "", 500
				case "replaced", "afterreplaced":
					return "unavailable", f.replace(t), 200
				}
				return "verified", f.Hash, 200
			}
			after := strings.HasPrefix(mode, "after")
			state, hash, code := "verified", f.Hash, 200
			if !after {
				state, hash, code = change()
			}
			// A missing append and an intentionally empty report can look
			// alike in Notes. Observe the chain at the forge call itself.
			f.gh.onOpenPR = func() {
				var count int
				err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_entries e
					JOIN runs r ON r.id=e.run_id WHERE r.decomposed_from=$1 AND e.category='child_pushed'`, f.parent).Scan(&count)
				if err != nil || count != 3 {
					t.Error("forge called before all three durable pushes")
				}
			}
			middle := last()
			body := f.forgeBody(t)
			_, notes, _ := strings.Cut(body, "\n## Notes\n")
			parts := strings.Split(notes, "\n### Slice ")
			if len(parts) != 4 || !strings.HasPrefix(parts[1], "0: Part 0 (run 11111111)") || !strings.HasPrefix(parts[2], "1: Part 1 (run "+middle.String()[:8]+")") || !strings.HasPrefix(parts[3], "2: Part 2 (run ") || !strings.Contains(parts[3], "> right note") || !strings.Contains(body, "> right test") || !strings.Contains(body, "\nCloses #6199\n") {
				t.Fatal("ordered Notes or sibling evidence lost")
			}
			if !strings.Contains(parts[2], "No PR text was recorded for this slice") || !strings.Contains(parts[2], "child_pushed audit entry") || strings.Contains(parts[2], "trace") {
				t.Fatal("bodyless final slice misrepresented")
			}
			if !strings.Contains(parts[1], loss) || strings.Contains(parts[1], "implement-stage redacted trace") != (state == "verified") || strings.Contains(parts[1], "Omitted text is unavailable") != (state != "verified") {
				t.Fatal("wrong fan-in loss or recovery")
			}
			if after {
				state, hash, code = change()
			}
			f.readTrace(t, state, hash, code)
		})
	}
}

func TestChildPushEvidence_AttemptChain(t *testing.T) {
	for _, mode := range []string{"resume", "rearm", "retry", "baseline", "unknown", "changed"} {
		t.Run(mode, func(t *testing.T) {
			f := newEvidenceFamily(t)
			if mode == "baseline" {
				priv := f.server.cfg.SigningRepo.(*signingFake).keys[f.Run]
				if w := shipRequest(t, f.server, f.Run, f.Stage, "redacted", priv, f.Baseline, ""); w.Code != 202 {
					t.Fatalf("baseline HTTP %d", w.Code)
				}
			} else {
				f.upload(t)
			}
			upload := f.entries(t, "trace_uploaded")[0]
			verified := mode == "resume" || mode == "rearm" || mode == "retry"
			status, final := "truncated", "resumed"
			switch mode {
			case "changed":
				f.wire(t, 1, false)
				f.post(t, "omitted", func(m map[string]any) { m["body"] = "## Notes\nnew generation" + orchestrator.ChildPRCutSuffix })
			default:
				source := "checkpoint"
				if mode == "retry" {
					source, status, final = "aggressive_retry", "dropped_over_cap", "resume_after_retry"
				}
				if mode == "baseline" {
					source = "checkpoint_omitted"
				}
				if mode == "unknown" {
					f.post(t, source, func(m map[string]any) {
						for _, k := range []string{"pr_body_sha256", "pr_body_bundle_sha256", "pr_body_trace_attempt"} {
							delete(m, k)
						}
						m["pr_body_copy"] = "unknown"
					})
				} else {
					f.post(t, source, nil)
				}
				cp, fields := f.newest(t, CategoryPushResumeCheckpoint)
				if fields["pr_body_status"] != status || (mode == "retry" && fields["pr_body"] != nil) {
					t.Fatal("checkpoint loss not retained")
				}
				f.redispatch(t, &f.B)
				f.dispatch(t, true, "v1")
				f.assertRows(t, cp, "served", 0)
				served := f.dispatch(t, false, "v1")
				if served.HeldCommitPRBodyStatus != status || (mode == "retry" && served.HeldCommitPRBody != "") {
					t.Fatal("dispatch fabricated held text")
				}
				f.assertRows(t, cp, "served", 1)
				if mode == "rearm" {
					f.post(t, "rearm", nil)
					next, m := f.newest(t, CategoryPushResumeCheckpoint)
					if next.ID == cp.ID || m["pr_body_status"] != "truncated" {
						t.Fatal("re-arm lost original cut")
					}
					f.redispatch(t, &f.C)
					f.dispatch(t, false, "v1")
					f.assertRows(t, next, "served", 1)
					final = "resume_after_rearm"
				}
				f.wire(t, 1, false)
				f.post(t, final, nil)
			}
			push, m := f.newest(t, "child_pushed")
			if len(f.entries(t, "trace_uploaded")) != 1 || m["head_sha"] != f.Head || (mode != "changed" && m["pr_body_prior_status"] != status) {
				t.Fatal("origin replaced or prior loss missing")
			}
			body := f.forgeBody(t)
			if !strings.Contains(body, "cut before consolidation") && !strings.Contains(body, "dropped the PR text") {
				t.Fatal("upstream loss silent")
			}
			if strings.Contains(body, "implement-stage redacted trace") != verified {
				t.Fatal("wrong resume disposition")
			}
			if verified {
				b := f.binding(t, push, "pushed")
				if b.UploadEntryID == nil || *b.UploadEntryID != upload.ID || b.UploadAttempt == nil || *b.UploadAttempt != run.StageAttemptToken(&f.A) || b.Attempt == *b.UploadAttempt {
					t.Fatal("origin and consumer were conflated")
				}
				f.readTrace(t, "verified", f.Hash, 200)
			} else if mode == "unknown" {
				if !strings.Contains(body, "Recovery is unverified") {
					t.Fatal("unconfirmed draft promoted")
				}
			} else if !strings.Contains(body, "Omitted text is unavailable") || (mode == "changed" && !strings.Contains(body, "new generation")) {
				t.Fatal("lost refreshed input or omission")
			}
		})
	}
}

func TestChildPushEvidence_Wide(t *testing.T) {
	for _, n := range []int{41, 3000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f := newEvidenceFamily(t)
			f.wire(t, n, true)
			if n == 41 {
				for i := 1; i < n; i++ {
					f.sibling(t, i, "## Test plan\n"+strings.Repeat("x", 1000))()
				}
			} else {
				// Seed a settled history larger than one repository page.
				f.exec(t, `INSERT INTO runs(id,repo,workflow_id,workflow_sha,trigger_source,decomposed_from,slice_index,state)
				SELECT gen_random_uuid(),'example/handoff','wf','sha','cli',$1,i,'succeeded' FROM generate_series(1,$2::int) i`, f.parent, n-1)
			}
			f.upload(t)
			f.post(t, "truncated", nil)
			body := f.forgeBody(t)
			_, notes, _ := strings.Cut(body, "\n## Notes\n")
			shown := strings.Count("\n"+notes, "\n### Slice ")
			if !strings.Contains(body, "\nRefs #6199\n") || strings.Contains(body, "Closes #6199") || !strings.Contains(notes, "can become unavailable") {
				t.Fatal("lost partial footer or recovery")
			}
			if n == 41 {
				if shown != n || !strings.Contains(body, "## Test plan") || !strings.Contains(notes, "child_pushed.pr_body") {
					t.Fatal("wide notes or budget marker lost")
				}
			} else if shown == 0 || shown >= n || strings.Contains(body, "## Test plan") || strings.Contains(body, "Part ") || !strings.Contains(notes, fmt.Sprintf("%d more slices omitted. See fishhawk_get_run_status children_status.children", n-shown)) {
				t.Fatal("incorrect overflow on actual forge request")
			}
		})
	}
}

// The actual trace upload hash is public. Allow it only in the existing
// content_hash field. Inspect nested JSON as well as plain renderings.
func (f *evidenceFamily) projectionLeak(value any) bool {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			if f.projectionLeak(item) {
				return true
			}
		}
	case map[string]any:
		for k, item := range v {
			if k == "content_hash" && item == f.Hash {
				continue
			}
			if f.projectionLeak(k) || f.projectionLeak(item) {
				return true
			}
		}
	case string:
		for _, secret := range []string{f.Digest, f.Hash, run.StageAttemptToken(&f.A), "handoff-tail-6199", "pr_body_bundle_sha256", "pr_body_sha256", "pr_body_trace_attempt", "pr_body_report_attempt", "pr_body_run_id", "pr_body_stage_id", "pr_body_copy", "pr_body_resumed", "upload_attempt", "upload_entry_id", "bundle_sha256", "body_sha256"} {
			if strings.Contains(v, secret) {
				return true
			}
		}
	}
	return false
}

func TestChildPREvidence_NoProjectionLeaks(t *testing.T) {
	f := newEvidenceFamily(t)
	f.upload(t)
	f.post(t, "checkpoint", nil)
	f.redispatch(t, &f.B)
	check := func(name string, raw []byte) {
		t.Helper()
		var data any
		if err := json.Unmarshal(raw, &data); err != nil {
			t.Fatalf("%s not JSON", name)
		}
		t.Run(strings.ReplaceAll(strings.TrimPrefix(name, "/"), "/", "-"), func(t *testing.T) {
			if f.projectionLeak(data) {
				t.Fatal("private comparison in projection")
			}
		})
	}
	for _, preview := range []bool{true, false} {
		path := "/v0/stages/" + f.Stage.String() + "/prompt"
		if preview {
			path += "-render"
		}
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set(childPRHeader, "v1")
		req.Header.Set(runnerCapabilitiesHeader, trainRunnerCapabilities)
		if !preview {
			req.Header.Set("X-Fishhawk-Signature", f.PromptSig)
		}
		w := httptest.NewRecorder()
		f.server.Handler().ServeHTTP(w, req)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "held_commit_pr_body_status") {
			t.Fatal("missing held prompt")
		}
		check(fmt.Sprintf("prompt preview=%t", preview), w.Body.Bytes())
	}
	f.wire(t, 1, false)
	f.post(t, "resumed", nil)
	push, _ := f.newest(t, "child_pushed")
	f.binding(t, push, "pushed")
	body := f.forgeBody(t)
	t.Run("forge", func(t *testing.T) {
		if f.projectionLeak(body) {
			t.Fatal("private forge projection")
		}
	})
	replacement := f.replace(t)
	f.readTrace(t, "unavailable", replacement, 200)
	entries, err := f.server.cfg.AuditRepo.ListForRun(t.Context(), f.Run)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		check("persisted "+entry.Category, entry.Payload)
	}
	path := "/v0/runs/" + f.Run.String()
	for _, suffix := range []string{"/audit", "/audit?chain=true", "/audit?category=child_pushed", "/audit?category=" + CategoryPushResumeCheckpoint, "/status-comment", "/diagnostics"} {
		w := f.get(t, path+suffix, 200)
		check(suffix, w.Body.Bytes())
		if strings.HasPrefix(suffix, "/audit") && !strings.Contains(w.Body.String(), "child_pushed") && !strings.Contains(w.Body.String(), CategoryPushResumeCheckpoint) {
			t.Errorf("missing evidence in %s", suffix)
		}
		if suffix == "/audit" && (!strings.Contains(w.Body.String(), f.Hash) || !strings.Contains(w.Body.String(), replacement)) {
			t.Error("actual trace identities disappeared")
		}
	}
	f.server.cfg.SigningRepo = &exportSigningFake{}
	for _, path := range []string{"/v0/audit", "/v0/audit/export?include_global=false&run_id=" + f.Run.String()} {
		w := f.get(t, path, 200)
		label, _, _ := strings.Cut(path, "?")
		check(label, w.Body.Bytes())
		if !strings.Contains(w.Body.String(), "child_pushed") || !strings.Contains(w.Body.String(), CategoryPushResumeCheckpoint) {
			t.Error("missing push or checkpoint in global feed/export")
		}
	}
	f.store.reads = nil
	f.store.getErr = tracestore.ErrNotFound
	check("trace error", f.get(t, "/v0/stages/"+f.Stage.String()+"/trace", 410).Body.Bytes())
	t.Run("logs", func(t *testing.T) {
		if f.logs.Len() == 0 || f.projectionLeak(f.logs.String()) {
			t.Fatal("missing or private diagnostic")
		}
	})

	// A real reviewer consumes this same upload as gate evidence, without
	// consulting the association or copying any trace narrative.
	std := approvingFake()
	s, au, parent, stage, _ := personaImplRun(t, personaSpec(personaSpecOpts{}), std, approvingFake(), "codex/"+personaAgentModel)
	rr := s.cfg.RunRepo.(*orchestratorRepo)
	c := rr.seedDecomposedChild(parent.ID, 0, run.StateSucceeded)
	impl := rr.seedStage(c.ID, 1, run.StageStateSucceeded)
	impl.Type = run.StageTypeImplement
	s.cfg.TraceStore = &hashKeyedTraceStore{bodies: map[string][]byte{f.Hash: f.Gzip}}
	au.seeded = append(au.seeded, makeTraceUploadedEntry(t, 1, c.ID, impl.ID, "redacted", f.Hash))
	ctx := withReviewRoundSource(t.Context(), reviewRoundSource{Origin: reviewRoundOriginConsolidated, BaseSHA: "main"})
	s.runImplementReviews(ctx, parent.ID, stage.ID, reviewInjectionDiff(), nil, fanInHead, nil)
	calls := reviewerCalls(std)
	t.Run("reviewer", func(t *testing.T) {
		if len(calls) != 1 || !strings.Contains(calls[0], c.ID.String()[:8]) || f.projectionLeak(calls[0]) || strings.Contains(calls[0], f.Stage.String()) {
			t.Fatal("reviewer missing child reference or exposed private draft")
		}
	})
}

// The original verified push survives in the chain. Only the later append
// fails. An unconditional advance must still open the PR without its draft.
func TestChildPushEvidence_StaleSuccess(t *testing.T) {
	f := newEvidenceFamily(t)
	f.upload(t)
	f.post(t, "truncated", nil)
	old, _ := f.newest(t, "child_pushed")
	f.binding(t, old, "pushed")
	next := old.Timestamp.Add(time.Second)
	f.redispatch(t, &next)
	f.exec(t, "UPDATE stages SET state='running' WHERE id=$1", f.Stage)
	f.exec(t, `CREATE FUNCTION reject_push() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.category='child_pushed' THEN RAISE EXCEPTION 'push append refused'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER refuse_push BEFORE INSERT ON audit_entries FOR EACH ROW EXECUTE FUNCTION reject_push()`)
	f.wire(t, 1, false)
	f.post(t, "recorded", func(m map[string]any) {
		m["head_sha"] = strings.Repeat("d", 40)
		m["pr_body_report_attempt"] = run.StageAttemptToken(&next)
	})
	rows := f.entries(t, "child_pushed")
	body := f.forgeBody(t)
	if len(rows) != 1 || rows[0].ID != old.ID || !strings.Contains(body, "could not be read") || strings.Contains(body, "implement-stage redacted trace") || strings.Contains(body, "## Test plan") || len(f.store.reads) != 0 {
		t.Fatal("stale success supplied narrative or triggered a lookup")
	}
}
