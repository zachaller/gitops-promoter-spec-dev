// Package clusters gives access to the local and remote clusters of common.md C-70 to C-72 (kubeconfig Secrets),
// owned by module M4 (used by the ArgoCDCommitStatus controller).
//
// Every searched cluster gets its own informer on argoproj.io/v1alpha1 Applications (all namespaces, no label
// filter, C-72). A cluster is *engaged* once its informer has synced; List only reads engaged clusters, so a
// cluster that cannot be reached is simply not searched (C-71) and does not block the others.
package clusters

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
)

// KubeconfigLabel marks kubeconfig Secrets (C-70).
const KubeconfigLabel = "sigs.k8s.io/multicluster-runtime-kubeconfig"

// ApplicationGVR is the Argo CD Application resource.
var ApplicationGVR = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}

// Application holds the Argo CD Application fields the promoter reads (argocd-commit-status.md).
type Application struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ApplicationSpec   `json:"spec,omitempty"`
	Status            ApplicationStatus `json:"status,omitempty"`
	// ClusterName is the cluster the Application was read from ("" = the main cluster).
	ClusterName string `json:"-"`
}

type ApplicationSpec struct {
	SourceHydrator *SourceHydrator    `json:"sourceHydrator,omitempty"`
	Source         *ApplicationSource `json:"source,omitempty"`
}

type SourceHydrator struct {
	DrySource  DrySource  `json:"drySource,omitempty"`
	SyncSource SyncSource `json:"syncSource,omitempty"`
}

type DrySource struct {
	RepoURL string `json:"repoURL,omitempty"`
}

type SyncSource struct {
	TargetBranch string `json:"targetBranch,omitempty"`
}

type ApplicationSource struct {
	RepoURL        string `json:"repoURL,omitempty"`
	TargetRevision string `json:"targetRevision,omitempty"`
}

type ApplicationStatus struct {
	Health HealthStatus `json:"health,omitempty"`
	Sync   SyncStatus   `json:"sync,omitempty"`
}

type HealthStatus struct {
	Status             string       `json:"status,omitempty"`
	LastTransitionTime *metav1.Time `json:"lastTransitionTime,omitempty"`
}

type SyncStatus struct {
	Status   string `json:"status,omitempty"`
	Revision string `json:"revision,omitempty"`
}

// FromUnstructured converts an Application.
func FromUnstructured(u *unstructured.Unstructured) (*Application, error) {
	raw, err := json.Marshal(u.Object)
	if err != nil {
		return nil, err
	}
	a := &Application{}
	if err := json.Unmarshal(raw, a); err != nil {
		return nil, err
	}
	return a, nil
}

// ChangeFunc is called when an Application is created or deleted, or one of the watched fields changes
// (ACS-41). It gets the Application's labels (old and new, when they differ).
type ChangeFunc func(labelSets ...map[string]string)

type member struct {
	name      string
	config    []byte
	informer  toolscache.SharedIndexInformer
	cancel    context.CancelFunc
	startedAt time.Time
}

// Registry holds the searched clusters.
type Registry struct {
	rt *core.Runtime

	mu        sync.RWMutex
	members   map[string]*member
	listeners []ChangeFunc
	ctx       context.Context
}

var (
	once sync.Once
	reg  *Registry
)

// For returns the process-wide registry. The first call registers it with rt.Mgr (it starts with the manager).
func For(rt *core.Runtime) *Registry {
	once.Do(func() {
		reg = &Registry{rt: rt, members: map[string]*member{}}
		local := localEnabled(rt)
		if err := rt.Mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
			reg.run(ctx, local)
			return nil
		})); err != nil {
			logf.Log.Error(err, "cannot register the clusters runnable")
		}
	})
	return reg
}

// localEnabled implements C-72 for the main cluster: watchLocalApplications true at start-up and the
// Application CRD installed at start-up.
func localEnabled(rt *core.Runtime) bool {
	if rt.Startup == nil {
		return false
	}
	w := rt.Startup.Spec.ArgoCDCommitStatus.WatchLocalApplications
	if w == nil || !*w {
		return false
	}
	if rt.Discovery == nil {
		return false
	}
	rl, err := rt.Discovery.ServerResourcesForGroupVersion(ApplicationGVR.GroupVersion().String())
	if err != nil || rl == nil {
		return false
	}
	for _, r := range rl.APIResources {
		if r.Name == ApplicationGVR.Resource {
			return true
		}
	}
	return false
}

// OnChange registers a listener for Application changes in every searched cluster.
func (r *Registry) OnChange(f ChangeFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listeners = append(r.listeners, f)
}

func (r *Registry) notify(sets ...map[string]string) {
	r.mu.RLock()
	ls := append([]ChangeFunc(nil), r.listeners...)
	r.mu.RUnlock()
	for _, f := range ls {
		f(sets...)
	}
}

func (r *Registry) run(ctx context.Context, local bool) {
	log := logf.FromContext(ctx).WithName("clusters")
	r.mu.Lock()
	r.ctx = ctx
	r.mu.Unlock()
	if local {
		r.engage("", nil, r.rt.RESTConfig)
	}
	// kubeconfig Secrets in the controller namespace (C-70, C-71)
	factory := informers.NewSharedInformerFactoryWithOptions(r.rt.Kube, 10*time.Minute,
		informers.WithNamespace(r.rt.Namespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.LabelSelector = KubeconfigLabel + "=true"
		}))
	inf := factory.Core().V1().Secrets().Informer()
	_, _ = inf.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { r.secretChanged(obj) },
		UpdateFunc: func(_, obj any) { r.secretChanged(obj) },
		DeleteFunc: func(obj any) {
			if t, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
				obj = t.Obj
			}
			if s, ok := obj.(*corev1.Secret); ok {
				r.drop(s.Name)
			}
		},
	})
	factory.Start(ctx.Done())
	log.Info("watching kubeconfig Secrets", "namespace", r.rt.Namespace)
	<-ctx.Done()
	factory.Shutdown()
	r.mu.Lock()
	for _, m := range r.members {
		m.cancel()
	}
	r.members = map[string]*member{}
	r.mu.Unlock()
}

func (r *Registry) secretChanged(obj any) {
	s, ok := obj.(*corev1.Secret)
	if !ok {
		return
	}
	data := s.Data["kubeconfig"]
	if !r.rt.Visible(s) || s.DeletionTimestamp != nil || s.Labels[KubeconfigLabel] != "true" || len(data) == 0 {
		r.drop(s.Name)
		return
	}
	r.mu.RLock()
	m := r.members[s.Name]
	r.mu.RUnlock()
	if m != nil && bytes.Equal(m.config, data) {
		return
	}
	cfg, err := restConfigFrom(data)
	if err != nil {
		logf.Log.WithName("clusters").Error(err, "invalid kubeconfig Secret", "secret", s.Name)
		r.drop(s.Name)
		return
	}
	r.engage(s.Name, data, cfg)
}

func restConfigFrom(kubeconfig []byte) (*rest.Config, error) {
	cc, err := clientcmd.NewClientConfigFromBytes(kubeconfig)
	if err != nil {
		return nil, err
	}
	cfg, err := cc.ClientConfig()
	if err != nil {
		return nil, err
	}
	cfg.Timeout = 15 * time.Second
	cfg.QPS = 50
	cfg.Burst = 100
	return cfg, nil
}

// engage starts (or restarts) the Application informer of a cluster.
func (r *Registry) engage(name string, raw []byte, cfg *rest.Config) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx == nil {
		return
	}
	if old := r.members[name]; old != nil {
		old.cancel()
		delete(r.members, name)
	}
	dc, err := dynamic.NewForConfig(rest.CopyConfig(cfg))
	if err != nil {
		logf.Log.WithName("clusters").Error(err, "cannot create client", "cluster", name)
		return
	}
	ctx, cancel := context.WithCancel(r.ctx)
	f := dynamicinformer.NewFilteredDynamicSharedInformerFactory(dc, 10*time.Minute, metav1.NamespaceAll, nil)
	inf := f.ForResource(ApplicationGVR).Informer()
	m := &member{name: name, config: raw, informer: inf, cancel: cancel, startedAt: time.Now()}
	_, _ = inf.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) { r.notify(labelsOf(obj)) },
		UpdateFunc: func(oldObj, newObj any) {
			if appFieldsChanged(oldObj, newObj) {
				r.notify(labelsOf(oldObj), labelsOf(newObj))
			}
		},
		DeleteFunc: func(obj any) {
			if t, ok := obj.(toolscache.DeletedFinalStateUnknown); ok {
				obj = t.Obj
			}
			r.notify(labelsOf(obj))
		},
	})
	r.members[name] = m
	f.Start(ctx.Done())
	go func() {
		<-ctx.Done()
		f.Shutdown()
	}()
	// Once the cluster's Applications are listed, re-evaluate every ACS: evaluations triggered by the initial
	// Add events may have run before the informer synced (List skips unsynced clusters).
	go func() {
		if toolscache.WaitForCacheSync(ctx.Done(), inf.HasSynced) {
			r.notify(nil)
		}
	}()
	logf.Log.WithName("clusters").Info("engaging cluster", "cluster", name)
}

func (r *Registry) drop(name string) {
	r.mu.Lock()
	m := r.members[name]
	delete(r.members, name)
	r.mu.Unlock()
	if m != nil {
		m.cancel()
		logf.Log.WithName("clusters").Info("dropped cluster", "cluster", name)
		r.notify(nil)
	}
}

func labelsOf(obj any) map[string]string {
	if u, ok := obj.(*unstructured.Unstructured); ok {
		return u.GetLabels()
	}
	return nil
}

func appFieldsChanged(oldObj, newObj any) bool {
	o, ok1 := oldObj.(*unstructured.Unstructured)
	n, ok2 := newObj.(*unstructured.Unstructured)
	if !ok1 || !ok2 {
		return true
	}
	for _, path := range [][]string{
		{"status", "health", "status"},
		{"status", "health", "lastTransitionTime"},
		{"status", "sync", "status"},
		{"status", "sync", "revision"},
	} {
		a, _, _ := unstructured.NestedFieldNoCopy(o.Object, path...)
		b, _, _ := unstructured.NestedFieldNoCopy(n.Object, path...)
		if fmt.Sprint(a) != fmt.Sprint(b) {
			return true
		}
	}
	// a label change can change which gates select the Application
	return !labels.Equals(o.GetLabels(), n.GetLabels())
}

// ClusterError names the cluster in a listing error (ACS-13).
func ClusterError(name string, err error) error {
	if name == "" {
		return fmt.Errorf("failed to list Applications on the local cluster: %w", err)
	}
	return fmt.Errorf("failed to list Applications on cluster %s: %w", name, err)
}

// List returns the Applications matching sel in every engaged cluster: the main cluster first, then the remote
// clusters by name. Clusters whose informer has not synced yet are skipped.
func (r *Registry) List(sel labels.Selector) ([]*Application, error) {
	r.mu.RLock()
	ms := make([]*member, 0, len(r.members))
	for _, m := range r.members {
		ms = append(ms, m)
	}
	r.mu.RUnlock()
	sort.Slice(ms, func(i, j int) bool { return ms[i].name < ms[j].name })
	var out []*Application
	for _, m := range ms {
		if !m.informer.HasSynced() {
			continue
		}
		var objs []any
		var part []*Application
		if err := toolscache.ListAll(m.informer.GetIndexer(), sel, func(o any) { objs = append(objs, o) }); err != nil {
			return nil, ClusterError(m.name, err)
		}
		for _, o := range objs {
			u, ok := o.(*unstructured.Unstructured)
			if !ok {
				continue
			}
			a, err := FromUnstructured(u)
			if err != nil {
				return nil, ClusterError(m.name, err)
			}
			a.ClusterName = m.name
			part = append(part, a)
		}
		sort.Slice(part, func(i, j int) bool {
			if part[i].Namespace != part[j].Namespace {
				return part[i].Namespace < part[j].Namespace
			}
			return part[i].Name < part[j].Name
		})
		out = append(out, part...)
	}
	return out, nil
}
