package scm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/resolve"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/scm/scmauth"
)

func newProvider(ctx context.Context, rt *core.Runtime, res *resolve.Result) (Provider, error) {
	if res == nil || res.Provider == nil || res.GitRepository == nil {
		return nil, errors.New("no resolved GitRepository")
	}
	p := res.Provider
	switch {
	case p.GitHub != nil:
		return newGitHub(ctx, rt, res)
	case p.GitLab != nil:
		return newGitLab(rt, res)
	case p.AzureDevOps != nil:
		return newAzure(rt, res)
	case p.BitbucketCloud != nil:
		return newBitbucketCloud(rt, res)
	case p.Gitea != nil:
		return newGitea(rt, res, false)
	case p.Forgejo != nil:
		return newGitea(rt, res, true)
	case p.BitbucketDataCenter != nil:
		return newBitbucketDC(rt, res)
	case p.Fake != nil:
		r := res.GitRepository.Spec.Fake
		if r == nil {
			return nil, errors.New("wrong ScmProvider configured for Repository")
		}
		return &fake{domain: p.Fake.Domain, owner: r.Owner, repo: r.Name}, nil
	}
	return nil, fmt.Errorf("unsupported SCM provider: %s", p.ProviderName())
}

// httpAuth implements HTTPAuth.
type httpAuth struct {
	host  string
	apply func(ctx context.Context, req *http.Request) error
}

func (a *httpAuth) AllowedHost() string { return a.host }

func (a *httpAuth) Apply(ctx context.Context, req *http.Request) error {
	if a.apply == nil {
		return nil
	}
	return a.apply(ctx, req)
}

func setHeader(name, value string) func(context.Context, *http.Request) error {
	return func(_ context.Context, req *http.Request) error {
		req.Header.Set(name, value)
		return nil
	}
}

func orHost(domain, def string) string {
	if domain == "" {
		return def
	}
	return domain
}

func newHTTPAuth(ctx context.Context, rt *core.Runtime, res *resolve.Result) (HTTPAuth, error) {
	if res == nil || res.Provider == nil || res.GitRepository == nil {
		return nil, errors.New("no resolved GitRepository")
	}
	p := res.Provider
	spec := res.GitRepository.Spec
	switch {
	case p.GitHub != nil:
		if spec.GitHub == nil {
			return nil, errors.New("wrong ScmProvider configured for Repository")
		}
		app := &scmauth.GitHubApp{Domain: p.GitHub.Domain, AppID: p.GitHub.AppID, InstallationID: p.GitHub.InstallationID,
			PrivateKeyPEM: []byte(res.SecretValue("githubAppPrivateKey")), SecretName: res.SecretName()}
		hc := newHTTPClient(rt, 60*time.Second)
		owner := spec.GitHub.Owner
		if _, err := app.Token(ctx, hc, owner); err != nil {
			return nil, err
		}
		return &httpAuth{host: orHost(p.GitHub.Domain, "api.github.com"), apply: func(ctx context.Context, req *http.Request) error {
			tok, err := app.Token(ctx, hc, owner)
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "token "+tok)
			return nil
		}}, nil
	case p.GitLab != nil:
		tok := res.SecretValue("token")
		if tok == "" {
			return nil, scmauth.MissingTokenError(res.SecretName())
		}
		return &httpAuth{host: orHost(p.GitLab.Domain, "gitlab.com"), apply: setHeader("Private-Token", tok)}, nil
	case p.AzureDevOps != nil:
		auth, err := azureAuth(rt, res)
		if err != nil {
			return nil, err
		}
		return &httpAuth{host: orHost(p.AzureDevOps.Domain, "dev.azure.com"), apply: auth}, nil
	case p.BitbucketCloud != nil:
		tok := res.SecretValue("token")
		if tok == "" {
			return nil, scmauth.MissingTokenError(res.SecretName())
		}
		return &httpAuth{host: orHost(p.BitbucketCloud.Domain, "api.bitbucket.org"), apply: setHeader("Authorization", "Bearer "+tok)}, nil
	case p.Gitea != nil || p.Forgejo != nil:
		h, err := giteaAuthHeader(res)
		if err != nil {
			return nil, err
		}
		domain := ""
		if p.Gitea != nil {
			domain = p.Gitea.Domain
		} else {
			domain = p.Forgejo.Domain
		}
		return &httpAuth{host: domain, apply: setHeader("Authorization", h)}, nil
	case p.BitbucketDataCenter != nil:
		h, err := bbdcAuthHeader(res)
		if err != nil {
			return nil, err
		}
		return &httpAuth{host: p.BitbucketDataCenter.Domain, apply: setHeader("Authorization", h)}, nil
	case p.Fake != nil:
		return &httpAuth{host: p.Fake.Domain}, nil
	}
	return nil, fmt.Errorf("unsupported SCM provider: %s", p.ProviderName())
}
