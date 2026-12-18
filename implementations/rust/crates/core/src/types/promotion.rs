//! PromotionStrategy, ChangeTransferPolicy, ChangeTransferPolicyHistory, RestoreActiveCommit.

use super::common::*;
use serde::{Deserialize, Serialize};

fn is_false(b: &bool) -> bool {
    !*b
}

// ---------------------------------------------------------------- PromotionStrategy

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PromotionStrategySpec {
    #[serde(default)]
    pub git_repository_ref: NameRef,
    #[serde(default)]
    pub order_commit_status_ref: OrderCommitStatusRef,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub active_path: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub active_commit_statuses: Vec<CommitStatusSelector>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub proposed_commit_statuses: Vec<CommitStatusSelector>,
    #[serde(default)]
    pub environments: Vec<Environment>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pull_request: Option<PullRequestConfig>,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct OrderCommitStatusRef {
    #[serde(default)]
    pub group: String,
    #[serde(default)]
    pub kind: String,
    #[serde(default)]
    pub name: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Environment {
    #[serde(default)]
    pub branch: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub active_path: String,
    /// CRD default true; `None` when the user did not set it (PS-20 cares).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub auto_merge: Option<bool>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub active_commit_statuses: Vec<CommitStatusSelector>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub proposed_commit_statuses: Vec<CommitStatusSelector>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub depends_on: Vec<String>,
}

/// `spec.pullRequest` of PS and CTP.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct PullRequestConfig {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub labels: Option<PullRequestLabels>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct PullRequestLabels {
    #[serde(default)]
    pub expression: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PromotionStrategyStatus {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub conditions: Vec<Condition>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub environments: Vec<EnvironmentStatus>,
    #[serde(rename = "instanceID", default, skip_serializing_if = "String::is_empty")]
    pub instance_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub observed_generation: Option<i64>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct EnvironmentStatus {
    #[serde(default)]
    pub branch: String,
    /// Required by the CRD: always serialized.
    #[serde(default)]
    pub active: CommitBranchState,
    /// Required by the CRD: always serialized.
    #[serde(default)]
    pub proposed: CommitBranchState,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pull_request: Option<PullRequestCommonStatus>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub last_healthy_dry_shas: Vec<HealthyDrySha>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct HealthyDrySha {
    #[serde(default)]
    pub sha: String,
    #[serde(default)]
    pub time: String,
}

// ---------------------------------------------------------------- ChangeTransferPolicy

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ChangeTransferPolicySpec {
    #[serde(default)]
    pub git_repository_ref: NameRef,
    #[serde(default)]
    pub active_branch: String,
    #[serde(default)]
    pub proposed_branch: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub active_path: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub active_commit_statuses: Vec<CommitStatusSelector>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub proposed_commit_statuses: Vec<CommitStatusSelector>,
    /// CRD default true.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub auto_merge: Option<bool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pull_request: Option<PullRequestConfig>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ChangeTransferPolicyStatus {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub conditions: Vec<Condition>,
    #[serde(default, skip_serializing_if = "CommitBranchState::is_empty")]
    pub active: CommitBranchState,
    #[serde(default, skip_serializing_if = "CommitBranchState::is_empty")]
    pub proposed: CommitBranchState,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pull_request: Option<PullRequestCommonStatus>,
    #[serde(rename = "instanceID", default, skip_serializing_if = "String::is_empty")]
    pub instance_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub observed_generation: Option<i64>,
}

// ---------------------------------------------------------------- ChangeTransferPolicyHistory

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ChangeTransferPolicyHistorySpec {
    #[serde(default)]
    pub git_repository_ref: NameRef,
    #[serde(default)]
    pub active_branch: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub active_path: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ChangeTransferPolicyHistoryStatus {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub conditions: Vec<Condition>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub history: Option<Vec<HistoryEntry>>,
    #[serde(rename = "instanceID", default, skip_serializing_if = "String::is_empty")]
    pub instance_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub observed_generation: Option<i64>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct HistoryEntry {
    #[serde(default)]
    pub active: CommitBranchState,
    #[serde(default)]
    pub proposed: HistoryProposed,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pull_request: Option<PullRequestCommonStatus>,
    #[serde(default, skip_serializing_if = "is_false")]
    pub merge_commit_snapshot_mismatch: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub restored_from: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub restore_unblocked_at: Option<String>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct HistoryProposed {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub commit_statuses: Vec<CommitStatusPhase>,
    #[serde(default, skip_serializing_if = "CommitMetadata::is_empty")]
    pub hydrated: CommitMetadata,
}

// ---------------------------------------------------------------- RestoreActiveCommit

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct RestoreActiveCommitSpec {
    #[serde(default)]
    pub promotion_strategy_ref: NameRef,
    #[serde(default)]
    pub branch: String,
    #[serde(default)]
    pub sha: String,
    /// CRD default true; absent counts as true.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub block_environment: Option<bool>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct RestoreActiveCommitStatus {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub conditions: Vec<Condition>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub active_sha: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub blocked_dry_sha: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub restored_from: String,
    #[serde(rename = "instanceID", default, skip_serializing_if = "String::is_empty")]
    pub instance_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub observed_generation: Option<i64>,
}
