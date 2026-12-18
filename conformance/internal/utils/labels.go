package utils

import (
	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/settings"
)

// StampInstanceIDLabel sets promoter.argoproj.io/instance-id when settings.ControllerInstanceID() is non-nil.
// Returns labels (never nil).
func StampInstanceIDLabel(labels map[string]string) map[string]string {
	if labels == nil {
		labels = make(map[string]string)
	}
	instanceID := settings.ControllerInstanceID()
	if instanceID == nil {
		return labels
	}
	labels[promoterv1alpha1.InstanceIDLabel] = *instanceID
	return labels
}
