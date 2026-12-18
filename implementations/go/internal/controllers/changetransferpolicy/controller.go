// Package changetransferpolicy is the ChangeTransferPolicy controller (change-transfer-policy.md), owned by module M2.
package changetransferpolicy

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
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
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/git"
)

const (
	fieldManagerKind = "changetransferpolicy"
	hydratedShaIndex = "m2.ctp.hydratedSha"
)

type reconciler struct {
	rt *core.Runtime
}

// Setup registers the ChangeTransferPolicy controller with rt.Mgr.
func Setup(rt *core.Runtime) error {
	r := &reconciler{rt: rt}
	if err := rt.Mgr.GetFieldIndexer().IndexField(context.Background(), &v1alpha1.ChangeTransferPolicy{}, hydratedShaIndex,
		func(o client.Object) []string {
			c := o.(*v1alpha1.ChangeTransferPolicy)
			var out []string
			if s := c.Status.Active.Hydrated.Sha; s != "" {
				out = append(out, s)
			}
			if s := c.Status.Proposed.Hydrated.Sha; s != "" && !slices.Contains(out, s) {
				out = append(out, s)
			}
			return out
		}); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(rt.Mgr).
		Named("changetransferpolicy").
		// CTP-70
		For(&v1alpha1.ChangeTransferPolicy{}, builder.WithPredicates(predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
					!maps.Equal(e.ObjectOld.GetAnnotations(), e.ObjectNew.GetAnnotations()) ||
					(e.ObjectOld.GetDeletionTimestamp() == nil && e.ObjectNew.GetDeletionTimestamp() != nil)
			},
			DeleteFunc: func(event.DeleteEvent) bool { return false },
		})).
		// CTP-72
		Owns(&v1alpha1.PullRequest{}, builder.WithPredicates(predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				o, ok1 := e.ObjectOld.(*v1alpha1.PullRequest)
				n, ok2 := e.ObjectNew.(*v1alpha1.PullRequest)
				if !ok1 || !ok2 {
					return true
				}
				return prChangeMatters(o, n)
			},
		})).
		// CTP-73
		Owns(&v1alpha1.ChangeTransferPolicyHistory{}, builder.WithPredicates(predicate.Funcs{
			CreateFunc:  func(event.CreateEvent) bool { return false },
			UpdateFunc:  func(event.UpdateEvent) bool { return false },
			DeleteFunc:  func(event.DeleteEvent) bool { return true },
			GenericFunc: func(event.GenericEvent) bool { return false },
		})).
		// CTP-71
		Watches(&v1alpha1.CommitStatus{}, r.commitStatusHandler()).
		// CTP-74
		Watches(&v1alpha1.RestoreActiveCommit{}, r.racHandler()).
		// CTP-75
		WatchesRawSource(rt.Trigger(core.KindChangeTransferPolicy).Source()).
		WithOptions(rt.ControllerOptions(core.SectionChangeTransferPolicy)).
		Complete(r)
}

func readyOf(pr *v1alpha1.PullRequest) (string, int64, bool) {
	c := meta.FindStatusCondition(pr.Status.Conditions, core.ConditionReady)
	if c == nil {
		return "", 0, false
	}
	return string(c.Status), c.ObservedGeneration, true
}

func readyCondition(pr *v1alpha1.PullRequest) *metav1.Condition {
	return meta.FindStatusCondition(pr.Status.Conditions, core.ConditionReady)
}

func prChangeMatters(o, n *v1alpha1.PullRequest) bool {
	if o.Generation != n.Generation {
		return true
	}
	if controllerutil.ContainsFinalizer(o, core.FinalizerCTPOnPullRequest) != controllerutil.ContainsFinalizer(n, core.FinalizerCTPOnPullRequest) {
		return true
	}
	if o.Status.State != n.Status.State || o.Status.MergedTargetSha != n.Status.MergedTargetSha {
		return true
	}
	if o.Status.ID == "" && n.Status.ID != "" {
		return true
	}
	os, og, ook := readyOf(o)
	ns, ng, nok := readyOf(n)
	if ook != nok || os != ns {
		return true
	}
	if nok && ng == n.Generation && (!ook || og != o.Generation) {
		return true
	}
	if (o.DeletionTimestamp == nil) != (n.DeletionTimestamp == nil) {
		return true
	}
	return false
}

func (r *reconciler) enqueueBySha(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request], shas ...string) {
	seen := map[types.NamespacedName]bool{}
	for _, sha := range shas {
		if sha == "" {
			continue
		}
		list := &v1alpha1.ChangeTransferPolicyList{}
		if err := r.rt.Client.List(ctx, list, client.MatchingFields{hydratedShaIndex: sha}); err != nil {
			continue
		}
		for _, c := range list.Items {
			k := types.NamespacedName{Namespace: c.Namespace, Name: c.Name}
			if !seen[k] {
				seen[k] = true
				q.Add(reconcile.Request{NamespacedName: k})
			}
		}
	}
}

func (r *reconciler) commitStatusHandler() handler.EventHandler {
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			if cs, ok := e.Object.(*v1alpha1.CommitStatus); ok {
				r.enqueueBySha(ctx, q, cs.Spec.Sha)
			}
		},
		DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			if cs, ok := e.Object.(*v1alpha1.CommitStatus); ok {
				r.enqueueBySha(ctx, q, cs.Spec.Sha)
			}
		},
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			o, ok1 := e.ObjectOld.(*v1alpha1.CommitStatus)
			n, ok2 := e.ObjectNew.(*v1alpha1.CommitStatus)
			if !ok1 || !ok2 {
				return
			}
			succ := func(p string) bool { return p == v1alpha1.PhaseSuccess }
			if succ(o.Spec.Phase) != succ(n.Spec.Phase) || o.Spec.Sha != n.Spec.Sha ||
				o.Labels[core.LabelCommitStatus] != n.Labels[core.LabelCommitStatus] {
				r.enqueueBySha(ctx, q, o.Spec.Sha, n.Spec.Sha)
			}
		},
	}
}

func racTarget(rac *v1alpha1.RestoreActiveCommit) (reconcile.Request, bool) {
	if rac.Spec.PromotionStrategyRef.Name == "" || rac.Spec.Branch == "" {
		return reconcile.Request{}, false
	}
	return reconcile.Request{NamespacedName: types.NamespacedName{Namespace: rac.Namespace,
		Name: core.CTPName(rac.Spec.PromotionStrategyRef.Name, rac.Spec.Branch)}}, true
}

func (r *reconciler) racHandler() handler.EventHandler {
	add := func(o client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		if rac, ok := o.(*v1alpha1.RestoreActiveCommit); ok {
			if req, ok := racTarget(rac); ok {
				q.Add(req)
			}
		}
	}
	return handler.Funcs{
		CreateFunc: func(_ context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			add(e.Object, q)
		},
		DeleteFunc: func(_ context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			add(e.Object, q)
		},
		UpdateFunc: func(_ context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			o, ok1 := e.ObjectOld.(*v1alpha1.RestoreActiveCommit)
			n, ok2 := e.ObjectNew.(*v1alpha1.RestoreActiveCommit)
			if !ok1 || !ok2 {
				return
			}
			if o.Status.RestoredFrom != n.Status.RestoredFrom || o.Status.BlockedDrySha != n.Status.BlockedDrySha ||
				(o.DeletionTimestamp == nil) != (n.DeletionTimestamp == nil) {
				add(n, q)
			}
		},
	}
}

// ---- Reconcile -----------------------------------------------------------------------------------------------

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	c := &v1alpha1.ChangeTransferPolicy{}
	if err := GetFresh(ctx, r.rt, req.NamespacedName, c); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if c.DeletionTimestamp != nil {
		if !controllerutil.ContainsFinalizer(c, core.FinalizerChangeTransferPolicy) { // CTP-3
			return ctrl.Result{}, nil
		}
		orig := c.DeepCopy()
		if err := r.cleanup(ctx, c); err != nil { // CTP-2
			return ctrl.Result{}, r.rt.WriteStatus(ctx, orig, c, err, nil)
		}
		return ctrl.Result{}, nil
	}
	// CTP-1
	if !controllerutil.ContainsFinalizer(c, core.FinalizerChangeTransferPolicy) {
		orig := c.DeepCopy()
		if err := r.rt.AddFinalizer(ctx, c, core.FinalizerChangeTransferPolicy); err != nil {
			if apierrors.IsNotFound(err) {
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, r.rt.WriteStatus(ctx, orig, orig.DeepCopy(), fmt.Errorf("failed to add finalizer: %w", err), nil)
		}
	}
	orig := c.DeepCopy()
	e := &evaluation{r: r, c: c, orig: orig}
	err := e.run(ctx)
	if e.repo != nil {
		e.repo.Close()
	}
	var child *core.Ready
	if err == nil {
		child = e.childReadiness()
	}
	if werr := r.rt.WriteStatus(ctx, orig, c, err, child); werr != nil {
		return ctrl.Result{}, werr
	}
	return e.result, nil
}

// evaluation holds the state of one CTP evaluation.
type evaluation struct {
	r    *reconciler
	c    *v1alpha1.ChangeTransferPolicy // working copy: its status is filled in as computed
	orig *v1alpha1.ChangeTransferPolicy // as read at the start
	repo *git.Repo

	result ctrl.Result

	// branch state
	pSha, aSha string

	// restore state of the active tip T
	restore        git.RestoreState
	restorePending bool

	// children for CTP-19b
	child1, child2 *v1alpha1.PullRequest
	applied        *v1alpha1.PullRequest // the PullRequest written by CTP-50 in this evaluation

	ps     *v1alpha1.PromotionStrategy // owning PS (nil when none), read lazily
	psRead bool
}

func (e *evaluation) ns() string { return e.c.Namespace }

func (e *evaluation) requeueSoon(d time.Duration) {
	if e.result.RequeueAfter == 0 || d < e.result.RequeueAfter {
		e.result.RequeueAfter = d
	}
}

func (e *evaluation) run(ctx context.Context) error {
	rt := e.r.rt
	c := e.c
	// CTP-10
	if err := rt.CheckInstanceID(ctx); err != nil {
		return err
	}
	// CTP-11
	if err := e.applyHistory(ctx); err != nil {
		return err
	}
	// CTP-12
	repo, _, err := OpenRepo(ctx, rt, c.Namespace, c.Spec.RepositoryReference.Name, "ctp/"+c.Namespace+"/"+c.Name, "")
	if err != nil {
		return err
	}
	e.repo = repo
	if _, err := repo.FetchNotes(ctx); err != nil {
		return fmt.Errorf("failed to fetch git notes: %w", err)
	}
	// CTP-13
	if err := e.handleDeletingPR(ctx); err != nil {
		return fmt.Errorf("failed to handle PR finalizer removal: %w", err)
	}
	// CTP-14
	if err := e.computeState(ctx); err != nil {
		return fmt.Errorf("failed to calculate ChangeTransferPolicy status: %w", err)
	}
	// CTP-16
	e.lifecycleEvents()
	// CTP-17
	if err := e.restoreHandling(ctx); err != nil {
		return err
	}
	// CTP-18
	resolved, err := e.resolveConflicts(ctx)
	if err != nil {
		return err
	}
	if resolved {
		e.result = ctrl.Result{RequeueAfter: 200 * time.Millisecond}
		return nil
	}
	// CTP-19
	if err := e.setPromotionState(ctx); err != nil {
		return fmt.Errorf("failed to set promotion state: %w", err)
	}
	// CTP-19a
	if err := e.autoMerge(ctx); err != nil {
		return fmt.Errorf("failed to merge pull requests: %w", err)
	}
	// CTP-76
	d, err := rt.RequeueDuration(ctx, core.SectionChangeTransferPolicy)
	if err != nil {
		return err
	}
	if d > 0 {
		e.requeueSoon(d)
	}
	return nil
}

// childReadiness implements CTP-19b.
func (e *evaluation) childReadiness() *core.Ready {
	var r1, r2 *core.Ready
	if e.child1 != nil {
		r1 = core.ChildNotReady("PullRequest", "PullRequestNotReady", e.child1)
	}
	if e.child2 != nil {
		r2 = core.ChildNotReady("PullRequest", "PullRequestNotReady", e.child2)
	}
	if r2 != nil {
		return r2
	}
	return r1
}

// ---- CTP-15 --------------------------------------------------------------------------------------------------

func (e *evaluation) applyHistory(ctx context.Context) error {
	c := e.c
	name := core.HistoryName(c.Name)
	u := core.NewApplyObject("ChangeTransferPolicyHistory", c.Namespace, name)
	labels := map[string]string{}
	for k, v := range c.Labels {
		labels[k] = v
	}
	labels[core.LabelChangeTransferPolicy] = core.SafeLabel(c.Name)
	u.SetLabels(labels)
	u.Object["metadata"].(map[string]any)["ownerReferences"] = []any{e.r.rt.OwnerReference(c)}
	spec := map[string]any{
		"gitRepositoryRef": map[string]any{"name": c.Spec.RepositoryReference.Name},
		"activeBranch":     c.Spec.ActiveBranch,
	}
	if c.Spec.ActivePath != "" {
		spec["activePath"] = c.Spec.ActivePath
	}
	u.Object["spec"] = spec
	if _, err := e.r.rt.Apply(ctx, u, core.FieldManager(fieldManagerKind)); err != nil {
		return fmt.Errorf("failed to apply ChangeTransferPolicyHistory %s: %w", core.Quote(name), err)
	}
	return nil
}

// ---- C's PullRequests ----------------------------------------------------------------------------------------

func prLabels(c *v1alpha1.ChangeTransferPolicy) map[string]string {
	return map[string]string{
		core.LabelPromotionStrategy:    core.SafeLabel(c.Labels[core.LabelPromotionStrategy]),
		core.LabelChangeTransferPolicy: core.SafeLabel(c.Name),
		core.LabelEnvironment:          core.SafeLabel(c.Spec.ActiveBranch),
	}
}

// listPRs lists C's PullRequests in API server order (by name).
func (r *reconciler) listPRs(ctx context.Context, c *v1alpha1.ChangeTransferPolicy) ([]v1alpha1.PullRequest, error) {
	list := &v1alpha1.PullRequestList{}
	if err := r.rt.Client.List(ctx, list, client.InNamespace(c.Namespace), client.MatchingLabels(prLabels(c))); err != nil {
		return nil, err
	}
	items := list.Items
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return items, nil
}

// tooManyPRs is CTP-29's error.
func tooManyPRs(prs []v1alpha1.PullRequest) error {
	names := make([]string, 0, len(prs))
	for _, p := range prs {
		names = append(names, p.Name)
	}
	s := ""
	if len(names) > 3 {
		s = fmt.Sprintf("%s, %s, %s and %d more", names[0], names[1], names[2], len(names)-3)
	} else {
		for i, n := range names {
			if i > 0 {
				s += ", "
			}
			s += n
		}
	}
	return fmt.Errorf("found more than one open PullRequest: %s", s)
}

// owningPS returns the name of the owning PS ("" if none).
func owningPSName(c *v1alpha1.ChangeTransferPolicy) string {
	for _, o := range c.OwnerReferences {
		if o.Kind == "PromotionStrategy" && o.Controller != nil && *o.Controller {
			return o.Name
		}
	}
	return ""
}

// owningPS reads the owning PS (nil, nil when C has none). Error: `failed to get PromotionStrategy "<name>" in
// namespace "<N>": <cause>`.
func (e *evaluation) owningPS(ctx context.Context) (*v1alpha1.PromotionStrategy, error) {
	name := owningPSName(e.c)
	if name == "" {
		return nil, nil
	}
	ps := &v1alpha1.PromotionStrategy{}
	if err := e.r.rt.Client.Get(ctx, types.NamespacedName{Namespace: e.c.Namespace, Name: name}, ps); err != nil {
		return nil, fmt.Errorf("failed to get PromotionStrategy %s in namespace %s: %w", core.Quote(name), core.Quote(e.c.Namespace), err)
	}
	return ps, nil
}

// readPRFresh reads a PullRequest directly from the API server; hidden objects (C-21/C-22) read as absent.
func (r *reconciler) readPRFresh(ctx context.Context, ns, name string) (*v1alpha1.PullRequest, error) {
	pr := &v1alpha1.PullRequest{}
	if err := r.rt.API.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, pr); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if !r.rt.Visible(pr) {
		return nil, nil
	}
	return pr, nil
}
