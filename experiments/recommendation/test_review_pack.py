import sqlite3
import unittest
from unittest import mock

import review_pack as rp


def make_db():
    db = sqlite3.connect(":memory:")
    db.executescript("""
        CREATE TABLE decisions (
            id TEXT, date TEXT, title TEXT, background TEXT,
            decision_text TEXT, status TEXT
        );
        CREATE TABLE tasks (
            id TEXT, title TEXT, status TEXT, plan_id TEXT, last_note TEXT,
            created_at TEXT, updated_at TEXT
        );
        CREATE TABLE task_notes (task_id TEXT, content TEXT, created_at TEXT, mode TEXT);
    """)
    db.execute("INSERT INTO decisions VALUES (?,?,?,?,?,?)",
               ("decision-20260101-000000-aaaaaa", "2026-01-01", "文件命名收敛",
                "撞名时使用 dedupCandidate", "展示名等于磁盘名", "accepted"))
    db.execute("INSERT INTO decisions VALUES (?,?,?,?,?,?)",
               ("decision-20260110-000000-bbbbbb", "2026-01-10", "未来决策",
                "文件命名", "未来才出现", "accepted"))
    db.execute("INSERT INTO decisions VALUES (?,?,?,?,?,?)",
               ("decision-20251231-000000-pppppp", "2025-12-31", "命名提议",
                "文件命名撞名", "提议中的命名规则", "proposed"))
    db.execute("INSERT INTO tasks VALUES (?,?,?,?,?,?,?)",
               ("task-20251220-000000-cccccc", "补办迁移分组同步", "in_progress", "plan-1", "",
                "2025-12-20T10:00:00", "2026-01-02T10:00:00"))
    db.execute("INSERT INTO task_notes VALUES (?,?,?,?)",
               ("task-20251220-000000-cccccc", "分组按组名补缺", "2026-01-03T10:00:00", "note"))
    return db


class ReviewPackTest(unittest.TestCase):
    def test_top_candidates_filters_future_and_returns_evidence(self):
        db = make_db()
        got = rp.top_candidates(
            db, "请检查文件命名和撞名处理", "上次讨论过 dedupCandidate", "2026-01-05"
        )
        ids = [x["entity_id"] for x in got]
        self.assertIn("decision-20260101-000000-aaaaaa", ids)
        self.assertNotIn("decision-20260110-000000-bbbbbb", ids)
        statuses = {x["entity_id"]: x["status"] for x in got}
        self.assertEqual(statuses.get("decision-20260101-000000-aaaaaa"), "accepted")
        self.assertEqual(statuses.get("decision-20251231-000000-pppppp"), "proposed")
        self.assertTrue(all(x["candidate_id"].startswith("c") for x in got))
        self.assertTrue(all("snippet" in x and len(x["snippet"]) <= 160 for x in got))

    def test_snippet_removes_title_prefix_and_truncates(self):
        got = rp._snippet("标题 " + "内容" * 100, "标题", limit=20)
        self.assertFalse(got.startswith("标题"))
        self.assertLessEqual(len(got), 20)

    def test_merge_cold_specs_dedupes_same_question(self):
        specs = [
            dict(project="P", row=1, group="cold_decision", kinds=["decision"],
                 weak_targets=["decision-1"]),
            dict(project="P", row=1, group="cold_task", kinds=["task"],
                 weak_targets=["task-1"]),
        ]
        got = rp.merge_cold_specs(specs)
        self.assertEqual(len(got), 1)
        self.assertEqual(got[0]["kinds"], ["decision", "task"])
        self.assertEqual(got[0]["weak_targets"], ["decision-1", "task-1"])
        self.assertEqual(got[0]["group"], "cold_mixed")

    def test_public_pack_hides_group_and_targets(self):
        fake = [dict(
            project="AIPMC", row=7, group="cold_decision",
            source="cold_weak_positive", kinds=["decision"],
            weak_targets=["decision-secret"], question="问题",
            previous_assistant="上一轮", candidates=[
                dict(candidate_id="c1", type="decision", entity_id="decision-1",
                     title="标题", date="2026-01-01", snippet="片段")
            ],
        )]
        class FakeDB:
            def close(self):
                pass

        def fake_open(_path):
            return FakeDB()

        with mock.patch.object(rp.ce, "open_ro", fake_open), \
             mock.patch.object(rp, "build_project_cases", return_value=fake):
            public, key = rp.build_all_pack({"AIPMC": "unused"}, "unused", seed="s")
        self.assertEqual(len(public), 1)
        self.assertEqual(len(key), 1)
        self.assertNotIn("group", public[0])
        self.assertNotIn("weak_targets", public[0])
        self.assertEqual(key[0]["group"], "cold_decision")
        self.assertEqual(key[0]["weak_targets"], ["decision-secret"])
        self.assertEqual(public[0]["case_id"], key[0]["case_id"])

    def test_pack_order_is_deterministic_for_same_seed(self):
        fake = [
            dict(project="AIPMC", row=i, group="pending_review",
                 source="pending_unlabeled", kinds=["decision"], weak_targets=[],
                 question=f"q{i}", previous_assistant="", candidates=[])
            for i in range(5)
        ]
        class FakeDB:
            def close(self):
                pass

        def fake_open(_path):
            return FakeDB()

        with mock.patch.object(rp.ce, "open_ro", fake_open), \
             mock.patch.object(rp, "build_project_cases", return_value=fake):
            a, _ = rp.build_all_pack({"AIPMC": "unused"}, "unused", seed="fixed")
            b, _ = rp.build_all_pack({"AIPMC": "unused"}, "unused", seed="fixed")
        self.assertEqual([x["question"] for x in a], [x["question"] for x in b])


if __name__ == "__main__":
    unittest.main()
