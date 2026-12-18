package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// CommonStatus is inlined into every promoter status (rule C-30).
type CommonStatus struct {
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
	ObservedGeneration int64              `json:"observedGeneration,omitempty"`
	InstanceID         string             `json:"instanceID,omitempty"`
}

// StatusObject is implemented by every promoter kind (pointer receivers).
// +kubebuilder:object:generate=false
type StatusObject interface {
	metav1.Object
	GetCommonStatus() *CommonStatus
}

// ObjectReference is a reference by name, in the same namespace.
type ObjectReference struct {
	Name string `json:"name"`
}

// CommitStatusSelector selects CommitStatuses by key.
type CommitStatusSelector struct {
	Key string `json:"key"`
}

// CommitMetadata is the `commit` of a reference (GIT-21).
type CommitMetadata struct {
	Author  string      `json:"author,omitempty"`
	Body    string      `json:"body,omitempty"`
	Date    metav1.Time `json:"date,omitempty"`
	RepoURL string      `json:"repoURL,omitempty"`
	Sha     string      `json:"sha,omitempty"`
	Subject string      `json:"subject,omitempty"`
}

// RevisionReference is one entry of `references`.
type RevisionReference struct {
	Commit *CommitMetadata `json:"commit,omitempty"`
}

// CommitShaState is the `dry` / `hydrated` object of a commit state (CTP-21).
type CommitShaState struct {
	Sha        string              `json:"sha,omitempty"`
	CommitTime metav1.Time         `json:"commitTime,omitempty"`
	RepoURL    string              `json:"repoURL,omitempty"`
	Author     string              `json:"author,omitempty"`
	Subject    string              `json:"subject,omitempty"`
	Body       string              `json:"body,omitempty"`
	References []RevisionReference `json:"references,omitempty"`
}

// HydratorMetadata is the hydrator note (`note`), GIT-41/CTP-21.
type HydratorMetadata struct {
	RepoURL    string              `json:"repoURL,omitempty"`
	DrySha     string              `json:"drySha,omitempty"`
	Author     string              `json:"author,omitempty"`
	Date       metav1.Time         `json:"date,omitempty"`
	Subject    string              `json:"subject,omitempty"`
	Body       string              `json:"body,omitempty"`
	References []RevisionReference `json:"references,omitempty"`
}

// ChangeRequestPolicyCommitStatusPhase is one entry of `commitStatuses` (CTP-25).
type ChangeRequestPolicyCommitStatusPhase struct {
	Key         string `json:"key"`
	Phase       string `json:"phase"`
	Url         string `json:"url,omitempty"`
	Description string `json:"description,omitempty"`
}

// CommitBranchState is `status.active` / `status.proposed` of a CTP (and PS environments, history entries).
type CommitBranchState struct {
	Dry            CommitShaState                         `json:"dry,omitempty"`
	Hydrated       CommitShaState                         `json:"hydrated,omitempty"`
	CommitStatuses []ChangeRequestPolicyCommitStatusPhase `json:"commitStatuses,omitempty"`
	Note           *HydratorMetadata                      `json:"note,omitempty"`
}

// PullRequestCommonStatus is `status.pullRequest` of a CTP and `pullRequest` of PS environments and history.
type PullRequestCommonStatus struct {
	ID                       string      `json:"id,omitempty"`
	State                    string      `json:"state,omitempty"`
	PRCreationTime           metav1.Time `json:"prCreationTime,omitempty"`
	PRMergeTime              metav1.Time `json:"prMergeTime,omitempty"`
	Url                      string      `json:"url,omitempty"`
	ExternallyMergedOrClosed *bool       `json:"externallyMergedOrClosed,omitempty"`
	MergedTargetSha          string      `json:"mergedTargetSha,omitempty"`
}

// PullRequestConfiguration is `spec.pullRequest` of PS and CTP.
type PullRequestConfiguration struct {
	Labels *PullRequestLabelsConfiguration `json:"labels,omitempty"`
}

// PullRequestLabelsConfiguration holds the label expression (CTP-L1).
type PullRequestLabelsConfiguration struct {
	Expression string `json:"expression"`
}

// Phases and states used across kinds.
const (
	PhasePending = "pending"
	PhaseSuccess = "success"
	PhaseFailure = "failure"

	PullRequestOpen           = "open"
	PullRequestClosed         = "closed"
	PullRequestMerged         = "merged"
	PullRequestMergedOrClosed = "merged-or-closed"
	PullRequestUnknown        = "unknown"

	ScmProviderKind        = "ScmProvider"
	ClusterScmProviderKind = "ClusterScmProvider"
)
