import unittest

import oracle_blind_judge as obj


class OracleBlindJudgeTest(unittest.TestCase):
    def test_parses_plain_json(self):
        got = obj.parse_judgment(
            '{"better":"A","directional_difference":"clear","reason":"ok"}'
        )
        self.assertEqual(got["better"], "a")
        self.assertEqual(got["directional_difference"], "clear")

    def test_falls_back_when_reason_has_unescaped_quote(self):
        raw = (
            '{"better":"B","directional_difference":"clear",'
            '"reason":"未体现"hook/日志存活"约束"}'
        )
        got = obj.parse_judgment(raw)
        self.assertIsNotNone(got)
        self.assertEqual(got["better"], "b")
        self.assertEqual(got["directional_difference"], "clear")

    def test_rejects_unknown_values(self):
        self.assertIsNone(obj.parse_judgment('{"better":"C"}'))

    def test_slot_mapping_uses_case_id(self):
        mappings = {
            tuple(obj.slot_mappings(f"case-{i}", 1, 20261227, "m")[0].items())
            for i in range(12)
        }
        self.assertGreater(len(mappings), 1)

    def test_counterbalance_runs_both_orders(self):
        got = obj.slot_mappings("case-1", 1, 20261227, "m", counterbalance=True)
        self.assertEqual(len(got), 2)
        self.assertEqual(
            {tuple(sorted(x.items())) for x in got},
            {
                (("A", "baseline"), ("B", "oracle")),
                (("A", "oracle"), ("B", "baseline")),
            },
        )


if __name__ == "__main__":
    unittest.main()
