//! scm.md implementation: provider dispatch (SCM-1), credentials (SCM-5, SCM-6), WRCS-66/67 helpers.

pub mod azuredevops;
pub mod bitbucket_cloud;
pub mod bitbucket_datacenter;
pub mod fake;
pub mod gitea;
pub mod github;
pub mod gitlab;

use async_trait::async_trait;
use promoter_core::scmresolve::ScmContext;
use promoter_core::services::{AuthHeaders, ScmClient, ScmService};
use promoter_core::types::ProviderType;
use promoter_core::{Context, Error};
use std::sync::Arc;

pub struct ScmServiceImpl {}

impl ScmServiceImpl {
    pub fn new() -> Self {
        ScmServiceImpl {}
    }
}

impl Default for ScmServiceImpl {
    fn default() -> Self {
        Self::new()
    }
}

fn unsupported(scm: &ScmContext) -> Error {
    Error::new(format!("unsupported SCM provider: {}", scm.provider_name))
}

/// Builds the client for a resolved repository with the given HTTPS client.
pub async fn build_client(http: reqwest::Client, scm: &ScmContext) -> Result<Arc<dyn ScmClient>, Error> {
    if !scm.git_repository.spec.has_block(scm.provider_type) {
        return Err(Error::new("wrong ScmProvider configured for Repository"));
    }
    Ok(match scm.provider_type {
        ProviderType::GitHub => github::shared(github::GitHubClient::new(http, scm).await?),
        ProviderType::GitLab => Arc::new(gitlab::GitLabClient::new(http, scm)?),
        ProviderType::AzureDevOps => Arc::new(azuredevops::AzureClient::new(http, scm).await?),
        ProviderType::BitbucketCloud => Arc::new(bitbucket_cloud::BitbucketCloudClient::new(http, scm)?),
        ProviderType::BitbucketDataCenter => Arc::new(bitbucket_datacenter::BitbucketDataCenterClient::new(http, scm)?),
        ProviderType::Gitea => Arc::new(gitea::GiteaClient::new(http, scm, false)?),
        ProviderType::Forgejo => Arc::new(gitea::GiteaClient::new(http, scm, true)?),
        ProviderType::Fake => fake::FakeClient::new(scm),
    })
}

/// WRCS-66: headers that authenticate API calls as the provider.
pub async fn auth_headers(http: &reqwest::Client, scm: &ScmContext) -> Result<AuthHeaders, Error> {
    let auth = |v: String| vec![("Authorization".to_string(), v)];
    Ok(match scm.provider_type {
        ProviderType::GitHub => {
            let owner = scm.git_repository.spec.github.as_ref().map(|r| r.owner.clone()).unwrap_or_default();
            let tok = github::installation_token(http, &github::AppAuth::from_scm(scm), &owner).await?;
            auth(format!("token {tok}"))
        }
        ProviderType::GitLab => vec![("Private-Token".to_string(), gitlab::token(scm)?)],
        ProviderType::AzureDevOps => auth(azuredevops::authorization(http, scm).await?),
        ProviderType::BitbucketCloud => auth(format!("Bearer {}", bitbucket_cloud::token(scm)?)),
        ProviderType::BitbucketDataCenter => auth(bitbucket_datacenter::authorization(scm)?),
        ProviderType::Gitea | ProviderType::Forgejo => auth(gitea::authorization(scm)?),
        ProviderType::Fake => vec![],
    })
}

/// WRCS-67: the allowed API host.
pub fn allowed_host(scm: &ScmContext) -> String {
    let d = scm.domain();
    if !d.is_empty() {
        return d;
    }
    match scm.provider_type {
        ProviderType::GitHub => "api.github.com".into(),
        ProviderType::GitLab => "gitlab.com".into(),
        ProviderType::BitbucketCloud => "api.bitbucket.org".into(),
        ProviderType::AzureDevOps => "dev.azure.com".into(),
        _ => d,
    }
}

#[async_trait]
impl ScmService for ScmServiceImpl {
    async fn client(&self, ctx: &Arc<Context>, scm: &ScmContext) -> Result<Arc<dyn ScmClient>, Error> {
        if scm.provider.provider_type().is_none() {
            return Err(unsupported(scm));
        }
        build_client(crate::http::shared_client(ctx), scm).await
    }
    async fn api_auth_headers(&self, ctx: &Arc<Context>, scm: &ScmContext) -> Result<AuthHeaders, Error> {
        if scm.provider.provider_type().is_none() {
            return Err(unsupported(scm));
        }
        auth_headers(&crate::http::shared_client(ctx), scm).await
    }
    fn allowed_api_host(&self, scm: &ScmContext) -> String {
        allowed_host(scm)
    }
}
