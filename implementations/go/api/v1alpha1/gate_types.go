package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// URLTemplate is `spec.url` of ArgoCDCommitStatus and DependentsSuccessfulCommitStatus (TPL-7: field name URL).
type URLTemplate struct {
	Template string   `json:"template,omitempty"`
	Options  []string `json:"options,omitempty"`
}

// ---- TimedCommitStatus ---------------------------------------------------------------------------------------

type TimedCommitStatusEnvironment struct {
	Branch   string `json:"branch"`
	Duration string `json:"duration"`
}

type TimedCommitStatusSpec struct {
	PromotionStrategyRef ObjectReference                `json:"promotionStrategyRef"`
	Key                  string                         `json:"key,omitempty"`
	Environments         []TimedCommitStatusEnvironment `json:"environments"`
	PublishTo            []string                       `json:"publishTo,omitempty"`
}

type TimedCommitStatusEnvironmentStatus struct {
	Branch                  string      `json:"branch"`
	Sha                     string      `json:"sha"`
	CommitTime              metav1.Time `json:"commitTime"`
	RequiredDuration        string      `json:"requiredDuration"`
	Phase                   string      `json:"phase"`
	AtMostDurationRemaining string      `json:"atMostDurationRemaining"`
}

type TimedCommitStatusStatus struct {
	Environments []TimedCommitStatusEnvironmentStatus `json:"environments,omitempty"`
	CommonStatus `json:",inline"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type TimedCommitStatus struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              TimedCommitStatusSpec   `json:"spec,omitempty"`
	Status            TimedCommitStatusStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type TimedCommitStatusList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TimedCommitStatus `json:"items"`
}

// ---- ArgoCDCommitStatus --------------------------------------------------------------------------------------

type ArgoCDCommitStatusSpec struct {
	PromotionStrategyRef ObjectReference       `json:"promotionStrategyRef"`
	ApplicationSelector  *metav1.LabelSelector `json:"applicationSelector,omitempty"`
	Key                  string                `json:"key,omitempty"`
	URL                  URLTemplate           `json:"url,omitempty"`
	PublishTo            []string              `json:"publishTo,omitempty"`
}

type ApplicationsSelected struct {
	Namespace          string       `json:"namespace"`
	Name               string       `json:"name"`
	Phase              string       `json:"phase"`
	Sha                string       `json:"sha"`
	LastTransitionTime *metav1.Time `json:"lastTransitionTime,omitempty"`
	Environment        string       `json:"environment"`
	ClusterName        string       `json:"clusterName"`
}

type ArgoCDCommitStatusStatus struct {
	ApplicationsSelected []ApplicationsSelected `json:"applicationsSelected,omitempty"`
	CommonStatus         `json:",inline"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type ArgoCDCommitStatus struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ArgoCDCommitStatusSpec   `json:"spec,omitempty"`
	Status            ArgoCDCommitStatusStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ArgoCDCommitStatusList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ArgoCDCommitStatus `json:"items"`
}

// ---- DependentsSuccessfulCommitStatus ------------------------------------------------------------------------

type DependentsSuccessfulCommitStatusSpec struct {
	PromotionStrategyRef ObjectReference `json:"promotionStrategyRef"`
	Key                  string          `json:"key"`
	URL                  URLTemplate     `json:"url,omitempty"`
	PublishTo            []string        `json:"publishTo,omitempty"`
}

// DependentsSuccessfulEnvironmentPhase is inlined into the environment status (TPL-8).
type DependentsSuccessfulEnvironmentPhase struct {
	Phase       string `json:"phase,omitempty"`
	Description string `json:"description,omitempty"`
	Url         string `json:"url,omitempty"`
	ReportedSha string `json:"reportedSha,omitempty"`
}

type UpstreamSnapshot struct {
	Branch    string `json:"branch"`
	Satisfied bool   `json:"satisfied"`
	Reason    string `json:"reason,omitempty"`
}

type DependentsSuccessfulEnvironmentStatus struct {
	Branch                               string `json:"branch"`
	DependentsSuccessfulEnvironmentPhase `json:",inline"`
	ActiveCommitStatuses                 []ChangeRequestPolicyCommitStatusPhase `json:"activeCommitStatuses,omitempty"`
	Upstreams                            []UpstreamSnapshot                     `json:"upstreams,omitempty"`
}

type DependentsSuccessfulCommitStatusStatus struct {
	Environments []DependentsSuccessfulEnvironmentStatus `json:"environments,omitempty"`
	CommonStatus `json:",inline"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type DependentsSuccessfulCommitStatus struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DependentsSuccessfulCommitStatusSpec   `json:"spec,omitempty"`
	Status            DependentsSuccessfulCommitStatusStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type DependentsSuccessfulCommitStatusList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DependentsSuccessfulCommitStatus `json:"items"`
}

// ---- GitCommitStatus -----------------------------------------------------------------------------------------

type GitCommitStatusSpec struct {
	PromotionStrategyRef ObjectReference `json:"promotionStrategyRef"`
	Key                  string          `json:"key"`
	Description          string          `json:"description,omitempty"`
	// active (default) or proposed.
	Target     string   `json:"target,omitempty"`
	Expression string   `json:"expression"`
	PublishTo  []string `json:"publishTo,omitempty"`
}

type GitCommitStatusEnvironmentStatus struct {
	Branch              string `json:"branch"`
	ProposedHydratedSha string `json:"proposedHydratedSha"`
	ActiveHydratedSha   string `json:"activeHydratedSha,omitempty"`
	TargetedSha         string `json:"targetedSha,omitempty"`
	Phase               string `json:"phase"`
	ExpressionResult    *bool  `json:"expressionResult,omitempty"`
}

type GitCommitStatusStatus struct {
	Environments []GitCommitStatusEnvironmentStatus `json:"environments,omitempty"`
	CommonStatus `json:",inline"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type GitCommitStatus struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              GitCommitStatusSpec   `json:"spec,omitempty"`
	Status            GitCommitStatusStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type GitCommitStatusList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GitCommitStatus `json:"items"`
}

// ---- ScheduledCommitStatus -----------------------------------------------------------------------------------

type ScheduleWindow struct {
	Cron        string `json:"cron"`
	Duration    string `json:"duration"`
	Timezone    string `json:"timezone,omitempty"`
	Description string `json:"description,omitempty"`
}

type ScheduledCommitStatusEnvironment struct {
	Branch  string           `json:"branch"`
	Allow   []ScheduleWindow `json:"allow,omitempty"`
	Exclude []ScheduleWindow `json:"exclude,omitempty"`
}

type ScheduledCommitStatusSpec struct {
	PromotionStrategyRef ObjectReference                    `json:"promotionStrategyRef"`
	Key                  string                             `json:"key"`
	PublishTo            []string                           `json:"publishTo,omitempty"`
	Timezone             string                             `json:"timezone,omitempty"`
	Allow                []ScheduleWindow                   `json:"allow,omitempty"`
	Exclude              []ScheduleWindow                   `json:"exclude,omitempty"`
	Environments         []ScheduledCommitStatusEnvironment `json:"environments"`
}

type ScheduleWindowState struct {
	Allow      string      `json:"allow,omitempty"`
	Exclude    string      `json:"exclude,omitempty"`
	Transition metav1.Time `json:"transition,omitempty"`
}

type ScheduledCommitStatusEnvironmentStatus struct {
	Branch string               `json:"branch"`
	Sha    string               `json:"sha"`
	Phase  string               `json:"phase"`
	Active *ScheduleWindowState `json:"active,omitempty"`
	Next   *ScheduleWindowState `json:"next,omitempty"`
}

type ScheduledCommitStatusStatus struct {
	Environments []ScheduledCommitStatusEnvironmentStatus `json:"environments,omitempty"`
	CommonStatus `json:",inline"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type ScheduledCommitStatus struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ScheduledCommitStatusSpec   `json:"spec,omitempty"`
	Status            ScheduledCommitStatusStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ScheduledCommitStatusList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ScheduledCommitStatus `json:"items"`
}

// ---- WebRequestCommitStatus ----------------------------------------------------------------------------------

type ExpressionSpec struct {
	Expression string `json:"expression"`
}

type SecretRefHolder struct {
	SecretRef ObjectReferenceDefaulted `json:"secretRef"`
}

// ObjectReferenceDefaulted is a name reference whose name defaults to "".
type ObjectReferenceDefaulted struct {
	Name string `json:"name,omitempty"`
}

type OAuth2Auth struct {
	SecretRef ObjectReferenceDefaulted `json:"secretRef"`
	TokenURL  string                   `json:"tokenURL"`
	Scopes    []string                 `json:"scopes,omitempty"`
}

type ScmAuth struct{}

type HttpAuthentication struct {
	Basic  *SecretRefHolder `json:"basic,omitempty"`
	Bearer *SecretRefHolder `json:"bearer,omitempty"`
	OAuth2 *OAuth2Auth      `json:"oauth2,omitempty"`
	TLS    *SecretRefHolder `json:"tls,omitempty"`
	Scm    *ScmAuth         `json:"scm,omitempty"`
}

type HTTPRequestSpec struct {
	URLTemplate          string              `json:"urlTemplate"`
	Method               string              `json:"method,omitempty"`
	MethodTemplate       string              `json:"methodTemplate,omitempty"`
	HeaderTemplates      map[string]string   `json:"headerTemplates,omitempty"`
	BodyTemplate         string              `json:"bodyTemplate,omitempty"`
	Timeout              string              `json:"timeout,omitempty"`
	Authentication       *HttpAuthentication `json:"authentication,omitempty"`
	HTTPRequestVariables *ExpressionSpec     `json:"httpRequestVariables,omitempty"`
}

type WhenSpec struct {
	Expression string          `json:"expression"`
	Variables  *ExpressionSpec `json:"variables,omitempty"`
	Output     *ExpressionSpec `json:"output,omitempty"`
}

type SuccessSpec struct {
	When WhenSpec `json:"when"`
}

type PollingMode struct {
	Interval string `json:"interval,omitempty"`
}

type TriggerResponse struct {
	Output *ExpressionSpec `json:"output,omitempty"`
}

type TriggerMode struct {
	RequeueDuration string           `json:"requeueDuration,omitempty"`
	When            WhenSpec         `json:"when"`
	Response        *TriggerResponse `json:"response,omitempty"`
}

type ModeSpec struct {
	// environments (default) or promotionstrategy.
	Context string       `json:"context,omitempty"`
	Polling *PollingMode `json:"polling,omitempty"`
	Trigger *TriggerMode `json:"trigger,omitempty"`
}

type WebRequestCommitStatusSpec struct {
	PromotionStrategyRef ObjectReference `json:"promotionStrategyRef"`
	Key                  string          `json:"key"`
	DescriptionTemplate  string          `json:"descriptionTemplate,omitempty"`
	UrlTemplate          string          `json:"urlTemplate,omitempty"`
	// proposed (default) or active.
	ReportOn    string          `json:"reportOn,omitempty"`
	PublishTo   []string        `json:"publishTo,omitempty"`
	HTTPRequest HTTPRequestSpec `json:"httpRequest"`
	Success     SuccessSpec     `json:"success"`
	Mode        ModeSpec        `json:"mode"`
}

type WebRequestLastRequest struct {
	Method             string      `json:"method,omitempty"`
	Url                string      `json:"url,omitempty"`
	Time               metav1.Time `json:"time,omitempty"`
	ResponseStatusCode int         `json:"responseStatusCode,omitempty"`
}

type WebRequestEnvironmentStatus struct {
	Branch            string                `json:"branch"`
	ReportedSha       string                `json:"reportedSha,omitempty"`
	LastSuccessfulSha string                `json:"lastSuccessfulSha,omitempty"`
	Phase             string                `json:"phase"`
	LastRequest       WebRequestLastRequest `json:"lastRequest,omitempty"`
	TriggerOutput     *apiextensionsv1.JSON `json:"triggerOutput,omitempty"`
	ResponseOutput    *apiextensionsv1.JSON `json:"responseOutput,omitempty"`
	SuccessOutput     *apiextensionsv1.JSON `json:"successOutput,omitempty"`
}

type BranchPhase struct {
	Branch string `json:"branch"`
	Phase  string `json:"phase"`
}

type BranchLastSuccessfulSha struct {
	Branch            string `json:"branch"`
	LastSuccessfulSha string `json:"lastSuccessfulSha,omitempty"`
}

type PromotionStrategyContextStatus struct {
	PhasePerBranch     []BranchPhase             `json:"phasePerBranch,omitempty"`
	LastRequest        WebRequestLastRequest     `json:"lastRequest,omitempty"`
	TriggerOutput      *apiextensionsv1.JSON     `json:"triggerOutput,omitempty"`
	ResponseOutput     *apiextensionsv1.JSON     `json:"responseOutput,omitempty"`
	SuccessOutput      *apiextensionsv1.JSON     `json:"successOutput,omitempty"`
	LastSuccessfulShas []BranchLastSuccessfulSha `json:"lastSuccessfulShas,omitempty"`
}

type WebRequestCommitStatusStatus struct {
	Environments             []WebRequestEnvironmentStatus   `json:"environments,omitempty"`
	PromotionStrategyContext *PromotionStrategyContextStatus `json:"promotionStrategyContext,omitempty"`
	CommonStatus             `json:",inline"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type WebRequestCommitStatus struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              WebRequestCommitStatusSpec   `json:"spec,omitempty"`
	Status            WebRequestCommitStatusStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type WebRequestCommitStatusList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []WebRequestCommitStatus `json:"items"`
}

func (o *TimedCommitStatus) GetCommonStatus() *CommonStatus  { return &o.Status.CommonStatus }
func (o *ArgoCDCommitStatus) GetCommonStatus() *CommonStatus { return &o.Status.CommonStatus }
func (o *DependentsSuccessfulCommitStatus) GetCommonStatus() *CommonStatus {
	return &o.Status.CommonStatus
}
func (o *GitCommitStatus) GetCommonStatus() *CommonStatus        { return &o.Status.CommonStatus }
func (o *ScheduledCommitStatus) GetCommonStatus() *CommonStatus  { return &o.Status.CommonStatus }
func (o *WebRequestCommitStatus) GetCommonStatus() *CommonStatus { return &o.Status.CommonStatus }

func init() {
	SchemeBuilder.Register(&TimedCommitStatus{}, &TimedCommitStatusList{},
		&ArgoCDCommitStatus{}, &ArgoCDCommitStatusList{},
		&DependentsSuccessfulCommitStatus{}, &DependentsSuccessfulCommitStatusList{},
		&GitCommitStatus{}, &GitCommitStatusList{},
		&ScheduledCommitStatus{}, &ScheduledCommitStatusList{},
		&WebRequestCommitStatus{}, &WebRequestCommitStatusList{})
}
