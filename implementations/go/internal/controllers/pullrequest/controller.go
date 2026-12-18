// Package pullrequest is the PullRequest controller (pull-request.md), owned by module M3.
package pullrequest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/resolve"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/scm"
)

// Values of status.state (pull-request.md "Terms").
const (
	stateOpen           = "open"
	stateMerged         = "merged"
	stateClosed         = "closed"
	stateMergedOrClosed = "merged-or-closed"
	stateUnknown        = "unknown"
)

// newProvider is replaceable in tests.
var newProvider = scm.NewProvider

// Setup registers the PullRequest controller with rt.Mgr.
func Setup(rt *core.Runtime) error {
	r := &reconciler{rt: rt}
	return ctrl.NewControllerManagedBy(rt.Mgr).
		Named("pullrequest").
		For(&v1alpha1.PullRequest{}, builder.WithPredicates(evaluatePredicate())).
		WatchesRawSource(rt.Trigger(core.KindPullRequest).Source()).
		WithOptions(rt.ControllerOptions(core.SectionPullRequest)).
		Complete(r)
}

// evaluatePredicate implements PR-80 items 1 to 6 (item 7 is the trigger source) and PR-84.
func evaluatePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ok1 := e.ObjectOld.(*v1alpha1.PullRequest)
			n, ok2 := e.ObjectNew.(*v1alpha1.PullRequest)
			if !ok1 || !ok2 {
				return true
			}
			return needsEvaluation(o, n)
		},
	}
}

func needsEvaluation(o, n *v1alpha1.PullRequest) bool {
	if o.Generation != n.Generation {
		return true
	}
	if o.DeletionTimestamp == nil && n.DeletionTimestamp != nil {
		return true
	}
	if !isTerminal(o) && isTerminal(n) {
		return true
	}
	if n.DeletionTimestamp != nil {
		if !isFinalized(o) && isFinalized(n) {
			return true
		}
		if len(o.Finalizers) != len(n.Finalizers) {
			return true
		}
	}
	return false
}

// ---- terms -------------------------------------------------------------------------------------------------

func isTerminal(p *v1alpha1.PullRequest) bool {
	if p.Spec.State == stateClosed {
		return true
	}
	switch p.Status.State {
	case stateMerged, stateClosed, stateMergedOrClosed:
		return true
	}
	return false
}

func isFinalized(p *v1alpha1.PullRequest) bool {
	switch {
	case p.Status.ID == "":
		return true
	case p.Status.State == stateClosed || p.Status.State == stateUnknown:
		return true
	case p.Status.State == stateMerged && p.Status.MergedTargetSha != "":
		return true
	}
	return false
}

func isReleased(p *v1alpha1.PullRequest) bool {
	return p.DeletionTimestamp != nil && !slices.Contains(p.Finalizers, core.FinalizerPullRequest)
}

// digest is the *Digest* term: SHA-256 of title, 0x00, description, lower-case hex.
func digest(title, description string) string {
	h := sha256.New()
	h.Write([]byte(title))
	h.Write([]byte{0})
	h.Write([]byte(description))
	return hex.EncodeToString(h.Sum(nil))
}

func isSynced(p *v1alpha1.PullRequest) bool {
	return p.Status.SCMSyncedSpecDigest != "" && p.Status.SCMSyncedSpecDigest == digest(p.Spec.Title, p.Spec.Description)
}

func labelSet(ls []string) map[string]struct{} {
	m := make(map[string]struct{}, len(ls))
	for _, l := range ls {
		m[l] = struct{}{}
	}
	return m
}

func labelSetsEqual(a, b []string) bool {
	sa, sb := labelSet(a), labelSet(b)
	if len(sa) != len(sb) {
		return false
	}
	for k := range sa {
		if _, ok := sb[k]; !ok {
			return false
		}
	}
	return true
}

// specOpen treats an empty spec.state like the CRD default `open`.
func specOpen(p *v1alpha1.PullRequest) bool {
	return p.Spec.State == "" || p.Spec.State == stateOpen
}

// ---- reconciler --------------------------------------------------------------------------------------------

type reconciler struct {
	rt *core.Runtime
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// Read straight from the API server so an evaluation never acts on a status older than the one the previous
	// evaluation wrote (for example a trigger arriving before the cache caught up), which could create a second
	// pull request or misjudge Finalized.
	orig := &v1alpha1.PullRequest{}
	if err := r.rt.API.Get(ctx, req.NamespacedName, orig); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil // PR-4
		}
		return ctrl.Result{}, err
	}
	if !r.rt.Visible(orig) {
		return ctrl.Result{}, nil
	}
	obj := orig.DeepCopy()
	res, err := r.evaluate(ctx, orig, obj)
	if werr := r.rt.WriteStatus(ctx, orig, obj, err, nil); werr != nil {
		return ctrl.Result{}, werr
	}
	return res, nil
}

// evaluate runs PR-4 to PR-29. obj is a copy of orig whose status it fills in; orig is the object as read at
// the start (the Terms are judged on it).
func (r *reconciler) evaluate(ctx context.Context, orig, obj *v1alpha1.PullRequest) (ctrl.Result, error) {
	if err := r.rt.CheckInstanceID(ctx); err != nil {
		return ctrl.Result{}, err
	}
	if orig.DeletionTimestamp != nil {
		return ctrl.Result{}, r.deletionLane(ctx, orig, obj)
	}
	periodic, err := r.liveLane(ctx, orig, obj)
	if err != nil || !periodic {
		return ctrl.Result{}, err
	}
	// PR-81
	d, err := r.rt.RequeueDuration(ctx, core.SectionPullRequest)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get pull request requeue duration: %w", err)
	}
	if d > 0 {
		return ctrl.Result{RequeueAfter: d}, nil
	}
	return ctrl.Result{}, nil
}

// resolveProvider resolves the SCM provider (PR-1 to PR-3, PR-14 when deleting).
func (r *reconciler) resolveProvider(ctx context.Context, p *v1alpha1.PullRequest, deleting bool) (scm.Provider, error) {
	res, err := resolve.Resolve(ctx, r.rt, p.Namespace, p.Spec.RepositoryReference.Name)
	if err != nil {
		if deleting {
			if m, ok := resolve.AsMissing(err); ok {
				if m.Type != "" && m.Name != "" {
					return nil, fmt.Errorf("this PullRequest cannot close its SCM pull request because %s %s is missing - either restore that resource or remove the %s finalizer from this PullRequest and manually close the SCM pull request if it is not already closed",
						m.Type, core.Quote(m.Name), core.FinalizerPullRequest)
				}
				return nil, fmt.Errorf("this PullRequest cannot close its SCM pull request because a required dependency was not found - either restore the missing resource or remove the %s finalizer from this PullRequest and manually close the SCM pull request if it is not already closed",
					core.FinalizerPullRequest)
			}
		}
		return nil, fmt.Errorf("failed to get PullRequest provider: %w", err)
	}
	prov, err := newProvider(ctx, r.rt, res)
	if err != nil {
		return nil, err
	}
	return prov, nil
}

// ---- deletion lane (PR-10 to PR-16) ------------------------------------------------------------------------

func (r *reconciler) deletionLane(ctx context.Context, orig, obj *v1alpha1.PullRequest) error {
	if isReleased(orig) {
		return nil // PR-10
	}
	if isFinalized(orig) { // PR-11
		if err := r.rt.RemoveFinalizer(ctx, obj, core.FinalizerPullRequest); err != nil {
			return fmt.Errorf("failed to remove finalizer: %w", err)
		}
		return nil
	}
	// PR-12
	prov, err := r.resolveProvider(ctx, orig, true)
	if err != nil {
		return err
	}
	id := orig.Status.ID
	got, err := prov.GetPullRequest(ctx, id)
	if err != nil {
		return fmt.Errorf("failed to get pull request: %w", err)
	}
	if got == nil {
		obj.Status.State = stateUnknown
		return nil
	}
	before := orig.Status.State
	switch got.State {
	case scm.StateClosed:
		if before == stateMerged {
			return fmt.Errorf("pull request %s was merged, but the SCM reports it closed", core.Quote(id))
		}
		obj.Status.State = stateClosed
	case scm.StateOpen:
		switch before {
		case stateMerged:
			return fmt.Errorf("pull request %s was merged, but the SCM still reports it open, waiting for the SCM to complete the merge", core.Quote(id))
		case stateMergedOrClosed:
			return fmt.Errorf("pull request %s is open on the SCM, but the open pull request lookup did not find it; refusing to close it, since that would start a create/close loop. This is a bug in the SCM provider or the promoter: please report it. To clear it, close the pull request on the SCM", core.Quote(id))
		}
		if err := prov.ClosePullRequest(ctx, id); err != nil {
			return fmt.Errorf("failed to close pull request: %w", err)
		}
		obj.Status.State = stateClosed
		r.rt.Events.Event(orig, corev1.EventTypeNormal, "PullRequestClosed", "ClosingPullRequest",
			fmt.Sprintf("Pull Request %s closed", orig.Name))
	case scm.StateMerged:
		obj.Status.State = stateMerged
		if obj.Status.MergedTargetSha == "" {
			obj.Status.MergedTargetSha = got.MergedTargetSHA
		}
		if obj.Status.MergedTargetSha == "" {
			return fmt.Errorf("merged pull request %s missing mergedTargetSha after Get", core.Quote(id))
		}
	default:
		return fmt.Errorf("terminating Get returned unexpected pull request state %s for id %s", core.Quote(got.State), core.Quote(id))
	}
	return nil
}

// ---- live lane (PR-20 to PR-29) ----------------------------------------------------------------------------

// liveLane returns periodic=true when the evaluation ended where PR-81 schedules a periodic re-evaluation.
func (r *reconciler) liveLane(ctx context.Context, orig, obj *v1alpha1.PullRequest) (bool, error) {
	// PR-20
	if !slices.Contains(obj.Finalizers, core.FinalizerPullRequest) {
		if err := r.rt.AddFinalizer(ctx, obj, core.FinalizerPullRequest); err != nil {
			return false, fmt.Errorf("failed to add finalizer: %w", err)
		}
	}
	// PR-21
	if isTerminal(orig) {
		if err := r.rt.Client.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("failed to delete PullRequest: %w", err)
		}
		return false, nil
	}
	// PR-22
	if specOpen(orig) && orig.Status.ID != "" && orig.Generation > orig.Status.ObservedGeneration &&
		isSynced(orig) && labelSetsEqual(orig.Spec.Labels, orig.Status.AppliedLabels) {
		return true, nil
	}
	// PR-23
	prov, err := r.resolveProvider(ctx, orig, false)
	if err != nil {
		return false, err
	}
	found, err := prov.FindOpenPullRequest(ctx, orig.Spec.SourceBranch, orig.Spec.TargetBranch)
	if err != nil {
		return false, fmt.Errorf("failed to check for open PR: %w", err)
	}
	readyAtStart := readyAbsentOrTrue(orig)

	if found == nil {
		if orig.Status.ID == "" {
			// PR-24
			id, err := prov.CreatePullRequest(ctx, orig.Spec.Title, orig.Spec.SourceBranch, orig.Spec.TargetBranch, orig.Spec.Description)
			if err != nil {
				msg := stripPrefix(err.Error(), "failed to create pull request: ")
				if readyAtStart {
					r.rt.Events.Event(orig, corev1.EventTypeWarning, "PullRequestCreateFailed", "CreatingPullRequest",
						fmt.Sprintf("Failed to create pull request %s on SCM: %s", orig.Name, msg))
				}
				return false, fmt.Errorf("failed to create pull request: %s", msg)
			}
			obj.Status.ID = id
			obj.Status.State = stateOpen
			obj.Status.PRCreationTime = metav1.NewTime(time.Now().UTC().Truncate(time.Second))
			obj.Status.Url = prov.PullRequestURL(id)
			obj.Status.SCMSyncedSpecDigest = digest(orig.Spec.Title, orig.Spec.Description)
			return true, nil
		}
		// PR-25
		r.rt.Events.Event(orig, corev1.EventTypeWarning, "PullRequestExternallyMergedOrClosed", "SyncingPullRequestState",
			fmt.Sprintf("Pull Request %s (provider ID %s) was merged or closed directly on the SCM", orig.Name, orig.Status.ID))
		obj.Status.State = stateMergedOrClosed
		return true, nil
	}

	// PR-26
	obj.Status.ID = found.ID
	obj.Status.State = stateOpen
	if !found.CreatedAt.IsZero() {
		obj.Status.PRCreationTime = metav1.NewTime(found.CreatedAt.UTC())
	}
	if found.LabelsReported {
		obj.Status.AppliedLabels = refreshLabels(orig.Spec.Labels, obj.Status.AppliedLabels, found.Labels) // PR-40
	}
	obj.Status.Url = prov.PullRequestURL(found.ID)

	if orig.Spec.State == stateMerged {
		return true, r.merge(ctx, prov, orig, obj, readyAtStart) // PR-27
	}
	if !isSynced(obj) { // PR-28 (an adopted pull request has an empty digest)
		if err := prov.UpdatePullRequest(ctx, found.ID, orig.Spec.Title, orig.Spec.Description); err != nil {
			return false, fmt.Errorf("failed to update pull request: %s", stripPrefix(err.Error(), "failed to update pull request: "))
		}
		obj.Status.SCMSyncedSpecDigest = digest(orig.Spec.Title, orig.Spec.Description)
		r.rt.Events.Event(orig, corev1.EventTypeNormal, "PullRequestUpdated", "UpdatingPullRequest",
			fmt.Sprintf("Pull Request %s updated", orig.Name))
	}
	if !labelSetsEqual(orig.Spec.Labels, obj.Status.AppliedLabels) { // PR-41
		if err := syncLabels(ctx, prov, found.ID, orig.Spec.Labels, obj); err != nil {
			return false, err
		}
	}
	return true, nil
}

func readyAbsentOrTrue(p *v1alpha1.PullRequest) bool {
	c := meta.FindStatusCondition(p.Status.Conditions, core.ConditionReady)
	return c == nil || c.Status == metav1.ConditionTrue
}

// stripPrefix removes a caller prefix an SCM error might already carry, so it appears exactly once (SCM-11).
func stripPrefix(s, prefix string) string {
	for strings.HasPrefix(s, prefix) {
		s = strings.TrimPrefix(s, prefix)
	}
	return s
}

// merge is PR-27 (with PR-30).
func (r *reconciler) merge(ctx context.Context, prov scm.Provider, orig, obj *v1alpha1.PullRequest, readyAtStart bool) error {
	msg, err := mergeMessage(ctx, orig.Spec.Commit.Message, time.Now())
	if err != nil {
		return fmt.Errorf("failed to merge pull request: failed to add trailer to commit message: %w", err)
	}
	sha, err := prov.MergePullRequest(ctx, obj.Status.ID, msg, orig.Spec.MergeSha)
	if err != nil {
		e := stripPrefix(err.Error(), "failed to merge pull request: ")
		if readyAtStart {
			r.rt.Events.Event(orig, corev1.EventTypeWarning, "PullRequestMergeFailed", "MergingPullRequest",
				fmt.Sprintf("Failed to merge pull request %s on SCM: %s", orig.Name, e))
		}
		return errors.New("failed to merge pull request: " + e)
	}
	obj.Status.State = stateMerged
	if obj.Status.MergedTargetSha == "" && sha != "" {
		obj.Status.MergedTargetSha = sha
	}
	return nil
}

// ---- labels (PR-40, PR-41) ---------------------------------------------------------------------------------

func refreshLabels(spec, applied, reported []string) []string {
	managed := labelSet(spec)
	for _, l := range applied {
		managed[l] = struct{}{}
	}
	if len(managed) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	var out []string
	for _, l := range reported {
		if _, ok := managed[l]; !ok {
			continue
		}
		if _, dup := seen[l]; dup {
			continue
		}
		seen[l] = struct{}{}
		out = append(out, l)
	}
	slices.Sort(out)
	return out
}

func syncLabels(ctx context.Context, prov scm.Provider, id string, spec []string, obj *v1alpha1.PullRequest) error {
	specSet, appliedSet := labelSet(spec), labelSet(obj.Status.AppliedLabels)
	var toRemove, toAdd []string
	for l := range appliedSet {
		if _, ok := specSet[l]; !ok {
			toRemove = append(toRemove, l)
		}
	}
	for l := range specSet {
		if _, ok := appliedSet[l]; !ok {
			toAdd = append(toAdd, l)
		}
	}
	slices.Sort(toRemove)
	slices.Sort(toAdd)
	if len(toRemove) > 0 {
		if err := prov.RemoveLabels(ctx, id, toRemove); err != nil {
			return fmt.Errorf("failed to remove pull request labels: %w", err)
		}
	}
	if len(toAdd) > 0 {
		if err := prov.AddLabels(ctx, id, toAdd); err != nil {
			return fmt.Errorf("failed to add pull request labels: %w", err)
		}
	}
	if len(spec) == 0 {
		obj.Status.AppliedLabels = nil
	} else {
		obj.Status.AppliedLabels = slices.Clone(spec)
	}
	return nil
}
