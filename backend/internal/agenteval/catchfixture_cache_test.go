package agenteval

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
)

// ---------------------------------------------------------------------------
// Process-level cache for the recorded catch-rate fixtures (#5817).
//
// Each fixture below is a full RecordCatchRateEvidence run with a scripted
// sender over the committed corpus: a few seconds each, and most tests in the
// planreview*_test.go files start from one. The recording is deterministic —
// a fixed scripted sender, the committed inputs and the fixed clock catchT0 —
// so the pair is recorded ONCE per test process, its bytes are kept, and every
// caller gets a PRIVATE copy written into its own t.TempDir(). A test that
// perturbs its pair therefore never sees another test's perturbation.
//
// Population is lazy, on the first caller, and seam-free: a recording reads
// only its explicit arguments (the scripted sender, committedCatchInputs or a
// copied checkout, catchT0 and the pin options) and the committed testdata.
// RecordCatchRateEvidence reads no environment variable and no package-level
// seam (subset, arm and diagnostic knobs reach it only through explicit
// getenv arguments), and no test that reaches these accessors calls t.Chdir
// or os.Chdir. TestCatchFixtureCache_MatchesFreshRecording compares every
// cached kind with a fresh recording at a new path, so a cache populated from
// a perturbed state goes RED there.
// ---------------------------------------------------------------------------

// catchCacheEvidenceName is the evidence file name every cached recording is
// taken under; its trial sidecar is CatchRateTrialsPath of it.
const catchCacheEvidenceName = "evidence.json"

// catchCacheFixture is one recorded fixture kind.
type catchCacheFixture struct {
	name string
	// record writes the fixture's evidence at path (its sidecar beside it).
	// It may use t for helpers; a t.Fatal inside it aborts the first caller.
	record func(t *testing.T, path string) error

	once  sync.Once
	files map[string][]byte // every file the recording wrote, by base name
	err   error
}

var (
	// catchCacheAllCaught is freshCatchEvidence's pinned, all-caught pair.
	catchCacheAllCaught = &catchCacheFixture{name: "all-caught pin", record: catchCacheRecordAllCaught}
	// catchCacheMixed is freshMixedCatchEvidence's pinned 0.95 pair.
	catchCacheMixed = &catchCacheFixture{name: "mixed 0.95 pin", record: catchCacheRecordMixed}
	// catchCacheCycling is recordCyclingSidecar's cycling-sender pair.
	catchCacheCycling = &catchCacheFixture{name: "cycling-sender pin", record: catchCacheRecordCycling}
	// catchCacheArmsPinned is armsPinnedPair's all-caught pin over a copied
	// checkout.
	catchCacheArmsPinned = &catchCacheFixture{name: "arms pinned pair", record: catchCacheRecordArmsPinned}
)

// catchCacheAccessor pairs a cached kind with the public helper that serves
// it, for the equivalence and isolation guards.
type catchCacheAccessor struct {
	f      *catchCacheFixture
	helper func(t *testing.T) string // returns the evidence path
}

// catchCacheAccessors is every cached kind with its public helper.
func catchCacheAccessors() []catchCacheAccessor {
	return []catchCacheAccessor{
		{catchCacheAllCaught, freshCatchEvidence},
		{catchCacheMixed, freshMixedCatchEvidence},
		{catchCacheCycling, func(t *testing.T) string { path, _, _ := recordCyclingSidecar(t); return path }},
		{catchCacheArmsPinned, func(t *testing.T) string { _, path := armsPinnedPair(t); return path }},
	}
}

func catchCacheRecordAllCaught(t *testing.T, path string) error {
	all := committedCatchTrials(t)
	_, err := record(t, newScriptedCatchSender(t, all, all), path, catchT0, pin("initial baseline"))
	return err
}

func catchCacheRecordMixed(t *testing.T, path string) error {
	k := catchesAtRate(t, 0.95)
	_, err := record(t, newScriptedCatchSender(t, k, k), path, catchT0, pin("initial baseline"))
	return err
}

func catchCacheRecordCycling(t *testing.T, path string) error {
	report, err := record(t, newCyclingTrialSender(t), path, catchT0, pin("sidecar fixture"))
	if err != nil {
		return err
	}
	if !strings.Contains(report, "Trial sidecar written: "+CatchRateTrialsPath(path)) {
		return fmt.Errorf("report does not name the written sidecar:\n%s", report)
	}
	return nil
}

func catchCacheRecordArmsPinned(t *testing.T, path string) error {
	in := copyPersonaRepo(t)
	_, err := recordIn(t, armSender(t, in), in, path, catchT0, pin("initial baseline"))
	return err
}

// catchCacheRecordFiles records f once into an empty directory and returns
// every file it wrote, by base name. A recording that writes no
// evidence file is an error, never an empty pair.
func catchCacheRecordFiles(t *testing.T, f *catchCacheFixture) (map[string][]byte, error) {
	t.Helper()
	dir := t.TempDir()
	if err := f.record(t, filepath.Join(dir, catchCacheEvidenceName)); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	files := make(map[string][]byte, len(entries))
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		files[e.Name()] = b
	}
	if _, ok := files[catchCacheEvidenceName]; !ok {
		return nil, fmt.Errorf("catch fixture %s: the recording wrote no %s", f.name, catchCacheEvidenceName)
	}
	return files, nil
}

// load returns the cached files of f, recording them on the first call. A
// recording that failed fails EVERY caller with its error. A recording the
// first caller's t aborted (a t.Fatal inside a helper, which unwinds through
// sync.Once without returning) leaves the sentinel set before it, so later
// callers fail naming that test rather than reading an empty pair.
func (f *catchCacheFixture) load(t *testing.T) (map[string][]byte, error) {
	t.Helper()
	f.once.Do(func() {
		f.err = fmt.Errorf("catch fixture %s: the recording aborted inside %s; see that test's failure", f.name, t.Name())
		f.files, f.err = catchCacheRecordFiles(t, f)
	})
	return f.files, f.err
}

// catchCacheWrite writes a private copy of f's cached files into a fresh
// t.TempDir() and returns the evidence path. The caller owns the copy and
// may rewrite or delete either file; the cached bytes never leave this
// package-private cache.
func catchCacheWrite(t *testing.T, f *catchCacheFixture) (string, error) {
	t.Helper()
	files, err := f.load(t)
	if err != nil {
		return "", err
	}
	dir := t.TempDir()
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			return "", err
		}
	}
	return filepath.Join(dir, catchCacheEvidenceName), nil
}

// catchCacheDirFiles reads every regular file of dir, by base name.
func catchCacheDirFiles(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := make(map[string][]byte, len(entries))
	for _, e := range entries {
		files[e.Name()] = mustRead(t, filepath.Join(dir, e.Name()))
	}
	return files
}

// catchCacheSortedNames is the sorted base names of files.
func catchCacheSortedNames(files map[string][]byte) []string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// TestCatchFixtureCache_MatchesFreshRecording: for EVERY cached kind, a fresh
// recording taken at a NEW path writes the same file set with byte-identical
// evidence and sidecar bytes as the copy its public helper returns. So
// memoizing changes no fixture: a helper serving the wrong kind, a
// nondeterministic recording or a dropped sidecar goes RED here.
func TestCatchFixtureCache_MatchesFreshRecording(t *testing.T) {
	t.Parallel()
	for _, a := range catchCacheAccessors() {
		f := a.f
		t.Run(f.name, func(t *testing.T) {
			t.Parallel()
			cachedPath := a.helper(t)
			freshDir := filepath.Join(t.TempDir(), "fresh")
			if err := os.Mkdir(freshDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := f.record(t, filepath.Join(freshDir, catchCacheEvidenceName)); err != nil {
				t.Fatalf("fresh %s: %v", f.name, err)
			}
			cached := catchCacheDirFiles(t, filepath.Dir(cachedPath))
			fresh := catchCacheDirFiles(t, freshDir)
			if got, want := catchCacheSortedNames(cached), catchCacheSortedNames(fresh); strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("cached %s files = %v, fresh recording wrote %v", f.name, got, want)
			}
			for _, name := range []string{catchCacheEvidenceName, filepath.Base(CatchRateTrialsPath(cachedPath))} {
				if _, ok := fresh[name]; !ok {
					t.Fatalf("fresh %s recording wrote no %s", f.name, name)
				}
			}
			for name, want := range fresh {
				if !bytes.Equal(cached[name], want) {
					t.Errorf("cached %s %s differs from a fresh recording (%d bytes cached, %d fresh)", f.name, name, len(cached[name]), len(want))
				}
			}
		})
	}
}

// TestCatchFixtureCache_ReturnsPrivateCopy: rewriting the evidence and
// deleting the sidecar one helper call returns leaves the next call's files
// equal to the first call's original bytes, and the two calls never share a
// path.
func TestCatchFixtureCache_ReturnsPrivateCopy(t *testing.T) {
	t.Parallel()
	for _, a := range catchCacheAccessors() {
		f := a.f
		t.Run(f.name, func(t *testing.T) {
			t.Parallel()
			first := a.helper(t)
			original := catchCacheDirFiles(t, filepath.Dir(first))
			if err := os.WriteFile(first, []byte("{}"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(CatchRateTrialsPath(first)); err != nil {
				t.Fatal(err)
			}
			second := a.helper(t)
			if second == first {
				t.Fatalf("two calls returned the same path %s", first)
			}
			again := catchCacheDirFiles(t, filepath.Dir(second))
			if got, want := catchCacheSortedNames(again), catchCacheSortedNames(original); strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("second %s files = %v, want %v", f.name, got, want)
			}
			for name, want := range original {
				if !bytes.Equal(again[name], want) {
					t.Errorf("second %s %s changed after the first copy was rewritten", f.name, name)
				}
			}
		})
	}
}

// TestCatchFixtureCache_FailedRecordingFailsEveryCaller: a recording that
// returns an error is served to EVERY later caller as that error, never as an
// empty pair; a recording that writes no evidence file is refused; and a
// recording whose first caller aborted (t.Fatal inside the recorder) fails
// later callers naming that caller.
func TestCatchFixtureCache_FailedRecordingFailsEveryCaller(t *testing.T) {
	t.Parallel()
	errBoom := fmt.Errorf("scripted recording failure")
	calls := 0
	failing := &catchCacheFixture{name: "failing", record: func(*testing.T, string) error {
		calls++
		return errBoom
	}}
	for i := 0; i < 2; i++ {
		path, err := catchCacheWrite(t, failing)
		if err != errBoom || path != "" {
			t.Fatalf("call %d: (%q, %v), want (\"\", %v)", i, path, err, errBoom)
		}
	}
	if calls != 1 {
		t.Errorf("the failing recording ran %d times, want 1", calls)
	}

	empty := &catchCacheFixture{name: "writes nothing", record: func(*testing.T, string) error { return nil }}
	if _, err := catchCacheWrite(t, empty); err == nil || !strings.Contains(err.Error(), "wrote no "+catchCacheEvidenceName) {
		t.Fatalf("err = %v, want a refusal naming the missing %s", err, catchCacheEvidenceName)
	}

	// runtime.Goexit is how t.Fatal unwinds a helper: the first caller's
	// goroutine leaves sync.Once without the recording returning.
	aborted := &catchCacheFixture{name: "aborts", record: func(*testing.T, string) error {
		runtime.Goexit()
		return nil
	}}
	returned := false
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = catchCacheWrite(t, aborted)
		returned = true
	}()
	<-done
	if returned {
		t.Fatal("the aborting recorder returned to its first caller")
	}
	path, err := catchCacheWrite(t, aborted)
	if err == nil || path != "" || !strings.Contains(err.Error(), "aborted inside "+t.Name()) {
		t.Fatalf("(%q, %v), want the sentinel naming %s", path, err, t.Name())
	}
}
