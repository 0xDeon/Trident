-- Down migration for 0044_contract_stats_rollup_incremental.sql.
--
-- lint:allow-destructive dropping the table this migration's forward half
--   created. It holds only refresh bookkeeping; contract_stats_rollup itself
--   is kept and the previous full refresh overwrites it.

-- Restores prune_soroban_events as defined by migration 0036.
CREATE OR REPLACE FUNCTION prune_soroban_events(
    retention_days INT
) RETURNS TEXT LANGUAGE plpgsql AS $$
DECLARE
    cutoff_ts   TIMESTAMPTZ := NOW() - (retention_days || ' days')::INTERVAL;
    part_name   TEXT;
    part_max_ts TIMESTAMPTZ;
    dropped_count INT := 0;
BEGIN
    FOR part_name IN
        SELECT c.relname
        FROM pg_class c
        JOIN pg_inherits i ON i.inhrelid = c.oid
        JOIN pg_class p ON p.oid = i.inhparent
        WHERE p.relname = 'soroban_events'
          AND c.relname ~ '^soroban_events_p\d+_\d+$'
        ORDER BY c.relname
    LOOP
        EXECUTE format('SELECT MAX(ledger_timestamp) FROM %I', part_name)
        INTO part_max_ts;

        IF part_max_ts IS NOT NULL AND part_max_ts < cutoff_ts THEN
            EXECUTE format('DROP TABLE %I', part_name);
            dropped_count := dropped_count + 1;
        END IF;
    END LOOP;

    RETURN format('pruned %s partition(s) older than %s days', dropped_count, retention_days);
END;
$$;

DROP FUNCTION IF EXISTS request_contract_stats_reconcile(TEXT);
DROP TABLE IF EXISTS contract_stats_rollup_state;
