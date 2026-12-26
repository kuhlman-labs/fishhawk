package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestHelperProcessAcceptanceRetirement is launched only by the local-runner
// integration suite. Keep TestMain's other defaults, the real uploader and
// pusher, and the normal no-installation path. The destination is never taken
// from the prompt, the candidate repository or a runner flag.
func TestHelperProcessAcceptanceRetirement(t *testing.T) {
	args := flag.Args()
	if len(args) == 0 || args[0] != "local-runner-retirement" {
		return
	}
	code := runAcceptanceWithPrivateOrigin(t, args[1:])
	fmt.Fprintf(os.Stderr, "local-runner-retirement: run returned %d\n", code)
	if code != 0 {
		t.Fatalf("retirement runner exited %d", code)
	}
}

// Fault-injection helpers need the real exit code independently of the
// testing wrapper's exit status. Keep the same private origin and sweep.
func runAcceptanceWithPrivateOrigin(t *testing.T, args []string) int {
	t.Helper()
	if legacyAcceptanceVerdictPath != os.Args[0]+".json" {
		t.Fatal("missing private legacy verdict linker override")
	}
	withRealDevModeProbe(t)
	home := os.Getenv("HOME")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "gitconfig"))
	origin := filepath.Join(home, "origin.git")
	oldRemote, oldTree := acceptancePersistRemoteURL, acceptanceTreeDir
	acceptancePersistRemoteURL = func(config) string { return origin }
	acceptanceTreeDir = t.TempDir()
	t.Cleanup(func() {
		acceptancePersistRemoteURL, acceptanceTreeDir = oldRemote, oldTree
	})
	return run(args, os.Stderr)
}
