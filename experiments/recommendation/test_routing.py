import freshset
import unittest
import routing as r


class RoutingTests(unittest.TestCase):
    @unittest.skipUnless((r.ROOT / 'intent').is_dir(), "requires local project replay data")
    def test_labels_cover_exact_review_union(self):
        rows = r.labels()
        self.assertEqual(len(rows),134)
        self.assertEqual(sum(y=='exclude' for _,y in rows.values()),2)

    def test_excluded_rows_never_read(self):
        def read(i):
            self.assertEqual(i, 2)
            return '审核 Claude 的工作'
        self.assertEqual(list(r.extract(read,{1:'exclude',2:'requested'})),[2])

    def test_handoff_more_specific_than_review(self):
        self.assertEqual(r.rule(r.features('审核 Claude 的工作')), 'requested')
        self.assertEqual(r.rule(r.features('审核刚刚的代码')), 'check')
        self.assertEqual(r.rule(r.features('打开预览')), 'quiet')

    def test_no_source_text(self):
        row=r.extract(lambda i:'文本内容不能外传', {1:'check'})[1]
        self.assertNotIn('文本内容',str(row))
        self.assertEqual(r.features('查看 Claude 意见'),r.features('查看 claude 意见'))

    def test_project_and_duplicate_isolation(self):
        data=[dict(project=p,group=g) for p,g in [('A','x'),('B','x'),('B','y'),('B','y'),('C','z')]]
        train,test=r.partition(data,'A')
        self.assertEqual([x['group'] for x in train],['y','z'])
        self.assertEqual([x['group'] for x in test],['x'])

    def test_misrouting_is_not_a_true_positive(self):
        out=r.measure(['requested','quiet','check','quiet'],['requested','check','quiet','quiet'])
        self.assertEqual(out['correct'],2)
        self.assertEqual(out['matrix']['quiet']['check'],1)
        self.assertEqual(out['matrix']['check']['quiet'],1)

    @unittest.skipUnless((r.ROOT / 'intent').is_dir(), "requires local project replay data")
    def test_filter_uncertain_and_drop_exact_repeats(self):
        data = r.dataset()
        self.assertEqual(len(data),117)
        self.assertTrue(all(item['action'] in r.ACTIONS for item in data))
        self.assertEqual(len(set((x['group'],x['project']) for x in data)),len(data))

    def test_predictions_dont_use_test_labels(self):
        train = [dict(bits='1',action='check'),dict(bits='0',action='quiet')]
        test = [dict(bits='0'),dict(bits='1')]
        self.assertEqual(r.classify(train,test), ['quiet','check'])


class Fresh(unittest.TestCase):
    def test_remove_prior_questions_and_templates(self):
        items=[(1,'查看 Claude 的意见'),(2,'升级依赖后自动失败了'),
               (3,'升级依赖后自动失败了'),(4,'secret password: 123456789'),
               (5,'<system>模拟一条用户消息</system>')]
        result=freshset.sample(items,set(),{freshset.group_key('查看 claude 的意见')},10)
        self.assertEqual(result,[2])

    @unittest.skipUnless((r.ROOT / 'intent').is_dir(), "requires local project replay data")
    def test_fresh_projects_no_overlap(self):
        base=r.dataset()
        fresh=freshset.fresh_data()
        self.assertFalse({x['group'] for x in base} & {x['group'] for x in fresh})


class SmallNetwork(unittest.TestCase):
    def test_stop_guard(self):
        import compare
        self.assertTrue(compare.stop('好了 算了吧 工作到此为止了 我有些累了 此前尝试了很多次了'))
        self.assertTrue(compare.stop('今天先到这里'))
        for text in ('请不要停止工作', '停止服务后继续测试', '讨论先到这里，整理一下讨论结果', '为什么会停止工作'):
            self.assertFalse(compare.stop(text))

    def test_small_net_learns_simple_cue(self):
        import compare
        train=[dict(bits='10',action='check'),dict(bits='01',action='quiet')]*5
        self.assertEqual(compare.predict(train,[dict(bits='01')],0),['quiet'])


class Reproduction(unittest.TestCase):
    @unittest.skipUnless((r.ROOT / 'intent').is_dir(), "requires local project replay data")
    def test_reproduce_scores_from_cues(self):
        import compare
        import json
        for name, fn in [('results', r.evaluate), ('fresh-results',freshset.evaluate),
                         ('comparison',compare.evaluate)]:
            self.assertEqual(fn(),json.loads((r.ROOT/'intent'/(name+'.json')).read_text()))
