"""Compare context weighting and multi-channel fusion on hot/cold windows.

Follow-up to context_eval.py.  Tests whether the previous-assistant signal is
better used as a weighted BM25 channel than as appended query text, and whether
symbols/files/graph/cross-session recency add anything on cold windows.
"""
import argparse
import collections
import json
import math
import re
from datetime import datetime
from pathlib import Path

import bench
import cold
import context_eval as ce


TIME_CUE = re.compile(r"昨天|最后|刚刚|刚才|上次|此前|之前|前面|最近|继续|进度|接下来|接手|回顾|总结")


def bm25_scores(texts, query):
    """Same scoring formula as bench.bm25, returning scores instead of order."""
    if not query:
        return collections.Counter()
    counts = {k: collections.Counter(bench.tokens(t)) for k, t in texts.items()}
    df = collections.Counter(w for words in counts.values() for w in words)
    avg = sum(sum(c.values()) for c in counts.values()) / max(1, len(counts)) or 1
    scores = collections.Counter()
    for key, words in counts.items():
        norm = 1.2 * (0.25 + 0.75 * sum(words.values()) / avg)
        for w in sorted(query & words.keys()):
            idf = math.log(1 + (len(counts) - df[w] + 0.5) / (df[w] + 0.5))
            scores[key] += idf * words[w] * 2.2 / (words[w] + norm)
    return scores


def normalize(scores):
    mx = max(scores.values(), default=0)
    return {k: v / mx for k, v in scores.items() if v > 0} if mx else {}


def score_fuse(q_scores, ctx_scores, alpha):
    qn = normalize(q_scores)
    cn = normalize(ctx_scores)
    out = collections.Counter()
    for k, v in qn.items():
        out[k] += v
    for k, v in cn.items():
        out[k] += alpha * v
    return bench.ordered(out)


def rrf(rankings, k=60, limit=20):
    scores = collections.Counter()
    for ranking, weight in rankings:
        for pos, key in enumerate(ranking[:limit], 1):
            scores[key] += weight / (k + pos)
    return bench.ordered(scores)


def _case_corpus(db, project):
    prepared = {}
    end = ""
    for kind in ("decision", "task"):
        docs, edges, cases, _pending, kind_end, cutoff = bench.prepare(db, project, kind)
        prepared[kind] = (docs, edges, cases, cutoff)
        end = max(end, kind_end)
    rows = cold.rows_for(db, end)
    pa, _pu = cold.prev_turns(rows)
    return prepared, rows, pa


ALPHAS = (0.0, 0.25, 0.5, 1.0, 2.0)
METHODS = (
    [f"score_a{a:g}" for a in ALPHAS]
    + [
        "union",
        "rrf_q_ctx",
        "rrf_cross_w01",
        "rrf_cross_w025",
        "rrf_q_ctx_cross",
        "rrf_all",
        "cue_gated_w025",
        "cue_gated_w05",
    ]
)


def _rrf_channels(q_rank, ctx_rank, symbols, files, graph, cross,
                  cross_weight, graph_weight=0.0):
    channels = [(q_rank, 1.0), (ctx_rank, 1.0), (symbols, 0.2), (files, 0.2)]
    if cross and cross_weight > 0:
        channels.append((cross, cross_weight))
    if graph and graph_weight > 0:
        channels.append((graph, graph_weight))
    return rrf(channels)


def evaluate_db(db, project, ctx_chars=300, ctx_tokens=32, max_q_tokens=128):
    prepared, rows, pa = _case_corpus(db, project)
    result = {
        "project": project,
        "ctx_chars": ctx_chars,
        "ctx_tokens": ctx_tokens,
        "max_q_tokens": max_q_tokens,
        "kinds": {},
    }
    for kind, (docs, edges, cases, cutoff) in prepared.items():
        ref = re.compile(bench.REF.pattern.replace("decision-", kind + "-"), re.I)
        windows_map = {}
        for w in bench.windows(rows, ref, None):
            windows_map.setdefault(w["rid"], w)
        records = []
        for c, group in zip(cases, bench.split(cases, cutoff)):
            w = windows_map.get(c["rid"])
            hot = cold.is_hot(c, w) if w else False
            strict_hot = cold.is_strict_hot(c, w) if w else False
            pool = bench.corpus(docs, edges, c["day"])
            texts = ce._texts(pool)
            q_tokens = set(bench.tokens(c["question"])[:max_q_tokens])
            prev_a = pa.get(c["rid"]) or ""
            ctx_text = ce.mask_ids(ce.tail_text(prev_a, ctx_chars))
            ctx_tokens_set = set(bench.tokens(ctx_text)[:ctx_tokens])
            q_scores = bm25_scores(texts, q_tokens)
            c_scores = bm25_scores(texts, ctx_tokens_set)
            ranks = {}
            for a in ALPHAS:
                ranks[f"score_a{a:g}"] = bench.first_hit(
                    score_fuse(q_scores, c_scores, a), c["targets"]
                )
            q_rank = bench.bm25(texts, q_tokens)
            ctx_rank = bench.bm25(texts, ctx_tokens_set)
            union = bench.bm25(texts, q_tokens | ctx_tokens_set)
            ranks["union"] = bench.first_hit(union, c["targets"])

            # symbol/file/graph channels from the existing bench; graph is not
            # defined for task titles, so keep None and omit it below.
            extra = bench.rank(pool, c["question"], c["early"])
            symbols = extra["symbols"]
            files = extra["files"]
            graph = extra.get("graph")
            cross = bench.recent(w["cross"], pool, c["start"].isoformat()) if w else []

            ranks["rrf_q_ctx"] = bench.first_hit(
                _rrf_channels(q_rank, ctx_rank, symbols, files, graph,
                              cross, 0.0),
                c["targets"],
            )
            ranks["rrf_cross_w01"] = bench.first_hit(
                _rrf_channels(q_rank, ctx_rank, symbols, files, graph,
                              cross, 0.1),
                c["targets"],
            )
            ranks["rrf_cross_w025"] = bench.first_hit(
                _rrf_channels(q_rank, ctx_rank, symbols, files, graph,
                              cross, 0.25),
                c["targets"],
            )
            ranks["rrf_q_ctx_cross"] = bench.first_hit(
                _rrf_channels(q_rank, ctx_rank, symbols, files, graph,
                              cross, 0.5),
                c["targets"],
            )
            ranks["rrf_all"] = bench.first_hit(
                _rrf_channels(q_rank, ctx_rank, symbols, files, graph,
                              cross, 0.5, graph_weight=0.5),
                c["targets"],
            )
            has_time = bool(TIME_CUE.search(c["question"]))
            ranks["cue_gated_w025"] = bench.first_hit(
                _rrf_channels(q_rank, ctx_rank, symbols, files, graph,
                              cross, 0.25 if has_time else 0.0),
                c["targets"],
            )
            ranks["cue_gated_w05"] = bench.first_hit(
                _rrf_channels(q_rank, ctx_rank, symbols, files, graph,
                              cross, 0.5 if has_time else 0.0),
                c["targets"],
            )
            records.append(dict(row=c["rid"], day=c["day"], group=group,
                                hot=bool(hot), strict_hot=bool(strict_hot),
                                warm=bool(strict_hot and not hot), ranks=ranks))
        result["kinds"][kind] = dict(cases=len(records), groups={
            name: {
                m: dict(
                    n=len(group_records),
                    hits=[sum(ce.hit_at(r["ranks"][m], k) for r in group_records)
                          for k in (1, 5, 10)],
                    mrr5=round(ce.mrr([r["ranks"][m] for r in group_records]), 4),
                )
                for m in METHODS
            }
            for name, group_records in (
                ("all", records),
                ("hot", [r for r in records if r["hot"]]),
                ("cold", [r for r in records if not r["hot"]]),
                ("warm", [r for r in records if r.get("warm")]),
                ("strict_cold", [r for r in records if not r.get("strict_hot")]),
            )
            if group_records
        }, records=records)
    return result


def run_file(path, project, offline=False, ctx_chars=300, ctx_tokens=32, max_q_tokens=128):
    db = ce.open_ro(path, offline)
    try:
        return evaluate_db(db, project, ctx_chars, ctx_tokens, max_q_tokens)
    finally:
        db.close()


def _markdown(result):
    print(f"# Fusion — {result['project']}\n")
    print(f"ctx_chars={result['ctx_chars']} ctx_tokens={result['ctx_tokens']}\n")
    for kind, data in result["kinds"].items():
        print(f"## {kind} (n={data['cases']})\n")
        for group in ("all", "hot", "cold"):
            g = data["groups"].get(group)
            if not g:
                continue
            print(f"### {group} (n={g['score_a0']['n']})\n")
            print("| method | Hit@1 | Hit@5 | MRR@5 |")
            print("|---|---:|---:|---:|")
            for m in METHODS:
                s = g[m]
                print(f"| {m} | {s['hits'][0]} | {s['hits'][1]} | {s['mrr5']} |")
            print()


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("project", choices=["AIPMC", "EncryptDrive", "SecurityMailQt"])
    p.add_argument("database", type=Path)
    p.add_argument("--offline", action="store_true")
    p.add_argument("--ctx-chars", type=int, default=300)
    p.add_argument("--ctx-tokens", type=int, default=32)
    p.add_argument("--max-q-tokens", type=int, default=128)
    p.add_argument("--markdown", action="store_true")
    args = p.parse_args()
    result = run_file(args.database, args.project, args.offline,
                      args.ctx_chars, args.ctx_tokens, args.max_q_tokens)
    if args.markdown:
        _markdown(result)
    else:
        print(json.dumps(result, ensure_ascii=False, sort_keys=True))
