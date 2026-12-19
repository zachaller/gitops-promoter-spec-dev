/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

// Black-box scenarios for more evaluation triggers: which PromotionStrategy changes make a ScheduledCommitStatus
// evaluate (scheduled-commit-status.md SCS-31, commit-status.md GATE-40), which CommitStatus changes make a
// ChangeTransferPolicy evaluate (change-transfer-policy.md CTP-71), and the extra evaluation CTP-28 requires once a
// Terminating PullRequest's deletion outcome is recorded (CTP-28, CTP-30). They port the original's
// scheduledCommitStatusPromotionStrategyPredicate tests, the "filters updates to the changes a ChangeTransferPolicy
// acts on" table of commitStatusPhaseChangedPredicate, and the "enqueues the ChangeTransferPolicy only once the
// PullRequest's deletion outcome is recorded" table of setPullRequestState.
//
// Method (as in changetransferpolicy_triggers_test.go): every "reacts"/"enqueues" case is observed through an output
// only an evaluation changes, and the periodic re-evaluations are far away: 5m for the ChangeTransferPolicy (CTP-76,
// deploy/base/controllerconfiguration.yaml); for the ScheduledCommitStatus the only window is allow "* * * * *" for
// 24h, so SCS-32 schedules the next evaluation about 24h later.
//   - ScheduledCommitStatus: status.environments (SCS-5) and its child CommitStatuses (GATE-2 to GATE-5, GATE-10).
//     The PromotionStrategy has no ordering gate, so every evaluation of it fails at PS-3 and keeps
//     status.environments as stored (promotion-strategy.md PS-10). The scenario writes that status itself
//     (through the status subresource), which is how it changes the environment count and a proposed hydrated SHA
//     without a generation change, and changes the spec (a new gitRepositoryRef name) without a status change. No
//     ChangeTransferPolicy is ever created for it, and the gate's children have publishTo [] (commit-status.md CS-6),
//     so nothing reaches the SCM.
//   - ChangeTransferPolicy and CommitStatus changes: status.proposed.commitStatuses (CTP-25).
//   - ChangeTransferPolicy and a finalized PullRequest: the CTP-on-PR finalizer leaves the PullRequest (CTP-30 step 2).
//     The PullRequest is one only the test writes (the method of ctpTrigHeldPullRequest, plus the CTP-on-PR
//     finalizer, added by server-side apply with the policy's field manager as CTP-50 does): its GitRepository does
//     not exist and the PullRequest controller has released it, so that controller writes its status back unchanged
//     with Ready True (pull-request.md PR-10, PR-70) and never triggers the policy itself. The scenario writes the
//     outcome; the policy's first evaluation after that (CTP-72) copies it (CTP-28) but cannot release yet, because
//     the policy's stored status.pullRequest did not match at its start (CTP-30 step 2). Only the evaluation CTP-28
//     requires right after that status write can release it within the Eventually.
//
// Original tests and where they went:
//   - scheduledcommitstatus "passes creates, deletes and generic events", creates and deletes: "re-evaluates when
//     its PromotionStrategy is created or deleted". The create half is weaker than the others: the
//     ScheduledCommitStatus waits for its missing PromotionStrategy in failed evaluations, and the first retries
//     (C-35, fastSlow 1s x3) may also notice the new PromotionStrategy.
//   - scheduledcommitstatus "reacts to an environment being added", "reacts to a change to proposed hydrated",
//     "reacts to a spec change": "re-evaluates when its PromotionStrategy's status.environments gain or lose an
//     entry, a proposed hydrated SHA changes, or its spec changes".
//   - changetransferpolicy "filters updates ...": "pending to success", "success to failure", "failure to success",
//     "success to pending", "commit-status key label change": "re-evaluates when a CommitStatus on its SHA moves its
//     phase to or from success, or gains or loses the selector's commit-status label". "same phase on a new SHA" is
//     covered by "re-evaluates on CommitStatus create, delete and SHA moves, for every policy on either SHA in any
//     namespace (CTP-71, CTP-25)" in changetransferpolicy_triggers_test.go.
//   - changetransferpolicy "enqueues the ChangeTransferPolicy only once ...": "merged, merge commit SHA recorded",
//     "closed", "unknown to the SCM": the entries of "releases a Terminating PullRequest right after recording a
//     finalized outcome, and never before". The three entries that must not enqueue ("merged, merge commit SHA not
//     read back from the SCM yet", "merged or closed, not read back from the SCM yet", "still open on the SCM") are
//     not portable as such (see below), but each is a step of one of those entries that checks what must not happen
//     in that state, whatever evaluates the policy: CTP-30 step 2 keeps the finalizer while the PullRequest is not
//     Finalized (pull-request.md Terms).
//
// Not portable (original test title: reason):
//   - scheduledcommitstatus "drops a change to active dry", "drops a change to active hydrated", "drops a change to
//     conditions", "drops a change to pull request", "drops an update that changes nothing": SCS-31 lists the
//     PromotionStrategy changes that MUST trigger an evaluation and these are not among them, but SCS-32 says the
//     controller "MAY evaluate more often", so dropping them is not a requirement (and an extra evaluation gives the
//     same status).
//   - scheduledcommitstatus "passes creates, deletes and generic events", the generic half: generic events are
//     internal to controller-runtime; no outside client can produce one.
//   - changetransferpolicy "filters updates ...": "pending to failure, which does not cross the success boundary",
//     "failure to pending, which does not cross the success boundary", "description-only change", "no change (for
//     example a status-only write)": CTP-71 does not list them ("Other CommitStatus changes ... need not trigger an
//     evaluation") and CTP-76 says the policy "MAY evaluate more often".
//   - changetransferpolicy "enqueues the ChangeTransferPolicy only once ...", the three "must not enqueue" entries:
//     CTP-28 requires the extra evaluation only for a Finalized PullRequest, and CTP-76 allows more evaluations, so
//     "no extra evaluation" is not observable or required. What the spec does require in those states (the
//     finalizer stays, CTP-30 step 2) is checked, as said above.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	promoterConditions "github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/conditions"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/utils"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// trigMoreSCSKey is the commit status key of the ScheduledCommitStatus scenarios.
const trigMoreSCSKey = "trig-more-window"

// trigMoreCSDescription is the spec.description ctpTrigCommitStatus gives a CommitStatus; CTP-25 copies it into the
// policy's entry, which tells a matching pending CommitStatus apart from "no matching CommitStatus".
const trigMoreCSDescription = "set by the conformance suite"

// trigMorePSEnv is one entry the scenario writes into a PromotionStrategy's status.environments.
type trigMorePSEnv struct {
	branch string
	sha    string
}

// trigMoreName returns a unique, lower-case object name starting with stem.
func trigMoreName(stem string) string {
	return stem + "-" + strings.ToLower(randomString(8))
}

// trigMorePromotionStrategy returns a PromotionStrategy with the three test environments whose orderCommitStatusRef
// names a DependentsSuccessfulCommitStatus that does not exist: every evaluation fails at PS-3 (PS-40 item 3), so no
// ChangeTransferPolicy is created and status.environments keeps whatever was stored (PS-10).
func trigMorePromotionStrategy(name, gitRepoName string) *promoterv1alpha1.PromotionStrategy {
	return &promoterv1alpha1.PromotionStrategy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: promoterv1alpha1.PromotionStrategySpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: gitRepoName},
			OrderCommitStatusRef: promoterv1alpha1.OrderCommitStatusRef{
				Group: promoterv1alpha1.SchemeGroupVersion.Group,
				Kind:  "DependentsSuccessfulCommitStatus",
				Name:  name + "-absent-gate",
			},
			Environments: []promoterv1alpha1.Environment{
				{Branch: testBranchDevelopment},
				{Branch: testBranchStaging},
				{Branch: testBranchProduction},
			},
		},
	}
}

// trigMoreCreatePromotionStrategy creates ps, deletes it at cleanup, and waits until it has been evaluated once (a
// Ready condition for its generation, C-30), so later status writes by the scenario do not race its first evaluation.
func trigMoreCreatePromotionStrategy(ctx context.Context, ps *promoterv1alpha1.PromotionStrategy) {
	GinkgoHelper()
	Expect(k8sClient.Create(ctx, ps)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) {
		_ = k8sClient.Delete(ctx, &promoterv1alpha1.PromotionStrategy{ObjectMeta: metav1.ObjectMeta{Name: ps.Name, Namespace: ps.Namespace}})
	})
	Eventually(func(g Gomega) {
		var got promoterv1alpha1.PromotionStrategy
		g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ps.Namespace, Name: ps.Name}, &got)).To(Succeed())
		ready := meta.FindStatusCondition(got.Status.Conditions, string(promoterConditions.Ready))
		g.Expect(ready).NotTo(BeNil())
		g.Expect(ready.ObservedGeneration).To(Equal(got.Generation))
		g.Expect(ready.Status).To(Equal(metav1.ConditionFalse), "PS-3: the ordering gate does not exist")
	}, constants.EventuallyTimeout).Should(Succeed())
}

// trigMoreScheduledCommitStatus returns a ScheduledCommitStatus for the PromotionStrategy psName with one allow
// window that is always open ("* * * * *" for 24h) on each branch, and publishTo [] for its children.
func trigMoreScheduledCommitStatus(name, psName string, branches ...string) *promoterv1alpha1.ScheduledCommitStatus {
	scs := &promoterv1alpha1.ScheduledCommitStatus{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: promoterv1alpha1.ScheduledCommitStatusSpec{
			Key:                  trigMoreSCSKey,
			PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: psName},
			PublishTo:            &[]promoterv1alpha1.CommitStatusPublishTo{},
		},
	}
	for _, b := range branches {
		scs.Spec.Environments = append(scs.Spec.Environments, promoterv1alpha1.ScheduledEnvironment{
			Branch: b,
			Allow:  []promoterv1alpha1.CronWindow{{Cron: "* * * * *", Duration: metav1.Duration{Duration: 24 * time.Hour}}},
		})
	}
	return scs
}

// trigMoreCreateSCS creates scs and deletes it at cleanup.
func trigMoreCreateSCS(ctx context.Context, scs *promoterv1alpha1.ScheduledCommitStatus) {
	GinkgoHelper()
	Expect(k8sClient.Create(ctx, scs)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) {
		_ = k8sClient.Delete(ctx, &promoterv1alpha1.ScheduledCommitStatus{ObjectMeta: metav1.ObjectMeta{Name: scs.Name, Namespace: scs.Namespace}})
	})
}

// trigMorePatchPSEnvironments replaces the PromotionStrategy's status.environments with envs, as an outside client
// writing the status subresource. Each entry has only a branch and a proposed hydrated SHA.
func trigMorePatchPSEnvironments(ctx context.Context, key types.NamespacedName, envs []trigMorePSEnv) {
	GinkgoHelper()
	list := make([]map[string]any, 0, len(envs))
	for _, e := range envs {
		list = append(list, map[string]any{
			"branch":   e.branch,
			"active":   map[string]any{},
			"proposed": map[string]any{"hydrated": map[string]any{"sha": e.sha}},
		})
	}
	data, err := json.Marshal(map[string]any{"status": map[string]any{"environments": list}})
	Expect(err).NotTo(HaveOccurred())
	ps := &promoterv1alpha1.PromotionStrategy{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
	Expect(k8sClient.Status().Patch(ctx, ps, ctrlclient.RawPatch(types.MergePatchType, data))).To(Succeed())
}

// trigMorePSHolds reports whether the PromotionStrategy's status.environments are exactly envs (branch and proposed
// hydrated SHA, in order).
func trigMorePSHolds(ps *promoterv1alpha1.PromotionStrategy, envs []trigMorePSEnv) bool {
	if len(ps.Status.Environments) != len(envs) {
		return false
	}
	for i, e := range envs {
		if ps.Status.Environments[i].Branch != e.branch || ps.Status.Environments[i].Proposed.Hydrated.Sha != e.sha {
			return false
		}
	}
	return true
}

// trigMoreExpectSCSEnvironments waits until the ScheduledCommitStatus reports exactly want in status.environments,
// each with phase success (its window is open, SCS-10 step 5), and has exactly one child per entry, with that SHA
// and the PromotionStrategy's gitRepositoryRef name (GATE-2, GATE-5); the children of its other branches are gone
// (GATE-10). psEnvs is what the scenario last wrote into the PromotionStrategy's status: should an evaluation of
// the PromotionStrategy that read it before that write still have written it back, this writes it again (that
// repairs the input; it does not trigger anything the scenario has not already asked for).
func trigMoreExpectSCSEnvironments(ctx context.Context, scs *promoterv1alpha1.ScheduledCommitStatus, psKey types.NamespacedName,
	psEnvs, want []trigMorePSEnv, gitRepoName string,
) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var ps promoterv1alpha1.PromotionStrategy
		g.Expect(k8sClient.Get(ctx, psKey, &ps)).To(Succeed())
		if !trigMorePSHolds(&ps, psEnvs) {
			trigMorePatchPSEnvironments(ctx, psKey, psEnvs)
			g.Expect(trigMorePSHolds(&ps, psEnvs)).To(BeTrue(), "the PromotionStrategy's status.environments were overwritten; written again")
		}

		var got promoterv1alpha1.ScheduledCommitStatus
		g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: scs.Namespace, Name: scs.Name}, &got)).To(Succeed())
		g.Expect(got.Status.Environments).To(HaveLen(len(want)), "status.environments: %+v", got.Status.Environments)
		for i, w := range want {
			e := got.Status.Environments[i]
			g.Expect(e.Branch).To(Equal(w.branch))
			g.Expect(e.Sha).To(Equal(w.sha), "branch %s", w.branch)
			g.Expect(e.Phase).To(Equal(string(promoterv1alpha1.CommitPhaseSuccess)), "branch %s", w.branch)
		}
		for _, env := range scs.Spec.Environments {
			var child promoterv1alpha1.CommitStatus
			err := k8sClient.Get(ctx, types.NamespacedName{Namespace: scs.Namespace, Name: utils.CommitStatusResourceName(ctx, &got, env.Branch)}, &child)
			i := -1
			for j, w := range want {
				if w.branch == env.Branch {
					i = j
				}
			}
			if i < 0 {
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "the child for %s still exists: %v", env.Branch, err)
				continue
			}
			g.Expect(err).NotTo(HaveOccurred(), "the child for %s", env.Branch)
			g.Expect(child.Spec.Sha).To(Equal(want[i].sha), "the child for %s", env.Branch)
			g.Expect(child.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess), "the child for %s", env.Branch)
			g.Expect(child.Spec.RepositoryReference.Name).To(Equal(gitRepoName), "the child for %s", env.Branch)
		}
	}, constants.EventuallyTimeout).Should(Succeed())
}

// trigMoreExpectSCSReady waits until the ScheduledCommitStatus's Ready condition for its current generation has
// status and its message contains message.
func trigMoreExpectSCSReady(ctx context.Context, scs *promoterv1alpha1.ScheduledCommitStatus, status metav1.ConditionStatus, message string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var got promoterv1alpha1.ScheduledCommitStatus
		g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: scs.Namespace, Name: scs.Name}, &got)).To(Succeed())
		ready := meta.FindStatusCondition(got.Status.Conditions, string(promoterConditions.Ready))
		g.Expect(ready).NotTo(BeNil())
		g.Expect(ready.ObservedGeneration).To(Equal(got.Generation))
		g.Expect(ready.Status).To(Equal(status), "Ready: %s: %s", ready.Reason, ready.Message)
		g.Expect(ready.Message).To(ContainSubstring(message))
	}, constants.EventuallyTimeout).Should(Succeed())
}

// trigMoreCTPFieldManager is the ChangeTransferPolicy controller's field manager (change-transfer-policy.md Terms).
const trigMoreCTPFieldManager = "promoter.argoproj.io/changetransferpolicy-controller"

// trigMoreApplyPolicyFinalizer adds the CTP-on-PR finalizer to the PullRequest at key the way the policy itself
// would (CTP-50: server-side apply with the policy's field manager and forced ownership), so the finalizer entry is
// owned by that field manager, as on a PullRequest the policy made. (Added under another field manager, a policy that
// removes it by server-side apply cannot remove it: the API server keeps list entries other managers own.)
func trigMoreApplyPolicyFinalizer(ctx context.Context, key types.NamespacedName) {
	GinkgoHelper()
	data, err := json.Marshal(map[string]any{
		"apiVersion": promoterv1alpha1.GroupVersion.String(),
		"kind":       "PullRequest",
		"metadata": map[string]any{
			"name":       key.Name,
			"namespace":  key.Namespace,
			"finalizers": []string{promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer},
		},
	})
	Expect(err).NotTo(HaveOccurred())
	pr := &promoterv1alpha1.PullRequest{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
	Expect(k8sClient.Patch(ctx, pr, ctrlclient.RawPatch(types.ApplyPatchType, data),
		ctrlclient.FieldOwner(trigMoreCTPFieldManager), ctrlclient.ForceOwnership)).To(Succeed())
	Expect(pr.Finalizers).To(ContainElements(ctpTrigHoldFinalizer, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
}

// trigMoreSha returns a 40-character hex SHA made of c.
func trigMoreSha(c string) string {
	return strings.Repeat(c, 40)
}

// trigMorePatchCommitStatus merge-patches the CommitStatus at key, as an outside client.
func trigMorePatchCommitStatus(ctx context.Context, key types.NamespacedName, patch map[string]any) {
	GinkgoHelper()
	data, err := json.Marshal(patch)
	Expect(err).NotTo(HaveOccurred())
	cs := &promoterv1alpha1.CommitStatus{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
	Expect(k8sClient.Patch(ctx, cs, ctrlclient.RawPatch(types.MergePatchType, data))).To(Succeed())
}

// trigMoreExpectProposedGate waits until the policy at key, at proposed hydrated SHA sha, reports the entry for
// gateKey with phase and description (CTP-25).
func trigMoreExpectProposedGate(ctx context.Context, key types.NamespacedName, sha, gateKey string, phase promoterv1alpha1.CommitStatusPhase, description string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		ctp := ctpTrigGetPolicy(ctx, g, key)
		g.Expect(ctp.Status.Proposed.Hydrated.Sha).To(Equal(sha))
		entry := ctpTrigGate(g, ctp.Status.Proposed.CommitStatuses, gateKey)
		g.Expect(entry.Phase).To(Equal(string(phase)), "key %q", gateKey)
		g.Expect(entry.Description).To(Equal(description), "key %q", gateKey)
	}, constants.EventuallyTimeout).Should(Succeed())
}

var _ = Describe("Evaluation triggers for ScheduledCommitStatus and ChangeTransferPolicy", func() {
	Context("ScheduledCommitStatus and its PromotionStrategy", func() {
		It("re-evaluates when its PromotionStrategy is created or deleted (SCS-31, GATE-40, SCS-3, GATE-10, GATE-11)", func(ctx SpecContext) {
			psName := trigMoreName("trig-more-scs-life-ps")
			psKey := types.NamespacedName{Namespace: "default", Name: psName}
			gitRepoName := psName + "-repo"
			scs := trigMoreScheduledCommitStatus(trigMoreName("trig-more-scs-life"), psName, testBranchDevelopment)
			notFound := fmt.Sprintf("referenced PromotionStrategy %q not found", psName)

			By("creating the ScheduledCommitStatus before its PromotionStrategy: it fails (SCS-3)")
			trigMoreCreateSCS(ctx, scs)
			trigMoreExpectSCSReady(ctx, scs, metav1.ConditionFalse, notFound)

			By("creating the PromotionStrategy: the ScheduledCommitStatus succeeds, with no environment to report yet (SCS-5 step 1)")
			trigMoreCreatePromotionStrategy(ctx, trigMorePromotionStrategy(psName, gitRepoName))
			trigMoreExpectSCSReady(ctx, scs, metav1.ConditionTrue, "Reconciliation successful")
			trigMoreExpectSCSEnvironments(ctx, scs, psKey, nil, nil, gitRepoName)

			By("giving the PromotionStrategy a proposed hydrated SHA for development: the ScheduledCommitStatus writes its child")
			envs := []trigMorePSEnv{{testBranchDevelopment, trigMoreSha("a")}}
			trigMorePatchPSEnvironments(ctx, psKey, envs)
			trigMoreExpectSCSEnvironments(ctx, scs, psKey, envs, envs, gitRepoName)

			By("deleting the PromotionStrategy: the ScheduledCommitStatus fails and keeps its child (SCS-3, SCS-7, GATE-11)")
			Expect(k8sClient.Delete(ctx, &promoterv1alpha1.PromotionStrategy{ObjectMeta: metav1.ObjectMeta{Name: psName, Namespace: "default"}})).To(Succeed())
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, psKey, &promoterv1alpha1.PromotionStrategy{})
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "PS-2: the program puts no finalizer on a PromotionStrategy: %v", err)
			}, constants.EventuallyTimeout).Should(Succeed())
			trigMoreExpectSCSReady(ctx, scs, metav1.ConditionFalse, notFound)
			var got promoterv1alpha1.ScheduledCommitStatus
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: scs.Namespace, Name: scs.Name}, &got)).To(Succeed())
			var child promoterv1alpha1.CommitStatus
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: scs.Namespace, Name: utils.CommitStatusResourceName(ctx, &got, testBranchDevelopment)}, &child)).To(Succeed())

			By("creating the PromotionStrategy again, with an empty status: the ScheduledCommitStatus succeeds and deletes the child it no longer writes (GATE-10)")
			trigMoreCreatePromotionStrategy(ctx, trigMorePromotionStrategy(psName, gitRepoName))
			trigMoreExpectSCSReady(ctx, scs, metav1.ConditionTrue, "Reconciliation successful")
			trigMoreExpectSCSEnvironments(ctx, scs, psKey, nil, nil, gitRepoName)
		})

		It("re-evaluates when its PromotionStrategy's status.environments gain or lose an entry, a proposed hydrated SHA changes, or its spec changes (SCS-31, GATE-40, GATE-5, GATE-10)", func(ctx SpecContext) {
			psName := trigMoreName("trig-more-scs-ps")
			psKey := types.NamespacedName{Namespace: "default", Name: psName}
			repoA, repoB := psName+"-repo-a", psName+"-repo-b"
			trigMoreCreatePromotionStrategy(ctx, trigMorePromotionStrategy(psName, repoA))
			scs := trigMoreScheduledCommitStatus(trigMoreName("trig-more-scs"), psName, testBranchDevelopment, testBranchStaging)
			trigMoreCreateSCS(ctx, scs)
			trigMoreExpectSCSReady(ctx, scs, metav1.ConditionTrue, "Reconciliation successful")
			trigMoreExpectSCSEnvironments(ctx, scs, psKey, nil, nil, repoA)

			By("adding a development entry to status.environments (count 0 to 1)")
			envs := []trigMorePSEnv{{testBranchDevelopment, trigMoreSha("a")}}
			trigMorePatchPSEnvironments(ctx, psKey, envs)
			trigMoreExpectSCSEnvironments(ctx, scs, psKey, envs, envs, repoA)

			By("adding a staging entry to status.environments (count 1 to 2)")
			envs = []trigMorePSEnv{{testBranchDevelopment, trigMoreSha("a")}, {testBranchStaging, trigMoreSha("b")}}
			trigMorePatchPSEnvironments(ctx, psKey, envs)
			trigMoreExpectSCSEnvironments(ctx, scs, psKey, envs, envs, repoA)

			By("changing staging's proposed hydrated SHA (same count, same generation)")
			envs = []trigMorePSEnv{{testBranchDevelopment, trigMoreSha("a")}, {testBranchStaging, trigMoreSha("c")}}
			trigMorePatchPSEnvironments(ctx, psKey, envs)
			trigMoreExpectSCSEnvironments(ctx, scs, psKey, envs, envs, repoA)

			By("removing the staging entry from status.environments (count 2 to 1): its child is an orphan now")
			envs = []trigMorePSEnv{{testBranchDevelopment, trigMoreSha("a")}}
			trigMorePatchPSEnvironments(ctx, psKey, envs)
			trigMoreExpectSCSEnvironments(ctx, scs, psKey, envs, envs, repoA)

			By("changing the PromotionStrategy's spec.gitRepositoryRef (a generation change; status unchanged): the child follows (GATE-5)")
			var ps promoterv1alpha1.PromotionStrategy
			Expect(k8sClient.Get(ctx, psKey, &ps)).To(Succeed())
			generation := ps.Generation
			patch := fmt.Sprintf(`{"spec":{"gitRepositoryRef":{"name":%q}}}`, repoB)
			Expect(k8sClient.Patch(ctx, &ps, ctrlclient.RawPatch(types.MergePatchType, []byte(patch)))).To(Succeed())
			Expect(ps.Generation).To(BeNumerically(">", generation))
			trigMoreExpectSCSEnvironments(ctx, scs, psKey, envs, envs, repoB)
		})
	})

	Context("ChangeTransferPolicy and CommitStatus changes", func() {
		It("re-evaluates when a CommitStatus on its SHA moves its phase to or from success, or gains or loses the selector's commit-status label (CTP-71, CTP-25)", func(ctx SpecContext) {
			const gateKey = "trig-more-gate"
			env := ctpTrigNewEnv(ctx, "trig-more-cs")
			env.ctp.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{{Key: gateKey}}
			// The proposed hydrated SHA is the tip of the proposed branch (CTP-20, CTP-21); the CommitStatus exists before the
			// policy, so the policy's first evaluations have seen it and the label change below is the only trigger.
			sha := scmBranchHead(ctx, env.gitRepo, env.ctp.Spec.ProposedBranch)

			By("creating a pending CommitStatus on the proposed SHA under another key, then the policy")
			cs := ctpTrigCommitStatus(env.name+"-gate", env.key.Namespace, env.gitRepo.Name, gateKey+"-other", sha, promoterv1alpha1.CommitPhasePending)
			csKey := types.NamespacedName{Namespace: cs.Namespace, Name: cs.Name}
			ctpTrigCreateCommitStatus(ctx, cs)
			ctpTrigStartPolicy(ctx, env)
			ctpTrigWaitPolicyReady(ctx, env.key)
			expect := func(phase promoterv1alpha1.CommitStatusPhase, description string) {
				GinkgoHelper()
				trigMoreExpectProposedGate(ctx, env.key, sha, gateKey, phase, description)
			}
			expect(promoterv1alpha1.CommitPhasePending, ctpTrigWaiting)

			By("changing its commit-status label to the selector's key, phase still pending")
			trigMorePatchCommitStatus(ctx, csKey, map[string]any{"metadata": map[string]any{"labels": map[string]any{promoterv1alpha1.CommitStatusLabel: gateKey}}})
			expect(promoterv1alpha1.CommitPhasePending, trigMoreCSDescription)

			for _, step := range []struct {
				name  string
				phase promoterv1alpha1.CommitStatusPhase
			}{
				{"pending to success", promoterv1alpha1.CommitPhaseSuccess},
				{"success to failure", promoterv1alpha1.CommitPhaseFailure},
				{"failure to success", promoterv1alpha1.CommitPhaseSuccess},
				{"success to pending", promoterv1alpha1.CommitPhasePending},
			} {
				By("moving its phase " + step.name)
				trigMorePatchCommitStatus(ctx, csKey, map[string]any{"spec": map[string]any{"phase": step.phase}})
				expect(step.phase, trigMoreCSDescription)
			}

			By("moving it to success, then changing its commit-status label away from the selector's key")
			trigMorePatchCommitStatus(ctx, csKey, map[string]any{"spec": map[string]any{"phase": promoterv1alpha1.CommitPhaseSuccess}})
			expect(promoterv1alpha1.CommitPhaseSuccess, trigMoreCSDescription)
			trigMorePatchCommitStatus(ctx, csKey, map[string]any{"metadata": map[string]any{"labels": map[string]any{promoterv1alpha1.CommitStatusLabel: gateKey + "-other"}}})
			expect(promoterv1alpha1.CommitPhasePending, ctpTrigWaiting)
		})
	})

	Context("ChangeTransferPolicy and a Terminating PullRequest", func() {
		const probeKey = "trig-more-probe"

		DescribeTable("releases a Terminating PullRequest right after recording a finalized outcome, and never before (CTP-28, CTP-30 step 2, CTP-72)",
			func(ctx SpecContext, stem string, notFinalized []promoterv1alpha1.PullRequestState, final promoterv1alpha1.PullRequestState, withMergedSha bool) {
				env := ctpTrigNewEnv(ctx, stem)
				// The probe selector lets the scenario see that an evaluation ran (CTP-71, CTP-25).
				env.ctp.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{{Key: probeKey}}
				ctpTrigStartPolicy(ctx, env)
				ctp := ctpTrigWaitPolicyReady(ctx, env.key)
				proposedSha, mergedSha := ctp.Status.Proposed.Hydrated.Sha, ""
				if withMergedSha {
					// A real commit of the repository; the PullRequest has no commit message, so CTP-30 step 1 writes no
					// note (CTP-31, git.md GIT-52 step 2).
					mergedSha = ctp.Status.Active.Hydrated.Sha
				}

				By("creating a PullRequest of the policy with the CTP-on-PR finalizer and a missing GitRepository, and deleting it")
				pr := ctpTrigPolicyPullRequest(ctp, env.prKey.Name, env.name+"-absent")
				Expect(k8sClient.Create(ctx, pr)).To(Succeed())
				trigMoreApplyPolicyFinalizer(ctx, env.prKey)
				Expect(k8sClient.Delete(ctx, pr)).To(Succeed())
				Eventually(func(g Gomega) {
					var held promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, env.prKey, &held)).To(Succeed())
					g.Expect(held.DeletionTimestamp).NotTo(BeNil())
					g.Expect(held.Finalizers).To(ConsistOf(ctpTrigHoldFinalizer, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer),
						"PR-11 releases a PullRequest without status.id; CTP-30 step 2 keeps the CTP-on-PR finalizer while status.pullRequest is absent")
					g.Expect(held.Status.ID).To(BeEmpty())
					ready := meta.FindStatusCondition(held.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
					g.Expect(ready.ObservedGeneration).To(Equal(held.Generation))
				}, constants.EventuallyTimeout).Should(Succeed())

				probe := ctpTrigCommitStatus(env.name+"-probe", env.key.Namespace, env.gitRepo.Name, probeKey, proposedSha, promoterv1alpha1.CommitPhasePending)
				probeKeyName := types.NamespacedName{Namespace: probe.Namespace, Name: probe.Name}
				probePhase := promoterv1alpha1.CommitPhasePending
				ctpTrigCreateCommitStatus(ctx, probe)
				trigMoreExpectProposedGate(ctx, env.key, proposedSha, probeKey, probePhase, trigMoreCSDescription)

				// expectHeld makes the policy evaluate (the probe's phase crosses success, CTP-71), waits until that
				// evaluation's status is written, and checks that it kept the CTP-on-PR finalizer: the policy's stored
				// status.pullRequest already matches the PullRequest, which is not Finalized (CTP-30 step 2).
				expectHeld := func(state promoterv1alpha1.PullRequestState) {
					GinkgoHelper()
					if probePhase == promoterv1alpha1.CommitPhasePending {
						probePhase = promoterv1alpha1.CommitPhaseSuccess
					} else {
						probePhase = promoterv1alpha1.CommitPhasePending
					}
					trigMorePatchCommitStatus(ctx, probeKeyName, map[string]any{"spec": map[string]any{"phase": probePhase}})
					trigMoreExpectProposedGate(ctx, env.key, proposedSha, probeKey, probePhase, trigMoreCSDescription)
					var held promoterv1alpha1.PullRequest
					Expect(k8sClient.Get(ctx, env.prKey, &held)).To(Succeed())
					Expect(held.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer),
						"CTP-30 step 2: a PullRequest in state %q is not Finalized", state)
				}

				By("recording an SCM pull request, still open")
				ctpTrigPatchPRStatus(ctx, env.prKey, map[string]any{"id": "7", "state": string(promoterv1alpha1.PullRequestOpen)})
				ctpTrigExpectPolicyPRStatus(ctx, env.key, "7", promoterv1alpha1.PullRequestOpen)
				expectHeld(promoterv1alpha1.PullRequestOpen)

				for _, state := range notFinalized {
					By(fmt.Sprintf("recording the not yet finalized state %q", state))
					ctpTrigPatchPRStatus(ctx, env.prKey, map[string]any{"state": string(state)})
					ctpTrigExpectPolicyPRStatus(ctx, env.key, "7", state)
					expectHeld(state)
				}

				By(fmt.Sprintf("recording the finalized state %q: the policy copies it and is evaluated again at once, which releases the PullRequest", final))
				outcome := map[string]any{"state": string(final)}
				if mergedSha != "" {
					outcome["mergedTargetSha"] = mergedSha
				}
				ctpTrigPatchPRStatus(ctx, env.prKey, outcome)
				Eventually(func(g Gomega) {
					var held promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, env.prKey, &held)).To(Succeed())
					g.Expect(held.Finalizers).To(ConsistOf(ctpTrigHoldFinalizer), "CTP-30 step 2 releases the PullRequest only on the evaluation after the outcome was copied (CTP-28)")
					ctp := ctpTrigGetPolicy(ctx, g, env.key)
					g.Expect(ctp.Status.PullRequest).NotTo(BeNil())
					g.Expect(ctp.Status.PullRequest.ID).To(Equal("7"))
					g.Expect(ctp.Status.PullRequest.State).To(Equal(final))
					g.Expect(ctp.Status.PullRequest.MergedTargetSha).To(Equal(mergedSha))
				}, constants.EventuallyTimeout).Should(Succeed())
			},
			Entry("merged, merge commit SHA recorded (after merged without a SHA)", "trig-more-merged",
				[]promoterv1alpha1.PullRequestState{promoterv1alpha1.PullRequestMerged}, promoterv1alpha1.PullRequestMerged, true),
			Entry("closed (after merged-or-closed)", "trig-more-closed",
				[]promoterv1alpha1.PullRequestState{promoterv1alpha1.PullRequestMergedOrClosed}, promoterv1alpha1.PullRequestClosed, false),
			Entry("unknown to the SCM", "trig-more-unknown",
				nil, promoterv1alpha1.PullRequestUnknown, false),
		)
	})
})
