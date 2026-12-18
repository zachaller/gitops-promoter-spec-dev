// Package webhook is the webhook receiver (webhook-receiver.md), owned by module M3.
//
// The lead's main binds the listener on PROMOTER_WEBHOOK_RECEIVER_ADDR (C-7) after the caches have synced and
// serves NewHandler(rt) on it. Evaluations are requested with
// rt.Trigger(core.KindChangeTransferPolicy).Enqueue(namespace, name).
package webhook

import (
	"context"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/types"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
)

// Deferred retry parameters (WH-22).
const (
	retryFirstPause = 100 * time.Millisecond
	retryMaxPause   = 2 * time.Second
	retryWindow     = 15 * time.Second
	maxPending      = 256
	lookupTimeout   = 3 * time.Second
	maxBodyBytes    = 64 << 20
)

// lookupFunc finds the CTPs whose proposed (else active) hydrated SHA is sha (WH-20).
type lookupFunc func(ctx context.Context, sha string) ([]types.NamespacedName, error)

type handler struct {
	lookup  lookupFunc
	trigger func(types.NamespacedName)
	pending atomic.Int64

	ctxMu sync.Mutex
	ctx   context.Context // ends when the program stops
}

// NewHandler returns the receiver's HTTP handler (all paths).
func NewHandler(rt *core.Runtime) http.Handler {
	h := &handler{
		lookup: func(ctx context.Context, sha string) ([]types.NamespacedName, error) {
			return lookupCTPs(ctx, rt, sha)
		},
		trigger: func(n types.NamespacedName) {
			logf.Log.WithName("webhook").Info("triggering ChangeTransferPolicy evaluation", "namespace", n.Namespace, "name", n.Name)
			rt.Trigger(core.KindChangeTransferPolicy).Enqueue(n.Namespace, n.Name)
		},
		ctx: context.Background(),
	}
	if rt != nil && rt.Mgr != nil {
		// Deferred retries end when the program stops (WH-22): tie them to the manager's lifetime.
		ctx, cancel := context.WithCancel(context.Background())
		h.ctx = ctx
		if err := rt.Mgr.Add(manager.RunnableFunc(func(mctx context.Context) error {
			<-mctx.Done()
			cancel()
			return nil
		})); err != nil {
			cancel()
			h.ctx = context.Background()
		}
	}
	return h
}

func (h *handler) baseCtx() context.Context {
	h.ctxMu.Lock()
	defer h.ctxMu.Unlock()
	return h.ctx
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// WH-3
	if r.Method != http.MethodPost {
		http.Error(w, "must be a POST request", http.StatusMethodNotAllowed)
		return
	}
	// WH-4 (header rows), WH-5
	provider := detectFromHeaders(r.Header)
	var body []byte
	readBody := func() bool {
		b, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
		if err != nil {
			http.Error(w, "error reading body", http.StatusInternalServerError)
			return false
		}
		body = b
		return true
	}
	if provider == providerNone {
		// Row 7 (Azure DevOps) needs a non-zero Content-Length and the body (WH-91).
		if r.ContentLength > 0 {
			if !readBody() {
				return
			}
			if isAzureDevOpsBody(body) {
				provider = providerAzureDevOps
			}
		}
		if provider == providerNone {
			http.Error(w, "unable to detect SCM provider from headers", http.StatusBadRequest)
			return
		}
	} else if !readBody() {
		return
	}
	// WH-6
	before := beforeSHA(provider, body)
	if before == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// WH-7
	logf.Log.WithName("webhook").V(1).Info("push received", "provider", int(provider), "before", before)
	h.handlePush(before)
	w.WriteHeader(http.StatusNoContent)
}

// handlePush is WH-20 to WH-22 for one request.
func (h *handler) handlePush(before string) {
	log := logf.Log.WithName("webhook")
	ctx, cancel := context.WithTimeout(h.baseCtx(), lookupTimeout)
	found, err := h.lookup(ctx, before)
	cancel()
	if err == nil && h.act(found) {
		return
	}
	if err != nil {
		log.V(1).Info("CTP lookup failed; scheduling deferred retry", "sha", before, "error", err.Error())
	}
	// WH-22
	if h.pending.Add(1) > maxPending {
		h.pending.Add(-1)
		log.Info("too many pending webhook retries; dropping", "sha", before)
		return
	}
	go h.retry(before)
}

// act applies WH-21 to a lookup result; it reports whether the request is settled (one or more CTPs).
func (h *handler) act(found []types.NamespacedName) bool {
	switch {
	case len(found) == 1:
		h.trigger(found[0])
		return true
	case len(found) > 1:
		return true
	}
	return false
}

func (h *handler) retry(before string) {
	defer h.pending.Add(-1)
	base := h.baseCtx()
	deadline := time.Now().Add(retryWindow)
	pause := retryFirstPause
	for time.Now().Add(pause).Before(deadline) {
		t := time.NewTimer(pause)
		select {
		case <-base.Done():
			t.Stop()
			return
		case <-t.C:
		}
		ctx, cancel := context.WithTimeout(base, lookupTimeout)
		found, err := h.lookup(ctx, before)
		cancel()
		if err == nil && h.act(found) {
			return
		}
		pause *= 2
		if pause > retryMaxPause {
			pause = retryMaxPause
		}
	}
}

// lookupCTPs is WH-20 over the CTPs the program can see (the cache is already filtered by C-14/C-21/C-22).
func lookupCTPs(ctx context.Context, rt *core.Runtime, sha string) ([]types.NamespacedName, error) {
	list := &v1alpha1.ChangeTransferPolicyList{}
	if err := rt.Client.List(ctx, list); err != nil {
		return nil, err
	}
	var proposed, active []types.NamespacedName
	for i := range list.Items {
		c := &list.Items[i]
		if !rt.Visible(c) {
			continue
		}
		n := types.NamespacedName{Namespace: c.Namespace, Name: c.Name}
		if c.Status.Proposed.Hydrated.Sha == sha {
			proposed = append(proposed, n)
		}
		if c.Status.Active.Hydrated.Sha == sha {
			active = append(active, n)
		}
	}
	if len(proposed) > 0 {
		return proposed, nil
	}
	return active, nil
}
