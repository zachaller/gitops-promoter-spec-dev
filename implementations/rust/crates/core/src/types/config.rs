//! ControllerConfiguration spec (controller-configuration.md).

use serde::{Deserialize, Serialize};

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ControllerConfigurationSpec {
    #[serde(rename = "instanceID", default, skip_serializing_if = "Option::is_none")]
    pub instance_id: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub scope: String,
    #[serde(default)]
    pub promotion_strategy: SectionConfig,
    #[serde(default)]
    pub change_transfer_policy: SectionConfig,
    #[serde(default)]
    pub change_transfer_policy_history: SectionConfig,
    #[serde(default)]
    pub pull_request: PullRequestSectionConfig,
    #[serde(default)]
    pub commit_status: SectionConfig,
    #[serde(rename = "argocdCommitStatus", default)]
    pub argocd_commit_status: ArgoCDSectionConfig,
    #[serde(default)]
    pub dependents_successful_commit_status: SectionConfig,
    #[serde(default)]
    pub git_commit_status: SectionConfig,
    #[serde(default)]
    pub restore_active_commit: SectionConfig,
    #[serde(default)]
    pub scheduled_commit_status: SectionConfig,
    #[serde(default)]
    pub timed_commit_status: SectionConfig,
    #[serde(default)]
    pub web_request_commit_status: WebRequestSectionConfig,
    #[serde(default)]
    pub cluster_scm_provider: ClusterScmProviderConfig,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub metrics: Option<serde_json::Value>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SectionConfig {
    #[serde(default)]
    pub work_queue: WorkQueue,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PullRequestSectionConfig {
    #[serde(default)]
    pub work_queue: WorkQueue,
    #[serde(default)]
    pub template: PullRequestTemplate,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PullRequestTemplate {
    #[serde(default)]
    pub title: String,
    #[serde(default)]
    pub description: String,
    #[serde(default)]
    pub commit_message: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ArgoCDSectionConfig {
    #[serde(default)]
    pub work_queue: WorkQueue,
    #[serde(default = "default_true")]
    pub watch_local_applications: bool,
}

fn default_true() -> bool {
    true
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct WebRequestSectionConfig {
    #[serde(default)]
    pub work_queue: WorkQueue,
    /// `Enabled` (default) or `Disabled`.
    #[serde(default)]
    pub namespace_metadata: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct ClusterScmProviderConfig {
    /// `Enabled` (default) or `Disabled`.
    #[serde(default)]
    pub mode: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct WorkQueue {
    #[serde(default)]
    pub max_concurrent_reconciles: i64,
    #[serde(default)]
    pub requeue_duration: String,
    #[serde(default)]
    pub rate_limiter: RateLimiterConfig,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct RateLimiterConfig {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub bucket: Option<BucketLimiter>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub exponential_failure: Option<ExponentialLimiter>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub fast_slow: Option<FastSlowLimiter>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_of: Option<Vec<RateLimiterConfig>>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct BucketLimiter {
    #[serde(default)]
    pub bucket: i64,
    #[serde(default)]
    pub qps: i64,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ExponentialLimiter {
    #[serde(default)]
    pub base_delay: String,
    #[serde(default)]
    pub max_delay: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct FastSlowLimiter {
    #[serde(default)]
    pub fast_delay: String,
    #[serde(default)]
    pub max_fast_attempts: i64,
    #[serde(default)]
    pub slow_delay: String,
}
