import copy
import unittest
from r10_trace_report import check, InvalidTrace


def fixture():
    identity = dict(run_id='known', market_id='test', round=1, trigger_tick=60)
    return [dict(type='header', run_id='known', result='retention-trace-v1'),
            dict(identity, type='round_start', sequence=1),
            dict(identity, type='batch', sequence=2, batch=1, deleted=0, empty=True,
                 result='committed', valid=True, rollback_confirmed=True,
                 lock_request_at='2026-12-01T00:00:00Z', cutoff='2026-11-30T00:00:00Z',
                 lock_reply_ns=100, commit_call_ns=110, commit_reply_ns=115, hold_lower_ns=10, hold_upper_ns=115),
            dict(identity, type='round_end', sequence=3, result='success'),
            dict(type='footer', run_id='known', valid=True, rounds=1, started=1, completed=1,
                 produced=3, enqueued=3, emitted=3, dropped=0)]


class TraceTest(unittest.TestCase):
    def setUp(self):
        self.receipt = dict(run_id='known', seal_success=True, process_exit_code=0)

    def test_known(self):
        self.assertTrue(check(fixture(), self.receipt)['measurement_valid'])

    def test_integrity_mutations(self):
        mutations = [lambda e:e.pop(), lambda e:e.pop(2), lambda e:e.insert(2,e[2]),
                     lambda e:e[2].update(run_id='wrong'), lambda e:e[2].update(batch=2),
                     lambda e:e[2].update(round=2), lambda e:e[2].update(market_id='other'),
                     lambda e:e[2].update(hold_lower_ns=20),lambda e:e[2].update(commit_call_ns=-1),
                     lambda e:e[2].update(hold_upper_ns=True),lambda e:e[2].update(deleted=1),
                     lambda e:e[-1].update(emitted=2),lambda e:e[-1].update(dropped=1),
                     lambda e:e[-1].update(valid=False),lambda e:e[3].update(type='batch')]
        for mutation in mutations:
            e=copy.deepcopy(fixture());mutation(e)
            with self.subTest(e=e),self.assertRaises(InvalidTrace):check(e,self.receipt)

    def test_round_overlap_and_terminal_batch(self):
        e=fixture();start=dict(e[1],round=2,sequence=2);e.insert(2,start)
        with self.assertRaises(InvalidTrace):check(e,self.receipt)
        e=fixture();e.insert(3,dict(e[2],batch=2,sequence=3));e[4]['sequence']=4
        with self.assertRaises(InvalidTrace):check(e,self.receipt)

    def test_nonobject_and_boolean_exit(self):
        with self.assertRaises(InvalidTrace):check(['bad',{}],self.receipt)
        with self.assertRaises(InvalidTrace):check(fixture(),dict(self.receipt,process_exit_code=False))

    def test_open_failure_and_empty_run(self):
        e=fixture();e.pop(2);e[2].update(sequence=2,result='error')
        e[-1].update(started=0,completed=0,produced=2,enqueued=2,emitted=2)
        result=check(e,self.receipt)
        self.assertTrue(result['trace_complete']);self.assertFalse(result['measurement_valid'])
        self.assertEqual(result['failed_rounds'],1)
        e=[e[0],dict(type='footer',run_id='known',valid=True)]
        self.assertFalse(check(e,self.receipt)['measurement_valid'])

    def test_missing_receipt(self):
        for receipt in ({},dict(self.receipt,seal_success=False),dict(self.receipt,run_id='other'),dict(self.receipt,process_exit_code=1)):
            with self.assertRaises(InvalidTrace):check(fixture(),receipt)

    def test_error_is_complete_but_not_measurement(self):
        e=fixture();b=e[2];b.update(result='commit_unknown',valid=False,deleted=0,rollback_confirmed=False)
        del b['hold_lower_ns'];del b['hold_upper_ns'];e[3]['result']='error'
        result=check(e,self.receipt)
        self.assertTrue(result['trace_complete']);self.assertFalse(result['measurement_valid'])
        b['hold_lower_ns']=0
        with self.assertRaises(InvalidTrace):check(e,self.receipt)


if __name__=='__main__':unittest.main()
