"""Join consolidation evidence before any ordinary empty-directory success.

bind(ADR_DIR, signals, snapshot_or_None, INPUTS_or_None) takes one
signal(parse_record(...), raw_bytes) per candidate record, including ordinary
and damaged records. Never reopen them. Inventory.entries maps ADR-NNN to
Entry. Only entry.expectation supplies an independent pin. Inventory.errors
contains ALL (path, class, message) triples, including entry.errors. Propagate
history.HistoryError (unavailable object) and OSError (operational failure)
to the caller. collect(...) has the same arguments, but reports unavailable
B blobs in errors and continues with the same snapshot for block diagnostics.
Load with runpy.run_path under python3 -I.
"""

from collections import defaultdict
from contextlib import contextmanager, nullcontext
from dataclasses import dataclass, field
import errno
import os
from pathlib import Path
import re
import runpy
import stat
from typing import NamedTuple, Optional


_HERE = Path(__file__).resolve().parent
_TEXT = runpy.run_path(str(_HERE / "adr_text.py"))
_RECORD = re.compile(r"([0-9]{3})-[a-z0-9]+(?:-[a-z0-9]+)*\.md")
_FLAGS = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
_SEARCH = getattr(os, "O_PATH", getattr(os, "O_SEARCH", None))
_UNBOUND = object()


class Signal(NamedTuple):
    name: str
    raw: bytes
    file_id: Optional[str]
    adr_id: Optional[str]
    title: Optional[str]
    marked: bool


def signal(record, raw):
    fm = record["fm"] or {}
    match = _RECORD.fullmatch(record["name"])
    file_id = "ADR-" + match[1] if match else None
    return Signal(record["name"], raw, file_id, fm.get("id"), fm.get("title"),
                  bool(_TEXT["scan"](raw).markers))


@dataclass
class Entry:
    origins: set = field(default_factory=set)
    record: Optional[Signal] = None
    baseline: Optional[Signal] = None
    companion: Optional[dict] = None
    committed: Optional[dict] = None
    external: Optional[dict] = None
    draft: Optional[bytes] = None
    errors: list = field(default_factory=list)

    @property
    def established(self):
        return bool(self.origins & {"base-marker", "committed"})

    @property
    def expectation(self):
        return self.committed if self.established else self.external


class Inventory:
    def __init__(self, snapshot):
        self.snapshot = snapshot
        self.entries = {}
        self.errors = []
        self.unavailable_ids = set()

    def include(self, adr_id, origin):
        entry = self.entries.setdefault(adr_id, Entry())
        entry.origins.add(origin)
        return entry

    def error(self, path, message, adr_id=None, code="C-d4-expect"):
        if adr_id:
            message = adr_id + ": " + message
        error = (str(path), code, message)
        self.errors.append(error)
        if adr_id:
            self.entries[adr_id].errors.append(error)


@contextmanager
def _opened(inv, path, parent=None, *, candidate=False, file_id=None):
    """Open children at their checked parent. Only layout faults are violations."""
    flags = _FLAGS if file_id else _FLAGS | os.O_DIRECTORY
    if candidate:
        # Follow ADR_DIR once, retaining its display path for diagnostics.
        flags &= ~os.O_NOFOLLOW
    try:
        fd = os.open(path.name if parent is not None else path, flags, dir_fd=parent)
    except OSError as exc:
        if exc.errno == errno.ENOENT and candidate:
            yield None
            return
        if exc.errno not in (errno.ELOOP, errno.ENOTDIR, errno.ENOENT):
            raise
        inv.error(path, "missing, linked or wrong type of proof entry", file_id)
        yield None
        return
    try:
        yield fd
    finally:
        os.close(fd)


def _contains(ancestor, child):
    """Walk physical parents without requiring permission to list them.

    Keep the starting descriptor pinned on platforms without search handles.
    An identity lookup failure is operational, never proof of separation.
    """
    target = os.fstat(ancestor)
    current = child
    here = os.fstat(current)
    path = ".."
    try:
        while not os.path.samestat(target, here):
            if _SEARCH is None:
                parent = os.stat(path, dir_fd=child, follow_symlinks=False)
                path += "/.."
            else:
                fd = os.open("..", _SEARCH | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=current)
                if current != child:
                    os.close(current)
                current = fd
                parent = os.fstat(current)
            if os.path.samestat(here, parent):
                return False
            here = parent
        return True
    finally:
        if current != child:
            os.close(current)


def _proof_id(inv, directory, name, origin):
    suffix = ".md" if origin == "draft" else ".json"
    if not re.fullmatch(r"[0-9]{3}" + re.escape(suffix), name):
        inv.error(directory, "unexpected proof name %s" % ascii(name))
        return None
    adr_id = "ADR-" + name[:3]
    inv.include(adr_id, origin)
    return adr_id


def _store(inv, path, adr_id, origin, raw):
    entry = inv.entries[adr_id]
    if origin == "draft":
        entry.draft = raw
        return
    try:
        width = len(inv.snapshot.base) if inv.snapshot is not None else 40
        value = _TEXT["decode_expectation"](raw, adr_id, width)
    except ValueError as exc:
        inv.error(path, str(exc).partition(": ")[2], adr_id)
    else:
        setattr(entry, origin, value)


def _directory(inv, parent, directory, origin):
    with _opened(inv, directory, parent) as fd:
        if fd is None:
            return
        for name in sorted(os.listdir(fd)):
            adr_id = _proof_id(inv, directory, name, origin)
            if not adr_id:
                continue
            path = directory / name
            with _opened(inv, path, fd, file_id=adr_id) as handle:
                if handle is None:
                    continue
                info = os.fstat(handle)
                if not stat.S_ISREG(info.st_mode):
                    inv.error(path, "expected regular proof file", adr_id)
                elif info.st_nlink != 1:
                    inv.error(path, "aliased proof file", adr_id)
                else:
                    with os.fdopen(handle, "rb", closefd=False) as stream:
                        _store(inv, path, adr_id, origin, stream.read())


def overlaps(root, other):
    return _contains(root, other) or _contains(other, root)


def _local(inv, candidate, inputs, candidate_fd):
    # The CLI lends us its record directory. None means it was absent.
    directory = (_opened(inv, candidate, candidate=True) if candidate_fd is _UNBOUND
                 else nullcontext(candidate_fd))
    with directory as root:
        if root is not None:
            for name in sorted(os.listdir(root)):
                if name == "consolidations":
                    _directory(inv, root, candidate / name, "companion")
                elif name.lower() == "consolidations":
                    inv.error(candidate, "unexpected proof name %s" % ascii(name))
        if inputs is None:
            return
        with _opened(inv, inputs) as proof:
            if proof is None:
                return
            if root is not None and overlaps(root, proof):
                inv.error(inputs, "INPUTS must be separate from the candidate")
                return
            for name in sorted(os.listdir(proof)):
                origin = {"expectations": "external", "drafts": "draft"}.get(name)
                if origin:
                    _directory(inv, proof, inputs / name, origin)
                else:
                    inv.error(inputs, "unexpected input name %s" % ascii(name))


def _history(inv, base, collecting):
    tree = inv.snapshot.at(inv.snapshot.base)
    parse = runpy.run_path(str(_HERE / "check-adr"))["parse_record"]
    for name in tree.paths:
        path = base / name
        adr_id = None
        if name.startswith("consolidations/"):
            leaf = name[len("consolidations/"):]
            adr_id = _proof_id(inv, base / "consolidations", leaf, "committed")
            if not adr_id:
                continue
        elif name.split("/")[0].lower() == "consolidations":
            inv.error(path, "expected consolidations/NNN.json at base")
            continue
        elif "/" in name or not name.endswith(".md") or name == "README.md":
            continue

        # HistoryError is a ValueError from an independently runpy-loaded
        # module. Limit the catch to the read, never swallowing an OSError.
        try:
            raw = tree.read(name)
        except ValueError as exc:
            if not collecting:
                raise
            inv.error(path, "incomplete B census: " + str(exc), adr_id, "C-d4-history")
            match = _RECORD.fullmatch(name)
            if match:
                inv.unavailable_ids.add("ADR-" + match[1])
            continue
        if adr_id:
            _store(inv, path, adr_id, "committed", raw)
        else:
            try:
                yield signal(parse(str(path), name, _TEXT["legacy_text"](raw)), raw)
            except UnicodeDecodeError:
                inv.error(path, "invalid UTF-8 in baseline record")


def _index(inv, directory, signals, origin):
    # Ordinary IDs must be indexed too. An independent signal may arrive later.
    records = defaultdict(list)
    for item in signals:
        ids = set()
        if item.file_id:
            ids.add(item.file_id)
        if re.fullmatch(r"ADR-[0-9]{3}", item.adr_id or ""):
            ids.add(item.adr_id)
        if item.marked and not ids:
            inv.error(directory / item.name, "marker without a record ID")
        for adr_id in sorted(ids):
            records[adr_id].append(item)
            if item.marked:
                inv.include(adr_id, origin)
    return records


def _record(inv, directory, adr_id, records, expected):
    if len(records) != 1:
        reason = ("duplicate records: " + ", ".join(r.name for r in records)
                  if records else "missing record " + adr_id[4:] + "-slug.md")
        inv.error(directory, reason, adr_id)
        return None
    item = records[0]
    path = directory / item.name
    if item.file_id != adr_id or item.adr_id != adr_id:
        inv.error(path, "filename and parsed ID must agree", adr_id)
    elif item.title is None:
        inv.error(path, "missing record title", adr_id)
    else:
        try:
            body = _TEXT["region"](item.raw, adr_id, item.title)
            digest = _TEXT["body_sha256"](body)
        except ValueError as exc:
            inv.error(path, str(exc), adr_id)
        else:
            if expected and digest != expected["final_body_sha256"]:
                inv.error(path, "final_body_sha256 differs from record H", adr_id)
    return item


def _compare(inv, path, adr_id, value, expected, origin):
    if value and expected:
        for key in expected:
            if value[key] != expected[key]:
                inv.error(path, "%s differs from %s" % (key, origin), adr_id)


def bind(candidate, signals, snapshot, inputs):
    """Strict census. Propagate unavailable history to the caller."""
    return _bind(candidate, signals, snapshot, inputs, collecting=False)


def collect(candidate, signals, snapshot, inputs, *, candidate_fd=_UNBOUND):
    """Retain independent findings when some mandatory B blobs are lost."""
    return _bind(candidate, signals, snapshot, inputs, collecting=True, candidate_fd=candidate_fd)


def _bind(candidate, signals, snapshot, inputs, collecting, candidate_fd=_UNBOUND):
    inv = Inventory(snapshot)
    candidate = Path(candidate)
    inputs = Path(inputs) if inputs is not None else None
    current = _index(inv, candidate, signals, "marker")
    _local(inv, candidate, inputs, candidate_fd)
    if snapshot is not None:
        base = Path(snapshot.base + ":docs/adr")
        previous = _index(inv, base, _history(inv, base, collecting), "base-marker")

    for adr_id, entry in sorted(inv.entries.items()):
        stem = adr_id[4:]
        companion = Path("consolidations", stem + ".json")
        if snapshot is None:
            inv.error(candidate, "no proof history available", adr_id, "C-d4-history")
        elif entry.established:
            if previous[adr_id] or adr_id not in inv.unavailable_ids:
                entry.baseline = _record(inv, base, adr_id, previous[adr_id], entry.committed)
            if "committed" not in entry.origins:
                inv.error(base / companion, "missing committed companion", adr_id)
            if not current[adr_id] or "companion" not in entry.origins:
                inv.error(candidate, "verify B %s and investigate an older branch or deletion. "
                          "Integrate current main or restore omissions and rerun" % snapshot.base, adr_id)
        elif previous[adr_id]:
            inv.error(base, "new ID already exists as an ordinary record at B", adr_id)
        elif adr_id in inv.unavailable_ids:
            inv.error(base, "new ID already has a record filename at B", adr_id)

        if inputs is not None:
            external = inputs / "expectations" / (stem + ".json")
            if "external" not in entry.origins:
                inv.error(external, "missing external expectation", adr_id)
            _compare(inv, external, adr_id, entry.external, entry.committed, "B")
            draft = inputs / "drafts" / (stem + ".md")
            if entry.established and "draft" in entry.origins:
                inv.error(draft, "unexpected draft for established ID", adr_id)
            elif snapshot is not None and not entry.established and "draft" not in entry.origins:
                inv.error(draft, "missing reviewed draft", adr_id)
        elif snapshot is not None and not entry.established:
            inv.error(candidate, "new ID requires external proof (--proof). B %s may predate an "
                      "established pair. Verify current main externally and have the operator "
                      "refresh stale refs before retrying" % snapshot.base, adr_id)

        if "companion" not in entry.origins:
            inv.error(candidate / companion, "missing companion", adr_id)
        _compare(inv, candidate / companion, adr_id, entry.companion, entry.expectation,
                 "B" if entry.established else "external expectation")
        entry.record = _record(inv, candidate, adr_id, current[adr_id],
                               entry.expectation or entry.companion)
    return inv
