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

// Black-box scenarios for when a ChangeTransferPolicyHistory is rebuilt (change-transfer-policy-history.md CTPH-6,
// CTPH-7, CTPH-20) and which ChangeTransferPolicy and RestoreActiveCommit changes make it evaluate (CTPH-21,
// CTPH-22).
//
// How an evaluation is observed: the active tip carries a promotion-history note without Pull-request-id, so the
// newest entry never has a pull request ID and CTPH-6 can never skip. Before each stimulus the scenario rewrites
// that note directly in git with a new Pull-request-url (no Kubernetes object changes), then makes the change
// under test and waits for status.history[0].pullRequest.url to show the new URL (CTPH-11, CTPH-14). The periodic
// evaluation is 5 minutes (CTPH-24), longer than any Eventually.
//
// The ChangeTransferPolicy and RestoreActiveCommit status fields are written by the scenario itself, as any client
// may, so that each update changes exactly one field. The ChangeTransferPolicy's proposed branch does not exist,
// so each of its evaluations fails at CTP-20 and leaves status.active and status.pullRequest as stored (CTP-19c);
// it still creates the ChangeTransferPolicyHistory (CTP-11, CTP-15). The RestoreActiveCommit names a
// PromotionStrategy that does not exist, so it fails at RAC-5 and restores nothing.
//
// Original white-box tests (changetransferpolicyhistory_controller_test.go) and where they went:
//   - "recalculates when newest history entry has no pull request ID", "recalculates when newest history entry
//     targets a different commit than the active tip", "recalculates when newest history entry is only partially
//     populated", "recalculates when history has never been populated": the entries of "rebuilds the stored
//     history on an evaluation when its newest entry does not describe the active tip with a pull request ID".
//     "Partially populated" is split into an entry without active.hydrated.sha and one without
//     pullRequest.mergedTargetSha, one per CTPH-6 condition.
//   - "fires when the pull request appears", "fires when the pull request state changes", "fires when the pull
//     request merged target sha is reported", "fires when the pull request disappears", "fires when the active
//     hydrated sha moves": "evaluates the history soon after the policy's active hydrated SHA or pull request
//     changes".
//   - "fires when the restore is recorded": "evaluates the history named by a RestoreActiveCommit's strategy and
//     branch soon after its restoredFrom is recorded, with no ChangeTransferPolicy".
//
// Not ported, because the spec does not require them or no outside client can produce them:
//   - "skips when newest history entry describes the active tip": CTPH-6 is an optimisation that an implementation
//     MAY leave out (it may always rebuild, with the same result), so skipping cannot be required.
//   - "recalculates when active tip is not yet known": an evaluation that cannot read the tip fails (CTPH-5)
//     before CTPH-6, so the skip check always sees a known tip. A stored entry with empty SHAs is covered by the
//     partially populated entries.
//   - "filters out an unchanged status", "filters out proposed-side churn", "filters out a status rewrite that
//     leaves restoredFrom unchanged", "filters out an update before any restore": these say an evaluation does
//     not happen, but CTPH-21 and CTPH-22 only list when one must happen and CTPH-24 lets an implementation
//     evaluate more often; an extra evaluation gives the same status.

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/git"
	promoterConditions "github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/conditions"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/utils"
)

var _ = Describe("ChangeTransferPolicyHistory recalculation and triggers", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("When the stored history is out of date", func() {
		// Each entry gets the history built from git (two commits, the tip with a pull request ID) and returns a
		// stored history that differs from it only where a CTPH-6 condition reads it.
		DescribeTable("rebuilds the stored history on an evaluation when its newest entry does not describe the active tip with a pull request ID (CTPH-6, CTPH-7, CTPH-20)",
			func(stale func(built []promoterv1alpha1.History) []promoterv1alpha1.History) {
				c := ctpHistNewChain(ctx, "ctphrecalc-rebuild")
				older := c.commit("Promote the first change\n\n"+constants.TrailerPullRequestID+": 76", "")
				tip := c.commit("Promote the second change", ctpHistJSON(map[string][]string{
					constants.TrailerPullRequestID:  {"77"},
					constants.TrailerPullRequestUrl: {"https://example.com/pr/77"},
				}))
				key := c.publish()

				By("Waiting for the history built from git")
				var built []promoterv1alpha1.History
				Eventually(func(g Gomega) {
					var h promoterv1alpha1.ChangeTransferPolicyHistory
					g.Expect(k8sClient.Get(ctx, key, &h)).To(Succeed())
					g.Expect(meta.IsStatusConditionTrue(h.Status.Conditions, string(promoterConditions.Ready))).To(BeTrue())
					g.Expect(h.Status.History).To(HaveLen(2))
					g.Expect(h.Status.History[0].Active.Hydrated.Sha).To(Equal(tip))
					g.Expect(h.Status.History[0].PullRequest).NotTo(BeNil())
					g.Expect(h.Status.History[0].PullRequest.ID).To(Equal("77"))
					g.Expect(h.Status.History[0].PullRequest.MergedTargetSha).To(Equal(tip))
					g.Expect(h.Status.History[1].Active.Hydrated.Sha).To(Equal(older))
					built = h.Status.History
				}, constants.EventuallyTimeout).Should(Succeed())

				By("Storing an out-of-date history; git and the notes ref stay as they are")
				ctphRecalcWriteHistory(ctx, key, stale(ctphRecalcCopyHistory(built)))

				By("Changing an annotation, which requires an evaluation (CTPH-20), and expecting the history built from git again (CTPH-7)")
				ctphRecalcNudge(ctx, key)
				Eventually(func(g Gomega) {
					g.Expect(ctpHistGetHistory(g, ctx, key)).To(Equal(built))
				}, constants.EventuallyTimeout).Should(Succeed())
			},
			Entry("when the newest entry has no pull request ID (as written by an evaluation that ran before the note was pushed)",
				func(built []promoterv1alpha1.History) []promoterv1alpha1.History {
					built[0].PullRequest.ID = ""
					return built
				}),
			Entry("when the newest entry describes a commit other than the active tip (the history of the previous tip)",
				func(built []promoterv1alpha1.History) []promoterv1alpha1.History {
					return built[1:]
				}),
			Entry("when the newest entry has no active.hydrated.sha",
				func(built []promoterv1alpha1.History) []promoterv1alpha1.History {
					built[0].Active = promoterv1alpha1.CommitBranchState{}
					return built
				}),
			Entry("when the newest entry has no pullRequest.mergedTargetSha",
				func(built []promoterv1alpha1.History) []promoterv1alpha1.History {
					built[0].PullRequest.MergedTargetSha = ""
					return built
				}),
			Entry("when the history is empty",
				func([]promoterv1alpha1.History) []promoterv1alpha1.History {
					return nil
				}),
		)
	})

	Context("When a ChangeTransferPolicy's status changes", func() {
		It("evaluates the history soon after the policy's active hydrated SHA or pull request changes (CTPH-21)", func() {
			p := ctpHistNewPolicy(ctx, "ctphrecalc-ctp", func(_ string, ctp *promoterv1alpha1.ChangeTransferPolicy) {
				ctp.Spec.ProposedBranch = "environment/ctphrecalc-missing-next"
			})
			activeTip := scmBranchHead(ctx, p.gitRepo, testBranchDevelopment)
			notes := ctphRecalcNewNoteWriter(ctx, p.gitRepo, p.gitPath, activeTip)

			By("Waiting for the policy to fail on its missing proposed branch, so it leaves its status fields alone (CTP-20, CTP-19c)")
			Eventually(func(g Gomega) {
				var ctp promoterv1alpha1.ChangeTransferPolicy
				g.Expect(k8sClient.Get(ctx, p.ctpKey, &ctp)).To(Succeed())
				ready := meta.FindStatusCondition(ctp.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Message).To(ContainSubstring(`failed to get SHAs for proposed branch "environment/ctphrecalc-missing-next"`))
				g.Expect(ctp.Status.PullRequest).To(BeNil())
				g.Expect(ctp.Status.Active.Hydrated.Sha).To(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Waiting for the history the policy's history object was created with (CTP-11, CTPH-20)")
			Eventually(func(g Gomega) {
				history := ctpHistGetHistory(g, ctx, p.ctphKey)
				g.Expect(history).NotTo(BeEmpty())
				g.Expect(history[0].Active.Hydrated.Sha).To(Equal(activeTip))
			}, constants.EventuallyTimeout).Should(Succeed())

			otherSha := "1111111111111111111111111111111111111111"
			steps := []struct {
				what   string
				mutate func(status *promoterv1alpha1.ChangeTransferPolicyStatus)
			}{
				{"the pull request appears", func(s *promoterv1alpha1.ChangeTransferPolicyStatus) {
					s.PullRequest = &promoterv1alpha1.PullRequestCommonStatus{ID: "5", State: promoterv1alpha1.PullRequestOpen}
				}},
				{"the pull request state changes", func(s *promoterv1alpha1.ChangeTransferPolicyStatus) {
					s.PullRequest.State = promoterv1alpha1.PullRequestMerged
				}},
				{"the pull request's mergedTargetSha is reported", func(s *promoterv1alpha1.ChangeTransferPolicyStatus) {
					s.PullRequest.MergedTargetSha = activeTip
				}},
				{"the pull request's id changes", func(s *promoterv1alpha1.ChangeTransferPolicyStatus) {
					s.PullRequest.ID = "6"
				}},
				{"the pull request disappears", func(s *promoterv1alpha1.ChangeTransferPolicyStatus) {
					s.PullRequest = nil
				}},
				{"the active hydrated SHA is set", func(s *promoterv1alpha1.ChangeTransferPolicyStatus) {
					s.Active.Hydrated.Sha = activeTip
				}},
				{"the active hydrated SHA moves", func(s *promoterv1alpha1.ChangeTransferPolicyStatus) {
					s.Active.Hydrated.Sha = otherSha
				}},
			}
			for i, step := range steps {
				url := notes.write(i)
				By("Checking that the history is evaluated when " + step.what)
				ctphRecalcUpdateCTPStatus(ctx, p.ctpKey, step.mutate)
				ctphRecalcExpectNewestURL(ctx, p.ctphKey, activeTip, url)
			}
		})
	})

	Context("When a RestoreActiveCommit records a restore", func() {
		It("evaluates the history named by a RestoreActiveCommit's strategy and branch soon after its restoredFrom is recorded, with no ChangeTransferPolicy (CTPH-22)", func() {
			c := ctpHistNewChain(ctx, "ctphrecalc-rac")
			tip := c.commit("Promote", "")
			c.git("push", "origin", "refs/heads/"+c.branch)

			strategy := c.gitRepo.Name + "-strategy"
			ctpName := utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName(strategy, c.branch))
			history := &promoterv1alpha1.ChangeTransferPolicyHistory{
				Name:      utils.GetChangeTransferPolicyHistoryName(ctpName),
				Namespace: "default",
				Spec: promoterv1alpha1.ChangeTransferPolicyHistorySpec{
					RepositoryReference: promoterv1alpha1.ObjectReference{Name: c.gitRepo.Name},
					ActiveBranch:        c.branch,
				},
			}
			Expect(k8sClient.Create(ctx, history)).To(Succeed())
			DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, history)) })
			key := client.ObjectKeyFromObject(history)
			notes := ctphRecalcNewNoteWriter(ctx, c.gitRepo, c.gitPath, tip)

			Eventually(func(g Gomega) {
				h := ctpHistGetHistory(g, ctx, key)
				g.Expect(h).To(HaveLen(1))
				g.Expect(h[0].Active.Hydrated.Sha).To(Equal(tip))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Creating a RestoreActiveCommit for that strategy and branch; the strategy does not exist, so it restores nothing (RAC-5)")
			rac := &promoterv1alpha1.RestoreActiveCommit{
				Name:      c.gitRepo.Name + "-restore",
				Namespace: "default",
				Spec: promoterv1alpha1.RestoreActiveCommitSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: strategy},
					Branch:               c.branch,
					Sha:                  tip,
				},
			}
			Expect(k8sClient.Create(ctx, rac)).To(Succeed())
			DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, rac)) })
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rac), rac)).To(Succeed())
				g.Expect(meta.IsStatusConditionFalse(rac.Status.Conditions, string(promoterConditions.Ready))).To(BeTrue())
				g.Expect(rac.Status.RestoredFrom).To(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())

			url := notes.write(0)
			By("Recording the restore in the RestoreActiveCommit's status.restoredFrom")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rac), rac)).To(Succeed())
				rac.Status.RestoredFrom = tip
				g.Expect(k8sClient.Status().Update(ctx, rac)).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Checking that the history is evaluated without waiting for the periodic evaluation")
			ctphRecalcExpectNewestURL(ctx, key, tip, url)
		})
	})
})

// ctphRecalcNoteWriter rewrites the promotion-history note of one commit in a clone of a repository. Each note has
// a Pull-request-url and no Pull-request-id, so an entry built from it can never satisfy CTPH-6.
type ctphRecalcNoteWriter struct {
	ctx  context.Context
	dir  string
	sha  string
	stem string
}

// ctphRecalcNewNoteWriter clones gitRepo into dir (which must be empty) unless dir is already a clone.
func ctphRecalcNewNoteWriter(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, dir, sha string) *ctphRecalcNoteWriter {
	GinkgoHelper()
	if _, err := os.Stat(dir + "/.git"); err != nil {
		ctpHistGit(ctx, dir, "clone", testGitRepoCloneURL(gitRepo), ".")
		ctpHistGit(ctx, dir, "config", "user.name", "testuser")
		ctpHistGit(ctx, dir, "config", "user.email", "testemail@test.com")
	}
	return &ctphRecalcNoteWriter{ctx: ctx, dir: dir, sha: sha, stem: strconv.FormatInt(time.Now().UnixNano(), 36)}
}

// write replaces the note and pushes it, and returns the URL it holds.
func (w *ctphRecalcNoteWriter) write(step int) string {
	GinkgoHelper()
	url := fmt.Sprintf("https://example.com/ctphrecalc/%s/step-%d", w.stem, step)
	ctpHistGit(w.ctx, w.dir, "fetch", "origin", "+refs/notes/*:refs/notes/*")
	ctpHistGit(w.ctx, w.dir, "notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m",
		ctpHistJSON(map[string][]string{constants.TrailerPullRequestUrl: {url}}), w.sha)
	ctpHistGit(w.ctx, w.dir, "push", "origin", git.PromoterHistoryNotesRef)
	return url
}

// ctphRecalcExpectNewestURL waits for the newest history entry to describe sha with the pull request URL url.
func ctphRecalcExpectNewestURL(ctx context.Context, key types.NamespacedName, sha, url string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		history := ctpHistGetHistory(g, ctx, key)
		g.Expect(history).NotTo(BeEmpty())
		g.Expect(history[0].Active.Hydrated.Sha).To(Equal(sha))
		g.Expect(history[0].PullRequest).NotTo(BeNil())
		g.Expect(history[0].PullRequest.ID).To(BeEmpty())
		g.Expect(history[0].PullRequest.Url).To(Equal(url))
	}, constants.EventuallyTimeout).Should(Succeed())
}

// ctphRecalcUpdateCTPStatus applies mutate to the stored status of the ChangeTransferPolicy at key (optimistic lock,
// retried on conflict).
func ctphRecalcUpdateCTPStatus(ctx context.Context, key types.NamespacedName, mutate func(*promoterv1alpha1.ChangeTransferPolicyStatus)) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var ctp promoterv1alpha1.ChangeTransferPolicy
		g.Expect(k8sClient.Get(ctx, key, &ctp)).To(Succeed())
		mutate(&ctp.Status)
		g.Expect(k8sClient.Status().Update(ctx, &ctp)).To(Succeed())
	}, constants.EventuallyTimeout).Should(Succeed())
}

// ctphRecalcWriteHistory stores history as the ChangeTransferPolicyHistory's status.history (optimistic lock,
// retried on conflict); the other status fields stay as stored.
func ctphRecalcWriteHistory(ctx context.Context, key types.NamespacedName, history []promoterv1alpha1.History) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var h promoterv1alpha1.ChangeTransferPolicyHistory
		g.Expect(k8sClient.Get(ctx, key, &h)).To(Succeed())
		h.Status.History = history
		g.Expect(k8sClient.Status().Update(ctx, &h)).To(Succeed())
	}, constants.EventuallyTimeout).Should(Succeed())
}

// ctphRecalcNudge changes an annotation of the ChangeTransferPolicyHistory at key (CTPH-20).
func ctphRecalcNudge(ctx context.Context, key types.NamespacedName) {
	GinkgoHelper()
	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`,
		"conformance.promoter.argoproj.io/ctphrecalc-nudge", strconv.FormatInt(time.Now().UnixNano(), 10))
	h := &promoterv1alpha1.ChangeTransferPolicyHistory{Name: key.Name, Namespace: key.Namespace}
	Expect(k8sClient.Patch(ctx, h, client.RawPatch(types.MergePatchType, []byte(patch)))).To(Succeed())
}

func ctphRecalcCopyHistory(in []promoterv1alpha1.History) []promoterv1alpha1.History {
	out := make([]promoterv1alpha1.History, len(in))
	for i := range in {
		in[i].DeepCopyInto(&out[i])
	}
	return out
}
