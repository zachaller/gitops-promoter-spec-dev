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

// Black-box ports of three DescribeTables of the original white-box tests
// (internal/controller/changetransferpolicy_controller_test.go):
//
// 1. "recovering from a rollback that left two PullRequests tracking one SCM pull request"
//    -> "recovers from two PullRequests tracking one SCM pull request once the extra one is cleared ..." below.
//    The original switched the running policy to pre-0.52 PullRequest naming through a test-only hook. No
//    implementation offers that naming (change-transfer-policy.md CTP-47 always prefers the new name), so here the
//    test plays the rolled-back release: it writes the PullRequest that release would have written, under the
//    legacy name, with the policy as controller owner and the CTP-on-PR finalizer. The PullRequest controller then
//    adopts the same open SCM pull request for it (pull-request.md PR-26), and the policy fails with CTP-29.
//    - Entry "recovers when the PullRequest under the new name is cleared" -> entry "clearing the PullRequest under
//      the new name ...". CTP-47 keeps using the (Terminating, frozen) legacy-named PullRequest while it exists,
//      CTP-30 releases it, and the next pull request is opened under the new name.
//    - Entry "stays stuck when the legacy-named PullRequest is cleared": not portable. It stays stuck only because
//      the rolled-back release keeps writing a legacy-named PullRequest while the other one is still deleting; the
//      program under test is the current release, for which CTP-47 picks the existing new-name PullRequest, so the
//      same step recovers. That recovery is checked instead (entry "clearing the legacy-named PullRequest ...").
//
// 2. "decides whether a recorded restore is behind the active tip" (CTP-35)
//    - "restore is an ancestor of the tip": covered by "deletes a RestoreActiveCommit whose restore commit is behind
//      the active tip and leaves one whose restore commit the repository does not have (CTP-35)"
//      (changetransferpolicy_restore_gate_test.go); repeated below only as the control that shows the evaluation
//      selected the RestoreActiveCommits.
//    - "no recorded restore", "restore is the tip", "restore is unrelated to the tip" -> "leaves a
//      RestoreActiveCommit whose recorded restore is not strictly behind the active tip ..." below. "Unrelated" is a
//      commit the local copy has that is not an ancestor of the tip: one ahead of it on the proposed branch.
//    - "no active tip": not portable. CTP-35 only runs after CTP-20 read the active branch tip; when the active
//      branch cannot be read the evaluation fails at CTP-20, so no outside client can reach CTP-35 with an empty
//      status.active.hydrated.sha.
//
// 3. "matches only a commit git could not resolve" (CTP-35: a restore commit not in the local copy leaves the
//    RestoreActiveCommit, any other git error fails the step)
//    - "no error": the git check succeeds in every case of table 2 above.
//    - "missing object": covered by the existing scenario named under table 2 (a status.activeSha the repository
//      does not have).
//    - "missing commit after a partial-clone fetch", "promisor remote does not have the commit": which of the three
//      texts git prints for a commit the local copy lacks depends on how the implementation keeps its copy (a full
//      clone, or a partial clone that asks the server for the missing object, git.md GIT-10, GIT-92). The outside
//      cases are a commit the server never had (the existing scenario) and a commit the server has but no branch
//      reaches, which a fresh copy of the branches cannot hold and which the server refuses to send ("not our
//      ref") to a partial clone: the last RestoreActiveCommit of the scenario below.
//    - "some other git failure": not portable. The check reads only the local copy that CTP-12 just brought up to
//      date; status.activeSha is limited by the CRD to 40 or 64 hex digits; no outside client can make that local
//      check fail for any other reason (the original's example is a missing git executable).

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	promoterConditions "github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/conditions"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/utils"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/scmserver"
)

// ctpRecHoldWindow is how long a scenario watches for a RestoreActiveCommit that must not be deleted.
const ctpRecHoldWindow = 3 * time.Second

// ctpRecCleared names the PullRequest whose finalizers the person recovering from the rollback clears.
type ctpRecCleared int

const (
	// ctpRecClearNew clears the PullRequest under the current (new) name of CTP-47.
	ctpRecClearNew ctpRecCleared = iota
	// ctpRecClearLegacy clears the PullRequest under the legacy name of CTP-47.
	ctpRecClearLegacy
)

var _ = Describe("ChangeTransferPolicy recovery and restore checks", func() {
	Context("When a rollback left two PullRequests tracking one SCM pull request", func() {
		// docs/upgrading.md (0.52, "Rolling back") documents this recovery in the original project.
		DescribeTable("recovers from two PullRequests tracking one SCM pull request once the extra one is cleared (CTP-28, CTP-29, CTP-30, CTP-47, CTP-48, CTP-72; pull-request.md PR-25, PR-26)",
			func(cleared ctpRecCleared) {
				ctx := context.Background()
				name, scmSecret, scmProvider, gitRepo, _, ctp := changeTransferPolicyResources(ctx, "ctp-rec-rollback", "default")
				ctp.Spec.ProposedBranch = testBranchDevelopmentNext
				ctp.Spec.ActiveBranch = testBranchDevelopment
				ctp.Spec.AutoMerge = new(false)
				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				DeferCleanup(func() {
					_ = k8sClient.Delete(ctx, gitRepo)
					_ = k8sClient.Delete(ctx, scmProvider)
					_ = k8sClient.Delete(ctx, scmSecret)
				})
				ctpKey := types.NamespacedName{Name: name, Namespace: "default"}
				newKey := types.NamespacedName{Name: scmTarget.prName(gitRepo, testBranchDevelopmentNext, testBranchDevelopment), Namespace: "default"}
				legacyName, err := utils.LegacyPullRequestName(gitRepo, testBranchDevelopmentNext, testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				Expect(legacyName).NotTo(Equal(newKey.Name))
				legacyKey := types.NamespacedName{Name: legacyName, Namespace: "default"}
				// Registered before the policy's clean-up, so it runs after the policy is deleted.
				DeferCleanup(ctpRecDeletePullRequests, ctx, newKey, legacyKey)
				Expect(k8sClient.Create(ctx, ctp)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, ctp) })

				gitPath, err := os.MkdirTemp("", "ctp-rec-rollback-*")
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { _ = os.RemoveAll(gitPath) })

				By("Waiting for the PullRequest the current release names to open an SCM pull request")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				var newPR promoterv1alpha1.PullRequest
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, newKey, &newPR)).To(Succeed())
					g.Expect(newPR.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(newPR.Status.ID).NotTo(BeEmpty())
					g.Expect(newPR.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())
				scmID := newPR.Status.ID
				policyLabels := maps.Clone(newPR.Labels)

				By("Writing the PullRequest a rolled-back release would have written under the legacy name")
				// The CTP-on-PR finalizer is written with the CTP's field manager, as a release of the controller
				// writes it (CTP-50). CTP-30 step 2 lets the release leave a finalizer entry another field manager
				// also owns, so the suite does not write it with its own.
				legacy := &promoterv1alpha1.PullRequest{
					ObjectMeta: metav1.ObjectMeta{
						Name:            legacyKey.Name,
						Namespace:       legacyKey.Namespace,
						Labels:          maps.Clone(newPR.Labels),
						OwnerReferences: slices.Clone(newPR.OwnerReferences),
					},
					Spec: *newPR.Spec.DeepCopy(),
				}
				Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
				ctpRecApplyPolicyFinalizer(ctx, legacyKey)

				By("Checking that it adopts the same SCM pull request and the policy fails with both names (CTP-29)")
				Eventually(func(g Gomega) {
					var live promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, legacyKey, &live)).To(Succeed())
					g.Expect(live.Status.ID).To(Equal(scmID))
					g.Expect(live.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					var policy promoterv1alpha1.ChangeTransferPolicy
					g.Expect(k8sClient.Get(ctx, ctpKey, &policy)).To(Succeed())
					ready := meta.FindStatusCondition(policy.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
					const prefix = "found more than one open PullRequest: "
					i := strings.Index(ready.Message, prefix)
					g.Expect(i).To(BeNumerically(">=", 0), ready.Message)
					g.Expect(strings.Split(ready.Message[i+len(prefix):], ", ")).To(ConsistOf(newKey.Name, legacyKey.Name))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Closing the pull request on the SCM")
				Expect(k8sClient.Get(ctx, newKey, &newPR)).To(Succeed())
				scmPullRequestAction(ctx, gitRepo, &newPR, scmserver.PullRequestAction{Action: "close"})
				// The SCM sends no webhook for a close; a spec change makes the PullRequest controller look (PR-80).
				triggerPRReconcile(ctx, newKey, &promoterv1alpha1.PullRequest{})
				triggerPRReconcile(ctx, legacyKey, &promoterv1alpha1.PullRequest{})

				By("Waiting for both PullRequests to record the close and be held only by the policy's finalizer")
				oldUIDs := map[types.UID]bool{}
				for _, key := range []types.NamespacedName{newKey, legacyKey} {
					var pr promoterv1alpha1.PullRequest
					Eventually(func(g Gomega) {
						g.Expect(k8sClient.Get(ctx, key, &pr)).To(Succeed())
						g.Expect(pr.DeletionTimestamp).NotTo(BeNil())
						g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestClosed))
						g.Expect(pr.Finalizers).To(Equal([]string{promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer}))
					}, constants.EventuallyTimeout).Should(Succeed())
					oldUIDs[pr.UID] = true
				}

				clearKey := newKey
				if cleared == ctpRecClearLegacy {
					clearKey = legacyKey
				}
				By("Clearing the finalizers of the PullRequest " + clearKey.Name)
				Expect(k8sClient.Patch(ctx, &promoterv1alpha1.PullRequest{ObjectMeta: metav1.ObjectMeta{Name: clearKey.Name, Namespace: clearKey.Namespace}},
					ctrlclient.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`)))).To(Succeed())

				By("Checking the policy releases the other one and opens a new pull request under the new name")
				Eventually(func(g Gomega) {
					var prs promoterv1alpha1.PullRequestList
					g.Expect(k8sClient.List(ctx, &prs, ctrlclient.InNamespace("default"), ctrlclient.MatchingLabels(policyLabels))).To(Succeed())
					g.Expect(prs.Items).To(HaveLen(1))
					pr := prs.Items[0]
					g.Expect(oldUIDs).NotTo(HaveKey(pr.UID), "PullRequest %s was not released (CTP-30)", pr.Name)
					g.Expect(pr.DeletionTimestamp).To(BeNil())
					g.Expect(pr.Name).To(Equal(newKey.Name))
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Status.ID).NotTo(BeEmpty())
					g.Expect(pr.Status.ID).NotTo(Equal(scmID))
					var policy promoterv1alpha1.ChangeTransferPolicy
					g.Expect(k8sClient.Get(ctx, ctpKey, &policy)).To(Succeed())
					ready := meta.FindStatusCondition(policy.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionTrue), "reason=%q message=%q", ready.Reason, ready.Message)
				}, constants.EventuallyTimeout).Should(Succeed())
			},
			Entry("clearing the PullRequest under the new name: the legacy-named one is released", ctpRecClearNew),
			Entry("clearing the legacy-named PullRequest: the one under the new name is released", ctpRecClearLegacy),
		)
	})

	Context("When RestoreActiveCommits record restores the active tip does not supersede", func() {
		It("leaves a RestoreActiveCommit whose recorded restore is not strictly behind the active tip: none recorded, the tip itself, a commit ahead of it, or a commit no branch reaches (CTP-35, CTP-37)", func() {
			f := ctpRestoreSetup("ctp-rec-superseded")
			parent := f.commit(f.base, ctpRestoreFakeSha(), "hydrate the parent")
			tip := f.commit(parent, ctpRestoreFakeSha(), "hydrate the active tip")
			ahead := f.commit(tip, ctpRestoreFakeSha(), "hydrate a commit ahead of the active tip")
			proposed := f.commit(ahead, ctpRestoreFakeSha(), "hydrate the proposed dry SHA")
			unreachable := f.commit(tip, ctpRestoreFakeSha(), "hydrate a commit no branch keeps")
			f.push(testBranchDevelopment, tip)
			f.push(testBranchDevelopmentNext, proposed)
			By("Pushing a commit to the server and deleting the only branch that reached it")
			scratch := "ctp-rec-scratch-" + f.name
			f.push(scratch, unreachable)
			f.git("push", "origin", "--delete", scratch)

			By("Creating restored RestoreActiveCommits for the policy, one per recorded restore")
			behindKey := f.createRestoreActiveCommit(f.restoreActiveCommit(f.name+"-behind", ctpRestoreFakeSha()))
			left := map[string]string{} // RestoreActiveCommit name -> status.activeSha
			for suffix, activeSha := range map[string]string{
				"none":        "",
				"tip":         tip,
				"ahead":       ahead,
				"unreachable": unreachable,
			} {
				key := f.createRestoreActiveCommit(f.restoreActiveCommit(f.name+"-"+suffix, ctpRestoreFakeSha()))
				ctpRestoreWriteRestoredStatus(f.ctx, key, activeSha)
				left[key.Name] = activeSha
			}
			ctpRestoreWriteRestoredStatus(f.ctx, behindKey, parent)

			f.createCTP(false)

			By("Deleting the RestoreActiveCommit whose restore commit is a strict ancestor of the active tip (the control)")
			Eventually(func(g Gomega) {
				var rac promoterv1alpha1.RestoreActiveCommit
				err := k8sClient.Get(f.ctx, behindKey, &rac)
				if !errors.IsNotFound(err) {
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(rac.DeletionTimestamp).NotTo(BeNil(), "RestoreActiveCommit %s was not deleted", behindKey.Name)
				}
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Going on to open the pull request: no git check of CTP-35 failed and nothing holds it (CTP-37, CTP-46)")
			f.expectPullRequest(proposed)

			By("Leaving every other RestoreActiveCommit")
			Consistently(func(g Gomega) {
				for racName, activeSha := range left {
					var rac promoterv1alpha1.RestoreActiveCommit
					g.Expect(k8sClient.Get(f.ctx, types.NamespacedName{Name: racName, Namespace: f.ctpKey.Namespace}, &rac)).To(Succeed())
					g.Expect(rac.DeletionTimestamp).To(BeNil(), "RestoreActiveCommit %s was deleted", racName)
					g.Expect(rac.Status.ActiveSha).To(Equal(activeSha))
				}
			}, ctpRecHoldWindow, 100*time.Millisecond).Should(Succeed())
		})
	})
})

// ctpRecDeletePullRequests deletes the PullRequests at keys and removes the CTP-on-PR finalizer the scenario wrote
// (or the policy left) on them, so they do not outlive the spec.
func ctpRecDeletePullRequests(ctx context.Context, keys ...types.NamespacedName) {
	for _, key := range keys {
		Eventually(func(g Gomega) {
			var pr promoterv1alpha1.PullRequest
			err := k8sClient.Get(ctx, key, &pr)
			if errors.IsNotFound(err) {
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, &pr))).To(Succeed())
			if !slices.Contains(pr.Finalizers, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) {
				return
			}
			base := pr.DeepCopy()
			pr.Finalizers = slices.DeleteFunc(slices.Clone(pr.Finalizers), func(s string) bool {
				return s == promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer
			})
			// A merge patch without optimistic locking: the Delete above changed the object's resourceVersion.
			g.Expect(ctrlclient.IgnoreNotFound(k8sClient.Patch(ctx, &pr, ctrlclient.MergeFrom(base)))).To(Succeed())
		}, constants.EventuallyTimeout).Should(Succeed())
	}
}

// ctpRecApplyPolicyFinalizer adds the CTP-on-PR finalizer to a PullRequest by server-side apply with the CTP's field
// manager (change-transfer-policy.md Terms).
func ctpRecApplyPolicyFinalizer(ctx context.Context, key types.NamespacedName) {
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
		ctrlclient.FieldOwner("promoter.argoproj.io/changetransferpolicy-controller"), ctrlclient.ForceOwnership)).To(Succeed())
	Expect(pr.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
}
