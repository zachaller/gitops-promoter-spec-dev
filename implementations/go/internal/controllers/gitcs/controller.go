// Package gitcs is the GitCommitStatus controller (git-commit-status.md), owned by module M4.
package gitcs

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"github.com/expr-lang/expr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/gates"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/exprlang"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/git"
)

// Setup registers the GitCommitStatus controller with rt.Mgr.
func Setup(rt *core.Runtime) error {
	r := &reconciler{rt: rt}
	return ctrl.NewControllerManagedBy(rt.Mgr).
		Named("gitcommitstatus").
		For(&v1alpha1.GitCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&v1alpha1.PromotionStrategy{}, gates.PSHandler(r.refs), builder.WithPredicates(gates.PSPredicate(
			func(o, n *v1alpha1.PromotionStrategy) bool {
				return gates.GenerationChanged(o, n) || gates.EnvFieldChanged(o, n, func(e *v1alpha1.EnvironmentStatus) any {
					return []any{e.Active.Hydrated, e.Proposed.Hydrated}
				})
			}))).
		Watches(&v1alpha1.CommitStatus{}, gates.ChildHandler(rt, core.KindGitCommitStatus, func() core.Object { return &v1alpha1.GitCommitStatus{} }), builder.WithPredicates(gates.ChildReadyPredicate())).
		WatchesRawSource(rt.Trigger(core.KindGitCommitStatus).Source()).
		WithOptions(rt.ControllerOptions(core.SectionGitCommitStatus)).
		Complete(r)
}

type reconciler struct{ rt *core.Runtime }

func (r *reconciler) refs(ctx context.Context, ns string) ([]gates.Ref, error) {
	l := &v1alpha1.GitCommitStatusList{}
	if err := r.rt.Client.List(ctx, l, client.InNamespace(ns)); err != nil {
		return nil, err
	}
	out := make([]gates.Ref, 0, len(l.Items))
	for _, x := range l.Items {
		out = append(out, gates.Ref{Namespace: x.Namespace, Name: x.Name, PromotionStrategy: x.Spec.PromotionStrategyRef.Name})
	}
	return out, nil
}

// Commit is the commit record of GCS-10.
type Commit struct {
	SHA      string
	Subject  string
	Body     string
	Author   string
	Trailers map[string][]string
}

// Env is the typed expression environment of GCS-11.
type Env struct {
	Commit Commit
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	obj := &v1alpha1.GitCommitStatus{}
	if found, err := gates.GetFresh(ctx, r.rt, req.NamespacedName, obj); err != nil || !found {
		return ctrl.Result{}, err
	}
	orig := obj.DeepCopy()
	ev := gates.NewEval(r.rt, gates.Git, obj)
	err := r.evaluate(ctx, obj, ev)
	var child *core.Ready
	if err == nil {
		child = ev.Readiness()
	}
	if werr := r.rt.WriteStatus(ctx, orig, obj, err, child); werr != nil {
		return ctrl.Result{}, werr
	}
	return ctrl.Result{RequeueAfter: gates.RequeueOr(ctx, r.rt, core.SectionGitCommitStatus, 5*time.Minute)}, nil
}

// Trailers implements GCS-12.
func Trailers(body string) map[string][]string {
	m := git.TrailerMap(git.ParseTrailers(body))
	if m == nil {
		m = map[string][]string{}
	}
	return m
}

func evalExpression(code string, c Commit) (bool, error) {
	p, err := exprlang.CompileTyped("gcs", code, Env{}, expr.AsBool())
	if err != nil {
		return false, fmt.Errorf("failed to compile expression: %w", err)
	}
	out, err := exprlang.Run(p, Env{Commit: c})
	if err != nil {
		return false, fmt.Errorf("failed to evaluate expression: %w", err)
	}
	b, ok := out.(bool)
	if !ok {
		return false, fmt.Errorf("expression must return a boolean, got %s", reflect.TypeOf(out))
	}
	return b, nil
}

func (r *reconciler) evaluate(ctx context.Context, g *v1alpha1.GitCommitStatus, ev *gates.Eval) error {
	if err := r.rt.CheckInstanceID(ctx); err != nil {
		return err
	}
	ps, err := gates.GetPromotionStrategy(ctx, r.rt, g.Namespace, g.Spec.PromotionStrategyRef.Name)
	if err != nil {
		return err
	}
	target := g.Spec.Target
	if target == "" {
		target = "active"
	}
	prev := map[string]string{}
	for _, e := range g.Status.Environments {
		prev[e.Branch] = e.Phase
	}
	envs := []v1alpha1.GitCommitStatusEnvironmentStatus{}
	defer func() { g.Status.Environments = envs }()
	for _, env := range gates.Applicable(ps, g.Spec.Key, "proposed") {
		b := env.Branch
		st := gates.StatusFor(ps, b)
		if st == nil {
			return fmt.Errorf("environment %q not found in PromotionStrategy status", b)
		}
		proposedSha := st.Proposed.Hydrated.Sha
		activeSha := st.Active.Hydrated.Sha
		side := st.Active.Hydrated
		targetSha := activeSha
		if target == "proposed" {
			side = st.Proposed.Hydrated
			targetSha = proposedSha
		}
		if targetSha == "" {
			return fmt.Errorf("commit SHA not yet available for branch %q (target=%s): PromotionStrategy may not be fully reconciled", b, target)
		}
		c := Commit{SHA: targetSha, Subject: side.Subject, Body: side.Body, Author: side.Author, Trailers: Trailers(side.Body)}
		ok, err := evalExpression(g.Spec.Expression, c)
		if err != nil {
			return fmt.Errorf("failed to evaluate expression for branch %q: %w", b, err)
		}
		phase := v1alpha1.PhaseFailure
		if ok {
			phase = v1alpha1.PhaseSuccess
		}
		res := ok
		envs = append(envs, v1alpha1.GitCommitStatusEnvironmentStatus{
			Branch: b, ProposedHydratedSha: proposedSha, ActiveHydratedSha: activeSha, TargetedSha: targetSha,
			Phase: phase, ExpressionResult: &res,
		})
		if _, err := ev.Write(ctx, gates.Child{
			Branch:      b,
			Key:         g.Spec.Key,
			Name:        g.Spec.Key + "/" + b,
			GitRepo:     ps.Spec.RepositoryReference.Name,
			Sha:         proposedSha,
			Phase:       phase,
			Description: g.Spec.Description,
			PublishTo:   gates.CopyPublishTo(g.Spec.PublishTo),
		}); err != nil {
			return err
		}
		gates.PhaseChanged(r.rt, g, g.Spec.Key, b, prev[b], phase)
	}
	return ev.DeleteOrphans(ctx)
}
