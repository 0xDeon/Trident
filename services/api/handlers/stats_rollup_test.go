package handlers

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Depo-dev/trident/services/api/validation"
	"github.com/jackc/pgx/v5/pgxpool"
)

// rollupNetwork is not used by any other database test, so these can assert
// on the whole network's rollup.
const rollupNetwork = "futurenet"

// rollupFixture drives contract_stats_rollup against a real database. Opt-in
// like the Rust indexer's DB tests: skipped unless TEST_DATABASE_URL is set.
type rollupFixture struct {
	t    *testing.T
	ctx  context.Context
	pool *pgxpool.Pool
	seq  int
}

func newRollupFixture(t *testing.T) *rollupFixture {
	t.Helper()
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), dbURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	f := &rollupFixture{t: t, ctx: context.Background(), pool: pool}
	f.reset()
	t.Cleanup(func() {
		f.reset()
		pool.Close()
	})
	return f
}

func (f *rollupFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatalf("exec %q: %v", sql, err)
	}
}

func (f *rollupFixture) reset() {
	f.t.Helper()
	f.exec("DELETE FROM soroban_events WHERE network = $1", rollupNetwork)
	f.exec("DELETE FROM contract_stats_rollup WHERE network = $1", rollupNetwork)
	f.exec(`UPDATE contract_stats_rollup_state
		SET high_water_ledger = NULL, reconcile_requests = 0, reconcile_handled = 0,
		    reconcile_started_at = NULL, reconciled_at = NULL
		WHERE network = $1`, rollupNetwork)
	f.setCursor(0)
}

func (f *rollupFixture) setCursor(ledger int64) {
	f.t.Helper()
	f.exec(`INSERT INTO system_state (key, value) VALUES ('latest_ledger_cursor:' || $1, $2)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, rollupNetwork, fmt.Sprint(ledger))
}

// addEvent inserts one event committed `age` ago.
func (f *rollupFixture) addEvent(contract string, ledger int64, age time.Duration) {
	f.t.Helper()
	f.seq++
	f.exec(`INSERT INTO soroban_events
			(contract_id, ledger_sequence, ledger_timestamp, transaction_hash,
			 event_index, event_type, network, topics, data, created_at)
		VALUES ($1, $2, $3, $4, 0, 'contract', $5, '[]', '{}', $6)`,
		contract, ledger, time.Unix(1_700_000_000+ledger, 0).UTC(),
		fmt.Sprintf("rolluptx%d", f.seq), rollupNetwork, time.Now().Add(-age))
}

func (f *rollupFixture) refresh() {
	f.t.Helper()
	if err := RefreshContractStatsRollup(f.ctx, f.pool); err != nil {
		f.t.Fatalf("refresh: %v", err)
	}
}

// allowReconcile lets the next refresh recount without waiting out the gap.
func (f *rollupFixture) allowReconcile() {
	f.t.Helper()
	f.exec(`UPDATE contract_stats_rollup_state
		SET reconcile_started_at = NOW() - INTERVAL '2 hours' WHERE network = $1`, rollupNetwork)
}

// expect asserts the network's rollup is exactly want (contract -> count).
func (f *rollupFixture) expect(step string, want map[string]int64) {
	f.t.Helper()
	rows, err := f.pool.Query(f.ctx,
		"SELECT contract_id, event_count FROM contract_stats_rollup WHERE network = $1", rollupNetwork)
	if err != nil {
		f.t.Fatalf("%s: %v", step, err)
	}
	defer rows.Close()
	got := map[string]int64{}
	for rows.Next() {
		var contract string
		var count int64
		if err := rows.Scan(&contract, &count); err != nil {
			f.t.Fatalf("%s: %v", step, err)
		}
		got[contract] = count
	}
	if err := rows.Err(); err != nil {
		f.t.Fatalf("%s: %v", step, err)
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		f.t.Errorf("%s: rollup = %v, want %v", step, got, want)
	}
}

const longAgo = time.Hour

func TestContractStatsRollup_MatchesLiveAggregation(t *testing.T) {
	f := newRollupFixture(t)
	for _, ledger := range []int64{100, 101, 102} {
		f.addEvent("CA", ledger, longAgo)
	}
	f.addEvent("CB", 101, longAgo)
	f.setCursor(102)
	f.refresh() // first run: full count

	f.addEvent("CB", 103, longAgo)
	f.addEvent("CC", 2_500, longAgo) // more than one rollupStepLedgers away
	f.setCursor(2_500)
	f.refresh() // incremental

	params := &validation.QueryStatsParams{Network: rollupNetwork, Limit: 100}
	rollup, populated, err := queryContractStatsFromRollup(f.ctx, f.pool, params)
	if err != nil || !populated {
		t.Fatalf("rollup query: populated=%v err=%v", populated, err)
	}
	live, err := queryContractStats(f.ctx, f.pool, params, nil)
	if err != nil {
		t.Fatalf("live query: %v", err)
	}
	if len(rollup) != 3 || len(live) != 3 {
		t.Fatalf("got %d rollup and %d live rows, want 3 each", len(rollup), len(live))
	}
	for i := range live {
		if rollup[i].ContractID != live[i].ContractID ||
			rollup[i].EventCount != live[i].EventCount ||
			rollup[i].LastSeenLedger != live[i].LastSeenLedger {
			t.Errorf("row %d: rollup=%+v live=%+v", i, *rollup[i], *live[i])
		}
	}
}

// The incremental path must not re-read counted ledgers: that is what made the
// refresh cost grow with the table (issue #791). An event slipped in below the
// mark stays uncounted until a recount is requested.
func TestContractStatsRollup_ReadsOnlyNewLedgersUntilReconciled(t *testing.T) {
	f := newRollupFixture(t)
	f.addEvent("CA", 100, longAgo)
	f.setCursor(100)
	f.refresh()
	f.refresh()
	f.expect("repeated refresh does not double count", map[string]int64{"CA": 1})

	f.addEvent("CA", 50, longAgo)
	f.addEvent("CA", 101, longAgo)
	f.setCursor(101)
	f.refresh()
	f.expect("below the mark is not re-read", map[string]int64{"CA": 2})

	if err := RequestContractStatsReconcile(f.ctx, f.pool); err != nil {
		t.Fatalf("request: %v", err)
	}
	f.refresh()
	f.expect("recounts are spaced out", map[string]int64{"CA": 2})
	f.allowReconcile()
	f.refresh()
	f.expect("recount picks it up", map[string]int64{"CA": 3})
}

func TestContractStatsRollup_ReconcileAfterRetentionRemovesPrunedContracts(t *testing.T) {
	f := newRollupFixture(t)
	f.addEvent("CPRUNED", 10, longAgo)
	f.addEvent("CA", 10, longAgo)
	f.addEvent("CA", 20, longAgo)
	f.setCursor(20)
	f.refresh()
	f.expect("before retention", map[string]int64{"CA": 2, "CPRUNED": 1})

	f.exec("DELETE FROM soroban_events WHERE network = $1 AND ledger_sequence <= 10", rollupNetwork)
	if err := RequestContractStatsReconcile(f.ctx, f.pool); err != nil {
		t.Fatalf("request: %v", err)
	}
	f.allowReconcile()
	f.refresh()
	f.expect("after retention", map[string]int64{"CA": 1})
}

// A ledger's events can be committed in several pages, so counting the newest
// ledger too early would move the mark past rows that have not landed yet.
func TestContractStatsRollup_WaitsForTheNewestLedgerToSettle(t *testing.T) {
	f := newRollupFixture(t)
	f.addEvent("CA", 100, longAgo)
	f.addEvent("CA", 101, 0)
	f.setCursor(101)
	f.refresh()
	f.expect("newest ledger held back", map[string]int64{"CA": 1})

	f.addEvent("CA", 101, 0) // second page of the same ledger
	f.exec("UPDATE soroban_events SET created_at = NOW() - INTERVAL '1 minute' WHERE network = $1", rollupNetwork)
	f.refresh()
	f.expect("settled", map[string]int64{"CA": 3})
}

func TestContractStatsRollup_RecountsWhenTheCursorMovesBack(t *testing.T) {
	f := newRollupFixture(t)
	f.addEvent("CA", 100, longAgo)
	f.addEvent("CA", 110, longAgo)
	f.setCursor(110)
	f.refresh()

	f.exec("DELETE FROM soroban_events WHERE network = $1 AND ledger_sequence > 105", rollupNetwork)
	f.setCursor(105)
	f.allowReconcile()
	f.refresh()
	f.expect("after rollback", map[string]int64{"CA": 1})
}

func TestContractStatsRollup_OnlyOneReplicaRefreshes(t *testing.T) {
	f := newRollupFixture(t)
	f.addEvent("CA", 100, longAgo)
	f.setCursor(100)

	other, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := other.Exec(f.ctx, "SELECT pg_advisory_xact_lock($1, $2)", rollupLockClass, rollupLockID); err != nil {
		t.Fatalf("lock: %v", err)
	}
	f.refresh()
	f.expect("another replica holds the lock", map[string]int64{})

	// Ending the transaction must be enough to hand the lock over.
	if err := other.Rollback(f.ctx); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.refresh()
	f.expect("lock released", map[string]int64{"CA": 1})
}
