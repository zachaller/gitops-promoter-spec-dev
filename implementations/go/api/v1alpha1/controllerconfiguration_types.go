package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ControllerConfigurationName is the only ControllerConfiguration the program reads (C-10).
const ControllerConfigurationName = "promoter-controller-configuration"

type FastSlowRateLimiter struct {
	FastDelay       string `json:"fastDelay"`
	SlowDelay       string `json:"slowDelay"`
	MaxFastAttempts int    `json:"maxFastAttempts"`
}

type ExponentialFailureRateLimiter struct {
	BaseDelay string `json:"baseDelay"`
	MaxDelay  string `json:"maxDelay"`
}

type BucketRateLimiter struct {
	Qps    int `json:"qps"`
	Bucket int `json:"bucket"`
}

type RateLimiterTypes struct {
	FastSlow           *FastSlowRateLimiter           `json:"fastSlow,omitempty"`
	ExponentialFailure *ExponentialFailureRateLimiter `json:"exponentialFailure,omitempty"`
	Bucket             *BucketRateLimiter             `json:"bucket,omitempty"`
}

type RateLimiterConfig struct {
	FastSlow           *FastSlowRateLimiter           `json:"fastSlow,omitempty"`
	ExponentialFailure *ExponentialFailureRateLimiter `json:"exponentialFailure,omitempty"`
	Bucket             *BucketRateLimiter             `json:"bucket,omitempty"`
	MaxOf              []RateLimiterTypes             `json:"maxOf,omitempty"`
}

type WorkQueue struct {
	RequeueDuration         string            `json:"requeueDuration,omitempty"`
	MaxConcurrentReconciles int               `json:"maxConcurrentReconciles,omitempty"`
	RateLimiter             RateLimiterConfig `json:"rateLimiter,omitempty"`
}

type WorkQueueSection struct {
	WorkQueue WorkQueue `json:"workQueue,omitempty"`
}

type PullRequestTemplate struct {
	Title         string `json:"title,omitempty"`
	Description   string `json:"description,omitempty"`
	CommitMessage string `json:"commitMessage,omitempty"`
}

type PullRequestConfigurationSection struct {
	Template  PullRequestTemplate `json:"template,omitempty"`
	WorkQueue WorkQueue           `json:"workQueue,omitempty"`
}

type ArgoCDCommitStatusConfiguration struct {
	WatchLocalApplications *bool     `json:"watchLocalApplications,omitempty"`
	WorkQueue              WorkQueue `json:"workQueue,omitempty"`
}

type WebRequestCommitStatusConfiguration struct {
	// Enabled (default) or Disabled.
	NamespaceMetadata string    `json:"namespaceMetadata,omitempty"`
	WorkQueue         WorkQueue `json:"workQueue,omitempty"`
}

type ClusterScmProviderConfiguration struct {
	// Enabled (default) or Disabled.
	Mode string `json:"mode,omitempty"`
}

type ControllerConfigurationSpec struct {
	InstanceID string `json:"instanceID,omitempty"`
	// Cluster (default) or Namespace.
	Scope                            string                              `json:"scope,omitempty"`
	ClusterScmProvider               ClusterScmProviderConfiguration     `json:"clusterScmProvider,omitempty"`
	PromotionStrategy                WorkQueueSection                    `json:"promotionStrategy,omitempty"`
	ChangeTransferPolicy             WorkQueueSection                    `json:"changeTransferPolicy,omitempty"`
	ChangeTransferPolicyHistory      WorkQueueSection                    `json:"changeTransferPolicyHistory,omitempty"`
	PullRequest                      PullRequestConfigurationSection     `json:"pullRequest,omitempty"`
	CommitStatus                     WorkQueueSection                    `json:"commitStatus,omitempty"`
	ArgoCDCommitStatus               ArgoCDCommitStatusConfiguration     `json:"argocdCommitStatus,omitempty"`
	DependentsSuccessfulCommitStatus WorkQueueSection                    `json:"dependentsSuccessfulCommitStatus,omitempty"`
	GitCommitStatus                  WorkQueueSection                    `json:"gitCommitStatus,omitempty"`
	RestoreActiveCommit              WorkQueueSection                    `json:"restoreActiveCommit,omitempty"`
	ScheduledCommitStatus            WorkQueueSection                    `json:"scheduledCommitStatus,omitempty"`
	TimedCommitStatus                WorkQueueSection                    `json:"timedCommitStatus,omitempty"`
	WebRequestCommitStatus           WebRequestCommitStatusConfiguration `json:"webRequestCommitStatus,omitempty"`
}

// WorkQueueFor returns the work queue settings of a section of rule C-15 ("promotionStrategy", "pullRequest", ...).
// Unknown sections give nil.
func (s *ControllerConfigurationSpec) WorkQueueFor(section string) *WorkQueue {
	switch section {
	case "promotionStrategy":
		return &s.PromotionStrategy.WorkQueue
	case "changeTransferPolicy":
		return &s.ChangeTransferPolicy.WorkQueue
	case "changeTransferPolicyHistory":
		return &s.ChangeTransferPolicyHistory.WorkQueue
	case "pullRequest":
		return &s.PullRequest.WorkQueue
	case "commitStatus":
		return &s.CommitStatus.WorkQueue
	case "argocdCommitStatus":
		return &s.ArgoCDCommitStatus.WorkQueue
	case "dependentsSuccessfulCommitStatus":
		return &s.DependentsSuccessfulCommitStatus.WorkQueue
	case "gitCommitStatus":
		return &s.GitCommitStatus.WorkQueue
	case "restoreActiveCommit":
		return &s.RestoreActiveCommit.WorkQueue
	case "scheduledCommitStatus":
		return &s.ScheduledCommitStatus.WorkQueue
	case "timedCommitStatus":
		return &s.TimedCommitStatus.WorkQueue
	case "webRequestCommitStatus":
		return &s.WebRequestCommitStatus.WorkQueue
	}
	return nil
}

type ControllerConfigurationStatus struct {
	CommonStatus `json:",inline"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type ControllerConfiguration struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ControllerConfigurationSpec   `json:"spec,omitempty"`
	Status            ControllerConfigurationStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ControllerConfigurationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ControllerConfiguration `json:"items"`
}

func (o *ControllerConfiguration) GetCommonStatus() *CommonStatus { return &o.Status.CommonStatus }

func init() {
	SchemeBuilder.Register(&ControllerConfiguration{}, &ControllerConfigurationList{})
}
