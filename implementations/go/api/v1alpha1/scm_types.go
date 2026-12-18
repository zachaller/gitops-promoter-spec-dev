package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ---- SCM providers -------------------------------------------------------------------------------------------

type GitHub struct {
	Domain         string `json:"domain,omitempty"`
	AppID          int64  `json:"appID"`
	InstallationID int64  `json:"installationID,omitempty"`
}

type GitLab struct {
	Domain string `json:"domain,omitempty"`
}

type Forgejo struct {
	Domain string `json:"domain"`
}

type Gitea struct {
	Domain string `json:"domain"`
}

type BitbucketCloud struct {
	Domain string `json:"domain,omitempty"`
}

type BitbucketDataCenter struct {
	Domain string `json:"domain"`
}

type AzureDevOpsWorkloadIdentity struct {
	ClientID string `json:"clientID,omitempty"`
	TenantID string `json:"tenantID,omitempty"`
}

type AzureDevOps struct {
	Domain       string `json:"domain,omitempty"`
	Organization string `json:"organization"`
	// Only on ClusterScmProvider (the ScmProvider CRD has no such field).
	WorkloadIdentity *AzureDevOpsWorkloadIdentity `json:"workloadIdentity,omitempty"`
}

type Fake struct {
	Domain string `json:"domain,omitempty"`
}

// ScmProviderSpec is the spec of both ScmProvider and ClusterScmProvider. Exactly one provider block is set.
type ScmProviderSpec struct {
	SecretRef           *corev1.LocalObjectReference `json:"secretRef,omitempty"`
	GitHub              *GitHub                      `json:"github,omitempty"`
	GitLab              *GitLab                      `json:"gitlab,omitempty"`
	Forgejo             *Forgejo                     `json:"forgejo,omitempty"`
	Gitea               *Gitea                       `json:"gitea,omitempty"`
	BitbucketCloud      *BitbucketCloud              `json:"bitbucketCloud,omitempty"`
	BitbucketDataCenter *BitbucketDataCenter         `json:"bitbucketDataCenter,omitempty"`
	AzureDevOps         *AzureDevOps                 `json:"azureDevOps,omitempty"`
	Fake                *Fake                        `json:"fake,omitempty"`
}

// ProviderName returns the JSON name of the provider block that is set ("github", "gitlab", "forgejo", "gitea",
// "bitbucketCloud", "bitbucketDataCenter", "azureDevOps", "fake"), or "" if none.
func (s *ScmProviderSpec) ProviderName() string {
	switch {
	case s.GitHub != nil:
		return "github"
	case s.GitLab != nil:
		return "gitlab"
	case s.Forgejo != nil:
		return "forgejo"
	case s.Gitea != nil:
		return "gitea"
	case s.BitbucketCloud != nil:
		return "bitbucketCloud"
	case s.BitbucketDataCenter != nil:
		return "bitbucketDataCenter"
	case s.AzureDevOps != nil:
		return "azureDevOps"
	case s.Fake != nil:
		return "fake"
	}
	return ""
}

type ScmProviderStatus struct {
	CommonStatus `json:",inline"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type ScmProvider struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ScmProviderSpec   `json:"spec,omitempty"`
	Status            ScmProviderStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ScmProviderList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ScmProvider `json:"items"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
type ClusterScmProvider struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ScmProviderSpec   `json:"spec,omitempty"`
	Status            ScmProviderStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ClusterScmProviderList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClusterScmProvider `json:"items"`
}

func (o *ScmProvider) GetCommonStatus() *CommonStatus        { return &o.Status.CommonStatus }
func (o *ClusterScmProvider) GetCommonStatus() *CommonStatus { return &o.Status.CommonStatus }

// ---- GitRepository -------------------------------------------------------------------------------------------

type GitHubRepo struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
}

type GitLabRepo struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	ProjectID int64  `json:"projectId"`
}

type ForgejoRepo struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
}

type GiteaRepo struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
}

type BitbucketCloudRepo struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
}

type BitbucketDataCenterRepo struct {
	Project string `json:"project"`
	Name    string `json:"name"`
}

type AzureDevOpsRepo struct {
	Project string `json:"project"`
	Name    string `json:"name"`
}

type FakeRepo struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
}

type ScmProviderObjectReference struct {
	// ScmProvider (default) or ClusterScmProvider.
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type GitRepositorySpec struct {
	GitHub              *GitHubRepo                `json:"github,omitempty"`
	GitLab              *GitLabRepo                `json:"gitlab,omitempty"`
	Forgejo             *ForgejoRepo               `json:"forgejo,omitempty"`
	Gitea               *GiteaRepo                 `json:"gitea,omitempty"`
	BitbucketCloud      *BitbucketCloudRepo        `json:"bitbucketCloud,omitempty"`
	BitbucketDataCenter *BitbucketDataCenterRepo   `json:"bitbucketDataCenter,omitempty"`
	AzureDevOps         *AzureDevOpsRepo           `json:"azureDevOps,omitempty"`
	Fake                *FakeRepo                  `json:"fake,omitempty"`
	ScmProviderRef      ScmProviderObjectReference `json:"scmProviderRef"`
}

// ProviderName returns the JSON name of the repository block that is set (same names as ScmProviderSpec).
func (s *GitRepositorySpec) ProviderName() string {
	switch {
	case s.GitHub != nil:
		return "github"
	case s.GitLab != nil:
		return "gitlab"
	case s.Forgejo != nil:
		return "forgejo"
	case s.Gitea != nil:
		return "gitea"
	case s.BitbucketCloud != nil:
		return "bitbucketCloud"
	case s.BitbucketDataCenter != nil:
		return "bitbucketDataCenter"
	case s.AzureDevOps != nil:
		return "azureDevOps"
	case s.Fake != nil:
		return "fake"
	}
	return ""
}

type GitRepositoryStatus struct {
	CommonStatus `json:",inline"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type GitRepository struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              GitRepositorySpec   `json:"spec,omitempty"`
	Status            GitRepositoryStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type GitRepositoryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GitRepository `json:"items"`
}

func (o *GitRepository) GetCommonStatus() *CommonStatus { return &o.Status.CommonStatus }

func init() {
	SchemeBuilder.Register(&ScmProvider{}, &ScmProviderList{}, &ClusterScmProvider{}, &ClusterScmProviderList{},
		&GitRepository{}, &GitRepositoryList{})
}
