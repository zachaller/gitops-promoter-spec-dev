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
	"encoding/json"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/git"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/scms/fake"
	promoterConditions "github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/conditions"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/utils"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/scmserver"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

//go:embed testdata/ChangeTransferPolicy.yaml
var testChangeTransferPolicyYAML string

const healthCheckCSKey = "health-check"

var _ = Describe("ChangeTransferPolicy Controller", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("When unmarshalling the test data", func() {
		It("should unmarshal the ChangeTransferPolicy resource", func() {
			err := unmarshalYamlStrict(testChangeTransferPolicyYAML, &promoterv1alpha1.ChangeTransferPolicy{})
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Context("When reconciling a resource", func() {
		Context("When no commit status checks are configured", func() {
			var name string
			var restoreStrategyName string
			var gitRepo *promoterv1alpha1.GitRepository
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var pr promoterv1alpha1.PullRequest
			var prName string

			BeforeEach(func() {
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-without-commit-checks", "default")

				restoreStrategyName = name + "-ps"
				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Name = utils.ChangeTransferPolicyNameForEnvironment(restoreStrategyName, testBranchDevelopment)

				typeNamespacedName = types.NamespacedName{
					Name:      changeTransferPolicy.Name,
					Namespace: "default", // TODO(user):Modify as needed
				}
				// We set auto merge to false to avoid the PR being merged automatically so we can run checks on it
				changeTransferPolicy.Spec.AutoMerge = new(false)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prName = scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)
			})

			AfterEach(func() {
				By("Cleaning up resources")
				// An adopted RestoreActiveCommit owns a finalizer and blocks owner deletion. Remove it
				// before the policy so the next spec on this envtest process does not inherit it.
				if changeTransferPolicy != nil {
					deleteRestoreActiveCommitsForPolicy(ctx, changeTransferPolicy.Name, changeTransferPolicy.Namespace)
				}
				_ = k8sClient.Delete(ctx, changeTransferPolicy)
			})

			It("should successfully reconcile the resource - with a pending commit and no commit status checks", func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())

				By("Adding a pending commit")
				fullSha, shortSha := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Reconciling the created resource")

				Eventually(func(g Gomega) {
					err = k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(fullSha))
					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).ToNot(Equal(""))
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).ToNot(Equal(""))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					typeNamespacedNamePR := types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}
					err := k8sClient.Get(ctx, typeNamespacedNamePR, &pr)
					g.Expect(err).To(Succeed())
					g.Expect(pr.Spec.Title).To(Equal(fmt.Sprintf("Promote (%s) to `%s`", shortSha, testBranchDevelopment)))
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Name).To(Equal(prName))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Adding another pending commit")
				_, shortSha = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}, &pr)
					g.Expect(err).To(Succeed())
					g.Expect(pr.Spec.Title).To(Equal(fmt.Sprintf("Promote (%s) to `%s`", shortSha, testBranchDevelopment)))
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Name).To(Equal(prName))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err = k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					Expect(err).To(Succeed())
					// We now have a PR so we can set it to true and then check that it gets merged
					changeTransferPolicy.Spec.AutoMerge = new(true)
					err = k8sClient.Update(ctx, changeTransferPolicy)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil(), "CTP should have PR status")
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged), "CTP status should show PR state as merged when controller merges it")
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					typeNamespacedNamePR := types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}
					err := k8sClient.Get(ctx, typeNamespacedNamePR, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("does not open a pull request for the dry SHA that was blocked", func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())

				By("Promoting one commit so it is the active dry SHA")
				blockedDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				restoreTo, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				restoreTo = strings.TrimSpace(restoreTo)

				prKey := types.NamespacedName{
					Name:      prName,
					Namespace: "default",
				}
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					changeTransferPolicy.Spec.AutoMerge = new(true)
					g.Expect(k8sClient.Update(ctx, changeTransferPolicy)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting until that promotion has merged and its pull request is gone")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(blockedDrySha))
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				proposedTip, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopmentNext)
				Expect(err).NotTo(HaveOccurred())
				proposedTip = strings.TrimSpace(proposedTip)

				By("Restoring active to the previous commit")
				ps := promotionStrategyForRestore(restoreStrategyName, gitRepo.Name, testBranchDevelopment)
				Expect(k8sClient.Create(ctx, ps)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })
				rc := &promoterv1alpha1.RestoreActiveCommit{
					Name: name + "-revert", Namespace: "default",
					Spec: promoterv1alpha1.RestoreActiveCommitSpec{
						PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: restoreStrategyName},
						Branch:               testBranchDevelopment,
						Sha:                  restoreTo,
					},
				}
				Expect(k8sClient.Create(ctx, rc)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, rc) })

				rcKey := types.NamespacedName{Name: rc.Name, Namespace: "default"}
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, rcKey, rc)).To(Succeed())
					g.Expect(rc.Status.RestoredFrom).To(Equal(restoreTo))
					g.Expect(rc.Status.BlockedDrySha).To(Equal(blockedDrySha))
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(blockedDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Leaving no pull request open: the proposed tip is already contained in active")
				Consistently(func(g Gomega) {
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", testBranchDevelopmentNext)
				Expect(err).NotTo(HaveOccurred())
				stillProposed, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopmentNext)
				Expect(err).NotTo(HaveOccurred())
				Expect(strings.TrimSpace(stillProposed)).To(Equal(proposedTip))

				By("Hydrating a new dry SHA, which opens a pull request but does not auto-merge")
				laterDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "a later dry commit", "")

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(laterDrySha))
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())

				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

				By("Setting spec.blockEnvironment to false, which stamps Promoter-restore-unblocked-at and allows the new dry SHA to auto-merge")
				clearRevertBlockEnvironment(ctx, rcKey)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged))
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(laterDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
				Expect(err).NotTo(HaveOccurred())
				noteOut, err := runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "list")
				Expect(err).NotTo(HaveOccurred())
				Expect(noteOut).NotTo(BeEmpty())
				// Find a note that carries Promoter-restore-unblocked-at.
				foundUnblock := false
				for line := range strings.SplitSeq(strings.TrimSpace(noteOut), "\n") {
					parts := strings.Fields(line)
					if len(parts) < 2 {
						continue
					}
					raw, showErr := runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", parts[1])
					if showErr != nil {
						continue
					}
					if strings.Contains(raw, constants.TrailerRestoreUnblockedAt) {
						foundUnblock = true
						break
					}
				}
				Expect(foundUnblock).To(BeTrue(), "Promoter-restore-unblocked-at should be on the restore commit's note after RAC deletion")
			})

			It("adopts a restore written via git by creating a RestoreActiveCommit when none exists", func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())

				By("Attaching a PromotionStrategy owner so CTP can adopt restores")
				ps := promotionStrategyForRestore(restoreStrategyName, gitRepo.Name, testBranchDevelopment)
				Expect(k8sClient.Create(ctx, ps)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })

				By("Promoting one commit so it is the active dry SHA")
				blockedDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				restoreTo, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				restoreTo = strings.TrimSpace(restoreTo)

				prKey := types.NamespacedName{
					Name:      prName,
					Namespace: "default",
				}
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					changeTransferPolicy.OwnerReferences = []metav1.OwnerReference{{
						APIVersion: promoterv1alpha1.GroupVersion.String(),
						Kind:       "PromotionStrategy",
						Name:       ps.Name,
						UID:        ps.UID,
						Controller: new(true),
					}}
					changeTransferPolicy.Spec.AutoMerge = new(true)
					g.Expect(k8sClient.Update(ctx, changeTransferPolicy)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting until that promotion has merged and its pull request is gone")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(blockedDrySha))
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Restoring active via git only (no RestoreActiveCommit)")
				restoreSha := restoreActiveBranchViaGit(ctx, gitPath, testBranchDevelopment, restoreTo)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).To(Equal(restoreSha))
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(blockedDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("CTP adopting the restore tip as a RestoreActiveCommit")
				var adopted promoterv1alpha1.RestoreActiveCommit
				Eventually(func(g Gomega) {
					matched := liveRestoreActiveCommitsForPolicy(ctx, g, changeTransferPolicy)
					g.Expect(matched).To(HaveLen(1))
					adopted = matched[0]
					g.Expect(adopted.Spec.Sha).To(Equal(restoreTo))
					g.Expect(adopted.Spec.Branch).To(Equal(testBranchDevelopment))
					g.Expect(adopted.Spec.PromotionStrategyRef.Name).To(Equal(restoreStrategyName))
					g.Expect(adopted.Status.RestoredFrom).To(Equal(restoreTo))
					g.Expect(adopted.Status.ActiveSha).To(Equal(restoreSha))
					g.Expect(adopted.Status.BlockedDrySha).To(Equal(blockedDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Leaving no pull request open for the dry SHA the restore moved off")
				Consistently(func(g Gomega) {
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

				By("Hydrating a new dry SHA, which opens a pull request but does not auto-merge while the restore is gated")
				laterDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "a later dry commit after git restore", "")

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(laterDrySha))
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())

				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

				By("Setting spec.blockEnvironment to false on the adopted RestoreActiveCommit to stamp Promoter-restore-unblocked-at and resume auto-merge")
				clearRevertBlockEnvironment(ctx, types.NamespacedName{Name: adopted.Name, Namespace: adopted.Namespace})

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged))
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(laterDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
				Expect(err).NotTo(HaveOccurred())
				noteRaw, err := runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", restoreSha)
				Expect(err).NotTo(HaveOccurred())
				Expect(noteRaw).To(ContainSubstring(constants.TrailerRestoreUnblockedAt))
			})

			It("blocks promotion from a restore written and unblocked only via git when the adopted RestoreActiveCommit is left in place", func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())

				By("Attaching a PromotionStrategy owner so CTP can adopt restores")
				ps := promotionStrategyForRestore(restoreStrategyName, gitRepo.Name, testBranchDevelopment)
				Expect(k8sClient.Create(ctx, ps)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })

				By("Promoting one commit so it is the active dry SHA")
				blockedDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				restoreTo, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				restoreTo = strings.TrimSpace(restoreTo)

				prKey := types.NamespacedName{
					Name:      prName,
					Namespace: "default",
				}
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					changeTransferPolicy.OwnerReferences = []metav1.OwnerReference{{
						APIVersion: promoterv1alpha1.GroupVersion.String(),
						Kind:       "PromotionStrategy",
						Name:       ps.Name,
						UID:        ps.UID,
						Controller: new(true),
					}}
					changeTransferPolicy.Spec.AutoMerge = new(true)
					g.Expect(k8sClient.Update(ctx, changeTransferPolicy)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting until that promotion has merged and its pull request is gone")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(blockedDrySha))
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Restoring active via git only (no RestoreActiveCommit)")
				restoreSha := restoreActiveBranchViaGit(ctx, gitPath, testBranchDevelopment, restoreTo)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).To(Equal(restoreSha))
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(blockedDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("CTP adopting the restore tip as a RestoreActiveCommit")
				Eventually(func(g Gomega) {
					matched := liveRestoreActiveCommitsForPolicy(ctx, g, changeTransferPolicy)
					g.Expect(matched).To(HaveLen(1))
					g.Expect(matched[0].Spec.Sha).To(Equal(restoreTo))
					g.Expect(matched[0].Status.RestoredFrom).To(Equal(restoreTo))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Leaving no pull request open for the dry SHA the restore moved off")
				Consistently(func(g Gomega) {
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

				By("Hydrating a new dry SHA, which opens a pull request but does not auto-merge while the restore is gated")
				laterDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "a later dry commit after git restore", "")

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(laterDrySha))
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())

				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

				By("Stamping Promoter-restore-unblocked-at via git notes only, then waking CTP")
				unblockAt := time.Date(2026, 10, 2, 18, 0, 0, 0, time.UTC)
				unblockRestoreViaGit(ctx, gitPath, restoreSha, unblockAt)
				enqueueCTP(typeNamespacedName.Namespace, typeNamespacedName.Name)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged))
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(laterDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
				Expect(err).NotTo(HaveOccurred())
				noteRaw, err := runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", restoreSha)
				Expect(err).NotTo(HaveOccurred())
				Expect(noteRaw).To(ContainSubstring(constants.TrailerRestoreUnblockedAt))
				Expect(noteRaw).To(ContainSubstring("2026-10-02T18:00:00Z"))
			})

			It("keeps an open pull request for a later proposed dry SHA when active is restored", func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())

				By("Promoting one commit so it is the active dry SHA")
				blockedDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				restoreTo, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				restoreTo = strings.TrimSpace(restoreTo)

				prKey := types.NamespacedName{
					Name:      prName,
					Namespace: "default",
				}
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					changeTransferPolicy.Spec.AutoMerge = new(true)
					g.Expect(k8sClient.Update(ctx, changeTransferPolicy)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(blockedDrySha))
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Opening a pull request for a later proposed commit and leaving auto-merge off")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					changeTransferPolicy.Spec.AutoMerge = new(false)
					g.Expect(k8sClient.Update(ctx, changeTransferPolicy)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				laterDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "a later dry commit", "")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Spec.State).NotTo(Equal(promoterv1alpha1.PullRequestClosed))
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(laterDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Restoring the active branch, which does not close that pull request")
				ps := promotionStrategyForRestore(restoreStrategyName, gitRepo.Name, testBranchDevelopment)
				Expect(k8sClient.Create(ctx, ps)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })
				rc := &promoterv1alpha1.RestoreActiveCommit{
					Name: name + "-revert-open", Namespace: "default",
					Spec: promoterv1alpha1.RestoreActiveCommitSpec{
						PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: restoreStrategyName},
						Branch:               testBranchDevelopment,
						Sha:                  restoreTo,
					},
				}
				Expect(k8sClient.Create(ctx, rc)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, rc) })

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: rc.Name, Namespace: "default"}, rc)).To(Succeed())
					g.Expect(rc.Status.RestoredFrom).To(Equal(restoreTo))
					g.Expect(rc.Status.BlockedDrySha).To(Equal(blockedDrySha))
					g.Expect(rc.Status.BlockedDrySha).NotTo(Equal(laterDrySha))
					// The open pull request is for a later dry SHA, so it stays open. Auto-merge is
					// still held until the RestoreActiveCommit is deleted.
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).NotTo(Equal(blockedDrySha))
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(laterDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Spec.State).NotTo(Equal(promoterv1alpha1.PullRequestClosed))
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

				By("Leaving that pull request open, and not auto-merging it while the RestoreActiveCommit exists")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					changeTransferPolicy.Spec.AutoMerge = new(true)
					g.Expect(k8sClient.Update(ctx, changeTransferPolicy)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Spec.State).NotTo(Equal(promoterv1alpha1.PullRequestClosed))
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).NotTo(Equal(laterDrySha))
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())

				By("Setting spec.blockEnvironment to false so the later dry SHA can auto-merge")
				clearRevertBlockEnvironment(ctx, types.NamespacedName{Name: rc.Name, Namespace: "default"})

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(laterDrySha))
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("deletes a RestoreActiveCommit whose restore is behind a newer restore", func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())

				By("Promoting one commit and recording the active commit it moved off")
				firstDry, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "first dry commit", "")
				initialActive, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				initialActive = strings.TrimSpace(initialActive)

				prKey := types.NamespacedName{
					Name:      prName,
					Namespace: "default",
				}
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					changeTransferPolicy.Spec.AutoMerge = new(true)
					g.Expect(k8sClient.Update(ctx, changeTransferPolicy)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(firstDry))
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				firstHydrated, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				firstHydrated = strings.TrimSpace(firstHydrated)
				Expect(firstHydrated).NotTo(Equal(initialActive))

				By("Promoting a second commit so the first can be restored")
				secondDry, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "second dry commit", "")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(secondDry))
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Restoring active to the first promotion")
				ps := promotionStrategyForRestore(restoreStrategyName, gitRepo.Name, testBranchDevelopment)
				Expect(k8sClient.Create(ctx, ps)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })
				older := &promoterv1alpha1.RestoreActiveCommit{
					Name: name + "-revert-old", Namespace: "default",
					Spec: promoterv1alpha1.RestoreActiveCommitSpec{
						PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: restoreStrategyName},
						Branch:               testBranchDevelopment,
						Sha:                  firstHydrated,
					},
				}
				Expect(k8sClient.Create(ctx, older)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, older) })
				olderKey := types.NamespacedName{Name: older.Name, Namespace: "default"}
				var firstRestore string
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, olderKey, older)).To(Succeed())
					g.Expect(older.Status.RestoredFrom).To(Equal(firstHydrated))
					g.Expect(older.Status.ActiveSha).NotTo(BeEmpty())
					firstRestore = older.Status.ActiveSha
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Restoring further back, which supersedes the first RestoreActiveCommit")
				newer := &promoterv1alpha1.RestoreActiveCommit{
					Name: name + "-revert-new", Namespace: "default",
					Spec: promoterv1alpha1.RestoreActiveCommitSpec{
						PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: restoreStrategyName},
						Branch:               testBranchDevelopment,
						Sha:                  initialActive,
					},
				}
				Expect(k8sClient.Create(ctx, newer)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, newer) })
				newerKey := types.NamespacedName{Name: newer.Name, Namespace: "default"}
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, newerKey, newer)).To(Succeed())
					g.Expect(newer.Status.RestoredFrom).To(Equal(initialActive))
					g.Expect(newer.Status.ActiveSha).NotTo(BeEmpty())
					g.Expect(newer.Status.ActiveSha).NotTo(Equal(firstRestore))
					err := k8sClient.Get(ctx, olderKey, &promoterv1alpha1.RestoreActiveCommit{})
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
				Expect(err).NotTo(HaveOccurred())
				olderNote, err := runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", firstRestore)
				Expect(err).NotTo(HaveOccurred())
				Expect(olderNote).NotTo(ContainSubstring(constants.TrailerRestoreUnblockedAt))
				newerNote, err := runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", newer.Status.ActiveSha)
				Expect(err).NotTo(HaveOccurred())
				Expect(newerNote).NotTo(ContainSubstring(constants.TrailerRestoreUnblockedAt))

				By("Holding auto-merge while the newer RestoreActiveCommit remains")
				laterDry, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "a later dry commit after the second restore", "")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(laterDry))
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(k8sClient.Get(ctx, newerKey, newer)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())
				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())
			})
		})
		Context("When using commit status checks", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var commitStatus *promoterv1alpha1.CommitStatus
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var gitPath string
			var err error
			var pr promoterv1alpha1.PullRequest
			var prName string

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, commitStatus, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-with-commit-checks", "default")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				// We set auto merge to false to avoid the PR being merged automatically so we can run checks on it
				changeTransferPolicy.Spec.AutoMerge = new(false)

				changeTransferPolicy.Spec.ActiveCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
					{
						Key: healthCheckCSKey,
					},
				}

				commitStatus.Spec.Name = healthCheckCSKey
				commitStatus.Labels = map[string]string{
					promoterv1alpha1.CommitStatusLabel: healthCheckCSKey,
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prName = scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)

				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, commitStatus)).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
			})

			It("should successfully reconcile the resource", func() {
				By("Adding a pending commit")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Checking commit status before CommitStatus resource is created")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.CommitStatuses).To(HaveLen(1))
					g.Expect(changeTransferPolicy.Status.Active.CommitStatuses[0].Key).To(Equal(healthCheckCSKey))
					g.Expect(changeTransferPolicy.Status.Active.CommitStatuses[0].Phase).To(Equal("pending"))
					g.Expect(changeTransferPolicy.Status.Active.CommitStatuses[0].Description).NotTo(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					sha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+changeTransferPolicy.Spec.ActiveBranch)
					g.Expect(err).NotTo(HaveOccurred())
					sha = strings.TrimSpace(sha)

					commitStatus.Spec.Sha = sha
					commitStatus.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
					err = k8sClient.Create(ctx, commitStatus)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())

					sha, err := runGitCmd(ctx, gitPath, "rev-parse", changeTransferPolicy.Spec.ActiveBranch)
					Expect(err).NotTo(HaveOccurred())
					sha = strings.TrimSpace(sha)

					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).To(Equal(sha))
					g.Expect(changeTransferPolicy.Status.Active.CommitStatuses[0].Key).To(Equal(healthCheckCSKey))
					g.Expect(changeTransferPolicy.Status.Active.CommitStatuses[0].Phase).To(Equal("success"))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err = k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					Expect(err).To(Succeed())
					// We now have a PR so we can set it to true and then check that it gets merged
					changeTransferPolicy.Spec.AutoMerge = new(true)
					err = k8sClient.Update(ctx, changeTransferPolicy)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					typeNamespacedNamePR := types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}
					err := k8sClient.Get(ctx, typeNamespacedNamePR, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		// The DRY branch is rewound to the version that is already live while a PullRequest for a newer
		// dry SHA is still open. No promotion is needed, so the PullRequest's spec is not refreshed and its
		// mergeSha still names the newer proposal. Passing checks on the rewound commit must not mark that
		// PullRequest merged: the merge could never succeed, and the next dry commit would inherit the
		// merge decision without its own checks.
		Context("When the dry branch is rewound to the live version while a pull request is open", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var commitStatus *promoterv1alpha1.CommitStatus
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var prKey types.NamespacedName
			var gitPath string

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, commitStatus, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-rewind-open-pr", "default")
				typeNamespacedName = types.NamespacedName{Name: name, Namespace: "default"}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(true)
				changeTransferPolicy.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{{Key: healthCheckCSKey}}

				commitStatus.Spec.Name = healthCheckCSKey
				commitStatus.Labels = map[string]string{promoterv1alpha1.CommitStatusLabel: healthCheckCSKey}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prKey = types.NamespacedName{
					Name:      scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch),
					Namespace: "default",
				}

				var err error
				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				_ = k8sClient.Delete(ctx, changeTransferPolicy)
				_ = k8sClient.Delete(ctx, commitStatus)
				_ = k8sClient.Delete(ctx, gitRepo)
				_ = k8sClient.Delete(ctx, scmProvider)
				_ = k8sClient.Delete(ctx, scmSecret)
				_ = os.RemoveAll(gitPath)
			})

			It("does not mark the stale pull request merged, and the next dry commit still waits for its checks", func() {
				By("Proposing a new dry commit whose check is pending, so its pull request stays open")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				var staleMergeSha, activeDrySha, activeTip string
				Eventually(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Status.ID).NotTo(BeEmpty())
					g.Expect(pr.Spec.MergeSha).NotTo(BeEmpty())
					staleMergeSha = pr.Spec.MergeSha

					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).NotTo(BeEmpty())
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).To(Equal(staleMergeSha))
					activeDrySha = changeTransferPolicy.Status.Active.Dry.Sha
					activeTip = changeTransferPolicy.Status.Active.Hydrated.Sha
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Rewinding: the hydrator renders the live dry SHA onto the proposed branch as a new commit")
				before, rewound, err := pushHydratedBranch(ctx, gitPath, testBranchDevelopmentNext, activeDrySha, "rewind to the live version")
				Expect(err).NotTo(HaveOccurred())
				sendWebhookForPush(ctx, before, testBranchDevelopmentNext)

				By("Passing the check on the rewound commit")
				commitStatus.Spec.Sha = rewound
				commitStatus.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
				Expect(k8sClient.Create(ctx, commitStatus)).To(Succeed())
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).To(Equal(rewound))
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(activeDrySha))
					g.Expect(changeTransferPolicy.Status.Proposed.CommitStatuses).To(HaveLen(1))
					g.Expect(changeTransferPolicy.Status.Proposed.CommitStatuses[0].Phase).To(Equal(string(promoterv1alpha1.CommitPhaseSuccess)))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Leaving the pull request open: its mergeSha is not the commit whose checks passed")
				Consistently(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Spec.MergeSha).To(Equal(staleMergeSha))
					g.Expect(pr.Spec.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, 5*time.Second, 250*time.Millisecond).Should(Succeed())

				By("Proposing the next dry commit, whose check has not been reported")
				nextDrySha, err := makeDryCommit(ctx, gitPath, "next dry commit")
				Expect(err).NotTo(HaveOccurred())
				before, next, err := pushHydratedBranch(ctx, gitPath, testBranchDevelopmentNext, nextDrySha, "")
				Expect(err).NotTo(HaveOccurred())
				sendWebhookForPush(ctx, before, testBranchDevelopmentNext)

				Eventually(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Spec.MergeSha).To(Equal(next))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Not merging it while its check is pending")
				Consistently(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Spec.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).To(Equal(activeTip))
				}, 5*time.Second, 250*time.Millisecond).Should(Succeed())
			})
		})

		// When hydrator.metadata has references that fail CommitMetadata CRD validation (e.g. invalid Sha,
		// invalid RepoURL), the controller would compute status that fails API server validation on patch.
		// Runtime validation in git package clears invalid fields (Sha/RepoURL) on those references so status update succeeds.
		Context("When hydrator.metadata contains references that fail API validation", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var gitPath string
			var prName string

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-bad-hydrator-refs", "default")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(false)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prName = scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)

				var err error
				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
				_ = os.RemoveAll(gitPath)
			})

			It("discards invalid references so status update succeeds and does not fail CRD validation", func() {
				By("Adding a pending commit with hydrator.metadata that has invalid references (bad Sha, bad RepoURL)")
				fullSha, shortSha := makeChangeAndHydrateRepoWithBadHydratorReferences(gitPath, gitRepo, "", "")

				By("Triggering reconciliation by updating the CTP so the controller re-fetches and applies status")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					if changeTransferPolicy.Annotations == nil {
						changeTransferPolicy.Annotations = make(map[string]string)
					}
					changeTransferPolicy.Annotations["test-trigger"] = "reconcile-after-bad-refs-push"
					err = k8sClient.Update(ctx, changeTransferPolicy)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Reconciling the resource — status patch must succeed (invalid fields cleared, reference kept)")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(fullSha))
					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).ToNot(Equal(""))
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).ToNot(Equal(""))
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.References).To(HaveLen(1))
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.References[0].Commit).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.References[0].Commit.Sha).To(BeEmpty())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.References[0].Commit.RepoURL).To(BeEmpty())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.References[0].Commit.Subject).To(Equal("Bad ref"))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying PR was created with expected title")
				Eventually(func(g Gomega) {
					pr := promoterv1alpha1.PullRequest{}
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}, &pr)
					g.Expect(err).To(Succeed())
					g.Expect(pr.Spec.Title).To(Equal(fmt.Sprintf("Promote (%s) to `%s`", shortSha, testBranchDevelopment)))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When an open PullRequest's Ready condition changes", func() {
			var gitRepo *promoterv1alpha1.GitRepository
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var prNamespacedName types.NamespacedName

			BeforeEach(func() {
				var name string
				var scmSecret *v1.Secret
				var scmProvider *promoterv1alpha1.ScmProvider
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-pr-ready-flip", "default")

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Name = utils.ChangeTransferPolicyNameForEnvironment(name+"-ps", testBranchDevelopment)
				// No auto-merge and no gates: once the PR is open, nothing but the PR itself (or the 5m periodic
				// requeue) re-enqueues the CTP.
				changeTransferPolicy.Spec.AutoMerge = new(false)
				typeNamespacedName = types.NamespacedName{Name: changeTransferPolicy.Name, Namespace: "default"}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prName := scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)
				prNamespacedName = types.NamespacedName{Name: prName, Namespace: "default"}
			})

			AfterEach(func() {
				deleteRestoreActiveCommitsForPolicy(ctx, changeTransferPolicy.Name, changeTransferPolicy.Namespace)
				_ = k8sClient.Delete(ctx, changeTransferPolicy)
			})

			// setPullRequestReady overwrites the PR's Ready condition status, standing in for a PR reconcile that
			// failed (False) and a later one that recovered (True). The PullRequest controller doesn't reconcile on
			// its own status changes, so the overwrite sticks.
			setPullRequestReady := func(status metav1.ConditionStatus) {
				GinkgoHelper()
				Eventually(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, prNamespacedName, &pr)).To(Succeed())
					ready := meta.FindStatusCondition(pr.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					ready.Status = status
					ready.Reason = "TestOverride"
					ready.Message = "set by test"
					g.Expect(k8sClient.Status().Update(ctx, &pr)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())
			}

			ctpReadyStatus := func(g Gomega) metav1.ConditionStatus {
				g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
				ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				return ready.Status
			}

			It("becomes Ready again as soon as its PullRequest recovers", func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { _ = os.RemoveAll(gitPath) })

				By("Opening a PR")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				Eventually(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, prNamespacedName, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(meta.IsStatusConditionTrue(pr.Status.Conditions, string(promoterConditions.Ready))).To(BeTrue())
					g.Expect(ctpReadyStatus(g)).To(Equal(metav1.ConditionTrue))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Failing the PR and letting the CTP inherit it")
				setPullRequestReady(metav1.ConditionFalse)
				enqueueCTP(typeNamespacedName.Namespace, typeNamespacedName.Name)
				Eventually(func(g Gomega) {
					g.Expect(ctpReadyStatus(g)).To(Equal(metav1.ConditionFalse))
					g.Expect(changeTransferPolicy.Status.Conditions).To(ContainElement(
						HaveField("Reason", string(promoterConditions.PullRequestNotReady))))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Recovering the PR without enqueueing the CTP")
				setPullRequestReady(metav1.ConditionTrue)
				// Well inside the CTP's 5m periodic requeue: only the PR update can bring it back this fast.
				Eventually(func(g Gomega) {
					g.Expect(ctpReadyStatus(g)).To(Equal(metav1.ConditionTrue))
				}, 30*time.Second).Should(Succeed())
			})
		})

		Context("When emitting promotion lifecycle events", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var commitStatus *promoterv1alpha1.CommitStatus
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var gitPath string
			var err error

			const promotionGateCSKey = "promotion-gate"

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, commitStatus, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-lifecycle-events", "default")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(true)
				changeTransferPolicy.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
					{
						Key: promotionGateCSKey,
					},
				}

				commitStatus.Spec.Name = promotionGateCSKey
				commitStatus.Labels = map[string]string{
					promoterv1alpha1.CommitStatusLabel: promotionGateCSKey,
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, commitStatus)).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
			})

			It("emits PromotionStarted, PromotionBlocked, and PromotionCompleted across the promotion flow", func() {
				By("Adding a pending commit")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Waiting for PromotionStarted and PromotionBlocked while the proposed gate is pending")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).NotTo(BeEmpty())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).NotTo(Equal(changeTransferPolicy.Status.Active.Dry.Sha))

					var eventList v1.EventList
					g.Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace("default"))).To(Succeed())
					expectEventEmitted(g, hasEventWithReason(eventList, name, constants.PromotionStartedReason))
					expectEventEmitted(g, hasEventWithReason(eventList, name, constants.PromotionBlockedReason))
					g.Expect(hasEventWithReason(eventList, name, constants.PromotionCompletedReason)).To(BeFalse())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Passing the proposed commit status gate")
				Eventually(func(g Gomega) {
					sha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+changeTransferPolicy.Spec.ProposedBranch)
					g.Expect(err).NotTo(HaveOccurred())

					commitStatus.Spec.Sha = strings.TrimSpace(sha)
					commitStatus.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
					err = k8sClient.Create(ctx, commitStatus)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting for the merge and PromotionCompleted")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(changeTransferPolicy.Status.Proposed.Dry.Sha))

					var eventList v1.EventList
					g.Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace("default"))).To(Succeed())
					expectEventEmitted(g, hasEventWithReason(eventList, name, constants.PromotionCompletedReason))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		// Happens if the active branch does not have a hydrator.metadata such as when the branch was just created
		Context("When active branch has unknown dry sha", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var gitPath string
			var err error
			var pr promoterv1alpha1.PullRequest
			var prName string

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-without-dry-sha", "default")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				// We set auto merge to false to avoid the PR being merged automatically so we can run checks on it
				changeTransferPolicy.Spec.AutoMerge = new(false)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prName = scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)

				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
			})

			It("should successfully reconcile the resource", func() {
				By("Adding a pending commit")
				fullSha, shortSha := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Reconciling the created resource")

				Eventually(func(g Gomega) {
					err = k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(fullSha))
					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).ToNot(Equal(""))
					g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).ToNot(Equal(""))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					typeNamespacedNamePR := types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}
					err := k8sClient.Get(ctx, typeNamespacedNamePR, &pr)
					g.Expect(err).To(Succeed())
					g.Expect(pr.Spec.Title).To(Equal(fmt.Sprintf("Promote (%s) to `%s`", shortSha, testBranchDevelopment)))
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Name).To(Equal(prName))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Adding another pending commit")
				_, shortSha = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}, &pr)
					g.Expect(err).To(Succeed())
					g.Expect(pr.Spec.Title).To(Equal(fmt.Sprintf("Promote (%s) to `%s`", shortSha, testBranchDevelopment)))
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Name).To(Equal(prName))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err = k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					Expect(err).To(Succeed())
					// We now have a PR so we can set it to true and then check that it gets merged
					changeTransferPolicy.Spec.AutoMerge = new(true)
					err = k8sClient.Update(ctx, changeTransferPolicy)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					typeNamespacedNamePR := types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}
					err := k8sClient.Get(ctx, typeNamespacedNamePR, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When setting mergeSha field", func() {
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var gitPath string
			var err error
			var pr promoterv1alpha1.PullRequest
			var prName string

			BeforeEach(func() {
				_, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-merge-sha", "default")

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(false)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prName = scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)

				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
			})

			It("should set mergeSha to proposed hydrated SHA", func() {
				By("Adding a pending commit")
				_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Reconciling and waiting for PR creation")

				// Verify mergeSha is set and matches the current proposed hydrated SHA
				Eventually(func(g Gomega) {
					typeNamespacedNamePR := types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}
					err := k8sClient.Get(ctx, typeNamespacedNamePR, &pr)
					g.Expect(err).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					// Verify mergeSha is set (not empty)
					g.Expect(pr.Spec.MergeSha).ToNot(BeEmpty())

					// Get the current hydrated SHA from the proposed branch
					currentHydratedSha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+changeTransferPolicy.Spec.ProposedBranch)
					g.Expect(err).NotTo(HaveOccurred())
					currentHydratedSha = strings.TrimSpace(currentHydratedSha)

					// Verify mergeSha matches the current HEAD of the proposed branch
					// This ensures that the PR will only merge if the branch head hasn't changed
					g.Expect(pr.Spec.MergeSha).To(Equal(currentHydratedSha))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		Context("When reading commit status phase", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var commitStatus *promoterv1alpha1.CommitStatus
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var gitPath string
			var err error

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, commitStatus, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-spec-phase", "default")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(false)

				changeTransferPolicy.Spec.ActiveCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
					{
						Key: healthCheckCSKey,
					},
				}

				commitStatus.Spec.Name = healthCheckCSKey
				commitStatus.Labels = map[string]string{
					promoterv1alpha1.CommitStatusLabel: healthCheckCSKey,
				}
				// Point at a non-existent GitRepository so the CommitStatus controller errors at
				// getCommitStatusProvider before reaching the fake provider's Set(), which would
				// otherwise overwrite status.phase from spec.phase on every reconcile and race
				// the Status().Update below that deliberately sets a spec/status mismatch.
				commitStatus.Spec.RepositoryReference = promoterv1alpha1.ObjectReference{Name: "nonexistent-gitrepo-flake-guard"}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, commitStatus)).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
			})

			It("should read phase from spec instead of status to avoid stale reads", func() {
				By("Adding a pending commit")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Creating CommitStatus with success in spec")
				Eventually(func(g Gomega) {
					sha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+changeTransferPolicy.Spec.ActiveBranch)
					g.Expect(err).NotTo(HaveOccurred())
					sha = strings.TrimSpace(sha)

					// Create with spec.phase = success
					commitStatus.Spec.Sha = sha
					commitStatus.Spec.Phase = promoterv1alpha1.CommitPhaseSuccess
					err = k8sClient.Create(ctx, commitStatus)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Setting status.phase to pending (creating spec/status mismatch)")
				Eventually(func(g Gomega) {
					csKey := types.NamespacedName{
						Name:      commitStatus.Name,
						Namespace: commitStatus.Namespace,
					}
					err := k8sClient.Get(ctx, csKey, commitStatus)
					g.Expect(err).To(Succeed())

					// Intentionally set status to pending while spec is success
					commitStatus.Status.Phase = promoterv1alpha1.CommitPhasePending
					err = k8sClient.Status().Update(ctx, commitStatus)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Confirming spec.phase=success but status.phase=pending (mismatch)")
				csKey := types.NamespacedName{
					Name:      commitStatus.Name,
					Namespace: commitStatus.Namespace,
				}
				err = k8sClient.Get(ctx, csKey, commitStatus)
				Expect(err).To(Succeed())
				Expect(commitStatus.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess), "spec should be success")
				Expect(commitStatus.Status.Phase).To(Equal(promoterv1alpha1.CommitPhasePending), "status should be pending")

				By("Enqueuing ChangeTransferPolicy reconcile (CommitStatus controller does not enqueue CTP when provider lookup fails)")
				enqueueCTP(typeNamespacedName.Namespace, typeNamespacedName.Name)

				By("Verifying CTP reads 'success' from spec, NOT 'pending' from status")
				// CRITICAL TEST: CTP MUST read "success" from spec.phase
				// If it reads from status.phase, it would see "pending" and this test would FAIL
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.CommitStatuses).To(HaveLen(1))
					g.Expect(changeTransferPolicy.Status.Active.CommitStatuses[0].Key).To(Equal(healthCheckCSKey))
					// This MUST be "success" - proves we read from spec, not status
					g.Expect(changeTransferPolicy.Status.Active.CommitStatuses[0].Phase).To(Equal("success"))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			// The CommitStatus here cannot be published (its GitRepository does not exist), which stands in
			// for an SCM outage. The policy must still see each phase change through its CommitStatus watch,
			// with no manual enqueue, well before its periodic requeue (shipped default 5m) could fire.
			It("sees CommitStatus phase changes in both directions without an SCM publish", func() {
				By("Adding a pending commit and waiting for the policy to record the active hydrated SHA")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				var activeSha string
				Eventually(func(g Gomega) {
					sha, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+changeTransferPolicy.Spec.ActiveBranch)
					g.Expect(err).NotTo(HaveOccurred())
					activeSha = strings.TrimSpace(sha)
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Hydrated.Sha).To(Equal(activeSha))
				}, constants.EventuallyTimeout).Should(Succeed())

				// Opening the promotion pull request wakes the policy a few times through its PullRequest
				// watch. Wait for that to settle, so the phase changes below can only reach the policy
				// through the CommitStatus watch.
				By("Waiting for the policy to stop reconciling")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					rv := changeTransferPolicy.ResourceVersion
					g.Consistently(func(g Gomega) {
						current := &promoterv1alpha1.ChangeTransferPolicy{}
						g.Expect(k8sClient.Get(ctx, typeNamespacedName, current)).To(Succeed())
						g.Expect(current.ResourceVersion).To(Equal(rv))
					}, 3*time.Second, 250*time.Millisecond).Should(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				expectActivePhase := func(phase promoterv1alpha1.CommitStatusPhase) {
					GinkgoHelper()
					Eventually(func(g Gomega) {
						g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
						g.Expect(changeTransferPolicy.Status.Active.CommitStatuses).To(HaveLen(1))
						g.Expect(changeTransferPolicy.Status.Active.CommitStatuses[0].Key).To(Equal(healthCheckCSKey))
						g.Expect(changeTransferPolicy.Status.Active.CommitStatuses[0].Phase).To(Equal(string(phase)))
					}, constants.EventuallyTimeout).Should(Succeed())
				}
				setPhase := func(phase promoterv1alpha1.CommitStatusPhase) {
					GinkgoHelper()
					Eventually(func(g Gomega) {
						g.Expect(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(commitStatus), commitStatus)).To(Succeed())
						commitStatus.Spec.Phase = phase
						g.Expect(k8sClient.Update(ctx, commitStatus)).To(Succeed())
					}, constants.EventuallyTimeout).Should(Succeed())
				}

				By("Creating the CommitStatus as pending")
				commitStatus.Spec.Sha = activeSha
				commitStatus.Spec.Phase = promoterv1alpha1.CommitPhasePending
				Expect(k8sClient.Create(ctx, commitStatus)).To(Succeed())
				expectActivePhase(promoterv1alpha1.CommitPhasePending)

				By("Moving the CommitStatus to success")
				setPhase(promoterv1alpha1.CommitPhaseSuccess)
				expectActivePhase(promoterv1alpha1.CommitPhaseSuccess)

				By("Moving the CommitStatus away from success")
				setPhase(promoterv1alpha1.CommitPhaseFailure)
				expectActivePhase(promoterv1alpha1.CommitPhaseFailure)
			})
		})

		Context("When handling PR lifecycle and finalizers", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var gitPath string
			var err error
			var prName string

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-pr-lifecycle", "default")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(false)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prName = scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)

				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, changeTransferPolicy))).To(Succeed())
				Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, gitRepo))).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
			})

			// After the ChangeTransferPolicy is deleted, either the PullRequest is gone or it no longer carries
			// ChangeTransferPolicyPullRequestFinalizer. Either outcome shows the CTP is no longer blocking PR cleanup.
			// Envtest does not run garbage collection like a real cluster, so we cannot require one branch only.
			It("should remove PullRequest finalizers when ChangeTransferPolicy is deleted", func() {
				By("Adding a pending commit")
				_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				var createdPR promoterv1alpha1.PullRequest
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}, &createdPR)
					g.Expect(err).To(Succeed())
					g.Expect(createdPR.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					g.Expect(changeTransferPolicy.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestCleanupFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Deleting ChangeTransferPolicy")
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())

				By("Ensuring the PullRequest is deleted or no longer has the ChangeTransferPolicy finalizer")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      createdPR.Name,
						Namespace: createdPR.Namespace,
					}, &createdPR)
					if errors.IsNotFound(err) {
						return
					}
					g.Expect(err).To(Succeed())
					g.Expect(createdPR.Finalizers).NotTo(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should remove CTP finalizer from PR when PR is externally closed and status is synced", func() {
				By("Adding a pending commit")
				_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Waiting for PR to be created")
				var createdPR promoterv1alpha1.PullRequest
				Eventually(func(g Gomega) {
					typeNamespacedNamePR := types.NamespacedName{
						Name:      prName,
						Namespace: "default",
					}
					err := k8sClient.Get(ctx, typeNamespacedNamePR, &createdPR)
					g.Expect(err).To(Succeed())
					g.Expect(createdPR.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(createdPR.Status.ID).ToNot(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Simulating external PR closure by setting status closed")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      createdPR.Name,
						Namespace: createdPR.Namespace,
					}, &createdPR)
					g.Expect(err).To(Succeed())

					createdPR.Status.State = promoterv1alpha1.PullRequestClosed
					err = k8sClient.Status().Update(ctx, &createdPR)
					g.Expect(err).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting for CTP to sync the PR status")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.ID).To(Equal(createdPR.Status.ID))
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestClosed))
				}, constants.EventuallyTimeout).Should(Succeed())

				// The CTP still has a pending promotion, so once the closed PR is gone it creates a new one
				// with the same name. Track the closed PR by UID so the steps below never act on its successor.
				closedPRUID := createdPR.UID

				By("Marking PR for deletion")
				err := k8sClient.Delete(ctx, &createdPR, ctrlclient.Preconditions{UID: &closedPRUID})
				// NotFound or a UID conflict means the closed PR is already gone.
				if !errors.IsNotFound(err) && !errors.IsConflict(err) {
					Expect(err).To(Succeed())
				}

				By("Verifying finalizer is removed and PR can be deleted")
				Eventually(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					err := k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(&createdPR), &pr)
					if errors.IsNotFound(err) {
						return
					}
					g.Expect(err).To(Succeed())
					g.Expect(pr.UID).NotTo(Equal(closedPRUID), "the closed PullRequest still exists")
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should remove CTP finalizer and persist unknown when PR disappears from SCM", Label(fakeSCMOnlyLabel), func() {
				By("Adding a pending commit")
				_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				prKey := types.NamespacedName{
					Name:      prName,
					Namespace: "default",
				}

				var createdPR promoterv1alpha1.PullRequest
				By("Waiting for open PR with synced CTP status")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &createdPR)).To(Succeed())
					g.Expect(createdPR.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(createdPR.Status.ID).ToNot(BeEmpty())
					g.Expect(createdPR.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
					g.Expect(createdPR.Finalizers).To(ContainElement(promoterv1alpha1.PullRequestFinalizer))
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())
				disappearedPRID := createdPR.Status.ID
				originalUID := createdPR.UID

				DeferCleanup(func() {
					Eventually(func(g Gomega) {
						var livePR promoterv1alpha1.PullRequest
						err := k8sClient.Get(ctx, prKey, &livePR)
						if errors.IsNotFound(err) {
							return
						}
						g.Expect(err).NotTo(HaveOccurred())
						livePR.Finalizers = nil
						g.Expect(ctrlclient.IgnoreNotFound(k8sClient.Update(ctx, &livePR))).To(Succeed())
					}, constants.EventuallyTimeout).Should(Succeed())
				})

				// The promotion is still pending, so the moment this PullRequest object disappears the CTP
				// creates another one with the same name and copies that successor's open status over the
				// unknown state. Hold the original with a test finalizer: createOrUpdatePullRequest skips a
				// terminating PullRequest, so unknown stays on the CTP for the assertions below.
				retainPullRequest(ctx, prKey)

				By("Simulating external removal by deleting the PR from the fake SCM")
				fakeProvider := fake.NewFakePullRequestProvider(k8sClient)
				Expect(fakeProvider.DeletePullRequest(ctx, createdPR)).To(Succeed())

				By("Triggering PullRequest reconciliation")
				triggerPRReconcile(ctx, prKey, &createdPR, originalUID)

				By("Verifying the CTP finalizer is removed and CTP records unknown with Ready=True")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &createdPR)).To(Succeed())
					g.Expect(createdPR.UID).To(Equal(originalUID))
					g.Expect(createdPR.DeletionTimestamp.IsZero()).To(BeFalse())
					g.Expect(createdPR.Finalizers).NotTo(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
					g.Expect(createdPR.Finalizers).NotTo(ContainElement(promoterv1alpha1.PullRequestFinalizer))

					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.ID).To(Equal(disappearedPRID))
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestUnknown))

					ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionTrue),
						"CTP reconcile should succeed after persisting unknown, got reason=%q message=%q", ready.Reason, ready.Message)
					g.Expect(ready.Message).NotTo(ContainSubstring("status.pullRequest.state"))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("should keep CTP finalizer on deleting PR while PullRequest reconcile is blocked", func() {
				By("Adding a pending commit and waiting for open PR with synced CTP status")
				_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				var createdPR promoterv1alpha1.PullRequest
				prKey := types.NamespacedName{
					Name:      prName,
					Namespace: "default",
				}
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &createdPR)).To(Succeed())
					g.Expect(createdPR.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(createdPR.Status.ID).ToNot(BeEmpty())
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())

				DeferCleanup(func() {
					Eventually(func(g Gomega) {
						var livePR promoterv1alpha1.PullRequest
						err := k8sClient.Get(ctx, prKey, &livePR)
						if errors.IsNotFound(err) {
							return
						}
						g.Expect(err).NotTo(HaveOccurred())
						livePR.Finalizers = nil
						g.Expect(ctrlclient.IgnoreNotFound(k8sClient.Update(ctx, &livePR))).To(Succeed())
					}, constants.EventuallyTimeout).Should(Succeed())
				})

				// Do not patch PullRequest.spec.gitRepositoryRef: CTP owns that field via SSA with
				// ForceOwnership and restores the real name before Delete can land, letting the PR
				// finalize and be recreated without a DeletionTimestamp (flake). Delete the
				// GitRepository instead. Delete first so DeletionTimestamp is set — reconcile only
				// re-adds the finalizer when that timestamp is zero — then strip it so the object
				// can finish deleting despite dependent PullRequests.
				missingGitRepositoryName := gitRepo.Name
				By("Deleting GitRepository so PullRequest provider lookup fails")
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, gitRepo)
					if errors.IsNotFound(err) {
						return
					}
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(gitRepo.DeletionTimestamp.IsZero()).To(BeFalse())
					if !controllerutil.ContainsFinalizer(gitRepo, promoterv1alpha1.GitRepositoryFinalizer) {
						return
					}
					base := gitRepo.DeepCopy()
					controllerutil.RemoveFinalizer(gitRepo, promoterv1alpha1.GitRepositoryFinalizer)
					g.Expect(k8sClient.Patch(ctx, gitRepo, ctrlclient.MergeFrom(base))).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, gitRepo)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting for the PullRequest controller to observe the missing GitRepository")
				triggerPRReconcile(ctx, prKey, &createdPR)
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &createdPR)).To(Succeed())
					g.Expect(createdPR.DeletionTimestamp.IsZero()).To(BeTrue())
					ready := meta.FindStatusCondition(createdPR.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
					g.Expect(ready.Reason).To(Equal(string(promoterConditions.ReconciliationError)))
					g.Expect(ready.Message).To(ContainSubstring(missingGitRepositoryName))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Deleting the PullRequest while provider lookup will fail on the deletion reconcile")
				Expect(k8sClient.Get(ctx, prKey, &createdPR)).To(Succeed())
				Expect(k8sClient.Delete(ctx, &createdPR)).To(Succeed())

				By("Waiting for deletion reconcile to fail without recording a terminal SCM outcome")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &createdPR)).To(Succeed())
					g.Expect(createdPR.DeletionTimestamp).ToNot(BeZero())
					g.Expect(createdPR.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					ready := meta.FindStatusCondition(createdPR.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
					g.Expect(ready.Reason).To(Equal(string(promoterConditions.ReconciliationError)))
					g.Expect(ready.Message).To(ContainSubstring(missingGitRepositoryName))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying PullRequest status stays open and the CTP finalizer is held")
				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &createdPR)).To(Succeed())
					g.Expect(createdPR.DeletionTimestamp).ToNot(BeZero())
					g.Expect(createdPR.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(createdPR.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
				}, 3*time.Second, 200*time.Millisecond).Should(Succeed())

				By("Verifying a CTP reconcile also keeps the finalizer")
				enqueueCTP(typeNamespacedName.Namespace, typeNamespacedName.Name)
				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &createdPR)).To(Succeed())
					g.Expect(createdPR.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
				}, 3*time.Second, 200*time.Millisecond).Should(Succeed())
			})

			It("should delete PR quickly when externally merged on SCM and CTP reconciles", Label(fakeSCMOnlyLabel), func() {
				setPullRequestRequeueDuration(ctx, time.Hour)

				By("Adding a pending commit and waiting for open PR")
				_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				prKey := types.NamespacedName{
					Name:      prName,
					Namespace: "default",
				}

				var createdPR promoterv1alpha1.PullRequest
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, prKey, &createdPR)
					g.Expect(err).To(Succeed())
					g.Expect(createdPR.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(createdPR.Status.ID).ToNot(BeEmpty())
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).NotTo(Equal(changeTransferPolicy.Status.Proposed.Dry.Sha))
				}, constants.EventuallyTimeout).Should(Succeed())

				fake.ResetPullRequestCallCounts(createdPR.UID)

				By("Simulating external merge on SCM (merges proposed into active and sends webhook)")
				fakeProvider := fake.NewFakePullRequestProvider(k8sClient)
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: createdPR.Name, Namespace: createdPR.Namespace}, &createdPR)).To(Succeed())
				_, err := fakeProvider.Merge(ctx, createdPR)
				Expect(err).To(Succeed())

				By("Verifying PR is deleted promptly without relying on periodic requeue")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, prKey, &createdPR)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, 30*time.Second).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).ToNot(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged))
					g.Expect(changeTransferPolicy.Status.PullRequest.MergedTargetSha).ToNot(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())

				Expect(fake.FindOpenCallCount(createdPR.UID)).To(BeNumerically(">=", 1))
			})
		})

		Context("When writing promotion history notes at PR finalization", func() {
			var name string
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var gitRepo *promoterv1alpha1.GitRepository
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var changeTransferPolicyHistory *promoterv1alpha1.ChangeTransferPolicyHistory
			var typeNamespacedName types.NamespacedName
			var ctphNamespacedName types.NamespacedName
			var gitPath string
			var err error
			var prName string
			var prKey types.NamespacedName

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-history-notes", "default")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				// We set auto merge to false so the tests control when (and by whom) the PR is merged.
				changeTransferPolicy.Spec.AutoMerge = new(false)

				// The ChangeTransferPolicy controller creates the history object. Labels on the CTP are
				// copied onto it so the view bundle can still join histories to a PromotionStrategy.
				environmentLabels := map[string]string{
					promoterv1alpha1.PromotionStrategyLabel: utils.KubeSafeLabel(name),
					promoterv1alpha1.EnvironmentLabel:       utils.KubeSafeLabel(testBranchDevelopment),
				}
				changeTransferPolicy.Labels = environmentLabels
				ctphNamespacedName = types.NamespacedName{
					Name:      utils.GetChangeTransferPolicyHistoryName(changeTransferPolicy.Name),
					Namespace: "default",
				}
				changeTransferPolicyHistory = &promoterv1alpha1.ChangeTransferPolicyHistory{}
				changeTransferPolicyHistory.Name = ctphNamespacedName.Name
				changeTransferPolicyHistory.Namespace = ctphNamespacedName.Namespace

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prName = scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)
				prKey = types.NamespacedName{
					Name:      prName,
					Namespace: "default",
				}

				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, changeTransferPolicy))).To(Succeed())
				Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, changeTransferPolicyHistory))).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
				_ = os.RemoveAll(gitPath)
			})

			// waitForPRWithTrailers waits until the PR is open on the provider and the CTP's second update pass
			// has written the trailer block into spec.commit.message, then returns the PR.
			waitForPRWithTrailers := func() promoterv1alpha1.PullRequest {
				GinkgoHelper()
				var pr promoterv1alpha1.PullRequest
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Status.ID).ToNot(BeEmpty())
					g.Expect(pr.Spec.Commit.Message).To(ContainSubstring(constants.TrailerPullRequestID + ":"))
					g.Expect(pr.Spec.MergeSha).ToNot(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())
				return pr
			}

			// expectHydratedBodyOmitsMergeCommitTrailers fails if any trailer the controller wrote onto
			// the merge commit still appears in a hydrated body. A new write-path trailer without a
			// matching strip-list entry shows up here without updating this spec.
			expectHydratedBodyOmitsMergeCommitTrailers := func(g Gomega, body, mergeCommitSha string) {
				GinkgoHelper()
				mergeMsg, err := runGitCmd(ctx, gitPath, "log", "-1", "--format=%B", mergeCommitSha)
				g.Expect(err).NotTo(HaveOccurred())
				written, err := git.ParseTrailersFromMessage(ctx, mergeMsg)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(written).ToNot(BeEmpty(), "merge commit must carry promoter trailers")

				remaining, err := git.ParseTrailersFromMessage(ctx, "subject\n\n"+body)
				g.Expect(err).NotTo(HaveOccurred())
				for key := range written {
					g.Expect(remaining).ToNot(HaveKey(key),
						"trailer %q is on the merge commit but still appears in hydrated body", key)
				}
			}

			It("writes a history note on a controller-initiated merge and builds history from it", func() {
				By("Adding a pending commit")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Waiting for the PR to carry trailers")
				pr := waitForPRWithTrailers()
				prID := pr.Status.ID
				mergeSha := pr.Spec.MergeSha

				By("Enabling auto-merge so the controller merges the PR")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)).To(Succeed())
					changeTransferPolicy.Spec.AutoMerge = new(true)
					g.Expect(k8sClient.Update(ctx, changeTransferPolicy)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting for the PR resource to be merged and cleaned up")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying the history note exists on the merge commit")
				var mergeCommitSha string
				Eventually(func(g Gomega) {
					_, err := runGitCmd(ctx, gitPath, "fetch", "origin", changeTransferPolicy.Spec.ActiveBranch)
					g.Expect(err).NotTo(HaveOccurred())
					out, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+changeTransferPolicy.Spec.ActiveBranch)
					g.Expect(err).NotTo(HaveOccurred())
					mergeCommitSha = strings.TrimSpace(out)

					note, err := fetchPromotionHistoryNote(ctx, gitPath, mergeCommitSha)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(note[constants.TrailerPullRequestID]).To(Equal([]string{prID}))
					g.Expect(note[constants.TrailerShaHydratedProposed]).To(Equal([]string{mergeSha}))
					g.Expect(note[constants.TrailerPullRequestMergeTime]).ToNot(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying the ChangeTransferPolicyHistory history is populated and promoter trailers are stripped from bodies")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, ctphNamespacedName, changeTransferPolicyHistory)).To(Succeed())
					g.Expect(changeTransferPolicyHistory.Status.History).ToNot(BeEmpty())
					entry := changeTransferPolicyHistory.Status.History[0]
					g.Expect(entry.PullRequest).ToNot(BeNil())
					g.Expect(entry.PullRequest.ID).To(Equal(prID))
					g.Expect(entry.PullRequest.PRMergeTime.IsZero()).To(BeFalse())
					g.Expect(entry.Proposed.Hydrated.Sha).To(Equal(mergeSha))
					g.Expect(entry.Active.Hydrated.Sha).To(Equal(mergeCommitSha))
					g.Expect(entry.PullRequest.MergedTargetSha).To(Equal(mergeCommitSha))

					expectHydratedBodyOmitsMergeCommitTrailers(g, changeTransferPolicy.Status.Active.Hydrated.Body, mergeCommitSha)
					expectHydratedBodyOmitsMergeCommitTrailers(g, entry.Active.Hydrated.Body, mergeCommitSha)
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("writes a history note for an externally squash-merged PR and builds history without trailers", Label(fakeSCMOnlyLabel), func() {
				By("Adding a pending commit")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Waiting for the PR to carry trailers")
				pr := waitForPRWithTrailers()
				prID := pr.Status.ID
				mergeSha := pr.Spec.MergeSha

				By("Squash-merging the proposed branch into the active branch outside the controller")
				_, err := runGitCmd(ctx, gitPath, "fetch", "origin")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "checkout", "-B", changeTransferPolicy.Spec.ActiveBranch, "origin/"+changeTransferPolicy.Spec.ActiveBranch)
				Expect(err).NotTo(HaveOccurred())
				beforeSha, err := runGitCmd(ctx, gitPath, "rev-parse", "HEAD")
				Expect(err).NotTo(HaveOccurred())
				beforeSha = strings.TrimSpace(beforeSha)
				_, err = runGitCmd(ctx, gitPath, "merge", "--squash", "origin/"+changeTransferPolicy.Spec.ProposedBranch)
				Expect(err).NotTo(HaveOccurred())
				// The squash commit message intentionally carries no trailers, exactly like a merge performed in the SCM UI.
				_, err = runGitCmd(ctx, gitPath, "commit", "-m", "external squash merge")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "push", "origin", changeTransferPolicy.Spec.ActiveBranch)
				Expect(err).NotTo(HaveOccurred())
				squashSha, err := runGitCmd(ctx, gitPath, "rev-parse", "HEAD")
				Expect(err).NotTo(HaveOccurred())
				squashSha = strings.TrimSpace(squashSha)
				sendWebhookForPush(ctx, beforeSha, changeTransferPolicy.Spec.ActiveBranch)

				By("Marking the PR as merged on the fake SCM with the squash commit SHA")
				fakeProvider := fake.NewFakePullRequestProvider(k8sClient)
				Expect(fakeProvider.MarkMergedExternally(ctx, pr, squashSha)).To(Succeed())

				By("Triggering PR reconciliation by updating the PR spec")
				triggerPRReconcile(ctx, prKey, &pr)

				By("Waiting for the PR resource to be cleaned up")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, prKey, &pr)
					g.Expect(errors.IsNotFound(err)).To(BeTrue())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying the history note exists on the squash commit")
				Eventually(func(g Gomega) {
					note, err := fetchPromotionHistoryNote(ctx, gitPath, squashSha)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(note[constants.TrailerPullRequestID]).To(Equal([]string{prID}))
					g.Expect(note[constants.TrailerShaHydratedProposed]).To(Equal([]string{mergeSha}))
					g.Expect(note[constants.TrailerPullRequestMergeTime]).ToNot(BeEmpty())
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying the ChangeTransferPolicyHistory history is populated from the note despite the trailer-less merge commit")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, ctphNamespacedName, changeTransferPolicyHistory)).To(Succeed())
					g.Expect(changeTransferPolicyHistory.Status.History).ToNot(BeEmpty())
					entry := changeTransferPolicyHistory.Status.History[0]
					g.Expect(entry.PullRequest).ToNot(BeNil())
					g.Expect(entry.PullRequest.ID).To(Equal(prID))
					g.Expect(entry.PullRequest.PRMergeTime.IsZero()).To(BeFalse())
					g.Expect(entry.Proposed.Hydrated.Sha).To(Equal(mergeSha))
					g.Expect(entry.Active.Hydrated.Sha).To(Equal(squashSha))
					g.Expect(entry.PullRequest.MergedTargetSha).To(Equal(squashSha))
				}, constants.EventuallyTimeout).Should(Succeed())
			})

			It("skips the note but still releases the PR when it was closed without merging", Label(fakeSCMOnlyLabel), func() {
				By("Adding a pending commit")
				makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				By("Waiting for the PR to carry trailers")
				pr := waitForPRWithTrailers()
				oldUID := pr.UID

				By("Closing the PR on the fake SCM without merging")
				fakeProvider := fake.NewFakePullRequestProvider(k8sClient)
				Expect(fakeProvider.Close(ctx, pr)).To(Succeed())

				By("Triggering PR reconciliation by updating the PR spec")
				triggerPRReconcile(ctx, prKey, &pr, oldUID)

				By("Waiting for the original PR resource to be cleaned up")
				// The CTP recreates the PR afterwards (the promotion is still pending), so accept either
				// not-found or a new resource with a different UID.
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, prKey, &pr)
					if errors.IsNotFound(err) {
						return
					}
					g.Expect(err).To(Succeed())
					g.Expect(pr.UID).ToNot(Equal(oldUID))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Verifying no history note was written to the active branch head")
				// The note write happens before the finalizer is released, so by the time the original PR is
				// gone any note would already be on the remote.
				_, err := runGitCmd(ctx, gitPath, "fetch", "origin", changeTransferPolicy.Spec.ActiveBranch)
				Expect(err).NotTo(HaveOccurred())
				activeHead, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+changeTransferPolicy.Spec.ActiveBranch)
				Expect(err).NotTo(HaveOccurred())
				activeHead = strings.TrimSpace(activeHead)

				// Seed a note on the proposed branch head so the notes ref provably exists on the remote.
				// Without it the assertion below would also pass when the ref is missing entirely, i.e. it
				// would stay green even if note writing were removed from the controller.
				_, err = runGitCmd(ctx, gitPath, "fetch", "origin", changeTransferPolicy.Spec.ProposedBranch)
				Expect(err).NotTo(HaveOccurred())
				proposedHead, err := runGitCmd(ctx, gitPath, "rev-parse", "origin/"+changeTransferPolicy.Spec.ProposedBranch)
				Expect(err).NotTo(HaveOccurred())
				proposedHead = strings.TrimSpace(proposedHead)
				Expect(proposedHead).ToNot(Equal(activeHead))
				seedPromotionHistoryNote(gitPath, proposedHead)
				_, err = fetchPromotionHistoryNote(ctx, gitPath, proposedHead)
				Expect(err).NotTo(HaveOccurred(), "the seeded note must be readable, otherwise the check below is vacuous")

				_, err = fetchPromotionHistoryNote(ctx, gitPath, activeHead)
				Expect(err).To(MatchError(ContainSubstring("no note found")),
					"a closed-not-merged PR must leave the merge target without a history note")
			})
		})

		Context("When an open PR is in steady state", func() {
			var (
				name                 string
				scmSecret            *v1.Secret
				scmProvider          *promoterv1alpha1.ScmProvider
				gitRepo              *promoterv1alpha1.GitRepository
				changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
				ctpKey               types.NamespacedName
				prKey                types.NamespacedName
				gitPath              string
				prName               string
			)

			BeforeEach(func() {
				var err error
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-open-pr-steady", "default")

				ctpKey = types.NamespacedName{Name: name, Namespace: "default"}
				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(false)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				prName = scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)
				prKey = types.NamespacedName{Name: prName, Namespace: "default"}

				gitPath, err = os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, changeTransferPolicy))).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
				_ = os.RemoveAll(gitPath)
			})

			waitForOpenPRWithID := func() (promoterv1alpha1.PullRequest, int64) {
				var pr promoterv1alpha1.PullRequest
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Status.ID).NotTo(BeEmpty())
					g.Expect(k8sClient.Get(ctx, ctpKey, changeTransferPolicy)).To(Succeed())
					g.Expect(changeTransferPolicy.Status.PullRequest).NotTo(BeNil())
					g.Expect(changeTransferPolicy.Status.PullRequest.ID).To(Equal(pr.Status.ID))
				}, constants.EventuallyTimeout).Should(Succeed())
				return pr, pr.Generation
			}

			// Regression for open-PR steady state with blocked promotion: routine PR status
			// writes used to Owns(PullRequest)-enqueue CTP, which SSA-reapplied the PR and
			// retriggered PR controller SCM sync in a CTP→PR→CTP feedback loop.
			It("should not enter a CTP→PR SCM feedback loop when PR status churns in steady state", Label(fakeSCMOnlyLabel), func() {
				By("Creating a pending promotion with an open PR")
				_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				pr, _ := waitForOpenPRWithID()

				fake.ResetPullRequestCallCounts(pr.UID)

				By("Simulating routine PR controller status-only writes that used to re-enqueue CTP")
				for poke := range 3 {
					Eventually(func(g Gomega) {
						g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
						pr.Status.Url = fmt.Sprintf("https://fake.example/pr/%s?poke=%d", pr.Status.ID, poke)
						g.Expect(k8sClient.Status().Update(ctx, &pr)).To(Succeed())
					}, constants.EventuallyTimeout).Should(Succeed())
				}

				By("Waiting for the last status poke to land on the PR")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.Url).To(Equal(fmt.Sprintf("https://fake.example/pr/%s?poke=2", pr.Status.ID)))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Polling SCM for an unrelated PullRequest, which must not count against this one")
				// Specs share the fake provider's counters, and a PullRequest left behind by an
				// earlier spec keeps polling FindOpen every requeue interval for the rest of the
				// suite. Prove those calls land on their own UID's counters.
				foreignPR := *pr.DeepCopy()
				foreignPR.UID = "unrelated-uid"
				_, err := fake.NewFakePullRequestProvider(k8sClient).FindOpen(ctx, foreignPR)
				Expect(err).NotTo(HaveOccurred())

				By("Verifying status churn does not drive SCM polling in a tight loop")
				// With the fix, three status-only pokes produce 0 SCM calls after reset.
				// Without it, the loop reaches 1+ FindOpen/Update pairs within ~0.5s.
				// Do not assert PR.Generation stays fixed: CTP's own RequeueAfter can still
				// rewrite Spec (and bump generation) independently of the status feedback loop.
				Consistently(func(g Gomega) {
					g.Expect(fake.FindOpenCallCount(pr.UID)).To(BeZero())
					g.Expect(fake.UpdateCallCount(pr.UID)).To(BeZero())
					g.Expect(fake.PullRequestSCMCallCount(pr.UID)).To(BeZero())
				}, 3*time.Second, 100*time.Millisecond).Should(Succeed())
			})

			It("should still hit SCM when the PR spec changes", Label(fakeSCMOnlyLabel), func() {
				By("Creating a pending promotion with an open PR")
				_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")
				pr, _ := waitForOpenPRWithID()

				fake.ResetPullRequestCallCounts(pr.UID)
				baselineFindOpen := fake.FindOpenCallCount(pr.UID)
				baselineLabel := fake.LabelCallCount(pr.UID)

				// Add a label rather than editing the title: CTP owns title/description via SSA
				// with ForceOwnership and re-templates them on its next reconcile, so a direct
				// title edit can be reverted before the PR controller observes it, leaving only a
				// non-SCM generation bump that shouldSkipSCMSync correctly skips. This CTP has no
				// spec.pullRequest.labels expression, so CTP copies the live PR's labels into its
				// apply and a manually added label survives.
				By("Adding a PR label so the PR controller must sync to SCM")
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					pr.Spec.Labels = append(pr.Spec.Labels, "steady-state-scm-sync")
					g.Expect(k8sClient.Update(ctx, &pr)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(fake.FindOpenCallCount(pr.UID)).To(BeNumerically(">", baselineFindOpen))
					g.Expect(fake.LabelCallCount(pr.UID)).To(BeNumerically(">", baselineLabel))
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		// Regression guard for kubernetes/kubernetes#135841: when SSA re-applies a
		// previously-populated nested object as the empty object {}, structured-merge
		// converts the empty object to JSON null during typed merge, and OpenAPI
		// rejects null against a non-nullable type=object field. The promoter
		// triggered this whenever setCommitMetadata wrote
		//
		//	ctp.Status.Proposed.Note = &HydratorMetadata{DrySha: ""}
		//
		// after a previous reconcile populated the same field. Every HydratorMetadata
		// field is JSON omitempty, so the SSA body serialized proposed.note as {}.
		// https://github.com/kubernetes/kubernetes/issues/134902
		Context("When proposed.note transitions populated → empty across reconciles", func() {
			var (
				name                 string
				scmSecret            *v1.Secret
				scmProvider          *promoterv1alpha1.ScmProvider
				gitRepo              *promoterv1alpha1.GitRepository
				changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
				ctpKey               types.NamespacedName
				gitPath              string
				err                  error
			)

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-note-empty-regression", "default")

				ctpKey = types.NamespacedName{Name: name, Namespace: "default"}
				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				// Avoid auto-merging so the proposed branch keeps advancing across the two
				// hydrations the test drives.
				changeTransferPolicy.Spec.AutoMerge = new(false)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				gitPath, err = cloneTestRepo(ctx, gitRepo)
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
				_ = os.RemoveAll(gitPath)
			})

			It("should not surface a status.proposed.note SSA validation error", func() {
				By("Hydrating the proposed branch with a git note so proposed.note.drySha is populated")
				firstDrySha, err := makeDryCommit(ctx, gitPath, "first dry commit")
				Expect(err).NotTo(HaveOccurred())
				Expect(hydrateEnvironment(ctx, gitPath, testBranchDevelopmentNext, firstDrySha, "hydrate dev for first dry sha")).To(Succeed())

				By("Waiting for the controller to record the populated proposed.note.drySha")
				Eventually(func(g Gomega) {
					var ctp promoterv1alpha1.ChangeTransferPolicy
					g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
					g.Expect(ctp.Status.Proposed.Note).NotTo(BeNil())
					g.Expect(ctp.Status.Proposed.Note.DrySha).To(Equal(firstDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Hydrating again, advancing the proposed branch to a new hydrated commit with NO git note")
				// makeChangeAndHydrateRepo creates a new dry commit and hydrates each
				// environment branch with a fresh hydrated commit, but does not add a
				// git note to those commits. GetHydratorNote therefore returns
				// HydratorMetadata{} on the next reconcile, and setCommitMetadata
				// serializes the SSA body with "note":{} — the populated → empty
				// transition that triggers #135841 without the schema fix.
				secondDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "second dry commit", "")
				Expect(secondDrySha).NotTo(Equal(firstDrySha))

				By("Waiting for the full status apply to record the transition without an SSA validation error")
				// Without the fix the full status SSA is rejected with 422 and the
				// conditions-only fallback leaves Proposed.Dry on the previous SHA,
				// leaves Proposed.Note populated, and writes Ready=False with the
				// apiserver error in the message. The positive signal is that full
				// status landing: Dry advances and Note is cleared. Ready=True is the
				// wrong signal here — the CTP inherits PullRequestNotReady whenever
				// the pull request reconcile is still retrying, which is routine
				// under SCM or apiserver faults and is unrelated to this apply bug.
				Eventually(func(g Gomega) {
					var ctp promoterv1alpha1.ChangeTransferPolicy
					g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())

					ready := meta.FindStatusCondition(ctp.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil(), "Ready condition should be present")
					g.Expect(ready.Message).NotTo(ContainSubstring("status.proposed.note"),
						"Ready message should not surface the kubernetes/kubernetes#135841 SSA validation error: %s", ready.Message)
					g.Expect(ready.Message).NotTo(ContainSubstring("must be of type object"),
						"Ready message should not surface the kubernetes/kubernetes#135841 SSA validation error: %s", ready.Message)

					// A conditions-only fallback cannot change these fields, so both
					// landing means the full status apply was accepted.
					g.Expect(ctp.Status.Proposed.Dry.Sha).To(Equal(secondDrySha),
						"controller should have advanced Proposed.Dry.Sha to the new dry commit")
					g.Expect(ctp.Status.Proposed.Note).To(BeNil(),
						"Status.Proposed.Note must be cleared when the new proposed hydrated commit has no git note")
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		// Regression guard: when the proposed branch advances to a new hydrated
		// commit that has no git note yet, setCommitMetadata must clear
		// Status.Proposed.Note so it does not retain the previous reconcile's
		// drySha. PromotionStrategy.updateDependentsSuccessfulCommitStatus uses
		// getEffectiveHydratedDrySha (note-first) to compute targetDrySha for
		// the DAG ordering gate; a stale Proposed.Note pointing at the
		// previous dry SHA causes the gate to compare against the wrong target
		// and mark success against an older dry, allowing e.g. production to
		// merge ahead of dev/staging before their hydrators have caught up.
		Context("When a new proposed hydrated commit arrives with no git note", func() {
			var (
				name                 string
				scmSecret            *v1.Secret
				scmProvider          *promoterv1alpha1.ScmProvider
				gitRepo              *promoterv1alpha1.GitRepository
				changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
				ctpKey               types.NamespacedName
				gitPath              string
				err                  error
			)

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-note-stale-clear", "default")

				ctpKey = types.NamespacedName{Name: name, Namespace: "default"}
				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				// Avoid auto-merging so the proposed branch keeps advancing across the two
				// hydrations the test drives.
				changeTransferPolicy.Spec.AutoMerge = new(false)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				gitPath, err = cloneTestRepo(ctx, gitRepo)
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
				_ = os.RemoveAll(gitPath)
			})

			It("should clear Status.Proposed.Note when the new proposed hydrated commit has no git note", func() {
				By("Hydrating the proposed branch with a git note so proposed.note.drySha is populated")
				firstDrySha, err := makeDryCommit(ctx, gitPath, "first dry commit")
				Expect(err).NotTo(HaveOccurred())
				Expect(hydrateEnvironment(ctx, gitPath, testBranchDevelopmentNext, firstDrySha, "hydrate dev for first dry sha")).To(Succeed())

				By("Waiting for the controller to record the populated proposed.note.drySha")
				Eventually(func(g Gomega) {
					var ctp promoterv1alpha1.ChangeTransferPolicy
					g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())
					g.Expect(ctp.Status.Proposed.Note).NotTo(BeNil())
					g.Expect(ctp.Status.Proposed.Note.DrySha).To(Equal(firstDrySha))
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Advancing the proposed branch to a new hydrated commit with NO git note")
				// makeChangeAndHydrateRepo creates a new dry commit and rehydrates
				// each environment's proposed branch with a fresh hydrated commit
				// but does NOT write a git note for the new hydrated commit. The
				// next CTP reconcile must therefore see no note for the new
				// proposed hydrated SHA and clear Status.Proposed.Note rather
				// than leaving the stale firstDrySha in place.
				secondDrySha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "second dry commit", "")
				Expect(secondDrySha).NotTo(Equal(firstDrySha))

				By("Waiting for the controller to advance Proposed.Dry to the second dry SHA and clear the stale Proposed.Note")
				Eventually(func(g Gomega) {
					var ctp promoterv1alpha1.ChangeTransferPolicy
					g.Expect(k8sClient.Get(ctx, ctpKey, &ctp)).To(Succeed())

					// Confirm the reconcile actually advanced past the first dry.
					// Without this guard, a stale (still-pending) reconcile could
					// trivially satisfy the note assertion below by virtue of
					// never having moved.
					g.Expect(ctp.Status.Proposed.Dry.Sha).To(Equal(secondDrySha),
						"controller should have advanced Proposed.Dry.Sha to the new dry commit")

					// The new proposed hydrated commit has no git note, and
					// makeChangeAndHydrateRepo never writes one. setCommitMetadata
					// must therefore clear Status.Proposed.Note to nil so
					// downstream gates (getEffectiveHydratedDrySha) do not trust
					// the firstDrySha as the current env's "effective" hydrated
					// dry. Asserting nil directly (rather than guarding with an
					// if) also pins the contract that "no note" is
					// represented as nil, not &HydratorMetadata{}.
					g.Expect(ctp.Status.Proposed.Note).To(BeNil(),
						"Status.Proposed.Note must be cleared when the new proposed hydrated commit has no git note; leaving the previous reconcile's drySha (%q) lets PromotionStrategy compute targetDrySha from a stale note and merge production ahead of dev/staging", firstDrySha)
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		// Regression test for the "stale PullRequest.spec.mergeSha after auto-resolved conflict" bug.
		//
		// Reproduction shape:
		//   1. Pre-populate the git server so the active branch and the proposed branch already
		//      have a content/content conflict on the same file before any CTP exists. Both
		//      branches share a merge-base from the initial test setup; both modify
		//      manifests-fake.yaml to different content; only the proposed branch ships an
		//      updated hydrator.metadata so a real promotion is needed.
		//   2. Create the CTP with AutoMerge=true.
		//   3. The first reconcile reads the proposed branch tip S_old, detects a conflict,
		//      runs MergeWithOursStrategy (which pushes a new merge commit S_new on the
		//      proposed branch), and *in the same reconcile cycle* calls
		//      createOrUpdatePullRequest with PR.Spec.MergeSha = ctp.Status.Proposed.Hydrated.Sha
		//      = S_old (the value calculateStatus set before the merge ran). mergePullRequests
		//      then flips PR.Spec.State to merged.
		//   4. The PullRequest controller picks up state=merged and asks the SCM provider to
		//      merge. The SCM provider compares actualSha (origin/<proposed> = S_new) against
		//      PR.Spec.MergeSha (S_old) and rejects the merge. We count this in the fake SCM
		//      via fake.MergeShaMismatchCount.
		//   5. Eventually a follow-up CTP reconcile (triggered by the PR Owns watch) re-derives
		//      Status.Proposed from the now-resolved tip and updates PR.Spec.MergeSha to S_new,
		//      after which the next merge attempt succeeds and the active branch advances.
		//
		// The merge does eventually land, but the bug burns at least one extra
		// SCM merge call per conflict-resolved promotion. The fix is
		// to short-circuit the rest of this reconcile when MergeWithOursStrategy rewrites the
		// proposed branch and requeue immediately so the next reconcile creates/updates the PR
		// with the correct mergeSha on the very next attempt.
		Context("When the active and proposed branches conflict and auto-merge is on", func() {
			var name string
			var gitRepo *promoterv1alpha1.GitRepository
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-conflict-auto-merge", "default")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(true)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				// Intentionally do not create the CTP here — the test pushes conflicting commits
				// to the git server first so that the very first CTP reconcile observes the
				// conflict.
			})

			AfterEach(func() {
				By("Cleaning up resources")
				_ = k8sClient.Delete(ctx, changeTransferPolicy)
			})

			It("does not call SCM Merge with a stale PullRequest.spec.mergeSha", Label(fakeSCMOnlyLabel), func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				defer func() { _ = os.RemoveAll(gitPath) }()

				By("Pre-populating the active and proposed branches with conflicting content")
				_, err = runGitCmd(ctx, gitPath, "clone", testGitRepoCloneURL(gitRepo), ".")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "config", "user.name", "testuser")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "config", "user.email", "testmail@test.com")
				Expect(err).NotTo(HaveOccurred())

				// Active branch: write a manifests-fake.yaml with content X.
				_, err = runGitCmd(ctx, gitPath, "checkout", "-B", testBranchDevelopment, "origin/"+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				Expect(os.WriteFile(path.Join(gitPath, "manifests-fake.yaml"), []byte("{\"side\": \"active\"}\n"), 0o644)).To(Succeed())
				_, err = runGitCmd(ctx, gitPath, "add", "manifests-fake.yaml")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "commit", "-m", "active manifest")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "push", "origin", testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())

				// Proposed branch: write a *different* manifests-fake.yaml (content Y) plus an
				// updated hydrator.metadata so the controller sees this as a real promotion.
				const proposedDrySha = "deadbeefcafefacefeedbabe1234567890abcdef"
				_, err = runGitCmd(ctx, gitPath, "checkout", "-B", testBranchDevelopmentNext, "origin/"+testBranchDevelopmentNext)
				Expect(err).NotTo(HaveOccurred())
				Expect(os.WriteFile(path.Join(gitPath, "manifests-fake.yaml"), []byte("{\"side\": \"proposed\"}\n"), 0o644)).To(Succeed())
				Expect(os.WriteFile(path.Join(gitPath, "hydrator.metadata"),
					fmt.Appendf(nil, "{\"drySha\": %q}", proposedDrySha), 0o644)).To(Succeed())
				_, err = runGitCmd(ctx, gitPath, "add", "manifests-fake.yaml", "hydrator.metadata")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "commit", "-m", "proposed hydrated commit")
				Expect(err).NotTo(HaveOccurred())
				hydratedSha, err := runGitCmd(ctx, gitPath, "rev-parse", "HEAD")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "push", "origin", testBranchDevelopmentNext)
				Expect(err).NotTo(HaveOccurred())
				By("Attaching a hydrator git note to the proposed hydrated commit (ours-merge will leave the tip without a note)")
				Expect(pushGitNote(ctx, gitPath, strings.TrimSpace(hydratedSha), proposedDrySha)).To(Succeed())

				prKey := types.NamespacedName{
					Name: scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch,
						changeTransferPolicy.Spec.ActiveBranch,
					),
					Namespace: "default",
				}

				By("Creating the CTP so its very first reconcile sees the pre-existing conflict")
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				var prUID types.UID
				Eventually(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.UID).NotTo(BeEmpty())
					prUID = pr.UID
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Waiting for the conflict-resolved PR to merge into active")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(proposedDrySha),
						"active branch should be promoted to the proposed dry SHA after auto-resolved conflict")
					g.Expect(changeTransferPolicy.Status.Proposed.Note).NotTo(BeNil(),
						"Proposed.Note must be populated after ours-merge adopts the hydrator note from the first-parent hydrated commit")
					g.Expect(changeTransferPolicy.Status.Proposed.Note.DrySha).To(Equal(proposedDrySha),
						"Proposed.Note.DrySha must match hydrator.metadata even when the proposed branch tip is an ours-merge commit with no note of its own")
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Asserting the SCM was never asked to merge with a stale mergeSha")
				Expect(fake.MergeShaMismatchCount(prUID)).To(BeNumerically("==", 0),
					"PR.Spec.MergeSha must not lag origin/<proposedBranch> after gitMergeStrategyOurs "+
						"rewrites the proposed branch tip; otherwise the PullRequest controller asks "+
						"the SCM to merge a sha origin no longer has on the source branch")
			})
		})

		// Reproduction of hydrator + pre-created -next (e.g. SCM branch protection creating
		// the proposed ref from the default branch) leaving active and proposed with no
		// merge-base. Argo CD CheckoutOrOrphan initializes the missing sync/active branch as
		// an empty orphan, then CheckoutOrNew checks out the already-existing proposed
		// branch instead of branching it from active. git merge-tree then fails with
		// "fatal: refusing to merge unrelated histories".
		Context("When active and proposed branches have unrelated histories", func() {
			var name string
			var gitRepo *promoterv1alpha1.GitRepository
			var changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			var typeNamespacedName types.NamespacedName
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider

			BeforeEach(func() {
				name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-unrelated-histories", "default")

				typeNamespacedName = types.NamespacedName{
					Name:      name,
					Namespace: "default",
				}

				changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
				changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
				changeTransferPolicy.Spec.AutoMerge = new(true)

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			})

			AfterEach(func() {
				By("Cleaning up resources")
				_ = k8sClient.Delete(ctx, changeTransferPolicy)
			})

			It("establishes a merge-base and promotes onto the orphaned active branch", func() {
				gitPath, err := os.MkdirTemp("", "*")
				Expect(err).NotTo(HaveOccurred())
				defer func() { _ = os.RemoveAll(gitPath) }()

				_, err = runGitCmd(ctx, gitPath, "clone", testGitRepoCloneURL(gitRepo), ".")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "config", "user.name", "testuser")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "config", "user.email", "testmail@test.com")
				Expect(err).NotTo(HaveOccurred())

				By("Initializing the active branch as an empty hydrator orphan, independent of the default branch")
				_, err = runGitCmd(ctx, gitPath, "checkout", "--orphan", testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "rm", "-rf", "--ignore-unmatch", ".")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "commit", "--allow-empty", "-m", "Initial commit for "+testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "push", "--force", "origin", testBranchDevelopment)
				Expect(err).NotTo(HaveOccurred())

				By("Creating the proposed branch from the default branch (as branch-protection bootstrap does) and hydrating onto it")
				defaultBranch, err := runGitCmd(ctx, gitPath, "rev-parse", "--abbrev-ref", "origin/HEAD")
				Expect(err).NotTo(HaveOccurred())
				defaultBranch, _ = strings.CutPrefix(strings.TrimSpace(defaultBranch), "origin/")
				_, err = runGitCmd(ctx, gitPath, "checkout", "-B", testBranchDevelopmentNext, "origin/"+defaultBranch)
				Expect(err).NotTo(HaveOccurred())
				const proposedDrySha = "aabbccddeeff00112233445566778899aabbccdd"
				Expect(os.WriteFile(path.Join(gitPath, "README.md"), []byte("from default branch\n"), 0o644)).To(Succeed())
				Expect(os.WriteFile(path.Join(gitPath, "manifests-fake.yaml"), []byte("{\"side\": \"proposed\"}\n"), 0o644)).To(Succeed())
				Expect(os.WriteFile(path.Join(gitPath, "hydrator.metadata"),
					fmt.Appendf(nil, "{\"drySha\": %q}", proposedDrySha), 0o644)).To(Succeed())
				_, err = runGitCmd(ctx, gitPath, "add", "README.md", "manifests-fake.yaml", "hydrator.metadata")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "commit", "-m", "proposed hydrated commit")
				Expect(err).NotTo(HaveOccurred())
				hydratedSha, err := runGitCmd(ctx, gitPath, "rev-parse", "HEAD")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "push", "--force", "origin", testBranchDevelopmentNext)
				Expect(err).NotTo(HaveOccurred())
				Expect(pushGitNote(ctx, gitPath, strings.TrimSpace(hydratedSha), proposedDrySha)).To(Succeed())

				By("Confirming git merge-tree refuses the two branches the same way as production")
				_, err = runGitCmd(ctx, gitPath, "fetch", "origin")
				Expect(err).NotTo(HaveOccurred())
				_, err = runGitCmd(ctx, gitPath, "merge-tree", "--write-tree", "origin/"+testBranchDevelopment, "origin/"+testBranchDevelopmentNext)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("unrelated histories"))

				By("Creating the CTP so its first reconcile sees the unrelated histories")
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

				By("Waiting for Promoter to join the histories and promote onto active")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionTrue), ready.Message)
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(proposedDrySha),
						"active branch should be promoted to the proposed dry SHA after unrelated histories are joined")
				}, constants.EventuallyTimeout).Should(Succeed())

				_, err = runGitCmd(ctx, gitPath, "fetch", "origin")
				Expect(err).NotTo(HaveOccurred())
				mergeBase, err := runGitCmd(ctx, gitPath, "merge-base", "origin/"+testBranchDevelopment, "origin/"+testBranchDevelopmentNext)
				Expect(err).NotTo(HaveOccurred())
				Expect(strings.TrimSpace(mergeBase)).NotTo(BeEmpty())

				By("Hydrating and promoting a subsequent change over the repaired history")
				secondDrySha, err := makeDryCommit(ctx, gitPath, "second dry commit")
				Expect(err).NotTo(HaveOccurred())
				beforeSha, _, err := pushHydratedBranch(ctx, gitPath, testBranchDevelopmentNext, secondDrySha, "second hydrated commit")
				Expect(err).NotTo(HaveOccurred())
				sendWebhookForPush(ctx, beforeSha, testBranchDevelopmentNext)

				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, typeNamespacedName, changeTransferPolicy)
					g.Expect(err).To(Succeed())
					ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionTrue), ready.Message)
					g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(Equal(secondDrySha),
						"the next ordinary promotion should succeed after the unrelated histories are repaired")
				}, constants.EventuallyTimeout).Should(Succeed())
			})
		})

		// Issue #2371: on GitHub, a repository forked from a parent with the same owner and the same environment branch
		// names. GitHub resolves an "owner:branch" head filter to the parent's branch, so when FindOpen used that filter
		// the promoter never found the pull request it opened on the fork. It treated the pull request as externally
		// merged or closed, closed it, and the ChangeTransferPolicy opened another one, until GitHub refused more than 100
		// pull requests for the head SHA.
		Context("When the repository is a GitHub fork owned by its parent's owner", func() {
			var (
				scmSecret            *v1.Secret
				scmProvider          *promoterv1alpha1.ScmProvider
				gitRepo              *promoterv1alpha1.GitRepository
				changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
				fork                 testRepo
			)

			BeforeEach(func() {
				if scmTarget.provider != scmserver.GitHub {
					Skip("needs the GitHub scmserver, the only provider that models fork networks")
				}

				name := "gh-fork-" + utils.KubeSafeUniqueName(randomString(15))
				parent := scmTarget.newRepo(ctx, name)
				By("giving the parent the environment branches the fork will also use")
				setupInitialTestGitRepoOnServer(ctx, &promoterv1alpha1.GitRepository{
					Spec: scmTarget.gitRepositorySpec(parent, promoterv1alpha1.ScmProviderObjectReference{}),
				})
				fork = scmTarget.newFork(ctx, parent)

				scmSecret = &v1.Secret{Name: name, Namespace: "default", Data: scmTarget.secretData(fork)}
				scmProvider = &promoterv1alpha1.ScmProvider{
					Name:      name,
					Namespace: "default",
					Spec:      scmTarget.scmProviderSpec(fork, name),
				}
				gitRepo = &promoterv1alpha1.GitRepository{
					Name:      name,
					Namespace: "default",
					Spec: scmTarget.gitRepositorySpec(fork, promoterv1alpha1.ScmProviderObjectReference{
						Kind: promoterv1alpha1.ScmProviderKind,
						Name: name,
					}),
				}
				changeTransferPolicy = &promoterv1alpha1.ChangeTransferPolicy{
					Name:      name,
					Namespace: "default",
					Spec: promoterv1alpha1.ChangeTransferPolicySpec{
						RepositoryReference: promoterv1alpha1.ObjectReference{Name: name},
						ProposedBranch:      testBranchDevelopmentNext,
						ActiveBranch:        testBranchDevelopment,
						AutoMerge:           new(false),
					},
				}

				Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
				Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())
			})

			AfterEach(func() {
				if scmTarget.provider != scmserver.GitHub {
					return
				}
				Expect(k8sClient.Delete(ctx, changeTransferPolicy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, gitRepo)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmProvider)).To(Succeed())
				Expect(k8sClient.Delete(ctx, scmSecret)).To(Succeed())
			})

			It("keeps the pull request it opened instead of closing and recreating it", func() {
				// Any FindOpen after the create starts the loop. Nothing in this spec changes the PullRequest after it is
				// opened, so make the periodic resync (5m by default) come around within the Consistently window.
				setPullRequestRequeueDuration(ctx, time.Second)
				gitPath := GinkgoT().TempDir()
				By("hydrating a change on the fork")
				_, _ = makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

				prKey := types.NamespacedName{
					Name:      scmTarget.prName(gitRepo, testBranchDevelopmentNext, testBranchDevelopment),
					Namespace: "default",
				}
				By("waiting for the promoter to open a pull request on the fork")
				var firstID string
				Eventually(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					g.Expect(pr.Status.ID).NotTo(BeEmpty())
					firstID = pr.Status.ID
				}, constants.EventuallyTimeout).Should(Succeed())

				By("checking that the promoter keeps that pull request open and opens no other")
				Consistently(func(g Gomega) {
					prs, err := scmTarget.admin.PullRequests(ctx, fork.ID, "")
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(prs).To(HaveLen(1), "the promoter closed its pull request and opened another")
					g.Expect(prs[0].State).To(Equal("open"))

					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.ID).To(Equal(firstID))
				}, 15*time.Second, 250*time.Millisecond).Should(Succeed())
			})
		})
	})
})

var _ = Describe("ChangeTransferPolicy proposed dry metadata validation", Label("e2e"), func() {
	const (
		activePathApp = "apps/app-one"
		wrongPath     = activePathApp + "/overlay/stag"
		testNamespace = "default"
	)

	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("with activePath", func() {
		var (
			gitRepo              *promoterv1alpha1.GitRepository
			promotionStrategy    *promoterv1alpha1.PromotionStrategy
			changeTransferPolicy promoterv1alpha1.ChangeTransferPolicy
			ctpNamespacedName    types.NamespacedName
			proposedBranch       string
		)

		BeforeEach(func() {
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			_, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "ctp-proposed-dry", testNamespace)
			setupInitialTestGitRepoForActivePath(ctx, gitRepo)

			promotionStrategy.Spec.ActivePath = activePathApp
			promotionStrategy.Spec.Environments = []promoterv1alpha1.Environment{
				{Branch: testBranchDevelopment, AutoMerge: new(false)},
			}

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			declareDependentsSuccessfulGate(promotionStrategy)
			Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
			createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)

			ctpNamespacedName = types.NamespacedName{
				Name:      utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName(promotionStrategy.Name, testBranchDevelopment)),
				Namespace: testNamespace,
			}

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, ctpNamespacedName, &changeTransferPolicy)).To(Succeed())
				g.Expect(changeTransferPolicy.Spec.ActivePath).To(Equal(activePathApp))
				proposedBranch = changeTransferPolicy.Spec.ProposedBranch
				g.Expect(proposedBranch).To(Equal(path.Join(testBranchDevelopmentNext, activePathApp)))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, promotionStrategy)
		})

		It("opens a PR when the hydrator writes metadata at activePath", func() {
			gitPath, err := cloneTestRepo(ctx, gitRepo)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.RemoveAll(gitPath) }()

			drySha, err := makeDryCommit(ctx, gitPath, "dry commit at activePath")
			Expect(err).NotTo(HaveOccurred())

			beforeSha, hydratedSha, err := pushHydratedBranchForPath(ctx, gitPath, proposedBranch,
				activePathApp, testBranchDevelopment, drySha, "hydrated at activePath")
			Expect(err).NotTo(HaveOccurred())
			Expect(pushGitNote(ctx, gitPath, hydratedSha, drySha)).To(Succeed())
			sendWebhookForPush(ctx, beforeSha, proposedBranch)

			prName := scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, ctpNamespacedName, &changeTransferPolicy)).To(Succeed())

				ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))

				g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(drySha))
				g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).To(Equal(hydratedSha))
				g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).NotTo(Equal(changeTransferPolicy.Status.Active.Hydrated.Sha))

				err := k8sClient.Get(ctx, types.NamespacedName{Name: prName, Namespace: testNamespace}, &promoterv1alpha1.PullRequest{})
				g.Expect(err).NotTo(HaveOccurred())
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("reconciles successfully when proposed matches active before any new hydration", func() {
			gitPath, err := cloneTestRepo(ctx, gitRepo)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.RemoveAll(gitPath) }()

			_, err = runGitCmd(ctx, gitPath, "fetch", "origin")
			Expect(err).NotTo(HaveOccurred())
			_, err = runGitCmd(ctx, gitPath, "checkout", "-B", proposedBranch, "origin/"+testBranchDevelopment)
			Expect(err).NotTo(HaveOccurred())
			beforeSha, err := runGitCmd(ctx, gitPath, "rev-parse", proposedBranch)
			Expect(err).NotTo(HaveOccurred())
			_, err = runGitCmd(ctx, gitPath, "push", "-u", "origin", proposedBranch)
			Expect(err).NotTo(HaveOccurred())
			sendWebhookForPush(ctx, strings.TrimSpace(beforeSha), proposedBranch)

			prName := scmTarget.prName(gitRepo, changeTransferPolicy.Spec.ProposedBranch, changeTransferPolicy.Spec.ActiveBranch)

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, ctpNamespacedName, &changeTransferPolicy)).To(Succeed())

				ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))

				g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(BeEmpty())
				g.Expect(changeTransferPolicy.Status.Active.Dry.Sha).To(BeEmpty())
				g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).To(Equal(changeTransferPolicy.Status.Active.Hydrated.Sha))

				err := k8sClient.Get(ctx, types.NamespacedName{Name: prName, Namespace: testNamespace}, &promoterv1alpha1.PullRequest{})
				g.Expect(errors.IsNotFound(err)).To(BeTrue())
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("fails reconciliation when the hydrator writes metadata outside activePath", func() {
			gitPath, err := cloneTestRepo(ctx, gitRepo)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.RemoveAll(gitPath) }()

			drySha, err := makeDryCommit(ctx, gitPath, "dry commit at wrong path")
			Expect(err).NotTo(HaveOccurred())

			beforeSha, hydratedSha, err := pushHydratedBranchForPath(ctx, gitPath, proposedBranch,
				wrongPath, testBranchDevelopment, drySha, "hydrated outside activePath")
			Expect(err).NotTo(HaveOccurred())
			Expect(pushGitNote(ctx, gitPath, hydratedSha, drySha)).To(Succeed())
			sendWebhookForPush(ctx, beforeSha, proposedBranch)

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, ctpNamespacedName, &changeTransferPolicy)).To(Succeed())

				ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Reason).To(Equal(string(promoterConditions.ReconciliationError)))

				metadataPath := path.Join(activePathApp, "hydrator.metadata")
				g.Expect(ready.Message).To(ContainSubstring(changeTransferPolicy.Spec.ProposedBranch))
				g.Expect(ready.Message).To(ContainSubstring(changeTransferPolicy.Status.Proposed.Hydrated.Sha))
				g.Expect(ready.Message).To(ContainSubstring(metadataPath))
				g.Expect(ready.Message).To(ContainSubstring(drySha))

				g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(BeEmpty())
				g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).NotTo(BeEmpty())
				g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).NotTo(Equal(changeTransferPolicy.Status.Active.Hydrated.Sha))

				var eventList v1.EventList
				g.Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace(changeTransferPolicy.Namespace))).To(Succeed())
				proposedHydratedSha := changeTransferPolicy.Status.Proposed.Hydrated.Sha
				expectEventEmitted(g, slices.ContainsFunc(eventList.Items, func(e v1.Event) bool {
					return e.InvolvedObject.Name == changeTransferPolicy.Name &&
						e.Reason == constants.MissingProposedHydratorMetadataReason &&
						strings.Contains(e.Message, changeTransferPolicy.Spec.ProposedBranch) &&
						strings.Contains(e.Message, proposedHydratedSha) &&
						strings.Contains(e.Message, metadataPath)
				}))

				prList := promoterv1alpha1.PullRequestList{}
				g.Expect(k8sClient.List(ctx, &prList, ctrlclient.InNamespace(changeTransferPolicy.Namespace), ctrlclient.MatchingLabels(map[string]string{
					promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(changeTransferPolicy.Name),
				}))).To(Succeed())
				g.Expect(prList.Items).To(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("fails reconciliation when metadata is outside activePath and no git note exists", func() {
			gitPath, err := cloneTestRepo(ctx, gitRepo)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.RemoveAll(gitPath) }()

			drySha, err := makeDryCommit(ctx, gitPath, "dry commit without note")
			Expect(err).NotTo(HaveOccurred())

			beforeSha, _, err := pushHydratedBranchForPath(ctx, gitPath, proposedBranch,
				wrongPath, testBranchDevelopment, drySha, "hydrated outside activePath without note")
			Expect(err).NotTo(HaveOccurred())
			sendWebhookForPush(ctx, beforeSha, proposedBranch)

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, ctpNamespacedName, &changeTransferPolicy)).To(Succeed())

				ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Reason).To(Equal(string(promoterConditions.ReconciliationError)))

				metadataPath := path.Join(activePathApp, "hydrator.metadata")
				g.Expect(ready.Message).To(ContainSubstring(changeTransferPolicy.Spec.ProposedBranch))
				g.Expect(ready.Message).To(ContainSubstring(changeTransferPolicy.Status.Proposed.Hydrated.Sha))
				g.Expect(ready.Message).To(ContainSubstring(metadataPath))

				g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(BeEmpty())
				g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).NotTo(BeEmpty())
				g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).NotTo(Equal(changeTransferPolicy.Status.Active.Hydrated.Sha))

				var eventList v1.EventList
				g.Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace(changeTransferPolicy.Namespace))).To(Succeed())
				proposedHydratedSha := changeTransferPolicy.Status.Proposed.Hydrated.Sha
				expectEventEmitted(g, slices.ContainsFunc(eventList.Items, func(e v1.Event) bool {
					return e.InvolvedObject.Name == changeTransferPolicy.Name &&
						e.Reason == constants.MissingProposedHydratorMetadataReason &&
						strings.Contains(e.Message, changeTransferPolicy.Spec.ProposedBranch) &&
						strings.Contains(e.Message, proposedHydratedSha) &&
						strings.Contains(e.Message, metadataPath)
				}))

				prList := promoterv1alpha1.PullRequestList{}
				g.Expect(k8sClient.List(ctx, &prList, ctrlclient.InNamespace(changeTransferPolicy.Namespace), ctrlclient.MatchingLabels(map[string]string{
					promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(changeTransferPolicy.Name),
				}))).To(Succeed())
				g.Expect(prList.Items).To(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Context("without activePath", func() {
		var (
			gitRepo              *promoterv1alpha1.GitRepository
			changeTransferPolicy *promoterv1alpha1.ChangeTransferPolicy
			ctpNamespacedName    types.NamespacedName
		)

		BeforeEach(func() {
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			var name string
			name, scmSecret, scmProvider, gitRepo, _, changeTransferPolicy = changeTransferPolicyResources(ctx, "ctp-proposed-dry-no-path", testNamespace)

			changeTransferPolicy.Spec.ProposedBranch = testBranchDevelopmentNext
			changeTransferPolicy.Spec.ActiveBranch = testBranchDevelopment
			changeTransferPolicy.Spec.AutoMerge = new(false)

			ctpNamespacedName = types.NamespacedName{Name: name, Namespace: testNamespace}

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			Expect(k8sClient.Create(ctx, changeTransferPolicy)).To(Succeed())

			// Wait for the initial reconcile so status.proposed.hydrated.sha is set.
			// Webhook matching uses that field as the push "before" SHA.
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, ctpNamespacedName, changeTransferPolicy)).To(Succeed())
				g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).NotTo(BeEmpty())
				g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).
					To(Equal(changeTransferPolicy.Status.Active.Hydrated.Sha))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, changeTransferPolicy)
		})

		It("opens a PR when the hydrator writes metadata at the repository root", func() {
			gitPath, err := os.MkdirTemp("", "*")
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.RemoveAll(gitPath) }()

			fullSha, _ := makeChangeAndHydrateRepo(gitPath, gitRepo, "", "")

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, ctpNamespacedName, changeTransferPolicy)).To(Succeed())

				ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(Equal(fullSha))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("fails reconciliation when metadata is not at the repository root", func() {
			gitPath, err := cloneTestRepo(ctx, gitRepo)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.RemoveAll(gitPath) }()

			drySha, err := makeDryCommit(ctx, gitPath, "dry commit for misplaced root metadata")
			Expect(err).NotTo(HaveOccurred())

			beforeSha, _, err := pushHydratedBranchWithMetadataAtOnly(ctx, gitPath, testBranchDevelopmentNext,
				testBranchDevelopment, "apps/nested/hydrator.metadata", drySha, "hydrated under apps/nested")
			Expect(err).NotTo(HaveOccurred())
			sendWebhookForPush(ctx, beforeSha, testBranchDevelopmentNext)

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, ctpNamespacedName, changeTransferPolicy)).To(Succeed())

				ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Reason).To(Equal(string(promoterConditions.ReconciliationError)))

				metadataPath := "hydrator.metadata"
				g.Expect(ready.Message).To(ContainSubstring(changeTransferPolicy.Spec.ProposedBranch))
				g.Expect(ready.Message).To(ContainSubstring(changeTransferPolicy.Status.Proposed.Hydrated.Sha))
				g.Expect(ready.Message).To(ContainSubstring(metadataPath))

				g.Expect(changeTransferPolicy.Status.Proposed.Dry.Sha).To(BeEmpty())
				g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).NotTo(BeEmpty())
				g.Expect(changeTransferPolicy.Status.Proposed.Hydrated.Sha).NotTo(Equal(changeTransferPolicy.Status.Active.Hydrated.Sha))

				var eventList v1.EventList
				g.Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace(changeTransferPolicy.Namespace))).To(Succeed())
				proposedHydratedSha := changeTransferPolicy.Status.Proposed.Hydrated.Sha
				expectEventEmitted(g, slices.ContainsFunc(eventList.Items, func(e v1.Event) bool {
					return e.InvolvedObject.Name == changeTransferPolicy.Name &&
						e.Reason == constants.MissingProposedHydratorMetadataReason &&
						strings.Contains(e.Message, changeTransferPolicy.Spec.ProposedBranch) &&
						strings.Contains(e.Message, proposedHydratedSha) &&
						strings.Contains(e.Message, metadataPath)
				}))

				prList := promoterv1alpha1.PullRequestList{}
				g.Expect(k8sClient.List(ctx, &prList, ctrlclient.InNamespace(changeTransferPolicy.Namespace), ctrlclient.MatchingLabels(map[string]string{
					promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(changeTransferPolicy.Name),
				}))).To(Succeed())
				g.Expect(prList.Items).To(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Context("before the hydrator creates the proposed branch", func() {
		var (
			gitRepo              *promoterv1alpha1.GitRepository
			promotionStrategy    *promoterv1alpha1.PromotionStrategy
			changeTransferPolicy promoterv1alpha1.ChangeTransferPolicy
			ctpNamespacedName    types.NamespacedName
		)

		BeforeEach(func() {
			var scmSecret *v1.Secret
			var scmProvider *promoterv1alpha1.ScmProvider
			_, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "ctp-proposed-dry-wait", testNamespace)
			setupInitialTestGitRepoForActivePath(ctx, gitRepo)

			promotionStrategy.Spec.ActivePath = activePathApp
			promotionStrategy.Spec.Environments = []promoterv1alpha1.Environment{
				{Branch: testBranchDevelopment, AutoMerge: new(false)},
			}

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			declareDependentsSuccessfulGate(promotionStrategy)
			Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
			createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)

			ctpNamespacedName = types.NamespacedName{
				Name:      utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName(promotionStrategy.Name, testBranchDevelopment)),
				Namespace: testNamespace,
			}
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, promotionStrategy)
		})

		It("reports the missing proposed branch instead of MissingProposedHydratorMetadata", func() {
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, ctpNamespacedName, &changeTransferPolicy)).To(Succeed())

				ready := meta.FindStatusCondition(changeTransferPolicy.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Reason).To(Equal(string(promoterConditions.ReconciliationError)))
				g.Expect(ready.Message).To(ContainSubstring(changeTransferPolicy.Spec.ProposedBranch))

				var eventList v1.EventList
				g.Expect(k8sClient.List(ctx, &eventList, ctrlclient.InNamespace(testNamespace))).To(Succeed())
				g.Expect(hasEventWithReason(eventList, changeTransferPolicy.Name, constants.MissingProposedHydratorMetadataReason)).To(BeFalse())
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})
})

// liveRestoreActiveCommitsForPolicy lists RestoreActiveCommits the ChangeTransferPolicy controller
// treats as live for ctp. Specs on one ginkgo process share an envtest, so a cluster-wide list
// also returns restores adopted by earlier specs.
func liveRestoreActiveCommitsForPolicy(ctx context.Context, g Gomega, ctp *promoterv1alpha1.ChangeTransferPolicy) []promoterv1alpha1.RestoreActiveCommit {
	GinkgoHelper()
	var racList promoterv1alpha1.RestoreActiveCommitList
	g.Expect(k8sClient.List(ctx, &racList, ctrlclient.InNamespace(ctp.Namespace))).To(Succeed())
	matched := make([]promoterv1alpha1.RestoreActiveCommit, 0, len(racList.Items))
	for i := range racList.Items {
		rc := &racList.Items[i]
		if changeTransferPolicyNameForRestore(rc) != ctp.Name || !rc.DeletionTimestamp.IsZero() {
			continue
		}
		matched = append(matched, *rc)
	}
	return matched
}

// changeTransferPolicyNameForRestore returns the name of the ChangeTransferPolicy a RestoreActiveCommit
// selects: the policy its PromotionStrategy creates for spec.branch. It is empty when either is unset.
func changeTransferPolicyNameForRestore(rc *promoterv1alpha1.RestoreActiveCommit) string {
	if rc.Spec.PromotionStrategyRef.Name == "" || rc.Spec.Branch == "" {
		return ""
	}
	return utils.ChangeTransferPolicyNameForEnvironment(rc.Spec.PromotionStrategyRef.Name, rc.Spec.Branch)
}

// deleteRestoreActiveCommitsForPolicy deletes every RestoreActiveCommit that selects ctpName, including
// one the controller adopted after a test deleted the object it created. Best-effort: the finalizer
// releases on the following reconcile.
func deleteRestoreActiveCommitsForPolicy(ctx context.Context, ctpName, namespace string) {
	var racList promoterv1alpha1.RestoreActiveCommitList
	if err := k8sClient.List(ctx, &racList, ctrlclient.InNamespace(namespace)); err != nil {
		return
	}
	for i := range racList.Items {
		rc := &racList.Items[i]
		if changeTransferPolicyNameForRestore(rc) != ctpName {
			continue
		}
		_ = k8sClient.Delete(ctx, rc)
	}
}

// expectEventEmitted asserts found, which says whether a spec's expected event is present. Events are
// best-effort, so with faults injected it asserts nothing: a faulted Event write is dropped for good, and an
// injected failure can change which events a controller emits (one sent only on a healthy-to-failed
// transition, for example, is skipped when an injected fault already failed the object).
func expectEventEmitted(g Gomega, found bool) {
	if faultsInjected {
		return
	}
	g.Expect(found).To(BeTrue(), "expected event was not emitted")
}

// hasEventWithReason reports whether eventList contains an event for the named involved object
// with the given reason.
func hasEventWithReason(eventList v1.EventList, involvedName, reason string) bool {
	return hasEventWithReasonAndMessage(eventList, involvedName, reason, "")
}

// hasEventWithReasonAndMessage is hasEventWithReason narrowed to events whose message contains
// the given substring.
func hasEventWithReasonAndMessage(eventList v1.EventList, involvedName, reason, messageSubstring string) bool {
	return slices.ContainsFunc(eventList.Items, func(e v1.Event) bool {
		return e.InvolvedObject.Name == involvedName && e.Reason == reason && strings.Contains(e.Message, messageSubstring)
	})
}

//nolint:unparam // namespace is always "default" in tests but kept for consistency with other test helpers
func changeTransferPolicyResources(ctx context.Context, name, namespace string) (string, *v1.Secret, *promoterv1alpha1.ScmProvider, *promoterv1alpha1.GitRepository, *promoterv1alpha1.CommitStatus, *promoterv1alpha1.ChangeTransferPolicy) {
	name = name + "-" + utils.KubeSafeUniqueName(randomString(15))
	repo := scmTarget.newRepo(ctx, name)
	gitRepo := &promoterv1alpha1.GitRepository{
		Name:      name,
		Namespace: namespace,
		Spec: scmTarget.gitRepositorySpec(repo, promoterv1alpha1.ScmProviderObjectReference{
			Kind: promoterv1alpha1.ScmProviderKind,
			Name: name,
		}),
	}
	setupInitialTestGitRepoOnServer(ctx, gitRepo)

	scmSecret := &v1.Secret{
		TypeMeta:  metav1.TypeMeta{},
		Name:      name,
		Namespace: namespace,
		Data:      scmTarget.secretData(repo),
	}

	scmProvider := &promoterv1alpha1.ScmProvider{
		TypeMeta:  metav1.TypeMeta{},
		Name:      name,
		Namespace: namespace,
		Spec:      scmTarget.scmProviderSpec(repo, name),
		Status:    promoterv1alpha1.ScmProviderStatus{},
	}

	commitStatus := &promoterv1alpha1.CommitStatus{
		TypeMeta:  metav1.TypeMeta{},
		Name:      name,
		Namespace: namespace,
		Spec: promoterv1alpha1.CommitStatusSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{
				Name: name,
			},
			Sha:         "",
			Name:        "",
			Description: "",
			Phase:       promoterv1alpha1.CommitPhasePending,
			Url:         "",
		},
	}

	changeTransferPolicy := &promoterv1alpha1.ChangeTransferPolicy{
		Name:      name,
		Namespace: namespace,
		Spec: promoterv1alpha1.ChangeTransferPolicySpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{
				Name: name,
			},
		},
	}

	return name, scmSecret, scmProvider, gitRepo, commitStatus, changeTransferPolicy
}

// fetchPromotionHistoryNote fetches the promotion-history notes ref into the given clone and returns the
// parsed note for sha. Errors when the notes ref does not exist on the remote or no note exists for sha.
func fetchPromotionHistoryNote(ctx context.Context, gitPath, sha string) (map[string][]string, error) {
	if _, err := runGitCmd(ctx, gitPath, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef); err != nil {
		return nil, err
	}
	out, err := runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "show", sha)
	if err != nil {
		return nil, err
	}
	var note map[string][]string
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &note); err != nil {
		return nil, fmt.Errorf("failed to unmarshal history note: %w", err)
	}
	return note, nil
}

// seedPromotionHistoryNote writes a note on sha from the given clone and pushes the promotion-history notes
// ref, so that a later "there is no note for X" assertion fails on a missing note rather than on a missing
// notes ref.
func seedPromotionHistoryNote(gitPath, sha string) {
	GinkgoHelper()
	_, err := runGitCmd(ctx, gitPath, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m", `{"Seeded":["true"]}`, sha)
	Expect(err).NotTo(HaveOccurred())
	_, err = runGitCmd(ctx, gitPath, "push", "origin", git.PromoterHistoryNotesRef)
	Expect(err).NotTo(HaveOccurred())
}
