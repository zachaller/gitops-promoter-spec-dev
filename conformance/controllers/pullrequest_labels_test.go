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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("PromotionStrategy pullRequest propagation", func() {
	var (
		ctx               context.Context
		scmSecret         *v1.Secret
		scmProvider       *promoterv1alpha1.ScmProvider
		gitRepo           *promoterv1alpha1.GitRepository
		promotionStrategy *promoterv1alpha1.PromotionStrategy
		resourceName      types.NamespacedName
	)

	BeforeEach(func() {
		ctx = context.Background()
	})

	AfterEach(func() {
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

	It("copies spec.pullRequest to each ChangeTransferPolicy", func() {
		var name string
		name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "labels-propagation-ps", "default")
		setupInitialTestGitRepoOnServer(ctx, gitRepo)

		resourceName = types.NamespacedName{Name: name, Namespace: "default"}
		Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
		declareDependentsSuccessfulGate(promotionStrategy)
		Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
		createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)

		Eventually(func(g Gomega) {
			var ctpList promoterv1alpha1.ChangeTransferPolicyList
			g.Expect(k8sClient.List(ctx, &ctpList, client.InNamespace("default"), client.MatchingLabels{
				promoterv1alpha1.PromotionStrategyLabel: name,
			})).To(Succeed())
			g.Expect(ctpList.Items).NotTo(BeEmpty())
		}, constants.EventuallyTimeout).Should(Succeed())

		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, resourceName, promotionStrategy)).To(Succeed())
			promotionStrategy.Spec.PullRequest = &promoterv1alpha1.PullRequestPolicySpec{
				Labels: &promoterv1alpha1.ScmLabelsSpec{
					Expression: "['lgtm']",
				},
			}
			g.Expect(k8sClient.Update(ctx, promotionStrategy)).To(Succeed())
		}, constants.EventuallyTimeout).Should(Succeed())

		Eventually(func(g Gomega) {
			var ctpList promoterv1alpha1.ChangeTransferPolicyList
			g.Expect(k8sClient.List(ctx, &ctpList, client.InNamespace("default"), client.MatchingLabels{
				promoterv1alpha1.PromotionStrategyLabel: name,
			})).To(Succeed())
			for _, ctp := range ctpList.Items {
				g.Expect(ctp.Spec.PullRequest).NotTo(BeNil())
				g.Expect(ctp.Spec.PullRequest.Labels).NotTo(BeNil())
				g.Expect(ctp.Spec.PullRequest.Labels.Expression).To(Equal("['lgtm']"))
			}
		}, constants.EventuallyTimeout).Should(Succeed())
	})
})
