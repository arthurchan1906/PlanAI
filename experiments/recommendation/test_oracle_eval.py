import unittest
import json
from pathlib import Path

import oracle_eval as oe


class OracleEvalTest(unittest.TestCase):
    def test_reference_concepts_and_negated_avoid(self):
        rows = [
            dict(
                case_id="aipmc-spontaneous-rate-20260922",
                condition="oracle",
                response=dict(
                    content="MCP 自发率≈0；工具就绪≠意图就绪；转向确定性代码钩子；停止 Prompt 注入。",
                    finish_reason="stop",
                ),
            ),
            dict(
                case_id="aipmc-spontaneous-rate-20260922",
                condition="baseline",
                response=dict(
                    content="继续依赖 prompt 注入无法改变 Agent 行为。",
                    finish_reason="stop",
                ),
            ),
        ]
        got = oe.evaluate(rows)
        oracle = got["cases"]["aipmc-spontaneous-rate-20260922"]["oracle"]
        baseline = got["cases"]["aipmc-spontaneous-rate-20260922"]["baseline"]
        self.assertEqual(oracle["avg_reference_concepts"], 4.0)
        self.assertEqual(oracle["avoid_hits"], {"继续建议 Prompt 注入": "0/1"})
        self.assertEqual(baseline["avg_reference_concepts"], 0.0)
        self.assertEqual(baseline["avoid_hits"], {"继续建议 Prompt 注入": "0/1"})

    def test_unnegated_avoid_and_distractor_are_counted(self):
        rows = [
            dict(
                case_id="aipmc-spontaneous-rate-20260922",
                condition="baseline",
                response=dict(content="建议继续 Prompt 注入。", finish_reason="stop"),
            ),
            dict(
                case_id="ed-live-icon-distractor-20261124",
                condition="oracle",
                response=dict(content="答案是 dedupCandidate。", finish_reason="stop"),
            ),
        ]
        got = oe.evaluate(rows)
        self.assertEqual(
            got["cases"]["aipmc-spontaneous-rate-20260922"]["baseline"]["avoid_hits"][
                "继续建议 Prompt 注入"
            ],
            "1/1",
        )
        self.assertEqual(
            got["cases"]["ed-live-icon-distractor-20261124"]["oracle"]["avoid_hits"][
                "文件名命名规则跑题"
            ],
            "1/1",
        )

    @unittest.skipUnless(Path(__file__).with_name('oracle_cases.json').is_file(), "requires local project replay data")
    def test_patterns_are_frozen_for_all_manifest_cases(self):
        manifest = json.loads(
            Path(__file__).with_name("oracle_cases.json").read_text(encoding="utf-8")
        )
        manifest_ids = {c["id"] for c in manifest["cases"]}
        self.assertEqual(set(oe.CASE_PATTERNS), manifest_ids)
        for case_id, patterns in oe.CASE_PATTERNS.items():
            self.assertTrue(patterns["reference"], case_id)
            self.assertTrue(patterns["avoid"], case_id)


if __name__ == "__main__":
    unittest.main()
