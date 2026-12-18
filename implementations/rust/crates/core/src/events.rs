//! Kubernetes Events (common.md C-40 to C-44). Core `v1` Events, one per call (no folding).

use k8s_openapi::api::core::v1::{Event, EventSource, ObjectReference};
use k8s_openapi::apimachinery::pkg::apis::meta::v1::{ObjectMeta, Time};
use kube::api::PostParams;
use kube::{Api, Resource};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum EventType {
    Normal,
    Warning,
}

impl EventType {
    pub fn as_str(&self) -> &'static str {
        match self {
            EventType::Normal => "Normal",
            EventType::Warning => "Warning",
        }
    }
}

pub struct EventRecorder {
    client: kube::Client,
    controller_namespace: String,
}

impl EventRecorder {
    pub fn new(client: kube::Client, controller_namespace: String) -> Self {
        EventRecorder { client, controller_namespace }
    }

    /// Emits an Event about `obj`. Errors are logged and ignored (Events are best-effort, C-41).
    pub async fn emit<K: Resource<DynamicType = ()>>(&self, obj: &K, type_: EventType, reason: &str, message: &str) {
        self.emit_with_action(obj, type_, reason, message, "").await
    }

    /// Like [`emit`](Self::emit), with the `action` some specs mention (stored in `action`; not checked).
    pub async fn emit_with_action<K: Resource<DynamicType = ()>>(
        &self,
        obj: &K,
        type_: EventType,
        reason: &str,
        message: &str,
        action: &str,
    ) {
        let m = obj.meta();
        let r = ObjectReference {
            api_version: Some(K::api_version(&()).to_string()),
            kind: Some(K::kind(&()).to_string()),
            name: m.name.clone(),
            namespace: m.namespace.clone(),
            uid: m.uid.clone(),
            resource_version: m.resource_version.clone(),
            ..Default::default()
        };
        self.emit_ref(r, type_, reason, message, action).await
    }

    /// Emits an Event about an object reference.
    pub async fn emit_ref(
        &self,
        involved: ObjectReference,
        type_: EventType,
        reason: &str,
        message: &str,
        action: &str,
    ) {
        let ns =
            involved.namespace.clone().filter(|n| !n.is_empty()).unwrap_or_else(|| self.controller_namespace.clone());
        let now = chrono::Utc::now();
        let base = involved.name.clone().unwrap_or_else(|| "object".into());
        let name = format!("{}.{:x}{:04x}", base, now.timestamp_nanos_opt().unwrap_or(0), rand::random::<u16>());
        let ts = Time(jiff_now());
        let ev = Event {
            metadata: ObjectMeta { name: Some(name), namespace: Some(ns.clone()), ..Default::default() },
            involved_object: involved,
            reason: Some(reason.to_string()),
            message: Some(message.to_string()),
            type_: Some(type_.as_str().to_string()),
            action: if action.is_empty() { None } else { Some(action.to_string()) },
            first_timestamp: Some(ts.clone()),
            last_timestamp: Some(ts),
            count: Some(1),
            source: Some(EventSource { component: Some("gitops-promoter".into()), host: None }),
            reporting_component: Some("gitops-promoter".into()),
            reporting_instance: Some("gitops-promoter".into()),
            ..Default::default()
        };
        let api: Api<Event> = Api::namespaced(self.client.clone(), &ns);
        if let Err(e) = api.create(&PostParams::default(), &ev).await {
            tracing::warn!(error = %e, reason, "failed to emit event");
        }
    }
}

fn jiff_now() -> k8s_openapi::jiff::Timestamp {
    k8s_openapi::jiff::Timestamp::now()
}
