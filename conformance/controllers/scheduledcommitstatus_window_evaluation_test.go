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

// Black-box ports of the original project's white-box ScheduledCommitStatus window tests
// (scheduledcommitstatus_controller_test.go: the "window evaluation logic" DescribeTable, the mergeWindows Its and
// the evaluateWindows Its). The originals passed a fixed "now" to internal functions. These scenarios cannot set the
// implementation's clock, so every window is built from the real current time:
//   - an *open* window fires once a year, at a whole minute about 10 minutes ago, and stays open for an hour or more;
//   - a *future* window fires once a year, at a whole minute about 30 minutes from now.
// Each cron names a minute, hour, day of month and month (day of week `*`), so it has exactly one fire time per year
// and the window's start, end and next start are known exactly. The phase cannot change while a scenario runs (it
// takes far less than the 20-minute margin). Zones without daylight saving time (UTC, Asia/Tokyo, Pacific/Honolulu)
// are used, so DST changes cannot move a fire time, and building the cron from the start instant's own fields makes
// crossing midnight or a year end harmless.
//
// "Global" windows in the original are spec.allow / spec.exclude of the ScheduledCommitStatus; "local" ones are
// spec.environments[].allow / .exclude. SCS-5 step 2 merges them (global first).
//
// Not portable:
//   - "at exact window start (window 09:00 for 1h, now 09:00)": needs the implementation's evaluation time to be
//     exactly a fire time; a black-box client cannot choose the instant of an evaluation. The half-open rule
//     s ≤ now < s+duration (SCS-10 "open") is checked indirectly: the frequent-cron scenario requires the start
//     to be the latest fire time at or before the evaluation (SCS-11).
//   - "at exact window end (window 09:00 for 1h, now 10:00)": same reason (the evaluation would have to land exactly
//     on start+duration).
//   - "should return nil when both are empty": an environment with no allow and no exclude window, at either level,
//     is rejected by the CRD's CEL rule ("each environment must have at least one allow or exclude window, either
//     per-environment or global"), so the implementation never sees one. The nearest reachable case, exclusions
//     only and no candidate for next (SCS-10 step 3), is checked with an exclusion that never fires.

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/utils"
)

const scsWinKey = "scs-window"

// scsWinNeverCron parses (SCS-20) but never matches (SCS-21): there is no 30 February.
const scsWinNeverCron = "0 0 30 2 *"

// Exact messages of SCS-10.
const (
	scsWinMsgOutside     = "Promotion blocked (outside all allow windows)"
	scsWinMsgNoExclusion = "Promotion allowed (no active exclusion)"
)

func scsWinMsgInside(cron string) string {
	return fmt.Sprintf("Promotion allowed (inside window: cron %s)", cron)
}

func scsWinMsgExcluded(cron string) string {
	return fmt.Sprintf("Promotion blocked by exclusion window (cron: %s)", cron)
}

// scsWinOpenStart is a whole minute about 10 minutes before now: the start of an "open" window.
func scsWinOpenStart() time.Time {
	return time.Now().Add(-10 * time.Minute).Truncate(time.Minute)
}

// scsWinFutureStart is a whole minute about 30 minutes after now: the next start of a "future" window.
func scsWinFutureStart() time.Time {
	return time.Now().Add(30 * time.Minute).Truncate(time.Minute)
}

// scsWinCron returns a cron that fires once a year: at t's minute, hour, day of month and month, in loc (SCS-20).
func scsWinCron(t time.Time, loc *time.Location) string {
	lt := t.In(loc)
	return fmt.Sprintf("%d %d %d %d *", lt.Minute(), lt.Hour(), lt.Day(), int(lt.Month()))
}

// scsWinCronMonthName is scsWinCron with the month written as its name (SCS-20: names are allowed): the same fire
// times, a different string.
func scsWinCronMonthName(t time.Time, loc *time.Location) string {
	lt := t.In(loc)
	return fmt.Sprintf("%d %d %d %s *", lt.Minute(), lt.Hour(), lt.Day(), strings.ToUpper(lt.Month().String()[:3]))
}

func scsWinWindow(cron string, d time.Duration) promoterv1alpha1.CronWindow {
	return promoterv1alpha1.CronWindow{Cron: cron, Duration: metav1.Duration{Duration: d}}
}

func scsWinNew(name, psName string, envs ...promoterv1alpha1.ScheduledEnvironment) *promoterv1alpha1.ScheduledCommitStatus {
	return &promoterv1alpha1.ScheduledCommitStatus{
		Name:      name,
		Namespace: "default",
		Spec: promoterv1alpha1.ScheduledCommitStatusSpec{
			Key:                  scsWinKey,
			PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: psName},
			Environments:         envs,
		},
	}
}

// scsWinCreate creates the SCS and registers its cleanup: delete it, wait until it is gone, then delete the child
// CommitStatuses it wrote (the test API server has no garbage collector).
func scsWinCreate(ctx context.Context, scs *promoterv1alpha1.ScheduledCommitStatus) {
	Expect(k8sClient.Create(ctx, scs)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) {
		Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, scs))).To(Succeed())
		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(scs), &promoterv1alpha1.ScheduledCommitStatus{})
			g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
		}, constants.EventuallyTimeout).Should(Succeed())
		for _, env := range scs.Spec.Environments {
			cs := &promoterv1alpha1.CommitStatus{
				Name:      utils.CommitStatusResourceName(ctx, scs, env.Branch),
				Namespace: scs.Namespace,
			}
			Expect(ctrlclient.IgnoreNotFound(k8sClient.Delete(ctx, cs))).To(Succeed())
		}
	})
}

// scsWinEnvStatus reads the SCS and returns its status entry for branch.
func scsWinEnvStatus(ctx context.Context, g Gomega, scs *promoterv1alpha1.ScheduledCommitStatus, branch string) promoterv1alpha1.ScheduledEnvironmentStatus {
	var current promoterv1alpha1.ScheduledCommitStatus
	g.Expect(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(scs), &current)).To(Succeed())
	for _, env := range current.Status.Environments {
		if env.Branch == branch {
			return env
		}
	}
	g.Expect(current.Status.Environments).To(ContainElement(HaveField("Branch", branch)), "no status entry for %s", branch)
	return promoterv1alpha1.ScheduledEnvironmentStatus{}
}

// scsWinExpectWindow checks an active/next object: exactly the given cron in allow or exclude, and the transition.
func scsWinExpectWindow(g Gomega, what string, ws *promoterv1alpha1.WindowStatus, allow, exclude string, transition time.Time) {
	g.Expect(ws).NotTo(BeNil(), "%s should be set", what)
	g.Expect(ws.Allow).To(Equal(allow), "%s.allow", what)
	g.Expect(ws.Exclude).To(Equal(exclude), "%s.exclude", what)
	g.Expect(ws.Transition).NotTo(BeNil(), "%s.transition", what)
	g.Expect(ws.Transition.UTC()).To(Equal(transition.UTC()), "%s.transition", what)
}

// scsWinExpectEnv checks one environment's status entry and its child CommitStatus (SCS-5 steps 4 and 5).
func scsWinExpectEnv(ctx context.Context, g Gomega, scs *promoterv1alpha1.ScheduledCommitStatus, branch string,
	phase promoterv1alpha1.CommitStatusPhase, message string,
) promoterv1alpha1.ScheduledEnvironmentStatus {
	env := scsWinEnvStatus(ctx, g, scs, branch)
	g.Expect(env.Phase).To(Equal(string(phase)), "phase of %s", branch)
	g.Expect(env.Sha).NotTo(BeEmpty())

	var cs promoterv1alpha1.CommitStatus
	g.Expect(k8sClient.Get(ctx, types.NamespacedName{
		Name: utils.CommitStatusResourceName(ctx, scs, branch), Namespace: scs.Namespace,
	}, &cs)).To(Succeed())
	g.Expect(cs.Spec.Sha).To(Equal(env.Sha))
	g.Expect(cs.Spec.Phase).To(Equal(phase), "CommitStatus phase of %s", branch)
	g.Expect(cs.Spec.Description).To(Equal(message), "CommitStatus description of %s", branch)
	return env
}

// scsWinExpectReadyError waits for Ready=False with the C-31 message holding every given substring.
func scsWinExpectReadyError(ctx context.Context, scs *promoterv1alpha1.ScheduledCommitStatus, contains ...string) {
	Eventually(func(g Gomega) {
		var current promoterv1alpha1.ScheduledCommitStatus
		g.Expect(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(scs), &current)).To(Succeed())
		ready := meta.FindStatusCondition(current.Status.Conditions, "Ready")
		g.Expect(ready).NotTo(BeNil())
		g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(ready.Reason).To(Equal("ReconciliationError"))
		g.Expect(ready.ObservedGeneration).To(Equal(current.Generation))
		g.Expect(ready.Message).To(HavePrefix("Reconciliation failed: "))
		for _, s := range contains {
			g.Expect(ready.Message).To(ContainSubstring(s))
		}
	}, constants.EventuallyTimeout).Should(Succeed())
}

var _ = Describe("ScheduledCommitStatus window evaluation", Ordered, func() {
	var (
		psName      string
		scmSecret   *v1.Secret
		scmProvider *promoterv1alpha1.ScmProvider
		gitRepo     *promoterv1alpha1.GitRepository
		ps          *promoterv1alpha1.PromotionStrategy
	)

	BeforeAll(func(ctx SpecContext) {
		psName, scmSecret, scmProvider, gitRepo, _, _, ps = promotionStrategyResource(ctx, "scs-win", "default")
		declareDependentsSuccessfulGate(ps)
		setupInitialTestGitRepoOnServer(ctx, gitRepo)

		Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
		Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
		Expect(k8sClient.Create(ctx, ps)).To(Succeed())
		createDependentsSuccessfulCommitStatus(ctx, ps)

		DeferCleanup(func(ctx SpecContext) {
			_ = k8sClient.Delete(ctx, &promoterv1alpha1.DependentsSuccessfulCommitStatus{Name: ps.Name, Namespace: ps.Namespace})
			_ = k8sClient.Delete(ctx, ps)
			_ = k8sClient.Delete(ctx, gitRepo)
			_ = k8sClient.Delete(ctx, scmProvider)
			_ = k8sClient.Delete(ctx, scmSecret)
		})

		By("waiting for the PromotionStrategy to report a proposed hydrated SHA for every environment (SCS-5 step 1)")
		Eventually(func(g Gomega) {
			var current promoterv1alpha1.PromotionStrategy
			g.Expect(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(ps), &current)).To(Succeed())
			g.Expect(current.Status.Environments).To(HaveLen(3))
			for _, env := range current.Status.Environments {
				g.Expect(env.Proposed.Hydrated.Sha).NotTo(BeEmpty(), "proposed hydrated sha of %s", env.Branch)
			}
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	// Originals: "inside allow window (Mon 10:00, window Mon-Fri 09:00 for 8h)",
	// "outside allow window (Mon 06:00, window Mon-Fri 09:00 for 8h)", "multiple windows, second one active",
	// "should compute nextTransition for active window", "should compute nextTransition for pending state (next
	// window start)", "should return local when global is empty".
	It("reports success inside an allow window and pending outside, with active/next transitions (SCS-5, SCS-10 steps 4-6)", func(ctx SpecContext) {
		open := scsWinOpenStart()
		future := scsWinFutureStart()
		openCron := scsWinCron(open, time.UTC)
		futureCron := scsWinCron(future, time.UTC)

		scs := scsWinNew(psName+"-allow", psName,
			// Only environment-level ("local") allow windows; spec.allow is empty.
			promoterv1alpha1.ScheduledEnvironment{
				Branch: testBranchDevelopment,
				Allow:  []promoterv1alpha1.CronWindow{scsWinWindow(openCron, 8*time.Hour)},
			},
			promoterv1alpha1.ScheduledEnvironment{
				Branch: testBranchStaging,
				Allow:  []promoterv1alpha1.CronWindow{scsWinWindow(futureCron, 8*time.Hour)},
			},
			// Two windows; the second one is open. The first one's next start (≈ +30m) is earlier than the open
			// window's end (≈ +3h50m), but SCS-10 step 5 only takes exclusion starts and open-allow ends as
			// candidates for next.
			promoterv1alpha1.ScheduledEnvironment{
				Branch: testBranchProduction,
				Allow: []promoterv1alpha1.CronWindow{
					scsWinWindow(futureCron, 4*time.Hour),
					scsWinWindow(openCron, 4*time.Hour),
				},
			},
		)
		scsWinCreate(ctx, scs)

		Eventually(func(g Gomega) {
			By("inside the window: success, active and next are {allow, end of the window}")
			env := scsWinExpectEnv(ctx, g, scs, testBranchDevelopment, promoterv1alpha1.CommitPhaseSuccess, scsWinMsgInside(openCron))
			scsWinExpectWindow(g, "active", env.Active, openCron, "", open.Add(8*time.Hour))
			scsWinExpectWindow(g, "next", env.Next, openCron, "", open.Add(8*time.Hour))

			By("outside all windows: pending, no active, next is {allow, next start}")
			env = scsWinExpectEnv(ctx, g, scs, testBranchStaging, promoterv1alpha1.CommitPhasePending, scsWinMsgOutside)
			g.Expect(env.Active).To(BeNil())
			scsWinExpectWindow(g, "next", env.Next, futureCron, "", future)

			By("second of two windows open: it is active, and next is its end")
			env = scsWinExpectEnv(ctx, g, scs, testBranchProduction, promoterv1alpha1.CommitPhaseSuccess, scsWinMsgInside(openCron))
			scsWinExpectWindow(g, "active", env.Active, openCron, "", open.Add(4*time.Hour))
			scsWinExpectWindow(g, "next", env.Next, openCron, "", open.Add(4*time.Hour))
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	// Original: "should use latest covering occurrence for frequent crons to avoid reconciliation churn".
	It("uses the latest fire time at or before now as the start of a frequent cron's window (SCS-10, SCS-11)", func(ctx SpecContext) {
		const everyMinute = "* * * * *"
		created := time.Now().Truncate(time.Minute)
		scs := scsWinNew(psName+"-frequent", psName, promoterv1alpha1.ScheduledEnvironment{
			Branch: testBranchDevelopment,
			Allow:  []promoterv1alpha1.CronWindow{scsWinWindow(everyMinute, 2*time.Hour)},
		})
		scsWinCreate(ctx, scs)

		Eventually(func(g Gomega) {
			env := scsWinExpectEnv(ctx, g, scs, testBranchDevelopment, promoterv1alpha1.CommitPhaseSuccess, scsWinMsgInside(everyMinute))
			observed := time.Now()
			g.Expect(env.Active).NotTo(BeNil())
			g.Expect(env.Active.Transition).NotTo(BeNil())
			// The start is the latest fire time ≤ the evaluation time: a whole minute between the creation of the
			// SCS and now, not the earliest covering fire time (≈ 2h ago, which would end within a minute).
			start := env.Active.Transition.Add(-2 * time.Hour)
			g.Expect(start.Second()).To(Equal(0))
			g.Expect(start).To(BeTemporally(">=", created))
			g.Expect(start).To(BeTemporally("<=", observed))
			scsWinExpectWindow(g, "active", env.Active, everyMinute, "", env.Active.Transition.Time)
			scsWinExpectWindow(g, "next", env.Next, everyMinute, "", env.Active.Transition.Time)
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	// Originals: "exclusion-only mode, no exclusion active", "exclusion-only mode, exclusion active".
	It("reports success with only closed exclusions and pending with an open one; next is absent without candidates (SCS-10 steps 1-3, SCS-21)", func(ctx SpecContext) {
		open := scsWinOpenStart()
		future := scsWinFutureStart()
		openCron := scsWinCron(open, time.UTC)
		futureCron := scsWinCron(future, time.UTC)

		scs := scsWinNew(psName+"-exclusions", psName,
			promoterv1alpha1.ScheduledEnvironment{
				Branch:  testBranchDevelopment,
				Exclude: []promoterv1alpha1.CronWindow{scsWinWindow(futureCron, time.Hour)},
			},
			promoterv1alpha1.ScheduledEnvironment{
				Branch:  testBranchStaging,
				Exclude: []promoterv1alpha1.CronWindow{scsWinWindow(openCron, time.Hour)},
			},
			// 30 February never comes: the exclusion has no next fire (SCS-21), so there is no candidate.
			promoterv1alpha1.ScheduledEnvironment{
				Branch:  testBranchProduction,
				Exclude: []promoterv1alpha1.CronWindow{scsWinWindow(scsWinNeverCron, time.Hour)},
			},
		)
		scsWinCreate(ctx, scs)

		Eventually(func(g Gomega) {
			By("no open exclusion, no allow windows: success, no active, next is {exclude, next start}")
			env := scsWinExpectEnv(ctx, g, scs, testBranchDevelopment, promoterv1alpha1.CommitPhaseSuccess, scsWinMsgNoExclusion)
			g.Expect(env.Active).To(BeNil())
			scsWinExpectWindow(g, "next", env.Next, "", futureCron, future)

			By("open exclusion: pending, active and next are {exclude, end of the exclusion}")
			env = scsWinExpectEnv(ctx, g, scs, testBranchStaging, promoterv1alpha1.CommitPhasePending, scsWinMsgExcluded(openCron))
			scsWinExpectWindow(g, "active", env.Active, "", openCron, open.Add(time.Hour))
			scsWinExpectWindow(g, "next", env.Next, "", openCron, open.Add(time.Hour))

			By("an exclusion that never fires, no allow windows: success, no active, no next")
			env = scsWinExpectEnv(ctx, g, scs, testBranchProduction, promoterv1alpha1.CommitPhaseSuccess, scsWinMsgNoExclusion)
			g.Expect(env.Active).To(BeNil())
			g.Expect(env.Next).To(BeNil())
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	// Originals: "should return global when local is empty", "should allow promotion when only global allow windows
	// are set and env has none", "should evaluate OR across global + local allow windows", "should block when local
	// exclude is active even with global allow".
	It("applies spec.allow to every environment, ORed with environment allows, and environment excludes still win (SCS-5 step 2)", func(ctx SpecContext) {
		open := scsWinOpenStart()
		future := scsWinFutureStart()
		globalAllow := scsWinCron(open, time.UTC)
		localAllow := scsWinCron(future, time.UTC)
		localExclude := scsWinCron(open.Add(5*time.Minute), time.UTC)

		scs := scsWinNew(psName+"-global-allow", psName,
			promoterv1alpha1.ScheduledEnvironment{Branch: testBranchDevelopment},
			promoterv1alpha1.ScheduledEnvironment{
				Branch: testBranchStaging,
				Allow:  []promoterv1alpha1.CronWindow{scsWinWindow(localAllow, 8*time.Hour)},
			},
			promoterv1alpha1.ScheduledEnvironment{
				Branch:  testBranchProduction,
				Exclude: []promoterv1alpha1.CronWindow{scsWinWindow(localExclude, time.Hour)},
			},
		)
		scs.Spec.Allow = []promoterv1alpha1.CronWindow{scsWinWindow(globalAllow, 2*time.Hour)}
		scsWinCreate(ctx, scs)

		Eventually(func(g Gomega) {
			By("no environment windows: the open global allow window applies")
			env := scsWinExpectEnv(ctx, g, scs, testBranchDevelopment, promoterv1alpha1.CommitPhaseSuccess, scsWinMsgInside(globalAllow))
			scsWinExpectWindow(g, "active", env.Active, globalAllow, "", open.Add(2*time.Hour))
			scsWinExpectWindow(g, "next", env.Next, globalAllow, "", open.Add(2*time.Hour))

			By("global allow open, environment allow closed: success through the global window")
			env = scsWinExpectEnv(ctx, g, scs, testBranchStaging, promoterv1alpha1.CommitPhaseSuccess, scsWinMsgInside(globalAllow))
			scsWinExpectWindow(g, "active", env.Active, globalAllow, "", open.Add(2*time.Hour))
			scsWinExpectWindow(g, "next", env.Next, globalAllow, "", open.Add(2*time.Hour))

			By("global allow open, environment exclude open: the exclusion wins")
			env = scsWinExpectEnv(ctx, g, scs, testBranchProduction, promoterv1alpha1.CommitPhasePending, scsWinMsgExcluded(localExclude))
			scsWinExpectWindow(g, "active", env.Active, "", localExclude, open.Add(5*time.Minute+time.Hour))
			scsWinExpectWindow(g, "next", env.Next, "", localExclude, open.Add(5*time.Minute+time.Hour))
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	// Original: "should block promotion when only global allow windows are set and time is outside".
	It("reports pending when only spec.allow is set and none of its windows is open (SCS-5 step 2, SCS-10 step 6)", func(ctx SpecContext) {
		future := scsWinFutureStart()
		globalAllow := scsWinCron(future, time.UTC)

		scs := scsWinNew(psName+"-global-outside", psName,
			promoterv1alpha1.ScheduledEnvironment{Branch: testBranchDevelopment})
		scs.Spec.Allow = []promoterv1alpha1.CronWindow{scsWinWindow(globalAllow, 8*time.Hour)}
		scsWinCreate(ctx, scs)

		Eventually(func(g Gomega) {
			env := scsWinExpectEnv(ctx, g, scs, testBranchDevelopment, promoterv1alpha1.CommitPhasePending, scsWinMsgOutside)
			g.Expect(env.Active).To(BeNil())
			scsWinExpectWindow(g, "next", env.Next, globalAllow, "", future)
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	// Originals: "should block promotion when only global exclude is set and exclusion is active", "should block when
	// global exclude overrides local allow", "should concatenate global exclude + local allow", "should concatenate
	// global exclude + local exclude".
	It("applies spec.exclude to every environment, before environment excludes, over any allow (SCS-5 step 2, SCS-10 steps 1-2)", func(ctx SpecContext) {
		open := scsWinOpenStart()
		globalExclude := scsWinCron(open, time.UTC)
		// Same fire times and duration as the global exclusion, so both end at the same time; SCS-10 step 1 keeps
		// the first open exclusion on a tie, which is the global one when spec.exclude comes first.
		localExcludeSameEnd := scsWinCronMonthName(open, time.UTC)
		localAllow := scsWinCron(open.Add(5*time.Minute), time.UTC)
		Expect(localExcludeSameEnd).NotTo(Equal(globalExclude))

		scs := scsWinNew(psName+"-global-exclude", psName,
			promoterv1alpha1.ScheduledEnvironment{
				Branch: testBranchDevelopment,
				Allow:  []promoterv1alpha1.CronWindow{scsWinWindow(localAllow, 8*time.Hour)},
			},
			promoterv1alpha1.ScheduledEnvironment{Branch: testBranchStaging},
			promoterv1alpha1.ScheduledEnvironment{
				Branch:  testBranchProduction,
				Exclude: []promoterv1alpha1.CronWindow{scsWinWindow(localExcludeSameEnd, time.Hour)},
			},
		)
		scs.Spec.Exclude = []promoterv1alpha1.CronWindow{scsWinWindow(globalExclude, time.Hour)}
		scsWinCreate(ctx, scs)

		end := open.Add(time.Hour)
		Eventually(func(g Gomega) {
			By("environment allow open, global exclusion open: the exclusion wins")
			env := scsWinExpectEnv(ctx, g, scs, testBranchDevelopment, promoterv1alpha1.CommitPhasePending, scsWinMsgExcluded(globalExclude))
			scsWinExpectWindow(g, "active", env.Active, "", globalExclude, end)
			scsWinExpectWindow(g, "next", env.Next, "", globalExclude, end)

			By("no environment windows: the global exclusion applies")
			env = scsWinExpectEnv(ctx, g, scs, testBranchStaging, promoterv1alpha1.CommitPhasePending, scsWinMsgExcluded(globalExclude))
			scsWinExpectWindow(g, "active", env.Active, "", globalExclude, end)
			scsWinExpectWindow(g, "next", env.Next, "", globalExclude, end)

			By("global and environment exclusions open with the same end: the global one comes first")
			env = scsWinExpectEnv(ctx, g, scs, testBranchProduction, promoterv1alpha1.CommitPhasePending, scsWinMsgExcluded(globalExclude))
			scsWinExpectWindow(g, "active", env.Active, "", globalExclude, end)
			scsWinExpectWindow(g, "next", env.Next, "", globalExclude, end)
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	// Originals: "should use per-window timezone override instead of default", "should use default timezone when
	// window has no override".
	It("reads a window's cron in its own timezone, else in spec.timezone (SCS-10 window zone)", func(ctx SpecContext) {
		tokyo, err := time.LoadLocation("Asia/Tokyo") // UTC+9, no DST
		Expect(err).NotTo(HaveOccurred())
		honolulu, err := time.LoadLocation("Pacific/Honolulu") // UTC-10, no DST
		Expect(err).NotTo(HaveOccurred())

		open := scsWinOpenStart()
		tokyoCron := scsWinCron(open, tokyo)
		honoluluCron := scsWinCron(open, honolulu)
		// The Tokyo wall-clock time read in Honolulu: 19 hours after open, so its next fire.
		lt := open.In(tokyo)
		tokyoCronInHonolulu := time.Date(lt.Year(), lt.Month(), lt.Day(), lt.Hour(), lt.Minute(), 0, 0, honolulu)
		Expect(tokyoCronInHonolulu.Sub(open)).To(Equal(19 * time.Hour))

		tokyoWindow := scsWinWindow(tokyoCron, time.Hour)
		tokyoWindow.Timezone = "Asia/Tokyo"
		scs := scsWinNew(psName+"-timezones", psName,
			promoterv1alpha1.ScheduledEnvironment{
				Branch: testBranchDevelopment,
				Allow:  []promoterv1alpha1.CronWindow{tokyoWindow},
			},
			promoterv1alpha1.ScheduledEnvironment{
				Branch: testBranchStaging,
				Allow:  []promoterv1alpha1.CronWindow{scsWinWindow(honoluluCron, time.Hour)},
			},
			promoterv1alpha1.ScheduledEnvironment{
				Branch: testBranchProduction,
				Allow:  []promoterv1alpha1.CronWindow{scsWinWindow(tokyoCron, time.Hour)},
			},
		)
		scs.Spec.Timezone = "Pacific/Honolulu"
		scsWinCreate(ctx, scs)

		Eventually(func(g Gomega) {
			By("window timezone Asia/Tokyo overrides spec.timezone: open")
			env := scsWinExpectEnv(ctx, g, scs, testBranchDevelopment, promoterv1alpha1.CommitPhaseSuccess, scsWinMsgInside(tokyoCron))
			scsWinExpectWindow(g, "active", env.Active, tokyoCron, "", open.Add(time.Hour))

			By("no window timezone: spec.timezone Pacific/Honolulu applies: open")
			env = scsWinExpectEnv(ctx, g, scs, testBranchStaging, promoterv1alpha1.CommitPhaseSuccess, scsWinMsgInside(honoluluCron))
			scsWinExpectWindow(g, "active", env.Active, honoluluCron, "", open.Add(time.Hour))

			By("the Tokyo cron without a window timezone is read in Pacific/Honolulu: not open yet")
			env = scsWinExpectEnv(ctx, g, scs, testBranchProduction, promoterv1alpha1.CommitPhasePending, scsWinMsgOutside)
			g.Expect(env.Active).To(BeNil())
			scsWinExpectWindow(g, "next", env.Next, tokyoCron, "", tokyoCronInHonolulu)
		}, constants.EventuallyTimeout).Should(Succeed())
	})

	// Original: "should return error for invalid cron expression". (The original's "invalid" is shorter than the
	// CRD's minLength of 9, so the API server would reject it; a longer unparsable string is used.)
	It("fails the evaluation for an unparsable allow cron (SCS-5 step 3, SCS-10, SCS-20, C-31)", func(ctx SpecContext) {
		const badCron = "invalid-cron"
		scs := scsWinNew(psName+"-bad-allow", psName, promoterv1alpha1.ScheduledEnvironment{
			Branch: testBranchDevelopment,
			Allow:  []promoterv1alpha1.CronWindow{scsWinWindow(badCron, time.Hour)},
		})
		scsWinCreate(ctx, scs)

		scsWinExpectReadyError(ctx, scs,
			fmt.Sprintf("failed to evaluate windows for environment %q", testBranchDevelopment),
			fmt.Sprintf("invalid allow cron %q: ", badCron))
	})

	// Original: "should return error for invalid exclusion cron expression". The environment also has an invalid
	// allow cron: SCS-10 checks all exclusions before any allow window, so the exclusion's error is reported.
	It("fails the evaluation for an unparsable exclude cron, checked before allow windows (SCS-5 step 3, SCS-10, SCS-20, C-31)", func(ctx SpecContext) {
		const badExclude = "not-a-cron"
		const badAllow = "invalid-cron"
		scs := scsWinNew(psName+"-bad-exclude", psName, promoterv1alpha1.ScheduledEnvironment{
			Branch:  testBranchDevelopment,
			Allow:   []promoterv1alpha1.CronWindow{scsWinWindow(badAllow, time.Hour)},
			Exclude: []promoterv1alpha1.CronWindow{scsWinWindow(badExclude, time.Hour)},
		})
		scsWinCreate(ctx, scs)

		scsWinExpectReadyError(ctx, scs,
			fmt.Sprintf("failed to evaluate windows for environment %q", testBranchDevelopment),
			fmt.Sprintf("invalid exclude cron %q: ", badExclude))

		var current promoterv1alpha1.ScheduledCommitStatus
		Expect(k8sClient.Get(ctx, ctrlclient.ObjectKeyFromObject(scs), &current)).To(Succeed())
		ready := meta.FindStatusCondition(current.Status.Conditions, "Ready")
		Expect(ready.Message).NotTo(ContainSubstring("invalid allow cron"))
	})
})
