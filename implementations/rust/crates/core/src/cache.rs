//! Watch-backed caches of every kind the program reads, with change handlers that see the old and the
//! new object. Objects hidden by instance-ID partitioning (C-21, C-22, C-27) or by namespace scope
//! (C-14) never enter a store: for handlers, an object that becomes hidden is a deletion.

use crate::ctx::Context;
use crate::types::*;
use futures::StreamExt;
use kube::runtime::watcher::{self, Event};
use kube::runtime::WatchStreamExt;
use kube::{Api, Resource};
use serde::de::DeserializeOwned;
use std::collections::BTreeMap;
use std::fmt::Debug;
use std::sync::{Arc, RwLock};
use tokio::sync::watch;

/// A change handler: `(ctx, old, new)`. `old == None` is a creation (also for objects found at start-up),
/// `new == None` a deletion. Handlers run on the watch task: they MUST be quick and MUST NOT block
/// (enqueue work, do not call the API).
pub type Handler<K> = Arc<dyn Fn(&Arc<Context>, Option<&Arc<K>>, Option<&Arc<K>>) + Send + Sync>;

type Key = (String, String);

struct StoreInner<K> {
    map: RwLock<BTreeMap<Key, Arc<K>>>,
    handlers: RwLock<Vec<Handler<K>>>,
    synced_tx: watch::Sender<bool>,
}

/// The cache of one kind.
pub struct Store<K> {
    inner: Arc<StoreInner<K>>,
}

impl<K> Clone for Store<K> {
    fn clone(&self) -> Self {
        Store { inner: self.inner.clone() }
    }
}

impl<K: Resource + Clone + Send + Sync + 'static> Default for Store<K> {
    fn default() -> Self {
        Self::new()
    }
}

impl<K: Resource + Clone + Send + Sync + 'static> Store<K> {
    pub fn new() -> Self {
        let (tx, _) = watch::channel(false);
        Store {
            inner: Arc::new(StoreInner {
                map: RwLock::new(BTreeMap::new()),
                handlers: RwLock::new(Vec::new()),
                synced_tx: tx,
            }),
        }
    }

    /// The cached object `namespace/name` (namespace "" for cluster-scoped kinds).
    pub fn get(&self, namespace: &str, name: &str) -> Option<Arc<K>> {
        self.inner.map.read().unwrap().get(&(namespace.to_string(), name.to_string())).cloned()
    }

    /// All cached objects, sorted by (namespace, name).
    pub fn list(&self) -> Vec<Arc<K>> {
        self.inner.map.read().unwrap().values().cloned().collect()
    }

    /// Cached objects of one namespace, sorted by name.
    pub fn list_ns(&self, namespace: &str) -> Vec<Arc<K>> {
        self.inner.map.read().unwrap().iter().filter(|((ns, _), _)| ns == namespace).map(|(_, v)| v.clone()).collect()
    }

    /// Registers a change handler. Register before the caches start (during module registration) to see
    /// the objects that exist at start-up as creations.
    pub fn on_change<F>(&self, f: F)
    where
        F: Fn(&Arc<Context>, Option<&Arc<K>>, Option<&Arc<K>>) + Send + Sync + 'static,
    {
        self.inner.handlers.write().unwrap().push(Arc::new(f));
    }

    /// Waits until the first list of this kind has been loaded.
    pub async fn wait_synced(&self) {
        let mut rx = self.inner.synced_tx.subscribe();
        while !*rx.borrow() {
            if rx.changed().await.is_err() {
                return;
            }
        }
    }

    pub fn is_synced(&self) -> bool {
        *self.inner.synced_tx.borrow()
    }

    fn fire(&self, ctx: &Arc<Context>, old: Option<&Arc<K>>, new: Option<&Arc<K>>) {
        let handlers: Vec<Handler<K>> = self.inner.handlers.read().unwrap().clone();
        for h in handlers {
            h(ctx, old, new);
        }
    }

    fn key_of(obj: &K) -> Key {
        let m = obj.meta();
        (m.namespace.clone().unwrap_or_default(), m.name.clone().unwrap_or_default())
    }

    fn apply(&self, ctx: &Arc<Context>, obj: K, visible: bool) {
        let key = Self::key_of(&obj);
        if !visible {
            let old = self.inner.map.write().unwrap().remove(&key);
            if let Some(old) = old {
                self.fire(ctx, Some(&old), None);
            }
            return;
        }
        let new = Arc::new(obj);
        let old = self.inner.map.write().unwrap().insert(key, new.clone());
        if let Some(o) = &old {
            if o.meta().resource_version == new.meta().resource_version && o.meta().resource_version.is_some() {
                return;
            }
        }
        self.fire(ctx, old.as_ref(), Some(&new));
    }

    fn delete(&self, ctx: &Arc<Context>, obj: &K) {
        let key = Self::key_of(obj);
        let old = self.inner.map.write().unwrap().remove(&key);
        if let Some(old) = old {
            self.fire(ctx, Some(&old), None);
        }
    }

    /// Replaces the content after a (re)list: emits creations/updates for listed objects and deletions for
    /// objects that disappeared.
    fn replace_all(&self, ctx: &Arc<Context>, objs: Vec<(K, bool)>) {
        let mut seen = std::collections::HashSet::new();
        for (o, vis) in objs {
            if vis {
                seen.insert(Self::key_of(&o));
            }
            self.apply(ctx, o, vis);
        }
        let gone: Vec<Key> = self.inner.map.read().unwrap().keys().filter(|k| !seen.contains(*k)).cloned().collect();
        for k in gone {
            let old = self.inner.map.write().unwrap().remove(&k);
            if let Some(old) = old {
                self.fire(ctx, Some(&old), None);
            }
        }
        self.inner.synced_tx.send_replace(true);
    }

    /// Starts the watch of `api` feeding this store. `filter` decides visibility.
    pub fn start(&self, ctx: Arc<Context>, api: Api<K>, cfg: watcher::Config, filter: fn(&Context, &K) -> bool)
    where
        K: DeserializeOwned + Debug,
    {
        let store = self.clone();
        tokio::spawn(async move {
            let mut stream = watcher::watcher(api, cfg).default_backoff().boxed();
            let mut buffer: Option<Vec<(K, bool)>> = None;
            while let Some(ev) = stream.next().await {
                match ev {
                    Ok(Event::Init) => buffer = Some(Vec::new()),
                    Ok(Event::InitApply(o)) => {
                        let vis = filter(&ctx, &o);
                        match buffer.as_mut() {
                            Some(b) => b.push((o, vis)),
                            None => store.apply(&ctx, o, vis),
                        }
                    }
                    Ok(Event::InitDone) => {
                        let objs = buffer.take().unwrap_or_default();
                        store.replace_all(&ctx, objs);
                    }
                    Ok(Event::Apply(o)) => {
                        let vis = filter(&ctx, &o);
                        store.apply(&ctx, o, vis);
                    }
                    Ok(Event::Delete(o)) => store.delete(&ctx, &o),
                    Err(e) => {
                        tracing::warn!(error = %e, "watch error");
                    }
                }
            }
        });
    }
}

/// The caches of the main cluster.
#[derive(Default)]
pub struct Cache {
    /// Only `promoter-controller-configuration` in the controller namespace (never partitioned).
    pub controller_configurations: Store<ControllerConfiguration>,
    pub scm_providers: Store<ScmProvider>,
    pub cluster_scm_providers: Store<ClusterScmProvider>,
    pub git_repositories: Store<GitRepository>,
    pub commit_statuses: Store<CommitStatus>,
    pub pull_requests: Store<PullRequest>,
    pub promotion_strategies: Store<PromotionStrategy>,
    pub change_transfer_policies: Store<ChangeTransferPolicy>,
    pub change_transfer_policy_histories: Store<ChangeTransferPolicyHistory>,
    pub restore_active_commits: Store<RestoreActiveCommit>,
    pub timed_commit_statuses: Store<TimedCommitStatus>,
    pub argocd_commit_statuses: Store<ArgoCDCommitStatus>,
    pub git_commit_statuses: Store<GitCommitStatus>,
    pub dependents_successful_commit_statuses: Store<DependentsSuccessfulCommitStatus>,
    pub scheduled_commit_statuses: Store<ScheduledCommitStatus>,
    pub web_request_commit_statuses: Store<WebRequestCommitStatus>,
    /// Secrets (partitioned by C-27; namespace scope C-14 applies).
    pub secrets: Store<Secret>,
}

fn visible_promoter<K: Resource>(ctx: &Context, o: &K) -> bool {
    ctx.is_visible(o.meta())
}

fn always(_: &Context, _: &ControllerConfiguration) -> bool {
    true
}

impl Cache {
    /// Starts every watch. Called once by the process after all modules registered their handlers.
    pub fn start(ctx: &Arc<Context>) {
        let c = &ctx.cache;
        let client = ctx.client.clone();
        let ns = ctx.controller_namespace.clone();
        let scoped = ctx.startup.namespace_scope;
        fn api_for<K>(client: &kube::Client, scoped: bool, ns: &str) -> Api<K>
        where
            K: Resource<DynamicType = (), Scope = k8s_openapi::NamespaceResourceScope>,
        {
            if scoped {
                Api::namespaced(client.clone(), ns)
            } else {
                Api::all(client.clone())
            }
        }
        let cfg = watcher::Config::default();
        c.controller_configurations.start(
            ctx.clone(),
            Api::namespaced(client.clone(), &ns),
            watcher::Config::default().fields(&format!("metadata.name={}", crate::names::CC_NAME)),
            always,
        );
        c.scm_providers.start(ctx.clone(), api_for(&client, scoped, &ns), cfg.clone(), visible_promoter);
        c.cluster_scm_providers.start(ctx.clone(), Api::all(client.clone()), cfg.clone(), visible_promoter);
        c.git_repositories.start(ctx.clone(), api_for(&client, scoped, &ns), cfg.clone(), visible_promoter);
        c.commit_statuses.start(ctx.clone(), api_for(&client, scoped, &ns), cfg.clone(), visible_promoter);
        c.pull_requests.start(ctx.clone(), api_for(&client, scoped, &ns), cfg.clone(), visible_promoter);
        c.promotion_strategies.start(ctx.clone(), api_for(&client, scoped, &ns), cfg.clone(), visible_promoter);
        c.change_transfer_policies.start(ctx.clone(), api_for(&client, scoped, &ns), cfg.clone(), visible_promoter);
        c.change_transfer_policy_histories.start(
            ctx.clone(),
            api_for(&client, scoped, &ns),
            cfg.clone(),
            visible_promoter,
        );
        c.restore_active_commits.start(ctx.clone(), api_for(&client, scoped, &ns), cfg.clone(), visible_promoter);
        c.timed_commit_statuses.start(ctx.clone(), api_for(&client, scoped, &ns), cfg.clone(), visible_promoter);
        c.argocd_commit_statuses.start(ctx.clone(), api_for(&client, scoped, &ns), cfg.clone(), visible_promoter);
        c.git_commit_statuses.start(ctx.clone(), api_for(&client, scoped, &ns), cfg.clone(), visible_promoter);
        c.dependents_successful_commit_statuses.start(
            ctx.clone(),
            api_for(&client, scoped, &ns),
            cfg.clone(),
            visible_promoter,
        );
        c.scheduled_commit_statuses.start(ctx.clone(), api_for(&client, scoped, &ns), cfg.clone(), visible_promoter);
        c.web_request_commit_statuses.start(ctx.clone(), api_for(&client, scoped, &ns), cfg.clone(), visible_promoter);
        c.secrets.start(ctx.clone(), api_for(&client, scoped, &ns), cfg, visible_promoter);
    }

    /// Waits until every store has loaded its first list.
    pub async fn wait_synced(&self) {
        self.controller_configurations.wait_synced().await;
        self.scm_providers.wait_synced().await;
        self.cluster_scm_providers.wait_synced().await;
        self.git_repositories.wait_synced().await;
        self.commit_statuses.wait_synced().await;
        self.pull_requests.wait_synced().await;
        self.promotion_strategies.wait_synced().await;
        self.change_transfer_policies.wait_synced().await;
        self.change_transfer_policy_histories.wait_synced().await;
        self.restore_active_commits.wait_synced().await;
        self.timed_commit_statuses.wait_synced().await;
        self.argocd_commit_statuses.wait_synced().await;
        self.git_commit_statuses.wait_synced().await;
        self.dependents_successful_commit_statuses.wait_synced().await;
        self.scheduled_commit_statuses.wait_synced().await;
        self.web_request_commit_statuses.wait_synced().await;
        self.secrets.wait_synced().await;
    }
}
