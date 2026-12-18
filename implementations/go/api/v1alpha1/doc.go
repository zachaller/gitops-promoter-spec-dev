// Package v1alpha1 holds the Go types of every promoter.argoproj.io/v1alpha1 resource.
//
// Go field names are part of the contract: templates (commit-status.md TPL-7) and expressions (EXPR-20, CTP-L1,
// GCS-11) reach fields by these names. The rule is "JSON name with the first letter upper-cased", with the
// exceptions of TPL-7 (RepositoryReference, ID, PRCreationTime, PRMergeTime, ArgoCDCommitStatus, GitHub, GitLab,
// HTTPRequest, HTTPRequestVariables, OAuth2, ProjectID, SCMSyncedSpecDigest, TLS, URL in ArgoCD/DSCS spec,
// URLTemplate in spec.httpRequest). Pointer-vs-value choices follow TPL-7 ("the nil ones are ...").
//
// All string-typed enums are plain `string` (not named types) so that expressions compare them with string
// literals without surprises. Durations are plain strings: parse them with core.ParseDuration.
//
// +kubebuilder:object:generate=true
// +groupName=promoter.argoproj.io
package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

const (
	Group   = "promoter.argoproj.io"
	Version = "v1alpha1"
)

var (
	GroupVersion  = schema.GroupVersion{Group: Group, Version: Version}
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}
	AddToScheme   = SchemeBuilder.AddToScheme
)
