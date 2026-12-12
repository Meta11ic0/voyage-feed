-- 身份守卫由采集器前置；仅允许静止实验库。DELETE绝不加ANALYZE。
SELECT (:'retention_days'::integer BETWEEN 1 AND 30) AS r10_retention_ok \gset
\if :r10_retention_ok
\else
\echo 'R10_RETENTION_GUARD_FAILED'
SELECT 1 / 0 AS r10_retention_guard_failed;
\endif
SELECT clock_origin+logical_tick*interval '1 second'-:'retention_days'::integer*interval '1 day' AS r10_cutoff
FROM public.market_instances WHERE market_id=:'expected_market' \gset
\echo 'DELETE_PLAN_ONLY'
EXPLAIN (FORMAT JSON)
DELETE FROM public.market_events WHERE market_id=:'expected_market' AND event_seq IN (
 SELECT event_seq FROM public.market_events WHERE market_id=:'expected_market'
 AND event_time < :'r10_cutoff'::timestamptz
 AND event_seq < COALESCE((SELECT min(event_seq) FROM public.market_events WHERE market_id=:'expected_market'
 AND event_time >= :'r10_cutoff'::timestamptz),9223372036854775807)
 ORDER BY event_seq LIMIT 5000
);
\echo 'RETAINED_MIN_SELECT_ANALYZE'
EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON)
SELECT min(event_seq) FROM public.market_events WHERE market_id=:'expected_market'
 AND event_time >= :'r10_cutoff'::timestamptz;
\echo 'ALL_MIN_SELECT_ANALYZE'
EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON)
SELECT min(event_seq) FROM public.market_events WHERE market_id=:'expected_market';
