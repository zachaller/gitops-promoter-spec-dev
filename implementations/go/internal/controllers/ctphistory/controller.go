// Package ctphistory is the ChangeTransferPolicyHistory controller (change-transfer-policy-history.md), owned by module M2.
package ctphistory

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/changetransferpolicy"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/git"
)

const maxHistory = 20

type reconciler struct{ rt *core.Runtime }

// Setup registers the ChangeTransferPolicyHistory controller with rt.Mgr.
func Setup(rt *core.Runtime) error {
	r := &reconciler{rt: rt}
	return ctrl.NewControllerManagedBy(rt.Mgr).
		Named("changetransferpolicyhistory").
		// CTPH-20
		For(&v1alpha1.ChangeTransferPolicyHistory{}, builder.WithPredicates(predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
					!maps.Equal(e.ObjectOld.GetAnnotations(), e.ObjectNew.GetAnnotations())
			},
			DeleteFunc: func(event.DeleteEvent) bool { return false },
		})).
		// CTPH-21
		Watches(&v1alpha1.ChangeTransferPolicy{}, handler.Funcs{
			UpdateFunc: func(_ context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				o, ok1 := e.ObjectOld.(*v1alpha1.ChangeTransferPolicy)
				n, ok2 := e.ObjectNew.(*v1alpha1.ChangeTransferPolicy)
				if !ok1 || !ok2 {
					return
				}
				if o.Status.Active.Hydrated.Sha != n.Status.Active.Hydrated.Sha || prChanged(o.Status.PullRequest, n.Status.PullRequest) {
					q.Add(reconcile.Request{NamespacedName: types.NamespacedName{Namespace: n.Namespace, Name: core.HistoryName(n.Name)}})
				}
			},
		}).
		// CTPH-22
		Watches(&v1alpha1.RestoreActiveCommit{}, handler.Funcs{
			DeleteFunc: func(_ context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				if rac, ok := e.Object.(*v1alpha1.RestoreActiveCommit); ok {
					addRAC(rac, q)
				}
			},
			UpdateFunc: func(_ context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				o, ok1 := e.ObjectOld.(*v1alpha1.RestoreActiveCommit)
				n, ok2 := e.ObjectNew.(*v1alpha1.RestoreActiveCommit)
				if ok1 && ok2 && (o.Status.RestoredFrom != n.Status.RestoredFrom || (o.DeletionTimestamp == nil) != (n.DeletionTimestamp == nil)) {
					addRAC(n, q)
				}
			},
		}).
		// CTPH-23
		WatchesRawSource(rt.Trigger(core.KindChangeTransferPolicyHistory).Source()).
		WithOptions(rt.ControllerOptions(core.SectionChangeTransferPolicyHistory)).
		Complete(r)
}

func addRAC(rac *v1alpha1.RestoreActiveCommit, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if rac.Spec.PromotionStrategyRef.Name == "" || rac.Spec.Branch == "" {
		return
	}
	ctp := core.CTPName(rac.Spec.PromotionStrategyRef.Name, rac.Spec.Branch)
	q.Add(reconcile.Request{NamespacedName: types.NamespacedName{Namespace: rac.Namespace, Name: core.HistoryName(ctp)}})
}

func prChanged(a, b *v1alpha1.PullRequestCommonStatus) bool {
	if (a == nil) != (b == nil) {
		return true
	}
	if a == nil {
		return false
	}
	return a.ID != b.ID || a.State != b.State || a.MergedTargetSha != b.MergedTargetSha
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	h := &v1alpha1.ChangeTransferPolicyHistory{}
	if err := changetransferpolicy.GetFresh(ctx, r.rt, req.NamespacedName, h); err != nil {
		if apierrors.IsNotFound(err) { // CTPH-1
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	orig := h.DeepCopy()
	d, err := r.evaluate(ctx, h)
	if err != nil {
		h.Status.History = orig.Status.History // CTPH-8
	}
	if werr := r.rt.WriteStatus(ctx, orig, h, err, nil); werr != nil {
		return ctrl.Result{}, werr
	}
	return ctrl.Result{RequeueAfter: d}, nil
}

func (r *reconciler) evaluate(ctx context.Context, h *v1alpha1.ChangeTransferPolicyHistory) (time.Duration, error) {
	// CTPH-2
	if err := r.rt.CheckInstanceID(ctx); err != nil {
		return 0, err
	}
	// CTPH-3
	d, err := r.rt.RequeueDuration(ctx, core.SectionChangeTransferPolicyHistory)
	if err != nil {
		return 0, err
	}
	// CTPH-4
	repo, _, err := changetransferpolicy.OpenRepo(ctx, r.rt, h.Namespace, h.Spec.RepositoryReference.Name, "ctph/"+h.Namespace+"/"+h.Name, "")
	if err != nil {
		return 0, err
	}
	defer repo.Close()
	A := h.Spec.ActiveBranch
	// CTPH-5
	tip, err := repo.BranchTip(ctx, A)
	if err != nil {
		return 0, fmt.Errorf("failed to get SHA for active branch %s: %w", core.Quote(A), err)
	}
	// CTPH-6 is an optimisation; we always rebuild (allowed by the spec).
	// CTPH-7
	hist, err := r.build(ctx, repo, h, tip)
	if err != nil {
		return 0, fmt.Errorf("failed to calculate history for active branch %s: %w", core.Quote(A), err)
	}
	h.Status.History = hist
	return d, nil
}

// build implements CTPH-10 to CTPH-14.
func (r *reconciler) build(ctx context.Context, repo *git.Repo, h *v1alpha1.ChangeTransferPolicyHistory, tip string) ([]v1alpha1.History, error) {
	A := h.Spec.ActiveBranch
	if _, err := repo.FetchNotes(ctx); err != nil {
		return nil, fmt.Errorf("failed to fetch git notes: %w", err)
	}
	commits, err := repo.FirstParentLog(ctx, tip, maxHistory)
	if err != nil {
		return nil, fmt.Errorf("failed to get rev-list commit history for active branch %s: %w", core.Quote(A), err)
	}
	if len(commits) > maxHistory {
		commits = commits[:maxHistory]
	}
	// CTPH-11
	trailers := make([]map[string][]string, len(commits))
	ok := make([]bool, len(commits))
	for i, c := range commits {
		t, err := repo.HistoryOrTrailers(ctx, c.SHA)
		if err != nil {
			continue
		}
		trailers[i], ok[i] = t, true
	}
	// CTPH-12
	snapshots := map[string]map[string][]string{}
	for i := range commits {
		if !ok[i] {
			continue
		}
		t := trailers[i]
		if len(t[git.TrailerRestoredFrom]) > 0 {
			continue
		}
		x := git.First(t, git.TrailerShaHydratedActive)
		if x == "" {
			continue
		}
		if _, done := snapshots[x]; !done {
			snapshots[x] = t
		}
	}
	// CTPH-13
	out := []v1alpha1.History{}
	for i, c := range commits {
		if !ok[i] {
			continue
		}
		out = append(out, r.entry(ctx, repo, h, c.SHA, trailers[i], snapshots[c.SHA]))
	}
	return out, nil
}

func hydrated(m *v1alpha1.CommitShaState) v1alpha1.CommitShaState {
	if m == nil {
		return v1alpha1.CommitShaState{}
	}
	return v1alpha1.CommitShaState{Sha: m.Sha, CommitTime: m.CommitTime, Author: m.Author, Subject: m.Subject, Body: m.Body}
}

func isHTTP(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

func parseTime(s string) *metav1.Time {
	if s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil
	}
	mt := metav1.NewTime(t)
	return &mt
}

// entry implements CTPH-14.
func (r *reconciler) entry(ctx context.Context, repo *git.Repo, h *v1alpha1.ChangeTransferPolicyHistory, sha string, t, snapshot map[string][]string) v1alpha1.History {
	v := func(k string) string { return git.First(t, k) }
	var e v1alpha1.History
	if m, err := repo.CommitMetadata(ctx, sha); err == nil {
		e.Active.Hydrated = hydrated(m)
		e.Active.Hydrated.Body = changetransferpolicy.StripPromoterTrailers(e.Active.Hydrated.Body)
	}
	if d, found, err := repo.DryMetadata(ctx, sha, h.Spec.ActivePath); err == nil && found && d != nil {
		e.Active.Dry = *d
	}
	if snapshot != nil {
		e.Active.CommitStatuses = commitStatuses(snapshot, "Commit-status-active-")
	}
	if ps := v(git.TrailerShaHydratedProposed); ps != "" {
		if m, err := repo.CommitMetadata(ctx, ps); err == nil {
			e.Proposed.Hydrated = hydrated(m)
		}
	}
	e.Proposed.CommitStatuses = commitStatuses(t, "Commit-status-proposed-")
	pr := &v1alpha1.PullRequestCommonStatus{ID: v(git.TrailerPullRequestID), MergedTargetSha: sha}
	if u := v(git.TrailerPullRequestURL); isHTTP(u) {
		pr.Url = u
	}
	if tm := parseTime(v(git.TrailerPullRequestCreationTime)); tm != nil {
		pr.PRCreationTime = *tm
	}
	if tm := parseTime(v(git.TrailerPullRequestMergeTime)); tm != nil {
		pr.PRMergeTime = *tm
	}
	e.PullRequest = pr
	e.MergeCommitSnapshotMismatch = v(git.TrailerSnapshotMismatch) == "true"
	e.RestoredFrom = v(git.TrailerRestoredFrom)
	e.RestoreUnblockedAt = parseTime(v(git.TrailerRestoreUnblockedAt))
	return e
}

// keysUnder implements CTPH-15 (sorted for a stable order).
func keysUnder(t map[string][]string, prefix string) []string {
	seen := map[string]bool{}
	var keys []string
	for k := range t {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		rest := strings.TrimPrefix(k, prefix)
		if rest == "" {
			continue
		}
		i := strings.LastIndex(rest, "-")
		if i < 0 {
			continue
		}
		key := rest[:i]
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

func commitStatuses(t map[string][]string, prefix string) []v1alpha1.ChangeRequestPolicyCommitStatusPhase {
	keys := keysUnder(t, prefix)
	if len(keys) == 0 {
		return nil
	}
	out := make([]v1alpha1.ChangeRequestPolicyCommitStatusPhase, 0, len(keys))
	for _, k := range keys {
		p := prefix + k
		s := v1alpha1.ChangeRequestPolicyCommitStatusPhase{Key: k, Phase: git.First(t, p+"-phase")}
		if u := git.First(t, p+"-url"); u == "" || isHTTP(u) {
			s.Url = u
		}
		if d := git.First(t, p+"-description"); d != "" {
			var str string
			if err := json.Unmarshal([]byte(d), &str); err == nil {
				s.Description = str
			}
		}
		out = append(out, s)
	}
	return out
}
