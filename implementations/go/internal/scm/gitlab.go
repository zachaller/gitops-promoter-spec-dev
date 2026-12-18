package scm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/resolve"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/scm/scmauth"
)

// gitlab implements scm-gitlab.md.
type gitlab struct {
	c               *httpClient
	base            string // https://<domain>/api/v4
	web             string // https://<domain>
	pid             string
	namespace, name string
}

func newGitLab(rt *core.Runtime, res *resolve.Result) (*gitlab, error) {
	r := res.GitRepository.Spec.GitLab
	if r == nil {
		return nil, errors.New("wrong ScmProvider configured for Repository")
	}
	token := res.SecretValue("token")
	if token == "" {
		return nil, scmauth.MissingTokenError(res.SecretName())
	}
	domain := res.Provider.GitLab.Domain
	if domain == "" {
		domain = "gitlab.com"
	}
	g := &gitlab{base: "https://" + domain + "/api/v4", web: "https://" + domain, pid: strconv.FormatInt(r.ProjectID, 10),
		namespace: r.Namespace, name: r.Name}
	g.c = &httpClient{hc: newHTTPClient(rt, 60*time.Second), headers: map[string]string{"Private-Token": token, "Accept": "application/json"}}
	return g, nil
}

func (g *gitlab) project(parts ...string) string {
	u := g.base + "/projects/" + seg(g.pid)
	for _, p := range parts {
		u += "/" + p
	}
	return u
}

type glMR struct {
	IID             jsonID   `json:"iid"`
	State           string   `json:"state"`
	CreatedAt       string   `json:"created_at"`
	MergedAt        string   `json:"merged_at"`
	MergeCommitSHA  string   `json:"merge_commit_sha"`
	SquashCommitSHA string   `json:"squash_commit_sha"`
	Labels          []string `json:"labels"`
}

func (g *gitlab) FindOpenPullRequest(ctx context.Context, source, target string) (*OpenPullRequest, error) {
	q := url.Values{"source_branch": {source}, "target_branch": {target}, "state": {"opened"}}
	var list []glMR
	if _, err := g.c.call(ctx, http.MethodGet, g.project("merge_requests")+"?"+q.Encode(), nil, &list); err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, nil
	}
	mr := list[0]
	labels := mr.Labels
	if labels == nil {
		labels = []string{}
	}
	return &OpenPullRequest{ID: string(mr.IID), CreatedAt: parseTime(mr.CreatedAt), Labels: labels, LabelsReported: true}, nil
}

func mergedSHA(mr *glMR) string {
	if mr.MergeCommitSHA != "" {
		return mr.MergeCommitSHA
	}
	return mr.SquashCommitSHA
}

func (g *gitlab) GetPullRequest(ctx context.Context, id string) (*PullRequestState, error) {
	var mr glMR
	if _, err := g.c.call(ctx, http.MethodGet, g.project("merge_requests", seg(id)), nil, &mr); err != nil {
		if isStatus(err, http.StatusNotFound) {
			return nil, nil
		}
		return nil, err
	}
	switch mr.State {
	case "merged":
		return &PullRequestState{State: StateMerged, MergedTargetSHA: mergedSHA(&mr), MergedAt: timePtr(parseTime(mr.MergedAt))}, nil
	case "closed":
		return &PullRequestState{State: StateClosed}, nil
	}
	var proj struct {
		Archived bool `json:"archived"`
	}
	if _, err := g.c.call(ctx, http.MethodGet, g.project(), nil, &proj); err != nil {
		return nil, err
	}
	if proj.Archived {
		return &PullRequestState{State: StateClosed}, nil
	}
	return &PullRequestState{State: StateOpen}, nil
}

func (g *gitlab) CreatePullRequest(ctx context.Context, title, head, base, description string) (string, error) {
	var mr glMR
	body := map[string]any{"title": title, "source_branch": head, "target_branch": base, "description": description}
	if _, err := g.c.call(ctx, http.MethodPost, g.project("merge_requests"), body, &mr); err != nil {
		return "", err
	}
	if mr.IID == "" {
		return "", errors.New("GitLab returned empty merge request response")
	}
	return string(mr.IID), nil
}

func (g *gitlab) UpdatePullRequest(ctx context.Context, id, title, description string) error {
	_, err := g.c.call(ctx, http.MethodPut, g.project("merge_requests", seg(id)), map[string]any{"title": title, "description": description}, nil)
	return err
}

func (g *gitlab) MergePullRequest(ctx context.Context, id, message, expectedHeadSHA string) (string, error) {
	body := map[string]any{"auto_merge": false, "should_remove_source_branch": false, "squash": false, "sha": expectedHeadSHA}
	if message != "" {
		body["merge_commit_message"] = message
	}
	var mr glMR
	if _, err := g.c.call(ctx, http.MethodPut, g.project("merge_requests", seg(id), "merge"), body, &mr); err != nil {
		return "", err
	}
	return mergedSHA(&mr), nil
}

func (g *gitlab) ClosePullRequest(ctx context.Context, id string) error {
	_, err := g.c.call(ctx, http.MethodPut, g.project("merge_requests", seg(id)), map[string]any{"state_event": "close"}, nil)
	return err
}

func (g *gitlab) AddLabels(ctx context.Context, id string, labels []string) error {
	have := map[string]bool{}
	for page := 1; ; page++ {
		var list []struct {
			Name string `json:"name"`
		}
		resp, err := g.c.call(ctx, http.MethodGet, g.project("labels")+fmt.Sprintf("?page=%d&per_page=100", page), nil, &list)
		if err != nil {
			return err
		}
		for _, l := range list {
			have[l.Name] = true
		}
		if len(list) == 0 {
			break
		}
		if np := resp.Header.Get("X-Next-Page"); np != "" {
			continue
		}
		if tp, err := strconv.Atoi(resp.Header.Get("X-Total-Pages")); err == nil && page < tp {
			continue
		}
		if resp.Header.Get("X-Next-Page") == "" && resp.Header.Get("X-Total-Pages") == "" && len(list) == 100 {
			continue
		}
		break
	}
	for _, l := range labels {
		if have[l] {
			continue
		}
		_, err := g.c.call(ctx, http.MethodPost, g.project("labels"), map[string]any{"name": l, "color": "#00254a"}, nil)
		if err != nil && !isStatus(err, http.StatusConflict) {
			return err
		}
	}
	_, err := g.c.call(ctx, http.MethodPut, g.project("merge_requests", seg(id)), map[string]any{"add_labels": strings.Join(labels, ",")}, nil)
	return err
}

func (g *gitlab) RemoveLabels(ctx context.Context, id string, labels []string) error {
	_, err := g.c.call(ctx, http.MethodPut, g.project("merge_requests", seg(id)), map[string]any{"remove_labels": strings.Join(labels, ",")}, nil)
	return err
}

func (g *gitlab) PullRequestURL(id string) string {
	return fmt.Sprintf("%s/%s/%s/-/merge_requests/%s", g.web, g.namespace, g.name, id)
}

var glTransition = regexp.MustCompile(`Cannot transition status via :\w+ from :(\w+)`)

func (g *gitlab) SetCommitStatus(ctx context.Context, in CommitStatusInput) (CommitStatusResult, error) {
	state := map[string]string{"pending": "pending", "success": "success", "failure": "failed"}[in.Phase]
	if state == "" {
		state = in.Phase
	}
	body := map[string]any{"state": state, "target_url": in.URL, "name": in.Name, "description": in.Description}
	var out struct {
		ID     jsonID `json:"id"`
		Status string `json:"status"`
	}
	_, err := g.c.call(ctx, http.MethodPost, g.project("statuses", seg(in.SHA)), body, &out)
	if err != nil {
		var he *HTTPError
		if errors.As(err, &he) && he.StatusCode == http.StatusBadRequest {
			if m := glTransition.FindStringSubmatch(errorMessage(he.Body)); m != nil && m[1] == state {
				return CommitStatusResult{SHA: in.SHA, Phase: in.Phase}, nil
			}
		}
		return CommitStatusResult{}, err
	}
	phase := "failure"
	switch out.Status {
	case "success":
		phase = "success"
	case "pending":
		phase = "pending"
	}
	return CommitStatusResult{ID: string(out.ID), SHA: in.SHA, Phase: phase}, nil
}
