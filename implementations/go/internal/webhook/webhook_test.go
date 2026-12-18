package webhook

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

func TestBeforeSHA(t *testing.T) {
	cases := []struct {
		p    provider
		body string
		want string
	}{
		{providerGitHub, `{"before":"abc","pusher":{}}`, "abc"},
		{providerGitHub, `{"before":"abc"}`, ""},
		{providerGitHub, `{"before":null,"pusher":null}`, ""},
		{providerGitHub, `{"before":12,"pusher":1}`, "12"},
		{providerGitHub, `not json`, ""},
		{providerGitHub, `["x"]`, ""},
		{providerGitLab, `{"before":"abc","user_name":"x"}`, "abc"},
		{providerGitLab, `{"before":"abc","pusher":"x"}`, ""},
		{providerBitbucketCloud, `{"actor":{},"push":{"changes":[{"old":{"target":{"hash":"h1"}}},{"old":{"target":{"hash":"h2"}}}]}}`, "h1"},
		{providerBitbucketCloud, `{"actor":{},"push":{"changes":[{"old":null}]}}`, ""},
		{providerBitbucketCloud, `{"actor":{},"push":{"changes":[]}}`, ""},
		{providerBitbucketDataCenter, `{"eventKey":"repo:refs_changed","changes":[{"fromHash":"f1"}]}`, "f1"},
		{providerBitbucketDataCenter, `{"changes":[{"fromHash":"f1"}]}`, ""},
		{providerAzureDevOps, `{"eventType":"git.push","publisherId":"tfs","resource":{"refUpdates":[{"oldObjectId":"o1"}]}}`, "o1"},
		{providerAzureDevOps, `{"resource":{"refUpdates":[]}}`, ""},
	}
	for i, c := range cases {
		if got := beforeSHA(c.p, []byte(c.body)); got != c.want {
			t.Errorf("%d: got %q want %q", i, got, c.want)
		}
	}
}

type rec struct {
	mu   sync.Mutex
	trig []types.NamespacedName
	n    int
}

func newTestHandler(r *rec, lookup lookupFunc) *handler {
	return &handler{lookup: lookup, trigger: func(n types.NamespacedName) {
		r.mu.Lock()
		r.trig = append(r.trig, n)
		r.mu.Unlock()
	}, ctx: context.Background()}
}

func do(h http.Handler, method string, hdr map[string]string, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/anything/else", strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestHandler(t *testing.T) {
	r := &rec{}
	one := types.NamespacedName{Namespace: "ns", Name: "ctp"}
	start := time.Now()
	h := newTestHandler(r, func(ctx context.Context, sha string) ([]types.NamespacedName, error) {
		if sha == "now" {
			return []types.NamespacedName{one}, nil
		}
		if sha == "two" {
			return []types.NamespacedName{one, one}, nil
		}
		if sha == "later" && time.Since(start) > 500*time.Millisecond {
			return []types.NamespacedName{one}, nil
		}
		return nil, nil
	})
	w := do(h, http.MethodGet, nil, "")
	if w.Code != 405 || w.Body.String() != "must be a POST request\n" || w.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("405: %d %q %q", w.Code, w.Body.String(), w.Header().Get("Content-Type"))
	}
	w = do(h, http.MethodPost, map[string]string{"X-GitHub-Event": ""}, `{}`)
	if w.Code != 400 || w.Body.String() != "unable to detect SCM provider from headers\n" {
		t.Fatalf("400: %d %q", w.Code, w.Body.String())
	}
	w = do(h, http.MethodPost, map[string]string{"x-github-event": "ping"}, `{"zen":"x"}`)
	if w.Code != 204 || w.Body.Len() != 0 {
		t.Fatalf("ping: %d", w.Code)
	}
	w = do(h, http.MethodPost, map[string]string{"X-GitHub-Delivery": "1"}, `{"before":"now","pusher":{}}`)
	if w.Code != 204 || len(r.trig) != 1 {
		t.Fatalf("now: %d %v", w.Code, r.trig)
	}
	w = do(h, http.MethodPost, nil, `{"eventType":"git.push","publisherId":"tfs","resource":{"refUpdates":[{"oldObjectId":"two"}]}}`)
	if w.Code != 204 || len(r.trig) != 1 {
		t.Fatalf("two: %d %v", w.Code, r.trig)
	}
	w = do(h, http.MethodPost, map[string]string{"X-Gitlab-Token": "x"}, `{"before":"later","user_name":"u"}`)
	if w.Code != 204 {
		t.Fatalf("later: %d", w.Code)
	}
	time.Sleep(1600 * time.Millisecond)
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.trig) != 2 {
		t.Fatalf("deferred: %v", r.trig)
	}
}
