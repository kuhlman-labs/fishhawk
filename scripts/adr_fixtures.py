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


def _bind(files, pin):
    # Only the literal tuple slot is special. Do not reserialize malformed JSON
    # or substitute arbitrary occurrences in source text, hashes or drafts.
    old = ('"source_commit": "' + SLOT + '"').encode()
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
    parents = {"P": None, "B": "P", "A": "B", "L": "A", **spec.get("parents", {})}
    external = {EXPECTATION: expectation(verdict)}
    if base in ("P", "B"):
        external[REVIEWED] = DRAFT
    ordinary, applied = records("ordinary"), records(verdict)
    seeds = dict(P=ordinary, B=ordinary, A=applied, L=applied, candidate=applied,
                 external=external)
    seeds.update(spec.get("layers", {}))
    files = {k: overlay(seed, spec.get(k, {})) for k, seed in seeds.items()}

    history.mkdir(parents=True)
    dot = history / ".git"
    (dot / "refs/remotes/origin").mkdir(parents=True)
    oids = {}
    for label in ("P", "B", "A", "L"):
        if label != "P":
            files[label] = _bind(files[label], oids["P"])
        parent = parents[label]
        oids[label] = commit(history, None if parent is None else oids[parent], files[label])
    (dot / "HEAD").write_bytes((oids[head] + "\n").encode())
    if ref is not None:
        (dot / "refs/remotes/origin/main").write_bytes((oids[ref] + "\n").encode())
    git(history, "read-tree", oids[head])
    for key in ("candidate", "external"):
        files[key] = _bind(files[key], oids["P"])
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
        with tempfile.TemporaryDirectory() as root:
            escape = Path(root).resolve() / "outside"
            for i, name in enumerate((str(escape), "../outside")):
                with self.assertRaisesRegex(ValueError, "expected fixture-relative path"):
                    _write(escape.parent / str(i), {name: b"escaped"})
                self.assertFalse(escape.exists())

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
         "F.parents", "F.independence", "F.surfaces", "F.process")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("case", nargs="?", choices=CASES)
    selected = parser.parse_args().case
    for case in ([selected] if selected else CASES):
        getattr(F(), case[2:])()
        print("PASS:", case)
    if selected is None:
        import runpy
        suite = Path(__file__).resolve().with_name("test-adr-fixtures")
        runpy.run_path(str(suite))["check_layers"](build)
