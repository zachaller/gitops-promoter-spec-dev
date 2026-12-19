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

// Black-box scenarios for the DependentsSuccessfulCommitStatus graph and upstream evaluation
// (dependents-successful-commit-status.md DSCS-5, DSCS-10 to DSCS-12, DSCS-20 to DSCS-22, DSCS-41).
//
// Each scenario builds a repository whose branches already hold the state it needs, before the
// PromotionStrategy exists. For every environment it pushes:
//   - the active branch: one commit with hydrator.metadata {drySha, date} (no file when the active dry
//     SHA is empty), so the ChangeTransferPolicy reports status.active.dry.{sha,commitTime} (CTP-21);
//   - the proposed branch "<branch>-next": the active commit itself when there is no proposed change,
//     or a child commit with hydrator.metadata {drySha: proposed} (CTP-21);
//   - optionally a hydrator note on the proposed tip (GIT-40 to GIT-42), which sets proposed.note.drySha;
//
// and creates one CommitStatus per configured key on the active tip, which the ChangeTransferPolicy reports in
// status.active.commitStatuses (CTP-25). Auto-merge is off, so nothing is promoted; the PromotionStrategy copies
// each ChangeTransferPolicy's active and proposed state into its status (PS-30), and the scenario checks the gate
// CommitStatus and status.environments[].upstreams that the DSCS writes from it.
//
// Not ported from the original white-box tests, because no outside client can produce or observe them:
//   - an upstream with no PromotionStrategy status entry (DSCS-21 step 1) and the "previous environment's"
//     wording for an entry with an empty branch (DSCS-22): PS-30 writes one entry per environment, with its branch;
//   - that some PromotionStrategy changes do not trigger an evaluation (DSCS-41 says they "need not"), and that
//     create, delete and generic events pass a predicate: a periodic or retried evaluation cannot be told apart.

import (
	"context"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/git"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/utils"
)

// Full-length dry SHAs with distinct 7-character prefixes, so the shortening of DSCS-21 step 2 is visible.
var (
	dagDryOld = strings.Repeat("a1", 20)
	dagDryMid = strings.Repeat("b2", 20)
	dagDryNew = strings.Repeat("c3", 20)

	dagTimeOld = time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)
	dagTimeNew = time.Date(2024, time.June, 1, 0, 0, 0, 0, time.UTC)
)

const (
	dagHealthKey = "health"
	dagSmokeKey  = "smoke"
)

// dagEnv is one environment of a DSCS scenario.
type dagEnv struct {
	branch    string
	dependsOn []string
	// activeDry is the drySha of the active branch's hydrator.metadata; empty writes no metadata file.
	activeDry string
	// proposedDry is the drySha of the proposed branch. Equal to activeDry: the proposed branch is the active
	// commit (no proposed change).
	proposedDry string
	// noteDry, when non-empty, is a hydrator note on the proposed tip.
	noteDry string
	// activeTime is the active metadata's date; zero means dagTimeOld.
	activeTime time.Time
	// statuses gives the phase of each key's CommitStatus on the active tip; a key not listed is success.
	statuses map[string]promoterv1alpha1.CommitStatusPhase
}

// merged returns an environment that has promoted dry (active and proposed both at dry) and is healthy.
func dagMerged(branch, dry string, dependsOn ...string) dagEnv {
	return dagEnv{branch: branch, dependsOn: dependsOn, activeDry: dry, proposedDry: dry, activeTime: dagTimeNew}
}

// proposing returns an environment whose active branch is at from and whose proposed branch is at to.
func dagProposing(branch, from, to string, dependsOn ...string) dagEnv {
	return dagEnv{branch: branch, dependsOn: dependsOn, activeDry: from, proposedDry: to}
}

func (e dagEnv) withStatus(key string, phase promoterv1alpha1.CommitStatusPhase) dagEnv {
	statuses := map[string]promoterv1alpha1.CommitStatusPhase{}
	for k, v := range e.statuses {
		statuses[k] = v
	}
	statuses[key] = phase
	e.statuses = statuses
	return e
}

func (e dagEnv) withNote(dry string) dagEnv {
	e.noteDry = dry
	return e
}

func (e dagEnv) withActiveTime(t time.Time) dagEnv {
	e.activeTime = t
	return e
}

// dagFixture is a running DSCS scenario.
type dagFixture struct {
	ctx         context.Context
	gitPath     string
	gitRepo     *promoterv1alpha1.GitRepository
	ps          *promoterv1alpha1.PromotionStrategy
	dscs        *promoterv1alpha1.DependentsSuccessfulCommitStatus
	keys        []string
	activeTip   map[string]string
	proposedTip map[string]string
}

type dagOptions struct {
	keys        []string
	urlTemplate string
}

// newDAGFixture pushes the branches for envs, then creates the SCM objects, the active CommitStatuses, the DSCS
// and the PromotionStrategy. Everything is deleted when the scenario ends.
func newDAGFixture(ctx context.Context, envs []dagEnv, opts dagOptions) *dagFixture {
	GinkgoHelper()
	if opts.keys == nil {
		opts.keys = []string{dagHealthKey}
	}
	name, scmSecret, scmProvider, gitRepo, _, _, ps := promotionStrategyResource(ctx, "dscs-graph", "default")

	gitPath, err := os.MkdirTemp("", "*")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = os.RemoveAll(gitPath) })

	f := &dagFixture{
		ctx: ctx, gitPath: gitPath, gitRepo: gitRepo, keys: opts.keys,
		activeTip: map[string]string{}, proposedTip: map[string]string{},
	}
	f.git("clone", testGitRepoCloneURL(gitRepo), ".")
	f.git("config", "user.name", "testuser")
	f.git("config", "user.email", "testemail@test.com")
	notes := false
	var refspecs []string
	for _, env := range envs {
		f.commitEnv(env.branch, env.activeDry, env.proposedDry, env.activeTime)
		if env.noteDry != "" {
			f.git("notes", "--ref="+git.HydratorNotesRef, "add", "-f", "-m",
				fmt.Sprintf(`{"drySha": %q}`, env.noteDry), f.proposedTip[env.branch])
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

	for _, env := range envs {
		for _, key := range opts.keys {
			phase := promoterv1alpha1.CommitPhaseSuccess
			if p, ok := env.statuses[key]; ok {
				phase = p
			}
			f.putActiveStatus(env.branch, key, f.activeTip[env.branch], phase)
		}
	}

	f.dscs = &promoterv1alpha1.DependentsSuccessfulCommitStatus{
		Name:      name,
		Namespace: "default",
		Spec: promoterv1alpha1.DependentsSuccessfulCommitStatusSpec{
			PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
			Key:                  promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
			URL:                  promoterv1alpha1.URLConfig{Template: opts.urlTemplate},
		},
	}
	Expect(k8sClient.Create(ctx, f.dscs)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(ctx, f.dscs) })

	ps.Spec.ProposedCommitStatuses = nil
	ps.Spec.ActiveCommitStatuses = nil
	for _, key := range opts.keys {
		ps.Spec.ActiveCommitStatuses = append(ps.Spec.ActiveCommitStatuses, promoterv1alpha1.CommitStatusSelector{Key: key})
	}
	ps.Spec.Environments = nil
	for _, env := range envs {
		ps.Spec.Environments = append(ps.Spec.Environments, promoterv1alpha1.Environment{
			Branch:    env.branch,
			AutoMerge: ptr.To(false),
			DependsOn: env.dependsOn,
		})
	}
	f.ps = ps
	Expect(k8sClient.Create(ctx, ps)).To(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(ctx, ps) })
	return f
}

// commitEnv writes branch's active commit (an orphan) and, when proposedDry differs from activeDry, a proposed
// child commit, and points the local branches <branch> and <branch>-next at them. It works on a scratch branch, so
// neither local branch is checked out afterwards.
func (f *dagFixture) commitEnv(branch, activeDry, proposedDry string, activeTime time.Time) {
	GinkgoHelper()
	if activeTime.IsZero() {
		activeTime = dagTimeOld
	}
	f.git("checkout", "--orphan", "wip-"+branch)
	f.git("rm", "-rf", "--quiet", "--ignore-unmatch", ".")
	if activeDry != "" {
		f.writeMetadata(activeDry, activeTime)
	}
	f.git("commit", "--allow-empty", "-m", "active "+branch)
	f.activeTip[branch] = f.revParse("HEAD")
	if proposedDry != activeDry {
		f.writeMetadata(proposedDry, dagTimeNew)
		f.git("commit", "--allow-empty", "-m", "proposed "+branch)
	}
	f.proposedTip[branch] = f.revParse("HEAD")
	f.git("branch", "-f", branch, f.activeTip[branch])
	f.git("branch", "-f", branch+"-next", f.proposedTip[branch])
}

// push pushes local branch to origin and, for SCM targets that send no webhooks of their own, sends the push
// webhook a provider would, with the branch's previous tip as "before".
func (f *dagFixture) push(branch, before string) {
	GinkgoHelper()
	f.git("push", "origin", "refs/heads/"+branch)
	sendWebhookForPush(f.ctx, before, branch)
}

func (f *dagFixture) git(args ...string) string {
	GinkgoHelper()
	out, err := runGitCmd(f.ctx, f.gitPath, args...)
	Expect(err).NotTo(HaveOccurred())
	return out
}

func (f *dagFixture) revParse(rev string) string {
	GinkgoHelper()
	return strings.TrimSpace(f.git("rev-parse", rev))
}

func (f *dagFixture) writeMetadata(drySha string, date time.Time) {
	GinkgoHelper()
	content := fmt.Sprintf(`{"drySha": %q, "date": %q}`, drySha, date.Format(time.RFC3339))
	Expect(os.WriteFile(path.Join(f.gitPath, "hydrator.metadata"), []byte(content), 0o600)).To(Succeed())
	f.git("add", "hydrator.metadata")
}

// putActiveStatus creates or updates the CommitStatus for key on branch's active side.
func (f *dagFixture) putActiveStatus(branch, key, sha string, phase promoterv1alpha1.CommitStatusPhase) {
	GinkgoHelper()
	cs := &promoterv1alpha1.CommitStatus{
		Name:      utils.KubeSafeUniqueName(f.gitRepo.Name + "-" + branch + "-" + key),
		Namespace: "default",
	}
	Eventually(func(g Gomega) {
		err := k8sClient.Get(f.ctx, client.ObjectKeyFromObject(cs), cs)
		if k8serrors.IsNotFound(err) {
			cs.Labels = map[string]string{promoterv1alpha1.CommitStatusLabel: key}
			cs.Spec = promoterv1alpha1.CommitStatusSpec{
				RepositoryReference: promoterv1alpha1.ObjectReference{Name: f.gitRepo.Name},
				Sha:                 sha,
				Name:                key,
				Description:         key + " on " + branch,
				Phase:               phase,
			}
			g.Expect(k8sClient.Create(f.ctx, cs)).To(Succeed())
			return
		}
		g.Expect(err).NotTo(HaveOccurred())
		cs.Spec.Sha = sha
		cs.Spec.Phase = phase
		g.Expect(k8sClient.Update(f.ctx, cs)).To(Succeed())
	}, constants.EventuallyTimeout).Should(Succeed())
	DeferCleanup(func() { _ = k8sClient.Delete(f.ctx, cs) })
}

// gateName is the DSCS child CommitStatus for branch (GATE-2).
func (f *dagFixture) gateName(branch string) string {
	return utils.CommitStatusResourceName(f.ctx, f.dscs, branch)
}

// expectGate waits until branch's gate CommitStatus is on the proposed tip with phase and description (DSCS-5).
func (f *dagFixture) expectGate(branch string, phase promoterv1alpha1.CommitStatusPhase, description string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		cs := &promoterv1alpha1.CommitStatus{}
		g.Expect(k8sClient.Get(f.ctx, client.ObjectKey{Namespace: "default", Name: f.gateName(branch)}, cs)).To(Succeed())
		g.Expect(cs.Spec.Sha).To(Equal(f.proposedTip[branch]))
		g.Expect(cs.Spec.Name).To(Equal(promoterv1alpha1.DependentsSuccessfulCommitStatusKey))
		g.Expect(cs.Spec.Phase).To(Equal(phase))
		g.Expect(cs.Spec.Description).To(Equal(description))
	}, constants.EventuallyTimeout).Should(Succeed())
}

func (f *dagFixture) expectSuccess(branch string) {
	GinkgoHelper()
	f.expectGate(branch, promoterv1alpha1.CommitPhaseSuccess, branch+" - all dependent environments promoted and successful")
}

func (f *dagFixture) expectPending(branch, reason string) {
	GinkgoHelper()
	f.expectGate(branch, promoterv1alpha1.CommitPhasePending, reason)
}

// expectUpstreams waits until status.environments[branch].upstreams equals want (DSCS-20).
func (f *dagFixture) expectUpstreams(branch string, want ...promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		dscs := &promoterv1alpha1.DependentsSuccessfulCommitStatus{}
		g.Expect(k8sClient.Get(f.ctx, client.ObjectKeyFromObject(f.dscs), dscs)).To(Succeed())
		var got []promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus
		found := false
		for _, env := range dscs.Status.Environments {
			if env.Branch == branch {
				got, found = env.Upstreams, true
			}
		}
		g.Expect(found).To(BeTrue(), "status.environments has no entry for %q", branch)
		if len(want) == 0 {
			g.Expect(got).To(BeEmpty())
			return
		}
		g.Expect(got).To(Equal(want))
	}, constants.EventuallyTimeout).Should(Succeed())
}

// updatePS applies change to the PromotionStrategy, re-reading on conflict.
func (f *dagFixture) updatePS(change func(*promoterv1alpha1.PromotionStrategy)) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		ps := &promoterv1alpha1.PromotionStrategy{}
		g.Expect(k8sClient.Get(f.ctx, client.ObjectKeyFromObject(f.ps), ps)).To(Succeed())
		change(ps)
		g.Expect(k8sClient.Update(f.ctx, ps)).To(Succeed())
	}, constants.EventuallyTimeout).Should(Succeed())
}

func sat(branch string) promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus {
	return promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus{Branch: branch, Satisfied: true}
}

func unsat(branch, reason string) promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus {
	return promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus{Branch: branch, Reason: reason}
}

func waitingPromoted(branch string) string {
	return fmt.Sprintf("Waiting for %q to be promoted", branch)
}

func waitingHydrator(branch, current string) string {
	cur := "none"
	if current != "" {
		cur = current[:7]
	}
	return fmt.Sprintf("Waiting for hydrator on %q to process dry %s (currently %s)", branch, dagDryNew[:7], cur)
}

func waitingStatus(branch, key string) string {
	return fmt.Sprintf("Waiting for %q environment's %q commit status to be successful", branch, key)
}

var _ = Describe("DependentsSuccessfulCommitStatus graph and upstream evaluation", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("graph (DSCS-10, DSCS-11)", func() {
		It("lists status.environments in spec order and evaluates explicit dependsOn listed before its upstreams", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagProposing("prd", dagDryOld, dagDryNew, "stg"),
				dagMerged("stg", dagDryNew, "dev"),
				dagMerged("dev", dagDryNew),
			}, dagOptions{})
			f.expectSuccess("prd")
			f.expectUpstreams("prd", sat("dev"), sat("stg"))
			Eventually(func(g Gomega) {
				dscs := &promoterv1alpha1.DependentsSuccessfulCommitStatus{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.dscs), dscs)).To(Succeed())
				var branches []string
				for _, env := range dscs.Status.Environments {
					branches = append(branches, env.Branch)
				}
				g.Expect(branches).To(Equal([]string{"prd", "stg", "dev"}))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("uses only explicit dependsOn once any environment declares it: the others are roots", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagProposing("dev", dagDryOld, dagDryNew),
				dagProposing("stg", dagDryOld, dagDryNew),
				dagProposing("prd", dagDryOld, dagDryNew, "dev"),
			}, dagOptions{})
			f.expectSuccess("stg")
			f.expectUpstreams("stg")
			f.expectPending("prd", waitingPromoted("dev"))
			f.expectUpstreams("prd", unsat("dev", waitingPromoted("dev")))
		})

		It("infers a linear chain in list order when no environment declares dependsOn", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryNew),
				dagProposing("stg", dagDryOld, dagDryNew),
				dagProposing("prd", dagDryOld, dagDryNew),
			}, dagOptions{})
			f.expectSuccess("stg")
			f.expectUpstreams("stg", sat("dev"))
			f.expectPending("prd", waitingPromoted("stg"))
			f.expectUpstreams("prd", sat("dev"), unsat("stg", waitingPromoted("stg")))
		})

		It("accepts a diamond where every upstream is declared", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryNew),
				dagMerged("e2e", dagDryNew, "dev"),
				dagMerged("perf", dagDryNew, "dev"),
				dagProposing("prd", dagDryOld, dagDryNew, "e2e", "perf"),
			}, dagOptions{})
			f.expectSuccess("prd")
			f.expectUpstreams("prd", sat("dev"), sat("e2e"), sat("perf"))
		})

		It("cannot be given an empty, duplicate or self-dependent environment list (CRD)", func() {
			base := func(envs ...promoterv1alpha1.Environment) *promoterv1alpha1.PromotionStrategy {
				return &promoterv1alpha1.PromotionStrategy{
					Name:      "dscs-graph-invalid-" + utils.KubeSafeUniqueName(randomString(8)),
					Namespace: "default",
					Spec: promoterv1alpha1.PromotionStrategySpec{
						RepositoryReference: promoterv1alpha1.ObjectReference{Name: "unused"},
						Environments:        envs,
					},
				}
			}
			for _, ps := range []*promoterv1alpha1.PromotionStrategy{
				base(),
				base(promoterv1alpha1.Environment{Branch: "dev"}, promoterv1alpha1.Environment{Branch: "dev"}),
				base(promoterv1alpha1.Environment{Branch: "dev", DependsOn: []string{"dev"}}),
			} {
				err := k8sClient.Create(ctx, ps)
				Expect(err).To(HaveOccurred(), "environments %v", ps.Spec.Environments)
				Expect(k8serrors.IsInvalid(err)).To(BeTrue(), "%v", err)
			}
		})
	})

	Context("URL template (DSCS-12)", func() {
		It("renders DependsOn and DependsOnQuery for a root, a single upstream and a fan-in", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagProposing("dev", dagDryOld, dagDryNew),
				dagProposing("e2e", dagDryOld, dagDryNew, "dev"),
				dagProposing("perf", dagDryOld, dagDryNew, "dev"),
				dagProposing("prd", dagDryOld, dagDryNew, "e2e", "perf"),
			}, dagOptions{urlTemplate: `https://example.com/ui?env={{ .Environment }}` +
				`{{ if .DependsOnQuery }}&{{ .DependsOnQuery }}{{ end }}&n={{ len .DependsOn }}`})
			want := map[string]string{
				"dev":  "https://example.com/ui?env=dev&n=0",
				"e2e":  "https://example.com/ui?env=e2e&env=dev&n=1",
				"prd":  "https://example.com/ui?env=prd&env=e2e&env=perf&n=2",
				"perf": "https://example.com/ui?env=perf&env=dev&n=1",
			}
			for branch, url := range want {
				Eventually(func(g Gomega) {
					cs := &promoterv1alpha1.CommitStatus{}
					g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: f.gateName(branch)}, cs)).To(Succeed())
					g.Expect(cs.Spec.Url).To(Equal(url))
				}, constants.EventuallyTimeout).Should(Succeed())
			}
		})
	})

	Context("active commit statuses of an upstream (DSCS-22)", func() {
		It("is success when every active commit status of the upstream passes", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryNew),
				dagProposing("stg", dagDryOld, dagDryNew),
			}, dagOptions{keys: []string{dagHealthKey, dagSmokeKey}})
			f.expectSuccess("stg")
			f.expectUpstreams("stg", sat("dev"))
		})

		It("names the key when the upstream has one active commit status and it is not passing", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryNew).withStatus(dagHealthKey, promoterv1alpha1.CommitPhasePending),
				dagProposing("stg", dagDryOld, dagDryNew),
			}, dagOptions{})
			f.expectPending("stg", waitingStatus("dev", dagHealthKey))
			f.expectUpstreams("stg", unsat("dev", waitingStatus("dev", dagHealthKey)))
		})

		It("uses the plural reason when the upstream has several active commit statuses", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryNew).withStatus(dagSmokeKey, promoterv1alpha1.CommitPhaseFailure),
				dagProposing("stg", dagDryOld, dagDryNew),
			}, dagOptions{keys: []string{dagHealthKey, dagSmokeKey}})
			reason := `Waiting for "dev" environment's commit statuses to be successful`
			f.expectPending("stg", reason)
			f.expectUpstreams("stg", unsat("dev", reason))
		})
	})

	Context("upstream checks (DSCS-20, DSCS-21)", func() {
		It("is success for a root that has a proposed change", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagProposing("dev", dagDryOld, dagDryNew),
				dagMerged("stg", dagDryOld),
			}, dagOptions{})
			f.expectSuccess("dev")
			f.expectUpstreams("dev")
		})

		It("is success when the upstream merged the target dry and is healthy", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryNew),
				dagProposing("stg", dagDryOld, dagDryNew),
			}, dagOptions{})
			f.expectSuccess("stg")
		})

		It("is pending when the upstream is healthy on an older dry and proposes the target without promoting it", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagProposing("dev", dagDryOld, dagDryNew),
				dagProposing("stg", dagDryOld, dagDryNew),
			}, dagOptions{})
			f.expectPending("stg", waitingPromoted("dev"))
			f.expectUpstreams("stg", unsat("dev", waitingPromoted("dev")))
		})

		It("is pending, with 7-character SHAs, when the upstream's hydrator has not processed the target dry", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryOld),
				dagProposing("stg", dagDryOld, dagDryNew),
			}, dagOptions{})
			f.expectPending("stg", waitingHydrator("dev", dagDryOld))
			Expect(waitingHydrator("dev", dagDryOld)).To(Equal(
				`Waiting for hydrator on "dev" to process dry c3c3c3c (currently a1a1a1a)`))
		})

		It("uses the upstream's hydrator note as its current dry SHA", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryOld).withNote(dagDryMid),
				dagProposing("stg", dagDryOld, dagDryNew),
			}, dagOptions{})
			f.expectPending("stg", waitingHydrator("dev", dagDryMid))
		})

		It("says currently none when the upstream has no hydrated dry SHA", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", ""),
				dagProposing("stg", dagDryOld, dagDryNew),
			}, dagOptions{})
			f.expectPending("stg", waitingHydrator("dev", ""))
		})

		It("is pending when the upstream merged the target dry but is not healthy", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryNew).withStatus(dagHealthKey, promoterv1alpha1.CommitPhaseFailure),
				dagProposing("stg", dagDryOld, dagDryNew),
			}, dagOptions{})
			f.expectPending("stg", waitingStatus("dev", dagHealthKey))
		})

		It("is pending when the upstream merged the target dry earlier than this environment's active dry", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryNew),
				dagMerged("stg", dagDryNew).withActiveTime(dagTimeOld),
				dagProposing("prd", dagDryOld, dagDryNew).withActiveTime(dagTimeNew),
			}, dagOptions{})
			reason := "Previous environment's commit is older than current environment's commit"
			f.expectPending("prd", reason)
			f.expectUpstreams("prd", sat("dev"), unsat("stg", reason))
		})
	})

	Context("no-op upstreams (DSCS-21 steps 4 to 6)", func() {
		// stg's hydrator processed the target (note) without changing its manifests: a clean no-op.
		noOp := func() dagEnv { return dagMerged("stg", dagDryOld, "dev").withNote(dagDryNew) }

		It("is success when a healthy no-op upstream's own upstream is ready", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryNew),
				noOp(),
				dagProposing("prd", dagDryOld, dagDryNew, "stg"),
			}, dagOptions{})
			f.expectSuccess("prd")
			f.expectUpstreams("prd", sat("dev"), sat("stg"))
		})

		It("names the deeper ancestor when a healthy no-op upstream's own upstream is not ready", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryOld),
				noOp(),
				dagProposing("prd", dagDryOld, dagDryNew, "stg"),
			}, dagOptions{})
			reason := waitingHydrator("dev", dagDryOld)
			f.expectPending("prd", reason)
			f.expectUpstreams("prd", unsat("dev", reason), unsat("stg", reason))
		})

		It("is pending on the no-op upstream's own commit statuses before looking further", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryOld),
				noOp().withStatus(dagHealthKey, promoterv1alpha1.CommitPhasePending),
				dagProposing("prd", dagDryOld, dagDryNew, "stg"),
			}, dagOptions{})
			f.expectPending("prd", waitingStatus("stg", dagHealthKey))
		})

		It("is pending when the no-op upstream has a proposed change of its own", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryNew),
				dagProposing("stg", dagDryOld, dagDryMid, "dev").withNote(dagDryNew),
				dagProposing("prd", dagDryOld, dagDryNew, "stg"),
			}, dagOptions{})
			f.expectPending("prd", waitingPromoted("stg"))
		})
	})

	Context("fan-in (DSCS-20 decision and snapshot order)", func() {
		It("is pending on the first unsatisfied direct upstream and snapshots ancestors roots first", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryNew),
				dagMerged("e2e", dagDryNew, "dev"),
				dagProposing("perf", dagDryOld, dagDryNew, "dev"),
				dagProposing("prd", dagDryOld, dagDryNew, "e2e", "perf"),
			}, dagOptions{})
			f.expectPending("prd", waitingPromoted("perf"))
			f.expectUpstreams("prd", sat("dev"), sat("e2e"), unsat("perf", waitingPromoted("perf")))
		})

		It("names the upstream whose hydrator has not processed the target", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryNew),
				dagMerged("e2e", dagDryNew, "dev"),
				dagMerged("perf", dagDryOld, "dev"),
				dagProposing("prd", dagDryOld, dagDryNew, "e2e", "perf"),
			}, dagOptions{})
			f.expectPending("prd", waitingHydrator("perf", dagDryOld))
		})

		It("returns the first blocking direct upstream's reason in dependsOn order", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryNew),
				dagProposing("e2e", dagDryOld, dagDryNew, "dev"),
				dagMerged("perf", dagDryNew, "dev").withStatus(dagHealthKey, promoterv1alpha1.CommitPhasePending),
				dagProposing("prd", dagDryOld, dagDryNew, "perf", "e2e"),
			}, dagOptions{})
			f.expectPending("prd", waitingStatus("perf", dagHealthKey))
			f.expectUpstreams("prd",
				sat("dev"),
				unsat("perf", waitingStatus("perf", dagHealthKey)),
				unsat("e2e", waitingPromoted("e2e")))
		})

		It("is pending in an uneven diamond when the long path is not ready though the short one is", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryNew),
				dagMerged("fast", dagDryNew, "dev"),
				dagMerged("canary", dagDryNew, "dev"),
				dagProposing("soak", dagDryOld, dagDryNew, "canary"),
				dagProposing("prd", dagDryOld, dagDryNew, "fast", "soak"),
			}, dagOptions{})
			f.expectPending("prd", waitingPromoted("soak"))
			f.expectUpstreams("prd", sat("dev"), sat("fast"), sat("canary"), unsat("soak", waitingPromoted("soak")))
		})

		It("is success in an uneven diamond when both paths promoted the target and are healthy", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryNew),
				dagMerged("fast", dagDryNew, "dev"),
				dagMerged("canary", dagDryNew, "dev"),
				dagMerged("soak", dagDryNew, "canary"),
				dagProposing("prd", dagDryOld, dagDryNew, "fast", "soak"),
			}, dagOptions{})
			f.expectSuccess("prd")
			f.expectUpstreams("prd", sat("dev"), sat("fast"), sat("canary"), sat("soak"))
		})
	})

	// The ControllerConfiguration's DSCS requeue (5m) is longer than these waits, so each change must
	// reach the DSCS through DSCS-40/DSCS-41.
	Context("when to evaluate (DSCS-41)", func() {
		It("re-evaluates when the PromotionStrategy spec changes", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagProposing("dev", dagDryOld, dagDryNew),
				dagProposing("stg", dagDryOld, dagDryNew),
				dagProposing("prd", dagDryOld, dagDryNew),
			}, dagOptions{})
			f.expectPending("stg", waitingPromoted("dev"))
			By("making prd depend on dev explicitly, which makes stg a root")
			f.updatePS(func(ps *promoterv1alpha1.PromotionStrategy) {
				ps.Spec.Environments[2].DependsOn = []string{"dev"}
			})
			f.expectSuccess("stg")
		})

		It("writes a gate for an environment added to the PromotionStrategy", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagMerged("dev", dagDryNew),
				dagProposing("stg", dagDryOld, dagDryNew),
			}, dagOptions{})
			f.expectSuccess("stg")

			By("pushing a third environment and adding it to the PromotionStrategy")
			f.commitEnv("prd", dagDryOld, dagDryNew, dagTimeOld)
			f.git("push", "origin", "refs/heads/prd", "refs/heads/prd-next")
			f.putActiveStatus("prd", dagHealthKey, f.activeTip["prd"], promoterv1alpha1.CommitPhaseSuccess)
			f.updatePS(func(ps *promoterv1alpha1.PromotionStrategy) {
				ps.Spec.Environments = append(ps.Spec.Environments,
					promoterv1alpha1.Environment{Branch: "prd", AutoMerge: ptr.To(false)})
			})
			f.expectPending("prd", waitingPromoted("stg"))
			f.expectUpstreams("prd", sat("dev"), unsat("stg", waitingPromoted("stg")))
		})

		It("re-evaluates when an upstream's active branch moves", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagProposing("dev", dagDryOld, dagDryNew),
				dagProposing("stg", dagDryOld, dagDryNew),
			}, dagOptions{})
			f.expectPending("stg", waitingPromoted("dev"))

			By("fast-forwarding dev to its proposed commit and reporting it healthy")
			f.putActiveStatus("dev", dagHealthKey, f.proposedTip["dev"], promoterv1alpha1.CommitPhaseSuccess)
			before := f.activeTip["dev"]
			f.git("branch", "-f", "dev", f.proposedTip["dev"])
			f.push("dev", before)
			f.expectSuccess("stg")
		})

		It("moves the gate to a new proposed commit", func() {
			f := newDAGFixture(ctx, []dagEnv{
				dagProposing("dev", dagDryOld, dagDryNew),
				dagMerged("stg", dagDryOld),
			}, dagOptions{})
			f.expectSuccess("dev")

			By("pushing a new commit on dev's proposed branch")
			before := f.proposedTip["dev"]
			f.git("checkout", "dev-next")
			f.writeMetadata(dagDryMid, dagTimeNew)
			f.git("commit", "-m", "proposed dev again")
			f.proposedTip["dev"] = f.revParse("HEAD")
			f.push("dev-next", before)
			f.expectSuccess("dev")
		})
	})
})
