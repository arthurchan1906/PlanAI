"""Replay SecurityMailQt INJECT details. Run from the project root on Windows."""
import collections
import json
import pathlib
import re
import sqlite3

db = sqlite3.connect('file:.pmai/data/pmai.db?mode=ro', uri=True)
log = pathlib.Path.home() / '.aipmc/logs/aipmc.log'
day = '2026-12-24'
cuts = {}
for line in log.read_text(encoding='utf8', errors='replace').splitlines():
    if not line.startswith('[' + day) or 'project=' + str(pathlib.Path.cwd()) + ' ' not in line:
        continue
    if 'reason=char_limit' in line:
        req = line.split(' req=')[1].split()[0]
        assert req not in cuts
        cuts[req] = list(map(int, re.findall(r':(\d+)', line.split('segments=')[1])))

def size(text):
    return len(text.encode())

def replay(s, cap=800, clean=False, compact=False, first=False, kept=None):
    n = size('\n[AIPM Context]')
    counts = {}
    order = ['fileAssoc', 'anchor', 'warnings', 'actionItems', 'goals']
    if first:
        order[2:4] = ['actionItems', 'warnings']
    for k in order:
        lines = s[k] or []
        if clean and k == 'warnings':
            lines = [x for x in lines if 'apply_patch=' not in x]
        if compact and k == 'actionItems':
            lines = [x.split('\n')[0] for x in lines]
        head = dict(fileAssoc='\n[文件关联]', anchor='\n[当前进行任务]', warnings='', actionItems='\n⚠️ 待处理:', goals='\n最近的 session:\n')[k]
        counts[k] = 0
        if not lines or n + size(head) > cap:
            continue
        n += size(head)
        used = 0
        budget = dict(fileAssoc=min(200+30*len(lines),500), anchor=180).get(k,cap)
        for x in lines:
            length = size(x) + (3 if k == 'goals' else 1)
            if n + length <= cap and used + length <= budget:
                n += length
                used += length
                counts[k] += 1
                if kept is not None:
                    kept[k].append(x)
        if k in ('fileAssoc','anchor'):
            n += 1
    return n, [counts[k] for k in ['fileAssoc','anchor','warnings','actionItems','goals']]

rows = []
anchors = collections.Counter()
hits = 0
for req, chars, raw in db.execute('select req_id,chars,segments_json from inject_log where substr(ts,1,10)=?',(day,)):
    s = json.loads(raw)
    assert not s['guidelines']
    keep = collections.defaultdict(list)
    n, got = replay(s, kept=keep)
    anchors.update(x.split()[1] for x in keep['anchor'])
    hits += any('apply_patch=' in x for x in keep['warnings'])
    diff = [len(s[k] or [])-v for k,v in zip(['fileAssoc','anchor','warnings','actionItems','goals'],got)]
    fc,w,a,g,guide = cuts[req]
    rows.append((s,n==chars,[diff[j] for j in (0,2,3,4)]==[fc,w,a,g] and guide==0))
print('rows, bytes matched, cuts matched',len(rows),sum(x for _,x,_ in rows),sum(x for _,_,x in rows))
assert len(rows)==len(cuts)==655 and all(b and c for _,b,c in rows)
print('patch hits, anchors',hits,anchors)
print('columns: fileAssoc, anchor, warnings, actionItems, goals (rows with content, items)')
for opt in [{},dict(clean=True),dict(compact=True),dict(first=True),dict(cap=1600),dict(cap=3200)]:
    result = [replay(s,**opt) for s,_,_ in rows]
    print(opt,round(sum(n for n,_ in result)/len(rows)),[(sum(x>0 for x in col),sum(col)) for col in zip(*(v for _,v in result))])


def resume(s):
    goal = s['goals'][0]
    line = goal.encode()[:104].decode(errors='ignore') + '…'
    return dict(s, warnings=[line]+[x for x in s['warnings'] if 'apply_patch=' not in x], goals=[])
print('short cue fits',sum(replay(dict(resume(s), warnings=resume(s)['warnings'][:1]))[1][2] for s,_,_ in rows))
print('short cues plus other warnings',sum(replay(resume(s))[1][2] for s,_,_ in rows))
