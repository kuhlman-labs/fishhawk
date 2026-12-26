package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/githubapp"
	"github.com/kuhlman-labs/fishhawk/backend/internal/postgres"
	"github.com/kuhlman-labs/fishhawk/backend/internal/repoidentity"
)

const repoUsage = `Usage: fishhawkd repo backfill [--db <url>] [--apply]
Preview repository identity links by default. --db overrides FISHHAWKD_DATABASE_URL.
Use an authorized offline connection with schema 0133 or later.
Without forge credentials only a dry-run inventory is available.
--apply writes proven links and requires an offline maintenance window with quiescent writers.`

func runRepo(args []string, logSink io.Writer) int {
	usage := func(reason string) int {
		_, _ = fmt.Fprintf(logSink, "fishhawkd repo: %s\n%s\n", reason, repoUsage)
		return exitUsage
	}
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		_, _ = fmt.Fprintln(logSink, repoUsage)
		return exitOK
	}
	if len(args) == 0 || args[0] != "backfill" {
		return usage("expected backfill")
	}

	fs := flag.NewFlagSet("repo backfill", flag.ContinueOnError)
	// The flag package can echo both invalid arguments and the default DSN.
	fs.SetOutput(io.Discard)
	db := fs.String("db", os.Getenv("FISHHAWKD_DATABASE_URL"), "postgres URL")
	apply := fs.Bool("apply", false, "write proven links")
	if err := fs.Parse(args[1:]); errors.Is(err, flag.ErrHelp) {
		_, _ = fmt.Fprintln(logSink, repoUsage)
		return exitOK
	} else if err != nil {
		return usage("invalid flag or value")
	}
	if fs.NArg() != 0 {
		return usage("unexpected argument")
	}
	if *db == "" {
		return usage("--db or FISHHAWKD_DATABASE_URL is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	pool, err := postgres.Connect(ctx, *db)
	if err != nil {
		_, _ = fmt.Fprintln(logSink, "fishhawkd repo backfill: connection failed, check --db and offline database access")
		return exitFailure
	}
	defer pool.Close()

	sources, configErr := repoSources()
	if configErr != nil {
		_, _ = fmt.Fprintln(logSink, "fishhawkd repo backfill:", configErr)
	}
	// Even with unusable credentials, report every safely inventoried key.
	report, err := repoidentity.Run(ctx, pool, repoidentity.Options{
		Sources: sources, Apply: *apply, InvalidConfig: configErr != nil,
	})
	code := exitOK
	if err != nil {
		// Run exposes sanitized operator diagnostics, never driver/HTTP errors.
		_, _ = fmt.Fprintln(logSink, "fishhawkd repo backfill:", err)
		code = exitFailure
	}
	if report == nil {
		return exitFailure
	}
	if report.InventoryOnly {
		_, _ = fmt.Fprintln(logSink, "warning: no forge credentials configured, inventory only")
	}
	for _, failure := range report.Failures {
		_, _ = fmt.Fprintln(logSink, "fishhawkd repo backfill:", failure)
	}

	// A closed stdout pipe must return EPIPE even after a successful commit.
	// Subscribe only for this command's report, leaving serve unchanged.
	pipes := make(chan os.Signal, 1)
	signal.Notify(pipes, syscall.SIGPIPE)
	defer signal.Stop(pipes)
	if err := report.Write(os.Stdout); err != nil {
		_, _ = fmt.Fprintf(logSink, "fishhawkd repo backfill: report write failed (apply=%t committed=%t commit_unknown=%t), inspect persisted links, do not repeat a committed apply\n",
			report.Apply, report.Committed, report.CommitUnknown)
		return exitFailure
	}
	return code
}

// repoidentity validates deployment bases and the GitLab pair together with
// the frozen registration snapshot. Only the App needs a local key file.
func repoSources() (repoidentity.SourceConfig, error) {
	c := repoidentity.SourceConfig{
		GitHubAPIBase:      os.Getenv("FISHHAWKD_GITHUB_API_URL"),
		GitHubAllowedHosts: parseInstallationHostAllowlist(os.Getenv("FISHHAWKD_GITHUB_INSTALLATION_HOST_ALLOWLIST")),
		GitLabBaseURL:      os.Getenv("FISHHAWKD_GITLAB_BASE_URL"),
		GitLabToken:        os.Getenv("FISHHAWKD_GITLAB_TOKEN"),
		GitLabAllowedHosts: parseInstallationHostAllowlist(os.Getenv("FISHHAWKD_GITLAB_INSTALLATION_HOST_ALLOWLIST")),
	}
	raw, path := os.Getenv("FISHHAWKD_GITHUB_APP_ID"), os.Getenv("FISHHAWKD_GITHUB_APP_PRIVATE_KEY_FILE")
	if raw == "" && path == "" {
		return c, nil
	}
	if raw == "" || path == "" {
		return c, errors.New("set both FISHHAWKD_GITHUB_APP_ID and FISHHAWKD_GITHUB_APP_PRIVATE_KEY_FILE")
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return c, errors.New("FISHHAWKD_GITHUB_APP_ID must be a positive integer")
	}
	key, err := os.ReadFile(path)
	if err != nil {
		return c, errors.New("cannot read FISHHAWKD_GITHUB_APP_PRIVATE_KEY_FILE")
	}
	c.GitHubSigner, err = githubapp.NewSignerFromPEM(id, key)
	if err != nil {
		return c, errors.New("FISHHAWKD_GITHUB_APP_PRIVATE_KEY_FILE must contain an RSA private key in PEM format")
	}
	return c, nil
}
