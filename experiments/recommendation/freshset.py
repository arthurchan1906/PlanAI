"""Additional held-out sessions. No training or threshold tuning on these rows."""
import hashlib
import json
import re
from collections import Counter
import routing as r

ROOT = r.ROOT


def group_key(text):
    return hashlib.sha256(' '.join(text.split()).casefold().encode()).hexdigest()[:20]


def sample(items, blocked, seen, limit=24):
    eligible = []
    for i, text in items:
        text = ' '.join(text.split())
        key = group_key(text)
        if (i in blocked or key in seen or not 8 <= len(text) <= 240
                or text.startswith(('<', '[', '{', '---'))
                or re.search(r'密码|凭据|密钥|私钥|password|token|secret|ssh |https?://|@|api.key|/Users/',text,re.I)):
            continue
        eligible.append((key,i))
        seen.add(key)
    return [i for key,i in sorted(eligible)[:limit]]


def draw(db,project):
    seen=set()
    for p in r.PROJECTS:
        feats=json.loads((ROOT/'intent'/(p+'.json')).read_text())
        seen.update(x['group'] for x in feats.values())
    blocked={i for p,i in r.labels() if p==project}
    for file in (ROOT/'reports').glob(project+'-*.json'):
        blocked.update(x['row'] for x in json.loads(file.read_text())['cases'])
    sessions = {s for i,s in db.execute("SELECT rowid,session_id FROM discussion_log WHERE role='user'")
                if i in blocked}
    rows = db.execute("""SELECT rowid,content,session_id FROM discussion_log
        WHERE source IN ('claude-code','codex-cli') AND role='user'
          AND created_at >= '2026-07-01' AND created_at < '2026-12-16'
          AND substr(created_at,1,10) NOT IN ('2026-11-24','2026-10-12')
          AND session_id <> '' AND content <> '' ORDER BY rowid""")
    return sample(((i,x) for i,x,s in rows if s not in sessions),blocked,seen)


def fresh_labels():
    labels = {}
    for line in (ROOT/'intent/fresh.txt').read_text(encoding='utf8').splitlines():
        if not line or line.startswith('#'):
            continue
        p,t,a,*ids=line.split()
        for i in ids:
            if (p,int(i)) in labels or a not in (*r.ACTIONS,'unsure'):
                raise ValueError(line)
            labels[p,int(i)]=a
    return labels


def export(project,db):
    ids = draw(db,project)
    actions={i:a for (p,i),a in fresh_labels().items() if project==p}
    if set(ids)!=set(actions):
        raise ValueError('changed sample')
    def read(i):
        return db.execute('SELECT content FROM discussion_log WHERE rowid=?',(i,)).fetchone()[0]
    return r.extract(read,actions)


def fresh_data():
    features=json.loads((ROOT/'intent/fresh.json').read_text())
    return [dict(features[p][str(i)],project=p,row=i,action=a)
            for (p,i),a in fresh_labels().items() if a!='unsure']


def evaluate():
    train = r.dataset()
    test = fresh_data()
    if {x['group'] for x in train} & {x['group'] for x in test}:
        raise ValueError('overlapping prompt')
    actual = [x['action'] for x in test]
    guesses = dict(rule=[r.rule(dict(zip(r.CUES,map(int,x['bits'])))) for x in test],
                   logistic=r.classify(train,test))
    return dict(scores={k:r.measure(actual,v) for k,v in guesses.items()},
                rows=[dict(row=x['row'],project=x['project'],action=x['action'],
                           **{k:v[i] for k,v in guesses.items()}) for i,x in enumerate(test)])


if __name__ == '__main__':
    print(json.dumps(evaluate(),indent=2,sort_keys=True))
