//! Typed models of every CRD (field names as in `crds/*.yaml`).
//!
//! Conventions:
//! - Optional strings are `String` with `skip_serializing_if = "String::is_empty"` (absent == empty), except
//!   where the CRD requires the key (then always serialized).
//! - Times are `Option<String>` holding the API server's RFC 3339 text (use `crate::time` to parse/format).
//! - Lists where absent and `[]` mean different things (`publishTo`) are `Option<Vec<_>>`.
//! - Every top-level kind implements `kube::Resource` (so `kube::Api<Kind>` works) and [`PromoterResource`].

pub mod common;
pub mod config;
pub mod gates;
pub mod promotion;
pub mod scm;
pub mod wrcs;

pub use common::*;
pub use config::*;
pub use gates::*;
pub use promotion::*;
pub use scm::*;
pub use wrcs::*;

pub use k8s_openapi::api::core::v1::{Namespace, Secret};
pub use k8s_openapi::apimachinery::pkg::apis::meta::v1::{ObjectMeta, OwnerReference};

/// Implemented by every promoter kind (and the Argo CD Application).
pub trait PromoterResource:
    kube::Resource<DynamicType = ()>
    + crate::k8s::HasApi
    + Clone
    + serde::Serialize
    + serde::de::DeserializeOwned
    + std::fmt::Debug
    + Send
    + Sync
    + 'static
{
    const KIND: &'static str;
    const PLURAL: &'static str;
    const NAMESPACED: bool;
    /// `status.conditions` (empty slice when there is no status).
    fn conditions(&self) -> &[Condition];
    /// The `status` as JSON (`Value::Null` when absent).
    fn status_value(&self) -> serde_json::Value;
}

#[macro_export]
#[doc(hidden)]
macro_rules! __promoter_resource {
    ($name:ident, $spec:ty, $status:ty, $kind:literal, $plural:literal, $group:literal, $version:literal, $scope:ty, $namespaced:tt) => {
        #[derive(Clone, Debug, Default, serde::Serialize, serde::Deserialize)]
        pub struct $name {
            #[serde(rename = "apiVersion", default, skip_serializing_if = "String::is_empty")]
            pub api_version: String,
            #[serde(default, skip_serializing_if = "String::is_empty")]
            pub kind: String,
            #[serde(default)]
            pub metadata: k8s_openapi::apimachinery::pkg::apis::meta::v1::ObjectMeta,
            #[serde(default)]
            pub spec: $spec,
            #[serde(default)]
            pub status: $status,
        }

        impl $name {
            /// A new object with apiVersion/kind set.
            pub fn new(namespace: Option<&str>, name: &str, spec: $spec) -> Self {
                $name {
                    api_version: concat!($group, "/", $version).to_string(),
                    kind: $kind.to_string(),
                    metadata: k8s_openapi::apimachinery::pkg::apis::meta::v1::ObjectMeta {
                        name: Some(name.to_string()),
                        namespace: namespace.map(|s| s.to_string()),
                        ..Default::default()
                    },
                    spec,
                    status: Default::default(),
                }
            }
        }

        impl kube::Resource for $name {
            type DynamicType = ();
            type Scope = $scope;
            fn kind(_: &()) -> std::borrow::Cow<'_, str> {
                $kind.into()
            }
            fn group(_: &()) -> std::borrow::Cow<'_, str> {
                $group.into()
            }
            fn version(_: &()) -> std::borrow::Cow<'_, str> {
                $version.into()
            }
            fn plural(_: &()) -> std::borrow::Cow<'_, str> {
                $plural.into()
            }
            fn meta(&self) -> &k8s_openapi::apimachinery::pkg::apis::meta::v1::ObjectMeta {
                &self.metadata
            }
            fn meta_mut(&mut self) -> &mut k8s_openapi::apimachinery::pkg::apis::meta::v1::ObjectMeta {
                &mut self.metadata
            }
        }

        impl $crate::k8s::HasApi for $name {
            fn api(client: kube::Client, namespace: &str) -> kube::Api<Self> {
                $crate::__api_ctor!($namespaced, client, namespace)
            }
        }

        impl $crate::types::PromoterResource for $name {
            const KIND: &'static str = $kind;
            const PLURAL: &'static str = $plural;
            const NAMESPACED: bool = $namespaced;
            fn conditions(&self) -> &[$crate::types::Condition] {
                $crate::types::HasConditions::conditions_of(&self.status)
            }
            fn status_value(&self) -> serde_json::Value {
                serde_json::to_value(&self.status).unwrap_or(serde_json::Value::Null)
            }
        }
    };
}

#[macro_export]
#[doc(hidden)]
macro_rules! __api_ctor {
    (true, $c:expr, $ns:expr) => {
        kube::Api::namespaced($c, $ns)
    };
    (false, $c:expr, $ns:expr) => {{
        let _ = $ns;
        kube::Api::all($c)
    }};
}

/// Declares a namespaced promoter kind.
#[macro_export]
#[doc(hidden)]
macro_rules! promoter_kind {
    ($name:ident, $spec:ty, $status:ty, $kind:literal, $plural:literal) => {
        $crate::__promoter_resource!(
            $name,
            $spec,
            $status,
            $kind,
            $plural,
            "promoter.argoproj.io",
            "v1alpha1",
            k8s_openapi::NamespaceResourceScope,
            true
        );
    };
    ($name:ident, $spec:ty, $status:ty, $kind:literal, $plural:literal, cluster) => {
        $crate::__promoter_resource!(
            $name,
            $spec,
            $status,
            $kind,
            $plural,
            "promoter.argoproj.io",
            "v1alpha1",
            k8s_openapi::ClusterResourceScope,
            false
        );
    };
}

/// Status types expose their conditions through this trait.
pub trait HasConditions {
    fn conditions_of(&self) -> &[Condition];
}

#[macro_export]
#[doc(hidden)]
macro_rules! has_conditions {
    ($($t:ty),*) => { $(impl $crate::types::HasConditions for $t { fn conditions_of(&self) -> &[$crate::types::Condition] { &self.conditions } })* };
}

impl HasConditions for ApplicationStatus {
    fn conditions_of(&self) -> &[Condition] {
        &[]
    }
}

promoter_kind!(
    ControllerConfiguration,
    ControllerConfigurationSpec,
    BasicStatus,
    "ControllerConfiguration",
    "controllerconfigurations"
);
promoter_kind!(ScmProvider, ScmProviderSpec, BasicStatus, "ScmProvider", "scmproviders");
promoter_kind!(ClusterScmProvider, ScmProviderSpec, BasicStatus, "ClusterScmProvider", "clusterscmproviders", cluster);
promoter_kind!(GitRepository, GitRepositorySpec, BasicStatus, "GitRepository", "gitrepositories");
promoter_kind!(CommitStatus, CommitStatusSpec, CommitStatusStatus, "CommitStatus", "commitstatuses");
promoter_kind!(PullRequest, PullRequestSpec, PullRequestStatus, "PullRequest", "pullrequests");
promoter_kind!(
    PromotionStrategy,
    PromotionStrategySpec,
    PromotionStrategyStatus,
    "PromotionStrategy",
    "promotionstrategies"
);
promoter_kind!(
    ChangeTransferPolicy,
    ChangeTransferPolicySpec,
    ChangeTransferPolicyStatus,
    "ChangeTransferPolicy",
    "changetransferpolicies"
);
promoter_kind!(
    ChangeTransferPolicyHistory,
    ChangeTransferPolicyHistorySpec,
    ChangeTransferPolicyHistoryStatus,
    "ChangeTransferPolicyHistory",
    "changetransferpolicyhistories"
);
promoter_kind!(
    RestoreActiveCommit,
    RestoreActiveCommitSpec,
    RestoreActiveCommitStatus,
    "RestoreActiveCommit",
    "restoreactivecommits"
);
promoter_kind!(
    TimedCommitStatus,
    TimedCommitStatusSpec,
    TimedCommitStatusStatus,
    "TimedCommitStatus",
    "timedcommitstatuses"
);
promoter_kind!(
    ArgoCDCommitStatus,
    ArgoCDCommitStatusSpec,
    ArgoCDCommitStatusStatus,
    "ArgoCDCommitStatus",
    "argocdcommitstatuses"
);
promoter_kind!(GitCommitStatus, GitCommitStatusSpec, GitCommitStatusStatus, "GitCommitStatus", "gitcommitstatuses");
promoter_kind!(
    DependentsSuccessfulCommitStatus,
    DependentsSuccessfulCommitStatusSpec,
    DependentsSuccessfulCommitStatusStatus,
    "DependentsSuccessfulCommitStatus",
    "dependentssuccessfulcommitstatuses"
);
promoter_kind!(
    ScheduledCommitStatus,
    ScheduledCommitStatusSpec,
    ScheduledCommitStatusStatus,
    "ScheduledCommitStatus",
    "scheduledcommitstatuses"
);
promoter_kind!(
    WebRequestCommitStatus,
    WebRequestCommitStatusSpec,
    WebRequestCommitStatusStatus,
    "WebRequestCommitStatus",
    "webrequestcommitstatuses"
);
__promoter_resource!(
    Application,
    ApplicationSpec,
    ApplicationStatus,
    "Application",
    "applications",
    "argoproj.io",
    "v1alpha1",
    k8s_openapi::NamespaceResourceScope,
    true
);

has_conditions!(
    BasicStatus,
    CommitStatusStatus,
    PullRequestStatus,
    PromotionStrategyStatus,
    ChangeTransferPolicyStatus,
    ChangeTransferPolicyHistoryStatus,
    RestoreActiveCommitStatus,
    TimedCommitStatusStatus,
    ArgoCDCommitStatusStatus,
    GitCommitStatusStatus,
    DependentsSuccessfulCommitStatusStatus,
    ScheduledCommitStatusStatus,
    WebRequestCommitStatusStatus
);
