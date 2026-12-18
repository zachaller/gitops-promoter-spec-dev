package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ---- PromotionStrategy ---------------------------------------------------------------------------------------

type OrderCommitStatusRef struct {
	Group string `json:"group,omitempty"`
	Kind  string `json:"kind,omitempty"`
	Name  string `json:"name,omitempty"`
}

type Environment struct {
	Branch                 string                 `json:"branch"`
	AutoMerge              *bool                  `json:"autoMerge,omitempty"`
	ActivePath             string                 `json:"activePath,omitempty"`
	ActiveCommitStatuses   []CommitStatusSelector `json:"activeCommitStatuses,omitempty"`
	ProposedCommitStatuses []CommitStatusSelector `json:"proposedCommitStatuses,omitempty"`
	DependsOn              []string               `json:"dependsOn,omitempty"`
}

type PromotionStrategySpec struct {
	RepositoryReference    ObjectReference           `json:"gitRepositoryRef"`
	OrderCommitStatusRef   OrderCommitStatusRef      `json:"orderCommitStatusRef"`
	ActiveCommitStatuses   []CommitStatusSelector    `json:"activeCommitStatuses,omitempty"`
	ProposedCommitStatuses []CommitStatusSelector    `json:"proposedCommitStatuses,omitempty"`
	Environments           []Environment             `json:"environments"`
	ActivePath             string                    `json:"activePath,omitempty"`
	PullRequest            *PullRequestConfiguration `json:"pullRequest,omitempty"`
}

type HealthyDryShas struct {
	Sha  string      `json:"sha"`
	Time metav1.Time `json:"time"`
}

type EnvironmentStatus struct {
	Branch             string                   `json:"branch"`
	Active             CommitBranchState        `json:"active"`
	Proposed           CommitBranchState        `json:"proposed"`
	PullRequest        *PullRequestCommonStatus `json:"pullRequest,omitempty"`
	LastHealthyDryShas []HealthyDryShas         `json:"lastHealthyDryShas,omitempty"`
}

type PromotionStrategyStatus struct {
	Environments []EnvironmentStatus `json:"environments,omitempty"`
	CommonStatus `json:",inline"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type PromotionStrategy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              PromotionStrategySpec   `json:"spec,omitempty"`
	Status            PromotionStrategyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type PromotionStrategyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PromotionStrategy `json:"items"`
}

// ---- ChangeTransferPolicy ------------------------------------------------------------------------------------

type ChangeTransferPolicySpec struct {
	RepositoryReference    ObjectReference           `json:"gitRepositoryRef"`
	ProposedBranch         string                    `json:"proposedBranch"`
	ActiveBranch           string                    `json:"activeBranch"`
	ActivePath             string                    `json:"activePath,omitempty"`
	AutoMerge              *bool                     `json:"autoMerge,omitempty"`
	ActiveCommitStatuses   []CommitStatusSelector    `json:"activeCommitStatuses,omitempty"`
	ProposedCommitStatuses []CommitStatusSelector    `json:"proposedCommitStatuses,omitempty"`
	PullRequest            *PullRequestConfiguration `json:"pullRequest,omitempty"`
}

type ChangeTransferPolicyStatus struct {
	Proposed     CommitBranchState        `json:"proposed,omitempty"`
	Active       CommitBranchState        `json:"active,omitempty"`
	PullRequest  *PullRequestCommonStatus `json:"pullRequest,omitempty"`
	CommonStatus `json:",inline"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type ChangeTransferPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ChangeTransferPolicySpec   `json:"spec,omitempty"`
	Status            ChangeTransferPolicyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ChangeTransferPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ChangeTransferPolicy `json:"items"`
}

// ---- ChangeTransferPolicyHistory -----------------------------------------------------------------------------

type ChangeTransferPolicyHistorySpec struct {
	RepositoryReference ObjectReference `json:"gitRepositoryRef"`
	ActiveBranch        string          `json:"activeBranch"`
	ActivePath          string          `json:"activePath,omitempty"`
}

// HistoryProposed is the `proposed` of a history entry (hydrated and commitStatuses only).
type HistoryProposed struct {
	Hydrated       CommitShaState                         `json:"hydrated,omitempty"`
	CommitStatuses []ChangeRequestPolicyCommitStatusPhase `json:"commitStatuses,omitempty"`
}

type History struct {
	Active                      CommitBranchState        `json:"active,omitempty"`
	Proposed                    HistoryProposed          `json:"proposed,omitempty"`
	PullRequest                 *PullRequestCommonStatus `json:"pullRequest,omitempty"`
	MergeCommitSnapshotMismatch bool                     `json:"mergeCommitSnapshotMismatch,omitempty"`
	RestoredFrom                string                   `json:"restoredFrom,omitempty"`
	RestoreUnblockedAt          *metav1.Time             `json:"restoreUnblockedAt,omitempty"`
}

type ChangeTransferPolicyHistoryStatus struct {
	History      []History `json:"history,omitempty"`
	CommonStatus `json:",inline"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type ChangeTransferPolicyHistory struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ChangeTransferPolicyHistorySpec   `json:"spec,omitempty"`
	Status            ChangeTransferPolicyHistoryStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ChangeTransferPolicyHistoryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ChangeTransferPolicyHistory `json:"items"`
}

// ---- PullRequest ---------------------------------------------------------------------------------------------

type CommitConfiguration struct {
	Message string `json:"message,omitempty"`
}

type PullRequestSpec struct {
	RepositoryReference ObjectReference     `json:"gitRepositoryRef"`
	Title               string              `json:"title"`
	TargetBranch        string              `json:"targetBranch"`
	SourceBranch        string              `json:"sourceBranch"`
	Description         string              `json:"description,omitempty"`
	Commit              CommitConfiguration `json:"commit,omitempty"`
	// open (default), merged or closed.
	State    string   `json:"state"`
	MergeSha string   `json:"mergeSha"`
	Labels   []string `json:"labels,omitempty"`
}

type PullRequestStatus struct {
	ID                       string      `json:"id,omitempty"`
	State                    string      `json:"state,omitempty"`
	PRCreationTime           metav1.Time `json:"prCreationTime,omitempty"`
	Url                      string      `json:"url,omitempty"`
	ExternallyMergedOrClosed *bool       `json:"externallyMergedOrClosed,omitempty"`
	MergedTargetSha          string      `json:"mergedTargetSha,omitempty"`
	SCMSyncedSpecDigest      string      `json:"scmSyncedSpecDigest,omitempty"`
	AppliedLabels            []string    `json:"appliedLabels,omitempty"`
	CommonStatus             `json:",inline"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type PullRequest struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              PullRequestSpec   `json:"spec,omitempty"`
	Status            PullRequestStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type PullRequestList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PullRequest `json:"items"`
}

// ---- RestoreActiveCommit -------------------------------------------------------------------------------------

type RestoreActiveCommitSpec struct {
	PromotionStrategyRef ObjectReference `json:"promotionStrategyRef"`
	Branch               string          `json:"branch"`
	Sha                  string          `json:"sha"`
	BlockEnvironment     *bool           `json:"blockEnvironment,omitempty"`
}

type RestoreActiveCommitStatus struct {
	ActiveSha     string `json:"activeSha,omitempty"`
	BlockedDrySha string `json:"blockedDrySha,omitempty"`
	RestoredFrom  string `json:"restoredFrom,omitempty"`
	CommonStatus  `json:",inline"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type RestoreActiveCommit struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              RestoreActiveCommitSpec   `json:"spec,omitempty"`
	Status            RestoreActiveCommitStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type RestoreActiveCommitList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RestoreActiveCommit `json:"items"`
}

// ---- CommitStatus --------------------------------------------------------------------------------------------

type CommitStatusSpec struct {
	RepositoryReference ObjectReference `json:"gitRepositoryRef"`
	Sha                 string          `json:"sha"`
	Name                string          `json:"name"`
	Description         string          `json:"description"`
	Phase               string          `json:"phase"`
	Url                 string          `json:"url,omitempty"`
	// nil = absent (CRD default ["scm"] applies); empty non-nil = explicit [] (Kubernetes only).
	PublishTo []string `json:"publishTo,omitempty"`
}

type CommitStatusStatus struct {
	Sha          string `json:"sha,omitempty"`
	Phase        string `json:"phase,omitempty"`
	ID           string `json:"id,omitempty"`
	CommonStatus `json:",inline"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type CommitStatus struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              CommitStatusSpec   `json:"spec,omitempty"`
	Status            CommitStatusStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type CommitStatusList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []CommitStatus `json:"items"`
}

func (o *PromotionStrategy) GetCommonStatus() *CommonStatus           { return &o.Status.CommonStatus }
func (o *ChangeTransferPolicy) GetCommonStatus() *CommonStatus        { return &o.Status.CommonStatus }
func (o *ChangeTransferPolicyHistory) GetCommonStatus() *CommonStatus { return &o.Status.CommonStatus }
func (o *PullRequest) GetCommonStatus() *CommonStatus                 { return &o.Status.CommonStatus }
func (o *RestoreActiveCommit) GetCommonStatus() *CommonStatus         { return &o.Status.CommonStatus }
func (o *CommitStatus) GetCommonStatus() *CommonStatus                { return &o.Status.CommonStatus }

func init() {
	SchemeBuilder.Register(&PromotionStrategy{}, &PromotionStrategyList{},
		&ChangeTransferPolicy{}, &ChangeTransferPolicyList{},
		&ChangeTransferPolicyHistory{}, &ChangeTransferPolicyHistoryList{},
		&PullRequest{}, &PullRequestList{},
		&RestoreActiveCommit{}, &RestoreActiveCommitList{},
		&CommitStatus{}, &CommitStatusList{})
}
