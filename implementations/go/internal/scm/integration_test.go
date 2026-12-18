package scm

// Integration tests against devcluster's test SCM server:
//   M1_SCM_ADMIN=http://127.0.0.1:9100 SSL_CERT_FILE=<ca> go test ./internal/scm/ -run Integration -v

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/git"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/resolve"
)

type admin struct {
	t    *testing.T
	base string
}

func (a admin) do(method, path string, body any, out any) {
	a.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, a.base+path, rd)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		a.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			a.t.Fatalf("%s: %v", b, err)
		}
	}
}

type repoInfo struct {
	ID       int               `json:"id"`
	Branches map[string]string `json:"branches"`
	UUID     string            `json:"uuid"`
}

type pullInfo struct {
	Number         int      `json:"number"`
	State          string   `json:"state"`
	Title          string   `json:"title"`
	Body           string   `json:"body"`
	Labels         []string `json:"labels"`
	HeadSHA        string   `json:"headSHA"`
	MergeCommitSHA string   `json:"mergeCommitSHA"`
}

type statusInfo struct {
	Context, State, Description, TargetURL, Status, Conclusion string
	ID                                                         json.RawMessage
}

func runtimeForTest(t *testing.T) *core.Runtime {
	pool, err := core.LoadRootCAs()
	if err != nil {
		t.Fatal(err)
	}
	return &core.Runtime{RootCAs: pool}
}

var testKey = func() []byte {
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
}()

func secret(data map[string]string) *corev1.Secret {
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "scm-secret"}, Data: map[string][]byte{}}
	for k, v := range data {
		s.Data[k] = []byte(v)
	}
	return s
}

func mustPEM(b []byte) []byte {
	blk, _ := pem.Decode(b)
	return blk.Bytes
}

type pcase struct {
	admin   string // admin API provider name
	labels  bool   // labels supported and reported
	noLabel bool   // labels unsupported
	build   func(info repoInfo, owner, name string) *resolve.Result
	project string
}

var cases = map[string]pcase{
	"github": {admin: "github", labels: true, build: func(info repoInfo, owner, name string) *resolve.Result {
		return &resolve.Result{GitRepository: &v1alpha1.GitRepository{Spec: v1alpha1.GitRepositorySpec{GitHub: &v1alpha1.GitHubRepo{Owner: owner, Name: name}}},
			Provider: &v1alpha1.ScmProviderSpec{SecretRef: &corev1.LocalObjectReference{Name: "scm-secret"}, GitHub: &v1alpha1.GitHub{Domain: "localhost:9101", AppID: 1234}},
			Secret:   secret(map[string]string{"githubAppPrivateKey": string(testKey)})}
	}},
	"gitlab": {admin: "gitlab", labels: true, build: func(info repoInfo, owner, name string) *resolve.Result {
		return &resolve.Result{GitRepository: &v1alpha1.GitRepository{Spec: v1alpha1.GitRepositorySpec{GitLab: &v1alpha1.GitLabRepo{Namespace: owner, Name: name, ProjectID: int64(info.ID)}}},
			Provider: &v1alpha1.ScmProviderSpec{SecretRef: &corev1.LocalObjectReference{Name: "scm-secret"}, GitLab: &v1alpha1.GitLab{Domain: "localhost:9102"}},
			Secret:   secret(map[string]string{"token": "devtoken"})}
	}},
	"azuredevops": {admin: "azuredevops", project: "proj", build: func(info repoInfo, owner, name string) *resolve.Result {
		return &resolve.Result{GitRepository: &v1alpha1.GitRepository{Spec: v1alpha1.GitRepositorySpec{AzureDevOps: &v1alpha1.AzureDevOpsRepo{Project: "proj", Name: name}}},
			Provider: &v1alpha1.ScmProviderSpec{SecretRef: &corev1.LocalObjectReference{Name: "scm-secret"}, AzureDevOps: &v1alpha1.AzureDevOps{Domain: "localhost:9103", Organization: owner}},
			Secret:   secret(map[string]string{"token": "devtoken"})}
	}},
	"bitbucket": {admin: "bitbucket", noLabel: true, build: func(info repoInfo, owner, name string) *resolve.Result {
		return &resolve.Result{GitRepository: &v1alpha1.GitRepository{Spec: v1alpha1.GitRepositorySpec{BitbucketCloud: &v1alpha1.BitbucketCloudRepo{Owner: owner, Name: name}}},
			Provider: &v1alpha1.ScmProviderSpec{SecretRef: &corev1.LocalObjectReference{Name: "scm-secret"}, BitbucketCloud: &v1alpha1.BitbucketCloud{Domain: "localhost:9104"}},
			Secret:   secret(map[string]string{"token": "devtoken"})}
	}},
	"gitea": {admin: "gitea", labels: true, build: func(info repoInfo, owner, name string) *resolve.Result {
		return &resolve.Result{GitRepository: &v1alpha1.GitRepository{Spec: v1alpha1.GitRepositorySpec{Gitea: &v1alpha1.GiteaRepo{Owner: owner, Name: name}}},
			Provider: &v1alpha1.ScmProviderSpec{SecretRef: &corev1.LocalObjectReference{Name: "scm-secret"}, Gitea: &v1alpha1.Gitea{Domain: "localhost:9105"}},
			Secret:   secret(map[string]string{"token": "devtoken"})}
	}},
	"forgejo": {admin: "forgejo", labels: true, build: func(info repoInfo, owner, name string) *resolve.Result {
		return &resolve.Result{GitRepository: &v1alpha1.GitRepository{Spec: v1alpha1.GitRepositorySpec{Forgejo: &v1alpha1.ForgejoRepo{Owner: owner, Name: name}}},
			Provider: &v1alpha1.ScmProviderSpec{SecretRef: &corev1.LocalObjectReference{Name: "scm-secret"}, Forgejo: &v1alpha1.Forgejo{Domain: "localhost:9106"}},
			Secret:   secret(map[string]string{"token": "devtoken"})}
	}},
	"bitbucketdatacenter": {admin: "bitbucketdatacenter", noLabel: true, build: func(info repoInfo, owner, name string) *resolve.Result {
		return &resolve.Result{GitRepository: &v1alpha1.GitRepository{Spec: v1alpha1.GitRepositorySpec{BitbucketDataCenter: &v1alpha1.BitbucketDataCenterRepo{Project: owner, Name: name}}},
			Provider: &v1alpha1.ScmProviderSpec{SecretRef: &corev1.LocalObjectReference{Name: "scm-secret"}, BitbucketDataCenter: &v1alpha1.BitbucketDataCenter{Domain: "localhost:9107"}},
			Secret:   secret(map[string]string{"token": "devtoken"})}
	}},
}

func TestIntegrationProviders(t *testing.T) {
	base := os.Getenv("M1_SCM_ADMIN")
	if base == "" {
		t.Skip("M1_SCM_ADMIN not set")
	}
	only := os.Getenv("M1_PROVIDER")
	for name, pc := range cases {
		if only != "" && only != name {
			continue
		}
		pc := pc
		t.Run(name, func(t *testing.T) { runProvider(t, admin{t: t, base: base}, pc) })
	}
}

func runProvider(t *testing.T, a admin, pc pcase) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	rt := runtimeForTest(t)
	owner := "m1"
	if pc.admin == "bitbucketdatacenter" {
		owner = "M1"
	}
	name := fmt.Sprintf("scm-%d", time.Now().UnixNano())
	var info repoInfo
	body := map[string]any{"provider": pc.admin, "owner": owner, "name": name, "init": true}
	if pc.project != "" {
		body["project"] = pc.project
	}
	a.do("POST", "/api/repos", body, &info)
	commit := func(branch, parent, content string) string {
		var out struct {
			SHA string `json:"sha"`
		}
		a.do("POST", fmt.Sprintf("/api/repos/%d/commits", info.ID), map[string]any{"branch": branch, "parent": parent, "files": map[string]string{"f": content}}, &out)
		return out.SHA
	}
	aSha := commit("env/a", info.Branches["main"], "a")
	head := commit("env/a-next", aSha, "b")

	res := pc.build(info, owner, name)
	if pc.admin == "github" {
		k, _ := x509.ParsePKCS1PrivateKey(mustPEM(testKey))
		pub, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
		appID := 100000 + time.Now().UnixNano()%800000
		res.Provider.GitHub.AppID = appID
		a.do("POST", "/api/github/apps", map[string]any{"appID": appID, "publicKeyPEM": string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub})),
			"installations": []any{map[string]any{"id": appID + 7, "account": owner}}}, nil)
		bad := *res
		bad.GitRepository = &v1alpha1.GitRepository{Spec: v1alpha1.GitRepositorySpec{GitHub: &v1alpha1.GitHubRepo{Owner: "m1-nobody", Name: name}}}
		if _, err := NewProvider(ctx, rt, &bad); err == nil || err.Error() != fmt.Sprintf("installation of app %d not found for org: m1-nobody", appID) {
			t.Fatalf("expected installation error, got %v", err)
		}
	}
	p, err := NewProvider(ctx, rt, res)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	if found, err := p.FindOpenPullRequest(ctx, "env/a-next", "env/a"); err != nil || found != nil {
		t.Fatalf("find before create: %+v %v", found, err)
	}
	id, err := p.CreatePullRequest(ctx, "Promote 1", "env/a-next", "env/a", "desc 1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Logf("created %s url %s", id, p.PullRequestURL(id))
	if _, err := p.CreatePullRequest(ctx, "Promote 1", "env/a-next", "env/a", "desc 1"); err == nil {
		t.Logf("duplicate create succeeded")
	} else {
		t.Logf("duplicate create: %v", err)
	}
	var found *OpenPullRequest
	for i := 0; i < 20; i++ { // list lag
		if found, err = p.FindOpenPullRequest(ctx, "env/a-next", "env/a"); err != nil {
			t.Fatalf("find: %v", err)
		}
		if found != nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if found == nil || found.ID != id || found.CreatedAt.IsZero() {
		t.Fatalf("find: %+v", found)
	}
	if err := p.UpdatePullRequest(ctx, id, "Promote 2", "desc 2"); err != nil {
		t.Fatalf("update: %v", err)
	}
	var pr pullInfo
	a.do("GET", fmt.Sprintf("/api/repos/%d/pulls/%s", info.ID, id), nil, &pr)
	if pr.Title != "Promote 2" || pr.Body != "desc 2" {
		t.Fatalf("after update: %+v", pr)
	}
	if pc.labels {
		if err := p.AddLabels(ctx, id, []string{"env/a", "promoter"}); err != nil {
			t.Fatalf("add labels: %v", err)
		}
		if err := p.AddLabels(ctx, id, []string{"x"}); err != nil {
			t.Fatalf("add labels 2: %v", err)
		}
		if err := p.RemoveLabels(ctx, id, []string{"promoter", "never"}); err != nil {
			t.Fatalf("remove labels: %v", err)
		}
		a.do("GET", fmt.Sprintf("/api/repos/%d/pulls/%s", info.ID, id), nil, &pr)
		if strings.Join(pr.Labels, ",") != "env/a,x" {
			t.Fatalf("labels: %v", pr.Labels)
		}
		found, _ = p.FindOpenPullRequest(ctx, "env/a-next", "env/a")
		if found == nil || !found.LabelsReported || strings.Join(found.Labels, ",") != "env/a,x" {
			t.Fatalf("find labels: %+v", found)
		}
	} else if pc.noLabel {
		if err := p.AddLabels(ctx, id, []string{"x"}); err == nil || !strings.Contains(err.Error(), "does not support pull request labels") {
			t.Fatalf("labels unsupported: %v", err)
		}
	} else {
		if err := p.AddLabels(ctx, id, []string{"env/a", "promoter"}); err != nil {
			t.Fatalf("add labels: %v", err)
		}
		if err := p.RemoveLabels(ctx, id, []string{"promoter", "never"}); err != nil {
			t.Fatalf("remove labels: %v", err)
		}
		a.do("GET", fmt.Sprintf("/api/repos/%d/pulls/%s", info.ID, id), nil, &pr)
		if strings.Join(pr.Labels, ",") != "env/a" {
			t.Fatalf("labels: %v", pr.Labels)
		}
	}
	// commit statuses
	st, err := p.SetCommitStatus(ctx, CommitStatusInput{SHA: head, Name: "promoter-test", Description: "waiting", Phase: "pending"})
	if err != nil {
		t.Fatalf("status pending: %v", err)
	}
	t.Logf("status pending -> %+v", st)
	st2, err := p.SetCommitStatus(ctx, CommitStatusInput{SHA: head, Name: "promoter-test", Description: "done", Phase: "success", URL: "https://example.com/x",
		PrevID: st.ID, PrevSHA: st.SHA, PrevPhase: st.Phase})
	if err != nil || st2.Phase != "success" || st2.SHA != head {
		t.Fatalf("status success: %+v %v", st2, err)
	}
	st3, err := p.SetCommitStatus(ctx, CommitStatusInput{SHA: head, Name: "promoter-test", Description: "done", Phase: "success", URL: "https://example.com/x",
		PrevID: st2.ID, PrevSHA: st2.SHA, PrevPhase: st2.Phase})
	if err != nil || st3.Phase != "success" {
		t.Fatalf("status success again: %+v %v", st3, err)
	}
	var sts []statusInfo
	a.do("GET", fmt.Sprintf("/api/statuses?repo=%d&sha=%s", info.ID, head), nil, &sts)
	t.Logf("statuses: %+v", sts)
	if _, err := p.SetCommitStatus(ctx, CommitStatusInput{SHA: strings.Repeat("e", 40), Name: "promoter-test", Phase: "pending"}); err == nil {
		t.Fatalf("status on unknown commit should fail")
	}
	// get + merge
	state, err := p.GetPullRequest(ctx, id)
	if err != nil || state == nil || state.State != StateOpen {
		t.Fatalf("get open: %+v %v", state, err)
	}
	if pc.admin != "bitbucket" {
		if _, err := p.MergePullRequest(ctx, id, "Merge\n\nPull-request-merge-time: x", strings.Repeat("0", 40)); err == nil && pc.admin != "gitea" && pc.admin != "forgejo" {
			t.Fatalf("merge with wrong head should fail")
		} else {
			t.Logf("merge with wrong head: %v", err)
		}
	}
	msg := "Promote 2\n\nPull-request-merge-time: 2026-01-02T03:04:05Z\n"
	sha, err := p.MergePullRequest(ctx, id, msg, head)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	t.Logf("merged sha %q", sha)
	state, err = p.GetPullRequest(ctx, id)
	if err != nil || state == nil || state.State != StateMerged || len(state.MergedTargetSHA) != 40 {
		t.Fatalf("get merged: %+v %v", state, err)
	}
	if sha != "" && sha != state.MergedTargetSHA {
		t.Fatalf("merge sha %s != %s", sha, state.MergedTargetSHA)
	}
	var ri repoInfo
	a.do("GET", fmt.Sprintf("/api/repos/%d", info.ID), nil, &ri)
	if ri.Branches["env/a"] != state.MergedTargetSHA {
		t.Fatalf("target branch %s, merged sha %s", ri.Branches["env/a"], state.MergedTargetSHA)
	}
	// git access for this provider (git.md GIT-1, GIT-5, GIT-6) and the merge commit message.
	acc, err := git.AccessFor(ctx, rt, res)
	if err != nil {
		t.Fatalf("git access: %v", err)
	}
	repo, err := git.For(rt).Open(ctx, acc, "m1-scm-test/"+name)
	if err != nil {
		t.Fatalf("git open: %v", err)
	}
	tip, err := repo.BranchTip(ctx, "env/a")
	if err != nil || tip != state.MergedTargetSHA {
		t.Fatalf("git tip %s %v", tip, err)
	}
	cm, err := repo.CommitMetadata(ctx, tip)
	if err != nil {
		t.Fatalf("git metadata: %v", err)
	}
	log, _ := repo.FirstParentLog(ctx, tip, 1)
	t.Logf("merge commit: subject %q body %q parents %v", cm.Subject, cm.Body, log[0].Parents)
	if len(log[0].Parents) != 2 || log[0].Parents[1] != head {
		t.Errorf("merge commit parents %v", log[0].Parents)
	}
	repo.Close()
	// close
	commit("env/a-next", head, "c")
	id2, err := p.CreatePullRequest(ctx, "Promote 3", "env/a-next", "env/a", "")
	if err != nil {
		t.Fatalf("create 2: %v", err)
	}
	if err := p.ClosePullRequest(ctx, id2); err != nil {
		t.Fatalf("close: %v", err)
	}
	state, err = p.GetPullRequest(ctx, id2)
	if err != nil || state == nil || state.State != StateClosed {
		t.Fatalf("get closed: %+v %v", state, err)
	}
	// SCM-32: archived repositories.
	commit("env/a-next", "", "d")
	id3, err := p.CreatePullRequest(ctx, "Promote 4", "env/a-next", "env/a", "keep me")
	if err != nil {
		t.Fatalf("create 3: %v", err)
	}
	switch pc.admin {
	case "github", "gitlab", "gitea", "forgejo":
		a.do("PUT", fmt.Sprintf("/api/repos/%d/archived", info.ID), map[string]any{"archived": true}, nil)
	}
	state, err = p.GetPullRequest(ctx, id3)
	wantArchived := StateOpen
	if pc.admin == "github" || pc.admin == "gitlab" {
		wantArchived = StateClosed
	}
	if err != nil || state == nil || state.State != wantArchived {
		t.Fatalf("get archived: %+v %v", state, err)
	}
	if wantArchived == StateOpen {
		if err := p.ClosePullRequest(ctx, id3); err != nil {
			t.Fatalf("close archived: %v", err)
		}
		a.do("GET", fmt.Sprintf("/api/repos/%d/pulls/%s", info.ID, id3), nil, &pr)
		t.Logf("closed archived PR: state %s body %q", pr.State, pr.Body)
	}
	if state, err := p.GetPullRequest(ctx, "999999"); err != nil || state != nil {
		t.Fatalf("get missing: %+v %v", state, err)
	}
	auth, err := NewHTTPAuth(ctx, rt, res)
	if err != nil {
		t.Fatalf("http auth: %v", err)
	}
	req, _ := http.NewRequest("GET", "https://"+auth.AllowedHost()+"/", nil)
	if err := auth.Apply(ctx, req); err != nil || (req.Header.Get("Authorization") == "" && req.Header.Get("Private-Token") == "") {
		t.Fatalf("apply: %v %v", err, req.Header)
	}
}
