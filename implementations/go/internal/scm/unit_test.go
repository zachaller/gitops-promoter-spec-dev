package scm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type recorded struct {
	method, path string
	body         map[string]any
}

func fakeServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body map[string]any)) (*httptest.Server, *[]recorded) {
	var mu sync.Mutex
	var reqs []recorded
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		mu.Lock()
		reqs = append(reqs, recorded{r.Method, r.URL.Path, m})
		mu.Unlock()
		handler(w, r, m)
	}))
	t.Cleanup(srv.Close)
	return srv, &reqs
}

func TestGitLabTransition(t *testing.T) {
	srv, _ := fakeServer(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		w.WriteHeader(400)
		if body["state"] == "success" {
			_, _ = w.Write([]byte(`{"message":"Cannot transition status via :success from :success (Reason(s): Status cannot transition via \"success\")"}`))
		} else {
			_, _ = w.Write([]byte(`{"message":"Cannot transition status via :run from :success"}`))
		}
	})
	g := &gitlab{base: srv.URL + "/api/v4", pid: "1", c: &httpClient{hc: srv.Client()}}
	res, err := g.SetCommitStatus(context.Background(), CommitStatusInput{SHA: "abc", Name: "n", Phase: "success", PrevID: "5"})
	if err != nil || res.ID != "" || res.Phase != "success" || res.SHA != "abc" {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := g.SetCommitStatus(context.Background(), CommitStatusInput{SHA: "abc", Name: "n", Phase: "pending"}); err == nil {
		t.Fatalf("expected error")
	}
}

func TestAzureMergePolling(t *testing.T) {
	for _, tc := range []struct {
		pr   string
		want string
	}{
		{`{"status":"abandoned"}`, "pull request 7 was abandoned while waiting for it to complete"},
		{`{"status":"active","mergeFailureMessage":"boom"}`, "pull request 7 could not be completed: boom"},
		{`{"status":"active","mergeStatus":"queued"}`, `pull request 7 was not completed within 30s of the completion request (mergeStatus "queued")`},
		{`{"status":"completed","lastMergeCommit":{"commitId":"` + strings.Repeat("a", 40) + `"}}`, ""},
	} {
		srv, _ := fakeServer(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
			if r.Method == http.MethodPatch {
				_, _ = w.Write([]byte(`{}`))
				return
			}
			_, _ = w.Write([]byte(tc.pr))
		})
		a := &azure{orgURL: srv.URL + "/org", project: "p", repo: "r", c: &httpClient{hc: srv.Client()},
			pollInterval: 5 * time.Millisecond, pollTimeout: 30 * time.Millisecond}
		sha, err := a.MergePullRequest(context.Background(), "7", "m", "h")
		if tc.want == "" {
			if err != nil || sha != strings.Repeat("a", 40) {
				t.Fatalf("%s %v", sha, err)
			}
			continue
		}
		if err == nil || err.Error() != tc.want {
			t.Fatalf("want %q got %v", tc.want, err)
		}
	}
}

func TestGitHubCheckRunDecision(t *testing.T) {
	srv, reqs := fakeServer(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/404") {
			w.WriteHeader(404)
			return
		}
		_, _ = w.Write([]byte(`{"id": 42}`))
	})
	g := &github{base: srv.URL, owner: "o", repo: "r", c: &httpClient{hc: srv.Client()}}
	ctx := context.Background()
	cases := []struct {
		in     CommitStatusInput
		method string
	}{
		{CommitStatusInput{SHA: "s", Name: "n", Phase: "pending"}, "POST"},
		{CommitStatusInput{SHA: "s", Name: "n", Phase: "success", PrevID: "1", PrevSHA: "s", PrevPhase: "pending"}, "PATCH"},
		{CommitStatusInput{SHA: "s", Name: "n", Phase: "failure", PrevID: "1", PrevSHA: "s", PrevPhase: "success"}, "POST"},
		{CommitStatusInput{SHA: "s2", Name: "n", Phase: "pending", PrevID: "1", PrevSHA: "s", PrevPhase: "pending"}, "POST"},
		{CommitStatusInput{SHA: "s", Name: "n", Phase: "success", PrevID: "1", PrevSHA: "s", PrevPhase: "success"}, "PATCH"},
	}
	for i, c := range cases {
		*reqs = nil
		res, err := g.SetCommitStatus(ctx, c.in)
		if err != nil || res.ID != "42" || (*reqs)[0].method != c.method {
			t.Fatalf("case %d: %+v %v %+v", i, res, err, *reqs)
		}
		body := (*reqs)[0].body
		if c.in.Phase == "pending" && (body["status"] != "in_progress" || body["conclusion"] != nil) {
			t.Fatalf("case %d body %v", i, body)
		}
		if c.in.Phase != "pending" && (body["status"] != "completed" || body["conclusion"] != c.in.Phase || body["completed_at"] == nil) {
			t.Fatalf("case %d body %v", i, body)
		}
		if _, ok := body["output"]; ok {
			t.Fatalf("output without description: %v", body)
		}
	}
	*reqs = nil
	if _, err := g.SetCommitStatus(ctx, CommitStatusInput{SHA: "s", Name: "n", Phase: "pending", PrevID: "404", PrevSHA: "s", PrevPhase: "pending", Description: "d"}); err != nil {
		t.Fatal(err)
	}
	if len(*reqs) != 2 || (*reqs)[1].method != "POST" || (*reqs)[1].body["head_sha"] != "s" {
		t.Fatalf("404 fallback %+v", *reqs)
	}
}

func TestGiteaMergeRefused(t *testing.T) {
	srv, _ := fakeServer(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"number":3,"state":"open"}`))
			return
		}
		w.WriteHeader(405)
	})
	g := &gitea{base: srv.URL, owner: "o", repo: "r", c: &httpClient{hc: srv.Client()}}
	if _, err := g.MergePullRequest(context.Background(), "3", "m", "h"); err == nil || err.Error() != "gitea refused to merge pull request 3: 405 Method Not Allowed" {
		t.Fatalf("%v", err)
	}
}

func TestLabelsUnsupported(t *testing.T) {
	if err := (&bitbucketCloud{}).AddLabels(context.Background(), "1", []string{"a"}); err.Error() != "bitbucket cloud does not support pull request labels" {
		t.Fatal(err)
	}
	if err := (&bitbucketDC{}).RemoveLabels(context.Background(), "1", []string{"a"}); err.Error() != "bitbucket datacenter does not support pull request labels" {
		t.Fatal(err)
	}
}
