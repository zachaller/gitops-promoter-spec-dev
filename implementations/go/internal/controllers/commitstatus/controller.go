// Package commitstatus is the CommitStatus controller (commit-status.md Part 1, CS-*), owned by module M3.
package commitstatus

import (
	"context"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/resolve"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/scm"
)

// newProvider is replaceable in tests.
var newProvider = scm.NewProvider

// Setup registers the CommitStatus controller with rt.Mgr.
func Setup(rt *core.Runtime) error {
	r := &reconciler{rt: rt}
	return ctrl.NewControllerManagedBy(rt.Mgr).
		Named("commitstatus").
		// CS-20/CS-22: creation (also every existing object at start-up) and generation changes only.
		For(&v1alpha1.CommitStatus{}, builder.WithPredicates(predicate.Funcs{
			CreateFunc:  func(event.CreateEvent) bool { return true },
			DeleteFunc:  func(event.DeleteEvent) bool { return false },
			GenericFunc: func(event.GenericEvent) bool { return false },
			UpdateFunc: func(e event.UpdateEvent) bool {
				return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration()
			},
		})).
		WatchesRawSource(rt.Trigger(core.KindCommitStatus).Source()).
		WithOptions(rt.ControllerOptions(core.SectionCommitStatus)).
		Complete(r)
}

type reconciler struct {
	rt *core.Runtime
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	orig := &v1alpha1.CommitStatus{}
	if err := r.rt.GetFresh(ctx, req.NamespacedName, orig); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil // CS-1
		}
		return ctrl.Result{}, err
	}
	obj := orig.DeepCopy()
	err := r.evaluate(ctx, orig, obj)
	if werr := r.rt.WriteStatus(ctx, orig, obj, err, nil); werr != nil {
		return ctrl.Result{}, werr // CS-21: failed evaluations are retried (C-35)
	}
	return ctrl.Result{}, nil // CS-21: no timer after success
}

// alreadyPublished is CS-2, judged on the object as read.
func alreadyPublished(s *v1alpha1.CommitStatus) bool {
	if s.Status.ObservedGeneration != s.Generation || s.Status.Sha != s.Spec.Sha || s.Status.Phase != s.Spec.Phase {
		return false
	}
	c := meta.FindStatusCondition(s.Status.Conditions, core.ConditionReady)
	return c != nil && c.Status == metav1.ConditionTrue
}

// publishesToSCM: an absent publishTo means the CRD default ["scm"]; an explicit [] means Kubernetes only.
func publishesToSCM(s *v1alpha1.CommitStatus) bool {
	if s.Spec.PublishTo == nil {
		return true
	}
	return slices.Contains(s.Spec.PublishTo, "scm")
}

// evaluate is CS-2 to CS-10. On failure obj.Status keeps the stored sha/phase/id (CS-10).
func (r *reconciler) evaluate(ctx context.Context, orig, obj *v1alpha1.CommitStatus) error {
	published := alreadyPublished(orig) // CS-2
	if err := r.rt.CheckInstanceID(ctx); err != nil {
		return err // CS-3
	}
	if orig.Spec.Sha == "" || orig.Spec.Phase == "" {
		return nil // CS-4
	}
	if published {
		return nil // CS-5
	}
	if !publishesToSCM(orig) {
		// CS-6
		obj.Status.Sha = orig.Spec.Sha
		obj.Status.Phase = orig.Spec.Phase
		obj.Status.ID = ""
	} else {
		// CS-7
		res, err := resolve.Resolve(ctx, r.rt, orig.Namespace, orig.Spec.RepositoryReference.Name)
		if err != nil {
			return fmt.Errorf("failed to get CommitStatus provider: %w", err)
		}
		prov, err := newProvider(ctx, r.rt, res)
		if err != nil {
			return fmt.Errorf("failed to get CommitStatus provider: %w", err)
		}
		out, err := prov.SetCommitStatus(ctx, scm.CommitStatusInput{
			SHA:         orig.Spec.Sha,
			Name:        orig.Spec.Name,
			Description: orig.Spec.Description,
			Phase:       orig.Spec.Phase,
			URL:         orig.Spec.Url,
			PrevID:      orig.Status.ID,
			PrevSHA:     orig.Status.Sha,
			PrevPhase:   orig.Status.Phase,
		})
		if err != nil {
			return fmt.Errorf("failed to set CommitStatus state for %s: %w", core.Quote(orig.Name), err)
		}
		obj.Status.Sha = orig.Spec.Sha
		if out.SHA != "" {
			obj.Status.Sha = out.SHA
		}
		obj.Status.Phase = orig.Spec.Phase
		if out.Phase != "" {
			obj.Status.Phase = out.Phase
		}
		if out.ID != "" {
			obj.Status.ID = out.ID
		}
	}
	// CS-8
	r.rt.Events.Normal(orig, "CommitStatusSet",
		fmt.Sprintf("Commit status %s set to %s for hash %s", orig.Name, orig.Spec.Phase, orig.Spec.Sha))
	return nil
}
