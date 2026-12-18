//! Remote clusters (common.md C-70 .. C-72, argocd-commit-status.md ACS-1 .. ACS-3, ACS-41): kubeconfig
//! Secrets in the controller namespace are turned into cluster connections, each with a watch-backed
//! cache of Argo CD Applications in all namespaces. The main cluster (cluster name "") is watched too when
//! `watchLocalApplications` was true at start-up and the Application CRD was installed then.

use crate::selector::Selector;
use futures::StreamExt;
use kube::api::{ApiResource, DynamicObject, GroupVersionKind, ListParams};
use kube::runtime::watcher::{self, Event};
use kube::runtime::WatchStreamExt;
use kube::{Api, Resource};
use promoter_core::names::LABEL_KUBECONFIG;
use promoter_core::types::{Application, Secret};
use promoter_core::{Context, ControllerId, ObjectKey};
use std::collections::BTreeMap;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, OnceLock, RwLock};
use std::time::Duration;
use tokio_util::sync::CancellationToken;

/// The Application cache of one cluster.
pub struct AppStore {
    pub cluster: String,
    apps: RwLock<BTreeMap<(String, String), Arc<Application>>>,
    synced: AtomicBool,
}

impl AppStore {
    fn new(cluster: &str) -> Arc<AppStore> {
        Arc::new(AppStore {
            cluster: cluster.to_string(),
            apps: RwLock::new(BTreeMap::new()),
            synced: AtomicBool::new(false),
        })
    }
    pub fn is_synced(&self) -> bool {
        self.synced.load(Ordering::SeqCst)
    }
    pub fn list(&self) -> Vec<Arc<Application>> {
        self.apps.read().unwrap().values().cloned().collect()
    }
}

struct Conn {
    kubeconfig: String,
    store: Arc<AppStore>,
    cancel: CancellationToken,
}

#[derive(Default)]
struct Clusters {
    conns: Mutex<BTreeMap<String, Conn>>,
    local: Mutex<Option<Arc<AppStore>>>,
}

fn clusters() -> &'static Clusters {
    static C: OnceLock<Clusters> = OnceLock::new();
    C.get_or_init(Clusters::default)
}

/// The searched clusters whose Application cache is loaded ("engaged"), local first, then by name.
pub fn searched_stores() -> Vec<Arc<AppStore>> {
    let c = clusters();
    let mut v = Vec::new();
    if let Some(l) = c.local.lock().unwrap().clone() {
        if l.is_synced() {
            v.push(l);
        }
    }
    for conn in c.conns.lock().unwrap().values() {
        if conn.store.is_synced() {
            v.push(conn.store.clone());
        }
    }
    v
}

fn app_resource() -> ApiResource {
    ApiResource::from_gvk_with_plural(&GroupVersionKind::gvk("argoproj.io", "v1alpha1", "Application"), "applications")
}

fn to_app(o: &DynamicObject) -> Option<Application> {
    let j = serde_json::to_value(o).ok()?;
    match serde_json::from_value::<Application>(j) {
        Ok(a) => Some(a),
        Err(e) => {
            tracing::warn!(error = %e, name = ?o.metadata.name, "ignoring malformed Application");
            None
        }
    }
}

/// Registers the kubeconfig Secret handler and starts the local Application watch (after the caches
/// synced).
pub fn register(ctx: &Arc<Context>) {
    ctx.cache.secrets.on_change(|ctx, old, new| {
        let s = new.or(old);
        let Some(s) = s else { return };
        if s.metadata.namespace.as_deref() != Some(ctx.controller_namespace.as_str()) {
            return;
        }
        let name = s.metadata.name.clone().unwrap_or_default();
        let desired = new.and_then(|s| kubeconfig_of(s));
        update_connection(ctx, &name, desired);
    });
    let ctx = ctx.clone();
    tokio::spawn(async move {
        ctx.cache.wait_synced().await;
        if !ctx.startup.watch_local_applications {
            return;
        }
        // C-72: only if the Application CRD is installed at start-up.
        let api: Api<DynamicObject> = Api::all_with(ctx.client.clone(), &app_resource());
        match api.list(&ListParams::default().limit(1)).await {
            Ok(_) => {}
            Err(e) => {
                tracing::info!(error = %e, "Argo CD Application CRD not available on the local cluster; local Applications are not watched");
                return;
            }
        }
        let store = AppStore::new("");
        *clusters().local.lock().unwrap() = Some(store.clone());
        run_watch(ctx.clone(), ctx.client.clone(), store, CancellationToken::new()).await;
    });
}

/// C-70: the kubeconfig of an eligible Secret.
fn kubeconfig_of(s: &Secret) -> Option<String> {
    if s.metadata.deletion_timestamp.is_some() {
        return None;
    }
    if s.metadata.labels.as_ref().and_then(|l| l.get(LABEL_KUBECONFIG)).map(|v| v.as_str()) != Some("true") {
        return None;
    }
    let v = s.data.as_ref()?.get("kubeconfig")?;
    if v.0.is_empty() {
        return None;
    }
    Some(String::from_utf8_lossy(&v.0).into_owned())
}

/// C-71: connect, reconnect or drop the cluster `name`.
fn update_connection(ctx: &Arc<Context>, name: &str, desired: Option<String>) {
    let c = clusters();
    let mut conns = c.conns.lock().unwrap();
    if let (Some(cur), Some(k)) = (conns.get(name), desired.as_ref()) {
        if &cur.kubeconfig == k {
            return;
        }
    }
    if let Some(old) = conns.remove(name) {
        tracing::info!(cluster = name, "dropping cluster");
        old.cancel.cancel();
        // Everything that was in the dropped cluster disappears: trigger the matching gates.
        let apps: Vec<Arc<Application>> = {
            let mut g = old.store.apps.write().unwrap();
            old.store.synced.store(false, Ordering::SeqCst);
            std::mem::take(&mut *g).into_values().collect()
        };
        for a in apps {
            app_changed(ctx, Some(&a), None);
        }
    }
    if let Some(k) = desired {
        tracing::info!(cluster = name, "engaging cluster");
        let store = AppStore::new(name);
        let cancel = CancellationToken::new();
        conns.insert(name.to_string(), Conn { kubeconfig: k.clone(), store: store.clone(), cancel: cancel.clone() });
        let ctx = ctx.clone();
        let name = name.to_string();
        tokio::spawn(async move {
            loop {
                if cancel.is_cancelled() {
                    return;
                }
                match connect(&k).await {
                    Ok(client) => {
                        run_watch(ctx.clone(), client, store.clone(), cancel.clone()).await;
                        return;
                    }
                    Err(e) => {
                        tracing::warn!(cluster = %name, error = %e, "failed to connect to cluster");
                        tokio::select! {
                            _ = cancel.cancelled() => return,
                            _ = tokio::time::sleep(Duration::from_secs(10)) => {}
                        }
                    }
                }
            }
        });
    }
}

async fn connect(kubeconfig: &str) -> Result<kube::Client, String> {
    let kc = kube::config::Kubeconfig::from_yaml(kubeconfig).map_err(|e| e.to_string())?;
    let cfg = kube::Config::from_custom_kubeconfig(kc, &kube::config::KubeConfigOptions::default())
        .await
        .map_err(|e| e.to_string())?;
    kube::Client::try_from(cfg).map_err(|e| e.to_string())
}

/// Watches Applications in all namespaces of a cluster into `store` until `cancel`.
async fn run_watch(ctx: Arc<Context>, client: kube::Client, store: Arc<AppStore>, cancel: CancellationToken) {
    let api: Api<DynamicObject> = Api::all_with(client, &app_resource());
    let mut stream = watcher::watcher(api, watcher::Config::default()).default_backoff().boxed();
    let mut buffer: Option<Vec<Application>> = None;
    loop {
        let ev = tokio::select! {
            _ = cancel.cancelled() => return,
            ev = stream.next() => ev,
        };
        let Some(ev) = ev else { return };
        if cancel.is_cancelled() {
            return;
        }
        match ev {
            Ok(Event::Init) => buffer = Some(Vec::new()),
            Ok(Event::InitApply(o)) => {
                if let Some(a) = to_app(&o) {
                    match buffer.as_mut() {
                        Some(b) => b.push(a),
                        None => apply(&ctx, &store, a),
                    }
                }
            }
            Ok(Event::InitDone) => {
                let objs = buffer.take().unwrap_or_default();
                let mut seen = std::collections::BTreeSet::new();
                for a in objs {
                    seen.insert(key_of(&a));
                    apply(&ctx, &store, a);
                }
                let gone: Vec<Arc<Application>> = {
                    let mut g = store.apps.write().unwrap();
                    let keys: Vec<(String, String)> = g.keys().filter(|k| !seen.contains(*k)).cloned().collect();
                    keys.into_iter().filter_map(|k| g.remove(&k)).collect()
                };
                for a in gone {
                    app_changed(&ctx, Some(&a), None);
                }
                if !store.synced.swap(true, Ordering::SeqCst) {
                    tracing::info!(cluster = %store.cluster, "cluster engaged (Applications listed)");
                }
            }
            Ok(Event::Apply(o)) => {
                if let Some(a) = to_app(&o) {
                    apply(&ctx, &store, a);
                }
            }
            Ok(Event::Delete(o)) => {
                if let Some(a) = to_app(&o) {
                    let old = store.apps.write().unwrap().remove(&key_of(&a));
                    if let Some(old) = old {
                        app_changed(&ctx, Some(&old), None);
                    }
                }
            }
            Err(e) => tracing::debug!(cluster = %store.cluster, error = %e, "Application watch error"),
        }
    }
}

fn key_of(a: &Application) -> (String, String) {
    (a.metadata.namespace.clone().unwrap_or_default(), a.metadata.name.clone().unwrap_or_default())
}

fn apply(ctx: &Arc<Context>, store: &AppStore, a: Application) {
    let new = Arc::new(a);
    let old = store.apps.write().unwrap().insert(key_of(&new), new.clone());
    if let Some(o) = &old {
        if o.meta().resource_version == new.meta().resource_version && o.meta().resource_version.is_some() {
            return;
        }
    }
    app_changed(ctx, old.as_ref(), Some(&new));
}

/// ACS-41: evaluate every ArgoCDCommitStatus whose selector matches the Application's labels, when it is
/// created or deleted, or a relevant status field (or its labels) changed.
fn app_changed(ctx: &Arc<Context>, old: Option<&Arc<Application>>, new: Option<&Arc<Application>>) {
    if let (Some(o), Some(n)) = (old, new) {
        let same = o.status.health.status == n.status.health.status
            && o.status.sync.status == n.status.sync.status
            && o.status.sync.revision == n.status.sync.revision
            && o.status.health.last_transition_time == n.status.health.last_transition_time
            && o.metadata.labels == n.metadata.labels;
        if same {
            return;
        }
    }
    let empty = BTreeMap::new();
    let label_sets: Vec<&BTreeMap<String, String>> =
        [old, new].into_iter().flatten().map(|a| a.metadata.labels.as_ref().unwrap_or(&empty)).collect();
    for acs in ctx.cache.argocd_commit_statuses.list() {
        let Ok(sel) = Selector::from_label_selector(&acs.spec.application_selector) else { continue };
        if label_sets.iter().any(|l| sel.matches(l)) {
            ctx.enqueue(
                ControllerId::ArgoCDCommitStatus,
                ObjectKey::new(
                    acs.metadata.namespace.clone().unwrap_or_default(),
                    acs.metadata.name.clone().unwrap_or_default(),
                ),
            );
        }
    }
}
