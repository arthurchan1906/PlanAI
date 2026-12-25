"""Offline retrieval benchmark. Python 3.9+, SQLite FTS5, no model or network."""
import argparse
from collections import Counter, defaultdict
from datetime import datetime
import hashlib
import json
import math
from pathlib import Path
import re
import sqlite3

REF = re.compile(r'decision-\d{8}-\d{6}-[0-9a-f]{6}', re.I)
SYMBOL = re.compile(r'\b[A-Za-z][A-Za-z0-9_]{5,}\b')
PATH = re.compile(r'[\w-]+\.(?:swift|go|py|cpp|hpp|h|ts|js|md|json)\b', re.I)
SOURCES = ('claude-code', 'codex-cli')


def tool_name(meta):
    try:
        value = json.loads(meta or '{}')
    except ValueError:
        return ''
    return str(value.get('tool_name') or '') if isinstance(value, dict) else ''


def windows(rows, ref=REF, history_filter=None):
    """Close a window on any target-type reference. No reference means unlabelled."""
    active, history, filtered = {}, {}, {}
    origins = defaultdict(dict)
    for rid, sid, src, ts, role, msg, meta in rows:
        session = (src, sid)
        now = datetime.fromisoformat(ts[:19])
        if role != 'user':
            for key in ref.findall(msg.lower()):
                history[key] = ts[:19]
                if history_filter and history_filter(role, msg, meta):
                    filtered[key] = ts[:19]
                origins[key][session] = ts[:19]
        state = active.get(session)
        if state and (role == 'user' or (now - state['start']).total_seconds() > 900):
            yield active.pop(session)
            state = None
        if role == 'user':
            if not ref.search(msg) and not msg.lstrip().startswith(('<', '[System')):
                cross = {k:max(t for s,t in by_session.items() if s != session)
                         for k,by_session in origins.items() if by_session.keys() - {session}}
                active[session] = dict(prose=filtered.copy(), cross=cross, rid=rid, start=now, session=session, day=ts[:10],
                                       history=history.copy(), question=msg, targets=set(), early='', late='', frozen=False)
            continue
        if not state:
            continue
        tool = tool_name(meta)
        if 'aipm_' in (tool + ' ' + msg).lower():
            state['frozen'] = True
        refs = set(ref.findall(msg.lower()))
        if refs:
            if role == 'assistant' and not tool and not msg.lstrip().startswith(
                    ('🔧','📡','👁','📝','🔍','🆕','🛠','📋','📂','🗑','💭')):
                prior = (state['question'] + '\n' + state['late']).lower()
                state['targets'] = {k for k in refs if k[-6:] not in prior}
            else:
                state['excluded'] = True
            yield active.pop(session)
        elif msg.startswith('🔧'):
            line = msg.splitlines()[0]
            state['late'] = (state['late'] + '\n' + line).strip()
            if not state['frozen']:
                state['early'] = state['late']
    yield from active.values()


def corpus(docs, edges, day):
    side = defaultdict(list)
    for key, available, text in edges:
        if available < day:
            side[key].append(text)
    return {k: (text, ' '.join(side[k])) for k, (date, text) in docs.items() if date < day}


def tokens(text):
    words = re.findall(r'[a-z0-9_]{2,}', text.lower())
    for run in re.findall('[一-鿿]+', text):
        words.extend(run[i:i+2] for i in range(len(run)-1))
    return words


def ordered(scores):
    return sorted((k for k in scores if scores[k] > 0), key=lambda k: (-scores[k], k))


def bm25(texts, query):
    counts = {k: Counter(tokens(text)) for k, text in texts.items()}
    df = Counter(w for words in counts.values() for w in words.keys())
    avg = sum(sum(c.values()) for c in counts.values()) / max(1,len(counts)) or 1
    scores = Counter()
    for key, words in counts.items():
        norm = 1.2*(.25+.75*sum(words.values())/avg)
        for w in sorted(query & words.keys()):
            idf = math.log(1 + (len(counts)-df[w]+.5)/(df[w]+.5))
            scores[key] += idf*words[w]*2.2/(words[w]+norm)
    return ordered(scores)


def fts(texts, query):
    if not query:
        return []
    db = sqlite3.connect(':memory:')
    try:
        db.execute('CREATE VIRTUAL TABLE idx USING fts5(id UNINDEXED, body)')
        db.executemany('INSERT INTO idx VALUES (?,?)', texts.items())
        expr = ' OR '.join('"' + word + '"*' for word in sorted(query))
        return [r[0] for r in db.execute(
            'SELECT id FROM idx WHERE idx MATCH ? ORDER BY rank,id', (expr,))]
    finally:
        db.close()


def rank(pool, question, commands):
    base = {k:t for k,(t,_) in pool.items()}
    side = {k:s for k,(_,s) in pool.items()}
    query = set(tokens(question)[:128])
    observed = question + '\n' + commands
    codes = {w for w in SYMBOL.findall(observed) if re.search('[a-z][A-Z]', w)}
    paths = set(PATH.findall(observed))
    symbols = {k: codes.intersection(SYMBOL.findall(t)) for k,t in base.items()}
    freq = Counter(w for ws in symbols.values() for w in ws)
    files = {k:len(paths.intersection(PATH.findall(base[k]+' '+side[k]))) for k in base}
    lists = dict(fts=fts(base,query), bm25=bm25(base,query),
                 symbols=ordered({k: sum(1/freq[w] for w in sorted(ws)) for k,ws in symbols.items()}),
                 files=ordered(files), graph=bm25(side,query))
    # Reciprocal rank fusion. Separate code signals from graph expansion.
    for name, channels in [('code', ('bm25','symbols','files')),
                           ('fusion', ('bm25','symbols','files','graph','fts'))]:
        score = Counter()
        for channel in channels:
            for i,key in enumerate(lists[channel][:20],1):
                score[key] += 1/(10+i)
        lists[name] = ordered(score)
    return lists


def recent(history, pool, now):
    start = datetime.fromisoformat(now)
    return sorted((k for k, t in history.items() if k in pool and
                   0 < (start - datetime.fromisoformat(t)).total_seconds() <= 7*86400),
                  key=lambda k: (history[k], k), reverse=True)


def split(cases, cutoff):
    dev = [c for c in cases if c['day'] < cutoff]
    sessions = {c['session'] for c in dev}
    topics = set().union(*(c['targets'] for c in dev))
    return ['dev' if c['day'] < cutoff else
            'overlap' if c['session'] in sessions or c['targets'] & topics else 'later'
            for c in cases]


def first_hit(ranking, targets):
    return next((i for i,k in enumerate(ranking,1) if k in targets), 0)


def metrics(ranks):
    return dict(n=len(ranks), hits=[sum(0 < r <= k for r in ranks) for k in (1,5,10)],
                mrr=round(sum(1/r for r in ranks if r)/len(ranks),4) if ranks else None)


def load_docs(db):
    docs, related, edges = {}, {}, []
    for key, day, title, bg, body in db.execute(
            "SELECT id,date,title,background,decision_text FROM decisions WHERE status='accepted'"):
        if day and REF.fullmatch(key):
            created = datetime.strptime(key[9:17], '%Y%m%d').date().isoformat()
            docs[key] = max(created, day[:10]), ' '.join((title or '', bg or '', body or '')).strip()
    for key, title, day in db.execute("""
        SELECT id,title,created_at FROM tasks UNION ALL
        SELECT id,title||' '||coalesce(files_json,''),created_at FROM commits"""):
        if day and title:
            related[key] = day[:10], title

    def connect(k, other, date):
        if k in docs and other in related and date:
            created, text = related[other]
            edges.append((k, max(date[:10], created), text))

    for src, dst, ts in db.execute('SELECT source_id,target_id,created_at FROM links'):
        connect(src, dst, ts)
        connect(dst, src, ts)
    for key, other, ts in db.execute("""
        SELECT a.entity_id,b.entity_id,max(a.added_at,b.added_at)
        FROM thread_items a JOIN thread_items b ON a.thread_id=b.thread_id
        WHERE a.entity_id LIKE 'decision-%'"""):
        connect(key, other, ts)
    return docs, sorted(set(edges))


def select(rows, docs, project, pending=None, ref=REF, history_filter=None):
    seen = set()
    for c in windows(rows, ref, history_filter):
        if project == 'EncryptDrive' and c['day'] in ('2026-10-12','2026-11-24'):
            continue
        if not c['targets']:
            if pending is not None and not c.get('excluded') and len(c['question']) >= 8:
                pending.append(c['rid'])
            continue
        c['targets'] = {k for k in c['targets'] if k in docs and docs[k][0] < c['day']
                        and (c['session'],k) not in seen}
        if c['targets']:
            seen.update((c['session'],k) for k in c['targets'])
            yield c


def token(value):
    return hashlib.sha256(str(value).encode()).hexdigest()[:16]


def prepare(db, project, kind, history_filter=None):
    ref = re.compile(REF.pattern.replace('decision-', kind+'-'), re.I)
    if kind == 'task':
        docs, edges = {}, []
        for key, title, ts in db.execute('SELECT id,title,created_at FROM tasks'):
            if ts and title and ref.fullmatch(key):
                created = datetime.strptime(key.split('-')[1], '%Y%m%d').date().isoformat()
                docs[key] = max(created, ts[:10]), title
    else:
        docs, edges = load_docs(db)
    end, cutoff = ('2026-12-25','2026-12-23') if project == 'SecurityMailQt' else ('2026-12-16','2026-10-01')
    rows = db.execute("""
        SELECT rowid,session_id,source,created_at,role,content,metadata FROM discussion_log
        WHERE created_at >= '2026-07-01' AND created_at < ? AND session_id <> ''
        AND content <> '' AND source IN (?,?) ORDER BY created_at,rowid""", (end, *SOURCES))
    pending = []
    cases = sorted(select(rows,docs,project,pending,ref,history_filter),key=lambda x:x['start'])
    return docs, edges, cases, pending, end, cutoff


def run(db, project, kind='decision'):
    docs, edges, cases, pending, end, cutoff = prepare(db, project, kind)
    manifest = []
    for c, group in zip(cases,split(cases,cutoff)):
        pool = corpus(docs,edges,c['day'])
        item = dict(row=c['rid'], group=group, session=token(c['session']),
                    targets=sorted(token(k) for k in c['targets']), candidates=len(pool))
        for phase in ('early','late'):
            ranks = rank(pool,c['question'],c[phase])
            if kind == 'task':
                del ranks['graph']
            ranks['recent'] = recent(c['history'],pool,c['start'].isoformat())
            ranks['cross'] = recent(c['cross'],pool,c['start'].isoformat())
            ranks['fallback'] = ranks['bm25'] or ranks['recent']
            item[phase] = {k:first_hit(v,c['targets']) for k,v in ranks.items()}
        manifest.append(item)
    stats = {}
    for group in ('all','dev','overlap','later'):
        subset = [x for x in manifest if group == 'all' or x['group'] == group]
        if not subset:
            continue
        stats[group] = {}
        for phase in ('early','late'):
            stats[group][phase] = {k:metrics([x[phase][k] for x in subset]) for k in subset[0][phase]}
    return dict(project=project, kind=kind, documents=len(docs), cutoff=cutoff, until=end,
                sessions=len({x['session'] for x in manifest}), stats=stats, cases=manifest,
                review=sorted(pending,key=lambda rid:token((project,rid)))[:40])


def evaluate(path, project, offline=False, kind='decision', runner=run):
    path = path.resolve(strict=True)
    uri = path.as_uri() + '?mode=ro'
    if offline:
        if any(Path(str(path)+s).exists() for s in ('-wal','-journal')):
            raise ValueError('Offline snapshots must have no WAL or journal')
        uri += '&immutable=1'
    db = sqlite3.connect(uri, uri=True)
    try:
        db.text_factory = lambda b: b.decode('utf-8', errors='replace')
        db.execute('BEGIN')
        return runner(db, project, kind)
    finally:
        db.close()


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('project', choices=['AIPMC','EncryptDrive','SecurityMailQt'])
    parser.add_argument('database', type=Path)
    parser.add_argument('--offline', action='store_true', help='Only for a stationary snapshot')
    parser.add_argument('--kind', choices=['task','decision'], default='decision')
    args = parser.parse_args()
    print(json.dumps(evaluate(args.database,args.project,args.offline,args.kind),sort_keys=True))
