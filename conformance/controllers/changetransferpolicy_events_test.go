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

// Black-box scenarios for the promotion lifecycle Events of a ChangeTransferPolicy (change-transfer-policy.md
// CTP-16, CTP-61; common.md C-40, C-41). They port the white-box table "emits events only on transitions" of the
// original's emitPromotionLifecycleEvents, which compared two hand-made statuses. Here the statuses are produced
// by real evaluations: the scenarios push hydrated commits to the proposed branch, create gate CommitStatuses
// (CTP-25) and let the policy merge (CTP-55), then read the core v1 Events about the policy.
//
// CTP-61 fixes reason, type and message of each Event, so the scenarios match all three exactly. C-41 lets an
// implementation fold repeats of one Event into a count or series, so an Event's occurrences are counted from
// its count and series.count. "Emits nothing" entries rest on C-41 ("MUST NOT emit an Event that the rules do
// not call for") and CTP-61 (Events only on the transitions it lists): each takes a snapshot of the lifecycle
// Events once the policy has settled, forces one more evaluation through a spec change (CTP-70) whose result only
// an evaluation can write (a new entry in status.active.commitStatuses, CTP-25), and then checks for a few
// seconds that the snapshot does not change. Active-side gates do not take part in CTP-61 or in the merge
// (CTP-55), so the probe changes nothing else.
//
// With faults injected the scenarios are skipped: Events are best-effort (C-41), and a failed status write makes
// the next evaluation emit the same Events again (CTP-61).
//
// Original entries and where they are checked (all of them are portable):
//   - "first-ever status population does not emit PromotionCompleted": the first scenario, before any change.
//   - "new proposed dry sha emits PromotionStarted" and "pending gate on a new attempt emits PromotionStarted and
//     PromotionBlocked": the first scenario, first hydration.
//   - "unchanged pending promotion emits nothing": the first scenario, probe while the gate is pending.
//   - "gate phase change pending to failure emits a Warning PromotionBlocked": the first scenario.
//   - "gate stuck in the same phase emits nothing": the first scenario, probe while the gate is failing.
//   - "a newer change superseding the in-flight one emits PromotionStarted again": the first scenario, second
//     hydration.
//   - "successful gates do not emit PromotionBlocked" and "active dry sha advancing emits PromotionCompleted": the
//     second scenario.

import (
	"context"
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
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/utils"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// ctpEvGateKey is the proposed-side gate of these scenarios.
const ctpEvGateKey = "ctpev-gate"

// ctpEvQuiet is how long a "nothing more is emitted" check watches the Events.
const ctpEvQuiet = 5 * time.Second

// ctpEvEnv is one ChangeTransferPolicy and the objects it needs.
type ctpEvEnv struct {
	gitRepo *promoterv1alpha1.GitRepository
	ctp     *promoterv1alpha1.ChangeTransferPolicy
	key     types.NamespacedName
}

// ctpEvNewEnv creates the SCM repository (setupInitialTestGitRepoOnServer: development and development-next
// start at the same commit, whose hydrator.metadata names a non-empty dry SHA), Secret, ScmProvider and
// GitRepository, and prepares a ChangeTransferPolicy from development-next to development with the proposed gate
// ctpEvGateKey. Everything is deleted at cleanup.
func ctpEvNewEnv(ctx context.Context, stem string, autoMerge bool) *ctpEvEnv {
	GinkgoHelper()
	_, secret, provider, gitRepo, _, ctp := changeTransferPolicyResources(ctx, stem, "default")
	ctp.Spec.ProposedBranch = testBranchDevelopmentNext
	ctp.Spec.ActiveBranch = testBranchDevelopment
	ctp.Spec.AutoMerge = new(autoMerge)
	ctp.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{{Key: ctpEvGateKey}}
	Expect(k8sClient.Create(ctx, secret)).To(Succeed())
	Expect(k8sClient.Create(ctx, provider)).To(Succeed())
	Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) {
		_ = k8sClient.Delete(ctx, gitRepo)
		_ = k8sClient.Delete(ctx, provider)
		_ = k8sClient.Delete(ctx, secret)
	})
	return &ctpEvEnv{gitRepo: gitRepo, ctp: ctp, key: types.NamespacedName{Namespace: ctp.Namespace, Name: ctp.Name}}
}

// ctpEvStartPolicy creates env's ChangeTransferPolicy and waits for its first evaluation to record the active
// and proposed branches (CTP-21). It returns the active dry SHA. At cleanup it deletes the policy, waits until it
// is gone and deletes the policy's PullRequests.
func ctpEvStartPolicy(ctx context.Context, env *ctpEvEnv) string {
	GinkgoHelper()
	Expect(k8sClient.Create(ctx, env.ctp)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) {
		_ = k8sClient.Delete(ctx, &promoterv1alpha1.ChangeTransferPolicy{ObjectMeta: metav1.ObjectMeta{Name: env.key.Name, Namespace: env.key.Namespace}})
		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, env.key, &promoterv1alpha1.ChangeTransferPolicy{})
			g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "the ChangeTransferPolicy is still there: %v", err)
		}, constants.EventuallyTimeout).Should(Succeed())
		var prs promoterv1alpha1.PullRequestList
		if err := k8sClient.List(ctx, &prs, ctrlclient.InNamespace(env.key.Namespace),
			ctrlclient.MatchingLabels{promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(env.key.Name)}); err != nil {
			return
		}
		for i := range prs.Items {
			_ = k8sClient.Delete(ctx, &prs.Items[i])
		}
	})
	var activeDry string
	Eventually(func(g Gomega) {
		ctp := ctpEvGetPolicy(ctx, g, env.key)
		g.Expect(ctp.Status.Active.Dry.Sha).NotTo(BeEmpty())
		g.Expect(ctp.Status.Proposed.Dry.Sha).To(Equal(ctp.Status.Active.Dry.Sha))
		activeDry = ctp.Status.Active.Dry.Sha
	}, constants.EventuallyTimeout).Should(Succeed())
	return activeDry
}

// ctpEvGetPolicy reads the policy at key.
func ctpEvGetPolicy(ctx context.Context, g Gomega, key types.NamespacedName) *promoterv1alpha1.ChangeTransferPolicy {
	var ctp promoterv1alpha1.ChangeTransferPolicy
	g.Expect(k8sClient.Get(ctx, key, &ctp)).To(Succeed())
	return &ctp
}

// ctpEvProposedGatePhase returns the phase of the ctpEvGateKey entry of status.proposed.commitStatuses (CTP-25).
func ctpEvProposedGatePhase(g Gomega, ctp *promoterv1alpha1.ChangeTransferPolicy) string {
	i := slices.IndexFunc(ctp.Status.Proposed.CommitStatuses, func(e promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase) bool {
		return e.Key == ctpEvGateKey
	})
	g.Expect(i).To(BeNumerically(">=", 0), "no proposed commit status entry for %q", ctpEvGateKey)
	return ctp.Status.Proposed.CommitStatuses[i].Phase
}

// ctpEvHydration prepares a dry commit on the default branch (pushed) and a hydrated commit on development-next
// whose hydrator.metadata names it (not pushed until push is called), so that a scenario can act on the hydrated
// SHA before the policy can see it.
func ctpEvHydration(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository) (drySha, hydratedSha string, push func()) {
	GinkgoHelper()
	gitPath, err := os.MkdirTemp("", "*")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = os.RemoveAll(gitPath) })
	run := func(args ...string) string {
		GinkgoHelper()
		out, err := runGitCmd(ctx, gitPath, args...)
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}
	stamp := fmt.Sprintf("{\"time\": %q}\n", time.Now().Format(time.RFC3339Nano))
	run("clone", testGitRepoCloneURL(gitRepo), ".")
	run("config", "user.name", "testuser")
	run("config", "user.email", "testmail@test.com")
	defaultBranch, _ := strings.CutPrefix(run("rev-parse", "--abbrev-ref", "origin/HEAD"), "origin/")

	run("checkout", defaultBranch)
	before := run("rev-parse", "HEAD")
	Expect(os.WriteFile(path.Join(gitPath, "manifests-fake.yaml"), []byte(stamp), 0o600)).To(Succeed())
	run("add", "manifests-fake.yaml")
	run("commit", "-m", "dry change for lifecycle events")
	run("push", "origin", defaultBranch)
	sendWebhookForPush(ctx, before, defaultBranch)
	drySha = run("rev-parse", "HEAD")

	run("checkout", "-B", testBranchDevelopmentNext, "origin/"+testBranchDevelopmentNext)
	beforeProposed := run("rev-parse", "HEAD")
	metadata, err := json.MarshalIndent(git.HydratorMetadata{
		DrySha:  drySha,
		Author:  "testuser <testmail@test.com>",
		Date:    metav1.Now(),
		Subject: "dry change for lifecycle events",
	}, "", "\t")
	Expect(err).NotTo(HaveOccurred())
	Expect(os.WriteFile(path.Join(gitPath, "hydrator.metadata"), metadata, 0o600)).To(Succeed())
	Expect(os.WriteFile(path.Join(gitPath, "manifests-fake.yaml"), []byte(stamp), 0o600)).To(Succeed())
	run("add", "hydrator.metadata", "manifests-fake.yaml")
	run("commit", "-m", "hydrate "+testBranchDevelopmentNext+" from "+drySha)
	hydratedSha = run("rev-parse", "HEAD")
	push = func() {
		GinkgoHelper()
		run("push", "origin", testBranchDevelopmentNext)
		sendWebhookForPush(ctx, beforeProposed, testBranchDevelopmentNext)
	}
	return drySha, hydratedSha, push
}

// ctpEvCreateGate creates a CommitStatus for ctpEvGateKey on sha and deletes it at cleanup.
func ctpEvCreateGate(ctx context.Context, env *ctpEvEnv, sha string, phase promoterv1alpha1.CommitStatusPhase) {
	GinkgoHelper()
	cs := &promoterv1alpha1.CommitStatus{
		ObjectMeta: metav1.ObjectMeta{
			Name:      env.key.Name + "-" + string(phase) + "-" + sha[:7],
			Namespace: env.key.Namespace,
			Labels:    map[string]string{promoterv1alpha1.CommitStatusLabel: ctpEvGateKey},
		},
		Spec: promoterv1alpha1.CommitStatusSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: env.gitRepo.Name},
			Sha:                 sha,
			Name:                ctpEvGateKey,
			Description:         "set by the conformance suite",
			Phase:               phase,
		},
	}
	Expect(k8sClient.Create(ctx, cs)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, cs) })
}

// ctpEvForceEvaluation adds the active-side selector probe to the policy (a spec change, so CTP-70 requires an
// evaluation) and waits until an evaluation has written its entry to status.active.commitStatuses (CTP-25).
func ctpEvForceEvaluation(ctx context.Context, key types.NamespacedName, probe string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		ctp := ctpEvGetPolicy(ctx, g, key)
		base := ctp.DeepCopy()
		ctp.Spec.ActiveCommitStatuses = append(ctp.Spec.ActiveCommitStatuses, promoterv1alpha1.CommitStatusSelector{Key: probe})
		g.Expect(k8sClient.Patch(ctx, ctp, ctrlclient.MergeFromWithOptions(base, ctrlclient.MergeFromWithOptimisticLock{}))).To(Succeed())
	}, constants.EventuallyTimeout).Should(Succeed())
	Eventually(func(g Gomega) {
		ctp := ctpEvGetPolicy(ctx, g, key)
		g.Expect(ctp.Status.Active.CommitStatuses).To(ContainElement(HaveField("Key", probe)))
	}, constants.EventuallyTimeout).Should(Succeed())
}

// ctpEvOccurrences is how many times an Event happened, counting repeats an implementation folded into it
// (C-41: core v1 count, or series.count for events.k8s.io/v1 Events).
func ctpEvOccurrences(e v1.Event) int {
	n := 1
	if int(e.Count) > n {
		n = int(e.Count)
	}
	if e.Series != nil && int(e.Series.Count) > n {
		n = int(e.Series.Count)
	}
	return n
}

// ctpEvLifecycle returns the promotion lifecycle Events (CTP-61) about the policy, as "<type> <reason>: <message>"
// mapped to their number of occurrences.
func ctpEvLifecycle(ctx context.Context, g Gomega, key types.NamespacedName) map[string]int {
	var list v1.EventList
	g.Expect(k8sClient.List(ctx, &list, ctrlclient.InNamespace(key.Namespace))).To(Succeed())
	out := map[string]int{}
	for _, e := range list.Items {
		if e.InvolvedObject.Kind != "ChangeTransferPolicy" || e.InvolvedObject.Name != key.Name {
			continue
		}
		switch e.Reason {
		case constants.PromotionStartedReason, constants.PromotionBlockedReason, constants.PromotionCompletedReason:
			out[ctpEvEvent(e.Type, e.Reason, e.Message)] += ctpEvOccurrences(e)
		}
	}
	return out
}

// ctpEvEvent is the key ctpEvLifecycle uses for an Event.
func ctpEvEvent(eventType, reason, message string) string {
	return eventType + " " + reason + ": " + message
}

// ctpEvStarted is the PromotionStarted Event of CTP-61 step 1.
func ctpEvStarted(drySha, activeBranch, activeDry string) string {
	return ctpEvEvent(v1.EventTypeNormal, constants.PromotionStartedReason,
		fmt.Sprintf("Promotion of dry sha %s to environment branch %s started (current active dry sha %s)", drySha, activeBranch, activeDry))
}

// ctpEvBlocked is the PromotionBlocked Event of CTP-61 step 2 for ctpEvGateKey: Warning for failure, else Normal.
func ctpEvBlocked(drySha, activeBranch string, phase promoterv1alpha1.CommitStatusPhase) string {
	eventType := v1.EventTypeNormal
	if phase == promoterv1alpha1.CommitPhaseFailure {
		eventType = v1.EventTypeWarning
	}
	return ctpEvEvent(eventType, constants.PromotionBlockedReason,
		fmt.Sprintf("Promotion of dry sha %s to environment branch %s is blocked: commit status %q is %s", drySha, activeBranch, ctpEvGateKey, phase))
}

// ctpEvCompleted is the PromotionCompleted Event of CTP-61 step 3.
func ctpEvCompleted(activeBranch, newDry, oldDry string) string {
	return ctpEvEvent(v1.EventTypeNormal, constants.PromotionCompletedReason,
		fmt.Sprintf("Environment branch %s promoted to dry sha %s (previously %s)", activeBranch, newDry, oldDry))
}

// ctpEvWithReason reports whether the snapshot holds an Event with the given reason.
func ctpEvWithReason(snapshot map[string]int, reason string) bool {
	for k := range snapshot {
		if strings.Contains(k, " "+reason+": ") {
			return true
		}
	}
	return false
}

// ctpEvExpectQuiet checks for ctpEvQuiet that the policy's lifecycle Events stay as in baseline.
func ctpEvExpectQuiet(ctx context.Context, key types.NamespacedName, baseline map[string]int) {
	GinkgoHelper()
	Consistently(func(g Gomega) {
		g.Expect(ctpEvLifecycle(ctx, g, key)).To(Equal(baseline))
	}, ctpEvQuiet, time.Second).Should(Succeed())
}

var _ = Describe("ChangeTransferPolicy promotion Events", func() {
	ctx := context.Background()

	BeforeEach(func() {
		if faultsInjected {
			Skip("promotion lifecycle Events are best-effort (C-41) and a failed status write repeats them (CTP-61)")
		}
	})

	It("emits PromotionStarted and PromotionBlocked only on transitions while a promotion is pending (CTP-61, C-41)", func() {
		env := ctpEvNewEnv(ctx, "ctp-events-pending", false)
		active := env.ctp.Spec.ActiveBranch
		activeDry := ctpEvStartPolicy(ctx, env)

		By("Emitting no lifecycle Event for the first status of a policy with nothing pending (CTP-61 steps 1 and 3)")
		ctpEvExpectQuiet(ctx, env.key, map[string]int{})

		By("Proposing a new dry SHA whose gate is pending: PromotionStarted and a Normal PromotionBlocked (CTP-61 steps 1, 2)")
		dry1, hydrated1, push1 := ctpEvHydration(ctx, env.gitRepo)
		push1()
		Eventually(func(g Gomega) {
			ctp := ctpEvGetPolicy(ctx, g, env.key)
			g.Expect(ctp.Status.Proposed.Dry.Sha).To(Equal(dry1))
			g.Expect(ctp.Status.Proposed.Hydrated.Sha).To(Equal(hydrated1))
			events := ctpEvLifecycle(ctx, g, env.key)
			g.Expect(events).To(HaveKey(ctpEvStarted(dry1, active, activeDry)))
			g.Expect(events).To(HaveKey(ctpEvBlocked(dry1, active, promoterv1alpha1.CommitPhasePending)))
			g.Expect(ctpEvWithReason(events, constants.PromotionCompletedReason)).To(BeFalse(), "events: %v", events)
		}, constants.EventuallyTimeout).Should(Succeed())

		By("Waiting until the policy has recorded its PullRequest (CTP-28), so later evaluations start from that status")
		Eventually(func(g Gomega) {
			ctp := ctpEvGetPolicy(ctx, g, env.key)
			g.Expect(ctp.Status.PullRequest).NotTo(BeNil())
			g.Expect(ctp.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestOpen))
		}, constants.EventuallyTimeout).Should(Succeed())

		By("Re-evaluating the unchanged pending promotion: nothing is emitted")
		var baseline map[string]int
		Eventually(func(g Gomega) { baseline = ctpEvLifecycle(ctx, g, env.key) }, constants.EventuallyTimeout).Should(Succeed())
		ctpEvForceEvaluation(ctx, env.key, "ctpev-probe-1")
		ctpEvExpectQuiet(ctx, env.key, baseline)

		By("Failing the gate: a Warning PromotionBlocked, and no new PromotionStarted (CTP-61 step 2)")
		ctpEvCreateGate(ctx, env, hydrated1, promoterv1alpha1.CommitPhaseFailure)
		blockedFailure := ctpEvBlocked(dry1, active, promoterv1alpha1.CommitPhaseFailure)
		Eventually(func(g Gomega) {
			ctp := ctpEvGetPolicy(ctx, g, env.key)
			g.Expect(ctpEvProposedGatePhase(g, ctp)).To(Equal(string(promoterv1alpha1.CommitPhaseFailure)))
			events := ctpEvLifecycle(ctx, g, env.key)
			g.Expect(events).To(HaveKey(blockedFailure))
			want := map[string]int{blockedFailure: events[blockedFailure]}
			for k, n := range baseline {
				want[k] = n
			}
			g.Expect(events).To(Equal(want), "only the Warning PromotionBlocked is new")
		}, constants.EventuallyTimeout).Should(Succeed())

		By("Re-evaluating while the gate stays failed: nothing is emitted")
		Eventually(func(g Gomega) { baseline = ctpEvLifecycle(ctx, g, env.key) }, constants.EventuallyTimeout).Should(Succeed())
		ctpEvForceEvaluation(ctx, env.key, "ctpev-probe-2")
		ctpEvExpectQuiet(ctx, env.key, baseline)

		By("Superseding the in-flight change with a newer one: PromotionStarted and PromotionBlocked again (CTP-61 steps 1, 2)")
		dry2, hydrated2, push2 := ctpEvHydration(ctx, env.gitRepo)
		Expect(dry2).NotTo(Equal(dry1))
		push2()
		Eventually(func(g Gomega) {
			ctp := ctpEvGetPolicy(ctx, g, env.key)
			g.Expect(ctp.Status.Proposed.Dry.Sha).To(Equal(dry2))
			g.Expect(ctp.Status.Proposed.Hydrated.Sha).To(Equal(hydrated2))
			g.Expect(ctp.Status.Active.Dry.Sha).To(Equal(activeDry))
			events := ctpEvLifecycle(ctx, g, env.key)
			g.Expect(events).To(HaveKey(ctpEvStarted(dry2, active, activeDry)))
			g.Expect(events).To(HaveKey(ctpEvBlocked(dry2, active, promoterv1alpha1.CommitPhasePending)))
			g.Expect(ctpEvWithReason(events, constants.PromotionCompletedReason)).To(BeFalse(), "events: %v", events)
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	It("emits PromotionStarted without PromotionBlocked for a passing gate, then PromotionCompleted on merge (CTP-61, C-41)", func() {
		env := ctpEvNewEnv(ctx, "ctp-events-complete", true)
		active := env.ctp.Spec.ActiveBranch
		activeDry := ctpEvStartPolicy(ctx, env)

		By("Passing the gate of the hydrated commit before the policy can see that commit")
		dry, hydrated, push := ctpEvHydration(ctx, env.gitRepo)
		ctpEvCreateGate(ctx, env, hydrated, promoterv1alpha1.CommitPhaseSuccess)
		push()

		By("Waiting for the merge: PromotionStarted, then PromotionCompleted naming the old and new active dry SHAs")
		Eventually(func(g Gomega) {
			ctp := ctpEvGetPolicy(ctx, g, env.key)
			g.Expect(ctp.Status.Active.Dry.Sha).To(Equal(dry))
			events := ctpEvLifecycle(ctx, g, env.key)
			g.Expect(events).To(HaveKey(ctpEvStarted(dry, active, activeDry)))
			g.Expect(events).To(HaveKey(ctpEvCompleted(active, dry, activeDry)))
		}, constants.EventuallyTimeout).Should(Succeed())

		By("Emitting no PromotionBlocked for the successful gate, and nothing else (CTP-61 step 2)")
		Consistently(func(g Gomega) {
			events := ctpEvLifecycle(ctx, g, env.key)
			g.Expect(events).To(Equal(map[string]int{
				ctpEvStarted(dry, active, activeDry):   1,
				ctpEvCompleted(active, dry, activeDry): 1,
			}))
		}, ctpEvQuiet, time.Second).Should(Succeed())
	})
})
