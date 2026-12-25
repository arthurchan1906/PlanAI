"""Cold-window probe (2026-12-25, exploratory follow-up to README/POLICY/ROUTING).

For compatibility, ``is_hot`` means cross-hot: the target was mentioned by
another session within 7 days.  ``is_strict_hot`` means any session (including
the question's own session) mentioned it within 7 days.  A window that is only
same-session-hot is reported separately as ``warm``; ``strict cold`` means no
session mentioned the target in the 7-day window.

Reports BM25/symbol/file/fusion hits on cross-hot, cross-cold, warm and
strict-cold groups, and a control experiment that appends the previous
assistant turn (or the previous user turn) to the query.

No model, read-only. Usage:
  python3 -B cold.py EncryptDrive <pmai.db> [--offline]
  python3 -B cold.py AIPMC <pmai.db>
"""
import argparse
import json
import re
import sqlite3
import sys
from collections import defaultdict
from datetime import datetime
from pathlib import Path

import bench

TOOL_PREF = ('🔧', '📡', '👁', '📝', '🔍', '🆕', '🛠', '📋', '📂', '🗑', '💭', '🌐', '❓', '🤖')


def rows_for(db, end):
    return list(db.execute("""
        SELECT rowid,session_id,source,created_at,role,content,metadata FROM discussion_log
        WHERE created_at >= '2026-07-01' AND created_at < ? AND session_id <> ''
        AND content <> '' AND source IN (?,?) ORDER BY created_at,rowid""", (end, *bench.SOURCES)))


def prev_turns(rows):
    """Map user-rowid -> (previous assistant prose, previous user message)."""
    pa, pu = {}, {}
    last_a, last_u = defaultdict(str), defaultdict(str)
    for rid, sid, src, ts, role, msg, meta in rows:
        key = (src, sid)
        if role == 'user':
            pa[rid], pu[rid] = last_a[key], last_u[key]
            last_u[key] = msg
        elif role == 'assistant' and not (msg or '').startswith(TOOL_PREF):
            try:
                m = json.loads(meta or '{}')
                tool = m.get('tool_name') if isinstance(m, dict) else None
            except ValueError:
                tool = None
            if not tool:
                last_a[key] = msg
    return pa, pu


def _recent_within_7d(w, timestamps, targets):
    return any(
        t in timestamps
        and 0 < (w['start'] - datetime.fromisoformat(timestamps[t])).total_seconds() <= 7 * 86400
        for t in targets
    )


def is_cross_hot(c, w):
    """Target mentioned by another session within 7 days before the question."""
    return _recent_within_7d(w, w['cross'], c['targets'])


def is_strict_hot(c, w):
    """Target mentioned by any session (same or other) within 7 days."""
    return _recent_within_7d(w, w['history'], c['targets'])


def is_hot(c, w):
    """Backward-compatible alias for cross-hot (used by frozen v1 packs)."""
    return is_cross_hot(c, w)


def is_warm(c, w):
    """Same-session-only recent mention: strict-hot but not cross-hot."""
    return is_strict_hot(c, w) and not is_cross_hot(c, w)


def probe(dbpath, project, offline):
    path = Path(dbpath).resolve()
    db = sqlite3.connect(path.as_uri() + '?mode=ro' + ('&immutable=1' if offline else ''), uri=True)
    db.text_factory = lambda b: b.decode('utf-8', 'replace')
    db.execute('BEGIN')
    try:
        docs, edges, cases, pending, end, cutoff = bench.prepare(db, project, 'decision')
        rows = rows_for(db, end)
        d_cases = cases
        docs_t, edges_t, cases_t, _, _, _ = bench.prepare(db, project, 'task')
    finally:
        db.close()
    pa, pu = prev_turns(rows)
    byrow = {}
    for kind, ref_kind in (('decision', 'decision'), ('task', 'task')):
        ref = re.compile(bench.REF.pattern.replace('decision-', ref_kind + '-'), re.I)
        for c in bench.windows(rows, ref, None):
            byrow[(kind, c['rid'])] = c

    for kind, d, e, cs in (('decision', docs, edges, d_cases), ('task', docs_t, edges_t, cases_t)):
        methods = ['bm25', 'symbols', 'files', 'code', 'fusion', 'fts']
        if kind == 'decision':
            methods.append('graph')
        cold = defaultdict(list)
        hot = defaultdict(list)
        warm = defaultdict(list)
        strict_cold = defaultdict(list)
        ctrl = defaultdict(lambda: defaultdict(list))
        leak = 0
        for c in cs:
            w = byrow[(kind, c['rid'])]
            pool = bench.corpus(d, e, c['day'])
            tg = c['targets']
            cross_hot = is_cross_hot(c, w)
            any_hot = is_strict_hot(c, w)
            cat = 'hot' if cross_hot else 'cold'
            ranks = bench.rank(pool, c['question'], c['early'])
            if kind == 'task':
                ranks.pop('graph', None)
            for m in methods:
                r = bench.first_hit(ranks[m], tg)
                (hot if cat == 'hot' else cold)[m].append(r)
                if any_hot and not cross_hot:
                    warm[m].append(r)
                if not any_hot:
                    strict_cold[m].append(r)
            prev_a = (pa.get(c['rid']) or '').strip()[-300:]
            prev_u = (pu.get(c['rid']) or '').strip()[-300:]
            if not any_hot and any(t in prev_a for t in tg):
                leak += 1
            for name, q in (('q', c['question']),
                            ('q+asst', c['question'] + '\n' + prev_a),
                            ('q+user', c['question'] + '\n' + prev_u)):
                r = bench.first_hit(bench.rank(pool, q, c['early'])['bm25'], tg)
                ctrl[cat][name].append(r)
                if any_hot and not cross_hot:
                    ctrl['warm'][name].append(r)
                if not any_hot:
                    ctrl['strict_cold'][name].append(r)
        def hit5(xs):
            return f"{sum(0 < r <= 5 for r in xs)}/{len(xs)}"
        def mrr(xs):
            return round(sum(1 / r for r in xs if r) / max(1, len(xs)), 3)
        print(
            f'== {project} {kind}  cross_hot={len(next(iter(hot.values()), []))} '
            f'cross_cold={len(next(iter(cold.values()), []))} '
            f'warm={len(next(iter(warm.values()), []))} '
            f'strict_cold={len(next(iter(strict_cold.values()), []))}'
        )
        print('  cross_hot ', {m: hit5(hot[m]) for m in methods})
        print('  cross_cold', {m: hit5(cold[m]) for m in methods})
        print('  cross_cold MRR', {m: mrr(cold[m]) for m in methods})
        print('  warm ', {m: hit5(warm[m]) for m in methods})
        print('  strict_cold', {m: hit5(strict_cold[m]) for m in methods})
        print('  strict_cold MRR', {m: mrr(strict_cold[m]) for m in methods})
        print(f'  prev-turn control (bm25; strict-cold prev-asst contains target id: {leak}):')
        for cat in ('hot', 'cold', 'warm', 'strict_cold'):
            print(f'   {cat}', {k: (hit5(v), mrr(v)) for k, v in ctrl[cat].items()})


if __name__ == '__main__':
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument('project', choices=['AIPMC', 'EncryptDrive'])
    ap.add_argument('database', type=Path)
    ap.add_argument('--offline', action='store_true')
    a = ap.parse_args()
    probe(a.database, a.project, a.offline)
