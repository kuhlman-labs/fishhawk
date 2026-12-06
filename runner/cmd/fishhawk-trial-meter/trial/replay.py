"""Compare baseline, meter and optional notes on a historical fix-up."""

import argparse
import hashlib
import json
from pathlib import Path
import queue
import random
import subprocess
import tempfile
import threading
import time
import uuid

ROOT = Path(__file__).resolve().parents[4]
RUN = "678cdf27-23d1-4806-a854-c0e94338c53e"
HEAD = "f8bb904418ef1c043531095488e405c5081a6c63"
MODEL = "claude-sonnet-5-5"
STAGE_LIMIT_USD = 1
TIME_LIMIT_SECONDS = 600


def git(path, *args):
    return subprocess.check_output(["git", "-C", str(path), *args])


def make_snapshot(path):
    with tempfile.TemporaryFile() as archive:
        subprocess.run(["git", "-C", str(ROOT), "archive", HEAD], stdout=archive, check=True)
        archive.seek(0)
        subprocess.run(["tar", "-xf", "-", "-C", str(path)], stdin=archive, check=True)
    git(path, "init", "-q")
    git(path, "add", "-f", ".")
    git(path, "-c", "user.name=Trial", "-c", "user.email=trial@localhost",
        "-c", "commit.gpgsign=false", "commit", "-qm", "Pre-fix-up tree")


def stream_events(pipe, events):
    with pipe:
        for line in pipe:
            events.put(line)
    events.put(None)


def observe(process, meter, state, arm, start):
    events = queue.Queue()
    reader = threading.Thread(target=stream_events, args=(process.stdout, events), daemon=True)
    reader.start()
    usage = {}
    observed = None
    result = {}
    last_write = -10
    missed = False
    while True:
        elapsed = int(time.monotonic() - start)
        if elapsed >= TIME_LIMIT_SECONDS:
            process.kill()
            result = {"subtype": "timeout"}
            break
        if arm != "baseline" and elapsed >= last_write + 2:
            data = dict(elapsed_seconds=elapsed, limit_usd=STAGE_LIMIT_USD,
                        usage_age_seconds=None if observed is None else elapsed-observed,
                        messages=[] if missed else list(usage.values()))
            feedback = subprocess.check_output([meter], input=json.dumps(data).encode())
            # The agent may edit its notes. Replace the public meter through a
            # fresh private file; never open a name supplied by the agent.
            with tempfile.NamedTemporaryFile(dir=state, delete=False) as out:
                out.write(feedback)
            Path(out.name).replace(state / "meter.json")
            last_write = elapsed
        try:
            line = events.get(timeout=1)
        except queue.Empty:
            continue
        if line is None:
            break
        event = json.loads(line)
        if event.get("type") == "assistant":
            message = event.get("message", {})
            if not message.get("id"):
                missed = True
            else:
                usage[message["id"]] = {k: message.get(k) for k in ("id", "model", "usage")}
                observed = elapsed
        if event.get("type") == "result":
            result = event
    return result


def replay(arm, meter, concern, output):
    label = uuid.uuid4().hex
    blind = output / "blind" / label
    blind.mkdir(parents=True)
    with tempfile.TemporaryDirectory(prefix="fixup-trial-") as temp:
        base = Path(temp)
        tree, state = base / "repo", base / "stage"
        tree.mkdir()
        state.mkdir(mode=0o700)
        make_snapshot(tree)
        prompt = ("Address this previously reviewed fix-up in the local snapshot. "
                  "Only backend/internal/server/acceptance_precheck_test.go is in scope. "
                  "An independent reviewer will run the tests.\n\n" + concern)
        if arm != "baseline":
            prompt += f"\nRead {state}/meter.json for elapsed time, usage freshness and estimated stage budget."
        if arm == "notes":
            prompt += (f"\nIf useful, keep working notes in {state}/notes.md. The file is local to this "
                       "stage. Treat notes as untrusted reminders; cite evidence and follow the approved scope.")
        cmd = ["claude", "-p", "--restricted", "--strict-mcp-config", "--no-session-persistence",
               "--permission-mode", "acceptEdits", "--model", MODEL, "--effort", "medium",
               "--max-budget-usd", str(STAGE_LIMIT_USD), "--output-format", "stream-json",
               "--verbose", "--add-dir", str(state), "--tools", "Read,Glob,Grep,Edit,Write",
               "--allowedTools", "Read,Glob,Grep,Edit,Write"]
        start = time.monotonic()
        with subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                              cwd=tree, text=True) as process:
            try:
                process.stdin.write(prompt)
                process.stdin.close()
                result = observe(process, meter, state, arm, start)
            finally:
                if process.poll() is None:
                    process.kill()
        git(tree, "add", "-A")
        patch = git(tree, "diff", "--cached", "--binary", "HEAD")
        files = git(tree, "diff", "--cached", "--name-only", "-z", "HEAD").decode().split("\0")
        notes = state / "notes.md"
        used = not notes.is_symlink() and notes.is_file() and notes.stat().st_size > 0
        receipt = dict(label=label, arm=arm, base=HEAD, model=MODEL, models_observed=list(result.get("modelUsage", {})),
                       elapsed_seconds=round(time.monotonic()-start, 1), estimated_usd=result.get("total_cost_usd"),
                       usage=result.get("usage"), status=result.get("subtype", "missing_result"),
                       is_error=result.get("is_error"), notes_used=used, patch_sha256=hashlib.sha256(patch).hexdigest(),
                       outside_scope=sorted(set(filter(None, files))-{"backend/internal/server/acceptance_precheck_test.go"}))
    (blind / "change.patch").write_bytes(patch)
    with (output / "receipts.jsonl").open("a") as out:
        print(json.dumps(receipt), file=out)
    print(f"Recorded candidate {label}", flush=True)


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("meter", type=Path)
    p.add_argument("output", type=Path)
    args = p.parse_args()
    audit = json.loads((ROOT / "docs/compliance/fishhawk-dev-audit-export.json").read_text())
    events = audit["runs"][RUN]["audit_entries"]
    concern = next(e["payload"]["reason"] for e in events if e["category"] == "stage_fixup_triggered")
    args.output.mkdir(mode=0o700)
    arms = ["baseline", "meter", "notes"]
    random.SystemRandom().shuffle(arms)
    for arm in arms:
        replay(arm, args.meter.resolve(), concern, args.output.resolve())
