# Fix-up resource feedback trial

This offline experiment exposes a local meter to the implementing agent and
tests optional working notes on one historical long fix-up. The historical
case is run `678cdf27-23d1-4806-a854-c0e94338c53e`, whose fix-up was requested
at 19:04:44 and pushed at 20:10:34 Eastern on July 1, 2026. That 66-minute
interval includes waiting. The requested deliverable was three tests for
graceful failure paths in `backend/internal/server/acceptance_precheck_test.go`.
The audit export in `docs/compliance` supplies the original review concern.
Each candidate starts at the original pre-fix-up PR head.

From the repository root:

```sh
git fetch origin f8bb904418ef1c043531095488e405c5081a6c63
go build -o /tmp/fishhawk-trial-meter ./runner/cmd/fishhawk-trial-meter
python3 runner/cmd/fishhawk-trial-meter/trial/replay.py /tmp/fishhawk-trial-meter /new/private-output
```

The three randomized arms use the same Claude model, medium effort, local
file tools, 600-second timeout and USD 1.00 CLI spend target per invocation.
The final request can overshoot. Baseline sees the concern. Meter also sees
the path of an updated JSON file. Notes additionally offers an optional
working file in that stage's private temporary directory. Notes never cross
candidate boundaries or enter the candidate patch. Production budgets,
session resume eligibility and signed audit traces are independent of the
experiment.

The meter reads an observation from stdin and emits a JSON display record.
It sums each request's latest reported token counts with Fishhawk's pinned
cache-aware prices. Missing or unknown-model usage, absent cache counters,
unsupported one-hour cache pricing and observations older than 60 seconds
yield null spend and null remaining budget. Elapsed time remains visible.
A missing stage limit leaves the remaining budget unknown. These are
observed-request estimates; in-flight usage can arrive later. The CLI's final
usage receipt is the comparison input. Its billed amount, when unavailable,
must be reported as unknown.

Review the three blinded patches against the original concern and run the
three tests on each candidate before inspecting `receipts.jsonl`. Compare
validated acceptance, out-of-scope files, total spend, elapsed time, human
interventions, and whether a working note was used. A single matched case can
identify a failure or justify a larger trial. It cannot establish that a
production default improves acceptance or cost.
