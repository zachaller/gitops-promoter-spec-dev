// Package scmprovider holds the ScmProvider and ClusterScmProvider controllers (scm-provider.md SP-1 to SP-21).
package scmprovider

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
)

// kindInfo captures the differences between the two kinds (table at the top of scm-provider.md).
type kindInfo struct {
	kind            string
	providerFinal   string
	secretFinal     string
	cluster         bool
	newObj          func() providerObj
	listSiblingRefs func(ctx context.Context, rt *core.Runtime, ns string) (map[string][]string, error) // provider name -> secretRef names
}

// providerObj is *v1alpha1.ScmProvider or *v1alpha1.ClusterScmProvider (the real pointer types, so the client
// and scheme recognise them).
type providerObj = core.Object

func specOf(p providerObj) *v1alpha1.ScmProviderSpec {
	switch o := p.(type) {
	case *v1alpha1.ScmProvider:
		return &o.Spec
	case *v1alpha1.ClusterScmProvider:
		return &o.Spec
	}
	return &v1alpha1.ScmProviderSpec{}
}

func secretName(s *v1alpha1.ScmProviderSpec) string {
	if s.SecretRef == nil {
		return ""
	}
	return s.SecretRef.Name
}

var nsInfo = kindInfo{
	kind:          v1alpha1.ScmProviderKind,
	providerFinal: core.FinalizerScmProvider,
	secretFinal:   core.FinalizerScmProviderSecret,
	newObj:        func() providerObj { return &v1alpha1.ScmProvider{} },
	listSiblingRefs: func(ctx context.Context, rt *core.Runtime, ns string) (map[string][]string, error) {
		l := &v1alpha1.ScmProviderList{}
		if err := rt.Client.List(ctx, l, client.InNamespace(ns)); err != nil {
			return nil, err
		}
		out := map[string][]string{}
		for i := range l.Items {
			out[l.Items[i].Name] = append(out[l.Items[i].Name], secretName(&l.Items[i].Spec))
		}
		return out, nil
	},
}

var clInfo = kindInfo{
	kind:          v1alpha1.ClusterScmProviderKind,
	providerFinal: core.FinalizerClusterScmProvider,
	secretFinal:   core.FinalizerClusterScmProviderSecret,
	cluster:       true,
	newObj:        func() providerObj { return &v1alpha1.ClusterScmProvider{} },
	listSiblingRefs: func(ctx context.Context, rt *core.Runtime, _ string) (map[string][]string, error) {
		l := &v1alpha1.ClusterScmProviderList{}
		if err := rt.Client.List(ctx, l); err != nil {
			return nil, err
		}
		out := map[string][]string{}
		for i := range l.Items {
			out[l.Items[i].Name] = append(out[l.Items[i].Name], secretName(&l.Items[i].Spec))
		}
		return out, nil
	},
}

type reconciler struct {
	rt   *core.Runtime
	info kindInfo
}

// Setup registers the ScmProvider controller, and the ClusterScmProvider controller unless
// spec.clusterScmProvider.mode was Disabled at start-up (SP-1).
func Setup(rt *core.Runtime) error {
	if err := setupKind(rt, nsInfo, &v1alpha1.ScmProvider{}, "scmprovider"); err != nil {
		return err
	}
	if rt.Startup.Spec.ClusterScmProvider.Mode == "Disabled" {
		return nil
	}
	return setupKind(rt, clInfo, &v1alpha1.ClusterScmProvider{}, "clusterscmprovider")
}

func setupKind(rt *core.Runtime, info kindInfo, forObj client.Object, name string) error {
	r := &reconciler{rt: rt, info: info}
	repoToProvider := func(_ context.Context, o client.Object) []reconcile.Request {
		g, ok := o.(*v1alpha1.GitRepository)
		if !ok {
			return nil
		}
		kind := g.Spec.ScmProviderRef.Kind
		if kind == "" {
			kind = v1alpha1.ScmProviderKind
		}
		if kind != info.kind || g.Spec.ScmProviderRef.Name == "" {
			return nil
		}
		key := types.NamespacedName{Name: g.Spec.ScmProviderRef.Name}
		if !info.cluster {
			key.Namespace = g.Namespace
		}
		return []reconcile.Request{{NamespacedName: key}}
	}
	return ctrl.NewControllerManagedBy(rt.Mgr).
		Named(name).
		For(forObj, builder.WithPredicates(predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
					(e.ObjectNew.GetDeletionTimestamp() != nil && e.ObjectOld.GetDeletionTimestamp() == nil)
			},
			DeleteFunc: func(event.DeleteEvent) bool { return false },
		})).
		// SP-2: a dependent GitRepository disappeared.
		Watches(&v1alpha1.GitRepository{}, handler.EnqueueRequestsFromMapFunc(repoToProvider), builder.WithPredicates(predicate.Funcs{
			CreateFunc:  func(event.CreateEvent) bool { return false },
			UpdateFunc:  func(event.UpdateEvent) bool { return false },
			DeleteFunc:  func(event.DeleteEvent) bool { return true },
			GenericFunc: func(event.GenericEvent) bool { return false },
		})).
		WatchesRawSource(rt.Trigger(info.kind).Source()).
		WithOptions(rt.ControllerOptions("")).
		Complete(r)
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	p := r.info.newObj()
	if err := r.rt.GetFresh(ctx, req.NamespacedName, p); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil // SP-3
		}
		return ctrl.Result{}, err
	}
	orig := p.DeepCopyObject().(core.Object)
	err := r.evaluate(ctx, p)
	return ctrl.Result{}, r.rt.WriteStatus(ctx, orig, p, err, nil)
}

// secretNamespace is S in scm-provider.md.
func (r *reconciler) secretNamespace(p providerObj) string {
	if r.info.cluster {
		return r.rt.Namespace
	}
	return p.GetNamespace()
}

func (r *reconciler) dependents(ctx context.Context, p providerObj) ([]string, error) {
	l := &v1alpha1.GitRepositoryList{}
	var opts []client.ListOption
	if !r.info.cluster {
		opts = append(opts, client.InNamespace(p.GetNamespace()))
	}
	if err := r.rt.Client.List(ctx, l, opts...); err != nil {
		return nil, err
	}
	var deps []string
	for _, g := range l.Items {
		kind := g.Spec.ScmProviderRef.Kind
		if kind == "" {
			kind = v1alpha1.ScmProviderKind
		}
		if kind != r.info.kind || g.Spec.ScmProviderRef.Name != p.GetName() {
			continue
		}
		if r.info.cluster {
			deps = append(deps, g.Namespace+"/"+g.Name)
		} else {
			deps = append(deps, g.Name)
		}
	}
	return deps, nil
}

func (r *reconciler) evaluate(ctx context.Context, p providerObj) error {
	if err := r.rt.CheckInstanceID(ctx); err != nil { // SP-4
		return err
	}
	S := r.secretNamespace(p)
	if p.GetDeletionTimestamp() != nil && controllerutil.ContainsFinalizer(p, r.info.providerFinal) { // SP-5
		deps, err := r.dependents(ctx, p)
		if err != nil {
			return err
		}
		if len(deps) > 0 {
			derr := core.DependentsError(r.info.kind, p.GetNamespace(), p.GetName(), deps)
			r.rt.Events.Event(p, corev1.EventTypeWarning, "DeletionBlocked", "", derr.Error())
			return derr
		}
		if name := secretName(specOf(p)); name != "" {
			if err := r.releaseOnDelete(ctx, p, S, name); err != nil {
				return err
			}
		}
		return r.rt.RemoveFinalizer(ctx, p, r.info.providerFinal)
	}
	if p.GetDeletionTimestamp() == nil && !controllerutil.ContainsFinalizer(p, r.info.providerFinal) { // SP-6
		if err := r.rt.AddFinalizer(ctx, p, r.info.providerFinal); err != nil {
			return err
		}
	}
	if name := secretName(specOf(p)); name != "" { // SP-7
		if err := r.ensureSecretFinalizer(ctx, S, name); err != nil {
			return fmt.Errorf("failed to ensure Secret finalizer: %w", err)
		}
	}
	return r.releaseStale(ctx, S) // SP-8
}

func (r *reconciler) releaseOnDelete(ctx context.Context, p providerObj, S, name string) error {
	s, err := r.rt.GetSecret(ctx, S, name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if !controllerutil.ContainsFinalizer(s, r.info.secretFinal) {
		return nil
	}
	sib, err := r.info.listSiblingRefs(ctx, r.rt, p.GetNamespace())
	if err != nil {
		return err
	}
	for pname, refs := range sib {
		if pname == p.GetName() {
			continue
		}
		for _, ref := range refs {
			if ref == name {
				return nil
			}
		}
	}
	return r.rt.PatchFinalizersOnce(ctx, s, r.info.secretFinal, false)
}

func (r *reconciler) ensureSecretFinalizer(ctx context.Context, S, name string) error {
	s, err := r.rt.GetSecret(ctx, S, name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if s.DeletionTimestamp != nil || controllerutil.ContainsFinalizer(s, r.info.secretFinal) {
		return nil
	}
	return r.rt.PatchFinalizersOnce(ctx, s, r.info.secretFinal, true)
}

func (r *reconciler) releaseStale(ctx context.Context, S string) error {
	sib, err := r.info.listSiblingRefs(ctx, r.rt, S)
	if err != nil {
		return err
	}
	used := map[string]bool{}
	for _, refs := range sib {
		for _, ref := range refs {
			if ref != "" {
				used[ref] = true
			}
		}
	}
	secrets := &corev1.SecretList{}
	if err := r.rt.API.List(ctx, secrets, client.InNamespace(S)); err != nil {
		return fmt.Errorf("failed to remove stale Secret finalizers: %w", err)
	}
	var errs []error
	for i := range secrets.Items {
		s := &secrets.Items[i]
		if !r.rt.Visible(s) || !controllerutil.ContainsFinalizer(s, r.info.secretFinal) || used[s.Name] {
			continue
		}
		if err := r.rt.PatchFinalizersOnce(ctx, s, r.info.secretFinal, false); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("failed to remove stale Secret finalizers: %w", errors.Join(errs...))
	}
	return nil
}
