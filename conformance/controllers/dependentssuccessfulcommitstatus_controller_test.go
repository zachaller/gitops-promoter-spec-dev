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
	"net/url"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	promoterConditions "github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/conditions"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/utils"
)

//go:embed testdata/DependentsSuccessfulCommitStatus.yaml
var testDependentsSuccessfulCommitStatusYAML string

// psEnvsWithLinearDependsOn returns a copy of environments wired as an explicit linear chain.
func psEnvsWithLinearDependsOn(environments []promoterv1alpha1.Environment) []promoterv1alpha1.Environment {
	out := make([]promoterv1alpha1.Environment, len(environments))
	copy(out, environments)
	for i := range out {
		if i == 0 {
			out[i].DependsOn = nil
		} else {
			out[i].DependsOn = []string{out[i-1].Branch}
		}
	}
	return out
}

var _ = Describe("DependentsSuccessfulCommitStatus Controller", func() {
	Context("When unmarshalling the test data", func() {
		It("should unmarshal the DependentsSuccessfulCommitStatus resource", func() {
			err := unmarshalYamlStrict(testDependentsSuccessfulCommitStatusYAML, &promoterv1alpha1.DependentsSuccessfulCommitStatus{})
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Context("When the PromotionStrategy is missing", func() {
		var (
			ctx                              context.Context
			dependentsSuccessfulCommitStatus *promoterv1alpha1.DependentsSuccessfulCommitStatus
		)

		BeforeEach(func() {
			ctx = context.Background()
			By("Creating a DependentsSuccessfulCommitStatus that references a non-existent PromotionStrategy")
			dependentsSuccessfulCommitStatus = &promoterv1alpha1.DependentsSuccessfulCommitStatus{
				Name:      "dag-missing-ps",
				Namespace: "default",
				Spec: promoterv1alpha1.DependentsSuccessfulCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: "non-existent"},
					Key:                  promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
				},
			}
			Expect(k8sClient.Create(ctx, dependentsSuccessfulCommitStatus)).To(Succeed())
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, dependentsSuccessfulCommitStatus)
		})

		It("should set Ready=False when the PromotionStrategy is not found", func() {
			Eventually(func(g Gomega) {
				updated := &promoterv1alpha1.DependentsSuccessfulCommitStatus{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dependentsSuccessfulCommitStatus), updated)).To(Succeed())
				readyCondition := meta.FindStatusCondition(updated.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(readyCondition).ToNot(BeNil())
				g.Expect(readyCondition.Status).To(Equal(metav1.ConditionFalse))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Context("When reconciling against a PromotionStrategy", func() {
		var (
			ctx                              context.Context
			name                             string
			scmSecret                        *v1.Secret
			scmProvider                      *promoterv1alpha1.ScmProvider
			gitRepo                          *promoterv1alpha1.GitRepository
			promotionStrategy                *promoterv1alpha1.PromotionStrategy
			dependentsSuccessfulCommitStatus *promoterv1alpha1.DependentsSuccessfulCommitStatus
		)

		BeforeEach(func() {
			ctx = context.Background()
			dependentsSuccessfulCommitStatus = nil

			By("Setting up test git repository and PromotionStrategy")
			name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "dependents-successful-commit-status-controller-test", "default")

			promotionStrategy.Spec.ProposedCommitStatuses = nil
			setupInitialTestGitRepoOnServer(ctx, gitRepo)

			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
		})

		AfterEach(func() {
			By("Cleaning up test resources")
			if dependentsSuccessfulCommitStatus != nil {
				_ = k8sClient.Delete(ctx, dependentsSuccessfulCommitStatus)
			}
			if promotionStrategy != nil {
				_ = k8sClient.Delete(ctx, promotionStrategy)
			}
			if gitRepo != nil {
				_ = k8sClient.Delete(ctx, gitRepo)
			}
			if scmProvider != nil {
				_ = k8sClient.Delete(ctx, scmProvider)
			}
			if scmSecret != nil {
				_ = k8sClient.Delete(ctx, scmSecret)
			}
		})

		It("should mirror gate fields on status.environments from child CommitStatuses", func() {
			By("Wiring explicit dependsOn on the PromotionStrategy")
			Eventually(func(g Gomega) {
				ps := &promoterv1alpha1.PromotionStrategy{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(promotionStrategy), ps)).To(Succeed())
				ps.Spec.Environments = psEnvsWithLinearDependsOn(ps.Spec.Environments)
				g.Expect(k8sClient.Update(ctx, ps)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Creating a DependentsSuccessfulCommitStatus with a URL template")
			dependentsSuccessfulCommitStatus = &promoterv1alpha1.DependentsSuccessfulCommitStatus{
				Name:      name,
				Namespace: "default",
				Spec: promoterv1alpha1.DependentsSuccessfulCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
					URL: promoterv1alpha1.URLConfig{
						Template: "https://example.com/ui?env={{ .Environment }}",
					},
				},
			}
			Expect(k8sClient.Create(ctx, dependentsSuccessfulCommitStatus)).To(Succeed())

			By("Waiting for the DependentsSuccessfulCommitStatus to become Ready")
			Eventually(func(g Gomega) {
				updated := &promoterv1alpha1.DependentsSuccessfulCommitStatus{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dependentsSuccessfulCommitStatus), updated)).To(Succeed())
				readyCondition := meta.FindStatusCondition(updated.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(readyCondition).ToNot(BeNil())
				g.Expect(readyCondition.Status).To(Equal(metav1.ConditionTrue))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Creating a proposed change so the DAG writes CommitStatuses and status.environments")
			gitPath, err := os.MkdirTemp("", "*")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(gitPath) })
			makeChangeAndHydrateRepo(gitPath, gitRepo, "status environments test change", "")

			By("Checking status.environments gate fields mirror child CommitStatus spec")
			Eventually(func(g Gomega) {
				updatedDSCS := &promoterv1alpha1.DependentsSuccessfulCommitStatus{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dependentsSuccessfulCommitStatus), updatedDSCS)).To(Succeed())
				g.Expect(updatedDSCS.Status.Environments).ToNot(BeEmpty())

				var eligible int
				for i := range updatedDSCS.Status.Environments {
					envStatus := updatedDSCS.Status.Environments[i]
					cs := &promoterv1alpha1.CommitStatus{}
					csName := utils.CommitStatusResourceName(ctx, dependentsSuccessfulCommitStatus, envStatus.Branch)
					err := k8sClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: csName}, cs)
					if k8serrors.IsNotFound(err) {
						continue
					}
					g.Expect(err).NotTo(HaveOccurred())
					eligible++
					g.Expect(envStatus.Phase).NotTo(BeEmpty(), "branch %s has a child CommitStatus but no gate fields on status.environments", envStatus.Branch)
					g.Expect(envStatus.Phase).To(Equal(cs.Spec.Phase), "branch %s", envStatus.Branch)
					g.Expect(envStatus.Description).To(Equal(cs.Spec.Description), "branch %s", envStatus.Branch)
					g.Expect(envStatus.Url).To(Equal(cs.Spec.Url), "branch %s", envStatus.Branch)
					g.Expect(envStatus.ReportedSha).To(Equal(cs.Spec.Sha), "branch %s", envStatus.Branch)
				}
				g.Expect(eligible).To(BeNumerically(">=", 1), "expected at least one child CommitStatus before checking status.environments mirrors")
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should render url.template onto per-environment CommitStatuses", func() {
			By("Wiring explicit dependsOn on the PromotionStrategy")
			Eventually(func(g Gomega) {
				ps := &promoterv1alpha1.PromotionStrategy{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(promotionStrategy), ps)).To(Succeed())
				ps.Spec.Environments = psEnvsWithLinearDependsOn(ps.Spec.Environments)
				g.Expect(k8sClient.Update(ctx, ps)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Creating a DependentsSuccessfulCommitStatus with a URL template that includes the environment")
			dependentsSuccessfulCommitStatus = &promoterv1alpha1.DependentsSuccessfulCommitStatus{
				Name:      name,
				Namespace: "default",
				Spec: promoterv1alpha1.DependentsSuccessfulCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
					URL: promoterv1alpha1.URLConfig{
						Template: "https://example.com/ui?env={{ .Environment }}",
					},
				},
			}
			Expect(k8sClient.Create(ctx, dependentsSuccessfulCommitStatus)).To(Succeed())

			By("Waiting for the DependentsSuccessfulCommitStatus to become Ready")
			Eventually(func(g Gomega) {
				updated := &promoterv1alpha1.DependentsSuccessfulCommitStatus{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dependentsSuccessfulCommitStatus), updated)).To(Succeed())
				readyCondition := meta.FindStatusCondition(updated.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(readyCondition).ToNot(BeNil())
				g.Expect(readyCondition.Status).To(Equal(metav1.ConditionTrue))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Creating a proposed change so the DAG writes CommitStatuses")
			gitPath, err := os.MkdirTemp("", "*")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(gitPath) })
			makeChangeAndHydrateRepo(gitPath, gitRepo, "url template test change", "")

			By("Checking that each environment CommitStatus has the rendered URL")
			for _, branch := range []string{testBranchDevelopment, testBranchStaging, testBranchProduction} {
				Eventually(func(g Gomega) {
					cs := &promoterv1alpha1.CommitStatus{}
					csName := utils.CommitStatusResourceName(ctx, dependentsSuccessfulCommitStatus, branch)
					g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: csName}, cs)).To(Succeed())
					g.Expect(cs.Spec.Url).To(Equal("https://example.com/ui?env=" + branch))
				}, constants.EventuallyTimeout).Should(Succeed())
			}
		})

		It("should set publishTo on per-environment CommitStatuses", func() {
			By("Wiring explicit dependsOn on the PromotionStrategy")
			Eventually(func(g Gomega) {
				ps := &promoterv1alpha1.PromotionStrategy{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(promotionStrategy), ps)).To(Succeed())
				ps.Spec.Environments = psEnvsWithLinearDependsOn(ps.Spec.Environments)
				g.Expect(k8sClient.Update(ctx, ps)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Creating a DependentsSuccessfulCommitStatus with an empty publishTo")
			dependentsSuccessfulCommitStatus = &promoterv1alpha1.DependentsSuccessfulCommitStatus{
				Name:      name,
				Namespace: "default",
				Spec: promoterv1alpha1.DependentsSuccessfulCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
					PublishTo:            &[]promoterv1alpha1.CommitStatusPublishTo{},
				},
			}
			Expect(k8sClient.Create(ctx, dependentsSuccessfulCommitStatus)).To(Succeed())

			By("Creating a proposed change so the DAG writes CommitStatuses")
			gitPath, err := os.MkdirTemp("", "*")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(gitPath) })
			makeChangeAndHydrateRepo(gitPath, gitRepo, "skip scm test change", "")

			By("Checking that each environment CommitStatus has an empty publishTo and a phase")
			for _, branch := range []string{testBranchDevelopment, testBranchStaging, testBranchProduction} {
				Eventually(func(g Gomega) {
					cs := &promoterv1alpha1.CommitStatus{}
					csName := utils.CommitStatusResourceName(ctx, dependentsSuccessfulCommitStatus, branch)
					g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: csName}, cs)).To(Succeed())
					g.Expect(cs.Spec.PublishTo).To(HaveValue(BeEmpty()))
					g.Expect(cs.Status.Phase).To(Equal(cs.Spec.Phase))
				}, constants.EventuallyTimeout).Should(Succeed())
			}
		})

		It("should infer a linear dependency chain when spec.environments is empty", func() {
			By("Creating a DependentsSuccessfulCommitStatus with no PromotionStrategy dependsOn")
			dependentsSuccessfulCommitStatus = &promoterv1alpha1.DependentsSuccessfulCommitStatus{
				Name:      name,
				Namespace: "default",
				Spec: promoterv1alpha1.DependentsSuccessfulCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
					URL: promoterv1alpha1.URLConfig{
						Template: "https://example.com/ui?env={{ .Environment }}{{ if .DependsOnQuery }}&{{ .DependsOnQuery }}{{ end }}",
					},
				},
			}
			Expect(k8sClient.Create(ctx, dependentsSuccessfulCommitStatus)).To(Succeed())

			By("Waiting for the DependentsSuccessfulCommitStatus to become Ready")
			Eventually(func(g Gomega) {
				updated := &promoterv1alpha1.DependentsSuccessfulCommitStatus{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dependentsSuccessfulCommitStatus), updated)).To(Succeed())
				readyCondition := meta.FindStatusCondition(updated.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(readyCondition).ToNot(BeNil())
				g.Expect(readyCondition.Status).To(Equal(metav1.ConditionTrue))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Creating a proposed change so the inferred linear chain writes CommitStatuses")
			gitPath, err := os.MkdirTemp("", "*")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(gitPath) })
			makeChangeAndHydrateRepo(gitPath, gitRepo, "linear default test change", "")

			By("Checking CommitStatuses are created for all PromotionStrategy environments from the inferred linear chain")
			for _, branch := range []string{testBranchDevelopment, testBranchStaging, testBranchProduction} {
				Eventually(func(g Gomega) {
					cs := &promoterv1alpha1.CommitStatus{}
					csName := utils.CommitStatusResourceName(ctx, dependentsSuccessfulCommitStatus, branch)
					g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: csName}, cs)).To(Succeed())
					g.Expect(cs.Labels[promoterv1alpha1.CommitStatusLabel]).To(Equal(promoterv1alpha1.DependentsSuccessfulCommitStatusKey))
				}, constants.EventuallyTimeout).Should(Succeed())
			}

			By("Checking URL template DependsOn/DependsOnQuery use the inferred graph, not empty spec.environments")
			Eventually(func(g Gomega) {
				devCS := &promoterv1alpha1.CommitStatus{}
				devName := utils.CommitStatusResourceName(ctx, dependentsSuccessfulCommitStatus, testBranchDevelopment)
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: devName}, devCS)).To(Succeed())
				g.Expect(devCS.Spec.Url).To(Equal("https://example.com/ui?env=" + testBranchDevelopment))

				stgCS := &promoterv1alpha1.CommitStatus{}
				stgName := utils.CommitStatusResourceName(ctx, dependentsSuccessfulCommitStatus, testBranchStaging)
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: stgName}, stgCS)).To(Succeed())
				g.Expect(stgCS.Spec.Url).To(Equal(
					"https://example.com/ui?env=" + testBranchStaging + "&env=" + url.QueryEscape(testBranchDevelopment),
				))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Checking the root environment gate succeeds with no upstream dependencies")
			Eventually(func(g Gomega) {
				devCS := &promoterv1alpha1.CommitStatus{}
				devName := utils.CommitStatusResourceName(ctx, dependentsSuccessfulCommitStatus, testBranchDevelopment)
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: devName}, devCS)).To(Succeed())
				g.Expect(devCS.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying a CommitStatusPhaseChanged event was emitted for the root environment transition")
			Eventually(func(g Gomega) {
				var eventList v1.EventList
				g.Expect(k8sClient.List(ctx, &eventList, client.InNamespace("default"))).To(Succeed())
				expectEventEmitted(g, hasEventWithReasonAndMessage(eventList, dependentsSuccessfulCommitStatus.Name, constants.CommitStatusPhaseChangedReason, string(promoterv1alpha1.CommitPhaseSuccess)))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should set Ready=False when dependsOn references an unknown branch", func() {
			By("Updating the PromotionStrategy so staging depends on an unknown branch")
			Eventually(func(g Gomega) {
				ps := &promoterv1alpha1.PromotionStrategy{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(promotionStrategy), ps)).To(Succeed())
				ps.Spec.Environments = psEnvsWithLinearDependsOn(ps.Spec.Environments)
				ps.Spec.Environments[1].DependsOn = []string{"environment/ghost"}
				g.Expect(k8sClient.Update(ctx, ps)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Creating a DependentsSuccessfulCommitStatus for the PromotionStrategy")
			dependentsSuccessfulCommitStatus = &promoterv1alpha1.DependentsSuccessfulCommitStatus{
				Name:      name,
				Namespace: "default",
				Spec: promoterv1alpha1.DependentsSuccessfulCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
				},
			}
			Expect(k8sClient.Create(ctx, dependentsSuccessfulCommitStatus)).To(Succeed())

			By("Waiting for Ready=False from graph validation")
			Eventually(func(g Gomega) {
				updated := &promoterv1alpha1.DependentsSuccessfulCommitStatus{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dependentsSuccessfulCommitStatus), updated)).To(Succeed())
				readyCondition := meta.FindStatusCondition(updated.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(readyCondition).ToNot(BeNil())
				g.Expect(readyCondition.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(readyCondition.Message).To(ContainSubstring("environment/ghost"))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should set Ready=False when the dependency graph contains a cycle", func() {
			By("Updating the PromotionStrategy so staging and production form a cycle")
			Eventually(func(g Gomega) {
				ps := &promoterv1alpha1.PromotionStrategy{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(promotionStrategy), ps)).To(Succeed())
				ps.Spec.Environments = psEnvsWithLinearDependsOn(ps.Spec.Environments)
				ps.Spec.Environments[1].DependsOn = []string{testBranchProduction}
				ps.Spec.Environments[2].DependsOn = []string{testBranchStaging}
				g.Expect(k8sClient.Update(ctx, ps)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Creating a DependentsSuccessfulCommitStatus for the PromotionStrategy")
			dependentsSuccessfulCommitStatus = &promoterv1alpha1.DependentsSuccessfulCommitStatus{
				Name:      name,
				Namespace: "default",
				Spec: promoterv1alpha1.DependentsSuccessfulCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
				},
			}
			Expect(k8sClient.Create(ctx, dependentsSuccessfulCommitStatus)).To(Succeed())

			By("Waiting for Ready=False from graph validation")
			Eventually(func(g Gomega) {
				updated := &promoterv1alpha1.DependentsSuccessfulCommitStatus{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dependentsSuccessfulCommitStatus), updated)).To(Succeed())
				readyCondition := meta.FindStatusCondition(updated.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(readyCondition).ToNot(BeNil())
				g.Expect(readyCondition.Status).To(Equal(metav1.ConditionFalse))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should cleanup orphaned CommitStatus resources when environments are removed", func() {
			By("Wiring explicit dependsOn on the PromotionStrategy")
			Eventually(func(g Gomega) {
				ps := &promoterv1alpha1.PromotionStrategy{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(promotionStrategy), ps)).To(Succeed())
				ps.Spec.Environments = psEnvsWithLinearDependsOn(ps.Spec.Environments)
				g.Expect(k8sClient.Update(ctx, ps)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Creating a DependentsSuccessfulCommitStatus tracking all three environments")
			dependentsSuccessfulCommitStatus = &promoterv1alpha1.DependentsSuccessfulCommitStatus{
				Name:      name,
				Namespace: "default",
				Spec: promoterv1alpha1.DependentsSuccessfulCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
				},
			}
			Expect(k8sClient.Create(ctx, dependentsSuccessfulCommitStatus)).To(Succeed())

			By("Waiting for the DependentsSuccessfulCommitStatus to become Ready")
			Eventually(func(g Gomega) {
				updated := &promoterv1alpha1.DependentsSuccessfulCommitStatus{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dependentsSuccessfulCommitStatus), updated)).To(Succeed())
				readyCondition := meta.FindStatusCondition(updated.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(readyCondition).ToNot(BeNil())
				g.Expect(readyCondition.Status).To(Equal(metav1.ConditionTrue))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Creating a proposed change so the DAG writes CommitStatuses")
			gitPath, err := os.MkdirTemp("", "*")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(gitPath) })
			makeChangeAndHydrateRepo(gitPath, gitRepo, "cleanup test change", "")

			By("Waiting for all three CommitStatus resources to be created")
			var (
				oldCommitStatusDevName     string
				oldCommitStatusStagingName string
				oldCommitStatusProdName    string
			)
			Eventually(func(g Gomega) {
				oldCommitStatusDevName = utils.CommitStatusResourceName(ctx, dependentsSuccessfulCommitStatus, testBranchDevelopment)
				oldCommitStatusStagingName = utils.CommitStatusResourceName(ctx, dependentsSuccessfulCommitStatus, testBranchStaging)
				oldCommitStatusProdName = utils.CommitStatusResourceName(ctx, dependentsSuccessfulCommitStatus, testBranchProduction)

				for _, csName := range []string{oldCommitStatusDevName, oldCommitStatusStagingName, oldCommitStatusProdName} {
					cs := &promoterv1alpha1.CommitStatus{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: csName}, cs)).To(Succeed())
				}
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Shrinking PromotionStrategy to development + staging")
			Eventually(func(g Gomega) {
				ps := &promoterv1alpha1.PromotionStrategy{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(promotionStrategy), ps)).To(Succeed())
				ps.Spec.Environments = []promoterv1alpha1.Environment{
					{Branch: testBranchDevelopment},
					{Branch: testBranchStaging, DependsOn: []string{testBranchDevelopment}},
				}
				g.Expect(k8sClient.Update(ctx, ps)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying development and staging CommitStatuses still exist")
			Eventually(func(g Gomega) {
				for _, csName := range []string{oldCommitStatusDevName, oldCommitStatusStagingName} {
					cs := &promoterv1alpha1.CommitStatus{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: csName}, cs)).To(Succeed())
				}
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying the production CommitStatus is deleted as an orphan")
			Eventually(func(g Gomega) {
				cs := &promoterv1alpha1.CommitStatus{}
				err := k8sClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: oldCommitStatusProdName}, cs)
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "production CommitStatus should be deleted")
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("should cleanup legacy promoter-previous-environment CommitStatuses once configured", func() {
			legacyCommitStatusName := utils.KubeSafeUniqueName(
				promoterv1alpha1.PreviousEnvProposedCommitPrefixNameLabel +
					utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName(name, testBranchStaging)),
			)
			legacyCommitStatus := &promoterv1alpha1.CommitStatus{
				Name:      legacyCommitStatusName,
				Namespace: "default",
				Labels: map[string]string{
					promoterv1alpha1.CommitStatusLabel: promoterv1alpha1.LegacyPreviousEnvironmentCommitStatusKey,
				},
				Spec: promoterv1alpha1.CommitStatusSpec{
					RepositoryReference: promoterv1alpha1.ObjectReference{Name: gitRepo.Name},
					Name:                promoterv1alpha1.LegacyPreviousEnvironmentCommitStatusKey,
					Description:         "legacy previous-environment gate",
					Phase:               promoterv1alpha1.CommitPhasePending,
					Sha:                 "0123456789abcdef0123456789abcdef01234567",
				},
			}
			Expect(k8sClient.Create(ctx, legacyCommitStatus)).To(Succeed())

			By("Creating a DependentsSuccessfulCommitStatus for the PromotionStrategy")
			dependentsSuccessfulCommitStatus = &promoterv1alpha1.DependentsSuccessfulCommitStatus{
				Name:      name,
				Namespace: "default",
				Spec: promoterv1alpha1.DependentsSuccessfulCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
				},
			}
			Expect(k8sClient.Create(ctx, dependentsSuccessfulCommitStatus)).To(Succeed())

			By("Waiting for the DependentsSuccessfulCommitStatus to become Ready")
			Eventually(func(g Gomega) {
				updated := &promoterv1alpha1.DependentsSuccessfulCommitStatus{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dependentsSuccessfulCommitStatus), updated)).To(Succeed())
				readyCondition := meta.FindStatusCondition(updated.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(readyCondition).ToNot(BeNil())
				g.Expect(readyCondition.Status).To(Equal(metav1.ConditionTrue))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying the legacy CommitStatus is deleted")
			Eventually(func(g Gomega) {
				cs := &promoterv1alpha1.CommitStatus{}
				err := k8sClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: legacyCommitStatusName}, cs)
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "legacy previous-environment CommitStatus should be deleted")
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})
})
