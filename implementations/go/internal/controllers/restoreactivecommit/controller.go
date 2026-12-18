// Package restoreactivecommit is the RestoreActiveCommit controller (restore-active-commit.md), owned by module M2.
package restoreactivecommit

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/changetransferpolicy"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
)

type reconciler struct{ rt *core.Runtime }

// Setup registers the RestoreActiveCommit controller with rt.Mgr.
func Setup(rt *core.Runtime) error {
	r := &reconciler{rt: rt}
	return ctrl.NewControllerManagedBy(rt.Mgr).
		Named("restoreactivecommit").
		// RAC-60, RAC-63
		For(&v1alpha1.RestoreActiveCommit{}, builder.WithPredicates(predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
					(e.ObjectOld.GetDeletionTimestamp() == nil && e.ObjectNew.GetDeletionTimestamp() != nil)
			},
			DeleteFunc: func(event.DeleteEvent) bool { return false },
		})).
		WatchesRawSource(rt.Trigger(core.KindRestoreActiveCommit).Source()).
		WithOptions(rt.ControllerOptions(core.SectionRestoreActiveCommit)).
		Complete(r)
}

func blocks(r *v1alpha1.RestoreActiveCommit) bool {
	return r.Spec.BlockEnvironment == nil || *r.Spec.BlockEnvironment
}

func restored(r *v1alpha1.RestoreActiveCommit) bool {
	return r.Status.RestoredFrom == r.Spec.Sha
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	rac := &v1alpha1.RestoreActiveCommit{}
	if err := changetransferpolicy.GetFresh(ctx, r.rt, req.NamespacedName, rac); err != nil {
		if apierrors.IsNotFound(err) { // RAC-1
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	// RAC-3
	if rac.DeletionTimestamp != nil {
		if !controllerutil.ContainsFinalizer(rac, core.FinalizerRestoreActiveCommit) {
			return ctrl.Result{}, nil
		}
		if !blocks(rac) {
			if err := r.unblock(ctx, rac); err != nil {
				return ctrl.Result{}, err
			}
		}
		if err := r.rt.RemoveFinalizer(ctx, rac, core.FinalizerRestoreActiveCommit); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to remove finalizer: %w", err)
		}
		return ctrl.Result{}, nil
	}
	orig := rac.DeepCopy()
	// RAC-2
	if !controllerutil.ContainsFinalizer(rac, core.FinalizerRestoreActiveCommit) {
		if err := r.rt.AddFinalizer(ctx, rac, core.FinalizerRestoreActiveCommit); err != nil {
			if apierrors.IsNotFound(err) {
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, r.rt.WriteStatus(ctx, orig, orig.DeepCopy(), fmt.Errorf("failed to add finalizer: %w", err), nil)
		}
	}
	periodic, err := r.evaluate(ctx, rac)
	var res ctrl.Result
	if err == nil && periodic {
		d, derr := r.rt.RequeueDuration(ctx, core.SectionRestoreActiveCommit)
		if derr != nil {
			err = fmt.Errorf("failed to get requeue duration for RestoreActiveCommit: %w", derr)
		} else {
			res.RequeueAfter = d
		}
	}
	// RAC-9
	if werr := r.rt.WriteStatus(ctx, orig, rac, err, nil); werr != nil {
		return ctrl.Result{}, werr
	}
	return res, nil
}

// evaluate implements RAC-4 to RAC-8; periodic reports whether RAC-61's periodic evaluation applies.
func (r *reconciler) evaluate(ctx context.Context, rac *v1alpha1.RestoreActiveCommit) (periodic bool, err error) {
	rt := r.rt
	// RAC-4
	if err := rt.CheckInstanceID(ctx); err != nil {
		return false, err
	}
	// RAC-5
	psName, branch := rac.Spec.PromotionStrategyRef.Name, rac.Spec.Branch
	ps := &v1alpha1.PromotionStrategy{}
	if err := rt.Client.Get(ctx, types.NamespacedName{Namespace: rac.Namespace, Name: psName}, ps); err != nil {
		return false, fmt.Errorf("failed to get PromotionStrategy %s: %w", core.Quote(psName), err)
	}
	found := false
	for _, e := range ps.Spec.Environments {
		if e.Branch == branch {
			found = true
			break
		}
	}
	if !found {
		return false, fmt.Errorf("branch %s is not an environment on PromotionStrategy %s", core.Quote(branch), core.Quote(psName))
	}
	ctpName := core.CTPName(psName, branch)
	ctp := &v1alpha1.ChangeTransferPolicy{}
	if err := rt.Client.Get(ctx, types.NamespacedName{Namespace: rac.Namespace, Name: ctpName}, ctp); err != nil {
		return false, fmt.Errorf("failed to get ChangeTransferPolicy %s for PromotionStrategy %s branch %s: %w",
			core.Quote(ctpName), core.Quote(psName), core.Quote(branch), err)
	}
	// RAC-6
	hasOwner := false
	for _, o := range rac.OwnerReferences {
		if o.UID == ctp.UID {
			hasOwner = true
		}
	}
	if !hasOwner {
		before := rac.DeepCopy()
		t := true
		rac.OwnerReferences = append(rac.OwnerReferences, metav1.OwnerReference{
			APIVersion: "promoter.argoproj.io/v1alpha1", Kind: "ChangeTransferPolicy", Name: ctp.Name, UID: ctp.UID,
			Controller: &t, BlockOwnerDeletion: &t,
		})
		status := rac.Status
		if err := rt.Client.Patch(ctx, rac, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			rac.OwnerReferences = before.OwnerReferences
			return false, fmt.Errorf("failed to set owner reference on RestoreActiveCommit %s: %w", core.Quote(rac.Name), err)
		}
		rac.Status = status
	}
	// RAC-7
	if restored(rac) {
		if blocks(rac) {
			return true, nil
		}
		if err := r.unblock(ctx, rac); err != nil {
			return false, err
		}
		if err := rt.Client.Delete(ctx, rac); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("failed to delete RestoreActiveCommit after blockEnvironment was set false: %w", err)
		}
		return false, nil
	}
	// RAC-8
	A, S := ctp.Spec.ActiveBranch, rac.Spec.Sha
	repo, _, err := changetransferpolicy.OpenRepo(ctx, rt, ctp.Namespace, ctp.Spec.RepositoryReference.Name, "rac/"+rac.Namespace+"/"+rac.Name, "")
	if err != nil {
		return false, err
	}
	defer repo.Close()
	if _, err := repo.FetchNotes(ctx); err != nil {
		return false, fmt.Errorf("failed to restore %s to %s: failed to fetch git notes: %w", core.Quote(A), core.Quote(S), err)
	}
	res, err := repo.Restore(ctx, A, ctp.Spec.ActivePath, S)
	if err != nil {
		if strings.Contains(err.Error(), "carries Promoter-restore-unblocked-at; it cannot be restored again") {
			tip := alreadyReleasedTip(err.Error())
			if tip == "" {
				tip, _ = repo.BranchTip(ctx, A)
			}
			rt.Events.Event(rac, "Normal", "RestoreAlreadyReleased", "Deleting",
				fmt.Sprintf("Deleted RestoreActiveCommit %s; active tip %s already carries Promoter-restore-unblocked-at", rac.Name, tip))
			if err := rt.Client.Delete(ctx, rac); err != nil && !apierrors.IsNotFound(err) {
				return false, fmt.Errorf("failed to delete RestoreActiveCommit for already-unblocked tip %s: %w", core.Quote(tip), err)
			}
			return false, nil
		}
		return false, fmt.Errorf("failed to restore %s to %s: %w", core.Quote(A), core.Quote(S), err)
	}
	rac.Status.ActiveSha = res.ActiveSha
	rac.Status.BlockedDrySha = res.BlockedDrySha
	rac.Status.RestoredFrom = S
	if res.Unchanged {
		rt.Events.Event(rac, "Normal", "AlreadyRestored", "Restoring",
			fmt.Sprintf("%s already matches %s at %s; nothing was written", A, S, res.ActiveSha))
	} else {
		rt.Events.Event(rac, "Normal", "Restored", "Restoring", fmt.Sprintf("Restored %s to %s as %s", A, S, res.ActiveSha))
	}
	return true, nil
}

var tipRe = regexp.MustCompile(`active tip "([^"]*)" already restores`)

func alreadyReleasedTip(msg string) string {
	if m := tipRe.FindStringSubmatch(msg); m != nil {
		return m[1]
	}
	return ""
}

// unblock implements RAC-30.
func (r *reconciler) unblock(ctx context.Context, rac *v1alpha1.RestoreActiveCommit) error {
	rt := r.rt
	if !restored(rac) || rac.Status.ActiveSha == "" {
		return nil
	}
	psName, branch := rac.Spec.PromotionStrategyRef.Name, rac.Spec.Branch
	if psName == "" || branch == "" {
		return fmt.Errorf("failed to resolve ChangeTransferPolicy for unblock: RestoreActiveCommit %s has empty promotionStrategyRef or branch", core.Quote(rac.Name))
	}
	ctpName := core.CTPName(psName, branch)
	ctp := &v1alpha1.ChangeTransferPolicy{}
	if err := rt.Client.Get(ctx, types.NamespacedName{Namespace: rac.Namespace, Name: ctpName}, ctp); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to resolve ChangeTransferPolicy for unblock: failed to get ChangeTransferPolicy %s: %w", core.Quote(ctpName), err)
	}
	repo, _, err := changetransferpolicy.OpenRepo(ctx, rt, ctp.Namespace, ctp.Spec.RepositoryReference.Name, "rac/"+rac.Namespace+"/"+rac.Name, " for unblock")
	if err != nil {
		return err
	}
	defer repo.Close()
	if _, err := repo.FetchNotes(ctx); err != nil {
		return fmt.Errorf("failed to fetch git notes for unblock: %w", err)
	}
	_, _ = repo.BranchTip(ctx, ctp.Spec.ActiveBranch) // bring the restore commit into the local copy
	sha := rac.Status.ActiveSha
	done, err := repo.Unblock(ctx, sha, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("failed to stamp Promoter-restore-unblocked-at on %s: %w", core.Quote(sha), err)
	}
	if done {
		rt.Events.Event(rac, "Normal", "RestoreUnblocked", "Unblocking",
			fmt.Sprintf("Stamped Promoter-restore-unblocked-at on %s so promotion may resume", sha))
	}
	return nil
}
