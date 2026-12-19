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

// How the ChangeTransferPolicy treats restore commits and RestoreActiveCommits (change-transfer-policy.md
// "Restore handling", CTP-35 to CTP-37, CTP-46, CTP-55 step 3, CTP-74; restore-active-commit.md RAC-40;
// git.md GIT-51, GIT-71). Each scenario writes the active and proposed branches (and promotion-history notes)
// directly in git before it creates the ChangeTransferPolicy, so the first evaluation already sees the state
// under test. "Holds" means CTP-46: no PullRequest is created or changed, observed as the absence of the
// PullRequest once the CTP's status shows the evaluated tips. None of these policies has an owning
// PromotionStrategy, so CTP-36 never adopts a restore tip here.
//
// Ported from the original white-box tests (internal/controller/changetransferpolicy_controller_test.go,
// Describe "skipPullRequestAfterRevert"):
//
//   - "blocks without touching git while a RestoreActiveCommit's restore is still pending"
//     -> "holds the pull request and auto-merge while a RestoreActiveCommit's restore is pending ...".
//     Only the hold is ported. "Without touching git" is not: no rule says the CTP skips git when the gate is
//     pending (CTP-12 brings the clone up to date on every evaluation), and the SCM request log cannot tell the
//     git traffic of one step from another's.
//   - "does not skip when the active tip is an ordinary commit, even if proposed is already contained",
//     "ignores a restore trailer in the status body when the commit itself is not a restore",
//     "skips when the history note marks the active tip as a restore and proposed is contained",
//     "does not skip a restore tip when proposed is not contained in active",
//     "trusts a history note without the restore marker over a commit message and status body that have it",
//     "blocks the blocked dry SHA on a restore tip that lacks Promoter-restore-unblocked-at",
//     "does not block the blocked dry SHA once Promoter-restore-unblocked-at is present",
//     "falls back to commit message trailers when the active tip has no history note"
//     -> entries of the table "holds or opens the pull request depending on the restore state of the active
//     tip". status.active.hydrated.body is computed by the CTP (CTP-21 strips Promoter-restored-from lines), so a
//     client cannot put a restore trailer into it; the black-box form of "a trailer in the status body" is a
//     Promoter-restored-from line in the commit message outside its trailer block (GIT-35). Two entries go
//     beyond the originals: a note that is not valid JSON counts as absent (GIT-51), and
//     Promoter-restore-unblocked-at in the commit trailers alone does not unblock (RAC-40, GIT-71).
//   - "does not block from a RestoreActiveCommit that already has status when the tip is not a restore"
//     -> "does not hold the pull request for a restored RestoreActiveCommit whose blocked dry SHA is proposed
//     once the active tip is not a restore".
//   - "leaves a RestoreActiveCommit whose restore commit is not in the clone",
//     "deletes a RestoreActiveCommit whose restore commit is an ancestor of the active tip"
//     -> "deletes a RestoreActiveCommit whose restore commit is behind the active tip and leaves one whose
//     restore commit the repository does not have". The deletion of a RestoreActiveCommit whose restore is
//     behind a newer restore is also covered by "deletes a RestoreActiveCommit whose restore is behind a newer
//     restore" in changetransferpolicy_controller_test.go; this scenario adds the RestoreSuperseded Event and
//     the not-in-the-repository case. A RestoreActiveCommit's status is only ever written by the
//     RestoreActiveCommit controller from a real restore, so the scenario writes the status itself on objects
//     whose PromotionStrategy does not exist: their evaluation stops at RAC-5 and changes nothing but the
//     Ready condition, while CTP-35 still selects them by name (Terms, "RACs for C").

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
	promoterConditions "github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/conditions"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/utils"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// ctpRestoreUnblockedAt is the Promoter-restore-unblocked-at value the fixtures write (RFC 3339 UTC, GIT-75).
const ctpRestoreUnblockedAt = "2026-01-02T03:04:05Z"

// ctpRestoreHoldWindow is how long a scenario watches for a PullRequest that must not appear or change.
const ctpRestoreHoldWindow = 3 * time.Second

// ctpRestoreFixture is one repository on the SCM server, a clone of it, and the names of the
// ChangeTransferPolicy (for environment/development of PromotionStrategy psName) and its PullRequest.
type ctpRestoreFixture struct {
	ctx     context.Context
	name    string
	psName  string
	gitPath string
	gitRepo *promoterv1alpha1.GitRepository
	ctpKey  types.NamespacedName
	prKey   types.NamespacedName
	// base is the initial tip of the active branch (an empty commit without hydrator.metadata).
	base    string
	commits int
}

func ctpRestoreSetup(stem string) *ctpRestoreFixture {
	GinkgoHelper()
	ctx := context.Background()
	name, scmSecret, scmProvider, gitRepo, _, _ := changeTransferPolicyResources(ctx, stem, "default")
	Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
	Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
	Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
	DeferCleanup(func() {
		_ = k8sClient.Delete(ctx, gitRepo)
		_ = k8sClient.Delete(ctx, scmProvider)
		_ = k8sClient.Delete(ctx, scmSecret)
	})

	gitPath, err := os.MkdirTemp("", "ctp-restore-gate-*")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = os.RemoveAll(gitPath) })

	psName := name + "-ps"
	f := &ctpRestoreFixture{
		ctx:     ctx,
		name:    name,
		psName:  psName,
		gitPath: gitPath,
		gitRepo: gitRepo,
		ctpKey: types.NamespacedName{
			Namespace: "default",
			Name:      utils.ChangeTransferPolicyNameForEnvironment(psName, testBranchDevelopment),
		},
		prKey: types.NamespacedName{
			Namespace: "default",
			Name:      scmTarget.prName(gitRepo, testBranchDevelopmentNext, testBranchDevelopment),
		},
	}
	f.git("clone", testGitRepoCloneURL(gitRepo), ".")
	f.git("config", "user.name", "testuser")
	f.git("config", "user.email", "testemail@test.com")
	f.git("config", "commit.gpgsign", "false")
	f.base = f.git("rev-parse", "origin/"+testBranchDevelopment)
	return f
}

func (f *ctpRestoreFixture) git(args ...string) string {
	GinkgoHelper()
	out, err := runGitCmd(f.ctx, f.gitPath, args...)
	Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

// commit writes a child of parent that changes app.yaml and, when drySha is non-empty, sets hydrator.metadata
// to that dry SHA (otherwise the parent's metadata stays). It returns the new commit's SHA.
func (f *ctpRestoreFixture) commit(parent, drySha, message string) string {
	GinkgoHelper()
	f.git("checkout", "--detach", parent)
	f.commits++
	Expect(os.WriteFile(path.Join(f.gitPath, "app.yaml"), fmt.Appendf(nil, "revision: %d\n", f.commits), 0o644)).To(Succeed())
	if drySha != "" {
		Expect(os.WriteFile(path.Join(f.gitPath, "hydrator.metadata"), fmt.Appendf(nil, `{"drySha":%q}`, drySha), 0o644)).To(Succeed())
	}
	f.git("add", "-A")
	f.git("commit", "-m", message)
	return f.git("rev-parse", "HEAD")
}

// note writes text as the promotion-history note of sha (refs/notes/promoter.history) and pushes it.
func (f *ctpRestoreFixture) note(sha, text string) {
	GinkgoHelper()
	_, err := runGitCmd(f.ctx, f.gitPath, "fetch", "origin", "+"+git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
	if err != nil && !strings.Contains(err.Error(), "couldn't find remote ref") {
		Expect(err).NotTo(HaveOccurred())
	}
	f.git("notes", "--ref="+git.PromoterHistoryNotesRef, "add", "-f", "-m", text, sha)
	f.git("push", "origin", git.PromoterHistoryNotesRef+":"+git.PromoterHistoryNotesRef)
}

// push points branch at sha on the server (forced, as a person rewriting the branch would).
func (f *ctpRestoreFixture) push(branch, sha string) {
	GinkgoHelper()
	f.git("push", "--force", "origin", sha+":refs/heads/"+branch)
}

// createPromotionStrategy creates a PromotionStrategy named psName that the RestoreActiveCommit controller can
// resolve. It does not own the ChangeTransferPolicy (promotionStrategyForRestore).
func (f *ctpRestoreFixture) createPromotionStrategy() {
	GinkgoHelper()
	ps := promotionStrategyForRestore(f.psName, f.gitRepo.Name, testBranchDevelopment)
	Expect(k8sClient.Create(f.ctx, ps)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(f.ctx, ps) })
}

// createCTP creates the ChangeTransferPolicy from environment/development-next to environment/development,
// without an owning PromotionStrategy.
func (f *ctpRestoreFixture) createCTP(autoMerge bool) {
	GinkgoHelper()
	ctp := &promoterv1alpha1.ChangeTransferPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: f.ctpKey.Name, Namespace: f.ctpKey.Namespace},
		Spec: promoterv1alpha1.ChangeTransferPolicySpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: f.gitRepo.Name},
			ProposedBranch:      testBranchDevelopmentNext,
			ActiveBranch:        testBranchDevelopment,
			AutoMerge:           new(autoMerge),
		},
	}
	Expect(k8sClient.Create(f.ctx, ctp)).To(Succeed())
	DeferCleanup(func() {
		deleteRestoreActiveCommitsForPolicy(f.ctx, f.ctpKey.Name, f.ctpKey.Namespace)
		_ = k8sClient.Delete(f.ctx, ctp)
		_ = k8sClient.Delete(f.ctx, &promoterv1alpha1.PullRequest{
			ObjectMeta: metav1.ObjectMeta{Name: f.prKey.Name, Namespace: f.prKey.Namespace},
		})
	})
}

// expectEvaluated waits until an evaluation that saw active and proposed as the branch tips succeeded
// (CTP-19b: with no PullRequest child the Ready condition is True).
func (f *ctpRestoreFixture) expectEvaluated(active, proposed string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var ctp promoterv1alpha1.ChangeTransferPolicy
		g.Expect(k8sClient.Get(f.ctx, f.ctpKey, &ctp)).To(Succeed())
		g.Expect(ctp.Status.Active.Hydrated.Sha).To(Equal(active))
		g.Expect(ctp.Status.Proposed.Hydrated.Sha).To(Equal(proposed))
		ready := meta.FindStatusCondition(ctp.Status.Conditions, string(promoterConditions.Ready))
		g.Expect(ready).NotTo(BeNil())
		g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(ready.ObservedGeneration).To(Equal(ctp.Generation))
	}, constants.EventuallyTimeout).Should(Succeed())
}

// expectNoPullRequest checks that the CTP keeps holding its PullRequest (CTP-46).
func (f *ctpRestoreFixture) expectNoPullRequest() {
	GinkgoHelper()
	Consistently(func(g Gomega) {
		err := k8sClient.Get(f.ctx, f.prKey, &promoterv1alpha1.PullRequest{})
		g.Expect(errors.IsNotFound(err)).To(BeTrue(), "the ChangeTransferPolicy created PullRequest %s", f.prKey.Name)
	}, ctpRestoreHoldWindow, 100*time.Millisecond).Should(Succeed())
}

// expectPullRequest waits for the CTP's PullRequest to propose mergeSha (CTP-50).
func (f *ctpRestoreFixture) expectPullRequest(mergeSha string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var pr promoterv1alpha1.PullRequest
		g.Expect(k8sClient.Get(f.ctx, f.prKey, &pr)).To(Succeed())
		g.Expect(pr.Spec.SourceBranch).To(Equal(testBranchDevelopmentNext))
		g.Expect(pr.Spec.TargetBranch).To(Equal(testBranchDevelopment))
		g.Expect(pr.Spec.MergeSha).To(Equal(mergeSha))
	}, constants.EventuallyTimeout).Should(Succeed())
}

// expectMerged waits until the CTP auto-merged its PullRequest and the active branch carries activeDry (CTP-55).
func (f *ctpRestoreFixture) expectMerged(activeDry string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var ctp promoterv1alpha1.ChangeTransferPolicy
		g.Expect(k8sClient.Get(f.ctx, f.ctpKey, &ctp)).To(Succeed())
		g.Expect(ctp.Status.PullRequest).NotTo(BeNil())
		g.Expect(ctp.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged))
		g.Expect(ctp.Status.Active.Dry.Sha).To(Equal(activeDry))
	}, constants.EventuallyTimeout).Should(Succeed())
}

// restoreActiveCommit returns a RestoreActiveCommit for the fixture's ChangeTransferPolicy that restores sha.
func (f *ctpRestoreFixture) restoreActiveCommit(name, sha string) *promoterv1alpha1.RestoreActiveCommit {
	return &promoterv1alpha1.RestoreActiveCommit{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.ctpKey.Namespace},
		Spec: promoterv1alpha1.RestoreActiveCommitSpec{
			PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: f.psName},
			Branch:               testBranchDevelopment,
			Sha:                  sha,
		},
	}
}

// createRestoreActiveCommit creates rac and deletes it at the end of the spec.
func (f *ctpRestoreFixture) createRestoreActiveCommit(rac *promoterv1alpha1.RestoreActiveCommit) types.NamespacedName {
	GinkgoHelper()
	Expect(k8sClient.Create(f.ctx, rac)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(f.ctx, rac) })
	return types.NamespacedName{Name: rac.Name, Namespace: rac.Namespace}
}

// ctpRestoreFakeSha returns a random 40-character hex string, used as a dry SHA or as a commit SHA that the
// repository does not have.
func ctpRestoreFakeSha() string {
	GinkgoHelper()
	b := make([]byte, 20)
	_, err := rand.Read(b)
	Expect(err).NotTo(HaveOccurred())
	return hex.EncodeToString(b)
}

// ctpRestoreHistoryNote is a promotion-history note (GIT-50) with the given trailers.
func ctpRestoreHistoryNote(trailers map[string]string) string {
	keys := make([]string, 0, len(trailers))
	for k := range trailers {
		keys = append(keys, k)
	}
	slices.Sort(keys) // GIT-50 sorts keys; readers do not depend on it, but keep the fixture canonical.
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%q:[%q]", k, trailers[k]))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// ctpRestoreTipMessage is how the active tip's commit message marks (or does not mark) a restore.
type ctpRestoreTipMessage int

const (
	// ctpRestoreMessageOrdinary has no trailers.
	ctpRestoreMessageOrdinary ctpRestoreTipMessage = iota
	// ctpRestoreMessageMentionsMarker has a Promoter-restored-from line that is not in the trailer block (GIT-35).
	ctpRestoreMessageMentionsMarker
	// ctpRestoreMessageMarker has the trailer Promoter-restored-from (GIT-70's restore message).
	ctpRestoreMessageMarker
	// ctpRestoreMessageMarkerUnblocked has the trailers Promoter-restored-from and Promoter-restore-unblocked-at.
	ctpRestoreMessageMarkerUnblocked
)

func (m ctpRestoreTipMessage) text(restoredFrom string) string {
	restore := fmt.Sprintf("Restore %s to %s\n\n%s: %s\n", testBranchDevelopment, restoredFrom[:7], constants.TrailerRestoredFrom, restoredFrom)
	switch m {
	case ctpRestoreMessageMentionsMarker:
		return fmt.Sprintf("Deploy app\n\n%s: %s\n\nRolled forward after review.\n", constants.TrailerRestoredFrom, restoredFrom)
	case ctpRestoreMessageMarker:
		return restore
	case ctpRestoreMessageMarkerUnblocked:
		return restore + constants.TrailerRestoreUnblockedAt + ": " + ctpRestoreUnblockedAt + "\n"
	default:
		return "Deploy app\n"
	}
}

// ctpRestoreTipNote is the active tip's promotion-history note.
type ctpRestoreTipNote int

const (
	// ctpRestoreNoteNone writes no note.
	ctpRestoreNoteNone ctpRestoreTipNote = iota
	// ctpRestoreNoteMarker has Promoter-restored-from.
	ctpRestoreNoteMarker
	// ctpRestoreNoteMarkerUnblocked has Promoter-restored-from and Promoter-restore-unblocked-at.
	ctpRestoreNoteMarkerUnblocked
	// ctpRestoreNoteWithoutMarker is a valid note of an ordinary promotion (no Promoter-restored-from).
	ctpRestoreNoteWithoutMarker
	// ctpRestoreNoteInvalid is not valid JSON, so it counts as absent (GIT-51).
	ctpRestoreNoteInvalid
)

func (n ctpRestoreTipNote) text(restoredFrom string) string {
	switch n {
	case ctpRestoreNoteMarker:
		return ctpRestoreHistoryNote(map[string]string{constants.TrailerRestoredFrom: restoredFrom})
	case ctpRestoreNoteMarkerUnblocked:
		return ctpRestoreHistoryNote(map[string]string{
			constants.TrailerRestoredFrom:       restoredFrom,
			constants.TrailerRestoreUnblockedAt: ctpRestoreUnblockedAt,
		})
	case ctpRestoreNoteWithoutMarker:
		return ctpRestoreHistoryNote(map[string]string{constants.TrailerPullRequestID: "1"})
	case ctpRestoreNoteInvalid:
		return "this note is not JSON"
	default:
		return ""
	}
}

// ctpRestoreProposed is where the proposed branch points relative to the active tip T, whose first parent's
// hydrator.metadata names the blocked dry SHA (RAC-40).
type ctpRestoreProposed int

const (
	// ctpRestoreProposedContained is the grandparent of T, with its own dry SHA (neither T's nor the blocked one).
	ctpRestoreProposedContained ctpRestoreProposed = iota
	// ctpRestoreProposedBlockedDry is a child of T whose dry SHA is T's blocked dry SHA.
	ctpRestoreProposedBlockedDry
	// ctpRestoreProposedNewDry is a child of T with a new dry SHA.
	ctpRestoreProposedNewDry
)

// ctpRestoreOutcome is what the CTP does with the pull request.
type ctpRestoreOutcome int

const (
	// ctpRestoreHeld: no PullRequest is created (CTP-46).
	ctpRestoreHeld ctpRestoreOutcome = iota
	// ctpRestoreOpened: a PullRequest is created for the proposed tip (auto-merge off).
	ctpRestoreOpened
	// ctpRestoreOpenedNotMerged: a PullRequest is created and stays open although auto-merge is on (CTP-55 step 3).
	ctpRestoreOpenedNotMerged
	// ctpRestoreMerged: a PullRequest is created and auto-merged (auto-merge on).
	ctpRestoreMerged
)

type ctpRestoreTipCase struct {
	message   ctpRestoreTipMessage
	note      ctpRestoreTipNote
	proposed  ctpRestoreProposed
	autoMerge bool
	outcome   ctpRestoreOutcome
}

var _ = Describe("ChangeTransferPolicy restore gate", func() {
	DescribeTable("holds or opens the pull request depending on the restore state of the active tip (CTP-46, CTP-55, RAC-40, GIT-51, GIT-71)",
		func(tc ctpRestoreTipCase) {
			f := ctpRestoreSetup("ctp-restore-tip")

			By("Writing the active branch B1 -> B2 -> T, where T's restore state is under test")
			grandparentDry, blockedDry, tipDry := ctpRestoreFakeSha(), ctpRestoreFakeSha(), ctpRestoreFakeSha()
			b1 := f.commit(f.base, grandparentDry, "hydrate B1")
			b2 := f.commit(b1, blockedDry, "hydrate B2")
			tip := f.commit(b2, tipDry, tc.message.text(b1))
			if text := tc.note.text(b1); text != "" {
				f.note(tip, text)
			}

			proposed, proposedDry := b1, grandparentDry
			switch tc.proposed {
			case ctpRestoreProposedBlockedDry:
				proposedDry = blockedDry
				proposed = f.commit(tip, proposedDry, "re-propose the blocked dry SHA")
			case ctpRestoreProposedNewDry:
				proposedDry = ctpRestoreFakeSha()
				proposed = f.commit(tip, proposedDry, "propose a new dry SHA")
			case ctpRestoreProposedContained:
			}
			f.push(testBranchDevelopment, tip)
			f.push(testBranchDevelopmentNext, proposed)

			f.createCTP(tc.autoMerge)

			switch tc.outcome {
			case ctpRestoreHeld:
				By("Holding the pull request")
				f.expectEvaluated(tip, proposed)
				f.expectNoPullRequest()
			case ctpRestoreOpened:
				By("Opening a pull request for the proposed tip")
				f.expectPullRequest(proposed)
			case ctpRestoreOpenedNotMerged:
				By("Opening a pull request for the proposed tip without auto-merging it")
				f.expectPullRequest(proposed)
				Eventually(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(f.ctx, f.prKey, &pr)).To(Succeed())
					g.Expect(pr.Status.ID).NotTo(BeEmpty())
					g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
				}, constants.EventuallyTimeout).Should(Succeed())
				Consistently(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(f.ctx, f.prKey, &pr)).To(Succeed())
					g.Expect(pr.Spec.State).To(Equal(promoterv1alpha1.PullRequestOpen))
					var ctp promoterv1alpha1.ChangeTransferPolicy
					g.Expect(k8sClient.Get(f.ctx, f.ctpKey, &ctp)).To(Succeed())
					g.Expect(ctp.Status.Active.Hydrated.Sha).To(Equal(tip))
				}, ctpRestoreHoldWindow, 100*time.Millisecond).Should(Succeed())
			case ctpRestoreMerged:
				By("Opening and auto-merging a pull request for the proposed tip")
				f.expectMerged(proposedDry)
			}
		},
		Entry("opens one when the active tip is an ordinary commit, even though proposed is contained in active",
			ctpRestoreTipCase{message: ctpRestoreMessageOrdinary, note: ctpRestoreNoteNone, proposed: ctpRestoreProposedContained, outcome: ctpRestoreOpened}),
		Entry("opens one when the active tip's message has Promoter-restored-from outside its trailers (GIT-35), proposed contained",
			ctpRestoreTipCase{message: ctpRestoreMessageMentionsMarker, note: ctpRestoreNoteNone, proposed: ctpRestoreProposedContained, outcome: ctpRestoreOpened}),
		Entry("holds it when the history note marks the active tip as a restore and proposed is contained",
			ctpRestoreTipCase{message: ctpRestoreMessageOrdinary, note: ctpRestoreNoteMarker, proposed: ctpRestoreProposedContained, outcome: ctpRestoreHeld}),
		Entry("holds it when the active tip has no history note and its trailers mark a restore, proposed contained",
			ctpRestoreTipCase{message: ctpRestoreMessageMarker, note: ctpRestoreNoteNone, proposed: ctpRestoreProposedContained, outcome: ctpRestoreHeld}),
		Entry("holds it when the active tip's note is not valid JSON and its trailers mark a restore, proposed contained",
			ctpRestoreTipCase{message: ctpRestoreMessageMarker, note: ctpRestoreNoteInvalid, proposed: ctpRestoreProposedContained, outcome: ctpRestoreHeld}),
		Entry("opens one when the active tip's history note lacks the marker its trailers have, proposed contained",
			ctpRestoreTipCase{message: ctpRestoreMessageMarker, note: ctpRestoreNoteWithoutMarker, proposed: ctpRestoreProposedContained, outcome: ctpRestoreOpened}),
		Entry("opens one but does not auto-merge it for a restore tip when proposed is not contained and has a new dry SHA",
			ctpRestoreTipCase{message: ctpRestoreMessageOrdinary, note: ctpRestoreNoteMarker, proposed: ctpRestoreProposedNewDry, autoMerge: true, outcome: ctpRestoreOpenedNotMerged}),
		Entry("holds it when proposed is the blocked dry SHA of a restore tip without Promoter-restore-unblocked-at",
			ctpRestoreTipCase{message: ctpRestoreMessageOrdinary, note: ctpRestoreNoteMarker, proposed: ctpRestoreProposedBlockedDry, outcome: ctpRestoreHeld}),
		Entry("holds it when proposed is the blocked dry SHA and Promoter-restore-unblocked-at is only in the commit trailers",
			ctpRestoreTipCase{message: ctpRestoreMessageMarkerUnblocked, note: ctpRestoreNoteNone, proposed: ctpRestoreProposedBlockedDry, outcome: ctpRestoreHeld}),
		Entry("opens and auto-merges one for the blocked dry SHA once the restore tip's note has Promoter-restore-unblocked-at",
			ctpRestoreTipCase{message: ctpRestoreMessageOrdinary, note: ctpRestoreNoteMarkerUnblocked, proposed: ctpRestoreProposedBlockedDry, autoMerge: true, outcome: ctpRestoreMerged}),
	)

	It("holds the pull request and auto-merge while a RestoreActiveCommit's restore is pending, and releases them once it is deleted (CTP-37, CTP-46, CTP-55, CTP-74)", func() {
		f := ctpRestoreSetup("ctp-restore-pending")
		activeDry, proposedDry := ctpRestoreFakeSha(), ctpRestoreFakeSha()
		active := f.commit(f.base, activeDry, "hydrate the active dry SHA")
		proposed := f.commit(active, proposedDry, "hydrate the proposed dry SHA")
		f.push(testBranchDevelopment, active)
		f.push(testBranchDevelopmentNext, proposed)

		By("Creating a RestoreActiveCommit whose restore keeps failing: its sha is not in the repository (GIT-70 step 1)")
		f.createPromotionStrategy()
		racKey := f.createRestoreActiveCommit(f.restoreActiveCommit(f.name+"-pending", ctpRestoreFakeSha()))

		f.createCTP(true)
		f.expectEvaluated(active, proposed)

		By("Holding the pull request while the restore is pending (status.restoredFrom is not spec.sha)")
		Consistently(func(g Gomega) {
			err := k8sClient.Get(f.ctx, f.prKey, &promoterv1alpha1.PullRequest{})
			g.Expect(errors.IsNotFound(err)).To(BeTrue(), "the ChangeTransferPolicy created PullRequest %s", f.prKey.Name)
			var rac promoterv1alpha1.RestoreActiveCommit
			g.Expect(k8sClient.Get(f.ctx, racKey, &rac)).To(Succeed())
			g.Expect(rac.Status.RestoredFrom).NotTo(Equal(rac.Spec.Sha))
		}, ctpRestoreHoldWindow, 100*time.Millisecond).Should(Succeed())

		By("Deleting the RestoreActiveCommit, which releases the pull request and auto-merge")
		Expect(k8sClient.Delete(f.ctx, &promoterv1alpha1.RestoreActiveCommit{
			ObjectMeta: metav1.ObjectMeta{Name: racKey.Name, Namespace: racKey.Namespace},
		})).To(Succeed())
		f.expectMerged(proposedDry)
	})

	It("does not hold the pull request for a restored RestoreActiveCommit whose blocked dry SHA is proposed once the active tip is not a restore (CTP-37, CTP-46)", func() {
		f := ctpRestoreSetup("ctp-restore-not-tip")
		olderDry, blockedDry := ctpRestoreFakeSha(), ctpRestoreFakeSha()
		older := f.commit(f.base, olderDry, "hydrate the older dry SHA")
		current := f.commit(older, blockedDry, "hydrate the current dry SHA")
		f.push(testBranchDevelopment, current)
		f.push(testBranchDevelopmentNext, current)

		f.createPromotionStrategy()
		f.createCTP(false)
		f.expectEvaluated(current, current)

		By("Restoring the active branch to the older commit")
		racKey := f.createRestoreActiveCommit(f.restoreActiveCommit(f.name+"-restore", older))
		var restoreSha string
		Eventually(func(g Gomega) {
			var rac promoterv1alpha1.RestoreActiveCommit
			g.Expect(k8sClient.Get(f.ctx, racKey, &rac)).To(Succeed())
			g.Expect(rac.Status.RestoredFrom).To(Equal(older))
			g.Expect(rac.Status.BlockedDrySha).To(Equal(blockedDry))
			g.Expect(rac.Status.ActiveSha).NotTo(BeEmpty())
			g.Expect(rac.Status.ActiveSha).NotTo(Equal(current))
			restoreSha = rac.Status.ActiveSha
		}, constants.EventuallyTimeout).Should(Succeed())
		f.expectEvaluated(restoreSha, current)

		By("Rewriting the active branch by hand to an ordinary commit that is not a descendant of the restore commit")
		manual := f.commit(current, olderDry, "Roll back by hand\n")
		f.push(testBranchDevelopment, manual)

		By("Opening a pull request for the blocked dry SHA: the gate is the active tip's restore state, not the RestoreActiveCommit's status")
		f.expectPullRequest(current)
		// The PullRequest is written before the evaluation's status (CTP-50 comes before CTP-19b), so the status
		// may still be catching up.
		Eventually(func(g Gomega) {
			var ctp promoterv1alpha1.ChangeTransferPolicy
			g.Expect(k8sClient.Get(f.ctx, f.ctpKey, &ctp)).To(Succeed())
			g.Expect(ctp.Status.Active.Hydrated.Sha).To(Equal(manual))
			g.Expect(ctp.Status.Proposed.Dry.Sha).To(Equal(blockedDry))
		}, constants.EventuallyTimeout).Should(Succeed())
		var rac promoterv1alpha1.RestoreActiveCommit
		Expect(k8sClient.Get(f.ctx, racKey, &rac)).To(Succeed())
		Expect(rac.DeletionTimestamp).To(BeNil())
		Expect(rac.Status.RestoredFrom).To(Equal(rac.Spec.Sha))
		Expect(rac.Status.BlockedDrySha).To(Equal(blockedDry))
	})

	It("deletes a RestoreActiveCommit whose restore commit is behind the active tip and leaves one whose restore commit the repository does not have (CTP-35)", func() {
		f := ctpRestoreSetup("ctp-restore-superseded")
		parentDry, tipDry, proposedDry := ctpRestoreFakeSha(), ctpRestoreFakeSha(), ctpRestoreFakeSha()
		parent := f.commit(f.base, parentDry, "hydrate the parent")
		tip := f.commit(parent, tipDry, "hydrate the active tip")
		proposed := f.commit(tip, proposedDry, "hydrate the proposed dry SHA")
		f.push(testBranchDevelopment, tip)
		f.push(testBranchDevelopmentNext, proposed)

		By("Creating two restored RestoreActiveCommits for the policy, one behind the tip and one naming a commit the repository does not have")
		missing := ctpRestoreFakeSha()
		behindKey := f.createRestoreActiveCommit(f.restoreActiveCommit(f.name+"-behind", ctpRestoreFakeSha()))
		missingKey := f.createRestoreActiveCommit(f.restoreActiveCommit(f.name+"-missing", ctpRestoreFakeSha()))
		ctpRestoreWriteRestoredStatus(f.ctx, missingKey, missing)
		ctpRestoreWriteRestoredStatus(f.ctx, behindKey, parent)

		f.createCTP(false)

		By("Deleting the RestoreActiveCommit whose restore commit is a strict ancestor of the active tip")
		Eventually(func(g Gomega) {
			var rac promoterv1alpha1.RestoreActiveCommit
			err := k8sClient.Get(f.ctx, behindKey, &rac)
			if !errors.IsNotFound(err) {
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(rac.DeletionTimestamp).NotTo(BeNil(), "RestoreActiveCommit %s was not deleted", behindKey.Name)
			}
			var eventList v1.EventList
			g.Expect(k8sClient.List(f.ctx, &eventList, ctrlclient.InNamespace(f.ctpKey.Namespace))).To(Succeed())
			expectEventEmitted(g, hasEventWithReasonAndMessage(eventList, f.ctpKey.Name, constants.RestoreSupersededReason,
				fmt.Sprintf(constants.RestoreSupersededMessage, behindKey.Name, parent, tip)))
		}, constants.EventuallyTimeout).Should(Succeed())

		By("Going on to open the pull request: the missing commit neither fails the evaluation nor holds anything")
		f.expectPullRequest(proposed)

		By("Leaving the RestoreActiveCommit whose restore commit is not in the repository")
		Consistently(func(g Gomega) {
			var rac promoterv1alpha1.RestoreActiveCommit
			g.Expect(k8sClient.Get(f.ctx, missingKey, &rac)).To(Succeed())
			g.Expect(rac.DeletionTimestamp).To(BeNil())
			g.Expect(rac.Status.ActiveSha).To(Equal(missing))
		}, ctpRestoreHoldWindow, 100*time.Millisecond).Should(Succeed())
	})
})

// ctpRestoreWriteRestoredStatus marks the RestoreActiveCommit at key as restored (status.restoredFrom =
// spec.sha) with status.activeSha = activeSha, through the status subresource. It first waits for the
// RestoreActiveCommit controller's first evaluation (finalizer and Ready condition, RAC-2 and RAC-9), which for
// these objects fails at RAC-5 because their PromotionStrategy does not exist; such evaluations change nothing
// in the status but the Ready condition.
func ctpRestoreWriteRestoredStatus(ctx context.Context, key types.NamespacedName, activeSha string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var rac promoterv1alpha1.RestoreActiveCommit
		g.Expect(k8sClient.Get(ctx, key, &rac)).To(Succeed())
		g.Expect(rac.Finalizers).To(ContainElement(promoterv1alpha1.RestoreActiveCommitFinalizer))
		g.Expect(meta.FindStatusCondition(rac.Status.Conditions, string(promoterConditions.Ready))).NotTo(BeNil())
		if rac.Status.RestoredFrom != rac.Spec.Sha || rac.Status.ActiveSha != activeSha {
			rac.Status.RestoredFrom = rac.Spec.Sha
			rac.Status.ActiveSha = activeSha
			g.Expect(k8sClient.Status().Update(ctx, &rac)).To(Succeed())
		}
		g.Expect(k8sClient.Get(ctx, key, &rac)).To(Succeed())
		g.Expect(rac.Status.RestoredFrom).To(Equal(rac.Spec.Sha))
		g.Expect(rac.Status.ActiveSha).To(Equal(activeSha))
	}, constants.EventuallyTimeout).Should(Succeed())
}
