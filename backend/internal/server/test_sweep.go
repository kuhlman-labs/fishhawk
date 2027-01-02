package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/google/uuid"

	"github.com/kuhlman-labs/fishhawk/backend/internal/audit"
	"github.com/kuhlman-labs/fishhawk/backend/internal/forge"
	"github.com/kuhlman-labs/fishhawk/backend/internal/plan"
	"github.com/kuhlman-labs/fishhawk/backend/internal/prompt"
	"github.com/kuhlman-labs/fishhawk/backend/internal/spec"
)

// categoryPlanTestSweep is the audit-log category for the entry
// runTestSweep writes when it evaluates a plan's scope.files against the
// repository's existing *_test.go files (#942). Like plan_scope_precheck
// and plan_surface_sweep it is written even on a clean sweep (complete, empty
// Findings) so a reader can distinguish "checked and clean" from "never
// checked" (an older run predating this feature).
const categoryPlanTestSweep = "plan_test_sweep"

// Test-sweep rule identifiers (#942). Stable strings — they appear in
// audit payloads and the plan-review prompt's gate-evidence block.
const (
	// testSweepRuleStemSibling flags a scoped production dir/name.go whose
	// stem-sibling dir/name_test.go exists on the base ref but is absent
	// from scope.files (the #885 class: the plan scoped upload_test.go
	// while the changed behavior's tests live in upload_pullrequest_test.go
	// — here the inverse signal: the sibling that exists was not scoped).
	testSweepRuleStemSibling = "stem_sibling"
	// testSweepRuleNewTestInTestedPackage flags a scope.files CREATE of a
	// new *_test.go in a directory that already has existing *_test.go
	// files (the shared-harness class: lineage_test.go in #862, the
	// prEventsAuditRepo harness in #876 — a new test file in a tested
	// package usually extends an existing harness the plan must scope).
	testSweepRuleNewTestInTestedPackage = "new_test_in_tested_package"
	// testSweepRuleMigrationWalk flags a scoped migrations/*.sql whose
	// pinned migration-walk test (postgres_test.go, where a new migration
	// needs its own reversal test there) is absent from scope.files — the
	// #1031 class, missed by planners three times (migrations 0029/0030/0031).
	testSweepRuleMigrationWalk = "migration_walk"
	// testSweepRuleGeneratedSurface flags a scoped CANONICAL source whose
	// DERIVED files — a byte-exact generated site Reference region, or an
	// embedded schema/preset/fixture mirror — are absent from scope.files
	// (#3203). Unlike the three rules above the missing paths are not test
	// files: they are outputs a generator rewrites, so the finding also
	// names the Generator command that closes the gap.
	testSweepRuleGeneratedSurface = "generated_surface"
)

// testSweepPathTriggerRule is one row of the path-trigger rule table: a
// scoped path matching TriggerGlob (path.Match semantics; '*' does not
// cross '/') requires every RequiredPaths entry in scope.files. Rows are
// curated data, not matcher logic — the extension point for future
// pinned-test patterns ahead of the per-repo test_conventions config
// (#1004). RequiredPaths is a slice so a future row can require multiple
// paths per trigger (e.g. the deferred schema-sync pair rule). Evaluation
// is purely scope-set based: no dirListings consultation, so a required
// path is not verified to exist on the base ref — a moved required file
// yields at worst a stale advisory until its row is updated.
type testSweepPathTriggerRule struct {
	Rule          string
	TriggerGlob   string
	RequiredPaths []string
	// Generator, when set, names the command that rewrites RequiredPaths
	// from the trigger (#3203) — the generated_surface rows carry it so a
	// finding tells the planner what to RUN, not merely what to scope. It
	// is empty on the migration_walk row (whose required path is a
	// hand-written test), which keeps that row's finding and its rendered
	// prompt line byte-identical to the pre-#3203 output.
	Generator string
}

// Generator command names carried by the generated_surface rows (#3203).
// Stable strings: they appear in audit payloads, the plan-review prompt
// and the fishhawk_get_plan MCP surface.
const (
	testSweepGeneratorSiteReference = "scripts/gen-site-reference"
	testSweepGeneratorSyncSchemas   = "scripts/sync-schemas"
)

// testSweepPathTriggerRules is the curated rule table. The single
// migrations glob covers both .up.sql and .down.sql.
//
// The generated_surface rows below are a HAND-MAINTAINED MIRROR of two
// generators this package cannot import: cli/internal/docgen lives in the
// cli module (there is no cross-module import path from backend/) and
// scripts/sync-schemas is a shell script. Every row is derived from those
// sources — the docgen page/source constants (docgen.go pageFiles,
// spec_pages.go schemaV{0,1,2}Rel / planSchemaRel / example*Rel,
// openapi.go openapiRelPath, cli_page.go's cmdinfo inventory read) and
// scripts/sync-schemas' case arms and explicit cp lines — not from prose.
// TestGeneratedSurfaceRowsExistOnDisk os.Stats every trigger and required
// path so a RENAME on either side breaks loudly; it cannot catch a NEW
// canonical source added to a generator without a matching row here, so
// the table under-reports until updated. That residual is stated in
// backend/internal/server/README.md rather than papered over.
//
// Every trigger is a LITERAL path (path.Match on a literal is an exact
// match), so the required set is exact rather than glob-derived.
var testSweepPathTriggerRules = []testSweepPathTriggerRule{
	{
		Rule:          testSweepRuleMigrationWalk,
		TriggerGlob:   "backend/internal/postgres/migrations/*.sql",
		RequiredPaths: []string{"backend/internal/postgres/postgres_test.go"},
	},

	// --- scripts/gen-site-reference: canonical source -> generated site
	// Reference region (E12.4 / #2264). Sources: cli/internal/docgen.
	{
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/api/v0.openapi.yaml",
		RequiredPaths: []string{"site/src/content/docs/reference/api.md"},
		Generator:     testSweepGeneratorSiteReference,
	},
	{
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/spec/workflow-v0.schema.json",
		RequiredPaths: []string{"site/src/content/docs/reference/workflow-spec.md"},
		Generator:     testSweepGeneratorSiteReference,
	},
	{
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/spec/workflow-v1.schema.json",
		RequiredPaths: []string{"site/src/content/docs/reference/workflow-spec.md"},
		Generator:     testSweepGeneratorSiteReference,
	},
	{
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/spec/workflow-v2.schema.json",
		RequiredPaths: []string{"site/src/content/docs/reference/workflow-spec.md"},
		Generator:     testSweepGeneratorSiteReference,
	},
	{
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/spec/examples/workflow-v2-reuse.yaml",
		RequiredPaths: []string{"site/src/content/docs/reference/workflow-spec.md"},
		Generator:     testSweepGeneratorSiteReference,
	},
	{
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/spec/examples/workflow-v2-backlog-grooming.yaml",
		RequiredPaths: []string{"site/src/content/docs/reference/workflow-spec.md"},
		Generator:     testSweepGeneratorSiteReference,
	},
	{
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/spec/plan-standard-v1.schema.json",
		RequiredPaths: []string{"site/src/content/docs/reference/plan-schema.md"},
		Generator:     testSweepGeneratorSiteReference,
	},
	{
		// cmdinfo.go, not the whole cli/internal/cmdinfo directory:
		// cmdinfo_test.go holds no inventory and would draw a spurious
		// finding. A flag added in cli/cmd/fishhawk without a cmdinfo
		// update is caught by TestCLIFlagsMatchExecutableSurface instead.
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "cli/internal/cmdinfo/cmdinfo.go",
		RequiredPaths: []string{"site/src/content/docs/reference/cli.md"},
		Generator:     testSweepGeneratorSiteReference,
	},

	// --- scripts/sync-schemas: canonical docs/spec/ artifact -> embedded
	// mirrors. One row per case arm / explicit cp block of the script.
	{
		// plan-standard-*.schema.json case arm.
		Rule:        testSweepRuleGeneratedSurface,
		TriggerGlob: "docs/spec/plan-standard-v1.schema.json",
		RequiredPaths: []string{
			"backend/internal/plan/schemas/plan-standard-v1.schema.json",
			"runner/internal/plan/schemas/plan-standard-v1.schema.json",
		},
		Generator: testSweepGeneratorSyncSchemas,
	},
	{
		// clarification-request-*.schema.json case arm: backend only (the
		// runner handles the outcome semantically and embeds no copy).
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/spec/clarification-request-v1.schema.json",
		RequiredPaths: []string{"backend/internal/plan/schemas/clarification-request-v1.schema.json"},
		Generator:     testSweepGeneratorSyncSchemas,
	},
	{
		// crew-message-*.schema.json case arm (E77.1 / #3735): backend only —
		// the contract is backend-owned and neither the runner nor the CLI
		// reads or writes a crew message, so the arm routes exactly one mirror.
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/spec/crew-message-v1.schema.json",
		RequiredPaths: []string{"backend/internal/crewmessage/schemas/crew-message-v1.schema.json"},
		Generator:     testSweepGeneratorSyncSchemas,
	},
	{
		// specialist-job-*.schema.json case arm (ADR-097 D2 / #4300): backend
		// only — fishhawkd validates both the request and the runner's
		// completion; the runner's structs are pinned by the wirecontract
		// manifest and the shared golden, not an embedded copy.
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/spec/specialist-job-v1.schema.json",
		RequiredPaths: []string{"backend/internal/specialistjob/schemas/specialist-job-v1.schema.json"},
		Generator:     testSweepGeneratorSyncSchemas,
	},
	{
		// grooming-report-*.schema.json case arm: backend only.
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/spec/grooming-report-v1.schema.json",
		RequiredPaths: []string{"backend/internal/plan/schemas/grooming-report-v1.schema.json"},
		Generator:     testSweepGeneratorSyncSchemas,
	},
	{
		// upkeep-report-*.schema.json case arm (#3921): backend only.
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/spec/upkeep-report-v1.schema.json",
		RequiredPaths: []string{"backend/internal/plan/schemas/upkeep-report-v1.schema.json"},
		Generator:     testSweepGeneratorSyncSchemas,
	},
	{
		// comms-report-*.schema.json case arm (#4015): backend only.
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/spec/comms-report-v1.schema.json",
		RequiredPaths: []string{"backend/internal/plan/schemas/comms-report-v1.schema.json"},
		Generator:     testSweepGeneratorSyncSchemas,
	},
	{
		// workflow-v*.schema.json case arm, one row per shipped major.
		Rule:        testSweepRuleGeneratedSurface,
		TriggerGlob: "docs/spec/workflow-v0.schema.json",
		RequiredPaths: []string{
			"backend/internal/spec/schemas/workflow-v0.schema.json",
			"cli/internal/spec/schemas/workflow-v0.schema.json",
		},
		Generator: testSweepGeneratorSyncSchemas,
	},
	{
		Rule:        testSweepRuleGeneratedSurface,
		TriggerGlob: "docs/spec/workflow-v1.schema.json",
		RequiredPaths: []string{
			"backend/internal/spec/schemas/workflow-v1.schema.json",
			"cli/internal/spec/schemas/workflow-v1.schema.json",
		},
		Generator: testSweepGeneratorSyncSchemas,
	},
	{
		Rule:        testSweepRuleGeneratedSurface,
		TriggerGlob: "docs/spec/workflow-v2.schema.json",
		RequiredPaths: []string{
			"backend/internal/spec/schemas/workflow-v2.schema.json",
			"cli/internal/spec/schemas/workflow-v2.schema.json",
		},
		Generator: testSweepGeneratorSyncSchemas,
	},
	{
		// operator-role*.schema.json case arm (two canonical files).
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/spec/operator-role.schema.json",
		RequiredPaths: []string{"backend/internal/operatorrole/schemas/operator-role.schema.json"},
		Generator:     testSweepGeneratorSyncSchemas,
	},
	{
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/spec/operator-role-overlay.schema.json",
		RequiredPaths: []string{"backend/internal/operatorrole/schemas/operator-role-overlay.schema.json"},
		Generator:     testSweepGeneratorSyncSchemas,
	},
	{
		// watch-role*.schema.json case arm (ADR-151, #5719): the watch role
		// spec shares the operator role package's embed.
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/spec/watch-role.schema.json",
		RequiredPaths: []string{"backend/internal/operatorrole/schemas/watch-role.schema.json"},
		Generator:     testSweepGeneratorSyncSchemas,
	},
	{
		// work-management-v*.schema.json case arm: the CLI is a second
		// CONSUMER since E54.11 / #2801, so both mirrors are required.
		Rule:        testSweepRuleGeneratedSurface,
		TriggerGlob: "docs/spec/work-management-v0.schema.json",
		RequiredPaths: []string{
			"backend/internal/workmgmt/schemas/work-management-v0.schema.json",
			"cli/internal/spec/schemas/work-management-v0.schema.json",
		},
		Generator: testSweepGeneratorSyncSchemas,
	},
	{
		// Explicit cp: the shipped default operator role spec (ADR-040 D1).
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/spec/operator-role-default.yaml",
		RequiredPaths: []string{"backend/internal/operatorrole/defaults/operator-role-default.yaml"},
		Generator:     testSweepGeneratorSyncSchemas,
	},
	{
		// Explicit cp: the shipped default watch role spec (ADR-151, #5719).
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/spec/watch-role-default.yaml",
		RequiredPaths: []string{"backend/internal/operatorrole/defaults/watch-role-default.yaml"},
		Generator:     testSweepGeneratorSyncSchemas,
	},
	{
		// Explicit cp: the shipped default work-management conventions (#1005).
		Rule:          testSweepRuleGeneratedSurface,
		TriggerGlob:   "docs/spec/work-management-default.yaml",
		RequiredPaths: []string{"backend/internal/workmgmt/defaults/work-management-default.yaml"},
		Generator:     testSweepGeneratorSyncSchemas,
	},
	{
		// workflow-preset-*.yaml cp loop (ADR-048 / E29.1), one row per preset.
		Rule:        testSweepRuleGeneratedSurface,
		TriggerGlob: "docs/spec/workflow-preset-low.yaml",
		RequiredPaths: []string{
			"backend/internal/spec/presets/workflow-preset-low.yaml",
			"cli/internal/spec/presets/workflow-preset-low.yaml",
		},
		Generator: testSweepGeneratorSyncSchemas,
	},
	{
		Rule:        testSweepRuleGeneratedSurface,
		TriggerGlob: "docs/spec/workflow-preset-medium.yaml",
		RequiredPaths: []string{
			"backend/internal/spec/presets/workflow-preset-medium.yaml",
			"cli/internal/spec/presets/workflow-preset-medium.yaml",
		},
		Generator: testSweepGeneratorSyncSchemas,
	},
	{
		Rule:        testSweepRuleGeneratedSurface,
		TriggerGlob: "docs/spec/workflow-preset-high.yaml",
		RequiredPaths: []string{
			"backend/internal/spec/presets/workflow-preset-high.yaml",
			"cli/internal/spec/presets/workflow-preset-high.yaml",
		},
		Generator: testSweepGeneratorSyncSchemas,
	},
	{
		// Explicit cp: the shared path-predicate fixture corpus (E53.1 / #2224).
		Rule:        testSweepRuleGeneratedSurface,
		TriggerGlob: "docs/spec/predicate-fixtures.json",
		RequiredPaths: []string{
			"backend/internal/spec/testdata/predicate-fixtures.json",
			"cli/internal/spec/testdata/predicate-fixtures.json",
		},
		Generator: testSweepGeneratorSyncSchemas,
	},
	{
		// Explicit cp: the shared acceptance-verdict fixture corpus
		// (#2512 / E48.78) — note the runner mirror is under cmd/, not internal/.
		Rule:        testSweepRuleGeneratedSurface,
		TriggerGlob: "docs/spec/acceptance-verdict-fixtures.json",
		RequiredPaths: []string{
			"backend/internal/server/testdata/acceptance-verdict-fixtures.json",
			"runner/cmd/fishhawk-runner/testdata/acceptance-verdict-fixtures.json",
		},
		Generator: testSweepGeneratorSyncSchemas,
	},
	{
		// Explicit cp: the shared tier-expansion fixture corpus (E52.18 / #2341).
		Rule:        testSweepRuleGeneratedSurface,
		TriggerGlob: "docs/spec/tier-expansion-fixtures.json",
		RequiredPaths: []string{
			"backend/internal/spec/testdata/tier-expansion-fixtures.json",
			"cli/internal/spec/testdata/tier-expansion-fixtures.json",
		},
		Generator: testSweepGeneratorSyncSchemas,
	},
	{
		// Explicit cp: the shared review_conventions parity corpus
		// (ADR-068 / E55.2 / #2243).
		Rule:        testSweepRuleGeneratedSurface,
		TriggerGlob: "docs/spec/review-conventions-fixtures.json",
		RequiredPaths: []string{
			"backend/internal/spec/testdata/review-conventions-fixtures.json",
			"cli/internal/spec/testdata/review-conventions-fixtures.json",
		},
		Generator: testSweepGeneratorSyncSchemas,
	},
}

// testSweepMaxMissingTests caps the existing-test names a single rule-2
// finding carries; the remainder is reported via OmittedCount so
// test-heavy packages (backend/internal/server has ~40 *_test.go files)
// stay readable without losing the truncation signal.
const testSweepMaxMissingTests = 10

// testSweepMaxDirs caps the distinct directories runTestSweep lists via
// the Contents API per plan upload, bounding the network cost added to
// the upload path. Directories beyond the cap are WARN-skipped
// (fail-open: no finding, never a block).
//
// Counted AFTER candidate expansion (#1004): a data-driven convention
// with a parallel-tree candidate (e.g. tests/test_{name}.py,
// spec/{relpath}_spec.rb) points at directories other than the
// production file's own, so one production file can contribute several
// distinct directories. The cap is raised from the original Go-only 10
// to absorb that fan-out.
const testSweepMaxDirs = 20

// TestSweepFinding is one test-sweep result: the plan touches TriggerPath
// but omits existing test files (MissingTests) the named Rule associates
// with it. OmittedCount carries the number of additional existing test
// files truncated from MissingTests (rule 2's cap).
//
// SubPlanTitle attributes the finding to a decomposition sub-plan when the
// trigger came from that sub-plan's own scope.files rather than the flat
// parent scope (#1077). Empty for parent-scope findings.
// Generator, set only on generated_surface findings (#3203), names the
// command that regenerates or mirrors the MissingTests paths from
// TriggerPath. It is empty for the three test-file rules, which keeps
// their audit payload and rendered prompt line byte-identical.
type TestSweepFinding struct {
	Rule         string   `json:"rule"`
	TriggerPath  string   `json:"trigger_path"`
	MissingTests []string `json:"missing_tests"`
	OmittedCount int      `json:"omitted_count,omitempty"`
	SubPlanTitle string   `json:"sub_plan_title,omitempty"`
	Generator    string   `json:"generator,omitempty"`
}

// TestSweepPayload is the audit-payload shape for a plan_test_sweep
// entry (#942). Findings is marshalled as an empty array (not null) on a
// clean sweep, mirroring scope_precheck's "checked and clean vs never
// checked" rationale. ScannedFiles is the count of scope.files evaluated;
// ListedDirs is the count of directories successfully listed via the
// Contents API. Incomplete marks only the live-seat time cutoff, including
// when no directory finished. Ordinary listing failures retain their old shape.
type TestSweepPayload struct {
	Findings     []TestSweepFinding `json:"findings"`
	ScannedFiles int                `json:"scanned_files"`
	ListedDirs   int                `json:"listed_dirs"`
	Incomplete   bool               `json:"incomplete,omitempty"`
}

// testConvention is one effective test-location convention used by the
// sweep matcher: production files whose repo-relative path matches Match
// (doublestar glob, `**` crosses '/') are expected to have a test at one
// of Candidates (path templates with {dir}/{name}/{ext}/{relpath}). It
// is the in-package mirror of spec.TestConvention; effectiveTestConventions
// converts the declared spec entries and appends them to the defaults.
type testConvention struct {
	Match      string
	Candidates []string
}

// defaultTestConventions reproduces #1003's hardcoded behavior as data:
// the Go stem-sibling rule plus colocated TypeScript. They are ALWAYS in
// effect (declared conventions append, never replace), so a repo that
// declares only Python/Ruby keeps Go + colocated TS covered, and a spec
// carrying no test_conventions is byte-identical to the pre-#1004 sweep.
var defaultTestConventions = []testConvention{
	{Match: "**/*.go", Candidates: []string{"{dir}/{name}_test.go"}},
	{Match: "**/*.{ts,tsx}", Candidates: []string{
		"{dir}/{name}.test.{ext}",
		"{dir}/{name}.spec.{ext}",
		"{dir}/__tests__/{name}.test.{ext}",
	}},
}

// effectiveTestConventions returns the built-in defaults with the run's
// declared conventions appended. Declared entries are additive (never
// replace the defaults) per the #1004 product-design choice.
func effectiveTestConventions(declared []spec.TestConvention) []testConvention {
	out := make([]testConvention, 0, len(defaultTestConventions)+len(declared))
	out = append(out, defaultTestConventions...)
	for _, d := range declared {
		out = append(out, testConvention{Match: d.Match, Candidates: d.Candidates})
	}
	return out
}

// expandCandidate substitutes the candidate-template variables for a
// production-file path p and returns a slash-normalized candidate path:
//
//   - {dir}     → path.Dir(p)               (the production file's directory)
//   - {name}    → basename minus final ext  (e.g. "upload" for upload.go)
//   - {ext}     → final extension, no dot    (e.g. "tsx" for Foo.tsx)
//   - {relpath} → full path minus final ext  (e.g. "lib/foo/bar" for lib/foo/bar.rb)
func expandCandidate(tmpl, p string) string {
	p = filepath.ToSlash(p)
	base := path.Base(p)
	ext := path.Ext(base)
	r := strings.NewReplacer(
		"{dir}", path.Dir(p),
		"{name}", strings.TrimSuffix(base, ext),
		"{ext}", strings.TrimPrefix(ext, "."),
		"{relpath}", strings.TrimSuffix(p, ext),
	)
	return path.Clean(r.Replace(tmpl))
}

// testFileRecognizers derives, from every convention's candidate
// templates, a deduped sorted set of basename globs that recognize a
// test file. Each candidate's final path segment with {name}/{ext}/
// {relpath} replaced by '*' is the recognizer (e.g. {dir}/{name}_test.go
// → *_test.go; tests/test_{name}.py → test_*.py). Basename-level so it
// matches names within a directory listing.
func testFileRecognizers(conventions []testConvention) []string {
	set := map[string]bool{}
	r := strings.NewReplacer("{name}", "*", "{ext}", "*", "{relpath}", "*")
	for _, c := range conventions {
		for _, tmpl := range c.Candidates {
			set[r.Replace(path.Base(tmpl))] = true
		}
	}
	out := make([]string, 0, len(set))
	for g := range set {
		out = append(out, g)
	}
	sort.Strings(out)
	return out
}

// isTestFileBasename reports whether name (a directory-listing basename)
// matches any recognizer. doublestar.Match errors only on a malformed
// pattern; recognizers are derived from curated/validated templates, so
// a bad one simply never matches (fail-open).
func isTestFileBasename(recognizers []string, name string) bool {
	for _, g := range recognizers {
		if ok, _ := doublestar.Match(g, name); ok {
			return true
		}
	}
	return false
}

// dedupTestSweepFindings collapses findings sharing (rule, trigger path,
// sub-plan title, generator) to the first occurrence (#1004 amendment 2):
// an overlapping declared+default convention can otherwise double-report
// the same trigger. The candidate set is also deduped per production file
// (in the rule-1 loop) so MissingTests never lists a path twice.
//
// The generator is part of the key (#3203) because one canonical source
// legitimately feeds TWO generators — docs/spec/workflow-v2.schema.json
// is rendered into the site workflow-spec region by
// scripts/gen-site-reference AND mirrored into the two embedded schema
// copies by scripts/sync-schemas — so a (rule, trigger, sub) key would
// silently drop the second finding and hide half the gap. Adding it is
// inert for the three pre-existing rules, whose Generator is empty.
func dedupTestSweepFindings(findings []TestSweepFinding) []TestSweepFinding {
	if len(findings) < 2 {
		return findings
	}
	type key struct{ rule, trigger, sub, generator string }
	seen := make(map[key]bool, len(findings))
	out := findings[:0]
	for _, f := range findings {
		k := key{f.Rule, f.TriggerPath, f.SubPlanTitle, f.Generator}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, f)
	}
	return out
}

// evaluatePathTriggerRules is the pure, scope-set-only matcher for the
// testSweepPathTriggerRules table (extracted from evaluateTestSweep's inline
// loop in #3437). For each scoped path matching a row's trigger glob it reports
// the row's RequiredPaths absent from the scope set, carrying the row's
// Generator on generated_surface findings. It consults NEITHER dirListings nor
// the conventions — the triggers (migration .sql, the #3203 generated canonical
// sources) are not production source files — so it fires even when every
// directory listing failed open. path.Match errors only on a malformed pattern;
// the table is curated constants, so a bad row simply never matches (fail-open).
//
// evaluateTestSweep calls it and merges its output into the combined finding
// set; evaluateGeneratedSurfaceGate (#3437) calls it INDEPENDENTLY of
// runTestSweep's GitHub-client preconditions to drive the deterministic
// plan-gate refusal. The output is NOT deduped or sorted here — each caller
// owns that (evaluateTestSweep dedups+sorts the combined set; the gate keeps
// only generated_surface findings, subtracts exemptions, then dedups+sorts).
func evaluatePathTriggerRules(scopeFiles []plan.ScopeFile) []TestSweepFinding {
	scope := make(map[string]bool, len(scopeFiles))
	for _, f := range scopeFiles {
		scope[filepath.ToSlash(f.Path)] = true
	}
	var findings []TestSweepFinding
	for _, f := range scopeFiles {
		p := filepath.ToSlash(f.Path)
		for _, rule := range testSweepPathTriggerRules {
			if matched, _ := path.Match(rule.TriggerGlob, p); !matched {
				continue
			}
			var missing []string
			for _, req := range rule.RequiredPaths {
				if !scope[req] {
					missing = append(missing, req)
				}
			}
			if len(missing) > 0 {
				findings = append(findings, TestSweepFinding{
					Rule:         rule.Rule,
					TriggerPath:  p,
					MissingTests: missing,
					Generator:    rule.Generator,
				})
			}
		}
	}
	return findings
}

// generatedSurfaceRelationsForPrompt maps the generated_surface rows of the
// testSweepPathTriggerRules table into the prompt-package wire type so the
// plan-stage prompt handler can thread the derivative map into the plan prompt
// (#3437). The table stays the SINGLE SOURCE OF TRUTH — this accessor is a pure
// structural projection with no second copy of the coupling knowledge, so a
// row edit propagates to the prompt with no drift. Rows are emitted in table
// order, mirroring surfaceCouplingPatternsForPrompt. Called only from the
// StageTypePlan block of the two prompt handlers so the signed prompt and the
// render preview stay byte-identical.
func generatedSurfaceRelationsForPrompt() []prompt.GeneratedSurfaceRelation {
	var out []prompt.GeneratedSurfaceRelation
	for _, r := range testSweepPathTriggerRules {
		if r.Rule != testSweepRuleGeneratedSurface {
			continue
		}
		out = append(out, prompt.GeneratedSurfaceRelation{
			Trigger:     r.TriggerGlob,
			Derivatives: append([]string(nil), r.RequiredPaths...),
			Generator:   r.Generator,
		})
	}
	return out
}

// evaluateGeneratedSurfaceGate is the pure, scope-set-only evaluator behind the
// deterministic plan-gate generated-surface REFUSAL (#3437). It runs
// evaluatePathTriggerRules over the flat parent scope AND every decomposition
// sub-plan scope (tagging findings with the sub-plan title), keeps ONLY
// generated_surface findings, then subtracts every missing derivative for which
// the plan declares a surface_sweep_exemptions entry whose (pattern, sibling)
// equals (generator, derived path) — the escape hatch for an edit that
// genuinely leaves the derivative byte-identical, since scoping a file the
// implement pass never touches parks the scope-completeness gate. A finding
// whose every missing path is exempted is dropped; a partial exemption keeps
// the remainder. Output is deduped (rule, trigger, sub-plan, generator) and
// sorted (rule, trigger, generator, sub-plan) for determinism.
//
// It consults NO dirListings and NO GitHub client, so it is INDEPENDENT of
// runTestSweep's fail-open preconditions (nil GitHub client, no installation,
// failed listings): the refusal fires on the scope set alone. A nil plan
// demonstrates no scope and yields no findings.
func evaluateGeneratedSurfaceGate(p *plan.Plan) []TestSweepFinding {
	if p == nil {
		return nil
	}

	var findings []TestSweepFinding
	for _, f := range evaluatePathTriggerRules(p.Scope.Files) {
		if f.Rule == testSweepRuleGeneratedSurface {
			findings = append(findings, f)
		}
	}
	if p.Decomposition != nil {
		for _, sp := range p.Decomposition.SubPlans {
			if sp.Scope == nil {
				continue
			}
			for _, f := range evaluatePathTriggerRules(sp.Scope.Files) {
				if f.Rule != testSweepRuleGeneratedSurface {
					continue
				}
				f.SubPlanTitle = sp.Title
				findings = append(findings, f)
			}
		}
	}

	// Subtract exemptions: (pattern, sibling) == (generator, derived path).
	// toSlashPath normalizes a backslash-separated declared path so it still
	// matches the slash-form generator/derivative (mirrors the surface sweep).
	type exKey struct{ generator, path string }
	exempt := make(map[exKey]bool, len(p.SurfaceSweepExemptions))
	for _, e := range p.SurfaceSweepExemptions {
		exempt[exKey{toSlashPath(e.Pattern), toSlashPath(e.Sibling)}] = true
	}
	var kept []TestSweepFinding
	for _, f := range findings {
		var remaining []string
		for _, mp := range f.MissingTests {
			if exempt[exKey{f.Generator, toSlashPath(mp)}] {
				continue
			}
			remaining = append(remaining, mp)
		}
		if len(remaining) == 0 {
			continue
		}
		f.MissingTests = remaining
		kept = append(kept, f)
	}

	kept = dedupTestSweepFindings(kept)
	sort.Slice(kept, func(i, j int) bool {
		if kept[i].Rule != kept[j].Rule {
			return kept[i].Rule < kept[j].Rule
		}
		if kept[i].TriggerPath != kept[j].TriggerPath {
			return kept[i].TriggerPath < kept[j].TriggerPath
		}
		if kept[i].Generator != kept[j].Generator {
			return kept[i].Generator < kept[j].Generator
		}
		return kept[i].SubPlanTitle < kept[j].SubPlanTitle
	})
	return kept
}

// evaluateTestSweep is the pure matcher (#942, generalized to data-driven
// conventions in #1004). dirListings maps a slash-normalized directory
// path to the base names of the files that exist in it on the base ref; a
// directory absent from the map was not listed (skipped or failed open)
// and produces no findings. conventions are the effective conventions
// (built-in defaults ++ the run's declared entries). Three deterministic
// rules:
//
//   - stem-sibling: a scoped production file matching a convention's
//     `match` (and not itself a test file) whose expanded candidate test
//     exists in its directory listing and is not in scope. The rule id
//     stays stem_sibling for audit/prompt stability.
//   - new-test-in-tested-package: a scoped CREATE whose basename is a
//     recognized test file, in a directory whose listing already has
//     other recognized test files — those existing files (minus any
//     already in scope) are reported sorted, capped at
//     testSweepMaxMissingTests with OmittedCount carrying the remainder.
//   - path-trigger table rows (testSweepPathTriggerRules: migration_walk
//     plus the #3203 generated_surface rows): a scoped path matching a
//     row's trigger glob whose required paths are not all in scope —
//     evaluated against the scope set only, never dirListings, so a row
//     fires even when every directory listing failed open. A
//     generated_surface finding additionally carries the row's Generator.
//
// Paths are slash-normalized like evaluateSurfaceSweep; a scoped test
// file never flags itself; findings are deduped by (rule, trigger path)
// and sorted (rule, then trigger path) for deterministic output.
//
// With no declared conventions the effective set is the built-in
// defaults, which reproduce #1003's Go (+ colocated TS) behavior
// byte-identically.
//
// This is NOT call-graph or behavior-coverage analysis: a plan changing
// behavior in package A whose tests live in package B is out of reach by
// design (#942 explicitly defers that), exactly as surface_sweep's
// registry is not call-graph analysis.
func evaluateTestSweep(scopeFiles []plan.ScopeFile, dirListings map[string][]string, conventions []testConvention) []TestSweepFinding {
	scope := make(map[string]bool, len(scopeFiles))
	for _, f := range scopeFiles {
		scope[filepath.ToSlash(f.Path)] = true
	}

	// listingHas reports whether the listed directory contains the base
	// name. Directories absent from dirListings report false for every
	// name (not listed — fail-open, no finding).
	listingHas := func(dir, name string) bool {
		for _, n := range dirListings[dir] {
			if n == name {
				return true
			}
		}
		return false
	}

	recognizers := testFileRecognizers(conventions)

	// Path-trigger rules run independent of the conventions and of
	// dirListings (their triggers — migration .sql, the #3203 generated
	// canonical sources — are not production source files), so they are
	// evaluated by the pure evaluatePathTriggerRules helper up front. The
	// output is byte-identical to the pre-extraction inline loop: the
	// helper appends path-trigger findings in the same order, and the final
	// dedup (keyed on rule, which the stem-sibling / new-test rules never
	// share) plus the total sort below are unaffected by pulling the block
	// out of the per-file loop.
	findings := evaluatePathTriggerRules(scopeFiles)
	for _, f := range scopeFiles {
		p := filepath.ToSlash(f.Path)

		base := path.Base(p)

		if !isTestFileBasename(recognizers, base) {
			// Rule 1: stem-sibling, generalized. For every convention the
			// production file matches, expand its candidates into a deduped
			// set; report those that exist on the base ref and aren't
			// scoped. Overlapping declared+default conventions collapse via
			// the candidate set, so one production file yields one finding.
			candSet := map[string]bool{}
			for _, c := range conventions {
				if ok, _ := doublestar.Match(c.Match, p); !ok {
					continue
				}
				for _, tmpl := range c.Candidates {
					candSet[expandCandidate(tmpl, p)] = true
				}
			}
			var missing []string
			for cand := range candSet {
				if cand == p {
					continue
				}
				if listingHas(path.Dir(cand), path.Base(cand)) && !scope[cand] {
					missing = append(missing, cand)
				}
			}
			if len(missing) > 0 {
				sort.Strings(missing)
				findings = append(findings, TestSweepFinding{
					Rule:         testSweepRuleStemSibling,
					TriggerPath:  p,
					MissingTests: missing,
				})
			}
			continue
		}

		// Rule 2: new-test-in-tested-package. Only a CREATE of a new test
		// file fires — modifying an existing test file is the plan doing
		// the right thing already.
		if f.Operation != plan.FileOpCreate {
			continue
		}
		dir := path.Dir(p)
		var existing []string
		for _, n := range dirListings[dir] {
			if n == base || !isTestFileBasename(recognizers, n) {
				continue
			}
			full := dir + "/" + n
			// A scoped test file never flags itself — an existing test
			// already in scope is exactly what the rule asks for.
			if scope[full] {
				continue
			}
			existing = append(existing, full)
		}
		if len(existing) == 0 {
			continue
		}
		sort.Strings(existing)
		omitted := 0
		if len(existing) > testSweepMaxMissingTests {
			omitted = len(existing) - testSweepMaxMissingTests
			existing = existing[:testSweepMaxMissingTests]
		}
		findings = append(findings, TestSweepFinding{
			Rule:         testSweepRuleNewTestInTestedPackage,
			TriggerPath:  p,
			MissingTests: existing,
			OmittedCount: omitted,
		})
	}

	findings = dedupTestSweepFindings(findings)
	sort.Slice(findings, func(i, j int) bool {
		if findings[i].Rule != findings[j].Rule {
			return findings[i].Rule < findings[j].Rule
		}
		if findings[i].TriggerPath != findings[j].TriggerPath {
			return findings[i].TriggerPath < findings[j].TriggerPath
		}
		// One trigger can legitimately draw two generated_surface findings
		// with different generators (#3203); order them by generator so the
		// audit payload stays deterministic. Inert for the other rules.
		return findings[i].Generator < findings[j].Generator
	})
	return findings
}

// runTestSweep evaluates an uploaded plan's scope.files against the
// repository's existing *_test.go files and records the result as an
// advisory plan_test_sweep audit entry (#942). It catches the class the
// static surface registry cannot: a plan that changes behavior whose
// tests live in an EXISTING test file not listed in scope.files, which
// the runner then scope_drift-excludes (silently dropping the test edit,
// as in #885) or reconciles late (#862/#876).
//
// fishhawkd has no local repo checkout, so the sweep consults the
// repository tree at plan time via the Contents API (ListDirectory) at
// the default-branch HEAD — an empty ref; run.Run carries no base-commit
// tree ref. A listing stale against a just-advanced main yields at worst
// one stale advisory finding, never a block.
//
// Advisory-only and fail-open, matching runScopePrecheck's degradation
// contract: it guards on RunRepo+AuditRepo, resolves the run first, and
// additionally fails open (WARN-log, nil) when no GitHub client is wired
// or the run has no installation (non-GitHub triggers and unwired
// deployments get no entry and no block). Per-directory listing failures
// fail open individually; the distinct scoped directories are capped at
// testSweepMaxDirs to bound plan-upload latency.
//
// Returns the computed result payload so handleShipPlan can thread it
// into the plan-review prompt's gate-evidence section; nil on every
// fail-open path (no result was computed). An audit-append failure still
// returns the computed result — the entry is observability, the
// evaluation itself succeeded.
func (s *Server) runTestSweep(ctx context.Context, runID, stageID uuid.UUID, planBody []byte) *TestSweepPayload {
	return s.watchClearanceTestSweep(ctx, time.Now(), runID, stageID, planBody)
}

func (s *Server) watchClearanceTestSweep(ctx context.Context, start time.Time, runID, stageID uuid.UUID, planBody []byte) *TestSweepPayload {
	if s.cfg.RunRepo == nil || s.cfg.AuditRepo == nil {
		return nil
	}

	// Resolve the run first so the sweep only records against a real,
	// resolvable run — matching runScopePrecheck's degradation contract.
	runRow, err := s.cfg.RunRepo.GetRun(ctx, runID)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "test sweep: get run failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}

	// No GitHub client (unwired deployment) or no installation (non-GitHub
	// trigger): there is no tree to consult — fail open with no entry.
	if s.cfg.GitHub == nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "test sweep: no GitHub client configured; skipping",
			slog.String("run_id", runID.String()),
		)
		return nil
	}
	if runRow.InstallationID == nil || *runRow.InstallationID == 0 {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "test sweep: run has no installation id; skipping",
			slog.String("run_id", runID.String()),
		)
		return nil
	}
	repoRef, err := parseRepoOwnerName(runRow.Repo)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "test sweep: parse repo failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	scope := forge.FromGitHubInstallationID(*runRow.InstallationID)

	// handleShipPlan validates SCHEMA only, so a semanticCheck rule plan.Parse
	// adds fails here: log, record the skip note (#5392 HH6) and skip rather
	// than block. No plan_test_sweep row is written.
	parsedPlan, err := plan.Parse(planBody)
	if err != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "test sweep: parse plan failed",
			slog.String("run_id", runID.String()),
			slog.String("error", err.Error()),
		)
		s.recordAdvisorySweepSkipped(ctx, runID, stageID, advisorySweepTestSweep, err)
		return nil
	}

	// Resolve the effective test conventions from the run's cached
	// workflow spec (#1004): declared test_conventions append to the
	// built-in Go + colocated-TS defaults. Fail open to the defaults
	// only on an empty or unparseable spec (WARN-log, never block) —
	// matching the rest of the sweep's degradation contract.
	var declaredConventions []spec.TestConvention
	if len(runRow.WorkflowSpec) > 0 {
		if parsedSpec, perr := spec.ParseBytes(runRow.WorkflowSpec); perr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "test sweep: parse workflow spec failed; using default conventions",
				slog.String("run_id", runID.String()),
				slog.String("error", perr.Error()),
			)
		} else {
			declaredConventions = parsedSpec.TestConventions
		}
	}
	conventions := effectiveTestConventions(declaredConventions)
	recognizers := testFileRecognizers(conventions)

	// Collect the distinct directories the sweep must list, sorted so the
	// cap below is deterministic. For a production file matching a
	// convention, that is the directory of every EXPANDED candidate
	// (#1004): colocated candidates point at the file's own directory,
	// parallel-tree candidates (tests/, spec/) point elsewhere. For a
	// scoped test file (rule 2's trigger) it is the file's own directory.
	// Repo-root files are skipped: the Contents API addresses the root as
	// the empty path, which ListDirectory rejects. Collect from the parent
	// scope AND every decomposition sub-plan scope (#1077): an
	// under-scoped slice's directory must be listed so its coupling gaps
	// surface at the parent plan gate. The path-trigger rules
	// (migration_walk, generated_surface) need no listing.
	dirSet := map[string]bool{}
	addDir := func(dir string) {
		if dir != "" && dir != "." {
			dirSet[dir] = true
		}
	}
	collectDirs := func(files []plan.ScopeFile) {
		for _, f := range files {
			p := filepath.ToSlash(f.Path)
			if isTestFileBasename(recognizers, path.Base(p)) {
				addDir(path.Dir(p))
				continue
			}
			for _, c := range conventions {
				if ok, _ := doublestar.Match(c.Match, p); !ok {
					continue
				}
				for _, tmpl := range c.Candidates {
					addDir(path.Dir(expandCandidate(tmpl, p)))
				}
			}
		}
	}
	collectDirs(parsedPlan.Scope.Files)
	if parsedPlan.Decomposition != nil {
		for _, sp := range parsedPlan.Decomposition.SubPlans {
			if sp.Scope != nil {
				collectDirs(sp.Scope.Files)
			}
		}
	}
	dirs := make([]string, 0, len(dirSet))
	for d := range dirSet {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	if len(dirs) > testSweepMaxDirs {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "test sweep: scoped directories exceed cap; skipping the rest",
			slog.String("run_id", runID.String()),
			slog.Int("dirs", len(dirs)),
			slog.Int("cap", testSweepMaxDirs),
		)
		dirs = dirs[:testSweepMaxDirs]
	}

	// Reserve time for clearance only with a current seat. The entire loop
	// shares one cutoff, independent of the later stored-event probe.
	listCtx := ctx
	timed := len(dirs) > 0 && s.watchClearanceSweepSeat(ctx, runRow)
	if timed {
		cutoff := time.Now().Add(8 * time.Second)
		if end := start.Add(17 * time.Second); end.Before(cutoff) {
			cutoff = end
		}
		var cancel context.CancelFunc
		listCtx, cancel = context.WithDeadline(ctx, cutoff)
		defer cancel()
	}

	// List each directory at the default-branch HEAD (empty ref). Each
	// per-call failure fails open: the directory stays out of the map and
	// contributes no findings.
	dirListings := make(map[string][]string, len(dirs))
	listedDirs := 0
	for _, dir := range dirs {
		if timed && watchClearanceExpired(listCtx) {
			break
		}
		entries, lerr := s.cfg.GitHub.ListDirectory(listCtx, scope, repoRef, dir, "")
		if lerr != nil {
			s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "test sweep: list directory failed; skipping",
				slog.String("run_id", runID.String()),
				slog.String("dir", dir),
				slog.String("error", lerr.Error()),
			)
			continue
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if e.Type == "file" {
				names = append(names, e.Name)
			}
		}
		dirListings[dir] = names
		listedDirs++
	}

	// The last call can exhaust the budget too. Keep completed listings and
	// scope-only findings even on a first-call timeout. Parent cancellation
	// and ordinary all-failed sweeps do not earn a timeout row.
	incomplete := timed && watchClearanceExpired(listCtx) && !watchClearanceExpired(ctx)
	if len(dirs) > 0 && listedDirs == 0 && !incomplete {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "test sweep: every directory listing failed; skipping",
			slog.String("run_id", runID.String()),
			slog.Int("dirs", len(dirs)),
		)
		return nil
	}

	findings := evaluateTestSweep(parsedPlan.Scope.Files, dirListings, conventions)

	// Evaluate each decomposition sub-plan's own scope against the shared
	// dirListings (#1077), tagging findings with the sub-plan title. The
	// migration_walk rule is scope-set-only, so a migration slice fires
	// here automatically with no new rule.
	if parsedPlan.Decomposition != nil {
		for _, sp := range parsedPlan.Decomposition.SubPlans {
			if sp.Scope == nil {
				continue
			}
			for _, f := range evaluateTestSweep(sp.Scope.Files, dirListings, conventions) {
				f.SubPlanTitle = sp.Title
				findings = append(findings, f)
			}
		}
	}

	if findings == nil {
		// Keep the empty array on both clean and incomplete rows.
		findings = []TestSweepFinding{}
	}

	result := &TestSweepPayload{
		Findings:     findings,
		ScannedFiles: len(parsedPlan.Scope.Files),
		ListedDirs:   listedDirs,
		Incomplete:   incomplete,
	}
	payload, _ := json.Marshal(result)
	systemKind := audit.ActorKind("system")
	if incomplete {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Second)
		defer cancel()
	}
	if _, aerr := s.cfg.AuditRepo.AppendChained(ctx, audit.ChainAppendParams{
		RunID:     runID,
		StageID:   &stageID,
		Timestamp: time.Now().UTC(),
		Category:  categoryPlanTestSweep,
		ActorKind: &systemKind,
		Payload:   payload,
	}); aerr != nil {
		s.cfg.Logger.LogAttrs(ctx, slog.LevelWarn, "test sweep: append audit entry failed",
			slog.String("run_id", runID.String()),
			slog.String("stage_id", stageID.String()),
			slog.String("error", aerr.Error()),
		)
	}
	return result
}
