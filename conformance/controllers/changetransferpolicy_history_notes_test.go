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

// Black-box scenarios for promotion-history notes written when a promotion's PullRequest is finalized
// (change-transfer-policy.md CTP-30, CTP-31; git.md GIT-50 to GIT-53) and for the history the
// ChangeTransferPolicyHistory controller builds from notes and commit trailers (change-transfer-policy-history.md
// CTPH-10 to CTPH-15, CTPH-22).
//
// The history scenarios build the active branch, its commit messages and its promotion-history notes directly in
// git, then create a ChangeTransferPolicyHistory by hand (CTPH-20 evaluates it on creation; no ChangeTransferPolicy
// is involved) and read status.history.
//
// Original white-box tests and where they went:
//   - "writes the note as soon as the PR reports the merge, without releasing the finalizer", "reuses an existing
//     note on later passes instead of rewriting it", "does not flag mergeCommitSnapshotMismatch when the merged dry
//     sha matches the snapshot", "round-trips plain text, newlines, and embedded quotes": the first scenario of
//     "When a promotion's PullRequest is finalized". The round trip is end to end: a CommitStatus description
//     (CTP-25) -> JSON trailer in the PullRequest commit message (CTP-49) -> note (GIT-52) -> history (CTPH-14).
//   - "writes nothing while the SCM has not reported the merge commit", "rewrites the proposed trailers from the
//     merge commit and flags mergeCommitSnapshotMismatch": the second scenario of that Context.
//   - "writes nothing for a PR closed without merging": already ported as "skips the note but still releases the PR
//     when it was closed without merging" in changetransferpolicy_controller_test.go; not repeated here.
//   - "falls back to commit message trailers when no history note exists", "prefers the history note over commit
//     message trailers", "leaves restoredFrom empty for an ordinary promotion": "reads each commit's
//     promotion-history note ...".
//   - "reads the restored-from trailer so a manual restore is distinguishable from a promotion", "reads
//     Promoter-restore-unblocked-at into restoreUnblockedAt": "marks restore entries ...".
//   - "attributes active commit statuses to the commit they were observed on, not the commit that replaced it",
//     "ignores the replacing commit's active snapshot when it was taken against a different commit", "uses the
//     newest active snapshot that names a commit, even when another commit sits between them", "does not let a
//     copied restore snapshot replace the active statuses recorded for that commit": "takes a commit's active
//     commit statuses ...".
//   - "returns empty string for empty or malformed encoded values", "extracts commit status keys from phase, url,
//     and description trailers", "populates history commit status descriptions from JSON-encoded trailers":
//     "decodes commit status keys, URLs and JSON-encoded descriptions".
//   - "wakes on delete", "maps a revert to the history object for its strategy and branch": "When a
//     RestoreActiveCommit is deleted".
//
// Not ported, because no outside client can produce or observe them, or the spec does not require them:
//   - "ignores creates", "ignores generic events", "maps nothing when the strategy or branch is empty": these say
//     an evaluation does not happen, but CTPH-22 only lists when one must happen and CTPH-24 lets an
//     implementation evaluate more often; an extra evaluation gives the same status. (The CRD also requires a
//     non-empty branch.)
//   - "filters out an update of a different type", "maps nothing for a different type": internal type dispatch of
//     the original's event handlers; nothing outside the process can send an event of another type.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/git"
	promoterConditions "github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/conditions"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/utils"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/scmserver"
)

var _ = Describe("ChangeTransferPolicy promotion history and notes", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("When a promotion's PullRequest is finalized", func() {
		It("writes the history note as soon as the PullRequest reports the merge commit, keeps the finalizer until the policy's status catches up, and never rewrites an existing note (CTP-30, CTP-31, GIT-52, CTPH-14)", func() {
			const gateKey = "ctphist-gate"
			const holdKey = "ctphist-hold"
			// Quotes and a newline: the trailer must carry it as a JSON string literal (CTP-49), and the history must
			// decode it back (CTPH-14).
			// Quotes, a newline and <, >, & exercise the JSON string literal of common.md C-64 (json.Marshal escapes
			// <, > and & as \u003c, \u003e and \u0026, as C-64 requires).
			const gateDescription = "Waiting for \"approval\" <a & b>\nsecond line"

			p := ctpHistNewPolicy(ctx, "ctphist-early-note", func(_ string, ctp *promoterv1alpha1.ChangeTransferPolicy) {
				ctp.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{{Key: gateKey}, {Key: holdKey}}
			})

			By("Opening a pull request for a new hydrated commit")
			makeChangeAndHydrateRepo(p.gitPath, p.gitRepo, "", "")
			pr := p.waitForOpenPRWithTrailers()
			proposedSha := pr.Spec.MergeSha

			By("Reporting a proposed gate whose description needs JSON escaping (CTP-25, CTP-49)")
			ctpHistCreateCommitStatus(ctx, p.gitRepo, p.gitRepo.Name+"-gate", gateKey, proposedSha,
				promoterv1alpha1.CommitPhaseSuccess, gateDescription)
			encoded, err := json.Marshal(gateDescription)
			Expect(err).NotTo(HaveOccurred())
			gateTrailer := constants.TrailerCommitStatusProposedPrefix + gateKey + "-description: " + string(encoded)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, p.prKey, &pr)).To(Succeed())
				g.Expect(strings.Split(pr.Spec.Commit.Message, "\n")).To(ContainElement(gateTrailer))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Making every later evaluation fail after the branch state, before status.pullRequest is updated: two CommitStatuses for one proposed key (CTP-25, CTP-26, CTP-19c)")
			ctpHistCreateCommitStatus(ctx, p.gitRepo, p.gitRepo.Name+"-hold-a", holdKey, proposedSha,
				promoterv1alpha1.CommitPhasePending, "hold a")
			holdB := ctpHistCreateCommitStatus(ctx, p.gitRepo, p.gitRepo.Name+"-hold-b", holdKey, proposedSha,
				promoterv1alpha1.CommitPhasePending, "hold b")
			Eventually(func(g Gomega) {
				var ctp promoterv1alpha1.ChangeTransferPolicy
				g.Expect(k8sClient.Get(ctx, p.ctpKey, &ctp)).To(Succeed())
				ready := meta.FindStatusCondition(ctp.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Message).To(ContainSubstring("there are too many matching SHAs for the '" + holdKey + "' commit status"))
			}, constants.EventuallyTimeout).Should(Succeed())

			// No evaluation writes the PullRequest any more, so this is the message the note is built from.
			Expect(k8sClient.Get(ctx, p.prKey, &pr)).To(Succeed())
			prID := pr.Status.ID
			Expect(strings.Split(pr.Spec.Commit.Message, "\n")).To(ContainElement(gateTrailer))
			recorded, err := git.ParseTrailersFromMessage(ctx, pr.Spec.Commit.Message)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorded[constants.TrailerShaHydratedProposed]).To(Equal([]string{proposedSha}))
			Expect(recorded).NotTo(HaveKey(constants.TrailerPullRequestMergeTime))

			By("Merging the pull request on the SCM and letting the PullRequest controller record the merge commit")
			scmPullRequestAction(ctx, p.gitRepo, &pr, scmserver.PullRequestAction{Action: "merge"})
			mergeSha := scmBranchHead(ctx, p.gitRepo, testBranchDevelopment)
			triggerPRReconcile(ctx, p.prKey, &pr)
			Eventually(func(g Gomega) {
				var live promoterv1alpha1.PullRequest
				g.Expect(k8sClient.Get(ctx, p.prKey, &live)).To(Succeed())
				g.Expect(live.DeletionTimestamp).NotTo(BeNil())
				g.Expect(live.Status.State).To(Equal(promoterv1alpha1.PullRequestMerged))
				g.Expect(live.Status.MergedTargetSha).To(Equal(mergeSha))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Checking the note on the merge commit: the commit message's trailers plus the merge commit's time (CTP-30 step 1, CTP-31, GIT-52)")
			p.git("fetch", "origin", testBranchDevelopment)
			var note map[string][]string
			Eventually(func(g Gomega) {
				var err error
				note, err = fetchPromotionHistoryNote(ctx, p.gitPath, mergeSha)
				g.Expect(err).NotTo(HaveOccurred())
			}, constants.EventuallyTimeout).Should(Succeed())
			committed := p.committerTime(mergeSha)
			Expect(note[constants.TrailerPullRequestMergeTime]).To(HaveLen(1))
			ctpHistExpectSameInstant(note[constants.TrailerPullRequestMergeTime][0], committed)
			expected := ctpHistCopyTrailers(recorded)
			expected[constants.TrailerPullRequestMergeTime] = note[constants.TrailerPullRequestMergeTime]
			Expect(note).To(Equal(expected), "the dry SHA of the merge commit matches the recorded one, so nothing else changes (GIT-52 step 4)")

			By("Checking that the PullRequest still carries the ChangeTransferPolicy finalizer: the policy's stored status.pullRequest has not caught up (CTP-30 step 2)")
			p.expectPRHeld()

			By("Checking the history entry built from the note (CTPH-14)")
			Eventually(func(g Gomega) {
				history := ctpHistGetHistory(g, ctx, p.ctphKey)
				g.Expect(history).NotTo(BeEmpty())
				entry := history[0]
				g.Expect(entry.Active.Hydrated.Sha).To(Equal(mergeSha))
				g.Expect(entry.PullRequest).NotTo(BeNil())
				g.Expect(entry.PullRequest.ID).To(Equal(prID))
				g.Expect(entry.PullRequest.MergedTargetSha).To(Equal(mergeSha))
				g.Expect(entry.PullRequest.PRMergeTime.Time).To(BeTemporally("==", committed))
				g.Expect(entry.Proposed.Hydrated.Sha).To(Equal(proposedSha))
				g.Expect(entry.MergeCommitSnapshotMismatch).To(BeFalse())
				g.Expect(entry.Proposed.CommitStatuses).To(ContainElement(promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
					Key: gateKey, Phase: string(promoterv1alpha1.CommitPhaseSuccess), Description: gateDescription,
				}), "the description survives encoding into the trailer and decoding from the note")
				g.Expect(entry.Proposed.CommitStatuses).To(ContainElement(HaveField("Key", holdKey)))
			}, constants.EventuallyTimeout).Should(Succeed())
			var events v1.EventList
			Expect(k8sClient.List(ctx, &events, client.InNamespace("default"))).To(Succeed())
			Expect(hasEventWithReason(events, p.ctpKey.Name, constants.PromotionHistoryNoteMergeCommitSnapshotMismatchReason)).To(BeFalse())

			By("Replacing the note on the merge commit, and adding a hydrator note on the proposed commit so the next evaluation is visible in status.proposed.note (CTP-21)")
			var ctp promoterv1alpha1.ChangeTransferPolicy
			Expect(k8sClient.Get(ctx, p.ctpKey, &ctp)).To(Succeed())
			proposedDry := ctp.Status.Proposed.Dry.Sha
			Expect(proposedDry).NotTo(BeEmpty())
			Expect(ctp.Status.Proposed.Note).To(BeNil())
			seeded := map[string][]string{constants.TrailerPullRequestID: {"seeded-" + prID}}
			p.git("fetch", "origin", "+refs/notes/*:refs/notes/*")
			p.git("notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m", ctpHistJSON(seeded), mergeSha)
			p.git("notes", "--ref="+git.HydratorNotesRef, "add", "-f", "-m", fmt.Sprintf(`{"drySha": %q}`, proposedDry), proposedSha)
			p.git("push", "origin", git.PromoterHistoryNotesRef, git.HydratorNotesRef)
			seededRef := p.remoteRef(git.PromoterHistoryNotesRef)
			Expect(seededRef).NotTo(BeEmpty())

			By("Waiting for an evaluation that read the new notes; it still fails, but writes what it computed before failing (CTP-19c)")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, p.ctpKey, &ctp)).To(Succeed())
				nudgeCTPByAnnotation(ctx, &ctp)
				g.Expect(ctp.Status.Proposed.Note).NotTo(BeNil())
				g.Expect(ctp.Status.Proposed.Note.DrySha).To(Equal(proposedDry))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Checking that the existing note was kept as it is (GIT-52 step 1) and the finalizer is still held")
			Expect(p.remoteRef(git.PromoterHistoryNotesRef)).To(Equal(seededRef))
			note, err = fetchPromotionHistoryNote(ctx, p.gitPath, mergeSha)
			Expect(err).NotTo(HaveOccurred())
			Expect(note).To(Equal(seeded))
			p.expectPRHeld()

			By("Letting the evaluation succeed: status.pullRequest catches up and the finalizer is released (CTP-28, CTP-30 step 2)")
			Expect(k8sClient.Delete(ctx, holdB)).To(Succeed())
			expectPullRequestGone(ctx, p.prKey)
			Expect(p.remoteRef(git.PromoterHistoryNotesRef)).To(Equal(seededRef), "the release writes no note either")
		})

		It("writes no note while the merge commit is unknown, then takes the proposed SHAs from a merge of a newer proposed commit and flags the mismatch (CTP-30, CTP-31, CTP-60, GIT-52 step 4, CTPH-14)", func() {
			p := ctpHistNewPolicy(ctx, "ctphist-mismatch", nil)

			By("Opening a pull request for a first hydrated commit")
			makeChangeAndHydrateRepo(p.gitPath, p.gitRepo, "", "")
			pr := p.waitForOpenPRWithTrailers()
			prID := pr.Status.ID

			// Finalizers can only be added before deletion starts. The first keeps the object until the scenario has
			// checked the status it ends with; removing the second later re-evaluates the Terminating PullRequest
			// (PR-80 item 6).
			release := retainPullRequest(ctx, p.prKey)
			ctpHistSetFinalizer(ctx, p.prKey, ctpHistNudgeFinalizer, true)

			By("Recording the merge in the PullRequest's status, without a merge commit, as another client could (PR-80 item 4)")
			Eventually(func(g Gomega) {
				var live promoterv1alpha1.PullRequest
				g.Expect(k8sClient.Get(ctx, p.prKey, &live)).To(Succeed())
				if live.Status.State == promoterv1alpha1.PullRequestMerged {
					return
				}
				base := live.DeepCopy()
				live.Status.State = promoterv1alpha1.PullRequestMerged
				g.Expect(k8sClient.Status().Patch(ctx, &live, client.MergeFrom(base))).To(Succeed())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Waiting for the PullRequest controller to delete it; the SCM still reports it open, so it stays Terminating without a mergedTargetSha (PR-21, PR-12)")
			var live promoterv1alpha1.PullRequest
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, p.prKey, &live)).To(Succeed())
				g.Expect(live.DeletionTimestamp).NotTo(BeNil())
				g.Expect(live.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
			}, constants.EventuallyTimeout).Should(Succeed())
			Expect(live.Status.State).To(Equal(promoterv1alpha1.PullRequestMerged))
			Expect(live.Status.MergedTargetSha).To(BeEmpty())
			// The ChangeTransferPolicy no longer changes a Terminating PullRequest (CTP-48), so this is the message
			// a note would be built from.
			recorded, err := git.ParseTrailersFromMessage(ctx, live.Spec.Commit.Message)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorded[constants.TrailerPullRequestID]).To(Equal([]string{prID}))
			Expect(recorded[constants.TrailerShaDryProposed]).To(HaveLen(1))
			recordedDry := recorded[constants.TrailerShaDryProposed][0]

			By("Pushing a newer hydrated commit, so the ChangeTransferPolicy is evaluated while the PullRequest is Terminating")
			makeChangeAndHydrateRepo(p.gitPath, p.gitRepo, "", "")
			newProposed := p.git("rev-parse", "origin/"+testBranchDevelopmentNext)
			var mergedDry string
			Eventually(func(g Gomega) {
				var ctp promoterv1alpha1.ChangeTransferPolicy
				g.Expect(k8sClient.Get(ctx, p.ctpKey, &ctp)).To(Succeed())
				g.Expect(ctp.Status.Proposed.Hydrated.Sha).To(Equal(newProposed))
				g.Expect(ctp.Status.PullRequest).NotTo(BeNil())
				g.Expect(ctp.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged))
				mergedDry = ctp.Status.Proposed.Dry.Sha
			}, constants.EventuallyTimeout).Should(Succeed())
			Expect(mergedDry).NotTo(BeEmpty())
			Expect(mergedDry).NotTo(Equal(recordedDry))

			By("Checking that no promotion-history note was written while the merge commit is unknown (CTP-30 step 1)")
			// The repository is new, so any note the controller wrote would have created the notes ref.
			Expect(p.remoteRef(git.PromoterHistoryNotesRef)).To(BeEmpty())
			p.expectPRHeld()

			By("Merging the pull request on the SCM: it merges the newer proposed commit")
			scmPullRequestAction(ctx, p.gitRepo, &live, scmserver.PullRequestAction{Action: "merge"})
			mergeSha := scmBranchHead(ctx, p.gitRepo, testBranchDevelopment)
			p.git("fetch", "origin", testBranchDevelopment)
			Expect(strings.Fields(p.git("show", "-s", "--format=%P", mergeSha))).To(HaveLen(2))
			Expect(p.git("rev-parse", mergeSha+"^2")).To(Equal(newProposed))

			By("Letting the PullRequest controller read the merge commit: a finalizer change re-evaluates a Terminating PullRequest (PR-80 item 6)")
			ctpHistSetFinalizer(ctx, p.prKey, ctpHistNudgeFinalizer, false)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, p.prKey, &live)).To(Succeed())
				g.Expect(live.Status.MergedTargetSha).To(Equal(mergeSha))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Checking the note: the proposed SHAs come from the merge commit and the mismatch is flagged (GIT-52 steps 3 to 5)")
			var note map[string][]string
			Eventually(func(g Gomega) {
				var err error
				note, err = fetchPromotionHistoryNote(ctx, p.gitPath, mergeSha)
				g.Expect(err).NotTo(HaveOccurred())
			}, constants.EventuallyTimeout).Should(Succeed())
			Expect(note[constants.TrailerPullRequestMergeTime]).To(HaveLen(1))
			ctpHistExpectSameInstant(note[constants.TrailerPullRequestMergeTime][0], p.committerTime(mergeSha))
			expected := ctpHistCopyTrailers(recorded)
			expected[constants.TrailerPullRequestMergeTime] = note[constants.TrailerPullRequestMergeTime]
			expected[constants.TrailerShaDryProposed] = []string{mergedDry}
			expected[constants.TrailerShaHydratedProposed] = []string{newProposed}
			expected[constants.TrailerMergeCommitSnapshotMismatch] = []string{"true"}
			Expect(note).To(Equal(expected))

			By("Checking the Warning Event (CTP-31, CTP-60)")
			wantMessage := fmt.Sprintf("Promotion history merge commit snapshot mismatch for Pull Request %s: recorded dry SHA \"%s\" but merge commit carries \"%s\"; using the merge commit as the source of truth",
				p.prKey.Name, recordedDry, mergedDry)
			Eventually(func(g Gomega) {
				var events v1.EventList
				g.Expect(k8sClient.List(ctx, &events, client.InNamespace("default"))).To(Succeed())
				expectEventEmitted(g, slices.ContainsFunc(events.Items, func(e v1.Event) bool {
					return e.InvolvedObject.Name == p.ctpKey.Name && e.Type == v1.EventTypeWarning &&
						e.Reason == constants.PromotionHistoryNoteMergeCommitSnapshotMismatchReason && e.Message == wantMessage
				}))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Checking the history entry (CTPH-14)")
			Eventually(func(g Gomega) {
				history := ctpHistGetHistory(g, ctx, p.ctphKey)
				g.Expect(history).NotTo(BeEmpty())
				entry := history[0]
				g.Expect(entry.Active.Hydrated.Sha).To(Equal(mergeSha))
				g.Expect(entry.Active.Dry.Sha).To(Equal(mergedDry))
				g.Expect(entry.PullRequest).NotTo(BeNil())
				g.Expect(entry.PullRequest.ID).To(Equal(prID))
				g.Expect(entry.Proposed.Hydrated.Sha).To(Equal(newProposed))
				g.Expect(entry.MergeCommitSnapshotMismatch).To(BeTrue())
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Releasing the PullRequest once the policy has recorded the merge (CTP-30 step 2)")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, p.prKey, &live)).To(Succeed())
				g.Expect(live.Finalizers).NotTo(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
			}, constants.EventuallyTimeout).Should(Succeed())
			Expect(live.Status.State).To(Equal(promoterv1alpha1.PullRequestMerged))
			Expect(live.Status.MergedTargetSha).To(Equal(mergeSha))
			release()
			expectPullRequestGone(ctx, p.prKey)
		})
	})

	Context("When a RestoreActiveCommit is deleted", func() {
		It("re-evaluates the history of the ChangeTransferPolicy named by its strategy and branch (CTPH-22)", func() {
			var strategyName string
			p := ctpHistNewPolicy(ctx, "ctphist-rac", func(name string, ctp *promoterv1alpha1.ChangeTransferPolicy) {
				// The name a PromotionStrategy called <name> gives the policy of its environment branch (PS-20).
				strategyName = name
				ctp.Name = utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName(name, testBranchDevelopment))
			})
			activeTip := scmBranchHead(ctx, p.gitRepo, testBranchDevelopment)

			By("Waiting for the history of the active tip, which has no promotion-history note")
			Eventually(func(g Gomega) {
				history := ctpHistGetHistory(g, ctx, p.ctphKey)
				g.Expect(history).NotTo(BeEmpty())
				g.Expect(history[0].Active.Hydrated.Sha).To(Equal(activeTip))
				if history[0].PullRequest != nil {
					g.Expect(history[0].PullRequest.ID).To(BeEmpty())
				}
			}, constants.EventuallyTimeout).Should(Succeed())

			By("Creating a RestoreActiveCommit for that strategy and branch; the strategy does not exist, so it restores nothing (RAC-5)")
			rac := &promoterv1alpha1.RestoreActiveCommit{
				Name:      p.gitRepo.Name + "-restore",
				Namespace: "default",
				Spec: promoterv1alpha1.RestoreActiveCommitSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: strategyName},
					Branch:               testBranchDevelopment,
					Sha:                  activeTip,
				},
			}
			Expect(k8sClient.Create(ctx, rac)).To(Succeed())
			DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, rac)) })
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rac), rac)).To(Succeed())
				g.Expect(rac.Finalizers).To(ContainElement(promoterv1alpha1.RestoreActiveCommitFinalizer))
				g.Expect(meta.IsStatusConditionFalse(rac.Status.Conditions, string(promoterConditions.Ready))).To(BeTrue())
			}, constants.EventuallyTimeout).Should(Succeed())
			Expect(scmBranchHead(ctx, p.gitRepo, testBranchDevelopment)).To(Equal(activeTip))

			By("Writing a promotion-history note on the active tip directly in git; no branch moves and no object changes")
			prID := "rac-" + strings.ToLower(randomString(8))
			p.git("clone", testGitRepoCloneURL(p.gitRepo), ".")
			p.git("config", "user.name", "testuser")
			p.git("config", "user.email", "testemail@test.com")
			p.git("notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m",
				ctpHistJSON(map[string][]string{constants.TrailerPullRequestID: {prID}}), activeTip)
			p.git("push", "origin", git.PromoterHistoryNotesRef)

			By("Deleting the RestoreActiveCommit")
			Expect(k8sClient.Delete(ctx, rac)).To(Succeed())

			By("Checking that the history is rebuilt from the new note without waiting for the periodic evaluation")
			Eventually(func(g Gomega) {
				history := ctpHistGetHistory(g, ctx, p.ctphKey)
				g.Expect(history).NotTo(BeEmpty())
				g.Expect(history[0].Active.Hydrated.Sha).To(Equal(activeTip))
				g.Expect(history[0].PullRequest).NotTo(BeNil())
				g.Expect(history[0].PullRequest.ID).To(Equal(prID))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Context("When building the history from git", func() {
		It("reads each commit's promotion-history note, and its commit message trailers when the note is absent (GIT-51, CTPH-11, CTPH-14)", func() {
			c := ctpHistNewChain(ctx, "ctphist-sources")

			trailersOnly := c.commit("Promote one\n\nKept body line\n\n"+
				constants.TrailerPullRequestID+": 77\n"+
				constants.TrailerPullRequestUrl+": https://example.com/pr/77", "")
			noteWins := c.commit("Promote two\n\n"+
				constants.TrailerPullRequestID+": 77\n"+
				constants.TrailerPullRequestUrl+": https://example.com/pr/77",
				ctpHistJSON(map[string][]string{
					constants.TrailerPullRequestID:  {"88"},
					constants.TrailerPullRequestUrl: {"https://example.com/pr/88"},
				}))
			noteWithoutURL := c.commit("Promote three\n\n"+
				constants.TrailerPullRequestID+": 77\n"+
				constants.TrailerPullRequestUrl+": https://example.com/pr/77",
				ctpHistJSON(map[string][]string{constants.TrailerPullRequestID: {"89"}}))
			invalidNote := c.commit("Promote four\n\n"+
				constants.TrailerPullRequestID+": 90\n"+
				constants.TrailerPullRequestUrl+": https://example.com/pr/90", "not json")
			emptyNote := c.commit("Promote five\n\n"+
				constants.TrailerPullRequestID+": 91", "{}")
			key := c.publish()

			Eventually(func(g Gomega) {
				history := ctpHistGetHistory(g, ctx, key)
				g.Expect(history).To(HaveLen(5))
				for i, sha := range []string{emptyNote, invalidNote, noteWithoutURL, noteWins, trailersOnly} {
					g.Expect(history[i].Active.Hydrated.Sha).To(Equal(sha), "entry %d", i)
					g.Expect(history[i].PullRequest).NotTo(BeNil(), "entry %d", i)
					g.Expect(history[i].PullRequest.MergedTargetSha).To(Equal(sha), "entry %d", i)
					g.Expect(history[i].RestoredFrom).To(BeEmpty(), "an ordinary promotion is not a restore (entry %d)", i)
				}

				// An empty object counts as no note.
				g.Expect(history[0].PullRequest.ID).To(Equal("91"))
				// A note that is not JSON counts as no note.
				g.Expect(history[1].PullRequest.ID).To(Equal("90"))
				g.Expect(history[1].PullRequest.Url).To(Equal("https://example.com/pr/90"))
				// A note is used as it is: a key it lacks is not read from the trailers.
				g.Expect(history[2].PullRequest.ID).To(Equal("89"))
				g.Expect(history[2].PullRequest.Url).To(BeEmpty())
				// The note wins over the commit message trailers.
				g.Expect(history[3].PullRequest.ID).To(Equal("88"))
				g.Expect(history[3].PullRequest.Url).To(Equal("https://example.com/pr/88"))
				// Without a note, the commit message trailers are read, and removed from the body.
				g.Expect(history[4].PullRequest.ID).To(Equal("77"))
				g.Expect(history[4].PullRequest.Url).To(Equal("https://example.com/pr/77"))
				g.Expect(history[4].Active.Hydrated.Subject).To(Equal("Promote one"))
				g.Expect(history[4].Active.Hydrated.Body).To(Equal("Kept body line"))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("marks restore entries with restoredFrom and restoreUnblockedAt (CTPH-11, CTPH-14)", func() {
			c := ctpHistNewChain(ctx, "ctphist-restores")

			promotion := c.commit("Promote\n\n"+constants.TrailerPullRequestID+": 77", "")
			restoreFromNote := c.commit("Restore to the promotion", ctpHistJSON(map[string][]string{
				constants.TrailerPullRequestID:        {"77"},
				constants.TrailerPullRequestMergeTime: {"2020-01-01T00:00:00Z"},
				constants.TrailerRestoredFrom:         {promotion},
			}))
			restoreFromTrailer := c.commit("Restore again\n\n"+constants.TrailerRestoredFrom+": "+promotion, "")
			unblocked := c.commit("Restore, released", ctpHistJSON(map[string][]string{
				constants.TrailerRestoredFrom:       {promotion},
				constants.TrailerRestoreUnblockedAt: {"2024-06-01T12:00:00Z"},
			}))
			unparsable := c.commit("Restore with unreadable times", ctpHistJSON(map[string][]string{
				constants.TrailerRestoredFrom:         {promotion},
				constants.TrailerRestoreUnblockedAt:   {"not-a-time"},
				constants.TrailerPullRequestMergeTime: {"yesterday"},
			}))
			restoreCommitted := c.committerTime(restoreFromNote)
			key := c.publish()

			Eventually(func(g Gomega) {
				history := ctpHistGetHistory(g, ctx, key)
				g.Expect(history).To(HaveLen(5))
				for i, sha := range []string{unparsable, unblocked, restoreFromTrailer, restoreFromNote, promotion} {
					g.Expect(history[i].Active.Hydrated.Sha).To(Equal(sha), "entry %d", i)
				}

				// Unparsable times are left out.
				g.Expect(history[0].RestoredFrom).To(Equal(promotion))
				g.Expect(history[0].RestoreUnblockedAt).To(BeNil())
				g.Expect(history[0].PullRequest).NotTo(BeNil())
				g.Expect(history[0].PullRequest.PRMergeTime.IsZero()).To(BeTrue())

				// Promoter-restore-unblocked-at gives restoreUnblockedAt.
				g.Expect(history[1].RestoredFrom).To(Equal(promotion))
				g.Expect(history[1].RestoreUnblockedAt).NotTo(BeNil())
				g.Expect(history[1].RestoreUnblockedAt.Time).To(BeTemporally("==", time.Date(2024, time.June, 1, 12, 0, 0, 0, time.UTC)))

				// Promoter-restored-from in the commit message counts when there is no note.
				g.Expect(history[2].RestoredFrom).To(Equal(promotion))
				g.Expect(history[2].RestoreUnblockedAt).To(BeNil())

				// A restore keeps the original promotion's pull request and merge time; its own commit time is the restore time.
				g.Expect(history[3].RestoredFrom).To(Equal(promotion))
				g.Expect(history[3].RestoreUnblockedAt).To(BeNil())
				g.Expect(history[3].PullRequest).NotTo(BeNil())
				g.Expect(history[3].PullRequest.ID).To(Equal("77"))
				g.Expect(history[3].PullRequest.PRMergeTime.Time).To(BeTemporally("==", time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)))
				g.Expect(history[3].Active.Hydrated.CommitTime.Time).To(BeTemporally("==", restoreCommitted))

				// An ordinary promotion has no restoredFrom.
				g.Expect(history[4].RestoredFrom).To(BeEmpty())
				g.Expect(history[4].RestoreUnblockedAt).To(BeNil())
				g.Expect(history[4].PullRequest).NotTo(BeNil())
				g.Expect(history[4].PullRequest.ID).To(Equal("77"))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("takes a commit's active commit statuses from the newest later promotion that names it, ignoring restores (CTPH-12, CTPH-14)", func() {
			c := ctpHistNewChain(ctx, "ctphist-snapshots")
			otherCommit := strings.Repeat("2", 40)
			proposedGate := constants.TrailerCommitStatusProposedPrefix + "gate-phase"
			flux := constants.TrailerCommitStatusActivePrefix + "flux-health"

			first := c.commit("Promote the first change", ctpHistJSON(map[string][]string{
				constants.TrailerPullRequestID: {"1"},
				proposedGate:                   {"success"},
			}))
			// An older snapshot of the first commit; the newer one below replaces it.
			middle := c.commit("Land an unrelated commit", ctpHistJSON(map[string][]string{
				constants.TrailerShaHydratedActive: {first},
				flux + "-phase":                    {"pending"},
			}))
			replacing := c.commit("Promote the fix", ctpHistJSON(map[string][]string{
				constants.TrailerPullRequestID:     {"3"},
				constants.TrailerShaHydratedActive: {first},
				flux + "-phase":                    {"failure"},
				flux + "-description":              {`"Flux failed"`},
				proposedGate:                       {"success"},
			}))
			// Promoted on top of a commit that is not on this branch: describes no entry here.
			elsewhere := c.commit("Promote over another commit", ctpHistJSON(map[string][]string{
				constants.TrailerPullRequestID:     {"4"},
				constants.TrailerShaHydratedActive: {otherCommit},
				flux + "-phase":                    {"success"},
			}))
			// A restore copies an older promotion's trailers, so its snapshot is ignored.
			restore := c.commit("Restore the fix", ctpHistJSON(map[string][]string{
				constants.TrailerShaHydratedActive: {first},
				flux + "-phase":                    {"success"},
				constants.TrailerRestoredFrom:      {replacing},
			}))
			key := c.publish()

			Eventually(func(g Gomega) {
				history := ctpHistGetHistory(g, ctx, key)
				g.Expect(history).To(HaveLen(5))
				for i, sha := range []string{restore, elsewhere, replacing, middle, first} {
					g.Expect(history[i].Active.Hydrated.Sha).To(Equal(sha), "entry %d", i)
				}
				g.Expect(history[0].RestoredFrom).To(Equal(replacing))
				g.Expect(history[0].Active.CommitStatuses).To(BeEmpty(), "no later commit names the active tip")
				g.Expect(history[1].Active.CommitStatuses).To(BeEmpty(), "only a restore names this commit")
				g.Expect(history[2].Active.CommitStatuses).To(BeEmpty(), "the commit that replaced it was promoted over another commit")
				g.Expect(history[2].Proposed.CommitStatuses).To(Equal([]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{{
					Key: "gate", Phase: "success",
				}}), "proposed statuses come from the commit's own trailers")
				g.Expect(history[3].Active.CommitStatuses).To(BeEmpty(), "the later snapshots name the first commit, not this one")
				g.Expect(history[4].Active.CommitStatuses).To(Equal([]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{{
					Key: "flux-health", Phase: "failure", Description: "Flux failed",
				}}), "the newest non-restore snapshot that names the first commit wins over the older one and over the restore's copy")
				g.Expect(history[4].Proposed.CommitStatuses).To(Equal([]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{{
					Key: "gate", Phase: "success",
				}}))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("decodes commit status keys, URLs and JSON-encoded descriptions (CTPH-11, CTPH-14, CTPH-15)", func() {
			c := ctpHistNewChain(ctx, "ctphist-decode")
			active := constants.TrailerCommitStatusActivePrefix
			proposed := constants.TrailerCommitStatusProposedPrefix
			activeDescription := "Waiting for hydrator\nsecond line"

			// Commit message trailers (no note) carry JSON-encoded descriptions too.
			first := c.commit("Promote with trailers\n\n"+
				proposed+"msg-gate-phase: success\n"+
				proposed+"msg-gate-description: "+ctpHistJSON(`said "hi"`), "")
			tip := c.commit("Promote with a note", ctpHistJSON(map[string][]string{
				constants.TrailerShaHydratedActive:        {first},
				active + "argocd-health-phase":            {"success"},
				active + "argocd-health-url":              {"https://example.com/check"},
				active + "argocd-health-description":      {ctpHistJSON(activeDescription)},
				proposed + "gate-phase":                   {"pending"},
				proposed + "gate-description":             {`"proposed description"`},
				proposed + "no-deployments-allowed-phase": {"pending"},
				proposed + "empty-desc-phase":             {"success"},
				proposed + "empty-desc-description":       {""},
				proposed + "malformed-desc-phase":         {"failure"},
				proposed + "malformed-desc-description":   {"not-json"},
				proposed + "ftp-link-phase":               {"success"},
				proposed + "ftp-link-url":                 {"ftp://example.com/x"},
				proposed + "multi-value-phase":            {"success", "failure"},
			}))
			key := c.publish()

			Eventually(func(g Gomega) {
				history := ctpHistGetHistory(g, ctx, key)
				g.Expect(history).To(HaveLen(2))
				g.Expect(history[0].Active.Hydrated.Sha).To(Equal(tip))
				g.Expect(history[0].Active.CommitStatuses).To(BeEmpty())
				g.Expect(history[0].Proposed.CommitStatuses).To(ConsistOf(
					promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{Key: "gate", Phase: "pending", Description: "proposed description"},
					promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{Key: "no-deployments-allowed", Phase: "pending"},
					promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{Key: "empty-desc", Phase: "success"},
					promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{Key: "malformed-desc", Phase: "failure"},
					promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{Key: "ftp-link", Phase: "success"},
					promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{Key: "multi-value", Phase: "success"},
				))

				g.Expect(history[1].Active.Hydrated.Sha).To(Equal(first))
				g.Expect(history[1].Active.CommitStatuses).To(Equal([]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{{
					Key: "argocd-health", Phase: "success", Url: "https://example.com/check", Description: activeDescription,
				}}))
				g.Expect(history[1].Proposed.CommitStatuses).To(Equal([]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{{
					Key: "msg-gate", Phase: "success", Description: `said "hi"`,
				}}))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})
})

// ctpHistPolicy is a ChangeTransferPolicy on a new repository (environment/development-next into
// environment/development, auto-merge off) with an empty local working directory gitPath.
type ctpHistPolicy struct {
	ctx     context.Context
	gitRepo *promoterv1alpha1.GitRepository
	gitPath string
	ctpKey  types.NamespacedName
	ctphKey types.NamespacedName
	prKey   types.NamespacedName
}

// ctpHistNewPolicy creates the SCM objects and the ChangeTransferPolicy; mutate (optional) gets the generated base
// name and may change the policy before it is created. Everything is deleted when the scenario ends.
func ctpHistNewPolicy(ctx context.Context, stem string, mutate func(name string, ctp *promoterv1alpha1.ChangeTransferPolicy)) *ctpHistPolicy {
	GinkgoHelper()
	name, scmSecret, scmProvider, gitRepo, _, ctp := changeTransferPolicyResources(ctx, stem, "default")
	ctp.Spec.ProposedBranch = testBranchDevelopmentNext
	ctp.Spec.ActiveBranch = testBranchDevelopment
	ctp.Spec.AutoMerge = ptr.To(false)
	if mutate != nil {
		mutate(name, ctp)
	}

	Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
	Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
	Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
	DeferCleanup(func() {
		_ = k8sClient.Delete(ctx, gitRepo)
		_ = k8sClient.Delete(ctx, scmProvider)
		_ = k8sClient.Delete(ctx, scmSecret)
	})

	Expect(k8sClient.Create(ctx, ctp)).To(Succeed())
	p := &ctpHistPolicy{
		ctx:     ctx,
		gitRepo: gitRepo,
		ctpKey:  types.NamespacedName{Namespace: "default", Name: ctp.Name},
		ctphKey: types.NamespacedName{Namespace: "default", Name: utils.GetChangeTransferPolicyHistoryName(ctp.Name)},
		prKey: types.NamespacedName{
			Namespace: "default",
			Name:      scmTarget.prName(gitRepo, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch),
		},
	}
	DeferCleanup(func() {
		_ = client.IgnoreNotFound(k8sClient.Delete(ctx, &promoterv1alpha1.ChangeTransferPolicy{
			Name: p.ctpKey.Name, Namespace: p.ctpKey.Namespace,
		}))
		_ = client.IgnoreNotFound(k8sClient.Delete(ctx, &promoterv1alpha1.ChangeTransferPolicyHistory{
			Name: p.ctphKey.Name, Namespace: p.ctphKey.Namespace,
		}))
	})

	gitPath, err := os.MkdirTemp("", "*")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = os.RemoveAll(gitPath) })
	p.gitPath = gitPath
	return p
}

func (p *ctpHistPolicy) git(args ...string) string {
	GinkgoHelper()
	return ctpHistGit(p.ctx, p.gitPath, args...)
}

// committerTime is the committer time of sha in the local clone.
func (p *ctpHistPolicy) committerTime(sha string) time.Time {
	GinkgoHelper()
	return ctpHistCommitterTime(p.ctx, p.gitPath, sha)
}

// remoteRef returns the SHA ref points at on the SCM, or "" when it does not exist.
func (p *ctpHistPolicy) remoteRef(ref string) string {
	GinkgoHelper()
	fields := strings.Fields(p.git("ls-remote", "origin", ref))
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

// waitForOpenPRWithTrailers waits until the PullRequest is open on the SCM and its commit message carries the
// trailer block that the policy adds once the PullRequest exists (CTP-49).
func (p *ctpHistPolicy) waitForOpenPRWithTrailers() promoterv1alpha1.PullRequest {
	GinkgoHelper()
	var pr promoterv1alpha1.PullRequest
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(p.ctx, p.prKey, &pr)).To(Succeed())
		g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
		g.Expect(pr.Status.ID).NotTo(BeEmpty())
		g.Expect(pr.Spec.Commit.Message).To(ContainSubstring("\n" + constants.TrailerPullRequestID + ": " + pr.Status.ID + "\n"))
		g.Expect(pr.Spec.MergeSha).NotTo(BeEmpty())
	}, constants.EventuallyTimeout).Should(Succeed())
	return pr
}

// expectPRHeld checks that the PullRequest still exists, Terminating, with the ChangeTransferPolicy finalizer.
func (p *ctpHistPolicy) expectPRHeld() {
	GinkgoHelper()
	var pr promoterv1alpha1.PullRequest
	Expect(k8sClient.Get(p.ctx, p.prKey, &pr)).To(Succeed())
	Expect(pr.DeletionTimestamp).NotTo(BeNil())
	Expect(pr.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
}

// ctpHistNudgeFinalizer is a finalizer only this file adds and removes, to change a Terminating PullRequest's
// finalizer count (pull-request.md PR-80 item 6).
const ctpHistNudgeFinalizer = "promoter.argoproj.io/test-ctphist-nudge"

// ctpHistSetFinalizer adds (before deletion starts) or removes finalizer on the PullRequest at key, with an
// optimistic lock so the promoter's own finalizer changes are never overwritten. It is removed at cleanup.
func ctpHistSetFinalizer(ctx context.Context, key types.NamespacedName, finalizer string, add bool) {
	GinkgoHelper()
	set := func(add bool) {
		Eventually(func(g Gomega) {
			var pr promoterv1alpha1.PullRequest
			err := k8sClient.Get(ctx, key, &pr)
			if k8serrors.IsNotFound(err) {
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			base := pr.DeepCopy()
			has := slices.Contains(pr.Finalizers, finalizer)
			switch {
			case add && !has:
				pr.Finalizers = append(pr.Finalizers, finalizer)
			case !add && has:
				pr.Finalizers = slices.DeleteFunc(pr.Finalizers, func(f string) bool { return f == finalizer })
			default:
				return
			}
			g.Expect(client.IgnoreNotFound(k8sClient.Patch(ctx, &pr,
				client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})))).To(Succeed())
		}, constants.EventuallyTimeout).Should(Succeed())
	}
	set(add)
	if add {
		DeferCleanup(func() { set(false) })
	}
}

// ctpHistChain builds an orphan branch of commits (with optional promotion-history notes) in a local clone of a new
// repository, for a ChangeTransferPolicyHistory to read.
type ctpHistChain struct {
	ctx     context.Context
	gitRepo *promoterv1alpha1.GitRepository
	gitPath string
	branch  string
	notes   bool
}

func ctpHistNewChain(ctx context.Context, stem string) *ctpHistChain {
	GinkgoHelper()
	_, scmSecret, scmProvider, gitRepo, _, _ := changeTransferPolicyResources(ctx, stem, "default")
	Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
	Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
	Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
	DeferCleanup(func() {
		_ = k8sClient.Delete(ctx, gitRepo)
		_ = k8sClient.Delete(ctx, scmProvider)
		_ = k8sClient.Delete(ctx, scmSecret)
	})

	gitPath, err := os.MkdirTemp("", "*")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = os.RemoveAll(gitPath) })

	c := &ctpHistChain{ctx: ctx, gitRepo: gitRepo, gitPath: gitPath, branch: "environment/history-fixture"}
	c.git("clone", testGitRepoCloneURL(gitRepo), ".")
	c.git("config", "user.name", "testuser")
	c.git("config", "user.email", "testemail@test.com")
	c.git("checkout", "--orphan", c.branch)
	c.git("rm", "-rf", "--quiet", "--ignore-unmatch", ".")
	return c
}

func (c *ctpHistChain) git(args ...string) string {
	GinkgoHelper()
	return ctpHistGit(c.ctx, c.gitPath, args...)
}

// commit adds an empty commit with message to the branch and, when note is non-empty, a promotion-history note with
// that exact text. It returns the commit SHA.
func (c *ctpHistChain) commit(message, note string) string {
	GinkgoHelper()
	c.git("commit", "--allow-empty", "-m", message)
	sha := c.git("rev-parse", "HEAD")
	if note != "" {
		c.git("notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m", note, sha)
		c.notes = true
	}
	return sha
}

func (c *ctpHistChain) committerTime(sha string) time.Time {
	GinkgoHelper()
	return ctpHistCommitterTime(c.ctx, c.gitPath, sha)
}

// publish pushes the branch and its notes, then creates a ChangeTransferPolicyHistory for the branch (CTPH-20
// evaluates it on creation) and returns its key.
func (c *ctpHistChain) publish() types.NamespacedName {
	GinkgoHelper()
	refs := []string{"push", "origin", "refs/heads/" + c.branch}
	if c.notes {
		refs = append(refs, git.PromoterHistoryNotesRef)
	}
	c.git(refs...)

	history := &promoterv1alpha1.ChangeTransferPolicyHistory{
		Name:      c.gitRepo.Name + "-history",
		Namespace: "default",
		Spec: promoterv1alpha1.ChangeTransferPolicyHistorySpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: c.gitRepo.Name},
			ActiveBranch:        c.branch,
		},
	}
	Expect(k8sClient.Create(c.ctx, history)).To(Succeed())
	DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(c.ctx, history)) })
	return client.ObjectKeyFromObject(history)
}

// ctpHistCreateCommitStatus creates a CommitStatus for key on sha, deleted when the scenario ends.
func ctpHistCreateCommitStatus(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, name, key, sha string,
	phase promoterv1alpha1.CommitStatusPhase, description string,
) *promoterv1alpha1.CommitStatus {
	GinkgoHelper()
	cs := &promoterv1alpha1.CommitStatus{
		Name:      name,
		Namespace: "default",
		Labels:    map[string]string{promoterv1alpha1.CommitStatusLabel: key},
		Spec: promoterv1alpha1.CommitStatusSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: gitRepo.Name},
			Sha:                 sha,
			Name:                key,
			Description:         description,
			Phase:               phase,
		},
	}
	Expect(k8sClient.Create(ctx, cs)).To(Succeed())
	DeferCleanup(func() {
		err := k8sClient.Delete(ctx, cs)
		if err != nil && !k8serrors.IsNotFound(err) {
			Expect(err).NotTo(HaveOccurred())
		}
	})
	return cs
}

func ctpHistGetHistory(g Gomega, ctx context.Context, key types.NamespacedName) []promoterv1alpha1.History {
	var history promoterv1alpha1.ChangeTransferPolicyHistory
	g.Expect(k8sClient.Get(ctx, key, &history)).To(Succeed())
	return history.Status.History
}

func ctpHistGit(ctx context.Context, dir string, args ...string) string {
	GinkgoHelper()
	out, err := runGitCmd(ctx, dir, args...)
	Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

func ctpHistCommitterTime(ctx context.Context, dir, sha string) time.Time {
	GinkgoHelper()
	t, err := time.Parse(time.RFC3339, ctpHistGit(ctx, dir, "show", "-s", "--format=%cI", sha))
	Expect(err).NotTo(HaveOccurred())
	return t
}

// ctpHistExpectSameInstant checks that value is an RFC 3339 time with seconds and the same instant as want
// (GIT-52 step 3: the merge commit's committer time).
func ctpHistExpectSameInstant(value string, want time.Time) {
	GinkgoHelper()
	got, err := time.Parse(time.RFC3339, value)
	Expect(err).NotTo(HaveOccurred(), "%q is not RFC 3339", value)
	Expect(got).To(BeTemporally("==", want))
}

// ctpHistJSON encodes v as JSON (a promotion-history note for a map, a JSON string literal for a string).
func ctpHistJSON(v any) string {
	GinkgoHelper()
	data, err := json.Marshal(v)
	Expect(err).NotTo(HaveOccurred())
	return string(data)
}

func ctpHistCopyTrailers(in map[string][]string) map[string][]string {
	out := make(map[string][]string, len(in))
	for k, v := range in {
		out[k] = slices.Clone(v)
	}
	return out
}
