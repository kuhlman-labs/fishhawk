// Command catchrategate is the OFFLINE plan-review catch-rate gate (E55.4 /
// #2245; arm-keyed v2, E78.11 / #4313). It decides from the committed
// arm-keyed evidence record alone — no
// model call, no network — via agenteval.CheckCatchRateEvidence, which
// recomputes the verdict from the recorded counts and fails closed on an
// absent, malformed, stale, under-powered or regressed record, and on a
// record whose per-trial sidecar (evidence.trials.json beside it, derived by
// agenteval.CatchRateTrialsPath — no flag of its own) is absent, malformed,
// from another recording or count-inconsistent with it. On PASS it prints the
// sidecar path: a missed trial's concern notes, with their near-miss tags,
// are read there.
//
// The arm table (agenteval) reads --corpus and --conventions (the conventions
// arms), --persona-corpus (the architect persona arm, whose remit and LIVE
// corpus premises are read from the checkout at --repo-root, and whose decision
// record renders from the committed FROZEN tree at --decision-record-root,
// ADR-113 D4) and
// --security-corpus (the security and security_portability persona arms,
// E80.17 / #4314, whose remit docs/review/security-remit.md and convention
// docs/review/security-conventions.md are read from --repo-root). A legacy v1
// record is refused naming the #4313 re-pin recording (#4314 re-pinned
// separately after it).
//
// --rescore is a DIAGNOSTIC, not a gate verdict (E55.22 / #4355): it
// re-classifies the sidecar derived from --evidence under the CURRENT arm
// table and catch rule via agenteval.RescoreCatchRateTrials, with no model
// call, and prints the report — per arm and case, recorded vs re-scored
// catches beside the attribution-only rate, a clean case's false alarms, and
// an arm the sidecar lacks as NOT RECORDED. The re-score is a per-arm LOWER BOUND (stored
// notes are truncated, concerns capped, and a caught trial keeps only its
// matching concern), it never writes evidence, and it never prints PASS, so a
// probe change can be evaluated with it before paying for a recording.
//
// Two decision-record modes (ADR-113 D4 / #4639) maintain the frozen tree,
// which defaults to the committed
// internal/agenteval/testdata/planreview-catchrate/decision-record under the
// backend module root:
//
//   - --freeze-decision-record rewrites <--decision-record-root>/docs/adr from
//     the live docs/adr under --repo-root (agenteval.FreezeDecisionRecord: the
//     index plus every record an architect corpus case selects), prints each
//     written path, and exits 0, or 1 when the freeze is refused or the result
//     is not selection-equivalent;
//   - --decision-record-tripwire (the verify leg
//     _verify_decision_record_tripwire) exits 0 when the frozen tree is
//     selection-equivalent to the live tree for every corpus case
//     (agenteval.CheckDecisionRecordTripwire), or 1 naming each differing case
//     and ADR and the remedy (re-freeze, then re-record the architect arm).
//
// Neither mode prints the rule line. --freeze-decision-record,
// --decision-record-tripwire, --rescore and --print-fingerprint are mutually
// exclusive (exit 2).
//
// It lives under backend/internal/agenteval (not backend/cmd) on purpose: it
// is a gate over agenteval's own testdata, never a shipped binary, and
// scripts/check-review-prompt-eval runs it with `go run` from the backend
// module. Precedent for a standalone operator tool: backend/cmd/fishhawk-distill-corpus.
//
// Run from anywhere inside the checkout:
//
//	(cd backend && go run ./internal/agenteval/catchrategate)
//	(cd backend && go run ./internal/agenteval/catchrategate --print-fingerprint)
//	(cd backend && go run ./internal/agenteval/catchrategate --rescore)
//	(cd backend && go run ./internal/agenteval/catchrategate --freeze-decision-record)
//	(cd backend && go run ./internal/agenteval/catchrategate --decision-record-tripwire)
//
// Exit codes: 0 the evidence passes (report on stdout), or --print-fingerprint
// / --rescore / --freeze-decision-record / --decision-record-tripwire
// succeeded; 1 the gate fails (reason on stderr), the re-score or fingerprint
// cannot be computed, the freeze is refused or the tripwire trips; 2 usage
// error (including two of the four modes together). Every outcome but the two
// decision-record modes ends with the rule line
// (agenteval.CatchRateRule: the 0.10 tolerance, the 136-trial floor and its
// derivation) — on stdout for a pass, on stderr otherwise (so
// --print-fingerprint's stdout stays the bare digest and --rescore's stdout is
// never mistaken for a pass). The rule is per arm: the within-run rule for the
// conventions pair, then every arm's catch-rate drop and false-alarm-rate rise
// against the same arm of the pinned baseline.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/kuhlman-labs/fishhawk/backend/internal/agenteval"
)

// backendModulePath identifies the backend module's go.mod.
const backendModulePath = "github.com/kuhlman-labs/fishhawk/backend"

// The committed paths, relative to the backend module root.
const (
	defaultEvidenceRel    = "internal/agenteval/testdata/planreview-catchrate/evidence.json"
	defaultCorpusRel      = "internal/agenteval/testdata/planreview-miss-corpus"
	defaultConventionsRel = "internal/agenteval/testdata/planreview-catchrate/representative-conventions.md"
	defaultPersonaRel     = "internal/agenteval/testdata/planreview-persona-corpus/architect"
	defaultSecurityRel    = "internal/agenteval/testdata/planreview-persona-corpus/security"
	// defaultDecisionRecordRel is the committed FROZEN decision-record tree
	// (ADR-113 D4): it holds docs/adr/index.json and every selected record.
	defaultDecisionRecordRel = "internal/agenteval/testdata/planreview-catchrate/decision-record"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes the gate and then prints the rule line, whatever the outcome:
// an absent, stale or malformed record and an infrastructure failure name the
// bar the record must clear just as a pass or a regression does.
func run(args []string, stdout, stderr io.Writer) int {
	code, passed, decisionMode := gate(args, stdout, stderr)
	if decisionMode {
		// The decision-record modes are not catch-rate verdicts: no rule line.
		return code
	}
	ruleOut := stderr
	if passed {
		ruleOut = stdout
	}
	_, _ = fmt.Fprintln(ruleOut, "catchrategate: "+agenteval.CatchRateRule())
	_, _ = fmt.Fprintln(ruleOut, "catchrategate: "+agenteval.CatchRateArmRule())
	return code
}

// gate is the gate proper. passed is true only for an evidence PASS;
// decisionMode is true when a decision-record mode ran (it prints no rule
// line).
func gate(args []string, stdout, stderr io.Writer) (code int, passed, decisionMode bool) {
	fs := flag.NewFlagSet("catchrategate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	evidence := fs.String("evidence", "", "evidence record (default: the committed "+defaultEvidenceRel+" under the backend module root)")
	corpus := fs.String("corpus", "", "plan-review-miss corpus dir (default: the committed "+defaultCorpusRel+")")
	conventions := fs.String("conventions", "", "representative conventions fixture (default: the committed "+defaultConventionsRel+")")
	personaCorpus := fs.String("persona-corpus", "", "architect persona corpus dir (default: the committed "+defaultPersonaRel+")")
	securityCorpus := fs.String("security-corpus", "", "security persona corpus dir, markers.json at its root (default: the committed "+defaultSecurityRel+")")
	repoRoot := fs.String("repo-root", "", "checkout root the persona arms read docs/review/architect-remit.md, docs/review/security-remit.md and docs/review/security-conventions.md from, and the architect corpus's LIVE premises (docs/adr/index.json) are checked against; the architect decision record renders from --decision-record-root (default: the parent of the backend module root)")
	decisionRecordRoot := fs.String("decision-record-root", "", "root of the FROZEN decision-record tree the architect arm renders, holding docs/adr/index.json and the selected records (default: the committed "+defaultDecisionRecordRel+")")
	freeze := fs.Bool("freeze-decision-record", false, "rewrite <--decision-record-root>/docs/adr from the live docs/adr under --repo-root (the index plus every record an architect corpus case selects), print each written path and exit 0; exit 1 when refused or not selection-equivalent")
	tripwire := fs.Bool("decision-record-tripwire", false, "exit 0 when the frozen tree at --decision-record-root is selection-equivalent to the live tree under --repo-root for every architect corpus case, or 1 naming each differing case and ADR")
	printFingerprint := fs.Bool("print-fingerprint", false, "print the CURRENT prompt fingerprint and exit 0 (compare with the record's prompt_fingerprint to confirm staleness)")
	rescore := fs.Bool("rescore", false, "re-score the trial sidecar derived from --evidence under the CURRENT --corpus and catch rule and print the report (a diagnostic per-arm LOWER BOUND, never a PASS; never writes evidence); exits 0")
	fs.Usage = func() {
		_, _ = fmt.Fprintf(stderr, `catchrategate — the offline plan-review catch-rate gate (E55.4 / #2245).

Decides from the committed arm-keyed evidence record (no model call, no network)
and its per-trial sidecar beside it (<evidence stem>.trials.json, e.g.
evidence.trials.json; derived from --evidence, never a separate flag).
Exit 0: the evidence passes. Exit 1: the gate fails (reason on stderr). Exit 2: usage.

The arms: without_conventions and with_conventions (--corpus, --conventions),
architect (--persona-corpus), and security and security_portability
(--security-corpus; the security remit and convention), the persona documents
read under --repo-root. A legacy v1 record is refused: re-pin every arm (#4313
recorded first on its own re-pin; #4314 re-pinned separately after it).

--rescore is a diagnostic, not a gate verdict: it re-classifies the recorded
trial sidecar under the CURRENT arm table and catch rule with no model call and
prints recorded vs re-scored catches (a per-arm LOWER BOUND) beside the
attribution-only rate. It never writes evidence and never prints PASS: use it
to evaluate a probe change before paying for a recording. It cannot be
combined with --print-fingerprint.

The architect arm renders its decision record from the FROZEN tree at
--decision-record-root (ADR-113 D4); its remit and corpus premises come from
--repo-root. --freeze-decision-record rewrites that tree from the live
docs/adr; --decision-record-tripwire checks it is selection-equivalent to the
live tree. Neither prints the rule line. --freeze-decision-record,
--decision-record-tripwire, --rescore and --print-fingerprint are mutually
exclusive.
Operator run-book: docs/compliance/planreview-catchrate-evidence.md

`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2, false, false
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "catchrategate: unexpected argument %q\n", fs.Arg(0))
		fs.Usage()
		return 2, false, false
	}
	// The four modes are mutually exclusive; the message lists the ones given
	// in this order, so --rescore with --print-fingerprint reads as before.
	var modes []string
	for _, m := range []struct {
		name string
		set  bool
	}{{"--freeze-decision-record", *freeze}, {"--decision-record-tripwire", *tripwire}, {"--rescore", *rescore}, {"--print-fingerprint", *printFingerprint}} {
		if m.set {
			modes = append(modes, m.name)
		}
	}
	if len(modes) > 1 {
		_, _ = fmt.Fprintf(stderr, "catchrategate: %s are mutually exclusive\n", strings.Join(modes, " and "))
		fs.Usage()
		return 2, false, false
	}
	decisionMode = *freeze || *tripwire
	if *evidence == "" || *corpus == "" || *conventions == "" || *personaCorpus == "" || *securityCorpus == "" || *repoRoot == "" || *decisionRecordRoot == "" {
		cwd, err := os.Getwd()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "catchrategate: %v\n", err)
			return 1, false, decisionMode
		}
		root, err := findBackendRoot(cwd)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "catchrategate: %v\n", err)
			return 1, false, decisionMode
		}
		defaultTo(evidence, filepath.Join(root, defaultEvidenceRel))
		defaultTo(corpus, filepath.Join(root, defaultCorpusRel))
		defaultTo(conventions, filepath.Join(root, defaultConventionsRel))
		defaultTo(personaCorpus, filepath.Join(root, defaultPersonaRel))
		defaultTo(securityCorpus, filepath.Join(root, defaultSecurityRel))
		defaultTo(repoRoot, filepath.Dir(root))
		defaultTo(decisionRecordRoot, filepath.Join(root, defaultDecisionRecordRel))
	}
	inputs := agenteval.CatchRateInputs{CorpusDir: *corpus, ConventionsPath: *conventions, PersonaCorpusDir: *personaCorpus,
		SecurityCorpusDir: *securityCorpus, RepoRoot: *repoRoot, DecisionRecordRoot: *decisionRecordRoot}
	model := agenteval.DefaultCatchRateGeneratorModel

	if *freeze {
		written, err := agenteval.FreezeDecisionRecord(*personaCorpus, *repoRoot, *decisionRecordRoot)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "catchrategate: freeze decision record: %v\n", err)
			return 1, false, true
		}
		for _, p := range written {
			_, _ = fmt.Fprintln(stdout, filepath.Join(*decisionRecordRoot, filepath.FromSlash(p)))
		}
		_, _ = fmt.Fprintf(stdout, "catchrategate: froze %d decision-record file(s) into %s; the frozen tree is selection-equivalent to the live tree\n", len(written), *decisionRecordRoot)
		return 0, false, true
	}

	if *tripwire {
		if err := agenteval.CheckDecisionRecordTripwire(*personaCorpus, *repoRoot, *decisionRecordRoot); err != nil {
			_, _ = fmt.Fprintf(stderr, "catchrategate: decision-record tripwire: %v\n", err)
			return 1, false, true
		}
		_, _ = fmt.Fprintln(stdout, "catchrategate: decision-record tripwire: frozen tree is selection-equivalent to the live tree")
		return 0, false, true
	}

	if *printFingerprint {
		fp, err := agenteval.CatchRatePromptFingerprint(inputs, model)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "catchrategate: %v\n", err)
			return 1, false, false
		}
		_, _ = fmt.Fprintln(stdout, fp)
		return 0, false, false
	}

	if *rescore {
		res, err := agenteval.RescoreCatchRateTrials(agenteval.CatchRateTrialsPath(*evidence), inputs)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "catchrategate: rescore: %v\n", err)
			return 1, false, false
		}
		// Never passed: the report is a diagnostic, so the rule line goes to
		// stderr and no PASS line is printed.
		_, _ = fmt.Fprint(stdout, res.Render())
		return 0, false, false
	}

	report, err := agenteval.CheckCatchRateEvidence(*evidence, inputs, model)
	if err != nil {
		if report != "" {
			_, _ = fmt.Fprintln(stderr, report)
		}
		_, _ = fmt.Fprintf(stderr, "catchrategate: FAIL: %v\n", err)
		return 1, false, false
	}
	_, _ = fmt.Fprintln(stdout, report)
	_, _ = fmt.Fprintln(stdout, "catchrategate: trial sidecar (per-trial concern notes, near-miss tags): "+agenteval.CatchRateTrialsPath(*evidence))
	_, _ = fmt.Fprintln(stdout, "catchrategate: PASS")
	return 0, true, false
}

func defaultTo(p *string, v string) {
	if *p == "" {
		*p = v
	}
}

// findBackendRoot walks up from dir to the backend module root: a directory
// whose go.mod declares backendModulePath, or one with such a backend/
// child (the repo root).
func findBackendRoot(dir string) (string, error) {
	for d := dir; ; d = filepath.Dir(d) {
		for _, candidate := range []string{d, filepath.Join(d, "backend")} {
			if isBackendModule(filepath.Join(candidate, "go.mod")) {
				return candidate, nil
			}
		}
		if parent := filepath.Dir(d); parent == d {
			return "", fmt.Errorf("cannot locate the backend module root (a go.mod declaring %s) from %s: run inside the checkout or pass --evidence, --corpus, --conventions, --persona-corpus, --security-corpus, --repo-root and --decision-record-root", backendModulePath, dir)
		}
	}
}

func isBackendModule(goMod string) bool {
	f, err := os.Open(goMod)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); strings.HasPrefix(line, "module ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "module ")) == backendModulePath
		}
	}
	return false
}
