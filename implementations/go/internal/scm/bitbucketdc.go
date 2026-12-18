package scm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/resolve"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/scm/scmauth"
)

// bitbucketDC implements scm-bitbucket-datacenter.md.
type bitbucketDC struct {
	c             *httpClient
	domain        string
	project, repo string
}

func bbdcAuthHeader(res *resolve.Result) (string, error) {
	token, user, pass := res.SecretValue("token"), res.SecretValue("username"), res.SecretValue("password")
	if err := scmauth.BitbucketDataCenterCredentials(res.SecretName(), token, user, pass); err != nil {
		return "", err
	}
	if token != "" {
		return "Bearer " + token, nil
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass)), nil
}

func newBitbucketDC(rt *core.Runtime, res *resolve.Result) (*bitbucketDC, error) {
	r := res.GitRepository.Spec.BitbucketDataCenter
	if r == nil {
		return nil, errors.New("wrong ScmProvider configured for Repository")
	}
	auth, err := bbdcAuthHeader(res)
	if err != nil {
		return nil, err
	}
	b := &bitbucketDC{domain: res.Provider.BitbucketDataCenter.Domain, project: r.Project, repo: r.Name}
	b.c = &httpClient{hc: newHTTPClient(rt, 30*time.Second),
		headers: map[string]string{"Authorization": auth, "Accept": "application/json", "Content-Type": "application/json"}}
	return b, nil
}

func (b *bitbucketDC) prPath() string {
	return "/rest/api/1.0/projects/" + seg(b.project) + "/repos/" + seg(b.repo) + "/pull-requests"
}

func (b *bitbucketDC) prURL(parts ...string) string {
	u := "https://" + b.domain + b.prPath()
	for _, p := range parts {
		u += "/" + p
	}
	return u
}

func (b *bitbucketDC) ref(branch string) map[string]any {
	return map[string]any{"id": "refs/heads/" + branch, "repository": map[string]any{"slug": b.repo, "project": map[string]any{"key": b.project}}}
}

type bbdcRef struct {
	ID           string `json:"id"`
	DisplayID    string `json:"displayId"`
	LatestCommit string `json:"latestCommit"`
	Repository   struct {
		Slug    string `json:"slug"`
		Project struct {
			Key string `json:"key"`
		} `json:"project"`
	} `json:"repository"`
}

type bbdcPR struct {
	ID          jsonID  `json:"id"`
	Version     int64   `json:"version"`
	State       string  `json:"state"`
	CreatedDate int64   `json:"createdDate"`
	ClosedDate  int64   `json:"closedDate"`
	FromRef     bbdcRef `json:"fromRef"`
	ToRef       bbdcRef `json:"toRef"`
	Properties  struct {
		MergeCommit *struct {
			ID string `json:"id"`
		} `json:"mergeCommit"`
	} `json:"properties"`
}

func (p *bbdcPR) mergeCommit() string {
	if p.Properties.MergeCommit == nil {
		return ""
	}
	return p.Properties.MergeCommit.ID
}

func msTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

func (b *bitbucketDC) FindOpenPullRequest(ctx context.Context, source, target string) (*OpenPullRequest, error) {
	start := -1
	for page := 0; page < 10; page++ {
		u := b.prURL() + "?at=" + url.QueryEscape("refs/heads/"+source) + "&direction=OUTGOING&limit=50&state=OPEN"
		if start >= 0 {
			u += fmt.Sprintf("&start=%d", start)
		}
		resp, err := b.c.do(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("unexpected status code %d when listing pull requests: %s", resp.StatusCode, strings.TrimSpace(string(resp.Body)))
		}
		var pg struct {
			Values        []bbdcPR `json:"values"`
			IsLastPage    bool     `json:"isLastPage"`
			NextPageStart *int     `json:"nextPageStart"`
		}
		if err := json.Unmarshal(resp.Body, &pg); err != nil {
			return nil, fmt.Errorf("GET %s: failed to decode response: %w", u, err)
		}
		for _, p := range pg.Values {
			if p.FromRef.DisplayID == source && p.ToRef.DisplayID == target &&
				strings.EqualFold(p.ToRef.Repository.Project.Key, b.project) && strings.EqualFold(p.ToRef.Repository.Slug, b.repo) {
				return &OpenPullRequest{ID: string(p.ID), CreatedAt: msTime(p.CreatedDate)}, nil
			}
		}
		if pg.IsLastPage || pg.NextPageStart == nil {
			return nil, nil
		}
		start = *pg.NextPageStart
	}
	return nil, fmt.Errorf("no matching open pull request in the first 10 pages of %s", b.prPath())
}

func (b *bitbucketDC) getPR(ctx context.Context, id string) (*bbdcPR, error) {
	var p bbdcPR
	if _, err := b.c.call(ctx, http.MethodGet, b.prURL(seg(id)), nil, &p, http.StatusOK); err != nil {
		return nil, err
	}
	return &p, nil
}

func (b *bitbucketDC) GetPullRequest(ctx context.Context, id string) (*PullRequestState, error) {
	p, err := b.getPR(ctx, id)
	if err != nil {
		if isStatus(err, http.StatusNotFound) {
			return nil, nil
		}
		return nil, err
	}
	switch p.State {
	case "MERGED":
		st := &PullRequestState{State: StateMerged, MergedTargetSHA: p.mergeCommit(), MergedAt: timePtr(msTime(p.ClosedDate))}
		if st.MergedTargetSHA == "" {
			sha, err := b.mergeFromActivities(ctx, id)
			if err != nil {
				return nil, err
			}
			st.MergedTargetSHA = sha
		}
		return st, nil
	case "DECLINED", "SUPERSEDED":
		return &PullRequestState{State: StateClosed}, nil
	}
	return &PullRequestState{State: StateOpen}, nil
}

func (b *bitbucketDC) mergeFromActivities(ctx context.Context, id string) (string, error) {
	start := 0
	for page := 0; page < 10; page++ {
		var pg struct {
			Values []struct {
				Action string `json:"action"`
				Commit *struct {
					ID string `json:"id"`
				} `json:"commit"`
			} `json:"values"`
			IsLastPage    bool `json:"isLastPage"`
			NextPageStart *int `json:"nextPageStart"`
		}
		u := b.prURL(seg(id), "activities") + fmt.Sprintf("?start=%d&limit=50", start)
		if _, err := b.c.call(ctx, http.MethodGet, u, nil, &pg, http.StatusOK); err != nil {
			return "", err
		}
		for _, a := range pg.Values {
			if a.Action == "MERGED" {
				if a.Commit != nil {
					return a.Commit.ID, nil
				}
				return "", nil
			}
		}
		if pg.IsLastPage || pg.NextPageStart == nil {
			break
		}
		start = *pg.NextPageStart
	}
	return "", nil
}

func (b *bitbucketDC) CreatePullRequest(ctx context.Context, title, head, base, description string) (string, error) {
	body := map[string]any{"title": title, "description": description, "fromRef": b.ref(head), "toRef": b.ref(base), "reviewers": []any{}}
	resp, err := b.c.do(ctx, http.MethodPost, b.prURL(), body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("unexpected status code %d when creating pull request: %s", resp.StatusCode, strings.TrimSpace(string(resp.Body)))
	}
	var p bbdcPR
	if err := json.Unmarshal(resp.Body, &p); err != nil || p.ID == "" {
		return "", errors.New("Bitbucket Data Center returned empty pull request response")
	}
	return string(p.ID), nil
}

func (b *bitbucketDC) UpdatePullRequest(ctx context.Context, id, title, description string) error {
	p, err := b.getPR(ctx, id)
	if err != nil {
		return err
	}
	idNum := any(string(p.ID))
	var n json.Number = json.Number(p.ID)
	if v, err := n.Int64(); err == nil {
		idNum = v
	}
	body := map[string]any{"id": idNum, "version": p.Version, "title": title, "description": description,
		"fromRef": b.ref(p.FromRef.DisplayID), "toRef": b.ref(p.ToRef.DisplayID), "reviewers": []any{}}
	resp, err := b.c.do(ctx, http.MethodPut, b.prURL(seg(id)), body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code %d when updating pull request: %s", resp.StatusCode, strings.TrimSpace(string(resp.Body)))
	}
	return nil
}

func (b *bitbucketDC) MergePullRequest(ctx context.Context, id, message, expectedHeadSHA string) (string, error) {
	p, err := b.getPR(ctx, id)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(p.FromRef.LatestCommit, expectedHeadSHA) {
		return "", fmt.Errorf("source branch head %q of pull request %s does not match the expected merge SHA %q", p.FromRef.LatestCommit, id, expectedHeadSHA)
	}
	body := map[string]any{"strategyId": "no-ff"}
	if message != "" {
		body["message"] = message
	}
	resp, err := b.c.do(ctx, http.MethodPost, b.prURL(seg(id), "merge")+fmt.Sprintf("?version=%d", p.Version), body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected status code %d when merging pull request: %s", resp.StatusCode, strings.TrimSpace(string(resp.Body)))
	}
	var out bbdcPR
	if json.Unmarshal(resp.Body, &out) != nil {
		return "", nil
	}
	return out.mergeCommit(), nil
}

func (b *bitbucketDC) ClosePullRequest(ctx context.Context, id string) error {
	p, err := b.getPR(ctx, id)
	if err != nil {
		return err
	}
	resp, err := b.c.do(ctx, http.MethodPost, b.prURL(seg(id), "decline")+fmt.Sprintf("?version=%d", p.Version), nil)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code %d when declining pull request: %s", resp.StatusCode, strings.TrimSpace(string(resp.Body)))
	}
	return nil
}

func (b *bitbucketDC) AddLabels(context.Context, string, []string) error {
	return errors.New("bitbucket datacenter does not support pull request labels")
}

func (b *bitbucketDC) RemoveLabels(context.Context, string, []string) error {
	return errors.New("bitbucket datacenter does not support pull request labels")
}

func (b *bitbucketDC) PullRequestURL(id string) string {
	return fmt.Sprintf("https://%s/projects/%s/repos/%s/pull-requests/%s", b.domain, b.project, b.repo, id)
}

func (b *bitbucketDC) SetCommitStatus(ctx context.Context, in CommitStatusInput) (CommitStatusResult, error) {
	state := map[string]string{"pending": "INPROGRESS", "success": "SUCCESSFUL", "failure": "FAILED"}[in.Phase]
	if state == "" {
		state = in.Phase
	}
	target := in.URL
	if target == "" {
		target = fmt.Sprintf("https://%s/projects/%s/repos/%s/commits/%s", b.domain, b.project, b.repo, in.SHA)
	}
	body := map[string]any{"state": state, "key": in.Name, "parent": in.Name, "name": in.Name, "url": target, "description": in.Description}
	u := "https://" + b.domain + "/rest/api/1.0/projects/" + seg(b.project) + "/repos/" + seg(b.repo) + "/commits/" + seg(in.SHA) + "/builds"
	resp, err := b.c.do(ctx, http.MethodPost, u, body)
	if err != nil {
		return CommitStatusResult{}, err
	}
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusCreated, http.StatusOK:
		return CommitStatusResult{SHA: in.SHA, Phase: in.Phase}, nil
	}
	return CommitStatusResult{}, fmt.Errorf("unexpected status code %d when setting build status", resp.StatusCode)
}
