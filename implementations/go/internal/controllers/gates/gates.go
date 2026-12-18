// Package gates holds helpers shared by the gate controllers (commit-status.md Part 2, GATE-* rules), owned by
// module M4. Only M4 packages import it.
package gates

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
)

// Kind describes one gate kind (GATE-1, GATE-6).
type Kind struct {
	// Kind is the gate's Kind, e.g. "TimedCommitStatus".
	Kind string
	// Stem is the GATE-1 stem, e.g. "timed".
	Stem string
}

// ParentLabel is `promoter.argoproj.io/<stem>-commit-status` (GATE-1).
func (k Kind) ParentLabel() string { return core.LabelPrefix + k.Stem + "-commit-status" }

// FieldManager is the GATE-6 field manager.
func (k Kind) FieldManager() string { return core.FieldManager(k.Kind) }

// ChildName is the GATE-2 name of the child for (parent, branch).
func (k Kind) ChildName(parentName, branch string) string {
	return core.GateChildName(parentName, branch, k.Stem)
}

// The gate kinds.
var (
	Timed      = Kind{Kind: core.KindTimedCommitStatus, Stem: "timed"}
	ArgoCD     = Kind{Kind: core.KindArgoCDCommitStatus, Stem: "argo-cd"}
	Git        = Kind{Kind: core.KindGitCommitStatus, Stem: "git"}
	WebRequest = Kind{Kind: core.KindWebRequestCommitStatus, Stem: "web-request"}
	Scheduled  = Kind{Kind: core.KindScheduledCommitStatus, Stem: "scheduled"}
	Dependents = Kind{Kind: core.KindDependentsSuccessfulCommitStatus, Stem: "dependents-successful"}
)

// Child is the gate-specific content of one child CommitStatus (GATE-5).
type Child struct {
	Branch string
	// Key is the commit status key (label promoter.argoproj.io/commit-status).
	Key string
	// Name is spec.name (usually key + "/" + branch).
	Name        string
	GitRepo     string
	Sha         string
	Phase       string
	Description string
	URL         string
	// PublishTo: nil = absent (CRD default applies); empty non-nil = explicit [] (GATE-7).
	PublishTo []string
}

// Eval tracks the children of one gate evaluation (GATE-6, GATE-8, GATE-10, GATE-11).
type Eval struct {
	rt     *core.Runtime
	kind   Kind
	parent client.Object
	// Children are the CommitStatuses written or kept in this evaluation, as returned by the API server.
	Children []*v1alpha1.CommitStatus
	names    map[string]bool
}

// NewEval starts tracking the children of an evaluation of parent.
func NewEval(rt *core.Runtime, kind Kind, parent client.Object) *Eval {
	return &Eval{rt: rt, kind: kind, parent: parent, names: map[string]bool{}}
}

// Existing reads the current child for branch directly from the API server (nil when it does not exist or is
// hidden by the instance-ID rules: then it would be written as if new, C-26).
func (e *Eval) Existing(ctx context.Context, branch string) (*v1alpha1.CommitStatus, error) {
	cs := &v1alpha1.CommitStatus{}
	err := e.rt.API.Get(ctx, types.NamespacedName{Namespace: e.parent.GetNamespace(), Name: e.kind.ChildName(e.parent.GetName(), branch)}, cs)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !e.rt.Visible(cs) {
		return nil, nil
	}
	return cs, nil
}

// Keep records an existing child as a child of this evaluation (kept, not written).
func (e *Eval) Keep(cs *v1alpha1.CommitStatus) {
	if cs == nil || e.names[cs.Name] {
		return
	}
	e.names[cs.Name] = true
	e.Children = append(e.Children, cs)
}

// Write creates or updates the child for c.Branch (GATE-2 to GATE-7) and returns it as stored.
func (e *Eval) Write(ctx context.Context, c Child) (*v1alpha1.CommitStatus, error) {
	name := e.kind.ChildName(e.parent.GetName(), c.Branch)
	u := core.NewApplyObject(core.KindCommitStatus, e.parent.GetNamespace(), name)
	u.SetLabels(map[string]string{
		e.kind.ParentLabel():   core.SafeLabel(e.parent.GetName()),
		core.LabelEnvironment:  core.SafeLabel(c.Branch),
		core.LabelCommitStatus: c.Key,
	})
	_ = unstructured.SetNestedSlice(u.Object, []any{e.rt.OwnerReference(e.parent)}, "metadata", "ownerReferences")
	spec := map[string]any{
		"gitRepositoryRef": map[string]any{"name": c.GitRepo},
		"name":             c.Name,
		"sha":              c.Sha,
		"phase":            c.Phase,
		"description":      c.Description,
	}
	if c.URL != "" {
		spec["url"] = c.URL
	}
	if c.PublishTo != nil {
		// An explicit [] is kept by the API server on create; on update it is dropped (fixed below).
		l := make([]any, 0, len(c.PublishTo))
		for _, p := range c.PublishTo {
			l = append(l, p)
		}
		spec["publishTo"] = l
	}
	u.Object["spec"] = spec
	got, err := e.rt.Apply(ctx, u, e.kind.FieldManager())
	if err != nil {
		return nil, fmt.Errorf("failed to create or update CommitStatus %q: %w", name, err)
	}
	if c.PublishTo != nil && len(c.PublishTo) == 0 {
		// GATE-7: an explicit empty list must stay an explicit empty list.
		cur, found, _ := unstructured.NestedSlice(got.Object, "spec", "publishTo")
		if !found || len(cur) != 0 {
			patch := []byte(`{"spec":{"publishTo":[]}}`)
			if err := e.rt.Client.Patch(ctx, got, client.RawPatch(types.MergePatchType, patch), client.FieldOwner(e.kind.FieldManager())); err != nil {
				return nil, fmt.Errorf("failed to create or update CommitStatus %q: %w", name, err)
			}
		}
	}
	cs := &v1alpha1.CommitStatus{}
	if err := core.FromUnstructured(got, cs); err != nil {
		return nil, err
	}
	if !e.names[cs.Name] {
		e.names[cs.Name] = true
		e.Children = append(e.Children, cs)
	} else {
		for i := range e.Children {
			if e.Children[i].Name == cs.Name {
				e.Children[i] = cs
			}
		}
	}
	return cs, nil
}

// IsChild reports whether name was written or kept in this evaluation.
func (e *Eval) IsChild(name string) bool { return e.names[name] }

// DeleteOrphans implements GATE-10 (run it only after every child was written, GATE-11).
func (e *Eval) DeleteOrphans(ctx context.Context) error {
	list := &v1alpha1.CommitStatusList{}
	if err := e.rt.Client.List(ctx, list, client.InNamespace(e.parent.GetNamespace()),
		client.MatchingLabels{e.kind.ParentLabel(): core.SafeLabel(e.parent.GetName())}); err != nil {
		return fmt.Errorf("failed to list CommitStatuses: %w", err)
	}
	for i := range list.Items {
		cs := &list.Items[i]
		if e.names[cs.Name] || cs.Labels[e.kind.ParentLabel()] != core.SafeLabel(e.parent.GetName()) {
			continue
		}
		ref := metav1.GetControllerOf(cs)
		if ref == nil || ref.UID != e.parent.GetUID() {
			continue
		}
		if err := e.DeleteOne(ctx, cs); err != nil {
			return err
		}
	}
	return nil
}

// DeleteLegacy deletes every CommitStatus of the parent's namespace with label commit-status=key whose
// controller owner is the parent and which is not a child of this evaluation (ACS-30).
func (e *Eval) DeleteLegacyOwned(ctx context.Context, key string) error {
	list := &v1alpha1.CommitStatusList{}
	if err := e.rt.Client.List(ctx, list, client.InNamespace(e.parent.GetNamespace()),
		client.MatchingLabels{core.LabelCommitStatus: key}); err != nil {
		return fmt.Errorf("failed to list CommitStatuses: %w", err)
	}
	for i := range list.Items {
		cs := &list.Items[i]
		if e.names[cs.Name] {
			continue
		}
		ref := metav1.GetControllerOf(cs)
		if ref == nil || ref.UID != e.parent.GetUID() {
			continue
		}
		if err := e.DeleteOne(ctx, cs); err != nil {
			return err
		}
	}
	return nil
}

// DeleteOne deletes cs and emits the OrphanedCommitStatusDeleted Event (GATE-10). Already gone is no error and
// emits nothing.
func (e *Eval) DeleteOne(ctx context.Context, cs *v1alpha1.CommitStatus) error {
	err := e.rt.Client.Delete(ctx, cs, client.Preconditions{UID: &cs.UID})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to delete orphaned CommitStatus %q: %w", cs.Name, err)
	}
	e.rt.Events.Normal(e.parent, "OrphanedCommitStatusDeleted", "Deleted orphaned CommitStatus "+cs.Name)
	return nil
}

// Readiness applies child readiness (GATE-8, C-33) to the children of this evaluation.
func (e *Eval) Readiness() *core.Ready {
	objs := make([]core.Object, 0, len(e.Children))
	for _, c := range e.Children {
		objs = append(objs, c)
	}
	return core.ChildReadiness("CommitStatus", core.ReasonCommitStatusesNotRdy, objs...)
}

// PhaseChanged emits GATE-20's Event when newPhase differs from oldPhase ("" = none).
func PhaseChanged(rt *core.Runtime, parent client.Object, key, branch, oldPhase, newPhase string) {
	if oldPhase == newPhase {
		return
	}
	old := oldPhase
	if old == "" {
		old = "<none>"
	}
	t := corev1.EventTypeNormal
	if newPhase == v1alpha1.PhaseFailure {
		t = corev1.EventTypeWarning
	}
	rt.Events.Event(parent, t, "CommitStatusPhaseChanged",
		"", fmt.Sprintf("Commit status %q for environment branch %s changed from %s to %s", key, branch, old, newPhase))
}

// ---- PromotionStrategy helpers -------------------------------------------------------------------------------

// GetPromotionStrategy reads the referenced PromotionStrategy (cache, so hidden ones do not exist). A missing one
// gives `referenced PromotionStrategy "<name>" not found`.
func GetPromotionStrategy(ctx context.Context, rt *core.Runtime, namespace, name string) (*v1alpha1.PromotionStrategy, error) {
	ps := &v1alpha1.PromotionStrategy{}
	if err := rt.Client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, ps); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("referenced PromotionStrategy %q not found: %w", name, err)
		}
		return nil, fmt.Errorf("failed to get PromotionStrategy %q: %w", name, err)
	}
	return ps, nil
}

// StatusFor returns the PS status entry for branch, or nil.
func StatusFor(ps *v1alpha1.PromotionStrategy, branch string) *v1alpha1.EnvironmentStatus {
	for i := range ps.Status.Environments {
		if ps.Status.Environments[i].Branch == branch {
			return &ps.Status.Environments[i]
		}
	}
	return nil
}

// Applicable implements GATE-30: the environments of ps (in order) for which key is selected on side
// ("proposed" or "active"), globally or per environment.
func Applicable(ps *v1alpha1.PromotionStrategy, key, side string) []v1alpha1.Environment {
	has := func(sel []v1alpha1.CommitStatusSelector) bool {
		return slices.ContainsFunc(sel, func(s v1alpha1.CommitStatusSelector) bool { return s.Key == key })
	}
	global := ps.Spec.ProposedCommitStatuses
	if side == "active" {
		global = ps.Spec.ActiveCommitStatuses
	}
	g := has(global)
	var out []v1alpha1.Environment
	for _, env := range ps.Spec.Environments {
		own := env.ProposedCommitStatuses
		if side == "active" {
			own = env.ActiveCommitStatuses
		}
		if g || has(own) {
			out = append(out, env)
		}
	}
	return out
}

// ---- watches -------------------------------------------------------------------------------------------------

// Ref is a gate's namespace/name and its spec.promotionStrategyRef.name.
type Ref struct {
	Namespace, Name, PromotionStrategy string
}

// PSHandler maps a PromotionStrategy to the gates of one kind that reference it (GATE-40). list returns every
// gate of the kind in a namespace.
func PSHandler(list func(ctx context.Context, namespace string) ([]Ref, error)) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		refs, err := list(ctx, obj.GetNamespace())
		if err != nil {
			return nil
		}
		var out []reconcile.Request
		for _, r := range refs {
			if r.PromotionStrategy == obj.GetName() {
				out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: r.Namespace, Name: r.Name}})
			}
		}
		return out
	})
}

// PSPredicate passes PromotionStrategy creations and deletions, and updates for which changed(old, new) is true.
// A nil changed passes no update.
func PSPredicate(changed func(old, new *v1alpha1.PromotionStrategy) bool) predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if changed == nil {
				return false
			}
			o, ok1 := e.ObjectOld.(*v1alpha1.PromotionStrategy)
			n, ok2 := e.ObjectNew.(*v1alpha1.PromotionStrategy)
			if !ok1 || !ok2 {
				return true
			}
			return changed(o, n)
		},
	}
}

// PSCreateOnly passes only PromotionStrategy creations (ACS-42).
func PSCreateOnly() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// GenerationChanged reports whether metadata.generation changed.
func GenerationChanged(o, n *v1alpha1.PromotionStrategy) bool { return o.Generation != n.Generation }

// EnvFieldChanged reports whether, for some branch present in either status, pick(entry) differs (an added or
// removed branch counts as a change), or the number of status entries changed.
func EnvFieldChanged(o, n *v1alpha1.PromotionStrategy, pick func(e *v1alpha1.EnvironmentStatus) any) bool {
	if len(o.Status.Environments) != len(n.Status.Environments) {
		return true
	}
	om := map[string]*v1alpha1.EnvironmentStatus{}
	for i := range o.Status.Environments {
		om[o.Status.Environments[i].Branch] = &o.Status.Environments[i]
	}
	for i := range n.Status.Environments {
		ne := &n.Status.Environments[i]
		oe, ok := om[ne.Branch]
		if !ok {
			return true
		}
		if !reflect.DeepEqual(jsonOf(pick(oe)), jsonOf(pick(ne))) {
			return true
		}
	}
	return false
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// ChildReadyPredicate passes CommitStatus changes of the Ready condition (so a gate's child readiness follows
// its children promptly) and deletions.
func ChildReadyPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ok1 := e.ObjectOld.(*v1alpha1.CommitStatus)
			n, ok2 := e.ObjectNew.(*v1alpha1.CommitStatus)
			if !ok1 || !ok2 {
				return false
			}
			oc := meta.FindStatusCondition(o.Status.Conditions, core.ConditionReady)
			nc := meta.FindStatusCondition(n.Status.Conditions, core.ConditionReady)
			if (oc == nil) != (nc == nil) {
				return true
			}
			if oc == nil {
				return false
			}
			return oc.Status != nc.Status || oc.Reason != nc.Reason || oc.Message != nc.Message ||
				oc.ObservedGeneration != nc.ObservedGeneration
		},
	}
}

// RequeueOr returns the live requeue duration of section, or def when it cannot be read or is not positive.
func RequeueOr(ctx context.Context, rt *core.Runtime, section string, def time.Duration) time.Duration {
	d, err := rt.RequeueDuration(ctx, section)
	if err != nil || d <= 0 {
		return def
	}
	return d
}

// CopyPublishTo returns a copy keeping the nil / empty distinction (GATE-7).
func CopyPublishTo(p []string) []string {
	if p == nil {
		return nil
	}
	return append([]string{}, p...)
}

// GetFresh reads the gate object directly from the API server (not the cache), so that the previous status used
// for phase-change and Ready transition Events is the stored one. found is false when the object does not exist
// or is hidden by the instance-ID / scope rules.
func GetFresh(ctx context.Context, rt *core.Runtime, key types.NamespacedName, obj client.Object) (bool, error) {
	if err := rt.API.Get(ctx, key, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return rt.Visible(obj), nil
}

// ChildHandler maps a CommitStatus to its controller owner of the given kind, but only while that owner's Ready
// condition is waiting for its children (reason CommitStatusesNotReady): a gate then follows its children's
// readiness promptly, without extra evaluations once it is Ready.
func ChildHandler(rt *core.Runtime, kind string, newObj func() core.Object) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		ref := metav1.GetControllerOf(obj)
		if ref == nil || ref.Kind != kind || !strings.HasPrefix(ref.APIVersion, "promoter.argoproj.io/") {
			return nil
		}
		key := types.NamespacedName{Namespace: obj.GetNamespace(), Name: ref.Name}
		p := newObj()
		if found, err := GetFresh(ctx, rt, key, p); err != nil || !found {
			return nil
		}
		if p.GetUID() != ref.UID {
			return nil
		}
		c := meta.FindStatusCondition(p.GetCommonStatus().Conditions, core.ConditionReady)
		if c != nil && c.Reason != core.ReasonCommitStatusesNotRdy {
			return nil
		}
		return []reconcile.Request{{NamespacedName: key}}
	})
}
