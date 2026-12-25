import unittest

from review_source_report import report


class SourceReportTest(unittest.TestCase):
    def setUp(self):
        self.review = [
            dict(case_id="a", candidates=[
                dict(candidate_id="c1", type="task", entity_id="t1"),
                dict(candidate_id="c2", type="task", entity_id="t2"),
                dict(candidate_id="d1", type="discussion", entity_id="x1"),
                dict(candidate_id="d2", type="discussion", entity_id="x2"),
            ]),
            dict(case_id="b", candidates=[
                dict(candidate_id="c1", type="task", entity_id="t3"),
                dict(candidate_id="c2", type="task", entity_id="t4"),
                dict(candidate_id="d1", type="discussion", entity_id="x3"),
                dict(candidate_id="d2", type="discussion", entity_id="x4"),
            ]),
        ]
        self.labels = [
            dict(case_id="a", need="requested", relevant_candidates=["c1", "d1"],
                 missing_evidence=False),
            dict(case_id="b", need="check", relevant_candidates=["d2"],
                 missing_evidence=True, missing_source="current_diff"),
        ]
        self.key = [
            dict(case_id="a", weak_targets=["t1"], candidate_entity_ids=["t1", "t2", "x1", "x2"]),
            dict(case_id="b", weak_targets=["t4"], candidate_entity_ids=["t3", "t4", "x3", "x4"]),
        ]

    def test_source_precision_and_discussion_coverage(self):
        got = report(self.review, self.labels, self.key, budget=2)
        self.assertEqual(got["source_summary"]["task"],
                         {"shown": 4, "relevant": 1, "precision": 0.25, "cases": 1})
        self.assertEqual(got["source_summary"]["discussion"],
                         {"shown": 4, "relevant": 2, "precision": 0.5, "cases": 2})
        self.assertEqual(got["discussion_coverage"], 2)
        self.assertEqual(got["missing_evidence"], 1)
        self.assertEqual(got["missing_cases"][0]["missing_source"], "current_diff")

    def test_budget_rows_compare_allocations(self):
        got = report(self.review, self.labels, self.key, budget=2)
        rows = {r["c"]: r for r in got["budget_rows"]}
        self.assertEqual(rows[0]["d"], 2)
        self.assertEqual(rows[0]["covered"], 2)
        self.assertEqual(rows[1]["d"], 1)
        self.assertEqual(rows[1]["covered"], 1)
        self.assertEqual(rows[2]["d"], 0)
        self.assertEqual(rows[2]["covered"], 1)

    def test_rejects_unknown_relevant_candidate(self):
        bad = [dict(self.labels[0], relevant_candidates=["c9"])]
        with self.assertRaises(ValueError):
            report(self.review, bad)

    def test_budget_coverage_uses_answer_level_evidence(self):
        labels = [
            dict(case_id="a", need="requested",
                 answers_need=["d1"], background=["c1"],
                 relevant_candidates=["c1", "d1"], missing_evidence=False),
            dict(case_id="b", need="check",
                 answers_need=[], background=["c1"],
                 relevant_candidates=["c1"], missing_evidence=True),
        ]
        got = report(self.review, labels, budget=2)
        rows = {r["c"]: r for r in got["budget_rows"]}
        self.assertEqual(rows[0]["answer_covered"], 1)
        self.assertEqual(rows[0]["covered"], 1)
        self.assertEqual(rows[0]["background"], 0)
        self.assertEqual(rows[1]["background"], 2)
        self.assertEqual(got["missing_evidence"], 1)
        self.assertEqual(got["discussion_answer_coverage"], 1)
        self.assertEqual(
            got["answer_source_summary"]["discussion"]["answer_precision"], 0.25
        )


if __name__ == "__main__":
    unittest.main()
