"""Compare pre-request retrieval policies using fixed weak labels from bench."""
import argparse
from datetime import datetime
import json
from pathlib import Path
import re

import bench

REF = bench.REF
HOURS = (1, 24, 72, 168, 720)
INTENT_RULES = (
    ('handoff', r'接手|交接|(?:查看|看下|看看|看一下|了解|读取|同步).{0,20}(?:claude|codex|另一|昨天|上次)'),
    ('review', r'审核|审查|评审|复核|检查|review'),
    ('fix', r'修复|报错|崩溃|失败|异常|无法|闪退|不生效|bug|仍然|还是不'),
    ('new', r'新增|增加|添加|新需求|新功能|新方案|设计一个'),
    ('resume', r'继续|下一步|接下来|进展|推进|上次|之前|此前|昨天|刚才|刚刚'),
)
# Predefined hypotheses. The first n positions come from recent history.
QUOTAS = dict(handoff=4, review=3, fix=2, new=1, resume=4, other=3)


def intent(question):
    for name, pattern in INTENT_RULES:
        if re.search(pattern, question[:300], re.I):
            return name
    return 'other'


def prose(role, text, meta):
    return (role == 'assistant' and not bench.tool_name(meta)
            and not text.lstrip().startswith(('🔧','📡','👁','📝','🔍','🆕','🛠','📋','📂','🗑','💭')))


def history_at(history, pool, now, hours):
    stamp = datetime.fromisoformat(now)
    keys = (k for k, t in history.items() if k in pool and
            0 < (stamp - datetime.fromisoformat(t)).total_seconds() <= hours * 3600)
    return sorted(keys, key=lambda k: (history[k], k), reverse=True)


def mix(recent, text, quota):
    return list(dict.fromkeys(recent[:quota] + text[:5] + recent[:5]))[:5]


def choose(data, names):
    dev = [x['ranks'] for x in data if x['group'] == 'dev']
    if not dev:
        return None
    return max(names, key=lambda name: (sum(0 < x[name] <= 5 for x in dev),
                                        sum(1/x[name] for x in dev if x[name])))


def replay(db, project, kind):
    docs, _, cases, _, _, cutoff = bench.prepare(db, project, kind, prose)
    out = []
    for c, group in zip(cases, bench.split(cases, cutoff)):
        pool = {k: t for k, (day, t) in docs.items() if day < c['day']}
        text = bench.bm25(pool, set(bench.tokens(c['question'])[:128]))
        tag = intent(c['question'])
        lists = {'bm25': text[:5]}
        for hours in HOURS:
            for key in ('history','cross','prose'):
                rec = history_at(c[key], pool, c['start'].isoformat(), hours)[:5]
                lists[f'{key}_{hours}'] = rec
                if key == 'history':
                    for quota in range(1,6):
                        lists[f'mix_{hours}_{quota}'] = mix(rec, text, quota)
                    lists[f'intent_{hours}'] = mix(rec, text, QUOTAS[tag])
        out.append(dict(row=c['rid'], group=group, intent=tag,
                        ranks={k:bench.first_hit(v,c['targets']) for k,v in lists.items()},
                        sizes={k:len(v) for k,v in lists.items()}))
    return dict(project=project, kind=kind, cases=out)


def shared(docs, history, now, question):
    pool = {k:text for k,(day,text) in docs.items() if day < now[:10]}
    rec = history_at(history,pool,now,168)
    text = bench.bm25(pool,set(bench.tokens(question)[:128]))
    tasks = [k for k in rec if k.startswith('task-')]
    decisions = [k for k in rec if k.startswith('decision-')]
    task_first = mix(tasks, decisions, 3)
    return dict(recent=rec[:5], bm25=text[:5], fill=mix(rec,text,5),
                four=mix(rec,text,4), task_first=mix(task_first,text,5))


def pooled(db, project, kind=None):
    docs, labels = {}, {}
    for typ in ('decision','task'):
        corpus, _, cases, _, end, _ = bench.prepare(db, project, typ)
        docs.update(corpus)
        for case in cases:
            labels.setdefault(case['rid'], {})[typ] = case['targets']
    ref = re.compile(REF.pattern.replace('decision-', '(?:decision|task)-'),re.I)
    history, result = {}, []
    for rid, ts, role, msg in db.execute("""
        SELECT rowid,created_at,role,content FROM discussion_log
        WHERE created_at >= '2026-07-01' AND created_at < ? AND session_id <> ''
        AND content <> '' AND source IN (?,?) ORDER BY created_at,rowid""", (end,*bench.SOURCES)):
        if role != 'user':
            history.update({k:ts[:19] for k in ref.findall(msg.lower())})
        elif rid in labels:
            ranks = shared(docs,history,ts[:19],msg)
            result.append(dict(row=rid, intent=intent(msg),
                               ranks={t:{m:bench.first_hit(ids,targets) for m,ids in ranks.items()}
                                      for t,targets in labels[rid].items()},
                               sizes={m:len(ids) for m,ids in ranks.items()}))
    return dict(project=project, cases=result)


def summary(rows, name, baseline='history_168'):
    pairs = [(r['ranks'][baseline], r['ranks'][name]) for r in rows]
    n = len(rows)
    return dict(n=n, hits=sum(bool(y) for x,y in pairs), top1=sum(y == 1 for x,y in pairs),
                gain=sum(not x and bool(y) for x,y in pairs),
                loss=sum(bool(x) and not y for x,y in pairs),
                mrr5=round(sum(1/y for x,y in pairs if y)/n,4) if n else None,
                slots=sum(r['sizes'][name] for r in rows))


def load_verified():
    root = Path(__file__).resolve().parent
    for project in ('AIPMC','EncryptDrive','SecurityMailQt'):
        reports = json.loads((root/'policies'/(project+'.json')).read_text())
        if [r['kind'] for r in reports] != ['decision','task']:
            raise ValueError(project)
        for report in reports:
            kind = report['kind']
            previous = json.loads((root/'reports'/f'{project}-{kind}.json').read_text())
            if report['project'] != project or len(report['cases']) != len(previous['cases']):
                raise ValueError((project,kind))
            for item, old in zip(report['cases'],previous['cases']):
                if (old['row'],old['group']) != (item['row'],item['group']):
                    raise ValueError('sample drift')
                for cur,prior in [('history_168','recent'), ('cross_168','cross'), ('bm25','bm25')]:
                    rank = old['early'][prior]
                    if item['ranks'][cur] != (rank if rank <= 5 else 0):
                        raise ValueError((project,kind,item['row'],cur))
                yield dict(item, kind=kind, project=project)


def load_shared():
    root = Path(__file__).resolve().parent / 'policies'
    expected = {(r['project'],r['row'],r['kind']) for r in load_verified()}
    cases = []
    for project in ('AIPMC','EncryptDrive','SecurityMailQt'):
        data = json.loads((root/(project+'-shared.json')).read_text())
        if data['project'] != project:
            raise ValueError('wrong project')
        for item in data['cases']:
            for kind in item['ranks']:
                expected.remove((project,item['row'],kind))
            cases.append(dict(item,project=project))
    if expected:
        raise ValueError('missing pooled labels')
    return cases


def pooled_summary(cases):
    result = {}
    for kind in ('any','decision','task'):
        rows = []
        for item in cases:
            if kind != 'any' and kind not in item['ranks']:
                continue
            ranks = item['ranks'].get(kind)
            if kind == 'any':
                ranks = {m:min((r[m] for r in item['ranks'].values() if r[m]),default=0)
                         for m in item['sizes']}
            rows.append(dict(item,ranks=ranks))
        result[kind] = {name:summary(rows,name,'recent') for name in rows[0]['sizes']}
    return result


def analyze():
    cases = list(load_verified())
    results = {}
    for kind in ('decision','task'):
        rows = [r for r in cases if r['kind'] == kind]
        alternatives = [f'mix_{h}_{q}' for h in HOURS for q in range(1,6)]
        selected = choose(rows, alternatives)
        groups = {'all':rows}
        for group in ('dev','later','overlap'):
            groups[group] = [r for r in rows if r['group'] == group]
        for tag in QUOTAS:
            groups[tag] = [r for r in rows if r['intent'] == tag]
        for project in ('AIPMC','EncryptDrive','SecurityMailQt'):
            groups[project] = [r for r in rows if r['project'] == project]
        results[kind] = dict(selected=selected, groups={
            g:{name:summary(part,name) for name in rows[0]['ranks']}
            for g,part in groups.items() if part})
    return results


if __name__ == '__main__':
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('project', choices=['AIPMC','EncryptDrive','SecurityMailQt'])
    p.add_argument('database', type=Path)
    p.add_argument('--offline', action='store_true')
    p.add_argument('--pooled', action='store_true')
    args = p.parse_args()
    if args.pooled:
        print(json.dumps(bench.evaluate(args.database, args.project, args.offline, runner=pooled),
                         sort_keys=True))
        raise SystemExit
    print(json.dumps([bench.evaluate(args.database, args.project, args.offline, k, replay)
                      for k in ('decision', 'task')], sort_keys=True))
