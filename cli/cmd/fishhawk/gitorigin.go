package main

import (
	"net/netip"
	"net/url"
	"regexp"
	"strings"
)

// unrecognizedOrigin is what a message says in place of a git remote URL that
// gitOrigin refuses.
const unrecognizedOrigin = "unrecognized origin"

var (
	gitOriginHost    = regexp.MustCompile(`^[A-Za-z0-9_]([A-Za-z0-9._-]*[A-Za-z0-9_])?$`)
	gitOriginUser    = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	gitOriginSegment = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)
)

// gitOrigin splits a git remote URL into its host (without user, password or
// port) and repository path (owner/name, or a nested group path; one trailing
// ".git" removed). ok is false unless the WHOLE remote reads as exactly that:
// an https, http, ssh or git URL, or [user@]host:path, with no query, no
// fragment and only plain name characters in the path.
//
// The strictness is the point. A remote can carry a password, and a password
// holding ':', '/' or '@' moves where the host and the path seem to begin, so
// a lenient parse returns a piece of it as the "path". A secret used as a plain
// path segment (https://host/SECRET/owner/name) looks like a nested group and is
// NOT caught. Show a remote only
// through gitOrigin or describeGitOrigin, never the raw URL.
//
// This is a copy of redaction.GitOrigin: the CLI module is installed with `go
// install` and pins its in-repo dependencies by version, so it does not take the
// redaction module for this. testdata/wire/git_origins.json, which both tests
// read, keeps the two the same.
func gitOrigin(remote string) (host, path string, ok bool) {
	remote = strings.TrimSpace(remote)
	hostOK := false // an IPv6 literal, which only a URL can hold
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return "", "", false
		}
		switch strings.ToLower(u.Scheme) {
		case "https", "http", "ssh", "git", "git+ssh", "ssh+git":
		default:
			return "", "", false
		}
		host, path = u.Hostname(), u.Path
		if addr, err := netip.ParseAddr(host); err == nil && addr.Is6() && addr.Zone() == "" {
			hostOK = true
		}
	} else {
		before, after, found := strings.Cut(remote, ":")
		if !found {
			return "", "", false
		}
		host = before
		if user, h, hasUser := strings.Cut(before, "@"); hasUser {
			if !gitOriginUser.MatchString(user) {
				return "", "", false
			}
			host = h
		}
		path = after
	}
	path = strings.Trim(path, "/")
	path = strings.Trim(strings.TrimSuffix(path, ".git"), "/")
	segments := strings.Split(path, "/")
	if (!hostOK && !gitOriginHost.MatchString(host)) || len(segments) < 2 {
		return "", "", false
	}
	for _, s := range segments {
		if s == "." || s == ".." || !gitOriginSegment.MatchString(s) {
			return "", "", false
		}
	}
	return host, path, true
}

// describeGitOrigin names a git remote for a message: "host/owner/name", or
// unrecognizedOrigin when gitOrigin refuses it.
func describeGitOrigin(remote string) string {
	host, path, ok := gitOrigin(remote)
	if !ok {
		return unrecognizedOrigin
	}
	return host + "/" + path
}
