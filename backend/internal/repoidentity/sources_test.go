package repoidentity

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	db "github.com/kuhlman-labs/fishhawk/backend/internal/repoidentity/db"
)

const (
	listed202 = `{"total_count":1,"repositories":[` + repo202 + `]}`
	pathNew   = "/repos/acme/new"
	appNew    = "/repos/Acme/New/installation"
	by202     = "/repositories/202"
	labID     = "/api/v4/projects/9"
	labPath   = "/api/v4/projects/acme%2Fsub%2Fnew"
)

func mintReply(host, ref string) sourceReply {
	return sourceReply{target: host + "/app/installations/" + ref + "/access_tokens", status: 201}
}

type sourceTransport func(*http.Request) (*http.Response, error)

func (s sourceTransport) RoundTrip(r *http.Request) (*http.Response, error) { return s(r) }

func TestSources_SnapshotRoutingIgnoresLiveRow(t *testing.T)   { testSourceChange(t, false) }
func TestSources_ChangedDuringFetchDropsEvidence(t *testing.T) { testSourceChange(t, true) }

func testSourceChange(t *testing.T, drift bool) {
	const root = "gh.example:8443/api/v3"
	base, other := "https://"+root+"/", "https://decoy.example"
	reg := sourceInstall("7", &base)
	reg.OauthBaseUrl = &other
	snap := inventory{Rows: []observation{sourceRow("acme/new", "7")}}
	snap.Installations = []db.InstallationsRow{reg}
	live := registrations{Installations: []db.InstallationsRow{reg}}
	f := fakeSources(t, mintReply(root, "7"), reply(root+list1, noRepos), reply(root+pathNew, repo202), reply(root+appNew, `{"id":7}`), reply(root+by202, repo202))
	tr := f.Transport
	changed, checked := false, false
	f.Transport = sourceTransport(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "installation/repositories") {
			changed = true
			live.Installations[0].ForgeBaseUrl = &other
			if !drift {
				// Change the original input buffer itself to catch a
				// resolver that retained a pointer instead of its value.
				base = other
			}
		}
		return tr.RoundTrip(r)
	})
	out, err := collectSources(t.Context(), f.SourceConfig, snap, func(_ context.Context, before registrations) error {
		f.mu.Lock()
		checked = changed && len(f.log) == 5
		f.mu.Unlock()
		return before.compare(live)
	})
	if !checked {
		t.Fatal("missing post-fetch check")
	}
	if drift {
		if !errors.Is(err, errRegistrations) || out != nil {
			t.Fatalf("stale evidence escaped: %v", err)
		}
		return
	}
	if err != nil || len(out) != 2 || out[1].Endpoint != "https://"+root+"/" || out[1].Host != "gh.example:8443" || !out[1].ByName["acme/new"].Proven {
		t.Fatalf("frozen route lost: %v %+v", err, out)
	}
}

func TestSources_ListThenLookup(t *testing.T) {
	for _, name := range []string{
		"allListsFirst", "perScope", "dedup", "listed", "unlisted301", "direct", "localScope", "wrongInstallation",
		"nonpositiveAppID", "app404", "unknownInstallation", "staleName", "lookup404", "listing404", "mint404", "appError", "denied", "timeout",
		"truncated", "malformed", "oversized", "trailing", "missing", "duplicate", "negative", "id404",
		"mintDenied", "mint401", "mint307", "list302", "mintError", "pathError", "move404", "unsafeMove",
		"wrongCreation", "idMismatch", "caseDedup", "appDiscovery404", "localWindow", "transport", "canceled"} {
		t.Run(name, func(t *testing.T) {
			row := sourceRow("acme/new", "7")
			snap := inventory{Rows: []observation{row}}
			snap.Installations = []db.InstallationsRow{sourceInstall("7", nil)}
			steps := []sourceReply{mintReply(ghHost, "7"), reply(ghHost+list1, noRepos), reply(ghHost+pathNew, repo202), reply(ghHost+appNew, `{"id":7}`), reply(ghHost+by202, repo202)}
			key := "acme/new"
			var scopeFailure, reason, failure string
			var inject error
			switch name {
			case "allListsFirst", "perScope":
				snap.Rows[0].Ref = nil
				snap.Installations = append(snap.Installations, sourceInstall("8", nil))
				second := []sourceReply{mintReply(ghHost, "8"), reply(ghHost+list1, noRepos).forScope("8")}
				if name == "perScope" {
					steps[1].body = listed202
					steps = steps[:2]
				}
				steps = append(append(steps[:2:2], second...), steps[2:]...)
				steps = append(steps, statusReply(ghHost+pathNew, 404).forScope("8"))
			case "dedup", "caseDedup":
				snap.Rows = append(snap.Rows, sourceRow("acme/new", "7"))
				if name == "caseDedup" {
					snap.Rows = append(snap.Rows, sourceRow("Acme/New", "7"))
					steps[2].target = ghHost + "/repos/Acme/New"
				}
			case "listed":
				steps[1].body = listed202
				steps = steps[:2]
			case "unlisted301":
				key = "other/old"
				snap.Rows[0].Repo = &key
				steps[2] = sourceReply{target: ghHost + "/repos/other/old", location: "https://decoy.example/repositories/202", status: 301}
				steps = append(steps[:3:3], steps[4], steps[3], steps[4])
			case "localScope", "localWindow":
				snap.Installations = nil
				snap.Rows[0].Ref = nil
				snap.Rows[0].InstallationID = pgtype.Int8{Int64: 7, Valid: true}
				if name == "localWindow" {
					snap.Rows[0].Key.Table = "merge_windows"
				}
			case "wrongInstallation":
				steps[3].body = `{"id":8}`
				reason = "different installation"
				steps = steps[:4]
			case "nonpositiveAppID", "oversized", "trailing", "missing", "duplicate", "negative":
				steps[3].body = map[string]string{"nonpositiveAppID": `{"id":0}`, "negative": `{"id":-1}`, "trailing": `{"id":7} {}`, "duplicate": `{"id":7,"id":7}`, "missing": "{}"}[name]
				if name == "oversized" {
					steps[3].body = `{"id":7}` + strings.Repeat(" ", 8<<20)
				}
				steps = steps[:4]
				failure = "malformed response"
			case "app404", "appError":
				steps = steps[:4]
				if name == "app404" {
					steps[3] = statusReply(ghHost+appNew, 404)
					reason = "unproven installation"
				} else {
					steps[3] = statusReply(ghHost+appNew, 500)
					failure = "forge error"
				}
			case "unknownInstallation", "appDiscovery404":
				snap.Installations = nil
				snap.Rows[0].Ref = nil
				steps = []sourceReply{reply(ghHost+pathNew+"/installation", `{"id":98}`)}
				reason = "unknown installation"
				if name == "appDiscovery404" {
					steps[0].status = 404
					reason = "unproven installation"
				}
			case "staleName":
				steps[4].body = strings.Replace(repo202, "Acme", "ACME", 1)
				failure = "inconsistent repository identity"
			case "wrongCreation":
				steps[4].body = strings.Replace(repo202, "2020", "2021", 1)
				failure = "inconsistent repository identity"
			case "lookup404", "pathError", "denied", "malformed":
				steps = steps[:3]
				steps[2] = statusReply(ghHost+pathNew, map[string]int{"lookup404": 404, "denied": 403, "malformed": 200, "pathError": 503}[name])
				if name == "lookup404" {
					reason = "not found or invisible"
				}
				failure = map[string]string{"denied": "authorization denied", "malformed": "malformed response", "pathError": "forge error"}[name]
			case "listing404":
				steps = steps[:2]
				steps[1] = statusReply(ghHost+list1, 404)
				scopeFailure = "required resource missing"
			case "list302":
				steps = steps[:2]
				steps[1].location, steps[1].status = "https://decoy.example", 302
				scopeFailure = "unsafe installation route"
			case "mint404", "mintDenied", "mint401", "mint307", "mintError":
				steps = steps[:1]
				steps[0] = statusReply(ghHost+mint7, map[string]int{"mint404": 404, "mintDenied": 403, "mint401": 401, "mint307": 307, "mintError": 500}[name])
				scopeFailure = map[string]string{"mint404": "required resource missing", "mintDenied": "authorization denied", "mint401": "authorization denied", "mint307": "unsafe installation route", "mintError": "forge error"}[name]
			case "timeout", "transport", "canceled":
				steps = steps[:2]
				inject = map[string]error{"timeout": context.DeadlineExceeded, "canceled": context.Canceled, "transport": errors.New("secret upstream text")}[name]
				failure = map[string]string{"timeout": "timeout", "canceled": "canceled", "transport": "transport failure"}[name]
			case "truncated":
				steps = steps[:1]
				for n := 1; n <= 50; n++ {
					body := fmt.Sprintf(`{"total_count":51,"repositories":[{"id":%d,"full_name":"acme/repo%d","created_at":"2020-01-02T03:04:05Z"}]}`, n, n)
					steps = append(steps, sourceReply{target: ghHost + strings.TrimSuffix(list1, "1") + strconv.Itoa(n), body: body, link: fmt.Sprintf(`<https://decoy.example/?page=%d>; rel="next"`, n+1)})
				}
				scopeFailure = "listing truncated"
			case "id404":
				steps[4].status = 404
				failure = "required resource missing"
			case "idMismatch":
				steps[4].body = strings.Replace(repo202, "202", "303", 1)
				failure = "malformed response"
			case "unsafeMove", "move404":
				steps[2].status = 301
				steps[2].location = "/repositories/202"
				steps = steps[:3]
				if name == "unsafeMove" {
					steps[2].location = "https://user@decoy.example/repositories/202"
					failure = "unsafe installation route"
				} else {
					steps = append(steps, statusReply(ghHost+by202, 404))
					failure = "required resource missing"
				}
			}
			f := fakeSources(t, steps...)
			if inject != nil {
				tr := f.Transport
				f.Transport = sourceTransport(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == pathNew {
						return nil, inject
					}
					return tr.RoundTrip(r)
				})
			}
			got := f.collect(t, snap)
			if len(got) != max(1, len(snap.Installations)) {
				t.Fatalf("scope count=%d", len(got))
			}
			scope := got[0]
			if scope.Failure != scopeFailure || (scopeFailure != "" && len(scope.Listed)+len(scope.ByName) != 0) {
				t.Fatalf("scope failure=%q listed=%d names=%d", scope.Failure, len(scope.Listed), len(scope.ByName))
			}
			if scopeFailure != "" {
				return
			}
			fact, ok := scope.ByName[key]
			wantProof := failure == "" && reason == ""
			if !ok || fact.Proven != wantProof || fact.Reason != reason || fact.Failure != failure || len(scope.ByName) != 1 {
				t.Fatalf("proof=%t reason=%q failure=%q", fact.Proven, fact.Reason, fact.Failure)
			}
			if wantProof && (fact.Identity != (identityKey{"github", "github.com", "202"}) || fact.DisplayName != "Acme/New" || fact.CreatedAt.IsZero() || scope.Scope.Ref() != "7") {
				t.Fatalf("wrong current identity %+v", fact)
			}
			if len(snap.Installations) == 0 && scope.AccountID != nil {
				t.Fatal("invented owner")
			}
			if len(snap.Installations) > 0 && !sameUUID(scope.AccountID, &snap.Installations[0].AccountID) {
				t.Fatal("wrong registration owner")
			}
			if len(got) == 2 && got[1].ByName[key].Reason != "not found or invisible" {
				t.Fatal("second lookup lost")
			}
			if (name == "app404" || name == "wrongInstallation") && fact.Identity.ForgeRepoID != "202" {
				t.Fatal("lost visibility evidence")
			}
		})
	}
}

func TestSources_ValidatesEveryResponse(t *testing.T) {
	t.Run("laterPage", func(t *testing.T) {
		page := sourceReply{target: ghHost + list1, body: strings.Replace(listed202, "count\":1", "count\":2", 1), link: `<https://decoy.example/?page=2>; rel="next"`}
		f := fakeSources(t, mintReply(ghHost, "7"), page, reply(ghHost+strings.TrimSuffix(list1, "1")+"2", "{"))
		p := f.collect(t, inventory{Rows: []observation{sourceRow("acme/new", "7")}})[0]
		if p.Failure != "malformed response" || len(p.Listed)+len(p.ByName) != 0 {
			t.Fatalf("partial page escaped %+v", p)
		}
	})
	t.Run("pathAndID", func(t *testing.T) {
		f := fakeSources(t, mintReply(ghHost, "7"), reply(ghHost+list1, noRepos), reply(ghHost+pathNew, repo202), reply(ghHost+appNew, `{"id":7}`), reply(ghHost+by202, strings.Replace(repo202, "New", "Other", 1)))
		p := f.collect(t, inventory{Rows: []observation{sourceRow("acme/new", "7")}})[0]
		if got := p.ByName["acme/new"]; got.Proven || got.Failure != "inconsistent repository identity" {
			t.Fatalf("inconsistent result %+v", got)
		}
	})
}

func TestGitLabSources_ProofOnlyViaRegisteredProject(t *testing.T) {
	for _, name := range []string{"nested", "byID", "oldPath", "missingPath", "namespace", "staleBinding", "readableOnly", "wrongHost",
		"wrongID", "changedName", "changedCreation", "unregistered", "404", "denied", "id404", "confirm404", "move404", "foreign", "userinfo", "error",
		"registeredDrift", "reusedPath", "differentProject", "sharedRead", "allowlist", "explicitUnregistered"} {
		t.Run(name, func(t *testing.T) {
			path := "acme/sub/new"
			registered := path
			i := sourceInstall("gitlab:9", nil)
			i.ProjectPath = &registered
			a := db.AccountsRow{ID: i.AccountID, Provider: "gitlab", AccountKey: "acme"}
			row := sourceRow(path, "gitlab:9")
			row.AccountID = &a.ID
			steps := []sourceReply{reply(labHost+labID, project9), reply(labHost+labPath, project9), reply(labHost+labID, project9)}
			var reason, failure, scopeFailure string
			switch name {
			case "oldPath":
				path = "old/sub/prior"
				row.Repo = &path
				steps[1] = sourceReply{target: labHost + "/api/v4/projects/old%2Fsub%2Fprior", status: 301, location: labID}
				steps = append(steps, steps[2], steps[2])
			case "missingPath":
				i.ProjectPath = nil
				reason = "unproven project registration"
			case "namespace":
				a.AccountKey = "other"
				reason = "unproven project registration"
			case "staleBinding":
				registered = "acme/sub/New"
				reason = "unproven project registration"
			case "readableOnly", "differentProject":
				other := strings.ReplaceAll(strings.ReplaceAll(project9, "new", "public"), ":9,", ":10,")
				path = "acme/sub/public"
				row.Repo = &path
				steps[1] = reply(labHost+"/api/v4/projects/acme%2Fsub%2Fpublic", other)
				steps[2] = reply(labHost+"/api/v4/projects/10", other)
				reason = "visible only"
			case "wrongHost":
				other := "https://other.example"
				i.ForgeBaseUrl = &other
				row = sourceRow(path, "")
				row.RunnerKind = "gitlab_ci"
				steps[0].target = "other.example" + labID
				steps = append(steps, statusReply("other.example"+labPath, 404))
				reason = "visible only"
			case "wrongID":
				steps[2].body = strings.Replace(project9, ":9,", ":10,", 1)
				failure = "malformed response"
			case "changedName":
				steps[2].body = strings.Replace(project9, "new", "New", 1)
				failure = "inconsistent project identity"
			case "changedCreation":
				steps[2].body = strings.Replace(project9, "2020", "2021", 1)
				failure = "inconsistent project identity"
			case "unregistered":
				row = sourceRow(path, "")
				row.RunnerKind = "gitlab_ci"
				steps = steps[1:]
				reason = "visible only"
			case "explicitUnregistered":
				row.AccountID = nil
				steps = nil
			case "404", "denied", "error":
				steps = steps[:2]
				steps[1].status = map[string]int{"404": 404, "denied": 403, "error": 502}[name]
				if name == "404" {
					reason = "not found or invisible"
				} else {
					failure = map[string]string{"denied": "authorization denied", "error": "forge error"}[name]
				}
			case "confirm404":
				steps[2].status = 404
				failure = "required resource missing"
			case "move404":
				steps[1].location, steps[1].status = labID, 301
				steps[2].status = 404
				failure = "required resource missing"
			case "id404":
				steps = steps[:1]
				steps[0].status = 404
				scopeFailure = "required resource missing"
			case "foreign", "userinfo":
				steps = steps[:2]
				steps[1].status = 302
				steps[1].location = "https://decoy.example" + labID
				if name == "userinfo" {
					steps[1].location = "https://user@" + labHost + labID
				}
				failure = "unsafe installation route"
			case "registeredDrift":
				steps[0].body = strings.Replace(project9, "new", "prior", 1)
				failure = "inconsistent registered project"
			case "reusedPath":
				steps[1].body = strings.Replace(project9, ":9,", ":10,", 1)
				steps[2] = reply(labHost+"/api/v4/projects/10", steps[1].body)
				failure = "inconsistent registered project"
			case "sharedRead":
				row = sourceRow(path, "")
				row.RunnerKind = "gitlab_ci"
				steps = append(steps[:1:1], steps...)
			case "allowlist":
				other := "https://other.example"
				i.ForgeBaseUrl = &other
				steps = nil
				scopeFailure = "unsafe installation route"
			}
			snap := inventory{Rows: []observation{row}}
			snap.Accounts = []db.AccountsRow{a}
			snap.Installations = []db.InstallationsRow{i}
			if name == "unregistered" || name == "explicitUnregistered" {
				snap.Installations = nil
			}
			if name == "sharedRead" {
				second := sourceInstall("gitlab:8", nil)
				second.AccountID = a.ID
				snap.Installations = append(snap.Installations, second)
				steps[0] = reply(labHost+"/api/v4/projects/8", strings.Replace(strings.Replace(project9, "new", "other", 1), ":9,", ":8,", 1))
			}
			f := fakeSources(t, steps...)
			f.GitHubSigner = nil
			f.GitLabBaseURL, f.GitLabToken = "https://"+labHost, "synthetic-lab"
			f.GitLabAllowedHosts = []string{labHost, "other.example"}
			if name == "allowlist" {
				f.GitLabAllowedHosts = []string{labHost}
			}
			got := f.collect(t, snap)
			p := got[0]
			if name == "sharedRead" {
				if len(got) != 2 || p.ByName[path].Reason != "visible only" {
					t.Fatal("shared read conveyed proof")
				}
				p = got[1]
			}
			if name == "wrongHost" && (len(got) != 2 || got[1].ByName[path].Reason != "not found or invisible") {
				t.Fatal("endpoint reads conflated")
			}
			if name == "allowlist" {
				p = got[1]
			}
			if p.Failure != scopeFailure {
				t.Fatalf("scope failure=%q", p.Failure)
			}
			if scopeFailure != "" || name == "explicitUnregistered" {
				if len(p.ByName) != 0 || len(p.Listed) != 0 {
					t.Fatal("unexpected evidence")
				}
				return
			}
			fact, ok := p.ByName[path]
			want := reason == "" && failure == ""
			if !ok || fact.Proven != want || fact.Failure != failure || fact.Reason != reason {
				t.Fatalf("proof=%t reason=%q failure=%q", fact.Proven, fact.Reason, fact.Failure)
			}
			if want && (fact.Identity != (identityKey{"gitlab", labHost, "9"}) || fact.DisplayName != registered || fact.CreatedAt.IsZero() || !sameUUID(p.AccountID, &a.ID)) {
				t.Fatalf("project proof %+v", fact)
			}
			if reason == "visible only" && fact.Identity.Host != labHost {
				t.Fatal("lost visibility")
			}
		})
	}
}

func TestSources_Partitions(t *testing.T) {
	tenant, other := uuid.New(), uuid.New()
	for _, tt := range []struct {
		name string
		h    rowHints
		ok   bool
	}{
		{"tenant", rowHints{AccountID: &tenant}, true},
		{"wrongTenant", rowHints{AccountID: &other}, false},
		{"scope", rowHints{Scope: forge.FromRef("7")}, true},
		{"wrongScope", rowHints{Scope: forge.FromRef("8")}, false},
		{"unknown", rowHints{}, true},
		{"provider", rowHints{Provider: "gitlab"}, false},
		{"invalid", rowHints{Reason: "invalid installation"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := sourceRoute{Provider: "github", AccountID: &tenant, Scope: forge.FromRef("7")}
			if r.relevant(tt.h) != tt.ok {
				t.Fatalf("relevant=%v", !tt.ok)
			}
		})
	}
	t.Run("isolated", func(t *testing.T) {
		first := sourceInstall("7", nil)
		second := sourceInstall("8", nil)
		row := sourceRow("private/name", "")
		row.AccountID = &first.AccountID
		unregistered := sourceRow("private/other", "9")
		unregistered.AccountID = &first.AccountID
		snap := inventory{Rows: []observation{row, unregistered, sourceRow("public/alias", "07")}}
		snap.Installations = []db.InstallationsRow{second, first}
		f := fakeSources(t, mintReply(ghHost, "7"), reply(ghHost+list1, noRepos), mintReply(ghHost, "8"), statusReply(ghHost+list1, 500).forScope("8"), statusReply(ghHost+"/repos/private/name", 404))
		got := f.collect(t, snap)
		if len(got) != 2 || got[0].Failure != "" || got[0].ByName["private/name"].Reason != "not found or invisible" || got[1].Failure != "forge error" {
			t.Fatal("scope isolation failed")
		}
	})
	t.Run("mixed", func(t *testing.T) {
		row := sourceRow("acme/new", "")
		row.Key.Table = "campaigns"
		snap := inventory{Rows: []observation{row}}
		i := sourceInstall("gitlab:9", nil)
		snap.Installations = []db.InstallationsRow{i, sourceInstall("7", nil)}
		f := fakeSources(t, mintReply(ghHost, "7"), reply(ghHost+list1, noRepos), reply(labHost+labID, project9), statusReply(ghHost+pathNew, 404), statusReply(labHost+"/api/v4/projects/acme%2Fnew", 404))
		f.GitLabBaseURL, f.GitLabToken = "https://"+labHost, "synthetic-lab"
		got := f.collect(t, snap)
		if len(got) != 2 || got[0].ByName["acme/new"].Reason == "" || got[1].ByName["acme/new"].Reason == "" {
			t.Fatal("missing provider evidence")
		}
	})
	for name, bad := range map[string]string{"nested": "a/b/c", "dot": "./b", "parent": "a/..", "empty": "/b", "padded": " a/b", "control": "a/b\nX", "escaped": "a/%2F", "backslash": "a/\\", "utf8": "a/\xff", "single": "repo"} {
		t.Run(name, func(t *testing.T) {
			r := sourceRoute{Provider: "github"}
			if len(r.names([]observation{sourceRow(bad, "")})) != 0 {
				t.Fatal("unsafe lookup planned")
			}
			if name != "nested" && validSourceName("gitlab", bad) {
				t.Fatal("unsafe project name")
			}
		})
	}
}

func TestSources_Configuration(t *testing.T) {
	for name, c := range map[string]SourceConfig{
		"padded":        {GitLabBaseURL: "https://lab.example", GitLabToken: "  "},
		"partialURL":    {GitLabBaseURL: "https://lab.example"},
		"partialToken":  {GitLabToken: "synthetic-lab"},
		"badDeployment": {GitHubAPIBase: "https://user@gh.example"},
		"unsupported":   {GitHubAPIBase: "https://api.tenant.ghe.com"},
	} {
		t.Run(name, func(t *testing.T) {
			f := fakeSources(t)
			c.Transport, c.GitHubSigner = f.Transport, f.GitHubSigner
			_, err := freezeRoutes(c, inventory{})
			if err == nil {
				t.Fatal("accepted invalid configuration")
			}
		})
	}
	for _, name := range []string{"noGitHub", "noGitLab", "residency", "unsafe", "allowlist", "none"} {
		t.Run(name, func(t *testing.T) {
			f := fakeSources(t)
			snap := inventory{}
			i := sourceInstall("7", nil)
			want := "missing credentials"
			switch name {
			case "none":
				snap.Rows = []observation{sourceRow("acme/new", "")}
				f.GitHubSigner = nil
				if got := f.collect(t, snap); len(got) != 0 {
					t.Fatal("invented absent provider")
				}
				return
			case "noGitHub":
				f.GitHubSigner = nil
			case "noGitLab":
				base := "https://" + labHost
				i = sourceInstall("gitlab:9", &base)
			default:
				b := map[string]string{"residency": "https://api.tenant.ghe.com", "unsafe": "https://user@gh.example", "allowlist": "https://gh.example"}[name]
				i.ForgeBaseUrl = &b
				f.GitHubAllowedHosts = []string{"other.example"}
				want = map[string]string{"residency": "unsupported GitHub residency authority", "unsafe": "unsafe repository API base", "allowlist": "unsafe installation route"}[name]
			}
			snap.Installations = []db.InstallationsRow{i}
			got := f.collect(t, snap)
			if p := got[len(got)-1]; p.Failure != want {
				t.Fatalf("route failure=%q", p.Failure)
			}
		})
	}
}

func TestSources_MovedNamespace(t *testing.T) {
	for _, name := range []string{"sameAccount", "local", "crossAccount", "unknown", "unproven"} {
		t.Run(name, func(t *testing.T) {
			i := sourceInstall("7", nil)
			row := sourceRow("prior/old", "7")
			row.AccountID = &i.AccountID
			snap := inventory{}
			snap.Installations = []db.InstallationsRow{i}
			steps := []sourceReply{mintReply(ghHost, "7"), reply(ghHost+list1, noRepos),
				{target: ghHost + "/repos/prior/old", status: 301, location: by202}, reply(ghHost+by202, repo202),
				reply(ghHost+appNew, `{"id":7}`), reply(ghHost+by202, repo202)}
			switch name {
			case "local":
				row.AccountID = nil
				snap.Installations = nil
			case "crossAccount":
				other := uuid.New()
				row.AccountID = &other
				steps = steps[:2]
			case "unknown":
				row.AccountID = nil
			case "unproven":
				steps = steps[:5]
				steps[4].status = 404
			}
			snap.Rows = []observation{row}
			p := fakeSources(t, steps...).collect(t, snap)[0]
			fact, found := p.ByName["prior/old"]
			if found != (name != "crossAccount") {
				t.Fatalf("lookup=%t", found)
			}
			// Deliver current facts and the original partition separately.
			// The resolver still has to prove the historical move.
			matched := fact.Proven && sameUUID(row.AccountID, p.AccountID)
			if matched != (name == "sameAccount" || name == "local") || (fact.Proven && fact.DisplayName != "Acme/New") {
				t.Fatalf("matched partition=%t", matched)
			}
		})
	}
}

func TestSources_CompetingDiscovery(t *testing.T) {
	for _, status := range []int{200, 404} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			row := legacy(1)
			row.Key.Table, row.Repo = "campaigns", new("acme/listed")
			reg := sourceInstall("gitlab:9", nil)
			reg.ProjectPath = row.Repo
			snap := inventory{Rows: []observation{row}}
			snap.Accounts = []db.AccountsRow{{ID: reg.AccountID, Provider: "gitlab", AccountKey: "acme"}}
			snap.Installations = []db.InstallationsRow{reg}
			f := fakeSources(t, reply(labHost+labID, sharedProject),
				sourceReply{target: ghHost + "/repos/acme/listed/installation", status: status, body: `{"id":98}`},
				reply(labHost+"/api/v4/projects/acme%2Flisted", sharedProject), reply(labHost+labID, sharedProject))
			f.GitLabBaseURL, f.GitLabToken = "https://"+labHost, "synthetic-lab"
			r := newResolver(snap, f.collect(t, snap))
			want := ""
			if status == 200 {
				want = "ambiguous repository"
			}
			for range 2 {
				var report Report
				batch := report.plan(snap.Rows, r, "")
				if report.Rows[0].Reason != want || (len(batch) == 0) != (want != "") {
					t.Errorf("campaign decision %+v, want reason %q", report.Rows[0], want)
				}
				row.RunnerKind = "gitlab_ci"
				if p, reason := r.decide(row, nil, ""); reason != "" || p.Scope.Ref() != "gitlab:9" {
					t.Fatalf("unrelated discovery blocked GitLab: %+v %q", p, reason)
				}
				slices.Reverse(r.scopes)
			}
		})
	}
}
