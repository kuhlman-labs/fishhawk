package postgres_test

import (
	"sync"
	"testing"
	"testing/synctest"
)

// Each serial parent owns its own slots. Hold a slot until t.Run has
// returned through child cleanup, so the cases must stay free of t.Parallel.
func runLockCases(count int, run func(int)) {
	slots := make(chan struct{}, 4)
	var cases sync.WaitGroup
	for i := range count {
		cases.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			run(i)
		})
	}
	cases.Wait()
}

func TestLockCasesBounded(t *testing.T) {
	const count = 14
	const limit = 4

	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		done := make(chan struct{})
		var mu sync.Mutex
		var entered, active, peak int
		var completed [count]int
		go func() {
			runLockCases(count, func(i int) {
				mu.Lock()
				entered++
				active++
				peak = max(peak, active)
				mu.Unlock()

				<-release

				mu.Lock()
				active--
				completed[i]++
				mu.Unlock()
			})
			close(done)
		}()

		synctest.Wait()
		// Keep failures nonfatal until all callbacks can exit.
		if entered != limit || active != limit {
			t.Errorf("before release: entered=%d active=%d, want both %d", entered, active, limit)
		}
		select {
		case <-done:
			t.Error("dispatcher returned while callbacks were held")
		default:
		}
		close(release)

		synctest.Wait()
		if active != 0 {
			t.Errorf("active callbacks after release = %d, want 0", active)
		}
		if peak > limit {
			t.Errorf("peak active callbacks = %d, want at most %d", peak, limit)
		}
		for i, n := range completed {
			if n != 1 {
				t.Errorf("callback %d completed %d times, want once", i, n)
			}
		}
		select {
		case <-done:
		default:
			t.Error("dispatcher did not return after release")
		}
	})
}
