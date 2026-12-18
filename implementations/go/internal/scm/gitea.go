package scm

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/resolve"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/scm/scmauth"
)

// gitea implements scm-gitea.md for Gitea and Forgejo.
type gitea struct {
	c           *httpClient
	forgejo     bool
	domain      string
	base        string
	owner, repo string
}

// giteaAuthHeader returns the Authorization header value of GT-1.
func giteaAuthHeader(res *resolve.Result) (string, error) {
	token, user, pass := res.SecretValue("token"), res.SecretValue("username"), res.SecretValue("password")
	if err := scmauth.GiteaCredentials(res.SecretName(), token, user, pass); err != nil {
		return "", err
	}
	if token != "" {
		return "token " + token, nil
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass)), nil
}

func newGitea(rt *core.Runtime, res *resolve.Result, forgejo bool) (*gitea, error) {
	var domain, owner, name string
	if forgejo {
		r := res.GitRepository.Spec.Forgejo
		if r == nil {
			return nil, errors.New("wrong ScmProvider configured for Repository")
		}
		domain, owner, name = res.Provider.Forgejo.Domain, r.Owner, r.Name
	} else {
		r := res.GitRepository.Spec.Gitea
		if r == nil {
			return nil, errors.New("wrong ScmProvider configured for Repository")
		}
		domain, owner, name = res.Provider.Gitea.Domain, r.Owner, r.Name
	}
	auth, err := giteaAuthHeader(res)
	if err != nil {
		return nil, err
	}
	g := &gitea{forgejo: forgejo, domain: domain, base: "https://" + domain + "/api/v1", owner: owner, repo: name}
	g.c = &httpClient{hc: newHTTPClient(rt, 60*time.Second), headers: map[string]string{"Authorization": auth, "Accept": "application/json"}}
	return g, nil
}

func (g *gitea) repoURL(parts ...string) string {
	u := g.base + "/repos/" + seg(g.owner) + "/" + seg(g.repo)
	for _, p := range parts {
		u += "/" + p
	}
	return u
}

type gtLabel struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type gtPR struct {
	Number         jsonID    `json:"number"`
	State          string    `json:"state"`
	Merged         bool      `json:"merged"`
	MergeCommitSHA string    `json:"merge_commit_sha"`
	MergedAt       string    `json:"merged_at"`
	CreatedAt      string    `json:"created_at"`
	Labels         []gtLabel `json:"labels"`
	Head           struct {
		Label string `json:"label"`
		Ref   string `json:"ref"`
	} `json:"head"`
	Base struct {
		Label string `json:"label"`
		Ref   string `json:"ref"`
	} `json:"base"`
}

const giteaPageLimit = 50

func (g *gitea) FindOpenPullRequest(ctx context.Context, source, target string) (*OpenPullRequest, error) {
	for page := 1; page <= 200; page++ {
		u := g.repoURL("pulls") + fmt.Sprintf("?state=open&page=%d&limit=%d", page, giteaPageLimit)
		var list []gtPR
		resp, err := g.c.call(ctx, http.MethodGet, u, nil, &list)
		if err != nil {
			return nil, err
		}
		for _, p := range list {
			if p.Head.Label == source && p.Base.Label == target {
				out := &OpenPullRequest{ID: string(p.Number), CreatedAt: parseTime(p.CreatedAt), LabelsReported: true, Labels: []string{}}
				for _, l := range p.Labels {
					out.Labels = append(out.Labels, l.Name)
				}
				return out, nil
			}
		}
		if len(list) == 0 {
			return nil, nil
		}
		if len(resp.Header.Values("Link")) > 0 {
			if nextLink(resp.Header) == "" {
				return nil, nil
			}
		} else if len(list) < giteaPageLimit {
			return nil, nil
		}
	}
	return nil, fmt.Errorf("no open pull request from %q to %q in the first 200 pages of open pull requests", source, target)
}

func (g *gitea) getPR(ctx context.Context, id string) (*gtPR, error) {
	var p gtPR
	if _, err := g.c.call(ctx, http.MethodGet, g.repoURL("pulls", seg(id)), nil, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

func (g *gitea) GetPullRequest(ctx context.Context, id string) (*PullRequestState, error) {
	p, err := g.getPR(ctx, id)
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
	}
	return &PullRequestState{State: StateOpen}, nil
}

func (g *gitea) CreatePullRequest(ctx context.Context, title, head, base, description string) (string, error) {
	var p gtPR
	body := map[string]any{"head": head, "base": base, "title": title, "body": description}
	if _, err := g.c.call(ctx, http.MethodPost, g.repoURL("pulls"), body, &p); err != nil {
		return "", err
	}
	if p.Number == "" || p.Number == "0" {
		return "", errors.New("Gitea returned empty pull request response")
	}
	return string(p.Number), nil
}

func (g *gitea) UpdatePullRequest(ctx context.Context, id, title, description string) error {
	_, err := g.c.call(ctx, http.MethodPatch, g.repoURL("pulls", seg(id)), map[string]any{"title": title, "body": description}, nil)
	return err
}

func (g *gitea) MergePullRequest(ctx context.Context, id, message, expectedHeadSHA string) (string, error) {
	p, err := g.getPR(ctx, id)
	if err != nil {
		return "", err
	}
	if p.State != "open" {
		return "", nil
	}
	body := map[string]any{"Do": "merge", "MergeMessageField": message, "MergeTitleField": "", "MergeCommitID": "",
		"head_commit_id": expectedHeadSHA, "force_merge": false, "merge_when_checks_succeed": false}
	if g.forgejo {
		body["delete_branch_after_merge"] = false
	}
	resp, err := g.c.do(ctx, http.MethodPost, g.repoURL("pulls", seg(id), "merge"), body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("gitea refused to merge pull request %s: %s", id, resp.Status)
	}
	return "", nil
}

func (g *gitea) ClosePullRequest(ctx context.Context, id string) error {
	p, err := g.getPR(ctx, id)
	if err != nil {
		return err
	}
	if p.State != "open" {
		return nil
	}
	body := map[string]any{"state": "closed"}
	if g.forgejo {
		body["title"], body["body"] = "", "" // GT-36 / GT-90
	}
	_, err = g.c.call(ctx, http.MethodPatch, g.repoURL("pulls", seg(id)), body, nil)
	return err
}

// labels lists repository labels by name (GT-40).
func (g *gitea) labels(ctx context.Context) (map[string]int64, error) {
	out := map[string]int64{}
	for page := 1; page <= 1000; page++ {
		var list []gtLabel
		resp, err := g.c.call(ctx, http.MethodGet, g.repoURL("labels")+fmt.Sprintf("?page=%d&limit=%d", page, giteaPageLimit), nil, &list)
		if err != nil {
			return nil, err
		}
		for _, l := range list {
			if _, ok := out[l.Name]; !ok {
				out[l.Name] = l.ID
			}
		}
		if len(list) < giteaPageLimit {
			break
		}
		if len(resp.Header.Values("Link")) > 0 && nextLink(resp.Header) == "" {
			break
		}
	}
	return out, nil
}

func (g *gitea) AddLabels(ctx context.Context, id string, labels []string) error {
	have, err := g.labels(ctx)
	if err != nil {
		return err
	}
	ids := make([]int64, 0, len(labels))
	for _, l := range labels {
		if lid, ok := have[l]; ok {
			ids = append(ids, lid)
			continue
		}
		var created gtLabel
		_, err := g.c.call(ctx, http.MethodPost, g.repoURL("labels"), map[string]any{"name": l, "color": "00254a", "description": ""}, &created)
		if err != nil {
			if !isStatus(err, http.StatusUnprocessableEntity) {
				return err
			}
			again, lerr := g.labels(ctx)
			if lerr != nil {
				return lerr
			}
			lid, ok := again[l]
			if !ok {
				return err
			}
			created.ID = lid
		}
		have[l] = created.ID
		ids = append(ids, created.ID)
	}
	_, err = g.c.call(ctx, http.MethodPost, g.repoURL("issues", seg(id), "labels"), map[string]any{"labels": ids}, nil)
	return err
}

func (g *gitea) RemoveLabels(ctx context.Context, id string, labels []string) error {
	have, err := g.labels(ctx)
	if err != nil {
		return err
	}
	for _, l := range labels {
		lid, ok := have[l]
		if !ok {
			continue
		}
		_, err := g.c.call(ctx, http.MethodDelete, g.repoURL("issues", seg(id), "labels", fmt.Sprint(lid)), nil, nil)
		if err != nil && !isStatus(err, http.StatusNotFound) {
			return err
		}
	}
	return nil
}

func (g *gitea) PullRequestURL(id string) string {
	return fmt.Sprintf("https://%s/%s/%s/pulls/%s", g.domain, g.owner, g.repo, id)
}

func (g *gitea) SetCommitStatus(ctx context.Context, in CommitStatusInput) (CommitStatusResult, error) {
	body := map[string]any{"state": in.Phase, "target_url": in.URL, "description": in.Description, "context": in.Name}
	var out struct {
		ID jsonID `json:"id"`
	}
	if _, err := g.c.call(ctx, http.MethodPost, g.repoURL("statuses", seg(in.SHA)), body, &out); err != nil {
		return CommitStatusResult{}, err
	}
	return CommitStatusResult{ID: string(out.ID), SHA: in.SHA, Phase: in.Phase}, nil
}
