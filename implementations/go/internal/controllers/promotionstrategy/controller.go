// Package promotionstrategy is the PromotionStrategy controller (promotion-strategy.md), owned by module M2.
package promotionstrategy

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/changetransferpolicy"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
)

const (
	fieldManagerKind = "promotionstrategy"
	nudgeInterval    = 15 * time.Second
)

type nudgeState struct {
	pair      [2]string // (effective dry SHA, target)
	lastNudge time.Time
}

type reconciler struct {
	rt *core.Runtime

	mu        sync.Mutex
	noteBased map[types.UID]bool                  // PS-50 step 1 (process memory only)
	nudges    map[types.UID]map[string]nudgeState // per PS, per CTP name
}

// Setup registers the PromotionStrategy controller with rt.Mgr.
func Setup(rt *core.Runtime) error {
	// The CRD requires status.environments[].active and .proposed, which are empty objects for a CTP that has not
	// been evaluated yet (PS-30); the status writer prunes empty objects, so put them back.
	core.RegisterStatusFixup(&v1alpha1.PromotionStrategy{}, func(st map[string]any) {
		envs, _ := st["environments"].([]any)
		for _, e := range envs {
			if m, ok := e.(map[string]any); ok {
				for _, k := range []string{"active", "proposed"} {
					if _, ok := m[k]; !ok {
						m[k] = map[string]any{}
					}
				}
			}
		}
	})
	r := &reconciler{rt: rt, noteBased: map[types.UID]bool{}, nudges: map[types.UID]map[string]nudgeState{}}
	return ctrl.NewControllerManagedBy(rt.Mgr).
		Named("promotionstrategy").
		// PS-70, PS-74: creation and generation changes only.
		For(&v1alpha1.PromotionStrategy{}, builder.WithPredicates(predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration()
			},
			DeleteFunc: func(event.DeleteEvent) bool { return false },
		})).
		// PS-71: any change of a CTP controlled by the PS (status and deletion included).
		Watches(&v1alpha1.ChangeTransferPolicy{}, handler.EnqueueRequestForOwner(rt.Scheme, rt.Mgr.GetRESTMapper(),
			&v1alpha1.PromotionStrategy{}, handler.OnlyControllerOwner())).
		WatchesRawSource(rt.Trigger(core.KindPromotionStrategy).Source()).
		WithOptions(rt.ControllerOptions(core.SectionPromotionStrategy)).
		Complete(r)
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ps := &v1alpha1.PromotionStrategy{}
	if err := changetransferpolicy.GetFresh(ctx, r.rt, req.NamespacedName, ps); err != nil {
		if apierrors.IsNotFound(err) { // PS-1
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if ps.DeletionTimestamp != nil { // PS-2
		return ctrl.Result{}, nil
	}
	orig := ps.DeepCopy()
	res, child, err := r.evaluate(ctx, ps)
	if err != nil {
		// PS-10: status.environments keeps its previous value.
		ps.Status.Environments = orig.Status.Environments
	}
	if werr := r.rt.WriteStatus(ctx, orig, ps, err, child); werr != nil {
		return ctrl.Result{}, werr
	}
	return res, nil
}

func (r *reconciler) evaluate(ctx context.Context, ps *v1alpha1.PromotionStrategy) (ctrl.Result, *core.Ready, error) {
	// PS-3
	gateKey, err := r.resolveOrderingGate(ctx, ps)
	if err != nil {
		return ctrl.Result{}, nil, fmt.Errorf("failed to resolve orderCommitStatusRef: %w", err)
	}
	// PS-4
	if err := r.rt.CheckInstanceID(ctx); err != nil {
		return ctrl.Result{}, nil, err
	}
	// PS-5
	ctps := make([]*v1alpha1.ChangeTransferPolicy, 0, len(ps.Spec.Environments))
	names := map[string]bool{}
	for i := range ps.Spec.Environments {
		env := &ps.Spec.Environments[i]
		name := core.CTPName(ps.Name, env.Branch)
		ctp, err := r.applyCTP(ctx, ps, env, name, gateKey)
		if err != nil {
			return ctrl.Result{}, nil, fmt.Errorf("failed to create ChangeTransferPolicy for branch %s: failed to apply ChangeTransferPolicy %s: %w",
				core.Quote(env.Branch), core.Quote(name), err)
		}
		ctps = append(ctps, ctp)
		names[name] = true
	}
	// PS-6
	if err := r.deleteOrphans(ctx, ps, names); err != nil {
		return ctrl.Result{}, nil, fmt.Errorf("failed to cleanup orphaned ChangeTransferPolicies: %w", err)
	}
	// PS-7
	ps.Status.Environments = buildEnvironments(ps, ctps)
	// PS-8
	nextNudge := r.nudge(ps, ctps)
	// PS-72
	d, err := r.rt.RequeueDuration(ctx, core.SectionPromotionStrategy)
	if err != nil {
		return ctrl.Result{}, nil, err
	}
	if nextNudge > 0 && (d <= 0 || nextNudge < d) {
		d = nextNudge
	}
	// PS-9
	children := make([]core.Object, 0, len(ctps))
	for _, c := range ctps {
		children = append(children, c)
	}
	child := core.ChildReadiness("ChangeTransferPolicy", "ChangeTransferPolicyNotReady", children...)
	return ctrl.Result{RequeueAfter: d}, child, nil
}

// ---- PS-20 / PS-21 -------------------------------------------------------------------------------------------

// ProposedBranch returns the proposed branch of PS-20 for branch and effective active path ap.
func ProposedBranch(branch, ap string) string {
	if ap == "" {
		return branch + "-next"
	}
	p := path.Clean(branch + "-next/" + ap)
	return strings.TrimSuffix(p, "/")
}

func selectors(lists ...[]v1alpha1.CommitStatusSelector) []any {
	var out []any
	for _, l := range lists {
		for _, s := range l {
			out = append(out, map[string]any{"key": s.Key})
		}
	}
	return out
}

func (r *reconciler) applyCTP(ctx context.Context, ps *v1alpha1.PromotionStrategy, env *v1alpha1.Environment, name, gateKey string) (*v1alpha1.ChangeTransferPolicy, error) {
	u := core.NewApplyObject("ChangeTransferPolicy", ps.Namespace, name)
	u.SetLabels(map[string]string{
		core.LabelPromotionStrategy: core.SafeLabel(ps.Name),
		core.LabelEnvironment:       core.SafeLabel(env.Branch),
	})
	_ = setNested(u.Object, []any{r.rt.OwnerReference(ps)}, "metadata", "ownerReferences")

	ap := env.ActivePath
	if ap == "" {
		ap = ps.Spec.ActivePath
	}
	spec := map[string]any{
		"gitRepositoryRef": map[string]any{"name": ps.Spec.RepositoryReference.Name},
		"activeBranch":     env.Branch,
		"proposedBranch":   ProposedBranch(env.Branch, ap),
	}
	if ap != "" {
		spec["activePath"] = ap
	}
	if acs := selectors(env.ActiveCommitStatuses, ps.Spec.ActiveCommitStatuses); len(acs) > 0 {
		spec["activeCommitStatuses"] = acs
	}
	pcs := selectors(env.ProposedCommitStatuses, ps.Spec.ProposedCommitStatuses)
	has := false
	for _, s := range pcs {
		if s.(map[string]any)["key"] == gateKey {
			has = true
			break
		}
	}
	if !has {
		pcs = append(pcs, map[string]any{"key": gateKey})
	}
	spec["proposedCommitStatuses"] = pcs
	if env.AutoMerge != nil {
		spec["autoMerge"] = *env.AutoMerge
	}
	if ps.Spec.PullRequest != nil {
		pr := map[string]any{}
		if ps.Spec.PullRequest.Labels != nil {
			pr["labels"] = map[string]any{"expression": ps.Spec.PullRequest.Labels.Expression}
		}
		spec["pullRequest"] = pr
	}
	u.Object["spec"] = spec

	out := &v1alpha1.ChangeTransferPolicy{}
	if err := r.rt.ApplyInto(ctx, u, core.FieldManager(fieldManagerKind), out); err != nil {
		return nil, err
	}
	return out, nil
}

func setNested(obj map[string]any, v any, fields ...string) error {
	m := obj
	for _, f := range fields[:len(fields)-1] {
		n, ok := m[f].(map[string]any)
		if !ok {
			n = map[string]any{}
			m[f] = n
		}
		m = n
	}
	m[fields[len(fields)-1]] = v
	return nil
}

// ---- PS-25 ---------------------------------------------------------------------------------------------------

func (r *reconciler) deleteOrphans(ctx context.Context, ps *v1alpha1.PromotionStrategy, keep map[string]bool) error {
	list := &v1alpha1.ChangeTransferPolicyList{}
	if err := r.rt.Client.List(ctx, list, client.InNamespace(ps.Namespace)); err != nil {
		return fmt.Errorf("failed to list ChangeTransferPolicies: %w", err)
	}
	items := list.Items
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	label := core.SafeLabel(ps.Name)
	for i := range items {
		c := &items[i]
		if keep[c.Name] || c.Labels[core.LabelPromotionStrategy] != label {
			continue
		}
		owned := false
		for _, o := range c.OwnerReferences {
			if o.Controller != nil && *o.Controller && o.UID == ps.UID {
				owned = true
			}
		}
		if !owned {
			continue
		}
		if c.DeletionTimestamp != nil {
			continue // already being deleted
		}
		if err := r.rt.Client.Delete(ctx, c, client.Preconditions{UID: &c.UID}); err != nil {
			if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
				continue
			}
			return fmt.Errorf("failed to delete orphaned ChangeTransferPolicy %s: %w", core.Quote(c.Name), err)
		}
		r.rt.Events.Event(ps, "Normal", "OrphanedChangeTransferPolicyDeleted", "CleaningOrphanedResources",
			"Deleted orphaned ChangeTransferPolicy "+c.Name)
	}
	return nil
}

// ---- PS-30 ---------------------------------------------------------------------------------------------------

func buildEnvironments(ps *v1alpha1.PromotionStrategy, ctps []*v1alpha1.ChangeTransferPolicy) []v1alpha1.EnvironmentStatus {
	prev := map[string]v1alpha1.EnvironmentStatus{}
	for _, e := range ps.Status.Environments {
		if _, ok := prev[e.Branch]; !ok {
			prev[e.Branch] = e
		}
	}
	out := make([]v1alpha1.EnvironmentStatus, 0, len(ctps))
	for i, c := range ctps {
		branch := ps.Spec.Environments[i].Branch
		e := v1alpha1.EnvironmentStatus{}
		if p, ok := prev[branch]; ok {
			e = *p.DeepCopy()
		}
		e.Branch = c.Spec.ActiveBranch
		if e.Branch == "" {
			e.Branch = branch
		}
		e.Active = *c.Status.Active.DeepCopy()
		e.Proposed = *c.Status.Proposed.DeepCopy()
		if c.Status.PullRequest != nil {
			e.PullRequest = c.Status.PullRequest.DeepCopy()
		} else {
			e.PullRequest = nil
		}
		if len(e.LastHealthyDryShas) > 10 {
			e.LastHealthyDryShas = e.LastHealthyDryShas[:10]
		}
		out = append(out, e)
	}
	return out
}

// ---- PS-50 ---------------------------------------------------------------------------------------------------

// nudge applies PS-50 and returns the delay until the next nudge is due (0 = none pending).
func (r *reconciler) nudge(ps *v1alpha1.PromotionStrategy, ctps []*v1alpha1.ChangeTransferPolicy) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()

	noteSha := func(c *v1alpha1.ChangeTransferPolicy) string {
		if c.Status.Proposed.Note == nil {
			return ""
		}
		return c.Status.Proposed.Note.DrySha
	}
	effective := func(c *v1alpha1.ChangeTransferPolicy) string {
		if n := noteSha(c); n != "" {
			return n
		}
		return c.Status.Proposed.Dry.Sha
	}
	for _, c := range ctps {
		if noteSha(c) != "" {
			r.noteBased[ps.UID] = true
		}
	}
	noteBased := r.noteBased[ps.UID]

	target := ""
	var targetTime time.Time
	found := false
	for _, c := range ctps {
		e := effective(c)
		if e == "" {
			continue
		}
		t := c.Status.Proposed.Hydrated.CommitTime.Time
		if !found || t.After(targetTime) {
			found, target, targetTime = true, e, t
		}
	}
	prev := r.nudges[ps.UID]
	cur := map[string]nudgeState{}
	if !found {
		delete(r.nudges, ps.UID)
		return 0
	}

	now := time.Now()
	var next time.Duration
	for _, c := range ctps {
		e := effective(c)
		if e == target && !(noteBased && noteSha(c) == "") {
			continue // in sync
		}
		pair := [2]string{e, target}
		st, ok := prev[c.Name]
		if !ok || st.pair != pair || now.Sub(st.lastNudge) >= nudgeInterval-200*time.Millisecond {
			r.rt.Trigger(core.KindChangeTransferPolicy).Enqueue(c.Namespace, c.Name)
			st = nudgeState{pair: pair, lastNudge: now}
		}
		cur[c.Name] = st
		wait := nudgeInterval - now.Sub(st.lastNudge)
		if wait < time.Second {
			wait = time.Second
		}
		if next == 0 || wait < next {
			next = wait
		}
	}
	if len(cur) == 0 {
		delete(r.nudges, ps.UID)
	} else {
		r.nudges[ps.UID] = cur
	}
	return next
}
