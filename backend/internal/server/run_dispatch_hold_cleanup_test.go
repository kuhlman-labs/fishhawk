package server

import (
	"testing"
	"testing/synctest"
)

func TestHoldNoticeCleanup(t *testing.T) {
	for _, name := range []string{"watch-get", "mailbox", "run", "replacement", "campaign", "replica"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { checkHoldNoticeCleanup(t, name) })
		})
	}
}

func checkHoldNoticeCleanup(t *testing.T, name string) {
	var s *Server
	var want, prior holdNoticeSender
	if name == "watch-get" || name == "mailbox" {
		prev := holdNoticeMailbox
		t.Cleanup(func() { holdNoticeMailbox = prev })
	}

	// Cancellation starts cleanup. Wait keeps the worker from finishing
	// until cleanup blocks on the drain. Without it the observer runs
	// first, before either its safety join or synctest's final join.
	cancelled := t.Context().Done()
	done := make(chan holdNoticeSender, 1)
	worker := func() {
		<-cancelled
		synctest.Wait()
		var sender holdNoticeSender
		if name == "mailbox" {
			sender = holdNoticeMailbox(s)
		}
		done <- sender
	}
	t.Cleanup(func() {
		select {
		case got := <-done:
			if got != want {
				t.Error("worker did not see the fixture sender")
			}
		default:
			t.Error("cleanup returned with hold work unfinished")
		}
		s.waitHoldNotices()
		if name == "mailbox" && holdNoticeMailbox(s) != prior {
			t.Error("cleanup did not restore the previous sender")
		}
	})

	switch name {
	case "watch-get":
		f := newWatchHoldHandlerFixture(t, 1)
		s = f.s
		r := f.rr.seedRun()
		f.seedWatchSet(t, r.ID, 1, "owed notice")
		// Only a real delivery on this server can signal completion.
		holdNoticeMailbox = func(server *Server) holdNoticeSender {
			if server == s {
				worker()
			}
			return nil
		}
		watchHoldHandlerGetAs(t, s, r.ID, untilMergedOperatorIdentity)
		return
	case "mailbox":
		prior = &holdNoticeFakeSender{}
		holdNoticeMailbox = func(*Server) holdNoticeSender { return prior }
		f := newHoldNoticeFixture(t)
		s, want = f.s, f.sender
	case "run":
		s = newRunHoldFixture(t).s
	case "replacement":
		s = newRedactFixture(t, redactAcctA, redactRepo, nil).s
	case "campaign":
		s = newAwaitingFixture(t).s
	case "replica":
		f := &watchHoldPG{t: t}
		s = f.server()
		f.server() // A later replica must not displace the first one's drain.
	}
	s.bgHoldNotices.Go(worker)
}
