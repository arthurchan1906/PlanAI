from pathlib import Path
import unittest
import policy as p


class Tests(unittest.TestCase):
    def test_time_boundaries(self):
        times = dict(a='2026-11-30T10:00:00', b='2026-11-30T09:59:59',
                     c='2026-11-30T11:00:00', d='2026-11-30T11:00:01')
        self.assertEqual(p.history_at(times, set(times), '2026-11-30T11:00:00', 1), ['a'])

    def test_budget_and_backfill(self):
        self.assertEqual(p.mix(list('abcdef'), list('abghij'), 3), list('abcgh'))
        self.assertEqual(p.mix(['a'],list('abcde'),4),list('abcde'))
        self.assertEqual(p.mix(list('abcdef'),[],2),list('abcde'))
        self.assertEqual(p.mix([],[],2),[])

    def test_intents(self):
        for q, tag in [('查看 Claude 昨天的工作','handoff'),('审核代码','review'),
                       ('仍然报错','fix'),('继续','resume'),('新增功能','new'),
                       ('有什么看法','other')]:
            self.assertEqual(p.intent(q),tag)

    def test_assistant_only(self):
        for role,text,meta in [('tool','返回',''), ('assistant','🔧 rg Foo',''),
                               ('assistant','结果','{"tool_name":"read"}')]:
            self.assertFalse(p.prose(role,text,meta))
        self.assertTrue(p.prose('assistant','已完成',''))

    def test_copy_history_does_not_leak(self):
        key = 'decision-20260101-000000-abcdef'
        rows = [(i,'s','codex-cli',f'2026-11-30T10:0{i}:00',role,text,'')
                for i,(role,text) in enumerate([('user','测试'),('assistant',key),
                                                ('user','继续'),('tool',key)])]
        result=list(p.bench.windows(rows,p.REF,p.prose))
        self.assertEqual(result[0]['prose'], {})
        self.assertEqual(result[1]['prose'], {key:'2026-11-30T10:01:00'})

    def test_train_ignores_later(self):
        data=[dict(group='dev',ranks=dict(a=1,b=0)),dict(group='later',ranks=dict(a=0,b=1))]
        self.assertEqual(p.choose(data,['b','a']), 'a')


class Analysis(unittest.TestCase):
    def test_paired_tradeoff_not_just_net_change(self):
        rows = [dict(ranks=dict(a=x, b=y),sizes=dict(b=5))
                for x,y in ((1,0),(0,2),(3,4),(0,0))]
        result = p.summary(rows, 'b', 'a')
        self.assertEqual((result['hits'],result['gain'],result['loss']), (2,1,1))
        self.assertEqual(result['mrr5'],.1875)

    @unittest.skipUnless(Path(__file__).with_name("policies").is_dir(), "requires local project replay data")
    def test_report_rows_preserve_baseline(self):
        for case in p.load_verified():
            self.assertTrue(all(0 <= v <= 5 for v in case['sizes'].values()))
            for name,rank in case['ranks'].items():
                self.assertLessEqual(rank, case['sizes'][name])


class SharedBudget(unittest.TestCase):
    def test_all_types_compete_for_five_slots(self):
        history={'task-a':'2026-07-01T00:00:00', 'decision-b':'2026-07-01T00:01:00'}
        docs={'decision-b':('2026-06-01','配置'), 'task-a':('2026-06-01','部署'),
              'task-c':('2026-06-01','配置'), 'task-future':('2026-07-02','配置')}
        ranks=p.shared(docs,history,'2026-07-02T00:00:00','配置')
        self.assertEqual(ranks['recent'], ['decision-b','task-a'])
        self.assertEqual(ranks['fill'], ['decision-b','task-a','task-c'])
        self.assertEqual(ranks['task_first'], ['task-a','decision-b','task-c'])

    @unittest.skipUnless(Path(__file__).with_name("policies").is_dir(), "requires local project replay data")
    def test_shared_labels_and_slot_counts(self):
        cases = p.load_shared()
        self.assertEqual(len(cases), 191)
        for item in cases:
            self.assertTrue(all(v <= 5 for v in item['sizes'].values()))
            self.assertEqual(item['sizes']['recent'],min(5,item['sizes']['recent']))
            for ranks in item['ranks'].values():
                self.assertTrue(all(r <= item['sizes'][m] for m,r in ranks.items()))
        result = p.pooled_summary(cases)
        self.assertEqual(result['any']['recent']['n'],191)
