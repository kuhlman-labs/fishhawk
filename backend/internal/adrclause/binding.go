package adrclause

import (
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Repository identifies a forge repository independently of its display name.
type Repository struct {
	Provider, Host, RepoID string
}

// BindingKey groups statements that compete for the same record region.
type BindingKey struct {
	Repository
	ADRID, Issue, RegionSHA256 string
}

// Statement binds one complete declaration to its source.
type Statement struct {
	BindingKey
	DeclarationSHA256 string
}

const statementVersion = "adr-clause-statement-v1"

var (
	providerID   = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
	repositoryID = regexp.MustCompile(`^[1-9][0-9]*$`)
	sha256Hex    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func (repo Repository) validate() error {
	if !providerID.MatchString(repo.Provider) {
		return errors.New("invalid provider")
	}
	u, err := url.Parse("https://" + repo.Host)
	if err != nil || u.Host != repo.Host || u.Hostname() == "" ||
		strings.HasSuffix(repo.Host, ":") || !utf8.ValidString(repo.Host) || strings.ContainsFunc(repo.Host, unicode.IsSpace) {
		return errors.New("invalid host")
	}
	if port := u.Port(); port != "" {
		// Port returns decimal digits. A leading zero also excludes port 0.
		if _, err := strconv.ParseUint(port, 10, 16); err != nil || port[0] == '0' {
			return errors.New("invalid host")
		}
	}
	if !repositoryID.MatchString(repo.RepoID) {
		return errors.New("invalid repo_id")
	}
	return nil
}

func encodeStatement(s Statement) (string, error) {
	if err := s.validate(); err != nil {
		return "", err
	}
	path, sameHost := strings.CutPrefix(s.Issue, "https://"+s.Host)
	_, err := url.ParseRequestURI(s.Issue)
	switch {
	case !recordIDPattern.MatchString(s.ADRID):
		return "", errors.New("invalid adr_id")
	case !sameHost || err != nil || !utf8.ValidString(s.Issue) ||
		strings.ContainsFunc(s.Issue, unicode.IsSpace) || !issuePath.MatchString(path):
		return "", errors.New("invalid issue")
	case !sha256Hex.MatchString(s.RegionSHA256):
		return "", errors.New("invalid region_sha256")
	case !sha256Hex.MatchString(s.DeclarationSHA256):
		return "", errors.New("invalid declaration_sha256")
	}
	return statementVersion + "\nprovider=" + s.Provider + "\nhost=" + s.Host + "\nrepo_id=" + s.RepoID +
		"\nadr_id=" + s.ADRID + "\nissue=" + s.Issue + "\nregion_sha256=" + s.RegionSHA256 +
		"\ndeclaration_sha256=" + s.DeclarationSHA256 + "\n", nil
}

func decodeStatement(raw string) (Statement, error) {
	lines := strings.SplitN(raw, "\n", 10)
	if len(lines) != 9 {
		return Statement{}, errors.New("statement line count")
	}
	var s Statement
	for i, dst := range []*string{&s.Provider, &s.Host, &s.RepoID, &s.ADRID, &s.Issue, &s.RegionSHA256, &s.DeclarationSHA256} {
		_, *dst, _ = strings.Cut(lines[i+1], "=")
	}
	// Comparing the full encoding also checks the version, exact keys, order,
	// separators and final LF, without a second table of expected key names.
	canonical, err := encodeStatement(s)
	if err != nil {
		return Statement{}, err
	}
	if canonical != raw {
		return Statement{}, errors.New("noncanonical statement")
	}
	return s, nil
}
