//! The process-wide context handed to every controller.

use crate::cache::Cache;
use crate::config::{missing_config_error, Section, StartupSettings};
use crate::errors::Error;
use crate::events::EventRecorder;
use crate::names::{CC_NAME, LABEL_INSTANCE_ID};
use crate::queue::{ControllerId, Limiter, ObjectKey, Reconciler, WorkQueue};
use crate::services::{GitService, ScmService};
use crate::types::*;
use k8s_openapi::apimachinery::pkg::apis::meta::v1::ObjectMeta;
use std::collections::{BTreeMap, HashMap};
use std::sync::{Arc, OnceLock, RwLock};
use std::time::Duration;
use tokio_util::sync::CancellationToken;

/// Everything a controller needs. Created once by the process (`promoter` crate) and shared as `Arc<Context>`.
pub struct Context {
    /// Client of the main cluster (C-1).
    pub client: kube::Client,
    /// The controller namespace (C-2).
    pub controller_namespace: String,
    /// The instance ID read at start-up (C-20); `None` when absent.
    pub instance_id: Option<String>,
    /// Start-up settings (C-13).
    pub startup: StartupSettings,
    /// Watch caches of the main cluster.
    pub cache: Cache,
    /// Kubernetes Event emitter.
    pub events: EventRecorder,
    /// PEM bytes of `SSL_CERT_FILE` (C-8), if set.
    pub ca_pem: Option<Vec<u8>>,
    /// Cancelled when the process stops.
    pub shutdown: CancellationToken,
    queues: RwLock<HashMap<ControllerId, Arc<WorkQueue>>>,
    git: OnceLock<Arc<dyn GitService>>,
    scm: OnceLock<Arc<dyn ScmService>>,
}

impl Context {
    pub fn new(
        client: kube::Client,
        controller_namespace: String,
        instance_id: Option<String>,
        startup: StartupSettings,
        ca_pem: Option<Vec<u8>>,
    ) -> Arc<Context> {
        Arc::new(Context {
            events: EventRecorder::new(client.clone(), controller_namespace.clone()),
            client,
            controller_namespace,
            instance_id,
            startup,
            cache: Cache::default(),
            ca_pem,
            shutdown: CancellationToken::new(),
            queues: RwLock::new(HashMap::new()),
            git: OnceLock::new(),
            scm: OnceLock::new(),
        })
    }

    // ------------------------------------------------------------- instance ID (C-20 .. C-28)

    /// Whether an object with this metadata is visible to this instance (C-21, C-22, C-14).
    pub fn is_visible(&self, meta: &ObjectMeta) -> bool {
        if self.startup.namespace_scope {
            if let Some(ns) = &meta.namespace {
                if ns != &self.controller_namespace {
                    return false;
                }
            }
        }
        let label = meta.labels.as_ref().and_then(|l| l.get(LABEL_INSTANCE_ID));
        match (&self.instance_id, label) {
            (None, None) => true,
            (None, Some(_)) => false,
            (Some(id), Some(v)) => v == id,
            (Some(_), None) => false,
        }
    }

    /// The labels every object the program writes carries for C-24 (empty map without an instance ID).
    pub fn instance_labels(&self) -> BTreeMap<String, String> {
        let mut m = BTreeMap::new();
        if let Some(id) = &self.instance_id {
            m.insert(LABEL_INSTANCE_ID.to_string(), id.clone());
        }
        m
    }

    /// C-25: fails when the CC's current `spec.instanceID` differs from the start-up value. A missing CC
    /// is not drift (C-28).
    pub fn check_instance_id(&self) -> Result<(), Error> {
        let cc = self.cache.controller_configurations.get(&self.controller_namespace, CC_NAME);
        if let Some(cc) = cc {
            let live = cc.spec.instance_id.clone().filter(|s| !s.is_empty());
            let start = self.instance_id.clone();
            if live != start {
                return Err(Error::new(format!(
                    "controller instance ID is not stable: ControllerConfiguration.spec.instanceID drifted since startup (cached {}, live {})",
                    start.as_deref().unwrap_or("<unset>"),
                    live.as_deref().unwrap_or("<unset>")
                )));
            }
        }
        Ok(())
    }

    // ------------------------------------------------------------- live settings (C-11, C-17)

    /// The current ControllerConfiguration spec, or the C-17 error.
    pub fn config(&self) -> Result<Arc<ControllerConfiguration>, Error> {
        self.cache
            .controller_configurations
            .get(&self.controller_namespace, CC_NAME)
            .ok_or_else(|| missing_config_error(&self.controller_namespace))
    }

    /// The live `requeueDuration` of a section. Error: `failed to get global promotion configuration: ...`.
    pub fn requeue_duration(&self, section: Section) -> Result<Duration, Error> {
        let cc = self.config()?;
        crate::config::parse_requeue(&section.work_queue(&cc.spec).requeue_duration)
            .map_err(|e| e.prefix("failed to get global promotion configuration"))
    }

    /// C-81: whether ClusterScmProviders may be used now (current `spec.clusterScmProvider.mode`).
    /// A missing CC counts as enabled (the CRD default).
    pub fn cluster_scm_provider_enabled_now(&self) -> bool {
        match self.config() {
            Ok(cc) => cc.spec.cluster_scm_provider.mode != "Disabled",
            Err(_) => true,
        }
    }

    // ------------------------------------------------------------- controllers and triggers

    /// Registers a controller (called by module `register` functions). Its queue starts with the process.
    pub fn add_controller(&self, id: ControllerId, reconciler: Arc<dyn Reconciler>) {
        let (limiter, conc) = match id.section() {
            Some(sec) => {
                let wq = sec.work_queue(&self.startup.spec);
                (Limiter::from_config(&wq.rate_limiter), wq.max_concurrent_reconciles.clamp(1, 16) as usize)
            }
            None => (Limiter::default_limiter(), 4),
        };
        let q = Arc::new(WorkQueue::new(id, reconciler, limiter, conc));
        self.queues.write().unwrap().insert(id, q);
    }

    /// Whether a controller is registered (e.g. ClusterScmProvider is not when disabled at start-up).
    pub fn has_controller(&self, id: ControllerId) -> bool {
        self.queues.read().unwrap().contains_key(&id)
    }

    /// Asks controller `id` to evaluate `key` soon. Unknown controllers are ignored.
    pub fn enqueue(&self, id: ControllerId, key: ObjectKey) {
        self.enqueue_after(id, key, Duration::ZERO)
    }

    /// Asks controller `id` to evaluate `key` after `delay` (an earlier pending request wins).
    pub fn enqueue_after(&self, id: ControllerId, key: ObjectKey, delay: Duration) {
        let q = self.queues.read().unwrap().get(&id).cloned();
        if let Some(q) = q {
            q.add_after(key, delay);
        }
    }

    /// Starts every registered queue (called once by the process).
    pub fn start_queues(self: &Arc<Self>) {
        let qs: Vec<Arc<WorkQueue>> = self.queues.read().unwrap().values().cloned().collect();
        for q in qs {
            let ctx = self.clone();
            tokio::spawn(q.run(ctx));
        }
    }

    // ------------------------------------------------------------- git / SCM services (implemented by M1)

    pub fn set_git_service(&self, s: Arc<dyn GitService>) {
        let _ = self.git.set(s);
    }
    pub fn set_scm_service(&self, s: Arc<dyn ScmService>) {
        let _ = self.scm.set(s);
    }
    /// The git service (installed by `promoter-gitscm` at start-up).
    pub fn git(&self) -> Arc<dyn GitService> {
        self.git.get().expect("git service not installed").clone()
    }
    /// The SCM service (installed by `promoter-gitscm` at start-up).
    pub fn scm(&self) -> Arc<dyn ScmService> {
        self.scm.get().expect("scm service not installed").clone()
    }

    // ------------------------------------------------------------- HTTPS clients (C-8)

    /// A reqwest client builder that trusts exactly the certificates of `SSL_CERT_FILE` (C-8), or the
    /// system roots when it is unset. Use it for every outgoing HTTPS connection (SCM APIs, web requests).
    pub fn http_client_builder(&self) -> reqwest::ClientBuilder {
        crate::http::client_builder(self.ca_pem.as_deref())
    }
}
