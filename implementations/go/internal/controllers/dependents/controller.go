// Package dependents is the DependentsSuccessfulCommitStatus controller (dependents-successful-commit-status.md),
// owned by module M4.
package dependents

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/gates"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/tmpl"
)

// Setup registers the DependentsSuccessfulCommitStatus controller with rt.Mgr.
func Setup(rt *core.Runtime) error {
	r := &reconciler{rt: rt}
	return ctrl.NewControllerManagedBy(rt.Mgr).
		Named("dependentssuccessfulcommitstatus").
		For(&v1alpha1.DependentsSuccessfulCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&v1alpha1.PromotionStrategy{}, gates.PSHandler(r.refs), builder.WithPredicates(gates.PSPredicate(
			func(o, n *v1alpha1.PromotionStrategy) bool {
				return gates.GenerationChanged(o, n) || gates.EnvFieldChanged(o, n, func(e *v1alpha1.EnvironmentStatus) any {
					return []any{e.Active, e.Proposed}
				})
			}))).
		Watches(&v1alpha1.CommitStatus{}, gates.ChildHandler(rt, core.KindDependentsSuccessfulCommitStatus, func() core.Object { return &v1alpha1.DependentsSuccessfulCommitStatus{} }), builder.WithPredicates(gates.ChildReadyPredicate())).
		WatchesRawSource(rt.Trigger(core.KindDependentsSuccessfulCommitStatus).Source()).
		WithOptions(rt.ControllerOptions(core.SectionDependentsSuccessfulCommitStatus)).
		Complete(r)
}

type reconciler struct{ rt *core.Runtime }

func (r *reconciler) refs(ctx context.Context, ns string) ([]gates.Ref, error) {
	l := &v1alpha1.DependentsSuccessfulCommitStatusList{}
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
	obj := &v1alpha1.DependentsSuccessfulCommitStatus{}
	if found, err := gates.GetFresh(ctx, r.rt, req.NamespacedName, obj); err != nil || !found {
		return ctrl.Result{}, err
	}
	orig := obj.DeepCopy()
	ev := gates.NewEval(r.rt, gates.Dependents, obj)
	err := r.evaluate(ctx, obj, ev)
	var child *core.Ready
	if err == nil {
		child = ev.Readiness()
	}
	if werr := r.rt.WriteStatus(ctx, orig, obj, err, child); werr != nil {
		return ctrl.Result{}, werr
	}
	return ctrl.Result{RequeueAfter: gates.RequeueOr(ctx, r.rt, core.SectionDependentsSuccessfulCommitStatus, 5*time.Minute)}, nil
}

// ---- graph (DSCS-10, DSCS-11) ---------------------------------------------------------------------------------

type graph struct {
	order []string
	ups   map[string][]string
}

func buildGraph(ps *v1alpha1.PromotionStrategy) (*graph, error) {
	if len(ps.Spec.Environments) == 0 {
		return nil, fmt.Errorf("PromotionStrategy %q has no environments to build a dependency graph from", ps.Name)
	}
	g := &graph{ups: map[string][]string{}}
	seen := map[string]bool{}
	explicit := false
	for _, e := range ps.Spec.Environments {
		if seen[e.Branch] {
			return nil, fmt.Errorf("duplicate branch %q in environments", e.Branch)
		}
		seen[e.Branch] = true
		g.order = append(g.order, e.Branch)
		if len(e.DependsOn) > 0 {
			explicit = true
		}
	}
	for i, e := range ps.Spec.Environments {
		switch {
		case explicit:
			for _, u := range e.DependsOn {
				if !seen[u] {
					return nil, fmt.Errorf("branch %q depends on unknown branch %q", e.Branch, u)
				}
			}
			g.ups[e.Branch] = append([]string(nil), e.DependsOn...)
		case i > 0:
			g.ups[e.Branch] = []string{ps.Spec.Environments[i-1].Branch}
		}
	}
	// cycle detection
	state := map[string]int{}
	var visit func(string) bool
	visit = func(n string) bool {
		switch state[n] {
		case 1:
			return true
		case 2:
			return false
		}
		state[n] = 1
		for _, u := range g.ups[n] {
			if visit(u) {
				return true
			}
		}
		state[n] = 2
		return false
	}
	for _, n := range g.order {
		if visit(n) {
			return nil, fmt.Errorf("environments contain a dependency cycle")
		}
	}
	return g, nil
}

// ancestors lists the transitive upstreams of b, roots first (DSCS-20 step 1).
func (g *graph) ancestors(b string) []string {
	var out []string
	visited := map[string]bool{}
	var visit func(string)
	visit = func(u string) {
		if visited[u] {
			return
		}
		visited[u] = true
		for _, v := range g.ups[u] {
			visit(v)
		}
		out = append(out, u)
	}
	for _, u := range g.ups[b] {
		visit(u)
	}
	return out
}

// ---- upstream evaluation (DSCS-20 to DSCS-22) -----------------------------------------------------------------

func hydratedFor(e *v1alpha1.EnvironmentStatus) string {
	if e.Proposed.Note != nil && e.Proposed.Note.DrySha != "" {
		return e.Proposed.Note.DrySha
	}
	return e.Proposed.Dry.Sha
}

func short7(s string) string { return core.ShortSHA(s, 7) }

type checker struct {
	g      *graph
	status map[string]*v1alpha1.EnvironmentStatus
	target string
	t0     time.Time
}

func statuses(u *v1alpha1.EnvironmentStatus) (bool, string) {
	pass := true
	for _, cs := range u.Active.CommitStatuses {
		if cs.Phase != v1alpha1.PhaseSuccess {
			pass = false
			break
		}
	}
	if pass {
		return false, ""
	}
	who := "previous environment's"
	if u.Branch != "" {
		who = core.Quote(u.Branch) + " environment's"
	}
	if len(u.Active.CommitStatuses) == 1 {
		return true, fmt.Sprintf("Waiting for %s %s commit status to be successful", who, core.Quote(u.Active.CommitStatuses[0].Key))
	}
	return true, fmt.Sprintf("Waiting for %s commit statuses to be successful", who)
}

func (c *checker) check(U string, depth int) (bool, string) {
	u := c.status[U]
	if u == nil {
		return true, fmt.Sprintf("Waiting for %s environment status to be reported", core.Quote(U))
	}
	hf := hydratedFor(u)
	if hf != c.target {
		cur := short7(hf)
		if hf == "" {
			cur = "none"
		}
		return true, fmt.Sprintf("Waiting for hydrator on %s to process dry %s (currently %s)", core.Quote(U), short7(c.target), cur)
	}
	if u.Active.Dry.Sha == c.target {
		if u.Active.Dry.CommitTime.Time.Before(c.t0) {
			return true, "Previous environment's commit is older than current environment's commit"
		}
		return statuses(u)
	}
	noOp := hf != u.Proposed.Dry.Sha
	hasPending := u.Active.Dry.Sha != u.Proposed.Dry.Sha
	if !noOp || hasPending {
		return true, fmt.Sprintf("Waiting for %s to be promoted", core.Quote(U))
	}
	if p, reason := statuses(u); p {
		return p, reason
	}
	if depth > len(c.g.order)+1 {
		return false, ""
	}
	for _, v := range c.g.ups[U] {
		if p, reason := c.check(v, depth+1); p {
			return p, reason
		}
	}
	return false, ""
}

// ---- evaluation ----------------------------------------------------------------------------------------------

type urlData struct {
	DependentsSuccessfulCommitStatus *v1alpha1.DependentsSuccessfulCommitStatus
	PromotionStrategy                *v1alpha1.PromotionStrategy
	Environment                      string
	DependsOn                        []string
	DependsOnQuery                   string
}

func renderURL(d *v1alpha1.DependentsSuccessfulCommitStatus, data *urlData) (string, error) {
	if d.Spec.URL.Template == "" {
		return "", nil
	}
	s, err := tmpl.Render(d.Spec.URL.Template, data, d.Spec.URL.Options...)
	if err != nil {
		return "", fmt.Errorf("failed to render URL template: %w", err)
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("failed to parse URL %q: %w", s, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("URL scheme is not http or https: %s", u.Scheme)
	}
	return s, nil
}

func (r *reconciler) evaluate(ctx context.Context, d *v1alpha1.DependentsSuccessfulCommitStatus, ev *gates.Eval) error {
	if err := r.rt.CheckInstanceID(ctx); err != nil {
		return err
	}
	ps, err := gates.GetPromotionStrategy(ctx, r.rt, d.Namespace, d.Spec.PromotionStrategyRef.Name)
	if err != nil {
		return err
	}
	g, err := buildGraph(ps)
	if err != nil {
		return fmt.Errorf("failed to build dependency graph: %w", err)
	}
	status := map[string]*v1alpha1.EnvironmentStatus{}
	for i := range ps.Status.Environments {
		e := &ps.Status.Environments[i]
		if _, ok := status[e.Branch]; !ok {
			status[e.Branch] = e
		}
	}
	key := d.Spec.Key
	envs := []v1alpha1.DependentsSuccessfulEnvironmentStatus{}
	defer func() { d.Status.Environments = envs }()
	for _, b := range g.order {
		e := status[b]
		if e == nil {
			e = &v1alpha1.EnvironmentStatus{}
		}
		target := hydratedFor(e)
		c := &checker{g: g, status: status, target: target, t0: e.Active.Dry.CommitTime.Time}
		snaps := map[string]v1alpha1.UpstreamSnapshot{}
		var ups []v1alpha1.UpstreamSnapshot
		for _, u := range g.ancestors(b) {
			p, reason := c.check(u, 0)
			s := v1alpha1.UpstreamSnapshot{Branch: u, Satisfied: !p, Reason: reason}
			snaps[u] = s
			ups = append(ups, s)
		}
		pending, pendingReason := false, ""
		for _, u := range g.ups[b] {
			if s := snaps[u]; !s.Satisfied {
				pending, pendingReason = true, s.Reason
				break
			}
		}
		entry := v1alpha1.DependentsSuccessfulEnvironmentStatus{
			Branch:               b,
			ActiveCommitStatuses: e.Active.CommitStatuses,
			Upstreams:            ups,
		}
		existing, err := ev.Existing(ctx, b)
		if err != nil {
			return fmt.Errorf("failed to get CommitStatus for branch %q: %w", b, err)
		}
		if e.Active.Dry.Sha == e.Proposed.Dry.Sha {
			if existing != nil {
				ev.Keep(existing)
				entry.Phase = existing.Spec.Phase
				entry.Description = existing.Spec.Description
				entry.Url = existing.Spec.Url
				entry.ReportedSha = existing.Spec.Sha
			}
			envs = append(envs, entry)
			continue
		}
		phase := v1alpha1.PhaseSuccess
		desc := fmt.Sprintf("%s - all dependent environments promoted and successful", b)
		if pending {
			phase = v1alpha1.PhasePending
			desc = pendingReason
			if desc == "" {
				desc = fmt.Sprintf("%s - waiting for upstream environments", b)
			}
		}
		dependsOn := append([]string{}, g.ups[b]...)
		var q []string
		for _, u := range dependsOn {
			q = append(q, "env="+url.QueryEscape(u))
		}
		u, err := renderURL(d, &urlData{
			DependentsSuccessfulCommitStatus: d, PromotionStrategy: ps, Environment: b,
			DependsOn: dependsOn, DependsOnQuery: strings.Join(q, "&"),
		})
		if err != nil {
			return err
		}
		cs, err := ev.Write(ctx, gates.Child{
			Branch:      b,
			Key:         key,
			Name:        key,
			GitRepo:     ps.Spec.RepositoryReference.Name,
			Sha:         e.Proposed.Hydrated.Sha,
			Phase:       phase,
			Description: desc,
			URL:         u,
			PublishTo:   gates.CopyPublishTo(d.Spec.PublishTo),
		})
		if err != nil {
			return err
		}
		entry.Phase = phase
		entry.Description = desc
		entry.Url = u
		entry.ReportedSha = cs.Spec.Sha
		envs = append(envs, entry)
		old := ""
		if existing != nil {
			old = existing.Spec.Phase
		}
		gates.PhaseChanged(r.rt, d, key, b, old, phase)
	}
	if err := ev.DeleteOrphans(ctx); err != nil {
		return err
	}
	// DSCS-30 legacy clean-up
	for i, e := range ps.Spec.Environments {
		if i == 0 {
			continue
		}
		n := core.SafeName("promoter-previous-env-" + core.SafeName(ps.Name+"-"+e.Branch))
		cs := &v1alpha1.CommitStatus{}
		if err := r.rt.Client.Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: n}, cs); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to get legacy CommitStatus %q: %w", n, err)
		}
		if cs.Labels[core.LabelCommitStatus] != "promoter-previous-environment" || ev.IsChild(cs.Name) {
			continue
		}
		if err := ev.DeleteOne(ctx, cs); err != nil {
			return err
		}
	}
	return nil
}
