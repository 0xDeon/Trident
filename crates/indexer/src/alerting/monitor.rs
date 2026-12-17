//! Evaluates alerts on a timer of its own (issue #786).
//!
//! Evaluation used to be the last step of a successful poll, so an RPC outage
//! — the main reason lag grows — also silenced the lag alert, and webhooks
//! were posted inline, so a slow endpoint delayed ingestion.
//!
//! [`AlertMonitor::run`] decides what to send; a second task posts it. They
//! are joined by a bounded queue, so a hung endpoint delays only other
//! webhooks, never evaluation or polling.

use std::collections::HashSet;
use std::sync::{Arc, Mutex, PoisonError};
use std::time::Duration;

use chrono::{DateTime, Utc};
use sqlx::PgPool;
use tokio::sync::mpsc;
use tokio::time::{interval_at, timeout, Instant, MissedTickBehavior};
use tokio_util::sync::CancellationToken;

use super::{AlertContext, AlertKind, AlertState, Alerter, Notification};
use crate::{db, metrics::AVG_LEDGER_CLOSE_SECONDS, rpc::RpcClient};

/// How often alert conditions are evaluated.
pub const EVALUATION_INTERVAL: Duration = Duration::from_secs(10);

/// Webhooks waiting to be posted. One per [`AlertKind`] can be outstanding, so
/// this is headroom for new kinds; a full queue drops the webhook and the next
/// evaluation plans it again.
const QUEUE_CAPACITY: usize = 16;

/// Bound on each evaluation's database reads. Alerts must still go out when
/// the database is the thing that is hung.
const DB_TIMEOUT: Duration = Duration::from_secs(5);

/// The poll loop's position, shared with the alert monitor.
#[derive(Debug, Default)]
pub struct IngestProgress(Mutex<Position>);

#[derive(Debug, Default, Clone, Copy)]
struct Position {
    cursor: u64,
    /// Last chain tip reported by the RPC, and when.
    tip: Option<(u64, DateTime<Utc>)>,
}

impl IngestProgress {
    pub fn record_cursor(&self, cursor: u64) {
        self.lock().cursor = cursor;
    }

    pub fn record_tip(&self, tip: u64) {
        self.lock().tip = Some((tip, Utc::now()));
    }

    /// Use the cursor at the last successful poll as a starting point when the
    /// RPC has not answered yet. The real tip was at or past it, so this can
    /// only underestimate lag.
    fn seed_tip(&self, last_poll_at: DateTime<Utc>) {
        let mut position = self.lock();
        if position.tip.is_none() && position.cursor > 0 {
            position.tip = Some((position.cursor, last_poll_at));
        }
    }

    fn lock(&self) -> std::sync::MutexGuard<'_, Position> {
        self.0.lock().unwrap_or_else(PoisonError::into_inner)
    }
}

impl Position {
    /// The estimated current tip, and the age of the observation behind it.
    ///
    /// The tip has to be extrapolated: with the RPC down the last reported one
    /// is frozen, so lag measured against it would never grow.
    fn estimated_tip(&self, now: DateTime<Utc>) -> Option<(u64, Duration)> {
        let (tip, observed_at) = self.tip?;
        let age = (now - observed_at).to_std().unwrap_or(Duration::ZERO);
        let closed_since = (age.as_secs_f64() / AVG_LEDGER_CLOSE_SECONDS) as u64;
        Some((tip.saturating_add(closed_since), age))
    }
}

pub struct AlertMonitor {
    db: PgPool,
    alerter: Arc<Alerter>,
    rpc: Arc<RpcClient>,
    progress: Arc<IngestProgress>,
    network: String,
    lag_threshold: u64,
    interval: Duration,
    state: AlertState,
    /// Kinds queued or being posted; not planned again until they finish.
    in_flight: HashSet<AlertKind>,
}

impl AlertMonitor {
    pub fn new(
        db: PgPool,
        alerter: Arc<Alerter>,
        rpc: Arc<RpcClient>,
        progress: Arc<IngestProgress>,
        network: String,
        lag_threshold: u64,
        interval: Duration,
    ) -> Self {
        Self {
            db,
            alerter,
            rpc,
            progress,
            network,
            lag_threshold,
            interval,
            state: AlertState::default(),
            in_flight: HashSet::new(),
        }
    }

    /// Runs until `shutdown` is cancelled.
    pub async fn run(mut self, shutdown: CancellationToken) {
        match timeout(DB_TIMEOUT, db::get_last_poll_at(&self.db, &self.network)).await {
            Ok(Ok(Some(at))) => self.progress.seed_tip(at),
            Ok(Ok(None)) => {}
            Ok(Err(e)) => tracing::warn!(error = %e, "Failed to read the last poll time"),
            Err(_) => tracing::warn!("Timed out reading the last poll time"),
        }

        let (queue, mut pending) = mpsc::channel::<Notification>(QUEUE_CAPACITY);
        let (report, mut results) = mpsc::channel::<(Notification, bool)>(QUEUE_CAPACITY);
        let alerter = Arc::clone(&self.alerter);
        let delivery = tokio::spawn(async move {
            while let Some(notification) = pending.recv().await {
                let delivered = alerter.deliver(&notification).await;
                if report.send((notification, delivered)).await.is_err() {
                    break;
                }
            }
        });

        // The first evaluation waits one interval so a restart gets a chance
        // to poll before its backlog is judged.
        let mut ticker = interval_at(Instant::now() + self.interval, self.interval);
        ticker.set_missed_tick_behavior(MissedTickBehavior::Delay);
        loop {
            tokio::select! {
                _ = shutdown.cancelled() => break,
                Some((notification, delivered)) = results.recv() => {
                    self.finish(notification, delivered).await;
                }
                _ = ticker.tick() => self.evaluate(&queue).await,
            }
        }
        delivery.abort();
    }

    async fn evaluate(&mut self, queue: &mpsc::Sender<Notification>) {
        // The lag fields live in system_state so they survive a restart and
        // are shared with other replicas. If that read fails, carry on with
        // the in-memory copy rather than going silent.
        match timeout(DB_TIMEOUT, db::get_alert_state(&self.db, &self.network)).await {
            Ok(Ok(stored)) => {
                self.state.alert_fired = stored.alert_fired;
                self.state.last_alert_at = stored.last_alert_at;
            }
            Ok(Err(e)) => tracing::warn!(error = %e, "Failed to read alert state"),
            Err(_) => tracing::warn!("Timed out reading alert state"),
        }
        let default_partition_row_count =
            match timeout(DB_TIMEOUT, db::default_partition_row_count(&self.db)).await {
                Ok(Ok(count)) => count,
                Ok(Err(e)) => {
                    tracing::warn!(error = %e, "Failed to read soroban_events_default row count");
                    None
                }
                Err(_) => {
                    tracing::warn!("Timed out reading soroban_events_default row count");
                    None
                }
            };

        let position = *self.progress.lock();
        let tip = position.estimated_tip(Utc::now());
        let ctx = AlertContext {
            last_ledger_indexed: position.cursor,
            chain_tip_ledger: tip.map(|(ledger, _)| ledger),
            chain_tip_age: tip.map_or(Duration::ZERO, |(_, age)| age),
            lag_threshold: self.lag_threshold,
            network: self.network.clone(),
            rpc_all_degraded: self.rpc.health_scorer().all_degraded(),
            default_partition_row_count,
        };

        for notification in self.alerter.plan(&ctx, &self.state) {
            let kind = notification.kind();
            if self.in_flight.contains(&kind) {
                continue;
            }
            match queue.try_send(notification) {
                Ok(()) => {
                    self.in_flight.insert(kind);
                }
                Err(e) => {
                    tracing::warn!(?kind, error = %e, "Alert webhook not queued; will retry");
                }
            }
        }
    }

    async fn finish(&mut self, notification: Notification, delivered: bool) {
        let kind = notification.kind();
        self.in_flight.remove(&kind);
        if !delivered {
            return;
        }
        notification.mark_delivered(&mut self.state);
        if kind == AlertKind::Lag {
            let save = db::set_alert_state(&self.db, &self.network, &self.state);
            match timeout(DB_TIMEOUT, save).await {
                Ok(Ok(())) => {}
                Ok(Err(e)) => tracing::warn!(error = %e, "Failed to persist alert state"),
                Err(_) => tracing::warn!("Timed out persisting alert state"),
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn estimated_tip_keeps_advancing_after_the_last_observation() {
        let now = Utc::now();
        let position = Position {
            cursor: 1_000,
            tip: Some((1_000, now - chrono::Duration::seconds(1_500))),
        };
        assert_eq!(
            position.estimated_tip(now),
            Some((1_300, Duration::from_secs(1_500)))
        );
    }

    #[test]
    fn tip_is_unknown_until_observed_or_seeded() {
        let progress = IngestProgress::default();
        // Never indexed anything: there is no position to estimate from.
        progress.seed_tip(Utc::now());
        assert!(progress.lock().estimated_tip(Utc::now()).is_none());

        progress.record_cursor(500);
        progress.seed_tip(Utc::now());
        assert_eq!(progress.lock().tip.unwrap().0, 500);
    }

    #[test]
    fn seeding_never_replaces_a_real_observation() {
        let progress = IngestProgress::default();
        progress.record_cursor(500);
        progress.record_tip(900);
        progress.seed_tip(Utc::now() - chrono::Duration::days(1));
        assert_eq!(progress.lock().tip.unwrap().0, 900);
    }
}
