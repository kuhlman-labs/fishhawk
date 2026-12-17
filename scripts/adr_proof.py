"""Offline proof for manual consolidations (docs/spec/adr-consolidations-v1.md).

ADR-171 (#6364, receipt issuecomment-7752984442) items 1 and 4 govern
the manual disposition and whole-record H. Item 5 governs relation effects.

verify_batch takes parse_record dictionaries with original bytes under "raw",
the Inventory from bind or collect, select's Snapshot (or None), and parse_record.
Batch.violations includes inventory.errors, not ordinary record/index checks.
Only replace C-accepted for strict_ids. Compare/write the *actual* records:
effective[id] describes the required D3 fields, never a repair to apply.
Evidence lines are physical, source_lines and span are in the pinned body
(inclusive lines, half-open bytes). Escape and bound strings at display time.
"""

from collections import defaultdict
from pathlib import Path
import runpy
from typing import NamedTuple, Optional, Tuple


_HERE = Path(__file__).resolve().parent
_TEXT = runpy.run_path(str(_HERE / "adr_text.py"))
_GRAMMAR = runpy.run_path(str(_HERE / "adr_consolidation.py"))
_EDGES = (("amends", "amended_by"), ("supersedes", "superseded_by"))
_LINKS = ("amends", "amended_by", "supersedes", "superseded_by")


class Evidence(NamedTuple):
    path: str
    adr_id: str
    line: int
    ordinal: int
    source_id: Optional[str]
    section: Tuple[str, ...]
    pin: Optional[str]
    span: Optional[Tuple[int, int]]
    source_lines: Optional[Tuple[int, int]]
    errors: Tuple[Tuple[str, str], ...]


class Batch(NamedTuple):
    strict_ids: frozenset
    effective: dict
    violations: list
    evidence: list


class _Records:
    """One immutable layer. Resolve by filename, then check the declared ID."""

    def __init__(self, records, legacy, tree=None, unavailable=None, snapshot=None, entries=None):
        self.unavailable = unavailable or {}
        self.by_id = defaultdict(list)
        self.tree = tree
        self.snapshot = snapshot
        self.entries = entries
        self.declared = {r["fm"].get("id") for r in records if r["fm"]}
        self.errors = defaultdict(list)
        for rec in records:
            self.by_id["ADR-" + rec["name"][:3]].append(rec)
        if tree is not None:
            # Preserve every legacy record rule on historical sources.
            for path, code, _ in legacy["check_records"](records):
                self.errors[path].append(code)

    def get(self, rid):
        hits = self.by_id.get(rid, [])
        if len(hits) != 1:
            return None, "duplicate records" if hits else "missing record"
        rec = hits[0]
        if rec["errors"]:
            return None, rec["errors"][0][1]
        if rec["fm"]["id"] != rid:
            return None, "filename and parsed ID differ"
        return rec, None

    def source(self, rid):
        rec, error = self.get(rid)
        if error:
            return None, error
        try:
            return _TEXT["region"](rec["raw"], rid, rec["fm"]["title"]), None
        except ValueError as exc:
            return None, str(exc)

    def manual(self, rid, fm, body, path):
        """Bind a manual disposition here. Its own entry proves its blocks."""
        analysis = _GRAMMAR["analyze"](body, rid)
        if (analysis.errors or analysis.disposition.verdict != "accepted"
                or fm.get("date") != analysis.disposition.date
                or any(fm.get(k, []) != v for k, v in analysis.metadata.items())):
            return "invalid manual acceptance"
        if path not in self.tree.paths:
            return "missing manual companion"
        try:
            raw = self.tree.read(path)
        except ValueError as exc:
            return exc
        try:
            pair = _TEXT["decode_expectation"](raw, rid, len(self.snapshot.base))
        except ValueError:
            return "invalid manual companion"
        if pair["block_count"] != len(analysis.blocks):
            return "manual companion block_count mismatch"
        if pair["final_body_sha256"] != _TEXT["body_sha256"](body):
            return "manual companion final_body_sha256 mismatch"
        # A well-formed but unavailable commit is an object failure. A
        # readable ancestor still has to be the independently declared pin.
        try:
            self.snapshot.at(pair["source_commit"])
        except ValueError as exc:
            return exc
        entry = self.entries.get(rid)
        if not entry or not entry.committed:
            return "no independently established manual companion at B"
        for origin, expected in (("B", entry.committed), ("external expectation", entry.external)):
            if expected:
                for key in pair:
                    if pair[key] != expected[key]:
                        return "manual companion %s differs from %s" % (key, origin)
        return None

    def references(self, rid, label):
        # check_records sees only readable records. Recover each C-ref by
        # identity, without parsing human-readable legacy diagnostics.
        rec, error = self.get(rid)
        if error:
            return
        for key in _LINKS:
            for target in rec["fm"].get(key, []):
                edge = "%s %s %s" % (rid, key, target)
                if target in self.unavailable:
                    for missing in self.unavailable[target]:
                        yield "C-d4-history", "%s %s %s" % (label, edge, missing)
                elif target == rid or target not in self.declared:
                    yield "C-d4-source", "%s C-ref %s" % (label, edge)


def _history(snapshot, oid, parse_record, legacy, entries):
    # HistoryError is a ValueError from a separately runpy-loaded module.
    # Limit that catch to the snapshot interface. OSError stays operational.
    try:
        tree = snapshot.at(oid)
    except ValueError as exc:
        return None, str(exc)
    records = []
    unavailable = defaultdict(list)
    for name in tree.paths:
        if not legacy["FILENAME_RE"].fullmatch(name):
            continue
        path = oid + ":docs/adr/" + name
        try:
            raw = tree.read(name)
        except ValueError as exc:
            unavailable["ADR-" + name[:3]].append("%s: %s" % (name, exc))
            continue
        try:
            # Match check-adr's universal newlines only for legacy parsing.
            text = _TEXT["legacy_text"](raw)
        except UnicodeDecodeError:
            records.append(dict(name=name, file=path, fm=None,
                                errors=[(path, "invalid UTF-8", "")]))
        else:
            records.append(dict(parse_record(path, name, text), raw=raw))
    return _Records(records, legacy, tree, unavailable, snapshot, entries), None


def _accepted(records, source, label, errors):
    if source in records.unavailable:
        for missing in records.unavailable[source]:
            errors.append(("C-d4-history", label + " " + missing))
        return None
    body, reason = records.source(source)
    if reason:
        errors.append(("C-d4-source", label + " " + reason))
        return None
    rec, _ = records.get(source)
    fm = rec["fm"]
    start = len(errors)
    codes = records.errors[rec["file"]]
    path = "consolidations/" + source[4:] + ".json"
    if fm["status"] != "accepted":
        errors.append(("C-d4-source", label + " status " + fm["status"]))
    elif path in records.tree.paths or _TEXT["scan"](body).markers or source in records.entries:
        reason = records.manual(source, fm, body, path)
        if isinstance(reason, ValueError):  # HistoryError from read or at only
            errors.append(("C-d4-history", "%s %s: %s" % (label, path, reason)))
        elif reason:
            errors.append(("C-d4-source", label + " " + reason))
        # The manual disposition replaces only the acceptance-word heuristic.
        codes = [code for code in codes if code != "C-accepted"]
    errors.extend(records.references(source, label))
    for code in codes:
        if code != "C-ref":
            errors.append(("C-d4-source", label + " " + code))
    return body if len(errors) == start else None


def _occurrence(block, pin, base, candidate, established):
    """Preserve the pinned span even if current proof fails."""
    source = block.source_id
    pinned, unavailable = pin
    errors = []
    match = body = None
    if unavailable is not None:
        errors.append(("C-d4-history", unavailable))
    else:
        body = _accepted(pinned, source, "P", errors)
        if body is not None:
            match = _GRAMMAR["match"](block, body)
            if match.error:
                code, line, why = match.error
                errors.append((code, "P line %d: %s" % (line, why)))

    if established:
        for label, records in (("B", base), ("candidate", candidate)):
            if source in records.unavailable:
                for missing in records.unavailable[source]:
                    errors.append(("C-d4-history", label + " " + missing))
                continue
            current, reason = records.source(source)
            if not reason:
                failure = _GRAMMAR["match"](block, current).error
                if failure:
                    reason = "%s line %d: %s" % failure
            if reason:
                errors.append(("C-d4-drift", label + " " + reason))
    elif body is None:
        # Even when P cannot supply a valid body for comparison, a
        # different link or object may independently be missing at B.
        errors.extend(("C-d4-history", "B " + why) for why in base.unavailable.get(source, ()))
        errors.extend(base.references(source, "B"))
    else:
        previous = _accepted(base, source, "B", errors)
        if previous is not None:
            if _TEXT["body_sha256"](previous) != _TEXT["body_sha256"](body):
                errors.append(("C-d4-source", "B body H differs from P"))
            before, _ = pinned.get(source)
            after, _ = base.get(source)
            for field in _LINKS:
                if before["fm"].get(field, []) != after["fm"].get(field, []):
                    errors.append(("C-d4-source", "B %s differs from P" % field))
    return match, errors


def _projection(rid, rec, analysis, established, result):
    """Compare actual D3 fields before returning any effective relations."""
    fm = rec["fm"]
    metadata = analysis.metadata

    def error(code, why):
        result.violations.append((rec["file"], "C-d4-" + code, rid + ": " + why))

    if metadata is not None and fm.get("applies_to") != metadata["applies_to"]:
        error("metadata", "applies_to differs from proposal")
    if not analysis.disposition:
        return
    verdict, date = analysis.disposition
    status = verdict
    if (established and verdict == "accepted" and fm.get("status") == "superseded"
            and fm.get("superseded_by")):
        status = "superseded"
    expected = dict(date=date, status=status)
    for key in ("date", "status"):
        if fm.get(key) != expected[key]:
            error("status", "expected %s %s" % (key, expected[key]))
    if not established and fm.get("superseded_by") != []:
        error("relations", "expected initial superseded_by []")
    if metadata is not None:
        expected["applies_to"] = metadata["applies_to"]
        for key, _ in _EDGES:
            enacted = metadata[key] if verdict == "accepted" else []
            expected[key] = enacted
            if fm.get(key, []) != enacted:
                error("metadata", "%s differs from %s projection" % (key, verdict))
    result.effective[rid] = expected


def _reciprocity(rid, effective, established, candidate, result):
    # Include undeclared partners, even after application. An unrelated
    # later act may change their links but cannot enact a rejected edge.
    for target, rows in sorted(candidate.by_id.items()):
        for other in rows:
            fm = other["fm"] or {}
            for key, reverse in _EDGES:
                declared = target in effective[key]
                if (rid in fm.get(reverse, [])) != declared:
                    result.violations.append((other["file"], "C-d4-relations",
                                              "%s: %s disagrees with %s %s" %
                                              (target, reverse, rid, key)))
            if (established and target in effective["supersedes"]
                    and fm.get("status") != "superseded"):
                result.violations.append((other["file"], "C-d4-relations",
                                          target + ": expected status superseded"))


def _partners(items, base, candidate, result):
    # Merge simultaneous first applications before comparing a shared partner.
    changes = defaultdict(lambda: defaultdict(list))
    targets = {}
    cited = set()
    for rid, (rec, analysis, entry) in items.items():
        effective = result.effective.get(rid, {})
        if not analysis.metadata or not effective:
            continue  # No verdict or no proposal, so effects are undefined.
        _reciprocity(rid, effective, entry.established, candidate, result)
        if not entry.established:
            for block in analysis.blocks:
                if not block.errors:
                    targets.setdefault(block.source_id, rec)
                    cited.add(block.source_id)
            for key, reverse in _EDGES:
                for target in analysis.metadata[key]:
                    targets.setdefault(target, rec)
                for target in effective[key]:
                    changes[target][reverse].append(rid)

    for target, owner in sorted(targets.items()):
        if target in base.unavailable:
            # Cited losses are reported on the individual blocks.
            if target not in cited:
                for missing in base.unavailable[target]:
                    result.violations.append((owner["file"], "C-d4-history",
                                              "%s: B %s" % (target, missing)))
            continue
        before, missing = base.get(target)
        after, invalid = candidate.get(target)
        code = "C-d4-source" if target in cited else "C-d4-relations"
        if missing or invalid:
            why = "B " + missing if missing else "candidate " + invalid
            result.violations.append((owner["file"], code, "%s: %s" % (target, why)))
            continue
        old, new = before["fm"], after["fm"]
        if target in cited:
            for key in ("title", "date", "issue", "applies_to"):
                if old.get(key) != new.get(key):
                    result.violations.append((after["file"], code,
                                              "%s: candidate %s differs from B" % (target, key)))
            body, reason = base.source(target)
            current, failure = candidate.source(target)
            if reason or failure or _TEXT["body_sha256"](body) != _TEXT["body_sha256"](current):
                result.violations.append((after["file"], code, target + ": candidate body H differs from B"))
        delta = changes[target]
        status = "superseded" if delta["superseded_by"] else old["status"]
        if new["status"] != status:
            result.violations.append((after["file"], code,
                                      "%s: expected candidate status %s" % (target, status)))
        for key in _LINKS:
            actual = new.get(key, [])
            added = set(delta[key])
            if ([x for x in actual if x not in added] != old.get(key, [])
                    or sorted(x for x in actual if x in added) != sorted(delta[key])):
                result.violations.append((after["file"], code,
                                          "%s: candidate %s differs from B plus effects" % (target, key)))


def verify_batch(records, inventory, snapshot, parse_record):
    result = Batch(frozenset(inventory.entries), {}, list(inventory.errors), [])
    if not result.strict_ids:
        return result
    legacy = runpy.run_path(str(_HERE / "check-adr"))
    candidate = _Records(records, legacy)
    by_name = {r["name"]: r for r in records}
    layers = {}
    base = None
    if snapshot is not None:
        layers[snapshot.base] = _history(snapshot, snapshot.base, parse_record, legacy, inventory.entries)
        base, error = layers[snapshot.base]
        if error is not None:
            result.violations.append((snapshot.base, "C-d4-history", error))

    items = {}
    for rid, entry in sorted(inventory.entries.items()):
        item = entry.record
        if item is None or item.file_id != rid:
            continue  # inventory already names the missing or ambiguous record
        rec = by_name[item.name]
        raw, path = item.raw, rec["file"]
        try:
            body = _TEXT["region"](raw, rid, item.title)
        except ValueError:
            # Inventory reports malformed headers. Still recover citations.
            body = raw
        offset = raw.count(b"\n") - body.count(b"\n")
        analysis = _GRAMMAR["analyze"](body, rid, None if entry.established else entry.draft)
        items[rid] = rec, analysis, entry
        for code, line, reason in analysis.errors:
            result.violations.append((path, code, "%s line %d: %s" % (rid, offset + line, reason)))
        expected = entry.expectation or entry.companion
        if expected and len(analysis.blocks) != expected["block_count"]:
            result.violations.append((path, "C-d4-expect", "%s: block_count expected %d, found %d" %
                                      (rid, expected["block_count"], len(analysis.blocks))))
        if rec["fm"] is not None:
            _projection(rid, rec, analysis, entry.established, result)

        oid = entry.expectation and entry.expectation["source_commit"]
        for block in analysis.blocks:
            match = None
            errors = [(code, reason) for code, _, reason in block.errors]
            if not errors:
                if base is None:
                    errors.append(("C-d4-history", "no proof history available"))
                elif oid is None:
                    errors.append(("C-d4-expect", "no independent source_commit"))
                else:
                    if oid not in layers:
                        layers[oid] = _history(snapshot, oid, parse_record, legacy, inventory.entries)
                    match, errors = _occurrence(block, layers[oid], base, candidate, entry.established)
                for code, reason in errors:
                    message = "%s line %d block %d %s: %s" % (
                        rid, offset + block.line, block.ordinal, block.source_id, reason)
                    result.violations.append((path, code, message))
            result.evidence.append(Evidence(path, rid, offset + block.line, block.ordinal,
                                            block.source_id, block.section, oid, match and match.span,
                                            match and match.source_lines, tuple(errors)))
    if base is not None:
        _partners(items, base, candidate, result)
    return result
