// Package gitrepository is the GitRepository controller (git-repository.md GR-1 to GR-11).
package gitrepository

import (
	"context"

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

type reconciler struct{ rt *core.Runtime }

// Setup registers the controller.
func Setup(rt *core.Runtime) error {
	r := &reconciler{rt: rt}
	prToRepo := func(_ context.Context, o client.Object) []reconcile.Request {
		pr, ok := o.(*v1alpha1.PullRequest)
		if !ok || pr.Spec.RepositoryReference.Name == "" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: pr.Namespace, Name: pr.Spec.RepositoryReference.Name}}}
	}
	return ctrl.NewControllerManagedBy(rt.Mgr).
		Named("gitrepository").
		For(&v1alpha1.GitRepository{}, builder.WithPredicates(predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
					(e.ObjectNew.GetDeletionTimestamp() != nil && e.ObjectOld.GetDeletionTimestamp() == nil)
			},
			DeleteFunc: func(event.DeleteEvent) bool { return false },
		})).
		// GR-1: a referencing PullRequest disappeared.
		Watches(&v1alpha1.PullRequest{}, handler.EnqueueRequestsFromMapFunc(prToRepo), builder.WithPredicates(predicate.Funcs{
			CreateFunc:  func(event.CreateEvent) bool { return false },
			UpdateFunc:  func(event.UpdateEvent) bool { return false },
			DeleteFunc:  func(event.DeleteEvent) bool { return true },
			GenericFunc: func(event.GenericEvent) bool { return false },
		})).
		WatchesRawSource(rt.Trigger(core.KindGitRepository).Source()).
		WithOptions(rt.ControllerOptions("")).
		Complete(r)
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	g := &v1alpha1.GitRepository{}
	if err := r.rt.GetFresh(ctx, req.NamespacedName, g); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil // GR-2
		}
		return ctrl.Result{}, err
	}
	orig := g.DeepCopy()
	err := r.evaluate(ctx, g)
	return ctrl.Result{}, r.rt.WriteStatus(ctx, orig, g, err, nil)
}

func (r *reconciler) evaluate(ctx context.Context, g *v1alpha1.GitRepository) error {
	if err := r.rt.CheckInstanceID(ctx); err != nil { // GR-3
		return err
	}
	if g.DeletionTimestamp != nil && controllerutil.ContainsFinalizer(g, core.FinalizerGitRepository) { // GR-4
		prs := &v1alpha1.PullRequestList{}
		if err := r.rt.Client.List(ctx, prs, client.InNamespace(g.Namespace)); err != nil {
			return err
		}
		var deps []string
		for _, pr := range prs.Items {
			if pr.Spec.RepositoryReference.Name == g.Name {
				deps = append(deps, pr.Name)
			}
		}
		if len(deps) > 0 {
			err := core.DependentsError("GitRepository", g.Namespace, g.Name, deps)
			r.rt.Events.Event(g, corev1.EventTypeWarning, "DeletionBlocked", "", err.Error())
			return err
		}
		return r.rt.RemoveFinalizer(ctx, g, core.FinalizerGitRepository)
	}
	if g.DeletionTimestamp == nil && !controllerutil.ContainsFinalizer(g, core.FinalizerGitRepository) { // GR-5
		if err := r.rt.AddFinalizer(ctx, g, core.FinalizerGitRepository); err != nil {
			return err
		}
	}
	return nil // GR-6
}
