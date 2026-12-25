import unittest

import review_score as rs


class ReviewScoreTest(unittest.TestCase):
    def setUp(self):
        self.review = [
            dict(case_id="rv-1", candidates=[
                dict(candidate_id="c1", entity_id="decision-1"),
                dict(candidate_id="c2", entity_id="decision-2"),
            ]),
            dict(case_id="rv-2", candidates=[
                dict(candidate_id="c1", entity_id="task-3"),
            ]),
            dict(case_id="rv-3", candidates=[
                dict(candidate_id="c1", entity_id="task-4"),
                dict(candidate_id="c2", entity_id="task-5"),
                dict(candidate_id="c3", entity_id="task-6"),
            ]),
            dict(case_id="rv-4", candidates=[]),
        ]
        self.key = [
            dict(case_id="rv-1", group="cold_decision",
                 weak_targets=["decision-1"], candidate_entity_ids=["decision-1", "decision-2"]),
            dict(case_id="rv-2", group="pending_review",
                 weak_targets=[], candidate_entity_ids=["task-3"]),
            dict(case_id="rv-3", group="cold_task",
                 weak_targets=["task-7"], candidate_entity_ids=["task-4", "task-5", "task-6"]),
            dict(case_id="rv-4", group="pending_review",
                 weak_targets=[], candidate_entity_ids=[]),
        ]
        self.labels = [
            dict(case_id="rv-1", need="check", relevant_candidates=["c1"],
                 missing_evidence=False, notes=""),
            dict(case_id="rv-2", need="quiet", relevant_candidates=[],
                 missing_evidence=False, notes=""),
            dict(case_id="rv-3", need="check", relevant_candidates=[],
                 missing_evidence=True, notes="relevant evidence not retrieved"),
        ]

    def test_scores_human_labels_and_keeps_weak_label_separate(self):
        got = rs.score(self.review, self.key, self.labels)
        self.assertEqual(got["cases"], 4)
        self.assertEqual(got["labelled"], 3)
        self.assertEqual(got["unlabelled"], 1)
        self.assertEqual(got["need_counts"],
                         {"requested": 0, "check": 2, "quiet": 1, "unsure": 0})
        self.assertEqual(got["actionable"]["n"], 2)
        self.assertEqual(got["actionable"]["cases_with_any_relevant"], 1)
        self.assertEqual(got["actionable"]["precision_at_shown"], 0.2)
        self.assertEqual(got["actionable"]["missing_evidence_rate"], 0.5)
        self.assertEqual(got["quiet"]["false_alert_rate"], 0.0)
        self.assertEqual(got["weak_targets"], {"n": 2, "hit_at_5": 1, "hit_rate": 0.5})
        self.assertEqual(got["by_group"]["cold_decision"]["weak_hit"], 1)
        self.assertEqual(got["by_group"]["cold_task"]["weak_hit"], 0)

    def test_rejects_invalid_need_and_unknown_candidate(self):
        bad = [dict(self.labels[0], need="maybe")]
        with self.assertRaises(ValueError):
            rs.score(self.review, self.key, bad)
        bad = [dict(self.labels[0], relevant_candidates=["c9"])]
        with self.assertRaises(ValueError):
            rs.score(self.review, self.key, bad)

    def test_rejects_duplicate_or_unknown_case_ids(self):
        duplicate = self.labels + [self.labels[0]]
        with self.assertRaises(ValueError):
            rs.score(self.review, self.key, duplicate)
        unknown = [dict(self.labels[0], case_id="rv-9")]
        with self.assertRaises(ValueError):
            rs.score(self.review, self.key, unknown)

    def test_rejects_mismatched_review_and_key(self):
        with self.assertRaises(ValueError):
            rs.score(self.review, self.key[:-1], self.labels)

    def test_answer_and_background_are_separate_from_missing_evidence(self):
        labels = [
            dict(case_id="rv-1", need="check",
                 answers_need=[], background=["c1"],
                 relevant_candidates=["c1"], missing_evidence=True),
            dict(case_id="rv-2", need="quiet",
                 answers_need=[], background=[],
                 relevant_candidates=[], missing_evidence=False),
        ]
        got = rs.score(self.review, self.key, labels)
        self.assertTrue(got["actionable"]["cases_with_any_relevant"])
        self.assertEqual(got["actionable"]["cases_with_answer"], 0)
        self.assertEqual(got["actionable"]["missing_evidence_cases"], 1)
        self.assertEqual(got["actionable"]["answer_coverage_rate"], 0.0)
        self.assertEqual(got["actionable"]["background_total"], 1)

    def test_inconsistent_answer_label_is_rejected(self):
        bad = [dict(self.labels[0], answers_need=[], background=["c1"],
                    relevant_candidates=["c1"], missing_evidence=False)]
        with self.assertRaises(ValueError):
            rs.score(self.review, self.key, bad)


if __name__ == "__main__":
    unittest.main()
