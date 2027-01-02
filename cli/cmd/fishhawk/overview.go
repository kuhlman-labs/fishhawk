package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kuhlman-labs/fishhawk/cli/internal/httpclient"
)

const exitOverviewIncomplete = 3

type overviewOptions struct {
	commonFlags
	short, json, watch bool
	repo               string
}

func overviewFlags(out io.Writer) (*flag.FlagSet, *overviewOptions) {
	fs := flag.NewFlagSet("fishhawk", flag.ContinueOnError)
	fs.SetOutput(out)
	opts := &overviewOptions{commonFlags: bindCommonFlags(fs)}
	*opts.timeout = 10 * time.Second
	fs.Lookup("timeout").DefValue = opts.timeout.String()
	fs.BoolVar(&opts.short, "short", false, "Print one summary line")
	fs.BoolVar(&opts.json, "json", false, "Print one JSON object per check")
	fs.BoolVar(&opts.watch, "watch", false, "Check again 30 seconds after each result")
	fs.StringVar(&opts.repo, "repo", "", "Show only this repository (owner/name)")
	return fs, opts
}

func runOverview(args []string, stdout, stderr io.Writer) int {
	var diag strings.Builder
	fs, opts := overviewFlags(&diag)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(stdout)
			return exitOK
		}
		_, _ = io.WriteString(stderr, diag.String())
		return exitUsage
	}
	var problem string
	switch {
	case fs.NArg() != 0:
		problem = "unexpected argument"
	case opts.short && opts.json:
		problem = "choose either --short or --json"
	case *opts.timeout <= 0:
		problem = "--timeout must be positive"
	case inboxFlagSet(fs, "repo") && !validInboxRepo(opts.repo):
		problem = "--repo requires owner/name"
	}
	if problem != "" {
		_, _ = fmt.Fprintln(stderr, "fishhawk:", problem)
		printUsage(stderr)
		return exitUsage
	}
	return opts.loop(stdout, stderr)
}

var overviewNow = time.Now

var overviewWait = func(signals chan os.Signal, interval time.Duration) bool {
	select {
	case <-signals:
		return false
	case <-time.After(interval):
		return true
	}
}

// Stop first so a signal racing the timer or completed reads cannot be
// stranded on a channel the next phase no longer listens to.
func stopOverviewSignals(signals chan os.Signal) bool {
	signal.Stop(signals)
	select {
	case <-signals:
		return true
	default:
		return false
	}
}

func (o *overviewOptions) loop(stdout, stderr io.Writer) int {
	var last *time.Time
	status := exitOverviewIncomplete
	first := true
	for {
		// Leave the default disposition in force during stored-token refresh.
		c := newClient(o.commonFlags)
		var signals chan os.Signal
		if o.watch {
			signals = make(chan os.Signal, 1)
			signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
		}
		pages, interrupted := readOverview(c, signals)
		if interrupted {
			signal.Stop(signals)
			return status
		}
		snapshot := projectOverview(pages, o.repo, overviewNow(), last)
		output := snapshot.render(o)
		if !first && !o.short && !o.json {
			output = "\n" + output
		}
		// A pipe reader can stay open indefinitely without draining the pipe.
		if o.watch && stopOverviewSignals(signals) {
			return status
		}
		if err := writeInbox(stdout, output); err != nil {
			if errors.Is(err, syscall.EPIPE) {
				return exitOK
			}
			_, _ = fmt.Fprintln(stderr, "fishhawk: cannot write overview to stdout")
			return exitFailure
		}
		status = snapshot.status()
		if !o.watch {
			return status
		}
		signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
		first = false
		last = snapshot.LastCompleteAt
		elapsed := overviewWait(signals, 30*time.Second)
		if stopOverviewSignals(signals) || !elapsed {
			return status
		}
	}
}

type overviewPage struct {
	data overviewObject
	err  error
}

type overviewPages struct {
	attention, work overviewPage
	refused         bool
}

func readOverview(c *httpclient.Client, signals <-chan os.Signal) (overviewPages, bool) {
	if _, refused := c.HTTP.Transport.(credentialRefusal); refused {
		return overviewPages{refused: true}, false
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var p overviewPages
	var reads sync.WaitGroup
	reads.Go(func() { p.attention.data, p.attention.err = c.Attention(ctx) })
	reads.Go(func() { p.work.data, p.work.err = c.Work(ctx) })
	done := make(chan struct{})
	go func() { reads.Wait(); close(done) }()
	select {
	case <-done:
		return p, false
	case <-signals:
		cancel()
		<-done
		return overviewPages{}, true
	}
}
