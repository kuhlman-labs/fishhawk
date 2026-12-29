package spec

import (
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/bmatcuk/doublestar/v4"
)

const forgeWaitMessage = "forge_checks.wait must be a duration from 1m through 24h inclusive"

// Mirrored in cli/internal/spec. The schema has already checked the
// unsigned number/unit pairs. Bound each term before addition so even a
// repeated huge term cannot wrap the total back into range.
func validForgeWait(raw any) bool {
	root, _ := raw.(map[string]any)
	checks, _ := root["forge_checks"].(map[string]any)
	wait, present := checks["wait"].(string)
	if !present {
		return true
	}
	var total time.Duration
	for wait != "" {
		unit := strings.TrimLeft(wait, "0123456789")
		rest := strings.TrimLeftFunc(unit, unicode.IsLetter)
		part, err := time.ParseDuration(wait[:len(wait)-len(rest)])
		if err != nil || part > 24*time.Hour-total {
			return false
		}
		total += part
		wait = rest
	}
	return total >= time.Minute
}

// EffectiveWait returns the declared fallback delay or the D1 default.
func (f *ForgeChecks) EffectiveWait() time.Duration {
	if f == nil || f.Wait.Duration == 0 {
		return 15 * time.Minute
	}
	return f.Wait.Duration
}

// EffectiveMode reports the declaration alone, independent of eligibility
// and any future server policy.
func (f *ForgeChecks) EffectiveMode() string {
	if f != nil && f.Mode == "enforce" {
		return "enforce"
	}
	return "shadow"
}

// BuiltinForgeChecksDisqualifyingPaths returns a fresh copy of the D4 minimum.
func BuiltinForgeChecksDisqualifyingPaths() []string {
	return []string{".fishhawk/workflows.yaml", ".github/workflows/**", ".github/actions/**"}
}

// EffectiveDisqualifyingPaths adds declarations in order. Filtered jobs keep
// their paths separately. Matching against a diff belongs to #6029.
func (f *ForgeChecks) EffectiveDisqualifyingPaths() []string {
	out := BuiltinForgeChecksDisqualifyingPaths()
	if f == nil {
		return out
	}
	seen := make(map[string]bool, len(out)+len(f.DisqualifyingPaths))
	for _, p := range out {
		seen[p] = true
	}
	for _, p := range f.DisqualifyingPaths {
		if !seen[p] {
			out = append(out, p)
			seen[p] = true
		}
	}
	return out
}

var forgeAppSlug = regexp.MustCompile("^[a-zA-Z0-9]+(-[a-zA-Z0-9]+)*$")

func validForgeWorkflow(p string) bool {
	file, ok := strings.CutPrefix(p, ".github/workflows/")
	return ok && !strings.Contains(file, "/") && reviewConventionPathReason(p) == "" &&
		(path.Ext(file) == ".yml" || path.Ext(file) == ".yaml")
}

// Patterns are rooted at the repository. There is no subtraction syntax.
func validForgePaths(paths []string) bool {
	for _, p := range paths {
		if strings.TrimSpace(p) != p || strings.HasPrefix(p, "!") ||
			reviewConventionPathReason(p) != "" || !doublestar.ValidatePattern(p) {
			return false
		}
	}
	return true
}

// Eligible checks only the declaration. The first malformed member precedes
// any missing requirements. Reasons never include operator-supplied text.
func (f *ForgeChecks) Eligible() (bool, string) {
	if f == nil {
		return false, "forge_checks_undeclared"
	}
	seen := make(map[string]bool)
	addName := func(name string) bool {
		if name == "" || strings.TrimSpace(name) != name || strings.IndexFunc(name, unicode.IsControl) >= 0 || seen[name] {
			return false
		}
		seen[name] = true
		return true
	}
	for _, check := range f.Checks {
		if !addName(check.Name) || !forgeAppSlug.MatchString(check.App) || !validForgeWorkflow(check.Workflow) {
			return false, "declaration_invalid:checks"
		}
	}
	for _, name := range f.OutsideVerify {
		if !addName(name) {
			return false, "declaration_invalid:outside_verify"
		}
	}
	for _, job := range f.PathFilteredJobs {
		if !addName(job.Name) || len(job.Paths) == 0 || !validForgePaths(job.Paths) {
			return false, "declaration_invalid:path_filtered_jobs"
		}
	}
	if ref := f.PatchCoverageCheck; ref != nil && !slices.ContainsFunc(f.Checks, func(c ForgeCheck) bool {
		return c.Name == *ref
	}) {
		return false, "declaration_invalid:patch_coverage_check"
	}
	if !validForgePaths(f.DisqualifyingPaths) {
		return false, "declaration_invalid:disqualifying_paths"
	}
	if len(f.Checks) == 0 {
		return false, "checks_empty"
	}
	if f.TestedTree != "head_checkout" {
		return false, "tested_tree_undeclared"
	}
	a := f.Attestations
	if a == nil || !a.Coverage {
		return false, "attestation_missing:coverage"
	}
	if !a.CheckCredentials {
		return false, "attestation_missing:check_credentials"
	}
	if !a.TestedTree {
		return false, "attestation_missing:tested_tree"
	}
	return true, ""
}

// HasAttestedPatchCoverage reports declaration capability under #6171.
// It cannot establish D2(b) chain evidence or select a head.
func (f *ForgeChecks) HasAttestedPatchCoverage() bool {
	ok, _ := f.Eligible()
	return ok && f.PatchCoverageCheck != nil && f.Attestations.PatchCoverage
}
