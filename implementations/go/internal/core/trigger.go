package core

import (
	"context"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// Kind names used with Runtime.Trigger.
const (
	KindPromotionStrategy                = "PromotionStrategy"
	KindChangeTransferPolicy             = "ChangeTransferPolicy"
	KindChangeTransferPolicyHistory      = "ChangeTransferPolicyHistory"
	KindPullRequest                      = "PullRequest"
	KindRestoreActiveCommit              = "RestoreActiveCommit"
	KindCommitStatus                     = "CommitStatus"
	KindGitRepository                    = "GitRepository"
	KindScmProvider                      = "ScmProvider"
	KindClusterScmProvider               = "ClusterScmProvider"
	KindControllerConfiguration          = "ControllerConfiguration"
	KindTimedCommitStatus                = "TimedCommitStatus"
	KindArgoCDCommitStatus               = "ArgoCDCommitStatus"
	KindDependentsSuccessfulCommitStatus = "DependentsSuccessfulCommitStatus"
	KindGitCommitStatus                  = "GitCommitStatus"
	KindScheduledCommitStatus            = "ScheduledCommitStatus"
	KindWebRequestCommitStatus           = "WebRequestCommitStatus"
)

// Trigger lets any part of the program ask a controller to evaluate an object soon, without changing the object
// (webhook receiver WH-21, PS nudges PS-50, CTP waking PullRequests PR-83, CTP asking for its CTPH CTP-30, ...).
//
// The controller that owns the kind MUST add rt.Trigger(kind).Source() to its watches (builder.WatchesRawSource).
// Requests made before that controller started are kept and delivered when it starts.
type Trigger struct {
	mu      sync.Mutex
	q       workqueue.TypedRateLimitingInterface[reconcile.Request]
	pending []pendingReq
}

type pendingReq struct {
	req   reconcile.Request
	after time.Duration
}

// Trigger returns the (process-wide, lazily created) trigger of a kind.
func (rt *Runtime) Trigger(kind string) *Trigger {
	rt.triggersMu.Lock()
	defer rt.triggersMu.Unlock()
	if rt.triggers == nil {
		rt.triggers = map[string]*Trigger{}
	}
	t, ok := rt.triggers[kind]
	if !ok {
		t = &Trigger{}
		rt.triggers[kind] = t
	}
	return t
}

// Source is the controller-runtime source that delivers this trigger's requests to the owning controller.
func (t *Trigger) Source() source.Source {
	return source.Func(func(_ context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.q = q
		for _, p := range t.pending {
			if p.after > 0 {
				q.AddAfter(p.req, p.after)
			} else {
				q.Add(p.req)
			}
		}
		t.pending = nil
		return nil
	})
}

// Enqueue asks for an evaluation of namespace/name as soon as possible (not rate limited).
func (t *Trigger) Enqueue(namespace, name string) { t.EnqueueAfter(namespace, name, 0) }

// EnqueueAfter asks for an evaluation of namespace/name after d.
func (t *Trigger) EnqueueAfter(namespace, name string, d time.Duration) {
	req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: name}}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.q == nil {
		if len(t.pending) < 10000 {
			t.pending = append(t.pending, pendingReq{req: req, after: d})
		}
		return
	}
	if d > 0 {
		t.q.AddAfter(req, d)
	} else {
		t.q.Add(req)
	}
}
