"""Unblind matched results only after the reviewer has recorded each verdict."""

import argparse
from decimal import Decimal
import json
from pathlib import Path


def score(receipts, reviews):
    paired = {}
    labels = set()
    for r in receipts:
        label, issue, arm = r["label"], str(r["issue"]), r["arm"]
        if label in labels or arm in paired.get(issue, {}) or arm not in ("short", "current"):
            raise ValueError("duplicate candidate or invalid arm")
        labels.add(label)
        review = reviews[label]
        if review["verdict"] not in ("accepted", "failed", "undecidable") or not review["reason"].strip():
            raise ValueError(f"invalid blind verdict for {label}")
        interventions = review["captain_interventions"]
        if type(interventions) is not int or interventions < 0:
            raise ValueError("captain_interventions must be a nonnegative integer")
        if review["verdict"] == "accepted" and (r["outside_scope"] or r["adapter_status"] != "success"):
            raise ValueError(f"acceptance conflicts with scope or adapter status for {label}")
        model = tuple(r["models_observed"])
        if r["usd"] is not None:
            amount = Decimal(str(r["usd"]))
            if not amount.is_finite() or amount < 0:
                raise ValueError(f"invalid spend for {label}")
        paired.setdefault(issue, {})[arm] = dict(usd=r["usd"], seconds=r["seconds"],
            acceptance=review["verdict"], interventions=interventions, scope=r["outside_scope"],
            model=model, reason=review["reason"], base=r["base"])
    if not paired or set(reviews) != labels:
        raise ValueError("receipts must exactly cover the blind review set")
    totals = {}
    for pair in paired.values():
        if set(pair) != {"current", "short"} or pair["current"]["base"] != pair["short"]["base"]:
            raise ValueError("incomplete or unmatched pair")
        if pair["current"]["model"] != pair["short"]["model"]:
            raise ValueError("adapter model mismatch within pair")
    for arm in ("current", "short"):
        rows = [p[arm] for p in paired.values()]
        costs = [Decimal(str(r["usd"])) for r in rows if r["usd"] is not None]
        accepted = sum(r["acceptance"] == "accepted" for r in rows)
        totals[arm] = dict(attempts=len(rows), accepted=accepted, known_usd=str(sum(costs)),
            unknown_costs=len(rows)-len(costs), interventions=sum(r["interventions"] for r in rows),
            cost_per_accepted_usd=str(sum(costs)/accepted) if accepted and len(costs)==len(rows) else None)
    deltas = [Decimal(str(p["short"]["usd"]))-Decimal(str(p["current"]["usd"]))
              for p in paired.values() if all(r["usd"] is not None for r in p.values())]
    return dict(pairs=paired, totals=totals, paired_usd_range=[str(min(deltas)), str(max(deltas))] if deltas else None)


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("receipts", type=Path)
    p.add_argument("reviews", type=Path)
    args = p.parse_args()
    print(json.dumps(score([json.loads(s) for s in args.receipts.read_text().splitlines()],
                           json.loads(args.reviews.read_text())), indent=2))
