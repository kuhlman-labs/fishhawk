package receiptcutover

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestObserverBinding(t *testing.T) {
	a := attempt{"primary EU", uuid.New(), 2*time.Second + 1, 3*time.Second + 1,
		release{"v1.2.3", releaseSHA, 141}}
	record := reservation{a, testIssuer, testObserver, true, true, true, cleanHistory(a.Service)}
	owner := sessionIdentity{"tcp", "127.0.0.1:5432", "cutover", "owner", "owner", 41, time.Unix(123, 0).UTC()}
	started := time.Now()
	want := receiptObsBinding{record, owner, started}
	reply := result{committed, owner.PID, owner.BackendStart, acquisitionEvidence{Started: started}}

	t.Run("capture", func(t *testing.T) {
		input, intended := want, a
		got, ok := receiptObsBind(input.reservation, intended, testIssuer, testObserver, input.owner, input.started)
		input.Observer, input.History.Complete, intended.Total = "other", false, 1
		input.owner.PID, input.started = 2, time.Time{}
		if !ok || got != want || !got.receiptObsMatches(want, reply) {
			t.Fatalf("lost original binding: ok=%t equal=%t matches=%t", ok, got == want, got.receiptObsMatches(want, reply))
		}
	})
	reject := func(t *testing.T, r reservation, intended attempt, issuer, observer string, id sessionIdentity, epoch time.Time) {
		t.Helper()
		got, ok := receiptObsBind(r, intended, issuer, observer, id, epoch)
		if ok || got != (receiptObsBinding{}) {
			t.Fatalf("invalid binding: ok=%t zero=%t", ok, got == (receiptObsBinding{}))
		}
	}
	for _, tc := range append(tupleDefects(),
		tupleDefect{name: "acquisition-minus", mismatch: func(a *attempt) { a.Acquisition-- }},
		tupleDefect{name: "total-minus", mismatch: func(a *attempt) { a.Total-- }},
	) {
		t.Run("attempt/"+tc.name, func(t *testing.T) {
			intended := a
			tc.mismatch(&intended)
			reject(t, record, intended, testIssuer, testObserver, owner, started)
		})
	}
	for name, blank := range map[string]string{"empty": "", "space": "\t\u2003 "} {
		t.Run("issuer-"+name, func(t *testing.T) {
			r := record
			r.Issuer = blank
			reject(t, r, a, blank, testObserver, owner, started)
		})
		t.Run("observer-"+name, func(t *testing.T) {
			r := record
			r.Observer = blank
			reject(t, r, a, testIssuer, blank, owner, started)
		})
	}
	for name, change := range map[string]func(*reservation){
		"issuer":     func(r *reservation) { r.Issuer += " " },
		"observer":   func(r *reservation) { r.Observer += " " },
		"unconsumed": func(r *reservation) { r.Consumed = false },
		"resolved":   func(r *reservation) { r.Unresolved = false },
		"shared":     func(r *reservation) { r.SoleSubmitter = false },
	} {
		t.Run(name, func(t *testing.T) {
			r := record
			change(&r)
			reject(t, r, a, testIssuer, testObserver, owner, started)
		})
	}
	for name, change := range map[string]func(*sessionIdentity){
		"pid":      func(id *sessionIdentity) { id.PID = 0 },
		"start":    func(id *sessionIdentity) { id.BackendStart = time.Time{} },
		"database": func(id *sessionIdentity) { id.Database = "" },
		"login":    func(id *sessionIdentity) { id.SessionUser = "" },
	} {
		t.Run("owner-"+name, func(t *testing.T) {
			id := owner
			change(&id)
			reject(t, record, a, testIssuer, testObserver, id, started)
		})
	}
	t.Run("missing-epoch", func(t *testing.T) {
		reject(t, record, a, testIssuer, testObserver, owner, time.Time{})
	})
	for name, change := range map[string]func(*result){
		"pid":      func(r *result) { r.PID++ },
		"reuse":    func(r *result) { r.BackendStart = r.BackendStart.Add(time.Microsecond) },
		"late":     func(r *result) { r.Acquisition.Started = started.Add(1) },
		"stripped": func(r *result) { r.Acquisition.Started = started.Round(0) },
	} {
		t.Run("result-"+name, func(t *testing.T) {
			r := reply
			change(&r)
			if want.receiptObsMatches(want, r) {
				t.Fatal("accepted foreign result")
			}
		})
	}
	t.Run("foreign", func(t *testing.T) {
		r := record
		r.Attempt.ObservationID = uuid.New()
		foreign, ok := receiptObsBind(r, r.Attempt, testIssuer, testObserver, owner, started)
		if !ok {
			t.Fatal("valid second attempt refused")
		}
		if want.receiptObsMatches(foreign, reply) {
			t.Fatal("accepted different intended attempt")
		}
	})
	t.Run("absent", func(t *testing.T) {
		var missing receiptObsBinding
		if missing.receiptObsMatches(missing, result{}) {
			t.Fatal("accepted absent binding")
		}
	})
}
