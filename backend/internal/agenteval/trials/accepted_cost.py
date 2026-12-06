"""Report model cost and captain decisions from a Fishhawk v1 audit export."""

import argparse
from datetime import datetime
from decimal import Decimal
import json
from pathlib import Path


def timestamp(value):
    result = datetime.fromisoformat(value.replace("Z", "+00:00"))
    if result.utcoffset() is None:
        raise ValueError("timestamps require a UTC offset")
    return result


# Count explicit human decisions. Routine status reads and machine transitions
# have no place in this measure. The manifest identifies the captain(s).
DECISIONS = {
    "approval_submitted", "concern_waived", "concern_deferred",
    "stage_fixup_triggered", "scope_amendment_decided", "pr_merged",
}


def report(export, cohort):
    if export["schema"] != "v1":
        raise ValueError("expected Fishhawk audit export v1")
    start, end = map(timestamp, (cohort["from"], cohort["until"]))
    if start >= end or not cohort["changes"]:
        raise ValueError("expected a nonempty cohort and increasing observation window")
    captains = set(cohort["captain_subjects"])
    if not captains:
        raise ValueError("identify at least one captain subject")
    seen = set()
    changes = {}
    for name, spec in cohort["changes"].items():
        runs = spec["runs"]
        final = spec["outcome_run"]
        if final not in runs:
            raise ValueError(f"{name}: outcome_run must be attributed to this change")
        usd = Decimal(0)
        unknown = []
        decisions = fixups = 0
        verdict = "unobserved"
        for run in runs:
            if run in seen:
                raise ValueError(f"run attributed twice: {run}")
            seen.add(run)
            entries = export["runs"][run]["audit_entries"]
            seen_entries = {}
            has_cost = False
            traced_stages = set()
            priced_stages = set()
            for entry in sorted(entries, key=lambda row: row["sequence"]):
                if entry["run_id"] != run:
                    raise ValueError(f"export chain mismatch for {run}")
                seq = entry["sequence"]
                if seq in seen_entries:
                    if seen_entries[seq] != entry:
                        raise ValueError(f"conflicting sequence {seq} for {run}")
                    continue
                seen_entries[seq] = entry
                if not start <= timestamp(entry["ts"]) < end:
                    continue
                category = entry["category"]
                payload = entry["payload"]
                if category == "trace_uploaded" and payload.get("variant") == "raw" and entry.get("stage_id"):
                    traced_stages.add(entry["stage_id"])
                if category == "cost_recorded":
                    has_cost = True
                    if payload.get("source") in (None, "", "agent"):
                        priced_stages.add(entry.get("stage_id"))
                    if (payload.get("known_model") is not True
                            or payload.get("known_usage") is not True
                            or payload.get("usd") is None):
                        unknown.append(f"{run}/{seq}")
                    else:
                        amount = Decimal(str(payload["usd"]))
                        if not amount.is_finite() or amount < 0:
                            raise ValueError(f"invalid cost at {run}/{seq}")
                        usd += amount
                if category == "stage_fixup_triggered":
                    fixups += 1
                if (category in DECISIONS and entry["actor_kind"] == "user"
                        and entry["actor_subject"] in captains):
                    decisions += 1
                if run == final and category in ("fixup_pushed", "pull_request_opened"):
                    verdict = "unobserved"
                if run == final and category == "acceptance_skipped_out_of_scope":
                    verdict = "skipped_out_of_scope"
                if run == final and category == "acceptance_outcome_recorded":
                    verdict = payload["verdict"]
                    if verdict == "passed" and not payload.get("criteria_passed", 0):
                        verdict = "not_validated"
            unknown.extend(f"{run}/{stage}/missing-ledger" for stage in sorted(traced_stages - priced_stages))
            if not has_cost:
                unknown.append(f"{run}/missing-ledger")
        changes[name] = dict(known_usd=str(usd), unknown_cost_records=unknown,
                             acceptance=verdict, captain_interventions=decisions,
                             fixups=fixups)
    accepted = sum(row["acceptance"] == "passed" for row in changes.values())
    spend = sum(Decimal(row["known_usd"]) for row in changes.values())
    complete = all(not row["unknown_cost_records"] for row in changes.values())
    return dict(changes=changes, accepted=accepted, acceptance_rate=accepted / len(changes),
                known_usd=str(spend), cost_per_accepted_usd=str(spend / accepted)
                if accepted and complete else None,
                captain_interventions=sum(r["captain_interventions"] for r in changes.values()))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("export", type=Path)
    parser.add_argument("cohort", type=Path)
    args = parser.parse_args()
    print(json.dumps(report(json.loads(args.export.read_text(), parse_float=Decimal),
                            json.loads(args.cohort.read_text())), indent=2, sort_keys=True))
