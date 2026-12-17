"""Independent inputs and expectations for scripts/test-adr-consolidations.

Load with runpy. CASES names the recipes. materialize(case, root) is setup
only, in an empty disposable directory. Scenario.fixture is adr_fixtures'
Fixture (including independent layer maps), argv includes the executable,
env is the child environment, and result is (exit, stdout bytes, stderr bytes).
Use streams(scenario, mode) for --records-table and --write-index. The
expected index is also in root/expected-index.json. No CLI output is sampled.

ADR-171 (#6364, https://github.com/kuhlman-labs/fishhawk/issues/6364#issuecomment-7752984442)
items 1 and 4 govern the manual disposition and whole-record H. Only the
explicit comparison uses the live Go reader. Automatic rows test the bridge.

python3 -I scripts/adr_scenarios.py [S.group[/case]]
python3 -I scripts/adr_scenarios.py --fixture CASE DIR
python3 -I scripts/adr_scenarios.py --compare-excerpt RECORD
"""

import argparse
import hashlib
import json
import os
from pathlib import Path
import runpy
import shutil
import subprocess
import sys
import tempfile
from typing import NamedTuple
import unittest
from unittest import mock


HERE = Path(__file__).resolve().parent
HELPERS = ("check-adr", "adr_text.py", "adr_consolidation.py", "adr_history.py",
           "adr_inventory.py", "adr_proof.py")
F = runpy.run_path(str(HERE / "adr_fixtures.py"))
VECTOR = F["VECTOR"]
replace = F["replace_once"]
REC, FILE, EXP, DRAFT = F["RECORD"], F["COMPANION"], F["EXPECTATION"], F["REVIEWED"]
PAGE, DATE, OTHER = "001-source.md", "002-date.md", "003-other.md"
ONE, TWO, THIRD, RID = "ADR-001", "ADR-002", "ADR-003", "ADR-901"
PRE, YES, NO = (F["records"](v) for v in ("ordinary", "accepted", "rejected"))
FINAL = F["FINALS"]["accepted"]
# Deterministic ordinary snapshots with identical contents, B a child of P.
PIN = "0afe21fc1967151449db24ed550c68860cf93a03"
ADVANCED = "c43ead78b9112cabadabb1cc17609b359d36a928"
CASES = {}


def row(name, change, spec=None, **want):
    CASES[name] = (change, spec or {}, want)


def problem(kind, reason, path=REC):
    return path, "C-d4-" + kind, reason


def expect(reason, path=REC, rid=RID):
    return problem("expect", rid + ": " + reason, path)


def field(raw, key, value):
    prefix = (key + ": ").encode()
    line = prefix + (value.encode() if isinstance(value, str) else json.dumps(value).encode())
    old = next((s for s in raw.splitlines() if s.startswith(prefix)), None)
    if old is None:
        return replace(raw, b"\napplies_to:", b"\n" + line + b"\napplies_to:")
    return replace(raw, b"\n" + old, b"\n" + line)


def surfaces(files, rows):
    """Author index and table from explicit rows, never from parsed records."""
    files["index.json"] = F["index_bytes"](rows)
    files["README.md"] = F["HEADER"] + b"".join(
        ("| [%s](%s) | %s | `%s` | [#%d](https://example.org/issues/%d) |\n" %
         (r["id"], Path(r["path"]).name, r["title"], r["status"],
          int(r["id"][4:]), int(r["id"][4:]))).encode() for r in rows)


def edited(*edits, final_only=(), count=3, verdict="accepted"):
    """Use literal LF-terminated bodies. Bind a fresh H even on syntax errors."""
    original = F["FINALS"][verdict]
    body, draft = original, F["DRAFT"]
    for old, new in edits:
        body, draft = replace(body, old, new), replace(draft, old, new)
    for old, new in final_only:
        body = replace(body, old, new)
    pair = F["expectation"](verdict, block_count=count, final_body_sha256=hashlib.sha256(body).hexdigest())
    return dict(verdict=verdict, candidate={REC: replace(F["records"](verdict)[REC], original, body), FILE: pair},
                external={EXP: pair, DRAFT: draft})


row("accepted", "apply the reviewed three blocks")
row("accepted-links", "amend 001 and supersede 002")
row("front-cr", "use a lone CR before the candidate title",
    dict(candidate={REC: replace(YES[REC], b"\ntitle:", b"\rtitle:")}), lines=(28, 32, 41))
row("rejected", "reject both proposals despite quoted acceptance", dict(verdict="rejected"))
row("unchanged", "B equals P", dict(base="P"))
row("advanced", "B advances beyond P without changing either source",
    dict(B={"README.md": PRE["README.md"] + b"\n## Notes\n"}))
row("reviewed-draft", "alter only the reviewed draft", dict(external={DRAFT: F["DRAFT"] + b"Extra.\n"}),
    problems=[problem("draft", "ADR-901 line 15: final differs from rendered draft")])

LAST = b'#### Date\n\n> adr-quote: ADR-002 ["## Decision"]\n>\n> Print the date in UTC.\n\n'
partial = edited((LAST, b""), (b'amends: ["ADR-001"]; supersedes: ["ADR-002"]',
                               b'amends: []; supersedes: []'),
                 (b" and the entire rule of ADR-002", b""), count=2)
part = partial["candidate"]
part.update({PAGE: PRE[PAGE], DATE: PRE[DATE],
             REC: field(field(part[REC], "amends", []), "supersedes", [])})
surfaces(part, F["ORDINARY"] + [dict(F["REJECTED"][-1], status="accepted")])
row("partial", "quote only part of 001 without enacting any edge", partial, blocks=2, no_edges=True)

BAD_QUOTE = ("quote", "P line 3: no contiguous whole-line match")
title = b"> Keep the title."
row("invalid-and-bad", "product disposition and a changed second quote",
    edited((title, b"> Keep a title."), final_only=[(b"(manual ratification)", b"(product ratification)")]),
    problems=[problem("decision", "ADR-901 line 23: expected manual disposition first")],
    failures={2: BAD_QUOTE}, invalid=True)
row("override", "replace a retained heading only in the final",
    edited(final_only=[(b"#### Date", b"#### Another date")]),
    problems=[problem("draft", "ADR-901 line 15: final differs from rendered draft")])
for name, old, new in (
        ("one-byte", title, b"> Keep the Title."),
        ("indent", b">   - Preserve", b">  - Preserve"),
        ("punctuation", title, b"> Keep the title!"),
        ("paraphrase", title, b"> Retain the title.")):
    row(name, "change block 2 to " + repr(new), edited((old, new)), failures={2: BAD_QUOTE})
row("prose", "unquoted prose between blocks", edited((b"#### Date", b"Free text.\n\n#### Date")),
    problems=[problem("block", "ADR-901 line 40: expected heading, blank or citation")],
    lines=(29, 33, 44))
for name, old, new, why, source in (
        ("bad-json", b'ADR-001 ["## Decision"]', b"ADR-001 [bad]", "invalid JSON", ONE),
        ("bad-id", b'ADR-001 ["## Decision"]', b'ADR-X ["## Decision"]',
         "expected ADR-NNN with single spaces", None)):
    row(name, "malformed first citation", edited((old, new)),
        problems=[problem("citation", "ADR-901 line 29: " + why)],
        failures={1: ("citation", why)}, sources={1: source}, sections={1: ()})

section = '### Section "Résumé"'
for name, path, why in (
        ("wrong-parent", ["## Decision", section], "P line 10: missing H3"),
        ("skipped-level", ["## Recommendation", "#" + section], "P line 1: missing H3"),
        ("overlong", ["## " + "a" * 500], "P line 1: missing H2"),
        ("escaped-diagnostic", ['## "bad"\t\\\x1b'], "P line 1: missing H2")):
    old = json.dumps(["## Recommendation", section], ensure_ascii=False, separators=(",", ":"))
    row(name, "alter the second citation path", edited((old.encode(), json.dumps(path).encode())),
        failures={2: ("section", why)}, sections={2: tuple(path)})
for name, heading in (("indented", b"  ## Context"), ("extra-decision", b"## Decision addendum")):
    row(name, "Go alone includes " + heading.decode(),
        edited((b"## Consequences", heading + b"\n\nExtra prose.\n\n## Consequences")))

for gone in (False, True):
    row("erased-and-file-gone" if gone else "erased", "erase markers under an ordinary acceptance",
        dict(candidate={REC: replace(YES[REC], FINAL, b"## Decision\n\nAccepted for manual/**.\n"),
                        FILE: None if gone else YES[FILE]}), blocks=0,
        problems=([expect("missing companion", FILE)] if gone else []) + [
            expect("final_body_sha256 differs from record H"),
            problem("decision", "ADR-901 line 17: expected manual disposition first"),
            problem("marker", "ADR-901 line 15: expected one ### Consolidated clauses"),
            problem("marker", "ADR-901 line 15: missing citation"),
            problem("metadata", "ADR-901 line 15: expected one Record metadata line in ## Consequences"),
            expect("block_count expected 3, found 0")])

missing = expect("missing record 901-slug.md", ".")
missing_file = expect("missing companion", FILE)
no_pin = {n: ("expect", "no independent source_commit") for n in (1, 2, 3)}
row("missing-record", "omit 901 but retain both tuples",
    dict(layers={"candidate": {**PRE, FILE: YES[FILE]}}), blocks=0, problems=[missing])
row("missing-file", "omit candidate tuple", dict(candidate={FILE: None}), problems=[missing_file])
row("missing-draft", "omit reviewed draft", dict(external={DRAFT: None}),
    problems=[expect("missing reviewed draft", "$proof/" + DRAFT)])
row("missing-external", "omit independent tuple", dict(external={EXP: None}),
    problems=[expect("missing external expectation", "$proof/" + EXP)], failures=no_pin, unpinned=True)
extra_id = "ADR-902"
extra_file = "consolidations/902.json"
extra_exp = "expectations/902.json"
extra_pair = F["expectation"](adr_id=extra_id)
no_ext = expect("missing external expectation", "$proof/" + extra_exp, extra_id)
no_draft = expect("missing reviewed draft", "$proof/drafts/902.md", extra_id)
no_file = expect("missing companion", extra_file, extra_id)
no_rec = expect("missing record 902-slug.md", ".", extra_id)
row("extra-file", "extra candidate tuple for 902", dict(candidate={extra_file: extra_pair}),
    problems=[no_ext, no_draft, no_rec], extra=True)
row("extra-external", "extra independent tuple for 902", dict(external={extra_exp: extra_pair}),
    problems=[no_draft, no_file, no_rec], extra=True)
# A second marked record, no additional edges or proof. Keep the ordinary surfaces valid.
extra_rec = "902-manual.md"
extra = {extra_rec: part[REC].replace(b"ADR-901", b"ADR-902").replace(b"issues/901", b"issues/902")}
surfaces(extra, F["ACCEPTED"] + [dict(F["REJECTED"][-1], status="accepted", id=extra_id,
                                      path="docs/adr/" + extra_rec)])
row("extra-record", "extra marked 902 without proof", dict(candidate=extra),
    problems=[no_ext, no_draft, no_file], extra=True, second=True)
for name, key, value in (("count", "block_count", 2), ("final-hash", "final_body_sha256", "f" * 64)):
    pair = F["expectation"](**{key: value})
    row(name, "both tuples carry wrong " + key, dict(candidate={FILE: pair}, external={EXP: pair}),
        problems=[expect("block_count expected 2, found 3" if name == "count"
                         else "final_body_sha256 differs from record H")])
alternate = F["expectation"](source_commit=ADVANCED)
row("substituted-pin", "substitute another valid pin in the companion", dict(candidate={FILE: alternate}),
    problems=[expect("source_commit differs from external expectation", FILE)])

row("missing-source", "002 absent only at P", dict(P={DATE: None}),
    failures={3: ("source", "P missing record")})
row("invented-source", "cite 777 using the exact quote from 002",
    edited((b"> adr-quote: ADR-002", b"> adr-quote: ADR-777")), sources={3: "ADR-777"},
    failures={3: ("source", "P missing record")}, effects=[problem("source", "ADR-777: B missing record")])


def no_acceptance(raw):
    return replace(raw, F["SOURCES"][TWO], F["NO_ACCEPTANCE"])


row("source-no-acceptance", "same UTC quote but no Decision acceptance in ordinary 002",
    dict(P={DATE: no_acceptance(PRE[DATE])}, B={DATE: no_acceptance(PRE[DATE])},
         candidate={DATE: no_acceptance(YES[DATE])}),
    failures={3: ("source", "P C-accepted")})
row("first-status", "source status changes at B", dict(B={DATE: field(PRE[DATE], "status", "proposed")}),
    failures={3: ("source", "B status proposed")})
row("first-body", "change outside quotation at B",
    dict(B={DATE: PRE[DATE] + b"Changed.\n"}, candidate={DATE: YES[DATE] + b"Changed.\n"}),
    failures={3: ("source", "B body H differs from P")})
row("current-byte", "current 002 loses pinned quote", dict(base="L", candidate={
    DATE: replace(YES[DATE], b"UTC.", b"GMT.")}),
    failures={3: ("drift", "candidate C-d4-quote line 1: no contiguous whole-line match")})


def related(rows, record, key, reverse, target, status=None):
    """Give an uncited third record a real, reciprocal relation."""
    result = [r.copy() for r in rows]
    partner = next(r for r in result if r["id"] == target)
    partner[reverse] = [THIRD]
    partner["applies_to"] = partner.pop("applies_to")
    raw = field(record, reverse, [THIRD])
    if status:
        raw = field(raw, "status", status)
        partner["status"] = status
    third = dict(id=THIRD, title="Other", path="docs/adr/" + OTHER, status="accepted",
                 supersedes=[], superseded_by=[])
    third[key] = [target]
    third["applies_to"] = []
    result.insert(2, third)
    files = {Path(partner["path"]).name: raw,
             OTHER: F["record"](THIRD, "Other", "2026-12-15", b"## Decision\n\nAccepted.\n",
                                **{key: [target]})}
    surfaces(files, result)
    return files


def successor(rows, raw, target, status=None):
    return related(rows, raw, "supersedes", "superseded_by", target, status)


row("first-links", "new reciprocal amendment at B",
    dict(B=related(F["ORDINARY"], PRE[DATE], "amends", "amended_by", TWO),
         candidate=related(F["ACCEPTED"], YES[DATE], "amends", "amended_by", TWO)),
    failures={3: ("source", "B amended_by differs from P")})
row("status-only", "later supersession of source, existing successor",
    dict(base="L", L=successor(F["ACCEPTED"], YES[PAGE], ONE),
         candidate=successor(F["ACCEPTED"], YES[PAGE], ONE, "superseded")))
later = successor(F["ACCEPTED"], YES[REC], RID, "superseded")
row("later-successor", "supersede 901 only after A", dict(base="L", L=later, candidate=later),
    status="superseded")
for verdict, files, rows in (("accepted", YES, F["ACCEPTED"]), ("rejected", NO, F["REJECTED"])):
    row("new-successor" if verdict == "accepted" else "new-successor-reject",
        "premature reciprocal successor for " + verdict + " 901",
        dict(verdict=verdict, candidate=successor(rows, files[REC], RID)),
        problems=[problem("relations", "ADR-901: expected initial superseded_by []")])

for i, (key, reverse, name, rid) in enumerate((("amends", "amended_by", PAGE, ONE),
                                               ("supersedes", "superseded_by", DATE, TWO))):
    reciprocal = problem("relations", "%s: %s disagrees with ADR-901 %s" % (rid, reverse, key), name)
    changed = problem("source", "%s: candidate %s differs from B plus effects" % (rid, reverse), name)
    rows = [r.copy() for r in F["REJECTED"]]
    rows[i] = F["ACCEPTED"][i]
    rows[-1][key] = [rid]
    rows[-1]["applies_to"] = rows[-1].pop("applies_to")
    enacted = {REC: field(NO[REC], key, [rid]), name: YES[name]}
    surfaces(enacted, rows)
    status_error = [problem("source", "ADR-002: expected candidate status accepted", DATE)] if i else []
    row("reject-" + key, "enact rejected " + key + " at both ends",
        dict(verdict="rejected", candidate=enacted), lines=(28, 32, 41) if i else (29, 33, 42),
        problems=[problem("metadata", "ADR-901: %s differs from rejected projection" % key)],
        effects=[reciprocal] + status_error + [changed])
    single = {name: field(PRE[name], reverse, [RID])}
    rows = [r.copy() for r in F["REJECTED"]]
    rows[i][reverse] = [RID]
    rows[i]["applies_to"] = rows[i].pop("applies_to")
    surfaces(single, rows)
    row("reject-reciprocal-super" if i else "reject-reciprocal", "plant only " + reverse,
        dict(verdict="rejected", candidate=single), effects=[reciprocal, changed],
        legacy=[(name, "C-recip-rev" if i else "C-amend-recip-rev",
                 "key '%s' names 'ADR-901', but 901-manual.md's %s does not name '%s'" %
                 (reverse, key, rid))])
wrong = {PAGE: field(YES[PAGE], "amended_by", [TWO])}
surfaces(wrong, [dict(F["ACCEPTED"][0], amended_by=[TWO]), *F["ACCEPTED"][1:]])
row("wrong-reciprocal", "point the amendment backlink at 002 in both surfaces",
    dict(candidate=wrong), effects=[
        problem("relations", "ADR-001: amended_by disagrees with ADR-901 amends", PAGE),
        problem("source", "ADR-001: candidate amended_by differs from B plus effects", PAGE)],
    legacy=[(REC, "C-amend-recip-fwd",
             "key 'amends' names 'ADR-001', but 001-source.md's amended_by does not name 'ADR-901'"),
            (PAGE, "C-amend-recip-rev",
             "key 'amended_by' names 'ADR-002', but 002-date.md's amends does not name 'ADR-001'")])
uncited = edited((LAST, b""), count=2, verdict="rejected")
uncited["B"] = successor(F["ORDINARY"], PRE[DATE], TWO)
uncited["candidate"].update(successor(F["REJECTED"], NO[DATE], TWO, "superseded"))
row("reject-status", "change only status with an unrelated reciprocal successor", uncited,
    blocks=2, effects=[problem("relations", "ADR-002: expected candidate status accepted", DATE)])

ordinary = dict(layers={"candidate": PRE, "external": {}})
row("ordinary", "explicit directory, no independent evidence", ordinary, plain=True)
stale_index = PRE["index.json"].replace(b'"status": "accepted"', b'"status": "rejected"', 1)
row("ordinary-index", "stale status only in index", dict(ordinary, candidate={"index.json": stale_index}),
    plain=True, index=[("index.json", "C-index-stale",
                       "entry 'docs/adr/001-source.md' field 'status' is \"rejected\" but the record says \"accepted\"")])
row("ordinary-table", "stale status only in table", dict(ordinary, candidate={
    "README.md": PRE["README.md"].replace(b"`accepted`", b"`rejected`", 1)}), plain=True,
    table=[("README.md", "C-table-stale", "line 5: docs/adr/001-source.md field 'status' is "
            "\"rejected\" but expected \"accepted\"; edit the Records row in README.md to match index.json, "
            "which is generated from the records and never from the table")])
row("explicit-no-proof", "explicit directory cannot borrow any history", isolated=True,
    problems=[problem("history", "ADR-901: no proof history available", ".")],
    failures={n: ("history", "no proof history available") for n in (1, 2, 3)}, unpinned=True)

checkout = dict(layout="checkout", base="A")
row("default-intact", "HEAD and origin/main both A", checkout)
for case, head in (("default-erased", "L"), ("behind-baseline", "B")):
    row(case, "origin/main=A, ordinary HEAD=" + head,
        dict(checkout, head=head, layers={"candidate": PRE, "L": PRE}), blocks=0,
        problems=[expect("verify B $B and investigate an older branch or deletion. "
                         "Integrate current main or restore omissions and rerun", "."), missing_file, missing])
row("default-substitution", "HEAD changes the pin while origin/main retains A",
    dict(checkout, head="L", L={FILE: alternate}, candidate={FILE: alternate}),
    problems=[expect("source_commit differs from B", FILE)])
row("default-first", "new pair at HEAD with origin/main=B", dict(checkout, base="B"),
    problems=[expect("new ID requires external proof (--proof). B $B may predate an established pair. "
                     "Verify current main externally and have the operator refresh stale refs before retrying", ".")],
    failures=no_pin, unpinned=True)
for case, layout in (("export", "export"), ("no-ref", "checkout")):
    row(case, "ordinary " + case + " inside a decoy parent",
        dict(ordinary, layout=layout, ref=None, head="B"), plain=True)
    row(case + "-signal", "marked " + case + " inside a decoy parent",
        dict(layout=layout, ref=None, head="A"), unpinned=True,
        problems=[problem("history", "ADR-901: no proof history available", ".")],
        failures={n: ("history", "no proof history available") for n in (1, 2, 3)})
for case, why in (("missing-pin", "missing commit "), ("deleted-object", "missing commit "),
                  ("broken-object", "invalid commit identity "), ("shallow", "missing commit ")):
    row(case, why + "P", {} if case == "missing-pin" else checkout,
        failures={n: ("history", why + PIN) for n in (1, 2, 3)})

default_plain = dict(ordinary, layout="checkout", head="B")
row("broken-checkout", "linked .git directory without signals", default_plain, plain=True,
    operational="invalid .git at $repo")
row("tool-error", "Git fails on ordinary checkout", default_plain, plain=True,
    operational="git rev-parse (exit 1): fixture git failed")
row("unreadable", "ref read denied on ordinary checkout", default_plain, plain=True,
    operational="git for-each-ref (exit 1): fixture ref read denied")
row("foreign", "foreign checkout needs exact narrowed ownership allowance", checkout)


# Byte offsets in the original source, including its physical terminator.
for variant, span in (("source-crlf", (58, 82)), ("quote-crlf", (54, 77)),
                      ("source-space", None), ("quote-space", None),
                      ("both-space", (54, 78)), ("source-eof", (54, 82))):
    row(variant, "vary UTC line: " + variant, F["byte_spec"](variant),
        spans={3: span}, failures={} if span else {3: ("quote", "P line 1: no contiguous whole-line match")})

for case in ("nested-ok", "nested-pin"):
    bad = case == "nested-pin"
    row(case, "manual 002 at P cites " + ("Q0" if bad else "Q"), F["nested_spec"](bad),
        other=TWO, spans={3: (627, 652)}, bounds={3: (30, 30)},
        failures={3: ("source", "P manual companion source_commit differs from B")} if bad else {})


def blob_id(raw):
    return hashlib.sha1(b"blob %d\0" % len(raw) + raw).hexdigest()


for case, lost in (("two-pins", None), ("first-pin-lost", RID), ("second-pin-lost", extra_id)):
    oid = blob_id(PRE[DATE] if lost == RID else PRE[DATE].replace(b"\n", b"\r\n")) if lost else None
    row(case, "bind 901 to LF and 902 to CRLF" + (" without " + lost + " source blob" if lost else ""),
        F["two_pins_spec"](), other=extra_id, remove=oid,
        failures={3: ("history", "P 002-date.md: missing blob " + oid)} if lost else {},
        failed_id=lost)

# Remove a B blob before census. An unrelated loss must still fail census
# without adding a block error. S6 separately exercises loss after binding.
for case, absent, lost in (("mixed-partners", True, "004"), ("mixed-absent", True, None),
                           ("mixed-lost", False, "004"), ("mixed-clean", False, None),
                           ("mixed-unrelated", False, "005"), ("mixed-absent-unrelated", True, "005")):
    mixed = F["mixed_spec"]()
    faults, problems = [], []
    oid = None
    if absent:
        mixed["B"] = {OTHER: None}
        faults.append(("source", "B C-ref ADR-002 amends ADR-003"))
    if lost:
        name = lost + "-other.md"
        oid = blob_id(mixed["layers"]["B"][name])
        problems.append(problem("history", "incomplete B census: missing blob " + oid, "$B:docs/adr/" + name))
        if lost == "004":
            faults.append(("history", "B ADR-002 amends ADR-004 004-other.md: missing blob " + oid))
    row(case, "002 partners at B: " + case, mixed, remove=oid, problems=problems, partner_errors=faults)


class Scenario(NamedTuple):
    case: str
    fixture: object
    argv: list
    env: dict
    change: str
    expectation: dict
    index: bytes
    violations: list
    evidence: list
    effective: dict

    @property
    def result(self):
        return streams(self)


def paths(f, findings):
    result = []
    for name, code, reason in findings:
        path = (name.replace("$B", f.base) if name.startswith("$B:") else
                f.records / name.replace("$proof", str(f.proof)))
        result.append((str(path), code, reason.replace("$B", f.base)))
    return result


def oracle(f, want, verdict):
    """Build the ordered Batch oracle from the literal block spans and faults."""
    errors = paths(f, want.get("problems", ()))
    evidence, effective = [], {}
    count = want.get("blocks", 0 if want.get("plain") else 3)
    ids = [RID]
    if want.get("other"):
        ids.append(want["other"])
    elif want.get("second"):
        ids.append(extra_id)
    for rid in sorted(ids):
        inner = rid == TWO
        review = rid == extra_id and want.get("other") == extra_id
        second = rid == extra_id and not review
        name = {TWO: DATE, RID: REC, extra_id: "902-review.md" if review else extra_rec}[rid]
        path = str(f.records / name)
        linked = rid == RID and verdict == "accepted" and not want.get("no_edges")
        status = "superseded" if inner else "rejected" if review else want.get("status", verdict)
        if count and not want.get("invalid"):
            effective[rid] = dict(date="2026-12-15", status=status,
                                  applies_to=[] if inner else ["manual/**"], amends=[ONE] if linked else [],
                                  supersedes=[TWO] if linked else [])
        lines = want.get("lines", (28, 32, 41) if inner or review or verdict == "rejected" else (29, 33, 42))
        pin = None if second or want.get("unpinned") else f.oids["Q" if inner or review else "P"]
        for n, vector in enumerate(VECTOR["blocks"][:2 if second else count], 1):
            source = want.get("sources", {}).get(n, vector["source_id"])
            if inner and n == 3:
                source = THIRD
            heading = want.get("sections", {}).get(n, tuple(vector["section"]))
            line = lines[n - 1]
            span, bounds = tuple(vector["source_span"]), tuple(vector["source_lines"])
            if review:
                span = ((124, 221), (47, 107), (58, 82))[n - 1]
            if rid == RID:
                span = want.get("spans", {}).get(n, span)
                bounds = want.get("bounds", {}).get(n, bounds)
            faults = want.get("partner_errors", ()) if n == 3 else ()
            if second:
                faults = (no_pin[n],)
            elif rid == want.get("failed_id", RID) and n in want.get("failures", {}):
                faults = (want["failures"][n],)
            issues = tuple(("C-d4-" + kind, why) for kind, why in faults)
            for kind, why in faults:
                if kind != "drift" and not why.startswith("B "):
                    span = bounds = None
                if kind != "citation":  # already in the syntax errors
                    errors.append(problem(kind, "%s line %d block %d %s: %s" %
                                          (rid, line, n, source, why), path))
            evidence.append((path, rid, line, n, source, heading, pin, span, bounds, issues))
    return errors + paths(f, want.get("effects", ())), evidence, effective


def verified_pairs(s):
    """Successful tuple lines in record order, including historical 002."""
    _, spec, want = CASES[s.case]
    pairs = {RID: s.expectation}
    if want.get("other"):
        rid = want["other"]
        external = spec["layers"]["external"]["expectations/" + rid[4:] + ".json"]
        pairs[rid] = dict(json.loads(external), source_commit=s.fixture.oids["Q"])
    return sorted(pairs.items())


def streams(s, mode=""):
    """Exact expected adapter streams for this invocation (including ordinary checks)."""
    f = s.fixture
    _, spec, want = CASES[s.case]
    if "operational" in want:
        return 2, b"", ("check-adr: FAILED: %s\n" % want["operational"].replace("$repo", str(f.repo))).encode()
    directory = f.records
    table = mode == "--records-table" or not s.argv[1:]
    write = mode == "--write-index"
    count = len(json.loads(s.index)["records"])
    out = []
    for path, rid, line, n, source, section_path, pin, span, bounds, issues in s.evidence:
        heading = json.dumps([v[:80] + "..." if len(v) > 80 else v for v in section_path])
        location = " span=%d:%d lines=%d-%d" % (*span, *bounds) if span else ""
        result = ",".join(code for code, _ in issues) or "occurrence evidence only"
        out.append("check-adr: %s:%d: %s block %d source=%s section=%s pin=%s%s: %s" %
                   (path, line, rid, n, source or "?", heading, pin or "?", location, result))
    errors = paths(f, want.get("legacy", ())) + s.violations
    if not write:
        errors += paths(f, want.get("index", ()))
    clean = not errors
    if table and clean and not write:
        errors += paths(f, want.get("table", ()))
    out.extend("check-adr: %s: [%s] %s" % e for e in errors)
    if not errors and s.evidence:
        for rid, pair in verified_pairs(s):
            verdict = "rejected" if rid == extra_id else spec.get("verdict", "accepted")
            out.append("check-adr: %s %s 2026-12-15 %s" % (rid, verdict, json.dumps(pair, sort_keys=True)))
    if clean and not write:
        out.append("check-adr: %s/topics.json: topic map valid (1 topic(s), 1 standing record(s))" % directory)
    err = ""
    if errors:
        if write:
            err = "check-adr: %d record violation(s) — refusing to write %s/index.json" % (len(errors), directory)
        else:
            err = "check-adr: %d violation(s) in %s" % (len(errors), directory)
            if table and not clean:
                err += "; the Records table was not compared (it is compared once the record and index checks pass)"
            if not clean:
                err += "; the topic map was not checked (it is checked once the record and index checks pass)"
        err += "\n"
    elif write:
        out.append("check-adr: wrote %s/index.json (%d record(s))" % (directory, count))
    else:
        summary = "check-adr: %d record(s) consistent with %s/index.json" % (count, directory)
        if table:
            summary += "; the Records table in %s/README.md agrees (%d row(s))" % (directory, count)
        else:
            summary += "; the Records table was not compared (pass --records-table to compare it for an explicit ADR_DIR)"
        out.append(summary)
    return int(bool(errors)), "".join(line + "\n" for line in out).encode(), err.encode()


def object_path(f, label):
    oid = f.oids[label]
    return f.history / ".git/objects" / oid[:2] / oid[2:]


def prepare_checkout(f, case, env):
    scripts = f.repo / "scripts"
    scripts.mkdir()
    for name in HELPERS:
        shutil.copy(HERE / name, scripts / name)
    if f.repo == f.history:
        info = f.repo / ".git/info"
        info.mkdir()
        (info / "exclude").write_bytes(b"/scripts/\n")
    if case.startswith(("export", "no-ref")):
        parent = F["build"](f.root / "decoy", {"base": "A"})
        (parent.history / ".git").rename(f.root / ".git")
    if case == "broken-checkout":
        (f.repo / ".git").rename(f.repo / "saved-git")
        (f.repo / ".git").symlink_to("saved-git")
    if case in ("foreign", "tool-error", "unreadable"):
        expected = ["-C", str(f.repo), "-c", "safe.directory=" + str(f.repo)]
        hook = {
            "foreign": "if args[:4] != %r: sys.exit('dubious ownership')" % expected,
            "tool-error": "sys.exit('fixture git failed')",
            "unreadable": "if 'for-each-ref' in args: sys.exit('fixture ref read denied')",
        }[case]
        prefix, _ = F["recording_git"](f.root, hook)
        env["PATH"] = str(prefix) + os.pathsep + env["PATH"]
        if case == "foreign":
            env.update(GIT_CONFIG_COUNT="1", GIT_CONFIG_KEY_0="safe.directory", GIT_CONFIG_VALUE_0="*")


def materialize(case, root):
    if case not in CASES:
        raise ValueError("unknown fixture: " + case)
    change, spec, want = CASES[case]
    root = Path(root).resolve()
    root.mkdir(parents=True, exist_ok=True)
    if any(root.iterdir()):
        raise ValueError("fixture directory must be empty: " + str(root))
    f = F["build"](root, spec)
    verdict = spec.get("verdict", "accepted")
    # Keep the writer oracle independent of the candidate and the builder.
    seed = spec.get("layers", {}).get("candidate", YES if verdict == "accepted" else NO)
    index = spec.get("candidate", {}).get("index.json", seed["index.json"])
    if case == "ordinary-index":
        index = PRE["index.json"]
    for name, raw in (("base", (f.base + "\n").encode()), ("expected-index.json", index),
                      ("before/" + PAGE, f.files["B"][PAGE]), ("before/" + DATE, f.files["B"][DATE])):
        path = root / name
        path.parent.mkdir(exist_ok=True)
        with path.open("xb") as out:
            out.write(raw)
    env = F["git_env"]()
    if spec.get("layout"):
        prepare_checkout(f, case, env)
        argv = [str(f.repo / "scripts/check-adr")]
    else:
        argv = [str(HERE / "check-adr")]
        if not (want.get("plain") or want.get("isolated")):
            argv.extend(["--proof", str(f.history), f.base, str(f.proof)])
        argv.append(str(f.records))
    if want.get("remove"):
        oid = want["remove"]
        (f.history / ".git/objects" / oid[:2] / oid[2:]).unlink()
    if case in ("missing-pin", "deleted-object", "shallow"):
        object_path(f, "P").unlink()
        if case == "shallow":
            (f.history / ".git/shallow").write_text(f.base + "\n", encoding="ascii")
    if case == "broken-object":
        object_path(f, "P").write_bytes(object_path(f, "B").read_bytes())
    pair = {}
    if not want.get("plain"):
        external = (spec.get("external", {}).get(EXP) or
                    spec.get("layers", {}).get("external", {}).get(EXP) or F["expectation"](verdict))
        pair = dict(json.loads(external), source_commit=f.oids["P"])
    return Scenario(case, f, argv, env, change, pair, index, *oracle(f, want, verdict))


# The Go reader operates on the entire record, without H normalization.
# One immutable input for both readers, no imports from the Go workspace.
BRIDGE = b"""package decisionrecord

import (
    "os"
    "testing"
)

func TestBridge(t *testing.T) {
    raw, err := os.ReadFile("record")
    if err != nil { t.Fatal(err) }
    excerpt, _ := DecisionExcerpt(raw)
    if err := os.WriteFile("excerpt", excerpt, 0600); err != nil { t.Fatal(err) }
}
"""


def real_reader():
    return (HERE.parent / "backend/internal/decisionrecord/excerpt.go").read_bytes()


def go_excerpt(raw, source):
    with tempfile.TemporaryDirectory() as directory:
        scratch = Path(directory)
        (scratch / "record").write_bytes(raw)
        (scratch / "excerpt.go").write_bytes(source)
        (scratch / "bridge_test.go").write_bytes(BRIDGE)
        env = dict(os.environ, GOTOOLCHAIN="local", GOWORK="off", GOPROXY="off",
                   GOSUMDB="off", GOENV="off", GOFLAGS="-trimpath")
        proc = F["run"](["go", "test", "-count=1", "excerpt.go", "bridge_test.go"],
                        cwd=scratch, env=env, timeout=90)
        if proc.returncode:
            raise OSError("go test exited %d: %r" % (proc.returncode, (proc.stderr or proc.stdout)[:500]))
        return (scratch / "excerpt").read_bytes()


def compare_excerpt(record, *, reader=real_reader):
    """Return exit and streams so tests can compare the complete escaped diff."""
    try:
        raw = Path(record).read_bytes()
        spans = runpy.run_path(str(HERE / "adr_text.py"))["scan"](raw).decision_spans
        actual = go_excerpt(raw, reader())
    except subprocess.TimeoutExpired:
        return 2, b"", b"DecisionExcerpt FAILED: go test timed out\n"
    except (OSError, UnicodeError) as exc:
        return 2, b"", ("DecisionExcerpt FAILED: %s\n" % exc).encode()
    if len(spans) != 1 or not actual:
        return 1, ("missing or ambiguous excerpt: scanner=%d Go=%d\n" %
                   (len(spans), bool(actual))).encode(), b""
    start, end = spans[0]
    expected = raw[start:end]
    if expected != actual:
        return 1, b"excerpt differs\nscanner=%r\nGo=%r\n" % (expected, actual), b""
    return 0, b"excerpt equal (%d bytes)\n" % len(actual), b""


CHECK = unittest.TestCase()
CHECK.maxDiff = None
equal = CHECK.assertEqual


def check_batch(s):
    """Exercise frozen APIs directly. Never require the next slice's CLI."""
    f = s.fixture
    _, spec, want = CASES[s.case]
    c, h, inv, proof = (runpy.run_path(str(HERE / name)) for name in
                        ("check-adr", "adr_history.py", "adr_inventory.py", "adr_proof.py"))
    legacy_text = runpy.run_path(str(HERE / "adr_text.py"))["legacy_text"]
    explicit = None if spec.get("layout") else f.records
    args = (f.history, f.base, f.proof) if "--proof" in s.argv else None
    if s.case in ("ordinary", "export", "no-ref"):
        with mock.patch.dict(os.environ, PATH=str(f.root / "no-tools")):
            if s.case == "no-ref":  # real checkout, even without a signal
                with CHECK.assertRaises(FileNotFoundError) as error:
                    h["select"](f.repo, explicit, None)
                equal(error.exception.filename, "git")
            else:
                equal(h["select"](f.repo, explicit, None), None)
    with mock.patch.dict(os.environ, s.env, clear=True):
        if "operational" in want:
            with CHECK.assertRaises(OSError) as error:
                h["select"](f.repo, explicit, args)
            equal(str(error.exception), want["operational"].replace("$repo", str(f.repo)))
            equal(s.result, (2, b"", ("check-adr: FAILED: %s\n" % error.exception).encode()))
            return
        snapshot = h["select"](f.repo, explicit, args)
        records = []
        for path in sorted(f.records.glob("*.md")):
            if path.name != "README.md":
                raw = path.read_bytes()
                rec = c["parse_record"](str(path), path.name, legacy_text(raw))
                records.append(dict(rec, raw=raw))
        signals = [inv["signal"](r, r["raw"]) for r in records]
        inventory = inv["collect"](f.records, signals, snapshot, f.proof if args else None)
        batch = proof["verify_batch"](records, inventory, snapshot, c["parse_record"])
    ids = set() if want.get("plain") else {RID}
    if want.get("other"):
        ids.add(want["other"])
    if want.get("extra"):
        ids.add(extra_id)
    equal(batch.strict_ids, ids, s.case)
    equal(batch.violations, s.violations, s.case)
    equal(batch.evidence, s.evidence, s.case)
    equal(batch.effective, s.effective, s.case)
    equal(c["check_records"](records), paths(f, want.get("legacy", ())), s.case)
    rows = [c["index_entry"](r) for r in records]
    equal(F["index_bytes"](rows), s.index, s.case)
    errors, entries = c["check_index"](str(f.records / "index.json"), records)
    equal(errors, paths(f, want.get("index", ())), s.case)
    if not errors:
        equal(c["check_table"](str(f.records / "README.md"), entries), paths(f, want.get("table", ())), s.case)
        equal(c["check_topics"](str(f.records / "topics.json"), entries)[0], [], s.case)
    code, out, err = s.result
    equal(code, int(bool(batch.violations or errors)), s.case)
    equal(bool(err), bool(code), s.case)
    equal(out.count(b"occurrence evidence only"), sum(not e.errors for e in batch.evidence), s.case)
    equal(out.count(b"record(s) consistent"), 1 - code, s.case)
    equal(out.count(b'"final_body_sha256":'), 0 if code else len(batch.effective), s.case)
    for file, kind, reason in batch.violations:
        CHECK.assertIn(("check-adr: %s: [%s] %s\n" % (file, kind, reason)).encode(), out)
    for e in batch.evidence:
        heading = json.dumps([v if len(v) <= 80 else v[:80] + "..." for v in e.section])
        CHECK.assertIn((":%d: %s block %d source=%s section=%s pin=%s" %
                        (e.line, e.adr_id, e.ordinal, e.source_id or "?", heading, e.pin or "?")).encode(), out)
        if e.span:
            CHECK.assertIn(("span=%d:%d lines=%d-%d" % (*e.span, *e.source_lines)).encode(), out)
    if not code and batch.evidence:
        for rid, pair in verified_pairs(s):
            equal(inventory.entries[rid].expectation, pair)
            CHECK.assertIn(json.dumps(pair, sort_keys=True).encode(), out)
    if s.case == "foreign":
        with mock.patch.dict(os.environ, dict(s.env, GIT_CONFIG_VALUE_0="/other"), clear=True):
            with CHECK.assertRaisesRegex(OSError, "dubious ownership"):
                h["select"](f.repo, None, None)
    if s.case.startswith("ordinary"):
        for mode in ("", "--records-table", "--write-index"):
            argv = s.argv[:1] + ([mode] if mode else []) + s.argv[1:]
            F["assert_process"](F["run"](argv, env=s.env), *streams(s, mode))
        equal((f.records / "index.json").read_bytes(), s.index)


def check_links(f, wrong):
    # Read both persisted projections independently, including absent fields.
    rows = json.loads((f.records / "index.json").read_bytes())["records"]
    fields = ("amends", "amended_by", "supersedes", "superseded_by")
    expected = [
        (ONE, "accepted", [], [TWO] if wrong else [RID], [], []),
        (TWO, "superseded", [], [], [], [RID]),
        (RID, "accepted", [ONE], [], [TWO], []),
    ]
    equal([(r["id"], r["status"], *(r.get(k, []) for k in fields)) for r in rows], expected)
    actual = []
    for name in (PAGE, DATE, REC):
        header = (f.records / name).read_bytes().split(b"\n---\n")[0]
        fm = dict(line.split(": ", 1) for line in header.decode().splitlines()[1:])
        actual.append((fm["id"], fm["status"], *(json.loads(fm.get(k, "[]")) for k in fields)))
    equal(actual, expected)
    equal((f.records / REC).read_bytes().split(b"## Consequences\n\n")[1],
          b'- **Record metadata.** amends: ["ADR-001"]; supersedes: ["ADR-002"]; applies_to: ["manual/**"]\n')


def check_recipe(case, root):
    s = materialize(case, root)
    f = s.fixture
    _, spec, want = CASES[case]
    layout = spec.get("layout", "nested")
    base = spec.get("base", "B")
    equal(f.base, f.oids[base])
    equal((root / "base").read_bytes(), (f.base + "\n").encode())
    equal(f.records, root / ("nested/records" if layout == "nested" else "repo/docs/adr"))
    equal(f.history, root / ("repo" if layout == "checkout" else "history"))
    equal(f.proof, root / "proof")
    F["assert_files"](root / "before", {n: f.files["B"][n] for n in (PAGE, DATE)})
    equal((root / "expected-index.json").read_bytes(), s.index)
    if layout == "nested":
        args = [] if want.get("plain") or want.get("isolated") else [
            "--proof", str(root / "history"), f.base, str(root / "proof")]
        equal(s.argv, [str(HERE / "check-adr"), *args, str(f.records)])
    else:
        equal(s.argv, [str(root / "repo/scripts/check-adr")])
        F["assert_files"](f.repo / "scripts", {name: (HERE / name).read_bytes() for name in HELPERS})
        equal(os.access(s.argv[0], os.X_OK), True)
        equal((f.repo / ".git").exists(), layout == "checkout")
    if case != "broken-checkout":
        git = F["git"]
        head = spec.get("head", "A" if layout == "checkout" else base)
        equal(git(f.history, "rev-parse", "HEAD").decode().strip(), f.oids[head])
        ref = spec.get("ref", base)
        equal(git(f.history, "for-each-ref", "--format=%(objectname) %(refname)"),
              (f.oids[ref] + " refs/remotes/origin/main\n").encode() if ref else b"")
        if case.startswith(("export", "no-ref")):
            equal(git(root, "rev-parse", "refs/remotes/origin/main").decode().strip(), f.oids["A"])
        for label, oid in f.oids.items():
            if label == "P" and case in ("broken-object", "missing-pin", "deleted-object", "shallow"):
                continue  # actual absence or corruption checked on every block below
            listing = git(f.history, "ls-tree", "-rz", oid + ":docs/adr")
            actual = {line.split(b"\t")[1].decode(): line.split()[2].decode()
                      for line in listing.split(b"\0")[:-1]}
            equal(actual, {k: blob_id(v) for k, v in f.files[label].items()}, case + "/" + label)
        if case == "behind-baseline":
            equal(git(f.history, "status", "--porcelain"), b"")
        if case == "shallow":
            equal(git(f.history, "rev-parse", "--is-shallow-repository"), b"true\n")
    if not want.get("plain"):
        verdict = spec.get("verdict", "accepted")
        pair = dict(VECTOR[verdict]["expectation"], source_commit=f.oids["P"])
        if case in ("count", "partial", "reject-status"):
            pair["block_count"] = 2
        if case == "final-hash":
            pair["final_body_sha256"] = "f" * 64
        elif REC in f.files["candidate"] and case not in ("erased", "erased-and-file-gone"):
            body = (f.records / REC).read_bytes().replace(b"\r\n", b"\n").split(b"\n\n", 2)[2]
            pair["final_body_sha256"] = hashlib.sha256(body).hexdigest()
        equal(s.expectation, pair, case)
        if case != "missing-external":
            equal(json.loads((f.proof / EXP).read_bytes()), pair)
        if case not in ("missing-file", "erased-and-file-gone", "default-erased", "behind-baseline"):
            if case in ("substituted-pin", "default-substitution"):
                pair["source_commit"] = f.oids["B"]
            equal(json.loads((f.records / FILE).read_bytes()), pair)
    if want.get("other"):
        rid = want["other"]
        pair = dict(verified_pairs(s))[rid]
        raw = (f.records / (DATE if rid == TWO else "902-review.md")).read_bytes()
        equal(pair, dict(adr_id=rid, source_commit=f.oids["Q"], block_count=3,
                         final_body_sha256=hashlib.sha256(raw.split(b"\n\n", 2)[2]).hexdigest()))
        equal(json.loads((f.proof / ("expectations/" + rid[4:] + ".json")).read_bytes()), pair)
        equal(json.loads((f.records / ("consolidations/" + rid[4:] + ".json")).read_bytes()), pair)
    if case in ("accepted-links", "wrong-reciprocal"):
        check_links(f, case == "wrong-reciprocal")
    if case in ("accepted-links", "source-no-acceptance"):
        # Keep every body identical across P, B and application. Only the
        # acceptance wording differs between these two recipes.
        body = F["NO_ACCEPTANCE"] if case == "source-no-acceptance" else F["SOURCES"][TWO]
        for layer in ("P", "B", "candidate"):
            equal(f.files[layer][DATE].split(b"\n\n", 2)[2], body)
        CHECK.assertIn(VECTOR["blocks"][2]["quote"].encode(), body)
    check_batch(s)
    F["assert_files"](f.proof, f.files["external"])
    candidate = f.files["candidate"].copy()
    if case == "ordinary-index":  # writer ran last
        candidate["index.json"] = s.index
    F["assert_files"](f.records, candidate)


def recipe_control(name, root):
    if name in ("unknown-case", "nonempty-dir"):
        case, reason, before = "unknown", "unknown fixture", {}
        if name == "nonempty-dir":
            case, reason, before = "accepted", "directory must be empty", {"sentinel": b"keep"}
            (root / "sentinel").write_bytes(b"keep")
        result = F["run"]([sys.executable, "-I", __file__, "--fixture", case, str(root)])
        F["assert_files"](root, before)
        equal((result.returncode, result.stdout), (2, b""))
        CHECK.assertIn(reason.encode(), result.stderr)
        with CHECK.assertRaisesRegex(ValueError, reason):
            materialize(case, root)
        F["assert_files"](root, before)
    elif name in ("fixture-io", "fixture-git"):
        target = root / "output"
        env = F["git_env"]()
        if name == "fixture-io":
            target.write_bytes(b"keep")
            reason = b"[Errno 17]"
        else:
            git_stub = root / "git"
            git_stub.write_bytes(b"#!/bin/sh\nexit 7\n")
            git_stub.chmod(0o755)
            env["PATH"] = str(root)
            reason = b"exit status 7"
        result = F["run"]([sys.executable, "-I", __file__, "--fixture", "accepted", target], env=env)
        equal((result.returncode, result.stdout), (2, b""))
        CHECK.assertIn(reason, result.stderr)
        if name == "fixture-io":
            equal(target.read_bytes(), b"keep")
    elif name == "ids":
        equal((VECTOR["adr_id"], list(VECTOR["sources"])), (RID, [ONE, TWO]))
        equal(set(CASES), set("""
accepted accepted-links advanced bad-id bad-json behind-baseline broken-checkout broken-object
count current-byte default-erased default-first default-intact default-substitution
deleted-object erased erased-and-file-gone escaped-diagnostic explicit-no-proof export
export-signal extra-decision extra-external extra-file extra-record final-hash first-body
first-links first-status foreign front-cr indent indented invalid-and-bad invented-source later-successor
missing-external missing-file missing-pin missing-record missing-source new-successor
new-successor-reject no-ref no-ref-signal one-byte ordinary ordinary-index ordinary-table
overlong override paraphrase partial prose punctuation reject-amends reject-reciprocal
reject-reciprocal-super reject-status reject-supersedes rejected reviewed-draft shallow
skipped-level source-no-acceptance status-only substituted-pin tool-error unchanged unreadable
wrong-parent wrong-reciprocal missing-draft nested-ok nested-pin two-pins first-pin-lost second-pin-lost
mixed-partners mixed-clean mixed-lost mixed-absent mixed-unrelated mixed-absent-unrelated
quote-crlf source-crlf source-space quote-space both-space source-eof
""".split()))
    elif name == "independence":
        f = materialize("accepted", root).fixture
        (f.records / FILE).write_bytes(b"changed")
        (f.proof / DRAFT).write_bytes(b"edited")
        equal((f.proof / EXP).read_bytes(), F["expectation"](source_commit=PIN))
        equal(F["git"](f.history, "show", f.oids["A"] + ":docs/adr/" + FILE),
              F["expectation"](source_commit=PIN))
        equal((f.records / REC).read_bytes(), YES[REC])
    elif name == "layout":
        # Resolve once. Swapping the caller's alias must not retarget construction.
        directory, other, alias = root / "first", root / "second", root / "alias"
        directory.mkdir()
        other.mkdir()
        alias.symlink_to(directory)
        build = F["build"]

        def swap(path, spec):
            alias.unlink()
            alias.symlink_to(other)
            return build(path, spec)

        with mock.patch.dict(F, build=swap):
            equal(materialize("accepted", alias).fixture.root, directory)
        equal(list(other.iterdir()), [])
    elif name == "bytes":
        scripts = export_scripts(root / "export")
        install_reader(scripts, YES[REC], FINAL[178:653])
        cmd = [sys.executable, "-I", str(scripts / "adr_scenarios.py")]
        root = root / "fixture"
        root.mkdir()
        records = root / "nested/records"
        pair = dict(VECTOR["accepted"]["expectation"], source_commit=PIN)
        message = "accepted %s apply the reviewed three blocks %s\n" % (json.dumps(pair, sort_keys=True), records)
        F["assert_process"](F["run"](cmd + ["--fixture", "accepted", str(root)], cwd=root), 0, message.encode())
        equal((root / "proof" / DRAFT).read_bytes(), VECTOR["draft"].encode())
        equal((records / REC).read_bytes().split(b"\n\n", 2)[2], VECTOR["accepted"]["body"].encode())
        equal((root / "expected-index.json").read_bytes(), F["index_bytes"](F["ACCEPTED"]))
        equal((root / "base").read_bytes(), (ADVANCED + "\n").encode())
        result = F["run"](cmd + ["--compare-excerpt", str(records / REC)], cwd=root, timeout=100)
        F["assert_process"](result, 0, b"excerpt equal (475 bytes)\n")
    else:
        check_recipe(name, root)


def export_scripts(root):
    """Copy the bridge and its test inputs only. Never copy a Go workspace."""
    scripts = root / "scripts"
    scripts.mkdir(parents=True)
    for name in ("adr_scenarios.py", "test-adr-scenarios", "adr_fixtures.py", "adr_text.py"):
        shutil.copy(HERE / name, scripts)
    example = root / "docs/spec/examples/adr-consolidations-v1.json"
    example.parent.mkdir(parents=True)
    shutil.copy(F["EXAMPLE"], example)
    return scripts


def fixture_reader(raw, result):
    """A literal Go answer for exactly one input. No reader algorithm here."""
    return ("""package decisionrecord

func DecisionExcerpt(raw []byte) ([]byte, bool) {
    if string(raw) != %s { panic("unexpected bridge input") }
    return []byte(%s), %s
}
""" % (json.dumps(raw.decode()), json.dumps(result.decode()), "true" if result else "false")).encode()


def install_reader(scripts, raw, result):
    path = scripts.parent / "backend/internal/decisionrecord/excerpt.go"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(fixture_reader(raw, result))


def check_isolation(root, path):
    # Use individual selectors so a child cannot re-enter this test.
    scripts = export_scripts(root / "export")
    for script, case, label in (("adr_scenarios.py", "S.recipes/bytes", "S.recipes/bytes"),
                                ("adr_scenarios.py", "S.excerpt/equal", "S.excerpt/equal"),
                                ("adr_scenarios.py", "S.excerpt/missing", "S.excerpt/missing"),
                                ("adr_scenarios.py", "S.excerpt/tool-error", "S.excerpt/tool-error"),
                                ("test-adr-scenarios", "excerpt", "S.cli/excerpt")):
        result = F["run"]([sys.executable, "-I", scripts / script, case], cwd=root, timeout=210)
        F["assert_process"](result, 0, ("PASS: " + label + "\n").encode())
    equal((scripts.parent / "backend").exists(), False)
    result = F["run"]([sys.executable, "-I", scripts / "adr_scenarios.py", "--compare-excerpt", path],
                      cwd=root)
    equal((result.returncode, result.stdout), (2, b""))
    CHECK.assertIn(b"DecisionExcerpt FAILED: ", result.stderr)
    CHECK.assertIn(b"/backend/internal/decisionrecord/excerpt.go", result.stderr)


INDENTED = b"  ## Context\n\nExtra prose.\n\n"
ADDENDUM = b"## Decision addendum\n\nExtra prose.\n\n"
PLURAL = b"## Decisions\n\nPlural.\n\n"
EXTRAS = {"equal": b"", "indented": INDENTED, "extra": ADDENDUM, "plural": PLURAL,
          "combined": INDENTED + ADDENDUM + PLURAL.upper(), "crlf": b"", "same-size": b""}


def check_excerpt(name, root):
    path = root / REC
    path.write_bytes(YES[REC])
    source = fixture_reader(YES[REC], FINAL[178:653])

    def compare():
        return compare_excerpt(path, reader=lambda: source)

    if name == "isolation":
        check_isolation(root, path)
    elif name in EXTRAS:
        extra_bytes = EXTRAS[name]
        insert = extra_bytes
        if name == "combined":
            # Joining Decision sections must exclude the intervening H2.
            insert = INDENTED + ADDENDUM + b"## Other\n\nOmit me.\n\n" + PLURAL.upper()
        raw = replace(YES[REC], b"## Consequences", insert + b"## Consequences")
        start, end = VECTOR["accepted"]["decision_span"]
        expected = FINAL[start:end]
        if name == "crlf":
            raw, expected = (v.replace(b"\n", b"\r\n") for v in (raw, expected))
        answer = expected + extra_bytes
        if name == "same-size":
            answer = replace(expected, b"Keep the title.", b"Keep the Title.")
            equal(len(answer), len(expected))
        source = fixture_reader(raw, answer)
        path.write_bytes(raw)
        # Change the path after the initial read. Both readers still see the original.
        run = F["run"]

        def capture(argv, **kwargs):
            equal(argv, ["go", "test", "-count=1", "excerpt.go", "bridge_test.go"])
            equal([kwargs["env"][k] for k in ("GOTOOLCHAIN", "GOWORK", "GOPROXY", "GOSUMDB")],
                  ["local", "off", "off", "off"])
            equal((kwargs["env"]["GOENV"], kwargs["env"]["GOFLAGS"]), ("off", "-trimpath"))
            equal(kwargs["timeout"], 90)
            scratch = kwargs["cwd"]
            equal((scratch / "record").read_bytes(), raw)
            equal((scratch / "excerpt.go").read_bytes(), source)
            return run(argv, **kwargs)

        reader = Path.read_bytes

        def swap(p):
            value = reader(p)
            if p == path:
                p.write_bytes(b"changed")
            return value

        # An ambient setting must not mask a missing override.
        ambient = dict.fromkeys(("GOTOOLCHAIN", "GOWORK", "GOPROXY", "GOSUMDB", "GOENV", "GOFLAGS"), "decoy")
        with mock.patch.dict(F, run=capture), mock.patch.object(Path, "read_bytes", swap), \
                mock.patch.dict(os.environ, ambient):
            result = compare()
        equal(path.read_bytes(), b"changed")
        if extra_bytes or name == "same-size":
            equal(result, (1, b"excerpt differs\nscanner=%r\nGo=%r\n" %
                           (expected, answer), b""))
        else:
            equal(result, (0, b"excerpt equal (%d bytes)\n" % len(expected), b""))
    elif name in ("missing", "multiple", "go-only"):
        content, count, found = {"missing": (b"## Context\n", 0, 0),
                                 "multiple": (b"## Decision\n" * 2, 2, 1),
                                 "go-only": (PLURAL, 0, 1)}[name]
        path.write_bytes(content)
        source = fixture_reader(content, content if found else b"")
        equal(compare(), (1, b"missing or ambiguous excerpt: scanner=%d Go=%d\n" % (count, found), b""))
    elif name in ("bridge-read", "bridge-write"):
        run = F["run"]
        missing = name == "bridge-read"
        if missing:
            # An ignored read error would hand nil to a permissive reader.
            source = fixture_reader(b"", FINAL[178:653])

        def break_io(argv, **kwargs):
            if missing:
                (kwargs["cwd"] / "record").unlink()
            else:
                (kwargs["cwd"] / "excerpt").mkdir()
            return run(argv, **kwargs)

        with mock.patch.dict(F, run=break_io):
            code, out, err = compare()
        equal((code, out), (2, b""))
        CHECK.assertIn(b"DecisionExcerpt FAILED: go test exited 1:", err)
        CHECK.assertIn(b"open record:" if missing else b"open excerpt:", err)
    elif name == "timeout":
        go = root / "go"
        go.write_bytes(b"#!/bin/sh\nexec /bin/sleep 20\n")
        go.chmod(0o755)
        run = F["run"]

        def short(argv, **kwargs):
            equal(kwargs["timeout"], 90)
            return run(argv, **dict(kwargs, timeout=0.1))

        with mock.patch.dict(F, run=short), mock.patch.dict(os.environ, PATH=str(root)):
            equal(compare(), (2, b"", b"DecisionExcerpt FAILED: go test timed out\n"))
    elif name == "missing-record":
        path.unlink()
        code, out, err = compare()
        equal((code, out), (2, b""))
        CHECK.assertIn(b"DecisionExcerpt FAILED: ", err)
        CHECK.assertIn(os.fsencode(path), err)
    elif name == "invalid-utf8":
        path.write_bytes(b"\xff")
        code, out, err = compare()
        equal((code, out), (2, b""))
        CHECK.assertIn(b"DecisionExcerpt FAILED: 'utf-8'", err)
    else:
        go = root / "go"
        if name != "tool-missing":
            # Even a complete, matching result cannot rescue failed go test.
            responses = {"tool-error": b"/bin/cp \"$0.result\" excerpt\necho decoy\necho broken >&2\nexit 7\n",
                         "tool-stdout": b"echo " + b"x" * 501 + b"\nexit 8\n",
                         "missing-result": b"exit 0\n", "empty-result": b": > excerpt\n"}
            (root / "go.result").write_bytes(FINAL[178:653])
            go.write_bytes(b"#!/bin/sh\n" + responses[name])
            go.chmod(0o755)
        with mock.patch.dict(os.environ, PATH=str(root)):
            code, out, err = compare()
        if name == "empty-result":
            equal((code, out, err), (1, b"missing or ambiguous excerpt: scanner=1 Go=0\n", b""))
            return
        if name == "tool-stdout":
            equal((code, out, err), (2, b"", b"DecisionExcerpt FAILED: go test exited 8: b'" +
                                     b"x" * 500 + b"'\n"))
            return
        equal((code, out), (2, b""))
        CHECK.assertTrue(err.startswith(b"DecisionExcerpt FAILED: "), err)
        CHECK.assertIn({"tool-error": b"go test exited 7: b'broken\\n'", "tool-missing": b"'go'",
                        "missing-result": b"/excerpt'"}[name], err)


def main():
    recipes = ("ids", "layout", "independence", "bytes", "unknown-case", "nonempty-dir",
               "fixture-io", "fixture-git", *CASES)
    excerpts = (*EXTRAS, "missing", "multiple", "go-only", "tool-error", "tool-missing",
                "tool-stdout", "missing-result", "empty-result", "missing-record", "invalid-utf8",
                "bridge-read", "bridge-write", "timeout", "isolation")
    tests = {"S.recipes/" + k: recipe_control for k in recipes}
    tests.update({"S.excerpt/" + k: check_excerpt for k in excerpts})
    parser = argparse.ArgumentParser(description=__doc__)
    group = parser.add_mutually_exclusive_group()
    cli_cases = ("accepted-links", "wrong-reciprocal", "source-no-acceptance", "excerpt")
    group.add_argument("case", nargs="?", choices=["S.recipes", "S.excerpt", *tests, "S.cli",
                                                   *("S.cli/" + name for name in cli_cases)])
    group.add_argument("--fixture", nargs=2, metavar=("CASE", "DIR"))
    group.add_argument("--compare-excerpt", metavar="RECORD")
    args = parser.parse_args()
    if args.compare_excerpt is not None:
        status, out, err = compare_excerpt(args.compare_excerpt)
        sys.stdout.buffer.write(out)
        sys.stderr.buffer.write(err)
        return status
    if args.fixture:
        try:
            s = materialize(*args.fixture)
        except (ValueError, OSError, subprocess.SubprocessError) as exc:
            parser.error(str(exc))
        print(s.case, json.dumps(s.expectation, sort_keys=True) if s.expectation else "ADR-001 ADR-002",
              s.change, s.fixture.records)
        return 0
    for key, check in tests.items():
        category, name = key.split("/")
        if args.case in (None, key, category):
            with tempfile.TemporaryDirectory() as root:
                check(name, Path(root).resolve())
            print("PASS:", key)
    if args.case in (None, "S.cli") or args.case.startswith("S.cli/"):
        cli = runpy.run_path(str(HERE / "test-adr-scenarios"))
        equal(cli["CASES"], cli_cases)
        cli["check_cli"](cli_cases if args.case in (None, "S.cli") else [args.case.split("/")[1]])
    return 0


if __name__ == "__main__":
    sys.exit(main())
