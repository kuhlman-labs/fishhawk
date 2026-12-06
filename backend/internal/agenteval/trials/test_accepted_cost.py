import unittest

from accepted_cost import report


def entry(run, seq, category, **payload):
    return dict(run_id=run, sequence=seq, ts="2026-11-02T00:00:00Z",
                category=category, actor_kind="user", actor_subject="github:test", payload=payload)


def cost(run, seq, usd):
    return entry(run, seq, "cost_recorded", usd=usd, known_usage=True, known_model=True)


class CostTest(unittest.TestCase):
    def setUp(self):
        self.cohort = {"from": "2026-11-01T00:00:00Z", "until": "2026-12-01T00:00:00Z",
                       "captain_subjects": ["github:test"], "changes": {
                           "first": {"runs": ["a"], "outcome_run": "a"},
                           "fixed": {"runs": ["b", "c"], "outcome_run": "c"},
                           "failed": {"runs": ["d"], "outcome_run": "d"}}}
        self.runs = {}
        for name, amount, verdict in [("a", 2, "passed"), ("b", 10, "failed"),
                                      ("c", 4, "passed"), ("d", 8, "undecidable")]:
            self.runs[name] = {"audit_entries": [cost(name, 1, amount),
                entry(name, 2, "acceptance_outcome_recorded", verdict=verdict,
                      criteria_passed=int(verdict == "passed"))]}
        self.export = {"schema": "v1", "runs": self.runs}

    def test_cost_includes_failures_and_fixups(self):
        events = self.runs["b"]["audit_entries"]
        events.extend([events[0], entry("b", 3, "stage_fixup_triggered")])
        data = report(self.export, self.cohort)
        self.assertEqual((data["accepted"], data["cost_per_accepted_usd"],
                          data["captain_interventions"]), (2, "12", 1))
        self.assertEqual(data["changes"]["fixed"]["fixups"], 1)

    def test_missing_and_unpriced(self):
        self.runs["d"]["audit_entries"].clear()
        self.runs["a"]["audit_entries"][0]["payload"]["known_model"] = False
        data = report(self.export, self.cohort)
        self.assertIsNone(data["cost_per_accepted_usd"])
        self.assertEqual(data["changes"]["failed"]["unknown_cost_records"], ["d/missing-ledger"])
        self.assertEqual(data["changes"]["first"]["unknown_cost_records"], ["a/1"])

    def test_zero_accepted_and_reused_run(self):
        self.cohort["changes"] = {"x": {"runs": ["d"], "outcome_run": "d"}}
        self.assertIsNone(report(self.export, self.cohort)["cost_per_accepted_usd"])
        self.cohort["changes"]["y"] = self.cohort["changes"]["x"]
        with self.assertRaisesRegex(ValueError, "twice"):
            report(self.export, self.cohort)

    def test_later_fixup_invalidates_a_prior_pass_and_a_skipped_stage_is_distinct(self):
        self.runs["a"]["audit_entries"].append(entry("a", 3, "fixup_pushed"))
        self.runs["c"]["audit_entries"].append(entry("c", 3, "acceptance_skipped_out_of_scope"))
        result = report(self.export, self.cohort)
        self.assertEqual(result["changes"]["first"]["acceptance"], "unobserved")
        self.assertEqual(result["changes"]["fixed"]["acceptance"], "skipped_out_of_scope")
        self.assertEqual(result["accepted"], 0)

    def test_review_cost_cannot_fill_an_unpriced_stage_trace(self):
        trace = entry("b", 4, "trace_uploaded", variant="raw")
        trace["stage_id"] = "implementation"
        reviewer = cost("b", 5, 2)
        reviewer["stage_id"] = "implementation"
        reviewer["payload"]["source"] = "implement_review"
        self.runs["b"]["audit_entries"].extend([trace, reviewer])
        result = report(self.export, self.cohort)
        self.assertEqual(result["changes"]["fixed"]["unknown_cost_records"],
                         ["b/implementation/missing-ledger"])
        self.assertIsNone(result["cost_per_accepted_usd"])
