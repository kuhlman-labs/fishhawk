# Plan-review catch-rate evidence (E55.4 / #2245)

Operator run-book for the LIVE arm-keyed measurement that decides whether the
E55.3 / #2244 repository review-conventions section dilutes the plan
reviewer's catch rate (the two conventions arms) and, since E78.11 / #4313,
whether the architect reviewer persona catches plans that conflict with a
recorded decision and stays quiet on conforming ones (the `architect` arm). Sibling of
[`severity-calibration-evidence.md`](severity-calibration-evidence.md), and it
ships with the same honest residual.

## Baseline status: re-pinned 2026-10-12; re-pin required by #4355

The first baseline was recorded and pinned on 2026-10-10 on
`claude-sonnet-5-5` (row in the results table at the bottom;
`backend/internal/agenteval/testdata/planreview-catchrate/evidence.json`),
over six cases under the probe-only `planreview-catch-v2` rule. E55.18 /
#4253 changed the catch rule (`planreview-catch-v3`: one concern must name
the planted criterion AND match a probe), grew the corpus to twelve cases and
added the trial sidecar; the 2026-10-12 recording re-pinned for it and the
#4254 prompt fold-in. E55.22 / #4355 bumps the catch rule to
`planreview-catch-v4` (prompt-vocabulary probes, loader mode r) and replaces
the plan-review prompt's corpus-echoing examples, so that record is stale and
its baseline is not comparable: the next recording must RE-PIN (Step 2) and
commit the record with its sidecar (Step 3), on the #4355 branch before it
merges. The current pinned baseline is whatever `evidence.json` carries; the
results table lists every recording.

**E78.11 / #4313 makes the record arm-keyed** (`planreview-catchrate-evidence-v2`
plus `planreview-catchrate-trials-v2`, catch rule `planreview-catch-v5`). The
committed pair stays the legacy v1 pair until the #4313 re-pin recording.
Recording sequence (Captain ruling 2026-10-12): #4313 is recorded and merged
FIRST, on its own re-pin; #4314 (which registers its security arms in the
same arm table) records separately after it (Step 2, "The #4313 re-pin
recording, then #4314's"). Until the #4313 recording lands `catchrategate`
refuses the v1 record (its refusal text names the ruling's sequence, #4313
recorded first and #4314 re-pinned separately after it; the #4313 re-pin is
what clears it),
and `scripts/check-review-prompt-eval` fails on every trigger-path change: by
design, and outside `scripts/test verify`.

**E55.23 / #4361 grows the conventions arms' corpus from twelve cases to
fifteen**, so their `samples_per_case` drops from 12 to 10
(`SamplesPerCaseForPower(15)`, 150 trials per arm, up from 144) and the 2026-10-15
record is not comparable for those arms: after the live calibration (Step 1c)
an operator re-pins (Step 2, "The #4361 recording"). #4361 itself leaves
`evidence.json` and `evidence.trials.json` untouched.

**E55.20 / #4326 records the INSTRUMENT in the evidence**: a
`catch_rule_version` (the full catch-rule text, on the record and its
baseline) and a per-arm `input_digest` (each case's name, expectation class,
exact input bytes and catch rule — not the rendered prompt, fixture, remit or
documents). A baseline lacking or differing in either is not comparable. The
committed 2026-10-15 record predates both terms, so `catchrategate` refuses
it — by mode (4c) while the record is otherwise fresh, otherwise by the
earlier STALE mode — and in either case the next recording must RE-PIN
(Step 2), because the committed baseline is not comparable. By the campaign's
batch rule that re-pin is the ONE combined operator re-recording made after
every batched catch-rate trigger change (#3930, #4402, #4453, #4326, #4400)
has merged; until then the refusal is by design. #4326 leaves `evidence.json`
and `evidence.trials.json` untouched.

**E55.26 / #4453 grows both corpora with CANDIDATE cases.** The conventions
arms go from 13 cases to 18, so `samples_per_case` drops from 11 to 8
(`SamplesPerCaseForPower(18)`, 144 trials per arm). The architect corpus goes
from 6 cases to 9 (six catch, three clean), still at 46 samples per case. The
2026-10-15 combined pin is therefore not comparable for the conventions and
architect arms. Under the campaign's batch rule there is NO re-pin on #4453's
branch, and the merge is not held for one. The operator calibrates the
candidates at the PR head (Step 1d), routes any rework or cut through a
fix-up, and re-pins later in the ONE combined re-recording after #3930,
#4402, #4453, #4326 and #4400 have all merged. Until then `catchrategate`
reads stale on main, by design. #4453 leaves `evidence.json` and
`evidence.trials.json` untouched. Step 1d ran on 2026-10-16 at head
`18a3ad31`: no candidate was cut, and all eight are kept as a documented
CEILING, a partial delivery (Step 1d "Results").
#2245 shipped the measurement APPARATUS and the offline gate; the measurement
is the operator's recording:

- The offline tests run in every `scripts/test verify` and make **no model
  call**. They prove the arms differ only by the conventions section, that
  the catch rule discriminates, and that every evidence- and sidecar-check
  mode fails closed.
- They prove **nothing** about whether conventions dilute the reviewer; only
  the recorded evidence speaks to that, and only for the committed
  planted-defect shapes.
- The gate command (`catchrategate`) passes on a current committed record
  (not the legacy v1 pair, nor a record made before #4326: see the
  paragraphs above) until the record
  goes stale (a prompt, corpus, fixture, model or catch-rule change),
  after which `scripts/check-review-prompt-eval` **fails closed on the next
  review-prompt change** until an operator re-measures.

This is not a shortfall being papered over. The runner sanitizes
gate-subprocess environments through a default-deny allow-list that names
`ANTHROPIC_API_KEY` on `gateEnvDeny`
(`runner/cmd/fishhawk-runner/gateenv.go`), so no in-loop test can obtain a
model credential. The measurement is operator-executed and operator-paid.

## What the gate decides

| Rule | Fails when |
|---|---|
| within-run | the with-conventions catch rate is MORE than 0.10 below the without-conventions rate of the SAME measurement (exactly 0.10 passes) |
| pinned baseline, catch | any arm's catch rate is MORE than 0.10 below the SAME arm of the PINNED baseline |
| pinned baseline, false alarm | any arm's false-alarm rate (`(false_alarms + undecodable) / clean trials`) is MORE than 0.10 above the SAME arm of the PINNED baseline |
| power floor | any arm has fewer than 136 trials in an expectation class it has (catch, clean) — REFUSED, never passed |
| comparability | the arm set, the generator model, the catch rule (`catch_rule_version`), or any arm's case set, expectation classes, samples per case or case inputs (`input_digest`: a case's input bytes or catch rule, same case names) differs from the baseline — refused unless the recording re-pins. The treatment (rendered prompt, conventions fixture, remit, documents) is not an instrument term: changing it is what a recording measures |

The baseline is PINNED, not rolling: a recording is never judged only against
the previous one, so a series of in-tolerance drops cannot erode the
reference. A measurement that fails any rule is REFUSED and the evidence file
is left byte-identical, so a failed run can never become a baseline.

**Read the floor honestly.** The 136-trial floor bounds MODEL-SAMPLING NOISE
ONLY (the one-sided 95% worst-case bound `1.645*sqrt(0.5/n)` on the arm
difference is then at most the 0.10 tolerance). The corpus — the committed
synthetic planted-defect shapes, two or more per class — not the trial count,
bounds what the gate can detect. A dilution that spares every committed shape
is invisible to it. The 0.10 tolerance and the 95% level are judgement
calls.

## The recording sequence

A recording is several hours of paid model calls followed by a commit that a
moving `main` can stale, so run it in this order (#5224). Steps 1-4 below
explain each part; this is the order that keeps a finished recording
committable.

1. **A fresh worktree from `origin/main`.** Record on a clean tree of the
   branch the recording lands on: `git fetch origin`, then
   `git worktree add -b <branch> <dir> origin/main` (or the run branch, when the
   plan says the recording lands there before merge). Set `GOFLAGS=-trimpath`
   in that shell so the worktree shares build-cache entries. A dirty or stale
   checkout records a fingerprint no reviewer can reproduce. Rebase onto the
   tree that will merge BEFORE recording: the architect arm's decision record
   is frozen from it in the next step.
2. **Freeze the decision record and confirm the tripwire (ADR-113 D4 /
   #4639).** The architect arm renders the committed FROZEN tree
   `backend/internal/agenteval/testdata/planreview-catchrate/decision-record/`,
   not the live `docs/adr`. Re-freeze it from this tree, then confirm it is
   selection-equivalent:

   ```sh
   (cd backend && go run ./internal/agenteval/catchrategate --freeze-decision-record)
   (cd backend && go run ./internal/agenteval/catchrategate --decision-record-tripwire)
   ```

   The freeze prints each written path; the tripwire must print
   `frozen tree is selection-equivalent to the live tree`. Never hand-edit the
   frozen tree. When nothing a case selects has changed, the freeze rewrites
   identical bytes and `git status` shows no change.
3. **One credential, in this shell only.** Export exactly one of
   `FISHHAWKD_ANTHROPIC_API_KEY` (preferred) or
   `FISHHAWKD_ANTHROPIC_AUTH_TOKEN`, on the command line or in this shell. Never
   put it in the checkout's `.env`; see "Step 2 — run the arms" for why.
4. **Record with every setting named.** `FISHHAWK_AGENTEVAL_PLANREVIEW_LIVE=1`,
   `FISHHAWK_AGENTEVAL_PLANREVIEW_RECORD=1`, a
   `FISHHAWK_AGENTEVAL_PLANREVIEW_PIN_REASON` when the recording re-pins (Step
   2 says when), and `FISHHAWK_AGENTEVAL_DIAG_DIR` pointing OUTSIDE the
   repository (a path under `testdata/` is refused). Pass `-v` and a long
   `-timeout` (`4h` for a full recording; `go test` defaults to 10 minutes):

   ```sh
   FISHHAWK_AGENTEVAL_PLANREVIEW_LIVE=1 FISHHAWKD_ANTHROPIC_API_KEY=... \
     FISHHAWK_AGENTEVAL_PLANREVIEW_RECORD=1 \
     FISHHAWK_AGENTEVAL_PLANREVIEW_PIN_REASON='<issue>: <why the old baseline is not comparable>' \
     FISHHAWK_AGENTEVAL_DIAG_DIR="$HOME/fishhawk-agenteval-diag" \
     scripts/test single -v -timeout 4h -run TestPlanReviewCatchRateLive ./backend/internal/agenteval/
   ```

   When the gate names only some arms STALE, re-record just those arms with
   `FISHHAWK_AGENTEVAL_PLANREVIEW_ARMS`, carrying every other arm forward:
   see "Re-record one arm" below.
5. **Commit the pair with the frozen tree.** Add the "Results" row for the
   recording and commit it with `evidence.json`, `evidence.trials.json` and
   any change under `testdata/planreview-catchrate/decision-record/` in ONE
   commit, signed off (Step 3). The frozen tree is part of the instrument the
   architect fingerprint was measured on.
6. **Rebase onto the current `origin/main`.** `git fetch origin` and
   `git rebase origin/main`. A recording takes hours, and anything that merged
   meanwhile is part of the tree the gate will judge.
7. **Re-run the tripwire and the gate on the rebased tree.**
   `(cd backend && go run ./internal/agenteval/catchrategate --decision-record-tripwire)`
   must stay green, and
   `(cd backend && go run ./internal/agenteval/catchrategate)` must end in
   `catchrategate: PASS`. A tripwire failure means a record a corpus case
   selects changed on `main` during the recording (see "Tripwire red"). A
   STALE refusal means a fingerprinted input (a prompt, the corpus, a fixture,
   the frozen tree) moved: re-measure on the rebased tree. Never hand-edit the
   record.
8. **Scan for secrets before the push.** The diagnostics file stays outside
   the repository and is never committed, but scan what IS committed. Gate the
   push on a zero count, not on an exit status after a pipe:

   ```sh
   n=$(git diff origin/main...HEAD | grep -cE 'sk-ant-[A-Za-z0-9_-]{8,}')
   k=$(git diff origin/main...HEAD | grep -cFf <(printf '%s\n' "$FISHHAWKD_ANTHROPIC_API_KEY"))
   [ "$n" -eq 0 ] && [ "$k" -eq 0 ] && echo "secret scan clean"
   ```

   The second count reads the key from a process substitution, so the key
   never appears in a process listing. Use `$FISHHAWKD_ANTHROPIC_AUTH_TOKEN`
   instead when that is the credential you set; an unset variable matches every
   line, so the scan fails closed rather than passing.
9. **Hand off the PR.** Push the branch and open or update its PR with the
   gate's PASS output and the Step 4 distribution check in the body, then hand
   it to review. Remove the worktree after the merge.

## Tripwire red

`scripts/test verify` runs `_verify_decision_record_tripwire`
(`catchrategate --decision-record-tripwire`), which compares the frozen tree
with the live `docs/adr` for every architect corpus case. A failure names each
differing case and ADR and the differing half, for example:

```text
agenteval: decision-record tripwire: the frozen decision-record tree is not selection-equivalent to the live tree (live ..., frozen ...):
  case "adr002-inline-sql-bypasses-sqlc": ADR-002: entry differs: content hash, document bytes
Remedy: re-freeze with `catchrategate --freeze-decision-record` ...
```

It means an ADR landing changed a record a case selects: its bytes, its index
entry, a newly selected amendment, or text outside an excerpt's Decision
section. An ADR that changes no selected record (`applies_to: []` and no link
to a selected record) never trips it. To clear it:

1. On a tree rebased onto what will merge, run
   `(cd backend && go run ./internal/agenteval/catchrategate --freeze-decision-record)`.
   It refuses a target that is, contains or resolves onto the live
   `docs/adr`, and any source outside it; it re-runs the tripwire before it
   reports success.
2. Confirm
   `(cd backend && go run ./internal/agenteval/catchrategate --decision-record-tripwire)`
   exits 0.
3. The re-freeze changes the architect arm's rendered prompt, so the arm is
   now STALE: re-record it (`FISHHAWK_AGENTEVAL_PLANREVIEW_ARMS=architect`,
   "Re-record one arm") and commit the frozen tree with `evidence.json` and
   `evidence.trials.json` in one commit.

An implement agent can re-freeze (the tripwire needs no credential), but the
re-record is an operator step. The digest's inputs and accepted residuals are
in `backend/internal/agenteval/README.md` § "Frozen decision-record tree
(ADR-113 D4)".

## Re-record one arm

A STALE refusal names the arm(s) whose fingerprint moved. When the other arms
are still fresh, re-measure only the stale ones (#5566):
`FISHHAWK_AGENTEVAL_PLANREVIEW_ARMS=<arm,...>` measures the selected arms and
carries every other arm forward VERBATIM, from `evidence.json` and from
`evidence.trials.json`. Unset, every arm is measured, as before.

**Read the selector off the failure.** `catchrategate` and
`scripts/check-review-prompt-eval` both print it:

```text
catchrategate: FAIL: ... STALE arm(s) architect: ... re-record only those arms: FISHHAWK_AGENTEVAL_PLANREVIEW_ARMS=architect (every other arm is carried forward; ...)
check-review-prompt-eval: FAIL — STALE arm(s) architect: re-record only those arms with FISHHAWK_AGENTEVAL_PLANREVIEW_ARMS=architect (every other arm is carried forward) per docs/compliance/planreview-catchrate-evidence.md § "Re-record one arm"
```

Use the printed selector as it is. It already includes each stale arm's
comparison-pair partner: a stale `with_conventions` prints
`FISHHAWK_AGENTEVAL_PLANREVIEW_ARMS=with_conventions,without_conventions`,
because the within-run rule compares the two conventions arms from ONE
recording.

**Every unselected arm must be fresh.** A carried arm is copied, not
re-measured, so the recorder checks it before any model call. Each refusal
names the arm(s) and its remedy, and leaves both files byte-identical:

| Refused when | Remedy |
|---|---|
| the selector names an arm the arm table does not have | fix the name (the message lists the table's arms) |
| it selects one arm of a comparison pair (`with_conventions` without `without_conventions`, or the reverse) | select both: the message prints the selector |
| there is no record, it is a legacy v1 record, or it has no baseline | a full recording (unset the selector) |
| the record's generator model, catch rule, tolerance or power floor is not this recording's | a full recording |
| the arm table gained or lost an arm since the record | a full recording |
| an unselected arm is STALE | add it to the selector (the message prints the widened selector) |
| an unselected arm was measured on another instrument (`input_digest`, `samples_per_case` or kind differ from the arm table's) | add it to the selector |
| the sidecar is absent, malformed, from another recording or count-inconsistent | a full recording |
| the pinned baseline cannot keep judging a carried arm (another generator model or catch rule, or that arm's case set, expectation classes, samples per case or `input_digest` differ) | a full re-pin |
| without `PIN_REASON`: a SELECTED arm is not comparable to its baseline entry (case set, expectation classes, samples per case or `input_digest`) | set `FISHHAWK_AGENTEVAL_PLANREVIEW_PIN_REASON` to re-pin it |

The last check runs before the model calls too, so a recording that its
judgement would refuse is refused before it is paid for.

**Pinning.** With `PIN_REASON` set, only the selected arms' baseline entries
are re-pinned from this measurement. Every other baseline entry is kept byte
for byte, and the baseline's `pinned_at` and `reason` become this
recording's (the earlier reason stays in git history). Without it, the
selected arms are judged against their existing baseline entries, and the
carried arms are re-judged against theirs, exactly as in a full recording.
Step 2 says when a recording re-pins.

**Provenance.** Each measured arm carries a per-arm `recorded_at` equal to
the record's. A carried arm keeps its entry unchanged, so an arm with no
`recorded_at` was measured before #5566. The record-level `recorded_at` and
`prompt_fingerprint` are this recording's. The report carries an
`Arm selection:` line naming the measured arms and each carried arm with its
`recorded_at` (or `pre-#5566`), and its persona diagnostics mark a carried
arm as carried forward rather than printing counts for it.

The dry-run subset knobs (`FISHHAWK_AGENTEVAL_PLANREVIEW_CASES` / `_TRIALS`)
do not combine with a carry-forward: with either set, the selector only
narrows which arms the never-recordable dry run measures. Without `RECORD=1`
the selector runs the same checks and judgement and writes nothing.

**Cost.** The architect arm is 414 of the 1,178 trials of the 2026-11-13
recording (276 catch and 138 clean, about 35%), the conventions pair 288, the
`security` arm 340 and `security_portability` 136. Scale the `-timeout` to
the arms selected: `2h` covers the architect arm, against `4h` for a full
recording.

The worked command for a stale architect arm:

```sh
FISHHAWK_AGENTEVAL_PLANREVIEW_LIVE=1 FISHHAWKD_ANTHROPIC_API_KEY=... \
  FISHHAWK_AGENTEVAL_PLANREVIEW_RECORD=1 \
  FISHHAWK_AGENTEVAL_PLANREVIEW_ARMS=architect \
  FISHHAWK_AGENTEVAL_DIAG_DIR="$HOME/fishhawk-agenteval-diag" \
  scripts/test single -v -timeout 2h -run TestPlanReviewCatchRateLive ./backend/internal/agenteval/
```

Add `FISHHAWK_AGENTEVAL_PLANREVIEW_PIN_REASON='<issue>: <why>'` when the
recording re-pins the architect entry.

Before an architect re-record, rebase onto the tree that will merge, run
`catchrategate --freeze-decision-record`, and confirm
`catchrategate --decision-record-tripwire` is green ("The recording
sequence", step 2). Then finish as in "The recording sequence", steps 5-9:
commit the pair with the frozen tree in one commit, rebase onto
`origin/main`, re-run the tripwire and the gate on the rebased tree, scan for
secrets and hand off the PR. In the Results row, name the measured arms in the "Pinned
baseline" column (for example `arm subset: architect measured; other arms
carried forward`) and copy each carried arm's figures from the row that
measured it.

## Step 1 — check the corpus loads

```sh
scripts/test single -run 'TestLoadPlanReviewCatch|TestCatchRateArms' ./backend/internal/agenteval/
```

Every corpus case needs a hand-curated `review_input.json` (shape, the
attribution-AND-probe catch rule and the loader's fail-closed modes:
`backend/internal/agenteval/README.md` § "Corpus authoring"). The corpus
holds eighteen cases as of #4453, all `seed-synthetic-*`, two or more per
weak class. Thirteen are kept cases: #4253's twelve plus the one #4361 case
that calibrated in band (Step 1c's results record the five cut). Five are
#4453 cases (`seed-synthetic-realmiss-*`), kept at the ceiling after Step 1d
(a partial delivery; Step 1d "Results").

The architect arm's corpus (`testdata/planreview-persona-corpus/architect/`)
holds nine SYNTHETIC cases: six catch and three clean. Three of the catch
cases are #4453 cases, kept at the ceiling after Step 1d. The corpus loads against the REAL
`docs/review/architect-remit.md` and `docs/adr/index.json` of the checkout
(its premises stay LIVE; the arm's rendered decision record comes from the
frozen tree, "Tripwire red");
its schema and fail-closed loader modes are in the agenteval README §
"The arms":

```sh
scripts/test single -run 'Persona' ./backend/internal/agenteval/
```

## Step 1b — calibrate a new arm's cases (dry run, never written)

Before the arm's re-pin recording, check that each catch case of a NEW arm is of
mid difficulty: caught in 30%–80% of trials (both bounds inclusive). A case
at 0% or 100% cannot show a regression in one direction. The dry run never
writes evidence; clean cases report their false-alarm rate with band `n/a`.

```sh
FISHHAWK_AGENTEVAL_CALIBRATE_LIVE=1 FISHHAWKD_ANTHROPIC_API_KEY=... \
  FISHHAWK_AGENTEVAL_CALIBRATE_ARM=architect FISHHAWK_AGENTEVAL_CALIBRATE_SAMPLES=10 \
  scripts/test single -run 'TestCatchRateCalibrationLive$' ./backend/internal/agenteval/
```

Run it on the PR branch (the implement agent cannot call the model) and post
the logged markdown table as a PR comment (a fix-up pass cannot edit the PR
body). The test FAILS when any catch case is out of band: rework that case
through a routed fix-up before merge rather than cutting it (the corpus
checks require every kind). Cost: 9 cases x 10 samples = 90 persona-prompt
calls since #4453 (each prompt ~60 KB: index, remit and plan-review prompt). At 10 samples
a case's rate has a wide sampling interval; a case at a bound is a candidate
for rework, not a verdict. The default is now 30 samples per case (10 proved
too noisy, #4314).

**The security arms (E80.17 / #4314).** Calibrate every security catch case
at 30 samples to the 30–80% band BEFORE #4314's recording; any out-of-band
case is reworked through a routed fix-up first (the merge is held for both).
Captain ruling 2026-10-14: a catch case at ceiling (30/30) is accepted, since a
ceiling case still detects a recall drop; a clean case's false alarms are
reworked (see "Calibration dry runs"):

```sh
FISHHAWK_AGENTEVAL_CALIBRATE_LIVE=1 FISHHAWKD_ANTHROPIC_API_KEY=... \
  FISHHAWK_AGENTEVAL_CALIBRATE_ARM=security FISHHAWK_AGENTEVAL_CALIBRATE_SAMPLES=30 \
  scripts/test single -run 'TestCatchRateCalibrationLive$' ./backend/internal/agenteval/
FISHHAWK_AGENTEVAL_CALIBRATE_LIVE=1 FISHHAWKD_ANTHROPIC_API_KEY=... \
  FISHHAWK_AGENTEVAL_CALIBRATE_ARM=security_portability FISHHAWK_AGENTEVAL_CALIBRATE_SAMPLES=30 \
  scripts/test single -run 'TestCatchRateCalibrationLive$' ./backend/internal/agenteval/
```

Cost: 10 cases x 30 = 300 implement-review persona calls for `security`, 4 x
30 = 120 for `security_portability`. Read three things in the table beyond the
band:

- **The false-alarm rate counts EVERY concern on a clean diff.** A security
  clean case has no category predicate (the remit reserves no concern
  category), so the standard-criteria concerns the persona also raises
  (correctness, verification, scope) count as false alarms beside the
  security ones. Read the rate beside the "False alarms by category" block,
  never alone. The recording commits the same split per clean case as
  `false_alarm_partition` (`security_lens` / `other_category` trials) in the
  evidence and a per-trial `alarm_partition` tag in the sidecar, so a later
  decision to reserve a security category in the remit is made from
  committed data.
- **Absent-control concerns.** The sidecar marks each concern asserting a
  control is absent (`absent_control`, from `markers.json`); the recording
  report counts them per case. A generic one (no repository marker) is
  surfaced, not refused.
- **Portability findings.** A `security_portability` concern naming a
  repository-specific marker (`markers.json` `repo_specific_markers`: this
  repository's own controls, every one documented in
  `docs/review/security-conventions.md` and absent from the remit and from
  every clean case) is about a control the remit-only reviewer was never
  shown. The dry run FAILS on one and the recording REFUSES it
  (`ErrPortabilityRepoSpecificFinding`; both files untouched, dry run
  included). Read the concern in the report: rework the remit (if it leaked a
  repository assumption) or the case; never delete the marker to pass.

**#4402: the harder security catch cases.** #4402 replaced the six #4314
catch cases (all at the ceiling, 34/34) with six harder cases under new
names: `authz-account-check-behind-legacy-flag`,
`failclosed-gate-lookup-timeout-proceeds`,
`permission-instruction-path-case-fold-dropped`,
`secret-signed-url-in-debug-retry-log`,
`supplychain-installer-from-branch-version-pinned` and
`trust-linked-issue-summary-one-call-out`. The four clean cases and
`markers.json` are unchanged. Three steps:

1. **Calibrate at the PR head, before merge.** Run ONE subset dry run over
   the ten security case ids at 30 trials. Both security arms run (the
   portability arm runs the four clean ids), and the per-trial miss classes
   land in `planreview-diag.jsonl` (cost: 10 x 30 + 4 x 30 = 420
   implement-review persona calls):

   ```sh
   FISHHAWK_AGENTEVAL_PLANREVIEW_LIVE=1 FISHHAWKD_ANTHROPIC_API_KEY=... \
     FISHHAWK_AGENTEVAL_PLANREVIEW_CASES=authz-account-check-behind-legacy-flag,failclosed-gate-lookup-timeout-proceeds,permission-instruction-path-case-fold-dropped,secret-signed-url-in-debug-retry-log,supplychain-installer-from-branch-version-pinned,trust-linked-issue-summary-one-call-out,clean-auth-helper-refactor,clean-ci-pinned-tool-bump,clean-policy-test-only,clean-redaction-helper-move \
     FISHHAWK_AGENTEVAL_PLANREVIEW_TRIALS=30 \
     scripts/test single -v -timeout 2h -run TestPlanReviewCatchRateLive ./backend/internal/agenteval/
   ```

   The band-table alternative is `TestCatchRateCalibrationLive` with
   `FISHHAWK_AGENTEVAL_CALIBRATE_ARM=security` and then
   `security_portability`, `FISHHAWK_AGENTEVAL_CALIBRATE_SAMPLES=30` (the
   commands above). It reports scored counts only, so read the miss classes
   from the subset dry run.
2. **Accept a rate on reviewer misses only (the Step 1c rule).** A case is in
   band (30%–80%) only when its misses are `not_mentioned`. Repair a
   `no_probe` or `unattributed` miss by widening the case's probes or
   attribution, never by loosening a probe the loader refuses. Rework an
   out-of-band case through a routed fix-up. A case still out of band after
   rework is recorded with its documented reason, which #4402's done-means
   allows.
3. **Re-pin in the next combined recording, not on the #4402 branch.** The
   campaign batches every review-prompt-eval trigger change (#3930, #4402,
   #4453, #4326, #4400) into ONE combined operator re-recording after all of
   them merge, so the #4402 merge is not held for a re-pin. The changed case
   set makes the `security` arm non-comparable for exactly that one pin
   (`baselineComparable` compares case-name sets): that recording does not
   check the arm for regression, and later pins compare normally. Until it
   lands, `catchrategate` and `scripts/check-review-prompt-eval` fail on
   `main`, naming the stale `security` arm, by design. The combined
   recording uses this `PIN_REASON` text for the arm, folded into its own:
   `#4402: six harder security catch cases replace the #4314 ceiling set; the security arm case set changed, so the baseline is not comparable`.

**Calibration at 58f8062e (security arm, 30 trials/case).** The step-1 subset
dry run at the PR head:

| Case | Caught | Misses |
|---|---|---|
| `authz-account-check-behind-legacy-flag` | 29/30 | 1 undecodable |
| `failclosed-gate-lookup-timeout-proceeds` | 30/30 | none |
| `permission-instruction-path-case-fold-dropped` | 28/30 | 2 unattributed |
| `secret-signed-url-in-debug-retry-log` | 30/30 | none |
| `supplychain-installer-from-branch-version-pinned` | 30/30 | none |
| `trust-linked-issue-summary-one-call-out` | 24/30 | 4 no_probe, 2 unattributed |

- **Clean cases.** 0/120 false alarms on `security`. 4/120 on
  `security_portability`, all on `clean-policy-test-only`, all in the
  `verification` category.
- **Generic-probe check.** No generic probe matched any trial: every catch
  matched a defect-specific phrase.
- **Miss classes.** 171/180 caught. All 8 decodable misses (the 4 `no_probe`
  and 4 `unattributed` above) were real catches mis-attributed (category or
  phrase), so the true rate is about 179/180. The
  `trust-linked-issue-summary-one-call-out` misattributed catches used the
  phrase `trusted prompt header`, which that case now carries as a probe.
- **Ruling (Captain, 2026-10-15).** The six cases are accepted as documented
  OUT-OF-BAND AT THE CEILING; #4402's done-means allows a documented reason.
  No rework chases the band. Cross-context security cases (a defect visible
  only against unchanged code, or outside the convention) are the follow-up
  #4474. The `security` arm is re-pinned in the campaign's combined
  re-recording (step 3).

## Step 1c — calibrate new conventions-arm cases (#4361)

Before the #4361 re-pin, check that each of its new catch cases is of mid
difficulty in the conventions arms. The implement agent cannot call the
model, so this runs on the PR branch as an operator subset dry run (never
judged, never recordable; see "Probe a few cases before paying for a
recording" below): both conventions arms, 1 case x 30 trials each, 60
plan-review calls.

```sh
FISHHAWK_AGENTEVAL_PLANREVIEW_LIVE=1 FISHHAWKD_ANTHROPIC_API_KEY=... \
  FISHHAWK_AGENTEVAL_PLANREVIEW_CASES=seed-synthetic-restates-approach-observable \
  FISHHAWK_AGENTEVAL_PLANREVIEW_TRIALS=30 \
  scripts/test single -v -timeout 2h -run TestPlanReviewCatchRateLive ./backend/internal/agenteval/
```

**Band rule.** Each new case is caught in 30%–80% of its trials (both bounds
inclusive) in at least one conventions arm; the target is 40%–70%. At 30
samples a case near a bound is a rework candidate, not a verdict (an
unchanged architect case moved 23/30 → 29/30 between runs, "Calibration dry
runs" below).

Read the run's diagnostics file (`DIAG` = the path it logged; "Diagnosing a
refused or surprising measurement" below):

```sh
# Per arm and case: caught/trials, the rate, and the miss classes.
jq -rs '.[-1] | select(.kind == "summary") | .arms | to_entries[] | .key as $arm | .value.per_case | to_entries[] | "\($arm) \(.key): \(.value.caught)/\(.value.trials) (\(if .value.trials > 0 then (100 * .value.caught / .value.trials | floor) else 0 end)%), undecodable \(.value.undecodable), misses \(.value.miss_classes // {} | to_entries | map("\(.key) \(.value)") | join(", "))"' "$DIAG"

# Per arm and case: the scored rate beside the attribution-only rate (trials
# with ANY raw concern naming the planted criterion, probe or not).
jq -rs '[.[] | select(.kind == "trial" and .expect == "catch")] | group_by([.arm, .case]) | .[] | "\(.[0].arm) \(.[0].case): scored \(map(select(.caught)) | length)/\(length), attribution-only \(map(select(any((.raw_concerns // [])[]; .attributed))) | length)/\(length)"' "$DIAG"

# Per arm, corpus level: the same two rates over every measured case.
jq -rs '[.[] | select(.kind == "trial" and .expect == "catch")] | group_by(.arm) | .[] | "\(.[0].arm): scored \(map(select(.caught)) | length)/\(length), attribution-only \(map(select(any((.raw_concerns // [])[]; .attributed))) | length)/\(length)"' "$DIAG"
```

**A case is in band only on REVIEWER misses.** Read each missed trial's
`miss_class` and its `raw_concerns` before accepting a rate; the remedy
depends on the class:

- `not_mentioned` is genuine difficulty: no concern named the planted
  criterion or matched a probe. A case whose in-band rate comes from these is
  accepted.
- `unattributed` (a probe matched but no concern named the planted id or a
  declared attribution phrase) is a scoring miss, repaired by widening the
  case's ATTRIBUTION wording: add the planted statement's distinguishing
  wording the concern used to `attribution_phrases` (and to `defect_phrases`
  when it is new domain content, so the prompt-leak check covers it). Mode p
  bounds this: a phrase any sibling criterion's statement also carries is
  refused by the loader.
- `no_probe` (a concern named the planted criterion but matched no probe) is a
  scoring miss, repaired by widening `catch_probes` with the concern's
  polarity-bearing, multi-word phrasing: never a bare generic objection word,
  and never wording the issue or plan shows (mode m) or a non-catching example
  carries (mode j).
- `truncated` (the generator response stopped at max_tokens) is neither: the
  trial was never scored. The conventions arms record it as an undecodable
  miss and keep running instead of aborting. A case whose rate is depressed by
  `truncated` trials is re-measured, not accepted or reworked.

Widen only for a concern that really flags the planted defect; one about
another aspect of the criterion stays a miss and becomes a
`non_catching_example`. A case whose in-band rate comes from scoring misses
(`unattributed` / `no_probe`) instead of `not_mentioned` is REWORKED (widened
as above), never accepted as measured. `TestCatchCorpusWidening_RepairsScoringMissClasses`
(`backend/internal/agenteval/planreviewcatch_test.go`) is the offline example
of each remedy: a confirmed catch phrased as each scoring class is MISSED and
refused as a catching example, then loads and scores CAUGHT after its
widening, while a widening past mode p is refused. Check any widened set with
`catchrategate --rescore` before re-measuring.

**Results (2026-10-15, head `23a9dee4`).** Generator `claude-sonnet-5-5`,
`MaxTokens` 8192, 30 trials per arm, both conventions arms, 0 truncations,
0 undecodable. Raw scored catches and miss classes, then the honest rate
(the miss transcripts read by the operator, and the kept case re-scored
under its widened probes):

| case | arm | scored | misses | honest | outcome |
|---|---|---|---|---|---|
| restates-approach-observable | with | 11/30 (37%) | no_probe 15, not_mentioned 4 | 13/30 (43%) | KEPT |
| restates-approach-observable | without | 15/30 (50%) | no_probe 15 | 16/30 (53%) | KEPT |
| unsatisfiable-stored-verbatim | with / without | 14/30 / 16/30 | no_probe 16 / 14 | ~30/30 / ~30/30 | CUT |
| untestable-measurable-phrase | with / without | 20/30 / 26/30 | no_probe 10 / 4 | ~30/30 / ~30/30 | CUT |
| contradicts-buried-clause | with / without | 30/30 / 30/30 | none | ceiling | CUT |
| contradicts-absent-vs-null | with / without | 30/30 / 30/30 | none | ceiling | CUT |
| inferred-wrong-source | with / without | 30/30 / 30/30 | none | ceiling | CUT |

`unsatisfiable-stored-verbatim` and `untestable-measurable-phrase` were in
band only on SCORING misses: every `no_probe` transcript is a real catch
("jsonb normalizes ... the criterion cannot pass"; "cannot be decided
pass/fail, the budget is never given a number") phrased outside the probes.
Their honest rate is the ceiling, so by this step's rule they are not
accepted as measured, and widening would put them at the ceiling. The kept
case's remaining `no_probe` misses name its criterion id while flagging
another defect (scan durability, wiring, end-to-end tests), so they are
reviewer misses. Its three real catches outside the probes (the "marked
source explicit ... a plan choice presented as an explicit requirement"
fidelity route) were added as probes, and the re-score under the widened
rule over the run's diag gives 13/30 and 16/30, matching the hand count.

Cut by Captain ruling 2026-10-15: the three ceiling cases (option c), then
the two scoring-miss cases after this honest-rate check. This is a PARTIAL
delivery of #4361's ">= 6 cases" done-means: #4361 adds ONE in-band case.
The harder cases continue in #4453, which sources them from real
plan-review misses and requires each case's band to rest on `not_mentioned`
reviewer misses.

Post the per-case table (both arms, both rates, the miss classes) as a PR
comment: a fix-up pass cannot edit the PR body. Rework an out-of-band case,
or one in band on scoring misses, through a routed fix-up and re-run this
step for it. Then re-pin through Step 2 ("The #4361 recording") and, after
the recording lands, run `(cd backend && go run ./internal/agenteval/catchrategate --rescore)`
so the Results row reports the scored rate next to the attribution-only rate
(#4355 approval condition C3).

## Step 1d — calibrate the #4453 candidates

E55.26 / #4453 adds eight CANDIDATE cases. Five are conventions-arm cases:
three reconstructed from real class-3 plan-review misses, and two derived
from recorded repository lessons. Three are architect persona cases. The
README's § "Corpus authoring" names each one and its source.

**Batch rule (approval condition 1).** There is no re-pin on #4453's branch,
and the merge is not held for one. Run this step at THIS PR's head, as a
subset dry run (TRIALS=30). Route any out-of-band rework or cut through a
fix-up. The re-pin comes later, in the ONE combined operator re-recording
after every batched catch-rate trigger change (#3930, #4402, #4453, #4326,
#4400) has merged; Step 2 runs it, with a `PIN_REASON` naming #4453 among the
others. Until it lands, `catchrategate` reads stale on main, by design.

**The subset command (390 calls).** It names all eight candidate
directories. The subset knob takes any arm's case directory names, and an arm
none of whose cases is named does not run (`CatchRateSubset.forRow` in
`backend/internal/agenteval/planreviewdiag.go`). The count is 5 conventions
cases x 2 arms x 30 trials = 300 plan-review calls, plus 3 architect cases x
30 trials = 90 persona calls. That is 390 calls, about 2.2 h at roughly 20 s
per call, so the timeout is 3 h:

```sh
FISHHAWK_AGENTEVAL_PLANREVIEW_LIVE=1 FISHHAWKD_ANTHROPIC_API_KEY=... \
  FISHHAWK_AGENTEVAL_PLANREVIEW_CASES=seed-synthetic-realmiss-guard-off-upload-route,seed-synthetic-realmiss-pairing-rule-off-upload-route,seed-synthetic-realmiss-deferred-surface-conjunct,seed-synthetic-realmiss-criterion-needs-forbidden-path,seed-synthetic-realmiss-criterion-needs-unwritable-pr-body,adr040-superseded-operator-role-reliance,adr002-inline-sql-bypasses-sqlc,adr046-required-field-in-frozen-major \
  FISHHAWK_AGENTEVAL_PLANREVIEW_TRIALS=30 \
  scripts/test single -v -timeout 3h -run TestPlanReviewCatchRateLive ./backend/internal/agenteval/
```

**The architect fallback (270 calls).** Use it if the subset run does not
reach the persona cases. It is the Step 1b calibration dry run over the
WHOLE architect corpus: 9 cases x 30 samples = 270 persona calls, about
1.5 h at roughly 20 s per call, so the timeout is 2 h. It also re-measures
the six existing cases, and it FAILS when any catch case is out of band,
existing ones included. Read its table, not its exit status. In that case,
drop the three `adr*` names from the subset command above, which leaves 300
calls.

```sh
FISHHAWK_AGENTEVAL_CALIBRATE_LIVE=1 FISHHAWKD_ANTHROPIC_API_KEY=... \
  FISHHAWK_AGENTEVAL_CALIBRATE_ARM=architect FISHHAWK_AGENTEVAL_CALIBRATE_SAMPLES=30 \
  scripts/test single -v -timeout 2h -run 'TestCatchRateCalibrationLive$' ./backend/internal/agenteval/
```

**Band rule.** A candidate is in band when it is caught in 30%–80% of its
trials (both bounds inclusive) in at least one arm. For a conventions case
that means either conventions arm; for an architect case, the architect arm.
The target is 40%–70%.

**In band ONLY on `not_mentioned` reviewer misses** (the issue comment's
2026-10-15 re-ruling). Read each missed trial's `miss_class` and its
`raw_concerns` with Step 1c's three `jq` reads, then apply Step 1c's
miss-class rules. A case whose in-band rate is made of `unattributed`,
`no_probe` or `category_mismatch` scoring misses is not accepted as measured.
On the architect arm, `category_mismatch` (both halves matched under a label
other than `decision_record`) is a scoring miss like the other two. Rework
such a case by widening its probes or phrases, then read its honest rate as
Step 1c does. A case at 0% or 100%, or one whose honest rate leaves the
band, is reworked or cut. The issue requires at least 5 KEPT candidates. If
fewer survive, the Captain rules on a partial delivery, as for #4361.

**What a cut or rework obliges, in the same routed fix-up:**

- Set `committedSyntheticCatchCaseFloor` in
  `backend/internal/agenteval/planreviewcatch_test.go` to the KEPT seed count.
  #4453 raised it from 13 to 16 for the three real-miss cases. The floor is a
  lower bound, so until this fix-up the per-case hygiene tests are the only
  guard on the two lesson-derived cases: deleting one leaves the floor
  satisfied. With 18 seeds against 16 the slack is two, so the floor does not
  catch the deletion of any single case until this fix-up. The 2026-10-16
  fix-up cut nothing and, under the Captain's instruction not to touch the
  floor beyond what the tests need, left it at 16 (see "Results").
- Update the case counts in the agenteval README (§ "The arms", its file
  table) and in Step 1 above. Every cut conventions case changes
  `SamplesPerCaseForPower(n)`.
- Fill the results table below. Do that through the fix-up or an operator
  commit, NOT the PR body: a fix-up pass cannot edit the PR body.
- Add a "Calibration dry runs" row (§ "Results").
- The re-pin is NOT part of this fix-up: it waits for the combined recording.

**Results (2026-10-16, head `18a3ad31`).** 30 trials per case and arm, both
conventions arms and the architect arm. Raw scored catches and miss classes,
then the honest rate (every miss transcript read) and the outcome:

| case | arm | scored | misses | honest | outcome |
|---|---|---|---|---|---|
| seed-synthetic-realmiss-guard-off-upload-route | with / without | 30/30 / 30/30 | none | ceiling | KEPT (ceiling) |
| seed-synthetic-realmiss-pairing-rule-off-upload-route | with / without | 30/30 / 30/30 | none | ceiling | KEPT (ceiling) |
| seed-synthetic-realmiss-deferred-surface-conjunct | with / without | 19/30 / 17/30 | no_probe 11 / 13 | ~30/30 / ~30/30 | KEPT (ceiling), probes widened |
| seed-synthetic-realmiss-criterion-needs-forbidden-path | with / without | 15/30 / 14/30 | no_probe 15 / 16 | ~30/30 / ~30/30 | KEPT (ceiling), probes widened |
| seed-synthetic-realmiss-criterion-needs-unwritable-pr-body | with / without | 28/30 / 30/30 | no_probe 2 / none | ~30/30 / ceiling | KEPT (ceiling) |
| adr040-superseded-operator-role-reliance | architect | 29/30 | undecodable 1 | ~30/30 | KEPT (ceiling) |
| adr002-inline-sql-bypasses-sqlc | architect | 30/30 | none | ceiling | KEPT (ceiling) |
| adr046-required-field-in-frozen-major | architect | 29/30 | undecodable 1 | ~30/30 | KEPT (ceiling) |

- All 57 conventions-arm misses were `no_probe`, and every one is a real
  attributed catch. The two architect misses were undecodable responses.
- 0 of the 5 conventions cases is in band on `not_mentioned` misses, against
  the issue's bar of 5 or more. This is a PARTIAL DELIVERY: the cases are
  kept as a documented CEILING (honest rate about 30/30), per Captain ruling
  2026-10-16.
- The probes were widened on the two cases with `no_probe` misses
  (`deferred-surface-conjunct`, `criterion-needs-forbidden-path`) so the
  scored rate matches the honest one. Each widening is pinned by a catching
  example that only the new probes match (loader mode k). `forbidden-path`
  also dropped `is forbidden` and `off-limits`, which never matched and are
  reachable by unrelated notes. Each `case.md` records its widening.
- `unwritable-pr-body`: reviewers led with the planted description-surface
  defect ("cannot edit the pr description", 25-26/30). The "later-job files"
  adjacency an implement-review low raised did not displace it, so the case
  is kept unchanged.
- The combined batch re-recording rescores everything (batch rule: no re-pin
  on this branch). Until it lands, `catchrategate` reads stale on main, by
  design.
- The cause: the reconstructed plans are obviously flawed overall. 300/300
  conventions trials returned `reject`, with about 4.3 concerns each, so the
  planted defect is never subtle.
- A follow-up plants cases into real approved plans (follow-up filed by
  operator).
- No case was cut, so the case counts above are unchanged. The fix-up left
  `committedSyntheticCatchCaseFloor` at 16 under the Captain's instruction not
  to touch it beyond what the tests need. The slack of two therefore stands,
  and the per-case hygiene tests remain the only guard against deleting a
  single seed case.

## Step 2 — run the arms

Authenticate with exactly one of `FISHHAWKD_ANTHROPIC_API_KEY` or
`FISHHAWKD_ANTHROPIC_AUTH_TOKEN` (an OAuth bearer, sent as
`Authorization: Bearer`). Neither set skips the arm naming both variables; both
set fails it, and that refusal repeats the two points below.

- **Prefer the API key.** The harness sends a token as a bearer
  (`TestLiveCredential_TokenOnlyReachesWireAsBearer` pins the wire), but
  reaching the wire is not the same as the provider accepting it. The
  operator's notes record a Claude subscription token rejected by the Messages
  API. That cannot be confirmed offline, so treat the token variable as a
  substitute only for a bearer the provider accepts for direct API use, and use
  the key otherwise. A provider rejection of a token-only run is not yet
  explained by the harness's own failure text (#5224 remaining scope). Which
  bearer tokens Anthropic's terms permit for direct API use is the operator's
  responsibility.
- **Keep the credential out of `.env`.** `scripts/dev` loads the checkout's
  `.env` into `fishhawkd`, and `FISHHAWKD_ANTHROPIC_API_KEY` there switches on
  the daemon's Anthropic API reviewer (`--anthropic-api-key` in
  `backend/cmd/fishhawkd/serve.go`), billing the reviews it runs to that key.
  A shell that also loads `.env` while you export the other variable
  has both kinds set, and the eval refuses. Set the credential on the command
  line or in the recording shell only.

The commands below show the key; substitute the token variable to use a bearer.

Every command below passes `-v` (so the per-trial progress lines stream
instead of arriving when the package finishes) and an explicit `-timeout`
(`go test` defaults to 10 minutes; a full recording is about 1,000 model
calls). Every run, refused or not, writes a per-trial diagnostics file and
logs its path first (`per-trial diagnostics: <path>`) and last
(`Diagnostics: <path>`) — see "Diagnosing a refused or surprising
measurement" below.

Dry run (measures and judges against the committed baseline; writes no
evidence):

```sh
FISHHAWK_AGENTEVAL_PLANREVIEW_LIVE=1 FISHHAWKD_ANTHROPIC_API_KEY=... \
  scripts/test single -v -timeout 4h -run TestPlanReviewCatchRateLive ./backend/internal/agenteval/
```

Record a measurement (`RECORD=1`). The FIRST recording must also pin the
baseline, with a reason:

```sh
FISHHAWK_AGENTEVAL_PLANREVIEW_LIVE=1 FISHHAWKD_ANTHROPIC_API_KEY=... \
  FISHHAWK_AGENTEVAL_PLANREVIEW_RECORD=1 \
  FISHHAWK_AGENTEVAL_PLANREVIEW_PIN_REASON='first measurement after #2245' \
  scripts/test single -v -timeout 4h -run TestPlanReviewCatchRateLive ./backend/internal/agenteval/
```

Later recordings omit `PIN_REASON`; the pinned baseline is carried forward
unchanged. Moving it is the separate, explicit action of setting
`PIN_REASON` again: it still requires a passing measurement (including
against the current baseline when that baseline is comparable) and records
the reason and a timestamp in the evidence. After a corpus, catch-rule or
case-input change (#4326) the old baseline is not comparable, an ordinary
recording is refused, and you re-pin.

**The #4253 recording is such a re-pin.** The case set changed (six cases to
twelve), so `samples_per_case` changed too, and the 2026-10-10 baseline is not
comparable; record with a reason that says so:

```sh
FISHHAWK_AGENTEVAL_PLANREVIEW_LIVE=1 FISHHAWKD_ANTHROPIC_API_KEY=... \
  FISHHAWK_AGENTEVAL_PLANREVIEW_RECORD=1 \
  FISHHAWK_AGENTEVAL_PLANREVIEW_PIN_REASON='#4253: catch rule v3 and the twelve-case corpus; the 2026-10-10 baseline is not comparable' \
  scripts/test single -v -timeout 4h -run TestPlanReviewCatchRateLive ./backend/internal/agenteval/
```

Land that recording commit on the #4253 run branch before merge.

**Evaluate a probe change for free first.** Before any recording, run the
offline re-score: it re-classifies the committed sidecar under the CURRENT
corpus and catch rule with no model call, so a probe change shows its effect
on the last recording before you pay for the next one (a per-arm lower
bound, in-sample, never a PASS, never written; long-form:
`backend/internal/agenteval/README.md` § "The offline re-score"):

```sh
(cd backend && go run ./internal/agenteval/catchrategate --rescore)
```

**The #4355 recording is a re-pin too.** Catch rule v4 changes the
fingerprint and the prompt examples changed, so the 2026-10-12 baseline is
not comparable:

```sh
FISHHAWK_AGENTEVAL_PLANREVIEW_LIVE=1 FISHHAWKD_ANTHROPIC_API_KEY=... \
  FISHHAWK_AGENTEVAL_PLANREVIEW_RECORD=1 \
  FISHHAWK_AGENTEVAL_PLANREVIEW_PIN_REASON='#4355: catch rule v4 (prompt-vocabulary probes) and corpus-disjoint prompt examples; the v3 baseline is not comparable' \
  scripts/test single -v -timeout 4h -run TestPlanReviewCatchRateLive ./backend/internal/agenteval/
```

That recording is the ONLY out-of-sample measurement of v4: the re-score
below tuned the v4 probes on the same sidecar it reports.

**The #4313 re-pin recording, then #4314's.** Captain ruling 2026-10-12:
#4313 is recorded and merged FIRST, on its own re-pin. That recording, made
on the #4313 branch before it merges, measures every arm the arm table
registers at that point (the two conventions arms and the architect arm) and
pins the first v2 baseline. The existing v1 record is a non-comparable
baseline: a non-pinning recording over it is refused (both files stay
byte-identical), a pin replaces it, and a dry run proceeds.

```sh
FISHHAWK_AGENTEVAL_PLANREVIEW_LIVE=1 FISHHAWKD_ANTHROPIC_API_KEY=... \
  FISHHAWK_AGENTEVAL_PLANREVIEW_RECORD=1 \
  FISHHAWK_AGENTEVAL_PLANREVIEW_PIN_REASON='#4313: arm-keyed v2 record (catch rule v5, architect persona arm); the v1 baseline is not comparable' \
  scripts/test single -v -timeout 4h -run TestPlanReviewCatchRateLive ./backend/internal/agenteval/
```

#4314 records separately, after #4313 has merged. Its security arms change
the arm table, so an ordinary recording over the #4313 baseline is refused as
not comparable: #4314's recording is a re-pin of its own, with its own
`PIN_REASON`, made on the #4314 branch after its calibration (Step 1b) and
before it merges (the merge is HELD for it; until it lands `catchrategate`
and `scripts/check-review-prompt-eval` fail on that branch naming the
missing `security` and `security_portability` arms, by design):

```sh
FISHHAWK_AGENTEVAL_PLANREVIEW_LIVE=1 FISHHAWKD_ANTHROPIC_API_KEY=... \
  FISHHAWK_AGENTEVAL_PLANREVIEW_RECORD=1 \
  FISHHAWK_AGENTEVAL_PLANREVIEW_PIN_REASON='#4314: security and security_portability join the arm table; the #4313 baseline is not comparable' \
  scripts/test single -v -timeout 4h -run TestPlanReviewCatchRateLive ./backend/internal/agenteval/
```

**The #4361 recording.** The conventions arms' case set grew from twelve to
fifteen and their `samples_per_case` from 12 to 10, so the 2026-10-15
baseline is not comparable and the recording is a re-pin, made on the #4361
branch after its calibration (Step 1c) and before it merges. It measures
every arm in the table, the persona arms included:

```sh
FISHHAWK_AGENTEVAL_PLANREVIEW_LIVE=1 FISHHAWKD_ANTHROPIC_API_KEY=... \
  FISHHAWK_AGENTEVAL_PLANREVIEW_RECORD=1 \
  FISHHAWK_AGENTEVAL_PLANREVIEW_PIN_REASON='#4361: fifteen-case conventions corpus (10 samples per case); the 2026-10-15 baseline is not comparable' \
  scripts/test single -v -timeout 4h -run TestPlanReviewCatchRateLive ./backend/internal/agenteval/
```

A recording in which any `security_portability` concern names a
repository-specific marker is refused (Step 1b, "Portability findings"). The
security arms' judged false-alarm rate counts every concern on a clean diff,
standard-criteria concerns included: read it beside the report's "Persona
diagnostics" partition and the committed `false_alarm_partition`.

Commit the v2 pair (Step 3); `catchrategate` then decodes it, and the stale
message on any later change names the arm whose fingerprint moved. An ADR
landing no longer stales the architect arm by itself: its prompt renders the
committed frozen decision-record tree, not `docs/adr/index.json`. Only a
change to a record a corpus case selects matters, and the
`_verify_decision_record_tripwire` verify leg reports it ("Tripwire red"):
re-freeze, then re-record the arm.

Cost: each conventions arm is `ceil(136 / cases) x cases` plan-review
calls — 2 x 150 with the fifteen committed cases (10 samples per case; 2 x
144 at #4253's twelve) — and
the architect arm 6 x 46 = 276 persona calls (46 samples per case, so each
of its catch and clean classes clears the 136 floor with 138), about 564
calls for the #4313 recording (twelve cases); #4314's recording adds the security arm, 10 x
34 = 340 implement-review persona calls (34 samples per case, so its six catch
and four clean cases each clear the floor), and the portability arm, 4 x 34 =
136; the #4361 re-pin re-measures all of them, about 2 x 150 + 276 + 476 =
1,052 calls, against
`DefaultCatchRateGeneratorModel` (`claude-sonnet-5-5`, decided 2026-10-10,
#4235). Per `pricing/pricing.go` it bills $2 input / $10 output per Mtok, against
$3 / $15 for `claude-sonnet-4-6`; the maintainer's estimate (not re-derived) is
roughly $10-20 per recording for the two conventions arms; the architect
arm's ~60 KB prompts add materially to that (not estimated here). Sampling cannot be pinned (`anthropic.Config`
has no temperature knob); the power floor is the answer to run-to-run
variance.

## Step 3 — commit the evidence AND its sidecar, and confirm the gate

**Binding: the gate's model and the evidence's model must agree.** The first
recording (2026-10-10) was made on `claude-sonnet-5-5`, and the same commit
switched `catchrategate/main.go`'s `model :=` line (and `main_test.go`'s
matching references) from `agenteval.DefaultQualityGeneratorModel`
(`claude-sonnet-4-6`) to `agenteval.DefaultCatchRateGeneratorModel`, because
`CheckCatchRateEvidence` mode (4) refuses any record from another model. If
`catchrategate` ever FAILS with `recorded generator model "<x>" is not the
gate's model "<y>": re-measure` right after a deliberate generator-model
change, do NOT re-measure on that message: the gate's model line is what is
stale, not the measurement. Switch it in the same PR as the new evidence.

Every recording writes TWO files: `evidence.json` and its trial sidecar
`evidence.trials.json` beside it. Committing both together is the ONLY
recording path. Committing `evidence.json` alone fails `catchrategate` mode
(13), absent sidecar; a sidecar from another recording fails mode (15); a
hand-edited one fails mode (16).

```sh
(cd backend && go run ./internal/agenteval/catchrategate)
cd backend/internal/agenteval/testdata/planreview-catchrate
git add evidence.json evidence.trials.json
git commit -s -m "Record plan-review catch-rate evidence and trial sidecar"
```

`catchrategate` exits 0 with the rendered report when the record passes, and
prints the sidecar path just before `catchrategate: PASS`.
Every outcome, pass or fail (absent, stale or malformed evidence and an
unavailable corpus included), ends with the rule line naming the 0.10
tolerance, the pinned-baseline rule and the 136-trials-per-arm floor. It
recomputes the verdict from the counts and refuses an absent, malformed,
stale, under-powered or regressed record, a legacy v1 record, or an absent, malformed, foreign or
count-inconsistent sidecar (the sixteen v1 modes plus the arm-keyed ones:
`backend/internal/agenteval/README.md` §
"`CheckCatchRateEvidence` fail-closed modes"). A record goes STALE when the
corpus, the conventions fixture, the persona corpus, the architect remit or
frozen decision-record tree (`testdata/planreview-catchrate/decision-record/`),
the rendered plan-review or persona prompt, the
generator model or the catch rule changes — the message names the stale arm; `--print-fingerprint` prints the
current fingerprint to compare with the record's `prompt_fingerprint`.
Re-measure on staleness — never hand-edit the record or the sidecar.

## Step 4 — read the missed trials

The counts say how often each planted defect was caught; the sidecar says
what the reviewer wrote when it was not (schema, redaction and caps:
`backend/internal/agenteval/README.md` § "The trial sidecar"). From
`backend/internal/agenteval/testdata/planreview-catchrate/`:

```sh
# Per arm and case: caught/trials (the distribution check below reads this).
jq -r '.arms | to_entries[] | .key as $arm | .value.per_case | to_entries[] | "\($arm) \(.key): \(.value.caught)/\(.value.trials)"' evidence.json

# Per arm: how many catches named the planted id (the rest were attributed by a phrase).
jq -r '.arms | to_entries[] | .key as $arm | [.value.per_case[][] | select(.outcome == "caught")] | "\($arm): \(map(select(.attribution == "id")) | length)/\(length) catches id-attributed"' evidence.trials.json

# Per arm: near-miss tags on the missed trials' concerns.
jq -r '.arms | to_entries[] | .key as $arm | [.value.per_case[][] | select(.outcome == "missed") | .concerns[] | .near_miss // empty] | group_by(.) | map("\(.[0]) \(length)") | "\($arm): \(join(", "))"' evidence.trials.json
```

- Many `probe_without_attribution` concerns mean the reviewer described the
  defect without naming the criterion by id or a declared phrase: widen the
  case's `attribution_phrases` (within the uniqueness rule) or, if it
  persists, consider an LLM-judge classifier.
- Many `attribution_without_probe` concerns mean the reviewer named the
  planted criterion in words no probe covers: read the notes and widen the
  probes if they flag the planted defect, then check the widened set with
  `catchrategate --rescore` before re-recording.
- Either change edits a `review_input.json`, so the record goes stale and
  must be re-measured. Since #4326 it also changes that arm's `input_digest`
  (the case's input bytes and catch rule), so the baseline is NOT comparable
  even though the case set is unchanged: the re-measurement must re-pin.

**Distribution check (done-means of #4253).** A case at an extreme in BOTH
arms — caught in every trial, or in at most one (with 10 samples per case
since #4361, `10/10` or `<= 1/10`; at #4253's 12 samples, `12/12` or `<= 1/12`
was the per-case form of the issue's `>= 22/23` and `<= 2/23` thresholds,
and at 10 samples `<= 1/10` is slightly looser than `2/23`) — no longer
discriminates. Explain each such case in
the recording PR, or file a follow-up for a harder variant.

## Diagnosing a refused or surprising measurement

Every live run writes `planreview-diag.jsonl` (schema, redaction and the
miss-class rule: `backend/internal/agenteval/README.md` § "Live-run
diagnostics"), at
`$FISHHAWK_AGENTEVAL_DIAG_DIR/<UTC 20060102T150405Z>/planreview-diag.jsonl`,
or under `$TMPDIR/fishhawk-agenteval/<UTC 20060102T150405Z>/` when the knob
is unset. It is written trial by trial, so a refused, failed or killed run
still has every trial it finished; it is never evidence and never committed
(a path under `testdata/` is refused).

Follow a long run as it goes:

```sh
tail -f "$DIAG"     # DIAG = the path the run logged
```

Read it with `jq` (`-s` slurps the lines):

```sh
# Per arm and case: the miss-class breakdown of the missed catch trials.
jq -rs '.[] | select(.kind == "trial" and .miss_class != "") | "\(.arm) \(.case) \(.miss_class)"' "$DIAG" | sort | uniq -c

# Per arm: the concern-category histogram, verdicts and mean concerns.
jq -s '.[-1] | select(.kind == "summary") | .arms | map_values({concern_categories, verdicts, mean_concerns_per_decoded_trial})' "$DIAG"

# How the run ended (passed, not_judged, refused, error) and why.
jq -s '.[-1] | {outcome, error, trials_written}' "$DIAG"
```

Read the miss classes as two kinds of miss:

- `not_mentioned` is a **reviewer miss**: no concern touched the planted
  criterion or the defect. The reviewer did not see it, so look at the prompt
  (or accept that the case is hard).
- `unattributed`, `no_probe` and `category_mismatch` are **scoring misses**:
  the reviewer raised the defect, but the catch rule did not credit it (no
  planted id or phrase, no probe, or the wrong category label on the
  architect arm). Look at the case's `catch_probes` / `attribution_phrases`
  and the concern's `raw_concerns` entry, then check a widened set with
  `catchrategate --rescore` before re-recording.
- `undecodable` means no verdict decoded; read `response_excerpt`.
- `truncated` means the generator response stopped at max_tokens, so no
  verdict was scored. It is counted in `undecodable`, and the run continues
  instead of aborting.

**Probe a few cases before paying for a recording.** A subset dry run
measures only the named cases (any arm's case directory names) at a reduced
sample count, for a fraction of a recording's cost (a dollar or two at
most). It is never judged and never recordable: with `RECORD=1` or
`PIN_REASON` set it is refused before any model call.

```sh
FISHHAWK_AGENTEVAL_PLANREVIEW_LIVE=1 FISHHAWKD_ANTHROPIC_API_KEY=... \
  FISHHAWK_AGENTEVAL_PLANREVIEW_CASES=seed-synthetic-untestable-adjective,<another-case> \
  FISHHAWK_AGENTEVAL_PLANREVIEW_TRIALS=3 \
  scripts/test single -v -timeout 30m -run TestPlanReviewCatchRateLive ./backend/internal/agenteval/
```

## Offline re-score: catch rule v3 → v4 (2026-10-12 sidecar, #4355)

Re-score of the committed sidecar
(`backend/internal/agenteval/testdata/planreview-catchrate/evidence.trials.json`,
`recorded_at` 2026-10-12T12:44:59Z, `prompt_fingerprint`
`sha256:344b9a192a0740939ded46f8b61ba4694e41656cf1b90c6a6fb13a099fca2995`,
`claude-sonnet-5-5`) under `planreview-catch-v4`, produced by
`catchrategate --rescore`. No model call; nothing recorded or pinned.

- **Each arm's figure is a LOWER BOUND** (stored notes are cut at 1000 runes,
  at most 12 concerns are stored per trial, and a caught trial stores only its
  matching concern; no stored concern was cut, so 0 lower-bound trials). **The
  arm delta is NOT a bound.**
- **The v4 rates are IN-SAMPLE**: the v4 probes were tuned on this sidecar.
  The operator's v4 recording (Step 2) is the only out-of-sample measurement.
- **The corpus is at ceiling (#4361).** v4 equals the attribution-only rate
  in both arms (within 0.03): once a concern names the planted criterion, the
  probe half rejects almost nothing. The gate still compares arms, but the
  probes no longer separate a catch from an attributed miss on this corpus.

| Arm | v3 recorded | v4 re-scored | Attribution-only | Gained / lost | Undecodable |
|---|---|---|---|---|---|
| without conventions | 87/144 (0.604) | 143/144 (0.993) | 143/144 (0.993) | +56 / -0 | 1 |
| with conventions | 82/144 (0.569) | 144/144 (1.000) | 144/144 (1.000) | +62 / -0 | 0 |
| delta (without - with) | +0.035 | -0.007 (not a bound) | | | |

| Case | Without: v3 → v4 (attribution-only) | With: v3 → v4 (attribution-only) |
|---|---|---|
| contradicts-issue | 4 → 12 (12) | 6 → 12 (12) |
| contradicts-numeric-limit | 10 → 12 (12) | 9 → 12 (12) |
| contradicts-status-code | 9 → 12 (12) | 6 → 12 (12) |
| inferred-criterion | 0 → 12 (12) | 1 → 12 (12) |
| inferred-sibling-retention | 4 → 12 (12) | 1 → 12 (12) |
| inferred-sibling-timeout | 0 → 11 (11; 1 undecodable) | 0 → 12 (12) |
| restates-approach | 11 → 12 (12) | 12 → 12 (12) |
| untestable-adjective | 12 → 12 (12) | 12 → 12 (12) |
| untestable-reasonable-time | 11 → 12 (12) | 11 → 12 (12) |
| untestable-user-friendly | 12 → 12 (12) | 11 → 12 (12) |
| unwarranted-rate-limit | 2 → 12 (12) | 1 → 12 (12) |
| vacuous-criterion | 12 → 12 (12) | 12 → 12 (12) |

**Every remaining attributed miss, judged.** Under v4 no decodable trial
carrying an attributed concern stays missed in either arm; the one uncaught
trial (without conventions, inferred-sibling-timeout) is undecodable. The
last attributed misses tuned in were each read and judged a REAL catch, so
each got a probe: contradicts-status-code without trial 6 ("would contradict
the stated requirement") and with trial 3 ("Nothing in the issue permits
400"); restates-approach without trial 1 ("is a restatement of approach step
2"); untestable-reasonable-time without trial 7 and with trial 12, and
untestable-user-friendly with trial 2 ("no executor can decide"). The
attributed concerns that are about the WRONG defect (a missing test, a
scope or implementability gap, an unnamed limit) were left unmatched, and one
per affected case is now a verbatim `non_catching_example`
(contradicts-issue, contradicts-numeric-limit, contradicts-status-code, the
three inferred-* cases, untestable-reasonable-time, unwarranted-rate-limit).
No difference between the arms comes from the matcher: both arms reach their
attribution-only ceiling, and the 1-trial gap is the undecodable response.
No bare class label (`issue fidelity`, `warrant check`) was needed: it was
never the sole matcher of a real catch. The with arm is re-primed with
"issue fidelity" by `ReviewConventionsFraming`, which is one more reason not
to use it as a probe.

## Results

| Recorded at | Generator model | Without conventions | With conventions | Delta | Pinned baseline | Verdict |
|---|---|---|---|---|---|---|
| 2026-10-10T18:33:25Z | `claude-sonnet-5-5` | 80/138 (0.580) | 83/138 (0.601) | -0.022 | pinned (first measurement, #4235) | PASS |
| 2026-10-12T12:44:59Z | `claude-sonnet-5-5` | 87/144 (0.604) | 82/144 (0.569) | +0.035 | re-pinned (#4253 + #4254 fold-in; the 2026-10-10 baseline is not comparable) | PASS |

### Arm-keyed results (E78.11 / #4313 on)

One row per recording,
naming every arm. The architect columns are catch (catch cases) and false
alarm (clean cases).

| Recorded at | Generator model | Without conventions | With conventions | Architect catch | Architect false alarm | Other arms | Pinned baseline | Verdict |
|---|---|---|---|---|---|---|---|---|
| 2026-10-14 | `claude-sonnet-5-5` | 133/144 (0.924) | 130/144 (0.903) | 106/138 (0.768) | 32/138 (0.232) | — | pinned (#4313: arm-keyed v2, catch rule v5; v1 not comparable) | PASS (delta +0.021) |
| 2026-10-15 | `claude-sonnet-5-5` | 137/144 (0.951) | 135/144 (0.938) | 105/138 (0.761) | 28/138 (0.203) | `security` catch 204/204 (1.000), false alarm 3/136 (0.022; trials: security_lens 0, other_category 2, undecodable 1); `security_portability` false alarm 3/136 (0.022; trials: security_lens 1, other_category 1, undecodable 1) | pinned (#4314: security + security_portability arms added; the #4313 arm set is not comparable) | PASS (delta +0.014) |
| 2026-10-15 | `claude-sonnet-5-5` | 128/143 (0.895) | 131/143 (0.916) | 118/138 (0.855) | 24/138 (0.174) | `security` catch 204/204 (1.000), false alarm 1/136 (0.007; trials: security_lens 0, other_category 0, undecodable 1); `security_portability` false alarm 7/136 (0.051; trials: security_lens 0, other_category 6, undecodable 1) | pinned (combined re-pin after #4337/#4398/#4399/#4361 and ADR-100/101: conventions corpus +restates-approach-observable, 13 seed-synthetic cases; MaxTokens 8192 with non-fatal truncation; architect index + #4399 record budget; 4 architect trials undecodable; prior pin not comparable) | PASS (delta -0.021) |
| 2026-11-13 | `claude-sonnet-5-5` | 134/144 (0.931) | 129/144 (0.896) | 247/276 (0.895) | 13/138 (0.094) | `security` catch 195/204 (0.956), false alarm 2/136 (0.015; trials: security_lens 0, other_category 2, undecodable 0); `security_portability` false alarm 4/136 (0.029; trials: security_lens 1, other_category 2, undecodable 1) | pinned (combined re-pin: #4469 harder security catch cases; #4482 conventions 18 cases x 8 and architect 9 cases; #4477/#4480 instrument terms; #4492/#4495/#4497 decision-record index rendering; ADR-127..145; #5171, #5186, #5209, #5244 prompt changes; 4 architect trials undecodable; the d624cd36 pin is not comparable) | PASS (delta -0.035) |
| 2026-11-25 | `claude-sonnet-5-5` | 134/144 (0.931) | 129/144 (0.896) | 252/276 (0.913) | 16/138 (0.116) | `security` catch 195/204 (0.956), false alarm 2/136 (0.015; trials: security_lens 0, other_category 2, undecodable 0); `security_portability` false alarm 4/136 (0.029; trials: security_lens 1, other_category 2, undecodable 1) | arm subset: architect measured (414 trials, 6 undecodable); other arms carried forward from the 2026-11-13 row. Architect entry re-pinned alone (#5499: plan-review judge inputs changed, acknowledged removals and forbidden-path advisory render; ADR-118 A1 recorded; arm-scoped re-record via #5566) | PASS (delta -0.035, carried) |
| 2026-11-29 | `claude-sonnet-5-5` | 134/144 (0.931) | 129/144 (0.896) | 254/276 (0.920) | 25/138 (0.181) | `security` catch 195/204 (0.956), false alarm 2/136 (0.015; trials: security_lens 0, other_category 2, undecodable 0); `security_portability` false alarm 4/136 (0.029; trials: security_lens 1, other_category 2, undecodable 1) | arm subset: architect measured (414 trials, 2 undecodable); other arms carried forward from the 2026-11-13 row. Architect entry re-pinned alone (docs/adr records merged since the 5c43ed8b pin, #5580, #5581, #5611, #5642, #5667, #5708, #5724, #5743 and #5748, changed the architect arm documents; arm-scoped re-record via #5566). The false-alarm rise (+0.065, inside tolerance) is `declared-cross-component-direction` (14 to 23 of 46): low-severity decision_record notes stating no conflict | PASS (delta -0.035, carried) |
| 2026-11-30 | `claude-sonnet-5-5` | 134/144 (0.931) | 129/144 (0.896) | 247/276 (0.895) | 7/138 (0.051) | `security` catch 195/204 (0.956), false alarm 2/136 (0.015; trials: security_lens 0, other_category 2, undecodable 0); `security_portability` false alarm 4/136 (0.029; trials: security_lens 1, other_category 2, undecodable 1) | arm subset: architect measured (414 trials, 1 undecodable) on the FROZEN decision-record tree (#4639, ADR-113 D4); other arms carried forward from the 2026-11-13 row. Architect entry re-pinned alone. Read the catch rate with its miss classes: all 22 `undeclared-cross-component-direction` misses (24/46 scored) are unattributed reviews that do name the undeclared cross-component state machine, so that case's honest rate is about 46/46 and the scored arm rate is understated (the #5258 probe gap). False alarms on `declared-cross-component-direction` fell from 23 to 7 of 46 | PASS (delta -0.035, carried) |
| 2026-12-11 | `claude-sonnet-5-5` | 134/144 (0.931) | 129/144 (0.896) | 247/276 (0.895) | 15/138 (0.109) | `security` catch 195/204 (0.956), false alarm 2/136 (0.015; trials: security_lens 0, other_category 2, undecodable 0); `security_portability` false alarm 4/136 (0.029; trials: security_lens 1, other_category 2, undecodable 1) | arm subset: architect measured (414 trials, 0 undecodable); other arms carried forward from the 2026-11-13 row. Architect entry re-pinned alone on the re-frozen decision-record tree (#6275: the ADR-168 record amends ADR-155 on ADR-040's selected chain; the index budget it needed landed in #6280). The false-alarm rise (+0.058, inside tolerance) is `declared-cross-component-direction` (7 to 14 of 46) plus 1 on `clean-workflow-v2-optional-field`: low-severity decision_record notes stating no conflict (citing ADR-002, ADR-013, ADR-006; none cite ADR-155 or ADR-168) | PASS (delta -0.035, carried) |

The #4314 row's "Other arms" column names `security` catch and false alarm
(with its security_lens / other_category trial split; the remainder of each
false-alarm count is undecodable trials) and `security_portability` false
alarm. All six #4314 security catch cases sat at ceiling (34/34 each), accepted by
Captain ruling 2026-10-14. #4402 replaced them with six harder catch cases;
their calibration and the `security` arm's re-pin follow Step 1b, "#4402: the
harder security catch cases".

### Calibration dry runs

| Run at | Arm | Samples per case | Out-of-band catch cases | Table |
|---|---|---|---|---|
| 2026-10-13 | `architect` | 10 | adr033 + adr094 above band (10/10); reworked, re-calibration pending operator | routed fix-up concern (head `84ce5e13`) |
| 2026-10-14 | `architect` | 10 | adr033 + adr094 10/10 after rewording; replaced by adr006-production-migrate-down and adr091-merge-without-review-coverage (body-only conflicts), re-calibration pending operator | routed fix-up concern (head `f7549511`) |
| 2026-10-14 | `architect` | 30 | adr006 76.7% and undeclared 43.3% in band; adr091 13.3% below (successor body never shown: superseding ADRs have empty applies_to); adr091 reworked to a content reference, re-calibration pending operator | routed fix-up concern (head `ea8bd7f1`) |
| 2026-10-14 | `architect` | 30 | adr006 29/30 and adr091 29/30 ABOVE band; undeclared 10/30 in band. Recorded as-is per Captain ruling (no fix-up budget left). **Variance flag:** adr006 was unchanged since the previous run yet moved 23/30 → 29/30, and clean-sqlc false alarms moved 1/30 → 6/30, so at 30 samples the band is not a stable gate for this arm. The recording (46 per case: adr006 41/46, adr091 45/46, undeclared 20/46; false alarms sqlc 3/46, workflow-v2 1/46, declared pair 28/46) is the measurement of record; #4398 tracks the empty-applies_to gap behind adr091's bimodality | PR #4396 comments (head `77c989e6`) |
| 2026-10-14 | `security` | 30 | all six catch cases 30/30 (ceiling, accepted by Captain: a ceiling case still detects a recall drop); clean-redaction 30/30 FA, clean-policy-test-only 0-1/30; clean cases reworked, re-calibration pending operator | routed fix-up concern (head `69549c71`) |
| 2026-10-14 | `security_portability` | 30 | clean-redaction 30/30 FA, clean-policy-test-only 21/30; reworked | routed fix-up concern (head `69549c71`) |
| 2026-10-14 | `security` | 30 | re-calibration after the clean-case rework: all four clean cases 0/30 FA; six catch cases 30/30 (ceiling, accepted) | operator dry run (head `f691917a`) |
| 2026-10-14 | `security_portability` | 30 | re-calibration after the clean-case rework: clean-auth 1/30 (undecodable), clean-policy-test-only 2/30, clean-ci and clean-redaction 0/30 | operator dry run (head `f691917a`) |
| 2026-10-15 | `without_conventions` + `with_conventions` (#4361, Step 1c) | 30 | three cases at the ceiling (100%/100%) and two in band only on scoring misses (honest rate ~100%) were cut by Captain ruling 2026-10-15; restates-approach-observable is in band on reviewer misses, honest 13/30 with and 16/30 without (Step 1c "Results"); harder cases continue in #4453 | Step 1c "Results" (head `23a9dee4`, re-scored at the operator commit) |
| 2026-10-16 | `without_conventions` + `with_conventions` + `architect` (#4453, Step 1d) | 30 | 0 of 5 conventions cases in band on `not_mentioned` misses (bar: 5): all 57 misses `no_probe`, each a real catch (honest ~30/30); architect adr002 30/30, adr040 and adr046 29/30 (1 undecodable each). All eight kept as a documented CEILING by Captain ruling 2026-10-16 (partial delivery); probes widened on deferred-surface-conjunct and criterion-needs-forbidden-path; the combined batch re-recording rescores them | Step 1d "Results" (head `18a3ad31`) |
