//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kuhlman-labs/fishhawk/runner/internal/agent"
	"github.com/kuhlman-labs/fishhawk/runner/internal/gateiso"
	"github.com/kuhlman-labs/fishhawk/runner/internal/upload"
)

func outputRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	orig := verifyOutputBase
	verifyOutputBase = root
	t.Cleanup(func() { verifyOutputBase = orig })
	return root
}

func outputLeaf(base string) string {
	return filepath.Join(base, fmt.Sprintf("fishhawk-verify-output-%d", os.Geteuid()))
}

func requireOutputOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func readOutput(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	requireOutputOK(t, err)
	return string(data)
}

func expectedOutput(s string) string {
	const marker = "\n... [verify output truncated] ...\n"
	if len(s) <= 8388608 {
		return s
	}
	head := (8388608 - len(marker)) / 2
	tail := 8388608 - len(marker) - head
	return s[:head] + marker + s[len(s)-tail:]
}

func TestVerifyOutput_File(t *testing.T) {
	root := outputRoot(t)
	for _, size := range []int{0, 8388607, 8388608, 8388609} {
		raw := ""
		if size != 0 {
			raw = "HEAD" + strings.Repeat("a", size/2-4) + strings.Repeat("b", size-size/2-4) + "TAIL"
		}
		path, _, w, c := saveVerifyOutput(root, raw)
		requireOutputOK(t, w)
		requireOutputOK(t, c)
		if filepath.Dir(path) != outputLeaf(root) || !regexp.MustCompile(`^verify-v1-[a-f0-9]{32}\.log$`).MatchString(filepath.Base(path)) {
			t.Fatalf("unexpected path %q", path)
		}
		for p, want := range map[string]os.FileMode{path: 0600, filepath.Dir(path): os.ModeDir | 0700} {
			st, err := os.Lstat(p)
			requireOutputOK(t, err)
			if st.Mode() != want {
				t.Errorf("mode %s = %v want %v (update runner README)", p, st.Mode(), want)
			}
		}
		if got := readOutput(t, path); got != expectedOutput(raw) {
			t.Errorf("%d bytes: unexpected contents, got %d bytes (update runner README)", size, len(got))
		}
	}
	s := hostVerifyOutput
	name := "verify-v1-" + strings.Repeat("a", 32) + ".log"
	s.name = func() string { return name }
	existing := filepath.Join(outputLeaf(root), name)
	requireOutputOK(t, os.WriteFile(existing, []byte("collision"), 0600))
	requireOutputOK(t, os.Chtimes(existing, time.Unix(1, 0), time.Unix(1, 0)))
	path, _, w, c := s.save(root, "replacement")
	got, err := os.ReadFile(existing)
	if path != "" || !errors.Is(w, unix.EEXIST) || c != nil || err != nil || string(got) != "collision" {
		t.Fatalf("collision modified old entry: path=%s write=%v cleanup=%v read=%v value=%q", path, w, c, err, got)
	}
}

func TestVerifyOutput_Directory(t *testing.T) {
	root := outputRoot(t)
	t.Setenv("HOME", root)
	t.Setenv("TMPDIR", root)
	t.Chdir(root)
	want := "/var/tmp"
	if runtime.GOOS == "darwin" {
		want = "/private/var/tmp"
	}
	if defaultVerifyOutputBase() != want {
		t.Fatal("verify output follows environment or cwd (update runner README)")
	}
	if err := checkVerifyOutputGit(-1); !errors.Is(err, unix.EBADF) {
		t.Errorf("unexpected .git lookup error ignored: %v", err)
	}
	if dir, err := openVerifyOutputDir(root, os.Geteuid()+1); err == nil || dir != nil || !strings.Contains(err.Error(), "runner-owned") {
		t.Fatalf("foreign owner accepted: %v", err)
	}
	for _, tc := range []string{"ancestor link", "leaf link", "file", "permissive", "ancestor gitfile", "ancestor gitdir", "leaf gitfile", "leaf gitdir", "leaf gitlink", "missing parent"} {
		t.Run(tc, func(t *testing.T) {
			base := outputRoot(t)
			leaf := outputLeaf(base)
			target := t.TempDir()
			requireOutputOK(t, os.Chmod(target, 0700))
			switch tc {
			case "ancestor link":
				link := filepath.Join(base, "alias")
				requireOutputOK(t, os.Symlink(target, link))
				base = link
			case "leaf link":
				requireOutputOK(t, os.Symlink(target, leaf))
			case "file":
				requireOutputOK(t, os.WriteFile(leaf, []byte("file"), 0600))
			case "permissive":
				requireOutputOK(t, os.Mkdir(leaf, 0700))
				requireOutputOK(t, os.Chmod(leaf, 0755))
			case "missing parent":
				base = filepath.Join(base, "missing")
			default:
				p := base
				if strings.HasPrefix(tc, "leaf") {
					requireOutputOK(t, os.Mkdir(leaf, 0700))
					p = leaf
				} else {
					base = filepath.Join(p, "sub")
					requireOutputOK(t, os.Mkdir(base, 0700))
				}
				git := filepath.Join(p, ".git")
				switch {
				case strings.HasSuffix(tc, "dir"):
					requireOutputOK(t, os.Mkdir(git, 0700))
				case strings.HasSuffix(tc, "link"):
					requireOutputOK(t, os.Symlink("missing", git))
				default:
					requireOutputOK(t, os.WriteFile(git, []byte("gitdir: elsewhere"), 0600))
				}
			}
			path, _, w, c := saveVerifyOutput(base, "unsafe")
			entries, err := os.ReadDir(target)
			requireOutputOK(t, err)
			if path != "" || w == nil || c != nil || len(entries) != 0 {
				t.Fatalf("%s: unsafe save path=%q write=%v target entries=%d", tc, path, w, len(entries))
			}
			if strings.Contains(tc, "git") && !strings.Contains(w.Error(), "inside a checkout") {
				t.Errorf("wrong refusal: %v", w)
			}
			if tc == "permissive" {
				st, err := os.Stat(leaf)
				requireOutputOK(t, err)
				if st.Mode().Perm() != 0755 || !strings.Contains(w.Error(), "0700") {
					t.Error("unsafe mode repaired or wrong refusal")
				}
			}
		})
	}
}

func TestVerifyOutput_Retention(t *testing.T) {
	t.Run("age", testVerifyOutputAge)
	t.Run("size pressure", testVerifyOutputSizePressure)
}

func seedOutputFile(t *testing.T, path string, stamp time.Time) {
	t.Helper()
	requireOutputOK(t, os.WriteFile(path, []byte("keep"), 0600))
	requireOutputOK(t, os.Chtimes(path, stamp, stamp))
}

func testVerifyOutputAge(t *testing.T) {
	base := outputRoot(t)
	leaf := outputLeaf(base)
	requireOutputOK(t, os.Mkdir(leaf, 0700))
	now := time.Unix(2000000000, 0)
	boundary := now.Add(-7 * 24 * time.Hour)
	old := boundary.Add(-time.Second)
	name := func(id int) string { return filepath.Join(leaf, fmt.Sprintf("verify-v1-%032x.log", id)) }
	expired, current, exact, young, near := name(1), name(2), name(3), name(4), name(5)+".bak"
	link, target, dir := name(6), filepath.Join(base, "target"), name(7)
	child := filepath.Join(dir, filepath.Base(expired))
	requireOutputOK(t, os.Mkdir(dir, 0700))
	for _, p := range []string{expired, current, near, target, child} {
		seedOutputFile(t, p, old)
	}
	seedOutputFile(t, exact, boundary)
	seedOutputFile(t, young, now)
	requireOutputOK(t, os.Symlink(target, link))
	requireOutputOK(t, os.Chtimes(dir, old, old))
	s := hostVerifyOutput
	// Change the expected uid only. The expired regular file otherwise
	// qualifies and must survive until the real-owner sweep.
	sweep := func(uid int) {
		f, err := os.Open(leaf)
		requireOutputOK(t, err)
		defer f.Close()
		_, err = s.sweep(f, filepath.Base(current), uid, now, true)
		requireOutputOK(t, err)
	}
	sweep(os.Geteuid() + 1)
	if _, err := os.Stat(expired); err != nil {
		t.Fatalf("foreign owner lost: %v", err)
	}
	sweep(os.Geteuid())
	if _, err := os.Stat(expired); !os.IsNotExist(err) {
		t.Errorf("expired file survived: %v", err)
	}
	for label, p := range map[string]string{"current": current, "boundary": exact, "young": young, "wrong suffix": near, "link": link, "target": target, "directory": dir, "child": child} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s removed (update runner README if changing retention): %v", label, err)
		}
	}
	// The save itself must sweep with one clock read, excluding its own
	// file even if the injectable clock makes that file appear expired.
	seedOutputFile(t, expired, old)
	calls := 0
	s.now = func() time.Time { calls++; return now }
	p, _, w, c := s.save(base, "new")
	requireOutputOK(t, w)
	requireOutputOK(t, c)
	if _, err := os.Stat(expired); !os.IsNotExist(err) || calls != 1 || readOutput(t, p) != "new" {
		t.Error("save did not sweep once and preserve current file")
	}
}

func testVerifyOutputSizePressure(t *testing.T) {
	now := time.Unix(2000000000, 0)
	boundary := now.Add(-7 * 24 * time.Hour)
	old := boundary.Add(-time.Second)
	root := outputRoot(t)
	dir := outputLeaf(root)
	requireOutputOK(t, os.Mkdir(dir, 0700))
	sparseOutputFiles(t, dir, 268435456, now)
	path := func(id int) string { return filepath.Join(dir, outputTestName(id)) }
	victim, attempt, expired := path(1), path(2), path(3)
	seedOutputFile(t, victim, boundary.Add(time.Hour))
	seedOutputFile(t, attempt, old)
	seedOutputFile(t, expired, old)
	wrong := path(4) + ".bak"
	upper := filepath.Join(dir, "verify-v1-"+strings.Repeat("A", 32)+".log")
	for _, p := range []string{wrong, upper} {
		seedOutputFile(t, p, boundary)
	}
	link, sub := path(5), path(6)
	target := filepath.Join(root, "target")
	seedOutputFile(t, target, boundary)
	requireOutputOK(t, os.Symlink(target, link))
	stamp := unix.NsecToTimespec(boundary.UnixNano())
	requireOutputOK(t, unix.UtimesNanoAt(unix.AT_FDCWD, link, []unix.Timespec{stamp, stamp}, unix.AT_SYMLINK_NOFOLLOW))
	requireOutputOK(t, os.Mkdir(sub, 0700))
	requireOutputOK(t, os.Chtimes(sub, boundary, boundary))
	// Even with a full directory, failed attempts only sweep by age.
	store := hostVerifyOutput
	store.now = func() time.Time { return now }
	store.name = func() string { return filepath.Base(attempt) }
	_, pruned, w, c := store.save(root, "replacement")
	if !errors.Is(w, unix.EEXIST) || c != nil || pruned.files != 0 || readOutput(t, attempt) != "keep" || readOutput(t, victim) != "keep" {
		t.Fatalf("collision triggered size cleanup: %v %v %+v", w, c, pruned)
	}
	if _, err := os.Stat(expired); !os.IsNotExist(err) {
		t.Errorf("collision skipped age cleanup: %v", err)
	}
	requireOutputOK(t, os.Remove(attempt))
	sweep := func(uid int) verifyOutputPruned {
		f, err := os.Open(dir)
		requireOutputOK(t, err)
		defer f.Close()
		pruned, err := store.sweep(f, "", uid, now, true)
		requireOutputOK(t, err)
		return pruned
	}
	if got := sweep(os.Geteuid() + 1); got.files != 0 || readOutput(t, victim) != "keep" {
		t.Fatalf("foreign owner pruned: %+v", got)
	}
	// Replace the directory by name after listing. Stat and unlink must
	// both use the checked directory, even for an identical basename.
	moved := dir + ".moved"
	store.names = func(f *os.File) ([]string, error) {
		names, err := hostVerifyOutput.names(f)
		requireOutputOK(t, os.Rename(dir, moved))
		requireOutputOK(t, os.Mkdir(dir, 0700))
		seedOutputFile(t, victim, boundary)
		return names, err
	}
	got := sweep(os.Geteuid())
	if got.files != 1 || got.bytes != 4 || readOutput(t, victim) != "keep" {
		t.Errorf("wrong size victims or replacement directory touched: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(moved, filepath.Base(victim))); !os.IsNotExist(err) {
		t.Errorf("eligible victim survived: %v", err)
	}
	for _, p := range []string{wrong, upper, link, sub} {
		if _, err := os.Lstat(filepath.Join(moved, filepath.Base(p))); err != nil {
			t.Errorf("ineligible %s removed: %v", p, err)
		}
	}
}

// Inspect the runner's sink and the actual directory before the fake takes
// delivery. Even an unsuccessful upload must see the complete closed file.
type outputUpload struct {
	*crFakeUpload
	t          *testing.T
	log        bytes.Buffer
	path, data string
}

func (u *outputUpload) ShipPullRequest(ctx context.Context, a upload.ShipPullRequestArgs) (*upload.ShipPullRequestResult, error) {
	t := u.t
	log := u.log.String()
	f := a.MergeCandidateFailures
	if len(f) > 8192 || strings.Contains(log, noisyToken) || strings.Contains(log, noisySentinel) {
		t.Error("oversize or unredacted failure log/report")
	}
	signal := logLines(log, "merge_candidate_verify_failure_signal")
	if f != "" {
		var record map[string]string
		if len(signal) != 1 || json.Unmarshal([]byte(signal[0]), &record) != nil || record["head_sha"] != a.HeadSHA || record["failures"] != f {
			t.Error("missing or mismatched signal before upload")
		}
	} else if len(signal) != 0 {
		t.Error("unexpected failure signal")
	}
	saved := logLines(log, "merge_candidate_verify_output_saved")
	if len(saved) > 0 {
		var record map[string]string
		requireOutputOK(t, json.Unmarshal([]byte(saved[0]), &record))
		u.path = record["path"]
		if len(saved) != 1 || len(record) != 3 || record["head_sha"] != a.HeadSHA ||
			filepath.Dir(u.path) != outputLeaf(verifyOutputBase) || !strings.HasPrefix(f, u.path+"\n") ||
			len(signal) != 1 || strings.Index(log, saved[0]) >= strings.Index(log, signal[0]) {
			t.Errorf("saved path not announced before signal: %q", u.path)
		}
		st, err := os.Stat(u.path)
		requireOutputOK(t, err)
		u.data = readOutput(t, u.path)
		if st.Mode() != 0600 {
			t.Errorf("saved mode %v", st.Mode())
		}
		if testing.Verbose() {
			fmt.Fprintf(os.Stderr, "observed path=%q exists=true mode=%04o sentinel(file=%t excerpt=%t tail=%t) credential_found=%t\n", u.path, st.Mode(), strings.Contains(u.data, noisySentinel), strings.Contains(f, noisySentinel), strings.Contains(a.MergeCandidateOutputTail, noisySentinel), strings.Contains(u.data, noisyToken))
		}
	} else if strings.Contains(f, verifyOutputBase) {
		t.Error("path without a saved event")
	}
	return u.crFakeUpload.ShipPullRequest(ctx, a)
}

func outputStage(t *testing.T, cfg config, req mergeCandidateVerifyRequest, deliveryErr error) (*outputUpload, upload.ShipPullRequestArgs) {
	t.Helper()
	u := &outputUpload{t: t, crFakeUpload: &crFakeUpload{err: deliveryErr}}
	var sink io.Writer = &u.log
	if testing.Verbose() {
		sink = io.MultiWriter(sink, os.Stderr)
	}
	code := runMergeCandidateVerifyStage(t.Context(), cfg, req, u, &upload.IssuedKey{PrivateKey: make([]byte, 64)}, sink)
	t.Logf("reports=%d stage exit=%d", len(u.ships), code)
	want := exitOK
	if deliveryErr != nil {
		want = exitFailure
	}
	if len(u.ships) != 1 || code != want {
		t.Fatalf("reports=%d exit=%d want one report, exit %d", len(u.ships), code, want)
	}
	a := u.ships[0]
	if a.Outcome != upload.OutcomeMergeCandidateVerified || a.HeadSHA != req.ExpectedHeadSHA || a.Branch != req.Branch || a.MergeCandidateCandidateID != req.CandidateID || a.MergeCandidateDiffBaseSHA != req.DiffBaseSHA {
		t.Errorf("report lost anchors for %s", req.Branch)
	}
	wire, err := json.Marshal(a)
	requireOutputOK(t, err)
	if bytes.Contains(wire, []byte(noisyToken)) || bytes.Contains(wire, []byte(noisySentinel)) || bytes.Contains(wire, []byte("store diagnostic")) || bytes.Count(wire, []byte(verifyOutputBase)) != len(logLines(u.log.String(), "merge_candidate_verify_output_saved")) {
		t.Error("unexpected local data or credential in report")
	}
	return u, a
}

func TestMergeCandidateVerify_OutputLifecycle(t *testing.T) {
	dispatch, tip, base, combined := mcvRepo(t)
	before := mcvRepoState(t, dispatch)
	req := mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tip, Cause: "base_advance", ReportPatchCoverage: true}
	installGateState(t, nil)
	withFakeInvoker(t, &fakeInvoker{onInvoke: func(int, agent.Invocation) { t.Error("agent launched") }})
	var raw string
	var event agent.Event
	var disp gateDisposition
	original := mergeCandidateVerifyFn
	mergeCandidateVerifyFn = func(ctx context.Context, cmd, repo, head string, timeout time.Duration, scope []string, extra ...string) (agent.Event, string, string, gateDisposition) {
		var outcome string
		event, raw, outcome, disp = original(ctx, cmd, repo, head, timeout, scope, extra...)
		return event, raw, outcome, disp
	}
	t.Cleanup(func() { mergeCandidateVerifyFn = original })
	checkExit := func(t *testing.T, want int) {
		t.Helper()
		var payload struct {
			Exit *int `json:"exit_code"`
		}
		if event.Kind != "verify_run" || json.Unmarshal(event.Payload, &payload) != nil || payload.Exit == nil || *payload.Exit != want || disp != gateExecuted {
			t.Fatalf("want gateExecuted verify_run exit %d, got %s/%v", want, event.Payload, disp)
		}
	}
	t.Run("noisy", func(t *testing.T) {
		root := outputRoot(t)
		// Allow for the actual absolute path and the LF in the first line.
		pathSize := len(filepath.Join(outputLeaf(root), hostVerifyOutput.name())) + 1
		input := noisyVerifyOutput(8192 - pathSize)
		cmd := "printf '%s' '" + input + "'\nprintf '" + verifyPatchCovAttestPrefix + " %s outcome=failed reason=gate_failed\\n' \"$FISHHAWK_VERIFY_ABSORB_NONCE\"\nexit 7"
		var previous string
		for _, delivery := range []error{nil, errors.New("undeliverable")} {
			u, a := outputStage(t, mcvCfg(dispatch, cmd), req, delivery)
			checkExit(t, 7)
			want := strings.ReplaceAll(raw, noisyToken, "[REDACTED:github-pat-classic]")
			if u.path == "" || u.path == previous || !strings.HasPrefix(raw, input) || u.data != want || readOutput(t, u.path) != want || !strings.Contains(u.data, noisySentinel) {
				t.Fatal("missing, reused or incorrect redacted output file")
			}
			previous = u.path
			f := a.MergeCandidateFailures
			if a.MergeCandidateResult != "failed" || a.MergeCandidateReason != "verify_failed" || a.PatchCoverageOutcome != "failed" ||
				strings.Count(f, "-E assertion") != 3 || !strings.Contains(f, "[REDACTED:github-pat-classic]") ||
				strings.Contains(a.MergeCandidateOutputTail, "assertion") || a.MergeCandidateOutputTail != want[len(want)-4096:] {
				t.Errorf("noisy excerpt, tail or attestation lost: %d assertions, coverage=%s", strings.Count(f, "-E assertion"), a.PatchCoverageOutcome)
			}
			summary := &upload.MergeCandidateFailureSummary{Packages: []string{"cutover"}, Tests: []string{"TestCutoverInstall", "TestReceiptCutoverLocks", "TestReceiptCutoverLocks/down-tight", "TestUniqueSites"}}
			if !reflect.DeepEqual(a.MergeCandidateFailureSummary, summary) {
				t.Errorf("summary=%+v", a.MergeCandidateFailureSummary)
			}
		}
	})
	var startReport, silentReport *upload.ShipPullRequestArgs
	for _, tc := range []struct {
		name, cmd string
		status    int
	}{
		{"pass", "echo '--- FAIL: TestPrinted'", 0},
		{"start", "sh -c 'exit 7'", -1},
		{"silent", "sh -c 'exit 7'", 7},
		{"signal free", "echo line; exit 7", 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := outputRoot(t)
			if tc.status < 0 {
				orig := execBoundedHostArgvFn
				execBoundedHostArgvFn = func(ctx context.Context, argv []string, dir string, env []string, timeout time.Duration) (string, int, bool) {
					args := append([]string(nil), argv...)
					args[0] = filepath.Join(base, "absent")
					return execBoundedHostArgv(ctx, args, dir, env, timeout)
				}
				t.Cleanup(func() { execBoundedHostArgvFn = orig })
			}
			calls := 0
			save := saveVerifyOutput
			saveVerifyOutput = func(base, data string) (string, verifyOutputPruned, error, error) { calls++; return save(base, data) }
			t.Cleanup(func() { saveVerifyOutput = save })
			u, a := outputStage(t, mcvCfg(dispatch, tc.cmd), req, nil)
			checkExit(t, tc.status)
			if tc.status <= 0 {
				if calls != 0 || u.path != "" || a.MergeCandidateFailures != "" || strings.Contains(u.log.String(), "merge_candidate_verify_output_") {
					t.Errorf("exit %d touched store %d times", tc.status, calls)
				}
			} else if calls != 1 || u.path == "" || a.MergeCandidateFailures != u.path+"\n" || u.data != raw {
				t.Error("expected path alone and exact file")
			}
			if tc.status == 0 {
				if !verifyOutputExecuted(event, disp) {
					t.Error("confirmed zero exit treated as absent")
				}
				if a.MergeCandidateResult != "passed" || !strings.Contains(raw, "--- FAIL:") {
					t.Error("missing passing control")
				}
				return
			}
			if a.MergeCandidateResult != "failed" || a.MergeCandidateReason != "verify_failed" || a.MergeCandidateOutputTail != raw {
				t.Error("failed verdict changed")
			}
			if tc.status < 0 {
				startReport = &a
			}
			if tc.name == "silent" {
				a.MergeCandidateFailures = ""
				silentReport = &a
				if raw != "" {
					t.Error("silent command produced output")
				}
			}
		})
	}
	if startReport != nil && silentReport != nil && !reflect.DeepEqual(startReport, silentReport) {
		t.Error("silent and failed start differ beyond saved path")
	}
	t.Run("seed refusal", func(t *testing.T) {
		outputRoot(t)
		installGateState(t, containerState("img:1", "/nonexistent/daemon.sock", io.Discard))
		scriptAuxExec(t, nil)
		captureHostExec(t, true, 0)
		stubSeed(t, func(string) error { return fmt.Errorf("%w: invalid go.sum", gateiso.ErrSeedCheckout) })
		save := saveVerifyOutput
		saveVerifyOutput = func(_, _ string) (string, verifyOutputPruned, error, error) {
			t.Error("refused seed reached store")
			return "", verifyOutputPruned{}, io.ErrShortWrite, nil
		}
		t.Cleanup(func() { saveVerifyOutput = save })
		u, a := outputStage(t, mcvCfg(dispatch, "false"), req, nil)
		if disp != gateCheckoutRefused || a.MergeCandidateResult != "failed" || !strings.Contains(a.MergeCandidateOutputTail, "invalid go.sum") || strings.Contains(u.log.String(), "merge_candidate_verify_output_") {
			t.Error("refused seed changed classification or touched store")
		}
	})
	for _, tc := range []struct {
		name    string
		payload string
		disp    gateDisposition
	}{
		{"missing", `{}`, gateExecuted},
		{"null", `{"exit_code":null}`, gateExecuted},
		{"malformed", `{"exit_code":"7"}`, gateExecuted},
		{"bad JSON", `{"exit_code":7,`, gateExecuted},
		{"checkout", `{"exit_code":7}`, gateCheckoutRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outputRoot(t)
			orig, save := mergeCandidateVerifyFn, saveVerifyOutput
			t.Cleanup(func() { mergeCandidateVerifyFn, saveVerifyOutput = orig, save })
			mergeCandidateVerifyFn = func(context.Context, string, string, string, time.Duration, []string, ...string) (agent.Event, string, string, gateDisposition) {
				ev := verifyRunEvent("gate", tip, "tree", 7, "FAIL", "failed")
				ev.Payload = []byte(tc.payload)
				return ev, "FAIL", "failed", tc.disp
			}
			saveVerifyOutput = func(_, _ string) (string, verifyOutputPruned, error, error) {
				t.Error("unconfirmed gate reached store")
				return "", verifyOutputPruned{}, io.ErrShortWrite, nil
			}
			u, a := outputStage(t, mcvCfg(dispatch, "false"), req, nil)
			if a.MergeCandidateFailures != "FAIL\n" || strings.Contains(u.log.String(), "merge_candidate_verify_output_") {
				t.Error("unexpected store event or excerpt")
			}
		})
	}
	t.Run("container fan-in and train", func(t *testing.T) {
		outputRoot(t)
		installGateState(t, containerState("img:1", "/nonexistent/daemon.sock", io.Discard))
		g := scriptLaunchGate(t, "FAIL\n", 1, true, false)
		fan := req
		fan.Cause = "fan_in"
		cfg := mcvCfg(dispatch, "false")
		cfg.decomposedFromRunID = "parent"
		for _, r := range []mergeCandidateVerifyRequest{fan, mcvTrainReq(combined, base)} {
			u, _ := outputStage(t, cfg, r, nil)
			if u.path == "" || u.data != "FAIL\n" {
				t.Fatalf("no output for %s", r.Cause)
			}
			binds := 0
			argv := g.argv["gate_run"]
			for i, arg := range argv {
				if arg == "-v" {
					src, _, _ := strings.Cut(argv[i+1], ":")
					if !filepath.IsAbs(src) {
						continue
					}
					binds++
					if resolved, err := filepath.EvalSymlinks(src); err == nil {
						src = resolved
					}
					if strings.HasPrefix(u.path, filepath.Clean(src)+"/") || strings.HasPrefix(src, filepath.Dir(u.path)+"/") {
						t.Errorf("gate bind %s overlaps %s", src, u.path)
					}
				}
			}
			if binds == 0 || strings.Contains(strings.Join(argv, " ")+strings.Join(g.env["gate_run"], " "), verifyOutputBase) {
				t.Fatal("missing gate binds or output path passed to child")
			}
		}
	})
	if after := mcvRepoState(t, dispatch); after != before {
		t.Error("dispatch checkout changed")
	}
}

func TestMergeCandidateVerify_OutputRedaction(t *testing.T) {
	outputRoot(t)
	installGateState(t, nil)
	dispatch, tip, _, _ := mcvRepo(t)
	const size = 8388608 + 8192
	const room = 8388608 - len("\n... [verify output truncated] ...\n")
	buf := bytes.Repeat([]byte("."), size)
	copy(buf, "--- FAIL: TestRedaction\n    test.go:9: "+noisyToken+"\n")
	for i, pos := range []int{room / 2, size / 2, size - (room - room/2)} {
		token := "ghp_" + strings.Repeat(string(rune('A'+i)), 36)
		copy(buf[pos-20:], token)
	}
	raw := string(buf)
	orig := mergeCandidateVerifyFn
	mergeCandidateVerifyFn = func(context.Context, string, string, string, time.Duration, []string, ...string) (agent.Event, string, string, gateDisposition) {
		return verifyRunEvent("gate", tip, "tree", 7, raw, "failed"), raw, "failed", gateExecuted
	}
	t.Cleanup(func() { mergeCandidateVerifyFn = orig })
	u, a := outputStage(t, mcvCfg(dispatch, "false"), mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tip, Cause: "base_advance"}, nil)
	redacted := regexp.MustCompile(`ghp_[a-zA-Z0-9]{36}`).ReplaceAllString(raw, "[REDACTED:github-pat-classic]")
	if u.data != expectedOutput(redacted) || strings.Contains(u.data, "AAAAAAAA") || strings.Contains(u.data, "CCCCCCCC") {
		t.Error("disk bytes differ from redaction before both cuts")
	}
	if !strings.Contains(a.MergeCandidateFailures, "[REDACTED:github-pat-classic]") || strings.Contains(a.MergeCandidateOutputTail, "ghp_") {
		t.Error("credential in report or assertion missing")
	}
}

func TestMergeCandidateVerify_OutputErrors(t *testing.T) {
	dispatch, tip, _, _ := mcvRepo(t)
	installGateState(t, nil)
	cfg := mcvCfg(dispatch, "printf '%s\\n' '--- FAIL: TestRed' '    f.go:1: assertion' FAIL; exit 7")
	req := mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tip, Cause: "base_advance", ReportPatchCoverage: true}
	outputRoot(t)
	healthy, want := outputStage(t, cfg, req, nil)
	if healthy.path == "" || want.MergeCandidateResult != "failed" || want.MergeCandidateFailureSummary == nil {
		t.Fatal("missing healthy failure evidence")
	}
	want.MergeCandidateFailures = strings.TrimPrefix(want.MergeCandidateFailures, healthy.path+"\n")
	for _, tc := range []struct {
		name           string
		write, cleanup bool
		files          int
	}{
		{"unavailable", true, false, 0}, {"setup", true, false, 0}, {"create", true, false, 1},
		{"short write", true, false, 0}, {"write error", true, false, 0}, {"close", true, false, 0},
		{"partial unlink", true, true, 1}, {"read", false, true, 1}, {"unlink", false, true, 2},
		{"stat", false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := outputRoot(t)
			dir := outputLeaf(base)
			requireOutputOK(t, os.Mkdir(dir, 0700))
			s := hostVerifyOutput
			errStore := errors.New("store diagnostic " + noisyToken + strings.Repeat("!", 2000))
			switch tc.name {
			case "setup":
				requireOutputOK(t, os.Chmod(dir, 0755))
			case "create", "unlink":
				name := s.name()
				p := filepath.Join(dir, name)
				requireOutputOK(t, os.WriteFile(p, []byte("existing"), 0600))
				requireOutputOK(t, os.Chtimes(p, time.Unix(1, 0), time.Unix(1, 0)))
				if tc.name == "create" {
					s.name = func() string { return name }
				} else {
					s.unlink = func(int, string, int) error { return unix.EPERM }
				}
			case "short write", "partial unlink":
				s.write = func(fd int, data []byte) (int, error) { return unix.Write(fd, data[:1]) }
				if tc.cleanup {
					s.unlink = func(int, string, int) error { return unix.EPERM }
				}
			case "write error":
				s.write = func(int, []byte) (int, error) { return 0, errStore }
			case "close":
				s.close = func(fd int) error { requireOutputOK(t, unix.Close(fd)); return unix.EIO }
			case "read":
				s.names = func(*os.File) ([]string, error) { return nil, errStore }
			case "stat":
				s.names = func(dir *os.File) ([]string, error) { requireOutputOK(t, dir.Close()); return []string{s.name()}, nil }
			}
			save := saveVerifyOutput
			saveVerifyOutput = s.save
			if tc.name == "unavailable" {
				saveVerifyOutput = verifyOutputUnavailable
			}
			t.Cleanup(func() { saveVerifyOutput = save })
			u, a := outputStage(t, cfg, req, nil)
			log := u.log.String()
			for kind, expected := range map[string]bool{"write_failed": tc.write, "cleanup_failed": tc.cleanup, "saved": !tc.write} {
				lines := logLines(log, "merge_candidate_verify_output_"+kind)
				if (len(lines) == 1) != expected || len(lines) > 1 {
					t.Errorf("%s events=%d want present=%t", kind, len(lines), expected)
				}
				if len(lines) == 1 && (len(lines[0]) > 1300 || !strings.Contains(lines[0], tip)) {
					t.Errorf("unbounded diagnostic or missing head for %s", kind)
				}
			}
			if tc.write {
				if u.path != "" || strings.Contains(a.MergeCandidateFailures, base) {
					t.Error("announced failed write")
				}
			} else {
				if u.path == "" || u.data != healthy.data {
					t.Error("sweep error lost successful save")
				}
				a.MergeCandidateFailures = strings.TrimPrefix(a.MergeCandidateFailures, u.path+"\n")
			}
			if !reflect.DeepEqual(a, want) {
				t.Errorf("store failure changed report: result=%q reason=%q want failed/verify_failed", a.MergeCandidateResult, a.MergeCandidateReason)
			}
			entries, err := os.ReadDir(dir)
			requireOutputOK(t, err)
			if len(entries) != tc.files {
				t.Errorf("remaining entries=%d want %d", len(entries), tc.files)
			}
		})
	}
}

// Exercise the host's real name generator and the uploader's independent
// first-line recognizer together, including JSON escape expansion.
func TestMergeCandidateVerify_OutputBudget(t *testing.T) {
	outputRoot(t)
	installGateState(t, nil)
	dispatch, tip, _, _ := mcvRepo(t)
	req := mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tip, Cause: "base_advance"}
	var rows strings.Builder
	for i := range 10 {
		fmt.Fprintf(&rows, "--- FAIL: %s%d (0.01s)\n", strings.Repeat("<", 199), i)
	}
	tail := strings.Repeat("<", 4096)
	raw := rows.String() + tail
	u, a := outputStage(t, mcvCfg(dispatch, "printf '%s' '"+raw+"'; exit 7"), req, nil)
	if u.path == "" || u.data != raw || a.MergeCandidateOutputTail != tail ||
		a.MergeCandidateFailureSummary == nil || len(a.MergeCandidateFailureSummary.Tests) != 10 ||
		!strings.HasPrefix(a.MergeCandidateFailures, u.path+"\n"+rows.String()) {
		t.Fatalf("missing saved output, escaped tail, test names or pre-upload signal for %q", u.path)
	}
	var post []byte
	var status int
	transport := watchTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		defer r.Body.Close()
		var err error
		post, err = io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		status = http.StatusOK
		if len(post) > 32768 {
			status = http.StatusRequestEntityTooLarge
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"transitioned":true}`))}, nil
	})
	client := upload.Client{BaseURL: "https://backend.invalid", HTTP: &http.Client{Transport: transport}}
	_, err := client.ShipPullRequest(t.Context(), a)
	var got struct {
		Head     string `json:"head_sha"`
		Result   string `json:"merge_candidate_result"`
		Reason   string `json:"merge_candidate_reason"`
		Failures string `json:"merge_candidate_failures"`
	}
	requireOutputOK(t, json.Unmarshal(post, &got))
	t.Logf("HTTP %d, %d bytes, failures=%q verdict=%s/%s", status, len(post), got.Failures, got.Result, got.Reason)
	requireOutputOK(t, err)
	if status != 200 || got.Head != tip || got.Result != "failed" || got.Reason != "verify_failed" || got.Failures != u.path+"\n[failures truncated]" {
		t.Error("POST lost saved path, note or head-bound verdict (update runner README and MCP runbook)")
	}
}

func outputTestName(id int) string { return fmt.Sprintf("verify-v1-%032x.log", id) }

// Keep the 256 MiB fixtures cheap even when running the whole table in CI.
func sparseOutputFiles(t *testing.T, dir string, total int64, stamp time.Time) {
	t.Helper()
	for i := 100; total > 0; i++ {
		size := min(total, 8388608)
		path := filepath.Join(dir, outputTestName(i))
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		requireOutputOK(t, err)
		requireOutputOK(t, f.Truncate(size))
		requireOutputOK(t, f.Close())
		var st unix.Stat_t
		requireOutputOK(t, unix.Stat(path, &st))
		if st.Size != size || st.Blocks*512 >= size {
			t.Fatalf("verify output fixtures require sparse files: %s allocated %d bytes for %d logical bytes", path, st.Blocks*512, size)
		}
		requireOutputOK(t, os.Chtimes(path, stamp, stamp))
		total -= size
	}
}

func TestMergeCandidateVerify_OutputRetention(t *testing.T) {
	dispatch, tip, _, _ := mcvRepo(t)
	installGateState(t, nil)
	cfg := mcvCfg(dispatch, "echo FAIL; exit 7")
	req := mergeCandidateVerifyRequest{Branch: "a", ExpectedHeadSHA: tip, Cause: "base_advance"}
	now := time.Unix(2000000000, 0)
	cutoff := now.Add(-7 * 24 * time.Hour)
	expired, stale := outputTestName(1), outputTestName(2)
	b, c, a := outputTestName(3), outputTestName(4), outputTestName(5)
	current, writing := outputTestName(6), outputTestName(7)
	for _, tc := range []struct {
		name         string
		ballast      int64
		order        []string
		files, freed int
		left         int64
		warning      bool
	}{
		{"oldest first", 268435448, []string{expired, a, b}, 2, 5, 268435456, false},
		{"exact limit", 268435443, []string{expired}, 0, 0, 268435456, false},
		{"before stat", 268435448, []string{expired, b}, 1, 3, 268435456, false},
		{"before unlink", 268435448, []string{expired, a, b}, 1, 3, 268435456, false},
		{"size denied", 268435448, []string{expired, a, b, c}, 2, 6, 268435455, true},
		{"age vanished", 268435443, []string{stale, expired}, 0, 0, 268435456, false},
		{"age denied", 268435442, []string{stale, expired}, 0, 0, 268435456, true},
		{"age still charged", 268435448, []string{stale, expired, a, b, c}, 3, 8, 268435454, true},
		{"unfinished newest", 268435447, []string{expired, a, b}, 2, 5, 268435456, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := outputLeaf(outputRoot(t))
			requireOutputOK(t, os.Mkdir(dir, 0700))
			path := func(name string) string { return filepath.Join(dir, name) }
			seed := func(name, data string, stamp time.Time) {
				requireOutputOK(t, os.WriteFile(path(name), []byte(data), 0600))
				requireOutputOK(t, os.Chtimes(path(name), stamp, stamp))
			}
			sparseOutputFiles(t, dir, tc.ballast, now.Add(-time.Hour))
			seed(expired, "x", cutoff.Add(-time.Second))
			if strings.HasPrefix(tc.name, "age ") {
				seed(stale, "x", cutoff.Add(-time.Hour))
			}
			// A sorts last by name but precedes the B/C tie within the same second.
			seed(a, "AA", cutoff.Add(time.Millisecond))
			seed(b, "BBB", cutoff.Add(2*time.Millisecond))
			seed(c, "CCC", cutoff.Add(2*time.Millisecond))
			if tc.name == "unfinished newest" {
				f, err := os.OpenFile(path(writing), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
				requireOutputOK(t, err)
				t.Cleanup(func() { requireOutputOK(t, f.Close()) })
				_, err = f.WriteString("F")
				requireOutputOK(t, err)
				requireOutputOK(t, os.Chtimes(path(writing), now, now))
			}
			s := hostVerifyOutput
			s.now = func() time.Time { return now }
			s.name = func() string { return current }
			s.names = func(d *os.File) ([]string, error) {
				requireOutputOK(t, os.Chtimes(path(current), cutoff, cutoff))
				names, err := hostVerifyOutput.names(d)
				slices.Sort(names)
				slices.Reverse(names) // Present C before B and expired last.
				if tc.name == "before stat" {
					requireOutputOK(t, os.Remove(path(a)))
				}
				return names, err
			}
			var order []string
			s.unlink = func(fd int, name string, flags int) error {
				order = append(order, name)
				switch {
				case name == a && tc.name == "before unlink", name == stale && tc.name == "age vanished":
					requireOutputOK(t, unix.Unlinkat(fd, name, flags))
				case name == a && tc.name == "size denied", name == stale && tc.warning:
					return unix.EPERM
				}
				return unix.Unlinkat(fd, name, flags)
			}
			save := saveVerifyOutput
			saveVerifyOutput = s.save
			t.Cleanup(func() { saveVerifyOutput = save })
			u, report := outputStage(t, cfg, req, nil)
			entries, err := os.ReadDir(dir)
			requireOutputOK(t, err)
			var total int64
			sizes := map[string]int64{}
			for _, entry := range entries {
				info, err := entry.Info()
				requireOutputOK(t, err)
				total += info.Size()
				if entry.Name() < outputTestName(100) {
					sizes[entry.Name()] = info.Size()
				}
			}
			t.Logf("unlink order=%v remaining=%d sizes (excluding ballast)=%v current=%q", order, total, sizes, readOutput(t, path(current)))
			want := map[string]int64{current: 5}
			if tc.files == 0 || tc.name == "size denied" {
				want[a] = 2
			}
			if tc.files == 0 {
				want[b] = 3
			}
			if !slices.Contains(tc.order, c) {
				want[c] = 3
			}
			if tc.warning && tc.name != "size denied" {
				want[stale] = 1
			}
			if tc.name == "unfinished newest" {
				want[writing] = 1
				if readOutput(t, path(writing)) != "F" {
					t.Error("unfinished log changed")
				}
			}
			if !slices.Equal(order, tc.order) || total != tc.left || !reflect.DeepEqual(sizes, want) {
				t.Errorf("remaining=%d want %d, order=%v want %v, sizes=%v want %v (update runner README and MCP runbook)", total, tc.left, order, tc.order, sizes, want)
			}
			if u.path != path(current) || u.data != "FAIL\n" || report.MergeCandidateResult != "failed" ||
				report.MergeCandidateReason != "verify_failed" || report.MergeCandidateFailures != u.path+"\nFAIL\n" {
				t.Errorf("lost saved path or changed failed report: %q %s/%s %q", u.path, report.MergeCandidateResult, report.MergeCandidateReason, report.MergeCandidateFailures)
			}
			log := u.log.String()
			warnings := logLines(log, "merge_candidate_verify_output_cleanup_failed")
			if (len(warnings) == 1) != tc.warning || len(warnings) > 1 {
				t.Errorf("cleanup warnings=%d want warning=%v", len(warnings), tc.warning)
			}
			events := logLines(log, "merge_candidate_verify_output_size_pruned")
			if tc.files == 0 {
				if len(events) != 0 {
					t.Errorf("unexpected size event %v", events)
				}
				return
			}
			var event map[string]string
			if len(events) != 1 || json.Unmarshal([]byte(events[0]), &event) != nil || event["head_sha"] != tip ||
				event["files_deleted"] != fmt.Sprint(tc.files) || event["bytes_freed"] != fmt.Sprint(tc.freed) {
				t.Errorf("size events %v, want one for head %s with %d files / %d bytes", events, tip, tc.files, tc.freed)
			}
		})
	}

	t.Run("unfinished newest with older removals denied", func(t *testing.T) {
		root := outputRoot(t)
		dir := outputLeaf(root)
		requireOutputOK(t, os.Mkdir(dir, 0700))
		sparseOutputFiles(t, dir, 268435456, now.Add(-2*time.Hour))
		path := filepath.Join(dir, writing)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		requireOutputOK(t, err)
		defer f.Close()
		_, err = f.WriteString("unfinished")
		requireOutputOK(t, err)
		requireOutputOK(t, os.Chtimes(path, now, now))
		s := hostVerifyOutput
		s.now = func() time.Time { return now }
		s.unlink = func(fd int, name string, flags int) error {
			if name != writing {
				return unix.EPERM
			}
			return unix.Unlinkat(fd, name, flags)
		}
		_, pruned, w, cleanup := s.save(root, "new")
		requireOutputOK(t, w)
		got, err := os.ReadFile(path)
		if !errors.Is(cleanup, unix.EPERM) || pruned.files != 0 || err != nil || string(got) != "unfinished" {
			t.Errorf("older removals denied: cleanup=%v pruned=%+v unfinished=%q read=%v (update runner README and MCP runbook)", cleanup, pruned, got, err)
		}
	})

	t.Run("one hour boundary", func(t *testing.T) {
		root := outputRoot(t)
		dir := outputLeaf(root)
		requireOutputOK(t, os.Mkdir(dir, 0700))
		sparseOutputFiles(t, dir, 268435456, now)
		exact, younger := filepath.Join(dir, a), filepath.Join(dir, b)
		hour := now.Add(-time.Hour)
		seedOutputFile(t, exact, hour)
		seedOutputFile(t, younger, hour.Add(time.Nanosecond))
		s := hostVerifyOutput
		s.now = func() time.Time { return now }
		_, _, w, cleanup := s.save(root, "new")
		requireOutputOK(t, w)
		requireOutputOK(t, cleanup)
		_, err := os.Stat(exact)
		got, readErr := os.ReadFile(younger)
		if !os.IsNotExist(err) || readErr != nil || string(got) != "keep" {
			t.Errorf("one hour old: stat=%v, one ns younger: content=%q read=%v (update runner README and MCP runbook)", err, got, readErr)
		}
	})
}
