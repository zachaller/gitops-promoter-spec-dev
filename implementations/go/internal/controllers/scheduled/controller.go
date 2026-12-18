// Package scheduled is the ScheduledCommitStatus controller (scheduled-commit-status.md), owned by module M4.
package scheduled

import (
	"context"
	"fmt"
	"strings"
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

// Setup registers the ScheduledCommitStatus controller with rt.Mgr.
func Setup(rt *core.Runtime) error {
	r := &reconciler{rt: rt}
	return ctrl.NewControllerManagedBy(rt.Mgr).
		Named("scheduledcommitstatus").
		For(&v1alpha1.ScheduledCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&v1alpha1.PromotionStrategy{}, gates.PSHandler(r.refs), builder.WithPredicates(gates.PSPredicate(
			func(o, n *v1alpha1.PromotionStrategy) bool {
				return gates.GenerationChanged(o, n) || gates.EnvFieldChanged(o, n, func(e *v1alpha1.EnvironmentStatus) any {
					return e.Proposed.Hydrated
				})
			}))).
		Watches(&v1alpha1.CommitStatus{}, gates.ChildHandler(rt, core.KindScheduledCommitStatus, func() core.Object { return &v1alpha1.ScheduledCommitStatus{} }), builder.WithPredicates(gates.ChildReadyPredicate())).
		WatchesRawSource(rt.Trigger(core.KindScheduledCommitStatus).Source()).
		WithOptions(rt.ControllerOptions(core.SectionScheduledCommitStatus)).
		Complete(r)
}

type reconciler struct{ rt *core.Runtime }

func (r *reconciler) refs(ctx context.Context, ns string) ([]gates.Ref, error) {
	l := &v1alpha1.ScheduledCommitStatusList{}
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
	obj := &v1alpha1.ScheduledCommitStatus{}
	if found, err := gates.GetFresh(ctx, r.rt, req.NamespacedName, obj); err != nil || !found {
		return ctrl.Result{}, err
	}
	orig := obj.DeepCopy()
	ev := gates.NewEval(r.rt, gates.Scheduled, obj)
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

func metavTime(t time.Time) metav1.Time { return metav1.NewTime(t.UTC()) }

func (r *reconciler) evaluate(ctx context.Context, s *v1alpha1.ScheduledCommitStatus, ev *gates.Eval) (time.Duration, error) {
	if err := r.rt.CheckInstanceID(ctx); err != nil {
		return 0, err
	}
	ps, err := gates.GetPromotionStrategy(ctx, r.rt, s.Namespace, s.Spec.PromotionStrategyRef.Name)
	if err != nil {
		return 0, err
	}
	// SCS-4
	known := map[string]bool{}
	for _, e := range ps.Spec.Environments {
		known[e.Branch] = true
	}
	var missing []string
	for _, e := range s.Spec.Environments {
		if !known[e.Branch] {
			missing = append(missing, e.Branch)
		}
	}
	if len(missing) > 0 {
		return 0, fmt.Errorf("branches not found in PromotionStrategy %q: %s", ps.Name, strings.Join(missing, ", "))
	}
	prev := map[string]string{}
	for _, e := range s.Status.Environments {
		prev[e.Branch] = e.Phase
	}
	now := time.Now()
	var envs []v1alpha1.ScheduledCommitStatusEnvironmentStatus
	var earliest time.Time
	for _, e := range s.Spec.Environments {
		st := gates.StatusFor(ps, e.Branch)
		if st == nil || st.Proposed.Hydrated.Sha == "" {
			continue
		}
		allow := append(append([]v1alpha1.ScheduleWindow{}, s.Spec.Allow...), e.Allow...)
		exclude := append(append([]v1alpha1.ScheduleWindow{}, s.Spec.Exclude...), e.Exclude...)
		res, err := evaluate(allow, exclude, s.Spec.Timezone, now)
		if err != nil {
			return 0, fmt.Errorf("failed to evaluate windows for environment %q: %w", e.Branch, err)
		}
		sha := st.Proposed.Hydrated.Sha
		envs = append(envs, v1alpha1.ScheduledCommitStatusEnvironmentStatus{
			Branch: e.Branch, Sha: sha, Phase: res.phase, Active: res.active, Next: res.next,
		})
		for _, t := range res.times {
			if earliest.IsZero() || t.Before(earliest) {
				earliest = t
			}
		}
		if _, err := ev.Write(ctx, gates.Child{
			Branch:      e.Branch,
			Key:         s.Spec.Key,
			Name:        s.Spec.Key + "/" + e.Branch,
			GitRepo:     ps.Spec.RepositoryReference.Name,
			Sha:         sha,
			Phase:       res.phase,
			Description: res.message,
			PublishTo:   gates.CopyPublishTo(s.Spec.PublishTo),
		}); err != nil {
			return 0, err
		}
		gates.PhaseChanged(r.rt, s, s.Spec.Key, e.Branch, prev[e.Branch], res.phase)
	}
	if err := ev.DeleteOrphans(ctx); err != nil {
		return 0, err
	}
	s.Status.Environments = envs
	if !earliest.IsZero() {
		d := earliest.Sub(time.Now())
		if d < 0 {
			d = 0
		}
		return d + time.Second, nil
	}
	return gates.RequeueOr(ctx, r.rt, core.SectionScheduledCommitStatus, time.Hour), nil
}
