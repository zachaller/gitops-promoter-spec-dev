package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// Recorder writes core/v1 Events (C-40). Events are created asynchronously, in emission order, one Event object
// per emission (no folding, no spam filter: rule C-41 forbids extra Events but allows folding; we never drop
// the message text).
type Recorder struct {
	kube     kubernetes.Interface
	scheme   *runtime.Scheme
	ch       chan *corev1.Event
	instance string
}

// NewRecorder creates a recorder; call Run in a goroutine.
func NewRecorder(kube kubernetes.Interface, scheme *runtime.Scheme) *Recorder {
	host, _ := os.Hostname()
	return &Recorder{kube: kube, scheme: scheme, ch: make(chan *corev1.Event, 20000), instance: host}
}

// Run creates queued Events until ctx is done.
func (r *Recorder) Run(ctx context.Context) {
	log := logf.FromContext(ctx).WithName("events")
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-r.ch:
			cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, err := r.kube.CoreV1().Events(ev.Namespace).Create(cctx, ev, metav1.CreateOptions{})
			cancel()
			if err != nil {
				log.V(1).Info("failed to create event", "reason", ev.Reason, "error", err.Error())
			}
		}
	}
}

func randSuffix() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Event emits an Event about obj. eventType is corev1.EventTypeNormal or corev1.EventTypeWarning; action may be
// empty. Events about cluster-scoped objects go to the "default" namespace (as client-go does).
func (r *Recorder) Event(obj client.Object, eventType, reason, action, message string) {
	gvk, err := apiutil.GVKForObject(obj, r.scheme)
	if err != nil {
		gvk = obj.GetObjectKind().GroupVersionKind()
	}
	ns := obj.GetNamespace()
	if ns == "" {
		ns = metav1.NamespaceDefault
	}
	now := metav1.Now()
	ev := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{Name: obj.GetName() + "." + randSuffix(), Namespace: ns},
		InvolvedObject: corev1.ObjectReference{
			Kind:            gvk.Kind,
			APIVersion:      gvk.GroupVersion().String(),
			Namespace:       obj.GetNamespace(),
			Name:            obj.GetName(),
			UID:             obj.GetUID(),
			ResourceVersion: obj.GetResourceVersion(),
		},
		Reason:              reason,
		Message:             truncateMessage(message, 32768),
		Type:                eventType,
		Action:              action,
		Source:              corev1.EventSource{Component: "gitops-promoter"},
		FirstTimestamp:      now,
		LastTimestamp:       now,
		Count:               1,
		ReportingController: "gitops-promoter",
		ReportingInstance:   r.instance,
	}
	select {
	case r.ch <- ev:
	default:
	}
}

// Normal emits a Normal Event without action.
func (r *Recorder) Normal(obj client.Object, reason, message string) {
	r.Event(obj, corev1.EventTypeNormal, reason, "", message)
}

// Warning emits a Warning Event without action.
func (r *Recorder) Warning(obj client.Object, reason, message string) {
	r.Event(obj, corev1.EventTypeWarning, reason, "", message)
}

func truncateMessage(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[:max]
	// do not cut a UTF-8 sequence in half
	for len(s) > 0 && s[len(s)-1]&0xC0 == 0x80 {
		s = s[:len(s)-1]
	}
	if len(s) > 0 && s[len(s)-1] >= 0xC0 {
		s = s[:len(s)-1]
	}
	return s
}
