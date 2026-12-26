"""Test fixtures for the offline ADR suites. No checker imports or generated goldens.

Load with runpy.run_path from isolated scripts. Run python3 -I scripts/adr_fixtures.py
[CASE] to check this producer on its own. All paths and edits are test-authored.
"""

import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
from typing import NamedTuple
import unittest
from unittest import mock
import zlib


EXAMPLE = (Path(__file__).resolve().parents[1] /
           "docs/spec/examples/adr-consolidations-v1.json")
VECTOR = json.loads(EXAMPLE.read_bytes())
DRAFT = VECTOR["draft"].encode()
FINALS = {v: VECTOR[v]["body"].encode() for v in ("accepted", "rejected")}
SOURCES = {k: v["body"].encode() for k, v in VECTOR["sources"].items()}
SLOT = "1" * 40
RECORD = "901-manual.md"
COMPANION = "consolidations/901.json"
EXPECTATION = "expectations/901.json"
REVIEWED = "drafts/901.md"


def json_bytes(value):
    return (json.dumps(value, ensure_ascii=False, indent=2) + "\n").encode()


def expectation(verdict="accepted", **changes):
    return json_bytes(dict(VECTOR[verdict]["expectation"], **changes))


def replace_once(raw, old, new):
    """Plant one literal fault. A stale or ambiguous edit must fail the suite."""
    if raw.count(old) != 1:
        raise ValueError("expected one occurrence of %r" % old)
    return raw.replace(old, new)


# Remove only the unquoted acceptance. The third cited payload is identical.
NO_ACCEPTANCE = replace_once(SOURCES["ADR-002"],
                             b"**Accepted 2026-11-03** by the Captain.",
                             b"The Captain reviewed the date format.")


def record(adr_id, title, date, body, *, status="accepted", supersedes=(),
           superseded_by=(), amends=None, amended_by=None, applies_to=()):
    """Wrap arbitrary transcription bytes. None omits an optional list."""
    number = int(adr_id[4:])
    lines = ["---", "id: " + adr_id, "title: " + json.dumps(title, ensure_ascii=False),
             "status: " + status, "date: " + date,
             "issue: https://example.org/issues/%d" % number]
    for key, values in (("supersedes", supersedes), ("superseded_by", superseded_by),
                        ("amends", amends), ("amended_by", amended_by),
                        ("applies_to", applies_to)):
        if values is not None:
            lines.append(key + ": " + json.dumps(values, ensure_ascii=False))
    lines.extend(["---", "", "# %s: %s" % (adr_id, title), "", ""])
    return "\n".join(lines).encode() + body


# Independent projected surfaces. Never parse the records to make these.
PAGE = {"id": "ADR-001", "title": "Page layout", "path": "docs/adr/001-source.md",
        "status": "accepted", "supersedes": [], "superseded_by": []}
DATE = {"id": "ADR-002", "title": "Date format", "path": "docs/adr/002-date.md",
        "status": "accepted", "supersedes": [], "superseded_by": []}
MANUAL = {"id": "ADR-901", "title": "Manual layout", "path": "docs/adr/901-manual.md"}
ORDINARY = [dict(PAGE, applies_to=[]), dict(DATE, applies_to=[])]
ACCEPTED = [dict(PAGE, amended_by=["ADR-901"], applies_to=[]),
            dict(DATE, status="superseded", superseded_by=["ADR-901"], applies_to=[]),
            dict(MANUAL, status="accepted", supersedes=["ADR-002"], superseded_by=[],
                 amends=["ADR-001"], applies_to=["manual/**"])]
REJECTED = ORDINARY + [dict(MANUAL, status="rejected", supersedes=[],
                            superseded_by=[], applies_to=["manual/**"])]
HEADER = b"""## Records

| ID | Title | Status | Issue |
|---|---|---|---|
"""
ROW1 = b"| [ADR-001](001-source.md) | Page layout | `accepted` | [#1](https://example.org/issues/1) |\n"
ROW2 = b"| [ADR-002](002-date.md) | Date format | `accepted` | [#2](https://example.org/issues/2) |\n"
ROW3 = b"| [ADR-901](901-manual.md) | Manual layout | `accepted` | [#901](https://example.org/issues/901) |\n"
TABLES = {
    "ordinary": HEADER + ROW1 + ROW2,
    "accepted": HEADER + ROW1 + ROW2.replace(b"accepted", b"superseded") + ROW3,
    "rejected": HEADER + ROW1 + ROW2 + ROW3.replace(b"accepted", b"rejected"),
}
TOPICS = b"""{
  "schema_version": "adr-topics-v1",
  "topics": [{"name": "manual", "paths": ["manual/**"], "records": ["ADR-001"]}],
  "standing": ["ADR-002"]
}
"""


def index_bytes(entries):
    return json_bytes({"schema_version": "adr-index-v1", "records": entries})


def records(verdict="accepted"):
    """Fresh ADR_DIR contents. 'ordinary' is the unlinked, pre-application pair."""
    enacted = verdict == "accepted"
    rows = {"ordinary": ORDINARY, "accepted": ACCEPTED, "rejected": REJECTED}[verdict]
    files = {
        "001-source.md": record("ADR-001", "Page layout", "2026-11-02", SOURCES["ADR-001"],
                                amended_by=["ADR-901"] if enacted else None),
        "002-date.md": record("ADR-002", "Date format", "2026-11-03", SOURCES["ADR-002"],
                              status="superseded" if enacted else "accepted",
                              superseded_by=["ADR-901"] if enacted else []),
        "index.json": index_bytes(rows),
        "README.md": TABLES[verdict],
        "topics.json": TOPICS,
    }
    if verdict != "ordinary":
        files[RECORD] = record("ADR-901", "Manual layout", "2026-12-15", FINALS[verdict],
                               status=verdict, supersedes=["ADR-002"] if enacted else [],
                               amends=["ADR-001"] if enacted else None, applies_to=["manual/**"])
        files[COMPANION] = expectation(verdict)
    return files


# These recipes return ordinary build specs. Add per-layer overlays to plant
# faults before building, so descendants and both proof copies get real OIDs.
PAGE_FILE, DATE_FILE = "001-source.md", "002-date.md"


def _surfaces(files, rows):
    """Write the index and Records table from the declared effects alone."""
    files["index.json"] = index_bytes(rows)
    table = HEADER
    for row in rows:
        number = int(row["id"][4:])
        table += ("| [%s](%s) | %s | `%s` | [#%d](https://example.org/issues/%d) |\n" %
                  (row["id"], Path(row["path"]).name, row["title"], row["status"],
                   number, number)).encode()
    files["README.md"] = table


def _quote_edit(old, new):
    """Change the reviewed and rendered text together. Both seeds end in LF."""
    body = replace_once(FINALS["accepted"], old, new)
    pair = expectation(final_body_sha256=hashlib.sha256(body).hexdigest())
    applied = records()
    applied[RECORD] = replace_once(applied[RECORD], FINALS["accepted"], body)
    applied[COMPANION] = pair
    return applied, {EXPECTATION: pair, REVIEWED: replace_once(DRAFT, old, new)}


def nested_spec(substitute=False):
    """Q0 lacks 003. At Q both sources of manual 002 exist. Only its P
    companion may point at Q0. New 901 quotes the already quoted UTC line."""
    third = dict(DATE, id="ADR-003", title="Clock", path="docs/adr/003-clock.md", applies_to=[])
    q0 = records("ordinary")
    del q0[DATE_FILE]
    q0["topics.json"] = TOPICS.replace(b'["ADR-002"]', b"[]")
    _surfaces(q0, ORDINARY[:1])
    q = dict(q0)
    q["003-clock.md"] = record("ADR-003", "Clock", "2026-11-03", SOURCES["ADR-002"])
    _surfaces(q, [ORDINARY[0], third])

    inner = FINALS["accepted"].partition(b"- **Record metadata.**")[0]
    inner = inner.replace(b"ADR-002", b"ADR-003")
    inner += b"- **Record metadata.** amends: []; supersedes: []; applies_to: []\n"
    digest = hashlib.sha256(inner).hexdigest()
    pair = expectation(adr_id="ADR-002", source_commit="2" * 40, final_body_sha256=digest)
    baseline = dict(q)
    baseline["topics.json"] = TOPICS
    baseline[DATE_FILE] = record("ADR-002", "Date format", "2026-12-15", inner)
    baseline["consolidations/002.json"] = pair
    _surfaces(baseline, [*ORDINARY, third])
    pinned = dict(baseline)
    if substitute:
        pinned["consolidations/002.json"] = pair.replace(b"2" * 40, b"3" * 40)

    applied, proof = _quote_edit(b"> Print the date in UTC.", b"> > Print the date in UTC.")
    applied[DATE_FILE] = record("ADR-002", "Date format", "2026-12-15", inner,
                                status="superseded", superseded_by=["ADR-901"])
    applied["003-clock.md"] = q["003-clock.md"]
    applied["consolidations/002.json"] = proof["expectations/002.json"] = pair
    _surfaces(applied, [*ACCEPTED[:2], third, ACCEPTED[2]])
    return dict(prefix={"Q0": q0, "Q": q},
                layers=dict(P=pinned, B=baseline, A=applied, L=applied,
                            candidate=applied, external=proof))


def two_pins_spec(reverse=False):
    """Two new records with independent P (LF) and Q (CRLF) sources."""
    # B must share H with both pins but survive loss of either pin's blob.
    q, baseline = records("ordinary"), records("ordinary")
    for name in (PAGE_FILE, DATE_FILE):
        baseline[name] += b"\n"
        q[name] = q[name].replace(b"\n", b"\r\n")
    first, second = ("2" * 40, SLOT) if reverse else (SLOT, "2" * 40)
    applied = records()
    applied[COMPANION] = expectation(source_commit=first)
    applied["902-review.md"] = record("ADR-902", "Review", "2026-12-15", FINALS["rejected"],
                                      status="rejected", applies_to=["manual/**"])
    other = expectation("rejected", adr_id="ADR-902", source_commit=second)
    applied["consolidations/902.json"] = other
    _surfaces(applied, [*ACCEPTED, dict(REJECTED[-1], id="ADR-902", title="Review",
                                       path="docs/adr/902-review.md")])
    proof = {EXPECTATION: applied[COMPANION], REVIEWED: DRAFT,
             "expectations/902.json": other, "drafts/902.md": DRAFT}
    return dict(prefix={"Q": q}, layers=dict(B=baseline, A=applied, L=applied,
                                             candidate=applied, external=proof))


def mixed_spec(direction="amends", reverse=False):
    """002 has two reciprocal partners. 005 is unrelated. Each partner has
    a layer-specific blob so losing one at P or B leaves the other readable."""
    inverse = {"amends": "amended_by", "amended_by": "amends",
               "supersedes": "superseded_by", "superseded_by": "supersedes"}[direction]
    targets = ["ADR-004", "ADR-003"] if reverse else ["ADR-003", "ADR-004"]

    def linked(layer, enacted):
        files = records("accepted" if enacted else "ordinary")
        rows = list(ACCEPTED if enacted else ORDINARY)
        links = {direction: targets}
        if enacted:
            links["superseded_by"] = links.get("superseded_by", []) + ["ADR-901"]
        files[DATE_FILE] = record("ADR-002", "Date format", "2026-11-03", SOURCES["ADR-002"],
                                  status=rows[1]["status"], **links)
        rows[1] = dict(rows[1], **links)
        rows[1]["applies_to"] = rows[1].pop("applies_to")
        for number in ("003", "004", "005"):
            rid, name = "ADR-" + number, number + "-other.md"
            reciprocal = {inverse: ["ADR-002"]} if rid in targets else {}
            status = "superseded" if "superseded_by" in reciprocal else "accepted"
            body = ("## Decision\n\nAccepted at %s for %s.\n" % (layer, rid)).encode()
            if layer == "B" and not enacted:
                body += b"\n"  # Unique B blob, same H as the applied partner.
            files[name] = record(rid, "Other", "2026-11-03", body, status=status, **reciprocal)
            row = dict(DATE, id=rid, title="Other", path="docs/adr/" + name, status=status)
            rows.insert(int(number) - 1, dict(row, **reciprocal, applies_to=[]))
        _surfaces(files, rows)
        return files

    applied = linked("B", True)
    return dict(layers=dict(P=linked("P", False), B=linked("B", False),
                            A=applied, L=applied, candidate=applied))


def byte_spec(variant):
    """Vary block 3. Preserve interior spaces and pad only the real EOF."""
    source, quote = {
        "source-crlf": ("crlf", ""), "quote-crlf": ("", "crlf"),
        "source-space": ("space", ""), "quote-space": ("", "space"),
        "both-space": ("space", "space"), "source-eof": ("eof", ""),
    }[variant]
    line = b"Print the date in UTC."
    applied, proof = _quote_edit(line, line + (b" " if quote == "space" else b""))
    if quote == "crlf":
        applied[RECORD] = applied[RECORD].replace(b"\n", b"\r\n")
        proof[REVIEWED] = proof[REVIEWED].replace(b"\n", b"\r\n")
    ordinary = records("ordinary")
    for files in (ordinary, applied):
        raw = files[DATE_FILE]
        if source == "crlf":
            raw = raw.replace(b"\n", b"\r\n")
        elif source == "space":
            raw = replace_once(raw, line, line + b" ")
        elif source == "eof":
            raw = raw.partition(line)[0] + line + " \t\u2003\n\n".encode()
        files[DATE_FILE] = raw
    return dict(layers=dict(P=ordinary, B=ordinary, A=applied, L=applied,
                            candidate=applied, external=proof))


def run(argv, *, cwd=None, env=None, timeout=10):
    """Capture a real child without text conversion, including on nonzero exit."""
    return subprocess.run(argv, cwd=cwd, env=env, stdin=subprocess.DEVNULL,
                          capture_output=True, timeout=timeout)


def assert_process(result, code, stdout=b"", stderr=b""):
    unittest.TestCase().assertEqual((result.returncode, result.stdout, result.stderr),
                                    (code, stdout, stderr), str(result.args))


def readback(root):
    """Read a regular-file fixture tree, including unexpected files."""
    return {p.relative_to(root).as_posix(): p.read_bytes()
            for p in Path(root).rglob("*") if p.is_file()}


def assert_files(root, expected):
    unittest.TestCase().assertEqual(readback(root), expected, str(root))


def git_env():
    return {"PATH": os.environ["PATH"], "LC_ALL": "C",
            "GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_SYSTEM": os.devnull,
            "GIT_CONFIG_NOSYSTEM": "1", "GIT_ALLOW_PROTOCOL": "",
            "GIT_TERMINAL_PROMPT": "0", "GIT_NO_LAZY_FETCH": "1"}


def git(repo, *args):
    result = run(["git", "-C", str(repo), *args], env=git_env())
    result.check_returncode()
    return result.stdout


def recording_git(root, before_exec=""):
    """Return (PATH prefix, JSONL path). Inject test code *after* argv/env capture.

    The hook can simulate ownership, move a ref or supply a tool failure even
    when the caller strips all injected environment. Log only Git variables.
    """
    directory = Path(root).resolve() / "bin"
    directory.mkdir()
    log = directory / "git.jsonl"
    shim = directory / "git"
    shim.write_text(f"""#!{sys.executable} -I
import json, os, sys
args = sys.argv[1:]
env = {{k: v for k, v in os.environ.items() if k.startswith('GIT_')}}
with open({str(log)!r}, 'a', encoding='utf-8') as out:
    print(json.dumps(dict(argv=args, env=env)), file=out)
{before_exec}
os.execv({shutil.which('git')!r}, sys.argv)
""", encoding="utf-8")
    shim.chmod(0o755)
    return directory, log


# Write loose SHA-1 objects in the disposable fixture only. No inherited index,
# attributes, signing, hooks, remotes, wall clock or per-blob Git subprocesses.
def _object(repo, kind, data):
    raw = b"%s %d\0" % (kind, len(data)) + data
    oid = hashlib.sha1(raw).hexdigest()
    path = repo / ".git/objects" / oid[:2] / oid[2:]
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(zlib.compress(raw))
    return oid


def _tree(repo, files):
    entries = []
    # Git sorts a subtree as though its name ended in '/'.
    for name, value in files.items():
        if isinstance(value, dict):
            mode, oid, suffix = b"40000", _tree(repo, value), "/"
        else:
            mode, oid, suffix = b"100644", _object(repo, b"blob", value), ""
        entry = mode + b" " + name.encode() + b"\0" + bytes.fromhex(oid)
        entries.append((name + suffix, entry))
    return _object(repo, b"tree", b"".join(entry for _, entry in sorted(entries)))


def commit(repo, parent, files):
    """Store a complete ADR_DIR snapshot. Return its OID without moving any ref."""
    root = {}
    for path, raw in files.items():
        node = root
        *dirs, name = path.split("/")
        for part in dirs:
            node = node.setdefault(part, {})
        node[name] = raw
    tree = _tree(Path(repo), {"docs": {"adr": root}} if root else {})
    headers = ["tree " + tree]
    if parent is not None:
        headers.append("parent " + parent)
    who = "ADR Fixture <adr@example.org> 1797292800 +0000"
    headers.extend(["author " + who, "committer " + who, "", "ADR fixture", ""])
    return _object(Path(repo), b"commit", "\n".join(headers).encode())


class Fixture(NamedTuple):
    root: Path
    history: Path
    repo: Path
    records: Path
    proof: Path
    base: str
    oids: dict
    files: dict


def overlay(seed, edits):
    merged = {**seed, **edits}
    return {name: raw for name, raw in merged.items() if raw is not None}


def _bind(files, pin, slot=SLOT):
    # Only the literal tuple slot is special. Do not reserialize malformed JSON
    # or substitute arbitrary occurrences in source text, hashes or drafts.
    old = ('"source_commit": "' + slot + '"').encode()
    new = ('"source_commit": "' + pin + '"').encode()
    return {name: raw.replace(old, new) if name.startswith(("consolidations/", "expectations/"))
            else raw for name, raw in files.items()}


def _write(directory, files):
    directory.mkdir(parents=True)
    for name, raw in files.items():
        relative = Path(name)
        if relative.is_absolute() or ".." in relative.parts:
            raise ValueError("expected fixture-relative path: %r" % name)
        path = directory / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        with path.open("xb") as out:
            out.write(raw)


def build(root, spec):
    """Build under a fresh scratch root. All spec keys are optional.

    P, B, A, L, candidate and external are independent path -> bytes overlays
    (None deletes). Paths are relative to ADR_DIR or, for external, INPUTS.
    P/B start ordinary. A/L/candidate start with verdict accepted or rejected.
    Supply complete replacements via layers={name: map}. Only the example
    source_commit slot binds to P. parents maps labels to earlier labels or
    None. base, head and ref select labels independently (ref=None omits it).
    A/L bases omit the reviewed draft by default.

    prefix supplies earlier complete snapshots in ancestry order, before P.
    With Q or Q0 present, slots of forty 2s or 3s bind to them respectively.
    See nested_spec, two_pins_spec, mixed_spec and byte_spec for examples.

    nested (default) puts candidate at nested/records, separate from history.
    checkout puts it at repo/docs/adr in the history itself. export places it
    there without .git and retains a separate history. work edits the history
    working files last (in checkout these are also the candidate).
    """
    root = Path(root).resolve()
    layout = spec.get("layout", "nested")
    repo = root / "repo"
    history = repo if layout == "checkout" else root / "history"
    candidate = {"nested": root / "nested/records", "checkout": repo / "docs/adr",
                 "export": repo / "docs/adr"}[layout]
    proof = root / "proof"
    verdict = spec.get("verdict", "accepted")
    base = spec.get("base", "B")
    head = spec.get("head", "A" if layout == "checkout" else base)
    ref = spec.get("ref", base)
    prefix = spec.get("prefix", {})
    labels = (*prefix, "P", "B", "A", "L")
    parents = dict(zip(labels, (None, *labels)))
    parents.update(spec.get("parents", {}))
    external = {EXPECTATION: expectation(verdict)}
    if base in ("P", "B"):
        external[REVIEWED] = DRAFT
    ordinary, applied = records("ordinary"), records(verdict)
    seeds = dict(prefix, P=ordinary, B=ordinary, A=applied, L=applied, candidate=applied,
                 external=external)
    seeds.update(spec.get("layers", {}))
    files = {k: overlay(seed, spec.get(k, {})) for k, seed in seeds.items()}

    history.mkdir(parents=True)
    dot = history / ".git"
    (dot / "refs/remotes/origin").mkdir(parents=True)
    oids = {}

    def bind(layer):
        for source, slot in (("P", SLOT), ("Q", "2" * 40), ("Q0", "3" * 40)):
            if source in oids:
                files[layer] = _bind(files[layer], oids[source], slot)

    for label in labels:
        bind(label)
        parent = parents[label]
        oids[label] = commit(history, None if parent is None else oids[parent], files[label])
    (dot / "HEAD").write_bytes((oids[head] + "\n").encode())
    if ref is not None:
        (dot / "refs/remotes/origin/main").write_bytes((oids[ref] + "\n").encode())
    git(history, "read-tree", oids[head])
    for key in ("candidate", "external"):
        bind(key)
    working = files["candidate"] if layout == "checkout" else files[head]
    files["work"] = overlay(working, spec.get("work", {}))
    _write(history / "docs/adr", files["work"])
    if layout == "checkout":
        files["candidate"] = files["work"].copy()
    else:
        _write(candidate, files["candidate"])
    _write(proof, files["external"])
    return Fixture(root, history, repo, candidate, proof, oids[base], oids, files)


class F(unittest.TestCase):
    """Compare generated state to independent literals, Git and disk."""

    def vectors(self):
        self.assertEqual((VECTOR["adr_id"], VECTOR["title"]), ("ADR-901", "Manual layout"))
        self.assertEqual(VECTOR["metadata"], {
            "amends": ["ADR-001"], "supersedes": ["ADR-002"], "applies_to": ["manual/**"]})
        self.assertEqual([(k, v["filename"], v["title"]) for k, v in VECTOR["sources"].items()],
                         [("ADR-001", "001-source.md", "Page layout"),
                          ("ADR-002", "002-date.md", "Date format")])
        proposal = (b'- **Record metadata.** amends: ["ADR-001"]; supersedes: ["ADR-002"]; '
                    b'applies_to: ["manual/**"]\n')
        for body in (DRAFT, *FINALS.values()):
            self.assertEqual(body.split(b"## Consequences\n\n")[1:], [proposal])
        self.assertEqual(NO_ACCEPTANCE, b"## Decision\n\nThe Captain reviewed the date format.\n\n"
                         b"Print the date in UTC.\n\n## Consequences\n\nUse one clock.\n")
        for text in (b"", b"xx"):
            with self.assertRaisesRegex(ValueError, "expected one occurrence"):
                replace_once(text, b"x", b"y")

    def digests(self):
        pairs = [(DRAFT, VECTOR["draft_body_sha256"])]
        pairs.extend((body, VECTOR["sources"][key]["body_sha256"])
                     for key, body in SOURCES.items())
        pairs.extend((body, VECTOR[key]["expectation"]["final_body_sha256"])
                     for key, body in FINALS.items())
        for body, digest in pairs:
            self.assertEqual(hashlib.sha256(body).hexdigest(), digest)

    def spans(self):
        blocks = VECTOR["blocks"]
        self.assertEqual([(b["source_id"], b["section"]) for b in blocks], [
            ("ADR-001", ["## Decision"]),
            ("ADR-001", ["## Recommendation", '### Section "Résumé"']),
            ("ADR-002", ["## Decision"])])
        for block in blocks:
            raw = SOURCES[block["source_id"]]
            quote = block["quote"].encode()
            start, end = block["source_span"]
            first, last = block["source_lines"]
            self.assertEqual(raw[start:end], quote)
            self.assertEqual(b"".join(raw.splitlines(True)[first-1:last]), quote)
        for verdict, raw in FINALS.items():
            start, end = VECTOR[verdict]["decision_span"]
            self.assertEqual((start, end), (raw.index(b"## Decision\n"), raw.index(b"## Consequences\n")))
            self.assertEqual(raw[start:end].count(b"> adr-quote: "), 3)

    def slots(self):
        for verdict in ("accepted", "rejected"):
            with tempfile.TemporaryDirectory() as root:
                literal = expectation(verdict)
                self.assertEqual(json.loads(literal), dict(
                    adr_id="ADR-901", block_count=3, source_commit="1" * 40,
                    final_body_sha256=hashlib.sha256(FINALS[verdict]).hexdigest()))
                malformed = literal + b"trailing " + b"1" * 40
                f = build(root, {"verdict": verdict, "candidate": {"literal.md": literal},
                                 "external": {"expectations/902.json": malformed}})
                bound = literal.replace(b"1" * 40, f.oids["P"].encode())
                self.assertEqual((f.records / "literal.md").read_bytes(), literal)
                self.assertEqual((f.records / COMPANION).read_bytes(), bound)
                self.assertEqual((f.proof / EXPECTATION).read_bytes(), bound)
                self.assertEqual((f.proof / "expectations/902.json").read_bytes(),
                                 bound + b"trailing " + b"1" * 40)
                self.assertEqual((f.proof / REVIEWED).read_bytes(), DRAFT)
                for label in ("A", "L"):
                    self.assertEqual(git(f.history, "show", f.oids[label] + ":docs/adr/" + COMPANION),
                                     bound, label)

    def overlay(self):
        name = "001-source.md"
        edits = {k: {name: k.encode() + b"\0\xff"} for k in ("P", "B", "A", "L", "candidate", "work")}
        edits["external"] = {REVIEWED: b"independent draft"}
        with tempfile.TemporaryDirectory() as root:
            f = build(root, edits)
            for label, oid in f.oids.items():
                self.assertEqual(git(f.history, "show", oid + ":docs/adr/" + name),
                                 edits[label][name], label)
            for key, path in (("candidate", f.records), ("work", f.history / "docs/adr"),
                              ("external", f.proof)):
                for filename, raw in edits[key].items():
                    self.assertEqual((path / filename).read_bytes(), raw, key)
            for label, changes in edits.items():
                self.assertEqual({k: f.files[label][k] for k in changes}, changes, label)

    def deletion(self):
        with tempfile.TemporaryDirectory() as root:
            f = build(root, {"B": {"001-source.md": None}, "candidate": {COMPANION: None},
                             "external": {REVIEWED: None}, "work": {"002-date.md": None},
                             "layers": {"L": {}}})
            self.assertEqual(git(f.history, "ls-tree", "-r", "--name-only", f.base),
                             b"docs/adr/002-date.md\ndocs/adr/README.md\n"
                             b"docs/adr/index.json\ndocs/adr/topics.json\n")
            self.assertEqual(git(f.history, "ls-tree", f.oids["L"]), b"")
            self.assertEqual(set(readback(f.history / "docs/adr")), {"README.md", "index.json", "topics.json"})
            self.assertEqual(set(readback(f.records)), set(records()) - {COMPANION})
            self.assertEqual(set(readback(f.proof)), {EXPECTATION})

    def path_escape(self):
        with tempfile.TemporaryDirectory() as root:
            escape = Path(root).resolve() / "outside"
            for i, name in enumerate((str(escape), "../outside")):
                error = None
                try:
                    _write(escape.parent / str(i), {name: b"escaped"})
                except ValueError as exc:
                    error = str(exc)
                self.assertFalse(escape.exists())
                self.assertEqual(error, "expected fixture-relative path: %r" % name)
            # Both names denote the same file. Exclusive creation must retain
            # the first bytes even if the second write would otherwise succeed.
            target = escape.parent / "duplicate"
            refused = False
            try:
                _write(target, {"file": b"sentinel", "./file": b"changed"})
            except FileExistsError:
                refused = True
            self.assertEqual((target / "file").read_bytes(), b"sentinel")
            self.assertTrue(refused)

            # Swap the caller's alias as soon as resolve returns.
            actual, decoy = escape.parent / "actual", escape.parent / "decoy"
            actual.mkdir()
            decoy.mkdir()
            alias = escape.parent / "alias"
            alias.symlink_to(actual)
            resolve = Path.resolve

            def swap(path):
                resolved = resolve(path)
                if path == alias:
                    alias.unlink()
                    alias.symlink_to(decoy)
                return resolved

            with mock.patch.object(Path, "resolve", swap):
                f = build(alias, {})
            self.assertEqual(list(decoy.iterdir()), [])
            self.assertEqual(f.root, actual)
            self.assertEqual((actual / "proof" / REVIEWED).read_bytes(), DRAFT)

    def parents(self):
        with tempfile.TemporaryDirectory() as root:
            f = build(root, {"base": "A", "ref": "P", "head": "L",
                             "parents": {"B": None, "A": "P"}, "B": {"extra": b"unrelated"}})
            self.assertEqual(f.base, f.oids["A"])
            self.assertEqual(git(f.history, "rev-parse", "HEAD", "refs/remotes/origin/main").split(),
                             [f.oids[k].encode() for k in ("L", "P")])
            for label, parent in (("P", ""), ("B", ""), ("A", "P"), ("L", "A")):
                self.assertEqual(git(f.history, "show", "-s", "--format=%P", f.oids[label]),
                                 (f.oids.get(parent, "") + "\n").encode(), label)
            self.assertEqual(set(readback(f.proof)), {EXPECTATION})
            extra = commit(f.history, f.base, {"a/b": b"nested", "a.md": b"sibling"})
            self.assertEqual(git(f.history, "show", extra + ":docs/adr/a/b"), b"nested")
            self.assertEqual(git(f.history, "fsck", "--strict", "--no-dangling"), b"")
            self.assertEqual(git(f.history, "remote"), b"")

    def independence(self):
        with tempfile.TemporaryDirectory() as root:
            root = Path(root).resolve()
            f = build(root / "nested", {})
            self.assertEqual(f.records, f.root / "nested/records")
            self.assertEqual(f.proof, f.root / "proof")
            self.assertEqual(f.history, f.root / "history")
            self.assertEqual(f.base, f.oids["B"])
            self.assertEqual(git(f.history, "rev-parse", "refs/remotes/origin/main").strip(),
                             f.base.encode())
            self.assertEqual(git(f.history, "rev-parse", "HEAD").strip(), f.base.encode())
            self.assertEqual(git(f.history, "status", "--porcelain"), b"")
            self.assertEqual(f.oids["P"], "0afe21fc1967151449db24ed550c68860cf93a03")
            self.assertEqual(git(f.history, "rev-list", f.oids["L"]).split(),
                             [f.oids[k].encode() for k in ("L", "A", "B", "P")])
            pin = (f.proof / EXPECTATION).read_bytes()
            f.files["candidate"][COMPANION] = b"changed map"
            (f.records / COMPANION).write_bytes(b"changed file")
            self.assertEqual(f.files["external"][EXPECTATION], pin)
            self.assertEqual((f.proof / EXPECTATION).read_bytes(), pin)
            self.assertEqual(git(f.history, "show", f.oids["A"] + ":docs/adr/" + COMPANION), pin)
            for layout in ("checkout", "export"):
                other = build(root / layout, {"layout": layout, "ref": None,
                                             "work": {"README.md": b"working edit"}})
                self.assertEqual(other.oids, f.oids)
                self.assertEqual(other.records, other.root / "repo/docs/adr")
                self.assertEqual((other.repo / ".git").exists(), layout == "checkout")
                self.assertEqual(git(other.history, "for-each-ref"), b"")
                expected_head = f.oids["A"] if layout == "checkout" else f.base
                self.assertEqual(git(other.history, "rev-parse", "HEAD").strip(), expected_head.encode())
                self.assertEqual(git(other.history, "status", "--porcelain"),
                                 b" M docs/adr/README.md\n")
                self.assertEqual((other.records / "README.md").read_bytes(),
                                 b"working edit" if layout == "checkout" else TABLES["accepted"])
                assert_files(other.records, other.files["candidate"])
                self.assertEqual((other.records / COMPANION).read_bytes(), pin)

    def surfaces(self):
        # status, supersedes, superseded_by, amends, amended_by, applies_to
        plain = ("accepted", [], [], None, None, [])
        expected = {
            "accepted": [("accepted", [], [], None, ["ADR-901"], []),
                         ("superseded", [], ["ADR-901"], None, None, []),
                         ("accepted", ["ADR-002"], [], ["ADR-001"], None, ["manual/**"])],
            "rejected": [plain, plain, ("rejected", [], [], None, None, ["manual/**"])],
        }
        fields = ("supersedes", "superseded_by", "amends", "amended_by", "applies_to")
        names = ["001-source.md", "002-date.md", "901-manual.md"]
        for verdict, want in expected.items():
            with tempfile.TemporaryDirectory() as root:
                f = build(root, {"verdict": verdict})
                files = readback(f.records)
                rows = json.loads(files["index.json"])["records"]
                self.assertEqual([r["path"] for r in rows], ["docs/adr/" + n for n in names])
                self.assertEqual([(r["status"], *(r.get(k) for k in fields)) for r in rows], want)
                actual = []
                for name, row in zip(names, rows):
                    header, body = files[name].split(b"\n---\n\n")
                    fm = dict(line.split(": ", 1) for line in header.decode().splitlines()[1:])
                    actual.append((fm["status"], *(json.loads(fm.get(k, "null")) for k in fields)))
                    self.assertEqual(body, ("# %s: %s\n\n" % (row["id"], row["title"])).encode() +
                                     (FINALS[verdict] if name == RECORD else SOURCES[row["id"]]))
                self.assertEqual(actual, want)
                self.assertEqual([r.split(b"`")[1].decode() for r in files["README.md"].splitlines()[4:]],
                                 [r[0] for r in want])
                self.assertEqual(json.loads(files["topics.json"]), {
                    "schema_version": "adr-topics-v1", "standing": ["ADR-002"],
                    "topics": [{"name": "manual", "paths": ["manual/**"], "records": ["ADR-001"]}]})
                assert_files(f.records, f.files["candidate"])
                if verdict == "accepted":
                    (f.records / names[0]).write_bytes(replace_once(
                        files[names[0]], b'amended_by: ["ADR-901"]', b'amended_by: ["ADR-002"]'))
                    with self.assertRaises(AssertionError):
                        assert_files(f.records, files)

    def process(self):
        with tempfile.TemporaryDirectory() as root:
            f = build(root, {})
            prefix, log = recording_git(root, "if args == ['fail']: sys.exit('tool failure')")
            with mock.patch.dict(os.environ, GIT_DIR="elsewhere", GIT_CONFIG_COUNT="99"):
                env = git_env()
            self.assertEqual(set(env), {"PATH", "LC_ALL", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM",
                                        "GIT_CONFIG_NOSYSTEM", "GIT_ALLOW_PROTOCOL",
                                        "GIT_NO_LAZY_FETCH", "GIT_TERMINAL_PROMPT"})
            env["PATH"] = str(prefix) + os.pathsep + env["PATH"]
            env["GIT_CONFIG_COUNT"] = "0"
            env["UNRELATED"] = "private"
            with mock.patch.object(subprocess, "run", wraps=subprocess.run) as child:
                ok = run(["git", "rev-parse", "HEAD"], cwd=f.history, env=env, timeout=8)
                self.assertEqual(child.call_args.kwargs.get("timeout"), 8)
                self.assertEqual(child.call_args.kwargs.get("stdin"), subprocess.DEVNULL)
            assert_process(ok, 0, (f.base + "\n").encode())
            failed = run(["git", "fail"], env=env)
            assert_process(failed, 1, b"", b"tool failure\n")
            for code, out, err in [(0, b"", failed.stderr), (1, b"x", failed.stderr), (1, b"", b"")]:
                with self.assertRaises(AssertionError):
                    assert_process(failed, code, out, err)
            captured = {"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_SYSTEM": "/dev/null",
                        "GIT_CONFIG_NOSYSTEM": "1", "GIT_ALLOW_PROTOCOL": "",
                        "GIT_NO_LAZY_FETCH": "1", "GIT_CONFIG_COUNT": "0", "GIT_TERMINAL_PROMPT": "0"}
            self.assertEqual([json.loads(line) for line in log.read_bytes().splitlines()],
                             [{"argv": args, "env": captured} for args in (["rev-parse", "HEAD"], ["fail"])])
            with self.assertRaises(subprocess.CalledProcessError) as error:
                git(f.history, "rev-parse", "--verify", "refs/heads/absent")
            self.assertIn(b"Needed a single revision", error.exception.stderr)


CASES = ("F.vectors", "F.digests", "F.spans", "F.slots", "F.overlay", "F.deletion",
         "F.parents", "F.independence", "F.surfaces", "F.process", "F.path-escape")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("case", nargs="?", choices=CASES)
    selected = parser.parse_args().case
    for case in ([selected] if selected else CASES):
        getattr(F(), case[2:].replace("-", "_"))()
        print("PASS:", case)
    if selected is None:
        import runpy
        suite = Path(__file__).resolve().with_name("test-adr-fixtures")
        runpy.run_path(str(suite))["check_layers"](globals())
