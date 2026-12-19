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

import (
	"context"
	_ "embed"
	"slices"
	"strings"
	"time"

	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/conditions"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"k8s.io/apimachinery/pkg/api/meta"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/settings"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/utils"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

//go:embed testdata/PullRequest.yaml
var testPullRequestYAML string

var _ = Describe("PullRequest Controller", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("When unmarshalling the test data", func() {
		It("should unmarshal the PullRequest resource", func() {
			err := unmarshalYamlStrict(testPullRequestYAML, &promoterv1alpha1.PullRequest{})
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Context("When reconciling a resource", func() {
		var name string
		var scmSecret *v1.Secret
		var scmProvider *promoterv1alpha1.ScmProvider
		var gitRepo *promoterv1alpha1.GitRepository
		var pullRequest *promoterv1alpha1.PullRequest
		var typeNamespacedName types.NamespacedName

		Context("When updating title then merging", func() {
			BeforeEach(func() {
				By("Creating test resources")
				name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "update-title-merge")

				// Override branches to use ones that exist in the test git server setup
				pullRequest.Spec.TargetBranch = testBranchDevelopment
				pullRequest.Spec.SourceBranch = testBranchDevelopmentNext

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

				By("Waiting for PullRequest to be open")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pullRequest.Status.ID).ToNot(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should successfully reconcile the resource when updating title then merging", func() {
				By("Reconciling updating of the PullRequest")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					pullRequest.Spec.Title = "Updated Title"
					g.Expect(k8sClient.Update(ctx, pullRequest)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Spec.Title).To(Equal("Updated Title"))
					readyCond := meta.FindStatusCondition(pullRequest.Status.Conditions, string(conditions.Ready))
					g.Expect(readyCond).NotTo(BeNil())
					g.Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
					g.Expect(readyCond.ObservedGeneration).To(Equal(pullRequest.Generation))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Reconciling merging of the PullRequest")
				mergeSha := getGitBranchSHA(ctx, gitRepo, pullRequest.Spec.SourceBranch)
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					pullRequest.Spec.MergeSha = mergeSha
					pullRequest.Spec.State = promoterv1alpha1.PullRequestMerged
					g.Expect(k8sClient.Update(ctx, pullRequest)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, pullRequest)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When closing", func() {
			BeforeEach(func() {
				By("Creating test resources")
				name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "update-title-close")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

				By("Waiting for PullRequest to be open")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should successfully reconcile the resource when closing", func() {
				By("Reconciling closing of the PullRequest")
				Eventually(func(g Gomega) {
					_ = k8sClient.Get(ctx, typeNamespacedName, pullRequest)
					pullRequest.Spec.State = "closed"
					g.Expect(k8sClient.Update(ctx, pullRequest)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, pullRequest)
					g.Expect(err).To(HaveOccurred())
					g.Expect(err.Error()).To(ContainSubstring("pullrequests.promoter.argoproj.io \"" + name + "\" not found"))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying a PullRequestClosed event was emitted")
				Eventually(func(g Gomega) {
					var eventList v1.EventList
					g.Expect(k8sClient.List(ctx, &eventList, client.InNamespace("default"))).To(Succeed())
					expectEventEmitted(g, hasEventWithReason(eventList, name, constants.PullRequestClosedReason))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})
	})

	Context("When reconciling a resource with a bad configuration", func() {
		var name string
		var scmSecret *v1.Secret
		var scmProvider *promoterv1alpha1.ScmProvider
		var gitRepo *promoterv1alpha1.GitRepository
		var pullRequest *promoterv1alpha1.PullRequest
		var typeNamespacedName types.NamespacedName

		Context("When ScmProvider has missing secret", func() {
			BeforeEach(func() {
				By("Creating test resources with bad configuration")
				name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "bad-configuration-no-scm-secret")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				scmProvider.Spec.SecretRef = &v1.LocalObjectReference{Name: "non-existing-secret"}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())
			})

			It("should successfully reconcile the resource and update conditions with the error", func() {
				By("Checking the PullRequest status conditions have an error condition")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Status.Conditions).To(HaveLen(1))
					g.Expect(pullRequest.Status.Conditions[0].Type).To(Equal(string(conditions.Ready)))
					g.Expect(meta.IsStatusConditionFalse(pullRequest.Status.Conditions, string(conditions.Ready))).To(BeTrue())
					g.Expect(pullRequest.Status.Conditions[0].Reason).To(Equal(string(conditions.ReconciliationError)))
					g.Expect(pullRequest.Status.Conditions[0].Message).NotTo(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When merge SHA is invalid", func() {
			BeforeEach(func() {
				if !scmTarget.mergeGuardsHeadSha() {
					Skip("provider merges regardless of the expected head SHA")
				}

				By("Creating test resources with invalid merge SHA")
				name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "merge-error-message-test")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				// Set an invalid merge SHA that won't match the actual source branch HEAD
				pullRequest.Spec.MergeSha = "0000000000000000000000000000000000000000"

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

				By("Waiting for PullRequest to be created and open")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pullRequest.Status.ID).ToNot(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			AfterEach(func() {
				if !scmTarget.mergeGuardsHeadSha() {
					return
				}
				By("Cleaning up the PullRequest")
				Expect(k8sClient.Delete(ctx, pullRequest)).To(Succeed())
			})

			It("should report merge error without redundant wrapping", func() {
				By("Attempting to merge the PullRequest with invalid SHA")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					pullRequest.Spec.State = promoterv1alpha1.PullRequestMerged
					g.Expect(k8sClient.Update(ctx, pullRequest)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying the error message is not redundantly wrapped")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Status.Conditions).ToNot(BeEmpty())
					g.Expect(meta.IsStatusConditionFalse(pullRequest.Status.Conditions, string(conditions.Ready))).To(BeTrue())
					g.Expect(pullRequest.Status.Conditions[0].Reason).To(Equal(string(conditions.ReconciliationError)))

					// The error message text is implementation-defined; it must be present and not redundantly wrapped.
					message := pullRequest.Status.Conditions[0].Message
					g.Expect(message).NotTo(BeEmpty())

					// Count occurrences - should not have redundant wrapping
					// The message should be: "Reconciliation failed: failed to merge pull request: <actual error>"
					// NOT: "Reconciliation failed: failed to merge pull request: failed to merge pull request: failed to merge pull request: <actual error>"
					g.Expect(message).ToNot(ContainSubstring("failed to merge pull request: failed to merge pull request"))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying a PullRequestMergeFailed event was emitted")
				Eventually(func(g Gomega) {
					var eventList v1.EventList
					g.Expect(k8sClient.List(ctx, &eventList, client.InNamespace("default"))).To(Succeed())
					expectEventEmitted(g, hasEventWithReason(eventList, name, constants.PullRequestMergeFailedReason))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})
	})

	Context("When attempting to create a PullRequest with invalid initial state", func() {
		Context("When spec.state is set to 'merged'", func() {
			It("should fail to create a PullRequest with spec.state set to 'merged'", func() {
				By("Attempting to create a PullRequest with spec.state='merged' and empty status.id")

				_, scmSecret, scmProvider, gitRepo, pullRequest := pullRequestResources(ctx, "create-merged")

				pullRequest.Spec.State = promoterv1alpha1.PullRequestMerged

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())

				By("Verifying the create operation fails due to CEL validation")
				err := k8sClient.Create(ctx, pullRequest)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("Cannot transition to 'closed' or 'merged' state when status.id is empty"))
			})
		})

		Context("When spec.state is set to 'closed'", func() {
			It("should fail to create a PullRequest with spec.state set to 'closed'", func() {
				By("Attempting to create a PullRequest with spec.state='closed' and empty status.id")

				_, scmSecret, scmProvider, gitRepo, pullRequest := pullRequestResources(ctx, "create-closed")

				pullRequest.Spec.State = promoterv1alpha1.PullRequestClosed

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())

				By("Verifying the create operation fails due to CEL validation")
				err := k8sClient.Create(ctx, pullRequest)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("Cannot transition to 'closed' or 'merged' state when status.id is empty"))
			})
		})
	})

	Context("When status.mergedTargetSha is already recorded", func() {
		// These specs exercise CRD CEL validation only, so they run against the controller-free dev
		// envtest cluster. On the main cluster the PullRequest controller would reconcile a merged
		// PullRequest and delete it out from under the assertions.
		const firstSha = "1111111111111111111111111111111111111111"
		const secondSha = "2222222222222222222222222222222222222222"
		var mergedPR *promoterv1alpha1.PullRequest

		BeforeEach(func() {
			prName := utils.KubeSafeUniqueName("merged-target-sha-" + randomString(15))
			mergedPR = &promoterv1alpha1.PullRequest{
				Name: prName, Namespace: "default",
				Spec: promoterv1alpha1.PullRequestSpec{
					RepositoryReference: promoterv1alpha1.ObjectReference{Name: prName},
					Title:               "Initial Title",
					TargetBranch:        "development",
					SourceBranch:        "development-next",
					MergeSha:            "abc123def456789012345678901234567890abcd",
					State:               promoterv1alpha1.PullRequestOpen,
				},
			}
			Expect(k8sClientDev.Create(ctx, mergedPR)).To(Succeed())
			DeferCleanup(func() { _ = k8sClientDev.Delete(ctx, mergedPR) })

			mergedPR.Status.ID = "1"
			mergedPR.Status.State = promoterv1alpha1.PullRequestMerged
			mergedPR.Status.MergedTargetSha = firstSha
			Expect(k8sClientDev.Status().Update(ctx, mergedPR)).To(Succeed())
		})

		It("should reject replacing it with a different SHA", func() {
			mergedPR.Status.MergedTargetSha = secondSha
			err := k8sClientDev.Status().Update(ctx, mergedPR)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("mergedTargetSha is immutable once set"))
		})

		It("should allow a status write that carries the same SHA", func() {
			mergedPR.Status.Url = "https://example.com/pr/1"
			Expect(k8sClientDev.Status().Update(ctx, mergedPR)).To(Succeed())
		})

		It("should reject clearing it", func() {
			mergedPR.Status.MergedTargetSha = ""
			err := k8sClientDev.Status().Update(ctx, mergedPR)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("mergedTargetSha is immutable once set"))
		})
	})

	Context("When status is terminal for spec immutability", func() {
		// CRD CEL validation only — controller-free dev envtest cluster.
		const originalMergeSha = "abc123def456789012345678901234567890abcd"
		const updatedMergeSha = "bbb123def456789012345678901234567890abcd"
		var pr *promoterv1alpha1.PullRequest

		BeforeEach(func() {
			prName := utils.KubeSafeUniqueName("terminal-spec-freeze-" + randomString(15))
			pr = &promoterv1alpha1.PullRequest{
				Name: prName, Namespace: "default",
				Spec: promoterv1alpha1.PullRequestSpec{
					RepositoryReference: promoterv1alpha1.ObjectReference{Name: prName},
					Title:               "Initial Title",
					Description:         "Initial Description",
					TargetBranch:        "development",
					SourceBranch:        "development-next",
					Commit:              promoterv1alpha1.CommitConfiguration{Message: "original trailers"},
					MergeSha:            originalMergeSha,
					State:               promoterv1alpha1.PullRequestOpen,
				},
			}
			Expect(k8sClientDev.Create(ctx, pr)).To(Succeed())
			DeferCleanup(func() { _ = k8sClientDev.Delete(ctx, pr) })

			pr.Status.ID = "1"
			pr.Status.State = promoterv1alpha1.PullRequestOpen
			Expect(k8sClientDev.Status().Update(ctx, pr)).To(Succeed())
		})

		expectSpecUpdateRejected := func() {
			GinkgoHelper()
			Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			pr.Spec.MergeSha = updatedMergeSha
			err := k8sClientDev.Update(ctx, pr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec is immutable"))
		}

		expectSpecUpdateAllowed := func() {
			GinkgoHelper()
			Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			pr.Spec.MergeSha = updatedMergeSha
			Expect(k8sClientDev.Update(ctx, pr)).To(Succeed())
			Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			Expect(pr.Spec.MergeSha).To(Equal(updatedMergeSha))
		}

		DescribeTable("rejects spec changes",
			func(terminalState promoterv1alpha1.PullRequestState) {
				Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
				pr.Status.State = terminalState
				Expect(k8sClientDev.Status().Update(ctx, pr)).To(Succeed())
				expectSpecUpdateRejected()
			},
			Entry("when status is merged-or-closed", promoterv1alpha1.PullRequestMergedOrClosed),
			Entry("when status is merged", promoterv1alpha1.PullRequestMerged),
			Entry("when status is closed", promoterv1alpha1.PullRequestClosed),
		)

		It("allows spec changes when only spec.state is closed and status is still open", func() {
			Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			pr.Spec.State = promoterv1alpha1.PullRequestClosed
			Expect(k8sClientDev.Update(ctx, pr)).To(Succeed())
			Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
			expectSpecUpdateAllowed()
		})
	})

	Context("When status.state reaches a finalized SCM outcome", func() {
		// CRD CEL validation only — controller-free dev envtest cluster.
		var pr *promoterv1alpha1.PullRequest

		BeforeEach(func() {
			prName := utils.KubeSafeUniqueName("terminal-status-freeze-" + randomString(15))
			pr = &promoterv1alpha1.PullRequest{
				Name: prName, Namespace: "default",
				Spec: promoterv1alpha1.PullRequestSpec{
					RepositoryReference: promoterv1alpha1.ObjectReference{Name: prName},
					Title:               "Initial Title",
					TargetBranch:        "development",
					SourceBranch:        "development-next",
					MergeSha:            "abc123def456789012345678901234567890abcd",
					State:               promoterv1alpha1.PullRequestOpen,
				},
			}
			Expect(k8sClientDev.Create(ctx, pr)).To(Succeed())
			DeferCleanup(func() { _ = k8sClientDev.Delete(ctx, pr) })

			pr.Status.ID = "1"
			pr.Status.State = promoterv1alpha1.PullRequestOpen
			Expect(k8sClientDev.Status().Update(ctx, pr)).To(Succeed())
		})

		expectStatusStateUpdateRejected := func(from, to promoterv1alpha1.PullRequestState) {
			GinkgoHelper()
			Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			pr.Status.State = from
			Expect(k8sClientDev.Status().Update(ctx, pr)).To(Succeed())
			Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			pr.Status.State = to
			err := k8sClientDev.Status().Update(ctx, pr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("status.state is immutable"))
		}

		expectStatusStateUpdateAllowed := func(from, to promoterv1alpha1.PullRequestState) {
			GinkgoHelper()
			Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			pr.Status.State = from
			Expect(k8sClientDev.Status().Update(ctx, pr)).To(Succeed())
			Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			pr.Status.State = to
			Expect(k8sClientDev.Status().Update(ctx, pr)).To(Succeed())
			Expect(k8sClientDev.Get(ctx, client.ObjectKeyFromObject(pr), pr)).To(Succeed())
			Expect(pr.Status.State).To(Equal(to))
		}

		DescribeTable("rejects status.state changes",
			func(from, to promoterv1alpha1.PullRequestState) {
				expectStatusStateUpdateRejected(from, to)
			},
			Entry("from merged to open", promoterv1alpha1.PullRequestMerged, promoterv1alpha1.PullRequestOpen),
			Entry("from closed to open", promoterv1alpha1.PullRequestClosed, promoterv1alpha1.PullRequestOpen),
			Entry("from unknown to closed", promoterv1alpha1.PullRequestUnknown, promoterv1alpha1.PullRequestClosed),
		)

		DescribeTable("allows status.state changes",
			func(from, to promoterv1alpha1.PullRequestState) {
				expectStatusStateUpdateAllowed(from, to)
			},
			Entry("from open to merged-or-closed", promoterv1alpha1.PullRequestOpen, promoterv1alpha1.PullRequestMergedOrClosed),
			Entry("from merged-or-closed to unknown", promoterv1alpha1.PullRequestMergedOrClosed, promoterv1alpha1.PullRequestUnknown),
			Entry("from merged-or-closed to merged", promoterv1alpha1.PullRequestMergedOrClosed, promoterv1alpha1.PullRequestMerged),
		)
	})

	Context("When deleting a PullRequest that never created a PR on SCM", func() {
		var name string
		var scmSecret *v1.Secret
		var scmProvider *promoterv1alpha1.ScmProvider
		var gitRepo *promoterv1alpha1.GitRepository
		var pullRequest *promoterv1alpha1.PullRequest
		var typeNamespacedName types.NamespacedName

		BeforeEach(func() {
			By("Creating test resources with bad configuration")
			name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "delete-without-scm-pr")

			typeNamespacedName = types.NamespacedName{
				Name:      name,
				Namespace: "default",
			}

			// Create a bad SCM provider configuration to prevent PR creation
			scmProvider.Spec.SecretRef = &v1.LocalObjectReference{Name: "non-existing-secret"}

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

			By("Waiting for PullRequest to be reconciled but not create a PR on SCM")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				// Should have an error condition but no status.id
				g.Expect(pullRequest.Status.ID).To(BeEmpty())
				g.Expect(pullRequest.Status.Conditions).ToNot(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should successfully delete a PullRequest with empty status.id without getting stuck", func() {
			By("Deleting the PullRequest")
			Expect(k8sClient.Delete(ctx, pullRequest)).To(Succeed())

			By("Verifying the PullRequest is deleted successfully without getting stuck")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, typeNamespacedName, pullRequest)
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("pullrequests.promoter.argoproj.io \"" + name + "\" not found"))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Context("When deleting resources with finalizers", func() {
		Context("When PullRequest depends on GitRepository", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var pullRequest *promoterv1alpha1.PullRequest
			var typeNamespacedName types.NamespacedName

			BeforeEach(func() {
				By("Creating the resource hierarchy")
				name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "finalizer-test-gitrepo")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

				By("Waiting for GitRepository finalizer and PullRequest to be ready")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, gitRepo)).To(Succeed())
					g.Expect(gitRepo.Finalizers).To(ContainElement(promoterv1alpha1.GitRepositoryFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should prevent deletion of GitRepository while PullRequest exists", func() {
				By("Attempting to delete GitRepository while PullRequest exists")
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())

				By("Verifying GitRepository is not deleted while PullRequest exists")
				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, gitRepo)).To(Succeed(),
						"GitRepository was deleted while a referencing PullRequest still exists")
					g.Expect(gitRepo.DeletionTimestamp).ToNot(BeNil())
					g.Expect(gitRepo.Finalizers).To(ContainElement(promoterv1alpha1.GitRepositoryFinalizer),
						"GitRepository finalizer should remain until all referencing PullRequests are gone")
				}, "5s", "1s").Should(Succeed())

				By("Deleting the PullRequest")
				Expect(k8sClient.Delete(ctx, pullRequest)).To(Succeed())

				By("Verifying PullRequest is deleted")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, pullRequest)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying GitRepository is now deleted")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, gitRepo)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When GitRepository depends on ScmProvider", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var typeNamespacedName types.NamespacedName

			BeforeEach(func() {
				By("Creating the resource hierarchy")
				name, scmSecret, scmProvider, gitRepo, _ = pullRequestResources(ctx, "finalizer-test-scmprovider")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())

				By("Waiting for ScmProvider and GitRepository finalizers")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, scmProvider)).To(Succeed())
					g.Expect(scmProvider.Finalizers).To(ContainElement(promoterv1alpha1.ScmProviderFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, gitRepo)).To(Succeed())
					g.Expect(gitRepo.Finalizers).To(ContainElement(promoterv1alpha1.GitRepositoryFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should prevent deletion of ScmProvider while GitRepository exists", func() {
				By("Attempting to delete ScmProvider while GitRepository exists")
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())

				By("Verifying ScmProvider is not deleted while GitRepository exists")
				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, scmProvider)).To(Succeed(),
						"ScmProvider was deleted while a referencing GitRepository still exists")
					g.Expect(scmProvider.DeletionTimestamp).ToNot(BeNil())
					g.Expect(scmProvider.Finalizers).To(ContainElement(promoterv1alpha1.ScmProviderFinalizer),
						"ScmProvider finalizer should remain until all referencing GitRepositories are gone")
				}, "5s", "1s").Should(Succeed())

				By("Deleting the GitRepository")
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())

				By("Verifying GitRepository is deleted")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, gitRepo)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying ScmProvider is now deleted")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, scmProvider)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When ScmProvider manages Secret finalizer", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var typeNamespacedName types.NamespacedName

			BeforeEach(func() {
				By("Creating the resource hierarchy")
				name, scmSecret, scmProvider, _, _ = pullRequestResources(ctx, "finalizer-test-secret")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			})

			AfterEach(func() {
				By("Cleaning up Secret")
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
			})

			It("should add finalizer to Secret when ScmProvider is created", func() {
				By("Waiting for ScmProvider to add finalizer to Secret")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, scmSecret)).To(Succeed())
					g.Expect(scmSecret.Finalizers).To(ContainElement(promoterv1alpha1.ScmProviderSecretFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying ScmProvider has its own finalizer")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, scmProvider)).To(Succeed())
					g.Expect(scmProvider.Finalizers).To(ContainElement(promoterv1alpha1.ScmProviderFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Deleting the ScmProvider")
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())

				By("Verifying ScmProvider is deleted and Secret finalizer is removed")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, scmProvider)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, scmSecret)).To(Succeed())
					g.Expect(scmSecret.Finalizers).ToNot(ContainElement(promoterv1alpha1.ScmProviderSecretFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When deleting entire resource hierarchy", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var pullRequest *promoterv1alpha1.PullRequest
			var typeNamespacedName types.NamespacedName

			BeforeEach(func() {
				By("Creating the complete resource hierarchy")
				name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "finalizer-test-complete")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

				By("Waiting for finalizers to be added")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, scmSecret)).To(Succeed())
					g.Expect(scmSecret.Finalizers).To(ContainElement(promoterv1alpha1.ScmProviderSecretFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, scmProvider)).To(Succeed())
					g.Expect(scmProvider.Finalizers).To(ContainElement(promoterv1alpha1.ScmProviderFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, gitRepo)).To(Succeed())
					g.Expect(gitRepo.Finalizers).To(ContainElement(promoterv1alpha1.GitRepositoryFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting for PullRequest to be ready")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should allow deletion of entire resource hierarchy when deleting from top down", func() {
				By("Deleting from top down: PullRequest, GitRepository, ScmProvider, Secret")
				Expect(k8sClient.Delete(ctx, pullRequest)).To(Succeed())
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, pullRequest)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, gitRepo)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, scmProvider)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, scmSecret)
					g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When merge persists status before deletion", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var pullRequest *promoterv1alpha1.PullRequest
			var typeNamespacedName types.NamespacedName
			var mergeSha string

			BeforeEach(func() {
				By("Creating test resources with branches that exist in test setup")
				name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "status-persist-merge-test")

				// Override branches to use ones that exist in the test git server setup
				pullRequest.Spec.TargetBranch = testBranchDevelopment
				pullRequest.Spec.SourceBranch = testBranchDevelopmentNext

				// Get the actual SHA of the source branch to use as mergeSha
				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

				By("Waiting for PullRequest to be open and getting actual merge SHA")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pullRequest.Status.ID).ToNot(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())

				// Get the actual SHA of the source branch for the merge
				mergeSha = getGitBranchSHA(ctx, gitRepo, pullRequest.Spec.SourceBranch)
			})

			It("should persist merged status and the SCM-reported merged target sha before deletion via defer", func() {
				// Watch for merged status BEFORE we request the merge, to catch the narrow window where:
				//   1. Status has been persisted as "merged"
				//   2. But PR hasn't been deleted yet
				// This proves the two-step process works correctly.
				mergedStatusObserved := watchPullRequestStatus(ctx, typeNamespacedName, func(pr *promoterv1alpha1.PullRequest) bool {
					return pr.Status.State == promoterv1alpha1.PullRequestMerged
				})

				By("Requesting merge by setting spec.state to merged with correct SHA")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
					pullRequest.Spec.MergeSha = mergeSha
					pullRequest.Spec.State = promoterv1alpha1.PullRequestMerged
					g.Expect(k8sClient.Update(ctx, pullRequest)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying status.state was observed as merged WHILE PR still existed")
				// This is the critical assertion: we MUST have observed status.state = merged
				// with the PR resource still present in the cluster. This proves:
				// 1. The merge reconciliation updated status in memory
				// 2. The deferred HandleReconciliationResult persisted it to etcd
				// 3. The PR was NOT deleted in that same reconciliation (done=true caused requeue)
				// 4. Our watch caught the state between persist and delete
				// If the old code (inline delete) were active, we'd never observe this state
				// because the PR would be deleted before the status could be persisted.
				var observedStatus promoterv1alpha1.PullRequestStatus
				Eventually(mergedStatusObserved, constants.EventuallyTimeout).Should(Receive(&observedStatus),
					"Should have observed merged status before deletion")

				By("Verifying the merged target sha from the merge response was persisted alongside the merged state")
				// When the provider reports the resulting target-branch commit in its merge response, the
				// sha must land in the same status write as state=merged rather than waiting for a Get-by-ID recovery.
				if scmTarget.mergeReportsTargetSha() {
					Expect(observedStatus.MergedTargetSha).To(Equal(
						getGitBranchSHA(ctx, gitRepo, pullRequest.Spec.TargetBranch)))
				}

				By("Verifying the PullRequest is then deleted on next reconciliation")
				// Now that we've proven the status was persisted, the NEXT reconciliation
				// should see status.state = merged in cleanupTerminalStates and delete it.
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, pullRequest)
					g.Expect(err).To(HaveOccurred())
					g.Expect(err.Error()).To(ContainSubstring("pullrequests.promoter.argoproj.io \"" + name + "\" not found"))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})
	})

	Context("When a PullRequest is externally merged or closed", func() {
		var name string
		var scmSecret *v1.Secret
		var scmProvider *promoterv1alpha1.ScmProvider
		var gitRepo *promoterv1alpha1.GitRepository
		var pullRequest *promoterv1alpha1.PullRequest
		var typeNamespacedName types.NamespacedName

		BeforeEach(func() {
			By("Creating test resources")
			name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "externally-merged-closed")

			typeNamespacedName = types.NamespacedName{
				Name:      name,
				Namespace: "default",
			}

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

			By("Waiting for PullRequest to be open")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				g.Expect(pullRequest.Status.ID).ToNot(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should report an error instead of closing the PR when status is merged-or-closed but the PR is still open", func() {
			// merged-or-closed records that FindOpen did not find the PR. If Get then finds it open, one of the two
			// reads is wrong, and closing the PR on that basis is what drives the issue #2371 loop.
			releasePullRequestFinalizerOnCleanup(typeNamespacedName)

			By("Recording merged-or-closed while the PR is in fact still open on the SCM")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				pullRequest.Status.State = promoterv1alpha1.PullRequestMergedOrClosed
				g.Expect(k8sClient.Status().Update(ctx, pullRequest)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying the PullRequest is held by the finalizer and reports the contradiction")
			expectPullRequestHeldWithReconciliationError(typeNamespacedName)
		})

	})

	Context("When deleting a PullRequest after GitRepository is removed", func() {
		var name string
		var scmSecret *v1.Secret
		var scmProvider *promoterv1alpha1.ScmProvider
		var gitRepo *promoterv1alpha1.GitRepository
		var pullRequest *promoterv1alpha1.PullRequest
		var typeNamespacedName types.NamespacedName

		BeforeEach(func() {
			name, scmSecret, scmProvider, gitRepo, pullRequest = pullRequestResources(ctx, "delete-missing-gitrepo")

			typeNamespacedName = types.NamespacedName{
				Name:      name,
				Namespace: "default",
			}

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			Expect(k8sClient.Create(ctx, pullRequest)).To(Succeed())

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				g.Expect(pullRequest.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				g.Expect(pullRequest.Status.ID).ToNot(BeEmpty())
				g.Expect(pullRequest.Finalizers).To(ContainElement(promoterv1alpha1.PullRequestFinalizer))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		AfterEach(func() {
			// Deferred so the dependencies are cleaned up even if the PullRequest wait below fails.
			defer func() {
				_ = client.IgnoreNotFound(k8sClient.Delete(ctx, gitRepo))
				_ = client.IgnoreNotFound(k8sClient.Delete(ctx, scmProvider))
				_ = client.IgnoreNotFound(k8sClient.Delete(ctx, scmSecret))
			}()

			// Delete first, then strip the finalizer. If the spec failed before deleting the PullRequest,
			// the reconciler may be unable to release the finalizer itself once the GitRepository is gone.
			_ = client.IgnoreNotFound(k8sClient.Delete(ctx, pullRequest))
			Eventually(func(g Gomega) {
				var pr promoterv1alpha1.PullRequest
				err := k8sClient.Get(ctx, typeNamespacedName, &pr)
				if k8serrors.IsNotFound(err) {
					return
				}
				g.Expect(err).NotTo(HaveOccurred())
				if controllerutil.ContainsFinalizer(&pr, promoterv1alpha1.PullRequestFinalizer) {
					base := pr.DeepCopy()
					controllerutil.RemoveFinalizer(&pr, promoterv1alpha1.PullRequestFinalizer)
					g.Expect(client.IgnoreNotFound(k8sClient.Patch(ctx, &pr, client.MergeFrom(base)))).To(Succeed())
				}
				g.Expect(k8serrors.IsNotFound(k8sClient.Get(ctx, typeNamespacedName, &pr))).To(BeTrue())
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should keep the finalizer and report which dependency is missing", func() {
			By("Removing GitRepository finalizer so the object can be deleted while the PullRequest remains")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, gitRepo)).To(Succeed())
				g.Expect(gitRepo.Finalizers).To(ContainElement(promoterv1alpha1.GitRepositoryFinalizer))
			}, constants.EventuallyTimeout).Should(Succeed())

			Expect(k8sClient.Get(ctx, typeNamespacedName, gitRepo)).To(Succeed())
			base := gitRepo.DeepCopy()
			controllerutil.RemoveFinalizer(gitRepo, promoterv1alpha1.GitRepositoryFinalizer)
			Expect(k8sClient.Patch(ctx, gitRepo, client.MergeFrom(base))).To(Succeed())
			Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())

			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, typeNamespacedName, gitRepo)
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			}, constants.EventuallyTimeout).Should(Succeed())

			// The implementation may resolve the GitRepository from an informer cache that lags the API
			// server. The in-process suite waited for the manager's cache to drop the GitRepository; a
			// black-box suite can only confirm the API server no longer has it.
			By("Waiting for the API server to drop the GitRepository")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, typeNamespacedName, &promoterv1alpha1.GitRepository{})
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Deleting the PullRequest")
			Expect(k8sClient.Delete(ctx, pullRequest)).To(Succeed())

			By("Verifying deletion is blocked with an operator-facing dependency error")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				g.Expect(pullRequest.DeletionTimestamp).ToNot(BeNil())
				g.Expect(pullRequest.Finalizers).To(ContainElement(promoterv1alpha1.PullRequestFinalizer))

				ready := meta.FindStatusCondition(pullRequest.Status.Conditions, string(conditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Reason).To(Equal(string(conditions.ReconciliationError)))

				// The message wording is implementation-defined; it must name the missing dependency.
				msg := ready.Message
				g.Expect(msg).To(ContainSubstring("GitRepository"))
				g.Expect(msg).To(ContainSubstring(name))
			}, constants.EventuallyTimeout).Should(Succeed())

			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, pullRequest)).To(Succeed())
				g.Expect(pullRequest.Finalizers).To(ContainElement(promoterv1alpha1.PullRequestFinalizer))
			}, "3s", "500ms").Should(Succeed())
		})
	})
})

func pullRequestResources(ctx context.Context, name string) (string, *v1.Secret, *promoterv1alpha1.ScmProvider, *promoterv1alpha1.GitRepository, *promoterv1alpha1.PullRequest) {
	name = name + "-" + utils.KubeSafeUniqueName(randomString(15))
	repo := scmTarget.newRepo(ctx, name)
	gitRepo := &promoterv1alpha1.GitRepository{
		Name:      name,
		Namespace: "default",
		Spec: scmTarget.gitRepositorySpec(repo, promoterv1alpha1.ScmProviderObjectReference{
			Kind: promoterv1alpha1.ScmProviderKind,
			Name: name,
		}),
	}
	setupInitialTestGitRepoOnServer(ctx, gitRepo)
	// SCMs refuse to open a PR when the source branch has no commits the target lacks.
	pushEmptyCommit(ctx, gitRepo, testBranchDevelopmentNext, "diverge from "+testBranchDevelopment)

	scmSecret := &v1.Secret{
		TypeMeta:  metav1.TypeMeta{},
		Name:      name,
		Namespace: "default",
		Data:      scmTarget.secretData(repo),
	}

	scmProvider := &promoterv1alpha1.ScmProvider{
		TypeMeta:  metav1.TypeMeta{},
		Name:      name,
		Namespace: "default",
		Spec:      scmTarget.scmProviderSpec(repo, name),
		Status:    promoterv1alpha1.ScmProviderStatus{},
	}

	pullRequest := &promoterv1alpha1.PullRequest{
		TypeMeta:  metav1.TypeMeta{},
		Name:      name,
		Namespace: "default",
		Spec: promoterv1alpha1.PullRequestSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{
				Name: name,
			},
			Title: "Initial Title",
			// Use the environment branches setupInitialTestGitRepoOnServer creates so real
			// scmserver providers (which reject PRs against missing branches) work too.
			TargetBranch: testBranchDevelopment,
			SourceBranch: testBranchDevelopmentNext,
			Description:  "Initial Description",
			MergeSha:     "abc123def456789012345678901234567890abcd", // Dummy SHA for testing
			State:        "open",
		},
		Status: promoterv1alpha1.PullRequestStatus{},
	}

	return name, scmSecret, scmProvider, gitRepo, pullRequest
}

// releasePullRequestFinalizerOnCleanup removes the promoter finalizer from the PullRequest at key when the current
// spec finishes, for specs that expect the PullRequest to be left terminating.
func releasePullRequestFinalizerOnCleanup(key types.NamespacedName) {
	DeferCleanup(func(ctx SpecContext) {
		var pr promoterv1alpha1.PullRequest
		if err := k8sClient.Get(ctx, key, &pr); err != nil {
			return
		}
		orig := pr.DeepCopy()
		controllerutil.RemoveFinalizer(&pr, promoterv1alpha1.PullRequestFinalizer)
		_ = k8sClient.Patch(ctx, &pr, client.MergeFrom(orig))
	})
}

// expectPullRequestHeldWithReconciliationError waits until the PullRequest at key reports Ready=False with
// ReconciliationError, failing at once if the PullRequest is gone: deletion completing means the promoter resolved
// the PR on the SCM (closing it) instead of reporting the error.
func expectPullRequestHeldWithReconciliationError(key types.NamespacedName) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var pr promoterv1alpha1.PullRequest
		err := k8sClient.Get(ctx, key, &pr)
		if k8serrors.IsNotFound(err) {
			StopTrying("the PullRequest was deleted: the promoter resolved the PR on the SCM instead of reporting an error").Now()
		}
		g.Expect(err).NotTo(HaveOccurred())
		readyCond := meta.FindStatusCondition(pr.Status.Conditions, string(conditions.Ready))
		g.Expect(readyCond).ToNot(BeNil())
		g.Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(readyCond.Reason).To(Equal(string(conditions.ReconciliationError)))
	}, constants.EventuallyTimeout).Should(Succeed())
}

// triggerPRReconcile bumps spec.Labels so the PullRequest controller's
// GenerationChangedPredicate enqueues a reconcile. When expectedUID is set, the patch is
// skipped once the live object has a different UID (e.g. the CTP recreated the PR).
func triggerPRReconcile(ctx context.Context, key types.NamespacedName, pr *promoterv1alpha1.PullRequest, expectedUID ...types.UID) {
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, key, pr)).To(Succeed())
		if len(expectedUID) > 0 && pr.UID != expectedUID[0] {
			return
		}
		orig := pr.DeepCopy()
		if pr.Spec.Labels == nil {
			pr.Spec.Labels = []string{"trigger-reconcile"}
		} else {
			pr.Spec.Labels = append(slices.Clone(pr.Spec.Labels), "trigger-reconcile")
		}
		g.Expect(k8sClient.Patch(ctx, pr, client.MergeFrom(orig))).To(Succeed())
	}, constants.EventuallyTimeout).Should(Succeed())
}

// setPullRequestRequeueDuration patches the singleton ControllerConfiguration's
// pullRequest.workQueue.requeueDuration for the current test and registers a DeferCleanup that
// restores the shipped default afterward, so later specs aren't affected.
func setPullRequestRequeueDuration(ctx context.Context, d time.Duration) {
	GinkgoHelper()
	key := types.NamespacedName{Namespace: "default", Name: settings.ControllerConfigurationName}
	// The promoter writes the ControllerConfiguration's status, so an update can lose the optimistic-lock race:
	// re-read and apply the change again on conflict.
	set := func(change func(*promoterv1alpha1.ControllerConfiguration)) {
		Eventually(func(g Gomega) {
			var cc promoterv1alpha1.ControllerConfiguration
			g.Expect(k8sClient.Get(ctx, key, &cc)).To(Succeed())
			change(&cc)
			g.Expect(k8sClient.Update(ctx, &cc)).To(Succeed())
		}, constants.EventuallyTimeout).Should(Succeed())
	}
	var original metav1.Duration
	set(func(cc *promoterv1alpha1.ControllerConfiguration) {
		original = cc.Spec.PullRequest.WorkQueue.RequeueDuration
		cc.Spec.PullRequest.WorkQueue.RequeueDuration = metav1.Duration{Duration: d}
	})

	DeferCleanup(func() {
		set(func(cc *promoterv1alpha1.ControllerConfiguration) {
			cc.Spec.PullRequest.WorkQueue.RequeueDuration = original
		})
	})
}

// watchPullRequestStatus watches the PullRequest at key and returns a channel that receives its status the first time
// matches reports true. Use it to check a state that one reconcile persists and the next removes, often within a few
// milliseconds, while the promoter still holds its finalizer: polling with Get can miss such a state under load, but a
// watch delivers every resourceVersion in order. Call it before the change that leads to the state.
func watchPullRequestStatus(ctx context.Context, key types.NamespacedName, matches func(*promoterv1alpha1.PullRequest) bool) <-chan promoterv1alpha1.PullRequestStatus {
	GinkgoHelper()
	watchClient, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	Expect(err).ToNot(HaveOccurred())
	watcher, err := watchClient.Watch(ctx, &promoterv1alpha1.PullRequestList{},
		client.InNamespace(key.Namespace),
		client.MatchingFields{"metadata.name": key.Name})
	Expect(err).ToNot(HaveOccurred())
	DeferCleanup(watcher.Stop)

	observed := make(chan promoterv1alpha1.PullRequestStatus, 1)
	go func() {
		defer GinkgoRecover()
		for event := range watcher.ResultChan() {
			if pr, ok := event.Object.(*promoterv1alpha1.PullRequest); ok && matches(pr) {
				observed <- pr.Status
				return
			}
		}
	}()
	return observed
}

// retainPullRequest adds a finalizer that only the test removes, so the PullRequest at key outlives the promoter
// releasing its own finalizer and the status it left can be checked with an ordinary Eventually. The returned func
// removes the finalizer so deletion can finish; it also runs at cleanup.
func retainPullRequest(ctx context.Context, key types.NamespacedName) (release func()) {
	GinkgoHelper()
	const retainFinalizer = "promoter.argoproj.io/test-retain"
	// The optimistic lock keeps these patches from overwriting the promoter's own finalizer changes.
	patchFinalizers := func(g Gomega, change func(*promoterv1alpha1.PullRequest) bool) {
		var pr promoterv1alpha1.PullRequest
		err := k8sClient.Get(ctx, key, &pr)
		if k8serrors.IsNotFound(err) {
			return
		}
		g.Expect(err).NotTo(HaveOccurred())
		base := pr.DeepCopy()
		if !change(&pr) {
			return
		}
		g.Expect(client.IgnoreNotFound(k8sClient.Patch(ctx, &pr, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})))).To(Succeed())
	}
	Eventually(func(g Gomega) {
		patchFinalizers(g, func(pr *promoterv1alpha1.PullRequest) bool { return controllerutil.AddFinalizer(pr, retainFinalizer) })
	}, constants.EventuallyTimeout).Should(Succeed())
	release = func() {
		Eventually(func(g Gomega) {
			patchFinalizers(g, func(pr *promoterv1alpha1.PullRequest) bool {
				return controllerutil.RemoveFinalizer(pr, retainFinalizer)
			})
		}, constants.EventuallyTimeout).Should(Succeed())
	}
	DeferCleanup(release)
	return release
}

// expectReleasedAsMerged waits for the promoter to release its finalizer on the PullRequest at key, retained with
// retainPullRequest, and checks the status it left: merged, with the SCM-reported mergedTargetSha.
func expectReleasedAsMerged(ctx context.Context, key types.NamespacedName, mergedTargetSha string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var pr promoterv1alpha1.PullRequest
		g.Expect(k8sClient.Get(ctx, key, &pr)).To(Succeed())
		g.Expect(pr.Finalizers).NotTo(ContainElement(promoterv1alpha1.PullRequestFinalizer))
		g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestMerged))
		g.Expect(pr.Status.MergedTargetSha).To(Equal(mergedTargetSha))
	}, constants.EventuallyTimeout).Should(Succeed())
}

func pushEmptyCommit(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, branch, message string) {
	GinkgoHelper()
	gitPath := GinkgoT().TempDir()
	_, err := runGitCmd(ctx, gitPath, "clone", "--single-branch", "--branch", branch, testGitRepoCloneURL(gitRepo), ".")
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "config", "user.name", "testuser")
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "config", "user.email", "testemail@test.com")
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "commit", "--allow-empty", "-m", message)
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "push", "origin", branch)
	Expect(err).NotTo(HaveOccurred())
}

func getGitBranchSHA(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, branch string) string {
	repoURL := testGitRepoCloneURL(gitRepo)

	output, err := runGitCmd(ctx, "", "ls-remote", repoURL, "refs/heads/"+branch)
	Expect(err).NotTo(HaveOccurred())

	// Output format: "<sha>\trefs/heads/<branch>"
	parts := strings.Fields(output)
	Expect(parts).To(HaveLen(2), "Expected ls-remote output to have 2 fields")

	return strings.TrimSpace(parts[0])
}
