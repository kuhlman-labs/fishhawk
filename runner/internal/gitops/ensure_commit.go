package gitops

import (
	"context"
	"fmt"
)

// EnsureCommit makes the commit named by sha present in repoDir's object
// store, fetching it BY OBJECT ID from the named remote (defaulting to
// DefaultRemote) only when it is absent. The merge-train candidate pass
// (ADR-150 D3, #5647) uses it to make the diff base C(k-1) resolvable before
// the committed-tree gate measures the candidate against it.
//
// sha must be a full lowercase hexadecimal object id (40 or 64 characters,
// fullObjectID). Anything else, including a ref name, an abbreviated id or an
// option-shaped value, is refused BEFORE any git runs, so it can never be
// re-resolved to another commit or be read by git as an option.
//
// It probes `cat-file -e <sha>^{commit}` and returns nil when the commit is
// already present, running no fetch. Otherwise it runs
// `git -c protocol.version=2 fetch --quiet --no-tags --no-write-fetch-head
// <remote> <sha>`: protocol v2 is pinned because a v2 `want <oid>` is not
// limited to advertised refs. It then re-probes, and returns a wrapped error
// when the fetch fails or the commit is still absent. Nothing is written to a
// ref or to FETCH_HEAD.
//
// Auth mirrors FetchBaseTip: when pushToken is supplied and the remote is
// http(s), the fetch authenticates per-invocation via AuthEnvForRemote's
// env-scoped fresh-token entries; an empty pushToken, a non-http remote or an
// unresolvable remote falls back to ambient auth.
func EnsureCommit(ctx context.Context, repoDir, remote, sha, pushToken string) error {
	if !fullObjectID(sha) {
		return fmt.Errorf("gitops: ensure commit: %q is not a full lowercase hex object id", sha)
	}
	remote = orDefault(remote, DefaultRemote)
	p := &Pusher{}
	if commitPresent(ctx, p, repoDir, sha) {
		return nil
	}
	authEnv := AuthEnvForRemote(ctx, repoDir, remote, pushToken)
	if _, err := p.withPolicy(Transport).runOutEnv(ctx, repoDir, authEnv, "-c", "protocol.version=2", "fetch", "--quiet",
		"--no-tags", "--no-write-fetch-head", remote, sha); err != nil {
		return fmt.Errorf("gitops: ensure commit %s: fetch from %s: %w", sha, remote, err)
	}
	if !commitPresent(ctx, p, repoDir, sha) {
		return fmt.Errorf("gitops: ensure commit %s: still absent after fetching it from %s", sha, remote)
	}
	return nil
}

// commitPresent reports whether sha resolves to a commit in repoDir's object
// store. Any probe failure (absent, not a commit, git error) reads as absent.
func commitPresent(ctx context.Context, p *Pusher, repoDir, sha string) bool {
	_, code, err := p.probeOut(ctx, repoDir, "cat-file", "-e", sha+"^{commit}")
	return err == nil && code == 0
}
