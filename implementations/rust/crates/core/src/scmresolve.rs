//! SCM provider resolution (common.md C-80 to C-84): GitRepository -> ScmProvider/ClusterScmProvider -> Secret.

use crate::ctx::Context;
use crate::k8s::{api_error_text, is_not_found, not_found_text};
use crate::types::*;
use std::collections::BTreeMap;

/// Which provider kind a GitRepository references.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ProviderKind {
    ScmProvider,
    ClusterScmProvider,
}

impl ProviderKind {
    pub fn as_str(&self) -> &'static str {
        match self {
            ProviderKind::ScmProvider => "ScmProvider",
            ProviderKind::ClusterScmProvider => "ClusterScmProvider",
        }
    }
}

/// The result of a successful resolution.
#[derive(Clone, Debug)]
pub struct ScmContext {
    /// Namespace of the object being evaluated (and of the GitRepository).
    pub namespace: String,
    pub git_repository: GitRepository,
    pub provider_kind: ProviderKind,
    pub provider_name: String,
    /// The provider's spec (ScmProvider and ClusterScmProvider share the type).
    pub provider: ScmProviderSpec,
    /// The provider type (block set on the provider).
    pub provider_type: ProviderType,
    /// Name of the credentials Secret (empty for Azure DevOps workload identity, C-83).
    pub secret_name: String,
    /// Namespace of the Secret (N for ScmProvider, the controller namespace for ClusterScmProvider).
    pub secret_namespace: String,
    /// `Secret.data`, decoded as UTF-8 (lossy). Empty with workload identity.
    pub secret_data: BTreeMap<String, String>,
}

impl ScmContext {
    /// A Secret key, `None` when absent or empty ("missing" in scm.md).
    pub fn secret_value(&self, key: &str) -> Option<&str> {
        self.secret_data.get(key).map(|s| s.as_str()).filter(|s| !s.is_empty())
    }
    /// The provider's `domain` (may be empty).
    pub fn domain(&self) -> String {
        self.provider.domain()
    }
}

/// A resolution failure: the C-82 description, plus which object was missing (for pull-request.md PR-14).
#[derive(Clone, Debug)]
pub struct ResolveError {
    pub message: String,
    /// `(type, name)` of a missing object: type is `promoter.argoproj.io/GitRepository`,
    /// `promoter.argoproj.io/ScmProvider`, `promoter.argoproj.io/ClusterScmProvider` or `Secret`.
    pub missing: Option<(String, String)>,
}

impl std::fmt::Display for ResolveError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(&self.message)
    }
}

impl From<ResolveError> for crate::errors::Error {
    fn from(e: ResolveError) -> Self {
        crate::errors::Error::new(e.message)
    }
}

fn rerr(message: String, missing: Option<(&str, &str)>) -> ResolveError {
    ResolveError { message, missing: missing.map(|(a, b)| (a.to_string(), b.to_string())) }
}

/// Resolves the GitRepository `repo_name` in `namespace` to its provider and Secret (C-80 .. C-83).
pub async fn resolve(ctx: &Context, namespace: &str, repo_name: &str) -> Result<ScmContext, ResolveError> {
    let repo = match crate::k8s::get_visible::<GitRepository>(ctx, namespace, repo_name).await {
        Ok(Some(r)) => r,
        Ok(None) => {
            return Err(rerr(
                format!("failed to get GitRepository: {}", not_found_text::<GitRepository>(repo_name)),
                Some(("promoter.argoproj.io/GitRepository", repo_name)),
            ))
        }
        Err(e) => {
            let missing = is_not_found(&e).then_some(("promoter.argoproj.io/GitRepository", repo_name));
            return Err(rerr(format!("failed to get GitRepository: {}", api_error_text(&e)), missing));
        }
    };
    resolve_repository(ctx, namespace, repo).await
}

/// Resolution starting from an already read GitRepository.
pub async fn resolve_repository(
    ctx: &Context,
    namespace: &str,
    repo: GitRepository,
) -> Result<ScmContext, ResolveError> {
    let repo_name = repo.metadata.name.clone().unwrap_or_default();
    let pref = repo.spec.scm_provider_ref.clone();
    let kind = match pref.kind.as_str() {
        "" | "ScmProvider" => ProviderKind::ScmProvider,
        "ClusterScmProvider" => ProviderKind::ClusterScmProvider,
        other => return Err(rerr(format!("unsupported ScmProvider kind: {other}"), None)),
    };
    let (spec, secret_ns) = match kind {
        ProviderKind::ScmProvider => match crate::k8s::get_visible::<ScmProvider>(ctx, namespace, &pref.name).await {
            Ok(Some(p)) => (p.spec, namespace.to_string()),
            Ok(None) => {
                return Err(rerr(
                    format!("failed to get ScmProvider: {}", not_found_text::<ScmProvider>(&pref.name)),
                    Some(("promoter.argoproj.io/ScmProvider", &pref.name)),
                ))
            }
            Err(e) => {
                let missing = is_not_found(&e).then_some(("promoter.argoproj.io/ScmProvider", pref.name.as_str()));
                return Err(rerr(format!("failed to get ScmProvider: {}", api_error_text(&e)), missing));
            }
        },
        ProviderKind::ClusterScmProvider => {
            if !ctx.cluster_scm_provider_enabled_now() {
                return Err(rerr(
                    format!(
                        "GitRepository \"{repo_name}\" references ClusterScmProvider \"{}\", but ClusterScmProvider support is disabled (ControllerConfiguration spec.clusterScmProvider.mode)",
                        pref.name
                    ),
                    None,
                ));
            }
            match crate::k8s::get_visible::<ClusterScmProvider>(ctx, "", &pref.name).await {
                Ok(Some(p)) => (p.spec, ctx.controller_namespace.clone()),
                Ok(None) => {
                    return Err(rerr(
                        format!(
                            "failed to get ClusterScmProvider: {}",
                            not_found_text::<ClusterScmProvider>(&pref.name)
                        ),
                        Some(("promoter.argoproj.io/ClusterScmProvider", &pref.name)),
                    ))
                }
                Err(e) => {
                    let missing =
                        is_not_found(&e).then_some(("promoter.argoproj.io/ClusterScmProvider", pref.name.as_str()));
                    return Err(rerr(format!("failed to get ClusterScmProvider: {}", api_error_text(&e)), missing));
                }
            }
        }
    };
    let kind_s = kind.as_str();
    let workload_identity = kind == ProviderKind::ClusterScmProvider
        && spec.azure_dev_ops.as_ref().map(|a| a.workload_identity.is_some()).unwrap_or(false);

    let mut secret_name = String::new();
    let mut secret_data = BTreeMap::new();
    if !workload_identity {
        let Some(sname) = spec.secret_name().map(|s| s.to_string()) else {
            return Err(rerr(format!("{kind_s} \"{}\" has no secretRef", pref.name), None));
        };
        match crate::k8s::get_visible::<Secret>(ctx, &secret_ns, &sname).await {
            Ok(Some(s)) => {
                if let Some(d) = s.data {
                    for (k, v) in d {
                        secret_data.insert(k, String::from_utf8_lossy(&v.0).into_owned());
                    }
                }
                if let Some(d) = s.string_data {
                    for (k, v) in d {
                        secret_data.entry(k).or_insert(v);
                    }
                }
            }
            Ok(None) => {
                return Err(rerr(
                    format!("secret from {kind_s} not found: {}", not_found_text::<Secret>(&sname)),
                    Some(("Secret", &sname)),
                ))
            }
            Err(e) if is_not_found(&e) => {
                return Err(rerr(
                    format!("secret from {kind_s} not found: {}", api_error_text(&e)),
                    Some(("Secret", &sname)),
                ))
            }
            Err(e) => return Err(rerr(format!("failed to get Secret from {kind_s}: {}", api_error_text(&e)), None)),
        }
        secret_name = sname;
    }

    let provider_type = match spec.provider_type() {
        Some(t) if repo.spec.has_block(t) => t,
        _ => return Err(rerr("wrong ScmProvider configured for Repository".into(), None)),
    };

    Ok(ScmContext {
        namespace: namespace.to_string(),
        git_repository: repo,
        provider_kind: kind,
        provider_name: pref.name,
        provider: spec,
        provider_type,
        secret_name,
        secret_namespace: secret_ns,
        secret_data,
    })
}
