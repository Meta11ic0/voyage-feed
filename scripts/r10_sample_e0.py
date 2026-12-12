#!/usr/bin/env python3
"""R-10独立栈一分钟采样及有界行锁自检；在仓库根目录运行。"""
import argparse
import json, math, pathlib, re, subprocess, threading, time, urllib.request
parser=argparse.ArgumentParser(description=__doc__)
parser.add_argument('--output-dir',required=True,help='新建证据目录，拒绝覆盖既有目录')
args=parser.parse_args()
root=pathlib.Path(args.output_dir).resolve()
root.mkdir(parents=True,exist_ok=False)
repository=pathlib.Path(__file__).resolve().parent.parent
compose=['docker','compose','-f',str(repository/'compose.r10.yaml')]
http=urllib.request.build_opener(urllib.request.ProxyHandler({}))
activity_sql="""SELECT json_build_object('epoch',extract(epoch from clock_timestamp()),'tick',(SELECT logical_tick FROM market_instances WHERE market_id='one-piece-r10'),'activity',COALESCE((SELECT json_agg(json_build_object('pid',pid,'app',application_name,'wait_type',wait_event_type,'wait_event',wait_event,'blockers',pg_blocking_pids(pid),'query',left(query,1000))) FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND state<>'idle'),'[]'::json));
\\watch 0.23
"""
lock_sql="""BEGIN;
SET LOCAL lock_timeout='3s';
SET LOCAL statement_timeout='6s';
SELECT market_id FROM market_instances WHERE market_id='one-piece-r10' FOR UPDATE;
SELECT json_build_object('lock_acquired_epoch',extract(epoch from clock_timestamp()),'pid',pg_backend_pid());
SELECT pg_sleep(2);
COMMIT;
SELECT json_build_object('lock_released_epoch',extract(epoch from clock_timestamp()));
"""

def lock_probe():
    time.sleep(10)
    begun=time.time()
    try:
        r=subprocess.run(compose+['exec','-T','-e','PGAPPNAME=r10-lock-probe','db','psql','-X','-qAt','-v','ON_ERROR_STOP=1','-U','voyage','-d','voyage'],input=lock_sql,text=True,capture_output=True,timeout=15)
        (root/'lock-probe.log').write_text(r.stdout+r.stderr)
        (root/'lock-probe-result.json').write_text(json.dumps({'started':begun,'ended':time.time(),'code':r.returncode}))
    except Exception as exc:
        (root/'lock-probe-result.json').write_text(json.dumps({'started':begun,'ended':time.time(),'code':-1,'error':str(exc)}))

thread=threading.Thread(target=lock_probe)
with (root/'activity.log').open('w') as out,(root/'activity.stderr').open('w') as err:
    watcher=subprocess.Popen(compose+['exec','-T','-e','PGAPPNAME=r10-activity','db','timeout','--signal=INT','62s','psql','-X','-qAt','-v','ON_ERROR_STOP=1','-U','voyage','-d','voyage'],stdin=subprocess.PIPE,stdout=out,stderr=err,text=True)
    try:
        watcher.stdin.write(activity_sql);watcher.stdin.close()
        thread.start()
        started=time.monotonic();i=0
        with (root/'metrics.jsonl').open('w') as output:
            while time.monotonic()-started<60:
                row={'started_epoch':time.time(),'monotonic':time.monotonic()}
                try:
                    with http.open('http://127.0.0.1:8790/metrics',timeout=1) as response:
                        row['http']=response.status; row['raw']=response.read().decode()
                except Exception as exc:row['error']=str(exc)
                row['ended_epoch']=time.time()
                output.write(json.dumps(row)+'\n');output.flush()
                i+=1
                time.sleep(max(0,started+i*.2-time.monotonic()))
        code=watcher.wait(timeout=10)
    finally:
        if watcher.poll() is None:
            watcher.terminate()
            try: watcher.wait(timeout=5)
            except subprocess.TimeoutExpired: watcher.kill(); watcher.wait(timeout=5)
        if thread.ident is not None: thread.join(timeout=26)

(root/'activity-exit.json').write_text(json.dumps({'code':code}))
assert code==124,code
rows=[json.loads(s) for s in (root/'metrics.jsonl').read_text().splitlines()]
assert all(r.get('http')==200 and 'error' not in r for r in rows)
parsed=[]
for row in rows:
    vals={}
    for line in row['raw'].splitlines():
        if line and not line.startswith('#'):
            name,value=line.rsplit(' ',1);vals[name]=float(value)
    count=vals['market_tick_commit_seconds_count']
    buckets=sorted((float(re.search(r'le="([^"]+)"',k).group(1)),v) for k,v in vals.items() if k.startswith('market_tick_commit_seconds_bucket'))
    assert len(buckets)==9 and buckets[-1][1]==count
    assert all(a[1]<=b[1] for a,b in zip(buckets,buckets[1:]))
    assert all(math.isfinite(v) and v>=0 for v in vals.values())
    parsed.append((row,vals))
exact=[];multiple=0;intervals=[]
for (a,av),(b,bv) in zip(parsed,parsed[1:]):
    for key in av:
        if key.startswith('market_tick_commit_seconds_'):assert bv[key]>=av[key],key
    dc=bv['market_tick_commit_seconds_count']-av['market_tick_commit_seconds_count']
    ds=bv['market_tick_commit_seconds_sum']-av['market_tick_commit_seconds_sum']
    intervals.append({'from':a['ended_epoch'],'to':b['ended_epoch'],'count':dc,'sum_seconds':ds,'bucket_increments':{k:bv[k]-v for k,v in av.items() if '_bucket{' in k}})
    if dc==1:exact.append({'from':a['ended_epoch'],'to':b['ended_epoch'],'seconds':ds})
    elif dc>1:multiple+=1
activity=[]
for line in (root/'activity.log').read_text().splitlines():
    if line.startswith('{'):activity.append(json.loads(line))
lock=[json.loads(s) for s in (root/'lock-probe.log').read_text().splitlines() if s.startswith('{')]
acquired=next(x for x in lock if 'lock_acquired_epoch' in x)
released=next(x for x in lock if 'lock_released_epoch' in x)
assert json.loads((root/'lock-probe-result.json').read_text())['code']==0
waits=[{'epoch':s['epoch'],'activity':a} for s in activity for a in s['activity'] if acquired['pid'] in a['blockers'] and a['wait_type']=='Lock' and 'FOR UPDATE' in a['query'] and 'trade_probability_bps' in a['query'] and s['epoch']>=acquired['lock_acquired_epoch'] and s['epoch']<=released['lock_released_epoch']]
assert waits,'no matching writer lock waits'
assert any(x['count']>=1 and x['sum_seconds']>.5 and x['to']>=acquired['lock_acquired_epoch'] and x['from']<=released['lock_released_epoch']+.5 for x in intervals),'no slow commit interval observation'
assert parsed[-1][1]['market_db_errors_total']==parsed[0][1]['market_db_errors_total']
metric_gaps=[b['monotonic']-a['monotonic'] for a,b in zip(rows,rows[1:])]
db_gaps=[b['epoch']-a['epoch'] for a,b in zip(activity,activity[1:])]
summary={'metric_samples':len(rows),'metric_max_gap':max(metric_gaps),'metric_gaps_over_250ms':sum(g>.25 for g in metric_gaps),'db_samples':len(activity),'db_max_gap':max(db_gaps),'db_gaps_over_250ms':sum(g>.25 for g in db_gaps),'db_gap_total_over_250ms':sum(g for g in db_gaps if g>.25),'single_commit_samples':len(exact),'multi_commit_intervals':multiple,'max_exact_commit_seconds':max((x['seconds'] for x in exact),default=None),'lock_acquired':acquired,'lock_released':released,'matching_lock_wait_samples':len(waits),'waits':waits,'sample_coverage_valid':max(db_gaps)<=.25 and max(metric_gaps)<=.25,'exact_commit_samples':exact,'commit_intervals':intervals}
(root/'sampling-summary.json').write_text(json.dumps(summary,indent=2))
print(json.dumps({k:v for k,v in summary.items() if k not in ['waits','exact_commit_samples','commit_intervals']},indent=2))
