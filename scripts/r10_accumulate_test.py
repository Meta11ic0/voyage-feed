#!/usr/bin/env python3
"""长监管失效、中止条件和落盘/信号收尾的已知答案。"""
import copy
import json
from pathlib import Path
import signal
import subprocess
import tempfile
import time
import unittest
from unittest.mock import patch

import r10_accumulate as control
import r10_collect_capacity as lib
from r10_collect_capacity_test import config_from_environment
import r10_watchdog_selftest as watchdog


def metric_raw(count=100):
    labels = ["0.01", "0.025", "0.05", "0.1", "0.25", "0.5", "1", "2", "+Inf"]
    return '\n'.join([f'market_tick_commit_seconds_bucket{{le="{label}"}} {count}' for label in labels] + [
        f'market_tick_commit_seconds_count {count}', 'market_tick_commit_seconds_sum 1',
        'market_db_errors_total 0', 'market_stream_disconnects_total 0',
        'market_maintain_last_success_unix 100', 'market_event_last_committed 3000']) + '\n'


class AccumulationTests(unittest.TestCase):
    def fs(self, identity="same", available=100, total=200):
        return {"fsid": identity, "available_bytes": available * control.GIB, "total_bytes": total * control.GIB}

    def test_filesystem_budget_does_not_double_count_and_fails_closed(self):
        initial = {"pgdata": self.fs(), "evidence": self.fs()}
        current = {"pgdata": self.fs(available=80), "evidence": self.fs(available=80)}
        self.assertEqual(control.check_budget(initial, current), 20 * control.GIB)
        distinct = copy.deepcopy(initial);distinct["evidence"]["fsid"] = "other"
        after = copy.deepcopy(current);after["evidence"]["fsid"] = "other"
        with self.assertRaisesRegex(ValueError, "35GiB"):
            control.check_budget(distinct, after)
        after = {"pgdata": self.fs(available=39), "evidence": self.fs()}
        with self.assertRaisesRegex(ValueError, "40GiB"):
            control.check_budget(initial, after)
        with self.assertRaises(ValueError):control.parse_fs("4096 invalid 100 id ext4")
        self.assertEqual(control.parse_fs("4096 10 100 abcd ext4")["available_bytes"], 40960)

    def test_metrics_reject_incomplete_fractional_and_rolled_back_values(self):
        values = control.metric_values(metric_raw())
        self.assertEqual(values['market_tick_commit_seconds_count'], 100)
        for raw in (metric_raw().replace('market_db_errors_total 0','market_db_errors_total nan'),
                    metric_raw().replace('market_event_last_committed 3000',''),
                    metric_raw(100.5),metric_raw().replace('market_tick_commit_seconds_bucket{le="0.5"} 100','')):
            with self.assertRaises(ValueError):control.metric_values(raw)

    def point(self, tick=100, mono=100):
        status = {'market_id':'test','dataset_id':'dataset','model_version':'random-v2','state':'running','first_retained_seq':'1','logical_tick':str(tick),'last_event_seq':str(tick*30)}
        return {'status':{'body':json.dumps(status)}, 'values':control.metric_values(metric_raw()),
                'identity':{'id':'cid','started_at':'started','restart_count':0},'monotonic':mono}

    def test_progress_threshold_identity_counters_and_sequences(self):
        env={'market_id':'test','dataset_id':'dataset'};previous=self.point();identity=previous['identity']
        self.assertEqual(control.check_point(self.point(mono=110),previous,env,identity,110,100),100)
        # 前一轮刚采过样但120秒始终无前进，不能用有效采样掩盖停摆。
        with self.assertRaisesRegex(ValueError,'120秒'):
            control.check_point(self.point(mono=221),self.point(mono=220),env,identity,221,100)
        with self.assertRaisesRegex(ValueError,'30秒'):
            control.check_point(self.point(mono=131),previous,env,identity,131,100)
        for key,bad in [('market_db_errors_total',1),('market_event_last_committed',2999),('market_tick_commit_seconds_count',99)]:
            broken=self.point(101,110);broken['values'][key]=bad
            with self.subTest(key=key),self.assertRaises(ValueError):control.check_point(broken,previous,env,identity,110,100)
        broken=self.point(101,110);broken['identity']['restart_count']=1
        with self.assertRaisesRegex(ValueError,'重启'):control.check_point(broken,previous,env,identity,110,100)
        with self.assertRaises(ValueError):control.check_point(self.point(99,110),previous,env,identity,110,100)

    def test_atomic_checkpoint_error_keeps_old_checkpoint(self):
        with tempfile.TemporaryDirectory() as directory:
            path=Path(directory)/'checkpoint.json';path.write_text('{"old":1}')
            with patch.object(control.os,'fsync',side_effect=OSError('fsync-failed')):
                with self.assertRaises(OSError):control.atomic_json(path,{'new':2})
            self.assertEqual(json.loads(path.read_text()),{'old':1})
            self.assertFalse(path.with_suffix('.json.tmp').exists())
            control.atomic_json(path,{'new':2});self.assertEqual(json.loads(path.read_text()),{'new':2})

    def test_runtime_lock_rejects_second_controller_and_releases(self):
        with tempfile.TemporaryDirectory() as directory,patch.object(control,'RUNTIME_LOCK',Path(directory)/'lock'):
            first=control.RuntimeLock()
            try:
                with self.assertRaisesRegex(ValueError,'运行锁'):control.RuntimeLock()
            finally:first.close()
            second=control.RuntimeLock();second.close()

    def test_explicit_readonly_timeout_and_existing_config_defaults(self):
        self.assertIn("statement_timeout='10s'",lib.sql_text('r10_identity_marker.sql'))
        self.assertIn("statement_timeout='60s'",lib.sql_text('r10_identity_marker.sql',60))
        for value in (0,121,True,'60'):
            with self.assertRaises(ValueError):lib.sql_text('r10_identity_marker.sql',value)
        self.assertTrue(all(path in control.fingerprints() for path in ['store/migrations/001_init.sql','scripts/r10_watchdog_selftest.py']))

    def fake_runner(self,calls,term=False):
        class Fake:
            def __init__(self,output):self.output=output;self.env={}
            def command(self,label,args,**kwargs):
                calls.append(label)
                if label=='pre-running':return 0,''
                if label in ('image-id','actual-image'):return 0,'sha256:'+'1'*64
                if label=='volume-labels':return 0,'{"com.docker.compose.project":"market-simulator-r10"}'
                if label=='long-config':
                    self.env=kwargs['env'];config=config_from_environment(self.env)
                    config['services']['market'].update(entrypoint=['/usr/bin/timeout','--signal=TERM','--kill-after=20s','30s','/app/market-simulator'],restart='no')
                    return 0,json.dumps(config)
                if '-fs' in label:return 0,'4096 200000000 300000000 id ext4'
                if label=='market-up' and term:control.termination_requested(signal.SIGTERM,None)
                if label=='actual-entrypoint':return 0,json.dumps(['/usr/bin/timeout','--signal=TERM','--kill-after=20s','30s','/app/market-simulator'])
                if label=='actual-restart-policy':return 0,'{"Name":"no"}'
                if label=='actual-env':return 0,json.dumps(['DATABASE_URL=postgres://voyage:redacted@db:5432/'+self.env['VF_R10_CAPACITY_DB'],'MARKET_ID='+self.env['VF_R10_CAPACITY_MARKET'],'TICK_INTERVAL_MS=10','EVENT_RETENTION_DAYS=7','TRADE_PROBABILITY_BPS=200'])
                if label=='runtime-binary-sha':return 0,'f'*64+'  /app/market-simulator'
                return 0,''
            def psql(self,label,database,sql,variables=None,**kwargs):
                calls.append(label)
                if label=='new-database-exists':return 0,'f'
                if label.endswith('size'):return 0,'8000000'
                return 0,'{}'
            def combined(self,label,args,**kwargs):calls.append(label);return 0,''
        return Fake

    def exercise_failure(self,checkpoint_number=1,term=False):
        calls=[];fake=self.fake_runner(calls,term)
        with tempfile.TemporaryDirectory() as directory:
            output=Path(directory)/'run';identity={'id':'cid','started_at':'started','restart_count':0}
            old={'voyage':[{'market_id':'old','tick':1,'seq':1,'first':1,'sha':'abc'}]}
            real_atomic=control.atomic_json;writes=0
            def atomic(path,value):
                nonlocal writes
                if path.name=='checkpoint.json':
                    writes+=1
                    if writes==checkpoint_number:raise OSError('checkpoint-failure')
                return real_atomic(path,value)
            def http(path,journal):
                if path=='metrics':body=metric_raw()
                else:
                    env=control.long_environment('20261213_010000','a',True)
                    body=json.dumps({'market_id':env['market_id'],'dataset_id':env['dataset_id'],'model_version':'random-v2','state':'running','first_retained_seq':'1','logical_tick':'100','last_event_seq':'3000'})
                now=time.monotonic();return {'body':body,'started_mono':now,'ended_mono':now,'http':200}
            with patch.object(control,'LongRunner',fake),patch.object(control,'RUNTIME_LOCK',Path(directory)/'lock'),patch.object(control,'old_database_heads',return_value=old),patch.object(control.lib,'inspect_market',return_value=identity),patch.object(control,'http_sample',side_effect=http),patch.object(control,'atomic_json',side_effect=atomic),patch.object(control.lib,'sample_rate',side_effect=AssertionError('zero-tick rate called')),patch.object(control.time,'sleep',return_value=None):
                expected=KeyboardInterrupt if term else OSError
                with self.assertRaises(expected):control.main_run('20261213_010000',output,self_test=True)
            self.assertIn('cleanup-stop',calls);self.assertIn('cleanup-down',calls);self.assertIn('retained-volume',calls)
            result=json.loads((output/'run-result.json').read_text());self.assertFalse(result['success'])
            return calls,result

    def test_checkpoint_failure_still_stops_and_down(self):self.exercise_failure()
    def test_zero_tick_second_observation_does_not_prematurely_fail_rate(self):self.exercise_failure(checkpoint_number=2)
    def test_sigterm_during_start_enters_cleanup(self):self.exercise_failure(term=True)

    def test_watchdog_child_wait_and_kill_errors_are_collected(self):
        class Child:
            def poll(self):return None
            def terminate(self):pass
            def wait(self,timeout):raise subprocess.TimeoutExpired('child',timeout)
            def kill(self):raise OSError('kill-failed')
        errors=[];watchdog.stop_child(Child(),errors)
        self.assertTrue(any('45秒' in e for e in errors));self.assertTrue(any('kill-failed' in e for e in errors))

    def test_watchdog_cannot_cleanup_without_runtime_lock(self):
        calls=[]
        class Runner:
            def command(self,label,args,**kw):calls.append(label);return 0,''
        errors=[]
        with patch.object(control,'RuntimeLock',side_effect=ValueError('another-owner')):
            result=watchdog.cleanup_project(Runner(),True,None,errors)
        self.assertIsNone(result);self.assertEqual(calls,[])
        self.assertTrue(any('不越权' in error for error in errors))

    def test_watchdog_log_failure_with_lock_still_down(self):
        calls=[]
        class Runner:
            def command(self,label,args,**kw):
                calls.append(label)
                if label=='cleanup-logs':raise OSError('log-failed')
                return 0,''
        errors=[];held=object()
        self.assertIs(watchdog.cleanup_project(Runner(),True,held,errors),held)
        self.assertIn('cleanup-down',calls);self.assertIn('after-down',calls)
        self.assertIn('log-failed',errors)

    def test_docker_nanosecond_timestamps_on_python310(self):
        expected=watchdog.stamp('2026-12-12T16:42:06.755450+00:00')
        self.assertEqual(watchdog.stamp('2026-12-12T16:42:06.755450903Z'),expected)
        self.assertEqual(watchdog.stamp('2026-12-12T16:42:06.755Z'),watchdog.stamp('2026-12-12T16:42:06.755000+00:00'))
        self.assertEqual(watchdog.stamp('2026-12-12T16:42:06Z'),watchdog.stamp('2026-12-12T16:42:06.000000Z'))
        with self.assertRaises(ValueError):watchdog.stamp('2026-12-12T16:42:06')


if __name__=='__main__':unittest.main()
