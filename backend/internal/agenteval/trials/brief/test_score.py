import unittest

from score import score


class ScoreTest(unittest.TestCase):
    def setUp(self):
        self.receipts = [dict(label=a, issue=1, arm=a, usd=usd, seconds=2, base="base",
                              models_observed=["pinned"], outside_scope=[], adapter_status="success")
                         for a, usd in [("current", 2), ("short", 1)]]
        self.reviews = {r["label"]: dict(verdict="accepted", reason="verified", captain_interventions=0)
                        for r in self.receipts}

    def test_matched(self):
        result = score(self.receipts, self.reviews)
        self.assertEqual(result["totals"]["short"]["cost_per_accepted_usd"], "1")
        self.assertEqual(result["paired_usd_range"], ["-1", "-1"])

    def test_missing_spend_and_no_accept(self):
        self.receipts[0]["usd"] = None
        self.reviews["short"]["verdict"] = "undecidable"
        result = score(self.receipts, self.reviews)
        self.assertIsNone(result["totals"]["current"]["cost_per_accepted_usd"])
        self.assertIsNone(result["totals"]["short"]["cost_per_accepted_usd"])

    def test_invalid_comparison(self):
        self.receipts[1]["base"] = "different"
        with self.assertRaisesRegex(ValueError, "unmatched"):
            score(self.receipts, self.reviews)
        self.receipts[1]["outside_scope"] = ["other.go"]
        with self.assertRaisesRegex(ValueError, "scope"):
            score(self.receipts, self.reviews)
