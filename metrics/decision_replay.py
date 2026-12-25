"""Offline EncryptDrive pilot. Use a stationary SQLite snapshot, without WAL."""
import argparse
import math
import re
import sqlite3
from collections import Counter
from datetime import datetime
from pathlib import Path

REF = re.compile(r'decision-\d{8}-\d{6}-[a-f0-9]{6}')
SYMBOL = re.compile(r'\b[A-Za-z][A-Za-z0-9_]{6,}\b')
# These three examples informed the rules. Keep them out of the aggregate.
CONTROLS = {
    '2026-11-24T09:34:40': ('e69a44', False),
    '2026-11-24T10:17:31': ('e69a44', True),
    '2026-10-12T15:32:44': ('46698b', False),
}


def grams(s, n):
    return {run[i:i+n] for run in re.findall('[一-鿿]+', s)
            for i in range(len(run)-n+1)}


def symbols(s):
    return {x for x in SYMBOL.findall(s) if re.search('[a-z][A-Z]', x)}


def rank(docs, question, commands):
    words = grams(question, 2)
    triples = grams(question, 3)
    df = Counter(w for _, text, _ in docs.values() for w in text & words)
    freq = Counter(w for _, _, codes in docs.values() for w in codes)
    lexical, combined, suggested = {}, {}, set()
    for key, (title, text, codes) in docs.items():
        score = sum(math.log((1+len(docs))/df[w]) for w in sorted(words & text))
        score /= math.sqrt(max(1, len(text)))
        count = max((sum(freq[w] <= 3 for w in line & codes)
                     for line in commands), default=0)
        if score:
            lexical[key] = score
        if score or count:
            combined[key] = score + count
        if count >= 3 and triples & grams(title, 3):
            suggested.add(key)
    def ordered(scores):
        return sorted(scores, key=lambda k: (-scores[k], k))
    return ordered(lexical), ordered(combined), suggested


def replay(db, early=False):
    docs = {}
    for key, day, title, bg, body in db.execute(
            "SELECT id,date,title,background,decision_text FROM decisions WHERE status='accepted'"):
        text = ' '.join((title, bg or '', body or ''))
        docs[key] = (max(day[:10], datetime.strptime(key[9:17], '%Y%m%d').date().isoformat()),
                     (title, grams(text, 2), symbols(text)))
    def corpus(day):
        return {k: v for k, (created, v) in docs.items() if created < day}

    states, seen, controls, scores = {}, set(), {}, []
    frozen = set()
    for sid, src, ts, role, msg in db.execute("""
        SELECT session_id,source,created_at,role,content FROM discussion_log
        WHERE created_at >= '2026-09-01' AND created_at < '2026-12-16'
          AND session_id <> '' AND content <> '' ORDER BY created_at,rowid"""):
        session = (src, sid)
        if role == 'user':
            frozen.discard(session)
            states[session] = (datetime.fromisoformat(ts), msg, [])
            continue
        if session not in states:
            continue
        start, question, commands = states[session]
        if (datetime.fromisoformat(ts)-start).total_seconds() > 900:
            del states[session]
            continue
        if early and 'aipm_' in msg.lower():
            frozen.add(session)
        refs = set(REF.findall(msg))
        if refs:
            # Stop on first reference even when it appears in a tool response.
            del states[session]
            if (role != 'assistant' or msg.startswith(('🔧','📡','👁','📝'))
                    or REF.search(question) or ts[:10] in ('2026-11-24','2026-10-12')):
                continue
            pool = corpus(start.date().isoformat())
            targets = {k for k in refs & pool.keys() if k[-6:] not in question
                       and (session, k) not in seen}
            if not targets:
                continue
            seen.update((session, k) for k in targets)
            a, b, tips = rank(pool, question, commands)
            scores.append((session, targets, a, b, tips, bool(commands)))
        elif msg.startswith('🔧') and (not early or session not in frozen):
            commands.append(symbols(msg.splitlines()[0]))
            if ts in CONTROLS:
                suffix, expected = CONTROLS[ts]
                pool = corpus(ts[:10])
                key, = [k for k in pool if k.endswith(suffix)]
                a, b, tips = rank(pool, question, commands[-1:])
                controls[ts] = (key in tips, expected)
                print(ts, suffix, 'ranks', *[x.index(key)+1 if key in x else '-' for x in (a,b)],
                      'suggest', key in tips, 'expected', expected)
    if not early and controls.keys() != CONTROLS.keys():
        raise ValueError('Missing EncryptDrive control windows')
    print('windows', len(scores), 'sessions', len({s[0] for s in scores}),
          'decisions', len(set().union(*(s[1] for s in scores))))
    for name, rows in [('all', scores), ('with commands', [s for s in scores if s[-1]])]:
        print(name, len(rows), 'windows with any suggestion', sum(bool(s[4]) for s in rows))
        pairs = [(bool(s[1].intersection(s[2][:5])), bool(s[1].intersection(s[3][:5]))) for s in rows]
        print('top5 gained/lost', pairs.count((False,True)), pairs.count((True,False)))
        for i, label in [(2,'text'), (3,'text+symbols')]:
            ranks = [next((j for j,k in enumerate(s[i],1) if k in s[1]), 0) for s in rows]
            print(label, 'hits@1/5/10', [sum(0 < r <= n for r in ranks) for n in (1,5,10)],
                  'MRR', round(sum(1/r for r in ranks if r)/len(rows), 3) if rows else None)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('snapshot', type=Path)
    path = parser.parse_args().snapshot.resolve(strict=True)
    if any(Path(str(path)+s).exists() for s in ('-wal','-journal')):
        parser.error('Use an offline snapshot without a WAL or journal')
    conn = sqlite3.connect(path.as_uri()+'?mode=ro&immutable=1', uri=True)
    conn.text_factory = lambda raw: raw.decode('utf-8', errors='replace')
    try:
        print('Before first reference')
        replay(conn)
        print('Freeze command features at first aipm_ marker')
        replay(conn, early=True)
    finally:
        conn.close()
