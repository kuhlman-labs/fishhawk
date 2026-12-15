// Package adrclause checks portable, offline ADR clause declarations.
package adrclause

import (
	"bytes"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// SchemaVersion is the standalone declaration format.
const SchemaVersion = "adr-clauses-v1"

// Declaration holds one record's inventory and its exact approval preimage.
type Declaration struct {
	SchemaVersion string         `json:"schema_version"`
	ADRID         string         `json:"adr_id"`
	Scope         []string       `json:"scope"`
	Clauses       []Clause       `json:"clauses"`
	Relationships []Relationship `json:"relationships"`
	Exclusions    []string       `json:"exclusions"`
	Deviations    []Deviation    `json:"deviations"`
	Raw           []byte         `json:"-"`
}

// Clause selects a verbatim rule, condition or exception.
type Clause struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"`
	Paths       []string `json:"paths"`
	HeadingPath []string `json:"heading_path"`
	Quote       string   `json:"quote"`
	Qualifies   []string `json:"qualifies"`
}

// Relationship declares a directed clause reference once, at its source.
type Relationship struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	From string `json:"from"`
	To   string `json:"to"`
}

// Deviation names a check, never its result.
type Deviation struct {
	ID           string   `json:"id"`
	Affected     []string `json:"affected"`
	OwnerIssue   int64    `json:"owner_issue"`
	ClosureCheck string   `json:"closure_check"`
}

// Reason identifies the original cause even across a dependency cycle.
type Reason struct {
	Code, CauseID string
}

// ReasonSet deduplicates causes independently of traversal order.
type ReasonSet map[Reason]struct{}

// Markers keeps conflicting claims separate from missing evidence.
type Markers struct {
	Conflict, Incomplete ReasonSet
}

// Finding locates a diagnostic at a record, claim or field.
type Finding struct {
	RecordID, ClaimID, Field, Detail string
	Markers
}

// PathMatch reports positive scope, residual exclusion and matching clause IDs.
type PathMatch struct {
	InScope, Excluded bool
	Clauses           []string
}

var (
	recordIDPattern = regexp.MustCompile(`^ADR-[0-9]{3,}$`)
	claimIDPattern  = regexp.MustCompile(`^ADR-[0-9]{3,}\.[a-z0-9][a-z0-9-]*$`)
)

// ParseDeclaration checks a single declaration. Reference resolution, source
// agreement and approval each require evidence outside this document.
func ParseDeclaration(raw []byte) (*Declaration, error) {
	d := &Declaration{Raw: bytes.Clone(raw)}
	// v2 matches names exactly and rejects duplicate decoded keys, malformed
	// Unicode and trailing values. A missing or null slice stays nil, unlike [].
	if err := json.Unmarshal(d.Raw, d, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("declaration: %w", err)
	}
	if err := d.validate(); err != nil {
		return nil, fmt.Errorf("declaration %q: %w", d.ADRID, err)
	}
	return d, nil
}

func (d *Declaration) validate() error {
	switch {
	case d.SchemaVersion != SchemaVersion:
		return errors.New("schema_version must be " + SchemaVersion)
	case !recordIDPattern.MatchString(d.ADRID):
		return errors.New("invalid adr_id")
	case d.Scope == nil:
		return errors.New("scope must be an explicit array")
	case d.Clauses == nil:
		return errors.New("clauses must be an explicit array")
	case d.Relationships == nil:
		return errors.New("relationships must be an explicit array")
	case d.Exclusions == nil:
		return errors.New("exclusions must be an explicit array")
	case d.Deviations == nil:
		return errors.New("deviations must be an explicit array")
	case len(d.Scope) == 0 && (len(d.Exclusions) == 0 || len(d.Clauses)+len(d.Relationships)+len(d.Deviations) > 0):
		return errors.New("empty scope requires exclusions alone")
	}
	if err := validateGlobs("scope", d.Scope); err != nil {
		return err
	}
	if err := validateGlobs("exclusions", d.Exclusions); err != nil {
		return err
	}

	seen := make(map[string]bool)
	register := func(id string) error {
		if !d.local(id) {
			return fmt.Errorf("invalid or foreign id %q", id)
		}
		if seen[id] {
			return fmt.Errorf("duplicate id %q", id)
		}
		seen[id] = true
		return nil
	}
	for _, c := range d.Clauses {
		if err := register(c.ID); err != nil {
			return err
		}
		if err := d.validateClause(c); err != nil {
			return fmt.Errorf("%s: %w", c.ID, err)
		}
	}
	for _, r := range d.Relationships {
		if err := register(r.ID); err != nil {
			return err
		}
		switch {
		case r.Kind != "amends" && r.Kind != "supersedes" && r.Kind != "incorporates":
			return fmt.Errorf("%s: invalid relationship kind", r.ID)
		case !d.local(r.From):
			return fmt.Errorf("%s: from must be a local clause ID", r.ID)
		case !claimIDPattern.MatchString(r.To):
			return fmt.Errorf("%s: invalid to ID", r.ID)
		}
	}
	for _, v := range d.Deviations {
		if err := register(v.ID); err != nil {
			return err
		}
		switch {
		case len(v.Affected) == 0:
			return fmt.Errorf("%s: affected must name at least one clause", v.ID)
		case v.OwnerIssue <= 0:
			return fmt.Errorf("%s: owner_issue must be positive", v.ID)
		case !validText(v.ClosureCheck):
			return fmt.Errorf("%s: invalid closure_check", v.ID)
		}
		for _, id := range v.Affected {
			if !claimIDPattern.MatchString(id) {
				return fmt.Errorf("%s: invalid affected ID %q", v.ID, id)
			}
		}
	}
	return nil
}

func (d *Declaration) local(id string) bool {
	return claimIDPattern.MatchString(id) && strings.HasPrefix(id, d.ADRID+".")
}

func (d *Declaration) validateClause(c Clause) error {
	switch {
	case c.Kind != "rule" && c.Kind != "condition" && c.Kind != "exception":
		return errors.New("invalid clause kind")
	case c.Qualifies == nil || (c.Kind == "rule") != (len(c.Qualifies) == 0):
		return errors.New("qualifies must be an explicit array, empty only for rules")
	case len(c.HeadingPath) == 0:
		return errors.New("empty heading_path")
	case !validText(c.Quote):
		return errors.New("invalid quote")
	case len(c.Paths) == 0:
		return errors.New("empty paths")
	}
	for _, id := range c.Qualifies {
		if !d.local(id) {
			return fmt.Errorf("qualifies must name local rules, got %q", id)
		}
	}
	for _, heading := range c.HeadingPath {
		if !validText(heading) {
			return errors.New("invalid heading_path component")
		}
	}
	return validateGlobs("paths", c.Paths)
}

func validText(s string) bool {
	return strings.TrimSpace(s) != "" && !strings.ContainsRune(s, utf8.RuneError)
}

func validateGlobs(field string, globs []string) error {
	if len(globs) == 0 {
		return nil
	}
	for _, glob := range globs {
		if strings.ContainsRune(glob, utf8.RuneError) {
			return fmt.Errorf("%s: invalid replacement character", field)
		}
	}
	return (spec.Predicate{Paths: globs}).Validate(field)
}

// Match intersects scope and each clause on the same concrete path.
// An exclusion can only account for paths outside positive scope.
func (d *Declaration) Match(path string) (PathMatch, error) {
	change := spec.Change{Paths: []string{path}}
	match := func(globs []string) (bool, error) {
		if len(globs) == 0 {
			return false, nil
		}
		return (spec.Predicate{Paths: globs}).Match(change)
	}
	positive, err := match(d.Scope)
	if err != nil {
		return PathMatch{}, err
	}
	if !positive {
		excluded, err := match(d.Exclusions)
		return PathMatch{Excluded: excluded}, err
	}
	result := PathMatch{InScope: true}
	for _, c := range d.Clauses {
		ok, err := match(c.Paths)
		if err != nil {
			return PathMatch{}, err
		}
		if ok {
			result.Clauses = append(result.Clauses, c.ID)
		}
	}
	return result, nil
}
