"""Stronger controls for using recent work context as a BM25 query prefix.

This is a follow-up to cold.py.  It asks whether appending the previous
assistant turn improves cold-window retrieval beyond what length or the
previous user message alone would explain.  All contexts are token-bounded
and entity IDs are masked in the non-raw conditions.  No model or network.
"""
import argparse
import hashlib
import json
import random
import re
import sqlite3
from datetime import datetime
from pathlib import Path

import bench
import cold


ANY_ID = re.compile(
    r"\b(?:decision|task|commit|bug|plan|disc|thread)-\d{8}-\d{6}-[0-9a-f]{6}\b",
    re.I,
)
CONDITIONS = ("q", "prev_asst_raw", "prev_asst", "prev_user", "rand_asst")


def mask_ids(text):
    # A non-token separator keeps the surrounding words apart without adding
    # an English "id" token to the BM25 query.
    return ANY_ID.sub("§", text or "")


def tail_text(text, chars):
    text = text or ""
    return text[-chars:] if chars and chars > 0 else text


def prose_turns(rows):
    """Return assistant prose turns as (timestamp, (source, session), text)."""
    out = []
    for _rid, sid, src, ts, role, msg, meta in rows:
        if role != "assistant" or not (msg or ""):
            continue
        if (msg or "").lstrip().startswith(cold.TOOL_PREF):
            continue
        try:
            m = json.loads(meta or "{}")
        except ValueError:
            m = {}
        if isinstance(m, dict) and m.get("tool_name"):
            continue
        out.append((ts, (src, sid), msg))
    return out


def prepare_turns(turns, ctx_chars, ctx_tokens):
    prepared = []
    for ts, session, msg in turns:
        ctx = tail_text(msg, ctx_chars)
        prepared.append((ts, session, msg, ctx, min(len(bench.tokens(ctx)), ctx_tokens)))
    return prepared


def choose_control(prev_tokens, prepared, before_ts, exclude_session, seed, tolerance=0.25):
    """Choose a deterministic prior turn from another session, length-matched.

    prepared entries are (ts, session, raw_msg, ctx_text, token_count).
    Returns (entry, matched_within_tolerance) or (None, False).
    """
    candidates = [
        x for x in prepared
        if x[0] < before_ts and x[1] != exclude_session and x[3]
    ]
    if not candidates:
        return None, False
    tol = max(5, int(prev_tokens * tolerance))
    matched = [x for x in candidates if abs(x[4] - prev_tokens) <= tol]
    pool = matched or candidates
    rng = random.Random(int(hashlib.sha256(seed.encode("utf-8")).hexdigest()[:16], 16))
    return rng.choice(pool), bool(matched)


def pick_control(prev_text, turns, before_ts, exclude_session, seed,
                 ctx_chars=300, ctx_tokens=64):
    """Convenience wrapper used by tests and callers without prepared turns."""
    prev_ctx = tail_text(prev_text, ctx_chars)
    prev_tokens = min(len(bench.tokens(prev_ctx)), ctx_tokens)
    prepared = prepare_turns(turns, ctx_chars, ctx_tokens)
    chosen, matched = choose_control(
        prev_tokens, prepared, before_ts, exclude_session, seed
    )
    if chosen is None:
        return None, False
    return (chosen[0], chosen[1], chosen[2]), matched


def _texts(pool):
    if not pool:
        return {}
    first = next(iter(pool.values()))
    if isinstance(first, tuple):
        return {k: v[0] for k, v in pool.items()}
    return pool


def bm25_rank(pool, question, context=None, q_tokens=128, ctx_tokens=64):
    query = set(bench.tokens(question or "")[:q_tokens])
    if context:
        query |= set(bench.tokens(context)[:ctx_tokens])
    if not query:
        return []
    return bench.bm25(_texts(pool), query)


def hit_at(rank, k):
    return bool(rank and 0 < rank <= k)


def mrr(ranks):
    return sum(1.0 / r for r in ranks if r) / len(ranks) if ranks else 0.0


def bootstrap_delta(records, base, cond, k=5, seed="bootstrap", iterations=2000):
    """Paired bootstrap CI for (cond hit@k - base hit@k)."""
    a = [hit_at(r["ranks"].get(base, 0), k) for r in records]
    b = [hit_at(r["ranks"].get(cond, 0), k) for r in records]
    n = len(records)
    if n == 0:
        return dict(n=0, base_hits=0, cond_hits=0, gains=0, losses=0,
                    delta=None, lo=None, hi=None)
    deltas = [int(y) - int(x) for x, y in zip(a, b)]
    rng = random.Random(int(hashlib.sha256(seed.encode("utf-8")).hexdigest()[:16], 16))
    means = []
    for _ in range(iterations):
        means.append(sum(deltas[rng.randrange(n)] for _ in range(n)) / n)
    means.sort()
    lo = means[int(0.025 * (iterations - 1))]
    hi = means[int(0.975 * (iterations - 1))]
    return dict(
        n=n,
        base_hits=sum(a),
        cond_hits=sum(b),
        gains=sum(d == 1 for d in deltas),
        losses=sum(d == -1 for d in deltas),
        delta=round(sum(deltas) / n, 4),
        lo=round(lo, 4),
        hi=round(hi, 4),
    )


def summarize(records, conditions=CONDITIONS):
    out = {}
    for cond in conditions:
        ranks = [r["ranks"].get(cond, 0) for r in records]
        toks = [r["ctx_tokens"].get(cond, 0) for r in records]
        out[cond] = dict(
            n=len(ranks),
            hits=[sum(hit_at(x, k) for x in ranks) for k in (1, 5, 10)],
            mrr5=round(mrr(ranks), 4),
            avg_ctx_tokens=round(sum(toks) / len(toks), 2) if toks else 0,
        )
    return out


def summarize_groups(records, conditions=CONDITIONS):
    groups = {"all": records}
    groups["hot"] = [r for r in records if r["hot"]]
    groups["cold"] = [r for r in records if not r["hot"]]
    groups["warm"] = [r for r in records if r.get("warm")]
    groups["strict_cold"] = [r for r in records if not r.get("strict_hot")]
    result = {}
    for name, group in groups.items():
        if not group:
            continue
        result[name] = dict(
            summary=summarize(group, conditions),
            leak_raw=sum(r["leak_raw"] for r in group),
            leak_rand=sum(r["leak_rand"] for r in group),
            rand_matched=sum(r["rand_matched"] for r in group),
            rand_missing=sum(r["rand_missing"] for r in group),
            paired={
                "prev_asst_vs_q": bootstrap_delta(
                    group, "q", "prev_asst", seed=f"{name}:prev_asst"
                ),
                "prev_asst_raw_vs_q": bootstrap_delta(
                    group, "q", "prev_asst_raw", seed=f"{name}:prev_raw"
                ),
                "prev_user_vs_q": bootstrap_delta(
                    group, "q", "prev_user", seed=f"{name}:prev_user"
                ),
                "rand_asst_vs_q": bootstrap_delta(
                    group, "q", "rand_asst", seed=f"{name}:rand_asst"
                ),
                "prev_asst_vs_rand_asst": bootstrap_delta(
                    group, "rand_asst", "prev_asst", seed=f"{name}:prev_vs_rand"
                ),
            },
        )
    return result


def _case_rows(db, project, kind):
    docs, edges, cases, _pending, end, cutoff = bench.prepare(db, project, kind)
    return docs, edges, cases, end, cutoff


def evaluate_db(db, project, ctx_chars=300, ctx_tokens=64, max_q_tokens=128):
    prepared_kinds = {}
    end = ""
    for kind in ("decision", "task"):
        docs, edges, cases, kind_end, cutoff = _case_rows(db, project, kind)
        prepared_kinds[kind] = (docs, edges, cases, cutoff)
        end = max(end, kind_end)
    rows = cold.rows_for(db, end)
    pa, pu = cold.prev_turns(rows)
    prepared_turns = prepare_turns(prose_turns(rows), ctx_chars, ctx_tokens)

    result = {"project": project, "ctx_chars": ctx_chars, "ctx_tokens": ctx_tokens,
              "max_q_tokens": max_q_tokens, "kinds": {}}
    for kind, (docs, edges, cases, cutoff) in prepared_kinds.items():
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
            prev_a = pa.get(c["rid"]) or ""
            prev_u = pu.get(c["rid"]) or ""
            prev_a_tail = tail_text(prev_a, ctx_chars)
            prev_a_mask = mask_ids(prev_a_tail)
            prev_u_mask = mask_ids(tail_text(prev_u, ctx_chars))
            prev_tokens = min(len(bench.tokens(prev_a_tail)), ctx_tokens)
            chosen, rand_matched = choose_control(
                prev_tokens,
                prepared_turns,
                c["start"].isoformat(),
                c["session"],
                f"{project}:{kind}:{c['rid']}",
            )
            rand_raw = chosen[2] if chosen else ""
            rand_mask = mask_ids(tail_text(rand_raw, ctx_chars))
            contexts = {
                "q": None,
                "prev_asst_raw": prev_a_tail,
                "prev_asst": prev_a_mask,
                "prev_user": prev_u_mask,
                "rand_asst": rand_mask,
            }
            ranks = {}
            ctx_toks = {}
            for cond in CONDITIONS:
                context = contexts[cond]
                ranking = bm25_rank(
                    pool, c["question"], context,
                    q_tokens=max_q_tokens, ctx_tokens=ctx_tokens,
                )
                ranks[cond] = bench.first_hit(ranking, c["targets"])
                ctx_toks[cond] = 0 if not context else min(len(bench.tokens(context)), ctx_tokens)
            records.append(dict(
                row=c["rid"],
                day=c["day"],
                group=group,
                session=bench.token(c["session"]),
                targets=sorted(bench.token(k) for k in c["targets"]),
                n_candidates=len(pool),
                hot=bool(hot),
                strict_hot=bool(strict_hot),
                warm=bool(strict_hot and not hot),
                leak_raw=any(k in prev_a for k in c["targets"]),
                leak_rand=any(k in rand_raw for k in c["targets"]),
                rand_matched=bool(rand_matched),
                rand_missing=chosen is None,
                ctx_tokens=ctx_toks,
                ranks=ranks,
            ))
        result["kinds"][kind] = dict(
            cases=len(records),
            groups=summarize_groups(records),
            records=records,
        )
    return result


def open_ro(path, offline=False):
    path = path.resolve(strict=True)
    uri = path.as_uri() + "?mode=ro"
    if offline:
        if any(Path(str(path) + s).exists() for s in ("-wal", "-journal")):
            raise ValueError("Offline snapshots must have no WAL or journal")
        uri += "&immutable=1"
    db = sqlite3.connect(uri, uri=True)
    db.text_factory = lambda raw: raw.decode("utf-8", "replace")
    db.execute("BEGIN")
    return db


def run_file(path, project, offline=False, ctx_chars=300, ctx_tokens=64, max_q_tokens=128):
    db = open_ro(path, offline)
    try:
        return evaluate_db(db, project, ctx_chars, ctx_tokens, max_q_tokens)
    finally:
        db.close()


def _print_markdown(result):
    print(f"# Context controls — {result['project']}\n")
    print(f"ctx_chars={result['ctx_chars']} ctx_tokens={result['ctx_tokens']} "
          f"max_q_tokens={result['max_q_tokens']}\n")
    for kind, data in result["kinds"].items():
        print(f"## {kind} (n={data['cases']})\n")
        for group in ("all", "hot", "cold"):
            g = data["groups"].get(group)
            if not g:
                continue
            print(f"### {group} (n={g['summary']['q']['n']})\n")
            print("| condition | Hit@1 | Hit@5 | MRR@5 | avg ctx tokens |")
            print("|---|---:|---:|---:|---:|")
            for cond in CONDITIONS:
                s = g["summary"][cond]
                print(f"| {cond} | {s['hits'][0]} | {s['hits'][1]} | {s['mrr5']} | {s['avg_ctx_tokens']} |")
            print()
            for name, p in g["paired"].items():
                print(f"- {name}: delta={p['delta']} CI=[{p['lo']}, {p['hi']}] "
                      f"gains={p['gains']} losses={p['losses']}")
            print(f"- leak_raw={g['leak_raw']} leak_rand={g['leak_rand']} "
                  f"rand_matched={g['rand_matched']} rand_missing={g['rand_missing']}\n")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("project", choices=["AIPMC", "EncryptDrive", "SecurityMailQt"])
    parser.add_argument("database", type=Path)
    parser.add_argument("--offline", action="store_true")
    parser.add_argument("--ctx-chars", type=int, default=300)
    parser.add_argument("--ctx-tokens", type=int, default=64)
    parser.add_argument("--max-q-tokens", type=int, default=128)
    parser.add_argument("--markdown", action="store_true")
    args = parser.parse_args()
    result = run_file(
        args.database, args.project, args.offline,
        args.ctx_chars, args.ctx_tokens, args.max_q_tokens,
    )
    if args.markdown:
        _print_markdown(result)
    else:
        print(json.dumps(result, ensure_ascii=False, sort_keys=True))
