package core

import (
	"time"

	"golang.org/x/time/rate"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
)

// Sections of rule C-15 (also the keys of ControllerConfigurationSpec.WorkQueueFor).
const (
	SectionPromotionStrategy                = "promotionStrategy"
	SectionChangeTransferPolicy             = "changeTransferPolicy"
	SectionChangeTransferPolicyHistory      = "changeTransferPolicyHistory"
	SectionPullRequest                      = "pullRequest"
	SectionCommitStatus                     = "commitStatus"
	SectionArgoCDCommitStatus               = "argocdCommitStatus"
	SectionDependentsSuccessfulCommitStatus = "dependentsSuccessfulCommitStatus"
	SectionGitCommitStatus                  = "gitCommitStatus"
	SectionRestoreActiveCommit              = "restoreActiveCommit"
	SectionScheduledCommitStatus            = "scheduledCommitStatus"
	SectionTimedCommitStatus                = "timedCommitStatus"
	SectionWebRequestCommitStatus           = "webRequestCommitStatus"
)

type RateLimiter = workqueue.TypedRateLimiter[reconcile.Request]

// DefaultRateLimiter is used by kinds without a section (C-35): 500ms doubling up to 60s.
func DefaultRateLimiter() RateLimiter {
	return workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](500*time.Millisecond, 60*time.Second)
}

func durOr(s string, def time.Duration) time.Duration {
	if s == "" {
		return def
	}
	d, err := ParseDuration(s)
	if err != nil {
		return def
	}
	return d
}

func limiterFromTypes(fs *v1alpha1.FastSlowRateLimiter, ef *v1alpha1.ExponentialFailureRateLimiter, b *v1alpha1.BucketRateLimiter) RateLimiter {
	switch {
	case fs != nil:
		return workqueue.NewTypedItemFastSlowRateLimiter[reconcile.Request](durOr(fs.FastDelay, time.Second), durOr(fs.SlowDelay, 5*time.Minute), fs.MaxFastAttempts)
	case ef != nil:
		return workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](durOr(ef.BaseDelay, time.Second), durOr(ef.MaxDelay, 5*time.Minute))
	case b != nil:
		return &workqueue.TypedBucketRateLimiter[reconcile.Request]{Limiter: rate.NewLimiter(rate.Limit(b.Qps), b.Bucket)}
	}
	return nil
}

// RateLimiter builds the retry back-off of rule C-15 for a section from the start-up ControllerConfiguration.
func (rt *Runtime) RateLimiter(section string) RateLimiter {
	if rt.Startup == nil {
		return DefaultRateLimiter()
	}
	wq := rt.Startup.Spec.WorkQueueFor(section)
	if wq == nil {
		return DefaultRateLimiter()
	}
	cfg := wq.RateLimiter
	if l := limiterFromTypes(cfg.FastSlow, cfg.ExponentialFailure, cfg.Bucket); l != nil {
		return l
	}
	if len(cfg.MaxOf) > 0 {
		var ls []RateLimiter
		for _, t := range cfg.MaxOf {
			if l := limiterFromTypes(t.FastSlow, t.ExponentialFailure, t.Bucket); l != nil {
				ls = append(ls, l)
			}
		}
		if len(ls) > 0 {
			return workqueue.NewTypedMaxOfRateLimiter(ls...)
		}
	}
	return DefaultRateLimiter()
}

// MaxConcurrent returns spec.<section>.workQueue.maxConcurrentReconciles from start-up (at least 1).
func (rt *Runtime) MaxConcurrent(section string) int {
	if rt.Startup != nil {
		if wq := rt.Startup.Spec.WorkQueueFor(section); wq != nil && wq.MaxConcurrentReconciles > 0 {
			return wq.MaxConcurrentReconciles
		}
	}
	return 1
}

// ControllerOptions returns the controller-runtime options every controller MUST use: the section's rate limiter
// and concurrency (pass "" for kinds without a section), panic recovery, and the classic work queue.
func (rt *Runtime) ControllerOptions(section string) controller.Options {
	o := controller.Options{
		RecoverPanic:     ptr.To(true),
		UsePriorityQueue: ptr.To(false),
	}
	if section == "" {
		o.RateLimiter = DefaultRateLimiter()
		o.MaxConcurrentReconciles = 4
	} else {
		o.RateLimiter = rt.RateLimiter(section)
		o.MaxConcurrentReconciles = rt.MaxConcurrent(section)
	}
	return o
}
