package adrclause

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
)

// Catalog holds immutable preimages from one independent evidence snapshot.
type Catalog map[string]string

// UseClass compares one member with one pinned candidate.
type UseClass string

// Outcomes of binding comparison, independent of approval.
const (
	Exact            UseClass = "exact"
	Competitor       UseClass = "competitor"
	Stale            UseClass = "stale"
	IdentityMismatch UseClass = "identity_mismatch"
	Unrelated        UseClass = "unrelated"
	Unknown          UseClass = "unknown"
)

// DigestUse preserves both the object named by an act and the member it covers.
type DigestUse struct {
	EnclosingDigest, MemberDigest, Version string
	Statement
	Class   UseClass
	Reasons ReasonSet
}

const (
	manifestVersion    = "adr-clause-manifest-v1"
	maxManifestMembers = 64
)

func encodeManifest(members []string) (string, error) {
	if len(members) < 1 || len(members) > maxManifestMembers {
		return "", errors.New("manifest member count")
	}
	for i, d := range members {
		if !sha256Hex.MatchString(d) {
			return "", errors.New("invalid member digest")
		}
		if i > 0 && d <= members[i-1] {
			return "", errors.New("manifest order")
		}
	}
	return manifestVersion + "\n" + strings.Join(members, "\n") + "\n", nil
}

func decodeManifest(raw string) ([]string, error) {
	// Allow one version line and one overflow entry so excess members
	// trigger the count check without allocating a slice for every line.
	members := strings.SplitN(strings.TrimSuffix(raw, "\n"), "\n", maxManifestMembers+2)[1:]
	canonical, err := encodeManifest(members)
	if err != nil {
		return nil, err
	}
	if canonical != raw {
		return nil, errors.New("noncanonical manifest")
	}
	return members, nil
}

// Resolve once. Only the string verified here can reach either decoder.
func (c Catalog) preimage(digest string) (string, string) {
	raw, ok := c[digest]
	if !ok {
		return "", "missing_preimage"
	}
	if fmt.Sprintf("%x", sha256.Sum256([]byte(raw))) != digest {
		return "", "digest_mismatch"
	}
	return raw, ""
}

// Uses resolves an approval, withdrawal or either side of a replacement.
// A zero Version leaves the enclosing object unknown. In a verified manifest,
// even a missing member keeps its digest, position and enclosing identity.
func (c Catalog) Uses(digest string, repo Repository, r *Record) []DigestUse {
	unknown := func(code string) []DigestUse {
		return []DigestUse{{EnclosingDigest: digest, Class: Unknown, Reasons: ReasonSet{{code, digest}: {}}}}
	}
	raw, code := c.preimage(digest)
	if code != "" {
		return unknown(code)
	}
	if !strings.HasPrefix(raw, manifestVersion+"\n") {
		s, err := decodeStatement(raw)
		if err != nil {
			return unknown("invalid_statement")
		}
		u := DigestUse{EnclosingDigest: digest, MemberDigest: digest, Version: statementVersion, Statement: s}
		u.compare(repo, r)
		return []DigestUse{u}
	}
	members, err := decodeManifest(raw)
	if err != nil {
		return unknown("invalid_manifest")
	}
	uses := make([]DigestUse, len(members))
	for i, d := range members {
		u := &uses[i]
		*u = DigestUse{EnclosingDigest: digest, MemberDigest: d, Version: manifestVersion, Class: Unknown}
		member, reason := c.preimage(d)
		if reason != "" {
			u.Reasons = ReasonSet{{reason, d}: {}}
			continue
		}
		// Only statements may be members. Never recurse into another batch.
		s, err := decodeStatement(member)
		if err != nil {
			u.Reasons = ReasonSet{{"invalid_statement", d}: {}}
			continue
		}
		u.Statement = s
		u.compare(repo, r)
	}
	return uses
}

func (u *DigestUse) compare(repo Repository, r *Record) {
	set := func(class UseClass, code string) {
		u.Class = class
		u.Reasons = ReasonSet{{code, u.MemberDigest}: {}}
	}
	switch {
	case r != nil && u.ADRID != r.Index.ID:
		set(Unrelated, "other_adr")
	case repo.validate() != nil:
		set(Unknown, "unknown_repository")
	case u.Repository != repo:
		set(IdentityMismatch, "repository_mismatch")
	case r == nil || r.Source.State != Available:
		set(Unknown, "unknown_source")
	case u.Issue != r.Issue:
		set(IdentityMismatch, "issue_mismatch")
	case u.RegionSHA256 != r.RegionSHA256:
		set(Stale, "stale_region")
	case r.Declaration == nil:
		set(Unknown, "unknown_declaration")
	case u.DeclarationSHA256 != fmt.Sprintf("%x", sha256.Sum256(r.Declaration.Raw)):
		set(Competitor, "different_declaration")
	default:
		u.Class = Exact
	}
}
