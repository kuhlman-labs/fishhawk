package githubclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
)

const (
	identityDoc  = `{"id":202,"full_name":"Org/Repo","created_at":"2020-01-01T00:00:00Z"}`
	firstDoc     = `{"id":101,"full_name":"Org/First","created_at":"2020-01-01T00:00:00Z"}`
	identityList = "/api/v3/installation/repositories?per_page=100&page="
	identityID   = "/api/v3/repositories/202"
	identityPath = "/api/v3/repos/org/repo"
)

var identityScope = forge.FromRef("77")
var identityRepo = RepoRef{Owner: "org", Name: "repo"}

type identityReply struct {
	target, body, host string
	status             int
	location, link     string
}

type identityFixture struct {
	*Client
	tokens                      *stubTokens
	hits, foreign, dials, signs atomic.Int32
	base, decoy                 string
}

// Both origins are reachable with the fixture trust roots. No other dial
// (including a fallback to the public deployment) can leave this transport.
func newIdentityFixture(t *testing.T, replies ...identityReply) *identityFixture {
	t.Helper()
	f := new(identityFixture)
	decoy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.foreign.Add(1)
		_, _ = io.WriteString(w, identityDoc)
	}))
	t.Cleanup(decoy.Close)
	f.decoy = decoy.URL
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(f.hits.Add(1))
		if n > len(replies) {
			t.Errorf("unexpected request %s", r.RequestURI)
			w.WriteHeader(500)
			return
		}
		reply := replies[n-1]
		auth := "Bearer ghs_canned_token"
		if strings.HasSuffix(reply.target, "/installation") {
			auth = "Bearer ghs_app_jwt"
		}
		host := reply.host
		if host == "" {
			host = r.Context().Value(http.LocalAddrContextKey).(net.Addr).String()
		}
		if r.Method != "GET" || r.Host != host || r.RequestURI != reply.target || r.Header.Get("Authorization") != auth {
			t.Errorf("request %d: %s %s %s, want authenticated GET %s", n, r.Method, r.Host, r.RequestURI, reply.target)
		}
		if reply.link != "" {
			w.Header().Set("Link", strings.ReplaceAll(reply.link, "DECOY", f.decoy))
		}
		if reply.location != "" {
			for _, loc := range strings.Split(reply.location, "|") {
				w.Header().Add("Location", strings.ReplaceAll(loc, "DECOY", f.decoy))
			}
		}
		if reply.status != 0 {
			w.WriteHeader(reply.status)
		}
		if reply.body == "short read" {
			w.Header().Set("Content-Length", "900")
			_, _ = io.WriteString(w, identityDoc)
			return
		}
		_, _ = io.WriteString(w, reply.body)
	}))
	t.Cleanup(srv.Close)
	f.Client, f.tokens = newTestClient(t, srv, nil)
	f.base = srv.URL + "/api/v3"
	f.BaseURL = f.base
	f.AppJWT = func() (string, error) { f.signs.Add(1); return "ghs_app_jwt", nil }
	f.HTTP = srv.Client()
	tr := f.HTTP.Transport.(*http.Transport)
	// Verify the certificate for the literal loopback listener even when
	// exercising the public request Host. No DNS lookup or TLS bypass.
	tr.TLSClientConfig.ServerName = "127.0.0.1"
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		f.dials.Add(1)
		switch strings.ToLower(addr) {
		case "api.github.com:443":
			addr = srv.Listener.Addr().String()
		case "api.tenant.ghe.com:443":
			addr = decoy.Listener.Addr().String()
		}
		if addr != srv.Listener.Addr().String() && addr != decoy.Listener.Addr().String() {
			return nil, errors.New("nonfixture dial")
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	t.Cleanup(func() {
		if f.HTTP != nil && f.HTTP.CheckRedirect != nil {
			t.Error("shared redirect policy changed")
		}
		if f.foreign.Load() != 0 {
			t.Errorf("decoy hits=%d", f.foreign.Load())
		}
	})
	return f
}

func (f *identityFixture) check(t *testing.T, err error, reason string, want int) {
	t.Helper()
	if n := int(f.hits.Load()); n != want {
		t.Fatalf("hits=%d want %d (%v)", n, want, err)
	}
	if want == 0 && (f.dials.Load() != 0 || f.tokens.installationCalled != 0 || f.signs.Load() != 0) {
		t.Fatal("unexpected dial or credential call")
	}
	if reason == "" && err != nil || reason != "" && (err == nil || !strings.Contains(err.Error(), reason)) {
		t.Fatalf("want %q, got %v", reason, err)
	}
}

func listDoc(total int, items ...string) string {
	return fmt.Sprintf(`{"total_count":%d,"repositories":[%s]}`, total, strings.Join(items, ","))
}

func TestListInstallationRepositories(t *testing.T) {
	const next = `<DECOY/list?page=2>; rel="next"`
	first := identityReply{target: identityList + "1", body: listDoc(2, firstDoc), link: next + `, <DECOY?page=2>; rel="last"`}
	second := identityReply{target: identityList + "2", body: listDoc(2, identityDoc)}
	last := func(s string) identityReply { return identityReply{target: identityList + "2", body: s} }
	large := make([]string, 101)
	for i := range large {
		item := strings.Replace(identityDoc, "202,", strconv.Itoa(i+1)+",", 1)
		large[i] = strings.Replace(item, "Org/Repo", "Org/Repo"+strconv.Itoa(i), 1)
	}
	t.Run("Paginates", func(t *testing.T) {
		f := newIdentityFixture(t, first, second)
		var calls int
		f.ResolveBaseURL = func(_ context.Context, ref string) (string, error) {
			calls++
			if calls > 1 || ref != "77" {
				return f.decoy, nil
			}
			return f.base + "/", nil
		}
		f.BaseURL = f.decoy
		f.AllowedInstallationHosts = []string{"127.0.0.1"}
		got, err := f.ListInstallationRepositories(t.Context(), identityScope, 50)
		f.check(t, err, "", 2)
		if calls != 1 || f.tokens.installationCalled != 77 || len(got) != 2 || got[0].ID != 101 || got[1].ID != 202 || got[1].FullName != "Org/Repo" {
			t.Fatalf("list=%v resolutions=%d", got, calls)
		}
	})
	for _, tc := range []struct {
		name, body, link, reason string
		limit, status            int
		more                     []identityReply
	}{
		{"PageCapReportsTruncation", first.body, next, "truncated", 1, 0, nil},
		{"MissingPage", first.body, "", "incomplete", 2, 0, nil},
		{"NoBrackets", first.body, `DECOY?page=2; rel="next"`, "discontinuous", 2, 0, nil},
		{"BadQuery", first.body, `<DECOY?page=2&page=%xx>; rel="next"`, "discontinuous", 2, 0, nil},
		{"BadURL", listDoc(1, firstDoc), `<DECOY/%xx?page=2>; rel="next"`, "discontinuous", 2, 0, nil},
		{"Gap", first.body, strings.Replace(next, "=2", "=3", 1), "discontinuous", 3, 0, nil},
		{"Ambiguous", first.body, next + "," + next, "discontinuous", 3, 0, nil},
		{"DuplicatePage", first.body, strings.Replace(next, "=2", "=2&page=2", 1), "discontinuous", 3, 0, nil},
		{"MalformedLink", listDoc(1, firstDoc), "broken", "malformed pagination", 3, 0, nil},
		{"NextAfterTotal", listDoc(1, firstDoc), next, "inconsistent next", 1, 0, nil},
		{"EmptyMiddle", listDoc(2), next, "inconsistent next", 2, 0, nil},
		{"InconsistentTotal", listDoc(3, firstDoc), next, "inconsistent total", 2, 0, []identityReply{second}},
		{"Duplicate", first.body, next, "duplicate", 2, 0, []identityReply{last(listDoc(2, strings.Replace(identityDoc, "202", "101", 1)))}},
		{"DuplicateFold", first.body, next, "duplicate", 2, 0, []identityReply{last(listDoc(2, strings.Replace(identityDoc, "Org/Repo", "org/first", 1)))}},
		{"NullTotal", `{"total_count":null,"repositories":[]}`, "", "total_count", 2, 0, nil},
		{"MissingArray", `{"total_count":0}`, "", "repositories array", 2, 0, nil},
		{"NullArray", `{"total_count":0,"repositories":null}`, "", "repositories array", 2, 0, nil},
		{"MissingTotal", `{"repositories":[]}`, "", "total_count", 2, 0, nil},
		{"NegativeTotal", listDoc(-1), "", "total_count", 2, 0, nil},
		{"Empty", listDoc(0), "", "", 2, 0, nil},
		{"NotFound", "", "", "not found", 2, 404, nil},
		{"BadSecondPage", first.body, next, "identity JSON", 2, 0, []identityReply{last("{")}},
		{"LargePage", listDoc(101, large...), "", "repositories array", 2, 0, nil},
		{"RedirectNotFollowed", "", "", "302", 2, 302, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := identityReply{target: identityList + "1", body: tc.body, link: tc.link, status: tc.status}
			if tc.status == 302 {
				reply.location = "DECOY/list"
			}
			f := newIdentityFixture(t, append([]identityReply{reply}, tc.more...)...)
			got, err := f.ListInstallationRepositories(t.Context(), identityScope, tc.limit)
			f.check(t, err, tc.reason, 1+len(tc.more))
			if got != nil {
				t.Fatal("partial inventory")
			}
			if tc.status == 404 && !errors.Is(err, ErrNotFound) {
				t.Fatal("lost ErrNotFound")
			}
		})
	}
	for _, tc := range []struct {
		name, scope, reason string
		limit               int
	}{
		{"NilHTTP", "77", "HTTP client", 1}, {"ZeroScope", "", "credential scope", 1}, {"Negative", "-7", "credential scope", 1}, {"Alias", "077", "credential scope", 1},
		{"GitLab", "gitlab:9", "credential scope", 1}, {"InvalidLimit", "77", "positive page limit required", 0}, {"NilTokens", "77", "TokenProvider", 1},
		{"HonorsAllowlist", "77", "allowlist", 1}, {"ResolutionFailure", "77", "resolve identity", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newIdentityFixture(t, first)
			switch tc.name {
			case "HonorsAllowlist":
				f.AllowedInstallationHosts = []string{"localhost"}
				f.ResolveBaseURL = func(context.Context, string) (string, error) { return f.base, nil }
			case "ResolutionFailure":
				f.ResolveBaseURL = func(context.Context, string) (string, error) { return "", errors.New("resolver down") }
			case "NilHTTP":
				f.HTTP = nil
			case "NilTokens":
				f.Tokens = nil
			}
			_, err := f.ListInstallationRepositories(t.Context(), forge.FromRef(tc.scope), tc.limit)
			f.check(t, err, tc.reason, 0)
		})
	}
}

func TestLookupRepositoryIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		replies      []identityReply
	}{
		{"Direct200", "", []identityReply{{target: identityPath, body: identityDoc}}},
		{"NameMismatch", "name mismatch", []identityReply{{target: identityPath, body: firstDoc}}},
		{"Redirect301UsesOwnBase", "", []identityReply{{target: identityPath, status: 301, location: "DECOY/repositories/202"}, {target: identityID, body: strings.Replace(identityDoc, "Repo", "New", 1)}}},
		{"Chained", "302", []identityReply{{target: identityPath, status: 301, location: "/repositories/202"}, {target: identityID, status: 302, location: "DECOY/repositories/202"}}},
		{"RedirectWrongEcho", "repository id mismatch", []identityReply{{target: identityPath, status: 301, location: "/repositories/202"}, {target: identityID, body: firstDoc}}},
		{"MissingTarget", "missing move target", []identityReply{{target: identityPath, status: 301, location: "/repositories/202"}, {target: identityID, status: 404}}},
		{"NotFound", "not found", []identityReply{{target: identityPath, status: 404}}},
		{"SeeOther", "303", []identityReply{{target: identityPath, status: 303, location: "DECOY/repositories/202"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newIdentityFixture(t, tc.replies...)
			calls := 0
			f.ResolveBaseURL = func(context.Context, string) (string, error) {
				calls++
				if calls > 1 {
					return f.decoy, nil
				}
				return f.base, nil
			}
			got, err := f.LookupRepositoryIdentity(t.Context(), identityScope, identityRepo)
			f.check(t, err, tc.reason, len(tc.replies))
			if calls != 1 || errors.Is(err, ErrNotFound) != (tc.name == "NotFound") {
				t.Fatalf("resolutions=%d err=%v", calls, err)
			}
			if err == nil {
				want := "Org/Repo"
				if len(tc.replies) > 1 {
					want = "Org/New"
				}
				if got.ID != 202 || got.FullName != want || !got.CreatedAt.Equal(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)) {
					t.Fatalf("identity=%+v", got)
				}
			}
		})
	}
	t.Run("OtherNumericRedirects", func(t *testing.T) {
		for status, loc := range map[int]string{302: identityID, 307: "/repositories/202", 308: "DECOY" + identityID} {
			t.Run(strconv.Itoa(status), func(t *testing.T) {
				f := newIdentityFixture(t, identityReply{target: identityPath, status: status, location: loc}, identityReply{target: identityID, body: identityDoc})
				got, err := f.LookupRepositoryIdentity(t.Context(), identityScope, identityRepo)
				f.check(t, err, "", 2)
				if got.ID != 202 {
					t.Fatal("wrong move")
				}
			})
		}
	})
	t.Run("DistinctFold", func(t *testing.T) {
		f := newIdentityFixture(t, identityReply{target: "/api/v3/repos/org/%CF%82", body: strings.Replace(identityDoc, "Org/Repo", "Org/Σ", 1)})
		_, err := f.LookupRepositoryIdentity(t.Context(), identityScope, RepoRef{Owner: "org", Name: "ς"})
		f.check(t, err, "repository name mismatch", 1)
	})
	t.Run("MalformedLocation", func(t *testing.T) {
		for name, loc := range map[string]string{
			"hostless": "https:///repositories/202", "missing": "", "encoded": "/repositories/%3202", "zero": "/repositories/0", "negative": "/repositories/-1", "leading": "/repositories/0202", "overflow": "/repositories/9223372036854775808", "suffix": "/repositories/202/extra", "prefix": "/else/repositories/202", "double": "//host/repositories/202", "relative": "repositories/202", "downgrade": "http://host/repositories/202", "query": "/repositories/202?", "fragment": "/repositories/202#", "userinfo": "https://u@host/repositories/202", "multiple": "/repositories/202|/repositories/203", "dot": "/x/../repositories/202",
		} {
			t.Run(name, func(t *testing.T) {
				f := newIdentityFixture(t, identityReply{target: identityPath, status: 301, location: loc}, identityReply{target: identityID, body: identityDoc})
				_, err := f.LookupRepositoryIdentity(t.Context(), identityScope, identityRepo)
				f.check(t, err, "invalid numeric", 1)
			})
		}
	})
}

func TestGetRepositoryByID(t *testing.T) {
	for _, tc := range []struct {
		name   string
		id     int64
		status int
		reason string
		hits   int
	}{
		{"Nonpositive", 0, 200, "positive repository", 0}, {"WrongEcho", 203, 200, "id mismatch", 1}, {"Redirect", 202, 307, "307", 1}, {"Correct", 202, 200, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newIdentityFixture(t, identityReply{target: "/api/v3/repositories/" + strconv.FormatInt(tc.id, 10), body: identityDoc, status: tc.status, location: "DECOY/repositories/202"})
			got, err := f.GetRepositoryByID(t.Context(), identityScope, tc.id)
			f.check(t, err, tc.reason, tc.hits)
			if err == nil && got.ID != 202 {
				t.Fatal("wrong identity")
			}
		})
	}
}

func (f *identityFixture) readLeg(ctx context.Context, leg string, repo RepoRef) (bool, error) {
	switch leg {
	case "list":
		items, err := f.ListInstallationRepositories(ctx, identityScope, 50)
		return len(items) != 0, err
	case "path":
		got, err := f.LookupRepositoryIdentity(ctx, identityScope, repo)
		return got != (RepositoryIdentity{}), err
	case "id":
		got, err := f.GetRepositoryByID(ctx, identityScope, 202)
		return got != (RepositoryIdentity{}), err
	default:
		got, err := f.GetRepositoryInstallation(ctx, identityScope, repo)
		return !got.IsZero(), err
	}
}

func TestRepositoryIdentityResponses(t *testing.T) {
	for leg, target := range map[string]string{"list": identityList + "1", "path": identityPath, "id": identityID, "app": identityPath + "/installation"} {
		t.Run(leg, func(t *testing.T) {
			const member = `{"id":77}`
			doc := identityDoc
			if leg == "app" {
				doc = member
			}
			wrap := func(s string) string {
				if leg == "list" {
					return listDoc(1, s)
				}
				return s
			}
			valid := wrap(doc)
			idReason := "invalid repository id"
			if leg == "app" {
				idReason = "invalid membership id"
			}
			type invalid struct{ body, reason string }
			cases := map[string]invalid{
				"missingID":   {`{"node_id":"202"}`, idReason},
				"nullID":      {`{"id":null}`, idReason},
				"zeroID":      {strings.Replace(doc, `"id":`, `"id":0,"ignore":`, 1), idReason},
				"negativeID":  {strings.Replace(doc, `"id":`, `"id":-`, 1), idReason},
				"stringID":    {`{"id":"77"}`, "identity JSON"},
				"duplicateID": {`{"id":9,` + doc[1:], "identity JSON"},
			}
			if leg != "app" {
				for name, bad := range map[string]string{"absentName": "", "emptyName": `"full_name":"",`, "malformedName": `"full_name":"a/b/c",`, "paddedName": `"full_name":"a/ b",`, "dot": `"full_name":"a/..",`} {
					cases[name] = invalid{strings.Replace(doc, `"full_name":"Org/Repo",`, bad, 1), "full_name"}
				}
				cases["absentTime"] = invalid{`{"id":202,"full_name":"Org/Repo"}`, "created_at"}
				cases["zeroTime"] = invalid{strings.Replace(doc, "2020", "0001", 1), "created_at"}
				cases["badTime"] = invalid{strings.Replace(doc, "2020", "bad", 1), "identity JSON"}
			} else {
				cases["mismatchedID"] = invalid{`{"id":78}`, "membership mismatch"}
			}
			test := func(name, body, reason string) {
				t.Run(name, func(t *testing.T) {
					f := newIdentityFixture(t, identityReply{target: target, body: body})
					ok, err := f.readLeg(t.Context(), leg, identityRepo)
					f.check(t, err, reason, 1)
					if ok != (reason == "") {
						t.Fatalf("usable=%t", ok)
					}
				})
			}
			for name, tc := range cases {
				test(name, wrap(tc.body), tc.reason)
			}
			test("valid", valid, "")
			test("shortRead", "short read", "read identity")
			test("truncated", valid[:len(valid)-1], "identity JSON")
			test("trailing", valid+" {}", "identity JSON")
			test("oversize", valid+strings.Repeat(" ", (8<<20)+1-len(valid)), "exceeds 8 MiB")
			for _, status := range []int{201, 401, 403, 404, 500} {
				t.Run(strconv.Itoa(status), func(t *testing.T) {
					f := newIdentityFixture(t, identityReply{target: target, status: status, body: "sensitive"})
					ok, err := f.readLeg(t.Context(), leg, identityRepo)
					reason := strconv.Itoa(status)
					var sentinel error
					switch status {
					case 401, 403:
						sentinel = ErrForbidden
					case 404:
						sentinel = ErrNotFound
						if leg == "app" {
							sentinel = ErrNotInstalled
						}
						reason = sentinel.Error()
					}
					f.check(t, err, reason, 1)
					if ok || strings.Contains(err.Error(), "sensitive") || sentinel != nil && !errors.Is(err, sentinel) {
						t.Fatalf("status=%d err=%v", status, err)
					}
				})
			}
			t.Run("timeout", func(t *testing.T) {
				f := newIdentityFixture(t, identityReply{target: target, body: valid})
				ctx, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
				defer cancel()
				if ok, err := f.readLeg(ctx, leg, identityRepo); ok || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("timeout=%v", err)
				}
			})
			for name, reason := range map[string]string{"missingHost": "unsafe identity", "badBase": "unsafe identity", "userinfo": "unsafe identity", "allowlist": "outside allowlist", "scheme": "unsafe identity", "query": "unsafe identity", "traversal": "unsafe identity", "residency": "unsupported residency"} {
				t.Run(name, func(t *testing.T) {
					f := newIdentityFixture(t, identityReply{target: target, body: valid})
					base := f.base
					switch name {
					case "missingHost":
						base = "https:///x"
					case "badBase":
						base = "https://["
					case "userinfo":
						base = strings.Replace(base, "://", "://user@", 1)
					case "allowlist":
						f.AllowedInstallationHosts = []string{"localhost"}
					case "scheme":
						base = strings.Replace(base, "https", "http", 1)
					case "query":
						base += "?q=1"
					case "traversal":
						base += "/../x"
					case "residency":
						base = "https://api.Tenant.ghe.com:443"
					}
					f.ResolveBaseURL = func(context.Context, string) (string, error) { return base, nil }
					_, err := f.readLeg(t.Context(), leg, identityRepo)
					f.check(t, err, reason, 0)
				})
			}
			if leg == "path" || leg == "app" {
				for name, bad := range map[string]string{"empty": "", "extra": "a/b", "traversal": "..", "dot": ".", "padded": "x ", "control": "x\ny", "encoded": "%2e", "backslash": "x\\y", "badUTF": "\xff"} {
					t.Run("unsafe_"+name, func(t *testing.T) {
						f := newIdentityFixture(t)
						_, err := f.readLeg(t.Context(), leg, RepoRef{Owner: "org", Name: bad})
						f.check(t, err, "invalid repository name", 0)
					})
				}
				t.Run("escaped", func(t *testing.T) {
					f := newIdentityFixture(t, identityReply{target: strings.Replace(target, "/org/repo", "/org/r%3F%23", 1), body: strings.Replace(valid, "Repo", "R?#", 1)})
					_, err := f.readLeg(t.Context(), leg, RepoRef{Owner: "org", Name: "r?#"})
					f.check(t, err, "", 1)
				})
			}
		})
	}
}

func TestGetRepositoryInstallation(t *testing.T) {
	t.Run("Public", func(t *testing.T) {
		f := newIdentityFixture(t, identityReply{host: "api.github.com", target: "/repos/org/repo/installation", body: `{"id":77}`})
		f.BaseURL = ""
		got, err := f.GetRepositoryInstallation(t.Context(), identityScope, identityRepo)
		f.check(t, err, "", 1)
		if got != identityScope {
			t.Fatal("wrong public membership")
		}
	})
	t.Run("PinnedOverride", func(t *testing.T) {
		f := newIdentityFixture(t, identityReply{target: identityPath + "/installation", body: `{"id":77}`})
		f.BaseURL = f.decoy
		f.ResolveBaseURL = func(context.Context, string) (string, error) { return f.base, nil }
		got, err := f.GetRepositoryInstallation(t.Context(), identityScope, identityRepo)
		f.check(t, err, "", 1)
		if got != identityScope || f.tokens.installationCalled != 0 {
			t.Fatal("wrong scope or credential")
		}
	})
	t.Run("InvalidScope", func(t *testing.T) {
		f := newIdentityFixture(t)
		_, err := f.GetRepositoryInstallation(t.Context(), forge.FromRef("07"), identityRepo)
		f.check(t, err, "credential scope", 0)
	})
	t.Run("MintFailure", func(t *testing.T) {
		f := newIdentityFixture(t)
		f.tokens.err = errors.New("mint failure")
		_, err := f.LookupRepositoryIdentity(t.Context(), identityScope, identityRepo)
		if err == nil || !strings.Contains(err.Error(), "mint failure") || f.dials.Load() != 0 {
			t.Fatalf("mint error=%v dials=%d", err, f.dials.Load())
		}
	})
	for _, tc := range []struct {
		name, body, reason string
		scope              forge.CredentialScope
		status             int
	}{
		{"Discovery", `{"id":77}`, "", forge.CredentialScope{}, 200},
		{"NonpositiveDiscovery", `{"id":-1}`, "membership id", forge.CredentialScope{}, 200},
		{"Matching", `{"id":77}`, "", identityScope, 200},
		{"Redirect", `{"id":77}`, "302", identityScope, 302},
		{"AtLimit", `{"id":77}` + strings.Repeat(" ", (8<<20)-9), "", identityScope, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newIdentityFixture(t, identityReply{target: identityPath + "/installation", body: tc.body, status: tc.status, location: "DECOY/installation"})
			f.Tokens = nil
			got, err := f.GetRepositoryInstallation(t.Context(), tc.scope, identityRepo)
			f.check(t, err, tc.reason, 1)
			if err == nil && got != identityScope || err != nil && !got.IsZero() {
				t.Fatalf("membership=%v", got)
			}
		})
	}
	t.Run("MissingSigner", func(t *testing.T) {
		f := newIdentityFixture(t)
		f.AppJWT = nil
		_, err := f.GetRepositoryInstallation(t.Context(), identityScope, identityRepo)
		f.check(t, err, "AppJWT", 0)
	})
}
