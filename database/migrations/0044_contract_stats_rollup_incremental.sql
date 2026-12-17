-- Migration 0044: incremental refresh of contract_stats_rollup (issue #791).
--
-- The rollup was recomputed from all of soroban_events every 60 seconds. It is
-- now advanced from a per-network high-water mark, so a refresh reads only the
-- ledgers indexed since the previous one.
--
-- Ledgers at or below the mark are never re-read by the incremental path, so
-- anything that changes them (retention, a reorg, a backfill) has to ask for a
-- full recount through request_contract_stats_reconcile(). Requests are a
-- counter rather than a flag: a recount acknowledges the value it read before
-- scanning, so a request committed while it runs is not lost.
--
-- Numbered 0044 because 0039-0043 are taken by open PR #919.

CREATE TABLE IF NOT EXISTS contract_stats_rollup_state (
    network               TEXT        PRIMARY KEY,
    -- Every event with ledger_sequence <= this is counted. NULL until the
    -- first recount.
    high_water_ledger     BIGINT,
    reconcile_requests    BIGINT      NOT NULL DEFAULT 0,
    reconcile_handled     BIGINT      NOT NULL DEFAULT 0,
    -- Start of the latest recount, successful or not; spaces out retries.
    reconcile_started_at  TIMESTAMPTZ,
    reconciled_at         TIMESTAMPTZ,
    CONSTRAINT chk_contract_stats_rollup_state_network
        CHECK (network IN ('mainnet', 'testnet', 'futurenet', 'sandbox'))
);

INSERT INTO contract_stats_rollup_state (network)
VALUES ('mainnet'), ('testnet'), ('futurenet'), ('sandbox')
ON CONFLICT (network) DO NOTHING;

-- NULL requests a recount of every network.
CREATE OR REPLACE FUNCTION request_contract_stats_reconcile(
    target_network TEXT DEFAULT NULL
) RETURNS VOID LANGUAGE sql AS $$
    UPDATE contract_stats_rollup_state
    SET reconcile_requests = reconcile_requests + 1
    WHERE target_network IS NULL OR network = target_network;
$$;

-- Same as migration 0036, plus the recount request when a partition is dropped.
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

    IF dropped_count > 0 THEN
        PERFORM request_contract_stats_reconcile();
    END IF;

    RETURN format('pruned %s partition(s) older than %s days', dropped_count, retention_days);
END;
$$;
