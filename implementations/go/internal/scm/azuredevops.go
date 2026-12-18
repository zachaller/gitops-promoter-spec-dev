package scm

import (
	"context"
	"encoding/base64"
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

const azAPIVersion = "7.1"

// azure implements scm-azuredevops.md.
type azure struct {
	c                   *httpClient
	domain              string
	org, project, repo  string
	orgURL              string
	pollInterval        time.Duration
	pollTimeout         time.Duration
	statusPolicyTimeout time.Duration
}

// azureAuth returns the request authenticator of AZ-2.
func azureAuth(rt *core.Runtime, res *resolve.Result) (func(ctx context.Context, req *http.Request) error, error) {
	p := res.Provider.AzureDevOps
	if wi := p.WorkloadIdentity; wi != nil && res.Secret == nil {
		hc := newHTTPClient(rt, 30*time.Second)
		return func(ctx context.Context, req *http.Request) error {
			tok, err := scmauth.AzureWorkloadToken(ctx, hc, wi.ClientID, wi.TenantID)
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "Bearer "+tok)
			return nil
		}, nil
	}
	token := res.SecretValue("token")
	if token == "" {
		return nil, scmauth.ErrAzureTokenNotFound
	}
	h := "Basic " + base64.StdEncoding.EncodeToString([]byte(":"+token))
	return func(_ context.Context, req *http.Request) error {
		req.Header.Set("Authorization", h)
		return nil
	}, nil
}

func newAzure(rt *core.Runtime, res *resolve.Result) (*azure, error) {
	r := res.GitRepository.Spec.AzureDevOps
	if r == nil {
		return nil, errors.New("wrong ScmProvider configured for Repository")
	}
	auth, err := azureAuth(rt, res)
	if err != nil {
		return nil, err
	}
	p := res.Provider.AzureDevOps
	domain := p.Domain
	if domain == "" {
		domain = "dev.azure.com"
	}
	a := &azure{domain: domain, org: p.Organization, project: r.Project, repo: r.Name,
		orgURL: "https://" + domain + "/" + seg(p.Organization), pollInterval: time.Second, pollTimeout: 30 * time.Second,
		statusPolicyTimeout: 30 * time.Second}
	a.c = &httpClient{hc: newHTTPClient(rt, 60*time.Second), headers: map[string]string{"Accept": "application/json"}, auth: auth}
	return a, nil
}

func withVersion(u string, q url.Values) string {
	if q == nil {
		q = url.Values{}
	}
	q.Set("api-version", azAPIVersion)
	return u + "?" + q.Encode()
}

func (a *azure) repoURL(parts ...string) string {
	u := a.orgURL + "/" + seg(a.project) + "/_apis/git/repositories/" + seg(a.repo)
	for _, p := range parts {
		u += "/" + p
	}
	return u
}

func (a *azure) prByID(id string) string {
	return a.orgURL + "/" + seg(a.project) + "/_apis/git/pullRequests/" + seg(id)
}

func refName(b string) string {
	if strings.HasPrefix(b, "refs/") {
		return b
	}
	return "refs/heads/" + b
}

type azPR struct {
	PullRequestID       jsonID `json:"pullRequestId"`
	Status              string `json:"status"`
	CreationDate        string `json:"creationDate"`
	ClosedDate          string `json:"closedDate"`
	MergeStatus         string `json:"mergeStatus"`
	MergeFailureMessage string `json:"mergeFailureMessage"`
	LastMergeCommit     *struct {
		CommitID string `json:"commitId"`
	} `json:"lastMergeCommit"`
}

func (p *azPR) mergeCommit() string {
	if p.LastMergeCommit == nil {
		return ""
	}
	return p.LastMergeCommit.CommitID
}

func (a *azure) FindOpenPullRequest(ctx context.Context, source, target string) (*OpenPullRequest, error) {
	q := url.Values{"searchCriteria.status": {"active"}, "searchCriteria.sourceRefName": {refName(source)},
		"searchCriteria.targetRefName": {refName(target)}}
	var out struct {
		Value []azPR `json:"value"`
	}
	if _, err := a.c.call(ctx, http.MethodGet, withVersion(a.repoURL("pullRequests"), q), nil, &out); err != nil {
		return nil, err
	}
	if len(out.Value) == 0 {
		return nil, nil
	}
	p := out.Value[0]
	return &OpenPullRequest{ID: string(p.PullRequestID), CreatedAt: parseTime(p.CreationDate)}, nil
}

func (a *azure) getPR(ctx context.Context, id string) (*azPR, error) {
	var p azPR
	if _, err := a.c.call(ctx, http.MethodGet, withVersion(a.prByID(id), nil), nil, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

func (a *azure) GetPullRequest(ctx context.Context, id string) (*PullRequestState, error) {
	p, err := a.getPR(ctx, id)
	if err != nil {
		if isStatus(err, http.StatusNotFound) {
			return nil, nil
		}
		return nil, err
	}
	st := &PullRequestState{State: StateOpen}
	switch p.Status {
	case "completed":
		st.State, st.MergedTargetSHA = StateMerged, p.mergeCommit()
		st.MergedAt = timePtr(parseTime(p.ClosedDate))
	case "abandoned":
		st.State = StateClosed
	}
	return st, nil
}

func (a *azure) CreatePullRequest(ctx context.Context, title, head, base, description string) (string, error) {
	if title == "" {
		return "", errors.New("title is required for pull request creation")
	}
	body := map[string]any{"title": title, "description": description, "sourceRefName": refName(head), "targetRefName": refName(base)}
	var p azPR
	if _, err := a.c.call(ctx, http.MethodPost, withVersion(a.repoURL("pullRequests"), nil), body, &p); err != nil {
		return "", err
	}
	if p.PullRequestID == "" {
		return "", errors.New("Azure DevOps returned empty pull request response")
	}
	return string(p.PullRequestID), nil
}

func (a *azure) UpdatePullRequest(ctx context.Context, id, title, description string) error {
	_, err := a.c.call(ctx, http.MethodPatch, withVersion(a.repoURL("pullRequests", seg(id)), nil), map[string]any{"title": title, "description": description}, nil)
	return err
}

func (a *azure) MergePullRequest(ctx context.Context, id, message, expectedHeadSHA string) (string, error) {
	body := map[string]any{
		"status":                "completed",
		"lastMergeSourceCommit": map[string]any{"commitId": expectedHeadSHA},
		"completionOptions":     map[string]any{"mergeCommitMessage": message, "deleteSourceBranch": false},
	}
	if _, err := a.c.call(ctx, http.MethodPatch, withVersion(a.repoURL("pullRequests", seg(id)), nil), body, nil); err != nil {
		return "", err
	}
	deadline := time.Now().Add(a.pollTimeout)
	lastStatus := ""
	for {
		p, err := a.getPR(ctx, id)
		if err != nil {
			return "", fmt.Errorf("failed to get pull request %s after requesting completion: %w", id, err)
		}
		lastStatus = p.MergeStatus
		switch {
		case p.Status == "completed":
			return p.mergeCommit(), nil
		case p.Status == "abandoned":
			return "", fmt.Errorf("pull request %s was abandoned while waiting for it to complete", id)
		case p.MergeFailureMessage != "":
			return "", fmt.Errorf("pull request %s could not be completed: %s", id, p.MergeFailureMessage)
		}
		if !time.Now().Add(a.pollInterval).Before(deadline.Add(time.Millisecond)) {
			return "", fmt.Errorf("pull request %s was not completed within 30s of the completion request (mergeStatus %q)", id, lastStatus)
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("failed to get pull request %s after requesting completion: %w", id, ctx.Err())
		case <-time.After(a.pollInterval):
		}
	}
}

func (a *azure) ClosePullRequest(ctx context.Context, id string) error {
	_, err := a.c.call(ctx, http.MethodPatch, withVersion(a.repoURL("pullRequests", seg(id)), nil), map[string]any{"status": "abandoned"}, nil)
	return err
}

func (a *azure) AddLabels(ctx context.Context, id string, labels []string) error {
	for _, l := range labels {
		if _, err := a.c.call(ctx, http.MethodPost, withVersion(a.repoURL("pullRequests", seg(id), "labels"), nil), map[string]any{"name": l}, nil); err != nil {
			return err
		}
	}
	return nil
}

func (a *azure) RemoveLabels(ctx context.Context, id string, labels []string) error {
	for _, l := range labels {
		_, err := a.c.call(ctx, http.MethodDelete, withVersion(a.repoURL("pullRequests", seg(id), "labels", seg(l)), nil), nil, nil)
		if err != nil && !isStatus(err, http.StatusNotFound) {
			return err
		}
	}
	return nil
}

func (a *azure) PullRequestURL(id string) string {
	return fmt.Sprintf("https://%s/%s/%s/_git/%s/pullrequest/%s", a.domain, a.org, a.project, a.repo, id)
}

func (a *azure) SetCommitStatus(ctx context.Context, in CommitStatusInput) (CommitStatusResult, error) {
	state := map[string]string{"pending": "pending", "success": "succeeded", "failure": "failed"}[in.Phase]
	if state == "" {
		state = in.Phase
	}
	target := in.URL
	if target == "" {
		// AZ-90: always dev.azure.com.
		target = fmt.Sprintf("https://dev.azure.com/%s/%s/_git/%s/commit/%s", a.org, a.project, a.repo, in.SHA)
	}
	ctxName := map[string]any{"name": in.Name, "genre": "promoter"}
	body := map[string]any{"context": ctxName, "state": state, "description": in.Description, "targetUrl": target}
	var out struct {
		ID    jsonID `json:"id"`
		State string `json:"state"`
	}
	if _, err := a.c.call(ctx, http.MethodPost, withVersion(a.repoURL("commits", seg(in.SHA), "statuses"), nil), body, &out); err != nil {
		return CommitStatusResult{}, err
	}
	phase := "pending"
	switch out.State {
	case "succeeded":
		phase = "success"
	case "failed", "error":
		phase = "failure"
	}
	a.postPRStatuses(ctx, in.SHA, ctxName, state, in.Description, target)
	return CommitStatusResult{ID: string(out.ID), SHA: in.SHA, Phase: phase}, nil
}

// postPRStatuses is AZ-62: best effort, failures ignored.
func (a *azure) postPRStatuses(ctx context.Context, sha string, ctxName map[string]any, state, description, target string) {
	ctx, cancel := context.WithTimeout(ctx, a.statusPolicyTimeout)
	defer cancel()
	var prs struct {
		Value []azPR `json:"value"`
	}
	if _, err := a.c.call(ctx, http.MethodGet, withVersion(a.repoURL("pullRequests"), url.Values{"searchCriteria.status": {"active"}}), nil, &prs); err != nil {
		return
	}
	for _, pr := range prs.Value {
		id := string(pr.PullRequestID)
		var its struct {
			Value []struct {
				ID              int64 `json:"id"`
				SourceRefCommit *struct {
					CommitID string `json:"commitId"`
				} `json:"sourceRefCommit"`
			} `json:"value"`
		}
		if _, err := a.c.call(ctx, http.MethodGet, withVersion(a.repoURL("pullRequests", seg(id), "iterations"), nil), nil, &its); err != nil {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		var best int64 = -1
		for _, it := range its.Value {
			if it.SourceRefCommit != nil && strings.EqualFold(it.SourceRefCommit.CommitID, sha) && it.ID > best {
				best = it.ID
			}
		}
		if best < 0 {
			continue
		}
		body := map[string]any{"context": ctxName, "state": state, "description": description, "targetUrl": target, "iterationId": best}
		if _, err := a.c.call(ctx, http.MethodPost, withVersion(a.repoURL("pullRequests", seg(id), "statuses"), nil), body, nil); err != nil && ctx.Err() != nil {
			return
		}
	}
}
