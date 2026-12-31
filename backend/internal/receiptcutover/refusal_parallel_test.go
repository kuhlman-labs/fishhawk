package receiptcutover

import (
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

type refusalDrift struct {
	projection catalogProjection
	tc         relationDrift
}

func (d refusalDrift) name() string { return d.projection.name + "/" + d.tc.name }

func refusalCases(t *testing.T) []refusalDrift {
	t.Helper()
	var jobs []refusalDrift
	add := func(p catalogProjection, cases []relationDrift) {
		for _, tc := range cases {
			jobs = append(jobs, refusalDrift{p, tc})
		}
	}
	add(relations, relationDrifts(t, false))
	add(keys, keyDrifts(false))
	add(tracking, trackingDrifts(false))
	return jobs
}

// Exact names only. Review both the defect and everything it calls before
// adding a case (README.md, Refusal fixture isolation).
func independentRefusals() map[string]bool {
	names := make(map[string]bool)
	add := func(prefix, variants string) {
		for _, v := range strings.Fields(variants) {
			names[prefix+v] = true
		}
	}
	add("relations/", `missing replaced extra-relation parent child unlogged typed array
		added renamed dropped missing-value type precision nullable default identity collation
		disabled no-force policy rule view-dependency row-dependency array-dependency
		repeated-edge receipt-barrier runs-id runs-type runs-state runs-repository`)

	add("keys/", `singleton-unvalidated singleton-no-inherit wrong-check-column extra-check
		fk-parent fk-column fk-delete fk-update fk-match fk-validation fk-absent fk-deferrable
		fk-deferred receipt-fk-parent receipt-fk-column receipt-fk-child receipt-fk-delete
		fk-incoming fk-support ri-order`)
	add("keys/index-", `missing extra decoy impostor rename order include nonunique nulls
		no-predicate attempt expiry predicate collation expression method cluster replica`)
	for table, checks := range map[string]string{
		keyReceipts: `actor_kind actor_subject attempt attempt_id audit caller decided disposition
			fingerprint head id key outcome queue refusal result result_id sequence stage stage_id
			state target transition verb version`,
		keyObservation: "id instant pid service singleton start version",
		keyClocks:      "finite",
	} {
		prefix := "keys/" + table + "_"
		add(prefix+"inert/", "missing renamed decoy true unvalidated no-inherit")
		add(prefix+"pkey/", "missing column include deferred")
		for _, check := range strings.Fields(checks) {
			add(prefix+check+"/", "missing changed")
		}
	}
	for _, fk := range []string{"operator_action_receipts_audit_entry_id_fkey", "operator_action_receipts_caller_account_id_fkey",
		"operator_action_receipts_target_run_id_fkey", "run_terminal_clocks_run_id_fkey"} {
		add("keys/"+fk+"/", "child parent")
	}

	add("tracking/", `extra-runs extra-observation extra-tracker ri-extra ri-missing ri-source
		ri-target ri-order ri-displaced ri-suffix early-tracker tracker-other-schema
		tracker-disabled-other-schema guard-other-schema guard-disabled-other-schema tracker-other-table`)
	for _, fn := range []string{"repo", "guard", "setter", "tracker"} {
		add("tracking/"+fn+"-routine/", "body volatility strict parallel cost search-path security")
	}
	for _, fn := range []string{"guard", "tracker"} {
		add("tracking/"+fn+"-routine/", "reference dependency missing signature extra-overload procedure")
	}
	add("tracking/tracker-routine/", "row-security")
	const binding = "disabled replica renamed redirected wrong-schema arguments when timing event level update-of "
	add("tracking/receipt_cutover_observation_immutable/", binding+"missing ordinary")
	add("tracking/runs_set_updated_at/", binding+"missing always")
	add("tracking/zz_repo_bind_time/", binding+"missing always no-filter")
	add("tracking/track_terminal/", binding+"present always update-only constraint old-table new-table")
	return names
}

// Run serial callbacks through teardown before any worker starts. Workers
// pull from one queue, so an early exit cannot strand a sender.
func dispatchDrifts(jobs []refusalDrift, run func(refusalDrift, bool)) error {
	approved := independentRefusals()
	var pending []refusalDrift
	for _, job := range jobs {
		if job.tc.want != "" && approved[job.name()] {
			pending = append(pending, job)
		} else {
			run(job, true)
		}
	}

	var workers sync.WaitGroup
	var mu sync.Mutex
	var err error
	for range 3 {
		workers.Go(func() {
			// WaitGroup.Go defers Done even on runtime.Goexit. Stop new
			// admissions before releasing the exiting worker's slot.
			var current string
			defer func() {
				if current != "" {
					mu.Lock()
					pending = nil
					err = fmt.Errorf("worker exited during %s", current)
					mu.Unlock()
				}
			}()
			for {
				mu.Lock()
				if len(pending) == 0 {
					mu.Unlock()
					return
				}
				job := pending[0]
				pending = pending[1:]
				mu.Unlock()
				current = job.name()
				run(job, false)
				current = ""
			}
		})
	}
	workers.Wait()
	return err
}

// Observe child lifetimes independently of the queue. Register the returned
// cleanup first so it runs after the fixture has closed and dropped its clone.
type driftCounter struct {
	mu                 sync.Mutex
	seen, active, peak int
	serial, overlap    bool
}

func (c *driftCounter) enter(serial bool) func() {
	c.mu.Lock()
	c.seen++
	c.active++
	c.peak = max(c.peak, c.active)
	if serial {
		c.serial = true
	}
	if c.serial && c.active > 1 {
		c.overlap = true
	}
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		c.active--
		if serial {
			c.serial = false
		}
		c.mu.Unlock()
	}
}

// Called after dispatch joins, including on failure.
func (c *driftCounter) check(dispatched int) error {
	switch {
	case c.overlap:
		return errors.New("serial drift overlapped another case")
	case c.peak > 3:
		return fmt.Errorf("drift peak %d exceeds three", c.peak)
	case c.seen != dispatched:
		return fmt.Errorf("observed %d of %d drift cases", c.seen, dispatched)
	case c.seen > 0 && c.peak == 0:
		return errors.New("no live drift observed")
	case c.seen == 0 && c.peak != 0:
		return fmt.Errorf("drift peak %d without selected cases", c.peak)
	case c.serial:
		return errors.New("serial drift still active")
	case c.active != 0:
		return fmt.Errorf("%d drift cases still active", c.active)
	}
	return nil
}

func TestCutoverRefusalSchedule(t *testing.T) {
	t.Run("bound", func(t *testing.T) { synctest.Test(t, checkDriftBound) })
	t.Run("serial", func(t *testing.T) { synctest.Test(t, checkSerialDrifts) })
	t.Run("exit", func(t *testing.T) { synctest.Test(t, checkWorkerExit) })
	t.Run("inventory", checkDriftInventory)
	t.Run("accounting", checkDriftAccounting)
}

func fakeDrift(p catalogProjection, name string) refusalDrift {
	return refusalDrift{p, relationDrift{name: name, want: "refusal"}}
}

func independentJobs() []refusalDrift {
	return []refusalDrift{
		fakeDrift(relations, "missing"), fakeDrift(keys, "index-extra"),
		fakeDrift(tracking, "track_terminal/present"), fakeDrift(keys, "fk-parent"),
	}
}

func checkDriftBound(t *testing.T) {
	jobs := independentJobs()
	release := make(chan struct{}, 1)
	var started, finished atomic.Int32
	done := make(chan error, 1)
	go func() {
		done <- dispatchDrifts(jobs, func(refusalDrift, bool) {
			started.Add(1)
			<-release // teardown still in progress
			finished.Add(1)
		})
	}()
	for i := range 2 {
		synctest.Wait()
		if started.Load() != int32(3+i) || finished.Load() != int32(i) || len(done) != 0 {
			t.Errorf("after %d releases: started=%d finished=%d returned=%t, want three held (see README.md, Refusal fixture isolation)",
				i, started.Load(), finished.Load(), len(done) != 0)
		}
		if i == 0 {
			release <- struct{}{}
		}
	}
	close(release)
	if err := <-done; err != nil || finished.Load() != 4 {
		t.Errorf("dispatch returned with %d finished, err=%v", finished.Load(), err)
	}
}

func checkSerialDrifts(t *testing.T) {
	protected := []refusalDrift{
		fakeDrift(relations, "owner"), fakeDrift(relations, "filtered-owner"),
		fakeDrift(tracking, "guard-routine/named-execute"), fakeDrift(relations, "order"),
		fakeDrift(tracking, "tracker-routine/lost-execute"),
		{keys, reorderedFKs}, fakeDrift(keys, "operator_action_receipts_id/new"),
		fakeDrift(catalogProjection{name: "unknown"}, "missing"),
		// A formerly refusing case must stay serial if it now publishes.
		{relations, relationDrift{name: "renamed"}},
	}
	jobs := append(independentJobs(), protected...)
	started := make(chan string, len(jobs))
	release := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- dispatchDrifts(jobs, func(job refusalDrift, _ bool) {
			started <- job.name()
			<-release
		})
	}()
	for _, job := range protected {
		synctest.Wait()
		if len(started) != 1 {
			t.Errorf("want %s alone, got %d starts", job.name(), len(started))
			break
		}
		if got := <-started; got != job.name() {
			t.Errorf("want %s alone, got %s", job.name(), got)
			break
		}
		release <- struct{}{}
	}
	close(release)
	if err := <-done; err != nil {
		t.Error(err)
	}
}

func checkWorkerExit(t *testing.T) {
	jobs := independentJobs()
	exit, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	var started atomic.Int32
	go func() {
		done <- dispatchDrifts(jobs, func(job refusalDrift, _ bool) {
			started.Add(1)
			if job.tc.name == "missing" {
				<-exit
				runtime.Goexit()
			}
			<-release
		})
	}()
	synctest.Wait()
	close(exit)
	synctest.Wait() // worker has exited with its two peers still held
	if len(done) != 0 {
		t.Error("returned without joining surviving workers")
	}
	close(release)
	err := <-done
	if err == nil || err.Error() != "worker exited during relations/missing" || started.Load() != 3 {
		t.Errorf("early exit: started=%d err=%v, want three starts and worker failure", started.Load(), err)
	}
}

// Scan the whole batch, including comments and routine bodies. Prefer a
// false positive to overlooking an explicit privilege or role change.
// DROP OWNED affects a role, while CREATE SEQUENCE ... OWNED BY is local.
var privilegedDDL = regexp.MustCompile(`(?is)\b(role|user|group|owner|authorization|privileges|grant|revoke|reassign)\b|\bdrop(\s|/\*.*?\*/|--[^\n]*\n)+owned\b`)

func checkDriftInventory(t *testing.T) {
	want := make(map[string]int)
	include := func(projection string, cases []relationDrift, count int) {
		t.Helper()
		if len(cases) != count {
			t.Errorf("%s has %d cases, want %d (review README.md, Refusal fixture isolation)", projection, len(cases), count)
		}
		for _, tc := range cases {
			want[projection+"/"+tc.name]++
		}
	}
	include("relations", relationDrifts(t, false), 40)
	include("keys", keyDrifts(false), 144)
	include("tracking", trackingDrifts(false), 135)

	// Independent exclusions, including the ACL changes inside rebuilds.
	serial := strings.Fields(`relations/owner relations/runs-owner relations/filtered-owner
		relations/owner-loss relations/table-leak relations/column-leak relations/order relations/generated
		tracking/restore-without-grants keys/ri-recreated tracking/ri-recreated
		relations/unrelated-runs-column keys/unrelated-runs-column tracking/unrelated-runs-column`)
	for _, fn := range []string{"repo", "guard", "setter", "tracker"} {
		p := "tracking/" + fn + "-routine/"
		serial = append(serial, p+"owner", p+"lost-execute", p+"public-execute")
		if fn == "guard" || fn == "tracker" {
			serial = append(serial, p+"named-execute", p+"result", p+"language")
		}
	}
	slices.Sort(serial)
	inspect := func(jobs []refusalDrift) []string {
		t.Helper()
		var mu sync.Mutex
		got := make(map[string]int)
		var alone []string
		var rejected []string
		err := dispatchDrifts(jobs, func(job refusalDrift, serial bool) {
			mu.Lock()
			defer mu.Unlock()
			got[job.name()]++
			if serial {
				alone = append(alone, job.name())
			} else if privilegedDDL.MatchString(job.tc.ddl) {
				rejected = append(rejected, job.name())
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		for name, n := range want {
			if got[name] != n {
				t.Errorf("%s dispatched %d times, want %d", name, got[name], n)
			}
		}
		for name := range got {
			if want[name] == 0 {
				t.Errorf("unexpected dispatch %s", name)
			}
		}
		slices.Sort(alone)
		if !slices.Equal(alone, serial) {
			t.Errorf("serial cases %v, want %v (review README.md, Refusal fixture isolation)", alone, serial)
		}
		return rejected
	}
	jobs := refusalCases(t)
	if bad := inspect(jobs); len(bad) != 0 {
		t.Errorf("explicit role or privilege SQL in pool: %v (review README.md, Refusal fixture isolation)", bad)
	}

	// Change only SQL, keeping the admitted name, refusal and full inventory.
	// Nothing in this inspection executes the copied DDL.
	const admitted = "relations/missing"
	i := slices.IndexFunc(jobs, func(job refusalDrift) bool { return job.name() == admitted })
	if i < 0 || jobs[i].tc.want == "" || jobs[i].tc.ddl == "" {
		t.Fatal("missing pooled refusal control")
	}
	for _, sql := range []string{
		"CrEaTe/* gap */RoLe suspect", "ALTER -- gap\n USER suspect NOLOGIN",
		"DROP GROUP suspect", "ALTER GROUP suspect ADD USER member",
		"SET LOCAL /* gap */ ROLE suspect", "SET SESSION AUTHORIZATION suspect",
		"ALTER TABLE public.runs OWNER\nTO suspect", "REASSIGN OWNED BY suspect TO another",
		"DROP /* gap */ OWNED BY suspect", "ALTER DEFAULT PRIVILEGES FOR CURRENT_USER",
		"GRANT suspect TO member", "gRaNt\nSELECT ON public.runs TO PUBLIC",
		"REVOKE /* gap */ SELECT ON public.runs FROM PUBLIC",
	} {
		modified := slices.Clone(jobs)
		modified[i].tc.ddl += "; " + sql
		if bad := inspect(modified); !slices.Equal(bad, []string{admitted}) {
			t.Errorf("inventory accepted %q in %s, rejected %v", sql, admitted, bad)
		}
	}
}

func checkDriftAccounting(t *testing.T) {
	require := func(c *driftCounter, n int, want string) {
		t.Helper()
		var got string
		if err := c.check(n); err != nil {
			got = err.Error()
		}
		if got != want {
			t.Errorf("counter error = %q, want %q", got, want)
		}
	}
	var clean driftCounter
	require(&clean, 0, "")
	require(&clean, 1, "observed 0 of 1 drift cases")
	require(&driftCounter{seen: 1}, 1, "no live drift observed")
	require(&driftCounter{peak: 1}, 0, "drift peak 1 without selected cases")
	require(&driftCounter{serial: true}, 0, "serial drift still active")
	require(&driftCounter{active: 1}, 0, "1 drift cases still active")
	require(&driftCounter{overlap: true}, 0, "serial drift overlapped another case")
	release := []func(){clean.enter(false), clean.enter(false), clean.enter(false)}
	require(&clean, 3, "3 drift cases still active")
	for _, leave := range release {
		leave()
	}
	require(&clean, 3, "")
	require(&clean, 4, "observed 3 of 4 drift cases")
	var over driftCounter
	release = []func(){over.enter(false), over.enter(false), over.enter(false), over.enter(false)}
	for _, leave := range release {
		leave()
	}
	require(&over, 4, "drift peak 4 exceeds three")
	if over.active != 0 {
		t.Error("over-limit cleanup leaked active cases")
	}
	for _, first := range []bool{true, false} {
		var mixed driftCounter
		a, b := mixed.enter(first), mixed.enter(!first)
		a()
		b()
		require(&mixed, 2, "serial drift overlapped another case")
		if mixed.active != 0 {
			t.Error("cleanup leaked active cases")
		}
	}
}
