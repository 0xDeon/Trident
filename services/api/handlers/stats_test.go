package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Depo-dev/trident/services/api/validation"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// mockStatsDB implements DBPool for stats handler tests.
type mockStatsDB struct {
	lastLedger  *int64
	eventsTotal *int64
	eventsLast  *int64
	pollMs      *int64
	lastPollAt  *time.Time
	scanErr     error
}

func (m *mockStatsDB) QueryRow(_ context.Context, _ string, _ ...any) pgx.Row {
	return &mockStatsRow{m: m}
}

func (m *mockStatsDB) Ping(_ context.Context) error {
	return nil
}

func (m *mockStatsDB) Query(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
	return nil, nil
}

type mockStatsRow struct{ m *mockStatsDB }

func (r *mockStatsRow) Scan(dest ...any) error {
	if r.m.scanErr != nil {
		return r.m.scanErr
	}
	if len(dest) != 5 {
		return fmt.Errorf("expected 5 dest, got %d", len(dest))
	}
	*dest[0].(**int64) = r.m.lastLedger
	*dest[1].(**int64) = r.m.eventsTotal
	*dest[2].(**int64) = r.m.eventsLast
	*dest[3].(**int64) = r.m.pollMs
	*dest[4].(**time.Time) = r.m.lastPollAt
	return nil
}

func resetChainTipCache() {
	globalChainTipCache.mu.Lock()
	globalChainTipCache.ledger = nil
	globalChainTipCache.fetchedAt = time.Time{}
	globalChainTipCache.mu.Unlock()
}

func setChainTip(seq int64) {
	globalChainTipCache.mu.Lock()
	globalChainTipCache.ledger = &seq
	globalChainTipCache.fetchedAt = time.Now()
	globalChainTipCache.mu.Unlock()
}

func statsReq() *http.Request {
	return httptest.NewRequest(http.MethodGet, "/v1/stats/indexer", nil)
}

func TestIndexerStats_NilDB_Returns503(t *testing.T) {
	rec := httptest.NewRecorder()
	IndexerStats(nil).ServeHTTP(rec, statsReq())
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %d", rec.Code)
	}
}

func TestIndexerStats_Stalled_Returns503(t *testing.T) {
	stale := time.Now().Add(-90 * time.Second)
	resetChainTipCache()

	rec := httptest.NewRecorder()
	IndexerStats(&mockStatsDB{lastPollAt: &stale}).ServeHTTP(rec, statsReq())

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("stalled: want 503, got %d", rec.Code)
	}
	var resp IndexerStatsResponse
	_ = json.NewDecoder(rec.Body).Decode(&resp)
	if resp.Status != "stalled" {
		t.Errorf("want status=stalled, got %q", resp.Status)
	}
}

func TestIndexerStats_NullLastPollAt_IsStalled(t *testing.T) {
	resetChainTipCache()
	rec := httptest.NewRecorder()
	IndexerStats(&mockStatsDB{}).ServeHTTP(rec, statsReq())

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("null poll: want 503, got %d", rec.Code)
	}
	var resp IndexerStatsResponse
	_ = json.NewDecoder(rec.Body).Decode(&resp)
	if resp.Status != "stalled" {
		t.Errorf("want stalled, got %q", resp.Status)
	}
}

func TestIndexerStats_Healthy_Returns200(t *testing.T) {
	now := time.Now()
	ledger := int64(1000)
	total := int64(50000)
	last := int64(42)
	ms := int64(120)
	db := &mockStatsDB{lastLedger: &ledger, eventsTotal: &total, eventsLast: &last, pollMs: &ms, lastPollAt: &now}
	setChainTip(1005)

	rec := httptest.NewRecorder()
	IndexerStats(db).ServeHTTP(rec, statsReq())

	if rec.Code != http.StatusOK {
		t.Fatalf("healthy: want 200, got %d — body: %s", rec.Code, rec.Body.String())
	}
	var resp IndexerStatsResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatal("decode:", err)
	}
	if resp.Status != "healthy" {
		t.Errorf("want healthy, got %q", resp.Status)
	}
	if resp.LastLedgerIndexed == nil || *resp.LastLedgerIndexed != 1000 {
		t.Errorf("last_ledger_indexed: got %v", resp.LastLedgerIndexed)
	}
	if resp.ChainTipLedger == nil || *resp.ChainTipLedger != 1005 {
		t.Errorf("chain_tip_ledger: got %v", resp.ChainTipLedger)
	}
	if resp.LagLedgers == nil || *resp.LagLedgers != 5 {
		t.Errorf("lag_ledgers: want 5, got %v", resp.LagLedgers)
	}
	if resp.EventsIndexedTotal == nil || *resp.EventsIndexedTotal != 50000 {
		t.Errorf("events_indexed_total: got %v", resp.EventsIndexedTotal)
	}
}

func TestIndexerStats_Lagging_Returns200(t *testing.T) {
	now := time.Now()
	ledger := int64(1000)
	setChainTip(1020) // 20 ahead — lagging (>10)

	rec := httptest.NewRecorder()
	IndexerStats(&mockStatsDB{lastLedger: &ledger, lastPollAt: &now}).ServeHTTP(rec, statsReq())

	if rec.Code != http.StatusOK {
		t.Fatalf("lagging: want 200, got %d", rec.Code)
	}
	var resp IndexerStatsResponse
	_ = json.NewDecoder(rec.Body).Decode(&resp)
	if resp.Status != "lagging" {
		t.Errorf("want lagging, got %q", resp.Status)
	}
}

func TestIndexerStats_NilChainTip_LagIsNil(t *testing.T) {
	now := time.Now()
	ledger := int64(500)
	resetChainTipCache() // STELLAR_RPC_URL unset -> nil tip

	rec := httptest.NewRecorder()
	IndexerStats(&mockStatsDB{lastLedger: &ledger, lastPollAt: &now}).ServeHTTP(rec, statsReq())

	if rec.Code != http.StatusOK {
		t.Fatalf("nil tip: want 200, got %d", rec.Code)
	}
	var resp IndexerStatsResponse
	_ = json.NewDecoder(rec.Body).Decode(&resp)
	if resp.ChainTipLedger != nil {
		t.Errorf("chain_tip_ledger: want nil, got %v", resp.ChainTipLedger)
	}
	if resp.LagLedgers != nil {
		t.Errorf("lag_ledgers: want nil when tip unknown, got %v", resp.LagLedgers)
	}
}

func TestIndexerStats_LastPollAt_RFC3339(t *testing.T) {
	ts := time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC)
	resetChainTipCache()

	rec := httptest.NewRecorder()
	IndexerStats(&mockStatsDB{lastPollAt: &ts}).ServeHTTP(rec, statsReq())

	var resp IndexerStatsResponse
	_ = json.NewDecoder(rec.Body).Decode(&resp)
	if resp.LastPollAt == nil {
		t.Fatal("last_poll_at should not be nil")
	}
	if *resp.LastPollAt != "2025-01-15T12:00:00Z" {
		t.Errorf("last_poll_at: got %q, want RFC3339 UTC", *resp.LastPollAt)
	}
}

func TestIndexerStats_DBError_Returns503(t *testing.T) {
	db := &mockStatsDB{scanErr: fmt.Errorf("connection reset")}
	resetChainTipCache()

	rec := httptest.NewRecorder()
	IndexerStats(db).ServeHTTP(rec, statsReq())

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("db error: want 503, got %d", rec.Code)
	}
}

// TestIndexerStats_PoolExhausted_DegradesGracefully is the acceptance test
// for issue #690: a real pgxpool with every connection already held must
// make a request that can't acquire one fail with a clear, bounded-time
// error, not hang or panic. mockStatsDB above proves the handler's generic
// query-error-to-503 path works, but says nothing about what actually
// happens against a real exhausted pgxpool.Pool, which is the gap this
// issue names.
//
// pgxpool has no AcquireTimeout setting (confirmed against the pinned pgx
// v5.10.0): Pool.Acquire blocks until its context is cancelled, so how long
// a caller waits on a full pool is bounded only by the context deadline the
// caller supplies. IndexerStats derives its own 5s timeout from the
// request's context (stats.go), so a request whose own context is already
// nearly expired is bounded by that shorter deadline instead -- this test
// uses that path so it completes in well under a second rather than
// actually waiting out the handler's 5s timeout.
//
// Opt-in like this file's other TEST_DATABASE_URL tests: skipped unless set,
// since the `go` CI job does not run a Postgres service for every job.
func TestIndexerStats_PoolExhausted_DegradesGracefully(t *testing.T) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	resetChainTipCache()

	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	// The one slot this pool will ever have, so acquiring it once below
	// deterministically exhausts the pool -- no concurrency or timing race
	// needed to reproduce "every connection is in use".
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}

	held, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire the pool's only connection: %v", err)
	}
	if got := pool.Stat().AcquiredConns(); got != 1 {
		t.Fatalf("pool must report exactly 1 acquired connection, got %d", got)
	}

	// A request whose own context is already almost expired: IndexerStats'
	// internal context.WithTimeout(r.Context(), 5*time.Second) only shortens
	// an already-longer deadline, it cannot extend this one, so the pool
	// acquire inside queryIndexerStats fails once this deadline passes
	// rather than after the handler's full 5s.
	reqCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req := statsReq().WithContext(reqCtx)

	start := time.Now()
	rec := httptest.NewRecorder()
	IndexerStats(pool).ServeHTTP(rec, req)
	elapsed := time.Since(start)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("pool exhausted: want 503, got %d, body: %s", rec.Code, rec.Body.String())
	}
	if elapsed > 2*time.Second {
		t.Fatalf("pool exhaustion must fail fast (bounded by the request's own deadline), took %v", elapsed)
	}

	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if body.Error.Code != "UNAVAILABLE" {
		t.Errorf("error.code = %q, want UNAVAILABLE", body.Error.Code)
	}

	// Releasing the held connection must let a subsequent request through:
	// this proves the earlier 503 was pool exhaustion recovering normally,
	// not the pool or the handler left in some broken state. Seed a fresh
	// last_poll_at first -- IndexerStats separately 503s on a stale/absent
	// one ("status": "stalled", see this handler's own doc comment), which
	// this test DB has by default with no real indexer ever having polled
	// against it, and that is a different, unrelated code path from the
	// pool-exhaustion one under test here.
	held.Release()
	_, err = pool.Exec(ctx,
		`INSERT INTO system_state (key, value, last_poll_at)
		 VALUES ('latest_ledger_cursor', '1', NOW())
		 ON CONFLICT (key) DO UPDATE SET last_poll_at = NOW()`,
	)
	if err != nil {
		t.Fatalf("seed system_state: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM system_state WHERE key = 'latest_ledger_cursor'")
	})

	rec2 := httptest.NewRecorder()
	IndexerStats(pool).ServeHTTP(rec2, statsReq())
	if rec2.Code != http.StatusOK {
		t.Fatalf("after releasing the held connection, want 200, got %d, body: %s", rec2.Code, rec2.Body.String())
	}
}

func TestMetricsHandler_ExposesAllThreeGauges(t *testing.T) {
	rec := httptest.NewRecorder()
	MetricsHandler(nil, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, metric := range []string{
		"trident_api_indexer_lag_ledgers",
		"trident_api_indexer_last_poll_timestamp_seconds",
		"trident_api_indexer_events_indexed",
	} {
		if !strings.Contains(body, metric) {
			t.Errorf("metric %q not found in /metrics output", metric)
		}
	}
}

// TestContractsStats_NoParams_Returns200 verifies default parameters work
func TestContractsStats_NoParams_Returns200(t *testing.T) {
	t.Skip("requires database and redis integration")
}

// TestContractsStats_InvalidLimit_Returns400 validates limit bounds
func TestContractsStats_InvalidLimit_Returns400(t *testing.T) {
	t.Skip("requires database and redis integration")
}

// TestContractsStats_CacheHit_Returns200 verifies Redis caching
func TestContractsStats_CacheHit_Returns200(t *testing.T) {
	t.Skip("requires database and redis integration")
}

// TestContractsStats_RequiresAuth validates auth middleware
func TestContractsStats_RequiresAuth(t *testing.T) {
	t.Skip("requires database and redis integration")
}

// TestQueryContractStats_KeysetPagination_TiedEventCountsNoSkipOrDuplicate is
// the regression test for issue #567: GET /v1/stats/contracts orders results
// by event_count DESC, which is not a total order, so paging with only
// event_count as the cursor position could skip or repeat rows whenever two
// or more contracts tie on event_count. queryContractStats already orders
// and predicates on (event_count DESC, contract_id DESC) — this test proves
// that tiebreaker actually holds across pages rather than asserting it from
// reading the SQL alone: five contracts share event_count=2, three more
// share event_count=1, paged two at a time end to end, and the full set must
// come back with no contract missing and none seen twice.
func TestQueryContractStats_KeysetPagination_TiedEventCountsNoSkipOrDuplicate(t *testing.T) {
	dbURL := os.Getenv("TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	runID := time.Now().UnixNano()
	// soroban_events.network is CHECK-constrained to a fixed enum (migration
	// 0031), so isolation between test runs comes from the contract_id
	// prefix, not a synthetic network value.
	const network = "testnet"

	// contractEventCounts: 5 contracts tied at event_count=2, 3 tied at
	// event_count=1 — both groups large enough that a limit=2 page cannot
	// avoid landing mid-tie at least once.
	contractEventCounts := map[string]int{}
	for i := 0; i < 5; i++ {
		contractEventCounts[fmt.Sprintf("CKEYSETTIE2_%d_%d", runID, i)] = 2
	}
	for i := 0; i < 3; i++ {
		contractEventCounts[fmt.Sprintf("CKEYSETTIE1_%d_%d", runID, i)] = 1
	}

	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, "DELETE FROM soroban_events WHERE network = $1", network)
	})

	seedEvent := `
		INSERT INTO soroban_events
			(contract_id, ledger_sequence, ledger_timestamp, transaction_hash,
			 event_index, event_type, network, topics, data)
		VALUES ($1, $2, $3, $4, 0, 'contract', $5, '[]', '{}')
	`
	seq := int64(200)
	for contractID, count := range contractEventCounts {
		for i := 0; i < count; i++ {
			ts := time.Unix(1_700_000_000+seq, 0).UTC()
			if _, err := pool.Exec(ctx, seedEvent, contractID, seq, ts, fmt.Sprintf("tx%d", seq), network); err != nil {
				t.Fatalf("seed event for %s: %v", contractID, err)
			}
			seq++
		}
	}

	const pageSize = 2
	params := &validation.QueryStatsParams{Network: network, Limit: pageSize}

	// network=testnet is shared with whatever else may be in this database,
	// so unrelated contracts can legitimately be interleaved in the result
	// set. Walk the real, full pagination sequence — a shared network is
	// exactly the situation where an incorrect cursor could skip or repeat a
	// row at a page boundary — but only assert about this test's own seeded
	// contracts, identified by the CKEYSETTIE prefix.
	isMine := func(contractID string) bool {
		_, ok := contractEventCounts[contractID]
		return ok
	}

	seen := map[string]int{}
	var mineOrder []string
	var after *statsKeyset
	for page := 0; ; page++ {
		if page > 2000 {
			t.Fatal("pagination did not terminate")
		}
		stats, err := queryContractStats(ctx, pool, params, after)
		if err != nil {
			t.Fatalf("page %d: query: %v", page, err)
		}
		hasMore := len(stats) > pageSize
		if hasMore {
			stats = stats[:pageSize]
		}
		if len(stats) > pageSize {
			t.Fatalf("page %d: returned %d rows, want at most limit=%d", page, len(stats), pageSize)
		}
		for _, cs := range stats {
			if isMine(cs.ContractID) {
				seen[cs.ContractID]++
				mineOrder = append(mineOrder, cs.ContractID)
			}
		}
		if !hasMore || len(stats) == 0 {
			break
		}
		last := stats[len(stats)-1]
		after = &statsKeyset{EventCount: last.EventCount, ContractID: last.ContractID}
		if len(seen) == len(contractEventCounts) {
			break
		}
	}

	if len(seen) != len(contractEventCounts) {
		t.Fatalf("saw %d of this test's own contracts across all pages, want %d (seen: %v)", len(seen), len(contractEventCounts), mineOrder)
	}
	for contractID, count := range seen {
		if count != 1 {
			t.Errorf("contract %s appeared %d times across pages, want exactly once (order: %v)", contractID, count, mineOrder)
		}
	}

	// Order itself must be non-increasing by event_count, and strictly
	// decreasing by contract_id within a tied event_count run — proving the
	// tiebreaker, not just eventual completeness, held across page
	// boundaries. This holds for this test's own contracts regardless of
	// what unrelated rows were interleaved between them.
	for i := 1; i < len(mineOrder); i++ {
		prevCount := contractEventCounts[mineOrder[i-1]]
		curCount := contractEventCounts[mineOrder[i]]
		if curCount > prevCount {
			t.Fatalf("position %d: event_count increased (%s=%d after %s=%d), order not preserved across a page boundary", i, mineOrder[i], curCount, mineOrder[i-1], prevCount)
		}
		if curCount == prevCount && mineOrder[i] >= mineOrder[i-1] {
			t.Fatalf("position %d: tied event_count=%d but contract_id did not strictly decrease (%s then %s)", i, curCount, mineOrder[i-1], mineOrder[i])
		}
	}
}
