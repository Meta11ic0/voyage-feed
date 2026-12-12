-- 身份守卫由采集器在同一只读事务中前置拼接；不能脱离守卫运行此片段。
WITH h AS (
 SELECT *,
  date_trunc('minute',clock_origin) + CASE WHEN clock_origin=date_trunc('minute',clock_origin) THEN interval '0' ELSE interval '1 minute' END AS complete_from,
  date_trunc('minute',clock_origin+logical_tick*interval '1 second') AS complete_to
 FROM public.market_instances WHERE market_id=:'expected_market'
)
SELECT json_build_object(
 'epoch',extract(epoch FROM clock_timestamp()),'database',current_database(),'schema',current_schema(),
 'market_id',h.market_id,'dataset_id',h.dataset_id,'dataset_sha256',h.dataset_sha256,
 'model_version',h.model_version,'seed',h.seed::text,'trade_probability_bps',h.trade_probability_bps,
 'symbols',(SELECT count(*) FROM public.instruments),
 'clock_origin',h.clock_origin,'tick',h.logical_tick,'last_event_seq',h.last_event_seq,
 'first_retained_seq',h.first_retained_seq,
 'event_rows',(SELECT count(*) FROM public.market_events),
 'min_seq',(SELECT min(event_seq) FROM public.market_events),
 'max_seq',(SELECT max(event_seq) FROM public.market_events),
 'event_total_bytes',pg_total_relation_size('public.market_events'::regclass),
 'bar_rows',(SELECT count(*) FROM public.bars_1m),
 'bar_total_bytes',pg_total_relation_size('public.bars_1m'::regclass),
 'complete_from',h.complete_from,'complete_to',h.complete_to,
 'complete_minutes',greatest(0,extract(epoch FROM(h.complete_to-h.complete_from))/60)::bigint,
 'complete_bar_rows',(SELECT count(*) FROM public.bars_1m WHERE bucket_start>=h.complete_from AND bucket_start<h.complete_to),
 'dead_events_estimate',(SELECT n_dead_tup FROM pg_stat_user_tables WHERE schemaname='public' AND relname='market_events'),
 'dead_bars_estimate',(SELECT n_dead_tup FROM pg_stat_user_tables WHERE schemaname='public' AND relname='bars_1m'),
 'events_last_autovacuum',(SELECT last_autovacuum FROM pg_stat_user_tables WHERE schemaname='public' AND relname='market_events'),
 'bars_last_autovacuum',(SELECT last_autovacuum FROM pg_stat_user_tables WHERE schemaname='public' AND relname='bars_1m'),
 'events_last_autoanalyze',(SELECT last_autoanalyze FROM pg_stat_user_tables WHERE schemaname='public' AND relname='market_events'),
 'bars_last_autoanalyze',(SELECT last_autoanalyze FROM pg_stat_user_tables WHERE schemaname='public' AND relname='bars_1m'),
 'other_client_sessions',(SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND backend_type='client backend'),
 'autovacuum_activity',COALESCE((SELECT json_agg(json_build_object('pid',pid,'query',query,'state',state)) FROM pg_stat_activity WHERE datname=current_database() AND backend_type='autovacuum worker'),'[]'::json)
) FROM h;
