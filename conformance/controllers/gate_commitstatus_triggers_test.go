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

// Black-box scenarios for which PromotionStrategy changes make a GitCommitStatus (git-commit-status.md GCS-21), a
// TimedCommitStatus (timed-commit-status.md TCS-41) or a WebRequestCommitStatus (web-request-commit-status.md
// WRCS-52) evaluate, all within the 10 seconds of commit-status.md GATE-40, and for the GitCommitStatus requeue
// duration (GCS-22). They port the original's gitCommitStatus/timedCommitStatus/webRequestCommitStatus
// PromotionStrategy predicate tables and the GitCommitStatus "requeues after the configured requeue duration" test.
//
// Method (that of evaluation_triggers_more_test.go, whose trigMore* PromotionStrategy helpers are reused): the
// PromotionStrategy's orderCommitStatusRef names a DependentsSuccessfulCommitStatus that does not exist, so every
// evaluation of it fails at PS-3 and keeps status.environments as stored (promotion-strategy.md PS-10). The scenario
// writes that status itself through the status subresource, which is how it changes one field of one environment
// (or the number of environments) without a generation change, and it changes the spec (a new gitRepositoryRef name)
// without a status change. No ChangeTransferPolicy is created, and the gates' children have publishTo [] (GATE-7,
// commit-status.md CS-6), so nothing reaches the SCM. Each "reacts" case is observed through an output only an
// evaluation changes, and the gates' periodic re-evaluations are far away:
//   - GitCommitStatus: status.environments (GCS-5 step 7: proposedHydratedSha, activeHydratedSha, targetedSha, phase
//     from the active subject) and its children (GCS-5 step 8, GATE-5). Requeue: 5m (GCS-22, the suite's
//     ControllerConfiguration), except in the requeue scenario.
//   - TimedCommitStatus: status.environments (TCS-4) and its children (TCS-20, TCS-25). Every commit time is in 2020,
//     so every environment is success and the next timed evaluation is 5m away (TCS-42), until the last step, which
//     makes one environment pending.
//   - WebRequestCommitStatus: the child's spec.description, rendered from the whole PromotionStrategy status by
//     spec.descriptionTemplate (WRCS-20, WRCS-12). It is in trigger mode with a trigger expression that is always
//     false, so it never sends a request (WRCS-40, WRCS-42), with requeueDuration 1h (WRCS-50).
//
// Original tests and where they went:
//   - gitcommitstatus, timedcommitstatus and webrequestcommitstatus "passes creates, deletes and generic events",
//     creates and deletes: "re-evaluates when its PromotionStrategy is created or deleted" (one entry per kind).
//     Before the PromotionStrategy is created, the scenario checks for a few seconds that the gate stays failed (which
//     must hold: the PromotionStrategy does not exist), so the first fast retries of C-35 (fastSlow 1s x3 in
//     deploy/base/controllerconfiguration.yaml) are normally over when it is created.
//   - gitcommitstatus "reacts to a spec change", "reacts to an environment being added", "reacts to a change to
//     active hydrated", "reacts to a change to proposed hydrated": "GitCommitStatus re-evaluates when its
//     PromotionStrategy's ...". The "environment being added" step starts from a failed evaluation (an applicable
//     environment had no status entry, GCS-5 step 1), because a GitCommitStatus's output does not depend on an entry
//     that is not applicable; so the first retries of C-35 may also notice the new entry. The step before it, an
//     entry removed, starts from a successful evaluation.
//   - gitcommitstatus "requeues after the configured requeue duration": "GitCommitStatus evaluates again after the
//     ControllerConfiguration's current requeue duration". The requeue duration is lowered to 5s before the
//     GitCommitStatus is created (C-11), and the scenario deletes, then edits, the child out of band: only a later
//     evaluation writes it again (GCS-5 step 8, GATE-6).
//   - timedcommitstatus "reacts to a spec change", "reacts to an environment being added", "reacts to a change to
//     active hydrated": "TimedCommitStatus re-evaluates when its PromotionStrategy's ...".
//   - webrequestcommitstatus "reacts to a spec change", "reacts to an environment being added", "reacts to a change to
//     active hydrated", "reacts to a change to proposed hydrated", "reacts to a change to active dry", "reacts to a
//     change to pull request": "WebRequestCommitStatus re-evaluates when anything in its PromotionStrategy's ...".
//
// Not portable (original test title: reason):
//   - gitcommitstatus, timedcommitstatus and webrequestcommitstatus "passes creates, deletes and generic events", the
//     generic half: generic events are internal to controller-runtime; no outside client can produce one.
//   - gitcommitstatus "drops an update that changes nothing", "drops a change to active dry", "drops a change to pull
//     request", "drops a change to conditions": GCS-21 does not list them, and GCS-22 says the controller "MAY
//     evaluate more often" (an extra evaluation gives the same status anyway).
//   - timedcommitstatus "drops an update that changes nothing", "drops a change to proposed hydrated", "drops a change
//     to active dry", "drops a change to pull request", "drops a change to conditions": TCS-41 does not list them, and
//     TCS-42 says it "MAY evaluate more often".
//   - webrequestcommitstatus "drops an update that changes nothing", "drops a change to conditions": WRCS-52 does not
//     list them (status.conditions is not in status.environments), and WRCS-50 says it "MAY evaluate more often".

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/settings"
	promoterConditions "github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/conditions"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/utils"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// Commit status keys of the three gates.
const (
	gateTrigGCSKey  = "gate-trig-git"
	gateTrigTCSKey  = "gate-trig-timer"
	gateTrigWRCSKey = "gate-trig-web"
)

// gateTrigGCSPass is the active subject the scenarios' GitCommitStatus expression accepts.
const gateTrigGCSPass = "pass"

// gateTrigTCSDuration is the duration of every TimedCommitStatus environment.
const gateTrigTCSDuration = time.Hour

// gateTrigWRCSDescription renders the whole PromotionStrategy status (TPL-7 field names; pullRequest is a nil
// reference when absent, so it is guarded with "with").
const gateTrigWRCSDescription = `{{ range .PromotionStrategy.Status.Environments }}[{{ .Branch }} ad={{ trunc 8 .Active.Dry.Sha }} ` +
	`ah={{ trunc 8 .Active.Hydrated.Sha }} ph={{ trunc 8 .Proposed.Hydrated.Sha }} pr={{ with .PullRequest }}{{ .ID }}{{ end }}]{{ end }}`

// gateTrigOldCommitTime is a commit time long enough ago for every TimedCommitStatus environment to be success.
var gateTrigOldCommitTime = time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)

// gateTrigPSEnv is one entry the scenario writes into a PromotionStrategy's status.environments. Empty strings and a
// zero time are left out.
type gateTrigPSEnv struct {
	branch          string
	activeDrySha    string
	activeSha       string
	activeSubject   string
	activeTime      time.Time
	proposedSha     string
	proposedSubject string
	prID            string
}

// gateTrigGate is a gate object with a Ready condition.
type gateTrigGate interface {
	ctrlclient.Object
	GetConditions() *[]metav1.Condition
}

// gateTrigPromotionStrategy returns trigMorePromotionStrategy's PromotionStrategy (every evaluation fails at PS-3)
// with key in the proposedCommitStatuses of each of the given branches, which makes them the applicable environments
// of key (GATE-30).
func gateTrigPromotionStrategy(name, gitRepoName, key string, applicable ...string) *promoterv1alpha1.PromotionStrategy {
	ps := trigMorePromotionStrategy(name, gitRepoName)
	for i := range ps.Spec.Environments {
		for _, b := range applicable {
			if ps.Spec.Environments[i].Branch == b {
				ps.Spec.Environments[i].ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{{Key: key}}
			}
		}
	}
	return ps
}

// gateTrigPatchPSEnvironments replaces the PromotionStrategy's status.environments with envs, as an outside client
// writing the status subresource.
func gateTrigPatchPSEnvironments(ctx context.Context, key types.NamespacedName, envs []gateTrigPSEnv) {
	GinkgoHelper()
	commit := func(sha, subject string, at time.Time) map[string]any {
		c := map[string]any{}
		if sha != "" {
			c["sha"] = sha
		}
		if subject != "" {
			c["subject"] = subject
		}
		if !at.IsZero() {
			c["commitTime"] = at.UTC().Format(time.RFC3339)
		}
		return c
	}
	list := make([]map[string]any, 0, len(envs))
	for _, e := range envs {
		entry := map[string]any{
			"branch": e.branch,
			"active": map[string]any{
				"dry":      commit(e.activeDrySha, "", time.Time{}),
				"hydrated": commit(e.activeSha, e.activeSubject, e.activeTime),
			},
			"proposed": map[string]any{"hydrated": commit(e.proposedSha, e.proposedSubject, time.Time{})},
		}
		if e.prID != "" {
			entry["pullRequest"] = map[string]any{"id": e.prID, "state": string(promoterv1alpha1.PullRequestOpen)}
		}
		list = append(list, entry)
	}
	data, err := json.Marshal(map[string]any{"status": map[string]any{"environments": list}})
	Expect(err).NotTo(HaveOccurred())
	ps := &promoterv1alpha1.PromotionStrategy{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
	Expect(k8sClient.Status().Patch(ctx, ps, ctrlclient.RawPatch(types.MergePatchType, data))).To(Succeed())
}

// gateTrigPSHolds reports whether the PromotionStrategy's status.environments are exactly envs.
func gateTrigPSHolds(ps *promoterv1alpha1.PromotionStrategy, envs []gateTrigPSEnv) bool {
	if len(ps.Status.Environments) != len(envs) {
		return false
	}
	for i, e := range envs {
		got := ps.Status.Environments[i]
		prID := ""
		if got.PullRequest != nil {
			prID = got.PullRequest.ID
		}
		if got.Branch != e.branch || got.Active.Dry.Sha != e.activeDrySha || got.Active.Hydrated.Sha != e.activeSha ||
			got.Active.Hydrated.Subject != e.activeSubject || !got.Active.Hydrated.CommitTime.Time.Equal(e.activeTime) ||
			got.Proposed.Hydrated.Sha != e.proposedSha || got.Proposed.Hydrated.Subject != e.proposedSubject || prID != e.prID {
			return false
		}
	}
	return true
}

// gateTrigKeepPSEnvironments checks that the PromotionStrategy's status.environments are still envs, what the
// scenario last wrote. Should an evaluation of the PromotionStrategy that read it before that write still have
// written it back, this writes it again and fails this attempt (that repairs the input; it does not trigger anything
// the scenario has not already asked for).
func gateTrigKeepPSEnvironments(ctx context.Context, g Gomega, key types.NamespacedName, envs []gateTrigPSEnv) {
	var ps promoterv1alpha1.PromotionStrategy
	g.Expect(k8sClient.Get(ctx, key, &ps)).To(Succeed())
	if !gateTrigPSHolds(&ps, envs) {
		gateTrigPatchPSEnvironments(ctx, key, envs)
		g.Expect(gateTrigPSHolds(&ps, envs)).To(BeTrue(), "the PromotionStrategy's status.environments were overwritten; written again")
	}
}

// gateTrigFindPSEnv returns the entry of envs for branch.
func gateTrigFindPSEnv(envs []gateTrigPSEnv, branch string) (gateTrigPSEnv, bool) {
	for _, e := range envs {
		if e.branch == branch {
			return e, true
		}
	}
	return gateTrigPSEnv{}, false
}

// gateTrigSha returns a 40-character hex SHA made of c.
func gateTrigSha(c string) string {
	return trigMoreSha(c)
}

// gateTrigCreate creates obj and deletes it at cleanup.
func gateTrigCreate(ctx context.Context, obj ctrlclient.Object) {
	GinkgoHelper()
	Expect(k8sClient.Create(ctx, obj)).To(Succeed())
	key := ctrlclient.ObjectKeyFromObject(obj)
	DeferCleanup(func(ctx SpecContext) {
		fresh := obj.DeepCopyObject().(ctrlclient.Object)
		if err := k8sClient.Get(ctx, key, fresh); err == nil {
			_ = k8sClient.Delete(ctx, fresh)
		}
	})
}

// gateTrigReady reads gate and returns its Ready condition, checking that it is for the current generation (C-30).
func gateTrigReady(ctx context.Context, g Gomega, gate gateTrigGate) *metav1.Condition {
	g.Expect(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(gate), gate)).To(Succeed())
	ready := meta.FindStatusCondition(*gate.GetConditions(), string(promoterConditions.Ready))
	g.Expect(ready).NotTo(BeNil(), "no Ready condition")
	g.Expect(ready.ObservedGeneration).To(Equal(gate.GetGeneration()))
	return ready
}

// gateTrigExpectReady waits until gate's Ready condition has status and a message containing message.
func gateTrigExpectReady(ctx context.Context, gate gateTrigGate, status metav1.ConditionStatus, message string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		ready := gateTrigReady(ctx, g, gate)
		g.Expect(ready.Status).To(Equal(status), "Ready: %s: %s", ready.Reason, ready.Message)
		g.Expect(ready.Message).To(ContainSubstring(message))
	}, constants.EventuallyTimeout).Should(Succeed())
}

// gateTrigChild reads gate's child CommitStatus for branch (GATE-2).
func gateTrigChild(ctx context.Context, gate gateTrigGate, branch string) (*promoterv1alpha1.CommitStatus, error) {
	var child promoterv1alpha1.CommitStatus
	err := k8sClient.Get(ctx, types.NamespacedName{Namespace: gate.GetNamespace(), Name: utils.CommitStatusResourceName(ctx, gate, branch)}, &child)
	return &child, err
}

// gateTrigExpectChild checks gate's child for branch (GATE-5). An empty description is not checked.
func gateTrigExpectChild(ctx context.Context, g Gomega, gate gateTrigGate, branch, sha string, phase promoterv1alpha1.CommitStatusPhase, description, gitRepoName string) {
	child, err := gateTrigChild(ctx, gate, branch)
	g.Expect(err).NotTo(HaveOccurred(), "the child for %s", branch)
	g.Expect(child.Spec.Sha).To(Equal(sha), "the child for %s", branch)
	g.Expect(child.Spec.Phase).To(Equal(phase), "the child for %s", branch)
	g.Expect(child.Spec.RepositoryReference.Name).To(Equal(gitRepoName), "the child for %s", branch)
	if description != "" {
		g.Expect(child.Spec.Description).To(Equal(description), "the child for %s", branch)
	}
}

// gateTrigExpectNoChild checks that gate has no child for branch (GATE-10).
func gateTrigExpectNoChild(ctx context.Context, g Gomega, gate gateTrigGate, branch string) {
	_, err := gateTrigChild(ctx, gate, branch)
	g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "the child for %s still exists: %v", branch, err)
}

// gateTrigChangePSRepository changes the PromotionStrategy's spec.gitRepositoryRef name (a generation change, no
// status change).
func gateTrigChangePSRepository(ctx context.Context, key types.NamespacedName, gitRepoName string) {
	GinkgoHelper()
	var ps promoterv1alpha1.PromotionStrategy
	Expect(k8sClient.Get(ctx, key, &ps)).To(Succeed())
	generation := ps.Generation
	patch := fmt.Sprintf(`{"spec":{"gitRepositoryRef":{"name":%q}}}`, gitRepoName)
	Expect(k8sClient.Patch(ctx, &ps, ctrlclient.RawPatch(types.MergePatchType, []byte(patch)))).To(Succeed())
	Expect(ps.Generation).To(BeNumerically(">", generation))
}

// gateTrigGitCommitStatus returns a GitCommitStatus on the active side whose expression is true for the active subject
// gateTrigGCSPass, with publishTo [].
func gateTrigGitCommitStatus(name, psName string) *promoterv1alpha1.GitCommitStatus {
	return &promoterv1alpha1.GitCommitStatus{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: promoterv1alpha1.GitCommitStatusSpec{
			PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: psName},
			Key:                  gateTrigGCSKey,
			PublishTo:            &[]promoterv1alpha1.CommitStatusPublishTo{},
			Target:               "active",
			Expression:           fmt.Sprintf("Commit.Subject == %q", gateTrigGCSPass),
		},
	}
}

// gateTrigExpectGCS waits until the GitCommitStatus has evaluated psEnvs successfully: one status entry per applicable
// branch, in order (GCS-5 step 7), one child per entry with the proposed SHA (GCS-5 step 8), and a Ready condition
// that is not False. See gateTrigKeepPSEnvironments for psEnvs.
func gateTrigExpectGCS(ctx context.Context, gcs *promoterv1alpha1.GitCommitStatus, psKey types.NamespacedName, psEnvs []gateTrigPSEnv,
	applicable []string, gitRepoName string,
) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		gateTrigKeepPSEnvironments(ctx, g, psKey, psEnvs)
		ready := gateTrigReady(ctx, g, gcs)
		g.Expect(ready.Status).NotTo(Equal(metav1.ConditionFalse), "Ready: %s: %s", ready.Reason, ready.Message)
		g.Expect(gcs.Status.Environments).To(HaveLen(len(applicable)), "status.environments: %+v", gcs.Status.Environments)
		for i, b := range applicable {
			e, ok := gateTrigFindPSEnv(psEnvs, b)
			g.Expect(ok).To(BeTrue(), "the scenario gives every applicable branch a status entry here")
			pass := e.activeSubject == gateTrigGCSPass
			phase := promoterv1alpha1.CommitPhaseFailure
			if pass {
				phase = promoterv1alpha1.CommitPhaseSuccess
			}
			got := gcs.Status.Environments[i]
			g.Expect(got.Branch).To(Equal(b))
			g.Expect(got.ProposedHydratedSha).To(Equal(e.proposedSha), "branch %s", b)
			g.Expect(got.ActiveHydratedSha).To(Equal(e.activeSha), "branch %s", b)
			g.Expect(got.TargetedSha).To(Equal(e.activeSha), "branch %s", b)
			g.Expect(got.Phase).To(Equal(string(phase)), "branch %s", b)
			g.Expect(got.ExpressionResult).To(HaveValue(Equal(pass)), "branch %s", b)
			gateTrigExpectChild(ctx, g, gcs, b, e.proposedSha, phase, "", gitRepoName)
		}
	}, constants.EventuallyTimeout).Should(Succeed())
}

// gateTrigTimedCommitStatus returns a TimedCommitStatus with gateTrigTCSDuration on each branch and publishTo [].
func gateTrigTimedCommitStatus(name, psName string, branches ...string) *promoterv1alpha1.TimedCommitStatus {
	tcs := &promoterv1alpha1.TimedCommitStatus{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: promoterv1alpha1.TimedCommitStatusSpec{
			PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: psName},
			Key:                  gateTrigTCSKey,
			PublishTo:            &[]promoterv1alpha1.CommitStatusPublishTo{},
		},
	}
	for _, b := range branches {
		tcs.Spec.Environments = append(tcs.Spec.Environments, promoterv1alpha1.TimedCommitStatusEnvironments{
			Branch: b, Duration: metav1.Duration{Duration: gateTrigTCSDuration},
		})
	}
	return tcs
}

// gateTrigExpectTCS waits until the TimedCommitStatus reports exactly the branches of its spec that have an active
// hydrated SHA and commit time in psEnvs, in spec order (TCS-4), with a child for each (TCS-20) and none for the
// others (TCS-25). See gateTrigKeepPSEnvironments for psEnvs.
func gateTrigExpectTCS(ctx context.Context, tcs *promoterv1alpha1.TimedCommitStatus, psKey types.NamespacedName, psEnvs []gateTrigPSEnv, gitRepoName string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		gateTrigKeepPSEnvironments(ctx, g, psKey, psEnvs)
		ready := gateTrigReady(ctx, g, tcs)
		g.Expect(ready.Status).NotTo(Equal(metav1.ConditionFalse), "Ready: %s: %s", ready.Reason, ready.Message)
		i := 0
		for _, spec := range tcs.Spec.Environments {
			b := spec.Branch
			e, ok := gateTrigFindPSEnv(psEnvs, b)
			if !ok || e.activeSha == "" || e.activeTime.IsZero() {
				gateTrigExpectNoChild(ctx, g, tcs, b)
				continue
			}
			phase, description := promoterv1alpha1.CommitPhaseSuccess, fmt.Sprintf("Time-based gate requirement met for %s environment", b)
			if time.Since(e.activeTime) < gateTrigTCSDuration {
				phase = promoterv1alpha1.CommitPhasePending
				description = fmt.Sprintf("Waiting for %s duration gate to complete on %s environment", gateTrigTCSDuration, b)
			}
			g.Expect(len(tcs.Status.Environments)).To(BeNumerically(">", i), "status.environments: %+v", tcs.Status.Environments)
			got := tcs.Status.Environments[i]
			g.Expect(got.Branch).To(Equal(b))
			g.Expect(got.Sha).To(Equal(e.activeSha), "branch %s", b)
			g.Expect(got.CommitTime.Time.Equal(e.activeTime)).To(BeTrue(), "branch %s: commitTime %s", b, got.CommitTime)
			g.Expect(got.Phase).To(Equal(string(phase)), "branch %s", b)
			gateTrigExpectChild(ctx, g, tcs, b, e.activeSha, phase, description, gitRepoName)
			i++
		}
		g.Expect(tcs.Status.Environments).To(HaveLen(i), "status.environments: %+v", tcs.Status.Environments)
	}, constants.EventuallyTimeout).Should(Succeed())
}

// gateTrigWebRequestCommitStatus returns a WebRequestCommitStatus that never sends a request (trigger mode, trigger
// expression false; WRCS-40), is always success (WRCS-42, WRCS-45), re-evaluates on its own only after 1h (WRCS-50),
// and renders the whole PromotionStrategy status into its children's description (WRCS-20).
func gateTrigWebRequestCommitStatus(name, psName string) *promoterv1alpha1.WebRequestCommitStatus {
	return &promoterv1alpha1.WebRequestCommitStatus{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: promoterv1alpha1.WebRequestCommitStatusSpec{
			PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: psName},
			Key:                  gateTrigWRCSKey,
			DescriptionTemplate:  gateTrigWRCSDescription,
			PublishTo:            &[]promoterv1alpha1.CommitStatusPublishTo{},
			HTTPRequest: promoterv1alpha1.HTTPRequestSpec{
				// Never requested: the trigger expression is false.
				URLTemplate: "http://127.0.0.1:9/never-requested",
				Method:      "GET",
			},
			Success: promoterv1alpha1.SuccessSpec{When: promoterv1alpha1.WhenWithOutputSpec{Expression: "true"}},
			Mode: promoterv1alpha1.ModeSpec{Trigger: &promoterv1alpha1.TriggerModeSpec{
				RequeueDuration: metav1.Duration{Duration: time.Hour},
				When:            promoterv1alpha1.WhenWithOutputSpec{Expression: "false"},
			}},
		},
	}
}

// gateTrigWRCSRendered is what gateTrigWRCSDescription renders for envs.
func gateTrigWRCSRendered(envs []gateTrigPSEnv) string {
	trunc := func(s string) string {
		if len(s) > 8 {
			return s[:8]
		}
		return s
	}
	var b strings.Builder
	for _, e := range envs {
		fmt.Fprintf(&b, "[%s ad=%s ah=%s ph=%s pr=%s]", e.branch, trunc(e.activeDrySha), trunc(e.activeSha), trunc(e.proposedSha), e.prID)
	}
	return b.String()
}

// gateTrigExpectWRCS waits until the WebRequestCommitStatus, whose only applicable environment is development, has
// evaluated psEnvs successfully: one status entry with the proposed SHA (WRCS-14), and a child whose description
// renders psEnvs (WRCS-20). See gateTrigKeepPSEnvironments for psEnvs.
func gateTrigExpectWRCS(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, psKey types.NamespacedName, psEnvs []gateTrigPSEnv, gitRepoName string) {
	GinkgoHelper()
	dev, ok := gateTrigFindPSEnv(psEnvs, testBranchDevelopment)
	Expect(ok).To(BeTrue(), "the scenario always gives development a status entry")
	Eventually(func(g Gomega) {
		gateTrigKeepPSEnvironments(ctx, g, psKey, psEnvs)
		ready := gateTrigReady(ctx, g, wrcs)
		g.Expect(ready.Status).NotTo(Equal(metav1.ConditionFalse), "Ready: %s: %s", ready.Reason, ready.Message)
		g.Expect(wrcs.Status.Environments).To(HaveLen(1), "status.environments: %+v", wrcs.Status.Environments)
		got := wrcs.Status.Environments[0]
		g.Expect(got.Branch).To(Equal(testBranchDevelopment))
		g.Expect(got.ReportedSha).To(Equal(dev.proposedSha))
		g.Expect(got.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
		gateTrigExpectChild(ctx, g, wrcs, testBranchDevelopment, dev.proposedSha, promoterv1alpha1.CommitPhaseSuccess, gateTrigWRCSRendered(psEnvs), gitRepoName)
	}, constants.EventuallyTimeout).Should(Succeed())
}

// gateTrigSetGitCommitStatusRequeueDuration sets the shared ControllerConfiguration's
// spec.gitCommitStatus.workQueue.requeueDuration to d and restores it at cleanup. The promoter writes the
// ControllerConfiguration's status, so an update can lose the optimistic-lock race: re-read and apply again.
func gateTrigSetGitCommitStatusRequeueDuration(ctx context.Context, d time.Duration) {
	GinkgoHelper()
	key := types.NamespacedName{Namespace: "default", Name: settings.ControllerConfigurationName}
	set := func(ctx context.Context, change func(*promoterv1alpha1.ControllerConfiguration)) {
		Eventually(func(g Gomega) {
			var cc promoterv1alpha1.ControllerConfiguration
			g.Expect(k8sClient.Get(ctx, key, &cc)).To(Succeed())
			change(&cc)
			g.Expect(k8sClient.Update(ctx, &cc)).To(Succeed())
		}, constants.EventuallyTimeout).Should(Succeed())
	}
	var original metav1.Duration
	set(ctx, func(cc *promoterv1alpha1.ControllerConfiguration) {
		original = cc.Spec.GitCommitStatus.WorkQueue.RequeueDuration
		cc.Spec.GitCommitStatus.WorkQueue.RequeueDuration = metav1.Duration{Duration: d}
	})
	DeferCleanup(func(ctx SpecContext) {
		set(ctx, func(cc *promoterv1alpha1.ControllerConfiguration) {
			cc.Spec.GitCommitStatus.WorkQueue.RequeueDuration = original
		})
	})
}

var _ = Describe("Evaluation triggers for Git, Timed and WebRequest commit statuses", func() {
	DescribeTable("re-evaluates when its PromotionStrategy is created or deleted (GATE-40)",
		func(ctx SpecContext, stem string, newGate func(name, psName string) gateTrigGate, notFound func(psName string) string) {
			psName := trigMoreName(stem + "-ps")
			psKey := types.NamespacedName{Namespace: "default", Name: psName}
			gate := newGate(trigMoreName(stem), psName)

			By("creating the gate before its PromotionStrategy: it fails, and keeps failing while the PromotionStrategy does not exist")
			gateTrigCreate(ctx, gate)
			gateTrigExpectReady(ctx, gate, metav1.ConditionFalse, notFound(psName))
			Consistently(func(g Gomega) {
				ready := gateTrigReady(ctx, g, gate)
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse), "Ready: %s: %s", ready.Reason, ready.Message)
				g.Expect(ready.Message).To(ContainSubstring(notFound(psName)))
			}, 5*time.Second, time.Second).Should(Succeed())

			By("creating the PromotionStrategy, with no status and no applicable environment: the gate succeeds with nothing to report")
			trigMoreCreatePromotionStrategy(ctx, trigMorePromotionStrategy(psName, psName+"-repo"))
			gateTrigExpectReady(ctx, gate, metav1.ConditionTrue, "Reconciliation successful")

			By("deleting the PromotionStrategy: the gate fails again")
			Expect(k8sClient.Delete(ctx, &promoterv1alpha1.PromotionStrategy{ObjectMeta: metav1.ObjectMeta{Name: psName, Namespace: "default"}})).To(Succeed())
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, psKey, &promoterv1alpha1.PromotionStrategy{})
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "PS-2: the program puts no finalizer on a PromotionStrategy: %v", err)
			}, constants.EventuallyTimeout).Should(Succeed())
			gateTrigExpectReady(ctx, gate, metav1.ConditionFalse, notFound(psName))
		},
		Entry("GitCommitStatus (GCS-21, GCS-3, GCS-4)", "gate-trig-gcs-life",
			func(name, psName string) gateTrigGate { return gateTrigGitCommitStatus(name, psName) },
			func(psName string) string { return fmt.Sprintf("referenced PromotionStrategy %q not found", psName) }),
		Entry("TimedCommitStatus (TCS-41, TCS-3, TCS-4 step 1)", "gate-trig-tcs-life",
			func(name, psName string) gateTrigGate {
				return gateTrigTimedCommitStatus(name, psName, testBranchDevelopment)
			},
			// TCS-3 fixes only that the description contains the PromotionStrategy's name.
			func(psName string) string { return psName }),
		Entry("WebRequestCommitStatus (WRCS-52, WRCS-3, WRCS-10)", "gate-trig-wrcs-life",
			func(name, psName string) gateTrigGate { return gateTrigWebRequestCommitStatus(name, psName) },
			func(psName string) string { return fmt.Sprintf("referenced PromotionStrategy %q not found", psName) }),
	)

	Context("GitCommitStatus", func() {
		It("re-evaluates when its PromotionStrategy's spec, number of status.environments, or an environment's active or proposed hydrated commit changes (GCS-21, GATE-40, GCS-5, GATE-5)", func(ctx SpecContext) {
			psName := trigMoreName("gate-trig-gcs-ps")
			psKey := types.NamespacedName{Namespace: "default", Name: psName}
			repoA, repoB := psName+"-repo-a", psName+"-repo-b"
			applicable := []string{testBranchDevelopment, testBranchStaging}
			trigMoreCreatePromotionStrategy(ctx, gateTrigPromotionStrategy(psName, repoA, gateTrigGCSKey, applicable...))
			dev := gateTrigPSEnv{branch: testBranchDevelopment, activeSha: gateTrigSha("1"), activeSubject: gateTrigGCSPass, proposedSha: gateTrigSha("2")}
			staging := gateTrigPSEnv{branch: testBranchStaging, activeSha: gateTrigSha("3"), activeSubject: "fail", proposedSha: gateTrigSha("4")}
			envs := []gateTrigPSEnv{dev, staging}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			gcs := gateTrigGitCommitStatus(trigMoreName("gate-trig-gcs"), psName)
			gateTrigCreate(ctx, gcs)
			gateTrigExpectGCS(ctx, gcs, psKey, envs, applicable, repoA)

			By("changing development's active hydrated commit (SHA and subject)")
			dev.activeSha, dev.activeSubject = gateTrigSha("5"), "fail"
			envs = []gateTrigPSEnv{dev, staging}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			gateTrigExpectGCS(ctx, gcs, psKey, envs, applicable, repoA)

			By("changing only staging's active hydrated subject")
			staging.activeSubject = gateTrigGCSPass
			envs = []gateTrigPSEnv{dev, staging}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			gateTrigExpectGCS(ctx, gcs, psKey, envs, applicable, repoA)

			By("changing staging's proposed hydrated SHA (the side the expression does not read; the child's SHA)")
			staging.proposedSha = gateTrigSha("6")
			envs = []gateTrigPSEnv{dev, staging}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			gateTrigExpectGCS(ctx, gcs, psKey, envs, applicable, repoA)

			By("changing the PromotionStrategy's spec.gitRepositoryRef (a generation change; status unchanged): the children follow (GATE-5)")
			gateTrigChangePSRepository(ctx, psKey, repoB)
			gateTrigExpectGCS(ctx, gcs, psKey, envs, applicable, repoB)

			By("removing staging's entry from status.environments (count 2 to 1): the evaluation fails (GCS-5 step 1)")
			envs = []gateTrigPSEnv{dev}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			missing := fmt.Sprintf("environment %q not found in PromotionStrategy status", testBranchStaging)
			Eventually(func(g Gomega) {
				gateTrigKeepPSEnvironments(ctx, g, psKey, envs)
				ready := gateTrigReady(ctx, g, gcs)
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse), "Ready: %s: %s", ready.Reason, ready.Message)
				g.Expect(ready.Message).To(ContainSubstring(missing))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("adding staging's entry back, with new SHAs (count 1 to 2)")
			staging.activeSha, staging.proposedSha = gateTrigSha("7"), gateTrigSha("8")
			envs = []gateTrigPSEnv{dev, staging}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			gateTrigExpectGCS(ctx, gcs, psKey, envs, applicable, repoB)
		})

		It("evaluates again after the ControllerConfiguration's current requeue duration (GCS-22, C-11, GCS-5 step 8, GATE-6)", func(ctx SpecContext) {
			gateTrigSetGitCommitStatusRequeueDuration(ctx, 5*time.Second)
			psName := trigMoreName("gate-trig-gcs-requeue-ps")
			psKey := types.NamespacedName{Namespace: "default", Name: psName}
			repo := psName + "-repo"
			applicable := []string{testBranchDevelopment}
			trigMoreCreatePromotionStrategy(ctx, gateTrigPromotionStrategy(psName, repo, gateTrigGCSKey, applicable...))
			envs := []gateTrigPSEnv{{branch: testBranchDevelopment, activeSha: gateTrigSha("1"), activeSubject: gateTrigGCSPass, proposedSha: gateTrigSha("2")}}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			gcs := gateTrigGitCommitStatus(trigMoreName("gate-trig-gcs-requeue"), psName)
			gateTrigCreate(ctx, gcs)
			gateTrigExpectGCS(ctx, gcs, psKey, envs, applicable, repo)

			By("deleting the child out of band: a later evaluation writes it again")
			child, err := gateTrigChild(ctx, gcs, testBranchDevelopment)
			Expect(err).NotTo(HaveOccurred())
			oldUID := child.UID
			Expect(k8sClient.Delete(ctx, child)).To(Succeed())
			Eventually(func(g Gomega) {
				gateTrigKeepPSEnvironments(ctx, g, psKey, envs)
				got, err := gateTrigChild(ctx, gcs, testBranchDevelopment)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(got.UID).NotTo(Equal(oldUID), "the deleted child is still there")
				gateTrigExpectChild(ctx, g, gcs, testBranchDevelopment, gateTrigSha("2"), promoterv1alpha1.CommitPhaseSuccess, "", repo)
			}, constants.EventuallyTimeout).Should(Succeed())

			By("changing the child's phase out of band: a later evaluation restores it")
			trigMorePatchCommitStatus(ctx, types.NamespacedName{Namespace: gcs.Namespace, Name: utils.CommitStatusResourceName(ctx, gcs, testBranchDevelopment)},
				map[string]any{"spec": map[string]any{"phase": promoterv1alpha1.CommitPhaseFailure}})
			Eventually(func(g Gomega) {
				gateTrigKeepPSEnvironments(ctx, g, psKey, envs)
				gateTrigExpectChild(ctx, g, gcs, testBranchDevelopment, gateTrigSha("2"), promoterv1alpha1.CommitPhaseSuccess, "", repo)
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Context("TimedCommitStatus", func() {
		It("re-evaluates when its PromotionStrategy's spec, or an environment's active hydrated commit, changes, or an environment is added or removed (TCS-41, GATE-40, TCS-4, GATE-5, TCS-25)", func(ctx SpecContext) {
			psName := trigMoreName("gate-trig-tcs-ps")
			psKey := types.NamespacedName{Namespace: "default", Name: psName}
			repoA, repoB := psName+"-repo-a", psName+"-repo-b"
			trigMoreCreatePromotionStrategy(ctx, trigMorePromotionStrategy(psName, repoA))
			dev := gateTrigPSEnv{branch: testBranchDevelopment, activeSha: gateTrigSha("1"), activeTime: gateTrigOldCommitTime}
			envs := []gateTrigPSEnv{dev}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			tcs := gateTrigTimedCommitStatus(trigMoreName("gate-trig-tcs"), psName, testBranchDevelopment, testBranchStaging)
			gateTrigCreate(ctx, tcs)
			gateTrigExpectTCS(ctx, tcs, psKey, envs, repoA)

			By("adding a staging entry to status.environments (count 1 to 2)")
			staging := gateTrigPSEnv{branch: testBranchStaging, activeSha: gateTrigSha("2"), activeTime: gateTrigOldCommitTime}
			envs = []gateTrigPSEnv{dev, staging}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			gateTrigExpectTCS(ctx, tcs, psKey, envs, repoA)

			By("changing development's active hydrated SHA")
			dev.activeSha = gateTrigSha("3")
			envs = []gateTrigPSEnv{dev, staging}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			gateTrigExpectTCS(ctx, tcs, psKey, envs, repoA)

			By("removing the staging entry from status.environments (count 2 to 1): its child is an orphan now")
			envs = []gateTrigPSEnv{dev}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			gateTrigExpectTCS(ctx, tcs, psKey, envs, repoA)

			By("changing the PromotionStrategy's spec.gitRepositoryRef (a generation change; status unchanged): the child follows (GATE-5)")
			gateTrigChangePSRepository(ctx, psKey, repoB)
			gateTrigExpectTCS(ctx, tcs, psKey, envs, repoB)

			// Last, because a pending environment brings the next evaluation within 1 minute (TCS-42).
			By("changing only development's active hydrated commit time, to now: it is pending")
			dev.activeTime = time.Now().UTC().Truncate(time.Second)
			envs = []gateTrigPSEnv{dev}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			gateTrigExpectTCS(ctx, tcs, psKey, envs, repoB)
		})
	})

	Context("WebRequestCommitStatus", func() {
		It("re-evaluates when its PromotionStrategy's spec or anything in its status.environments changes (WRCS-52, GATE-40, WRCS-20, GATE-5)", func(ctx SpecContext) {
			psName := trigMoreName("gate-trig-wrcs-ps")
			psKey := types.NamespacedName{Namespace: "default", Name: psName}
			repoA, repoB := psName+"-repo-a", psName+"-repo-b"
			trigMoreCreatePromotionStrategy(ctx, gateTrigPromotionStrategy(psName, repoA, gateTrigWRCSKey, testBranchDevelopment))
			dev := gateTrigPSEnv{branch: testBranchDevelopment, activeDrySha: gateTrigSha("a"), activeSha: gateTrigSha("1"), proposedSha: gateTrigSha("2")}
			envs := []gateTrigPSEnv{dev}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			wrcs := gateTrigWebRequestCommitStatus(trigMoreName("gate-trig-wrcs"), psName)
			gateTrigCreate(ctx, wrcs)
			gateTrigExpectWRCS(ctx, wrcs, psKey, envs, repoA)

			By("adding a production entry, which is not applicable, to status.environments (count 1 to 2)")
			prod := gateTrigPSEnv{branch: testBranchProduction, activeDrySha: gateTrigSha("b"), activeSha: gateTrigSha("3"), proposedSha: gateTrigSha("4")}
			envs = []gateTrigPSEnv{dev, prod}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			gateTrigExpectWRCS(ctx, wrcs, psKey, envs, repoA)

			By("changing production's active hydrated SHA")
			prod.activeSha = gateTrigSha("5")
			envs = []gateTrigPSEnv{dev, prod}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			gateTrigExpectWRCS(ctx, wrcs, psKey, envs, repoA)

			By("changing development's proposed hydrated SHA (the child's SHA)")
			dev.proposedSha = gateTrigSha("6")
			envs = []gateTrigPSEnv{dev, prod}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			gateTrigExpectWRCS(ctx, wrcs, psKey, envs, repoA)

			By("changing production's active dry SHA")
			prod.activeDrySha = gateTrigSha("c")
			envs = []gateTrigPSEnv{dev, prod}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			gateTrigExpectWRCS(ctx, wrcs, psKey, envs, repoA)

			By("giving production a pull request")
			prod.prID = "17"
			envs = []gateTrigPSEnv{dev, prod}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			gateTrigExpectWRCS(ctx, wrcs, psKey, envs, repoA)

			By("changing production's pull request")
			prod.prID = "18"
			envs = []gateTrigPSEnv{dev, prod}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			gateTrigExpectWRCS(ctx, wrcs, psKey, envs, repoA)

			By("changing the PromotionStrategy's spec.gitRepositoryRef (a generation change; status unchanged): the child follows (GATE-5)")
			gateTrigChangePSRepository(ctx, psKey, repoB)
			gateTrigExpectWRCS(ctx, wrcs, psKey, envs, repoB)

			By("removing the production entry from status.environments (count 2 to 1)")
			envs = []gateTrigPSEnv{dev}
			gateTrigPatchPSEnvironments(ctx, psKey, envs)
			gateTrigExpectWRCS(ctx, wrcs, psKey, envs, repoB)
		})
	})
})
