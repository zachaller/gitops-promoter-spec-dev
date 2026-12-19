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

// Black-box ports of the original PromotionStrategy "upstreamsPending (linear regression guard)" tests.
//
// The original tests called the internal function that decides whether an environment's upstreams are still
// pending. From outside, that decision is the ordering gate: the DependentsSuccessfulCommitStatus child
// CommitStatus (key `dependents-successful`) on each environment's proposed hydrated commit
// (dependents-successful-commit-status.md DSCS-5, DSCS-20 to DSCS-22), which the PromotionStrategy adds to every
// environment's proposed commit statuses (promotion-strategy.md PS-20, PS-40) and so shows in
// status.environments[].proposed.commitStatuses (change-transfer-policy.md CTP-25, PS-30).
//
// Each scenario reuses the DSCS graph fixture (dependentssuccessfulcommitstatus_graph_test.go: newDAGFixture),
// which pushes every environment's active branch, proposed branch and hydrator note before the objects exist, so
// "hydrated", "merged", "no-op" and "healthy" are git and CommitStatus states:
//   - hydratedFor (DSCS terms) is the hydrator note's drySha on the proposed tip (git.md GIT-40 to GIT-42), or
//     else the proposed tip's hydrator.metadata drySha (GIT-20 to GIT-22);
//   - "merged" is active dry == the target dry (the downstream environment's hydratedFor);
//   - a "no-op" environment has a note newer than its proposed dry, and no proposed change (active == proposed);
//   - "healthy" is every active CommitStatus at `success` (DSCS-22).
// The chain is linear (no dependsOn, DSCS-10), as in the original. Every scenario checks the gate CommitStatus,
// the DSCS status.environments[].upstreams snapshots, and the gate as the PromotionStrategy status shows it.
//
// Original titles whose behaviour an existing scenario already checks are not repeated here:
//   - "blocks when not hydrated" (single preceding environment, with notes) -> DSCS graph "uses the upstream's
//     hydrator note as its current dry SHA" and "is pending, with 7-character SHAs, when the upstream's hydrator
//     has not processed the target dry";
//   - "blocks when hydrated but not merged (has real changes)" (single preceding environment) and "blocks when
//     hydrated but not merged" (legacy hydrator) -> DSCS graph "is pending when the upstream is healthy on an
//     older dry and proposes the target without promoting it";
//   - "allows when merged and healthy" (single preceding environment) and "allows when merged" (legacy hydrator)
//     -> DSCS graph "is success when the upstream merged the target dry and is healthy";
//   - "blocks when not hydrated" (legacy hydrator) -> DSCS graph "is pending, with 7-character SHAs, when the
//     upstream's hydrator has not processed the target dry";
//   - "blocks when merged but commit statuses not passing" -> DSCS graph "names the key when the upstream has one
//     active commit status and it is not passing";
//   - "blocks on hydration after recursing through no-ops" -> DSCS graph "names the deeper ancestor when a healthy
//     no-op upstream's own upstream is not ready";
//   - "allows after recursing through no-ops to healthy merged env" -> DSCS graph "is success when a healthy no-op
//     upstream's own upstream is ready";
//   - "blocks when no-op for current commit but has pending changes from previous commit" -> DSCS graph "is
//     pending when the no-op upstream has a proposed change of its own";
//   - "blocks when immediate predecessor hasn't merged" -> DSCS graph "infers a linear chain in list order when
//     no environment declares dependsOn".
//
// Not ported, because no outside client can produce it: the original's preceding environments without a branch
// ("linear-env-0" in the expected reasons). PS-30 writes one status entry per environment, with its branch.
//
// A hydrator note whose drySha equals the proposed tip's metadata drySha gives the same hydratedFor as no note
// (DSCS terms), so the original's with-note and legacy (no notes) rows of the same shape map to one scenario.

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
)

// psGateCase is one ordering-gate scenario: the environments in a linear chain, the environment whose gate is
// checked, the expected pending reason ("" for success) and the expected upstream snapshots (DSCS-20 step 2).
type psGateCase struct {
	envs      []dagEnv
	keys      []string
	branch    string
	reason    string
	upstreams []promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus
}

// psGateNoOp is an environment that has no proposed change (active == proposed at dry) and whose hydrator note
// says it processed target without changing its manifests (a clean no-op, DSCS-21 step 4).
func psGateNoOp(branch, dry, target string) dagEnv {
	return dagMerged(branch, dry).withNote(target)
}

// psGateRun builds the case and checks the gate of c.branch.
func psGateRun(ctx context.Context, c psGateCase) {
	GinkgoHelper()
	f := newDAGFixture(ctx, c.envs, dagOptions{keys: c.keys})
	psGateExpectNotes(f, c.envs)
	if c.reason == "" {
		f.expectSuccess(c.branch)
		psGateExpectInPS(f, c.branch, promoterv1alpha1.CommitPhaseSuccess,
			c.branch+" - all dependent environments promoted and successful")
	} else {
		f.expectPending(c.branch, c.reason)
		psGateExpectInPS(f, c.branch, promoterv1alpha1.CommitPhasePending, c.reason)
	}
	f.expectUpstreams(c.branch, c.upstreams...)
}

// psGateExpectNotes checks the precondition that the PromotionStrategy status reports each environment's hydrator
// note as built (CTP-21 proposed.note, PS-30), so a failing gate check is not a fixture problem.
func psGateExpectNotes(f *dagFixture, envs []dagEnv) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		ps := &promoterv1alpha1.PromotionStrategy{}
		g.Expect(k8sClient.Get(f.ctx, client.ObjectKeyFromObject(f.ps), ps)).To(Succeed())
		for _, env := range envs {
			st := psGateEnvStatus(ps, env.branch)
			g.Expect(st).NotTo(BeNil(), "status.environments has no entry for %q", env.branch)
			g.Expect(st.Proposed.Hydrated.Sha).To(Equal(f.proposedTip[env.branch]))
			g.Expect(st.Proposed.Dry.Sha).To(Equal(env.proposedDry))
			g.Expect(st.Active.Dry.Sha).To(Equal(env.activeDry))
			if env.noteDry == "" {
				g.Expect(st.Proposed.Note).To(BeNil(), "%q has no hydrator note", env.branch)
			} else {
				g.Expect(st.Proposed.Note).NotTo(BeNil(), "%q has a hydrator note", env.branch)
				g.Expect(st.Proposed.Note.DrySha).To(Equal(env.noteDry))
			}
		}
	}, constants.EventuallyTimeout).Should(Succeed())
}

// psGateExpectInPS waits until the PromotionStrategy status shows branch's ordering gate on its proposed side
// with phase and description (PS-20 adds the gate key, CTP-25 reads the gate CommitStatus, PS-30 copies it).
func psGateExpectInPS(f *dagFixture, branch string, phase promoterv1alpha1.CommitStatusPhase, description string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		ps := &promoterv1alpha1.PromotionStrategy{}
		g.Expect(k8sClient.Get(f.ctx, client.ObjectKeyFromObject(f.ps), ps)).To(Succeed())
		st := psGateEnvStatus(ps, branch)
		g.Expect(st).NotTo(BeNil(), "status.environments has no entry for %q", branch)
		g.Expect(st.Proposed.Hydrated.Sha).To(Equal(f.proposedTip[branch]))
		var gate *promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase
		for i := range st.Proposed.CommitStatuses {
			if st.Proposed.CommitStatuses[i].Key == promoterv1alpha1.DependentsSuccessfulCommitStatusKey {
				gate = &st.Proposed.CommitStatuses[i]
			}
		}
		g.Expect(gate).NotTo(BeNil(), "proposed.commitStatuses of %q has no %q entry", branch,
			promoterv1alpha1.DependentsSuccessfulCommitStatusKey)
		g.Expect(gate.Phase).To(Equal(string(phase)))
		g.Expect(gate.Description).To(Equal(description))
	}, constants.EventuallyTimeout).Should(Succeed())
}

func psGateEnvStatus(ps *promoterv1alpha1.PromotionStrategy, branch string) *promoterv1alpha1.EnvironmentStatus {
	for i := range ps.Status.Environments {
		if ps.Status.Environments[i].Branch == branch {
			return &ps.Status.Environments[i]
		}
	}
	return nil
}

var _ = Describe("PromotionStrategy ordering gate", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	// In every case the environment whose gate is checked has a proposed change whose hydrator note is the target
	// dry (dagDryNew, or as stated), so its gate is written (DSCS-5 steps 4 to 6).

	Context("single preceding environment (DSCS-21)", func() {
		DescribeTable("gate of the second environment",
			func(c psGateCase) { psGateRun(ctx, c) },

			// Original: "allows when preceding env is no-op and healthy (base case)".
			Entry("allows when the preceding root environment is a healthy no-op for the target (DSCS-21 steps 4, 5, 7)",
				psGateCase{
					envs: []dagEnv{
						psGateNoOp("dev", dagDryOld, dagDryNew),
						dagProposing("stg", dagDryOld, dagDryNew).withNote(dagDryNew),
					},
					branch:    "stg",
					upstreams: []promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus{sat("dev")},
				}),

			// Original: "blocks when no-op env has unhealthy active commit statuses". The downstream proposes an
			// older dry (COMMIT1) whose hydrator note is the newer COMMIT2, which is the target; the upstream
			// merged COMMIT1, is a no-op for COMMIT2, and its active "argocd-health" is still pending.
			Entry("blocks when the preceding environment is a no-op for the target but its active commit status is pending (DSCS-21 step 5, DSCS-22)",
				psGateCase{
					envs: []dagEnv{
						psGateNoOp("environments/staging", dagDryMid, dagDryNew).
							withStatus("argocd-health", promoterv1alpha1.CommitPhasePending),
						dagProposing("environments/production", dagDryOld, dagDryMid).withNote(dagDryNew),
					},
					keys:   []string{"argocd-health"},
					branch: "environments/production",
					reason: `Waiting for "environments/staging" environment's "argocd-health" commit status to be successful`,
					upstreams: []promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus{
						unsat("environments/staging", `Waiting for "environments/staging" environment's "argocd-health" commit status to be successful`),
					},
				}),

			// Original: "allows when no-op for current commit and previous changes have been merged".
			Entry("allows when the preceding environment merged an earlier dry and is a healthy no-op for the target (DSCS-21 steps 4, 5, 7)",
				psGateCase{
					envs: []dagEnv{
						psGateNoOp("env1", dagDryMid, dagDryNew),
						dagProposing("env2", dagDryOld, dagDryNew).withNote(dagDryNew),
					},
					branch:    "env2",
					upstreams: []promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus{sat("env1")},
				}),

			// Original: "allows when previous env merged newer commit with matching Note.DrySha". The downstream
			// proposes ABC (dagDryMid) but its hydrator has processed DEF (dagDryNew), which the upstream merged.
			Entry("allows when the preceding environment merged the newer dry the downstream's note names and is healthy (DSCS-21 step 3)",
				psGateCase{
					envs: []dagEnv{
						dagMerged("environment/staging", dagDryNew).withNote(dagDryNew),
						dagProposing("environment/production", dagDryOld, dagDryMid).withNote(dagDryNew),
					},
					branch:    "environment/production",
					upstreams: []promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus{sat("environment/staging")},
				}),

			// Original: "blocks when previous env merged newer commit but is unhealthy".
			Entry("blocks when the preceding environment merged the newer dry the downstream's note names but is not healthy (DSCS-21 step 3, DSCS-22)",
				psGateCase{
					envs: []dagEnv{
						dagMerged("environment/staging", dagDryNew).withNote(dagDryNew).
							withStatus(dagHealthKey, promoterv1alpha1.CommitPhasePending),
						dagProposing("environment/production", dagDryOld, dagDryMid).withNote(dagDryNew),
					},
					branch: "environment/production",
					reason: waitingStatus("environment/staging", dagHealthKey),
					upstreams: []promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus{
						unsat("environment/staging", waitingStatus("environment/staging", dagHealthKey)),
					},
				}),
		)
	})

	Context("recursive lookback through no-ops (DSCS-21 step 6)", func() {
		DescribeTable("gate of the third environment",
			func(c psGateCase) { psGateRun(ctx, c) },

			// Original: "blocks on unmerged env after recursing through no-ops".
			Entry("blocks on an environment that proposes the target without merging it, found past a no-op (DSCS-21 steps 4, 6)",
				psGateCase{
					envs: []dagEnv{
						dagProposing("env1", dagDryOld, dagDryNew).withNote(dagDryNew),
						psGateNoOp("env2", dagDryOld, dagDryNew),
						dagProposing("env3", dagDryOld, dagDryNew).withNote(dagDryNew),
					},
					branch: "env3",
					reason: waitingPromoted("env1"),
					upstreams: []promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus{
						unsat("env1", waitingPromoted("env1")),
						unsat("env2", waitingPromoted("env1")),
					},
				}),

			// Original: "blocks on unhealthy env after recursing through no-ops".
			Entry("blocks on an environment that merged the target but is not healthy, found past a no-op (DSCS-21 steps 3, 6)",
				psGateCase{
					envs: []dagEnv{
						dagMerged("env1", dagDryNew).withNote(dagDryNew).
							withStatus(dagHealthKey, promoterv1alpha1.CommitPhasePending),
						psGateNoOp("env2", dagDryOld, dagDryNew),
						dagProposing("env3", dagDryOld, dagDryNew).withNote(dagDryNew),
					},
					branch: "env3",
					reason: waitingStatus("env1", dagHealthKey),
					upstreams: []promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus{
						unsat("env1", waitingStatus("env1", dagHealthKey)),
						unsat("env2", waitingStatus("env1", dagHealthKey)),
					},
				}),

			// Original: "allows when all preceding envs are no-ops (base case)".
			Entry("allows when every preceding environment is a healthy no-op for the target (DSCS-21 steps 6, 7)",
				psGateCase{
					envs: []dagEnv{
						psGateNoOp("env1", dagDryOld, dagDryNew),
						psGateNoOp("env2", dagDryOld, dagDryNew),
						dagProposing("env3", dagDryOld, dagDryNew).withNote(dagDryNew),
					},
					branch:    "env3",
					upstreams: []promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus{sat("env1"), sat("env2")},
				}),

			// Original: "blocks when newer no-op SHA causes all preceding envs to look like no-ops but staging is
			// unhealthy". COMMIT1 (dagDryMid) was promoted to development and staging; COMMIT2 (dagDryNew) is a
			// no-op everywhere. Production proposes COMMIT1, its note names COMMIT2. Staging's health is pending.
			Entry("blocks when a newer no-op dry makes every preceding environment a no-op but staging is not healthy (DSCS-21 step 5)",
				psGateCase{
					envs: []dagEnv{
						psGateNoOp("environments/development", dagDryMid, dagDryNew),
						psGateNoOp("environments/staging", dagDryMid, dagDryNew).
							withStatus(dagHealthKey, promoterv1alpha1.CommitPhasePending),
						dagProposing("environments/production", dagDryOld, dagDryMid).withNote(dagDryNew),
					},
					branch: "environments/production",
					reason: waitingStatus("environments/staging", dagHealthKey),
					upstreams: []promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus{
						sat("environments/development"),
						unsat("environments/staging", waitingStatus("environments/staging", dagHealthKey)),
					},
				}),

			// Original: "allows when newer no-op SHA and all preceding envs are healthy".
			Entry("allows when a newer no-op dry makes every preceding environment a no-op and all are healthy (DSCS-21 steps 5 to 7)",
				psGateCase{
					envs: []dagEnv{
						psGateNoOp("environments/development", dagDryMid, dagDryNew),
						psGateNoOp("environments/staging", dagDryMid, dagDryNew),
						dagProposing("environments/production", dagDryOld, dagDryMid).withNote(dagDryNew),
					},
					branch: "environments/production",
					upstreams: []promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus{
						sat("environments/development"), sat("environments/staging"),
					},
				}),
		)
	})

	Context("immediate predecessor with real changes (DSCS-20 decision, DSCS-21 step 3)", func() {
		DescribeTable("gate of the third environment",
			func(c psGateCase) { psGateRun(ctx, c) },

			// Original: "blocks when immediate predecessor merged but unhealthy".
			Entry("blocks when the immediate predecessor merged the target but is not healthy",
				psGateCase{
					envs: []dagEnv{
						dagMerged("env1", dagDryNew).withNote(dagDryNew),
						dagMerged("env2", dagDryNew).withNote(dagDryNew).
							withStatus(dagHealthKey, promoterv1alpha1.CommitPhasePending),
						dagProposing("env3", dagDryOld, dagDryNew).withNote(dagDryNew),
					},
					branch: "env3",
					reason: waitingStatus("env2", dagHealthKey),
					upstreams: []promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus{
						sat("env1"), unsat("env2", waitingStatus("env2", dagHealthKey)),
					},
				}),

			// Original: "allows when immediate predecessor merged and healthy".
			Entry("allows when the immediate predecessor and its own predecessor merged the target and are healthy",
				psGateCase{
					envs: []dagEnv{
						dagMerged("env1", dagDryNew).withNote(dagDryNew),
						dagMerged("env2", dagDryNew).withNote(dagDryNew),
						dagProposing("env3", dagDryOld, dagDryNew).withNote(dagDryNew),
					},
					branch:    "env3",
					upstreams: []promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus{sat("env1"), sat("env2")},
				}),
		)
	})
})
