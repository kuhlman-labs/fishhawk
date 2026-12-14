package repoidentity

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubapp"
	db "github.com/kuhlman-labs/fishhawk/backend/internal/repoidentity/db"
)

var (
	birth   = time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
	tenantA = uuid.UUID{10}
	tenantB = uuid.UUID{11}
	localID = uuid.UUID{21}
	forgeID = identityKey{"github", "github.com", "101"}
)

const observedName = "acme/old"

func legacy(n byte) observation {
	name := "Acme/Old"
	return observation{rowFacts: rowFacts{Key: rowKey{Table: "runs", ID: uuid.UUID{n}}, Repo: &name, At: birth, Version: "1"}}
}

func routeFact(ref string, owner *uuid.UUID, id identityKey) scopeEvidence {
	r := sourceRoute{Provider: id.Provider, Host: id.Host, Scope: forge.FromRef(ref), AccountID: owner, Endpoint: "https://" + id.Host + "/api/v3"}
	f := sourceFact{Identity: id, DisplayName: "Acme/New", CreatedAt: birth, Proven: true}
	return scopeEvidence{sourceRoute: r, ByName: map[string]sourceFact{observedName: f}}
}

type recordingStore struct {
	opts                                     Options
	before                                   inventory
	scopes                                   []scopeEvidence
	scans, fetches, checks, writes, reads    int
	snapshotErr, checkErr, writeErr, readErr error
	batch                                    []binding
	result                                   *applyResult
	later                                    map[rowKey]string
}

func fixture() *recordingStore {
	return &recordingStore{
		opts:   Options{Sources: SourceConfig{GitHubSigner: &githubapp.Signer{}}, Apply: true},
		before: inventory{Rows: []observation{legacy(1)}},
		scopes: []scopeEvidence{routeFact("7", nil, forgeID)},
	}
}

func (s *recordingStore) register(owner *uuid.UUID) {
	s.before.Rows[0].AccountID = owner
	s.scopes[0].AccountID = owner
	s.before.Installations = []db.InstallationsRow{{Provider: "github", InstallationRef: "7", AccountID: *owner}}
}

func (s *recordingStore) prior(owner *uuid.UUID, name string) {
	s.before.Identities = []db.IdentitiesRow{{Provider: "github", ForgeHost: "github.com", ForgeRepoID: "101", ID: localID, AccountID: owner, DisplayName: name}}
}

func (s *recordingStore) claim(id uuid.UUID, name string, closed bool) {
	s.before.Claims = append(s.before.Claims, db.ClaimsRow{Provider: "github", ForgeHost: "github.com", NameFolded: name, RepositoryID: id, SupersededAt: pgtype.Timestamptz{Valid: closed}})
}

func (s *recordingStore) snapshot(context.Context) (inventory, error) {
	s.scans++
	return s.before, s.snapshotErr
}

func (s *recordingStore) checkRegistrations(_ context.Context, regs registrations) error {
	s.checks++
	if !reflect.DeepEqual(regs, s.before.registrations) {
		return errors.New("different registrations")
	}
	return s.checkErr
}

func (s *recordingStore) collect(ctx context.Context, _ SourceConfig, snap inventory, check func(context.Context, registrations) error) ([]scopeEvidence, error) {
	s.fetches++
	return s.scopes, check(ctx, snap.registrations)
}

func (s *recordingStore) apply(_ context.Context, before inventory, batch []binding) (applyResult, error) {
	s.writes++
	s.batch = batch
	if !reflect.DeepEqual(before, s.before) {
		return applyResult{}, errors.New("snapshot replaced")
	}
	if s.result != nil {
		return *s.result, s.writeErr
	}
	result := applyResult{Bound: make(map[rowKey]rowBinding)}
	for _, b := range batch {
		result.Bound[b.Key] = rowBinding{RepositoryID: localID}
	}
	for _, o := range before.Rows {
		if _, ok := result.Bound[o.Key]; !ok {
			result.Remaining = append(result.Remaining, o)
		}
	}
	return result, nil
}

func (s *recordingStore) readMissing(_ context.Context, keys []rowKey) (map[rowKey]string, error) {
	s.reads++
	for _, key := range keys {
		if _, ok := s.later[key]; !ok {
			return nil, errors.New("unexpected readback")
		}
	}
	return s.later, s.readErr
}

func (s *recordingStore) run(t *testing.T, wantError bool) *Report {
	t.Helper()
	r, err := runBackfill(t.Context(), s, s.opts, s.collect)
	if (err != nil) != wantError || r == nil || s.scans != 1 {
		t.Fatalf("error=%v", err)
	}
	if err != nil && strings.Contains(err.Error(), "secret") {
		t.Fatal("unsafe diagnostic")
	}
	return r
}

func (s *recordingStore) check(t *testing.T, reason string, wantError bool) *Report {
	t.Helper()
	r := s.run(t, wantError)
	if len(r.Rows) != 1 || r.Rows[0].Key != s.before.Rows[0].Key {
		t.Fatal("wrong keys")
	}
	d := r.Rows[0]
	if d.Reason != reason {
		t.Fatalf("got %s %s", d.Status, d.Reason)
	}
	want := TableTotal{Table: d.Key.Table}
	status := "unresolved"
	writes := 0
	if reason != "" {
		want.Unresolved = 1
		if reason == "no repository text" {
			want.Excluded = 1
		}
		if d.Identity != (identityKey{}) || d.RepositoryID != nil {
			t.Fatal("refusal disclosed identity")
		}
	} else {
		want.Resolved = 1
		status = "planned"
		if s.opts.Apply {
			writes = 1
			status = "committed"
			if len(s.batch) != 1 || s.batch[0].Key != d.Key || s.batch[0].Identity != d.Identity {
				t.Fatal("wrong batch")
			}
			if !sameUUID(d.RepositoryID, &localID) {
				t.Fatal("missing returned UUID")
			}
		}
	}
	if d.Status != status || s.writes != writes || r.Committed != (writes == 1) {
		t.Fatalf("status=%s writes=%d", d.Status, s.writes)
	}
	if len(r.Totals()) != 19 || !slices.Contains(r.Totals(), want) {
		t.Fatal("wrong totals")
	}
	return r
}

func render(t *testing.T, r *Report) string {
	t.Helper()
	var b strings.Builder
	if err := r.Write(&b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestBackfill(t *testing.T) {
	t.Run("DryRunWritesNothing", func(t *testing.T) {
		s := fixture()
		s.opts.Apply = false
		r := s.check(t, "", false)
		out := render(t, r)
		if s.checks != 1 || !strings.Contains(out, "mode=dry-run current evidence only, no historical proof") || !strings.Contains(out, `planned provider=github host="github.com" forge_repo_id=101`) || strings.Contains(out, " repository_id=") || strings.Count(out, " resolved=") != 19 {
			t.Fatal("wrong preview")
		}
	})
	t.Run("KnownUUID", func(t *testing.T) {
		s := fixture()
		s.opts.Apply = false
		s.prior(nil, "Acme/Old")
		if !strings.Contains(render(t, s.check(t, "", false)), " repository_id="+localID.String()) {
			t.Fatal("lost UUID")
		}
	})
	t.Run("EmptyRetry", func(t *testing.T) {
		s := fixture()
		s.before.Rows = nil
		if len(s.run(t, false).Rows) != 0 || s.writes != 0 {
			t.Fatal("empty write")
		}
	})
	for name, err := range map[string]error{"PreflightRefusalAborts": errVisibility, "InventoryError": errors.New("secret")} {
		t.Run(name, func(t *testing.T) {
			s := fixture()
			s.snapshotErr = err
			r, got := runBackfill(t.Context(), s, s.opts, s.collect)
			if r != nil || got == nil || strings.Contains(got.Error(), "secret") || s.fetches+s.writes != 0 {
				t.Fatal("unsafe inventory")
			}
			if err == errVisibility && !errors.Is(got, errVisibility) {
				t.Fatal("lost role remedy")
			}
		})
	}
	t.Run("ExcludedNoRepoText", func(t *testing.T) {
		s := fixture()
		s.before.Rows[0].Repo = nil
		r := s.check(t, "no repository text", false)
		if !strings.Contains(render(t, r), `unresolved reason="no repository text"`) {
			t.Fatal("missing exclusion")
		}
	})
	t.Run("EmptyCrew", func(t *testing.T) {
		s := fixture()
		o := &s.before.Rows[0]
		o.Key = rowKey{Table: "crew_messages", Sequence: 42}
		o.IssueRef = "other"
		o.Repo = new("")
		if !strings.Contains(render(t, s.check(t, "no repository text", false)), "key=[42]") {
			t.Fatal("lost typed key")
		}
	})
	for _, tc := range []struct {
		name, reason string
		change       func(*observation)
	}{
		{"ContradictoryHints", "gitlab_ci with GitHub installation", func(o *observation) { o.RunnerKind = "gitlab_ci"; o.Ref = new("7") }},
		{"UnsupportedFamily", "unsupported provider", func(o *observation) { o.Key.Table = "repo_acl_entries"; o.Provider = "other" }},
		{"NoncanonicalRef", "noncanonical installation ref", func(o *observation) { o.Ref = new("07") }},
		{"InvalidName", "invalid repository name", func(o *observation) { o.Repo = new("acme/..") }},
		{"MixedAnchor", "mixed crew anchors", func(o *observation) { o.Key.Table = "crew_messages"; o.IssueRef = "issue" }},
		{"MissingProvider", "missing provider", func(o *observation) { o.RunnerKind = "gitlab_ci" }},
		{"PartitionMismatch", "no matching registration", func(o *observation) { o.AccountID = &tenantB }},
		{"RowPredatesRepository", "row predates repository", func(o *observation) { o.At = birth.Add(-time.Second) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixture()
			tc.change(&s.before.Rows[0])
			s.check(t, tc.reason, false)
		})
	}
	t.Run("PrecedenceWithNoForgeConfigured", func(t *testing.T) {
		s := fixture()
		s.opts = Options{}
		s.before.Rows[0].Ref = new("07")
		s.before.Rows = append(s.before.Rows, legacy(2), legacy(3))
		s.before.Rows[2].Repo = nil
		r := s.run(t, false)
		if !r.InventoryOnly || s.fetches != 0 || r.Rows[0].Reason != "noncanonical installation ref" || r.Rows[1].Reason != "no forge configured" || r.Rows[2].Reason != "no repository text" {
			t.Fatal("wrong precedence")
		}
	})
	t.Run("UnconfiguredApply", func(t *testing.T) {
		s := fixture()
		s.opts.Sources = SourceConfig{}
		s.check(t, "no forge configured", true)
	})
	t.Run("InvalidConfig", func(t *testing.T) {
		s := fixture()
		s.opts.InvalidConfig = true
		s.check(t, "configuration or registration check failed", true)
		if s.fetches != 0 {
			t.Fatal("fetched")
		}
	})
	t.Run("UnsafeBase", func(t *testing.T) {
		s := fixture()
		s.opts.Sources = SourceConfig{GitHubAPIBase: "http://unsafe.example"}
		s.check(t, "unsafe repository API base", true)
	})
	t.Run("RegistrationDrift", func(t *testing.T) {
		s := fixture()
		s.opts.Apply = false
		s.checkErr = errRegistrations
		s.check(t, "registration changed, repeat inventory with writers quiescent", true)
		if s.checks != 1 {
			t.Fatal("no recheck")
		}
	})
	t.Run("CheckFailed", func(t *testing.T) {
		s := fixture()
		s.checkErr = errors.New("secret")
		s.check(t, "configuration or registration check failed", true)
	})
	testEvidence(t)
	testOwnership(t)
	testParents(t)
	testOutcomes(t)
	testEdges(t)
}

func testEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		fact         sourceFact
	}{
		{"NoMatch", "not found or invisible", sourceFact{Reason: "not found or invisible"}},
		{"VisibleOnlyNotBound", "visible only", sourceFact{Identity: forgeID, Reason: "visible only"}},
		{"InstallationDiffers", "different installation", sourceFact{Identity: forgeID, Reason: "different installation"}},
		{"UnnamedInstallationNotAdopted", "unknown installation", sourceFact{Reason: "unknown installation"}},
		{"Membership404", "unproven installation", sourceFact{Identity: forgeID, Reason: "unproven installation"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixture()
			s.scopes[0].ByName[observedName] = tc.fact
			s.check(t, tc.reason, false)
		})
	}
	t.Run("DiscoveryOnly", func(t *testing.T) {
		s := fixture()
		s.scopes[0].Scope = forge.FromRef("")
		s.check(t, "unproven installation", false)
	})
	for _, tc := range []struct {
		name, reason string
		change       func(*scopeEvidence, *sourceFact)
	}{
		{"Ambiguous", "ambiguous repository", func(_ *scopeEvidence, f *sourceFact) { f.Identity.ForgeRepoID = "202" }},
		{"OtherHost", "ambiguous repository", func(sc *scopeEvidence, f *sourceFact) { sc.Host = "other"; f.Identity.Host = "other" }},
		{"UnknownProviderAcrossProviders", "ambiguous repository", func(sc *scopeEvidence, f *sourceFact) {
			sc.Provider = "gitlab"
			sc.Scope = forge.FromRef("gitlab:101")
			f.Identity.Provider = "gitlab"
		}},
		{"RenamedDuringRun", "inconsistent repository identity", func(_ *scopeEvidence, f *sourceFact) { f.DisplayName = "Acme/NEW" }},
		{"CreationConflict", "inconsistent repository identity", func(_ *scopeEvidence, f *sourceFact) { f.CreatedAt = birth.Add(-time.Hour) }},
		{"OwnershipSpansAccountsLocal", "conflicting owners", func(sc *scopeEvidence, _ *sourceFact) { sc.AccountID = &tenantB }},
		{"IncompleteScope", "github[8] listing truncated", func(sc *scopeEvidence, _ *sourceFact) { sc.Failure = "listing truncated" }},
		{"ListingElsewhereDoesNotSettle", "github[8] timeout", func(_ *scopeEvidence, f *sourceFact) { f.Failure = "timeout" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixture()
			s.before.Rows[0].Key.Table = "campaigns"
			s.register(&tenantA)
			s.before.Rows[0].AccountID = nil
			s.scopes[0].Listed = map[string]sourceFact{"acme/new": s.scopes[0].ByName[observedName]}
			sc := routeFact("8", &tenantA, forgeID)
			f := sc.ByName[observedName]
			tc.change(&sc, &f)
			sc.ByName[observedName] = f
			s.scopes = append(s.scopes, sc)
			failed := sc.Failure != "" || f.Failure != ""
			r := s.check(t, tc.reason, failed)
			if failed && !slices.Equal(r.Failures, []string{tc.reason}) {
				t.Fatal("lost failure")
			}
		})
	}
	t.Run("OwnershipSpansAccounts", func(t *testing.T) {
		s := fixture()
		s.register(&tenantA)
		s.before.Installations = append(s.before.Installations, db.InstallationsRow{Provider: "github", InstallationRef: "8", AccountID: tenantB})
		// Only A is eligible for this row. B's list still disproves sole ownership.
		other := routeFact("8", &tenantB, forgeID)
		other.Listed = map[string]sourceFact{"acme/new": other.ByName[observedName]}
		other.ByName = nil
		s.scopes = append(s.scopes, other)
		s.check(t, "conflicting owners", false)
	})
	t.Run("MissingLookup", func(t *testing.T) {
		s := fixture()
		s.scopes[0].ByName = nil
		s.check(t, "github[7] incomplete lookup", true)
	})
	t.Run("IndependentCommit", func(t *testing.T) {
		s := fixture()
		s.before.Rows = append(s.before.Rows, legacy(2))
		s.before.Rows[0].Ref = new("7")
		sc := routeFact("8", nil, forgeID)
		sc.Failure = "timeout"
		s.scopes = append(s.scopes, sc)
		r := s.run(t, true)
		if !r.Committed || len(s.batch) != 1 || s.batch[0].Key != legacy(1).Key || r.Rows[1].Reason != "github[8] timeout" || len(r.Failures) != 1 {
			t.Fatal("wrong independent batch")
		}
	})
	t.Run("ErrorDespiteExclusion", func(t *testing.T) {
		s := fixture()
		s.before.Rows[0].Repo = nil
		s.scopes[0].Failure = "timeout"
		if !slices.Equal(s.check(t, "no repository text", true).Failures, []string{"github[7] timeout"}) {
			t.Fatal("masked failure")
		}
	})
	t.Run("Times", func(t *testing.T) {
		s := fixture()
		s.before.Rows = append(s.before.Rows, legacy(2), legacy(3))
		s.before.Rows[0].At = birth.Add(-time.Second)
		s.before.Rows[2].At = birth.Add(time.Second)
		r := s.run(t, false)
		if len(s.batch) != 2 || s.batch[0].Key != legacy(2).Key || s.batch[1].Key != legacy(3).Key || r.Rows[0].Reason != "row predates repository" {
			t.Fatal("wrong creation boundary")
		}
	})
	t.Run("MutableTimeOnly", func(t *testing.T) {
		s := fixture()
		s.before.Rows[0].Key.Table = "user_report_cursors"
		s.before.Rows[0].At = birth.Add(time.Minute)
		s.check(t, "", false)
	})
}

func testOwnership(t *testing.T) {
	t.Run("NullAccountBindsWithInstallationProof", func(t *testing.T) {
		s := fixture()
		s.register(&tenantA)
		s.before.Rows[0].AccountID = nil
		s.scopes = append(s.scopes, routeFact("8", nil, forgeID))
		s.scopes[1].ByName[observedName] = sourceFact{Reason: "not found or invisible"}
		s.check(t, "", false)
		want := bindingProof{Identity: forgeID, DisplayName: "Acme/New", Scope: forge.FromRef("7"), Endpoint: "https://github.com/api/v3", AccountID: &tenantA}
		if !reflect.DeepEqual(s.batch[0].Proof, &want) || s.before.Rows[0].AccountID != nil {
			t.Fatal("proof changed")
		}
	})
	t.Run("NonNullWithoutOwner", func(t *testing.T) {
		s := fixture()
		s.register(&tenantA)
		s.before.Installations = nil
		s.check(t, "unproven registered owner", false)
	})
	t.Run("OtherRegistration", func(t *testing.T) {
		s := fixture()
		s.register(&tenantA)
		s.before.Installations[0].AccountID = tenantB
		s.check(t, "unproven registered owner", false)
	})
	for _, tc := range []struct {
		name  string
		owner *uuid.UUID
	}{
		{"TenantVsLocal", nil}, {"TenantVsOther", &tenantA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixture()
			if tc.owner != nil {
				s.register(tc.owner)
			}
			p := bindingProof{Identity: forgeID, Scope: forge.FromRef("7"), DisplayName: "Acme/New", AccountID: tc.owner}
			if got := newResolver(s.before, nil).owner(rowHints{AccountID: &tenantB}, observedName, &p); got != "account mismatch" {
				t.Fatalf("owner=%q", got)
			}
		})
	}
	for _, tc := range []struct {
		name                   string
		row, proof, old        *uuid.UUID
		prior, current, reason string
		enrich, move           bool
	}{
		{"RecordedOwnerDiffers", &tenantB, &tenantB, &tenantA, "Acme/Old", "Acme/New", "recorded owner differs", false, false},
		{"OwnerWouldClear", nil, nil, &tenantA, "Acme/Old", "Acme/New", "recorded owner differs", false, false},
		{"NullOwnerProven", &tenantA, &tenantA, nil, "Acme/Old", "Acme/New", "", true, false},
		{"PriorOwnerUnknown", &tenantA, &tenantA, nil, "Acme/Old", "New/Repo", "unproven namespace move", false, false},
		{"OwnerNamespaceMoved", nil, &tenantA, &tenantA, "Acme/Old", "New/Repo", "unproven namespace move", false, false},
		{"SameAccountMove", &tenantA, &tenantA, &tenantA, "Acme/Old", "New/Repo", "", false, true},
		{"LocalMove", nil, nil, nil, "Acme/Old", "New/Repo", "", false, true},
		{"CrossAccountMove", &tenantB, &tenantB, &tenantA, "Acme/Old", "New/Repo", "recorded owner differs", false, false},
		{"PreviousNamespace", &tenantA, &tenantA, nil, "Other/Name", "Acme/New", "unproven namespace move", false, false},
		{"AliasNamespace", nil, &tenantA, &tenantA, "New/Repo", "New/Repo", "unproven namespace move", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixture()
			if tc.proof != nil {
				s.register(tc.proof)
			}
			s.before.Rows[0].AccountID = tc.row
			s.prior(tc.old, tc.prior)
			f := s.scopes[0].ByName[observedName]
			f.DisplayName = tc.current
			s.scopes[0].ByName[observedName] = f
			s.check(t, tc.reason, false)
			if tc.reason == "" {
				p := s.batch[0].Proof
				if p.SameAccountMove != tc.move || p.Enrich != tc.enrich || !sameUUID(p.AccountID, tc.proof) {
					t.Fatal("wrong owner flags")
				}
			}
		})
	}
	for _, tc := range []struct {
		table string
		prior bool
	}{
		{"repo_acl_entries", false}, {"alert_incidents", false}, {"campaigns", false}, {"runs", false},
		{"repo_acl_entries", true}, {"alert_incidents", true},
	} {
		t.Run(fmt.Sprintf("UnattestedMove/%s/prior=%t", tc.table, tc.prior), func(t *testing.T) {
			s := fixture()
			s.before.Rows[0].Key.Table = tc.table
			if tc.table == "repo_acl_entries" {
				s.before.Rows[0].Provider = "github"
			}
			if tc.prior {
				s.prior(nil, "Acme/Old")
			}
			f := s.scopes[0].ByName[observedName]
			f.DisplayName = "Other/New"
			s.scopes[0].ByName[observedName] = f
			s.check(t, "unproven namespace move", false)
		})
	}
	t.Run("UnprovenMove", func(t *testing.T) {
		s := fixture()
		s.prior(nil, "Acme/Old")
		s.scopes[0].ByName[observedName] = sourceFact{Identity: forgeID, DisplayName: "Other/New", CreatedAt: birth, Reason: "unproven installation"}
		s.check(t, "unproven installation", false)
	})
	t.Run("LiveNamespace", func(t *testing.T) {
		s := fixture()
		s.register(&tenantA)
		s.prior(nil, "Acme/Old")
		s.claim(localID, "other/name", false)
		s.check(t, "unproven namespace move", false)
	})
	for _, tc := range []struct {
		name, fold string
		closed     bool
	}{
		{"NameHistorySpansRepositories", observedName, true},
		{"ConflictingLiveName", "acme/new", false},
		{"OldDisplay", "acme/prior", true},
		{"OldLive", "acme/live", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixture()
			s.prior(nil, "Acme/Prior")
			s.claim(tenantB, tc.fold, tc.closed)
			s.claim(localID, "acme/live", false)
			s.check(t, "repository name reused", false)
		})
	}
	t.Run("OldLiveReclaimed", func(t *testing.T) {
		s := fixture()
		s.prior(nil, "Acme/Prior")
		s.claim(localID, "acme/live", false)
		id := forgeID
		id.ForgeRepoID = "303"
		s.scopes[0].Listed = map[string]sourceFact{"acme/live": {Identity: id, DisplayName: "Acme/Live", CreatedAt: birth, Proven: true}}
		s.check(t, "repository name reused", false)
	})
	t.Run("OtherHistoryRoute", func(t *testing.T) {
		s := fixture()
		s.claim(tenantB, observedName, true)
		s.before.Claims[0].ForgeHost = "other.example"
		s.check(t, "", false)
	})
}

func testParents(t *testing.T) {
	child := func(p *rowFacts) observation {
		o := legacy(2)
		o.Key = rowKey{Table: "decision_index", Sequence: 17}
		o.RunID = &p.Key.ID
		o.Parent = p
		return o
	}
	t.Run("ParentUnresolvedChildNull", func(t *testing.T) {
		s := fixture()
		p := legacy(1)
		p.At = birth.Add(-time.Hour)
		s.before.Rows = []observation{child(&p.rowFacts), p}
		r := s.run(t, false)
		if s.writes != 0 || r.Rows[0].Reason != "row predates repository" || r.Rows[1].Reason != "unresolved parent" {
			t.Fatal("child escaped")
		}
	})
	t.Run("ParentFirst", func(t *testing.T) {
		s := fixture()
		p := legacy(1)
		c := child(&p.rowFacts)
		s.before.Rows = []observation{c, p}
		s.run(t, false)
		if len(s.batch) != 2 || s.batch[0].Key != p.Key || s.batch[1].Key != c.Key {
			t.Fatal("wrong parent order")
		}
	})
	t.Run("ParentAlreadyBound", func(t *testing.T) {
		s := fixture()
		p := legacy(1)
		p.RepositoryID = &localID
		s.prior(nil, "Acme/Old")
		s.before.Rows[0] = child(&p.rowFacts)
		s.check(t, "", false)
	})
	t.Run("ChildContradictsParent", func(t *testing.T) {
		s := fixture()
		p := legacy(1)
		p.RepositoryID = &tenantB
		s.prior(nil, "Acme/Old")
		s.before.Rows[0] = child(&p.rowFacts)
		s.check(t, "different parent binding", false)
	})
	t.Run("DifferentProposedParent", func(t *testing.T) {
		s := fixture()
		p := legacy(1)
		_, reason := newResolver(s.before, s.scopes).decide(child(&p.rowFacts), map[rowKey]identityKey{p.Key: {"github", "other", "101"}}, "")
		if reason != "different parent binding" {
			t.Fatalf("parent=%q", reason)
		}
	})
	t.Run("FilingSessionResolvesWithoutDraft", func(t *testing.T) {
		s := fixture()
		o := &s.before.Rows[0]
		o.Key.Table = "refinement_filing_sessions"
		o.Parent = &rowFacts{Key: rowKey{Table: "refinement_drafts", ID: o.Key.ID}}
		s.check(t, "", false)
	})
	t.Run("AlertCollisionPairTargetedIndependently", func(t *testing.T) {
		s := fixture()
		a, b := legacy(1), legacy(2)
		a.Key = rowKey{Table: "alert_incidents", Incident: [3]string{"s", observedName, "acme/old/x"}}
		b.Key = rowKey{Table: "alert_incidents", Incident: [3]string{"s/acme/old", observedName, "x"}}
		a.Repo, b.Repo = &a.Key.Incident[1], &b.Key.Incident[1]
		b.At = birth.Add(-time.Second)
		s.before.Rows = []observation{b, a}
		r := s.run(t, false)
		out := render(t, r)
		if len(s.batch) != 1 || s.batch[0].Key != a.Key || !strings.Contains(out, `["s","acme/old","acme/old/x"] committed`) || !strings.Contains(out, `["s/acme/old","acme/old","x"] unresolved`) || !slices.Contains(r.Totals(), TableTotal{Table: "alert_incidents", Resolved: 1, Unresolved: 1}) {
			t.Fatal("tuple collision")
		}
	})
}

type badOutput struct{}

func (badOutput) Write([]byte) (int, error) { return 0, errors.New("closed") }

func testOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		reason string
	}{
		{"ChangedSinceRead", errRowChanged, "changed since read"},
		{"HistoryChanged", errHistory, "changed since read"},
		{"ApplyDrift", errRegistrations, "changed since read"},
		{"Conflict", errConflict, "binding conflict"},
		{"Proof", errProof, "binding conflict"},
		{"Locked", &pgconn.PgError{Code: "55P03"}, "locked"},
		{"Rollback", errors.New("secret"), "batch rolled back"},
		{"WriteSkips", nil, "write skipped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixture()
			s.before.Rows = append(s.before.Rows, legacy(2), legacy(3))
			s.before.Rows[2].Repo = nil
			s.result = &applyResult{Failed: legacy(2).Key, Remaining: s.before.Rows}
			s.writeErr = tc.err
			r := s.run(t, true)
			first := "batch rolled back"
			if tc.err == nil {
				first = "write skipped"
			}
			if len(r.Rows) != 3 || r.Rows[0].Reason != first || r.Rows[1].Reason != tc.reason || r.Rows[2].Reason != "no repository text" || r.Rows[1].Identity != (identityKey{}) || r.Totals()[0] != (TableTotal{Table: "runs", Unresolved: 3, Excluded: 1}) {
				t.Fatalf("failure=%s", r.Rows[1].Reason)
			}
		})
	}
	t.Run("UnknownCommit", func(t *testing.T) {
		s := fixture()
		s.writeErr = errors.Join(errCommitUnknown, errors.New("secret"))
		s.result = &applyResult{Bound: map[rowKey]rowBinding{legacy(1).Key: {RepositoryID: localID}}}
		s.later = map[rowKey]string{legacy(1).Key: "bound"}
		r := s.run(t, true)
		if !r.CommitUnknown || r.Committed || r.Rows[0].Reason != "commit unknown" || r.Rows[0].Readback != "bound" || r.Totals()[0].Resolved != 0 || s.reads != 1 || s.writes != 1 {
			t.Fatal("guessed outcome")
		}
	})
	t.Run("Reconcile", func(t *testing.T) {
		s := fixture()
		for i := byte(2); i <= 4; i++ {
			o := legacy(i)
			o.Repo = nil
			s.before.Rows = append(s.before.Rows, o)
		}
		s.result = &applyResult{Bound: map[rowKey]rowBinding{legacy(1).Key: {RepositoryID: localID}}, Remaining: []observation{legacy(6), legacy(4), legacy(5)}}
		s.later = map[rowKey]string{legacy(2).Key: "vanished", legacy(3).Key: "bound"}
		r := s.run(t, false)
		if len(r.Rows) != 6 || r.Totals()[0] != (TableTotal{Table: "runs", Resolved: 1, Unresolved: 3, Excluded: 1, Absent: 2}) {
			t.Fatal("wrong final set")
		}
		for i, d := range r.Rows {
			if d.Key != legacy(byte(i+1)).Key || (i >= 4 && d.Reason != "unobserved") {
				t.Fatal("lost late key")
			}
		}
		out := render(t, r)
		if !strings.Contains(out, `later_readback="vanished"`) || !strings.Contains(out, `later_readback="externally bound"`) || !strings.Contains(out, "mode=apply") {
			t.Fatal("missing readback")
		}
	})
	t.Run("ReadbackFailure", func(t *testing.T) {
		s := fixture()
		s.result = &applyResult{ReadbackErr: errors.New("secret")}
		s.writeErr = errConflict
		r := s.run(t, true)
		if !r.ReadbackFailed || r.Totals() != nil || s.reads != 0 || !strings.Contains(render(t, r), "final inventory unavailable") || r.Rows[0].Reason != "binding conflict" {
			t.Fatal("false totals")
		}
	})
	t.Run("MissingReadFailed", func(t *testing.T) {
		s := fixture()
		s.result = &applyResult{}
		s.writeErr = errConflict
		s.readErr = errors.New("secret")
		s.later = map[rowKey]string{legacy(1).Key: ""}
		if !s.run(t, true).ReadbackFailed {
			t.Fatal("lost read error")
		}
	})
	t.Run("ReportingFailure", func(t *testing.T) {
		s := fixture()
		r := s.run(t, false)
		if err := r.Write(badOutput{}); err == nil || !r.Committed || s.writes != 1 {
			t.Fatal("report failure lost")
		}
	})
}

func TestBackfill_OrderIndependent(t *testing.T) {
	var reference string
	for mask := 0; mask < 16; mask++ {
		t.Run(fmt.Sprint(mask), func(t *testing.T) {
			s := fixture()
			s.before.Rows = append(s.before.Rows, legacy(2), legacy(3))
			s.before.Rows[1].Repo = new("Acme/Second")
			s.before.Rows[2].Repo = new("Acme/Third")
			s.scopes = append(s.scopes, routeFact("8", nil, forgeID))
			names := []string{observedName, "acme/second", "acme/third"}
			for i := range s.scopes {
				sc := &s.scopes[i]
				sc.ByName = make(map[string]sourceFact)
				sc.Listed = make(map[string]sourceFact)
				for pass := 0; pass < 2; pass++ {
					if mask&(1<<pass) != 0 {
						slices.Reverse(names)
					}
					for _, name := range names {
						id := forgeID
						display := "Acme/New"
						if name == "acme/second" {
							id.ForgeRepoID = "202"
						}
						if name == "acme/third" {
							id.ForgeRepoID = "303"
							display = "Acme/Third"
						}
						f := sourceFact{Identity: id, DisplayName: display, Proven: true, CreatedAt: birth}
						if pass == 0 {
							if name != "acme/second" {
								sc.Listed[foldName(display)] = f
							}
						} else {
							sc.ByName[name] = f
						}
					}
				}
			}
			if mask&4 != 0 {
				slices.Reverse(s.scopes)
			}
			if mask&8 != 0 {
				slices.Reverse(s.before.Rows)
			}
			r := s.run(t, false)
			if len(s.batch) != 1 || s.batch[0].Key != legacy(3).Key || s.batch[0].Proof.Scope.Ref() != "7" || r.Rows[0].Reason != "ambiguous repository" || r.Rows[1].Reason != "ambiguous repository" {
				t.Fatal("unstable canonical decision")
			}
			out := render(t, r)
			if mask == 0 {
				reference = out
			}
			if out != reference {
				t.Fatal("unstable output")
			}
		})
	}
}

type readTx struct {
	pgx.Tx
	allowed bool
	roleErr error
	reads   int
	query   string
	args    []any
	id      *uuid.UUID
	err     error
}

func (r *readTx) QueryRow(_ context.Context, q string, args ...any) pgx.Row {
	r.query, r.args = q, args
	return r
}
func (r *readTx) Scan(out ...any) error {
	if dest, ok := out[0].(*bool); ok {
		*dest = r.allowed
		return r.roleErr
	}
	r.reads++
	*(out[0].(**uuid.UUID)) = r.id
	return r.err
}

func TestBackfill_ReadKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   *uuid.UUID
		err  error
		want string
	}{
		{"vanished", nil, pgx.ErrNoRows, "vanished"},
		{"bound", &localID, nil, "bound"},
		{"null", nil, nil, "NULL again"},
		{"fault", nil, errors.New("secret"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &readTx{id: tc.id, err: tc.err}
			key := rowKey{Table: "alert_incidents", Incident: [3]string{"s\n", observedName, "x"}}
			got, err := readKey(t.Context(), tx, key)
			if got != tc.want || (err != nil) != (tc.name == "fault") {
				t.Fatalf("read=%q", got)
			}
			if !reflect.DeepEqual(tx.args, []any{"s\n", observedName, "x"}) || tx.query != `SELECT repository_id FROM "alert_incidents" WHERE "source_id" COLLATE "C" = $1 AND "repo" COLLATE "C" = $2 AND "fingerprint" COLLATE "C" = $3` {
				t.Fatal("wrong read key")
			}
		})
	}
}

type shortOutput struct{}

func (shortOutput) Write(b []byte) (int, error) { return len(b) - 1, nil }

func testEdges(t *testing.T) {
	t.Run("ShortWrite", func(t *testing.T) {
		if err := fixture().run(t, false).Write(shortOutput{}); err != io.ErrShortWrite {
			t.Fatal("short output accepted")
		}
	})
	t.Run("ContradictoryResult", func(t *testing.T) {
		s := fixture()
		s.result = &applyResult{Remaining: s.before.Rows, Bound: map[rowKey]rowBinding{legacy(1).Key: {RepositoryID: localID}}}
		r := s.run(t, true)
		if r.Rows[0].Reason != "write skipped" {
			t.Fatal("false commitment")
		}
	})
	t.Run("MissingResult", func(t *testing.T) {
		s := fixture()
		s.result = &applyResult{}
		s.later = map[rowKey]string{legacy(1).Key: "vanished"}
		r := s.run(t, true)
		if r.Rows[0].Reason != "write skipped" || r.Rows[0].Readback != "vanished" {
			t.Fatal("missing result")
		}
	})
	t.Run("FailedScope", func(t *testing.T) {
		s := fixture()
		s.before.Rows[0].Ref = new("7")
		sc := routeFact("8", &tenantA, forgeID)
		sc.Failure = "malformed response"
		s.scopes = append(s.scopes, sc)
		s.check(t, "", true)
	})
	t.Run("FailedName", func(t *testing.T) {
		s := fixture()
		s.scopes[0].ByName["acme/other"] = sourceFact{Identity: forgeID, DisplayName: "Acme/Other", Failure: "timeout"}
		s.check(t, "", true)
	})
	t.Run("MissingParent", func(t *testing.T) {
		s := fixture()
		s.before.Rows[0].Key.Table = "decision_index"
		s.check(t, "missing parent", false)
	})
	t.Run("InvalidBeforeParent", func(t *testing.T) {
		s := fixture()
		o := &s.before.Rows[0]
		o.Key.Table = "decision_index"
		o.Repo = new("../repo")
		s.check(t, "invalid repository name", false)
	})
	t.Run("PreviousAliasConflict", func(t *testing.T) {
		s := fixture()
		s.prior(nil, "Acme/Prior")
		id := forgeID
		id.ForgeRepoID = "202"
		s.scopes[0].Listed = map[string]sourceFact{"acme/prior": {Identity: id, DisplayName: "Acme/Prior", CreatedAt: birth}}
		s.scopes[0].ByName["acme/prior"] = s.scopes[0].ByName[observedName]
		s.check(t, "repository name reused", false)
	})
	t.Run("ObservedConflict", func(t *testing.T) {
		s := fixture()
		id := forgeID
		id.ForgeRepoID = "202"
		s.scopes[0].Listed = map[string]sourceFact{observedName: {Identity: id, DisplayName: "Acme/Old", CreatedAt: birth}}
		s.check(t, "ambiguous repository", false)
	})
	t.Run("NotAnOwner", func(t *testing.T) {
		s := fixture()
		sc := routeFact("8", &tenantA, forgeID)
		f := sc.ByName[observedName]
		f.Proven = false
		f.Reason = "different installation"
		sc.ByName[observedName] = f
		s.scopes = append(s.scopes, sc)
		s.check(t, "", false)
	})
	t.Run("ScopeTie", func(t *testing.T) {
		s := fixture()
		s.scopes[0].Failure = "timeout"
		other := routeFact("6", nil, forgeID)
		other.Failure = "authorization denied"
		s.scopes = append(s.scopes, other)
		r := s.check(t, "github[6] authorization denied", true)
		if !slices.Equal(r.Failures, []string{"github[6] authorization denied", "github[7] timeout"}) {
			t.Fatal("wrong failure ordering")
		}
	})
	t.Run("Nested", func(t *testing.T) {
		s := fixture()
		s.register(&tenantA)
		o := &s.before.Rows[0]
		o.Key.Table = "campaigns"
		o.Repo = new("acme/team/repo")
		s.before.Installations = append(s.before.Installations, db.InstallationsRow{Provider: "gitlab", InstallationRef: "gitlab:101", AccountID: tenantA})
		id := identityKey{"gitlab", "lab.example", "101"}
		sc := routeFact("gitlab:101", &tenantA, id)
		sc.ByName = map[string]sourceFact{*o.Repo: {Identity: id, DisplayName: "Acme/Team/Repo", CreatedAt: birth, Proven: true}}
		s.scopes = append(s.scopes, sc)
		if s.check(t, "", false).Rows[0].Identity != id {
			t.Fatal("wrong provider")
		}
	})
	t.Run("SanitizedKey", func(t *testing.T) {
		s := fixture()
		s.before.Rows[0].Key = rowKey{Table: "alert_incidents", Incident: [3]string{"s\n", observedName, "x\u009b"}}
		if !strings.Contains(render(t, s.run(t, false)), `["s\n","acme/old","x\u009b"]`) {
			t.Fatal("raw control")
		}
	})
	t.Run("ApplyRemedy", func(t *testing.T) {
		s := fixture()
		s.result = &applyResult{Remaining: s.before.Rows}
		s.writeErr = errHistory
		_, err := runBackfill(t.Context(), s, s.opts, s.collect)
		if err == nil || !strings.Contains(err.Error(), "repeat inventory in an offline window with writers quiescent") {
			t.Fatal("lost retry remedy")
		}
	})
}

func TestBackfill_ReadAbsent(t *testing.T) {
	fault := errors.New("fault")
	for _, tc := range []struct {
		name  string
		tx    readTx
		want  error
		reads int
	}{
		{"role", readTx{}, errVisibility, 0},
		{"roleError", readTx{allowed: true, roleErr: fault}, fault, 0},
		{"keyError", readTx{allowed: true, err: fault}, fault, 1},
		{"visible", readTx{allowed: true, id: &localID}, nil, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keys := []rowKey{legacy(1).Key, legacy(2).Key}
			state, err := readAbsent(t.Context(), &tc.tx, keys)
			if err != tc.want || tc.tx.reads != tc.reads || (tc.want == nil && (state[keys[0]] != "bound" || state[keys[1]] != "bound")) || tc.want != nil && state != nil {
				t.Fatalf("reads=%d", tc.tx.reads)
			}
		})
	}
}

func TestBackfill_MissNotEvidence(t *testing.T) {
	s := fixture()
	s.scopes[0].ByName[observedName] = sourceFact{Reason: "not found or invisible"}
	r := newResolver(s.before, s.scopes)
	if len(r.facts) != 0 || len(r.names) != 0 {
		t.Fatal("indexed miss")
	}
}

// UUID zero is a legal persisted primary key. A missing map entry must not
// match a real claim or a bound parent carrying that value.
func TestBackfill_ZeroUUID(t *testing.T) {
	t.Run("claim", func(t *testing.T) {
		s := fixture()
		s.claim(uuid.Nil, observedName, true)
		s.check(t, "repository name reused", false)
	})
	t.Run("parent", func(t *testing.T) {
		s := fixture()
		p := legacy(2)
		p.RepositoryID = new(uuid.Nil)
		o := &s.before.Rows[0]
		o.Key = rowKey{Table: "decision_index", Sequence: 3}
		o.RunID = &p.Key.ID
		o.Parent = &p.rowFacts
		s.check(t, "different parent binding", false)
	})
	t.Run("unrelated", func(t *testing.T) {
		s := fixture()
		s.register(&tenantA)
		s.before.Rows[0].AccountID = nil
		s.claim(uuid.Nil, "other/live", false)
		s.check(t, "", false)
	})
}

func TestBackfill_ReadbackError(t *testing.T) {
	s := fixture()
	other := legacy(2)
	other.Repo = nil
	s.before.Rows = append(s.before.Rows, other)
	s.result = &applyResult{Bound: map[rowKey]rowBinding{legacy(1).Key: {RepositoryID: localID}}}
	s.later = map[rowKey]string{other.Key: ""}
	s.readErr = errors.New("secret")
	r := s.run(t, true)
	if !r.Committed || !r.ReadbackFailed || r.Totals() != nil {
		t.Fatal("lost commit or partial counts")
	}
}
