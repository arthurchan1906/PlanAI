import importlib.util
import sqlite3
import unittest
from pathlib import Path


SPEC = importlib.util.spec_from_file_location(
    "watch_claude_review", Path(__file__).with_name("watch_claude_review.py")
)
watch = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(watch)


class WatchClaudeReviewTest(unittest.TestCase):
    def test_review_like_requires_prompt_intent_or_strong_markers(self):
        self.assertTrue(watch.is_review_like(
            "assistant", "已修复并运行测试。",
            "查看codex的工作 深入研究后 给出你的意见看法 challenge等",
        ))
        self.assertFalse(watch.is_review_like(
            "assistant", "已修复并运行测试，数据已更新。",
            "修复一下这个 bug 然后继续做研究",
        ))
        self.assertTrue(watch.is_review_like(
            "assistant", "审核报告：发现两处风险，实测结论与自报一致。",
            "继续推进",
        ))
        self.assertFalse(watch.is_review_like(
            "assistant", "已修改并验证通过。",
            "分析一下这段代码",
        ))
        self.assertTrue(watch.is_review_like(
            "assistant", "已修改并验证通过。",
            "审核一下这段代码改动",
        ))
        self.assertFalse(watch.is_review_like("tool", "审核报告 challenge", ""))

    def test_fetch_new_uses_preceding_user_prompt(self):
        db = sqlite3.connect(":memory:")
        db.execute("""
            CREATE TABLE discussion_log (
                id TEXT PRIMARY KEY, session_id TEXT, source TEXT, role TEXT,
                content TEXT, created_at TEXT
            )
        """)
        db.executemany(
            "INSERT INTO discussion_log VALUES (?,?,?,?,?,?)",
            [
                ("d1", "s1", "claude-code", "user",
                 "查看codex的工作 给出你的意见", "2026-12-25T15:00:00"),
                ("d2", "s1", "claude-code", "assistant",
                 "已核对完成。", "2026-12-25T15:01:00"),
                ("d3", "s1", "claude-code", "user",
                 "修复一下这个 bug", "2026-12-25T15:02:00"),
                ("d4", "s1", "claude-code", "assistant",
                 "修复完成，测试通过。", "2026-12-25T15:03:00"),
            ],
        )
        rows, max_rowid = watch.fetch_new(db, 0)
        self.assertEqual(max_rowid, 4)
        by_id = {r["id"]: r for r in rows}
        self.assertTrue(by_id["d2"]["review_like"])
        self.assertFalse(by_id["d4"]["review_like"])
        self.assertIn("查看codex", by_id["d2"]["user_prompt"])


if __name__ == "__main__":
    unittest.main()
