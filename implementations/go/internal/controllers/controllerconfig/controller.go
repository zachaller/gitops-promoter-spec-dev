// Package controllerconfig is the ControllerConfiguration controller (controller-configuration.md CC-1 to CC-5).
package controllerconfig

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
)

type reconciler struct{ rt *core.Runtime }

// Setup registers the controller.
func Setup(rt *core.Runtime) error {
	r := &reconciler{rt: rt}
	return ctrl.NewControllerManagedBy(rt.Mgr).
		Named("controllerconfiguration").
		For(&v1alpha1.ControllerConfiguration{}, builder.WithPredicates(predicate.Funcs{
			CreateFunc: func(e event.CreateEvent) bool { return isOurs(rt, e.Object.GetNamespace(), e.Object.GetName()) },
			UpdateFunc: func(e event.UpdateEvent) bool {
				return isOurs(rt, e.ObjectNew.GetNamespace(), e.ObjectNew.GetName()) &&
					e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration()
			},
			DeleteFunc:  func(e event.DeleteEvent) bool { return false },
			GenericFunc: func(e event.GenericEvent) bool { return false },
		})).
		WithOptions(rt.ControllerOptions("")).
		Complete(r)
}

func isOurs(rt *core.Runtime, ns, name string) bool {
	return ns == rt.Namespace && name == v1alpha1.ControllerConfigurationName
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if !isOurs(r.rt, req.Namespace, req.Name) {
		return ctrl.Result{}, nil
	}
	cc := &v1alpha1.ControllerConfiguration{}
	if err := r.rt.API.Get(ctx, req.NamespacedName, cc); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil // CC-2
		}
		return ctrl.Result{}, err
	}
	orig := cc.DeepCopy()
	err := r.rt.WriteStatus(ctx, orig, cc, nil, nil) // CC-4 (instanceID = start-up value)
	if cc.Spec.InstanceID != r.rt.InstanceID {       // CC-5, C-28
		msg := fmt.Sprintf("ControllerConfiguration spec.instanceID changed from %q to %q: stopping", r.rt.InstanceID, cc.Spec.InstanceID)
		logf.FromContext(ctx).Info(msg)
		r.rt.Shutdown(msg)
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, err
}
