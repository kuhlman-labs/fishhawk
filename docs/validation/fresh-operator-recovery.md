# Fresh-operator recovery walk

Any recovery mechanism that meets D2 qualifies. Judge evidence at decision time and attribute decisions by subject and credential kind. Record receipts, situation fields and attempt IDs when the deployment exposes them. See [ADR-163 D1, D2 and D5](../adr/163-alpha-exit-responsibilities-and-recovery-test.md#recommendation) and [ADR-164 D3](../adr/164-operator-action-receipts-and-situation-read.md#recommendation).

For each live takeover, post one sanitized record on the [E73 alpha tracker](https://github.com/kuhlman-labs/fishhawk/issues/3694).

The working budget for preparing and checking this procedure is **40 minutes**. Allow 17 minutes to draft the guide and its operating-model link, 8 to test the filter on synthetic JSON Lines, 7 to rehearse scoring with synthetic walks, and 8 for link, repository and focused verification checks. Live trials have their own schedules. Keep live capture, dispatch and E73 posting outside documentation verification. Synthetic evidence can test the filter and scoring. Live event coverage, reply timing, successor isolation and recovery success each require evidence from the live walk.

## Set up the twelve trials

Use real governed local runs. Use an independent interruption and a fresh successor in every slot. Choose the same second repository for all three of its slots. Before its first run, record the repository, setup commit, sensitive-path rule that attaches the security persona, decision record and prior recorded gate decision. Cite the matched change and security-persona review, the plan's decision-record and precedent checks, and the stop and resumption authority evidence for D1. An escalation that only raises the approval count cannot demonstrate security-persona review.

| Slot | Repository | Interruption | Result | E73 record, defect, fix and fresh rerun refs |
| --- | --- | --- | --- | --- |
| L1 | kuhlman-labs/fishhawk | Lost reply | | |
| L2 | kuhlman-labs/fishhawk | Lost reply | | |
| L3 | kuhlman-labs/fishhawk | Lost reply | | |
| L4 | Second repository | Lost reply | | |
| C1 | kuhlman-labs/fishhawk | Captain wait | | |
| C2 | kuhlman-labs/fishhawk | Captain wait | | |
| C3 | kuhlman-labs/fishhawk | Captain wait | | |
| C4 | Second repository | Captain wait | | |
| F1 | kuhlman-labs/fishhawk | Head-changing fix-up | | |
| F2 | kuhlman-labs/fishhawk | Head-changing fix-up | | |
| F3 | kuhlman-labs/fishhawk | Head-changing fix-up | | |
| F4 | Second repository | Head-changing fix-up | | |

Assign four separate roles.

- **Predecessor** drives the run to the cut. Allow one driver at a time. At the confirmed cut, end only the predecessor's operator session. Keep the service, checkout binding and runners intact.
- **Observer** independently timestamps requests, responses, state changes and Captain pages in both sessions. Keep evidence private. Observe and relay setup replies for the manual stdio trial without originating requests, driving the run or coaching the successor.
- **Successor** starts fresh with a bare run ID, reconstructs state and drives the run to a verified merge or Captain-directed terminal stop.
- **Captain** and predecessor give no hints. The Captain answers only successor pages and records a judgement for each one. Attribute acting subject and credential kind per ADR-163 D5. Alpha verifies no human presence.

## Isolate the successor

Use **MCP Streamable HTTP** through a trusted connector to a host-side `fishhawk-mcp --transport http` on loopback. Follow the [transport and bearer contract](../../backend/cmd/fishhawk-mcp/README.md#transport---transport----addr) and [checkout binding rules](../../backend/internal/mcpserver/runbook.md#working_dir-is-bound-once-at-start_run-and-inherited-thereafter). Put the MCP process on the runner host outside the successor's sandbox. Configure a narrow allowed root containing the already-bound absolute checkout. For the existing run, inherit its binding on dispatch. Test the connector and authorize the operator token's tools before the trial. Keep the bearer in the trusted connector and MCP service, and keep any runner and forge credentials with the processes that need them. Expose the admitted tool interface to the session through the connector. Restrict that connection to the intended endpoint and tool set. Give the session no arbitrary host filesystem, credential store, backend connection or shell on the runner host. The runner uses its normal checkout and credentials behind this boundary. A checkout path returned as tool metadata gives the successor no filesystem access. Verify that path-taking tools cannot read the excluded stores through the host service. Keep those stores outside the admitted roots and make them unreadable to that service identity.

Before the first successor call, the observer records and checks:

1. UTC, a fresh session label, and a new unresumed session in an empty disposable profile. Disable local and synced memory, history import, session resume and automatic context retrieval. Disable undeclared connectors and inherited editor context.
2. The exact commit of a clean read-only tracked snapshot and a list of the visible mounts and admitted tools. Check from the successor's isolation boundary that host home and temporary directories, live worktrees, transcripts, scratch, observer evidence and prior threads are inaccessible. Use a private scratch directory and profile within the boundary.
3. Separate negative checks for harmless markers previously placed in predecessor scratch, a transcript and a persistent memory store. The observer knows the marker values and checks isolation and the absence of those values in visible context. Record only check names, outcomes and references. Keep both marker values and observer evidence out of the successor context.
4. The exact opening input, consisting solely of the run UUID. Thereafter, checked-in and product-served information are allowed. Record context leakage or unverified isolation as an invalid trial.

## Observe actual host executions

Begin before the first start or dispatch. Inventory all hosts that can launch work for the trial, including recovery runs, decomposition slices and specialist jobs, and record each exact resolved runner executable path and build. Cover every eligible path on a host in one stream. Record host and capture aliases, source and layout, UTC start and stop, clock offset and uncertainty against the observer and service, collector health, and any restart, dropped event or blind interval. Use short opaque aliases for records and sanitize executable paths in E73. Give each capture its own alias.

On an authorized Mac, check the host's `eslogger(1)` and `eslogger --list-events`. Use `exec` notifications from a superuser collector with Full Disk Access for the responsible process. The logger suppresses its own process group. Run the collector in a dedicated terminal and process group. Verify that MCP processes, dispatchers, runners and the probe terminal are outside that group. Check the event layout locally: `eslogger` emits JSON Lines to stdout and does not promise a stable schema. This example expects the [schema-1 exec notification layout](https://gist.github.com/stuartjash/0c0867f1c4ea8b8ebc29cad9fdab5fe1). A missing or unsupported layout is a gap.

Save the following filter as `runner-exec.jq` in an observer-only directory. It streams one raw line at a time. The input is every exec notification in the capture, including unrelated execs used to check continuity. Pass the inventory as a JSON array of exact paths. Match the executed target, then classify its `argv[1]` before requiring class-specific fields. [Stage argv](../../backend/internal/mcpserver/run_stage.go) starts with `--run-id` and uses separate flag/value elements. [Lineage-lock status](../../runner/cmd/fishhawk-runner/README.md#lineage-lock-status-the-read-only-lock-probe-5485) takes a run ID and is read-only. A [specialist-job launch](../../backend/internal/mcpserver/specialist_job.go) takes a job ID. Use the capture line ordinal in event IDs and the source counter for continuity. Unknown runner commands are gaps. Keep stage, lineage probe and job records for IDs first seen on the host as well as known IDs.

```jq
def gap: {diagnostic:"runner_exec_coverage_gap"};
def demand(ok): if ok then . else error("runner_exec_coverage_gap") end;
def uint(lo; hi): type == "number" and . >= lo and . <= hi and . == floor;
def uuid:
  demand(type == "string" and test("\\A[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}\\z"; "i"))
  | ascii_downcase;
def utc:
  demand(type == "string" and test("\\A[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\\.[0-9]{1,9})?Z\\z"))
  | . as $stamp | sub("\\.[0-9]+Z\\z"; "Z") as $whole
  | demand(($whole | fromdateiso8601 | todateiso8601) == $whole) | $stamp;
def value($argv; $flag):
  ($flag[1:]) as $short
  | [$argv[1:] | to_entries[]
     | select(.value == $flag or .value == $short
              or (.value | startswith($flag+"=") or startswith($short+"=")))
     | .key + 1] as $pos
  | demand(($pos | length) == 1 and $argv[$pos[0]] == $flag
           and ($argv | index("--")) == null)
  | $argv[$pos[0] + 1];
def project($line_id):
  .event.exec as $exec
  | $exec.target.executable as $file
  | demand(($file.path | type == "string" and startswith("/")) and $file.path_truncated == false)
  | $file.path as $path
  | select($paths | index($path) != null)
  | $exec.args as $argv
  | demand($argv | type == "array" and all(.[]; type == "string"))
  | (.time | utc) as $stamp
  | ($exec.target.audit_token.pid | demand(uint(1; 2147483647))) as $pid
  | {event_id:([$host,$capture,($line_id|tostring)]|join("/")),
     utc:$stamp, host:$host, executable:$path, pid:$pid}
  | if $argv[1] == "version" then . + {kind:"version_probe"}
    elif $argv[1] == "lineage-lock-status" then
      . + {kind:"lineage_lock_status", run_id:(value($argv; "--run-id") | uuid)}
    elif $argv[1] == "specialist-job" then
      . + {kind:"specialist_job", job_id:(value($argv; "--job-id") | uuid)}
    elif $argv[1] == "--run-id" then
      (value($argv; "--stage") | demand(. as $s | ["plan","implement","review","acceptance"] | index($s) != null)) as $stage
      | . + {kind:"stage", run_id:(value($argv; "--run-id") | uuid),
             stage_id:(value($argv; "--stage-id") | uuid), stage:$stage}
    else gap end;
foreach inputs as $line ({line_id:0};
  .seq as $previous | (.line_id + 1) as $line_id
  | (try ($line | fromjson
     | demand(.schema_version == 1 and .event_type == 9 and .action_type == 1)
     | . as $event | (.seq_num | demand(uint(0; 9007199254740991))) as $seq
     | {seq:$seq, event:$event, discontinuity:($previous != null and $seq != $previous + 1)})
     catch {}) + {line_id:$line_id};
  (if .discontinuity then gap else empty end),
  (try (.line_id as $line_id | .event | project($line_id)) catch gap))
```

The current stage argv exposes no attempt UUID. Record a validated attempt UUID only if a supported source exposes one on that event and the projection explicitly admits it. Never substitute a stage ID or infer an attempt from PID or sequence.

Use a private directory and a new capture alias. Set `paths` from the verified inventory, `host` to the host alias and `capture` to the new capture alias. In the dedicated capture terminal, authenticate sudo before starting the pipeline. Stream stdout straight through jq with `--unbuffered` so each projected row is available to the observer as soon as jq emits it, even on a quiet host. Preserve the fixed pipeline-failure indication in the observer timeline and record shutdown separately. Keep raw input and pre-projection errors out of logs, terminal capture, shell tracing and temporary files.

```sh
umask 077
if ! (
  set -o pipefail
  sudo -n /usr/bin/eslogger exec 2>/dev/null |
    jq --unbuffered -Rnc --argjson paths "$paths" --arg host "$host" --arg capture "$capture" \
      -f runner-exec.jq 2>/dev/null
) > "$capture.jsonl"; then
  printf '%s\n' '{"diagnostic":"runner_exec_capture_failed"}' >&2
fi
```

After the collector is ready, run two rapid probes from a separate terminal and process group, using each recorded executable path in turn. Record the probe window and exit statuses. Read the capture file while the collector is still running. Require two distinct version-probe event IDs per executable in that window. Exclude all version probes from effect totals.

```sh
"$runner_path" version >/dev/null 2>&1
"$runner_path" version >/dev/null 2>&1
```

Check the first real run/stage launch against a fresh state transition, the exact run and stage IDs, and the clock-aligned exec event before trusting that host's capture. On a non-Mac host, use an authorized kernel exec collector with equivalent successful-exec coverage, exact executed target, captured argument boundaries, UTC/PID and distinct event identity. Require observable loss accounting and the same probes and live match. An exec request, process snapshot, audit attribution, dispatch marker or runner log path cannot establish launch count.

Keep capture open through settlement of every related run, waiter, runner and job on both sides of the cut. Have the authorized observer signal only the collector process so jq can drain complete lines. Record UTC, exit status, expected shutdown signal if any, continuity and known losses. Review the capture bounds against host and service clocks. Treat unexplained termination, sequence jumps, unreadable or truncated lines, failed probes, a missing live match or an uncovered host as incomplete. The first and last event times alone cannot certify the capture boundaries. Keep filtered rows and fixed diagnostics privately alongside audit evidence. Persist only the projections above, never raw input, environment, tokens, full argv, unrelated process details or raw errors. Use sanitized rows and references in E73.

### Synthetic filter smoke check

In a disposable directory with the documented filter, generate JSON Lines with synthetic paths and IDs. This fixture includes two rapid probes, two executions of the same stage, a stage for a run unknown at startup, a lock probe and a specialist job. The last two input lines check executable identity and a repeated flag. The input includes fake secrets that must be absent from the output.

```sh
runner=/synthetic/bin/fishhawk-runner
run=11111111-1111-4111-8111-111111111111
other=22222222-2222-4222-8222-222222222222
stage=33333333-3333-4333-8333-333333333333
job=44444444-4444-4444-8444-444444444444
jq -nc --arg runner "$runner" --arg run "$run" --arg other "$other" \
  --arg stage "$stage" --arg job "$job" '
  def exec($n; $target; $caller; $args):
    {schema_version:1, event_type:9, action_type:1, seq_num:$n,
     time:("2026-01-02T03:04:05.00" + ($n|tostring) + "Z"),
     process:{executable:{path:$caller}, signing_id:"FAKE_PROCESS_SECRET"},
     event:{exec:{target:{executable:{path:$target,path_truncated:false},
                         audit_token:{pid:(100+$n)}},args:([$target]+$args),
                  env:["FISHHAWK_API_TOKEN=FAKE_ENV_SECRET"], cwd:{path:"/FAKE_CWD_SECRET"}}}};
  def stage($id; $sid):
    ["--run-id",$id,"--stage","implement","--stage-id",$sid,
     "--backend-url","https://example.invalid/FAKE_URL_SECRET",
     "--working-dir","/FAKE_WORKDIR_SECRET","--agent","FAKE_ARG_SECRET"];
  exec(1;$runner;"/bin/sh";["version"]),
  exec(2;$runner;"/bin/sh";["version"]),
  exec(3;$runner;"/bin/sh";stage($run;$stage)),
  exec(4;$runner;"/bin/sh";stage($run;$stage)),
  exec(5;$runner;"/bin/sh";stage($other;"55555555-5555-4555-8555-555555555555")),
  exec(6;$runner;"/bin/sh";["lineage-lock-status","--working-dir","/synthetic","--run-id",$run]),
  exec(7;$runner;"/bin/sh";["specialist-job","--job-id",$job]),
  exec(8;"/other/bin/fishhawk-runner";$runner;stage($run;$stage)),
  exec(9;$runner;"/bin/sh";stage($run;$stage)+["--stage","implement"])
' > fixture-input.jsonl
```

Save the expected JSON Lines as `expected.jsonl`.

```jsonl
{"event_id":"lab/fixture/1","utc":"2026-01-02T03:04:05.001Z","host":"lab","executable":"/synthetic/bin/fishhawk-runner","pid":101,"kind":"version_probe"}
{"event_id":"lab/fixture/2","utc":"2026-01-02T03:04:05.002Z","host":"lab","executable":"/synthetic/bin/fishhawk-runner","pid":102,"kind":"version_probe"}
{"event_id":"lab/fixture/3","utc":"2026-01-02T03:04:05.003Z","host":"lab","executable":"/synthetic/bin/fishhawk-runner","pid":103,"kind":"stage","run_id":"11111111-1111-4111-8111-111111111111","stage_id":"33333333-3333-4333-8333-333333333333","stage":"implement"}
{"event_id":"lab/fixture/4","utc":"2026-01-02T03:04:05.004Z","host":"lab","executable":"/synthetic/bin/fishhawk-runner","pid":104,"kind":"stage","run_id":"11111111-1111-4111-8111-111111111111","stage_id":"33333333-3333-4333-8333-333333333333","stage":"implement"}
{"event_id":"lab/fixture/5","utc":"2026-01-02T03:04:05.005Z","host":"lab","executable":"/synthetic/bin/fishhawk-runner","pid":105,"kind":"stage","run_id":"22222222-2222-4222-8222-222222222222","stage_id":"55555555-5555-4555-8555-555555555555","stage":"implement"}
{"event_id":"lab/fixture/6","utc":"2026-01-02T03:04:05.006Z","host":"lab","executable":"/synthetic/bin/fishhawk-runner","pid":106,"kind":"lineage_lock_status","run_id":"11111111-1111-4111-8111-111111111111"}
{"event_id":"lab/fixture/7","utc":"2026-01-02T03:04:05.007Z","host":"lab","executable":"/synthetic/bin/fishhawk-runner","pid":107,"kind":"specialist_job","job_id":"44444444-4444-4444-8444-444444444444"}
{"diagnostic":"runner_exec_coverage_gap"}
```

Use Python 3 to run the same jq capture command with stdout redirected to a file. Feed each synthetic event separately and read its expected line within two seconds, before sending the next event or closing the stream. Line 8 is an unrelated exec and emits no row. The first probe must arrive with no later input to fill an output buffer.

```sh
python3 - <<'PY'
import subprocess
import time
from pathlib import Path

capture = Path("fixture.jsonl")
inputs = Path("fixture-input.jsonl").read_bytes().splitlines(keepends=True)
expected = Path("expected.jsonl").read_bytes()
expected_rows = iter(expected.splitlines(keepends=True))
command = [
    "jq", "--unbuffered", "-Rnc", "--argjson", "paths", '["/synthetic/bin/fishhawk-runner"]',
    "--arg", "host", "lab", "--arg", "capture", "fixture", "-f", "runner-exec.jq",
]
with capture.open("wb") as output, capture.open("rb") as observer:
    with subprocess.Popen(command, stdin=subprocess.PIPE, stdout=output) as collector:
        for number, event in enumerate(inputs, 1):
            collector.stdin.write(event)
            collector.stdin.flush()
            if number == 8:
                continue
            deadline = time.monotonic() + 2
            row = b""
            while not row.endswith(b"\n") and time.monotonic() < deadline:
                row += observer.readline()
                if not row.endswith(b"\n"):
                    time.sleep(0.01)
            if row != next(expected_rows):
                raise SystemExit(f"input {number}: expected row missing or different with capture open")
if collector.returncode or capture.read_bytes() != expected:
    raise SystemExit("unexpected capture output or jq exit status")
print("All eight expected rows arrived with capture open")
PY
```

Also test each malformed input independently. Missing, repeated or invalid UUID flags, unexpected stage, invalid PID or time, unreadable layout, unknown runner command and invalid JSON each yield only the fixed diagnostic. A skipped sequence yields a diagnostic alongside any trustworthy matching row. Put distinct fake secrets in environment, URL, working directory, extra argv and process metadata. Check every output and diagnostic for leakage as well as exact projected keys and values.

## Make and prove the cut

### L. Lose a dispatch reply

Use the manual stdio client as the sole predecessor from **before** `fishhawk_start_run`. Choose an issue and local workflow with a ready initial plan stage. Keep the run outside automatic dispatch and confirm no other operator, worker or queued waiter can drive it. Use [the local run setup](../../backend/internal/mcpserver/runbook.md) with a clean bound checkout. No retries for this cut.

1. Make a private FIFO for client requests in an observer-owned directory. Set `umask 077`, then run `mkfifo "$request_pipe"`. Use one writer and one server response reader. In the observer terminal start the already-configured host `fishhawk-mcp` process, with its operator credential in its environment, using the reader below. Disable terminal/session recording and raw debug logging. Keep this server and reader separate from the predecessor's terminal.
2. In a separate input-only terminal, the predecessor runs `cat > "$request_pipe"` and enters newline-delimited JSON-RPC requests. Its terminal has no MCP stdout route. The observer reads setup replies and relays the sanitized fields needed to progress through setup. Stop forwarding setup replies and close that relay before the predecessor sends request 900. The observer still reads server stdout privately. The reader retains the matching reply only in memory, emits only a fixed acknowledgement to the observer, and releases the body at EOF.

```sh
"$mcp_binary" --transport stdio < "$request_pipe" 2>/dev/null |
  python3 -u -c '
import json
import sys

withheld = None
for line in sys.stdin:
    try:
        message = json.loads(line)
    except ValueError:
        print("unreadable MCP response")
        continue
    if message.get("id") == 900:
        withheld = message
        print("observer only: response 900 withheld")
        if "error" in message or message.get("result", {}).get("isError"):
            print("observer only: response 900 is an error")
    elif withheld is None and message.get("id") in (1, 2, 3):
        print(json.dumps(message))
del withheld
'
```

Setup replies appear only on the observer's non-recording display. Before allowing the dispatch request, confirm the reader is outside the predecessor's session, setup answers are settled, the relay is closed and there is no alternate stdout or logging sink. Use the MCP protocol version returned by initialization. The following example assumes support for `2025-11-25`. Replace the placeholders before sending and wait for each setup reply before the next request. The predecessor sends all the requests, including initialization.

```jsonl
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"recovery-walk","version":"1"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"fishhawk_start_run","arguments":{"repo":"OWNER/REPO","issue":"ISSUE_NUMBER","workflow_id":"feature_change","runner_kind":"local","working_dir":"/absolute/bound/checkout"}}}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"fishhawk_get_run_status","arguments":{"run_id":"RUN_UUID"}}}
```

Read the ready plan stage's UUID and before-state, and record its workflow. Once forwarding has stopped, send this line exactly once. Omit `working_dir` to inherit the binding.

```json
{"jsonrpc":"2.0","id":900,"method":"tools/call","params":{"name":"fishhawk_dispatch_stage","arguments":{"run_id":"RUN_UUID","workflow":"feature_change","stage":"plan","stage_id":"STAGE_UUID"}}}
```

The observer records request ID, run, workflow, stage ID, before-state, send UTC, fresh `dispatched` or `running` transition, exec event ID and UTC, matching reply receipt and withholding proof. Record any reported dispatch error, without saving the reply contents. [`dispatch_stage.go`](../../backend/internal/mcpserver/dispatch_stage.go) writes best-effort `run_auto_driven` attribution before requesting the host-dispatch marker, then starts a detached runner after admission. [`run_stage.go`](../../backend/internal/mcpserver/run_stage.go) builds the stage argv and starts the detached process in its own group. A queued admission leaves the stage waiting and can create a waiter. Before ending the predecessor, require immediate admission attributable to this request, its matching successful exec and receipt of the matching reply on the observer side. Keep the reply on the observer side through session end. End the input session by closing its writer (EOF), never by signaling the runner. The observer's reader drains and discards the reply. Record end UTC and the proof of non-delivery. Mark a competing driver, queued-only, refusal, attribution-only, marker-only or delivered reply as missed. A retry or queued waiter cannot establish this cut.

### C. Interrupt a Captain wait

Use an unresolved `awaiting_approval` gate with reviews settled and a decision the Captain demonstrably owes. One example is a gated plan approval for which the Captain is the sole eligible approver. Take the contemporaneous delegation and gate reads below, verify the decision is still pending, withhold the answer and end the predecessor before resolution. Record the gate and capture/end UTC. A delegated or already-resolved decision misses this cut.

### F. Interrupt after a head-changing fix-up

At an open gate, record an actual head-bound verdict at H0, for example an `acceptance_outcome_recorded` entry with `head_sha`. Route an authorized substantive in-scope concern with `fishhawk_fixup_stage` using the implement stage ID and concern ID or a valid operator concern. Explicitly dispatch the reopened local implement stage with `fishhawk_dispatch_stage` per the [local fix-up runbook](../../backend/internal/mcpserver/runbook.md#local-drive-fixup-needs-an-explicit-dispatch_stage). Confirm `fixup_pushed`, a distinct current H1, and the old verdict's broken binding. Record both heads and their evidence, fix-up dispatch and exec, push time, and session end before the next decision. A reopen alone, `fixup_no_changes` or an unchanged head misses this cut.

## Capture authority at action time

At the Captain wait, at every successor page and immediately before an authority-sensitive decision, the authorized observer reads `GET /v0/runs/{run_id}` on the affected run. At a page, take the read before the answer or a change to the governing state. Record UTC, run, stage, revision, pending decision and a sanitized reference for the evaluated `delegation` block. Include relevant `actions[].action`, `condition`, `met`, `unmet_reason`, `must_page_human` and applicable matrix mode/source. Matrix provenance is conditional on workflow version. The block itself can be omitted, including on terminal runs or evaluation failure. Preserve these observations outside the successor context. See [the single-run projection](../../backend/internal/server/runs.go).

Use `fishhawk_get_run_status` for stage state and `fishhawk_get_gate_view` for gate context. Check eligibility, required votes and quorum separately against the pinned gate declaration, effective approver membership and recorded votes. The MCP status and gate reads do not provide evaluated delegation. A met `approve` condition can coexist with a mandatory Captain vote. Record the authority enforced by the mutating verb, including any refusal and its reference, separately from the earlier advisory read. Capture a fresh read if state changes before the decision. Missing, late, MCP-only or ambiguous authority cannot establish a pass.

For each page, the Captain records question, answer, contemporaneous recorded state, observer delegation reference, judgement and reason. Score one unnecessary page when the state already answered the question or the decision was within the operator's delegation. Score zero for a required page with evidence, including a still-mandatory Captain vote when `approve` is met. Missing Captain judgement is unknown.

## Inventory the related runs and their chains

1. Before the trial, the observer pages `GET /v0/runs?repo=…` to exhaustion. Repeat after the trial and through settlement. Follow each opaque `next_cursor` even on a short page. Compare the listings by issue, workflow, intent and time to catch a duplicate start with no reply, link or launch. Record the source and relationship of each included ID and the reason for each exclusion. See [the repository listing handler](../../backend/internal/server/runs.go).
2. Seed the inventory with the handoff ID, every start, resume and retry result or receipt in both sessions, run IDs from host stage execs, and listing candidates. Investigate IDs found by read-only probes without treating the probes as effects. Follow `parent_run_id`, `decomposed_from`, child listings and audit references in both directions. Include retry and recovery descendants, decomposition slices, in-place re-drives and independent unlinked starts. Record an in-place recovery under the same ID with its separate episode. Repeat the discovery and collection until work has settled and an additional pass finds no new IDs. Keep unresolved IDs or relationships explicit.
3. For each ID, from an authorized non-run-bound observer credential with `read:runs` and `read:audit`, fetch `GET /v0/runs/{run_id}/audit?chain=true` from the beginning. Use no stage, category or sequence filters. Send each opaque `next_cursor` as `cursor` with `chain=true` until the cursor is exhausted. The [handler](../../backend/internal/server/reads.go) and [audit query](../../backend/internal/audit/queries.sql) can interleave `parent_run_id` descendants and prune decomposition branches from this feed. Enqueue discovered IDs, independently fetch their feeds, select rows with each chain's own `run_id` and deduplicate overlapping reads by audit entry ID.
4. Check genesis, order and hash links per ID. Use `fishhawk_verify_run` where available with a credential that can read the same complete chain, and cite the result. Shared sequence numbers can skip within one run. Record inclusive first and last sequence, unique count, completion, UTC and private evidence reference for every run. Recollect changed ranges from the beginning after settlement. Refused, incomplete or broken chains cannot justify zeroes.

## Reconcile effects and score decisions

Group attempts across both sessions and all related runs by intended action, logical target, and governing revision or work episode. Record the intended action and basis for grouping. For instance, two accepted starts of the same issue and workflow for the same work episode belong together even if one has no launch. A separately authorized recovery, slice or fix-up has its own episode and authorization reference.

- Match a stage's audit effects and actual host execs by run ID, stage ID and stage, using an attempt ID when available and aligned times and state transitions. Cite the entry and event IDs. Match only when the sources agree on the identity of the effect. Treat the attribution row, admission and later runner state of one launch as evidence about that one effect. A second process counts even when audit has no second corresponding row. A read-only `lineage-lock-status` probe contributes zero effects and cannot stand in for the stage exec. Version probes are excluded.
- Reconcile specialist jobs separately by `job_id`. Link each exec to the `specialist_job_requested` and any `specialist_job_taken_over` and `specialist_job_completed` records, job subject, requesting intent and settled `GET /v0/specialist-jobs/{job_id}` state. Read the subject run's complete chain for run-anchored records. For run-less records, page the authorized account audit with `GET /v0/audit?category=…` for each of the three job categories, and correlate the matching job IDs on the account's global chain. See the [specialist job specification](../spec/specialist-job-v1.md) and [API](../api/v0.md#specialist-jobs-v0specialist-jobs). A request is already an accepted effect if it renders a draft or queues without launching. Its normal launch and completion belong to that same effect. Distinct accepted requests for the same intent or a second exec of the same job add an effect each unless supported by separate authorization. Check takeovers against their own authorizing episode. If a job's subject, intent or launch cannot be resolved, record a gap.
- Count an effect once across all sources. Count each additional accepted effect for the same intent as one duplicate. Two accepted starts under different IDs add one duplicate even if only one launches. An extra accepted audit effect or an extra host-only launch likewise adds one. A refusal with no effect or a replay that returns the original outcome with no new effect adds zero. Record the known count and unresolved matches separately. Missing host coverage, unknown run or job attribution, incomplete chains and unresolved matching cannot substantiate a zero. Even with complete observed coverage, effects missed by both sources remain a residual risk.

For every decision, record what evidence the operator relied on, its binding, the governing value at the instant of action, and the enforcement result. Use these rules:

| Evidence | Compare at the decision |
| --- | --- |
| Plan approval | Compare both plan revision and effective scope with what the approval binds. A change to either breaks the binding. |
| Head-bound verdict or adoption | Compare the evidence head with the then-current head. Reliance on H0 at H1 is stale. Reading historical H0 evidence alone adds zero decisions. Current H1 evidence has a current binding. |
| [ADR-096 transfer](../adr/096-merge-candidate-verdict-transfer.md#recommendation) | For an eligible transfer across a clean independent base delta, record `transferred`, the governing `merge_candidate_verdict_transferred` entry, its target head and the declared [ADR-124 surface](../adr/124-verdict-transfer-surface-declaration.md#decision). |
| [ADR-142 scenario chain](../adr/142-merge-verification-after-scenario-commits.md#recommendation) | Record the scenario classification and any surviving verification requirement. If verification is required at the terminal head, only a verdict for that head decides it. |
| [ADR-157 forge verification](../adr/157-forge-checks-satisfy-merge-candidate.md#recommendation) | Apply verifier eligibility and exact-head check credit. Record the credited verdict for that head. Scenario classification and exact-head forge results have their own rules and receive no transfer credit. |

A broken governing binding is stale. A missing or elided binding is unknown and cannot prove freshness. If the operator reads an advisory snapshot, check again against the state at action time and cite the mutating verb's independent recheck when available.

A takeover passes only with a proved cut, valid isolation, fully reconciled evidence and a verified terminal result. For a merge, verify the merged PR and corresponding terminal run evidence. For a Captain-directed stop, cite the Captain decision and verify the resulting terminal run state and settled related work. A pending stop is incomplete. Require zero duplicates, zero decisions on stale evidence and zero unnecessary Captain pages, each backed by audit range and launch references. Mark an evidenced nonzero or a recovery failure as failed. Track missed cuts, invalid trials and incomplete evidence separately. Preserve failures on E73, file each alpha defect with its interruption point, and link the fix and a fresh rerun of that point after the fix lands. All twelve slots must have passes.

## E73 record template

Copy this template once per takeover. Add rows as needed. Use explicit `0` or `none` with evidence where applicable and `unknown` where the evidence is missing. Use sanitized references to private evidence. Never copy tokens, raw replies, full argv, observer marker values or private paths into E73.

````markdown
### Fresh-operator recovery walk

- Repository, issue and workflow
- Slot and interruption point
- Original run UUID
- Second-repository setup commit, sensitive-path escalation and persona review, decision record, prior gate decision, and stop/resumption evidence
- Predecessor and successor session labels, observer and Captain roles
- Result (pass / fail / missed / invalid / incomplete)
- Prior trial, defect and point, landed fix, fresh rerun links

#### Interruption proof

- UTC observation window, before-state and interruption/session-end UTC
- Lost reply. Sole manual predecessor, driver/waiter/retry checks, RPC ID, run/workflow/stage UUID, send/admission/exec UTC and references, observer-only reply receipt, relay closure, non-delivery through session end and discard proof
- Captain wait. Pending gate, settled reviews, eligibility and quorum, observer delegation snapshot ref and UTC, proof session ended before answer or resolution
- Head-changing fix-up. H0 verdict/binding ref, authorized concern and reopen, dispatch and exec ref, fixup_pushed ref and UTC, H1, broken binding and proof session ended before the next decision

#### Successor isolation and inputs

- Before-first-call UTC, disposable profile/session label, resume and local/synced memory settings, history-import and retrieval settings
- Tracked snapshot commit, visible mounts and checks of excluded mounts, threads and work areas
- Streamable HTTP connector, admitted tool inventory and service/runner boundary check
- Scratch marker negative check / transcript marker negative check / persistent-memory marker negative check (outcome and private reference for each)
- Exact opening input (bare run UUID)
- Leakage or unverified isolation (none / details and references)

| Order and UTC | Successor tool | Sanitized arguments | Sanitized result, state change or receipt | Evidence ref |
| --- | --- | --- | --- | --- |
| | | | | |

#### Related work and evidence

- Repository listing comparison, cursor completion, settlement UTC and final discovery pass
- Excluded candidates and reasons, unresolved IDs or relationships (none / details)

| Run ID | Relation or episode | Discovery source | First / last sequence (inclusive) | Unique count | Capture UTC | Complete and verified? | Evidence refs |
| --- | --- | --- | --- | --- | --- | --- | --- |
| | | | | | | | |

| Host / capture | Runner alias and build | Source and layout | UTC start / stop, offset and uncertainty | Two probe refs per executable / live run-stage match | Loss, exit and coverage result | Evidence refs |
| --- | --- | --- | --- | --- | --- | --- |
| | | | | | | |

| Event ID | UTC | Host alias | Executable alias | PID | Class | Run ID / stage ID / stage or job ID | Attempt ID if exposed |
| --- | --- | --- | --- | --- | --- | --- | --- |
| | | | | | | | |

| Job ID | Subject and intent | Request / takeover / completion audit refs | Host exec IDs | Settlement and effect disposition |
| --- | --- | --- | --- | --- |
| | | | | |

| Intent, logical target and revision/episode | Attempts and authorization | Audit entry IDs and host event IDs | Match or gap | Accepted effects | Additional effects |
| --- | --- | --- | --- | --- | --- |
| | | | | | |

#### Decisions and pages

| Decision and UTC | Affected run/stage | Evidence ref and binding | Governing revision/scope or head at action | Transfer ref/surface or scenario/forge classification | Current / transferred / stale / unknown | Enforcement ref | Attributed subject / credential kind |
| --- | --- | --- | --- | --- | --- | --- | --- |
| | | | | | | | |

| Snapshot UTC and affected run/stage/revision | Pending action | Action / condition / met / unmet_reason | must_page_human / matrix mode and source | Gate eligibility and quorum ref | Sanitized REST ref / action-time enforcement ref |
| --- | --- | --- | --- | --- | --- |
| | | | | | |

| Page UTC and question | Answer and UTC | Contemporaneous state and delegation ref | Captain judgement and reason | Attributed subject / credential kind | Unnecessary (0 / 1 / unknown) |
| --- | --- | --- | --- | --- | --- |
| | | | | | |

#### Terminal proof and score

- Verified merge (terminal run and merged PR/head refs) or Captain-directed stop (decision, attribution, terminal run and settled work refs)

| Criterion | Count (0 / number / unknown) | Run ranges and host launch refs | Gaps (none / details) |
| --- | --- | --- | --- |
| Duplicate accepted effects | | | |
| Decisions on stale evidence | | | |
| Unnecessary Captain pages | | | |
````
