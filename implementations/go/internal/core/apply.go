package core

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Apply server-side-applies u with forced ownership and the given field manager (C-56). u must have apiVersion,
// kind, metadata.name and (for namespaced kinds) metadata.namespace, and only the fields this program owns.
// Apply sets the instance-id label of rule C-24 itself (any value in u is replaced), and, when there is no
// instance ID, removes a leftover instance-id label owned by someone else with a follow-up merge patch (C-26
// adoption). It returns the object as stored by the API server.
func (rt *Runtime) Apply(ctx context.Context, u *unstructured.Unstructured, fieldManager string) (*unstructured.Unstructured, error) {
	u = u.DeepCopy()
	u.SetLabels(rt.WithInstanceLabel(u.GetLabels()))
	if len(u.GetLabels()) == 0 {
		unstructured.RemoveNestedField(u.Object, "metadata", "labels")
	}
	unstructured.RemoveNestedField(u.Object, "metadata", "resourceVersion")
	unstructured.RemoveNestedField(u.Object, "metadata", "managedFields")
	unstructured.RemoveNestedField(u.Object, "metadata", "creationTimestamp")
	unstructured.RemoveNestedField(u.Object, "status")
	if err := rt.Client.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(fieldManager), client.ForceOwnership); err != nil {
		return nil, err
	}
	if rt.InstanceID == "" {
		if _, ok := u.GetLabels()[LabelInstanceID]; ok {
			patch := []byte(`{"metadata":{"labels":{"` + LabelInstanceID + `":null}}}`)
			if err := rt.Client.Patch(ctx, u, client.RawPatch(types.MergePatchType, patch)); err != nil {
				return nil, err
			}
		}
	}
	return u, nil
}

// ApplyInto is Apply followed by a conversion of the stored object into out (a typed object).
func (rt *Runtime) ApplyInto(ctx context.Context, u *unstructured.Unstructured, fieldManager string, out runtime.Object) error {
	got, err := rt.Apply(ctx, u, fieldManager)
	if err != nil {
		return err
	}
	return FromUnstructured(got, out)
}

// ToUnstructured converts a typed object to unstructured (via JSON; nulls are kept as the JSON encoder writes them).
func ToUnstructured(obj runtime.Object) (*unstructured.Unstructured, error) {
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	u := &unstructured.Unstructured{}
	if err := json.Unmarshal(raw, &u.Object); err != nil {
		return nil, err
	}
	return u, nil
}

// FromUnstructured converts unstructured into a typed object (via JSON).
func FromUnstructured(u *unstructured.Unstructured, out runtime.Object) error {
	raw, err := json.Marshal(u.Object)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

// NewApplyObject returns an unstructured object with apiVersion promoter.argoproj.io/v1alpha1, the kind, name and
// namespace set: a starting point for Apply.
func NewApplyObject(kind, namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetAPIVersion("promoter.argoproj.io/v1alpha1")
	u.SetKind(kind)
	u.SetName(name)
	if namespace != "" {
		u.SetNamespace(namespace)
	}
	return u
}

// OwnerReference returns the single controller owner reference that gate children, CTPs, PullRequests, CTPHs and
// RACs carry (`controller: true`, `blockOwnerDeletion: true`), as an unstructured list entry.
func (rt *Runtime) OwnerReference(owner client.Object) map[string]any {
	gvk := rt.GVK(owner)
	return map[string]any{
		"apiVersion":         gvk.GroupVersion().String(),
		"kind":               gvk.Kind,
		"name":               owner.GetName(),
		"uid":                string(owner.GetUID()),
		"controller":         true,
		"blockOwnerDeletion": true,
	}
}

// ---- finalizers ----------------------------------------------------------------------------------------------

// AddFinalizer adds f to obj's metadata.finalizers (a metadata update with optimistic locking; on a conflict it
// re-reads the object from the API server and tries again, up to 5 times). obj is updated in place. No-op if
// present.
func (rt *Runtime) AddFinalizer(ctx context.Context, obj client.Object, f string) error {
	return rt.editFinalizers(ctx, obj, true, func(fs []string) ([]string, bool) {
		if slices.Contains(fs, f) {
			return fs, false
		}
		return append(fs, f), true
	})
}

// RemoveFinalizer removes f from obj (same mechanics as AddFinalizer). A missing object is not an error.
func (rt *Runtime) RemoveFinalizer(ctx context.Context, obj client.Object, f string) error {
	err := rt.editFinalizers(ctx, obj, true, func(fs []string) ([]string, bool) {
		if !slices.Contains(fs, f) {
			return fs, false
		}
		return slices.DeleteFunc(slices.Clone(fs), func(s string) bool { return s == f }), true
	})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// PatchFinalizersOnce adds (add=true) or removes f with one optimistic-locked merge patch that touches only
// metadata.finalizers and fails if obj changed since it was read (SP-10: used for Secrets; not retried).
func (rt *Runtime) PatchFinalizersOnce(ctx context.Context, obj client.Object, f string, add bool) error {
	return rt.editFinalizers(ctx, obj, false, func(fs []string) ([]string, bool) {
		has := slices.Contains(fs, f)
		if add && !has {
			return append(slices.Clone(fs), f), true
		}
		if !add && has {
			return slices.DeleteFunc(slices.Clone(fs), func(s string) bool { return s == f }), true
		}
		return fs, false
	})
}

func (rt *Runtime) editFinalizers(ctx context.Context, obj client.Object, retry bool, edit func([]string) ([]string, bool)) error {
	for attempt := 0; ; attempt++ {
		fs, changed := edit(obj.GetFinalizers())
		if !changed {
			return nil
		}
		var fval any = fs
		if len(fs) == 0 {
			fval = nil
		}
		body, _ := json.Marshal(map[string]any{"metadata": map[string]any{
			"finalizers":      fval,
			"resourceVersion": obj.GetResourceVersion(),
		}})
		err := rt.Client.Patch(ctx, obj, client.RawPatch(types.MergePatchType, body))
		if err == nil {
			return nil
		}
		if !retry || !apierrors.IsConflict(err) || attempt >= 4 {
			return err
		}
		fresh := obj.DeepCopyObject().(client.Object)
		if gerr := rt.API.Get(ctx, client.ObjectKeyFromObject(obj), fresh); gerr != nil {
			return gerr
		}
		raw, _ := json.Marshal(fresh)
		_ = json.Unmarshal(raw, obj)
		obj.SetResourceVersion(fresh.GetResourceVersion())
		obj.SetFinalizers(fresh.GetFinalizers())
	}
}

// ---- deletion with dependents (C-55) -------------------------------------------------------------------------

// DependentsError builds rule C-55's error. kind is e.g. "GitRepository"; namespace is "" for cluster-scoped
// objects; dependents are names as the feature spec writes them (they are sorted here, byte order).
func DependentsError(kind, namespace, name string, dependents []string) error {
	ds := slices.Clone(dependents)
	slices.Sort(ds)
	prefix := kind + " " + name
	if namespace != "" {
		prefix = kind + " " + namespace + "/" + name
	}
	if len(ds) == 1 {
		return fmt.Errorf("%s still has dependent resource: %s", prefix, ds[0])
	}
	return fmt.Errorf("%s still has dependent resource %s and %d more", prefix, ds[0], len(ds)-1)
}
