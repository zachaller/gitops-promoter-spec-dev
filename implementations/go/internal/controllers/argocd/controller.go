// Package argocd is the ArgoCDCommitStatus controller (argocd-commit-status.md), owned by module M4.
package argocd

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/clusters"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/gates"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/git"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/resolve"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/tmpl"
)

const defaultKey = "argocd-health"

// Setup registers the ArgoCDCommitStatus controller with rt.Mgr.
func Setup(rt *core.Runtime) error {
	r := &reconciler{rt: rt, reg: clusters.For(rt)}
	r.reg.OnChange(r.applicationChanged)
	return ctrl.NewControllerManagedBy(rt.Mgr).
		Named("argocdcommitstatus").
		For(&v1alpha1.ArgoCDCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&v1alpha1.PromotionStrategy{}, gates.PSHandler(r.refs), builder.WithPredicates(gates.PSCreateOnly())).
		Watches(&v1alpha1.CommitStatus{}, gates.ChildHandler(rt, core.KindArgoCDCommitStatus, func() core.Object { return &v1alpha1.ArgoCDCommitStatus{} }), builder.WithPredicates(gates.ChildReadyPredicate())).
		WatchesRawSource(rt.Trigger(core.KindArgoCDCommitStatus).Source()).
		WithOptions(rt.ControllerOptions(core.SectionArgoCDCommitStatus)).
		Complete(r)
}

type reconciler struct {
	rt  *core.Runtime
	reg *clusters.Registry
}

func (r *reconciler) refs(ctx context.Context, ns string) ([]gates.Ref, error) {
	l := &v1alpha1.ArgoCDCommitStatusList{}
	if err := r.rt.Client.List(ctx, l, client.InNamespace(ns)); err != nil {
		return nil, err
	}
	out := make([]gates.Ref, 0, len(l.Items))
	for _, x := range l.Items {
		out = append(out, gates.Ref{Namespace: x.Namespace, Name: x.Name, PromotionStrategy: x.Spec.PromotionStrategyRef.Name})
	}
	return out, nil
}

// applicationChanged implements ACS-41: evaluate every ACS whose selector matches the Application's labels
// (a nil label set means "every ACS", used when a cluster is dropped).
func (r *reconciler) applicationChanged(sets ...map[string]string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		l := &v1alpha1.ArgoCDCommitStatusList{}
		if err := r.rt.Client.List(ctx, l); err != nil {
			return
		}
		for i := range l.Items {
			a := &l.Items[i]
			sel, err := metav1.LabelSelectorAsSelector(a.Spec.ApplicationSelector)
			if err != nil {
				continue
			}
			for _, s := range sets {
				if s == nil || sel.Matches(labels.Set(s)) {
					r.rt.Trigger(core.KindArgoCDCommitStatus).Enqueue(a.Namespace, a.Name)
					break
				}
			}
		}
	}()
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	obj := &v1alpha1.ArgoCDCommitStatus{}
	if found, err := gates.GetFresh(ctx, r.rt, req.NamespacedName, obj); err != nil || !found {
		return ctrl.Result{}, err
	}
	orig := obj.DeepCopy()
	ev := gates.NewEval(r.rt, gates.ArgoCD, obj)
	wait, err := r.evaluate(ctx, obj, ev)
	var child *core.Ready
	if err == nil {
		child = ev.Readiness()
	}
	if werr := r.rt.WriteStatus(ctx, orig, obj, err, child); werr != nil {
		return ctrl.Result{}, werr
	}
	// ACS-43
	requeue := gates.RequeueOr(ctx, r.rt, core.SectionArgoCDCommitStatus, 5*time.Minute)
	if wait > 0 && wait < requeue {
		requeue = wait
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

func appPhase(a *clusters.Application) string {
	switch {
	case a.Status.Health.Status == "Healthy" && a.Status.Sync.Status == "Synced":
		return v1alpha1.PhaseSuccess
	case a.Status.Health.Status == "Degraded":
		return v1alpha1.PhaseFailure
	}
	return v1alpha1.PhasePending
}

type urlData struct {
	ArgoCDCommitStatus *v1alpha1.ArgoCDCommitStatus
	Environment        string
}

func renderURL(a *v1alpha1.ArgoCDCommitStatus, branch string) (string, error) {
	if a.Spec.URL.Template == "" {
		return "", nil
	}
	s, err := tmpl.Render(a.Spec.URL.Template, &urlData{ArgoCDCommitStatus: a, Environment: branch}, a.Spec.URL.Options...)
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

type selected struct {
	app   *clusters.Application
	entry v1alpha1.ApplicationsSelected
}

func (r *reconciler) branchHeads(ctx context.Context, a *v1alpha1.ArgoCDCommitStatus, ps *v1alpha1.PromotionStrategy, branches []string) (map[string]string, error) {
	res, err := resolve.Resolve(ctx, r.rt, a.Namespace, ps.Spec.RepositoryReference.Name)
	if err != nil {
		return nil, err
	}
	acc, err := git.AccessFor(ctx, r.rt, res)
	if err != nil {
		return nil, err
	}
	repo, err := git.For(r.rt).Open(ctx, acc, "acs/"+a.Namespace+"/"+a.Name)
	if err != nil {
		return nil, err
	}
	defer repo.Close()
	return repo.BranchTips(ctx, branches)
}

// evaluate implements ACS-10 to ACS-21. It returns the largest wait(B) of ACS-18.
func (r *reconciler) evaluate(ctx context.Context, a *v1alpha1.ArgoCDCommitStatus, ev *gates.Eval) (time.Duration, error) {
	if err := r.rt.CheckInstanceID(ctx); err != nil {
		return 0, err
	}
	key := a.Spec.Key
	if key == "" {
		key = defaultKey
	}
	sel, err := metav1.LabelSelectorAsSelector(a.Spec.ApplicationSelector)
	if err != nil {
		return 0, fmt.Errorf("failed to parse application selector: %w", err)
	}
	apps, err := r.reg.List(sel)
	if err != nil {
		return 0, err
	}
	if len(apps) == 0 {
		return 0, fmt.Errorf("no Argo CD Applications found matching selector %s - check that the clusters successfully engaged", sel.String())
	}
	ps, err := gates.GetPromotionStrategy(ctx, r.rt, a.Namespace, a.Spec.PromotionStrategyRef.Name)
	if err != nil {
		return 0, err
	}
	// ACS-16
	envIndex := map[string]int{}
	for i, e := range ps.Spec.Environments {
		if _, ok := envIndex[e.Branch]; !ok {
			envIndex[e.Branch] = i
		}
	}
	idx := func(b string) int {
		if i, ok := envIndex[b]; ok {
			return i
		}
		return -1
	}
	var sels []selected
	repoURL := ""
	for i, app := range apps {
		ru := ""
		env := ""
		switch {
		case app.Spec.SourceHydrator != nil:
			ru = app.Spec.SourceHydrator.DrySource.RepoURL
			env = app.Spec.SourceHydrator.SyncSource.TargetBranch
		case app.Spec.Source != nil:
			ru = app.Spec.Source.RepoURL
			env = app.Spec.Source.TargetRevision
		}
		if ru == "" {
			return 0, fmt.Errorf("application %s/%s must have either spec.sourceHydrator.drySource.repoURL or spec.source.repoURL configured", app.Namespace, app.Name)
		}
		if i == 0 {
			repoURL = ru
		} else if ru != repoURL {
			return 0, fmt.Errorf("all applications must have the same repo configured")
		}
		if env == "" {
			return 0, fmt.Errorf("application %s/%s must have either spec.sourceHydrator.syncSource.targetBranch or spec.source.targetRevision configured", app.Namespace, app.Name)
		}
		sha := ""
		if app.Status.Sync.Status == "Synced" {
			sha = app.Status.Sync.Revision
		}
		var ltt *metav1.Time
		if app.Status.Health.LastTransitionTime != nil {
			t := *app.Status.Health.LastTransitionTime
			ltt = &t
		}
		sels = append(sels, selected{app: app, entry: v1alpha1.ApplicationsSelected{
			Namespace: app.Namespace, Name: app.Name, Phase: appPhase(app), Sha: sha,
			LastTransitionTime: ltt, Environment: env, ClusterName: app.ClusterName,
		}})
	}
	sort.SliceStable(sels, func(i, j int) bool {
		x, y := sels[i].entry, sels[j].entry
		if ix, iy := idx(x.Environment), idx(y.Environment); ix != iy {
			return ix < iy
		}
		if x.Namespace != y.Namespace {
			return x.Namespace < y.Namespace
		}
		return x.Name < y.Name
	})
	a.Status.ApplicationsSelected = make([]v1alpha1.ApplicationsSelected, 0, len(sels))
	byBranch := map[string][]*clusters.Application{}
	for _, s := range sels {
		a.Status.ApplicationsSelected = append(a.Status.ApplicationsSelected, s.entry)
		byBranch[s.entry.Environment] = append(byBranch[s.entry.Environment], s.app)
	}
	// ACS-17
	branches := make([]string, 0, len(byBranch))
	for b := range byBranch {
		branches = append(branches, b)
	}
	sort.Strings(branches)
	heads, err := r.branchHeads(ctx, a, ps, branches)
	if err != nil {
		return 0, fmt.Errorf("failed to get branch heads: %w", err)
	}
	// ACS-18
	now := time.Now()
	var maxWait time.Duration
	for _, b := range branches {
		h := heads[b]
		group := byBranch[b]
		healthy, degraded, pending := 0, 0, 0
		var latest *time.Time
		for _, app := range group {
			switch {
			case app.Status.Sync.Revision != h:
				pending++
			case appPhase(app) == v1alpha1.PhaseSuccess:
				healthy++
			case appPhase(app) == v1alpha1.PhaseFailure:
				degraded++
			default:
				pending++
			}
			if lt := app.Status.Health.LastTransitionTime; lt != nil {
				t := lt.Time
				if latest == nil || t.After(*latest) {
					latest = &t
				}
			}
		}
		n := len(group)
		var phase, desc string
		switch {
		case healthy == n:
			phase, desc = v1alpha1.PhaseSuccess, fmt.Sprintf("%d/%d apps are healthy", healthy, n)
		case degraded == n:
			phase, desc = v1alpha1.PhaseFailure, fmt.Sprintf("%d/%d apps are degraded", degraded, n)
		default:
			phase = v1alpha1.PhasePending
			desc = fmt.Sprintf("Waiting for apps to be healthy (%d healthy, %d degraded, %d pending)", healthy, degraded, pending)
		}
		if latest != nil {
			tp := latest.Add(time.Second - time.Nanosecond)
			if since := now.Sub(tp); since < 5*time.Second {
				phase = v1alpha1.PhasePending
				if w := 5*time.Second - since; w > maxWait {
					maxWait = w
				}
			}
		}
		u, err := renderURL(a, b)
		if err != nil {
			return 0, err
		}
		existing, err := ev.Existing(ctx, b)
		if err != nil {
			return 0, fmt.Errorf("failed to get CommitStatus for branch %q: %w", b, err)
		}
		if _, err := ev.Write(ctx, gates.Child{
			Branch:      b,
			Key:         key,
			Name:        key + "/" + b,
			GitRepo:     ps.Spec.RepositoryReference.Name,
			Sha:         h,
			Phase:       phase,
			Description: desc,
			URL:         u,
			PublishTo:   gates.CopyPublishTo(a.Spec.PublishTo),
		}); err != nil {
			return 0, err
		}
		old := ""
		if existing != nil {
			old = existing.Spec.Phase
		}
		gates.PhaseChanged(r.rt, a, key, b, old, phase)
	}
	// ACS-19
	if err := ev.DeleteOrphans(ctx); err != nil {
		return 0, err
	}
	if err := ev.DeleteLegacyOwned(ctx, defaultKey); err != nil {
		return 0, err
	}
	return maxWait, nil
}
