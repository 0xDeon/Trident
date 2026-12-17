package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// contract_stats_rollup refresh (issues #257, #791).
//
// A refresh aggregates only the ledgers between contract_stats_rollup_state's
// high-water mark and the indexer's cursor, so its cost follows the number of
// new events, not the size of soroban_events. Two things keep that correct:
//
//   - The newest ledger is left out until it has settled (rollupSettleDelay),
//     because one ledger's events can be committed in more than one page.
//   - Changes at or below the mark (retention, reorgs, backfills) are fixed by
//     a full recount, run on request and at least once per
//     rollupReconcileInterval.

const (
	// rollupLockClass/rollupLockID identify the advisory lock that makes the
	// refresh single-runner across replicas.
	rollupLockClass = 123456789
	rollupLockID    = 101

	// rollupStepLedgers bounds one incremental transaction, so catching up
	// after downtime makes progress in steps instead of timing out as one.
	rollupStepLedgers = 1000

	// rollupIncrementalBudget bounds one incremental pass over a network.
	rollupIncrementalBudget = 30 * time.Second

	// rollupSettleDelay is how long the cursor's own ledger must go without a
	// new row before it is counted.
	rollupSettleDelay = 30 * time.Second

	// rollupReconcileInterval is the longest a network goes without a recount.
	// It catches changes nobody requests one for, such as a replayed
	// dead-lettered event.
	rollupReconcileInterval = 24 * time.Hour

	// rollupReconcileMinGap spaces recounts out, including failed ones, since
	// each reads the whole network's history.
	rollupReconcileMinGap = time.Hour

	// rollupReconcileTimeout replaces the pool's 30s statement_timeout for the
	// recount, which is expected to outlast it at mainnet volume.
	rollupReconcileTimeout = 30 * time.Minute
)

// rollupAggregateColumns is shared by both refresh paths so they cannot
// disagree about what is counted.
const rollupAggregateColumns = `
		contract_id,
		network,
		COUNT(*)                                          AS event_count,
		COUNT(*) FILTER (WHERE event_type = 'contract')   AS contract_event_count,
		COUNT(*) FILTER (WHERE event_type = 'system')     AS system_event_count,
		COUNT(*) FILTER (WHERE event_type = 'diagnostic') AS diagnostic_event_count,
		MIN(ledger_sequence)                              AS first_seen_ledger,
		MAX(ledger_sequence)                              AS last_seen_ledger,
		MAX(ledger_timestamp)                             AS last_seen_at`

// rollupIncrementSQL adds the events in ($2, $3] to the rollup.
//
// `network || ''` keeps the planner off idx_soroban_events_network. It likes to
// BitmapAnd that index with the ledger range, which reads an index entry for
// every event of the network and makes the cost grow with the table again.
const rollupIncrementSQL = `
	INSERT INTO contract_stats_rollup AS r (
		contract_id, network, event_count, contract_event_count, system_event_count,
		diagnostic_event_count, first_seen_ledger, last_seen_ledger, last_seen_at, refreshed_at
	)
	SELECT` + rollupAggregateColumns + `,
		NOW()
	FROM soroban_events
	WHERE network || '' = $1 AND ledger_sequence > $2 AND ledger_sequence <= $3
	GROUP BY contract_id, network
	ON CONFLICT (contract_id, network) DO UPDATE SET
		event_count            = r.event_count + EXCLUDED.event_count,
		contract_event_count   = r.contract_event_count + EXCLUDED.contract_event_count,
		system_event_count     = r.system_event_count + EXCLUDED.system_event_count,
		diagnostic_event_count = r.diagnostic_event_count + EXCLUDED.diagnostic_event_count,
		first_seen_ledger      = LEAST(r.first_seen_ledger, EXCLUDED.first_seen_ledger),
		last_seen_ledger       = GREATEST(r.last_seen_ledger, EXCLUDED.last_seen_ledger),
		last_seen_at           = GREATEST(r.last_seen_at, EXCLUDED.last_seen_at),
		refreshed_at           = EXCLUDED.refreshed_at
`

// rollupReconcileSQL replaces a network's rollup with a recount of every event
// up to $2, and removes contracts that no longer have any.
const rollupReconcileSQL = `
	WITH counted AS MATERIALIZED (
		SELECT` + rollupAggregateColumns + `
		FROM soroban_events
		WHERE network = $1 AND ledger_sequence <= $2
		GROUP BY contract_id, network
	), upserted AS (
		INSERT INTO contract_stats_rollup (
			contract_id, network, event_count, contract_event_count, system_event_count,
			diagnostic_event_count, first_seen_ledger, last_seen_ledger, last_seen_at, refreshed_at
		)
		SELECT counted.*, NOW() FROM counted
		ON CONFLICT (contract_id, network) DO UPDATE SET
			event_count            = EXCLUDED.event_count,
			contract_event_count   = EXCLUDED.contract_event_count,
			system_event_count     = EXCLUDED.system_event_count,
			diagnostic_event_count = EXCLUDED.diagnostic_event_count,
			first_seen_ledger      = EXCLUDED.first_seen_ledger,
			last_seen_ledger       = EXCLUDED.last_seen_ledger,
			last_seen_at           = EXCLUDED.last_seen_at,
			refreshed_at           = EXCLUDED.refreshed_at
	)
	DELETE FROM contract_stats_rollup r
	WHERE r.network = $1
	  AND NOT EXISTS (SELECT 1 FROM counted c WHERE c.contract_id = r.contract_id)
`

// rollupSettledLedgerSQL returns the newest ledger that is safe to count. It
// starts from the indexer's cursor rather than MAX(ledger_sequence): no index
// covers (network, ledger_sequence), so that MAX could walk every row of
// another network with higher ledger numbers.
const rollupSettledLedgerSQL = `
	SELECT c.ledger - CASE WHEN EXISTS (
		SELECT 1 FROM soroban_events e
		WHERE e.ledger_sequence = c.ledger
		  AND e.network || '' = $1 -- see rollupIncrementSQL
		  AND e.created_at > NOW() - make_interval(secs => $2)
	) THEN 1 ELSE 0 END
	FROM (
		SELECT value::bigint AS ledger
		FROM system_state
		WHERE key = 'latest_ledger_cursor:' || $1 AND value ~ '^[0-9]+$'
	) c
`

// RefreshContractStatsRollup brings contract_stats_rollup up to date for every
// network. Safe to call from every replica: a network another replica is
// already refreshing is skipped. One network's failure does not stop the rest.
func RefreshContractStatsRollup(ctx context.Context, db *pgxpool.Pool) error {
	rows, err := db.Query(ctx, "SELECT network FROM contract_stats_rollup_state ORDER BY network")
	if err != nil {
		return fmt.Errorf("list rollup networks: %w", err)
	}
	networks, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("list rollup networks: %w", err)
	}

	var errs []error
	for _, network := range networks {
		if err := refreshNetworkRollup(ctx, db, network); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", network, err))
		}
	}
	return errors.Join(errs...)
}

// RequestContractStatsReconcile asks for a recount of every network. Call it
// after deleting from soroban_events.
func RequestContractStatsReconcile(ctx context.Context, db *pgxpool.Pool) error {
	_, err := db.Exec(ctx, "SELECT request_contract_stats_reconcile()")
	return err
}

func refreshNetworkRollup(ctx context.Context, db *pgxpool.Pool, network string) error {
	due, err := claimReconcile(ctx, db, network)
	if err != nil {
		return fmt.Errorf("check reconcile: %w", err)
	}
	if due {
		if err := reconcileNetworkRollup(ctx, db, network); err != nil {
			return fmt.Errorf("reconcile: %w", err)
		}
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, rollupIncrementalBudget)
	defer cancel()
	for {
		more, err := advanceNetworkRollup(ctx, db, network)
		if err != nil {
			return fmt.Errorf("advance: %w", err)
		}
		if !more {
			return nil
		}
	}
}

// withRollupLock runs fn in a transaction holding the rollup's advisory lock,
// or returns without running it if another replica holds the lock.
//
// The lock is transaction-scoped on purpose. A session lock taken through the
// pool can be released on a different connection, which leaves it held, and it
// does not work at all behind PgBouncer in transaction mode.
func withRollupLock(ctx context.Context, db *pgxpool.Pool, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx,
			"SELECT pg_try_advisory_xact_lock($1, $2)", rollupLockClass, rollupLockID,
		).Scan(&locked); err != nil {
			return fmt.Errorf("take rollup lock: %w", err)
		}
		if !locked {
			return nil
		}
		return fn(tx)
	})
}

// settledLedger returns 0 for a network the indexer has never run on.
func settledLedger(ctx context.Context, tx pgx.Tx, network string) (int64, error) {
	var ledger int64
	err := tx.QueryRow(ctx, rollupSettledLedgerSQL, network, rollupSettleDelay.Seconds()).Scan(&ledger)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return max(ledger, 0), err
}

// claimReconcile reports whether a recount is due and records the attempt. The
// claim commits before the recount starts, so one that fails or is killed
// still waits rollupReconcileMinGap before it is tried again.
func claimReconcile(ctx context.Context, db *pgxpool.Pool, network string) (bool, error) {
	claimed := false
	err := withRollupLock(ctx, db, func(tx pgx.Tx) error {
		settled, err := settledLedger(ctx, tx, network)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE contract_stats_rollup_state
			SET reconcile_started_at = NOW()
			WHERE network = $1
			  AND (reconcile_started_at IS NULL
			       OR reconcile_started_at < NOW() - make_interval(secs => $3))
			  AND (
			       (high_water_ledger IS NULL AND $2 > 0)
			       -- The cursor moved back: counted events were rolled back.
			       OR high_water_ledger > $2
			       OR (high_water_ledger IS NOT NULL
			           AND (reconcile_requests > reconcile_handled
			                OR reconciled_at < NOW() - make_interval(secs => $4)))
			  )
		`, network, settled, rollupReconcileMinGap.Seconds(), rollupReconcileInterval.Seconds())
		claimed = err == nil && tag.RowsAffected() > 0
		return err
	})
	return claimed && err == nil, err
}

// reconcileNetworkRollup recounts one network from scratch.
func reconcileNetworkRollup(ctx context.Context, db *pgxpool.Pool, network string) error {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, rollupReconcileTimeout)
	defer cancel()
	return withRollupLock(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, fmt.Sprintf(
			"SET LOCAL statement_timeout = %d", rollupReconcileTimeout.Milliseconds(),
		)); err != nil {
			return err
		}
		// Read before the scan: a request that commits later is left pending.
		// The row is not locked until the end, so requesters (including the
		// indexer's reorg rollback) never wait for the scan.
		var requests int64
		if err := tx.QueryRow(ctx,
			"SELECT reconcile_requests FROM contract_stats_rollup_state WHERE network = $1", network,
		).Scan(&requests); err != nil {
			return err
		}
		settled, err := settledLedger(ctx, tx, network)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, rollupReconcileSQL, network, settled); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE contract_stats_rollup_state
			SET high_water_ledger = $2, reconcile_handled = $3, reconciled_at = NOW()
			WHERE network = $1
		`, network, settled, requests); err != nil {
			return err
		}
		slog.Info("contract stats rollup reconciled",
			"network", network, "through_ledger", settled, "duration", time.Since(start))
		return nil
	})
}

// advanceNetworkRollup counts the next step of settled ledgers and reports
// whether more remain. The counts and the mark commit together, so an
// interrupted step is neither lost nor counted twice.
func advanceNetworkRollup(ctx context.Context, db *pgxpool.Pool, network string) (bool, error) {
	more := false
	err := withRollupLock(ctx, db, func(tx pgx.Tx) error {
		var mark *int64
		if err := tx.QueryRow(ctx,
			"SELECT high_water_ledger FROM contract_stats_rollup_state WHERE network = $1", network,
		).Scan(&mark); err != nil {
			return err
		}
		settled, err := settledLedger(ctx, tx, network)
		if err != nil {
			return err
		}
		if mark == nil || settled <= *mark {
			return nil
		}
		upTo := min(settled, *mark+rollupStepLedgers)
		if _, err := tx.Exec(ctx, rollupIncrementSQL, network, *mark, upTo); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			"UPDATE contract_stats_rollup_state SET high_water_ledger = $2 WHERE network = $1",
			network, upTo,
		); err != nil {
			return err
		}
		more = upTo < settled
		return nil
	})
	return more && err == nil, err
}
