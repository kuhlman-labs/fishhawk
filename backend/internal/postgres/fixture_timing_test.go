package postgres_test

import (
	"os"
	"testing"
	"time"
)

const (
	pg16Bootstrap = "bootstrap"
	pg16Gate      = "gate"
	pg16External  = "external"
)

type pg16Timing struct {
	start, readyAt, exit time.Time
	route                string
	version              int
}

// Call before acquiring the URL and immediately defer timer.done(). The first
// Cleanup runs last, so the total includes even the database/container drop.
// Set version from server_version_num on the actual fixture connection.
func pg16StartTiming(t *testing.T) *pg16Timing {
	timer := &pg16Timing{start: time.Now(), route: pg16Bootstrap}
	if os.Getenv(gateContainerEnv) == "1" {
		timer.route = pg16Gate
	} else if os.Getenv(externalPGURLEnv) != "" {
		timer.route = pg16External
	}
	t.Cleanup(func() {
		total := time.Since(timer.start)
		incomplete := "none"
		if timer.exit.IsZero() {
			timer.exit = timer.start.Add(total)
			incomplete = "body-exit,teardown"
		}
		if timer.readyAt.IsZero() {
			timer.readyAt = timer.exit
			incomplete = "setup,body"
		}
		t.Logf("fixture=%s route=%s server_version_num=%d setup=%s body=%s teardown=%s total=%s incomplete=%s",
			t.Name(), timer.route, timer.version, timer.readyAt.Sub(timer.start), timer.exit.Sub(timer.readyAt),
			total-timer.exit.Sub(timer.start), total, incomplete)
	})
	return timer
}

func (timer *pg16Timing) ready() { timer.readyAt = time.Now() }
func (timer *pg16Timing) done()  { timer.exit = time.Now() }
