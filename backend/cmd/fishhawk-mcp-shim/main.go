// Command fishhawk-mcp-shim is the stdio session-survival supervisor for the
// fishhawk-mcp MCP server (ADR-060 / #1921).
//
// Claude Code owns the MCP server subprocess and does not reconnect a
// restarted stdio server: a `scripts/dev reload` that rebuilds fishhawk-mcp
// leaves the live session pointed at the old binary until the operator runs
// `/mcp` by hand. The shim closes that gap by sitting between the client and
// fishhawk-mcp. It spawns bin/fishhawk-mcp as a child over pipes and passes
// newline-delimited JSON-RPC frames byte-verbatim in both directions, parsing
// ONLY what session survival needs: the client's initialize handshake (legacy
// protocols), the per-request _meta protocol version and the
// subscriptions/listen stream (SEP-2575 / 2026-07-28, #2460), and message ids
// (for in-flight tracking). A content poller (sha-256, never mtime) watches the
// child binary; on a confirmed rebuild it quiesces to zero in-flight requests,
// swaps in the new binary, re-establishes the session — a legacy session by
// replaying the recorded handshake, a stateless one by re-sending the listen
// stream under its original id — and synthesizes
// notifications/tools/list_changed so the client re-reads the tool set — no
// manual /mcp reconnect.
//
// The child connection sits behind a childTransport seam so a later phase can
// substitute a streamable-HTTP upstream (the #655 gateway phase-0 constraint).
//
// Each child spawn (startup, hot-swap and crash-respawn) gets the shim's own
// environment plus FISHHAWK_HOST_LABEL, FISHHAWK_HOST_CAPACITY and every
// FISHHAWK_ACCEPTANCE_PROVISIONER_* variable sourced from the checkout .env
// when the shim's environment lacks them (#5592, #5885; see envfile.go).
// --env-file names the file; --env-file= disables sourcing.
//
// scripts/dev integration, banner retirement, and operator re-registration are
// the sibling issue #1922; this binary is not yet wired into the dev loop.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/version"
)

const (
	exitOK      = 0
	exitFailure = 1

	// terminateGrace is the SIGTERM→SIGKILL window applied when a child is
	// swapped out or the shim shuts down.
	terminateGrace = 3 * time.Second
)

func main() {
	os.Exit(run(os.Args, os.Stdin, os.Stdout, os.Stderr))
}

// shimFlags captures the parsed CLI flags.
type shimFlags struct {
	child          string
	pollInterval   time.Duration
	quiesceTimeout time.Duration

	// Diagnostic (non-spawning) mode: --status reports every live shim's swap
	// state; --stale-only narrows that to the stale ones and is the
	// machine-consumable form scripts/dev keys its advisory off.
	status     bool
	staleOnly  bool
	stateDir   string
	staleGrace time.Duration

	// version prints version.String() and exits (#4117), spawning no child
	// and reading no stdin.
	version bool

	// envFile is the .env each child spawn sources host settings and
	// provisioner registrations from (#5592, #5885); "" disables sourcing.
	// envFileExplicit records that --env-file was given: only the default is
	// gated on a verified checkout.
	envFile         string
	envFileExplicit bool
}

// parseFlags parses the shim flags from args[1:]. An empty --child resolves to
// the sibling fishhawk-mcp next to the shim executable, so the standard bin/
// layout works with zero flags.
func parseFlags(args []string, stderr io.Writer) (shimFlags, error) {
	fs := flag.NewFlagSet("fishhawk-mcp-shim", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var f shimFlags
	fs.StringVar(&f.child, "child", "", "path to the fishhawk-mcp child binary (default: sibling fishhawk-mcp next to this shim)")
	fs.DurationVar(&f.pollInterval, "poll-interval", 2*time.Second, "how often to poll the child binary for a content change")
	fs.DurationVar(&f.quiesceTimeout, "quiesce-timeout", 30*time.Second, "how long to wait for zero in-flight requests before deferring a swap")
	fs.BoolVar(&f.status, "status", false, "report every live shim's swap state and exit, without spawning a child or reading stdin")
	fs.BoolVar(&f.staleOnly, "stale-only", false, "with --status: print ONLY shims whose swap is stale, and nothing at all when none are")
	fs.StringVar(&f.stateDir, "state-dir", resolveStateDir(), "directory holding per-shim swap-state snapshots (env: "+stateDirEnv+")")
	fs.DurationVar(&f.staleGrace, "stale-grace", 60*time.Second, "how long a pending swap must have been outstanding before it counts as stale")
	fs.BoolVar(&f.version, "version", false, "print the shim's build version and git SHA, \"<Version> (<GitSHA>)\", and exit, without spawning a child or reading stdin")
	fs.StringVar(&f.envFile, "env-file", defaultEnvFile(os.Executable), "checkout .env to source FISHHAWK_HOST_LABEL, FISHHAWK_HOST_CAPACITY and every FISHHAWK_ACCEPTANCE_PROVISIONER_* variable from at each child spawn when the shim's env lacks them; empty disables (default: ../.env beside the shim's bin/ dir, sourced only inside a fishhawk checkout)")
	if err := fs.Parse(args[1:]); err != nil {
		return shimFlags{}, err
	}
	fs.Visit(func(fl *flag.Flag) {
		if fl.Name == "env-file" {
			f.envFileExplicit = true
		}
	})
	if f.child == "" {
		f.child = defaultChildPath()
	}
	return f, nil
}

// defaultChildPath resolves <dir-of-shim-executable>/fishhawk-mcp so the sibling
// bin/ layout needs no --child. It degrades to the bare name (PATH lookup) if
// the executable path is unavailable.
func defaultChildPath() string {
	exe, err := os.Executable()
	if err != nil {
		return "fishhawk-mcp"
	}
	return filepath.Join(filepath.Dir(exe), "fishhawk-mcp")
}

// run is the testable entry point. It wires a stdioChild + watcher + supervisor
// and blocks until the client closes stdin (upstream EOF), then returns.
func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	f, err := parseFlags(args, stderr)
	if err != nil {
		// flag already wrote the error to stderr.
		return exitFailure
	}

	// Build identity (#4117): print and exit before anything else — no child,
	// no stdin, no state file.
	if f.version {
		_, _ = fmt.Fprintln(stdout, version.String())
		return exitOK
	}

	// Diagnostic mode: report and exit. It spawns no child, reads no stdin and
	// writes no state file — a status probe must never perturb what it reports.
	if f.status {
		return renderStatus(stdout, stderr, f.stateDir, f.staleOnly, f.staleGrace, time.Now)
	}

	statePath := stateFilePath(f.stateDir, os.Getpid())
	envFile := f.envFile
	if !f.envFileExplicit {
		envFile = checkoutEnvFile(envFile, stderr)
	}
	shownEnvFile := envFile
	if shownEnvFile == "" {
		shownEnvFile = "(none)"
	}
	_, _ = fmt.Fprintf(stderr, "fishhawk-mcp-shim: starting (git_sha=%s child=%s poll=%s quiesce=%s state=%s env_file=%s)\n",
		version.GitSHA, f.child, f.pollInterval, f.quiesceTimeout, statePath, shownEnvFile)

	ctx := context.Background()

	clientIn := make(chan []byte)
	go frameReader(stdin, clientIn)

	// ONE provider for the initial child and every later spawn (hot-swap and
	// crash-respawn), so .env is re-read by zsh at each spawn.
	spawnEnv := func() []string { return childEnv(os.Environ(), envFile, defaultDotenvOpts, stderr) }
	child := newStdioChild(f.child, stderr, spawnEnv)
	newChild := func() childTransport { return newStdioChild(f.child, stderr, spawnEnv) }
	w := newWatcher(f.child)

	sup := newSupervisor(child, newChild, w, clientIn, stdout, stderr, f.quiesceTimeout, terminateGrace)
	sup.childPath = f.child
	// The state file is a DIAGNOSTIC: a read-only or full TMPDIR must degrade it,
	// never the proxy. Log the first failure and stay quiet after that (the hook
	// fires every poll interval), and keep serving frames either way.
	warned := false
	sup.publish = func(st swapState) {
		if err := writeState(f.stateDir, st); err != nil && !warned {
			warned = true
			_, _ = fmt.Fprintf(stderr, "fishhawk-mcp-shim: swap-state snapshot unavailable (%v); the proxy is unaffected\n", err)
		}
	}
	defer removeState(f.stateDir, os.Getpid())

	ticker := time.NewTicker(f.pollInterval)
	defer ticker.Stop()
	sup.tick = ticker.C

	if err := sup.run(ctx); err != nil {
		_, _ = fmt.Fprintf(stderr, "fishhawk-mcp-shim: %v\n", err)
		return exitFailure
	}
	return exitOK
}

// frameReader reads newline-delimited frames from r and sends each (byte-
// verbatim, including the trailing newline) to out, closing out on EOF. It uses
// bufio.Reader.ReadBytes — never bufio.Scanner — so a >64KiB frame is not
// truncated.
func frameReader(r io.Reader, out chan<- []byte) {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			out <- line
		}
		if err != nil {
			close(out)
			return
		}
	}
}
