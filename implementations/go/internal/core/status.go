package core

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
)

// Object is a promoter object with the common status (every type in api/v1alpha1).
type Object interface {
	client.Object
	GetCommonStatus() *v1alpha1.CommonStatus
}

const (
	ConditionReady             = "Ready"
	ReasonSuccess              = "ReconciliationSuccess"
	ReasonError                = "ReconciliationError"
	MessageSuccess             = "Reconciliation successful"
	ReasonCommitStatusesNotRdy = "CommitStatusesNotReady"
)

// Ready is the outcome of an evaluation for the Ready condition.
type Ready struct {
	Status  metav1.ConditionStatus
	Reason  string
	Message string
}

// SuccessReady is rule C-32's success value.
func SuccessReady() Ready {
	return Ready{Status: metav1.ConditionTrue, Reason: ReasonSuccess, Message: MessageSuccess}
}

// ErrorReady is rule C-31's value for err.
func ErrorReady(err error) Ready {
	return Ready{Status: metav1.ConditionFalse, Reason: ReasonError, Message: "Reconciliation failed: " + err.Error()}
}

// ChildReadiness implements rule C-33. children may be in any order (they are sorted by name here); kind is the
// child Kind for messages ("CommitStatus", "ChangeTransferPolicy", "PullRequest"). Returns nil when no child
// decides (then rule C-32's success values apply).
func ChildReadiness(kind, notReadyReason string, children ...Object) *Ready {
	sorted := make([]Object, 0, len(children))
	for _, c := range children {
		if c != nil {
			sorted = append(sorted, c)
		}
	}
	// stable byte-order sort by name
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j].GetName() < sorted[j-1].GetName(); j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	for _, c := range sorted {
		if r := ChildNotReady(kind, notReadyReason, c); r != nil {
			return r
		}
	}
	return nil
}

// ChildNotReady applies the three cases of rule C-33 to one child; nil if the child is ready.
func ChildNotReady(kind, notReadyReason string, c Object) *Ready {
	cond := meta.FindStatusCondition(c.GetCommonStatus().Conditions, ConditionReady)
	switch {
	case cond == nil:
		return &Ready{Status: metav1.ConditionUnknown, Reason: notReadyReason,
			Message: fmt.Sprintf("%s %s Ready condition is missing", kind, Quote(c.GetName()))}
	case cond.ObservedGeneration != c.GetGeneration():
		return &Ready{Status: metav1.ConditionUnknown, Reason: notReadyReason,
			Message: fmt.Sprintf("%s %s Ready condition is not up to date", kind, Quote(c.GetName()))}
	case cond.Status != metav1.ConditionTrue:
		return &Ready{Status: cond.Status, Reason: notReadyReason,
			Message: fmt.Sprintf("%s %s is not Ready because %s: %s", kind, Quote(c.GetName()), Quote(cond.Reason), cond.Message)}
	}
	return nil
}

// WriteStatus finishes an evaluation (rules C-30 to C-38 and C-42).
//
//   - orig is the object as read at the start of the evaluation (it is not modified);
//   - obj is a copy of orig whose status the evaluation has filled in (on failure: with every field computed so
//     far, as the feature spec says). WriteStatus sets the Ready condition, status.observedGeneration and
//     status.instanceID on obj, writes the difference between orig's and obj's status with a JSON merge patch
//     on the status subresource (no write when nothing changed), and emits the Ready transition Event;
//   - evalErr is the evaluation error (nil on success);
//   - child is the result of ChildReadiness (nil when there is no child readiness rule, or all children ready).
//
// It returns the error the reconciler must return: evalErr, or the status write error of rule C-37 (the
// evaluation then counts as failed), or nil. If the object no longer exists nothing is written and evalErr is
// returned. On success obj holds the object as stored.
func (rt *Runtime) WriteStatus(ctx context.Context, orig, obj Object, evalErr error, child *Ready) error {
	ready := SuccessReady()
	if evalErr != nil {
		ready = ErrorReady(evalErr)
	} else if child != nil {
		ready = *child
	}
	prev := meta.FindStatusCondition(orig.GetCommonStatus().Conditions, ConditionReady)
	cond := rt.readyCondition(prev, ready, obj.GetGeneration())

	cs := obj.GetCommonStatus()
	cs.Conditions = replaceReady(cs.Conditions, cond)
	cs.ObservedGeneration = obj.GetGeneration()
	cs.InstanceID = rt.InstanceID

	patch, err := statusMergePatch(orig, obj)
	if err != nil {
		return fmt.Errorf("failed to compute status patch: %w", err)
	}
	if patch == nil {
		return evalErr
	}
	werr := rt.Client.Status().Patch(ctx, obj, client.RawPatch(types.MergePatchType, patch))
	if werr == nil {
		rt.readyEvent(obj, prev, cond)
		return evalErr
	}
	if apierrors.IsNotFound(werr) {
		return evalErr
	}
	logf.FromContext(ctx).Info("status write rejected, writing Ready only", "error", werr.Error())
	// C-37 fallback: only the Ready condition.
	var fb Ready
	if evalErr != nil {
		fb = ErrorReady(evalErr)
	} else {
		fb = Ready{Status: metav1.ConditionFalse, Reason: ReasonError, Message: "Reconciliation succeeded but failed to apply status: " + werr.Error()}
	}
	fcond := rt.readyCondition(prev, fb, orig.GetGeneration())
	conds := replaceReady(append([]metav1.Condition(nil), orig.GetCommonStatus().Conditions...), fcond)
	body, _ := json.Marshal(map[string]any{"status": map[string]any{"conditions": conds}})
	fobj := orig.DeepCopyObject().(Object)
	if ferr := rt.Client.Status().Patch(ctx, fobj, client.RawPatch(types.MergePatchType, body)); ferr == nil {
		if !apierrors.IsConflict(werr) {
			rt.readyEvent(fobj, prev, fcond)
		}
	}
	if evalErr != nil {
		return evalErr
	}
	return fmt.Errorf("failed to apply status: %w", werr)
}

func (rt *Runtime) readyCondition(prev *metav1.Condition, r Ready, generation int64) metav1.Condition {
	c := metav1.Condition{
		Type:               ConditionReady,
		Status:             r.Status,
		Reason:             r.Reason,
		Message:            truncateMessage(r.Message, 32768),
		ObservedGeneration: generation,
		LastTransitionTime: metav1.NewTime(time.Now().UTC().Truncate(time.Second)),
	}
	if prev != nil && prev.Status == c.Status {
		c.LastTransitionTime = prev.LastTransitionTime
	}
	return c
}

func replaceReady(conds []metav1.Condition, c metav1.Condition) []metav1.Condition {
	out := make([]metav1.Condition, 0, len(conds)+1)
	done := false
	for _, x := range conds {
		if x.Type == ConditionReady {
			if !done {
				out = append(out, c)
				done = true
			}
			continue
		}
		out = append(out, x)
	}
	if !done {
		out = append(out, c)
	}
	return out
}

func (rt *Runtime) readyEvent(obj client.Object, prev *metav1.Condition, cur metav1.Condition) {
	if prev != nil && prev.Status == cur.Status && prev.Reason == cur.Reason {
		return
	}
	t := corev1.EventTypeNormal
	if cur.Status == metav1.ConditionFalse {
		t = corev1.EventTypeWarning
	}
	rt.Events.Event(obj, t, cur.Reason, "", cur.Message)
}

// statusMergePatch returns a JSON merge patch {"status": ...} turning orig's status into obj's, or nil when they
// are equal. Nulls, empty objects and empty lists are treated as absent on both sides.
func statusMergePatch(orig, obj client.Object) ([]byte, error) {
	a, err := statusJSON(orig)
	if err != nil {
		return nil, err
	}
	b, err := statusJSON(obj)
	if err != nil {
		return nil, err
	}
	p, err := jsonpatch.CreateMergePatch(a, b)
	if err != nil {
		return nil, err
	}
	if string(p) == "{}" {
		return nil, nil
	}
	return p, nil
}

func statusJSON(obj client.Object) ([]byte, error) {
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	st, _ := m["status"].(map[string]any)
	st, _ = Prune(st).(map[string]any)
	if st == nil {
		st = map[string]any{}
	}
	if f, ok := statusFixups.Load(reflect.TypeOf(obj)); ok {
		f.(func(map[string]any))(st)
	}
	return json.Marshal(map[string]any{"status": st})
}

var statusFixups sync.Map // reflect.Type -> func(map[string]any)

// RegisterStatusFixup registers f for objects of obj's Go type: WriteStatus applies it to the pruned status (both
// the stored and the new one) before computing the patch. Use it to put back empty objects the CRD requires
// (Prune removes them), e.g. PromotionStrategy status.environments[].active / .proposed (M2).
func RegisterStatusFixup(obj Object, f func(status map[string]any)) {
	statusFixups.Store(reflect.TypeOf(obj), f)
}

// Prune removes nulls, empty objects and empty lists, recursively (bottom-up). Returns nil if v is "empty".
func Prune(v any) any {
	switch t := v.(type) {
	case nil:
		return nil
	case map[string]any:
		out := map[string]any{}
		for k, x := range t {
			if p := Prune(x); p != nil {
				out[k] = p
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case []any:
		if len(t) == 0 {
			return nil
		}
		out := make([]any, len(t))
		for i, x := range t {
			p := Prune(x)
			if p == nil {
				p = map[string]any{}
				if _, isMap := x.(map[string]any); !isMap {
					p = x
				}
			}
			out[i] = p
		}
		return out
	default:
		return v
	}
}
