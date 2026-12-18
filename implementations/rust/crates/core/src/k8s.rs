//! Kubernetes API helpers: typed `Api` construction, visibility-aware reads, not-found texts, finalizers,
//! owner references, server-side apply.

use crate::ctx::Context;
use crate::errors::Error;
use crate::names::API_VERSION;
use crate::types::PromoterResource;
use k8s_openapi::apimachinery::pkg::apis::meta::v1::{ObjectMeta, OwnerReference};
use kube::api::{DeleteParams, Patch, PatchParams};
use kube::{Api, Resource};
use serde::de::DeserializeOwned;
use serde_json::json;
use std::fmt::Debug;

/// The API server's error text (for `Api` errors the `message`, e.g. `secrets "x" not found`).
pub fn api_error_text(e: &kube::Error) -> String {
    match e {
        kube::Error::Api(s) => {
            if s.message.is_empty() {
                format!("{} ({})", s.reason, s.code)
            } else {
                s.message.clone()
            }
        }
        other => other.to_string(),
    }
}

pub fn is_not_found(e: &kube::Error) -> bool {
    matches!(e, kube::Error::Api(s) if s.code == 404)
}

pub fn is_conflict(e: &kube::Error) -> bool {
    matches!(e, kube::Error::Api(s) if s.code == 409)
}

/// `<resource> "<name>" not found` as the API server writes it: `secrets "x" not found` for core kinds,
/// `gitrepositories.promoter.argoproj.io "x" not found` for others.
pub fn not_found_text<K: Resource<DynamicType = ()>>(name: &str) -> String {
    let group = K::group(&());
    let plural = K::plural(&());
    if group.is_empty() {
        format!("{plural} \"{name}\" not found")
    } else {
        format!("{plural}.{group} \"{name}\" not found")
    }
}

/// Typed `Api` for a namespaced kind in `ns`.
pub fn api_ns<K>(ctx: &Context, ns: &str) -> Api<K>
where
    K: Resource<DynamicType = (), Scope = k8s_openapi::NamespaceResourceScope>,
{
    Api::namespaced(ctx.client.clone(), ns)
}

/// Typed `Api` for a cluster-scoped kind.
pub fn api_cluster<K>(ctx: &Context) -> Api<K>
where
    K: Resource<DynamicType = (), Scope = k8s_openapi::ClusterResourceScope>,
{
    Api::all(ctx.client.clone())
}

/// Kinds that know how to build their `Api` for a namespace (ignored for cluster-scoped kinds).
pub trait HasApi: Resource<DynamicType = ()> + Sized {
    fn api(client: kube::Client, namespace: &str) -> Api<Self>;
}

impl HasApi for k8s_openapi::api::core::v1::Secret {
    fn api(client: kube::Client, namespace: &str) -> Api<Self> {
        Api::namespaced(client, namespace)
    }
}
impl HasApi for k8s_openapi::api::core::v1::Namespace {
    fn api(client: kube::Client, _namespace: &str) -> Api<Self> {
        Api::all(client)
    }
}

/// Typed `Api` for any object (namespaced or not) given its namespace.
pub fn api_for<K: HasApi>(ctx: &Context, namespace: &str) -> Api<K> {
    K::api(ctx.client.clone(), namespace)
}

/// Reads an object directly from the API server. Objects hidden by C-14/C-21/C-22/C-27 read as `Ok(None)`.
pub async fn get_visible<K>(ctx: &Context, namespace: &str, name: &str) -> Result<Option<K>, kube::Error>
where
    K: HasApi + Clone + DeserializeOwned + Debug,
{
    let api: Api<K> = api_for(ctx, namespace);
    match api.get_opt(name).await? {
        Some(o) if ctx.is_visible(o.meta()) => Ok(Some(o)),
        _ => Ok(None),
    }
}

/// Like [`get_visible`] but a missing/hidden object is an error with the API server's not-found text.
pub async fn get_required<K>(ctx: &Context, namespace: &str, name: &str) -> Result<K, Error>
where
    K: HasApi + Clone + DeserializeOwned + Debug,
{
    match get_visible::<K>(ctx, namespace, name).await {
        Ok(Some(o)) => Ok(o),
        Ok(None) => Err(Error::new(not_found_text::<K>(name))),
        Err(e) => Err(e.into()),
    }
}

/// Owner reference to `owner` with `controller: true, blockOwnerDeletion: true` (GATE-4, PS-20, ...).
pub fn controller_owner_ref<K: Resource<DynamicType = ()>>(owner: &K) -> OwnerReference {
    OwnerReference {
        api_version: K::api_version(&()).to_string(),
        kind: K::kind(&()).to_string(),
        name: owner.meta().name.clone().unwrap_or_default(),
        uid: owner.meta().uid.clone().unwrap_or_default(),
        controller: Some(true),
        block_owner_deletion: Some(true),
    }
}

/// The controller owner reference of an object, if any.
pub fn controller_of(meta: &ObjectMeta) -> Option<&OwnerReference> {
    meta.owner_references.as_ref()?.iter().find(|o| o.controller == Some(true))
}

/// Whether `meta`'s controller owner reference points at `owner_uid`.
pub fn is_controlled_by(meta: &ObjectMeta, owner_uid: &str) -> bool {
    controller_of(meta).map(|o| o.uid == owner_uid).unwrap_or(false)
}

pub fn has_finalizer(meta: &ObjectMeta, f: &str) -> bool {
    meta.finalizers.as_ref().map(|l| l.iter().any(|x| x == f)).unwrap_or(false)
}

pub fn is_terminating(meta: &ObjectMeta) -> bool {
    meta.deletion_timestamp.is_some()
}

/// Sets `metadata.finalizers` to `list` with optimistic locking on `resource_version` (a merge patch that
/// carries the resourceVersion: fails with 409 if the object changed since it was read).
pub async fn patch_finalizers<K>(ctx: &Context, obj: &K, list: Vec<String>) -> Result<K, kube::Error>
where
    K: HasApi + Clone + DeserializeOwned + Debug,
{
    let m = obj.meta();
    let api: Api<K> = api_for(ctx, m.namespace.as_deref().unwrap_or(""));
    let patch = json!({"metadata": {"resourceVersion": m.resource_version, "finalizers": list}});
    api.patch(m.name.as_deref().unwrap_or(""), &PatchParams::default(), &Patch::Merge(&patch)).await
}

/// Adds finalizer `f` if missing (re-reading and retrying on conflicts). Returns the updated object.
pub async fn add_finalizer<K>(ctx: &Context, obj: &K, f: &str) -> Result<K, kube::Error>
where
    K: HasApi + Clone + DeserializeOwned + Debug,
{
    modify_finalizers(ctx, obj, |l| {
        if !l.iter().any(|x| x == f) {
            l.push(f.to_string());
        }
    })
    .await
}

/// Removes finalizer `f` if present (re-reading and retrying on conflicts). Returns the updated object
/// (`None` if the object is gone afterwards).
pub async fn remove_finalizer<K>(ctx: &Context, obj: &K, f: &str) -> Result<Option<K>, kube::Error>
where
    K: HasApi + Clone + DeserializeOwned + Debug,
{
    match modify_finalizers(ctx, obj, |l| l.retain(|x| x != f)).await {
        Ok(o) => Ok(Some(o)),
        Err(e) if is_not_found(&e) => Ok(None),
        Err(e) => Err(e),
    }
}

async fn modify_finalizers<K, F>(ctx: &Context, obj: &K, f: F) -> Result<K, kube::Error>
where
    K: HasApi + Clone + DeserializeOwned + Debug,
    F: Fn(&mut Vec<String>),
{
    let mut cur = obj.clone();
    let mut attempt = 0;
    loop {
        let before = cur.meta().finalizers.clone().unwrap_or_default();
        let mut after = before.clone();
        f(&mut after);
        if after == before {
            return Ok(cur);
        }
        match patch_finalizers(ctx, &cur, after).await {
            Ok(o) => return Ok(o),
            Err(e) if is_conflict(&e) && attempt < 5 => {
                attempt += 1;
                let m = obj.meta();
                let api: Api<K> = api_for(ctx, m.namespace.as_deref().unwrap_or(""));
                cur = api.get(m.name.as_deref().unwrap_or("")).await?;
            }
            Err(e) => return Err(e),
        }
    }
}

/// Server-side apply (forced) of `body` (a full object JSON with apiVersion, kind, metadata.name,
/// metadata.namespace) with field manager `manager`.
pub async fn apply<K>(
    ctx: &Context,
    namespace: &str,
    name: &str,
    body: &serde_json::Value,
    manager: &str,
) -> Result<K, kube::Error>
where
    K: HasApi + Clone + DeserializeOwned + Debug,
{
    let api: Api<K> = api_for(ctx, namespace);
    api.patch(name, &PatchParams::apply(manager).force(), &Patch::Apply(body)).await
}

/// JSON merge patch of an object (not its status).
pub async fn merge_patch<K>(
    ctx: &Context,
    namespace: &str,
    name: &str,
    patch: &serde_json::Value,
) -> Result<K, kube::Error>
where
    K: HasApi + Clone + DeserializeOwned + Debug,
{
    let api: Api<K> = api_for(ctx, namespace);
    api.patch(name, &PatchParams::default(), &Patch::Merge(patch)).await
}

/// Deletes an object; "not found" is success.
pub async fn delete_ignore_missing<K>(ctx: &Context, namespace: &str, name: &str) -> Result<(), kube::Error>
where
    K: HasApi + Clone + DeserializeOwned + Debug,
{
    let api: Api<K> = api_for(ctx, namespace);
    match api.delete(name, &DeleteParams::background()).await {
        Ok(_) => Ok(()),
        Err(e) if is_not_found(&e) => Ok(()),
        Err(e) => Err(e),
    }
}

/// Skeleton of an SSA body for a promoter kind: apiVersion, kind, metadata {name, namespace, labels}.
/// Labels get the instance-ID label of C-24 added.
pub fn apply_body<K: PromoterResource>(
    ctx: &Context,
    namespace: &str,
    name: &str,
    labels: std::collections::BTreeMap<String, String>,
) -> serde_json::Value {
    let mut labels = labels;
    labels.extend(ctx.instance_labels());
    let mut meta = json!({"name": name, "labels": labels});
    if !namespace.is_empty() {
        meta["namespace"] = json!(namespace);
    }
    json!({"apiVersion": API_VERSION, "kind": K::KIND, "metadata": meta})
}

/// The `generation` of an object (0 if unset).
pub fn generation(meta: &ObjectMeta) -> i64 {
    meta.generation.unwrap_or(0)
}

/// `metadata.name` (empty if unset).
pub fn name_of(meta: &ObjectMeta) -> &str {
    meta.name.as_deref().unwrap_or("")
}

/// `metadata.namespace` (empty if unset).
pub fn namespace_of(meta: &ObjectMeta) -> &str {
    meta.namespace.as_deref().unwrap_or("")
}

/// A label value (empty if unset).
pub fn label<'a>(meta: &'a ObjectMeta, key: &str) -> &'a str {
    meta.labels.as_ref().and_then(|l| l.get(key)).map(|s| s.as_str()).unwrap_or("")
}
