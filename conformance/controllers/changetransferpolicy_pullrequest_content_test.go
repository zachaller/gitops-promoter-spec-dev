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

// Black-box scenarios for what a ChangeTransferPolicy writes into its PullRequest object
// (change-transfer-policy.md CTP-29, CTP-47 to CTP-51, CTP-T1 to CTP-T4).
//
// Each scenario builds a repository whose branches already hold the state it needs, before any promoter object
// exists. For every environment it pushes the active branch (one orphan commit with hydrator.metadata) and the
// proposed branch (the active commit itself when nothing is pending, or a child commit with newer hydrator
// metadata). Commit messages carry the scenario's unique stem, so hydrated SHAs never repeat across scenarios and the
// webhook receiver resolves each push to exactly one ChangeTransferPolicy (webhook-receiver.md WH-20). Auto-merge is
// off throughout. Scenarios that need custom pull request templates change the shared ControllerConfiguration and
// restore it when they end.
//
// Not ported from the original white-box tests:
//   - "uses a generic subject when the base is empty and no target branch trailer is set": CTP-49 always writes the
//     Pull-request-target-branch trailer (spec.activeBranch is required), and an empty base is always replaced by
//     "Promote to `<A>`"; the spec has no case without that trailer, so no outside client can reach it.
//
// The original tests of the frozen PullRequest (CTP-48) built the merged, merged-or-closed and Terminating states by
// hand and called the reconciler directly. Here the states come from the running program: a merge the PullRequest
// controller performs, an SCM pull request the open-PR lookup no longer finds (pull-request.md PR-25, which then
// deletes the object, PR-21, and keeps it Terminating, PR-13), and a deletion. A test finalizer (retainPullRequest)
// keeps the merged and the deleted object around. Each of these objects is therefore also Terminating, and once its
// status.state is merged, closed or merged-or-closed the API server rejects spec changes. What the scenarios check is
// that the evaluation that sees a newer proposed commit leaves the PullRequest's spec as it was and does not fail
// (a write attempt would either change the spec or be rejected, which fails the evaluation, CTP-19).

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/settings"
	promoterConditions "github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/conditions"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/utils"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/scmserver"
)

const (
	// ctpContentCodeRepoURL is the repository URL of the code references in hydrator metadata. The trailing slash
	// checks the default templates' trimSuffix.
	ctpContentCodeRepoURL = "https://github.com/example/app/"
	// ctpContentFrozenWindow is how long a frozen PullRequest is watched for a change after the evaluation that saw
	// the newer proposed commit.
	ctpContentFrozenWindow = 5 * time.Second
)

// Custom pull request templates, from the original tests. The commit message template ends with blank lines,
// which CTP-T1 strips, and has a body, so the trailer block follows a multi-paragraph base (CTP-49).
const (
	ctpContentTitleTemplate         = "Promote {{ trunc 7 .ChangeTransferPolicy.Status.Proposed.Dry.Sha }} to `{{ .ChangeTransferPolicy.Spec.ActiveBranch }}`"
	ctpContentDescriptionTemplate   = "Promote to {{ .ChangeTransferPolicy.Spec.ActiveBranch }}{{ if .PromotionStrategy }} Strategy: {{ .PromotionStrategy.Name }}{{ end }}"
	ctpContentCommitMessageTemplate = "{{ .ChangeTransferPolicy.Status.Proposed.Dry.Subject }} (dry: {{ trunc 7 .ChangeTransferPolicy.Status.Proposed.Dry.Sha }}){{ if .PromotionStrategy }} Strategy: {{ .PromotionStrategy.Name }}{{ end }}\n\nBody line.\n\n\n"
)

var _ = Describe("ChangeTransferPolicy pull request content", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	// The proposed change of the custom-template scenarios: subject and dry SHA as in the original tests.
	customProposed := ctpContentDry{sha: ctpContentSha("abc1234def"), subject: "feat: add new feature"}
	customEnv := ctpContentEnv{
		branch:   testBranchDevelopment,
		active:   ctpContentDry{sha: ctpContentSha("a"), subject: "currently deployed"},
		proposed: &customProposed,
	}
	useCustomTemplates := func(ctx context.Context) {
		ctpContentSetTemplate(ctx, func(t *promoterv1alpha1.PullRequestTemplate) {
			t.Title = ctpContentTitleTemplate
			t.Description = ctpContentDescriptionTemplate
			t.CommitMessage = ctpContentCommitMessageTemplate
		})
	}

	Context("When the ControllerConfiguration sets the pull request templates (CTP-T1, CTP-T2)", func() {
		It("renders title, description and commit message without a PromotionStrategy, and appends the trailers once the PullRequest exists (CTP-T1, CTP-T2, CTP-49, CTP-50)", func() {
			useCustomTemplates(ctx)
			f := newCtpContentFixture(ctx, "ctpc-tpl-nops", "", customEnv)
			prKey := f.prKey(testBranchDevelopment)
			first := ctpContentWatchFirstVersion(ctx, prKey)
			f.newCTP(testBranchDevelopment)

			wantTitle := "Promote abc1234 to `" + testBranchDevelopment + "`"
			wantDescription := "Promote to " + testBranchDevelopment
			wantBase := "feat: add new feature (dry: abc1234)\n\nBody line."

			By("Checking the PullRequest as first written: rendered fields, no PromotionStrategy part, no trailers (CTP-49)")
			var created promoterv1alpha1.PullRequest
			Eventually(first, constants.EventuallyTimeout).Should(Receive(&created))
			Expect(created.Spec.Title).To(Equal(wantTitle))
			Expect(created.Spec.Description).To(Equal(wantDescription))
			Expect(created.Spec.Commit.Message).To(Equal(wantBase))

			By("Checking that once the PullRequest exists the trailer block is the final paragraph after the base (CTP-49)")
			message := f.expectCommitMessage(testBranchDevelopment, wantBase)
			parsed := ctpContentParseTrailers(message)
			Expect(parsed).To(ContainSubstring(constants.TrailerPullRequestTargetBranch + ": " + testBranchDevelopment + "\n"))
			Expect(parsed).To(ContainSubstring(constants.TrailerShaDryProposed + ": " + customProposed.sha + "\n"))

			pr := f.getPR(prKey)
			Expect(pr.Spec.Title).To(Equal(wantTitle))
			Expect(pr.Spec.Description).To(Equal(wantDescription))
		})

		It("renders the PromotionStrategy into title, description and commit message when the policy has an owning PromotionStrategy (CTP-T1, CTP-T2)", func() {
			useCustomTemplates(ctx)
			f := newCtpContentFixture(ctx, "ctpc-tpl-ps", "", customEnv)
			ps := f.newPS()
			prKey := f.prKey(testBranchDevelopment)

			wantBase := "feat: add new feature (dry: abc1234) Strategy: " + ps.Name + "\n\nBody line."
			Eventually(func(g Gomega) {
				var pr promoterv1alpha1.PullRequest
				g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
				g.Expect(pr.Spec.Title).To(Equal("Promote abc1234 to `" + testBranchDevelopment + "`"))
				g.Expect(pr.Spec.Description).To(Equal("Promote to " + testBranchDevelopment + " Strategy: " + ps.Name))
				g.Expect(pr.Spec.Commit.Message).To(HavePrefix(wantBase + "\n\n"))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("leaves the commit message out on the first write and puts \"Promote to `<A>`\" above the trailers when the commit message template is empty (CTP-T1, CTP-49, CTP-50)", func() {
			ctpContentSetTemplate(ctx, func(t *promoterv1alpha1.PullRequestTemplate) {
				t.CommitMessage = ""
			})
			f := newCtpContentFixture(ctx, "ctpc-tpl-empty", "", customEnv)
			prKey := f.prKey(testBranchDevelopment)
			first := ctpContentWatchFirstVersion(ctx, prKey)
			f.newCTP(testBranchDevelopment)

			By("Checking the PullRequest as first written: an empty base and no trailers give no commit message")
			var created promoterv1alpha1.PullRequest
			Eventually(first, constants.EventuallyTimeout).Should(Receive(&created))
			Expect(created.Spec.Commit.Message).To(BeEmpty())

			By("Checking that the trailers then follow a minimal subject, so git still parses them")
			message := f.expectCommitMessage(testBranchDevelopment, "Promote to `"+testBranchDevelopment+"`")
			parsed := ctpContentParseTrailers(message)
			Expect(parsed).To(ContainSubstring(constants.TrailerPullRequestTargetBranch + ": " + testBranchDevelopment + "\n"))
			Expect(parsed).To(ContainSubstring(constants.TrailerPullRequestID + ": " + f.getPR(prKey).Status.ID + "\n"))
		})

		It("reports a commit message template that does not parse in the Ready condition and creates no PullRequest (CTP-T3, CTP-51)", func() {
			ctpContentSetTemplate(ctx, func(t *promoterv1alpha1.PullRequestTemplate) {
				t.CommitMessage = "{{ .Invalid"
			})
			f := newCtpContentFixture(ctx, "ctpc-tpl-invalid", "", customEnv)
			ctp := f.newCTP(testBranchDevelopment)

			Eventually(func(g Gomega) {
				got := f.getCTP(g, testBranchDevelopment)
				ready := meta.FindStatusCondition(got.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Reason).To(Equal(string(promoterConditions.ReconciliationError)))
				g.Expect(ready.Message).To(HavePrefix("Reconciliation failed: failed to set promotion state: " +
					"failed to template pull request commit message: failed to render pull request commit message template: " +
					"failed to parse template: "))
			}, constants.EventuallyTimeout).Should(Succeed())

			Consistently(func(g Gomega) {
				var prs promoterv1alpha1.PullRequestList
				g.Expect(k8sClient.List(ctx, &prs, client.InNamespace("default"), client.MatchingLabels{
					promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctp.Name),
				})).To(Succeed())
				g.Expect(prs.Items).To(BeEmpty())
				var pr promoterv1alpha1.PullRequest
				g.Expect(k8serrors.IsNotFound(k8sClient.Get(ctx, f.prKey(testBranchDevelopment), &pr))).To(BeTrue())
			}, 3*time.Second, 250*time.Millisecond).Should(Succeed())
		})
	})

	Context("When the shipped default templates are used (CTP-T4)", func() {
		It("renders every section for a PromotionStrategy environment with an active path and code references", func() {
			activeDry := ctpContentDry{
				sha: ctpContentSha("a"), subject: "fix: a | b",
				refs: []ctpContentRef{{sha: ctpContentSha("c"), repoURL: ctpContentCodeRepoURL, subject: "chore(deps): bump foo"}},
			}
			proposedDry := ctpContentDry{
				sha: ctpContentSha("b"), subject: "feat: c | d",
				refs: []ctpContentRef{{sha: ctpContentSha("d"), repoURL: ctpContentCodeRepoURL, subject: "chore(deps): bump bar"}},
			}
			f := newCtpContentFixture(ctx, "ctpc-default-full", "apps/demo",
				ctpContentEnv{branch: testBranchDevelopment, active: activeDry, proposed: &proposedDry},
				ctpContentEnv{branch: testBranchStaging, active: activeDry},
			)
			ps := f.newPS()
			prKey := f.prKey(testBranchDevelopment)
			codeRepo := strings.TrimSuffix(ctpContentCodeRepoURL, "/")
			a, b, c, d := activeDry.sha, proposedDry.sha, activeDry.refs[0].sha, proposedDry.refs[0].sha

			By("Checking the title and description against the shipped templates rendered with the policy and its PromotionStrategy")
			Eventually(func(g Gomega) {
				enqueueCTP("default", f.ctpKey(testBranchDevelopment).Name)
				ctp := f.getCTP(g, testBranchDevelopment)
				var livePS promoterv1alpha1.PromotionStrategy
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ps), &livePS)).To(Succeed())
				var pr promoterv1alpha1.PullRequest
				g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())
				g.Expect(pr.Status.ID).NotTo(BeEmpty())
				g.Expect(pr.Status.Url).NotTo(BeEmpty())
				dryRepo := strings.TrimSuffix(ctp.Status.Active.Dry.RepoURL, "/")
				g.Expect(dryRepo).NotTo(BeEmpty())

				g.Expect(pr.Spec.Title).To(Equal("Promote `apps/demo` (bbbbb) to `" + testBranchDevelopment + "`"))

				desc := pr.Spec.Description
				g.Expect(desc).To(ContainSubstring(fmt.Sprintf("This PR promotes changes to **`%s`** (PromotionStrategy `%s`).", testBranchDevelopment, ps.Name)))
				g.Expect(desc).To(ContainSubstring("### Deployment commit"))
				g.Expect(desc).To(ContainSubstring(fmt.Sprintf("| SHA | [%s](%s/commit/%s) | [%s](%s/commit/%s) |", a[:7], dryRepo, a, b[:7], dryRepo, b)))
				g.Expect(desc).To(ContainSubstring(`| Subject | fix: a \| b | feat: c \| d |`))
				g.Expect(desc).To(ContainSubstring("### Code reference"))
				g.Expect(desc).To(ContainSubstring(fmt.Sprintf("**Active:** [%s](%s/commit/%s) — chore(deps): bump foo", c[:7], codeRepo, c)))
				g.Expect(desc).To(ContainSubstring(fmt.Sprintf("**Proposed:** [%s](%s/commit/%s) — chore(deps): bump bar", d[:7], codeRepo, d)))
				g.Expect(desc).To(ContainSubstring(fmt.Sprintf("**Diff:** [%s...%s](%s/compare/%s...%s)", c[:7], d[:7], codeRepo, c, d)))
				g.Expect(desc).To(ContainSubstring("### Promotion pipeline"))
				g.Expect(desc).To(ContainSubstring(fmt.Sprintf("| `%s` **(this PR)** | %s | %s | [#%s](%s) |", testBranchDevelopment, a[:7], b[:7], pr.Status.ID, pr.Status.Url)))
				g.Expect(desc).To(ContainSubstring(fmt.Sprintf("| `%s` | %s | %s | — |", testBranchStaging, a[:7], a[:7])))

				tmpl := ctpContentLiveTemplate(g)
				g.Expect(pr.Spec.Title).To(Equal(ctpContentRender(g, tmpl.Title, ctp, &livePS)))
				g.Expect(desc).To(Equal(ctpContentRender(g, tmpl.Description, ctp, &livePS)))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Checking the commit message: plain text for this environment only, then the trailers")
			Eventually(func(g Gomega) {
				enqueueCTP("default", f.ctpKey(testBranchDevelopment).Name)
				ctp := f.getCTP(g, testBranchDevelopment)
				var livePS promoterv1alpha1.PromotionStrategy
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ps), &livePS)).To(Succeed())
				var pr promoterv1alpha1.PullRequest
				g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())

				base := strings.TrimRight(ctpContentRender(g, ctpContentLiveTemplate(g).CommitMessage, ctp, &livePS), "\n")
				g.Expect(pr.Spec.Commit.Message).To(HavePrefix(base + "\n\n"))
				g.Expect(pr.Spec.Commit.Message).To(ContainSubstring("\n" + constants.TrailerPullRequestID + ": " + pr.Status.ID + "\n"))

				g.Expect(strings.SplitN(base, "\n", 2)[0]).To(Equal("Promote apps/demo (bbbbb) to " + testBranchDevelopment))
				g.Expect(base).To(ContainSubstring(fmt.Sprintf("This commit promotes changes to %s (PromotionStrategy %s).", testBranchDevelopment, ps.Name)))
				g.Expect(base).To(ContainSubstring("Deployment commit\n  Active (deployed): " + a[:7] + "\n    fix: a | b\n  Proposed: " + b[:7] + "\n    feat: c | d"))
				g.Expect(base).To(ContainSubstring(fmt.Sprintf("Code reference\n  Active: %s/commit/%s\n    chore(deps): bump foo", codeRepo, c)))
				g.Expect(base).To(ContainSubstring(fmt.Sprintf("  Proposed: %s/commit/%s\n    chore(deps): bump bar", codeRepo, d)))
				g.Expect(base).To(ContainSubstring(fmt.Sprintf("  Diff: %s/compare/%s...%s", codeRepo, c, d)))
				for _, absent := range []string{"**", "](", "###", "Promotion pipeline", testBranchStaging, pr.Status.Url} {
					g.Expect(base).NotTo(ContainSubstring(absent))
				}
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("omits the PromotionStrategy, code reference and pipeline sections when there is no data for them", func() {
			proposedDry := ctpContentDry{sha: ctpContentSha("b"), subject: "proposed update"}
			f := newCtpContentFixture(ctx, "ctpc-default-min", "", ctpContentEnv{
				branch:   testBranchDevelopment,
				active:   ctpContentDry{sha: ctpContentSha("a"), subject: "currently deployed"},
				proposed: &proposedDry,
			})
			f.newCTP(testBranchDevelopment)
			prKey := f.prKey(testBranchDevelopment)

			var base string
			Eventually(func(g Gomega) {
				ctp := f.getCTP(g, testBranchDevelopment)
				var pr promoterv1alpha1.PullRequest
				g.Expect(k8sClient.Get(ctx, prKey, &pr)).To(Succeed())

				g.Expect(pr.Spec.Title).To(Equal("Promote (bbbbb) to `" + testBranchDevelopment + "`"))
				desc := pr.Spec.Description
				g.Expect(desc).To(ContainSubstring("This PR promotes changes to **`" + testBranchDevelopment + "`**."))
				g.Expect(desc).To(ContainSubstring("### Deployment commit"))
				g.Expect(desc).To(ContainSubstring("| Subject | currently deployed | proposed update |"))
				for _, absent := range []string{"PromotionStrategy", "### Code reference", "### Promotion pipeline"} {
					g.Expect(desc).NotTo(ContainSubstring(absent))
				}

				tmpl := ctpContentLiveTemplate(g)
				g.Expect(pr.Spec.Title).To(Equal(ctpContentRender(g, tmpl.Title, ctp, nil)))
				g.Expect(desc).To(Equal(ctpContentRender(g, tmpl.Description, ctp, nil)))
				base = strings.TrimRight(ctpContentRender(g, tmpl.CommitMessage, ctp, nil), "\n")
			}, constants.EventuallyTimeout).Should(Succeed())

			Expect(strings.SplitN(base, "\n", 2)[0]).To(Equal("Promote (bbbbb) to " + testBranchDevelopment))
			Expect(base).To(ContainSubstring("This commit promotes changes to " + testBranchDevelopment + "."))
			Expect(base).To(ContainSubstring("Deployment commit"))
			Expect(base).To(ContainSubstring("Active (deployed): aaaaaaa\n    currently deployed"))
			Expect(base).To(ContainSubstring("Proposed: bbbbbbb\n    proposed update"))
			for _, absent := range []string{"Code reference", "Promotion pipeline", "PromotionStrategy", "**", "|"} {
				Expect(base).NotTo(ContainSubstring(absent))
			}
			f.expectCommitMessage(testBranchDevelopment, base)
		})
	})

	Context("When choosing the PullRequest name (CTP-47)", func() {
		// Nothing is pending when the policy is created, so it writes no PullRequest until the scenario has
		// prepared the objects it needs and pushes the proposed change.
		pendingLater := ctpContentEnv{branch: testBranchDevelopment, active: ctpContentDry{sha: ctpContentSha("a"), subject: "deployed"}}
		newProposed := ctpContentDry{sha: ctpContentSha("b"), subject: "next"}

		It("uses the new name when no PullRequest exists", func() {
			f := newCtpContentFixture(ctx, "ctpc-name-new", "", pendingLater)
			ctp := f.newCTP(testBranchDevelopment)
			f.hydrate(testBranchDevelopment, newProposed)

			f.expectWrittenByPolicy(f.prKey(testBranchDevelopment), ctp)
			f.expectAbsent(f.legacyPRKey(testBranchDevelopment))
		})

		It("keeps using a PullRequest this policy controls under its legacy name", func() {
			f := newCtpContentFixture(ctx, "ctpc-name-legacy", "", pendingLater)
			ctp := f.newCTP(testBranchDevelopment)
			legacyKey := f.legacyPRKey(testBranchDevelopment)
			f.createPullRequest(legacyKey.Name, testBranchDevelopment, ctp, nil)
			f.hydrate(testBranchDevelopment, newProposed)

			f.expectWrittenByPolicy(legacyKey, ctp)
			f.expectAbsent(f.prKey(testBranchDevelopment))
		})

		It("does not adopt a legacy-named PullRequest that another policy controls", func() {
			f := newCtpContentFixture(ctx, "ctpc-name-other", "", pendingLater)
			ctp := f.newCTP(testBranchDevelopment)
			other := f.newUnrelatedCTP()
			legacyKey := f.legacyPRKey(testBranchDevelopment)
			legacy := f.createPullRequest(legacyKey.Name, testBranchDevelopment, other, nil)
			f.hydrate(testBranchDevelopment, newProposed)

			f.expectWrittenByPolicy(f.prKey(testBranchDevelopment), ctp)
			f.expectUntouched(legacyKey, legacy)
		})

		It("prefers the new name once a PullRequest exists under it", func() {
			f := newCtpContentFixture(ctx, "ctpc-name-both", "", pendingLater)
			ctp := f.newCTP(testBranchDevelopment)
			legacyKey := f.legacyPRKey(testBranchDevelopment)
			f.createPullRequest(f.prKey(testBranchDevelopment).Name, testBranchDevelopment, ctp, nil)
			legacy := f.createPullRequest(legacyKey.Name, testBranchDevelopment, ctp, nil)
			f.hydrate(testBranchDevelopment, newProposed)

			f.expectWrittenByPolicy(f.prKey(testBranchDevelopment), ctp)
			f.expectUntouched(legacyKey, legacy)
		})
	})

	Context("When the policy has more than one PullRequest (CTP-29)", func() {
		It("names every PullRequest up to three, then the first three and how many more, in an order of the implementation's choosing, and deletes none", func() {
			f := newCtpContentFixture(ctx, "ctpc-too-many", "", ctpContentEnv{
				branch: testBranchDevelopment, active: ctpContentDry{sha: ctpContentSha("a"), subject: "deployed"},
			})
			ctpKey := f.ctpKey(testBranchDevelopment)
			labels := f.prLabels(ctpKey.Name, testBranchDevelopment)
			// Created before the policy, so its first evaluation already finds them.
			var created []*promoterv1alpha1.PullRequest
			for _, suffix := range []string{"c", "a", "b"} {
				created = append(created, f.createPullRequest(f.stem+"-dup-"+suffix, testBranchDevelopment, nil, labels))
			}
			f.newCTP(testBranchDevelopment)

			expectTooMany := func(n int) {
				GinkgoHelper()
				Eventually(func(g Gomega) {
					enqueueCTP(ctpKey.Namespace, ctpKey.Name)
					var prs promoterv1alpha1.PullRequestList
					g.Expect(k8sClient.List(ctx, &prs, client.InNamespace("default"), client.MatchingLabels(labels))).To(Succeed())
					g.Expect(prs.Items).To(HaveLen(n))
					names := make([]string, 0, n)
					for i := range prs.Items {
						names = append(names, prs.Items[i].Name)
					}
					ready := meta.FindStatusCondition(f.getCTP(g, testBranchDevelopment).Status.Conditions, string(promoterConditions.Ready))
					g.Expect(ready).NotTo(BeNil())
					g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
					g.Expect(ready.Reason).To(Equal(string(promoterConditions.ReconciliationError)))
					g.Expect(ready.Message).To(HavePrefix("Reconciliation failed: "))
					// CTP-29 leaves the order of the names to the implementation: check which names and how many.
					const prefix = "found more than one open PullRequest: "
					i := strings.Index(ready.Message, prefix)
					g.Expect(i).To(BeNumerically(">=", 0), ready.Message)
					listed := ready.Message[i+len(prefix):]
					if n > 3 {
						more := fmt.Sprintf(" and %d more", n-3)
						g.Expect(listed).To(HaveSuffix(more))
						listed = strings.TrimSuffix(listed, more)
					}
					got := strings.Split(listed, ", ")
					g.Expect(got).To(HaveLen(min(n, 3)))
					g.Expect(names).To(ContainElements(got))
					seen := map[string]bool{}
					for _, name := range got {
						g.Expect(seen[name]).To(BeFalse(), "%q is listed twice", name)
						seen[name] = true
					}
				}, constants.EventuallyTimeout).Should(Succeed())
			}

			By("Listing all three names")
			expectTooMany(3)

			By("Listing the first three names and the count of the other two")
			for _, suffix := range []string{"e", "d"} {
				created = append(created, f.createPullRequest(f.stem+"-dup-"+suffix, testBranchDevelopment, nil, labels))
			}
			expectTooMany(5)

			By("Checking that no PullRequest was deleted or merged to resolve it")
			for _, pr := range created {
				var live promoterv1alpha1.PullRequest
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pr), &live)).To(Succeed())
				Expect(live.DeletionTimestamp).To(BeNil())
				Expect(live.Spec.State).To(Equal(promoterv1alpha1.PullRequestOpen))
			}
		})
	})

	Context("When a newer proposed commit arrives while the PullRequest is frozen (CTP-48)", func() {
		firstProposed := ctpContentDry{sha: ctpContentSha("b"), subject: "first change"}
		newerProposed := ctpContentDry{sha: ctpContentSha("e"), subject: "newer change"}
		frozenEnv := ctpContentEnv{
			branch:   testBranchDevelopment,
			active:   ctpContentDry{sha: ctpContentSha("a"), subject: "deployed"},
			proposed: &firstProposed,
		}

		It("does not overwrite the spec of a merged PullRequest", func() {
			f := newCtpContentFixture(ctx, "ctpc-frozen-merged", "", frozenEnv)
			f.newCTP(testBranchDevelopment)
			prKey := f.prKey(testBranchDevelopment)
			f.waitForSettledPR(testBranchDevelopment)
			retainPullRequest(ctx, prKey)

			By("Merging the PullRequest")
			updatePullRequestSpec(ctx, prKey, func(pr *promoterv1alpha1.PullRequest) {
				pr.Spec.State = promoterv1alpha1.PullRequestMerged
			})
			var frozen promoterv1alpha1.PullRequest
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, prKey, &frozen)).To(Succeed())
				g.Expect(frozen.Status.State).To(Equal(promoterv1alpha1.PullRequestMerged))
			}, constants.EventuallyTimeout).Should(Succeed())

			f.hydrate(testBranchDevelopment, newerProposed)
			f.expectFrozen(testBranchDevelopment, frozen.Spec, newerProposed.sha)
		})

		It("does not overwrite the spec of a Terminating PullRequest", func() {
			f := newCtpContentFixture(ctx, "ctpc-frozen-deleted", "", frozenEnv)
			f.newCTP(testBranchDevelopment)
			prKey := f.prKey(testBranchDevelopment)
			f.waitForSettledPR(testBranchDevelopment)
			retainPullRequest(ctx, prKey)

			By("Deleting the PullRequest")
			var frozen promoterv1alpha1.PullRequest
			Expect(k8sClient.Get(ctx, prKey, &frozen)).To(Succeed())
			Expect(k8sClient.Delete(ctx, &frozen)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, prKey, &frozen)).To(Succeed())
				g.Expect(frozen.DeletionTimestamp).NotTo(BeNil())
			}, constants.EventuallyTimeout).Should(Succeed())

			f.hydrate(testBranchDevelopment, newerProposed)
			f.expectFrozen(testBranchDevelopment, frozen.Spec, newerProposed.sha)
		})

		It("does not overwrite the spec of a merged-or-closed PullRequest", func() {
			f := newCtpContentFixture(ctx, "ctpc-frozen-moc", "", frozenEnv)
			f.newCTP(testBranchDevelopment)
			prKey := f.prKey(testBranchDevelopment)
			pr := f.waitForSettledPR(testBranchDevelopment)
			// The object stays Terminating with the PullRequest controller's finalizer (pull-request.md PR-13).
			releasePullRequestFinalizerOnCleanup(prKey)

			By("Hiding the SCM pull request from the open-PR lookup, so the PullRequest controller records merged-or-closed (PR-25)")
			scmPullRequestAction(ctx, f.gitRepo, &pr, scmserver.PullRequestAction{Action: "hide"})
			triggerPRReconcile(ctx, prKey, &pr)
			var frozen promoterv1alpha1.PullRequest
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, prKey, &frozen)).To(Succeed())
				g.Expect(frozen.Status.State).To(Equal(promoterv1alpha1.PullRequestMergedOrClosed))
			}, constants.EventuallyTimeout).Should(Succeed())

			f.hydrate(testBranchDevelopment, newerProposed)
			f.expectFrozen(testBranchDevelopment, frozen.Spec, newerProposed.sha)
		})
	})
})

// ctpContentRef is a code reference in hydrator metadata (git.md GIT-21).
type ctpContentRef struct {
	sha, repoURL, subject string
}

// ctpContentDry is the dry commit a hydrated commit's hydrator.metadata names.
type ctpContentDry struct {
	sha, subject string
	refs         []ctpContentRef
}

// ctpContentEnv is the branch state of one environment: the active commit's metadata and, when a change is pending,
// the proposed commit's (nil: the proposed branch points at the active commit).
type ctpContentEnv struct {
	branch   string
	active   ctpContentDry
	proposed *ctpContentDry
}

// ctpContentFixture is one scenario's repository and SCM objects, with the policies created on it.
type ctpContentFixture struct {
	ctx        context.Context
	stem       string
	activePath string
	gitPath    string
	gitRepo    *promoterv1alpha1.GitRepository
	ps         *promoterv1alpha1.PromotionStrategy
	envs       []ctpContentEnv
	commits    int
}

// ctpContentSha pads prefix with zeros, or repeats a one-character prefix, to a 40-character SHA.
func ctpContentSha(prefix string) string {
	if len(prefix) == 1 {
		return strings.Repeat(prefix, 40)
	}
	return prefix + strings.Repeat("0", 40-len(prefix))
}

// newCtpContentFixture pushes the branches for envs to a new repository and creates its Secret, ScmProvider and
// GitRepository. With an active path, proposed branches are "<branch>-next/<activePath>" and the metadata lives under
// the active path (promotion-strategy.md PS-20, git.md GIT-20). Everything is deleted when the scenario ends.
func newCtpContentFixture(ctx context.Context, name, activePath string, envs ...ctpContentEnv) *ctpContentFixture {
	GinkgoHelper()
	stem := name + "-" + utils.KubeSafeUniqueName(randomString(6))
	repo := scmTarget.newRepo(ctx, stem)
	gitRepo := &promoterv1alpha1.GitRepository{
		ObjectMeta: metav1.ObjectMeta{Name: stem, Namespace: "default"},
		Spec: scmTarget.gitRepositorySpec(repo, promoterv1alpha1.ScmProviderObjectReference{
			Kind: promoterv1alpha1.ScmProviderKind,
			Name: stem,
		}),
	}
	gitPath, err := os.MkdirTemp("", "*")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = os.RemoveAll(gitPath) })
	f := &ctpContentFixture{ctx: ctx, stem: stem, activePath: activePath, gitPath: gitPath, gitRepo: gitRepo, envs: envs}

	f.git("clone", testGitRepoCloneURL(gitRepo), ".")
	f.git("config", "user.name", "testuser")
	f.git("config", "user.email", "testemail@test.com")
	refspecs := make([]string, 0, 2*len(envs))
	for _, env := range envs {
		f.git("checkout", "--orphan", "wip-"+env.branch)
		f.git("rm", "-rf", "--quiet", "--ignore-unmatch", ".")
		f.writeMetadata(env.active)
		f.git("commit", "-m", fmt.Sprintf("active %s %s", env.branch, stem))
		activeTip := f.revParse("HEAD")
		if env.proposed != nil {
			f.writeMetadata(*env.proposed)
			f.git("commit", "-m", fmt.Sprintf("proposed %s %s", env.branch, stem))
		}
		f.git("branch", "-f", env.branch, activeTip)
		f.git("branch", "-f", f.proposedBranch(env.branch), "HEAD")
		refspecs = append(refspecs, "refs/heads/"+env.branch, "refs/heads/"+f.proposedBranch(env.branch))
	}
	f.git(append([]string{"push", "origin"}, refspecs...)...)

	scmSecret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: stem, Namespace: "default"},
		Data:       scmTarget.secretData(repo),
	}
	scmProvider := &promoterv1alpha1.ScmProvider{
		ObjectMeta: metav1.ObjectMeta{Name: stem, Namespace: "default"},
		Spec:       scmTarget.scmProviderSpec(repo, stem),
	}
	Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
	Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
	Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
	DeferCleanup(func() {
		_ = k8sClient.Delete(ctx, gitRepo)
		_ = k8sClient.Delete(ctx, scmProvider)
		_ = k8sClient.Delete(ctx, scmSecret)
	})
	return f
}

func (f *ctpContentFixture) git(args ...string) string {
	GinkgoHelper()
	out, err := runGitCmd(f.ctx, f.gitPath, args...)
	Expect(err).NotTo(HaveOccurred())
	return out
}

func (f *ctpContentFixture) revParse(rev string) string {
	GinkgoHelper()
	return strings.TrimSpace(f.git("rev-parse", rev))
}

func (f *ctpContentFixture) proposedBranch(branch string) string {
	if f.activePath == "" {
		return branch + "-next"
	}
	return branch + "-next/" + f.activePath
}

// writeMetadata writes and stages hydrator.metadata (at the active path, if any) for dry (git.md GIT-21).
func (f *ctpContentFixture) writeMetadata(dry ctpContentDry) {
	GinkgoHelper()
	date := time.Now().UTC().Format(time.RFC3339)
	refs := make([]map[string]any, 0, len(dry.refs))
	for _, ref := range dry.refs {
		refs = append(refs, map[string]any{"commit": map[string]any{
			"sha": ref.sha, "repoURL": ref.repoURL, "subject": ref.subject,
			"author": "upstream <upstream@example.com>", "date": date,
		}})
	}
	content, err := json.MarshalIndent(map[string]any{
		"drySha": dry.sha, "author": "testuser <testmail@test.com>", "date": date,
		"subject": dry.subject, "body": "", "references": refs,
	}, "", "  ")
	Expect(err).NotTo(HaveOccurred())
	rel := path.Join(f.activePath, "hydrator.metadata")
	Expect(os.MkdirAll(path.Dir(path.Join(f.gitPath, rel)), 0o750)).To(Succeed())
	Expect(os.WriteFile(path.Join(f.gitPath, rel), content, 0o600)).To(Succeed())
	f.git("add", rel)
}

// hydrate pushes a child of the proposed tip of branch with metadata for dry, as a hydrator would. The SCM server
// sends the push webhook, which triggers the policy's evaluation (webhook-receiver.md WH-21).
func (f *ctpContentFixture) hydrate(branch string, dry ctpContentDry) {
	GinkgoHelper()
	f.commits++
	proposed := f.proposedBranch(branch)
	f.git("checkout", "--detach", proposed)
	f.writeMetadata(dry)
	f.git("commit", "-m", fmt.Sprintf("hydrate %s %s %d", branch, f.stem, f.commits))
	f.git("branch", "-f", proposed, "HEAD")
	f.git("push", "origin", "refs/heads/"+proposed)
}

// ctpKey names the hand-made policy for branch (its PromotionStrategy's CTP name when there is one).
func (f *ctpContentFixture) ctpKey(branch string) types.NamespacedName {
	if f.ps != nil {
		return types.NamespacedName{Namespace: "default", Name: utils.ChangeTransferPolicyNameForEnvironment(f.ps.Name, branch)}
	}
	return types.NamespacedName{Namespace: "default", Name: utils.KubeSafeUniqueName(f.stem + "-" + branch)}
}

// prKey is the new PullRequest name of CTP-47 for branch.
func (f *ctpContentFixture) prKey(branch string) types.NamespacedName {
	return types.NamespacedName{Namespace: "default", Name: scmTarget.prName(f.gitRepo, f.proposedBranch(branch), branch)}
}

// legacyPRKey is the legacy PullRequest name of CTP-47 for branch, which differs from the new one.
func (f *ctpContentFixture) legacyPRKey(branch string) types.NamespacedName {
	GinkgoHelper()
	name, err := utils.LegacyPullRequestName(f.gitRepo, f.proposedBranch(branch), branch)
	Expect(err).NotTo(HaveOccurred())
	Expect(name).NotTo(Equal(f.prKey(branch).Name))
	return types.NamespacedName{Namespace: "default", Name: name}
}

// prLabels are the PR labels (CTP Terms) of a hand-made policy, which has no PromotionStrategy label.
func (f *ctpContentFixture) prLabels(ctpName, branch string) map[string]string {
	return map[string]string{
		promoterv1alpha1.PromotionStrategyLabel:    "",
		promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctpName),
		promoterv1alpha1.EnvironmentLabel:          utils.KubeSafeLabel(branch),
	}
}

// newCTP creates a ChangeTransferPolicy by hand (no owning PromotionStrategy) for branch, with auto-merge off.
func (f *ctpContentFixture) newCTP(branch string) *promoterv1alpha1.ChangeTransferPolicy {
	GinkgoHelper()
	key := f.ctpKey(branch)
	ctp := &promoterv1alpha1.ChangeTransferPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
		Spec: promoterv1alpha1.ChangeTransferPolicySpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: f.gitRepo.Name},
			ProposedBranch:      f.proposedBranch(branch),
			ActiveBranch:        branch,
			ActivePath:          f.activePath,
			AutoMerge:           ptr.To(false),
		},
	}
	Expect(k8sClient.Create(f.ctx, ctp)).To(Succeed())
	DeferCleanup(f.deletePolicy, ctp.Name)
	return ctp
}

// newUnrelatedCTP creates a ChangeTransferPolicy that only serves as another policy owning an object; its
// GitRepository does not exist, so its evaluations stop at CTP-12 and touch no PullRequest.
func (f *ctpContentFixture) newUnrelatedCTP() *promoterv1alpha1.ChangeTransferPolicy {
	GinkgoHelper()
	ctp := &promoterv1alpha1.ChangeTransferPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: f.stem + "-other", Namespace: "default"},
		Spec: promoterv1alpha1.ChangeTransferPolicySpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: f.stem + "-missing"},
			ProposedBranch:      "environment/other-next",
			ActiveBranch:        "environment/other",
			AutoMerge:           ptr.To(false),
		},
	}
	Expect(k8sClient.Create(f.ctx, ctp)).To(Succeed())
	DeferCleanup(f.deletePolicy, ctp.Name)
	return ctp
}

// newPS creates a PromotionStrategy (and its ordering gate) with one environment per fixture environment, auto-merge
// off and the fixture's active path. Its ChangeTransferPolicies are owned by it (PS-20).
func (f *ctpContentFixture) newPS() *promoterv1alpha1.PromotionStrategy {
	GinkgoHelper()
	psName := f.stem + "-ps"
	dscs := &promoterv1alpha1.DependentsSuccessfulCommitStatus{
		ObjectMeta: metav1.ObjectMeta{Name: psName, Namespace: "default"},
		Spec: promoterv1alpha1.DependentsSuccessfulCommitStatusSpec{
			PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: psName},
			Key:                  promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
		},
	}
	Expect(k8sClient.Create(f.ctx, dscs)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(f.ctx, dscs) })

	ps := &promoterv1alpha1.PromotionStrategy{
		ObjectMeta: metav1.ObjectMeta{Name: psName, Namespace: "default"},
		Spec: promoterv1alpha1.PromotionStrategySpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: f.gitRepo.Name},
			ActivePath:          f.activePath,
		},
	}
	declareDependentsSuccessfulGate(ps)
	for _, env := range f.envs {
		ps.Spec.Environments = append(ps.Spec.Environments, promoterv1alpha1.Environment{Branch: env.branch, AutoMerge: ptr.To(false)})
	}
	Expect(k8sClient.Create(f.ctx, ps)).To(Succeed())
	f.ps = ps
	DeferCleanup(func() {
		_ = k8sClient.Delete(f.ctx, ps)
		// No garbage collector runs in the test environment, so delete the policies the PromotionStrategy created.
		for _, env := range f.envs {
			f.deletePolicy(f.ctpKey(env.branch).Name)
		}
	})
	return ps
}

// deletePolicy deletes a ChangeTransferPolicy and, best-effort, the PullRequests labelled for it. Its own deletion
// handling (CTP-2) removes its finalizer from them.
func (f *ctpContentFixture) deletePolicy(name string) {
	_ = k8sClient.Delete(f.ctx, &promoterv1alpha1.ChangeTransferPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}})
	var prs promoterv1alpha1.PullRequestList
	if err := k8sClient.List(f.ctx, &prs, client.InNamespace("default"), client.MatchingLabels{
		promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(name),
	}); err != nil {
		return
	}
	for i := range prs.Items {
		_ = k8sClient.Delete(f.ctx, &prs.Items[i])
	}
}

// createPullRequest creates a PullRequest for branch as someone other than the policy would: controlled by owner
// (none when nil), with the given labels, and with a GitRepository that does not exist, so the PullRequest controller
// opens nothing on the SCM for it until a policy rewrites it (CTP-50).
func (f *ctpContentFixture) createPullRequest(name, branch string, owner *promoterv1alpha1.ChangeTransferPolicy, labels map[string]string) *promoterv1alpha1.PullRequest {
	GinkgoHelper()
	pr := &promoterv1alpha1.PullRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: labels},
		Spec: promoterv1alpha1.PullRequestSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: f.stem + "-missing"},
			Title:               "created by the test",
			SourceBranch:        f.proposedBranch(branch),
			TargetBranch:        branch,
			MergeSha:            ctpContentSha("f"),
			State:               promoterv1alpha1.PullRequestOpen,
		},
	}
	if owner != nil {
		pr.OwnerReferences = []metav1.OwnerReference{{
			APIVersion:         promoterv1alpha1.GroupVersion.String(),
			Kind:               "ChangeTransferPolicy",
			Name:               owner.Name,
			UID:                owner.UID,
			Controller:         ptr.To(true),
			BlockOwnerDeletion: ptr.To(true),
		}}
	}
	Expect(k8sClient.Create(f.ctx, pr)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(f.ctx, pr) })
	return pr.DeepCopy()
}

func (f *ctpContentFixture) getCTP(g Gomega, branch string) *promoterv1alpha1.ChangeTransferPolicy {
	var ctp promoterv1alpha1.ChangeTransferPolicy
	g.Expect(k8sClient.Get(f.ctx, f.ctpKey(branch), &ctp)).To(Succeed())
	return &ctp
}

func (f *ctpContentFixture) getPR(key types.NamespacedName) promoterv1alpha1.PullRequest {
	GinkgoHelper()
	var pr promoterv1alpha1.PullRequest
	Expect(k8sClient.Get(f.ctx, key, &pr)).To(Succeed())
	return pr
}

// expectCommitMessage waits until the PullRequest of branch has the commit message base + "\n\n" + the trailer block
// of CTP-49, computed from the PullRequest's and the policy's current status, and returns it. The policy is asked to
// evaluate on every attempt, so the message catches up with status that triggers no evaluation by itself. Only for
// policies without commit status gates.
func (f *ctpContentFixture) expectCommitMessage(branch, base string) string {
	GinkgoHelper()
	var message string
	key := f.ctpKey(branch)
	Eventually(func(g Gomega) {
		enqueueCTP(key.Namespace, key.Name)
		ctp := f.getCTP(g, branch)
		var pr promoterv1alpha1.PullRequest
		g.Expect(k8sClient.Get(f.ctx, f.prKey(branch), &pr)).To(Succeed())
		g.Expect(pr.Status.ID).NotTo(BeEmpty())
		message = pr.Spec.Commit.Message
		g.Expect(message).To(Equal(base + "\n\n" + ctpContentTrailerBlock(g, ctp, &pr)))
	}, constants.EventuallyTimeout).Should(Succeed())
	return message
}

// waitForSettledPR waits until the PullRequest of branch is open on the SCM and the policy has written it again with
// the trailers (CTP-49), so later evaluations write it unchanged until something new happens.
func (f *ctpContentFixture) waitForSettledPR(branch string) promoterv1alpha1.PullRequest {
	GinkgoHelper()
	var pr promoterv1alpha1.PullRequest
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(f.ctx, f.prKey(branch), &pr)).To(Succeed())
		g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
		g.Expect(pr.Status.ID).NotTo(BeEmpty())
		g.Expect(pr.Spec.Commit.Message).To(ContainSubstring("\n" + constants.TrailerPullRequestID + ": " + pr.Status.ID + "\n"))
	}, constants.EventuallyTimeout).Should(Succeed())
	return pr
}

// expectWrittenByPolicy waits until the PullRequest at key carries what CTP-50 writes for the policy's pending
// change, and checks that this did not fail the policy's evaluation.
func (f *ctpContentFixture) expectWrittenByPolicy(key types.NamespacedName, ctp *promoterv1alpha1.ChangeTransferPolicy) {
	GinkgoHelper()
	branch := ctp.Spec.ActiveBranch
	Eventually(func(g Gomega) {
		live := f.getCTP(g, branch)
		g.Expect(live.Status.Proposed.Hydrated.Sha).NotTo(Equal(live.Status.Active.Hydrated.Sha))
		var pr promoterv1alpha1.PullRequest
		g.Expect(k8sClient.Get(f.ctx, key, &pr)).To(Succeed())
		g.Expect(pr.Spec.MergeSha).To(Equal(live.Status.Proposed.Hydrated.Sha))
		g.Expect(pr.Spec.RepositoryReference.Name).To(Equal(f.gitRepo.Name))
		g.Expect(pr.Labels).To(Equal(f.prLabels(ctp.Name, branch)))
		g.Expect(pr.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
		controller := metav1.GetControllerOf(&pr)
		g.Expect(controller).NotTo(BeNil())
		g.Expect(controller.UID).To(Equal(ctp.UID))
		ready := meta.FindStatusCondition(live.Status.Conditions, string(promoterConditions.Ready))
		g.Expect(ready).NotTo(BeNil())
		g.Expect(ready.Reason).NotTo(Equal(string(promoterConditions.ReconciliationError)), ready.Message)
	}, constants.EventuallyTimeout).Should(Succeed())
}

// expectAbsent checks that no PullRequest exists at key for a few seconds.
func (f *ctpContentFixture) expectAbsent(key types.NamespacedName) {
	GinkgoHelper()
	Consistently(func(g Gomega) {
		var pr promoterv1alpha1.PullRequest
		g.Expect(k8serrors.IsNotFound(k8sClient.Get(f.ctx, key, &pr))).To(BeTrue(), "PullRequest %s exists", key.Name)
	}, 3*time.Second, 250*time.Millisecond).Should(Succeed())
}

// expectUntouched checks for a few seconds that the PullRequest at key still has the spec, labels and owner it was
// created with, and that no policy put its finalizer on it.
func (f *ctpContentFixture) expectUntouched(key types.NamespacedName, created *promoterv1alpha1.PullRequest) {
	GinkgoHelper()
	Consistently(func(g Gomega) {
		var pr promoterv1alpha1.PullRequest
		g.Expect(k8sClient.Get(f.ctx, key, &pr)).To(Succeed())
		g.Expect(pr.Spec).To(Equal(created.Spec))
		g.Expect(pr.Labels).To(Equal(created.Labels))
		g.Expect(pr.OwnerReferences).To(Equal(created.OwnerReferences))
		g.Expect(pr.Finalizers).NotTo(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
	}, 3*time.Second, 250*time.Millisecond).Should(Succeed())
}

// expectFrozen waits for the policy to report the newer proposed dry SHA, which it writes in the status of the
// evaluation that saw it (CTP-19b, CTP-19c), checks that this evaluation did not fail, and that the PullRequest kept
// the spec it had before the newer commit arrived.
func (f *ctpContentFixture) expectFrozen(branch string, spec promoterv1alpha1.PullRequestSpec, newerDrySha string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(f.getCTP(g, branch).Status.Proposed.Dry.Sha).To(Equal(newerDrySha))
	}, constants.EventuallyTimeout).Should(Succeed())
	ready := meta.FindStatusCondition(f.getCTP(Default, branch).Status.Conditions, string(promoterConditions.Ready))
	Expect(ready).NotTo(BeNil())
	Expect(ready.Reason).NotTo(Equal(string(promoterConditions.ReconciliationError)), ready.Message)
	Consistently(func(g Gomega) {
		var pr promoterv1alpha1.PullRequest
		g.Expect(k8sClient.Get(f.ctx, f.prKey(branch), &pr)).To(Succeed())
		g.Expect(pr.Spec).To(Equal(spec))
	}, ctpContentFrozenWindow, 250*time.Millisecond).Should(Succeed())
}

// ctpContentSetTemplate changes the pull request templates of the shared ControllerConfiguration for the current
// scenario and restores them when it ends. It waits until the program has evaluated the new generation (CC-1, CC-4).
func ctpContentSetTemplate(ctx context.Context, change func(*promoterv1alpha1.PullRequestTemplate)) {
	GinkgoHelper()
	key := types.NamespacedName{Namespace: "default", Name: settings.ControllerConfigurationName}
	set := func(change func(*promoterv1alpha1.PullRequestTemplate)) {
		GinkgoHelper()
		// The program writes the ControllerConfiguration's status: re-read and retry on conflict.
		Eventually(func(g Gomega) {
			var cc promoterv1alpha1.ControllerConfiguration
			g.Expect(k8sClient.Get(ctx, key, &cc)).To(Succeed())
			change(&cc.Spec.PullRequest.Template)
			g.Expect(k8sClient.Update(ctx, &cc)).To(Succeed())
		}, constants.EventuallyTimeout).Should(Succeed())
		Eventually(func(g Gomega) {
			var cc promoterv1alpha1.ControllerConfiguration
			g.Expect(k8sClient.Get(ctx, key, &cc)).To(Succeed())
			g.Expect(cc.Status.ObservedGeneration).To(Equal(cc.Generation))
		}, constants.EventuallyTimeout).Should(Succeed())
	}
	var original promoterv1alpha1.PullRequestTemplate
	set(func(t *promoterv1alpha1.PullRequestTemplate) {
		original = *t
		change(t)
	})
	DeferCleanup(func() {
		set(func(t *promoterv1alpha1.PullRequestTemplate) { *t = original })
	})
}

// ctpContentLiveTemplate returns the pull request templates the program currently uses.
func ctpContentLiveTemplate(g Gomega) promoterv1alpha1.PullRequestTemplate {
	var cc promoterv1alpha1.ControllerConfiguration
	g.Expect(k8sClient.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: settings.ControllerConfigurationName}, &cc)).To(Succeed())
	return cc.Spec.PullRequest.Template
}

// ctpContentRender renders tmpl with the data of CTP-T2: the policy and, when there is one, its PromotionStrategy.
func ctpContentRender(g Gomega, tmpl string, ctp *promoterv1alpha1.ChangeTransferPolicy, ps *promoterv1alpha1.PromotionStrategy) string {
	data := map[string]any{"ChangeTransferPolicy": ctp}
	if ps != nil {
		data["PromotionStrategy"] = ps
	}
	out, err := utils.RenderStringTemplate(tmpl, data)
	g.Expect(err).NotTo(HaveOccurred())
	return out
}

// ctpContentTrailerBlock is the trailer block of CTP-49 for a policy without commit status gates: one
// "<key>: <value>\n" line per key, keys in byte order.
func ctpContentTrailerBlock(g Gomega, ctp *promoterv1alpha1.ChangeTransferPolicy, pr *promoterv1alpha1.PullRequest) string {
	g.Expect(ctp.Status.Active.CommitStatuses).To(BeEmpty())
	g.Expect(ctp.Status.Proposed.CommitStatuses).To(BeEmpty())
	trailers := map[string]string{
		constants.TrailerPullRequestID:           pr.Status.ID,
		constants.TrailerPullRequestSourceBranch: ctp.Spec.ProposedBranch,
		constants.TrailerPullRequestTargetBranch: ctp.Spec.ActiveBranch,
		constants.TrailerPullRequestCreationTime: pr.Status.PRCreationTime.UTC().Format(time.RFC3339),
		constants.TrailerPullRequestUrl:          pr.Status.Url,
		constants.TrailerShaHydratedActive:       ctp.Status.Active.Hydrated.Sha,
		constants.TrailerShaHydratedProposed:     ctp.Status.Proposed.Hydrated.Sha,
		constants.TrailerShaDryActive:            ctp.Status.Active.Dry.Sha,
		constants.TrailerShaDryProposed:          ctp.Status.Proposed.Dry.Sha,
	}
	keys := make([]string, 0, len(trailers))
	for k := range trailers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k + ": " + trailers[k] + "\n")
	}
	return b.String()
}

// ctpContentParseTrailers returns the trailers git finds in message (`git interpret-trailers --parse`), one
// "<key>: <value>" line each.
func ctpContentParseTrailers(message string) string {
	GinkgoHelper()
	dir := GinkgoT().TempDir()
	file := path.Join(dir, "message")
	Expect(os.WriteFile(file, []byte(message), 0o600)).To(Succeed())
	out, err := runGitCmd(context.Background(), dir, "interpret-trailers", "--parse", file)
	Expect(err).NotTo(HaveOccurred())
	return out
}

// ctpContentWatchFirstVersion returns a channel that receives the PullRequest at key as it was created. Call it before
// anything can create the object: a watch started without a resourceVersion reports an existing object in its
// current state instead.
func ctpContentWatchFirstVersion(ctx context.Context, key types.NamespacedName) <-chan promoterv1alpha1.PullRequest {
	GinkgoHelper()
	var existing promoterv1alpha1.PullRequest
	Expect(k8serrors.IsNotFound(k8sClient.Get(ctx, key, &existing))).To(BeTrue(), "PullRequest %s already exists", key.Name)
	watchClient, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	Expect(err).NotTo(HaveOccurred())
	watcher, err := watchClient.Watch(ctx, &promoterv1alpha1.PullRequestList{},
		client.InNamespace(key.Namespace), client.MatchingFields{"metadata.name": key.Name})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(watcher.Stop)
	created := make(chan promoterv1alpha1.PullRequest, 1)
	go func() {
		defer GinkgoRecover()
		for event := range watcher.ResultChan() {
			if pr, ok := event.Object.(*promoterv1alpha1.PullRequest); ok && event.Type == watch.Added {
				created <- *pr
				return
			}
		}
	}()
	return created
}
