// Package core is the foundation every controller builds on: process-wide settings (controller namespace,
// instance ID, start-up ControllerConfiguration), Kubernetes access, instance-ID partitioning, live settings,
// retry back-off, external triggers, status/Ready writing, Events, names, durations and apply helpers.
package core

import (
	"context"
	"crypto/x509"
	"fmt"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
)

// Runtime is shared by every controller of the process. It is created once in main (cmd/promoter) and passed to
// every Setup function.
type Runtime struct {
	// Mgr is the controller-runtime manager. Use it to build controllers (see ARCHITECTURE.md).
	Mgr manager.Manager
	// Client reads from the shared informer cache (instance-ID and scope filtered: hidden objects do not exist)
	// and writes to the API server. Its Get/List rewrite cache NotFound errors to the API server's text
	// (`<plural>.<group> "<name>" not found`). Secrets and Namespaces are never cached: Client reads them
	// directly from the API server, unfiltered (use GetSecret for C-27 filtering).
	Client client.Client
	// API reads directly from the API server, unfiltered.
	API client.Reader
	// Scheme knows every promoter type plus the Kubernetes core types.
	Scheme *runtime.Scheme
	// RESTConfig of the main cluster.
	RESTConfig *rest.Config
	Kube       kubernetes.Interface
	Dynamic    dynamic.Interface
	Discovery  discovery.DiscoveryInterface

	// Namespace is the controller namespace (C-2).
	Namespace string
	// InstanceID is the start-up instance ID (C-20); "" means none.
	InstanceID string
	// Startup is the ControllerConfiguration as read at start-up (C-13 start-up settings).
	Startup *v1alpha1.ControllerConfiguration
	// NamespaceScope is true when spec.scope was Namespace at start-up (C-14).
	NamespaceScope bool

	// RootCAs holds the CAs of SSL_CERT_FILE plus the system roots (C-8); nil if SSL_CERT_FILE is unset.
	RootCAs *x509.CertPool
	// GitWorkDir is a private, writable directory for local git copies.
	GitWorkDir string

	Events *Recorder

	// Shutdown stops the process with exit status 0 (C-28).
	Shutdown func(reason string)

	triggersMu sync.Mutex
	triggers   map[string]*Trigger
}

// ---- instance-ID partitioning and scope (C-14, C-20 to C-28) -----------------------------------------------

// InstanceSelectorString is the label selector of rule C-21/C-22 as a string.
func (rt *Runtime) InstanceSelectorString() string {
	if rt.InstanceID == "" {
		return "!" + LabelInstanceID
	}
	return LabelInstanceID + "=" + rt.InstanceID
}

// InScope reports whether a namespaced object in namespace ns is visible under rule C-14.
// Cluster-scoped objects (ns == "") are always in scope.
func (rt *Runtime) InScope(ns string) bool {
	return !rt.NamespaceScope || ns == "" || ns == rt.Namespace
}

// Visible reports whether a promoter object or Secret read directly from the API server is visible to this
// instance (C-14, C-21, C-22, C-27). Objects read through rt.Client from the cache are already filtered.
func (rt *Runtime) Visible(obj metav1.Object) bool {
	if !rt.InScope(obj.GetNamespace()) {
		return false
	}
	v, ok := obj.GetLabels()[LabelInstanceID]
	if rt.InstanceID == "" {
		return !ok
	}
	return ok && v == rt.InstanceID
}

// WithInstanceLabel returns a copy of labels with the instance-id label set (with an instance ID) or removed
// (without one), rule C-24.
func (rt *Runtime) WithInstanceLabel(labels map[string]string) map[string]string {
	out := make(map[string]string, len(labels)+1)
	for k, v := range labels {
		out[k] = v
	}
	if rt.InstanceID != "" {
		out[LabelInstanceID] = rt.InstanceID
	} else {
		delete(out, LabelInstanceID)
	}
	return out
}

func showInstanceID(s string) string {
	if s == "" {
		return "<unset>"
	}
	return s
}

// CheckInstanceID implements rule C-25. Call it in every evaluation (except ControllerConfiguration) at the
// point the feature spec says. A missing ControllerConfiguration is not drift (C-28) and passes.
func (rt *Runtime) CheckInstanceID(ctx context.Context) error {
	cc, err := rt.getCC(ctx)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get global promotion configuration: %w", err)
	}
	if cc.Spec.InstanceID != rt.InstanceID {
		return fmt.Errorf("controller instance ID is not stable: ControllerConfiguration.spec.instanceID drifted since startup (cached %s, live %s)",
			showInstanceID(rt.InstanceID), showInstanceID(cc.Spec.InstanceID))
	}
	return nil
}

// ---- live settings (C-11, C-17) ------------------------------------------------------------------------------

func (rt *Runtime) getCC(ctx context.Context) (*v1alpha1.ControllerConfiguration, error) {
	cc := &v1alpha1.ControllerConfiguration{}
	if err := rt.Client.Get(ctx, types.NamespacedName{Namespace: rt.Namespace, Name: v1alpha1.ControllerConfigurationName}, cc); err != nil {
		return nil, err
	}
	return cc, nil
}

// LiveConfig returns the current ControllerConfiguration (from the cache, so it follows changes). On failure the
// error text starts with `failed to get global promotion configuration: ` (C-17); callers add their own prefix
// where their spec gives one (for example PR-81 `failed to get pull request requeue duration: `).
func (rt *Runtime) LiveConfig(ctx context.Context) (*v1alpha1.ControllerConfiguration, error) {
	cc, err := rt.getCC(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get global promotion configuration: %w", err)
	}
	return cc, nil
}

// RequeueDuration returns the live spec.<section>.workQueue.requeueDuration (0 when empty). Errors as LiveConfig,
// or an invalid-duration error.
func (rt *Runtime) RequeueDuration(ctx context.Context, section string) (time.Duration, error) {
	cc, err := rt.LiveConfig(ctx)
	if err != nil {
		return 0, err
	}
	wq := cc.Spec.WorkQueueFor(section)
	if wq == nil {
		return 0, fmt.Errorf("unknown work queue section %q", section)
	}
	if wq.RequeueDuration == "" {
		return 0, nil
	}
	d, err := ParseDuration(wq.RequeueDuration)
	if err != nil {
		return 0, fmt.Errorf("failed to get global promotion configuration: %w", err)
	}
	return d, nil
}

// ClusterScmProviderEnabled reports whether the live spec.clusterScmProvider.mode is not Disabled (C-81).
func (rt *Runtime) ClusterScmProviderEnabled(ctx context.Context) (bool, error) {
	cc, err := rt.LiveConfig(ctx)
	if err != nil {
		return false, err
	}
	return cc.Spec.ClusterScmProvider.Mode != "Disabled", nil
}

// ---- Kubernetes helpers --------------------------------------------------------------------------------------

// GVK returns the GroupVersionKind of a typed or unstructured object.
func (rt *Runtime) GVK(obj runtime.Object) schema.GroupVersionKind {
	gvk, err := apiutil.GVKForObject(obj, rt.Scheme)
	if err != nil {
		return obj.GetObjectKind().GroupVersionKind()
	}
	return gvk
}

// GetSecret reads a Secret directly from the API server and applies rules C-14 and C-27: a hidden Secret reads as
// the API server's NotFound error (`secrets "<name>" not found`).
func (rt *Runtime) GetSecret(ctx context.Context, namespace, name string) (*corev1.Secret, error) {
	s := &corev1.Secret{}
	if err := rt.API.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, s); err != nil {
		return nil, err
	}
	if !rt.Visible(s) {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, name)
	}
	return s, nil
}

// notFoundRewriter wraps the manager client so cache NotFound errors read like the API server's.
type notFoundRewriter struct {
	client.Client
	mapper meta.RESTMapper
	scheme *runtime.Scheme
}

func (c *notFoundRewriter) rewrite(obj runtime.Object, name string, err error) error {
	if err == nil || !apierrors.IsNotFound(err) {
		return err
	}
	gvk, gerr := apiutil.GVKForObject(obj, c.scheme)
	if gerr != nil {
		return err
	}
	resource := strings.ToLower(gvk.Kind) + "s"
	if c.mapper != nil {
		if m, merr := c.mapper.RESTMapping(gvk.GroupKind(), gvk.Version); merr == nil {
			resource = m.Resource.Resource
		}
	}
	return apierrors.NewNotFound(schema.GroupResource{Group: gvk.Group, Resource: resource}, name)
}

func (c *notFoundRewriter) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.rewrite(obj, key.Name, c.Client.Get(ctx, key, obj, opts...))
}

// NewClient wraps a manager client (see notFoundRewriter).
func NewClient(c client.Client, mapper meta.RESTMapper, scheme *runtime.Scheme) client.Client {
	return &notFoundRewriter{Client: c, mapper: mapper, scheme: scheme}
}

// GetFresh reads obj directly from the API server (not the possibly lagging cache) and applies the visibility
// rules C-14/C-21/C-22: a hidden object reads as NotFound. Use it for the object under evaluation, so the
// "previous" status that Events and idempotence checks compare with is the stored one.
func (rt *Runtime) GetFresh(ctx context.Context, key client.ObjectKey, obj client.Object) error {
	if err := rt.API.Get(ctx, key, obj); err != nil {
		return err
	}
	if !rt.Visible(obj) {
		gvk := rt.GVK(obj)
		return apierrors.NewNotFound(schema.GroupResource{Group: gvk.Group, Resource: strings.ToLower(gvk.Kind)}, key.Name)
	}
	return nil
}
