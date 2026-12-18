//! Work queues: one per controller. Keys are de-duplicated, evaluations of one key never overlap,
//! failures are retried with the configured back-off (C-15, C-35), successes may ask for a periodic
//! re-evaluation.

use crate::config::Section;
use crate::ctx::Context;
use crate::duration::parse_std;
use crate::errors::Error;
use crate::types::RateLimiterConfig;
use async_trait::async_trait;
use std::collections::{HashMap, HashSet};
use std::sync::{Arc, Mutex};
use std::time::Duration;
use tokio::sync::{Notify, Semaphore};
use tokio::time::Instant;

/// Every controller of the program.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum ControllerId {
    ControllerConfiguration,
    ScmProvider,
    ClusterScmProvider,
    GitRepository,
    PromotionStrategy,
    ChangeTransferPolicy,
    ChangeTransferPolicyHistory,
    RestoreActiveCommit,
    PullRequest,
    CommitStatus,
    ArgoCDCommitStatus,
    DependentsSuccessfulCommitStatus,
    GitCommitStatus,
    ScheduledCommitStatus,
    TimedCommitStatus,
    WebRequestCommitStatus,
}

impl ControllerId {
    /// The ControllerConfiguration section whose work queue settings apply (C-15), if any.
    pub fn section(&self) -> Option<Section> {
        Some(match self {
            ControllerId::PromotionStrategy => Section::PromotionStrategy,
            ControllerId::ChangeTransferPolicy => Section::ChangeTransferPolicy,
            ControllerId::ChangeTransferPolicyHistory => Section::ChangeTransferPolicyHistory,
            ControllerId::RestoreActiveCommit => Section::RestoreActiveCommit,
            ControllerId::PullRequest => Section::PullRequest,
            ControllerId::CommitStatus => Section::CommitStatus,
            ControllerId::ArgoCDCommitStatus => Section::ArgoCDCommitStatus,
            ControllerId::DependentsSuccessfulCommitStatus => Section::DependentsSuccessfulCommitStatus,
            ControllerId::GitCommitStatus => Section::GitCommitStatus,
            ControllerId::ScheduledCommitStatus => Section::ScheduledCommitStatus,
            ControllerId::TimedCommitStatus => Section::TimedCommitStatus,
            ControllerId::WebRequestCommitStatus => Section::WebRequestCommitStatus,
            ControllerId::ControllerConfiguration
            | ControllerId::ScmProvider
            | ControllerId::ClusterScmProvider
            | ControllerId::GitRepository => return None,
        })
    }
}

/// Identifies one object: namespace (empty for cluster-scoped kinds) and name.
#[derive(Clone, Debug, PartialEq, Eq, Hash, PartialOrd, Ord)]
pub struct ObjectKey {
    pub namespace: String,
    pub name: String,
}

impl ObjectKey {
    pub fn new(namespace: impl Into<String>, name: impl Into<String>) -> Self {
        ObjectKey { namespace: namespace.into(), name: name.into() }
    }
    /// Key of a Kubernetes object.
    pub fn of<K: kube::Resource>(obj: &K) -> Self {
        let m = obj.meta();
        ObjectKey { namespace: m.namespace.clone().unwrap_or_default(), name: m.name.clone().unwrap_or_default() }
    }
}

impl std::fmt::Display for ObjectKey {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        if self.namespace.is_empty() {
            write!(f, "{}", self.name)
        } else {
            write!(f, "{}/{}", self.namespace, self.name)
        }
    }
}

/// What an evaluation asks for afterwards.
/// - `Ok(None)`: success, no periodic re-evaluation.
/// - `Ok(Some(d))`: success, evaluate again after `d` (`d == 0` means "soon").
/// - `Err(e)`: failure; retried with the controller's back-off (C-15 / C-35). The error is only logged:
///   the reconciler itself writes the Ready condition (see `status::finish`).
pub type Outcome = Result<Option<Duration>, Error>;

/// A controller's evaluation function.
#[async_trait]
pub trait Reconciler: Send + Sync + 'static {
    async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome;
}

// ------------------------------------------------------------------ rate limiters (C-15)

pub(crate) enum Limiter {
    FastSlow { fast: Duration, slow: Duration, max_fast: u32 },
    Exponential { base: Duration, max: Duration },
    Bucket(Mutex<TokenBucket>),
    MaxOf(Vec<Limiter>),
}

pub(crate) struct TokenBucket {
    capacity: f64,
    qps: f64,
    tokens: f64,
    last: Instant,
}

impl Limiter {
    pub(crate) fn from_config(cfg: &RateLimiterConfig) -> Limiter {
        if let Some(list) = &cfg.max_of {
            return Limiter::MaxOf(list.iter().map(Limiter::from_config).collect());
        }
        if let Some(fs) = &cfg.fast_slow {
            return Limiter::FastSlow {
                fast: parse_std(&fs.fast_delay).unwrap_or(Duration::from_secs(1)),
                slow: parse_std(&fs.slow_delay).unwrap_or(Duration::from_secs(300)),
                max_fast: fs.max_fast_attempts.max(0) as u32,
            };
        }
        if let Some(e) = &cfg.exponential_failure {
            return Limiter::Exponential {
                base: parse_std(&e.base_delay).unwrap_or(Duration::from_millis(5)),
                max: parse_std(&e.max_delay).unwrap_or(Duration::from_secs(1000)),
            };
        }
        if let Some(b) = &cfg.bucket {
            let qps = if b.qps > 0 { b.qps as f64 } else { 10.0 };
            let cap = if b.bucket > 0 { b.bucket as f64 } else { 100.0 };
            return Limiter::Bucket(Mutex::new(TokenBucket { capacity: cap, qps, tokens: cap, last: Instant::now() }));
        }
        Limiter::default_limiter()
    }

    /// The bounds of C-35 for kinds without a section: 1s doubling up to 60s.
    pub(crate) fn default_limiter() -> Limiter {
        Limiter::Exponential { base: Duration::from_secs(1), max: Duration::from_secs(60) }
    }

    /// `L(n)` for the n-th consecutive failure (n >= 1).
    pub(crate) fn when(&self, n: u32) -> Duration {
        match self {
            Limiter::FastSlow { fast, slow, max_fast } => {
                if n <= *max_fast {
                    *fast
                } else {
                    *slow
                }
            }
            Limiter::Exponential { base, max } => {
                let exp = n.saturating_sub(1).min(40);
                let d = base.as_secs_f64() * 2f64.powi(exp as i32);
                let d = Duration::from_secs_f64(d.min(max.as_secs_f64()));
                d.min(*max)
            }
            Limiter::Bucket(b) => {
                let mut b = b.lock().unwrap();
                let now = Instant::now();
                let elapsed = now.duration_since(b.last).as_secs_f64();
                b.tokens = (b.tokens + elapsed * b.qps).min(b.capacity);
                b.last = now;
                b.tokens -= 1.0;
                if b.tokens >= 0.0 {
                    Duration::ZERO
                } else {
                    Duration::from_secs_f64(-b.tokens / b.qps)
                }
            }
            Limiter::MaxOf(list) => list.iter().map(|l| l.when(n)).max().unwrap_or(Duration::ZERO),
        }
    }
}

// ------------------------------------------------------------------ the queue

struct QueueState {
    /// Pending keys and when they are due (earliest wins).
    due: HashMap<ObjectKey, Instant>,
    /// Keys being evaluated now.
    running: HashSet<ObjectKey>,
    /// Keys triggered while running: re-queued at this time once the running evaluation ends.
    pending_while_running: HashMap<ObjectKey, Instant>,
    /// Consecutive failures per key.
    failures: HashMap<ObjectKey, u32>,
}

/// One controller's work queue.
pub struct WorkQueue {
    pub id: ControllerId,
    state: Mutex<QueueState>,
    notify: Notify,
    limiter: Limiter,
    concurrency: usize,
    reconciler: Arc<dyn Reconciler>,
}

impl WorkQueue {
    pub(crate) fn new(id: ControllerId, reconciler: Arc<dyn Reconciler>, limiter: Limiter, concurrency: usize) -> Self {
        WorkQueue {
            id,
            state: Mutex::new(QueueState {
                due: HashMap::new(),
                running: HashSet::new(),
                pending_while_running: HashMap::new(),
                failures: HashMap::new(),
            }),
            notify: Notify::new(),
            limiter,
            concurrency: concurrency.max(1),
            reconciler,
        }
    }

    /// Schedules an evaluation of `key` after `delay` (zero = now). An earlier pending time wins.
    pub fn add_after(&self, key: ObjectKey, delay: Duration) {
        let at = Instant::now() + delay;
        let mut st = self.state.lock().unwrap();
        if st.running.contains(&key) {
            let e = st.pending_while_running.entry(key).or_insert(at);
            if at < *e {
                *e = at;
            }
        } else {
            let e = st.due.entry(key).or_insert(at);
            if at < *e {
                *e = at;
            }
        }
        drop(st);
        self.notify.notify_one();
    }

    pub fn add(&self, key: ObjectKey) {
        self.add_after(key, Duration::ZERO)
    }

    /// Runs the dispatcher loop forever.
    pub(crate) async fn run(self: Arc<Self>, ctx: Arc<Context>) {
        let sem = Arc::new(Semaphore::new(self.concurrency));
        loop {
            // find the earliest due key
            let next: Option<(ObjectKey, Instant)> = {
                let st = self.state.lock().unwrap();
                st.due.iter().min_by_key(|(_, t)| **t).map(|(k, t)| (k.clone(), *t))
            };
            match next {
                None => {
                    self.notify.notified().await;
                }
                Some((key, at)) => {
                    let now = Instant::now();
                    if at > now {
                        tokio::select! {
                            _ = tokio::time::sleep_until(at) => {}
                            _ = self.notify.notified() => {}
                        }
                        continue;
                    }
                    let permit = sem.clone().acquire_owned().await.expect("semaphore");
                    {
                        let mut st = self.state.lock().unwrap();
                        // the key may have been re-scheduled meanwhile; take it if still due
                        match st.due.get(&key) {
                            Some(t) if *t <= Instant::now() => {
                                st.due.remove(&key);
                                st.running.insert(key.clone());
                            }
                            _ => {
                                drop(st);
                                drop(permit);
                                continue;
                            }
                        }
                    }
                    let me = self.clone();
                    let ctx2 = ctx.clone();
                    tokio::spawn(async move {
                        let _permit = permit;
                        me.process(ctx2, key).await;
                    });
                }
            }
        }
    }

    async fn process(self: Arc<Self>, ctx: Arc<Context>, key: ObjectKey) {
        let rec = self.reconciler.clone();
        let ctx2 = ctx.clone();
        let key2 = key.clone();
        // Run inside its own task so a panic does not kill the queue (C-3).
        let res = tokio::spawn(async move { rec.reconcile(ctx2, key2).await }).await;
        let outcome: Outcome = match res {
            Ok(o) => o,
            Err(e) => Err(Error::new(format!("evaluation panicked: {e}"))),
        };
        let mut st = self.state.lock().unwrap();
        st.running.remove(&key);
        let next_at: Option<Instant> = match &outcome {
            Ok(requeue) => {
                st.failures.remove(&key);
                tracing::debug!(controller = ?self.id, %key, "evaluation succeeded");
                requeue.map(|d| Instant::now() + d)
            }
            Err(e) => {
                let n = st.failures.entry(key.clone()).or_insert(0);
                *n += 1;
                let n = *n;
                let delay = self.limiter.when(n);
                tracing::info!(controller = ?self.id, %key, failures = n, retry_in = ?delay, error = %e, "evaluation failed");
                Some(Instant::now() + delay)
            }
        };
        let triggered = st.pending_while_running.remove(&key);
        for at in [next_at, triggered].into_iter().flatten() {
            let e = st.due.entry(key.clone()).or_insert(at);
            if at < *e {
                *e = at;
            }
        }
        drop(st);
        self.notify.notify_one();
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::types::*;
    #[test]
    fn fast_slow() {
        let cfg = RateLimiterConfig {
            max_of: Some(vec![
                RateLimiterConfig { bucket: Some(BucketLimiter { bucket: 100, qps: 10 }), ..Default::default() },
                RateLimiterConfig {
                    fast_slow: Some(FastSlowLimiter {
                        fast_delay: "1s".into(),
                        slow_delay: "5s".into(),
                        max_fast_attempts: 3,
                    }),
                    ..Default::default()
                },
            ]),
            ..Default::default()
        };
        let l = Limiter::from_config(&cfg);
        assert_eq!(l.when(1), Duration::from_secs(1));
        assert_eq!(l.when(3), Duration::from_secs(1));
        assert_eq!(l.when(4), Duration::from_secs(5));
    }
}
