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

// Black-box scenarios for when a ChangeTransferPolicy must be evaluated (change-transfer-policy.md CTP-71,
// CTP-72), how CommitStatuses are matched to it (CTP-25) and how status.pullRequest is kept (CTP-28). They port
// white-box tests of the original's watch predicates, changeTransferPoliciesForShas, setCommitStatusState and
// setPullRequestState.
//
// Every scenario observes an evaluation through an output that only an evaluation changes:
// status.<side>.commitStatuses (CTP-25), status.pullRequest (CTP-28), the Ready condition through child readiness
// (CTP-19b, common.md C-33), or the policy rewriting the PullRequest fields it owns (CTP-50). The periodic
// re-evaluation is 5m (CTP-76, deploy/base/controllerconfiguration.yaml), longer than any Eventually here, so a
// reaction proves the trigger.
//
// Not portable (original test title: reason):
//   - "ignores status-only URL updates": CTP-72 lists the PullRequest changes that MUST trigger an evaluation and a
//     url-only status change is not one, but CTP-76 says an implementation "MAY evaluate more often", so ignoring it
//     is not a requirement.
//   - "ignores Ready reason and message churn when the status is unchanged": same (CTP-72 does not list it; CTP-76 MAY).
//   - "ignores Ready observedGeneration changes while the condition is still behind": same.
//   - "ignores Ready updates when the condition was already current": same.
//   - "ignores unrelated finalizer changes when the CTP finalizer is unchanged": same.
//   - "passes creates except those from the informer's initial list", the initial-list half: the informer's initial
//     list is internal to a process start, and an extra evaluation is allowed (CTP-76 MAY). The create half is
//     ported (CTP-71).
//   - "passes deletes and drops generic events", the generic half: generic events are internal to
//     controller-runtime; no outside client can produce one. The delete half is ported (CTP-71).
//   - "never looks up an empty SHA": CTP-71's "empty SHAs match nothing" only narrows which changes require an
//     evaluation; an extra evaluation is allowed (CTP-76 MAY) and changes nothing visible. Its second half (only
//     the non-empty SHA of a moved CommitStatus counts) is covered by the moved-CommitStatus scenario.
//   - "enqueues when the Ready condition first appears" and "enqueues when the Ready condition catches up to the
//     current generation": a PullRequest's Ready condition is the PullRequest controller's. It rewrites it on every
//     evaluation (C-30, PR-70) and may evaluate on any change as long as it makes no SCM call (PR-84), so a Ready
//     condition written by an outside client does not stay. The PullRequest controller itself makes the condition
//     appear only on its first evaluation, right after the PullRequest was created, and makes it catch up only
//     right after a generation change; creation and generation changes are CTP-72 triggers of their own, and
//     which of the two evaluations sees what depends only on how fast each controller is. (The "fails" and
//     "recovers" cases can be produced alone and are ported.)

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	promoterConditions "github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/conditions"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/utils"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/scmserver"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// ctpTrigHoldFinalizer is a finalizer only these scenarios add and remove.
const ctpTrigHoldFinalizer = "conformance.promoter.argoproj.io/ctp-triggers-hold"

// ctpTrigOtherNamespace is a second namespace for the cross-namespace scenarios (CTP-25, CTP-71).
const ctpTrigOtherNamespace = "ctp-triggers-other"

// ctpTrigWaiting is the description CTP-25 gives a selector without a matching CommitStatus.
const ctpTrigWaiting = "Waiting for status to be reported"

// ctpTrigEnv is one ChangeTransferPolicy and the objects it needs.
type ctpTrigEnv struct {
	name     string
	secret   *v1.Secret
	provider *promoterv1alpha1.ScmProvider
	gitRepo  *promoterv1alpha1.GitRepository
	ctp      *promoterv1alpha1.ChangeTransferPolicy
	key      types.NamespacedName
	prKey    types.NamespacedName
}

// ctpTrigNewEnv creates the SCM repository, Secret, ScmProvider and GitRepository in namespace default and
// prepares (but does not create) a ChangeTransferPolicy from development-next to development with auto-merge off.
func ctpTrigNewEnv(ctx context.Context, stem string) *ctpTrigEnv {
	GinkgoHelper()
	name, secret, provider, gitRepo, _, ctp := changeTransferPolicyResources(ctx, stem, "default")
	ctp.Spec.ProposedBranch = testBranchDevelopmentNext
	ctp.Spec.ActiveBranch = testBranchDevelopment
	ctp.Spec.AutoMerge = new(false)
	Expect(k8sClient.Create(ctx, secret)).To(Succeed())
	Expect(k8sClient.Create(ctx, provider)).To(Succeed())
	Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
	env := &ctpTrigEnv{
		name: name, secret: secret, provider: provider, gitRepo: gitRepo, ctp: ctp,
		key:   types.NamespacedName{Namespace: ctp.Namespace, Name: ctp.Name},
		prKey: types.NamespacedName{Namespace: ctp.Namespace, Name: scmTarget.prName(gitRepo, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch)},
	}
	DeferCleanup(func(ctx SpecContext) {
		_ = k8sClient.Delete(ctx, gitRepo)
		_ = k8sClient.Delete(ctx, provider)
		_ = k8sClient.Delete(ctx, secret)
	})
	return env
}

// ctpTrigCopyEnvTo creates copies of env's Secret, ScmProvider and GitRepository (same names, same SCM
// repository) in namespace ns, and prepares a ChangeTransferPolicy there with env's spec.
func ctpTrigCopyEnvTo(ctx context.Context, env *ctpTrigEnv, ns string) *ctpTrigEnv {
	GinkgoHelper()
	ensureNamespace(ctx, ns)
	secret := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: env.secret.Name, Namespace: ns}, Data: env.secret.Data}
	provider := &promoterv1alpha1.ScmProvider{ObjectMeta: metav1.ObjectMeta{Name: env.provider.Name, Namespace: ns}, Spec: env.provider.Spec}
	gitRepo := &promoterv1alpha1.GitRepository{ObjectMeta: metav1.ObjectMeta{Name: env.gitRepo.Name, Namespace: ns}, Spec: env.gitRepo.Spec}
	Expect(k8sClient.Create(ctx, secret)).To(Succeed())
	Expect(k8sClient.Create(ctx, provider)).To(Succeed())
	Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) {
		_ = k8sClient.Delete(ctx, gitRepo)
		_ = k8sClient.Delete(ctx, provider)
		_ = k8sClient.Delete(ctx, secret)
	})
	ctp := &promoterv1alpha1.ChangeTransferPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: env.ctp.Name, Namespace: ns},
		Spec:       *env.ctp.Spec.DeepCopy(),
	}
	return &ctpTrigEnv{
		name: env.name, secret: secret, provider: provider, gitRepo: gitRepo, ctp: ctp,
		key:   types.NamespacedName{Namespace: ns, Name: ctp.Name},
		prKey: types.NamespacedName{Namespace: ns, Name: env.prKey.Name},
	}
}

// ctpTrigStartPolicy creates env's ChangeTransferPolicy. At cleanup it deletes the policy, waits until it is gone
// (CTP-2), then removes ctpTrigHoldFinalizer from the policy's PullRequests and deletes them.
func ctpTrigStartPolicy(ctx context.Context, env *ctpTrigEnv) {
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
			key := types.NamespacedName{Namespace: prs.Items[i].Namespace, Name: prs.Items[i].Name}
			ctpTrigRemoveHoldFinalizer(ctx, key)
			_ = k8sClient.Delete(ctx, &prs.Items[i])
		}
	})
}

// ctpTrigRemoveHoldFinalizer removes ctpTrigHoldFinalizer from the PullRequest at key, if it is there.
func ctpTrigRemoveHoldFinalizer(ctx context.Context, key types.NamespacedName) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var pr promoterv1alpha1.PullRequest
		err := k8sClient.Get(ctx, key, &pr)
		if k8serrors.IsNotFound(err) {
			return
		}
		g.Expect(err).NotTo(HaveOccurred())
		base := pr.DeepCopy()
		if !controllerutil.RemoveFinalizer(&pr, ctpTrigHoldFinalizer) {
			return
		}
		g.Expect(ctrlclient.IgnoreNotFound(k8sClient.Patch(ctx, &pr,
			ctrlclient.MergeFromWithOptions(base, ctrlclient.MergeFromWithOptimisticLock{})))).To(Succeed())
	}, constants.EventuallyTimeout).Should(Succeed())
}

// ctpTrigGetPolicy reads the policy at key.
func ctpTrigGetPolicy(ctx context.Context, g Gomega, key types.NamespacedName) *promoterv1alpha1.ChangeTransferPolicy {
	var ctp promoterv1alpha1.ChangeTransferPolicy
	g.Expect(k8sClient.Get(ctx, key, &ctp)).To(Succeed())
	return &ctp
}

// ctpTrigExpectPolicyReady checks the policy's Ready condition for its current generation (C-30, C-32, C-33).
func ctpTrigExpectPolicyReady(g Gomega, ctp *promoterv1alpha1.ChangeTransferPolicy, status metav1.ConditionStatus, reason, message string) {
	ready := meta.FindStatusCondition(ctp.Status.Conditions, string(promoterConditions.Ready))
	g.Expect(ready).NotTo(BeNil(), "the ChangeTransferPolicy has no Ready condition")
	g.Expect(ready.ObservedGeneration).To(Equal(ctp.Generation))
	g.Expect(ready.Status).To(Equal(status))
	g.Expect(ready.Reason).To(Equal(reason))
	g.Expect(ready.Message).To(Equal(message))
}

// ctpTrigWaitPolicyReady waits until the policy at key is Ready with C-32's success values.
func ctpTrigWaitPolicyReady(ctx context.Context, key types.NamespacedName) *promoterv1alpha1.ChangeTransferPolicy {
	GinkgoHelper()
	var ctp *promoterv1alpha1.ChangeTransferPolicy
	Eventually(func(g Gomega) {
		ctp = ctpTrigGetPolicy(ctx, g, key)
		ctpTrigExpectPolicyReady(g, ctp, metav1.ConditionTrue, string(promoterConditions.ReconciliationSuccess), "Reconciliation successful")
		g.Expect(ctp.Status.Active.Hydrated.Sha).NotTo(BeEmpty())
		g.Expect(ctp.Status.Proposed.Hydrated.Sha).NotTo(BeEmpty())
	}, constants.EventuallyTimeout).Should(Succeed())
	return ctp
}

// ctpTrigGate finds the entry for key in a status.<side>.commitStatuses list.
func ctpTrigGate(g Gomega, entries []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase, key string) promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase {
	i := slices.IndexFunc(entries, func(e promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase) bool { return e.Key == key })
	g.Expect(i).To(BeNumerically(">=", 0), "no commit status entry for key %q in %+v", key, entries)
	return entries[i]
}

// ctpTrigExpectGate checks one entry of a status.<side>.commitStatuses list (CTP-25). An empty phase means "no
// matching CommitStatus": pending with the waiting description.
func ctpTrigExpectGate(g Gomega, entries []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase, key string, phase promoterv1alpha1.CommitStatusPhase) {
	entry := ctpTrigGate(g, entries, key)
	if phase == "" {
		g.Expect(entry.Phase).To(Equal(string(promoterv1alpha1.CommitPhasePending)), "key %q", key)
		g.Expect(entry.Description).To(Equal(ctpTrigWaiting), "key %q", key)
		return
	}
	g.Expect(entry.Phase).To(Equal(string(phase)), "key %q", key)
}

// ctpTrigCommitStatus returns a CommitStatus with label key on sha.
func ctpTrigCommitStatus(name, namespace, gitRepoName, key, sha string, phase promoterv1alpha1.CommitStatusPhase) *promoterv1alpha1.CommitStatus {
	return &promoterv1alpha1.CommitStatus{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{promoterv1alpha1.CommitStatusLabel: key},
		},
		Spec: promoterv1alpha1.CommitStatusSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: gitRepoName},
			Sha:                 sha,
			Name:                key,
			Description:         "set by the conformance suite",
			Phase:               phase,
		},
	}
}

// ctpTrigCreateCommitStatus creates cs and deletes it at cleanup.
func ctpTrigCreateCommitStatus(ctx context.Context, cs *promoterv1alpha1.CommitStatus) {
	GinkgoHelper()
	Expect(k8sClient.Create(ctx, cs)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) { _ = k8sClient.Delete(ctx, cs) })
}

// ctpTrigMoveCommitStatus sets spec.sha of the CommitStatus at key.
func ctpTrigMoveCommitStatus(ctx context.Context, key types.NamespacedName, sha string) {
	GinkgoHelper()
	patch := fmt.Sprintf(`{"spec":{"sha":%q}}`, sha)
	cs := &promoterv1alpha1.CommitStatus{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
	Expect(k8sClient.Patch(ctx, cs, ctrlclient.RawPatch(types.MergePatchType, []byte(patch)))).To(Succeed())
}

// ctpTrigDivergeBranches gives development-next and development different hydrated commits that carry the same
// dry SHA: development-next gets hydrator.metadata plus one more file, development gets the same hydrator.metadata.
// Both start from the same commit (setupInitialTestGitRepoOnServer), so they do not conflict (git.md GIT-55), and
// with equal dry SHAs a policy has nothing to promote (CTP-45) and opens no PullRequest.
func ctpTrigDivergeBranches(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository) (activeSha, proposedSha string) {
	GinkgoHelper()
	gitPath, err := os.MkdirTemp("", "*")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = os.RemoveAll(gitPath) })
	git := func(args ...string) string {
		GinkgoHelper()
		out, err := runGitCmd(ctx, gitPath, args...)
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(out)
	}
	git("clone", testGitRepoCloneURL(gitRepo), ".")
	git("config", "user.name", "testuser")
	git("config", "user.email", "testmail@test.com")
	drySha := git("rev-parse", "origin/HEAD")
	metadata := fmt.Sprintf(`{"drySha": %q}`, drySha)

	hydrate := func(branch string, extraFile bool) string {
		GinkgoHelper()
		git("checkout", "-B", branch, "origin/"+branch)
		before := git("rev-parse", "HEAD")
		Expect(os.WriteFile(path.Join(gitPath, "hydrator.metadata"), []byte(metadata), 0o600)).To(Succeed())
		git("add", "hydrator.metadata")
		if extraFile {
			Expect(os.WriteFile(path.Join(gitPath, "proposed-only.yaml"), []byte("proposed: true\n"), 0o600)).To(Succeed())
			git("add", "proposed-only.yaml")
		}
		git("commit", "-m", "hydrate "+branch+" from "+drySha)
		git("push", "origin", branch)
		sendWebhookForPush(ctx, before, branch)
		return git("rev-parse", "HEAD")
	}
	proposedSha = hydrate(testBranchDevelopmentNext, true)
	activeSha = hydrate(testBranchDevelopment, false)
	Expect(activeSha).NotTo(Equal(proposedSha))
	return activeSha, proposedSha
}

// ctpTrigPatchPRStatus merge-patches the status of the PullRequest at key, as an outside client.
func ctpTrigPatchPRStatus(ctx context.Context, key types.NamespacedName, status map[string]any) {
	GinkgoHelper()
	data, err := json.Marshal(map[string]any{"status": status})
	Expect(err).NotTo(HaveOccurred())
	pr := &promoterv1alpha1.PullRequest{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
	Expect(k8sClient.Status().Patch(ctx, pr, ctrlclient.RawPatch(types.MergePatchType, data))).To(Succeed())
}

// ctpTrigPatchHeldPRStatusAndSettle is ctpTrigPatchPRStatus for a status change that pull-request.md PR-80 makes
// the PullRequest controller react to (item 4: not Terminal to Terminal; item 5: Terminating and not Finalized to
// Finalized). On the held PullRequest (Terminating, Released) that evaluation stops at PR-10 and writes the status
// (PR-70) with status.observedGeneration set to the generation (C-30). The patch sets status.observedGeneration to
// 0, and this waits until that write restored it, so the next patch cannot be overwritten by that evaluation.
// status.observedGeneration is not among CTP-72's triggers.
func ctpTrigPatchHeldPRStatusAndSettle(ctx context.Context, key types.NamespacedName, status map[string]any) {
	GinkgoHelper()
	status["observedGeneration"] = 0
	ctpTrigPatchPRStatus(ctx, key, status)
	Eventually(func(g Gomega) {
		var pr promoterv1alpha1.PullRequest
		g.Expect(k8sClient.Get(ctx, key, &pr)).To(Succeed())
		g.Expect(pr.Status.ObservedGeneration).To(Equal(pr.Generation), "the PullRequest controller has not evaluated the PullRequest after the status change (PR-80)")
	}, constants.EventuallyTimeout).Should(Succeed())
}

// ctpTrigPolicyPullRequest returns a PullRequest that is one of ctp's PullRequests (the three PR labels and the
// controller owner reference of CTP-50, Terms "C's PullRequests"), named name, pointing at the GitRepository
// gitRepoName, and carrying ctpTrigHoldFinalizer.
func ctpTrigPolicyPullRequest(ctp *promoterv1alpha1.ChangeTransferPolicy, name, gitRepoName string) *promoterv1alpha1.PullRequest {
	return &promoterv1alpha1.PullRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ctp.Namespace,
			Labels: map[string]string{
				promoterv1alpha1.PromotionStrategyLabel:    utils.KubeSafeLabel(ctp.Labels[promoterv1alpha1.PromotionStrategyLabel]),
				promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctp.Name),
				promoterv1alpha1.EnvironmentLabel:          utils.KubeSafeLabel(ctp.Spec.ActiveBranch),
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         promoterv1alpha1.GroupVersion.String(),
				Kind:               "ChangeTransferPolicy",
				Name:               ctp.Name,
				UID:                ctp.UID,
				Controller:         new(true),
				BlockOwnerDeletion: new(true),
			}},
			Finalizers: []string{ctpTrigHoldFinalizer},
		},
		Spec: promoterv1alpha1.PullRequestSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: gitRepoName},
			Title:               "made by the conformance suite",
			SourceBranch:        ctp.Spec.ProposedBranch,
			TargetBranch:        ctp.Spec.ActiveBranch,
			MergeSha:            ctp.Status.Proposed.Hydrated.Sha,
			State:               promoterv1alpha1.PullRequestOpen,
		},
	}
}

// ctpTrigAddFault adds an scmserver fault rule and removes it again at cleanup. Scope the rule to one repository
// (by path): every Ginkgo process shares the server.
func ctpTrigAddFault(ctx context.Context, rule scmserver.FaultRule) {
	GinkgoHelper()
	added, err := scmTarget.admin.AddFault(ctx, rule)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func(ctx SpecContext) {
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
			fmt.Sprintf("%s/api/faults/%d", envOr(envSCMAdminURL, defaultSCMAdminURL), added.ID), nil)
		Expect(err).NotTo(HaveOccurred())
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		_ = resp.Body.Close()
	})
}

// ctpTrigHeldPullRequest sets up a policy whose PullRequest only the test writes. With nothing to promote yet
// (setupInitialTestGitRepoOnServer: both branches at the same commit, CTP-45), it creates a PullRequest that is one
// of the policy's PullRequests (the three PR labels, controller owner reference) under the name CTP-47 gives,
// with ctpTrigHoldFinalizer and a gitRepositoryRef that does not exist (so the PullRequest controller never reaches
// the SCM, PR-3), and deletes it at once. The PullRequest controller then releases it (PR-11: no status.id); only
// the test's finalizer keeps it. Any later evaluation stops at PR-10 and writes the status back as it read it with
// Ready True (PR-70), so status fields the test writes stay, while a Ready condition it wrote would not. A hydration then
// gives the policy something to promote. From then on the policy does not change this PullRequest (CTP-48: it is
// Terminating), copies its status (CTP-28) and takes its readiness as the child's (CTP-19b). It carries no
// CTP-on-PR finalizer, so CTP-30 leaves it alone too.
func ctpTrigHeldPullRequest(ctx context.Context, stem string) *ctpTrigEnv {
	GinkgoHelper()
	env := ctpTrigNewEnv(ctx, stem)
	ctpTrigStartPolicy(ctx, env)
	ctp := ctpTrigWaitPolicyReady(ctx, env.key)

	By("creating and deleting a PullRequest that only the test's finalizer keeps")
	pr := ctpTrigPolicyPullRequest(ctp, env.prKey.Name, env.name+"-absent")
	Expect(k8sClient.Create(ctx, pr)).To(Succeed())
	Expect(k8sClient.Delete(ctx, pr)).To(Succeed())
	Eventually(func(g Gomega) {
		var held promoterv1alpha1.PullRequest
		g.Expect(k8sClient.Get(ctx, env.prKey, &held)).To(Succeed())
		g.Expect(held.DeletionTimestamp).NotTo(BeNil())
		g.Expect(held.Finalizers).To(ConsistOf(ctpTrigHoldFinalizer))
		g.Expect(held.Status.ID).To(BeEmpty())
		ready := meta.FindStatusCondition(held.Status.Conditions, string(promoterConditions.Ready))
		g.Expect(ready).NotTo(BeNil())
		g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(ready.ObservedGeneration).To(Equal(held.Generation))
	}, constants.EventuallyTimeout).Should(Succeed())

	By("giving the policy something to promote")
	gitPath, err := os.MkdirTemp("", "*")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = os.RemoveAll(gitPath) })
	drySha, _ := makeChangeAndHydrateRepo(gitPath, env.gitRepo, "", "")
	Eventually(func(g Gomega) {
		ctp := ctpTrigGetPolicy(ctx, g, env.key)
		g.Expect(ctp.Status.Proposed.Dry.Sha).To(Equal(drySha))
		ctpTrigExpectPolicyReady(g, ctp, metav1.ConditionTrue, string(promoterConditions.ReconciliationSuccess), "Reconciliation successful")
		g.Expect(ctp.Status.PullRequest).To(BeNil(), "CTP-28: one PullRequest with empty status.id and status.state")
	}, constants.EventuallyTimeout).Should(Succeed())
	var prs promoterv1alpha1.PullRequestList
	Expect(k8sClient.List(ctx, &prs, ctrlclient.InNamespace(env.key.Namespace),
		ctrlclient.MatchingLabels{promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(env.key.Name)})).To(Succeed())
	Expect(prs.Items).To(HaveLen(1), "CTP-48: the policy must not open another PullRequest")
	return env
}

// ctpTrigExpectPolicyPRStatus waits until the policy's status.pullRequest has id and state (CTP-28).
func ctpTrigExpectPolicyPRStatus(ctx context.Context, key types.NamespacedName, id string, state promoterv1alpha1.PullRequestState) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		ctp := ctpTrigGetPolicy(ctx, g, key)
		g.Expect(ctp.Status.PullRequest).NotTo(BeNil())
		g.Expect(ctp.Status.PullRequest.ID).To(Equal(id))
		g.Expect(ctp.Status.PullRequest.State).To(Equal(state))
	}, constants.EventuallyTimeout).Should(Succeed())
}

// ctpTrigWaitLivePullRequest waits until the policy's PullRequest is open on the SCM and both controllers are done
// with it: the PullRequest's Ready condition is current, its commit message carries the trailers of its status
// (CTP-49), it carries the CTP-on-PR finalizer (CTP-50), and the policy copied its status (CTP-28).
func ctpTrigWaitLivePullRequest(ctx context.Context, env *ctpTrigEnv) *promoterv1alpha1.PullRequest {
	GinkgoHelper()
	var pr promoterv1alpha1.PullRequest
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, env.prKey, &pr)).To(Succeed())
		g.Expect(pr.Status.ID).NotTo(BeEmpty())
		g.Expect(pr.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
		ready := meta.FindStatusCondition(pr.Status.Conditions, string(promoterConditions.Ready))
		g.Expect(ready).NotTo(BeNil())
		g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(ready.ObservedGeneration).To(Equal(pr.Generation))
		g.Expect(pr.Spec.Commit.Message).To(ContainSubstring("Pull-request-id: " + pr.Status.ID + "\n"))
		g.Expect(pr.Finalizers).To(ContainElement(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer))
		ctp := ctpTrigGetPolicy(ctx, g, env.key)
		g.Expect(ctp.Status.PullRequest).NotTo(BeNil())
		g.Expect(ctp.Status.PullRequest.ID).To(Equal(pr.Status.ID))
		ctpTrigExpectPolicyReady(g, ctp, metav1.ConditionTrue, string(promoterConditions.ReconciliationSuccess), "Reconciliation successful")
	}, constants.EventuallyTimeout).Should(Succeed())
	return &pr
}

var _ = Describe("ChangeTransferPolicy evaluation triggers", func() {
	It("re-evaluates on CommitStatus create, delete and SHA moves, for every policy on either SHA in any namespace (CTP-71, CTP-25)", func(ctx SpecContext) {
		const key = "trigger-gate"
		env := ctpTrigNewEnv(ctx, "ctp-trig-cs")
		env.ctp.Spec.ActiveCommitStatuses = []promoterv1alpha1.CommitStatusSelector{{Key: key}}
		env.ctp.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{{Key: key}}
		other := ctpTrigCopyEnvTo(ctx, env, ctpTrigOtherNamespace)
		activeSha, proposedSha := ctpTrigDivergeBranches(ctx, env.gitRepo)
		ctpTrigStartPolicy(ctx, env)
		ctpTrigStartPolicy(ctx, other)
		policies := []types.NamespacedName{env.key, other.key}

		// expect waits until both policies report the given phases ("" = no matching CommitStatus).
		expect := func(active, proposed promoterv1alpha1.CommitStatusPhase) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				for _, k := range policies {
					ctp := ctpTrigGetPolicy(ctx, g, k)
					g.Expect(ctp.Status.Active.Hydrated.Sha).To(Equal(activeSha), "policy %s", k)
					g.Expect(ctp.Status.Proposed.Hydrated.Sha).To(Equal(proposedSha), "policy %s", k)
					ctpTrigExpectGate(g, ctp.Status.Active.CommitStatuses, key, active)
					ctpTrigExpectGate(g, ctp.Status.Proposed.CommitStatuses, key, proposed)
				}
			}, constants.EventuallyTimeout).Should(Succeed())
		}

		By("waiting until both policies report the gate as waiting on both sides")
		expect("", "")
		for _, k := range policies {
			ctpTrigWaitPolicyReady(ctx, k)
		}

		By("creating a matching CommitStatus on the proposed SHA in the second namespace")
		cs := ctpTrigCommitStatus(env.name+"-gate", ctpTrigOtherNamespace, other.gitRepo.Name, key, proposedSha, promoterv1alpha1.CommitPhaseSuccess)
		csKey := types.NamespacedName{Namespace: cs.Namespace, Name: cs.Name}
		ctpTrigCreateCommitStatus(ctx, cs)
		expect("", promoterv1alpha1.CommitPhaseSuccess)

		By("moving it from the proposed SHA to the active SHA (old and new SHA both match)")
		ctpTrigMoveCommitStatus(ctx, csKey, activeSha)
		expect(promoterv1alpha1.CommitPhaseSuccess, "")

		By("moving it to a SHA no policy has (only the old SHA matches)")
		unrelated := strings.Repeat("0", 40)
		ctpTrigMoveCommitStatus(ctx, csKey, unrelated)
		expect("", "")

		By("moving it back to the proposed SHA (only the new SHA matches)")
		ctpTrigMoveCommitStatus(ctx, csKey, proposedSha)
		expect("", promoterv1alpha1.CommitPhaseSuccess)

		By("deleting it")
		Expect(k8sClient.Delete(ctx, cs)).To(Succeed())
		expect("", "")
	})

	It("matches a CommitStatus to a selector only when its label equals the key exactly (CTP-25)", func(ctx SpecContext) {
		// The keys contain '.', '_' and consecutive hyphens. A gate stamps its key unchanged into the
		// promoter.argoproj.io/commit-status label (commit-status.md GATE-3), so a CommitStatus labelled with the key
		// stands in for a gate's child. "my.check" and "my_check" differ from "my-check" only in punctuation and must
		// not read its CommitStatus.
		env := ctpTrigNewEnv(ctx, "ctp-trig-keys")
		for _, k := range []string{"soak.time", "my_check", "a--b", "my.check", "my-check"} {
			env.ctp.Spec.ProposedCommitStatuses = append(env.ctp.Spec.ProposedCommitStatuses, promoterv1alpha1.CommitStatusSelector{Key: k})
		}
		ctpTrigStartPolicy(ctx, env)
		ctp := ctpTrigWaitPolicyReady(ctx, env.key)
		sha := ctp.Status.Proposed.Hydrated.Sha

		for i, gate := range []struct {
			key   string
			phase promoterv1alpha1.CommitStatusPhase
		}{
			{"soak.time", promoterv1alpha1.CommitPhaseSuccess},
			{"my_check", promoterv1alpha1.CommitPhaseFailure},
			{"a--b", promoterv1alpha1.CommitPhaseSuccess},
			{"my-check", promoterv1alpha1.CommitPhaseSuccess},
		} {
			ctpTrigCreateCommitStatus(ctx, ctpTrigCommitStatus(fmt.Sprintf("%s-gate-%d", env.name, i), env.key.Namespace, env.gitRepo.Name, gate.key, sha, gate.phase))
		}

		Eventually(func(g Gomega) {
			ctp := ctpTrigGetPolicy(ctx, g, env.key)
			g.Expect(ctp.Status.Proposed.Hydrated.Sha).To(Equal(sha))
			entries := ctp.Status.Proposed.CommitStatuses
			g.Expect(entries).To(HaveLen(5))
			ctpTrigExpectGate(g, entries, "soak.time", promoterv1alpha1.CommitPhaseSuccess)
			ctpTrigExpectGate(g, entries, "my_check", promoterv1alpha1.CommitPhaseFailure)
			ctpTrigExpectGate(g, entries, "a--b", promoterv1alpha1.CommitPhaseSuccess)
			ctpTrigExpectGate(g, entries, "my.check", "")
			ctpTrigExpectGate(g, entries, "my-check", promoterv1alpha1.CommitPhaseSuccess)
			keys := make([]string, 0, len(entries))
			for _, e := range entries {
				keys = append(keys, e.Key)
			}
			g.Expect(keys).To(Equal([]string{"soak.time", "my_check", "a--b", "my.check", "my-check"}), "CTP-25: one entry per selector, in selector order")
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	It("re-evaluates when its PullRequest's spec changes or loses the CTP-on-PR finalizer (CTP-72, CTP-50)", func(ctx SpecContext) {
		env := ctpTrigNewEnv(ctx, "ctp-trig-live")
		ctpTrigStartPolicy(ctx, env)
		ctpTrigWaitPolicyReady(ctx, env.key)
		gitPath, err := os.MkdirTemp("", "*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(gitPath) })
		makeChangeAndHydrateRepo(gitPath, env.gitRepo, "", "")
		pr := ctpTrigWaitLivePullRequest(ctx, env)
		renderedTitle := pr.Spec.Title

		By("changing spec.title (a metadata.generation change): the policy writes its rendered title back")
		patch := fmt.Sprintf(`{"spec":{"title":%q}}`, "changed by the conformance suite")
		Expect(k8sClient.Patch(ctx, pr.DeepCopy(), ctrlclient.RawPatch(types.MergePatchType, []byte(patch)))).To(Succeed())
		Eventually(func(g Gomega) {
			var got promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, env.prKey, &got)).To(Succeed())
			g.Expect(got.Generation).To(BeNumerically(">", pr.Generation))
			g.Expect(got.Spec.Title).To(Equal(renderedTitle))
		}, constants.EventuallyTimeout).Should(Succeed())
		pr = ctpTrigWaitLivePullRequest(ctx, env)

		By("replacing the CTP-on-PR finalizer with another finalizer in one update: the policy adds it back")
		DeferCleanup(func(ctx SpecContext) { ctpTrigRemoveHoldFinalizer(ctx, env.prKey) })
		Eventually(func(g Gomega) {
			var cur promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, env.prKey, &cur)).To(Succeed())
			base := cur.DeepCopy()
			controllerutil.RemoveFinalizer(&cur, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer)
			controllerutil.AddFinalizer(&cur, ctpTrigHoldFinalizer)
			g.Expect(k8sClient.Patch(ctx, &cur, ctrlclient.MergeFromWithOptions(base, ctrlclient.MergeFromWithOptimisticLock{}))).To(Succeed())
		}, constants.EventuallyTimeout).Should(Succeed())
		Eventually(func(g Gomega) {
			var got promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, env.prKey, &got)).To(Succeed())
			g.Expect(got.DeletionTimestamp).To(BeNil())
			g.Expect(got.Finalizers).To(ContainElements(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer, ctpTrigHoldFinalizer),
				"CTP-50: the policy re-adds its finalizer and leaves others' finalizers alone")
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	It("re-evaluates when its PullRequest's id, state or merged SHA change, and clears status.pullRequest for an empty one (CTP-72, CTP-28)", func(ctx SpecContext) {
		env := ctpTrigHeldPullRequest(ctx, "ctp-trig-prstatus")

		By("setting status.state to open with no status.id")
		ctpTrigPatchPRStatus(ctx, env.prKey, map[string]any{"state": "open"})
		ctpTrigExpectPolicyPRStatus(ctx, env.key, "", promoterv1alpha1.PullRequestOpen)

		By("setting status.id for the first time, state unchanged")
		ctpTrigPatchPRStatus(ctx, env.prKey, map[string]any{"id": "41"})
		ctpTrigExpectPolicyPRStatus(ctx, env.key, "41", promoterv1alpha1.PullRequestOpen)

		By("emptying status.id and status.state: the policy removes status.pullRequest instead of copying an empty one")
		ctpTrigPatchHeldPRStatusAndSettle(ctx, env.prKey, map[string]any{"id": nil, "state": nil})
		Eventually(func(g Gomega) {
			ctp := ctpTrigGetPolicy(ctx, g, env.key)
			g.Expect(ctp.Status.PullRequest).To(BeNil())
			ctpTrigExpectPolicyReady(g, ctp, metav1.ConditionTrue, string(promoterConditions.ReconciliationSuccess), "Reconciliation successful")
		}, constants.EventuallyTimeout).Should(Succeed())

		By("moving status.state from open to the terminal merged-or-closed")
		ctpTrigPatchPRStatus(ctx, env.prKey, map[string]any{"id": "42", "state": "open"})
		ctpTrigExpectPolicyPRStatus(ctx, env.key, "42", promoterv1alpha1.PullRequestOpen)
		ctpTrigPatchHeldPRStatusAndSettle(ctx, env.prKey, map[string]any{"state": "merged-or-closed"})
		ctpTrigExpectPolicyPRStatus(ctx, env.key, "42", promoterv1alpha1.PullRequestMergedOrClosed)

		By("moving status.state from merged-or-closed to merged")
		ctpTrigPatchPRStatus(ctx, env.prKey, map[string]any{"state": "merged"})
		ctpTrigExpectPolicyPRStatus(ctx, env.key, "42", promoterv1alpha1.PullRequestMerged)

		By("recording the merged SHA on a PullRequest whose state stays merged")
		mergedSha := strings.Repeat("ab", 20)
		ctpTrigPatchHeldPRStatusAndSettle(ctx, env.prKey, map[string]any{"mergedTargetSha": mergedSha})
		Eventually(func(g Gomega) {
			ctp := ctpTrigGetPolicy(ctx, g, env.key)
			g.Expect(ctp.Status.PullRequest).NotTo(BeNil())
			g.Expect(ctp.Status.PullRequest.ID).To(Equal("42"))
			g.Expect(ctp.Status.PullRequest.State).To(Equal(promoterv1alpha1.PullRequestMerged))
			g.Expect(ctp.Status.PullRequest.MergedTargetSha).To(Equal(mergedSha))
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	It("re-evaluates when its PullRequest's Ready condition fails on a periodic PullRequest evaluation (CTP-72, CTP-19b)", func(ctx SpecContext) {
		// The PullRequest controller re-evaluates an open PullRequest every requeueDuration (pull-request.md PR-81)
		// and then calls find open pull request (PR-23). With that call failing on the SCM, the evaluation fails and
		// its status write changes only the Ready condition's status (C-30, C-31): no generation, finalizer, id or
		// state change, so only CTP-72's Ready trigger requires the policy to evaluate.
		// Background context: the restore registered by setPullRequestRequeueDuration runs after ctx is cancelled.
		setPullRequestRequeueDuration(context.Background(), 2*time.Second)
		env := ctpTrigNewEnv(ctx, "ctp-trig-prfail")
		ctpTrigStartPolicy(ctx, env)
		ctpTrigWaitPolicyReady(ctx, env.key)
		gitPath, err := os.MkdirTemp("", "*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(gitPath) })
		makeChangeAndHydrateRepo(gitPath, env.gitRepo, "", "")
		pr := ctpTrigWaitLivePullRequest(ctx, env)

		By("failing the SCM's find open pull request call for this repository")
		since := time.Now()
		var findOpen scmserver.RequestRecord
		Eventually(func(g Gomega) {
			records, err := scmOps(ctx, env.gitRepo, since)
			g.Expect(err).NotTo(HaveOccurred())
			i := slices.IndexFunc(records, func(r scmserver.RequestRecord) bool { return r.Op == scmOpFindOpen && !r.Git })
			g.Expect(i).To(BeNumerically(">=", 0), "no periodic find open pull request call yet (PR-81)")
			findOpen = records[i]
		}, constants.EventuallyTimeout).Should(Succeed())
		ctpTrigAddFault(ctx, scmserver.FaultRule{
			Provider: findOpen.Provider,
			Method:   findOpen.Method,
			Path:     "^" + regexp.QuoteMeta(findOpen.Path) + "$",
			Status:   http.StatusInternalServerError,
			Message:  "find open pull request fails for the conformance suite",
		})

		By("the policy's Ready condition follows the PullRequest's")
		// CTP-19b with C-33 case 3. Only the part after the Kind is matched: this scenario checks the trigger, and the
		// Kind prefix of the message is checked by the scenario below, with a Terminating child.
		childPart := fmt.Sprintf("%q is not Ready because %q: Reconciliation failed: failed to check for open PR: ",
			env.prKey.Name, string(promoterConditions.ReconciliationError))
		Eventually(func(g Gomega) {
			var got promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, env.prKey, &got)).To(Succeed())
			g.Expect(got.Generation).To(Equal(pr.Generation))
			g.Expect(got.Status.ID).To(Equal(pr.Status.ID))
			g.Expect(got.Status.State).To(Equal(promoterv1alpha1.PullRequestOpen))
			ctp := ctpTrigGetPolicy(ctx, g, env.key)
			ready := meta.FindStatusCondition(ctp.Status.Conditions, string(promoterConditions.Ready))
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.ObservedGeneration).To(Equal(ctp.Generation))
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(ready.Reason).To(Equal(string(promoterConditions.PullRequestNotReady)))
			g.Expect(ready.Message).To(ContainSubstring(childPart))
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	It("re-evaluates when its PullRequest's Ready condition recovers after a finalizer change (CTP-72, CTP-19b)", func(ctx SpecContext) {
		// A Terminating PullRequest that still has an SCM pull request (status.id set) and whose GitRepository is
		// missing keeps the PullRequest controller's finalizer and Ready False (pull-request.md PR-14). Removing that
		// finalizer by hand, as PR-14's message tells a person to, releases it: the PullRequest controller evaluates it
		// (PR-80 item 6) and writes Ready True (PR-10, PR-70). That finalizer is not the CTP-on-PR finalizer and the
		// generation does not change, so only CTP-72's Ready trigger requires the policy to evaluate. The policy does
		// not change a Terminating PullRequest but takes its readiness as the child's (CTP-48, CTP-19b).
		env := ctpTrigNewEnv(ctx, "ctp-trig-prrecover")
		ctpTrigStartPolicy(ctx, env)
		ctp := ctpTrigWaitPolicyReady(ctx, env.key)
		missingRepo := env.name + "-absent"

		By("creating a PullRequest of the policy whose GitRepository does not exist")
		pr := ctpTrigPolicyPullRequest(ctp, env.prKey.Name, missingRepo)
		Expect(k8sClient.Create(ctx, pr)).To(Succeed())
		Eventually(func(g Gomega) {
			var got promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, env.prKey, &got)).To(Succeed())
			g.Expect(got.Finalizers).To(ContainElement(promoterv1alpha1.PullRequestFinalizer))
			ready := meta.FindStatusCondition(got.Status.Conditions, string(promoterConditions.Ready))
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		}, constants.EventuallyTimeout).Should(Succeed())

		By("giving it an SCM pull request ID, then deleting it")
		ctpTrigPatchPRStatus(ctx, env.prKey, map[string]any{"id": "41", "state": "open"})
		ctpTrigExpectPolicyPRStatus(ctx, env.key, "41", promoterv1alpha1.PullRequestOpen)
		Expect(k8sClient.Delete(ctx, pr)).To(Succeed())
		Eventually(func(g Gomega) {
			var got promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, env.prKey, &got)).To(Succeed())
			g.Expect(got.DeletionTimestamp).NotTo(BeNil())
			g.Expect(got.Finalizers).To(ContainElement(promoterv1alpha1.PullRequestFinalizer))
			g.Expect(got.Status.ID).To(Equal("41"))
			ready := meta.FindStatusCondition(got.Status.Conditions, string(promoterConditions.Ready))
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.ObservedGeneration).To(Equal(got.Generation))
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(ready.Message).To(ContainSubstring(fmt.Sprintf("promoter.argoproj.io/GitRepository %q is missing", missingRepo)))
		}, constants.EventuallyTimeout).Should(Succeed())

		By("giving the policy something to promote: the Terminating PullRequest is its not-ready child")
		gitPath, err := os.MkdirTemp("", "*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(gitPath) })
		drySha, _ := makeChangeAndHydrateRepo(gitPath, env.gitRepo, "", "")
		prefix := fmt.Sprintf("PullRequest %q is not Ready because %q: ", env.prKey.Name, string(promoterConditions.ReconciliationError))
		Eventually(func(g Gomega) {
			ctp := ctpTrigGetPolicy(ctx, g, env.key)
			g.Expect(ctp.Status.Proposed.Dry.Sha).To(Equal(drySha))
			ready := meta.FindStatusCondition(ctp.Status.Conditions, string(promoterConditions.Ready))
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.ObservedGeneration).To(Equal(ctp.Generation))
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(ready.Reason).To(Equal(string(promoterConditions.PullRequestNotReady)))
			g.Expect(ready.Message).To(HavePrefix(prefix))
		}, constants.EventuallyTimeout).Should(Succeed())

		By("removing the PullRequest controller's finalizer: its Ready condition recovers and the policy's follows")
		Eventually(func(g Gomega) {
			var cur promoterv1alpha1.PullRequest
			g.Expect(k8sClient.Get(ctx, env.prKey, &cur)).To(Succeed())
			base := cur.DeepCopy()
			if !controllerutil.RemoveFinalizer(&cur, promoterv1alpha1.PullRequestFinalizer) {
				return
			}
			g.Expect(k8sClient.Patch(ctx, &cur, ctrlclient.MergeFromWithOptions(base, ctrlclient.MergeFromWithOptimisticLock{}))).To(Succeed())
		}, constants.EventuallyTimeout).Should(Succeed())
		Eventually(func(g Gomega) {
			ctp := ctpTrigGetPolicy(ctx, g, env.key)
			ctpTrigExpectPolicyReady(g, ctp, metav1.ConditionTrue, string(promoterConditions.ReconciliationSuccess), "Reconciliation successful")
		}, constants.EventuallyTimeout).Should(Succeed())
	})
})
