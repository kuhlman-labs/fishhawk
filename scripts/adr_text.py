"""Byte boundaries and expectations for docs/spec/adr-consolidations-v1.md.

Pass original UTF-8 bytes to region, normalize, body_sha256 and scan. region
returns the original body slice. H normalization is a one-way operation, never
a scanner pre-pass (a second pass could consume another CR). Line numbers
are one-based within the supplied bytes. Spans are half-open byte offsets
including terminators. For record coordinates add the length and LF count
of the discarded prefix. Legacy record parsing remains separate.
"""

import hashlib
import io
import json
import re
from typing import NamedTuple, Tuple


# Unicode White_Space excludes U+001C..U+001F, unlike str.rstrip() by default.
_WHITE_SPACE = ("\t\n\v\f\r \x85\xa0\u1680\u2000\u2001\u2002\u2003\u2004\u2005"
                "\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000")
_ID = re.compile(r"ADR-[0-9]{3}")


def legacy_text(raw):
    """Reproduce the legacy reader's universal newlines from the same bytes."""
    return raw.decode("utf-8").replace("\r\n", "\n").replace("\r", "\n")


def normalize(body):
    """Return the bytes hashed by ADR-113 H, preserving all interior data."""
    text = body.decode("utf-8").replace("\r\n", "\n")
    return (text.rstrip(_WHITE_SPACE) + "\n").encode("utf-8")


def body_sha256(body):
    return hashlib.sha256(normalize(body)).hexdigest()


def _lines(raw):
    """Yield (start, end, text) on LF alone, with no phantom line at EOF."""
    start = 0
    for raw_line in io.BytesIO(raw):
        end = start + len(raw_line)
        text = raw_line.decode("utf-8")
        if text.endswith("\n"):
            text = text[:-2] if text.endswith("\r\n") else text[:-1]
        yield start, end, text
        start = end


def region(raw, adr_id, title):
    """Locate D3's transcription using the already parsed front-matter values."""
    lines = _lines(raw)
    if next(lines, (0, 0, ""))[2] != "---":
        raise ValueError("missing front matter")
    for start, _, text in lines:
        if text == "---":
            # A lone CR can end front matter earlier for the legacy parser.
            # Never discard the intervening body bytes from H.
            if "---" in legacy_text(raw[:start]).split("\n")[1:]:
                raise ValueError("ambiguous front matter boundary")
            break
    else:
        raise ValueError("unterminated front matter")

    # Only blank lines may intervene. Never search past prose for a decoy H1.
    heading = next((text for _, _, text in lines if text.strip(" \t")), None)
    if not _ID.fullmatch(adr_id) or heading != "# %s: %s" % (adr_id, title):
        raise ValueError("missing or mismatched ADR heading")
    separator = next(lines, None)
    if separator is None or separator[2].strip(" \t"):
        raise ValueError("missing blank separator after ADR heading")
    return raw[separator[1]:]


class Line(NamedTuple):
    number: int
    start: int
    end: int
    text: str
    blank: bool
    level: int  # 0 outside ATX headings
    fenced: bool  # includes both delimiters
    marker: str  # heading, prefix, near-heading, near-prefix or empty


class Scan(NamedTuple):
    lines: Tuple[Line, ...]
    errors: Tuple[Tuple[str, int, str], ...]  # code, opener line, reason

    @property
    def markers(self):
        return tuple(line for line in self.lines if line.marker)

    def section_span(self, heading):
        """Include heading and all descendants through the last terminator."""
        for i in range(heading.number, len(self.lines)):
            line = self.lines[i]
            if 0 < line.level <= heading.level:
                return heading.start, line.start
        return heading.start, self.lines[-1].end

    @property
    def decision_spans(self):
        return tuple(self.section_span(line) for line in self.lines
                     if line.level == 2 and line.text == "## Decision")


_ATX = re.compile(r" {0,3}(#{1,6})(?=[ \t]|$)")
_FENCE = re.compile(r" {0,3}(`{3,}|~{3,})(.*)")


def _marker(text):
    if text == "### Consolidated clauses":
        return "heading"
    if text.startswith("> adr-quote:"):
        return "prefix"
    # Near misses trigger discovery even on ordinary-looking records. Only
    # the literal forms above can satisfy the grammar.
    compact = re.sub(r"[ \t\xa0\u1680\u2000-\u200a\u202f\u205f\u3000]+", "", text).lower()
    if compact == "###consolidatedclauses":
        return "near-heading"
    if compact.startswith(">adr-quote:"):
        return "near-prefix"
    return ""


def scan(body):
    """Find structure even without a valid header. Apply errors only for D4."""
    lines = []
    fence = ""
    for number, (start, end, text) in enumerate(_lines(body), 1):
        match = _FENCE.fullmatch(text)
        fenced = bool(fence)
        if match:
            run, info = match.groups()
            if fence:
                if run.startswith(fence) and not info.strip(" \t"):
                    fence = ""
            elif run[0] == "~" or "`" not in info:
                fence = run
                opener = number
                fenced = True

        heading = None if fenced else _ATX.match(text)
        lines.append(Line(number, start, end, text, not text.strip(" \t"),
                          len(heading[1]) if heading else 0, fenced,
                          "" if fenced else _marker(text)))
    errors = (("C-d4-fence", opener, "unclosed fence"),) if fence else ()
    return Scan(tuple(lines), errors)


def _unique(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("duplicate key %s" % ascii(key))
        result[key] = value
    return result


def _constant(token):
    raise ValueError("invalid constant " + token)


_FIELDS = ("adr_id", "block_count", "source_commit", "final_body_sha256")


def decode_expectation(raw, adr_id, oid_width=40):
    """Decode either copy once, using the repository's width, never the pin's."""
    if type(oid_width) is not int or oid_width not in (40, 64):
        raise ValueError("C-d4-expect: unsupported Git OID width")
    try:
        value = json.loads(raw.decode("utf-8"), object_pairs_hook=_unique,
                           parse_constant=_constant)
    except UnicodeDecodeError as exc:
        raise ValueError("C-d4-expect: invalid UTF-8") from exc
    except RecursionError as exc:
        raise ValueError("C-d4-expect: JSON too deep") from exc
    except ValueError as exc:
        raise ValueError("C-d4-expect: invalid JSON: %s" % exc) from exc

    if not isinstance(value, dict):
        raise ValueError("C-d4-expect: expected object")
    for key in _FIELDS:
        if key not in value:
            raise ValueError("C-d4-expect: missing " + key)
    for key in value:
        if key not in _FIELDS:
            raise ValueError("C-d4-expect: unknown key %s" % ascii(key))

    identity = value["adr_id"]
    if not isinstance(identity, str) or not _ID.fullmatch(identity) or identity != adr_id:
        raise ValueError("C-d4-expect: adr_id must match ADR-NNN and record ID")
    count = value["block_count"]
    if type(count) is not int or count <= 0:
        raise ValueError("C-d4-expect: block_count must be a positive integer")
    for key, width in (("source_commit", oid_width), ("final_body_sha256", 64)):
        token = value[key]
        if not isinstance(token, str) or not re.fullmatch("[0-9a-f]{%d}" % width, token):
            raise ValueError("C-d4-expect: %s must be %d lowercase hex digits" % (key, width))
    return value
