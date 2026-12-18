package scm

import (
	"context"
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

// bitbucketCloud implements scm-bitbucket-cloud.md.
type bitbucketCloud struct {
	c           *httpClient
	base, web   string
	owner, repo string
}

func newBitbucketCloud(rt *core.Runtime, res *resolve.Result) (*bitbucketCloud, error) {
	r := res.GitRepository.Spec.BitbucketCloud
	if r == nil {
		return nil, errors.New("wrong ScmProvider configured for Repository")
	}
	token := res.SecretValue("token")
	if token == "" {
		return nil, scmauth.MissingTokenError(res.SecretName())
	}
	b := &bitbucketCloud{base: "https://api.bitbucket.org/2.0", web: "https://bitbucket.org", owner: r.Owner, repo: r.Name}
	if d := res.Provider.BitbucketCloud.Domain; d != "" {
		b.base, b.web = "https://"+d+"/2.0", "https://"+d
	}
	b.c = &httpClient{hc: newHTTPClient(rt, 60*time.Second), headers: map[string]string{"Authorization": "Bearer " + token, "Accept": "application/json"}}
	return b, nil
}

func (b *bitbucketCloud) repoURL(parts ...string) string {
	u := b.base + "/repositories/" + seg(b.owner) + "/" + seg(b.repo)
	for _, p := range parts {
		u += "/" + p
	}
	return u
}

func (b *bitbucketCloud) prURL(parts ...string) string {
	return b.repoURL(append([]string{"pullrequests"}, parts...)...)
}

func bbQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

type bbPR struct {
	ID          jsonID `json:"id"`
	State       string `json:"state"`
	CreatedOn   string `json:"created_on"`
	MergeCommit *struct {
		Hash string `json:"hash"`
	} `json:"merge_commit"`
}

func (b *bitbucketCloud) FindOpenPullRequest(ctx context.Context, source, target string) (*OpenPullRequest, error) {
	q := fmt.Sprintf("source.branch.name=%s AND destination.branch.name=%s AND state=\"OPEN\"", bbQuote(source), bbQuote(target))
	u := b.prURL() + "/?q=" + strings.ReplaceAll(url.QueryEscape(q), "+", "%20")
	for pages := 0; u != ""; pages++ {
		if pages >= 1000 {
			return nil, fmt.Errorf("no open pull request from %q to %q in the first 1000 pages of open pull requests", source, target)
		}
		var page struct {
			Values []bbPR  `json:"values"`
			Next   *string `json:"next"`
		}
		if _, err := b.c.call(ctx, http.MethodGet, u, nil, &page); err != nil {
			return nil, err
		}
		if len(page.Values) > 0 {
			p := page.Values[0]
			return &OpenPullRequest{ID: string(p.ID), CreatedAt: parseTime(p.CreatedOn)}, nil
		}
		u = ""
		if page.Next != nil && *page.Next != "" {
			u = resolveRef(b.base+"/", *page.Next)
		}
	}
	return nil, nil
}

// resolveHash turns a (short) commit hash into the full one (BBC-15).
func (b *bitbucketCloud) resolveHash(ctx context.Context, hash string) (string, error) {
	var c struct {
		Hash string `json:"hash"`
	}
	if _, err := b.c.call(ctx, http.MethodGet, b.repoURL("commit", seg(hash)), nil, &c); err != nil {
		return "", err
	}
	if !fullSHA(c.Hash) {
		return "", fmt.Errorf("bitbucket returned an invalid commit hash %q for %q", c.Hash, hash)
	}
	return c.Hash, nil
}

func fullSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (b *bitbucketCloud) GetPullRequest(ctx context.Context, id string) (*PullRequestState, error) {
	var p bbPR
	if _, err := b.c.call(ctx, http.MethodGet, b.prURL(seg(id)), nil, &p); err != nil {
		if isStatus(err, http.StatusNotFound) {
			return nil, nil
		}
		return nil, err
	}
	switch p.State {
	case "MERGED":
		st := &PullRequestState{State: StateMerged}
		if p.MergeCommit != nil && p.MergeCommit.Hash != "" {
			h, err := b.resolveHash(ctx, p.MergeCommit.Hash)
			if err != nil {
				return nil, err
			}
			st.MergedTargetSHA = h
		}
		return st, nil
	case "DECLINED", "SUPERSEDED":
		return &PullRequestState{State: StateClosed}, nil
	}
	return &PullRequestState{State: StateOpen}, nil
}

func (b *bitbucketCloud) CreatePullRequest(ctx context.Context, title, head, base, description string) (string, error) {
	body := map[string]any{"title": title, "description": description,
		"source": map[string]any{"branch": map[string]any{"name": head}}, "destination": map[string]any{"branch": map[string]any{"name": base}},
		"reviewers": []any{}, "message": "", "close_source_branch": false}
	var p bbPR
	if _, err := b.c.call(ctx, http.MethodPost, b.prURL()+"/", body, &p); err != nil {
		return "", err
	}
	if p.ID == "" {
		return "", errors.New("Bitbucket returned empty pull request response")
	}
	return string(p.ID), nil
}

func emptyBBBody() map[string]any {
	return map[string]any{"title": "", "description": "", "source": map[string]any{}, "destination": map[string]any{},
		"reviewers": []any{}, "message": "", "close_source_branch": false}
}

func (b *bitbucketCloud) UpdatePullRequest(ctx context.Context, id, title, description string) error {
	body := emptyBBBody()
	body["title"], body["description"] = title, description
	_, err := b.c.call(ctx, http.MethodPut, b.prURL(seg(id)), body, nil)
	return err
}

func (b *bitbucketCloud) MergePullRequest(ctx context.Context, id, message, _ string) (string, error) {
	body := emptyBBBody()
	body["message"] = message
	resp, err := b.c.call(ctx, http.MethodPost, b.prURL(seg(id), "merge"), body, nil, http.StatusOK)
	if err != nil {
		var he *HTTPError
		if errors.As(err, &he) {
			he.Message = strings.TrimSpace(string(he.Body))
		}
		return "", err
	}
	var p bbPR
	if json.Unmarshal(resp.Body, &p) != nil || p.MergeCommit == nil || p.MergeCommit.Hash == "" {
		return "", nil
	}
	h, err := b.resolveHash(ctx, p.MergeCommit.Hash)
	if err != nil {
		return "", nil
	}
	return h, nil
}

func (b *bitbucketCloud) ClosePullRequest(ctx context.Context, id string) error {
	_, err := b.c.call(ctx, http.MethodPost, b.prURL(seg(id), "decline"), emptyBBBody(), nil)
	return err
}

func (b *bitbucketCloud) AddLabels(context.Context, string, []string) error {
	return errors.New("bitbucket cloud does not support pull request labels")
}

func (b *bitbucketCloud) RemoveLabels(context.Context, string, []string) error {
	return errors.New("bitbucket cloud does not support pull request labels")
}

func (b *bitbucketCloud) PullRequestURL(id string) string {
	return fmt.Sprintf("%s/%s/%s/pull-requests/%s", b.web, b.owner, b.repo, id)
}

func (b *bitbucketCloud) SetCommitStatus(ctx context.Context, in CommitStatusInput) (CommitStatusResult, error) {
	state := map[string]string{"pending": "INPROGRESS", "success": "SUCCESSFUL", "failure": "FAILED"}[in.Phase]
	if state == "" {
		state = in.Phase
	}
	key := in.Name
	if r := []rune(key); len(r) > 40 {
		key = string(r[:40])
	}
	target := in.URL
	if target == "" {
		target = fmt.Sprintf("%s/%s/%s/commits/%s", b.web, b.owner, b.repo, in.SHA)
	}
	body := map[string]any{"key": key, "state": state, "url": target, "description": in.Description}
	resp, err := b.c.call(ctx, http.MethodPost, b.repoURL("commit", seg(in.SHA), "statuses", "build"), body, nil)
	if err != nil {
		return CommitStatusResult{}, err
	}
	var out map[string]any
	_ = json.Unmarshal(resp.Body, &out)
	s, ok := out["state"].(string)
	if !ok {
		return CommitStatusResult{}, errors.New("state field missing or invalid type in Bitbucket API response")
	}
	phase := "failure"
	switch s {
	case "SUCCESSFUL":
		phase = "success"
	case "INPROGRESS":
		phase = "pending"
	}
	return CommitStatusResult{SHA: in.SHA, Phase: phase}, nil
}
