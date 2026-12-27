-- Optional PostgreSQL maintenance for the g167 group usage rollup.
-- This index has already been built on the original deployment. No startup DDL.
-- For a new installation inspect pg_index for an equivalent, valid index first.
-- Run once with psql -X -v ON_ERROR_STOP=1, in a dedicated autocommit session.
-- CREATE INDEX CONCURRENTLY cannot run in a transaction. If it is interrupted,
-- inspect indisready/indisvalid and resolve the incomplete build before retrying.
SET application_name='sub2api-g167-group-rollup-index';
SET statement_timeout='7min';
SET lock_timeout='12s';
SET maintenance_work_mem='64MB';
SET max_parallel_maintenance_workers=0;
CREATE INDEX CONCURRENTLY idx_usage_logs_rollup_created_cover
 ON public.usage_logs (created_at) INCLUDE (group_id,actual_cost) WHERE group_id IS NOT NULL;
SELECT indisready,indisvalid,pg_size_pretty(pg_relation_size(indexrelid)) FROM pg_index WHERE indexrelid='public.idx_usage_logs_rollup_created_cover'::regclass;
