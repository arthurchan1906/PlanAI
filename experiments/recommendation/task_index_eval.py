"""Compare title-only task indexing with production-like task note indexing.

Production FTS5 indexes task title, plan_id, last_note and non-system
task_notes.  The original offline benchmark used titles only.  This probe
measures whether the task conclusions change when the time-frozen task corpus
includes the same fields as production.
"""
import argparse
import json
import re
from collections import defaultdict
from datetime import datetime
from pathlib import Path

import bench
import cold
import context_eval as ce
import fusion_eval as fe


def _id_day(entity_id):
    try:
        return datetime.strptime(entity_id.split("-")[1], "%Y%m%d").date().isoformat()
    except (IndexError, ValueError):
        return ""


def load_tasks(db):
    tasks = {}
    for tid, title, plan_id, last_note, created_at, updated_at in db.execute(
        "SELECT id,title,plan_id,last_note,created_at,updated_at FROM tasks"
    ):
        if not tid or not tid.startswith("task-"):
            continue
        dates = [d for d in (_id_day(tid), (created_at or "")[:10]) if d]
        tasks[tid] = dict(
            title=title or "",
            plan_id=plan_id or "",
            last_note=last_note or "",
            updated_at=(updated_at or "")[:10],
            available=max(dates) if dates else "",
        )
    notes = defaultdict(list)
    for tid, content, created_at, mode in db.execute(
        "SELECT task_id,content,created_at,mode FROM task_notes"
    ):
        if tid and content and mode != "system" and created_at:
            notes[tid].append((created_at[:10], content))
    return tasks, notes


def task_docs_at(tasks, notes, day, with_notes):
    docs = {}
    for tid, t in tasks.items():
        if not t["available"] or t["available"] >= day:
            continue
        if not with_notes:
            docs[tid] = (t["available"], t["title"])
            continue
        parts = [t["title"], t["plan_id"]]
        last_note = ""
        # last_note has no own timestamp; only include it once the task row
        # itself was last updated before the question day.
        if t["updated_at"] and t["updated_at"] < day:
            last_note = t["last_note"]
            if last_note:
                parts.append(last_note)
        note_texts = []
        for note_day, content in notes.get(tid, []):
            if note_day and note_day < day and not (last_note and content in last_note):
                note_texts.append(content)
        parts.extend(sorted(set(note_texts)))
        docs[tid] = (t["available"], " ".join(p for p in parts if p).strip())
    return docs


def evaluate_db(db, project, ctx_chars=300, ctx_tokens=32, max_q_tokens=128):
    _docs, _edges, cases, _pending, end, cutoff = bench.prepare(db, project, "task")
    tasks, notes = load_tasks(db)
    rows = cold.rows_for(db, end)
    pa, pu = cold.prev_turns(rows)
    prepared_turns = ce.prepare_turns(ce.prose_turns(rows), ctx_chars, ctx_tokens)
    ref = re.compile(bench.REF.pattern.replace("decision-", "task-"), re.I)
    windows_map = {}
    for w in bench.windows(rows, ref, None):
        windows_map.setdefault(w["rid"], w)

    result = {"project": project, "cases": len(cases),
              "ctx_chars": ctx_chars, "ctx_tokens": ctx_tokens, "modes": {}}
    for mode, with_notes in (("title", False), ("fts_notes", True)):
        records = []
        for c, group in zip(cases, bench.split(cases, cutoff)):
            w = windows_map.get(c["rid"])
            hot = cold.is_hot(c, w) if w else False
            strict_hot = cold.is_strict_hot(c, w) if w else False
            docs = task_docs_at(tasks, notes, c["day"], with_notes)
            texts = {k: v[1] for k, v in docs.items()}
            q_tokens = set(bench.tokens(c["question"])[:max_q_tokens])
            prev_a = pa.get(c["rid"]) or ""
            ctx = ce.mask_ids(ce.tail_text(prev_a, ctx_chars))
            ctx_tokens_set = set(bench.tokens(ctx)[:ctx_tokens])
            prev_u = pu.get(c["rid"]) or ""
            prev_u_mask = ce.mask_ids(ce.tail_text(prev_u, ctx_chars))
            prev_u_tokens = set(bench.tokens(prev_u_mask)[:ctx_tokens])
            prev_a_tail = ce.tail_text(prev_a, ctx_chars)
            chosen, rand_matched = ce.choose_control(
                min(len(bench.tokens(prev_a_tail)), ctx_tokens),
                prepared_turns,
                c["start"].isoformat(),
                c["session"],
                f"{project}:task:{c['rid']}",
            )
            rand_raw = chosen[2] if chosen else ""
            rand_mask = ce.mask_ids(ce.tail_text(rand_raw, ctx_chars))
            rand_tokens = set(bench.tokens(rand_mask)[:ctx_tokens])
            q_rank = bench.bm25(texts, q_tokens)
            ctx_rank = bench.bm25(texts, ctx_tokens_set)
            union = bench.bm25(texts, q_tokens | ctx_tokens_set)
            prev_user_rank = bench.bm25(texts, q_tokens | prev_u_tokens)
            rand_rank = bench.bm25(texts, q_tokens | rand_tokens)
            score_a1 = fe.score_fuse(
                fe.bm25_scores(texts, q_tokens),
                fe.bm25_scores(texts, ctx_tokens_set),
                1.0,
            )
            # Cross-session recency channel, independently of the index.
            cross_pool = {k: (text, "") for k, text in texts.items()}
            cross = bench.recent(w["cross"], cross_pool, c["start"].isoformat()) if w else []
            rrf_cross = fe.rrf([(q_rank, 1.0), (ctx_rank, 1.0), (cross, 0.25)])
            ranks = {
                "q": bench.first_hit(q_rank, c["targets"]),
                "union": bench.first_hit(union, c["targets"]),
                "prev_user": bench.first_hit(prev_user_rank, c["targets"]),
                "rand_asst": bench.first_hit(rand_rank, c["targets"]),
                "score_a1": bench.first_hit(score_a1, c["targets"]),
                "rrf_cross_w025": bench.first_hit(rrf_cross, c["targets"]),
            }
            records.append(dict(
                row=c["rid"], group=group, hot=bool(hot),
                strict_hot=bool(strict_hot), warm=bool(strict_hot and not hot),
                ranks=ranks,
                leak_raw=any(k in prev_a for k in c["targets"]),
                rand_matched=bool(rand_matched), rand_missing=chosen is None,
            ))
        groups = {}
        for name, rows_group in (
            ("all", records),
            ("hot", [r for r in records if r["hot"]]),
            ("cold", [r for r in records if not r["hot"]]),
            ("warm", [r for r in records if r.get("warm")]),
            ("strict_cold", [r for r in records if not r.get("strict_hot")]),
        ):
            if not rows_group:
                continue
            groups[name] = {
                "methods": {
                    m: dict(
                        n=len(rows_group),
                        hits=[sum(ce.hit_at(r["ranks"][m], k) for r in rows_group)
                              for k in (1, 5, 10)],
                        mrr5=round(ce.mrr([r["ranks"][m] for r in rows_group]), 4),
                    )
                    for m in ("q", "union", "prev_user", "rand_asst",
                              "score_a1", "rrf_cross_w025")
                },
                "leak_raw": sum(r["leak_raw"] for r in rows_group),
                "rand_matched": sum(r["rand_matched"] for r in rows_group),
                "rand_missing": sum(r["rand_missing"] for r in rows_group),
            }
        result["modes"][mode] = dict(groups=groups, records=records)
    return result


def run_file(path, project, offline=False, ctx_chars=300, ctx_tokens=32, max_q_tokens=128):
    db = ce.open_ro(path, offline)
    try:
        return evaluate_db(db, project, ctx_chars, ctx_tokens, max_q_tokens)
    finally:
        db.close()


def _markdown(result):
    print(f"# Task index — {result['project']} (n={result['cases']})\n")
    for mode, data in result["modes"].items():
        print(f"## {mode}\n")
        for group in ("all", "hot", "cold"):
            g = data["groups"].get(group)
            if not g:
                continue
            m = g["methods"]
            print(f"### {group} (n={m['q']['n']})\n")
            print("| method | Hit@1 | Hit@5 | MRR@5 |")
            print("|---|---:|---:|---:|")
            for name in ("q", "union", "prev_user", "rand_asst",
                         "score_a1", "rrf_cross_w025"):
                s = m[name]
                print(f"| {name} | {s['hits'][0]} | {s['hits'][1]} | {s['mrr5']} |")
            print()


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("project", choices=["AIPMC", "EncryptDrive", "SecurityMailQt"])
    p.add_argument("database", type=Path)
    p.add_argument("--offline", action="store_true")
    p.add_argument("--ctx-chars", type=int, default=300)
    p.add_argument("--ctx-tokens", type=int, default=32)
    p.add_argument("--markdown", action="store_true")
    args = p.parse_args()
    result = run_file(args.database, args.project, args.offline,
                      args.ctx_chars, args.ctx_tokens)
    if args.markdown:
        _markdown(result)
    else:
        print(json.dumps(result, ensure_ascii=False, sort_keys=True))
