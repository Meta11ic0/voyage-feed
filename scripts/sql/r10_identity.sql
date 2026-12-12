-- 调用方已BEGIN READ ONLY，变量均通过psql -v传入，文本用:'name'引用。
SELECT (
 current_database() = :'expected_database'
 AND current_database() ~ '^r10cap_[0-9]{8}_[0-9]{6}_(dev|full|scale)$'
 AND current_schema() = 'public'
 AND (SELECT count(*) = 6 AND bool_and(c.relkind = 'r')
      FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
      WHERE n.nspname='public' AND c.relname IN ('schema_migrations','market_instances','instruments','instrument_states','market_events','bars_1m'))
 AND (SELECT jsonb_agg(version ORDER BY version) FROM public.schema_migrations) = :'expected_migrations'::jsonb
 AND (SELECT count(*) FROM public.market_instances) = 1
 AND (SELECT count(*) FROM public.market_instances
      WHERE market_id=:'expected_market' AND dataset_id=:'expected_dataset'
        AND dataset_sha256=:'expected_sha256' AND model_version='random-v2'
        AND seed=7 AND trade_probability_bps=:'expected_probability'::integer
        AND max_move_bps=20 AND cap_budget_cents=100000000000) = 1
 AND (SELECT count(*) FROM public.instruments) = :'expected_symbols'::integer
 AND (SELECT count(*) FROM public.instruments WHERE market_id=:'expected_market') = :'expected_symbols'::integer
 AND (SELECT count(*) FROM public.instrument_states WHERE market_id=:'expected_market') = :'expected_symbols'::integer
) AS r10_identity_ok \gset
\if :r10_identity_ok
\else
\echo 'R10_IDENTITY_GUARD_FAILED'
-- ON_ERROR_STOP下SQL错误可靠地以3退出；PG17的\quit不接受退出码参数。
SELECT 1 / 0 AS r10_identity_guard_failed;
\endif
