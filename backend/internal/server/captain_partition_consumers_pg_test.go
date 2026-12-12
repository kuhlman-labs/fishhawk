package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/captain"
	"github.com/kuhlman-labs/fishhawk/backend/internal/handoverbrief"
	"github.com/kuhlman-labs/fishhawk/backend/internal/pgtest"
	"github.com/kuhlman-labs/fishhawk/backend/internal/userreport"
	"github.com/kuhlman-labs/fishhawk/backend/internal/workmgmt"
)

// Captain-gated CONSUMERS of the repository-partition captain record (#6207,
// Captain ruling D89): the handover brief, the comms scan and the delegation
// read each read the captain from the REPOSITORY's partition through
// repoCaptainReader, with the caller's (or run's) account used only for
// visibility. Every test seats the captain in a partition that differs from
// the reader's own, so a consumer that read the reader's partition would see
// a vacant record and the assertion would go RED.

// TestHandoverBrief_ReadsRepositoryPartitionCaptain (CF11): the captain is
// seated in the UNTENANTED repository partition and a reader bound to account
// A asks for the brief. It is anchored at the seat (the captain's subject and
// the since-last-handover window), not the vacant-record shape A's own empty
// partition would give.
func TestHandoverBrief_ReadsRepositoryPartitionCaptain(t *testing.T) {
	f := newBriefPG(t)
	f.srv.cfg.RepoPartitions = staticRepoPartitions{briefPGRepo: {Basis: captainPartitionBasisAppNotInstalled}}
	assigned := f.seedCaptain(t, "github:alice")

	w := serveBrief(t, f.srv, "/v0/handover-brief?repo="+briefPGRepo, &Identity{Subject: "github:reader", AccountID: uuid.NewString()})
	if w.Code != http.StatusOK {
		t.Fatalf("tenanted GET /v0/handover-brief = %d:\n%s", w.Code, w.Body.String())
	}
	var b handoverbrief.Brief
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if b.CaptainSubject != "github:alice" {
		t.Errorf("captain_subject = %q, want github:alice from the untenanted repository partition", b.CaptainSubject)
	}
	if b.Window.Basis != handoverbrief.BasisSinceLastHandover || b.Window.FromSequence != assigned.Sequence+1 {
		t.Errorf("window = %+v, want since_last_handover from %d (anchored at the seat)", b.Window, assigned.Sequence+1)
	}
}

// TestHandoverBrief_ForeignPartitionIsUnavailableNotVacant: the repository is
// mapped to account A with the captain seated there, and a reader bound to
// account B asks for the brief. The record is not B's to read, so the brief
// cannot be established (503 handover_brief_unavailable) rather than being
// composed over a vacant seat; the captain is not disclosed.
func TestHandoverBrief_ForeignPartitionIsUnavailableNotVacant(t *testing.T) {
	f := newBriefPG(t)
	acctA := uuid.New()
	f.srv.cfg.RepoPartitions = staticRepoPartitions{briefPGRepo: {AccountID: &acctA, Basis: captainPartitionBasisInstallationAccount}}
	(&captainPG{pool: f.pool, audit: audit.NewPostgresRepository(f.pool)}).seedAccountCaptain(t, acctA, briefPGRepo, "github:alice")

	w := serveBrief(t, f.srv, "/v0/handover-brief?repo="+briefPGRepo, &Identity{Subject: "github:reader", AccountID: uuid.NewString()})
	wantCode(t, w, http.StatusServiceUnavailable, "handover_brief_unavailable")
	if body := w.Body.String(); strings.Contains(body, "github:alice") {
		t.Fatalf("foreign-tenant brief discloses the captain: %s", body)
	}

	// The same reader in A gets the seated brief.
	w = serveBrief(t, f.srv, "/v0/handover-brief?repo="+briefPGRepo, &Identity{Subject: "github:reader", AccountID: acctA.String()})
	if w.Code != http.StatusOK {
		t.Fatalf("same-account GET = %d:\n%s", w.Code, w.Body.String())
	}
	var b handoverbrief.Brief
	_ = json.Unmarshal(w.Body.Bytes(), &b)
	if b.CaptainSubject != "github:alice" {
		t.Fatalf("same-account captain_subject = %q, want github:alice", b.CaptainSubject)
	}
}

// TestCommsScan_ReadsRepositoryPartitionCaptain (CF12, approval condition
// C5): the repository is mapped to account A with github:captain seated
// there, and the run is UNTENANTED. An issue authored by the forge login
// "captain" (an outsider by association) classifies INTERNAL on the captain
// basis, so it is excluded and counted; read from the run's own (untenanted,
// vacant) partition it would classify EXTERNAL and be shown. The scan carries
// no captain_unavailable degradation.
func TestCommsScan_ReadsRepositoryPartitionCaptain(t *testing.T) {
	pool := pgtest.NewPool(t)
	acctA := uuid.New()
	f := newCSFixture(t, func(c *Config) {
		c.CaptainStore = captain.NewStore(pool)
		c.RepoPartitions = staticRepoPartitions{commsTestRepo: {AccountID: &acctA, Basis: captainPartitionBasisInstallationAccount}}
	})
	if f.runRow.AccountID != "" {
		t.Fatalf("fixture run account = %q, want an untenanted run", f.runRow.AccountID)
	}
	(&captainPG{pool: pool, audit: audit.NewPostgresRepository(pool)}).seedAccountCaptain(t, acctA, commsTestRepo, "github:captain")
	captainAuthor := workmgmt.ReportAuthor{Login: "captain", Association: "NONE", AssociationResolved: true}
	f.reader.items = []workmgmt.UserReportItem{
		csIssue(10, "Export to CSV fails silently", "Nothing happens.", csBase.Add(1*time.Minute), commsExternalAuthor),
		csIssue(11, "Captain's own note", "Filed by the captain.", csBase.Add(2*time.Minute), captainAuthor),
	}
	_, g := f.gather(t)

	if got, want := csShownIDs(g), []string{"UR-issue-10"}; !csEqual(got, want) {
		t.Fatalf("shown = %v, want %v (the captain-authored issue is internal)", got, want)
	}
	if g.Payload.ClassExcluded.Internal != 1 {
		t.Fatalf("class_excluded = %+v, want internal 1 (the repository-partition captain's issue)", g.Payload.ClassExcluded)
	}
	for _, d := range g.Payload.Degradations {
		if d.Reason == "captain_unavailable" {
			t.Fatalf("degradations = %+v, want no captain_unavailable", g.Payload.Degradations)
		}
	}
}

// TestCommsScan_ForeignPartitionCaptainUnavailable: the run is TENANTED in
// account B while the repository is mapped to account A. The record is not
// the run's to read, so the scan names captain_unavailable (never vacant and
// never A's captain) and the captain-login issue stays external.
func TestCommsScan_ForeignPartitionCaptainUnavailable(t *testing.T) {
	pool := pgtest.NewPool(t)
	acctA := uuid.New()
	f := newCSFixture(t, func(c *Config) {
		c.CaptainStore = captain.NewStore(pool)
		c.RepoPartitions = staticRepoPartitions{commsTestRepo: {AccountID: &acctA, Basis: captainPartitionBasisInstallationAccount}}
	})
	acctB := uuid.New()
	f.runRow.AccountID = acctB.String()
	f.rr.seedRun(f.runRow)
	// The scan's cursor is keyed by the run's account: seed B's issues cursor
	// where the fixture seeds the untenanted one.
	f.cursors.vals[csCursorKey(userreport.Key{Repo: commsTestRepo, Source: userreport.SourceIssues, AccountID: &acctB})] = csBase.Add(-time.Hour)
	(&captainPG{pool: pool, audit: audit.NewPostgresRepository(pool)}).seedAccountCaptain(t, acctA, commsTestRepo, "github:captain")
	f.reader.items = []workmgmt.UserReportItem{
		csIssue(11, "Captain's own note", "Filed by the captain.", csBase.Add(2*time.Minute),
			workmgmt.ReportAuthor{Login: "captain", Association: "NONE", AssociationResolved: true}),
	}
	_, g := f.gather(t)

	if got := csShownIDs(g); !csEqual(got, []string{"UR-issue-11"}) {
		t.Fatalf("shown = %v, want the captain-login issue external (A's captain is not the run's to read)", got)
	}
	found := false
	for _, d := range g.Payload.Degradations {
		found = found || d.Reason == "captain_unavailable"
	}
	if !found {
		t.Fatalf("degradations = %+v, want captain_unavailable", g.Payload.Degradations)
	}
}

// --- the delegation read (GET /v0/repos/{owner}/{name}/delegation) -----------

// TestDelegationView_TenantedReaderSeesRepositoryRecord: a reader bound to
// account A reads the delegation of an UNTENANTED repository whose captain is
// seated untenanted; the confirmation block names that captain.
func TestDelegationView_TenantedReaderSeesRepositoryRecord(t *testing.T) {
	f := newDelegationConfirmPG(t)
	f.srv.cfg.RepoPartitions = staticRepoPartitions{"acme/app": {Basis: captainPartitionBasisAppNotInstalled}}
	f.seedSpecAt(t, confirmSpecA, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	f.seedCaptain(t, "acme/app", confirmCaptain)

	got := delegationViewAs(t, f.srv, Identity{Subject: "github:reader", AccountID: uuid.NewString()})
	if got.Confirmation == nil || got.Confirmation.Captain == nil || *got.Confirmation.Captain != confirmCaptain {
		t.Fatalf("confirmation = %+v, want captain %s from the untenanted repository partition", got.Confirmation, confirmCaptain)
	}
}

// TestDelegationView_OmitsConfirmationOnForeignOrUnresolvedPartition: the
// declaration is still served, but the confirmation blocks are OMITTED (as an
// unwired store omits them) when the partition belongs to another account or
// cannot be resolved. Each arm has a seated captain, so a read of any
// partition would produce a block.
func TestDelegationView_OmitsConfirmationOnForeignOrUnresolvedPartition(t *testing.T) {
	t.Run("foreign account", func(t *testing.T) {
		f := newDelegationConfirmPG(t)
		acctA := uuid.New()
		f.srv.cfg.RepoPartitions = staticRepoPartitions{"acme/app": {AccountID: &acctA, Basis: captainPartitionBasisInstallationAccount}}
		f.seedSpecAt(t, confirmSpecA, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
		f.seedAccountCaptain(t, acctA, "acme/app", confirmCaptain)

		wantNoConfirmation(t, delegationViewAs(t, f.srv, Identity{Subject: "github:reader", AccountID: uuid.NewString()}))
		if got := delegationViewAs(t, f.srv, Identity{Subject: "github:reader", AccountID: acctA.String()}); got.Confirmation == nil ||
			got.Confirmation.Captain == nil || *got.Confirmation.Captain != confirmCaptain {
			t.Fatalf("same-account confirmation = %+v, want captain %s", got.Confirmation, confirmCaptain)
		}
	})
	t.Run("unresolved", func(t *testing.T) {
		f := newDelegationConfirmPG(t)
		f.srv.cfg.RepoPartitions = erroringRepoPartitions{err: errors.New("forge down")}
		f.seedSpecAt(t, confirmSpecA, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
		f.seedCaptain(t, "acme/app", confirmCaptain)

		wantNoConfirmation(t, delegationViewAs(t, f.srv, Identity{Subject: "github:reader"}))
	})
}

func delegationViewAs(t *testing.T, s *Server, id Identity) delegationResponse {
	t.Helper()
	w := serveDelegationAs(t, s, "", "", id)
	if w.Code != http.StatusOK {
		t.Fatalf("GET delegation = %d: %s", w.Code, w.Body.String())
	}
	var out delegationResponse
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}

func wantNoConfirmation(t *testing.T, got delegationResponse) {
	t.Helper()
	if len(got.Workflows) == 0 {
		t.Fatal("the declaration was not served")
	}
	if got.Confirmation != nil {
		t.Fatalf("confirmation = %+v, want the block omitted", got.Confirmation)
	}
	for _, wf := range got.Workflows {
		if wf.Confirmation != nil {
			t.Fatalf("workflow %s confirmation = %+v, want omitted", wf.ID, wf.Confirmation)
		}
	}
}
