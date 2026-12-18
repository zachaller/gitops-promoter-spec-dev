package changetransferpolicy

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/git"
)

const cleanupPrefix = "failed to clean up PullRequest finalizers for deleted ChangeTransferPolicy: "

// cleanup implements CTP-2.
func (r *reconciler) cleanup(ctx context.Context, c *v1alpha1.ChangeTransferPolicy) error {
	// 1. the ChangeTransferPolicyHistory
	hname := core.HistoryName(c.Name)
	h := &v1alpha1.ChangeTransferPolicyHistory{}
	if err := r.rt.Client.Get(ctx, types.NamespacedName{Namespace: c.Namespace, Name: hname}, h); err == nil {
		if err := r.rt.Client.Delete(ctx, h); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf(cleanupPrefix+"failed to delete ChangeTransferPolicyHistory %s: %w", core.Quote(hname), err)
		}
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf(cleanupPrefix+"failed to delete ChangeTransferPolicyHistory %s: %w", core.Quote(hname), err)
	}
	// 2. release C's PullRequests
	prs, err := r.listPRs(ctx, c)
	if err != nil {
		return fmt.Errorf(cleanupPrefix+"failed to list PullRequests for ChangeTransferPolicy deletion cleanup: %w", err)
	}
	for i := range prs {
		pr := &prs[i]
		if !controllerutil.ContainsFinalizer(pr, core.FinalizerCTPOnPullRequest) {
			continue
		}
		if err := r.rt.RemoveFinalizer(ctx, pr, core.FinalizerCTPOnPullRequest); err != nil {
			return fmt.Errorf(cleanupPrefix+"failed to remove PullRequest finalizer for %s: %w", core.Quote(pr.Name), err)
		}
	}
	// 3. our own finalizer
	if err := r.rt.RemoveFinalizer(ctx, c, core.FinalizerChangeTransferPolicy); err != nil {
		return fmt.Errorf("failed to remove finalizer: %w", err)
	}
	return nil
}

// finalized is pull-request.md's *Finalized*.
func finalized(pr *v1alpha1.PullRequest) bool {
	s := pr.Status
	return s.ID == "" || s.State == v1alpha1.PullRequestClosed || s.State == v1alpha1.PullRequestUnknown ||
		(s.State == v1alpha1.PullRequestMerged && s.MergedTargetSha != "")
}

// handleDeletingPR implements CTP-30.
func (e *evaluation) handleDeletingPR(ctx context.Context) error {
	r := e.r
	c := e.c
	prs, err := r.listPRs(ctx, c)
	if err != nil {
		return err
	}
	if len(prs) == 0 {
		return nil
	}
	if len(prs) > 1 {
		return tooManyPRs(prs)
	}
	l, err := r.readPRFresh(ctx, c.Namespace, prs[0].Name)
	if err != nil {
		return err
	}
	if l == nil || l.DeletionTimestamp == nil || !controllerutil.ContainsFinalizer(l, core.FinalizerCTPOnPullRequest) {
		return nil
	}
	// 1. history note
	if m := l.Status.MergedTargetSha; l.Status.State == v1alpha1.PullRequestMerged && m != "" {
		if err := e.writeHistoryNote(ctx, l, m); err != nil {
			r.rt.Events.Event(c, "Warning", "PromotionHistoryNoteFailed", "WritingPromotionHistoryNote",
				fmt.Sprintf("Failed to write promotion history note for Pull Request %s: %s", l.Name, err.Error()))
			return fmt.Errorf("failed to write promotion history note for PullRequest %s: %w", core.Quote(l.Name), err)
		}
	}
	// 2. release
	sp := e.orig.Status.PullRequest
	if sp != nil && sp.ID == l.Status.ID && sp.State == l.Status.State && sp.MergedTargetSha == l.Status.MergedTargetSha && finalized(l) {
		if err := r.rt.RemoveFinalizer(ctx, l, core.FinalizerCTPOnPullRequest); err != nil {
			return fmt.Errorf("failed to remove CTP finalizer from PullRequest: %w", err)
		}
	}
	return nil
}

func (e *evaluation) writeHistoryNote(ctx context.Context, l *v1alpha1.PullRequest, m string) error {
	repo := e.repo
	// Make sure the merge commit is in the local copy (it is on the active branch).
	_, _ = repo.BranchTip(ctx, e.c.Spec.ActiveBranch)
	if _, present, err := repo.History(ctx, m); err == nil && present {
		return nil
	}
	res, err := repo.WriteHistoryNote(ctx, m, l.Spec.Commit.Message, e.c.Spec.ActivePath)
	if err != nil {
		return err
	}
	if res.Mismatch {
		if res.OldDry == "" {
			res.OldDry = git.First(git.TrailerMap(git.ParseTrailers(l.Spec.Commit.Message)), git.TrailerShaDryProposed)
		}
		e.r.rt.Events.Event(e.c, "Warning", "PromotionHistoryNoteMergeCommitSnapshotMismatch", "WritingPromotionHistoryNote",
			fmt.Sprintf("Promotion history merge commit snapshot mismatch for Pull Request %s: recorded dry SHA %s but merge commit carries %s; using the merge commit as the source of truth",
				l.Name, core.Quote(res.OldDry), core.Quote(res.NewDry)))
	}
	if res.Written {
		e.r.rt.Trigger(core.KindChangeTransferPolicyHistory).Enqueue(e.c.Namespace, core.HistoryName(e.c.Name))
	}
	return nil
}

var _ = client.Object(nil)
