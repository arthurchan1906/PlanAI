"""Offline, question-only routing. Store cue bits, never discussion text."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import sqlite3
from collections import Counter

CUES = {
    'peer': r'claude|codex|另一个agent',
    'read': r'查阅|读取|查看|看下|看看|看一下|回顾|回忆|梳理|整理|了解|总结',
    'feedback': r'反馈|回应|意见|主张|建议|方案|进展|工作|分析|讨论|对话',
    'review': r'审核|review|评审|复核|检查|确认|challenge|验证|评估',
    'time': r'刚才|刚刚|最近|昨天|今天|上次|最后|此前|之前|以前|最新|前面',
    'past': r'昨天|上次|此前|之前|以前|前面|历史|过往|上一轮',
    'archive': r'aipm|简报|会议记录|聊天|讨论|决策|历史|工作进度|项目进度|任务记录',
    'resume': r'继续|接下来|后续|持续|推进|下一步|下一个阶段|接手|进度',
    'explicit': r'请|你可以|帮我|给我|我希望|需要你',
    'repeat': r'忘记|再次|上次|仍然|还是不|又出现|已经告诉|重复|强调|没解决',
    'issue': r'错误|问题|不对|无法|失败|报错|原因|修复|bug|不行|闪退',
    'change': r'调整|新增|添加|修改|改进|设计|实现|增加',
    'concrete': r'显示|点击|按钮|截图|弹出|图标|菜单|页面|界面',
    'impact': r'影响|兼容|对接|风险|遗漏|整体|完整性|业务|逻辑',
    'evidence': r'验证|数据|事实|证据|分析|推演|跟踪|调研|实验',
    'question': r'怎么|为何|什么|是否|有没|[?？]|如何|能不能|吗',
    'log': r'^\[|https?://|file:///|[a-z]+[A-Z][a-z]+:',
    'task': r'任务|task|commit|计划|阶段|工作',
}
ACTIONS = ('requested','check','quiet')


def features(text):
    text = ' '.join(text.split())
    view = text if len(text) <= 110 else text[:65]+' … '+text[-36:]
    return {name:int(bool(re.search(pattern,view,re.I))) for name,pattern in CUES.items()}


def extract(read, actions):
    result = {}
    for rid, action in actions.items():
        if action == 'exclude':
            continue
        text = ' '.join(read(rid).split())
        digest = hashlib.sha256(text.casefold().encode()).hexdigest()[:20]
        result[rid] = dict(group=digest, bits=''.join(map(str,features(text).values())))
    return result


def rule(f):
    if ((f['peer'] and (f['read'] or f['review'] or f['feedback']))
            or (f['read'] and (f['archive'] or f['past']))
            or (f['resume'] and f['past'] and f['task'])):
        return 'requested'
    if (f['resume'] or f['past'] or f['repeat'] or f['impact']
            or (f['review'] and f['time']) or (f['archive'] and f['evidence'])):
        return 'check'
    return 'quiet'


ROOT = Path(__file__).resolve().parent
PROJECTS = ('EncryptDrive','AIPMC','SecurityMailQt')


def labels():
    out = {}
    for line in (ROOT/'intent/labels.txt').read_text(encoding='utf8').splitlines():
        if not line or line.startswith('#'):
            continue
        project,topic,action,*ids = line.split()
        if action not in ACTIONS+('exclude','unsure'):
            raise ValueError(action)
        for i in ids:
            key = project,int(i)
            if key in out:
                raise ValueError(key)
            out[key] = topic,action
    expected = {(p,i) for p in PROJECTS for path in (ROOT/'reports').glob(p+'-*.json')
                for i in json.loads(path.read_text())['review']}
    if expected != set(out):
        raise ValueError(expected.symmetric_difference(out))
    return out


def partition(rows, project):
    test = [r for r in rows if r['project']==project]
    used = {r['group'] for r in test}
    train = []
    for r in rows:
        if r['group'] not in used:
            used.add(r['group'])
            train.append(r)
    return train,test


def measure(actual,pred):
    if len(actual)!=len(pred):
        raise ValueError('mismatched predictions')
    pairs = Counter(zip(actual,pred))
    matrix = {a:{b:pairs[a,b] for b in ACTIONS} for a in ACTIONS}
    f1 = {}
    for a in ACTIONS:
        n = actual.count(a)+pred.count(a)
        f1[a] = round(2*pairs[a,a]/n,4) if n else None
    valid = [x for x in f1.values() if x is not None]
    return dict(n=len(actual),correct=sum(pairs[a,a] for a in ACTIONS),
                macro_f1=round(sum(valid)/len(valid),4) if valid else None,
                f1=f1,matrix=matrix)


def export(project,path,offline=False):
    uri = path.resolve(strict=True).as_uri()+'?mode=ro'
    if offline:
        if any(Path(str(path)+s).exists() for s in ('-wal','-journal')):
            raise ValueError('Not a static snapshot')
        uri += '&immutable=1'
    actions = {i:a for (p,i),(_,a) in labels().items() if p==project}
    db = sqlite3.connect(uri,uri=True)
    try:
        db.execute('BEGIN')
        db.text_factory = lambda raw: raw.decode('utf8','replace')
        def read(i):
            return db.execute("SELECT content FROM discussion_log WHERE role='user' AND rowid=?",
                              (i,)).fetchone()[0]
        return extract(read, actions)
    finally:
        db.close()


def dataset():
    records = []
    tags = labels()
    for project in PROJECTS:
        rows = json.loads((ROOT/'intent'/(project+'.json')).read_text())
        wanted = {i for (p,i),(_,a) in tags.items() if p==project and a!='exclude'}
        if set(map(int,rows)) != wanted:
            raise ValueError('feature rows differ from labels')
        seen = {}
        for rid in sorted(wanted):
            topic,action = tags[project,rid]
            if action == 'unsure':
                continue
            x = rows[str(rid)]
            if len(x['bits'])!=len(CUES) or not set(x['bits']) <= {'0','1'}:
                raise ValueError('bad cue vector')
            if x['group'] in seen:
                if seen[x['group']]!=action:
                    raise ValueError('inconsistent duplicate')
                continue
            seen[x['group']] = action
            records.append(dict(x,project=project,row=rid,topic=topic,action=action))
    return records


def classify(train,test):
    from sklearn.linear_model import LogisticRegression
    model = LogisticRegression(class_weight='balanced', max_iter=500, random_state=0)
    def vector(item):
        return list(map(int,item['bits']))
    model.fit([vector(x) for x in train],[x['action'] for x in train])
    return model.predict([vector(x) for x in test]).tolist()


def evaluate():
    rows = dataset()
    results = []
    for project in PROJECTS:
        train,test = partition(rows,project)
        majority = Counter(x['action'] for x in train).most_common(1)[0][0]
        for row, pred in zip(test,classify(train,test)):
            bits = dict(zip(CUES,map(int,row['bits'])))
            results.append(dict(project=project,row=row['row'],action=row['action'],
                                majority=majority,rule=rule(bits),logistic=pred))
    report = {}
    for key in ('all',*PROJECTS,'implicit'):
        subset = [r for r in results if key=='all' or r['project']==key
                  or (key=='implicit' and r['action']!='requested')]
        report[key] = {m:measure([r['action'] for r in subset],[r[m] for r in subset])
                       for m in ('majority','rule','logistic')}
    return dict(scores=report,predictions=results)


if __name__=='__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--export', choices=PROJECTS)
    parser.add_argument('--database', type=Path)
    parser.add_argument('--offline', action='store_true')
    args = parser.parse_args()
    if args.export and not args.database:
        parser.error('--export requires --database')
    result = export(args.export,args.database,args.offline) if args.export else evaluate()
    print(json.dumps(result,sort_keys=True,indent=2))
