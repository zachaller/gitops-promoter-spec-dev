package promotionstrategy

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
)

const (
	defaultGateGroup = "promoter.argoproj.io"
	defaultGateKind  = "DependentsSuccessfulCommitStatus"
)

var fallbackVersions = []string{"v1", "v1beta2", "v1beta1", "v1alpha2", "v1alpha1"}

// resolveOrderingGate implements PS-40 (errors are wrapped by PS-3 in the caller).
func (r *reconciler) resolveOrderingGate(ctx context.Context, ps *v1alpha1.PromotionStrategy) (string, error) {
	ref := ps.Spec.OrderCommitStatusRef
	group, kind := ref.Group, ref.Kind
	if group == "" {
		group = defaultGateGroup
	}
	if kind == "" {
		kind = defaultGateKind
	}
	if ref.Name == "" {
		return "", fmt.Errorf("PromotionStrategy %s orderCommitStatusRef.name is required", core.Quote(ps.Name))
	}
	notFound := fmt.Errorf("PromotionStrategy %s references %s/%s %s via orderCommitStatusRef, but it was not found",
		core.Quote(ps.Name), group, kind, core.Quote(ref.Name))

	var key, psRef string
	if group == defaultGateGroup && kind == defaultGateKind {
		g := &v1alpha1.DependentsSuccessfulCommitStatus{}
		if err := r.rt.Client.Get(ctx, types.NamespacedName{Namespace: ps.Namespace, Name: ref.Name}, g); err != nil {
			if apierrors.IsNotFound(err) {
				return "", notFound
			}
			return "", err
		}
		key, psRef = g.Spec.Key, g.Spec.PromotionStrategyRef.Name
	} else {
		u, err := r.getGenericGate(ctx, ps.Namespace, group, kind, ref.Name)
		if err != nil {
			if errors.Is(err, errGateNotFound) {
				return "", notFound
			}
			return "", err
		}
		key, _, _ = unstructured.NestedString(u.Object, "spec", "key")
		psRef, _, _ = unstructured.NestedString(u.Object, "spec", "promotionStrategyRef", "name")
	}
	if key == "" {
		return "", fmt.Errorf("PromotionStrategy %s orderCommitStatusRef.name %s points to %s/%s with an empty spec.key",
			core.Quote(ps.Name), core.Quote(ref.Name), group, kind)
	}
	if psRef != ps.Name {
		return "", fmt.Errorf("PromotionStrategy %s orderCommitStatusRef.name %s points to %s/%s whose promotionStrategyRef.name is %s",
			core.Quote(ps.Name), core.Quote(ref.Name), group, kind, core.Quote(psRef))
	}
	return key, nil
}

var errGateNotFound = errors.New("gate not found")

func (r *reconciler) getGenericGate(ctx context.Context, ns, group, kind, name string) (*unstructured.Unstructured, error) {
	gk := schema.GroupKind{Group: group, Kind: kind}
	var versions []string
	if mappings, err := r.rt.Mgr.GetRESTMapper().RESTMappings(gk); err == nil {
		for _, m := range mappings {
			versions = append(versions, m.GroupVersionKind.Version)
		}
	}
	if len(versions) == 0 {
		versions = fallbackVersions
	}
	served := false
	var lastErr error
	for _, v := range versions {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(schema.GroupVersionKind{Group: group, Version: v, Kind: kind})
		err := r.rt.API.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, u)
		switch {
		case err == nil:
			if !r.rt.Visible(u) {
				served = true
				continue
			}
			return u, nil
		case meta.IsNoMatchError(err) || isNotServed(err):
			lastErr = err
			continue
		case apierrors.IsNotFound(err):
			served = true
			continue
		default:
			return nil, err
		}
	}
	if !served {
		if lastErr == nil {
			lastErr = fmt.Errorf("no matches for kind %q in group %q", kind, group)
		}
		return nil, fmt.Errorf("no API resource found for ordering gate %s.%s: %w", kind, group, lastErr)
	}
	return nil, errGateNotFound
}

// isNotServed reports a 404 for the resource itself (not for the object).
func isNotServed(err error) bool {
	var st apierrors.APIStatus
	if errors.As(err, &st) {
		d := st.Status().Details
		return apierrors.IsNotFound(err) && (d == nil || d.Name == "")
	}
	return false
}
