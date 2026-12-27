// Package adrratify defines the inert, byte-exact ADR ratification format.
// It neither authenticates a subject nor grants or applies an approval.
package adrratify

import (
	"encoding/base64"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const statementHeader = "fishhawk-adr-ratification v2"

// ErrLegacyStatement rejects every header other than v2, including v1.
var ErrLegacyStatement = errors.New("expected " + statementHeader)

// FieldError identifies a structural or value error without echoing input.
type FieldError struct {
	Field  string
	Reason string
}

func (e *FieldError) Error() string {
	return e.Field + ": " + e.Reason
}

// Statement holds the issued spellings, including the caller's approvals
// digest and the exact nonce and expiry. Only PriorFinalBodySHA256 is optional.
type Statement struct {
	Account              string
	Forge                string
	ForgeRepoID          string
	Repo                 string
	Issue                string
	ADR                  string
	Verdict              string
	Subject              string
	SubjectID            string
	ApprovalsSHA256      string
	BaseBodySHA256       string
	FinalBodySHA256      string
	PriorFinalBodySHA256 *string
	Date                 string
	Nonce                string
	Expires              string
}

// Editorial reports presence of the prior digest, irrespective of hash equality.
func (s Statement) Editorial() bool { return s.PriorFinalBodySHA256 != nil }

type statementField struct {
	key   string
	value *string
}

// Both directions use this order. A nil prior is absent, never an empty line.
func (s *Statement) fields() []statementField {
	return []statementField{
		{"account", &s.Account},
		{"forge", &s.Forge},
		{"forge_repo_id", &s.ForgeRepoID},
		{"repo", &s.Repo},
		{"issue", &s.Issue},
		{"adr", &s.ADR},
		{"verdict", &s.Verdict},
		{"subject", &s.Subject},
		{"subject_id", &s.SubjectID},
		{"approvals_sha256", &s.ApprovalsSHA256},
		{"base_body_sha256", &s.BaseBodySHA256},
		{"final_body_sha256", &s.FinalBodySHA256},
		{"prior_final_body_sha256", s.PriorFinalBodySHA256},
		{"date", &s.Date},
		{"nonce", &s.Nonce},
		{"expires", &s.Expires},
	}
}

// Canonical validates and encodes s as UTF-8 v2 with exactly one final LF.
// On failure it returns no bytes and a *FieldError.
func (s Statement) Canonical() ([]byte, error) {
	var b strings.Builder
	b.WriteString(statementHeader + "\n")
	for _, f := range s.fields() {
		if f.value == nil {
			continue
		}
		value := *f.value
		if reason := s.invalidValue(f.key, value); reason != "" {
			return nil, &FieldError{f.key, reason}
		}
		b.WriteString(f.key + ": " + value + "\n")
	}
	return []byte(b.String()), nil
}

// Parse checks the header and complete layout before validating values.
// It returns a zero Statement on ErrLegacyStatement or *FieldError.
func Parse(data []byte) (Statement, error) {
	raw := string(data)
	header, rest, _ := strings.Cut(raw, "\n")
	if strings.TrimSuffix(header, "\r") != statementHeader {
		return Statement{}, ErrLegacyStatement
	}
	if strings.Contains(raw, "\r") {
		return Statement{}, &FieldError{"statement", "carriage_return"}
	}

	s := Statement{PriorFinalBodySHA256: new(string)}
	for _, f := range s.fields() {
		if f.key == "prior_final_body_sha256" && !strings.HasPrefix(rest, f.key+":") {
			s.PriorFinalBodySHA256 = nil
			continue
		}
		line, tail, terminated := strings.Cut(rest, "\n")
		if !terminated {
			return Statement{}, &FieldError{f.key, "missing_line_or_lf"}
		}
		value, ok := strings.CutPrefix(line, f.key+": ")
		if !ok || strings.HasPrefix(value, " ") {
			return Statement{}, &FieldError{f.key, "expected_field"}
		}
		*f.value = value
		rest = tail
	}
	if rest != "" {
		return Statement{}, &FieldError{"statement", "extra_line"}
	}
	encoded, err := s.Canonical()
	if err != nil {
		return Statement{}, err
	}
	// Backstop against future normalization of issued spellings.
	if string(encoded) != raw {
		return Statement{}, &FieldError{"statement", "noncanonical"}
	}
	return s, nil
}

var (
	accountUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	positiveID  = regexp.MustCompile(`^[1-9][0-9]*$`)
	adrID       = regexp.MustCompile(`^ADR-[0-9]{3,}$`)
	sha256Hex   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	hostLabel   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	utcTime     = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?(Z|\+00:00)$`)
)

func (s Statement) invalidValue(key, v string) string {
	switch {
	case v == "":
		return "empty"
	case !utf8.ValidString(v):
		return "invalid_utf8"
	case strings.Contains(v, "<!--"):
		return "comment"
	}
	for _, r := range v {
		if unicode.IsSpace(r) {
			return "whitespace"
		}
		if unsafeRune(r, false) {
			return "unsafe_rune"
		}
	}

	provider, host, qualified := strings.Cut(s.Forge, ":")
	switch key {
	case "account":
		if !accountUUID.MatchString(v) || v == "00000000-0000-0000-0000-000000000000" {
			return "invalid_uuid"
		}
	case "forge":
		if !qualified || (provider != "github" && provider != "gitlab") {
			return "invalid_provider"
		}
		if !supportedForgeHost(host) {
			return "unsupported_forge_host"
		}
	case "forge_repo_id", "issue", "subject_id":
		if !positiveID.MatchString(v) {
			return "invalid_decimal"
		}
	case "repo":
		parts := strings.Split(v, "/")
		if len(parts) < 2 || (provider == "github" && len(parts) != 2) {
			return "invalid_depth"
		}
		for _, part := range parts {
			if part == "" || part == "." || part == ".." {
				return "invalid_segment"
			}
		}
	case "adr":
		if !adrID.MatchString(v) {
			return "invalid_adr"
		}
	case "verdict":
		if v != "accept" && v != "reject" {
			return "invalid_verdict"
		}
	case "subject":
		prefix, login, _ := strings.Cut(v, ":")
		if prefix != provider || login == "" {
			return "invalid_subject"
		}
	case "approvals_sha256", "base_body_sha256", "final_body_sha256", "prior_final_body_sha256":
		if !sha256Hex.MatchString(v) {
			return "invalid_digest"
		}
		if key == "prior_final_body_sha256" && s.BaseBodySHA256 != s.FinalBodySHA256 {
			return "editorial_hash_mismatch"
		}
	case "date":
		if !validDate(v) {
			return "invalid_date"
		}
	case "nonce":
		encoding := base64.RawURLEncoding
		if strings.HasSuffix(v, "=") {
			encoding = base64.URLEncoding
		}
		if _, err := encoding.Strict().DecodeString(v); err != nil {
			return "invalid_nonce"
		}
	case "expires":
		// time.Parse alone accepts e.g. a comma fraction or one-digit hour.
		if _, err := time.Parse(time.RFC3339, v); err != nil || !utcTime.MatchString(v) {
			return "invalid_expiry"
		}
	}
	return ""
}

// Never normalize an authority (in particular, never discard a port).
func supportedForgeHost(host string) bool {
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if !hostLabel.MatchString(label) {
			return false
		}
	}
	return strings.Trim(labels[len(labels)-1], "0123456789") != ""
}

func validDate(date string) bool {
	parsed, err := time.Parse(time.DateOnly, date)
	return err == nil && parsed.Year() > 0
}

func unsafeRune(r rune, multiline bool) bool {
	if multiline && (r == '\n' || r == '\t') {
		return false
	}
	return unicode.In(r, unicode.Cc, unicode.Cf) || r == '\u2028' || r == '\u2029'
}
