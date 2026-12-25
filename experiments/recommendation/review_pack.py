"""Build a blind human-review pack for cold and negative memory cases.

The pack contains frozen user questions, previous assistant turns and the
top-5 candidates from the current union retrieval (question + previous
assistant).  Public review.jsonl hides the weak label and case source;
key.jsonl is kept separate for scoring after annotation.

Output contains raw conversation text and is therefore private: write it
outside the repository and do not commit it.
"""
import argparse
import json
import random
import re
from collections import defaultdict
from datetime import datetime
from pathlib import Path

import bench
import cold
import context_eval as ce
import fusion_eval as fe
import task_index_eval as ti


def _id_day(entity_id):
    try:
        return datetime.strptime(entity_id.split("-")[1], "%Y%m%d").date().isoformat()
    except (IndexError, ValueError):
        return ""


def load_decision_docs(db, day):
    docs, titles, dates, statuses = {}, {}, {}, {}
    for eid, date, title, bg, text, status in db.execute(
        "SELECT id,date,title,background,decision_text,status FROM decisions"
    ):
        if not eid or not eid.startswith("decision-"):
            continue
        dates_for_id = [d for d in (_id_day(eid), (date or "")[:10]) if d]
        available = max(dates_for_id) if dates_for_id else ""
        if not available or available >= day:
            continue
        body = " ".join(p for p in (title or "", bg or "", text or "") if p).strip()
        if body:
            docs[eid] = body
            titles[eid] = title or eid
            dates[eid] = available
            statuses[eid] = status or ""
    return docs, titles, dates, statuses


def load_task_docs(db, day):
    tasks, notes = ti.load_tasks(db)
    docs = ti.task_docs_at(tasks, notes, day, True)
    titles = {k: t["title"] or k for k, t in tasks.items()}
    statuses = {}
    for tid, status in db.execute("SELECT id,status FROM tasks"):
        statuses[tid] = status or ""
    return ({k: v[1] for k, v in docs.items()}, titles,
            {k: v[0] for k, v in docs.items()}, statuses)


def all_docs_at(db, day):
    d_docs, d_titles, d_dates, d_statuses = load_decision_docs(db, day)
    t_docs, t_titles, t_dates, t_statuses = load_task_docs(db, day)
    docs = dict(d_docs)
    docs.update(t_docs)
    titles = dict(d_titles)
    titles.update(t_titles)
    dates = dict(d_dates)
    dates.update(t_dates)
    statuses = dict(d_statuses)
    statuses.update(t_statuses)
    return docs, titles, dates, statuses


def _snippet(text, title, limit=160):
    s = (text or "").strip()
    if title and s.startswith(title):
        s = s[len(title):].lstrip()
    s = " ".join(s.split())
    return s[:limit]


def top_candidates(db, question, prev, day, limit=5, q_tokens=128, ctx_tokens=32):
    texts, titles, dates, statuses = all_docs_at(db, day)
    qset = set(bench.tokens(question or "")[:q_tokens])
    ctx = ce.mask_ids(ce.tail_text(prev or "", 300))
    cset = set(bench.tokens(ctx)[:ctx_tokens])
    query = qset | cset
    if not texts or not query:
        return []
    scores = fe.bm25_scores(texts, query)
    ranking = bench.ordered(scores)[:limit]
    out = []
    for i, eid in enumerate(ranking, 1):
        title = titles.get(eid, eid)
        out.append(dict(
            candidate_id=f"c{i}",
            type="decision" if eid.startswith("decision-") else "task",
            entity_id=eid,
            title=title,
            date=dates.get(eid, ""),
            status=statuses.get(eid, ""),
            snippet=_snippet(texts[eid], title),
        ))
    return out


def _report_rows(reports_dir, project, kind):
    path = Path(reports_dir) / f"{project}-{kind}.json"
    if not path.exists():
        return []
    data = json.loads(path.read_text(encoding="utf-8"))
    return [int(x) for x in data.get("review", [])]


def _pending_rows(reports_dir, project):
    kinds = defaultdict(set)
    for kind in ("decision", "task"):
        for row in _report_rows(reports_dir, project, kind):
            kinds[row].add(kind)
    return kinds


def _row_map(rows):
    return {r[0]: r for r in rows}


def _cold_specs(db, project, kind, rows, pa):
    _docs, _edges, cases, _pending, _end, _cutoff = bench.prepare(db, project, kind)
    ref = re.compile(bench.REF.pattern.replace("decision-", kind + "-"), re.I)
    windows_map = {}
    for w in bench.windows(rows, ref, None):
        windows_map.setdefault(w["rid"], w)
    specs = []
    for c in cases:
        w = windows_map.get(c["rid"])
        if w and cold.is_hot(c, w):
            continue
        if not c["targets"]:
            continue
        specs.append(dict(
            project=project,
            row=c["rid"],
            group=f"cold_{kind}",
            source="cold_weak_positive",
            kinds=[kind],
            weak_targets=sorted(c["targets"]),
            question=c["question"],
            day=c["day"],
        ))
    return specs


def merge_cold_specs(specs):
    """Merge a question that has both decision and task weak targets."""
    merged = {}
    for spec in specs:
        key = (spec["project"], spec["row"])
        if key not in merged:
            merged[key] = dict(spec)
            continue
        cur = merged[key]
        cur["kinds"] = sorted(set(cur["kinds"]) | set(spec["kinds"]))
        cur["weak_targets"] = sorted(set(cur["weak_targets"]) | set(spec["weak_targets"]))
    for cur in merged.values():
        if len(cur["kinds"]) > 1:
            cur["group"] = "cold_mixed"
    return list(merged.values())


def build_project_cases(db, project, reports_dir, rng, cold_limit=None, pending_limit=None):
    rows = cold.rows_for(db, "9999-12-31")
    pa, _pu = cold.prev_turns(rows)
    by_row = _row_map(rows)
    specs = _cold_specs(db, project, "decision", rows, pa)
    specs += _cold_specs(db, project, "task", rows, pa)
    specs = merge_cold_specs(specs)
    if cold_limit is not None:
        rng.shuffle(specs)
        specs = specs[:cold_limit]
    seen_rows = {s["row"] for s in specs}

    pending_specs = []
    for row, kinds in sorted(_pending_rows(reports_dir, project).items()):
        if row in seen_rows:
            continue
        r = by_row.get(row)
        if not r or r[4] != "user":
            continue
        pending_specs.append(dict(
            project=project,
            row=row,
            group="pending_review",
            source="pending_unlabeled",
            kinds=sorted(kinds),
            weak_targets=[],
            question=r[5],
            day=r[3][:10],
        ))
    if pending_limit is not None:
        rng.shuffle(pending_specs)
        pending_specs = pending_specs[:pending_limit]
    specs += pending_specs
    rng.shuffle(specs)

    cases = []
    for spec in specs:
        prev = pa.get(spec["row"]) or ""
        candidates = top_candidates(db, spec["question"], prev, spec["day"])
        cases.append(dict(
            project=spec["project"],
            row=spec["row"],
            group=spec["group"],
            source=spec["source"],
            kinds=spec["kinds"],
            weak_targets=spec["weak_targets"],
            question=spec["question"],
            previous_assistant=ce.tail_text(prev, 600),
            candidates=candidates,
        ))
    return cases


def build_all_pack(dbs, reports_dir, seed="aipmc-review-20261225",
                   cold_limit=None, pending_limit=None):
    rng = random.Random(seed)
    all_cases = []
    for project in sorted(dbs):
        db = ce.open_ro(dbs[project])
        try:
            all_cases.extend(build_project_cases(
                db, project, reports_dir, rng, cold_limit, pending_limit
            ))
        finally:
            db.close()
    rng.shuffle(all_cases)
    public, key = [], []
    for i, c in enumerate(all_cases, 1):
        cid = f"rv-{i:04d}"
        public.append(dict(
            case_id=cid,
            project=c["project"],
            question=c["question"],
            previous_assistant=c["previous_assistant"],
            candidates=c["candidates"],
        ))
        key.append(dict(
            case_id=cid,
            project=c["project"],
            row=c["row"],
            group=c["group"],
            source=c["source"],
            kinds=c["kinds"],
            weak_targets=c["weak_targets"],
            candidate_entity_ids=[x["entity_id"] for x in c["candidates"]],
        ))
    return public, key


def _parse_dbs(values):
    out = {}
    for v in values or []:
        if "=" not in v:
            raise ValueError(f"--db must be Project=path, got {v!r}")
        project, path = v.split("=", 1)
        out[project] = Path(path)
    return out


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--reports-dir", type=Path, default=Path(__file__).resolve().parent / "reports")
    p.add_argument("--db", action="append", default=[], help="Project=/path/to/pmai.db")
    p.add_argument("--out-dir", type=Path, required=True)
    p.add_argument("--seed", default="aipmc-review-20261225")
    p.add_argument("--cold-limit", type=int, default=None)
    p.add_argument("--pending-limit", type=int, default=None)
    args = p.parse_args(argv)
    dbs = _parse_dbs(args.db)
    public, key = build_all_pack(
        dbs, args.reports_dir, args.seed, args.cold_limit, args.pending_limit
    )
    args.out_dir.mkdir(parents=True, exist_ok=True)
    with (args.out_dir / "review.jsonl").open("w", encoding="utf-8") as f:
        for item in public:
            f.write(json.dumps(item, ensure_ascii=False, sort_keys=True) + "\n")
    with (args.out_dir / "key.jsonl").open("w", encoding="utf-8") as f:
        for item in key:
            f.write(json.dumps(item, ensure_ascii=False, sort_keys=True) + "\n")
    counts = defaultdict(int)
    for item in key:
        counts[(item["project"], item["source"], item["group"])] += 1
    meta = dict(
        seed=args.seed,
        cases=len(public),
        counts=[dict(project=k[0], source=k[1], group=k[2], n=v)
                for k, v in sorted(counts.items())],
        cold_limit=args.cold_limit,
        pending_limit=args.pending_limit,
        warning="review.jsonl contains raw conversation text; do not commit it",
    )
    (args.out_dir / "meta.json").write_text(
        json.dumps(meta, ensure_ascii=False, indent=2) + "\n", encoding="utf-8"
    )
    print(json.dumps(meta, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
