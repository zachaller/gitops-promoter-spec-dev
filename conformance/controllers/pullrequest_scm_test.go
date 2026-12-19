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

// PullRequest scenarios that change the pull request on the SCM outside the promoter, or that check which pull
// request operations the promoter calls (pull-request.md PR-95). See scmtraffic_test.go.

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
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

// createOpenPullRequest creates a PullRequest (with its Secret, ScmProvider and GitRepository) and waits until the
// promoter has opened it on the SCM and reports Ready for the current generation.
func createOpenPullRequest(ctx context.Context, stem string) (*promoterv1alpha1.GitRepository, *promoterv1alpha1.PullRequest, types.NamespacedName) {
	GinkgoHelper()
	name, scmSecret, scmProvider, gitRepo, pullRequest := pullRequestResources(ctx, stem)
	key := types.NamespacedName{Name: name, Namespace: "default"}

	Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
	Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
	Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
	Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

	By("Waiting for the PullRequest to be open and reconciled")
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
		g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
		g.Expect(pullRequest.Status.ID).NotTo(BeEmpty())
		expectReadyForGeneration(g, pullRequest)
	}, constants.EventuallyTimeout).Should(Succeed())
	return gitRepo, pullRequest, key
}

func expectReadyForGeneration(g Gomega, pr *promoterv1alpha1.PullRequest) {
	readyCond := meta.FindStatusCondition(pr.Status.Conditions, string(conditions.Ready))
	g.Expect(readyCond).NotTo(BeNil())
	g.Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(readyCond.ObservedGeneration).To(Equal(pr.Generation))
}

// updatePullRequestSpec applies change to the live PullRequest at key, retrying on conflicts.
func updatePullRequestSpec(ctx context.Context, key types.NamespacedName, change func(*promoterv1alpha1.PullRequest)) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var pr promoterv1alpha1.PullRequest
		g.Expect(k8sClient.Get(ctx, key, &pr)).To(Succeed())
		change(&pr)
		g.Expect(k8sClient.Update(ctx, &pr)).To(Succeed())
	}, constants.EventuallyTimeout).Should(Succeed())
}

func expectPullRequestGone(ctx context.Context, key types.NamespacedName) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var pr promoterv1alpha1.PullRequest
		err := k8sClient.Get(ctx, key, &pr)
		g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "PullRequest %s still exists", key.Name)
	}, constants.EventuallyTimeout).Should(Succeed())
}

var _ = Describe("PullRequest Controller SCM traffic", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("When the PR is already open and nothing has changed", func() {
		It("should not repeat SCM Update calls on every periodic requeue once synced", func() {
			// PR-28: periodic re-evaluations of an unchanged open pull request MUST NOT call update pull request.
			// The requeue must be short before the first evaluation: a new requeue duration only applies from the
			// next evaluation's own return.
			setPullRequestRequeueDuration(ctx, 200*time.Millisecond)
			gitRepo, pullRequest, _ := createOpenPullRequest(ctx, "steady-state-no-update")
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, pullRequest) })
			since := time.Now()

			By("Waiting for several periodic evaluations (each one calls find open pull request)")
			Eventually(func(g Gomega) {
				g.Expect(scmOpCount(g, ctx, gitRepo, since, scmOpFindOpen)).To(BeNumerically(">=", 3))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying none of them changed the pull request on the SCM")
			Expect(scmOpCount(Default, ctx, gitRepo, since, scmWriteOps...)).To(BeZero(),
				"update pull request (or another write) should not be called for a spec that is already synced")
		})
	})

	Context("When SCM-irrelevant spec changes occur on an open PR", func() {
		var (
			gitRepo     *promoterv1alpha1.GitRepository
			pullRequest *promoterv1alpha1.PullRequest
			key         types.NamespacedName
		)

		BeforeEach(func() {
			// Keep periodic evaluations out of the Consistently windows below.
			setPullRequestRequeueDuration(ctx, time.Hour)
			gitRepo, pullRequest, key = createOpenPullRequest(ctx, "scm-irrelevant-spec")
		})

		AfterEach(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pullRequest))).To(Succeed())
		})

		expectSkippedWithoutSCMCall := func(since time.Time) {
			GinkgoHelper()
			// PR-22: no SCM call at all, not even find open pull request.
			Consistently(func(g Gomega) {
				g.Expect(scmOpCount(g, ctx, gitRepo, since)).To(BeZero())
			}, 3*time.Second, 200*time.Millisecond).Should(Succeed())

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
				expectReadyForGeneration(g, pullRequest)
			}, constants.EventuallyTimeout).Should(Succeed())
		}

		It("should not hit SCM when only spec.commit.message changes", func() {
			since := time.Now()
			updatePullRequestSpec(ctx, key, func(pr *promoterv1alpha1.PullRequest) {
				pr.Spec.Commit.Message = "updated merge commit message with trailers"
			})
			expectSkippedWithoutSCMCall(since)
		})

		It("should not hit SCM when only spec.mergeSha changes while open", func() {
			since := time.Now()
			updatePullRequestSpec(ctx, key, func(pr *promoterv1alpha1.PullRequest) {
				pr.Spec.MergeSha = "fedcba9876543210fedcba9876543210fedcba98"
			})
			expectSkippedWithoutSCMCall(since)
		})

		It("should still hit SCM when spec.title changes", func() {
			since := time.Now()
			updatePullRequestSpec(ctx, key, func(pr *promoterv1alpha1.PullRequest) {
				pr.Spec.Title += "-updated"
			})

			// PR-23 and PR-28: a title change is not Synced, so the promoter finds the pull request and updates it.
			Eventually(func(g Gomega) {
				records, err := scmOps(ctx, gitRepo, since)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(countOps(records, scmOpFindOpen)).To(BeNumerically(">=", 1))
				g.Expect(countOps(records, scmOpUpdate)).To(BeNumerically(">=", 1))
			}, constants.EventuallyTimeout).Should(Succeed())
			Eventually(func(g Gomega) {
				info, err := scmPullRequest(ctx, gitRepo, pullRequest)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(info.Title).To(Equal("Initial Title-updated"))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Context("When a controller-initiated merge/close already completed on the provider but status was not persisted", func() {
		var (
			gitRepo     *promoterv1alpha1.GitRepository
			pullRequest *promoterv1alpha1.PullRequest
			key         types.NamespacedName
		)

		BeforeEach(func() {
			gitRepo, pullRequest, key = createOpenPullRequest(ctx, "lost-status-recovery")
		})

		It("should recover mergedTargetSha via Get-by-ID before deleting when the merge response omitted it", func() {
			// The deletion lane persists mergedTargetSha and a later evaluation releases the finalizer, so without
			// another finalizer the object is gone almost at once. Retain it so the status can be checked.
			release := retainPullRequest(ctx, key)

			By("Merging the PR on the SCM, as an accepted asynchronous merge would, without the promoter seeing a merge response")
			scmPullRequestAction(ctx, gitRepo, pullRequest, scmserver.PullRequestAction{Action: "merge"})
			mergedTargetSha := scmBranchHead(ctx, gitRepo, pullRequest.Spec.TargetBranch)

			By("Setting spec.state to merged while status still reflects the pre-sync open state")
			updatePullRequestSpec(ctx, key, func(pr *promoterv1alpha1.PullRequest) {
				pr.Spec.State = promoterv1alpha1.PullRequestMerged
			})

			By("Verifying get pull request records mergedTargetSha before the PullRequest is deleted (PR-12)")
			expectReleasedAsMerged(ctx, key, mergedTargetSha)
			release()
			expectPullRequestGone(ctx, key)
		})

		It("should recover and delete the PR when spec.state=closed but the PR is already gone from the provider", func() {
			By("Removing the PR from the SCM, as if it was closed and then deleted")
			scmPullRequestAction(ctx, gitRepo, pullRequest, scmserver.PullRequestAction{Action: "delete"})

			By("Setting spec.state to closed (as the ChangeTransferPolicy controller would have done)")
			updatePullRequestSpec(ctx, key, func(pr *promoterv1alpha1.PullRequest) {
				pr.Spec.State = promoterv1alpha1.PullRequestClosed
			})

			By("Verifying the PullRequest is cleaned up, not stuck trying to close it again (PR-21, PR-12)")
			expectPullRequestGone(ctx, key)
		})
	})

	Context("When the SCM completes a merge asynchronously", func() {
		It("should not close the PR while the SCM still reports it open after the merge", func() {
			gitRepo, pullRequest, key := createOpenPullRequest(ctx, "async-merge")
			// Each evaluation while the SCM reports the PR open fails (PR-12), and the retries back off (C-15) to the
			// shipped slowDelay of 5 minutes after a few attempts; how many fit before the merge below depends on the
			// implementation's speed. Hold the object with a second finalizer and release it after the merge: that
			// change triggers an evaluation (PR-80 item 6) whatever back-off has built up.
			release := retainPullRequest(ctx, key)
			since := time.Now()

			By("Recording status.state merged while the SCM still reports the PR open, like an accepted Azure DevOps completion")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
				pullRequest.Status.State = promoterv1alpha1.PullRequestMerged
				g.Expect(k8sClient.Status().Update(ctx, pullRequest)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying the PR stays open on the SCM and the PullRequest keeps waiting while terminating (PR-12)")
			Consistently(func(g Gomega) {
				info, err := scmPullRequest(ctx, gitRepo, pullRequest)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(info.State).To(Equal("open"))
				g.Expect(scmOpCount(g, ctx, gitRepo, since, scmOpClose)).To(BeZero())

				var current promoterv1alpha1.PullRequest
				g.Expect(k8sClient.Get(ctx, key, &current)).To(Succeed())
				g.Expect(current.Status.State).To(Equal(promoterv1alpha1.PullRequestMerged))
			}, 3*time.Second, 200*time.Millisecond).Should(Succeed())

			By("Completing the merge on the SCM")
			scmPullRequestAction(ctx, gitRepo, pullRequest, scmserver.PullRequestAction{Action: "merge"})

			By("Verifying the PullRequest is released once the SCM reports it merged")
			release()
			expectPullRequestGone(ctx, key)
			info, err := scmPullRequest(ctx, gitRepo, pullRequest)
			Expect(err).NotTo(HaveOccurred())
			Expect(info.State).To(Equal("merged"))
		})
	})

	Context("When a PullRequest is externally merged or closed", func() {
		var (
			name        string
			gitRepo     *promoterv1alpha1.GitRepository
			pullRequest *promoterv1alpha1.PullRequest
			key         types.NamespacedName
		)

		BeforeEach(func() {
			gitRepo, pullRequest, key = createOpenPullRequest(ctx, "externally-merged-or-closed")
			name = key.Name
		})

		It("should set merged-or-closed then resolve to unknown and delete the PR when not found on provider", func() {
			By("Removing the PR from the SCM")
			scmPullRequestAction(ctx, gitRepo, pullRequest, scmserver.PullRequestAction{Action: "delete"})

			By("Triggering an evaluation by changing the PR spec")
			triggerPRReconcile(ctx, key, pullRequest)

			By("Verifying the PullRequest is deleted after terminal resolution (PR-25, PR-21, PR-12)")
			expectPullRequestGone(ctx, key)

			By("Verifying a PullRequestExternallyMergedOrClosed event was emitted")
			Eventually(func(g Gomega) {
				var eventList v1.EventList
				g.Expect(k8sClient.List(ctx, &eventList, client.InNamespace("default"))).To(Succeed())
				expectEventEmitted(g, hasEventWithReason(eventList, name, constants.PullRequestExternallyMergedOrClosedReason))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should report an error instead of closing a PR that Get reports open after FindOpen missed it", func() {
			// find open pull request missing a pull request that is still open is a provider bug (issue #2371: GitHub
			// resolves the head filter to a same-owner parent repository), not evidence that it was merged or closed.
			// Closing it starts a create/close loop, so the contradiction must surface as an error (PR-13).
			releasePullRequestFinalizerOnCleanup(key)
			since := time.Now()

			By("Making the list endpoints miss the PR while it stays open")
			scmPullRequestAction(ctx, gitRepo, pullRequest, scmserver.PullRequestAction{Action: "hide"})
			triggerPRReconcile(ctx, key, pullRequest)

			By("Verifying the PR on the SCM was never closed")
			Consistently(func(g Gomega) {
				info, err := scmPullRequest(ctx, gitRepo, pullRequest)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(info.State).To(Equal("open"))
				g.Expect(scmOpCount(g, ctx, gitRepo, since, scmOpClose)).To(BeZero())
			}, 3*time.Second, 200*time.Millisecond).Should(Succeed())

			By("Verifying the contradiction is reported on the PullRequest")
			expectPullRequestHeldWithReconciliationError(key)
		})

		It("should set state merged and mergedTargetSha when externally merged on provider", func() {
			// The evaluation that learns about the merge persists status and a later one releases the finalizer, so
			// without another finalizer the object is gone almost at once. Retain it so the status can be checked.
			release := retainPullRequest(ctx, key)

			By("Merging the PR on the SCM")
			scmPullRequestAction(ctx, gitRepo, pullRequest, scmserver.PullRequestAction{Action: "merge"})
			mergedTargetSha := scmBranchHead(ctx, gitRepo, pullRequest.Spec.TargetBranch)

			By("Triggering an evaluation by changing the PR spec")
			triggerPRReconcile(ctx, key, pullRequest)

			By("Verifying state merged and the SCM-reported mergedTargetSha were persisted before deletion (PR-12)")
			expectReleasedAsMerged(ctx, key, mergedTargetSha)
			release()
			expectPullRequestGone(ctx, key)
		})

		It("should record the merge sha when the resource is deleted before the external merge is observed", func() {
			// The deletion evaluation is the first to run after the merge, so the merge SHA is only recoverable if the
			// deletion lane asks the SCM before releasing the finalizer (PR-12, PR-16).
			release := retainPullRequest(ctx, key)

			By("Merging the PR on the SCM without the promoter observing it")
			scmPullRequestAction(ctx, gitRepo, pullRequest, scmserver.PullRequestAction{Action: "merge"})
			mergedTargetSha := scmBranchHead(ctx, gitRepo, pullRequest.Spec.TargetBranch)

			By("Deleting the PullRequest resource")
			Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
			Expect(k8sClient.Delete(ctx, pullRequest)).To(Succeed())

			By("Verifying deletion recorded the merged state and SHA before releasing the object")
			expectReleasedAsMerged(ctx, key, mergedTargetSha)
			release()
			expectPullRequestGone(ctx, key)
		})
	})

	Context("When deleting a PullRequest that already has an SCM PR but is blocked by another finalizer", func() {
		const blockingFinalizer = "promoter.argoproj.io/test-will-not-remove"

		var (
			gitRepo     *promoterv1alpha1.GitRepository
			pullRequest *promoterv1alpha1.PullRequest
			key         types.NamespacedName
		)

		BeforeEach(func() {
			gitRepo, pullRequest, key = createOpenPullRequest(ctx, "delete-blocked-finalizer")
			Expect(pullRequest.Finalizers).To(ContainElement(promoterv1alpha1.PullRequestFinalizer))

			By("Adding a finalizer that will not be removed, simulating another controller retaining the object")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
				base := pullRequest.DeepCopy()
				controllerutil.AddFinalizer(pullRequest, blockingFinalizer)
				g.Expect(k8sClient.Patch(ctx, pullRequest, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		AfterEach(func() {
			Eventually(func(g Gomega) {
				var pr promoterv1alpha1.PullRequest
				err := k8sClient.Get(ctx, key, &pr)
				if k8serrors.IsNotFound(err) {
					return
				}
				g.Expect(err).NotTo(HaveOccurred())
				base := pr.DeepCopy()
				if !controllerutil.RemoveFinalizer(&pr, blockingFinalizer) {
					return
				}
				g.Expect(client.IgnoreNotFound(k8sClient.Patch(ctx, &pr, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})))).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should close the SCM PR, set status closed when status syncs, and not spam FindOpen while terminating", func() {
			// PR-12: closed must be persisted while our finalizer is still on the object. That state can last only a
			// few milliseconds, so watch for it (a watch sees every resourceVersion) and start before the Delete.
			closedStatusObserved := watchPullRequestStatus(ctx, key, func(pr *promoterv1alpha1.PullRequest) bool {
				return pr.Status.State == promoterv1alpha1.PullRequestClosed &&
					controllerutil.ContainsFinalizer(pr, promoterv1alpha1.PullRequestFinalizer)
			})

			By("Deleting the PullRequest (the object remains until the blocking finalizer is cleared)")
			deletedAt := time.Now()
			Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
			Expect(k8sClient.Delete(ctx, pullRequest)).To(Succeed())

			By("Waiting for closed status to be persisted while the promoter finalizer is still held")
			var observedStatus promoterv1alpha1.PullRequestStatus
			Eventually(closedStatusObserved, constants.EventuallyTimeout).Should(Receive(&observedStatus),
				"closed status should be persisted before the promoter finalizer is released")

			By("Waiting for the promoter's finalizer to be removed while the blocking one stays")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
				g.Expect(pullRequest.DeletionTimestamp).ToNot(BeNil())
				g.Expect(pullRequest.Finalizers).NotTo(ContainElement(promoterv1alpha1.PullRequestFinalizer))
				g.Expect(pullRequest.Finalizers).To(ContainElement(blockingFinalizer))
				g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestClosed))
			}, constants.EventuallyTimeout).Should(Succeed())
			releasedAt := time.Now()

			By("Verifying the SCM-side PR was closed by the deletion lane")
			info, err := scmPullRequest(ctx, gitRepo, pullRequest)
			Expect(err).NotTo(HaveOccurred())
			Expect(info.State).To(Equal("closed"))

			By("Verifying the deletion lane called neither find open pull request nor any other live-lane operation (PR-15)")
			records, err := scmOps(ctx, gitRepo, deletedAt)
			Expect(err).NotTo(HaveOccurred())
			Expect(countOps(records, scmOpFindOpen, scmOpCreate, scmOpUpdate, scmOpMerge, scmOpLabels)).To(BeZero(),
				"SCM pull request operations during deletion: %v", records)
			Expect(countOps(records, scmOpClose)).To(BeNumerically(">=", 1))

			// Once the promoter finalizer is released this controller is done with the object, even though the
			// blocking finalizer keeps it around (PR-10).
			By("Verifying a spec change on the terminating object is rejected by CEL immutability")
			Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
			base := pullRequest.DeepCopy()
			pullRequest.Spec.Title += "-bumped"
			err = k8sClient.Patch(ctx, pullRequest, client.MergeFrom(base))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec is immutable"))

			By("Verifying no SCM call is made for the released object")
			Consistently(func(g Gomega) {
				g.Expect(scmOpCount(g, ctx, gitRepo, releasedAt)).To(BeZero())
			}, 2*time.Second, 200*time.Millisecond).Should(Succeed())
		})
	})
})

var _ = Describe("PullRequest SCM labels", func() {
	const thirdPartyLabel = "tide/merge"

	var (
		ctx         context.Context
		gitRepo     *promoterv1alpha1.GitRepository
		pullRequest *promoterv1alpha1.PullRequest
		key         types.NamespacedName
	)

	BeforeEach(func() {
		if !scmSupportsLabels() {
			Skip("the selected provider has no pull request labels")
		}
		ctx = context.Background()
		gitRepo, pullRequest, key = createOpenPullRequest(ctx, "scm-labels")
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pullRequest) })

		By("Applying lgtm and approved")
		updatePullRequestSpec(ctx, key, func(pr *promoterv1alpha1.PullRequest) {
			pr.Spec.Labels = []string{"lgtm", "approved"}
		})
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
			g.Expect(pullRequest.Status.AppliedLabels).To(ConsistOf("lgtm", "approved"))
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	scmLabels := func(g Gomega) []string {
		info, err := scmPullRequest(ctx, gitRepo, pullRequest)
		g.Expect(err).NotTo(HaveOccurred())
		return info.Labels
	}

	It("applies and retracts SCM labels", func() {
		Expect(scmLabels(Default)).To(ConsistOf("lgtm", "approved"))

		By("Verifying label operations stop once the label sets are equal (PR-42)")
		since := time.Now()
		Consistently(func(g Gomega) {
			g.Expect(scmOpCount(g, ctx, gitRepo, since, scmOpLabels)).To(BeZero())
		}, 2*time.Second, 200*time.Millisecond).Should(Succeed())

		By("Retracting every label")
		since = time.Now()
		updatePullRequestSpec(ctx, key, func(pr *promoterv1alpha1.PullRequest) { pr.Spec.Labels = nil })
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
			g.Expect(pullRequest.Status.AppliedLabels).To(BeEmpty())
			g.Expect(scmLabels(g)).To(BeEmpty())
		}, constants.EventuallyTimeout).Should(Succeed())
		Expect(scmOpCount(Default, ctx, gitRepo, since, scmOpLabels)).To(BeNumerically(">", 0))
	})

	It("re-applies labels removed externally on the SCM", func() {
		if !scmReportsLabels() {
			Skip("the selected provider does not report labels, so the promoter cannot see them removed (PR-40)")
		}
		By("Removing lgtm on the SCM")
		scmPullRequestAction(ctx, gitRepo, pullRequest, scmserver.PullRequestAction{Action: "set-labels", Labels: []string{"approved"}})

		By("Changing the title so the promoter refreshes from the SCM (PR-40, PR-41)")
		since := time.Now()
		updatePullRequestSpec(ctx, key, func(pr *promoterv1alpha1.PullRequest) { pr.Spec.Title += " " })

		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
			g.Expect(pullRequest.Status.AppliedLabels).To(ConsistOf("lgtm", "approved"))
			g.Expect(scmLabels(g)).To(ConsistOf("lgtm", "approved"))
		}, constants.EventuallyTimeout).Should(Succeed())
		Expect(scmOpCount(Default, ctx, gitRepo, since, scmOpLabels)).To(BeNumerically(">", 0))
	})

	It("leaves third-party SCM labels alone during reconcile", func() {
		By("Adding a third-party label on the SCM")
		scmPullRequestAction(ctx, gitRepo, pullRequest, scmserver.PullRequestAction{
			Action: "set-labels", Labels: []string{"lgtm", "approved", thirdPartyLabel},
		})

		By("Changing the title so the promoter refreshes from the SCM")
		since := time.Now()
		updatePullRequestSpec(ctx, key, func(pr *promoterv1alpha1.PullRequest) { pr.Spec.Title += " " })

		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
			expectReadyForGeneration(g, pullRequest)
			g.Expect(scmOpCount(g, ctx, gitRepo, since, scmOpUpdate)).To(BeNumerically(">", 0))
		}, constants.EventuallyTimeout).Should(Succeed())

		Expect(pullRequest.Status.AppliedLabels).To(ConsistOf("lgtm", "approved"))
		Expect(scmLabels(Default)).To(ConsistOf("lgtm", "approved", thirdPartyLabel))
		Expect(scmOpCount(Default, ctx, gitRepo, since, scmOpLabels)).To(BeZero(),
			"the label sets are equal after the refresh, so no label operation is called (PR-42)")
	})

	It("removes retracted promoter labels but leaves third-party labels on the SCM", func() {
		By("Adding a third-party label on the SCM")
		scmPullRequestAction(ctx, gitRepo, pullRequest, scmserver.PullRequestAction{
			Action: "set-labels", Labels: []string{"lgtm", "approved", thirdPartyLabel},
		})

		By("Retracting approved")
		since := time.Now()
		updatePullRequestSpec(ctx, key, func(pr *promoterv1alpha1.PullRequest) { pr.Spec.Labels = []string{"lgtm"} })

		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key, pullRequest)).To(Succeed())
			g.Expect(pullRequest.Status.AppliedLabels).To(ConsistOf("lgtm"))
			g.Expect(scmLabels(g)).To(ConsistOf("lgtm", thirdPartyLabel))
		}, constants.EventuallyTimeout).Should(Succeed())
		Expect(scmOpCount(Default, ctx, gitRepo, since, scmOpLabels)).To(BeNumerically(">", 0))
	})
})
