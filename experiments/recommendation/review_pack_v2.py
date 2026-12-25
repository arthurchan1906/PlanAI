"""Expanded candidate probe for missing-evidence review cases.

This is a current-database-only follow-up to review_pack.py.  It keeps the
same question/previous-assistant query and adds bugs, commits, and session
summaries to the candidate corpus.  It is intended for a small AIPMC pilot,
not as a production search replacement.
"""
import argparse
import json
import math
import re
from collections import Counter
from pathlib import Path

import bench
import context_eval as ce
import fusion_eval as fe
import review_pack as rp


ASSISTANT_SOURCES = ("claude-code", "codex-cli", "gemini-cli", "opencode", "cursor")
TOOL_PREFIXES = ("🔧", "📡", "👁", "📝", "🔍", "🆕", "🛠", "📋", "📂",
                 "🗑", "💭", "🌐", "❓", "🤖")


def _id_day(entity_id):
    try:
        return entity_id.split("-")[1]
    except IndexError:
        return ""


def _iso_day(entity_id, ts):
    d = (ts or "")[:10]
    if d:
        return d
    raw = _id_day(entity_id)
    if len(raw) == 8 and raw.isdigit():
        return f"{raw[:4]}-{raw[4:6]}-{raw[6:]}"
    return ""


def _flatten_summary(raw):
    raw = (raw or "").strip()
    if not raw:
        return ""
    try:
        obj = json.loads(raw)
    except ValueError:
        return raw
    out = []

    def walk(x):
        if isinstance(x, str):
            s = x.strip()
            if s:
                out.append(s)
        elif isinstance(x, dict):
            for v in x.values():
                walk(v)
        elif isinstance(x, list):
            for v in x:
                walk(v)

    walk(obj)
    return " ".join(out) if out else raw


def preferred_sources(question):
    """Infer whose recent discussion the question is asking for."""
    q = question or ""
    if re.search(r"claude", q, re.I):
        return ("claude-code",)
    if re.search(r"codex", q, re.I):
        # The recent-source channel is evidence lookup, not answer-author
        # prediction: "审核 Codex 的修改/意见" asks us to inspect Codex's
        # latest material, so the relevant source is still codex-cli.
        return ("codex-cli",)
    return ()


def load_extra_docs(db, day):
    docs, titles, dates, statuses = {}, {}, {}, {}
    for eid, title, desc, error, root, fix, tags, status, ts in db.execute(
        """SELECT id,title,description,error,root_cause,fix,tags,status,created_at
           FROM bugs"""
    ):
        avail = _iso_day(eid, ts)
        if not avail or avail >= day:
            continue
        text = " ".join(p for p in (
            title, desc, error, root, fix, tags
        ) if p).strip()
        if text:
            docs[eid] = text
            titles[eid] = title or eid
            dates[eid] = avail
            statuses[eid] = status or ""
    for eid, title, summary, evidence, notes, files, status, ts in db.execute(
        """SELECT id,title,summary,evidence_summary,review_notes,files_json,
                  status,created_at FROM commits"""
    ):
        avail = _iso_day(eid, ts)
        if not avail or avail >= day:
            continue
        text = " ".join(p for p in (
            title, summary, evidence, notes, files
        ) if p).strip()
        if text:
            docs[eid] = text
            titles[eid] = title or eid
            dates[eid] = avail
            statuses[eid] = status or ""
    for sid, source, summary, intent, ts in db.execute(
        """SELECT session_id,source,summary,intent,created_at
           FROM session_summaries WHERE summary <> ''"""
    ):
        if not sid:
            continue
        avail = _iso_day("", ts)
        if not avail or avail >= day:
            continue
        text = " ".join(p for p in (_flatten_summary(summary), intent) if p).strip()
        if not text:
            continue
        eid = "session-" + sid
        docs[eid] = text
        titles[eid] = f"[{source or 'session'}] {text[:80]}"
        dates[eid] = avail
        statuses[eid] = source or ""
    return docs, titles, dates, statuses


def all_docs_at_v2(db, day):
    docs, titles, dates, statuses = rp.all_docs_at(db, day)
    e_docs, e_titles, e_dates, e_statuses = load_extra_docs(db, day)
    docs.update(e_docs)
    titles.update(e_titles)
    dates.update(e_dates)
    statuses.update(e_statuses)
    return docs, titles, dates, statuses


def top_candidates_v2(db, question, prev, day, limit=5,
                      q_tokens=128, ctx_tokens=32):
    texts, titles, dates, statuses = all_docs_at_v2(db, day)
    qset = set(bench.tokens(question or "")[:q_tokens])
    ctx = ce.mask_ids(ce.tail_text(prev or "", 300))
    cset = set(bench.tokens(ctx)[:ctx_tokens])
    query = qset | cset
    if not texts or not query:
        return []
    ranking = bench.ordered(fe.bm25_scores(texts, query))[:limit]
    out = []
    for i, eid in enumerate(ranking, 1):
        if eid.startswith("decision-"):
            typ = "decision"
        elif eid.startswith("task-"):
            typ = "task"
        elif eid.startswith("bug-"):
            typ = "bug"
        elif eid.startswith("commit-"):
            typ = "commit"
        elif eid.startswith("session-"):
            typ = "session_summary"
        else:
            typ = "other"
        title = titles.get(eid, eid)
        out.append(dict(
            candidate_id=f"c{i}",
            type=typ,
            entity_id=eid,
            title=title,
            date=dates.get(eid, ""),
            status=statuses.get(eid, ""),
            snippet=rp._snippet(texts[eid], title),
        ))
    return out


class DiscussionIndex:
    """Time-filtered BM25 index over assistant prose discussion messages."""

    def __init__(self, db, max_chars=4000):
        self.entries = []
        placeholders = ",".join("?" for _ in ASSISTANT_SOURCES)
        for rowid, mid, sid, source, role, content, ts, meta in db.execute(
            f"""SELECT rowid,id,session_id,source,role,content,created_at,metadata
                FROM discussion_log
                WHERE role='assistant' AND content<>'' AND created_at IS NOT NULL
                  AND source IN ({placeholders})""",
            ASSISTANT_SOURCES,
        ):
            text = (content or "")[:max_chars]
            if not text.strip() or text.lstrip().startswith(TOOL_PREFIXES):
                continue
            try:
                m = json.loads(meta or "{}")
            except ValueError:
                m = {}
            if isinstance(m, dict) and m.get("tool_name"):
                continue
            counts = Counter(bench.tokens(text))
            if not counts:
                continue
            self.entries.append(dict(
                rowid=rowid, id=mid or f"disc-row-{rowid}",
                session_id=sid or "", source=source or "", role=role,
                ts=(ts or "")[:19], day=(ts or "")[:10], text=text,
                counts=counts, dl=sum(counts.values()),
            ))
        self.n = len(self.entries)
        self.avgdl = (
            sum(e["dl"] for e in self.entries) / self.n if self.n else 0.0
        )

    def top(self, day, question, prev, limit=3, q_tokens=128, ctx_tokens=32,
            before_ts=None):
        if self.n == 0:
            return []
        qset = set(bench.tokens(question or "")[:q_tokens])
        ctx = ce.mask_ids(ce.tail_text(prev or "", 300))
        qset |= set(bench.tokens(ctx)[:ctx_tokens])
        if not qset:
            return []
        cutoff = (before_ts or "")[:19]
        eligible = [
            e for e in self.entries
            if e["ts"] and (
                e["ts"] < cutoff if cutoff
                else (e["day"] and e["day"] < day)
            )
        ]
        if not eligible:
            return []
        df = Counter()
        for e in eligible:
            for w in qset & e["counts"].keys():
                df[w] += 1
        n = len(eligible)
        avg = self.avgdl or 1.0
        scored = []
        for e in eligible:
            norm = 1.2 * (0.25 + 0.75 * e["dl"] / avg)
            score = 0.0
            for w in sorted(qset & e["counts"].keys()):
                idf = math.log(1 + (n - df[w] + 0.5) / (df[w] + 0.5))
                score += idf * e["counts"][w] * 2.2 / (e["counts"][w] + norm)
            if score > 0:
                scored.append((score, e))
        scored.sort(key=lambda x: (-x[0], x[1]["rowid"]))
        out = []
        for i, (_score, e) in enumerate(scored[:limit], 1):
            out.append(dict(
                candidate_id=f"d{i}",
                type="discussion",
                entity_id=e["id"],
                title=f"[{e['source']}] {e['text'][:80]}",
                date=e["day"],
                status=e["source"],
                snippet=rp._snippet(e["text"], ""),
            ))
        return out

    def recent(self, day, sources=None, limit=3, exclude=None, before_ts=None):
        """Most recent assistant prose before a date or exact timestamp.

        ``before_ts`` is the exact time-frozen cutoff for a question.  It
        includes earlier messages from the same day while excluding messages
        at or after the question.  Without it, fall back to the older
        day-exclusive behavior used by the benchmark.
        """
        if not sources:
            return []
        excluded = set(exclude or [])
        cutoff = (before_ts or "")[:19]
        eligible = [
            e for e in self.entries
            if e["ts"] and (
                e["ts"] < cutoff if cutoff
                else (e["day"] and e["day"] < day)
            )
            and e["source"] in sources and e["id"] not in excluded
        ]
        eligible.sort(key=lambda e: (e["ts"], e["rowid"]), reverse=True)
        out = []
        for i, e in enumerate(eligible[:limit], 1):
            out.append(dict(
                candidate_id=f"r{i}",
                type="discussion_recent",
                entity_id=e["id"],
                title=f"[{e['source']}] {e['text'][:80]}",
                date=e["day"],
                status=e["source"],
                snippet=rp._snippet(e["text"], ""),
            ))
        return out


def _strictly_before(ts, cutoff):
    """True only when a timestamp is provably before the cutoff.

    Date-only values on the cutoff day are treated as unknown and excluded,
    because they may represent a later update on that day.
    """
    text = (ts or "").strip()
    cut = (cutoff or "").strip()[:19]
    if not text or not cut:
        return False
    if len(text) <= 10:
        return text[:10] < cut[:10]
    return text[:19] < cut


def _snapshot_row_safe(created_at, updated_at, cutoff):
    if not _strictly_before(created_at, cutoff):
        return False
    updated = (updated_at or "").strip() or created_at
    return _strictly_before(updated, cutoff)


def live_state_candidate(db, before_ts, limit=5):
    """Build a time-safe snapshot from the current AIPMC DB only.

    Only rows whose created_at and updated_at are provably before the cutoff
    are included.  Rows modified later are omitted rather than displaying
    their current (future) status.  This is intentionally conservative: it is
    a lower bound on the state at question time, not a full historical
    reconstruction.
    """
    cut = (before_ts or "")[:19]
    if not cut:
        return None

    open_statuses = {"todo", "in_progress", "blocked", "paused"}
    tasks = []
    for tid, title, status, priority, created, updated in db.execute(
        """SELECT id,title,status,priority,created_at,updated_at
           FROM tasks"""
    ):
        if status in open_statuses and _snapshot_row_safe(created, updated, cut):
            tasks.append((tid, title or tid, status, priority or "", updated or created))
    prio_rank = {"P0": 0, "P1": 1, "P2": 2, "P3": 3}
    tasks.sort(key=lambda x: x[4], reverse=True)
    tasks.sort(key=lambda x: (prio_rank.get(x[3], 9), x[2] != "blocked"))

    bugs = []
    for bid, title, status, severity, created, updated in db.execute(
        """SELECT id,title,status,severity,created_at,updated_at
           FROM bugs"""
    ):
        if status not in ("resolved", "closed", "deleted", "wontfix") and _snapshot_row_safe(
            created, updated, cut
        ):
            bugs.append((bid, title or bid, status, severity or "", updated or created))
    sev_rank = {"critical": 0, "major": 1, "minor": 2}
    bugs.sort(key=lambda x: x[4], reverse=True)
    bugs.sort(key=lambda x: sev_rank.get(x[3], 9))

    commits = []
    for cid, title, created, updated in db.execute(
        """SELECT id,title,created_at,updated_at FROM commits"""
    ):
        # A commit's creation is a point-in-time event.  Its later review/test
        # fields may have changed, but the id/title/created_at event itself is
        # safe to include; mutable review status is deliberately not shown.
        if _strictly_before(created, cut):
            commits.append((cid, title or cid, created))
    commits.sort(key=lambda x: x[2], reverse=True)
    commits = commits[:3]

    if not tasks and not bugs and not commits:
        return None

    def _short_title(text, n):
        return " ".join((text or "").split())[:n]

    parts = [f"time-safe DB snapshot @ {cut} (rows modified later excluded)."]
    parts.append(f"Unfinished tasks {len(tasks)}:")
    if tasks:
        parts.append("; ".join(
            f"{p or '-'} {tid} {_short_title(title, 44)}"
            for tid, title, _status, p, _upd in tasks[:limit]
        ))
    else:
        parts.append("none")
    parts.append(f"Open bugs {len(bugs)}:")
    if bugs:
        parts.append("; ".join(
            f"{sev or '-'} {bid} {_short_title(title, 44)}"
            for bid, title, _status, sev, _upd in bugs[:3]
        ))
    else:
        parts.append("none")
    parts.append("Recent commits created before cutoff (mutable status omitted):")
    if commits:
        parts.append("; ".join(
            f"{cid} {_short_title(title, 44)}" for cid, title, _created in commits
        ))
    else:
        parts.append("none")
    return dict(
        candidate_id="l1",
        type="live_state",
        entity_id=f"live-state-{cut.replace(':', '').replace('-', '')}",
        title=f"DB live snapshot before {cut}",
        date=cut[:10],
        status="time-safe",
        snippet=" ".join(parts)[:900],
    )


def select_missing_cases(review, key, labels, project="AIPMC"):
    selected = []
    for cid, label in labels.items():
        case = review.get(cid)
        if not case or case.get("project") != project:
            continue
        if label.get("need") not in ("requested", "check"):
            continue
        if not label.get("missing_evidence"):
            continue
        selected.append(cid)
    return sorted(selected)


def trim_candidates(candidates, top_c=5, top_d=3):
    out = []
    for c in candidates:
        cid = c.get("candidate_id", "")
        if cid.startswith("c") and cid[1:].isdigit() and int(cid[1:]) <= top_c:
            out.append(c)
        elif cid.startswith("d") and cid[1:].isdigit() and int(cid[1:]) <= top_d:
            out.append(c)
    return out


def _read_jsonl(path):
    return [json.loads(line) for line in Path(path).read_text(encoding="utf-8").splitlines()
            if line.strip()]


def build_pack(review_path, key_path, labels_path, db_path, project="AIPMC",
               limit=None, include_discussions=False, case_ids=None,
               top_c=5, top_d=3, recent_source=False, recent_limit=3,
               live_state=False):
    review_rows = _read_jsonl(review_path)
    key_rows = _read_jsonl(key_path)
    label_rows = _read_jsonl(labels_path)
    review = {r["case_id"]: r for r in review_rows}
    key = {r["case_id"]: r for r in key_rows}
    labels = {r["case_id"]: r for r in label_rows}
    selected = select_missing_cases(review, key, labels, project)
    if case_ids:
        wanted = set(case_ids)
        selected = [cid for cid in selected if cid in wanted]
    if limit:
        selected = selected[:limit]
    db = ce.open_ro(Path(db_path))
    didx = DiscussionIndex(db) if include_discussions else None
    try:
        public, out_key = [], []
        for cid in selected:
            r = review[cid]
            k = key[cid]
            row = db.execute(
                "SELECT created_at FROM discussion_log WHERE rowid = ?", (k["row"],)
            ).fetchone()
            if not row:
                continue
            before_ts = (row[0] or "")[:19]
            day = before_ts[:10]
            if not day:
                continue
            candidates = top_candidates_v2(
                db, r.get("question", ""), r.get("previous_assistant", ""), day,
                limit=top_c,
            )
            if didx is not None:
                candidates += didx.top(
                    day, r.get("question", ""), r.get("previous_assistant", ""),
                    limit=top_d, before_ts=before_ts,
                )
            candidates = trim_candidates(candidates, top_c, top_d)
            if didx is not None and recent_source:
                sources = preferred_sources(r.get("question", ""))
                candidates += didx.recent(
                    day, sources=sources, limit=recent_limit,
                    exclude={c["entity_id"] for c in candidates},
                    before_ts=before_ts,
                )
            if live_state:
                state_candidate = live_state_candidate(db, before_ts)
                if state_candidate:
                    candidates.append(state_candidate)
            public.append(dict(
                case_id=cid,
                project=project,
                question=r.get("question", ""),
                previous_assistant=r.get("previous_assistant", ""),
                candidates=candidates,
            ))
            out_key.append(dict(
                case_id=cid,
                project=project,
                row=k["row"],
                group=k.get("group"),
                source=k.get("source"),
                kinds=k.get("kinds", []),
                weak_targets=k.get("weak_targets", []),
                candidate_entity_ids=[x["entity_id"] for x in candidates],
                v1_need=labels[cid].get("need"),
                v1_missing_evidence=labels[cid].get("missing_evidence"),
            ))
    finally:
        db.close()
    return public, out_key


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--review", type=Path, required=True)
    parser.add_argument("--key", type=Path, required=True)
    parser.add_argument("--labels", type=Path, required=True)
    parser.add_argument("--db", type=Path, required=True)
    parser.add_argument("--project", default="AIPMC")
    parser.add_argument("--out-dir", type=Path, required=True)
    parser.add_argument("--limit", type=int, default=None)
    parser.add_argument("--include-discussions", action="store_true")
    parser.add_argument("--case-ids", default="",
                        help="comma-separated review case IDs")
    parser.add_argument("--top-c", type=int, default=5,
                        help="number of general candidates (c1..cN)")
    parser.add_argument("--top-d", type=int, default=3,
                        help="number of discussion candidates (d1..dN)")
    parser.add_argument("--recent-source", action="store_true",
                        help="append recent source-aware discussion candidates (r1..rN)")
    parser.add_argument("--recent-limit", type=int, default=3)
    parser.add_argument("--live-state", action="store_true",
                        help="append one time-safe DB snapshot candidate (l1)")
    args = parser.parse_args(argv)
    public, key = build_pack(
        args.review, args.key, args.labels, args.db, args.project, args.limit,
        include_discussions=args.include_discussions,
        case_ids=[x for x in args.case_ids.split(",") if x],
        top_c=args.top_c, top_d=args.top_d,
        recent_source=args.recent_source, recent_limit=args.recent_limit,
        live_state=args.live_state,
    )
    args.out_dir.mkdir(parents=True, exist_ok=True)
    (args.out_dir / "review-v2.jsonl").write_text(
        "".join(json.dumps(x, ensure_ascii=False, sort_keys=True) + "\n" for x in public),
        encoding="utf-8",
    )
    (args.out_dir / "key-v2.jsonl").write_text(
        "".join(json.dumps(x, ensure_ascii=False, sort_keys=True) + "\n" for x in key),
        encoding="utf-8",
    )
    types = {}
    for x in public:
        for c in x["candidates"]:
            types[c["type"]] = types.get(c["type"], 0) + 1
    meta = dict(
        project=args.project, cases=len(public),
        candidate_types=types,
        include_discussions=args.include_discussions,
        top_c=args.top_c, top_d=args.top_d,
        recent_source=args.recent_source,
        live_state=args.live_state,
        note="v2 pilot adds bugs, commits, session summaries, and optionally discussions",
    )
    (args.out_dir / "meta-v2.json").write_text(
        json.dumps(meta, ensure_ascii=False, indent=2) + "\n", encoding="utf-8"
    )
    print(json.dumps(meta, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
