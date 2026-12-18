package pullrequest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kfake "k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/resolve"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/scm"
)

type fakePR struct {
	id, src, dst, title, desc, state, mergeSHA string
	labels                                     []string
	created                                    time.Time
}

type fakeProv struct {
	mu       sync.Mutex
	prs      map[string]*fakePR
	next     int
	calls    []string
	mergeErr error
}

func (f *fakeProv) log(s string) { f.calls = append(f.calls, s) }

func (f *fakeProv) FindOpenPullRequest(_ context.Context, src, dst string) (*scm.OpenPullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("find")
	for _, p := range f.prs {
		if p.state == "open" && p.src == src && p.dst == dst {
			return &scm.OpenPullRequest{ID: p.id, CreatedAt: p.created, Labels: slices.Clone(p.labels), LabelsReported: true}, nil
		}
	}
	return nil, nil
}
func (f *fakeProv) GetPullRequest(_ context.Context, id string) (*scm.PullRequestState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("get")
	p, ok := f.prs[id]
	if !ok {
		return nil, nil
	}
	return &scm.PullRequestState{State: p.state, MergedTargetSHA: p.mergeSHA}, nil
}
func (f *fakeProv) CreatePullRequest(_ context.Context, title, head, base, desc string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("create")
	f.next++
	id := fmt.Sprint(f.next)
	f.prs[id] = &fakePR{id: id, src: head, dst: base, title: title, desc: desc, state: "open", created: time.Unix(1700000000, 0)}
	return id, nil
}
func (f *fakeProv) UpdatePullRequest(_ context.Context, id, title, desc string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("update")
	f.prs[id].title, f.prs[id].desc = title, desc
	return nil
}
func (f *fakeProv) MergePullRequest(_ context.Context, id, msg, sha string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("merge:" + msg)
	if f.mergeErr != nil {
		return "", f.mergeErr
	}
	f.prs[id].state = "merged"
	f.prs[id].mergeSHA = strings.Repeat("a", 40)
	return f.prs[id].mergeSHA, nil
}
func (f *fakeProv) ClosePullRequest(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("close")
	f.prs[id].state = "closed"
	return nil
}
func (f *fakeProv) AddLabels(_ context.Context, id string, ls []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("add:" + strings.Join(ls, ","))
	for _, l := range ls {
		if !slices.Contains(f.prs[id].labels, l) {
			f.prs[id].labels = append(f.prs[id].labels, l)
		}
	}
	return nil
}
func (f *fakeProv) RemoveLabels(_ context.Context, id string, ls []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log("remove:" + strings.Join(ls, ","))
	f.prs[id].labels = slices.DeleteFunc(f.prs[id].labels, func(s string) bool { return slices.Contains(ls, s) })
	return nil
}
func (f *fakeProv) PullRequestURL(id string) string { return "https://scm.example/pulls/" + id }
func (f *fakeProv) SetCommitStatus(context.Context, scm.CommitStatusInput) (scm.CommitStatusResult, error) {
	return scm.CommitStatusResult{}, errors.New("no")
}

func (f *fakeProv) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	return c
}

func setup(t *testing.T) (*reconciler, client.Client, *fakeProv) {
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = v1alpha1.AddToScheme(s)
	objs := []client.Object{
		&v1alpha1.ControllerConfiguration{ObjectMeta: metav1.ObjectMeta{Namespace: "ctrl", Name: v1alpha1.ControllerConfigurationName},
			Spec: v1alpha1.ControllerConfigurationSpec{PullRequest: v1alpha1.PullRequestConfigurationSection{WorkQueue: v1alpha1.WorkQueue{RequeueDuration: "1h"}}}},
		&v1alpha1.GitRepository{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "repo"},
			Spec: v1alpha1.GitRepositorySpec{ScmProviderRef: v1alpha1.ScmProviderObjectReference{Name: "prov"}, Gitea: &v1alpha1.GiteaRepo{Owner: "o", Name: "r"}}},
		&v1alpha1.ScmProvider{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "prov"},
			Spec: v1alpha1.ScmProviderSpec{SecretRef: &corev1.LocalObjectReference{Name: "sec"}, Gitea: &v1alpha1.Gitea{Domain: "x"}}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "sec"}, Data: map[string][]byte{"token": []byte("t")}},
		&v1alpha1.PullRequest{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "pr", Generation: 1},
			Spec: v1alpha1.PullRequestSpec{RepositoryReference: v1alpha1.ObjectReference{Name: "repo"}, Title: "T", Description: "D",
				SourceBranch: "src", TargetBranch: "dst", State: "open", MergeSha: strings.Repeat("b", 40), Labels: []string{"b", "a"},
				Commit: v1alpha1.CommitConfiguration{Message: "Subj\n\nBody\n"}}},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(&v1alpha1.PullRequest{}).Build()
	rt := &core.Runtime{Client: c, API: c, Scheme: s, Namespace: "ctrl", Events: core.NewRecorder(kfake.NewClientset(), s)}
	fp := &fakeProv{prs: map[string]*fakePR{}}
	newProvider = func(context.Context, *core.Runtime, *resolve.Result) (scm.Provider, error) { return fp, nil }
	return &reconciler{rt: rt}, c, fp
}

var key = types.NamespacedName{Namespace: "ns", Name: "pr"}

func get(t *testing.T, c client.Client) *v1alpha1.PullRequest {
	p := &v1alpha1.PullRequest{}
	if err := c.Get(context.Background(), key, p); err != nil {
		t.Fatalf("get: %v", err)
	}
	return p
}

func rec(t *testing.T, r *reconciler) (ctrl.Result, error) {
	return r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
}

func bumpSpec(t *testing.T, c client.Client, f func(p *v1alpha1.PullRequest)) {
	p := get(t, c)
	f(p)
	p.Generation++
	if err := c.Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

func TestFlow(t *testing.T) {
	r, c, fp := setup(t)
	res, err := rec(t, r)
	if err != nil || res.RequeueAfter != time.Hour {
		t.Fatalf("create: %v %v", res, err)
	}
	p := get(t, c)
	if p.Status.ID != "1" || p.Status.State != "open" || p.Status.Url == "" || !isSynced(p) || !slices.Contains(p.Finalizers, core.FinalizerPullRequest) {
		t.Fatalf("after create: %+v", p.Status)
	}
	if got := fp.take(); !slices.Equal(got, []string{"find", "create"}) {
		t.Fatalf("calls %v", got)
	}
	// periodic: generation == observedGeneration -> find, labels sync
	if _, err := rec(t, r); err != nil {
		t.Fatal(err)
	}
	if got := fp.take(); !slices.Equal(got, []string{"find", "add:a,b"}) {
		t.Fatalf("calls %v", got)
	}
	p = get(t, c)
	if !slices.Equal(p.Status.AppliedLabels, []string{"b", "a"}) {
		t.Fatalf("labels %v", p.Status.AppliedLabels)
	}
	// third-party label added on SCM, label a removed on SCM
	fp.prs["1"].labels = []string{"third", "b"}
	if _, err := rec(t, r); err != nil {
		t.Fatal(err)
	}
	if got := fp.take(); !slices.Equal(got, []string{"find", "add:a"}) {
		t.Fatalf("calls %v", got)
	}
	// skip: spec change of commit message only
	bumpSpec(t, c, func(p *v1alpha1.PullRequest) { p.Spec.Commit.Message = "New\n\nX: y\n" })
	if _, err := rec(t, r); err != nil {
		t.Fatal(err)
	}
	if got := fp.take(); len(got) != 0 {
		t.Fatalf("skip calls %v", got)
	}
	// title change -> update, label removal
	bumpSpec(t, c, func(p *v1alpha1.PullRequest) { p.Spec.Title = "T2"; p.Spec.Labels = []string{"a"} })
	if _, err := rec(t, r); err != nil {
		t.Fatal(err)
	}
	if got := fp.take(); !slices.Equal(got, []string{"find", "update", "remove:b"}) {
		t.Fatalf("calls %v", got)
	}
	// merge failure then success
	fp.mergeErr = errors.New("405 not mergeable")
	bumpSpec(t, c, func(p *v1alpha1.PullRequest) { p.Spec.State = "merged" })
	if _, err := rec(t, r); err == nil || err.Error() != "failed to merge pull request: 405 not mergeable" {
		t.Fatalf("merge err %v", err)
	}
	p = get(t, c)
	if cnd := meta.FindStatusCondition(p.Status.Conditions, "Ready"); cnd == nil || cnd.Message != "Reconciliation failed: failed to merge pull request: 405 not mergeable" {
		t.Fatalf("ready %+v", cnd)
	}
	fp.take()
	fp.mergeErr = nil
	if _, err := rec(t, r); err != nil {
		t.Fatal(err)
	}
	calls := fp.take()
	if len(calls) != 2 || calls[1] != "merge:New\n\nX: y\nPull-request-merge-time: "+time.Now().UTC().Format(time.RFC3339) && !strings.HasPrefix(calls[1], "merge:New\n\nX: y\nPull-request-merge-time: ") {
		t.Fatalf("calls %q", calls)
	}
	p = get(t, c)
	if p.Status.State != "merged" || p.Status.MergedTargetSha != strings.Repeat("a", 40) {
		t.Fatalf("merged %+v", p.Status)
	}
	// terminal -> delete
	if _, err := rec(t, r); err != nil {
		t.Fatal(err)
	}
	p = get(t, c)
	if p.DeletionTimestamp == nil {
		t.Fatal("not deleted")
	}
	// finalized -> finalizer removed -> gone
	if _, err := rec(t, r); err != nil {
		t.Fatal(err)
	}
	if got := fp.take(); len(got) != 0 {
		t.Fatalf("calls %v", got)
	}
	if err := c.Get(context.Background(), key, &v1alpha1.PullRequest{}); err == nil {
		t.Fatal("still exists")
	}
}

func TestExternalCloseAndDelete(t *testing.T) {
	r, c, fp := setup(t)
	if _, err := rec(t, r); err != nil {
		t.Fatal(err)
	}
	fp.take()
	fp.prs["1"].state = "closed"
	if _, err := rec(t, r); err != nil {
		t.Fatal(err)
	}
	if p := get(t, c); p.Status.State != "merged-or-closed" {
		t.Fatalf("%+v", p.Status)
	}
	if _, err := rec(t, r); err != nil { // PR-21 delete
		t.Fatal(err)
	}
	// add another finalizer so we can observe the closed state
	p := get(t, c)
	p.Finalizers = append(p.Finalizers, "other/x")
	_ = c.Update(context.Background(), p)
	if _, err := rec(t, r); err != nil { // deletion lane: get -> closed
		t.Fatal(err)
	}
	p = get(t, c)
	if p.Status.State != "closed" || !slices.Contains(p.Finalizers, core.FinalizerPullRequest) {
		t.Fatalf("%+v %v", p.Status, p.Finalizers)
	}
	if _, err := rec(t, r); err != nil { // PR-11
		t.Fatal(err)
	}
	p = get(t, c)
	if slices.Contains(p.Finalizers, core.FinalizerPullRequest) {
		t.Fatal("finalizer kept")
	}
	if got := fp.take(); !slices.Equal(got, []string{"find", "get"}) {
		t.Fatalf("calls %v", got)
	}
	if _, err := rec(t, r); err != nil { // PR-10
		t.Fatal(err)
	}
}

func TestDeleteOpenCloses(t *testing.T) {
	r, c, fp := setup(t)
	if _, err := rec(t, r); err != nil {
		t.Fatal(err)
	}
	fp.take()
	_ = c.Delete(context.Background(), get(t, c))
	if _, err := rec(t, r); err != nil {
		t.Fatal(err)
	}
	if p := get(t, c); p.Status.State != "closed" {
		t.Fatalf("%+v", p.Status)
	}
	if _, err := rec(t, r); err != nil {
		t.Fatal(err)
	}
	if got := fp.take(); !slices.Equal(got, []string{"get", "close"}) {
		t.Fatalf("calls %v", got)
	}
	if fp.prs["1"].state != "closed" {
		t.Fatal("not closed")
	}
}
