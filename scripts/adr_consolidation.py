"""Manual D4 grammar. See docs/spec/adr-consolidations-v1.md.

ADR-171 (#6364) items 1 and 5 bind the disposition to the reviewed
Decision. Item 4 compares whole lines under H of the complete body.
https://github.com/kuhlman-labs/fishhawk/issues/6364#issuecomment-7752984442

analyze(final_body, "ADR-NNN", draft_body_or_None) assumes discovery has
already selected this ID. All inputs are original transcription bytes, never
front matter or pre-normalized text. Lines are one-based within those bytes,
spans half-open including terminators. Errors are (code, line, reason).
Analysis.errors includes each Block.errors, in addition to record errors.
Call match(block, source_body) for each syntactically intact block even
when other parts of the analysis failed. It checks occurrence alone.
"""

import datetime
import json
from pathlib import Path
import re
import runpy
from typing import NamedTuple, Optional, Tuple


_text = runpy.run_path(str(Path(__file__).resolve().with_name("adr_text.py")))
scan, normalize, Line = _text["scan"], _text["normalize"], _text["Line"]
Span = Tuple[int, int]
Error = Tuple[str, int, str]


class Block(NamedTuple):
    ordinal: int
    line: int
    span: Span
    source_id: Optional[str]
    section: Tuple[str, ...]
    quote: Tuple[str, ...]  # whole lines without terminators
    errors: Tuple[Error, ...]


class Disposition(NamedTuple):
    verdict: str  # accepted or rejected
    date: str     # YYYY-MM-DD


class Analysis(NamedTuple):
    decision_spans: Tuple[Span, ...]
    markers: Tuple[Line, ...]
    blocks: Tuple[Block, ...]
    disposition: Optional[Disposition]
    metadata: Optional[dict]
    errors: Tuple[Error, ...]


class Match(NamedTuple):
    span: Optional[Span]
    source_lines: Optional[Span]  # inclusive
    error: Optional[Error]       # source line, or citation line on syntax failure


_MANUAL = re.compile(r"\*\*(Accepted|Rejected) ([0-9]{4}-[0-9]{2}-[0-9]{2})"
                     r"\*\* by the Captain \(manual ratification\)\.")
_METADATA = "- **Record metadata.**"


def _first(document, span):
    return next((line for line in document.lines
                 if span[0] < line.start < span[1] and not line.blank), None)


def _status(document):
    return next((line for line in document.lines if line.text.startswith("**Status:")), None)


def _review(draft, content, manual, status):
    """Splice by original line offsets. Apply H once to each complete result."""
    try:
        document = scan(draft)
    except UnicodeDecodeError:
        return "invalid draft UTF-8"
    if document.errors:
        return "unclosed draft fence"
    spans = document.decision_spans
    if len(spans) != 1:
        return "expected one exact ## Decision in draft"
    first = _first(document, spans[0])
    if not first or first.marker != "heading":
        return "draft must start Decision with ### Consolidated clauses"

    old = _status(document)
    status_line = status.encode() + b"\n"
    pieces = [] if old else [status_line + b"\n"]
    for line in document.lines:
        if line == first:
            pieces.append(manual.encode() + b"\n\n")
        if line == old:
            pieces.append(status_line)
        else:
            pieces.append(draft[line.start:line.end])
    if _content(b"".join(pieces)) != content:
        return "final differs from rendered draft"
    return None


def _disposition(document, spans, content, draft, errors):
    if len(spans) != 1:
        errors.append(("C-d4-decision", 1, "expected one exact ## Decision"))
        return None
    first = _first(document, spans[0])
    manual = first and _MANUAL.fullmatch(first.text)
    if not manual:
        errors.append(("C-d4-decision", first.number if first else 1,
                       "expected manual disposition first"))
        return None
    verdict, date = manual.groups()
    try:
        datetime.date.fromisoformat(date)
    except ValueError:
        errors.append(("C-d4-decision", first.number, "invalid disposition date"))
        return None

    following = document.lines[first.number:first.number + 2]
    if len(following) != 2 or following[0].text or following[1].marker != "heading":
        errors.append(("C-d4-decision", first.number,
                       "expected two LF before ### Consolidated clauses"))
    verdict = verdict.lower()
    stamp = "ratified " + date if verdict == "accepted" else date
    status = "**Status: %s (%s).**" % (verdict, stamp)
    actual = _status(document)
    if not actual or actual.text != status:
        errors.append(("C-d4-status", actual.number if actual else 1, "expected " + status))
    if draft is not None:
        reason = _review(draft, content, first.text, status)
        if reason:
            errors.append(("C-d4-draft", 1, reason))
    return Disposition(verdict, date)


def _array(text, start):
    try:
        value, end = json.JSONDecoder().raw_decode(text, start)
    except (ValueError, RecursionError):
        raise ValueError("invalid JSON") from None
    if not isinstance(value, list):
        raise ValueError("expected array")
    for item in value:
        if not isinstance(item, str):
            raise ValueError("expected strings")
        if re.search(r"[\ud800-\udfff]", item):
            raise ValueError("invalid Unicode")
    return value, end


def _metadata(document, content, errors):
    inside = False
    rows = []
    for line in document.lines:
        if 0 < line.level <= 2:
            inside = line.text == "## Consequences"
        if inside and not line.fenced and line.text.startswith(_METADATA):
            rows.append(line)
    if len(rows) != 1:
        errors.append(("C-d4-metadata", rows[-1].number if rows else 1,
                       "expected one Record metadata line in ## Consequences"))
        return None
    row = rows[0]
    text = content[row.number - 1]
    pos = len(_METADATA)
    result = {}
    try:
        for key in ("amends", "supersedes", "applies_to"):
            prefix = ("; " if result else " ") + key + ": "
            if not text.startswith(prefix, pos):
                raise ValueError("expected " + key)
            result[key], pos = _array(text, pos + len(prefix))
        if pos != len(text):
            raise ValueError("trailing metadata")
    except ValueError as exc:
        errors.append(("C-d4-metadata", row.number, str(exc)))
        return None
    return result


def _citation(line, adr_id, errors):
    # Retain a known source for diagnostics even if its path is malformed.
    source, section = None, ()
    try:
        header = re.match(r"> adr-quote: (ADR-[0-9]{3}) ", line.text)
        if not header:
            raise ValueError("expected ADR-NNN with single spaces")
        source = header[1]
        if source == adr_id:
            raise ValueError("self citation")
        path, end = _array(line.text, header.end())
        if not path:
            raise ValueError("empty section path")
        if any("\n" in part or "\r" in part for part in path):
            raise ValueError("line break in section")
        section = tuple(path)
        if end != len(line.text):
            raise ValueError("trailing citation")
    except ValueError as exc:
        errors.append(("C-d4-citation", line.number, str(exc)))
    return source, section


def _content(body):
    # Trim only at document end. Remaining line numbers still index scan's
    # original byte offsets, even with CRLF or a missing final terminator.
    return normalize(body).decode().split("\n")[:-1]


def _payload(lines):
    if not lines or lines[0] != ">":
        raise ValueError("expected bare > separator")
    quote = []
    for line in lines[1:]:
        if line == ">":
            quote.append("")
        elif line == "> ":
            raise ValueError("padded empty line")
        elif line.startswith("> "):
            quote.append(line[2:])
        else:
            raise ValueError("missing > prefix")
    if not quote:
        raise ValueError("missing quotation")
    if not quote[0].strip(" \t") or not quote[-1].strip(" \t"):
        raise ValueError("blank quotation boundary")
    return tuple(quote)


def _blocks(document, content, spans, adr_id, errors):
    # Keep every citation as a recovery point, even outside a valid Decision.
    headings = [m for m in document.markers if m.marker == "heading"]
    if len(headings) != 1:
        errors.append(("C-d4-marker", headings[-1].number if headings else 1,
                       "expected one ### Consolidated clauses"))
    start, stop = spans[0] if spans else (0, 0)
    reserved = next((h for h in headings if start < h.start < stop), None)
    blocks = []
    lines = document.lines[:len(content)]
    i = 0
    while i < len(lines):
        line = lines[i]
        i += 1
        inside = reserved and reserved.start < line.start < stop
        if line.marker.startswith("near-"):
            errors.append(("C-d4-marker", line.number, "inexact " + line.marker[5:]))
        elif line.marker == "heading" and not start < line.start < stop:
            errors.append(("C-d4-marker", line.number, "misplaced reserved heading"))
        elif line.marker == "prefix":
            found = []
            if not inside:
                found.append(("C-d4-marker", line.number, "misplaced citation"))
            source, section = _citation(line, adr_id, found)

            # Stop before the next marker, including when its gap is missing.
            while i < len(lines):
                item = lines[i]
                if item.blank or item.level or item.fenced or item.marker:
                    break
                i += 1
            try:
                quote = _payload(content[line.number:i])
            except ValueError as exc:
                quote = ()
                found.append(("C-d4-block", line.number, str(exc)))
            if i < len(lines) and lines[i].marker == "prefix":
                found.append(("C-d4-block", line.number, "missing gap between blocks"))
            blocks.append(Block(len(blocks) + 1, line.number, (line.start, lines[i - 1].end),
                                source, section, quote, tuple(found)))
            errors.extend(found)
        elif inside and not line.blank and line.level < 3:
            errors.append(("C-d4-block", line.number, "expected heading, blank or citation"))
    if not blocks:
        errors.append(("C-d4-marker", reserved.number if reserved else 1, "missing citation"))
    return tuple(blocks)


def analyze(body, adr_id, draft=None):
    """Return syntax, proposed metadata and ordered blocks, including failures."""
    document = scan(body)
    content = _content(body)
    spans = document.decision_spans
    errors = list(document.errors)
    disposition = _disposition(document, spans, content, draft, errors)
    blocks = _blocks(document, content, spans, adr_id, errors)
    metadata = _metadata(document, content, errors)
    return Analysis(spans, document.markers, blocks, disposition, metadata, tuple(errors))


def match(block, source):
    """Resolve an intact block in one source. Keep offsets into original bytes."""
    if block.errors:
        return Match(None, None, block.errors[0])
    document = scan(source)
    if document.errors:
        return Match(None, None, document.errors[0])
    content = _content(source)
    lines = document.lines[:len(content)]
    lo, hi = 0, len(lines)
    for level, part in enumerate(block.section, 2):
        hits = [line for line in lines[lo:hi]
                if line.level == level and content[line.number - 1] == part]
        if len(hits) != 1:
            reason = "ambiguous" if hits else "missing"
            return Match(None, None, ("C-d4-section", lo or 1, "%s H%d" % (reason, level)))
        lo = hits[0].number
        hi = next((i for i in range(lo, hi) if 0 < lines[i].level <= level), hi)

    # Include both line boundaries so a fragment cannot match. Search once,
    # even for long runs of identical lines.
    section = "\n" + "\n".join(content[lo:hi]) + "\n"
    offset = section.find("\n" + "\n".join(block.quote) + "\n")
    if offset < 0:
        return Match(None, None, ("C-d4-quote", lo, "no contiguous whole-line match"))
    first = lo + section.count("\n", 0, offset)
    last = first + len(block.quote) - 1
    return Match((lines[first].start, lines[last].end), (first + 1, last + 1), None)
