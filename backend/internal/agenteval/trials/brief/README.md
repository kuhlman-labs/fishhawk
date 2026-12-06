# Matched implementer brief pilot

Compare the current and short render from #6113 using Fishhawk's archived
approved plan and approval comment for each issue. The committed plan JSON
came from Fishhawk's get-plan response for the run named in replay.py.
The base and stage coordinates come from the PR-open audit entry. The
checked-in compliance export identifies the first-pass documentation case
(#1383) and the code case that historically needed a fix-up (#1472). These
are purposively selected cases with locally recoverable plans and bases.

Predeclared budget: four implementer calls, USD 1.00 target per call,
600 seconds each, Claude Sonnet 5.5 with medium effort. The CLI evaluates
its spend limit at request boundaries, so the final request can overshoot.
Both arms receive identical tools and approval inputs. Each starts in a fresh
snapshot with no remote, future commits or issue lookup. The runner's
out-of-tree sidecars, shell and automatic fix-up loop are unavailable in this
pilot. Record these limits and distinguish partial implementation from a pass.

Build the renderer from the #6113 branch. From this checkout run:

```sh
python3 backend/internal/agenteval/trials/brief/replay.py /absolute/path/to/fishhawk-trial-brief /new/output/directory
```

Give a reviewer only the blind directory, plans and approval conditions.
Score each patch against the approved outcome, scope and acceptance
checks. Record reasons and any unvalidated criteria before opening
receipts.jsonl. Missing billed usage is unknown. Compare total estimated
spend over all attempts divided by independently accepted changes, elapsed
time and interventions. Count scope violations and failed attempts. With two
pairs, report paired differences and their range. This pilot cannot establish
non-inferiority or justify a production default. Report retain if the short
brief fails a binding constraint the current brief meets, otherwise
inconclusive pending independent acceptance and a larger powered trial.

Freeze the blind review as a JSON object keyed by candidate label. Each value
contains `verdict` (accepted, failed or undecidable), `reason`, and the observed
integer `captain_interventions`. Include failed attempts. Unblind with
`python3 score.py /path/to/receipts.jsonl /path/to/reviews.json` from this
directory. A missing price suppresses that arm's cost ratio. A mismatched
base, model or review set stops the comparison. The original #1472 fix-up
references a later scope amendment. This pilot starts at initial approval;
a needed mid-stage amendment is an intervention to record during review.

## Archived evidence

The archived first-pass issue #1383 has $3.3761 of estimated model cost, one
recorded operator decision and zero fix-ups. Issue #1472 has $7.5541, four
recorded operator decisions and one fix-up. The historical ledger has no
independent acceptance verdict for either run. Reproduce these figures with
the historical cohort and reporter in #6112. They describe the selection of
cases and establish neither a baseline acceptance rate for this trial nor
a between-arm cost difference.
