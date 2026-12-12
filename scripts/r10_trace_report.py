#!/usr/bin/env python3
"""R-10.4-a: strict trace integrity checker; external Seal receipt is mandatory."""
import argparse
import json
import pathlib


class InvalidTrace(ValueError):
    pass


def require(condition, message):
    if not condition:
        raise InvalidTrace(message)


def integer(value):
    return isinstance(value, int) and not isinstance(value, bool)


def check(events, receipt):
    require(len(events) >= 2, 'missing header/footer')
    require(all(isinstance(e, dict) for e in events) and isinstance(receipt, dict), 'JSON records must be objects')
    head, foot = events[0], events[-1]
    require(head.get('type') == 'header' and head.get('result') == 'retention-trace-v1', 'bad header')
    run = head.get('run_id')
    require(isinstance(run, str) and bool(run), 'missing run ID')
    require(foot.get('type') == 'footer' and foot.get('valid') is True, 'invalid/missing footer')
    require(receipt.get('run_id') == run and receipt.get('seal_success') is True
            and integer(receipt.get('process_exit_code')) and receipt.get('process_exit_code') == 0, 'missing successful external Seal/exit receipt')
    require(all(e.get('run_id') == run for e in events), 'mixed run IDs')
    rounds = {}
    batches = []
    for seq, e in enumerate(events[1:-1], 1):
        require(integer(e.get('sequence')) and e['sequence'] == seq, 'missing/duplicate event sequence')
        rid = e.get('round')
        require(integer(rid) and rid > 0, 'invalid round ID')
        kind = e.get('type')
        if kind == 'round_start':
            require(rid not in rounds and rid == len(rounds) + 1, 'duplicate/missing round')
            require(all(r['ended'] for r in rounds.values()), 'overlapping maintenance rounds')
            require(isinstance(e.get('market_id'), str) and bool(e['market_id']), 'missing market ID')
            rounds[rid] = dict(market=e['market_id'], tick=e.get('trigger_tick', 0), count=0, ended=False, batches=[], result=None)
        else:
            require(rid in rounds and not rounds[rid]['ended'], 'event outside active round')
            r = rounds[rid]
            require(e.get('market_id') == r['market'] and e.get('trigger_tick', 0) == r['tick'], 'round identity changed')
            if kind == 'round_end':
                require(e.get('result') in ('success', 'error'), 'unknown round result')
                if e['result'] == 'success':
                    require(r['count'] > 0 and r['batches'][-1].get('empty') is True, 'success without terminal empty batch')
                    require(all(b['result'] == 'committed' for b in batches if b['round'] == rid), 'success round contains failed batch')
                r['ended'] = True
                r['result'] = e['result']
            elif kind == 'batch':
                require(integer(e.get('batch')) and e['batch'] == r['count'] + 1, 'missing/duplicate batch')
                require(not r['batches'] or not r['batches'][-1].get('empty', False), 'batch after terminal empty batch')
                r['count'] += 1
                deleted = e.get('deleted')
                require(integer(deleted) and 0 <= deleted <= 5000, 'invalid committed row count')
                result = e.get('result')
                require(result in ('committed', 'error', 'commit_unknown'), 'unknown batch result')
                if result == 'committed':
                    b, c, d = (e.get(k) for k in ('lock_reply_ns', 'commit_call_ns', 'commit_reply_ns'))
                    lo, hi = e.get('hold_lower_ns'), e.get('hold_upper_ns')
                    require(e.get('valid') is True and e.get('rollback_confirmed') is True, 'unconfirmed committed batch')
                    require(all(integer(v) for v in (b, c, d, lo, hi)), 'missing integer timing')
                    require(0 <= b <= c <= d and lo == c-b and hi == d and 0 <= lo <= hi, 'invalid timing bounds')
                    require(bool(e.get('lock_request_at')) and bool(e.get('cutoff')), 'missing timing/cutoff metadata')
                    require(e.get('empty', False) is (deleted == 0), 'empty/count mismatch')
                else:
                    require(e.get('valid') is False and e.get('hold_lower_ns') is None
                            and e.get('hold_upper_ns') is None and deleted == 0, 'failure contains successful bounds/count')
                batches.append(e)
                r['batches'].append(e)
            else:
                raise InvalidTrace('unknown event type')
    require(all(r['ended'] for r in rounds.values()), 'unfinished round')
    total = len(events) - 2
    expected = dict(rounds=len(rounds), started=len(batches), completed=len(batches),
                    produced=total, enqueued=total, emitted=total, dropped=0)
    for key, value in expected.items():
        actual = foot.get(key, 0)
        require(integer(actual) and actual == value, 'footer counter mismatch: ' + key)
    failures = sum(b['result'] != 'committed' for b in batches)
    failed_rounds = sum(r['result'] != 'success' for r in rounds.values())
    return dict(run_id=run, trace_complete=True, measurement_valid=(bool(batches) and failures == 0 and failed_rounds == 0),
                rounds=len(rounds), batches=len(batches), failed_batches=failures, failed_rounds=failed_rounds,
                committed_deleted=sum(b['deleted'] for b in batches),
                limitation='客户端单调时钟上下界；诊断完整不等于E2运行验收通过')


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('trace', type=pathlib.Path)
    p.add_argument('--seal-status', type=pathlib.Path, required=True,
                   help='外部采集的同run_id、seal_success=true、process_exit_code=0回执')
    a = p.parse_args()
    try:
        # splitlines alone would accept a truncated final newline; require durable JSONL framing.
        raw = a.trace.read_bytes()
        require(raw.endswith(b'\n'), 'truncated JSONL framing')
        events = [json.loads(line) for line in raw.splitlines()]
        result = check(events, json.loads(a.seal_status.read_text()))
    except (OSError, ValueError, TypeError, KeyError) as exc:
        print(json.dumps(dict(trace_complete=False, error=str(exc)), ensure_ascii=False))
        return 2
    print(json.dumps(result, ensure_ascii=False, indent=2))
    return 0 if result['measurement_valid'] else 3


if __name__ == '__main__':
    raise SystemExit(main())
