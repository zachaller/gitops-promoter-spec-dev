//! ScmProvider / ClusterScmProvider / GitRepository / CommitStatus / PullRequest.

use super::common::*;
use serde::{Deserialize, Serialize};

fn is_zero(v: &i64) -> bool {
    *v == 0
}
fn is_false(b: &bool) -> bool {
    !*b
}

// ---------------------------------------------------------------- ScmProvider / ClusterScmProvider

/// Spec of ScmProvider and ClusterScmProvider (the latter may also set `azureDevOps.workloadIdentity`).
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ScmProviderSpec {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub secret_ref: Option<NameRef>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub github: Option<GitHubProvider>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub gitlab: Option<DomainProvider>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub azure_dev_ops: Option<AzureDevOpsProvider>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub bitbucket_cloud: Option<DomainProvider>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub bitbucket_data_center: Option<DomainProvider>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub gitea: Option<DomainProvider>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub forgejo: Option<DomainProvider>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub fake: Option<DomainProvider>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct GitHubProvider {
    #[serde(rename = "appID", default)]
    pub app_id: i64,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub domain: String,
    #[serde(rename = "installationID", default, skip_serializing_if = "is_zero")]
    pub installation_id: i64,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct DomainProvider {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub domain: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct AzureDevOpsProvider {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub domain: String,
    #[serde(default)]
    pub organization: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub workload_identity: Option<WorkloadIdentity>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct WorkloadIdentity {
    #[serde(rename = "clientID", default, skip_serializing_if = "String::is_empty")]
    pub client_id: String,
    #[serde(rename = "tenantID", default, skip_serializing_if = "String::is_empty")]
    pub tenant_id: String,
}

/// The provider types (`scm.md` SCM-1).
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum ProviderType {
    GitHub,
    GitLab,
    AzureDevOps,
    BitbucketCloud,
    BitbucketDataCenter,
    Gitea,
    Forgejo,
    Fake,
}

impl ProviderType {
    /// The spec block name (`github`, `gitlab`, `azureDevOps`, ...).
    pub fn block_name(&self) -> &'static str {
        match self {
            ProviderType::GitHub => "github",
            ProviderType::GitLab => "gitlab",
            ProviderType::AzureDevOps => "azureDevOps",
            ProviderType::BitbucketCloud => "bitbucketCloud",
            ProviderType::BitbucketDataCenter => "bitbucketDataCenter",
            ProviderType::Gitea => "gitea",
            ProviderType::Forgejo => "forgejo",
            ProviderType::Fake => "fake",
        }
    }
}

impl ScmProviderSpec {
    /// The provider type: the (first) block that is set. `None` if no block is set.
    pub fn provider_type(&self) -> Option<ProviderType> {
        if self.github.is_some() {
            Some(ProviderType::GitHub)
        } else if self.gitlab.is_some() {
            Some(ProviderType::GitLab)
        } else if self.azure_dev_ops.is_some() {
            Some(ProviderType::AzureDevOps)
        } else if self.bitbucket_cloud.is_some() {
            Some(ProviderType::BitbucketCloud)
        } else if self.bitbucket_data_center.is_some() {
            Some(ProviderType::BitbucketDataCenter)
        } else if self.gitea.is_some() {
            Some(ProviderType::Gitea)
        } else if self.forgejo.is_some() {
            Some(ProviderType::Forgejo)
        } else if self.fake.is_some() {
            Some(ProviderType::Fake)
        } else {
            None
        }
    }

    /// The provider's `domain` (empty when unset).
    pub fn domain(&self) -> String {
        match self.provider_type() {
            Some(ProviderType::GitHub) => self.github.as_ref().map(|p| p.domain.clone()),
            Some(ProviderType::GitLab) => self.gitlab.as_ref().map(|p| p.domain.clone()),
            Some(ProviderType::AzureDevOps) => self.azure_dev_ops.as_ref().map(|p| p.domain.clone()),
            Some(ProviderType::BitbucketCloud) => self.bitbucket_cloud.as_ref().map(|p| p.domain.clone()),
            Some(ProviderType::BitbucketDataCenter) => self.bitbucket_data_center.as_ref().map(|p| p.domain.clone()),
            Some(ProviderType::Gitea) => self.gitea.as_ref().map(|p| p.domain.clone()),
            Some(ProviderType::Forgejo) => self.forgejo.as_ref().map(|p| p.domain.clone()),
            Some(ProviderType::Fake) => self.fake.as_ref().map(|p| p.domain.clone()),
            None => None,
        }
        .unwrap_or_default()
    }

    /// The `secretRef.name`, if set and non-empty.
    pub fn secret_name(&self) -> Option<&str> {
        self.secret_ref.as_ref().map(|r| r.name.as_str()).filter(|n| !n.is_empty())
    }
}

// ---------------------------------------------------------------- GitRepository

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct GitRepositorySpec {
    #[serde(default)]
    pub scm_provider_ref: ScmProviderRef,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub github: Option<OwnerNameRepo>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub gitlab: Option<GitLabRepo>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub azure_dev_ops: Option<ProjectNameRepo>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub bitbucket_cloud: Option<OwnerNameRepo>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub bitbucket_data_center: Option<ProjectNameRepo>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub gitea: Option<OwnerNameRepo>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub forgejo: Option<OwnerNameRepo>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub fake: Option<OwnerNameRepo>,
}

impl GitRepositorySpec {
    /// The (first) repository block that is set, as a provider type.
    pub fn provider_type(&self) -> Option<ProviderType> {
        if self.github.is_some() {
            Some(ProviderType::GitHub)
        } else if self.gitlab.is_some() {
            Some(ProviderType::GitLab)
        } else if self.azure_dev_ops.is_some() {
            Some(ProviderType::AzureDevOps)
        } else if self.bitbucket_cloud.is_some() {
            Some(ProviderType::BitbucketCloud)
        } else if self.bitbucket_data_center.is_some() {
            Some(ProviderType::BitbucketDataCenter)
        } else if self.gitea.is_some() {
            Some(ProviderType::Gitea)
        } else if self.forgejo.is_some() {
            Some(ProviderType::Forgejo)
        } else if self.fake.is_some() {
            Some(ProviderType::Fake)
        } else {
            None
        }
    }

    /// Whether the block of the given provider type is set.
    pub fn has_block(&self, t: ProviderType) -> bool {
        match t {
            ProviderType::GitHub => self.github.is_some(),
            ProviderType::GitLab => self.gitlab.is_some(),
            ProviderType::AzureDevOps => self.azure_dev_ops.is_some(),
            ProviderType::BitbucketCloud => self.bitbucket_cloud.is_some(),
            ProviderType::BitbucketDataCenter => self.bitbucket_data_center.is_some(),
            ProviderType::Gitea => self.gitea.is_some(),
            ProviderType::Forgejo => self.forgejo.is_some(),
            ProviderType::Fake => self.fake.is_some(),
        }
    }
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ScmProviderRef {
    /// `ScmProvider` (CRD default) or `ClusterScmProvider`.
    #[serde(default)]
    pub kind: String,
    #[serde(default)]
    pub name: String,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct OwnerNameRepo {
    #[serde(default)]
    pub owner: String,
    #[serde(default)]
    pub name: String,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ProjectNameRepo {
    #[serde(default)]
    pub project: String,
    #[serde(default)]
    pub name: String,
}

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct GitLabRepo {
    #[serde(default)]
    pub namespace: String,
    #[serde(default)]
    pub name: String,
    #[serde(rename = "projectId", default)]
    pub project_id: i64,
}

// ---------------------------------------------------------------- CommitStatus

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct CommitStatusSpec {
    #[serde(default)]
    pub git_repository_ref: NameRef,
    #[serde(default)]
    pub sha: String,
    #[serde(default)]
    pub name: String,
    /// Required by the CRD: always serialized (may be empty).
    #[serde(default)]
    pub description: String,
    #[serde(default)]
    pub phase: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub url: String,
    /// absent / `["scm"]` / explicit `[]` are three cases (commit-status.md CS-6, GATE-7).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub publish_to: Option<Vec<String>>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct CommitStatusStatus {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub conditions: Vec<Condition>,
    #[serde(rename = "id", default, skip_serializing_if = "String::is_empty")]
    pub id: String,
    #[serde(rename = "instanceID", default, skip_serializing_if = "String::is_empty")]
    pub instance_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub observed_generation: Option<i64>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub phase: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub sha: String,
}

// ---------------------------------------------------------------- PullRequest

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PullRequestSpec {
    #[serde(default)]
    pub git_repository_ref: NameRef,
    #[serde(default)]
    pub title: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub description: String,
    #[serde(default)]
    pub source_branch: String,
    #[serde(default)]
    pub target_branch: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub commit: Option<PullRequestCommit>,
    #[serde(default)]
    pub merge_sha: String,
    /// `open` (default), `merged`, `closed`.
    #[serde(default)]
    pub state: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub labels: Option<Vec<String>>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct PullRequestCommit {
    #[serde(default)]
    pub message: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PullRequestStatus {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub conditions: Vec<Condition>,
    #[serde(rename = "id", default, skip_serializing_if = "String::is_empty")]
    pub id: String,
    #[serde(rename = "instanceID", default, skip_serializing_if = "String::is_empty")]
    pub instance_id: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub observed_generation: Option<i64>,
    /// '' | open | merged | closed | merged-or-closed | unknown
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub state: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub merged_target_sha: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pr_creation_time: Option<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub url: String,
    #[serde(rename = "scmSyncedSpecDigest", default, skip_serializing_if = "String::is_empty")]
    pub scm_synced_spec_digest: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub applied_labels: Option<Vec<String>>,
    #[serde(default, skip_serializing_if = "is_false")]
    pub externally_merged_or_closed: bool,
}
