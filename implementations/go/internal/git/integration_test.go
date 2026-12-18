package git

// Integration tests against the test SCM server of devcluster. Run with
//   M1_SCM_ADMIN=http://127.0.0.1:9100 GIT_SSL_CAINFO=... SSL_CERT_FILE=... go test ./internal/git/ -run Integration

import (
	"bytes"
	"context"
	"encoding/json"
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
	CloneURL string            `json:"cloneURL"`
}

func (a admin) commit(id int, body map[string]any) string {
	var out struct {
		SHA string `json:"sha"`
	}
	a.do("POST", fmt.Sprintf("/api/repos/%d/commits", id), body, &out)
	return out.SHA
}

func integration(t *testing.T) admin {
	base := os.Getenv("M1_SCM_ADMIN")
	if base == "" {
		t.Skip("M1_SCM_ADMIN not set")
	}
	return admin{t: t, base: base}
}

func giteaResult(owner, name string, data map[string]string) *resolve.Result {
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "s"}, Data: map[string][]byte{}}
	for k, v := range data {
		sec.Data[k] = []byte(v)
	}
	return &resolve.Result{
		GitRepository: &v1alpha1.GitRepository{Spec: v1alpha1.GitRepositorySpec{Gitea: &v1alpha1.GiteaRepo{Owner: owner, Name: name}}},
		Provider:      &v1alpha1.ScmProviderSpec{SecretRef: &corev1.LocalObjectReference{Name: "s"}, Gitea: &v1alpha1.Gitea{Domain: "localhost:9105"}},
		Secret:        sec,
	}
}

func TestIntegrationGit(t *testing.T) {
	a := integration(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	name := fmt.Sprintf("git-%d", time.Now().UnixNano())
	var info repoInfo
	a.do("POST", "/api/repos", map[string]any{"provider": "gitea", "owner": "m1", "name": name, "init": true}, &info)

	meta := func(dry string) string {
		return fmt.Sprintf(`{"drySha":%q,"author":"Jane <j@x>","date":"2026-01-02T03:04:05Z","subject":"s","body":"b","references":[{"commit":{"sha":"bad","repoURL":"ftp://x"}},{"commit":{"sha":"0123456789abcdef0123456789abcdef01234567","repoURL":"https://ok/x"}}]}`, dry)
	}
	d1 := strings.Repeat("1", 40)
	d2 := strings.Repeat("2", 40)
	a1 := a.commit(info.ID, map[string]any{"branch": "env/dev", "parent": info.Branches["main"], "files": map[string]string{"hydrator.metadata": meta(d1), "app/x.yaml": "x: 1\n"},
		"message": "Promote\n\nSha-dry-proposed: " + d1 + "\nPull-request-id: 7\n"})
	p1 := a.commit(info.ID, map[string]any{"branch": "env/dev-next", "parent": a1, "files": map[string]string{"hydrator.metadata": meta(d2), "app/x.yaml": "x: 2\n"},
		"notes": map[string]string{"hydrator.metadata": `{"drySha":"` + d2 + `"}`}})

	acc, err := AccessFor(ctx, nil, giteaResult("m1", name, map[string]string{"token": "devtoken"}))
	if err != nil {
		t.Fatal(err)
	}
	if acc.URL != "https://localhost:9105/m1/"+name+".git" || acc.WebURL != "https://localhost:9105/m1/"+name {
		t.Fatalf("access %+v", acc)
	}
	m := For(nil)
	r, err := m.Open(ctx, acc, "test/1")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	tip, err := r.BranchTip(ctx, "env/dev")
	if err != nil || tip != a1 {
		t.Fatalf("tip %s %v", tip, err)
	}
	if _, err := r.BranchTip(ctx, "nope"); err == nil || !strings.Contains(err.Error(), "couldn't find remote ref refs/heads/nope") {
		t.Fatalf("missing branch err: %v", err)
	}
	if _, err := r.BranchTips(ctx, []string{"env/dev", "x", "env/dev-next", "y"}); err == nil || err.Error() != "missing branches: [x, y] (these branches may not exist yet - check your PromotionStrategy to verify the environment branches have been created)" {
		t.Fatalf("tips err %v", err)
	}
	tips, err := r.BranchTips(ctx, []string{"env/dev", "env/dev-next"})
	if err != nil || tips["env/dev-next"] != p1 {
		t.Fatalf("tips %v %v", tips, err)
	}
	hist, err := r.FetchNotes(ctx)
	if err != nil || hist != "" {
		t.Fatalf("notes %q %v", hist, err)
	}
	cm, err := r.CommitMetadata(ctx, a1)
	if err != nil || cm.Subject != "Promote" || cm.Sha != a1 || cm.Author == "" {
		t.Fatalf("cm %+v %v", cm, err)
	}
	t.Logf("commit metadata: %+v", cm)
	dm, found, err := r.DryMetadata(ctx, a1, "")
	if err != nil || !found || dm.Sha != d1 || dm.RepoURL != acc.WebURL || len(dm.References) != 2 || dm.References[0].Commit.Sha != "" || dm.References[0].Commit.RepoURL != "" || dm.References[1].Commit.Sha == "" {
		t.Fatalf("dm %+v %v %v", dm, found, err)
	}
	if _, found, err := r.DryMetadata(ctx, a1, "app"); found || err != nil {
		t.Fatalf("missing dm %v %v", found, err)
	}
	if _, err := r.BranchTip(ctx, "env/dev-next"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.FetchNotes(ctx); err != nil {
		t.Fatal(err)
	}
	n, err := r.HydratorNote(ctx, p1, d2)
	if err != nil || n == nil || n.DrySha != d2 {
		t.Fatalf("note %+v %v", n, err)
	}
	if c, err := r.HasConflict(ctx, "env/dev", "env/dev-next"); err != nil || c {
		t.Fatalf("conflict %v %v", c, err)
	}

	// Conflict: change the same file differently on both branches.
	a2 := a.commit(info.ID, map[string]any{"branch": "env/dev", "files": map[string]string{"app/x.yaml": "x: 3\n"}})
	if c, err := r.HasConflict(ctx, "env/dev", "env/dev-next"); err != nil || !c {
		t.Fatalf("conflict %v %v", c, err)
	}
	if err := r.ResolveConflict(ctx, "env/dev", "env/dev-next", ""); err != nil {
		t.Fatal(err)
	}
	ptip, _ := r.BranchTip(ctx, "env/dev-next")
	log, err := r.FirstParentLog(ctx, ptip, 5)
	if err != nil || len(log) != 4 || log[0].Message != "Merge env/dev into env/dev-next (ours)\n" || len(log[0].Parents) != 2 || log[0].Parents[0] != p1 || log[0].Parents[1] != a2 || log[1].SHA != p1 {
		t.Fatalf("log %+v %v", log, err)
	}
	// hydrator note found by the first-parent walk.
	if _, err := r.FetchNotes(ctx); err != nil {
		t.Fatal(err)
	}
	n, err = r.HydratorNote(ctx, ptip, d2)
	if err != nil || n == nil || n.DrySha != d2 {
		t.Fatalf("walk note %+v %v", n, err)
	}
	if n, _ := r.HydratorNote(ctx, ptip, ""); n != nil {
		t.Fatalf("expected no note")
	}
	if c, err := r.HasConflict(ctx, "env/dev", "env/dev-next"); err != nil || c {
		t.Fatalf("conflict after resolve %v %v", c, err)
	}
	if ok, err := r.IsAncestor(ctx, a2, ptip); err != nil || !ok {
		t.Fatalf("ancestor %v %v", ok, err)
	}
	if _, err := r.IsAncestor(ctx, strings.Repeat("a", 40), ptip); err == nil {
		t.Fatalf("expected unknown commit")
	}

	// History note.
	msg := "Promote\n\nSha-dry-proposed: " + d1 + "\nPull-request-id: 9\n"
	res, err := r.WriteHistoryNote(ctx, a2, msg, "")
	if err != nil || !res.Written || res.Mismatch {
		t.Fatalf("write %+v %v", res, err)
	}
	h, present, err := r.History(ctx, a2)
	if err != nil || !present || First(h, TrailerPullRequestID) != "9" || First(h, TrailerPullRequestMergeTime) == "" {
		t.Fatalf("history %v %v %v", h, present, err)
	}
	res, err = r.WriteHistoryNote(ctx, a2, msg, "")
	if err != nil || res.Written {
		t.Fatalf("rewrite %+v %v", res, err)
	}
	hist, err = r.FetchNotes(ctx)
	if err != nil || hist == "" {
		t.Fatalf("hist ref %q %v", hist, err)
	}

	// Restore env/dev to a1 (active path "app").
	rr, err := r.Restore(ctx, "env/dev", "app", a1)
	if err != nil || rr.ActiveSha == a2 || rr.BlockedDrySha != "" {
		t.Fatalf("restore %+v %v", rr, err)
	}
	if objs, err := r.catBatch(ctx, rr.ActiveSha+":app/x.yaml", rr.ActiveSha+":hydrator.metadata"); err != nil || string(objs[0].data) != "x: 1\n" || !objs[1].found {
		t.Fatalf("restore tree %v %v", objs, err)
	}
	st, err := r.GetRestoreState(ctx, rr.ActiveSha, "app")
	if err != nil || !st.IsRestore || st.RestoredFrom != a1 || st.Unblocked {
		t.Fatalf("state %+v %v", st, err)
	}
	h, _ = r.HistoryOrTrailers(ctx, rr.ActiveSha)
	if First(h, TrailerPullRequestID) != "7" {
		t.Fatalf("restore note %v", h)
	}
	rl, _ := r.FirstParentLog(ctx, "origin/env/dev", 1)
	if len(rl) != 1 || rl[0].SHA != rr.ActiveSha || !strings.HasPrefix(rl[0].Message, "Restore env/dev to "+a1[:7]+"\n\nPull-request-id: 7\nSha-dry-proposed: ") {
		t.Fatalf("restore log %+v", rl)
	}
	rr2, err := r.Restore(ctx, "env/dev", "app", a1)
	if err != nil || !rr2.Repeat || rr2.ActiveSha != rr.ActiveSha {
		t.Fatalf("repeat %+v %v", rr2, err)
	}
	done, err := r.Unblock(ctx, rr.ActiveSha, time.Date(2026, 10, 2, 18, 0, 0, 0, time.UTC))
	if err != nil || !done {
		t.Fatalf("unblock %v %v", done, err)
	}
	st, _ = r.GetRestoreState(ctx, rr.ActiveSha, "app")
	if !st.Unblocked {
		t.Fatalf("not unblocked")
	}
	if _, err := r.Restore(ctx, "env/dev", "app", a1); err == nil || !strings.Contains(err.Error(), "carries Promoter-restore-unblocked-at") {
		t.Fatalf("expected unblocked error: %v", err)
	}
	if _, err := r.Restore(ctx, "env/dev", "app", p1); err == nil || !strings.Contains(err.Error(), "only a version that was on the active branch can be restored") {
		t.Fatalf("expected history error: %v", err)
	}
	if _, err := r.Restore(ctx, "env/dev", "app", strings.Repeat("b", 40)); err == nil || !strings.Contains(err.Error(), "is not a commit in the history of active branch") {
		t.Fatalf("expected unknown error: %v", err)
	}
	if done, err := r.Unblock(ctx, a1, time.Now()); err != nil || done {
		t.Fatalf("unblock non-restore %v %v", done, err)
	}

	// Malformed metadata.
	bad := a.commit(info.ID, map[string]any{"branch": "env/bad", "parent": a1, "files": map[string]string{"hydrator.metadata": `{"drySha":"x","date":""}`}})
	if _, err := r.BranchTip(ctx, "env/bad"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.DryMetadata(ctx, bad, ""); err == nil || !strings.HasPrefix(err.Error(), `could not unmarshal metadata file "hydrator.metadata" at revision "`+bad+`": `) {
		t.Fatalf("malformed: %v", err)
	}
	t.Logf("malformed error: %v", err)
}

func TestIntegrationGitMore(t *testing.T) {
	a := integration(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	name := fmt.Sprintf("git2-%d", time.Now().UnixNano())
	var info repoInfo
	a.do("POST", "/api/repos", map[string]any{"provider": "gitea", "owner": "m1", "name": name, "init": true}, &info)
	d1, d2, d3 := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)
	a1 := a.commit(info.ID, map[string]any{"branch": "env/dev", "parent": info.Branches["main"], "files": map[string]string{
		"svc/hydrator.metadata": `{"drySha":"` + d1 + `"}`, "svc/x.yaml": "x: 1\n", "other/y.yaml": "y: 1\n"}})
	p1 := a.commit(info.ID, map[string]any{"branch": "env/dev-next", "parent": a1, "files": map[string]string{
		"svc/hydrator.metadata": `{"drySha":"` + d2 + `"}`, "svc/x.yaml": "x: 2\n", "svc/new.yaml": "n\n"}, "delete": []string{}})
	a2 := a.commit(info.ID, map[string]any{"branch": "env/dev", "files": map[string]string{"svc/x.yaml": "x: 3\n", "other/y.yaml": "y: 3\n"}})

	acc, err := AccessFor(ctx, nil, giteaResult("m1", name, map[string]string{"token": "devtoken"}))
	if err != nil {
		t.Fatal(err)
	}
	r, err := For(nil).Open(ctx, acc, "test/more")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if c, err := r.HasConflict(ctx, "env/dev", "env/dev-next"); err != nil || !c {
		t.Fatalf("conflict %v %v", c, err)
	}
	if err := r.ResolveConflict(ctx, "env/dev", "env/dev-next", "svc"); err != nil {
		t.Fatal(err)
	}
	ptip, _ := r.BranchTip(ctx, "env/dev-next")
	objs, _ := r.catBatch(ctx, ptip+":svc/x.yaml", ptip+":other/y.yaml", ptip+":svc/new.yaml", ptip+":svc/hydrator.metadata")
	if string(objs[0].data) != "x: 2\n" || string(objs[1].data) != "y: 3\n" || !objs[2].found || !strings.Contains(string(objs[3].data), d2) {
		t.Fatalf("GIT-61 tree wrong: %q %q %v", objs[0].data, objs[1].data, objs[2].found)
	}
	lg, _ := r.FirstParentLog(ctx, ptip, 1)
	if lg[0].Message != "Resolve conflicts for svc\n" || lg[0].Parents[0] != p1 || lg[0].Parents[1] != a2 {
		t.Fatalf("GIT-61 commit %+v", lg[0])
	}
	if c, _ := r.HasConflict(ctx, "env/dev", "env/dev-next"); c {
		t.Fatalf("still conflicting")
	}

	// Snapshot mismatch (GIT-52 step 4): merge commit with metadata d3, message claims d2.
	m := a.commit(info.ID, map[string]any{"branch": "env/dev", "files": map[string]string{"svc/hydrator.metadata": `{"drySha":"` + d3 + `"}`}})
	if _, err := r.BranchTip(ctx, "env/dev"); err != nil {
		t.Fatal(err)
	}
	res, err := r.WriteHistoryNote(ctx, m, "Promote\n\nSha-dry-proposed: "+d2+"\nPull-request-merge-time: 2026-01-02T03:04:05Z\n", "svc")
	if err != nil || !res.Written || !res.Mismatch || res.OldDry != d2 || res.NewDry != d3 {
		t.Fatalf("mismatch %+v %v", res, err)
	}
	text, ok, _ := r.readNote(ctx, notesHistory, m)
	want := `{"Promoter-merge-commit-snapshot-mismatch":["true"],"Pull-request-merge-time":["2026-01-02T03:04:05Z"],"Sha-dry-proposed":["` + d3 + `"]}` + "\n"
	if !ok || text != want {
		t.Fatalf("note %q", text)
	}

	// Concurrent writers on separate local copies (GIT-53): every note survives.
	shas := []string{a1, a2, p1, ptip}
	errs := make(chan error, len(shas))
	for i, sha := range shas {
		go func(i int, sha string) {
			rr, err := For(nil).Open(ctx, acc, fmt.Sprintf("test/conc-%d", i))
			if err != nil {
				errs <- err
				return
			}
			defer rr.Close()
			if _, err := rr.BranchTip(ctx, "env/dev"); err != nil {
				errs <- err
				return
			}
			if _, err := rr.BranchTip(ctx, "env/dev-next"); err != nil {
				errs <- err
				return
			}
			_, err = rr.WriteHistoryNote(ctx, sha, fmt.Sprintf("T\n\nPull-request-id: %d\n", i), "")
			errs <- err
		}(i, sha)
	}
	failures := 0
	for range shas {
		if err := <-errs; err != nil {
			failures++
			t.Logf("concurrent write: %v", err)
		}
	}
	if _, err := r.FetchNotes(ctx); err != nil {
		t.Fatal(err)
	}
	present := 0
	for _, sha := range append(shas, m) {
		if _, ok, _ := r.History(ctx, sha); ok {
			present++
		}
	}
	if present != len(shas)+1-failures {
		t.Fatalf("notes lost: present %d, failures %d", present, failures)
	}
	t.Logf("concurrent: %d failures (3 attempts each)", failures)
}

func TestIntegrationBitbucketDCAuth(t *testing.T) {
	a := integration(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	name := fmt.Sprintf("bbdc-%d", time.Now().UnixNano())
	var info repoInfo
	a.do("POST", "/api/repos", map[string]any{"provider": "bitbucketdatacenter", "owner": "M1", "name": name, "init": true}, &info)
	mk := func(data map[string]string) *resolve.Result {
		sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "bb"}, Data: map[string][]byte{}}
		for k, v := range data {
			sec.Data[k] = []byte(v)
		}
		return &resolve.Result{
			GitRepository: &v1alpha1.GitRepository{Spec: v1alpha1.GitRepositorySpec{BitbucketDataCenter: &v1alpha1.BitbucketDataCenterRepo{Project: "M1", Name: name}}},
			Provider:      &v1alpha1.ScmProviderSpec{SecretRef: &corev1.LocalObjectReference{Name: "bb"}, BitbucketDataCenter: &v1alpha1.BitbucketDataCenter{Domain: "localhost:9107"}},
			Secret:        sec,
		}
	}
	for i, data := range []map[string]string{{"token": "devtoken"}, {"username": "bitbucketdatacenter-user", "password": "devtoken"}} {
		acc, err := AccessFor(ctx, nil, mk(data))
		if err != nil {
			t.Fatal(err)
		}
		r, err := For(nil).Open(ctx, acc, fmt.Sprintf("test/bbdc-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		if tip, err := r.BranchTip(ctx, "main"); err != nil || tip != info.Branches["main"] {
			t.Fatalf("%v: %s %v", data, tip, err)
		}
		r.Close()
	}
	acc, err := AccessFor(ctx, nil, mk(map[string]string{"username": "u"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := For(nil).Open(ctx, acc, "test/bbdc-x"); err == nil || err.Error() != `secret "bb" must contain either 'token' or both 'username' and 'password'` {
		t.Fatalf("GIT-7: %v", err)
	}
	// Wrong password fails without prompting (GIT-3).
	acc, _ = AccessFor(ctx, nil, mk(map[string]string{"username": "bitbucketdatacenter-user", "password": "wrong"}))
	r, _ := For(nil).Open(ctx, acc, "test/bbdc-wrong")
	defer r.Close()
	if _, err := r.BranchTip(ctx, "main"); err == nil {
		t.Fatalf("expected auth failure")
	} else {
		t.Logf("auth failure: %v", err)
	}
}
