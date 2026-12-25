import unittest

import bench
import fusion_eval as fe


class FusionTest(unittest.TestCase):
    def test_bm25_scores_matches_bench_order(self):
        docs = {
            "a": "文件展示名以磁盘名为依据，撞名由 dedupCandidate 处理",
            "b": "界面图标和菜单样式调整",
            "c": "二维码名片 Base64 与扫码兼容",
        }
        query = set(["文件", "展示", "dedupcandidate"])
        self.assertEqual(
            bench.ordered(fe.bm25_scores(docs, query)),
            bench.bm25(docs, query),
        )

    def test_score_fuse_alpha_controls_context_weight(self):
        q = {"a": 0.4}
        ctx = {"b": 1.0}
        self.assertEqual(fe.score_fuse(q, ctx, 0.0), ["a"])
        self.assertEqual(fe.score_fuse(q, ctx, 1.0), ["a", "b"])
        self.assertEqual(fe.score_fuse(q, ctx, 2.0), ["b", "a"])

    def test_rrf_prefers_consensus_across_channels(self):
        got = fe.rrf([(["a", "b"], 1.0), (["b", "c"], 1.0)])
        self.assertEqual(got[0], "b")
        self.assertEqual(set(got), {"a", "b", "c"})

    def test_rrf_weights_dominate(self):
        got = fe.rrf([(["a", "b"], 1.0), (["b", "c"], 3.0)])
        self.assertEqual(got[0], "b")
        self.assertEqual(got[1], "c")


if __name__ == "__main__":
    unittest.main()
