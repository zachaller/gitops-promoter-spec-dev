// Package timed is the TimedCommitStatus controller (timed-commit-status.md), owned by module M4.
package timed

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/gates"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
)

// Setup registers the TimedCommitStatus controller with rt.Mgr.
func Setup(rt *core.Runtime) error {
	r := &reconciler{rt: rt}
	return ctrl.NewControllerManagedBy(rt.Mgr).
		Named("timedcommitstatus").
		For(&v1alpha1.TimedCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&v1alpha1.PromotionStrategy{}, gates.PSHandler(r.refs), builder.WithPredicates(gates.PSPredicate(
			func(o, n *v1alpha1.PromotionStrategy) bool {
				return gates.GenerationChanged(o, n) || gates.EnvFieldChanged(o, n, func(e *v1alpha1.EnvironmentStatus) any {
					return e.Active.Hydrated
				})
			}))).
		Watches(&v1alpha1.CommitStatus{}, gates.ChildHandler(rt, core.KindTimedCommitStatus, func() core.Object { return &v1alpha1.TimedCommitStatus{} }), builder.WithPredicates(gates.ChildReadyPredicate())).
		WatchesRawSource(rt.Trigger(core.KindTimedCommitStatus).Source()).
		WithOptions(rt.ControllerOptions(core.SectionTimedCommitStatus)).
		Complete(r)
}

type reconciler struct{ rt *core.Runtime }

func (r *reconciler) refs(ctx context.Context, ns string) ([]gates.Ref, error) {
	l := &v1alpha1.TimedCommitStatusList{}
	if err := r.rt.Client.List(ctx, l, client.InNamespace(ns)); err != nil {
		return nil, err
	}
	out := make([]gates.Ref, 0, len(l.Items))
	for _, x := range l.Items {
		out = append(out, gates.Ref{Namespace: x.Namespace, Name: x.Name, PromotionStrategy: x.Spec.PromotionStrategyRef.Name})
	}
	return out, nil
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	obj := &v1alpha1.TimedCommitStatus{}
	if found, err := gates.GetFresh(ctx, r.rt, req.NamespacedName, obj); err != nil || !found {
		return ctrl.Result{}, err
	}
	orig := obj.DeepCopy()
	ev := gates.NewEval(r.rt, gates.Timed, obj)
	requeue, err := r.evaluate(ctx, obj, ev)
	var child *core.Ready
	if err == nil {
		child = ev.Readiness()
	}
	if werr := r.rt.WriteStatus(ctx, orig, obj, err, child); werr != nil {
		return ctrl.Result{}, werr
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

func (r *reconciler) evaluate(ctx context.Context, t *v1alpha1.TimedCommitStatus, ev *gates.Eval) (time.Duration, error) {
	if err := r.rt.CheckInstanceID(ctx); err != nil {
		return 0, err
	}
	ps, err := gates.GetPromotionStrategy(ctx, r.rt, t.Namespace, t.Spec.PromotionStrategyRef.Name)
	if err != nil {
		return 0, err
	}
	key := t.Spec.Key
	if key == "" {
		key = "timer"
	}
	prev := map[string]string{}
	for _, e := range t.Status.Environments {
		prev[e.Branch] = e.Phase
	}
	now := time.Now()
	var envs []v1alpha1.TimedCommitStatusEnvironmentStatus
	soon := time.Duration(0)
	var failure error
	for _, e := range t.Spec.Environments {
		st := gates.StatusFor(ps, e.Branch)
		if st == nil || st.Active.Hydrated.Sha == "" || st.Active.Hydrated.CommitTime.IsZero() {
			continue
		}
		d, err := core.ParseDuration(e.Duration)
		if err != nil {
			failure = fmt.Errorf("invalid duration for environment %q: %w", e.Branch, err)
			break
		}
		sha := st.Active.Hydrated.Sha
		ct := st.Active.Hydrated.CommitTime
		elapsed := now.Sub(ct.Time)
		phase := v1alpha1.PhasePending
		if elapsed >= d {
			phase = v1alpha1.PhaseSuccess
		}
		remaining := d - elapsed
		if remaining < 0 {
			remaining = 0
		}
		if phase == v1alpha1.PhasePending && remaining > 0 && (soon == 0 || remaining < soon) {
			soon = remaining
		}
		envs = append(envs, v1alpha1.TimedCommitStatusEnvironmentStatus{
			Branch:                  e.Branch,
			Sha:                     sha,
			CommitTime:              metav1.NewTime(ct.Time),
			RequiredDuration:        core.FormatDuration(d),
			Phase:                   phase,
			AtMostDurationRemaining: core.FormatDuration(remaining),
		})
		desc := fmt.Sprintf("Time-based gate requirement met for %s environment", e.Branch)
		if phase == v1alpha1.PhasePending {
			desc = fmt.Sprintf("Waiting for %s duration gate to complete on %s environment", core.FormatDuration(d), e.Branch)
		}
		if _, err := ev.Write(ctx, gates.Child{
			Branch:      e.Branch,
			Key:         key,
			Name:        key + "/" + e.Branch,
			GitRepo:     ps.Spec.RepositoryReference.Name,
			Sha:         sha,
			Phase:       phase,
			Description: desc,
			PublishTo:   gates.CopyPublishTo(t.Spec.PublishTo),
		}); err != nil {
			failure = err
			break
		}
		gates.PhaseChanged(r.rt, t, key, e.Branch, prev[e.Branch], phase)
	}
	if failure != nil {
		return 0, failure
	}
	if err := ev.DeleteOrphans(ctx); err != nil {
		return 0, err
	}
	t.Status.Environments = envs
	if soon > 0 {
		// TCS-42: within 1 minute; right after the earliest pending duration elapses.
		return min(soon+100*time.Millisecond, time.Minute), nil
	}
	return gates.RequeueOr(ctx, r.rt, core.SectionTimedCommitStatus, time.Hour), nil
}
