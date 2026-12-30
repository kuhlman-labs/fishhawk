package postgres_test

import "testing"

// Keep each dirty destination on a separate clone. The late index commits
// only after the observer sees the down backend waiting behind its creator.
func TestRunTerminalClockLockTiming(t *testing.T) {
	cases := []opLockCase{
		{name: "up-default", up: true},
		{name: "up-loose", up: true, inherited: 3500},
		{name: "up-tight", up: true, inherited: 750},
		{name: "up-statement", up: true, statement: 750},
		{name: "down-default"},
		{name: "down-loose", inherited: 3500},
		{name: "down-tight", inherited: 750},
		{name: "down-statement", statement: 750},
		{name: "down-drop-runs", parent: "runs"},
		{name: "down-drop-runs-tight", parent: "runs", inherited: 750},
		{name: "late-index", late: true},
		{name: "free-up", up: true, free: true},
		{name: "free-down", free: true},
	}
	runLockCases(len(cases), func(i int) {
		tc := cases[i]
		tc.boundary = clockBoundary()
		t.Run(tc.name, tc.check)
	})
}

func TestRunTerminalClockSettings(t *testing.T) {
	clockBoundary().settings(t, []lockLimit{{0, 2000}, {3500, 2000}, {750, 750}})
}
