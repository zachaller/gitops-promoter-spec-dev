package changetransferpolicy

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/git"
)

// racsFor lists the RACs for C (Terms): not Terminating, selecting C by CTP name.
func (e *evaluation) racsFor(ctx context.Context) ([]v1alpha1.RestoreActiveCommit, error) {
	list := &v1alpha1.RestoreActiveCommitList{}
	if err := e.r.rt.Client.List(ctx, list, client.InNamespace(e.c.Namespace)); err != nil {
		return nil, err
	}
	var out []v1alpha1.RestoreActiveCommit
	for _, rac := range list.Items {
		if rac.DeletionTimestamp != nil || rac.Spec.PromotionStrategyRef.Name == "" || rac.Spec.Branch == "" {
			continue
		}
		if core.CTPName(rac.Spec.PromotionStrategyRef.Name, rac.Spec.Branch) == e.c.Name {
			out = append(out, rac)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func isUnknownCommit(err error) bool {
	if errors.Is(err, git.ErrUnknownCommit) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "Not a valid object name") || strings.Contains(s, "Not a valid commit name") ||
		strings.Contains(s, "not our ref")
}

// restoreHandling implements CTP-35, CTP-36 and CTP-37.
func (e *evaluation) restoreHandling(ctx context.Context) error {
	rt := e.r.rt
	c := e.c
	T := c.Status.Active.Hydrated.Sha
	racs, err := e.racsFor(ctx)
	if err != nil {
		return fmt.Errorf("failed to delete superseded RestoreActiveCommits: %w", err)
	}

	// CTP-35
	if T != "" {
		kept := racs[:0:0]
		for i := range racs {
			rac := &racs[i]
			R := rac.Status.ActiveSha
			if R == "" || R == T {
				kept = append(kept, *rac)
				continue
			}
			anc, err := e.repo.IsAncestor(ctx, R, T)
			if err != nil {
				if isUnknownCommit(err) {
					kept = append(kept, *rac)
					continue
				}
				return fmt.Errorf("failed to delete superseded RestoreActiveCommits: %w", err)
			}
			if !anc {
				kept = append(kept, *rac)
				continue
			}
			rt.Events.Event(c, "Normal", "RestoreSuperseded", "Deleting",
				fmt.Sprintf("Deleted RestoreActiveCommit %s; its restore %s is behind active tip %s", rac.Name, R, T))
			if err := rt.Client.Delete(ctx, rac, client.Preconditions{UID: &rac.UID}); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("failed to delete superseded RestoreActiveCommits: %w", err)
			}
		}
		racs = kept
	}

	// Restore state of T (RAC-40), used by CTP-36, CTP-37, CTP-46 and CTP-55.
	if T != "" {
		st, err := e.repo.GetRestoreState(ctx, T, c.Spec.ActivePath)
		if err != nil {
			return fmt.Errorf("failed to evaluate revert gate: %w", err)
		}
		e.restore = st
	}

	// CTP-36
	if T != "" && len(racs) == 0 && e.restore.IsRestore && !e.restore.Unblocked && e.restore.RestoredFrom != "" {
		if psName := owningPSName(c); psName != "" {
			if err := e.adoptRestore(ctx, psName, T); err != nil {
				return fmt.Errorf("failed to adopt restore tip as RestoreActiveCommit: %w", err)
			}
		}
	}

	// CTP-37
	for _, rac := range racs {
		if rac.Status.RestoredFrom != rac.Spec.Sha {
			e.restorePending = true
		}
	}
	return nil
}

func (e *evaluation) adoptRestore(ctx context.Context, psName, T string) error {
	rt := e.r.rt
	c := e.c
	ps, err := e.owningPS(ctx)
	if err != nil {
		return err
	}
	F := e.restore.RestoredFrom
	rac := &v1alpha1.RestoreActiveCommit{
		ObjectMeta: metav1.ObjectMeta{
			Name:      core.SafeName(c.Name + "-restore-" + F),
			Namespace: c.Namespace,
			Labels: rt.WithInstanceLabel(map[string]string{
				core.LabelPromotionStrategy:    core.SafeLabel(ps.Name),
				core.LabelChangeTransferPolicy: core.SafeLabel(c.Name),
				core.LabelEnvironment:          core.SafeLabel(c.Spec.ActiveBranch),
			}),
		},
		Spec: v1alpha1.RestoreActiveCommitSpec{
			PromotionStrategyRef: v1alpha1.ObjectReference{Name: ps.Name},
			Branch:               c.Spec.ActiveBranch,
			Sha:                  F,
		},
	}
	if err := rt.Client.Create(ctx, rac); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return err
	}
	rt.Events.Event(c, "Normal", "RestoreAdopted", "Adopting",
		fmt.Sprintf("Created RestoreActiveCommit %s for restore of %s at tip %s", rac.Name, F, T))
	_ = psName
	return nil
}
