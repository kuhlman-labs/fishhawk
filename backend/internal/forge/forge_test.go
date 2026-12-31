package forge_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/githubclient"
)

// TestMovedSentinelErrorsPreserveIdentity is the load-bearing assertion
// for the alias step: githubclient re-declares each moved sentinel as
// `var Err… = forge.Err…`, so the two spellings MUST bind the same error
// value and errors.Is MUST hold across them. If the alias step ever
// regressed to a fresh errors.New on the githubclient side, the two
// values would diverge and a caller switching on the forge spelling
// would miss an error the client returned under the githubclient
// spelling (or vice versa). This test fails in that world.
func TestMovedSentinelErrorsPreserveIdentity(t *testing.T) {
	cases := []struct {
		name         string
		forgeErr     error
		githubclient error
	}{
		{"ErrNotFound", forge.ErrNotFound, githubclient.ErrNotFound},
		{"ErrForbidden", forge.ErrForbidden, githubclient.ErrForbidden},
		{"ErrValidation", forge.ErrValidation, githubclient.ErrValidation},
		{"ErrNotInstalled", forge.ErrNotInstalled, githubclient.ErrNotInstalled},
		{"ErrPullRequestExists", forge.ErrPullRequestExists, githubclient.ErrPullRequestExists},
		{"ErrMergeConflict", forge.ErrMergeConflict, githubclient.ErrMergeConflict},
		{"ErrPullRequestCleanStatus", forge.ErrPullRequestCleanStatus, githubclient.ErrPullRequestCleanStatus},
		{"ErrPullRequestNotMergeable", forge.ErrPullRequestNotMergeable, githubclient.ErrPullRequestNotMergeable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Same identity in both directions.
			if !errors.Is(tc.githubclient, tc.forgeErr) {
				t.Errorf("errors.Is(githubclient.%s, forge.%s) = false; the alias must bind the same value", tc.name, tc.name)
			}
			if !errors.Is(tc.forgeErr, tc.githubclient) {
				t.Errorf("errors.Is(forge.%s, githubclient.%s) = false; the alias must bind the same value", tc.name, tc.name)
			}
			// A wrapped githubclient error is still matchable by the forge
			// sentinel — the shape real callers use.
			wrapped := errors.Join(errors.New("context"), tc.githubclient)
			if !errors.Is(wrapped, tc.forgeErr) {
				t.Errorf("errors.Is(wrap(githubclient.%s), forge.%s) = false", tc.name, tc.name)
			}
		})
	}
}

// TestMovedSentinelsAreDistinctFromEachOther guards the reverse failure:
// a copy-paste slip that pointed two aliases at the same forge sentinel
// would make two distinct conditions collapse into one. Every sentinel
// must remain a distinct value.
func TestMovedSentinelsAreDistinctFromEachOther(t *testing.T) {
	all := []error{
		forge.ErrNotFound,
		forge.ErrForbidden,
		forge.ErrValidation,
		forge.ErrNotInstalled,
		forge.ErrPullRequestExists,
		forge.ErrMergeConflict,
		forge.ErrPullRequestCleanStatus,
		forge.ErrPullRequestNotMergeable,
		forge.ErrPullRequestNotMergeReady,
	}
	for i := range all {
		for j := range all {
			if i == j {
				continue
			}
			if errors.Is(all[i], all[j]) {
				t.Errorf("sentinels at index %d and %d compare equal; they must be distinct values", i, j)
			}
		}
	}
}

// TestErrUnsupportedIdentity pins forge.ErrUnsupported — the fail-closed
// sentinel for a Forge operation a forge's API cannot express (the GitLab
// adapter's git-data trio + MergeBranch, ADR-058 / #1859). Unlike the moved
// sentinels above it is a NEW forge-neutral value (not an alias of a
// githubclient error), so its identity is pinned here rather than in the
// alias-preservation table: it must be non-nil, matchable through a wrap the
// way real callers use it, and distinct from every moved sentinel so a
// caller switching on ErrUnsupported never collides with a not-found/
// validation/etc. failure.
func TestErrUnsupportedIdentity(t *testing.T) {
	if forge.ErrUnsupported == nil {
		t.Fatal("forge.ErrUnsupported is nil")
	}
	// Matchable through a wrap — the shape the GitLab adapter returns it in
	// (errors.Join / fmt.Errorf %w around the sentinel).
	wrapped := errors.Join(errors.New("gitlab: GetCommit"), forge.ErrUnsupported)
	if !errors.Is(wrapped, forge.ErrUnsupported) {
		t.Error("errors.Is(wrap(ErrUnsupported), ErrUnsupported) = false; the wrap must stay matchable")
	}
	// Distinct from every moved sentinel.
	for _, other := range []error{
		forge.ErrNotFound,
		forge.ErrForbidden,
		forge.ErrValidation,
		forge.ErrNotInstalled,
		forge.ErrPullRequestExists,
		forge.ErrMergeConflict,
		forge.ErrPullRequestCleanStatus,
		forge.ErrPullRequestNotMergeable,
	} {
		if errors.Is(other, forge.ErrUnsupported) {
			t.Errorf("ErrUnsupported collides with %v; it must be a distinct value", other)
		}
	}
}

func TestRepoRef_StringIgnoresIDAndHost(t *testing.T) {
	for _, tc := range []struct {
		name string
		ref  forge.RepoRef
		wire string
	}{
		{"legacy", forge.RepoRef{Owner: "Org", Name: "Repo"}, `{"Owner":"Org","Name":"Repo"}`},
		{"identity", githubclient.RepoRef{Owner: "Org", Name: "Repo", ID: "202", Host: "forge.example:8443"}, `{"Owner":"Org","Name":"Repo","ID":"202","Host":"forge.example:8443"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.ref.String(); got != "Org/Repo" {
				t.Fatalf("name=%q; update forge and githubclient READMEs and ADR-105 D1", got)
			}
			if b, err := json.Marshal(tc.ref); err != nil || string(b) != tc.wire {
				t.Fatalf("wire=%s err=%v; check forge/README.md and githubclient/README.md", b, err)
			}
		})
	}
}

func TestComparePatchResult_FilesComplete(t *testing.T) {
	var result forge.ComparePatchResult
	if result.FilesComplete {
		t.Fatal("zero-value comparison must leave file coverage unknown")
	}
	result = assignIdentical[forge.ComparePatchResult](t, githubclient.ComparePatchResult{FilesComplete: true})
	if !result.FilesComplete {
		t.Fatal("GitHub alias lost FilesComplete")
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "FilesComplete") {
		t.Errorf("internal FilesComplete leaked into JSON: %s", data)
	}
}

// TestMovedTypesAreIdenticalAcrossSpellings pins the alias posture at
// the type level: an alias is the SAME type, so a value built under one
// spelling must be assignable to a variable of the other with no
// conversion. If githubclient ever redefined these as distinct named
// types, these assignments would stop compiling — the test is a
// compile-time contract that also runs.
func TestMovedTypesAreIdenticalAcrossSpellings(t *testing.T) {
	// assignIdentical asserts, at compile time, that a value produced
	// under the githubclient spelling is assignable to the forge type T
	// with no conversion — which holds iff the two are the SAME type
	// (an alias), not merely convertible. It returns the value so
	// callers can also assert on it at runtime.
	repo := assignIdentical[forge.RepoRef](t, githubclient.RepoRef{Owner: "o", Name: "n"})
	if repo.String() != "o/n" {
		t.Errorf("RepoRef.String() = %q, want %q", repo.String(), "o/n")
	}

	pr := assignIdentical[forge.PullRequest](t, githubclient.PullRequest{Number: 7})
	if pr.Number != 7 {
		t.Errorf("PullRequest.Number = %d, want 7", pr.Number)
	}

	// Enum constants are the same value across spellings.
	method := assignIdentical[forge.MergeMethod](t, githubclient.MergeMethodSquash)
	if method != forge.MergeMethodSquash {
		t.Errorf("MergeMethodSquash mismatch across spellings")
	}
	status := assignIdentical[forge.CheckRunStatus](t, githubclient.CheckRunStatusCompleted)
	if status != forge.CheckRunStatusCompleted {
		t.Errorf("CheckRunStatusCompleted mismatch across spellings")
	}

	// The remaining moved vocabulary is assignable across spellings.
	assignIdentical[forge.Repository](t, githubclient.Repository{})
	assignIdentical[forge.GitCommit](t, githubclient.GitCommit{})
	assignIdentical[forge.TreeEntry](t, githubclient.TreeEntry{})
	assignIdentical[forge.PullRequestRef](t, githubclient.PullRequestRef{})
	assignIdentical[forge.BranchProtection](t, githubclient.BranchProtection{})
	assignIdentical[forge.RulesetRequiredCheck](t, githubclient.RulesetRequiredCheck{})
	assignIdentical[forge.ComparePatchFile](t, githubclient.ComparePatchFile{})
	assignIdentical[forge.ComparePatchResult](t, githubclient.ComparePatchResult{})
	assignIdentical[forge.CreateCheckRunParams](t, githubclient.CreateCheckRunParams{})
	assignIdentical[forge.CreateCheckRunResult](t, githubclient.CreateCheckRunResult{})
	assignIdentical[forge.CheckRunConclusion](t, githubclient.CheckRunConclusionSuccess)
}

// assignIdentical returns v typed as T. Because T is the forge spelling
// and v is the githubclient spelling, this compiles ONLY when the two
// name the same type — the alias contract. A distinct named type on
// either side would make the call a type error.
func assignIdentical[T any](t *testing.T, v T) T {
	t.Helper()
	return v
}

// TestMergeMethodSentinelsDistinct pins the two E93.2 / #4658 merge-method
// sentinels: distinct from each other, from ErrUnsupported and from every
// moved sentinel, and matchable through a wrap.
func TestMergeMethodSentinelsDistinct(t *testing.T) {
	for _, s := range []error{forge.ErrMergeMethodNotAllowed, forge.ErrMergeMethodUnsupported} {
		if !errors.Is(fmt.Errorf("ctx: %w", s), s) {
			t.Errorf("wrap(%v) not matchable", s)
		}
		for _, other := range []error{
			forge.ErrNotFound, forge.ErrForbidden, forge.ErrValidation, forge.ErrNotInstalled,
			forge.ErrPullRequestExists, forge.ErrMergeConflict, forge.ErrPullRequestCleanStatus,
			forge.ErrPullRequestUnstableStatus, forge.ErrPullRequestNotMergeable, forge.ErrUnsupported,
		} {
			if errors.Is(s, other) || errors.Is(other, s) {
				t.Errorf("%v collides with %v", s, other)
			}
		}
	}
	if errors.Is(forge.ErrMergeMethodNotAllowed, forge.ErrMergeMethodUnsupported) {
		t.Error("ErrMergeMethodNotAllowed collides with ErrMergeMethodUnsupported")
	}
}

func TestMergeMethodFromDeclaration(t *testing.T) {
	for decl, want := range map[string]forge.MergeMethod{
		"squash": forge.MergeMethodSquash,
		"merge":  forge.MergeMethodMerge,
		"rebase": forge.MergeMethodRebase,
	} {
		got, err := forge.MergeMethodFromDeclaration(decl)
		if err != nil || got != want {
			t.Errorf("MergeMethodFromDeclaration(%q) = %q, %v; want %q", decl, got, err, want)
		}
		if name := forge.MergeMethodName(got); name != decl {
			t.Errorf("MergeMethodName(%q) = %q, want %q", got, name, decl)
		}
	}
	for _, bad := range []string{"", "SQUASH", "fast_forward", "squash "} {
		if got, err := forge.MergeMethodFromDeclaration(bad); err == nil {
			t.Errorf("MergeMethodFromDeclaration(%q) = %q, nil; want an error", bad, got)
		}
	}
	if name := forge.MergeMethodName("FAST_FORWARD"); name != "" {
		t.Errorf("MergeMethodName(unknown) = %q, want empty", name)
	}
}

func TestAllowedMergeMethods_AllowsAndNames(t *testing.T) {
	all := forge.AllowedMergeMethods{Squash: true, Merge: true, Rebase: true}
	for _, m := range []forge.MergeMethod{forge.MergeMethodSquash, forge.MergeMethodMerge, forge.MergeMethodRebase} {
		if !all.Allows(m) {
			t.Errorf("all.Allows(%s) = false", m)
		}
		if (forge.AllowedMergeMethods{}).Allows(m) {
			t.Errorf("none.Allows(%s) = true", m)
		}
	}
	if all.Allows("FAST_FORWARD") {
		t.Error("an unknown method must not be allowed")
	}
	cases := []struct {
		a    forge.AllowedMergeMethods
		want []string
	}{
		{forge.AllowedMergeMethods{}, []string{}},
		{all, []string{"squash", "merge", "rebase"}},
		{forge.AllowedMergeMethods{Rebase: true, Squash: true}, []string{"squash", "rebase"}},
		{forge.AllowedMergeMethods{Merge: true}, []string{"merge"}},
	}
	for _, tc := range cases {
		got := tc.a.Names()
		if got == nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%+v.Names() = %#v, want %#v", tc.a, got, tc.want)
		}
	}
}

// TestMergeMethodsForFamily pins every row of the static per-family table:
// GitLab has no per-request rebase; GitHub and an unknown family allow all
// three.
func TestMergeMethodsForFamily(t *testing.T) {
	cases := []struct {
		family string
		want   forge.AllowedMergeMethods
	}{
		{"github", forge.AllowedMergeMethods{Squash: true, Merge: true, Rebase: true}},
		{"gitlab", forge.AllowedMergeMethods{Squash: true, Merge: true}},
		{"bitbucket", forge.AllowedMergeMethods{Squash: true, Merge: true, Rebase: true}},
		{"", forge.AllowedMergeMethods{Squash: true, Merge: true, Rebase: true}},
	}
	for _, tc := range cases {
		if got := forge.MergeMethodsForFamily(tc.family); got != tc.want {
			t.Errorf("MergeMethodsForFamily(%q) = %+v, want %+v", tc.family, got, tc.want)
		}
	}
	if forge.MergeMethodsForFamily("gitlab").Allows(forge.MergeMethodRebase) {
		t.Error("gitlab must not allow a per-request rebase")
	}
}

func TestFamilyOfInstallationRef(t *testing.T) {
	ref := func(s string) *string { return &s }
	cases := []struct {
		name string
		ref  *string
		want string
	}{
		{"nil", nil, "github"},
		{"empty", ref(""), "github"},
		{"bare decimal", ref("12345"), "github"},
		{"github scheme", ref("github:9"), "github"},
		{"gitlab scheme", ref("gitlab:7"), "gitlab"},
		{"empty scheme", ref(":7"), ""},
	}
	for _, tc := range cases {
		if got := forge.FamilyOfInstallationRef(tc.ref); got != tc.want {
			t.Errorf("%s: FamilyOfInstallationRef = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestNotMergeReadyError_IdentityAndMessage pins the #4676 pinned-dispatch
// refusal: the sentinel is distinct from every other forge sentinel (in
// particular never ErrValidation / ErrPullRequestNotMergeable, so merge-method
// attribution never fires on it), the typed error unwraps to it, is matchable
// with errors.As through a wrap, and its message names the state, the head
// and the conflict.
func TestNotMergeReadyError_IdentityAndMessage(t *testing.T) {
	if errors.Unwrap(forge.ErrPullRequestNotMergeReady) != nil {
		t.Fatal("ErrPullRequestNotMergeReady must not wrap another error")
	}
	for _, other := range []error{
		forge.ErrNotFound, forge.ErrForbidden, forge.ErrValidation, forge.ErrNotInstalled,
		forge.ErrPullRequestExists, forge.ErrMergeConflict, forge.ErrPullRequestCleanStatus,
		forge.ErrPullRequestUnstableStatus, forge.ErrPullRequestNotMergeable, forge.ErrUnsupported,
		forge.ErrMergeMethodNotAllowed, forge.ErrMergeMethodUnsupported,
	} {
		if errors.Is(other, forge.ErrPullRequestNotMergeReady) {
			t.Errorf("ErrPullRequestNotMergeReady collides with %v", other)
		}
	}
	err := fmt.Errorf("dispatch: %w", &forge.NotMergeReadyError{MergeableState: "blocked", ExpectedHeadSHA: "h1"})
	if !errors.Is(err, forge.ErrPullRequestNotMergeReady) {
		t.Fatal("wrapped *NotMergeReadyError does not unwrap to ErrPullRequestNotMergeReady")
	}
	if errors.Is(err, forge.ErrValidation) || errors.Is(err, forge.ErrPullRequestNotMergeable) {
		t.Fatal("*NotMergeReadyError must not wrap ErrValidation or ErrPullRequestNotMergeable")
	}
	var nmr *forge.NotMergeReadyError
	if !errors.As(err, &nmr) || nmr.MergeableState != "blocked" || nmr.ExpectedHeadSHA != "h1" {
		t.Fatalf("errors.As = %+v", nmr)
	}
	for _, tc := range []struct {
		e        forge.NotMergeReadyError
		contains []string
		absent   string
	}{
		{forge.NotMergeReadyError{MergeableState: "draft", ExpectedHeadSHA: "abc"}, []string{"draft", "abc"}, "conflict"},
		{forge.NotMergeReadyError{ExpectedHeadSHA: "abc"}, []string{"unknown", "abc"}, "conflict"},
		{forge.NotMergeReadyError{MergeableState: "dirty", ExpectedHeadSHA: "abc", Conflicting: true}, []string{"dirty", "abc", "merge conflict"}, ""},
	} {
		msg := tc.e.Error()
		for _, want := range tc.contains {
			if !strings.Contains(msg, want) {
				t.Errorf("Error() = %q, want it to contain %q", msg, want)
			}
		}
		if tc.absent != "" && strings.Contains(msg, tc.absent) {
			t.Errorf("Error() = %q, must not contain %q", msg, tc.absent)
		}
	}
}

// TestPullRequestConflicting pins the ONE shared conflict predicate (#3109,
// #4676): dirty, or mergeable=false with any state; never a nil mergeable.
func TestPullRequestConflicting(t *testing.T) {
	f, tr := false, true
	for _, tc := range []struct {
		name      string
		state     string
		mergeable *bool
		want      bool
	}{
		{"dirty", "dirty", nil, true},
		{"dirty_mergeable_true", "dirty", &tr, true},
		{"mergeable_false_other_state", "blocked", &f, true},
		{"mergeable_false_clean", "clean", &f, true},
		{"clean", "clean", &tr, false},
		{"nil_mergeable_blocked", "blocked", nil, false},
		{"empty", "", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := forge.PullRequestConflicting(tc.state, tc.mergeable); got != tc.want {
				t.Errorf("PullRequestConflicting(%q, %v) = %v, want %v", tc.state, tc.mergeable, got, tc.want)
			}
		})
	}
}
