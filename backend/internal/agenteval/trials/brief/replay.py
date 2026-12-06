"""Run the two predeclared matched pairs against historical Fishhawk snapshots."""

import argparse
import hashlib
import json
from pathlib import Path
import secrets
import subprocess
import tempfile
import time
import uuid

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[4]
MODEL = "claude-sonnet-5-5"
CASES = {
    1383: "5db2719b-be8f-4d94-bd59-75cd64b27844",
    1472: "70dffbc8-d543-46d8-93f4-13b8d764664c",
}
CAP_USD = "1.00"


def git(directory, *args):
    return subprocess.check_output(["git", "-C", str(directory), *args])


def archive(base, dest):
    with tempfile.TemporaryFile() as bundle:
        subprocess.run(["git", "-C", str(ROOT), "archive", base], stdout=bundle, check=True)
        bundle.seek(0)
        subprocess.run(["tar", "-xf", "-", "-C", str(dest)], stdin=bundle, check=True)
    # A new index lets us collect the candidate diff. This repository contains
    # just the pre-change tree, so its object store reveals no subsequent work.
    git(dest, "init", "-q")
    git(dest, "add", "-f", "--", ".")
    git(dest, "-c", "user.name=Trial", "-c", "user.email=trial@localhost",
        "-c", "commit.gpgsign=false", "commit", "-qm", "Frozen trial base")


def run_arm(binary, issue, run_id, events, arm, output):
    opened = next(e["payload"] for e in events if e["category"] == "pull_request_opened")
    approval = next(e["payload"] for e in events if e["category"] == "approval_submitted"
                    and e["payload"]["decision"] == "approve")
    plan = json.loads((HERE / f"issue-{issue}.json").read_text())
    trigger = dict(Repo="kuhlman-labs/fishhawk", IssueNumber=issue, ApprovedPlan=plan,
                   ApprovalConditions=approval["comment"], VerifyGateConfigured=True,
                   ImplementRunID=run_id, ImplementStageID=opened["stage_id"])
    envelope = json.loads(subprocess.check_output([binary, arm], input=json.dumps(trigger), text=True))
    label = uuid.uuid4().hex
    evidence = output / "blind" / label
    evidence.mkdir(parents=True)
    with tempfile.TemporaryDirectory(prefix="brief-case-") as scratch:
        archive(opened["base_sha"], scratch)
        # Use only scoped local file tools. The historical PR and its patch are
        # absent. Terminal, web, MCP, agents, sessions and project hooks are off.
        args = ["claude", "-p", "--restricted", "--strict-mcp-config", "--no-session-persistence",
                "--permission-mode", "acceptEdits", "--model", MODEL, "--effort", "medium",
                "--max-budget-usd", CAP_USD, "--output-format", "json",
                "--tools", "Read,Glob,Grep,Edit,Write", "--allowedTools", "Read,Glob,Grep,Edit,Write"]
        message = envelope["prompt"] + "\nCommon trial conditions: local file tools only. External sidecars and the runner are unavailable. Submit edits in this workspace. Independent reviewers will verify the diff. Acceptance criteria: " + json.dumps(envelope["acceptance_criteria"])
        started = time.monotonic()
        try:
            proc = subprocess.run(args, input=message, text=True, cwd=scratch,
                                  capture_output=True, timeout=600)
            try:
                result = json.loads(proc.stdout)
            except ValueError:
                result = {}
            status = result.get("subtype", f"process_exit_{proc.returncode}")
            if result.get("is_error"):
                status = "error_" + status
        except subprocess.TimeoutExpired:
            result, status = {}, "timeout"
        seconds = round(time.monotonic()-started, 1)
        git(scratch, "add", "-A")
        patch = git(scratch, "diff", "--cached", "--binary", "HEAD")
        files = git(scratch, "diff", "--cached", "--name-only", "-z", "HEAD").decode().split("\0")
    (evidence / "change.patch").write_bytes(patch)
    (evidence / "case.json").write_text(json.dumps({"issue": issue, "base": opened["base_sha"]}))
    receipt = dict(label=label, issue=issue, arm=arm, run=run_id, base=opened["base_sha"],
                   model=MODEL, models_observed=list(result.get("modelUsage", {})),
                   adapter_status=status, usd=result.get("total_cost_usd"),
                   usage=result.get("usage"), turns=result.get("num_turns"),
                   seconds=seconds, prompt_sha256=envelope["sha256"],
                   patch_sha256=hashlib.sha256(patch).hexdigest(),
                   outside_scope=sorted(set(filter(None, files)) - {f["path"] for f in plan["scope"]["files"]}))
    with (output / "receipts.jsonl").open("a") as out:
        print(json.dumps(receipt), file=out)
    print(f"Recorded issue {issue}, candidate {label}", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("renderer", type=Path)
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    output = args.output.resolve()
    output.mkdir(mode=0o700)
    export = json.loads((ROOT / "docs/compliance/fishhawk-dev-audit-export.json").read_text())
    for issue, run in CASES.items():
        arms = ["current", "short"]
        secrets.SystemRandom().shuffle(arms)
        for arm in arms:
            run_arm(args.renderer.resolve(), issue, run, export["runs"][run]["audit_entries"], arm, output)


if __name__ == "__main__":
    main()
