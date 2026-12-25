from pathlib import Path
import sqlite3
import unittest
import bench

KEY = 'decision-20260601-000000-abcdef'


def events(*lines):
    return [(i, 'sess', 'codex-cli', f'2026-07-02T10:{i:02}:00', role, msg, meta)
            for i, (role, msg, meta) in enumerate(lines)]


USER = ('user', '文件名如何处理', '')
CITE = ('assistant', '依据 ' + KEY, '')


class Replay(unittest.TestCase):
    def test_freeze_before_search_and_ignore_output(self):
        rows = events(USER, ('assistant', '🔧 rg fileName\n → leakedSymbol', ''),
                      ('tool', 'aipm_search_context', ''), ('assistant', '🔧 rg lateSymbol', ''), CITE)
        case, = bench.windows(rows)
        self.assertEqual(case['early'], '🔧 rg fileName')
        self.assertEqual(case['late'], '🔧 rg fileName\n🔧 rg lateSymbol')
        self.assertEqual(case['targets'], {KEY})

    def test_tool_and_user_refs_not_positives(self):
        for rows in [events(USER, ('tool', KEY, ''), CITE),
                     events(('user', KEY, ''), CITE),
                     events(USER, ('assistant', KEY, '{"tool_name":"Read"}'))]:
            self.assertFalse(any(c['targets'] for c in bench.windows(rows)))

    def test_timeout_unlabeled(self):
        rows = events(USER, CITE)
        rows[-1] = (*rows[-1][:3], '2026-07-02T10:15:01', *rows[-1][4:])
        case, = bench.windows(rows)
        self.assertEqual(case['targets'], set())

    def test_only_earlier_documents_and_edges(self):
        docs = {KEY: ('2026-06-01','早期决定'), 'today': ('2026-07-02','同日文件名')}
        edges = [(KEY, '2026-07-02', '未来文件名')]
        self.assertEqual(bench.corpus(docs, edges, '2026-07-02'), {KEY: ('早期决定','')})

    def test_symbols_rescue_missing_text(self):
        ranks = bench.rank({KEY: ('采用 VaultFileName', ''), 'other': ('屏幕', '')},
                           '其他', '🔧 rg VaultFileName')
        self.assertEqual(ranks['bm25'], [])
        self.assertEqual(ranks['fusion'][0], KEY)

    def test_fts_and_graph(self):
        ranks = bench.rank({KEY: ('部署说明', '文件名设置')}, '文件名', '')
        self.assertEqual(ranks['graph'], [KEY])
        self.assertEqual(bench.rank({KEY: ('文件名', '')}, '文件名', '')['fts'], [KEY])

    def test_no_session_or_target_overlap(self):
        cases = [dict(day='2026-07-01', session='s1', targets={'d1'}),
                 dict(day='2026-09-01', session='s1', targets={'d2'}),
                 dict(day='2026-09-01', session='s2', targets={'d1'}),
                 dict(day='2026-09-01', session='s3', targets={'d3'})]
        self.assertEqual(bench.split(cases, '2026-08-01'), ['dev','overlap','overlap','later'])

    def test_empty_and_multiple_targets(self):
        self.assertEqual(bench.metrics([])['mrr'], None)
        self.assertEqual(bench.metrics([2,0])['mrr'], .25)
        self.assertEqual(bench.first_hit(['q','a','b'], {'a','b'}), 2)


class Integration(unittest.TestCase):
    def test_historical_links_and_safe_manifest(self):
        db = sqlite3.connect(':memory:')
        self.addCleanup(db.close)
        db.executescript("""
        create table decisions(id,date,title,background,decision_text,status);
        create table tasks(id,title,created_at);
        create table commits(id,title,created_at,files_json);
        create table links(source_id,target_id,created_at);
        create table thread_items(thread_id,entity_id,added_at);
        create table discussion_log(session_id,source,created_at,role,content,metadata);
        insert into tasks values ('t','文件名','2026-06-11');
        insert into commits values ('c','文件','2026-06-11','["later.swift"]');
        """)
        db.execute("insert into decisions values (?,'2026-06-01','部署','','','accepted')",(KEY,))
        db.execute("insert into links values ('t',?,'2026-06-12')",(KEY,))
        db.execute("insert into links values ('c',?,'2026-07-03')",(KEY,))
        db.executemany('insert into discussion_log values (?,?,?,?,?,?)',
                       [e[1:] for e in events(USER, CITE, ('user', '审核这个文件名如何处理', ''))])
        docs, edges = bench.load_docs(db)
        self.assertEqual(bench.corpus(docs,edges,'2026-07-02')[KEY][1], '文件名')
        result = bench.run(db, 'AIPMC')
        self.assertEqual(result['stats']['all']['early']['graph']['hits'], [1,1,1])
        self.assertEqual(len(result['review']), 1)
        self.assertNotIn('文件名', str(result))
        self.assertNotIn('abcdef', str(result))

    def test_repeated_cases_and_disallowed_dates(self):
        rows = events(USER,CITE,USER,CITE)
        cases = list(bench.select(rows, {KEY: ('2026-06-01','')}, 'AIPMC'))
        self.assertEqual(len(cases), 1)
        self.assertEqual(list(bench.select(rows, {KEY: ('2026-07-02','')}, 'AIPMC')), [])


class TaskReplay(unittest.TestCase):
    def test_only_task_titles_from_prior_days(self):
        db = sqlite3.connect(':memory:')
        self.addCleanup(db.close)
        db.execute('create table tasks(id,title,created_at)')
        db.execute('create table discussion_log(session_id,source,created_at,role,content,metadata)')
        task = KEY.replace('decision-', 'task-')
        db.execute("insert into tasks values (?,'文件名','2026-06-01')", (task,))
        rows = events(USER, CITE, ('assistant', '参考 '+task, ''))
        db.executemany('insert into discussion_log values (?,?,?,?,?,?)', [e[1:] for e in rows])
        report = bench.run(db, 'SecurityMailQt', kind='task')
        self.assertEqual(report['cases'][0]['early']['bm25'], 1)
        self.assertNotIn('graph', report['stats']['all']['early'])

class Recency(unittest.TestCase):
    def test_past_only_and_remove_missing_candidates(self):
        history = {KEY: '2026-07-02T10:00:01', 'other':'2026-07-02T09:50:00',
                   'old':'2026-06-01T00:00:00','not_in_pool':'2026-07-02T09:58:00'}
        self.assertEqual(bench.recent(history, {KEY, 'other', 'old'}, '2026-07-02T10:00:00'), ['other'])

    def test_prior_mentions_seen_before_query_not_after(self):
        rows = events(USER,CITE,USER,('assistant','查阅 '+KEY,''))
        cases = list(bench.windows(rows))
        self.assertEqual(cases[0]['history'], {})
        self.assertEqual(cases[1]['history'], {KEY:'2026-07-02T10:01:00'})


class Transfer(unittest.TestCase):
    def test_exclude_current_session_without_losing_previous_mention(self):
        rows = events(USER, CITE, USER, CITE, USER)
        rows[:2] = [(r[0], 'other', *r[2:]) for r in rows[:2]]
        case = list(bench.windows(rows))[-1]
        self.assertEqual(case['cross'], {KEY:'2026-07-02T10:01:00'})


class Reports(unittest.TestCase):
    @unittest.skipUnless(Path(__file__).with_name('reports').is_dir(), "requires local project replay data")
    def test_generated_reports_have_disjoint_groups_and_correct_totals(self):
        from pathlib import Path
        import json
        reports = list((Path(__file__).parent / 'reports').glob('*-*.json'))
        self.assertEqual(len(reports), 6)
        for path in reports:
            report = json.loads(path.read_text())
            cases = report['cases']
            dev = [c for c in cases if c['group']=='dev']
            later = [c for c in cases if c['group']=='later']
            self.assertFalse({c['session'] for c in dev} & {c['session'] for c in later})
            self.assertFalse({t for c in dev for t in c['targets']} &
                             {t for c in later for t in c['targets']})
            self.assertFalse(set(report['review']) & {c['row'] for c in cases})
            for group, stats in report['stats'].items():
                check = [c for c in cases if group=='all' or c['group']==group]
                for phase in ('early','late'):
                    for method in ('cross','recent','bm25','fts','code','fusion'):
                        ranks = [c[phase][method] for c in check]
                        self.assertEqual(stats[phase][method]['n'], len(check))
                        self.assertEqual(stats[phase][method]['hits'][1],
                                         sum(1 <= r <= 5 for r in ranks))
