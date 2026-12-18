/*
Copyright 2026.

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
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/utils"
)

var _ = Describe("ScheduledCommitStatus Controller", Ordered, func() {
	var (
		ctx               context.Context
		name              string
		scmSecret         *v1.Secret
		scmProvider       *promoterv1alpha1.ScmProvider
		gitRepo           *promoterv1alpha1.GitRepository
		promotionStrategy *promoterv1alpha1.PromotionStrategy
	)

	BeforeAll(func() {
		ctx = context.Background()

		By("Setting up test git repository and resources")
		name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "scheduled-test", "default")

		promotionStrategy.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
			{Key: "promotion-window"},
		}
		// PS hard-fails without an ordering gate; declare and create PECS like other gate tests.
		declareDependentsSuccessfulGate(promotionStrategy)

		setupInitialTestGitRepoOnServer(ctx, gitRepo)

		Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
		Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
		createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)
	})

	AfterAll(func() {
		By("Cleaning up test resources")
		if promotionStrategy != nil {
			_ = k8sClient.Delete(ctx, &promoterv1alpha1.DependentsSuccessfulCommitStatus{
				Name: promotionStrategy.Name, Namespace: promotionStrategy.Namespace,
			})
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

	Describe("Inside Allow Window", func() {
		var scs *promoterv1alpha1.ScheduledCommitStatus

		BeforeEach(func() {
			By("Creating a ScheduledCommitStatus with a wide-open window")
			scs = &promoterv1alpha1.ScheduledCommitStatus{
				Name:      name + "-allow",
				Namespace: "default",
				Spec: promoterv1alpha1.ScheduledCommitStatusSpec{
					Key: "promotion-window",
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{
						Name: name,
					},
					Environments: []promoterv1alpha1.ScheduledEnvironment{
						{
							Branch: testBranchDevelopment,
							Allow: []promoterv1alpha1.CronWindow{
								{
									Cron:     "* * * * *",
									Duration: metav1.Duration{Duration: 24 * time.Hour},
								},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, scs)).To(Succeed())
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, scs)
		})

		It("should report success when inside an allow window", func() {
			Eventually(func(g Gomega) {
				var current promoterv1alpha1.ScheduledCommitStatus
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      name + "-allow",
					Namespace: "default",
				}, &current)
				g.Expect(err).NotTo(HaveOccurred())

				g.Expect(current.Status.Environments).To(HaveLen(1))
				g.Expect(current.Status.Environments[0].Branch).To(Equal(testBranchDevelopment))
				g.Expect(current.Status.Environments[0].Phase).To(Equal(string(promoterv1alpha1.CommitPhaseSuccess)))
				g.Expect(current.Status.Environments[0].Sha).ToNot(BeEmpty())
				g.Expect(current.Status.Environments[0].Active).ToNot(BeNil())
				g.Expect(current.Status.Environments[0].Active.Allow).To(Equal("* * * * *"))

				commitStatusName := utils.CommitStatusResourceName(ctx, &current, testBranchDevelopment)
				var cs promoterv1alpha1.CommitStatus
				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      commitStatusName,
					Namespace: "default",
				}, &cs)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(cs.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Describe("publishTo: empty", func() {
		var scs *promoterv1alpha1.ScheduledCommitStatus

		BeforeEach(func() {
			By("Creating a ScheduledCommitStatus with an empty publishTo")
			scs = &promoterv1alpha1.ScheduledCommitStatus{
				Name:      name + "-skip-scm",
				Namespace: "default",
				Spec: promoterv1alpha1.ScheduledCommitStatusSpec{
					Key: "promotion-window",
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{
						Name: name,
					},
					PublishTo: &[]promoterv1alpha1.CommitStatusPublishTo{},
					Environments: []promoterv1alpha1.ScheduledEnvironment{
						{
							Branch: testBranchDevelopment,
							Allow: []promoterv1alpha1.CronWindow{
								{
									Cron:     "* * * * *",
									Duration: metav1.Duration{Duration: 24 * time.Hour},
								},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, scs)).To(Succeed())
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, scs)
		})

		It("should set publishTo on the child CommitStatus", func() {
			Eventually(func(g Gomega) {
				commitStatusName := utils.CommitStatusResourceName(ctx, scs, testBranchDevelopment)
				var cs promoterv1alpha1.CommitStatus
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      commitStatusName,
					Namespace: "default",
				}, &cs)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(cs.Spec.PublishTo).To(HaveValue(BeEmpty()))
				g.Expect(cs.Status.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Describe("Exclusion-Only Mode", func() {
		var scs *promoterv1alpha1.ScheduledCommitStatus

		BeforeEach(func() {
			By("Creating a ScheduledCommitStatus with only exclusions (none active)")
			scs = &promoterv1alpha1.ScheduledCommitStatus{
				Name:      name + "-excl-only",
				Namespace: "default",
				Spec: promoterv1alpha1.ScheduledCommitStatusSpec{
					Key: "promotion-window",
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{
						Name: name,
					},
					Environments: []promoterv1alpha1.ScheduledEnvironment{
						{
							Branch: testBranchDevelopment,
							Exclude: []promoterv1alpha1.CronWindow{
								{
									// Schedule exclusion far in the future (Feb 29 only fires on leap years)
									Cron:     "0 0 29 2 *",
									Duration: metav1.Duration{Duration: 1 * time.Hour},
								},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, scs)).To(Succeed())
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, scs)
		})

		It("should report success when no exclusion is active", func() {
			Eventually(func(g Gomega) {
				var current promoterv1alpha1.ScheduledCommitStatus
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      name + "-excl-only",
					Namespace: "default",
				}, &current)
				g.Expect(err).NotTo(HaveOccurred())

				g.Expect(current.Status.Environments).To(HaveLen(1))
				g.Expect(current.Status.Environments[0].Phase).To(Equal(string(promoterv1alpha1.CommitPhaseSuccess)))
				g.Expect(current.Status.Environments[0].Active).To(BeNil())

				commitStatusName := utils.CommitStatusResourceName(ctx, &current, testBranchDevelopment)
				var cs promoterv1alpha1.CommitStatus
				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      commitStatusName,
					Namespace: "default",
				}, &cs)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(cs.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Describe("Exclusion Overrides Allow Window", func() {
		var scs *promoterv1alpha1.ScheduledCommitStatus

		BeforeEach(func() {
			By("Creating a ScheduledCommitStatus with both window and active exclusion")
			scs = &promoterv1alpha1.ScheduledCommitStatus{
				Name:      name + "-excl-override",
				Namespace: "default",
				Spec: promoterv1alpha1.ScheduledCommitStatusSpec{
					Key: "promotion-window",
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{
						Name: name,
					},
					Environments: []promoterv1alpha1.ScheduledEnvironment{
						{
							Branch: testBranchDevelopment,
							Allow: []promoterv1alpha1.CronWindow{
								{
									Cron:     "* * * * *",
									Duration: metav1.Duration{Duration: 24 * time.Hour},
								},
							},
							Exclude: []promoterv1alpha1.CronWindow{
								{
									Cron:     "* * * * *",
									Duration: metav1.Duration{Duration: 24 * time.Hour},
								},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, scs)).To(Succeed())
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, scs)
		})

		It("should report pending when exclusion overrides allow window", func() {
			Eventually(func(g Gomega) {
				var current promoterv1alpha1.ScheduledCommitStatus
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      name + "-excl-override",
					Namespace: "default",
				}, &current)
				g.Expect(err).NotTo(HaveOccurred())

				g.Expect(current.Status.Environments).To(HaveLen(1))
				g.Expect(current.Status.Environments[0].Phase).To(Equal(string(promoterv1alpha1.CommitPhasePending)))
				g.Expect(current.Status.Environments[0].Active).ToNot(BeNil())
				g.Expect(current.Status.Environments[0].Active.Exclude).To(Equal("* * * * *"))

				commitStatusName := utils.CommitStatusResourceName(ctx, &current, testBranchDevelopment)
				var cs promoterv1alpha1.CommitStatus
				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      commitStatusName,
					Namespace: "default",
				}, &cs)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(cs.Spec.Phase).To(Equal(promoterv1alpha1.CommitPhasePending))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Describe("Environment Cleanup", func() {
		var scs *promoterv1alpha1.ScheduledCommitStatus

		BeforeEach(func() {
			By("Creating a ScheduledCommitStatus tracking all three environments")
			scs = &promoterv1alpha1.ScheduledCommitStatus{
				Name:      name + "-cleanup",
				Namespace: "default",
				Spec: promoterv1alpha1.ScheduledCommitStatusSpec{
					Key: "promotion-window",
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{
						Name: name,
					},
					Environments: []promoterv1alpha1.ScheduledEnvironment{
						{
							Branch: testBranchDevelopment,
							Allow: []promoterv1alpha1.CronWindow{
								{Cron: "* * * * *", Duration: metav1.Duration{Duration: 24 * time.Hour}},
							},
						},
						{
							Branch: testBranchStaging,
							Allow: []promoterv1alpha1.CronWindow{
								{Cron: "* * * * *", Duration: metav1.Duration{Duration: 24 * time.Hour}},
							},
						},
						{
							Branch: testBranchProduction,
							Allow: []promoterv1alpha1.CronWindow{
								{Cron: "* * * * *", Duration: metav1.Duration{Duration: 24 * time.Hour}},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, scs)).To(Succeed())
		})

		AfterEach(func() {
			_ = k8sClient.Delete(ctx, scs)
		})

		It("should cleanup orphaned CommitStatus resources when environments are removed", func() {
			var oldCommitStatusDevName string
			var oldCommitStatusStagingName string
			var oldCommitStatusProdName string

			By("Waiting for all three CommitStatus resources to be created")
			Eventually(func(g Gomega) {
				var current promoterv1alpha1.ScheduledCommitStatus
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      name + "-cleanup",
					Namespace: "default",
				}, &current)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(current.Status.Environments).To(HaveLen(3))

				oldCommitStatusDevName = utils.CommitStatusResourceName(ctx, &current, testBranchDevelopment)
				oldCommitStatusStagingName = utils.CommitStatusResourceName(ctx, &current, testBranchStaging)
				oldCommitStatusProdName = utils.CommitStatusResourceName(ctx, &current, testBranchProduction)

				for _, csName := range []string{oldCommitStatusDevName, oldCommitStatusStagingName, oldCommitStatusProdName} {
					cs := &promoterv1alpha1.CommitStatus{}
					err = k8sClient.Get(ctx, types.NamespacedName{Name: csName, Namespace: "default"}, cs)
					g.Expect(err).NotTo(HaveOccurred())
				}
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Updating to only track development")
			Eventually(func(g Gomega) {
				var current promoterv1alpha1.ScheduledCommitStatus
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      name + "-cleanup",
					Namespace: "default",
				}, &current)
				g.Expect(err).NotTo(HaveOccurred())

				current.Spec.Environments = []promoterv1alpha1.ScheduledEnvironment{
					{
						Branch: testBranchDevelopment,
						Allow: []promoterv1alpha1.CronWindow{
							{Cron: "* * * * *", Duration: metav1.Duration{Duration: 24 * time.Hour}},
						},
					},
				}
				err = k8sClient.Update(ctx, &current)
				g.Expect(err).NotTo(HaveOccurred())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying staging and production CommitStatus resources are deleted")
			Eventually(func(g Gomega) {
				cs := &promoterv1alpha1.CommitStatus{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: oldCommitStatusStagingName, Namespace: "default"}, cs)
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "Staging CommitStatus should be deleted")

				err = k8sClient.Get(ctx, types.NamespacedName{Name: oldCommitStatusProdName, Namespace: "default"}, cs)
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "Production CommitStatus should be deleted")
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Verifying development CommitStatus still exists")
			Eventually(func(g Gomega) {
				cs := &promoterv1alpha1.CommitStatus{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: oldCommitStatusDevName, Namespace: "default"}, cs)
				g.Expect(err).NotTo(HaveOccurred())
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Describe("commit status key", func() {
		const customKey = "deploy-window"

		var (
			keyCtx     context.Context
			keyName    string
			keySecret  *v1.Secret
			keyScmProv *promoterv1alpha1.ScmProvider
			keyGitRepo *promoterv1alpha1.GitRepository
			keyPS      *promoterv1alpha1.PromotionStrategy
			keyPwcs    *promoterv1alpha1.ScheduledCommitStatus
		)

		BeforeEach(func() {
			keyCtx = context.Background()
			keyName, keySecret, keyScmProv, keyGitRepo, _, _, keyPS = promotionStrategyResource(keyCtx, "scheduled-key-test", "default")
			keyPS.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
				{Key: customKey},
			}
			declareDependentsSuccessfulGate(keyPS)

			setupInitialTestGitRepoOnServer(keyCtx, keyGitRepo)

			Expect(k8sClient.Create(keyCtx, keySecret)).To(Succeed())
			Expect(k8sClient.Create(keyCtx, keyScmProv)).To(Succeed())
			Expect(k8sClient.Create(keyCtx, keyGitRepo)).To(Succeed())
			Expect(k8sClient.Create(keyCtx, keyPS)).To(Succeed())
			createDependentsSuccessfulCommitStatus(keyCtx, keyPS)

			keyPwcs = &promoterv1alpha1.ScheduledCommitStatus{
				Name:      keyName + "-custom-key",
				Namespace: "default",
				Spec: promoterv1alpha1.ScheduledCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{
						Name: keyName,
					},
					Key: customKey,
					Environments: []promoterv1alpha1.ScheduledEnvironment{
						{
							Branch: testBranchDevelopment,
							Allow: []promoterv1alpha1.CronWindow{
								{Cron: "* * * * *", Duration: metav1.Duration{Duration: 24 * time.Hour}},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(keyCtx, keyPwcs)).To(Succeed())
		})

		AfterEach(func() {
			_ = k8sClient.Delete(keyCtx, keyPwcs)
			_ = k8sClient.Delete(keyCtx, &promoterv1alpha1.DependentsSuccessfulCommitStatus{
				Name: keyPS.Name, Namespace: keyPS.Namespace,
			})
			_ = k8sClient.Delete(keyCtx, keyPS)
			_ = k8sClient.Delete(keyCtx, keyGitRepo)
			_ = k8sClient.Delete(keyCtx, keyScmProv)
			_ = k8sClient.Delete(keyCtx, keySecret)
		})

		It("should use custom spec.key on CommitStatus label and name", func() {
			Eventually(func(g Gomega) {
				var current promoterv1alpha1.ScheduledCommitStatus
				err := k8sClient.Get(keyCtx, types.NamespacedName{
					Name:      keyPwcs.Name,
					Namespace: "default",
				}, &current)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(current.Status.Environments).To(HaveLen(1))

				commitStatusName := utils.CommitStatusResourceName(keyCtx, &current, testBranchDevelopment)
				var cs promoterv1alpha1.CommitStatus
				err = k8sClient.Get(keyCtx, types.NamespacedName{
					Name:      commitStatusName,
					Namespace: "default",
				}, &cs)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(cs.Labels[promoterv1alpha1.CommitStatusLabel]).To(Equal(customKey))
				g.Expect(cs.Spec.Name).To(HavePrefix(customKey + "/"))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})
})

var _ = Describe("ScheduledCommitStatus Controller - Missing PromotionStrategy", Ordered, func() {
	var (
		ctx context.Context
		scs *promoterv1alpha1.ScheduledCommitStatus
	)

	BeforeEach(func() {
		ctx = context.Background()
		scs = &promoterv1alpha1.ScheduledCommitStatus{
			Name:      "scs-missing-ps",
			Namespace: "default",
			Spec: promoterv1alpha1.ScheduledCommitStatusSpec{
				Key: "promotion-window",
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{
					Name: "nonexistent-ps",
				},
				Environments: []promoterv1alpha1.ScheduledEnvironment{
					{
						Branch: testBranchDevelopment,
						Allow: []promoterv1alpha1.CronWindow{
							{Cron: "* * * * *", Duration: metav1.Duration{Duration: 24 * time.Hour}},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, scs)).To(Succeed())
	})

	AfterEach(func() {
		_ = k8sClient.Delete(ctx, scs)
	})

	It("should handle missing PromotionStrategy gracefully", func() {
		Eventually(func(g Gomega) {
			var current promoterv1alpha1.ScheduledCommitStatus
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name:      "scs-missing-ps",
				Namespace: "default",
			}, &current)
			g.Expect(err).NotTo(HaveOccurred())

			readyCondition := meta.FindStatusCondition(current.Status.Conditions, "Ready")
			g.Expect(readyCondition).ToNot(BeNil())
			g.Expect(readyCondition.Status).To(Equal(metav1.ConditionFalse))
		}, constants.EventuallyTimeout).Should(Succeed())
	})
})

var _ = Describe("ScheduledCommitStatus Controller - Branch Mismatch", Ordered, func() {
	var (
		ctx               context.Context
		name              string
		scmSecret         *v1.Secret
		scmProvider       *promoterv1alpha1.ScmProvider
		gitRepo           *promoterv1alpha1.GitRepository
		promotionStrategy *promoterv1alpha1.PromotionStrategy
		scs               *promoterv1alpha1.ScheduledCommitStatus
	)

	BeforeAll(func() {
		ctx = context.Background()
		name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "scheduled-branch-mismatch", "default")

		promotionStrategy.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{
			{Key: "promotion-window"},
		}
		declareDependentsSuccessfulGate(promotionStrategy)

		setupInitialTestGitRepoOnServer(ctx, gitRepo)

		Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
		Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
		createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)
	})

	AfterAll(func() {
		if scs != nil {
			_ = k8sClient.Delete(ctx, scs)
		}
		if promotionStrategy != nil {
			_ = k8sClient.Delete(ctx, &promoterv1alpha1.DependentsSuccessfulCommitStatus{
				Name: promotionStrategy.Name, Namespace: promotionStrategy.Namespace,
			})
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

	It("should set Ready=False when a branch does not exist in PromotionStrategy", func() {
		scs = &promoterv1alpha1.ScheduledCommitStatus{
			Name:      name + "-branch-mismatch",
			Namespace: "default",
			Spec: promoterv1alpha1.ScheduledCommitStatusSpec{
				Key: "promotion-window",
				PromotionStrategyRef: promoterv1alpha1.ObjectReference{
					Name: name,
				},
				Environments: []promoterv1alpha1.ScheduledEnvironment{
					{
						Branch: "environment/nonexistent",
						Allow: []promoterv1alpha1.CronWindow{
							{Cron: "* * * * *", Duration: metav1.Duration{Duration: 24 * time.Hour}},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, scs)).To(Succeed())

		Eventually(func(g Gomega) {
			var current promoterv1alpha1.ScheduledCommitStatus
			err := k8sClient.Get(ctx, types.NamespacedName{
				Name:      name + "-branch-mismatch",
				Namespace: "default",
			}, &current)
			g.Expect(err).NotTo(HaveOccurred())

			readyCondition := meta.FindStatusCondition(current.Status.Conditions, "Ready")
			g.Expect(readyCondition).ToNot(BeNil())
			g.Expect(readyCondition.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(readyCondition.Message).To(ContainSubstring("environment/nonexistent"))
		}, constants.EventuallyTimeout).Should(Succeed())
	})
})

var _ = Describe("ScheduledCommitStatus - YAML testdata", func() {
	It("should deserialize the example manifest", func() {
		data, err := os.ReadFile("testdata/ScheduledCommitStatus.yaml")
		Expect(err).NotTo(HaveOccurred())

		var scs promoterv1alpha1.ScheduledCommitStatus
		Expect(unmarshalYamlStrict(string(data), &scs)).To(Succeed())

		Expect(scs.Spec.Key).To(Equal("promotion-window"))
		Expect(scs.Spec.PromotionStrategyRef.Name).To(Equal("webservice-tier-1"))
		Expect(scs.Spec.Timezone).To(Equal("UTC"))
		Expect(scs.Spec.Exclude).To(HaveLen(1))
		Expect(scs.Spec.Environments).To(HaveLen(3))
		Expect(scs.Spec.Environments[0].Branch).To(Equal("environment/development"))
		Expect(scs.Spec.Environments[0].Allow).To(HaveLen(1))
		Expect(scs.Spec.Environments[0].Allow[0].Description).To(Equal("US East business hours"))
		Expect(scs.Spec.Environments[0].Allow[0].Timezone).To(Equal("America/New_York"))
	})
})
