package changetransferpolicy

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
)

const branchHint = " (this branch may not exist yet - check if your hydrator is running and has processed this branch)"

// computeState implements CTP-20 to CTP-28. Fields are stored into e.c.Status as soon as they are computed
// (CTP-19c).
func (e *evaluation) computeState(ctx context.Context) error {
	c := e.c
	repo := e.repo
	P, A := c.Spec.ProposedBranch, c.Spec.ActiveBranch

	// CTP-20
	pSha, err := repo.BranchTip(ctx, P)
	if err != nil {
		msg := fmt.Sprintf("failed to get SHAs for proposed branch %s: %s", core.Quote(P), err.Error())
		if strings.Contains(err.Error(), "couldn't find remote ref") {
			msg += branchHint
		}
		return wrapText(msg, err)
	}
	aSha, err := repo.BranchTip(ctx, A)
	if err != nil {
		return fmt.Errorf("failed to get SHAs for active branch %s: %w", core.Quote(A), err)
	}
	e.pSha, e.aSha = pSha, aSha

	// CTP-21
	active, proposed, err := e.commitMetadata(ctx, pSha, aSha)
	if err != nil {
		return fmt.Errorf("failed to set commit metadata: %w", err)
	}
	c.Status.Active.Dry = active.Dry
	c.Status.Active.Hydrated = active.Hydrated
	c.Status.Active.Note = nil
	c.Status.Proposed.Dry = proposed.Dry
	c.Status.Proposed.Hydrated = proposed.Hydrated
	c.Status.Proposed.Note = proposed.Note

	// CTP-22
	if c.Status.Proposed.Dry.Sha == "" && pSha != aSha {
		mp := MetadataPath(c.Spec.ActivePath)
		e.r.rt.Events.Event(c, "Warning", "MissingProposedHydratorMetadata", "EvaluatingPromotion",
			fmt.Sprintf("Proposed branch %s has hydrated commit %s but no dry SHA from %s", core.Quote(P), pSha, core.Quote(mp)))
		msg := fmt.Sprintf("proposed branch %s has hydrated commit %s but no dry SHA from %s on that commit", core.Quote(P), pSha, core.Quote(mp))
		if c.Spec.ActivePath != "" {
			msg += fmt.Sprintf("; ensure the hydrator writes hydrator.metadata under activePath %s", core.Quote(c.Spec.ActivePath))
		}
		if c.Status.Proposed.Note != nil && c.Status.Proposed.Note.DrySha != "" {
			msg += fmt.Sprintf(" (git note reports dry SHA %s, confirming hydration ran)", c.Status.Proposed.Note.DrySha)
		}
		return fmt.Errorf("%s", msg)
	}

	// CTP-25, CTP-26
	activeList, activeErr, err := e.commitStatuses(ctx, c.Spec.ActiveCommitStatuses, c.Status.Active.Hydrated.Sha)
	if err != nil {
		return err
	}
	c.Status.Active.CommitStatuses = activeList
	if activeErr != "" {
		e.r.rt.Events.Event(c, "Warning", "TooManyMatchingSha", "EvaluatingPromotion",
			"There are too many matching SHAs for the active commit status")
		return fmt.Errorf("failed to set active commit status state: %s", activeErr)
	}
	proposedList, proposedErr, err := e.commitStatuses(ctx, c.Spec.ProposedCommitStatuses, c.Status.Proposed.Hydrated.Sha)
	if err != nil {
		return err
	}
	c.Status.Proposed.CommitStatuses = proposedList
	if proposedErr != "" {
		e.r.rt.Events.Event(c, "Warning", "TooManyMatchingSha", "EvaluatingPromotion",
			"There are too many matching SHAs for the proposed commit status")
		return fmt.Errorf("failed to set proposed commit status state: %s", proposedErr)
	}

	// CTP-28
	return e.pullRequestStatus(ctx)
}

type wrappedText struct {
	msg   string
	cause error
}

func (w *wrappedText) Error() string { return w.msg }
func (w *wrappedText) Unwrap() error { return w.cause }

func wrapText(msg string, cause error) error { return &wrappedText{msg: msg, cause: cause} }

// commitMetadata computes the dry, hydrated and note fields of CTP-21.
func (e *evaluation) commitMetadata(ctx context.Context, pSha, aSha string) (active, proposed v1alpha1.CommitBranchState, err error) {
	repo := e.repo
	ap := e.c.Spec.ActivePath

	dry, found, err := repo.DryMetadata(ctx, aSha, ap)
	if err != nil {
		return active, proposed, fmt.Errorf("failed to get commit metadata for hydrated SHA %s: %w", core.Quote(aSha), err)
	}
	if found && dry != nil {
		active.Dry = *dry
	}
	// The original names the active SHA here too (change-transfer-policy.md Notes, "Misleading error text").
	dry, found, err = repo.DryMetadata(ctx, pSha, ap)
	if err != nil {
		return active, proposed, fmt.Errorf("failed to get commit metadata for hydrated SHA %s: %w", core.Quote(aSha), err)
	}
	if found && dry != nil {
		proposed.Dry = *dry
	}

	h, err := repo.CommitMetadata(ctx, aSha)
	if err != nil {
		return active, proposed, fmt.Errorf("failed to get commit metadata for hydrated SHA %s: %w", core.Quote(aSha), err)
	}
	active.Hydrated = hydrated(h)
	active.Hydrated.Body = StripPromoterTrailers(active.Hydrated.Body)

	h, err = repo.CommitMetadata(ctx, pSha)
	if err != nil {
		return active, proposed, fmt.Errorf("failed to get commit metadata for hydrated SHA %s: %w", core.Quote(pSha), err)
	}
	proposed.Hydrated = hydrated(h)

	note, err := repo.HydratorNote(ctx, pSha, proposed.Dry.Sha)
	if err != nil {
		return active, proposed, fmt.Errorf("failed to get hydrator note for hydrated SHA %s: %w", core.Quote(pSha), err)
	}
	if note != nil && note.DrySha != "" {
		proposed.Note = &v1alpha1.HydratorMetadata{DrySha: note.DrySha}
	}
	return active, proposed, nil
}

func hydrated(h *v1alpha1.CommitShaState) v1alpha1.CommitShaState {
	if h == nil {
		return v1alpha1.CommitShaState{}
	}
	return v1alpha1.CommitShaState{Sha: h.Sha, CommitTime: h.CommitTime, Author: h.Author, Subject: h.Subject, Body: h.Body}
}

// commitStatuses implements CTP-25 for one side. tooMany is the <msg> of CTP-26 for the last offending key.
func (e *evaluation) commitStatuses(ctx context.Context, sels []v1alpha1.CommitStatusSelector, sha string) ([]v1alpha1.ChangeRequestPolicyCommitStatusPhase, string, error) {
	if len(sels) == 0 {
		return nil, "", nil
	}
	out := make([]v1alpha1.ChangeRequestPolicyCommitStatusPhase, 0, len(sels))
	tooMany := ""
	for _, s := range sels {
		list := &v1alpha1.CommitStatusList{}
		if err := e.r.rt.Client.List(ctx, list, client.MatchingLabels{core.LabelCommitStatus: s.Key}); err != nil {
			return nil, "", fmt.Errorf("failed to list CommitStatuses for key %s: %w", core.Quote(s.Key), err)
		}
		items := list.Items
		sort.Slice(items, func(i, j int) bool {
			if items[i].Namespace != items[j].Namespace {
				return items[i].Namespace < items[j].Namespace
			}
			return items[i].Name < items[j].Name
		})
		var matches []*v1alpha1.CommitStatus
		for i := range items {
			if items[i].Labels[core.LabelCommitStatus] == s.Key && items[i].Spec.Sha == sha && sha != "" {
				matches = append(matches, &items[i])
			}
		}
		switch len(matches) {
		case 0:
			out = append(out, v1alpha1.ChangeRequestPolicyCommitStatusPhase{Key: s.Key, Phase: v1alpha1.PhasePending,
				Description: "Waiting for status to be reported"})
		case 1:
			m := matches[0]
			phase := m.Spec.Phase
			if phase == "" {
				phase = v1alpha1.PhasePending
			}
			out = append(out, v1alpha1.ChangeRequestPolicyCommitStatusPhase{Key: s.Key, Phase: phase, Url: m.Spec.Url,
				Description: m.Spec.Description})
		default:
			out = append(out, v1alpha1.ChangeRequestPolicyCommitStatusPhase{Key: s.Key, Phase: v1alpha1.PhasePending})
			names := make([]string, 0, 2)
			for i, m := range matches {
				if i >= 2 {
					break
				}
				names = append(names, m.Namespace+"/"+m.Name)
			}
			msg := fmt.Sprintf("there are too many matching SHAs for the '%s' commit status: %s", s.Key, strings.Join(names, ", "))
			if len(matches) > 2 {
				msg += fmt.Sprintf(", and %d more...", len(matches)-2)
			}
			tooMany = msg
		}
	}
	return out, tooMany, nil
}

// pullRequestStatus implements CTP-28.
func (e *evaluation) pullRequestStatus(ctx context.Context) error {
	c := e.c
	prs, err := e.r.listPRs(ctx, c)
	if err != nil {
		return fmt.Errorf("failed to set pull request status state: %w", err)
	}
	switch {
	case len(prs) == 0:
		return nil
	case len(prs) > 1:
		return fmt.Errorf("failed to set pull request status state: %w", tooManyPRs(prs))
	}
	pr := &prs[0]
	if pr.Status.ID == "" && pr.Status.State == "" {
		c.Status.PullRequest = nil
		return nil
	}
	if c.Status.PullRequest == nil {
		c.Status.PullRequest = &v1alpha1.PullRequestCommonStatus{}
	}
	sp := c.Status.PullRequest
	sp.ID = pr.Status.ID
	sp.State = pr.Status.State
	sp.PRCreationTime = pr.Status.PRCreationTime
	sp.Url = pr.Status.Url
	sp.MergedTargetSha = pr.Status.MergedTargetSha
	if pr.DeletionTimestamp != nil && controllerutil.ContainsFinalizer(pr, core.FinalizerCTPOnPullRequest) && finalized(pr) {
		e.requeueSoon(100 * time.Millisecond) // right after this evaluation's status write
	}
	return nil
}

// lifecycleEvents implements CTP-61.
func (e *evaluation) lifecycleEvents() {
	prev, cur := e.orig.Status, e.c.Status
	A := e.c.Spec.ActiveBranch
	pending := func(s v1alpha1.ChangeTransferPolicyStatus) bool {
		return s.Proposed.Dry.Sha != "" && s.Proposed.Dry.Sha != s.Active.Dry.Sha
	}
	isNew := pending(cur) && (!pending(prev) || prev.Proposed.Dry.Sha != cur.Proposed.Dry.Sha)
	ev := e.r.rt.Events
	if isNew {
		ev.Event(e.c, "Normal", "PromotionStarted", "Promoting",
			fmt.Sprintf("Promotion of dry sha %s to environment branch %s started (current active dry sha %s)",
				cur.Proposed.Dry.Sha, A, cur.Active.Dry.Sha))
	}
	if pending(cur) {
		prevPhase := map[string]string{}
		for _, s := range prev.Proposed.CommitStatuses {
			if _, ok := prevPhase[s.Key]; !ok {
				prevPhase[s.Key] = s.Phase
			}
		}
		for _, s := range cur.Proposed.CommitStatuses {
			if s.Phase == v1alpha1.PhaseSuccess {
				continue
			}
			if !isNew && prevPhase[s.Key] == s.Phase {
				continue
			}
			t := "Normal"
			if s.Phase == v1alpha1.PhaseFailure {
				t = "Warning"
			}
			ev.Event(e.c, t, "PromotionBlocked", "Promoting",
				fmt.Sprintf("Promotion of dry sha %s to environment branch %s is blocked: commit status %s is %s",
					cur.Proposed.Dry.Sha, A, core.Quote(s.Key), s.Phase))
		}
	}
	if prev.Active.Dry.Sha != "" && cur.Active.Dry.Sha != "" && prev.Active.Dry.Sha != cur.Active.Dry.Sha {
		ev.Event(e.c, "Normal", "PromotionCompleted", "Promoting",
			fmt.Sprintf("Environment branch %s promoted to dry sha %s (previously %s)", A, cur.Active.Dry.Sha, prev.Active.Dry.Sha))
	}
}
