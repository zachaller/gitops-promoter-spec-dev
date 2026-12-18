//! ControllerConfiguration access: start-up settings (C-13) and live settings (C-11, C-17).

use crate::duration::parse_std;
use crate::errors::Error;
use crate::types::*;
use std::time::Duration;

/// A `<section>` of rule C-15's table.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum Section {
    PromotionStrategy,
    ChangeTransferPolicy,
    ChangeTransferPolicyHistory,
    PullRequest,
    CommitStatus,
    ArgoCDCommitStatus,
    DependentsSuccessfulCommitStatus,
    GitCommitStatus,
    RestoreActiveCommit,
    ScheduledCommitStatus,
    TimedCommitStatus,
    WebRequestCommitStatus,
}

impl Section {
    /// The section's work queue settings in a CC spec.
    pub fn work_queue<'a>(&self, spec: &'a ControllerConfigurationSpec) -> &'a WorkQueue {
        match self {
            Section::PromotionStrategy => &spec.promotion_strategy.work_queue,
            Section::ChangeTransferPolicy => &spec.change_transfer_policy.work_queue,
            Section::ChangeTransferPolicyHistory => &spec.change_transfer_policy_history.work_queue,
            Section::PullRequest => &spec.pull_request.work_queue,
            Section::CommitStatus => &spec.commit_status.work_queue,
            Section::ArgoCDCommitStatus => &spec.argocd_commit_status.work_queue,
            Section::DependentsSuccessfulCommitStatus => &spec.dependents_successful_commit_status.work_queue,
            Section::GitCommitStatus => &spec.git_commit_status.work_queue,
            Section::RestoreActiveCommit => &spec.restore_active_commit.work_queue,
            Section::ScheduledCommitStatus => &spec.scheduled_commit_status.work_queue,
            Section::TimedCommitStatus => &spec.timed_commit_status.work_queue,
            Section::WebRequestCommitStatus => &spec.web_request_commit_status.work_queue,
        }
    }
}

/// Settings read once at start-up (C-13).
#[derive(Clone, Debug)]
pub struct StartupSettings {
    /// `spec.scope == Namespace`.
    pub namespace_scope: bool,
    /// `spec.clusterScmProvider.mode != Disabled` at start-up (SP-1).
    pub cluster_scm_provider_enabled: bool,
    /// `spec.argocdCommitStatus.watchLocalApplications` at start-up (C-72).
    pub watch_local_applications: bool,
    /// The full spec as read at start-up (rate limiters, maxConcurrentReconciles).
    pub spec: ControllerConfigurationSpec,
}

impl StartupSettings {
    pub fn from_spec(spec: &ControllerConfigurationSpec) -> Self {
        StartupSettings {
            namespace_scope: spec.scope == "Namespace",
            cluster_scm_provider_enabled: spec.cluster_scm_provider.mode != "Disabled",
            watch_local_applications: spec.argocd_commit_status.watch_local_applications,
            spec: spec.clone(),
        }
    }
}

/// The error text of C-17 when the CC cannot be read.
pub fn missing_config_error(namespace: &str) -> Error {
    let _ = namespace;
    Error::new(format!(
        "failed to get global promotion configuration: controllerconfigurations.promoter.argoproj.io \"{}\" not found",
        crate::names::CC_NAME
    ))
}

/// Parses a `requeueDuration` (empty means zero).
pub fn parse_requeue(s: &str) -> Result<Duration, Error> {
    if s.is_empty() {
        return Ok(Duration::ZERO);
    }
    parse_std(s).map_err(Error::new)
}
