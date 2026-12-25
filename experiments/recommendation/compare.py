"""Post-hoc sensitivity checks. No runtime intervention."""
from collections import Counter
import json
import re
from sklearn.neural_network import MLPClassifier
import routing as r
import freshset


def stop(text):
    # Only an explicit end-of-work phrase, without a follow-up assignment.
    prefix = re.match(r'^(?:好了|算了吧|好|[，。,.！! \n])*(?:工作到此为止|今天先到这里|今天先到这|到此为止)', text.strip())
    if not prefix:
        return False
    tail = text.strip()[prefix.end():]
    return not re.search(r'[?？]|请|帮我|整理|继续|总结|检查|提交|保存|记录|完成|然后|接下来|你再|先把|不要|别停', tail)


def predict(train, test, seed):
    model=MLPClassifier(hidden_layer_sizes=(8,),solver='lbfgs',max_iter=1000,
                        alpha=1.0,random_state=seed)
    def vectors(rows):
        return [list(map(int,x['bits'])) for x in rows]
    model.fit(vectors(train),[x['action'] for x in train])
    return model.predict(vectors(test)).tolist()


def evaluate():
    train=r.dataset()
    rows=freshset.fresh_data()
    y=[x['action'] for x in rows]
    raw=freshset.evaluate()['rows']
    estimates={m:[x[m] for x in raw] for m in ('rule','logistic')}
    runs=[predict(train,rows,seed) for seed in range(5)]
    estimates['mlp_vote']=[Counter(col).most_common(1)[0][0] for col in zip(*runs)]
    unique=list({x['group']:i for i,x in enumerate(rows)}.values())
    def score(indices, pred):
        return r.measure([y[i] for i in indices],[pred[i] for i in indices])
    guards=json.loads((r.ROOT/'intent/stop.json').read_text())
    blocked={i for i,x in enumerate(rows) if x['row'] in guards[x['project']]}
    return dict(seeds=[r.measure(y,p) for p in runs],
                results={m:dict(raw=r.measure(y,p),unique=score(unique,p),
                                after_guard=r.measure(y,['quiet' if i in blocked else a
                                                         for i,a in enumerate(p)]))
                         for m,p in estimates.items()})


if __name__=='__main__':
    print(json.dumps(evaluate(),indent=2,sort_keys=True))
