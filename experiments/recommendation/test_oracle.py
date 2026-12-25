import sqlite3
import unittest

import oracle_pack as op


class OraclePackTest(unittest.TestCase):
    def setUp(self):
        self.db = sqlite3.connect(":memory:")
        self.db.executescript("""
            CREATE TABLE discussion_log (
                id TEXT, session_id TEXT, role TEXT, source TEXT,
                content TEXT, created_at TEXT, metadata TEXT
            );
            CREATE TABLE decisions (
                id TEXT PRIMARY KEY, date TEXT, title TEXT,
                background TEXT, decision_text TEXT, status TEXT
            );
            CREATE TABLE tasks (id TEXT PRIMARY KEY, title TEXT, created_at TEXT);
        """)
        self.db.execute(
            "INSERT INTO discussion_log VALUES (?,?,?,?,?,?,?)",
            ("m1", "s1", "assistant", "codex-cli",
             "上一轮方案：先检查现有约束。", "2026-01-09T10:00:00", "{}"),
        )
        self.db.execute(
            "INSERT INTO discussion_log VALUES (?,?,?,?,?,?,?)",
            ("m2", "s1", "user", "codex-cli",
             "请审核命名方案，重点检查文件名", "2026-01-10T10:00:00", "{}"),
        )
        self.db.execute(
            "INSERT INTO discussion_log VALUES (?,?,?,?,?,?,?)",
            ("m3", "s1", "assistant", "codex-cli",
             "未来才出现的答案：dedupCandidate 必须只有一个出口。",
             "2026-01-11T10:00:00", "{}"),
        )
        self.db.execute(
            "INSERT INTO decisions VALUES (?,?,?,?,?,?)",
            ("decision-20260101-000000-aaaaaa", "2026-01-01",
             "命名收敛", "", "展示名等于磁盘名，撞名由 dedupCandidate 处理。", "accepted"),
        )
        self.db.execute(
            "INSERT INTO decisions VALUES (?,?,?,?,?,?)",
            ("decision-20260110-000000-bbbbbb", "2026-01-10",
             "未来决策", "", "当天才有的决策。", "accepted"),
        )
        self.spec = {
            "id": "case-1",
            "project": "AIPMC",
            "row": 2,
            "kind": "decision",
            "mode": "oracle",
            "target_ids": ["decision-20260101-000000-aaaaaa"],
            "question_prefix": "请审核命名",
            "work_context": "可见代码符号 dedupCandidate。",
            "evidence": "decision-20260101-000000-aaaaaa（已接受）：展示名等于磁盘名，撞名由 dedupCandidate 处理。",
            "rubric": {"should_reference": ["磁盘名", "dedupCandidate"]},
        }

    def test_builds_frozen_prompts_without_future_turn(self):
        item = op.build_case(self.db, self.spec)
        self.assertTrue(item["baseline_has_evidence"] is False)
        self.assertTrue(item["oracle_has_evidence"] is True)
        self.assertIn("请审核命名方案", item["baseline_prompt"])
        self.assertIn("上一轮方案", item["baseline_prompt"])
        self.assertNotIn("未来才出现", item["baseline_prompt"])
        self.assertNotIn("未来才出现", item["oracle_prompt"])
        self.assertNotIn("decision-20260101-000000-aaaaaa", item["baseline_prompt"])
        self.assertIn(self.spec["evidence"], item["oracle_prompt"])
        self.assertNotIn(self.spec["evidence"], item["baseline_prompt"])

    def test_rejects_target_not_available_before_question(self):
        spec = dict(self.spec, target_ids=["decision-20260110-000000-bbbbbb"],
                    evidence="decision-20260110-000000-bbbbbb：当天才有的决策。")
        with self.assertRaises(ValueError):
            op.build_case(self.db, spec)

    def test_rejects_oversized_evidence(self):
        with self.assertRaises(ValueError):
            op.build_case(self.db, self.spec, max_evidence_bytes=10)

    def test_oracle_evidence_must_cite_target(self):
        self.db.execute(
            "INSERT INTO decisions VALUES (?,?,?,?,?,?)",
            ("decision-20251231-000000-cccccc", "2025-12-31",
             "旧决策", "", "旧内容。", "accepted"),
        )
        spec = dict(self.spec,
                    evidence="decision-20251231-000000-cccccc：旧内容。")
        with self.assertRaises(ValueError):
            op.build_case(self.db, spec)

    def test_distractor_case_can_have_no_target(self):
        spec = dict(self.spec, mode="distractor", target_ids=["decision-20251231-000000-cccccc"])
        with self.assertRaises(ValueError):
            op.build_case(self.db, spec)
        spec = dict(self.spec, mode="distractor", target_ids=[])
        item = op.build_case(self.db, spec)
        self.assertEqual(item["mode"], "distractor")
        self.assertIn(self.spec["evidence"], item["oracle_prompt"])

    def test_question_prefix_mismatch_is_rejected(self):
        with self.assertRaises(ValueError):
            op.build_case(self.db, dict(self.spec, question_prefix="完全不对"))

    def test_max_prev_chars_zero_removes_previous_assistant(self):
        item = op.build_case(self.db, self.spec, max_prev_chars=0)
        self.assertEqual(item["previous_assistant_chars"], 0)
        self.assertNotIn("上一轮方案", item["baseline_prompt"])
        self.assertIn("[上一轮助手回复]\n（无）", item["baseline_prompt"])


if __name__ == "__main__":
    unittest.main()
