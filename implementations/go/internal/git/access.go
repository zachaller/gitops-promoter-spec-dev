package git

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/resolve"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/scm/scmauth"
)

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func newAccess(url string) *Access {
	return &Access{URL: url, WebURL: strings.TrimSuffix(url, ".git")}
}

// accessFor implements GIT-1 and GIT-5 to GIT-7.
func accessFor(ctx context.Context, rt *core.Runtime, res *resolve.Result) (*Access, error) {
	if res == nil || res.Provider == nil || res.GitRepository == nil {
		return nil, errors.New("no resolved GitRepository")
	}
	p := res.Provider
	spec := res.GitRepository.Spec
	secret := res.SecretName()
	token := res.SecretValue("token")
	switch {
	case p.GitHub != nil:
		if spec.GitHub == nil {
			return nil, errors.New("wrong ScmProvider configured for Repository")
		}
		acc := newAccess(fmt.Sprintf("https://%s/%s/%s.git", orDefault(p.GitHub.Domain, "github.com"), spec.GitHub.Owner, spec.GitHub.Name))
		app := &scmauth.GitHubApp{Domain: p.GitHub.Domain, AppID: p.GitHub.AppID, InstallationID: p.GitHub.InstallationID,
			PrivateKeyPEM: []byte(res.SecretValue("githubAppPrivateKey")), SecretName: secret}
		tok, err := app.Token(ctx, httpClient(rt), spec.GitHub.Owner)
		if err != nil {
			return nil, err
		}
		acc.Username, acc.Password = "git", tok
		return acc, nil
	case p.GitLab != nil:
		if spec.GitLab == nil {
			return nil, errors.New("wrong ScmProvider configured for Repository")
		}
		if token == "" {
			return nil, scmauth.MissingTokenError(secret)
		}
		acc := newAccess(fmt.Sprintf("https://%s/%s/%s.git", orDefault(p.GitLab.Domain, "gitlab.com"), spec.GitLab.Namespace, spec.GitLab.Name))
		acc.Username, acc.Password = "oauth2", token
		return acc, nil
	case p.AzureDevOps != nil:
		if spec.AzureDevOps == nil {
			return nil, errors.New("wrong ScmProvider configured for Repository")
		}
		domain := orDefault(p.AzureDevOps.Domain, "dev.azure.com")
		acc := &Access{URL: fmt.Sprintf("https://%s/%s/%s/_git/%s", domain, p.AzureDevOps.Organization, spec.AzureDevOps.Project, spec.AzureDevOps.Name)}
		acc.WebURL = acc.URL
		if wi := p.AzureDevOps.WorkloadIdentity; wi != nil && res.Secret == nil {
			tok, err := scmauth.AzureWorkloadToken(ctx, httpClient(rt), wi.ClientID, wi.TenantID)
			if err != nil {
				return nil, err
			}
			acc.Username, acc.Password = "git", ""
			acc.ExtraHeader = "Authorization: Bearer " + tok
			acc.ExtraHeaderURLPrefix = "https://" + domain + "/"
			return acc, nil
		}
		if token == "" {
			return nil, scmauth.ErrAzureTokenNotFound
		}
		acc.Username, acc.Password = "git", token
		return acc, nil
	case p.BitbucketCloud != nil:
		if spec.BitbucketCloud == nil {
			return nil, errors.New("wrong ScmProvider configured for Repository")
		}
		if token == "" {
			return nil, scmauth.MissingTokenError(secret)
		}
		acc := newAccess(fmt.Sprintf("https://%s/%s/%s.git", orDefault(p.BitbucketCloud.Domain, "bitbucket.org"), spec.BitbucketCloud.Owner, spec.BitbucketCloud.Name))
		acc.Username, acc.Password = "x-token-auth", token
		return acc, nil
	case p.Gitea != nil || p.Forgejo != nil:
		var domain, owner, name string
		if p.Gitea != nil {
			if spec.Gitea == nil {
				return nil, errors.New("wrong ScmProvider configured for Repository")
			}
			domain, owner, name = p.Gitea.Domain, spec.Gitea.Owner, spec.Gitea.Name
		} else {
			if spec.Forgejo == nil {
				return nil, errors.New("wrong ScmProvider configured for Repository")
			}
			domain, owner, name = p.Forgejo.Domain, spec.Forgejo.Owner, spec.Forgejo.Name
		}
		// GIT-5 / GIT-90: user oauth2 with the token (empty when the Secret only has username/password); never
		// fail before the server does.
		acc := newAccess(fmt.Sprintf("https://%s/%s/%s.git", domain, owner, name))
		acc.Username, acc.Password = "oauth2", token
		return acc, nil
	case p.BitbucketDataCenter != nil:
		if spec.BitbucketDataCenter == nil {
			return nil, errors.New("wrong ScmProvider configured for Repository")
		}
		domain := p.BitbucketDataCenter.Domain
		acc := newAccess(fmt.Sprintf("https://%s/scm/%s/%s.git", domain, spec.BitbucketDataCenter.Project, spec.BitbucketDataCenter.Name))
		user, pass := res.SecretValue("username"), res.SecretValue("password")
		switch {
		case token != "":
			acc.Username, acc.Password = "x-token-auth", token
			acc.ExtraHeader = "Authorization: Bearer " + token
			acc.ExtraHeaderURLPrefix = "https://" + domain + "/"
		case user != "" && pass != "":
			acc.Username, acc.Password = user, pass
		default:
			acc.Err = scmauth.BitbucketDataCenterCredentials(secret, token, user, pass) // GIT-7
		}
		return acc, nil
	case p.Fake != nil:
		return &Access{Err: errors.New("the fake SCM provider has no git repository")}, nil
	}
	return nil, fmt.Errorf("unsupported SCM provider: %s", p.ProviderName())
}

func httpClient(rt *core.Runtime) *http.Client {
	if rt == nil {
		return &http.Client{Timeout: 30 * time.Second}
	}
	return rt.HTTPClient(30 * time.Second)
}
