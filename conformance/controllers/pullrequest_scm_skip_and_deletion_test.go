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

// PullRequest scenarios ported from the original project's white-box tests of the skip rule (shouldSkipSCMSync), of
// the Terminal and Finalized outcomes (pullRequestStatusIsTerminal, pullRequestStatusIsFinalized) and of the
// Terminating-update predicate. They check, through the scmserver request log (pull-request.md PR-95) and the
// PullRequest's status, when the PullRequest controller must or must not call the SCM: PR-11, PR-12, PR-15, PR-21,
// PR-22, PR-42, PR-80 and PR-84.
//
// Original tests already checked by other scenarios (not repeated here):
//   - "skips SCM when only commit.message and mergeSha changed on an open PR": pullrequest_scm_test.go "should not hit
//     SCM when only spec.commit.message changes" and "should not hit SCM when only spec.mergeSha changes while open".
//   - "does not skip when title or description changed": the title half is "should still hit SCM when spec.title
//     changes"; the description half is below.
//   - "does not skip when spec.state is merged": pullrequest_controller_test.go "should successfully reconcile the
//     resource when updating title then merging" and "should persist merged status and the SCM-reported merged
//     target sha before deletion via defer".
//   - "empty id": "should successfully delete a PullRequest with empty status.id without getting stuck".
//   - "spec closed": "should successfully reconcile the resource when closing".
//   - "enqueues on transition to terminal status without generation bump": "should report an error instead of
//     closing the PR when status is merged-or-closed but the PR is still open" (a status-only write with the
//     shipped 5m requeue), and the merged entries of the table below.
//   - "enqueues when terminating and finalizer count changes": pullrequest_scm_test.go "should not close the PR while
//     the SCM still reports it open after the merge" (only the finalizer change re-evaluates it once the back-off
//     reached its 5m slow delay) and evaluation_triggers_more_test.go / changetransferpolicy_history_notes_test.go
//     (PR-80 item 6).
//   - "applies and retracts SCM labels via the fake provider": pullrequest_scm_test.go "applies and retracts SCM
//     labels".
//
// Not portable:
//   - "ignores terminating updates when finalizer count is unchanged": the spec does not forbid evaluating a
//     Terminating PullRequest, only SCM calls on changes that are not PR-80 triggers (PR-84). A Released or Finalized
//     one makes no SCM call when evaluated (PR-10, PR-11); every other Terminating state whose evaluation calls the
//     SCM is a failing one that is retried (PR-12, PR-13, C-35, PR-85), and the request log cannot tell such a retry
//     from an evaluation the update caused.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/conditions"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/scmserver"
)

// prSkipDigest is pull-request.md's Digest: SHA-256 of the title, one 0x00 byte and the description, in lower-case hex.
func prSkipDigest(title, description string) string {
	sum := sha256.Sum256([]byte(title + "\x00" + description))
	return hex.EncodeToString(sum[:])
}

// prSkipCreate creates a PullRequest with its Secret, ScmProvider and GitRepository (pullRequestResources), after
// letting mutate change the PullRequest and the ScmProvider, and deletes all four at cleanup (the PullRequest first).
func prSkipCreate(ctx context.Context, stem string, mutate func(*promoterv1alpha1.PullRequest, *promoterv1alpha1.ScmProvider)) (*promoterv1alpha1.GitRepository, *promoterv1alpha1.PullRequest, types.NamespacedName) {
	GinkgoHelper()
	name, scmSecret, scmProvider, gitRepo, pullRequest := pullRequestResources(ctx, stem)
	if mutate != nil {
		mutate(pullRequest, scmProvider)
	}
	for _, obj := range []client.Object{scmSecret, scmProvider, gitRepo, pullRequest} {
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
		})
	}
	return gitRepo, pullRequest, types.NamespacedName{Name: name, Namespace: "default"}
}

// prSkipCreateOpen is prSkipCreate followed by waiting until the promoter opened the pull request on the SCM and
// reports Ready for the current generation.
func prSkipCreateOpen(ctx context.Context, stem string, mutate func(*promoterv1alpha1.PullRequest, *promoterv1alpha1.ScmProvider)) (*promoterv1alpha1.GitRepository, *promoterv1alpha1.PullRequest, types.NamespacedName) {
	GinkgoHelper()
	gitRepo, pullRequest, key := prSkipCreate(ctx, stem, mutate)
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
		g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
		g.Expect(pullRequest.Status.ID).NotTo(BeEmpty())
		expectReadyForGeneration(g, pullRequest)
	}, constants.EventuallyTimeout).Should(Succeed())
	return gitRepo, pullRequest, key
}

// prSkipSCMInfo returns the SCM's record of the pull request pr tracks.
func prSkipSCMInfo(g Gomega, ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, pr *promoterv1alpha1.PullRequest) scmserver.PullRequestInfo {
	info, err := scmPullRequest(ctx, gitRepo, pr)
	g.Expect(err).NotTo(HaveOccurred())
	return info
}

// prSkipPatchMetadata applies change to the live PullRequest's metadata with an optimistic lock, retrying on
// conflicts.
func prSkipPatchMetadata(ctx context.Context, key types.NamespacedName, change func(*promoterv1alpha1.PullRequest)) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var pr promoterv1alpha1.PullRequest
		g.Expect(k8sClient.Get(ctx, key, &pr)).To(Succeed())
		base := pr.DeepCopy()
		change(&pr)
		g.Expect(k8sClient.Patch(ctx, &pr, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))).To(Succeed())
	}, constants.EventuallyTimeout).Should(Succeed())
}

var _ = Describe("PullRequest SCM call decisions and deletion triggers", func() {
	// Helpers such as setPullRequestRequeueDuration and retainPullRequest use the context in their own cleanups, which
	// run after a SpecContext is cancelled.
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("The skip rule (PR-22)", func() {
		It("finds and updates the pull request when only spec.description changes (PR-22, PR-23, PR-28)", func() {
			// The skip needs the spec to be Synced; a new description changes the digest, so the evaluation must reach
			// the SCM. The requeue keeps periodic evaluations out of the scenario.
			setPullRequestRequeueDuration(ctx, time.Hour)
			gitRepo, pullRequest, key := prSkipCreateOpen(ctx, "prskip-description", nil)
			Expect(pullRequest.Status.SCMSyncedSpecDigest).To(Equal(prSkipDigest(pullRequest.Spec.Title, pullRequest.Spec.Description)),
				"PR-24 records the digest of the title and description it created the pull request with")
			since := time.Now()

			const newDescription = "Updated Description"
			updatePullRequestSpec(ctx, key, func(pr *promoterv1alpha1.PullRequest) { pr.Spec.Description = newDescription })

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
				expectReadyForGeneration(g, pullRequest)
				g.Expect(pullRequest.Status.SCMSyncedSpecDigest).To(Equal(prSkipDigest(pullRequest.Spec.Title, newDescription)))
				g.Expect(prSkipSCMInfo(g, ctx, gitRepo, pullRequest).Body).To(Equal(newDescription))
			}, constants.EventuallyTimeout).Should(Succeed())
			records, err := scmOps(ctx, gitRepo, since)
			Expect(err).NotTo(HaveOccurred())
			Expect(countOps(records, scmOpFindOpen)).To(BeNumerically(">=", 1), "PR-23: find open pull request")
			Expect(countOps(records, scmOpUpdate)).To(BeNumerically(">=", 1), "PR-28: update pull request")
			Expect(countOps(records, scmOpCreate, scmOpMerge, scmOpClose)).To(BeZero(), "SCM operations: %v", records)
		})

		It("applies labels the create left unapplied at the next spec change, even one that only changes spec.commit.message (PR-22, PR-42, PR-41)", func() {
			if !scmSupportsLabels() {
				Skip("the selected provider has no pull request labels (scm.md SCM-61)")
			}
			// With a 1 hour requeue only the spec change can bring the labels within the scenario's time.
			setPullRequestRequeueDuration(ctx, time.Hour)
			gitRepo, pullRequest, key := prSkipCreateOpen(ctx, "prskip-labels", func(pr *promoterv1alpha1.PullRequest, _ *promoterv1alpha1.ScmProvider) {
				pr.Spec.Labels = []string{"lgtm", "approved"}
			})
			// PR-42: the create does not sync labels; an implementation MAY apply them sooner, and then the label sets
			// are already equal and this scenario only checks the end state.
			appliedAtCreate := len(pullRequest.Status.AppliedLabels) > 0
			if appliedAtCreate {
				By("The labels were applied in the evaluation that created the pull request (PR-42 allows it)")
			}
			since := time.Now()

			By("Changing only spec.commit.message, as the ChangeTransferPolicy does right after the create (CTP-49)")
			updatePullRequestSpec(ctx, key, func(pr *promoterv1alpha1.PullRequest) {
				pr.Spec.Commit.Message = "Promote\n\nSource-sha: abc"
			})

			By("Verifying the label sets differed, so the evaluation was not skipped and the labels were applied (PR-22, PR-41)")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
				expectReadyForGeneration(g, pullRequest)
				g.Expect(pullRequest.Status.AppliedLabels).To(ConsistOf("lgtm", "approved"))
				g.Expect(prSkipSCMInfo(g, ctx, gitRepo, pullRequest).Labels).To(ConsistOf("lgtm", "approved"))
			}, constants.EventuallyTimeout).Should(Succeed())
			if !appliedAtCreate {
				records, err := scmOps(ctx, gitRepo, since)
				Expect(err).NotTo(HaveOccurred())
				Expect(countOps(records, scmOpFindOpen)).To(BeNumerically(">=", 1), "PR-23: find open pull request")
				Expect(countOps(records, scmOpLabels)).To(BeNumerically(">=", 1), "PR-41: add labels")
				Expect(countOps(records, scmOpUpdate)).To(BeZero(), "the spec is Synced, so no update pull request (PR-28): %v", records)
			}
		})

		It("evaluates a spec change of a PullRequest without status.id even when its stored digest matches the spec (PR-22, PR-3)", func() {
			// The provider's Secret does not exist, so every evaluation that reaches PR-23 fails at resolution and the
			// pull request is never created. With status.scmSyncedSpecDigest set to the spec's digest by another client,
			// every condition of PR-22 holds except a non-empty status.id: an evaluation that skipped would succeed (Ready
			// True) without resolving the provider; one that does not skip fails with PR-3's error.
			_, pullRequest, key := prSkipCreate(ctx, "prskip-no-id", func(_ *promoterv1alpha1.PullRequest, provider *promoterv1alpha1.ScmProvider) {
				provider.Spec.SecretRef = &v1.LocalObjectReference{Name: "prskip-missing-secret"}
			})

			By("Waiting for the first evaluation to fail without creating the pull request")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
				g.Expect(pullRequest.Status.ID).To(BeEmpty())
				ready := meta.FindStatusCondition(pullRequest.Status.Conditions, string(conditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.ObservedGeneration).To(Equal(pullRequest.Generation))
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Message).To(ContainSubstring("failed to get PullRequest provider: "))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Recording the digest of the current title and description in the status, as another client could")
			digest := prSkipDigest(pullRequest.Spec.Title, pullRequest.Spec.Description)
			ctpTrigPatchPRStatus(ctx, key, map[string]any{"scmSyncedSpecDigest": digest})
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
				g.Expect(pullRequest.Status.SCMSyncedSpecDigest).To(Equal(digest))
			}, constants.EventuallyTimeout).Should(Succeed())
			previousGeneration := pullRequest.Generation

			By("Changing only spec.commit.message")
			updatePullRequestSpec(ctx, key, func(pr *promoterv1alpha1.PullRequest) {
				pr.Spec.Commit.Message = "only the merge commit message changed"
			})

			By("Verifying the evaluation of the new generation was not skipped: it resolved the provider and failed")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
				g.Expect(pullRequest.Generation).To(BeNumerically(">", previousGeneration))
				ready := meta.FindStatusCondition(pullRequest.Status.Conditions, string(conditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.ObservedGeneration).To(Equal(pullRequest.Generation))
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse),
					"PR-22 does not apply while status.id is empty, so the evaluation must resolve the provider (PR-23)")
				g.Expect(ready.Reason).To(Equal(string(conditions.ReconciliationError)))
				g.Expect(ready.Message).To(ContainSubstring("failed to get PullRequest provider: "))
			}, constants.EventuallyTimeout).Should(Succeed())
			Expect(pullRequest.Status.ID).To(BeEmpty())
			Expect(pullRequest.Status.SCMSyncedSpecDigest).To(Equal(digest), "the stored digest is kept (PR-72)")
		})
	})

	Context("Outcomes another client records on an open PullRequest (Terminal and Finalized)", func() {
		DescribeTable("deletes the PullRequest at once and settles it with the SCM only when the outcome is not Finalized",
			func(withMergedTargetSha bool) {
				// The requeue keeps periodic evaluations out; only PR-80's triggers drive the chain (PR-82).
				setPullRequestRequeueDuration(ctx, time.Hour)
				gitRepo, pullRequest, key := prSkipCreateOpen(ctx, "prskip-outcome", nil)
				// The deletion chain ends with our finalizer removed; a test finalizer keeps the object to look at.
				release := retainPullRequest(ctx, key)

				By("Merging the pull request on the SCM, outside the promoter")
				scmPullRequestAction(ctx, gitRepo, pullRequest, scmserver.PullRequestAction{Action: "merge"})
				mergedTargetSha := scmBranchHead(ctx, gitRepo, pullRequest.Spec.TargetBranch)
				since := time.Now()

				By("Recording the merge in the PullRequest's status, without a spec change")
				outcome := map[string]any{"state": string(promoterv1alpha1.PullRequestMerged)}
				if withMergedTargetSha {
					outcome["mergedTargetSha"] = mergedTargetSha
				}
				ctpTrigPatchPRStatus(ctx, key, outcome)

				By("Verifying the controller deleted it (merged is Terminal with or without a SHA: PR-80 item 4, PR-21) and released it with the merge SHA recorded")
				Eventually(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, key, &pr)).To(Succeed())
					g.Expect(pr.DeletionTimestamp).NotTo(BeNil())
					g.Expect(pr.Finalizers).NotTo(ContainElement(promoterv1alpha1.PullRequestFinalizer))
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestMerged))
					g.Expect(pr.Status.MergedTargetSha).To(Equal(mergedTargetSha))
				}, constants.EventuallyTimeout).Should(Succeed())

				records, err := scmOps(ctx, gitRepo, since)
				Expect(err).NotTo(HaveOccurred())
				if withMergedTargetSha {
					By("Verifying no SCM call was made: merged with a SHA is Finalized (PR-21, PR-11, PR-10)")
					Expect(records).To(BeEmpty(), "pull request operations after recording a Finalized outcome")
					Consistently(func(g Gomega) {
						g.Expect(scmOpCount(g, ctx, gitRepo, since)).To(BeZero())
					}, 2*time.Second, 200*time.Millisecond).Should(Succeed())
				} else {
					By("Verifying the deletion lane asked the SCM for the SHA: merged without a SHA is not Finalized (PR-12, PR-15)")
					Expect(countOps(records, scmOpGet)).To(BeNumerically(">=", 1))
					Expect(countOps(records, scmOpFindOpen, scmOpCreate, scmOpUpdate, scmOpMerge, scmOpClose, scmOpLabels)).To(BeZero(),
						"SCM pull request operations: %v", records)
				}

				release()
				expectPullRequestGone(ctx, key)
			},
			Entry("merged with mergedTargetSha: released without any SCM call", true),
			Entry("merged without mergedTargetSha: the deletion lane gets the pull request to record the SHA", false),
		)
	})

	Context("Changes that are not evaluation triggers (PR-84)", func() {
		It("makes no SCM call when only the metadata of a live PullRequest changes: a finalizer, a label, an annotation (PR-80, PR-84)", func() {
			const testFinalizer = "promoter.argoproj.io/test-prskip"
			// An evaluation of an unchanged open PullRequest would call find open pull request (PR-22 needs a new
			// generation), so any evaluation these changes caused would show in the request log before the next
			// periodic one, which the requeue keeps an hour away.
			setPullRequestRequeueDuration(ctx, time.Hour)
			gitRepo, _, key := prSkipCreateOpen(ctx, "prskip-metadata", nil)
			DeferCleanup(func(ctx SpecContext) {
				var pr promoterv1alpha1.PullRequest
				if err := k8sClient.Get(ctx, key, &pr); err != nil {
					return
				}
				base := pr.DeepCopy()
				if controllerutil.RemoveFinalizer(&pr, testFinalizer) {
					_ = k8sClient.Patch(ctx, &pr, client.MergeFrom(base))
				}
			})
			expectNoSCMCall := func(since time.Time) {
				GinkgoHelper()
				Consistently(func(g Gomega) {
					records, err := scmOps(ctx, gitRepo, since)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(records).To(BeEmpty(), "pull request operations after a metadata-only change")
				}, 3*time.Second, 200*time.Millisecond).Should(Succeed())
			}

			By("Adding a finalizer, a Kubernetes label and an annotation")
			since := time.Now()
			prSkipPatchMetadata(ctx, key, func(pr *promoterv1alpha1.PullRequest) {
				controllerutil.AddFinalizer(pr, testFinalizer)
				if pr.Labels == nil {
					pr.Labels = map[string]string{}
				}
				pr.Labels["prskip.promoter.argoproj.io/touched"] = "true"
				if pr.Annotations == nil {
					pr.Annotations = map[string]string{}
				}
				pr.Annotations["prskip.promoter.argoproj.io/touched"] = "true"
			})
			expectNoSCMCall(since)

			By("Removing the finalizer again")
			since = time.Now()
			prSkipPatchMetadata(ctx, key, func(pr *promoterv1alpha1.PullRequest) {
				controllerutil.RemoveFinalizer(pr, testFinalizer)
			})
			expectNoSCMCall(since)
		})
	})
})
