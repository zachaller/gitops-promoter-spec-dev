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

// Black-box scenarios for the PromotionStrategy's out-of-sync nudges (promotion-strategy.md PS-50,
// change-transfer-policy.md CTP-75).
//
// A nudge is an evaluation of a ChangeTransferPolicy that does not change it, so a scenario observes it through
// something only a CTP evaluation can pick up: a hydrator note added to, or removed from, the proposed tip on the
// SCM server. A notes push triggers no evaluation of any CTP (git.md GIT-43; the SCM server's push webhook for the
// notes ref carries a "before" SHA that is no CTP's hydrated SHA, webhook-receiver.md WH-20), and the CTP, PS and
// DSCS requeue durations are 5 minutes, so a CTP that reports the changed note within the Eventually was nudged.
//
// Each scenario builds the repository before the PromotionStrategy exists. Every environment's active branch is one
// orphan commit with hydrator.metadata {drySha} and a fixed committer time (the CTP's hydrated commitTime, which
// picks the PS-50 target), and its proposed branch is that same commit, so no PullRequest is opened and nothing
// else re-evaluates the CTPs. Optionally the commit has a hydrator note (GIT-40 to GIT-42), which sets
// status.proposed.note.drySha. Commits are orphans, so removing a tip's note leaves no note for the first-parent
// walk of GIT-42 to find.
//
// Removing or re-adding a note whose drySha equals the metadata file's drySha leaves the CTP's effective dry SHA
// unchanged, so it keeps the CTP's (effective dry SHA, target) pair: repeating it shows that the nudges continue
// while the same pair persists (PS-50 step 4). Each such wait uses constants.EventuallyTimeout, well above the
// 15 seconds PS-50 allows between nudges and well below the 5-minute requeue.
//
// Not ported from the original white-box tests (Context "Enqueue decisions and rate limiting for
// enqueueOutOfSyncCTPs"), because no outside client can check them:
//   - "should not enqueue a single-environment strategy", "should stay silent when every environment's note
//     already agrees", "should not enqueue noteless environments before detecting note-based hydration", "should
//     track note-based hydration independently per PromotionStrategy" and "should cancel pending retries when the
//     CTP converges with the target": each checks that an in-sync CTP is NOT evaluated. PS-50 only requires
//     out-of-sync CTPs to be evaluated; CTP-76 and PS-72 let a program evaluate more often, so the absence of an
//     evaluation is not a requirement. The single-environment case has a positive counterpart in PS-50 (a
//     note-based PS whose only CTP has no note), checked below.
//   - The rate-limit halves of "should keep retrying an unchanged disagreement until it converges", "should
//     re-arm when the disagreement changes and auto-chain retries for the new disagreement", "should track
//     disagreements per CTP independently" and "should rate limit one CTP while allowing a fresh CTP through" (no
//     second immediate enqueue inside the window, one retry chain per CTP, the deferred first nudge of a changed
//     pair): PS-50 step 5 is a SHOULD NOT, and the retry timers are internal bookkeeping. Their positive halves
//     (each out-of-sync CTP is nudged, the nudges continue while the pair persists and after it changes) are
//     checked below.
//
// "should enqueue a noteless environment after detecting a note-based hydrator" is already checked by "should
// enqueue a noteless sibling CTP after another environment records the note" in
// promotionstrategy_controller_test.go.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/git"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/utils"
)

// Full-length fake dry SHAs. psSyncDryFile is every environment's hydrator.metadata drySha unless a scenario says
// otherwise; the others only ever appear in notes or as another environment's file SHA.
var (
	psSyncDryFile  = strings.Repeat("d4", 20)
	psSyncDryNote  = strings.Repeat("e5", 20)
	psSyncDryNote2 = strings.Repeat("f6", 20)
	psSyncDryOther = strings.Repeat("a7", 20)

	// Committer times of the environments' commits. PS-50 step 2 takes the target from the CTP with the latest
	// status.proposed.hydrated.commitTime.
	psSyncTimeOld = time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)
	psSyncTimeNew = time.Date(2024, time.June, 1, 0, 0, 0, 0, time.UTC)
)

// psSyncEnv is one environment of a scenario.
type psSyncEnv struct {
	branch string
	// fileDry is the drySha of the commit's hydrator.metadata.
	fileDry string
	// noteDry, when non-empty, is the drySha of a hydrator note on the commit.
	noteDry string
	// commitTime is the commit's committer time.
	commitTime time.Time
}

// psSyncFixture is a running scenario.
type psSyncFixture struct {
	ctx     context.Context
	gitPath string
	ps      *promoterv1alpha1.PromotionStrategy
	tip     map[string]string
}

// psSyncNewFixture pushes one commit per environment (active and proposed branch both at it, with its note), then
// creates the SCM objects, the ordering gate and a PromotionStrategy with auto-merge off, and waits until every CTP
// reports its commit, dry SHA and note. Everything is deleted when the scenario ends.
func psSyncNewFixture(ctx context.Context, envs []psSyncEnv) *psSyncFixture {
	GinkgoHelper()
	name, scmSecret, scmProvider, gitRepo, _, _, ps := promotionStrategyResource(ctx, "ps-sync", "default")

	gitPath, err := os.MkdirTemp("", "*")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = os.RemoveAll(gitPath) })

	f := &psSyncFixture{ctx: ctx, gitPath: gitPath, tip: map[string]string{}}
	f.git("clone", testGitRepoCloneURL(gitRepo), ".")
	f.git("config", "user.name", "testuser")
	f.git("config", "user.email", "testemail@test.com")

	notes := false
	var refspecs []string
	for _, env := range envs {
		f.git("checkout", "--orphan", "wip-"+env.branch)
		f.git("rm", "-rf", "--quiet", "--ignore-unmatch", ".")
		content := fmt.Sprintf(`{"drySha": %q, "date": %q}`, env.fileDry, psSyncTimeOld.Format(time.RFC3339))
		Expect(os.WriteFile(path.Join(gitPath, "hydrator.metadata"), []byte(content), 0o600)).To(Succeed())
		f.git("add", "hydrator.metadata")
		// The PS name in the message keeps the commit unique across scenarios, so the webhook lookup of
		// enqueueCTP (WH-20) finds only this scenario's CTP.
		f.gitAt(env.commitTime, "commit", "-m", "hydrate "+env.branch+" for "+name)
		f.tip[env.branch] = strings.TrimSpace(f.git("rev-parse", "HEAD"))
		f.git("branch", "-f", env.branch, f.tip[env.branch])
		f.git("branch", "-f", env.branch+"-next", f.tip[env.branch])
		if env.noteDry != "" {
			f.addNote(env.branch, env.noteDry)
			notes = true
		}
		refspecs = append(refspecs, "refs/heads/"+env.branch, "refs/heads/"+env.branch+"-next")
	}
	if notes {
		refspecs = append(refspecs, git.HydratorNotesRef)
	}
	f.git(append([]string{"push", "origin"}, refspecs...)...)

	Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
	Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
	Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
	DeferCleanup(func() {
		_ = k8sClient.Delete(ctx, gitRepo)
		_ = k8sClient.Delete(ctx, scmProvider)
		_ = k8sClient.Delete(ctx, scmSecret)
	})

	dscs := &promoterv1alpha1.DependentsSuccessfulCommitStatus{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: promoterv1alpha1.DependentsSuccessfulCommitStatusSpec{
			PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
			Key:                  promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
		},
	}
	Expect(k8sClient.Create(ctx, dscs)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(ctx, dscs) })

	ps.Spec.ActiveCommitStatuses = nil
	ps.Spec.ProposedCommitStatuses = nil
	ps.Spec.Environments = nil
	for _, env := range envs {
		ps.Spec.Environments = append(ps.Spec.Environments, promoterv1alpha1.Environment{
			Branch:    env.branch,
			AutoMerge: ptr.To(false),
		})
	}
	f.ps = ps
	Expect(k8sClient.Create(ctx, ps)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })

	for _, env := range envs {
		f.expectNote(env.branch, env.noteDry, "the CTP's first evaluation (CTP-70) reports the commit's note")
		Eventually(func(g Gomega) {
			ctp := f.ctp(g, env.branch)
			g.Expect(ctp.Status.Proposed.Dry.Sha).To(Equal(env.fileDry))
			g.Expect(ctp.Status.Proposed.Hydrated.CommitTime.Time).To(BeTemporally("==", env.commitTime))
		}, constants.EventuallyTimeout).Should(Succeed())
	}
	return f
}

func (f *psSyncFixture) git(args ...string) string {
	GinkgoHelper()
	out, err := runGitCmd(f.ctx, f.gitPath, args...)
	Expect(err).NotTo(HaveOccurred())
	return out
}

// gitAt runs a local git command (no network) with author and committer time t.
func (f *psSyncFixture) gitAt(t time.Time, args ...string) {
	GinkgoHelper()
	cmd := exec.CommandContext(f.ctx, "git", args...)
	cmd.Dir = f.gitPath
	stamp := t.UTC().Format(time.RFC3339)
	cmd.Env = []string{"GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_DATE=" + stamp, "GIT_COMMITTER_DATE=" + stamp}
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), string(out))
}

// addNote sets the hydrator note of branch's commit in the local clone (pushNotes publishes it).
func (f *psSyncFixture) addNote(branch, dry string) {
	GinkgoHelper()
	f.git("notes", "--ref="+git.HydratorNotesRef, "add", "-f", "-m", fmt.Sprintf(`{"drySha": %q}`, dry), f.tip[branch])
}

// removeNote removes the hydrator note of branch's commit in the local clone (pushNotes publishes it).
func (f *psSyncFixture) removeNote(branch string) {
	GinkgoHelper()
	f.git("notes", "--ref="+git.HydratorNotesRef, "remove", f.tip[branch])
}

// pushNotes pushes the hydrator notes ref. Only this clone writes it (the controller never does, GIT-40), so the
// push is a fast-forward. It triggers no evaluation of any CTP (GIT-43).
func (f *psSyncFixture) pushNotes() {
	GinkgoHelper()
	f.git("push", "origin", git.HydratorNotesRef)
}

func (f *psSyncFixture) ctpName(branch string) string {
	return utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName(f.ps.Name, branch))
}

func (f *psSyncFixture) ctp(g Gomega, branch string) *promoterv1alpha1.ChangeTransferPolicy {
	ctp := &promoterv1alpha1.ChangeTransferPolicy{}
	g.Expect(k8sClient.Get(f.ctx, client.ObjectKey{Namespace: f.ps.Namespace, Name: f.ctpName(branch)}, ctp)).To(Succeed())
	return ctp
}

// expectNote waits until branch's CTP reports its commit with status.proposed.note.drySha = dry (no note when dry
// is empty), CTP-21.
func (f *psSyncFixture) expectNote(branch, dry, why string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		ctp := f.ctp(g, branch)
		g.Expect(ctp.Status.Proposed.Hydrated.Sha).To(Equal(f.tip[branch]))
		if dry == "" {
			if ctp.Status.Proposed.Note != nil {
				g.Expect(ctp.Status.Proposed.Note.DrySha).To(BeEmpty(), "%s: note", branch)
			}
			return
		}
		g.Expect(ctp.Status.Proposed.Note).NotTo(BeNil(), "%s: note", branch)
		g.Expect(ctp.Status.Proposed.Note.DrySha).To(Equal(dry), "%s: note", branch)
	}, constants.EventuallyTimeout, 250*time.Millisecond).Should(Succeed(), "%s: %s", branch, why)
}

// expectPSNote waits until the PromotionStrategy's status entry for branch shows the note dry (PS-30). PS-50 runs in
// the same evaluation that writes this status (PS-8, PS-9), so the PS has then compared the CTPs in that state.
func (f *psSyncFixture) expectPSNote(branch, dry string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		ps := &promoterv1alpha1.PromotionStrategy{}
		g.Expect(k8sClient.Get(f.ctx, client.ObjectKeyFromObject(f.ps), ps)).To(Succeed())
		var env *promoterv1alpha1.EnvironmentStatus
		for i := range ps.Status.Environments {
			if ps.Status.Environments[i].Branch == branch {
				env = &ps.Status.Environments[i]
			}
		}
		g.Expect(env).NotTo(BeNil(), "status.environments has no entry for %q", branch)
		g.Expect(env.Proposed.Hydrated.Sha).To(Equal(f.tip[branch]))
		if dry == "" {
			if env.Proposed.Note != nil {
				g.Expect(env.Proposed.Note.DrySha).To(BeEmpty())
			}
			return
		}
		g.Expect(env.Proposed.Note).NotTo(BeNil())
		g.Expect(env.Proposed.Note.DrySha).To(Equal(dry))
	}, constants.EventuallyTimeout).Should(Succeed())
}

// evaluate asks for one evaluation of branch's CTP through the webhook receiver (WH-21, CTP-75).
func (f *psSyncFixture) evaluate(branch string) {
	GinkgoHelper()
	enqueueCTP(f.ps.Namespace, f.ctpName(branch))
}

var _ = Describe("PromotionStrategy out-of-sync nudges", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("nudges every CTP whose note lags the newest environment's note, and keeps nudging while the pair persists (PS-50 steps 2-4, CTP-75)", func() {
		// The newest environment's hydrator moved its note to psSyncDryNote without a new commit (a no-op
		// hydration); development and staging still report psSyncDryFile. The target is production's note, so
		// development and staging are out of sync with the pair (psSyncDryFile, psSyncDryNote).
		f := psSyncNewFixture(ctx, []psSyncEnv{
			{branch: testBranchDevelopment, fileDry: psSyncDryFile, noteDry: psSyncDryFile, commitTime: psSyncTimeOld},
			{branch: testBranchStaging, fileDry: psSyncDryFile, noteDry: psSyncDryFile, commitTime: psSyncTimeOld},
			{branch: testBranchProduction, fileDry: psSyncDryFile, noteDry: psSyncDryNote, commitTime: psSyncTimeNew},
		})

		By("Removing the lagging environments' notes, which keeps their effective dry SHA (the file's)")
		f.removeNote(testBranchDevelopment)
		f.removeNote(testBranchStaging)
		f.pushNotes()
		f.expectNote(testBranchDevelopment, "", "development is out of sync, so it MUST be nudged")
		f.expectNote(testBranchStaging, "", "staging is out of sync, so it MUST be nudged independently of development")

		By("Adding the notes back: the pair is unchanged, so the nudges MUST continue at least every 15 seconds")
		f.addNote(testBranchDevelopment, psSyncDryFile)
		f.addNote(testBranchStaging, psSyncDryFile)
		f.pushNotes()
		f.expectNote(testBranchDevelopment, psSyncDryFile, "development is still out of sync with the same pair")
		f.expectNote(testBranchStaging, psSyncDryFile, "staging is still out of sync with the same pair")
	})

	It("takes the target from the newest environment's metadata file when it has no note (PS-50 effective dry SHA)", func() {
		// Production is the newest environment and has no note, so its effective dry SHA, and the target, is its
		// file's psSyncDryOther. Development's note makes the PS note-based, so production (no note) is out of sync
		// too, and development (psSyncDryFile) is out of sync with the target.
		f := psSyncNewFixture(ctx, []psSyncEnv{
			{branch: testBranchDevelopment, fileDry: psSyncDryFile, noteDry: psSyncDryFile, commitTime: psSyncTimeOld},
			{branch: testBranchProduction, fileDry: psSyncDryOther, commitTime: psSyncTimeNew},
		})

		By("Removing development's note and adding production's")
		f.removeNote(testBranchDevelopment)
		f.addNote(testBranchProduction, psSyncDryOther)
		f.pushNotes()
		f.expectNote(testBranchDevelopment, "", "development's effective dry SHA differs from the file-derived target")
		f.expectNote(testBranchProduction, psSyncDryOther, "production has no note in a note-based PromotionStrategy")

		By("Adding development's note back: same pair, so it MUST still be nudged")
		f.addNote(testBranchDevelopment, psSyncDryFile)
		f.pushNotes()
		f.expectNote(testBranchDevelopment, psSyncDryFile, "development is still out of sync with the same pair")
	})

	It("keeps treating a PromotionStrategy as note-based after every CTP lost its note (PS-50 step 1)", func() {
		// Both environments agree and have notes: nothing is out of sync, and the PS is note-based.
		f := psSyncNewFixture(ctx, []psSyncEnv{
			{branch: testBranchDevelopment, fileDry: psSyncDryFile, noteDry: psSyncDryFile, commitTime: psSyncTimeOld},
			{branch: testBranchProduction, fileDry: psSyncDryFile, noteDry: psSyncDryFile, commitTime: psSyncTimeNew},
		})
		f.expectPSNote(testBranchDevelopment, psSyncDryFile)
		f.expectPSNote(testBranchProduction, psSyncDryFile)

		By("Removing both notes and letting each CTP see that through a webhook, production first")
		f.removeNote(testBranchDevelopment)
		f.removeNote(testBranchProduction)
		f.pushNotes()
		f.evaluate(testBranchProduction)
		f.expectNote(testBranchProduction, "", "the webhook evaluation reads the notes ref")
		// Development is in sync until its own evaluation drops its note, so no nudge of it is pending yet.
		f.evaluate(testBranchDevelopment)
		f.expectNote(testBranchDevelopment, "", "the webhook evaluation reads the notes ref")

		By("Adding development's note back: no CTP has a note now, but the PS was note-based, so development MUST be nudged")
		f.addNote(testBranchDevelopment, psSyncDryFile)
		f.pushNotes()
		f.expectNote(testBranchDevelopment, psSyncDryFile,
			"the PS is remembered as note-based, so development without a note is out of sync")
	})

	It("nudges the only CTP of a note-based single-environment PromotionStrategy when it has no note (PS-50)", func() {
		f := psSyncNewFixture(ctx, []psSyncEnv{
			{branch: testBranchProduction, fileDry: psSyncDryFile, noteDry: psSyncDryFile, commitTime: psSyncTimeNew},
		})
		f.expectPSNote(testBranchProduction, psSyncDryFile)

		By("Removing the note and letting the CTP see that through a webhook")
		f.removeNote(testBranchProduction)
		f.pushNotes()
		f.evaluate(testBranchProduction)
		f.expectNote(testBranchProduction, "", "the webhook evaluation reads the notes ref")

		By("Adding the note back: the PS is note-based and its CTP has no note, so it MUST be nudged")
		f.addNote(testBranchProduction, psSyncDryFile)
		f.pushNotes()
		f.expectNote(testBranchProduction, psSyncDryFile, "a single-environment CTP without a note in a note-based PS is out of sync")
	})

	It("keeps nudging an out-of-sync CTP after its pair changes (PS-50 step 4)", func() {
		// Target: production's note psSyncDryNote. Development is out of sync with (psSyncDryFile, psSyncDryNote).
		f := psSyncNewFixture(ctx, []psSyncEnv{
			{branch: testBranchDevelopment, fileDry: psSyncDryFile, noteDry: psSyncDryFile, commitTime: psSyncTimeOld},
			{branch: testBranchProduction, fileDry: psSyncDryFile, noteDry: psSyncDryNote, commitTime: psSyncTimeNew},
		})

		By("Removing development's note under the first pair")
		f.removeNote(testBranchDevelopment)
		f.pushNotes()
		f.expectNote(testBranchDevelopment, "", "development is out of sync, so it MUST be nudged")

		By("Moving the target: production's note changes and a webhook lets production see it")
		f.addNote(testBranchProduction, psSyncDryNote2)
		f.pushNotes()
		f.evaluate(testBranchProduction)
		f.expectNote(testBranchProduction, psSyncDryNote2, "the webhook evaluation reads the notes ref")
		f.expectPSNote(testBranchProduction, psSyncDryNote2)

		By("Adding development's note back: the new pair (psSyncDryFile, psSyncDryNote2) MUST start a new cadence")
		f.addNote(testBranchDevelopment, psSyncDryFile)
		f.pushNotes()
		f.expectNote(testBranchDevelopment, psSyncDryFile, "development is out of sync with the new pair")

		By("Removing it again: the new pair persists, so the nudges MUST continue")
		f.removeNote(testBranchDevelopment)
		f.pushNotes()
		f.expectNote(testBranchDevelopment, "", "development is still out of sync with the new pair")
	})
})
