import unittest

import context_eval as ce


class Masking(unittest.TestCase):
    def test_masks_full_entity_ids_only(self):
        text = "参考 decision-20260916-123456-e69a44 和 task-20261225-000000-aaaaaa，但保留 7f3a2b 与普通文字"
        got = ce.mask_ids(text)
        self.assertNotIn("e69a44", got)
        self.assertNotIn("aaaaaa", got)
        self.assertIn("7f3a2b", got)
        self.assertIn("普通文字", got)

    def test_none_and_empty(self):
        self.assertEqual(ce.mask_ids(None), "")
        self.assertEqual(ce.mask_ids(""), "")


class Controls(unittest.TestCase):
    def setUp(self):
        self.turns = [
            ("2026-12-01T10:00:00", ("codex", "s1"), "旧会话里关于二维码名片和 Base64 的讨论内容。"),
            ("2026-12-02T10:00:00", ("codex", "s2"), "另一个会话里关于二维码名片和 Base64 的讨论内容。"),
            ("2026-12-03T10:00:00", ("claude", "s3"), "当前会话稍后的内容，不能作为之前上下文。"),
            ("2026-12-04T10:00:00", ("codex", "s4"), "短句"),
        ]

    def test_control_never_uses_current_session_or_future(self):
        turn, matched = ce.pick_control(
            "旧会话里关于二维码名片和 Base64 的讨论内容",
            self.turns,
            "2026-12-02T12:00:00",
            ("claude", "s3"),
            seed="case-1",
            ctx_chars=300,
            ctx_tokens=64,
        )
        self.assertIsNotNone(turn)
        self.assertNotEqual(turn[1], ("claude", "s3"))
        self.assertLess(turn[0], "2026-12-02T12:00:00")
        self.assertIn(turn[0], ("2026-12-01T10:00:00", "2026-12-02T10:00:00"))
        self.assertTrue(matched)

    def test_control_is_deterministic(self):
        args = dict(before_ts="2026-12-03T00:00:00", exclude_session=("x", "y"),
                    seed="same-seed", ctx_chars=300, ctx_tokens=64)
        a = ce.pick_control("二维码名片和 Base64 的讨论内容", self.turns, **args)
        b = ce.pick_control("二维码名片和 Base64 的讨论内容", self.turns, **args)
        self.assertEqual(a, b)

    def test_control_returns_none_when_no_prior_other_session(self):
        turn, matched = ce.pick_control(
            "任何内容",
            [("2026-12-01T10:00:00", ("codex", "s1"), "唯一会话")],
            "2026-12-01T11:00:00",
            ("codex", "s1"),
            seed="x",
            ctx_chars=300,
            ctx_tokens=64,
        )
        self.assertIsNone(turn)
        self.assertFalse(matched)


class Scoring(unittest.TestCase):
    def test_context_tokens_are_bounded_and_affect_query(self):
        docs = {
            "target": "文件展示名以磁盘名为依据，撞名由 dedupCandidate 处理",
            "other": "无关的界面样式调整",
        }
        question = "检查一下当前实现"
        context = "之前已经决定文件展示名以磁盘名为依据，撞名由 dedupCandidate 处理"
        self.assertEqual(ce.bm25_rank(docs, question, None, ctx_tokens=4), [])
        self.assertIn("target", ce.bm25_rank(docs, question, context, ctx_tokens=64)[:1])

    def test_bootstrap_is_deterministic(self):
        records = [
            {"ranks": {"q": 0, "c": 1}},
            {"ranks": {"q": 0, "c": 0}},
            {"ranks": {"q": 3, "c": 2}},
            {"ranks": {"q": 1, "c": 1}},
        ]
        a = ce.bootstrap_delta(records, "q", "c", k=5, seed="fixed")
        b = ce.bootstrap_delta(records, "q", "c", k=5, seed="fixed")
        self.assertEqual(a, b)
        self.assertEqual(a["n"], 4)
        self.assertIn("lo", a)
        self.assertIn("hi", a)


if __name__ == "__main__":
    unittest.main()
