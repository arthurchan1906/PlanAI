import sqlite3
import unittest

import task_index_eval as ti


class TaskIndexTest(unittest.TestCase):
    def setUp(self):
        self.tasks = {
            "task-20260101-000000-aaaaaa": dict(
                title="任务标题", plan_id="plan-1", last_note="最后备注 笔记一",
                updated_at="2026-01-10", available="2026-01-01",
            ),
            "task-20260106-000000-bbbbbb": dict(
                title="当天任务", plan_id="", last_note="",
                updated_at="2026-01-06", available="2026-01-06",
            ),
        }
        self.notes = {
            "task-20260101-000000-aaaaaa": [
                ("2026-01-05", "笔记一"),
                ("2026-01-20", "未来笔记"),
            ],
        }

    def test_title_mode_matches_legacy_shape(self):
        docs = ti.task_docs_at(self.tasks, self.notes, "2026-01-06", False)
        self.assertEqual(docs, {"task-20260101-000000-aaaaaa": ("2026-01-01", "任务标题")})

    def test_notes_are_time_frozen(self):
        early = ti.task_docs_at(self.tasks, self.notes, "2026-01-06", True)
        text = early["task-20260101-000000-aaaaaa"][1]
        self.assertIn("任务标题", text)
        self.assertIn("plan-1", text)
        self.assertIn("笔记一", text)
        self.assertNotIn("最后备注", text)  # updated_at is after question day
        self.assertNotIn("未来笔记", text)
        self.assertNotIn("task-20260106-000000-bbbbbb", early)

    def test_last_note_and_dedupe_after_update(self):
        late = ti.task_docs_at(self.tasks, self.notes, "2026-01-11", True)
        text = late["task-20260101-000000-aaaaaa"][1]
        self.assertIn("最后备注", text)
        self.assertNotIn("未来笔记", text)
        self.assertEqual(text.count("笔记一"), 1)  # note is substring of last_note

    def test_load_tasks_filters_system_notes(self):
        db = sqlite3.connect(":memory:")
        db.executescript("""
            CREATE TABLE tasks (id,title,plan_id,last_note,created_at,updated_at);
            CREATE TABLE task_notes (task_id,content,created_at,mode);
        """)
        db.execute("INSERT INTO tasks VALUES (?,?,?,?,?,?)",
                   ("task-20260101-000000-aaaaaa", "标题", "plan-1", "",
                    "2026-01-01T10:00:00", "2026-01-02T10:00:00"))
        db.execute("INSERT INTO task_notes VALUES (?,?,?,?)",
                   ("task-20260101-000000-aaaaaa", "正常笔记", "2026-01-03T10:00:00", "note"))
        db.execute("INSERT INTO task_notes VALUES (?,?,?,?)",
                   ("task-20260101-000000-aaaaaa", "系统状态", "2026-01-04T10:00:00", "system"))
        tasks, notes = ti.load_tasks(db)
        self.assertEqual(tasks["task-20260101-000000-aaaaaa"]["available"], "2026-01-01")
        self.assertEqual(notes["task-20260101-000000-aaaaaa"],
                         [("2026-01-03", "正常笔记")])


if __name__ == "__main__":
    unittest.main()
