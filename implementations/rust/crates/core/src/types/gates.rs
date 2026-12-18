//! Gate kinds (except WebRequestCommitStatus, see wrcs.rs) and the Argo CD Application.

use super::common::*;
use serde::{Deserialize, Serialize};

// ---------------------------------------------------------------- TimedCommitStatus

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TimedCommitStatusSpec {
    #[serde(default)]
    pub promotion_strategy_ref: NameRef,
    #[serde(default)]
    pub key: String,
    #[serde(default)]
    pub environments: Vec<TimedEnvironment>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub publish_to: Option<Vec<String>>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct TimedEnvironment {
    #[serde(default)]
    pub branch: String,
    #[serde(default)]
    pub duration: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TimedCommitStatusStatus {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub conditions: Vec<Condition>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub environments: Vec<TimedEnvironmentStatus>,
    #[serde(rename = "instanceID", default, skip_serializing_if = "String::is_empty")]
    pub instance_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub observed_generation: Option<i64>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TimedEnvironmentStatus {
    pub branch: String,
    pub sha: String,
    pub commit_time: String,
    pub required_duration: String,
    pub phase: String,
    pub at_most_duration_remaining: String,
}

// ---------------------------------------------------------------- ArgoCDCommitStatus

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ArgoCDCommitStatusSpec {
    #[serde(default)]
    pub promotion_strategy_ref: NameRef,
    #[serde(default)]
    pub application_selector: LabelSelector,
    #[serde(default)]
    pub key: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub url: Option<UrlTemplateSpec>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub publish_to: Option<Vec<String>>,
}

/// `spec.url` of ArgoCD / DependentsSuccessful gates.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct UrlTemplateSpec {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub template: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub options: Vec<String>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ArgoCDCommitStatusStatus {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub conditions: Vec<Condition>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub applications_selected: Vec<ApplicationsSelected>,
    #[serde(rename = "instanceID", default, skip_serializing_if = "String::is_empty")]
    pub instance_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub observed_generation: Option<i64>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ApplicationsSelected {
    pub namespace: String,
    pub name: String,
    pub phase: String,
    pub sha: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_transition_time: Option<String>,
    pub environment: String,
    pub cluster_name: String,
}

// ---------------------------------------------------------------- GitCommitStatus

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct GitCommitStatusSpec {
    #[serde(default)]
    pub promotion_strategy_ref: NameRef,
    #[serde(default)]
    pub key: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub description: String,
    #[serde(default)]
    pub expression: String,
    /// `active` (default) or `proposed`.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub target: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub publish_to: Option<Vec<String>>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct GitCommitStatusStatus {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub conditions: Vec<Condition>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub environments: Vec<GitCommitStatusEnvironmentStatus>,
    #[serde(rename = "instanceID", default, skip_serializing_if = "String::is_empty")]
    pub instance_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub observed_generation: Option<i64>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct GitCommitStatusEnvironmentStatus {
    pub branch: String,
    pub proposed_hydrated_sha: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub active_hydrated_sha: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub targeted_sha: String,
    pub phase: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub expression_result: Option<bool>,
}

// ---------------------------------------------------------------- DependentsSuccessfulCommitStatus

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct DependentsSuccessfulCommitStatusSpec {
    #[serde(default)]
    pub promotion_strategy_ref: NameRef,
    #[serde(default)]
    pub key: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub url: Option<UrlTemplateSpec>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub publish_to: Option<Vec<String>>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct DependentsSuccessfulCommitStatusStatus {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub conditions: Vec<Condition>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub environments: Vec<DependentsSuccessfulEnvironmentStatus>,
    #[serde(rename = "instanceID", default, skip_serializing_if = "String::is_empty")]
    pub instance_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub observed_generation: Option<i64>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct DependentsSuccessfulEnvironmentStatus {
    pub branch: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub phase: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub description: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub url: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub reported_sha: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub active_commit_statuses: Vec<CommitStatusPhase>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub upstreams: Vec<UpstreamSnapshot>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct UpstreamSnapshot {
    pub branch: String,
    pub satisfied: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub reason: String,
}

// ---------------------------------------------------------------- ScheduledCommitStatus

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ScheduledCommitStatusSpec {
    #[serde(default)]
    pub promotion_strategy_ref: NameRef,
    #[serde(default)]
    pub key: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub timezone: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub allow: Vec<ScheduleWindow>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub exclude: Vec<ScheduleWindow>,
    #[serde(default)]
    pub environments: Vec<ScheduledEnvironment>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub publish_to: Option<Vec<String>>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct ScheduleWindow {
    #[serde(default)]
    pub cron: String,
    #[serde(default)]
    pub duration: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub timezone: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub description: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct ScheduledEnvironment {
    #[serde(default)]
    pub branch: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub allow: Vec<ScheduleWindow>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub exclude: Vec<ScheduleWindow>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ScheduledCommitStatusStatus {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub conditions: Vec<Condition>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub environments: Vec<ScheduledEnvironmentStatus>,
    #[serde(rename = "instanceID", default, skip_serializing_if = "String::is_empty")]
    pub instance_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub observed_generation: Option<i64>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct ScheduledEnvironmentStatus {
    pub branch: String,
    pub sha: String,
    pub phase: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub active: Option<WindowRef>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub next: Option<WindowRef>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct WindowRef {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub allow: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub exclude: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub transition: Option<String>,
}

// ---------------------------------------------------------------- Argo CD Application (argoproj.io/v1alpha1)

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ApplicationSpec {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub source: Option<ApplicationSource>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub source_hydrator: Option<SourceHydrator>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ApplicationSource {
    #[serde(rename = "repoURL", default)]
    pub repo_url: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub target_revision: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SourceHydrator {
    #[serde(default)]
    pub dry_source: DrySource,
    #[serde(default)]
    pub sync_source: SyncSource,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct DrySource {
    #[serde(rename = "repoURL", default)]
    pub repo_url: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SyncSource {
    #[serde(default)]
    pub target_branch: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct ApplicationStatus {
    #[serde(default)]
    pub health: ApplicationHealth,
    #[serde(default)]
    pub sync: ApplicationSync,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ApplicationHealth {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub status: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_transition_time: Option<String>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct ApplicationSync {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub status: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub revision: String,
}
