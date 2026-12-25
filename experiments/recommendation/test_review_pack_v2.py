import sqlite3
import unittest

import review_pack_v2 as v2


class ReviewPackV2Test(unittest.TestCase):
    def setUp(self):
        self.db = sqlite3.connect(":memory:")
        self.db.executescript("""
            CREATE TABLE decisions (
                id TEXT, date TEXT, title TEXT, background TEXT,
                decision_text TEXT, status TEXT
            );
            CREATE TABLE tasks (
                id TEXT, title TEXT, status TEXT, plan_id TEXT, last_note TEXT,
                created_at TEXT, updated_at TEXT
            );
            CREATE TABLE task_notes (task_id TEXT, content TEXT, created_at TEXT, mode TEXT);
            CREATE TABLE bugs (
                id TEXT, title TEXT, description TEXT, error TEXT,
                root_cause TEXT, fix TEXT, tags TEXT, status TEXT, created_at TEXT
            );
            CREATE TABLE commits (
                id TEXT, title TEXT, summary TEXT, evidence_summary TEXT,
                review_notes TEXT, files_json TEXT, status TEXT, created_at TEXT
            );
            CREATE TABLE session_summaries (
                session_id TEXT, source TEXT, summary TEXT, intent TEXT, created_at TEXT
            );
            CREATE TABLE discussion_log (
                id TEXT, session_id TEXT, source TEXT, role TEXT,
                content TEXT, created_at TEXT, metadata TEXT
            );
        """)
        self.db.execute(
            "INSERT INTO bugs VALUES (?,?,?,?,?,?,?,?,?)",
            ("bug-20260101-000000-aaaaaa", "二维码扫码失败", "Base64 后数据过大",
             "扫码失败", "体积", "压缩", "qr", "open", "2026-01-01T10:00:00"),
        )
        self.db.execute(
            "INSERT INTO bugs VALUES (?,?,?,?,?,?,?,?,?)",
            ("bug-20260110-000000-bbbbbb", "未来 bug", "未来", "", "", "", "", "open",
             "2026-01-10T10:00:00"),
        )
        self.db.execute(
            "INSERT INTO commits VALUES (?,?,?,?,?,?,?,?)",
            ("commit-20260102-000000-cccccc", "修复二维码扫码失败", "压缩策略",
             "", "", "[\"QR.swift\"]", "committed", "2026-01-02T10:00:00"),
        )
        self.db.execute(
            "INSERT INTO session_summaries VALUES (?,?,?,?,?)",
            ("s1", "claude-code",
             '{"corrections":["二维码扫码失败应使用压缩策略"],"entities":["bug-aaa"]}',
             "review", "2026-01-03T10:00:00"),
        )
        self.db.execute(
            "INSERT INTO session_summaries VALUES (?,?,?,?,?)",
            ("s2", "codex-cli", "未来 session", "review", "2026-01-10T10:00:00"),
        )
        self.db.execute(
            "INSERT INTO discussion_log VALUES (?,?,?,?,?,?,?)",
            ("disc-past", "s1", "claude-code", "assistant",
             "审核结论：二维码扫码失败应使用压缩策略", "2026-01-02T11:00:00", "{}"),
        )
        self.db.execute(
            "INSERT INTO discussion_log VALUES (?,?,?,?,?,?,?)",
            ("disc-tool", "s1", "claude-code", "assistant",
             "🔧 Bash 输出", "2026-01-03T11:00:00",
             '{"tool_name":"Bash"}'),
        )
        self.db.execute(
            "INSERT INTO discussion_log VALUES (?,?,?,?,?,?,?)",
            ("disc-future", "s1", "claude-code", "assistant",
             "未来审核结论 二维码 压缩", "2026-01-10T11:00:00", "{}"),
        )
        self.db.execute(
            "INSERT INTO discussion_log VALUES (?,?,?,?,?,?,?)",
            ("disc-same-before", "s2", "claude-code", "assistant",
             "同日提问前的二维码扫码失败压缩策略审核结论", "2026-01-05T09:59:59", "{}"),
        )
        self.db.execute(
            "INSERT INTO discussion_log VALUES (?,?,?,?,?,?,?)",
            ("disc-same-exact", "s2", "claude-code", "assistant",
             "恰好同一秒的二维码扫码失败压缩策略讨论不纳入", "2026-01-05T10:00:00", "{}"),
        )
        self.db.execute(
            "INSERT INTO discussion_log VALUES (?,?,?,?,?,?,?)",
            ("disc-same-after", "s2", "claude-code", "assistant",
             "同日提问后的二维码扫码失败压缩策略未来讨论", "2026-01-05T10:00:01", "{}"),
        )

    def test_flatten_summary(self):
        got = v2._flatten_summary('{"a":["x","y"],"b":{"c":"z"}}')
        self.assertEqual(got, "x y z")

    def test_extra_docs_are_time_frozen_and_typed(self):
        docs, titles, dates, statuses = v2.load_extra_docs(self.db, "2026-01-05")
        self.assertIn("bug-20260101-000000-aaaaaa", docs)
        self.assertIn("commit-20260102-000000-cccccc", docs)
        self.assertIn("session-s1", docs)
        self.assertNotIn("bug-20260110-000000-bbbbbb", docs)
        self.assertNotIn("session-s2", docs)
        self.assertEqual(statuses["bug-20260101-000000-aaaaaa"], "open")
        self.assertIn("二维码扫码失败", titles["bug-20260101-000000-aaaaaa"])

    def test_top_candidates_v2_can_rank_new_sources(self):
        got = v2.top_candidates_v2(
            self.db, "二维码扫码失败怎么处理", "之前讨论过压缩策略", "2026-01-05"
        )
        types = {x["type"] for x in got}
        self.assertTrue(types & {"bug", "commit", "session_summary"})
        self.assertNotIn("bug-20260110-000000-bbbbbb", [x["entity_id"] for x in got])

    def test_discussion_index_is_time_frozen_and_skips_tools(self):
        idx = v2.DiscussionIndex(self.db)
        got = idx.top("2026-01-05", "二维码扫码失败压缩策略", "")
        self.assertEqual(len(got), 1)
        self.assertEqual(got[0]["type"], "discussion")
        self.assertEqual(got[0]["entity_id"], "disc-past")
        self.assertEqual(got[0]["candidate_id"], "d1")

    def test_discussion_index_uses_exact_question_timestamp(self):
        idx = v2.DiscussionIndex(self.db)
        got = idx.top(
            "2026-01-05", "二维码扫码失败压缩策略", "",
            limit=5, before_ts="2026-01-05T10:00:00",
        )
        ids = [x["entity_id"] for x in got]
        self.assertIn("disc-same-before", ids)
        self.assertIn("disc-past", ids)
        self.assertNotIn("disc-same-exact", ids)
        self.assertNotIn("disc-same-after", ids)

    def test_preferred_sources_understands_review_vs_opinion(self):
        self.assertEqual(v2.preferred_sources("查看Claude的回应"), ("claude-code",))
        self.assertEqual(v2.preferred_sources("全面审核刚刚codex的代码修改"),
                         ("codex-cli",))
        self.assertEqual(v2.preferred_sources("查看审核Codex最近的修改"),
                         ("codex-cli",))
        self.assertEqual(v2.preferred_sources("查看codex最新意见"), ("codex-cli",))
        self.assertEqual(v2.preferred_sources("了解最新的项目进度"), ())

    def test_recent_source_channel_is_time_and_source_filtered(self):
        idx = v2.DiscussionIndex(self.db)
        got = idx.recent("2026-01-05", sources=("claude-code",), limit=2)
        self.assertEqual([x["candidate_id"] for x in got], ["r1"])
        self.assertEqual(got[0]["entity_id"], "disc-past")
        self.assertEqual(got[0]["type"], "discussion_recent")
        self.assertEqual(idx.recent("2026-01-05", sources=("codex-cli",)), [])
        self.assertEqual(idx.recent("2026-01-05", sources=("claude-code",),
                                    exclude={"disc-past"}), [])

    def test_recent_source_uses_exact_question_timestamp(self):
        idx = v2.DiscussionIndex(self.db)
        got = idx.recent(
            "2026-01-05", sources=("claude-code",), limit=5,
            before_ts="2026-01-05T10:00:00",
        )
        self.assertEqual(
            [x["entity_id"] for x in got],
            ["disc-same-before", "disc-past"],
        )
        self.assertNotIn("disc-same-exact", [x["entity_id"] for x in got])
        self.assertNotIn("disc-same-after", [x["entity_id"] for x in got])

    def test_select_missing_cases_filters_project_need_and_flag(self):
        review = {
            "a": {"project": "AIPMC"},
            "b": {"project": "EncryptDrive"},
            "c": {"project": "AIPMC"},
            "d": {"project": "AIPMC"},
        }
        labels = {
            "a": {"need": "check", "missing_evidence": True},
            "b": {"need": "check", "missing_evidence": True},
            "c": {"need": "quiet", "missing_evidence": True},
            "d": {"need": "requested", "missing_evidence": False},
        }
        self.assertEqual(v2.select_missing_cases(review, {}, labels, "AIPMC"), ["a"])

    def test_trim_candidates_respects_budget(self):
        cands = [
            {"candidate_id": "c1"}, {"candidate_id": "c2"},
            {"candidate_id": "c3"}, {"candidate_id": "c4"},
            {"candidate_id": "d1"}, {"candidate_id": "d2"},
            {"candidate_id": "d3"},
        ]
        got = v2.trim_candidates(cands, top_c=3, top_d=2)
        self.assertEqual([x["candidate_id"] for x in got],
                         ["c1", "c2", "c3", "d1", "d2"])

    def test_live_state_snapshot_is_time_safe(self):
        db = sqlite3.connect(":memory:")
        db.executescript("""
            CREATE TABLE tasks (
                id TEXT, title TEXT, status TEXT, priority TEXT,
                created_at TEXT, updated_at TEXT
            );
            CREATE TABLE bugs (
                id TEXT, title TEXT, status TEXT, severity TEXT,
                created_at TEXT, updated_at TEXT
            );
            CREATE TABLE commits (
                id TEXT, title TEXT, created_at TEXT, updated_at TEXT
            );
        """)
        db.executemany("INSERT INTO tasks VALUES (?,?,?,?,?,?)", [
            ("task-old", "旧待办", "todo", "P1", "2026-01-01T09:00:00", "2026-01-02T09:00:00"),
            ("task-late", "后来改过", "todo", "P0", "2026-01-01T09:00:00", "2026-01-05T10:00:01"),
            ("task-dateonly", "同日日期口径", "todo", "P0", "2026-01-05", "2026-01-05"),
            ("task-done", "已完成", "done", "P0", "2026-01-01T09:00:00", "2026-01-02T09:00:00"),
        ])
        db.executemany("INSERT INTO bugs VALUES (?,?,?,?,?,?)", [
            ("bug-open", "旧未修 bug", "open", "major", "2026-01-02T09:00:00", "2026-01-03T09:00:00"),
            ("bug-late", "后来修掉", "open", "critical", "2026-01-02T09:00:00", "2026-01-05T10:00:01"),
        ])
        db.executemany("INSERT INTO commits VALUES (?,?,?,?)", [
            ("commit-old", "旧提交", "2026-01-04T09:00:00", "2026-01-04T09:00:01"),
            ("commit-late", "后来修改", "2026-01-04T10:00:00", "2026-01-05T10:00:01"),
            ("commit-future", "未来提交", "2026-01-05T10:00:01", "2026-01-05T10:00:01"),
        ])
        got = v2.live_state_candidate(db, "2026-01-05T10:00:00")
        self.assertEqual(got["type"], "live_state")
        self.assertEqual(got["candidate_id"], "l1")
        self.assertIn("task-old", got["snippet"])
        self.assertIn("bug-open", got["snippet"])
        self.assertIn("commit-old", got["snippet"])
        self.assertIn("commit-late", got["snippet"])
        self.assertNotIn("task-late", got["snippet"])
        self.assertNotIn("task-dateonly", got["snippet"])
        self.assertNotIn("bug-late", got["snippet"])
        self.assertNotIn("commit-future", got["snippet"])


if __name__ == "__main__":
    unittest.main()
