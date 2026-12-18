package scm

import (
	"context"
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

// github implements scm-github.md.
type github struct {
	c           *httpClient
	base        string // API base (GH-1)
	owner, repo string
	domain      string
	app         *scmauth.GitHubApp
}

func newGitHub(ctx context.Context, rt *core.Runtime, res *resolve.Result) (*github, error) {
	p := res.Provider.GitHub
	r := res.GitRepository.Spec.GitHub
	if r == nil {
		return nil, errors.New("wrong ScmProvider configured for Repository")
	}
	app := &scmauth.GitHubApp{Domain: p.Domain, AppID: p.AppID, InstallationID: p.InstallationID,
		PrivateKeyPEM: []byte(res.SecretValue("githubAppPrivateKey")), SecretName: res.SecretName()}
	hc := newHTTPClient(rt, 60*time.Second)
	g := &github{base: scmauth.GitHubAPIBase(p.Domain), owner: r.Owner, repo: r.Name, domain: p.Domain, app: app}
	g.c = &httpClient{hc: hc, headers: map[string]string{"Accept": "application/vnd.github.v3+json"},
		auth: func(ctx context.Context, req *http.Request) error {
			tok, err := app.Token(ctx, hc, r.Owner)
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "token "+tok)
			return nil
		}}
	// SCM-6: building the client fails on bad App settings or a missing installation.
	if _, err := app.Token(ctx, hc, r.Owner); err != nil {
		return nil, err
	}
	return g, nil
}

func (g *github) repoURL(parts ...string) string {
	u := g.base + "/repos/" + seg(g.owner) + "/" + seg(g.repo)
	for _, p := range parts {
		u += "/" + p
	}
	return u
}

type ghRepo struct {
	ID       int64  `json:"id"`
	FullName string `json:"full_name"`
	Archived bool   `json:"archived"`
}

type ghRef struct {
	Ref   string  `json:"ref"`
	Label string  `json:"label"`
	SHA   string  `json:"sha"`
	Repo  *ghRepo `json:"repo"`
}

type ghLabel struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type ghPull struct {
	Number         jsonID    `json:"number"`
	State          string    `json:"state"`
	Merged         bool      `json:"merged"`
	MergeCommitSHA string    `json:"merge_commit_sha"`
	MergedAt       string    `json:"merged_at"`
	CreatedAt      string    `json:"created_at"`
	Head           ghRef     `json:"head"`
	Base           ghRef     `json:"base"`
	Labels         []ghLabel `json:"labels"`
}

func (g *github) matches(p *ghPull, source string) bool {
	if p.Head.Ref != source || p.Head.Repo == nil {
		return false
	}
	var baseID int64
	if p.Base.Repo != nil {
		baseID = p.Base.Repo.ID
	}
	if p.Head.Repo.ID != 0 && baseID != 0 {
		return p.Head.Repo.ID == baseID
	}
	return strings.EqualFold(p.Head.Repo.FullName, g.owner+"/"+g.repo)
}

func (g *github) listPulls(ctx context.Context, q url.Values, source string) (*ghPull, error) {
	u := g.repoURL("pulls") + "?" + q.Encode()
	for u != "" {
		var page []ghPull
		resp, err := g.c.call(ctx, http.MethodGet, u, nil, &page)
		if err != nil {
			return nil, err
		}
		for i := range page {
			if g.matches(&page[i], source) {
				return &page[i], nil
			}
		}
		next := nextLink(resp.Header)
		if next != "" {
			next = resolveRef(u, next)
		}
		u = next
	}
	return nil, nil
}

func (g *github) FindOpenPullRequest(ctx context.Context, source, target string) (*OpenPullRequest, error) {
	q := url.Values{"base": {target}, "head": {g.owner + ":" + source}, "state": {"open"}, "per_page": {"100"}}
	p, err := g.listPulls(ctx, q, source)
	if err != nil {
		return nil, err
	}
	if p == nil {
		q.Del("head")
		if p, err = g.listPulls(ctx, q, source); err != nil {
			return nil, err
		}
	}
	if p == nil {
		return nil, nil
	}
	out := &OpenPullRequest{ID: string(p.Number), CreatedAt: parseTime(p.CreatedAt), LabelsReported: true, Labels: []string{}}
	for _, l := range p.Labels {
		out.Labels = append(out.Labels, l.Name)
	}
	return out, nil
}

func (g *github) GetPullRequest(ctx context.Context, id string) (*PullRequestState, error) {
	var p ghPull
	_, err := g.c.call(ctx, http.MethodGet, g.repoURL("pulls", seg(id)), nil, &p)
	if err != nil {
		if isStatus(err, http.StatusNotFound) {
			return nil, nil
		}
		return nil, err
	}
	switch {
	case p.Merged:
		return &PullRequestState{State: StateMerged, MergedTargetSHA: p.MergeCommitSHA, MergedAt: timePtr(parseTime(p.MergedAt))}, nil
	case p.State == "closed":
		return &PullRequestState{State: StateClosed}, nil
	case p.Base.Repo != nil && p.Base.Repo.Archived:
		return &PullRequestState{State: StateClosed}, nil
	}
	return &PullRequestState{State: StateOpen}, nil
}

func (g *github) CreatePullRequest(ctx context.Context, title, head, base, description string) (string, error) {
	var p ghPull
	body := map[string]any{"title": title, "head": head, "base": base, "body": description}
	if _, err := g.c.call(ctx, http.MethodPost, g.repoURL("pulls"), body, &p); err != nil {
		return "", err
	}
	if p.Number == "" || p.Number == "0" {
		return "", errors.New("GitHub returned empty pull request response")
	}
	return string(p.Number), nil
}

func (g *github) UpdatePullRequest(ctx context.Context, id, title, description string) error {
	_, err := g.c.call(ctx, http.MethodPatch, g.repoURL("pulls", seg(id)), map[string]any{"title": title, "body": description}, nil)
	return err
}

func (g *github) MergePullRequest(ctx context.Context, id, message, expectedHeadSHA string) (string, error) {
	body := map[string]any{"merge_method": "merge", "sha": expectedHeadSHA}
	if message != "" {
		body["commit_message"] = message
	}
	var out struct {
		SHA    string `json:"sha"`
		Merged bool   `json:"merged"`
	}
	if _, err := g.c.call(ctx, http.MethodPut, g.repoURL("pulls", seg(id), "merge"), body, &out); err != nil {
		return "", err
	}
	return out.SHA, nil
}

func (g *github) ClosePullRequest(ctx context.Context, id string) error {
	_, err := g.c.call(ctx, http.MethodPatch, g.repoURL("pulls", seg(id)), map[string]any{"state": "closed"}, nil)
	return err
}

// listLabels lists repository label names (GH-40), stopping early once every wanted name is known.
func (g *github) listLabels(ctx context.Context, want []string) (map[string]bool, error) {
	have := map[string]bool{}
	u := g.repoURL("labels") + "?per_page=100"
	for u != "" {
		var page []ghLabel
		resp, err := g.c.call(ctx, http.MethodGet, u, nil, &page)
		if err != nil {
			return nil, err
		}
		for _, l := range page {
			have[l.Name] = true
		}
		all := true
		for _, w := range want {
			if !have[w] {
				all = false
				break
			}
		}
		if all {
			break
		}
		next := nextLink(resp.Header)
		if next != "" {
			next = resolveRef(u, next)
		}
		u = next
	}
	return have, nil
}

func (g *github) AddLabels(ctx context.Context, id string, labels []string) error {
	have, err := g.listLabels(ctx, labels)
	if err != nil {
		return err
	}
	for _, l := range labels {
		if have[l] {
			continue
		}
		_, err := g.c.call(ctx, http.MethodPost, g.repoURL("labels"), map[string]any{"name": l, "color": "00254a"}, nil)
		if err != nil {
			if !isStatus(err, http.StatusUnprocessableEntity) {
				return err
			}
			again, lerr := g.listLabels(ctx, []string{l})
			if lerr != nil {
				return lerr
			}
			if !again[l] {
				return err
			}
		}
		have[l] = true
	}
	_, err = g.c.call(ctx, http.MethodPost, g.repoURL("issues", seg(id), "labels"), labels, nil)
	return err
}

func (g *github) RemoveLabels(ctx context.Context, id string, labels []string) error {
	for _, l := range labels {
		_, err := g.c.call(ctx, http.MethodDelete, g.repoURL("issues", seg(id), "labels", seg(l)), nil, nil)
		if err != nil && !isStatus(err, http.StatusNotFound) {
			return err
		}
	}
	return nil
}

func (g *github) PullRequestURL(id string) string {
	u, err := url.Parse(g.base)
	host := "api.github.com"
	if err == nil {
		host = u.Host
	}
	if host == "api.github.com" {
		return fmt.Sprintf("https://github.com/%s/%s/pull/%s", g.owner, g.repo, id)
	}
	return fmt.Sprintf("https://%s/%s/%s/pull/%s", host, g.owner, g.repo, id)
}

func (g *github) SetCommitStatus(ctx context.Context, in CommitStatusInput) (CommitStatusResult, error) {
	completed := in.Phase == "success" || in.Phase == "failure"
	now := time.Now().UTC().Format(time.RFC3339)
	body := map[string]any{"name": in.Name}
	if completed {
		body["status"] = "completed"
		body["conclusion"] = in.Phase
		body["completed_at"] = now
	} else {
		body["status"] = "in_progress"
	}
	if in.URL != "" {
		body["details_url"] = in.URL
	}
	if in.Name != "" && in.Description != "" {
		body["output"] = map[string]any{"title": in.Name, "summary": in.Description}
	}
	create := in.PrevSHA != in.SHA || in.PrevID == "" ||
		((in.PrevPhase == "success" || in.PrevPhase == "failure") && in.PrevPhase != in.Phase)
	var out struct {
		ID jsonID `json:"id"`
	}
	if !create {
		_, err := g.c.call(ctx, http.MethodPatch, g.repoURL("check-runs", seg(in.PrevID)), body, &out)
		if err == nil {
			id := string(out.ID)
			if id == "" {
				id = in.PrevID
			}
			return CommitStatusResult{ID: id, SHA: in.SHA, Phase: in.Phase}, nil
		}
		if !isStatus(err, http.StatusNotFound) {
			return CommitStatusResult{}, err
		}
	}
	body["head_sha"] = in.SHA
	body["started_at"] = now
	if _, err := g.c.call(ctx, http.MethodPost, g.repoURL("check-runs"), body, &out); err != nil {
		return CommitStatusResult{}, err
	}
	return CommitStatusResult{ID: string(out.ID), SHA: in.SHA, Phase: in.Phase}, nil
}
